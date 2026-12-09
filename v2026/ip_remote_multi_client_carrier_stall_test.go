// The S21 shape (device stall 2026-12-08), composed: a real multi client over
// in-process providers whose window clients' transports wait for one of the
// phone's platform carriers, as the platform's do.
package connect

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The listings the in-process providers answer: each window asks for its own.
type carrierStallPool int

const (
	// ipv4 dualproto providers, for the quality window
	carrierStallPoolQuality carrierStallPool = iota
	// ipv4 dualproto providers, for the speed window
	carrierStallPoolSpeed
	// ipv4 tcp-only providers, for the limited window
	carrierStallPoolTcp
)

type carrierStallProvider struct {
	pool        carrierStallPool
	client      *Client
	destination MultiHopId
	stats       DestinationStats
}

// One window client's transport: its routes attach only once it holds a
// carrier.
type carrierStallTransport struct {
	attach  func()
	detach  func()
	carried bool
}

// A capability-aware generator over in-process providers and a phone's
// carriers. Every window client's transport takes one of carrierCount
// carriers, first come first served, before its routes attach, and returns it
// when the generator retires the client. The device's provider holds its own
// carriers beside them. A transport waiting for a carrier sends and receives
// nothing, so its evaluation ping goes unanswered until it gets one.
type carrierStallGenerator struct {
	testingEmptyMultiClientGenerator

	t         *testing.T
	stateLock sync.Mutex
	providers []*carrierStallProvider
	// the pools listed so far
	open map[carrierStallPool]bool
	// each window client's provider and transport
	clientProviders map[Id]*carrierStallProvider
	transports      map[Id]*carrierStallTransport
	// the window clients waiting for a carrier, in order
	waiting []*carrierStallTransport
	clients []*Client

	carrierCount int
	// the carriers held, the provider's included
	carriersHeld int
	// the provider's carriers, and how many more it waits for
	providerHeld   int
	providerWanted int

	// the most window clients ever waiting for a carrier at once
	maxWaiting int
	// window clients retired while they waited for a carrier
	starved int
}

var _ MultiClientGeneratorWithCapabilities = (*carrierStallGenerator)(nil)
var _ MultiClientGeneratorWithDestination = (*carrierStallGenerator)(nil)

func newCarrierStallGenerator(t *testing.T, carrierCount int, providerCarriers int) *carrierStallGenerator {
	return &carrierStallGenerator{
		t:               t,
		open:            map[carrierStallPool]bool{},
		clientProviders: map[Id]*carrierStallProvider{},
		transports:      map[Id]*carrierStallTransport{},
		carrierCount:    carrierCount,
		carriersHeld:    providerCarriers,
		providerHeld:    providerCarriers,
	}
}

func (self *carrierStallGenerator) addProviders(ctx context.Context, pool carrierStallPool, count int) {
	capabilities := capabilityClassB
	if pool == carrierStallPoolTcp {
		capabilities = capabilityClassD
	}
	for range count {
		providerSettings := DefaultClientSettingsWithBufferSize(testClientTransferBufferSize)
		providerSettings.Log = NewNoopLogger()
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), providerSettings)
		provider := &carrierStallProvider{
			pool:        pool,
			client:      client,
			destination: RequireMultiHopId(client.ClientId()),
			stats: DestinationStats{
				IpFamily:     capabilities.IpFamily(),
				Capabilities: capabilities,
			},
		}
		self.stateLock.Lock()
		self.providers = append(self.providers, provider)
		self.stateLock.Unlock()
	}
}

// The pool is listed from now on.
func (self *carrierStallGenerator) openPool(pool carrierStallPool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.open[pool] = true
}

func (self *carrierStallGenerator) SelectorMode() (bool, bool) {
	return true, true
}

