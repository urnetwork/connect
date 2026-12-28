package connect

import (
	"math"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"weak"
)

// A byte budget shared by transfer queues across sequences — typically all
// clients of one device (the control client plus every window client) — so
// the aggregate queue memory stays flat as the number of peers grows, while
// a single fast peer can still borrow a deep queue.
//
// Legacy queues reserve the bytes they hold above their guaranteed floor
// (`ResendQueueMinByteCount`/`ReceiveQueueMinByteCount`) and release them as
// items leave (see `transferQueue`). Admission gates on `Available` before a
// queue grows above its floor, so `Reserve` may transiently overdraft the
// total by up to one message per sequence past an admission that saw
// headroom. The floor keeps every sequence progressing when the pool is
// empty, which makes cross-sequence deadlock impossible.
//
// Retained-byte owners instead use TryReserve. A parented budget composes
// every admitted byte through its ancestors, with one admission/resize lock
// for the whole tree. Child ceilings may overlap (idle shares can be lent),
// but their live owners can never collectively overdraw the root.
//
// An owner that waits for bytes reserves through tryReserveOrQueue, and
// waiters are served in arrival order: whatever frees capacity reserves it
// for the oldest waiters it fits before any woken goroutine runs. Waking every
// waiter to race for the bytes let the runtime pick the winner: with no idle
// processor a releaser coming straight back, or the oldest woken waiter,
// reserved first and waited again ahead of the siblings it beat, so one of
// many producers won every release. No queued waiter fits the free capacity,
// so a request that fits it takes it at once without passing anyone it could
// serve. A large waiter that must not be passed at all, by smaller work that
// takes its room as fast as it frees, queues in turn (tryReserveOrQueueInTurn):
// while it waits, later requests that can wait queue behind it, and a grant
// stops at it. Work of several kinds that must not keep each other from the
// memory waits in even shares (newTransferMemoryBudgetEvenShareWithParent): what
// frees goes to the share that holds the least. CapacityNotify keeps its
// wake-all for owners that retry other state.
//
// A root's total is also its live limit. An owner that bounds the root's memory
// (the sdk's memory brake, a measured reserve) lowers it below the total it was
// constructed with, its nominal total. Children keep their own totals, which
// overlap under the root; what they may promise a peer they scale by the root's
// live share of its nominal total (rootShareByteCount), and TotalNotify wakes
// the owners that publish such a promise. A live limit bounds the data that is
// held, not the one message that keeps a sequence going: the exact next message
// of a receive sequence, and where the sequence holds later messages the run
// just above it within ReceiveBufferSettings.ReceiveHeadRunMaxByteCount, reserve
// up to the nominal total (tryReserveHeadRecoveryWithLock), and so does the next
// message of a send sequence with none in flight (tryReserveNextMessage). So a
// cut below what the tree holds cannot stop its sequences or pin their holds.
// The envelopes of open send sequences keep to a share of the live limit, and
// idle data lanes close when it falls (sendSequenceEnvelopes).
//
// All methods are safe for concurrent use. Parent relationships are immutable.
type TransferMemoryBudget struct {
	// Exact admission and role-driven resize share one linearization boundary.
	// A child uses its root's lock, never a second lock in the hierarchy.
	admissionLock  sync.Mutex
	parent         *TransferMemoryBudget
	root           *TransferMemoryBudget
	hasChildren    atomic.Bool
	totalByteCount atomic.Int64
	// The total at construction, immutable. A root's live total below it is
	// a limit its children's promises follow.
	nominalByteCount ByteCount
	// How many receive sequences keep room in it for a missing message, guarded by
	// the admission root's lock (tryReserveKeptRoomWithLock).
	keptRoomCount int
	// Whether the budget's total follows its admission root's live limit
	// (NewTransferMemoryBudgetFollowingRootWithParent), immutable.
	followsRootLimit bool
	usedByteCount    atomic.Int64
	// Encoded quota already backed by a physical owner on another branch.
	// It limits this branch without charging its shared ancestors again.
	quotaByteCount atomic.Int64
	// The sum of the guaranteed floors of every queue attached to this pool.
	// A queue below its floor is admitted whatever the pool says, so those
	// bytes are spoken for and are not lendable to anyone else.
	floorByteCount atomic.Int64
	// cumulative counters, so tests can assert reserve/release balance after
	// a build/load/teardown cycle (the message pool counts pattern)
	reservedByteCount atomic.Int64
	releasedByteCount atomic.Int64
	// The memory of small work this budget and its descendants count beside
	// what they admit (Count): never refused, never waited for, and never
	// read by an admission.
	countedByteCount atomic.Int64
	// cumulative counters of Count and Uncount, as reservedByteCount and
	// releasedByteCount are of the admissions
	countedTotalByteCount   atomic.Int64
	uncountedTotalByteCount atomic.Int64

	// State retained against this budget that gives way to its small work
	// (countGivingWay).
	retainers memoryRetainers

	// The open send sequences whose envelopes the tree holds, and the data
	// lanes that close when they are past their share. Only the admission root
	// keeps it.
	sendSequences sendSequenceEnvelopes

	// The large next messages of send sequences that passed a cut, or wait for
	// their turn (transfer_send_next_message.go). Only the admission root keeps
	// it, under its admissionLock.
	nextMessages nextMessageTurns

	// The messages receive sequences refused and still miss
	// (transfer_receive_refused.go). Only the admission root keeps it.
	refusedMessages refusedMessageLists

	notify atomic.Pointer[transferMemoryBudgetNotify]
	// Closed by a change of any total in the tree, and only by that. Only the
	// admission root keeps it. Releases never close it, so an owner that
	// follows the tree's limits waits on it without a wake per packet.
	totalNotify atomic.Pointer[transferMemoryBudgetNotify]

	// Queued tryReserveOrQueue waiters of the whole tree in arrival order.
	// Only the admission root keeps them, under its admissionLock.
	reserveWaiters []*transferMemoryReserveWaiter
	// How many of reserveWaiters wait in turn (tryReserveOrQueueInTurn), under
	// the admissionLock.
	inTurnWaiterCount int
	// Closed when work of the tree is refused memory or has to wait for it, for
	// the holders that give their own back then (tryReserveSpare, holdSpare).
	// Nil without one. Only the admission root keeps it, under its
	// admissionLock.
	spareRefused chan struct{}
	// The shares carved out of the budget for work that takes turns of its own
	// (newTransferMemoryBudgetTurnShareWithParent): their reservations do not
	// hold the budget's turn (turnByteCountWithLock). Weak, so a share its owner
	// dropped goes. Only the admission root keeps them, under its
	// admissionLock.
	turnShares []weak.Pointer[TransferMemoryBudget]
	// The budget is an even share (newTransferMemoryBudgetEvenShareWithParent).
	// Immutable.
	evenShare bool
	// The part of what the budget holds that has to stay free when it is given
	// more, and how much at least (newTransferMemoryBudgetLeavingWithParent). 0
	// for a budget that may take its parents' last room. Immutable.
	leaveDivisor      ByteCount
	leaveMinByteCount ByteCount
	// Until roomEndTime this even share is given no more than it holds while
	// roomShare holds nothing (leaveRoomFor), and then roomTimer asks for its
	// waiters again. Nil for a share that never left room. Guarded by the
	// admission root's admissionLock.
	roomShare   *TransferMemoryBudget
	roomEndTime time.Time
	roomTimer   *time.Timer
	// The shares of the dials that reserve from this budget, by what carries
	// them (transport_dial_memory.go). Nil before the first dial.
	dialShares atomic.Pointer[dialMemoryShares]
	// The part of this budget for what arrives without a promise
	// (ReceiveBufferSettings.unpromisedReceiveBudget). Nil before the first.
	unpromisedReceive atomic.Pointer[TransferMemoryBudget]

	// Admission waiters are intrusive and own reusable one-item channels.
	// Releasing one receive-window reservation wakes only the number of
	// eligible setup attempts that the resulting capacity can satisfy.
	capacityWaitStateLock sync.Mutex
	capacityWaitHead      *transferMemoryBudgetWaiter
	capacityWaitTail      *transferMemoryBudgetWaiter
	capacityWaiterCount   atomic.Int64

	// Peer-connection reservations are fixed-size lifetime owners rather than
	// packet queues. Their lazily allocated ownership state lets every
	// WebRtcManager sharing this budget see a teardown already in progress and
	// reclaim an obsolete owner across manager generations. A pointer keeps the
	// common queue-only budget at one machine word of overhead.
	peerConnectionAdmissionState atomic.Pointer[peerConnectionAdmissionState]
}

