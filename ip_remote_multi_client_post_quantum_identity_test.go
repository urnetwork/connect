package connect

import (
	"context"
	"sync"
	"testing"
	"time"
)

// A generator over one best-available spec whose find-providers2 requests go
// to answer, recorded. clientSettings is its window clients' settings factory.
func newPostQuantumIdentityGenerator(
	t *testing.T,
	clientSettings func() *ClientSettings,
	answer func(*FindProviders2Args) *FindProviders2Result,
) (*ApiMultiClientGenerator, func() []*FindProviders2Args) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	strategySettings := DefaultClientStrategySettings()
	strategySettings.EnableResilient = false
	strategySettings.RequestTimeout = time.Second
	strategy := NewClientStrategy(ctx, strategySettings)
	t.Cleanup(strategy.Close)
	var stateLock sync.Mutex
	var requests []*FindProviders2Args
	generatorSettings := DefaultApiMultiClientGeneratorSettings()
	generatorSettings.ProviderDiscovery = localDiscoveryTestFunc(func(_ context.Context, _ string, args *FindProviders2Args) (*FindProviders2Result, error) {
		stateLock.Lock()
		requests = append(requests, args)
		stateLock.Unlock()
		return answer(args), nil
	})
	generator := NewApiMultiClientGenerator(
		ctx,
		[]*ProviderSpec{{BestAvailable: true}},
		strategy,
		nil,
		"https://api.example",
		"synthetic-token",
		"wss://platform.example",
		"test",
		"test",
		"test",
		nil,
		clientSettings,
		generatorSettings,
	)
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		_ = generator.CloseAndWait(closeCtx)
	})
	return generator, func() []*FindProviders2Args {
		stateLock.Lock()
		defer stateLock.Unlock()
		taken := requests
		requests = nil
		return taken
	}
}

// Strict post-quantum identity is the platform's to start (PQ-IDENTITY.md
// §3.6, the owner's rule D8 runs there): an answer to a post-quantum request
// that says strict makes every later Required window client strict, a later
// answer without it ends it, and an answer to a request without the
// requirement says nothing. Other modes and the given settings are untouched.
func TestWindowClientsFollowThePlatformStrictPostQuantumIdentity(t *testing.T) {
	var answerLock sync.Mutex
	strict := true
	generator, takeRequests := newPostQuantumIdentityGenerator(t, DefaultClientSettings, func(args *FindProviders2Args) *FindProviders2Result {
		answerLock.Lock()
		defer answerLock.Unlock()
		return &FindProviders2Result{PostQuantumIdentityStrict: strict}
	})
	required := DefaultEncryptionSettings()
	required.Mode = EncryptionModeRequired
	opportunistic := DefaultEncryptionSettings()
	opportunistic.Mode = EncryptionModeOpportunistic
	ctx := context.Background()

	// before any answer, and for a request without the requirement
	_, err := generator.NextDestinationsContext(ctx, 1, nil, "quality")
	AssertEqual(t, err, nil)
	AssertEqual(t, generator.windowClientEncryptionSettings(required), required)

	generator.SetPostQuantumEncryption(true)
	_, err = generator.NextDestinationsContext(ctx, 1, nil, "quality")
	AssertEqual(t, err, nil)
	strictSettings := generator.windowClientEncryptionSettings(required)
	if strictSettings == required || !strictSettings.RequirePostQuantumIdentity || strictSettings.Mode != EncryptionModeRequired {
		t.Fatalf("a Required window client after the platform's word is not strict: %+v", strictSettings)
	}
	AssertEqual(t, required.RequirePostQuantumIdentity, false)
	AssertEqual(t, generator.windowClientEncryptionSettings(opportunistic), opportunistic)
	// the client itself asked for nothing: the platform's rule decided
	for _, request := range takeRequests() {
		AssertEqual(t, request.RequirePostQuantumIdentity, false)
	}

	answerLock.Lock()
	strict = false
	answerLock.Unlock()
	_, err = generator.NextDestinationsContext(ctx, 1, nil, "quality")
	AssertEqual(t, err, nil)
	AssertEqual(t, generator.windowClientEncryptionSettings(required), required)
}

// The code-level switch: window clients whose settings are strict make every
// post-quantum discovery ask for listed providers only, and only while
// post-quantum encryption is on.
func TestStrictSettingsAskDiscoveryForListedProviders(t *testing.T) {
	strictClientSettings := func() *ClientSettings {
		settings := DefaultClientSettings()
		settings.EncryptionSettings.RequirePostQuantumIdentity = true
		return settings
	}
	generator, takeRequests := newPostQuantumIdentityGenerator(t, strictClientSettings, func(*FindProviders2Args) *FindProviders2Result {
		return &FindProviders2Result{}
	})
	ctx := context.Background()
	_, err := generator.NextDestinationsContext(ctx, 1, nil, "quality")
	AssertEqual(t, err, nil)
	for _, request := range takeRequests() {
		AssertEqual(t, request.RequirePostQuantumIdentity, false)
	}
	generator.SetPostQuantumEncryption(true)
	_, err = generator.NextDestinationsContext(ctx, 1, nil, "quality")
	AssertEqual(t, err, nil)
	requests := takeRequests()
	if len(requests) == 0 {
		t.Fatal("no discovery request")
	}
	for _, request := range requests {
		AssertEqual(t, request.RequireModernProvider, true)
		AssertEqual(t, request.RequirePostQuantumIdentity, true)
	}
	generator.SetPostQuantumEncryption(false)
	_, err = generator.NextDestinationsContext(ctx, 1, nil, "quality")
	AssertEqual(t, err, nil)
	for _, request := range takeRequests() {
		AssertEqual(t, request.RequirePostQuantumIdentity, false)
	}
}
