package main

import (
	"math"
	"strings"
	"testing"
)

func dpRequest(enabled bool, data map[string]any) (map[string]any, map[string]any) {
	request := map[string]any{"data": data}
	if enabled {
		request["options"] = map[string]any{dpOptionKey: true}
	}
	return request, data
}

func TestParseDPConfigDisabledByDefault(t *testing.T) {
	request, data := dpRequest(false, map[string]any{"cycles": 10.0})
	config, err := parseDPConfig(request, data, 10)
	if err != nil || config != nil {
		t.Fatalf("got config=%v err=%v, want nil, nil", config, err)
	}

	// An explicit false is the same as no option
	request["options"] = map[string]any{dpOptionKey: false}
	if config, err := parseDPConfig(request, data, 10); err != nil || config != nil {
		t.Fatalf("option=false: got config=%v err=%v", config, err)
	}
}

func TestParseDPConfigRejectsParametersWithoutTheOption(t *testing.T) {
	request, data := dpRequest(false, map[string]any{"dp_epsilon": 4.0})
	if _, err := parseDPConfig(request, data, 10); err == nil {
		t.Fatal("expected an error: dp_epsilon without the option would silently run without DP")
	}
}

func TestParseDPConfigAppliesDefaults(t *testing.T) {
	request, data := dpRequest(true, map[string]any{"dp_epsilon": 4.0})
	config, err := parseDPConfig(request, data, 12)
	if err != nil {
		t.Fatal(err)
	}
	want := dpConfig{Epsilon: 4, Delta: dpDefaultDelta, ClipNorm: dpDefaultClipNorm, TotalRounds: 12}
	if *config != want {
		t.Fatalf("got %+v, want %+v", *config, want)
	}
}

func TestParseDPConfigValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		data   map[string]any
		rounds int64
		want   string
	}{
		"epsilon required":   {map[string]any{}, 10, "dp_epsilon is required"},
		"epsilon positive":   {map[string]any{"dp_epsilon": 0.0}, 10, "dp_epsilon must be positive"},
		"epsilon a number":   {map[string]any{"dp_epsilon": "4"}, 10, "dp_epsilon must be a finite number"},
		"epsilon finite":     {map[string]any{"dp_epsilon": math.Inf(1)}, 10, "dp_epsilon must be a finite number"},
		"delta below one":    {map[string]any{"dp_epsilon": 1.0, "dp_delta": 1.0}, 10, "dp_delta must be between"},
		"delta positive":     {map[string]any{"dp_epsilon": 1.0, "dp_delta": 0.0}, 10, "dp_delta must be between"},
		"clip norm":          {map[string]any{"dp_epsilon": 1.0, "dp_clip_norm": -1.0}, 10, "dp_clip_norm must be positive"},
		"at least one round": {map[string]any{"dp_epsilon": 1.0}, 0, "at least one round"},
	} {
		t.Run(name, func(t *testing.T) {
			request, data := dpRequest(true, tc.data)
			_, err := parseDPConfig(request, data, tc.rounds)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestDPRequestDataUsesTheStageParameterNames(t *testing.T) {
	data := (&dpConfig{Epsilon: 4, Delta: 1e-5, ClipNorm: 2, TotalRounds: 10}).requestData()
	for _, key := range []string{"dp_epsilon", "dp_delta", "dp_clip_norm", "dp_total_rounds"} {
		if _, ok := data[key]; !ok {
			t.Errorf("missing %s", key)
		}
	}
	if len(data) != 4 {
		t.Errorf("unexpected keys: %v", data)
	}
}

func TestParseDPReport(t *testing.T) {
	report, err := parseDPReport(map[string]string{
		"dp_applied": "1", "dp_sigma": "7.5", "dp_releases": "3",
		"dp_rho_spent": "0.25", "dp_epsilon_spent": "2.5",
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := (dpClientReport{Sigma: 7.5, Releases: 3, RhoSpent: 0.25, EpsilonSpent: 2.5}); report != want {
		t.Fatalf("got %+v, want %+v", report, want)
	}
}

func TestParseDPReportRejectsResponsesWithoutNoise(t *testing.T) {
	if _, err := parseDPReport(map[string]string{"dp_applied": "0", "dp_error": "budget exhausted"}); err == nil || err.Error() != "budget exhausted" {
		t.Errorf("stage error not surfaced: %v", err)
	}
	if _, err := parseDPReport(nil); err == nil {
		t.Error("a response with no DP metadata must be rejected")
	}
	if _, err := parseDPReport(map[string]string{"dp_applied": "1", "dp_sigma": "x"}); err == nil {
		t.Error("malformed metadata must be rejected")
	}
}

func TestDPSummaryReportsTheLargestSpentEpsilon(t *testing.T) {
	config := &dpConfig{Epsilon: 4, Delta: 1e-5, ClipNorm: 2, TotalRounds: 10}
	summary := config.summary(map[string]dpClientReport{
		"clientone": {EpsilonSpent: 3},
		"clienttwo": {EpsilonSpent: 4},
	})
	if summary["epsilon_spent_max"] != 4.0 || summary["epsilon_target"] != 4.0 || summary["sensitivity"] != 4.0 {
		t.Fatalf("unexpected summary: %v", summary)
	}
}

func TestResponseMetadata(t *testing.T) {
	if got := responseMetadata(`{"metadata":{"dp_stage":"1"}}`)["dp_stage"]; got != "1" {
		t.Errorf("got %q", got)
	}
	if got := responseMetadata(`not json`); got != nil {
		t.Errorf("got %v, want nil", got)
	}
}
