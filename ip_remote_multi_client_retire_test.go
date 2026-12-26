// RetireProvider takes a provider out of the connection without cutting what
// runs over it (ip_remote_multi_client_retire.go). The tests run a real multi
// client over in-process providers in a synctest bubble: a 5 exit quality
// window and one spare provider (newWindowStatsTestHarness), or an app window
// over a slow mobile link (cellular_test.go).
package connect

import (
	"fmt"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// An app connection that sends one segment at a time.
type retireTestConnection struct {
	h      *reraceHarness
	path   *IpPath
	offset uint32
}

// Sends one segment and requires its echo, over the client it is bound to.
func (self *retireTestConnection) exchange(t *testing.T, payload []byte, bound time.Duration) {
	t.Helper()
	echoCount := linkOutageTestEchoCount(self.h, self.path)
	if !self.h.send(reraceSegment(self.path, self.offset, payload)) {
		t.Fatalf("segment %d was refused", self.offset)
	}
	self.offset += uint32(len(payload))
	deadline := time.Now().Add(bound)
	for linkOutageTestEchoCount(self.h, self.path) == echoCount {
		if !time.Now().Before(deadline) {
			t.Fatalf("no echo of the segment at %d within %s", self.offset, bound)
		}
		self.h.sleep(10 * time.Millisecond)
	}
	if exitStallResetDelivered(self.h, self.path) {
		t.Fatal("the connection was reset")
	}
}

func retireTestProviderInstalled(window *multiClientWindow, destination MultiHopId) bool {
	return slices.ContainsFunc(window.unorderedClients(), func(client *multiClientChannel) bool {
		return client.Destination() == destination && !client.IsDone()
	})
}

func retireTestExit(h *reraceHarness, client *multiClientChannel) *ExitInfo {
	for _, exit := range h.multiClient.Exits() {
		if exit.ClientId == client.ClientId() {
			return exit
		}
	}
	return nil
}

// A strict window at its hard max, as a phone's: a retired provider keeps the
// connection it has for as long as it carries data, takes no new one, and once
// the connection ended hands its slot to a replacement. The window never holds
// more exits than its hard max, nor fewer.
func TestRetiredProviderKeepsItsConnection(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		h, _, stats := newWindowStatsTestHarness(t, func(settings *MultiClientSettings) {
			settings.TcpSequenceIdleTimeout = time.Minute
		})
		window := h.multiClient.windows[WindowTypeQuality]
		path, retiring := bindStrictHandoverTestFlow(t, h, 0)
		connection := &retireTestConnection{h: h, path: path}

		if !h.multiClient.RetireProvider(retiring.Destination().Tail()) {
			t.Fatal("the provider did not retire")
		}
		if exit := retireTestExit(h, retiring); exit == nil || !exit.Retiring || !exit.Warning {
			t.Fatalf("the exit reads %+v", exit)
		}
		for i := range 3 * 60 {
			connection.exchange(t, []byte("download"), time.Second)
			h.sleep(time.Second)
			if h.boundTo(path) != retiring {
				t.Fatalf("the connection left its exit after %d s", i)
			}
			if installedCount, selectableCount := strictHandoverTestCounts(window); installedCount != 5 || 4 < selectableCount {
				t.Fatalf("%d exits, %d for new connections", installedCount, selectableCount)
			}
			if i < 12 {
				if _, client := bindStrictHandoverTestFlow(t, h, 1+i); client == retiring {
					t.Fatal("a new connection took the retiring exit")
				}
			}
		}
		AssertEqual(t, windowStatsCandidateTotal(stats, windowCandidateAdmittedHandover), uint64(0))
		AssertEqual(t, stats.warnings[windowStatsWindowQuality][windowWarningRetire].Load(), uint64(1))

		// silent from here: the idle timeout ends the connection
		deadline := time.Now().Add(3 * time.Minute)
		for strictHandoverTestInstalled(window, retiring) {
			if deadline.Before(time.Now()) {
				t.Fatal("the exit stayed after its connection ended")
			}
			if installedCount, _ := strictHandoverTestCounts(window); installedCount != 5 {
				t.Fatalf("%d exits", installedCount)
			}
			h.sleep(time.Second)
		}
		h.sleep(time.Second)
		installedCount, selectableCount := strictHandoverTestCounts(window)
		AssertEqual(t, installedCount, 5)
		AssertEqual(t, selectableCount, 5)
		AssertEqual(t, windowStatsCandidateTotal(stats, windowCandidateAdmittedHandover), uint64(1))
		if retireTestProviderInstalled(window, retiring.Destination()) {
			t.Fatal("the provider is back")
		}
		if lines := h.log.linesWith("event=retire"); len(lines) != 2 {
			t.Fatalf("logged %v", lines)
		}
	})
}

