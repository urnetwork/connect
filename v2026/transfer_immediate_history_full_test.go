// Early delivery is bounded by what its receipts take: 32 ranges a sequence, a
// limit on histories, a small delivery queue. These tests fill each bound and
// check that the stream still moves: the next Pack in order is always taken,
// and a Pack that finds no room is held in order instead of leaving a hole.
package connect

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const immediateFullFirstTcpSequence = 500000

// Keeps informational entries too, and errors as before.
type immediateFullTestLogger struct {
	receiveGapTestLogger
}

func (self *immediateFullTestLogger) Infof(format string, values ...any) {
	self.Errorf(format, values...)
}

// Two clients whose wire the test carries by hand. Controls are pure TCP
// acknowledgements, sent for immediate delivery; data is ordered.
type immediateFullFixture struct {
	*windowRoundFixture
	log *immediateFullTestLogger
	// deliveries of each control, and its completions without an error, by index
	deliveries  map[int]int
	completions map[int]int
	failures    map[int]error
	controls    int
	// controls go toward a provider, whose callback can keep a delivery open
	toProvider bool
	// the controls whose deliveries stay open, by index, and their claims
	keepOpen map[int]bool
	claims   []*receiveDeliveryClaim
}

func newImmediateFullFixture(t *testing.T, configureReceive ...func(*ReceiveBufferSettings)) *immediateFullFixture {
	t.Helper()
	processCounts := GetReceiveSequenceCounts()
	self := &immediateFullFixture{
		windowRoundFixture: newWindowRoundFixture(t, func(send *SendBufferSettings) {
			send.SequenceBufferSize = 256
			// a provider's return stream keeps what a socket gave it this long
			send.AckTimeout = send.RetainedAckTimeout
		}, func(receive *ReceiveBufferSettings) {
			receive.SequenceBufferSize = 256
			for _, configure := range configureReceive {
				configure(receive)
			}
		}, TransportTypeH1),
		log:         &immediateFullTestLogger{receiveGapTestLogger{Logger: NewNoopLogger()}},
		deliveries:  map[int]int{},
		completions: map[int]int{},
		failures:    map[int]error{},
		keepOpen:    map[int]bool{},
	}
	synctest.Wait()
	self.receiver.log = self.log
	self.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, peer Peer) {
		for _, frame := range frames {
			if frame.MessageType != protocol.MessageType_IpIpPacketFromProvider &&
				frame.MessageType != protocol.MessageType_IpIpPacketToProvider {
				continue
			}
			index := int(binary.BigEndian.Uint32(protocolClassTcpPacket(frame.MessageBytes)[4:8])) - immediateFullFirstTcpSequence
			self.deliveries[index]++
			if self.keepOpen[index] {
				self.claims = append(self.claims, peer.deliveryReceipt().hold())
			}
		}
	})
	t.Cleanup(func() {
		// other tests may count into the process's totals too
		stats, counts := self.receiver.ReceiveStats(), GetReceiveSequenceCounts()
		if counts.ImmediateInOrderCount-processCounts.ImmediateInOrderCount < stats.ReceiveImmediateInOrderCount ||
			counts.GapTimeoutCount-processCounts.GapTimeoutCount < stats.ReceiveGapTimeoutCount {
			t.Errorf("the process counted %+v since %+v, and the receiver alone %d and %d", counts, processCounts,
				stats.ReceiveImmediateInOrderCount, stats.ReceiveGapTimeoutCount)
		}
	})
	// one Pack each way establishes both sequences
	self.forward(self.write(16), self.receiverIn)
	self.acknowledge()
	synctest.Wait()
	return self
}

// Charges what the receiver holds to an exact budget, as a device does.
func immediateFullExactBudget(budget *TransferMemoryBudget) func(*ReceiveBufferSettings) {
	return func(receive *ReceiveBufferSettings) {
		receive.ReceiveQueueMaxByteCount = 4 * 1024 * 1024
		receive.ReceiveQueueBudget = budget
		receive.ReceiveQueueRetainedByteAccounting = true
		receive.ReceiveQueueMinByteCount = 0
		receive.ReceiveHoldPolicy = ReceiveHoldCommittedPrefix
	}
}

