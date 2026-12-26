package connect

import (
	"slices"
	"sync"
	"unsafe"

	"google.golang.org/protobuf/proto"
)

// Exact admission is opt-in for mobile. Unlike the legacy per-flow floor,
// every retained owner participates in the same atomic aggregate ceiling.
func (self *transferItem) reserveMemory(budget *TransferMemoryBudget, byteCount ByteCount) bool {
	if budget == nil {
		return true
	}
	if self.memoryBudget != nil {
		panic("transfer owner already has a memory reservation")
	}
	if !budget.TryReserve(byteCount) {
		return false
	}
	self.memoryBudget = budget
	self.queueByteCount = byteCount
	return true
}

// reserveMemoryWithCredit takes up to *creditByteCount of byteCount from a
// reservation the caller already holds in budget, and reserves only the rest.
// The credit moves to this item without touching the budget, so no other owner
// can take the bytes between the promise and the arrival it was made for.
func (self *transferItem) reserveMemoryWithCredit(budget *TransferMemoryBudget, byteCount ByteCount, creditByteCount *ByteCount) bool {
	if budget == nil {
		return true
	}
	if self.memoryBudget != nil {
		panic("transfer owner already has a memory reservation")
	}
	root := budget.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	credit := min(max(0, *creditByteCount), byteCount)
	if remainder := byteCount - credit; 0 < remainder && !budget.tryReserveWithLock(remainder) {
		return false
	}
	*creditByteCount -= credit
	self.memoryBudget = budget
	self.queueByteCount = byteCount
	return true
}

func (self *transferItem) releaseMemory() {
	if budget := self.memoryBudget; budget != nil {
		self.memoryBudget = nil
		budget.Release(self.queueByteCount)
	}
}

func retainedMessageCapacity(byteCount ByteCount) ByteCount {
	for _, pool := range orderedMessagePools() {
		if byteCount <= ByteCount(pool.size) {
			return ByteCount(pool.size) + MessagePoolMetaByteCount
		}
	}
	return addReceiveQueueByteCount(byteCount, MessagePoolMetaByteCount)
}

// What a Pack's admission reserves for it: the root of the largest wire it
// could become (frameByteCount, a head with its full contract), two more such
// roots for decoding and rewriting a full head/contract (four with the legacy
// protocol), and a rounded owner envelope for the item, its queue, map and
// ACK-lookup entries, decoded protobuf frames and allocator rounding. So a
// full budget can make progress without releasing a still-live retry owner or
// borrowing memory. Once the Pack's wire is built it keeps only what it holds
// (settleRetainedSendItem), and the rewrite's part moves to its sequence's
// rewrite reserve (sendRewriteReserve).
func (self *sendItem) retainedMemoryByteCount(frameByteCount ByteCount, frameCount int, legacy bool) ByteCount {
	root := retainedMessageCapacity(frameByteCount)
	byteCount := addReceiveQueueByteCount(root, root)
	byteCount = addReceiveQueueByteCount(byteCount, root)
	if legacy {
		// v1 decodes the nested Frame.MessageBytes before decoding Pack, then
		// re-marshals Pack before TransferFrame. Both are additional roots.
		byteCount = addReceiveQueueByteCount(byteCount, addReceiveQueueByteCount(root, root))
	}
	return addReceiveQueueByteCount(byteCount, self.admissionOwnerByteCount(frameCount))
}

// The owner envelope of retainedMemoryByteCount, rounded up to whole KiB.
func (self *sendItem) admissionOwnerByteCount(frameCount int) ByteCount {
	ownerBytes := ByteCount(unsafe.Sizeof(sendItem{})) + 128*(ByteCount(frameCount)+4) + 128
	byteCount := (ownerBytes + 1023) / 1024 * 1024
	if self.acks.overflow != nil {
		byteCount = addReceiveQueueByteCount(byteCount,
			(ByteCount(unsafe.Sizeof(sendAckSetOverflow{}))+1023)/1024*1024)
	}
	return byteCount
}

// The heap per retained item for its entries in the resend queue's heap,
// ordered list and message id and sequence number maps and in the sequence's
// item list, with room for those tables' growth.
const sendItemEntryByteCount = ByteCount(128)

// What a retained item whose wire is built holds: its wire root, as the
// allocator sizes it, and its owner (heldOwnerByteCount). On the host, 1024
// unacknowledged single-frame Packs of 1400-B ip packets held one 2-KiB-class
// root each (2060 B, 2304 B allocated) and 653 B of other heap each, the
// item's 640 B among it (2026-12-18); this charges each 3072 B.
func (self *sendItem) heldMemoryByteCount() ByteCount {
	return addReceiveQueueByteCount(
		retainedAllocationByteCount(retainedMessageCapacity(ByteCount(len(self.transferFrameBytes)))),
		self.heldOwnerByteCount(),
	)
}

