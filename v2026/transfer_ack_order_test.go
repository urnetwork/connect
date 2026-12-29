package connect

import (
	"context"
	"fmt"
	"math/bits"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A receiver tells the sender what arrived. Its answers can be lost, or come late over
// another connection. That must not make the sender write again what arrived.

const ackOrderTurn = 10 * time.Millisecond

// Two real clients. The receiver collects its answers for a turn, and one message is
// through.
func newAckOrderFixture(t *testing.T, configureSend func(*SendBufferSettings), configureReceive func(*ReceiveBufferSettings)) *windowRoundFixture {
	t.Helper()
	fixture := newWindowRoundFixture(t, configureSend, func(settings *ReceiveBufferSettings) {
		settings.AckCompressTimeout = ackOrderTurn
		if configureReceive != nil {
			configureReceive(settings)
		}
	})
	fixture.everyAnswer = true
	fixture.forward(fixture.write(1), fixture.receiverIn)
	time.Sleep(2 * ackOrderTurn)
	fixture.acknowledge()
	if fixture.ackedCount != 1 {
		t.Fatalf("premise: %d messages acknowledged, not one", fixture.ackedCount)
	}
	return fixture
}

// What the receiver writes in the next turn.
func (self *windowRoundFixture) turnAcks() (acks []*windowRoundFrame) {
	self.t.Helper()
	time.Sleep(ackOrderTurn)
	synctest.Wait()
	for len(self.receiverOut) != 0 {
		acks = append(acks, self.take(self.receiverOut))
	}
	return
}

// The messages that the sender writes within the time, each as often as it is written.
func (self *windowRoundFixture) writesWithin(duration time.Duration) (numbers []uint64) {
	self.t.Helper()
	time.Sleep(duration)
	synctest.Wait()
	for len(self.senderOut) != 0 {
		frame := self.take(self.senderOut)
		numbers = append(numbers, frame.pack.SequenceNumber)
		self.drop(frame)
	}
	return
}

// Looks at each message that the sender still keeps, the oldest first. The lock is the one
// that the sender chooses its next message under, so it goes on only after the look.
func (self *windowRoundFixture) eachKept(look func(item *sendItem)) {
	self.t.Helper()
	sequence := self.sequence()
	sequence.resendQueue.stateLock.Lock()
	defer sequence.resendQueue.stateLock.Unlock()
	for _, item := range sequence.sendItems {
		look(item)
	}
}

// What the sender still keeps, and which of it needs no copy for now.
func (self *windowRoundFixture) senderState() string {
	self.t.Helper()
	var kept, held []uint64
	self.eachKept(func(item *sendItem) {
		kept = append(kept, item.sequenceNumber)
		if item.selectiveAcked {
			held = append(held, item.sequenceNumber)
		}
	})
	return fmt.Sprintf("keeps %v, of which %v are held there", kept, held)
}

func permutations(count int) (all [][]int) {
	var add func(order []int)
	add = func(order []int) {
		if len(order) == count {
			all = append(all, slices.Clone(order))
			return
		}
		for one := range count {
			if !slices.Contains(order, one) {
				add(append(order, one))
			}
		}
	}
	add(nil)
	return
}

// The answers of four turns arrive in every order. Each time the sender writes only what
// was missing when the newest answer that it has was written, and all orders end the same.
func TestAcksInAnyOrderRepeatNothingThatArrived(t *testing.T) {
	end := ""
	for _, order := range permutations(4) {
		synctest.Test(t, func(t *testing.T) {
			f := newAckOrderFixture(t, nil, nil)
			var turns [][]*windowRoundFrame
			var arrived []uint64
			through := uint64(1)
			turn := func(frames ...*windowRoundFrame) {
				for _, frame := range frames {
					through |= 1 << frame.pack.SequenceNumber
					f.forward(frame, f.receiverIn)
				}
				turns = append(turns, f.turnAcks())
				arrived = append(arrived, through)
			}
			write := func(count int) (frames []*windowRoundFrame) {
				for range count {
					frames = append(frames, f.write(1))
				}
				return
			}
			first := write(1)[0]
			turn(write(3)...)
			turn(write(3)...)
			turn(first)
			f.drop(write(1)[0])
			turn(write(2)...)

			newest := uint64(1)
			for _, index := range order {
				for _, ack := range turns[index] {
					f.forward(ack, f.senderIn)
				}
				if bits.OnesCount64(newest) < bits.OnesCount64(arrived[index]) {
					newest = arrived[index]
				}
				for _, number := range f.writesWithin(ackOrderTurn) {
					if newest&(1<<number) != 0 {
						t.Errorf("answers in order %v: message %d is written again although it arrived", order, number)
					}
				}
			}
			state := f.senderState()
			if end == "" {
				end = state
			}
			if state != end || state != "keeps [8 9 10], of which [9 10] are held there" {
				t.Errorf("answers in order %v: the sender %s", order, state)
			}
		})
	}
}

// All answers but the last are lost.
func TestLastAckAloneRepeatsNothingThatArrived(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAckOrderFixture(t, nil, nil)
		missing := f.write(1)
		f.drop(missing)
		var last []*windowRoundFrame
		for range 6 {
			for _, lost := range last {
				f.drop(lost)
			}
			f.forward(f.write(1), f.receiverIn)
			last = f.turnAcks()
		}
		for _, ack := range last {
			f.forward(ack, f.senderIn)
		}
		writes := f.writesWithin(3 * time.Second)
		for _, number := range writes {
			if number != missing.pack.SequenceNumber {
				t.Errorf("message %d is written again although it arrived", number)
			}
		}
		if len(writes) == 0 {
			t.Error("the missing message is not written again")
		}
	})
}

