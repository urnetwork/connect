package connect

import (
	"context"
	"math"
	"math/bits"
	"slices"
	"sync"
	"time"
)

// platformTransportBudgetBytes keeps live claim sums exact even when they
// exceed the public signed byte range. Each claim is at most MaxInt64 and
// there are at most MaxInt distinct reservations, so two words also cover
// pending demand. Saturation is only for statistics, never admission or
// subtraction: releasing one huge claim must retain every other live claim.
type platformTransportBudgetBytes struct {
	low  uint64
	high uint64
}

// add combines exact, nonnegative capacity sums without signed wraparound.
func (self platformTransportBudgetBytes) add(other platformTransportBudgetBytes) platformTransportBudgetBytes {
	low, carry := bits.Add64(self.low, other.low, 0)
	return platformTransportBudgetBytes{low: low, high: self.high + other.high + carry}
}

// addByteCount adds a registered claim, whose byte count is nonnegative.
func (self platformTransportBudgetBytes) addByteCount(byteCount ByteCount) platformTransportBudgetBytes {
	return self.add(platformTransportBudgetBytes{low: uint64(byteCount)})
}

// subtractByteCount removes an included claim exactly. An underflow is an
// accounting invariant violation, not permission to discard surviving claims.
// It must never be applied to the saturated statistics projection.
func (self platformTransportBudgetBytes) subtractByteCount(byteCount ByteCount) platformTransportBudgetBytes {
	if byteCount < 0 || (self.high == 0 && self.low < uint64(byteCount)) {
		panic("platform transport budget byte accounting underflow")
	}
	low, borrow := bits.Sub64(self.low, uint64(byteCount), 0)
	return platformTransportBudgetBytes{low: low, high: self.high - borrow}
}

// subtractDeficit floors only a satisfied demand deficit at zero. Live and
// pending claims use exact subtraction so release conservation is checked.
func (self platformTransportBudgetBytes) subtractDeficit(byteCount ByteCount) platformTransportBudgetBytes {
	if self.fits(byteCount) {
		return platformTransportBudgetBytes{}
	}
	return self.subtractByteCount(byteCount)
}

// fits compares exact demand with a finite signed limit, including MaxInt64.
func (self platformTransportBudgetBytes) fits(byteCount ByteCount) bool {
	return 0 <= byteCount && self.high == 0 && self.low <= uint64(byteCount)
}

// statsByteCount preserves the public statistics type without a negative
// wrap. Admission and release continue to use the exact internal value.
func (self platformTransportBudgetBytes) statsByteCount() ByteCount {
	if !self.fits(math.MaxInt64) {
		return math.MaxInt64
	}
	return ByteCount(self.low)
}

// PlatformTransportBudget bounds the aggregate retained capacity of platform
// carriers and their logical carrier-graph slots. A slot can own multiple
// physical sockets, whose retained buffers are covered by byte claims. H1
// claims register before transport goroutines start and precede optional Auto
// H3 when both do not fit. Optional H3 leases are revocable: an explicit H3
// choice can reclaim one, and foreground client Auto H3 can reclaim a provider
// lease, so construction order cannot permanently pin outbound traffic to H1.
// A policy replacement with H1 on either side may also use one serialized
// temporary handoff per limit bounded to the H1 claim, preserving make-before-break
// without allowing two full H3 working sets to escape the aggregate limit.
type PlatformTransportBudget struct {
	mutex sync.Mutex
	// The hierarchy is immutable after construction. Every budget and every
	// reservation in it is guarded by root.mutex, so a claim either acquires
	// all its limits or none. Children share the root's change notification;
	// no forwarding goroutines or capacity held while waiting are needed.
	parent *PlatformTransportBudget
	root   *PlatformTransportBudget

	totalByteCount     ByteCount
	usedByteCount      platformTransportBudgetBytes
	maxTransportCount  int
	usedTransportCount int
	pendingH1ByteCount platformTransportBudgetBytes
	pendingH1SlotCount int
	notify             chan struct{}
	reservedByteCount  ByteCount
	releasedByteCount  ByteCount
	preemptedH3Count   uint64
	// activeHandoff is the only reservation allowed to exceed the ordinary
	// byte/carrier-slot ceiling while its paired carrier remains live. A handoff is
	// allowed only when one endpoint is H1, so the temporary overage is bounded
	// by the H1 claim: old H1 while moving to H3, or new H1 while moving from H3.
	// More than one replacement may wait, but admission serializes the overage.
	activeHandoff           *platformTransportBudgetReservation
	handoffAcquisitionCount uint64
	reservations            map[*platformTransportBudgetReservation]bool
	// how many of them are h1 claims that kept or waited for the room of an
	// extender's carrier, once or now (noteCarrierRoomLocked)
	carrierClaimCount int
	nextSequence      uint64
	// how often a transport proved that tcp works without an extender, and
	// whether no transport leaves its extender now, since a direct connection was
	// lost soon (platform_transport_budget_extender_move.go). The stop ends with
	// the timer, after a delay that is zero while no stop was needed since a
	// direct connection last held.
	directProofCount uint64
	movesStopped     bool
	moveStopTimer    *time.Timer
	moveStopDelay    time.Duration
	// numbers the h1 dials and the connections without an extender in their order. The
	// connections up to pastDirectSequence prove nothing: the direct dial of a move
	// failed that began after them (failMove).
	directSequence     uint64
	pastDirectSequence uint64
	// the platform answered an h1 dial that it had too many, and has taken none since
	rateLimited bool
	// the connection that proves it when no transport has the memory for one, and
	// from when on, and after which delay, the next one is made
	probe      *platformTransportBudgetProbe
	probeTime  time.Time
	probeDelay time.Duration
	// the claims waiting to be admitted with no goroutine of their own
	// (whenAdmitted), each given one pass at admission on every change. Kept
	// on the root, guarded by its mutex.
	admissionWaits map[*platformTransportBudgetAdmissionWait]bool
	// the waits are being passed, and a pass changed the claims
	admissionWaitsPassing bool
	admissionWaitsChanged bool
	// the claims of closed carriers that live on only to deliver what was
	// written before their close, each with what ends it early (setClosing).
	// Kept on the root, guarded by its mutex.
	closingClaims map[*platformTransportBudgetReservation]context.CancelFunc

	// the capacity its owner withholds from admission (SetWithheld): claims
	// the owner has decided not to spend, such as a provider's family
	// carriers while it does not provide. Admission sees the limits less
	// these; the configured limits and the live claims stay as they are.
	withheldByteCount      ByteCount
	withheldTransportCount int
}

type platformTransportBudgetClass uint8

const (
	platformTransportBudgetH1 platformTransportBudgetClass = iota + 1
	platformTransportBudgetH3Auto
	platformTransportBudgetH3Explicit
	platformTransportBudgetExtender

	// Keep the old internal name for tests and callers that mean optional H3.
	platformTransportBudgetH3 = platformTransportBudgetH3Auto
)

