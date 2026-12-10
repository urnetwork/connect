package connect

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A generator over one best-available spec whose find-providers2 requests go
// to answer, recorded. clientSettings is its window clients' settings factory.
func newPostQuantumIdentityGenerator(
	t *testing.T,
	clientSettings func() *ClientSettings,
	answer func(*FindProviders2Args) *FindProviders2Result,
	configure ...func(*ApiMultiClientGeneratorSettings),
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
	for _, c := range configure {
		c(generatorSettings)
	}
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

// The code-level switch: a generator whose settings force strict post-quantum
// identity makes every post-quantum discovery ask for listed providers only,
// and only while post-quantum encryption is on, and makes every Required window
// client strict.
func TestStrictSettingsAskDiscoveryForListedProviders(t *testing.T) {
	generator, takeRequests := newPostQuantumIdentityGenerator(t, DefaultClientSettings, func(*FindProviders2Args) *FindProviders2Result {
		return &FindProviders2Result{}
	}, func(settings *ApiMultiClientGeneratorSettings) {
		settings.RequirePostQuantumIdentity = true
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
	required := DefaultEncryptionSettings()
	required.Mode = EncryptionModeRequired
	if strict := generator.windowClientEncryptionSettings(required); strict == required || !strict.RequirePostQuantumIdentity {
		t.Fatal("a Required window client of a strict generator is not strict")
	}
	generator.SetPostQuantumEncryption(false)
	_, err = generator.NextDestinationsContext(ctx, 1, nil, "quality")
	AssertEqual(t, err, nil)
	for _, request := range takeRequests() {
		AssertEqual(t, request.RequirePostQuantumIdentity, false)
	}
}

// The root cause of the post-quantum connect deadlock: SetPostQuantumEncryption
// called the client settings factory, and its caller may hold a lock that
// factory takes. The sdk's device builds its multi client under its state lock,
// and its factory takes the same lock, so every post-quantum connect hung.
// Setting post-quantum encryption either way must not call the factory, here a
// factory that takes the lock the caller holds, as the device's does.
func TestSetPostQuantumEncryptionCallsNoClientSettingsFactory(t *testing.T) {
	var stateLock sync.Mutex
	var calls atomic.Int32
	factory := func() *ClientSettings {
		calls.Add(1)
		// the device's factory: never reached while the caller holds the lock
		if stateLock.TryLock() {
			stateLock.Unlock()
		}
		return DefaultClientSettings()
	}
	generator, _ := newPostQuantumIdentityGenerator(t, factory, func(*FindProviders2Args) *FindProviders2Result {
		return &FindProviders2Result{}
	})
	for _, postQuantumEncryption := range []bool{true, false, true} {
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			generator.SetPostQuantumEncryption(postQuantumEncryption)
		}()
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("SetPostQuantumEncryption called the client settings factory %d times", n)
	}
}