// transferMemoryBudgetNotify is one capacity-notification generation. An
// atomic swap gives one releaser exclusive ownership of closing the channel,
// while subscribers either join this generation or publish the next one.
type transferMemoryBudgetNotify struct {
	channel chan struct{}
}

// One queued exact reservation. A grant reserves byteCount from budget under
// the root's admission lock before ready closes, so a closed ready channel
// means the caller owns the reservation.
type transferMemoryReserveWaiter struct {
	budget    *TransferMemoryBudget
	byteCount ByteCount
	ready     chan struct{}
	quotaStop *TransferMemoryBudget
	// later waiters and requests wait behind it, though they would fit
	// (tryReserveOrQueueInTurn)
	inTurn bool
	// what the running grant did with it (grantReserveWaitersWithLock)
	asked   bool
	granted bool
}

// transferMemoryBudgetWaiter is one reusable admission subscription. The
// owning P2P transport calls subscribe and reset from its one lifecycle
// goroutine; list fields are protected by the budget's capacityWaitStateLock.
type transferMemoryBudgetWaiter struct {
	notify                 chan struct{}
	budget                 *TransferMemoryBudget
	requiredByteCount      ByteCount
	previousCapacityWaiter *transferMemoryBudgetWaiter
	nextCapacityWaiter     *transferMemoryBudgetWaiter
	registered             bool
}

func newTransferMemoryBudgetWaiter() *transferMemoryBudgetWaiter {
	return &transferMemoryBudgetWaiter{
		notify: make(chan struct{}, 1),
	}
}

// subscribe arms the waiter before its owner attempts admission, preventing a
// release between the failed reservation and the wait from being lost.
func (self *transferMemoryBudgetWaiter) subscribe(
	budget *TransferMemoryBudget,
	requiredByteCount ByteCount,
) <-chan struct{} {
	self.reset()
	if budget == nil {
		return nil
	}
	select {
	case <-self.notify:
	default:
	}
	self.budget = budget
	self.requiredByteCount = max(0, requiredByteCount)
	budget.addCapacityWaiter(self)
	return self.notify
}

// reset removes an armed subscription. A wake already assigned to this
// waiter is drained; the owner either consumed capacity or is about to
// re-subscribe immediately against current state.
func (self *transferMemoryBudgetWaiter) reset() {
	if self.budget != nil {
		self.budget.removeCapacityWaiter(self)
		self.budget = nil
	}
	select {
	case <-self.notify:
	default:
	}
}

func NewTransferMemoryBudget(totalByteCount ByteCount) *TransferMemoryBudget {
	budget := &TransferMemoryBudget{nominalByteCount: totalByteCount}
	budget.totalByteCount.Store(totalByteCount)
	return budget
}

// NewTransferMemoryBudgetWithParent creates an exact-admission child. Its
// capacity is a ceiling, not an eager reservation: only live ownership is
// charged to the child and every ancestor. Never reparent an existing pool,
// because old generations may still own its reservations.
func NewTransferMemoryBudgetWithParent(totalByteCount ByteCount, parent *TransferMemoryBudget) *TransferMemoryBudget {
	budget := NewTransferMemoryBudget(totalByteCount)
	if parent != nil {
		budget.parent = parent
		budget.root = parent.admissionRoot()
		budget.root.admissionLock.Lock()
		parent.hasChildren.Store(true)
		budget.root.admissionLock.Unlock()
	}
	return budget
}

// An exact-admission child, as NewTransferMemoryBudgetWithParent makes, for
// work that takes turns of its own in the parent's tree, such as the API share
// of a connect ledger whose carrier dials go one at a time over a memory
// backstop's line (MemoryBackstop.waitTurn): what it holds counts in the tree's
// total, but does not hold the admission root's turn (turnByteCountWithLock).
func newTransferMemoryBudgetTurnShareWithParent(totalByteCount ByteCount, parent *TransferMemoryBudget) *TransferMemoryBudget {
	budget := NewTransferMemoryBudgetWithParent(totalByteCount, parent)
	if parent != nil {
		root := budget.root
		root.admissionLock.Lock()
		defer root.admissionLock.Unlock()
		root.turnShares = append(root.turnShares, weak.Make(budget))
	}
	return budget
}

// An exact-admission child, as NewTransferMemoryBudgetWithParent makes, for one
// of several kinds of work that wait for the same memory and must not keep each
// other from it, such as the dials over tcp and those over udp of a dial ledger.
// Its total is its parents': it sets no memory aside, so a kind that waits alone
// is given all that frees. While several wait, what frees goes to the longest
// waiting one of the share that holds the least (grantReserveWaitersWithLock).
func newTransferMemoryBudgetEvenShareWithParent(parent *TransferMemoryBudget) *TransferMemoryBudget {
	budget := NewTransferMemoryBudgetWithParent(math.MaxInt64, parent)
	budget.evenShare = true
	return budget
}

