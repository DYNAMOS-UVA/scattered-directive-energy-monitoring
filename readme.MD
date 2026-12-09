# DYNAMOS VFL with eFLINT reasoner 

This guide records DYNAMOS vertical federated learning (VFL) demonstrations with eFLINT-based policy reasoning. It shows how policy decisions determine whether a VFL operation may start, continue, exclude a client, or stop.

### Policy reasoning in DYNAMOS

DYNAMOS is a policy-aware data-exchange system for executing data operations involving multiple partners. Earlier versions used static agreements expressed in JSON files. This version introduces an eFLINT integration that replaces the previous static policy-evaluation mechanism with a multi-instance eFLINT reasoner component. eFLINT provides richer semantics and reasoning capabilities for expressing and evaluating policies. Using multiple reasoner instances also helps avoid a single-instance bottleneck, so that subsequent policy-evaluation requests are not unnecessarily delayed.

The original JSON agreements have been translated into equivalent eFLINT agreement files and adapted to the VFL use case with four participants. These files are located in `configuration/eflint-models`. The live eFLINT state is stored in the etcd knowledge repository, consistent with the previous DYNAMOS design, providing shared and persistent system-wide policy storage.

The eFLINT integration also supports dynamic policy change while a workflow is executing. A revised agreement can cause DYNAMOS to stop an operation when its permissions are no longer acceptable, or to perform a more specific adjustment—such as continuing a VFL workflow with fewer authorised clients.

The VFL operation has four possible participants:

- **Server**: holds labels and performs aggregation; its permission is mandatory.
- **Client 1** (`clientone`)
- **Client 2** (`clienttwo`)
- **Client 3** (`clientthree`)

A request is admissible when the server and at least one client are permitted.

## eFLINT agreement files

The eFLINT agreement files describe permitted relations and capabilities for each data steward. There is one agreement model per steward, for example `clientone`.

The example `clientone` agreement identifies the steward, compute provider, dataset, and supported `computeToData` archetype. Its relation block states that `requestor` may submit the listed VFL request types, use `clientoneData`, use the archetype, and use `clientone` as compute provider.

The policy enforcer evaluates the agreement together with shared eFLINT rules and request-specific facts. A relation missing from a steward agreement means that the requester is not authorised to use that steward in the VFL request.


## eFLINT agreement files

The eFLINT agreement files describe permitted relations and capabilities for each data steward. There is one agreement model per steward, for example `clientone`.

The example `clientone` agreement identifies the steward, compute provider, dataset, and supported `computeToData` archetype. Its relation block states that `requestor` may submit the listed VFL request types, use `clientoneData`, use the archetype, and use `clientone` as compute provider.

The policy enforcer evaluates the agreement together with shared eFLINT rules and request-specific facts. A relation missing from a steward agreement means that the requester is not authorised to use that steward in the VFL request.

---

## Setup

The commands below were tested from a WSL terminal on Windows.

### Line endings on Windows / WSL

Bash scripts must use **LF**, not Windows **CRLF** line endings. CRLF can cause
`$'\r': command not found` and misleading `No such file or directory` errors.
The repository's `.gitattributes` enforces LF for shell scripts, configuration,
and Linux build inputs, including when Git uses `core.autocrlf=true`.

The VS Code workspace setting `files.eol` is already set to `\n` (LF) for new
files. For an existing CRLF file, click **CRLF** in the bottom-right status bar,
select **LF**, and save. `.editorconfig` supplies the same default to compatible
editors. No global VS Code or Git setting change is required.

The scenario scripts are in the repository's `scripts/` directory. The policy models are stored and updated through the policy-enforcer/orchestrator path; the repository copies of `.eflint` files are not modified by a normal scenario run.

### Install DYNAMOS

For a lightweight local demonstration without monitoring:

```bash
bash ./configuration/dynamos-configuration-no-monitoring.sh local
```

