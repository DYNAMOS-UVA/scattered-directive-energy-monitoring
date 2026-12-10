package main

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

const maxModelResponseBytes = 2 * 1024 * 1024

type modelTensor struct {
	Dtype  string          `json:"dtype"`
	Shape  []int           `json:"shape"`
	Values json.RawMessage `json:"values"`
}

type modelScaler struct {
	Mean  []float64 `json:"mean"`
	Scale []float64 `json:"scale"`
}

type exportedModel struct {
	Architecture string                 `json:"architecture"`
	StateDict    map[string]modelTensor `json:"state_dict"`
	FeatureNames []string               `json:"feature_names,omitempty"`
	Scaler       *modelScaler           `json:"scaler,omitempty"`
}

type exportedModels struct {
	Version         int                      `json:"version"`
	CompletedRounds int                      `json:"completed_rounds"`
	ClientOrder     []string                 `json:"client_order"`
	Clients         map[string]exportedModel `json:"clients"`
	Server          exportedModel            `json:"server"`
}

func validateExportedModel(model *exportedModel, client bool, clientCount int) error {
	if model == nil {
		return fmt.Errorf("model is missing")
	}
	expectedArchitecture := "server_linear_sigmoid_v1"
	outputs := 1
	inputs := 4 * clientCount
	if client {
		expectedArchitecture = "client_linear_v1"
		outputs = 4
		inputs = len(model.FeatureNames)
		if inputs == 0 || model.Scaler == nil || len(model.Scaler.Mean) != inputs || len(model.Scaler.Scale) != inputs {
			return fmt.Errorf("invalid client features or scaler")
		}
		seen := map[string]bool{}
		for i, name := range model.FeatureNames {
			if name == "" || seen[name] || math.IsNaN(model.Scaler.Mean[i]) || math.IsInf(model.Scaler.Mean[i], 0) ||
				math.IsNaN(model.Scaler.Scale[i]) || math.IsInf(model.Scaler.Scale[i], 0) || model.Scaler.Scale[i] <= 0 {
				return fmt.Errorf("invalid client feature or scaler at index %d", i)
			}
			seen[name] = true
		}
	}
	if model.Architecture != expectedArchitecture || inputs <= 0 || len(model.StateDict) != 2 {
		return fmt.Errorf("unexpected model architecture or parameters")
	}
	weight, ok := model.StateDict["fc.weight"]
	if !ok || weight.Dtype != "float32" || len(weight.Shape) != 2 || weight.Shape[0] != outputs || weight.Shape[1] != inputs {
		return fmt.Errorf("invalid model weight shape or dtype")
	}
	var weights [][]*float64
	if err := json.Unmarshal(weight.Values, &weights); err != nil || len(weights) != outputs {
		return fmt.Errorf("invalid model weight values")
	}
	for _, row := range weights {
		if len(row) != inputs {
			return fmt.Errorf("invalid model weight row")
		}
		for _, value := range row {
			if value == nil || math.Abs(*value) > math.MaxFloat32 {
				return fmt.Errorf("invalid model weight value")
			}
		}
	}
	bias, ok := model.StateDict["fc.bias"]
	if !ok || bias.Dtype != "float32" || len(bias.Shape) != 1 || bias.Shape[0] != outputs {
		return fmt.Errorf("invalid model bias shape or dtype")
	}
	var values []*float64
	if err := json.Unmarshal(bias.Values, &values); err != nil || len(values) != outputs {
		return fmt.Errorf("invalid model bias values")
	}
	for _, value := range values {
		if value == nil || math.Abs(*value) > math.MaxFloat32 {
			return fmt.Errorf("invalid model bias value")
		}
	}
	return nil
}

// collectVFLModels runs only after a fully completed round and before shutdown.
func collectVFLModels(dataRequest map[string]any, clients map[string]string, serverAuth, serverURL string, completedRounds int, send func(string, string, []byte) (string, error)) (*exportedModels, error) {
	order := make([]string, 0, len(clients))
	for name := range clients {
		order = append(order, name)
	}
	sort.Strings(order)
	if completedRounds < 1 || len(order) == 0 || serverURL == "" {
		return nil, fmt.Errorf("no complete VFL model is available")
	}
	request := make(map[string]any, len(dataRequest))
	for key, value := range dataRequest {
		request[key] = value
	}
	request["type"] = "vflExportModelRequest"
	request["data"] = map[string]any{}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("encode model export request: %w", err)
	}

	fetch := func(name, url string, client bool) (*exportedModel, error) {
		target := strings.ToLower(name)
		endpoint := fmt.Sprintf("http://%s:8080/agent/v1/vflTrainRequest/%s", url, target)
		response, err := send(target, endpoint, body)
		if err != nil {
			return nil, fmt.Errorf("%s model export: %w", name, err)
		}
		if len(response) > maxModelResponseBytes {
			return nil, fmt.Errorf("%s model export exceeds %d bytes", name, maxModelResponseBytes)
		}
		var decoded struct {
			Data struct {
				Model *exportedModel `json:"model"`
				Error string         `json:"model_export_error"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(response), &decoded); err != nil {
			return nil, fmt.Errorf("%s model response: %w", name, err)
		}
		if decoded.Data.Error != "" {
			return nil, fmt.Errorf("%s model export failed: %s", name, decoded.Data.Error)
		}
		if err := validateExportedModel(decoded.Data.Model, client, len(order)); err != nil {
			return nil, fmt.Errorf("%s model export: %w", name, err)
		}
		return decoded.Data.Model, nil
	}

	models := &exportedModels{Version: 1, CompletedRounds: completedRounds, ClientOrder: order, Clients: make(map[string]exportedModel, len(order))}
	for _, name := range order {
		model, err := fetch(name, clients[name], true)
		if err != nil {
			return nil, err
		}
		models.Clients[name] = *model
	}
	server, err := fetch(serverAuth, serverURL, false)
	if err != nil {
		return nil, err
	}
	models.Server = *server
	return models, nil
}
