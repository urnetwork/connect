// A site whose exit leaves a connect unanswered gets its second connect through
// another exit: on real windows and providers, and as a hosted tunnel's dial.
package connect

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// The source ports of a test's flows: the site's donor (reraceHealthySibling's),
// the connect its exit leaves unanswered, and the second connect.
const (
	secondConnectDonorPort  = 49111
	secondConnectSilentPort = 49201
	secondConnectSecondPort = 49202
)

const secondConnectTestWait = 400 * time.Millisecond

// Four exits, of which "a" is the site's: it alone answers the donor flow, and
// nothing after it. The others answer everything else.
func newSecondConnectHarness(t *testing.T, version int, configure func(*MultiClientSettings)) (*reraceHarness, *IpPath) {
	t.Helper()
	answerDonor := func(donor reraceAnswer, others reraceAnswer) func(*IpPath) reraceAnswer {
		return func(path *IpPath) reraceAnswer {
			if path.SourcePort == secondConnectDonorPort {
				return donor
			}
			return others
		}
	}
	harness := newReraceHarness(t, []reraceExitSpec{
		{name: "a", answer: answerDonor(reraceAccept, reraceSilent)},
		{name: "b", answer: answerDonor(reraceSilent, reraceAccept)},
		{name: "c", answer: answerDonor(reraceSilent, reraceAccept)},
		{name: "d", answer: answerDonor(reraceSilent, reraceAccept)},
	}, configure)
	return harness, reraceHealthySibling(t, harness, version)
}

// The app closes the donor's connection; its exit still is the site's.
func closeSecondConnectDonor(t *testing.T, harness *reraceHarness, donor *IpPath) {
	t.Helper()
	// after the donor's four data packets of six bytes, echoed
	fin := reraceTcpPacket(donor, tcpFlagFin|tcpFlagAck, donor.SequenceNumber+1+24, reraceServerIsn+1+24, nil)
	if !harness.send(fin) {
		t.Fatal("the donor's close was not admitted")
	}
}

// Sends the connect that "a" leaves unanswered.
func sendSilentConnect(t *testing.T, harness *reraceHarness, version int) *IpPath {
	t.Helper()
	path := reraceFlow(version, 1, secondConnectSilentPort)
	if !harness.syn(path) {
		t.Fatal("the first connect was not admitted")
	}
	if _, ok := harness.synAck(path); ok || harness.boundTo(path) != harness.channel("a") {
		t.Fatal("premise: the first connect did not wait on the site's exit")
	}
	return path
}

// How many exits other than "a" saw the flow's SYN.
func secondConnectOtherExitCount(harness *reraceHarness, path *IpPath) int {
	count := 0
	for _, name := range []string{"b", "c", "d"} {
		if 0 < len(harness.exit(name).syns(path)) {
			count += 1
		}
	}
	return count
}

// The site's second connect leaves the silent exit after SecondConnectWait and
// not before, for at most secondConnectExitCount others, and is counted once.
// The first connect stays. Without the setting, before the wait, with an open
// connection of the site on the exit, and with a pin, the exit is kept.
func TestSecondConnectOfASiteLeavesItsSilentExit(t *testing.T) {
	for _, test := range []struct {
		name    string
		version int
		wait    time.Duration
		// how long after the first connect the second is sent
		after    time.Duration
		siteOpen bool
		pin      bool
		moves    bool
	}{
		{name: "ip4", version: 4, wait: secondConnectTestWait, after: secondConnectTestWait, moves: true},
		{name: "ip6", version: 6, wait: secondConnectTestWait, after: secondConnectTestWait, moves: true},
		{name: "off", version: 4, wait: 0, after: secondConnectTestWait},
		{name: "before the wait", version: 4, wait: secondConnectTestWait, after: secondConnectTestWait - time.Millisecond},
		{name: "open connection", version: 4, wait: secondConnectTestWait, after: secondConnectTestWait, siteOpen: true},
		{name: "pinned site", version: 4, wait: secondConnectTestWait, after: secondConnectTestWait, pin: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				stats := NewWindowClientStats()
				harness, donor := newSecondConnectHarness(t, test.version, func(settings *MultiClientSettings) {
					settings.SecondConnectWait = test.wait
					settings.WindowClientStats = stats
				})
				if !test.siteOpen {
					closeSecondConnectDonor(t, harness, donor)
				}
				first := sendSilentConnect(t, harness, test.version)
				harness.sleep(test.after)
				if test.pin {
					harness.multiClient.SetBlockActionOverrides([]*BlockActionOverride{{
						OverrideId:    NewId(),
						Hosts:         []string{donor.DestinationIp.String()},
						RouteOverride: &RouteOverride{Pin: true},
					}})
				}

				second := reraceFlow(test.version, 1, secondConnectSecondPort)
				if !harness.syn(second) {
					t.Fatal("the second connect was not admitted")
				}
				_, answered := harness.synAck(second)
				kept := len(harness.exit("a").syns(second))
				others := secondConnectOtherExitCount(harness, second)
				if test.moves {
					if !answered || kept != 0 || others != secondConnectExitCount || stats.SecondConnectCount() != 1 {
						t.Fatalf("second connect: answered=%t silent_exit=%d other_exits=%d counted=%d, want an answer from %d other exits, counted once",
							answered, kept, others, stats.SecondConnectCount(), secondConnectExitCount)
					}
				} else if answered || kept != 1 || others != 0 || stats.SecondConnectCount() != 0 {
					t.Fatalf("second connect: answered=%t silent_exit=%d other_exits=%d counted=%d, want it on the site's exit alone",
						answered, kept, others, stats.SecondConnectCount())
				}
				if harness.boundTo(first) != harness.channel("a") || harness.update(first).IsDone() ||
					secondConnectOtherExitCount(harness, first) != 0 {
					t.Fatal("the second connect moved the first")
				}
			})
		})
	}
}

