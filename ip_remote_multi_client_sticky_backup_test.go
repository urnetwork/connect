package connect

import (
	"context"
	"slices"
	"sync"
	"testing"
)

// The sticky test generator with discovery for specs: a place's exits while it
// has some, but those it excludes, as the api generator leaves out a provider
// the user removed, recorded.
type stickyBackupTestGenerator struct {
	stickyRedialTestGenerator

	specsLock            sync.Mutex
	placeDestinations    map[MultiHopId]DestinationStats
	excludedDestinations map[MultiHopId]bool
	specsRequests        [][]*ProviderSpec
}

func (self *stickyBackupTestGenerator) NextDestinationsForSpecs(specs []*ProviderSpec, count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	self.specsLock.Lock()
	defer self.specsLock.Unlock()
	self.specsRequests = append(self.specsRequests, specs)
	destinations := map[MultiHopId]DestinationStats{}
	for destination, stats := range self.placeDestinations {
		if !self.excludedDestinations[destination] {
			destinations[destination] = stats
		}
	}
	return destinations, nil
}

func stickyBackupTestProfile(backup *ProviderSpec) *PerformanceProfile {
	profile := fixedIpTestProfile(WindowTypeSpeed)
	profile.FixedIpBackup = backup
	return profile
}

// The fixed exit is offline and the platform does not answer it: the same
// round asks for the backup by name, before discovery, and dials it alone. The
// fixed exit is remembered as the primary.
func TestStickyBackupIsDialedWhileTheFixedExitIsOffline(t *testing.T) {
	fixed := RequireMultiHopId(NewId())
	backup := RequireMultiHopId(NewId())
	other := RequireMultiHopId(NewId())
	generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
		discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
		onlineClientIds:        map[Id]bool{backup.Tail(): true},
	}}
	backupId := backup.Tail()
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	window.stickyRedial.Remember(fixed, stickyRedialTestStats())

	ordered, err := window.enumerateDestinations(nil, false)
	AssertEqual(t, err, nil)
	AssertEqual(t, len(ordered), 1)
	AssertEqual(t, ordered[0].destination, backup)
	AssertEqual(t, ordered[0].stickyRedial, true)
	namedClientIds, discoveryCount := generator.requests()
	AssertEqual(t, namedClientIds, []Id{fixed.Tail(), backup.Tail()})
	AssertEqual(t, discoveryCount, 0)
	primary, _, _, remembered := window.stickyPrimary.Get()
	AssertEqual(t, remembered, true)
	AssertEqual(t, primary, fixed)
}

// A backup the platform does not answer either: the round falls back to
// discovery, and the fixed exit is still waited for.
func TestStickyBackupUnavailableFallsBackToDiscovery(t *testing.T) {
	fixed := RequireMultiHopId(NewId())
	backupId := NewId()
	other := RequireMultiHopId(NewId())
	generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
		discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
		onlineClientIds:        map[Id]bool{},
	}}
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	window.stickyRedial.Remember(fixed, stickyRedialTestStats())

	ordered, err := window.enumerateDestinations(nil, false)
	AssertEqual(t, err, nil)
	AssertEqual(t, len(ordered), 1)
	AssertEqual(t, ordered[0].destination, other)
	namedClientIds, discoveryCount := generator.requests()
	AssertEqual(t, namedClientIds, []Id{fixed.Tail(), backupId})
	AssertEqual(t, discoveryCount, 1)
	if _, _, _, remembered := window.stickyPrimary.Get(); !remembered {
		t.Fatal("the fixed exit was not waited for")
	}
}

