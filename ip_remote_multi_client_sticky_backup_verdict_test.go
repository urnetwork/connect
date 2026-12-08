package connect

import (
	"errors"
	"slices"
	"testing"
)

// Fixed IP's backup in place of a fixed exit lost to a verdict
// (ip_remote_multi_client_sticky_backup.go).

// The verdicts that end an exit while it has a route: evidence that the
// provider stopped carrying the window's traffic.
func stickyVerdictTestErrors() []error {
	return []error{
		errors.New("Blackhole no-receive-ack (send 4/400B recv 0/0B syn 1/0 nackAge 0s synAge 0s dsts=2)"),
		errors.New("send stalled: no ack progress"),
		// a send the provider never acknowledged within the send-ack lifetime
		errors.New("Send sequence closed."),
		errContractReliability,
	}
}

// Removes a lost exit from a bare sticky window as the resize pass does.
func stickyBackupTestRemove(window *multiClientWindow, client *multiClientChannel, err error) {
	removal := window.classifyErrorRemoval(client, err, &clientWindowStats{}, window.performanceProfile.WindowSize, true)
	removal.begin()
	removal.finish()
}

// The root cause of the device result of 2026-12-08 (an exit that stops
// acknowledging is "offline" in practice): Fixed IP's fixed exit lost to a
// verdict, while the window still had a route to it, was replaced by
// discovery, and the profile's backup was never asked for. The verdict now
// leaves the backup for the next round: asked for by name and dialed alone,
// ahead of discovery, and the lost exit is never asked for again.
func TestStickyExitLostToAVerdictIsReplacedByTheBackupExit(t *testing.T) {
	for _, err := range stickyVerdictTestErrors() {
		backup := RequireMultiHopId(NewId())
		other := RequireMultiHopId(NewId())
		generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
			discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
			onlineClientIds:        map[Id]bool{backup.Tail(): true},
		}}
		backupId := backup.Tail()
		window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
		window.settings.StickyPrimaryRecheckInterval = 0
		lost := stickyTestLostChannel(err)
		lost.args.DestinationStats = stickyRedialTestStats()
		// the lost exit is still answered by name: it is not asked for
		generator.onlineClientIds[lost.Destination().Tail()] = true
		stickyBackupTestRemove(window, lost, err)

		ordered, enumerateErr := window.enumerateDestinations(nil, false)
		if enumerateErr != nil {
			t.Fatal(enumerateErr)
		}
		if len(ordered) != 1 || ordered[0].destination != backup || !ordered[0].stickyRedial {
			t.Fatalf("%v: the round after the verdict is %+v, want the backup alone", err, ordered)
		}
		namedClientIds, discoveryCount := generator.requests()
		if !slices.Equal(namedClientIds, []Id{backup.Tail()}) || discoveryCount != 0 {
			t.Fatalf("%v: asked by name for %v with %d discoveries, want the backup alone", err, namedClientIds, discoveryCount)
		}
	}
}

// A place as the backup after a verdict: one of the place's exits, never the
// lost exit even when the place holds it.
func TestStickyExitLostToAVerdictIsReplacedByTheBackupPlace(t *testing.T) {
	placeId := NewId()
	lost := stickyTestLostChannel(errors.New("send stalled: no ack progress"))
	placeExit := RequireMultiHopId(NewId())
	generator := &stickyBackupTestGenerator{
		stickyRedialTestGenerator: stickyRedialTestGenerator{onlineClientIds: map[Id]bool{}},
		placeDestinations: map[MultiHopId]DestinationStats{
			lost.Destination(): {},
			placeExit:          {},
		},
	}
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{LocationId: &placeId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	stickyBackupTestRemove(window, lost, errors.New("send stalled: no ack progress"))

	ordered, err := window.enumerateDestinations(nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(ordered) != 1 || ordered[0].destination != placeExit || !ordered[0].stickyRedial {
		t.Fatalf("the round after the verdict is %+v, want the place's other exit alone", ordered)
	}
}

// After a verdict the window keeps the backup: the lost exit is not
// remembered as the primary, so nothing asks for it again or retires the
// backup when the platform answers it.
func TestStickyExitLostToAVerdictIsNotWaitedFor(t *testing.T) {
	backup := RequireMultiHopId(NewId())
	generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
		onlineClientIds: map[Id]bool{backup.Tail(): true},
	}}
	backupId := backup.Tail()
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	lost := stickyTestLostChannel(errors.New("send stalled: no ack progress"))
	stickyBackupTestRemove(window, lost, errors.New("send stalled: no ack progress"))
	if _, err := window.enumerateDestinations(nil, false); err != nil {
		t.Fatal(err)
	}
	if _, _, _, remembered := window.stickyPrimary.Get(); remembered {
		t.Fatal("the exit lost to a verdict is waited for")
	}
}

