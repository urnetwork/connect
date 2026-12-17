package connect

// An exit lost to an outage of ours (lostToOurOutage) is told apart from a
// verdict against its provider, as a live window client of a real client ends
// in the outage: re-dialed by name in the user's Fixed IP, remembered by the
// recent-exit memory, and kept in the identity restore snapshot.

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// The routes between a window client and an in-process provider client, both
// directions, which an outage of ours removes.
type outageTestRoutes struct {
	unwire func()
}

func outageTestWire(client *Client, provider *Client) *outageTestRoutes {
	toProvider := make(Route)
	toClient := make(Route)
	clientSend := NewSendClientTransport(DestinationId(provider.ClientId()))
	clientReceive := NewReceiveGatewayTransport()
	providerSend := NewSendClientTransport(DestinationId(client.ClientId()))
	providerReceive := NewReceiveGatewayTransport()
	client.RouteManager().UpdateTransport(clientSend, []Route{toProvider})
	client.RouteManager().UpdateTransport(clientReceive, []Route{toClient})
	client.ContractManager().AddNoContractPeer(provider.ClientId())
	provider.RouteManager().UpdateTransport(providerReceive, []Route{toProvider})
	provider.RouteManager().UpdateTransport(providerSend, []Route{toClient})
	provider.ContractManager().AddNoContractPeer(client.ClientId())
	return &outageTestRoutes{
		unwire: func() {
			client.RouteManager().RemoveTransport(clientSend)
			client.RouteManager().RemoveTransport(clientReceive)
			provider.RouteManager().RemoveTransport(providerReceive)
			provider.RouteManager().RemoveTransport(providerSend)
		},
	}
}

// The former send-ack lifetime of an app device's window clients, which ended
// a send into an outage of ours well before the transport-down hold. A window
// client now holds its timers through an outage of its own carrier
// (transfer_link_evidence.go); these bare channels carry no such evidence, and
// an end in an outage of ours, however it comes, is what they classify.
const outageTestAppAckTimeout = 12 * time.Second

// A window client of a live channel loses its route to its provider (an
// outage of ours) while its idle cping runs, and ends as the transfer layer
// ends it: the cping sent into the outage outlives the window client's
// send-ack lifetime, its sequence closes, and the channel ends with that
// failure. Returns the ended channel, its error, and the window's settings.
// The routes stay down. Must be called inside a bubble; cleanup joins
// everything it started.
func outageTestEndedChannel(t *testing.T, ackTimeout time.Duration) (*multiClientChannel, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	channelCtx, cancelChannel := context.WithCancel(ctx)

	providerSettings := DefaultClientSettings()
	providerSettings.Log = NewNoopLogger()
	provider := NewClient(ctx, NewId(), NewNoContractClientOob(), providerSettings)
	// a window client's sends live as long as the window's send-ack lifetime
	// (newMultiClientChannel)
	clientSettings := DefaultClientSettings()
	clientSettings.Log = NewNoopLogger()
	clientSettings.SendBufferSettings.AckTimeout = ackTimeout
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), clientSettings)
	routes := outageTestWire(client, provider)

	channel := newPacketTransferTestChannel()
	channel.ctx, channel.cancel = channelCtx, cancelChannel
	channel.client = client
	channel.log = NewNoopLogger()
	channel.args = &multiClientChannelArgs{
		MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{ClientId: client.ClientId()},
		Destination:                    RequireMultiHopId(provider.ClientId()),
		DestinationStats:               stickyRedialTestStats(),
	}
	defaults := DefaultMultiClientSettings()
	channel.settings.CPingMaxByteCountPerSecond = 0
	channel.settings.CPingWriteTimeout = defaults.CPingWriteTimeout
	channel.settings.CPingTimeout = defaults.CPingTimeout
	channel.settings.CPingRestTimeout = defaults.CPingRestTimeout

	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		channel.ping()
	}()
	t.Cleanup(func() {
		cancelChannel()
		<-pingDone
		cancel()
		for _, client := range []*Client{client, provider} {
			if err := client.CloseAndWait(context.Background()); err != nil {
				t.Errorf("client close: %v", err)
			}
		}
	})
	// a while of answered pings
	time.Sleep(5 * time.Minute)
	synctest.Wait()
	if _, err := channel.WindowStats(); err != nil {
		t.Fatalf("the channel ended before the outage: %v", err)
	}

	// an outage of ours: the channel's route set empties
	routes.unwire()
	if channel.hasActiveTransport() {
		t.Fatal("the outage left the channel a route")
	}
	time.Sleep(defaults.CPingRestTimeout + ackTimeout + defaults.CPingTimeout)
	synctest.Wait()
	_, err := channel.WindowStats()
	if err == nil {
		t.Fatal("the outage did not end the channel")
	}
	if errors.Is(err, errTransportDownTimeout) {
		t.Fatal("the channel ended on the transport-down hold, not on its send")
	}
	return channel, err
}

