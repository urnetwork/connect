// A receiver's advertised window follows its RX budget root's live limit. A
// signed public H1 sender meets an iOS-shaped receiver: an RX leaf whose 7/2
// physical backing the 2/7 scale converts to its encoded window, beside idle
// head-recovery and Pack siblings under one root. Only the root's limit moves,
// as the sdk's memory brake or a measured reserve moves it. Every transition is
// a synctest wait boundary; nothing here measures speed.
package connect

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// 7 * 48 KiB of physical RX backs a 96 KiB encoded window. The root's nominal
// total is 448 KiB, so at half the RX leaf's share is half of it.
const receiveWindowRootRxByteCount = ByteCount(7 * 48 * 1024)
const receiveWindowRootByteCount = ByteCount(448 * 1024)
const receiveWindowRootFullWindow = uint64(96 * 1024)
const receiveWindowRootHalfWindow = uint64(48 * 1024)

type receiveWindowRootFixture struct {
	*windowRoundFixture
	root, rx, head, pack, tx *TransferMemoryBudget
	sequence                 *SendSequence
	acked                    atomic.Int64
	ackedLock                sync.Mutex
	ackedSlots               []int // in the order of their acknowledgements; guarded by ackedLock
	resends                  atomic.Int64
	producerDone             chan struct{}
}

// The warm round teaches the sender the full window before any change.
func newReceiveWindowRootFixture(t *testing.T, configure ...func(*ReceiveBufferSettings)) *receiveWindowRootFixture {
	t.Helper()
	self := &receiveWindowRootFixture{
		root: NewTransferMemoryBudget(receiveWindowRootByteCount),
		tx:   NewTransferMemoryBudget(16 * 1024 * 1024),
	}
	self.rx = NewTransferMemoryBudgetWithParent(receiveWindowRootRxByteCount, self.root)
	self.head = NewTransferMemoryBudgetWithParent(receiveWindowRootRxByteCount, self.root)
	self.pack = NewTransferMemoryBudgetWithParent(receiveWindowRootRxByteCount, self.root)
	layout := consumerPaidPackByteLayout{label: "receive-window-follows-root", leafBytes: receiveWindowRootRxByteCount,
		rootBytes: receiveWindowRootByteCount, countLimit: 64, byteLimit: 1024 * 1024}
	self.windowRoundFixture, _, _, _ = newConsumerPaidPackByteFixture(t, layout, self.rx, self.head, self.pack, nil,
		func(receiver bool, settings *ClientSettings) {
			if !receiver {
				send := settings.SendBufferSettings
				send.ResendQueueBudget = self.tx
				send.ResendQueueRetainedByteAccounting = true
				send.WindowSizing = WindowSizingFromDelivery
				send.ApplyWindowSizing()
				send.TransferWireMessageObserver = func(event TransferWireMessageObservation) {
					if event.Resend {
						self.resends.Add(1)
					}
				}
				return
			}
			receive := settings.ReceiveBufferSettings
			receive.AdvertiseReceiveWindow = true
			receive.H1PackHandoffTimeout, receive.ReliablePackHandoffTimeout = 0, 0
			setReceiveWindowBackingScaleForTest(t, receive, 2, 7)
			for _, change := range configure {
				change(receive)
			}
		})
	t.Cleanup(func() {
		self.cancel()
		if self.producerDone != nil {
			<-self.producerDone
		}
		for _, done := range self.workerDones {
			<-done
		}
	})
	var receipt atomic.Bool
	var completed atomic.Int64
	warm := consumerPaidPackByteSend(t, self.windowRoundFixture, 1, 1, 0, &receipt, &completed, time.Now())
	self.forward(warm.frame, self.receiverIn)
	acks := self.takeAcknowledgements()
	if window := acks[len(acks)-1].ack.GetReceiveWindowByteCount(); window != receiveWindowRootFullWindow {
		t.Fatalf("the warm acknowledgement did not carry the RX leaf's full window: %d", window)
	}
	self.forwardAcknowledgements(acks)
	self.sequence = inflightHoleSender(t, self.windowRoundFixture, warm.frame)
	if advertised, ok := self.sequence.receivedWindowAdvertisement(); !receipt.Load() || !ok ||
		advertised != ByteCount(receiveWindowRootFullWindow) || self.root.UsedByteCount() != 0 {
		t.Fatal("the warm round left the sender without the full window or the root with custody")
	}
	return self
}

// Eight raw 1280-byte consumer packets on lane 1, one Pack each.
func (self *receiveWindowRootFixture) frames(slot int) []*protocol.Frame {
	frames := make([]*protocol.Frame, 8)
	for index := range frames {
		packet := ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck,
			uint32(1000+slot*8+index), bytes.Repeat([]byte{0x58}, 1240))
		frames[index] = &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketFromProvider,
			Raw: true, MessageBytes: MessagePoolCopy(packet)}
	}
	return frames
}