// Sends one control and returns its wire copy, not yet carried.
func (self *immediateFullFixture) control() *windowRoundFrame {
	self.t.Helper()
	index := self.controls
	self.controls++
	packet := MessagePoolCopy(ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, uint32(immediateFullFirstTcpSequence+index), nil))
	newFrame := ipPacketFromProviderFrame
	if self.toProvider {
		newFrame = ipPacketToProviderFrame
	}
	frame, err := newFrame(packet, 2)
	if err != nil {
		self.t.Fatal(err)
	}
	accepted, err := self.sender.SendWithTimeoutDetailed(frame, self.receiver.ClientId(), func(err error) {
		if err == nil {
			self.completions[index]++
		} else {
			self.failures[index] = err
		}
	}, time.Second, NoBudget(), DeliverImmediately())
	if !accepted || err != nil {
		MessagePoolReturn(packet)
		self.t.Fatalf("control %d was not accepted: %v", index, err)
	}
	wire := self.takePack(self.nextNumber)
	self.nextNumber++
	if !wire.pack.DeliverImmediately {
		self.t.Fatalf("control %d is not for immediate delivery", index)
	}
	return wire
}

// Carries another copy of a Pack, as the sender's resend does.
func (self *immediateFullFixture) forwardCopy(wire *windowRoundFrame) {
	self.t.Helper()
	again := &windowRoundFrame{bytes: MessagePoolCopy(wire.bytes)}
	self.heldFrames = append(self.heldFrames, again)
	self.forward(again, self.receiverIn)
}

// Carries every waiting acknowledgement to the sender.
func (self *immediateFullFixture) forwardAcks() {
	self.t.Helper()
	synctest.Wait()
	for {
		select {
		case ack := <-self.receiverOut:
			self.senderIn <- ack
			synctest.Wait()
		default:
			return
		}
	}
}

// Loses one control, then delivers count more early, each behind a held data
// Pack so that its receipt is a range of its own.
func (self *immediateFullFixture) loseOneBehind(count int) *windowRoundFrame {
	self.t.Helper()
	lost := self.control()
	for range count {
		self.forward(self.write(100), self.receiverIn)
		self.forward(self.control(), self.receiverIn)
		self.forwardAcks()
	}
	return lost
}

// Holds a control in order, because the ranges behind the first hole are full,
// ahead of a second hole. Closing the first then leaves the ranges free.
func (self *immediateFullFixture) holdBetweenHoles() (second *windowRoundFrame, held *windowRoundFrame) {
	self.t.Helper()
	first := self.loseOneBehind(receiveImmediateRangeCapacity)
	second = self.control()
	held = self.control()
	self.forwardCopy(held)
	if count := self.receiver.ReceiveStats().ReceiveImmediateInOrderCount; count != 1 {
		self.t.Fatalf("%d Packs received in order, want the held one", count)
	}
	self.forwardCopy(first)
	self.forwardAcks()
	if next := self.receiveSequence().nextSequenceNumber; next != second.pack.SequenceNumber {
		self.t.Fatalf("next is %d, want the second hole at %d", next, second.pack.SequenceNumber)
	}
	return second, held
}

// How many times the receiver logged that early delivery is full.
func (self *immediateFullFixture) fullLogCount() int {
	count := 0
	for _, message := range self.log.messages() {
		if strings.Contains(message, "immediate delivery is full") {
			count++
		}
	}
	return count
}

func (self *immediateFullFixture) assertAllOnce() {
	self.t.Helper()
	for index := range self.controls {
		if self.deliveries[index] != 1 || self.completions[index] != 1 {
			self.t.Errorf("control %d: delivered %d times and completed %d times, want once each: %v", index, self.deliveries[index], self.completions[index], self.failures[index])
		}
	}
	if sequence := self.sequence(); sequence.resendQueue.Len() != 0 {
		self.t.Errorf("the sender still holds %d Packs", sequence.resendQueue.Len())
	}
}