// What a verdict does not change: without a backup the window discovers as
// before, a cancellation (the user's removal) discovers as before with a
// backup too, and a window that is not the user's Fixed IP has no backup.
func TestStickyVerdictBackupNeedsABackupAndAVerdict(t *testing.T) {
	other := RequireMultiHopId(NewId())
	backup := RequireMultiHopId(NewId())
	backupId := backup.Tail()
	cases := []struct {
		name    string
		profile *PerformanceProfile
		err     error
		sticky  bool
	}{
		{name: "no backup", profile: fixedIpTestProfile(WindowTypeSpeed), err: errors.New("send stalled: no ack progress"), sticky: true},
		{name: "the user's removal", profile: stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}), err: errors.New("Done."), sticky: true},
		{name: "not fixed ip", profile: unfixedTestProfile(WindowTypeSpeed), err: errors.New("send stalled: no ack progress"), sticky: false},
	}
	for _, c := range cases {
		generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
			discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
			onlineClientIds:        map[Id]bool{backup.Tail(): true},
		}}
		window := stickyRedialTestWindow(generator, c.profile)
		window.settings.StickyPrimaryRecheckInterval = 0
		window.settings.RecentExitMemoryTimeout = 0
		lost := stickyTestLostChannel(c.err)
		removal := window.classifyErrorRemoval(lost, c.err, &clientWindowStats{}, c.profile.WindowSize, c.sticky)
		removal.begin()
		removal.finish()
		ordered, err := window.enumerateDestinations(nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(ordered) != 1 || ordered[0].destination != other {
			t.Fatalf("%s: the round is %+v, want discovery", c.name, ordered)
		}
		if namedClientIds, _ := generator.requests(); len(namedClientIds) != 0 {
			t.Fatalf("%s: asked by name for %v", c.name, namedClientIds)
		}
	}
}

// A profile change other than a new backup, or a shuffle, forgets a verdict
// loss, as it forgets a re-dial: the backup is only wanted in place of an exit
// lost under the window's profile, and a shuffle asks for new exits.
func TestStickyVerdictLossForgottenOnProfileChangeAndShuffle(t *testing.T) {
	err := errors.New("send stalled: no ack progress")
	for _, forget := range []func(window *multiClientWindow, backupId Id){
		func(window *multiClientWindow, backupId Id) {
			// Web's Fixed IP in place of Streaming's, with the same backup
			quality := fixedIpTestProfile(WindowTypeQuality)
			quality.FixedIpBackup = &ProviderSpec{ClientId: &backupId}
			window.SetPerformanceProfile(quality)
		},
		func(window *multiClientWindow, backupId Id) {
			window.shuffle()
		},
	} {
		backup := RequireMultiHopId(NewId())
		other := RequireMultiHopId(NewId())
		generator := &stickyBackupTestGenerator{stickyRedialTestGenerator: stickyRedialTestGenerator{
			discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
			onlineClientIds:        map[Id]bool{backup.Tail(): true},
		}}
		backupId := backup.Tail()
		window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{ClientId: &backupId}))
		window.settings.StickyPrimaryRecheckInterval = 0
		stickyBackupTestRemove(window, stickyTestLostChannel(err), err)
		forget(window, backupId)
		ordered, enumerateErr := window.enumerateDestinations(nil, false)
		if enumerateErr != nil {
			t.Fatal(enumerateErr)
		}
		if len(ordered) != 1 || ordered[0].destination != other {
			t.Fatalf("the round after the change is %+v, want discovery", ordered)
		}
	}
}
