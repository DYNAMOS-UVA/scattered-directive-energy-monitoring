package main

import (
	"fmt"
	"slices"
	"strings"

	pb "github.com/Jorrit05/DYNAMOS/pkg/proto"
)

// Helper stewards of fedEncrypt.
const (
	aggregatorSteward = "aggregator"
	authoritySteward  = "authority"
)

// defaultEncryptedBatchSize is the batch size of the fed-encrypt branch.
const defaultEncryptedBatchSize int64 = 64

// fedEncryptMethod is VFL with functional encryption (FedV): a logistic
// regression, trained without any party seeing the data of another party.
//
//   - The authority makes the keys: a multi-input key (MIFE) for the feature
//     dimension and a single-input key (SIFE) for the sample dimension.
//   - The parties are the clients and the server. The clients hold features,
//     the server holds the labels.
//   - The aggregator keeps the weights, decrypts only the aggregated values it
//     has decryption keys for, and updates the weights.
//
// The job uses other services than the neural-network methods (vfl-party,
// vfl-aggregator and vfl-authority), so it has its own request type. One
// round is one cycle.
type fedEncryptMethod struct {
	sampleBatchSize int64

	// Job state, kept between rounds (a method is made per request). parties
	// is the party order of the current keys: the clients, sorted, then the
	// server. weights holds the serialised weights of the clients, in that
	// order. A new party set needs new keys, so the round initializes again.
	parties []string
	weights []any
}

func newFedEncryptMethod(data map[string]any) (vflMethod, error) {
	batch, err := positiveInt(data, "sample_batch_size", defaultEncryptedBatchSize)
	if err != nil {
		return nil, err
	}
	return &fedEncryptMethod{sampleBatchSize: batch}, nil
}

func (*fedEncryptMethod) name() string { return "fedencrypt" }

func (*fedEncryptMethod) rounds(cycles int64) int64 { return cycles }

func (*fedEncryptMethod) roundOf(cycle int64) int64 { return cycle }

func (m *fedEncryptMethod) metadata(int64) map[string]any {
	return map[string]any{
		"sample_batch_size": m.sampleBatchSize,
		"model":             "logistic_regression",
	}
}

func (*fedEncryptMethod) requestType() string { return vflEncryptedRequestType }

func (*fedEncryptMethod) helpers() []string {
	return []string{aggregatorSteward, authoritySteward}
}

// checkRequest refuses the options that need the neural-network services.
func (*fedEncryptMethod) checkRequest(dataRequest map[string]any) error {
	if dpOptionEnabled(dataRequest) {
		return fmt.Errorf("fedencrypt does not support differential privacy")
	}
	data, _ := dataRequest["data"].(map[string]any)
	if export, _ := data["export_models"].(bool); export {
		return fmt.Errorf("fedencrypt does not support export_models")
	}
	return nil
}

// fedEncryptRound holds the endpoints of one round.
type fedEncryptRound struct {
	vflRound
	clientOrder []string          // clients, sorted
	parties     []string          // clientOrder, then the server
	partyURLs   map[string]string // party -> url
	aggregator  string            // url
	authority   string            // url
}

