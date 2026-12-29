package connect

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

// sendSchedulingKey keeps the exact five-tuple local. The scheduler consumes
// it before assigning sequence numbers; after logical-lane negotiation, only
// its bounded stable lane hash can enter sequence identity and the wire Pack.
type sendSchedulingKey struct {
	ipFlow ipPacketFlowKey
	valid  bool
	// Set only where the key stands for a slot (sendPackAdmission): it is one of an
	// upload's data.
	upload bool
	// Like upload: it is one of a datagram of an app on this device.
	datagram bool
}

func ipSendSchedulingKey(ipPath *IpPath) sendSchedulingKey {
	key, ok := ipPacketFlowKeyFromPath(ipPath)
	return sendSchedulingKey{ipFlow: key, valid: ok}
}

type sendSchedulingKeyOption struct {
	key sendSchedulingKey
}

func scheduleIpFlow(ipPath *IpPath) sendSchedulingKeyOption {
	return sendSchedulingKeyOption{key: ipSendSchedulingKey(ipPath)}
}

// sendPackAdmission keeps the complete pre-sequence working set bounded even
// while SendSequence drains its channel into per-flow queues. One valid IP
// flow may occupy at most capacity-1 slots, leaving one admission for a newly
// active flow. A capacity of one retains the ordinary one-item behavior.
//
// Blocked senders wait in arrival order, and a release grants its slot to the
// oldest waiter it fits, every other time to the oldest flow of datagrams
// (nextWaiterWithLock), before any woken goroutine runs. Waking every waiter
// to race for the slot let the runtime pick the winner: with no idle
// processor it runs a woken group's oldest waiter first, which took the slot
// and waited again ahead of the siblings it beat, so one of many senders won
// every slot. A waiter whose flow is at its limit keeps its place while a
// later waiter of another flow takes the slot. No queued waiter fits a free
// slot, so a sender that fits one takes it at once without passing anyone.
//
// The data of uploads waits in line for its slots, so it would take each one as it
// comes free, and what an app sends beside them, such as a call's packets, would find
// none. So uploads have capacity slots of their own, and everything else has as many.
// What waits in line takes only those, however much there is. An upload's Pack that
// finds none of them and can't wait in line takes one of the others, as any Pack does
// (tryAcquireAnyKind).
//
// Safe for concurrent use.
type sendPackAdmission struct {
	mutex    sync.Mutex
	capacity int
	count    int
	// of count, those of uploads
	uploadCount int
	byKey       map[sendSchedulingKey]int
	waiters     []*sendPackAdmissionWaiter
	closed      bool
	// The slots that the waiting datagrams of a flow share, by flow
	// (tryAcquireInPlace), and what the map counts in memoryBudget.
	shared          map[sendSchedulingKey]sendPackSharedPlace
	sharedFlowCount int
	// the last slot went to a sender that waits for it, so the next one goes to
	// a flow of datagrams first (nextWaiterWithLock)
	datagramNext bool
	// how many of the waiters are flows of datagrams
	datagramWaiterCount int
	// Packs that wait for the sequence without a slot (enterBeyond). They keep
	// none from another sender.
	beyondCount int
	// Hands the sequence a Pack that waited in line itself (waitPack), with the
	// mutex held. Set where uploadRoom is.
	handOff func(sendPack *SendPack)
	// The most slots of each kind that one flow has while positive (limitFlows).
	flowCapacity atomic.Int64
	// The ledger the admitted Packs count in while they wait for the sequence
	// (SendPack.countQueued). nil counts nothing.
	memoryBudget *TransferMemoryBudget
	// Where the messages of the admitted Packs count while they wait for the
	// sequence (ip_remote_multi_client_upload_window.go). nil counts nothing.
	uploadRoom *uploadLaneRoom
	// Created only after a retained protocol SYN actually refuses. The same
	// mutex publishes count vacancy after ordinary waiters receive their slots.
	protocolReadiness *resendCapacityGate
}

// One blocked acquire. A grant sets granted under the admission mutex before
// ready closes; close closes ready without a grant.
type sendPackAdmissionWaiter struct {
	key     sendSchedulingKey
	ready   chan struct{}
	granted bool
	// How many slots that are not for uploads may be taken for an upload's waiter to
	// take one too (tryAcquireAnyKind), zero for none. key has the kind it got.
	otherLimit int
	// A Pack that waits here without its sender (waitPack). It has no ready. One
	// that only follows needs no slot: it is a close, or a connect, behind the
	// Packs of its connection that wait before it.
	pack    *SendPack
	follows bool
	// tells a sender that keeps its place without waiting on ready
	// (sendPackPlace); nil for one that waits
	wake chan struct{}
}

// Ends the wait, with the slot when granted is set.
func (self *sendPackAdmissionWaiter) endWithLock(granted bool) {
	self.granted = granted
	close(self.ready)
	if self.wake != nil {
		select {
		case self.wake <- struct{}{}:
		default:
		}
	}
}

// One slot that all waiting datagrams of a flow hold together, as a group of a
// download's packets holds one. The last of them to leave gives it back.
type sendPackSharedPlace struct {
	key   sendSchedulingKey
	count int
}

// The place in line of a sender that offers its Pack again and again without
// waiting, as the one goroutine that carries the datagrams of all flows at an exit
// does. Without a place it found a slot only when nobody waited for one. Beside
// large downloads somebody always does, so a call's packet was refused every time.
// The zero value with a wake is ready. For one goroutine at a time.
type sendPackPlace struct {
	// earlier Packs of the same flow are in the queue: a direct write would
	// overtake them
	behind bool
	// gets a signal when the slot is there
	wake      chan struct{}
	admission *sendPackAdmission
	waiter    *sendPackAdmissionWaiter
}

