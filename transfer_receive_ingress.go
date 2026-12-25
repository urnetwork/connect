// The paid messages a lane has taken and not given back, found by number. Whenever one
// arrives or goes, the lane looks for it among the others, under the lock that all lanes
// of the device share. While a lane holds only a few, they are one list. Past that they
// are spread over a table by number, so one more message costs a lane that holds a
// thousand no more than one that holds ten. Only one that fills a gap is still compared
// with all of them, once (receiveIngressDuplicateWithLock).
//
// It changes no decision: every list is newest first, as the one before it was.
package connect

import (
	"iter"
	"unsafe"
)

const (
	// Up to this many owners are one list (receiveHoldPromise.ingressHead).
	receiveIngressListMaxCount = 32
	// A lane numbers its messages one by one, so the held ones spread evenly.
	receiveIngressTableSize = 256
	// An empty lane keeps its table until it has taken this many messages without
	// needing it, so that one that fills and empties often makes it once.
	receiveIngressTableIdleCount = 1024
)

// The newest owner of each number modulo the size; the others follow it by ingressListNext.
type receiveIngressTable [receiveIngressTableSize]*ReceivePack

const receiveIngressTableByteCount = ByteCount(unsafe.Sizeof(receiveIngressTable{}))

// All of it is under the admission root's lock.
type receiveIngress struct {
	// nil while the owners are one list
	table *receiveIngressTable
	count int
	// no owner below this number has a loan
	loanFloor uint64
	// the owners that ever joined, which gives each its ReceivePack.ingressOrder
	order uint32
	// order when the table was last needed
	tableOrder uint32
}

// Root lock held, or the lane at rest. Whether it has any owner, on the one list or in
// the table: holdPromise.ingressHead alone is nil while there is a table.
func (self *ReceiveSequence) hasReceiveIngress() bool {
	return self.receiveIngress.count != 0
}

// Root lock held. The start of the list that an owner with this number is on.
func (self *ReceiveSequence) receiveIngressListWithLock(number uint64) **ReceivePack {
	if table := self.receiveIngress.table; table != nil {
		return &table[number%receiveIngressTableSize]
	}
	return &self.holdPromise.ingressHead
}

// Root lock held. Adds an owner as the newest.
func (self *ReceiveSequence) addReceiveIngressWithLock(pack *ReceivePack) {
	ingress := &self.receiveIngress
	ingress.order++
	pack.ingressOrder = ingress.order
	ingress.count++
	if receiveIngressListMaxCount < ingress.count {
		ingress.tableOrder = ingress.order
		if ingress.table == nil {
			self.makeReceiveIngressTableWithLock()
		}
	}
	list := self.receiveIngressListWithLock(pack.decodedOwner.receiveItem.sequenceNumber)
	pack.ingressListNext = *list
	*list = pack
}

// Root lock held. Spreads the one list over a new table. Counted, never refused.
func (self *ReceiveSequence) makeReceiveIngressTableWithLock() {
	// oldest first, so that every list of the table is newest first again
	var oldest *ReceivePack
	for pack := self.holdPromise.ingressHead; pack != nil; {
		next := pack.ingressListNext
		pack.ingressListNext = oldest
		oldest, pack = pack, next
	}
	self.holdPromise.ingressHead = nil
	self.receiveIngress.table = &receiveIngressTable{}
	if budget := self.receiveQueue.budget; budget != nil {
		budget.admissionRoot().Count(receiveIngressTableByteCount)
	}
	for pack := oldest; pack != nil; {
		next := pack.ingressListNext
		list := self.receiveIngressListWithLock(pack.decodedOwner.receiveItem.sequenceNumber)
		pack.ingressListNext = *list
		*list = pack
		pack = next
	}
}

// Root lock held. Reports whether the owner was there.
func (self *ReceiveSequence) removeReceiveIngressWithLock(pack *ReceivePack) bool {
	previous := self.receiveIngressListWithLock(pack.decodedOwner.receiveItem.sequenceNumber)
	for *previous != nil && *previous != pack {
		previous = &(*previous).ingressListNext
	}
	if *previous == nil {
		return false
	}
	*previous = pack.ingressListNext
	self.receiveIngress.count--
	self.dropReceiveIngressTableWithLock()
	return true
}

