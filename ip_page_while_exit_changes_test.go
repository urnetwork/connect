package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// A device with one exit "a", which answers as told.
func newUnansweredHarness(t *testing.T, answer reraceAnswer, configure ...func(settings *MultiClientSettings)) *reraceHarness {
	t.Helper()
	harness := newFirstPacketHarness(t, configure...)
	harness.addExit(reraceExitSpec{name: "a", tier: 0, answer: reraceAlways(answer)})
	harness.waitForExits(1)
	return harness
}

// The named exit goes.
func (self *reraceHarness) endExit(name string) {
	self.t.Helper()
	exit := self.exit(name)
	client := self.channel(name)
	self.generator.mutex.Lock()
	for i, listed := range self.generator.exits {
		if listed == exit {
			self.generator.exits = append(self.generator.exits[:i:i], self.generator.exits[i+1:]...)
			break
		}
	}
	self.generator.mutex.Unlock()
	client.Cancel()
	self.multiClient.removeClient(client)
	self.settle()
}

// A page that is opened while the exit changes loads as soon as the next exit is there.
func TestPageOpenedWhileTheExitChangesLoadsWithTheNextExit(t *testing.T) {
	GetMessagePoolAggregateStats()
	for i, way := range firstPacketWays {
		for j, repeats := range []bool{false, true} {
			name := way.name
			if repeats {
				name += ", repeated while there is no exit"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					harness := newUnansweredHarness(t, reraceSilent)
					path := reraceFlow(4, 1, 46501+10*i+j)
					if !firstPacketOffer(harness, path, way.offer) {
						t.Fatal("the exit did not take the first packet")
					}
					if got := len(harness.exit("a").syns(path)); got != 1 {
						t.Fatalf("the exit received the first packet %d times, want once", got)
					}
					harness.endExit("a")
					if repeats {
						harness.sleep(time.Second)
						firstPacketOffer(harness, path, way.offer)
					}
					harness.sleep(100 * time.Millisecond)
					next := synRetrySilenceTestPublish(t, harness)
					if got := len(next.syns(path)); got != 1 {
						t.Fatalf("the next exit received the first packet %d times, want once", got)
					}
					if _, answered := harness.synAck(path); !answered {
						t.Fatal("the connection had no answer")
					}
					harness.sleep(10 * time.Second)
					if got := len(next.syns(path)); got != 1 {
						t.Fatalf("the packet went out %d times, want once", got)
					}
				})
			})
		}
	}
}

// A connection that was open already ends with its exit, and the app hears so.
func TestOpenConnectionEndsWithItsExit(t *testing.T) {
	GetMessagePoolAggregateStats()
	for i, way := range firstPacketWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				harness := newUnansweredHarness(t, reraceAccept)
				path := reraceFlow(4, 1, 46531+i)
				firstPacketOffer(harness, path, way.offer)
				if _, answered := harness.synAck(path); !answered {
					t.Fatal("the connection had no answer")
				}
				harness.endExit("a")
				resetCount := 0
				for _, packet := range harness.delivered(path) {
					if parsed, err := ParseIpPath(packet.packet); err == nil && parsed.Rst {
						resetCount += 1
					}
				}
				if resetCount != 1 {
					t.Errorf("the app was told %d times that the connection ended, want once", resetCount)
				}
				next := synRetrySilenceTestPublish(t, harness)
				harness.sleep(10 * time.Second)
				if got := len(next.received(path)); got != 0 {
					t.Errorf("the next exit received %d packets of the ended connection", got)
				}
			})
		})
	}
}

// A page over IPv6 loads with the next exit that has IPv6.
func TestPageWaitsForAnExitThatCanLoadIt(t *testing.T) {
	GetMessagePoolAggregateStats()
	for i, way := range firstPacketWays {
		t.Run(way.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				harness := newUnansweredHarness(t, reraceSilent)
				path := reraceFlow(6, 1, 46541+i)
				firstPacketOffer(harness, path, way.offer)
				harness.endExit("a")
				v4 := harness.addExit(reraceExitSpec{name: "v4", tier: 0, family: IpFamilyV4Only})
				harness.waitForExits(1)
				harness.settle()
				both := harness.addExit(reraceExitSpec{name: "both", tier: 0})
				harness.waitForExits(2)
				harness.settle()
				if got := len(v4.syns(path)); got != 0 {
					t.Errorf("an exit without IPv6 received the packet %d times", got)
				}
				if got := len(both.syns(path)); got != 1 {
					t.Errorf("the exit with IPv6 received the packet %d times, want once", got)
				}
			})
		})
	}
}

