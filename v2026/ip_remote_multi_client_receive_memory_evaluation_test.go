package connect

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A window candidate whose provider answered while the device had no memory to
// open its answers is not blamed for the missing session. Under required
// encryption a client opens nothing before its decode slot is paid
// (prepareReceiveDecodeMemory), so with the device's memory full of what others
// hold, the provider's part of the handshake is dropped, copy after copy, until
// the evaluation's time is over.
//
// The live window runs in virtual time over one in-process provider, as in
// ip_remote_multi_client_sticky_named_test.go, with one memory over the send,
// receive and packet queues of its clients, as a phone's.

// The in-process network with that memory, and the identity keys required
// encryption needs. Safe for concurrent use.
type receiveMemoryTestNetwork struct {
	*stickyNamedTestNetwork
	required bool
	memory   *TransferMemoryBudget
	provider *Client

	keyLock sync.Mutex
	clients map[Id]*Client
	// makes the provider answer nothing more, for each window client
	silence []func()
	silent  bool
	// runs once a window client is built
	clientBuilt func()
}

func newReceiveMemoryTestNetwork(network *stickyNamedTestNetwork, required bool) *receiveMemoryTestNetwork {
	self := &receiveMemoryTestNetwork{
		stickyNamedTestNetwork: network,
		required:               required,
		memory:                 NewTransferMemoryBudgetWithParent(mib(4), NewTransferMemoryBudget(mib(4))),
		clients:                map[Id]*Client{},
	}
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	self.encrypt(settings, EncryptionModeOpportunistic)
	self.provider = NewClient(network.ctx, NewId(), NewNoContractClientOob(), settings)
	providerId := self.provider.ClientId()
	self.clients[providerId] = self.provider
	network.providers[providerId] = self.provider
	network.listed[providerId] = true
	network.discoveredIds = append(network.discoveredIds, providerId)
	return self
}

func (self *receiveMemoryTestNetwork) encrypt(settings *ClientSettings, mode EncryptionMode) {
	settings.EncryptionSettings.Mode = mode
	// no contracts here, so no companion contract carries the replies
	settings.EncryptionSettings.EncryptionControlUseCompanion = false
	settings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(peerId Id) func(context.Context) ([]byte, error) {
		return func(context.Context) ([]byte, error) {
			self.keyLock.Lock()
			defer self.keyLock.Unlock()
			if client := self.clients[peerId]; client != nil {
				return client.ClientKeyManager().PublicKey(), nil
			}
			return nil, nil
		}
	}
}

func (self *receiveMemoryTestNetwork) NewClientSettings() *ClientSettings {
	settings := self.stickyNamedTestNetwork.NewClientSettings()
	settings.SendBufferSettings.ResendQueueBudget = NewTransferMemoryBudgetWithParent(mib(4), self.memory)
	settings.SendBufferSettings.ResendQueueRetainedByteAccounting = true
	settings.ReceiveBufferSettings.ReceiveQueueBudget = NewTransferMemoryBudgetWithParent(mib(4), self.memory)
	settings.ReceiveBufferSettings.ReceiveQueueRetainedByteAccounting = true
	settings.ReceiveBufferSettings.PackQueueBudget = NewTransferMemoryBudgetWithParent(mib(4), self.memory)
	if self.required {
		self.encrypt(settings, EncryptionModeRequired)
	}
	return settings
}

func (self *receiveMemoryTestNetwork) NewClient(ctx context.Context, args *MultiClientGeneratorClientArgs, clientSettings *ClientSettings) (*Client, error) {
	client, err := self.stickyNamedTestNetwork.NewClient(ctx, args, clientSettings)
	self.stateLock.Lock()
	silence := self.kills[args.ClientId][self.provider.ClientId()]
	self.stateLock.Unlock()
	self.keyLock.Lock()
	defer self.keyLock.Unlock()
	self.clients[args.ClientId] = client
	self.silence = append(self.silence, silence)
	if self.silent {
		silence()
	}
	if self.clientBuilt != nil {
		self.clientBuilt()
	}
	return client, err
}