const (
	// Foreground is the default for outbound client windows. A larger value is
	// lower priority and may yield an optional Auto-H3 lease to a foreground
	// claimant when both cannot fit.
	PlatformTransportBudgetPriorityForeground = 0
	PlatformTransportBudgetPriorityBackground = 1
)

type platformTransportBudgetReservation struct {
	budget    *PlatformTransportBudget
	parent    *platformTransportBudgetReservation
	owner     *platformTransportBudgetReservation
	class     platformTransportBudgetClass
	byteCount ByteCount
	usesSlot  bool
	priority  int
	sequence  uint64

	// Lifecycle and preemption state are guarded by budget.root.mutex. Keeping one
	// lock lets admission inspect and revoke another reservation without a
	// reservation-to-budget / budget-to-reservation lock inversion.
	pending          bool
	acquired         bool
	closed           bool
	preempt          chan struct{}
	preemptRequested bool
	// A deferred claim is one its owner is not contending for right now: a
	// held transport's, or one whose transport carries on its h1 fallback
	// (transport_h3_budget_fallback.go). It can still be admitted, but it
	// takes no precedence over other claims while it waits, so a claim that
	// cannot be admitted does not hold back the claims that can.
	deferred bool
	// A policy replacement may pair with the claim it will replace when one side
	// is H1. The pair remains linked after admission until either transport
	// releases; that is the accounting proof that the temporary overage is
	// bounded by the H1 reservation rather than a second full H3 working set.
	handoffFrom *platformTransportBudgetReservation
	handoffTo   *platformTransportBudgetReservation

	// The room an h1 claim keeps, or waits for, for the extender carrier under
	// it, and how much of it the live carriers use
	// (platform_transport_budget_carrier_room.go).
	carrierByteCount     ByteCount
	carrierUsedByteCount ByteCount
	// it is one of the budget's carrierClaimCount
	countsCarrierRoom bool
	// the place of this h1 claim in the queue: its last turn, or its transport's
	// age
	roomSequence uint64
	// the transport of this h1 claim is connected
	connected bool
	// the owner of this h1 claim or Auto h3 lease is waiting for it, or asking
	// for it now. One that has not asked yet, as a held transport's, is behind
	// nobody and ahead of nobody.
	waiting bool
	// the transport of this h1 claim dials with it, or is about to, so its memory
	// goes to a connection or comes free soon. On the claim of owner.
	dialing bool
	// the h1 claim whose room this extender carrier's claim uses
	carrierOf *platformTransportBudgetReservation
	// The turns that h1 claims and h3 leases take
	// (platform_transport_budget_h3_lease.go), on the claim of owner: this h1
	// claim was given back, for a carrier of that size; its last dial failed, or
	// this h3 lease had its turn and is not connected; the lease's connected
	// modes; its turn follows the end of a connection; the count of its turns;
	// and the Auto h3 lease of this h1 claim's transport.
	givenBack            bool
	turnCarrierByteCount ByteCount
	turnOver             bool
	connectedModeCount   int
	reconnecting         bool
	leaseTurn            uint64
	transportLease       *platformTransportBudgetReservation
	transportH1Claim     *platformTransportBudgetReservation
	// this h1 claim waits in the queue for a carrier's room, and dials without one
	// when there is memory for that before it is the next, on the claim of owner
	acceptsDirect bool
	move          platformTransportBudgetExtenderMove
}

// PlatformTransportBudgetStats projects byte sums into the public signed
// range. Byte counters saturate at MaxInt64; live/pending accounting remains
// exact internally, so saturated cumulative counters are not a balance proof.
// TotalByteCount and MaxTransportCount are the configured limits; the withheld
// counts are what the owner keeps from admission beside them (SetWithheld).
type PlatformTransportBudgetStats struct {
	TotalByteCount         ByteCount
	UsedByteCount          ByteCount
	MaxTransportCount      int
	UsedTransportCount     int
	WithheldByteCount      ByteCount
	WithheldTransportCount int
	PendingH1ByteCount     ByteCount
	PendingH1Count         int
	// what the h1 claims keep free for extender carriers they do not have now:
	// no memory in use, but no other claim is admitted into it
	CarrierRoomByteCount        ByteCount
	ReservedByteCount           ByteCount
	ReleasedByteCount           ByteCount
	PreemptedH3Count            uint64
	PendingHandoffCount         int
	ActiveHandoffCount          int
	ActiveHandoffByteCount      ByteCount
	ActiveHandoffTransportCount int
	ActiveHandoffID             uint64
	ActiveHandoffFromClass      string
	ActiveHandoffToClass        string
	// H1 endpoint bytes, or the smaller endpoint when both carriers are H1.
	ActiveHandoffH1ByteCount ByteCount
	HandoffAcquisitionCount  uint64
}

// PlatformTransportBudgetHandoffStats identifies the live replacement pair,
// independently of which limit required its temporary loan. Owner is
// "device", "other_device", or "process", relative to the sampled budget.
type PlatformTransportBudgetHandoffStats struct {
	ID             uint64
	FromClass      string
	ToClass        string
	H1ByteCount    ByteCount
	ByteCount      ByteCount
	TransportCount int
	Owner          string
}

type PlatformTransportBudgetHierarchyStats struct {
	Budget        PlatformTransportBudgetStats
	Root          PlatformTransportBudgetStats
	BudgetHandoff PlatformTransportBudgetHandoffStats
	RootHandoff   PlatformTransportBudgetHandoffStats
	// Each level may lend to one pair independently. When two distinct loans
	// overlap, retain the other level's pair as provenance too, without adding
	// its overlap to this level's permitted overage. An ownerless root pair is
	// never projected into a device that does not own it.
	BudgetAdditionalHandoff PlatformTransportBudgetHandoffStats
	RootAdditionalHandoff   PlatformTransportBudgetHandoffStats
}

// NewPlatformTransportBudget creates a byte budget with an optional aggregate
// PlatformTransport count cap. maxTransportCount <= 0 disables the count cap.
func NewPlatformTransportBudget(
	totalByteCount ByteCount,
	maxTransportCount int,
) *PlatformTransportBudget {
	return newPlatformTransportBudget(totalByteCount, maxTransportCount, nil)
}

// newPlatformTransportBudget adds a local limit to an existing hierarchy.
// Parent claims retain the child's class, priority, and carrier-slot charge so
// direct process claims compete with device-owned carriers on equal terms.
func newPlatformTransportBudget(
	totalByteCount ByteCount,
	maxTransportCount int,
	parent *PlatformTransportBudget,
) *PlatformTransportBudget {
	budget := &PlatformTransportBudget{
		totalByteCount:    max(0, totalByteCount),
		maxTransportCount: max(0, maxTransportCount),
		reservations:      map[*platformTransportBudgetReservation]bool{},
		parent:            parent,
	}
	budget.root = budget
	if parent != nil {
		budget.root = parent.root
	} else {
		budget.notify = make(chan struct{})
		budget.admissionWaits = map[*platformTransportBudgetAdmissionWait]bool{}
		budget.closingClaims = map[*platformTransportBudgetReservation]context.CancelFunc{}
	}
	return budget
}