// An exact-admission child, as NewTransferMemoryBudgetWithParent makes, for one of
// many owners of the same memory, such as the downloads of one of a nat's clients.
// It is given more only while 1/divisor of what it holds, and at least
// minByteCount, stays free after it in each parent. It never has to leave more than
// it holds itself, so one that holds nothing takes the last room. It has no total of
// its own, and sets no memory aside.
func newTransferMemoryBudgetLeavingWithParent(divisor ByteCount, minByteCount ByteCount, parent *TransferMemoryBudget) *TransferMemoryBudget {
	budget := NewTransferMemoryBudgetWithParent(math.MaxInt64, parent)
	budget.leaveDivisor, budget.leaveMinByteCount = divisor, minByteCount
	return budget
}

// For the duration from now on, the even share is given memory only while it holds
// none or the other even share of the same parent holds some. So work of the other
// share that is about to ask still finds room, though this share asked first. What
// waits keeps its place in line, and nothing is taken from what the share holds.
func (self *TransferMemoryBudget) leaveRoomFor(share *TransferMemoryBudget, duration time.Duration) {
	if duration <= 0 {
		return
	}
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	self.roomShare = share
	self.roomEndTime = time.Now().Add(duration)
	if self.roomTimer == nil {
		self.roomTimer = time.AfterFunc(duration, func() {
			root.admissionLock.Lock()
			defer root.admissionLock.Unlock()
			root.grantReserveWaitersWithLock()
		})
	} else {
		self.roomTimer.Reset(duration)
	}
}

// Whether the share is given no more for now (leaveRoomFor). Called with the
// admission root's admissionLock held.
func (self *TransferMemoryBudget) leavesRoomWithLock() bool {
	return self.roomShare != nil && 0 < self.UsedByteCount() && self.roomShare.UsedByteCount() == 0 &&
		time.Now().Before(self.roomEndTime)
}

// NewTransferMemoryBudgetFollowingRootWithParent creates an exact-admission
// child, as NewTransferMemoryBudgetWithParent does, whose total follows its
// admission root's live limit: totalByteCount while the root is at or above
// its nominal total, and totalByteCount scaled by the root's live share of its
// nominal total while an owner that bounds the root's memory (the sdk's memory
// brake, its measured headroom cap) has lowered it (rootShareByteCount). So the
// budget's room shrinks in proportion as the root is cut and returns as the
// cut lifts; the root's change wakes its waiters (SetTotalByteCount). A lower
// total admits nothing new above it and evicts nothing: what the budget holds
// stays held and drains as its owners release it. TotalByteCount, Available
// and every admission read the followed total; SetTotalByteCount sets the
// total it follows from. Without a parent it is a plain budget.
func NewTransferMemoryBudgetFollowingRootWithParent(totalByteCount ByteCount, parent *TransferMemoryBudget) *TransferMemoryBudget {
	budget := NewTransferMemoryBudgetWithParent(totalByteCount, parent)
	budget.followsRootLimit = parent != nil
	return budget
}

// The budget's total as its admissions read it: its own total, scaled by its
// admission root's live share when it follows the root's limit.
func (self *TransferMemoryBudget) liveTotalByteCount() ByteCount {
	total := self.totalByteCount.Load()
	if self.followsRootLimit {
		return self.rootShareByteCount(total)
	}
	return total
}

// Parent returns the immutable admission parent, or nil for a root/legacy pool.
func (self *TransferMemoryBudget) Parent() *TransferMemoryBudget {
	return self.parent
}

func (self *TransferMemoryBudget) admissionRoot() *TransferMemoryBudget {
	if self.root != nil {
		return self.root
	}
	return self
}

// The budget's total: for a budget that follows its root's limit, the total
// it follows from scaled by the root's live share (liveTotalByteCount).
func (self *TransferMemoryBudget) TotalByteCount() ByteCount {
	return self.liveTotalByteCount()
}

// SetTotalByteCount retunes the budget capacity live (e.g. reallocating the
// provider share to the client pair while providing is off). Shrinking does
// not evict reserved bytes; the pool admits nothing new above the new total
// until enough releases drain it. On a root it sets the live limit that the
// children's promises follow (rootShareByteCount); a change of any total
// closes the tree's TotalNotify. A lower limit of the root asks idle data lanes
// to close when the open send sequences hold more than their share of it
// (sendSequenceEnvelopes).
func (self *TransferMemoryBudget) SetTotalByteCount(totalByteCount ByteCount) {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	previousByteCount := self.totalByteCount.Swap(totalByteCount)
	root.grantReserveWaitersWithLock()
	root.admissionLock.Unlock()
	self.notifyCapacityChanged()
	if previousByteCount != totalByteCount {
		if notify := root.totalNotify.Swap(nil); notify != nil {
			close(notify.channel)
		}
	}
	if self == root && totalByteCount < previousByteCount {
		root.sendSequences.retireIdleLanes()
	}
}

// TotalNotify returns a channel closed the next time any budget in this tree
// changes its total. Take it immediately before reading the totals it guards,
// so a change between the two is not lost. Releases and reservations never
// close it.
func (self *TransferMemoryBudget) TotalNotify() <-chan struct{} {
	self = self.admissionRoot()
	var candidate *transferMemoryBudgetNotify
	for {
		if notify := self.totalNotify.Load(); notify != nil {
			return notify.channel
		}
		if candidate == nil {
			candidate = &transferMemoryBudgetNotify{
				channel: make(chan struct{}),
			}
		}
		if self.totalNotify.CompareAndSwap(nil, candidate) {
			return candidate.channel
		}
	}
}

// The share of byteCount that the admission root's live limit leaves this
// budget: byteCount scaled by the root's total over its nominal total, at most
// byteCount. A root and its own capacity are unscaled, and so is a root whose
// limit is at or above its nominal total or that was constructed empty.
// Intermediate parents are not consulted: their totals move with roles and
// already overlap under the root, which alone bounds the tree's memory.
func (self *TransferMemoryBudget) rootShareByteCount(byteCount ByteCount) ByteCount {
	root := self.admissionRoot()
	if root == self || byteCount <= 0 {
		return byteCount
	}
	nominal := root.nominalByteCount
	limit := max(0, root.totalByteCount.Load())
	if nominal <= 0 || nominal <= limit {
		return byteCount
	}
	// limit < nominal, so the 128-bit product's high word is below the
	// divisor and the quotient fits; it is at most byteCount.
	hi, lo := bits.Mul64(uint64(byteCount), uint64(limit))
	quotient, _ := bits.Div64(hi, lo, uint64(nominal))
	return ByteCount(quotient)
}