// The root cause of a Fixed IP exit that changed after a short outage of ours,
// and never reached Fixed IP's backup: the window client's route to its exit
// went down, and the idle cping sent into the outage outlived the send-ack
// lifetime (12 s on an app device), which closed its sequence and ended the
// channel with "Send sequence closed." long before the transport-down hold
// (StatsWindowKeepUnhealthyDuration, 60 s) could end it with
// errTransportDownTimeout. Only errTransportDownTimeout was remembered for the
// re-dial, so the window discovered a new exit: the fixed exit was never asked
// for by name, and its backup was never asked for either. The channel ended
// while its route set was empty, which says nothing against the provider: the
// next round asks for the fixed exit by name, alone, ahead of discovery.
func TestStickyExitEndedInAnOutageOfOursIsRedialed(t *testing.T) {
	// the shared pools start their workers outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		channel, err := outageTestEndedChannel(t, outageTestAppAckTimeout)
		other := RequireMultiHopId(NewId())
		generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
			discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
			onlineClientIds:        map[Id]bool{channel.Destination().Tail(): true},
		}}
		backupId := NewId()
		window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
		window.settings.StickyPrimaryRecheckInterval = 0
		removal := window.classifyErrorRemoval(channel, err, &clientWindowStats{}, window.performanceProfile.WindowSize, true)
		removal.begin()
		removal.finish()

		ordered, err := window.enumerateDestinations(nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(ordered) != 1 || ordered[0].destination != channel.Destination() || !ordered[0].stickyRedial {
			t.Fatalf("the round after the outage is %+v, want the fixed exit alone", ordered)
		}
		namedClientIds, discoveryCount := generator.requests()
		if !slices.Equal(namedClientIds, []Id{channel.Destination().Tail()}) || discoveryCount != 0 {
			t.Fatalf("asked by name for %v with %d discoveries, want the fixed exit alone", namedClientIds, discoveryCount)
		}
	})
}

// The same outage with the fixed exit offline: the platform does not answer
// it, and the round asks for Fixed IP's backup in its place, the designed
// path that the misread loss never reached.
func TestStickyExitEndedInAnOutageOfOursWhileOfflineMovesToTheBackup(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		channel, err := outageTestEndedChannel(t, outageTestAppAckTimeout)
		backup := RequireMultiHopId(NewId())
		other := RequireMultiHopId(NewId())
		generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
			discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
			onlineClientIds:        map[Id]bool{backup.Tail(): true},
		}}
		backupId := backup.Tail()
		window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
		window.settings.StickyPrimaryRecheckInterval = 0
		removal := window.classifyErrorRemoval(channel, err, &clientWindowStats{}, window.performanceProfile.WindowSize, true)
		removal.begin()
		removal.finish()

		ordered, err := window.enumerateDestinations(nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(ordered) != 1 || ordered[0].destination != backup || !ordered[0].stickyRedial {
			t.Fatalf("the round after the outage is %+v, want the backup alone", ordered)
		}
		namedClientIds, _ := generator.requests()
		if !slices.Equal(namedClientIds, []Id{channel.Destination().Tail(), backup.Tail()}) {
			t.Fatalf("asked by name for %v, want the fixed exit then the backup", namedClientIds)
		}
		// the fixed exit is waited for, as after an outage of ours
		if primary, _, _, remembered := window.stickyPrimary.Get(); !remembered || primary != channel.Destination() {
			t.Fatal("the fixed exit is not waited for")
		}
	})
}

