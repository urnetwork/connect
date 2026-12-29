package connect

import (
	"context"
	"errors"
	"net"
	"sync"
	"syscall"
)

// Only an internal provider return consumer implements this two-phase API.
// commit consumes every packet, abort consumes no packet, and both eventually
// call released exactly once. Public borrowed callbacks keep their old API.
type udpReturnReadConsumer interface {
	commit(packets [][]byte)
	abort()
}

// A consumer that can tell when the datagram it owns has its place in the send
// queue (lease.releasePlace). The flow's next datagram is then read while this one
// waits there to be written, so that all that a server sent to an app while others
// had their turns leaves in the flow's next one. A consumer that doesn't tell keeps
// the next read waiting until it calls released.
type udpReturnReadPlacingConsumer interface {
	leased(lease *udpReturnReadLease)
}

// How many datagrams of a flow may wait in the send queue at once: as many as a
// message carries (SendBufferChunkSettings.H1KnownMaxFrames). Each has paid for
// itself (providerUdpReadCredit).
const udpReturnReadPlacedMaxCount = 8

type udpReturnReadPrepare func(sequence *UdpSequence, readBytes int, released func()) (udpReturnReadConsumer, bool)

var errUdpReturnReadPaused = errors.New("UDP return read awaits admitted ownership")

// Subscriptions precede the admission check. A release between a failed check
// and disabling readiness must wake the paused registration, not be lost.
type udpReturnReadPause struct {
	wakes [3]<-chan struct{}
}

func (*udpReturnReadPause) Error() string { return errUdpReturnReadPaused.Error() }
func (*udpReturnReadPause) Unwrap() error { return errUdpReturnReadPaused }

// The provider's read credit pays one datagram's packets (providerUdpReadCredit),
// and a flow on its own reader pays its packetization in its claim
// (natUdpFallbackFlowMemoryByteCount). This lease holds back the flow's next read
// until its datagram has a place in the send queue, so the datagrams of a flow keep
// their order, and then counts in the flow's limit until it is written. It adds
// neither a packet queue nor a goroutine.
type udpReturnReadLease struct {
	sequence     *UdpSequence
	consumer     udpReturnReadConsumer
	mutex        sync.Mutex
	producerDone bool
	consumerDone bool
	// it no longer holds back the next read, and counts in returnReadPlacedCount
	placed   bool
	finished bool
}

func (self *UdpSequence) prepareReturnRead(readBytes int) (*udpReturnReadLease, error) {
	if self.prepareReturnReadCallback == nil {
		return nil, nil
	}
	pause := &udpReturnReadPause{}
	if shard := self.returnReadPollShard(); shard != nil {
		// All registrations in a shard share this signal, so its capacity
		// coordinator needs only a fixed number of wait channels, not one
		// goroutine or an unaccounted reflect.Select array per flow.
		pause.wakes[0] = shard.returnReadCapacity.subscribe()
	} else {
		pause.wakes[0] = self.returnReadCapacity.subscribe()
	}
	if self.providerReturnCapacity != nil {
		pause.wakes[1] = self.providerReturnCapacity.subscribe()
	}
	if budget := self.udpBufferSettings.MemoryBudget; budget != nil {
		pause.wakes[2] = budget.CapacityNotify()
	}
	if !self.returnReadPending.CompareAndSwap(false, true) {
		return nil, pause
	}
	// only the pending read's datagram adds to the count
	if udpReturnReadPlacedMaxCount <= self.returnReadPlacedCount.Load() {
		self.returnReadPending.Store(false)
		return nil, pause
	}
	if !self.startRetirementOperation() {
		self.returnReadPending.Store(false)
		return nil, context.Canceled
	}
	lease := &udpReturnReadLease{sequence: self}
	consumer, admitted := self.prepareReturnReadCallback(self, readBytes, lease.releaseConsumer)
	if !admitted || consumer == nil {
		// A nil admitted consumer means there is no provider subscriber. It
		// preserves the original dispatcher / public callback path exactly.
		lease.releaseConsumer()
		lease.releaseProducer(false)
		if !admitted {
			return nil, pause
		}
		return nil, nil
	}
	lease.consumer = consumer
	if placing, ok := consumer.(udpReturnReadPlacingConsumer); ok {
		placing.leased(lease)
	}
	return lease, nil
}