// An ack target whose Pack keeps a place in line while it is refused.
type sendPackPlaceTarget interface {
	sendPackPlace() *sendPackPlace
}

func (self *SendPack) place() *sendPackPlace {
	if target, ok := self.ackTarget.(sendPackPlaceTarget); ok {
		return target.sendPackPlace()
	}
	return nil
}

// Whether the wait is over, so that the next offer finds its slot, or finds out
// that the sequence closed.
func (self *sendPackPlace) ready() bool {
	if self.waiter == nil {
		return false
	}
	select {
	case <-self.waiter.ready:
		return true
	default:
		return false
	}
}

// Gives up the place, and passes on a slot that came with it.
func (self *sendPackPlace) leave() {
	if self.waiter != nil {
		self.admission.abandon(self.waiter)
		self.admission, self.waiter = nil, nil
	}
}

func newSendPackAdmission(capacity int) *sendPackAdmission {
	if capacity <= 0 {
		return nil
	}
	return &sendPackAdmission{
		capacity: capacity,
		byKey:    map[sendSchedulingKey]int{},
	}
}

// newSendPackAdmission, whose admitted Packs count in memoryBudget.
func newCountedSendPackAdmission(capacity int, memoryBudget *TransferMemoryBudget) *sendPackAdmission {
	admission := newSendPackAdmission(capacity)
	if admission != nil {
		admission.memoryBudget = memoryBudget
	}
	return admission
}

// Whether a slot is free that fits key.
func (self *sendPackAdmission) fitsWithLock(key sendSchedulingKey) bool {
	keyLimit := self.capacity
	if key.valid && 1 < keyLimit {
		keyLimit -= 1
		if flowCapacity := int(self.flowCapacity.Load()); 0 < flowCapacity {
			keyLimit = min(keyLimit, flowCapacity)
		}
	}
	taken := self.count - self.uploadCount
	if key.upload {
		taken = self.uploadCount
	}
	return taken < self.capacity && self.byKey[key] < keyLimit
}

// Takes a slot for key when one fits it.
func (self *sendPackAdmission) tryTakeWithLock(key sendSchedulingKey) bool {
	if !self.fitsWithLock(key) {
		return false
	}
	self.count += 1
	if key.upload {
		self.uploadCount += 1
	}
	self.byKey[key] += 1
	self.publishProtocolReadinessWithLock()
	return true
}

// Leaves each flow at most count slots, or as many as otherwise for zero. What
// a flow has beyond them stays its own until it is released. Only the sequence's
// goroutine calls it.
func (self *sendPackAdmission) limitFlows(count int) {
	if self == nil || self.flowCapacity.Load() == int64(count) {
		return
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.flowCapacity.Store(int64(count))
	// with more slots for a flow, several waiters may fit at once
	for self.grantNextWithLock() {
	}
}

func (self *sendPackAdmission) limitsFlows() bool {
	return 0 < self.flowCapacity.Load()
}

// A protocol Pack has no per-flow slot restriction. Its refused native SYN
// may watch the total count without adding a worker, timer or packet owner.
// Capture current vacancy under the same lock as release; an opening before
// registration remains a level that watch rechecks rather than a lost edge.
func (self *sendPackAdmission) protocolReadinessGate() *resendCapacityGate {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.protocolReadiness == nil {
		self.protocolReadiness = new(resendCapacityGate)
		self.publishProtocolReadinessWithLock()
	}
	return self.protocolReadiness
}

// Ordinary FIFO grants already own their slots before readiness opens. The
// directed subscriber gets a retry turn, never a second slot or capacity credit.
func (self *sendPackAdmission) publishProtocolReadinessWithLock() {
	if self.protocolReadiness == nil {
		return
	}
	if self.closed {
		self.protocolReadiness.close()
	} else {
		self.protocolReadiness.Store(self.capacity <= self.count)
	}
}

// Takes a slot that fits key. Otherwise, when wait is set and admission is
// open, queues a waiter behind every earlier one, and the caller must either
// receive from its ready channel or abandon it.
func (self *sendPackAdmission) tryAcquire(
	key sendSchedulingKey,
	wait bool,
) (acquired bool, closed bool, waiter *sendPackAdmissionWaiter) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed {
		return false, true, nil
	}
	if self.tryTakeWithLock(key) {
		return true, false, nil
	}
	if wait {
		waiter = &sendPackAdmissionWaiter{key: key, ready: make(chan struct{})}
		self.waiters = append(self.waiters, waiter)
	}
	return false, false, waiter
}

