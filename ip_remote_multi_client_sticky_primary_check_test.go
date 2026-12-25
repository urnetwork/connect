package connect

import (
	"context"
	"testing"
)

// Answers a named request after running during, inside the request: what the
// window does while a check of its fixed exit waits for the platform.
type stickyPrimaryCheckTestGenerator struct {
	stickyBackupTestGenerator

	during func()
}

func (self *stickyPrimaryCheckTestGenerator) NextDestinationsForClientId(clientId Id, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	if self.during != nil {
		self.during()
	}
	return self.stickyBackupTestGenerator.NextDestinationsForClientId(clientId, excludeDestinations, rankMode)
}

// A sticky window on its backup that waits for its fixed exit, which the
// platform answers again.
type stickyPrimaryCheckTestFixture struct {
	generator    *stickyPrimaryCheckTestGenerator
	window       *multiClientWindow
	fixed        MultiHopId
	generation   uint64
	backupClient *multiClientChannel
}

func newStickyPrimaryCheckTestFixture(t *testing.T) *stickyPrimaryCheckTestFixture {
	t.Helper()
	fixed := RequireMultiHopId(NewId())
	backup := RequireMultiHopId(NewId())
	generator := &stickyPrimaryCheckTestGenerator{stickyBackupTestGenerator: stickyBackupTestGenerator{
		stickyRedialTestGenerator: stickyRedialTestGenerator{
			onlineClientIds: map[Id]bool{fixed.Tail(): true},
		},
	}}
	backupId := backup.Tail()
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	window.stickyPrimary.Remember(fixed, stickyRedialTestStats())
	_, _, generation, _ := window.stickyPrimary.Get()
	backupClient := stickyPrimaryCheckTestClient(t, backup)
	window.clients = map[Id]*multiClientChannel{backupClient.ClientId(): backupClient}
	return &stickyPrimaryCheckTestFixture{
		generator:    generator,
		window:       window,
		fixed:        fixed,
		generation:   generation,
		backupClient: backupClient,
	}
}

// An exit of the window to destination.
func stickyPrimaryCheckTestClient(t *testing.T, destination MultiHopId) *multiClientChannel {
	client := stickyTestPastLifetimeChannel()
	client.args.Destination = destination
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client.ctx = ctx
	client.cancel = cancel
	return client
}

// The root cause of a Fixed IP window that stayed on another exit once its
// fixed exit was back: the check read the window's exits before it asked the
// platform for the fixed exit, so an exit the window admitted while it asked
// was not among those it retired, and kept the window's one place. The exits
// are now read after the answer, as the fixed exit is remembered for the next
// round.
func TestStickyPrimaryReturnRetiresAnExitAdmittedWhileItAsks(t *testing.T) {
	fixture := newStickyPrimaryCheckTestFixture(t)
	admitted := stickyPrimaryCheckTestClient(t, RequireMultiHopId(NewId()))
	// as an admission installs an exit
	fixture.generator.during = func() {
		fixture.window.stateLock.Lock()
		defer fixture.window.stateLock.Unlock()
		fixture.window.clients[admitted.ClientId()] = admitted
	}

	if fixture.window.checkStickyPrimary(fixture.generation) {
		t.Fatal("the check still waits for a fixed exit the platform answers")
	}
	if !fixture.backupClient.IsDone() {
		t.Fatal("the backup was kept once the fixed exit returned")
	}
	if !admitted.IsDone() {
		t.Fatal("an exit the window admitted while the check asked for the fixed exit was kept, in the fixed exit's place")
	}
	fixture.window.clients = map[Id]*multiClientChannel{}
	ordered, err := fixture.window.enumerateDestinations(nil, false)
	if err != nil || len(ordered) != 1 || ordered[0].destination != fixture.fixed || !ordered[0].stickyRedial {
		t.Fatalf("the next round does not ask for the fixed exit by name: %v %v", ordered, err)
	}
}

// A shuffle while the check asks for the fixed exit asks for new exits: the
// check leaves the window to them and remembers nothing for the next round,
// which would have taken the window back to the exit the user moved off.
func TestStickyPrimaryReturnLeavesAShuffleWhileItAsks(t *testing.T) {
	fixture := newStickyPrimaryCheckTestFixture(t)
	fixture.generator.during = fixture.window.shuffle
	count, _ := fixture.window.stickyNamedGeneration()

	if fixture.window.checkStickyPrimary(fixture.generation) {
		t.Fatal("the check still waits for a fixed exit the shuffle forgot")
	}
	if fixture.window.stickyRedial.Pending() {
		t.Fatal("the fixed exit a shuffle forgot while the check asked for it is dialed again in the next round")
	}
	if after, _ := fixture.window.stickyNamedGeneration(); after != count {
		t.Fatalf("the check counted a named exit after a shuffle (%d, was %d)", after, count)
	}
}
