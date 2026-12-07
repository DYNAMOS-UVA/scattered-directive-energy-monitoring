package mschain

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

const launchFiles = "../../../configuration/etcd_launch_files/"

func loadLaunchFile(t *testing.T, name string, target any) {
	t.Helper()
	raw, err := os.ReadFile(launchFiles + name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
}

func chainNames(t *testing.T, names ...string) []string {
	t.Helper()
	var all []MicroserviceMetadata
	loadLaunchFile(t, "microservices.json", &all)

	byName := map[string]MicroserviceMetadata{}
	for _, ms := range all {
		byName[ms.Name] = ms
	}

	var selected []MicroserviceMetadata
	for _, name := range names {
		ms, ok := byName[name]
		if !ok {
			t.Fatalf("%s is not registered in microservices.json", name)
		}
		selected = append(selected, ms)
	}

	chain, err := GenerateChain(selected)
	if err != nil {
		t.Fatalf("GenerateChain: %v", err)
	}

	var order []string
	for _, ms := range chain {
		order = append(order, ms.Name)
	}
	return order
}

func TestVflRequestTypeOffersDifferentialPrivacyAsOptional(t *testing.T) {
	var requestTypes []struct {
		Name             string            `json:"name"`
		RequiredServices []string          `json:"requiredServices"`
		OptionalServices map[string]string `json:"optionalServices"`
	}
	loadLaunchFile(t, "requestType.json", &requestTypes)

	for _, rt := range requestTypes {
		if rt.Name != "vflTrainModelRequest" {
			continue
		}
		if got := rt.OptionalServices["vfl-dp"]; got != "differential-privacy" {
			t.Errorf("optionalServices[vfl-dp] = %q, want differential-privacy", got)
		}
		for _, required := range rt.RequiredServices {
			if required == "vfl-dp" {
				t.Error("vfl-dp must stay optional")
			}
		}
		return
	}
	t.Fatal("vflTrainModelRequest not found")
}

func TestVflChainWithoutDifferentialPrivacyIsUnchanged(t *testing.T) {
	got := chainNames(t, "vfl-train-model", "vfl-train")
	if want := []string{"vfl-train-model", "vfl-train"}; !reflect.DeepEqual(got, want) {
		t.Errorf("chain = %v, want %v", got, want)
	}
}

func TestVflChainRunsDifferentialPrivacyAfterTraining(t *testing.T) {
	got := chainNames(t, "vfl-train-model", "vfl-train", "vfl-dp")
	if want := []string{"vfl-train-model", "vfl-train", "vfl-dp"}; !reflect.DeepEqual(got, want) {
		t.Errorf("chain = %v, want %v", got, want)
	}
}