Both installation scripts default DYNAMOS images to `baseline-eflint-2` via
`DYNAMOS_IMAGE_TAG` in `dynamos.conf`. This includes the agent, API gateway,
orchestrator, policy enforcer and sidecars, as well as images for jobs created
by the agent. Third-party infrastructure images retain their own tags.
Set `DYNAMOS_IMAGE_TAG` before installation to use a different tag throughout.
`ORCHESTRATOR_IMAGE_TAG` can still override the orchestrator release separately.
Job-specific `<MICROSERVICE_NAME>_TAG` environment variables take precedence
over `DYNAMOS_IMAGE_TAG` in the agent.

All charts and the jobs created by agents use `imagePullPolicy: IfNotPresent`,
so a node keeps its cached copy of a tag. After pushing a new image under an
existing tag, remove the old image from the nodes (or use a new tag) before
restarting. The installation scripts end by running
`configuration/prepull-images.sh`, which pulls the job images (`vfl-train-model`,
`vfl-train`, `vfl-dp` and `sidecar`) into the local Docker daemon so the first request
does not wait for downloads. Images that already exist locally are not pulled again
(a warning is printed); remove them with `docker rmi` to refresh them. Override the
list with `PREPULL_IMAGES`.

Python image builds, such as `cd python && make vfl`, build and push both
`latest` and the current Git branch tag by default. Set `PUSH=0` to build
without pushing, or `BUILD_BOTH=0` to build and push only `latest`.
The build generates Python protobuf modules from `proto-files/` and copies them
into service build contexts. These temporary copies are ignored by Git; files
already tracked under `python/sql-query/protofiles` remain tracked. The
generated modules in `python/dynamos-python-lib/protofiles` also remain tracked.

### Uninstall DYNAMOS

```bash
bash ./configuration/uninstall-dynamos.sh
```

---

## Port forwarding

Run each command in a separate terminal:

```bash
kubectl -n orchestrator port-forward svc/policy-enforcer 18083:8080
```

```bash
kubectl -n orchestrator port-forward svc/orchestrator 18082:8080
```

---

## Tests

The scenario scripts submit a VFL request, query the policy enforcer at the configured policy-check interval, and store a final JSON result. The result contains a status and, for each executed training round, the number of participating clients.

Scenario status parsing reads JSON through standard input, so large responses
from longer runs do not hit the operating system's command-line argument limit.
Run the parsing regression test with
`bash scripts/tests/vfl-scenario-json-field-test.sh`.

### Timing and communication metrics

The API gateway drives every phase of a round, so it records timings from its own
(single, monotonic) clock. Each `results[i].timing` contains:

| Field | Meaning |
|---|---|
| `round_ms` | Wall time of the round, including its policy check. |
| `policy_check_ms` | Policy re-verification (reasoning) before the round; 0 when no check ran. |
| `phases.<name>` | `client_forward`, `server_aggregate`, `client_update`: wall time, `barrier_wait_ms`, `spread_ms`, bytes, and per-participant round trips (`calls`). |
| `barrier_wait_ms` | Synchronisation cost: summed time participants that finished a parallel phase early waited for the slowest one. |
| `coordination_overhead_ms` | Gateway work between phases (round − policy check − phases). |
| `participants.<name>` | `active_ms` (own round trips) and `idle_ms` (rest of the round). |

`metadata.timing` aggregates the run: `approval_ms` (initial approval and job
composition), `warmup` (ping phase), summed round/policy/barrier/overhead times,
total bytes, `shutdown`, and `total_ms`. A round trip includes transport, queueing
and compute. Updated job sidecars provide `algorithm_ms`, allowing the gateway
to report the remaining `communication_ms` (communication and middleware).
`measured_calls` and `unmeasured_calls` indicate coverage; absent measurements
are not treated as zero. See [the metric definitions and deployment notes](results/info/timing-metrics.md)
for the exact boundaries, aggregation rules, and deployment notes. All
components must run the same sidecar image.

### Visualizing scenario results

Install the plotting dependency once, then generate a timing dashboard:

```bash
python3 -m pip install -r plots/requirements.txt
python3 plots/plot_vfl_timing.py results/vfl-scenarios/S1-20261021-162842.json
```