// Takes the slot that place has waited for, the one that earlier datagrams of the
// flow wait in, or one that fits key. Otherwise place stands in line from now on.
// A slot of a valid flow is shared (releaseShared). Its sender bounds how many
// datagrams wait in it (udpReturnReadPlacedMaxCount).
func (self *sendPackAdmission) tryAcquireInPlace(
	key sendSchedulingKey,
	flow sendSchedulingKey,
	place *sendPackPlace,
) (acquired bool, closed bool) {
	if place.waiter != nil && (place.admission != self || place.waiter.key != key) {
		// it is offered to another sequence, or on another kind of carrier
		place.leave()
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if shared, ok := self.shared[flow]; ok && !self.closed {
		if waiter := place.waiter; waiter != nil {
			// it needs no slot of its own any more
			self.abandonWithLock(waiter)
			place.admission, place.waiter = nil, nil
		}
		shared.count += 1
		self.shared[flow] = shared
		return true, false
	}
	if waiter := place.waiter; waiter != nil {
		if !waiter.granted && !self.closed {
			return false, false
		}
		place.admission, place.waiter = nil, nil
		if waiter.granted {
			self.shareWithLock(key, flow)
			return true, false
		}
	}
	if self.closed {
		return false, true
	}
	if self.tryTakeWithLock(key) {
		self.shareWithLock(key, flow)
		return true, false
	}
	place.admission = self
	place.waiter = &sendPackAdmissionWaiter{key: key, ready: make(chan struct{}), wake: place.wake}
	self.waiters = append(self.waiters, place.waiter)
	self.datagramWaiterCount += 1
	return false, false
}

// Lets the flow's next datagrams wait in the slot of key that this one took.
func (self *sendPackAdmission) shareWithLock(key sendSchedulingKey, flow sendSchedulingKey) {
	if !flow.valid {
		return
	}
	if self.shared == nil {
		self.shared = map[sendSchedulingKey]sendPackSharedPlace{}
	}
	self.shared[flow] = sendPackSharedPlace{key: key, count: 1}
	if self.sharedFlowCount < len(self.shared) && !self.closed {
		byteCount := self.sharedByteCountWithLock()
		self.sharedFlowCount = len(self.shared)
		self.memoryBudget.Count(self.sharedByteCountWithLock() - byteCount)
	}
}

// What the map of shared slots holds. A map keeps its size when entries leave.
func (self *sendPackAdmission) sharedByteCountWithLock() ByteCount {
	return HeapObjectByteCount(int(mapByteCount(self.sharedFlowCount,
		ByteCount(unsafe.Sizeof(sendSchedulingKey{})+unsafe.Sizeof(sendPackSharedPlace{})))))
}

// A datagram of flow leaves the slot it shares.
func (self *sendPackAdmission) releaseShared(flow sendSchedulingKey) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	shared := self.shared[flow]
	if 1 < shared.count {
		shared.count -= 1
		self.shared[flow] = shared
		return
	}
	delete(self.shared, flow)
	self.releaseWithLock(shared.key)
}

// An immediate whole-group write cannot overtake an earlier admitted Pack.
// Its one slot also bounds concurrent caller-side wire materialization.
func (self *sendPackAdmission) tryAcquireEmpty(key sendSchedulingKey) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed || self.count != 0 || self.beyondCount != 0 {
		return false
	}
	self.count = 1
	self.byKey[key] = 1
	self.publishProtocolReadinessWithLock()
	return true
}

// tryAcquireEmpty for a datagram that passes the Packs of other kinds. Only one with the
// same key that came before it holds it back. One of the tunnel's own that waits without a
// slot (enterBeyond) doesn't, so those may change their order.
func (self *sendPackAdmission) tryAcquirePassing(key sendSchedulingKey) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed || 0 < self.byKey[key] ||
		slices.ContainsFunc(self.waiters, func(waiter *sendPackAdmissionWaiter) bool { return waiter.key == key }) {
		return false
	}
	self.count += 1
	self.byKey[key] = 1
	self.publishProtocolReadinessWithLock()
	return true
}

// Lets a Pack that found no slot wait for the sequence without one. The caller
// bounds how many do (tunnelPackBound), and each leaves with leaveBeyond.
func (self *sendPackAdmission) enterBeyond() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed {
		return false
	}
	self.beyondCount += 1
	return true
}

func (self *sendPackAdmission) leaveBeyond() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.beyondCount -= 1
}

// Whether no Pack waits for the sequence, in a place or beyond them.
func (self *sendPackAdmission) empty() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.count == 0 && self.beyondCount == 0
}

func (self *sendPackAdmission) release(key sendSchedulingKey) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.releaseWithLock(key)
}

// Frees one slot of key and grants it to the next waiter it fits. A freed slot
// fits at most one waiter, because none fit before it was freed.
func (self *sendPackAdmission) releaseWithLock(key sendSchedulingKey) {
	if self.byKey[key] <= 0 || self.count <= 0 {
		return
	}
	self.count -= 1
	if key.upload {
		self.uploadCount -= 1
	}
	self.byKey[key] -= 1
	if self.byKey[key] == 0 {
		delete(self.byKey, key)
	}
	if !self.grantNextWithLock() {
		self.publishProtocolReadinessWithLock()
	}
}

// Grants a free slot to the next waiter. False when it fits none.
func (self *sendPackAdmission) grantNextWithLock() bool {
	index := self.nextWaiterWithLock()
	if index < 0 {
		return false
	}
	waiter := self.waiters[index]
	self.tryTakeForWithLock(waiter)
	self.datagramNext = waiter.wake == nil
	self.removeWaiterWithLock(index)
	if waiter.pack == nil {
		waiter.endWithLock(true)
	} else {
		waiter.granted = true
		self.handOffWaiterWithLock(waiter)
	}
	return true
}

// The index of the waiter that a free slot goes to, negative for none: the oldest
// one it fits, or after a sender that waits for its slot the oldest flow of
// datagrams. Such a flow has nothing in the queue, while a download beside it
// often has much there, and the flow would lose a round of the turns whenever it
// comes back to the end of the line.
func (self *sendPackAdmission) nextWaiterWithLock() int {
	next := -1
	for index, waiter := range self.waiters {
		// one that only follows takes no slot
		if _, fits := self.slotForWithLock(waiter); waiter.follows || !fits {
			continue
		}
		if !self.datagramNext || self.datagramWaiterCount == 0 || waiter.wake != nil {
			return index
		}
		if next < 0 {
			next = index
		}
	}
	return next
}

