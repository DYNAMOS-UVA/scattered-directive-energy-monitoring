# VFL methods: message protocol (baseline, FedBCD, overlap-FedBCD and fedEncrypt)

Reference for the "VFL method per request" work.
Sources: this branch (baseline, from `baseline-eflint-2`) and `origin/fed-bcd`.

All messages go from the api-gateway to
`http://<agent>:8080/agent/v1/vflTrainRequest/<agent>`.
The `type` field of the data request selects the handler.

## Baseline: one round

| Step | Target  | Message type                | Data sent                                  | Data returned            |
|------|---------|-----------------------------|--------------------------------------------|--------------------------|
| 1    | clients | `vflTrainRequest`           | (none)                                     | `embeddings`             |
| 2    | server  | `vflAggregateRequest`       | `embeddings[]`, `trainingBacktrack`        | `accuracy`, `gradients[]`|
| 3    | clients | `vflGradientDescentRequest` | `gradients`, `learning_rate`               | (empty)                  |

- Clients use all their rows. The server uses all labels.
- Server `aggregate_fit` does one optimizer step, then computes accuracy on the
  full training set (after the step).
- One round = one local step. Round count = `cycles`.

## FedBCD: one synchronization round

| Step | Target  | Message type                | Data sent                                                      | Data returned          |
|------|---------|-----------------------------|----------------------------------------------------------------|------------------------|
| 1    | server  | `vflSampleBatchRequest`     | `sample_batch_size`                                            | `sample_batch_indexes` |
| 2    | clients | `vflTrainRequest`           | `sample_batch_indexes`                                         | `embeddings`           |
| 3    | server  | `vflAggregateRequest`       | `embeddings[]`, `trainingBacktrack`, `sample_batch_indexes`, `apply_update: false` | `gradients[]` |
| 4a   | clients | `vflGradientDescentRequest` | `gradients`, `learning_rate`, `communication_frequency`        | (empty)                |
| 4b   | server  | `vflLocalUpdateRequest`     | `communication_frequency`                                      | `accuracies[]`         |

- Steps 4a and 4b run in parallel (one barrier, phase `local_update`).
- Q = `communication_frequency`. Sync rounds = `cycles / Q`.
- Policy removal and reintroduction rounds are divided by Q.
- Clients: for each of the Q steps, compute the embedding again from the
  current model on the batch, then backpropagate the same (stale) gradients.
- Server `aggregate_fit`: computes gradients for the embeddings. It does NOT
  do an optimizer step and does NOT return accuracy.
- Server `vflLocalUpdateRequest`: runs local steps. Each step does one
  optimizer step and records accuracy on the batch (output before the step).
- Result per round: `accuracy` (last of `accuracies`), `accuracies[]`,
  `local_steps`.

## Differences that matter for the merge

1. Client data scaling: baseline uses `fit_transform` on all rows. FedBCD fits
   the scaler on all rows and transforms the batch. With all rows selected the
   result is the same. A request without `sample_batch_indexes` must use all
   rows.
2. Client gradient step: baseline uses the cached embedding. FedBCD computes it
   again. With Q = 1 the result is the same (the model did not change).
3. Server aggregate: baseline steps the optimizer and returns accuracy. FedBCD
   does not. The merged server selects this with `apply_update` (default
   `true` = baseline).
4. Accuracy is not comparable between methods: baseline measures the full
   training set after the step; FedBCD measures the mini-batch before the step.
5. Policy handling: `fed-bcd` uses polling (`checkPolicyUpdate`) and direct
   orchestrator calls. This branch uses the event-driven `policyWatcher`.
   Keep the event-driven version for both methods.


## Merged services

One `vfl-train` and one `vfl-train-model` image serve both methods. A field
that is not sent keeps the baseline behaviour:

| Field                     | Message                                          | Absent means       |
|---------------------------|--------------------------------------------------|--------------------|
| `sample_batch_indexes`    | `vflTrainRequest`, `vflAggregateRequest`         | all rows           |
| `communication_frequency` | `vflGradientDescentRequest`, `vflLocalUpdateRequest` | 1 step         |
| `apply_update`            | `vflAggregateRequest`                            | `true` (baseline)  |
| `async_update`            | `vflGradientDescentRequest`, `vflLocalUpdateRequest` | `false` (wait for the steps) |

- The server does not keep the sampled rows between messages: each
  `vflAggregateRequest` selects its labels from `sample_batch_indexes`. So a
  baseline job after a FedBCD job uses all labels again.
