package main

import (
	"context"
	"fmt"

	"github.com/Jorrit05/DYNAMOS/pkg/lib"
	pb "github.com/Jorrit05/DYNAMOS/pkg/proto"
)

// This function handles incoming messages from the sidecar
// We currently expect the following messages:
// - requestApprovalResponse: a response to a requestApproval from the orchestrator
// - policyUpdate: the enforcer's verdict after a policy change, forwarded by the orchestrator
func handleIncomingMessages(ctx context.Context, grpcMsg *pb.SideCarMessage) error {
	// logger.Debug("start api gateway handleIncomingMessages")
	ctx, span, err := lib.StartRemoteParentSpan(ctx, serviceName+"/func: handleIncomingMessages", grpcMsg.Traces)
	if err != nil {
		logger.Sugar().Warnf("Error starting span: %v", err)
	}
	defer span.End()

	switch grpcMsg.Type {
	case "requestApprovalResponse":
		// Return the approval response to the client
		requestApprovalResponse := &pb.RequestApprovalResponse{}
		if err := grpcMsg.Body.UnmarshalTo(requestApprovalResponse); err != nil {
			logger.Sugar().Fatalf("Failed to unmarshal message: %v", err)
		}
		// A response without a user cannot be matched to a waiting request.
		if requestApprovalResponse.GetUser() == nil {
			logger.Sugar().Errorf("Ignoring requestApprovalResponse without a user: %v", requestApprovalResponse)
			return nil
		}
		userId := requestApprovalResponse.User.Id
		requestApprovalMutex.Lock()
		// Look up the corresponding channel in the request map
		approvalRequest, ok := requestApprovalMap[userId]
		if ok {
			approvalRequest <- validation{response: requestApprovalResponse, localContext: ctx}
			delete(requestApprovalMap, userId)
		} else {
			logger.Sugar().Error("No sessions found for this requestApprovalResponse flow: ", requestApprovalResponse)
		}
		requestApprovalMutex.Unlock()
	case "policyUpdate":
		// The orchestrator forwards the enforcer's verdict after a policy change
		policyUpdate := &pb.PolicyUpdate{}
		if err := grpcMsg.Body.UnmarshalTo(policyUpdate); err != nil {
			logger.Sugar().Errorf("Failed to unmarshal policyUpdate: %v", err)
			return err
		}
		dispatchPolicyUpdate(policyUpdate)
	default:
		logger.Sugar().Errorf("Unknown message type: %s", grpcMsg.Type)
		return fmt.Errorf("unknown message type: %s", grpcMsg.Type)
	}
	// logger.Debug("end orchestrator handleIncomingMessages")

	return nil
}