func (self *PlatformTransportBudget) Stats() PlatformTransportBudgetStats {
	if self == nil {
		return PlatformTransportBudgetStats{}
	}
	self.root.mutex.Lock()
	defer self.root.mutex.Unlock()
	return self.statsLocked()
}

// StatsWithRoot samples both limits and their pair provenance under one lock.
// A root-only loan owned by this device still reports the device's pair even
// when its local limit needed no loan; child-only loans likewise expose the
// same pair at the root without claiming the root borrowed capacity.
func (self *PlatformTransportBudget) StatsWithRoot() PlatformTransportBudgetHierarchyStats {
	if self == nil {
		return PlatformTransportBudgetHierarchyStats{}
	}
	self.root.mutex.Lock()
	defer self.root.mutex.Unlock()
	snapshot := PlatformTransportBudgetHierarchyStats{
		Budget: self.statsLocked(),
		Root:   self.root.statsLocked(),
	}
	rootPair, devicePair := self.root.activeHandoff, self.activeHandoff
	if rootPair == nil {
		rootPair = devicePair
	}
	if devicePair == nil && rootPair != nil && rootPair.ownedByLocked(self) {
		devicePair = rootPair
	}
	snapshot.BudgetHandoff = devicePair.handoffStatsLocked(self)
	snapshot.RootHandoff = rootPair.handoffStatsLocked(self)
	if rootPair != nil && devicePair != nil && rootPair.owner != devicePair.owner {
		snapshot.RootAdditionalHandoff = devicePair.handoffStatsLocked(self)
		if rootPair.ownedByLocked(self) {
			snapshot.BudgetAdditionalHandoff = rootPair.handoffStatsLocked(self)
		}
	}
	return snapshot
}

func (self *platformTransportBudgetReservation) ownedByLocked(budget *PlatformTransportBudget) bool {
	for owner := self.owner.budget; owner != nil; owner = owner.parent {
		if owner == budget {
			return true
		}
	}
	return false
}

func (self platformTransportBudgetClass) name() string {
	switch self {
	case platformTransportBudgetH1:
		return "h1"
	case platformTransportBudgetH3Auto:
		return "h3_auto"
	case platformTransportBudgetH3Explicit:
		return "h3_explicit"
	case platformTransportBudgetExtender:
		return "extender"
	default:
		return ""
	}
}

func (self *platformTransportBudgetReservation) handoffStatsLocked(
	budget *PlatformTransportBudget,
) PlatformTransportBudgetHandoffStats {
	if self == nil || self.handoffFrom == nil {
		return PlatformTransportBudgetHandoffStats{}
	}
	previous := self.handoffFrom
	rootClaim := self
	for rootClaim.parent != nil {
		rootClaim = rootClaim.parent
	}
	stats := PlatformTransportBudgetHandoffStats{
		ID:        rootClaim.sequence,
		FromClass: previous.class.name(),
		ToClass:   self.class.name(),
		ByteCount: min(previous.byteCount, self.byteCount),
		Owner:     "other_device",
	}
	if previous.class == platformTransportBudgetH1 {
		stats.H1ByteCount = previous.byteCount
	}
	if self.class == platformTransportBudgetH1 {
		stats.H1ByteCount = self.byteCount
		if previous.class == platformTransportBudgetH1 {
			stats.H1ByteCount = min(previous.byteCount, self.byteCount)
		}
	}
	if self.usesSlot && previous.usesSlot {
		stats.TransportCount = 1
	}
	if self.owner.budget == self.budget.root {
		stats.Owner = "process"
	} else if self.ownedByLocked(budget) {
		stats.Owner = "device"
	}
	return stats
}

func (self *PlatformTransportBudget) statsLocked() PlatformTransportBudgetStats {
	stats := PlatformTransportBudgetStats{
		TotalByteCount:          self.totalByteCount,
		UsedByteCount:           self.usedByteCount.statsByteCount(),
		MaxTransportCount:       self.maxTransportCount,
		UsedTransportCount:      self.usedTransportCount,
		WithheldByteCount:       self.withheldByteCount,
		WithheldTransportCount:  self.withheldTransportCount,
		PendingH1ByteCount:      self.pendingH1ByteCount.statsByteCount(),
		PendingH1Count:          self.pendingH1SlotCount,
		ReservedByteCount:       self.reservedByteCount,
		ReleasedByteCount:       self.releasedByteCount,
		PreemptedH3Count:        self.preemptedH3Count,
		HandoffAcquisitionCount: self.handoffAcquisitionCount,
	}
	for reservation := range self.reservations {
		if reservation.acquired {
			stats.CarrierRoomByteCount += reservation.carrierRoomLocked()
		}
		if reservation.handoffFrom != nil && reservation.pending && !reservation.closed {
			stats.PendingHandoffCount += 1
		}
	}
	if active := self.activeHandoff; active != nil && active.handoffFrom != nil {
		pair := active.handoffStatsLocked(self)
		stats.ActiveHandoffCount = 1
		stats.ActiveHandoffByteCount = pair.ByteCount
		stats.ActiveHandoffTransportCount = pair.TransportCount
		stats.ActiveHandoffID = pair.ID
		stats.ActiveHandoffFromClass = pair.FromClass
		stats.ActiveHandoffToClass = pair.ToClass
		stats.ActiveHandoffH1ByteCount = pair.H1ByteCount
	}
	return stats
}

// Withholds capacity of this limit from admission, in place of what it
// withheld before: claims are admitted against its bytes less byteCount and,
// when its carrier slots are capped, its slots less transportCount. Nothing is
// revoked: a withholding larger than what is free
// leaves the live claims as they are, and new claims wait until enough is
// released. Withholding less wakes the claims waiting for capacity.
// Nonpositive values withhold nothing.
func (self *PlatformTransportBudget) SetWithheld(byteCount ByteCount, transportCount int) {
	if self == nil {
		return
	}
	self.root.mutex.Lock()
	defer self.root.mutex.Unlock()
	byteCount = max(0, byteCount)
	transportCount = max(0, transportCount)
	if self.withheldByteCount == byteCount && self.withheldTransportCount == transportCount {
		return
	}
	self.withheldByteCount = byteCount
	self.withheldTransportCount = transportCount
	self.notifyChangedLocked()
}

// The bytes admission may fill: the total less what the owner withholds.
func (self *PlatformTransportBudget) admissionByteCountLocked() ByteCount {
	return max(0, self.totalByteCount-self.withheldByteCount)
}

// The carrier slots admission may fill, and whether the slots are capped at
// all: a cap less what the owner withholds, at least none.
func (self *PlatformTransportBudget) admissionTransportCountLocked() (int, bool) {
	if self.maxTransportCount <= 0 {
		return 0, false
	}
	return max(0, self.maxTransportCount-self.withheldTransportCount), true
}

func (self *PlatformTransportBudget) notifyChangedLocked() {
	close(self.root.notify)
	self.root.notify = make(chan struct{})
	self.root.passAdmissionWaitsLocked()
}

