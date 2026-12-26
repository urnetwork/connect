package connect

// A new Fixed IP backup while the window holds the backup it dialed (owner,
// 2026-12-08: "a backup change while on the backup switches to the new backup
// now, and the fixed exit's return rule (outage or verdict) carries over
// unchanged"; ip_remote_multi_client_sticky_backup.go).

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Puts a live client for destination in the bare window, as expand admits
// one, and returns it.
func stickySwitchTestHold(window *multiClientWindow, destination MultiHopId) *multiClientChannel {
	client := stickyTestPastLifetimeChannel()
	client.args.Destination = destination
	clientCtx, clientCancel := context.WithCancel(context.Background())
	client.ctx = clientCtx
	client.cancel = clientCancel
	window.stateLock.Lock()
	defer window.stateLock.Unlock()
	if window.clients == nil {
		window.clients = map[Id]*multiClientChannel{}
	}
	window.clients[client.ClientId()] = client
	return client
}

// Empties the bare window, as the resize pass removes ended clients.
func stickySwitchTestRemoveAll(window *multiClientWindow) {
	window.stateLock.Lock()
	defer window.stateLock.Unlock()
	window.clients = map[Id]*multiClientChannel{}
}

// One round, which must be exactly one destination.
func stickySwitchTestRound(t *testing.T, window *multiClientWindow) MultiHopId {
	t.Helper()
	ordered, err := window.enumerateDestinations(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(ordered) != 1 {
		t.Fatalf("the round is %d destinations, want one", len(ordered))
	}
	return ordered[0].destination
}

// A window on the backup it moved to after an outage of ours, its fixed exit
// still offline: the backup exit, the fixed exit and discovery's other
// provider.
type stickySwitchTestWindow struct {
	window    *multiClientWindow
	generator *stickyBackupTestGenerator
	fixedExit MultiHopId
	backup    MultiHopId
	other     MultiHopId
	held      *multiClientChannel
}

// Lost: lostToOutage for an outage of ours, else a verdict.
func newStickySwitchTestWindow(t *testing.T, lostToOutage bool) *stickySwitchTestWindow {
	t.Helper()
	fixedExit := RequireMultiHopId(NewId())
	backup := RequireMultiHopId(NewId())
	other := RequireMultiHopId(NewId())
	generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
		discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
		onlineClientIds:        map[Id]bool{backup.Tail(): true},
	}}
	backupId := backup.Tail()
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	if lostToOutage {
		window.stickyRedial.Remember(fixedExit, stickyRedialTestStats())
	} else {
		err := errors.New("send stalled: no ack progress")
		lost := stickyTestLostChannel(err)
		lost.args.Destination = fixedExit
		stickyBackupTestRemove(window, lost, err)
	}
	if round := stickySwitchTestRound(t, window); round != backup {
		t.Fatal("the window did not move to its backup")
	}
	return &stickySwitchTestWindow{
		window:    window,
		generator: generator,
		fixedExit: fixedExit,
		backup:    backup,
		other:     other,
		held:      stickySwitchTestHold(window, backup),
	}
}

// Sets a new backup exit, answered by name, and returns it.
func (self *stickySwitchTestWindow) newBackup() MultiHopId {
	newBackup := RequireMultiHopId(NewId())
	self.generator.stateLock.Lock()
	self.generator.onlineClientIds[newBackup.Tail()] = true
	self.generator.stateLock.Unlock()
	newBackupId := newBackup.Tail()
	self.window.SetPerformanceProfile(stickyBackupTestProfile(&ProviderSpec{ClientId: &newBackupId}))
	return newBackup
}

// After an outage of ours: a new backup retires the backup the window holds,
// and the next round dials the new one, while the fixed exit is still waited
// for and comes first once the platform answers it.
func TestStickyBackupChangeOnTheBackupSwitchesAfterAnOutage(t *testing.T) {
	fixture := newStickySwitchTestWindow(t, true)
	newBackup := fixture.newBackup()
	if !fixture.held.IsDone() {
		t.Fatal("the new backup kept the old one")
	}
	stickySwitchTestRemoveAll(fixture.window)
	if round := stickySwitchTestRound(t, fixture.window); round != newBackup {
		t.Fatal("the round after the new backup is not the new backup")
	}
	if primary, _, _, remembered := fixture.window.stickyPrimary.Get(); !remembered || primary != fixture.fixedExit {
		t.Fatal("the new backup forgot the fixed exit")
	}
}

