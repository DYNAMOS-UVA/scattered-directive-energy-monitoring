#!/bin/bash
# Shared helpers for the VFL policy scenario scripts (vfl-scenario-*.sh).
# Source this file; do not execute it directly.
#
# Policy changes go through the orchestrator (PUT /api/v1/policyEnforcer/{steward}),
# never through etcdctl, so the scenarios exercise the real update path.

set -euo pipefail

SCRIPTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPTS_DIR}/.." && pwd)"
EFLINT_DIR="${REPO_ROOT}/configuration/eflint-models"

REQUESTOR="${REQUESTOR:-requestor}"
API_PORT="${API_PORT:-8080}"
ORCH_PORT="${ORCH_PORT:-18082}"
PE_PORT="${PE_PORT:-18083}"
CYCLES="${CYCLES:-5}"
POLICY_CHECK_INTERVAL="${POLICY_CHECK_INTERVAL:-0}"
# With events only (interval 0) a policy change is acted on after the enforcer's
# verdict arrives, not after a number of rounds. This is the time allowed for that.
EVENT_LAG_SECONDS="${EVENT_LAG_SECONDS:-30}"
TRAINING_BACKTRACK="${TRAINING_BACKTRACK:-0}"
POLL_INTERVAL_SECONDS="${POLL_INTERVAL_SECONDS:-5}"
MAX_POLLS="${MAX_POLLS:-120}"

API_BASE_URL="http://localhost:${API_PORT}/api/v1"
ORCH_BASE_URL="http://127.0.0.1:${ORCH_PORT}/api/v1"
PE_BASE_URL="http://127.0.0.1:${PE_PORT}/api/v1"

PORT_FORWARD_PIDS=()
MODIFIED_STEWARDS=()

log()  { echo -e "\n=== $* ==="; }
fail() { echo ">!< FAIL: $*"; exit 1; }

is_port_open() {
    timeout 1 bash -c "</dev/tcp/127.0.0.1/$1" >/dev/null 2>&1
}

# ensure_port_forward <namespace> <service> <local-port>
ensure_port_forward() {
    local ns="$1" svc="$2" port="$3"
    if is_port_open "$port"; then
        return
    fi
    echo "Starting port-forward ${ns}/${svc} on localhost:${port}..."
    kubectl -n "$ns" port-forward "svc/${svc}" "${port}:8080" >"/tmp/vfl-scenario-pf-${svc}.log" 2>&1 &
    PORT_FORWARD_PIDS+=("$!")
    sleep 3
    is_port_open "$port" || fail "port-forward for ${svc} did not open localhost:${port} (see /tmp/vfl-scenario-pf-${svc}.log)"
}

# put_policy <steward> <file> — returns non-zero unless the orchestrator answers 200.
put_policy() {
    local steward="$1" file="$2" code
    code=$(curl -sS -o /tmp/vfl-scenario-put.out -w '%{http_code}' -X PUT \
        "${ORCH_BASE_URL}/policyEnforcer/${steward}" \
        -H "Content-Type: text/plain" --data-binary "@${file}")
    echo "PUT policyEnforcer/${steward} -> HTTP ${code}: $(cat /tmp/vfl-scenario-put.out)"
    [ "$code" = "200" ]
}

# revoke_requestor <steward> — uploads the steward's model without the requestor's
# relation block. The whole block goes, not just has-relation, because every
# relation-allows-* fact is "Conditioned by has-relation" in 02_agreement_rules.
revoke_requestor() {
    local steward="$1"
    local source="${EFLINT_DIR}/${steward}.eflint"
    local revoked="/tmp/vfl-scenario-${steward}-revoked.eflint"

    [ -f "$source" ] || fail "missing model ${source}"
    grep -v "\"${REQUESTOR}\"" "$source" > "$revoked"

    log "Revoking ${REQUESTOR} at ${steward}"
    MODIFIED_STEWARDS+=("$steward")
    put_policy "$steward" "$revoked" || fail "policy update for ${steward} was rejected"
}

