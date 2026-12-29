package connect

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The two ways a connection's first packet reaches the exits: read from the device's
// tunnel for an app, and sent by the tunnel's own connection that looks up names.
var firstPacketWays = []struct {
	name  string
	offer func(harness *reraceHarness, packet []byte) bool
}{
	{name: "an app's connection", offer: func(harness *reraceHarness, packet []byte) bool {
		return harness.multiClient.SendNativePacketBatch(harness.source, protocol.ProvideMode_Network, [][]byte{packet}, 5*time.Second) == 1
	}},
	{name: "the tunnel's own lookup", offer: func(harness *reraceHarness, packet []byte) bool {
		mux := &UpgradeMux{mux: &IpMux{}}
		mux.SetUpstreamBatchClient(harness.multiClient)
		sent := mux.mux.getPumpUpstream()(harness.source, protocol.ProvideMode_Network, packet, 5*time.Second)
		if !sent {
			MessagePoolReturn(packet)
		}
		return sent
	}},
}

// A device without an exit yet.
func newFirstPacketHarness(t *testing.T, configure ...func(settings *MultiClientSettings)) *reraceHarness {
	t.Helper()
	return newReraceHarnessFormingExits(t, nil, func(settings *MultiClientSettings) {
		settings.DiscoveryExpandRetryMin = time.Second
		settings.DiscoveryExpandRetryMax = time.Second
		for _, configureSettings := range configure {
			configureSettings(settings)
		}
	}, nil, nil, 0)
}

func firstPacketOffer(harness *reraceHarness, path *IpPath, offer func(harness *reraceHarness, packet []byte) bool) bool {
	sent := offer(harness, reraceTcpPacket(path, tcpFlagSyn, path.SequenceNumber, 0, nil))
	harness.settle()
	return sent
}

// A connection that starts before there is an exit goes on with the first exit. Its
// first packet was refused and only came again with its sender's own repeat, one, three
// or seven seconds after the start.
func TestFirstPacketGoesOutWithTheFirstExit(t *testing.T) {
	GetMessagePoolAggregateStats()
	for i, way := range firstPacketWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				harness := newFirstPacketHarness(t)
				path := reraceFlow(4, 1, 46401+i)
				if firstPacketOffer(harness, path, way.offer) {
					t.Fatal("the first packet was taken without an exit")
				}
				harness.sleep(100 * time.Millisecond)
				first := synRetrySilenceTestPublish(t, harness)
				if got := len(first.syns(path)); got != 1 {
					t.Fatalf("the first exit received the waiting packet %d times, want once", got)
				}
				if _, answered := harness.synAck(path); !answered {
					t.Fatal("the connection had no answer")
				}
				harness.sleep(10 * time.Second)
				if got := len(first.syns(path)); got != 1 {
					t.Fatalf("the packet went out %d times, want once", got)
				}
			})
		})
	}
}

// What the sender repeated before the exit came goes out once, not once for each repeat.
func TestRepeatedFirstPacketGoesOutOnceWithTheFirstExit(t *testing.T) {
	GetMessagePoolAggregateStats()
	for i, way := range firstPacketWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				harness := newFirstPacketHarness(t)
				path := reraceFlow(4, 1, 46411+i)
				firstPacketOffer(harness, path, way.offer)
				harness.sleep(time.Second)
				firstPacketOffer(harness, path, way.offer)
				harness.sleep(2 * time.Second)
				firstPacketOffer(harness, path, way.offer)
				first := synRetrySilenceTestPublish(t, harness)
				if got := len(first.syns(path)); got != 1 {
					t.Fatalf("the first exit received the packet %d times, want once", got)
				}
			})
		})
	}
}

// A connection that its sender gave up long before the exit came is not opened.
func TestFirstPacketOfAGivenUpConnectionStaysHere(t *testing.T) {
	GetMessagePoolAggregateStats()
	for i, way := range firstPacketWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				harness := newFirstPacketHarness(t)
				path := reraceFlow(4, 1, 46421+i)
				firstPacketOffer(harness, path, way.offer)
				harness.sleep(harness.multiClient.settings.SynRetryPublicationMaxSourceSilence)
				first := synRetrySilenceTestPublish(t, harness)
				if got := len(first.syns(path)); got != 0 {
					t.Fatalf("a connection given up long ago was opened with %d packets", got)
				}
			})
		})
	}
}