// The same flaw in the recent-exit memory, which generalizes the re-dial to
// every other window: an exit that ended in an outage of ours on its send-ack
// lifetime is an outage of ours, remembered and asked for again by name.
func TestRecentExitEndedInAnOutageOfOursIsRemembered(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		channel, err := outageTestEndedChannel(t, outageTestAppAckTimeout)
		window := stickyRedialTestWindow(&stickyRedialTestGenerator{}, unfixedTestProfile(WindowTypeQuality))
		exit, _, ok := window.classifyRecentExit(channel, err, &clientWindowStats{}, window.performanceProfile.WindowSize, false)
		if !ok || exit.destination != channel.Destination() || exit.reason != recentExitTransportLoss {
			t.Fatalf("the exit ended in an outage of ours with %v was not remembered: %+v %t", err, exit, ok)
		}
	})
}

// What an outage of ours is not: an exit that ends with the same failure
// while it still has a route (a provider that stopped acknowledging), and a
// cancellation, the user's removal among them, even while the route set is
// empty. Neither is re-dialed by name.
func TestStickyRedialNeedsAnOutageOfOurs(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		window := stickyRedialTestWindow(&stickyBackupTestGenerator{}, fixedIpTestProfile(WindowTypeQuality))
		withRoute := stickyTestLostChannel(errors.New("Send sequence closed."))
		if window.rememberStickyRedial(withRoute, errors.New("Send sequence closed."), true) {
			t.Fatal("an exit that ended with a route was remembered for a re-dial")
		}

		// a cancellation of a channel whose client has no route at all
		ctx, cancel := context.WithCancel(context.Background())
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		defer func() {
			cancel()
			if err := client.CloseAndWait(context.Background()); err != nil {
				t.Errorf("client close: %v", err)
			}
		}()
		cancelled := stickyTestPastLifetimeChannel()
		cancelled.client = client
		if cancelled.hasActiveTransport() {
			t.Fatal("the client has a route")
		}
		cancelled.Cancel()
		_, err := cancelled.WindowStats()
		if err == nil {
			t.Fatal("the cancellation did not end the channel")
		}
		if window.rememberStickyRedial(cancelled, err, true) {
			t.Fatal("a cancellation was remembered for a re-dial")
		}
	})
}

func ptrId(id Id) *Id {
	return &id
}

// A generator that records which identities the window takes out of the
// restore snapshot.
type outageTestRestoreGenerator struct {
	testingEmptyMultiClientGenerator
	unrestorableClientIds []Id
}

func (self *outageTestRestoreGenerator) setIdentityRestorable(args *MultiClientGeneratorClientArgs, restorable bool) {
	if !restorable {
		self.unrestorableClientIds = append(self.unrestorableClientIds, args.ClientId)
	}
}

// The same flaw in the identity restore: an exit that ended in an outage of
// ours was taken out of the restore snapshot as if removed with a verdict, so
// a restart could not restore it. A transport loss changes nothing there, and
// neither does any other end in an outage of ours; a verdict still does.
func TestIdentityRestoreKeepsAnExitEndedInAnOutageOfOurs(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		channel, err := outageTestEndedChannel(t, outageTestAppAckTimeout)
		generator := &outageTestRestoreGenerator{}
		window := stickyRedialTestWindow(generator, unfixedTestProfile(WindowTypeQuality))
		window.forgetIdentityRestore(channel, err)
		if len(generator.unrestorableClientIds) != 0 {
			t.Fatalf("the exit ended in an outage of ours with %v left the restore snapshot", err)
		}
		verdict := stickyTestLostChannel(errors.New("send stalled: no ack progress"))
		window.forgetIdentityRestore(verdict, errors.New("send stalled: no ack progress"))
		if !slices.Equal(generator.unrestorableClientIds, []Id{verdict.ClientId()}) {
			t.Fatalf("a verdict kept the exit in the restore snapshot: %v", generator.unrestorableClientIds)
		}
	})
}

// A channel whose client has no route manager, as the bare evidence fixtures
// build one, reads its carrier as up: its end is no outage of ours, and
// recording the end touches no route manager that is not there.
func TestChannelEndedWithoutARouteManagerIsNotOurOutage(t *testing.T) {
	channel := evidenceTestChannel(t.Context(), DefaultMultiClientSettings())
	channel.addError(errors.New("send stalled: no ack progress"))
	if channel.endedInOurOutage() {
		t.Fatal("a channel without a route manager ended in an outage of ours")
	}
	if channel.hasActiveUnreliableSendTransport() {
		t.Fatal("a channel without a route manager has a lossy carrier")
	}
}