The PNG is saved under `results/vfl-scenarios/plots/` (gitignored). The four
panels show round wall time split into training/policy/coordination,
algorithm versus communication-and-middleware time, synchronization wait,
and gateway payload volume. Only training rounds are included: approval,
warm-up and shutdown are excluded. Policy time includes messaging and
reasoning, not just the reasoner.

For deployment comparisons, supply multiple JSON files and optional labels:

```bash
python3 plots/plot_vfl_timing.py local.json distributed.json \
  --labels Local Distributed
```

This produces a dashboard per file and `comparison.png`. Comparisons use
means per round, except algorithm/communication time, which uses means per
measured call. Use matching algorithm, participant count, batch size, round
count and policy-check interval for meaningful comparisons. The first round
is included and can contain algorithm initialization.

For steady-state plots without the first round's initialization spike, add
`--skip-rounds 1`. This applies to every input and recomputes all summaries
from the remaining rounds, preserving the exported round indices:

```bash
python3 plots/plot_vfl_timing.py results/vfl-scenarios/S1-20261021-162842.json \
  --skip-rounds 1 --output-dir results/vfl-scenarios/plots/steady
```

Communication and synchronization are summed **participant times**, not
additive parts of wall time. Communication includes middleware and queueing;
payload bytes are gateway request/response bodies, not total network traffic.
Missing sidecar measurements are shown as unavailable, not zero; partial
coverage is labelled and emits a warning. Input files without gateway timing
are rejected. Failed or partial runs show their recorded rounds and status.

Use `--output-dir <directory>` to change the destination. The script runs
headlessly, so it also works in WSL and on remote machines. Run its tests with:

```bash
python3 -m unittest discover -s plots -p test_plot_vfl_timing.py
```

### Timeline legend

| Symbol | Meaning |
|---|---|
| ✓ | Participant took part in the training round. |
| ✗ | Participant was denied by policy at the decision point. |
| ⊘ | No round was executed because the VFL operation was rejected or stopped. |
| ? | The available result does not identify this participant's individual permission. |

**Important:** The JSON result records the number of participating clients per round, not their identities. Where a scenario's default script identifies the excluded client, the timelines use that default (`clientthree`). Otherwise, the table explicitly states the assumption.

---

## Scenarios with available results

you can find the raw JSON results here: results\vfl-scenarios 

### S1 — Full permission

**Result:** `done` after five rounds. Every recorded round used three clients, consistent with full participation by the server and all three clients.

| Participant / operation | Round 0 | Round 1 | Round 2 | Round 3 | Round 4 |
|---|---:|---:|---:|---:|---:|
| Server | ✓ | ✓ | ✓ | ✓ | ✓ |
| Client 1 | ✓ | ✓ | ✓ | ✓ | ✓ |
| Client 2 | ✓ | ✓ | ✓ | ✓ | ✓ |
| Client 3 | ✓ | ✓ | ✓ | ✓ | ✓ |
| VFL operation | Continue | Continue | Continue | Continue | Complete |

**Configuration recorded in the result:** five total rounds; policy-check interval of one round.

---

### S2 — Server denied before execution

**Result:** `failed` with no recorded training rounds.

This is the admission-control case: the operation was not executed. The available JSON contains no explicit stop reason and no individual client verdicts, so the client rows cannot be inferred from the result itself.

| Participant / operation | Before round 0 | Rounds 0 onward |
|---|---:|---:|
| Server | ✗ — scenario policy denies server permission | ⊘ |
| Client 1 | ? | ⊘ |
| Client 2 | ? | ⊘ |
| Client 3 | ? | ⊘ |
| VFL operation | Cancelled at admission check | Not executed |

---

### S3 — Partial client permission

**Result:** `done` after five rounds. Every recorded round used two clients.

The S3 default scenario excludes `clientthree`; the JSON confirms two participating clients in every round. The table therefore uses the default script configuration.

