package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	pb "github.com/Jorrit05/DYNAMOS/pkg/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

func testExportModel(client bool, clientCount int) exportedModel {
	model := exportedModel{Architecture: "server_linear_sigmoid_v1"}
	inputs, outputs := 4*clientCount, 1
	if client {
		model.Architecture = "client_linear_v1"
		model.FeatureNames = []string{"a", "b"}
		model.Scaler = &modelScaler{Mean: []float64{1, 2}, Scale: []float64{1, 2}}
		inputs, outputs = 2, 4
	}
	weights := make([][]float64, outputs)
	for i := range weights {
		weights[i] = make([]float64, inputs)
	}
	weightJSON, _ := json.Marshal(weights)
	biasJSON, _ := json.Marshal(make([]float64, outputs))
	model.StateDict = map[string]modelTensor{
		"fc.weight": {Dtype: "float32", Shape: []int{outputs, inputs}, Values: weightJSON},
		"fc.bias":   {Dtype: "float32", Shape: []int{outputs}, Values: biasJSON},
	}
	return model
}

func TestCollectVFLModels(t *testing.T) {
	clients := map[string]string{"clienttwo": "two", "clientone": "one"}
	var calls []string
	send := func(target, endpoint string, body []byte) (string, error) {
		calls = append(calls, target)
		var request map[string]any
		if err := json.Unmarshal(body, &request); err != nil || request["type"] != "vflExportModelRequest" {
			t.Fatalf("unexpected request %s: %v", body, err)
		}
		model := testExportModel(target != "server", 2)
		modelJSON, err := json.Marshal(model)
		if err != nil {
			return "", err
		}
		var modelMap map[string]any
		if err := json.Unmarshal(modelJSON, &modelMap); err != nil {
			return "", err
		}
		data, err := structpb.NewStruct(map[string]any{"model": modelMap})
		if err != nil {
			return "", err
		}
		response, err := json.Marshal(&pb.MicroserviceCommunication{Data: data})
		return string(response), err
	}
	models, err := collectVFLModels(map[string]any{"type": "previous"}, clients, "server", "server", 3, send)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"clientone", "clienttwo", "server"}
	if !reflect.DeepEqual(calls, want) || !reflect.DeepEqual(models.ClientOrder, want[:2]) || models.CompletedRounds != 3 {
		t.Fatalf("unexpected snapshot: calls=%v, models=%+v", calls, models)
	}

	trainingRequests.Store("export-test", TrainingRequestData{Status: StatusDone, Models: models})
	defer trainingRequests.Delete("export-test")
	recorder := httptest.NewRecorder()
	getTrainingStatusHandler()(recorder, httptest.NewRequest("GET", "/getTrainingStatus?id=export-test", nil))
	var status struct {
		Models exportedModels `json:"models"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &status); err != nil || !reflect.DeepEqual(status.Models.ClientOrder, want[:2]) {
		t.Fatalf("model missing from status response: %s (%v)", recorder.Body, err)
	}
}

func TestCollectVFLModelsRejectsIncompleteSnapshots(t *testing.T) {
	clients := map[string]string{"clientone": "one"}
	for _, tc := range []struct {
		name     string
		response string
		err      error
	}{
		{name: "transport", err: errors.New("unavailable")},
		{name: "service error", response: `{"data":{"model_export_error":"failed"}}`},
		{name: "missing model", response: `{"data":{}}`},
		{name: "invalid json", response: `invalid`},
		{name: "oversized", response: strings.Repeat("x", maxModelResponseBytes+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models, err := collectVFLModels(nil, clients, "server", "server", 1,
				func(string, string, []byte) (string, error) { return tc.response, tc.err })
			if err == nil || models != nil {
				t.Fatalf("expected failure without a partial snapshot: models=%v err=%v", models, err)
			}
		})
	}
	if _, err := collectVFLModels(nil, clients, "server", "server", 0, nil); err == nil {
		t.Fatal("expected failure for zero rounds")
	}
}

func TestValidateExportedModel(t *testing.T) {
	client := testExportModel(true, 1)
	if err := validateExportedModel(&client, true, 1); err != nil {
		t.Fatal(err)
	}

	client.Scaler.Scale[0] = 0
	if err := validateExportedModel(&client, true, 1); err == nil {
		t.Fatal("expected invalid scaler to be rejected")
	}
	server := testExportModel(false, 2)
	if err := validateExportedModel(&server, false, 1); err == nil {
		t.Fatal("expected server/client dimension mismatch to be rejected")
	}
}

func TestInvalidModelExportRequestsFailBeforeTraining(t *testing.T) {
	for _, tc := range []struct {
		name string
		data map[string]any
		want string
	}{
		{name: "non-boolean", data: map[string]any{"export_models": "true"}, want: "export_models must be a boolean"},
		{name: "zero rounds", data: map[string]any{"export_models": true, "cycles": float64(0)}, want: "model export requires at least one training round"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "invalid-export-" + tc.name
			trainingRequests.Store(id, TrainingRequestData{Status: StatusPending, Metadata: map[string]any{}})
			defer trainingRequests.Delete(id)
			runVFLTraining(map[string]any{"data": tc.data}, nil, "", context.Background(), id, 0, nil)
			value, _ := trainingRequests.Load(id)
			request := value.(TrainingRequestData)
			if request.Status != StatusFailed || request.Metadata["stop_reason"] != tc.want || request.Models != nil {
				t.Fatalf("unexpected result: %+v", request)
			}
		})
	}
}