// A retired exit takes no new connection from the call on, also before the
// resize pass that warns it: none of the site it has a connection to, which
// would follow that one, and none that opens a connection of its own again.
func TestRetiredProviderTakesNoConnectionBeforeTheNextPass(t *testing.T) {
	for _, retired := range []bool{false, true} {
		GetMessagePoolAggregateStats()
		synctest.Test(t, func(t *testing.T) {
			h := newReraceHarness(t, []reraceExitSpec{
				{name: "retiring", tier: 0},
				{name: "other", tier: 3},
			}, exitStallWindowSettings(2, nil))
			retiring := h.channel("retiring")
			want := retiring
			first := exitStallFlow(1, 47001, 443)
			if _, _, ok := h.connect(first); !ok || h.boundTo(first) != retiring {
				t.Fatal("the first connection is not on the best-ranked exit")
			}
			if retired {
				// as RetireProvider marks it while a pass is still busy
				retiring.retire(time.Now())
				want = h.channel("other")
			}
			sameSite := exitStallFlow(1, 47002, 443)
			newSite := exitStallFlow(3, 47003, 993)
			opened := *first
			opened.SequenceNumber += 1 << 20
			for _, path := range []*IpPath{sameSite, newSite, &opened} {
				h.syn(path)
				if bound := h.boundTo(path); bound != want {
					t.Errorf("retired %t: the connection from port %d to port %d is on %s", retired, path.SourcePort, path.DestinationPort, exitStallName(h, bound))
				}
			}
		})
	}
}

// Every reader that keeps new flows or a window's standing off a warned exit
// treats a retired one alike.
func TestRetiredClientReadsAsWarned(t *testing.T) {
	client := bindFlowTestChannel(bindFlowTestParent())
	attempt := &serviceRefreshBlockedAttempt{victim: client}
	if client.isWarning() || client.affinityDonorEligible(true, 0) != donorEligible ||
		!client.holdsWindowForCooloff() || client.serviceRefreshCandidateWarning(attempt) {
		t.Fatal("a healthy client reads as warned")
	}
	if !client.retire(time.Now()) || client.retire(time.Now()) {
		t.Fatal("the client did not retire once")
	}
	if !client.isWarning() || client.affinityDonorEligible(true, 0) != donorRefused ||
		client.holdsWindowForCooloff() || !client.serviceRefreshCandidateWarning(attempt) {
		t.Fatal("a retired client takes new flows")
	}
}

// A window whose hard max is not strict, as a computer's: the replacement joins
// at once, while the connection goes on, and the exit leaves once that ended.
func TestRetiredProviderIsReplacedAtOnceWhereThereIsRoom(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		h, _, stats := newWindowStatsTestHarness(t, func(settings *MultiClientSettings) {
			settings.StrictWindowSizeHardMax = false
			settings.TcpSequenceIdleTimeout = time.Minute
		})
		window := h.multiClient.windows[WindowTypeQuality]
		path, retiring := bindStrictHandoverTestFlow(t, h, 0)
		connection := &retireTestConnection{h: h, path: path}

		h.multiClient.RetireProvider(retiring.Destination().Tail())
		h.sleep(5 * time.Second)
		installedCount, selectableCount := strictHandoverTestCounts(window)
		AssertEqual(t, installedCount, 6)
		AssertEqual(t, selectableCount, 5)
		for range 60 {
			connection.exchange(t, []byte("download"), time.Second)
			h.sleep(time.Second)
		}
		if h.boundTo(path) != retiring {
			t.Fatal("the connection left its exit")
		}

		h.sleep(3 * time.Minute)
		installedCount, selectableCount = strictHandoverTestCounts(window)
		AssertEqual(t, installedCount, 5)
		AssertEqual(t, selectableCount, 5)
		AssertEqual(t, stats.removals[windowStatsWindowQuality][windowRemovalRetired].Load(), uint64(1))
		if strictHandoverTestInstalled(window, retiring) {
			t.Fatal("the exit stayed after its connection ended")
		}
	})
}

