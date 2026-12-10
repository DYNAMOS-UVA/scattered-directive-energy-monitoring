package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"

	pb "github.com/Jorrit05/DYNAMOS/pkg/proto"
)

// Helpers to send the messages of a VFL round. They share one data request
// map, as the training loop always did: each message sets its type and, when
// data is not nil, its data, and is marshalled before the next one changes it.

func agentEndpoint(url string, target string) string {
	return fmt.Sprintf("http://%s:8080/agent/v1/vflTrainRequest/%s", url, target)
}

// messageBody sets the message type and data on the data request and marshals
// it. A nil data keeps the data of the previous message.
func messageBody(dataRequest map[string]any, messageType string, data map[string]any) ([]byte, error) {
	dataRequest["type"] = messageType
	if data != nil {
		dataRequest["data"] = data
	}

	body, err := json.Marshal(dataRequest)
	if err != nil {
		return nil, fmt.Errorf("marshal %s: %w", messageType, err)
	}
	return body, nil
}

// clientBodies makes one message per client, in clientOrder. dataFor returns
// the data of the client at an index (nil keeps the previous data).
func clientBodies(dataRequest map[string]any, clientOrder []string, messageType string, dataFor func(index int) map[string]any) ([][]byte, error) {
	bodies := make([][]byte, len(clientOrder))
	for index := range clientOrder {
		body, err := messageBody(dataRequest, messageType, dataFor(index))
		if err != nil {
			return nil, err
		}
		bodies[index] = body
	}
	return bodies, nil
}

// sendToClients sends the bodies to the clients in parallel and waits for all.
// It returns the parsed responses by client (lower case); a client that fails
// has no entry, and its error is in the returned error. With resolve, the
// client URL is resolved to an IP first.
func sendToClients(phase *phaseRecorder, clients map[string]string, clientOrder []string, bodies [][]byte, resolve bool) (map[string]*pb.MicroserviceCommunication, error) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	responses := map[string]*pb.MicroserviceCommunication{}
	var errs []error

	for index, auth := range clientOrder {
		url := clients[auth]
		target := strings.ToLower(auth)

		if resolve {
			if ips, err := net.LookupIP(url); err == nil && len(ips) != 0 {
				url = ips[0].String()
			}
		}

		wg.Add(1)
		go func(body []byte) {
			defer wg.Done()

			response, err := sendAndParse(phase, target, agentEndpoint(url, target), body)
			if err != nil {
				logger.Sugar().Errorf("Error in %s with client %s: %v", phase.name, auth, err)
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", auth, err))
				mu.Unlock()
				return
			}

			mu.Lock()
			responses[target] = response
			mu.Unlock()
		}(bodies[index])
	}

	wg.Wait()
	return responses, errors.Join(errs...)
}

// sendToServer sends one body to the server and returns the parsed response.
func sendToServer(phase *phaseRecorder, serverAuth string, serverUrl string, body []byte) (*pb.MicroserviceCommunication, error) {
	target := strings.ToLower(serverAuth)
	return sendAndParse(phase, target, agentEndpoint(serverUrl, target), body)
}

func sendAndParse(phase *phaseRecorder, target string, endpoint string, body []byte) (*pb.MicroserviceCommunication, error) {
	responseData, err := phase.send(target, endpoint, body)
	if err != nil {
		return nil, err
	}

	response := &pb.MicroserviceCommunication{}
	if err := json.Unmarshal([]byte(responseData), response); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}
	// A service reports a failed training step in data.training_error.
	if message := response.GetData().GetFields()["training_error"].GetStringValue(); message != "" {
		return response, fmt.Errorf("training failed: %s", message)
	}
	return response, nil
}

// collectEmbeddings sends vflTrainRequest to every client and returns the
// embeddings in clientOrder. With dp set, a response only counts if the vfl-dp
// stage noised it, and the stage's per-client report is returned.
func collectEmbeddings(phase *phaseRecorder, dataRequest map[string]any, clients map[string]string, clientOrder []string, data map[string]any, dp *dpConfig) ([]string, map[string]dpClientReport, error) {
	if dp != nil {
		merged := dp.requestData()
		for key, value := range data {
			merged[key] = value
		}
		data = merged
	}

	bodies, err := clientBodies(dataRequest, clientOrder, "vflTrainRequest", func(int) map[string]any { return data })
	if err != nil {
		return nil, nil, err
	}

	// A failed client shows as a missing embedding below.
	responses, _ := sendToClients(phase, clients, clientOrder, bodies, true)

	embeddings := []string{}
	dpReports := map[string]dpClientReport{}
	for _, auth := range clientOrder {
		target := strings.ToLower(auth)
		response, ok := responses[target]
		if !ok {
			continue
		}

		if dp != nil {
			report, err := parseDPReport(response.Metadata)
			if err != nil {
				logger.Sugar().Errorf("Rejecting response from client %s, differential privacy not applied: %v", target, err)
				continue
			}
			dpReports[target] = report
		}

		embedding := response.GetData().GetFields()["embeddings"].GetStringValue()
		if embedding == "" {
			logger.Sugar().Errorf("No embeddings in the response of client %s.", target)
			continue
		}
		embeddings = append(embeddings, embedding)
	}

	if len(embeddings) != len(clientOrder) {
		return nil, dpReports, fmt.Errorf("expected embeddings from %d clients, got %d", len(clientOrder), len(embeddings))
	}
	return embeddings, dpReports, nil
}

// serverGradients returns the gradients of a server response, one per client.
func serverGradients(response *pb.MicroserviceCommunication, clients int) ([]string, error) {
	gradients := responseStrings(response, "gradients")
	if len(gradients) != clients {
		return nil, fmt.Errorf("server returned %d gradients for %d clients", len(gradients), clients)
	}
	for _, gradient := range gradients {
		if gradient == "" {
			return nil, fmt.Errorf("server returned an invalid gradient")
		}
	}
	return gradients, nil
}

// responseStrings returns a list field of a response as strings.
func responseStrings(response *pb.MicroserviceCommunication, field string) []string {
	values := []string{}
	for _, value := range response.GetData().GetFields()[field].GetListValue().GetValues() {
		values = append(values, value.GetStringValue())
	}
	return values
}

// responseNumbers returns a list field of a response as numbers.
func responseNumbers(response *pb.MicroserviceCommunication, field string) []float64 {
	values := []float64{}
	for _, value := range response.GetData().GetFields()[field].GetListValue().GetValues() {
		values = append(values, value.GetNumberValue())
	}
	return values
}
