package main

import "testing"

func TestGetMicroserviceTag(t *testing.T) {
	t.Setenv("VFL-TRAIN_TAG", "")
	t.Setenv("SIDECAR_TAG", "")
	t.Setenv("DYNAMOS_IMAGE_TAG", "baseline-eflint-2")

	if got := getMicroserviceTag("vfl-train"); got != "baseline-eflint-2" {
		t.Errorf("job image tag = %q, want baseline-eflint-2", got)
	}
	if got := getMicroserviceTag("sidecar"); got != "baseline-eflint-2" {
		t.Errorf("job sidecar tag = %q, want baseline-eflint-2", got)
	}

	t.Setenv("VFL-TRAIN_TAG", "specific")
	if got := getMicroserviceTag("vfl-train"); got != "specific" {
		t.Errorf("per-image override = %q, want specific", got)
	}

	t.Setenv("DYNAMOS_IMAGE_TAG", "")
	if got := getMicroserviceTag("sidecar"); got != "latest" {
		t.Errorf("fallback image tag = %q, want latest", got)
	}
}