// runRound sets up the keys when the parties changed, then runs one round with
// the phases server_sample, party_encrypt, authority_feature_keys,
// aggregator_features, server_error, authority_sample_key and aggregator_update.
// The accuracy is the one of the batch, before the update.
func (m *fedEncryptMethod) runRound(r vflRound) (vflRoundResult, error) {
	result := vflRoundResult{extra: map[string]any{}}

	round, err := newFedEncryptRound(r)
	if err != nil {
		return result, err
	}

	keySetup := !slices.Equal(round.parties, m.parties)
	result.extra["key_setup"] = keySetup
	if keySetup {
		if err := m.initialize(&result, round); err != nil {
			return result, fmt.Errorf("key setup: %w", err)
		}
	}

	// The server samples the batch.
	sample := startPhase("server_sample")
	result.phases = append(result.phases, sample)
	response, err := m.send(sample, r, r.serverAuth, r.serverUrl, "vflSampleBatchRequest", map[string]any{
		"sample_batch_size": m.sampleBatchSize,
	})
	sample.finish()
	if err != nil {
		return result, fmt.Errorf("server sample: %w", err)
	}
	indexes := response.GetData().GetFields()["sample_batch_indexes"].GetStringValue()
	if indexes == "" {
		return result, fmt.Errorf("server sample returned no indexes")
	}

	// Every party encrypts its part of the batch. The clients also get their weights.
	encrypt := startPhase("party_encrypt")
	result.phases = append(result.phases, encrypt)
	bodies, err := clientBodies(r.dataRequest, round.parties, "vflExtractCiphertextsRequest", func(index int) map[string]any {
		data := map[string]any{"sample_batch_indexes": indexes}
		if index < len(round.clientOrder) {
			data["weights"] = m.weights[index]
		}
		return data
	})
	if err != nil {
		encrypt.finish()
		return result, err
	}
	responses, err := sendToClients(encrypt, round.partyURLs, round.parties, bodies, true)
	encrypt.finish()
	if err != nil {
		return result, fmt.Errorf("party encrypt: %w", err)
	}
	featureCiphertexts := make([]any, 0, len(round.parties))
	sampleCiphertexts := make([]any, 0, len(round.clientOrder))
	for index, party := range round.parties {
		fields := responses[strings.ToLower(party)].GetData().GetFields()
		feature := fields["feature_dimension"].GetStringValue()
		if feature == "" {
			return result, fmt.Errorf("party %s returned no feature ciphertext", party)
		}
		featureCiphertexts = append(featureCiphertexts, feature)

		// Only the clients encrypt samples: the server holds labels, not features.
		if index < len(round.clientOrder) {
			samples := fields["sample_dimension"].GetListValue().AsSlice()
			if len(samples) == 0 {
				return result, fmt.Errorf("client %s returned no sample ciphertexts", party)
			}
			sampleCiphertexts = append(sampleCiphertexts, samples)
		}
	}

	// The authority gives keys to decrypt the weighted features of each sample.
	featureKeys := startPhase("authority_feature_keys")
	result.phases = append(result.phases, featureKeys)
	response, err = m.send(featureKeys, r, authoritySteward, round.authority, "vflMIFEDKGenerationRequest", map[string]any{})
	featureKeys.finish()
	if err != nil {
		return result, fmt.Errorf("authority feature keys: %w", err)
	}
	keys := response.GetData().GetFields()["dks_features_mife"].GetListValue().AsSlice()
	if len(keys) == 0 {
		return result, fmt.Errorf("authority returned no feature decryption keys")
	}

	// The aggregator decrypts the sum over the parties, one value per sample.
	features := startPhase("aggregator_features")
	result.phases = append(result.phases, features)
	response, err = m.send(features, r, aggregatorSteward, round.aggregator, "vflFeaturesDecryptionRequest", map[string]any{
		"dks_features_mife":            keys,
		"encrypted_features_dimension": featureCiphertexts,
	})
	features.finish()
	if err != nil {
		return result, fmt.Errorf("aggregator features: %w", err)
	}
	decrypted := response.GetData().GetFields()["decrypted_features_dimension"].GetListValue().AsSlice()
	if len(decrypted) == 0 {
		return result, fmt.Errorf("aggregator returned no decrypted features")
	}

	// The server compares the predictions with its labels.
	serverError := startPhase("server_error")
	result.phases = append(result.phases, serverError)
	response, err = m.send(serverError, r, r.serverAuth, r.serverUrl, "vflCalculateAccuracyRequest", map[string]any{
		"decrypted_features_dimension": decrypted,
	})
	serverError.finish()
	if err != nil {
		return result, fmt.Errorf("server error: %w", err)
	}
	fields := response.GetData().GetFields()
	accuracy, ok := response.GetData().AsMap()["batch_accuracy"].(float64)
	if !ok {
		return result, fmt.Errorf("server returned no accuracy")
	}
	logisticError := fields["logistic_error"].GetListValue().AsSlice()
	if len(logisticError) == 0 {
		return result, fmt.Errorf("server returned no logistic error")
	}
	result.accuracy = accuracy * 100
	result.extra["batch_loss"] = fields["batch_loss"].GetNumberValue()

	// The authority gives a key to decrypt the gradient of each feature.
	sampleKey := startPhase("authority_sample_key")
	result.phases = append(result.phases, sampleKey)
	response, err = m.send(sampleKey, r, authoritySteward, round.authority, "vflSIFEDKGenerationRequest", map[string]any{
		"logistic_error": logisticError,
	})
	sampleKey.finish()
	if err != nil {
		return result, fmt.Errorf("authority sample key: %w", err)
	}
	key := response.GetData().GetFields()["dk_samples_sife"].GetStringValue()
	if key == "" {
		return result, fmt.Errorf("authority returned no sample decryption key")
	}

	// The aggregator decrypts the gradients and updates the weights.
	update := startPhase("aggregator_update")
	result.phases = append(result.phases, update)
	response, err = m.send(update, r, aggregatorSteward, round.aggregator, "vflSamplesDecryptionRequest", map[string]any{
		"dk_samples_sife":             key,
		"encrypted_samples_dimension": sampleCiphertexts,
	})
	update.finish()
	if err != nil {
		return result, fmt.Errorf("aggregator update: %w", err)
	}
	weights, err := clientWeights(response, len(round.clientOrder))
	if err != nil {
		return result, err
	}
	m.weights = weights

	return result, nil
}

