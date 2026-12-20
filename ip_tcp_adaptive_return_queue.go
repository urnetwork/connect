// Optional return batching uses exact incremental flow credit, never a fill timer.
package connect

import (
	"context"
	"sync"
)

// One producer and one callback consumer own a flow's read queue. Unbudgeted
// flows keep the original channel path. A budgeted queue holds at most its
// configured cold roots until an actual ready overflow obtains the callback
// workspace's claim (an adaptive queue, with a workspace). Its small bounded
// metadata stays in the flow's lifetime claim.
//
// A budgeted flow's packets are its working set, charged only while it holds
// them: the reader reserves each chunk's packets with the chunk's replay copy
// before it builds them (reserveChunk), each packet's charge goes with it into
// the queue and its callback's batch, and the batch's charges go back once its
// callback returns. An idle flow holds its lifetime claim alone.
type tcpReturnReadQueue struct {
	ctx          context.Context
	ordinary     chan []byte
	maximumBatch int
	coldBatch    int
	batch        [][]byte

	stateLock    sync.Mutex
	packets      [][]byte
	maximumQueue int
	closed       bool
	callback     bool
	ready        chan struct{}
	capacity     chan struct{}
	workspace    *tcpReturnBatchWorkspace
	memory       natMemoryReservation
	// Each queued packet's charge, parallel to packets: a data packet's
	// (natTcpReturnPacketChargeByteCount), none for a prepaid control.
	// packetMemory holds the charges of the queued packets and of the
	// callback's batch, callbackCharge the batch's part.
	charges        []ByteCount
	packetMemory   natMemoryReservation
	callbackCharge ByteCount
	// The ledger a chunk's charges come from (TcpSequence.returnMemoryBudget):
	// the flow's memory budget, each data packet charged
	// packetChargeByteCount, or without one the return queue budget, charged
	// the replay copies alone.
	chunkBudget           *TransferMemoryBudget
	packetChargeByteCount ByteCount
	// Nil preserves production behavior; tests park the actual budget result.
	afterFundingAttemptForTest func(bool)
	// Nil in production. Called on the reader's goroutine when the ledger
	// cannot fund a chunk at once, before it waits.
	beforeChunkPacketWaitForTest func()
}

// The constructor allocates descriptors, not packet roots or extra permissions.
func newTcpReturnReadQueue(ctx context.Context, settings *TcpBufferSettings, workspace *tcpReturnBatchWorkspace) *tcpReturnReadQueue {
	settings = boundedNatTcpMemorySettings(settings, settings.MemoryBudget)
	maximumBatch := max(1, settings.WriteBatchSize)
	maximumQueue := min(settings.SequenceBufferSize, maximumBatch)
	queue := &tcpReturnReadQueue{ctx: ctx, maximumBatch: maximumBatch, coldBatch: settings.MemoryColdWriteBatchSize, batch: make([][]byte, 0, maximumBatch),
		beforeChunkPacketWaitForTest: settings.beforeChunkPacketWaitForTest}
	if settings.MemoryBudget == nil {
		queue.ordinary = make(chan []byte, maximumQueue)
		queue.chunkBudget = settings.ReturnQueueBudget
		return queue
	}
	queue.maximumQueue = maximumQueue
	queue.packets = make([][]byte, 0, maximumQueue)
	queue.charges = make([]ByteCount, 0, maximumQueue)
	queue.ready, queue.capacity = make(chan struct{}, 1), make(chan struct{}, 1)
	queue.workspace = workspace
	queue.chunkBudget = settings.MemoryBudget
	queue.packetChargeByteCount = natTcpReturnPacketChargeByteCount(settings)
	return queue
}

