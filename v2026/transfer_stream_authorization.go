// Stream authority remains fail-closed until one bounded, owned clock attempt
// establishes a conservative anchor; pending grants preserve exact identities.
package connect

import (
	"bytes"
	"container/heap"
	"context"
	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
	"sync"
	"time"
)

const MaxStreamAuthorizationLease = 90 * time.Second

// Fleet release requires server clock spread below this bound. Starting the
// anchor at the request's send time makes arbitrary response/network delay
// conservative. Client wall clock is never used in lease conversion.
const StreamAuthorizationClockMargin = 30 * time.Second

// Retain the generation through the platform binding and its final in-flight grant.
const streamAuthorizationRetention = 8*time.Hour + MaxStreamAuthorizationLease + StreamAuthorizationClockMargin

// Match the ordinary API request budget, including an unproven route's hello.
// Acquisition does not extend the grant's absolute deadline or start retries.
const streamAuthorizationClockTimeout = 15 * time.Second

type streamAuthorizationRecord struct {
	id          Id
	generation  Id
	deadline    time.Time
	retainUntil time.Time
	retired     bool
	// one past the record's index in its state's expiries; zero while the
	// record is in none, as a retired record always is
	expiryIndex int
}

// The live records by deadline, earliest first (container/heap). Each record
// keeps its index current.
type streamAuthorizationExpiries []*streamAuthorizationRecord

func (self streamAuthorizationExpiries) Len() int {
	return len(self)
}

func (self streamAuthorizationExpiries) Less(i int, j int) bool {
	return self[i].deadline.Before(self[j].deadline)
}

func (self streamAuthorizationExpiries) Swap(i int, j int) {
	self[i], self[j] = self[j], self[i]
	self[i].expiryIndex = i + 1
	self[j].expiryIndex = j + 1
}

func (self *streamAuthorizationExpiries) Push(x any) {
	record := x.(*streamAuthorizationRecord)
	record.expiryIndex = len(*self) + 1
	*self = append(*self, record)
}

func (self *streamAuthorizationExpiries) Pop() any {
	old := *self
	n := len(old)
	record := old[n-1]
	old[n-1] = nil
	*self = old[:n-1]
	record.expiryIndex = 0
	return record
}

// Every live record's lease ends on one timer per manager, armed for the
// earliest deadline (expiries). Its fire retires every record due by then and
// re-arms for the next, so records whose leases end together retire on one
// fire, and the timer is moved only when the earliest deadline changes.
type streamAuthorizationState struct {
	sync.Mutex
	records map[Id]*streamAuthorizationRecord
	// the live records' deadlines, and the one timer armed for the earliest,
	// released at the close: its function reaches the manager and its client
	expiries    streamAuthorizationExpiries
	expiryTimer *releasableTimer
	// the deadline expiryTimer is armed for; zero while it is not armed
	expiryArmedDeadline time.Time
	// the record and pending caps (StreamManagerSettings)
	recordLimit  int
	pendingLimit int
	clockServer  int64
	clockLocal   time.Time
	clockPending bool
	clockCancel  context.CancelFunc
	clockWorkers *lifecycleAdmission
	// Instance-private barriers expose result commit and replay ordering only.
	beforeClockPublishForTest func()
	beforeClockReplayForTest  func()
	afterClockRequestForTest  func()
	pending                   map[Id]*protocol.StreamOpen
	closed                    bool
	now                       func() time.Time
	// the ledger the records and the pending grants are counted in
	// (StreamManagerSettings.MemoryBudget), and what they count there now
	memoryBudget     *TransferMemoryBudget
	countedByteCount ByteCount
}

// A nonpositive cap in settings takes the unscaled default.
func newStreamAuthorizationState(settings *StreamManagerSettings) *streamAuthorizationState {
	defaults := DefaultStreamManagerSettings()
	limit := func(count int, defaultCount int) int {
		if count <= 0 {
			return defaultCount
		}
		return count
	}
	return &streamAuthorizationState{
		records:      map[Id]*streamAuthorizationRecord{},
		recordLimit:  limit(settings.MaxStreamAuthorizationRecordCount, defaults.MaxStreamAuthorizationRecordCount),
		pendingLimit: limit(settings.MaxPendingStreamAuthorizationCount, defaults.MaxPendingStreamAuthorizationCount),
		pending:      map[Id]*protocol.StreamOpen{},
		clockWorkers: newLifecycleAdmission(),
		now:          time.Now,
		memoryBudget: settings.MemoryBudget,
	}
}

