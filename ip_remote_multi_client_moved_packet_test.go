package connect

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"
)

// The payloads of the connection's packets that each exit has received since the mark.
func (self *movedRefusalTest) askedPayloads() map[string][]string {
	payloads := map[string][]string{}
	for _, exit := range self.generator.exitList() {
		for _, packet := range exit.received(self.flow) {
			if !packet.at.Before(self.markTime) {
				payloads[exit.name] = append(payloads[exit.name], string(packet.payload))
			}
		}
	}
	return payloads
}

func (self *movedRefusalTest) sendPayload(payload string) bool {
	return self.send(ipOosUdpPacket(self.flow, []byte(payload)))
}

// The app sends once after its connection's exit went away. Each exit that refuses the
// connection hands that packet to the next, and the one that takes it answers, with
// no other packet of the app.
func TestMovedConnectionTakesItsPacketToTheNextExit(t *testing.T) {
	for _, version := range []int{4, 6} {
		for refuserCount := range movedFlowMaxRefusals + 1 {
			t.Run(fmt.Sprintf("v%d/%d refuse", version, refuserCount), func(t *testing.T) {
				runMovedRefusalTest(t, func(t *testing.T) {
					f := newMovedRefusalTest(t, version, 5, nil)
					f.open()
					f.loseExit()
					f.exits.refuseNext(refuserCount)
					f.mark()
					f.sendPayload("packet")
					f.sleep(time.Second)

					asked := f.askedPayloads()
					want := min(refuserCount+1, movedFlowMaxRefusals)
					if len(asked) != want {
						t.Errorf("%d exits received a packet, want %d: %v", len(asked), want, asked)
					}
					for name, payloads := range asked {
						if !slices.Equal(payloads, []string{"packet"}) {
							t.Errorf("exit %s received %q, want the packet once", name, payloads)
						}
					}
					wantAnswerCount, wantErrorCount := 1, 0
					if refuserCount == movedFlowMaxRefusals {
						wantAnswerCount, wantErrorCount = 0, 1
					}
					if answerCount, errorCount := f.appCounts(); answerCount != wantAnswerCount || errorCount != wantErrorCount {
						t.Errorf("the app received %d answers and %d errors, want %d and %d", answerCount, errorCount, wantAnswerCount, wantErrorCount)
					}
					if held := f.multiClient.movedPacketsByteCount.Load(); held != 0 {
						t.Errorf("%d bytes are still kept", held)
					}
				})
			})
		}
	}
}

// The next exit gets the app's latest packet alone, and once, although every packet of
// a burst is refused.
func TestMovedConnectionTakesItsLatestPacketAlone(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 5, nil)
		f.open()
		refuser := f.loseExit()
		f.exits.setSilent(true)
		f.mark()
		for _, payload := range []string{"one", "two", "three"} {
			f.sendPayload(payload)
		}
		f.settle()
		if asked := f.askedPayloads(); len(asked) != 1 || len(asked[refuser]) != 3 {
			t.Fatalf("premise: the exits received %v, want three packets at %q", asked, refuser)
		}
		f.exits.setSilent(false)
		for range 3 {
			f.inject(refuser, reraceProviderSignal(t, f.flow))
		}
		f.sleep(time.Second)
		asked := f.askedPayloads()
		delete(asked, refuser)
		if payloads := slices.Concat(slices.Collect(maps.Values(asked))...); !slices.Equal(payloads, []string{"three"}) {
			t.Errorf("the other exits received %q, want the latest packet once", payloads)
		}
	})
}