// A place as the backup: the round discovers that place, and dials one of its
// exits alone, the same one for the same answer.
func TestStickyBackupPlaceIsDiscovered(t *testing.T) {
	fixed := RequireMultiHopId(NewId())
	placeId := NewId()
	first := RequireMultiHopId(NewId())
	second := RequireMultiHopId(NewId())
	generator := &stickyBackupTestGenerator{
		stickyRedialTestGenerator: stickyRedialTestGenerator{onlineClientIds: map[Id]bool{}},
		placeDestinations:         map[MultiHopId]DestinationStats{first: {}, second: {}},
	}
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{LocationId: &placeId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	window.stickyRedial.Remember(fixed, stickyRedialTestStats())

	ordered, err := window.enumerateDestinations(nil, false)
	AssertEqual(t, err, nil)
	AssertEqual(t, len(ordered), 1)
	want := first
	if second.Tail().Cmp(first.Tail()) < 0 {
		want = second
	}
	AssertEqual(t, ordered[0].destination, want)
	AssertEqual(t, ordered[0].stickyRedial, true)
	generator.specsLock.Lock()
	defer generator.specsLock.Unlock()
	AssertEqual(t, len(generator.specsRequests), 1)
	if spec := generator.specsRequests[0][0]; spec.LocationId == nil || *spec.LocationId != placeId {
		t.Fatalf("the place was not asked for: %+v", spec)
	}
}

// Once the platform answers the fixed exit again, the window retires the
// backup and the next round dials the fixed exit by name; it is then no
// longer waited for.
func TestStickyFixedExitReturnsFromTheBackup(t *testing.T) {
	fixed := RequireMultiHopId(NewId())
	backup := RequireMultiHopId(NewId())
	generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
		onlineClientIds: map[Id]bool{},
	}}
	backupId := backup.Tail()
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	window.stickyPrimary.Remember(fixed, stickyRedialTestStats())
	_, _, generation, _ := window.stickyPrimary.Get()

	backupClient := stickyTestPastLifetimeChannel()
	backupClient.args.Destination = backup
	clientCtx, clientCancel := context.WithCancel(context.Background())
	defer clientCancel()
	backupClient.ctx = clientCtx
	backupClient.cancel = clientCancel
	window.clients = map[Id]*multiClientChannel{backupClient.ClientId(): backupClient}

	// still offline: keep waiting, keep the backup
	AssertEqual(t, window.checkStickyPrimary(generation), true)
	if backupClient.IsDone() {
		t.Fatal("the backup was retired while the fixed exit is offline")
	}

	// back: the backup goes, the fixed exit is left for the next round
	generator.stateLock.Lock()
	generator.onlineClientIds[fixed.Tail()] = true
	generator.stateLock.Unlock()
	AssertEqual(t, window.checkStickyPrimary(generation), false)
	if !backupClient.IsDone() {
		t.Fatal("the backup was kept once the fixed exit returned")
	}
	window.clients = map[Id]*multiClientChannel{}
	ordered, err := window.enumerateDestinations(nil, false)
	AssertEqual(t, err, nil)
	AssertEqual(t, len(ordered), 1)
	AssertEqual(t, ordered[0].destination, fixed)
	AssertEqual(t, ordered[0].stickyRedial, true)
	if _, _, _, remembered := window.stickyPrimary.Get(); remembered {
		t.Fatal("the fixed exit is still waited for once it is back")
	}
}

// Only a lost fixed exit moves to the backup: with nothing lost (the window
// forming) the round discovers as before, and with no backup in the profile an
// offline fixed exit discovers as before too. A fixed exit lost to a verdict
// is ip_remote_multi_client_sticky_backup_verdict_test.go.
func TestStickyBackupOnlyForAnOfflineFixedExit(t *testing.T) {
	backupId := NewId()
	other := RequireMultiHopId(NewId())
	generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
		discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
		onlineClientIds:        map[Id]bool{backupId: true},
	}}
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	ordered, err := window.enumerateDestinations(nil, false)
	AssertEqual(t, err, nil)
	AssertEqual(t, ordered[0].destination, other)
	if namedClientIds, _ := generator.requests(); len(namedClientIds) != 0 {
		t.Fatalf("a round with no offline fixed exit asked for %v", namedClientIds)
	}

	noBackup := stickyRedialTestWindow(generator, fixedIpTestProfile(WindowTypeSpeed))
	fixed := RequireMultiHopId(NewId())
	noBackup.stickyRedial.Remember(fixed, stickyRedialTestStats())
	ordered, err = noBackup.enumerateDestinations(nil, false)
	AssertEqual(t, err, nil)
	AssertEqual(t, ordered[0].destination, other)
	namedClientIds, _ := generator.requests()
	if slices.Contains(namedClientIds, backupId) {
		t.Fatal("a profile without a backup asked for one")
	}
	if _, _, _, remembered := noBackup.stickyPrimary.Get(); remembered {
		t.Fatal("a window without a backup waits for its fixed exit")
	}
}

// A profile change or a shuffle forgets the fixed exit the window moved off. A
// new backup is a profile change, but one that keeps the fixed exit's way back
// (ip_remote_multi_client_sticky_backup_switch_test.go).
func TestStickyPrimaryForgottenOnProfileChangeAndShuffle(t *testing.T) {
	backupId := NewId()
	otherBackupId := NewId()
	profile := stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId})
	window := stickyRedialTestWindow(&stickyBackupTestGenerator{}, profile)
	window.stickyPrimary.Remember(RequireMultiHopId(NewId()), DestinationStats{})

	if performanceProfilesEqual(profile, stickyBackupTestProfile(&ProviderSpec{ClientId: &otherBackupId})) {
		t.Fatal("a new backup is not a profile change")
	}
	if !performanceProfilesEqual(profile, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId})) {
		t.Fatal("the same backup is a profile change")
	}
	window.SetPerformanceProfile(stickyBackupTestProfile(&ProviderSpec{ClientId: &otherBackupId}))
	if _, _, _, remembered := window.stickyPrimary.Get(); !remembered {
		t.Fatal("a new backup forgot the fixed exit")
	}
	// Streaming's Fixed IP in place of Web's is a profile change of the window
	quality := fixedIpTestProfile(WindowTypeQuality)
	quality.FixedIpBackup = &ProviderSpec{ClientId: &otherBackupId}
	window.SetPerformanceProfile(quality)
	if _, _, _, remembered := window.stickyPrimary.Get(); remembered {
		t.Fatal("a profile change kept the fixed exit")
	}

	window.stickyPrimary.Remember(RequireMultiHopId(NewId()), DestinationStats{})
	window.shuffle()
	if _, _, _, remembered := window.stickyPrimary.Get(); remembered {
		t.Fatal("a shuffle kept the fixed exit")
	}
}