// Gives each claim waiting with no goroutine (whenAdmitted) one pass at
// admission after a change, as an Acquire the change wakes makes, and again
// while a pass admits a claim. Called on the root with its mutex held. A pass
// that admits a claim notifies the change, which the passing loop takes up
// rather than a nested one.
func (self *PlatformTransportBudget) passAdmissionWaitsLocked() {
	if self.admissionWaitsPassing {
		self.admissionWaitsChanged = true
		return
	}
	self.admissionWaitsPassing = true
	defer func() {
		self.admissionWaitsPassing = false
	}()
	for changed := 0 < len(self.admissionWaits); changed; {
		self.admissionWaitsChanged = false
		for wait := range self.admissionWaits {
			wait.passLocked()
		}
		changed = self.admissionWaitsChanged
	}
}

// CapacityNotify closes after any claim changes within this hierarchy. Read
// it before testing admission to avoid missing a release by a sibling device
// or by a process-owned carrier between the failed attempt and the wait.
func (self *PlatformTransportBudget) CapacityNotify() <-chan struct{} {
	if self == nil {
		return nil
	}
	self.root.mutex.Lock()
	defer self.root.mutex.Unlock()
	return self.root.notify
}

func (self *PlatformTransportBudget) register(
	class platformTransportBudgetClass,
	byteCount ByteCount,
	usesSlot bool,
) *platformTransportBudgetReservation {
	return self.registerWithPriority(
		class,
		byteCount,
		usesSlot,
		PlatformTransportBudgetPriorityForeground,
	)
}

func (self *PlatformTransportBudget) registerWithPriority(
	class platformTransportBudgetClass,
	byteCount ByteCount,
	usesSlot bool,
	priority int,
) *platformTransportBudgetReservation {
	return self.registerWithPriorityDeferred(class, byteCount, usesSlot, priority, false)
}

// registerWithPriorityDeferred registers a claim that starts deferred when
// its owner will not contend for it until its runner says so (SetDeferred).
// A transport registers its explicit h3 claim this way, so the claim of one
// that starts held, or that will carry on its h1 fallback, never takes
// precedence it does not use.
func (self *PlatformTransportBudget) registerWithPriorityDeferred(
	class platformTransportBudgetClass,
	byteCount ByteCount,
	usesSlot bool,
	priority int,
	deferred bool,
) *platformTransportBudgetReservation {
	if self == nil {
		return nil
	}
	self.root.mutex.Lock()
	defer self.root.mutex.Unlock()
	reservation := self.registerLocked(class, byteCount, usesSlot, priority, deferred, nil)
	self.notifyChangedLocked()
	return reservation
}

func (self *PlatformTransportBudget) registerLocked(
	class platformTransportBudgetClass,
	byteCount ByteCount,
	usesSlot bool,
	priority int,
	deferred bool,
	owner *platformTransportBudgetReservation,
) *platformTransportBudgetReservation {
	self.nextSequence += 1
	reservation := &platformTransportBudgetReservation{
		budget:    self,
		class:     class,
		byteCount: max(0, byteCount),
		usesSlot:  usesSlot,
		priority:  priority,
		sequence:  self.nextSequence,
		pending:   true,
		deferred:  deferred,

		roomSequence: self.nextSequence,
	}
	if owner == nil {
		owner = reservation
		owner.preempt = make(chan struct{})
	}
	reservation.owner = owner
	reservation.preempt = owner.preempt
	if self.parent != nil {
		reservation.parent = self.parent.registerLocked(class, byteCount, usesSlot, priority, deferred, owner)
	}
	self.reservations[reservation] = true
	if class == platformTransportBudgetH1 {
		self.pendingH1ByteCount = self.pendingH1ByteCount.addByteCount(reservation.byteCount)
		if usesSlot {
			self.pendingH1SlotCount += 1
		}
	}
	return reservation
}

func (self *platformTransportBudgetReservation) higherPriorityPendingH3Locked() *platformTransportBudgetReservation {
	var best *platformTransportBudgetReservation
	for candidate := range self.budget.reservations {
		// A deferred claim's owner is not contending for it, so reserving
		// its bytes would only hold back a claimant that can run.
		if candidate == self || candidate.closed || candidate.acquired || !candidate.pending ||
			candidate.deferred {
			continue
		}
		precedes := candidate.class == platformTransportBudgetH3Explicit &&
			self.class != platformTransportBudgetH3Explicit
		if candidate.class == platformTransportBudgetH3Auto &&
			self.class == platformTransportBudgetH3Auto &&
			candidate.priority < self.priority {
			precedes = true
		}
		if !precedes {
			continue
		}
		if best == nil || candidate.sequence < best.sequence {
			best = candidate
		}
	}
	return best
}

// pendingH1CapacityLocked returns only the pending H1 capacity that could fit
// alongside the already-counted transports. A slot-using H1 claim beyond the
// aggregate carrier-slot cap cannot acquire until one of those transports leaves, so
// reserving its bytes and slot against a slotless Auto-H3 claim creates a false
// dependency: H1 -> Auto policy migration fills the cap with the old and new
// H1 carriers, then H3 waits for a pending H1 that is itself unable to start.
//
// H1 still has precedence. Claims that can fit are reserved here, and any H1
// registered after Auto H3 acquires can revoke that optional H3 lease. When
// claim sizes differ, reserving the largest structurally admissible claims is
// conservative regardless of which Acquire goroutine wins the wake-up race.
func (self *platformTransportBudgetReservation) pendingH1CapacityLocked(
	baseTransportCount int,
) (byteCount platformTransportBudgetBytes, transportCount int) {
	budget := self.budget
	availableSlots := math.MaxInt
	if admissionTransportCount, capped := budget.admissionTransportCountLocked(); capped {
		availableSlots = max(0, admissionTransportCount-baseTransportCount)
	}
	// Of the claims that wait for a carrier's room only the first can be
	// admitted next, so only its capacity is preserved.
	first := budget.firstH1WaiterLocked()
	turnRoomCounted := false
	slotByteCounts := []ByteCount{}
	for candidate := range budget.reservations {
		if candidate.closed || candidate.acquired || !candidate.pending || candidate.deferred ||
			candidate.class != platformTransportBudgetH1 {
			continue
		}
		if 0 < candidate.carrierByteCount && candidate != first {
			continue
		}
		if self.class == platformTransportBudgetH3Auto && candidate.isTurnOverLocked() {
			// one h1 dial at a time (platform_transport_budget_h3_lease.go)
			if turnRoomCounted || first != nil && candidate != first || candidate.isTurnTakenLocked() {
				continue
			}
			turnRoomCounted = true
			if turnCarrierByteCount := max(candidate.carrierByteCount, candidate.owner.turnCarrierByteCount); candidate.canHaveRoomLocked(turnCarrierByteCount, platformTransportBudgetConnected{}) {
				// the turn after this one may need the carrier's room again
				byteCount = byteCount.addByteCount(turnCarrierByteCount - candidate.carrierByteCount)
			}
		}
		if !candidate.usesSlot {
			byteCount = byteCount.addByteCount(candidate.byteCount).addByteCount(candidate.carrierByteCount)
			continue
		}
		slotByteCounts = append(slotByteCounts, candidate.byteCount+candidate.carrierByteCount)
	}
	slices.SortFunc(slotByteCounts, func(a ByteCount, b ByteCount) int {
		if b < a {
			return -1
		}
		if a < b {
			return 1
		}
		return 0
	})
	transportCount = min(availableSlots, len(slotByteCounts))
	for _, pendingByteCount := range slotByteCounts[:transportCount] {
		byteCount = byteCount.addByteCount(pendingByteCount)
	}
	return
}