// Whether the admission root's live limit is below its nominal total: a cut
// (the sdk's memory brake, a measured reserve) is in effect. A root constructed
// empty is never cut.
func (self *TransferMemoryBudget) rootCut() bool {
	root := self.admissionRoot()
	return 0 < root.nominalByteCount && root.totalByteCount.Load() < root.nominalByteCount
}

// addFloor and removeFloor track the guaranteed floors of attached queues, so
// the pool can say what it would lend one of them at full demand.
func (self *TransferMemoryBudget) addFloor(byteCount ByteCount) {
	self.floorByteCount.Add(int64(max(0, byteCount)))
}

func (self *TransferMemoryBudget) removeFloor(byteCount ByteCount) {
	self.floorByteCount.Add(-int64(max(0, byteCount)))
}

// LendableByteCount is the static permission ceiling for a queue with the
// given guaranteed floor: the pool less the floors guaranteed to the other
// attached queues (THROUGHPUTFIX §38.9). Zero when those floors take the whole
// pool: a share of nothing, which leaves the queue only its own floor.
//
// This is what the window rule's share means, and it is deliberately not
// `Available`. Available is a transient — it is zero whenever the pool happens
// to be reserved elsewhere at that instant — and reading a transient as a
// limit pins the window at its floor for reasons that have nothing to do with
// the path. Admission still consults Available; the ceiling does not.
func (self *TransferMemoryBudget) LendableByteCount(ownFloorByteCount ByteCount) ByteCount {
	otherFloors := max(0, ByteCount(self.floorByteCount.Load())-max(0, ownFloorByteCount))
	return max(0, self.liveTotalByteCount()-otherFloors)
}

// The most the budget can hold: the least total of it and its ancestors.
func (self *TransferMemoryBudget) largestReservationByteCount() ByteCount {
	largest := ByteCount(math.MaxInt64)
	for budget := self; budget != nil; budget = budget.parent {
		largest = min(largest, budget.liveTotalByteCount())
	}
	return largest
}

// Available is the unreserved remainder of the budget
func (self *TransferMemoryBudget) Available() ByteCount {
	return max(0, self.roomByteCount(false))
}

// The largest reservation tryReserveUnderWithLock admits now: the least that is
// left in the budget and each of its ancestors, negative where one holds more
// than its total. With headRecovery as tryReserveHeadRecoveryWithLock admits it.
func (self *TransferMemoryBudget) roomByteCount(headRecovery bool) ByteCount {
	room := ByteCount(math.MaxInt64)
	for budget := self; budget != nil; budget = budget.parent {
		total := budget.liveTotalByteCount()
		if headRecovery {
			total = budget.headRecoveryTotalByteCount()
		}
		room = min(room, total-budget.usedByteCount.Load()-budget.quotaByteCount.Load())
	}
	return room
}

func (self *TransferMemoryBudget) UsedByteCount() ByteCount {
	return self.usedByteCount.Load()
}

// Reserve preserves legacy standalone queue overdraft semantics. Hierarchies
// require exact retained admission: callers must use TryReserve and handle
// refusal before taking ownership. Reserve is permitted there only for an
// already-proven fitting claim; violating that contract is a programming bug.
func (self *TransferMemoryBudget) Reserve(byteCount ByteCount) {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	if self.root != nil || self.hasChildren.Load() {
		if !self.tryReserveWithLock(byteCount) {
			panic("TransferMemoryBudget.Reserve: exact hierarchy requires TryReserve")
		}
		return
	}
	self.usedByteCount.Add(byteCount)
	self.reservedByteCount.Add(byteCount)
}

// TryReserve atomically reserves byteCount only when it fits within the
// current total. Mobile transfer owners and fixed-size lifetime owners use
// this exact admission ceiling. Legacy transfer queues retain Reserve's
// bounded-overdraft semantics until explicitly opting into retained accounting.
func (self *TransferMemoryBudget) TryReserve(byteCount ByteCount) bool {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	return self.tryReserveWithLock(byteCount)
}

func (self *TransferMemoryBudget) tryReserveWithLock(byteCount ByteCount) bool {
	return self.tryReserveUnderWithLock(byteCount, 0, false)
}

// As TryReserve, but only when every budget in the chain keeps at least
// leaveByteCount free after it. An owner that holds bytes ahead of another
// charge on the same ledger uses it, so it cannot take that charge's last
// room: the P2P receive route's datagram queue leaves the Pack handoff room
// for the message the shared reader takes next.
func (self *TransferMemoryBudget) tryReserveLeaving(byteCount ByteCount, leaveByteCount ByteCount) bool {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	return self.tryReserveLeavingWithLock(byteCount, max(0, leaveByteCount))
}

// As tryReserveLeaving, and this budget itself keeps ownByteCount free besides,
// which its parents need not have.
func (self *TransferMemoryBudget) tryReserveLeavingOwn(byteCount ByteCount, leaveByteCount ByteCount, ownByteCount ByteCount) bool {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	leaveByteCount = max(0, leaveByteCount)
	free := self.liveTotalByteCount() - self.usedByteCount.Load() - self.quotaByteCount.Load()
	if free-leaveByteCount-max(0, ownByteCount) < byteCount {
		return false
	}
	return self.tryReserveLeavingWithLock(byteCount, leaveByteCount)
}

func (self *TransferMemoryBudget) tryReserveLeavingWithLock(byteCount ByteCount, leaveByteCount ByteCount) bool {
	return self.tryReserveUnderWithLock(byteCount, leaveByteCount, false)
}

// Reserves as tryReserveWithLock does, except that the admission root, and a
// part of the tree between it and this budget, admits up to the larger of its
// live limit and its nominal total. Only the exact next
// message of a receive sequence, and where the sequence holds later messages
// the run just above it, reserve this way. A root cut below what the tree holds
// (the sdk's memory brake, a measured reserve) would refuse that message on
// every retransmission while its owners kept the root full: the hold of the
// sequence itself, which drains only through it, or others, such as the
// envelopes of open send sequences. Admission takes at most one such head at a
// sequence's delivery point, and at most
// ReceiveBufferSettings.ReceiveHeadRunMaxByteCount of a sequence's run and of later
// messages that the sender names as its next (receivesNextWithLock); the nominal
// totals and this budget's own total still bound them all. Caller holds the
// admission root's lock.
func (self *TransferMemoryBudget) tryReserveHeadRecoveryWithLock(byteCount ByteCount) bool {
	return self.tryReserveUnderWithLock(byteCount, 0, true)
}