- The server keeps the embeddings of the last `vflAggregateRequest` for
  `vflLocalUpdateRequest`, so that message does not send them again.
- `sample_batch_size` must be between 1 and the number of rows. Otherwise the
  reply has an `error` field and no indexes.

## Overlap-FedBCD

`data.vfl_method: "overlap-fedbcd"`. The messages of a round are the same as
FedBCD. The difference is in the `local_update` phase:

- Every round except the last sends `async_update: true`. The clients and the
  server start their Q local steps in a background thread and reply at once.
  The next round starts while the steps run, so its embeddings and gradients
  come from models that are up to one round old.
- A service waits for its previous background steps before it starts new ones,
  so the models are never more than one round old.
- The last round sends `async_update: false`, so the job ends with all steps
  done. Shutdown also waits for background steps.
- Every `vflLocalUpdateRequest` reply has `previous_accuracies`: the accuracies
  of the background steps of the previous round (empty when there were none).
  In a background round, `accuracies` is empty.
- Round results: `previous_round_accuracies` holds the previous round's server
  steps. The round `accuracy` is the last of those, `-1` in round 0, and the
  last step of the round itself in the last round.
- The services use a lock, so a forward pass and a background step do not
  use the model at the same time. When the number of clients changes, the
  server waits for the background steps before it changes the model.

## fedEncrypt

`data.vfl_method: "fedencrypt"` is VFL with functional encryption (FedV): a
logistic regression that no party can read the data of another party from.
It uses other services than the methods above, so it is a different job:

- **Request type.** The user still sends `vflTrainModelRequest`. The gateway
  asks the policy enforcer for `vflEncryptedTrainModelRequest`. That request
  type requires `vfl-aggregator`, `vfl-authority` and `vfl-party`, so the agents
  start these services instead of `vfl-train` and `vfl-train-model`. Each
  service handles the messages for its own steward and relays the others.
- **Helper stewards.** The job needs two more agents: `aggregator` and
  `authority`. The gateway adds them to the data providers, so the request body
  is the same for all methods. They are never clients. Without both of them the
  job is refused, and the job stops when a policy change removes one of them.
- **Parties.** The clients (sorted) and then the server. The clients hold the
  features, the server holds the labels (`outcomeData.csv`).
- **Not supported:** differential privacy and `export_models`. The request is
  refused with HTTP 400.

Key setup (phase `key_setup`), in the first round and again in each round where
the set of parties changed (for example after a policy change):

| Step | To | Message | Sends | Returns |
|------|----|---------|-------|---------|
| 1 | authority | `vflInitializeRequest` | `parties_size`, `batch_size` | `mife_encryption_keys` (one per party), `mife_public_key`, `sife_public_key` |
| 2 | each party | `vflInitializeRequest` | its `mife_encryption_key`, `sife_public_key` | `features_size` (0 for the server) |
| 3 | aggregator | `vflInitializeRequest` | `parties_size`, `batch_size`, both public keys, `parties_features`, `learning_rate` | `weights` (one per client) |

The aggregator keeps the weights of the clients it already knows, so a client
that stays keeps its learned weights when the keys change.

One round (one cycle):

| Phase | To | Message | Sends | Returns |
|-------|----|---------|-------|---------|
| `server_sample` | server | `vflSampleBatchRequest` | `sample_batch_size` | `sample_batch_indexes` |
| `party_encrypt` | each party | `vflExtractCiphertextsRequest` | `sample_batch_indexes`, `weights` (clients only) | `feature_dimension`, `sample_dimension` (clients only) |
| `authority_feature_keys` | authority | `vflMIFEDKGenerationRequest` | - | `dks_features_mife` |
| `aggregator_features` | aggregator | `vflFeaturesDecryptionRequest` | `dks_features_mife`, `encrypted_features_dimension` | `decrypted_features_dimension` |
| `server_error` | server | `vflCalculateAccuracyRequest` | `decrypted_features_dimension` | `batch_accuracy`, `batch_loss`, `logistic_error` |
| `authority_sample_key` | authority | `vflSIFEDKGenerationRequest` | `logistic_error` | `dk_samples_sife` |
| `aggregator_update` | aggregator | `vflSamplesDecryptionRequest` | `dk_samples_sife`, `encrypted_samples_dimension` | `weights` |

- `sample_batch_size` defaults to 64 and must be between 1 and the number of
  rows. `learning_rate` goes to the aggregator.
- Round results: `accuracy` is the batch accuracy before the update (in %),
  plus `batch_loss` and `key_setup` (true when the round made new keys).
- A service that fails replies with `training_error`, and the round fails.
