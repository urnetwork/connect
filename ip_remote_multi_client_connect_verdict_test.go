// A channel-health decision must not act on connect evidence withdrawn before
// it commits. The health loop uses an in-memory route and a parent-read barrier.
package connect

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// The same first-pass cut must work for terminal removal and quarantine.
// Controls leave the expired evidence intact or replace it with a fresh offer.
func TestConnectVerdictRequiresCurrentEvidence(t *testing.T) {
	for _, c := range []struct {
		name      string
		flowCount int
		answer    string
		successor bool
	}{
		{name: "terminal ordered syn", answer: "syn"},
		{name: "quarantine ordered syn", flowCount: 1, answer: "syn"},
		{name: "terminal ordered receive", answer: "receive"},
		{name: "quarantine ordered receive", flowCount: 1, answer: "receive"},
		{name: "terminal exact retirement", answer: "exact"},
		{name: "quarantine exact retirement", flowCount: 1, answer: "exact"},
		{name: "already sampled exact retirement", answer: "exact sampled"},
		{name: "new independent deadline", answer: "exact", successor: true},
		{name: "unchanged terminal evidence"},
		{name: "unchanged quarantine evidence", flowCount: 1},
	} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			settings := DefaultMultiClientSettings()
			// one connect's evidence: this pins which evidence is current,
			// not the destination bar (TestNoReceiveSynNeedsTwoDestinations)
			settings.MinBlackholeDestinations = 1
			settings.BlackholeConnectComparativeTimeout = 0
			settings.BlackholePollInterval = settings.BlackholeConnectTimeout / 2
			settings.SharedFateMinExits = 0
			settings.SoftVerdictDemote = true
			channel := evidenceTestChannel(ctx, settings)
			channel.cancel = cancel
			channel.client.routeManager = NewRouteManagerWithLogger(ctx, "test", channel.log)
			transport := NewSendClientTransport(DestinationId(channel.args.Destination.Tail()))
			channel.client.routeManager.UpdateTransport(transport, []Route{make(Route)})

			now := time.Now()
			admittedAt := now.Add(-settings.BlackholeConnectTimeout)
			channel.packetTransferNowForTest = func() time.Time { return admittedAt }
			origin := &connectSynOffer{orderedReturnEligible: true}
			channel.observeConnectSynAdmission(origin)
			channel.finishConnectSynOffer(origin, true)

			snapshotRead, resume := make(chan struct{}), make(chan struct{})
			firstRead := true
			channel.flowCountFunc = func(*multiClientChannel) int {
				if firstRead {
					firstRead = false
					close(snapshotRead)
					<-resume
				}
				return c.flowCount
			}
			resizeWakes, migrations := 0, 0
			channel.resizeWakeFunc = func() { resizeWakes++ }
			channel.migrateFlowsFunc = func(*multiClientChannel) { migrations++ }

			done, endTime := startParkingHealthLoop(channel)
			resumed := false
			defer func() {
				cancel()
				if !resumed {
					close(resume)
				}
				<-done
			}()
			<-snapshotRead
			// The first pass has already read its expired clock and zero
			// receives. Change the real channel state before it can act.
			switch c.answer {
			case "syn":
				channel.addReceiveSyn(1)
			case "receive":
				channel.addReceiveAck(1)
			case "exact", "exact sampled":
				if c.successor {
					admittedAt = now
					successor := &connectSynOffer{}
					channel.observeConnectSynAdmission(successor)
				}
				origin.orderedAnswer.Store(true)
				channel.connectSynAnswersPending.Store(true)
				if c.answer == "exact sampled" {
					var stats clientWindowStats
					if err := channel.windowStatsInto(false, &stats); err != nil {
						t.Errorf("%s: retirement sample failed: %v", c.name, err)
					}
				}
			}
			close(resume)
			resumed = true
			synctest.Wait()

			requireTerminalAt := func(want time.Time) {
				t.Helper()
				select {
				case <-done:
				default:
					t.Fatalf("%s: health loop stayed live at the unchanged deadline", c.name)
				}
				if err := healthParkTestEndErr(channel); err == nil ||
					!strings.Contains(err.Error(), string(blackholeNoReceiveSyn)) || !endTime().Equal(want) {
					t.Fatalf("%s: verdict = %v at %v, want no-receive-syn at %v", c.name, err, endTime(), want)
				}
			}
			if c.answer == "" {
				if c.flowCount == 0 {
					requireTerminalAt(now)
				} else if reason, since := channel.quarantineState(); reason != blackholeNoReceiveSyn ||
					!since.Equal(now) || resizeWakes != 1 || migrations != 1 {
					t.Fatalf("%s: quarantine = %q at %v; wakes = %d, migrations = %d", c.name, reason, since, resizeWakes, migrations)
				}
				return
			}

			requireLive := func() bool {
				t.Helper()
				if err, quarantined := healthParkTestEndErr(channel), channel.isQuarantined(); err != nil || quarantined ||
					ctx.Err() != nil || resizeWakes != 0 || migrations != 0 {
					t.Errorf("%s: stale connect verdict acted: error = %v, quarantined = %t, canceled = %t, wakes = %d, migrations = %d",
						c.name, err, quarantined, ctx.Err() != nil, resizeWakes, migrations)
					return false
				}
				return true
			}
			if requireLive() && c.successor {
				time.Sleep(settings.BlackholePollInterval)
				synctest.Wait()
				requireLive()
				time.Sleep(settings.BlackholePollInterval)
				synctest.Wait()
				requireTerminalAt(now.Add(settings.BlackholeConnectTimeout))
			}
		})
	}
}
