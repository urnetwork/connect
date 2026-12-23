package connect

import (
	"slices"
	"testing"
	"time"
)

// A fixed exit that the platform still answers and that carries nothing, after
// an outage of ours (noteStickyExitSilent), through a live window in virtual
// time, as in ip_remote_multi_client_failed_last_test.go.

// Connects with an exit under Fixed IP and the backup, offers five other
// providers, and loses the exit to an outage of ours. The exit stays listed and
// answers nothing from then on.
func stickySilentTestLoseExit(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork, backup *ProviderSpec) (fixedExit Id, others []Id, window *failedLastTestWindow) {
	t.Helper()
	fixedExit = network.add(true, false)
	profile := fixedIpTestProfile(test.windowType)
	profile.FixedIpBackup = backup
	_, _, window = test.connectWithProfile(t, network, profile, time.Minute, nil)
	window.settle()
	for range 5 {
		others = append(others, network.add(false, false))
	}
	network.silence(fixedExit)
	network.cutWindowClient(window.unorderedClients()[0].ClientId())
	window.awaitLoss(t)
	return
}

// The root cause of a Fixed IP backup that was not used while the fixed exit
// was offline: the platform still listed the exit, so the window asked for it by
// name, and once it had not answered went on to discovery. Discovery took another
// provider, or the silent exit again, and a backup in another place, which it
// never lists, could not come. The backup is asked for next now, an exit or a
// place, and the window stays on it.
func TestFixedIpBackupFollowsAnExitThatIsListedButSilent(t *testing.T) {
	for _, place := range []bool{false, true} {
		failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
			// in another place: discovery does not list it
			backup := network.addProvider(false)
			spec := &ProviderSpec{ClientId: &backup}
			if place {
				placeId := NewId()
				spec = &ProviderSpec{LocationId: &placeId}
				network.placeIds = []Id{backup}
			}
			fixedExit, _, window := stickySilentTestLoseExit(t, test, network, spec)
			start := time.Now()
			// one evaluation of the silent exit, and the backup's
			providerIds, exit := window.awaitExit(t, window.settings.PingTimeout+5*time.Second, nil)
			if exit != backup || !slices.Equal(providerIds, []Id{fixedExit, backup}) {
				t.Fatalf("the exit after the silent one is not the backup, after %d attempts at %d providers", len(providerIds), len(failedLastTestDistinct(providerIds)))
			}
			t.Logf("the backup is the exit after %s", time.Since(start))
			// as after a verdict, the listed exit is not waited for
			network.revive(fixedExit)
			client := window.unorderedClients()[0]
			time.Sleep(5 * window.settings.StickyPrimaryRecheckInterval)
			if clients := window.unorderedClients(); len(clients) != 1 || clients[0] != client {
				t.Fatal("the window left the backup")
			}
		})
	}
}

// A backup place whose providers are silent too: each is tried in its turn, as
// many as the setting allows, and then discovery finds the exit.
func TestFixedIpBackupPlaceThatIsSilentTooEndsInDiscovery(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		tryCount := DefaultMultiClientSettings().StickyBackupPlaceTryCount
		for range tryCount + 2 {
			providerId := network.addProvider(false)
			network.silence(providerId)
			network.placeIds = append(network.placeIds, providerId)
		}
		slices.SortFunc(network.placeIds, func(a Id, b Id) int { return a.Cmp(b) })
		placeId := NewId()
		fixedExit, others, window := stickySilentTestLoseExit(t, test, network, &ProviderSpec{LocationId: &placeId})
		providerIds, exit := window.awaitExit(t, 10*time.Minute, func(providerIds []Id) {
			network.setListed(fixedExit, false)
		})
		tries := append([]Id{fixedExit}, network.placeIds[:tryCount]...)
		if len(providerIds) < len(tries) || !slices.Equal(providerIds[:len(tries)], tries) || !slices.Contains(others, exit) {
			t.Fatalf("an exit after %d attempts at %d providers, want the exit's, %d in the place, and discovery's", len(providerIds), len(failedLastTestDistinct(providerIds)), tryCount)
		}
	})
}

// A shuffle while the silent exit is evaluated asks for new exits, so the backup
// does not take the lost one's place.
func TestFixedIpBackupIsNotAskedForAfterAShuffle(t *testing.T) {
	failedLastTestRun(t, failedLastTestCases, func(t *testing.T, test failedLastTestCase, network *failedLastTestNetwork) {
		backup := network.addProvider(false)
		fixedExit, others, window := stickySilentTestLoseExit(t, test, network, &ProviderSpec{ClientId: &backup})
		_, exit := window.awaitExit(t, 5*time.Minute, func(providerIds []Id) {
			if len(providerIds) == 1 {
				network.setListed(fixedExit, false)
				window.multi.Shuffle()
			}
		})
		if !slices.Contains(others, exit) {
			t.Fatal("the exit after a shuffle is not one discovery lists")
		}
	})
}
