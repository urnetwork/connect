package connect

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	mathrand "math/rand/v2"
	"path/filepath"
	"testing"
	"time"
)

// The identities of a synthetic fleet. The seeds come from a fixed ChaCha8, so the
// spread these tests measure is the same on every run (CODESTYLE "Randomness": a
// deterministic generator in a test).
func testExtenderFleetPublicKeys(t *testing.T, count int) [][]byte {
	t.Helper()
	random := mathrand.NewChaCha8([32]byte{'e', 'x', 't', 'e', 'n', 'd', 'e', 'r', ' ', 'f', 'l', 'e', 'e', 't'})
	publicKeys := [][]byte{}
	for range count {
		seed := make([]byte, ed25519.SeedSize)
		random.Read(seed)
		publicKey, err := ExtenderPublicKeyFromSeed(seed)
		if err != nil {
			t.Fatal(err)
		}
		publicKeys = append(publicKeys, publicKey)
	}
	return publicKeys
}

// One host of the fleet as its process starts at `now`, with both families, before
// its loop runs: what it was built with is what its first pass posts.
func newTestExtenderFleetActivator(
	t *testing.T,
	publicKey []byte,
	now time.Time,
	saved *ExtenderSavedActivations,
	configure func(settings *ExtenderActivatorSettings),
) *ExtenderActivator {
	t.Helper()
	settings := DefaultExtenderActivatorSettings()
	settings.Log = NewNoopLogger()
	settings.ApiUrlV4 = "https://api-v4.example"
	settings.ApiUrlV6 = "https://api-v6.example"
	settings.PublicKey = publicKey
	settings.Now = func() time.Time {
		return now
	}
	settings.SavedActivations = saved
	if configure != nil {
		configure(settings)
	}
	activator := newExtenderActivator(context.Background(), settings)
	t.Cleanup(activator.cancel)
	return activator
}

// When the first pass posts the family: at start when it is due at once, else
// when its schedule says.
func testExtenderFirstPostTime(activator *ExtenderActivator, ipVersion int, start time.Time) time.Time {
	nextActivateTime := activator.schedules[ipVersion].nextActivateTime
	if nextActivateTime.Before(start) {
		return start
	}
	return nextActivateTime
}

// What the process before saved, as it stopped a second before `restart`: both
// families activated at the identity's slot the day before, as a fleet on this
// code posts, with the records the operator issued then.
func testExtenderSavedYesterday(publicKey []byte, restart time.Time) *ExtenderSavedActivations {
	spread := DefaultExtenderActivatorSettings().ReactivateSpread
	offset := extenderReactivateOffset(publicKey, spread)
	activateTime := extenderReactivateSlotAtOrAfter(restart.Add(-24*time.Hour), offset, spread)
	return &ExtenderSavedActivations{
		PublicKeyHex: hex.EncodeToString(publicKey),
		SaveTime:     restart.Add(-1 * time.Second),
		RunStartTime: restart.Add(-24 * time.Hour),
		Families: []*ExtenderSavedActivation{
			{
				IpVersion:    4,
				Ip:           testActivateIpv4,
				ActivateTime: activateTime,
				ExpireTime:   activateTime.Add(24*time.Hour + 2*time.Second),
			},
			{
				IpVersion:    6,
				Ip:           testActivateIpv6,
				ActivateTime: activateTime,
				ExpireTime:   activateTime.Add(24*time.Hour + 2*time.Second),
			},
		},
	}
}

// The posts of `postTimes` in each minute, and the most in any one.
func testExtenderPostsPerMinute(postTimes []time.Time) (map[time.Time]int, int) {
	minuteCounts := map[time.Time]int{}
	maxCount := 0
	for _, postTime := range postTimes {
		minute := postTime.Truncate(time.Minute)
		minuteCounts[minute] += 1
		maxCount = max(maxCount, minuteCounts[minute])
	}
	return minuteCounts, maxCount
}