// What a record holds while the manager keeps it, measured
// (TestStreamAuthorizationLedgerCountsWhatTheRecordsHold): the record, its
// entry in the records map and its place in the expiries, 163 bytes a record
// of 2,048 live leases, and a margin.
const streamAuthorizationRecordMemoryByteCount = ByteCount(176)

// What a pending grant holds, measured as a record is: its copy of the
// StreamOpen and its entry in the pending map, 281 bytes a grant of 2,048,
// and a margin.
const streamAuthorizationPendingMemoryByteCount = ByteCount(304)

// Counts what the records and the pending grants hold in the manager's ledger
// (StreamManagerSettings.MemoryBudget), never refused; nothing once the
// manager has closed, when they go with its client. Each change to the
// records or the pending grants recounts before it gives up the state's lock.
func (self *streamAuthorizationState) recountWithLock() {
	if self.memoryBudget == nil {
		return
	}
	byteCount := ByteCount(0)
	if !self.closed {
		byteCount = ByteCount(len(self.records))*streamAuthorizationRecordMemoryByteCount +
			ByteCount(len(self.pending))*streamAuthorizationPendingMemoryByteCount
	}
	if self.countedByteCount < byteCount {
		self.memoryBudget.Count(byteCount - self.countedByteCount)
	} else if byteCount < self.countedByteCount {
		self.memoryBudget.Uncount(self.countedByteCount - byteCount)
	}
	self.countedByteCount = byteCount
}

func (self *StreamManager) closeAuthorizations() {
	state := self.authorization
	state.Lock()
	defer state.Unlock()
	defer state.recountWithLock()
	state.closed = true
	if state.clockCancel != nil {
		state.clockCancel()
	}
	state.clockWorkers.close()
	for _, record := range state.records {
		record.retired = true
		record.expiryIndex = 0
	}
	clear(state.expiries)
	state.expiries = nil
	if state.expiryTimer != nil {
		state.expiryTimer.Release()
	}
	state.expiryArmedDeadline = time.Time{}
	state.pending = map[Id]*protocol.StreamOpen{}
}