// One copy of the missing control moves the stream past everything that
// arrived behind it, however many separate early receipts there are.
func TestImmediateHistoryFullTakesTheNextPack(t *testing.T) {
	for _, c := range []struct{ early, inOrder int }{
		{early: receiveImmediateRangeCapacity - 1, inOrder: 0},
		// the ranges are full when the missing control arrives
		{early: receiveImmediateRangeCapacity, inOrder: 1},
		// and these find them full before it
		{early: receiveImmediateRangeCapacity + 8, inOrder: 9},
	} {
		synctest.Test(t, func(t *testing.T) {
			fixture := newImmediateFullFixture(t)
			lost := fixture.loseOneBehind(c.early)
			receiver := fixture.receiveSequence()
			if next := lost.pack.SequenceNumber; receiver.nextSequenceNumber != next {
				t.Fatalf("early=%d: next is %d, want the hole at %d", c.early, receiver.nextSequenceNumber, next)
			}
			fixture.forwardCopy(lost)
			fixture.forwardAcks()
			if receiver.nextSequenceNumber != fixture.nextNumber {
				t.Errorf("early=%d: next is %d after the missing Pack, want %d", c.early, receiver.nextSequenceNumber, fixture.nextNumber)
			}
			fixture.assertAllOnce()
			// the refusal of early delivery is counted, and logged once
			if count := fixture.receiver.ReceiveStats().ReceiveImmediateInOrderCount; count != uint64(c.inOrder) {
				t.Errorf("early=%d: %d Packs counted as received in order, want %d", c.early, count, c.inOrder)
			}
			if count := fixture.fullLogCount(); count != min(1, c.inOrder) {
				t.Errorf("early=%d: logged %d times, want %d", c.early, count, min(1, c.inOrder))
			}
		})
	}
}

// A control held in order can arrive again before its turn. It is delivered
// once, and so is every other.
func TestImmediateHistoryFullDeliversACopyOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newImmediateFullFixture(t)
		lost := fixture.loseOneBehind(receiveImmediateRangeCapacity)
		fixture.forward(fixture.write(100), fixture.receiverIn)
		held := fixture.control()
		for range 3 {
			fixture.forwardCopy(held)
		}
		fixture.forwardCopy(lost)
		fixture.forwardCopy(held)
		fixture.forwardCopy(lost)
		fixture.forwardAcks()
		if receiver := fixture.receiveSequence(); receiver.nextSequenceNumber != fixture.nextNumber {
			t.Errorf("next is %d, want %d", receiver.nextSequenceNumber, fixture.nextNumber)
		}
		fixture.assertAllOnce()
	})
}

// A control held in order can arrive again when the ranges have room. The held
// copy stays the only one: were this one delivered early beside it, and the
// application not done with it when the hole closed, the control would be
// delivered again from the hold.
func TestImmediateHistoryFullDeliversACopyThatFindsRoomOnce(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		fixture := newImmediateFullFixture(t)
		fixture.toProvider = true
		second, held := fixture.holdBetweenHoles()
		fixture.keepOpen[fixture.controls-1] = true
		fixture.forwardCopy(held)
		fixture.forwardCopy(second)
		if next := fixture.receiveSequence().nextSequenceNumber; next != fixture.nextNumber {
			t.Errorf("next is %d, want %d", next, fixture.nextNumber)
		}
		if len(fixture.claims) != 1 {
			t.Errorf("the held control has %d open deliveries, want 1", len(fixture.claims))
		}
		for _, claim := range fixture.claims {
			claim.complete(true)
		}
		fixture.forwardAcks()
		fixture.assertAllOnce()
	})
}