// The messages come over two connections in turn, and the answers go back over the one that
// its message took. One of the two takes much longer to answer. The only copy is that of
// the message that was lost.
func TestAcksOverTwoConnectionsRepeatOnlyWhatWasLost(t *testing.T) {
	for _, lost := range []uint64{0, 21} {
		synctest.Test(t, func(t *testing.T) {
			f := newWindowRoundFixture(t, nil, func(settings *ReceiveBufferSettings) {
				settings.AckCompressTimeout = ackOrderTurn
			})
			writes := map[uint64]int{}
			routes := f.receiver.RouteManager()
			var ins []Route
			f.workerDones = append(f.workerDones, startLaneAckTestPump(f.ctx, f.receiverOut, f.senderIn, 20*time.Millisecond))
			for _, one := range []struct {
				kind TransportType
				back time.Duration
			}{{TransportTypeH1, 20 * time.Millisecond}, {TransportTypeH3, 150 * time.Millisecond}} {
				in, out, arriving := make(Route, 128), make(Route, 128), make(Route, 128)
				routes.UpdateTransport(NewSendGatewayTransportWithType(one.kind), []Route{out})
				routes.UpdateTransport(NewReceiveGatewayTransportWithType(one.kind), []Route{in})
				f.workerDones = append(f.workerDones, startLaneAckTestPump(f.ctx, arriving, in, 20*time.Millisecond),
					startLaneAckTestPump(f.ctx, out, f.senderIn, one.back))
				ins = append(ins, arriving)
			}
			f.workerDones = append(f.workerDones, splitPacks(f.ctx, f.senderOut, func(pack *protocol.Pack) Route {
				number := pack.SequenceNumber
				writes[number]++
				if number == lost && lost != 0 && writes[number] == 1 {
					return nil
				}
				return ins[number%2]
			}))
			const count = 60
			for range count {
				if admitted, err := f.send(1); !admitted {
					t.Fatal(err)
				}
				time.Sleep(4 * time.Millisecond)
			}
			time.Sleep(2 * time.Second)
			synctest.Wait()
			if f.ackedCount != count {
				t.Errorf("%d of %d messages are acknowledged", f.ackedCount, count)
			}
			for number, written := range writes {
				if want := 1 + boolCount(number == lost && lost != 0); written != want {
					t.Errorf("message %d of those lost (%d) is written %d times, not %d", number, lost, written, want)
				}
			}
		})
	}
}

func boolCount(value bool) int {
	if value {
		return 1
	}
	return 0
}

// Passes each written message on to the route that choose gives for it, or drops it.
func splitPacks(ctx context.Context, from Route, choose func(*protocol.Pack) Route) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case frame := <-from:
				var transferFrame protocol.TransferFrame
				if ProtoUnmarshal(frame, &transferFrame) == nil && transferFrame.Pack != nil {
					if to := choose(transferFrame.Pack); to != nil {
						select {
						case to <- frame:
						case <-ctx.Done():
							MessagePoolReturn(frame)
						}
						continue
					}
				}
				MessagePoolReturn(frame)
			}
		}
	}()
	return done
}