// The fleet the operator saw on 2026-12-18: about 800 extenders whose hosts restart
// at 00:00Z every night, each a new process that posted both families at once, so the
// whole fleet posted in one minute into its account's one activation budget lock and
// hundreds were answered busy. A process now continues from what the one before it
// saved, the operator still holds its records, and it posts each family at its
// identity's slot: across the hour, a few a minute. With the slot off, as before,
// every post is at the restart.
func TestExtenderActivatorSpreadsAFleetRestartedTogether(t *testing.T) {
	const fleetSize = 1200
	restart := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	spread := DefaultExtenderActivatorSettings().ReactivateSpread

	postTimes := []time.Time{}
	for _, publicKey := range testExtenderFleetPublicKeys(t, fleetSize) {
		activator := newTestExtenderFleetActivator(t, publicKey, restart, testExtenderSavedYesterday(publicKey, restart), nil)
		for _, ipVersion := range []int{4, 6} {
			postTime := testExtenderFirstPostTime(activator, ipVersion, restart)
			if postTime.Before(restart) || !postTime.Before(restart.Add(spread)) {
				t.Fatalf("post at %s, expected within the hour from the restart at %s", postTime, restart)
			}
			if !activator.families[ipVersion].Activated {
				t.Fatalf("v%d is not activated while it waits for its slot, expected the saved record to stand", ipVersion)
			}
		}
		// the families of one host post together, in one pass
		postTimes = append(postTimes, testExtenderFirstPostTime(activator, 4, restart))
	}

	minuteCounts, maxCount := testExtenderPostsPerMinute(postTimes)
	t.Logf("%d hosts restarted at %s: at most %d posts in a minute, %d minutes with a post", fleetSize, restart, maxCount, len(minuteCounts))
	// 20 a minute on average; 2x is far above what this fleet's draw gives
	if 40 < maxCount {
		t.Fatalf("most hosts posting in one minute = %d of %d, expected at most 40", maxCount, fleetSize)
	}
	if len(minuteCounts) < 58 {
		t.Fatalf("minutes with a post = %d, expected the posts across the hour", len(minuteCounts))
	}
}

// A host's slot is its own and the same in every process: whenever it restarts, it
// posts at the same phase within the hour, and once posted at its slot its tick is
// exactly a day later, so it posts at the same time every day.
func TestExtenderActivatorSlotIsStableAcrossRestarts(t *testing.T) {
	restarts := []time.Time{
		time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 19, 0, 0, 41, 0, time.UTC),
		time.Date(2026, 12, 20, 13, 7, 19, 0, time.UTC),
	}
	spread := DefaultExtenderActivatorSettings().ReactivateSpread

	for _, publicKey := range testExtenderFleetPublicKeys(t, 200) {
		offset := extenderReactivateOffset(publicKey, spread)
		for _, restart := range restarts {
			saved := testExtenderSavedYesterday(publicKey, restart)
			activator := newTestExtenderFleetActivator(t, publicKey, restart, saved, nil)
			postTime := testExtenderFirstPostTime(activator, 4, restart)
			if postTime.After(saved.Families[0].ExpireTime) {
				// a slot after the record expires posts as it expires; the saved
				// records here were issued at the slot, so it never does
				t.Fatalf("post at %s after the record expires at %s", postTime, saved.Families[0].ExpireTime)
			}
			if phase := extenderReactivatePhase(postTime, spread); phase != offset {
				t.Fatalf("post phase after the restart at %s = %s, expected the identity's %s", restart, phase, offset)
			}
			if tickTime := activator.tickTime(postTime); !tickTime.Equal(postTime.Add(24 * time.Hour)) {
				t.Fatalf("tick after a post at the slot %s = %s, expected a day later", postTime, tickTime)
			}
		}
	}
}

// A fleet that activated at one instant -- started together, or back together from
// an outage -- does not stay together: each host's tick is its own slot within the
// last hour before its record expires, not the same moment a day later.
func TestExtenderActivatorSpreadsTheTickOfAFleetActivatedTogether(t *testing.T) {
	const fleetSize = 1200
	activateTime := time.Date(2026, 12, 18, 0, 1, 10, 0, time.UTC)
	spread := DefaultExtenderActivatorSettings().ReactivateSpread

	tickTimes := []time.Time{}
	for _, publicKey := range testExtenderFleetPublicKeys(t, fleetSize) {
		activator := newTestExtenderFleetActivator(t, publicKey, activateTime, nil, nil)
		tickTime := activator.tickTime(activateTime)
		expireTime := activateTime.Add(24 * time.Hour)
		if !tickTime.After(expireTime.Add(-spread)) || tickTime.After(expireTime) {
			t.Fatalf("tick at %s, expected within the hour before %s", tickTime, expireTime)
		}
		tickTimes = append(tickTimes, tickTime)
	}

	minuteCounts, maxCount := testExtenderPostsPerMinute(tickTimes)
	t.Logf("%d hosts activated at %s: at most %d ticks in a minute, %d minutes with a tick", fleetSize, activateTime, maxCount, len(minuteCounts))
	if 40 < maxCount {
		t.Fatalf("most ticks in one minute = %d of %d, expected at most 40", maxCount, fleetSize)
	}
	if len(minuteCounts) < 58 {
		t.Fatalf("minutes with a tick = %d, expected the ticks across the hour", len(minuteCounts))
	}
}

