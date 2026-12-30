package connect

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A connection that sends after its exit has ended, and before the exit is removed,
// fares as one that does not send: an established quic connection is moved, any other
// one ends, and its source hears of the end once.
func TestConnectionThatSendsAsItsExitEndsIsMoved(t *testing.T) {
	for _, c := range []struct {
		name      string
		exitCount int
		rebind    bool
		tcp       bool
		moved     bool
	}{
		{name: "quic", exitCount: 3, rebind: true, moved: true},
		{name: "quic without another exit", exitCount: 1, rebind: true},
		{name: "quic that is not to be moved", exitCount: 3},
		{name: "tcp", exitCount: 3, rebind: true, tcp: true},
	} {
		for _, sends := range []bool{false, true} {
			name := c.name
			if sends {
				name += ", sends"
			}
			t.Run(name, func(t *testing.T) {
				runMovedRefusalTest(t, func(t *testing.T) {
					f := newMovedRefusalTest(t, 4, c.exitCount, func(settings *MultiClientSettings) {
						settings.QuicRebindOnExitLoss = c.rebind
					})
					if c.tcp {
						f.flow = reraceFlow(4, 0, 40001)
						if _, _, ok := f.connect(f.flow); !ok {
							t.Fatal("premise: the connection did not open")
						}
					} else {
						f.open()
					}
					exit := f.boundTo(f.flow)
					f.takeSlot(exit)
					f.mark()
					exit.Cancel()
					if sends {
						if c.tcp {
							f.send(ipOosTcpPacket(f.flow, tcpFlagAck, []byte("data")))
						} else {
							f.sendDatagram()
						}
						f.settle()
					}
					f.multiClient.removeClient(exit)
					f.settle()

					next := f.boundTo(f.flow)
					if moved := next != nil && next != exit; moved != c.moved {
						t.Errorf("the connection was moved: %v, want %v", moved, c.moved)
					}
					wantEndCount := 1
					if c.moved {
						wantEndCount = 0
					}
					_, endCount := f.appCounts()
					if c.tcp {
						endCount = f.resetCount()
					}
					if endCount != wantEndCount {
						t.Errorf("the source heard of an end %d times, want %d", endCount, wantEndCount)
					}
					if !c.moved {
						return
					}
					f.sendDatagram()
					f.sleep(time.Second)
					if answerCount, _ := f.appCounts(); answerCount == 0 {
						t.Error("the new exit's answer did not reach the source")
					}
				})
			})
		}
	}
}

// The send that finds the exit ended moves the connection and goes with it, whether or
// not the exit is ever removed: one whose slot another client took is not, and that
// client keeps what is recorded under their common id.
func TestConnectionTakesItsPacketToItsNewExit(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 3, nil)
		former := f.open()
		exit := f.boundTo(f.flow)
		successor := &multiClientChannel{args: &multiClientChannelArgs{MultiClientGeneratorClientArgs: MultiClientGeneratorClientArgs{ClientId: exit.ClientId()}}}
		kept := &multiClientChannelUpdate{}
		record := demotionKey{clientId: exit.ClientId()}
		func() {
			f.multiClient.stateLock.Lock()
			defer f.multiClient.stateLock.Unlock()
			f.multiClient.clientUpdates[successor] = map[*multiClientChannelUpdate]bool{kept: true}
		}()
		f.multiClient.demotionObserve(record.clientId, record.class, false, 100)
		f.takeSlot(exit)
		f.mark()
		exit.Cancel()
		f.sendDatagram()
		f.settle()
		next := f.carrier()
		if next == "" || next == former {
			t.Fatalf("the connection is with %q, want another exit than %q", next, former)
		}
		if asked := f.askedCounts(); asked[next] != 1 || len(asked) != 1 {
			t.Errorf("the exits received %v, want the packet once, at %q", asked, next)
		}
		func() {
			f.multiClient.stateLock.Lock()
			defer f.multiClient.stateLock.Unlock()
			if !f.multiClient.clientUpdates[successor][kept] {
				t.Error("the client that took the exit's slot lost its connection")
			}
			if f.multiClient.demotionStates[record] == nil {
				t.Error("the client that took the exit's slot lost its record")
			}
			delete(f.multiClient.clientUpdates, successor)
		}()
		f.sleep(time.Second)
		if answerCount, errorCount := f.appCounts(); answerCount != 1 || errorCount != 0 {
			t.Errorf("the source received %d answers and %d errors, want 1 and 0", answerCount, errorCount)
		}
	})
}