// The exit comes after the packet has looked for one and before the packet is kept.
func TestFirstPacketMeetsAnExitThatComesMeanwhile(t *testing.T) {
	GetMessagePoolAggregateStats()
	for i, way := range firstPacketWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				harness := newFirstPacketHarness(t)
				path := reraceFlow(4, 1, 46431+i)
				var first *reraceExit
				var kept atomic.Bool
				harness.multiClient.beforeSynPublicationIndexCaptureForTest = func(*multiClientChannelUpdate) {
					if kept.CompareAndSwap(false, true) {
						first = synRetrySilenceTestPublish(t, harness)
						if got := len(first.syns(path)); got != 0 {
							t.Errorf("the packet went out %d times before it was kept", got)
						}
					}
				}
				if firstPacketOffer(harness, path, way.offer) {
					t.Fatal("the first packet was taken without an exit")
				}
				if first == nil {
					t.Fatal("the first packet was not kept")
				}
				if got := len(first.syns(path)); got != 1 {
					t.Fatalf("the exit received the waiting packet %d times, want once", got)
				}
			})
		})
	}
}

// A first packet waits for an exit that can carry it, not for any exit.
func TestFirstPacketWaitsForAnExitThatCarriesIt(t *testing.T) {
	GetMessagePoolAggregateStats()
	for i, way := range firstPacketWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				harness := newFirstPacketHarness(t)
				path := reraceFlow(6, 1, 46441+i)
				firstPacketOffer(harness, path, way.offer)
				v4 := harness.addExit(reraceExitSpec{name: "v4", tier: 0, family: IpFamilyV4Only})
				harness.waitForExits(1)
				harness.settle()
				both := harness.addExit(reraceExitSpec{name: "both", tier: 0})
				harness.waitForExits(2)
				harness.settle()
				if got := len(v4.syns(path)); got != 0 {
					t.Fatalf("an exit without IPv6 received the packet %d times", got)
				}
				if got := len(both.syns(path)); got != 1 {
					t.Fatalf("the exit with IPv6 received the packet %d times, want once", got)
				}
			})
		})
	}
}

// A browser that opens many connections before the first exit: every one goes on with
// it at once, and what the kept packets take is counted and given back.
func TestManyFirstPacketsGoOutWithTheFirstExit(t *testing.T) {
	GetMessagePoolAggregateStats()
	for i, way := range firstPacketWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				budget := NewTransferMemoryBudget(mib(8))
				harness := newFirstPacketHarness(t, func(settings *MultiClientSettings) {
					settings.FlowMemoryBudget = budget
				})
				paths := []*IpPath{}
				keptByteCount := ByteCount(0)
				for j := range 100 {
					path := reraceFlow(4, 1, 47001+200*i+j)
					paths = append(paths, path)
					before := budget.CountedByteCount()
					firstPacketOffer(harness, path, way.offer)
					update := harness.update(path)
					update.stateLock.Lock()
					owner := update.synRetry
					if owner == nil || owner.credit.byteCount <= 0 || budget.CountedByteCount()-before < owner.credit.byteCount {
						t.Error("a kept packet is not counted")
					} else {
						keptByteCount += owner.credit.byteCount
					}
					update.stateLock.Unlock()
				}
				t.Logf("%d kept packets take %d bytes", len(paths), keptByteCount)
				first := synRetrySilenceTestPublish(t, harness)
				for _, path := range paths {
					if got := len(first.syns(path)); got != 1 {
						t.Fatalf("the first exit received a waiting packet %d times, want once", got)
					}
					if _, answered := harness.synAck(path); !answered {
						t.Fatal("a connection had no answer")
					}
					update := harness.update(path)
					update.stateLock.Lock()
					if update.synRetry != nil {
						t.Error("an answered connection still keeps its first packet")
					}
					update.stateLock.Unlock()
				}
			})
		})
	}
}