// The limited window asks for tcp providers, the speed window by its rank
// mode, and the quality window for the rest.
func (self *carrierStallGenerator) NextDestinationsWithCapabilities(count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter, providerSelect FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	pool := carrierStallPoolQuality
	if providerSelect.Protocol == ProviderProtocolCapabilityTcp {
		pool = carrierStallPoolTcp
	} else if rankMode == WindowTypeSpeed.RankMode() {
		pool = carrierStallPoolSpeed
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	destinations := map[MultiHopId]DestinationStats{}
	if !self.open[pool] {
		return destinations, true, nil
	}
	held := map[*carrierStallProvider]bool{}
	for _, provider := range self.clientProviders {
		held[provider] = true
	}
	for _, provider := range self.providers {
		if count <= len(destinations) {
			break
		}
		if provider.pool != pool || held[provider] || slices.Contains(excludeDestinations, provider.destination) {
			continue
		}
		destinations[provider.destination] = provider.stats
	}
	return destinations, true, nil
}

func (self *carrierStallGenerator) NextDestinationsWithCapabilitiesContext(ctx context.Context, count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter, providerSelect FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	return self.NextDestinationsWithCapabilities(count, excludeDestinations, rankMode, ipFamily, providerSelect)
}

func (self *carrierStallGenerator) NextDestinationsForClientIdWithCapabilities(clientId Id, excludeDestinations []MultiHopId, rankMode string, providerSelect FindProvidersSelect) (map[MultiHopId]DestinationStats, bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	destinations := map[MultiHopId]DestinationStats{}
	for _, provider := range self.providers {
		if provider.destination.Tail() == clientId && self.open[provider.pool] && !slices.Contains(excludeDestinations, provider.destination) {
			destinations[provider.destination] = provider.stats
		}
	}
	return destinations, true, nil
}

func (self *carrierStallGenerator) NewClientArgsForDestination(destination MultiHopId) (*MultiClientGeneratorClientArgs, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, provider := range self.providers {
		if provider.destination == destination {
			args := &MultiClientGeneratorClientArgs{ClientId: NewId()}
			self.clientProviders[args.ClientId] = provider
			return args, nil
		}
	}
	return nil, errors.New("unknown destination")
}

func (self *carrierStallGenerator) NewClientSettings() *ClientSettings {
	settings := DefaultClientSettingsWithBufferSize(testClientTransferBufferSize)
	settings.Log = NewNoopLogger()
	return settings
}

// Builds the client, whose transport takes a free carrier or waits for one.
func (self *carrierStallGenerator) NewClient(ctx context.Context, args *MultiClientGeneratorClientArgs, clientSettings *ClientSettings) (*Client, error) {
	self.stateLock.Lock()
	provider := self.clientProviders[args.ClientId]
	self.stateLock.Unlock()
	if provider == nil {
		return nil, errors.New("client args were not minted for a destination")
	}
	client := NewClient(ctx, args.ClientId, NewNoContractClientOob(), clientSettings)
	client.ContractManager().AddNoContractPeer(provider.client.ClientId())
	provider.client.ContractManager().AddNoContractPeer(client.ClientId())
	routeSend := make(chan []byte)
	routeReceive := make(chan []byte)
	transportSend := NewSendGatewayTransport()
	transportReceive := NewReceiveGatewayTransport()
	providerTransportSend := NewSendClientTransport(DestinationId(args.ClientId))
	providerTransportReceive := NewReceiveGatewayTransport()
	transport := &carrierStallTransport{
		attach: func() {
			client.RouteManager().UpdateTransport(transportSend, []Route{routeSend})
			client.RouteManager().UpdateTransport(transportReceive, []Route{routeReceive})
			provider.client.RouteManager().UpdateTransport(providerTransportReceive, []Route{routeSend})
			provider.client.RouteManager().UpdateTransport(providerTransportSend, []Route{routeReceive})
		},
		detach: func() {
			client.RouteManager().RemoveTransport(transportSend)
			client.RouteManager().RemoveTransport(transportReceive)
			provider.client.RouteManager().RemoveTransport(providerTransportReceive)
			provider.client.RouteManager().RemoveTransport(providerTransportSend)
		},
	}
	attach := func() {}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.clients = append(self.clients, client)
		self.transports[args.ClientId] = transport
		if self.providerWanted == 0 && self.carriersHeld < self.carrierCount {
			self.carriersHeld += 1
			transport.carried = true
			attach = transport.attach
		} else {
			self.waiting = append(self.waiting, transport)
			self.maxWaiting = max(self.maxWaiting, len(self.waiting))
		}
	}()
	attach()
	return client, nil
}

// Grants free carriers, the provider's first, then the waiting transports in
// order. Returns their attaches, to run with no lock held.
func (self *carrierStallGenerator) grantWithLock() []func() {
	attaches := []func(){}
	for self.carriersHeld < self.carrierCount {
		if 0 < self.providerWanted {
			self.providerWanted -= 1
			self.providerHeld += 1
			self.carriersHeld += 1
			continue
		}
		if len(self.waiting) == 0 {
			break
		}
		transport := self.waiting[0]
		self.waiting = self.waiting[1:]
		transport.carried = true
		self.carriersHeld += 1
		attaches = append(attaches, transport.attach)
	}
	return attaches
}

// Retires the client's transport: its carrier returns, or it stops waiting
// for one.
func (self *carrierStallGenerator) RemoveClientArgs(args *MultiClientGeneratorClientArgs) {
	run := func() []func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.clientProviders, args.ClientId)
		transport := self.transports[args.ClientId]
		if transport == nil {
			return nil
		}
		delete(self.transports, args.ClientId)
		if !transport.carried {
			self.waiting = slices.DeleteFunc(self.waiting, func(waiting *carrierStallTransport) bool {
				return waiting == transport
			})
			self.starved += 1
			return nil
		}
		self.carriersHeld -= 1
		return append([]func(){transport.detach}, self.grantWithLock()...)
	}()
	for _, f := range run {
		f()
	}
}