// Caller owns state lock through OpenStream/CloseStream. A timer cannot close a
// generation before OpenStream queues it and then let a late open resurrect it.
func (self *StreamManager) authorizeStreamOpen(open *protocol.StreamOpen, run func() error) error {
	state := self.authorization
	state.Lock()
	defer state.Unlock()
	defer state.recountWithLock()
	if state.closed || self.ctx.Err() != nil {
		return nil
	}
	id, err := IdFromBytes(open.StreamId)
	if err != nil {
		return err
	}
	now := state.now()
	for key, record := range state.records {
		if now.Before(record.retainUntil) {
			continue
		}
		if !record.retired {
			if now.Before(record.deadline) {
				continue
			}
			// The expiry callback may still be waiting for this lock.
			self.retireKnownStreamWithLock(key, record)
		}
		delete(state.records, key)
	}
	previous := state.records[id]
	if len(open.AuthorizationGeneration) == 0 {
		if previous != nil || !self.streamAuthorizationActiveWithLock(id) {
			return nil
		}
		return run()
	}
	generation, err := IdFromBytes(open.AuthorizationGeneration)
	if err != nil {
		return err
	}
	if previous != nil && (previous.retired || previous.generation != generation) {
		return nil
	}
	if open.AuthorizationLeaseMillis == 0 || open.AuthorizationLeaseMillis > uint32(MaxStreamAuthorizationLease/time.Millisecond) {
		return nil
	}
	pending := state.pending[id]
	// A stream binding is immutable on the server. Apply the same generation
	// fence before a grant can occupy or replace the pre-clock slot.
	if pending != nil && !bytes.Equal(pending.AuthorizationGeneration, open.AuthorizationGeneration) {
		return nil
	}
	if state.clockLocal.IsZero() {
		// Same-generation refresh remains admissible at capacity; a delayed
		// older grant must not replace a later absolute authorization deadline.
		canRetain := pending != nil || (len(state.pending) < state.pendingLimit && len(state.records)+len(state.pending) < state.recordLimit)
		if canRetain && (pending == nil || pending.AuthorizationDeadlineUnixMillis <= open.AuthorizationDeadlineUnixMillis) {
			state.pending[id] = proto.Clone(open).(*protocol.StreamOpen)
		}
		// A fresh control can retry retained work even when its own new slot
		// is refused. There is no timer or internal retry owner.
		if len(state.pending) > 0 && !state.clockPending && state.clockWorkers.start() {
			state.clockPending = true
			go func() {
				defer state.clockWorkers.finish()
				self.requestAuthorizationClock()
			}()
		}
		return nil
	}
	// An expired straggler cannot consume a fresher pending reservation.
	if pending != nil && open.AuthorizationDeadlineUnixMillis < pending.AuthorizationDeadlineUnixMillis {
		return nil
	}
	// Keep pending visible until this lock owns admission, so reset/revoke
	// can retire it even after a clock result has selected it for replay.
	delete(state.pending, id)
	// Wire absolute deadline is converted relative to a monotonic request-start
	// anchor. A queued/replayed control frame cannot restart a 90-second timer.
	deadline := state.clockLocal.Add(time.Duration(open.AuthorizationDeadlineUnixMillis-state.clockServer)*time.Millisecond - StreamAuthorizationClockMargin)
	maxDeadline := now.Add(time.Duration(open.AuthorizationLeaseMillis) * time.Millisecond)
	if maxDeadline.Before(deadline) {
		deadline = maxDeadline
	}
	if !now.Before(deadline) {
		// Expiry consumes the reserved slot as retirement, not free capacity.
		// A later close must not lose this known binding when the table fills.
		if pending != nil && previous == nil {
			state.records[id] = &streamAuthorizationRecord{id: id, generation: generation, retired: true, retainUntil: now.Add(streamAuthorizationRetention)}
		}
		return nil
	}
	if previous == nil {
		if len(state.records)+len(state.pending) >= state.recordLimit {
			return nil
		}
		previous = &streamAuthorizationRecord{id: id, generation: generation, retainUntil: now.Add(streamAuthorizationRetention)}
		state.records[id] = previous
	} else if !now.Before(previous.deadline) {
		self.retireKnownStreamWithLock(id, previous)
		return nil
	}
	if deadline.After(previous.deadline) {
		previous.deadline = deadline
		previous.retainUntil = now.Add(streamAuthorizationRetention)
	}
	self.scheduleStreamAuthorizationExpiryWithLock(previous, now)
	return run()
}

// Places a live record's deadline among the expiries and arms the timer for
// the earliest. A record already queued moves to its new place.
func (self *StreamManager) scheduleStreamAuthorizationExpiryWithLock(record *streamAuthorizationRecord, now time.Time) {
	state := self.authorization
	if record.expiryIndex == 0 {
		heap.Push(&state.expiries, record)
	} else {
		heap.Fix(&state.expiries, record.expiryIndex-1)
	}
	self.armStreamAuthorizationExpiryWithLock(now)
}

// Arms the one timer for the earliest live deadline, or stops it when no
// record is live. The timer moves only when that deadline changed.
func (self *StreamManager) armStreamAuthorizationExpiryWithLock(now time.Time) {
	state := self.authorization
	if len(state.expiries) == 0 {
		// unconditionally: a fire clears the armed deadline, and the timer can
		// have been re-armed while that fire waited for the lock
		if state.expiryTimer != nil {
			state.expiryTimer.Stop()
		}
		state.expiryArmedDeadline = time.Time{}
		return
	}
	deadline := state.expiries[0].deadline
	if deadline.Equal(state.expiryArmedDeadline) {
		return
	}
	state.expiryArmedDeadline = deadline
	if state.expiryTimer == nil {
		state.expiryTimer = newReleasableTimer(deadline.Sub(now), self.expireDueStreamAuthorizations)
	} else {
		state.expiryTimer.Reset(deadline.Sub(now))
	}
}

