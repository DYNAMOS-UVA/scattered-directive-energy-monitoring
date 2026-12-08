package main

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// Per-request differential privacy for VFL. The request enables the vfl-dp chain
// stage with the option below and sets its privacy target in data_request.data:
//
//	dp_epsilon   required, total epsilon over all rounds
//	dp_delta     optional, default dpDefaultDelta
//	dp_clip_norm optional, default dpDefaultClipNorm (per-row L2 clip of embeddings)
//
// The gateway sends every value to the stage with each forward request, because
// it replaces the request data on each phase, and reads the budget the stage
// reports back.
const (
	dpOptionKey         = "differential-privacy"
	dpDefaultDelta      = 1e-5
	dpDefaultClipNorm   = 5.0
	dpSensitivityFactor = 2.0 // replace-one adjacency, as in the vfl-dp stage
)

type dpConfig struct {
	Epsilon     float64
	Delta       float64
	ClipNorm    float64
	TotalRounds int64
}

// dpClientReport is what the vfl-dp stage reports for a client after a release.
type dpClientReport struct {
	Sigma        float64 `json:"sigma"`
	Releases     int64   `json:"releases"`
	RhoSpent     float64 `json:"rho_spent"`
	EpsilonSpent float64 `json:"epsilon_spent"`
}

func dpOptionEnabled(dataRequest map[string]any) bool {
	options, ok := dataRequest["options"].(map[string]any)
	if !ok {
		return false
	}
	enabled, _ := options[dpOptionKey].(bool)
	return enabled
}

func dpNumber(data map[string]any, key string, fallback float64, required bool) (float64, error) {
	raw, present := data[key]
	if !present {
		if required {
			return 0, fmt.Errorf("%s is required when option %q is enabled", key, dpOptionKey)
		}
		return fallback, nil
	}
	value, ok := raw.(float64)
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("%s must be a finite number", key)
	}
	return value, nil
}

// parseDPConfig returns nil when differential privacy is not requested. It fails
// when the request is inconsistent, so a run never silently skips or misconfigures DP.
func parseDPConfig(dataRequest map[string]any, data map[string]any, rounds int64) (*dpConfig, error) {
	if !dpOptionEnabled(dataRequest) {
		for _, key := range []string{"dp_epsilon", "dp_delta", "dp_clip_norm"} {
			if _, present := data[key]; present {
				return nil, fmt.Errorf("%s was set but option %q is not enabled", key, dpOptionKey)
			}
		}
		return nil, nil
	}

	epsilon, err := dpNumber(data, "dp_epsilon", 0, true)
	if err != nil {
		return nil, err
	}
	delta, err := dpNumber(data, "dp_delta", dpDefaultDelta, false)
	if err != nil {
		return nil, err
	}
	clipNorm, err := dpNumber(data, "dp_clip_norm", dpDefaultClipNorm, false)
	if err != nil {
		return nil, err
	}

	switch {
	case epsilon <= 0:
		return nil, fmt.Errorf("dp_epsilon must be positive, got %v", epsilon)
	case delta <= 0 || delta >= 1:
		return nil, fmt.Errorf("dp_delta must be between 0 and 1, got %v", delta)
	case clipNorm <= 0:
		return nil, fmt.Errorf("dp_clip_norm must be positive, got %v", clipNorm)
	case rounds < 1:
		return nil, fmt.Errorf("differential privacy needs at least one round, got %d", rounds)
	}

	return &dpConfig{Epsilon: epsilon, Delta: delta, ClipNorm: clipNorm, TotalRounds: rounds}, nil
}

// requestData is the data block of every forward request to a client.
func (c *dpConfig) requestData() map[string]any {
	return map[string]any{
		"dp_epsilon":      c.Epsilon,
		"dp_delta":        c.Delta,
		"dp_clip_norm":    c.ClipNorm,
		"dp_total_rounds": c.TotalRounds,
	}
}

// summary is the run-level record; latest holds each client's most recent report.
func (c *dpConfig) summary(latest map[string]dpClientReport) map[string]any {
	maxSpent := 0.0
	for _, report := range latest {
		maxSpent = math.Max(maxSpent, report.EpsilonSpent)
	}

	return map[string]any{
		"enabled":           true,
		"epsilon_target":    c.Epsilon,
		"delta":             c.Delta,
		"clip_norm":         c.ClipNorm,
		"total_rounds":      c.TotalRounds,
		"sensitivity":       dpSensitivityFactor * c.ClipNorm,
		"adjacency":         "replace-one",
		"mechanism":         "gaussian",
		"accounting":        "zcdp-composition",
		"epsilon_spent_max": maxSpent,
		"clients":           latest,
	}
}

func responseMetadata(body string) map[string]string {
	var response struct {
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		return nil
	}
	return response.Metadata
}

// parseDPReport accepts a client response only if the stage applied noise to it.
func parseDPReport(metadata map[string]string) (dpClientReport, error) {
	if metadata["dp_applied"] != "1" {
		reason := metadata["dp_error"]
		if reason == "" {
			reason = "no differential privacy was applied to the response"
		}
		return dpClientReport{}, fmt.Errorf("%s", reason)
	}

	var report dpClientReport
	var err error
	if report.Sigma, err = strconv.ParseFloat(metadata["dp_sigma"], 64); err != nil {
		return dpClientReport{}, fmt.Errorf("invalid dp_sigma: %w", err)
	}
	if report.RhoSpent, err = strconv.ParseFloat(metadata["dp_rho_spent"], 64); err != nil {
		return dpClientReport{}, fmt.Errorf("invalid dp_rho_spent: %w", err)
	}
	if report.EpsilonSpent, err = strconv.ParseFloat(metadata["dp_epsilon_spent"], 64); err != nil {
		return dpClientReport{}, fmt.Errorf("invalid dp_epsilon_spent: %w", err)
	}
	if report.Releases, err = strconv.ParseInt(metadata["dp_releases"], 10, 64); err != nil {
		return dpClientReport{}, fmt.Errorf("invalid dp_releases: %w", err)
	}
	return report, nil
}