// Only a family the operator still holds a record for, saved by a recent process of
// the same identity that ran at least an hour, waits for the slot. A first
// activation, and every other start, posts at once.
func TestExtenderActivatorPostsAFirstActivationAtOnce(t *testing.T) {
	restart := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	publicKey := testExtenderFleetPublicKeys(t, 1)[0]
	otherPublicKey := testExtenderFleetPublicKeys(t, 2)[1]

	type startCase struct {
		name      string
		saved     *ExtenderSavedActivations
		configure func(settings *ExtenderActivatorSettings)
	}
	savedWith := func(change func(saved *ExtenderSavedActivations)) *ExtenderSavedActivations {
		saved := testExtenderSavedYesterday(publicKey, restart)
		change(saved)
		return saved
	}
	cases := []startCase{
		{name: "nothing saved, a new host", saved: nil},
		{name: "another identity's", saved: testExtenderSavedYesterday(otherPublicKey, restart)},
		{name: "no family activated", saved: savedWith(func(saved *ExtenderSavedActivations) {
			saved.Families = nil
		})},
		{name: "records expired", saved: savedWith(func(saved *ExtenderSavedActivations) {
			for _, family := range saved.Families {
				family.ExpireTime = restart
			}
		})},
		{name: "down longer than the operator serves it", saved: savedWith(func(saved *ExtenderSavedActivations) {
			saved.SaveTime = restart.Add(-11 * time.Minute)
		})},
		{name: "saved in the future", saved: savedWith(func(saved *ExtenderSavedActivations) {
			saved.SaveTime = restart.Add(1 * time.Minute)
		})},
		{name: "a restart loop: the process before ran three minutes", saved: savedWith(func(saved *ExtenderSavedActivations) {
			saved.RunStartTime = saved.SaveTime.Add(-3 * time.Minute)
		})},
		{name: "the process before named no run", saved: savedWith(func(saved *ExtenderSavedActivations) {
			saved.RunStartTime = time.Time{}
		})},
		{name: "slot off", saved: testExtenderSavedYesterday(publicKey, restart), configure: func(settings *ExtenderActivatorSettings) {
			settings.ReactivateSpread = -1
		}},
	}
	for _, c := range cases {
		activator := newTestExtenderFleetActivator(t, publicKey, restart, c.saved, c.configure)
		for _, ipVersion := range []int{4, 6} {
			if postTime := testExtenderFirstPostTime(activator, ipVersion, restart); !postTime.Equal(restart) {
				t.Errorf("%s: v%d posts at %s, expected at once at %s", c.name, ipVersion, postTime, restart)
			}
		}
	}

	// a role handed over in the process continues from what it was handed, which
	// wins over the saved state: here a role that had activated nothing
	previous := newTestExtenderFleetActivator(t, publicKey, restart, nil, nil)
	activator := newTestExtenderFleetActivator(t, publicKey, restart, testExtenderSavedYesterday(publicKey, restart), func(settings *ExtenderActivatorSettings) {
		settings.PreviousState = previous.State()
	})
	for _, ipVersion := range []int{4, 6} {
		if activator.families[ipVersion].Activated {
			t.Errorf("handed over: v%d activated from the saved state, expected what was handed over", ipVersion)
		}
	}
}

// Starts a fixture whose process continues from saved records of both families,
// with the clock half an hour before the identity's slot.
func newTestActivatorFixtureContinuingFromSaved(t *testing.T) *testActivatorFixture {
	t.Helper()
	spread := 1 * time.Hour
	return newTestActivatorFixtureWithPrepare(t, func(fixture *testActivatorFixture) {
		offset := extenderReactivateOffset(fixture.publicKey, spread)
		fixture.clock.advance((offset - 30*time.Minute + spread) % spread)
	}, func(settings *ExtenderActivatorSettings) {
		settings.ReactivateSpread = spread
		now := settings.Now()
		settings.SavedActivations = &ExtenderSavedActivations{
			PublicKeyHex: hex.EncodeToString(settings.PublicKey),
			SaveTime:     now.Add(-1 * time.Minute),
			RunStartTime: now.Add(-12 * time.Hour),
			Families: []*ExtenderSavedActivation{
				{IpVersion: 4, Ip: testActivateIpv4, ActivateTime: now.Add(-12 * time.Hour), ExpireTime: now.Add(12 * time.Hour)},
				{IpVersion: 6, Ip: testActivateIpv6, ActivateTime: now.Add(-12 * time.Hour), ExpireTime: now.Add(12 * time.Hour)},
			},
		}
	})
}

