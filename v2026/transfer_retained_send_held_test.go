// A retained Pack is charged what it holds once its wire is built: its wire
// root and its owner. The scratch and growth of a rewrite, which every Pack's
// admission paid and kept, are kept once per sequence (sendRewriteReserve).
// On the iOS settings an unacknowledged 1400-B ip packet was charged 14372 B
// against the 2.9 KB it holds, so 208 of them filled the 2.57-MiB resend
// budget (sdk memory_bound_scratch_transfer_test.go, 2026-12-17).
package connect

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The ip packet the tests send: a full-mtu packet, as a tunnel's tcp sends.
const retainedHeldTestPacketByteCount = 1400

func retainedHeldTestFrame() *protocol.Frame {
	packet := MessagePoolGet(retainedHeldTestPacketByteCount)
	clear(packet)
	return &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketToProvider, MessageBytes: packet, Raw: true}
}

// The sender's live send sequence to the receiver.
func retainedHeldTestSequence(t *testing.T, pair *deadlineTimerTestPair) *SendSequence {
	t.Helper()
	pair.a.sendBuffer.mutex.Lock()
	defer pair.a.sendBuffer.mutex.Unlock()
	for id, sequence := range pair.a.sendBuffer.sendSequences {
		if id.Destination == pair.bId {
			return sequence
		}
	}
	t.Fatal("no send sequence to the receiver")
	return nil
}

// 64 unacknowledged Packs of one ip packet each: each is charged what it
// holds, and the sequence keeps one rewrite's scratch and growth, not one per
// Pack.
func TestRetainedSendPackIsChargedWhatItHolds(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		root := NewTransferMemoryBudget(mib(64))
		sendBudget := NewTransferMemoryBudgetWithParent(mib(32), root)
		pair := newDeadlineTimerTestPair(t, func(a *ClientSettings, b *ClientSettings) {
			a.SendBufferSettings.WindowSizing = WindowSizingConstant
			a.SendBufferSettings.ApplyWindowSizing()
			// a parented budget selects exact retained accounting
			a.SendBufferSettings.ResendQueueBudget = sendBudget
			// the budget counts the queue alone, without sequence envelopes
			a.SendBufferSettings.SequenceMemoryByteCount = 0
			a.SendBufferSettings.ResendQueueMaxByteCount = mib(16)
			a.SendBufferSettings.IdleTimeout = time.Hour
		})
		pair.sendAcked(t, 0)
		synctest.Wait()
		// every later Pack is lost, so each stays retained for resend
		drop := func(*protocol.Pack) bool { return true }
		pair.drop.Store(&drop)
		before := sendBudget.UsedByteCount()

		const packCount = 64
		for range packCount {
			frame := retainedHeldTestFrame()
			if !pair.a.SendWithTimeout(frame, pair.bId, func(error) {}, 0) {
				MessagePoolReturn(frame.MessageBytes)
				t.Fatal("a Pack was not admitted")
			}
			synctest.Wait()
		}

		sequence := retainedHeldTestSequence(t, pair)
		queue := sequence.resendQueue
		queue.stateLock.Lock()
		itemCount := len(queue.orderedItems)
		charged := queue.queueByteCount
		held := ByteCount(0)
		for _, item := range queue.orderedItems {
			held += retainedHeldTestHeldByteCount(len(item.transferFrameBytes))
		}
		queue.stateLock.Unlock()
		// one Pack's admission: its root, a rewrite's two and its owner
		admission := (&sendItem{}).retainedMemoryByteCount(
			addReceiveQueueByteCount(retainedHeldTestPacketByteCount, 512+32), 1, false)
		used := sendBudget.UsedByteCount() - before
		// what the budget holds for the sequence besides its Packs' charges
		reserved := used - charged
		t.Logf("%d retained Packs: charged=%d (%d each) held=%d (%d each) budget_used=%d rewrite_reserve=%d admission=%d each",
			itemCount, charged, charged/ByteCount(max(1, itemCount)), held, held/ByteCount(max(1, itemCount)), used, reserved, admission)
		if itemCount != packCount {
			t.Fatalf("%d of %d Packs retained", itemCount, packCount)
		}
		if charged != held {
			t.Fatalf("the retained Packs are charged %d, %d each, but hold %d, %d each", charged, charged/packCount, held, held/packCount)
		}
		if reserved <= 0 || admission <= reserved {
			t.Fatalf("the sequence keeps %d besides its Packs, want one rewrite's scratch and growth, under one Pack's admission %d", reserved, admission)
		}
	})
}

// What a retained Pack of a wireByteCount-byte wire holds, sized apart from
// the charging code: its wire root (the pool class and its metadata tail) and
// its pooled item, each as the allocator rounds it, and 128 B for its entries
// in the resend queue's heap, list and maps and the sequence's item list. On
// the host, 1024 such Packs of 1400-B packets held 2304 B of root and 653 B
// of other heap each (2026-12-18).
func retainedHeldTestHeldByteCount(wireByteCount int) ByteCount {
	root := cap(slices.Grow([]byte(nil), int(retainedMessageCapacity(ByteCount(wireByteCount)))))
	item := cap(slices.Grow([]byte(nil), int(unsafe.Sizeof(sendItem{}))))
	return ByteCount(root + item + 128)
}