func (self *platformTransportBudgetReservation) requiredCapacityLocked() (
	byteCount platformTransportBudgetBytes,
	transportCount int,
) {
	budget := self.budget
	byteCount = budget.usedByteCount.addByteCount(self.byteCount).add(self.keptCarrierRoomLocked())
	transportCount = budget.usedTransportCount
	if self.usesSlot {
		transportCount += 1
	}
	if self.class == platformTransportBudgetH1 {
		byteCount = byteCount.addByteCount(self.carrierByteCount)
	}
	if self.class == platformTransportBudgetH3Auto ||
		self.class == platformTransportBudgetExtender && !self.hasCarrierRoomLocked() {
		// H1 claims are registered at construction, before any carrier goroutine
		// runs. Preserve the pending claims that can structurally fit alongside
		// this claim, so required H1 remains ahead of optional Auto H3 without
		// letting claims beyond the carrier-slot cap deadlock a slotless H3 migration.
		pendingH1ByteCount, pendingH1TransportCount :=
			self.pendingH1CapacityLocked(transportCount)
		byteCount = byteCount.add(pendingH1ByteCount)
		transportCount += pendingH1TransportCount
	}
	if self.hasCarrierRoomLocked() {
		// admitted with its transport's h1 claim
		return
	}
	if takeover := self.takeoverClaimLocked(); takeover != nil {
		byteCount = byteCount.addByteCount(takeover.byteCount)
		if takeover.usesSlot {
			transportCount += 1
		}
	}
	// Preserve one higher-priority H3 claimant. Reserving one, rather than the
	// sum of every window's identical claim, guarantees progress without
	// deadlocking the budget when only one H3 carrier can fit.
	if higher := self.higherPriorityPendingH3Locked(); higher != nil {
		byteCount = byteCount.addByteCount(higher.byteCount)
		if higher.usesSlot {
			transportCount += 1
		}
	}
	return
}

func (self *platformTransportBudgetReservation) capacityFitsLocked(
	byteCount platformTransportBudgetBytes,
	transportCount int,
) bool {
	budget := self.budget
	if !byteCount.fits(budget.admissionByteCountLocked()) || transportCount < 0 {
		return false
	}
	if admissionTransportCount, capped := budget.admissionTransportCountLocked(); capped && admissionTransportCount < transportCount {
		return false
	}
	return true
}

// handoffCapacityLocked returns the capacity required when this claim replaces
// its paired, already-acquired claim. One endpoint must be H1. Accounting
// continues to include the old carrier until it actually drains; only the
// admission decision discounts it, and activeHandoff ensures no second claim
// can do the same at the same time.
func (self *platformTransportBudgetReservation) handoffCapacityLocked() (
	byteCount platformTransportBudgetBytes,
	transportCount int,
	ok bool,
) {
	previous := self.handoffFrom
	budget := self.budget
	if previous == nil || previous.budget != budget || previous.closed ||
		!previous.acquired ||
		self.closed || self.acquired || !self.pending ||
		(self.class != platformTransportBudgetH1 &&
			previous.class != platformTransportBudgetH1) ||
		// the overage is bounded by an h1 claim, not by its carrier too
		0 < self.carrierByteCount ||
		(budget.activeHandoff != nil && budget.activeHandoff != self) {
		return platformTransportBudgetBytes{}, 0, false
	}

	byteCount, transportCount = self.requiredCapacityLocked()
	byteCount = byteCount.subtractByteCount(previous.byteCount)
	if previous.usesSlot {
		transportCount -= 1
	}
	return byteCount, transportCount, true
}

func (self *platformTransportBudgetReservation) admissionLocked() (
	canAcquire bool,
	usesHandoff bool,
) {
	byteCount, transportCount := self.requiredCapacityLocked()
	if self.capacityFitsLocked(byteCount, transportCount) && !self.isBehindLocked() {
		return true, false
	}
	byteCount, transportCount, ok := self.handoffCapacityLocked()
	return ok && self.capacityFitsLocked(byteCount, transportCount), ok
}

func (self *platformTransportBudgetReservation) canAcquireLocked() bool {
	canAcquire, _ := self.admissionLocked()
	return canAcquire
}

func (self *platformTransportBudgetReservation) canAcquireHierarchyLocked() bool {
	for claim := self; claim != nil; claim = claim.parent {
		if !claim.canAcquireLocked() {
			return false
		}
	}
	return true
}