// Through the loop: a restarted process posts nothing until its slot, its status
// says what the operator still publishes, and at the slot it posts both families.
func TestExtenderActivatorRestartPostsAtTheSlot(t *testing.T) {
	fixture := newTestActivatorFixtureContinuingFromSaved(t)

	fixture.waitPass()
	status := fixture.activator.Status()
	for _, ipVersion := range []int{4, 6} {
		if family := status.Family(ipVersion); family == nil || !family.Activated {
			t.Fatalf("v%d status = %+v, expected activated from the saved record", ipVersion, family)
		}
	}
	fixture.step(29 * time.Minute)
	for _, ipVersion := range []int{4, 6} {
		if count := fixture.operator.postCount(ipVersion); count != 0 {
			t.Fatalf("v%d posts before the slot = %d, expected none", ipVersion, count)
		}
	}

	fixture.step(1 * time.Minute)
	posts := map[int]bool{}
	for range 2 {
		posts[fixture.waitPost().ipVersion] = true
	}
	if !posts[4] || !posts[6] {
		t.Fatalf("posts at the slot = %v, expected both families", posts)
	}
}

// A trigger does not wait for the slot: a network change or a Reactivate (a
// measurement request, the owner's switch) posts every family at once.
func TestExtenderActivatorRestartPostsAtOnceOnATrigger(t *testing.T) {
	fixture := newTestActivatorFixtureContinuingFromSaved(t)

	fixture.waitPass()
	if count := fixture.operator.postCount(4); count != 0 {
		t.Fatalf("v4 posts at start = %d, expected none before the slot", count)
	}
	fixture.activator.Reactivate()
	posts := map[int]bool{}
	for range 2 {
		posts[fixture.waitPost().ipVersion] = true
	}
	if !posts[4] || !posts[6] {
		t.Fatalf("posts on the trigger = %v, expected both families at once", posts)
	}
}

// What the loop saves is what the next process continues from, through the file a
// host keeps it in.
func TestExtenderActivatorSavesWhatTheNextProcessContinuesFrom(t *testing.T) {
	savedPath := filepath.Join(t.TempDir(), "extender-activations.json")
	saves := make(chan *ExtenderSavedActivations, 64)
	fixture := newTestActivatorFixture(t, func(settings *ExtenderActivatorSettings) {
		settings.SaveActivations = func(saved *ExtenderSavedActivations) {
			if err := WriteExtenderSavedActivationsFile(savedPath, saved); err != nil {
				t.Errorf("write = %s", err)
			}
			saves <- saved
		}
	})
	fixture.waitPass()
	for range 2 {
		fixture.waitActivation()
	}
	fixture.step(1 * time.Minute)

	var last *ExtenderSavedActivations
	for last == nil || len(last.Families) < 2 {
		select {
		case last = <-saves:
		case <-time.After(30 * time.Second):
			t.Fatal("the activator did not save both families")
		}
	}
	saved, err := ReadExtenderSavedActivationsFile(savedPath)
	if err != nil || saved == nil {
		t.Fatalf("read = %v, %v", saved, err)
	}
	if saved.PublicKeyHex != hex.EncodeToString(fixture.publicKey) || len(saved.Families) != 2 || saved.RunStartTime.IsZero() {
		t.Fatalf("saved = %+v, expected both families of this identity", saved)
	}
	for _, family := range saved.Families {
		if family.ExpireTime.IsZero() || family.Ip == "" {
			t.Fatalf("saved family = %+v, expected its address and record expiry", family)
		}
	}

	if missing, err := ReadExtenderSavedActivationsFile(filepath.Join(t.TempDir(), "none.json")); missing != nil || err != nil {
		t.Fatalf("read of a missing file = %v, %v, expected nothing", missing, err)
	}
}