restore_policies() {
    local steward
    for steward in "${MODIFIED_STEWARDS[@]+"${MODIFIED_STEWARDS[@]}"}"; do
        log "Restoring original policy for ${steward}"
        put_policy "$steward" "${EFLINT_DIR}/${steward}.eflint" \
            || echo ">!< WARNING: restore of ${steward} failed — re-run: curl -X PUT ${ORCH_BASE_URL}/policyEnforcer/${steward} -H 'Content-Type: text/plain' --data-binary @${EFLINT_DIR}/${steward}.eflint"
    done
}

# restore_requestor <steward> — re-grants the requestor mid-scenario by uploading
# the original model, and stops the exit handler from restoring it a second time.
restore_requestor() {
    local steward="$1" s remaining=()
    log "Reintroducing ${REQUESTOR} at ${steward}"
    put_policy "$steward" "${EFLINT_DIR}/${steward}.eflint" || fail "policy restore for ${steward} was rejected"
    for s in "${MODIFIED_STEWARDS[@]+"${MODIFIED_STEWARDS[@]}"}"; do
        [ "$s" = "$steward" ] || remaining+=("$s")
    done
    MODIFIED_STEWARDS=("${remaining[@]+"${remaining[@]}"}")
}

cleanup() {
    local exit_code=$?
    restore_policies
    local pid
    for pid in "${PORT_FORWARD_PIDS[@]+"${PORT_FORWARD_PIDS[@]}"}"; do
        kill "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    done
    exit "$exit_code"
}

setup() {
    trap cleanup EXIT INT TERM
    ensure_port_forward api-gateway api-gateway "$API_PORT"
    ensure_port_forward orchestrator orchestrator "$ORCH_PORT"
    ensure_port_forward orchestrator policy-enforcer "$PE_PORT"
}

# show_policy_verdict — prints which stewards the policy enforcer currently
# permits for the requestor, so a scenario failure can be traced to policy vs code.
show_policy_verdict() {
    log "Policy enforcer verdict for ${REQUESTOR}"
    curl -sS -X POST "${PE_BASE_URL}/policy-enforcer/validate" \
        -H "Content-Type: application/json" \
        --data-raw "{\"user\":{\"id\":\"GUID\",\"user_name\":\"${REQUESTOR}\"},\"data_providers\":[\"clientone\",\"clienttwo\",\"clientthree\",\"server\"]}" \
    | python3 -c 'import json, sys
d = json.load(sys.stdin)
print("request_approved:", d.get("request_approved"))
print("valid:  ", sorted((d.get("valid_dataproviders") or {}).keys()))
print("invalid:", sorted(d.get("invalid_dataproviders") or []))'
}

# submit_vfl_request — submits a vflTrainModelRequest and sets REQUEST_ID.
# Setting DP_EPSILON adds the opt-in vfl-dp stage (DP_DELTA and DP_CLIP_NORM are
# optional); without it the request is exactly the one the other scenarios send.
FINAL_STATUS_FILE="/tmp/vfl-scenario-final-status.json"
RESULTS_DIR="${RESULTS_DIR:-${REPO_ROOT}/results/vfl-scenarios}"
SCENARIO_NAME="${SCENARIO_NAME:-scenario}"
REQUEST_ID=""
DP_EPSILON="${DP_EPSILON:-}"
DP_DELTA="${DP_DELTA:-}"
DP_CLIP_NORM="${DP_CLIP_NORM:-}"
# EXPORT_MODELS=true adds the trained models to the saved final status JSON
EXPORT_MODELS="${EXPORT_MODELS:-false}"

