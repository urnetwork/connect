// A paid SYN copy stands in for its source's next retransmission. A provider
// published after the source stayed silent past the bound gets no replay; one
// published within the bound of the latest native SYN still does.
package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// A one-second discovery pace publishes a joining provider promptly, so the
// publication lands on a known side of the silence bound.
func synRetrySilenceTestHarness(t *testing.T) *reraceHarness {
	t.Helper()
	return newReraceHarness(t, []reraceExitSpec{
		{name: "a", tier: 0, answer: reraceAlways(reraceSignal)},
	}, func(settings *MultiClientSettings) {
		settings.DiscoveryExpandRetryMin = time.Second
		settings.DiscoveryExpandRetryMax = time.Second
	})
}

// Adds the provider that accepts every SYN and waits until the quality window
// publishes it.
func synRetrySilenceTestPublish(t *testing.T, harness *reraceHarness) *reraceExit {
	t.Helper()
	late := harness.addExit(reraceExitSpec{name: "late", tier: 0})
	deadline := time.Now().Add(time.Minute)
	for {
		harness.settle()
		for _, client := range harness.multiClient.windows[WindowTypeQuality].unorderedClients() {
			if client.Destination() == late.destination && !client.IsDone() {
				harness.settle()
				return late
			}
		}
		if deadline.Before(time.Now()) {
			t.Fatal("the quality window never published the joining provider")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The app's only SYN was refused and the app then gave up its connect. A
// provider published after the bound receives no SYN for the dead flow.
func TestLatePublicationSendsNoSynForAnAbandonedConnect(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		harness := synRetrySilenceTestHarness(t)
		path := reraceFlow(4, 1, 46301)
		harness.syn(path)
		update := harness.update(path)
		if update == nil {
			t.Fatal("the refused SYN left no flow")
		}
		update.stateLock.Lock()
		paid := update.synRetry != nil && update.synRetry.validWithLock(update) && update.synRetryHasRemoteRefusalWithLock()
		update.stateLock.Unlock()
		if !paid || len(harness.exit("a").syns(path)) != 1 {
			t.Fatal("the refused SYN did not leave a paid copy with a's refusal")
		}
		harness.sleep(harness.multiClient.settings.SynRetryPublicationMaxSourceSilence)
		late := synRetrySilenceTestPublish(t, harness)
		if got := len(late.syns(path)); got != 0 {
			t.Fatalf("a provider published after the app gave up its connect received %d SYNs for the flow", got)
		}
		if _, answered := harness.synAck(path); answered {
			t.Fatal("the app received a SYN-ACK for a connect it gave up")
		}
	})
}

// The bound runs from the latest native SYN: a provider published a minute
// after the first SYN, but soon after the app's retransmission, gets the replay.
func TestLatePublicationReplaysTheSynOfARetransmittingConnect(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		harness := synRetrySilenceTestHarness(t)
		path := reraceFlow(4, 1, 46302)
		harness.syn(path)
		bound := harness.multiClient.settings.SynRetryPublicationMaxSourceSilence
		harness.sleep(bound - 4*time.Second)
		harness.syn(path)
		if got := len(harness.exit("a").syns(path)); got != 2 {
			t.Fatalf("a received %d SYNs, want both native SYNs", got)
		}
		harness.sleep(8 * time.Second)
		late := synRetrySilenceTestPublish(t, harness)
		if got := len(late.syns(path)); got != 1 {
			t.Fatalf("a provider published soon after the app's retransmission received %d SYNs, want the one paid replay", got)
		}
		if _, answered := harness.synAck(path); !answered || harness.boundTo(path) != harness.channel("late") {
			t.Fatal("the paid replay did not connect the app through the published provider")
		}
	})
}