// A full-contract head rewrite whose wire needs a larger root, under a budget
// with nothing free, borrows the growth from the sequence's rewrite reserve
// rather than failing, which would end the sequence. The release of the
// rewritten head returns the growth to the reserve, and the release of the
// sequence's last Pack drains the reserve back to the budget.
func TestRetainedSendHeadRewriteUnderAFullBudgetBorrowsTheRewriteReserve(t *testing.T) {
	assertMessagePoolOwnership(t)
	budget := NewTransferMemoryBudget(mib(1))
	settings := DefaultSendBufferSettings()
	settings.ResendQueueBudget = budget
	settings.ResendQueueRetainedByteAccounting = true
	sequence := NewSendSequence(context.Background(), &Client{log: NewNoopLogger()}, nil,
		NewId(), MultiHopId{}, false, false, false, sequenceTlsRoleClient, false, settings)
	defer sequence.Close()
	// a contract whose full frame takes the head past the 2-KiB root class
	contractId := NewId()
	contract := &sequenceContract{contractId: contractId,
		contract: &protocol.Contract{StoredContractBytes: make([]byte, 1024)}}
	sequence.sendContract = contract
	sequence.openSendContracts[contractId] = contract

	// two Packs admitted and settled, as the send path does once each wire is
	// built: compact, without the contract's frame
	items := make([]*sendItem, 2)
	for index := range items {
		frame := retainedHeldTestFrame()
		frames := []*protocol.Frame{frame}
		item := takeSendItem()
		*item = sendItem{transferItem: transferItem{messageId: NewId(), sequenceNumber: uint64(index + 1)}, contractId: &contractId, expectsAck: true}
		admission := item.retainedMemoryByteCount(sequence.retainedSendFrameByteCount(MessageByteCount(frames), len(frames)), len(frames), false)
		if !item.reserveMemory(budget, admission) {
			t.Fatal("a Pack's admission was refused")
		}
		wire, err := ProtoMarshal(&protocol.TransferFrame{Pack: &protocol.Pack{
			MessageId: item.messageId.Bytes(), SequenceId: sequence.sequenceId.Bytes(), SequenceNumber: item.sequenceNumber,
			ContractId: contractId.Bytes(), Frames: frames,
		}})
		MessagePoolReturn(frame.MessageBytes)
		if err != nil {
			t.Fatal(err)
		}
		item.transferFrameBytes = wire
		sequence.settleRetainedSendItem(item, len(frames))
		items[index] = item
	}
	sequence.sendItems = slices.Clone(items)
	head, tail := items[0], items[1]
	reserve := sequence.rewriteReserve.Load()
	if reserve == nil || head.QueueByteCount() != head.heldMemoryByteCount() || tail.QueueByteCount() != tail.heldMemoryByteCount() {
		t.Fatal("the settled Packs did not keep what they hold")
	}
	reserved := reserve.ReservedByteCount()
	if budget.UsedByteCount() != head.QueueByteCount()+tail.QueueByteCount()+reserved {
		t.Fatalf("the budget holds %d, want the Packs' %d and %d and the reserve's %d",
			budget.UsedByteCount(), head.QueueByteCount(), tail.QueueByteCount(), reserved)
	}

	// nothing is free
	budget.SetTotalByteCount(budget.UsedByteCount())
	charged := head.QueueByteCount()
	rewritten, full, err := sequence.setHead(head, true)
	if err != nil {
		t.Fatalf("the head rewrite under a full budget failed: %v", err)
	}
	sequence.replaceSendItemFrame(head, rewritten)
	growth := head.heldMemoryByteCount() - charged
	if !full || growth <= 0 || head.QueueByteCount() != charged+growth || reserve.ReservedByteCount() != reserved-growth ||
		budget.UsedByteCount() != head.QueueByteCount()+tail.QueueByteCount()+reserve.ReservedByteCount() {
		t.Fatalf("the rewrite's growth %d was not lent by the reserve: full=%t charged=%d reserve=%d used=%d",
			growth, full, head.QueueByteCount(), reserve.ReservedByteCount(), budget.UsedByteCount())
	}

	// the head's release returns the growth to the reserve, which keeps it
	sequence.sendItems = sequence.sendItems[1:]
	sequence.returnSendItem(head)
	if reserve.ReservedByteCount() != reserved || budget.UsedByteCount() != tail.QueueByteCount()+reserved {
		t.Fatalf("the released head left the reserve %d (want %d) and the budget %d", reserve.ReservedByteCount(), reserved, budget.UsedByteCount())
	}
	// the last Pack's release drains it
	sequence.sendItems = nil
	sequence.returnSendItem(tail)
	if reserve.ReservedByteCount() != 0 {
		t.Fatalf("the reserve kept %d with no Pack left", reserve.ReservedByteCount())
	}
	assertRetainedBudgetBalance(t, budget)
}