// Whether earlier datagrams of the flow are in the send queue.
func (lease *udpReturnReadLease) behindPlaced() bool {
	return lease != nil && 0 < lease.sequence.returnReadPlacedCount.Load()
}

// The datagram has its place in the send queue: the next one may be read.
func (lease *udpReturnReadLease) releasePlace() {
	if lease == nil {
		return
	}
	lease.mutex.Lock()
	if lease.finished || lease.placed {
		lease.mutex.Unlock()
		return
	}
	lease.placed = true
	lease.sequence.returnReadPlacedCount.Add(1)
	lease.mutex.Unlock()
	lease.sequence.returnReadPending.Store(false)
	lease.sequence.notifyReturnReadCapacity()
}

func (self *UdpSequence) notifyReturnReadCapacity() {
	self.returnReadCapacity.notify()
	if shard := self.returnReadPollShard(); shard != nil {
		shard.returnReadCapacity.notify()
	}
}

func (lease *udpReturnReadLease) finish(notify bool) {
	lease.mutex.Lock()
	if lease.finished || !lease.producerDone || !lease.consumerDone {
		lease.mutex.Unlock()
		return
	}
	lease.finished = true
	placed := lease.placed
	lease.mutex.Unlock()
	if placed {
		// the pending read, if there is one, is a later lease's
		lease.sequence.returnReadPlacedCount.Add(-1)
	} else {
		lease.sequence.returnReadPending.Store(false)
	}
	lease.sequence.finishRetirementOperation()
	if notify {
		lease.sequence.notifyReturnReadCapacity()
	}
}

// Takes prepared Transfer credit for this flow's next return read. Every flow
// of a provider reads on credit from one budget, and a read refused it keeps
// its place in line: a release reserves the credit for the oldest waiting
// flow before any woken reader runs, and that flow's next read takes it.
// Waking every paused reader to race for a freed credit let the runtime pick
// the flow it carried, and on one processor one flow took every one. A place
// held in another live provider's budget stays; this one reserves without.
func (self *UdpSequence) takeReturnReadCredit(budget *TransferMemoryBudget, bytes ByteCount) (*preparedSendMemory, bool) {
	if budget == nil {
		return nil, true
	}
	if waiter := self.returnReadCredit.Load(); waiter != nil {
		if waiter.budget != budget {
			return prepareSendMemory(budget, bytes)
		}
		select {
		case <-waiter.ready:
		default:
			return nil, false
		}
		self.returnReadCredit.Store(nil)
		if bytes <= waiter.byteCount {
			// Commit trims the credit to the packets actually read.
			return &preparedSendMemory{budget: budget, bytes: waiter.byteCount}, true
		}
		// A larger read than the one that queued gives its grant back.
		waiter.abandon()
	}
	if bytes <= 0 {
		return nil, false
	}
	reserved, waiter := budget.tryReserveOrQueue(bytes)
	if !reserved {
		self.returnReadCredit.Store(waiter)
		return nil, false
	}
	return &preparedSendMemory{budget: budget, bytes: bytes}, true
}

// Whether the flow still stands in the budget's line for its credit, which
// takeReturnReadCredit would refuse.
func (self *UdpSequence) returnReadCreditQueued(budget *TransferMemoryBudget) bool {
	waiter := self.returnReadCredit.Load()
	if waiter == nil || waiter.budget != budget {
		return false
	}
	select {
	case <-waiter.ready:
		return false
	default:
		return true
	}
}

// Gives up the flow's place in the budget's line, or the credit already
// reserved for it there. Another live provider's line is not touched.
func (self *UdpSequence) giveUpReturnReadCredit(budget *TransferMemoryBudget) {
	waiter := self.returnReadCredit.Load()
	if waiter != nil && waiter.budget == budget && self.returnReadCredit.CompareAndSwap(waiter, nil) {
		waiter.abandon()
	}
}

// Gives up a place in line, or the credit already reserved for it, that no
// live provider can serve.
func (self *UdpSequence) releaseUnservedReturnReadCredit(senders []*providerDatagramSender) {
	waiter := self.returnReadCredit.Load()
	if waiter == nil {
		return
	}
	for _, sender := range senders {
		if sender.readCreditBudget() == waiter.budget {
			return
		}
	}
	self.returnReadCredit.Store(nil)
	waiter.abandon()
}