// The expiry timer's fire: retires every live record whose deadline has
// passed, earliest first, then re-arms for the next.
func (self *StreamManager) expireDueStreamAuthorizations() {
	state := self.authorization
	state.Lock()
	defer state.Unlock()
	defer state.recountWithLock()
	// this fire took the armed deadline, whatever re-armed it meanwhile
	state.expiryArmedDeadline = time.Time{}
	if state.closed {
		return
	}
	now := state.now()
	for 0 < len(state.expiries) && !now.Before(state.expiries[0].deadline) {
		record := heap.Pop(&state.expiries).(*streamAuthorizationRecord)
		self.retireKnownStreamWithLock(record.id, record)
	}
	self.armStreamAuthorizationExpiryWithLock(now)
}

// Takes a retired record's deadline out of the expiries, re-arming the timer
// when it was the earliest.
func (self *StreamManager) unscheduleStreamAuthorizationExpiryWithLock(record *streamAuthorizationRecord) {
	state := self.authorization
	if record.expiryIndex == 0 {
		return
	}
	heap.Remove(&state.expiries, record.expiryIndex-1)
	self.armStreamAuthorizationExpiryWithLock(state.now())
}

// End the exact live owner before its retention index can be collected.
func (self *StreamManager) retireKnownStreamWithLock(id Id, record *streamAuthorizationRecord) {
	record.retired = true
	self.unscheduleStreamAuthorizationExpiryWithLock(record)
	delete(self.authorization.pending, id)
	self.forgetRejectedStreamOpen(id)
	self.streamBuffer.CloseStream(id)
}
func (self *StreamManager) retireStreamAuthorization(id Id, generation []byte) {
	state := self.authorization
	state.Lock()
	defer state.Unlock()
	defer state.recountWithLock()
	record := state.records[id]
	pending := state.pending[id]
	if record == nil && pending != nil {
		if len(generation) > 0 && !bytes.Equal(pending.AuthorizationGeneration, generation) {
			return
		}
		generation = pending.AuthorizationGeneration
	}
	if record != nil {
		if len(generation) > 0 && !bytes.Equal(record.generation.Bytes(), generation) {
			return
		}
		self.retireKnownStreamWithLock(id, record)
		return
	} else if gen, err := IdFromBytes(generation); err == nil && (pending != nil || len(state.records)+len(state.pending) < state.recordLimit) {
		state.records[id] = &streamAuthorizationRecord{id: id, generation: gen, retired: true, retainUntil: state.now().Add(streamAuthorizationRetention)}
	}
	delete(state.pending, id)
	self.forgetRejectedStreamOpen(id)
	self.streamBuffer.CloseStream(id)
}
func (self *StreamManager) streamAuthorizationActive(id Id) bool {
	state := self.authorization
	state.Lock()
	defer state.Unlock()
	return self.streamAuthorizationActiveWithLock(id)
}

