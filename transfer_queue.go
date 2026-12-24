package connect

import (
	"container/heap"
	"slices"
	"sync"
	"unsafe"
)

type transferQueueItem interface {
	MessageId() Id
	MessageByteCount() ByteCount
	QueueByteCount() ByteCount
	SequenceNumber() uint64
	HeapIndex() int
	SetHeapIndex(int)
	MaxHeapIndex() int
	SetMaxHeapIndex(int)
}

type transferItem struct {
	messageId        Id
	messageByteCount ByteCount
	// queueByteCount can charge retained backing classes and owner envelopes
	// independently from the protocol/accounting byte count. Zero preserves
	// the base MessageByteCount charge; sendItem supplies its encoded-frame
	// override explicitly.
	queueByteCount ByteCount
	// Retained mobile owners keep their reservation while temporarily removed
	// from a queue (retry, ordered delivery, or teardown).
	memoryBudget   *TransferMemoryBudget
	sequenceNumber uint64

	// the index of the item in the heap
	heapIndex int32
	// the index of the item in the max heap
	maxHeapIndex int32
}

// transferQueueItem implementation

func (self *transferItem) MessageId() Id {
	return self.messageId
}

func (self *transferItem) MessageByteCount() ByteCount {
	return self.messageByteCount
}

func (self *transferItem) QueueByteCount() ByteCount {
	if 0 < self.queueByteCount {
		return self.queueByteCount
	}
	return self.messageByteCount
}

func (self *transferItem) SequenceNumber() uint64 {
	return self.sequenceNumber
}

func (self *transferItem) HeapIndex() int {
	return int(self.heapIndex)
}

func (self *transferItem) SetHeapIndex(heapIndex int) {
	self.heapIndex = int32(heapIndex)
}

func (self *transferItem) MaxHeapIndex() int {
	return int(self.maxHeapIndex)
}

func (self *transferItem) SetMaxHeapIndex(maxHeapIndex int) {
	self.maxHeapIndex = int32(maxHeapIndex)
}

type TransferQueueCmpFunction[T transferQueueItem] func(a T, b T) int

// ordered by sequenceNumber
type transferQueue[T transferQueueItem] struct {
	orderedItems []T
	maxHeap      *transferQueueMaxHeap[T]
	// message_id -> item
	messageIdItems      map[Id]T
	sequenceNumberItems map[uint64]T
	// byteCount is the protocol/message total used by the per-sequence max and
	// diagnostics. queueByteCount is the retained-allocation total used by the
	// optional shared budget. They are identical for legacy/send queues; mobile
	// receive queues can charge backing size classes without shrinking the
	// useful per-flow payload window.
	byteCount      ByteCount
	queueByteCount ByteCount
	// Receive protocol owners consume no DATA bytes. Track their queued
	// cardinality through the heap, without scanning unrelated DATA owners.
	protocolItemCount int
	stateLock         sync.Mutex

	// shared budget accounting (see `TransferMemoryBudget`): the bytes held
	// above `minByteCount` are borrowed from `budget`. every byte count
	// change funnels through `updateByteCountWithLock`, so every add and
	// removal path reserves/releases by construction. nil budget disables
	// borrowing (independent per-queue caps).
	budget            *TransferMemoryBudget
	minByteCount      ByteCount
	borrowedByteCount ByteCount
	floorRegistered   bool
	lifetimeBudget    bool
	// The most items the index has held, and what it counts for them in the
	// budget (countIndexWithLock).
	indexItemCount int
	indexByteCount ByteCount

	// Optional retained controls share this queue's existing local window.
	// Their detached ledger never holds a queue or source back-reference.
	retainedControl       *transferQueueRetainedControl
	retainedControlClosed bool

	cmp TransferQueueCmpFunction[T]
}

func newTransferQueue[T transferQueueItem](cmp TransferQueueCmpFunction[T]) *transferQueue[T] {
	transferQueue := &transferQueue[T]{
		orderedItems:        []T{},
		maxHeap:             newTransferQueueMaxHeap[T](cmp),
		messageIdItems:      map[Id]T{},
		sequenceNumberItems: map[uint64]T{},
		byteCount:           0,
		cmp:                 cmp,
	}
	heap.Init(transferQueue)
	return transferQueue
}