// Once retirement's last operation finishes no read can take this flow's
// place in line again, so it is given up, with any credit reserved for it.
func (self *UdpSequence) releaseReturnReadCreditIfRetired() {
	if self.retirementOperations == nil {
		return
	}
	select {
	case <-self.retirementOperations.Done():
	default:
		return
	}
	if waiter := self.returnReadCredit.Swap(nil); waiter != nil {
		waiter.abandon()
	}
}

func (self *UdpSequence) returnReadPollShard() *udpSocketReadPollShard {
	if self.socketReadPoller == nil || self.socketReadPollShard < 0 ||
		len(self.socketReadPoller.shards) <= self.socketReadPollShard {
		return nil
	}
	return &self.socketReadPoller.shards[self.socketReadPollShard]
}

// The UDP length field bounds useful payload space. One extra scratch byte
// detects truncation without a maximum-datagram allocation for every read.
func udpReadScratchByteCount(maximumPayloadByteCount int) int {
	return min(max(0, maximumPayloadByteCount), 65535-UdpHeaderSize) + 1
}

// The portable reader's next datagram, once the credit for its size is there: the
// same credit as the shared poller's. A quiet connection holds none. A system socket
// tells the size first and keeps the datagram until then. Any other connection, as
// through a proxy, can't tell, so its datagram is read first and waits in readBuffer,
// which the flow's claim has paid for.
func (self *UdpSequence) readReturn(socket net.Conn, readBuffer []byte) (int, *udpReturnReadLease, error) {
	if raw, ok := socketRawConn(socket); ok {
		lease, err := self.awaitReturnRead(raw, readBuffer)
		if err != nil {
			return 0, nil, err
		}
		n, err := socket.Read(readBuffer)
		return n, lease, err
	}
	n, err := socket.Read(readBuffer)
	if n == 0 && err != nil || len(readBuffer) <= n {
		return n, nil, err
	}
	lease, creditErr := self.awaitReturnCredit(n)
	if creditErr != nil {
		return 0, nil, creditErr
	}
	return n, lease, err
}

// Waits until a system socket is readable, without consuming the datagram, and then
// for the credit of its size.
func (self *UdpSequence) awaitReturnRead(raw syscall.RawConn, readBuffer []byte) (*udpReturnReadLease, error) {
	if self.prepareReturnReadCallback == nil {
		return nil, nil
	}
	var readBytes int
	var readErr error
	awaitReadiness := udpSocketPeekRequiresWait
	if err := raw.Read(func(fd uintptr) bool {
		if awaitReadiness {
			awaitReadiness = false
			return false
		}
		readBytes, readErr = peekUdpSocket(SocketHandle(fd), readBuffer)
		return !errors.Is(readErr, syscall.EAGAIN) && !errors.Is(readErr, syscall.EWOULDBLOCK)
	}); err != nil {
		return nil, err
	}
	if readErr != nil {
		return nil, readErr
	}
	// The read will discard this datagram using existing flow scratch;
	// it needs no retained packet or Transfer-credit owner.
	if udpReadScratchByteCount(self.udpBufferSettings.ReadBufferByteCount) <= readBytes {
		return nil, nil
	}
	return self.awaitReturnCredit(readBytes)
}

// Waits for the credit of a datagram of this size; nil when nobody needs any.
func (self *UdpSequence) awaitReturnCredit(readBytes int) (*udpReturnReadLease, error) {
	for {
		lease, err := self.prepareReturnRead(readBytes)
		var pause *udpReturnReadPause
		if !errors.As(err, &pause) {
			return lease, err
		}
		select {
		case <-self.ctx.Done():
			return nil, self.ctx.Err()
		case <-pause.wakes[0]:
		case <-pause.wakes[1]:
		case <-pause.wakes[2]:
		}
	}
}

func (lease *udpReturnReadLease) releaseConsumer() {
	lease.mutex.Lock()
	lease.consumerDone = true
	lease.mutex.Unlock()
	lease.finish(true)
}

func (lease *udpReturnReadLease) releaseProducer(notify bool) {
	lease.mutex.Lock()
	lease.producerDone = true
	lease.mutex.Unlock()
	lease.finish(notify)
}

func (lease *udpReturnReadLease) abort() {
	if lease == nil {
		return
	}
	defer lease.releaseProducer(true)
	lease.consumer.abort()
}

func (lease *udpReturnReadLease) commit(packets [][]byte) {
	defer lease.releaseProducer(true)
	lease.consumer.commit(packets)
}