// The same, with the fixed exit answered again by the time of the switch: the
// fixed exit goes first, as it does for any loss of a window on its backup.
func TestStickyBackupChangeOnTheBackupReturnsToAnAnsweredFixedExit(t *testing.T) {
	fixture := newStickySwitchTestWindow(t, true)
	fixture.generator.stateLock.Lock()
	fixture.generator.onlineClientIds[fixture.fixedExit.Tail()] = true
	fixture.generator.stateLock.Unlock()
	fixture.newBackup()
	stickySwitchTestRemoveAll(fixture.window)
	if round := stickySwitchTestRound(t, fixture.window); round != fixture.fixedExit {
		t.Fatal("the switch did not return to the answered fixed exit")
	}
}

// After a verdict: a new backup retires the backup the window holds, the next
// round dials the new one, and the lost exit is still not waited for.
func TestStickyBackupChangeOnTheBackupSwitchesAfterAVerdict(t *testing.T) {
	fixture := newStickySwitchTestWindow(t, false)
	newBackup := fixture.newBackup()
	if !fixture.held.IsDone() {
		t.Fatal("the new backup kept the old one")
	}
	stickySwitchTestRemoveAll(fixture.window)
	if round := stickySwitchTestRound(t, fixture.window); round != newBackup {
		t.Fatal("the round after the new backup is not the new backup")
	}
	if _, _, _, remembered := fixture.window.stickyPrimary.Get(); remembered {
		t.Fatal("the switch made the exit lost to a verdict waited for")
	}
	namedClientIds, _ := fixture.generator.requests()
	if slices.Contains(namedClientIds, fixture.fixedExit.Tail()) {
		t.Fatal("the exit lost to a verdict was asked for")
	}
}

// A backup cleared while the window holds its backup changes nothing the
// window holds, and the fixed exit is still waited for.
func TestStickyBackupClearedOnTheBackupKeepsIt(t *testing.T) {
	fixture := newStickySwitchTestWindow(t, true)
	fixture.window.SetPerformanceProfile(fixedIpTestProfile(WindowTypeSpeed))
	if fixture.held.IsDone() {
		t.Fatal("a cleared backup retired the backup the window holds")
	}
	if _, _, _, remembered := fixture.window.stickyPrimary.Get(); !remembered {
		t.Fatal("a cleared backup forgot the fixed exit")
	}
}

// A new backup while the window holds its fixed exit changes nothing it holds.
func TestStickyBackupChangeOnTheFixedExitKeepsIt(t *testing.T) {
	backupId := NewId()
	newBackupId := NewId()
	window := stickyRedialTestWindow(&stickyBackupTestGenerator{}, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
	fixed := stickySwitchTestHold(window, RequireMultiHopId(NewId()))
	window.SetPerformanceProfile(stickyBackupTestProfile(&ProviderSpec{ClientId: &newBackupId}))
	if fixed.IsDone() {
		t.Fatal("a new backup retired the fixed exit")
	}
}

// A new backup keeps a pending re-dial of the fixed exit: the round asks for
// it by name, and when it is not answered, for the new backup.
func TestStickyBackupChangeKeepsAPendingRedial(t *testing.T) {
	fixedExit := RequireMultiHopId(NewId())
	newBackup := RequireMultiHopId(NewId())
	generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
		onlineClientIds: map[Id]bool{newBackup.Tail(): true},
	}}
	backupId := NewId()
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	window.stickyRedial.Remember(fixedExit, stickyRedialTestStats())
	newBackupId := newBackup.Tail()
	window.SetPerformanceProfile(stickyBackupTestProfile(&ProviderSpec{ClientId: &newBackupId}))
	if round := stickySwitchTestRound(t, window); round != newBackup {
		t.Fatal("the round after the new backup is not the new backup")
	}
	namedClientIds, _ := generator.requests()
	if !slices.Equal(namedClientIds, []Id{fixedExit.Tail(), newBackup.Tail()}) {
		t.Fatalf("asked by name for %v, want the fixed exit then the new backup", namedClientIds)
	}
}