// One site's silence says nothing about another: a site without an exit of its
// own still asks every exit of the window, the silent one included.
func TestSecondConnectLeavesOtherSitesAlone(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		harness, donor := newSecondConnectHarness(t, 4, func(settings *MultiClientSettings) {
			settings.SecondConnectWait = secondConnectTestWait
		})
		closeSecondConnectDonor(t, harness, donor)
		sendSilentConnect(t, harness, 4)
		harness.sleep(secondConnectTestWait)

		other := reraceFlow(4, 2, secondConnectSecondPort)
		if !harness.syn(other) {
			t.Fatal("the other site's connect was not admitted")
		}
		if len(harness.exit("a").syns(other)) != 1 || secondConnectOtherExitCount(harness, other) != 3 {
			t.Fatalf("the other site's connect asked the silent exit %d times and %d other exits, want 1 and 3",
				len(harness.exit("a").syns(other)), secondConnectOtherExitCount(harness, other))
		}
	})
}

// A hosted tunnel's dial of a site whose exit has gone silent: the second
// attempt leaves SecondConnectWait after the first one's packet and is answered
// at once through another exit. With today's settings both attempts wait on the
// same exit, and the dial has no answer.
func TestSecondConnectAnswersATunnelDialThroughAnotherExit(t *testing.T) {
	const lookup = 700 * time.Millisecond
	const tunWait = 500 * time.Millisecond
	for _, test := range []struct {
		name     string
		exitWait time.Duration
		tunWait  time.Duration
		// zero for no answer
		answeredAfter time.Duration
	}{
		{name: "through another exit", exitWait: secondConnectTestWait, tunWait: tunWait, answeredAfter: lookup + tunWait},
		{name: "today", exitWait: 0, tunWait: 0},
		{name: "only sooner", exitWait: 0, tunWait: tunWait},
		{name: "only another exit", exitWait: secondConnectTestWait, tunWait: 0, answeredAfter: 2 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				harness, donor := newSecondConnectHarness(t, 4, func(settings *MultiClientSettings) {
					settings.SecondConnectWait = test.exitWait
				})
				closeSecondConnectDonor(t, harness, donor)

				var portLock sync.Mutex
				nextPort := secondConnectSilentPort
				start := time.Now()
				conn, err := raceTunDialContext(t.Context(), t.Context(), "tcp", "site.example:443",
					2, 2*time.Second, test.tunWait, 2900*time.Millisecond,
					func(ctx context.Context, network string, address string) (net.Conn, error) {
						// both attempts share one lookup, which ends for both
						// at the same time
						if wait := lookup - time.Since(start); 0 < wait {
							time.Sleep(wait)
						}
						portLock.Lock()
						path := reraceFlow(4, 1, nextPort)
						nextPort += 1
						portLock.Unlock()
						if observer := tunDialObserver(ctx); observer != nil {
							observer(TunDialTcpStarted)
						}
						packet := reraceTcpPacket(path, tcpFlagSyn, path.SequenceNumber, 0, nil)
						harness.multiClient.SendPacket(harness.source, protocol.ProvideMode_Network, packet, reraceSendTimeout)
						for ctx.Err() == nil {
							if _, ok := harness.synAck(path); ok {
								return &trackedTunDialConn{}, nil
							}
							select {
							case <-ctx.Done():
							case <-time.After(10 * time.Millisecond):
							}
						}
						return nil, ctx.Err()
					})
				elapsed := time.Since(start)
				if conn != nil {
					conn.Close()
				}
				// the losing attempts end
				synctest.Wait()
				if test.answeredAfter == 0 {
					if err == nil {
						t.Fatalf("the dial was answered after %s, want no answer from the silent exit", elapsed)
					}
				} else if err != nil || elapsed < test.answeredAfter || test.answeredAfter+reraceSettle < elapsed {
					t.Fatalf("the dial ended after %s with %v, want an answer after %s", elapsed, err, test.answeredAfter)
				}
			})
		})
	}
}