func (self *sendPackAdmission) removeWaiterWithLock(index int) {
	if self.waiters[index].wake != nil {
		self.datagramWaiterCount -= 1
	}
	self.waiters = slices.Delete(self.waiters, index, index+1)
}

// Has a Pack wait in line for a slot itself, so that its sender goes on. Behind
// earlier senders and Packs, as a sender that waits: so none of its connection
// passes it to a slot. One that follows holds what it needs and waits only for the
// Packs of its connection. Reports false, and does nothing, when it need not wait;
// the caller then hands over a Pack that follows, and one that doesn't has its
// slot. The caller holds the Pack's place in beyondCount.
func (self *sendPackAdmission) waitPack(sendPack *SendPack, follows bool) (waits bool, closed bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed {
		return false, true
	}
	waiter := &sendPackAdmissionWaiter{key: sendPack.admissionKey, pack: sendPack, follows: follows}
	if follows {
		if !self.packWaitsWithLock(sendPack.schedulingKey) {
			return false, false
		}
	} else if self.tryTakeWithLock(waiter.key) {
		self.handOffWaiterWithLock(waiter)
		return true, false
	}
	self.waiters = append(self.waiters, waiter)
	return true, false
}

// Takes a slot of either kind for an upload's Pack that found none of its own and can't
// wait in line itself, or has its sender wait for the first that comes free. Only one
// of its own while an earlier Pack of its connection waits in line: it would leave
// before that one. It takes one of the others while fewer than otherLimit are taken.
// taken is key with the kind of the slot.
func (self *sendPackAdmission) tryAcquireAnyKind(
	key sendSchedulingKey,
	connection sendSchedulingKey,
	otherLimit int,
	wait bool,
) (taken sendSchedulingKey, acquired bool, closed bool, waiter *sendPackAdmissionWaiter) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed {
		return key, false, true, nil
	}
	waiter = &sendPackAdmissionWaiter{key: key}
	if !self.packWaitsWithLock(connection) {
		waiter.otherLimit = otherLimit
	}
	if self.tryTakeForWithLock(waiter) {
		return waiter.key, true, false, nil
	}
	if !wait {
		return key, false, false, nil
	}
	waiter.ready = make(chan struct{})
	self.waiters = append(self.waiters, waiter)
	return key, false, false, waiter
}

// The key with the kind of slot that a waiter can take now, false for none.
func (self *sendPackAdmission) slotForWithLock(waiter *sendPackAdmissionWaiter) (key sendSchedulingKey, fits bool) {
	key = waiter.key
	if self.fitsWithLock(key) {
		return key, true
	}
	key.upload = false
	return key, self.count-self.uploadCount < waiter.otherLimit && self.fitsWithLock(key)
}

// Takes a slot for a waiter when one fits it.
func (self *sendPackAdmission) tryTakeForWithLock(waiter *sendPackAdmissionWaiter) bool {
	key, fits := self.slotForWithLock(waiter)
	if fits {
		waiter.key = key
		self.tryTakeWithLock(key)
	}
	return fits
}

// Whether half of the places that are not for uploads are taken, or more.
func (self *sendPackAdmission) halfTaken() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.capacity-self.capacity/2 <= self.count-self.uploadCount
}

// Whether a Pack of the connection waits in line.
func (self *sendPackAdmission) packWaits(key sendSchedulingKey) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.packWaitsWithLock(key)
}

func (self *sendPackAdmission) packWaitsWithLock(key sendSchedulingKey) bool {
	return slices.ContainsFunc(self.waiters, func(waiter *sendPackAdmissionWaiter) bool {
		return waiter.pack != nil && waiter.pack.schedulingKey == key
	})
}

// The app's bytes of one connection that wait in line.
func (self *sendPackAdmission) packByteCount(key sendSchedulingKey) int64 {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	byteCount := int64(0)
	for _, waiter := range self.waiters {
		if waiter.pack != nil && waiter.pack.schedulingKey == key {
			byteCount += int64(waiter.pack.uploadLineByteCount)
		}
	}
	return byteCount
}

// Gives the sequence a Pack that now holds its slot, and what followed only that.
func (self *sendPackAdmission) handOffWaiterWithLock(waiter *sendPackAdmissionWaiter) {
	key := waiter.pack.schedulingKey
	self.beyondCount -= 1
	waiter.pack.leaveUploadLine()
	self.handOff(waiter.pack)
	last := false
	self.waiters = slices.DeleteFunc(self.waiters, func(next *sendPackAdmissionWaiter) bool {
		if last || next.pack == nil || next.pack.schedulingKey != key {
			return false
		}
		if !next.follows {
			// what comes behind it follows it
			last = true
			return false
		}
		self.handOff(next.pack)
		return true
	})
}

// Withdraws a waiter whose caller stopped waiting. A slot granted to it in the
// meantime passes on as its release would, so no grant is lost.
func (self *sendPackAdmission) abandon(waiter *sendPackAdmissionWaiter) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.abandonWithLock(waiter)
}