// AllowHandoffFrom pairs two replacement reservations when at least one is H1.
// Multiple pairs may wait, but each limit lends to at most one pair at a time. This
// method never releases the old reservation; the migration owner closes it
// only after the replacement has authenticated and published its routes.
func (self *platformTransportBudgetReservation) AllowHandoffFrom(
	previous *platformTransportBudgetReservation,
) bool {
	if self == nil || previous == nil || self.budget == nil ||
		self.budget != previous.budget {
		return false
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()

	// Pair every level before publishing any of them. Root admission must be
	// able to discount exactly the same previous carrier as device admission.
	for next, old := self, previous; next != nil; next, old = next.parent, old.parent {
		if !next.canHandoffFromLocked(old) {
			return false
		}
	}
	for next, old := self, previous; next != nil; next, old = next.parent, old.parent {
		next.handoffFrom = old
		old.handoffTo = next
	}
	budget.notifyChangedLocked()
	return true
}

func (self *platformTransportBudgetReservation) canHandoffFromLocked(
	previous *platformTransportBudgetReservation,
) bool {
	if self.closed || self.acquired || !self.pending ||
		previous.closed || !previous.acquired ||
		(self.class != platformTransportBudgetH1 &&
			previous.class != platformTransportBudgetH1) {
		return false
	}
	if self.handoffFrom != nil && self.handoffFrom != previous {
		return false
	}
	if previous.handoffTo != nil && previous.handoffTo != self {
		return false
	}
	return true
}

func (self *platformTransportBudgetReservation) clearHandoffLocked() {
	budget := self.budget
	if previous := self.handoffFrom; previous != nil {
		if previous.handoffTo == self {
			previous.handoffTo = nil
		}
		self.handoffFrom = nil
	}
	if budget.activeHandoff == self {
		budget.activeHandoff = nil
	}
}

func (self *platformTransportBudgetReservation) clearHandoffToLocked() {
	budget := self.budget
	if replacement := self.handoffTo; replacement != nil {
		if replacement.handoffFrom == self {
			replacement.handoffFrom = nil
		}
		if budget.activeHandoff == replacement {
			budget.activeHandoff = nil
		}
		self.handoffTo = nil
	}
}

func (self *platformTransportBudgetReservation) canPreemptLocked(
	victim *platformTransportBudgetReservation,
) bool {
	if victim == self || victim.closed || !victim.acquired ||
		victim.class != platformTransportBudgetH3Auto || victim.preemptRequested {
		return false
	}
	switch self.class {
	case platformTransportBudgetH1:
		return self.canRevokeLeaseLocked(victim)
	case platformTransportBudgetH3Explicit:
		return true
	case platformTransportBudgetH3Auto:
		return self.priority < victim.priority
	default:
		return false
	}
}

// requestPreemptionLocked revokes only as many lower-precedence optional H3
// leases as can satisfy this claim's current byte/slot deficit. The lease
// owner tears down its H3 sockets before yielding the accounting reservation.
// It reports whether the revocations, with those already requested, cover
// the deficit at every level. requireSufficient revokes nothing unless they
// do, as a required H1 claim always does.
func (self *platformTransportBudgetReservation) requestPreemptionLocked(requireSufficient bool) bool {
	if self.isBehindLocked() {
		// what a revoked lease returns is the first h1 claim's
		return false
	}
	planned := map[*platformTransportBudgetReservation]bool{}
	allSufficient := true
	for claim := self; claim != nil; claim = claim.parent {
		victims, sufficient := claim.preemptionPlanLocked(planned)
		// A required H1 path must be possible at every level before tearing
		// down any optional carrier. Otherwise a resolvable child byte limit
		// could trigger preemption despite an unresolvable root carrier-slot cap,
		// or root pressure could revoke a sibling for a locally blocked H1.
		if !sufficient {
			allSufficient = false
			if self.class == platformTransportBudgetH1 || requireSufficient {
				return false
			}
		}
		for _, victim := range victims {
			planned[victim.owner] = true
		}
	}
	for victim := range planned {
		// Any level may revoke a lease, but its socket owner receives exactly
		// one signal. Mark every copy before closing the shared channel so a
		// second deficit cannot preempt the same carrier again.
		for claim := victim; claim != nil; claim = claim.parent {
			claim.preemptRequested = true
			claim.budget.preemptedH3Count += 1
		}
		close(victim.preempt)
	}
	return allSufficient
}

func (self *platformTransportBudgetReservation) preemptionPlanLocked(
	planned map[*platformTransportBudgetReservation]bool,
) ([]*platformTransportBudgetReservation, bool) {
	budget := self.budget
	requiredBytes, requiredTransports := self.requiredCapacityLocked()
	var discounted *platformTransportBudgetReservation
	if handoffBytes, handoffTransports, ok := self.handoffCapacityLocked(); ok {
		// Reclaim only the optional leases still needed after the paired previous
		// reservation is discounted. The previous carrier stays acquired until
		// the replacement connects.
		requiredBytes = handoffBytes
		requiredTransports = handoffTransports
		discounted = self.handoffFrom
	}
	byteDeficit := requiredBytes.subtractDeficit(budget.admissionByteCountLocked())
	transportDeficit := 0
	if admissionTransportCount, capped := budget.admissionTransportCountLocked(); capped {
		transportDeficit = max(0, requiredTransports-admissionTransportCount)
	}
	if byteDeficit.fits(0) && transportDeficit == 0 {
		return nil, true
	}

	victims := []*platformTransportBudgetReservation{}
	for candidate := range budget.reservations {
		// The paired old carrier has already been credited above. Counting its
		// teardown again could make an impossible H1 preemption plan look sufficient.
		if candidate == discounted {
			continue
		}
		if candidate.acquired && (candidate.preemptRequested || planned[candidate.owner]) {
			// A lower level or another waiter already requested this carrier's
			// teardown. Its still-live bytes remain charged, but the same
			// deficit must not revoke a second carrier while it drains.
			byteDeficit = byteDeficit.subtractDeficit(candidate.byteCount)
			if candidate.usesSlot {
				transportDeficit = max(0, transportDeficit-1)
			}
			continue
		}
		if self.canPreemptLocked(candidate) {
			victims = append(victims, candidate)
		}
	}
	slices.SortFunc(victims, func(a, b *platformTransportBudgetReservation) int {
		// Reclaim background Auto H3 before foreground Auto H3. For equal
		// priorities, reclaim the oldest lease first so the result is stable.
		if b.priority < a.priority {
			return -1
		}
		if a.priority < b.priority {
			return 1
		}
		if a.sequence < b.sequence {
			return -1
		}
		if b.sequence < a.sequence {
			return 1
		}
		return 0
	})
	selectedVictims := []*platformTransportBudgetReservation{}
	for _, victim := range victims {
		if byteDeficit.fits(0) && transportDeficit == 0 {
			break
		}
		// A slotless Auto-H3 lease cannot solve a slot-only deficit.
		if byteDeficit.fits(0) && (transportDeficit == 0 || !victim.usesSlot) {
			continue
		}
		selectedVictims = append(selectedVictims, victim)
		byteDeficit = byteDeficit.subtractDeficit(victim.byteCount)
		if victim.usesSlot {
			transportDeficit = max(0, transportDeficit-1)
		}
	}
	// H1 requires a sufficient plan at every level. H3 policy replacements
	// retain their existing ability to drain an optional H3 carrier while
	// waiting for a nonpreemptible H1 carrier slot to close.
	return selectedVictims, byteDeficit.fits(0) && transportDeficit == 0
}

func (self *platformTransportBudgetReservation) Acquire(ctx context.Context) bool {
	if self == nil {
		return true
	}
	self.SetDeferred(false)
	for {
		budget := self.budget
		budget.root.mutex.Lock()
		if ctx.Err() != nil {
			self.releaseHierarchyLocked()
			budget.root.mutex.Unlock()
			return false
		}
		if self.closed {
			budget.root.mutex.Unlock()
			return false
		}
		if self.acquired {
			budget.root.mutex.Unlock()
			return true
		}
		waitsNow := self.setWaitingLocked(true)
		if self.canAcquireHierarchyLocked() {
			for claim := self; claim != nil; claim = claim.parent {
				_, usesHandoff := claim.admissionLocked()
				claim.acquireLocked(usesHandoff)
			}
			budget.notifyChangedLocked()
			budget.root.mutex.Unlock()
			return true
		}
		self.requestPreemptionLocked(false)
		budget.root.endClosingClaimsLocked()
		if waitsNow {
			self.wakeMovesLocked()
		}
		notify := budget.root.notify
		budget.root.mutex.Unlock()

		select {
		case <-ctx.Done():
			self.Release()
			return false
		case <-notify:
		}
	}
}

// One claim's wait to be admitted (whenAdmitted). Guarded by the root's
// mutex.
type platformTransportBudgetAdmissionWait struct {
	reservation *platformTransportBudgetReservation
	ctx         context.Context
	then        func()
	finished    bool
	stopCtx     func() bool
}

// Calls then once the claim is admitted, or once it is closed or ctx has ended
// first; at once when that is already so. Meanwhile the claim waits with no
// goroutine: each change of the budget gives it one pass at admission, with
// the preemption requests a pass of Acquire makes, on the goroutine that
// changed the budget, and the end of ctx gives it one on a goroutine that
// ends with the pass. A carrier past the budget's claims starts its
// goroutines from then (NewPlatformTransportWithTargetMode), so it holds
// none while it waits.
//
// then runs once, with the budget's mutex held: it must not block or call
// the budget, as starting a goroutine does not. It does not release a claim
// whose ctx ended: its owner's Acquire, which returns at once after then,
// does, as it would have had it waited there.
func (self *platformTransportBudgetReservation) whenAdmitted(ctx context.Context, then func()) {
	if self == nil {
		then()
		return
	}
	wait := &platformTransportBudgetAdmissionWait{
		reservation: self,
		ctx:         ctx,
		then:        then,
	}
	root := self.budget.root
	root.mutex.Lock()
	defer root.mutex.Unlock()
	wait.stopCtx = context.AfterFunc(ctx, func() {
		root.mutex.Lock()
		defer root.mutex.Unlock()
		wait.passLocked()
	})
	wait.passLocked()
}

// One pass at admission, as one turn of Acquire's loop. A pass that finds the
// claim admitted, closed or ctx ended, or admits it, finishes the wait and
// calls then; otherwise the wait stays for the next change.
func (self *platformTransportBudgetAdmissionWait) passLocked() {
	if self.finished {
		return
	}
	reservation := self.reservation
	budget := reservation.budget
	root := budget.root
	admitted := false
	if self.ctx.Err() == nil && !reservation.closed && !reservation.acquired {
		waitsNow := reservation.setWaitingLocked(true)
		if !reservation.canAcquireHierarchyLocked() {
			reservation.requestPreemptionLocked(false)
			root.endClosingClaimsLocked()
			root.admissionWaits[self] = true
			if waitsNow {
				reservation.wakeMovesLocked()
			}
			return
		}
		for claim := reservation; claim != nil; claim = claim.parent {
			_, usesHandoff := claim.admissionLocked()
			claim.acquireLocked(usesHandoff)
		}
		admitted = true
	}
	self.finished = true
	delete(root.admissionWaits, self)
	self.stopCtx()
	self.then()
	if admitted {
		budget.notifyChangedLocked()
	}
}

// TryAcquire admits without waiting, preemption, or a handoff overdraft. An
// extender dial already has an inner carrier reservation, so waiting for more
// capacity here could wait on that same caller forever. A failed attempt is
// left registered until its owner releases it.
func (self *platformTransportBudgetReservation) TryAcquire() bool {
	return self.tryAcquire(false)
}

func (self *platformTransportBudgetReservation) tryAcquire(leaveH1Capacity bool) bool {
	if self == nil {
		return true
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed {
		return false
	}
	if self.acquired {
		return true
	}
	for claim := self; claim != nil; claim = claim.parent {
		byteCount, transportCount := claim.requiredCapacityLocked()
		if leaveH1Capacity {
			// A socket prepared before mint completion cannot take the last
			// ordinary H1 slot or run ahead of an already pending H1.
			if 1 < claim.budget.pendingH1SlotCount {
				return false
			}
			byteCount = byteCount.addByteCount(claim.byteCount)
			transportCount++
		}
		if !claim.capacityFitsLocked(byteCount, transportCount) || claim.isBehindLocked() {
			budget.root.endClosingClaimsLocked()
			return false
		}
	}
	for claim := self; claim != nil; claim = claim.parent {
		claim.acquireLocked(false)
	}
	budget.notifyChangedLocked()
	return true
}

// setClosing marks an acquired claim whose carrier has been closed and lives on
// only to deliver what was written before the close. The claim stays charged,
// since the carrier still holds its memory, but it holds nobody up: the first
// claim refused for capacity calls finish, which must not block or call the
// budget, and the carrier's owner then releases it. Release ends the mark.
func (self *platformTransportBudgetReservation) setClosing(finish context.CancelFunc) {
	if self == nil {
		return
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed {
		return
	}
	// the transport's next carrier has the room this one leaves
	self.leaveCarrierRoomLocked()
	budget.root.closingClaims[self] = finish
	// a claim that is already waiting asks again, and ends this one
	budget.notifyChangedLocked()
}

// Ends every closing claim. Called on the root with its mutex held, by a claim
// refused for capacity.
func (self *PlatformTransportBudget) endClosingClaimsLocked() {
	for _, finish := range self.closingClaims {
		finish()
	}
}

// tryAcquireAfterClosing is TryAcquire, except that it waits for the closing
// claims its refusal ends (setClosing). Those wait for nothing but this host,
// so unlike any other capacity they cannot be waiting on the caller.
func (self *platformTransportBudgetReservation) tryAcquireAfterClosing(ctx context.Context) bool {
	if self == nil {
		return true
	}
	root := self.budget.root
	for {
		// before the attempt, so that a release after it wakes this
		notify := self.budget.CapacityNotify()
		if self.TryAcquire() {
			return true
		}
		closing := func() bool {
			root.mutex.Lock()
			defer root.mutex.Unlock()
			return 0 < len(root.closingClaims) || notify != root.notify
		}()
		if !closing {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-notify:
		}
	}
}

// TryAcquireOrPreempt is one pass of Acquire that never waits: it admits the
// claim when it fits, and otherwise requests the preemption of optional
// Auto-H3 leases as Acquire does. It returns whether the claim is acquired,
// whether the revocations requested, with those already under way, cover its
// deficit at every level, and the change notification read under the same
// lock as the decision, so a caller that waits on it misses no release. A
// failed pass changes no claim's capacity and notifies nobody unless it
// defers the claim, so an owner may retry on each notification without
// waking itself; revoked leases notify once they yield.
//
// fallback is an owner that carries its client on a fallback meanwhile. Its
// pass revokes nothing unless that alone admits the claim, and the claim is
// then deferred: it takes no precedence while preemption cannot admit it,
// but keeps it while a sufficient preemption runs, so the capacity a revoked
// lease returns is the claim's own. A deferred claim that preempted would
// let the lease take back what it yielded, and preempt it again, forever.
func (self *platformTransportBudgetReservation) TryAcquireOrPreempt(fallback bool) (
	acquired bool,
	preempting bool,
	notify <-chan struct{},
) {
	if self == nil {
		return true, false, nil
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed {
		return false, false, budget.root.notify
	}
	if self.acquired {
		return true, false, budget.root.notify
	}
	waitsNow := self.setWaitingLocked(true)
	self.chooseRoomLocked()
	if self.canAcquireHierarchyLocked() {
		for claim := self; claim != nil; claim = claim.parent {
			_, usesHandoff := claim.admissionLocked()
			claim.acquireLocked(usesHandoff)
		}
		budget.notifyChangedLocked()
		return true, false, budget.root.notify
	}
	preempting = self.requestPreemptionLocked(fallback)
	budget.root.endClosingClaimsLocked()
	if deferred := fallback && !preempting; self.deferred != deferred {
		for claim := self; claim != nil; claim = claim.parent {
			claim.deferred = deferred
		}
		// a claim that stops taking precedence can let another be admitted;
		// one that resumes it admits nobody new
		if deferred {
			budget.notifyChangedLocked()
		}
	}
	if waitsNow {
		self.wakeMovesLocked()
	}
	return false, preempting, budget.root.notify
}

// SetDeferred marks a pending claim as one its owner is or is not contending
// for (see the deferred field). It leaves this claim's own admission as it
// was, and notifies the hierarchy only when the mark changes, since a claim
// that stops taking precedence can let another be admitted.
func (self *platformTransportBudgetReservation) SetDeferred(deferred bool) {
	if self == nil {
		return
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed || self.deferred == deferred {
		return
	}
	for claim := self; claim != nil; claim = claim.parent {
		claim.deferred = deferred
	}
	budget.notifyChangedLocked()
}

// IsAcquired reports whether the claim currently holds its capacity.
func (self *platformTransportBudgetReservation) IsAcquired() bool {
	if self == nil {
		return false
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	return self.acquired && !self.closed
}

func (self *platformTransportBudgetReservation) acquireLocked(usesHandoff bool) {
	budget := self.budget
	if self.class == platformTransportBudgetH1 && self.pending {
		budget.pendingH1ByteCount = budget.pendingH1ByteCount.subtractByteCount(self.byteCount)
		if self.usesSlot {
			budget.pendingH1SlotCount -= 1
		}
	}
	if self.class == platformTransportBudgetH1 && self == budget.nextInQueueLocked() {
		self.takeTurnLocked()
	}
	self.pending = false
	self.waiting = false
	self.acquired = true
	self.acceptsDirect = false
	if usesHandoff {
		budget.activeHandoff = self
		budget.handoffAcquisitionCount += 1
	} else {
		self.clearHandoffLocked()
	}
	if self.carrierOf != nil {
		self.carrierOf.carrierUsedByteCount += self.byteCount
	}
	if self.class == platformTransportBudgetH3Auto {
		self.startLeaseTurnLocked()
	}
	budget.usedByteCount = budget.usedByteCount.addByteCount(self.byteCount)
	budget.reservedByteCount += min(self.byteCount, math.MaxInt64-budget.reservedByteCount)
	if self.usesSlot {
		budget.usedTransportCount += 1
	}
	if self.class == platformTransportBudgetH1 && self == self.owner {
		// the runner starts with the first claim, and dials unless it is held (park)
		self.setDialingLocked(true)
	}
}

// IsWaiting reports whether this live claim is currently prevented from
// acquiring by the aggregate budget. It is a point-in-time migration hint,
// not a platform capability signal; callers that need stable eligibility use
// PlatformTransportAutoEligibility instead.
func (self *platformTransportBudgetReservation) IsWaiting() bool {
	if self == nil {
		return false
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed || self.acquired || !self.pending {
		return false
	}
	return !self.canAcquireHierarchyLocked()
}

// PreemptNotify closes when a higher-precedence claim needs this acquired,
// optional Auto-H3 lease. The owner must stop its H3 sockets, then call Yield.
func (self *platformTransportBudgetReservation) PreemptNotify() <-chan struct{} {
	if self == nil {
		return nil
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	return self.preempt
}

// Yield returns an acquired optional H3 lease, or the H1 claim of a transport
// without an H1 connection, to pending state without closing the reservation. It can
// reacquire automatically after higher-precedence demand leaves. The socket owner
// calls this only after its runners of the class stop.
func (self *platformTransportBudgetReservation) Yield() bool {
	if self == nil {
		return false
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	if self.closed || !self.acquired || self.class != platformTransportBudgetH3Auto && self.class != platformTransportBudgetH1 {
		return false
	}
	// Yield can occur while this optional Auto-H3 reservation is either side
	// of a policy handoff. Returning its capacity must also return the loan;
	// otherwise activeHandoff could remain pinned to a no-longer-acquired pair.
	preempt := make(chan struct{})
	for claim := self; claim != nil; claim = claim.parent {
		claim.clearHandoffToLocked()
		claim.clearHandoffLocked()
		claim.budget.usedByteCount = claim.budget.usedByteCount.subtractByteCount(claim.byteCount)
		claim.budget.releasedByteCount += min(claim.byteCount, math.MaxInt64-claim.budget.releasedByteCount)
		if claim.usesSlot {
			claim.budget.usedTransportCount -= 1
		}
		if claim.class == platformTransportBudgetH1 {
			claim.budget.pendingH1ByteCount = claim.budget.pendingH1ByteCount.addByteCount(claim.byteCount)
			if claim.usesSlot {
				claim.budget.pendingH1SlotCount += 1
			}
		}
		claim.acquired = false
		claim.pending = true
		claim.preemptRequested = false
		claim.preempt = preempt
	}
	budget.notifyChangedLocked()
	return true
}

// Release is idempotent and also unregisters a pending H1 priority claim.
func (self *platformTransportBudgetReservation) Release() {
	if self == nil {
		return
	}
	budget := self.budget
	budget.root.mutex.Lock()
	defer budget.root.mutex.Unlock()
	self.releaseHierarchyLocked()
}

func (self *platformTransportBudgetReservation) releaseHierarchyLocked() {
	if self.closed {
		return
	}
	self.leaveCarrierRoomLocked()
	for claim := self; claim != nil; claim = claim.parent {
		claim.releaseLocked()
	}
	self.budget.notifyChangedLocked()
}

func (self *platformTransportBudgetReservation) releaseLocked() {
	if self.closed {
		return
	}
	self.closed = true
	budget := self.budget
	// This reservation may be either the replacement or the old carrier.
	// Releasing either endpoint resolves the loan before waking another waiter.
	self.clearHandoffToLocked()
	self.clearHandoffLocked()
	if self.class == platformTransportBudgetH1 && self.pending {
		budget.pendingH1ByteCount = budget.pendingH1ByteCount.subtractByteCount(self.byteCount)
		if self.usesSlot {
			budget.pendingH1SlotCount -= 1
		}
	}
	if self.acquired {
		budget.usedByteCount = budget.usedByteCount.subtractByteCount(self.byteCount)
		budget.releasedByteCount += min(self.byteCount, math.MaxInt64-budget.releasedByteCount)
		if self.usesSlot {
			budget.usedTransportCount -= 1
		}
	}
	self.pending = false
	self.waiting = false
	self.acquired = false
	if self.countsCarrierRoom {
		budget.carrierClaimCount -= 1
	}
	delete(budget.reservations, self)
	delete(budget.root.closingClaims, self)
	if len(budget.reservations) == 0 {
		// no timer outlives the transports
		budget.clearMoveStopLocked()
	}
}