// Budget is the shared budget this queue borrows above its floor from, or nil
// when it is bounded only by its own maximum. Read to bound a window by what
// the budget will lend rather than by a per-queue constant.
// ObtainableByteCount is the most this queue could hold as the shared pool
// stands: its guaranteed floor, plus what it has already borrowed, plus what
// is left unreserved. Zero means there is no shared budget and the caller's
// own maximum is the only bound.
//
// A per-sequence rule that reports the pool's total instead is claiming
// permission it cannot obtain, which is what a campaign reads when it asks why
// a provider serving many clients did not reach the number its windows said it
// would (THROUGHPUTFIX §37.22).
func (self *transferQueue[T]) ObtainableByteCount() ByteCount {
	self.stateLock.Lock()
	budget := self.budget
	minByteCount := self.minByteCount
	borrowedByteCount := self.borrowedByteCount
	self.stateLock.Unlock()
	if budget == nil {
		return 0
	}
	return minByteCount + borrowedByteCount + budget.Available()
}

func (self *transferQueue[T]) Budget() *TransferMemoryBudget {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.budget
}

// setBudget attaches a shared budget with a guaranteed floor. Set before the
// queue is used; the floor and budget do not change afterwards.
func (self *transferQueue[T]) setBudget(budget *TransferMemoryBudget, minByteCount ByteCount) {
	if self.budget != nil && self.floorRegistered {
		self.budget.removeFloor(self.minByteCount)
		self.floorRegistered = false
	}
	self.budget = budget
	self.minByteCount = minByteCount
	if budget != nil {
		budget.addFloor(minByteCount)
		self.floorRegistered = true
	}
}

// The item, not its heap membership, owns exact retained admission. Per-flow
// floors remain a window-sizing policy, never permission to overdraw memory.
func (self *transferQueue[T]) setLifetimeBudget() {
	self.setBudget(self.budget, 0)
	self.lifetimeBudget = true
}

// LendableByteCount is what this queue's pool would lend it at full demand:
// the pool less the floors guaranteed to the other queues attached to it. The
// static permission ceiling, read now rather than frozen when settings were
// built. Zero has two meanings, which Budget tells apart: no shared pool, or
// a pool the other queues' floors take whole, which lends this queue nothing
// past its own floor.
func (self *transferQueue[T]) LendableByteCount() ByteCount {
	self.stateLock.Lock()
	budget := self.budget
	minByteCount := self.minByteCount
	self.stateLock.Unlock()
	if budget == nil {
		return 0
	}
	return budget.LendableByteCount(minByteCount)
}

// updateByteCountWithLock applies a byte count change and maintains the
// borrowed = max(0, byteCount-minByteCount) invariant against the shared
// budget. every add and removal funnels through here, so releases can not be
// missed on any exit path.
func (self *transferQueue[T]) updateByteCountWithLock(
	deltaByteCount ByteCount,
	deltaQueueByteCount ByteCount,
) {
	self.byteCount += deltaByteCount
	self.queueByteCount += deltaQueueByteCount
	if self.budget != nil {
		borrowTargetByteCount := max(0, self.queueByteCount-self.minByteCount)
		if self.lifetimeBudget {
			self.borrowedByteCount = borrowTargetByteCount
			return
		}
		if borrowTargetByteCount < self.borrowedByteCount {
			self.budget.Release(self.borrowedByteCount - borrowTargetByteCount)
			self.borrowedByteCount = borrowTargetByteCount
		} else if self.borrowedByteCount < borrowTargetByteCount {
			self.budget.Reserve(borrowTargetByteCount - self.borrowedByteCount)
			self.borrowedByteCount = borrowTargetByteCount
		}
	}
}

// CanAdd reports whether the queue can grow by `byteCount` more bytes while
// staying under `maxByteCount` and, above the floor, within the shared
// budget headroom (see `TransferMemoryBudget`). An empty queue always admits
// (at least one item is always allowed). Use a zero byteCount when the next
// message size is unknown (approximate admission); it still requires budget
// headroom to grow above the floor.
func (self *transferQueue[T]) CanAdd(byteCount ByteCount, maxByteCount ByteCount) bool {
	return self.CanAddWithQueueByteCount(byteCount, byteCount, maxByteCount)
}

