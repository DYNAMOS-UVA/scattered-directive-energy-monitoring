package main

import (
	"testing"

	pb "github.com/Jorrit05/DYNAMOS/pkg/proto"
)

func verdict(valid []string, invalid ...string) *pb.ValidationResponse {
	vr := &pb.ValidationResponse{
		ValidDataproviders:   map[string]*pb.DataProvider{},
		InvalidDataproviders: invalid,
	}
	for _, name := range valid {
		vr.ValidDataproviders[name] = &pb.DataProvider{}
	}
	return vr
}

func testProviders() (map[string]string, map[string]string) {
	authorized := map[string]string{"server": "s", "clientone": "c1", "clienttwo": "c2"}
	clients := map[string]string{"clientone": "c1", "clienttwo": "c2"}
	return authorized, clients
}

func TestPolicyWatcherLatestVerdictWins(t *testing.T) {
	w := registerPolicyWatcher("requestor")
	defer unregisterPolicyWatcher("requestor", w)

	if _, ok := w.takeRevoked(); ok {
		t.Fatal("no update expected before any event")
	}

	dispatchPolicyUpdate(&pb.PolicyUpdate{User: &pb.User{UserName: "Requestor"}, ValidationResponse: verdict([]string{"server", "clientone"}, "clienttwo")})
	dispatchPolicyUpdate(&pb.PolicyUpdate{User: &pb.User{UserName: "requestor"}, ValidationResponse: verdict([]string{"clienttwo"})})

	revoked, ok := w.takeRevoked()
	if !ok || revoked["clienttwo"] || revoked["clientone"] {
		t.Fatalf("reintroduced client should not be revoked, got %v (ok=%v)", revoked, ok)
	}
	if _, ok := w.takeRevoked(); ok {
		t.Fatal("a verdict must be taken only once")
	}

	if events, applied, _ := w.stats(); events != 2 || applied != 1 {
		t.Fatalf("expected 2 events and 1 applied update, got %d and %d", events, applied)
	}
}

func TestPolicyWatcherIgnoresIrrelevantUpdates(t *testing.T) {
	w := registerPolicyWatcher("requestor")
	defer unregisterPolicyWatcher("requestor", w)

	for _, update := range []*pb.PolicyUpdate{
		{User: &pb.User{UserName: "other"}, ValidationResponse: verdict(nil, "server")},
		{User: &pb.User{UserName: "requestor"}},
		{User: &pb.User{UserName: "requestor"}, ValidationResponse: verdict(nil)},
		{},
	} {
		dispatchPolicyUpdate(update)
	}

	if _, ok := w.takeRevoked(); ok {
		t.Fatal("none of these updates should change the job")
	}
}

func TestUnregisteredWatcherReceivesNothing(t *testing.T) {
	w := registerPolicyWatcher("requestor")
	unregisterPolicyWatcher("requestor", w)

	if dispatchPolicyUpdate(&pb.PolicyUpdate{User: &pb.User{UserName: "requestor"}, ValidationResponse: verdict(nil, "server")}) {
		t.Fatal("update dispatched to a finished job")
	}
}

func TestApplyPolicyVerdict(t *testing.T) {
	t.Run("client dropped and reintroduced", func(t *testing.T) {
		authorized, clients := testProviders()

		if reason := applyPolicyVerdict(map[string]bool{"clientone": true}, authorized, clients, nil); reason != "" {
			t.Fatalf("unexpected stop: %s", reason)
		}
		if _, ok := clients["clientone"]; ok || len(clients) != 1 {
			t.Fatalf("clientone should be dropped, got %v", clients)
		}

		if reason := applyPolicyVerdict(map[string]bool{"clientone": false}, authorized, clients, nil); reason != "" {
			t.Fatalf("unexpected stop: %s", reason)
		}
		if clients["clientone"] != "c1" || len(clients) != 2 {
			t.Fatalf("clientone should be back, got %v", clients)
		}
	})

	t.Run("server revoked stops the job", func(t *testing.T) {
		authorized, clients := testProviders()

		if reason := applyPolicyVerdict(map[string]bool{"server": true}, authorized, clients, nil); reason == "" {
			t.Fatal("expected the job to stop")
		}
	})

	t.Run("last client revoked stops the job", func(t *testing.T) {
		authorized, clients := testProviders()

		if reason := applyPolicyVerdict(map[string]bool{"clientone": true, "clienttwo": true}, authorized, clients, nil); reason == "" {
			t.Fatal("expected the job to stop")
		}
	})

	t.Run("providers outside the admitted set are not added", func(t *testing.T) {
		authorized, clients := testProviders()

		applyPolicyVerdict(map[string]bool{"clientthree": false}, authorized, clients, nil)
		if _, ok := clients["clientthree"]; ok {
			t.Fatalf("clientthree was never admitted, got %v", clients)
		}
	})
}
