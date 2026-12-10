package main

import (
	"fmt"
	"sort"
)

// baselineMethod is the original VFL training: in each round the clients
// send embeddings, the server does one update and returns gradients, and
// the clients do one update. One round is one cycle.
type baselineMethod struct{ neuralNetworkJob }

func newBaselineMethod(map[string]any) (vflMethod, error) { return baselineMethod{}, nil }

func (baselineMethod) name() string { return "baseline" }

func (baselineMethod) rounds(cycles int64) int64 { return cycles }

func (baselineMethod) roundOf(cycle int64) int64 { return cycle }

func (baselineMethod) metadata(int64) map[string]any { return nil }

// runRound runs one baseline round with the phases client_forward,
// server_aggregate and client_update. The phases are returned also on error.
func (baselineMethod) runRound(r vflRound) (vflRoundResult, error) {
	result := vflRoundResult{}
	clientOrder := sortedClients(r.clients)

	forward := startPhase("client_forward")
	result.phases = append(result.phases, forward)
	embeddings, dpReports, err := collectEmbeddings(forward, r.dataRequest, r.clients, clientOrder, nil, r.dp)
	forward.finish()
	result.dpReports = dpReports
	if err != nil {
		return result, err
	}

	aggregate := startPhase("server_aggregate")
	result.phases = append(result.phases, aggregate)
	body, err := messageBody(r.dataRequest, "vflAggregateRequest", map[string]any{
		"embeddings":        embeddings,
		"trainingBacktrack": r.trainingBacktrack,
	})
	if err != nil {
		aggregate.finish()
		return result, err
	}
	response, err := sendToServer(aggregate, r.serverAuth, r.serverUrl, body)
	aggregate.finish()
	if err != nil {
		return result, fmt.Errorf("server aggregate: %w", err)
	}

	accuracy, ok := response.GetData().AsMap()["accuracy"].(float64)
	if !ok {
		return result, fmt.Errorf("server returned no accuracy")
	}
	result.accuracy = accuracy
	gradients, err := serverGradients(response, len(clientOrder))
	if err != nil {
		return result, err
	}

	update := startPhase("client_update")
	result.phases = append(result.phases, update)
	defer update.finish()
	bodies, err := clientBodies(r.dataRequest, clientOrder, "vflGradientDescentRequest", func(index int) map[string]any {
		return map[string]any{
			"gradients":     gradients[index],
			"learning_rate": r.learningRate,
		}
	})
	if err != nil {
		return result, err
	}
	if _, err := sendToClients(update, r.clients, clientOrder, bodies, false); err != nil {
		return result, fmt.Errorf("client update: %w", err)
	}

	return result, nil
}

// sortedClients fixes the client order: embedding i and gradient i must belong
// to the same client, and each client keeps its column slot across rounds.
func sortedClients(clients map[string]string) []string {
	order := make([]string, 0, len(clients))
	for auth := range clients {
		order = append(order, auth)
	}
	sort.Strings(order)
	return order
}