// The total a head recovery reservation may fill: for the admission root and for
// a part with children of its own, the larger of its live limit and its nominal
// total; for any other budget, its total, unscaled by the root's limit. A part is
// lowered as the root is, and may then hold more than its total: the sdk's client
// part gives room to the provider part when the device starts to provide.
func (self *TransferMemoryBudget) headRecoveryTotalByteCount() ByteCount {
	total := self.totalByteCount.Load()
	if self.parent == nil || self.hasChildren.Load() {
		total = max(total, self.nominalByteCount)
	}
	return total
}

func (self *TransferMemoryBudget) tryReserveUnderWithLock(byteCount ByteCount, leaveByteCount ByteCount, headRecovery bool) bool {
	if !self.fitsUnderWithLock(byteCount, leaveByteCount, headRecovery) {
		return false
	}
	for budget := self; budget != nil; budget = budget.parent {
		budget.usedByteCount.Add(byteCount)
		budget.reservedByteCount.Add(byteCount)
	}
	return true
}

// Whether tryReserveUnderWithLock would reserve byteCount. Where the memory does
// not reach, the holders of tryReserveSpare and holdSpare are asked for theirs.
func (self *TransferMemoryBudget) fitsUnderWithLock(byteCount ByteCount, leaveByteCount ByteCount, headRecovery bool) bool {
	if byteCount < 0 {
		return false
	}
	if 0 < self.leaveDivisor {
		held := self.UsedByteCount()
		leaveByteCount = max(leaveByteCount, min(held, max(self.leaveMinByteCount, held/self.leaveDivisor)))
	}
	if self.roomByteCount(headRecovery)-leaveByteCount < byteCount {
		self.admissionRoot().endSparesWithLock()
		return false
	}
	return true
}

// What holds the admission root's turn: what the tree holds, admitted and
// quota, less what its turn shares hold (newTransferMemoryBudgetTurnShareWithParent),
// whose work takes turns of its own. The turn is a memory backstop's: over its
// line the tree's work goes one at a time (MemoryBackstop.waitTurn). Called on
// the admission root with its admissionLock held.
func (self *TransferMemoryBudget) turnByteCountWithLock() ByteCount {
	shareByteCount := ByteCount(0)
	self.turnShares = slices.DeleteFunc(self.turnShares, func(share weak.Pointer[TransferMemoryBudget]) bool {
		budget := share.Value()
		if budget == nil {
			return true
		}
		shareByteCount += ByteCount(budget.usedByteCount.Load())
		return false
	})
	return max(0, ByteCount(self.usedByteCount.Load()+self.quotaByteCount.Load())-shareByteCount)
}

// What holds the admission root's turn now (turnByteCountWithLock).
func (self *TransferMemoryBudget) turnByteCount() ByteCount {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	return root.turnByteCountWithLock()
}

// As TryReserve, but only while no one else holds the admission root's turn
// (turnByteCountWithLock) and no waiter waits for it in turn: the work a
// memory backstop over its line lets through, one at a time, for a caller that
// does not wait. A reservation larger than the budget's total is refused, as
// TryReserve refuses it.
func (self *TransferMemoryBudget) tryReserveAlone(byteCount ByteCount) bool {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	if 0 < root.inTurnWaiterCount || 0 < root.turnByteCountWithLock() {
		root.endSparesWithLock()
		return false
	}
	return self.tryReserveWithLock(byteCount)
}

// As tryReserveAlone, for a caller that holds besideByteCount of the turn
// already (a dial's other attempts) and waits (MemoryBackstop.waitTurn): when
// the turn is its own but the bytes do not fit, what the turn shares hold takes
// the room, and it queues in turn (tryReserveOrQueueInTurn), so later work does
// not pass it. Not reserved and no waiter when the turn is another's: the
// caller looks again at the tree's next release (CapacityNotify).
func (self *TransferMemoryBudget) tryReserveTurnOrQueue(byteCount ByteCount, besideByteCount ByteCount) (bool, *transferMemoryReserveWaiter) {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	if byteCount < 0 || 0 < root.inTurnWaiterCount || besideByteCount < root.turnByteCountWithLock() {
		root.endSparesWithLock()
		return false, nil
	}
	if self.tryReserveWithLock(byteCount) {
		return true, nil
	}
	return false, self.queueWithLock(byteCount, true)
}

// Counts byteCount of memory held by small work, in this budget and each of
// its ancestors, beside what they admit (owner 2026-12-19: count all, limit
// the big). Only large work is admitted against a budget and may wait for it
// (TryReserve, tryReserveOrQueue); small work (a flow's state, a race, a stats
// path, a probe, a request's encodings and stacks) is counted, never refused
// and never waited for, and no admission reads the count: a large operation
// never waits on room small work holds, so nothing needed to free a share
// waits on that share, and the small work's own count caps bound it. The
// owner's memory report shows the count with what is admitted
// (HeldByteCount), and the measured memory backstop (memory_backstop.go)
// stops new work when the real memory nears its line. The caller gives back
// exactly what it counted with Uncount. Never blocks; takes no lock.
func (self *TransferMemoryBudget) Count(byteCount ByteCount) {
	if self == nil || byteCount <= 0 {
		return
	}
	for budget := self; budget != nil; budget = budget.parent {
		budget.countedByteCount.Add(int64(byteCount))
		budget.countedTotalByteCount.Add(int64(byteCount))
	}
}

// Gives back byteCount that Count counted.
func (self *TransferMemoryBudget) Uncount(byteCount ByteCount) {
	if self == nil || byteCount <= 0 {
		return
	}
	for budget := self; budget != nil; budget = budget.parent {
		budget.uncountedTotalByteCount.Add(int64(byteCount))
		if counted := budget.countedByteCount.Add(-int64(byteCount)); counted < 0 {
			DefaultLogger().Errorf("[tmb]uncount below zero (%d)", counted)
		}
	}
}

// As Count, for small work that retained state gives way to: once the budget
// holds more than its total, counted with admitted, its retainers give back
// what it holds past its total, or all they can spare (memoryRetainers.giveWay).
// The caller must hold no lock a retainer takes.
func (self *TransferMemoryBudget) countGivingWay(byteCount ByteCount) {
	if self == nil || byteCount <= 0 {
		return
	}
	self.Count(byteCount)
	self.retainers.giveWay(func() ByteCount {
		return self.HeldByteCount() + ByteCount(self.quotaByteCount.Load()) - self.liveTotalByteCount()
	})
}

// The memory small work counts in the budget and its descendants (Count).
func (self *TransferMemoryBudget) CountedByteCount() ByteCount {
	if self == nil {
		return 0
	}
	return ByteCount(self.countedByteCount.Load())
}