// Root lock held. Gives back an empty table that the lane doesn't need any more.
func (self *ReceiveSequence) dropReceiveIngressTableWithLock() {
	ingress := &self.receiveIngress
	if ingress.table == nil || ingress.count != 0 ||
		!self.holdPromise.closed && ingress.order-ingress.tableOrder < receiveIngressTableIdleCount {
		return
	}
	ingress.table = nil
	if budget := self.receiveQueue.budget; budget != nil {
		budget.admissionRoot().Uncount(receiveIngressTableByteCount)
	}
}

// Root lock held. The owners with this number, newest first.
func (self *ReceiveSequence) receiveIngressWithNumberWithLock(number uint64) iter.Seq[*ReceivePack] {
	return func(yield func(*ReceivePack) bool) {
		for pack := *self.receiveIngressListWithLock(number); pack != nil; pack = pack.ingressListNext {
			if pack.decodedOwner.receiveItem.sequenceNumber == number && !yield(pack) {
				return
			}
		}
	}
}

// Root lock held. All owners, in no order. Those with the numbers from this one on
// come early, so that a search for a later message ends soon.
func (self *ReceiveSequence) receiveIngressFromWithLock(number uint64) iter.Seq[*ReceivePack] {
	return func(yield func(*ReceivePack) bool) {
		lists := uint64(1)
		if self.receiveIngress.table != nil {
			lists = receiveIngressTableSize
		}
		for index := range lists {
			for pack := *self.receiveIngressListWithLock(number + index); pack != nil; pack = pack.ingressListNext {
				if !yield(pack) {
					return
				}
			}
		}
	}
}

// Root lock held. The owners with the numbers from first up to end, without it.
func (self *ReceiveSequence) receiveIngressBetweenWithLock(first uint64, end uint64) iter.Seq[*ReceivePack] {
	return func(yield func(*ReceivePack) bool) {
		if end <= first {
			return
		}
		if self.receiveIngress.table == nil || receiveIngressTableSize < end-first {
			for pack := range self.receiveIngressFromWithLock(first) {
				number := pack.decodedOwner.receiveItem.sequenceNumber
				if first <= number && number < end && !yield(pack) {
					return
				}
			}
			return
		}
		for number := first; number < end; number++ {
			for pack := range self.receiveIngressWithNumberWithLock(number) {
				if !yield(pack) {
					return
				}
			}
		}
	}
}

// Root lock held. Takes the loans of owners that the promise no longer covers: those
// that the delivery point has passed and, once its boundary went down, those past it.
func (self *ReceiveSequence) endReceiveIngressLoansWithLock(boundaryLowered bool) {
	ingress, promise := &self.receiveIngress, &self.holdPromise
	end := func(pack *ReceivePack) {
		promise.ingressLoanByteCount -= pack.ingressLoanByteCount
		pack.ingressLoanByteCount = 0
	}
	if promise.ingressLoanByteCount != 0 {
		for pack := range self.receiveIngressBetweenWithLock(ingress.loanFloor, promise.ingressFloor) {
			end(pack)
		}
	}
	if promise.ingressLoanByteCount != 0 && boundaryLowered {
		for pack := range self.receiveIngressFromWithLock(promise.boundary) {
			if promise.boundary <= pack.decodedOwner.receiveItem.sequenceNumber {
				end(pack)
			}
		}
	}
	ingress.loanFloor = promise.ingressFloor
}

// Root lock held. Whether fewer than count owners joined after this one and are still
// there.
func (self *ReceiveSequence) receiveIngressAmongNewestWithLock(pack *ReceivePack, count int) bool {
	ingress := &self.receiveIngress
	if ingress.count <= count || ingress.order-pack.ingressOrder < uint32(count) {
		return true
	}
	newerCount := 0
	for other := range self.receiveIngressFromWithLock(0) {
		if other.newerIngress(pack) {
			newerCount++
		}
	}
	return newerCount < count
}

// Whether this owner joined its sequence's others after that one.
func (self *ReceivePack) newerIngress(other *ReceivePack) bool {
	return 0 < int32(self.ingressOrder-other.ingressOrder)
}