func (self *receiveMemoryTestNetwork) silenceProvider() {
	self.keyLock.Lock()
	defer self.keyLock.Unlock()
	self.silent = true
	for _, silence := range self.silence {
		silence()
	}
}

// An evaluation that ended, and how long it took.
type receiveMemoryTestEnd struct {
	state   ProviderState
	elapsed time.Duration
}

// Connects a window to the one provider with the memory full for fullTime.
// The provider answers nothing from silentTime on, never when negative. Runs
// until the window has its exit, or an evaluation counted against the provider,
// within bound, and returns how each evaluation ended.
func receiveMemoryTestConnect(t *testing.T, network *receiveMemoryTestNetwork, fullTime time.Duration, silentTime time.Duration, bound time.Duration) (ends []receiveMemoryTestEnd, window *multiClientWindow, log *recordingLogger) {
	t.Helper()
	others := NewTransferMemoryBudgetWithParent(mib(4), network.memory)
	if !others.TryReserve(mib(4)) {
		t.Fatal("the memory was not free")
	}
	time.AfterFunc(fullTime, func() { others.Release(mib(4)) })
	switch {
	case silentTime == 0:
		network.silenceProvider()
	case 0 < silentTime:
		time.AfterFunc(silentTime, network.silenceProvider)
	}

	log = newRecordingLogger()
	settings := DefaultMultiClientSettings()
	settings.Log = log
	settings.DefaultPerformanceProfile = fixedIpTestProfile(WindowTypeQuality)
	settings.StrictWindowSizeHardMax = true
	settings.StrictWindowHandover = true
	settings.EvaluationPoolMultiple = 1
	connectTime := time.Now()
	multi := NewRemoteUserNatMultiClient(network.ctx, network, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, protocol.ProvideMode_Network, settings)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := multi.CloseAndWait(ctx); err != nil {
			t.Errorf("multi client close: %v", err)
		}
		// the memory and the calls the close left behind end on their own
		time.Sleep(fullTime + time.Second)
	})
	window = multi.windows[WindowTypeQuality]

	var stateLock sync.Mutex
	startTimes := map[Id]time.Time{}
	done := make(chan struct{})
	end := sync.OnceFunc(func() { close(done) })
	unsub := window.monitor.AddMonitorEventCallback(func(_ *WindowExpandEvent, providerEvents map[Id]*ProviderEvent, _ bool) {
		stateLock.Lock()
		defer stateLock.Unlock()
		for windowClientId, providerEvent := range providerEvents {
			switch providerEvent.State {
			case ProviderStateInEvaluation:
				startTimes[windowClientId] = providerEvent.EventTime
			case ProviderStateNotAdded, ProviderStateEvaluationFailed, ProviderStateAdded:
				startTime, ok := startTimes[windowClientId]
				if !ok {
					// it started before the callback was added
					startTime = connectTime
				}
				ends = append(ends, receiveMemoryTestEnd{providerEvent.State, providerEvent.EventTime.Sub(startTime)})
				if providerEvent.State != ProviderStateNotAdded {
					end()
				}
			}
		}
	})
	defer unsub()
	select {
	case <-done:
	case <-time.After(bound):
		t.Fatalf("the evaluations did not come to an end within %s", bound)
	}
	stateLock.Lock()
	defer stateLock.Unlock()
	return ends, window, log
}

// Whether the window leaves the provider out of discovery, and whether it tries
// it after one that has not failed.
func receiveMemoryTestBlamed(window *multiClientWindow, providerId Id) (cooledOff bool, last bool) {
	excluded := map[MultiHopId]bool{}
	window.cooloff.addExclusions(excluded, time.Now(), window.cooloffTimeout())
	destination := RequireMultiHopId(providerId)
	ordered := window.failedProviders.order([]enumeratedDestination{{destination: destination}, {destination: RequireMultiHopId(NewId())}})
	return excluded[destination], ordered[0].destination != destination
}