// CanAddWithQueueByteCount keeps the per-sequence protocol window independent
// from aggregate retained-allocation accounting. This matters for mobile H1:
// a 1,500-byte frame may retain a 2-KiB packet root and an owner envelope, but
// it should still consume only 1,500 bytes of the useful per-flow
// bandwidth-delay window.
func (self *transferQueue[T]) CanAddWithQueueByteCount(
	byteCount ByteCount,
	queueByteCount ByteCount,
	maxByteCount ByteCount,
) bool {
	return self.CanAddWithQueueByteCountAndCredit(byteCount, queueByteCount, maxByteCount, 0)
}

// CanAddWithQueueByteCountAndCredit is CanAddWithQueueByteCount for an
// arrival whose retained bytes were already reserved, up to creditByteCount,
// by the owner that promised to admit it. The window test is the same
// transferQueueWindowAdmits predicate a receive hold commits against.
func (self *transferQueue[T]) CanAddWithQueueByteCountAndCredit(
	byteCount ByteCount,
	queueByteCount ByteCount,
	maxByteCount ByteCount,
	creditByteCount ByteCount,
) bool {
	admit, _ := self.canAddOutcome(byteCount, queueByteCount, maxByteCount, creditByteCount)
	return admit
}

// The CanAddWithQueueByteCountAndCredit test, and whether the queue's own
// window admits the arrival. A refusal the window admits is the shared
// budget's alone: the pool has no room for what this queue would hold.
func (self *transferQueue[T]) canAddOutcome(
	byteCount ByteCount,
	queueByteCount ByteCount,
	maxByteCount ByteCount,
	creditByteCount ByteCount,
) (admit bool, windowAdmits bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	// always allow at least one item
	if len(self.orderedItems) == 0 && !self.lifetimeBudget {
		return true, true
	}
	if !transferQueueWindowAdmits(self.windowByteCountWithLock(), byteCount, maxByteCount) {
		return false, false
	}
	if self.budget == nil {
		return true, true
	}
	// probe at least one byte above the current size, so a zero byteCount
	// still requires headroom to grow above the floor
	probeByteCount := max(
		self.queueByteCount+queueByteCount,
		self.queueByteCount+1,
	)
	borrowTargetByteCount := max(0, probeByteCount-self.minByteCount)
	needByteCount := borrowTargetByteCount - self.borrowedByteCount
	if needByteCount <= creditByteCount {
		return true, true
	}
	return needByteCount-creditByteCount <= self.budget.Available(), true
}

// transferQueueWindowAdmits is the per-sequence window test: a queue holding
// byteCount protocol bytes can take an arrival of arrivalByteCount more only
// while the total stays strictly below maxByteCount.
func transferQueueWindowAdmits(byteCount ByteCount, arrivalByteCount ByteCount, maxByteCount ByteCount) bool {
	return byteCount+arrivalByteCount < maxByteCount
}

// Clear removes every item, releasing all borrowed budget. The items are
// returned for the caller to finalize (ack callbacks, pool returns). Used at
// sequence teardown, where the queue is dropped wholesale.
func (self *transferQueue[T]) Clear() []T {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	items := self.orderedItems
	self.orderedItems = []T{}
	self.protocolItemCount = 0
	self.maxHeap = newTransferQueueMaxHeap[T](self.cmp)
	clear(self.messageIdItems)
	clear(self.sequenceNumberItems)
	self.updateByteCountWithLock(-self.byteCount, -self.queueByteCount)
	self.budget.Uncount(self.indexByteCount)
	self.indexItemCount = 0
	self.indexByteCount = 0
	// Outstanding control leases release independently after teardown.
	self.retainedControlClosed = true
	// Teardown drops the queue wholesale, so its guaranteed floor is no longer
	// spoken for and the pool may lend those bytes to the queues that remain.
	if self.budget != nil && self.floorRegistered {
		self.budget.removeFloor(self.minByteCount)
		self.floorRegistered = false
	}
	return items
}

// Whether nothing in the queue holds bytes of the budget. What does not count
// there, as SYNs and bare acknowledgements do not, may still be queued.
func (self *transferQueue[T]) holdsNothing() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.queueByteCount == 0
}

func (self *transferQueue[T]) QueueSize() (int, ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.orderedItems), self.byteCount
}