// An exit with no connection leaves within the stats window and a pass, also
// one that never carried anything, and where the platform turned the slot
// handover off.
func TestRetiredProviderWithoutAConnectionLeaves(t *testing.T) {
	for _, handover := range []bool{true, false} {
		GetMessagePoolAggregateStats()
		synctest.Test(t, func(t *testing.T) {
			h, _, _ := newWindowStatsTestHarness(t, func(settings *MultiClientSettings) {
				settings.StrictWindowHandover = handover
			})
			window := h.multiClient.windows[WindowTypeQuality]
			retiring := h.liveChannels()[0]
			h.multiClient.RetireProvider(retiring.Destination().Tail())
			h.sleep(90 * time.Second)
			if strictHandoverTestInstalled(window, retiring) {
				t.Fatalf("handover %t: the exit stayed", handover)
			}
			installedCount, selectableCount := strictHandoverTestCounts(window)
			AssertEqual(t, installedCount, 5)
			AssertEqual(t, selectableCount, 5)
		})
	}
}

// An open connection that says nothing holds the exit as long as it holds one
// past its lifetime, and no longer. A transfer that runs is never cut.
func TestRetiredProviderHeldByASilentConnectionLeavesAtTheDeadline(t *testing.T) {
	for _, silent := range []bool{true, false} {
		GetMessagePoolAggregateStats()
		synctest.Test(t, func(t *testing.T) {
			h, _, _ := newWindowStatsTestHarness(t, func(settings *MultiClientSettings) {
				settings.MaxClientLifetime = 5 * time.Minute
				settings.TcpSequenceIdleTimeout = 5 * time.Hour
			})
			window := h.multiClient.windows[WindowTypeQuality]
			path, retiring := bindStrictHandoverTestFlow(t, h, 0)
			connection := &retireTestConnection{h: h, path: path}
			block := make([]byte, 1000)
			h.multiClient.RetireProvider(retiring.Destination().Tail())
			for h.sleep(10 * time.Second); time.Since(retiring.createTime) < 9*time.Minute; h.sleep(10 * time.Second) {
				if !silent {
					connection.exchange(t, block, time.Second)
				}
				if !strictHandoverTestInstalled(window, retiring) {
					t.Fatalf("silent %t: the exit left %s after it joined", silent, time.Since(retiring.createTime))
				}
			}
			// a transfer is what carries something nearly every second: the
			// stats read a rate from the seconds with traffic but the last two
			for range 4 * 60 {
				if !silent {
					connection.exchange(t, block, time.Second)
				}
				h.sleep(time.Second)
			}
			if installed := strictHandoverTestInstalled(window, retiring); installed == silent {
				t.Fatalf("silent %t: installed %t past the deadline", silent, installed)
			}
		})
	}
}

// A connection that is still being opened keeps the exit, and is served by it.
func TestRetiredProviderKeepsAConnectionBeingOpened(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		h, _, _ := newWindowStatsTestHarness(t)
		window := h.multiClient.windows[WindowTypeQuality]
		path := unboundFlowTcpPath(52990)
		path.DestinationIp = net.IPv4(203, 0, 113, 99).To4()
		for _, exit := range h.generator.exitList() {
			exit.answer = reraceAlways(reraceSilent)
		}
		h.syn(path)
		// every exit that was asked is retired before it answers
		retiring := []*multiClientChannel{}
		for _, client := range h.liveChannels() {
			client.stateLock.Lock()
			asked := 0 < client.packetStats.sendSynCount
			client.stateLock.Unlock()
			if asked {
				retiring = append(retiring, client)
				h.multiClient.RetireProvider(client.Destination().Tail())
			}
		}
		if len(retiring) == 0 {
			t.Fatal("no exit was asked")
		}
		h.sleep(10 * time.Second)
		for _, client := range retiring {
			if !strictHandoverTestInstalled(window, client) || client.IsDone() {
				t.Fatal("the exit left with the connection being opened")
			}
		}
	})
}

// While every other exit has failed, a retiring one serves the connection it
// has and new ones too.
func TestRetiredProviderServesWhenEveryOtherExitFails(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		h, generator, _ := newWindowStatsTestHarness(t)
		window := h.multiClient.windows[WindowTypeQuality]
		path, retiring := bindStrictHandoverTestFlow(t, h, 0)
		connection := &retireTestConnection{h: h, path: path}
		// no provider to find from here
		generator.mutex.Lock()
		generator.resultOverrideForTest = map[MultiHopId]DestinationStats{}
		generator.mutex.Unlock()

		h.multiClient.RetireProvider(retiring.Destination().Tail())
		for _, client := range window.unorderedClients() {
			if client != retiring {
				client.Cancel()
			}
		}
		h.sleep(5 * time.Second)
		if _, selectableCount := strictHandoverTestCounts(window); selectableCount != 0 {
			t.Fatalf("%d exits for new connections", selectableCount)
		}
		connection.exchange(t, []byte("still served"), time.Second)
		if _, client := bindStrictHandoverTestFlow(t, h, 1); client != retiring {
			t.Fatal("the new connection is on no exit of the window")
		}
	})
}

