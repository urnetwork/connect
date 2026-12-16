package connect

// A place or collection that is Fixed IP's backup: the window tries its
// providers one after another, lowest id first, before discovery (owner,
// 2026-12-08: "Try others there first"; ip_remote_multi_client_sticky_backup.go).

import (
	"errors"
	"slices"
	"testing"
)

// A Fixed IP window whose fixed exit was lost to a verdict, with a place of
// count providers as its backup, sorted by id, and discovery's other
// provider.
type stickyPlaceTestWindow struct {
	window         *multiClientWindow
	generator      *stickyBackupTestGenerator
	placeProviders []MultiHopId
	other          MultiHopId
}

func newStickyPlaceTestWindow(count int, configure ...func(settings *MultiClientSettings)) *stickyPlaceTestWindow {
	placeId := NewId()
	other := RequireMultiHopId(NewId())
	placeDestinations := map[MultiHopId]DestinationStats{}
	placeProviders := []MultiHopId{}
	for range count {
		provider := RequireMultiHopId(NewId())
		placeDestinations[provider] = DestinationStats{}
		placeProviders = append(placeProviders, provider)
	}
	slices.SortFunc(placeProviders, func(a MultiHopId, b MultiHopId) int {
		return a.Tail().Cmp(b.Tail())
	})
	generator := &stickyBackupTestGenerator{
		stickyRedialTestGenerator: stickyRedialTestGenerator{
			discoveredDestinations: map[MultiHopId]DestinationStats{other: {}},
			onlineClientIds:        map[Id]bool{},
		},
		placeDestinations:    placeDestinations,
		excludedDestinations: map[MultiHopId]bool{},
	}
	window := stickyRedialTestWindow(generator, stickyBackupTestProfile(&ProviderSpec{LocationId: &placeId}))
	window.settings.StickyPrimaryRecheckInterval = 0
	window.settings.RecentExitMemoryTimeout = 0
	for _, configureSettings := range configure {
		configureSettings(window.settings)
	}
	err := errors.New("send stalled: no ack progress")
	stickyBackupTestRemove(window, stickyTestLostChannel(err), err)
	return &stickyPlaceTestWindow{
		window:         window,
		generator:      generator,
		placeProviders: placeProviders,
		other:          other,
	}
}

// One round's one destination. Between rounds the bare window holds nothing,
// which is a try whose evaluation failed.
func (self *stickyPlaceTestWindow) round(t *testing.T) MultiHopId {
	t.Helper()
	return stickySwitchTestRound(t, self.window)
}

// The place's first provider fails its evaluation, so the next round tries
// the second, without asking for the first again.
func TestStickyBackupPlaceTriesTheNextProviderWhenATryFails(t *testing.T) {
	fixture := newStickyPlaceTestWindow(3)
	if round := fixture.round(t); round != fixture.placeProviders[0] {
		t.Fatal("the first try is not the place's lowest id")
	}
	if round := fixture.round(t); round != fixture.placeProviders[1] {
		t.Fatal("the round after a failed try is not the place's next provider")
	}
}

// All three tries fail, so the next round discovers.
func TestStickyBackupPlaceFallsBackToDiscoveryAfterItsTries(t *testing.T) {
	fixture := newStickyPlaceTestWindow(4)
	for i := range 3 {
		if round := fixture.round(t); round != fixture.placeProviders[i] {
			t.Fatalf("try %d is not the place's provider %d", i+1, i+1)
		}
	}
	if round := fixture.round(t); round != fixture.other {
		t.Fatal("the round after the place's tries is not discovery")
	}
	if round := fixture.round(t); round != fixture.other {
		t.Fatal("the place was tried again after its tries")
	}
}

// A provider of the place the generator excludes, one the user removed, is
// never tried and never counts as a try: the three tries are the place's
// other providers.
func TestStickyBackupPlaceSkipsARemovedProvider(t *testing.T) {
	fixture := newStickyPlaceTestWindow(4)
	removed := fixture.placeProviders[0]
	fixture.generator.specsLock.Lock()
	fixture.generator.excludedDestinations[removed] = true
	fixture.generator.specsLock.Unlock()
	for i := range 3 {
		if round := fixture.round(t); round != fixture.placeProviders[i+1] {
			t.Fatalf("try %d is not the place's next provider after the removed one", i+1)
		}
	}
	if round := fixture.round(t); round != fixture.other {
		t.Fatal("the round after the place's tries is not discovery")
	}
}

// The count of tries is MultiClientSettings.StickyBackupPlaceTryCount, and
// below one tries one.
func TestStickyBackupPlaceTryCountIsASetting(t *testing.T) {
	for _, c := range []struct {
		tryCount int
		tries    int
	}{
		{tryCount: 1, tries: 1},
		{tryCount: 2, tries: 2},
		{tryCount: 0, tries: 1},
	} {
		fixture := newStickyPlaceTestWindow(4, func(settings *MultiClientSettings) {
			settings.StickyBackupPlaceTryCount = c.tryCount
		})
		for i := range c.tries {
			if round := fixture.round(t); round != fixture.placeProviders[i] {
				t.Fatalf("a count of %d: try %d is not the place's provider %d", c.tryCount, i+1, i+1)
			}
		}
		if round := fixture.round(t); round != fixture.other {
			t.Fatalf("a count of %d: the round after %d tries is not discovery", c.tryCount, c.tries)
		}
	}
	if DefaultMultiClientSettings().StickyBackupPlaceTryCount != 3 {
		t.Fatal("the default count of tries is not three")
	}
}

// A try the window admits ends the tries: a later round does not try the
// place's next provider.
func TestStickyBackupPlaceTriesEndWhenATryIsAdmitted(t *testing.T) {
	fixture := newStickyPlaceTestWindow(3)
	first := fixture.round(t)
	stickySwitchTestHold(fixture.window, first)
	if _, ok := fixture.window.enumerateStickyPlaceTries(nil, fixture.window.requestRankMode()); ok {
		t.Fatal("the place was tried again while the window holds its first try")
	}
	stickySwitchTestRemoveAll(fixture.window)
	if round := fixture.round(t); round != fixture.other {
		t.Fatal("the tries did not end with the admitted try")
	}
}
