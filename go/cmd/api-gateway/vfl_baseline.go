package main

import (
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"

	pb "github.com/Jorrit05/DYNAMOS/pkg/proto"
)

// baselineMethod is the original VFL training: in each round the clients
// send embeddings, the server does one update and returns gradients, and
// the clients do one update. One round is one cycle.
type baselineMethod struct{}

func (baselineMethod) name() string { return "baseline" }

func (baselineMethod) rounds(cycles int64) int64 { return cycles }

func (baselineMethod) roundOf(cycle int64) int64 { return cycle }

func (baselineMethod) runRound(r vflRound) (vflRoundResult, error) {
	accuracy, phases, dpReports, err := runBaselineRound(r.dataRequest, r.clients, r.serverAuth, r.serverUrl, r.learningRate, r.trainingBacktrack, r.dp)
	return vflRoundResult{accuracy: accuracy, phases: phases, dpReports: dpReports}, err
}

// runBaselineRound runs one baseline VFL round and returns the recorded phases
// (client_forward, server_aggregate, client_update), including partial ones on error.
// With dp set, a client response only counts if the vfl-dp stage noised it, and the
// stage's per-client report is returned.
func runBaselineRound(dataRequest map[string]any, clients map[string]string, serverAuth string, serverUrl string, learning_rate float64, trainingBacktrack int64, dp *dpConfig) (float64, []*phaseRecorder, map[string]dpClientReport, error) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	responses := map[string]string{}
	dpReports := map[string]dpClientReport{}
	var phases []*phaseRecorder

	forward := startPhase("client_forward")
	phases = append(phases, forward)
	defer forward.finish()

	// Fixed client order: embedding i and gradient i must belong to the same client,
	// and each client must keep its column slot across rounds and resizes.
	clientOrder := make([]string, 0, len(clients))
	for auth := range clients {
		clientOrder = append(clientOrder, auth)
	}
	sort.Strings(clientOrder)

	for auth, url := range clients {

		logger.Sugar().Info("Sending training request to client: ", auth, " at url: ", url)

		wg.Add(1)
		target := strings.ToLower(auth)

		ips, err := net.LookupIP(url)
		if err == nil && len(ips) != 0 {
			url = ips[0].String()
		}

		endpoint := fmt.Sprintf("http://%s:8080/agent/v1/vflTrainRequest/%s", url, target)

		dataRequest["type"] = "vflTrainRequest"
		if dp != nil {
			dataRequest["data"] = dp.requestData()
		}

		dataRequestJson, err := json.Marshal(dataRequest)
		if err != nil {
			logger.Sugar().Errorf("Error marshalling combined data: %v", err)
			return 0., phases, nil, err
		}

		go func(tgt string) {
			responseData, err := forward.send(tgt, endpoint, dataRequestJson)

			if err != nil {
				logger.Sugar().Errorf("Error sending data from client:", auth, "| Error: ", "%v", err)
			} else {
				responseJson := &pb.MicroserviceCommunication{}
				err = json.Unmarshal([]byte(responseData), responseJson)

				if err != nil {
					logger.Sugar().Error("Unmarshalling response did not go well: ", err)
				}

				var report dpClientReport
				dpApplied := true
				if dp != nil {
					report, err = parseDPReport(responseJson.Metadata)
					if err != nil {
						logger.Sugar().Errorf("Rejecting response from client %s, differential privacy not applied: %v", tgt, err)
						dpApplied = false
					}
				}

				dataJson := responseJson.Data.AsMap()
				embeddings, ok := dataJson["embeddings"].(string)

				if !ok {
					logger.Sugar().Error("No embeddings found in the return data.")
					embeddings = ""
					// TODO: Handle disagreements?
				}

				logger.Sugar().Info("Received training response from client: ", auth, " at url: ", url)

				if dpApplied {
					mu.Lock()
					responses[tgt] = embeddings
					if dp != nil {
						dpReports[tgt] = report
					}
					mu.Unlock()
				}
			}

			wg.Done()
		}(target)
	}

	wg.Wait()
	forward.finish()

	if len(responses) != len(clients) {
		logger.Sugar().Errorf("Expected %d responses, but got %d", len(clients), len(responses))

		return 0., phases, dpReports, fmt.Errorf("One or more clients failed to respond during training round")
	}

	aggregate := startPhase("server_aggregate")
	phases = append(phases, aggregate)
	defer aggregate.finish()

	target := strings.ToLower(serverAuth)
	logger.Sugar().Info("Sending training request to server: ", target, " at url: ", serverUrl)

	endpoint := fmt.Sprintf("http://%s:8080/agent/v1/vflTrainRequest/%s", serverUrl, target)

	dataRequest["type"] = "vflAggregateRequest"

	// note: changed this to be dynamic based on the clients available
	// dataRequest["data"] = map[string]any{
	// 	"embeddings": []string{responses["clientone"], responses["clienttwo"], responses["clientthree"]},
	// }
	// Collect embeddings from all clients
	embeddingList := []string{}
	for _, approved_client := range clientOrder {
		if emb, ok := responses[strings.ToLower(approved_client)]; ok {
			embeddingList = append(embeddingList, emb)
		}
	}

	// Prepare data for aggregation
	dataRequest["type"] = "vflAggregateRequest"
	dataRequest["data"] = map[string]any{
		"embeddings":        embeddingList,
		"trainingBacktrack": trainingBacktrack,
	}

	dataRequestJson, err := json.Marshal(dataRequest)
	if err != nil {
		logger.Sugar().Errorf("Error marshalling combined data: %v", err)
		return 0., phases, dpReports, err
	}

	responseData, error := aggregate.send(target, endpoint, dataRequestJson)
	if error != nil {
		logger.Sugar().Errorf("Error sending data to the server, %v", error)
	}

	serverResponse := &pb.MicroserviceCommunication{}
	err = json.Unmarshal([]byte(responseData), serverResponse)

	if err != nil {
		logger.Sugar().Error("Unmarshalling response did not go well: ", err)
	}

	accuracy := serverResponse.Data.GetFields()["accuracy"].GetNumberValue()
	gradientList := serverResponse.Data.GetFields()["gradients"].GetListValue().GetValues()

	gradients := []string{}
	for _, val := range gradientList {
		gradients = append(gradients, val.GetStringValue())
	}

	aggregate.finish()

	if len(gradients) != len(clientOrder) {
		return accuracy, phases, dpReports, fmt.Errorf("server returned %d gradients for %d clients", len(gradients), len(clientOrder))
	}

	update := startPhase("client_update")
	phases = append(phases, update)
	defer update.finish()

	for index, auth := range clientOrder {
		url := clients[auth]
		wg.Add(1)
		target := strings.ToLower(auth)
		endpoint := fmt.Sprintf("http://%s:8080/agent/v1/vflTrainRequest/%s", url, target)

		dataRequest["type"] = "vflGradientDescentRequest"
		dataRequest["data"] = map[string]any{
			"gradients":     gradients[index],
			"learning_rate": learning_rate,
		}

		logger.Sugar().Info("Sending gradient descent request to client: ", auth, " at url: ", url)

		dataRequestJson, err := json.Marshal(dataRequest)
		if err != nil {
			logger.Sugar().Errorf("Error marshalling combined data: %v", err)
			return 0., phases, dpReports, err
		}

		go func() {
			response, err := update.send(target, endpoint, dataRequestJson)
			if err != nil {
				logger.Sugar().Error("Error sending data from client:", auth, " | Error: ", err, ", received: ", response)
			}

			logger.Sugar().Info("Received gradient descent response from client: ", auth, " at url: ", url)

			wg.Done()
		}()
	}

	wg.Wait()
	update.finish()

	return accuracy, phases, dpReports, nil
}