// A window on a provider of its backup place, its fixed exit lost to an
// outage of ours: the place's one provider, the fixed exit and discovery's
// other provider.
func newStickySwitchTestPlaceWindow(t *testing.T) *stickySwitchTestWindow {
	t.Helper()
	fixedExit := RequireMultiHopId(NewId())
	placeProvider := RequireMultiHopId(NewId())
	other := RequireMultiHopId(NewId())
	generator := &stickyBackupTestGenerator{
		stickyRedialTestGenerator: stickyRedialTestGenerator{
			discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
			onlineClientIds:        map[Id]bool{placeProvider.Tail(): true},
		},
		placeDestinations: map[MultiHopId]DestinationStats{placeProvider: {}},
	}
	placeId := NewId()
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{LocationId: &placeId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	window.stickyRedial.Remember(fixedExit, stickyRedialTestStats())
	if round := stickySwitchTestRound(t, window); round != placeProvider {
		t.Fatal("the window did not move to its backup place")
	}
	return &stickySwitchTestWindow{
		window:    window,
		generator: generator,
		fixedExit: fixedExit,
		backup:    placeProvider,
		other:     other,
		held:      stickySwitchTestHold(window, placeProvider),
	}
}

// A new backup that names, by id, the place provider the window holds is
// the backup the window is on: nothing is retired.
func TestStickyBackupChangeToTheHeldExitKeepsIt(t *testing.T) {
	fixture := newStickySwitchTestPlaceWindow(t)
	heldId := fixture.backup.Tail()
	fixture.window.SetPerformanceProfile(stickyBackupTestProfile(&ProviderSpec{ClientId: &heldId}))
	if fixture.held.IsDone() {
		t.Fatal("a new backup that is the held exit retired it")
	}
}

// A new backup place whose one provider is the provider the window holds:
// the switch may dial it again, never leave the round to discovery, since the
// provider was left, not lost.
func TestStickyBackupChangeToAPlaceOfTheHeldExitDialsIt(t *testing.T) {
	fixture := newStickySwitchTestPlaceWindow(t)
	newPlaceId := NewId()
	fixture.window.SetPerformanceProfile(stickyBackupTestProfile(&ProviderSpec{LocationId: &newPlaceId}))
	stickySwitchTestRemoveAll(fixture.window)
	if round := stickySwitchTestRound(t, fixture.window); round != fixture.backup {
		t.Fatal("the round after the new place is not the place's one provider")
	}
}

// The fixed exit returns, through the wait for it, while a switch to the new
// backup is pending: the switch is dropped with the backup, so a later round
// with nothing pending (a user's removal of the fixed exit) discovers rather
// than dial the new backup.
func TestStickyPrimaryReturnDropsAPendingSwitch(t *testing.T) {
	fixture := newStickySwitchTestWindow(t, true)
	fixture.newBackup()
	fixture.generator.stateLock.Lock()
	fixture.generator.onlineClientIds[fixture.fixedExit.Tail()] = true
	fixture.generator.stateLock.Unlock()
	_, _, generation, _ := fixture.window.stickyPrimary.Get()
	if fixture.window.checkStickyPrimary(generation) {
		t.Fatal("the wait for the answered fixed exit goes on")
	}
	stickySwitchTestRemoveAll(fixture.window)
	if round := stickySwitchTestRound(t, fixture.window); round != fixture.fixedExit {
		t.Fatal("the round after the return is not the fixed exit")
	}
	if round := stickySwitchTestRound(t, fixture.window); round != fixture.other {
		t.Fatal("a round after the return dialed the backup")
	}
}

// Whether the expansion takes a candidate of the round's destination, as the
// enumerator hands it over: false when it refuses it.
func stickySwitchTestTakes(window *multiClientWindow, destination enumeratedDestination) bool {
	if window.generatorMonitor == nil {
		window.generatorMonitor = NewMonitor()
	}
	return window.acceptDiscoveryDemandArgs(&multiClientEvaluationOwner{}, &multiClientChannelArgs{
		Destination:                    destination.destination,
		DestinationStats:               destination.stats,
		MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{ClientId: NewId()},
		stickyRedial:                   destination.stickyRedial,
		stickyNamedGeneration:          destination.stickyNamedGeneration,
	})
}

// The one destination of the next round.
func stickySwitchTestListing(t *testing.T, window *multiClientWindow) enumeratedDestination {
	t.Helper()
	ordered, err := window.enumerateDestinations(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(ordered) != 1 {
		t.Fatalf("the round is %d destinations, want one", len(ordered))
	}
	return ordered[0]
}

// A window whose fixed exit is offline after an outage of ours, with an exit
// as its backup: the fixed exit, the backup and discovery's other provider.
func newStickySwitchTestDialWindow(t *testing.T) *stickySwitchTestWindow {
	t.Helper()
	fixedExit := RequireMultiHopId(NewId())
	backup := RequireMultiHopId(NewId())
	other := RequireMultiHopId(NewId())
	generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
		discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
		onlineClientIds:        map[Id]bool{backup.Tail(): true},
	}}
	backupId := backup.Tail()
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	window.rememberStickyNamed(&window.stickyRedial, fixedExit, stickyRedialTestStats())
	return &stickySwitchTestWindow{
		window:    window,
		generator: generator,
		fixedExit: fixedExit,
		backup:    backup,
		other:     other,
	}
}