| Participant / operation | Round 0 | Round 1 | Round 2 | Round 3 | Round 4 |
|---|---:|---:|---:|---:|---:|
| Server | ✓ | ✓ | ✓ | ✓ | ✓ |
| Client 1 | ✓ | ✓ | ✓ | ✓ | ✓ |
| Client 2 | ✓ | ✓ | ✓ | ✓ | ✓ |
| Client 3 | ✗ | ✗ | ✗ | ✗ | ✗ |
| VFL operation | Continue | Continue | Continue | Continue | Complete |

**Configuration recorded in the result:** five total rounds; policy-check interval of one round.

---

### S5 — Server permission revoked during execution

**Result:** `failed`. Four rounds were completed with three clients. The result records `stop_reason: "the server is not authorized by policy"` and `stopped_before_round: 4`.

The server remains a mandatory VFL participant. Once its permission was no longer accepted at the scheduled policy check, the reasoner prevented the next cycle from starting. The client permissions are not the cause of the stoppage; the entire operation is cancelled because there is no authorised server.

| Participant / operation | Round 0 | Round 1 | Round 2 | Round 3 | Before round 4 |
|---|---:|---:|---:|---:|---:|
| Server | ✓ | ✓ | ✓ | ✓ | ✗ |
| Client 1 | ✓ | ✓ | ✓ | ✓ | ⊘ |
| Client 2 | ✓ | ✓ | ✓ | ✓ | ⊘ |
| Client 3 | ✓ | ✓ | ✓ | ✓ | ⊘ |
| VFL operation | Continue | Continue | Continue | Continue | **Cancelled** |

**Configuration recorded in the result:** ten requested rounds; policy-check interval of one round; execution stopped before round 4.

---

### S6 — Client permission revoked during execution

**Result:** `done` after ten rounds. Rounds 0–3 used three clients; rounds 4–9 used two clients.

The S6 default scenario revokes `clientthree`. The result confirms the expected transition from three to two clients while the overall VFL operation continues and completes.

| Participant / operation | Round 0 | Round 1 | Round 2 | Round 3 | Round 4 | Round 5 | Round 6 | Round 7 | Round 8 | Round 9 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| Server | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Client 1 | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Client 2 | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Client 3 | ✓ | ✓ | ✓ | ✓ | ✗ | ✗ | ✗ | ✗ | ✗ | ✗ |
| VFL operation | Continue | Continue | Continue | Continue | Continue | Continue | Continue | Continue | Continue | Complete |

**Policy effect:** the client exclusion takes effect from round 4. The server remains permitted and two clients remain available, so the VFL acceptance rule remains satisfied.

**Configuration recorded in the result:** ten total rounds; policy-check interval of one round.

---

## Exporting and validating VFL models

Set `data_request.data.export_models` to `true` in a `vflTrainModelRequest` to
request a model snapshot (the default is `false`). At least one successful
round is required. For example, set the `data` object inside `data_request` to:

```json
{"cycles": 10, "learning_rate": 0.1, "export_models": true}
```

Use the full request example below and poll `/getTrainingStatus?id=<request_id>`
until the status is `done`. Save the response with, for example,
`curl "http://localhost:8080/getTrainingStatus?id=<request_id>" -o status.json`
(adjust the gateway address as needed). Its `models` field contains:

- `version`, `completed_rounds` and `client_order`: the schema version, number
  of completed rounds and server embedding order for the final round.
- `clients`: a model keyed by participant name, with architecture, float32
  state-dict tensors (`dtype`, `shape`, `values`), ordered `feature_names`, and
  training-fitted scaler `mean` and `scale`.
- `server`: the server architecture and state-dict tensors.

The gateway collects the complete snapshot before shutting down the services.
If training or export fails, status is `failed`, `metadata.stop_reason` describes
the failure, and no partial model is returned. Each participant response is
limited to 2 MiB. Without the option, status responses retain their existing
shape. Results and snapshots are held in gateway memory and are lost on restart.

**Security:** model parameters and scaler statistics may reveal information
about training data. The status endpoint does not currently enforce model
authentication or export-specific authorization; restrict network access until
those controls are implemented. The optional DP stage only protects embedding
releases and does not guarantee privacy for exported models.

