package main

import (
	"context"
	"strings"
	"testing"
)

func TestWithoutRelationDropsOnlyTheUsersLines(t *testing.T) {
	model := strings.Join([]string{
		`+agreement("clientthree").`,
		`// ── Relation: requestor ──`,
		`+has-relation("requestor", "clientthree").`,
		`+relation-allows-dataset("requestor", "clientthree", "clientthreeData").`,
		`+has-relation("requestor2", "clientthree").`,
	}, "\n")

	got, removed := withoutRelation(model, "requestor")

	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	want := strings.Join([]string{
		`+agreement("clientthree").`,
		`// ── Relation: requestor ──`,
		`+has-relation("requestor2", "clientthree").`,
	}, "\n")
	if got != want {
		t.Fatalf("model =\n%s\nwant\n%s", got, want)
	}
}

func TestWithoutRelationUnknownUser(t *testing.T) {
	model := `+has-relation("requestor", "clientthree").`
	got, removed := withoutRelation(model, "someone")
	if removed != 0 || got != model {
		t.Fatalf("got %q, %d; want model unchanged and 0", got, removed)
	}
}

func TestPolicyChangeRestoreWithoutRemoval(t *testing.T) {
	p := &policyChange{steward: "clientthree", userName: "requestor"}
	if err := p.restore(context.Background()); err == nil {
		t.Fatal("restore without a removal must fail")
	}
}

func TestPolicyChangeFinishWithoutChanges(t *testing.T) {
	p := startPolicyChange("clientthree", "requestor")
	p.finish() // must return without any request to etcd or the orchestrator
}
