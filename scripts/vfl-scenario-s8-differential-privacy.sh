#!/bin/bash
# VFL scenario S8 — opt-in differential privacy (vfl-dp stage).
#
# Submits a normal three-client VFL request with the "differential-privacy"
# option and a very small epsilon, then checks that:
#   - the run finished with every client in every round,
#   - every client released noised embeddings once per round (the gateway fails
#     the run before round 0 if the vfl-dp stage is not in the chain),
#   - the privacy spent after the last round equals the requested epsilon.
#
# A very small epsilon means very large noise, so accuracy is expected to be
# poor (about chance). The point of this run is the PET path and its reporting,
# not utility. Raise DP_EPSILON (for example 8) to see training still learn.
#
# Needs the vfl-dp and api-gateway images, and the chain configuration
# re-seeded into etcd (see the "Differential privacy for VFL" section of the readme).
#
# Usage:  bash scripts/vfl-scenario-s8-differential-privacy.sh
#         DP_EPSILON=8 CYCLES=10 bash scripts/vfl-scenario-s8-differential-privacy.sh
# Env:    DP_EPSILON (default 0.1), DP_DELTA (default 1e-5), DP_CLIP_NORM (default 5.0),
#         CYCLES, REQUESTOR, API_PORT, ORCH_PORT, PE_PORT (see vfl-scenario-common.sh)

DP_EPSILON="${DP_EPSILON:-0.1}"
DP_DELTA="${DP_DELTA:-1e-5}"
DP_CLIP_NORM="${DP_CLIP_NORM:-5.0}"

source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/vfl-scenario-common.sh"

SCENARIO_NAME="S8"

# dp_report <target-epsilon> <rounds> — prints the privacy report and exits
# non-zero (with the reason) if it does not match the run.
dp_report() {
    python3 -c 'import json, math, sys
d = json.load(open(sys.argv[1]))
target, rounds = float(sys.argv[2]), int(sys.argv[3])
results = d.get("results") or []
dp = (d.get("metadata") or {}).get("differential_privacy")
problems = []

if not dp:
    sys.exit("metadata.differential_privacy is missing (was the option applied?)")

print("target epsilon:    ", dp.get("epsilon_target"), "(delta %s, clip norm %s)" % (dp.get("delta"), dp.get("clip_norm")))
print("mechanism:         ", dp.get("mechanism"), "with", dp.get("accounting"), "accounting, sensitivity", dp.get("sensitivity"), "(%s)" % dp.get("adjacency"))
print("max epsilon spent: ", dp.get("epsilon_spent_max"))
for client, report in sorted((dp.get("clients") or {}).items()):
    print("  %-12s sigma=%.4g releases=%s epsilon_spent=%.6g" % (client, report["sigma"], report["releases"], report["epsilon_spent"]))

if not math.isclose(dp.get("epsilon_target", -1), target, rel_tol=1e-9):
    problems.append("recorded target %s differs from requested %s" % (dp.get("epsilon_target"), target))
clients = dp.get("clients") or {}
if len(clients) != 3:
    problems.append("expected reports for 3 clients, got %d" % len(clients))
for client, report in clients.items():
    if report["releases"] != rounds:
        problems.append("%s released %s times, expected %d" % (client, report["releases"], rounds))
    if not math.isclose(report["epsilon_spent"], target, rel_tol=1e-6):
        problems.append("%s spent epsilon %s, expected %s after %d rounds" % (client, report["epsilon_spent"], target, rounds))
for index, result in enumerate(results):
    if len(result.get("differential_privacy") or {}) != 3:
        problems.append("round %d has no report for all 3 clients" % index)
        break

accuracy = [r.get("accuracy") for r in results]
print("accuracy per round: ", [round(a, 2) if isinstance(a, (int, float)) else a for a in accuracy])

if problems:
    sys.exit("; ".join(problems))' "$FINAL_STATUS_FILE" "$1" "$2"
}

setup
show_policy_verdict

run_vfl_request
summarize_result

status=$(final_field status)
rounds=$(final_field rounds)
client_counts=$(final_field client_counts)

[ "$status" = "done" ]       || fail "expected status 'done', got '${status}' (stop_reason: $(final_field stop_reason))"
[ "$rounds" = "$CYCLES" ]    || fail "expected ${CYCLES} rounds, got ${rounds}"
[ "$client_counts" = "3" ]   || fail "expected 3 clients in every round, got: ${client_counts}"

log "Differential privacy report"
dp_report "$DP_EPSILON" "$CYCLES" || fail "privacy report check failed"

echo -e "\n>>> PASS: S8 — ${rounds} rounds with all 3 clients, epsilon=${DP_EPSILON} delta=${DP_DELTA} clip_norm=${DP_CLIP_NORM}."