// What the budget holds in all: what it admits (UsedByteCount) and what small
// work counts in it (CountedByteCount).
func (self *TransferMemoryBudget) HeldByteCount() ByteCount {
	if self == nil {
		return 0
	}
	return ByteCount(self.usedByteCount.Load() + self.countedByteCount.Load())
}

// Release returns bytes to the budget
func (self *TransferMemoryBudget) Release(byteCount ByteCount) {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	for budget := self; budget != nil; budget = budget.parent {
		used := budget.usedByteCount.Add(-byteCount)
		budget.releasedByteCount.Add(byteCount)
		if used < 0 {
			DefaultLogger().Errorf("[tmb]release below zero (%d)", used)
		}
	}
	root.grantReserveWaitersWithLock()
	root.admissionLock.Unlock()
	self.notifyCapacityChanged()
}

// Reserves byteCount at once when it fits, as TryReserve does. Otherwise
// queues a waiter behind every earlier one, and the caller must either receive
// from the waiter's ready channel, which closes once byteCount is reserved on
// its behalf, or abandon it. A negative byteCount is refused with no waiter.
// A caller that cannot wait uses TryReserve, which holds no place in line.
func (self *TransferMemoryBudget) tryReserveOrQueue(byteCount ByteCount) (bool, *transferMemoryReserveWaiter) {
	return self.tryReserveOrQueueTurn(byteCount, false)
}

// As tryReserveOrQueue, for a waiter that must not be passed: while it waits,
// a later request queues behind it though it would fit, and a grant stops at
// it, so smaller work cannot take its room each time some frees. Only the
// connect ledger's dials (net_http_dial_attempt_memory.go,
// tryReserveTurnOrQueue) and an owner's large work (memory_large_work.go)
// wait this way: a waiter in turn holds back the tree's every other waiting
// request, so its wait must end at work that needs nothing of them.
func (self *TransferMemoryBudget) tryReserveOrQueueInTurn(byteCount ByteCount) (bool, *transferMemoryReserveWaiter) {
	return self.tryReserveOrQueueTurn(byteCount, true)
}

func (self *TransferMemoryBudget) tryReserveOrQueueTurn(byteCount ByteCount, inTurn bool) (bool, *transferMemoryReserveWaiter) {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	if byteCount < 0 {
		return false, nil
	}
	// no one passes a waiter in turn
	if root.inTurnWaiterCount == 0 && !self.leavesRoomWithLock() && self.tryReserveWithLock(byteCount) {
		if self.evenShare {
			// the other share may have left room for this one
			root.grantReserveWaitersWithLock()
		}
		return true, nil
	}
	return false, self.queueWithLock(byteCount, inTurn)
}

// Queues a waiter for byteCount behind the tree's others. Called with the
// root's admissionLock held.
func (self *TransferMemoryBudget) queueWithLock(byteCount ByteCount, inTurn bool) *transferMemoryReserveWaiter {
	root := self.admissionRoot()
	root.endSparesWithLock()
	waiter := &transferMemoryReserveWaiter{budget: self, byteCount: byteCount, ready: make(chan struct{}), inTurn: inTurn}
	root.reserveWaiters = append(root.reserveWaiters, waiter)
	if inTurn {
		root.inTurnWaiterCount += 1
	}
	return waiter
}

// As TryReserve, for work that nobody is to wait for: refused while anyone waits,
// and the caller gives byteCount back at once when refused closes, which is when
// other work of the tree is refused memory or has to wait for it.
func (self *TransferMemoryBudget) tryReserveSpare(byteCount ByteCount) (refused <-chan struct{}, reserved bool) {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	if 0 < len(root.reserveWaiters) {
		return nil, false
	}
	// its own refusal asks no holder for memory
	refusedNotify := root.spareRefused
	root.spareRefused = nil
	reserved = self.tryReserveWithLock(byteCount)
	root.spareRefused = refusedNotify
	if !reserved {
		return nil, false
	}
	return root.spareRefusedWithLock(), true
}

// As tryReserveSpare, for bytes that the caller holds already and keeps while
// leaveByteCount is free beside them: false when less is, and the caller asks
// again when refused closes.
func (self *TransferMemoryBudget) holdSpare(leaveByteCount ByteCount) (refused <-chan struct{}, spare bool) {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	if self.roomByteCount(false) < leaveByteCount {
		return nil, false
	}
	return root.spareRefusedWithLock(), true
}

// What closes when the holders of spare memory are asked for it. Called on the
// admission root with its admissionLock held.
func (self *TransferMemoryBudget) spareRefusedWithLock() <-chan struct{} {
	if self.spareRefused == nil {
		self.spareRefused = make(chan struct{})
	}
	return self.spareRefused
}

// Asks the holders of tryReserveSpare and holdSpare for their memory. Called on
// the admission root with its admissionLock held.
func (self *TransferMemoryBudget) endSparesWithLock() {
	if self.spareRefused != nil {
		close(self.spareRefused)
		self.spareRefused = nil
	}
}

// As TryReserve, but not past a waiter in turn (tryReserveOrQueueInTurn).
func (self *TransferMemoryBudget) tryReserveBehindTurn(byteCount ByteCount) bool {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	return root.inTurnWaiterCount == 0 && self.tryReserveWithLock(byteCount)
}

// Withdraws a waiter whose caller stopped waiting. Bytes already reserved for
// it pass on as their release would, so no grant is lost.
func (self *transferMemoryReserveWaiter) abandon() {
	root := self.budget.admissionRoot()
	root.admissionLock.Lock()
	if index := slices.Index(root.reserveWaiters, self); 0 <= index {
		root.reserveWaiters = slices.Delete(root.reserveWaiters, index, index+1)
		if self.inTurn {
			// those behind it go on, and the turn is free
			root.inTurnWaiterCount -= 1
			root.grantReserveWaitersWithLock()
		}
		root.admissionLock.Unlock()
		if self.inTurn {
			self.budget.notifyCapacityChanged()
		}
		return
	}
	root.admissionLock.Unlock()
	if self.quotaStop != nil {
		self.budget.releaseReceiveQuota(self.byteCount, self.quotaStop)
	} else {
		self.budget.Release(self.byteCount)
	}
}

