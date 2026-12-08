package main

import (
	"strings"
	"testing"
)

func TestDefaultVFLMethodIsRegistered(t *testing.T) {
	method, ok := vflMethods[defaultVFLMethod]
	if !ok {
		t.Fatalf("default method %q is not registered", defaultVFLMethod)
	}
	if method.name() != defaultVFLMethod {
		t.Fatalf("registered name %q, method name %q", defaultVFLMethod, method.name())
	}
}

func TestVFLMethodsRegisteredUnderOwnName(t *testing.T) {
	for key, method := range vflMethods {
		if key != method.name() {
			t.Errorf("method registered as %q reports name %q", key, method.name())
		}
	}
}

func TestBaselineMethodPlan(t *testing.T) {
	method := baselineMethod{}

	for _, cycles := range []int64{0, 1, 10, 180} {
		if got := method.rounds(cycles); got != cycles {
			t.Errorf("rounds(%d) = %d, want %d", cycles, got, cycles)
		}
	}
	for _, cycle := range []int64{0, 1, 20, 60} {
		if got := method.roundOf(cycle); got != cycle {
			t.Errorf("roundOf(%d) = %d, want %d", cycle, got, cycle)
		}
	}
}

func TestIsPolicyEventRound(t *testing.T) {
	method := baselineMethod{}

	tests := []struct {
		name  string
		cycle int64
		round int64
		want  bool
	}{
		{"no event", -1, 0, false},
		{"no event, later round", -1, 5, false},
		{"event at round 0", 0, 0, true},
		{"event in this round", 20, 20, true},
		{"event in other round", 20, 19, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isPolicyEventRound(method, tt.cycle, tt.round); got != tt.want {
				t.Errorf("isPolicyEventRound(cycle=%d, round=%d) = %v, want %v", tt.cycle, tt.round, got, tt.want)
			}
		})
	}
}

func TestVFLMethodFromRequest(t *testing.T) {
	tests := []struct {
		name        string
		dataRequest map[string]any
		want        string
		wantErr     bool
	}{
		{"no data", map[string]any{}, "baseline", false},
		{"no vfl_method", map[string]any{"data": map[string]any{"cycles": 10.0}}, "baseline", false},
		{"baseline", map[string]any{"data": map[string]any{"vfl_method": "baseline"}}, "baseline", false},
		{"case and spaces", map[string]any{"data": map[string]any{"vfl_method": " Baseline "}}, "baseline", false},
		{"unknown", map[string]any{"data": map[string]any{"vfl_method": "nope"}}, "", true},
		{"empty", map[string]any{"data": map[string]any{"vfl_method": ""}}, "", true},
		{"not a string", map[string]any{"data": map[string]any{"vfl_method": 1.0}}, "", true},
		{"null", map[string]any{"data": map[string]any{"vfl_method": nil}}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method, err := vflMethodFromRequest(tt.dataRequest)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("want error, got method %q", method.name())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if method.name() != tt.want {
				t.Errorf("method = %q, want %q", method.name(), tt.want)
			}
		})
	}
}

func TestVFLMethodFromRequestErrorListsSupportedMethods(t *testing.T) {
	_, err := vflMethodFromRequest(map[string]any{"data": map[string]any{"vfl_method": "nope"}})
	if err == nil {
		t.Fatal("want error for unknown method")
	}
	for _, name := range vflMethodNames() {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not list method %q", err.Error(), name)
		}
	}
}