// When every exit has left the site's connect unanswered, the silence is the
// site's: the second connect asks the first of them. A profile of one exit
// keeps it, and a silence ends when the inferred dial failure takes over.
func TestSecondConnectCandidatesOfASilentSite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		parent := donorAffinityClient(ctx)
		parent.settings.SecondConnectWait = secondConnectTestWait
		exits := []*multiClientChannel{}
		for i := range 4 {
			exit := &multiClientChannel{ctx: ctx, healthy: true}
			exits = append(exits, exit)
			path := donorAffinityPath(40101 + i)
			path.Syn = true
			update := registerDonorFlow(parent, path, exit)
			defer update.Close()
			update.startSynWait(exit, update.client.loadSelection(), path)
			fileSecondConnectFlow(parent, update)
		}
		freshPath := donorAffinityPath(40201)
		freshPath.Syn = true
		fresh := newMultiClientChannelUpdate(ctx, freshPath)
		defer fresh.Close()
		requireExits := func(when string, want []*multiClientChannel) {
			t.Helper()
			got := parent.secondConnectCandidates(exits, fresh)
			if len(got) != len(want) {
				t.Fatalf("%s: %d exits, want %d", when, len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("%s: exit %d is not the field's", when, i)
				}
			}
		}

		// filed last and never stamped: it ends no search
		unstamped := newMultiClientChannelUpdate(ctx, donorAffinityPath(40202))
		defer unstamped.Close()
		parent.stateLock.Lock()
		parent.addFlowUpdateWithLock(unstamped)
		parent.stateLock.Unlock()

		requireExits("before the wait", exits)
		time.Sleep(secondConnectTestWait)
		requireExits("every exit silent", exits[:secondConnectExitCount])

		// one exit answers
		parent.stateLock.Lock()
		for update := range parent.clientUpdates[exits[2]] {
			update.receivedInbound.Store(true)
		}
		parent.stateLock.Unlock()
		requireExits("one exit answers", exits[2:3])

		parent.config.Store(&multiClientConfig{performanceProfile: &PerformanceProfile{
			WindowType: WindowTypeQuality,
			WindowSize: WindowSizeSettings{FixedWindowSize: 1},
		}})
		requireExits("a profile of one exit", exits)
		parent.config.Store(&multiClientConfig{})

		time.Sleep(inferredDialFailureTimeout - secondConnectTestWait)
		requireExits("after the inferred dial failure's time", exits)
	})
}

// Files a registered flow in the flow table's activity orders, as its last
// packet, now.
func fileSecondConnectFlow(parent *RemoteUserNatMultiClient, update *multiClientChannelUpdate) {
	parent.stateLock.Lock()
	defer parent.stateLock.Unlock()
	parent.addFlowUpdateWithLock(update)
	parent.touchFlowUpdateWithLock(update, time.Now())
}

// What placing one new flow costs on an exit with many flows. The usual flow,
// whose site has no unanswered connect, reads only the connects that wait: the
// exit's other flows don't count. A silent site's flow also reads the exit's
// flows for an open connection, here in vain.
func BenchmarkSecondConnectPlacement(b *testing.B) {
	for _, flowCount := range []int{1000, 10000} {
		for _, silent := range []bool{false, true} {
			b.Run(fmt.Sprintf("flows=%d/silent=%t", flowCount, silent), func(b *testing.B) {
				ctx, cancel := context.WithCancel(b.Context())
				defer cancel()
				parent := donorAffinityClient(ctx)
				parent.settings.SecondConnectWait = time.Nanosecond
				exit := &multiClientChannel{ctx: ctx, healthy: true}
				pathTo := func(site int, port int) *IpPath {
					path := donorAffinityPath(port)
					path.DestinationIp = net.IPv4(198, 51, byte(100+site/250), byte(1+site%250))
					path.Syn = true
					return path
				}
				// answered and closed, and not yet retired
				for i := range flowCount {
					update := registerDonorFlow(parent, pathTo(i%500, 1024+i), exit)
					defer update.Close()
					update.receivedInbound.Store(true)
					update.egressFinSeen = true
					fileSecondConnectFlow(parent, update)
				}
				// thirty connects of other sites wait, and with silent one of
				// the new flow's
				for i := range 31 {
					site := 501 + i
					if i == 30 && silent {
						site = 1
					}
					path := pathTo(site, 20000+i)
					update := registerDonorFlow(parent, path, exit)
					defer update.Close()
					update.startSynWait(exit, update.client.loadSelection(), path)
					fileSecondConnectFlow(parent, update)
				}
				// as placement finds it: filed last, without an activity time
				fresh := newMultiClientChannelUpdate(ctx, pathTo(1, 40000))
				defer fresh.Close()
				parent.stateLock.Lock()
				parent.addFlowUpdateWithLock(fresh)
				parent.stateLock.Unlock()
				now := time.Now()
				b.ReportAllocs()
				for b.Loop() {
					parent.stateLock.Lock()
					refused := parent.connectUnansweredWithLock(fresh, exit, now)
					parent.stateLock.Unlock()
					if refused != silent {
						b.Fatalf("the exit was refused %t, want %t", refused, silent)
					}
				}
			})
		}
	}
}
