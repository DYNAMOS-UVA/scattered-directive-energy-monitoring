package main

import (
	"strings"
	"testing"
)

func TestDefaultVFLMethodIsRegistered(t *testing.T) {
	if _, ok := vflMethods[defaultVFLMethod]; !ok {
		t.Fatalf("default method %q is not registered", defaultVFLMethod)
	}
}

// Every method must accept a request with only its defaults.
func TestVFLMethodsRegisteredUnderOwnName(t *testing.T) {
	for key, factory := range vflMethods {
		method, err := factory(map[string]any{})
		if err != nil {
			t.Fatalf("method %q refuses its defaults: %v", key, err)
		}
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
		{"fedbcd", map[string]any{"data": map[string]any{"vfl_method": "fedbcd"}}, "fedbcd", false},
		{"fedbcd bad setting", map[string]any{"data": map[string]any{"vfl_method": "fedbcd", "communication_frequency": 0.0}}, "", true},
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

func TestNewFedBCDMethod(t *testing.T) {
	tests := []struct {
		name      string
		data      map[string]any
		wantQ     int64
		wantBatch int64
		wantErr   bool
	}{
		{"defaults", map[string]any{}, 10, 64, false},
		{"set", map[string]any{"communication_frequency": 5.0, "sample_batch_size": 256.0, "cycles": 20.0}, 5, 256, false},
		{"cycles equal to Q", map[string]any{"communication_frequency": 4.0, "cycles": 4.0}, 4, 64, false},
		{"Q zero", map[string]any{"communication_frequency": 0.0}, 0, 0, true},
		{"Q negative", map[string]any{"communication_frequency": -2.0}, 0, 0, true},
		{"Q not whole", map[string]any{"communication_frequency": 2.5}, 0, 0, true},
		{"Q a string", map[string]any{"communication_frequency": "5"}, 0, 0, true},
		{"batch zero", map[string]any{"sample_batch_size": 0.0}, 0, 0, true},
		{"cycles below Q", map[string]any{"communication_frequency": 10.0, "cycles": 5.0}, 0, 0, true},
		{"default cycles below Q", map[string]any{"communication_frequency": 15.0}, 0, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method, err := newFedBCDMethod(tt.data)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("want error, got %+v", method)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			m := method.(fedBCDMethod)
			if m.communicationFrequency != tt.wantQ || m.sampleBatchSize != tt.wantBatch {
				t.Errorf("Q=%d batch=%d, want Q=%d batch=%d", m.communicationFrequency, m.sampleBatchSize, tt.wantQ, tt.wantBatch)
			}
		})
	}
}

func TestFedBCDMethodPlan(t *testing.T) {
	method := fedBCDMethod{communicationFrequency: 10, sampleBatchSize: 64}

	for cycles, want := range map[int64]int64{10: 1, 19: 1, 100: 10, 105: 10} {
		if got := method.rounds(cycles); got != want {
			t.Errorf("rounds(%d) = %d, want %d", cycles, got, want)
		}
	}
	for cycle, want := range map[int64]int64{0: 0, 9: 0, 10: 1, 25: 2} {
		if got := method.roundOf(cycle); got != want {
			t.Errorf("roundOf(%d) = %d, want %d", cycle, got, want)
		}
	}
	if !isPolicyEventRound(method, 25, 2) || isPolicyEventRound(method, 25, 25) {
		t.Error("policy event at cycle 25 must fall in round 2")
	}

	meta := method.metadata(105)
	if meta["synchronization_rounds"] != int64(10) || meta["scheduled_local_steps"] != int64(100) {
		t.Errorf("metadata = %v", meta)
	}
}

func TestNewOverlapFedBCDMethod(t *testing.T) {
	method, err := newOverlapFedBCDMethod(map[string]any{"communication_frequency": 5.0, "cycles": 20.0})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	m := method.(fedBCDMethod)
	if !m.overlap || m.communicationFrequency != 5 || m.name() != "overlap-fedbcd" {
		t.Errorf("method = %+v, name %q", m, m.name())
	}
	if _, err := newOverlapFedBCDMethod(map[string]any{"communication_frequency": 0.0}); err == nil {
		t.Error("want error for Q zero")
	}
}

func TestFedBCDLocalUpdateResult(t *testing.T) {
	sync := fedBCDMethod{communicationFrequency: 2}
	overlap := fedBCDMethod{communicationFrequency: 2, overlap: true}
	steps := []float64{70, 75}
	previous := []float64{60, 65}
	none := []float64{}

	tests := []struct {
		name         string
		method       fedBCDMethod
		round        vflRound
		accuracies   []float64
		previous     []float64
		wantAccuracy float64
		wantErr      bool
	}{
		{"sync round", sync, vflRound{index: 3}, steps, none, 75, false},
		{"sync round without steps", sync, vflRound{index: 3}, none, none, 0, true},
		{"first background round", overlap, vflRound{index: 0}, none, none, -1, false},
		{"background round", overlap, vflRound{index: 4}, none, previous, 65, false},
		{"background round without previous steps", overlap, vflRound{index: 4}, none, none, 0, true},
		{"last round", overlap, vflRound{index: 5, last: true}, steps, previous, 75, false},
		{"last round without steps", overlap, vflRound{index: 5, last: true}, none, previous, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.method.localUpdateResult(vflRoundResult{}, tt.round, tt.accuracies, tt.previous)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("want error, got accuracy %v", result.accuracy)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if result.accuracy != tt.wantAccuracy {
				t.Errorf("accuracy = %v, want %v", result.accuracy, tt.wantAccuracy)
			}
			if _, ok := result.extra["previous_round_accuracies"]; ok != tt.method.overlap {
				t.Errorf("previous_round_accuracies present = %v, want %v", ok, tt.method.overlap)
			}
		})
	}
}