// The hold reserves room for each Pack still missing below what it acknowledged:
// that of a whole packet with a contract for one, and of the largest held Pack for
// each other.
// A control that is held, and whose copy finds the ranges with room, is one
// arrival: counted as two, it would stand for a missing Pack too, which then
// finds no memory when it comes.
func TestImmediateHistoryFullHoldPromisesEveryMissingPack(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		budget := NewTransferMemoryBudget(1024 * 1024)
		t.Cleanup(func() {
			assertRetainedBudgetBalance(t, budget)
		})
		fixture := newImmediateFullFixture(t, immediateFullExactBudget(budget))
		second, held := fixture.holdBetweenHoles()
		fixture.forwardCopy(held)
		third := fixture.control()
		// larger than every Pack before it, so that it is the measure of a
		// missing one
		data := fixture.write(1240)
		fixture.forward(data, fixture.receiverIn)
		receiver := fixture.receiveSequence()
		item := receiver.receiveQueue.GetBySequenceNumber(data.pack.SequenceNumber)
		if item == nil || !item.committed {
			t.Fatal("the data Pack was not held and acknowledged")
		}
		if promise, want := receiver.holdPromise.reservedByteCount, 5120+item.queueByteCount; promise != want {
			t.Errorf("%d bytes are reserved, want %d for the two missing Packs", promise, want)
		}
		fixture.forwardCopy(second)
		fixture.forwardCopy(third)
		fixture.forwardAcks()
		if receiver.nextSequenceNumber != fixture.nextNumber || budget.UsedByteCount() != 0 {
			t.Errorf("next is %d with %d bytes in use, want %d and none", receiver.nextSequenceNumber, budget.UsedByteCount(), fixture.nextNumber)
		}
		fixture.assertAllOnce()
	})
}

// A control that waits in order must not withhold the acknowledgement of what
// arrives behind it. A device charges what it holds to an exact budget. A
// control pays nothing there and is acknowledged only at its turn, and all the
// data behind it had to wait with it, as if it were lost.
func TestImmediateHistoryFullAcknowledgesDataBehindAHeldControl(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		budget := NewTransferMemoryBudget(1024 * 1024)
		t.Cleanup(func() {
			assertRetainedBudgetBalance(t, budget)
		})
		fixture := newImmediateFullFixture(t, immediateFullExactBudget(budget))
		missing := fixture.loseOneBehind(receiveImmediateRangeCapacity)
		fixture.forwardCopy(fixture.control())
		data := fixture.write(100)
		fixture.forward(data, fixture.receiverIn)
		receiver := fixture.receiveSequence()
		if item := receiver.receiveQueue.GetBySequenceNumber(data.pack.SequenceNumber - 1); item == nil || !item.noBudget {
			t.Fatal("the control is not held in order")
		}
		acknowledged := false
		for _, ack := range fixture.takeAcknowledgements() {
			acknowledged = acknowledged || ack.ack.Selective && bytes.Equal(ack.ack.MessageId, data.pack.MessageId)
			fixture.forward(ack, fixture.senderIn)
		}
		if !acknowledged {
			t.Error("the data behind the held control was not acknowledged")
		}
		fixture.forwardCopy(missing)
		fixture.forwardAcks()
		if receiver.nextSequenceNumber != fixture.nextNumber || budget.UsedByteCount() != 0 {
			t.Errorf("next is %d with %d bytes in use, want %d and none", receiver.nextSequenceNumber, budget.UsedByteCount(), fixture.nextNumber)
		}
		fixture.assertAllOnce()
	})
}

