package connect

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The exit that follows a lost fixed exit, through a live window against an
// in-process network (ip_remote_multi_client_sticky.go). The platform answers
// discovery with several providers at once, as it does, so the enumerator has a
// candidate minted ahead when the exit is lost. Each test runs in a synctest
// bubble, so the window's timers run at their production values in virtual time.

// What the platform's calls take.
const (
	stickyNamedTestDiscoverDelay = 300 * time.Millisecond
	stickyNamedTestMintDelay     = 200 * time.Millisecond
)

// The providers, the platform's answers about them, and the routes from each
// window client to each provider. Safe for concurrent use.
type stickyNamedTestNetwork struct {
	ctx context.Context

	stateLock sync.Mutex
	// discovery's answer, in no order
	discoveredIds []Id
	// answered, by name and in discovery
	listed map[Id]bool
	// discovery answers nothing more, as a platform that cannot be reached
	// for a listing
	discoveryEnded bool
	providers      map[Id]*Client
	// window client id -> provider id -> removes the routes between the two,
	// and drops instead what the window client sends, unacknowledged
	cuts  map[Id]map[Id]func()
	kills map[Id]map[Id]func()
	// the window clients minted and handed back unused
	mintCount    int
	removedCount int
	// how long each provider's messages take to a window client, none when unset
	answerDelays map[Id]time.Duration
	// how long the carriers of a window client made now take to come up
	carrierDelay time.Duration
}

func newStickyNamedTestNetwork(ctx context.Context) *stickyNamedTestNetwork {
	return &stickyNamedTestNetwork{
		ctx:       ctx,
		listed:    map[Id]bool{},
		providers: map[Id]*Client{},
		cuts:      map[Id]map[Id]func(){},
		kills:     map[Id]map[Id]func(){},

		answerDelays: map[Id]time.Duration{},
	}
}

func (self *stickyNamedTestNetwork) addProvider(discovered bool) Id {
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	provider := NewClient(self.ctx, NewId(), NewNoContractClientOob(), settings)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.providers[provider.ClientId()] = provider
	self.listed[provider.ClientId()] = true
	if discovered {
		self.discoveredIds = append(self.discoveredIds, provider.ClientId())
	}
	return provider.ClientId()
}

// A discovered provider whose messages take delay to every window client.
func (self *stickyNamedTestNetwork) addProviderWithAnswerDelay(delay time.Duration) Id {
	providerId := self.addProvider(false)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.answerDelays[providerId] = delay
	self.discoveredIds = append(self.discoveredIds, providerId)
	return providerId
}

// Hands on each message of route after delay, in order.
func (self *stickyNamedTestNetwork) delayRoute(route Route, delay time.Duration) Route {
	type heldMessage struct {
		message []byte
		dueTime time.Time
	}
	delayed := make(Route)
	held := make(chan heldMessage, 1024)
	go func() {
		for {
			select {
			case message := <-route:
				held <- heldMessage{message, time.Now().Add(delay)}
			case <-self.ctx.Done():
				return
			}
		}
	}()
	go func() {
		for {
			select {
			case next := <-held:
				select {
				case <-time.After(time.Until(next.dueTime)):
				case <-self.ctx.Done():
					MessagePoolReturn(next.message)
					return
				}
				select {
				case delayed <- next.message:
				case <-self.ctx.Done():
					MessagePoolReturn(next.message)
					return
				}
			case <-self.ctx.Done():
				return
			}
		}
	}()
	return delayed
}

func (self *stickyNamedTestNetwork) closeProviders(t *testing.T) {
	for _, provider := range self.providers {
		provider.Cancel()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		if err := provider.CloseAndWait(ctx); err != nil {
			t.Errorf("provider close: %v", err)
		}
		cancel()
	}
}

// Implements MultiClientGenerator: discovery.
func (self *stickyNamedTestNetwork) NextDestinations(count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	time.Sleep(stickyNamedTestDiscoverDelay)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	destinations := map[MultiHopId]DestinationStats{}
	if self.discoveryEnded {
		return destinations, nil
	}
	for _, clientId := range self.discoveredIds {
		if destination := RequireMultiHopId(clientId); self.listed[clientId] && !slices.Contains(excludeDestinations, destination) {
			destinations[destination] = DestinationStats{}
		}
	}
	return destinations, nil
}

// Implements MultiClientGeneratorWithClientId.
func (self *stickyNamedTestNetwork) NextDestinationsForClientId(clientId Id, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	time.Sleep(stickyNamedTestDiscoverDelay)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	destinations := map[MultiHopId]DestinationStats{}
	if destination := RequireMultiHopId(clientId); self.listed[clientId] && !slices.Contains(excludeDestinations, destination) {
		destinations[destination] = DestinationStats{}
	}
	return destinations, nil
}

