#!/bin/bash
set -euo pipefail

SCRIPTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPTS_DIR}/.." && pwd)"
PYTHON="${PYTHON:-python3}"
VALIDATION_CSV="${VALIDATION_CSV:-${REPO_ROOT}/temp/test.csv}"
RESULTS_DIR="${RESULTS_DIR:-${REPO_ROOT}/results/vfl-model-export}"
API_PORT="${API_PORT:-8080}"
CYCLES="${CYCLES:-10}"
REQUESTOR="${REQUESTOR:-requestor}"
POLL_INTERVAL_SECONDS="${POLL_INTERVAL_SECONDS:-5}"
MAX_POLLS="${MAX_POLLS:-120}"
PORT_FORWARD_PID=""
PORT_FORWARD_LOG=""
STATUS_TMP=""

cleanup() {
    if [ -n "$PORT_FORWARD_PID" ]; then
        kill "$PORT_FORWARD_PID" 2>/dev/null || true
        wait "$PORT_FORWARD_PID" 2>/dev/null || true
    fi
    [ -z "$PORT_FORWARD_LOG" ] || rm -f -- "$PORT_FORWARD_LOG"
    [ -z "$STATUS_TMP" ] || rm -f -- "$STATUS_TMP"
}
trap cleanup EXIT

fail() { echo "ERROR: $*" >&2; exit 1; }

[[ "$CYCLES" =~ ^[1-9][0-9]*$ ]] || fail "CYCLES must be a positive integer"
[[ "$MAX_POLLS" =~ ^[1-9][0-9]*$ ]] || fail "MAX_POLLS must be a positive integer"
[[ "$POLL_INTERVAL_SECONDS" =~ ^[0-9]+([.][0-9]+)?$ ]] || fail "POLL_INTERVAL_SECONDS must be non-negative"
[[ "$API_PORT" =~ ^[0-9]+$ ]] && [ "$API_PORT" -gt 0 ] && [ "$API_PORT" -le 65535 ] || fail "API_PORT must be between 1 and 65535"
[ -f "$VALIDATION_CSV" ] || fail "Validation CSV not found: $VALIDATION_CSV"
command -v "$PYTHON" >/dev/null || fail "Python interpreter not found: $PYTHON"
"$PYTHON" -c 'import numpy, pandas, torch' || fail "Python needs working NumPy, pandas and PyTorch installations"
command -v curl >/dev/null || fail "curl is required"
mkdir -p "$RESULTS_DIR"

if [ -z "${API_BASE_URL:-}" ]; then
    API_BASE_URL="http://localhost:${API_PORT}/api/v1"
    if ! timeout 1 bash -c "</dev/tcp/127.0.0.1/${API_PORT}" 2>/dev/null; then
        command -v kubectl >/dev/null || fail "kubectl is required to start a port-forward"
        PORT_FORWARD_LOG="$(mktemp)"
        kubectl -n api-gateway port-forward svc/api-gateway "${API_PORT}:8080" >"$PORT_FORWARD_LOG" 2>&1 &
        PORT_FORWARD_PID=$!
        ready=false
        for ((i=0; i<15; i++)); do
            if timeout 1 bash -c "</dev/tcp/127.0.0.1/${API_PORT}" 2>/dev/null; then
                ready=true
                break
            fi
            kill -0 "$PORT_FORWARD_PID" 2>/dev/null || break
            sleep 1
        done
        if [ "$ready" != true ]; then
            cat "$PORT_FORWARD_LOG" >&2
            fail "API gateway port-forward did not become ready"
        fi
    fi
fi

request_json=$("$PYTHON" -c '
import json, sys
print(json.dumps({
    "type": "vflTrainModelRequest",
    "user": {"id": "GUID", "userName": sys.argv[1]},
    "dataProviders": ["clientone", "clienttwo", "clientthree", "server"],
    "data_request": {
        "type": "vflTrainModelRequest",
        "data": {"cycles": int(sys.argv[2]), "learning_rate": 0.1, "export_models": True},
        "requestMetadata": {},
    },
}))' "$REQUESTOR" "$CYCLES")

echo "Submitting export-enabled VFL run (${CYCLES} rounds)..."
response=$(curl --fail -sS --max-time 30 -X POST "${API_BASE_URL}/requestApproval" \
    -H "Host: api-gateway.api-gateway.svc.cluster.local" \
    -H "Content-Type: application/json" --data-raw "$request_json") || fail "Request submission failed"
request_id=$(printf '%s' "$response" | "$PYTHON" -c '
import json, re, sys
try:
    data = json.load(sys.stdin)
    request_id = data.get("request_id")
    if not isinstance(request_id, str) or not re.fullmatch(r"[A-Za-z0-9-]+", request_id):
        raise ValueError(f"no valid request_id in response: {data}")
    print(request_id)
except (ValueError, TypeError) as error:
    print(f"Invalid submission response: {error}", file=sys.stderr)
    sys.exit(1)
') || fail "Could not read the new request ID"
echo "Request ID: $request_id"

STATUS_TMP="$(mktemp "${RESULTS_DIR}/.vfl-status-XXXXXX")"
for ((poll=1; poll<=MAX_POLLS; poll++)); do
    curl --fail -sS --max-time 30 "${API_BASE_URL}/getTrainingStatus?id=${request_id}" \
        -H "Host: api-gateway.api-gateway.svc.cluster.local" -o "$STATUS_TMP" || fail "Status request failed"
    status=$("$PYTHON" -c '
import json, sys
with open(sys.argv[1], encoding="utf-8") as file:
    data = json.load(file)
if data.get("request_id") != sys.argv[2]:
    raise SystemExit("Status response has the wrong request ID")
status = data.get("status")
if status not in ("pending", "done", "failed"):
    raise SystemExit(f"Unexpected status: {status!r}")
print(status)
' "$STATUS_TMP" "$request_id") || fail "Invalid status response"
    echo "[$poll/$MAX_POLLS] $status"
    if [ "$status" = "done" ] || [ "$status" = "failed" ]; then
        STATUS_FILE="${RESULTS_DIR}/vfl-${request_id}.json"
        mv -- "$STATUS_TMP" "$STATUS_FILE"
        STATUS_TMP=""
        echo "Status and models saved to: $STATUS_FILE"
        if [ "$status" = "failed" ]; then
            "$PYTHON" -c 'import json,sys; print("Training failed:", json.load(open(sys.argv[1], encoding="utf-8")).get("metadata", {}).get("stop_reason", "no reason provided"), file=sys.stderr)' "$STATUS_FILE"
            exit 1
        fi
        echo "Validating exported models against: $VALIDATION_CSV"
        "$PYTHON" "${SCRIPTS_DIR}/validate_vfl_model.py" "$STATUS_FILE" "$VALIDATION_CSV"
        exit 0
    fi
    if [ "$poll" -lt "$MAX_POLLS" ]; then
        sleep "$POLL_INTERVAL_SECONDS"
    fi
done
fail "Timed out waiting for request $request_id"