// A provider that retires can still be removed at once, as after a tap; one
// that is not in the window, or a chosen one, does not retire.
func TestRetireProviderBesideRemoveProvider(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		h, _, _ := newWindowStatsTestHarness(t)
		window := h.multiClient.windows[WindowTypeQuality]
		if h.multiClient.RetireProvider(NewId()) {
			t.Fatal("retired a provider that is not in the window")
		}
		_, retiring := bindStrictHandoverTestFlow(t, h, 0)
		providerClientId := retiring.Destination().Tail()
		if !h.multiClient.RetireProvider(providerClientId) || !h.multiClient.RetireProvider(providerClientId) {
			t.Fatal("the provider did not retire")
		}
		if !h.multiClient.RemoveProvider(providerClientId) {
			t.Fatal("the retiring provider was not removed")
		}
		h.sleep(time.Second)
		if strictHandoverTestInstalled(window, retiring) {
			t.Fatal("the removed provider stayed")
		}
	})

	fixed := &RemoteUserNatMultiClient{generator: &dataProbeSizedGenerator{size: 1, fixed: true}}
	if fixed.RetireProvider(NewId()) {
		t.Fatal("retired a provider the person chose")
	}
}

// The first minutes of a connection over a slow mobile link, with a download,
// a call and a chat that says something now and then on the exit that goes.
// Removed, all three are cut. Retired, all three go on, and the exit stays for
// the chat alone.
func TestCellularRetiredProviderCutsNothing(t *testing.T) {
	for _, profile := range cellularProfiles() {
		for _, seed := range cellularSeeds {
			run := func(remove bool) (cutCount int) {
				GetMessagePoolAggregateStats()
				synctest.Test(t, func(t *testing.T) {
					h, _ := newCellularWindowHarness(t, profile, seed, cellularThreeExits(), cellularAppWindowSettings(3))
					name := fmt.Sprintf("%s, seed %d", profile.name, seed)
					// what an app waits for before it gives up, as every link here
					// loses packets
					bound := 30 * time.Second
					// three of one exit; on the worst links a connect can fail, or
					// go elsewhere
					var a *multiClientChannel
					connections := []*retireTestConnection{}
					exitConnections := map[*multiClientChannel][]*retireTestConnection{}
					for i := 0; len(connections) < 3; i += 1 {
						if i == 12 {
							t.Fatalf("%s: no exit took three of %d connections", name, i)
						}
						path := exitStallFlow(1+i, 46001+i, 443)
						if _, _, ok := h.connect(path); !ok {
							continue
						}
						a = h.boundTo(path)
						exitConnections[a] = append(exitConnections[a], &retireTestConnection{h: h, path: path})
						connections = exitConnections[a]
					}
					download, call, chat := connections[0], connections[1], connections[2]
					providerClientId := a.Destination().Tail()
					if remove {
						h.multiClient.RemoveProvider(providerClientId)
						h.sleep(cellularExchangeBound(profile))
						for _, connection := range connections {
							if exitStallResetDelivered(h, connection.path) || h.boundTo(connection.path) != a {
								cutCount += 1
							}
						}
						return
					}
					h.multiClient.RetireProvider(providerClientId)
					block := make([]byte, 1000)
					for i := range 30 {
						download.exchange(t, block, bound)
						call.exchange(t, block[:160], bound)
						if i%10 == 9 {
							chat.exchange(t, []byte("hello"), bound)
						}
					}
					h.sleep(20 * time.Second)
					chat.exchange(t, []byte("still there"), bound)
					if h.boundTo(chat.path) != a || a.IsDone() {
						t.Fatalf("%s: the exit left with the chat open", name)
					}
					connected := false
					for i := 0; i < 3 && !connected; i += 1 {
						path := exitStallFlow(20+i, 46099+i, 443)
						_, _, connected = h.connect(path)
						if connected && h.boundTo(path) == a {
							t.Fatalf("%s: a new connection took the retiring exit", name)
						}
					}
					if !connected {
						t.Fatalf("%s: no new connection opened", name)
					}
				})
				return
			}
			if cutCount := run(true); cutCount != 3 {
				t.Fatalf("%s, seed %d: the removal cut %d of 3 connections", profile.name, seed, cutCount)
			}
			run(false)
		}
	}
}
