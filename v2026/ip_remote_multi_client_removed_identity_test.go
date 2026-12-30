package connect

import (
	"context"
	"slices"
	"testing"
	"time"
)

// The live identities the restore snapshot holds, by client id.
func testingRestoreSnapshotClientIds(generator *ApiMultiClientGenerator) []Id {
	generator.identityState.mutex.Lock()
	defer generator.identityState.mutex.Unlock()
	clientIds := []Id{}
	for _, identity := range generator.identityState.snapshotWithLock() {
		clientIds = append(clientIds, identity.ClientId)
	}
	return clientIds
}

// A provider the user removed leaves the identity restore snapshot at once,
// at the removal and not at its client's asynchronous retirement, so a
// restart that outruns the retirement cannot restore its identity and dial it
// again (device finding 2026-12-07). A provider kept stays restorable.
func TestRemovedProviderLeavesTheRestoreSnapshotAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	removedProvider, keptProvider := NewId(), NewId()
	fixture := newModernConfirmFixture(t, ctx, []*ProviderSpec{{BestAvailable: true}}, nil, func(args *FindProviders2Args) (*FindProviders2Result, error) {
		return &FindProviders2Result{Providers: []*FindProvidersProvider{
			{ClientId: removedProvider},
			{ClientId: keptProvider},
		}}, nil
	})
	store := &fakeIdentityStore{}
	fixture.generator.SetIdentityStore(store)
	removedDestination := RequireMultiHopId(removedProvider)
	keptDestination := RequireMultiHopId(keptProvider)
	removedArgs, err := fixture.generator.NewClientArgsForDestinationContext(ctx, removedDestination)
	AssertEqual(t, err, nil)
	keptArgs, err := fixture.generator.NewClientArgsForDestinationContext(ctx, keptDestination)
	AssertEqual(t, err, nil)
	if got := testingRestoreSnapshotClientIds(fixture.generator); !slices.Contains(got, removedArgs.ClientId) || !slices.Contains(got, keptArgs.ClientId) {
		t.Fatalf("restorable before the removal: %v", got)
	}

	// the window's clients of both providers, as the window holds them
	settings := DefaultMultiClientSettings()
	newClient := func(args *MultiClientGeneratorClientArgs, destination MultiHopId) *multiClientChannel {
		clientCtx, clientCancel := context.WithCancel(ctx)
		return &multiClientChannel{
			ctx:      clientCtx,
			cancel:   clientCancel,
			settings: settings,
			args: &multiClientChannelArgs{
				MultiClientGeneratorClientArgs: *args,
				Destination:                    destination,
			},
			clientReceiveUnsub: func() {},
		}
	}
	window := &multiClientWindow{
		ctx:           ctx,
		log:           NewNoopLogger(),
		clients:       map[Id]*multiClientChannel{},
		resizeMonitor: NewMonitor(),
		generator:     fixture.generator,
	}
	window.clients[removedArgs.ClientId] = newClient(removedArgs, removedDestination)
	window.clients[keptArgs.ClientId] = newClient(keptArgs, keptDestination)

	if !window.removeProvider(removedProvider) {
		t.Fatal("the window did not remove the provider")
	}
	got := testingRestoreSnapshotClientIds(fixture.generator)
	if slices.Contains(got, removedArgs.ClientId) || !slices.Contains(got, keptArgs.ClientId) {
		t.Fatalf("the restore snapshot right after the removal: %v", got)
	}
	waitForPersisted(t, store, "the store without the removed provider", func(identities []*WindowClientIdentity) bool {
		clientIds := []Id{}
		for _, identity := range identities {
			clientIds = append(clientIds, identity.ClientId)
		}
		return !slices.Contains(clientIds, removedArgs.ClientId) && slices.Contains(clientIds, keptArgs.ClientId)
	})
}