func (self *receiveWindowRootFixture) send(slot int, timeout time.Duration) bool {
	frames := self.frames(slot)
	if !self.windowRoundFixture.sender.SendMultiWithTimeout(frames, self.receiver.ClientId(), func(err error) {
		if err == nil {
			self.ackedLock.Lock()
			self.ackedSlots = append(self.ackedSlots, slot)
			self.ackedLock.Unlock()
			self.acked.Add(1)
		}
	}, timeout, TransferKey{LogicalLane: 1}) {
		for _, frame := range frames {
			MessagePoolReturn(frame.MessageBytes)
		}
		return false
	}
	return true
}

// Offers Packs until the sender's window admits no more. The producer waits
// at admission; cancellation at cleanup ends it.
func (self *receiveWindowRootFixture) startProducer(firstSlot int, count int) {
	self.producerDone = make(chan struct{})
	go func() {
		defer close(self.producerDone)
		for slot := firstSlot; slot < firstSlot+count; slot++ {
			if !self.send(slot, time.Hour) {
				return
			}
		}
	}()
}

// Every Pack the sender has written, after its workers quiesce.
func (self *receiveWindowRootFixture) written() []*windowRoundFrame {
	synctest.Wait()
	var frames []*windowRoundFrame
	for len(self.senderOut) != 0 {
		frame := self.take(self.senderOut)
		if frame.pack == nil || len(frame.pack.Frames) != 8 {
			self.t.Fatal("the sender wrote something other than a consumer Pack")
		}
		frames = append(frames, frame)
	}
	return frames
}

func (self *receiveWindowRootFixture) forwardAcknowledgements(acks []*windowRoundFrame) {
	for _, ack := range acks {
		self.forward(ack, self.senderIn)
	}
}

func (self *receiveWindowRootFixture) refusals() uint64 {
	return self.receiver.receivePackHandoffDropCount.Load()
}

// Halving the root halves the next advertisement, so the sender keeps only
// half the RX leaf's window in flight, and the receiver refuses nothing:
// neither the Packs the sender wrote under the full window before the change
// nor, held behind a late head, those it writes after. Before the window
// followed the root it stayed at the leaf's size, the sender kept the whole
// leaf's window in flight, and the halved root refused what it could not hold.
func TestReceiveWindowFollowsRootLimit(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveWindowRootFixture(t)

		// two Packs leave under the full window before the root's limit drops
		var inflight []*windowRoundFrame
		for slot := 1; slot <= 2; slot++ {
			if !f.send(slot, time.Second) {
				t.Fatal("the sender refused a Pack inside the full window")
			}
			inflight = append(inflight, f.take(f.senderOut))
		}
		f.root.SetTotalByteCount(receiveWindowRootByteCount / 2)
		refusals := f.refusals()
		for _, frame := range inflight {
			f.forward(frame, f.receiverIn)
		}
		acks := f.takeAcknowledgements()
		if window := acks[0].ack.GetReceiveWindowByteCount(); window != receiveWindowRootHalfWindow {
			t.Errorf("the first acknowledgement after the root halved advertised %d; want %d", window, receiveWindowRootHalfWindow)
		}
		f.forwardAcknowledgements(acks)
		if f.refusals() != refusals || f.acked.Load() != 2 || f.root.UsedByteCount() != 0 {
			t.Fatalf("Packs sent under the full window were refused after the root halved: refusals=%d acked=%d",
				f.refusals()-refusals, f.acked.Load())
		}
		advertised, _ := f.sequence.receivedWindowAdvertisement()
		window := f.sequence.sendWindowSnapshot(time.Now()).Window
		if advertised != ByteCount(receiveWindowRootHalfWindow) || ByteCount(receiveWindowRootHalfWindow) < window {
			t.Errorf("the sender kept a window past the halved advertisement: advertised=%d window=%d", advertised, window)
		}

		// the sender fills what it may hold unacknowledged, and stops
		f.startProducer(3, 30)
		written := f.written()
		encoded, largest := ByteCount(0), ByteCount(0)
		for _, frame := range written {
			encoded += ByteCount(len(frame.bytes))
			largest = max(largest, ByteCount(len(frame.bytes)))
		}
		if len(written) < 2 || ByteCount(receiveWindowRootHalfWindow)+largest < encoded {
			t.Errorf("the sender sent past the halved window: %d Packs, %d encoded bytes, window %d",
				len(written), encoded, receiveWindowRootHalfWindow)
		}

		// the head arrives last, so every later Pack is held at once
		refusals = f.refusals()
		for _, frame := range written[1:] {
			f.forward(frame, f.receiverIn)
		}
		held := f.rx.UsedByteCount()
		f.forward(written[0], f.receiverIn)
		f.forwardAcknowledgements(f.takeAcknowledgements())
		if refused := f.refusals() - refusals; refused != 0 {
			t.Errorf("the halved root refused %d of %d Packs the sender wrote under its window (held %d of %d bytes)",
				refused, len(written), held, f.root.TotalByteCount())
		}
		if f.rx.UsedByteCount() != 0 || f.root.UsedByteCount() != 0 {
			t.Errorf("the delivered transfer kept RX custody: rx=%d root=%d", f.rx.UsedByteCount(), f.root.UsedByteCount())
		}
		t.Logf("[receive-window-root] half=%d written=%d encoded=%d held=%d", receiveWindowRootHalfWindow, len(written), encoded, held)
	})
}

