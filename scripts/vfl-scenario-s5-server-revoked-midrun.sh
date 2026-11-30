#!/bin/bash
# VFL scenario S5 — server permission revoked while training is running.
#
# Training starts with the server and all clients permitted. After
# REVOKE_AFTER_ROUNDS rounds the requestor's relation at the server is revoked
# through the orchestrator. Expected: the run is stopped as soon as the policy
# change is applied (status "failed" with a stop_reason): at most
# POLICY_CHECK_INTERVAL rounds after the revocation when that periodic check is
# enabled, otherwise within EVENT_LAG_SECONDS of it. The server policy is
# restored on exit, even on failure.
#
# See docs/notes/VFL_EFLINT_POLICY_SCENARIOS.md.
#
# Usage:  bash scripts/vfl-scenario-s5-server-revoked-midrun.sh
#         POLICY_CHECK_INTERVAL=3 CYCLES=15 bash scripts/vfl-scenario-s5-server-revoked-midrun.sh
# Env:    REVOKE_AFTER_ROUNDS (default 3), POLICY_CHECK_INTERVAL (default 0 =
#         events only), EVENT_LAG_SECONDS (default 30), CYCLES (default 20),
#         REQUESTOR, API_PORT, ORCH_PORT, PE_PORT

CYCLES="${CYCLES:-20}"
# Rounds can be short; poll often so the revocation lands near the target round.
POLL_INTERVAL_SECONDS="${POLL_INTERVAL_SECONDS:-1}"
MAX_POLLS="${MAX_POLLS:-900}"

source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/vfl-scenario-common.sh"

SCENARIO_NAME="S5"

REVOKE_AFTER_ROUNDS="${REVOKE_AFTER_ROUNDS:-3}"
[ "$REVOKE_AFTER_ROUNDS" -lt "$CYCLES" ] || fail "REVOKE_AFTER_ROUNDS must be smaller than CYCLES"

setup
show_policy_verdict

submit_vfl_request

log "Waiting until ${REVOKE_AFTER_ROUNDS} rounds have completed"
for (( poll=1; poll<=MAX_POLLS; poll++ )); do
    status_response=$(fetch_status)
    status=$(json_field "$status_response" status)
    rounds=$(json_field "$status_response" rounds)
    echo "[${poll}] status=${status} rounds=${rounds}"

    if [ "$status" = "done" ] || [ "$status" = "failed" ]; then
        fail "run finished (${status}) before the revocation point; lower REVOKE_AFTER_ROUNDS or raise CYCLES"
    fi
    [ "${rounds:-0}" -ge "$REVOKE_AFTER_ROUNDS" ] && break
    sleep "$POLL_INTERVAL_SECONDS"
done

revoke_requestor server
revoke_epoch=$(date +%s)
rounds_at_revoke=$(json_field "$(fetch_status)" rounds)
echo "Revocation effective after ${rounds_at_revoke} completed rounds."
show_policy_verdict

wait_for_vfl_request
summarize_result

status=$(final_field status)
rounds=$(final_field rounds)
stop_reason=$(final_field stop_reason)

[ "$status" = "failed" ]             || fail "expected status 'failed' (run stopped), got '${status}'"
[ -n "$stop_reason" ]                || fail "run failed but recorded no stop_reason; it may have failed for an unrelated reason"
[ "$rounds" -lt "$CYCLES" ]          || fail "all ${CYCLES} rounds ran; the revocation was never acted on (raise CYCLES if rounds are fast)"
[ "$rounds" -ge "$rounds_at_revoke" ] || fail "fewer rounds recorded (${rounds}) than before the revocation (${rounds_at_revoke})"

if [ "$POLICY_CHECK_INTERVAL" -ge 1 ]; then
    latest_stop=$(( rounds_at_revoke + POLICY_CHECK_INTERVAL ))
    [ "$rounds" -le "$latest_stop" ] || fail "stopped after ${rounds} rounds; expected at most ${latest_stop} (revoked at ${rounds_at_revoke}, interval ${POLICY_CHECK_INTERVAL})"
    detection="interval ${POLICY_CHECK_INTERVAL}"
else
    lag=$(( $(final_field last_round_epoch) - revoke_epoch ))
    [ "$lag" -le "$EVENT_LAG_SECONDS" ] || fail "the last round ended ${lag}s after the revocation; expected at most ${EVENT_LAG_SECONDS}s"
    detection="events, last round ${lag}s after the revocation"
fi

echo -e "\n>>> PASS: S5 — run stopped after ${rounds}/${CYCLES} rounds (revoked at ${rounds_at_revoke}, ${detection}): ${stop_reason}"