submit_vfl_request() {
    local options_json="" dp_fields="" dp_note="" number='^[0-9]+([.][0-9]+)?([eE][-+]?[0-9]+)?$'

    if [ -n "$DP_EPSILON" ]; then
        local name value
        for name in DP_EPSILON DP_DELTA DP_CLIP_NORM; do
            value="${!name}"
            [ -z "$value" ] || [[ "$value" =~ $number ]] || fail "${name} must be a positive number, got '${value}'"
        done
        options_json=", \"options\": {\"differential-privacy\": true}"
        dp_fields=", \"dp_epsilon\": ${DP_EPSILON}"
        [ -z "$DP_DELTA" ] || dp_fields+=", \"dp_delta\": ${DP_DELTA}"
        [ -z "$DP_CLIP_NORM" ] || dp_fields+=", \"dp_clip_norm\": ${DP_CLIP_NORM}"
        dp_note=", differential privacy epsilon=${DP_EPSILON}"
    fi

    local export_field=""
    if [ "$EXPORT_MODELS" = "true" ]; then
        export_field=", \"export_models\": true"
        dp_note+=", export_models"
    fi

    log "Submitting vflTrainModelRequest (cycles=${CYCLES}, policy_check_interval=${POLICY_CHECK_INTERVAL}, training_backtrack=${TRAINING_BACKTRACK}${dp_note})"
    local response

    response=$(curl -sS -X POST "${API_BASE_URL}/requestApproval" \
        -H "Host: api-gateway.api-gateway.svc.cluster.local" \
        -H "Content-Type: application/json" \
        --data-raw "{
            \"type\": \"vflTrainModelRequest\",
            \"user\": {\"id\": \"GUID\", \"userName\": \"${REQUESTOR}\"},
            \"dataProviders\": [\"clientone\", \"clienttwo\", \"clientthree\", \"server\"],
            \"data_request\": {
                \"type\": \"vflTrainModelRequest\",
                \"data\": {
                    \"learning_rate\": 0.1,
                    \"cycles\": ${CYCLES},
                    \"policy_check_interval\": ${POLICY_CHECK_INTERVAL},
                    \"policy_removal\": -1,
                    \"policy_reintroduction\": -1,
                    \"training_backtrack\": ${TRAINING_BACKTRACK},
                    \"communication_frequency\": 15,
                    \"sample_batch_size\": 256${dp_fields}${export_field}
                },
                \"requestMetadata\": {}${options_json}
            }
        }")
    echo "Response: ${response}"

    REQUEST_ID=$(python3 -c 'import json, sys
d = json.load(sys.stdin)
print(d.get("request_id") or "")' <<< "$response")
    [ -n "$REQUEST_ID" ] || fail "no request_id in response (is another job still active?)"
}

# fetch_status — prints the current status JSON for REQUEST_ID.
fetch_status() {
    curl -sS "${API_BASE_URL}/getTrainingStatus?id=${REQUEST_ID}" \
        -H "Host: api-gateway.api-gateway.svc.cluster.local"
}

# json_field <json> <status|rounds|last_clients> — extracts a field from a status JSON string.
json_field() {
    python3 -c 'import json, sys
try:
    d = json.load(sys.stdin)
except json.JSONDecodeError:
    print("")
    raise SystemExit
results = d.get("results") or []
field = sys.argv[1]
if field == "status":
    print(d.get("status", ""))
elif field == "rounds":
    print(len(results))
elif field == "last_clients":
    print(results[-1].get("clients", "") if results else "")' "$2" <<< "$1"
}

# wait_until_rounds <n> — polls until at least n rounds are recorded; fails if
# the run finishes first.
wait_until_rounds() {
    local target="$1" status_response status rounds poll
    log "Waiting until ${target} rounds have completed"
    for (( poll=1; poll<=MAX_POLLS; poll++ )); do
        status_response=$(fetch_status)
        status=$(json_field "$status_response" status)
        rounds=$(json_field "$status_response" rounds)
        echo "[${poll}] status=${status} rounds=${rounds} clients=$(json_field "$status_response" last_clients)"

        if [ "$status" = "done" ] || [ "$status" = "failed" ]; then
            fail "run finished (${status}) after ${rounds} rounds, before reaching ${target}; raise CYCLES"
        fi
        [ "${rounds:-0}" -ge "$target" ] && return
        sleep "$POLL_INTERVAL_SECONDS"
    done
    fail "timed out waiting for ${target} rounds"
}