For the Titanic example, validate a saved status response against a separate,
labeled CSV using Python with PyTorch, NumPy and pandas installed:

To submit a new run, retrieve the models and validate them in one step:

```bash
bash scripts/test-vfl-model-export.sh
```

The script uses `temp/test.csv` and saves the completed status and model JSON
under `results/vfl-model-export/`. It starts a gateway port-forward if needed;
set `API_BASE_URL` to use an existing gateway instead. Override `VALIDATION_CSV`,
`RESULTS_DIR`, `PYTHON`, `CYCLES`, `POLL_INTERVAL_SECONDS`, or `MAX_POLLS` as
needed. It exits nonzero for failed training, missing/invalid models, validation
errors, or timeouts; it does not enforce an accuracy threshold.

To validate an existing response separately:

```bash
python scripts/validate_vfl_model.py status.json temp/test.csv
```

The command reports `rows`, `excluded_rows`, and `accuracy` as a fraction. It
uses the same age bins, title extraction and categorical features as the training
splitter, aligns to each exported feature order, and uses the exported scaler
without fitting on validation data. Rows missing `Embarked` or `Fare` are
excluded as in training; missing one-hot categories are zero-filled. An
`Unnamed: 0` CSV index is currently a training feature: validation uses that
column when present or the original row index otherwise. The supplied
`temp/test.csv` is local and is not tracked by Git.

The last reported round accuracy is training accuracy and is calculated before
the final client update; it is not an evaluation of the exported combined model.
Rebuild and deploy the API gateway, agent, `vfl-train` and `vfl-train-model`
images after these changes.

---

## Differential privacy for VFL (opt-in)

A VFL request can add a differential-privacy (DP) stage, `vfl-dp`, to each client's job. After `vfl-train` computes its embeddings, the stage clips every row to a maximum L2 norm and adds Gaussian noise, so only noised embeddings leave the client. Without the option, the job chain and results are unchanged.

Enable it in the request and set the privacy target in `data_request.data`:

```json
{
  "type": "vflTrainModelRequest",
  "user": {"id": "GUID", "userName": "requestor"},
  "dataProviders": ["clientone", "clienttwo", "clientthree", "server"],
  "data_request": {
    "type": "vflTrainModelRequest",
    "data": {"cycles": 10, "learning_rate": 0.1, "dp_epsilon": 8.0, "dp_delta": 1e-5, "dp_clip_norm": 5.0},
    "options": {"differential-privacy": true},
    "requestMetadata": {}
  }
}
```

| Field | Meaning |
|---|---|
| `options.differential-privacy` | Adds the `vfl-dp` stage to the chain. |
| `dp_epsilon` | Required. Total epsilon over all `cycles` rounds. |
| `dp_delta` | Optional, default `1e-5`. |
| `dp_clip_norm` | Optional, default `5.0`. Per-row L2 clip of the embeddings. |

The `dp_*` fields without the option, or the option without `dp_epsilon`, are rejected. Two ways to trigger a run:

```bash
# Scenario S8: very small epsilon (default 0.1), checks the run and the reported privacy budget
bash scripts/vfl-scenario-s8-differential-privacy.sh
DP_EPSILON=8 CYCLES=10 bash scripts/vfl-scenario-s8-differential-privacy.sh

# Single request without assertions (optionally DP_DELTA, DP_CLIP_NORM)
DP_EPSILON=8 CYCLES=10 bash scripts/single_request.sh
```

S8 fails unless every round trained with all three clients, each client released noised embeddings once per round, and the privacy spent after the last round equals the requested epsilon. Its final status JSON is saved under `results/vfl-scenarios/`. A very small epsilon needs very large noise (about `sigma = 1075` for `dp_epsilon=0.1`, 5 rounds and the default clip norm of 5), so accuracy stays near chance; this run checks the PET path, not utility. The other scenarios send the same request as before unless `DP_EPSILON` is set.