// The item (pooled, so its struct is live while it is retained), its
// acknowledgement overflow when it has one, as the allocator sizes them, and
// its queue entries (sendItemEntryByteCount). Nothing per frame: the frames'
// roots return to the pools once the wire is built.
func (self *sendItem) heldOwnerByteCount() ByteCount {
	byteCount := addReceiveQueueByteCount(
		retainedAllocationByteCount(ByteCount(unsafe.Sizeof(sendItem{}))),
		sendItemEntryByteCount,
	)
	if self.acks.overflow != nil {
		byteCount = addReceiveQueueByteCount(byteCount,
			retainedAllocationByteCount(ByteCount(unsafe.Sizeof(sendAckSetOverflow{}))))
	}
	return byteCount
}

// What the admission of an item adds to its owner by rounding it up.
func (self *sendItem) ownerRoundingByteCount(frameCount int) ByteCount {
	return max(0, self.admissionOwnerByteCount(frameCount)-self.heldOwnerByteCount())
}

// The most of its admission that an admitted item keeps in the budget once its
// wire is built, with what the rewrite reserve takes of it
// (settleRetainedSendItem).
func (self *sendItem) settledMemoryByteCount(frameCount int) ByteCount {
	return max(0, self.queueByteCount-self.ownerRoundingByteCount(frameCount))
}

// The heap the runtime allocates for byteCount bytes, for the sizes a retained
// send item holds: the message pools' roots (each class with its metadata
// tail) and the item's own structs, each measured once by an allocation of
// its size. Any other size, such as an unpooled root past the largest class,
// is rounded up to whole 8-KiB pages, never less than its size class.
func retainedAllocationByteCount(byteCount ByteCount) ByteCount {
	for _, size := range retainedAllocationSizes() {
		if size.requested == byteCount {
			return size.allocated
		}
	}
	return (byteCount + 8191) / 8192 * 8192
}

type retainedAllocationSize struct {
	requested ByteCount
	allocated ByteCount
}

var retainedAllocationSizes = sync.OnceValue(func() []retainedAllocationSize {
	requested := []ByteCount{
		ByteCount(unsafe.Sizeof(sendItem{})),
		ByteCount(unsafe.Sizeof(sendAckSetOverflow{})),
	}
	for _, pool := range orderedMessagePools() {
		requested = append(requested, ByteCount(pool.size)+MessagePoolMetaByteCount)
	}
	sizes := make([]retainedAllocationSize, 0, len(requested))
	for _, byteCount := range requested {
		// a nil slice grown to n takes the allocator's size class for n
		allocated := ByteCount(cap(slices.Grow([]byte(nil), int(byteCount))))
		sizes = append(sizes, retainedAllocationSize{requested: byteCount, allocated: allocated})
	}
	return sizes
})

// Once an admitted item's wire is built (frameCount frames), keeps on it what
// it holds (heldMemoryByteCount). The rest of its admission is the owner's
// rounding and a rewrite's scratch and growth: the sequence's rewrite reserve
// takes the rewrite's part, up to what it keeps, and the rest goes back to the
// budget. An item whose admission is below what it holds keeps its admission.
func (self *SendSequence) settleRetainedSendItem(item *sendItem, frameCount int) {
	budget := item.memoryBudget
	if budget == nil {
		return
	}
	excess := item.queueByteCount - item.heldMemoryByteCount()
	if excess <= 0 {
		return
	}
	rewrite := max(0, excess-item.ownerRoundingByteCount(frameCount))
	kept := ByteCount(0)
	if reserve := self.rewriteReserveFor(budget); reserve != nil {
		kept = reserve.fill(item, rewrite)
	}
	item.queueByteCount -= excess
	if kept < excess {
		budget.Release(excess - kept)
	}
}

// The sequence's rewrite reserve in budget, made on its first settled item. A
// sequence's retained items all charge its resend queue's budget; an item
// charged elsewhere gets none.
func (self *SendSequence) rewriteReserveFor(budget *TransferMemoryBudget) *sendRewriteReserve {
	reserve := self.rewriteReserve.Load()
	if reserve == nil {
		self.rewriteReserve.CompareAndSwap(nil, newSendRewriteReserve(budget))
		reserve = self.rewriteReserve.Load()
	}
	if reserve.budget != budget {
		return nil
	}
	return reserve
}