func (self *carrierStallGenerator) RemoveClientWithArgs(client *Client, args *MultiClientGeneratorClientArgs) {
	self.RemoveClientArgs(args)
}

// The device's provider stops: its carriers return.
func (self *carrierStallGenerator) stopProvider() {
	run := func() []func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.carriersHeld -= self.providerHeld
		self.providerHeld = 0
		self.providerWanted = 0
		return self.grantWithLock()
	}()
	for _, f := range run {
		f()
	}
}

// The device's provider starts: it takes count carriers, waiting first in
// line for the ones not free.
func (self *carrierStallGenerator) startProvider(count int) {
	run := func() []func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.providerWanted += count
		return self.grantWithLock()
	}()
	for _, f := range run {
		f()
	}
}

type carrierStallSnapshot struct {
	windowCarriers int
	providerHeld   int
	waiting        int
	maxWaiting     int
	starved        int
}

func (self *carrierStallGenerator) snapshot() carrierStallSnapshot {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return carrierStallSnapshot{
		windowCarriers: self.carriersHeld - self.providerHeld,
		providerHeld:   self.providerHeld,
		waiting:        len(self.waiting),
		maxWaiting:     self.maxWaiting,
		starved:        self.starved,
	}
}

func (self *carrierStallGenerator) clientList() []*Client {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.clients)
}

func (self *carrierStallGenerator) providerList() []*carrierStallProvider {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.providers)
}

// Each window's installed clients, warned ones included: each holds a carrier.
func carrierStallMembers(multiClient *RemoteUserNatMultiClient) map[WindowType]int {
	members := map[WindowType]int{}
	for windowType, window := range multiClient.windows {
		installed, _ := strictHandoverTestCounts(window)
		members[windowType] = installed
	}
	return members
}

func carrierStallState(multiClient *RemoteUserNatMultiClient, generator *carrierStallGenerator) string {
	members := carrierStallMembers(multiClient)
	snapshot := generator.snapshot()
	return fmt.Sprintf(
		"members quality=%d speed=%d limited=%d; window carriers=%d provider carriers=%d waiting=%d; candidates timed out waiting for a carrier=%d",
		members[WindowTypeQuality],
		members[WindowTypeSpeed],
		members[WindowTypeLimited],
		snapshot.windowCarriers,
		snapshot.providerHeld,
		snapshot.waiting,
		snapshot.starved,
	)
}