func (self *stickyNamedTestNetwork) NewClientArgs() (*MultiClientGeneratorClientArgs, error) {
	time.Sleep(stickyNamedTestMintDelay)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.mintCount += 1
	return &MultiClientGeneratorClientArgs{ClientId: NewId()}, nil
}

func (self *stickyNamedTestNetwork) RemoveClientArgs(args *MultiClientGeneratorClientArgs) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.removedCount += 1
}

func (self *stickyNamedTestNetwork) RemoveClientWithArgs(client *Client, args *MultiClientGeneratorClientArgs) {
	self.cutWindowClient(client.ClientId())
}

func (self *stickyNamedTestNetwork) NewClientSettings() *ClientSettings {
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	return settings
}

func (self *stickyNamedTestNetwork) FixedDestinationSize() (int, bool) {
	return 0, false
}

// A window client with routes to every provider.
func (self *stickyNamedTestNetwork) NewClient(ctx context.Context, args *MultiClientGeneratorClientArgs, clientSettings *ClientSettings) (*Client, error) {
	client := NewClient(ctx, args.ClientId, NewNoContractClientOob(), clientSettings)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	cuts := map[Id]func(){}
	kills := map[Id]func(){}
	for providerId, provider := range self.providers {
		toProvider := make(Route)
		toClient := make(Route)
		fromProvider := toClient
		if delay := self.answerDelays[providerId]; 0 < delay {
			fromProvider = self.delayRoute(toClient, delay)
		}
		clientSend := NewSendClientTransport(DestinationId(providerId))
		clientReceive := NewReceiveGatewayTransport()
		connectClient := func() {
			client.RouteManager().UpdateTransport(clientSend, []Route{toProvider})
			client.RouteManager().UpdateTransport(clientReceive, []Route{fromProvider})
		}
		if 0 < self.carrierDelay {
			time.AfterFunc(self.carrierDelay, func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				if self.cuts[args.ClientId] != nil {
					connectClient()
				}
			})
		} else {
			connectClient()
		}
		client.ContractManager().AddNoContractPeer(providerId)
		providerSend := NewSendClientTransport(DestinationId(args.ClientId))
		providerReceive := NewReceiveGatewayTransport()
		provider.RouteManager().UpdateTransport(providerReceive, []Route{toProvider})
		provider.RouteManager().UpdateTransport(providerSend, []Route{toClient})
		provider.ContractManager().AddNoContractPeer(args.ClientId)
		cutProvider := func() {
			provider.RouteManager().RemoveTransport(providerReceive)
			provider.RouteManager().RemoveTransport(providerSend)
		}
		cuts[providerId] = func() {
			client.RouteManager().RemoveTransport(clientSend)
			client.RouteManager().RemoveTransport(clientReceive)
			cutProvider()
		}
		kills[providerId] = func() {
			cutProvider()
			go func() {
				for {
					select {
					case message := <-toProvider:
						MessagePoolReturn(message)
					case <-self.ctx.Done():
						return
					}
				}
			}()
		}
	}
	self.cuts[args.ClientId] = cuts
	self.kills[args.ClientId] = kills
	return client, nil
}

// The window client loses every route it has: an outage of ours.
func (self *stickyNamedTestNetwork) cutWindowClient(windowClientId Id) {
	self.stateLock.Lock()
	cuts := self.cuts[windowClientId]
	delete(self.cuts, windowClientId)
	self.stateLock.Unlock()
	for _, cut := range cuts {
		cut()
	}
}

// The carriers of the window clients made from here on come up after delay.
func (self *stickyNamedTestNetwork) setCarrierDelay(delay time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.carrierDelay = delay
}

// The provider dies: the platform no longer answers it, and it acknowledges
// nothing the window client sends while the routes stay up, a verdict.
func (self *stickyNamedTestNetwork) killProvider(providerId Id, windowClientId Id) {
	self.stateLock.Lock()
	self.listed[providerId] = false
	kill := self.kills[windowClientId][providerId]
	self.stateLock.Unlock()
	kill()
}

func (self *stickyNamedTestNetwork) setListed(providerId Id, listed bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.listed[providerId] = listed
}

func (self *stickyNamedTestNetwork) endDiscovery() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.discoveryEnded = true
}