func (self *sendPackAdmission) abandonWithLock(waiter *sendPackAdmissionWaiter) {
	if waiter.granted {
		self.releaseWithLock(waiter.key)
		return
	}
	if index := slices.Index(self.waiters, waiter); 0 <= index {
		self.removeWaiterWithLock(index)
	}
}

// Ends every wait. The caller disposes of the Packs that waited without a sender.
func (self *sendPackAdmission) close() []*SendPack {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed {
		return nil
	}
	self.closed = true
	self.memoryBudget.Uncount(self.sharedByteCountWithLock())
	self.sharedFlowCount = 0
	self.publishProtocolReadinessWithLock()
	var packs []*SendPack
	for _, waiter := range self.waiters {
		if waiter.pack != nil {
			packs = append(packs, waiter.pack)
		} else {
			waiter.endWithLock(false)
		}
	}
	self.waiters = nil
	self.datagramWaiterCount = 0
	return packs
}

// What the scheduler keeps of emptied queues: enough for the flows that one
// message empties, and only small ones, a few KiB in all.
const (
	sendPackSpareFlowCount     = 32
	sendPackSpareFlowPackCount = 8
)

const (
	// How many bytes datagrams may send for each byte of anything else that waits
	// beside them. What a call and another app's stream need between them fits into
	// that on a slow line, and uploads never stand still.
	datagramTurnShare = 5
	// the longest message that counts for it
	datagramTurnMaxByteCount = ByteCount(8 * DefaultMtu)
)

// The bytes that datagrams may still send once a message of anything else has left.
func addDatagramRoom(roomByteCount ByteCount, byteCount ByteCount) ByteCount {
	return min(roomByteCount+datagramTurnShare*byteCount, datagramTurnShare*max(byteCount, datagramTurnMaxByteCount))
}

type sendPackFlowQueue struct {
	key   sendSchedulingKey
	packs []*SendPack
	// what the flow has sent in its turn, zero when that has ended
	turnByteCount ByteCount
}

// Whether what the flow can send next doesn't fit in its turn any more.
func (self *sendPackFlowQueue) turnEnds(held func(*SendPack) bool) bool {
	next := self.next(held)
	return next == nil || DefaultMtu < self.turnByteCount+next.unsentByteCount()
}

// The first Pack that held doesn't report, nil for none.
func (self *sendPackFlowQueue) next(held func(*SendPack) bool) *SendPack {
	for _, sendPack := range self.packs {
		if !held(sendPack) {
			return sendPack
		}
	}
	return nil
}

// sendPackScheduler retains FIFO order within each flow and gives the active
// flows turns, so a page opened beside large downloads does not wait for the
// data of theirs that already stands here. Packs without a flow, such as a
// handshake's, share one. It is owned exclusively by one SendSequence goroutine.
//
// A carrier with flow isolation takes the first flow that can be written
// (TakeEligible). Every other carrier takes the next in turn or waits for it
// (TakeInTurn): a large message that has no room yet is not passed for smaller
// ones, and the room reserved for it stays its own.
//
// A turn is what fits in one full packet, or one message that is larger. So small
// packets of a flow, such as the questions for a page's names, don't each wait for a
// large message of every other flow. A message that could not be written after all
// keeps its turn (PutBack), and the rest of a group waits for the flow's next one
// (EndTurn).
//
// On a device, the apps' datagrams go before everything else (goesBefore), also on an H1
// connection that the lane shares with others (h1DatagramQueue). Nobody sends one of
// them again, and what comes late is of no use to a call, while an upload takes what the
// others leave. In turns, on a slow line, eight uploads would leave a call or another
// app's stream too little, and most of its packets would find no place. After each
// message of anything else datagrams may send several times its bytes, so the rest
// always goes on, however many datagrams there are. Their flows take turns among
// themselves.
type sendPackScheduler struct {
	flows map[sendSchedulingKey]*sendPackFlowQueue
	// in the order of their turns
	active []*sendPackFlowQueue
	// emptied queues for the next flows, since a packet that is alone in its
	// flow would otherwise allocate one
	spare []*sendPackFlowQueue
	// order retains exact ingress order, for what may be written or dropped out
	// of turn. Bounded admission keeps the linear removal a small fixed cost.
	order []*SendPack
	count int
	// of count, the datagrams of a device's apps
	datagramCount int
	// Whether those go before everything else. Set once, before the first Pack.
	datagramsFirst bool
	// the bytes that they may still send before the next message of anything else
	// (addDatagramRoom)
	datagramRoomByteCount ByteCount
	// How many of them a caller may still cancel by a prepared handoff.
	preparedCount int
	// One of them was canceled before it came, so its wake may be over.
	canceledArrived bool
	// The ledger the queues and lists above count in, as small work is, and what
	// they count there. A map keeps its slots when its entries leave, so its part
	// follows the most flows it held, until Drain. nil counts nothing.
	memoryBudget   *TransferMemoryBudget
	flowIndexCount int
	queueByteCount ByteCount
	indexByteCount ByteCount
}

func newSendPackScheduler() *sendPackScheduler {
	return newCountedSendPackScheduler(nil)
}

// newSendPackScheduler, whose queues and lists count in memoryBudget.
func newCountedSendPackScheduler(memoryBudget *TransferMemoryBudget) *sendPackScheduler {
	return &sendPackScheduler{flows: map[sendSchedulingKey]*sendPackFlowQueue{}, memoryBudget: memoryBudget}
}