// initialize gives every party its keys and gets the weights from the
// aggregator. The aggregator keeps the weights of parties it already knows.
func (m *fedEncryptMethod) initialize(result *vflRoundResult, round fedEncryptRound) error {
	r := round.vflRound
	setup := startPhase("key_setup")
	result.phases = append(result.phases, setup)
	defer setup.finish()

	response, err := m.send(setup, r, authoritySteward, round.authority, "vflInitializeRequest", map[string]any{
		"parties_size": len(round.parties),
		"batch_size":   m.sampleBatchSize,
	})
	if err != nil {
		return fmt.Errorf("authority: %w", err)
	}
	fields := response.GetData().GetFields()
	encryptionKeys := fields["mife_encryption_keys"].GetListValue().AsSlice()
	sifePublicKey := fields["sife_public_key"].GetStringValue()
	mifePublicKey := fields["mife_public_key"].GetStringValue()
	if len(encryptionKeys) != len(round.parties) || sifePublicKey == "" || mifePublicKey == "" {
		return fmt.Errorf("authority returned %d encryption keys for %d parties", len(encryptionKeys), len(round.parties))
	}

	bodies, err := clientBodies(r.dataRequest, round.parties, "vflInitializeRequest", func(index int) map[string]any {
		return map[string]any{
			"mife_encryption_key": encryptionKeys[index],
			"sife_public_key":     sifePublicKey,
		}
	})
	if err != nil {
		return err
	}
	responses, err := sendToClients(setup, round.partyURLs, round.parties, bodies, true)
	if err != nil {
		return fmt.Errorf("parties: %w", err)
	}

	// The aggregator needs the number of features of each client.
	partiesFeatures := make([]any, 0, len(round.clientOrder))
	for _, client := range round.clientOrder {
		size := responses[strings.ToLower(client)].GetData().GetFields()["features_size"].GetNumberValue()
		if size < 1 {
			return fmt.Errorf("client %s reported no features", client)
		}
		partiesFeatures = append(partiesFeatures, map[string]any{"party_id": client, "features_size": size})
	}

	response, err = m.send(setup, r, aggregatorSteward, round.aggregator, "vflInitializeRequest", map[string]any{
		"parties_size":     len(round.parties),
		"batch_size":       m.sampleBatchSize,
		"mife_public_key":  mifePublicKey,
		"sife_public_key":  sifePublicKey,
		"parties_features": partiesFeatures,
		"learning_rate":    r.learningRate,
	})
	if err != nil {
		return fmt.Errorf("aggregator: %w", err)
	}
	weights, err := clientWeights(response, len(round.clientOrder))
	if err != nil {
		return err
	}

	m.parties = round.parties
	m.weights = weights
	return nil
}

// send sends one message to one steward and returns the parsed response.
func (m *fedEncryptMethod) send(phase *phaseRecorder, r vflRound, steward, url, messageType string, data map[string]any) (*pb.MicroserviceCommunication, error) {
	body, err := messageBody(r.dataRequest, messageType, data)
	if err != nil {
		return nil, err
	}
	return sendToServer(phase, steward, url, body)
}

// newFedEncryptRound fixes the party order and finds the helper endpoints.
func newFedEncryptRound(r vflRound) (fedEncryptRound, error) {
	round := fedEncryptRound{
		vflRound:    r,
		clientOrder: sortedClients(r.clients),
		aggregator:  r.helpers[aggregatorSteward],
		authority:   r.helpers[authoritySteward],
	}
	if round.aggregator == "" || round.authority == "" {
		return round, fmt.Errorf("fedencrypt needs the %s and the %s", aggregatorSteward, authoritySteward)
	}
	if len(round.clientOrder) == 0 {
		return round, fmt.Errorf("fedencrypt needs at least one client")
	}

	round.parties = append(slices.Clone(round.clientOrder), r.serverAuth)
	round.partyURLs = map[string]string{r.serverAuth: r.serverUrl}
	for client, url := range r.clients {
		round.partyURLs[client] = url
	}
	return round, nil
}

// clientWeights returns the serialised weights of an aggregator response.
func clientWeights(response *pb.MicroserviceCommunication, clients int) ([]any, error) {
	weights := response.GetData().GetFields()["weights"].GetListValue().AsSlice()
	if len(weights) != clients {
		return nil, fmt.Errorf("aggregator returned %d weights for %d clients", len(weights), clients)
	}
	for _, weight := range weights {
		if text, ok := weight.(string); !ok || text == "" {
			return nil, fmt.Errorf("aggregator returned invalid weights")
		}
	}
	return weights, nil
}