// A page with many connections loads with the next exit too. It takes no more memory
// while the exit changes, and all of it is back once its connections have ended.
func TestPageWithManyConnectionsLoadsWithTheNextExit(t *testing.T) {
	GetMessagePoolAggregateStats()
	for i, comes := range []bool{true, false} {
		t.Run(map[bool]string{true: "an exit comes", false: "no exit comes"}[comes], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				budget := NewTransferMemoryBudget(mib(8))
				harness := newUnansweredHarness(t, reraceSilent, func(settings *MultiClientSettings) {
					settings.FlowMemoryBudget = budget
					// the window's list of its failed tries counts there too, as long as
					// the window is open
					settings.WindowFailureClassMaxCount = 0
				})
				before := budget.CountedByteCount()
				paths := []*IpPath{}
				for j := range 60 {
					path := reraceFlow(4, 1, 48001+200*i+j)
					paths = append(paths, path)
					firstPacketOffer(harness, path, firstPacketWays[0].offer)
				}
				open := budget.CountedByteCount()
				harness.endExit("a")
				waiting := budget.CountedByteCount()
				keptByteCount := ByteCount(0)
				for _, path := range paths {
					update := harness.update(path)
					update.stateLock.Lock()
					if owner := update.synRetry; owner == nil || owner.credit.byteCount <= 0 {
						t.Error("a waiting packet is not counted")
					} else {
						keptByteCount += owner.credit.byteCount
					}
					update.stateLock.Unlock()
				}
				t.Logf("60 connections count %d bytes open, %d waiting, %d of them for the packets", open-before, waiting-before, keptByteCount)
				if open < waiting {
					t.Errorf("the waiting connections count %d bytes more than the open ones", waiting-open)
				}
				if comes {
					next := synRetrySilenceTestPublish(t, harness)
					harness.sleep(time.Second)
					for _, path := range paths {
						if got := len(next.syns(path)); got != 1 {
							t.Fatalf("the next exit received a waiting packet %d times, want once", got)
						}
						if _, answered := harness.synAck(path); !answered {
							t.Fatal("a connection had no answer")
						}
						if harness.update(path).synRetry != nil {
							t.Error("an answered connection still keeps its first packet")
						}
					}
				}
				start := time.Now()
				for before < budget.CountedByteCount() && time.Since(start) < time.Hour {
					harness.sleep(time.Second)
				}
				t.Logf("everything given back after %s", time.Since(start))
				if after := budget.CountedByteCount(); before < after {
					t.Errorf("%d bytes are still counted an hour after the connections ended", after-before)
				}
			})
		})
	}
}

// The memory of a page that is opened while the exit changes is back afterwards, whether
// the page loads or not.
func TestMemoryIsBackAfterTheExitChanged(t *testing.T) {
	for i, end := range []struct {
		name string
		end  func(harness *reraceHarness, path *IpPath)
	}{
		{name: "the next exit answers", end: func(harness *reraceHarness, path *IpPath) {
			next := synRetrySilenceTestPublish(harness.t, harness)
			if _, answered := harness.synAck(path); !answered || len(next.syns(path)) != 1 {
				harness.t.Error("the connection did not go on with the next exit once")
			}
		}},
		{name: "no exit comes in time", end: func(harness *reraceHarness, path *IpPath) {
			for start := time.Now(); harness.update(path) != nil && time.Since(start) < time.Hour; {
				harness.sleep(time.Second)
			}
		}},
		{name: "the app ends the connection", end: func(harness *reraceHarness, path *IpPath) {
			harness.send(reraceTcpPacket(path, tcpFlagRst, path.SequenceNumber+1, 0, nil))
		}},
		{name: "the app opens another connection from the same port", end: func(harness *reraceHarness, path *IpPath) {
			harness.send(reraceTcpPacket(path, tcpFlagSyn, path.SequenceNumber+100000, 0, nil))
		}},
		{name: "the window closes", end: func(harness *reraceHarness, path *IpPath) {
			if err := harness.multiClient.CloseAndWait(context.Background()); err != nil {
				harness.t.Error(err)
			}
		}},
	} {
		t.Run(end.name, func(t *testing.T) {
			GetMessagePoolAggregateStats()
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				budget := NewTransferMemoryBudget(mib(8))
				harness := newUnansweredHarness(t, reraceSilent, func(settings *MultiClientSettings) {
					settings.FlowMemoryBudget = budget
				})
				path := reraceFlow(4, 1, 46551+i)
				start := time.Now()
				firstPacketOffer(harness, path, firstPacketWays[0].offer)
				update := harness.update(path)
				owner := synRetryControlOwner(t, update)
				harness.endExit("a")
				if synRetryControlOwner(t, update) != owner {
					t.Fatal("the packet does not wait for the next exit")
				}
				kept := owner.credit
				end.end(harness, path)
				harness.settle()
				synRetryControlReleased(t, owner)
				if !kept.released.Load() {
					t.Error("what was counted for the packet was not given back")
				}
				t.Logf("given back %s after the app opened the connection", time.Since(start))
				if end.name == "the app ends the connection" || end.name == "no exit comes in time" {
					if next := synRetrySilenceTestPublish(t, harness); len(next.received(path)) != 0 {
						t.Error("the next exit received a packet of a connection that has ended")
					}
				}
			})
		})
	}
}