// Counts what the scheduler holds beside the Packs, which count for themselves
// (SendPack.countQueued), when it changed.
func (self *sendPackScheduler) countIndex() {
	if self.memoryBudget == nil {
		return
	}
	self.flowIndexCount = max(self.flowIndexCount, len(self.flows))
	pointerByteCount := unsafe.Sizeof((*SendPack)(nil))
	byteCount := self.queueByteCount +
		HeapObjectByteCount(int(mapByteCount(self.flowIndexCount, ByteCount(unsafe.Sizeof(sendSchedulingKey{})+pointerByteCount)))) +
		ByteCount(cap(self.active)+cap(self.spare)+cap(self.order))*ByteCount(pointerByteCount)
	if self.indexByteCount < byteCount {
		self.memoryBudget.Count(byteCount - self.indexByteCount)
	} else {
		self.memoryBudget.Uncount(self.indexByteCount - byteCount)
	}
	self.indexByteCount = byteCount
}

func (self *sendPackFlowQueue) byteCount() ByteCount {
	return HeapObjectByteCount(int(unsafe.Sizeof(*self))) +
		ByteCount(cap(self.packs))*ByteCount(unsafe.Sizeof((*SendPack)(nil)))
}

func (self *sendPackScheduler) Len() int {
	return self.count
}

// FifoHead exposes the carrier-neutral oldest Pack for flow-isolation
// telemetry. The scheduler retains ownership; callers must not mutate it.
func (self *sendPackScheduler) FifoHead() *SendPack {
	if len(self.order) == 0 {
		return nil
	}
	return self.order[0]
}

// The oldest Pack that needs bytes of the budget, nil for none. SYNs and bare
// acknowledgements ahead of it may wait for a turn of their own.
func (self *sendPackScheduler) fifoBudgetHead() *SendPack {
	for _, sendPack := range self.order {
		if !sendPack.NoBudget {
			return sendPack
		}
	}
	return nil
}

func (self *sendPackScheduler) Push(sendPack *SendPack) {
	key := sendPack.schedulingKey
	flow := self.flows[key]
	if flow == nil {
		flow = self.addFlow(key)
	}
	self.append(flow, sendPack)
}

func (self *sendPackScheduler) PushFront(sendPack *SendPack) {
	key := sendPack.schedulingKey
	flow := self.flows[key]
	if flow == nil {
		flow = self.addFlow(key)
	}
	self.append(flow, sendPack)
	copy(flow.packs[1:], flow.packs[:len(flow.packs)-1])
	flow.packs[0] = sendPack
	copy(self.order[1:], self.order[:len(self.order)-1])
	self.order[0] = sendPack
}

func (self *sendPackScheduler) append(flow *sendPackFlowQueue, sendPack *SendPack) {
	queueByteCount := flow.byteCount()
	flow.packs = append(flow.packs, sendPack)
	self.queueByteCount += flow.byteCount() - queueByteCount
	self.order = append(self.order, sendPack)
	self.count += 1
	if handoff := sendPack.ackRecord().preparedHandoff(); handoff != nil {
		self.preparedCount += 1
		self.canceledArrived = self.canceledArrived || handoff.cancellationRequested()
	}
	if sendPack.datagram() {
		self.datagramCount += 1
	}
	self.countIndex()
}

// A flow that gets its first Pack is the last in turn.
func (self *sendPackScheduler) addFlow(key sendSchedulingKey) *sendPackFlowQueue {
	var flow *sendPackFlowQueue
	if last := len(self.spare) - 1; 0 <= last {
		flow, self.spare[last] = self.spare[last], nil
		self.spare = self.spare[:last]
	} else {
		flow = &sendPackFlowQueue{}
		self.queueByteCount += flow.byteCount()
	}
	flow.key = key
	self.flows[key] = flow
	self.active = append(self.active, flow)
	return flow
}

// Removes a flow that has no Pack left.
func (self *sendPackScheduler) removeFlow(activeIndex int) {
	flow := self.active[activeIndex]
	delete(self.flows, flow.key)
	self.removeActive(activeIndex)
	if len(self.spare) < sendPackSpareFlowCount && cap(flow.packs) <= sendPackSpareFlowPackCount {
		flow.key, flow.turnByteCount = sendSchedulingKey{}, 0
		self.spare = append(self.spare, flow)
	} else {
		self.queueByteCount -= flow.byteCount()
	}
	self.countIndex()
}

func (self *sendPackScheduler) removeActive(index int) {
	copy(self.active[index:], self.active[index+1:])
	self.active[len(self.active)-1] = nil
	self.active = self.active[:len(self.active)-1]
}

// Removes one selected Pack from the carrier-neutral ingress order.
func (self *sendPackScheduler) removeOrder(sendPack *SendPack) {
	for orderIndex, orderedSendPack := range self.order {
		if orderedSendPack == sendPack {
			copy(self.order[orderIndex:], self.order[orderIndex+1:])
			self.order[len(self.order)-1] = nil
			self.order = self.order[:len(self.order)-1]
			if sendPack.ackRecord().preparedHandoff() != nil {
				self.preparedCount -= 1
			}
			if sendPack.datagram() {
				self.datagramCount -= 1
			}
			return
		}
	}
}

// Whether the Pack is a datagram of an app on this device. Nobody sends it again.
func (self *SendPack) datagram() bool {
	_, apps := self.ackTarget.(*parsedPacketGroup)
	return apps && !self.Ack && self.schedulingKey.valid && self.schedulingKey.ipFlow.protocol == IpProtocolUdp
}

// Whether datagrams and other data wait beside each other.
func (self *sendPackScheduler) alternates() bool {
	return 0 < self.datagramCount && self.datagramCount < self.count
}