func (self *transferQueue[T]) QueueSizeAndSummary(summaryf func(T) any) (int, ByteCount, []any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	var summary []any
	if summaryf != nil {
		for _, item := range self.orderedItems {
			summary = append(summary, summaryf(item))
		}
	}

	return len(self.orderedItems), self.byteCount, summary
}

func (self *transferQueue[T]) Add(item T) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.add(item)
}

// The caller owns stateLock, including when a send owner restores the ACK
// identity of an item which was temporarily detached for a rewrite.
func (self *transferQueue[T]) add(item T) {
	self.messageIdItems[item.MessageId()] = item
	self.sequenceNumberItems[item.SequenceNumber()] = item
	heap.Push(self, item)
	heap.Push(self.maxHeap, item)
	self.updateByteCountWithLock(item.MessageByteCount(), item.QueueByteCount())
	if self.indexItemCount < len(self.orderedItems) {
		self.countIndexWithLock()
	}
}

// Counts what the queue's two maps and two heaps hold in its budget: an item
// is charged for what it retains, and its place in the queue is charged by
// nothing else. It is small work, counted and never refused
// (TransferMemoryBudget.Count). None of the four gives memory back as items
// leave, so the count follows the most items the queue held, until Clear.
func (self *transferQueue[T]) countIndexWithLock() {
	self.indexItemCount = len(self.orderedItems)
	if self.budget == nil {
		return
	}
	itemByteCount := ByteCount(unsafe.Sizeof(*new(T)))
	byteCount := mapByteCount(self.indexItemCount, ByteCount(unsafe.Sizeof(Id{}))+itemByteCount) +
		mapByteCount(self.indexItemCount, 8+itemByteCount) +
		ByteCount(cap(self.orderedItems)+cap(self.maxHeap.orderedItems))*itemByteCount
	self.budget.Count(byteCount - self.indexByteCount)
	self.indexByteCount = byteCount
}

// What a map that has held entryCount entries of entryByteCount each, key and
// value, retains: its slots come in groups of 8 with 8 control bytes, double
// once more than 7 in 8 are taken, and are kept when entries leave.
func mapByteCount(entryCount int, entryByteCount ByteCount) ByteCount {
	if entryCount == 0 {
		return 0
	}
	slotCount := 8
	for 8 < entryCount && slotCount/8*7 < entryCount {
		slotCount *= 2
	}
	return ByteCount(slotCount/8) * (8 + 8*entryByteCount)
}

func (self *transferQueue[T]) ContainsMessageId(messageId Id) (sequenceNumber uint64, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	item, ok := self.messageIdItems[messageId]
	if !ok {
		return 0, false
	}
	return item.SequenceNumber(), true
}

func (self *transferQueue[T]) RemoveByMessageId(messageId Id) T {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	item, ok := self.messageIdItems[messageId]
	if !ok {
		var empty T
		return empty
	}
	return self.remove(item)
}

func (self *transferQueue[T]) RemoveBySequenceNumber(sequenceNumber uint64) T {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	item, ok := self.sequenceNumberItems[sequenceNumber]
	if !ok {
		var empty T
		return empty
	}
	return self.remove(item)
}

func (self *transferQueue[T]) GetByMessageId(messageId Id) T {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	item, ok := self.messageIdItems[messageId]
	if !ok {
		var empty T
		return empty
	}
	return item
}

func (self *transferQueue[T]) GetBySequenceNumber(sequenceNumber uint64) T {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	item, ok := self.sequenceNumberItems[sequenceNumber]
	if !ok {
		var empty T
		return empty
	}
	return item
}

func (self *transferQueue[T]) remove(item T) T {
	delete(self.messageIdItems, item.MessageId())
	delete(self.sequenceNumberItems, item.SequenceNumber())
	item_ := heap.Remove(self, item.HeapIndex())
	if any(item) != item_ {
		panic("Heap invariant broken.")
	}
	heap.Remove(self.maxHeap, item.MaxHeapIndex())
	self.updateByteCountWithLock(-item.MessageByteCount(), -item.QueueByteCount())
	return item
}

func (self *transferQueue[T]) RemoveFirst() T {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if len(self.orderedItems) == 0 {
		var empty T
		return empty
	}

	item := heap.Remove(self, 0).(T)
	heap.Remove(self.maxHeap, item.MaxHeapIndex())
	delete(self.messageIdItems, item.MessageId())
	delete(self.sequenceNumberItems, item.SequenceNumber())
	self.updateByteCountWithLock(-item.MessageByteCount(), -item.QueueByteCount())
	return item
}