// A new backup while the window is still on its way to the backup it dialed:
// the round after the fixed exit went offline listed the backup, and the
// window holds no exit while its candidate is built and evaluated. The switch
// found no client of the backup and changed nothing, so the candidate went on
// and the window stayed on the backup the user had replaced, until its next
// loss. Now the expansion refuses the candidate and the next round dials the
// new backup, the fixed exit still waited for.
func TestStickyBackupChangeWhileTheBackupIsDialedSwitches(t *testing.T) {
	fixture := newStickySwitchTestDialWindow(t)
	listed := stickySwitchTestListing(t, fixture.window)
	if listed.destination != fixture.backup {
		t.Fatal("the window did not dial its backup")
	}
	newBackup := fixture.newBackup()
	if stickySwitchTestTakes(fixture.window, listed) {
		t.Fatal("the expansion takes the candidate of the backup the user replaced")
	}
	if round := stickySwitchTestRound(t, fixture.window); round != newBackup {
		t.Fatal("the round after the new backup is not the new backup")
	}
	if primary, _, _, remembered := fixture.window.stickyPrimary.Get(); !remembered || primary != fixture.fixedExit {
		t.Fatal("the new backup forgot the fixed exit")
	}
}

// The candidate of the backup is still its own while the profile names it:
// an equal backup, or a new backup that names the same exit, keeps it.
func TestStickyBackupDialIsTakenWhileTheBackupIsUnchanged(t *testing.T) {
	fixture := newStickySwitchTestDialWindow(t)
	listed := stickySwitchTestListing(t, fixture.window)
	if !stickySwitchTestTakes(fixture.window, listed) {
		t.Fatal("the expansion refused the backup's own candidate")
	}
	backupId := fixture.backup.Tail()
	fixture.window.SetPerformanceProfile(stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
	if !stickySwitchTestTakes(fixture.window, listed) {
		t.Fatal("the expansion refused the backup's candidate under an equal backup")
	}
	// a cleared backup keeps what the window is on its way to, as it keeps
	// what the window holds
	fixture.window.SetPerformanceProfile(fixedIpTestProfile(WindowTypeSpeed))
	if !stickySwitchTestTakes(fixture.window, listed) {
		t.Fatal("the expansion refused the backup's candidate after the backup was cleared")
	}
}

// A new backup while the window waits to dial its backup again: the backup it
// held was lost to an outage of ours, so the next round asks for it by name.
// That re-dial is of the backup the user replaced: the expansion refuses it,
// and the round after dials the new backup.
func TestStickyBackupChangeWhileTheBackupWaitsForItsRedialSwitches(t *testing.T) {
	fixture := newStickySwitchTestWindow(t, true)
	// the backup's route set stays empty for the migration grace: lost to an
	// outage of ours, and remembered for a re-dial
	fixture.held.Cancel()
	if !fixture.window.rememberStickyRedial(fixture.held, errTransportDownTimeout, true) {
		t.Fatal("the window did not remember its backup for a re-dial")
	}
	stickySwitchTestRemoveAll(fixture.window)
	newBackup := fixture.newBackup()
	redial := stickySwitchTestListing(t, fixture.window)
	if redial.destination != fixture.backup {
		t.Fatal("the round did not dial the backup again")
	}
	if stickySwitchTestTakes(fixture.window, redial) {
		t.Fatal("the expansion takes the re-dial of the backup the user replaced")
	}
	if round := stickySwitchTestRound(t, fixture.window); round != newBackup {
		t.Fatal("the round after the new backup is not the new backup")
	}
}

// The composed network, with the next window client it builds held while a
// hold is set: announced on building, and built once released.
type stickySwitchTestHeldBuildNetwork struct {
	*stickyNamedTestNetwork
	building chan struct{}

	stateLock sync.Mutex
	// closed on release; nil without a hold
	hold chan struct{}
}

// Holds the next window client built until the returned release is called.
func (self *stickySwitchTestHeldBuildNetwork) holdNextBuild() (release func()) {
	released := make(chan struct{})
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.hold = released
	return func() {
		close(released)
	}
}

// Builds the window client once any hold of it is released.
func (self *stickySwitchTestHeldBuildNetwork) NewClient(ctx context.Context, args *MultiClientGeneratorClientArgs, clientSettings *ClientSettings) (*Client, error) {
	self.stateLock.Lock()
	hold := self.hold
	self.hold = nil
	self.stateLock.Unlock()
	if hold != nil {
		self.building <- struct{}{}
		<-hold
	}
	return self.stickyNamedTestNetwork.NewClient(ctx, args, clientSettings)
}

// TestStickyBackupChangeWhileTheBackupIsDialedSwitches through a live window:
// the new backup lands while the candidate of the backup is built, after the
// expansion took it, so its install is what must find the new backup. The
// window moves to the new backup and never installs the one it replaced.
func TestStickyBackupChangeWhileTheBackupCandidateIsBuiltSwitches(t *testing.T) {
	stickyNamedTestBubble(t, func(t *testing.T, network *stickyNamedTestNetwork) {
		// discovery answers the fixed exit alone, and the backups by name
		network.addProvider(true)
		backup := network.addProvider(false)
		newBackup := network.addProvider(false)
		heldBuild := &stickySwitchTestHeldBuildNetwork{
			stickyNamedTestNetwork: network,
			building:               make(chan struct{}, 1),
		}
		profile := fixedIpTestProfile(WindowTypeQuality)
		profile.FixedIpBackup = &ProviderSpec{ClientId: &backup}
		settings := DefaultMultiClientSettings()
		settings.Log = NewNoopLogger()
		settings.DefaultPerformanceProfile = profile
		multi := NewRemoteUserNatMultiClient(network.ctx, heldBuild, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, protocol.ProvideMode_Network, settings)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := multi.CloseAndWait(ctx); err != nil {
				t.Errorf("multi client close: %v", err)
			}
			// the platform calls the close left behind end on their own
			time.Sleep(time.Second)
		})

		var windowClientId Id
		var fixedExit Id
		waitStickyNamedTestExits(t, "the fixed exit", multi, time.Minute, func(exits map[Id]Id) bool {
			for windowClientId, fixedExit = range exits {
			}
			return len(exits) == 1
		})
		// the fixed exit goes offline in an outage of ours; a sticky window
		// evaluates the named exit that follows alone, so the next window
		// client built is the backup's
		release := heldBuild.holdNextBuild()
		network.setListed(fixedExit, false)
		network.cutWindowClient(windowClientId)
		select {
		case <-heldBuild.building:
		case <-time.After(5 * time.Minute):
			t.Fatal("the window never built a candidate after losing its fixed exit")
		}

		// the user picks a new backup while the backup's candidate is built
		newProfile := fixedIpTestProfile(WindowTypeQuality)
		newProfile.FixedIpBackup = &ProviderSpec{ClientId: &newBackup}
		if err := multi.SetPerformanceProfile(newProfile); err != nil {
			t.Fatal(err)
		}
		release()
		waitStickyNamedTestExits(t, "the new backup", multi, 2*time.Minute, func(exits map[Id]Id) bool {
			for _, providerId := range exits {
				if providerId == backup {
					t.Fatal("the window installed the backup the user replaced")
				}
			}
			_, ok := func() (Id, bool) {
				for _, providerId := range exits {
					if providerId == newBackup {
						return providerId, true
					}
				}
				return Id{}, false
			}()
			return ok && len(exits) == 1
		})
	})
}
