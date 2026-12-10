package main

import (
	"fmt"
	"sync"
)

// FedBCD defaults, as on the fed-bcd branch.
const (
	defaultCommunicationFrequency int64 = 10
	defaultSampleBatchSize        int64 = 64
)

// fedBCDMethod is FedBCD (synchronous): in each synchronization round the
// server samples a batch, the clients send embeddings of that batch, and the
// server returns gradients without a step. Then the clients and the server do
// Q local steps each, in parallel, with those (stale) gradients and embeddings.
// One round is Q cycles.
//
// Overlap-FedBCD is the same, but the local steps run in the background: the
// next round starts while they run, so its embeddings and gradients come from
// models that are up to one round old. The server returns the accuracies of the
// background steps one round later. The last round waits for its steps, so the
// run ends with all steps done.
type fedBCDMethod struct {
	neuralNetworkJob
	communicationFrequency int64 // Q
	sampleBatchSize        int64
	overlap                bool
}

func newOverlapFedBCDMethod(data map[string]any) (vflMethod, error) {
	method, err := newFedBCDMethod(data)
	if err != nil {
		return nil, err
	}
	overlap := method.(fedBCDMethod)
	overlap.overlap = true
	return overlap, nil
}

func newFedBCDMethod(data map[string]any) (vflMethod, error) {
	q, err := positiveInt(data, "communication_frequency", defaultCommunicationFrequency)
	if err != nil {
		return nil, err
	}
	batch, err := positiveInt(data, "sample_batch_size", defaultSampleBatchSize)
	if err != nil {
		return nil, err
	}
	if cycles := requestCycles(data); cycles < q {
		return nil, fmt.Errorf("fedbcd and overlap-fedbcd need cycles (%d) of at least communication_frequency (%d)", cycles, q)
	}
	return fedBCDMethod{communicationFrequency: q, sampleBatchSize: batch}, nil
}

func (m fedBCDMethod) name() string {
	if m.overlap {
		return "overlap-fedbcd"
	}
	return "fedbcd"
}

// rounds drops the cycles that do not fill a whole round.
func (m fedBCDMethod) rounds(cycles int64) int64 { return cycles / m.communicationFrequency }

func (m fedBCDMethod) roundOf(cycle int64) int64 { return cycle / m.communicationFrequency }

func (m fedBCDMethod) metadata(cycles int64) map[string]any {
	return map[string]any{
		"communication_frequency": m.communicationFrequency,
		"sample_batch_size":       m.sampleBatchSize,
		"synchronization_rounds":  m.rounds(cycles),
		"scheduled_local_steps":   m.rounds(cycles) * m.communicationFrequency,
	}
}

// runRound runs one synchronization round with the phases server_sample,
// client_forward, server_aggregate and local_update. The accuracy is the one
// of the last server step, on the batch, measured before that step. For a
// background round (overlap) it is the last step of the previous round, and -1
// in the first round.
func (m fedBCDMethod) runRound(r vflRound) (vflRoundResult, error) {
	result := vflRoundResult{}
	clientOrder := sortedClients(r.clients)

	sample := startPhase("server_sample")
	result.phases = append(result.phases, sample)
	body, err := messageBody(r.dataRequest, "vflSampleBatchRequest", map[string]any{
		"sample_batch_size": m.sampleBatchSize,
	})
	if err != nil {
		sample.finish()
		return result, err
	}
	response, err := sendToServer(sample, r.serverAuth, r.serverUrl, body)
	sample.finish()
	if err != nil {
		return result, fmt.Errorf("server sample: %w", err)
	}
	fields := response.GetData().GetFields()
	if message := fields["error"].GetStringValue(); message != "" {
		return result, fmt.Errorf("server sample: %s", message)
	}
	indexes := fields["sample_batch_indexes"].GetStringValue()
	if indexes == "" {
		return result, fmt.Errorf("server sample returned no indexes")
	}

	forward := startPhase("client_forward")
	result.phases = append(result.phases, forward)
	embeddings, dpReports, err := collectEmbeddings(forward, r.dataRequest, r.clients, clientOrder,
		map[string]any{"sample_batch_indexes": indexes}, r.dp)
	forward.finish()
	result.dpReports = dpReports
	if err != nil {
		return result, err
	}

	aggregate := startPhase("server_aggregate")
	result.phases = append(result.phases, aggregate)
	body, err = messageBody(r.dataRequest, "vflAggregateRequest", map[string]any{
		"embeddings":           embeddings,
		"trainingBacktrack":    r.trainingBacktrack,
		"sample_batch_indexes": indexes,
		"apply_update":         false,
	})
	if err != nil {
		aggregate.finish()
		return result, err
	}
	response, err = sendToServer(aggregate, r.serverAuth, r.serverUrl, body)
	aggregate.finish()
	if err != nil {
		return result, fmt.Errorf("server aggregate: %w", err)
	}
	gradients, err := serverGradients(response, len(clientOrder))
	if err != nil {
		return result, err
	}

	// The clients and the server do their local steps at the same time. Both
	// bodies are made first, because the messages share the data request.
	// In a background round (overlap), the messages only start the steps.
	inBackground := m.overlap && !r.last
	local := startPhase("local_update")
	result.phases = append(result.phases, local)
	defer local.finish()
	clientMessages, err := clientBodies(r.dataRequest, clientOrder, "vflGradientDescentRequest", func(index int) map[string]any {
		return map[string]any{
			"gradients":               gradients[index],
			"learning_rate":           r.learningRate,
			"communication_frequency": m.communicationFrequency,
			"async_update":            inBackground,
		}
	})
	if err != nil {
		return result, err
	}
	serverMessage, err := messageBody(r.dataRequest, "vflLocalUpdateRequest", map[string]any{
		"communication_frequency": m.communicationFrequency,
		"async_update":            inBackground,
	})
	if err != nil {
		return result, err
	}

	var wg sync.WaitGroup
	var clientErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, clientErr = sendToClients(local, r.clients, clientOrder, clientMessages, false)
	}()
	response, err = sendToServer(local, r.serverAuth, r.serverUrl, serverMessage)
	wg.Wait()
	local.finish()
	if err != nil {
		return result, fmt.Errorf("server local update: %w", err)
	}
	if clientErr != nil {
		return result, fmt.Errorf("client local update: %w", clientErr)
	}

	return m.localUpdateResult(result, r, responseNumbers(response, "accuracies"),
		responseNumbers(response, "previous_accuracies"))
}

// localUpdateResult adds the server's accuracies to the round result. accuracies
// are the steps of this round (none in a background round). previous are the
// background steps of the previous round (overlap only).
func (m fedBCDMethod) localUpdateResult(result vflRoundResult, r vflRound, accuracies, previous []float64) (vflRoundResult, error) {
	result.extra = map[string]any{"accuracies": accuracies, "local_steps": len(accuracies)}
	if m.overlap {
		result.extra["previous_round_accuracies"] = previous
	}

	switch {
	case len(accuracies) > 0:
		result.accuracy = accuracies[len(accuracies)-1]
	case !m.overlap || r.last:
		return result, fmt.Errorf("server local update returned no accuracies")
	case len(previous) > 0:
		result.accuracy = previous[len(previous)-1]
	case r.index == 0:
		result.accuracy = -1
	default:
		return result, fmt.Errorf("server returned no accuracies for round %d", r.index-1)
	}
	return result, nil
}
