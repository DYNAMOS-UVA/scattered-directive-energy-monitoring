// This file contains the handlers for the requests that the API Gateway receives from the client
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Jorrit05/DYNAMOS/pkg/api"
	"github.com/Jorrit05/DYNAMOS/pkg/lib"
	pb "github.com/Jorrit05/DYNAMOS/pkg/proto"
	"github.com/google/uuid"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.opencensus.io/trace"
)

const (
	StatusPending = "pending"
	StatusDone    = "done"
	StatusFailed  = "failed"
)

var (
	activeJobID      string
	activeJobLock    sync.Mutex   // to allow only 1 active job at any time
	trainingRequests = sync.Map{} // map[string]TrainingRequestData
)

type TrainingRequestData struct {
	Status   string
	Results  []map[string]any
	Metadata map[string]any
	Models   *exportedModels
	// add more fields as needed
}

func getTrainingStatusHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		logger.Sugar().Info("Starting getTrainingStatusHandler")
		requestID := r.URL.Query().Get("id")
		v, ok := trainingRequests.Load(requestID)
		if !ok {
			http.Error(w, "Request ID not found", http.StatusNotFound)
			return
		}

		logger.Sugar().Debug("Found training request: ", requestID)
		reqData := v.(TrainingRequestData)
		resp := map[string]any{
			"request_id": requestID,
			"status":     reqData.Status,
			"metadata":   reqData.Metadata,
			"results":    reqData.Results,
		}
		if reqData.Models != nil {
			resp["models"] = reqData.Models
		}
		respBytes, _ := json.MarshalIndent(resp, "", "    ")
		w.WriteHeader(http.StatusOK)
		w.Write(respBytes)
	}
}

func requestHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		activeJobLock.Lock()
		defer activeJobLock.Unlock()

		// Check for existing active job
		if activeJobID != "" {
			v, _ := trainingRequests.Load(activeJobID)
			reqData := v.(TrainingRequestData)
			resp := map[string]any{
				"error":             "A training job is already in progress.",
				"active_request_id": activeJobID,
				"active_status":     reqData.Status,
			}
			respBytes, _ := json.Marshal(resp)
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write(respBytes)
			return
		}

		// Parse the request body
		body, err := api.GetRequestBody(w, r, serviceName)
		if err != nil {
			return
		}

		var apiReqApproval api.RequestApproval
		if err := json.Unmarshal(body, &apiReqApproval); err != nil {
			logger.Sugar().Errorf("Error unmMarshalling get apiReqApproval: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		userPb := &pb.User{
			Id:       apiReqApproval.User.Id,
			UserName: apiReqApproval.User.UserName,
		}

		var dataRequestInterface map[string]any
		if err := json.Unmarshal(apiReqApproval.DataRequest, &dataRequestInterface); err != nil {
			logger.Sugar().Errorf("Error unmarhsalling get request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		dataRequestOptions := &api.DataRequestOptions{}
		dataRequestOptions.Options = make(map[string]bool)
		if err := json.Unmarshal(apiReqApproval.DataRequest, &dataRequestOptions); err != nil {
			logger.Sugar().Errorf("Error unmMarshalling get apiReqApproval: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		// Accept new job
		requestID := uuid.New().String()
		activeJobID = requestID
		reqData := TrainingRequestData{
			Status: StatusPending,
			Metadata: map[string]any{
				"created_at": time.Now().Format(time.RFC3339),
			},
			Results: []map[string]any{},
		}
		trainingRequests.Store(requestID, reqData)

		resp := map[string]any{
			"request_id": requestID,
			"status":     StatusPending,
		}

		logger.Sugar().Info("Accepted new job with id: ", activeJobID)

		dataRequestInterface["user"] = userPb

		// Create protobuf struct for the req approval flow
		protoRequest := &pb.RequestApproval{
			Type:             apiReqApproval.Type,
			User:             userPb,
			DataProviders:    apiReqApproval.DataProviders,
			DestinationQueue: "policyEnforcer-in",
			Options:          dataRequestOptions.Options,
		}

		respBytes, _ := json.Marshal(resp)
		w.WriteHeader(http.StatusAccepted)
		w.Write(respBytes)

		// ---- TRIGGER TRAINING IN BACKGROUND ----
		go func() {
			startTraining(protoRequest, dataRequestInterface, apiReqApproval, r, requestID)
		}()

	}
}

func startTraining(protoRequest *pb.RequestApproval, dataRequestInterface map[string]any, apiReqApproval api.RequestApproval, r *http.Request, requestID string) {
	logger.Debug("Starting training process...")

	// Subscribe before the approval is requested so no policy change is missed
	var policyWatch *policyWatcher
	if apiReqApproval.Type == "vflTrainModelRequest" {
		policyWatch = registerPolicyWatcher(protoRequest.User.UserName)
		defer unregisterPolicyWatcher(protoRequest.User.UserName, policyWatch)
	}

	// Requests may take up to 10 minutes now
	ctxWithTimeout, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()

	// Start a new span with the context that has a timeout
	ctx, span := trace.StartSpan(ctxWithTimeout, "requestApprovalHandler")
	defer span.End()

	// Create a channel to receive the response
	responseChan := make(chan validation)

	requestApprovalMutex.Lock()
	requestApprovalMap[protoRequest.User.Id] = responseChan
	requestApprovalMutex.Unlock()

	approvalStart := time.Now()
	_, err := c.SendRequestApproval(ctx, protoRequest)
	if err != nil {
		logger.Sugar().Errorf("error in sending requestapproval: %v", err)
	}

	select {
	case validationStruct := <-responseChan:
		approvalDuration := time.Since(approvalStart)
		msg := validationStruct.response

		logger.Sugar().Infof("Received response, %s", msg.Type)
		if msg.Type != "requestApprovalResponse" {
			logger.Sugar().Errorf("Unexpected message received, type: %s", msg.Type)
			// http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}

		requestMetadata := &pb.RequestMetadata{
			JobId: msg.JobId,
		}
		dataRequestInterface["requestMetadata"] = requestMetadata

		logger.Sugar().Infof("Data Prepared jsonData: %s", dataRequestInterface)

		var response []byte

		if apiReqApproval.Type == "vflTrainModelRequest" {
			if admitted, reason := vflPolicyAdmits(msg.AuthorizedProviders); !admitted {
				logger.Sugar().Errorf("VFL request rejected: %s", reason)
				rejectTrainingRequest(requestID)
				return
			}

			ctxWithoutCancel := context.WithoutCancel(r.Context())
			response = runVFLTraining(dataRequestInterface, msg.AuthorizedProviders, msg.JobId, ctxWithoutCancel, requestID, approvalDuration, policyWatch)

		} else {
			// Marshal the combined data back into JSON for forwarding
			dataRequestJson, err := json.Marshal(dataRequestInterface)
			if err != nil {
				logger.Sugar().Errorf("Error marshalling combined data: %v", err)
				return
			}

			response = sendDataToAuthProviders(dataRequestJson, msg.AuthorizedProviders, apiReqApproval.Type, msg.JobId)
		}

		// w.WriteHeader(http.StatusOK)
		// w.Write(response)
		logger.Sugar().Info("Training process completed for request id: ", requestID)
		logger.Sugar().Info("Response: ", string(response))
		return

	case <-ctx.Done():
		// http.Error(w, "Request timed out", http.StatusRequestTimeout)
		return
	}

}

// runVFLTrainingRound runs one VFL round and returns the recorded phases
// (client_forward, server_aggregate, client_update), including partial ones on error.
// With dp set, a client response only counts if the vfl-dp stage noised it, and the
// stage's per-client report is returned.
func runVFLTrainingRound(dataRequest map[string]any, clients map[string]string, serverAuth string, serverUrl string, learning_rate float64, trainingBacktrack int64, dp *dpConfig) (float64, []*phaseRecorder, map[string]dpClientReport, error) {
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
					wg.Done()
					return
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

				dataJson := responseJson.GetData().AsMap()
				embeddings, ok := dataJson["embeddings"].(string)

				if !ok || embeddings == "" {
					logger.Sugar().Error("No embeddings found in the return data.")
					dpApplied = false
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

	responseData, aggregateErr := aggregate.send(target, endpoint, dataRequestJson)
	if aggregateErr != nil {
		logger.Sugar().Errorf("Error sending data to the server, %v", aggregateErr)
		return 0., phases, dpReports, aggregateErr
	}

	serverResponse := &pb.MicroserviceCommunication{}
	err = json.Unmarshal([]byte(responseData), serverResponse)

	if err != nil {
		logger.Sugar().Error("Unmarshalling response did not go well: ", err)
		return 0., phases, dpReports, err
	}

	serverData := serverResponse.GetData().AsMap()
	if message, ok := serverData["training_error"].(string); ok {
		return 0., phases, dpReports, fmt.Errorf("server training failed: %s", message)
	}
	accuracy, ok := serverData["accuracy"].(float64)
	if !ok {
		return 0., phases, dpReports, fmt.Errorf("server returned no accuracy")
	}
	gradientList, ok := serverData["gradients"].([]any)
	if !ok {
		return accuracy, phases, dpReports, fmt.Errorf("server returned no gradients")
	}

	gradients := []string{}
	for _, val := range gradientList {
		gradient, ok := val.(string)
		if !ok || gradient == "" {
			return accuracy, phases, dpReports, fmt.Errorf("server returned an invalid gradient")
		}
		gradients = append(gradients, gradient)
	}

	aggregate.finish()

	if len(gradients) != len(clientOrder) {
		return accuracy, phases, dpReports, fmt.Errorf("server returned %d gradients for %d clients", len(gradients), len(clientOrder))
	}

	update := startPhase("client_update")
	phases = append(phases, update)
	defer update.finish()

	var updateError error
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

		go func(auth, target, endpoint string, requestJSON []byte) {
			response, err := update.send(target, endpoint, requestJSON)
			if err != nil {
				logger.Sugar().Error("Error sending data from client:", auth, " | Error: ", err, ", received: ", response)
			} else {
				var decoded struct {
					Data *struct {
						Error string `json:"training_error"`
					} `json:"data"`
				}
				if err = json.Unmarshal([]byte(response), &decoded); err == nil {
					if decoded.Data == nil {
						err = fmt.Errorf("client update returned no data")
					} else if decoded.Data.Error != "" {
						err = fmt.Errorf("client update failed: %s", decoded.Data.Error)
					}
				}
			}
			if err != nil {
				mu.Lock()
				updateError = fmt.Errorf("%s: %w", auth, err)
				mu.Unlock()
			}

			logger.Sugar().Info("Received gradient descent response from client: ", auth, " at url: ", url)

			wg.Done()
		}(auth, target, endpoint, dataRequestJson)
	}

	wg.Wait()
	update.finish()

	if updateError != nil {
		return accuracy, phases, dpReports, updateError
	}
	return accuracy, phases, dpReports, nil
}

// vflPolicyAdmits applies the VFL admission rule to the providers the policy
// enforcer authorised: the server is mandatory and at least one client must
// remain. Returns a reason when the request is not admissible.
func vflPolicyAdmits(authorizedProviders map[string]string) (bool, string) {
	serverAuthorized := false
	clientCount := 0

	for name := range authorizedProviders {
		if strings.ToLower(name) == "server" {
			serverAuthorized = true
			continue
		}
		clientCount++
	}

	switch {
	case !serverAuthorized:
		return false, "the server is not authorized by policy"
	case clientCount == 0:
		return false, "no clients are authorized by policy"
	default:
		return true, ""
	}
}

// rejectTrainingRequest marks a request failed before training started and frees
// the single active-job slot, which runVFLTraining would otherwise release.
func rejectTrainingRequest(requestID string, reason ...string) {
	v, ok := trainingRequests.Load(requestID)
	if ok {
		reqData := v.(TrainingRequestData)
		reqData.Status = StatusFailed
		if len(reason) > 0 {
			reqData.Metadata = map[string]any{"stop_reason": reason[0]}
		}
		trainingRequests.Store(requestID, reqData)
	} else {
		logger.Sugar().Error("Could not find the training request to update status.")
	}

	activeJobLock.Lock()
	activeJobID = ""
	activeJobLock.Unlock()
}

// reverifyVFLPolicy asks the policy enforcer whether a running VFL job may
// continue. Each call re-runs the full approval path, including a new job
// composition in the orchestrator, which is why checks are spaced out.
func reverifyVFLPolicy(ctx context.Context, user *pb.User, dataProviders []string) (*pb.RequestApprovalResponse, error) {
	protoRequest := &pb.RequestApproval{
		Type:             "vflTrainModelRequest",
		User:             user,
		DataProviders:    dataProviders,
		DestinationQueue: "policyEnforcer-in",
	}

	responseChan := make(chan validation)

	requestApprovalMutex.Lock()
	requestApprovalMap[protoRequest.User.Id] = responseChan
	requestApprovalMutex.Unlock()

	var err error
	for range 5 {
		if _, err = c.SendRequestApproval(ctx, protoRequest); err == nil {
			break
		}
		logger.Sugar().Warnf("error in sending/receiving requestApproval: %v", err)
	}
	if err != nil {
		return nil, fmt.Errorf("no reverification approval received: %w", err)
	}

	msg := (<-responseChan).response
	logger.Sugar().Info("Received validation message: ", msg)

	if msg.Type != "requestApprovalResponse" {
		return nil, fmt.Errorf("unexpected message type %q", msg.Type)
	}
	return msg, nil
}

func runVFLTraining(dataRequest map[string]any, authorizedProviders map[string]string, jobId string, ctx context.Context, requestID string, approvalDuration time.Duration, policyWatch *policyWatcher) []byte {
	trainingStart := time.Now()
	timingTotals := &runTimingTotals{}
	clients := map[string]string{}
	var serverUrl string
	var serverAuth string
	var finalAccuracy float64
	var wg sync.WaitGroup

	var cycles int64 = 10
	var learning_rate float64 = 0.05
	var policy_removal int64 = -1
	var policy_reintroduction int64 = -1
	// Policy changes reach the job as events from the orchestrator. A value above 0
	// additionally re-runs the full policy check every that many rounds as a fallback.
	var policyCheckInterval int64 = 0
	var dataProviders []string = []string{}

	var trainingBacktrack int64 = 0 // Default value
	exportModels := false

	data, ok := dataRequest["data"].(map[string]any)
	logger.Sugar().Info("Data from req: ", data)

	if ok {
		if value, present := data["export_models"]; present {
			var valid bool
			exportModels, valid = value.(bool)
			if !valid {
				logger.Sugar().Error("export_models must be a boolean")
				rejectTrainingRequest(requestID, "export_models must be a boolean")
				return []byte{}
			}
		}
		floatCycles, ok := data["cycles"].(float64)

		if ok {
			cycles = int64(floatCycles)
		}

		if exportModels && cycles < 1 {
			logger.Sugar().Error("Model export requires at least one training round")
			rejectTrainingRequest(requestID, "model export requires at least one training round")
			return []byte{}
		}

		floatLearningRate, ok := data["learning_rate"].(float64)
		if ok {
			learning_rate = floatLearningRate
		}

		trainingBacktrackVal, ok := data["training_backtrack"].(float64)
		if ok {
			trainingBacktrack = int64(trainingBacktrackVal)
		} else {
			logger.Sugar().Debug("training_backtrack not set, defaulting to: ", trainingBacktrack)
		}

		policyRemoval, ok := data["policy_removal"].(float64)
		if ok {
			policy_removal = int64(policyRemoval)
		}

		reintroducePolicies, ok := data["policy_reintroduction"].(float64)
		if ok {
			policy_reintroduction = int64(reintroducePolicies)
		}

		if interval, ok := data["policy_check_interval"].(float64); ok && interval >= 0 {
			policyCheckInterval = int64(interval)
		}

		logger.Sugar().Debug("policy_removal round: ", policy_removal, ", policy_reintroduction round: ", policy_reintroduction, ", policy_check_interval: ", policyCheckInterval)
	}

	dp, err := parseDPConfig(dataRequest, data, cycles)
	if err != nil {
		logger.Sugar().Errorf("Rejecting request, invalid differential privacy settings: %v", err)
		rejectTrainingRequest(requestID)
		return []byte{}
	}

	metadata := map[string]any{
		"total_rounds":          cycles,
		"policy_removal":        policy_removal,
		"training_backtrack":    trainingBacktrack,
		"policy_reintroduction": policy_reintroduction,
		"policy_check_interval": policyCheckInterval,
	}
	dpLatest := map[string]dpClientReport{}
	if dp != nil {
		metadata["differential_privacy"] = dp.summary(dpLatest)
	}

	// logger.Sugar().Debug("metadata: ", metadata)

	var results []map[string]any
	trainingFailed := false
	completedRounds := 0

	for auth, url := range authorizedProviders {
		if strings.ToLower(auth) == "server" {
			serverUrl = url
			serverAuth = auth
		} else if url != "" {
			clients[auth] = url
		}

		dataProviders = append(dataProviders, auth)
	}

	logger.Sugar().Info("Sending ping to start pods...")
	dataRequest["type"] = "vflPingRequest"

	dataRequestJson, err := json.Marshal(dataRequest)
	if err != nil {
		logger.Sugar().Errorf("Error marshalling combined data: %v", err)
		return []byte{}
	}

	user, ok := dataRequest["user"].(*pb.User)

	if !ok {
		logger.Sugar().Info("Did not retrieve User from dataRequest, cannot dynamically verify each training round.")
		user = &pb.User{}
	}

	var noPing atomic.Bool
	var dpStageMissing atomic.Bool

	warmup := startPhase("warmup")
	for auth, url := range authorizedProviders {
		wg.Add(1)
		target := strings.ToLower(auth)
		endpoint := fmt.Sprintf("http://%s:8080/agent/v1/vflTrainRequest/%s", url, target)

		go func() {
			// TODO: Repeat ping until no error, after 5 tries, cancel request
			for i := range 5 {
				response, err := warmup.send(target, endpoint, dataRequestJson)

				if err == nil {
					// Clients must answer through the vfl-dp stage before any embeddings are requested
					if dp != nil && target != "server" && responseMetadata(response)["dp_stage"] != "1" {
						dpStageMissing.Store(true)
					}
					break
				}

				if i == 4 {
					noPing.Store(true)
				}
			}

			wg.Done()
		}()
	}

	wg.Wait()
	warmup.finish()

	if noPing.Load() {
		logger.Sugar().Error("No ping from a client or the server. Something is wrong.")
		if exportModels {
			metadata["stop_reason"] = "a participant did not respond to warmup"
			trainingFailed = true
		}
	}

	if dp != nil && (dpStageMissing.Load() || noPing.Load()) {
		logger.Sugar().Error("Differential privacy was requested but the vfl-dp stage could not be confirmed on every client.")
		metadata["stop_reason"] = "differential privacy was requested but the vfl-dp stage could not be confirmed on every client"
		trainingFailed = true
	}

	logger.Sugar().Info("Running VFL for ", cycles, " rounds")
	for round := range cycles {
		if trainingFailed {
			break
		}

		logger.Sugar().Info("Running VFL training round ", round)
		roundStart := time.Now()
		var policyCheckDuration time.Duration

		numClients := -1          // default value in case of error
		metadata_accuracy := -1.0 // default value in case of error

		// TODO: Implement policy change request
		if policy_removal == round {
			logger.Sugar().Info("Sending in the policy change request, removing client 3 from the agreement.")
			logger.Sugar().Info("TODO: Policy change request not yet implemented.")

			policyUpdate := &pb.RequestApproval{
				Type:             "policyRemoval",
				User:             user,
				DestinationQueue: "policyEnforcer-in",
			}

			// Create a channel to receive the response
			responseChan := make(chan validation)

			requestApprovalMutex.Lock()
			requestApprovalMap[policyUpdate.User.Id] = responseChan
			requestApprovalMutex.Unlock()

			logger.Sugar().Info("- Sending policy removal request")
			_, err = c.SendRequestApproval(ctx, policyUpdate)
			if err != nil {
				logger.Sugar().Warnf("error in sending/receiving policy removal: %v", err)
			}
		}

		// TODO: Implement policy change request
		if policy_reintroduction == round {
			logger.Sugar().Info("Sending in the policy change request, reintroducing client 3 to the agreement.")
			logger.Sugar().Info("TODO: Policy change request not yet implemented. (values are hardcoded)")

			policyUpdate := &pb.RequestApproval{
				Type:             "policyReintroduction",
				User:             user,
				DestinationQueue: "policyEnforcer-in",
			}

			// Create a channel to receive the response
			responseChan := make(chan validation)

			requestApprovalMutex.Lock()
			requestApprovalMap[policyUpdate.User.Id] = responseChan
			requestApprovalMutex.Unlock()

			logger.Sugar().Info("- Sending policy reintroduction request")
			_, err = c.SendRequestApproval(ctx, policyUpdate)
			if err != nil {
				logger.Sugar().Warnf("error in sending/receiving policy reintroduction: %v", err)
			}
		}

		// The initial approval already covered round 0. Verdicts forwarded by the
		// orchestrator since the previous round are applied before this one starts.
		if policyWatch != nil {
			if revoked, ok := policyWatch.takeRevoked(); ok {
				logger.Sugar().Infof("- Applying policy update before round %d", round)

				if stopReason := applyPolicyVerdict(revoked, authorizedProviders, clients); stopReason != "" {
					logger.Sugar().Info("-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-")
					logger.Sugar().Infof("   Stopping training before round %d: %s", round, stopReason)
					logger.Sugar().Info("-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-")
					metadata["stop_reason"] = stopReason
					metadata["stopped_before_round"] = round
					trainingFailed = true
					break
				}
			}
		}

		// Optional fallback: re-run the full check every policyCheckInterval completed rounds.
		if policyCheckInterval > 0 && round > 0 && round%policyCheckInterval == 0 {
			logger.Sugar().Infof("- Policy check before round %d (every %d rounds)", round, policyCheckInterval)

			policyCheckStart := time.Now()
			msg, err := reverifyVFLPolicy(ctx, user, dataProviders)
			policyCheckDuration = time.Since(policyCheckStart)
			timingTotals.policyChecks += policyCheckDuration
			timingTotals.policyCheckCount++
			if err != nil {
				logger.Sugar().Errorf("Policy check failed, shutting down operation: %v", err)
				metadata["stop_reason"] = err.Error()
				metadata["stopped_before_round"] = round
				trainingFailed = true
				break
			}

			if msg.Error != "" {
				logger.Sugar().Info("-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-")
				logger.Sugar().Info("   Policy does not allow this training to continue.")
				logger.Sugar().Info("-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-")
				metadata["stop_reason"] = "policy denied: " + msg.Error
				metadata["stopped_before_round"] = round
				trainingFailed = true
				break
			}

			if admitted, reason := vflPolicyAdmits(msg.AuthorizedProviders); !admitted {
				logger.Sugar().Info("-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-")
				logger.Sugar().Infof("   Stopping training before round %d: %s", round, reason)
				logger.Sugar().Info("-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-")
				metadata["stop_reason"] = reason
				metadata["stopped_before_round"] = round
				trainingFailed = true
				break
			}

			// Drop clients that lost authorisation, re-add ones that regained it.
			for auth_provider := range authorizedProviders {
				if _, ok := msg.AuthorizedProviders[auth_provider]; !ok {
					logger.Sugar().Debug("Removing unauthorised provider: ", auth_provider, " from the training.")
					delete(clients, auth_provider)
				}
			}
			for auth_provider, url := range authorizedProviders {
				if strings.ToLower(auth_provider) == "server" {
					continue
				}
				if _, ok := msg.AuthorizedProviders[auth_provider]; ok {
					if _, exists := clients[auth_provider]; !exists {
						logger.Sugar().Debug("Adding newly authorised provider: ", auth_provider, " to the training.")
						clients[auth_provider] = url
					}
				}
			}
		}

		logger.Sugar().Debug("Clients: ", clients)
		numClients = len(clients)

		logger.Sugar().Info("- Sending training request")
		accuracy, phases, dpReports, err := runVFLTrainingRound(dataRequest, clients, serverAuth, serverUrl, learning_rate, trainingBacktrack, dp)
		roundDuration := time.Since(roundStart)
		logger.Sugar().Info("- Intermediate accuracy achieved: ", accuracy, " for round ", round)
		finalAccuracy = accuracy
		metadata_accuracy = accuracy // store accuracy from metadata for results

		if err != nil {
			logger.Sugar().Errorf("Training round returned an error: %v", err)
			metadata["stop_reason"] = err.Error()
			trainingFailed = true
		} else {
			completedRounds++
		}

		result := map[string]any{
			"timestamp":   time.Now().Format(time.RFC3339),
			"train_round": round,
			"accuracy":    metadata_accuracy,
			"clients":     numClients,
			"timing":      roundTiming(roundDuration, policyCheckDuration, phases, timingTotals),
		}
		if dp != nil {
			for client, report := range dpReports {
				dpLatest[client] = report
			}
			result["differential_privacy"] = dpReports
		}
		results = append(results, result)
		v, _ := trainingRequests.Load(requestID)
		reqData := v.(TrainingRequestData)
		reqData.Results = results
		trainingRequests.Store(requestID, reqData)

		if trainingFailed {
			break
		}

	}

	logger.Sugar().Info("-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-")
	logger.Sugar().Info("Final accuracy achieved: ", finalAccuracy)
	logger.Sugar().Info("-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-")

	var models *exportedModels
	if exportModels && !trainingFailed {
		exportPhase := startPhase("model_export")
		models, err = collectVFLModels(dataRequest, clients, serverAuth, serverUrl, completedRounds, exportPhase.send)
		exportPhase.finish()
		metadata["model_export_timing"] = exportPhase.summary()
		if err != nil {
			logger.Sugar().Errorf("Model export failed: %v", err)
			metadata["stop_reason"] = "model export failed: " + err.Error()
			trainingFailed = true
		}
	}

	dataRequest["type"] = "vflShutdownRequest"

	dataRequestJson, err = json.Marshal(dataRequest)
	if err != nil {
		logger.Sugar().Errorf("Error marshalling combined data: %v", err)
		return []byte{}
	}

	shutdown := startPhase("shutdown")
	for auth, url := range authorizedProviders {
		wg.Add(1)
		target := strings.ToLower(auth)
		endpoint := fmt.Sprintf("http://%s:8080/agent/v1/vflTrainRequest/%s", url, target)

		go func() {
			shutdown.send(target, endpoint, dataRequestJson)
			wg.Done()
		}()
	}

	wg.Wait()
	shutdown.finish()

	runSummary := map[string]any{
		"clock":                    "api-gateway",
		"approval_ms":              toMs(approvalDuration),
		"warmup":                   warmup.summary(),
		"rounds_ms":                toMs(timingTotals.rounds),
		"policy_check_ms":          toMs(timingTotals.policyChecks),
		"policy_checks":            timingTotals.policyCheckCount,
		"barrier_wait_ms":          toMs(timingTotals.barrierWait),
		"coordination_overhead_ms": toMs(timingTotals.coordinationOverhead),
		"bytes_sent":               timingTotals.bytesSent,
		"bytes_received":           timingTotals.bytesRecv,
		"shutdown":                 shutdown.summary(),
		"total_ms":                 toMs(approvalDuration + time.Since(trainingStart)),
	}
	if policyWatch != nil {
		events, applied, maxLag := policyWatch.stats()
		runSummary["policy_events"] = events
		runSummary["policy_updates_applied"] = applied
		runSummary["policy_event_lag_ms"] = toMs(maxLag)
	}
	timingTotals.timing.report(runSummary)
	metadata["timing"] = runSummary
	if dp != nil {
		metadata["differential_privacy"] = dp.summary(dpLatest)
	}

	response := map[string]any{
		"jobId":    jobId,
		"accuracy": finalAccuracy,
	}

	logger.Sugar().Info("-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-")
	logger.Sugar().Info("Final accuracy achieved: ", finalAccuracy)
	logger.Sugar().Info("-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-=-")

	new_response := map[string]any{
		"metadata": metadata,
		"results":  results,
	}

	// --- SET STATUS and UNLOCK ---
	v, ok := trainingRequests.Load(requestID)
	if ok {
		reqData := v.(TrainingRequestData)
		reqData.Metadata = metadata
		reqData.Models = models
		if trainingFailed {
			reqData.Status = StatusFailed
		} else {
			reqData.Status = StatusDone
		}
		trainingRequests.Store(requestID, reqData)
		logger.Sugar().Infow("Job completed", "requestID", requestID, "status", reqData.Status, "accuracy", finalAccuracy)
	} else {
		logger.Sugar().Error("Could not find the training request to update status.")
	}

	// Release the active job lock
	activeJobLock.Lock()
	activeJobID = ""
	activeJobLock.Unlock()

	// Marshal and return
	responseJson, err := json.MarshalIndent(new_response, "", "    ")
	if err != nil {
		logger.Sugar().Errorf("Error marshalling training results: %v", err)
		return []byte{}
	}

	logger.Sugar().Info("Training results: ", string(responseJson))
	return cleanupAndMarshalResponse(response) // note this is not the same as responseJson
}

// Use the data request that was previously built and send it to the authorised providers
// acquired from the request approval
func sendDataToAuthProviders(dataRequest []byte, authorizedProviders map[string]string, msgType string, jobId string) []byte {
	// Setup the wait group for async data requests
	var wg sync.WaitGroup
	var mu sync.Mutex
	var responses []string

	// This will be replaced with AMQ in the future
	agentPort := "8080"
	// Iterate over each auth provider
	for auth, url := range authorizedProviders {
		wg.Add(1)
		target := strings.ToLower(auth)
		// Construct the end point
		endpoint := fmt.Sprintf("http://%s:%s/agent/v1/%s/%s", url, agentPort, msgType, target)

		logger.Sugar().Infof("Sending request to %s.\nEndpoint: %s\nJSON:%v", target, endpoint, string(dataRequest))

		// Async call send the data
		go func() {
			respData, err := sendData(endpoint, dataRequest)
			if err != nil {
				logger.Sugar().Errorf("Error sending data, %v", err)
			}
			mu.Lock()
			responses = append(responses, respData)
			mu.Unlock()
			// Signal that the data request has been sent to all auth providers
			wg.Done()
		}()
	}

	// Wait until all the requests are complete
	wg.Wait()
	logger.Sugar().Debug("Returning responses")

	responseMap := map[string]any{
		"jobId":     jobId,
		"responses": responses,
	}

	// jsonResponse, _ := json.Marshal(responseMap)
	// return jsonResponse
	return cleanupAndMarshalResponse(responseMap)
}

// Now assumes input is map[string]interface{} and directly marshals it to prettified JSON.
func cleanupAndMarshalResponse(responseMap map[string]any) []byte {
	prettifiedJSON, err := json.MarshalIndent(responseMap, "", "    ")
	if err != nil {
		logger.Sugar().Errorf("Error marshalling cleaned response: %v", err)
	}
	return prettifiedJSON
}

func sendData(endpoint string, jsonData []byte) (string, error) {
	// FIXME: Change to an actual token in the future?
	headers := map[string]string{
		"Authorization": "bearer 1234",
	}
	body, err := api.PostRequest(endpoint, string(jsonData), headers)
	if err != nil {
		return "", err
	}

	return string(body), nil
}

func availableProvidersHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		logger.Debug("Starting requestApprovalHandler")
		var availableProviders = make(map[string]lib.AgentDetails)
		resp, err := getAvailableProviders()
		if err != nil {
			logger.Sugar().Errorf("Error getting available providers: %v", err)
			return
		}

		// Bind resp to availableProviders
		availableProviders = resp

		jsonResponse, err := json.Marshal(availableProviders)
		if err != nil {
			logger.Sugar().Errorf("Error marshalling result, %v", err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
		w.Write(jsonResponse)
	}
}

// Maybe this should be moved into the orchestrarot
func getAvailableProviders() (map[string]lib.AgentDetails, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Get the value from etcd.
	resp, err := etcdClient.Get(ctx, "/agents/online", clientv3.WithPrefix())
	if err != nil {
		logger.Sugar().Errorf("failed to get value from etcd: %v", err)
		return nil, err
	}

	// Initialize an empty map to store the unmarshaled structs.
	result := make(map[string]lib.AgentDetails)
	// Iterate through the key-value pairs and unmarshal the values into structs.
	for _, kv := range resp.Kvs {
		var target lib.AgentDetails
		err = json.Unmarshal(kv.Value, &target)
		if err != nil {
			// return nil, fmt.Errorf("failed to unmarshal JSON for key %s: %v", key, err)
		}
		result[string(target.Name)] = target
	}

	return result, nil

}
