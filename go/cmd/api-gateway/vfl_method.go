package main

import (
	"fmt"
	"sort"
	"strings"
)

// A vflMethod is one VFL training algorithm (for example baseline or FedBCD).
// runVFLTraining keeps the parts that are the same for all methods: setup,
// warm-up, policy handling, results and shutdown. The method gives the number
// of rounds and runs the body of one round.

// vflRound is the input for one training round.
type vflRound struct {
	dataRequest       map[string]any
	clients           map[string]string // client auth -> url, for the clients in this round
	serverAuth        string
	serverUrl         string
	learningRate      float64
	trainingBacktrack int64
	dp                *dpConfig // nil when differential privacy is not requested
}

// vflRoundResult is the output of one training round.
// On error, the fields hold what the round recorded before it stopped.
type vflRoundResult struct {
	accuracy  float64
	phases    []*phaseRecorder
	dpReports map[string]dpClientReport
}

type vflMethod interface {
	// name is the value that selects the method in a request.
	name() string
	// rounds returns the number of training rounds for the requested cycles.
	rounds(cycles int64) int64
	// roundOf returns the round in which the given cycle (0 or more) falls.
	// Policy removal and reintroduction are requested as cycles.
	roundOf(cycle int64) int64
	// runRound runs one training round.
	runRound(round vflRound) (vflRoundResult, error)
}

const defaultVFLMethod = "baseline"

// vflMethods holds every method that a request can select, by name.
var vflMethods = map[string]vflMethod{
	baselineMethod{}.name(): baselineMethod{},
}

// vflMethodFromRequest returns the method that a VFL data request selects in
// data.vfl_method. Without that field, the request gets the default method.
func vflMethodFromRequest(dataRequest map[string]any) (vflMethod, error) {
	name := defaultVFLMethod

	if data, ok := dataRequest["data"].(map[string]any); ok {
		if value, present := data["vfl_method"]; present {
			text, ok := value.(string)
			name = strings.ToLower(strings.TrimSpace(text))
			if !ok || name == "" {
				return nil, fmt.Errorf("vfl_method must be a non-empty string, supported: %s", strings.Join(vflMethodNames(), ", "))
			}
		}
	}

	method, ok := vflMethods[name]
	if !ok {
		return nil, fmt.Errorf("unknown vfl_method %q, supported: %s", name, strings.Join(vflMethodNames(), ", "))
	}
	return method, nil
}

// vflMethodNames returns the names of all registered methods, sorted.
func vflMethodNames() []string {
	names := make([]string, 0, len(vflMethods))
	for name := range vflMethods {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// isPolicyEventRound tells if a policy event requested at cycle (-1 means
// no event) happens in the given round.
func isPolicyEventRound(method vflMethod, cycle int64, round int64) bool {
	return cycle >= 0 && method.roundOf(cycle) == round
}