// Whether the flow goes before everything that is no such flow.
func (self *sendPackScheduler) goesBefore(flow *sendPackFlowQueue) bool {
	return self.mayGoFirst(flow.packs[0])
}

// Like goesBefore, for a Pack that is not in the scheduler. Any goroutine may ask.
func (self *sendPackScheduler) mayGoFirst(sendPack *SendPack) bool {
	return self.datagramsFirst && sendPack.datagram()
}

// Whether the flow may send the next message, when others may not wait for it.
func (self *sendPackScheduler) mayBeNext(flow *sendPackFlowQueue) bool {
	return self.goesBefore(flow) == (0 < self.datagramRoomByteCount)
}

// What the Pack still has to send. A group that needs another message for it ends its
// flow's turn anyway (EndTurn), and how much one message takes may not be settled yet.
func (self *SendPack) unsentByteCount() ByteCount {
	if !self.logicalGroup {
		return self.serializedMessageByteCount()
	}
	return MessageByteCount(self.Frames[self.groupFrameIndex:])
}

// The flow sends the next message, with this Pack.
func (self *sendPackScheduler) noteTurn(flow *sendPackFlowQueue, sendPack *SendPack) {
	flow.turnByteCount += sendPack.unsentByteCount()
	if _, apps := sendPack.ackTarget.(*parsedPacketGroup); !apps {
		return
	}
	byteCount := sendPack.nextSerializedMessageByteCount()
	sendPack.goesFirst = self.goesBefore(flow)
	if !sendPack.goesFirst {
		self.datagramRoomByteCount = addDatagramRoom(self.datagramRoomByteCount, byteCount)
	} else if self.alternates() {
		// While the rest is held it doesn't wait for its turn, and what datagrams send then
		// is not taken off what they may send later.
		self.datagramRoomByteCount = max(0, self.datagramRoomByteCount-byteCount)
	}
}

// The Pack that the flow sent was not written after all.
func (self *sendPackScheduler) returnTurn(sendPack *SendPack) {
	flow := self.flows[sendPack.schedulingKey]
	if flow.turnByteCount == 0 {
		// its turn ended with this message, and will again
		flow.turnByteCount = DefaultMtu
	}
	flow.turnByteCount = max(0, flow.turnByteCount-sendPack.unsentByteCount())
	if _, apps := sendPack.ackTarget.(*parsedPacketGroup); !apps {
		return
	}
	if byteCount := sendPack.nextSerializedMessageByteCount(); !sendPack.goesFirst {
		self.datagramRoomByteCount -= datagramTurnShare * byteCount
	} else if self.alternates() {
		self.datagramRoomByteCount += byteCount
	}
}

// The Pack whose turn it is, nil for none. It passes the Packs that held
// reports: NoAck at a contract boundary (FILLFRACTION.md), validated immediate
// TCP controls whose separate custody is full, and what must stay behind such a
// control in its own flow. A flow that has only those keeps its place.
func (self *sendPackScheduler) nextInTurn(held func(*SendPack) bool) *SendPack {
	alternates := self.alternates()
	var first *SendPack
	for _, flow := range self.active {
		sendPack := flow.next(held)
		if sendPack != nil && (!alternates || self.mayBeNext(flow)) {
			return sendPack
		}
		if first == nil {
			first = sendPack
		}
	}
	return first
}

// Takes the Pack whose turn it is when it is eligible, and nothing otherwise.
func (self *sendPackScheduler) TakeInTurn(
	held func(*SendPack) bool,
	eligible func(*SendPack) bool,
) *SendPack {
	sendPack := self.nextInTurn(held)
	if sendPack == nil || !eligible(sendPack) {
		return nil
	}
	return self.take(held, sendPack)
}

// Takes the Pack that is next in the first flow where that is eligible. The flows
// before it keep their turns.
func (self *sendPackScheduler) TakePastTurn(
	held func(*SendPack) bool,
	eligible func(*SendPack) bool,
) *SendPack {
	for _, flow := range self.active {
		if sendPack := flow.next(held); sendPack != nil && eligible(sendPack) {
			return self.take(held, sendPack)
		}
	}
	return nil
}

// The Pack that may join a message of the flow with this key: what follows in
// the flow, then what is next in turn. It passes the flows whose next is a
// logical group, which joins nothing: they keep their turns, and the small
// packets of a page share messages also when downloads stand between them. It
// stays queued until it is taken.
func (self *sendPackScheduler) nextToJoin(
	key sendSchedulingKey,
	held func(*SendPack) bool,
) *SendPack {
	if flow := self.flows[key]; flow != nil && !flow.packs[0].logicalGroup {
		return flow.packs[0]
	}
	for _, flow := range self.active {
		for _, sendPack := range flow.packs {
			if sendPack.logicalGroup {
				break
			}
			if !held(sendPack) {
				return sendPack
			}
		}
	}
	return nil
}

// Takes a Pack in its flow's turn, which ends when what comes next doesn't fit in it. One
// thing always belongs to the turn of data: the connect, close or reset right behind it.
func (self *sendPackScheduler) take(held func(*SendPack) bool, sendPack *SendPack) *SendPack {
	self.noteTurn(self.flows[sendPack.schedulingKey], sendPack)
	self.takeUnordered(sendPack)
	flow := self.flows[sendPack.schedulingKey]
	if flow != nil && flow.turnEnds(held) && (sendPack.tcpOrderBarrier || !flow.packs[0].tcpOrderBarrier) {
		self.EndTurn(flow.key)
	}
	return sendPack
}