// A rewrite reserve drained while a rewritten Pack still holds its lent
// growth: the growth goes back to the budget with the Pack.
func TestRetainedSendRewriteReserveDrainedWhileLentReleasesWithThePack(t *testing.T) {
	budget := NewTransferMemoryBudget(kib(64))
	reserve := newSendRewriteReserve(budget)
	item := &sendItem{}
	if !item.reserveMemory(budget, kib(4)) {
		t.Fatal("the Pack's reservation was refused")
	}
	// the Pack's settlement moved 8 KiB of its admission to the reserve
	if !budget.TryReserve(kib(8)) || reserve.fill(item, kib(8)) != kib(8) {
		t.Fatal("the reserve did not keep the rewrite's need")
	}
	if !reserve.lend(item, kib(2)) || item.QueueByteCount() != kib(6) || reserve.ReservedByteCount() != kib(6) {
		t.Fatal("the reserve did not lend the growth to the Pack")
	}
	if reserve.lend(item, kib(7)) {
		t.Fatal("the reserve lent more than it holds free")
	}
	reserve.drain()
	if reserve.ReservedByteCount() != 0 || budget.UsedByteCount() != kib(6) {
		t.Fatalf("the drain left the reserve %d and the budget %d", reserve.ReservedByteCount(), budget.UsedByteCount())
	}
	reserve.release(item)
	if item.QueueByteCount() != kib(4) || budget.UsedByteCount() != kib(4) {
		t.Fatalf("the lent growth did not go back to the budget: item=%d used=%d", item.QueueByteCount(), budget.UsedByteCount())
	}
	item.releaseMemory()
	assertRetainedBudgetBalance(t, budget)
}

// The rewrite reserve is the head's. Contract requests for Packs behind it,
// under a budget with nothing free, take none of it: each such Pack would keep
// what it borrowed until it is acknowledged, and the head's own rewrite would
// then be refused, which ends the sequence.
func TestRetainedSendContractRequestsBehindTheHeadLeaveItItsRewriteReserve(t *testing.T) {
	assertMessagePoolOwnership(t)
	budget := NewTransferMemoryBudget(mib(1))
	settings := DefaultSendBufferSettings()
	settings.ResendQueueBudget = budget
	settings.ResendQueueRetainedByteAccounting = true
	sequence := NewSendSequence(context.Background(), &Client{log: NewNoopLogger()}, nil,
		NewId(), MultiHopId{}, false, false, false, sequenceTlsRoleClient, false, settings)
	defer sequence.Close()
	contractId := NewId()
	contract := &sequenceContract{contractId: contractId,
		contract: &protocol.Contract{StoredContractBytes: make([]byte, 1024)}}
	sequence.sendContract = contract
	sequence.openSendContracts[contractId] = contract

	for index := range 6 {
		frames := []*protocol.Frame{retainedHeldTestFrame()}
		item := takeSendItem()
		*item = sendItem{transferItem: transferItem{messageId: NewId(), sequenceNumber: uint64(index + 1)}, contractId: &contractId, expectsAck: true}
		if !item.reserveMemory(budget, item.retainedMemoryByteCount(
			sequence.retainedSendFrameByteCount(MessageByteCount(frames), len(frames)), len(frames), false)) {
			t.Fatal("a Pack's admission was refused")
		}
		wire, err := ProtoMarshal(&protocol.TransferFrame{Pack: &protocol.Pack{
			MessageId: item.messageId.Bytes(), SequenceId: sequence.sequenceId.Bytes(), SequenceNumber: item.sequenceNumber, Frames: frames,
		}})
		MessagePoolReturn(frames[0].MessageBytes)
		if err != nil {
			t.Fatal(err)
		}
		item.transferFrameBytes = wire
		sequence.settleRetainedSendItem(item, len(frames))
		sequence.sendItems = append(sequence.sendItems, item)
		sequence.addResendItem(item)
	}
	reserve := sequence.rewriteReserve.Load()
	reserved := reserve.ReservedByteCount()
	budget.SetTotalByteCount(budget.UsedByteCount())

	for _, item := range sequence.sendItems[1:] {
		sequence.receiveContractMissing(item.messageId, contractId)
	}
	if reserve.ReservedByteCount() != reserved {
		t.Errorf("Packs behind the head borrowed %d of its %d rewrite reserve", reserved-reserve.ReservedByteCount(), reserved)
	}
	// the receiver lost the head's contract
	head := sequence.sendItems[0]
	if !sequence.receiveContractMissing(head.messageId, contractId) || !head.hasContractFrame {
		t.Error("the head's rewrite was refused under a full budget")
	}
	if used := budget.UsedByteCount(); budget.TotalByteCount() < used {
		t.Errorf("the rewrites hold %d of %d budgeted bytes", used, budget.TotalByteCount())
	}
	sequence.releaseRetainedSendItems(context.Canceled)
	assertRetainedBudgetBalance(t, budget)
}