// A pending grant and a leased lifecycle both carry positive evidence that
// this id requires authority, even if the index has no active record.
func (self *StreamManager) streamAuthorizationActiveWithLock(id Id) bool {
	state := self.authorization
	if state.closed || state.pending[id] != nil {
		return false
	}
	if record := state.records[id]; record != nil {
		return !record.retired && state.now().Before(record.deadline)
	}
	self.rejectedStreamsLock.Lock()
	rejected := self.rejectedStreams[id]
	self.rejectedStreamsLock.Unlock()
	if rejected != nil && rejected.authorization != nil {
		return false
	}
	return self.streamBuffer == nil || !self.streamBuffer.hasLeasedLifecycle(id)
}
func (self *StreamManager) requestAuthorizationClock() {
	state := self.authorization
	if state.afterClockRequestForTest != nil {
		defer state.afterClockRequestForTest()
	}
	id := NewId()
	start := time.Now()
	state.Lock()
	if state.closed || self.ctx.Err() != nil {
		state.clockPending = false
		state.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(self.ctx, streamAuthorizationClockTimeout)
	state.clockCancel = cancel
	state.Unlock()
	defer cancel()
	request := RequireToFrameWithDefaultProtocolVersion(&protocol.StreamAuthorization{ClockId: id.Bytes()})
	// OOB responses are borrowed for the callback only. Decode before returning;
	// retaining pooled frame bytes races the owner's immediate reclamation.
	result := make(chan int64, 1)
	callback := func(frames []*protocol.Frame, err error) {
		serverMillis := int64(0)
		if err == nil {
			for _, frame := range frames {
				message, decodeErr := FromFrame(frame)
				if decodeErr == nil {
					if value, ok := message.(*protocol.StreamAuthorization); ok && bytes.Equal(value.ClockId, id.Bytes()) && value.ClockUnixMillis > 0 {
						serverMillis = value.ClockUnixMillis
					}
				}
			}
		}
		select {
		case <-ctx.Done():
		case result <- serverMillis:
		default:
		}
	}
	if oob, ok := self.client.ClientOob().(OutOfBandControlWithCtx); ok {
		oob.SendControlWithCtx(ctx, []*protocol.Frame{request}, callback)
	} else {
		self.client.ClientOob().SendControl([]*protocol.Frame{request}, callback)
	}
	serverMillis := int64(0)
	select {
	case <-ctx.Done():
	case serverMillis = <-result:
	}
	if state.beforeClockPublishForTest != nil {
		state.beforeClockPublishForTest()
	}
	state.Lock()
	state.clockPending = false
	state.clockCancel = nil
	if state.closed || ctx.Err() != nil || serverMillis == 0 {
		state.Unlock()
		return
	}
	if serverMillis > 0 {
		// Re-anchoring may only shorten deadlines, including a resident migration.
		if state.clockLocal.IsZero() || start.Before(state.clockLocal.Add(time.Duration(serverMillis-state.clockServer)*time.Millisecond)) {
			state.clockLocal = start
			state.clockServer = serverMillis
		}
	}
	pending := make([]*protocol.StreamOpen, 0, len(state.pending))
	for _, open := range state.pending {
		pending = append(pending, open)
	}
	state.Unlock()
	if state.beforeClockReplayForTest != nil {
		state.beforeClockReplayForTest()
	}
	for _, open := range pending {
		frame := RequireToFrameWithDefaultProtocolVersion(open)
		_ = self.handleControlFrame(frame)
		MessagePoolReturn(frame.MessageBytes)
	}
}

func (self *StreamManager) withStreamAuthorization(id Id, run func()) {
	state := self.authorization
	state.Lock()
	defer state.Unlock()
	if self.streamAuthorizationActiveWithLock(id) {
		run()
	}
}

// An authoritative reset can relist an active or pending lease only by
// its immutable generation. Pending grants stay reserved until the clock arrives.
func (self *StreamManager) resetStreamAuthority(id Id, generation []byte) (matches, active bool) {
	state := self.authorization
	state.Lock()
	defer state.Unlock()
	if pending := state.pending[id]; pending != nil {
		return bytes.Equal(generation, pending.AuthorizationGeneration), false
	}
	if record := state.records[id]; record != nil {
		if !bytes.Equal(generation, record.generation[:]) {
			return false, false
		}
	}
	return true, self.streamAuthorizationActiveWithLock(id)
}

func (self *StreamManager) retireAbsentAuthorizations(keep map[Id]bool) {
	state := self.authorization
	state.Lock()
	defer state.Unlock()
	defer state.recountWithLock()
	// Pending slots reserve record capacity, so omission can create a durable
	// retirement fence before a selected clock replay reaches admission.
	for id, open := range state.pending {
		if !keep[id] {
			if state.records[id] == nil {
				generation, err := IdFromBytes(open.AuthorizationGeneration)
				if err == nil {
					state.records[id] = &streamAuthorizationRecord{id: id, generation: generation, retired: true, retainUntil: state.now().Add(streamAuthorizationRetention)}
				}
			}
			delete(state.pending, id)
		}
	}
	for id, record := range state.records {
		if !keep[id] {
			record.retired = true
			self.unscheduleStreamAuthorizationExpiryWithLock(record)
			delete(state.pending, id)
		}
	}
}

// Testing_AdvanceStreamAuthorizationClock delivers the production expiry
// timer's fire on an explicit monotonic clock. It never grants authority.
func (self *Client) Testing_AdvanceStreamAuthorizationClock(elapsed time.Duration) {
	manager := self.streamManager
	state := manager.authorization
	state.Lock()
	now := state.now().Add(elapsed)
	state.now = func() time.Time { return now }
	state.Unlock()
	manager.expireDueStreamAuthorizations()
}
