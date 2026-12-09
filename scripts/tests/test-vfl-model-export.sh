#!/bin/bash
set -euo pipefail

SCRIPTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PYTHON="${PYTHON:-python3}"
TEST_DIR="$(mktemp -d)"
trap 'rm -rf -- "$TEST_DIR"' EXIT

mkdir -p "$TEST_DIR/bin" "$TEST_DIR/results"
cat > "$TEST_DIR/bin/curl" <<'MOCK'
#!/bin/bash
set -euo pipefail
output=""
request=""
url=""
while [ "$#" -gt 0 ]; do
    case "$1" in
        -o) output="$2"; shift 2 ;;
        --data-raw) request="$2"; shift 2 ;;
        -H|-X|--max-time) shift 2 ;;
        --fail|-sS) shift ;;
        *) url="$1"; shift ;;
    esac
done
if [[ "$url" == */requestApproval ]]; then
    printf '%s' "$request" > "$TEST_DIR/request.json"
    if [ "$MOCK_STATUS" = "rejected" ]; then
        printf '{"error":"another job is active","active_request_id":"other-123"}'
    else
        printf '{"request_id":"test-123","status":"pending"}'
    fi
else
    case "$MOCK_STATUS" in
        failed) printf '{"request_id":"test-123","status":"failed","metadata":{"stop_reason":"test failure"}}' > "$output" ;;
        pending) printf '{"request_id":"test-123","status":"pending"}' > "$output" ;;
        missing) printf '{"request_id":"test-123","status":"done"}' > "$output" ;;
        wrong_id) printf '{"request_id":"other-123","status":"done"}' > "$output" ;;
        done) cp "$TEST_DIR/model.json" "$output" ;;
    esac
fi
MOCK
chmod +x "$TEST_DIR/bin/curl"

cat > "$TEST_DIR/validation.csv" <<'CSV'
PassengerId,Survived,Pclass,Name,Sex,Age,SibSp,Parch,Ticket,Fare,Cabin,Embarked
1,0,3,"Test, Mr. A",male,25,0,0,A,10,,S
2,1,1,"Test, Mrs. B",female,30,0,0,B,20,C1,C
CSV
cat > "$TEST_DIR/model.json" <<'JSON'
{"request_id":"test-123","status":"done","models":{"version":1,"completed_rounds":1,"client_order":["clientone"],"clients":{"clientone":{"architecture":"client_linear_v1","feature_names":["Fare"],"scaler":{"mean":[0],"scale":[1]},"state_dict":{"fc.weight":{"dtype":"float32","shape":[4,1],"values":[[0],[0],[0],[0]]},"fc.bias":{"dtype":"float32","shape":[4],"values":[0,0,0,0]}}}},"server":{"architecture":"server_linear_sigmoid_v1","state_dict":{"fc.weight":{"dtype":"float32","shape":[1,4],"values":[[0,0,0,0]]},"fc.bias":{"dtype":"float32","shape":[1],"values":[0]}}}}}
JSON

export TEST_DIR PYTHON
export PATH="$TEST_DIR/bin:$PATH"
export API_BASE_URL="http://mock/api/v1"
export VALIDATION_CSV="$TEST_DIR/validation.csv"
export RESULTS_DIR="$TEST_DIR/results"
export CYCLES=1 MAX_POLLS=2 POLL_INTERVAL_SECONDS=0

MOCK_STATUS=done bash "$SCRIPTS_DIR/test-vfl-model-export.sh" > "$TEST_DIR/output"
"$PYTHON" -c '
import json, sys
with open(sys.argv[1], encoding="utf-8") as file:
    request = json.load(file)
assert request["data_request"]["data"]["export_models"] is True
assert request["data_request"]["data"]["cycles"] == 1
' "$TEST_DIR/request.json"
grep -q '"accuracy": 0.5' "$TEST_DIR/output"
[ -f "$RESULTS_DIR/vfl-test-123.json" ]

for scenario in failed pending missing wrong_id rejected; do
    if MOCK_STATUS="$scenario" bash "$SCRIPTS_DIR/test-vfl-model-export.sh" > "$TEST_DIR/output" 2>&1; then
        echo "Expected $scenario scenario to fail" >&2
        exit 1
    fi
done
echo "PASS: model export, validation, failure, timeout, invalid response and missing model"
