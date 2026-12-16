package connect

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type heldReplacementProviderLookup struct {
	entered chan struct{}
	release chan struct{}
}

func (self *heldReplacementProviderLookup) FindProviders2(ctx context.Context, _ string, _ *FindProviders2Args) (*FindProviders2Result, error) {
	close(self.entered)
	select {
	case <-self.release:
		return &FindProviders2Result{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestServiceRefreshPreparesH1DuringProviderLookup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	hello := make(chan struct{}, 1)
	platform := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		t.Error("preparation sent an HTTP request during provider lookup")
		http.NotFound(w, request)
	}))
	platform.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		select {
		case hello <- struct{}{}:
		default:
		}
		return nil, nil
	}}
	platform.StartTLS()
	defer platform.Close()
	strategy, _ := newDeliveryTestStrategy(t, platform.Client().Transport.(*http.Transport).TLSClientConfig.Clone())
	lookup := &heldReplacementProviderLookup{entered: make(chan struct{}), release: make(chan struct{})}
	settings := DefaultApiMultiClientGeneratorSettings()
	settings.ProviderDiscovery = lookup
	settings.PlatformTransportMode = TransportModeH1
	settings.PlatformTransportSettingsGenerator = func() *PlatformTransportSettings {
		settings := DefaultPlatformTransportSettings()
		settings.EnableH1Plus, settings.V2H1Auth = true, true
		settings.PlatformTransportBudget = NewPlatformTransportBudget(settings.H1MemoryReservationByteCount()*2, 2)
		return settings
	}
	sourceId := NewId()
	generator := NewApiMultiClientGenerator(ctx, []*ProviderSpec{{}}, strategy, nil, platform.URL, generatorCredentialTestJwt(t, sourceId),
		"wss://"+strings.TrimPrefix(platform.URL, "https://"), "", "", "", &sourceId, DefaultClientSettings, settings)
	defer generator.cancel()

	window := discoveryRetryTestWindow(t)
	window.ctx, window.generator = ctx, generator
	evaluation := &multiClientEvaluationOwner{}
	window.beginDiscoveryAcquisition(evaluation, ctx, time.Now().Add(3*time.Second), 1, 2)
	defer window.endDiscoveryAcquisition(evaluation)
	window.beginDiscoveryDemandSlot(evaluation)
	update := newMultiClientChannelUpdate(ctx, unboundFlowTcpPath(52900))
	defer update.Close()
	update.discoveryAttemptStamp.Store(1)
	refresh := &tcpSynRetry{update: update}
	update.synRetry = refresh
	defer func() { update.synRetry = nil }()
	victim := &multiClientChannel{ctx: ctx}
	victim.serviceRefreshReservation.Store(refresh)
	window.serviceRefreshOwner, window.serviceRefreshVictim, window.serviceRefreshStamp = refresh, victim, 1
	read := &discoveryDemandRead{owner: evaluation, slot: window.discoveryDemand.slot, ctx: window.discoveryDemand.slotCtx,
		deadline: time.Now().Add(3 * time.Second), need: flowNeed{ipVersion: 4}, update: update, stamp: 1, members: window.clients}
	done := make(chan error, 1)
	go func() {
		_, _, err := window.listDiscoveryDemand(read, nil)
		done <- err
	}()
	defer func() {
		close(lookup.release)
		if err := <-done; err != nil {
			t.Errorf("finish held provider lookup: %v", err)
		}
	}()
	select {
	case <-lookup.entered:
	case <-ctx.Done():
		t.Fatal("provider lookup did not start")
	}
	select {
	case <-hello:
	case <-time.After(time.Second):
		t.Fatal("H1 TLS preparation did not start while provider lookup was held")
	}
}