// The S21 shape: 16 carriers, 3 held by the provider, windows configured for
// quality 10, speed 2 and limited 10, and the limited window's providers
// listed first, then the quality window's, then the speed window's.
//
// Without the carrier policy the limited window took 10 of the 13 carriers
// left, quality 3, and every later candidate's transport waited for a carrier
// while its evaluation clock ran out: Connected was never reached (quality
// needs 10, speed 2). Under it (capacity 13, reserve 2, speed then quality),
// speed takes its 2 and quality its share of 9, which is its minimum under the
// carriers, and Connected holds; the limited window takes only what they
// leave, none (the owner's choice, 2026-12-08: "Keep it"), and 2 carriers
// stay free for candidates. No candidate waits for a carrier. When the provider stops, the 3 carriers return: quality takes its
// 10 and the limited window the 2 left. When it starts again, the limited
// window gives its 2 up and quality returns to 9.
func TestWindowCarriersS21Shape(t *testing.T) {
	const (
		carrierCount     = 16
		providerCarriers = 3
	)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		resetBackendDegraded()
		// registered first, so it runs last: after the clients have closed
		t.Cleanup(resetBackendDegraded)
		ctx, cancel := context.WithCancel(t.Context())
		generator := newCarrierStallGenerator(t, carrierCount, providerCarriers)
		generator.addProviders(ctx, carrierStallPoolQuality, 24)
		generator.addProviders(ctx, carrierStallPoolSpeed, 8)
		generator.addProviders(ctx, carrierStallPoolTcp, 16)

		settings := DefaultMultiClientSettings()
		settings.Log = NewNoopLogger()
		settings.ProviderProbe = false
		settings.HeartbeatInterval = 0
		// the windows of a 64 MiB phone (sdk mobile_memory_policy.go)
		settings.StandingReserve = false
		settings.StrictWindowSizeHardMax = true
		settings.WindowSizes = map[WindowType]WindowSizeSettings{
			WindowTypeQuality: {
				WindowSizeMin:            10,
				WindowSizeMax:            10,
				WindowSizeHardMax:        10,
				WindowSizeReconnectScale: 1,
			},
			WindowTypeSpeed: {
				WindowSizeMin:            2,
				WindowSizeMax:            2,
				WindowSizeHardMax:        2,
				FixedWindowSize:          2,
				WindowSizeReconnectScale: 1,
			},
		}
		settings.WindowCarrierCapacity = carrierCount - providerCarriers

		multiClient := NewRemoteUserNatMultiClient(
			ctx,
			generator,
			func(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {},
			protocol.ProvideMode_Network,
			settings,
		)
		t.Cleanup(func() {
			if err := multiClient.CloseAndWait(context.Background()); err != nil {
				t.Errorf("close multi client: %s", err)
			}
			cancel()
			for _, client := range generator.clientList() {
				client.CloseAndWait(context.Background())
			}
			for _, provider := range generator.providerList() {
				provider.client.CloseAndWait(context.Background())
			}
		})
		if multiClient.windows[WindowTypeLimited] == nil {
			t.Fatal("the multi client built no limited window")
		}
		connected := func() bool {
			return multiClient.Monitor().WindowExpandEvent().MinSatisfied
		}
		everConnected := false
		watch := func(duration time.Duration, step time.Duration) {
			for end := time.Now().Add(duration); time.Now().Before(end); {
				time.Sleep(step)
				if connected() {
					everConnected = true
				}
			}
		}

		generator.openPool(carrierStallPoolTcp)
		watch(3*time.Minute, 5*time.Second)
		generator.openPool(carrierStallPoolQuality)
		watch(3*time.Minute, 5*time.Second)
		generator.openPool(carrierStallPoolSpeed)
		watch(3*time.Minute, 5*time.Second)

		if !everConnected || !connected() {
			t.Fatalf("Connected was never reached: %s", carrierStallState(multiClient, generator))
		}
		// Connected holds, and the shares hold, for minutes
		for range 24 {
			time.Sleep(5 * time.Second)
			members := carrierStallMembers(multiClient)
			if !connected() {
				t.Fatalf("Connected did not hold: %s", carrierStallState(multiClient, generator))
			}
			if members[WindowTypeSpeed] != 2 || members[WindowTypeQuality] != 9 || members[WindowTypeLimited] != 0 {
				t.Fatalf("want speed 2, quality 9 (its share) and limited 0 (no leftover): %s", carrierStallState(multiClient, generator))
			}
			if snapshot := generator.snapshot(); carrierCount-providerCarriers-snapshot.windowCarriers < settings.WindowCarrierCandidateReserve {
				t.Fatalf("fewer than %d carriers free for candidates: %s", settings.WindowCarrierCandidateReserve, carrierStallState(multiClient, generator))
			}
		}

		// the provider stops: its 3 carriers return to the windows
		generator.stopProvider()
		multiClient.SetWindowCarrierCapacity(carrierCount)
		time.Sleep(2 * time.Minute)
		members := carrierStallMembers(multiClient)
		if !connected() || members[WindowTypeSpeed] != 2 || members[WindowTypeQuality] != 10 || members[WindowTypeLimited] != 2 {
			t.Fatalf("not providing, want speed 2, quality 10 and limited 2 (the leftover): %s", carrierStallState(multiClient, generator))
		}
		if snapshot := generator.snapshot(); carrierCount-snapshot.windowCarriers < settings.WindowCarrierCandidateReserve {
			t.Fatalf("not providing, fewer than %d carriers free for candidates: %s", settings.WindowCarrierCandidateReserve, carrierStallState(multiClient, generator))
		}

		// the provider starts again: the limited window gives its exits up,
		// and quality returns to its share
		multiClient.SetWindowCarrierCapacity(carrierCount - providerCarriers)
		generator.startProvider(providerCarriers)
		for range 24 {
			time.Sleep(5 * time.Second)
			if !connected() {
				t.Fatalf("Connected did not hold when the provider started: %s", carrierStallState(multiClient, generator))
			}
		}
		members = carrierStallMembers(multiClient)
		snapshot := generator.snapshot()
		if members[WindowTypeSpeed] != 2 || members[WindowTypeQuality] != 9 || members[WindowTypeLimited] != 0 || snapshot.providerHeld != providerCarriers {
			t.Fatalf("providing again, want speed 2, quality 9, limited 0 and the provider's 3: %s", carrierStallState(multiClient, generator))
		}

		if snapshot.maxWaiting != 0 || snapshot.starved != 0 {
			t.Fatalf("candidates waited for a carrier (at most %d at once): %s", snapshot.maxWaiting, carrierStallState(multiClient, generator))
		}
	})
}