// A buffered edge only wakes an owner to recheck its actual locked predicate.
func notifyTcpReturnQueue(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Reserves, in one request, all a chunk the reader planned (awaitReturnChunk)
// takes from the flow's ledger, before it builds it: its packets' roots and
// its replay copy with its chunk rows. Takes full when the ledger funds it at
// once; else waits for least, one packet's chunk, on the reader's own
// goroutine, in the ledger's arrival order, holding nothing, with what it
// read kept in its buffer, so its socket backs up to the upstream and no
// stream byte is dropped. Reserved apart, the packets first, readers that held
// their packets waited behind each other for their replay copies, and once the
// flows' lifetime claims left a nat ledger only its progress room, every flow
// on it stopped. Returns the plan it reserved, and its reservation. False,
// holding nothing, only when the flow ended first. Only the socket reader
// calls it.
func (self *tcpReturnReadQueue) reserveChunk(full tcpReturnChunkPlan, least tcpReturnChunkPlan) (tcpReturnChunkPlan, natMemoryReservation, bool) {
	if self.chunkBudget == nil {
		return full, natMemoryReservation{}, true
	}
	chunkByteCount := func(plan *tcpReturnChunkPlan) ByteCount {
		return ByteCount(max(0, plan.packetCount))*self.packetChargeByteCount + plan.retainByteCount()
	}
	if bytes := chunkByteCount(&full); self.chunkBudget.TryReserve(bytes) {
		return full, natMemoryReservation{budget: self.chunkBudget, bytes: bytes}, true
	}
	bytes := chunkByteCount(&least)
	reserved, waiter := self.chunkBudget.tryReserveOrQueue(bytes)
	if !reserved {
		if self.beforeChunkPacketWaitForTest != nil {
			self.beforeChunkPacketWaitForTest()
		}
		select {
		case <-self.ctx.Done():
			// abandon passes on bytes granted meanwhile
			waiter.abandon()
			return tcpReturnChunkPlan{}, natMemoryReservation{}, false
		case <-waiter.ready:
		}
	}
	return least, natMemoryReservation{budget: self.chunkBudget, bytes: bytes}, true
}

// One built packet's charge, split from its chunk's reservation; the
// reservation keeps the rest. None unbudgeted.
func (self *tcpReturnReadQueue) packetCharge(chunk *natMemoryReservation) natMemoryReservation {
	charge, _ := chunk.split(min(chunk.bytes, self.packetChargeByteCount))
	return charge
}

// Takes a packet and its charge on success; failure leaves the caller its
// original root and its charge. A prepaid control has no charge. Failed
// extra-credit admission keeps the configured cold backpressure.
func (self *tcpReturnReadQueue) offer(packet []byte, charge natMemoryReservation) bool {
	return self.offerWithContext(self.ctx, packet, charge, true)
}

// Takes an already-built final reset on success even if cancellation raced
// its construction. The original background teardown drain remains its owner;
// this regenerable control never promotes a cold queue and is prepaid.
func (self *tcpReturnReadQueue) offerFinal(packet []byte) bool {
	return self.offerWithContext(context.Background(), packet, natMemoryReservation{}, false)
}

// Only final reset publication may outlive flow cancellation. Ordinary data
// and FIN keep their existing cancellation and caller-owned failure contract.
func (self *tcpReturnReadQueue) offerWithContext(ctx context.Context, packet []byte, charge natMemoryReservation, allowPromotion bool) bool {
	if self.ordinary != nil {
		select {
		case <-ctx.Done():
			return false
		case self.ordinary <- packet:
			// unbudgeted, a packet has no charge
			charge.release()
			return true
		}
	}
	for {
		self.stateLock.Lock()
		if self.closed || ctx.Err() != nil {
			self.stateLock.Unlock()
			return false
		}
		limit := min(self.coldBatch, self.maximumQueue)
		if self.memory.budget != nil {
			limit = self.maximumQueue
		}
		if len(self.packets) < limit {
			self.packets = append(self.packets, packet)
			self.charges = append(self.charges, charge.bytes)
			if charge.budget != nil {
				self.packetMemory.budget = charge.budget
				self.packetMemory.bytes += charge.bytes
			}
			notifyTcpReturnQueue(self.ready)
			self.stateLock.Unlock()
			return true
		}
		// Discard only a stale edge while holding the predicate lock. A new
		// consumer drain after unlock always publishes a fresh capacity edge.
		select {
		case <-self.capacity:
		default:
		}
		promote := allowPromotion && self.workspace != nil && self.memory.budget == nil && limit < self.maximumQueue
		self.stateLock.Unlock()

		if promote {
			// No queue lock is held across the shared budget's admission lock.
			memory, admitted := reserveNatMemory(self.workspace.budget, self.workspace.incrementBytes)
			if self.afterFundingAttemptForTest != nil {
				self.afterFundingAttemptForTest(admitted)
			}
			if admitted {
				self.stateLock.Lock()
				if self.closed || ctx.Err() != nil {
					self.stateLock.Unlock()
					memory.release()
					return false
				}
				// The consumer may have drained while admission ran. Do not
				// publish speculative funding after that actual demand vanished.
				if self.memory.budget == nil && len(self.packets) >= self.coldBatch {
					self.memory = memory
					self.workspace.funded.Store(true)
					memory = natMemoryReservation{}
				}
				self.stateLock.Unlock()
				memory.release()
				continue
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-self.capacity:
		}
	}
}

// Takes all returned roots from the queue. Only the existing consumer calls
// this; finishBatch must follow the synchronous callback before another take.
// A positive maximum is used by the original one-packet teardown drain.
func (self *tcpReturnReadQueue) takeBatch(ctx context.Context, maximum int) ([][]byte, bool) {
	if self.ordinary != nil {
		select {
		case <-ctx.Done():
			return nil, false
		case packet, ok := <-self.ordinary:
			if !ok {
				return nil, false
			}
			self.batch = append(self.batch[:0], packet)
		}
		limit := self.maximumBatch
		if maximum > 0 {
			limit = min(limit, maximum)
		}
		for len(self.batch) < limit {
			select {
			case packet, ok := <-self.ordinary:
				if !ok {
					return self.batch, true
				}
				self.batch = append(self.batch, packet)
			default:
				return self.batch, true
			}
		}
		return self.batch, true
	}
	for {
		if ctx.Err() != nil {
			return nil, false
		}
		self.stateLock.Lock()
		if self.callback {
			self.stateLock.Unlock()
			panic("TCP read queue reused before callback return")
		}
		if len(self.packets) != 0 {
			limit := min(self.coldBatch, self.maximumBatch)
			if self.memory.budget != nil {
				limit = self.maximumBatch
			}
			if maximum > 0 {
				limit = min(limit, maximum)
			}
			count := min(len(self.packets), limit)
			self.batch = append(self.batch[:0], self.packets[:count]...)
			copy(self.packets, self.packets[count:])
			clear(self.packets[len(self.packets)-count:])
			self.packets = self.packets[:len(self.packets)-count]
			self.callbackCharge = 0
			for _, charge := range self.charges[:count] {
				self.callbackCharge += charge
			}
			copy(self.charges, self.charges[count:])
			self.charges = self.charges[:len(self.charges)-count]
			self.callback = true
			notifyTcpReturnQueue(self.capacity)
			self.stateLock.Unlock()
			return self.batch, true
		}
		closed := self.closed
		select {
		case <-self.ready:
		default:
		}
		self.stateLock.Unlock()
		if closed {
			return nil, false
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-self.ready:
		}
	}
}

// The callback has transferred or returned all packet shares before this
// boundary. Producer packetization stays within its configured prepaid count.
func (self *tcpReturnReadQueue) finishBatch() {
	clear(self.batch)
	self.batch = self.batch[:0]
	if self.ordinary != nil {
		return
	}
	self.stateLock.Lock()
	if !self.callback || self.workspace != nil && self.workspace.inUse.Load() {
		self.stateLock.Unlock()
		panic("TCP read queue ended a live or absent callback")
	}
	self.callback = false
	var release natMemoryReservation
	if len(self.packets) <= self.coldBatch {
		release, self.memory = self.memory, natMemoryReservation{}
		if self.workspace != nil {
			self.workspace.funded.Store(false)
		}
	}
	// the batch's packets are back in the pool: their charges go back
	batchCharges, _ := self.packetMemory.split(self.callbackCharge)
	self.callbackCharge = 0
	self.stateLock.Unlock()
	release.release()
	batchCharges.release()
}

// Only the socket producer closes publication; queued owners still drain.
func (self *tcpReturnReadQueue) close() {
	if self.ordinary != nil {
		close(self.ordinary)
		return
	}
	self.stateLock.Lock()
	self.closed = true
	notifyTcpReturnQueue(self.ready)
	notifyTcpReturnQueue(self.capacity)
	self.stateLock.Unlock()
}

// The sequence's existing worker join is the final fence for optional credit.
func (self *tcpReturnReadQueue) releaseAfterJoin() {
	if self == nil || self.ordinary != nil {
		return
	}
	self.stateLock.Lock()
	if !self.closed || len(self.packets) != 0 || self.callback || self.workspace != nil && self.workspace.inUse.Load() {
		self.stateLock.Unlock()
		panic("TCP read queue still owns work after child join")
	}
	release := self.memory
	self.memory = natMemoryReservation{}
	if self.workspace != nil {
		self.workspace.funded.Store(false)
	}
	packetMemory := self.packetMemory
	self.packetMemory = natMemoryReservation{}
	self.stateLock.Unlock()
	release.release()
	packetMemory.release()
}