**How it works.** The noise scale is chosen so that releasing the embeddings once per round for `cycles` rounds stays within (`dp_epsilon`, `dp_delta`), using zCDP composition. The stage keeps a per-job count of releases and refuses to release more than `cycles`. It never forwards raw embeddings: on any error it withholds them and the run fails.

**Verification.** Before round 0 the gateway pings every client and fails the run if a client does not answer through the `vfl-dp` stage. It also rejects any client response that was not noised.

**Reported privacy.** `metadata.differential_privacy` in the run result lists the target, `sigma`, sensitivity and the privacy spent per client (`epsilon_spent_max` is the largest). Each entry in `results` has a `differential_privacy` object with the per-client budget after that round. If a run stops early, the spent epsilon is lower than the target.

**Deployment.** Build the image with `cd python && make vfl-dp` (also built by `make vfl`) and use a tag the agents resolve (`DYNAMOS_IMAGE_TAG`). The chain definition is in `configuration/etcd_launch_files/` (`microservices.json`, `requestType.json`), so etcd must be re-seeded after updating those files, as for any configuration change.

**Limitations.** The guarantee is per release of the clipped embeddings, with the privacy unit being one row (replace-one adjacency, sensitivity `2 × dp_clip_norm`). Embeddings are released every round and the models depend on earlier noised releases, so this is not a proof of end-to-end ε-DP for the whole training run. Only the client-to-server embeddings are protected, not the gradients sent back.

---

## Manual policy change

To change a policy manually, edit the relevant steward's `.eflint` agreement file and upload the changed file through the **orchestrator endpoint**. Do not use `etcdctl` for this workflow.

```text
PUT /api/v1/policyEnforcer/{steward}
Content-Type: text/plain
<body: revised complete .eflint agreement file>
```

The endpoint replaces the live agreement for that steward. The scenario scripts use the same endpoint.

### Example: exclude `clientthree`

1. Locate and make a backup of the client agreement:

```bash
cd <repository-root>

cp configuration/eflint-models/clientthree.eflint \
   configuration/eflint-models/clientthree.eflint.bak
```

2. Open `configuration/eflint-models/clientthree.eflint` in VS Code.

3. Remove the entire relation block for `requestor`, not only the `+has-relation` statement:

```eflint
+has-relation("requestor", "clientthree").
+relation-allows-request-type("requestor", "clientthree", "vflTrainModelRequest").
+relation-allows-request-type("requestor", "clientthree", "vflTrainRequest").
+relation-allows-dataset("requestor", "clientthree", "clientthreeData").
+relation-allows-archetype("requestor", "clientthree", "computeToData").
+relation-allows-compute-provider("requestor", "clientthree", "clientthree").
```

The shared agreement rules condition the `relation-allows-*` facts on `has-relation`; therefore the complete requestor relation block should be removed together.

4. Upload the edited agreement file through the orchestrator. This assumes the orchestrator port-forward is running on port `18082`:

```bash
curl -sS -X PUT \
  "http://127.0.0.1:18082/api/v1/policyEnforcer/clientthree" \
  -H "Content-Type: text/plain" \
  --data-binary "@configuration/eflint-models/clientthree.eflint"
```

A successful update returns HTTP `200`.

5. Verify the updated verdict through the policy enforcer. This assumes its port-forward is running on port `18083`:

```bash
curl -sS -X POST \
  "http://127.0.0.1:18083/api/v1/policy-enforcer/validate" \
  -H "Content-Type: application/json" \
  --data-raw '{
    "user": {"id": "GUID", "user_name": "requestor"},
    "data_providers": ["clientone", "clienttwo", "clientthree", "server"]
  }' | python3 -m json.tool
```

The expected verdict lists `clientthree` as invalid while `clientone`, `clienttwo`, and `server` remain valid.

### Effect on VFL execution

- For a **new** VFL request, the changed agreement is evaluated at admission.
- For an **active** VFL request, the change is applied before the next round starts: the orchestrator forwards the policy enforcer's new verdict to the api-gateway as soon as the update is processed. Direct edits to etcd do not trigger this; use the `PUT /policyEnforcer/{steward}` endpoint. Setting `policy_check_interval` above 0 adds a periodic full re-check as a fallback.
- Excluding `clientthree` leaves the server plus two clients, so the VFL operation may continue, as in S6.

