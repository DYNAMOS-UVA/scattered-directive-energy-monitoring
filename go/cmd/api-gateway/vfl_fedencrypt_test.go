package main

import (
	"slices"
	"strings"
	"testing"
)

func TestNewFedEncryptMethod(t *testing.T) {
	method, err := vflMethodFromRequest(map[string]any{"data": map[string]any{"vfl_method": "fedencrypt", "sample_batch_size": 128.0}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	m := method.(*fedEncryptMethod)
	if m.sampleBatchSize != 128 || m.name() != "fedencrypt" || m.rounds(7) != 7 || m.roundOf(3) != 3 {
		t.Errorf("method = %+v", m)
	}
	if m.requestType() != vflEncryptedRequestType {
		t.Errorf("request type = %q", m.requestType())
	}
	if !slices.Equal(m.helpers(), []string{aggregatorSteward, authoritySteward}) {
		t.Errorf("helpers = %v", m.helpers())
	}

	if _, err := newFedEncryptMethod(map[string]any{"sample_batch_size": 0.0}); err == nil {
		t.Error("want error for batch size 0")
	}
}

func TestNeuralNetworkMethodsKeepTheirJob(t *testing.T) {
	for _, name := range []string{"baseline", "fedbcd", "overlap-fedbcd"} {
		method, err := vflMethodFromRequest(map[string]any{"data": map[string]any{"vfl_method": name, "cycles": 20.0}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if method.requestType() != vflTrainModelRequestType || len(method.helpers()) != 0 {
			t.Errorf("%s: request type %q, helpers %v", name, method.requestType(), method.helpers())
		}
	}
}

func TestFedEncryptRefusesNeuralNetworkOptions(t *testing.T) {
	requests := map[string]map[string]any{
		"differential privacy": {
			"options": map[string]any{dpOptionKey: true},
			"data":    map[string]any{"vfl_method": "fedencrypt", "dp_epsilon": 1.0},
		},
		"model export": {
			"data": map[string]any{"vfl_method": "fedencrypt", "export_models": true},
		},
	}
	for name, request := range requests {
		if _, err := vflMethodFromRequest(request); err == nil || !strings.Contains(err.Error(), "fedencrypt") {
			t.Errorf("%s: want a fedencrypt error, got %v", name, err)
		}
	}
}

func TestVFLPolicyAdmitsHelpers(t *testing.T) {
	helpers := []string{aggregatorSteward, authoritySteward}
	all := map[string]string{"server": "s", "clientone": "c1", "aggregator": "a", "authority": "k"}

	if ok, reason := vflPolicyAdmits(all, helpers); !ok {
		t.Fatalf("want admitted, got %q", reason)
	}

	noAuthority := map[string]string{"server": "s", "clientone": "c1", "aggregator": "a"}
	if ok, reason := vflPolicyAdmits(noAuthority, helpers); ok || !strings.Contains(reason, "authority") {
		t.Errorf("want refused for the missing authority, got %v %q", ok, reason)
	}

	// Helpers are not clients.
	onlyHelpers := map[string]string{"server": "s", "aggregator": "a", "authority": "k"}
	if ok, reason := vflPolicyAdmits(onlyHelpers, helpers); ok || !strings.Contains(reason, "no clients") {
		t.Errorf("want refused without clients, got %v %q", ok, reason)
	}

	// Without helpers the old rule applies.
	if ok, _ := vflPolicyAdmits(map[string]string{"server": "s", "clientone": "c1"}, nil); !ok {
		t.Error("baseline request must be admitted")
	}
}

func TestApplyPolicyVerdictWithHelpers(t *testing.T) {
	helpers := []string{aggregatorSteward, authoritySteward}
	authorized := map[string]string{"server": "s", "clientone": "c1", "clienttwo": "c2", "aggregator": "a", "authority": "k"}

	clients := map[string]string{"clientone": "c1", "clienttwo": "c2"}
	if reason := applyPolicyVerdict(map[string]bool{"clienttwo": false}, authorized, clients, helpers); reason != "" {
		t.Fatalf("unexpected stop: %s", reason)
	}
	if _, ok := clients["aggregator"]; ok || len(clients) != 2 {
		t.Errorf("helpers must not become clients, got %v", clients)
	}

	if reason := applyPolicyVerdict(map[string]bool{"aggregator": true}, authorized, clients, helpers); !strings.Contains(reason, "aggregator") {
		t.Errorf("revoked aggregator must stop the job, got %q", reason)
	}
}

func TestWithHelpers(t *testing.T) {
	got := withHelpers([]string{"server", "Aggregator", "clientone"}, []string{aggregatorSteward, authoritySteward})
	if !slices.Equal(got, []string{"server", "Aggregator", "clientone", "authority"}) {
		t.Errorf("providers = %v", got)
	}
}

func TestNewFedEncryptRoundOrdersParties(t *testing.T) {
	round, err := newFedEncryptRound(vflRound{
		clients:    map[string]string{"clienttwo": "c2", "clientone": "c1"},
		helpers:    map[string]string{aggregatorSteward: "a", authoritySteward: "k"},
		serverAuth: "server",
		serverUrl:  "s",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(round.parties, []string{"clientone", "clienttwo", "server"}) {
		t.Errorf("parties = %v", round.parties)
	}
	if round.partyURLs["server"] != "s" || round.partyURLs["clienttwo"] != "c2" || round.aggregator != "a" || round.authority != "k" {
		t.Errorf("round = %+v", round)
	}

	if _, err := newFedEncryptRound(vflRound{clients: map[string]string{"clientone": "c1"}}); err == nil {
		t.Error("want error without helpers")
	}
}