// UnorderedItems appends the queue's items to buf in whatever order the heap
// holds them. For a caller that only needs to touch every item, which does not
// pay for the sort AscendingItems does.
func (self *transferQueue[T]) UnorderedItems(buf []T) []T {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append(buf[:0], self.orderedItems...)
}

// AscendingItems appends the queue's items to buf in the queue's own order,
// smallest first. The backing store is a heap, so only its head is ordered;
// a caller that needs the whole run in order pays a sort, and passes its own
// buffer so a hot path does not allocate per call.
func (self *transferQueue[T]) AscendingItems(buf []T) []T {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	buf = append(buf[:0], self.orderedItems...)
	slices.SortFunc(buf, self.cmp)
	return buf
}

func (self *transferQueue[T]) PeekFirst() T {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if len(self.orderedItems) == 0 {
		var empty T
		return empty
	}
	return self.orderedItems[0]
}

func (self *transferQueue[T]) PeekLast() T {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	return self.maxHeap.PeekFirst()
}

// heap.Interface

func (self *transferQueue[T]) Push(x any) {
	item := x.(T)
	item.SetHeapIndex(len(self.orderedItems))
	self.orderedItems = append(self.orderedItems, item)
	if receive, ok := x.(*receiveItem); ok && receive.noBudget {
		self.protocolItemCount++
	}
}

func (self *transferQueue[T]) Pop() any {
	n := len(self.orderedItems)
	i := n - 1
	var empty T
	item := self.orderedItems[i]
	self.orderedItems[i] = empty
	self.orderedItems = self.orderedItems[:n-1]
	if receive, ok := any(item).(*receiveItem); ok && receive.noBudget {
		self.protocolItemCount--
	}
	return item
}

// sort.Interface

func (self *transferQueue[T]) Len() int {
	return len(self.orderedItems)
}

func (self *transferQueue[T]) Less(i int, j int) bool {
	return self.cmp(self.orderedItems[i], self.orderedItems[j]) < 0
}

func (self *transferQueue[T]) Swap(i int, j int) {
	a := self.orderedItems[i]
	b := self.orderedItems[j]
	b.SetHeapIndex(i)
	self.orderedItems[i] = b
	a.SetHeapIndex(j)
	self.orderedItems[j] = a
}

// ordered by `sequenceNumber` descending
type transferQueueMaxHeap[T transferQueueItem] struct {
	orderedItems []T

	cmp TransferQueueCmpFunction[T]
}

func newTransferQueueMaxHeap[T transferQueueItem](cmp TransferQueueCmpFunction[T]) *transferQueueMaxHeap[T] {
	transferQueueMaxHeap := &transferQueueMaxHeap[T]{
		orderedItems: []T{},
		cmp:          cmp,
	}
	heap.Init(transferQueueMaxHeap)
	return transferQueueMaxHeap
}

func (self *transferQueueMaxHeap[T]) PeekFirst() T {
	if len(self.orderedItems) == 0 {
		var empty T
		return empty
	}
	return self.orderedItems[0]
}

// heap.Interface

func (self *transferQueueMaxHeap[T]) Push(x any) {
	item := x.(T)
	item.SetMaxHeapIndex(len(self.orderedItems))
	self.orderedItems = append(self.orderedItems, item)
}

func (self *transferQueueMaxHeap[T]) Pop() any {
	n := len(self.orderedItems)
	i := n - 1
	var empty T
	item := self.orderedItems[i]
	self.orderedItems[i] = empty
	self.orderedItems = self.orderedItems[:n-1]
	return item
}

// `sort.Interface`

func (self *transferQueueMaxHeap[T]) Len() int {
	return len(self.orderedItems)
}

func (self *transferQueueMaxHeap[T]) Less(i int, j int) bool {
	return 0 <= self.cmp(self.orderedItems[i], self.orderedItems[j])
}

func (self *transferQueueMaxHeap[T]) Swap(i int, j int) {
	a := self.orderedItems[i]
	b := self.orderedItems[j]
	b.SetMaxHeapIndex(i)
	self.orderedItems[i] = b
	a.SetMaxHeapIndex(j)
	self.orderedItems[j] = a
}