// The root cause: a healthy provider whose answers were dropped until its
// evaluation was as good as over. The candidate ends, at the end of its time
// and no sooner, so the window does not turn over candidates; the provider is
// not cooled off, goes to no last place and is not counted; and it is the exit
// once there is memory.
func TestEvaluationWithoutReceiveMemoryIsNotProviderFailure(t *testing.T) {
	for _, fullTime := range []time.Duration{23 * time.Second, 100 * time.Second} {
		stickyNamedTestBubble(t, func(t *testing.T, base *stickyNamedTestNetwork) {
			network := newReceiveMemoryTestNetwork(base, true)
			ends, window, log := receiveMemoryTestConnect(t, network, fullTime, -1, 5*time.Minute)
			if cooledOff, last := receiveMemoryTestBlamed(window, network.provider.ClientId()); cooledOff || last {
				t.Errorf("full for %s: the provider was blamed: cooled off %t, last %t", fullTime, cooledOff, last)
			}
			if failures := window.failureCounts(time.Now())[windowFailureProvider]; failures != 0 {
				t.Errorf("full for %s: %d provider failures were counted", fullTime, failures)
			}
			if ends[len(ends)-1].state != ProviderStateAdded || len(ends) < 2 {
				t.Fatalf("full for %s: the evaluations ended %v, want failed ones and then the exit", fullTime, ends)
			}
			for _, end := range ends[:len(ends)-1] {
				if end.state != ProviderStateNotAdded || end.elapsed < window.settings.PingTimeout {
					t.Errorf("full for %s: an evaluation ended %s after %s, want %s after the whole %s", fullTime, end.state, end.elapsed, ProviderStateNotAdded, window.settings.PingTimeout)
				}
			}
			if lines := log.linesWith("[multi]evaluation device had no memory to receive"); len(lines) == 0 {
				t.Errorf("full for %s: the missing memory was not logged", fullTime)
			}
		})
	}
}

// Guard: memory that comes in time costs the provider nothing, its first
// evaluation passes. Passes before and after the change.
func TestEvaluationReceiveMemoryInTimePasses(t *testing.T) {
	for _, fullTime := range []time.Duration{3 * time.Second, 19 * time.Second} {
		stickyNamedTestBubble(t, func(t *testing.T, base *stickyNamedTestNetwork) {
			ends, _, _ := receiveMemoryTestConnect(t, newReceiveMemoryTestNetwork(base, true), fullTime, -1, time.Minute)
			if len(ends) != 1 || ends[0].state != ProviderStateAdded {
				t.Errorf("full for %s: the evaluations ended %v, want one that passed", fullTime, ends)
			}
		})
	}
}

// Guard: a candidate that has its slot needs no more memory for its
// evaluation, so memory that others fill right after it was built costs the
// provider nothing: the handshake's messages are opened in the slot and held
// nowhere. Passes before and after the change.
func TestEvaluationMemoryFilledAfterTheSlotPasses(t *testing.T) {
	stickyNamedTestBubble(t, func(t *testing.T, base *stickyNamedTestNetwork) {
		network := newReceiveMemoryTestNetwork(base, true)
		others := NewTransferMemoryBudgetWithParent(mib(4), network.memory)
		var filled ByteCount
		network.clientBuilt = func() {
			free := network.memory.Available()
			if others.TryReserve(free) {
				filled += free
			}
		}
		ends, _, _ := receiveMemoryTestConnect(t, network, 0, -1, time.Minute)
		if len(ends) != 1 || ends[0].state != ProviderStateAdded || filled == 0 {
			t.Errorf("filled %d bytes: the evaluations ended %v, want one that passed", filled, ends)
		}
		others.Release(filled)
	})
}