// Reserves for queued waiters, oldest first, each one that fits, up to a
// waiter in turn that does not. The waiters of even shares keep the places in
// line that they hold together, and each place goes to the one of them that is
// next (nextEvenShareWaiterWithLock). Called on the admission root, with its
// admissionLock held, after capacity grew.
func (self *TransferMemoryBudget) grantReserveWaitersWithLock() {
	if len(self.reserveWaiters) == 0 {
		return
	}
	for _, waiter := range self.reserveWaiters {
		if waiter.takesEvenShare() {
			waiter = self.nextEvenShareWaiterWithLock()
		}
		waiter.asked = true
		reserved := false
		if waiter.quotaStop != nil {
			reserved = waiter.budget.tryReserveQuotaWithLock(waiter.byteCount, waiter.quotaStop)
		} else if !waiter.budget.leavesRoomWithLock() {
			reserved = waiter.budget.tryReserveWithLock(waiter.byteCount)
		}
		if reserved {
			waiter.granted = true
			close(waiter.ready)
			if waiter.inTurn {
				self.inTurnWaiterCount -= 1
			}
		} else if waiter.inTurn {
			break
		}
	}
	self.reserveWaiters = slices.DeleteFunc(self.reserveWaiters, func(waiter *transferMemoryReserveWaiter) bool {
		waiter.asked = false
		return waiter.granted
	})
}

// Whether the waiter waits in an even share, and not in turn: a waiter in turn
// keeps its own place in line.
func (self *transferMemoryReserveWaiter) takesEvenShare() bool {
	return self.budget.evenShare && !self.inTurn
}

// The waiter of an even share that the running grant asks next: of those it has
// not asked, up to the next waiter in turn, the longest waiting one of the share
// that holds the least, and with a tie the longest waiting of all. Called on
// the admission root, with its admissionLock held, at the place of such a
// waiter, so there is one.
func (self *TransferMemoryBudget) nextEvenShareWaiterWithLock() *transferMemoryReserveWaiter {
	var next *transferMemoryReserveWaiter
	for _, waiter := range self.reserveWaiters {
		if waiter.asked {
			continue
		}
		if waiter.inTurn {
			break
		}
		if waiter.takesEvenShare() && (next == nil || waiter.budget.UsedByteCount() < next.budget.UsedByteCount()) {
			next = waiter
		}
	}
	return next
}

// tryMoveReservation transfers an already-owned claim inside one immutable
// budget tree. Common ancestors keep the same charge throughout the move:
// neither a transient double reservation nor a release/reacquire gap is safe
// when a receiver hands retained bytes to a downstream owner at a full root.
// The caller must exclusively own byteCount of self's existing reservation.
// Cross-root moves are deliberately unsupported; there is no shared atomic
// admission boundary for them.
func (self *TransferMemoryBudget) tryMoveReservation(target *TransferMemoryBudget, byteCount ByteCount) bool {
	return self.tryMoveReservationUnder(target, byteCount, false)
}

// As tryMoveReservation, for bytes going back to the budget a move took them
// from (receiveDeliveryReceipt.returnPacketCredit): the target's chain admits
// them up to its own totals, unscaled by a cut of the root
// (headRecoveryTotalByteCount). The move leaves the root's count as it is,
// and the bytes were the target's before, so a cut that came after the first
// move does not keep them from coming back.
func (self *TransferMemoryBudget) tryRestoreReservation(target *TransferMemoryBudget, byteCount ByteCount) bool {
	return self.tryMoveReservationUnder(target, byteCount, true)
}

func (self *TransferMemoryBudget) tryMoveReservationUnder(target *TransferMemoryBudget, byteCount ByteCount, restore bool) bool {
	if self == nil || target == nil || byteCount < 0 || self.admissionRoot() != target.admissionRoot() {
		return false
	}
	root := self.admissionRoot()
	root.admissionLock.Lock()
	contains := func(chain, member *TransferMemoryBudget) bool {
		for budget := chain; budget != nil; budget = budget.parent {
			if budget == member {
				return true
			}
		}
		return false
	}
	// Validate the complete move before changing any counter. A shrunken
	// common ancestor can retain its existing owner without admitting growth.
	for budget := self; budget != nil; budget = budget.parent {
		if budget.usedByteCount.Load() < byteCount {
			root.admissionLock.Unlock()
			return false
		}
	}
	for budget := target; budget != nil; budget = budget.parent {
		total := budget.liveTotalByteCount()
		if restore {
			total = budget.headRecoveryTotalByteCount()
		}
		if !contains(self, budget) && total-budget.usedByteCount.Load()-budget.quotaByteCount.Load() < byteCount {
			root.admissionLock.Unlock()
			return false
		}
	}
	for budget := self; budget != nil; budget = budget.parent {
		if !contains(target, budget) {
			budget.usedByteCount.Add(-byteCount)
			budget.releasedByteCount.Add(byteCount)
		}
	}
	for budget := target; budget != nil; budget = budget.parent {
		if !contains(self, budget) {
			budget.usedByteCount.Add(byteCount)
			budget.reservedByteCount.Add(byteCount)
		}
	}
	root.grantReserveWaitersWithLock()
	root.admissionLock.Unlock()
	if self != target && byteCount != 0 {
		self.notifyCapacityChanged()
	}
	return true
}

// CapacityNotify returns a channel closed the next time a release or resize
// may make admission possible. Capture it before TryReserve to avoid a lost
// wakeup.
func (self *TransferMemoryBudget) CapacityNotify() <-chan struct{} {
	self = self.admissionRoot()
	var candidate *transferMemoryBudgetNotify
	for {
		if notify := self.notify.Load(); notify != nil {
			return notify.channel
		}
		if candidate == nil {
			candidate = &transferMemoryBudgetNotify{
				channel: make(chan struct{}),
			}
		}
		if self.notify.CompareAndSwap(nil, candidate) {
			return candidate.channel
		}
	}
}

func (self *TransferMemoryBudget) notifyCapacityChanged() {
	// Sibling admission can be blocked only by a shared ancestor. Publishing
	// and waking on the root prevents a release in one child being lost to a
	// waiting owner in another, including across role/manager generations.
	self = self.admissionRoot()
	// Releases are on the packet path and normally have no waiter. Avoid a
	// read-modify-write on the shared notification cache line in that case.
	// A subscriber that publishes just after this load performs TryReserve
	// afterward, so it observes this release as available capacity; if another
	// reserver wins first, that reserver's eventual release closes the channel.
	if self.notify.Load() != nil {
		if notify := self.notify.Swap(nil); notify != nil {
			close(notify.channel)
		}
	}
	self.notifyEligibleCapacityWaiters()
}

func (self *TransferMemoryBudget) addCapacityWaiter(
	waiter *transferMemoryBudgetWaiter,
) {
	self = self.admissionRoot()
	self.capacityWaitStateLock.Lock()
	defer self.capacityWaitStateLock.Unlock()
	if waiter.registered {
		return
	}
	waiter.previousCapacityWaiter = self.capacityWaitTail
	waiter.nextCapacityWaiter = nil
	if self.capacityWaitTail == nil {
		self.capacityWaitHead = waiter
	} else {
		self.capacityWaitTail.nextCapacityWaiter = waiter
	}
	self.capacityWaitTail = waiter
	waiter.registered = true
	self.capacityWaiterCount.Add(1)
}

