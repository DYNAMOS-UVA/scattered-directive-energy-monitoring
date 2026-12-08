# VFL methods: message protocol (baseline and FedBCD)

Stage 0 reference for the "VFL method per request" work.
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
| 3    | server  | `vflAggregateRequest`       | `embeddings[]`, `trainingBacktrack`                            | `gradients[]`          |
| 4a   | clients | `vflGradientDescentRequest` | `gradients`, `learning_rate`, `communication_frequency`        | (empty)                |
| 4b   | server  | `vflLocalUpdateRequest`     | `embeddings[]`, `trainingBacktrack`, `communication_frequency` | `accuracies[]`         |

- Steps 4a and 4b run in parallel (one barrier, phase `local_update`).
- Q = `communication_frequency`. Sync rounds = `cycles / Q`.
- Policy removal and reintroduction rounds are divided by Q.
- Clients: for each of the Q steps, compute the embedding again from the
  current model on the batch, then backpropagate the same (stale) gradients.
- Server `aggregate_fit`: computes gradients for the embeddings. It does NOT
  do an optimizer step and does NOT return accuracy.
- Server `vflLocalUpdateRequest`: loops `range(Q - 1)`. Each step does one
  optimizer step and records accuracy on the batch (output before the step).
- Result per round: `accuracy` (last of `accuracies`), `accuracies[]`,
  `local_steps`.

## Differences that matter for the merge

1. Client data scaling: baseline uses `fit_transform` on all rows. FedBCD fits
   the scaler on all rows and transforms the batch. With all rows selected the
   result is the same.
2. Client gradient step: baseline uses the cached embedding. FedBCD computes it
   again. With Q = 1 the result is the same (the model did not change).
3. Server aggregate: baseline steps the optimizer and returns accuracy. FedBCD
   does not. The merged server needs an explicit field to select the
   behaviour (proposal: `apply_update`, default `true` = baseline).
4. Accuracy is not comparable between methods: baseline measures the full
   training set after the step; FedBCD measures the mini-batch before the step.
5. Policy handling: `fed-bcd` uses polling (`checkPolicyUpdate`) and direct
   orchestrator calls. This branch uses the event-driven `policyWatcher`.
   Keep the event-driven version for both methods.

## Possible bugs in `fed-bcd` (to confirm)

- Server local update loops `Q - 1` times while clients do `Q` steps. With
  Q = 1 the server never updates and returns no accuracies, so the gateway
  fails the round ("server local update returned no accuracies").
- Client `vflTrainRequest` without `sample_batch_indexes` leaves the labels
  unset. The merged client must use all rows in that case.