// The same at the limit of the budget. What is acknowledged behind the held
// control has paid for itself and for the Packs still missing, so the budget is
// never exceeded, a missing Pack is taken although the budget is spent, and
// nothing acknowledged is given up.
func TestImmediateHistoryFullHeldControlKeepsTheBudgetExact(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		budget := NewTransferMemoryBudget(192 * 1024)
		t.Cleanup(func() {
			assertRetainedBudgetBalance(t, budget)
		})
		fixture := newImmediateFullFixture(t, immediateFullExactBudget(budget))
		assertWithin := func(step string) {
			t.Helper()
			if used, total := budget.UsedByteCount(), budget.TotalByteCount(); total < used {
				t.Errorf("%s: %d bytes in use, over the budget's %d", step, used, total)
			}
		}
		missing := fixture.write(1240)
		lost := fixture.loseOneBehind(receiveImmediateRangeCapacity)
		fixture.forwardCopy(fixture.control())
		receiver := fixture.receiveSequence()
		if item := receiver.receiveQueue.GetBySequenceNumber(fixture.nextNumber - 1); item == nil || !item.noBudget {
			t.Fatal("the control is not held in order")
		}
		refusedCount := receiveHoldPromiseRefusedCount(fixture.windowRoundFixture)
		behind := []*windowRoundFrame{}
		for len(behind) < 200 && receiveHoldPromiseRefusedCount(fixture.windowRoundFixture) == refusedCount {
			data := fixture.write(1240)
			behind = append(behind, data)
			fixture.forwardCopy(data)
			fixture.forwardAcks()
			assertWithin("filling")
		}
		if receiveHoldPromiseRefusedCount(fixture.windowRoundFixture) == refusedCount {
			t.Fatalf("%d Packs did not fill the budget: %d of %d bytes in use", len(behind), budget.UsedByteCount(), budget.TotalByteCount())
		}
		acknowledgedCount := 0
		lastAcknowledged := uint64(0)
		for _, data := range behind {
			if item := receiver.receiveQueue.GetBySequenceNumber(data.pack.SequenceNumber); item != nil && item.committed {
				acknowledgedCount++
				lastAcknowledged = data.pack.SequenceNumber
			}
		}
		if acknowledgedCount == 0 {
			t.Errorf("none of %d data Packs behind the held control was acknowledged", len(behind))
		}
		t.Logf("%d of %d data Packs acknowledged behind the held control, %d of %d bytes in use", acknowledgedCount, len(behind), budget.UsedByteCount(), budget.TotalByteCount())

		fixture.forward(missing, fixture.receiverIn)
		assertWithin("the missing Pack")
		if next := fixture.receiveSequence().nextSequenceNumber; next != lost.pack.SequenceNumber {
			t.Errorf("next is %d after the missing Pack, want %d", next, lost.pack.SequenceNumber)
		}
		fixture.forwardCopy(lost)
		assertWithin("the lost control")
		if next := fixture.receiveSequence().nextSequenceNumber; next <= lastAcknowledged {
			t.Errorf("next is %d, want past the last acknowledged Pack %d", next, lastAcknowledged)
		}
		if stats := fixture.receiver.ReceiveStats(); stats.ReceiveQueueEvictionCount != 0 || stats.ReceiveQueueCommitShortfallCount != 0 {
			t.Errorf("%d acknowledged Packs were given up, %d were short of their reservation", stats.ReceiveQueueEvictionCount, stats.ReceiveQueueCommitShortfallCount)
		}
		// the refused ones come again
		for _, data := range behind {
			fixture.forwardCopy(data)
			fixture.forwardAcks()
			assertWithin("the resend")
		}
		if next := fixture.receiveSequence().nextSequenceNumber; next != fixture.nextNumber || budget.UsedByteCount() != 0 {
			t.Errorf("next is %d with %d bytes in use, want %d and none", next, budget.UsedByteCount(), fixture.nextNumber)
		}
		fixture.assertAllOnce()
	})
}

// A client at its limit of histories takes a control in order.
func TestImmediateHistoryLimitTakesTheNextPack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newImmediateFullFixture(t)
		buffer := fixture.receiver.receiveBuffer
		func() {
			buffer.mutex.Lock()
			defer buffer.mutex.Unlock()
			buffer.receiveBufferSettings.ImmediateHistoryMaxCount = 1
			// another peer's, live
			buffer.immediateHistories = map[receiveSequenceHeadKey]*receiveImmediateHistory{
				{Source: SourceId(NewId())}: {
					sequenceId: NewId(), maxRanges: receiveImmediateRangeCapacity, everSecured: true, noExpiry: true,
				},
			}
		}()
		fixture.forward(fixture.control(), fixture.receiverIn)
		fixture.forwardAcks()
		if receiver := fixture.receiveSequence(); receiver.nextSequenceNumber != fixture.nextNumber || receiver.immediateHistory != nil {
			t.Errorf("next is %d with history=%t, want %d without one", receiver.nextSequenceNumber, receiver.immediateHistory != nil, fixture.nextNumber)
		}
		fixture.assertAllOnce()
	})
}