# wait_until_client_count <n> — polls until the latest round trained with n clients.
wait_until_client_count() {
    local target="$1" status_response status clients poll
    log "Waiting until a round trains with ${target} clients"
    for (( poll=1; poll<=MAX_POLLS; poll++ )); do
        status_response=$(fetch_status)
        status=$(json_field "$status_response" status)
        clients=$(json_field "$status_response" last_clients)
        echo "[${poll}] status=${status} rounds=$(json_field "$status_response" rounds) clients=${clients}"

        if [ "$status" = "done" ] || [ "$status" = "failed" ]; then
            fail "run finished (${status}) before any round trained with ${target} clients"
        fi
        [ "$clients" = "$target" ] && return
        sleep "$POLL_INTERVAL_SECONDS"
    done
    fail "timed out waiting for a round with ${target} clients"
}

# save_final_status — persist the final status JSON with scenario name and timestamp.
save_final_status() {
    local timestamp output_file

    timestamp=$(date +"%Y%m%d-%H%M%S")
    mkdir -p "$RESULTS_DIR"

    output_file="${RESULTS_DIR}/${SCENARIO_NAME}-${timestamp}.json"
    cp "$FINAL_STATUS_FILE" "$output_file"

    echo "Final status JSON saved to: ${output_file}"
}

# wait_for_vfl_request — polls until done/failed and writes the final status
# JSON to $FINAL_STATUS_FILE.
wait_for_vfl_request() {
    local status_response status poll
    for (( poll=1; poll<=MAX_POLLS; poll++ )); do
        status_response=$(fetch_status)
        status=$(json_field "$status_response" status)
        echo "[${poll}/${MAX_POLLS}] status=${status} rounds=$(json_field "$status_response" rounds)"

        if [ "$status" = "done" ] || [ "$status" = "failed" ]; then
            echo "$status_response" > "$FINAL_STATUS_FILE"
            save_final_status
            return
        fi
        sleep "$POLL_INTERVAL_SECONDS"
    done
    fail "timed out waiting for request ${REQUEST_ID}"
}

run_vfl_request() {
    submit_vfl_request
    wait_for_vfl_request
}

# summarize_result — prints status, rounds run and clients per round.
summarize_result() {
    log "Result"
    python3 -c 'import json, sys
d = json.load(open(sys.argv[1]))
results = d.get("results") or []
print("status:          ", d.get("status"))
print("rounds completed:", len(results))
print("clients per round:", [r.get("clients") for r in results])
meta = d.get("metadata") or {}
if "stop_reason" in meta:
    print("stop_reason:     ", meta.get("stop_reason"))
    print("stopped before round:", meta.get("stopped_before_round"))' "$FINAL_STATUS_FILE"
}

final_field() {
    python3 -c 'import json, sys
d = json.load(open(sys.argv[1]))
results = d.get("results") or []
field = sys.argv[2]
if field == "status":
    print(d.get("status"))
elif field == "rounds":
    print(len(results))
elif field == "client_counts":
    print(" ".join(sorted({str(r.get("clients")) for r in results})))
elif field == "client_runs":
    # Per-round client counts with consecutive repeats collapsed, e.g. "3 2 3".
    runs = []
    for r in results:
        if not runs or runs[-1] != r.get("clients"):
            runs.append(r.get("clients"))
    print(" ".join(str(x) for x in runs))
elif field == "first_run_length":
    first = results[0].get("clients") if results else None
    n = 0
    for r in results:
        if r.get("clients") != first:
            break
        n += 1
    print(n)
elif field == "stop_reason":
    print((d.get("metadata") or {}).get("stop_reason", ""))
elif field in ("last_round_epoch", "first_shrunk_epoch"):
    # Epoch seconds (UTC) of the last round, or of the first round that trained
    # with fewer clients than round 0.
    from datetime import datetime, timezone
    def epoch(r):
        return int(datetime.strptime(r["timestamp"], "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=timezone.utc).timestamp())
    if field == "last_round_epoch":
        print(epoch(results[-1]) if results else "")
    else:
        first = results[0].get("clients") if results else None
        shrunk = [r for r in results if r.get("clients") is not None and first is not None and r.get("clients") < first]
        print(epoch(shrunk[0]) if shrunk else "")' "$FINAL_STATUS_FILE" "$1"
}
