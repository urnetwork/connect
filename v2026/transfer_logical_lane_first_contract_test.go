package connect

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// One flow of a pair whose lanes open once it has sent 64 KiB. It offers a
// message each millisecond, without a wait, as a device does with an app's
// packets, and offers a refused one again.
type laneFirstContractFlow struct {
	pair    *laneContractPair
	key     sendSchedulingKey
	offered int
	refused int
	// how many messages arrived after a later one
	overtaken int
}

func newLaneFirstContractFlow(t *testing.T, settings laneContractPairSettings) *laneFirstContractFlow {
	settings.senderSettings = func(settings *ClientSettings) {
		// as few messages wait for a lane as on a phone
		settings.SendBufferSettings.SequenceBufferSize = 16
	}
	pair := newLaneContractPair(t, settings)
	pair.received = make(chan laneContractReceived, 1<<16)
	pair.send("bootstrap", laneContractFlowKeyForLane(t, 1, 40000))
	pair.waitForAcks(1, 10*time.Second)
	pair.receivedLanes()
	return &laneFirstContractFlow{pair: pair, key: laneContractFlowKeyForLane(t, 2, 40000)}
}

func (self *laneFirstContractFlow) offer(count int) {
	for end := self.offered + count; self.offered < end; {
		if self.pair.t.Failed() {
			// a message was lost, and a lane without a contract takes no more
			self.pair.t.FailNow()
		}
		content := fmt.Sprintf("%d ", self.offered)
		frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: content + strings.Repeat("\x00", 1200-len(content))})
		if self.pair.sender.SendWithTimeout(frame, self.pair.receiver.ClientId(), func(err error) {
			if err != nil {
				self.pair.t.Errorf("message %s: %v", content, err)
			}
		}, 0, sendSchedulingKeyOption{key: self.key}) {
			self.offered++
		} else {
			MessagePoolReturn(frame.MessageBytes)
			self.refused++
		}
		time.Sleep(time.Millisecond)
	}
}

// The lane each of the flow's messages arrived on; all must have.
func (self *laneFirstContractFlow) lanes() []uint32 {
	self.pair.t.Helper()
	time.Sleep(time.Second)
	lanes := make([]uint32, self.offered)
	arrived := make([]bool, self.offered)
	last := -1
	for 0 < len(self.pair.received) {
		received := <-self.pair.received
		var index int
		if _, err := fmt.Sscan(received.content, &index); err != nil {
			self.pair.t.Fatal(err)
		}
		if index < last {
			self.overtaken++
		}
		last = max(last, index)
		lanes[index], arrived[index] = received.lane, true
	}
	for index := range arrived {
		if !arrived[index] {
			self.pair.t.Fatalf("message %d of %d did not arrive", index, self.offered)
		}
	}
	return lanes
}

// A connection that gets a lane of its own goes on without a gap: the shared lane
// carries it until the own lane has its first contract. Before, its packets waited
// for that contract, and those that didn't fit the few places were refused.
func TestFlowGoesOnWhileItsOwnLaneWaitsForAContract(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		flow := newLaneFirstContractFlow(t, laneContractPairSettings{})
		defer flow.pair.close()
		flow.offer(500)
		lanes := flow.lanes()
		if flow.refused != 0 {
			t.Errorf("%d messages were refused", flow.refused)
		}
		if flow.overtaken != 0 {
			t.Errorf("%d messages arrived after a later one", flow.overtaken)
		}
		if lanes[0] != 0 || lanes[len(lanes)-1] == 0 {
			t.Errorf("the flow began on lane %d and ended on lane %d", lanes[0], lanes[len(lanes)-1])
		}
		for index := 1; index < len(lanes); index++ {
			if lanes[index-1] != 0 && lanes[index] == 0 {
				t.Errorf("message %d went back to the shared lane", index)
			}
		}
	})
}

// The own lane's first contract never comes: the shared lane carries the flow on
// and on, past the time a lane waits for a contract.
func TestFlowStaysOnTheSharedLaneWithoutAContractOfItsOwn(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		flow := newLaneFirstContractFlow(t, laneContractPairSettings{answerDelay: func(opening bool, count int) time.Duration {
			if opening && 1 < count {
				return -1
			}
			return laneContractControlDelay
		}})
		defer flow.pair.close()
		flow.offer(200)
		// one a second for three times the wait for a contract; the shared lane's
		// next contract waits in its queue meanwhile, and no longer than two minutes
		for range 3 * DefaultSendBufferSettings().CreateContractTimeout / time.Second {
			flow.offer(1)
			time.Sleep(time.Second)
		}
		flow.offer(500)
		if flow.refused != 0 {
			t.Errorf("%d messages were refused", flow.refused)
		}
		for index, lane := range flow.lanes() {
			if lane != 0 {
				t.Fatalf("message %d went to lane %d, which has no contract", index, lane)
			}
		}
	})
}

// The shared lane itself waits for its next contract as the own lane opens. The
// flow goes on over whichever gets its contract first.
func TestFlowGoesOnWhenTheSharedLaneWaitsForAContractToo(t *testing.T) {
	for _, c := range []struct {
		name         string
		own, shared  time.Duration
		endsOnShared bool
	}{
		{"the own lane first", 50 * time.Millisecond, 3 * time.Second, false},
		{"the shared lane first", 3 * time.Second, 50 * time.Millisecond, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				flow := newLaneFirstContractFlow(t, laneContractPairSettings{
					// used up soon after the lanes open
					openingByteCount: kib(96),
					answerDelay: func(opening bool, count int) time.Duration {
						switch {
						case opening && 1 < count:
							return c.own
						case !opening && count == 1:
							// the shared lane is the first to use up its contract
							return c.shared
						default:
							return laneContractControlDelay
						}
					},
				})
				defer flow.pair.close()
				begin := time.Now()
				flow.offer(500)
				took := time.Since(begin)
				time.Sleep(3 * time.Second)
				lanes := flow.lanes()
				t.Logf("500 messages offered in %v, %d refused, the last on lane %d", took, flow.refused, lanes[len(lanes)-1])
				if 1500*time.Millisecond < took {
					t.Errorf("the flow stood still: 500 messages took %v", took)
				}
				if onShared := lanes[len(lanes)-1] == 0; onShared != c.endsOnShared {
					t.Errorf("the last message went to lane %d", lanes[len(lanes)-1])
				}
			})
		})
	}
}