// A connection on the network under the profile, its settings changed by
// configure. Called inside the bubble.
func newStickyNamedTestClient(
	t *testing.T,
	network *stickyNamedTestNetwork,
	profile *PerformanceProfile,
	strict bool,
	configure ...func(settings *MultiClientSettings),
) *RemoteUserNatMultiClient {
	return newStickyNamedTestClientWithGenerator(t, network, network, profile, strict, configure...)
}

// The same through a generator that answers for the network.
func newStickyNamedTestClientWithGenerator(
	t *testing.T,
	network *stickyNamedTestNetwork,
	generator MultiClientGenerator,
	profile *PerformanceProfile,
	strict bool,
	configure ...func(settings *MultiClientSettings),
) *RemoteUserNatMultiClient {
	settings := DefaultMultiClientSettings()
	settings.Log = NewNoopLogger()
	// from the start, so no window forms under another profile
	settings.DefaultPerformanceProfile = profile
	if strict {
		// as a phone's windows are set, whose passes ask for one candidate
		settings.StrictWindowSizeHardMax = true
		settings.StrictWindowHandover = true
		settings.EvaluationPoolMultiple = 1
	}
	for _, configure := range configure {
		configure(settings)
	}
	multi := NewRemoteUserNatMultiClient(network.ctx, generator, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, protocol.ProvideMode_Network, settings)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := multi.CloseAndWait(ctx); err != nil {
			t.Errorf("multi client close: %v", err)
		}
		// the platform calls the close left behind end on their own
		time.Sleep(time.Second)
	})
	return multi
}

// The candidates the window names in its window list but does not hold: a
// candidate is named from its hand-out (windowCandidateName), so one the
// enumerator minted ahead and holds is among them.
func stickyNamedTestHeldCandidates(window *multiClientWindow) int {
	return len(window.windowListDestinations()) - len(window.unorderedClients())
}

// The window's exits: window client id -> provider id.
func stickyNamedTestExits(multi *RemoteUserNatMultiClient) map[Id]Id {
	exits := map[Id]Id{}
	_, providerEvents := multi.Monitor().Events()
	for windowClientId, providerEvent := range providerEvents {
		if providerEvent.State == ProviderStateAdded {
			exits[windowClientId] = providerEvent.EgressClientId
		}
	}
	return exits
}

// Polls the window in virtual time until met, and fails past bound. Returns how
// long it took.
func waitStickyNamedTestExits(t *testing.T, what string, multi *RemoteUserNatMultiClient, bound time.Duration, met func(exits map[Id]Id) bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !met(stickyNamedTestExits(multi)) {
		if bound < time.Since(start) {
			t.Fatalf("%s: not within %s, the window's exits are %v", what, bound, stickyNamedTestExits(multi))
		}
		time.Sleep(10 * time.Millisecond)
	}
	return time.Since(start)
}

func stickyNamedTestBubble(t *testing.T, body func(t *testing.T, network *stickyNamedTestNetwork)) {
	// the shared message pools are made outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		network := newStickyNamedTestNetwork(ctx)
		t.Cleanup(func() {
			network.closeProviders(t)
			cancel()
		})
		body(t, network)
	})
}

// What replaced a lost fixed exit, and how long after its removal.
type stickyNamedTestOutcome struct {
	fixedExit Id
	backup    Id
	next      Id
	elapsed   time.Duration
}

// Connects under Fixed IP with an exit as the backup, on a network whose
// discovery answers several providers, and loses the fixed exit as lose does
// while the window holds a candidate minted ahead. A desktop window holds one
// by itself (the enumerator mints the one its next pass takes); a strict
// window, as a phone's, holds one only by a race, so one is handed to it as
// its enumerator would when it holds none. Reports the exit that follows.
func stickyNamedTestReplace(
	t *testing.T,
	strict bool,
	lose func(network *stickyNamedTestNetwork, fixedExit Id, windowClientId Id),
) (outcome stickyNamedTestOutcome) {
	stickyNamedTestBubble(t, func(t *testing.T, network *stickyNamedTestNetwork) {
		for range 5 {
			network.addProvider(true)
		}
		outcome.backup = network.addProvider(false)
		profile := fixedIpTestProfile(WindowTypeQuality)
		profile.FixedIpBackup = &ProviderSpec{ClientId: &outcome.backup}
		multi := newStickyNamedTestClient(t, network, profile, strict)

		var windowClientId Id
		waitStickyNamedTestExits(t, "the fixed exit", multi, time.Minute, func(exits map[Id]Id) bool {
			for windowClientId, outcome.fixedExit = range exits {
			}
			return len(exits) == 1
		})
		// the pass that admitted it is over, and the enumerator waits
		time.Sleep(time.Second)
		synctest.Wait()
		window := multi.windows[WindowTypeQuality]
		held := stickyNamedTestHeldCandidates(window)
		if strict && held == 0 {
			candidate := &multiClientChannelArgs{
				Destination:                    RequireMultiHopId(network.addProvider(true)),
				MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{ClientId: NewId()},
				profileGeneration:              window.currentProfileGeneration(),
			}
			go window.offerPassCandidate(nil, candidate, time.Now().Add(window.settings.WindowExpandArgsTimeout))
		} else if held != 1 {
			t.Fatalf("strict=%t: the window holds %d candidates minted ahead, want 1", strict, held)
		}

		lose(network, outcome.fixedExit, windowClientId)
		waitStickyNamedTestExits(t, "the fixed exit's removal", multi, 2*time.Minute, func(exits map[Id]Id) bool {
			_, held := exits[windowClientId]
			return !held
		})
		outcome.elapsed = waitStickyNamedTestExits(t, "the next exit", multi, time.Minute, func(exits map[Id]Id) bool {
			for _, outcome.next = range exits {
			}
			return 0 < len(exits)
		})
	})
	return
}

