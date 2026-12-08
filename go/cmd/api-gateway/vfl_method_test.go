package main

import "testing"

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