func (self *TransferMemoryBudget) removeCapacityWaiter(
	waiter *transferMemoryBudgetWaiter,
) {
	self = self.admissionRoot()
	self.capacityWaitStateLock.Lock()
	defer self.capacityWaitStateLock.Unlock()
	self.removeCapacityWaiterWithLock(waiter)
}

func (self *TransferMemoryBudget) removeCapacityWaiterWithLock(
	waiter *transferMemoryBudgetWaiter,
) {
	if !waiter.registered {
		return
	}
	if waiter.previousCapacityWaiter == nil {
		self.capacityWaitHead = waiter.nextCapacityWaiter
	} else {
		waiter.previousCapacityWaiter.nextCapacityWaiter =
			waiter.nextCapacityWaiter
	}
	if waiter.nextCapacityWaiter == nil {
		self.capacityWaitTail = waiter.previousCapacityWaiter
	} else {
		waiter.nextCapacityWaiter.previousCapacityWaiter =
			waiter.previousCapacityWaiter
	}
	waiter.previousCapacityWaiter = nil
	waiter.nextCapacityWaiter = nil
	waiter.registered = false
	self.capacityWaiterCount.Add(-1)
}

// notifyEligibleCapacityWaiters performs a bounded FIFO admission grant. It
// scans past a large ineligible request so a smaller request cannot starve,
// while subtracting each grant from a capacity snapshot prevents a release
// for one receive window from waking every speculative P2P setup.
func (self *TransferMemoryBudget) notifyEligibleCapacityWaiters() {
	if self.capacityWaiterCount.Load() == 0 {
		return
	}
	availableByteCount := self.Available()
	if availableByteCount <= 0 {
		return
	}

	self.capacityWaitStateLock.Lock()
	defer self.capacityWaitStateLock.Unlock()
	// Only the uncommon intrusive-waiter path needs this scratch map. Track
	// grants per ancestor as well as at the root so a broad root does not wake
	// every setup behind a single newly freed child receive window.
	granted := make(map[*TransferMemoryBudget]ByteCount)
	for waiter := self.capacityWaitHead; waiter != nil; {
		nextWaiter := waiter.nextCapacityWaiter
		eligible := waiter.requiredByteCount <= availableByteCount
		for budget := waiter.budget; eligible && budget != nil; budget = budget.parent {
			eligible = waiter.requiredByteCount <= max(0, budget.liveTotalByteCount()-budget.usedByteCount.Load()-budget.quotaByteCount.Load()-granted[budget])
		}
		if eligible {
			self.removeCapacityWaiterWithLock(waiter)
			select {
			case waiter.notify <- struct{}{}:
				availableByteCount -= waiter.requiredByteCount
				for budget := waiter.budget; budget != nil; budget = budget.parent {
					granted[budget] += waiter.requiredByteCount
				}
			default:
				// A pending token means this waiter already has a grant. Do
				// not charge it twice; continue looking for another waiter.
			}
		}
		waiter = nextWaiter
	}
}

// Counts returns the cumulative reserved/released byte counts.
// reserved-released equals the currently used bytes: it returns to zero when
// every borrowing queue is drained or cleared, so growth across a
// build/load/teardown cycle attributes a lost release.
func (self *TransferMemoryBudget) Counts() (reservedByteCount ByteCount, releasedByteCount ByteCount) {
	return self.reservedByteCount.Load(), self.releasedByteCount.Load()
}

// CountedCounts returns the cumulative byte counts small work counted in the
// budget and its descendants, and gave back (Count, Uncount), as Counts
// returns the admissions': counted-uncounted equals CountedByteCount.
func (self *TransferMemoryBudget) CountedCounts() (countedByteCount ByteCount, uncountedByteCount ByteCount) {
	return self.countedTotalByteCount.Load(), self.uncountedTotalByteCount.Load()
}

// TransferMemoryBudgetStats is one coherent exact-admission sample. Root
// counters already include descendants; never sum them with child counters.
type TransferMemoryBudgetStats struct {
	// A nonphysical permission already covered elsewhere in the same tree.
	QuotaByteCount    ByteCount
	TotalByteCount    ByteCount
	UsedByteCount     ByteCount
	ReservedByteCount ByteCount
	ReleasedByteCount ByteCount
	// What small work counts beside UsedByteCount (Count)
	CountedByteCount ByteCount
}

func (self *TransferMemoryBudget) Stats() TransferMemoryBudgetStats {
	root := self.admissionRoot()
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	return self.statsWithLock()
}

// StatsWithDescendants samples this budget followed by the requested
// descendants under one admission lock. The fixed-size SDK diagnostic call
// uses this to compare role groups without inventing overlap between samples.
// Every requested budget must belong to this admission tree.
func (self *TransferMemoryBudget) StatsWithDescendants(descendants ...*TransferMemoryBudget) []TransferMemoryBudgetStats {
	root := self.admissionRoot()
	for _, budget := range descendants {
		if budget == nil || budget.admissionRoot() != root {
			panic("TransferMemoryBudget.StatsWithDescendants: unrelated budget")
		}
	}
	stats := make([]TransferMemoryBudgetStats, 1+len(descendants))
	root.admissionLock.Lock()
	defer root.admissionLock.Unlock()
	stats[0] = self.statsWithLock()
	for i, budget := range descendants {
		stats[i+1] = budget.statsWithLock()
	}
	return stats
}

func (self *TransferMemoryBudget) statsWithLock() TransferMemoryBudgetStats {
	return TransferMemoryBudgetStats{
		TotalByteCount:    self.liveTotalByteCount(),
		UsedByteCount:     self.usedByteCount.Load(),
		QuotaByteCount:    self.quotaByteCount.Load(),
		ReservedByteCount: self.reservedByteCount.Load(),
		ReleasedByteCount: self.releasedByteCount.Load(),
		CountedByteCount:  ByteCount(self.countedByteCount.Load()),
	}
}

// The caller owns the root admission lock and publishes capacity after all
// related claim/promise changes form one complete transaction.
func (self *TransferMemoryBudget) releaseWithLock(byteCount ByteCount) {
	if byteCount < 0 {
		panic("negative physical memory release")
	}
	for budget := self; budget != nil; budget = budget.parent {
		if budget.usedByteCount.Add(-byteCount) < 0 {
			panic("physical memory released without ownership")
		}
		budget.releasedByteCount.Add(byteCount)
	}
}