// The named exit follows within the pass that found the hole: two calls to the
// platform and the evaluation. A pass that could not ask again would wait for
// the next one.
func stickyNamedTestRequirePrompt(t *testing.T, strict bool, outcome stickyNamedTestOutcome) {
	t.Helper()
	if bound := 5 * time.Second; bound < outcome.elapsed {
		t.Errorf("strict=%t: the next exit took %s, past %s", strict, outcome.elapsed, bound)
	}
	t.Logf("strict=%t: the next exit after %s", strict, outcome.elapsed)
}

// The root cause of a Fixed IP connection that came back from a short outage
// of ours on another provider's ip: the window held a discovery candidate
// minted ahead when it lost its fixed exit, and the next pass took it before
// the enumerator could ask for the fixed exit again by name. The provider still
// answers, so the next exit is the same provider.
func TestStickyOutageRedialsTheSameProviderNotAHeldCandidate(t *testing.T) {
	for _, strict := range []bool{false, true} {
		outcome := stickyNamedTestReplace(t, strict, func(network *stickyNamedTestNetwork, fixedExit Id, windowClientId Id) {
			network.cutWindowClient(windowClientId)
		})
		if outcome.next != outcome.fixedExit {
			t.Errorf("strict=%t: after an outage of ours the window moved to another provider, not back to its fixed exit", strict)
			continue
		}
		stickyNamedTestRequirePrompt(t, strict, outcome)
	}
}

// The same with the fixed exit offline: the platform no longer answers it, so
// the next exit is Fixed IP's backup, not the candidate held.
func TestStickyOfflineFixedExitMovesToTheBackupNotAHeldCandidate(t *testing.T) {
	for _, strict := range []bool{false, true} {
		outcome := stickyNamedTestReplace(t, strict, func(network *stickyNamedTestNetwork, fixedExit Id, windowClientId Id) {
			network.setListed(fixedExit, false)
			network.cutWindowClient(windowClientId)
		})
		if outcome.next != outcome.backup {
			t.Errorf("strict=%t: with the fixed exit offline the window moved to another provider, not to the backup", strict)
			continue
		}
		stickyNamedTestRequirePrompt(t, strict, outcome)
	}
}

// The same after a verdict: the fixed exit acknowledges nothing, so the next
// exit is Fixed IP's backup, not the candidate held.
func TestStickyVerdictMovesToTheBackupNotAHeldCandidate(t *testing.T) {
	for _, strict := range []bool{false, true} {
		outcome := stickyNamedTestReplace(t, strict, func(network *stickyNamedTestNetwork, fixedExit Id, windowClientId Id) {
			network.killProvider(fixedExit, windowClientId)
		})
		if outcome.next != outcome.backup {
			t.Errorf("strict=%t: after a verdict the window moved to another provider, not to the backup", strict)
			continue
		}
		stickyNamedTestRequirePrompt(t, strict, outcome)
	}
}