// Puts the flow behind every other active one.
func (self *sendPackScheduler) EndTurn(key sendSchedulingKey) {
	flow := self.flows[key]
	if index := slices.Index(self.active, flow); 0 <= index {
		self.removeActive(index)
		self.active = append(self.active, flow)
		flow.turnByteCount = 0
	}
}

// Returns a Pack that was taken and not written. Its flow is next again.
func (self *sendPackScheduler) PutBack(sendPack *SendPack) {
	self.PushFront(sendPack)
	self.returnTurn(sendPack)
	flow := self.flows[sendPack.schedulingKey]
	index := slices.Index(self.active, flow)
	copy(self.active[1:index+1], self.active[:index])
	self.active[0] = flow
}

// The earliest caller's deadline among Packs that waited at a contract
// boundary (`SendPack.contractHeld`), and whether any such Pack carries one.
func (self *sendPackScheduler) earliestContractHeldDeadline() (time.Time, bool) {
	var earliest time.Time
	found := false
	for _, sendPack := range self.order {
		if !sendPack.contractHeld || sendPack.deadline.IsZero() {
			continue
		}
		if !found || sendPack.deadline.Before(earliest) {
			earliest = sendPack.deadline
			found = true
		}
	}
	return earliest, found
}

// Removes one Pack from wherever it is in its flow and in the ingress order.
func (self *sendPackScheduler) takeUnordered(sendPack *SendPack) *SendPack {
	flow := self.flows[sendPack.schedulingKey]
	for i, candidate := range flow.packs {
		if candidate == sendPack {
			copy(flow.packs[i:], flow.packs[i+1:])
			flow.packs[len(flow.packs)-1] = nil
			flow.packs = flow.packs[:len(flow.packs)-1]
			break
		}
	}
	self.removeOrder(sendPack)
	self.count--
	if len(flow.packs) == 0 {
		self.removeFlow(slices.Index(self.active, flow))
	}
	return sendPack
}

// Takes the next Pack of the first flow that may be next (mayBeNext) and where that is
// eligible, or of the first eligible one when there is none. As in nextInTurn, a flow's
// next is what comes behind the Packs that held reports, such as a request behind its
// connection's own acknowledgement.
func (self *sendPackScheduler) TakeEligible(
	held func(*SendPack) bool,
	eligible func(*SendPack) bool,
) *SendPack {
	alternates := self.alternates()
	var first *SendPack
	for _, flow := range self.active {
		sendPack := flow.next(held)
		if sendPack == nil || !eligible(sendPack) {
			continue
		}
		if !alternates || self.mayBeNext(flow) {
			return self.take(held, sendPack)
		}
		if first == nil {
			first = sendPack
		}
	}
	if first == nil {
		return nil
	}
	return self.take(held, first)
}

// Like nextToJoin where flows are kept apart: only what follows in the same flow.
func (self *sendPackScheduler) nextInFlow(key sendSchedulingKey) *SendPack {
	if flow := self.flows[key]; flow != nil {
		return flow.packs[0]
	}
	return nil
}

func (self *sendPackScheduler) HasEligible(
	held func(*SendPack) bool,
	eligible func(*SendPack) bool,
) bool {
	for _, flow := range self.active {
		if sendPack := flow.next(held); sendPack != nil && eligible(sendPack) {
			return true
		}
	}
	return false
}

// NoAck data is explicitly unordered. A memory-blocked reliable head cannot
// hold it behind retention capacity it never consumes, even in the same flow.
// The caller restricts eligible to packets guaranteed to remain NoAck.
// Prepared cancellation also uses this removal to dispose an unwritten Pack;
// it never sends ordered data around an earlier reliable owner.
func (self *sendPackScheduler) TakeUnorderedEligible(eligible func(*SendPack) bool) *SendPack {
	for _, pack := range self.order {
		if !eligible(pack) {
			continue
		}
		return self.takeUnordered(pack)
	}
	return nil
}

// Takes the Packs whose callers canceled them.
func (self *sendPackScheduler) TakeCanceled() *SendPack {
	// most messages have no caller that could
	if self.preparedCount == 0 {
		return nil
	}
	return self.TakeUnorderedEligible(func(sendPack *SendPack) bool {
		return sendPack.ackRecord().preparedHandoff().cancellationRequested()
	})
}

func (self *sendPackScheduler) Drain(dispose func(*SendPack)) {
	for _, flow := range self.active {
		for _, sendPack := range flow.packs {
			dispose(sendPack)
		}
	}
	self.flows = map[sendSchedulingKey]*sendPackFlowQueue{}
	self.active = nil
	self.spare = nil
	self.order = nil
	self.count = 0
	self.preparedCount = 0
	self.datagramCount = 0
	self.flowIndexCount = 0
	self.queueByteCount = 0
	self.countIndex()
}

// Only ordinary TCP feedback may pass older DATA of its own flow. A lifecycle
// owner cannot pass any predecessor, and no later member may cross that fence.
// Cancellation uses the separate removal path and never writes around it.
func (self *sendPackScheduler) canPassTcpLifecycle(candidate *SendPack) bool {
	flow := self.flows[candidate.schedulingKey]
	if flow == nil {
		return false
	}
	for _, prior := range flow.packs {
		if prior == candidate {
			return true
		}
		if candidate.tcpOrderBarrier || prior.tcpOrderBarrier {
			return false
		}
	}
	return false
}
