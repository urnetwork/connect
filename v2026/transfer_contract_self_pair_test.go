// A client never asks the platform for a contract to itself: the contract
// manager, the multi-client generator's destinations and its balance probe.
package connect

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Captures every contract request a client sends, with the frame ownership
// production out-of-band controls keep.
type selfPairCaptureOob struct {
	stateLock       sync.Mutex
	createContracts []*protocol.CreateContract
}

func (self *selfPairCaptureOob) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
	for _, frame := range frames {
		message, err := FromFrame(frame)
		MessagePoolReturn(frame.MessageBytes)
		if err != nil {
			continue
		}
		if createContract, ok := message.(*protocol.CreateContract); ok {
			self.stateLock.Lock()
			self.createContracts = append(self.createContracts, createContract)
			self.stateLock.Unlock()
		}
	}
	callback(nil, nil)
}

// The destinations of the requests captured so far.
func (self *selfPairCaptureOob) destinationIds(t *testing.T) []Id {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	destinationIds := []Id{}
	for _, createContract := range self.createContracts {
		destinationId, err := IdFromBytes(createContract.DestinationId)
		if err != nil {
			t.Fatal(err)
		}
		destinationIds = append(destinationIds, destinationId)
	}
	return destinationIds
}

// A contract key whose destination is the client's own id sends nothing, for
// a direct, a force-stream and a companion contract, whichever entry point
// asks, and reports that nothing is in flight. A key to another client is
// still sent, so the capture reads the real request path. The platform
// refuses a self-pair, and one it once created could not settle.
func TestContractManagerNeverAsksForAContractToItself(t *testing.T) {
	capture := &selfPairCaptureOob{}
	clientId := NewId()
	client := NewClient(context.Background(), clientId, capture, DefaultClientSettings())
	defer client.Cancel()

	for _, contractKey := range []ContractKey{
		{Destination: DestinationId(clientId)},
		{Destination: DestinationId(clientId), ForceStream: true},
		{Destination: DestinationId(clientId), CompanionContract: true},
		{Destination: DestinationId(clientId), EncryptionRole: sequenceTlsRoleServer},
	} {
		if client.ContractManager().createContract(contractKey, 0, ByteCount(1024)) {
			t.Errorf("a contract to itself (%+v) was reported in flight", contractKey)
		}
		client.ContractManager().CreateContract(contractKey, 0, ByteCount(1024))
	}
	if destinationIds := capture.destinationIds(t); len(destinationIds) != 0 {
		t.Fatalf("the client asked for %d contracts to itself", len(destinationIds))
	}

	peerId := NewId()
	if !client.ContractManager().createContract(ContractKey{Destination: DestinationId(peerId)}, 0, ByteCount(1024)) {
		t.Fatal("a contract to a peer was not asked for")
	}
	destinationIds := capture.destinationIds(t)
	if len(destinationIds) != 1 || destinationIds[0] != peerId {
		t.Fatalf("the peer's contract request was not sent: %v", destinationIds)
	}
}

// A generator whose caller did not exclude the device's own client never
// hands it out as a destination: neither named by a fixed spec nor answered
// by discovery. Discovery is asked to exclude it too. The device's window to
// itself would ask for a contract that names one client as both parties.
func TestApiGeneratorNeverGivesTheDevicesOwnClient(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	deviceClientId := NewId()
	peerId := NewId()
	var stateLock sync.Mutex
	discoveryExcludes := map[Id]bool{}
	discovery := localDiscoveryTestFunc(func(_ context.Context, _ string, args *FindProviders2Args) (*FindProviders2Result, error) {
		stateLock.Lock()
		defer stateLock.Unlock()
		for _, clientId := range args.ExcludeClientIds {
			discoveryExcludes[clientId] = true
		}
		// a platform that answers the caller itself, as one before the
		// caller's exclusion did
		return &FindProviders2Result{Providers: []*FindProvidersProvider{
			{ClientId: deviceClientId},
			{ClientId: peerId},
		}}, nil
	})
	strategySettings := DefaultClientStrategySettings()
	strategySettings.EnableResilient = false
	strategySettings.RequestTimeout = time.Second
	strategy := NewClientStrategy(ctx, strategySettings)
	defer strategy.Close()
	generatorSettings := DefaultApiMultiClientGeneratorSettings()
	generatorSettings.ProviderDiscovery = discovery
	generator := NewApiMultiClientGenerator(
		ctx,
		[]*ProviderSpec{{ClientId: &deviceClientId}, {BestAvailable: true}},
		strategy,
		nil,
		"https://api.example",
		"jwt",
		"wss://connect.example",
		"test",
		"test",
		"test",
		&deviceClientId,
		DefaultClientSettings,
		generatorSettings,
	)
	defer generator.CloseAndWait(context.Background())

	destinations, err := generator.NextDestinations(4, nil, "quality")
	if err != nil {
		t.Fatal(err)
	}
	deviceDestination := RequireMultiHopId(deviceClientId)
	if _, ok := destinations[deviceDestination]; ok {
		t.Fatal("the generator gave the device's own client as a destination")
	}
	if _, ok := destinations[RequireMultiHopId(peerId)]; !ok {
		t.Fatalf("the generator lost the discovered peer: %d destinations", len(destinations))
	}
	stateLock.Lock()
	excluded := discoveryExcludes[deviceClientId]
	stateLock.Unlock()
	if !excluded {
		t.Fatal("discovery was not asked to exclude the device's own client")
	}
}

// A balance probe for the device's own client asks the platform nothing and
// answers unknown; a probe for another destination still asks.
func TestApiGeneratorBalanceProbeNeverAsksForTheDevicesOwnClient(t *testing.T) {
	short := protocol.ContractError_InsufficientBalance
	api, strategy := authObservationTestApi(t.Context(), nil, true, serialTestRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Error("the probe contacted the public api")
		return nil, errors.New("forbidden")
	}))
	defer api.Close()
	control := &balanceProbeTestControl{answer: func(*protocol.CreateContract) (*protocol.CreateContractResult, error) {
		return &protocol.CreateContractResult{Error: &short}, nil
	}}
	settings := DefaultApiMultiClientGeneratorSettings()
	settings.ClientControl = control
	deviceClientId := NewId()
	generator := NewApiMultiClientGenerator(t.Context(), nil, strategy, nil,
		"https://api.probe.example", "synthetic-device-token", "wss://platform.probe.example",
		"synthetic probe", "synthetic", "test", &deviceClientId, DefaultClientSettings, settings)
	defer generator.CloseAndWait(t.Context())

	if outcome := generator.ProbeBalance(t.Context(), deviceClientId); outcome != BalanceProbeUnknown {
		t.Errorf("a probe for the device's own client answered %s, want unknown", outcome)
	}
	control.stateLock.Lock()
	selfRequests := len(control.creates)
	control.stateLock.Unlock()
	if selfRequests != 0 {
		t.Fatalf("a probe for the device's own client asked for %d contracts", selfRequests)
	}

	if outcome := generator.ProbeBalance(t.Context(), NewId()); outcome != BalanceProbeShort {
		t.Errorf("a probe for a peer answered %s, want short", outcome)
	}
	control.stateLock.Lock()
	peerRequests := len(control.creates)
	control.stateLock.Unlock()
	if peerRequests != 1 {
		t.Fatalf("a probe for a peer asked for %d contracts, want one", peerRequests)
	}
}