// A sender stalled at the halved window behind a late head, its later Packs
// selectively acknowledged, learns the full window as soon as the root grows
// back: the receiver repeats its latest acknowledgement with the new window,
// as no round-trip evidence, and the sender writes new Packs before the head
// arrives. Nothing is retransmitted for it.
func TestReceiveWindowGrowsBackWithRootLimit(t *testing.T) {
	withBothAckForms(t, testReceiveWindowGrowsBackWithRootLimit)
}

func testReceiveWindowGrowsBackWithRootLimit(t *testing.T, grouped bool) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveWindowRootFixture(t, func(settings *ReceiveBufferSettings) {
			settings.SuppressGroupedAck = !grouped
		})
		f.root.SetTotalByteCount(receiveWindowRootByteCount / 2)
		if !f.send(1, time.Second) {
			t.Fatal("the sender refused a Pack inside its window")
		}
		f.forward(f.take(f.senderOut), f.receiverIn)
		f.forwardAcknowledgements(f.takeAcknowledgements())
		if advertised, _ := f.sequence.receivedWindowAdvertisement(); advertised != ByteCount(receiveWindowRootHalfWindow) {
			t.Fatalf("the sender did not learn the halved window: %d", advertised)
		}

		f.startProducer(2, 30)
		written := f.written()
		for _, frame := range written[1:] {
			f.forward(frame, f.receiverIn)
		}
		f.forwardAcknowledgements(f.takeAcknowledgements())
		highest := written[len(written)-1].pack.SequenceNumber
		for _, frame := range f.written() {
			// a recovery of the late head is the sender's own business
			if frame.pack.SequenceNumber != written[0].pack.SequenceNumber {
				t.Fatalf("the sender passed the halved window behind its late head: Pack %d", frame.pack.SequenceNumber)
			}
			f.drop(frame)
		}

		f.root.SetTotalByteCount(receiveWindowRootByteCount)
		synctest.Wait()
		if len(f.receiverOut) == 0 {
			t.Fatal("the receiver did not publish the grown window")
		}
		updates := f.takeAcknowledgements()
		update := updates[0].ack
		if update.GetReceiveWindowByteCount() != receiveWindowRootFullWindow || update.Tag != nil ||
			update.ReceiverAckDelayMicros != nil || len(updates) != 1 {
			t.Fatalf("the window update was not one untimed acknowledgement of the full window: %+v (%d)", update, len(updates))
		}
		f.forwardAcknowledgements(updates)
		if advertised, _ := f.sequence.receivedWindowAdvertisement(); advertised != ByteCount(receiveWindowRootFullWindow) {
			t.Fatalf("the stalled sender did not read the window update: %d", advertised)
		}
		grown := f.written()
		if len(grown) == 0 {
			t.Fatal("the sender wrote nothing in the grown window before its head arrived")
		}
		for _, frame := range grown {
			if frame.pack.SequenceNumber <= highest {
				t.Fatalf("the window update made the sender retransmit Pack %d", frame.pack.SequenceNumber)
			}
		}

		refusals := f.refusals()
		f.forward(written[0], f.receiverIn)
		for _, frame := range grown {
			f.forward(frame, f.receiverIn)
		}
		f.forwardAcknowledgements(f.takeAcknowledgements())
		if f.refusals() != refusals || f.acked.Load() != int64(1+len(written)+len(grown)) {
			t.Errorf("the grown window was not delivered whole: refusals=%d acked=%d of %d",
				f.refusals()-refusals, f.acked.Load(), 1+len(written)+len(grown))
		}
		t.Logf("[receive-window-root] stalled=%d grown=%d", len(written), len(grown))
	})
}