### Restore Client 3

After the demonstration, restore the original file and upload it again:

```bash
mv configuration/eflint-models/clientthree.eflint.bak \
   configuration/eflint-models/clientthree.eflint

curl -sS -X PUT \
  "http://127.0.0.1:18082/api/v1/policyEnforcer/clientthree" \
  -H "Content-Type: text/plain" \
  --data-binary "@configuration/eflint-models/clientthree.eflint"
```

For a reintroduction during an active run, upload the restored agreement before a later policy-check boundary. The client can then be considered again at that check.


-----------------------

# Scattered Directive Energy Monitoring
### Branch: `baseline`

*This branch contains the basic configuration to deploy the pipeline, execute unsupervised experiments, analyze data, and generate plots.*

</div>

---

## Deployment 
To deploy Scattered Directive, run the following command:
```
./configuration/configure-dynamos.sh <mode>
```

where `<mode>` can be either local to deploy Scattered Directive locally or fabric for the FABRIC configuration.

## Experiments

All the executed experiments can be found in [`energy-monitoring-pipeline/experiments`](https://github.com/Apipilikas/scattered-directive-energy-monitoring/tree/baseline/energy-monitoring-pipeline/experiments) directory. To keep workspace organized, results are seperated into two distinct folders:
* [`local`](https://github.com/Apipilikas/scattered-directive-energy-monitoring/tree/baseline/energy-monitoring-pipeline/experiments/local) : contains results from local environment
* [`fabric`](https://github.com/Apipilikas/scattered-directive-energy-monitoring/tree/baseline/energy-monitoring-pipeline/experiments/fabric) : contains results from FABRIC environment

## Data Analysis

To support Data Analysis, a pipeline has been implemented that integrates both Anomaly Detection (AD) algorithm and Root Cause Analysis (RCA). You can run these steps manually or use the condensed pipeline script:

### Option A : Manual execution

* **Retrieve data** : Run the `collect_metrics.py` script to collect the metrics. Data are stored in a csv in `energy-monitoring-pipeline/output` directory.
* **Analyze data** : Run the `analyze_metrics.py -ad -rca` script to detect the anomalies and the underlying root causes. Relevant flag parameters `-ad` and `-rca` can be passed to perform anomaly detection and root cause analysis respectively. For the latter, a proper baseline dataset should be provided under the `baseline_data_metrics.csv` name.

### Option B : Automated pipeline execution

The entire metrics collection and data analysis can be run by using the following command:

```
execute_pipeline.py -cm -ad- rca
```

Relevant flag parameters `-cm`, `-ad` and `-rca` indicate collect metrics, anomaly detection and root cause analysis routine.

## Retrieve Logs

Logs can be retrieved by running the following command:

```
./scripts/retrieve_logs.sh <namespace> <pod-search> <container>
```

The parameters that should be provided are the following:
*   `namespace` : The Kubernetes namespace where the pod is located.
*   `pod-search` : The starting string/prefix of the pod's name.
*   `container` : The specific container name within the pod.

## Execute Experiments Pipeline

To execute experiments unsupervised, run the following command:

```
./scripts/execute_experiments.sh <mode>
```

where `<mode>` can be either local to deploy Scattered Directive locally or fabric for the FABRIC configuration. 

To configure the experiments, modify the `experiments_configuration.json` file. You can configure the experiment name, number of iterations, repetitions, and whether policy-aware changes are applied.

> [!WARNING] 
> We strongly recommend keeping the iterations count to 10 or fewer when running in the local environment, as the Scattered Directive can become highly unstable locally.

An example of the file is the following:

```json
[
    {
        "name": "baseline",
        "iterations": 10,
        "repetitions": 2,
        "policy_aware": false
    },
    {
        "name": "pa_baseline",
        "iterations": 10,
        "repetitions": 2,
        "policy_aware": true
    }
]
```