// The history outlives a worker that times out on the hole, full as it was. The
// missing control still ends the hole when it reaches the next worker.
func TestImmediateHistoryFullTakesTheNextPackAfterAGapTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newImmediateFullFixture(t)
		lost := fixture.loseOneBehind(receiveImmediateRangeCapacity)
		first := fixture.receiveSequence()
		// every resend is lost until the worker gives up
		lose := func() {
			for {
				select {
				case frame := <-fixture.senderOut:
					MessagePoolReturn(frame)
				default:
					return
				}
			}
		}
		for exited := false; !exited; {
			select {
			case <-first.exit:
				exited = true
			case <-time.After(time.Second):
				lose()
			}
		}
		synctest.Wait()
		lose()
		if count := fixture.receiver.ReceiveStats().ReceiveGapTimeoutCount; count != 1 {
			t.Fatalf("%d gap timeouts counted, want the worker's one", count)
		}
		next := lost.pack.SequenceNumber
		fixture.forwardCopy(lost)
		fixture.forwardAcks()
		if receiver := fixture.receiveSequence(); receiver == first || receiver.nextSequenceNumber <= next {
			t.Errorf("next is %d, want past %d, by another worker=%t", receiver.nextSequenceNumber, next, receiver != first)
		}
		if fixture.deliveries[0] != 1 || fixture.completions[0] != 1 {
			t.Errorf("the missing control was delivered %d times and completed %d times, want once each: %v", fixture.deliveries[0], fixture.completions[0], fixture.failures[0])
		}
	})
}

// A worker that brings a hole from the history, older than the gap timeout, runs
// before the Pack that opened it is in its mailbox. It waits a whole timeout of
// its own: long enough to read that Pack, and no longer.
func TestReceiveSequenceGapFromHistoryWaitsForItsOwnTimeout(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, arrives := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			sequence, log := receiveGapSequenceTest(t)
			t.Cleanup(sequence.Close)
			gapTimeout := sequence.receiveBufferSettings.GapTimeout
			since := time.Now().Add(-10 * gapTimeout)
			history := &receiveImmediateHistory{sequenceId: sequence.sequenceId, maxRanges: receiveImmediateRangeCapacity}
			span, token := history.reserve(2, Id{}, time.Time{}, since, false)
			if !history.complete(span, token, true) {
				t.Fatal("the history did not take the receipt")
			}
			history.noteCumulative(sequenceAck{sequenceNumber: 0, messageId: NewId()})
			sequence.immediateHistory = history
			sequence.nextSequenceNumber = 1

			startTime := time.Now()
			go sequence.Run()
			synctest.Wait()
			if !arrives {
				<-sequence.exit
				if elapsed := time.Since(startTime); elapsed != gapTimeout || len(log.messages()) != 1 {
					t.Errorf("the hole ended the worker after %s with %d messages, want %s and 1", elapsed, len(log.messages()), gapTimeout)
				}
				return
			}
			// its owner still reads the hole's whole age
			if oldest := sequence.client.receiveGaps.oldest(); !oldest.Equal(since) {
				t.Errorf("the hole began at %s, want %s", oldest, since)
			}
			admitReceiveGapHandoffPackTest(t, sequence, receiveGapHandoffPackTest(sequence, 1))
			synctest.Wait()
			if sequence.nextSequenceNumber != 3 || len(log.messages()) != 0 {
				t.Errorf("next is %d after the missing Pack, want 3; messages %v", sequence.nextSequenceNumber, log.messages())
			}
			sequence.Cancel()
			<-sequence.exit
		})
	}
}