// Guard: a provider that is silent is blamed as ever, though the memory was
// full too: it answered nothing that could have been dropped, or it fell silent
// while most of its time was left. Passes before and after the change.
func TestEvaluationSilentProviderWithoutReceiveMemoryIsProviderFailure(t *testing.T) {
	for _, c := range []struct {
		fullTime   time.Duration
		silentTime time.Duration
	}{
		{fullTime: 100 * time.Second, silentTime: 0},
		{fullTime: 5 * time.Second, silentTime: 5 * time.Second},
	} {
		stickyNamedTestBubble(t, func(t *testing.T, base *stickyNamedTestNetwork) {
			network := newReceiveMemoryTestNetwork(base, true)
			ends, window, _ := receiveMemoryTestConnect(t, network, c.fullTime, c.silentTime, time.Minute)
			if len(ends) != 1 || ends[0].state != ProviderStateEvaluationFailed {
				t.Fatalf("full for %s, silent from %s: the evaluations ended %v, want the first counted", c.fullTime, c.silentTime, ends)
			}
			if cooledOff, last := receiveMemoryTestBlamed(window, network.provider.ClientId()); !cooledOff || !last {
				t.Errorf("full for %s, silent from %s: cooled off %t, last %t, want both", c.fullTime, c.silentTime, cooledOff, last)
			}
		})
	}
}

// Guard: without encryption an evaluation needs none of this memory: the ping
// is exempt from the send queue's, and its receipt is opened without a slot.
// Passes before and after the change.
func TestEvaluationWithoutEncryptionNeedsNoMemory(t *testing.T) {
	stickyNamedTestBubble(t, func(t *testing.T, base *stickyNamedTestNetwork) {
		ends, _, _ := receiveMemoryTestConnect(t, newReceiveMemoryTestNetwork(base, false), 100*time.Second, -1, time.Minute)
		if len(ends) != 1 || ends[0].state != ProviderStateAdded || time.Second < ends[0].elapsed {
			t.Errorf("the evaluations ended %v, want one that passed at once", ends)
		}
	})
}

// Which dropped frames speak for the provider: those that found the memory full
// of what others hold. A client without its slot has opened nothing of the
// provider's. A frame too large for the slot, paid or not, was dropped for a
// size its sender chose.
func TestReceiveDecodeRefusalNotedForTheProviderAlone(t *testing.T) {
	providerId := NewId()
	small, large := 1280, 24*1024
	for _, c := range []struct {
		name     string
		sourceId Id
		size     int
		slotPaid bool
		want     bool
	}{
		{name: "an answer without a slot", sourceId: providerId, size: small, want: true},
		{name: "another client's message", sourceId: NewId(), size: small},
		{name: "an answer larger than the first slot", sourceId: providerId, size: large},
		{name: "an answer larger than the paid slot", sourceId: providerId, size: large, slotPaid: true},
	} {
		memory := NewTransferMemoryBudget(mib(1))
		attempt := &providerEvaluationAttempt{owner: &providerEvaluationState{}, destinationId: providerId}
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeRequired
		settings.ReceiveBufferSettings.ReceiveQueueBudget = NewTransferMemoryBudgetWithParent(mib(1), memory)
		settings.SendBufferSettings.providerEvaluation = attempt
		if !c.slotPaid {
			memory.Reserve(memory.Available())
		}
		ctx, cancel := context.WithCancel(context.Background())
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		if c.slotPaid {
			memory.Reserve(memory.Available())
		}
		route := make(Route)
		client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{route})
		wire := receiveMemoryScanTestWire(TransferPath{SourceId: c.sourceId, DestinationId: client.ClientId()}, make([]byte, c.size), false)
		route <- MessagePoolCopy(wire)
		for client.ReceiveStats().ReceiveDecodePressureDropCount == 0 {
			select {
			case <-client.Done():
				t.Fatalf("%s: the client ended", c.name)
			case <-time.After(time.Millisecond):
			}
		}
		cancel()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := client.CloseAndWait(closeCtx); err != nil {
			t.Errorf("%s: close: %v", c.name, err)
		}
		closeCancel()
		if held, _ := settings.ReceiveBufferSettings.ReceiveQueueBudget.Counts(); !c.slotPaid && held != 0 {
			t.Errorf("%s: a client without its slot held %d bytes of what it received", c.name, held)
		}
		if noted := !attempt.receiveRefusedAt().IsZero(); noted != c.want {
			t.Errorf("%s: noted %t, want %t", c.name, noted, c.want)
		}
	}
}

