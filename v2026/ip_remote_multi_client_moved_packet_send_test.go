package connect

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A connection waits for the answer of the exit it was moved to, which keeps its
// latest packet, and that exit ends as the connection sends its next one. The next
// exit gets that packet once. When it refuses the connection, the packet goes on with
// it, and the exit after it gets it once as well.
func TestMovedConnectionThatSendsAsItsNewExitEndsTakesItsPacketOnce(t *testing.T) {
	for refuserCount := range movedFlowMaxRefusals {
		t.Run(fmt.Sprintf("%d refuse", refuserCount), func(t *testing.T) {
			runMovedRefusalTest(t, func(t *testing.T) {
				f := newMovedRefusalTest(t, 4, 5, nil)
				f.open()
				former := f.loseExit()
				exit := f.boundTo(f.flow)
				f.exits.setSilent(true)
				f.mark()
				f.sendPayload("one")
				f.settle()
				if payloads := f.askedPayloads()[former]; !slices.Equal(payloads, []string{"one"}) {
					t.Fatalf("premise: the exit received %q, want the first packet", payloads)
				}
				if f.multiClient.movedPacketsByteCount.Load() == 0 {
					t.Fatal("premise: the first packet is not kept")
				}

				f.exits.setSilent(false)
				f.exits.refuseNext(refuserCount)
				f.takeSlot(exit)
				f.mark()
				exit.Cancel()
				f.sendPayload("two")
				f.settle()
				// the window finds it ended, and has no connection to move
				f.multiClient.removeClient(exit)
				f.sleep(time.Second)

				asked := f.askedPayloads()
				if len(asked) != refuserCount+1 || 0 < len(asked[former]) {
					t.Errorf("the exits received %v, want a packet at %d, without %q", asked, refuserCount+1, former)
				}
				for name, payloads := range asked {
					if !slices.Equal(payloads, []string{"two"}) {
						t.Errorf("exit %s received %q, want the second packet once", name, payloads)
					}
				}
				if answerCount, errorCount := f.appCounts(); answerCount != 1 || errorCount != 0 {
					t.Errorf("the app received %d answers and %d errors, want 1 and 0", answerCount, errorCount)
				}
				if held := f.multiClient.movedPacketsByteCount.Load(); held != 0 {
					t.Errorf("%d bytes are still kept", held)
				}
			})
		})
	}
}

// The window removes the exit while its connections, which wait for its answer, send.
func TestMovedConnectionsSendWhileTheirNewExitIsRemoved(t *testing.T) {
	for range 20 {
		runMovedRefusalTest(t, func(t *testing.T) {
			f := newMovedRefusalTest(t, 4, 5, nil)
			flows := f.openSite(4)
			f.removeExitOf(flows[0])
			f.exits.setSilent(true)
			exit := f.boundTo(flows[0])
			for _, flow := range flows {
				if f.boundTo(flow) != exit {
					t.Fatal("premise: the site's connections are with two exits")
				}
				f.send(ipOosUdpPacket(flow, []byte("one")))
			}
			f.settle()
			if f.multiClient.movedPacketsByteCount.Load() == 0 {
				t.Fatal("premise: no packet is kept")
			}

			f.takeSlot(exit)
			f.mark()
			exit.Cancel()
			var group sync.WaitGroup
			for _, flow := range flows {
				group.Go(func() {
					f.multiClient.SendPacket(f.source, protocol.ProvideMode_Network, ipOosUdpPacket(flow, []byte("two")), reraceSendTimeout)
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
				if asked := f.askedPayloads(); len(asked) != 1 || !slices.Equal(asked[f.carrier()], []string{"two"}) {
					t.Errorf("connection %d: the exits received %v, want the second packet once at %q", index, asked, f.carrier())
				}
				if _, errorCount := f.appCounts(); errorCount != 0 {
					t.Errorf("connection %d: the app heard of an end %d times, want none", index, errorCount)
				}
			}
			f.multiClient.Close()
			f.settle()
			if held := f.multiClient.movedPacketsByteCount.Load(); held != 0 {
				t.Errorf("%d bytes are kept after the end", held)
			}
		})
	}
}