// Called before allocating a replacement frame of frameByteCount bytes, which
// the item will hold in place of its wire: what it would then hold
// (heldMemoryByteCount) past its charge is growth. The growth comes from the
// budget, or, when the budget is full, is lent by the sequence's rewrite
// reserve, which holds a rewrite's growth for this, so a full budget does not
// stall a head rewrite. Refused only when neither has it. An item still
// charged its whole admission has its rewrite's growth in its charge.
func (self *sendItem) reserveFrameRewrite(reserve *sendRewriteReserve, frameByteCount ByteCount) bool {
	if self.memoryBudget == nil {
		return true
	}
	held := addReceiveQueueByteCount(
		retainedAllocationByteCount(retainedMessageCapacity(frameByteCount)),
		self.heldOwnerByteCount(),
	)
	growth := held - self.queueByteCount
	if growth <= 0 {
		return true
	}
	if self.memoryBudget.TryReserve(growth) {
		self.queueByteCount += growth
		return true
	}
	return reserve != nil && reserve.budget == self.memoryBudget && reserve.lend(self, growth)
}

// A promised predecessor draws first on the reservation its committed
// successor made for it (see transfer_receive_hold_promise.go).
func (self *ReceiveSequence) reserveHeldItem(item *receiveItem, promised bool) bool {
	if item.noBudget {
		return true
	}
	if !self.receiveQueue.lifetimeBudget {
		return true
	}
	if item.memoryBudget != nil {
		return item.memoryBudget == self.receiveQueue.budget
	}
	if promised {
		return item.reserveMemoryWithCredit(self.receiveQueue.budget, item.QueueByteCount(), &self.holdPromise.reservedByteCount)
	}
	return item.reserveMemory(self.receiveQueue.budget, item.QueueByteCount())
}

// Covers both protocol encodings, bounded per-frame field overhead, and a
// future full-contract head. This is evaluated before allocating wire bytes.
func (self *SendSequence) retainedSendFrameByteCount(messageByteCount ByteCount, frameCount int) ByteCount {
	byteCount := addReceiveQueueByteCount(messageByteCount, 512+32*ByteCount(frameCount))
	if self.sendContract != nil {
		byteCount = addReceiveQueueByteCount(byteCount, ByteCount(proto.Size(self.sendContract.contract)))
	}
	return byteCount
}

func (self *SendSequence) retainedSendPackByteCount(pack *SendPack) ByteCount {
	contractBytes := ByteCount(0)
	if self.sendContract != nil {
		contractBytes = ByteCount(proto.Size(self.sendContract.contract))
	}
	return self.retainedSendPackByteCountWithContractBytes(pack, contractBytes)
}

func (self *SendSequence) retainedSendPackByteCountWithContractBytes(pack *SendPack, contractBytes ByteCount) ByteCount {
	frames := pack.frameList()
	frameCount := len(frames)
	if pack.logicalGroup {
		maxFrames, maxMessageByteCount := pack.groupChunkLimits()
		frameCount = nextSendGroupChunkEndWithLimits(pack.Frames, pack.groupFrameIndex,
			maxFrames, maxMessageByteCount) - pack.groupFrameIndex
	}
	return addReceiveQueueByteCount(pack.dispositionRange(0, len(frames)).memoryByteCount(), (&sendItem{}).retainedMemoryByteCount(
		addReceiveQueueByteCount(pack.nextSerializedMessageByteCount(), 512+32*ByteCount(frameCount)+contractBytes),
		frameCount, self.sendBufferSettings.ProtocolVersion < 2))
}

func (self *SendSequence) retainedSendPackFits(pack *SendPack) bool {
	if pack.NoBudget {
		return true
	}
	if pack.logicalGroup && self.contractMultiRouteWriter != nil {
		// Eligibility and materialization must describe the same H1 chunk.
		// A first selection without a writer is rechecked atomically after
		// opening it; established writers can pin before selection itself.
		self.pinLogicalGroupChunkLimits(pack, self.transferFlightPolicy())
	}
	if !self.resendQueue.lifetimeBudget || self.resendQueue.budget == nil {
		return true
	}
	required := self.retainedSendPackByteCount(pack)

	if credit := pack.ackRecord().preparedMemory(); credit != nil {
		credit.require(required)
	}
	return required <= self.resendQueue.budget.Available()+self.resendMemoryGrant+pack.preparedMemoryBytes(self.resendQueue.budget)
}