// No copy is kept of a connection that was never moved, that its exit has answered,
// or that is pinned and ends at its first refusal, nor past the limit, and none is
// left when a connection or the client ends.
func TestMovedConnectionKeepsAPacketOnlyWhileItWaits(t *testing.T) {
	for _, c := range []struct {
		name  string
		moved bool
		// what comes between the move and the count
		step func(f *movedRefusalTest)
		kept bool
	}{
		{name: "never moved", step: func(f *movedRefusalTest) { f.sendDatagram() }},
		{name: "waits", moved: true, step: func(f *movedRefusalTest) { f.sendDatagram() }, kept: true},
		{name: "has sent nothing", moved: true, step: func(f *movedRefusalTest) {}},
		{name: "pinned", moved: true, step: func(f *movedRefusalTest) {
			update := f.update(f.flow)
			f.multiClient.stateLock.Lock()
			update.pinned, update.pinAppId = true, "app"
			f.multiClient.stateLock.Unlock()
			f.sendDatagram()
		}},
		{name: "past the limit", moved: true, step: func(f *movedRefusalTest) {
			f.multiClient.movedPacketsByteCount.Add(int64(movedPacketsMaxByteCount))
			f.sendDatagram()
			f.multiClient.movedPacketsByteCount.Add(-int64(movedPacketsMaxByteCount))
		}},
		{name: "answered", moved: true, step: func(f *movedRefusalTest) {
			f.sendDatagram()
			f.exits.setSilent(false)
			f.sendDatagram()
			f.sleep(time.Second)
		}},
		{name: "its exit goes away again", moved: true, step: func(f *movedRefusalTest) {
			f.sendDatagram()
			f.removeExitOf(f.flow)
		}},
		{name: "a send fails", moved: true, step: func(f *movedRefusalTest) {
			f.sendDatagram()
			f.boundTo(f.flow).sendGroupForTest = func(*parsedPacketGroup, time.Duration, bool) (bool, error) {
				return false, errors.New("another failure")
			}
			f.sendDatagram()
		}},
		{name: "every exit goes away", moved: true, step: func(f *movedRefusalTest) {
			f.sendDatagram()
			for _, exit := range f.liveChannels() {
				exit.Cancel()
			}
			// the window lets go of an exit that has ended by itself
			f.settle()
			if f.boundTo(f.flow) != nil {
				f.t.Fatal("premise: an exit still has the connection")
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			runMovedRefusalTest(t, func(t *testing.T) {
				f := newMovedRefusalTest(t, 4, 3, nil)
				f.open()
				if c.moved {
					f.loseExit()
				}
				f.exits.setSilent(true)
				c.step(f)
				f.settle()
				if held := f.multiClient.movedPacketsByteCount.Load(); (0 < held) != c.kept {
					t.Errorf("%d bytes are kept, want any: %v", held, c.kept)
				}
				f.multiClient.Close()
				f.settle()
				if held := f.multiClient.movedPacketsByteCount.Load(); held != 0 {
					t.Errorf("%d bytes are kept after the end", held)
				}
			})
		})
	}
}

// The packet that the next exit gets is not the app's: it opens no destination in the
// exit's window, and the exit is not held to an answer for it. That the exit has
// acknowledged it counts as delivered, like a probe's.
func TestMovedConnectionsPacketIsNoPacketOfTheApp(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 5, nil)
		f.open()
		// until the other exits' windows have forgotten the race that opened it
		for range 5 {
			f.sleep(10 * time.Second)
			f.sendDatagram()
		}
		refuser := f.loseExit()
		f.exits.setSilent(true)
		f.sendPayload("one")
		f.settle()
		counts := func(exit *multiClientChannel) [3]int {
			stats, err := exit.WindowStats()
			if err != nil {
				t.Fatal(err)
			}
			return [3]int{stats.sendNackCount, stats.sendDestinationCount, stats.sendAckCount}
		}
		before := map[*multiClientChannel][3]int{}
		for _, exit := range f.liveChannels() {
			before[exit] = counts(exit)
		}
		f.inject(refuser, reraceProviderSignal(t, f.flow))
		next := f.boundTo(f.flow)
		if next == nil || f.carrier() == refuser {
			t.Fatal("premise: the connection was not moved")
		}
		if payloads := f.askedPayloads()[f.carrier()]; !slices.Contains(payloads, "one") {
			t.Fatalf("premise: the next exit received %q, want the packet", payloads)
		}
		want := before[next]
		if want[1] != 0 {
			t.Fatal("premise: the next exit's window knows the destination already")
		}
		want[2] += 1
		if after := counts(next); after != want {
			t.Errorf("the exit's window counts %v unanswered packets, destinations and delivered packets, want %v", after, want)
		}
	})
}
