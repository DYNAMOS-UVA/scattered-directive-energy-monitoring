package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// A vflMethod is one VFL training algorithm (for example baseline or FedBCD).
// runVFLTraining keeps the parts that are the same for all methods: setup,
// warm-up, policy handling, results and shutdown. The method gives the number
// of rounds and runs the body of one round.

// vflRound is the input for one training round.
type vflRound struct {
	index             int64 // 0 for the first round
	last              bool  // true for the last round of the run
	dataRequest       map[string]any
	clients           map[string]string // client auth -> url, for the clients in this round
	helpers           map[string]string // helper steward -> url (see vflMethod.helpers)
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
	extra     map[string]any // method-specific fields for the round's result
}

type vflMethod interface {
	// name is the value that selects the method in a request.
	name() string
	// rounds returns the number of training rounds for the requested cycles.
	rounds(cycles int64) int64
	// roundOf returns the round in which the given cycle (0 or more) falls.
	// Policy removal and reintroduction are requested as cycles.
	roundOf(cycle int64) int64
	// metadata returns the method's settings for the run's metadata.
	metadata(cycles int64) map[string]any
	// runRound runs one training round.
	runRound(round vflRound) (vflRoundResult, error)
	// requestType is the DYNAMOS request type of the job. The agents start the
	// services that this request type requires.
	requestType() string
	// helpers are the stewards the method needs besides the server and the
	// clients. They are never clients, and the job stops without them.
	helpers() []string
}

// DYNAMOS request types of VFL jobs. The user always sends vflTrainModelRequest;
// the gateway asks the policy enforcer for the type of the selected method.
const (
	vflTrainModelRequestType = "vflTrainModelRequest"
	vflEncryptedRequestType  = "vflEncryptedTrainModelRequest"
)

// neuralNetworkJob is the job of the methods that train the neural network
// with vfl-train and vfl-train-model.
type neuralNetworkJob struct{}

func (neuralNetworkJob) requestType() string { return vflTrainModelRequestType }

func (neuralNetworkJob) helpers() []string { return nil }

// A vflRequestChecker is a method that refuses request settings it cannot use.
type vflRequestChecker interface {
	checkRequest(dataRequest map[string]any) error
}

// isHelper tells if a steward is one of the helpers of a method.
func isHelper(helpers []string, steward string) bool {
	for _, helper := range helpers {
		if strings.EqualFold(helper, steward) {
			return true
		}
	}
	return false
}

const defaultVFLMethod = "baseline"

// defaultCycles is used when a request does not set data.cycles.
const defaultCycles int64 = 10

// A vflMethodFactory makes a method from the request data and checks the
// method's own settings, so that a bad request is refused before it starts.
type vflMethodFactory func(data map[string]any) (vflMethod, error)

// vflMethods holds every method that a request can select, by name.
var vflMethods = map[string]vflMethodFactory{
	"baseline":       newBaselineMethod,
	"fedbcd":         newFedBCDMethod,
	"overlap-fedbcd": newOverlapFedBCDMethod,
	"fedencrypt":     newFedEncryptMethod,
}

// vflMethodFromRequest returns the method that a VFL data request selects in
// data.vfl_method. Without that field, the request gets the default method.
func vflMethodFromRequest(dataRequest map[string]any) (vflMethod, error) {
	name := defaultVFLMethod
	data, _ := dataRequest["data"].(map[string]any)

	if value, present := data["vfl_method"]; present {
		text, ok := value.(string)
		name = strings.ToLower(strings.TrimSpace(text))
		if !ok || name == "" {
			return nil, fmt.Errorf("vfl_method must be a non-empty string, supported: %s", strings.Join(vflMethodNames(), ", "))
		}
	}

	factory, ok := vflMethods[name]
	if !ok {
		return nil, fmt.Errorf("unknown vfl_method %q, supported: %s", name, strings.Join(vflMethodNames(), ", "))
	}
	method, err := factory(data)
	if err != nil {
		return nil, err
	}
	if checker, ok := method.(vflRequestChecker); ok {
		if err := checker.checkRequest(dataRequest); err != nil {
			return nil, err
		}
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

// requestCycles returns data.cycles, or defaultCycles when it is not a number.
func requestCycles(data map[string]any) int64 {
	if value, ok := data["cycles"].(float64); ok {
		return int64(value)
	}
	return defaultCycles
}

// positiveInt reads a whole number of 1 or more from the request data.
// A missing field gives the default value.
func positiveInt(data map[string]any, field string, defaultValue int64) (int64, error) {
	value, present := data[field]
	if !present {
		return defaultValue, nil
	}

	number, ok := value.(float64)
	if !ok || number < 1 || number != math.Trunc(number) || number > math.MaxInt32 {
		return 0, fmt.Errorf("%s must be a whole number of 1 or more, got %v", field, value)
	}
	return int64(number), nil
}