// A send that fails on an exit that has not ended leaves the exit's other connections
// where they are.
func TestAFailedSendLeavesALiveExitItsConnections(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 3, nil)
		other := f.openSite(2)[0]
		exit := f.boundTo(other)
		exit.sendGroupForTest = func(*parsedPacketGroup, time.Duration, bool) (bool, error) {
			return false, errors.New("another failure")
		}
		f.sendDatagram()
		f.settle()
		if f.boundTo(other) != exit {
			t.Error("the other connection left its exit")
		}
	})
}

// The window removes the exit while its connections send.
func TestConnectionsSendWhileTheirExitIsRemoved(t *testing.T) {
	for range 20 {
		runMovedRefusalTest(t, func(t *testing.T) {
			f := newMovedRefusalTest(t, 4, 3, nil)
			flows := f.openSite(4)
			exit := f.boundTo(flows[0])
			f.takeSlot(exit)
			f.mark()
			exit.Cancel()
			var group sync.WaitGroup
			for _, flow := range flows {
				group.Go(func() {
					f.multiClient.SendPacket(f.source, protocol.ProvideMode_Network, ipOosUdpPacket(flow, []byte("datagram")), reraceSendTimeout)
				})
			}
			group.Go(func() { f.multiClient.removeClient(exit) })
			group.Wait()
			f.settle()
			for index, flow := range flows {
				f.flow = flow
				if next := f.boundTo(flow); next == nil || next == exit {
					t.Errorf("connection %d has no other exit", index)
				}
				if _, errorCount := f.appCounts(); errorCount != 0 {
					t.Errorf("connection %d: the source heard of an end %d times, want none", index, errorCount)
				}
			}
		})
	}
}

// Takes the exit's slot from it, as another client under its client id does. Its
// window then does not remove the exit, however soon it looks for ended ones, and the
// test says when the exit is removed.
func (self *movedRefusalTest) takeSlot(exit *multiClientChannel) {
	self.t.Helper()
	taken := false
	for _, window := range self.multiClient.windows {
		func() {
			window.stateLock.Lock()
			defer window.stateLock.Unlock()
			if window.clients[exit.ClientId()] == exit {
				delete(window.clients, exit.ClientId())
				taken = true
			}
		}()
	}
	if !taken {
		self.t.Fatal("premise: no window has the exit")
	}
}

// Opens count connections of one site, which are all with one exit. The last one is
// the test's connection then.
func (self *movedRefusalTest) openSite(count int) (flows []*IpPath) {
	self.t.Helper()
	first := self.open()
	// a site shares its exit once the exit is found healthy, seconds after its
	// first packets
	for range 5 {
		self.sleep(time.Second)
		self.sendDatagram()
	}
	flows = append(flows, self.flow)
	for index := 1; index < count; index += 1 {
		self.flow = reraceUdpFlow(4, 0, 40001+index)
		if carrier := self.open(); carrier != first {
			self.t.Fatalf("premise: the site's connections are with %s and %s", first, carrier)
		}
		flows = append(flows, self.flow)
	}
	return flows
}

// How many resets the app has received since the mark.
func (self *movedRefusalTest) resetCount() (count int) {
	for _, packet := range self.delivered(self.flow) {
		if !packet.at.Before(self.markTime) && packet.packet[Ipv4HeaderSizeWithoutExtensions+13]&tcpFlagRst != 0 {
			count += 1
		}
	}
	return count
}