// The candidate an ordinary window holds is what it recovers with: a window
// that is not the user's Fixed IP fills the place of a lost exit from it, with
// no answer from the platform at all, as fast as before.
func TestOrdinaryWindowRecoversOnTheCandidateItHolds(t *testing.T) {
	for _, verdict := range []bool{false, true} {
		var exitCount int
		var elapsed time.Duration
		stickyNamedTestBubble(t, func(t *testing.T, network *stickyNamedTestNetwork) {
			for range 12 {
				network.addProvider(true)
			}
			multi := newStickyNamedTestClient(t, network, unfixedTestProfile(WindowTypeQuality), false)
			waitStickyNamedTestExits(t, "the window", multi, time.Minute, func(exits map[Id]Id) bool {
				return 2 <= len(exits)
			})
			time.Sleep(10 * time.Second)
			synctest.Wait()
			if held := stickyNamedTestHeldCandidates(multi.windows[WindowTypeQuality]); held != 1 {
				t.Fatalf("the window holds %d candidates minted ahead, want 1", held)
			}
			exits := stickyNamedTestExits(multi)
			exitCount = len(exits)
			network.endDiscovery()
			var windowClientId, exit Id
			for windowClientId, exit = range exits {
				break
			}
			if verdict {
				network.killProvider(exit, windowClientId)
			} else {
				network.cutWindowClient(windowClientId)
			}
			waitStickyNamedTestExits(t, "the lost exit's removal", multi, 2*time.Minute, func(exits map[Id]Id) bool {
				_, held := exits[windowClientId]
				return !held
			})
			elapsed = waitStickyNamedTestExits(t, "the window full again", multi, time.Minute, func(exits map[Id]Id) bool {
				return exitCount <= len(exits)
			})
		})
		// the held candidate's evaluation alone
		if bound := 5 * time.Second; bound < elapsed {
			t.Errorf("verdict=%t: the window took %s to fill the lost exit's place, past %s", verdict, elapsed, bound)
		}
		t.Logf("verdict=%t: %d exits, full again after %s", verdict, exitCount, elapsed)
	}
}

// The count a candidate carries, where it is stamped and judged: discovery
// listed before an exit the user named became due is refused, and so is
// discovery listed while the exit is still to be asked for; the round that
// takes the named exit is not, nor is discovery listed after it; a newer loss
// retires the named exit's candidate in turn.
func TestStickyNamedCountRefusesWhatWasListedBeforeTheNamedExit(t *testing.T) {
	lost := RequireMultiHopId(NewId())
	discovered := RequireMultiHopId(NewId())
	generator := &stickyRedialTestGenerator{
		discoveredDestinations: map[MultiHopId]DestinationStats{discovered: {}},
		onlineClientIds:        map[Id]bool{lost.Tail(): true},
	}
	window := stickyRedialTestWindow(generator, fixedIpTestProfile(WindowTypeSpeed))
	enumerate := func() *multiClientChannelArgs {
		t.Helper()
		ordered, err := window.enumerateDestinations(nil, false)
		if err != nil || len(ordered) != 1 {
			t.Fatalf("a round listed %d destinations (%v), want 1", len(ordered), err)
		}
		return &multiClientChannelArgs{
			Destination:           ordered[0].destination,
			stickyRedial:          ordered[0].stickyRedial,
			stickyNamedGeneration: ordered[0].stickyNamedGeneration,
		}
	}

	ahead := enumerate()
	if ahead.Destination != discovered || window.stickyNamedRefuses(ahead) {
		t.Fatal("discovery with no named exit due was refused")
	}
	window.rememberStickyNamed(&window.stickyRedial, lost, stickyRedialTestStats())
	if !window.stickyNamedRefuses(ahead) {
		t.Fatal("a candidate listed before the fixed exit was lost was not refused")
	}
	generation, pending := window.stickyNamedGeneration()
	if !pending {
		t.Fatal("the lost exit is not due")
	}
	// as a demand read lists, without asking for the named exit
	whilePending := &multiClientChannelArgs{Destination: discovered, stickyNamedGeneration: generation}
	if !window.stickyNamedRefuses(whilePending) {
		t.Fatal("discovery listed while the fixed exit was still to be asked for was not refused")
	}

	named := enumerate()
	if named.Destination != lost || !named.stickyRedial || window.stickyNamedRefuses(named) {
		t.Fatal("the round that asked for the fixed exit by name was refused")
	}
	after := enumerate()
	if after.Destination != discovered || window.stickyNamedRefuses(after) {
		t.Fatal("discovery listed after the fixed exit was asked for was refused")
	}

	window.rememberStickyNamed(&window.stickyBackupLoss, lost, stickyRedialTestStats())
	if !window.stickyNamedRefuses(named) || !window.stickyNamedRefuses(after) {
		t.Fatal("a newer loss did not retire the candidates listed before it")
	}
	// deferred and fixed destinations are the user's own choice
	if window.stickyNamedRefuses(&multiClientChannelArgs{Destination: lost, FixedDestination: true}) {
		t.Fatal("a fixed destination was refused")
	}
}