// The wait for a required session ends with the ping's time, so its error is
// the deadline and is judged as the deadline is. Any other error is the
// provider's at any age.
func TestEvaluationSessionErrorIsJudgedAsTheDeadline(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		// how long before the end the last answer was dropped
		refused time.Duration
		// how long before the end the carrier came up
		carrierUp time.Duration
		want      bool
	}{
		{name: "carrier up 8 s before", err: ErrEncryptionRequiredNotEstablished, refused: 30 * time.Second, carrierUp: 8 * time.Second, want: false},
		{name: "dropped until 8 s before", err: ErrEncryptionRequiredNotEstablished, refused: 8 * time.Second, carrierUp: 30 * time.Second, want: false},
		{name: "dropped until 20 s before", err: ErrEncryptionRequiredNotEstablished, refused: 20 * time.Second, carrierUp: 30 * time.Second, want: true},
		{name: "another error", err: errors.New("provider ping refused"), refused: 8 * time.Second, carrierUp: 8 * time.Second, want: true},
	} {
		window := outcomeTestWindow(t.Context(), newRecordingLogger())
		window.generator = &lateCarrierTestWitness{mayHaveConnected: true}
		now := time.Now()
		startedAt := now.Add(-window.settings.PingTimeout)
		routeManager := NewRouteManager(t.Context(), "receive-memory-test")
		routeManager.carrierUpSinceTime.Store(now.Add(-c.carrierUp))
		args := &multiClientChannelArgs{
			MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{ClientId: NewId()},
			Destination:                    RequireMultiHopId(NewId()),
			providerEvaluation:             &providerEvaluationAttempt{owner: &window.providerEvaluation},
		}
		args.providerEvaluation.receiveRefusedTime.Store(int64(monotonicTimeOf(now.Add(-c.refused))))
		channel := &multiClientChannel{client: &Client{routeManager: routeManager}, args: args}
		if got := window.recordEvaluationPingFailure(window.evalEpochContext(), args, channel, startedAt, c.err); got != c.want {
			t.Errorf("%s: the provider's failure %t, want %t", c.name, got, c.want)
		}
	}
}

// An answer the device had no memory to open keeps its age when the wall clock
// is set during the evaluation. Its stamp was unix nanos: with the clock set back,
// an answer dropped at the start excused a provider that was silent ever since, and
// with the clock set forward, one dropped just before the end counted against it.
func TestReceiveRefusalKeepsItsAgeWhenTheWallClockIsSet(t *testing.T) {
	for _, c := range []struct {
		name string
		// how long the evaluation ran before the answer was dropped, and after
		before, after time.Duration
		// how far the wall clock is set after the drop
		step time.Duration
		want string
	}{
		{name: "dropped at the start", before: time.Second, after: 29 * time.Second},
		{name: "dropped at the start, set back", before: time.Second, after: 29 * time.Second, step: -time.Hour},
		{name: "dropped near the end", before: 25 * time.Second, after: 5 * time.Second, want: "device had no memory to receive"},
		{name: "dropped near the end, set forward", before: 25 * time.Second, after: 5 * time.Second, step: time.Hour, want: "device had no memory to receive"},
	} {
		window := outcomeTestWindow(t.Context(), newRecordingLogger())
		window.generator = &lateCarrierTestWitness{mayHaveConnected: true}
		hostClock := newTestHostClock(t)
		startedAt := hostClock.Now().Add(-c.before)
		routeManager := NewRouteManager(t.Context(), "receive-memory-clock-test")
		routeManager.carrierUpSinceTime.Store(startedAt)
		provider := NewId()
		attempt := &providerEvaluationAttempt{owner: &window.providerEvaluation, destinationId: provider}
		attempt.noteReceiveRefused(provider)
		hostClock.setBack(-c.step)
		hostClock.awake(c.after)
		channel := &multiClientChannel{client: &Client{routeManager: routeManager}, args: &multiClientChannelArgs{providerEvaluation: attempt}}
		if got := window.candidateDeadlineLocalReason(channel, startedAt, hostClock.Now()); got != c.want {
			t.Errorf("%s: the reason is %q, want %q", c.name, got, c.want)
		}
	}
}
