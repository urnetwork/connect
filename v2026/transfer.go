package connect

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	// "runtime/debug"
	// "runtime"
	// "reflect"
	mathrand "math/rand/v2"
	"slices"
	"strings"

	"maps"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

/*
Sends frames to destinations with properties:
- as long the sending client is active, frames are eventually delivered up to timeout
- frames are received in order of send
- sender is notified when frames are received
- sender and receiver account for mutual transfer with a shared contract
- return transfer is accounted to the sender
- support for multiple routes to the destination
- senders are verified with pre-exchanged keys
- high throughput and bounded resource usage

*/

/*
Each transport should apply the forwarding ACL:
- reject if source id does not match network id
- reject if not an active contract between sender and receiver

*/

// The transfer speed of each client is limited by its slowest destination.
// All traffic is multiplexed to a single connection, and blocking
// the connection ultimately limits the rate of `SendWithTimeout`.
// In this a client is similar to a socket. Multiple clients
// can be active in parallel, each limited by their slowest destination.

// *important* note on how "nack" transfer works with contracts
// nack data is associated with a contract, which is sent with ack=true
// on the other side, if the contract_id is not active when the nack arrives,
// the nack is dropped.
// To avoid racing the nack message with the ack contract,
// nacks are sent as ack until the contract is acked

var DebugTransferCopyOnWrite = false

// errTransferRouteWriteTimeout identifies a bounded route write that found no
// accepting carrier. Keep the historical text for logs/API callers while
// giving higher layers a typed distinction from structural sequence,
// contract, and encryption failures.
var errTransferRouteWriteTimeout = errors.New("Timeout.")

// dropErrThrottle rate-limits `[r]drop`. A route that stops accepting writes
// produces one of these per dropped frame, which under a sustained fault is
// per-message. See logThrottle in log_throttle.go.
var dropErrThrottle = newLogThrottle(time.Minute)

// shouldLogDropErr determines whether a receive-side route drop error should be logged and reports the number of previously suppressed errors.
func shouldLogDropErr() (bool, int64) { return dropErrThrottle.Allow(time.Now()) }

// AckFunction is invoked inline by the owning send path. Blocking is
// intentional backpressure: callers can stop completion from outrunning their
// downstream state. Do not move it to a lossy/coalescing observer worker.
// A callback must not send without a time limit, but hand such a send to another
// goroutine: at MaxSequenceCount it waits for a place, which the sequence that
// runs the callback may itself hold.
type AckFunction = func(err error)

// sendAckTarget is the allocation-free internal form of an acknowledgement
// callback with one small value attached. Like AckFunction, sendAckResult is
// invoked inline: blocking is intentional backpressure.
type sendAckTarget interface {
	sendAckResult(value ByteCount, err error)
}

// A target that also hears each acknowledged chunk of a logical group, before
// the group's one result. Under a full resend budget a group goes out one
// chunk per round trip, and a target that only heard results would read a
// destination acknowledging every round trip as silent between them.
type sendAckProgressTarget interface {
	sendAckProgress()
}

type sendAckRecord struct {
	callback               AckFunction
	target                 sendAckTarget
	value                  ByteCount
	lifecycle              sendPackLifecycleRecord
	group                  *sendGroupCompletion
	retainAfterAckTimeout  bool
	noBudget               bool
	deliverImmediately     bool
	transportWriteObserver func(TransportType)
}

func (self sendAckRecord) observeTransportWrite(transportType TransportType) {
	if self.transportWriteObserver != nil {
		self.transportWriteObserver(transportType)
	}
}

func (self sendAckRecord) empty() bool {
	return self.callback == nil && self.target == nil && self.lifecycle.empty() &&
		self.group == nil && !self.retainAfterAckTimeout && !self.noBudget && !self.deliverImmediately
}

// retainPastAckTimeout reports whether this record contains bytes whose
// upstream owner cannot regenerate them after Transfer admission. A logical
// group's immutable parent record owns that promise for every physical chunk.
func (self sendAckRecord) retainPastAckTimeout() bool {
	if self.retainAfterAckTimeout {
		return true
	}
	return self.group != nil && self.group.ack.retainAfterAckTimeout
}

func (self sendAckRecord) invoke(err error) {
	if self.group != nil {
		self.group.terminal(err)
		return
	}
	defer self.lifecycle.terminal(err)
	if self.target == nil {
		safeAck(self.callback, err)
		return
	}
	defer func() {
		if r := recover(); r != nil {
			if !IsDoneError(r) {
				DefaultLogger().Warningf("Unexpected error: %s\n", ErrorJson(r, debug.Stack()))
			}
		}
	}()
	self.target.sendAckResult(self.value, err)
}

func (self sendAckRecord) firstRouteWrite(err error) {
	if self.group != nil {
		self.group.firstRouteWrite(err)
		return
	}
	self.lifecycle.firstRouteWrite(err)
}

// One original SendPack retains one immutable identity across coalescing,
// route disposition, resend ownership, and terminal acknowledgement.
type sendPackLifecycleRecord struct {
	observer            func(SendPackLifecycleObservation)
	clientId            Id
	destinationId       Id
	token               uint64
	ackRequired         bool
	messageType         protocol.MessageType
	upstreamRecoverable bool
	healthProbe         bool
}

// safeSendPackLifecycleObserve prevents optional measurement code from
// terminating or corrupting the send lifecycle it is observing.
func safeSendPackLifecycleObserve(
	observer func(SendPackLifecycleObservation),
	observation SendPackLifecycleObservation,
) {
	if observer == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			if !IsDoneError(r) {
				DefaultLogger().Warningf("Unexpected error: %s\n", ErrorJson(r, debug.Stack()))
			}
		}
	}()
	observer(observation)
}

// Keeps optional wire diagnostics outside the reliability lifecycle even if
// measurement code panics.
func safeTransferWireMessageObserve(
	observer func(TransferWireMessageObservation),
	observation TransferWireMessageObservation,
) {
	if observer == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			if !IsDoneError(r) {
				DefaultLogger().Warningf("Unexpected error: %s\n", ErrorJson(r, debug.Stack()))
			}
		}
	}()
	observer(observation)
}

// An empty record adds no callback or token work to the normal send path.
func (self sendPackLifecycleRecord) empty() bool {
	return self.observer == nil
}

// observe publishes one ordered lifecycle phase for this original Pack.
func (self sendPackLifecycleRecord) observe(phase SendPackLifecyclePhase, err error) {
	if self.observer == nil {
		return
	}
	safeSendPackLifecycleObserve(self.observer, SendPackLifecycleObservation{
		Phase:               phase,
		ClientId:            self.clientId,
		DestinationId:       self.destinationId,
		Token:               self.token,
		AckRequired:         self.ackRequired,
		MessageType:         self.messageType,
		UpstreamRecoverable: self.upstreamRecoverable,
		HealthProbe:         self.healthProbe,
		Err:                 err,
	})
}

// firstRouteWrite publishes the disposition of the first writer attempt.
func (self sendPackLifecycleRecord) firstRouteWrite(err error) {
	self.observe(SendPackLifecyclePhaseFirstRouteWrite, err)
}

// terminal publishes peer acknowledgement or the final sequence error.
func (self sendPackLifecycleRecord) terminal(err error) {
	self.observe(SendPackLifecyclePhaseTerminal, err)
}

// withoutRouteWrite closes both remaining phases for a Pack that never reached
// a writer. Error publication precedes each phase callback by construction.
func (self sendPackLifecycleRecord) withoutRouteWrite(err error) {
	self.firstRouteWrite(err)
	self.terminal(err)
}

// NoAck observation is independent of acknowledgement: a requested NoAck pack
// may temporarily use wire Ack while its opening contract is unacknowledged.
type noAckSendRecord struct {
	observer      func(NoAckSendObservation)
	clientId      Id
	destinationId Id
	token         uint64
	group         *sendGroupCompletion
}

// An empty record adds no callback or token work to the normal send path.
func (self noAckSendRecord) empty() bool {
	return self.observer == nil && self.group == nil
}

// Completion invokes the nonblocking observer with the immutable identity.
func (self noAckSendRecord) complete(err error) {
	if self.group != nil {
		self.group.noAckComplete(err)
		return
	}
	if self.observer == nil {
		return
	}
	self.observer(NoAckSendObservation{
		Phase:         NoAckSendPhaseCompleted,
		ClientId:      self.clientId,
		DestinationId: self.destinationId,
		Token:         self.token,
		Err:           err,
	})
}

// sendGroupCompletion joins the independently acknowledged wire chunks of one
// logical group back into the admission's single callback and observation
// identity. Each phase waits for every chunk disposition; no chunk can publish
// an early success while a later materialization or writer fails.
type sendGroupCompletion struct {
	mutex sync.Mutex

	chunkCount int

	firstRouteCount int
	firstRouteErr   error
	firstRouteDone  bool
	firstRouteReady chan struct{}

	noAckCount int
	noAckErr   error
	noAckDone  bool

	terminalCount int
	terminalErr   error
	terminalDone  bool

	ack   sendAckRecord
	noAck noAckSendRecord
}

func newSendGroupCompletion(sendPack *SendPack, chunkCount int) *sendGroupCompletion {
	return &sendGroupCompletion{
		chunkCount:      chunkCount,
		ack:             sendPack.ackRecord(),
		noAck:           sendPack.noAckRecord(),
		firstRouteReady: make(chan struct{}),
	}
}

func (self *sendGroupCompletion) chunkAckRecord() sendAckRecord {
	return sendAckRecord{
		group:                  self,
		transportWriteObserver: self.observeTransportWrite,
	}
}

func (self *sendGroupCompletion) observeTransportWrite(transportType TransportType) {
	self.mutex.Lock()
	observer := self.ack.transportWriteObserver
	if observer != nil {
		self.ack.transportWriteObserver = nil
	}
	self.mutex.Unlock()
	if observer != nil {
		observer(transportType)
	}
}

func (self *sendGroupCompletion) chunkNoAckRecord() noAckSendRecord {
	if self.noAck.empty() {
		return noAckSendRecord{}
	}
	return noAckSendRecord{group: self}
}

func (self *sendGroupCompletion) firstRouteWrite(err error) {
	self.mutex.Lock()
	if self.firstRouteDone {
		self.mutex.Unlock()
		return
	}
	self.firstRouteCount += 1
	self.firstRouteErr = errors.Join(self.firstRouteErr, err)
	if self.firstRouteCount < self.chunkCount {
		self.mutex.Unlock()
		return
	}
	self.firstRouteDone = true
	result := self.firstRouteErr
	lifecycle := self.ack.lifecycle
	// The lifecycle callback is synchronous intentional backpressure. Retain
	// the completion lock until it returns so terminal cannot overtake this
	// phase; the callback has no handle back into this private aggregator.
	lifecycle.firstRouteWrite(result)
	close(self.firstRouteReady)
	self.mutex.Unlock()
}

func (self *sendGroupCompletion) noAckComplete(err error) {
	self.mutex.Lock()
	if self.noAckDone {
		self.mutex.Unlock()
		return
	}
	self.noAckCount += 1
	self.noAckErr = errors.Join(self.noAckErr, err)
	if self.noAckCount < self.chunkCount {
		self.mutex.Unlock()
		return
	}
	self.noAckDone = true
	result := self.noAckErr
	record := self.noAck
	self.mutex.Unlock()

	record.complete(result)
}

func (self *sendGroupCompletion) terminal(err error) {
	self.mutex.Lock()
	if self.terminalDone {
		self.mutex.Unlock()
		return
	}
	self.terminalCount += 1
	self.terminalErr = errors.Join(self.terminalErr, err)
	if self.terminalCount < self.chunkCount {
		target := self.ack.target
		self.mutex.Unlock()
		if progress, ok := target.(sendAckProgressTarget); ok && err == nil {
			progress.sendAckProgress()
		}
		return
	}
	self.terminalDone = true
	result := self.terminalErr
	record := self.ack
	firstRouteReady := self.firstRouteReady
	self.mutex.Unlock()

	// Lifecycle phases for one logical admission remain ordered even when a
	// reliable Ack races the last chunk's first-route observer.
	<-firstRouteReady
	record.invoke(result)
}

// The common packet coalescer needs at most two records. H1 can additionally
// drain a larger already-ready burst without waiting; keep that uncommon tail
// out of every long-lived sendItem and reuse it through a small process-wide
// pool. Expanding the inline array to the H1 limit would add roughly a
// kilobyte to every item in the 1,024-entry send-item pool.
const sendRecordOverflowPoolCapacity = 32

type noAckSendSetOverflow struct {
	records [sendPackH1GroupMaxFrames - sendPackBatchMaxFrames]noAckSendRecord
}

var noAckSendSetOverflowPool = make(
	chan *noAckSendSetOverflow,
	sendRecordOverflowPoolCapacity,
)

func takeNoAckSendSetOverflow() *noAckSendSetOverflow {
	select {
	case overflow := <-noAckSendSetOverflowPool:
		return overflow
	default:
		return &noAckSendSetOverflow{}
	}
}

func returnNoAckSendSetOverflow(overflow *noAckSendSetOverflow) {
	if overflow == nil {
		return
	}
	*overflow = noAckSendSetOverflow{}
	select {
	case noAckSendSetOverflowPool <- overflow:
	default:
	}
}

type noAckSendSet struct {
	count    uint8
	records  [sendPackBatchMaxFrames]noAckSendRecord
	overflow *noAckSendSetOverflow
}

// Coalescing retains one completion for every original NoAck pack.
func (self *noAckSendSet) add(record noAckSendRecord) {
	if record.empty() {
		return
	}
	index := int(self.count)
	if sendPackH1GroupMaxFrames <= index {
		panic("NoAck send observation set overflow")
	}
	if index < len(self.records) {
		self.records[index] = record
	} else {
		if self.overflow == nil {
			self.overflow = takeNoAckSendSetOverflow()
		}
		self.overflow.records[index-len(self.records)] = record
	}
	self.count += 1
}

// One initial route-write disposition completes every coalesced record.
func (self *noAckSendSet) complete(err error) {
	defer func() {
		returnNoAckSendSetOverflow(self.overflow)
		self.overflow = nil
	}()
	inlineCount := min(int(self.count), len(self.records))
	for index := range inlineCount {
		self.records[index].complete(err)
	}
	for index := inlineCount; index < int(self.count); index++ {
		self.overflow.records[index-len(self.records)].complete(err)
	}
}

type sendAckSetOverflow struct {
	records [sendPackH1GroupMaxFrames - sendPackBatchMaxFrames]sendAckRecord
}

var sendAckSetOverflowPool = make(
	chan *sendAckSetOverflow,
	sendRecordOverflowPoolCapacity,
)

func takeSendAckSetOverflow() *sendAckSetOverflow {
	select {
	case overflow := <-sendAckSetOverflowPool:
		return overflow
	default:
		return &sendAckSetOverflow{}
	}
}

func returnSendAckSetOverflow(overflow *sendAckSetOverflow) {
	if overflow == nil {
		return
	}
	*overflow = sendAckSetOverflow{}
	select {
	case sendAckSetOverflowPool <- overflow:
	default:
	}
}

// sendAckSet keeps the historical two-record common case inline. An H1-only
// ready drain may attach a pooled overflow, retaining exactly-once, in-order
// callback semantics without growing every in-flight sendItem.
type sendAckSet struct {
	budgetTracked bool
	hasBudgeted   bool
	hasOrdered    bool
	count         uint8
	records       [sendPackBatchMaxFrames]sendAckRecord
	overflow      *sendAckSetOverflow
}

func (self *sendAckSet) add(record sendAckRecord) {
	self.budgetTracked = true
	self.hasBudgeted = self.hasBudgeted || !record.bypassesBudget()
	self.hasOrdered = self.hasOrdered || !record.deliversImmediately()
	if record.empty() {
		return
	}
	index := int(self.count)
	if sendPackH1GroupMaxFrames <= index {
		panic("send ack set overflow")
	}
	if index < len(self.records) {
		self.records[index] = record
	} else {
		if self.overflow == nil {
			self.overflow = takeSendAckSetOverflow()
		}
		self.overflow.records[index-len(self.records)] = record
	}
	self.count++
}

func (self *sendAckSet) invoke(err error) {
	defer func() {
		returnSendAckSetOverflow(self.overflow)
		self.overflow = nil
	}()
	inlineCount := min(int(self.count), len(self.records))
	for index := range inlineCount {
		self.records[index].invoke(err)
	}
	for index := inlineCount; index < int(self.count); index++ {
		self.overflow.records[index-len(self.records)].invoke(err)
	}
}

// One physical coalesced write publishes one disposition for every original
// Pack record while retaining their distinct identities.
func (self *sendAckSet) firstRouteWrite(err error) {
	inlineCount := min(int(self.count), len(self.records))
	for index := range inlineCount {
		self.records[index].firstRouteWrite(err)
	}
	for index := inlineCount; index < int(self.count); index++ {
		self.overflow.records[index-len(self.records)].firstRouteWrite(err)
	}
}

func (self *sendAckSet) observeTransportWrite(transportType TransportType) {
	inlineCount := min(int(self.count), len(self.records))
	for index := range inlineCount {
		self.records[index].observeTransportWrite(transportType)
	}
	for index := inlineCount; index < int(self.count); index++ {
		self.overflow.records[index-len(self.records)].observeTransportWrite(transportType)
	}
}

// One retained record makes the complete serialized item non-discardable: an
// Ack covers the whole item, so Transfer cannot terminally release only the
// other coalesced records at the deadline.
func (self *sendAckSet) retainPastAckTimeout() bool {
	inlineCount := min(int(self.count), len(self.records))
	for index := range inlineCount {
		if self.records[index].retainPastAckTimeout() {
			return true
		}
	}
	for index := inlineCount; index < int(self.count); index++ {
		if self.overflow.records[index-len(self.records)].retainPastAckTimeout() {
			return true
		}
	}
	return false
}

// The receiver-visible identity of a transfer lane. The callback carries the
// source separately; peers reproduce these fields when constructing a reply.
type TransferKey struct {
	ForceStream         bool
	CompanionContract   bool
	EncryptionRole      protocol.SequenceRole
	EncryptionCompanion bool
	// LogicalLane is the bounded receiver-visible ordering lane. Zero is the
	// legacy/control lane; values 1..8 are accepted only after capability
	// negotiation and are reproduced on replies, except a provider's returns,
	// whose lane is the provider's own choice.
	LogicalLane uint32
}

// the identity of the source of received frames.
// `ProvideMode` is the mode of where these frames are from: network, friends and family, public.
// `Roles` and `Principal` are the source client's identity from the active contract,
// set only when the provide mode is network; nil roles and empty principal otherwise.
// `TransferKey` is immutable for the receive sequence and can be passed as a
// send option when constructing a reply.
type Peer struct {
	ProvideMode protocol.ProvideMode
	Roles       []string
	Principal   string
	TransferKey TransferKey
	// TransportType is the physical carrier that delivered this Pack. It is
	// immutable through receive ordering and batching.
	TransportType TransportType
	// Private downstream-admission capability; public callbacks still borrow
	// their frames only for the duration of the call.
	delivery any
	// Set when reliable immediate delivery hands this receive over ahead of
	// an earlier ordinal of its sequence that is still undelivered. It proves
	// the peer reachable, not that its ordered stream moved; exit health and
	// readiness must not read it as progress (multiClientChannel.clientReceive).
	aheadOfGap bool
	// Identifies this receive worker's reliable dispatch after its first
	// ahead-of-gap delivery. NoAck has no ordered custody.
	reliableReceiveToken *byte
}

// ReceiveFunction is invoked inline and must not block. A handoff uses a
// bounded queue with a zero timeout and drops when full. The frames, frame
// objects, and message bytes are borrowed and valid only until the callback
// returns; share or copy data that must outlive it.
type ReceiveFunction = func(source TransferPath, frames []*protocol.Frame, peer Peer)

// A forward callback receives a transfer frame addressed to another
// destination. It is inline and must not block. The bytes are borrowed for the
// call; a queued handoff must first share or copy them and use a zero timeout.
type ForwardFunction = func(path TransferPath, transferFrameBytes []byte)

func DefaultClientSettings() *ClientSettings {
	// the depth of the transfer queues a client passes down to its buffers;
	// DefaultClientSettingsWithBufferSize(0) is the deadlock-testing setup
	settings := DefaultClientSettingsWithBufferSize(32)
	// Unreliable carriers can grow one destination flight to 256 complete
	// messages. Give their zero-wait receive handoff matching count headroom,
	// while ReceiveSequence's independent byte budget bounds retained payload.
	settings.ReceiveBufferSettings = DefaultReceiveBufferSettings()
	return settings
}

func DefaultClientSettingsWithBufferSize(bufferSize int) *ClientSettings {
	return DefaultClientSettingsWithBufferSizeAndMemoryTarget(bufferSize, MemoryBudget())
}

// Derive complete client defaults from one owner's target without changing
// process sizing. A nonpositive target selects unscaled defaults.
func DefaultClientSettingsWithBufferSizeAndMemoryTarget(bufferSize int, memoryTargetByteCount ByteCount) *ClientSettings {
	settings := &ClientSettings{
		SendBufferSize:    bufferSize,
		ForwardBufferSize: bufferSize,
		// a timed-out read only loops (see ReadTimeout)
		ReadTimeout:             time.Duration(-1),
		BufferTimeout:           15 * time.Second,
		ControlPingTimeout:      time.Duration(0),
		SendBufferSettings:      defaultSendBufferSettingsWithMemoryTarget(bufferSize, memoryTargetByteCount),
		ReceiveBufferSettings:   defaultReceiveBufferSettingsWithMemoryTarget(bufferSize, memoryTargetByteCount),
		ForwardBufferSettings:   DefaultForwardBufferSettingsWithBufferSize(bufferSize),
		ContractManagerSettings: defaultContractManagerSettingsWithMemoryTarget(bufferSize, memoryTargetByteCount),
		ControlSyncOobSettings:  DefaultControlSyncOobSettings(),
		RouteRecoverySettings:   DefaultRouteRecoverySettings(),
		StreamManagerSettings:   defaultStreamManagerSettingsWithMemoryTarget(memoryTargetByteCount),
		PeerManagerSettings:     DefaultPeerManagerSettings(),
		WebRtcSettings:          defaultWebRtcSettingsWithMemoryTarget(memoryTargetByteCount),
		EncryptionSettings:      defaultEncryptionSettingsWithMemoryTarget(memoryTargetByteCount),
		ProtocolVersion:         DefaultProtocolVersion,
		DefaultTransferOpts:     DefaultTransferOpts(),

		// short next to the quiet interval, so peers hear of a change
		// promptly, without spinning on a full queue
		NetworkQualityNotificationRetryInterval: 100 * time.Millisecond,

		// four of the platform's largest messages (1024 ids each)
		CloseSequencesMaxPendingCount: 4 * 1024,

		// measured on the iOS settings (see the field)
		PostQuantumKeyMemoryByteCount: 256 * 1024,
	}
	// A per-peer session is ref-held by both a send and a receive sequence, so
	// it must outlive the longer of the two — otherwise the next burst (after a
	// transport reform or lull) churns a fresh handshake instead of reusing the
	// live cipher. The send IdleTimeout bounds every send class.
	settings.EncryptionSettings.IdleTimeout = max(
		settings.SendBufferSettings.IdleTimeout,
		settings.ReceiveBufferSettings.IdleTimeout,
	)
	return settings
}

func DefaultClientSettingsNoNetworkEvents() *ClientSettings {
	clientSettings := DefaultClientSettings()
	clientSettings.ContractManagerSettings = DefaultContractManagerSettingsNoNetworkEvents()
	return clientSettings
}

// THROUGHPUTFIX §37.4's configuration surface, as one switch.
//
// Three knobs that must agree is how the defect this program exists to fix
// arrived, so a deployment sets one thing and everything else is derived from
// it and from machinery the hosts already set.
type WindowSizingPolicyKind int

const (
	// A constant send window, no memory budget and no rule: today's behaviour
	// exactly, byte for byte, which is what makes turning the rule on
	// reversible by one change.
	WindowSizingConstant WindowSizingPolicyKind = iota
	// Size the send window from what the path delivers, with the scale, the
	// ceiling, the shared budget and the initial bet all derived.
	WindowSizingFromDelivery
)

// The target throughput, in goodput bytes per second. One gigabit per second,
// settled. It is per client on a provider and per process on a phone
// (§37.4), and it is what turns a round trip into a window.
const targetGoodputByteRate = ByteCount(1000 * 1000 * 1000 / 8)

// Framed bytes per goodput byte, derived rather than fitted in §36.3, so that
// a goodput target means the same bytes at every layer.
const goodputFactor = 0.845

// The rule's scale: a window of k times what the path delivered per round
// trip, k = 2, so a window-limited flow doubles each round trip until it is no
// longer window-limited (§36.7).
const deliverySizedWindowScale = 2

// The fraction of the process memory budget each transfer direction draws.
//
// One eighth, which is 8 MiB at the 64 MiB reference: above today's 2 MiB
// window and 2.5 MiB hold, which is the point, and small enough that the two
// directions plus the carriers' quarter leave the process most of its budget.
// The fraction is the one quantity chosen here rather than derived.
const transferBudgetShareDivisor = 8

// The shared byte budget the transfer queues draw on when the rule is on.
//
// A draw on the total budget, proportional to it. It must never be a
// memory-scaled constant, and the distinction is the whole finding: the memory
// scale returns one at or above the 64 MiB reference and a fraction below, so
// every constant in this system was sized for a reference host and can only
// shrink from there. A provider with eight gigabytes runs a 64 MiB device's
// window, which is why no amount of memory has ever made this system faster.
// A share computed by scaling a constant would carry that defect forward under
// a new name, and the adjacent lines in this file all do exactly that, so
// `TestTheTransferShareIsADrawOnTheBudget` fails if this is ever rewritten in
// the local idiom.
//
// Zero means the process has no budget. That is not a small share, it is the
// absence of the surface, and the caller must then keep today's constant
// rather than fall to a floor.
func transferBudgetShareByteCount() ByteCount {
	return transferBudgetShareByteCountForTarget(MemoryBudget())
}

// The same share rule applies to process defaults and an explicit owner.
func transferBudgetShareByteCountForTarget(budget ByteCount) ByteCount {
	if budget <= 0 {
		return 0
	}
	return budget / transferBudgetShareDivisor
}

// The initial bet: what a sender may have outstanding before it has heard
// anything from its peer.
//
// Derived rather than chosen. A blind sender must assume the worst peer it
// could be talking to, and the worst peer is the one with the smallest hold,
// which is a client at the memory floor holding 320 KiB. Expressed as the
// assumed round trip the surface asks for, that is hold over target, 2.6 ms;
// expressed as a window it is the hold itself, because T x (hold/T) = hold.
// The blind period is one round trip rather than the life of the sequence,
// because the peer's real hold arrives on the first acknowledgement (§37.3).
func defaultInitialWindowByteCount() ByteCount {
	return kib(320)
}

// The process-wide send window policy. Set once by the host at start, the way
// the memory budget already is, so that turning the rule on is one change.
var defaultWindowSizing atomic.Int32

const defaultAckCompressTimeout = 10 * time.Millisecond

func init() {
	// The rule is the shipping default, because every ceiling this program
	// raises sits above the transfer window. Under the constant policy that
	// window stays at `MemoryScaledByteCount(mib(2), kib(256))`, which caps at
	// 2 MiB for any budget at or above the reference, and the share a sequence
	// draws is not consulted at all. The H3 and tun draws then have no effect a
	// flow can reach: the sender never asks for more than the constant allows,
	// whatever the layers beneath it would have permitted.
	//
	// The zero value remains the constant deliberately, so anything that stores
	// a policy keeps today's meaning for zero, and
	// `SetWindowSizing(WindowSizingConstant)` stays a one-call rollback that
	// reproduces the constant window byte for byte. Turning the rule off is
	// therefore exactly as cheap as turning it on, which is the property the
	// switch was built to have.
	defaultWindowSizing.Store(int32(WindowSizingFromDelivery))
}

// SetWindowSizing chooses how every send window in this process is sized.
// Constant is today's behaviour exactly; from-delivery turns on the rule with
// the scale, the ceiling, the shared budget and the target all derived.
func SetWindowSizing(policy WindowSizingPolicyKind) {
	defaultWindowSizing.Store(int32(policy))
}

func DefaultWindowSizing() WindowSizingPolicyKind {
	return WindowSizingPolicyKind(defaultWindowSizing.Load())
}

// ApplyWindowSizing derives everything the rule needs from the policy, so a
// deployment sets one thing rather than three that must agree. Constant leaves
// the settings exactly as a tree without this program would build them.
func (self *SendBufferSettings) ApplyWindowSizing() {
	self.applyWindowSizingForMemoryTarget(MemoryBudget())
}

// Explicit construction must not sample the host process again for its share.
func (self *SendBufferSettings) applyWindowSizingForMemoryTarget(memoryTargetByteCount ByteCount) {
	switch self.WindowSizing {
	case WindowSizingFromDelivery:
		// The rule and the delivery-bounded reliable admission of
		// FLIGHTGATEFIX §22 must not coexist, and this refuses rather than
		// documents it (THROUGHPUTFIX §38.13).
		//
		// That admission bound derives its limit from delivery rather than
		// from the window, so with it on the sender sits below the ceiling
		// whatever the ceiling says — which is exactly the failure the clamped
		// regime has to rule out. A comment saying two settings conflict is
		// the weakest protection there is, and this program has already found
		// a setting pair recorded only in a comment separated by whoever came
		// next.
		if self.ReliableAdmissionBoundedByDelivery {
			self.DeliverySizedWindowScale = 0
			self.DeliverySizedWindowCeilingByteCount = 0
			self.TargetGoodputByteRate = 0
			return
		}
		self.DeliverySizedWindowScale = deliverySizedWindowScale
		self.TargetGoodputByteRate = targetGoodputByteRate
		// The budget first: derived from the process share, or the one a
		// caller attached. An unbudgeted process cannot participate in the
		// surface at all, and the right answer for it is today's behaviour
		// rather than a floor, because a share of nothing is nothing and
		// falling to the floor would make every unbudgeted provider slower the
		// moment the rule is turned on.
		if self.ResendQueueBudget == nil {
			if share := transferBudgetShareByteCountForTarget(memoryTargetByteCount); 0 < share {
				self.ResendQueueBudget = NewTransferMemoryBudget(self.ResendQueueBudgetByteCount(share, false))
			}
		}
		// The ceiling is deliberately left unset. It is the share, read from
		// the queue's own budget at estimate time; freezing a total into this
		// setting here meant a budget attached after apply — the ordinary
		// order for a caller that builds settings and then decides what pool
		// to give them — left it at zero, the configured ceiling defaulted to
		// the initial size, and every later term became a minimum taken
		// against two mebibytes. The harness attached four budgets that way
		// and every one of them read 2 MiB.
	default:
		self.DeliverySizedWindowScale = 0
		self.DeliverySizedWindowCeilingByteCount = 0
		self.TargetGoodputByteRate = 0
		self.ResendQueueBudget = nil
	}
}

// The part of byteCount, a resend budget's size derived from an owner's
// memory share, the budget takes: ResendQueueBudgetFraction of it when its
// sequences charge it what each retained Pack holds, which they do for a
// budget with a parent (parented) or under ResendQueueRetainedByteAccounting,
// and all of it when they charge it the bytes their queues hold.
func (self *SendBufferSettings) ResendQueueBudgetByteCount(byteCount ByteCount, parented bool) ByteCount {
	if !parented && !self.ResendQueueRetainedByteAccounting {
		return byteCount
	}
	if fraction := self.ResendQueueBudgetFraction; 0 < fraction && fraction < 1 {
		return ByteCount(float64(byteCount) * fraction)
	}
	return byteCount
}

// WindowSizingActive reports whether the rule can actually act, which is not
// the same as the switch being set: without a budget to draw on there is no
// share, so the rule holds today's constant. A caller that turns the switch on
// and gets false here has a process with no memory budget attached.
func (self *SendBufferSettings) WindowSizingActive() bool {
	return 0 < self.DeliverySizedWindowScale &&
		self.ResendQueueBudget != nil &&
		!self.ReliableAdmissionBoundedByDelivery
}

// The idle timeout of one send sequence, by its class (IdleTimeout): the
// platform first, then a nonzero lane of either role, then a server-role lane
// zero; a client-role lane zero keeps IdleTimeout. A class with no positive
// timeout of its own, or one past IdleTimeout, uses IdleTimeout.
func (self *SendBufferSettings) sequenceIdleTimeout(
	destination Id,
	encryptionRole sequenceTlsRole,
	logicalLane uint32,
) time.Duration {
	classIdleTimeout := time.Duration(0)
	switch {
	case destination == ControlId:
		classIdleTimeout = self.ControlIdleTimeout
	case logicalLane != 0:
		classIdleTimeout = self.DataLaneIdleTimeout
	case encryptionRole == sequenceTlsRoleServer:
		classIdleTimeout = self.ServerIdleTimeout
	}
	if 0 < classIdleTimeout && classIdleTimeout < self.IdleTimeout {
		return classIdleTimeout
	}
	return self.IdleTimeout
}

func DefaultSendBufferSettings() *SendBufferSettings {
	// a default client's transfer queue depth (DefaultClientSettings)
	return DefaultSendBufferSettingsWithBufferSize(32)
}

func DefaultSendBufferSettingsWithBufferSize(bufferSize int) *SendBufferSettings {
	return defaultSendBufferSettingsWithMemoryTarget(bufferSize, MemoryBudget())
}

// Shared implementation keeps every non-memory default identical.
func defaultSendBufferSettingsWithMemoryTarget(bufferSize int, memoryTargetByteCount ByteCount) *SendBufferSettings {
	settings := &SendBufferSettings{
		ChunkSettings:         DefaultSendBufferChunkSettings(),
		LiveDiagnostics:       false,
		windowLineTime:        1 * time.Second,
		windowLineSilence:     90 * time.Second,
		CreateContractTimeout: 30 * time.Second,
		// Retry a failed/absent contract promptly. A same-network peer connect can
		// briefly return NoPermission while the target's provide registration is
		// still committing; the send sequence blocks on this interval before
		// retrying, so a long first interval turns that race into a multi-second
		// stall. Subsequent failures back off to the max to avoid multiplying
		// contract-control/API load for a persistently unavailable destination.
		CreateContractRetryInterval:    1 * time.Second,
		CreateContractRetryMaxInterval: 5 * time.Second,
		// a refused wave comes back spread over half of each interval around
		// it rather than as one burst, and asks no more often: the first retry
		// lands within 0.75-1.25s and the mean wait is the interval
		CreateContractRetryJitter: 0.5,
		// the COLD resend floor: applies only while no rtt samples exist
		// (nothing acked yet) — no evidence, so retry conservatively
		MinResendInterval: 2 * time.Second,
		// the resend floor once the path rtt is measured: a lost packet on a
		// fast path retries in hundreds of ms instead of the cold floor —
		// this bounds per-loss pauses AND how fast traffic shifts off a
		// stalled route onto a sibling. The per-item exponential backoff
		// (see the resend loop) caps the duplicate cost of an eager retry,
		// and the receiver dedups by sequence number.
		RttMinResendInterval: 300 * time.Millisecond,
		MaxResendInterval:    8 * time.Second,
		// QUIC DATAGRAM has no lower-layer payload retransmission. Its byte and
		// message flight controller already contracts on loss, so keep the
		// oldest missing Pack moving often enough that an inner TCP sender does
		// not exhaust its own retry budget behind Transfer's exponential tail.
		UnreliableMaxResendInterval: 2 * time.Second,
		// scale over the MEAN window rtt: headroom for jitter/ack-compress
		// (10ms) without variance tracking. 1.2 was tight enough that the
		// floor always governed; 2.0 makes the rtt-scaled value meaningful
		// on paths slower than the floor.
		RttScale: 2.0,
		// no extra copy; a positive value turns it on
		EarlyResendRttScale: 0,
		RttWindowSize:       128,
		RttWindowTimeout:    60 * time.Second,
		AckTimeout:          60 * time.Second,
		// A live lossy datagram carrier can need longer than MultiClient's
		// ordinary 30-second provider-failure bar to recover one Pack. The
		// liveness watchdog owns early dead-exit conviction; this is only the
		// final reliable-delivery lifetime and must not bypass those gates.
		UnreliableAckTimeout: 90 * time.Second,
		// twice the provider's own unreachable-source bound
		// (RemoteUserNatProviderSettings.ReturnSendAbandonTimeout, 120s), so
		// its full source release normally acts first. This is the backstop
		// for the cases that release cannot see: no parked producer, and a
		// degraded backend, when every dead destination would otherwise be
		// rewritten every MaxResendInterval indefinitely.
		RetainedAckTimeout: 240 * time.Second,
		// per class (sequenceIdleTimeout); the fields' comments give the reasons
		IdleTimeout:         300 * time.Second,
		ControlIdleTimeout:  120 * time.Second,
		DataLaneIdleTimeout: 120 * time.Second,
		ServerIdleTimeout:   120 * time.Second,
		// see the fields' comments for how these were sized
		SequenceMemoryByteCount:   kib(96),
		SequenceMemoryMaxFraction: 0.5,
		// the receive side's MaxPeerSequenceCount default
		MaxSequenceCount: defaultPeerReceiveSequenceLimit,
		// pause on resend for selectively acknowledged messages
		SelectiveAckTimeout: 60 * time.Second,
		// A gap that recovery has not closed in two seconds is a stall, not
		// one lost Pack (owner, 2026-11-14). A SYN-ACK written behind it waits
		// in order, so a stalled peer's handshakes cannot outrun its DATA.
		ImmediateHandshakeMaxGapAge: 2 * time.Second,
		// Three distinct later deliveries are the conventional reordering-safe
		// evidence for one missing Pack. Recovery is limited to one immediate
		// retransmit per item; ordinary timeout/backoff owns any further loss.
		SelectiveAckGapThreshold: 3,
		// A Pack written before the destination reported a network change went
		// toward the path a handover took down, so one later delivery proves
		// it lost and the handover's loss heals one round trip after the
		// destination is back, not at a resend timer that backed off through
		// the outage.
		PeerNetworkChangeGapThreshold: 1,
		// Recover a small scoreboard of proven holes per ACK round. QUIC still
		// paces these writes; the cap prevents a window-wide retry burst.
		SelectiveAckGapBurstSize: 4,
		// Once a path RTT exists, cumulative ACK progress can pace up to two
		// probes of the oldest remaining Pack before its queue-inflated/cold RTO.
		AckTailProbeLimit: 2,
		// An unreliable carrier has no payload retransmit below Transfer. Keep
		// its cold acknowledgement flight below the measured cell-edge queue,
		// then let receiver progress grow it. Reliable carriers ignore these.
		UnreliableInitialFlightByteCount: 8 * 1024,
		UnreliableMinimumFlightByteCount: 8 * 1024,
		UnreliableMaximumFlightByteCount: 256 * 1024,
		// A byte-only flight still overruns a packet-count queue when the
		// messages are small TCP ACKs. Bound complete Transfer messages too;
		// eight stays below the measured 13-packet one-bar queue.
		UnreliableInitialFlightMessageCount: 8,
		UnreliableMinimumFlightMessageCount: 4,
		UnreliableMaximumFlightMessageCount: 256,
		// Transfer sits above QUIC's own startup controller. Grow its separate
		// delivery window by 25% per acknowledged window, not another 100%.
		UnreliableSlowStartGrowthDivisor: 4,
		// Approximately one conservative QUIC DATAGRAM payload. After loss,
		// one fully acknowledged window adds about this much capacity.
		UnreliableFlightIncreaseByteCount:         1150,
		UnreliableFlightIncreaseMessageCount:      1,
		UnreliableFloorSingleFlight:               false,
		DeferTimeoutResendWhileCumulativeProgress: true,
		TimeoutResendDeferLimit:                   2,
		// Bound proof work independently of NoBudget retained cardinality.
		FifoRepairMaxItems: 256,
		// A receiver with room for one message a round trip is slowed by less
		// than a tenth; with room for more, four are a short delay.
		FifoRepairSinglesAfterFailedPair:    4,
		FifoRepairMaxSinglesAfterFailedPair: 16,

		SequenceBufferSize:       bufferSize,
		AckBufferSize:            bufferSize,
		MinMessageByteCount:      ByteCount(1),
		ContractWaitLogThreshold: 50 * time.Millisecond,
		// this includes transport reconnections
		WriteTimeout: 15 * time.Second,
		// per send sequence (per peer), so scaled by the memory budget.
		// when a shared budget is set, the max acts as the per-sequence
		// borrow cap and the min as the guaranteed floor.
		ResendQueueMaxByteCount: MemoryTargetScaledByteCount(memoryTargetByteCount, mib(2), kib(256)),
		ResendQueueMinByteCount: kib(256),
		// THROUGHPUTFIX §37.17 guard two. On by default: a selective
		// acknowledgement earned by a route that has since died is not proof
		// the receiver still holds the item, and the sender's mark otherwise
		// stands for a minute. Off is the pre-guard behaviour and exists so a
		// cell can measure the difference in one binary.
		CarrierChangeVoidsSelectiveAck: true,
		// derived from WindowSizing below; a cell may still set them directly
		DeliverySizedWindowScale:            0,
		DeliverySizedWindowCeilingByteCount: 0,
		// several long feedback turns, and short enough that noisy listener
		// updates cannot keep remeasurement open forever
		WindowQualityRemeasureInterval: 5 * time.Second,
		// zero preserves the behavior of every tree before THROUGHPUTFIX §27;
		// the lane campaign sets it
		LaneFloorByteCount: 0,
		// Off by default: the bound is implemented to §22 and measured on
		// the §21.5 instrument, where it holds the resend queue below the
		// budget as designed but costs about twice the transfer time in
		// every arm and acts on the shallow-queue arm the design calls
		// inert. Landing it on awaits a shape where it pays
		// (FLIGHTGATEFIX §22.4).
		ReliableAdmissionBoundedByDelivery: false,
		DeferredItemIsLateForTheScoreboard: false,
		DeferTimeoutResendBackoff:          true,
		ReliableTimerUsesDeviation:         false,
		ReliableLaneProvenRecovery:         false,
		// Acknowledged traffic moves to the next contract at 0.9 of the signed
		// size. The last tenth is headroom that no-acknowledgement Packs ride
		// while the successor's acknowledged introduction is in flight
		// (SendBufferSettings.ContractFillFraction, FILLFRACTION.md).
		ContractFillFraction: 0.9,
		// THROUGHPUTFIX §39.1. Two round trips of delivery, which is the
		// candidate the campaign measures the smallest sufficient multiple
		// against, and the same scale the window rule uses. The floor is the
		// working window below, repeated here rather than referenced because
		// the settings literal has no self.
		ContractAheadScale:          2,
		ContractAheadFloorByteCount: kib(256),
		PrewarmOpeningContract:      true,
		// A quarter of the queue expiry. A contract that would run out within
		// this asks at its minimum charge, close to where it asked at take,
		// and a successor that lands this far ahead is used before the
		// expiry would discard it.
		ContractPrefetchLeadTime: 30 * time.Second,
		// Delivery, a few resends and the two clocks' difference, against an
		// hour of contract life.
		ContractExpirationMargin: 2 * time.Minute,
		// A continuous ping charges the one-byte minimum, a few hundred bytes
		// an hour; a transfer reaches this within a few round trips.
		ContractPrefetchMinUsedByteCount: kib(64),
		CompactContractHead:              true,
		// half a minute below ReceiveBufferSettings.IdleTimeout
		CompactContractHeadMaxQuietTime: 90 * time.Second,
		// Disabled until the 1/4/8-lane low-bar campaign selects a measured
		// default; toward a device with full receive memory 8 was worse than 0
		// (LOWBAR.md, 2026-12-24). Receivers always understand and advertise
		// bounded lanes, so a rollout can enable senders independently without
		// breaking legacy peers.
		LogicalDataLaneCount: 0,
		// a transfer's mark, as for the successor prefetch above
		LogicalLaneOpenByteCount: kib(64),
		ProtocolVersion:          DefaultProtocolVersion,
	}
	settings.WindowSizing = DefaultWindowSizing()
	settings.applyWindowSizingForMemoryTarget(memoryTargetByteCount)
	settings.ApplicationPacing = false
	return settings
}

// ApplyWindowSizing derives the hold from the surface.
//
// The hold has to move with the window or it becomes the binder the moment
// windows can grow: 2.5 MiB is 90 Mb/s at a 200 ms round trip, and the whole
// raise is inert above it. Deriving both from the same share also makes the
// window-under-hold relationship hold at every pair of budgets by
// construction, between peers that advertise; against a legacy sender,
// committed-prefix acknowledgement makes an overrun cost bandwidth rather than
// correctness, so no floor raise is needed anywhere.
//
// An honest limit, stated here rather than only in the design. A phone cannot
// reach the target on a long path within its budget, by arithmetic: one window
// at one gigabit per second on a 200 ms path is 29 MB framed against 25 MB for
// the whole process. At an 8 MiB receive share the plateau is 290 Mb/s at
// 200 ms, which is the target at 58 ms and below. That is acceptable because it
// fails visibly — the window equals the advertised capacity and the estimate
// names the term that bound it — rather than silently at a constant, which is
// the whole difference between this and what it replaces.
func (self *ReceiveBufferSettings) ApplyWindowSizing() {
	self.applyWindowSizingForMemoryTarget(MemoryBudget())
}

// Explicit construction uses its owner share for both hold and admission.
func (self *ReceiveBufferSettings) applyWindowSizingForMemoryTarget(memoryTargetByteCount ByteCount) {
	switch self.WindowSizing {
	case WindowSizingFromDelivery:
		if share := transferBudgetShareByteCountForTarget(memoryTargetByteCount); 0 < share {
			self.ReceiveQueueMaxByteCount = max(share, self.ReceiveQueueMinByteCount)
			if self.ReceiveQueueBudget == nil {
				self.ReceiveQueueBudget = NewTransferMemoryBudget(share)
			}
		}
		self.AdvertiseReceiveWindow = true
	default:
		self.AdvertiseReceiveWindow = false
	}
}

func DefaultReceiveBufferSettings() *ReceiveBufferSettings {
	// count headroom for the 256 complete messages one unreliable carrier
	// flight can reach (SendBufferSettings.UnreliableMaximumFlightMessageCount)
	return DefaultReceiveBufferSettingsWithBufferSize(256)
}

func DefaultReceiveBufferSettingsWithBufferSize(bufferSize int) *ReceiveBufferSettings {
	return defaultReceiveBufferSettingsWithMemoryTarget(bufferSize, MemoryBudget())
}

// Shared implementation keeps every non-memory default identical.
func defaultReceiveBufferSettingsWithMemoryTarget(bufferSize int, memoryTargetByteCount ByteCount) *ReceiveBufferSettings {
	settings := &ReceiveBufferSettings{
		MaxPeerSequenceCount: defaultPeerReceiveSequenceLimit,
		// one head of each of a busy provider's clients' lanes
		ImmediateHistoryMaxCount: defaultReceiveImmediateHistoryLimit,
		// see the fields' comments for how these were sized
		SuccessorPackMaxCount:     4,
		SuccessorPeerMaxByteCount: kib(32),
		SuccessorBudget:           NewTransferMemoryBudget(kib(256)),
		GapTimeout:                60 * time.Second,
		KeptRoomLookTimeout:       5 * time.Second,
		// at most the idle timeout of the data lanes and server-role
		// sequences a peer sends (SendBufferSettings.DataLaneIdleTimeout), so
		// this sequence has ended when that peer reopens one as a new head
		IdleTimeout:          120 * time.Second,
		SequenceBufferSize:   bufferSize,
		H1SequenceBufferSize: bufferSize,
		// Count headroom absorbs a flight of small tunnel packets. Retained
		// encoded Transfer bytes remain independently bounded, so large frames
		// cannot multiply the channel capacity into a memory spike.
		SequenceBufferByteCount:   kib(256),
		H1SequenceBufferByteCount: kib(256),
		// Keep the compatibility policy for dedicated per-sequence callers.
		// The canonical shared Client pump always uses zero-time admission so
		// a delayed callback cannot prevent independent ACK processing.
		ReliablePackHandoffTimeout: -1,
		// AckBufferSize: DefaultTransferBufferSize,
		// coalesce acks into a periodic cumulative head ack
		// without coalescing, every received message emits an ack frame, which
		// doubles the per-pair message volume on the relay path for one-way
		// streams and feeds resend storms under load. The window is far below
		// the resend floors (RttMinResendInterval 300ms / cold 2s), so it does
		// not affect resends; it does inflate measured rtt by up to 10ms,
		// which the RttScale headroom absorbs.
		AckCompressTimeout: defaultAckCompressTimeout,
		// End one compression wait early when a hole becomes provable to the
		// sender (this many later selective acks, its SelectiveAckGapThreshold)
		// or when a head ack advances past selectively acked items (a hole
		// filled). Written in sequence order, a partial batch can no longer
		// "prove" the neighbours of one hole lost. The in-order ack rate is
		// unchanged: a wake costs at most one extra write per interval.
		AckGapWakeSelectiveCount: 3,
		MinMessageByteCount:      ByteCount(1),
		// ResendAbuseThreshold: 4,
		// ResendAbuseMultiple:  0.5,
		MaxPeerAuditDuration: 60 * time.Second,
		// this includes transport reconnections
		WriteTimeout: 15 * time.Second,
		// per receive sequence (per peer), so scaled by the memory budget.
		// when a shared budget is set, the max acts as the per-sequence
		// borrow cap and the min as the guaranteed floor.
		ReceiveQueueMaxByteCount: MemoryTargetScaledByteCount(memoryTargetByteCount, mib(2)+kib(512), kib(320)),
		EvictionNotice:           true,
		ReceiveQueueMinByteCount: kib(320),
		// One bounded proof-only decode can restore contract authority for a
		// retained original even after ordinary RX capacity is exhausted.
		ReceiveHeadContractRepairByteCount: kib(16) + decodedPackOwnerQueueByteCount,
		// fourteen full H1 Packs of an in-order gap past a root cut a round trip
		ReceiveHeadRunMaxByteCount: kib(256),
		// none where it comes to less than one full H1 Pack; downloads on
		// a lossy link miss a larger room
		ReceiveGapFreeDivisor:      224,
		ReceiveGapFreeMinByteCount: kib(20),
		// above one complete H1 Pack, so a root limit cut to nothing
		// still leaves every sender a message per round trip
		AdvertisedReceiveWindowRootFloorByteCount: kib(16),
		AllowLegacyNack: true,
		// Four contracts cover the receive reorder window. Accepted successors
		// remain stored until activation; that transition trims predecessors
		// without closing the current contract or newer announcements.
		AcceptContractAhead:    true,
		MaxOpenReceiveContract: 4,
		ProtocolVersion:        DefaultProtocolVersion,
	}
	// A phone provider serves at most 16 sources at its nat
	// (natProviderSourceLimit), each with lane zero and a stream's head,
	// and eight more cover one explicit H1 source's data lanes or
	// retiring generations; a window client hears one provider, its nine
	// lanes and their companion heads. Nothing charges a sequence to a
	// ledger: its struct, Pack channels, ack window and two goroutines'
	// stacks retain 43-48 KiB, so 40 retain at most 1.9 MB, where the
	// default's 4096 allowed 160 MB.
	settings.MaxPeerSequenceCount = memoryTargetLowTierCount(memoryTargetByteCount, settings.MaxPeerSequenceCount, 40)
	// About one history for each lane of each source a phone provider
	// serves: tens, and 144 at its 16 sources' nine H1 lanes. A window
	// client has one for each lane of its one provider, whose return
	// stream sets DeliverImmediately on pure IP acks too, those of an
	// upload. 256 retain at most 0.9 MB (3.5 KiB each with 32 receipt
	// ranges, 2.2 KiB with a window's 18), where the default's 1024
	// retained 3.6 MB.
	settings.ImmediateHistoryMaxCount = memoryTargetLowTierCount(memoryTargetByteCount, settings.ImmediateHistoryMaxCount, 256)
	settings.WindowSizing = DefaultWindowSizing()
	settings.applyWindowSizingForMemoryTarget(memoryTargetByteCount)
	return settings
}

func DefaultForwardBufferSettings() *ForwardBufferSettings {
	// a default client's transfer queue depth (DefaultClientSettings)
	return DefaultForwardBufferSettingsWithBufferSize(32)
}

func DefaultForwardBufferSettingsWithBufferSize(bufferSize int) *ForwardBufferSettings {
	return &ForwardBufferSettings{
		IdleTimeout:        300 * time.Second,
		SequenceBufferSize: bufferSize,
		WriteTimeout:       15 * time.Second,
		// the receive side's MaxPeerSequenceCount and the send side's
		// MaxSequenceCount default
		MaxSequenceCount: defaultPeerReceiveSequenceLimit,
	}
}

type SendPack struct {
	TransferOptions

	// frame and destination is repacked by the send buffer into a Pack,
	// with destination and frame from the tframe, and other pack properties filled in by the buffer.
	// Frames normally carries a batch coalesced into ONE wire Pack (one sequence
	// number, one Ack). A logicalGroup is the explicit exception: it owns the
	// whole slice at one admission, then its SendSequence advances ordered
	// transport-bounded chunks without another routing decision. Frame is the
	// single-frame form; exactly one of Frame / Frames is set. See frameList.
	// Ownership: the pack owns the Frames slice (referenced asynchronously
	// until marshal) — the sender must not reuse its backing array, per the
	// message pool send-ownership rule.
	Frame  *protocol.Frame
	Frames []*protocol.Frame
	// The caller's budget as an absolute instant rather than a duration, so
	// every stage spends the same one (THROUGHPUTFIX §38.12). Zero means the
	// caller gave no bound. Without this the budget reset twice: a pack that
	// cleared admission then waited in the scheduler with no bound at all,
	// because the caller's timeout covered admission only, and the loop's
	// write then took the settings' full write timeout however much of the
	// caller's budget was already spent.
	deadline time.Time
	// Set by the sequence goroutine when this no-acknowledgement Pack waited
	// at a contract boundary for the receiver to acknowledge its next
	// contract (FILLFRACTION.md), so an expiry there is counted as one.
	contractHeld bool
	// Local scheduling fence; never encoded or used for byte admission.
	tcpOrderBarrier bool
	// logicalGroup marks Frames as one admission/completion unit. The owning
	// SendSequence may split it into ordered wire Packs at the transport-safe
	// frame/byte bounds without returning to Client routing or admission.
	logicalGroup bool
	// True only when this pinned partition used known-H1 enlargement. It
	// survives later shrink so an unknown replacement cannot inherit it.
	groupH1Known bool
	// The first frame serialization has not taken. Serialization takes a
	// chunk when it is called, so the cursor passes the chunk before the call.
	groupFrameIndex int
	groupCompletion *sendGroupCompletion
	// Set before serialization is called with this Pack's last frames: it
	// takes them and the Pack's records at the call. The Pack then owns only
	// itself, its admission slot and its prepared handoff.
	serialized bool
	// Cached before any logical-group prefix is serialized and returned.
	// Pure feedback may be passed only while its own immediate custody is full.
	pureTcpAck bool
	// First pin selected the independent non-H1 policy; later narrowing keeps it.
	groupPureTcpAckPolicy bool
	// The lower bits of the sequence number that it waits for at the line's bound
	// (passesWindowLine), zero for none; in spare flag padding.
	lineWaitsFor uint32
	// Logical-group chunk limits are pinned when the first chunk enters its
	// SendSequence. H1 can safely carry a larger WebSocket message; pinning
	// keeps completion accounting stable if carrier availability changes while
	// later chunks are still subject to resend-budget backpressure.
	groupChunkMaxFrames           int
	groupChunkMaxMessageByteCount ByteCount
	// singleFrame backs frameList for the common single-frame form so the
	// multi-frame generalization does not add one slice allocation to every
	// legacy send.
	singleFrame [1]*protocol.Frame
	// singleFrameValue is used by internal raw-frame senders whose frame has
	// exactly the SendPack lifetime. Embedding it fuses two escaping objects
	// into the one pack allocation without changing the public Frame API.
	singleFrameValue protocol.Frame
	Destination      Id
	IntermediaryIds  MultiHopId
	// called (true) when the pack is ack'd, or (false) if not ack'd (closed before ack)
	AckCallback AckFunction
	ackTarget   sendAckTarget
	ackValue    ByteCount
	// MessageByteCount is the enqueue-time observation retained for API
	// compatibility and diagnostics. Contract accounting must use
	// serializedMessageByteCount instead: Frame is asynchronous, and trusting
	// duplicated mutable metadata can terminate a sequence if a buggy caller
	// lets a borrowed frame escape its callback lifetime.
	MessageByteCount ByteCount
	Ctx              context.Context
	// ForceUnwrapped pins the wire frame to plaintext for the item's lifetime,
	// including retransmits. Used by session control messages (TLS handshake
	// bytes) that bootstrap the cipher: they must never be sent encrypted, since
	// the peer may not have completed its half of the handshake even after our
	// local cipher is established.
	ForceUnwrapped bool
	// joinsHandshake opens the pack's sequence, when it needs a new one,
	// without a new handshake (acquireForLogicalLaneSend): an identity proof
	// belongs to a handshake that is already made.
	joinsHandshake bool
	// Its flow went before everything else (sendPackScheduler.noteTurn).
	goesFirst bool
	// Written only by synchronous admission before an unsuccessful return.
	// Successful ownership transfer forbids the caller from inspecting it.
	admissionFailure sendAdmissionBoundary
	// EncryptionRole selects which per-peer session this pack uses, keying the
	// SendSequence so the roles run as distinct sequences: client (the default —
	// the client's own outbound data, whose handshake it initiates/restarts) or
	// server (EncryptedControl carriers and server-session replies, which never
	// restart the handshake).
	EncryptionRole sequenceTlsRole
	// EncryptionCompanion is the per-peer session identity companion this pack
	// uses — keys the SendSequence and its session, distinct from
	// `TransferOptions.CompanionContract` (the contract it rides; the two differ
	// only for a server-role EncryptedControl reply carrier).
	EncryptionCompanion bool
	// logicalLane is selected by SendBuffer immediately before sequence lookup.
	// An explicit TransferKey reproduces a received lane; otherwise a negotiated
	// peer and valid schedulingKey select one bounded hashed data lane.
	logicalLane         uint32
	logicalLaneExplicit bool
	// rawPool is set only on the Packs a Client makes for its own sends
	// (Client.takeSendPack), which no caller sees. The pack returns to this
	// bounded pool after its frames have been synchronously serialized (or the
	// queue rejects it); the ownership of a SendPack a caller built is
	// unchanged.
	rawPool chan *SendPack
	// Optional NoAck observation travels independently from Ack callback/target
	// and is consumed by the first route-write attempt only.
	noAckObserver func(NoAckSendObservation)
	noAckClientId Id
	noAckToken    uint64
	// Optional all-Pack lifecycle observation follows this original Pack
	// through coalescing and terminal Ack/error disposition.
	lifecycleObserver            func(SendPackLifecycleObservation)
	lifecycleClientId            Id
	lifecycleToken               uint64
	lifecycleMessageType         protocol.MessageType
	lifecycleUpstreamRecoverable bool
	lifecycleHealthProbe         bool
	// retainAfterAckTimeout transfers the only recoverable copy to Transfer.
	// Its serialized resend item remains owned until peer Ack or lifecycle
	// cancellation instead of becoming a silent loss at the ordinary deadline.
	retainAfterAckTimeout  bool
	transportWriteObserver func(TransportType)
	// schedulingKey is local-only pre-sequence metadata. Its exact five-tuple is
	// never put on the wire; after negotiation only its bounded lane hash enters
	// the sequence identity. It is cleared when this Pack is recycled.
	schedulingKey sendSchedulingKey
	// admission is non-nil while this original Pack occupies one bounded
	// pre-sequence slot, including while a logical group is between chunks.
	admission    *sendPackAdmission
	admissionKey sendSchedulingKey
	// it holds that slot together with the other datagrams of its flow
	sharesPlace bool
	// what the Pack holds while it waits, counted in its admission's ledger
	// while it holds the slot (countQueued)
	queuedByteCount ByteCount
	// the bytes of its messages, while they count in the lane's uploadRoom
	waitingByteCount int32
	// set while a packet of the tunnel waits at admission without a slot
	// of it (enterBeyondPlaces): the bound it counts in
	tunnelPackBound *tunnelPackBound
	// set while a Pack of an upload waits in line for a slot (enterUploadLine):
	// the bound it counts in, the app's bytes in it, and those of its messages
	uploadLineBound            *uploadLineBound
	uploadLineByteCount        int32
	uploadLineMessageByteCount int32
	uploadLinePacketCount      int32
	// what a ready offer let in past a root cut for this Pack
	// (takeNextMessageOffer)
	nextMessageClaim nextMessageClaim
}

func (self *SendPack) ackRecord() sendAckRecord {
	return sendAckRecord{
		callback:               self.AckCallback,
		target:                 self.ackTarget,
		value:                  self.ackValue,
		lifecycle:              self.lifecycleRecord(),
		retainAfterAckTimeout:  self.retainAfterAckTimeout,
		noBudget:               self.NoBudget,
		deliverImmediately:     self.DeliverImmediately,
		transportWriteObserver: self.transportWriteObserver,
	}
}

// The immutable lifecycle identity follows this Pack into the send item.
func (self *SendPack) lifecycleRecord() sendPackLifecycleRecord {
	return sendPackLifecycleRecord{
		observer:            self.lifecycleObserver,
		clientId:            self.lifecycleClientId,
		destinationId:       self.Destination,
		token:               self.lifecycleToken,
		ackRequired:         self.Ack,
		messageType:         self.lifecycleMessageType,
		upstreamRecoverable: self.lifecycleUpstreamRecoverable,
		healthProbe:         self.lifecycleHealthProbe,
	}
}

// A Pack rejected before sequence ownership closes both remaining phases;
// the unsuccessful public send deliberately does not invoke its Ack callback.
func (self *SendPack) completeLifecycleWithoutRouteWrite(err error) {
	self.lifecycleRecord().withoutRouteWrite(err)
}

// Sequence-owned failure publishes the missing writer disposition only. Its
// Ack record remains the single owner of terminal callback publication.
func (self *SendPack) completeLifecycleFirstRouteWrite(err error) {
	self.lifecycleRecord().firstRouteWrite(err)
}

// The immutable route-write observation follows this pack through coalescing.
func (self *SendPack) noAckRecord() noAckSendRecord {
	return noAckSendRecord{
		observer:      self.noAckObserver,
		clientId:      self.noAckClientId,
		destinationId: self.Destination,
		token:         self.noAckToken,
	}
}

// Rejection and shutdown paths report the pack before returning its buffers.
func (self *SendPack) completeNoAck(err error) {
	self.noAckRecord().complete(err)
}

func (self *SendPack) invokeAck(err error) {
	self.ackRecord().invoke(err)
}

func (self *SendPack) releaseAdmission() {
	if self.admission == nil {
		self.queuedByteCount = 0
		self.nextMessageClaim.release()
		return
	}
	admission := self.admission
	self.admission = nil
	admissionKey := self.admissionKey
	self.admissionKey = sendSchedulingKey{}
	admission.memoryBudget.Uncount(self.queuedByteCount)
	self.queuedByteCount = 0
	if room := admission.uploadRoom; room != nil && self.waitingByteCount != 0 {
		room.waitingByteCount.Add(-int64(self.waitingByteCount))
		self.waitingByteCount = 0
		if admissionKey.upload {
			room.waitingUploadCount.Add(-1)
		}
	}
	self.nextMessageClaim.release()
	if self.uploadLineBound != nil {
		// it never got a slot
		self.leaveUploadLine()
		admission.leaveBeyond()
		return
	}
	if bound := self.tunnelPackBound; bound != nil {
		self.tunnelPackBound = nil
		admission.leaveBeyond()
		bound.release()
		return
	}
	if self.sharesPlace {
		self.sharesPlace = false
		admission.releaseShared(self.schedulingKey)
		return
	}
	admission.release(admissionKey)
}

// Counts what an admitted Pack holds while it waits for its sequence, until
// it gives up its slot (releaseAdmission), each object as the heap sizes it:
// the envelope, the list of its frames, each frame with the pool root of its
// message, and the group of packets it was made for, unless that counts itself
// for as long as it lives (parsedPacketGroup.countHeld). A stalled route holds a
// sequence's whole admission this way, and a no-acknowledgement Pack is
// charged for nothing else. A Pack the fast path writes never waits and is not
// counted. One whose sequence has no queue takes no slot: its bytes only count
// in the share it takes past a root cut (reserveNextRawGroup). The caller owns
// the Pack: this comes before its handoff.
func (self *SendPack) countQueued() {
	self.queuedByteCount = self.ownMemoryByteCount()
	if group, ok := self.ackTarget.(*parsedPacketGroup); ok {
		if group.countsHeld() {
			group.countHeld()
		} else {
			self.queuedByteCount += group.heldByteCount()
		}
	}
	if self.admission != nil {
		self.admission.memoryBudget.Count(self.queuedByteCount)
		if room := self.admission.uploadRoom; room != nil {
			self.waitingByteCount = int32(self.serializedMessageByteCount())
			room.waitingByteCount.Add(int64(self.waitingByteCount))
			if self.waitingByteCount != 0 && self.admissionKey.upload {
				room.waitingUploadCount.Add(1)
			}
		}
	}
}

// What has left of a group waits no longer: its message holds its room in the memory
// for unconfirmed ones. The rest of the group still waits, in the same place.
func (self *SendPack) leaveWaiting(byteCount ByteCount) {
	if self.waitingByteCount != 0 {
		self.waitingByteCount -= int32(byteCount)
		self.admission.uploadRoom.waitingByteCount.Add(-int64(byteCount))
	}
}

// What the Pack holds with its packet group, whichever of them counts it.
func (self *SendPack) queuedMemoryByteCount() ByteCount {
	byteCount := self.ownMemoryByteCount()
	if group, ok := self.ackTarget.(*parsedPacketGroup); ok {
		byteCount += group.heldByteCount()
	}
	return byteCount
}

// What the Pack holds without its packet group.
func (self *SendPack) ownMemoryByteCount() ByteCount {
	byteCount := HeapObjectByteCount(int(unsafe.Sizeof(*self))) +
		HeapObjectByteCount(cap(self.Frames)*int(unsafe.Sizeof((*protocol.Frame)(nil))))
	for _, frame := range self.frameList() {
		if frame == nil {
			continue
		}
		byteCount += messageHeapByteCount(frame.MessageBytes)
		if frame != &self.singleFrameValue {
			byteCount += HeapObjectByteCount(int(unsafe.Sizeof(*frame)))
		}
	}
	return byteCount
}

func (self *SendPack) releaseRaw() {
	// This is the terminal SendPack handoff. Release the pre-sequence slot and
	// clear every field before returning the object to its pool. A caller must
	// not read or write self after this call: another sender may immediately
	// acquire and initialize the same object.
	handoff := self.ackRecord().preparedHandoff()
	if handoff != nil {
		defer handoff.settle()
	}
	self.releaseAdmission()
	self.returnEnvelope()
}

// Returns the envelope of a Pack whose Client made it to the client's bounded
// pool, cleared, and nothing else: a refused send leaves its frames and
// records with its caller. As with releaseRaw, no one reads or writes self
// after this call.
func (self *SendPack) returnEnvelope() {
	if self.rawPool == nil {
		return
	}
	pool := self.rawPool
	*self = SendPack{}
	select {
	case pool <- self:
	default:
		// The explicit cap bounds retained memory; excess concurrent packs are
		// left for the GC rather than blocking the packet path.
	}
}

// These are storage-layout facts: the common completion records stay inline,
// and the bounded overflow arrays hold sixteen original owners. Grouping policy
// lives in each SendBufferSettings.ChunkSettings value.
const sendPackBatchMaxFrames = 2
const sendPackH1GroupMaxFrames = 16

const rawSendPackPoolCapacity = 8

type ReceivePack struct {
	// Only pre-admission waits observe the exact retired physical lane. Once
	// Pack takes ownership, closing that lane never revokes accepted work.
	carrier *receivePackCarrier
	// Client-relative monotonic ingress; zero means no timing provenance.
	receivedAtNanos  int64
	Source           TransferPath
	SequenceId       Id
	Pack             *protocol.Pack
	decodedOwner     *decodedPackOwner
	ReceiveCallback  ReceiveFunction
	MessageByteCount ByteCount
	// The message the Pack came in, when a caller hands it over with the Pack:
	// it stays, and is charged, as long as the Pack. The receive pump leaves it
	// nil, as it returns the message once the Pack is decoded.
	TransferFrameBytes []byte
	// The receive pump supplies the encoded length of the message here, after
	// returning it. Successful Pack admission makes it a logical queue
	// reservation; dequeue clears it. The packed flag distinguishes the
	// supplied length from capacity already reserved for the channel.
	sequenceQueueByteCount ByteCount
	// sequenceQueueBudgetByteCount is the independently selected aggregate
	// charge. Opt-in diagnostics can use the retained allocation computed by
	// receiveQueueByteCount; default mobile, desktop, and server paths retain
	// encoded-byte accounting. It is released with sequenceQueueByteCount.
	sequenceQueueBudgetByteCount ByteCount
	// sequenceQueueBudget is the optional aggregate budget reservation paired
	// with sequenceQueueBudgetByteCount. It is cleared at the same dequeue
	// boundary.
	sequenceQueueBudget *TransferMemoryBudget
	// Live original binding; all links and loans use the root admission lock.
	// ingressListNext leads through one of several lists. Only
	// transfer_receive_ingress.go follows it; its functions find the others.
	ingressSequence      *ReceiveSequence
	ingressListNext      *ReceivePack
	ingressLoanByteCount ByteCount
	TransportType        TransportType
	Ctx                  context.Context
	// EncryptionRole is the local per-peer session role that owns this inbound
	// stream — the complement of the sender's role, keying the ReceiveSequence
	// and the session it holds. Normal peer data (peer is the TLS client) maps
	// to our server session (the default); EncryptedControl carriers and
	// server-session replies map to our client session.
	EncryptionRole sequenceTlsRole
	// When the owner joined its sequence's others (receiveIngress.order).
	ingressOrder uint32
	// Unwrapped is true when the inbound TransferFrame arrived as plaintext (no
	// outer wrap). The ack for this pack (and any aggregated ack including it) is
	// sent plaintext to mirror, so a peer whose cipher isn't up yet isn't handed
	// a wrapped ack it can't open.
	Unwrapped bool
	// EncryptionCompanion is the local session identity companion that owns this
	// inbound stream (shared by both peers, not complemented). Derived from the
	// wire companion hint, the decrypting session, or the EncryptedControl;
	// defaults false. Keys the ReceiveSequence and its session.
	EncryptionCompanion    bool
	receiveMemoryOwned     bool
	sequenceQueueQuota     bool
	sequenceQueueReserved  bool
	heldHeadRepairEligible bool
	// Copied before publication; payload roots may return before the ingress
	// link is removed. Recovery must never classify those returned frames.
	receiveConsumerData bool
	// The decoder assigns Pack before acquiring the publication lock. Root
	// readers use this copied flag until the owner actually unlinks.
	receivePublishedReliable bool
}

// The owned-decoder envelope includes its pointer-bearing allocator header.
// A size-class regression control keeps that envelope within one KiB; copied
// payload roots and overflow frame objects are charged independently.
const decodedPackOwnerQueueByteCount = ByteCount(1024)

func addReceiveQueueByteCount(total ByteCount, value ByteCount) ByteCount {
	value = max(0, value)
	if ByteCount(math.MaxInt64)-value < total {
		return ByteCount(math.MaxInt64)
	}
	return total + value
}

// receiveQueueByteCount is the retained allocation charge after a Pack moves
// from the handoff channel into the reorder queue. MessageByteCount is only
// payload/contract accounting: every queued Pack holds one pooled root per
// decoded Frame, its owner object, and the message it came in if its caller
// handed that over (TransferFrameBytes).
func (self *ReceivePack) receiveQueueByteCount() ByteCount {
	if self == nil {
		return 0
	}
	if self.receiveMemoryOwned && self.decodedOwner != nil {
		return self.decodedOwner.receiveItem.QueueByteCount()
	}
	byteCount := MessagePoolRootByteCount(self.TransferFrameBytes)
	if self.Pack != nil {
		for _, frame := range self.Pack.Frames {
			if frame != nil {
				byteCount = addReceiveQueueByteCount(
					byteCount,
					MessagePoolRootByteCount(frame.MessageBytes),
				)
			}
		}
		if frame := self.Pack.ContractFrame; frame != nil {
			byteCount = addReceiveQueueByteCount(
				byteCount,
				MessagePoolRootByteCount(frame.MessageBytes),
			)
		}
	}
	if self.decodedOwner != nil {
		byteCount = addReceiveQueueByteCount(byteCount, self.decodedOwner.metadataQueueByteCount())
	}
	return max(1, max(byteCount, self.MessageByteCount))
}

func (self *ReceivePack) messagePoolReturn() {
	if self == nil {
		return
	}
	// Capture and clear the outer frame before releasing decodedOwner. In the
	// owned hot path this ReceivePack is embedded in that owner, which can be
	// taken and reset by another decoder as soon as release returns.
	transferFrameBytes := self.TransferFrameBytes
	self.TransferFrameBytes = nil
	if self.decodedOwner != nil {
		owner := self.decodedOwner
		// Keep the intrusive identity readable until real return unlinks it.
		if !self.receiveMemoryOwned {
			self.decodedOwner = nil
		}
		MessagePoolReturn(transferFrameBytes)
		owner.release()
		return
	}
	returnDecodedPackMessageBytes(self.Pack)
	self.Pack = nil
	MessagePoolReturn(transferFrameBytes)
}

type ForwardPack struct {
	Destination        TransferPath
	TransferFrameBytes []byte
	Ctx                context.Context
}

type TransferOptions struct {
	// NoBudget is trusted local producer policy. It excludes this send's
	// protocol state from application-memory and data-window admission; it
	// changes neither delivery ownership, ACKs nor wire/authentication rules.
	// Receivers determine their own exemption from actual decoded contents.
	NoBudget bool
	// Requests reliable unordered application delivery. ACKs and retries remain
	// enabled; older receivers may keep their ordinary ordered behavior.
	DeliverImmediately bool
	// items can choose to not be acked
	// in this case, the ack callback is called on send, and no retry is done
	// when false, items may arrive out of order amongst un-acked sequence neighbors
	Ack bool
	// use a companion contract
	// a companion contract replies to an existing contract
	// using this option limits the destination to clients that have an active contract to the sender
	CompanionContract bool
	// force contract streams, even when there are zero intermediaries
	ForceStream bool
	// NetworkPeer selects the bounded no-escrow Network contract policy. It is
	// deliberately independent of ForceStream: public direct streams may use
	// ForceStream but must retain ordinary escrow sizing and expiry.
	NetworkPeer bool
}

func DefaultTransferOpts() TransferOptions {
	return TransferOptions{
		Ack:               true,
		CompanionContract: false,
		ForceStream:       false,
		NetworkPeer:       false,
	}
}

type transferOptionsSetAck struct {
	Ack bool
}

func NoAck() transferOptionsSetAck {
	return transferOptionsSetAck{
		Ack: false,
	}
}

type transferOptionsSetCompanionContract struct {
	CompanionContract bool
}

func CompanionContract() transferOptionsSetCompanionContract {
	return transferOptionsSetCompanionContract{
		CompanionContract: true,
	}
}

type transferOptionsSetForceStream struct {
	ForceStream bool
}

// transportWriteOption is an internal logical-traffic observer. It fires once
// after the Pack's first successful physical route write, including a later
// resend when the initial route attempt failed.
type transportWriteOption struct {
	observer func(TransportType)
}

// sendPackRecoveryOption is internal ownership metadata. UpstreamRecoverable
// describes the caller before admission for lifecycle measurement. A retained
// Pack moves its only recoverable bytes into Transfer on admission, so its
// bounded resend item must live until peer Ack or lifecycle cancellation.
type sendPackRecoveryOption struct {
	upstreamRecoverable   bool
	retainAfterAckTimeout bool
}

// Only the qualification-probe producer supplies this observation marker.
// TCP qualification groups can also retain the singleton queue deadline.
type sendPackHealthProbeOption struct {
	expireGrouped bool
}

// A send option naming the `sendAckTarget` of the Pack, for callers whose
// entry point takes an `AckFunction`. A target takes precedence over the
// callback in `sendAckRecord.invoke`.
type sendAckTargetOption struct {
	target sendAckTarget
}

func observeTransportWrite(observer func(TransportType)) transportWriteOption {
	return transportWriteOption{observer: observer}
}

func ForceStream() transferOptionsSetForceStream {
	return transferOptionsSetForceStream{
		ForceStream: true,
	}
}

type transferCtx struct {
	Ctx context.Context
}

func Ctx(ctx context.Context) transferCtx {
	return transferCtx{
		Ctx: ctx,
	}
}

type ClientSettings struct {
	// Optional lifecycle-only memory accounting. Nil leaves it disabled. The
	// pointer is captured at construction; do not mutate settings concurrently.
	MemoryOwnerLedger *TransferMemoryOwnerLedger
	// Optional payload lifetime charges; nil disables packet-path accounting.
	// Captured at construction independently from the worker ledger above.
	PayloadOwnerLedger *TransferPayloadOwnerLedger
	// Optional per-peer evidence of what each peer negotiates on the wire: the
	// end-to-end session's key exchange and seal, and receive window
	// advertisement on its acknowledgements (see PeerCapabilityRecorder).
	// Nil, the default, records nothing. Captured at construction; clients of
	// one owner may share it. It never changes behaviour: whether an
	// end-to-end session is attempted is `EncryptionSettings.Mode`.
	PeerCapabilityRecorder *PeerCapabilityRecorder
	// Opt-in diagnostic counters only; no packet policy depends on this flag.
	EnableAckRouteWriteDiagnostics bool
	// Set by a multi-client window before construction, never by packet callbacks.
	ackRouteWriteFailureOwner *ackRouteWriteFailureCounters
	// The owner's evidence about the device's own link, which the exit timers
	// of a window client read (transfer_link_evidence.go). Set by a
	// multi-client window before construction; nil keeps wall-time timers.
	linkEvidence linkEvidenceFunction
	// A gap between a carrier's reads longer than this ends its run of reads,
	// so the carrier no longer counts as delivering
	// (transfer_route_carrier_receive.go). Set by a multi-client window before
	// construction (MultiClientSettings.CarrierReceiveRunBreak); non-positive
	// leaves the carrier's reads out of the exit timers.
	carrierReceiveRunBreak time.Duration
	// Failed recovery attempts are bounded independently on each receive
	// route, including the fallback reader. Zero values use the defaults.
	RouteRecoverySettings RouteRecoverySettings
	// The platform's clock the client judges signed deadlines on (contract
	// deadlines, a resident move's times; platform_clock.go), and that its
	// create-contract answers are measured into. Clients of one process share
	// one: an app's provider, which takes contracts but makes none until it
	// carries traffic, judges on what its window clients measured. Nil gives
	// the client a clock of its own.
	PlatformClock *PlatformClock

	SendBufferSize    int
	ForwardBufferSize int
	// bounds each wait of the receive loop on the client's routes. A read
	// that times out returns no frame and the loop reads again, so a timeout
	// only adds a timer per inbound frame and a wake per interval; context
	// cancellation and route changes end a wait without one. Negative, the
	// default, waits with no timeout.
	ReadTimeout   time.Duration
	BufferTimeout time.Duration
	// if 0, the client will not send control pings
	ControlPingTimeout time.Duration
	// Whether the client sends `PeerAudit` frames to the platform's
	// out-of-band control: one per receive sequence every
	// `ReceiveBufferSettings.MaxPeerAuditDuration`, on a verified stream
	// change and at its exit, one per malformed inbound transfer frame, and
	// one per `ReportAbuse`. No platform has ever read one, and it answers
	// them empty without authenticating them (server CPUOPT3 D3). False, the
	// default, sends none and keeps no audit; local policy verdicts and their
	// counters are unaffected. A future consumer turns them back on here.
	SendPeerAudits bool
	// NetworkQualityNotificationRetryInterval is how long the client waits
	// before it tries again to send the network quality notifications that
	// its peers' send queues had no room for. The notifications are hints, so
	// a short pause that lets a full queue drain is enough. Non-positive does
	// not retry: they wait for the next quality change.
	NetworkQualityNotificationRetryInterval time.Duration
	// SkipNetworkQualityListener leaves this client out of the process-wide
	// list that NetworkQualityChanged calls (AddNetworkQualityChangeListener).
	// Only the clients of a device hear that device's network quality change,
	// and every add and remove clones the whole list, so a process holding
	// many clients that never hear one (a server's residents) skips it. The
	// client still sends and receives its peers' quality notifications. False,
	// the default, registers.
	SkipNetworkQualityListener bool
	// CloseSequencesMaxPendingCount bounds the contract and peer ids from the
	// platform's CloseSequences that wait for the client's close worker. Ids
	// past it are dropped and counted, and their contracts close as they did
	// before the message: at the platform's expiry sweep. Non-positive drops
	// every id.
	CloseSequencesMaxPendingCount int

	// Log, when set, is used by the client and all nested components
	// (propagated to nested settings `Log` fields that are nil).
	// nil resolves to `DefaultLogger()`. See log.go.
	Log Logger

	SendBufferSettings      *SendBufferSettings
	ReceiveBufferSettings   *ReceiveBufferSettings
	ForwardBufferSettings   *ForwardBufferSettings
	ContractManagerSettings *ContractManagerSettings
	StreamManagerSettings   *StreamManagerSettings
	PeerManagerSettings     *PeerManagerSettings
	WebRtcSettings          *WebRtcSettings
	EncryptionSettings      *EncryptionSettings

	// Retry pacing of the client's out-of-band control syncs (the provide
	// secret and processed key registrations). Nil uses
	// `DefaultControlSyncOobSettings()`. Each sync copies it at construction.
	ControlSyncOobSettings *ControlSyncOobSettings

	// ProviderStreamPolicy marks a top-level client whose P2P streams exist to
	// serve/relay provider traffic. Its stream manager applies provide-mode
	// reductions to every StreamOpen direction, including return/companion
	// streams left over from an old public contract. Leave false for ordinary
	// destination clients: their destination-only streams are outbound work
	// and must survive their return-traffic provide registration.
	ProviderStreamPolicy bool

	// ClientKeySeed, when set, is the long-lived Ed25519 client identity key
	// seed (`ed25519.NewKeyFromSeed`); must be `ed25519.SeedSize` (32) bytes.
	// When empty, `ClientKeyManager` generates a fresh seed. Persist the running
	// value (`Client.ClientKeyManager().Seed()`) and reload it on the next run
	// to keep the published `ClientKey` (and contract bindings to it) stable
	// across process lifetimes.
	ClientKeySeed []byte

	// Require processed platform registration before ClientKeyManager reports
	// readiness. The real ApiOutOfBandControl returns controller/storage errors;
	// custom delivery-only control implementations must leave this disabled.
	ClientKeyRegistrationRequired bool

	// Keep the identity key local: ClientKeyManager sends no `ClientKey`
	// control, so the platform holds no registration and `/key/<client_id>`
	// has no key for this client. Only for a client whose key nothing reads:
	// no required registration, no close-report domain and encryption off.
	// Any of those outranks it: construction logs an error and publishes
	// anyway. The zero value publishes.
	SkipClientKeyPublication bool

	// Publish the Ed25519 key without the post-quantum identity key beside it
	// (`ClientKey.post_quantum_key`, PQ-IDENTITY.md §3.1). For a client no peer
	// asks to prove a post-quantum identity, such as a window client, whose
	// providers verify it with Ed25519 only: it saves the 7.3 KB binding and its
	// ML-DSA signing on every registration. The platform then lists no
	// post-quantum key for the client, so a peer that checks post-quantum
	// identity reads it as classical, or refuses it in strict mode. A client
	// whose encryption sessions are off never publishes the key. The zero value
	// publishes.
	SkipPostQuantumKeyPublication bool
	// What the derivation of the post-quantum identity key for a registration
	// counts in the API share of its api control's ledger while it runs
	// (ClientKeyManager.postQuantumKeys, net_http_api_memory.go): the
	// ML-DSA-87 key expanded from the seed and its binding signed, on the
	// publication's goroutine before its request, and the larger encodings
	// of the registration that carries the 10-KB key and binding, beside the
	// request's own charge. 256 KiB: on the iOS settings a post-quantum
	// registration allocated 307-342 KB against an Ed25519 one's 44-53 KB,
	// 209 KB of it the derivation (memory_bound_scratch_control_test.go,
	// 2026-12-17). Small work: counted, never refused or held for the share
	// (owner 2026-12-19: count all, limit the big); an exit's setup covers
	// its own. A control that is no api control counts nothing. Non-positive
	// counts nothing.
	PostQuantumKeyMemoryByteCount ByteCount

	// Keep the platform's ObservedAddresses out of the process's provider-local
	// guard (transfer_observed_addresses.go): the address the platform sees
	// this client's transports at is not this host's, as for a client whose
	// egress is a proxy, whose transports the platform sees at the proxy. The
	// guard is process wide and each client's message replaces it, so taking
	// them would let a proxied client replace this host's own public address
	// in the guard every provider policy of the process reads, a direct
	// provider's exit and extender forward included. The sdk sets it for every
	// client of a space whose egress is a proxy. The zero value takes them.
	SkipObservedAddresses bool

	ProtocolVersion int

	DefaultTransferOpts TransferOptions

	// Nil test barrier exposes the exact point where CloseAndWait has closed the
	// client and is about to join its reader tree.
	beforeRunDoneWaitForTest func()
	// Nil test barrier pauses loopback cleanup after delivery but before its
	// SendPack returns message-pool ownership.
	beforeLoopbackReleaseForTest func()
	// Nil test barrier pauses the actual client-key publisher after readiness,
	// before it publishes or skips publication.
	beforeClientKeyPublishForTest func()
	// Nil test barrier pauses NewClientWithTag once every part of the client is
	// built, just before the client joins the process-wide network quality list.
	beforeNetworkQualityListenForTest func()
	// The provider-local snapshot the platform's ObservedAddresses feed
	// (transfer_observed_addresses.go). Nil, outside tests, is the process
	// snapshot every provider policy reads.
	providerLocalNetworksForTest *providerLocalNetworks

	// TransportDelay, when set, offers the per-message delay header on this
	// client's P2P streams as the active side, while the client's edges
	// accept it on its platform connections (DELAY.md §6.1). A passive side
	// accepts an offer regardless, stamping and echoing only. Nil offers
	// nothing; only non-provider window clients set it (D3).
	TransportDelay *TransportDelaySettings
}

// MinimumMessageLenLimit returns the smallest per-transport framer
// `MaxMessageLen` (and receive-side caps, e.g. `websocket.SetReadLimit`) the
// runtime can reliably operate under. Below it, the per-peer handshake can
// deadlock: the TLS server flight ships as one large `EncryptedControl{Handshake}`
// Pack, and if any hop's framer rejects it as oversized the stream closes
// mid-handshake, the retransmit re-sends the same oversized pack, and both sides
// time out.
//
// Full-carrier measurements with the active TLS profile (TLS 1.3,
// X25519MLKEM768 hybrid group, ephemeral ECDSA P-256 cert, mTLS) produce
// 4,946–4,950-byte H1 messages after the encryption and protocol wraps. The
// integrated carrier measurement is the admission baseline; component-only
// TLS estimates do not include every byte emitted by the current sender.
//
// Production captured a 9,124-byte carrier after the original 8-KiB floor was
// deployed. Keep the ordinary H1 data class at 4 KiB, but admit handshakes at
// the bounded 16-KiB transport ceiling. Messages above the 8-KiB pool class
// remain unpooled, so this admission floor does not permanently multiply the
// ordinary message-pool footprint. Tests and embedded callers should plumb it
// through their framer caps (and matching receive-side limits):
//
//	settings.FramerSettings.MaxMessageLen = max(yourValue, int(client.MinimumMessageLenLimit()))
func (self *ClientSettings) MinimumMessageLenLimit() ByteCount {
	return ByteCount(16 * 1024)
}

// An immutable, lock-free view of receive-pump admission loss. Pack bytes are
// application message bytes, not encoded carrier bytes. Counters are monotonic
// for the lifetime of one Client.
type ClientReceiveStatsSnapshot struct {
	ReceiveDecodeReservedByteCount ByteCount
	ReceiveDecodePressureDropCount uint64
	// Frames a direct peer (P2P) route delivered that named the platform, this
	// client, or a source other than the peer the route is bound to, dropped
	// as forged.
	ForgedSourceDropCount           uint64
	PackHandoffDropCount            uint64
	PackHandoffDropByteCount        uint64
	PackHandoffWaitCount            uint64
	PackHandoffWaitSuccess          uint64
	PackHandoffMaxCount             uint64
	PackHandoffMaxByteCount         uint64
	PackHandoffSaturationCount      uint64
	PackHandoffDepthGrowCount       uint64
	PackHandoffDeepenedFlows        uint64
	PackHandoffAdaptiveMaxDepth     uint64
	PackHandoffAdaptiveMaxByteCount uint64
	// These two stages contribute to PackHandoffDropCount. DecodeOwner records
	// offers that could not acquire a retained decode owner. Final records
	// decoded Packs refused by the zero-wait receive pump.
	PackHandoffDecodeOwnerRefusalCount uint64
	PackHandoffFinalRefusalCount       uint64
	// Zero-wait H1 DATA offers that ended at the count or local byte limit.
	// The count check runs first. Successful adaptive growth has no refusal.
	H1PackCountLimitRefusalCount     uint64
	H1PackLocalByteLimitRefusalCount uint64
	// ReceiveQueueDropCount and ReceiveQueueDropByteCount are arrivals the
	// receive queue could not admit: it held ReceiveQueueMaxByteCount and
	// the arrival sat above everything in it, so nothing could be evicted to
	// fit. That is the drop FLIGHTGATEFIX §34.2 identifies as what destroys
	// the acknowledgements a lane proof depends on, and until now it was
	// visible only as a log line. Observation only.
	ReceiveQueueDropCount     uint64
	ReceiveQueueDropByteCount uint64
	// ReceiveQueueEvictionCount and ReceiveQueueEvictionByteCount are items
	// the hold already held and removed to admit an earlier arrival. A drop is
	// an arrival refused and an eviction is a promise withdrawn: the sender was
	// told the item was received, and a selective acknowledgement leases the
	// item for SelectiveAckTimeout rather than releasing it, so until the
	// eviction notice reaches the sender those bytes are invisible to every
	// resend path. Until this counter existed the drop count was the only
	// reading of hold pressure and it is a lower bound (THROUGHPUTFIX §37.16).
	// Under the committed-prefix policy this must stay at zero: an
	// acknowledged item is never discarded, which is the whole of what the
	// policy buys over plain eviction.
	ReceiveQueueEvictionCount     uint64
	ReceiveQueueEvictionByteCount uint64
	// Items evicted while still held tentatively, which the sender was never
	// told had arrived. Not a withdrawal, so it costs the sender's resend
	// rather than a lease, and it is expected to be high against a sender that
	// overruns the hold.
	ReceiveQueueTentativeEvictionCount     uint64
	ReceiveQueueTentativeEvictionByteCount uint64
	// held items that crossed the boundary and were acknowledged
	ReceiveQueueCommitCount uint64
	// Acknowledgements withdrawn, with an eviction notice, because a missing
	// predecessor of an acknowledged item arrived larger than every Pack the
	// commitment sized its reservation from. Each is also an eviction above.
	// The reservation makes this zero unless a lost Pack is the largest of
	// its gap; it is the one way an acknowledged item still leaves the hold.
	// With EvictionNotice off a withdrawal could not be announced, so none is
	// made: the predecessor is refused, which counts once here and as a drop.
	ReceiveQueueCommitShortfallCount uint64
	// acknowledged held items a closing sequence withdrew by eviction notice
	// before discarding them, so the sender resends instead of leasing them
	ReceiveQueueExitWithdrawCount uint64
	// no-acknowledgement Packs offered by a caller, handed to the write path,
	// and turned away by admission. Offered above written is the mode being
	// dropped under back pressure.
	SendNoAckOfferedCount uint64
	SendNoAckWriteCount   uint64
	SendNoAckRefusedCount uint64
	// no-acknowledgement packs discarded after admission, on a failed route
	// write or a contract that could not be created
	SendNoAckDiscardCount uint64
	// no-acknowledgement Packs written by the caller-side fast path, before
	// admission and outside the sequence goroutine (THROUGHPUTFIX §38.12).
	// Written above counts these too; this is the subset that never queued.
	SendNoAckFastPathWriteCount uint64
	// packs dropped because the caller's budget expired while they waited in
	// the pre-write queue
	SendPackDeadlineDropCount uint64
	// items put into the retention queue that expect no acknowledgement, which
	// must always be zero: that queue is retention and they have nothing to
	// retain
	ResendQueueUnackedItemCount uint64
	// evictions the notice could not carry, which are the ones that still cost
	// a sixty second lease
	ReceiveQueueEvictionNoticeOverflow uint64
	// Packs sent for immediate delivery that found no room for it, their
	// sequence's receipt ranges full most often, and were received in order.
	// The JSON key of this and the next is short for the sdk's diagnostic row,
	// which must fit a log line.
	ReceiveImmediateInOrderCount uint64 `json:"ImmediateInOrder"`
	// receive sequences a hole older than its gap timeout ended
	ReceiveGapTimeoutCount uint64 `json:"GapTimeouts"`
	// items a sender resent because the receiver told it they were evicted
	SendEvictionResendCount    uint64
	AckHandoffDropCount        uint64
	AckHandoffQueueFullCount   uint64
	AckHandoffMissCount        uint64
	AckHandoffWaitCount        uint64
	AckHandoffWaitSuccess      uint64
	AckRouteWriteCount         uint64
	AckRoutePriorityWriteCount uint64
	AckRouteWriteBlockedCount  uint64
	AckRouteWriteErrorCount    uint64
	AckRouteWriteWaitDuration  time.Duration
	AckRouteWriteMaxWait       time.Duration
	// FLIGHTGATEFIX §8: the ack path per carrier the answered Pack arrived on
	// (M2). Only carriers with at least one write appear.
	AckRouteWriteCountByTransport   map[TransportType]uint64
	AckRouteWriteWaitByTransport    map[TransportType]time.Duration
	AckRouteWriteTimeoutByTransport map[TransportType]uint64
	// Opt-in failure-only totals; the legacy carrier maps retain their meaning.
	// A failed attempt's carrier is a preference, not proof of a carrier write.
	AckRouteWriteFailures *AckRouteWriteFailureStatsSnapshot `json:",omitempty"`
}

// Fixed cause and wait evidence; independently read atomics are not a transaction.
type AckRouteWriteFailureStatsSnapshot struct {
	ErrorCount          uint64
	RouteTimeoutCount   uint64
	CallerCanceledCount uint64
	CallerDeadlineCount uint64
	SelectorClosedCount uint64
	OtherCount          uint64
	BlockedCount        uint64
	WaitDuration        time.Duration
	MaxWait             time.Duration
}

// Bounded per-owner storage. Recording is allocation-free and safe concurrently.
type ackRouteWriteFailureCounters struct {
	byKind             [transferWriteFailureOther]atomic.Uint64
	blockedCount       atomic.Uint64
	waitNanoseconds    atomic.Uint64
	maxWaitNanoseconds atomic.Uint64
}

// Records one error in exactly one cause bucket, including failures after retirement.
func (self *ackRouteWriteFailureCounters) record(kind transferWriteFailureKind, disposition transferWriteDisposition) {
	if self == nil {
		return
	}
	if kind <= transferWriteFailureNone || transferWriteFailureOther < kind {
		kind = transferWriteFailureOther
	}
	self.byKind[kind-1].Add(1)
	if disposition.failureInitiallyBlocked {
		self.blockedCount.Add(1)
		if 0 < disposition.failureWaitDuration {
			wait := uint64(disposition.failureWaitDuration)
			self.waitNanoseconds.Add(wait)
			updateAtomicMaximum(&self.maxWaitNanoseconds, wait)
		}
	}
}

// Allocates one fixed diagnostic snapshot only after an actual failed write.
func (self *ackRouteWriteFailureCounters) snapshot() *AckRouteWriteFailureStatsSnapshot {
	if self == nil {
		return nil
	}
	routeTimeout := self.byKind[transferWriteFailureRouteTimeout-1].Load()
	callerCanceled := self.byKind[transferWriteFailureCallerCanceled-1].Load()
	callerDeadline := self.byKind[transferWriteFailureCallerDeadline-1].Load()
	selectorClosed := self.byKind[transferWriteFailureSelectorClosed-1].Load()
	other := self.byKind[transferWriteFailureOther-1].Load()
	errorCount := routeTimeout + callerCanceled + callerDeadline + selectorClosed + other
	if errorCount == 0 {
		return nil
	}
	return &AckRouteWriteFailureStatsSnapshot{
		ErrorCount:          errorCount,
		RouteTimeoutCount:   routeTimeout,
		CallerCanceledCount: callerCanceled,
		CallerDeadlineCount: callerDeadline,
		SelectorClosedCount: selectorClosed,
		OtherCount:          other,
		BlockedCount:        self.blockedCount.Load(),
		WaitDuration:        time.Duration(self.waitNanoseconds.Load()),
		MaxWait:             time.Duration(self.maxWaitNanoseconds.Load()),
	}
}

// Custom writers retain their error identity; untyped errors remain explicitly unknown.
func transferWriteFailureFromError(err error) transferWriteFailureKind {
	switch {
	case err == nil:
		return transferWriteFailureNone
	case errors.Is(err, errTransferRouteWriteTimeout):
		return transferWriteFailureRouteTimeout
	case errors.Is(err, context.Canceled):
		return transferWriteFailureCallerCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return transferWriteFailureCallerDeadline
	default:
		return transferWriteFailureOther
	}
}

// ackTransportSlot maps a carrier type to a fixed counter slot so the ack hot
// path indexes an array instead of a map.
const ackTransportSlotCount = 6

func ackTransportSlot(transportType TransportType) int {
	switch transportType {
	case TransportTypeH1:
		return 1
	case TransportTypeH3:
		return 2
	case TransportTypeH3Dns:
		return 3
	case TransportTypeH3DnsPump:
		return 4
	case TransportTypeP2p:
		return 5
	}
	return 0
}

var ackTransportSlotTypes = [ackTransportSlotCount]TransportType{
	TransportTypeUnknown,
	TransportTypeH1,
	TransportTypeH3,
	TransportTypeH3Dns,
	TransportTypeH3DnsPump,
	TransportTypeP2p,
}

func updateAtomicMaximum(target *atomic.Uint64, value uint64) {
	for current := target.Load(); current < value; current = target.Load() {
		if target.CompareAndSwap(current, value) {
			return
		}
	}
}

// An immutable view of Transfer recovery writes and unreliable-carrier flight
// behavior. Counters are monotonic for one Client.
type ClientSendRecoveryStatsSnapshot struct {
	// The peers that acknowledged a message: those that showed that they may be
	// asked for messages this client had no room for
	// (transfer_receive_refused.go), and those that have not.
	PeerAskableCount    uint64
	PeerNotAskableCount uint64

	InitialWriteCount            uint64
	InitialFrameCount            uint64
	InitialMessageByteCount      uint64
	TimeoutResendWriteCount      uint64
	AckPendingResendPreemptCount uint64
	// Ordinary timeout firings rearmed while cumulative delivery advances:
	// reliable-lane deferrals and the unreliable flight's silence clock.
	TimeoutResendDeferCount uint64
	CarrierChangeWriteCount uint64
	// selective acknowledgements voided because the route that earned them was
	// retired (THROUGHPUTFIX §37.17 guard two)
	CarrierChangeSelectiveAckVoidCount uint64
	// items resent because the receiver told the sender it had evicted them
	// (THROUGHPUTFIX §37.16)
	SendEvictionResendCount uint64
	// THROUGHPUTFIX §39.1, counted rather than derived: successors announced
	// ahead of their data, announcements the receiver acknowledged, switches
	// onto an announced successor, and the subset of those switches that
	// happened before the announcement was acknowledged, which are the ones
	// that still promote. Announce less acknowledged is what is in flight;
	// switches less unacknowledged switches is what the change bought.
	ContractAheadAnnounceCount             uint64
	ContractAheadAcknowledgedCount         uint64
	ContractAheadSwitchCount               uint64
	ContractAheadUnacknowledgedSwitchCount uint64
	// FILLFRACTION.md: what no-acknowledgement Packs did at a contract
	// boundary. Advance counts the Packs that moved their sequence onto its
	// next contract themselves, by switching to an acknowledged successor or by
	// opening one; hold counts the Packs that then waited for the receiver to
	// acknowledge the contract they would ride; expired counts the held Packs
	// whose caller's budget ran out first, dropped unwritten. Promoted counts
	// the Packs carried on the acknowledged lane because their contract was
	// unacknowledged: after the change only a sequence's opening contract,
	// which no acknowledgement has introduced yet, promotes.
	NoAckContractAdvanceCount  uint64
	NoAckContractHoldCount     uint64
	NoAckContractExpiredCount  uint64
	NoAckContractPromotedCount uint64
	// FILLFRACTION.md. No-acknowledgement Packs charged to a contract's
	// headroom, the share above ContractFillFraction, while the next
	// contract's acknowledged introduction was in flight. Each is one that
	// would otherwise have waited at the boundary.
	NoAckContractHeadroomCount            uint64
	SelectiveGapWriteCount                uint64
	AckTailProbeWriteCount                uint64
	CumulativeProbeWriteCount             uint64
	RecoveryWriteErrorCount               uint64
	MissingContractWriteCount             uint64
	MissingContractRequestCount           uint64
	CompactRecoveryAckCount               uint64
	CompactRecoveryContractCount          uint64
	UnreliableFlowIsolationBypassCount    uint64
	UnreliableNoAckAdmissionBypassCount   uint64
	UnreliableFlowReserveSelectionCount   uint64
	UnreliableFlowReserveUseCount         uint64
	UnreliableFlightWaitCount             uint64
	UnreliableFlightWaitDuration          time.Duration
	UnreliableFlightMaximumWaitDuration   time.Duration
	UnreliableFlightGapCount              uint64
	UnreliableFlightTimeoutCount          uint64
	UnreliableFlightReductionCount        uint64
	UnreliableFlightMaximumByteCount      uint64
	UnreliableFlightMaximumLimitByteCount uint64
	UnreliableFlightMaximumMessageCount   uint64
	UnreliableFlightMaximumMessageLimit   uint64
	// FLIGHTGATEFIX §8. Send-loop iterations that waited on a full unreliable
	// flight while a route on a carrier that is not potentially unreliable had
	// channel capacity: the share of a stall that is the admission gate (M1).
	UnreliableFlightBlockedWithReliableCapacity uint64
	// Selective-gap recoveries whose missing item was acknowledged before the
	// gap resend was written: reordering read as loss (M3).
	UnreliableFlightGapReorderSuspected uint64
	// Ordinary RTO resends issued while the cumulative ack advanced within the
	// last scaled RTT: the spurious whole-window timeout cascade (M4).
	TimeoutResendWithRecentCumulativeProgress uint64
	// ReliableAdmissionWaitCount and ReliableAdmissionWaitDuration are how
	// often and how long a new Pack waited because the reliable lane
	// already held what it had shown it could carry, and
	// ReliableAdmissionByteLimitMinimum is the smallest bound that was
	// applied (FLIGHTGATEFIX §22). All three read zero where the bound is
	// inert, which is how the inertness claim is measured rather than
	// asserted.
	// SelectiveGapWritesOfDeferredItems attributes a scoreboard recovery to
	// the lane that carried the hole, counting only items whose own timeout
	// had already been deferred, indexed by gapHoleCarrier*. Those are the
	// recoveries the deferred retransmit declined to write and the
	// scoreboard wrote instead, which is the residue §23 needs attributed.
	// RouteGenerationChangeCount is how many route generations a sequence
	// saw, read beside the carrier-change writes.
	SelectiveGapWritesOfDeferredItems [gapHoleCarrierCount]uint64
	RouteGenerationChangeCount        uint64
	// LaneProbeWriteCount is how many retransmits were written as a silent
	// reliable lane's single probe, LaneProbeRideCount how many items rode
	// behind one instead of being rewritten themselves, and
	// LaneProvenTimeoutWriteCount how many were written because the item's
	// own route had acknowledged past it, which is an endpoint drop. Probes
	// also count in TimeoutResendWriteCount, so a campaign's total recovery
	// writes sees them (FLIGHTGATEFIX §27.4).
	// LaneHeadPromotionCount is how many times an acknowledgement moved a
	// lane's new oldest unacknowledged item forward to one probe round trip,
	// which is the interval a dropped batch then drains at, one position per
	// promotion (FLIGHTGATEFIX §34.3).
	LaneProbeWriteCount         uint64
	LaneProbeRideCount          uint64
	LaneProvenTimeoutWriteCount uint64
	LaneHeadPromotionCount      uint64
	// The longest stretch a reliable lane went without acknowledging
	// anything, and, at the first timer firing of that stretch, the resend
	// interval the timer read, how many items the sequence held, and how far
	// into the sequence's life the stretch began. These distinguish one
	// campaign seed from another independently of any candidate: §27.1
	// predicts the collapsing seed reads the smallest interval at onset.
	// No behaviour depends on them.
	// RouteUnacknowledgedDuration and RouteRetainedItemCount are independent
	// lifetime maxima of observed route silence and retained count, not current
	// values or necessarily observations from the same instant. Together they
	// make the exchange-h3 hang visible in a campaign
	// without a log dive: a route that has acknowledged nothing for the
	// whole of a workload while holding items their flow retains past their
	// acknowledgement timeout. Observation only; no behaviour depends on
	// either, and the decision to retire such a route belongs to the
	// multi-client rather than to the recovery path (FLIGHTGATEFIX §31).
	RouteUnacknowledgedDuration       time.Duration
	RouteRetainedItemCount            uint64
	ReliableLaneLongestAckGap         time.Duration
	ReliableLaneStallOnsetInterval    time.Duration
	ReliableLaneStallOnsetOutstanding uint64
	ReliableLaneStallOnsetOffset      time.Duration
	ReliableAdmissionWaitCount        uint64
	ReliableAdmissionWaitDuration     time.Duration
	ReliableAdmissionByteLimitMinimum uint64
	// Waits a send sequence started because the shared resend budget had no
	// room for what its own window would admit, with no other gate holding
	// it: one per wait, however long it lasts. A provider releases a silent
	// source under these (RemoteUserNatProviderSettings
	// .ReturnSendContendedAbandonTimeout).
	ResendBudgetRefusalCount uint64
	// Age of the newest acknowledgement of an item carried by an unreliable
	// lane; zero when none was ever acknowledged (feeds a lane watchdog, M6).
	UnreliableCarrierLastAckAge time.Duration
}

// The Transfer endpoint. All callbacks are wrapped to check for nil and
// recover from errors.
type Client struct {
	// Shared monotonic origin for compact local feedback timestamps.
	feedbackTimeBase time.Time
	ctx              context.Context
	cancel           context.CancelFunc

	// ClientSettings.PlatformClock, or the client's own. Nil in a client a
	// test builds by hand, which judges on the device clock.
	platformClock *PlatformClock

	// Path round trip and delivery shared by every sequence to a destination
	// (transfer_window_latency.go).
	pathLatencyLock sync.Mutex
	pathLatencies   map[Id]*pathLatencyState
	// When a frame from each peer last arrived, a monotonicTime (an
	// *atomic.Int64 by peer Id), for a client that follows peer progress
	// (transfer_peer_progress.go). Written by the receive pump.
	peerArrivals sync.Map

	clientId  Id
	clientTag string
	clientOob OutOfBandControl

	log Logger

	settings *ClientSettings
	// Paid transient decode capacity; no buffer or owner is retained here.
	receiveDecodeReservedByteCount atomic.Int64
	// What the receive pump of a client without encryption counts instead: the
	// one message it reads (prepareReceiveDecodeMemory). Only the pump uses it.
	receiveDecodeCountedByteCount  ByteCount
	receiveDecodeMemoryBudget      *TransferMemoryBudget
	receiveDecodePressureDropCount atomic.Uint64
	memoryOwnerLedger              *TransferMemoryOwnerLedger
	payloadOwnerLedger             *TransferPayloadOwnerLedger
	// from settings at construction; nil records nothing
	peerCapabilityRecorder *PeerCapabilityRecorder

	receiveCallbacks *CallbackList[ReceiveFunction]
	forwardCallbacks *CallbackList[ForwardFunction]
	// subprotocol codecs, raw listeners, pending queries and counters
	// (subprotocol.go); read lock-free by the receive path
	subprotocols *subprotocolRegistry
	// Cached method value used by every ReceivePack. Constructing
	// self.receive at the packet site allocates a closure per inbound pack.
	receiveCallback ReceiveFunction
	// Sticky after a provider is installed: its later closure must not turn
	// undeliverable reliable TCP into successful generic callback delivery.
	reliableProviderIngress atomic.Bool

	loopback chan *SendPack
	// rawSendPacks bounds reuse of the per-packet asynchronous envelope of the
	// client's sends, a raw frame's, a frame's and a group's (takeSendPack).
	// Objects are allocated lazily, and no more than eight are retained per
	// client after a burst.
	rawSendPacks chan *SendPack
	// Used only when the nil-by-default NoAck observer is configured.
	noAckSendToken atomic.Uint64
	// Used only when the nil-by-default all-Pack observer is configured.
	sendPackLifecycleToken atomic.Uint64
	// The shared receive pump remains nonblocking for H3/unknown. H1 may spend a
	// separately configured bounded wait after a queue fills; primitive counters
	// expose those rare waits and drops without a metrics handoff or hot log.
	receiveForgedSourceDropCount           atomic.Uint64
	receivePackHandoffDropCount            atomic.Uint64
	receivePackHandoffDropByteCount        atomic.Uint64
	receivePackDecodeOwnerRefusalCount     atomic.Uint64
	receivePackFinalRefusalCount           atomic.Uint64
	receivePackHandoffWaitCount            atomic.Uint64
	receivePackHandoffWaitSuccess          atomic.Uint64
	receivePackHandoffMaxCount             atomic.Uint64
	receivePackHandoffMaxByteCount         atomic.Uint64
	receivePackHandoffSaturationCount      atomic.Uint64
	receivePackHandoffDepthGrowCount       atomic.Uint64
	receivePackHandoffDeepenedFlowCount    atomic.Uint64
	receivePackHandoffAdaptiveMaxDepth     atomic.Uint64
	receivePackHandoffAdaptiveMaxByteCount atomic.Uint64
	h1PackCountLimitRefusalCount           atomic.Uint64
	h1PackLocalByteLimitRefusalCount       atomic.Uint64
	receiveQueueDropCount                  atomic.Uint64
	receiveQueueDropByteCount              atomic.Uint64
	receiveQueueEvictionCount              atomic.Uint64
	receiveQueueEvictionByteCount          atomic.Uint64
	receiveQueueTentativeEvictionCount     atomic.Uint64
	receiveQueueTentativeEvictionByteCount atomic.Uint64
	receiveQueueCommitCount                atomic.Uint64
	receiveQueueCommitShortfallCount       atomic.Uint64
	receiveQueueExitWithdrawCount          atomic.Uint64
	// A no-acknowledgement Pack asks for delivery out of sequence with no ack
	// and no retry, so it should never be queued behind a retransmit buffer it
	// will never occupy, and never dropped because one is full. Offered counts
	// what a caller handed in, written counts what reached the write path, and
	// refused counts what admission turned away. A forwarder that discards
	// traffic because a reliability buffer it does not use is full would be a
	// defect that looks like ordinary loss, so it needs a counter rather than
	// an inference.
	sendNoAckOfferedCount               atomic.Uint64
	sendNoAckWriteCount                 atomic.Uint64
	sendNoAckRefusedCount               atomic.Uint64
	sendNoAckDiscardCount               atomic.Uint64
	sendNoAckFastPathWriteCount         atomic.Uint64
	sendPackDeadlineDropCount           atomic.Uint64
	resendQueueUnackedItemCount         atomic.Uint64
	receiveQueueEvictionNoticeOverflow  atomic.Uint64
	receiveImmediateInOrderCount        atomic.Uint64
	receiveGapTimeoutCount              atomic.Uint64
	sendEvictionResendCount             atomic.Uint64
	peerAnsweredCount                   atomic.Uint64
	peerAskableCount                    atomic.Uint64
	receiveAckHandoffDropCount          atomic.Uint64
	receiveAckHandoffQueueFullCount     atomic.Uint64
	receiveAckHandoffMissCount          atomic.Uint64
	receiveAckHandoffWaitCount          atomic.Uint64
	receiveAckHandoffWaitSuccess        atomic.Uint64
	receiveAckRouteWriteCount           atomic.Uint64
	receiveAckRoutePriorityWriteCount   atomic.Uint64
	receiveAckRouteWriteBlockedCount    atomic.Uint64
	receiveAckRouteWriteErrorCount      atomic.Uint64
	receiveAckRouteWriteWaitNanoseconds atomic.Uint64
	receiveAckRouteWriteMaxWaitNanos    atomic.Uint64
	receiveAckRouteWriteFailures        *ackRouteWriteFailureCounters
	ackRouteWriteFailureOwner           *ackRouteWriteFailureCounters
	initialSendWriteCount               atomic.Uint64
	initialSendFrameCount               atomic.Uint64
	initialSendMessageByteCount         atomic.Uint64
	selectiveGapWriteCount              atomic.Uint64
	timeoutResendWriteCount             atomic.Uint64
	ackPendingResendPreemptCount        atomic.Uint64
	timeoutResendDeferCount             atomic.Uint64
	carrierChangeWriteCount             atomic.Uint64
	carrierChangeSelectiveAckVoidCount  atomic.Uint64
	// THROUGHPUTFIX §39.1
	contractAheadAnnounceCount             atomic.Uint64
	contractAheadAcknowledgedCount         atomic.Uint64
	contractAheadSwitchCount               atomic.Uint64
	contractAheadUnacknowledgedSwitchCount atomic.Uint64
	// FILLFRACTION.md
	noAckContractAdvanceCount           atomic.Uint64
	noAckContractHoldCount              atomic.Uint64
	noAckContractExpiredCount           atomic.Uint64
	noAckContractPromotedCount          atomic.Uint64
	noAckContractHeadroomCount          atomic.Uint64
	ackTailProbeWriteCount              atomic.Uint64
	cumulativeProbeWriteCount           atomic.Uint64
	recoveryWriteErrorCount             atomic.Uint64
	missingContractWriteCount           atomic.Uint64
	missingContractRequestCount         atomic.Uint64
	compactRecoveryAckCount             atomic.Uint64
	compactRecoveryContractCount        atomic.Uint64
	unreliableFlowIsolationBypassCount  atomic.Uint64
	unreliableNoAckAdmissionBypassCount atomic.Uint64
	unreliableFlowReserveSelectionCount atomic.Uint64
	unreliableFlowReserveUseCount       atomic.Uint64
	unreliableFlightWaitCount           atomic.Uint64
	unreliableFlightWaitNanoseconds     atomic.Uint64
	unreliableFlightMaximumWaitNanos    atomic.Uint64
	unreliableFlightGapCount            atomic.Uint64
	unreliableFlightTimeoutCount        atomic.Uint64
	unreliableFlightReductionCount      atomic.Uint64
	unreliableFlightMaximumBytes        atomic.Uint64
	unreliableFlightMaximumLimit        atomic.Uint64
	unreliableFlightMaximumMessages     atomic.Uint64
	unreliableFlightMaximumMessageLimit atomic.Uint64
	// FLIGHTGATEFIX §8: attribution counters. Atomic adds only.
	unreliableFlightBlockedWithReliableCapacity atomic.Uint64
	unreliableFlightGapReorderSuspected         atomic.Uint64
	timeoutResendWithRecentCumulativeProgress   atomic.Uint64
	selectiveGapWritesOfDeferredItems           [gapHoleCarrierCount]atomic.Uint64
	routeGenerationChangeCount                  atomic.Uint64
	laneProbeWriteCount                         atomic.Uint64
	laneProbeRideCount                          atomic.Uint64
	laneHeadPromotionCount                      atomic.Uint64
	laneProvenTimeoutWriteCount                 atomic.Uint64
	routeUnacknowledgedNanos                    atomic.Uint64
	routeRetainedItemCount                      atomic.Uint64
	reliableLaneLongestAckGapNanos              atomic.Uint64
	reliableLaneStallOnsetIntervalNanos         atomic.Uint64
	reliableLaneStallOnsetOutstanding           atomic.Uint64
	reliableLaneStallOnsetOffsetNanos           atomic.Uint64
	reliableAdmissionWaitCount                  atomic.Uint64
	reliableAdmissionWaitNanos                  atomic.Uint64
	reliableAdmissionByteLimitMinimum           atomic.Uint64
	unreliableCarrierLastAckNanos               atomic.Int64
	receiveAckRouteWriteCountByTransport        [ackTransportSlotCount]atomic.Uint64
	receiveAckRouteWriteWaitNanosByTransport    [ackTransportSlotCount]atomic.Uint64
	receiveAckRouteWriteTimeoutByTransport      [ackTransportSlotCount]atomic.Uint64

	// The destinations whose send sequences wait on the shared resend budget
	// alone, how many of their sequences each, and the notice of a sequence
	// starting such a wait (resendBudgetBoundChanged). A provider reads them
	// to tell a client the budget starves from one that holds it silently.
	resendBudgetContentionLock           sync.Mutex
	resendBudgetBoundDestinationIdCounts map[Id]int
	resendBudgetContentionMonitor        *Monitor
	resendBudgetRefusalCount             atomic.Uint64

	// set once by the provider of an exit (boundWindowsByLine)
	windowsBoundByLine atomic.Bool

	routeManager             *RouteManager
	contractManager          *ContractManager
	webRtcManager            *WebRtcManager
	streamManager            *StreamManager
	peerManager              *PeerManager
	sendBuffer               *SendBuffer
	receiveBuffer            *ReceiveBuffer
	forwardBuffer            *ForwardBuffer
	clientKeyManager         *ClientKeyManager
	encryptionSessionManager *EncryptionSessionManager
	signalDispatcher         *clientSignalDispatcher
	networkQuality           *clientNetworkQualityState
	sequenceCloser           *sequenceCloser

	// The receive gaps this client holds open from its peers, and its owner's
	// notice for one that times out (transfer_receive_gap.go).
	receiveGaps               receiveGapRegistry
	receiveGapTimeoutCallback atomic.Pointer[receiveGapTimeoutFunction]
	// The send holes this client's sequences hold open at their destinations
	// (transfer_send_hole.go).
	sendHoles sendHoleRegistry

	// ready is closed by NewClientWithTag right before it returns, once every
	// manager, buffer, callback, and the `run` loop are wired up, and the
	// client has joined the process-wide network quality list. See
	// ReadyNotify for the gating contract.
	ready chan struct{}
	// runDone closes after the main reader and both child workers have exited.
	// Close remains non-blocking; CloseAndWait is the opt-in lifecycle join.
	runDone chan struct{}
	// beforeRunDoneWaitForTest is nil outside deterministic lifecycle tests.
	beforeRunDoneWaitForTest func()
	// beforeLoopbackReleaseForTest is nil outside deterministic lifecycle tests.
	beforeLoopbackReleaseForTest func()

	// contractManagerUnsub func()
	webRtcManagerUnsub     func()
	streamManagerUnsub     func()
	peerManagerUnsub       func()
	sequenceCloserUnsub    func()
	observedAddressesUnsub func()
}

func NewClientWithDefaults(
	ctx context.Context,
	clientId Id,
	clientOob OutOfBandControl,
) *Client {
	return NewClient(
		ctx,
		clientId,
		clientOob,
		DefaultClientSettings(),
	)
}

func NewClient(
	ctx context.Context,
	clientId Id,
	clientOob OutOfBandControl,
	settings *ClientSettings,
) *Client {
	clientTag := clientId.String()
	return NewClientWithTag(ctx, clientId, clientTag, clientOob, settings)
}

func NewClientWithTag(
	ctx context.Context,
	clientId Id,
	clientTag string,
	clientOob OutOfBandControl,
	settings *ClientSettings,
) *Client {
	cancelCtx, cancel := context.WithCancel(ctx)
	log := loggerOrDefault(settings.Log)
	// nested components without a client reference resolve their own settings
	// `Log`. Propagate so a client-level logger covers the entire client
	// tree. Copy instead of writing through the caller's settings: the
	// caller may share them with concurrent client constructions (see the
	// platform transport framer settings for the same rule).
	if settings.WebRtcSettings != nil {
		var p2pSettings *P2pTransportSettings
		if settings.StreamManagerSettings != nil &&
			settings.StreamManagerSettings.StreamBufferSettings != nil {
			p2pSettings = settings.StreamManagerSettings.
				StreamBufferSettings.
				P2pTransportSettings
		}
		legacyOnly := p2pSettings != nil &&
			p2pSettings.DataPlaneMode == P2pDataPlaneModeLegacyOnly
		var dataPlaneStats *P2pDataPlaneStats
		if p2pSettings != nil {
			dataPlaneStats = p2pSettings.DataPlaneStats
		}
		if settings.WebRtcSettings.Log == nil ||
			(legacyOnly && settings.WebRtcSettings.EnableDatagramFastPath) ||
			settings.WebRtcSettings.DataPlaneStats != dataPlaneStats {
			copied := *settings
			webRtcCopied := *copied.WebRtcSettings
			if webRtcCopied.Log == nil {
				webRtcCopied.Log = log
			}
			if legacyOnly {
				// A legacy-only peer must not advertise a lane it will refuse to
				// receive. Otherwise an Auto peer selects fast asymmetrically.
				webRtcCopied.EnableDatagramFastPath = false
			}
			webRtcCopied.DataPlaneStats = dataPlaneStats
			copied.WebRtcSettings = &webRtcCopied
			settings = &copied
		}
	}
	platformClock := settings.PlatformClock
	if platformClock == nil {
		platformClock = NewPlatformClock(nil)
	}
	client := &Client{
		feedbackTimeBase:             time.Now(),
		platformClock:                platformClock,
		ctx:                          cancelCtx,
		cancel:                       cancel,
		clientId:                     clientId,
		clientTag:                    clientTag,
		clientOob:                    clientOob,
		log:                          log,
		settings:                     settings,
		memoryOwnerLedger:            settings.MemoryOwnerLedger,
		payloadOwnerLedger:           settings.PayloadOwnerLedger,
		peerCapabilityRecorder:       settings.PeerCapabilityRecorder,
		receiveCallbacks:             NewCallbackList[ReceiveFunction](),
		forwardCallbacks:             NewCallbackList[ForwardFunction](),
		subprotocols:                 newSubprotocolRegistry(),
		loopback:                     make(chan *SendPack),
		rawSendPacks:                 make(chan *SendPack, rawSendPackPoolCapacity),
		ready:                        make(chan struct{}),
		runDone:                      make(chan struct{}),
		beforeRunDoneWaitForTest:     settings.beforeRunDoneWaitForTest,
		beforeLoopbackReleaseForTest: settings.beforeLoopbackReleaseForTest,
	}
	if settings.EnableAckRouteWriteDiagnostics {
		client.receiveAckRouteWriteFailures = &ackRouteWriteFailureCounters{}
		client.ackRouteWriteFailureOwner = settings.ackRouteWriteFailureOwner
	}
	client.receiveCallback = client.receive

	// Every manager is owned by this client generation, not by the caller's
	// potentially process-long parent context. Using the parent here let
	// route/contract/stream/peer and ICE work survive Client.Close, overlap a
	// subsequent connect, and produce the macOS reconnect CPU/pause pattern.
	routeManager := newRouteManager(client.ctx, clientTag, log, settings.RouteRecoverySettings)
	routeManager.carrierReceiveRunBreak = settings.carrierReceiveRunBreak
	contractManager := NewContractManager(client.ctx, client, settings.ContractManagerSettings)
	webRtcManager := NewWebRtcManager(client.ctx, NewClientSignalSender(client), settings.WebRtcSettings)
	streamManager := NewStreamManager(client.ctx, client, webRtcManager, settings.StreamManagerSettings)
	peerManager := NewPeerManager(client.ctx, client, settings.PeerManagerSettings)
	// ClientKeyManager must precede EncryptionSessionManager — the latter holds
	// a reference to sign the published TLS cert
	// (`EncryptedKey.ClientKeySignedTlsCertificate`) and per-peer identity proofs.
	clientKeyManager, err := NewClientKeyManager(client.ctx, client)
	if err != nil {
		log.Errorf("[key]%s could not initialize client key: %s\n", client.ClientTag(), err)
		clientKeyManager = nil
	}
	encryptionSessionManager := NewEncryptionSessionManager(client.ctx, client, clientKeyManager, client.settings.EncryptionSettings)

	// client.contractManagerUnsub = client.AddReceiveCallback(contractManager.Receive)
	client.signalDispatcher, client.webRtcManagerUnsub =
		receiveSignalsFromClient(client, webRtcManager)
	client.peerManager = peerManager
	// Peer state must be applied before StreamOpen/StreamReset from the same
	// control batch. A Network-only provider uses that state to distinguish a
	// valid same-network endpoint from stale public provider work.
	client.peerManagerUnsub = client.AddReceiveCallback(peerManager.Receive)
	client.streamManagerUnsub = client.AddReceiveCallback(streamManager.Receive)
	client.sequenceCloser = newSequenceCloser(client)
	client.sequenceCloserUnsub = client.AddReceiveCallback(client.sequenceCloser.Receive)
	client.observedAddressesUnsub = client.AddReceiveCallback(client.receiveObservedAddresses)

	client.initBuffers(routeManager, contractManager, webRtcManager, streamManager, clientKeyManager, encryptionSessionManager)
	// host reports can't reach it yet: it joins their list at the end (listen)
	client.networkQuality = newClientNetworkQualityState(client)
	// Reserve before ready lets any sender/receiver consume the shared tree.
	client.prepareReceiveDecodeMemory(nil, int(settings.MinimumMessageLenLimit()))

	go func() {
		defer close(client.runDone)
		HandleError(client.run, cancel)
	}()

	if settings.beforeNetworkQualityListenForTest != nil {
		settings.beforeNetworkQualityListenForTest()
	}
	// Join the process-wide network quality list only now, with the client
	// fully built. A host reports network changes from its own thread at any
	// time, and each report reads client.networkQuality, so a client must not
	// be in the list before that field is set. A report that comes before the
	// ready mark below has no peers to tell yet, so nothing is sent early.
	client.networkQuality.listen()

	// Mark the client fully constructed: manager goroutines started above (e.g.
	// `publishEncryptedKey`, `providePing`) gate their first send on this so they
	// don't race the wiring above.
	close(client.ready)

	return client
}

// ReadyNotify returns a channel closed once `NewClientWithTag` has finished
// wiring the client (managers, callbacks, buffers, `run` loop). Any goroutine
// launched during construction must wait on it (or `ctx.Done()`) before its
// first send into the client's send path.
func (self *Client) ReadyNotify() <-chan struct{} {
	return self.ready
}

// Log is the logger used by this client and its nested components.
func (self *Client) Log() Logger {
	return self.log
}

func (self *Client) initBuffers(
	routeManager *RouteManager,
	contractManager *ContractManager,
	webRtcManager *WebRtcManager,
	streamManager *StreamManager,
	clientKeyManager *ClientKeyManager,
	encryptionSessionManager *EncryptionSessionManager,
) {
	self.routeManager = routeManager
	self.contractManager = contractManager
	self.webRtcManager = webRtcManager
	self.streamManager = streamManager
	self.clientKeyManager = clientKeyManager
	self.encryptionSessionManager = encryptionSessionManager

	// sendBuffer / receiveBuffer / forwardBuffer come first because
	// `EncryptionSessionManager` publishes its cert (via `EncryptedKey`)
	// at construction time, and the publish path goes through
	// `sendBuffer.Pack`.
	self.sendBuffer = NewSendBuffer(self.ctx, self, self.settings.SendBufferSettings)
	self.receiveBuffer = NewReceiveBuffer(self.ctx, self, self.settings.ReceiveBufferSettings)
	self.forwardBuffer = NewForwardBuffer(self.ctx, self, self.settings.ForwardBufferSettings)
}

func (self *Client) EncryptionSessionManager() *EncryptionSessionManager {
	return self.encryptionSessionManager
}

// unwrapFrame opens an outer-wrapped TransferFrame from `sourceId`. `roleHint`
// (the sender's session role; may be `SequenceRoleUnknown`) selects the
// complement local session to try first; `companionHint` (the sender's session
// companion; nil when the sender omitted it) further pins the exact companion
// session. With a role hint but no companion hint, both companion sessions of
// the complement role are tried; with no role hint, every per-peer session is
// tried. Each candidate session's ciphers are tried (established plus, briefly
// during a rekey, the prior established) until one authenticates. Returns the
// plaintext inner bytes and the local session role and companion that
// decrypted them (used as the receive sequence's role/companion). Wait-free:
// it never blocks the receive loop.
func (self *Client) unwrapFrame(sourceId Id, roleHint protocol.SequenceRole, companionHint *bool, wrapped []byte) ([]byte, sequenceTlsRole, bool, error) {
	if self.encryptionSessionManager == nil {
		return nil, sequenceTlsRoleServer, false, fmt.Errorf("encryption disabled")
	}
	// A wrapped frame can only be opened by the complement of the sender's
	// session role (the other local session is the opposite TLS direction
	// with a different key), so a present role hint narrows us to that role —
	// and a present companion hint pins exactly one session (Option 1). A role
	// hint without a companion hint leaves both companion sessions as
	// candidates. With no role hint — the sender omitted it for on-wire
	// anonymity — trial-decrypt against every per-peer session (Option 2).
	var ordered []*peerEncryptionSession
	if senderRole, ok := sequenceTlsRoleFromProtobuf(roleHint); ok {
		complement := senderRole.complement()
		if companionHint != nil {
			if s := self.encryptionSessionManager.Lookup(sourceId, complement, *companionHint); s != nil {
				ordered = append(ordered, s)
			}
		} else {
			ordered = self.encryptionSessionManager.sessionsForPeerRole(sourceId, complement)
		}
	} else {
		ordered = self.encryptionSessionManager.sessionsForPeer(sourceId)
	}
	if len(ordered) == 0 {
		return nil, sequenceTlsRoleServer, false, fmt.Errorf("no encryption session for peer %s", sourceId)
	}
	historyBlocked := false
	for _, session := range ordered {
		ciphers, admitted := session.decryptCiphers()
		if !admitted {
			historyBlocked = true
			continue
		}
		for _, cipher := range ciphers {
			if plaintext, err := cipher.Open(wrapped); err == nil {
				return plaintext, session.role, session.companion, nil
			}
		}
	}
	if historyBlocked {
		return nil, sequenceTlsRoleServer, false, errInboundKeyHistoryBlocked
	}
	return nil, sequenceTlsRoleServer, false, fmt.Errorf("no encryption session for peer %s could decrypt", sourceId)
}

// Local identity admission has not opened; this is not evidence of a lost cipher.
var errInboundKeyHistoryBlocked = errors.New("signed peer identity is not admitted")

func (self *Client) ClientKeyManager() *ClientKeyManager {
	return self.clientKeyManager
}

func (self *Client) RouteManager() *RouteManager {
	return self.routeManager
}

func (self *Client) ContractManager() *ContractManager {
	return self.contractManager
}

func (self *Client) ClientId() Id {
	return self.clientId
}

// The platform's clock this client judges signed deadlines on.
func (self *Client) PlatformClock() *PlatformClock {
	if self == nil {
		return nil
	}
	return self.platformClock
}

func (self *Client) ClientTag() string {
	return self.clientTag
}

// Reads independently updated counters without stopping receive processing.
// A snapshot taken during traffic may straddle one Pack update, so byte and
// message counts are consistent-enough telemetry rather than a transaction.
func (self *Client) ReceiveStats() ClientReceiveStatsSnapshot {
	snapshot := ClientReceiveStatsSnapshot{
		ReceiveDecodeReservedByteCount:         self.receiveDecodeReservedByteCount.Load(),
		ReceiveDecodePressureDropCount:         self.receiveDecodePressureDropCount.Load(),
		ForgedSourceDropCount:                  self.receiveForgedSourceDropCount.Load(),
		PackHandoffDropCount:                   self.receivePackHandoffDropCount.Load(),
		PackHandoffDropByteCount:               self.receivePackHandoffDropByteCount.Load(),
		PackHandoffDecodeOwnerRefusalCount:     self.receivePackDecodeOwnerRefusalCount.Load(),
		PackHandoffFinalRefusalCount:           self.receivePackFinalRefusalCount.Load(),
		PackHandoffWaitCount:                   self.receivePackHandoffWaitCount.Load(),
		PackHandoffWaitSuccess:                 self.receivePackHandoffWaitSuccess.Load(),
		PackHandoffMaxCount:                    self.receivePackHandoffMaxCount.Load(),
		PackHandoffMaxByteCount:                self.receivePackHandoffMaxByteCount.Load(),
		PackHandoffSaturationCount:             self.receivePackHandoffSaturationCount.Load(),
		H1PackCountLimitRefusalCount:           self.h1PackCountLimitRefusalCount.Load(),
		H1PackLocalByteLimitRefusalCount:       self.h1PackLocalByteLimitRefusalCount.Load(),
		PackHandoffDepthGrowCount:              self.receivePackHandoffDepthGrowCount.Load(),
		PackHandoffDeepenedFlows:               self.receivePackHandoffDeepenedFlowCount.Load(),
		PackHandoffAdaptiveMaxDepth:            self.receivePackHandoffAdaptiveMaxDepth.Load(),
		PackHandoffAdaptiveMaxByteCount:        self.receivePackHandoffAdaptiveMaxByteCount.Load(),
		ReceiveQueueDropCount:                  self.receiveQueueDropCount.Load(),
		ReceiveQueueDropByteCount:              self.receiveQueueDropByteCount.Load(),
		ReceiveQueueEvictionCount:              self.receiveQueueEvictionCount.Load(),
		ReceiveQueueTentativeEvictionCount:     self.receiveQueueTentativeEvictionCount.Load(),
		ReceiveQueueTentativeEvictionByteCount: self.receiveQueueTentativeEvictionByteCount.Load(),
		ReceiveQueueCommitCount:                self.receiveQueueCommitCount.Load(),
		ReceiveQueueCommitShortfallCount:       self.receiveQueueCommitShortfallCount.Load(),
		ReceiveQueueExitWithdrawCount:          self.receiveQueueExitWithdrawCount.Load(),
		SendNoAckOfferedCount:                  self.sendNoAckOfferedCount.Load(),
		SendNoAckWriteCount:                    self.sendNoAckWriteCount.Load(),
		SendNoAckRefusedCount:                  self.sendNoAckRefusedCount.Load(),
		SendNoAckDiscardCount:                  self.sendNoAckDiscardCount.Load(),
		SendNoAckFastPathWriteCount:            self.sendNoAckFastPathWriteCount.Load(),
		SendPackDeadlineDropCount:              self.sendPackDeadlineDropCount.Load(),
		ResendQueueUnackedItemCount:            self.resendQueueUnackedItemCount.Load(),
		ReceiveQueueEvictionByteCount:          self.receiveQueueEvictionByteCount.Load(),
		ReceiveQueueEvictionNoticeOverflow:     self.receiveQueueEvictionNoticeOverflow.Load(),
		ReceiveImmediateInOrderCount:           self.receiveImmediateInOrderCount.Load(),
		ReceiveGapTimeoutCount:                 self.receiveGapTimeoutCount.Load(),
		SendEvictionResendCount:                self.sendEvictionResendCount.Load(),
		AckHandoffDropCount:                    self.receiveAckHandoffDropCount.Load(),
		AckHandoffQueueFullCount:               self.receiveAckHandoffQueueFullCount.Load(),
		AckHandoffMissCount:                    self.receiveAckHandoffMissCount.Load(),
		AckHandoffWaitCount:                    self.receiveAckHandoffWaitCount.Load(),
		AckHandoffWaitSuccess:                  self.receiveAckHandoffWaitSuccess.Load(),
		AckRouteWriteCount:                     self.receiveAckRouteWriteCount.Load(),
		AckRoutePriorityWriteCount:             self.receiveAckRoutePriorityWriteCount.Load(),
		AckRouteWriteBlockedCount:              self.receiveAckRouteWriteBlockedCount.Load(),
		AckRouteWriteErrorCount:                self.receiveAckRouteWriteErrorCount.Load(),
		AckRouteWriteWaitDuration: time.Duration(
			self.receiveAckRouteWriteWaitNanoseconds.Load(),
		),
		AckRouteWriteMaxWait: time.Duration(
			self.receiveAckRouteWriteMaxWaitNanos.Load(),
		),
		AckRouteWriteFailures: self.receiveAckRouteWriteFailures.snapshot(),
	}
	// The per-carrier maps exist only when a carrier has written: a client
	// that has not acked stays allocation-free, which the multi-client memory
	// snapshot relies on.
	for slot, transportType := range ackTransportSlotTypes {
		if count := self.receiveAckRouteWriteCountByTransport[slot].Load(); 0 < count {
			if snapshot.AckRouteWriteCountByTransport == nil {
				snapshot.AckRouteWriteCountByTransport = map[TransportType]uint64{}
				snapshot.AckRouteWriteWaitByTransport = map[TransportType]time.Duration{}
				snapshot.AckRouteWriteTimeoutByTransport = map[TransportType]uint64{}
			}
			snapshot.AckRouteWriteCountByTransport[transportType] = count
			snapshot.AckRouteWriteWaitByTransport[transportType] = time.Duration(
				self.receiveAckRouteWriteWaitNanosByTransport[slot].Load(),
			)
			snapshot.AckRouteWriteTimeoutByTransport[transportType] =
				self.receiveAckRouteWriteTimeoutByTransport[slot].Load()
		}
	}
	return snapshot
}

// Reads recovery-write counters without stopping send processing.
func (self *Client) SendRecoveryStats() ClientSendRecoveryStatsSnapshot {
	// in this order, so that the difference is never negative
	peerAskableCount := self.peerAskableCount.Load()
	return ClientSendRecoveryStatsSnapshot{
		PeerAskableCount:                       peerAskableCount,
		PeerNotAskableCount:                    self.peerAnsweredCount.Load() - peerAskableCount,
		InitialWriteCount:                      self.initialSendWriteCount.Load(),
		InitialFrameCount:                      self.initialSendFrameCount.Load(),
		InitialMessageByteCount:                self.initialSendMessageByteCount.Load(),
		TimeoutResendWriteCount:                self.timeoutResendWriteCount.Load(),
		AckPendingResendPreemptCount:           self.ackPendingResendPreemptCount.Load(),
		TimeoutResendDeferCount:                self.timeoutResendDeferCount.Load(),
		CarrierChangeWriteCount:                self.carrierChangeWriteCount.Load(),
		CarrierChangeSelectiveAckVoidCount:     self.carrierChangeSelectiveAckVoidCount.Load(),
		ContractAheadAnnounceCount:             self.contractAheadAnnounceCount.Load(),
		ContractAheadAcknowledgedCount:         self.contractAheadAcknowledgedCount.Load(),
		ContractAheadSwitchCount:               self.contractAheadSwitchCount.Load(),
		ContractAheadUnacknowledgedSwitchCount: self.contractAheadUnacknowledgedSwitchCount.Load(),
		NoAckContractAdvanceCount:              self.noAckContractAdvanceCount.Load(),
		NoAckContractHoldCount:                 self.noAckContractHoldCount.Load(),
		NoAckContractExpiredCount:              self.noAckContractExpiredCount.Load(),
		NoAckContractPromotedCount:             self.noAckContractPromotedCount.Load(),
		NoAckContractHeadroomCount:             self.noAckContractHeadroomCount.Load(),
		SendEvictionResendCount:                self.sendEvictionResendCount.Load(),
		SelectiveGapWriteCount:                 self.selectiveGapWriteCount.Load(),
		AckTailProbeWriteCount:                 self.ackTailProbeWriteCount.Load(),
		CumulativeProbeWriteCount:              self.cumulativeProbeWriteCount.Load(),
		RecoveryWriteErrorCount:                self.recoveryWriteErrorCount.Load(),
		MissingContractWriteCount:              self.missingContractWriteCount.Load(),
		MissingContractRequestCount:            self.missingContractRequestCount.Load(),
		CompactRecoveryAckCount:                self.compactRecoveryAckCount.Load(),
		CompactRecoveryContractCount:           self.compactRecoveryContractCount.Load(),
		UnreliableFlowIsolationBypassCount:     self.unreliableFlowIsolationBypassCount.Load(),
		UnreliableNoAckAdmissionBypassCount:    self.unreliableNoAckAdmissionBypassCount.Load(),
		UnreliableFlowReserveSelectionCount:    self.unreliableFlowReserveSelectionCount.Load(),
		UnreliableFlowReserveUseCount:          self.unreliableFlowReserveUseCount.Load(),
		UnreliableFlightWaitCount:              self.unreliableFlightWaitCount.Load(),
		UnreliableFlightWaitDuration: time.Duration(
			self.unreliableFlightWaitNanoseconds.Load(),
		),
		UnreliableFlightMaximumWaitDuration: time.Duration(
			self.unreliableFlightMaximumWaitNanos.Load(),
		),
		UnreliableFlightGapCount:                    self.unreliableFlightGapCount.Load(),
		UnreliableFlightTimeoutCount:                self.unreliableFlightTimeoutCount.Load(),
		UnreliableFlightReductionCount:              self.unreliableFlightReductionCount.Load(),
		UnreliableFlightMaximumByteCount:            self.unreliableFlightMaximumBytes.Load(),
		UnreliableFlightMaximumLimitByteCount:       self.unreliableFlightMaximumLimit.Load(),
		UnreliableFlightMaximumMessageCount:         self.unreliableFlightMaximumMessages.Load(),
		UnreliableFlightMaximumMessageLimit:         self.unreliableFlightMaximumMessageLimit.Load(),
		UnreliableFlightBlockedWithReliableCapacity: self.unreliableFlightBlockedWithReliableCapacity.Load(),
		UnreliableFlightGapReorderSuspected:         self.unreliableFlightGapReorderSuspected.Load(),
		TimeoutResendWithRecentCumulativeProgress:   self.timeoutResendWithRecentCumulativeProgress.Load(),
		SelectiveGapWritesOfDeferredItems: [gapHoleCarrierCount]uint64{
			self.selectiveGapWritesOfDeferredItems[gapHoleCarrierReliable].Load(),
			self.selectiveGapWritesOfDeferredItems[gapHoleCarrierUnreliable].Load(),
		},
		RouteGenerationChangeCount:  self.routeGenerationChangeCount.Load(),
		LaneProbeWriteCount:         self.laneProbeWriteCount.Load(),
		LaneProbeRideCount:          self.laneProbeRideCount.Load(),
		LaneHeadPromotionCount:      self.laneHeadPromotionCount.Load(),
		LaneProvenTimeoutWriteCount: self.laneProvenTimeoutWriteCount.Load(),
		RouteUnacknowledgedDuration: time.Duration(self.routeUnacknowledgedNanos.Load()),
		RouteRetainedItemCount:      self.routeRetainedItemCount.Load(),
		ReliableLaneLongestAckGap: time.Duration(
			self.reliableLaneLongestAckGapNanos.Load()),
		ReliableLaneStallOnsetInterval: time.Duration(
			self.reliableLaneStallOnsetIntervalNanos.Load()),
		ReliableLaneStallOnsetOutstanding: self.reliableLaneStallOnsetOutstanding.Load(),
		ReliableLaneStallOnsetOffset: time.Duration(
			self.reliableLaneStallOnsetOffsetNanos.Load()),
		ReliableAdmissionWaitCount:        self.reliableAdmissionWaitCount.Load(),
		ReliableAdmissionWaitDuration:     time.Duration(self.reliableAdmissionWaitNanos.Load()),
		ReliableAdmissionByteLimitMinimum: self.reliableAdmissionByteLimitMinimum.Load(),
		ResendBudgetRefusalCount:          self.resendBudgetRefusalCount.Load(),
		UnreliableCarrierLastAckAge:       self.unreliableCarrierLastAckAge(),
	}
}

// A send sequence of this client started or ended a wait on the shared resend
// budget alone (SendSequence.setResendBudgetBound). A start is counted and
// notified in the same locked scope as the change.
func (self *Client) resendBudgetBoundChanged(destinationId Id, bound bool) {
	self.resendBudgetContentionLock.Lock()
	defer self.resendBudgetContentionLock.Unlock()
	if bound {
		if self.resendBudgetBoundDestinationIdCounts == nil {
			self.resendBudgetBoundDestinationIdCounts = map[Id]int{}
		}
		self.resendBudgetBoundDestinationIdCounts[destinationId] += 1
		self.resendBudgetRefusalCount.Add(1)
		self.resendBudgetContentionMonitorWithLock().NotifyAll()
		return
	}
	if count := self.resendBudgetBoundDestinationIdCounts[destinationId]; count <= 1 {
		delete(self.resendBudgetBoundDestinationIdCounts, destinationId)
	} else {
		self.resendBudgetBoundDestinationIdCounts[destinationId] = count - 1
	}
}

// How many destinations the shared resend budget alone holds now, with a
// notice armed at the same instant. The notice fires when a sequence next
// starts such a wait, so one wake covers every start since.
func (self *Client) resendBudgetContention() (notify <-chan struct{}, destinationCount int) {
	self.resendBudgetContentionLock.Lock()
	defer self.resendBudgetContentionLock.Unlock()
	notify = self.resendBudgetContentionMonitorWithLock().NotifyChannel()
	destinationCount = len(self.resendBudgetBoundDestinationIdCounts)
	return
}

// The destinations the shared resend budget alone holds now.
func (self *Client) resendBudgetBoundDestinationIds() []Id {
	self.resendBudgetContentionLock.Lock()
	defer self.resendBudgetContentionLock.Unlock()
	destinationIds := make([]Id, 0, len(self.resendBudgetBoundDestinationIdCounts))
	for destinationId := range self.resendBudgetBoundDestinationIdCounts {
		destinationIds = append(destinationIds, destinationId)
	}
	return destinationIds
}

// Created on first use, so a client a fixture builds without its constructor
// can still run send sequences.
func (self *Client) resendBudgetContentionMonitorWithLock() *Monitor {
	if self.resendBudgetContentionMonitor == nil {
		self.resendBudgetContentionMonitor = NewMonitor()
	}
	return self.resendBudgetContentionMonitor
}

func (self *Client) unreliableCarrierLastAckAge() time.Duration {
	nanos := self.unreliableCarrierLastAckNanos.Load()
	if nanos == 0 {
		return 0
	}
	return time.Since(time.Unix(0, nanos))
}

func (self *Client) observeUnreliableFlightWait(waitDuration time.Duration) {
	if waitDuration <= 0 {
		return
	}
	waitNanoseconds := uint64(waitDuration)
	self.unreliableFlightWaitNanoseconds.Add(waitNanoseconds)
	for maximumWait := self.unreliableFlightMaximumWaitNanos.Load(); maximumWait < waitNanoseconds &&
		!self.unreliableFlightMaximumWaitNanos.CompareAndSwap(maximumWait, waitNanoseconds); maximumWait = self.unreliableFlightMaximumWaitNanos.Load() {
	}
}

// Samples bounded flight state only at send, acknowledgement, and policy
// transitions. Atomics keep PERFVAR observation independent of sequence work.
func (self *Client) observeUnreliableFlight(controller *sendFlightController) {
	if !controller.limited {
		return
	}
	byteCount := uint64(max(controller.byteCount, 0))
	for maximumByteCount := self.unreliableFlightMaximumBytes.Load(); maximumByteCount < byteCount &&
		!self.unreliableFlightMaximumBytes.CompareAndSwap(maximumByteCount, byteCount); maximumByteCount = self.unreliableFlightMaximumBytes.Load() {
	}
	byteLimit := uint64(max(controller.byteLimit, 0))
	for maximumByteLimit := self.unreliableFlightMaximumLimit.Load(); maximumByteLimit < byteLimit &&
		!self.unreliableFlightMaximumLimit.CompareAndSwap(maximumByteLimit, byteLimit); maximumByteLimit = self.unreliableFlightMaximumLimit.Load() {
	}
	messageCount := uint64(max(controller.messageCount, 0))
	for maximumMessageCount := self.unreliableFlightMaximumMessages.Load(); maximumMessageCount < messageCount &&
		!self.unreliableFlightMaximumMessages.CompareAndSwap(maximumMessageCount, messageCount); maximumMessageCount = self.unreliableFlightMaximumMessages.Load() {
	}
	messageLimit := uint64(max(controller.messageLimit, 0))
	for maximumMessageLimit := self.unreliableFlightMaximumMessageLimit.Load(); maximumMessageLimit < messageLimit &&
		!self.unreliableFlightMaximumMessageLimit.CompareAndSwap(maximumMessageLimit, messageLimit); maximumMessageLimit = self.unreliableFlightMaximumMessageLimit.Load() {
	}
}

// Records one physical recovery attempt after it leaves the resend queue. A
// route refusal is retained separately: attempting a write is not proof that
// the carrier admitted the recovery frame.
// deferredResendInterval is how long a deferral waits. It backs off like
// the rewrite it replaces (FLIGHTGATEFIX §24.3): a deferral that re-arms at
// the same scaled round trip and leaves sendCount alone lets a window
// stalled mid-transfer re-fire whole every round trip, and the deferral
// limit then writes the third firing of every item into the stall, where
// merged's rewrite doubles its interval each attempt and backs off.
// §13.5's branch reads it before the deferral count is advanced, so an
// item's first deferral is one interval as it has always been and its
// second is twice that. The lane rule's branch (§32.4) reads it after, so
// a deferred timer keeps the schedule the rewrite's own timer runs, due
// at one, three, seven intervals: the rewrite counts its write first and
// then reads the interval, and the re-arm is that timer without the
// write.
func (self *SendSequence) deferredResendInterval(
	item *sendItem,
	scaledRtt time.Duration,
) time.Duration {
	if !self.sendBufferSettings.DeferTimeoutResendBackoff {
		return scaledRtt
	}
	return self.resendIntervalForItem(item, item.sendCount+item.timeoutDeferCount)
}

// observeReliableLaneFiring takes the reading §27.1 asks for at the first
// timer firing of a reliable lane's current silence: the interval the timer
// read, the items the sequence held, and how far into its life the silence
// began. No behaviour depends on it.
func (self *SendSequence) observeReliableLaneFiring(
	item *sendItem,
	interval time.Duration,
	now time.Time,
) {
	if item == nil || !item.reliableCarrierObserved || item.unreliableFlightTracked {
		return
	}
	if self.lastReliableAckTime.IsZero() || self.stallOnsetTaken {
		return
	}
	self.stallOnsetTaken = true
	self.stallOnsetInterval = interval
	self.stallOnsetOutstanding = len(self.sendItems)
	self.stallOnsetOffset = now.Sub(self.sequenceStartTime)
}

// observeReliableLaneAck ends the current silence and commits its reading
// if it was the longest of the run.
func (self *SendSequence) observeReliableLaneAck(item *sendItem, at time.Time) {
	if item == nil || !item.reliableCarrierObserved || item.unreliableFlightTracked {
		return
	}
	if !self.lastReliableAckTime.IsZero() {
		if gap := at.Sub(self.lastReliableAckTime); 0 < gap &&
			time.Duration(self.client.reliableLaneLongestAckGapNanos.Load()) < gap {
			self.client.reliableLaneLongestAckGapNanos.Store(uint64(gap))
			if self.stallOnsetTaken {
				self.client.reliableLaneStallOnsetIntervalNanos.Store(
					uint64(self.stallOnsetInterval))
				self.client.reliableLaneStallOnsetOutstanding.Store(
					uint64(self.stallOnsetOutstanding))
				self.client.reliableLaneStallOnsetOffsetNanos.Store(
					uint64(self.stallOnsetOffset))
			}
		}
	}
	self.lastReliableAckTime = at
	self.stallOnsetTaken = false
}

// laneAckSlotCount bounds the per-route acknowledgement table. A route
// snapshot publishes a handful of carriers, and a linear scan of eight is
// cheaper than any map and allocates nothing (FLIGHTGATEFIX §26.2).
const laneAckSlotCount = 8

type laneAckSlot struct {
	route                      Route
	highestAckedSequenceNumber uint64
	// highestSentSequenceNumber is the newest item this route has carried,
	// which with the oldest-outstanding test identifies a lane's one tail
	// (FLIGHTGATEFIX §29.3).
	highestSentSequenceNumber uint64
	// lastAckNanos is when this route last acknowledged anything. It, and
	// not the sequence's cumulative clock, decides whether the route is
	// draining: on a mixed route a relay whose head is stuck while
	// direct-lane acknowledgements keep the cumulative ack moving must read
	// as silent and be probed, not deferred to its limit and written
	// (FLIGHTGATEFIX §27.3).
	lastAckNanos int64
	set          bool
}

// resetLaneAcks forgets every route's acknowledgement history, which a
// route generation change requires: the same channel may not be the same
// carrier, and a retired carrier's recovery is
// scheduleRetiredReliableCarrierRecovery's business.
func (self *SendSequence) resetLaneAcks(generation uint64) {
	self.resetPacingReadyWrite()
	for index := range self.laneAcks {
		self.laneAcks[index] = laneAckSlot{}
	}
	self.laneAckGeneration = generation
	self.resetFifoRepairGeneration(generation)
}

// observeLaneAck records that this item's route has acknowledged up to at
// least this sequence number.
func (self *SendSequence) observeLaneAck(item *sendItem, at time.Time) {
	if item == nil || item.carrierRoute == nil || item.carrierChanged {
		// an item that has been on more than one lane is acknowledged by
		// whichever copy arrived, which says nothing about its last lane
		return
	}
	free := -1
	for index := range self.laneAcks {
		slot := &self.laneAcks[index]
		if !slot.set {
			if free < 0 {
				free = index
			}
			continue
		}
		if slot.route == item.carrierRoute {
			if slot.highestAckedSequenceNumber < item.sequenceNumber {
				slot.highestAckedSequenceNumber = item.sequenceNumber
			}
			slot.lastAckNanos = at.UnixNano()
			return
		}
	}
	if 0 <= free {
		self.laneAcks[free] = laneAckSlot{
			route:                      item.carrierRoute,
			highestAckedSequenceNumber: item.sequenceNumber,
			lastAckNanos:               at.UnixNano(),
			set:                        true,
		}
	}
}

// laneSlotFor finds or assigns this route's slot, or -1 when the table is
// full, which a snapshot with more than laneAckSlotCount carriers would
// reach; the rule then falls back to counting every later acknowledgement,
// which is merged's behaviour.
func (self *SendSequence) laneSlotFor(route Route) int {
	if route == nil {
		return -1
	}
	free := -1
	for index := range self.laneAcks {
		slot := &self.laneAcks[index]
		if !slot.set {
			if free < 0 {
				free = index
			}
			continue
		}
		if slot.route == route {
			return index
		}
	}
	if 0 <= free {
		self.laneAcks[free] = laneAckSlot{route: route, set: true}
		return free
	}
	return -1
}

// laneHighestAcked reports the highest sequence number this route has
// acknowledged, and whether it has acknowledged anything at all.
func (self *SendSequence) laneHighestAcked(route Route) (uint64, bool) {
	if route == nil {
		return 0, false
	}
	for index := range self.laneAcks {
		slot := &self.laneAcks[index]
		if slot.set && slot.route == route {
			return slot.highestAckedSequenceNumber, true
		}
	}
	return 0, false
}

// observeLaneSend records that this route has now carried up to at least
// this sequence number, which with the oldest-outstanding test identifies
// a lane's one tail (FLIGHTGATEFIX §29.3).
func (self *SendSequence) observeLaneSend(item *sendItem) {
	if item == nil || item.carrierRoute == nil {
		return
	}
	if slot := self.laneSlotFor(item.carrierRoute); 0 <= slot {
		if self.laneAcks[slot].highestSentSequenceNumber < item.sequenceNumber {
			self.laneAcks[slot].highestSentSequenceNumber = item.sequenceNumber
		}
	}
}

// laneHighestSent reports the newest sequence number this route carried.
func (self *SendSequence) laneHighestSent(route Route) (uint64, bool) {
	if route == nil {
		return 0, false
	}
	for index := range self.laneAcks {
		slot := &self.laneAcks[index]
		if slot.set && slot.route == route {
			return slot.highestSentSequenceNumber, true
		}
	}
	return 0, false
}

// laneLoneTail reports whether this item is the only thing outstanding on
// its route: the oldest outstanding on it and the newest it carried. A
// lane has exactly one such item, so a probe conditioned on it cannot
// storm however deep the window (FLIGHTGATEFIX §29.3).
func (self *SendSequence) laneLoneTail(item *sendItem) bool {
	if !self.laneProvenRecovery(item) {
		return false
	}
	if highest, ok := self.laneHighestSent(item.carrierRoute); !ok ||
		highest != item.sequenceNumber {
		return false
	}
	return self.laneOldestOutstanding(item.carrierRoute) == item
}

// observeRouteStall records how long the route carrying the oldest
// outstanding item has gone without acknowledging anything, and how many of
// its items are still held. Observation only (FLIGHTGATEFIX §31.3).
func (self *SendSequence) observeRouteStall(now time.Time) {
	var oldest *sendItem
	for _, item := range self.sendItems {
		if item == nil || item.selectiveAcked || item.carrierRoute == nil {
			continue
		}
		oldest = item
		break
	}
	if oldest == nil {
		return
	}
	unacknowledged := now.Sub(oldest.sendTime)
	if lastAck, ok := self.laneLastAck(oldest.carrierRoute); ok {
		unacknowledged = now.Sub(lastAck)
	}
	// The retained count is published only with a new silence record. Avoid
	// rescanning a deep flight on every healthy send and acknowledgement.
	if unacknowledged <= 0 || uint64(unacknowledged) <= self.client.routeUnacknowledgedNanos.Load() {
		return
	}
	if self.beforeRouteRetainedCountForTest != nil {
		self.beforeRouteRetainedCountForTest()
	}
	retained := 0
	for _, item := range self.sendItems {
		if item != nil && item.carrierRoute == oldest.carrierRoute {
			retained += 1
		}
	}
	for {
		current := self.client.routeUnacknowledgedNanos.Load()
		if uint64(unacknowledged) <= current {
			break
		}
		if self.client.routeUnacknowledgedNanos.CompareAndSwap(current, uint64(unacknowledged)) {
			self.client.routeRetainedItemCount.Store(uint64(retained))
			break
		}
	}
}

// laneLastAck reports when this route last acknowledged anything.
func (self *SendSequence) laneLastAck(route Route) (time.Time, bool) {
	if route == nil {
		return time.Time{}, false
	}
	for index := range self.laneAcks {
		slot := &self.laneAcks[index]
		if slot.set && slot.route == route && slot.lastAckNanos != 0 {
			return time.Unix(0, slot.lastAckNanos), true
		}
	}
	return time.Time{}, false
}

// laneTimerVerdict is what a reliable-carried item's timer firing means,
// read from its own route's clocks (FLIGHTGATEFIX §32.4).
type laneTimerVerdict int

const (
	// the rule is off, or the item is not reliable-carried
	laneTimerNotApplicable laneTimerVerdict = iota
	// the route delivered something sent after this item, so this item was
	// dropped at an endpoint
	laneTimerEndpointDrop
	// something below this item was acknowledged on its own lane since this
	// item last looked: on a FIFO lane the lane is draining toward it and it
	// is next, so re-arm with backoff
	laneTimerDraining
	// nothing on this item's lane has moved since it last looked: if it is
	// the lane's oldest unacknowledged item it is written, otherwise it
	// rides that head
	laneTimerSilent
)

// laneTimerVerdictFor reads this item's own lane and its position in it.
//
// §32 established that an alive-but-slow lane and a stalled one are not
// separable by any test on a gap: the scaled round trip, the item's own
// interval and progress since the last deferral each reproduced the failure
// at a queue step larger than the threshold. §34.2 then showed why the
// answer that replaced them, re-arming any firing that no later same-lane
// acknowledgement had proven, wedges. That proof is a chain: a later
// same-lane item has to exist, be delivered, and have its acknowledgement
// credited to this lane. The receiver's own queue drops break every link at
// once, because an arrival above a hole it cannot queue is dropped
// unacknowledged, so an item whose successors were all dropped is deferred
// forever with nothing but silence to read.
//
// §34.3 keeps the estimate as the pacer and decides by position, which no
// drop can destroy. It is the item's own lane throughout, never the route as
// a whole and never a window: any acknowledgement anywhere on a busy route
// satisfies a route-level test while this item's own position goes
// unexamined, which is the same error in a new place.
func (self *SendSequence) laneTimerVerdictFor(item *sendItem) laneTimerVerdict {
	if !self.laneProvenRecovery(item) {
		return laneTimerNotApplicable
	}
	highest, acked := self.laneHighestAcked(item.carrierRoute)

	// 1. anything acknowledged above this item, ever. Either it was
	// delivered and its own acknowledgement was lost, or it was dropped;
	// either way it is written, a duplicate into a live lane at worst.
	if acked && item.sequenceNumber < highest {
		return laneTimerEndpointDrop
	}

	// 2. anything acknowledged below it since it last looked. On a FIFO lane
	// the lane is draining toward it and it is next, so it waits. This is a
	// fact about position rather than a test on a gap: a lane whose
	// acknowledgements are arbitrarily slow still satisfies it, which is why
	// it holds where every threshold failed. An item that has never looked
	// has everything to look at, so its first firing on a lane that has
	// acknowledged anything is one free deferral.
	if acked && item.laneAckedAtLastFiring < highest {
		return laneTimerDraining
	}

	// 3. nothing on this lane has moved since it last looked.
	return laneTimerSilent
}

// laneProvenRecovery reports whether this sequence reads a reliable lane's
// silence by lane. A hole the direct lane carried keeps merged's rule
// either way, since that lane does not retransmit below Transfer.
func (self *SendSequence) laneProvenRecovery(item *sendItem) bool {
	return self.sendBufferSettings.ReliableLaneProvenRecovery &&
		item != nil && item.carrierRoute != nil && !item.carrierChanged &&
		item.reliableCarrierObserved && !item.unreliableFlightTracked
}

// laneOldestOutstanding reports the oldest item still awaiting
// acknowledgement on this route, which is the only item a silent lane
// probes.
func (self *SendSequence) laneOldestOutstanding(route Route) *sendItem {
	for _, item := range self.sendItems {
		if item == nil || item.selectiveAcked || item.carrierChanged {
			continue
		}
		if item.carrierRoute == route {
			return item
		}
	}
	return nil
}

// promoteLaneHeads brings the new oldest unacknowledged item of each named
// lane forward to one probe round trip from now, and tells it where its lane
// has got to (FLIGHTGATEFIX §34.3).
//
// The two halves are one act: the item is told what the lane has
// acknowledged and asked to look again in a round trip. If nothing further
// moves in that round trip, rule 2 no longer holds and rule 3 writes it,
// because it is its lane's oldest unacknowledged item. So a batch the
// receiver dropped drains at one round trip per item: each write is
// acknowledged, and that acknowledgement promotes the next position. A lane
// that is really draining answers within the round trip instead, and the
// item is acknowledged and gone before its promoted firing arrives, so the
// drain writes nothing.
//
// An acknowledgement promotes only after a retransmit. That separates a
// batch being dragged forward one write at a time from a lane making its own
// forward progress: in the first the acknowledgement exists because the
// sender wrote the position again, and the next position needs the same
// treatment; in the second the lane delivered on the first write and the
// next position is owed rule 2's free deferral, which is M4's profile and
// where promoting regardless writes an item on a lane that is answering. The
// test is the acknowledged item's send count, which counts its own timer's
// writes; a position the scoreboard recovered instead is not promoted, and
// does not need to be, since the scoreboard writes every position it proves
// in one round.
// A head rewritten onto a different carrier also leaves this lane's
// outstanding set. Promote its successor at that transition: the changed
// carrier makes the head's eventual acknowledgement ambiguous, so it can no
// longer promote through lane acknowledgement evidence. This schedules one
// probe without crediting either lane with delivery.
//
// The firing is set to the round trip in both directions, never only pulled
// in. A new lane head has usually been riding the old one and carries that
// head's firing time, which is stale the moment the head is acknowledged:
// left alone it fires almost at once, is given rule 2's free deferral for
// an acknowledgement it has just been shown, and waits out a doubled
// backoff. Measured on a drain of seven dropped positions that alternated,
// a round trip for one position and up to eight seconds for the next.
// Setting the firing outright is also what makes the drain write nothing:
// a lane delivering faster than a round trip acknowledges the head before
// the firing it was given.
//
// The probe round trip is the scaled minimum rather than the mean: this is
// the interval in which a live lane must answer, and one deep queue must not
// turn it into the multi-second retransmit timeout it precedes.
func (self *SendSequence) promoteLaneHeads(lanes uint32, at time.Time) {
	promoteTime := at.Add(self.rttWindow.probeRtt(at))
	for index := range self.laneAcks {
		if lanes&(uint32(1)<<uint(index)) == 0 {
			continue
		}
		slot := &self.laneAcks[index]
		head := self.laneOldestOutstanding(slot.route)
		if head == nil || !self.laneProvenRecovery(head) {
			continue
		}
		if !self.setResendTimeIfRetained(head, promoteTime) {
			continue
		}
		head.laneAckedAtLastFiring = slot.highestAckedSequenceNumber
		self.client.laneHeadPromotionCount.Add(1)
	}
}

// gapHoleCarrier indexes a recovery counter by the lane that carried the
// hole being recovered (FLIGHTGATEFIX §23.3).
type gapHoleCarrier int

const (
	gapHoleCarrierReliable gapHoleCarrier = iota
	gapHoleCarrierUnreliable
	gapHoleCarrierCount
)

// gapHoleCarrierOf reports which lane carried this item, for attribution.
func gapHoleCarrierOf(item *sendItem) gapHoleCarrier {
	if item != nil && item.unreliableCarrierObserved {
		return gapHoleCarrierUnreliable
	}
	return gapHoleCarrierReliable
}

// Queue residence applies only to an unchanged reliable item on paced H1.
func (self *SendSequence) stablePacedFifo(item *sendItem) bool {
	return item != nil && self.sendBufferSettings.DeliverySizedWindowScale > 0 &&
		item.reliableCarrierObserved && !item.unreliableCarrierObserved && !item.carrierChanged &&
		self.transferFlightPolicy().h1Only
}

// A strictly later acknowledgment must belong to this item's exact route.
func (self *SendSequence) laneAcknowledgedPast(item *sendItem) bool {
	if item == nil {
		return false
	}
	highest, acked := self.laneHighestAcked(item.carrierRoute)
	return acked && item.sequenceNumber < highest
}

// shouldDeferTimeoutResend reports whether a due timeout is the spurious
// cascade of §13.5 (F12) rather than a stalled lane: the cumulative ack
// advanced within one scaled round trip of this item's send, so the
// reliable lane is alive and its queue is deeper than the estimate, and
// waiting one more round trip is right. Each further deferral needs the
// cumulative ack to have advanced since the last one, so a hole nothing
// can acknowledge is deferred once and then retransmitted.
//
// D5 (FLIGHTGATEFIX §19): the direct lane's latch is not a term here. It
// drives the scoreboard's conclusiveness and nothing else; withholding
// this deferral while the lane was latched is what let the relay's
// spurious timeouts storm onto the direct lane.
func (self *SendSequence) shouldDeferTimeoutResend(
	item *sendItem,
	scaledRtt time.Duration,
) bool {
	// A paced H1-only path can spend many timeout intervals draining its
	// initial window. Each deferral still requires new cumulative progress;
	// a lost head stops that progress and gets its ordinary timeout.
	// Mixed reliable lanes retain their bounded deferral policy. Unreliable
	// flights use the cumulative-silence deadline in the send loop instead.
	pacedFifo := self.stablePacedFifo(item)
	if pacedFifo {
		// This same FIFO already passed the item. A lower cumulative ACK
		// cannot make an endpoint drop into queued bytes, even when fewer
		// than three later selective ACKs leave recovery with this timer.
		if self.laneAcknowledgedPast(item) || self.fifoRepairPassed(item) {
			return false
		}
	}
	return self.sendBufferSettings.DeferTimeoutResendWhileCumulativeProgress &&
		!item.unreliableCarrierObserved &&
		(pacedFifo || item.timeoutDeferCount < self.sendBufferSettings.TimeoutResendDeferLimit) &&
		self.lastCumulativeAckTime.After(item.sendTime.Add(-scaledRtt)) &&
		self.lastCumulativeAckTime.After(item.timeoutDeferAckTime)
}

func (self *Client) recordSendRecovery(recoveryKind sendRecoveryKind, writeErr error) {
	switch recoveryKind {
	case sendRecoveryNone:
		self.timeoutResendWriteCount.Add(1)
	case sendRecoveryCarrierChange:
		self.carrierChangeWriteCount.Add(1)
	case sendRecoverySelectiveGap:
		self.selectiveGapWriteCount.Add(1)
	case sendRecoveryAckTailProbe:
		self.ackTailProbeWriteCount.Add(1)
	case sendRecoveryCumulativeProbe:
		self.cumulativeProbeWriteCount.Add(1)
	case sendRecoveryContractMissing:
		self.missingContractWriteCount.Add(1)
	case sendRecoveryEviction:
		self.sendEvictionResendCount.Add(1)
	}
	if writeErr != nil {
		self.recoveryWriteErrorCount.Add(1)
	}
}

func (self *Client) ClientOob() OutOfBandControl {
	return self.clientOob
}

// a peer of this client on the network
type NetworkPeer struct {
	ClientId Id
	// the peer's enabled provide modes
	ProvideModes []protocol.ProvideMode
	// whether the peer has the network provide mode enabled
	ProvideEnabled bool
	Principal      string
	Roles          []string
	DeviceSpec     string
	DeviceName     string
}

func (self *Client) PeerManager() *PeerManager {
	return self.peerManager
}

// WebRtcManager is the peer connection manager of this client, which the
// peer-to-peer webrtc extender carrier signals through: an extender role
// installs its answerer on it, and a dialer takes its exchanger for one
// extender from it (EXTENDER.md S).
func (self *Client) WebRtcManager() *WebRtcManager {
	return self.webRtcManager
}

// NetworkPeers enumerates the connected peers and the count of
// recently disconnected peers.
// The platform announces peers only to top-level clients;
// all other clients have no network peers.
func (self *Client) NetworkPeers() (connected []*NetworkPeer, disconnectedCount int) {
	return self.peerManager.NetworkPeers()
}

func (self *Client) ReportAbuse(source TransferPath) {
	peerAudit := NewSequencePeerAudit(self, source, 0)
	peerAudit.Update(func(peerAudit *PeerAudit) {
		peerAudit.Abuse = true
	})
	peerAudit.Complete()
}

func (self *Client) ForwardWithTimeout(transferFrameBytes []byte, timeout time.Duration, opts ...any) bool {
	success, err := self.ForwardWithTimeoutDetailed(transferFrameBytes, timeout, opts...)
	return success && err == nil
}

func (self *Client) ForwardWithTimeoutDetailed(transferFrameBytes []byte, timeout time.Duration, opts ...any) (bool, error) {
	select {
	case <-self.ctx.Done():
		return false, errors.New("Done")
	default:
	}

	path, err := FilteredTransferPath(transferFrameBytes)
	if err != nil {
		// bad protobuf
		return false, err
	}

	destination := path.DestinationMask()

	ctx := self.ctx
	for _, opt := range opts {
		switch v := opt.(type) {
		case transferCtx:
			ctx = v.Ctx
		}
	}

	forwardPack := &ForwardPack{
		Destination:        destination,
		TransferFrameBytes: transferFrameBytes,
		Ctx:                ctx,
	}

	return self.forwardBuffer.Pack(forwardPack, timeout)
}

func (self *Client) Forward(transferFrameBytes []byte, opts ...any) bool {
	return self.ForwardWithTimeout(transferFrameBytes, -1, opts...)
}

// Enqueues one direct frame within a bounded wait. A TransferKey option
// reproduces a received lane and encryption session on the reply.
//
// Takes the frame's pool buffer on success only: a true return transfers
// ownership, and on false the caller still owns it and must return it.
func (self *Client) SendWithTimeout(
	frame *protocol.Frame,
	destinationId Id,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) bool {
	success, err := self.SendWithTimeoutDetailed(frame, destinationId, ackCallback, timeout, opts...)
	return success && err == nil
}

// Returns the enqueue error as well as the bounded-send result.
//
// Takes the frame's pool buffer on success only, where success is a true
// result AND a nil error — which is the predicate `SendWithTimeout` collapses
// to its single boolean and the one the no-ack refusal counter reads. A caller
// that reads only the boolean, or only the error, still owns the buffer in a
// case it thinks it does not.
func (self *Client) SendWithTimeoutDetailed(
	frame *protocol.Frame,
	destinationId Id,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	return self.sendWithTimeoutDetailed(
		frame,
		destinationId,
		MultiHopId{},
		ackCallback,
		timeout,
		opts...,
	)
}

// Enqueues one frame through a nonempty intermediary path.
func (self *Client) SendMultiHopWithTimeout(
	frame *protocol.Frame,
	destination MultiHopId,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) bool {
	success, err := self.SendMultiHopWithTimeoutDetailed(frame, destination, ackCallback, timeout, opts...)
	return success && err == nil
}

// Returns the multi-hop enqueue error as well as the bounded-send result.
func (self *Client) SendMultiHopWithTimeoutDetailed(
	frame *protocol.Frame,
	destination MultiHopId,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	if destination.Len() == 0 {
		return false, errors.New("Must have at least one destination id.")
	}
	intermediaryIds, destinationId := destination.SplitTail()
	// note we do not force stream here
	// legacy no-intermediary will not use streams by default
	return self.sendWithTimeoutDetailed(
		frame,
		destinationId,
		intermediaryIds,
		ackCallback,
		timeout,
		opts...,
	)
}

func (self *Client) sendWithTimeout(
	frame *protocol.Frame,
	destinationId Id,
	intermediaryIds MultiHopId,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) bool {
	success, err := self.sendWithTimeoutDetailed(frame, destinationId, intermediaryIds, ackCallback, timeout, opts...)
	return success && err == nil
}

// frameList returns the pack's frames (the batch when set, else the single
// frame, else empty for a contract-only pack)
func (self *SendPack) frameList() []*protocol.Frame {
	if self.Frames != nil {
		return self.Frames
	}
	if self.Frame != nil {
		self.singleFrame[0] = self.Frame
		return self.singleFrame[:]
	}
	return nil
}

// serializedMessageByteCount is the authoritative contract charge for a
// queued pack: it observes the exact frames that sendWithSetContractRecords
// will serialize. Keeping accounting and the eventual send on one source of
// truth prevents a stale enqueue-time size from becoming a fatal
// "Bad accounting X <> Y" on acknowledgement.
func (self *SendPack) serializedMessageByteCount() ByteCount {
	return MessageByteCount(self.frameList())
}

// nextSerializedMessageByteCount returns the exact contract debit for the next
// transport-bounded unit. Logical groups retain one admission while advancing
// bounded chunks, so eligibility must not mistake the whole remaining group
// for the one chunk that will be serialized in this Run iteration.
func (self *SendPack) nextSerializedMessageByteCount() ByteCount {
	if !self.logicalGroup {
		return self.serializedMessageByteCount()
	}
	if len(self.Frames) <= self.groupFrameIndex {
		return 0
	}
	maxFrames, maxMessageByteCount := self.groupChunkLimits()
	end := nextSendGroupChunkEndWithLimits(
		self.Frames,
		self.groupFrameIndex,
		maxFrames,
		maxMessageByteCount,
	)
	return MessageByteCount(self.Frames[self.groupFrameIndex:end])
}

// nextSerializedMessageFrameCount returns how many frames that unit has.
func (self *SendPack) nextSerializedMessageFrameCount() int {
	if !self.logicalGroup {
		return len(self.frameList())
	}
	maxFrames, maxMessageByteCount := self.groupChunkLimits()
	return nextSendGroupChunkEndWithLimits(self.Frames, self.groupFrameIndex, maxFrames, maxMessageByteCount) - self.groupFrameIndex
}

// returnFrames frees every frame's message bytes back to the pool
func (self *SendPack) returnFrames() {
	if self.Frames != nil {
		for _, frame := range self.Frames {
			MessagePoolReturn(frame.MessageBytes)
		}
	} else if self.Frame != nil {
		MessagePoolReturn(self.Frame.MessageBytes)
	}
}

// Splits an ordered group by its pinned frame and payload limits. H1 narrows
// those limits after selecting the actual full contract. One oversized frame
// still advances alone here; the H1 wire check explicitly refuses that owner
// before serialization instead of leaving its cursor queued forever.
func nextSendGroupChunkEndWithLimits(
	frames []*protocol.Frame,
	start int,
	maxFrames int,
	maxMessageByteCount ByteCount,
) int {
	if maxFrames <= 0 || maxMessageByteCount <= 0 {
		defaults := DefaultSendBufferChunkSettings()
		if maxFrames <= 0 {
			maxFrames = defaults.SharedMaxFrames
		}
		if maxMessageByteCount <= 0 {
			maxMessageByteCount = defaults.SharedMaxMessageByteCount
		}
	}
	end := start
	messageByteCount := ByteCount(0)
	for end < len(frames) {
		nextMessageByteCount := messageByteCount + ByteCount(len(frames[end].MessageBytes))
		if start < end && (maxFrames <= end-start ||
			maxMessageByteCount < nextMessageByteCount) {
			break
		}
		messageByteCount = nextMessageByteCount
		end += 1
		if maxFrames <= end-start {
			break
		}
	}
	return end
}

func nextSendGroupChunkEnd(frames []*protocol.Frame, start int) int {
	defaults := DefaultSendBufferChunkSettings()
	return nextSendGroupChunkEndWithLimits(frames, start, defaults.SharedMaxFrames, defaults.SharedMaxMessageByteCount)
}

func sendGroupChunkCountWithLimits(
	frames []*protocol.Frame,
	maxFrames int,
	maxMessageByteCount ByteCount,
) int {
	chunkCount := 0
	for start := 0; start < len(frames); {
		start = nextSendGroupChunkEndWithLimits(
			frames,
			start,
			maxFrames,
			maxMessageByteCount,
		)
		chunkCount += 1
	}
	return chunkCount
}

func sendGroupChunkCount(frames []*protocol.Frame) int {
	defaults := DefaultSendBufferChunkSettings()
	return sendGroupChunkCountWithLimits(frames, defaults.SharedMaxFrames, defaults.SharedMaxMessageByteCount)
}

func (self *SendPack) groupChunkLimits() (int, ByteCount) {
	if self.groupChunkMaxFrames <= 0 || self.groupChunkMaxMessageByteCount <= 0 {
		defaults := DefaultSendBufferChunkSettings()
		return defaults.SharedMaxFrames, defaults.SharedMaxMessageByteCount
	}
	return self.groupChunkMaxFrames, self.groupChunkMaxMessageByteCount
}

func (self *SendPack) pinGroupChunkLimits(policy transferFlightPolicySnapshot) {
	if self.groupChunkMaxFrames != 0 || self.groupChunkMaxMessageByteCount != 0 {
		return
	}
	settings := DefaultSendBufferChunkSettings()
	self.groupChunkMaxFrames, self.groupChunkMaxMessageByteCount = settings.logicalGroupLimits(policy, self.pureTcpAck)
	self.groupPureTcpAckPolicy = self.pureTcpAck && !policy.h1Only && 0 < settings.PureTcpAckMaxFrames
	self.groupH1Known = settings.knownH1Enabled(policy)
}

// h1EstablishedEnvelopeAvailable proves that every remaining chunk in one
// logical group stays on a contract-free wire shape. Checking the entire
// remainder matters: limits are pinned for callback accounting, so a group
// must not rotate its contract halfway through the configured legacy policy.
func (self *SendSequence) h1EstablishedEnvelopeAvailable(
	messageByteCount ByteCount,
) bool {
	if self.client.ContractManager().SendNoContract(self.destination) {
		return true
	}
	metadata := self.contractMetadata()
	return self.sendContract != nil && self.sendContractAcked &&
		self.sendContractMetadataGeneration == metadata.generation &&
		self.sendContractCanUpdate(messageByteCount)
}

func (self *SendSequence) pinLogicalGroupChunkLimits(
	sendPack *SendPack,
	policy transferFlightPolicySnapshot,
) {
	if sendPack.groupChunkMaxFrames != 0 ||
		sendPack.groupChunkMaxMessageByteCount != 0 {
		return
	}
	settings := self.chunkSettings()
	sendPack.groupChunkMaxFrames, sendPack.groupChunkMaxMessageByteCount = settings.logicalGroupLimits(policy, sendPack.pureTcpAck)
	sendPack.groupPureTcpAckPolicy = sendPack.pureTcpAck && !policy.h1Only && 0 < settings.PureTcpAckMaxFrames
	sendPack.groupH1Known = settings.knownH1Enabled(policy)
	if !policy.h1Only || sendPack.groupH1Known || len(sendPack.Frames) <= sendPack.groupFrameIndex {
		return
	}
	if self.h1EstablishedEnvelopeAvailable(
		MessageByteCount(sendPack.Frames[sendPack.groupFrameIndex:]),
	) {
		sendPack.groupChunkMaxMessageByteCount = settings.establishedByteLimit()
	}
}

func (self *SendSequence) readyDrainChunkLimits(
	policy transferFlightPolicySnapshot,
) (int, ByteCount) {
	settings := self.chunkSettings()
	maxFrames, maxMessageByteCount := settings.chunkLimits(policy)
	if policy.h1Only && !settings.knownH1Enabled(policy) && self.h1EstablishedEnvelopeAvailable(0) {
		maxMessageByteCount = settings.establishedByteLimit()
	}
	return maxFrames, maxMessageByteCount
}

// Known H1 ceilings permit eight already-ready tunnel packets, narrowed by the
// actual full proof before serialization. Unknown H1 retains its historical
// opening/established policy; mixed, H3, P2P and untyped routes retain the shared
// bounds. No carrier adds a wait for future frames.
func sendPackChunkLimits(policy transferFlightPolicySnapshot) (int, ByteCount) {
	return DefaultSendBufferChunkSettings().chunkLimits(policy)
}

// Client constructors supply the owner's immutable value. A partial sequence
// used by codec/queue helpers retains the same conservative defaults.
func (self *SendSequence) chunkSettings() SendBufferChunkSettings {
	if self.sendBufferSettings == nil {
		return DefaultSendBufferChunkSettings()
	}
	return self.sendBufferSettings.ChunkSettings
}

// Independently queued Packs use the same physical carrier bounds as logical
// groups, but keep a separate decision point so performance experiments can
// isolate ready-drain scheduling from provider-return group formation.
func sendPackReadyDrainLimits(policy transferFlightPolicySnapshot) (int, ByteCount) {
	return sendPackChunkLimits(policy)
}

// disposeUnsentGroup completes and releases only chunks that have not reached
// serialization. Already materialized chunks retain their independent send
// item ownership and converge on the same group completion during teardown.
// A Pack serialization has taken whole releases only itself: its frames and
// records belong to that call even if its write unwinds.
func (self *SendPack) disposeUnsentGroup(err error) {
	if self.serialized {
		self.releaseRaw()
		return
	}
	self.dispositionRange(self.groupFrameIndex, len(self.frameList())).complete(false)
	if !self.logicalGroup || self.groupCompletion == nil {
		self.completeLifecycleFirstRouteWrite(err)
		self.completeNoAck(err)
		self.invokeAck(err)
		self.returnFrames()
		self.releaseRaw()
		return
	}

	for self.groupFrameIndex < len(self.Frames) {
		maxFrames, maxMessageByteCount := self.groupChunkLimits()
		end := nextSendGroupChunkEndWithLimits(
			self.Frames,
			self.groupFrameIndex,
			maxFrames,
			maxMessageByteCount,
		)
		for _, frame := range self.Frames[self.groupFrameIndex:end] {
			MessagePoolReturn(frame.MessageBytes)
		}
		self.groupFrameIndex = end
		self.groupCompletion.firstRouteWrite(err)
		self.groupCompletion.noAckComplete(err)
		self.groupCompletion.terminal(err)
	}
	self.releaseRaw()
}

// SendMultiWithTimeout sends a batch of frames as ONE wire Pack to
// destination (one sequence number, one ack covering the batch). The frames
// must share a destination and ack lifetime — the return egress path uses it
// to coalesce a flow's socket-read batch, collapsing the per-frame
// route/transport handoffs to one for the whole batch. ackCallback fires
// once for the batch. Not a loopback path.
//
// Ownership follows the message pool send rule (see the message_pool.go
// header): the send takes ownership of the frames' message bytes AND of the
// `frames` slice itself, which the pack references asynchronously until the
// sequence marshals it. The caller must not reuse the slice's backing array
// after a successful send — build each batch in a fresh slice (or
// share/copy to retain).
func (self *Client) SendMultiWithTimeout(
	frames []*protocol.Frame,
	destinationId Id,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) bool {
	if len(frames) == 0 {
		return true
	}

	select {
	case <-self.ctx.Done():
		return false
	default:
	}

	resolved := self.resolveSendOptions(opts)

	sendPack := self.takeSendPack()
	*sendPack = SendPack{
		TransferOptions:              resolved.transferOptions,
		Frames:                       frames,
		Destination:                  destinationId,
		lifecycleObserver:            resolved.lifecycleObserver,
		noAckObserver:                resolved.noAckObserver,
		AckCallback:                  ackCallback,
		MessageByteCount:             MessageByteCount(frames),
		Ctx:                          resolved.ctx,
		EncryptionRole:               resolved.encryptionRole,
		EncryptionCompanion:          resolved.encryptionCompanion,
		transportWriteObserver:       resolved.transportWriteObserver,
		schedulingKey:                resolved.schedulingKey,
		logicalLane:                  resolved.logicalLane,
		logicalLaneExplicit:          resolved.logicalLaneExplicit,
		lifecycleUpstreamRecoverable: resolved.upstreamRecoverable,
		lifecycleHealthProbe:         resolved.healthProbe,
		retainAfterAckTimeout:        resolved.retainAfterAckTimeout,
		rawPool:                      self.rawSendPacks,
	}
	success, err := self.enqueueSendPack(sendPack, timeout)
	if !success {
		sendPack.returnEnvelope()
	}
	return success && err == nil
}

// sendMultiHopGroupWithTimeoutDetailed admits one logical frame group through
// a nonempty intermediary path. Wire-size chunking remains inside the selected
// SendSequence, so chunks preserve ordering and cannot rerun caller routing.
func (self *Client) sendMultiHopGroupWithTimeoutDetailed(
	frames []*protocol.Frame,
	destination MultiHopId,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	if destination.Len() == 0 {
		return false, errors.New("Must have at least one destination id.")
	}
	intermediaryIds, destinationId := destination.SplitTail()
	return self.sendGroupToWithTimeoutDetailed(
		frames,
		destinationId,
		intermediaryIds,
		ackCallback,
		timeout,
		opts...,
	)
}

// sendGroupWithTimeoutDetailed is the direct-destination counterpart used by
// provider socket-return batches. It retains one logical admission/callback
// while the selected SendSequence chooses H1- or H3-safe wire chunks.
func (self *Client) sendGroupWithTimeoutDetailed(
	frames []*protocol.Frame,
	destinationId Id,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	return self.sendGroupToWithTimeoutDetailed(
		frames,
		destinationId,
		MultiHopId{},
		ackCallback,
		timeout,
		opts...,
	)
}

func (self *Client) sendGroupToWithTimeoutDetailed(
	frames []*protocol.Frame,
	destinationId Id,
	intermediaryIds MultiHopId,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	return self.sendGroupToTargetWithTimeoutDetailed(frames, destinationId, intermediaryIds,
		ackCallback, nil, timeout, opts...)
}

// A native group already owns its typed target. Passing it directly avoids
// boxing an extra send option on every prequeue offer.
func (self *Client) sendGroupToTargetWithTimeoutDetailed(
	frames []*protocol.Frame,
	destinationId Id,
	intermediaryIds MultiHopId,
	ackCallback AckFunction,
	ackTarget sendAckTarget,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	if len(frames) == 0 {
		return true, nil
	}

	select {
	case <-self.ctx.Done():
		return false, errors.New("Done")
	default:
	}

	resolved := self.resolveSendOptions(opts)
	if ackTarget == nil {
		ackTarget = resolved.ackTarget
	}

	sendPack := self.takeSendPack()
	*sendPack = SendPack{
		TransferOptions:              resolved.transferOptions,
		Frames:                       frames,
		logicalGroup:                 true,
		lifecycleObserver:            resolved.lifecycleObserver,
		Destination:                  destinationId,
		noAckObserver:                resolved.noAckObserver,
		IntermediaryIds:              intermediaryIds,
		AckCallback:                  ackCallback,
		ackTarget:                    ackTarget,
		MessageByteCount:             MessageByteCount(frames),
		Ctx:                          resolved.ctx,
		EncryptionRole:               resolved.encryptionRole,
		EncryptionCompanion:          resolved.encryptionCompanion,
		transportWriteObserver:       resolved.transportWriteObserver,
		schedulingKey:                resolved.schedulingKey,
		logicalLane:                  resolved.logicalLane,
		logicalLaneExplicit:          resolved.logicalLaneExplicit,
		lifecycleUpstreamRecoverable: resolved.upstreamRecoverable,
		lifecycleHealthProbe:         resolved.healthProbe,
		retainAfterAckTimeout:        resolved.retainAfterAckTimeout,
		rawPool:                      self.rawSendPacks,
	}
	if resolved.expireGroupedProbe && 0 < timeout {
		sendPack.deadline = time.Now().Add(timeout)
	}
	success, err := self.enqueueSendPack(sendPack, timeout)
	if !success {
		sendPack.returnEnvelope()
	}
	return success, err
}

// A Pack for one of the client's own sends, from the envelopes its earlier
// sends returned when one is free. The caller sets every field, rawPool
// included. The Pack's owner returns it: the sequence or the loopback that
// took it at its terminal handoff (SendPack.releaseRaw), the send itself when
// it was refused.
func (self *Client) takeSendPack() *SendPack {
	select {
	case sendPack := <-self.rawSendPacks:
		return sendPack
	default:
		return &SendPack{}
	}
}

// Preserves the public send result while the internal path retains its refusal
// gate. Takes the frame's pool buffer on success only.
func (self *Client) sendWithTimeoutDetailed(
	frame *protocol.Frame,
	destinationId Id,
	intermediaryIds MultiHopId,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	success, err, _ := self.sendWithTimeoutAdmissionDetailed(
		frame, destinationId, intermediaryIds, ackCallback, timeout, opts...,
	)
	return success, err
}

// Takes the frame's pool buffer on success only. The extra local diagnostic
// identifies a synchronous false/nil refusal without changing the public result.
func (self *Client) sendWithTimeoutAdmissionDetailed(
	frame *protocol.Frame,
	destinationId Id,
	intermediaryIds MultiHopId,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) (bool, error, sendAdmissionBoundary) {
	select {
	case <-self.ctx.Done():
		return false, errors.New("Done"), sendAdmissionUnknown
	default:
	}

	resolved := self.resolveSendOptions(opts)

	messageByteCount := ByteCount(len(frame.MessageBytes))
	sendPack := self.takeSendPack()
	*sendPack = SendPack{
		TransferOptions: resolved.transferOptions,
		Frame:           frame,
		Destination:     destinationId,
		IntermediaryIds: intermediaryIds,
		// store the raw callback; invoked via safeAck so no per-send wrapper
		// closure is allocated.
		AckCallback:                  ackCallback,
		ackTarget:                    resolved.ackTarget,
		MessageByteCount:             messageByteCount,
		lifecycleObserver:            resolved.lifecycleObserver,
		noAckObserver:                resolved.noAckObserver,
		Ctx:                          resolved.ctx,
		EncryptionRole:               resolved.encryptionRole,
		EncryptionCompanion:          resolved.encryptionCompanion,
		transportWriteObserver:       resolved.transportWriteObserver,
		schedulingKey:                resolved.schedulingKey,
		logicalLane:                  resolved.logicalLane,
		logicalLaneExplicit:          resolved.logicalLaneExplicit,
		lifecycleUpstreamRecoverable: resolved.upstreamRecoverable,
		lifecycleHealthProbe:         resolved.healthProbe,
		retainAfterAckTimeout:        resolved.retainAfterAckTimeout,
		rawPool:                      self.rawSendPacks,
	}
	if 0 < timeout {
		sendPack.deadline = time.Now().Add(timeout)
	}
	noAck := !resolved.transferOptions.Ack
	if noAck {
		self.sendNoAckOfferedCount.Add(1)
	}
	success, err := self.enqueueSendPack(sendPack, timeout)
	if noAck && !(success && err == nil) {
		self.sendNoAckRefusedCount.Add(1)
	}
	if !success {
		admissionFailure := sendAdmissionUnknown
		if err == nil {
			admissionFailure = sendPack.admissionFailure
		}
		sendPack.returnEnvelope()
		return false, err, admissionFailure
	}
	// A successful consumer may already have returned or reused the Pack.
	return true, err, sendAdmissionUnknown
}

// The fully resolved values shared by single, batch, and raw sends.
type resolvedSendOptions struct {
	lifecycleObserver      func(SendPackLifecycleObservation)
	noAckObserver          func(NoAckSendObservation)
	ctx                    context.Context
	transferOptions        TransferOptions
	encryptionRole         sequenceTlsRole
	encryptionCompanion    bool
	expireGroupedProbe     bool
	transportWriteObserver func(TransportType)
	schedulingKey          sendSchedulingKey
	logicalLane            uint32
	logicalLaneExplicit    bool
	upstreamRecoverable    bool
	healthProbe            bool
	retainAfterAckTimeout  bool
	ackTarget              sendAckTarget
}

// Applies options left-to-right. A received TransferKey reproduces the exact
// receiver-visible lane and local encryption session; a later explicit option
// may intentionally derive a different reply contract policy.
func (self *Client) resolveSendOptions(opts []any) resolvedSendOptions {
	resolved := resolvedSendOptions{
		ctx:                 self.ctx,
		transferOptions:     self.settings.DefaultTransferOpts,
		encryptionRole:      sequenceTlsRoleClient,
		encryptionCompanion: self.settings.DefaultTransferOpts.CompanionContract,
	}
	transferKeySession := false
	for _, opt := range opts {
		switch v := opt.(type) {
		case TransferOptions:
			resolved.transferOptions = v
			if !transferKeySession {
				resolved.encryptionCompanion = v.CompanionContract
			}
		case transferOptionsNoBudget:
			resolved.transferOptions.NoBudget = true
		case transferOptionsDeliverImmediately:
			resolved.transferOptions.DeliverImmediately = true
		case transferOptionsSetAck:
			resolved.transferOptions.Ack = v.Ack
		case sendNoAckObserverOption:
			resolved.noAckObserver = v.observer
		case transferOptionsSetForceStream:
			resolved.transferOptions.ForceStream = v.ForceStream
		case transferOptionsSetCompanionContract:
			resolved.transferOptions.CompanionContract = v.CompanionContract
			if !transferKeySession {
				resolved.encryptionCompanion = v.CompanionContract
			}
		case TransferKey:
			transferKeySession = true
			resolved.transferOptions.ForceStream = v.ForceStream
			resolved.transferOptions.CompanionContract = v.CompanionContract
			if role, ok := sequenceTlsRoleFromProtobuf(v.EncryptionRole); ok {
				resolved.encryptionRole = role
			}
			resolved.encryptionCompanion = v.EncryptionCompanion
			// A key that states a lane reproduces it; a key that states none
			// leaves the lane to this sender's own gate. Zero is the legacy
			// and control lane and is also the value a key carries when it
			// says nothing about lanes, and the two cannot be told apart in
			// the field, so a stated zero is read as unstated: the gate's own
			// answer when it decides nothing is lane zero anyway, so the only
			// behaviour this changes is that a sender whose count and
			// capability allow hashing is no longer pinned by a key that never
			// meant to pin it (THROUGHPUTFIX §30.2).
			if 0 < v.LogicalLane {
				resolved.logicalLaneExplicit = true
				if v.LogicalLane <= maxLogicalDataLaneCount {
					resolved.logicalLane = v.LogicalLane
				} else {
					resolved.logicalLane = 0
				}
			}
		case transferCtx:
			resolved.ctx = v.Ctx
		case transportWriteOption:
			resolved.transportWriteObserver = v.observer
		case sendSchedulingKeyOption:
			resolved.schedulingKey = v.key
		case sendPackRecoveryOption:
			resolved.upstreamRecoverable = v.upstreamRecoverable
			resolved.retainAfterAckTimeout = v.retainAfterAckTimeout
		case sendPackHealthProbeOption:
			resolved.healthProbe = true
			resolved.expireGroupedProbe = v.expireGrouped
		case sendAckTargetOption:
			resolved.ackTarget = v.target
		case sendPackLifecycleObserverOption:
			resolved.lifecycleObserver = v.observer
		}
	}
	if resolved.transferOptions.DeliverImmediately {
		resolved.transferOptions.Ack = true
	}
	return resolved
}

// sendRawWithTimeoutDetailed is the internal v2+ raw-frame path for a direct
// destination. The frame is embedded in SendPack because no caller needs a
// separate protocol object; messageBytes ownership remains identical to
// SendWithTimeoutDetailed.
func (self *Client) sendRawWithTimeoutDetailed(
	messageType protocol.MessageType,
	messageBytes []byte,
	destinationId Id,
	ackTarget sendAckTarget,
	ackValue ByteCount,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	return self.sendRawToWithTimeoutDetailed(
		messageType,
		messageBytes,
		destinationId,
		MultiHopId{},
		ackTarget,
		ackValue,
		timeout,
		opts...,
	)
}

// sendRawMultiHopWithTimeoutDetailed is the multi-hop counterpart to
// sendRawWithTimeoutDetailed.
func (self *Client) sendRawMultiHopWithTimeoutDetailed(
	messageType protocol.MessageType,
	messageBytes []byte,
	destination MultiHopId,
	ackTarget sendAckTarget,
	ackValue ByteCount,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	if destination.Len() == 0 {
		return false, errors.New("Must have at least one destination id.")
	}
	intermediaryIds, destinationId := destination.SplitTail()
	return self.sendRawToWithTimeoutDetailed(
		messageType,
		messageBytes,
		destinationId,
		intermediaryIds,
		ackTarget,
		ackValue,
		timeout,
		opts...,
	)
}

func (self *Client) sendRawToWithTimeoutDetailed(
	messageType protocol.MessageType,
	messageBytes []byte,
	destinationId Id,
	intermediaryIds MultiHopId,
	ackTarget sendAckTarget,
	ackValue ByteCount,
	timeout time.Duration,
	opts ...any,
) (bool, error) {
	select {
	case <-self.ctx.Done():
		return false, errors.New("Done")
	default:
	}

	resolved := self.resolveSendOptions(opts)
	sendPack := self.takeSendPack()
	*sendPack = SendPack{
		TransferOptions:              resolved.transferOptions,
		Destination:                  destinationId,
		IntermediaryIds:              intermediaryIds,
		ackTarget:                    ackTarget,
		ackValue:                     ackValue,
		MessageByteCount:             ByteCount(len(messageBytes)),
		lifecycleObserver:            resolved.lifecycleObserver,
		noAckObserver:                resolved.noAckObserver,
		Ctx:                          resolved.ctx,
		EncryptionRole:               resolved.encryptionRole,
		EncryptionCompanion:          resolved.encryptionCompanion,
		transportWriteObserver:       resolved.transportWriteObserver,
		schedulingKey:                resolved.schedulingKey,
		logicalLane:                  resolved.logicalLane,
		logicalLaneExplicit:          resolved.logicalLaneExplicit,
		lifecycleUpstreamRecoverable: resolved.upstreamRecoverable,
		lifecycleHealthProbe:         resolved.healthProbe,
		retainAfterAckTimeout:        resolved.retainAfterAckTimeout,
		rawPool:                      self.rawSendPacks,
	}
	sendPack.singleFrameValue = protocol.Frame{
		MessageType:  messageType,
		MessageBytes: messageBytes,
		Raw:          true,
	}
	sendPack.Frame = &sendPack.singleFrameValue
	success, err := self.enqueueSendPack(sendPack, timeout)
	if !success {
		sendPack.releaseRaw()
	}
	return success, err
}

func (self *Client) enqueueSendPack(sendPack *SendPack, timeout time.Duration) (bool, error) {
	sendPack.admissionFailure = sendAdmissionUnknown
	ctx := sendPack.Ctx
	if sendPack.Destination == self.clientId {
		// loopback
		// fast path without arming a timer
		select {
		case self.loopback <- sendPack:
			return true, nil
		default:
		}

		if timeout < 0 {
			select {
			case <-ctx.Done():
				return false, errors.New("Done")
			case <-self.ctx.Done():
				return false, errors.New("Done")
			case self.loopback <- sendPack:
				return true, nil
			}
		} else if timeout == 0 {
			select {
			case <-ctx.Done():
				return false, errors.New("Done")
			case <-self.ctx.Done():
				return false, errors.New("Done")
			case self.loopback <- sendPack:
				return true, nil
			default:
				sendPack.admissionFailure = sendAdmissionLoopback
				return false, nil
			}
		} else {
			select {
			case <-ctx.Done():
				return false, errors.New("Done")
			case <-self.ctx.Done():
				return false, errors.New("Done")
			case self.loopback <- sendPack:
				return true, nil
			case <-time.After(timeout):
				sendPack.admissionFailure = sendAdmissionLoopback
				return false, nil
			}
		}
	} else {
		self.startSendPackLifecycle(sendPack)
		noAckObserver := sendPack.noAckObserver
		// An override is only a candidate observer until a requested NoAck send
		// starts its token. ACK sends must not retain it in their completion
		// record, or they emit an unmatched NoAck terminal event with token zero.
		sendPack.noAckObserver = nil
		if noAckObserver == nil {
			noAckObserver = self.settings.SendBufferSettings.NoAckSendObserver
		}
		if noAckObserver != nil && !sendPack.Ack {
			token := self.noAckSendToken.Add(1)
			sendPack.noAckObserver = noAckObserver
			sendPack.noAckClientId = self.clientId
			sendPack.noAckToken = token
			noAckObserver(NoAckSendObservation{
				Phase:         NoAckSendPhaseStarted,
				ClientId:      self.clientId,
				DestinationId: sendPack.Destination,
				Token:         token,
			})
		}
		success, err := self.sendBuffer.Pack(sendPack, timeout)
		if !success {
			observationErr := err
			if observationErr == nil {
				observationErr = ErrSendPackNotAdmitted
			}
			if sendPack.lifecycleObserver != nil {
				observationErr = &SendPackAdmissionError{
					Boundary: sendPack.admissionFailure.String(),
					Timeout:  timeout,
					Err:      observationErr,
				}
			}
			sendPack.completeLifecycleWithoutRouteWrite(observationErr)
			if sendPack.noAckObserver != nil {
				noAckErr := err
				if noAckErr == nil {
					noAckErr = ErrNoAckSendNotAdmitted
				}
				sendPack.completeNoAck(noAckErr)
			}
		}
		return success, err
	}
}

// startSendPackLifecycle assigns the per-Client token before admission and
// publishes the immutable Started identity. A rebuilt Client intentionally
// restarts this counter; shared trackers namespace each observer registration.
func (self *Client) startSendPackLifecycle(sendPack *SendPack) {
	lifecycleObserver := sendPack.lifecycleObserver
	if lifecycleObserver == nil {
		lifecycleObserver = self.settings.SendBufferSettings.SendPackLifecycleObserver
	}
	if lifecycleObserver == nil {
		return
	}
	token := self.sendPackLifecycleToken.Add(1)
	messageType := protocol.MessageType(0)
	if sendPack.Frame != nil {
		messageType = sendPack.Frame.MessageType
	} else if 0 < len(sendPack.Frames) && sendPack.Frames[0] != nil {
		messageType = sendPack.Frames[0].MessageType
	}
	sendPack.lifecycleObserver = lifecycleObserver
	sendPack.lifecycleClientId = self.clientId
	sendPack.lifecycleToken = token
	sendPack.lifecycleMessageType = messageType
	safeSendPackLifecycleObserve(lifecycleObserver, SendPackLifecycleObservation{
		Phase:               SendPackLifecyclePhaseStarted,
		ClientId:            self.clientId,
		DestinationId:       sendPack.Destination,
		Token:               token,
		AckRequired:         sendPack.Ack,
		MessageType:         messageType,
		UpstreamRecoverable: sendPack.lifecycleUpstreamRecoverable,
		HealthProbe:         sendPack.lifecycleHealthProbe,
	})
}

// Enqueues one control frame within a bounded wait.
func (self *Client) SendControlWithTimeout(
	frame *protocol.Frame,
	ackCallback AckFunction,
	timeout time.Duration,
	opts ...any,
) bool {
	opts = append(opts, NoBudget())
	return self.SendWithTimeout(
		frame,
		ControlId,
		ackCallback,
		timeout,
		opts...,
	)
}

// Enqueues one direct frame with sender backpressure. A reply passes the
// callback source id as the destination and peer.TransferKey as an option.
func (self *Client) Send(
	frame *protocol.Frame,
	destinationId Id,
	ackCallback AckFunction,
	opts ...any,
) bool {
	return self.SendWithTimeout(frame, destinationId, ackCallback, -1, opts...)
}

// Enqueues one control frame with sender backpressure.
func (self *Client) SendControl(
	frame *protocol.Frame,
	ackCallback AckFunction,
	opts ...any,
) bool {
	opts = append(opts, NoBudget())
	return self.Send(
		frame,
		ControlId,
		ackCallback,
		opts...,
	)
}

// Enqueues one frame through a nonempty intermediary path with backpressure.
func (self *Client) SendMultiHop(
	frame *protocol.Frame,
	destination MultiHopId,
	ackCallback AckFunction,
	opts ...any,
) bool {
	return self.SendMultiHopWithTimeout(frame, destination, ackCallback, -1, opts...)
}

// ReceiveFunction
func (self *Client) receive(source TransferPath, frames []*protocol.Frame, peer Peer) {
	self.observeNetworkQualityPeer(source, peer)
	// subprotocol frames and queries are consumed here (subprotocol.go); the
	// generic callbacks get the rest of the batch
	// a batch made entirely of them is finished here; an empty batch handed
	// in still reaches the callbacks as it always has
	if 0 < len(frames) {
		frames = self.dispatchSubprotocolFrames(source, frames, peer)
		if len(frames) == 0 {
			return
		}
	}
	for _, receiveCallback := range self.receiveCallbacks.Get() {
		c := func() any {
			return HandleError(func() {
				receiveCallback(source, frames, peer)
			})
		}
		if self.log.V(2).Enabled() {
			TraceWithReturn(
				fmt.Sprintf("[c]receive callback %s %s", self.clientTag, CallbackName(receiveCallback)),
				c,
			)
		} else {
			c()
		}
	}
}

// Counts a receive-side Pack that could not be handed to its sequence
// immediately. Transfer retransmission is responsible for recovery.
func (self *Client) recordReceivePackHandoffDrop(messageByteCount ByteCount) {
	count := self.receivePackHandoffDropCount.Add(1)
	byteCount := self.receivePackHandoffDropByteCount.Add(uint64(messageByteCount))
	if count&(count-1) == 0 && self.log.V(1).Enabled() {
		self.log.Infof(
			"[cr]drop pack handoff count=%d bytes=%d\n",
			count,
			byteCount,
		)
	}
}

// Counts an inbound ACK that could not be handed to a live send sequence
// immediately. A later cumulative ACK or an ordinary Transfer retry recovers.
func (self *Client) recordReceiveAckHandoffDrop() {
	count := self.receiveAckHandoffDropCount.Add(1)
	if count&(count-1) == 0 && self.log.V(1).Enabled() {
		self.log.Infof("[cr]drop ack handoff count=%d\n", count)
	}
}

func (self *Client) recordReceiveAckHandoff(result receiveAckHandoffResult) {
	switch result {
	case receiveAckHandoffAccepted:
		return
	case receiveAckHandoffAcceptedAfterWait:
		self.receiveAckHandoffWaitCount.Add(1)
		self.receiveAckHandoffWaitSuccess.Add(1)
		return
	case receiveAckHandoffQueueWaitTimeout:
		self.receiveAckHandoffWaitCount.Add(1)
		self.receiveAckHandoffQueueFullCount.Add(1)
	case receiveAckHandoffQueueFull:
		self.receiveAckHandoffQueueFullCount.Add(1)
	case receiveAckHandoffSequenceMissing:
		self.receiveAckHandoffMissCount.Add(1)
	}
	self.recordReceiveAckHandoffDrop()
}

// Records only the ACK writer's carrier-queue boundary. Marshal, encryption,
// and ACK compression happen before this interval; a blocked result therefore
// identifies the contention a priority lane would actually remove. The
// counters are intentionally primitive so the mobile sampler can read them
// without installing an observer on the ACK hot path.
func (self *Client) recordReceiveAckRouteWrite(
	transportType TransportType,
	waitDuration time.Duration,
	blocked bool,
	priority bool,
	err error,
) {
	self.recordReceiveAckRouteWriteDisposition(transportType, waitDuration, blocked, priority, err, transferWriteDisposition{})
}

// Adds failure-only evidence without changing the legacy success/wait accounting.
func (self *Client) recordReceiveAckRouteWriteDisposition(
	transportType TransportType,
	waitDuration time.Duration,
	blocked bool,
	priority bool,
	err error,
	disposition transferWriteDisposition,
) {
	slot := ackTransportSlot(transportType)
	self.receiveAckRouteWriteCount.Add(1)
	self.receiveAckRouteWriteCountByTransport[slot].Add(1)
	if priority {
		self.receiveAckRoutePriorityWriteCount.Add(1)
	}
	if err != nil {
		self.receiveAckRouteWriteErrorCount.Add(1)
		kind := disposition.failureKind
		if kind == transferWriteFailureNone {
			kind = transferWriteFailureFromError(err)
		}
		if kind == transferWriteFailureRouteTimeout {
			self.receiveAckRouteWriteTimeoutByTransport[slot].Add(1)
		}
		self.receiveAckRouteWriteFailures.record(kind, disposition)
		self.ackRouteWriteFailureOwner.record(kind, disposition)
	}
	if !blocked || waitDuration <= 0 {
		return
	}
	self.receiveAckRouteWriteBlockedCount.Add(1)
	waitNanoseconds := uint64(waitDuration)
	self.receiveAckRouteWriteWaitNanoseconds.Add(waitNanoseconds)
	self.receiveAckRouteWriteWaitNanosByTransport[slot].Add(waitNanoseconds)
	updateAtomicMaximum(&self.receiveAckRouteWriteMaxWaitNanos, waitNanoseconds)
}

// ForwardFunction
// forward dispatches to the forward callbacks. It is itself a `ForwardFunction`:
// the bytes are valid only for the duration of the call, and the caller returns
// them after (mirrors `receive`).
func (self *Client) forward(path TransferPath, transferFrameBytes []byte) {
	for _, forwardCallback := range self.forwardCallbacks.Get() {
		c := func() any {
			return HandleError(func() {
				forwardCallback(path, transferFrameBytes)
			})
		}
		if self.log.V(2).Enabled() {
			TraceWithReturn(
				fmt.Sprintf("[c]forward callback %s %s", self.clientTag, CallbackName(forwardCallback)),
				c,
			)
		} else {
			c()
		}
	}
}

// AddTransportDelayStatsCallback subscribes to the per-interval delay stats of
// every transport of this client (DELAY.md §9). Callbacks run on transport
// goroutines and must not block.
func (self *Client) AddTransportDelayStatsCallback(callback TransportDelayStatsFunction) func() {
	return self.routeManager.addTransportDelayStatsCallback(callback)
}

func (self *Client) AddReceiveCallback(receiveCallback ReceiveFunction) func() {
	callbackId := self.receiveCallbacks.Add(receiveCallback)
	return func() {
		self.receiveCallbacks.Remove(callbackId)
	}
}

func (self *Client) AddForwardCallback(forwardCallback ForwardFunction) func() {
	callbackId := self.forwardCallbacks.Add(forwardCallback)
	return func() {
		self.forwardCallbacks.Remove(callbackId)
	}
}

func (self *Client) run() {
	defer self.releaseReceiveDecodeMemory()
	var workerWaitGroup sync.WaitGroup
	defer func() {
		self.cancel()
		workerWaitGroup.Wait()
	}()

	// receive
	multiRouteReader := self.routeManager.OpenMultiRouteReader(DestinationId(self.clientId))
	defer self.routeManager.CloseMultiRouteReader(multiRouteReader)

	updatePeerAudit := func(source TransferPath, callback func(*PeerAudit)) {
		// immediately send peer audits at this level
		peerAudit := NewSequencePeerAudit(self, source, 0)
		peerAudit.Update(callback)
		peerAudit.Complete()
	}

	// control ping
	if self.clientId != ControlId && 0 < self.settings.ControlPingTimeout {
		workerWaitGroup.Add(1)
		go func() {
			defer workerWaitGroup.Done()
			HandleError(func() {
				for {
					// uniform timeout with mean `ControlPingTimeout`
					timeout := time.Duration(mathrand.Int64N(int64(2 * self.settings.ControlPingTimeout)))
					select {
					case <-self.ctx.Done():
						return
					case <-WakeupAfter(timeout, self.settings.ControlPingTimeout):
					}

					ack := make(chan error)
					frame, err := ToFrame(&protocol.ControlPing{}, self.settings.ProtocolVersion)
					if err != nil {
						self.log.Errorf("[c]could not create ping frame = %s", err)
						continue
					}

					success := self.SendControl(frame, func(err error) {
						select {
						case ack <- err:
						case <-self.ctx.Done():
						}
					})
					if !success {
						// the send did not take the frame: no ack will ever fire, so
						// free the frame and try again next interval instead of
						// wedging this loop on an ack that cannot come
						MessagePoolReturn(frame.MessageBytes)
						continue
					}
					// wait for the ack before sending another ping
					select {
					case err := <-ack:
						if err == nil {
							self.log.Infof("[c]ping\n")
						} else {
							self.log.Infof("[c]ping err = %s\n", err)
						}
					case <-self.ctx.Done():
						return
					}
				}
			})
		}()
	}

	// loopback messages must be serialized
	workerWaitGroup.Add(1)
	go func() {
		defer workerWaitGroup.Done()
		HandleError(func() {
			for {
				select {
				case <-self.ctx.Done():
					return
				case sendPack := <-self.loopback:
					func() {
						defer func() {
							if self.beforeLoopbackReleaseForTest != nil {
								self.beforeLoopbackReleaseForTest()
							}
							sendPack.returnFrames()
							sendPack.releaseRaw()
						}()
						HandleError(func() {
							// Local delivery does not create a retained wire item.
							sendPack.dispositionRange(0, len(sendPack.frameList())).complete(false)
							source := SourceId(self.clientId)
							self.receive(
								source,
								sendPack.frameList(),
								Peer{
									ProvideMode: protocol.ProvideMode_Network,
									TransferKey: TransferKey{
										ForceStream:         sendPack.ForceStream,
										CompanionContract:   sendPack.CompanionContract,
										EncryptionRole:      sendPack.EncryptionRole.complement().toProtobuf(),
										EncryptionCompanion: sendPack.EncryptionCompanion,
										LogicalLane:         sendPack.logicalLane,
									},
								},
							)
							sendPack.invokeAck(nil)
						}, func(err error) {
							sendPack.invokeAck(err)
						})
					}()
				}
			}
		}, self.cancel)
	}()

	fallbackRecoveryBudget := newRouteRecoveryBudget(self.settings.RouteRecoverySettings)
	var h1ReceiveCredit platformH1ReceiveCredit
	defer h1ReceiveCredit.release()
	var ackHeld decodedHeldMessages
	for {
		// The preceding root was returned or handed to Pack. One value receipt
		// spans all continue/error paths, with one defer for abnormal run exit.
		h1ReceiveCredit.release()
		select {
		case <-self.ctx.Done():
			return
		default:
		}

		var transferFrameBytes []byte
		var transportType TransportType
		var receiveWireLimit int
		// the only source the delivering route vouches for, zero when it
		// binds none (TransferCarrierProperties.boundSourceId)
		var boundSourceId Id
		var platformAttributesSource bool
		recoveryBudget := fallbackRecoveryBudget
		var carrier *receivePackCarrier
		var forwardingLane *streamForwardingReceiveLane
		var forwardingAssociation *streamForwardingAssociation
		var forwardingClass byte
		var err error
		c := func() error {
			if carrierReader, ok := multiRouteReader.(transferCarrierMultiRouteReader); ok {
				var disposition transferReceiveDisposition
				transferFrameBytes, disposition, err = carrierReader.readWithCarrier(
					self.ctx,
					self.settings.ReadTimeout,
				)
				transportType = disposition.transportType
				receiveWireLimit = disposition.maxMessageByteCount
				h1ReceiveCredit = disposition.h1Credit
				boundSourceId = disposition.boundSourceId
				platformAttributesSource = disposition.platformAttributesSource
				recoveryBudget = disposition.recoveryBudget
				carrier = disposition.receivePackCarrier
				forwardingLane = disposition.forwardingReceive
			} else if transportReader, ok := multiRouteReader.(TransportMultiRouteReader); ok {
				transferFrameBytes, transportType, err = transportReader.ReadWithTransport(
					self.ctx,
					self.settings.ReadTimeout,
				)
			} else {
				transferFrameBytes, err = multiRouteReader.Read(self.ctx, self.settings.ReadTimeout)
				transportType = TransportTypeUnknown
			}
			return err
		}
		if self.log.V(2).Enabled() {
			TraceWithReturn(
				fmt.Sprintf("[c]multi route read %s<-", self.clientTag),
				c,
			)
		} else {
			c()
		}
		if err != nil {
			continue
		}

		if transportType == TransportTypeP2p && boundSourceId != (Id{}) && forwardingLane != nil && hasStreamForwardingTrailer(transferFrameBytes) {
			inner, association, class, verified := forwardingLane.open(transferFrameBytes, self.clientId, boundSourceId)
			if verified {
				transferFrameBytes = inner
				forwardingAssociation, forwardingClass = association, class
				boundSourceId = association.receivePath.SourceId
			} else {
				// A direct adjacent peer's ordinary payload can coincidentally end in
				// the fixed marker. It retains only its original route attribution.
				plainPath, present, valid := parseFilteredTransferPath(transferFrameBytes)
				if !valid || !present || plainPath.SourceId != boundSourceId {
					self.receiveForgedSourceDropCount.Add(1)
					MessagePoolReturn(transferFrameBytes)
					continue
				}
			}
		}
		// Capture local ingress before decode, application handoff, and ACK compression.
		receivedAtNanos := self.feedbackTimeNanos(time.Now())
		progressObserver := self.settings.ReceiveBufferSettings.ProgressObserver
		progress := beginTransferProgress(progressObserver, TransferProgressEvent{
			Stage: "receive_wire", ClientId: self.clientId, TransportType: transportType,
		}, transferFrameBytes)

		// at this point, the route is expected to have already parsed the transfer frame
		// and applied basic validation and source/destination checks
		// because of this, errors in parsing the `FilteredTransferFrame` are not expected
		// decode a minimal subset of the full message needed to make a routing decision
		path, err := FilteredTransferPath(transferFrameBytes)
		if err != nil {
			// bad protobuf (unexpected, see route note above)
			MessagePoolReturn(transferFrameBytes)
			continue
		}
		if path.IsStream() {
			if self.log.V(1).Enabled() {
				self.log.Infof("[cr] %s cannot route message with stream\n", self.clientTag)
			}
			MessagePoolReturn(transferFrameBytes)
			continue
		}
		// Only the platform relay, an exact adjacent peer, or the verified
		// forwarding association above may attribute cleartext to a source.
		if boundSourceId != (Id{}) {
			platformAttributesSource = false
		}
		sourceAuthenticated := platformAttributesSource || boundSourceId != (Id{}) && boundSourceId == path.SourceId
		if !platformAttributesSource && (path.SourceId == ControlId || path.SourceId == self.clientId ||
			boundSourceId != (Id{}) && boundSourceId != path.SourceId) {
			self.receiveForgedSourceDropCount.Add(1)
			MessagePoolReturn(transferFrameBytes)
			continue
		}
		if !sourceAuthenticated {
			// An unbound custom route can deliver records for an existing
			// session. Reject other bodies before allocating any named state.
			scan, status := scanReceiveMemoryPack(transferFrameBytes, path)
			if path.DestinationId != self.clientId || status == receiveMemoryPackScanInvalid || !scan.encrypted {
				self.receiveForgedSourceDropCount.Add(1)
				MessagePoolReturn(transferFrameBytes)
				continue
			}
		}

		source := path.SourceMask()

		if self.log.V(1).Enabled() {
			self.log.Infof("[cr] %s %s<-%s s(%s)\n", self.clientTag, path.DestinationId, path.SourceId, path.StreamId)
		}

		if path.DestinationId == self.clientId {
			// The exact selected carrier bound is paid before any decrypt or
			// copied decode. Unknown carriers acquire only observed capacity.
			if !self.prepareReceiveDecodeMemory(transferFrameBytes, receiveWireLimit) {
				self.receiveDecodePressureDropCount.Add(1)
				self.noteReceiveDecodeRefused(path.SourceId, transferFrameBytes)
				MessagePoolReturn(transferFrameBytes)
				continue
			}
			// the transports have typically not parsed the full `TransferFrame`
			// on error, discard the message and report the peer
			decodedFrame := inboundDecodedTransferFrames.take()
			decodedFrame.ackHeld = &ackHeld
			transferFrame := &decodedFrame.frame
			// hand-rolled copy-safe decode (no reflection); skips the outer
			// transfer_path (routing already parsed it via FilteredTransferPath)
			// and the deprecated message_type. See frame_protobuf.go.
			if decoded, pressure := self.unmarshalReceiveMemoryFrame(transferFrameBytes, decodedFrame, false, path, false, sequenceTlsRoleServer, false); !decoded {
				if !pressure {
					updatePeerAudit(source, func(a *PeerAudit) {
						a.badMessage(ByteCount(len(transferFrameBytes)))
					})
				}
				MessagePoolReturn(transferFrameBytes)
				inboundDecodedTransferFrames.put(decodedFrame)
				continue
			}

			// unwrapped tracks whether the frame arrived on the wire as
			// plaintext (true) or wrapped (false). Propagated through the
			// ReceivePack → receiveItem → ack path so an ack mirrors the
			// wrap state of the messages it acknowledges. Mirroring keeps
			// acks legible to peers whose ciphers haven't come up yet.
			unwrapped := true

			// receiveRole is the local per-peer session role that owns this
			// inbound stream, handed to the ReceiveBuffer so the
			// ReceiveSequence holds the right session. Default server: normal
			// peer data (the peer is the TLS client) decrypts under our
			// server session. Adjusted below to the role that actually
			// decrypted a wrapped frame, and to client for a plaintext
			// EncryptedControl carrier (the peer's server-role stream).
			receiveRole := sequenceTlsRoleServer
			// receiveCompanion is the local session identity companion owning
			// this inbound stream (not complemented). Default false; set below
			// from the decrypting session, the plaintext companion hint, or the
			// EncryptedControl.
			receiveCompanion := false

			// outer encrypted wrap: the inner bytes are themselves a
			// `TransferFrame`. A per-peer session for `source` carries the
			// cipher. Forwarders never see this branch — they only look at
			// the outer TransferPath, which is plaintext.
			if 0 < len(transferFrame.EncryptedTransferFrame) {
				// A direct lane that exhausted its failed opens waits for its next
				// window. Plaintext handshake repair and other lanes keep running.
				if !platformAttributesSource && forwardingAssociation == nil && !recoveryBudget.canTry(time.Now()) {
					MessagePoolReturn(transferFrameBytes)
					inboundDecodedTransferFrames.put(decodedFrame)
					continue
				}
				unwrapped = false
				// Unwrap is fully non-blocking: if no session can decrypt
				// yet, drop the frame and let the sender's resend recover. A
				// client-role send sequence restarts the handshake on its
				// next burst, so a peer that lost (or never built) its
				// responder session rebuilds it — the drop is transient, not
				// a wedge. Keeping the unwrap path wait-free means no single
				// peer can park the single-threaded, all-peers receive loop.
				unwrappedTransferFrameBytes, decryptRole, decryptCompanion, err := self.unwrapFrame(
					path.SourceId, transferFrame.GetSessionRole(), transferFrame.SessionCompanion, transferFrame.EncryptedTransferFrame)
				if err != nil {
					if self.log.V(1).Enabled() {
						self.log.Infof("[cr]unwrap err = %s\n", err)
					}
					// Charge failed opens even when no valid role hint permits recovery.
					// Direct feedback requires an attributed source and its existing session.
					// The authenticated platform relay can bootstrap a bounded recovery slot.
					feedback := forwardingAssociation == nil && recoveryBudget.allow(time.Now()) && !errors.Is(err, errInboundKeyHistoryBlocked)
					if senderRole, ok := sequenceTlsRoleFromProtobuf(transferFrame.GetSessionRole()); feedback && ok && sourceAuthenticated {
						nackCompanion := false
						if transferFrame.SessionCompanion != nil {
							nackCompanion = *transferFrame.SessionCompanion
						}
						self.encryptionSessionManager.NotifyUndecryptableWrap(
							path.SourceId, senderRole, nackCompanion, platformAttributesSource)
					}
					MessagePoolReturn(transferFrameBytes)
					inboundDecodedTransferFrames.put(decodedFrame)
					continue
				}
				if forwardingAssociation != nil && forwardingClass == streamForwardingWrap {
					innerClass, reciprocal := forwardingAssociation.classifyFrame(
						unwrappedTransferFrameBytes, forwardingAssociation.receivePath, nil)
					if innerClass != streamForwardingPack && innerClass != streamForwardingAck ||
						!forwardingAssociation.currentReciprocal(reciprocal) {
						MessagePoolReturn(unwrappedTransferFrameBytes)
						MessagePoolReturn(transferFrameBytes)
						inboundDecodedTransferFrames.put(decodedFrame)
						continue
					}
					if innerClass == streamForwardingPack && reciprocal != nil {
						reciprocal.peerConfirmed.Store(true)
					}
				}
				receiveRole = decryptRole
				receiveCompanion = decryptCompanion
				// inner frame: decode the path too — it is tamper-checked against
				// the routing path below.
				innerDecodedFrame := inboundDecodedTransferFrames.take()
				innerDecodedFrame.ackHeld = &ackHeld
				if decoded, pressure := self.unmarshalReceiveMemoryFrame(unwrappedTransferFrameBytes, innerDecodedFrame, true, path, true, decryptRole, decryptCompanion); !decoded {
					if !pressure {
						updatePeerAudit(source, func(a *PeerAudit) {
							a.badMessage(ByteCount(len(transferFrameBytes)))
						})
					}
					MessagePoolReturn(transferFrameBytes)
					MessagePoolReturn(unwrappedTransferFrameBytes)
					inboundDecodedTransferFrames.put(decodedFrame)
					inboundDecodedTransferFrames.put(innerDecodedFrame)
					continue
				}
				unwrappedTransferFrame := &innerDecodedFrame.frame
				// the inner TransferPath is AEAD-authenticated; the outer
				// is only the routing hint. A mismatch implies tampering
				// in flight or a routing/sender bug. Drop and audit.
				unwrappedPath, err := TransferPathFromProtobuf(unwrappedTransferFrame.TransferPath)
				if err != nil || unwrappedPath != path {
					if self.log.V(1).Enabled() {
						self.log.Infof("[cr] %s outer/inner TransferPath mismatch from %s\n", self.clientTag, path.SourceId)
					}
					updatePeerAudit(source, func(a *PeerAudit) {
						a.badMessage(ByteCount(len(transferFrameBytes)))
					})
					MessagePoolReturn(transferFrameBytes)
					MessagePoolReturn(unwrappedTransferFrameBytes)
					inboundDecodedTransferFrames.put(decodedFrame)
					inboundDecodedTransferFrames.put(innerDecodedFrame)
					continue
				}
				MessagePoolReturn(transferFrameBytes)
				inboundDecodedTransferFrames.put(decodedFrame)
				transferFrameBytes = unwrappedTransferFrameBytes
				decodedFrame = innerDecodedFrame
				transferFrame = unwrappedTransferFrame
			}

			// A plaintext pack with a sender-role hint is the peer's
			// EncryptedControl carrier (its server-role stream). Map the whole
			// sequence to the complement local session — across both the EC packs
			// and the non-EC open/contract packs — so they share one receive
			// sequence; deriving the role per-pack (from the EC frames below)
			// would split the open pack off and gap the handshake. Wrapped packs
			// use the decrypt role from above; the no-hint default is server. The
			// companion hint, when present, pins the companion session (shared by
			// both peers, so taken as-is, not complemented).
			if unwrapped {
				if senderRole, ok := sequenceTlsRoleFromProtobuf(transferFrame.GetSessionRole()); ok {
					receiveRole = senderRole.complement()
				}
				if transferFrame.SessionCompanion != nil {
					receiveCompanion = transferFrame.GetSessionCompanion()
				}
			}

			ack := transferFrame.Ack
			pack := transferFrame.Pack

			if frame := transferFrame.GetFrame(); frame != nil {

				switch frame.GetMessageType() {
				case protocol.MessageType_TransferAck:
					ack = &protocol.Ack{}
					if err := decodeLegacyAck(frame.GetMessageBytes(), ack); err != nil {
						// bad protobuf
						updatePeerAudit(source, func(a *PeerAudit) {
							a.badMessage(ByteCount(len(transferFrameBytes)))
						})
						MessagePoolReturn(transferFrameBytes)
						inboundDecodedTransferFrames.put(decodedFrame)
						continue
					}

				case protocol.MessageType_TransferPack:
					pack = &protocol.Pack{}
					if err := ProtoUnmarshal(frame.GetMessageBytes(), pack); err != nil {
						// bad protobuf
						updatePeerAudit(source, func(a *PeerAudit) {
							a.badMessage(ByteCount(len(transferFrameBytes)))
						})
						MessagePoolReturn(transferFrameBytes)
						inboundDecodedTransferFrames.put(decodedFrame)
						continue
					}

				default:
					updatePeerAudit(source, func(a *PeerAudit) {
						a.badMessage(ByteCount(len(transferFrameBytes)))
					})
					MessagePoolReturn(transferFrameBytes)
					inboundDecodedTransferFrames.put(decodedFrame)
					continue
				}
				// The v1 carrier bytes were pooled by the outer decoder only
				// for this synchronous inner unmarshal. The resulting ack/pack
				// owns its own proto-decoded fields.
				returnDecodedFrameMessageBytes(frame)
				transferFrame.Frame = nil
			}

			// TransferFrame carries exactly one data-plane body. Rejecting both
			// absent closes a buffer leak on malformed input; rejecting both
			// present avoids handing the same owned wire buffer to two consumers.
			if (ack == nil) == (pack == nil) {
				updatePeerAudit(source, func(a *PeerAudit) {
					a.badMessage(ByteCount(len(transferFrameBytes)))
				})
				if decodedFrame.packOwner == nil {
					returnDecodedPackMessageBytes(pack)
				}
				MessagePoolReturn(transferFrameBytes)
				inboundDecodedTransferFrames.put(decodedFrame)
				continue
			}

			// the peer is there and its path delivers, an acknowledgement or a
			// resend included, but not a report that it cannot open what it
			// received (transfer_peer_progress.go)
			if !unknownWrapReport(pack) && !namesNoArrival(ack) {
				self.notePeerArrival(source.SourceId)
			}

			if ack != nil {
				c := func() bool {
					defer MessagePoolReturn(transferFrameBytes)
					receiveAck, err := receiveAckMessageFromProtocol(ack)
					if err != nil {
						self.recordReceiveAckHandoffDrop()
						return false
					}
					ackProgress := progress
					if progressObserver != nil {
						ackProgress.Stage = "receive_ack_begin"
						ackProgress.PeerId = source.SourceId
						ackProgress.SequenceId, _ = IdFromBytes(ack.SequenceId)
						ackProgress.MessageId = receiveAck.messageId
						ackProgress.Selective = receiveAck.selective
						ackProgress = beginTransferProgress(progressObserver, ackProgress, nil)
					}
					// This pump reads every sequence and route. A busy ACK owner
					// must not stop it from reaching other feedback or data.
					result := self.sendBuffer.ackMessageDetailed(
						source.SourceId,
						receiveAck,
						0,
						streamForwardingIngress(path, carrier, ack)...,
					)
					self.recordReceiveAckHandoff(result)
					if progressObserver != nil {
						ackProgress.Outcome = transferProgressAckOutcome(result)
					}
					endTransferProgress(progressObserver, ackProgress, "receive_ack_end",
						result == receiveAckHandoffAccepted || result == receiveAckHandoffAcceptedAfterWait, nil)
					return result == receiveAckHandoffAccepted ||
						result == receiveAckHandoffAcceptedAfterWait
				}
				if self.log.V(2).Enabled() {
					TraceWithReturn(
						fmt.Sprintf("[cr]ack %s %s<-%s s(%s)", self.clientTag, path.DestinationId, path.SourceId, path.SourceId),
						c,
					)
				} else {
					c()
				}
				inboundDecodedTransferFrames.put(decodedFrame)
				continue
			}
			{
				sequenceId, err := IdFromBytes(pack.SequenceId)
				if err != nil {
					// bad protobuf
					if decodedFrame.packOwner == nil {
						returnDecodedPackMessageBytes(pack)
					}
					MessagePoolReturn(transferFrameBytes)
					inboundDecodedTransferFrames.put(decodedFrame)
					continue
				}
				// Optimistic EC apply: deliver EncryptedControl frames straight to
				// the per-peer session from the receive loop, bypassing the in-order
				// ReceiveSequence drain (which can stall on a sequence gap from a
				// transport reform or loss). EC frames only piggyback that ordering
				// to reuse the retransmit/route plumbing; each handler below is safe
				// to invoke off-order:
				//   - Handshake: gated on `IsAwaitingClientFinished` + a record-prefix
				//     check in `OptimisticallyDeliverHandshake` that rejects
				//     ClientHello-shaped retransmits, so no duplicate bytes reach the
				//     TLS state machine.
				//   - IdentityProof: `receivePeerIdentityProof` short-circuits once
				//     verified, failed, or already buffered — safe to re-deliver.
				// The ReceiveSequence's later in-order delivery still runs and
				// short-circuits in both handlers (just a re-unmarshal). Gated on
				// `unwrapped` (EC packs are always ForceUnwrapped) to skip the
				// wrapped app-data hot path.
				if unwrapped && self.encryptionSessionManager != nil {
					for _, frame := range pack.Frames {
						if frame == nil || frame.MessageType != protocol.MessageType_TransferEncryptedControl {
							continue
						}
						ec := &protocol.EncryptedControl{}
						if err := ProtoUnmarshal(frame.MessageBytes, ec); err != nil {
							continue
						}
						senderRole, ok := sequenceTlsRoleFromProtobuf(ec.SessionRole)
						if !ok {
							continue
						}
						// This stream maps to the complement local session —
						// the one the EncryptedControl drives — keyed by the
						// EC's echoed identity companion. The receive sequence
						// holds it (keeping it alive through the handshake),
						// matching where the EC routes below.
						receiveRole = senderRole.complement()
						receiveCompanion = ec.GetCompanion()
						// Optimistically apply to the complement local session
						// if it already exists; the ReceiveSequence's in-order
						// delivery getOrCreates it otherwise.
						session := self.encryptionSessionManager.Lookup(path.SourceId, senderRole.complement(), ec.GetCompanion())
						if session == nil {
							continue
						}
						var controlEpochId Id
						if raw := ec.GetEpochId(); 0 < len(raw) {
							parsed, err := IdFromBytes(raw)
							if err != nil {
								continue
							}
							controlEpochId = parsed
						}
						// every delivery path records the peer's request for
						// this side's post-quantum identity proof
						session.observePostQuantumIdentityRequest(ec)
						switch ec.ControlType {
						case protocol.EncryptedControlType_EncryptedControlHandshake:
							session.optimisticallyDeliverHandshakeForEpoch(ec.Payload, controlEpochId)
						case protocol.EncryptedControlType_EncryptedControlIdentityProof:
							// Optimistic path must not create epoch state from a
							// stale/reordered/retransmitted proof; only deliver
							// against an epoch that already exists. The in-order
							// path (DeliverEncryptedControl) still handles a proof
							// that races ahead of the local handshake by creating
							// the epoch to buffer it.
							//
							// The epoch (generation) MUST be carried here, exactly
							// as the in-order path carries it: a proof belongs to
							// the epoch that signed it. Delivering one without its
							// generation lets a stale proof occupy this epoch's
							// single pending-proof slot — the real proof is then
							// refused as "already buffered", and the stale one is
							// finally verified against this epoch's exporter,
							// fails, and terminally tombstones a session the peer
							// is still encrypting into (a permanent stall).
							// The post-quantum proof rides with it for the same
							// reason: a proof without it, in the one slot, fails a
							// peer the platform lists with a post-quantum key.
							if session.currentEpoch() != nil {
								session.receivePeerIdentityProofControlForEpoch(ec.Payload, ec.GetPostQuantumIdentityProof(), controlEpochId)
							}
						}
					}
				}
				messageByteCount := MessageByteCount(pack.Frames)
				decodedOwner := decodedFrame.detachPackOwner()
				// The ordinary V2 and paid legacy decoders already own this
				// object. Legacy optional grants also retain their exact carrier.
				if decodedOwner == nil && carrier != nil && carrier.provenance != nil &&
					!pack.Nack && pack.ContractFrame != nil {
					decodedOwner = inboundDecodedPackOwners.take()
				}
				// The decoder copied everything a Pack keeps, so the message it
				// came in returns now. A Pack held behind a gap would keep it for
				// seconds and hold about twice the memory it needs. Its length
				// stays: the handoff queue admits by encoded bytes.
				encodedByteCount := ByteCount(len(transferFrameBytes))
				MessagePoolReturn(transferFrameBytes)
				transferFrameBytes = nil
				c := func() bool {
					var receivePack *ReceivePack
					if decodedOwner != nil {
						receivePack = &decodedOwner.receivePack
					} else {
						receivePack = &ReceivePack{}
					}
					paid := receivePack.receiveMemoryOwned
					// An unbound opening carries copied physical-admission keys.
					// Validate them before rebuilding the normal handoff envelope.
					if paid && decodedOwner.receiveItem.receiveFreshOpening &&
						(receivePack.Source != source || receivePack.SequenceId != sequenceId ||
							receivePack.EncryptionRole != receiveRole || receivePack.EncryptionCompanion != receiveCompanion ||
							receivePack.Unwrapped != unwrapped) {
						self.recordReceivePackHandoffDrop(messageByteCount)
						receivePack.messagePoolReturn()
						return false
					}
					repairCopy := receivePack.ingressSequence != nil && receivePack.ingressSequence.receiveHeldHeadRepairCopy(receivePack)
					if repairCopy {
						messageByteCount = receivePack.MessageByteCount
					}
					var paidRoot *TransferMemoryBudget
					if paid {
						paidRoot = decodedOwner.receiveItem.memoryBudget.admissionRoot()
						paidRoot.admissionLock.Lock()
					}
					ingress, next, loan := receivePack.ingressSequence, receivePack.ingressListNext, receivePack.ingressLoanByteCount
					ingressOrder := receivePack.ingressOrder
					*receivePack = ReceivePack{
						receiveMemoryOwned: paid,
						ingressSequence:    ingress, ingressListNext: next, ingressLoanByteCount: loan, ingressOrder: ingressOrder,
						carrier:                  carrier,
						receivedAtNanos:          receivedAtNanos,
						sequenceQueueByteCount:   encodedByteCount,
						Source:                   source,
						SequenceId:               sequenceId,
						Pack:                     pack,
						decodedOwner:             decodedOwner,
						receiveConsumerData:      receiveHeadRecoveryPack(pack),
						receivePublishedReliable: !pack.Nack,
						ReceiveCallback:          self.receiveCallback,
						MessageByteCount:         messageByteCount,
						TransportType:            transportType,
						Unwrapped:                unwrapped,
						EncryptionRole:           receiveRole,
						EncryptionCompanion:      receiveCompanion,
					}
					if paidRoot != nil {
						paidRoot.admissionLock.Unlock()
					}
					packProgress := progress
					if progressObserver != nil {
						packProgress.Stage = "receive_pack_begin"
						packProgress.PeerId = source.SourceId
						packProgress.SequenceId = sequenceId
						packProgress.MessageId, _ = IdFromBytes(pack.MessageId)
						packProgress.SequenceNumber = pack.SequenceNumber
						packProgress.NoAck = pack.Nack
						packProgress = beginTransferProgress(progressObserver, packProgress, nil)
					}
					// An unrelated callback may hold this sequence indefinitely.
					// Refuse and return this decoded owner so the shared reader
					// can reach ACKs; reliable originals retain their sender
					// retry owner. The message is not acknowledged, but a sender
					// that reads grouped ACKs is told the head and that it came.
					// Dedicated Pack callers may wait.
					success, err := self.receiveBuffer.Pack(receivePack, 0)
					endTransferProgress(progressObserver, packProgress, "receive_pack_end", success && err == nil, err)
					if !success {
						receivePack.sequenceQueueByteCount = 0
						if err == nil {
							self.receivePackFinalRefusalCount.Add(1)
							self.recordReceivePackHandoffDrop(messageByteCount)
						}
						if hook := self.settings.ReceiveBufferSettings.receiveOwnerStageForTest; hook != nil {
							hook(nil, receivePack.decodedOwner, "handoff_refused")
						}
						receivePack.messagePoolReturn()
					}
					return success && err == nil
				}
				if self.log.V(2).Enabled() {
					TraceWithReturn(
						fmt.Sprintf("[cr]pack %s %s<-%s s(%s)", self.clientTag, path.DestinationId, path.SourceId, path.StreamId),
						c,
					)
				} else {
					c()
				}
				inboundDecodedTransferFrames.put(decodedFrame)
			}
		} else {
			c := func() {
				// forward is a callback: the bytes are valid only for its duration
				// and are returned here. Without the return, a client with no
				// forwarder leaks one pool buffer for every frame that arrives
				// addressed to another destination (e.g. control-addressed frames
				// accepted by a gateway transport).
				defer MessagePoolReturn(transferFrameBytes)
				self.forward(
					path,
					transferFrameBytes,
				)
			}
			if self.log.V(1).Enabled() {
				Trace(
					fmt.Sprintf("[cr]forward %s %s<-%s s(%s)", self.clientTag, path.DestinationId, path.SourceId, path.StreamId),
					c,
				)
			} else {
				c()
			}
		}
	}
}

// DestinationSendStats reports what this client's live send sequences to one
// destination have written, split into first writes and recovery rewrites.
func (self *Client) DestinationSendStats(destinationId Id) SendDestinationStats {
	return self.sendBuffer.DestinationSendStats(destinationId)
}

func (self *Client) ResendQueueSize(destinationId Id, intermediaryIds MultiHopId, companionContract bool, forceStream bool) (int, ByteCount, Id) {
	count, byteSize, sequenceId, _ := self.ResendQueueSizeAndMessageTypes(destinationId, intermediaryIds, companionContract, forceStream)
	return count, byteSize, sequenceId
}

func (self *Client) ResendQueueSizeAndMessageTypes(
	destinationId Id,
	intermediaryIds MultiHopId,
	companionContract bool,
	forceStream bool,
) (
	int,
	ByteCount,
	Id,
	[]protocol.MessageType,
) {
	if self.sendBuffer == nil {
		return 0, 0, Id{}, nil
	} else {
		return self.sendBuffer.ResendQueueSizeAndMessageTypes(destinationId, intermediaryIds, companionContract, forceStream)
	}
}

func (self *Client) ReceiveQueueSize(source TransferPath, sequenceId Id) (int, ByteCount) {
	count, byteSize, _ := self.ReceiveQueueSizeAndMessageTypes(source, sequenceId)
	return count, byteSize
}

func (self *Client) ReceiveQueueSizeAndMessageTypes(source TransferPath, sequenceId Id) (int, ByteCount, []protocol.MessageType) {
	if self.receiveBuffer == nil {
		return 0, 0, nil
	} else {
		return self.receiveBuffer.ReceiveQueueSizeAndMessageTypes(source, sequenceId)
	}
}

// The queue of one live sequence: what a sender holds until it is
// acknowledged, or what a receiver holds behind a gap.
type SequenceQueueStats struct {
	SequenceId        Id
	CompanionContract bool
	ForceStream       bool
	LogicalLane       uint32
	ItemCount         int
	ByteCount         ByteCount
	// of each queued frame; a Pack with a contract and no messages counts as
	// one TransferContract
	MessageTypes []protocol.MessageType
}

// The resend queue of every live send sequence to the destination: each
// companion and stream class, lane, encryption role and encryption session.
// `ResendQueueSize` reads one class, and there only the sequences of our
// client role outside a companion session, so an encrypted companion class
// reads empty there while it holds data.
// For tests and diagnosis, not for a hot path: every call copies the queues'
// headers and decodes each queued frame.
func (self *Client) ResendQueues(destinationId Id) []SequenceQueueStats {
	if self.sendBuffer == nil {
		return nil
	}
	return self.sendBuffer.ResendQueues(destinationId)
}

// The receive queue of every live sequence from the source, on any path.
// For tests and diagnosis, not for a hot path: it copies and decodes as
// `ResendQueues` does.
func (self *Client) ReceiveQueues(sourceId Id) []SequenceQueueStats {
	if self.receiveBuffer == nil {
		return nil
	}
	return self.receiveBuffer.ReceiveQueues(sourceId)
}

func (self *Client) IsDone() bool {
	select {
	case <-self.ctx.Done():
		return true
	default:
		return false
	}
}

func (self *Client) Done() <-chan struct{} {
	return self.ctx.Done()
}

func (self *Client) Ctx() context.Context {
	return self.ctx
}

// this does not need to be called if `Cancel` is called
// Event-escape contract for teardown (Close / Cancel):
//
// The general rule holds — do NOT rely on any listener event firing after
// Close/Cancel. Cancelling the ctx stops the epoch workers and the sequence
// goroutines; any events they would emit during teardown are best-effort and
// may be dropped (e.g. runContractStats does a single backstop emit on ctx-done,
// but it can only surface closes already marked before the worker exits).
//
// The one exception that must be delivered deterministically is contract-stats
// CLOSES (the Open=false ContractStatsEvent per open contract). These do NOT
// escape from Close/Cancel on their own. To deliver them, the owner MUST call
// CloseContractStats() BEFORE Close/Cancel and BEFORE removing stats listeners,
// so the closes fire synchronously while listeners are still attached. This is
// required so a torn-down client's (e.g. a removed multi-client provider's)
// contracts don't linger open in the contract-details UI. See
// ContractManager.CloseAllContractStats and the multi-client channel teardown.
func (self *Client) Close() {
	self.cancel()
	self.networkQuality.close()
	self.sequenceCloser.close()
	self.webRtcManagerUnsub()

	if self.streamManager != nil {
		self.streamManager.Close()
	}
	if self.contractManager != nil {
		self.contractManager.Close()
	}
	if self.encryptionSessionManager != nil {
		self.encryptionSessionManager.Close()
	}
	if self.clientKeyManager != nil {
		self.clientKeyManager.Close()
	}
	self.sendBuffer.Close()
	self.receiveBuffer.Close()
	self.forwardBuffer.Close()
	if self.webRtcManager != nil {
		self.webRtcManager.Close()
	}

	// self.contractManagerUnsub()
	self.streamManagerUnsub()
	self.peerManagerUnsub()
	self.sequenceCloserUnsub()
	self.observedAddressesUnsub()
}

// CloseAndWait closes the client and joins its reader, close worker,
// client-created signal dispatcher, stream transports, transfer sequences,
// WebRTC peers, and contract/encryption manager work. It returns only after
// those workers have relinquished their message-pool ownership, or ctx
// expires. Close remains the non-joining compatibility API.
//
// The join covers only Client-owned work. Arbitrary transports registered in
// RouteManager, including externally created PlatformTransport or direct
// P2pTransport values, remain caller-owned and require their own close/join.
// Extra dispatchers installed through public ReceiveSignalsFromClient only
// unsubscribe when their returned function is called; their lifecycle is also
// caller-owned. OOB transport work after SendControl returns is owned by the
// OOB implementation. The contract manager joins its own create callbacks
// because they may still produce shutdown closes; the external OOB owner must
// then join those admitted controls. The process-global probe observer
// dispatcher is process-owned.
//
// Owners must quiesce concurrent Client API calls before using a successful
// join as permission to reclaim the Client. A call paused before an admission
// lock is rejected when it resumes, but its caller goroutine is not owned or
// joined here. A Client-owned callback must not call CloseAndWait because it
// can self-join. It may call non-joining Close/Cancel and ask an external owner
// goroutine to perform the wait.
func (self *Client) CloseAndWait(ctx context.Context) error {
	self.Close()

	var result error
	if err := self.networkQuality.wait(ctx); err != nil {
		result = errors.Join(result, err)
	}
	// Its close reports start contract manager work, joined below.
	if err := self.sequenceCloser.wait(ctx); err != nil {
		result = errors.Join(result, err)
	}
	if self.beforeRunDoneWaitForTest != nil {
		self.beforeRunDoneWaitForTest()
	}
	if err := waitForLifecycleDone(ctx, self.runDone, "client reader"); err != nil {
		result = errors.Join(result, err)
	}
	if self.signalDispatcher != nil {
		if err := self.signalDispatcher.closeAndWait(ctx); err != nil {
			result = errors.Join(result, err)
		}
	}
	if self.streamManager != nil {
		if err := self.streamManager.closeAndWait(ctx); err != nil {
			result = errors.Join(result, err)
		}
	}
	if self.webRtcManager != nil {
		if err := self.webRtcManager.closeAndWait(ctx); err != nil {
			result = errors.Join(result, err)
		}
	}
	if err := self.sendBuffer.closeAndWait(ctx); err != nil {
		result = errors.Join(result, err)
	}
	if err := self.receiveBuffer.closeAndWait(ctx); err != nil {
		result = errors.Join(result, err)
	}
	if err := self.forwardBuffer.closeAndWait(ctx); err != nil {
		result = errors.Join(result, err)
	}
	// Successful control sends transfer their frame ownership into a transfer
	// buffer, so join those buffers before the managers that launched them.
	if self.encryptionSessionManager != nil {
		if err := self.encryptionSessionManager.closeAndWait(ctx); err != nil {
			result = errors.Join(result, err)
		}
	}
	if self.clientKeyManager != nil {
		if err := self.clientKeyManager.closeAndWait(ctx); err != nil {
			result = errors.Join(result, err)
		}
	}
	if self.contractManager != nil {
		if err := self.contractManager.closeAndWait(ctx); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

// waitForLifecycleDone gives an already-published completion precedence over
// an already-canceled wait context. The second completion check resolves the
// select race when both become ready together.
func waitForLifecycleDone(
	ctx context.Context,
	done <-chan struct{},
	name string,
) error {
	select {
	case <-done:
		return nil
	default:
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		select {
		case <-done:
			return nil
		default:
			return fmt.Errorf("wait for %s: %w", name, ctx.Err())
		}
	}
}

func (self *Client) Cancel() {
	self.Close()
}

// CloseContractStats fires the close events for all of this client's open
// contracts synchronously, so they reach attached stats listeners before the
// client is cancelled and the listeners are removed. Call it just before
// Cancel/Close at teardown. See ContractManager.CloseAllContractStats.
func (self *Client) CloseContractStats() {
	self.contractManager.CloseAllContractStats()
}

func (self *Client) Flush() {
	self.sendBuffer.Flush()
	self.receiveBuffer.Flush()
	self.forwardBuffer.Flush()

	self.contractManager.Flush(false)
}

// Per-sender policy bounds only already-ready message coalescing. It
// never adds a batching wait and never overrides retained-memory admission or
// an advertised complete-wire ceiling. The fixed callback storage bounds all
// positive frame counts, including owner overrides.
type SendBufferChunkSettings struct {
	// SharedMaxFrames defaults to two for non-H1 groups. A positive
	// PureTcpAckMaxFrames separately owns the validated pure-feedback limit.
	// Nonpositive uses the constructor default.
	SharedMaxFrames int
	// SharedMaxMessageByteCount defaults to one tunnel MTU of message bytes.
	// Nonpositive uses the constructor default; one indivisible owner advances.
	SharedMaxMessageByteCount ByteCount
	// PureTcpAckMaxFrames defaults to sixteen within one already-ready group
	// on non-H1 routes. Only reliable NoBudget immediate pure TCP ACKs qualify;
	// their message-byte cap stays shared. Positive values own this class limit
	// independently from SharedMaxFrames and clamp to existing frame storage.
	// Nonpositive retains the shared frame limit. H1 policy remains unchanged.
	PureTcpAckMaxFrames int
	// H1KnownMaxFrames defaults to eight for H1 routes whose complete-message
	// ceilings are all known. Nonpositive disables this enlarged policy.
	H1KnownMaxFrames int
	// H1KnownMaxMessageByteCount defaults to eight tunnel MTUs of message
	// bytes, then narrows for the actual proof/AEAD envelope. An indivisible
	// frame still advances alone only when the complete wire fits. Nonpositive also
	// disables enlargement; it never means unbounded admission.
	H1KnownMaxMessageByteCount ByteCount
	// H1UnknownMaxFrames defaults to sixteen already-ready small originals
	// for legacy H1 routes. Nonpositive uses the constructor default.
	H1UnknownMaxFrames int
	// H1UnknownMaxMessageByteCount defaults to the legacy3KiB opening limit.
	// Nonpositive uses the constructor default, preserving custom zero values.
	H1UnknownMaxMessageByteCount ByteCount
	// H1EstablishedMaxMessageByteCount defaults to three tunnel MTUs only when
	// the acknowledged current contract can cover the complete remainder.
	// Nonpositive uses the constructor default; a positive lower limit is kept.
	H1EstablishedMaxMessageByteCount ByteCount
}

// Returns one allocation-free value; this constructor is the only policy-default source.
func DefaultSendBufferChunkSettings() SendBufferChunkSettings {
	return SendBufferChunkSettings{
		SharedMaxFrames:                  sendPackBatchMaxFrames,
		SharedMaxMessageByteCount:        DefaultMtu,
		PureTcpAckMaxFrames:              sendPackH1GroupMaxFrames,
		H1KnownMaxFrames:                 8,
		H1KnownMaxMessageByteCount:       8 * DefaultMtu,
		H1UnknownMaxFrames:               sendPackH1GroupMaxFrames,
		H1UnknownMaxMessageByteCount:     kib(3),
		H1EstablishedMaxMessageByteCount: 3 * DefaultMtu,
	}
}

// Applies owner overrides while preserving legacy zero values and fixed storage.
func (self SendBufferChunkSettings) sharedLimits() (int, ByteCount) {
	defaults := DefaultSendBufferChunkSettings()
	frames, byteCount := self.SharedMaxFrames, self.SharedMaxMessageByteCount
	if frames <= 0 {
		frames = defaults.SharedMaxFrames
	}
	if byteCount <= 0 {
		byteCount = defaults.SharedMaxMessageByteCount
	}
	return min(frames, sendPackH1GroupMaxFrames), byteCount
}

// Requires explicit owner permission and a positive ceiling on every active H1 route.
func (self SendBufferChunkSettings) knownH1Enabled(policy transferFlightPolicySnapshot) bool {
	return policy.h1Only && policy.h1MessageLimitsKnown && policy.h1MaxMessageByteCount > 0 &&
		self.H1KnownMaxFrames > 0 && self.H1KnownMaxMessageByteCount > 0
}

// Selects only the current carrier policy; full encoded-wire checks remain separate.
func (self SendBufferChunkSettings) chunkLimits(policy transferFlightPolicySnapshot) (int, ByteCount) {
	if !policy.h1Only {
		return self.sharedLimits()
	}
	if self.knownH1Enabled(policy) {
		return min(self.H1KnownMaxFrames, sendPackH1GroupMaxFrames), self.H1KnownMaxMessageByteCount
	}
	defaults := DefaultSendBufferChunkSettings()
	frames, byteCount := self.H1UnknownMaxFrames, self.H1UnknownMaxMessageByteCount
	if frames <= 0 {
		frames = defaults.H1UnknownMaxFrames
	}
	if byteCount <= 0 {
		byteCount = defaults.H1UnknownMaxMessageByteCount
	}
	return min(frames, sendPackH1GroupMaxFrames), byteCount
}

// Only a validated whole-group cache can select this independent feedback
// limit. It takes no future frame or extra owner and retains the message-byte cap.
func (self SendBufferChunkSettings) logicalGroupLimits(policy transferFlightPolicySnapshot, pureTcpAck bool) (int, ByteCount) {
	frames, byteCount := self.chunkLimits(policy)
	if pureTcpAck && !policy.h1Only && 0 < self.PureTcpAckMaxFrames {
		frames = min(self.PureTcpAckMaxFrames, sendPackH1GroupMaxFrames)
	}
	return frames, byteCount
}

// The most that one message of a logical group takes on any carrier.
func (self SendBufferChunkSettings) mostGroupLimits() (int, ByteCount) {
	_, shared := self.sharedLimits()
	_, unknown := self.chunkLimits(transferFlightPolicySnapshot{h1Only: true})
	return sendPackH1GroupMaxFrames, max(shared, unknown, self.H1KnownMaxMessageByteCount, self.establishedByteLimit())
}

// Resolves the legacy established byte cap without raising a positive lower value.
func (self SendBufferChunkSettings) establishedByteLimit() ByteCount {
	if self.H1EstablishedMaxMessageByteCount > 0 {
		return self.H1EstablishedMaxMessageByteCount
	}
	return DefaultSendBufferChunkSettings().H1EstablishedMaxMessageByteCount
}

type SendBufferSettings struct {
	// ChunkSettings belongs to this sender; its defaults retain shared DATA
	// and H1 policy while compacting validated, already-ready pure feedback.
	ChunkSettings SendBufferChunkSettings

	// Extra Transfer-level pacing is disabled for every transport by default.
	// False preserves delivery windows, byte budgets and ACKs without adding
	// rate/drain waits over the transport's own flow control. True is reserved
	// for explicit controller experiments, never inferred from transport type.
	ApplicationPacing bool
	// An exit whose client's acknowledgements all take this much longer than
	// the shortest round trip holds no more than what was acknowledged in that
	// time (transfer_window_line.go). A second is longer than a connection takes
	// to send a lost packet again, and short beside the time an app waits for a
	// name. Non-positive disables.
	windowLineTime time.Duration
	// The bound ends when nothing was acknowledged for this long. A phone that
	// wakes up earlier finds the bound still there. It is shorter than
	// RemoteUserNatProviderSettings.ReturnSendAbandonTimeout: until then what
	// waits here is written, so a silent client is kept as long as without it.
	windowLineSilence time.Duration

	// Opt-in owner samples for diagnostic runs. False allocates no observer;
	// performance qualification keeps this disabled. Reads request samples.
	LiveDiagnostics bool

	// Isolates path-RTT-only sizing in deterministic performance controls.
	ackCompressionResidenceOverrideForTest *time.Duration
	windowRoundTripOverrideForTest         *time.Duration
	disableWindowPacingForTest             bool
	afterWindowPacingWaitForTest           func()
	// Observes the actual absolute writer budget, without altering it.
	afterTransferWriteDeadlineForTest func(time.Time)

	CreateContractTimeout time.Duration
	// CreateContractRetryInterval is the fast first retry interval.
	CreateContractRetryInterval time.Duration
	// CreateContractRetryMaxInterval caps exponential retry backoff. Zero
	// preserves the historical constant-interval behavior for callers that
	// construct settings without the new field.
	CreateContractRetryMaxInterval time.Duration
	// The width of the random range each retry wait is drawn from, as a
	// fraction of the interval: a sequence whose contract has not arrived asks
	// again after a wait uniform in [interval*(1-jitter/2),
	// interval*(1+jitter/2)). The range is centered on the interval, so the
	// mean wait, and with it the request rate of a refused sequence, is the
	// fixed schedule's, and a wait can exceed the interval by jitter/2 (6.25 s
	// at the 5 s step for 0.5). A deploy or a platform rate limit refuses
	// thousands of sequences in the same second, and on the fixed schedule
	// every one of them asked again in the same second, 1, 3, 7 and 12 s
	// later. Nonpositive keeps the fixed schedule; above 1 is 1.
	CreateContractRetryJitter float64
	// Nil draws the retry jitter from math/rand. Returns a value in [0, n).
	createContractRetryRandomForTest func(n int64) int64
	// Nil reads the process-wide degraded-backend gate (isBackendDegraded).
	backendDegradedForTest func() bool
	// Nil test observer runs as a due successor's request takes the queue
	// and admission locks (maybeRequestSuccessorContract).
	beforeSuccessorContractRequestForTest func(sendSequenceId)

	// resend timeout is the initial time between successive send attempts. Does linear backoff
	// MinResendInterval is the resend floor while no rtt samples exist (the
	// cold floor); RttMinResendInterval is the floor once the path rtt is
	// measured (0 = keep the cold floor for sampled paths too).
	MinResendInterval    time.Duration
	RttMinResendInterval time.Duration
	MaxResendInterval    time.Duration
	// UnreliableMaxResendInterval caps per-item exponential backoff while any
	// active carrier lacks payload retransmission. Zero preserves
	// MaxResendInterval.
	UnreliableMaxResendInterval time.Duration
	// ResendBackoffScale float32

	RttScale float32
	// A lane that has no round trip yet writes its oldest message once more after this
	// many times the last answer from its destination took (startEarlyResend), at least
	// RttMinResendInterval. Nonpositive: no extra copy.
	EarlyResendRttScale float32
	RttWindowSize       int
	RttWindowTimeout    time.Duration

	// on ack timeout, no longer attempt to retransmit and notify of ack failure
	AckTimeout time.Duration
	// A shorter send-ack lifetime that ends a window client's sequence only
	// while its owner's evidence shows the device's link delivers
	// (transfer_link_evidence.go): an exit silent while the tunnel receives
	// from others has stopped, and leaves at this bound, counted from no
	// earlier than the start of that run of traffic. Without that evidence the
	// sequence keeps AckTimeout. It does not shorten an item an unreliable
	// carrier extended (UnreliableAckTimeout). Zero, the default, or a value at
	// or past AckTimeout leaves only AckTimeout.
	WarmAckTimeout time.Duration
	// UnreliableAckTimeout extends (never shortens) an item's delivery lifetime
	// after it has used a carrier without payload retransmission. Zero preserves
	// AckTimeout. The extension is sticky per item across route changes.
	UnreliableAckTimeout time.Duration
	// Bounds a sequence that keeps items past AckTimeout because their
	// upstream owner cannot regenerate them (provider TCP and prepared
	// datagram returns): how long the destination may acknowledge nothing,
	// measured from the first successful physical write after its last
	// acknowledgement. Any acknowledgement restarts it, so a slow live peer is
	// never cut off. When it runs out the sequence exits as an ordinary ACK
	// timeout does and fails every retained owner. Zero keeps the historical
	// unbounded retention, which rewrites a dead destination's whole window
	// every MaxResendInterval until the client closes.
	RetainedAckTimeout time.Duration
	// How long a sequence stays after its last use, by class
	// (sequenceIdleTimeout): a sequence to the platform (ControlIdleTimeout), a
	// data lane (DataLaneIdleTimeout), a server-role lane zero
	// (ServerIdleTimeout), and a client-role lane zero to a peer, which keeps
	// this one. A class with no positive timeout of its own uses this one, and
	// none stays longer. Retiring closes the sequence's contracts with finals
	// and releases its envelope (SequenceMemoryByteCount); the next send opens
	// a new sequence. Zero retires a sequence as soon as it is idle.
	//
	// Lane zero keeps the longest, 300 s, because it costs the most to reopen:
	// a new client-role lane zero restarts its peer's handshake and the lane
	// negotiation its data lanes wait for, besides a contract. A window
	// client's lane zero to its provider is kept busy by the window ping.
	//
	// Every platform has the same defaults; platforms differ only in their
	// memory budget (owner, 2026-12-17).
	IdleTimeout time.Duration
	// A sequence to the platform (ControlId). It holds no contract and no
	// session, so reopening one costs only the sequence. It carries close
	// reports and the key and provide syncs; contracts are created out of
	// band. 120 s is the platform resident's own receive idle timeout
	// (ReceiveBufferSettings.IdleTimeout): a sequence that retired sooner and
	// reopened while the resident's receive sequence lived would have its
	// first Pack dropped by a resident that keeps none for it
	// (ReceiveBufferSettings.SuccessorPackMaxCount), as older ones do, and
	// resent at the cold resend floor (MinResendInterval, 2 s), a close report
	// or key or provide sync 2 s late (owner, 2026-12-17: 120 s over 30 s).
	// Non-positive uses IdleTimeout.
	ControlIdleTimeout time.Duration
	// A nonzero logical lane, of either role. Reopening one creates and
	// closes a contract again and starts its rtt and pacing over; it shares
	// lane zero's session, so there is no handshake. Never below the peer's
	// receive idle timeout (ReceiveBufferSettings.IdleTimeout, 120 s): a
	// sequence that retires while its peer's receive sequence lives reopens
	// as a new head. The peer keeps its first Packs until the old sequence has
	// exited (ReceiveBufferSettings.SuccessorPackMaxCount); an older peer drops
	// them, so its first Pack waits for a resend at the cold resend floor
	// (MinResendInterval, 2 s). At the peer's timeout the peer's sequence, idle
	// since its last receive, before this sequence's last acknowledgement
	// arrived, ends first. Non-positive uses IdleTimeout.
	DataLaneIdleTimeout time.Duration
	// A server-role lane zero: a provider's replies and the EncryptedControl
	// carriers of a session a peer opened. Its traffic follows the peer's, and
	// it never restarts a handshake. Reopening one creates and closes a
	// contract again. It has DataLaneIdleTimeout's bound, against the
	// initiator's receive idle timeout, for the same reason. Non-positive uses
	// IdleTimeout.
	ServerIdleTimeout time.Duration

	// The memory envelope, in bytes, one live send sequence is charged from
	// its creation until its lifecycle cleanup has finished. It is charged to
	// the client's transfer node, the parent of ResendQueueBudget, so the
	// sequences a client keeps open are counted, and bounded, by the budget
	// that pays for its queues. A client whose resend budget has no parent
	// (no budget hierarchy) is not charged; MaxSequenceCount bounds it.
	// Sequences to the control destination are never charged or counted. A
	// client's first sequence never waits for the budget: it is charged if
	// the envelope fits at once and admitted unpaid otherwise, so a window
	// client's one provider, or a new provider while a download fills the
	// budget, is never held behind the queues' small reservations.
	//
	// 96 KiB is what one sequence costs: about 50 KiB of heap at these
	// defaults (its 2.6-KiB struct, the 25-KiB delivery pacing service of its
	// lane-zero base, pack and ack channel slots, rings, route writer and
	// selector state; the host's heap over 128 live sequences, 2026-12-16)
	// and the grown stack of its goroutine (35 to 59 KiB at the phone storm
	// peak). Non-positive charges nothing.
	SequenceMemoryByteCount ByteCount
	// The largest fraction of the charged budget's capacity (the least total
	// of it and its ancestors) the envelopes of one client's live sequences
	// may hold. The rest is left to the queues the same budget pays for, so a
	// client's sequences can never hold the bytes their own traffic needs: a
	// budget full of envelopes would stall every retained send until a
	// sequence idled out. One half keeps at least half of a single-client
	// budget (a provider's) for its queues and leaves a window client's few
	// sequences far below it. Non-positive or above one is one.
	//
	// Clients that share a budget tree, a device's window clients, could still
	// fill it together, or be cut below what they hold. Their negotiated data
	// lanes therefore also keep to this fraction of what the tree's live limit
	// leaves beside its standing owners, counted over all the envelopes of the
	// tree: a new lane past it is refused, and its flow rides lane zero, and
	// idle lanes past it close (transfer_send_lane_share.go).
	SequenceMemoryMaxFraction float64
	// The most live send sequences one client keeps, the counterpart of
	// ReceiveBufferSettings.MaxPeerSequenceCount. The envelope bounds a
	// budgeted client well below it; this bounds a client with no budget
	// hierarchy. Non-positive is unbounded.
	MaxSequenceCount int

	SelectiveAckTimeout time.Duration
	// SuppressGroupedAck leaves out Pack.grouped_ack, so each held message is
	// acknowledged on its own, as to a sender that predates it.
	SuppressGroupedAck bool
	// Bounds how long a Pack carrying a SYN-ACK may still ask its receiver
	// for immediate delivery ahead of a gap. The gap's age is that of the
	// oldest outstanding Pack without a selective ACK, from its first write.
	// Past the bound the Pack is written ordered, as every Pack was before
	// immediate delivery: a gap that old is a stalled stream, and a new
	// handshake completing across it would put a flow on a peer whose DATA
	// waits for the gap timeout. Pure ACKs are not bounded: they carry the
	// window updates and acknowledgements that let other flows, often the
	// other direction's, move and release retained bytes while the gap is
	// repaired. Non-positive never asks for a SYN-ACK's immediate delivery
	// behind an outstanding predecessor. Resends keep the choice made at the
	// first write.
	ImmediateHandshakeMaxGapAge time.Duration
	// The number of distinct later selectively acknowledged Packs required to
	// recover the earliest missing Pack before its resend timeout. Zero disables
	// gap recovery; each item can trigger it at most once.
	SelectiveAckGapThreshold int
	// The number of distinct later selectively acknowledged Packs that prove a
	// Pack lost when the Pack was first written before the destination's
	// latest network change notice (its network quality notification,
	// transfer_peer_network_change.go). Such a Pack went toward the path the
	// destination had before the change, which a handover takes down with
	// what is on it: it is not late behind a later Pack the destination
	// acknowledged, it is lost, and the reordering allowance of
	// SelectiveAckGapThreshold does not apply. The recovery is the gap
	// recovery's: one immediate write per item, inside
	// SelectiveAckGapBurstSize. Non-positive, or not below
	// SelectiveAckGapThreshold, keeps SelectiveAckGapThreshold.
	PeerNetworkChangeGapThreshold int
	// WindowLatencyBudget bounds the admitted window to twice what the
	// destination delivers within its path round trip plus this budget, so a
	// window grown on a queue-inflated round trip cannot stand as queue
	// (transfer_window_latency.go). Zero, the default, disables the bound;
	// 50ms held a provider's downloads near 250ms of queue.
	WindowLatencyBudget time.Duration
	// Bounds distinct missing Packs released from one selective-ACK snapshot.
	// Zero disables gap recovery even when the threshold is configured.
	SelectiveAckGapBurstSize int
	// Bounds minimum-RTT-paced probes of the oldest remaining Pack after ACK
	// progress. This covers one- and two-Packet tail loss, where too few later
	// selective ACKs exist to prove a gap. Zero disables tail probing.
	AckTailProbeLimit int

	// Bounds acknowledged Transfer bytes admitted to a carrier that does not
	// retransmit payload. The limit starts at Initial, never falls below
	// Minimum, grows no higher than Maximum, and uses Increase as its additive
	// recovery quantum after receiver-proven loss. Zero Initial disables it.
	UnreliableInitialFlightByteCount     ByteCount
	UnreliableMinimumFlightByteCount     ByteCount
	UnreliableMaximumFlightByteCount     ByteCount
	UnreliableSlowStartGrowthDivisor     int
	UnreliableFlightIncreaseByteCount    ByteCount
	UnreliableInitialFlightMessageCount  int
	UnreliableMinimumFlightMessageCount  int
	UnreliableMaximumFlightMessageCount  int
	UnreliableFlightIncreaseMessageCount int
	// DeferTimeoutResendWhileCumulativeProgress delays the whole-window RTO
	// resend of a reliable-carried item by one scaled RTT, at most
	// TimeoutResendDeferLimit times, while the cumulative ack advanced within
	// the last scaled RTT (FLIGHTGATEFIX §13.5, §15). A retransmit timer
	// started when an item was queued cannot be met by a lane that drains at
	// link rate, so without this the whole window is rewritten every
	// interval against a path that is demonstrably delivering.
	DeferTimeoutResendWhileCumulativeProgress bool
	TimeoutResendDeferLimit                   int
	// Maximum retained positions examined by one exact FIFO proof, including
	// its prefix. Nonpositive values disable expansion; values below two
	// retain only the original single-successor proof scope.
	// Settings are immutable after SendBuffer construction.
	FifoRepairMaxItems int
	// After a repair round of two messages failed, the next one waits until
	// FifoRepairSinglesAfterFailedPair single messages were delivered. Each
	// further failure doubles that, up to FifoRepairMaxSinglesAfterFailedPair.
	// Zero tries two again after the next one.
	FifoRepairSinglesAfterFailedPair    int
	FifoRepairMaxSinglesAfterFailedPair int
	// UnreliableFloorSingleFlight keeps at most one message in flight on an
	// unreliable carrier whose flight limit has collapsed to its floor after
	// repeated loss, while a reliable carrier takes everything else. The lossy
	// lane still proves itself with that one message (an ACK reopens growth)
	// but no longer stripes an ordered stream with a carrier that drops it.
	UnreliableFloorSingleFlight bool

	SequenceBufferSize int
	AckBufferSize      int

	MinMessageByteCount ByteCount

	// ContractWaitLogThreshold is the contract-acquisition wait above which
	// the wait is logged. Deliberately well under a second: contract
	// acquisition blocks the send sequence, so a few hundred ms of it would
	// dominate every request while never appearing in a log.
	ContractWaitLogThreshold time.Duration

	WriteTimeout time.Duration

	ResendQueueMaxByteCount ByteCount
	// ResendQueueMinByteCount is the guaranteed per-sequence floor when
	// `ResendQueueBudget` is set: below it admission never consults the
	// shared budget, so every sequence progresses on floor capacity alone
	ResendQueueMinByteCount ByteCount
	// Charges pooled roots and retained owners with exact, shared lifetime
	// admission. Floors and an empty sequence cannot overdraw this budget.
	ResendQueueRetainedByteAccounting bool
	// Positive values grow the configured opening from qualified rate times
	// window residence. Cumulative delivery needs a multi-RTT history; measured
	// serialization can authorize earlier growth when the opening is too small
	// to fill that history. Shared H1 evidence applies only to current H1 lanes.
	// Ordinary feedback retains the largest learned capacity while pacing
	// adapts both ways. Peer, memory and configured-byte permissions still
	// clamp effective admission. Zero keeps the configured constant.
	DeliverySizedWindowScale int
	// WindowQualityRemeasureInterval is how long the remeasurement that a
	// network quality notification starts stays open. Later notifications
	// inside it coalesce into it, unless they come from a newer network path
	// generation, and only fresh evidence inside it may shrink the learned
	// window. The client's own quality generations use the same quiet
	// interval. Several long feedback turns fit in the default, while noisy
	// listener updates cannot keep remeasurement open forever. Non-positive
	// starts a new measurement on every later notification and lets no
	// evidence shrink the window.
	WindowQualityRemeasureInterval time.Duration
	// CarrierChangeVoidsSelectiveAck lets the retired-carrier recovery move
	// selectively acknowledged items too (THROUGHPUTFIX §37.17 guard two).
	CarrierChangeVoidsSelectiveAck bool
	// WindowSizing is the one switch: constant is today's behaviour exactly,
	// from-delivery derives the scale, the ceiling, the budget and the initial
	// bet and turns the rule on (THROUGHPUTFIX §37.4).
	WindowSizing WindowSizingPolicyKind
	// Caps pacing and new window candidates at the target's rate and
	// bandwidth-delay product. A lower target does not erase learned capacity.
	// Zero leaves the target terms out.
	TargetGoodputByteRate ByteCount
	// The ceiling for the rule above. It is a share of a budget rather than a
	// per-sequence constant: forty simultaneous downloaders at 16 MiB would
	// retain over a gigabyte on one provider, so a constant that works in a
	// one-client cell is exactly what fails in production. When
	// `ResendQueueBudget` is set the effective ceiling is the smaller of this
	// and what that budget will lend, and the queue's existing floor-and-
	// borrow admission does the sharing; a deployment that turns the scale on
	// sets a budget in the same change.
	DeliverySizedWindowCeilingByteCount ByteCount
	// LaneFloorByteCount is that floor for a nonzero logical data lane, whose
	// queue is otherwise given none: every byte it holds is borrowed from one
	// shared pool the size of a single `ResendQueueMaxByteCount`, and each
	// lane's cap is that whole pool, so one bulk flow's lane can hold all of
	// it and a light lane keeps only the single item an empty queue
	// guarantees (THROUGHPUTFIX §27).
	//
	// It is an exemption, not a reservation: bytes are consumed only by queued
	// packets, so a client whose flows hash to one lane pays nothing for the
	// lanes it never opens, and an active lane may still borrow the whole pool
	// above its floor. What it buys is that no lane is reduced below its floor
	// by another lane's occupancy.
	//
	// Zero, the shipping default, preserves today's behavior so a campaign can
	// set it and the trees stay comparable. The candidate scale is
	// `ResendQueueMinByteCount`, which is what lane zero and every distinct
	// destination on an sdk-hosted provider already keep.
	//
	// That floor-and-borrow rule applies to legacy byte accounting. Exact
	// ResendQueueRetainedByteAccounting instead charges every live DATA owner
	// to the shared ceiling and sets each queue's accounting floor to zero.
	// That policy grants no per-lane allowance: DATA waits when the physical
	// ceiling is full, while explicitly uncharged protocol originals retain
	// their own admission and negotiated ordering lanes.
	LaneFloorByteCount ByteCount
	// ReliableAdmissionBoundedByDelivery bounds what a sequence may hold
	// unacknowledged on a reliable lane by what that lane has shown it can
	// carry: the bytes it acknowledged over the last measured minimum round
	// trip, floored at ResendQueueMinByteCount (FLIGHTGATEFIX §22, with
	// THROUGHPUTFIX §36.7's interval correction applied here too). Delivery is a
	// count the sequence already has rather than a model, and no queue
	// depth can inflate it, where the window's mean round trip lags an
	// inflation by design and is what the retransmit timer already reads.
	// Inert where the floor is the budget, which is the mobile envelope,
	// and on any lane delivering more than the budget per scaled round
	// trip.
	ReliableAdmissionBoundedByDelivery bool
	// DeferredItemIsLateForTheScoreboard makes F11b's grace and the
	// retransmit timer agree about one item (FLIGHTGATEFIX §23.2). The grace
	// is anchored on the item's send time plus the scaled round trip, which
	// is exactly when its own timer first comes due, so once the deferred
	// retransmit extends that timer the grace has already expired and the
	// scoreboard writes at the next round of later acknowledgements what the
	// timer just declined to write. With this set, an item holding a
	// deferral is late rather than lost for the scoreboard until the
	// deferral expires. Off by default: it is a candidate to be read in one
	// campaign after the A/A calibration of §23.3, not a landing.
	DeferredItemIsLateForTheScoreboard bool
	// DeferTimeoutResendBackoff makes a deferral back off like the rewrite
	// it replaces (FLIGHTGATEFIX §24.3). Without it a deferral re-arms at
	// the same scaled round trip and leaves sendCount alone, so a window
	// stalled mid-transfer re-fires whole every round trip and the deferral
	// limit writes the third firing of every item into the stall; merged's
	// rewrite doubles its interval each attempt and backs off. Parallel
	// flows make the window several times deeper, so every firing costs
	// that much more, which is why only that workload shows it.
	DeferTimeoutResendBackoff bool
	// ReliableTimerUsesDeviation reads the retransmit timer of a
	// reliable-carried item as RFC 6298 does, the mean round trip plus four
	// deviations, instead of the mean times RttScale (FLIGHTGATEFIX §25.2).
	// The relay of the exchange cells has a mean under a second and goes
	// 2.75 s without acknowledging, a three-times excursion that a fixed
	// margin cannot cover without lengthening every lane's retransmit. Off
	// by default: a candidate to be read in one campaign, and it divides the
	// work with the deferral backoff rather than replacing it, since a stall
	// longer than anything sampled is the backoff's to bound.
	ReliableTimerUsesDeviation bool
	// ReliableLaneProvenRecovery reads a reliable lane's silence as a lane
	// event rather than as one per item (FLIGHTGATEFIX §26.2). A reliable
	// carrier retransmits below Transfer, so an item unacknowledged while
	// later items on the same route are acknowledged was dropped at an
	// endpoint, and one unacknowledged while nothing later on that route is
	// acknowledged is queued or stalled, never lost. So gap recovery of a
	// reliable-carried hole counts only later acknowledgements from its own
	// route, with no time grace, and a timer firing on a route that has
	// acknowledged nothing past the item probes the route's oldest
	// outstanding item and holds the rest behind it.
	//
	// Off by default, and the staging flip was attempted and withdrawn. With
	// it on, TestSendSequenceQueueInflatedRelayRttDoesNotFireWholeWindowTimeouts
	// fails two runs in eight under the race detector and none in four with
	// it off: on a single reliable lane whose acknowledgement delay has grown
	// past its own scaled round trip, the silent verdict of §27.3 fires a
	// probe where §13.5 would defer, which is M4's contract. The lagging mean
	// is the same one §22 and §25 identified, and using the item's own
	// interval as the window does not close it either. The setting stays so
	// the flip is one boolean once that is resolved.
	ReliableLaneProvenRecovery bool
	// ResendQueueBudget, when set, is a byte budget shared across sequences
	// (typically all clients of one device): resend queue bytes above the
	// floor reserve from it, and admission pauses above the floor while it
	// is empty. nil keeps independent per-sequence caps.
	ResendQueueBudget *TransferMemoryBudget
	// What a resend budget sized from an owner's memory share keeps of that
	// size when its sequences charge it what each retained Pack holds
	// (ResendQueueBudgetByteCount): a budget with a parent, as the sdk
	// device's clients and provider attach, or one under
	// ResendQueueRetainedByteAccounting. A budget charged the bytes its
	// queues hold keeps its whole size. 0.22: an unacknowledged Pack is
	// charged what it holds once its wire is built (heldMemoryByteCount),
	// 2.84 KB a 1400-B ip packet with its share of its sequence's rewrite
	// reserve, where it was charged its whole admission, 12.9 KB, on the iOS
	// settings, so a budget of one total holds 4.5 times the Packs it did.
	// A fraction of 0.22 keeps what a full budget retained when each Pack was
	// charged its admission: the iOS device's 2.57-MiB resend budget held 208
	// unacknowledged Packs, retaining 0.44-0.59 MB, and its 0.57-MiB part holds
	// 207, retaining 0.43-0.61 MB (sdk
	// TestMemoryBoundScratchTransferSendInFlightUnacked). Non-positive, the
	// default, or one and above, keeps the whole size: the sdk device's resend
	// budgets keep their whole size while memory is free and follow their
	// transfer root's live limit under pressure
	// (NewTransferMemoryBudgetFollowingRootWithParent), not a fixed cut, which
	// held an h1 upload over 200 ms at 58-63% of the rate the whole size
	// carried (owner 2026-12-19: follow the measured cap).
	ResendQueueBudgetFraction float64

	// NoAckSendObserver is a nil-by-default integration seam. It receives one
	// started event before a non-loopback NoAck SendPack attempts SendBuffer
	// admission and one completion event with the same token after that exact
	// pack's first route write succeeds or fails (including enqueue rejection
	// and shutdown). Started alone does not transfer message ownership.
	// The callback must not block. Ack sends are deliberately excluded because
	// their completion means peer acknowledgement rather than initial route
	// serialization.
	NoAckSendObserver func(NoAckSendObservation)

	// SendPackLifecycleObserver is a nil-by-default measurement seam for every
	// original non-loopback Pack, including Ack, NoAck, raw, and coalesced
	// sends. The callback must not block; a panic is recovered and logged. See
	// SendPackLifecycleObservation for exact phase and ownership semantics.
	SendPackLifecycleObserver func(SendPackLifecycleObservation)

	// Borrows the exact bytes for one bounded writer operation. A lifetime
	// wake may retry the same unconsumed share within that operation's budget.
	// Already-delivered recovery is suppressed before observation; terminal
	// cancellation/expiry still reports the existing failed-dispatch outcome.
	// WireMessageBytes includes the optional encryption wrapper while
	// TransferFrameBytes is the corresponding plaintext Transfer frame. The
	// callback must not retain either slice or block; a panic is recovered.
	TransferWireMessageObserver func(TransferWireMessageObservation)
	// Nil by default. Metadata-only diagnostic trace; must not block.
	ProgressObserver func(TransferProgressEvent)

	// Owned by one candidate; nil for ordinary Clients. Tracks control waits
	// and real provider-directed write attempts, never diagnostic counters.
	providerEvaluation *providerEvaluationAttempt

	// Nil test barriers are copied into SendBuffer during construction. Tests
	// set them before NewClient starts lifecycle goroutines, which keeps the
	// seam race-free without synchronizing production paths.
	beforeCreateSendSequenceForTest func(sendSequenceId)
	beforeRunSendSequenceForTest    func(sendSequenceId)
	beforeCloseWaitForTest          func(sendSequenceId)
	beforeResendCapacityWaitForTest func(sendSequenceId)
	afterRunSendSequenceForTest     func(sendSequenceId)
	// Runs synchronously after one reliable send item reaches terminal Ack
	// disposition and before the Ack worker advances to another item.
	afterInitialWriteQueuedForTest        func(sendSequenceId, uint64)
	afterAckCoalescedForTest              func(sendSequenceId, uint64)
	afterEvictionMetadataForTest          func(sendSequenceId)
	beforeAckWorkerReceiveForTest         func(sendSequenceId)
	beforeAckWorkerCoalesceForTest        func(sendSequenceId)
	afterApplyAckSnapshotForTest          func(sendSequenceId)
	afterTakePendingEvictionsForTest      func(sendSequenceId)
	afterAckSendItemForTest               func(sendSequenceId, uint64)
	beforeDueResendForTest                func(sendSequenceId, uint64)
	afterCreateSendGroupCompletionForTest func(sendSequenceId, int)
	// Nil test barrier pauses one encrypted-control owner before Pack.
	beforeEncryptedControlPackForTest    func([]byte)
	beforeContractFailureClassifyForTest func(sendSequenceId)
	beforeTakeContractForTest            func(sendSequenceId)
	// Runs once the send loop has read its channel and before it reads what waits
	// beside it.
	betweenTunnelPackReadsForTest func(sendSequenceId)
	// Nil observers pin admission across an idle check without scheduler timing.
	beforeRequiredEncryptionWaitForTest func(sendSequenceId)
	afterGroupAdmissionForTest          func(sendGroupAdmissionTarget)
	beforeGroupAdmissionForTest         func()
	beforeGroupDequeueForTest           func(*SendSequence)
	beforeGroupRetainForTest            func()
	// Nil test-only source gate, outside all flow/parent/queue locks. Frames
	// remain borrowed from this synchronous owner until the callback returns.
	afterGroupDispositionForTest func(*SendSequence, sendGroupDisposition, []*protocol.Frame)
	afterIdleCloseForTest        func(sendSequenceId, bool)
	// Nil observer counts each arm of the send loop's deadline timer.
	afterDeadlineTimerArmForTest func(sendSequenceId)
	// Nil observer marks an application Pack entering the Opportunistic
	// establish hold's wait.
	beforeEstablishHoldWaitForTest func(sendSequenceId)
	// Runs after the caller-side no-acknowledgement stage decided, with
	// whether an immediate write was attempted, whether it succeeded, and the
	// timeout the pack then carries into admission (THROUGHPUTFIX §38.12).
	afterNoAckFastPathForTest   func(sendSequenceId, bool, bool, time.Duration)
	forceAckTimeoutForTest      func(sendSequenceId) bool
	forceContractFailureForTest func(sendSequenceId) bool
	forceResendForTest          func(sendSequenceId) bool

	// The share of a send contract's signed transfer byte count that
	// acknowledged traffic charges before the sequence moves to the next
	// contract, in (0, 1]. The rest of the signed size is headroom kept for
	// no-acknowledgement Packs during a contract switch. Receivers admit the
	// whole signed size (they build receive contracts with 1.0).
	//
	// Why the headroom exists (FILLFRACTION.md):
	//   - No-acknowledgement Packs may arrive out of order with a new contract.
	//   - A new contract is introduced to the receiver by an acknowledged Pack,
	//     its contract-only head or its announcement.
	//   - A no-acknowledgement Pack that names a contract whose introduction
	//     the receiver has not received yet is dropped there ("drop nack
	//     contract mismatch"). So such a Pack may name only a contract the
	//     receiver has acknowledged.
	//   - While the successor's introduction is in flight, the previous
	//     contract needs spare capacity to keep carrying no-acknowledgement
	//     traffic. The receiver keeps accepting it under that contract, which
	//     it keeps open after superseding it (MaxOpenReceiveContract).
	//   - With no headroom (1.0), that traffic has no contract the receiver
	//     accepts until the introduction is acknowledged. It waits at the
	//     boundary, and is dropped once its deadline passes.
	//
	// TestAReceiverDropsANoAckThatOvertakesItsContractUnlessThePredecessorHasHeadroom
	// and TestNoAckRidesThePredecessorsHeadroomThroughADelayedContractIntroduction
	// pin this. The default is 0.9.
	ContractFillFraction float32

	// THROUGHPUTFIX §39.1, the acknowledged-ahead half of contract
	// pipelining. The prefetch half already keeps a successor contract in the
	// destination queue, so the platform round trip is off the data path; what
	// remains is the sender's own wait for the successor to be acknowledged,
	// which is what promotes every no-acknowledgement Pack in the meantime
	// (measured at 23 per cent of a contract's life at 200 ms and 47 at 400).
	//
	// ContractAheadScale is how many delivered-bytes-per-round-trip of the
	// current contract must remain when its successor is announced: the
	// announcement is then acknowledged at least a round trip before the
	// current contract runs out, and the switch costs nothing. Zero turns the
	// announcement off entirely and leaves today's promotion.
	ContractAheadScale int
	// The threshold when the sequence cannot derive one: with no round trip
	// samples or no delivery rate there is no bandwidth-delay product to scale,
	// and this stands in for it. It is the working window a sequence may always
	// hold outstanding, `ResendQueueMinByteCount`, because a contract with less
	// than one window of room left cannot carry another window of data.
	ContractAheadFloorByteCount ByteCount

	// PrewarmOpeningContract requests a sequence's first contract as the
	// sequence starts, rather than waiting until a message needs one.
	//
	// Every later contract is already queued asynchronously the moment its
	// predecessor is taken, which is why renewals mid-stream are fast. The first
	// has nothing ahead of it to trigger that, so acquiring it blocks the first
	// send for a full round trip to the platform -- measured at ~260ms on a
	// device, paid by every new destination. Firing the request as the sequence
	// starts overlaps that round trip with the work that produced the first
	// message.
	//
	// off restores the previous behavior of requesting it on demand.
	PrewarmOpeningContract bool

	// How long before the current contract is projected to run out its
	// successor is requested. The projection is the contract's own
	// consumption rate since it became current, against the room left above
	// the ahead-announcement floor, so the successor lands and is announced
	// before the switch needs it.
	//
	// The successor used to be requested the moment a contract was taken.
	// Most sequences never exhaust their contract: a quality window's
	// continuous pings, the provider's echo of them, a probe to a provider
	// that never answers, a short exchange. Their successor sat in the queue
	// until it was closed at zero, at sequence end or after the queue expiry,
	// and it was the larger contract of the two, since the size ramp jumps
	// from the opening megabyte to a quarter of the standard size. A
	// successor that lands more than the queue expiry before it is needed is
	// discarded the same way, so the lead stays well below that expiry.
	//
	// Zero or negative restores the request at take. Contracts to a
	// same-network peer always keep it: they escrow nothing and the queue
	// retains their newest successor past the expiry.
	ContractPrefetchLeadTime time.Duration
	// How long before its signed deadline a send contract stops taking new
	// messages, capped at a quarter of the contract's life as the sequence
	// has held it, so a short grant is not retired the moment it arrives.
	//
	// The receiver checks the deadline by its own clock as each message
	// arrives, and refuses one under a contract past it for good: a message
	// written in the deadline's last moments arrives after it, every resend
	// carries the same contract, and the sequence stalls until its ACK
	// lifetime closes it. A sequence that carries little (pings, a quiet
	// tunnel) never fills its contract and holds it to the deadline; measured
	// on such a link, it died exactly one hour after its contract was made.
	// Zero or negative takes new messages up to the deadline itself.
	ContractExpirationMargin time.Duration
	// The least a contract must have carried before its successor is
	// requested at all, capped at half of the contract. Below it a sequence
	// is carrying pings or probes, which never exhaust a contract within its
	// life; above it the request goes out within a few milliseconds for any
	// transfer fast enough to need it.
	ContractPrefetchMinUsedByteCount ByteCount

	// CompactContractHead replaces a repeated full contract on a new head with
	// the id of the contract the receiver already acknowledged. This keeps an
	// ordinary packet below the H3 bounded packet-lane threshold after a quiet
	// flight.
	// It activates only after the receiver advertises explicit missing-contract
	// recovery, so legacy peers continue to receive complete contracts.
	CompactContractHead bool
	// How long after the sequence's last new message a head may name its
	// contract by the id alone, the host's sleep counted. The receiver holds
	// the contract for its own idle timeout (ReceiveBufferSettings.IdleTimeout)
	// after a message, and one that no longer has it asks for it, which costs
	// the message a round trip. Below that timeout by enough for the message's
	// way and its first repeats. The complete contract is up to about 1.5 kB,
	// once per quiet time. Nonpositive names it by the id however long the quiet
	// time was.
	CompactContractHeadMaxQuietTime time.Duration

	// LogicalDataLaneCount enables a bounded number of five-tuple-hashed data
	// ordering lanes after the peer advertises transferLogicalLaneVersion on a
	// delivery Ack. Zero disables lane selection; values above eight are clamped.
	// Lane zero remains the compatibility/control lane in every configuration.
	LogicalDataLaneCount int
	// Message bytes a destination's flows offer lane zero, once it holds its
	// opening contract, before the destination's data lanes open. Every lane is
	// its own send sequence and takes its own opening contract, so until then
	// the pair's flows share lane zero and its one opening contract
	// (SendBuffer.logicalLaneOpeningHolds). The default is the mark at which a
	// sequence counts as a transfer rather than a ping or a short exchange
	// (ContractPrefetchMinUsedByteCount): a light pair's lanes would each carry
	// a SYN or a TLS hello on a contract of their own. Lanes also open at lane
	// zero's first loss resend and when it moves off its opening contract.
	// Non-positive opens the lanes with the receiver's capability, as before
	// the hold.
	LogicalLaneOpenByteCount ByteCount

	ProtocolVersion int
}

// SendPackLifecyclePhase identifies one ordered phase of an original Pack.
type SendPackLifecyclePhase uint8

const (
	SendPackLifecyclePhaseStarted SendPackLifecyclePhase = iota + 1
	SendPackLifecyclePhaseFirstRouteWrite
	SendPackLifecyclePhaseTerminal
)

// SendPackLifecycleObservation follows one original non-loopback SendPack.
// Token is unique within one Client instance; observers shared across rebuilt
// Clients must namespace it by observer registration. Started precedes buffer
// admission. FirstRouteWrite reports the first writer's actual disposition, or
// an error when the Pack never reached a writer. Terminal follows removal from
// reliable resend ownership and reports peer Ack or the final sequence error.
// AckRequired is the caller's requested policy; an opening contract may still
// temporarily put a requested NoAck Pack on the reliable wire lane. MessageType
// is the original Frame type, or the first Frame type for an explicitly batched
// Pack, and remains unchanged through every phase.
type SendPackLifecycleObservation struct {
	Phase         SendPackLifecyclePhase
	ClientId      Id
	DestinationId Id
	Token         uint64
	AckRequired   bool
	MessageType   protocol.MessageType
	// UpstreamRecoverable is true only when the caller explicitly identifies
	// an enclosing transport that retains or can regenerate this Pack after a
	// failed attempt. It is observation metadata and never weakens delivery.
	UpstreamRecoverable bool
	// HealthProbe identifies an optional qualification probe at its internal
	// producer. It never changes delivery and is not inferred from packet data.
	HealthProbe bool
	Err         error
}

// Correlates an encrypted carrier message with its inspectable Transfer
// contents without weakening or bypassing encryption in integration tests.
type TransferWireMessageObservation struct {
	WireMessageBytes                 []byte
	TransferFrameBytes               []byte
	MessageId                        Id
	SequenceNumber                   uint64
	SendCount                        int
	Resend                           bool
	PromotedHead                     bool
	CompactContractRecoverySupported bool
}

// ErrSendPackNotAdmitted completes lifecycle observation when bounded
// admission returns false without a more specific error.
var ErrSendPackNotAdmitted = errors.New("send Pack was not admitted")

// This marker is emitted only before a queued Pack reaches serialization or
// consumes a sequence number. ErrSendPackNotAdmitted alone is not that proof:
// it can also describe a failed head rewrite of an already-written item.
var errSendPackExpiredUnwritten = fmt.Errorf("queued Pack expired before serialization: %w", ErrSendPackNotAdmitted)

// NoAckSendPhase makes event pairing explicit at asynchronous observers.
type NoAckSendPhase uint8

const (
	NoAckSendPhaseStarted NoAckSendPhase = iota + 1
	NoAckSendPhaseCompleted
)

// A NoAck send emits exactly one phase pair. ClientId namespaces the token
// when one observer is shared by generated clients. Started precedes Pack and
// does not itself mean ownership transferred; completion with nil Err means
// the initial route write accepted ownership.
type NoAckSendObservation struct {
	Phase         NoAckSendPhase
	ClientId      Id
	DestinationId Id
	Token         uint64
	Err           error
	// A refused synchronous attempt is recoverable only when its exact input
	// owner later completes that same datagram. An observation-buffer overflow
	// remains a failure; route-write errors can never receive this credit.
	RecoveredByOwner      bool
	OwnerTrackingOverflow bool
}

// ErrNoAckSendNotAdmitted is reported only to the optional observer when the
// public send API returns false without a more specific error.
var ErrNoAckSendNotAdmitted = errors.New("no-Ack send was not admitted")

type sendSequenceId struct {
	Destination       Id
	CompanionContract bool
	ForceStream       bool
	LogicalLane       uint32
	// EncryptionRole separates the client-role send sequence (normal
	// application data, which restarts the handshake) from the server-role
	// send sequence (EncryptedControl carriers + server replies, which never
	// restart). Zero value is client.
	EncryptionRole sequenceTlsRole
	// EncryptionCompanion is the per-peer session identity companion, distinct
	// from `CompanionContract`: a server-role reply carrier echoes the
	// initiator's bit while riding EncryptionControlUseCompanion, so it must key
	// the sequence separately to keep each session's carrier distinct.
	EncryptionCompanion bool
}

// sendSequenceWireId is the part of a sender sequence that the destination can
// distinguish in ReceiveBuffer's head key. The local ClientId becomes the
// receiver's Source and is constant for this SendBuffer. ForceStream and
// CompanionContract and LogicalLane are stamped on every Pack (fields
// 10/11/12) so the receiver
// keys its head slot per lane and same-class sequences on different lanes
// coexist. Intermediaries are contract-acquisition metadata on the sequence,
// not sequence identity: every send to this logical peer/lane shares the same
// destination-keyed writer and may use any live route.
type sendSequenceWireId struct {
	Destination         Id
	EncryptionRole      sequenceTlsRole
	EncryptionCompanion bool
	ForceStream         bool
	CompanionContract   bool
	LogicalLane         uint32
}

func (self sendSequenceId) wireId() sendSequenceWireId {
	return sendSequenceWireId{
		Destination:         self.Destination,
		EncryptionRole:      self.EncryptionRole,
		EncryptionCompanion: self.EncryptionCompanion,
		ForceStream:         self.ForceStream,
		CompanionContract:   self.CompanionContract,
		LogicalLane:         self.LogicalLane,
	}
}

func (self sendSequenceId) logicalLaneBase() sendSequenceId {
	self.LogicalLane = 0
	return self
}

type SendBuffer struct {
	ctx    context.Context
	client *Client
	log    Logger

	sendBufferSettings *SendBufferSettings

	mutex                     sync.Mutex
	closed                    bool
	sendSequences             map[sendSequenceId]*SendSequence
	wireSendSequences         map[sendSequenceWireId]*SendSequence
	sendSequencesBySequenceId map[Id]*SendSequence
	// one for each destination with an open sequence (transfer_receive_refused.go)
	peers                      map[Id]*sendPeer
	sendSequencesByDestination map[Id]map[*SendSequence]bool
	sendSequenceDestinations   map[*SendSequence]map[Id]bool
	// activeSendSequences retains every lifecycle worker through its final
	// queue drain, including workers already removed from the lookup indexes.
	activeSendSequences map[*SendSequence]bool
	// logicalLaneVersions is keyed by the exact lane-zero sequence class. A
	// capability is valid only while that lane-zero sequence is alive.
	logicalLaneVersions map[sendSequenceId]uint32
	// An immutable copy of `logicalLaneVersions`, published whenever it
	// changes, so the per-Pack lane gate reads the version with an atomic load
	// rather than the buffer-wide mutex every sequence of the client shares.
	//
	// Enabling a nonzero lane count used to add that acquisition to every
	// Pack, and a count of zero returned before it, which is why the cost
	// appeared only when a count was set: a harness arm with the count at
	// eight and no lane ever engaging ran 13 to 17 per cent below the same
	// fixture at zero, with nothing else on the packet path differing
	// (THROUGHPUTFIX §30.3).
	logicalLaneVersionSnapshot atomic.Pointer[map[sendSequenceId]uint32]
	// logicalLaneOpeningHolds is keyed like `logicalLaneVersions`: the opening
	// hold of each class's live lane-zero generation, placed when it takes its
	// first contract. While it holds, the class's data lanes stay closed and its
	// flows ride lane zero (SendSequence.holdLogicalLanesBehindOpeningContract).
	logicalLaneOpeningHolds map[sendSequenceId]*logicalLaneOpeningHold
	// An immutable copy of `logicalLaneOpeningHolds` for the per-Pack lane
	// gate, published with it under the buffer mutex.
	logicalLaneOpeningHoldSnapshot atomic.Pointer[map[sendSequenceId]*logicalLaneOpeningHold]
	// reports what the lane gate saw on each Pack; nil is a production no-op
	// The lane gate's decision, for a cell that needs to read which gate bound
	// rather than infer it from the lane. Atomic because a cell installs it on
	// a running client and the gate runs on the send goroutine.
	logicalLaneGateObserverForTest atomic.Pointer[logicalLaneGateObserver]
	// When the caller did not provide a device-wide resend budget, every
	// nonzero lane still shares this one fixed pool instead of receiving one
	// independent ResendQueueMaxByteCount allocation per lane.
	logicalLaneResendBudget *TransferMemoryBudget
	windowPacingServices    map[sendSequenceId]*windowPacingService

	// This client's sequence admission (SendBufferSettings.MaxSequenceCount
	// and SequenceMemoryByteCount): the counted sequences, live or admitted
	// and not yet created, and their envelope bytes. Guarded by mutex.
	sequenceAdmissionCount     int
	sequenceAdmissionByteCount ByteCount
	// The data lanes that closed before their idle timeout, and when that would
	// have been; none opens again before (dataLaneAvailableWithLock). Guarded
	// by mutex.
	dataLaneClosedUntil map[sendSequenceId]time.Time
	// Closed and cleared under mutex when a counted sequence finishes, a
	// reclaim is declined or admission closes; senders waiting for admission
	// subscribe in the same locked scope as their check. Nil with no waiter.
	sequenceAdmissionNotify chan struct{}
	// The new sequences that senders wait for right now. A sender subscribes in
	// the same locked scope as its look for the sequence, and the last one to
	// leave drops the entry.
	sequenceOpenedNotify map[sendSequenceId]*sendSequenceOpened
	// The waiting senders that found no idle sequence to ask, less the
	// sequences retiring for them. The next counted sequence that goes idle
	// retires for one of them (retireForWaiter), so none is woken before there
	// is a place. Written under mutex; zero once the waiters are notified, who
	// then look again.
	sequenceIdleWantedCount atomic.Int64

	// Nil test barriers expose exact sequence lifecycle boundaries without
	// changing production behavior or relying on scheduler timing in regressions.
	beforeCreateSendSequenceForTest       func(sendSequenceId)
	beforeRunSendSequenceForTest          func(sendSequenceId)
	beforeCloseWaitForTest                func(sendSequenceId)
	beforeResendCapacityWaitForTest       func(sendSequenceId)
	afterRunSendSequenceForTest           func(sendSequenceId)
	afterInitialWriteQueuedForTest        func(sendSequenceId, uint64)
	afterAckCoalescedForTest              func(sendSequenceId, uint64)
	afterEvictionMetadataForTest          func(sendSequenceId)
	beforeAckWorkerReceiveForTest         func(sendSequenceId)
	beforeAckWorkerCoalesceForTest        func(sendSequenceId)
	afterApplyAckSnapshotForTest          func(sendSequenceId)
	afterTakePendingEvictionsForTest      func(sendSequenceId)
	afterAckSendItemForTest               func(sendSequenceId, uint64)
	beforeDueResendForTest                func(sendSequenceId, uint64)
	afterCreateSendGroupCompletionForTest func(sendSequenceId, int)
	beforeEncryptedControlPackForTest     func([]byte)
	beforeContractFailureClassifyForTest  func(sendSequenceId)
	beforeTakeContractForTest             func(sendSequenceId)
	afterNoAckFastPathForTest             func(sendSequenceId, bool, bool, time.Duration)
	forceAckTimeoutForTest                func(sendSequenceId) bool
	forceContractFailureForTest           func(sendSequenceId) bool
	forceResendForTest                    func(sendSequenceId) bool
}

func NewSendBuffer(ctx context.Context,
	client *Client,
	sendBufferSettings *SendBufferSettings) *SendBuffer {
	return &SendBuffer{
		ctx:                                   ctx,
		client:                                client,
		log:                                   client.log,
		sendBufferSettings:                    sendBufferSettings,
		sendSequences:                         map[sendSequenceId]*SendSequence{},
		wireSendSequences:                     map[sendSequenceWireId]*SendSequence{},
		sendSequencesBySequenceId:             map[Id]*SendSequence{},
		sendSequencesByDestination:            map[Id]map[*SendSequence]bool{},
		sendSequenceDestinations:              map[*SendSequence]map[Id]bool{},
		activeSendSequences:                   map[*SendSequence]bool{},
		logicalLaneVersions:                   map[sendSequenceId]uint32{},
		logicalLaneOpeningHolds:               map[sendSequenceId]*logicalLaneOpeningHold{},
		beforeCreateSendSequenceForTest:       sendBufferSettings.beforeCreateSendSequenceForTest,
		beforeRunSendSequenceForTest:          sendBufferSettings.beforeRunSendSequenceForTest,
		beforeCloseWaitForTest:                sendBufferSettings.beforeCloseWaitForTest,
		beforeResendCapacityWaitForTest:       sendBufferSettings.beforeResendCapacityWaitForTest,
		afterRunSendSequenceForTest:           sendBufferSettings.afterRunSendSequenceForTest,
		afterInitialWriteQueuedForTest:        sendBufferSettings.afterInitialWriteQueuedForTest,
		afterAckCoalescedForTest:              sendBufferSettings.afterAckCoalescedForTest,
		afterEvictionMetadataForTest:          sendBufferSettings.afterEvictionMetadataForTest,
		beforeAckWorkerReceiveForTest:         sendBufferSettings.beforeAckWorkerReceiveForTest,
		beforeAckWorkerCoalesceForTest:        sendBufferSettings.beforeAckWorkerCoalesceForTest,
		afterApplyAckSnapshotForTest:          sendBufferSettings.afterApplyAckSnapshotForTest,
		afterTakePendingEvictionsForTest:      sendBufferSettings.afterTakePendingEvictionsForTest,
		afterAckSendItemForTest:               sendBufferSettings.afterAckSendItemForTest,
		beforeDueResendForTest:                sendBufferSettings.beforeDueResendForTest,
		afterCreateSendGroupCompletionForTest: sendBufferSettings.afterCreateSendGroupCompletionForTest,
		beforeEncryptedControlPackForTest:     sendBufferSettings.beforeEncryptedControlPackForTest,
		beforeContractFailureClassifyForTest:  sendBufferSettings.beforeContractFailureClassifyForTest,
		beforeTakeContractForTest:             sendBufferSettings.beforeTakeContractForTest,
		afterNoAckFastPathForTest:             sendBufferSettings.afterNoAckFastPathForTest,
		forceAckTimeoutForTest:                sendBufferSettings.forceAckTimeoutForTest,
		forceContractFailureForTest:           sendBufferSettings.forceContractFailureForTest,
		forceResendForTest:                    sendBufferSettings.forceResendForTest,
	}
}

// One installed reader of the lane gate's decision.
type logicalLaneGateObserver struct {
	observe func(logicalLaneGateObservation)
}

// selectLogicalLane reads capability state before sequence assignment. An
// explicit TransferKey always reproduces its already-negotiated lane; ordinary
// IP traffic hashes only after this exact lane-zero class has acknowledged
// support.
func (self *SendBuffer) selectLogicalLane(sendPack *SendPack) uint32 {
	observedBase := sendSequenceId{}
	observe := func(gate string, version uint32, lane uint32) uint32 {
		if observer := self.logicalLaneGateObserverForTest.Load(); observer != nil {
			observer.observe(logicalLaneGateObservation{
				destination:     sendPack.Destination,
				base:            observedBase,
				explicit:        sendPack.logicalLaneExplicit,
				explicitLane:    sendPack.logicalLane,
				schedulingValid: sendPack.schedulingKey.valid,
				version:         version,
				bindingGate:     gate,
				lane:            lane,
			})
		}
		return lane
	}
	if sendPack.logicalLaneExplicit {
		// The transfer key states a data lane, and this send reproduces it. A
		// provider's return never does: its reply key states no lane
		// (providerReplyTransferKey), so the provider's own count and the
		// scheduling key below decide (THROUGHPUTFIX §30.2).
		return observe(
			"explicit reply key",
			0,
			min(sendPack.logicalLane, uint32(maxLogicalDataLaneCount)),
		)
	}
	// Legacy byte accounting pairs a nonzero count with LaneFloorByteCount
	// to avoid reducing a light lane to one in-flight Pack (THROUGHPUTFIX §27).
	// Exact retained accounting deliberately supplies no free floor: all DATA
	// owners share the existing physical ceiling, independently of this bounded
	// flow-ordering choice. Hash collisions still share ordinary sequence order.
	count := min(
		max(0, self.sendBufferSettings.LogicalDataLaneCount),
		maxLogicalDataLaneCount,
	)
	if self.client.settings.ContractManagerSettings.LegacyCreateContract {
		count = 0
	}
	if count == 0 {
		return observe("zero count", 0, 0)
	}
	if !sendPack.schedulingKey.valid {
		return observe("no scheduling key", 0, 0)
	}
	base := sendSequenceId{
		Destination:         sendPack.Destination,
		CompanionContract:   sendPack.TransferOptions.CompanionContract,
		ForceStream:         sendPack.TransferOptions.ForceStream,
		EncryptionRole:      sendPack.EncryptionRole,
		EncryptionCompanion: sendPack.EncryptionCompanion,
	}
	observedBase = base
	// A lock-free read of the published snapshot. Taking the buffer mutex here
	// would put a client-wide acquisition on every Pack of every sequence.
	version := uint32(0)
	if snapshot := self.logicalLaneVersionSnapshot.Load(); snapshot != nil {
		version = (*snapshot)[base]
	}
	if version < transferLogicalLaneVersion {
		return observe("unadvertised version", version, 0)
	}
	if holds := self.logicalLaneOpeningHoldSnapshot.Load(); holds != nil {
		if hold := (*holds)[base]; hold.holds() {
			// the class's flows ride lane zero's opening contract until they
			// have offered a transfer's worth; the Pack that reaches the mark
			// takes its own lane
			if hold.admittedByteCount.Add(int64(sendPack.serializedMessageByteCount())) <
				int64(self.sendBufferSettings.LogicalLaneOpenByteCount) {
				return observe("opening contract", version, 0)
			}
			hold.lifted.Store(true)
		}
	}
	return observe("hashed", version, sendPack.schedulingKey.logicalLaneForCount(count))
}

// What the lane gate saw and which of its gates decided, for the rows that ask
// whether a provider's returns can ride a data lane at all. Test only.
type logicalLaneGateObservation struct {
	// Identifies the send even when an early gate does not consult a base.
	destination Id
	// the lane-zero class whose advertised version the gate consults
	base            sendSequenceId
	explicit        bool
	explicitLane    uint32
	schedulingValid bool
	version         uint32
	bindingGate     string
	lane            uint32
}

// Sets the version the class base advertised, and publishes the map when that
// changes it. Every Ack of a lane-zero sequence repeats the version, so a copy
// for each would cost the map again on every Ack. The caller holds the buffer
// mutex.
func (self *SendBuffer) setLogicalLaneVersionWithLock(base sendSequenceId, version uint32) {
	if advertised, ok := self.logicalLaneVersions[base]; ok && advertised == version {
		return
	}
	self.logicalLaneVersions[base] = version
	self.publishLogicalLaneVersionsWithLock()
}

// Clears the version of the class base, and publishes the map when it held
// one. The caller holds the buffer mutex.
func (self *SendBuffer) clearLogicalLaneVersionWithLock(base sendSequenceId) {
	if _, ok := self.logicalLaneVersions[base]; !ok {
		return
	}
	delete(self.logicalLaneVersions, base)
	self.publishLogicalLaneVersionsWithLock()
}

// Publishes an immutable copy of the version map for the lock-free gate.
// Called with the buffer mutex held, by every change of the map and by
// nothing else (setLogicalLaneVersionWithLock,
// clearLogicalLaneVersionWithLock).
func (self *SendBuffer) publishLogicalLaneVersionsWithLock() {
	snapshot := make(map[sendSequenceId]uint32, len(self.logicalLaneVersions))
	maps.Copy(snapshot, self.logicalLaneVersions)
	self.logicalLaneVersionSnapshot.Store(&snapshot)
}

// Publishes an immutable copy of the opening holds for the lock-free gate.
// Called with the buffer mutex held, from every site that changes the map.
func (self *SendBuffer) publishLogicalLaneOpeningHoldsWithLock() {
	snapshot := make(map[sendSequenceId]*logicalLaneOpeningHold, len(self.logicalLaneOpeningHolds))
	maps.Copy(snapshot, self.logicalLaneOpeningHolds)
	self.logicalLaneOpeningHoldSnapshot.Store(&snapshot)
}

// Places `hold` on the class of a lane-zero `sequence`
// (SendSequence.holdLogicalLanesBehindOpeningContract). Only the class's live
// lane-zero generation may: false for a retired one. A hold is placed before
// the receiver's lane capability can arrive, so no data lane exists then.
func (self *SendBuffer) placeLogicalLaneOpeningHold(sequence *SendSequence, hold *logicalLaneOpeningHold) bool {
	id := sequence.id()
	if id.LogicalLane != 0 {
		return false
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.sendSequences[id] != sequence {
		return false
	}
	self.logicalLaneOpeningHolds[id] = hold
	self.publishLogicalLaneOpeningHoldsWithLock()
	return true
}

// observeLogicalLaneVersion accepts capability evidence only from the live
// lane-zero sequence and only after its Ack worker matched the message to an
// outstanding item. A missing capability clears stale rollout evidence and
// retires data lanes so their original Packs retry through lane zero.
func (self *SendBuffer) observeLogicalLaneVersion(
	sequence *SendSequence,
	version uint32,
) {
	id := sequence.id()
	if id.LogicalLane != 0 {
		return
	}
	base := id.logicalLaneBase()
	var cancel []*SendSequence
	self.mutex.Lock()
	if self.sendSequences[id] != sequence {
		self.mutex.Unlock()
		return
	}
	if transferLogicalLaneVersion <= version {
		self.setLogicalLaneVersionWithLock(base, min(version, transferLogicalLaneVersion))
	} else {
		self.clearLogicalLaneVersionWithLock(base)
		for candidateId, candidate := range self.sendSequences {
			if candidateId.LogicalLane != 0 &&
				candidateId.logicalLaneBase() == base {
				cancel = append(cancel, candidate)
			}
		}
	}
	self.mutex.Unlock()
	for _, candidate := range cancel {
		candidate.Cancel()
	}
}

// lookupSendSequence is the per-pack fast path. It deliberately contains no
// closure that can retain id: sendSequenceId is a large comparable value, and
// capturing it in Pack's former creation closure forced one heap allocation on
// every packet even when the sequence already existed.
func (self *SendBuffer) lookupSendSequence(id sendSequenceId, skip *SendSequence) *SendSequence {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	sendSequence, ok := self.sendSequences[id]
	if !ok {
		return nil
	}
	if skip == nil || skip != sendSequence {
		return sendSequence
	}
	sendSequence.Cancel()
	delete(self.sendSequences, id)
	wireId := id.wireId()
	if self.wireSendSequences[wireId] == sendSequence {
		delete(self.wireSendSequences, wireId)
	}
	if id.LogicalLane == 0 {
		// Its close finds another lane zero in its place, or none, and leaves the
		// data lanes that it opened (endLogicalLanes).
		for _, logicalLane := range self.endLogicalLanesWithLock(id.logicalLaneBase()) {
			logicalLane.Cancel()
		}
	}
	return nil
}

// createSendSequence creates an uncounted sequence, outside this client's
// sequence admission. Pack admits its sequences through openSendSequence.
func (self *SendBuffer) createSendSequence(id sendSequenceId, sendPack *SendPack) *SendSequence {
	return self.createAdmittedSendSequence(id, sendPack, sendSequenceAdmission{})
}

// createAdmittedSendSequence is the uncommon slow path. Recheck under the lock
// because another concurrent sender may have populated the key after lookup
// released it. Only this path lets the lifecycle goroutine retain id. The new
// sequence takes admission; on every path that creates none, admission is
// released here.
func (self *SendBuffer) createAdmittedSendSequence(
	id sendSequenceId,
	sendPack *SendPack,
	admission sendSequenceAdmission,
) *SendSequence {
	if self.beforeCreateSendSequenceForTest != nil {
		self.beforeCreateSendSequenceForTest(id)
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()
	defer func() {
		// still set unless a new sequence took it
		self.releaseSequenceAdmissionWithLock(admission)
	}()

	if self.closed || sendPack.Ctx.Err() != nil {
		return nil
	}
	if sendSequence, ok := self.sendSequences[id]; ok {
		return sendSequence
	}
	if id.LogicalLane != 0 && !sendPack.logicalLaneExplicit &&
		(self.logicalLaneVersions[id.logicalLaneBase()] < transferLogicalLaneVersion ||
			self.logicalLaneOpeningHolds[id.logicalLaneBase()].holds()) {
		return nil
	}
	var logicalLaneBaseSequence *SendSequence
	if id.LogicalLane != 0 && !sendPack.logicalLaneExplicit {
		// Capability is scoped to the live lane-zero generation. Keep that
		// generation non-idle while any negotiated data lane depends on it; an
		// otherwise quiet lane zero must not expire every IdleTimeout and tear
		// down active traffic. UpdateOpen fails if retirement already won.
		logicalLaneBaseSequence = self.sendSequences[id.logicalLaneBase()]
		if logicalLaneBaseSequence == nil ||
			!logicalLaneBaseSequence.idleCondition.UpdateOpen() {
			self.clearLogicalLaneVersionWithLock(id.logicalLaneBase())
			return nil
		}
	}

	wireId := id.wireId()
	logicalLaneResendBudget := self.logicalLaneResendBudget
	if id.LogicalLane != 0 &&
		self.sendBufferSettings.ResendQueueBudget == nil &&
		logicalLaneResendBudget == nil {
		// Keep disabled/legacy clients allocation-neutral. The buffer lock makes
		// this one lazily materialized pool shared by every nonzero lane.
		logicalLaneResendBudget = NewTransferMemoryBudget(
			self.sendBufferSettings.ResendQueueMaxByteCount,
		)
		self.logicalLaneResendBudget = logicalLaneResendBudget
	}
	sendSequence := newSendSequenceWithLogicalLane(
		self.ctx,
		self.client,
		self,
		sendPack.Destination,
		sendPack.IntermediaryIds,
		sendPack.TransferOptions.CompanionContract,
		sendPack.TransferOptions.ForceStream,
		sendPack.TransferOptions.NetworkPeer,
		sendPack.EncryptionRole,
		sendPack.EncryptionCompanion,
		id.LogicalLane,
		sendPack.joinsHandshake,
		self.sendBufferSettings,
		logicalLaneResendBudget,
	)
	if sendSequence.session == nil && sendSequence.ctx.Err() != nil {
		if logicalLaneBaseSequence != nil {
			logicalLaneBaseSequence.idleCondition.UpdateClose()
		}
		return nil
	}
	if logicalLaneBaseSequence != nil {
		sendSequence.logicalLaneBaseSequence = logicalLaneBaseSequence
		sendSequence.logicalLaneBasePinned = true
	}
	if self.sendBufferSettings.DeliverySizedWindowScale > 0 {
		if self.windowPacingServices == nil {
			self.windowPacingServices = map[sendSequenceId]*windowPacingService{}
		}
		base := id.logicalLaneBase()
		service := self.windowPacingServices[base]
		if service == nil {
			service = newWindowPacingService(self.sendBufferSettings)
			service.timeBase = self.client.feedbackTimeBase
			self.windowPacingServices[base] = service
		}
		service.references++
		sendSequence.windowPacer.service = service
		sendSequence.windowPacer.serviceSequenceId = sendSequence.sequenceId
	}
	self.sendSequences[id] = sendSequence
	self.wireSendSequences[wireId] = sendSequence
	self.sendSequencesBySequenceId[sendSequence.sequenceId] = sendSequence
	self.retainPeerWithLock(sendSequence)
	self.activeSendSequences[sendSequence] = true
	if opened := self.sequenceOpenedNotify[id]; opened != nil {
		close(opened.notify)
		delete(self.sequenceOpenedNotify, id)
	}
	if ledger := self.client.memoryOwnerLedger; ledger != nil {
		ledger.admit(transferMemoryOwnerSend, sendSequence.memoryOwnerChannelBytes())
	}
	if admission.counted {
		// the sequence owns its admission until runSendSequence releases it
		sendSequence.admission = admission
		admission = sendSequenceAdmission{}
		sendSequence.idleReclaim = make(chan struct{}, 1)
		if envelopes := sendSequence.sharedEnvelopes(); envelopes != nil {
			envelopes.addLane(sendSequence)
		} else if budget := sendSequence.admission.budget; budget != nil {
			// it may have taken the envelopes past their share
			budget.admissionRoot().sendSequences.retireIdleLanes()
		}
	}
	// note we do not associate destination here
	// the sequence will call `AssociateDestination` before it writes
	go self.runSendSequence(id, wireId, sendSequence)
	return sendSequence
}

// One sequence's claim on its client's sequence admission: a count slot and,
// on a budgeted client, the envelope reserved from the budget. The zero value
// is an uncounted sequence's.
type sendSequenceAdmission struct {
	counted bool
	// nil when the client has no budget hierarchy or no envelope is set
	budget    *TransferMemoryBudget
	byteCount ByteCount
}

// Releases admission that no live sequence holds: its count slot and envelope.
// Waiting senders are notified. The zero admission is a no-op.
func (self *SendBuffer) releaseSequenceAdmissionWithLock(admission sendSequenceAdmission) {
	if !admission.counted {
		return
	}
	self.sequenceAdmissionCount -= 1
	self.countSequenceEnvelopesWithLock(-admission.byteCount)
	if admission.budget != nil && 0 < admission.byteCount {
		admission.budget.Release(admission.byteCount)
	}
	self.notifySequenceAdmissionWithLock()
}

func (self *SendBuffer) notifySequenceAdmissionWithLock() {
	if self.sequenceAdmissionNotify != nil {
		close(self.sequenceAdmissionNotify)
		self.sequenceAdmissionNotify = nil
		self.sequenceIdleWantedCount.Store(0)
	}
}

// A new sequence that senders wait for. notify closes when it opens: they need
// no place of their own then.
type sendSequenceOpened struct {
	notify      chan struct{}
	waiterCount int
}

func (self *SendBuffer) awaitSequenceOpenedWithLock(id sendSequenceId) *sendSequenceOpened {
	opened := self.sequenceOpenedNotify[id]
	if opened == nil {
		opened = &sendSequenceOpened{notify: make(chan struct{})}
		if self.sequenceOpenedNotify == nil {
			self.sequenceOpenedNotify = map[sendSequenceId]*sendSequenceOpened{}
		}
		self.sequenceOpenedNotify[id] = opened
	}
	opened.waiterCount += 1
	return opened
}

func (self *SendBuffer) leaveSequenceOpenedWithLock(id sendSequenceId, opened *sendSequenceOpened) {
	opened.waiterCount -= 1
	if opened.waiterCount == 0 && self.sequenceOpenedNotify[id] == opened {
		delete(self.sequenceOpenedNotify, id)
	}
}

// Closes a counted sequence that went idle, if a sender waits for one.
// closeIdle reports whether the sequence was still idle and closed.
func (self *SendBuffer) retireForWaiter(closeIdle func(checkpointId uint64) bool, checkpointId uint64) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.sequenceIdleWantedCount.Load() <= 0 || !closeIdle(checkpointId) {
		return false
	}
	self.sequenceIdleWantedCount.Add(-1)
	return true
}

// openSendSequence finds or creates the sequence for id on Pack's slow path,
// after admission to this client's sequence count and envelope budget.
//
// Sequences to the control destination are not admitted: control and contract
// traffic, which every other sequence's recovery depends on, never waits here
// (the receive side exempts the control source from MaxPeerSequenceCount the
// same way). A sequence that exists is returned without admission, so sends to
// existing destinations never wait on it.
//
// A client's first counted sequence is admitted at once, paid for if the
// budget can pay then (SequenceMemoryByteCount). When admission cannot pay for
// a later one, the sender is held, as senders are held at a full queue: within
// its timeout, its Pack's context and the buffer's, holding no lock. While it
// waits it asks this client's least recently active idle sequence to retire
// now (SendSequence.Run's idle reclaim, the idle timeout's own close), whose
// release admits it; a sequence with queued or unacknowledged work is never
// reclaimed, so existing traffic keeps moving. Releases from the budget's
// other owners admit it too. Past the timeout, or with a zero timeout, it is
// refused like a full queue: false and a nil error, with the sequence-capacity
// admission boundary. A data lane does not wait: it is refused at once, and
// Pack sends on lane zero. It is refused too past the share of all the clients
// of the budget's tree, and while its peer still keeps the lane's last sequence
// (dataLaneAvailableWithLock).
//
// Returns the sequence; or nil and true when admission refused it; or nil and
// false when the buffer or the Pack is done or the lane's capability went.
func (self *SendBuffer) openSendSequence(
	id sendSequenceId,
	sendPack *SendPack,
	timeout time.Duration,
) (*SendSequence, bool) {
	if id.Destination == ControlId {
		return self.createSendSequence(id, sendPack), false
	}
	wait := timeout != 0 && (id.LogicalLane == 0 || sendPack.logicalLaneExplicit)
	// armed at the first wait; nil, never firing, for a negative timeout
	var deadline <-chan time.Time
	// The client's transfer node, the parent of its resend leaf; nil when there
	// is none or no envelope is set.
	budget := self.sequenceBudget()
	// Whether one more counted sequence fits this client's count and envelope
	// share (SequenceMemoryMaxFraction), and a negotiated data lane the share
	// of all the clients of the budget's tree. The budget's own capacity is
	// checked when the envelope is reserved.
	availableWithLock := func() bool {
		if id.LogicalLane != 0 && !sendPack.logicalLaneExplicit && !self.dataLaneAvailableWithLock(id) {
			return false
		}
		if maxCount := self.sendBufferSettings.MaxSequenceCount; 0 < maxCount && maxCount <= self.sequenceAdmissionCount {
			return false
		}
		if budget == nil || self.sequenceAdmissionCount == 0 {
			// the client's first sequence is admitted whatever its share
			return true
		}
		capacity := budget.TotalByteCount()
		for parent := budget.Parent(); parent != nil; parent = parent.Parent() {
			capacity = min(capacity, parent.TotalByteCount())
		}
		if fraction := self.sendBufferSettings.SequenceMemoryMaxFraction; 0 < fraction && fraction < 1 {
			capacity = ByteCount(float64(capacity) * fraction)
		}
		return self.sequenceAdmissionByteCount+self.sendBufferSettings.SequenceMemoryByteCount <= capacity
	}
	// Asks this client's least recently active idle counted sequence, if any,
	// to retire now. The sequence decides on its own loop: it retires only if
	// it is still idle, as at its idle timeout, and otherwise declines, which
	// notifies admission waiters so they can ask the next one. A sequence that
	// declined with no Pack since is not asked again until a Pack opens on it
	// (its idle condition's modification id moves), so a waiter never asks the
	// same idle condition held open over and over. A sequence already asked
	// keeps the request and is the one chosen again until it retires or
	// declines. With none to ask, the caller waits for the next sequence that
	// goes idle, and reclaimIdle reports true.
	reclaimIdle := func(notify <-chan struct{}) bool {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		// counted before the look: a sequence that goes idle meanwhile is seen
		// here, or sees the count
		self.sequenceIdleWantedCount.Add(1)
		var candidate *SendSequence
		candidateIdleSince := int64(0)
		for sendSequence := range self.activeSendSequences {
			if sendSequence.idleReclaim == nil {
				continue
			}
			idleSince := sendSequence.reclaimableSince()
			if idleSince == 0 || (candidate != nil && candidateIdleSince <= idleSince) {
				continue
			}
			candidate = sendSequence
			candidateIdleSince = idleSince
		}
		if candidate == nil && self.sequenceAdmissionNotify == notify {
			return true
		}
		// asked one, or already notified
		self.sequenceIdleWantedCount.Add(-1)
		if candidate != nil {
			select {
			case candidate.idleReclaim <- struct{}{}:
			default:
			}
		}
		return false
	}
	// A claim whose envelope waits in the budget's line holds its count slot
	// and share until the grant, so concurrent senders cannot pass them.
	var admission sendSequenceAdmission
	var waiter *transferMemoryReserveWaiter
	unclaim := func() {
		if !admission.counted {
			return
		}
		if waiter != nil {
			// a grant that raced the abandon is released by it
			waiter.abandon()
			waiter = nil
			admission.budget = nil
		}
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			self.releaseSequenceAdmissionWithLock(admission)
		}()
		admission = sendSequenceAdmission{}
	}
	// set while this sender waits
	var opened *sendSequenceOpened
	defer func() {
		if opened != nil {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			self.leaveSequenceOpenedWithLock(id, opened)
		}
	}()
	for {
		var existing *SendSequence
		var notify <-chan struct{}
		done := false
		admitted := false
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			if opened != nil {
				self.leaveSequenceOpenedWithLock(id, opened)
				opened = nil
			}
			defer func() {
				if wait && !done && !admitted && existing == nil {
					opened = self.awaitSequenceOpenedWithLock(id)
				}
			}()
			if self.closed || sendPack.Ctx.Err() != nil || self.ctx.Err() != nil {
				done = true
				return
			}
			if existing = self.sendSequences[id]; existing != nil {
				return
			}
			// subscribed in the same locked scope as the check below
			if self.sequenceAdmissionNotify == nil {
				self.sequenceAdmissionNotify = make(chan struct{})
			}
			notify = self.sequenceAdmissionNotify
			if admission.counted {
				if waiter != nil && self.sequenceAdmissionCount == 1 {
					// Every other sequence retired while this claim waited: it
					// is the client's first now, and the first never waits.
					select {
					case <-waiter.ready:
					default:
						// a grant that raced the abandon is released by it
						waiter.abandon()
						self.countSequenceEnvelopesWithLock(-admission.byteCount)
						admission.budget = nil
						admission.byteCount = 0
					}
					waiter = nil
					admitted = true
				}
				return
			}
			if !availableWithLock() {
				return
			}
			claim := sendSequenceAdmission{counted: true}
			if budget != nil && self.sequenceAdmissionCount == 0 {
				// The client's first sequence never waits for the budget: paid
				// for at once when it fits, else admitted unpaid.
				if budget.TryReserve(self.sendBufferSettings.SequenceMemoryByteCount) {
					claim.budget = budget
					claim.byteCount = self.sendBufferSettings.SequenceMemoryByteCount
				}
			} else if budget != nil {
				reserved, claimWaiter := budget.tryReserveOrQueue(self.sendBufferSettings.SequenceMemoryByteCount)
				if !reserved && claimWaiter == nil {
					return
				}
				waiter = claimWaiter
				claim.budget = budget
				claim.byteCount = self.sendBufferSettings.SequenceMemoryByteCount
			}
			admission = claim
			self.sequenceAdmissionCount += 1
			self.countSequenceEnvelopesWithLock(admission.byteCount)
			admitted = waiter == nil
		}()
		if done {
			unclaim()
			return nil, false
		}
		if existing != nil {
			unclaim()
			return existing, false
		}
		if !admitted && waiter != nil {
			select {
			case <-waiter.ready:
				admitted = true
			default:
			}
		}
		if admitted {
			waiter = nil
			sendSequence := self.createAdmittedSendSequence(id, sendPack, admission)
			admission = sendSequenceAdmission{}
			return sendSequence, false
		}
		if !wait {
			unclaim()
			return nil, true
		}
		if deadline == nil && 0 < timeout {
			deadline = time.After(timeout)
		}
		idleWanted := reclaimIdle(notify)
		var ready <-chan struct{}
		if waiter != nil {
			ready = waiter.ready
		}
		select {
		case <-ready:
		case <-notify:
		case <-opened.notify:
		case <-deadline:
			wait = false
		case <-sendPack.Ctx.Done():
		case <-self.ctx.Done():
		}
		if idleWanted {
			func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()
				// not notified: no longer waits. A sequence may already be
				// retiring for it.
				if self.sequenceAdmissionNotify == notify && 0 < self.sequenceIdleWantedCount.Load() {
					self.sequenceIdleWantedCount.Add(-1)
				}
			}()
		}
	}
}

// closeSendSequence removes all buffer-wide indexes before draining the
// sequence. Draining invokes intentionally synchronous acknowledgement
// callbacks, so it must happen after the map lock is released.
func (self *SendBuffer) closeSendSequence(
	id sendSequenceId,
	wireId sendSequenceWireId,
	sendSequence *SendSequence,
) {
	self.mutex.Lock()
	wasCurrent := sendSequence == self.sendSequences[id]
	// clean up
	if wasCurrent {
		delete(self.sendSequences, id)
	}
	if sendSequence == self.wireSendSequences[wireId] {
		delete(self.wireSendSequences, wireId)
	}
	if sendSequence == self.sendSequencesBySequenceId[sendSequence.sequenceId] {
		delete(self.sendSequencesBySequenceId, sendSequence.sequenceId)
	}
	self.releasePeerWithLock(sendSequence)
	if destinations, ok := self.sendSequenceDestinations[sendSequence]; ok {
		for destination := range destinations {
			if sendSequences, ok := self.sendSequencesByDestination[destination]; ok {
				delete(sendSequences, sendSequence)
				if len(sendSequences) == 0 {
					delete(self.sendSequencesByDestination, destination)
				}
			}
		}
		delete(self.sendSequenceDestinations, sendSequence)
	}
	var cancelLogicalLanes []*SendSequence
	if wasCurrent && id.LogicalLane == 0 {
		cancelLogicalLanes = self.endLogicalLanesWithLock(id.logicalLaneBase())
	}
	self.mutex.Unlock()
	if sendSequence.logicalLaneBasePinned {
		sendSequence.logicalLaneBasePinned = false
		sendSequence.logicalLaneBaseSequence.idleCondition.UpdateClose()
	}
	for _, candidate := range cancelLogicalLanes {
		candidate.Cancel()
	}

	// Close drains queued packs and invokes their completion callbacks.
	// Those callbacks are intentional backpressure and may block. Never
	// invoke them while holding the buffer-wide sequence-map lock: one
	// stalled destination must not prevent unrelated destinations from
	// finding or creating their own send sequence.
	sendSequence.Close()
}

// Ends the capability that lane zero advertised. Returns the data lanes opened
// under it, for the caller to cancel outside the lock.
func (self *SendBuffer) endLogicalLanesWithLock(base sendSequenceId) []*SendSequence {
	self.clearLogicalLaneVersionWithLock(base)
	if _, ok := self.logicalLaneOpeningHolds[base]; ok {
		delete(self.logicalLaneOpeningHolds, base)
		self.publishLogicalLaneOpeningHoldsWithLock()
	}
	var logicalLanes []*SendSequence
	for candidateId, candidate := range self.sendSequences {
		if candidateId.LogicalLane != 0 &&
			candidateId.logicalLaneBase() == base {
			logicalLanes = append(logicalLanes, candidate)
		}
	}
	return logicalLanes
}

// Ends the data lanes of a lane zero that failed, before its senders are told: a
// send they make replaces it, and its close then leaves the lanes to the
// replacement, which did not open them.
func (self *SendBuffer) endLogicalLanes(sendSequence *SendSequence) {
	id := sendSequence.id()
	if id.LogicalLane != 0 {
		return
	}
	var logicalLanes []*SendSequence
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.sendSequences[id] == sendSequence {
			logicalLanes = self.endLogicalLanesWithLock(id.logicalLaneBase())
		}
	}()
	for _, logicalLane := range logicalLanes {
		logicalLane.Cancel()
	}
}

func (self *SendBuffer) runSendSequence(id sendSequenceId, wireId sendSequenceWireId, sendSequence *SendSequence) {
	cleanup := false
	defer func() {
		self.mutex.Lock()
		delete(self.activeSendSequences, sendSequence)
		if service := sendSequence.windowPacer.service; service != nil {
			service.references--
			if service.references == 0 {
				delete(self.windowPacingServices, id.logicalLaneBase())
			}
		}
		if ledger := self.client.memoryOwnerLedger; ledger != nil {
			ledger.finish(transferMemoryOwnerSend, sendSequence.memoryOwnerChannelBytes(), cleanup)
		}
		// on every exit path, after cleanup and before done, so a joined
		// sequence's envelope is already back in its budget
		release := func() {
			self.releaseSequenceAdmissionWithLock(sendSequence.admission)
		}
		if envelopes := sendSequence.sharedEnvelopes(); envelopes != nil {
			envelopes.removeLane(sendSequence, release)
		} else {
			release()
		}
		sendSequence.admission = sendSequenceAdmission{}
		close(sendSequence.done)
		self.mutex.Unlock()
	}()
	if self.beforeRunSendSequenceForTest != nil {
		self.beforeRunSendSequenceForTest(id)
	}
	HandleError(func() {
		defer func() {
			if ledger := self.client.memoryOwnerLedger; ledger != nil {
				ledger.beginCleanup(transferMemoryOwnerSend, sendSequence.memoryOwnerChannelBytes())
				cleanup = true
			}
			self.closeSendSequence(id, wireId, sendSequence)
			if self.afterRunSendSequenceForTest != nil {
				self.afterRunSendSequenceForTest(id)
			}
		}()
		sendSequence.Run()
	})
}

func (self *SendBuffer) Pack(sendPack *SendPack, timeout time.Duration) (bool, error) {
	if sendPack.DeliverImmediately {
		sendPack.Ack = true
	}
	var sendSequence *SendSequence
	var success bool
	var err error
	// set once admission refused a data lane: the rest go on lane zero
	laneZero := false
	for i := 0; i < 3; i += 1 {
		select {
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		default:
		}
		if laneZero {
			sendPack.logicalLane = 0
		} else {
			sendPack.logicalLane = self.selectLogicalLane(sendPack)
		}
		id := sendSequenceId{
			Destination:         sendPack.Destination,
			CompanionContract:   sendPack.TransferOptions.CompanionContract,
			ForceStream:         sendPack.TransferOptions.ForceStream,
			EncryptionRole:      sendPack.EncryptionRole,
			EncryptionCompanion: sendPack.EncryptionCompanion,
			LogicalLane:         sendPack.logicalLane,
		}
		nextSendSequence := self.lookupSendSequence(id, sendSequence)
		// A new data lane waits for its first contract about as long as a round
		// trip, and only a few Packs may wait for a lane. Lane zero, which holds
		// a contract, carries the lane's flows meanwhile, also when the contract
		// never comes. So opening a lane takes no wait either.
		dataLane := id.LogicalLane != 0 && !sendPack.logicalLaneExplicit
		if nextSendSequence == nil {
			openTime := time.Time{}
			if 0 < timeout {
				openTime = time.Now()
			}
			openTimeout := timeout
			if dataLane {
				openTimeout = 0
			}
			var refused bool
			nextSendSequence, refused = self.openSendSequence(id, sendPack, openTimeout)
			if 0 < timeout {
				// the wait for admission is part of this send's deadline
				timeout = max(0, timeout-time.Since(openTime))
			}
			if refused {
				if id.LogicalLane != 0 && !sendPack.logicalLaneExplicit {
					laneZero = true
					sendSequence = nil
					continue
				}
				sendPack.admissionFailure = sendAdmissionSequence
				return false, nil
			}
		}
		if nextSendSequence == nil {
			// Capability may have been withdrawn between selection and creation.
			// Re-evaluate once through lane zero rather than rejecting ownership.
			if id.LogicalLane != 0 && !sendPack.logicalLaneExplicit {
				sendPack.logicalLane = 0
				sendSequence = nil
				continue
			}
			return false, errors.New("Done.")
		}
		if dataLane && !nextSendSequence.mayCarry() {
			// the lane was not tried
			i -= 1
			laneZero = true
			sendSequence = nil
			continue
		}
		sendSequence = nextSendSequence
		if success, err = sendSequence.Pack(sendPack, timeout); err == nil {
			return success, nil
		}
		if sendPack.Ctx.Err() != nil {
			// This caller still owns an unadmitted Pack. Its cancellation
			// says nothing about the shared sequence or accepted siblings.
			return false, err
		}
		if errors.Is(err, ErrEncryptionRequiredNotEstablished) {
			// Not a sequence problem: the Required entry gate refused the
			// send. Retrying on a recreated sequence would wait the same
			// budget again against the same unestablished session.
			return false, err
		}
		// sequence closed
	}
	return success, err
}

// SendEncryptedControl enqueues an `EncryptedControl` to `destination` as a
// regular Pack Frame (`MessageType = TransferEncryptedControl`); routing,
// retransmit, and in-order delivery reuse the sequence machinery, and the
// destination's ReceiveSequence intercepts these frames into the per-peer
// session.
//
// `ctx` gates entry and retries. Each admission attempt uses the SendBuffer's
// lifetime, so session cancellation does not retract an attempt already in
// progress. Successful admission transfers its bytes to the sequence's ordinary
// delivery lifetime.
func (self *SendBuffer) SendEncryptedControl(
	ctx context.Context,
	peerId Id,
	role sequenceTlsRole,
	ec *protocol.EncryptedControl,
	encryptionCompanion bool,
	contractCompanion bool,
	forceStream bool,
	networkPeer bool,
) bool {
	sent, _ := self.sendEncryptedControl(ctx, peerId, role, ec, encryptionCompanion, contractCompanion, forceStream, networkPeer, true)
	return sent
}

// SendEncryptedControl's one admission attempt, for a caller that retries on
// a loop of its own (the unknown-wrap nack, on its session's Run). retry is
// whether the attempt was refused with ctx and the buffer still live, when
// SendEncryptedControl would try again.
func (self *SendBuffer) sendEncryptedControlOnce(
	ctx context.Context,
	peerId Id,
	role sequenceTlsRole,
	ec *protocol.EncryptedControl,
	encryptionCompanion bool,
	contractCompanion bool,
	forceStream bool,
	networkPeer bool,
) (sent bool, retry bool) {
	return self.sendEncryptedControl(ctx, peerId, role, ec, encryptionCompanion, contractCompanion, forceStream, networkPeer, false)
}

// SendEncryptedControl, with its retries when retrying.
func (self *SendBuffer) sendEncryptedControl(
	ctx context.Context,
	peerId Id,
	role sequenceTlsRole,
	ec *protocol.EncryptedControl,
	encryptionCompanion bool,
	contractCompanion bool,
	forceStream bool,
	networkPeer bool,
	retrying bool,
) (sent bool, retry bool) {
	select {
	case <-ctx.Done():
		return false, false
	default:
	}
	ecBytes, err := ProtoMarshal(ec)
	if err != nil {
		return false, false
	}
	// Pack transfers ecBytes only when it returns success. Every shutdown,
	// timeout, and admission rejection leaves ownership here.
	ownedEcBytes := true
	defer func() {
		if ownedEcBytes {
			MessagePoolReturn(ecBytes)
		}
	}()
	frame := &protocol.Frame{
		MessageType:  protocol.MessageType_TransferEncryptedControl,
		MessageBytes: ecBytes,
	}
	// Mirror the transfer options the application's data path uses for this
	// destination, especially the force-stream lane learned at send-session
	// acquisition. The Pack carries both lane fields, so the carrier and data
	// must select the same receiver-visible head rather than splitting one
	// logical encrypted flow across separate sequence lanes.
	//
	// The carrier rides one send sequence per (peer, companion, role).
	// `contractCompanion` (the session's carrierCompanion) is which contract it
	// rides; `encryptionCompanion` (the session identity bit) keys the
	// sequence/session. They differ only for a server reply, where the identity
	// is the initiator's echoed bit but the contract is
	// EncryptionControlUseCompanion. Symmetric config: both false.
	opts := self.client.settings.DefaultTransferOpts
	opts.NoBudget = true
	opts.Ack = true
	opts.CompanionContract = contractCompanion
	// companion carriers stay off streams: the platform rejects companion
	// stream contracts (see the V(2) diagnostic below)
	opts.ForceStream = forceStream && !contractCompanion
	opts.NetworkPeer = networkPeer && !contractCompanion
	// V(2) diagnostic: in symmetric mode no encryption-control carrier should
	// be a companion. Log the decision so a companion carrier (whose Stream-mode
	// contract the platform rejects → handshake stalls) can be caught.
	if self.log.V(2).Enabled() {
		self.log.Infof(
			"[sb][enc-ctrl]%s peer=%s role=%v companion=%t contract-companion=%t\n",
			self.client.ClientTag(), peerId, role, encryptionCompanion, contractCompanion,
		)
	}
	sendPack := &SendPack{
		TransferOptions:  opts,
		Frame:            frame,
		Destination:      peerId,
		AckCallback:      func(error) {},
		MessageByteCount: ByteCount(len(ecBytes)),
		Ctx:              self.ctx,
		// Pin to plaintext on every (re)send. These frames bootstrap the
		// per-peer cipher; sending them wrapped would deadlock the
		// handshake whenever the local cipher becomes available before
		// the peer's side completes its half. See writeMaybeWrappedBytes.
		ForceUnwrapped: true,
		// Carry EncryptedControl on the send sequence of the originating
		// session's role (client-session handshake bytes on the (peer,client)
		// sequence, server-session bytes on the (peer,server) one). For the
		// client role this is the same sequence the application data uses, so
		// the ClientHello produced by that sequence's own restart rides it
		// without spawning a second sequence (no recursion); the restart is a
		// no-op while a handshake is already in flight. The EncryptedControl's
		// `session_role` + `companion` tell the receiver which complement
		// session to route each frame to.
		EncryptionRole:      role,
		EncryptionCompanion: encryptionCompanion,
		joinsHandshake:      ec.ControlType == protocol.EncryptedControlType_EncryptedControlIdentityProof,
	}
	if self.beforeEncryptedControlPackForTest != nil {
		self.beforeEncryptedControlPackForTest(ecBytes)
	}
	for {
		if success, _ := self.Pack(sendPack, self.client.settings.BufferTimeout); success {
			ownedEcBytes = false
			return true, false
		}
		select {
		case <-ctx.Done():
			return false, false
		case <-self.ctx.Done():
			return false, false
		default:
		}
		if !retrying {
			return false, true
		}
	}
}

func (self *SendBuffer) Ack(destinationId Id, ack *protocol.Ack, timeout time.Duration) bool {
	receiveAck, err := receiveAckMessageFromProtocol(ack)
	if err != nil {
		return false
	}
	result := self.ackMessageDetailed(destinationId, receiveAck, timeout)
	return result == receiveAckHandoffAccepted ||
		result == receiveAckHandoffAcceptedAfterWait
}

func (self *SendBuffer) ackMessage(
	destinationId Id,
	ack receiveAckMessage,
	timeout time.Duration,
) bool {
	result := self.ackMessageDetailed(destinationId, ack, timeout)
	return result == receiveAckHandoffAccepted ||
		result == receiveAckHandoffAcceptedAfterWait
}

func (self *SendBuffer) ackMessageDetailed(
	destinationId Id,
	ack receiveAckMessage,
	timeout time.Duration,
	forwarding ...streamForwardingAckIngress,
) receiveAckHandoffResult {
	self.mutex.Lock()
	sequence := self.sendSequencesBySequenceId[ack.sequenceId]
	if sequence != nil && sequence.destination != destinationId {
		sequence = nil
	}
	self.mutex.Unlock()
	if sequence == nil {
		if self.log.V(1).Enabled() {
			self.log.Infof("[sb]ack miss sequence does not exist %s\n", destinationId)
		}
		return receiveAckHandoffSequenceMissing
	}
	result, _ := sequence.ackMessageDetailed(ack, timeout, forwarding...)
	return result
}

// What every live send sequence to one destination has put on the wire,
// first writes and recovery rewrites separately (THROUGHPUTFIX §13). A
// diagnostic read under the buffer lock; the counters themselves are
// per-sequence atomics advanced at the write.
type SendDestinationStats struct {
	SequenceCount        int
	WriteCount           uint64
	WriteByteCount       uint64
	ResendWriteCount     uint64
	ResendWriteByteCount uint64
	// SendWindow is what the sequences to this destination may hold
	// unacknowledged, and the evidence the rule derived it from. `Sized` is
	// false when the rule is off or had no samples, which a campaign needs in
	// order to tell a setting that engaged from one that silently did nothing.
	SendWindow SendWindowEstimate
	// Rtt is the acknowledgement round trip over the sequences to this
	// destination, carried with its evidence: an unsampled estimate and a
	// measured sub-millisecond one are different facts and the type keeps them
	// apart.
	//
	// It is here because a per-destination ceiling is its resend queue over
	// the effective acknowledgement round trip, and that divisor is the
	// network's round trip plus terms of ours. Whether it is mostly ours or
	// mostly the network's decides between raising the queue, which buys
	// throughput proportionally and costs memory proportionally, and
	// shrinking the divisor, which buys the same throughput for no memory.
	// The sequence already measures the quantity; nothing outside could read
	// it.
	//
	// Interim: this is a reader on an accumulating surface, where the rule
	// would put a decision input on a mechanism surface that the deciding
	// predicate itself reads. The next mechanism change is where that shape
	// gets established, rather than by retrofitting stats types that work.
	Rtt RttEstimate
	// how many of this destination's sequences contributed a sampled estimate
	RttSequenceCount int
	// Separate timestamped owner samples; never derived from historical route
	// maxima. Each sequence has its own sampling instant and missing-data flag.
	LiveDiagnosticsEnabled bool
	LiveSequences          []SendSequenceLiveSnapshot
}

func (self *SendBuffer) DestinationSendStats(destinationId Id) SendDestinationStats {
	self.mutex.Lock()
	sequences := map[*SendSequence]bool{}
	for id, sequence := range self.sendSequences {
		if id.Destination == destinationId {
			sequences[sequence] = true
		}
	}
	for sequence := range self.sendSequencesByDestination[destinationId] {
		sequences[sequence] = true
	}
	self.mutex.Unlock()

	stats := SendDestinationStats{SequenceCount: len(sequences)}
	if self.sendBufferSettings != nil {
		stats.LiveDiagnosticsEnabled = self.sendBufferSettings.LiveDiagnostics
	}
	meanRttTotal := time.Duration(0)
	newestSampleAge := time.Duration(0)
	minimumRtt := time.Duration(0)
	now := time.Now()
	for sequence := range sequences {
		if stats.LiveDiagnosticsEnabled || sequence.liveDiagnostics != nil {
			stats.LiveSequences = append(stats.LiveSequences, sequence.readSendLiveSnapshot())
		}
		stats.WriteCount += sequence.writeCount.Load()
		stats.WriteByteCount += sequence.writeByteCount.Load()
		stats.ResendWriteCount += sequence.resendWriteCount.Load()
		stats.ResendWriteByteCount += sequence.resendWriteByteCount.Load()
		// the window's own lock is a leaf, and the buffer lock above is
		// already released
		stats.observeWindowEstimate(sequence.sendWindowSnapshot(now))
		if estimate := sequence.rttWindow.Estimate(); estimate.Sampled() {
			meanRttTotal += estimate.Mean
			stats.Rtt.SampleCount += estimate.SampleCount
			if stats.RttSequenceCount == 0 || estimate.NewestSampleAge < newestSampleAge {
				newestSampleAge = estimate.NewestSampleAge
			}
			// the smallest live sample over the destination's sequences
			if stats.RttSequenceCount == 0 || estimate.Min < minimumRtt {
				minimumRtt = estimate.Min
			}
			stats.RttSequenceCount += 1
		}
	}
	if 0 < stats.RttSequenceCount {
		stats.Rtt.Mean = meanRttTotal / time.Duration(stats.RttSequenceCount)
		stats.Rtt.Min = minimumRtt
		stats.Rtt.NewestSampleAge = newestSampleAge
	}
	return stats
}

func (self *SendBuffer) ResendQueueSizeAndMessageTypes(destinationId Id, _ MultiHopId, companionContract bool, forceStream bool) (int, ByteCount, Id, []protocol.MessageType) {
	self.mutex.Lock()
	sequences := make([]*SendSequence, 0, maxLogicalDataLaneCount+1)
	for logicalLane := uint32(0); logicalLane <= maxLogicalDataLaneCount; logicalLane++ {
		if sequence := self.sendSequences[sendSequenceId{
			Destination:       destinationId,
			CompanionContract: companionContract,
			ForceStream:       forceStream,
			LogicalLane:       logicalLane,
		}]; sequence != nil {
			sequences = append(sequences, sequence)
		}
	}
	self.mutex.Unlock()

	var count int
	var byteSize ByteCount
	var sequenceId Id
	haveSequenceId := false
	var messageTypes []protocol.MessageType
	for _, sequence := range sequences {
		sequenceCount, sequenceByteSize, currentSequenceId, sequenceMessageTypes :=
			sequence.ResendQueueSizeAndMessageTypes()
		if !haveSequenceId || sequence.logicalLane == 0 {
			// Preserve the historical lane-zero signal id when it exists. With
			// only data lanes alive, return a representative live id.
			sequenceId = currentSequenceId
			haveSequenceId = true
		}
		count += sequenceCount
		byteSize += sequenceByteSize
		messageTypes = append(messageTypes, sequenceMessageTypes...)
	}
	return count, byteSize, sequenceId, messageTypes
}

func (self *SendBuffer) ResendQueues(destinationId Id) []SequenceQueueStats {
	sequences := map[*SendSequence]bool{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		for id, sequence := range self.sendSequences {
			if id.Destination == destinationId {
				sequences[sequence] = true
			}
		}
		for sequence := range self.sendSequencesByDestination[destinationId] {
			sequences[sequence] = true
		}
	}()

	queues := make([]SequenceQueueStats, 0, len(sequences))
	for sequence := range sequences {
		itemCount, byteCount, sequenceId, messageTypes := sequence.ResendQueueSizeAndMessageTypes()
		queues = append(queues, SequenceQueueStats{
			SequenceId:        sequenceId,
			CompanionContract: sequence.companionContract,
			ForceStream:       sequence.forceStream,
			LogicalLane:       sequence.logicalLane,
			ItemCount:         itemCount,
			ByteCount:         byteCount,
			MessageTypes:      messageTypes,
		})
	}
	return queues
}

// called before a send sequence writes a transfer frame with a stream id,
// once per destination
func (self *SendBuffer) AssociateDestination(sendSequence *SendSequence, destinationId Id) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	sendSequences, ok := self.sendSequencesByDestination[destinationId]
	if !ok {
		sendSequences = map[*SendSequence]bool{}
		self.sendSequencesByDestination[destinationId] = sendSequences
	}
	sendSequences[sendSequence] = true

	destinations, ok := self.sendSequenceDestinations[sendSequence]
	if !ok {
		destinations = map[Id]bool{}
		self.sendSequenceDestinations[sendSequence] = destinations
	}
	destinations[destinationId] = true
}

// Cancels and joins every send sequence that can carry one exact destination.
// The destination index covers multi-hop associations; the primary id scan
// also catches a fresh sequence before its first route association.
func (self *SendBuffer) cancelDestinationAndWait(destinationId Id) {
	self.mutex.Lock()
	sequences := map[*SendSequence]bool{}
	for id, sequence := range self.sendSequences {
		if id.Destination == destinationId {
			sequences[sequence] = true
		}
	}
	for sequence := range self.sendSequencesByDestination[destinationId] {
		sequences[sequence] = true
	}
	self.mutex.Unlock()

	for sequence := range sequences {
		sequence.Cancel()
	}
	for sequence := range sequences {
		<-sequence.done
	}
}

// Cancels every send sequence, running or exiting, with a listed identity, and
// returns the identities that had one. Each exit reports finals for the
// sequence's open contracts and flushes its queued ones. Does not wait.
func (self *SendBuffer) cancelSendSequences(sendSequenceIds map[sendSequenceId]bool) map[sendSequenceId]bool {
	canceledSendSequenceIds := map[sendSequenceId]bool{}
	if len(sendSequenceIds) == 0 {
		return canceledSendSequenceIds
	}
	sequences := []*SendSequence{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		for sequence := range self.activeSendSequences {
			id := sequence.id()
			if sendSequenceIds[id] {
				sequences = append(sequences, sequence)
				canceledSendSequenceIds[id] = true
			}
		}
	}()
	for _, sequence := range sequences {
		sequence.Cancel()
	}
	return canceledSendSequenceIds
}

// Admission closes permanently, even while the owning Client is still live.
// Retry owners consult this only after an enqueue error.
func (self *SendBuffer) admissionClosed() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.closed
}

func (self *SendBuffer) Close() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.closed = true
	// senders waiting for sequence admission see the close
	self.notifySequenceAdmissionWithLock()
	// cancel all open sequences
	// the control of the sequence will close it
	for _, sendSequence := range self.sendSequences {
		sendSequence.Cancel()
	}
}

func (self *SendBuffer) Cancel() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.closed = true
	self.notifySequenceAdmissionWithLock()
	// cancel all open sequences
	for _, sendSequence := range self.sendSequences {
		sendSequence.Cancel()
	}
}

// closeAndWait closes sequence admission and joins every lifecycle worker that
// was admitted before the close boundary. Worker completion is published only
// after SendSequence.Close has drained all queue and resend ownership.
func (self *SendBuffer) closeAndWait(ctx context.Context) error {
	self.Close()

	self.mutex.Lock()
	sequences := make([]*SendSequence, 0, len(self.activeSendSequences))
	for sendSequence := range self.activeSendSequences {
		sequences = append(sequences, sendSequence)
	}
	self.mutex.Unlock()

	for _, sendSequence := range sequences {
		if self.beforeCloseWaitForTest != nil {
			self.beforeCloseWaitForTest(sendSequence.id())
		}
		if err := waitForLifecycleDone(ctx, sendSequence.done, "send sequence"); err != nil {
			return err
		}
	}
	return nil
}

func (self *SendBuffer) Flush() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// cancel all open sequences
	for _, sendSequence := range self.sendSequences {
		// if !sendSequenceId.Destination.IsControlDestination() {
		sendSequence.Cancel()
		// }
	}
}

type SendSequence struct {
	ctx    context.Context
	cancel context.CancelFunc
	// done closes after the owning SendBuffer removes every index and drains
	// all Pack, resend, callback, and message-pool ownership.
	done chan struct{}

	client     *Client
	sendBuffer *SendBuffer
	log        Logger

	destination Id
	// contractStateLock protects the route hint and the cancelable acquisition
	// generation derived from it. Pack callers may promote a direct-created
	// sequence while Run is waiting for a contract.
	contractStateLock          sync.Mutex
	intermediaryIds            MultiHopId
	contractContext            context.Context
	cancelContractContext      context.CancelFunc
	contractMetadataGeneration uint64

	companionContract bool
	forceStream       bool
	// Written only by the send owner, before terminal callbacks can cancel peers.
	exitDiagnosticWritten bool
	logicalLane           uint32
	// An implicitly negotiated data lane holds one IdleCondition reference on
	// the exact lane-zero generation that advertised support. closeSendSequence
	// releases it exactly once after removing the data lane from public indexes.
	logicalLaneBaseSequence *SendSequence
	// Set once the sequence holds a contract or needs none. Until then a data
	// lane takes no Pack, and lane zero carries its flows (SendBuffer.Pack).
	carries               atomic.Bool
	logicalLaneBasePinned bool
	// The opening hold lane zero placed on its class, nil before its first
	// contract or when it holds nothing; settled once it has placed one or
	// has had cause not to. Owned by the send worker.
	logicalLaneOpeningHold        *logicalLaneOpeningHold
	logicalLaneOpeningHoldSettled bool
	// networkPeer is immutable contract policy captured from the first Pack.
	// It is intentionally absent from sendSequenceId/wire identity: changing a
	// local sizing hint must never fork two receiver-indistinguishable
	// sequences.
	networkPeer bool
	// encryptionRole is the per-peer session role this send sequence uses:
	// client for normal application data (the default), server for
	// EncryptedControl carriers and server-session replies.
	encryptionRole sequenceTlsRole
	// encryptionCompanion is the per-peer session identity companion this
	// sequence uses (distinct from `companionContract`). Keys the acquired
	// session and is stamped on every pack as the `session_companion` wire hint.
	encryptionCompanion bool
	sequenceId          Id

	sendBufferSettings *SendBufferSettings

	// the head contract. this contract is also in `openSendContracts`
	sendContract                   *sequenceContract
	sendContractAcked              bool
	sendContractMetadataGeneration uint64
	// When the last new message that expects an acknowledgement was written
	// first, a time.Now reading. Owned by the sequence goroutine.
	lastMessageTime time.Time
	// contracts are closed when the data are acked
	// these contracts are waiting for acks to close
	openSendContracts map[Id]*sequenceContract
	// THROUGHPUTFIX §39.1: the successor announced ahead of its data. It is
	// already in `openSendContracts` and at the receiver, and it becomes
	// `sendContract` when the current contract runs out, with
	// `sendContractAcked` taken from its `acknowledgedAhead`. Owned by the
	// sequence goroutine.
	aheadSendContract                   *sequenceContract
	aheadSendContractMetadataGeneration uint64
	// Whether this contract has already tried to announce its successor. The
	// queue poll is cheap but not free, and without this a sequence whose
	// prefetch has not landed would poll on every debit for the rest of the
	// contract. One attempt per contract, and a miss falls back to today's
	// path for that contract only. Reset when a contract becomes current.
	aheadSendContractAttempted bool
	// Whether the current contract's successor has been requested, and when
	// the current contract became current, which is where its consumption
	// rate is measured from (see `ContractPrefetchLeadTime`). Both reset when
	// a contract becomes current. Owned by the sequence goroutine.
	successorContractRequested bool
	sendContractSetTime        time.Time
	// The manager's rate-limit refusal count when the successor was marked
	// requested (ContractManager.createContractRateLimitRefusalCount). Once
	// it moves, the successor's own request may have been the one refused.
	successorContractRequestedRefusals uint64
	// Whether the current contract's successor is requested at take and at
	// announcement rather than once it is due (`successorContractEagerForKey`).
	successorContractEager bool
	// Set when a contract became current without an opening Pack of its own,
	// so the next acknowledged Pack carries its contract frame and the
	// receiver switches where it switches today. A no-acknowledgement Pack
	// never carries it: the receiver already holds the contract it names, and
	// a switch made out of order would charge Packs still in flight under the
	// predecessor to the successor. Owned by the sequence goroutine.
	sendContractFrameDue bool
	// FILLFRACTION.md. Set once any contract of this sequence is acknowledged
	// by the receiver. Before it, a no-acknowledgement Pack is promoted onto
	// the opening contract with its head, as it always was: there is no
	// contract the receiver holds for it to ride, and waiting a round trip
	// for the opening would delay every new sequence's first datagrams. After
	// it, a boundary never promotes. Owned by the sequence goroutine.
	sendContractEverAcknowledged bool
	// Set when a no-acknowledgement Pack switched the sequence onto an
	// announced successor: no acknowledged Pack may follow to carry the new
	// contract's frame, so one contract-only control Pack carries it, and the
	// receiver retires the predecessor where it does today. Owned by the
	// sequence goroutine.
	sendContractActivationDue bool
	// Whether a no-acknowledgement Pack is waiting in the scheduler at a
	// contract boundary, so the loop wakes for its deadline. Owned by the
	// sequence goroutine.
	noAckContractHoldActive bool
	// FILLFRACTION.md. The acknowledged contract this sequence moved away from
	// while its successor's acknowledged introduction is still in flight. It is
	// kept open and unretired, so no-acknowledgement Packs can keep riding its
	// headroom (the share above ContractFillFraction) under a contract the
	// receiver holds. It is retired once the successor is acknowledged, when
	// the next switch replaces it, or when the path changes. Its set time and
	// metadata generation are the ones it had as the current contract. Owned
	// by the sequence goroutine.
	noAckHeadroomContract                   *sequenceContract
	noAckHeadroomContractSetTime            time.Time
	noAckHeadroomContractMetadataGeneration uint64
	// The contract whose headroom the debit in progress charged, from the
	// debit until its Pack is serialized or the debit is rolled back. That
	// Pack names this contract and is never promoted. Owned by the sequence
	// goroutine.
	noAckHeadroomCharge *sequenceContract
	// The manager's queued-contract generation when an announcement that was
	// due found nothing queued, and whether one did. The queue is looked at
	// again only once the generation moves, so a sequence waiting for its
	// prefetch costs one atomic read per write. Reset when a contract becomes
	// current. Owned by the sequence goroutine.
	aheadSendContractMissed           bool
	aheadSendContractMissedGeneration uint64

	// packMutex protects packs from Close. Pack only needs a read lock so
	// multiple callers can wait on the bounded queue independently. An
	// application send using an infinite timeout could hold an exclusive lock
	// while the queue was full, preventing a finite-time liveness probe behind it
	// from observing its own timeout. That hid a route-full condition
	// indefinitely. Close takes the write lock after canceling the sequence,
	// which wakes every blocked Pack before the channel is closed.
	packMutex     sync.RWMutex
	packs         chan *SendPack
	protocolPacks chan *SendPack
	// packAdmission counts both channel-resident and scheduler-resident Packs,
	// so flow isolation cannot expand the configured memory bound.
	packAdmission *sendPackAdmission
	// what the uploads of the lane share (ip_remote_multi_client_upload_window.go)
	uploadRoom *uploadLaneRoom
	// Orders the Packs that Run took from the channels. Only Run uses it.
	packScheduler *sendPackScheduler
	// Protocol retains an independent count-only raw handoff, released when
	// serialized or disposed, never when its reliable original is ACKed.
	protocolAdmission *sendPackAdmission
	// The tunnel's own packets that wait beside packs (transfer_tunnel_packs.go).
	tunnelPacks tunnelPackQueue
	// Retained admission and ordinary ACK-timeout retirement arbitrate on one
	// word. Once this generation has accepted non-regenerable ownership, an
	// unrelated timeout can retire only its own item, including while the
	// retained Pack still waits in ingress or the scheduler.
	ackTimeoutDisposition atomic.Uint32
	// The deadline of the pack the loop is writing, read by the write so it
	// spends what the caller has left rather than a fresh write timeout.
	// Owned by the sequence goroutine, which is the only writer and reader.
	currentPackDeadline time.Time
	// whether it is a datagram that goes first (sendPackScheduler.goesBefore)
	currentPackGoesFirst bool
	// The connection of that pack (windowLineFlow), for its item.
	currentLineFlow windowLineFlow
	windowPacer     windowBurstPacer
	// At most one due retry may be selected while the current write owns
	// the physical waiter. This record owns no bytes or service reservation.
	pendingRecovery *sendRecoverySelection
	// Exact physical FIFO evidence belongs to the sequence, not every item.
	fifoRepair fifoRepairState
	// THROUGHPUTFIX §38.12's first stage. The loop publishes an immutable
	// snapshot of what an immediate no-acknowledgement write needs — the
	// writer handle and the contract it may charge — and a caller reads the
	// pointer once per write and uses that snapshot for the whole write, so a
	// contract switch mid-write cannot tear it. Nil while there is nothing a
	// caller may write against, which sends every no-acknowledgement pack to
	// the queue exactly as before.
	noAckFastPath atomic.Pointer[noAckFastPathSnapshot]
	// the loop's own view of what it last published, for the reservation
	// carried over when it publishes the next one
	noAckFastPathPublished *noAckFastPathSnapshot
	// What callers wrote against a snapshot's contract, handed to the loop to
	// apply on its own goroutine: the caller's goroutine owns none of the
	// sequence's accounting. A leaf lock, like the eviction handoff.
	noAckFastPathAccountingMutex   sync.Mutex
	pendingNoAckFastPathAccounting []noAckFastPathAccounting
	// The list the loop applied last, emptied, for the next writes' records.
	// Under the same mutex.
	freeNoAckFastPathAccounting []noAckFastPathAccounting
	// Lazy, coalesced settlement wake. Retirement owns the small pending map;
	// callers only signal the immutable channel published in their snapshot.
	noAckFastPathSettled       chan struct{}
	pendingNoAckContractCloses map[Id]*sequenceContract
	// Whether a pack entering now could NOT also enter the resend queue,
	// published by the send loop each pass. A reliable pack takes its
	// admission slot only when this is clear (THROUGHPUTFIX §38.11):
	// admission bounds the packs held but not yet written, and a slot held by
	// a pack that cannot progress is a slot denied to one that could.
	//
	// Stored in the negative deliberately, so the zero value admits. An
	// atomic.Bool is false on a sequence that was never constructed through
	// newSendSequenceWithLogicalLane, and a flag whose zero value blocks would
	// hold every reliable pack of such a sequence forever — which is what it
	// did: a bare SendSequence built by a cell, driven through its pack
	// channel with no send loop to publish anything, refused every retry. A
	// gate that nothing has published must fail open.
	resendCapacityUnavailable resendCapacityGate
	// A producer waiting outside Pack admission is still a real retention
	// owner. Its arrival or departure wakes the loop to join or leave the
	// shared budget's line without giving idle sequences a speculative turn.
	retainedAdmissionWake               chan struct{}
	afterRetainedAdmissionDemandForTest func()
	// Prepared provider returns have already paid memory admission. They must
	// still wait for the same protocol window / reliable-flight capacity.
	preparedFlightUnavailable resendCapacityGate
	preparedHandoffWake       chan struct{}
	currentPreparedHandoff    *preparedSendHandoff // sequence owner only, during contract acquisition
	// Lifetime-budget bytes reserved for this sequence when its turn in the
	// budget's line came, until its next item reservation takes them. Owned by
	// Run (see its retained-memory wait).
	resendMemoryGrant ByteCount
	// This sequence's place among the large next messages that pass a root cut.
	// Owned by Run.
	nextMessageTurn nextMessageTurn
	// Whether one ready offer may be the next message that passes a root cut
	// (nextMessageOfferOpen).
	nextMessageOffer atomic.Uint32
	// runs when an offer has its share, before and after it takes the door
	nextMessageOfferForTest func(taken bool)
	// The scratch and growth of a rewrite of one retained Pack, which each
	// Pack's admission pays and moves here once its wire is built
	// (sendRewriteReserve); made with the first, nil until then.
	rewriteReserve atomic.Pointer[sendRewriteReserve]
	// Only the sequence worker reads the mutable contract. Caller-side
	// prepared admission uses its atomically published serialized size.
	preparedContractByteCount atomic.Int64
	// Published by Run after each route-policy snapshot so concurrent Pack
	// callers never read the goroutine-owned multi-route writer directly.
	flowIsolation   atomic.Bool
	ackMutex        sync.Mutex
	forwardingOffer atomic.Pointer[streamForwardingOffer]
	// Explicit legacy owners may supply a queue. Constructor-owned ACKs
	// coalesce directly into ackWindow and leave this channel nil.
	acks chan receiveAckMessage
	// ACK processing may run in the receiving caller or compatibility worker.
	// Publish its failure before cancellation wakes the send owner.
	ackWorkerExited atomic.Bool
	// ackWindow is published before sequence indexing. Production handoff folds
	// validated feedback here before returning accepted, so worker scheduling
	// cannot hide received progress from the owner's lifetime checks.
	ackWindow *sequenceAckWindow

	// The loop's last wait was on the shared resend budget alone: something
	// to admit, room for it in the window, no other gate, and no room in the
	// pool. Written only by the send loop, through setResendBudgetBound;
	// atomic for the window estimate's readers.
	resendBudgetBound atomic.Bool

	resendQueue *resendQueue
	// Bounded exact terminal coverage; protected by resendQueue.stateLock.
	immediateTerminals []immediateOrdinalRange
	// Immediate originals retain an independent configured count, never DATA bytes.
	immediateSendCount int
	immediateSendLimit int
	immediateWaitCount uint64
	immediateWaitNanos time.Duration
	immediateWaitStart time.Time
	detachedAck        sendAckIdentity
	ackLifetimes       sendAckLifetimes
	// In the order of their numbers. Only Run changes it, under resendQueue.stateLock, because
	// an acknowledgement finds what is kept in it.
	sendItems          []*sendItem
	nextSequenceNumber uint64
	flightController   *sendFlightController
	// Set by endAdmission; only Run's goroutine uses it.
	admissionEnded bool
	// Set only after three-later-ACK evidence proves this sequence has holes.
	// Tail probing stays off for reliable ordered carriers that show no gap.
	selectiveGapRecoveryActive bool
	// Owned by the send worker. Once applied, selective evidence stays known
	// for the sequence lifetime even after cumulative progress clears it.
	selectiveAckObserved bool
	// When the destination's latest network change notice arrived, unix
	// nanos, zero for none (transfer_peer_network_change.go). Written by the
	// client's network quality worker, read by the send worker.
	peerNetworkChangeNanos atomic.Int64
	// Nil in production; deterministically observes full-flight recovery work.
	beforeSelectiveAckRecoveryForTest func()

	// contract acquisition blocks this sequence, so track how much of its life
	// goes into waiting for one. atomics so stats can be read without taking
	// the sequence lock.
	contractWaitNanos atomic.Int64
	contractWaitCount atomic.Int64
	// contractTakenForTest is a nil production seam that lets regressions pause
	// after queue ownership transfers but before the contract becomes the head.
	contractTakenForTest func(sendContractMetadata)
	// Nil in production; a row's clock for the successor projection
	// (`successorContractDue`).
	successorContractNowForTest func() time.Time

	idleCondition *IdleCondition
	// This sequence's claim on its client's sequence admission, set before
	// its goroutine starts and released by SendBuffer.runSendSequence once
	// cleanup has finished. Zero for an uncounted (control) sequence.
	admission sendSequenceAdmission
	// A counted sequence's loop publishes, as it parks, the unix nanoseconds
	// since it last had queued or unacknowledged work, and zero while it has
	// some; the idle reclaim of SendBuffer.openSendSequence reads it to choose
	// the least recently active. Nil reclaim channel for an uncounted sequence.
	reclaimIdleSince atomic.Int64
	// A request to retire now if still idle, from a sender waiting for
	// admission. Buffered one; a full channel already holds the request.
	idleReclaim chan struct{}
	// One more than the idle condition's modification id at which this
	// sequence last declined a reclaim with no activity since its pass; zero
	// when it has not, or has been active since.
	reclaimDeclinedModId atomic.Uint64

	rttWindow   *RttWindow
	earlyResend earlyResendState
	// At most one physical write per send worker; protected by resendQueue.stateLock.
	pendingReceiverRtt pendingReceiverRtt
	pacingReadyWrite   windowPacingReadyWrite
	// The queue lock owns cumulative service publication independently of delivery.
	serviceAckHeadNumber uint64
	serviceAckHeadSet    bool
	// lastHeadAckTime is when the cumulative (head) ACK last advanced.
	lastHeadAckTime time.Time
	// The send hole this sequence holds open at its destination, as last
	// published to the client (transfer_send_hole.go). Owned by Run.
	sendHole sendHoleState
	// The first successful acknowledged-lane write since the destination last
	// acknowledged an outstanding item, zero while nothing written is
	// unanswered. Owned by the send worker; RetainedAckTimeout runs from here.
	retainedSilenceStart time.Time
	// what this sequence has put on the wire: first writes and recovery
	// rewrites, counted at the write, so a destination's egress can be
	// split into delivery and retransmission (THROUGHPUTFIX §13)
	writeCount           atomic.Uint64
	writeByteCount       atomic.Uint64
	resendWriteCount     atomic.Uint64
	resendWriteByteCount atomic.Uint64
	// Nil unless explicitly enabled. Only the send owner scans retained items;
	// diagnostic readers request an immutable sample without taking its locks.
	liveDiagnostics *sendLiveDiagnostics

	// The send worker owns replacement and all direct uses. Statistics copy
	// the handle under this leaf lock before reading its concurrent policy.
	contractWriterStateLock  sync.Mutex
	contractMultiRouteWriter MultiRouteWriter
	// Nil in production; tests rendezvous at the handle access after external
	// selector effects, without holding the publication lock.
	beforeContractWriterAccessForTest func(publish bool)
	// Delivery checkpoints pair time, cumulative release and first-delivered
	// service totals. The 64-entry ring costs 1,536 bytes, allocated only for
	// a delivery-sized window or delivery-bounded reliable admission.
	// The ring is advanced by the acknowledgement worker and read by the
	// window rule, which a stats caller on any goroutine can reach through
	// DestinationSendStats. A leaf lock: nothing is taken under it.
	deliveredBytesMutex       sync.Mutex
	deliveredBytes            []deliveredBytesSample
	deliveredBytesHead        int
	deliveredBytesCount       int
	deliveredByteTotal        ByteCount
	deliveredServiceByteTotal ByteCount
	// Admission retains capacity independently of the adaptive service rate.
	windowSize sendWindowSizeState
	// only at an exit, from the first acknowledgement on
	windowLine atomic.Pointer[windowLine]
	// Quality reset excludes an in-flight estimate; ACK publication retains
	// its own leaf-lock timestamp barrier instead of waiting on this lock.
	windowQualityLock             sync.RWMutex
	windowQualityLastNotification time.Time
	// the newest network path generation this sequence accepted (see
	// networkQualityChangedOnPath); guarded by windowQualityLock
	windowQualityPathGeneration  uint64
	beforeWindowRetentionForTest func()
	// Nil in production; counts receiver timing reads, so a regression pins
	// one ring scan per window estimate without a timing assertion.
	beforeReceiverWindowTimingForTest func()
	// Protected by deliveredBytesMutex with the generation's checkpoints.
	windowQualityAfterNanos int64
	// the receiver's latest advertised hold (THROUGHPUTFIX §37.3)
	receiveWindowByteCount atomic.Uint64
	receiveWindowSet       atomic.Bool
	// The first advertisement or most recent capacity increase. The delivery
	// cap is lagged against this step: delivery measured at the preceding
	// smaller window must not be allowed to drag the larger window back down
	// (THROUGHPUTFIX §37.21).
	receiveWindowSetAtNanos atomic.Int64
	// What the destination's acknowledgements told, on any sequence to it; nil
	// for the platform, and for a sequence no SendBuffer opened.
	peer *sendPeer
	// Encodes the latest advertised microseconds plus one, so immediate
	// acknowledgements and a legacy receiver remain distinct. Sequence scoped.
	receiveAckCompressMicros atomic.Uint64
	// whether any acknowledgement has arrived at all, which is what separates
	// a sender that is still blind from one whose peer does not advertise
	ackSeen atomic.Bool
	// Whether the peer advertised that it registers a contract announced ahead
	// of its data (THROUGHPUTFIX §39.1). Written from the acknowledgement
	// worker on every delivery acknowledgement and read by the sequence
	// goroutine, so it is atomic and it retires: a peer that stops advertising
	// stops being announced to.
	contractAheadSupported atomic.Bool
	// Fixed two-phase cuts; exact-owner markers live in sendItem/detachedAck.
	// Guarded by resendQueue.stateLock; only Run consumes a cut.
	pendingEvictionSecondPhase bool
	pendingEvictionPhases      uint8
	pendingEvictionInFlight    uint8
	// laneAcks is the highest acknowledged sequence number per carrier route,
	// a fixed array scanned linearly since a snapshot has a handful of
	// routes, reset on a route generation change. It is what lets the
	// recovery path tell an endpoint drop from a queue or a stall without an
	// estimate (FLIGHTGATEFIX §26.2).
	laneAcks          [laneAckSlotCount]laneAckSlot
	laneAckGeneration uint64
	// Nil in production; counts full-flight diagnostic scans without a
	// host-dependent timing assertion.
	beforeRouteRetainedCountForTest func()
	// The reliable lane's silence, exported for the campaign (§27.1). The
	// stallOnset fields hold the reading taken at the first firing of the
	// current silence; it is committed when that silence ends and proves to
	// be the longest of the run.
	sequenceStartTime     time.Time
	lastReliableAckTime   time.Time
	stallOnsetTaken       bool
	stallOnsetInterval    time.Duration
	stallOnsetOutstanding int
	stallOnsetOffset      time.Duration
	// lastCumulativeAckTime is when the cumulative ack last advanced; an RTO
	// inside one scaled RTT of it is counted as spurious (M4).
	lastCumulativeAckTime               time.Time
	contractMultiRouteWriterDestination TransferPath
	contractMultiRouteWriterAlias       TransferPath
	removeContractMultiRouteWriterAlias func()

	contractSeqIndex uint64

	// session is the per-peer TLS session shared by every local SendSequence
	// and ReceiveSequence to the same peer/stream. Acquired from the
	// `EncryptionSessionManager` at construction; released when the sequence
	// terminates. Nil when encryption is disabled on this client.
	session *peerEncryptionSession
	// The client's capability evidence, captured at construction and told the
	// first acknowledgement and each window step (`ackSeen`,
	// `receiveWindowSetAtNanos`). Nil records nothing. Beside the other
	// pointer so it costs one word, with no alignment padding.
	peerCapabilityRecorder *PeerCapabilityRecorder
}

func NewSendSequence(
	ctx context.Context,
	client *Client,
	sendBuffer *SendBuffer,
	destinationId Id,
	intermediaryIds MultiHopId,
	companionContract bool,
	forceStream bool,
	networkPeer bool,
	encryptionRole sequenceTlsRole,
	encryptionCompanion bool,
	sendBufferSettings *SendBufferSettings) *SendSequence {
	return newSendSequenceWithLogicalLane(
		ctx,
		client,
		sendBuffer,
		destinationId,
		intermediaryIds,
		companionContract,
		forceStream,
		networkPeer,
		encryptionRole,
		encryptionCompanion,
		0,
		false,
		sendBufferSettings,
		nil,
	)
}

func newSendSequenceWithLogicalLane(
	ctx context.Context,
	client *Client,
	sendBuffer *SendBuffer,
	destinationId Id,
	intermediaryIds MultiHopId,
	companionContract bool,
	forceStream bool,
	networkPeer bool,
	encryptionRole sequenceTlsRole,
	encryptionCompanion bool,
	logicalLane uint32,
	joinsHandshake bool,
	sendBufferSettings *SendBufferSettings,
	logicalLaneResendBudget *TransferMemoryBudget,
) *SendSequence {
	cancelCtx, cancel := context.WithCancel(ctx)
	contractCtx, cancelContractCtx := context.WithCancel(cancelCtx)
	sequenceBufferSize := logicalLaneSequenceBufferSize(
		sendBufferSettings.SequenceBufferSize,
		logicalLane,
	)
	// Nonzero queues share actual accepted FIFO order while keeping the two
	// original class capacities. N=0 retains synchronous rendezvous arms.
	packs := make(chan *SendPack, 2*sequenceBufferSize)
	var protocolPacks chan *SendPack
	if sequenceBufferSize == 0 {
		protocolPacks = make(chan *SendPack)
	}
	resendQueueBudget := sendBufferSettings.ResendQueueBudget
	resendQueueMinByteCount := sendBufferSettings.ResendQueueMinByteCount
	if logicalLane != 0 {
		// the lane's own floor, which is zero unless one is configured
		resendQueueMinByteCount = max(0, sendBufferSettings.LaneFloorByteCount)
		if resendQueueBudget == nil {
			resendQueueBudget = logicalLaneResendBudget
		}
	}
	if resendQueueBudget != nil && resendQueueBudget.Parent() != nil && !sendBufferSettings.ResendQueueRetainedByteAccounting {
		// A composed budget cannot use check-then-Reserve or an uncharged
		// per-flow floor. Make parentage sufficient to select exact ownership
		// even if a future settings copier forgets the optional policy flag.
		copy := *sendBufferSettings
		copy.ResendQueueRetainedByteAccounting = true
		sendBufferSettings = &copy
	}

	rttWindow := NewRttWindow(
		client.log,
		sendBufferSettings.RttWindowSize,
		sendBufferSettings.RttWindowTimeout,
		sendBufferSettings.RttScale,
		sendBufferSettings.MinResendInterval,
		sendBufferSettings.RttMinResendInterval,
		sendBufferSettings.MaxResendInterval,
	)
	rttWindow.timeBase = client.feedbackTimeBase

	var deliveredBytes []deliveredBytesSample
	if sendBufferSettings.ReliableAdmissionBoundedByDelivery ||
		0 < sendBufferSettings.DeliverySizedWindowScale {
		// the ring is the instrument both rules read, in opposite directions:
		// one bounds admission below the queue, the other raises the queue
		// above its constant
		deliveredBytes = make([]deliveredBytesSample, deliveredBytesRingSize)
	}

	uploadRoom := &uploadLaneRoom{budget: resendQueueBudget}
	packAdmission := newCountedSendPackAdmission(sequenceBufferSize, sendBufferSettings.ResendQueueBudget)
	packScheduler := newCountedSendPackScheduler(sendBufferSettings.ResendQueueBudget)
	if packAdmission != nil {
		packAdmission.uploadRoom = uploadRoom
		packScheduler.datagramsFirst = true
	}
	seq := &SendSequence{
		sequenceStartTime:              time.Now(),
		deliveredBytes:                 deliveredBytes,
		ctx:                            cancelCtx,
		cancel:                         cancel,
		done:                           make(chan struct{}),
		client:                         client,
		sendBuffer:                     sendBuffer,
		log:                            client.log,
		destination:                    destinationId,
		intermediaryIds:                intermediaryIds,
		contractContext:                contractCtx,
		cancelContractContext:          cancelContractCtx,
		contractMetadataGeneration:     0,
		companionContract:              companionContract,
		forceStream:                    forceStream,
		logicalLane:                    logicalLane,
		networkPeer:                    networkPeer,
		encryptionRole:                 encryptionRole,
		encryptionCompanion:            encryptionCompanion,
		sequenceId:                     NewId(),
		sendBufferSettings:             sendBufferSettings,
		sendContract:                   nil,
		sendContractAcked:              false,
		sendContractMetadataGeneration: 0,
		openSendContracts:              map[Id]*sequenceContract{},
		packs:                          packs,
		protocolPacks:                  protocolPacks,
		preparedHandoffWake:            make(chan struct{}, 1),
		packAdmission:                  packAdmission,
		packScheduler:                  packScheduler,
		immediateSendLimit:             max(1, sequenceBufferSize),
		uploadRoom:                     uploadRoom,
		fifoRepair:                     fifoRepairState{maxItems: max(2, sendBufferSettings.FifoRepairMaxItems)},
		// A zero-buffer protocol handoff has one active raw owner and no
		// queued owner; a blocked lifecycle Pack cannot grow a hidden queue.
		protocolAdmission: newCountedSendPackAdmission(max(1, sequenceBufferSize), sendBufferSettings.ResendQueueBudget),
		ackWindow:         newSequenceAckWindow(),
		resendQueue:       newResendQueue(resendQueueBudget, resendQueueMinByteCount),
		// each entry's earliest end, the short bound included
		ackLifetimes: sendAckLifetimes{
			timeout:     sendBufferSettings.AckTimeout,
			warmTimeout: sendBufferSettings.WarmAckTimeout,
		},
		// Immutable before publication; legacy control leases reuse this wake.
		retainedAdmissionWake:  make(chan struct{}, 1),
		sendItems:              []*sendItem{},
		nextSequenceNumber:     0,
		flightController:       newSendFlightController(sendBufferSettings),
		idleCondition:          NewIdleCondition(),
		rttWindow:              rttWindow,
		windowPacer:            windowBurstPacer{afterWaitForTest: sendBufferSettings.afterWindowPacingWaitForTest},
		contractSeqIndex:       0,
		peerCapabilityRecorder: client.peerCapabilityRecorder,
		liveDiagnostics:        newSendLiveDiagnostics(sendBufferSettings.LiveDiagnostics),
	}
	seq.ackWindow.memoryBudget = resendQueueBudget
	if sendBufferSettings.ResendQueueRetainedByteAccounting {
		seq.resendQueue.setLifetimeBudget()
	}
	// Never encrypt control-plane traffic. A SendSequence's data source is
	// always this client (sourceId == client.ClientId()) and its destination
	// is destination.DestinationId; when `SendNoSession` holds for either
	// endpoint, no session is acquired and traffic flows in plaintext.
	if client != nil && client.encryptionSessionManager != nil &&
		!client.encryptionSessionManager.SendNoSession(destinationId) {
		// Acquire the (peer, encryptionRole) session. A client-role send
		// sequence restarts the handshake (recovery: every new client send
		// re-initiates, rebuilding a peer's lost responder session); a
		// server-role send sequence (EncryptedControl carrier / server
		// reply) never restarts, nor does one an identity proof opens.
		seq.session = client.encryptionSessionManager.acquireForLogicalLaneSend(
			destinationId,
			encryptionRole,
			encryptionCompanion,
			forceStream,
			networkPeer,
			logicalLane,
			joinsHandshake,
		)
		if seq.session == nil && client.encryptionSessionManager.settings.Mode != EncryptionModeOff {
			seq.cancel()
		}
	}
	if packAdmission != nil {
		packAdmission.handOff = seq.handOffFromUploadLine
	}
	return seq
}

// sendContractMetadata is one immutable view of the contract-acquisition
// route hint. The context is canceled when a direct hint is promoted, which
// wakes a TakeContract still waiting on the obsolete queue generation.
type sendContractMetadata struct {
	key        ContractKey
	ctx        context.Context
	generation uint64
}

// contractMetadataWithLock builds a snapshot while contractStateLock is held.
func (self *SendSequence) contractMetadataWithLock() sendContractMetadata {
	return sendContractMetadata{
		key: ContractKey{
			Destination:         DestinationId(self.destination),
			IntermediaryIds:     self.intermediaryIds,
			CompanionContract:   self.companionContract,
			ForceStream:         self.forceStream,
			NetworkPeer:         self.networkPeer,
			EncryptionRole:      self.encryptionRole,
			EncryptionCompanion: self.encryptionCompanion,
			LogicalLane:         self.logicalLane,
		},
		ctx:        self.contractContext,
		generation: self.contractMetadataGeneration,
	}
}

// contractMetadata returns one internally consistent acquisition snapshot.
func (self *SendSequence) contractMetadata() sendContractMetadata {
	self.contractStateLock.Lock()
	defer self.contractStateLock.Unlock()
	return self.contractMetadataWithLock()
}

// contractIntermediaryIds returns the current route hint for diagnostics.
func (self *SendSequence) contractIntermediaryIds() MultiHopId {
	return self.contractMetadata().key.IntermediaryIds
}

// adoptContractIntermediaryIds promotes a direct-created sequence to the first
// explicit multihop route. Empty direct packs never erase that route, and
// alternate explicit routes wait for a new sequence instead of continually
// invalidating one live sequence's contract queue.
func (self *SendSequence) adoptContractIntermediaryIds(intermediaryIds MultiHopId) {
	if intermediaryIds.Len() == 0 {
		return
	}

	var previousMetadata sendContractMetadata
	var cancelPreviousContext context.CancelFunc
	self.contractStateLock.Lock()
	if self.intermediaryIds.Len() != 0 {
		self.contractStateLock.Unlock()
		return
	}
	previousMetadata = self.contractMetadataWithLock()
	cancelPreviousContext = self.cancelContractContext
	self.intermediaryIds = intermediaryIds
	self.contractContext, self.cancelContractContext = context.WithCancel(self.ctx)
	self.contractMetadataGeneration += 1
	self.contractStateLock.Unlock()

	// Wake an acquisition blocked on the direct key before force-removing its
	// queue. Flush closes queued contracts, resets its used-id history, and
	// drains the old generation so no waiter can consume it after promotion.
	cancelPreviousContext()
	self.client.ContractManager().FlushContractQueue(previousMetadata.key, true)
}

// id reconstructs the immutable logical lookup identity. Contract path
// metadata deliberately stays off this key so all routes to one peer/lane
// share one ordered sequence.
func (self *SendSequence) id() sendSequenceId {
	return sendSequenceId{
		Destination:         self.destination,
		CompanionContract:   self.companionContract,
		ForceStream:         self.forceStream,
		EncryptionRole:      self.encryptionRole,
		EncryptionCompanion: self.encryptionCompanion,
		LogicalLane:         self.logicalLane,
	}
}

func (self *SendSequence) ResendQueueSizeAndMessageTypes() (int, ByteCount, Id, []protocol.MessageType) {
	unpackMessageTypes := func(item *sendItem) any {
		var messageTypes []protocol.MessageType
		var transferFrame protocol.TransferFrame
		err := proto.Unmarshal(item.transferFrameBytes, &transferFrame)
		if err == nil && transferFrame.Pack != nil {
			for _, frame := range transferFrame.Pack.Frames {
				messageTypes = append(messageTypes, frame.MessageType)
			}
			if len(messageTypes) == 0 && transferFrame.Pack.ContractFrame != nil {
				messageTypes = append(messageTypes, transferFrame.Pack.ContractFrame.MessageType)
			}
		}
		return messageTypes
	}
	count, byteSize, summary := self.resendQueue.QueueSizeAndSummary(unpackMessageTypes)
	var messageTypes []protocol.MessageType
	for _, summaryMessageTypes := range summary {
		messageTypes = append(messageTypes, summaryMessageTypes.([]protocol.MessageType)...)
	}
	return count, byteSize, self.sequenceId, messageTypes
}

// The one timer of a Pack call. Each wait of the call re-arms it only when
// its deadline changes, so a wait that readiness edges or admission turns wake
// again and again arms no new timer per wake. The admission waits (resend
// capacity, the admission slot, the handoff) share one deadline, the remaining
// timeout fixed at the first of them that blocks, so together they stay within
// the caller's timeout. Owned by the calling goroutine.
type sendPackWait struct {
	timer *time.Timer
	// the deadline the timer is armed for and has not delivered; zero when none
	armedDeadline time.Time
	// the admission budget: negative waits with no deadline, zero never waits
	timeout time.Duration
	// fixed at the first admission wait that blocks; zero before
	deadline time.Time
	// the call took the sequence's one ready offer (takeNextMessageOffer)
	nextMessageOffer bool
}

// Fires at deadline. The call's timer is created at its first wait and
// re-armed only for a different deadline, a Reset the timer census counts.
func (self *sendPackWait) until(deadline time.Time) <-chan time.Time {
	if self.timer == nil {
		self.timer = time.NewTimer(time.Until(deadline))
	} else if !deadline.Equal(self.armedDeadline) {
		timeout := time.Until(deadline)
		self.timer.Reset(timeout)
		censusTimerReset(TimerCensusSitePackWaitTimer, timeout)
	}
	self.armedDeadline = deadline
	return self.timer.C
}

// Records that a wait received the armed deadline, so a later wait for the
// same deadline re-arms.
func (self *sendPackWait) fired() {
	self.armedDeadline = time.Time{}
}

// The admission budget left for the next wait: the timeout until a wait has
// blocked, or when it has no deadline, then the time left to the deadline,
// never below zero.
func (self *sendPackWait) remaining() time.Duration {
	if self.timeout <= 0 || self.deadline.IsZero() {
		return self.timeout
	}
	return max(0, time.Until(self.deadline))
}

// Fires at the admission deadline, fixing it at the first call. For a
// positive timeout only.
func (self *sendPackWait) expired() <-chan time.Time {
	if self.deadline.IsZero() {
		self.deadline = time.Now().Add(self.timeout)
	}
	return self.until(self.deadline)
}

func (self *sendPackWait) stop() {
	if self.timer != nil {
		self.timer.Stop()
	}
}

// One awaitResendCapacityWithin wait with a timer of its own. Returns the
// remaining timeout.
func (self *SendSequence) awaitResendCapacity(
	sendPack *SendPack,
	timeout time.Duration,
) (bool, error, time.Duration) {
	wait := sendPackWait{timeout: timeout}
	defer wait.stop()
	admitted, err := self.awaitResendCapacityWithin(sendPack, &wait)
	return admitted, err, wait.remaining()
}

// Holds a reliable pack outside admission until the send loop reports that
// the resend queue could take it, or the call's admission budget runs out.
//
// A capacity publication gives the first blocked producer its turn at once.
// The common open case stays two atomic reads. Producers that wait pass in
// arrival order (see resendCapacityGate), so one that has just passed cannot
// pass again ahead of one that was already waiting.
func (self *SendSequence) awaitResendCapacityWithin(
	sendPack *SendPack,
	wait *sendPackWait,
) (bool, error) {
	timeout := wait.remaining()
	gate := &self.resendCapacityUnavailable
	if self.preparedPackFits(sendPack) {
		gate = &self.preparedFlightUnavailable
	}
	if gate.closed.Load() {
		return false, errors.New("send capacity source closed")
	}
	if gate.open(timeout != 0) {
		return true, nil
	}
	if timeout == 0 {
		if gate == &self.resendCapacityUnavailable && self.takeNextMessageOffer(sendPack) {
			wait.nextMessageOffer = true
			return true, nil
		}
		if self.takesPromised(sendPack) {
			return true, nil
		}
		if group, ok := sendPack.ackTarget.(*parsedPacketGroup); ok && group.isSynRetry() {
			group.noteSynRetryCapacityRefusal(self, gate)
		}
		return false, nil
	}
	waiter := gate.queue()
	if gate.closed.Load() {
		if waiter != nil {
			gate.abandon(waiter)
		}
		return false, errors.New("send capacity source closed")
	}
	if waiter != nil {
		if gate == &self.resendCapacityUnavailable {
			self.notifyRetainedAdmissionDemand()
			defer self.notifyRetainedAdmissionDemand()
		}
		var timeoutChannel <-chan time.Time
		if 0 < timeout {
			timeoutChannel = wait.expired()
		}
		for passed := false; !passed; {
			if gate.closed.Load() {
				gate.abandon(waiter)
				return false, errors.New("send capacity source closed")
			}
			select {
			case <-sendPack.Ctx.Done():
				gate.abandon(waiter)
				return false, errors.New("Done.")
			case <-self.ctx.Done():
				gate.abandon(waiter)
				return false, errors.New("Done.")
			case <-timeoutChannel:
				gate.abandon(waiter)
				return false, nil
			case <-waiter.ready:
				passed = gate.pass(waiter)
			}
		}
	}
	return true, nil
}

func (self *SendSequence) notifyRetainedAdmissionDemand() {
	select {
	case self.retainedAdmissionWake <- struct{}{}:
	default:
	}
	if hook := self.afterRetainedAdmissionDemandForTest; hook != nil {
		hook()
	}
}

// Compatibility cadence for external zero-timeout retry callers. The internal
// reliable admission gate uses capacity notifications rather than this timer.
const resendCapacityPollInterval = 2 * time.Millisecond

// One acquirePackAdmissionWithin wait with a timer of its own. Returns the
// remaining timeout.
func (self *SendSequence) acquirePackAdmission(
	sendPack *SendPack,
	timeout time.Duration,
) (bool, error, time.Duration) {
	wait := sendPackWait{timeout: timeout}
	defer wait.stop()
	acquired, err := self.acquirePackAdmissionWithin(sendPack, &wait)
	return acquired, err, wait.remaining()
}

// Spends the call's admission budget, which the channel handoff then spends
// what remains of.
//
// A sender that finds no slot waits in arrival order, and the slot a release
// frees is already this sender's when its ready channel closes. A sender that
// gives up abandons its place, passing on any slot granted meanwhile.
func (self *SendSequence) acquirePackAdmissionWithin(
	sendPack *SendPack,
	wait *sendPackWait,
) (bool, error) {
	if group, ok := sendPack.ackTarget.(*parsedPacketGroup); ok {
		if attempt := group.nativeAckRetry; attempt != nil && attempt.replay &&
			(attempt.source != self || !attempt.current()) {
			return false, nil
		}
	}
	admission := self.packAdmission
	if sendPack.NoBudget {
		admission = self.protocolAdmission
	}
	if admission == nil {
		return true, nil
	}
	timeout := wait.remaining()
	place := sendPack.place()
	admissionKey := sendPack.schedulingKey
	// On a bounded line what waits for the window has the slots of its flow. The
	// datagrams of a flow share one slot anyway, and keep their place in line when
	// the bound comes or ends.
	flowLimited := place == nil && admission.limitsFlows()
	if sendPack.NoBudget || !self.flowIsolation.Load() && !flowLimited {
		// A carrier without explicit flow isolation gets the complete legacy
		// admission capacity; only H3 reserves one slot for another flow.
		admissionKey = sendSchedulingKey{}
	}
	uploadData := sendPack.hasUploadData(admission)
	admissionKey.upload = uploadData && sendPack.takesUploadPlace(admission)
	admissionKey.datagram = sendPack.datagram()
	var acquired, closed bool
	var waiter *sendPackAdmissionWaiter
	if place != nil && timeout == 0 {
		acquired, closed = admission.tryAcquireInPlace(admissionKey, sendPack.schedulingKey, place)
		sendPack.sharesPlace = acquired && sendPack.schedulingKey.valid
	} else if !uploadData {
		acquired, closed, waiter = admission.tryAcquire(admissionKey, timeout != 0)
	} else if acquired, closed, _ = admission.tryAcquire(admissionKey, false); !acquired && !closed {
		// the same for a sender that may wait: it would hold up the calls behind it
		if sendPack.enterBeyondPlaces(admission, admissionKey) {
			return true, nil
		}
		admissionKey, acquired, closed, waiter = admission.tryAcquireAnyKind(admissionKey, sendPack.schedulingKey, sendPack.otherPlaces(admission), timeout != 0)
	}
	if waiter != nil {
		var timeoutChannel <-chan time.Time
		if 0 < timeout {
			timeoutChannel = wait.expired()
		}
		select {
		case <-waiter.ready:
			admissionKey, acquired, closed = waiter.key, waiter.granted, !waiter.granted
		case <-sendPack.Ctx.Done():
			admission.abandon(waiter)
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			admission.abandon(waiter)
			return false, errors.New("Done.")
		case <-timeoutChannel:
			admission.abandon(waiter)
			return false, nil
		}
	}
	if closed {
		return false, errors.New("Done.")
	}
	if !acquired && !uploadData && self.packAdmission != nil && sendPack.enterBeyondPlaces(admission, admissionKey) {
		return true, nil
	}
	if !acquired {
		if sendPack.NoBudget && timeout == 0 {
			if group, ok := sendPack.ackTarget.(*parsedPacketGroup); ok {
				if group.isSynRetry() {
					group.noteSynRetryCapacityRefusal(self, admission.protocolReadinessGate())
				} else if group.synRetry != nil && group.synRetry.openingSerial != 0 {
					group.noteNativeSynOpeningRefusal(self, admission.protocolReadinessGate())
				}
				if group.nativeAckRetry != nil || group.nativeAckRetrySerial != 0 {
					group.noteNativeAckCapacityRefusal(self, admission.protocolReadinessGate())
				}
			}
		}
		return false, nil
	}
	sendPack.admission = admission
	sendPack.admissionKey = admissionKey
	return true, nil
}

// success, error
func (self *SendSequence) Pack(sendPack *SendPack, timeout time.Duration) (bool, error) {
	if sendPack.DeliverImmediately {
		sendPack.Ack = true
	}
	sendPack.tcpOrderBarrier = sendPack.hasTcpOrderBarrier()
	sendPack.pureTcpAck = sendPack.Ack && sendPack.NoBudget && sendPack.DeliverImmediately &&
		!sendPack.tcpOrderBarrier && immediateIpAckFrames(sendPack.frameList())
	self.packMutex.RLock()
	defer self.packMutex.RUnlock()
	sendPack.admissionFailure = sendAdmissionUnknown

	select {
	case <-sendPack.Ctx.Done():
		return false, errors.New("Done.")
	case <-self.ctx.Done():
		return false, errors.New("Done.")
	default:
	}

	if !self.idleCondition.UpdateOpen() {
		return false, errors.New("Done.")
	}
	defer self.idleCondition.UpdateClose()

	// every wait of this call shares one timer
	var wait sendPackWait
	defer wait.stop()

	// A handshake/control pack can create this logical sequence before the
	// application supplies its explicit multihop route. Promote the shared
	// sequence before enqueueing so every subsequent contract request uses the
	// routable metadata; a direct pack is deliberately a no-op here.
	self.adoptContractIntermediaryIds(sendPack.IntermediaryIds)
	// Fail-closed entry gate (EncryptionModeRequired): an application pack does
	// not enter the sequence until the per-peer cipher is established. The gate
	// must run here — before a sequence number is assigned — because the
	// client-role handshake rides this same sequence
	// (`SendBuffer.SendEncryptedControl`): holding or dropping an
	// already-sequenced plaintext frame leaves a gap in the strictly-ordered
	// receive side, and the ClientHello queued behind the gap is never
	// delivered (the optimistic receive path deliberately skips initial
	// ClientHellos), deadlocking the very handshake that would clear the gate.
	// At entry, handshake controls (ForceUnwrapped) pass freely and claim the
	// first sequence numbers; application data waits within the caller's
	// timeout budget and is refused — unsent, never plaintext — if
	// establishment outlasts the budget. Holding the idle condition open while
	// waiting keeps the sequence (and the session it references) alive through
	// the establishment it is waiting on.
	if !sendPack.ForceUnwrapped && self.session != nil && self.session.RequireEncryption() {
		if self.sendBufferSettings.beforeRequiredEncryptionWaitForTest != nil {
			self.sendBufferSettings.beforeRequiredEncryptionWaitForTest(self.id())
		}
		enterTime := time.Now()
		blockedNotified := false
		var nextUnpacedRetry time.Time
		for {
			select {
			case <-sendPack.Ctx.Done():
				return false, errors.New("Done.")
			case <-self.ctx.Done():
				return false, errors.New("Done.")
			case <-self.session.ctx.Done():
				return false, errors.New("Done.")
			default:
			}
			cipher, changed, retryNeeded, retryAt := self.session.requiredCipherState()
			if cipher != nil {
				break
			}
			now := time.Now()
			if timeout == 0 {
				// non-blocking contract: refuse rather than wait. The typed
				// error lets callers distinguish "encryption not established"
				// from transport backpressure (`false, nil`).
				self.session.NotifyRequiredSendBlocked(
					"application send refused: session not established",
				)
				return false, ErrEncryptionRequiredNotEstablished
			}
			if 0 < timeout && !now.Before(enterTime.Add(timeout)) {
				self.session.NotifyRequiredSendBlocked(fmt.Sprintf(
					"application send refused: session not established within %s",
					timeout,
				))
				return false, ErrEncryptionRequiredNotEstablished
			}
			// A wait that outlives the establishment bound is surfaced even
			// though the caller keeps waiting (e.g. an infinite-timeout Send):
			// past TlsTimeout the establishment attempts are failing and
			// retrying on cooldowns, which an operator watching events should
			// see without waiting for the caller to give up.
			tlsTimeout := self.session.TlsTimeoutSetting()
			if !blockedNotified && 0 < tlsTimeout && !now.Before(enterTime.Add(tlsTimeout)) {
				blockedNotified = true
				self.session.NotifyRequiredSendBlocked(fmt.Sprintf(
					"application send waiting past establishment bound %s",
					tlsTimeout,
				))
			}
			// A waiting send must also drive re-establishment: the parked Pack
			// holds the idle condition open, so the sequence never idles out
			// and `AcquireForSend` (the only other restart trigger) never runs
			// again. Without this nudge a failed first epoch would leave the
			// send parked forever with nothing retrying the handshake. The
			// restart is internally guarded — a no-op while an establishment
			// is in flight or the initial-retry cooldown holds — and only the
			// client role may initiate (the server role follows the peer's
			// ClientHello).
			retryNeeded = retryNeeded && self.encryptionRole == sequenceTlsRoleClient
			if retryNeeded {
				if retryAt.IsZero() {
					// With explicit retry backoff disabled, keep the old poll's
					// anti-spin floor between failed attempts, never before a
					// readiness edge or the first establishment attempt.
					retryAt = nextUnpacedRetry
				}
				if !now.Before(retryAt) {
					nextUnpacedRetry = now.Add(self.session.RequiredCipherPollInterval())
					self.session.restartHandshake()
					continue
				}
			}
			// Timers represent real deadlines only. The cipher/history edge
			// wakes immediately even when every such deadline is far away.
			var deadline time.Time
			if 0 < timeout {
				deadline = enterTime.Add(timeout)
			}
			if !blockedNotified && 0 < tlsTimeout {
				if reportAt := enterTime.Add(tlsTimeout); deadline.IsZero() || reportAt.Before(deadline) {
					deadline = reportAt
				}
			}
			if retryNeeded && (deadline.IsZero() || retryAt.Before(deadline)) {
				deadline = retryAt
			}
			var deadlineReached <-chan time.Time
			if !deadline.IsZero() {
				deadlineReached = wait.until(deadline)
			}
			select {
			case <-sendPack.Ctx.Done():
				return false, errors.New("Done.")
			case <-self.ctx.Done():
				return false, errors.New("Done.")
			case <-self.session.ctx.Done():
				return false, errors.New("Done.")
			case <-changed:
			case <-deadlineReached:
				wait.fired()
			}
		}
		if 0 < timeout {
			// spend the remaining budget on the enqueue; a fully consumed
			// budget degrades to the non-blocking fast path below
			timeout = max(time.Duration(0), timeout-time.Since(enterTime))
		}
	} else if !sendPack.ForceUnwrapped && self.session != nil && self.session.establishHoldPending() {
		// Opportunistic establish hold
		// (`EncryptionSettings.OpportunisticEstablishHold`): the gate above,
		// at the same place for the same reason, with the opposite ending. An
		// application pack waits for the session's first cipher and is sealed
		// if it comes in time. At the hold's deadline, or as soon as an
		// establishment attempt fails, the pack falls through to the plaintext
		// Opportunistic sends; it is never refused for want of a cipher. The
		// deadline runs from the session's first establishment attempt, not
		// from this pack, so a peer that never answers costs one hold per
		// session. A zero budget does not wait, and a budget that ends inside
		// the hold returns not-sent with no error, as backpressure does, so
		// the caller retries rather than gives up on the peer.
		if self.sendBufferSettings.beforeEstablishHoldWaitForTest != nil {
			self.sendBufferSettings.beforeEstablishHoldWaitForTest(self.id())
		}
		enterTime := time.Now()
		for {
			select {
			case <-sendPack.Ctx.Done():
				return false, errors.New("Done.")
			case <-self.ctx.Done():
				return false, errors.New("Done.")
			case <-self.session.ctx.Done():
				return false, errors.New("Done.")
			default:
			}
			now := time.Now()
			holding, changed, deadline := self.session.establishHoldState(now)
			if !holding {
				break
			}
			if timeout == 0 {
				return false, nil
			}
			if 0 < timeout {
				budgetEnd := enterTime.Add(timeout)
				if !now.Before(budgetEnd) {
					return false, nil
				}
				if budgetEnd.Before(deadline) {
					deadline = budgetEnd
				}
			}
			select {
			case <-sendPack.Ctx.Done():
				return false, errors.New("Done.")
			case <-self.ctx.Done():
				return false, errors.New("Done.")
			case <-self.session.ctx.Done():
				return false, errors.New("Done.")
			case <-changed:
			case <-wait.until(deadline):
				wait.fired()
			}
		}
		if 0 < timeout {
			timeout = max(time.Duration(0), timeout-time.Since(enterTime))
		}
	}

	// The boundary is the write, not the queue.
	//
	// Admission bounds the population of packs held but not yet written, and
	// every pack there occupies a buffer and a place ahead of the write
	// whether or not it will ever be acknowledged. So a no-acknowledgement
	// pack does need what admission protects — bounded memory for unwritten
	// frames, bounded latency ahead of the write, per-flow fairness — and
	// exempting it here would let an offered rate above the written rate grow
	// the scheduler without bound, which is the unreliable source case with
	// the drop moved from a counter into the heap. The capacity bypass in the
	// send loop is right after the write and would be wrong before it.
	//
	// The defect was the composition. Slots were held by reliable packs
	// waiting for resend capacity, which cannot progress, while
	// no-acknowledgement packs that could progress were refused behind them:
	// measured at twenty offered, zero written, twenty refused, against twenty
	// of twenty at 740 microseconds with an empty queue.
	//
	// So one bound keeps one meaning. A reliable pack acquires its slot only
	// when it could also enter the resend queue, which moves the capacity wait
	// out in front of admission, to the caller and its timeout, where refusals
	// are already counted and where socket items already wait today.
	// THROUGHPUTFIX §38.12's first stage, for a no-acknowledgement pack: one
	// immediate, non-blocking try at the writer against the loop's published
	// snapshot, before admission. Written, it never queues. Not written, it
	// goes to the queue with the caller's whole timeout: the try consumed
	// none of it, which is the point of the three cases —
	//
	//   - a timeout above zero admits with what remains, and if nothing
	//     remains (the deadline recorded at entry has passed) still tries
	//     admission at zero rather than not at all;
	//   - a timeout of zero writes at zero and admits at zero;
	//   - a negative timeout writes at zero and admits with the negative
	//     timeout, waiting on the queue rather than on a write.
	if !sendPack.Ack {
		var snapshot *noAckFastPathSnapshot
		if place := sendPack.place(); place == nil || !place.behind {
			snapshot = self.readNoAckFastPath(sendPack)
		}
		attempted := snapshot != nil
		written := attempted && self.writeNoAckFastPath(snapshot, sendPack)
		if !written && 0 < timeout && !sendPack.deadline.IsZero() &&
			!time.Now().Before(sendPack.deadline) {
			timeout = 0
		}
		if self.sendBuffer != nil && self.sendBuffer.afterNoAckFastPathForTest != nil {
			self.sendBuffer.afterNoAckFastPathForTest(self.id(), attempted, written, timeout)
		}
		if written {
			return true, nil
		}
	}
	wait.timeout = timeout
	if sendPack.Ack {
		if group, ok := sendPack.ackTarget.(*parsedPacketGroup); ok && group.isSynRetry() {
			group.prepareSynRetryReadinessCapacity(self)
		}
	}
	if sendPack.Ack && !sendPack.NoBudget {
		admitted, err := self.awaitResendCapacityWithin(sendPack, &wait)
		if err != nil || !admitted {
			if err == nil {
				sendPack.admissionFailure = sendAdmissionResendCapacity
			}
			return false, err
		}
	}
	queued := false
	defer func() {
		if !queued {
			sendPack.releaseAdmission()
		}
		if wait.nextMessageOffer {
			self.endNextMessageOffer()
		}
	}()
	admitted, err := self.acquirePackAdmissionWithin(sendPack, &wait)
	if err != nil || !admitted {
		if err == nil {
			sendPack.admissionFailure = sendAdmissionPack
		}
		return false, err
	}
	sendPack.countQueued()
	groupAdmissionTarget, _ := sendPack.ackTarget.(sendGroupAdmissionTarget)
	sendPack.ackRecord().preparedHandoff().bindSequence(self.preparedHandoffWake)
	if sendPack.ackRecord().retainPastAckTimeout() && !self.protectRetainedAdmission() {
		return false, errors.New("Done.")
	}

	if waits, closed := self.waitInUploadLine(sendPack); closed {
		return false, errors.New("Done.")
	} else if waits {
		queued = true
		self.groupAdmitted(groupAdmissionTarget)
		return true, nil
	}
	if self.handOffTunnelPack(sendPack) {
		queued = true
		self.groupAdmitted(groupAdmissionTarget)
		return true, nil
	}
	handoff := self.packs
	if sendPack.NoBudget && self.protocolPacks != nil {
		handoff = self.protocolPacks
	}
	// fast path without arming a timer
	select {
	case handoff <- sendPack:
		queued = true
		self.groupAdmitted(groupAdmissionTarget)
		return true, nil
	default:
	}
	if self.uploadRoom != nil && 0 < cap(handoff) {
		// The channel has room for this lane's slots and for the protocol's. The
		// slots that uploads have beside them come on top (sendPackAdmission), so a
		// Pack of any kind may find it full, and has its slot.
		self.waitBesideChannel(sendPack)
		queued = true
		self.groupAdmitted(groupAdmissionTarget)
		return true, nil
	}

	// Only a lane without a queue gets here: its loop takes each Pack from the sender,
	// which waits for what remains of the admission budget.
	if remaining := wait.remaining(); remaining < 0 {
		select {
		case <-sendPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case handoff <- sendPack:
			queued = true
			self.groupAdmitted(groupAdmissionTarget)
			return true, nil
		}
	} else if remaining == 0 {
		select {
		case <-sendPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case handoff <- sendPack:
			queued = true
			self.groupAdmitted(groupAdmissionTarget)
			return true, nil
		default:
			sendPack.admissionFailure = sendAdmissionHandoff
			return false, nil
		}
	} else {
		select {
		case <-sendPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case handoff <- sendPack:
			queued = true
			self.groupAdmitted(groupAdmissionTarget)
			return true, nil
		case <-wait.expired():
			sendPack.admissionFailure = sendAdmissionHandoff
			return false, nil
		}
	}
}

type receiveAckMessage struct {
	// Local arrival time survives both the compact handoff and coalescing;
	// pacing waits in the send loop are not part of network service.
	receivedAtNanos                  int64
	messageId                        Id
	sequenceId                       Id
	missingContractId                Id
	tag                              sequenceTag
	logicalLaneVersion               uint32
	selective                        bool
	contractMissing                  bool
	compactContractRecoverySupported bool
	// the receiver registers a contract announced ahead of its data
	// (THROUGHPUTFIX §39.1); absent is the legacy peer
	contractAheadSupported     bool
	deliveredImmediately       bool
	connectedRaceReset         uint32
	immediateSequenceNumber    uint64
	immediateSequenceNumberSet bool
	// what the receiver said it can still hold out of order; unset is a
	// legacy peer, and zero is a receiver that is currently full. A receive
	// hold is never near four gibibytes, so this is the narrow type and packs
	// against the tail rather than adding a word of its own.
	receiveWindowSet         bool
	ackCompressTimeoutSet    bool
	receiverAckDelaySet      bool
	receiveWindowByteCount   uint32
	ackCompressTimeoutMicros uint32
	receiverAckDelayMicros   uint32
	// Optional feedback shares the existing pointer so ordinary ACKs keep
	// the same comparable, fixed-width handoff and allocate no extra owner.
	details *ackFeedbackDetails
	// All that the receiver has, in a grouped acknowledgement. It is the reader's, and good
	// until the handoff returns.
	held *protocol.HeldMessages
}

type ackFeedbackDetails struct {
	// The items a receiver removed from its hold after acknowledging them.
	sequenceNumbers                []uint64
	connectedRaceResetPredecessors *nativeConnectedRaceResetPredecessors
	queuedOpeningCancellation      *queuedOpeningCancellation
}

type receiveAckHandoffResult uint8

const (
	receiveAckHandoffAccepted receiveAckHandoffResult = iota
	receiveAckHandoffAcceptedAfterWait
	receiveAckHandoffQueueFull
	receiveAckHandoffQueueWaitTimeout
	receiveAckHandoffSequenceMissing
	receiveAckHandoffSequenceClosed
)

func receiveAckMessageFromProtocol(ack *protocol.Ack) (receiveAckMessage, error) {
	if ack == nil {
		return receiveAckMessage{}, errors.New("Missing ACK.")
	}
	messageId, err := IdFromBytes(ack.MessageId)
	if err != nil {
		return receiveAckMessage{}, err
	}
	sequenceId, err := IdFromBytes(ack.SequenceId)
	if err != nil {
		return receiveAckMessage{}, err
	}
	receiveAck := receiveAckMessage{
		messageId:                        messageId,
		sequenceId:                       sequenceId,
		tag:                              sequenceTagFromProtocol(ack.Tag),
		logicalLaneVersion:               ack.LogicalLaneVersion,
		selective:                        ack.Selective,
		compactContractRecoverySupported: ack.CompactContractRecovery,
		contractAheadSupported:           ack.ContractAhead,
		deliveredImmediately:             ack.DeliveredImmediately,
		connectedRaceReset:               ack.ConnectedRaceReset,
	}
	if ack.ImmediateSequenceNumber != nil {
		receiveAck.immediateSequenceNumber = *ack.ImmediateSequenceNumber
		receiveAck.immediateSequenceNumberSet = true
	}
	if ack.DeliveredImmediately && (!ack.Selective || ack.ImmediateSequenceNumber == nil || len(ack.MissingContractId) != 0) {
		return receiveAckMessage{}, errors.New("Invalid immediate delivery receipt")
	}
	if ack.ReceiveWindowByteCount != nil {
		receiveAck.receiveWindowByteCount = uint32(min(*ack.ReceiveWindowByteCount, math.MaxUint32))
		receiveAck.receiveWindowSet = true
	}
	if ack.AckCompressTimeoutMicros != nil {
		receiveAck.ackCompressTimeoutMicros = *ack.AckCompressTimeoutMicros
		receiveAck.ackCompressTimeoutSet = true
	}
	if ack.ReceiverAckDelayMicros != nil {
		receiveAck.receiverAckDelayMicros = *ack.ReceiverAckDelayMicros
		receiveAck.receiverAckDelaySet = true
	}
	if 0 < len(ack.MissingContractId) {
		receiveAck.missingContractId, err = IdFromBytes(ack.MissingContractId)
		if err != nil {
			return receiveAckMessage{}, err
		}
		receiveAck.contractMissing = true
	}
	var predecessors *nativeConnectedRaceResetPredecessors
	var queuedCancellation *queuedOpeningCancellation
	if !receiveAck.selective && !receiveAck.contractMissing && !receiveAck.deliveredImmediately && !receiveAck.immediateSequenceNumberSet {
		predecessors = nativeConnectedRaceResetPredecessorsFromWire(ack.ConnectedRaceReset, ack.ConnectedRaceResetPredecessors)
		queuedCancellation = queuedOpeningCancellationFromProtocol(ack.QueuedOpeningCancellation)
	}
	if !validHeldRanges(ack.Held.GetRanges()) {
		return receiveAckMessage{}, errors.New("Invalid held ranges")
	}
	receiveAck.held = ack.Held
	if len(ack.EvictedSequenceNumbers) != 0 || predecessors != nil || queuedCancellation != nil {
		receiveAck.details = &ackFeedbackDetails{
			sequenceNumbers:                ack.EvictedSequenceNumbers,
			connectedRaceResetPredecessors: predecessors,
			queuedOpeningCancellation:      queuedCancellation,
		}
	}
	return receiveAck, nil
}

func (self *SendSequence) Ack(ack *protocol.Ack, timeout time.Duration) (bool, error) {
	receiveAck, err := receiveAckMessageFromProtocol(ack)
	if err != nil {
		return false, err
	}
	return self.ackMessage(receiveAck, timeout)
}

func (self *SendSequence) ackMessage(
	ack receiveAckMessage,
	timeout time.Duration,
) (bool, error) {
	result, err := self.ackMessageDetailed(ack, timeout)
	return result == receiveAckHandoffAccepted ||
		result == receiveAckHandoffAcceptedAfterWait, err
}

func (self *SendSequence) ackMessageDetailed(
	ack receiveAckMessage,
	timeout time.Duration,
	forwarding ...streamForwardingAckIngress,
) (receiveAckHandoffResult, error) {
	ack.receivedAtNanos = self.client.feedbackArrivalNanos(time.Now())
	if timeout == 0 {
		if !self.ackMutex.TryLock() {
			select {
			case <-self.ctx.Done():
				return receiveAckHandoffSequenceClosed, errors.New("Done.")
			default:
				return receiveAckHandoffQueueFull, nil
			}
		}
	} else {
		self.ackMutex.Lock()
	}
	defer self.ackMutex.Unlock()

	if self.sequenceId != ack.sequenceId {
		// ack is for a different send sequence that no longer exists
		return receiveAckHandoffSequenceMissing, nil
	}

	select {
	case <-self.ctx.Done():
		return receiveAckHandoffSequenceClosed, errors.New("Done.")
	default:
	}

	// Accepted feedback must be visible to both lifetime checks, including
	// when an ACK worker is descheduled after dequeue. Publish exactly once;
	// retaining a second channel copy would duplicate RTT/service accounting.
	if self.ackWindow != nil && self.resendQueue != nil {
		self.coalesceAcceptedAck(ack, forwarding...)
		return receiveAckHandoffAccepted, nil
	}

	// Directly constructed legacy sequences retain their channel-only handoff.
	// Production sequences always have constructor-published ACK state above.
	select {
	case self.acks <- ack:
		return receiveAckHandoffAccepted, nil
	default:
	}

	if timeout < 0 {
		select {
		case <-self.ctx.Done():
			return receiveAckHandoffSequenceClosed, errors.New("Done.")
		case self.acks <- ack:
			return receiveAckHandoffAcceptedAfterWait, nil
		}
	} else if timeout == 0 {
		select {
		case <-self.ctx.Done():
			return receiveAckHandoffSequenceClosed, errors.New("Done.")
		case self.acks <- ack:
			return receiveAckHandoffAccepted, nil
		default:
			return receiveAckHandoffQueueFull, nil
		}
	} else {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-self.ctx.Done():
			return receiveAckHandoffSequenceClosed, errors.New("Done.")
		case self.acks <- ack:
			return receiveAckHandoffAcceptedAfterWait, nil
		case <-timer.C:
			return receiveAckHandoffQueueWaitTimeout, nil
		}
	}
}

// Contain a processing panic to this sequence, as the compatibility ACK worker
// does. The existing admission lock joins this publisher during teardown.
func (self *SendSequence) coalesceAcceptedAck(ack receiveAckMessage, forwarding ...streamForwardingAckIngress) {
	HandleError(func() {
		completed := false
		defer func() {
			if !completed {
				if self.ctx.Err() == nil {
					self.ackWorkerExited.Store(true)
				}
				self.cancel()
			}
		}()
		self.coalesceReceivedAck(self.ackWindow, ack, forwarding...)
		completed = true
	})
}

// THROUGHPUTFIX §39.1's capability gate, read from delivery acknowledgements
// only.
//
// A delivery acknowledgement is the one message that says what the receiver
// did with a Pack, so it is the evidence the design asks for: a sender
// announces a contract ahead only after a delivery Ack has carried the
// capability. It is stored rather than latched, so a peer that stops
// advertising — a receiver that restarted into an older build, or a route that
// now ends somewhere else — retires the ahead path on its next delivery
// acknowledgement and gets today's promotion instead. Selective
// acknowledgements are not evidence of anything here and are ignored, which
// also keeps a selective ack from flapping the capability off between two
// deliveries that both carry it.
func (self *SendSequence) observeContractAheadCapability(ack receiveAckMessage) {
	if ack.selective {
		return
	}
	self.contractAheadSupported.Store(ack.contractAheadSupported)
}

// Validate retained identity and publish one ACK. Shared queues/windows own
// their short critical sections; retained-item mutation stays with Run.
func (self *SendSequence) coalesceReceivedAck(
	ackWindow *sequenceAckWindow,
	ack receiveAckMessage,
	forwarding ...streamForwardingAckIngress,
) {
	var progressObserver func(TransferProgressEvent)
	var progress TransferProgressEvent
	if ackLineageTraceEnabled && self.sendBufferSettings != nil {
		progressObserver = self.sendBufferSettings.ProgressObserver
	}
	if ackLineageTraceEnabled && progressObserver != nil {
		progress = beginTransferProgress(progressObserver, TransferProgressEvent{
			Stage: "ack_coalesce_begin", ClientId: self.client.ClientId(), PeerId: self.destination,
			SequenceId: self.sequenceId, MessageId: ack.messageId, Selective: ack.selective,
		}, nil)
	}
	self.observeContractAheadCapability(ack)
	newest, follows := ackWindow.newestHeld(ack)
	sequenceNumber, ok := self.retainedAckSequenceNumber(ack.messageId)
	if !ok {
		sequenceNumber, ok = self.resolveImmediateAckSequenceNumber(ack)
	}
	if ack.grouped() && ack.selective {
		// there is no head yet, and what is held is in the group
		ok = false
	}
	if !ok && !newest {
		self.acceptStreamForwardingAck(ack, sequenceNumber, false, forwarding)
		self.publishEvictionFeedback(ackWindow, ack)
		if ackLineageTraceEnabled && progressObserver != nil {
			progress.Outcome = "message_not_retained"
			endTransferProgress(progressObserver, progress, "ack_coalesce_end", false, nil)
		}
		return
	}
	if ok && ack.immediateSequenceNumberSet && ack.immediateSequenceNumber != sequenceNumber {
		return
	}
	self.acceptStreamForwardingAck(ack, sequenceNumber, ok, forwarding)
	if ackLineageTraceEnabled && progressObserver != nil {
		progress.SequenceNumber = sequenceNumber
	}
	if self.sendBuffer != nil {
		self.sendBuffer.observeLogicalLaneVersion(
			self,
			ack.logicalLaneVersion,
		)
	}
	self.observeReceiveWindowAdvertisement(ack)
	self.peer.observe(self.client, ack, time.Now())
	if ack.compactContractRecoverySupported && self.client != nil {
		self.client.compactRecoveryAckCount.Add(1)
	}
	if ack.contractMissing {
		ackWindow.UpdateContractMissing(self.sequenceAckOf(ack, sequenceNumber, ack.receiverAckDelaySet))
		self.publishEvictionFeedback(ackWindow, ack)
		if ackLineageTraceEnabled && progressObserver != nil {
			progress.Outcome = "contract_request"
			endTransferProgress(progressObserver, progress, "ack_coalesce_end", true, nil)
		}
		return
	}
	if ok {
		one, receiverTiming := ack.of(ack.messageId, sequenceNumber, ack.selective, sequenceTag{})
		self.acceptDeliveryAck(ackWindow, one, sequenceNumber, receiverTiming)
	}
	if newest {
		self.acceptHeld(ackWindow, ack, follows)
		self.observeEvictions(ack, ackWindow)
		ackWindow.Wake()
	} else {
		self.publishEvictionFeedback(ackWindow, ack)
	}
	if ackLineageTraceEnabled && progressObserver != nil {
		progress.Outcome = "cumulative"
		if ack.selective {
			progress.Outcome = "selective"
		}
		endTransferProgress(progressObserver, progress, "ack_coalesce_end", true, nil)
	}
	if self.sendBuffer != nil && self.sendBuffer.afterAckCoalescedForTest != nil {
		self.sendBuffer.afterAckCoalescedForTest(self.id(), sequenceNumber)
	}
}

func (self *SendSequence) sequenceAckOf(ack receiveAckMessage, sequenceNumber uint64, receiverTiming bool) sequenceAck {
	sequenceAck := sequenceAck{
		receivedAtNanos:                  ack.receivedAtNanos,
		messageId:                        ack.messageId,
		sequenceNumber:                   sequenceNumber,
		selective:                        ack.selective,
		deliveredImmediately:             ack.deliveredImmediately,
		immediateSequenceNumber:          ack.immediateSequenceNumber,
		immediateSequenceNumberSet:       ack.immediateSequenceNumberSet,
		tag:                              ack.tag,
		compactContractRecoverySupported: ack.compactContractRecoverySupported,
		receiverTiming:                   receiverTiming,
		connectedRaceReset:               ack.connectedRaceReset,
	}
	if ack.details != nil {
		sequenceAck.connectedRaceResetPredecessors = ack.details.connectedRaceResetPredecessors
		sequenceAck.setQueuedOpeningCancellation(ack.details.queuedOpeningCancellation)
	}
	if ack.contractMissing {
		sequenceAck.contractMissing = true
		sequenceAck.missingContractId = ack.missingContractId
	}
	return sequenceAck
}

// Publishes the delivery of one message kept here, or with a cumulative ack of all
// through it. receiverTiming: the ack must not be taken as a round trip of its own.
func (self *SendSequence) acceptDeliveryAck(ackWindow *sequenceAckWindow, ack receiveAckMessage, sequenceNumber uint64, receiverTiming bool) {
	timing := self.observeReceiverAckRtt(ack)
	if service := self.windowPacer.service; service != nil {
		at := self.client.feedbackTime(time.Now())
		if ack.receivedAtNanos != 0 {
			at = time.Unix(0, ack.receivedAtNanos)
		}
		service.acknowledgeWrite(self.sequenceId, ack.messageId, sequenceNumber, ack.selective, self.ackCompressionResidence(), at)
		self.observeReceiverHold(ack, at)
		self.publishAckServiceCreditWithTiming(ack.messageId, ack.selective, at, timing)
	}
	ackWindow.Update(self.sequenceAckOf(ack, sequenceNumber, receiverTiming))
}

// processLogicalGroupChunk materializes at most one transport-safe wire Pack.
// Returning one chunk per Run iteration preserves resend-budget backpressure;
// the retained SendPack cursor remains the sole owner of every later frame.
// Serialization takes a chunk at its call, so the cursor passes the chunk
// first: a write that unwinds leaves the Pack only the frames after it.
func (self *SendSequence) processLogicalGroupChunk(
	sendPack *SendPack,
	withoutAckPromotion bool,
	flightPolicy transferFlightPolicySnapshot,
) (complete bool, success bool, deferForRecoveryAdmission bool) {
	if group, ok := sendPack.ackTarget.(*parsedPacketGroup); ok {
		if !group.nativeSynOpeningCurrent() {
			sendPack.disposeUnsentGroup(newUnwrittenSendPackError(errNativeSynOpeningSuperseded))
			return true, true, false
		}
		if group.loserReset != nil && group.loserReset.withdraw() {
			sendPack.disposeUnsentGroup(newUnwrittenSendPackError(errLoserResetOver))
			return true, true, false
		}
		if attempt := group.nativeAckRetry; attempt != nil && attempt.replay {
			if err := attempt.replayDisposition(self); err != nil {
				sendPack.disposeUnsentGroup(err)
				return true, true, false
			}
		}
	}
	// A new sequence has no writer when the scheduler takes its first Pack, so
	// the loop's initial policy snapshot is necessarily conservative. Open only
	// at the point where a logical group is actually ready to send, then refresh
	// the chunk policy. This puts H1 grouping on the first response burst without
	// allocating a selector for singleton sequences still blocked on admission.
	if self.contractMultiRouteWriter == nil && self.sendBuffer != nil {
		self.openContractMultiRouteWriter()
		flightPolicy = self.transferFlightPolicy()
	}
	self.pinLogicalGroupChunkLimits(sendPack, flightPolicy)
	maxFrames, maxMessageByteCount := sendPack.groupChunkLimits()
	start := sendPack.groupFrameIndex
	end := nextSendGroupChunkEndWithLimits(
		sendPack.Frames,
		start,
		maxFrames,
		maxMessageByteCount,
	)
	frames := sendPack.Frames[start:end]
	messageByteCount := MessageByteCount(frames)
	contractUpdated := false
	var contractErr error
	if withoutAckPromotion {
		contractUpdated, deferForRecoveryAdmission, contractErr =
			self.updateContractWithoutAckPromotionOutcome(messageByteCount)
	} else if !sendPack.Ack {
		// a no-acknowledgement group advances the contract itself and is
		// never promoted to (FILLFRACTION.md)
		heldAtContract := false
		contractUpdated, heldAtContract, contractErr =
			self.updateContractNoAckAdvanceOutcome(messageByteCount)
		if heldAtContract {
			self.markNoAckContractHeld(sendPack)
			deferForRecoveryAdmission = true
		}
	} else {
		contractUpdated, contractErr = self.updateContractOutcome(messageByteCount)
	}
	if deferForRecoveryAdmission {
		return false, true, true
	}
	if !contractUpdated {
		err := self.classifyContractCreationFailure(contractErr)
		// Only the original, wholly unmaterialized group has this proof.
		// Earlier successful chunks disappear from a joined error result.
		if sendPack.groupFrameIndex == 0 && sendPack.groupCompletion == nil {
			err = newUnwrittenSendPackError(err)
		}
		sequenceContinues := errors.Is(contractErr, errSendPackH1Envelope)
		if !sequenceContinues {
			self.endAfterContractFailure()
		}
		sendPack.disposeUnsentGroup(err)
		return true, sequenceContinues, false
	}
	// Contract acquisition can wait through a carrier replacement. Only the
	// current published ceiling may bound this still-unwritten chunk.
	envelopePolicy := self.transferFlightPolicy()
	// Repartition only the unwritten remainder before creating its next child.
	// Newly compacted feedback narrows when a replacement selects a lower frame or
	// byte limit; shrinkGroupLimits adjusts the live completion owner first.
	// Initially unknown-H1 partitions keep their policy.
	settings := self.chunkSettings()
	currentFrames, currentBytes := settings.logicalGroupLimits(envelopePolicy, sendPack.pureTcpAck)
	if (sendPack.groupPureTcpAckPolicy || sendPack.groupH1Known && !settings.knownH1Enabled(envelopePolicy)) &&
		(currentFrames < maxFrames || currentBytes < maxMessageByteCount) {
		sendPack.shrinkGroupLimits(min(maxFrames, currentFrames), min(maxMessageByteCount, currentBytes))
		maxFrames, maxMessageByteCount = sendPack.groupChunkLimits()
		end = nextSendGroupChunkEndWithLimits(sendPack.Frames, start, maxFrames, maxMessageByteCount)
		frames = sendPack.Frames[start:end]
		boundedMessageByteCount := MessageByteCount(frames)
		self.reduceUnwrittenContractDebit(messageByteCount, boundedMessageByteCount)
		messageByteCount = boundedMessageByteCount
	}
	if envelopePolicy.h1Only && envelopePolicy.h1MaxMessageByteCount > 0 {
		boundedEnd, envelopeErr := self.boundH1LogicalGroup(sendPack, envelopePolicy.h1MaxMessageByteCount)
		if envelopeErr != nil {
			self.rollbackUnwrittenContractDebit(messageByteCount)
			var err error = errSendPackH1Envelope
			if start == 0 && sendPack.groupCompletion == nil {
				err = newUnwrittenSendPackError(err)
			}
			sendPack.disposeUnsentGroup(err)
			return true, true, false
		}
		end = boundedEnd
		frames = sendPack.Frames[start:end]
		maxFrames, maxMessageByteCount = sendPack.groupChunkLimits()
		boundedMessageByteCount := MessageByteCount(frames)
		self.reduceUnwrittenContractDebit(messageByteCount, boundedMessageByteCount)
		messageByteCount = boundedMessageByteCount
	}
	var acks sendAckSet
	acks.add(sendPack.ackRecord())
	disposition := sendPack.dispositionRange(start, end)
	item, effectiveAck, groupMemoryBytes, prepareErr := self.prepareSendItem(
		frames, acks, sendPack.Ack, nil, disposition, true,
	)
	if item != nil {
		item.lineFlow = self.currentLineFlow
	}
	if prepareErr != nil {
		self.rollbackUnwrittenContractDebit(messageByteCount)
		if self.ctx.Err() == nil && (errors.Is(prepareErr, ErrSendPackNotAdmitted) ||
			errors.Is(prepareErr, errPreparedSendMemoryUnavailable)) {
			// Pinning and contract work may grow the bound, and another
			// sequence can win shared bytes after eligibility. The exact
			// cursor and every raw owner remain queued for the budget turn.
			return false, true, true
		}
		// Disposal ends this group only, as the taking serializer's refusal
		// did. A canceled sequence still finishes this iteration, so its next
		// drain cleanup-receives the groups queued behind this one.
		// As above, only a group with no earlier chunk is wholly unsent.
		if start == 0 && sendPack.groupCompletion == nil {
			prepareErr = newUnwrittenSendPackError(prepareErr)
		}
		sendPack.disposeUnsentGroup(prepareErr)
		return true, true, false
	}
	// Until the taking serializer begins, the Pack owns frames and records;
	// this guard owns only the independent, unpublished memory reservation.
	ownPreparedItem := true
	defer func() {
		if ownPreparedItem {
			item.acks = sendAckSet{}
			self.returnSendItem(item)
		}
	}()
	if withoutAckPromotion {
		self.client.unreliableNoAckAdmissionBypassCount.Add(1)
	}
	ackRecord, noAckRecord := sendPack.ackRecord(), sendPack.noAckRecord()
	if sendPack.groupCompletion != nil || end < len(sendPack.Frames) {
		if sendPack.groupCompletion == nil {
			chunkCount := sendGroupChunkCountWithLimits(
				sendPack.Frames,
				maxFrames,
				maxMessageByteCount,
			)
			sendPack.groupCompletion = newSendGroupCompletion(sendPack, chunkCount)
			if self.sendBuffer != nil &&
				self.sendBuffer.afterCreateSendGroupCompletionForTest != nil {
				self.sendBuffer.afterCreateSendGroupCompletionForTest(self.id(), chunkCount)
			}
		}
		ackRecord = sendPack.groupCompletion.chunkAckRecord()
		noAckRecord = sendPack.groupCompletion.chunkNoAckRecord()
	}
	item.acks = sendAckSet{}
	item.acks.add(ackRecord)
	var noAckSends noAckSendSet
	noAckSends.add(noAckRecord)
	if !sendPack.Ack && self.client != nil {
		self.client.sendNoAckWriteCount.Add(1)
	}
	// whether this is the message that passed a root cut, and what it keeps
	nextMessage := self.nextMessageTurn.passed() && self.resendQueue.holdsNothing()
	settledByteCount := ByteCount(0)
	if nextMessage {
		settledByteCount = item.settledMemoryByteCount(len(frames))
	}
	sendPack.groupFrameIndex = end
	sendPack.serialized = end == len(sendPack.Frames)
	ownPreparedItem = false
	self.sendPreparedWithSetContractDisposition(
		frames, item, noAckSends, effectiveAck, false, sendPack.ForceUnwrapped,
		sendPack.schedulingKey, nil, disposition, groupMemoryBytes,
	)
	if nextMessage {
		self.resendQueue.budget.keepNextMessage(settledByteCount, sendPack.queuedByteCount,
			&self.nextMessageTurn, &sendPack.nextMessageClaim)
	}
	if end < len(sendPack.Frames) {
		sendPack.leaveWaiting(messageByteCount)
		return false, true, false
	}
	sendPack.releaseRaw()
	return true, true, false
}

// Uses receiver evidence to schedule a small scoreboard of missing Packs. Three
// or more distinct later selective ACKs distinguish each hole from ordinary
// reordering, and a burst cap leaves QUIC responsible for packet pacing. The
// return value reports whether at least one scheduled gap still occupies the
// unreliable flight, so a reliable-stream gap cannot contract the DATAGRAM
// window. If no Pack is missing but the oldest item remains selectively
// acknowledged, one RTT-paced duplicate solicits the cumulative ACK that may
// have been lost.
func (self *SendSequence) scheduleSelectiveAckRecovery(currentTime time.Time) bool {
	if self.beforeSelectiveAckRecoveryForTest != nil {
		self.beforeSelectiveAckRecoveryForTest()
	}
	reschedule := func(item *sendItem, resendTime time.Time, recoveryKind sendRecoveryKind) {
		removed := self.detachResendItem(item.messageId)
		if removed != item {
			panic(errors.New("Missing selective recovery item"))
		}
		item.resendTime = resendTime
		item.recoveryKind = recoveryKind
		self.addResendItem(item)
	}

	selectiveAckCount := 0
	// §26.2: acknowledgements counted per carrier route, so a hole the
	// reliable lane carried is proven only by later acknowledgements from
	// its own route. A reliable carrier retransmits below Transfer, so an
	// acknowledgement that overtook this hole on another lane says nothing
	// about it.
	laneAckCounts := [laneAckSlotCount]int{}
	laneRuleActive := self.sendBufferSettings.ReliableLaneProvenRecovery
	for _, item := range self.sendItems {
		if item != nil && item.selectiveAcked {
			selectiveAckCount += 1
			if laneRuleActive && !item.carrierChanged {
				if slot := self.laneSlotFor(item.carrierRoute); 0 <= slot {
					laneAckCounts[slot] += 1
				}
			}
		}
	}

	var firstItem *sendItem
	var gapItem *sendItem
	threshold := self.sendBufferSettings.SelectiveAckGapThreshold
	burstSize := self.sendBufferSettings.SelectiveAckGapBurstSize
	gapRecoveryCount := 0
	unreliableGapRecovery := false
	remainingSelectiveAckCount := selectiveAckCount
	for _, item := range self.sendItems {
		if item == nil {
			continue
		}
		if firstItem == nil {
			firstItem = item
		}
		if item.selectiveAcked {
			remainingSelectiveAckCount -= 1
			if laneRuleActive && !item.carrierChanged {
				if slot := self.laneSlotFor(item.carrierRoute); 0 <= slot {
					laneAckCounts[slot] -= 1
				}
			}
			continue
		}
		if gapItem == nil {
			gapItem = item
		}
		// The ordinary timer was already due before this queue-residence
		// deferral. Later proof on the same stable FIFO invalidates only
		// that classification, even below the selective-gap threshold.
		// Restore ordinary eligibility without forgiving its backoff or
		// granting a selective recovery's separate attempt.
		if item.deferralOutstanding && item.recoveryKind == sendRecoveryNone &&
			currentTime.Before(item.resendTime) && self.stablePacedFifo(item) && self.laneAcknowledgedPast(item) &&
			self.setResendTimeIfRetained(item, currentTime) {
			item.deferralOutstanding = false
		}
		// Mixed lanes: an item carried by the reliable route is routinely
		// acknowledged after later items that rode a direct datagram lane
		// with a fraction of its latency. Until it is older than the reliable
		// lane's RTT it is late, not lost; a gap resend now only doubles the
		// relay traffic. Its own RTO still covers a real loss.
		lateNotLost := self.flightController != nil && self.flightController.limited &&
			item.reliableCarrierObserved && !item.unreliableFlightTracked &&
			currentTime.Before(item.sendTime.Add(self.rttWindow.ScaledRtt()))
		// §26.2: a hole the reliable lane carried is proven by later
		// acknowledgements from its own route and by nothing else, and needs
		// no time grace, because the lane's own acknowledgements say whether
		// it was dropped at an endpoint or is merely queued behind.
		provingAckCount := remainingSelectiveAckCount
		laneLoneTail := false
		if laneRuleActive && self.laneProvenRecovery(item) {
			lateNotLost = false
			provingAckCount = 0
			if slot := self.laneSlotFor(item.carrierRoute); 0 <= slot {
				provingAckCount = laneAckCounts[slot]
			}
			// §29.3: the information to tell a dropped tail from a stalled
			// one exists at neither end, but the response does not need it,
			// because a lane has exactly one tail. A hole that is its route's
			// only outstanding item, with three later acknowledgements from
			// any lane, is probed at the window's minimum rather than waiting
			// for the head probe: the probe is written p2p-first, so with
			// room in the direct flight it heals through the direct lane, and
			// with none it costs one duplicate. The probe round trip never
			// exceeds the scaled round trip, so this is never later than
			// merged's own timer and is earlier whenever the relay's minimum
			// is under its mean.
			laneLoneTail = provingAckCount < threshold &&
				threshold <= remainingSelectiveAckCount &&
				self.laneLoneTail(item)
		}
		if laneLoneTail && int(item.ackTailProbeCount) < self.sendBufferSettings.AckTailProbeLimit {
			probeTime := item.sendTime.Add(self.rttWindow.probeRtt(currentTime))
			if probeTime.Before(currentTime) {
				probeTime = currentTime
			}
			if probeTime.Before(item.resendTime) {
				item.ackTailProbeCount += 1
				self.selectiveGapRecoveryActive = true
				reschedule(item, probeTime, sendRecoveryAckTailProbe)
			}
			continue
		}
		if laneRuleActive && 0 < provingAckCount && provingAckCount < threshold &&
			item.recoveryKind == sendRecoveryNone && !item.selectiveGapRecovered &&
			self.laneProvenRecovery(item) {
			// §32.4: a hole its own lane has acknowledged past is an
			// endpoint drop, and its timer writes it at the next firing
			// (row 9: at most one interval past the proof). The
			// unconditional re-arm above must not stretch that interval,
			// so a proof below the gap rule's threshold schedules the
			// firing at the proof plus one interval when the item's
			// backed-off timer is later. The interval is the protection
			// §30.3 names: time for a hole below to fill and this item's
			// cumulative coverage to arrive.
			provenTime := currentTime.Add(self.resendIntervalForItem(item, 0))
			if provenTime.Before(item.resendTime) {
				reschedule(item, provenTime, sendRecoveryNone)
			}
		}
		// FLIGHTGATEFIX §23.2: the grace above ends exactly when the item's
		// own timer first comes due, so a deferral of that timer leaves the
		// scoreboard free to write what the timer declined. While the item
		// holds a deferral it is late, not lost, until the deferral expires.
		if !lateNotLost && self.sendBufferSettings.DeferredItemIsLateForTheScoreboard &&
			item.deferralOutstanding && currentTime.Before(item.resendTime) {
			lateNotLost = true
		}
		if 0 < threshold && gapRecoveryCount < burstSize && !lateNotLost &&
			!item.selectiveGapRecovered &&
			(item.ackTailProbeCount == 0 || item.recoveryKind != sendRecoveryNone) &&
			self.selectiveAckGapThresholdFor(item, threshold) <= provingAckCount {
			item.selectiveGapRecovered = true
			self.selectiveGapRecoveryActive = true
			// New proof can accelerate recovery, but cannot postpone an
			// already-due hole behind younger ordinary retry deadlines.
			resendTime := currentTime
			if item.resendTime.Before(resendTime) {
				resendTime = item.resendTime
			}
			reschedule(item, resendTime, sendRecoverySelectiveGap)
			gapRecoveryCount += 1
			unreliableGapRecovery = unreliableGapRecovery || item.unreliableFlightTracked
			if item.unreliableFlightTracked {
				self.observeUnreliableFlightLoss(item)
			}
		}
	}
	if 0 < gapRecoveryCount {
		return unreliableGapRecovery
	}

	if firstItem == nil || !firstItem.selectiveAcked {
		if !self.selectiveGapRecoveryActive || gapItem == nil ||
			self.sendBufferSettings.AckTailProbeLimit <= int(gapItem.ackTailProbeCount) {
			return false
		}
		probeTime := currentTime.Add(self.rttWindow.probeRtt(currentTime))
		if probeTime.Before(gapItem.resendTime) {
			gapItem.ackTailProbeCount += 1
			reschedule(gapItem, probeTime, sendRecoveryAckTailProbe)
		}
		return false
	}
	probeTime := firstItem.sendTime.Add(self.rttWindow.probeRtt(currentTime))
	if probeTime.Before(currentTime) {
		probeTime = currentTime
	}
	if probeTime.Before(firstItem.resendTime) {
		reschedule(firstItem, probeTime, sendRecoveryCumulativeProbe)
	}
	return false
}

// A successful reliable-carrier write is normally left to that carrier's own
// recovery for one full Transfer resend interval. If that exact route is
// withdrawn, its stream can no longer recover bytes accepted by the retired
// connection. Move every still-unacknowledged item from that route to the
// front immediately so a parallel or replacement route can take ownership.
//
// Merely publishing another equal-priority route is not sufficient evidence:
// the original route may still be draining normally.
//
// THROUGHPUTFIX §37.17's second guard, and a correction to what this function
// used to assume. Selectively acknowledged items were excluded here because
// "the receiver already proved delivery". It did not: a selective
// acknowledgement says the receiver is holding the item out of order, and a
// hold that must admit an earlier arrival removes a later held item without
// telling anyone (§37.16). The sender's mark then survives for
// SelectiveAckTimeout, sixty seconds, and every resend path skips a marked
// item, so the transfer stalls on bytes both ends believe are in hand.
//
// A route death is exactly when that happens: the dead route's items are
// resent, each is earlier than what the hold accumulated past the hole, and
// each admission evicts. So a carrier change voids the selective
// acknowledgements the dead route earned, and a minute becomes a round trip.
// The cost is redundant: one window per route death at worst, and a duplicate
// of an item the receiver still holds is discarded by message id. This is the
// guard that can be deployed on providers alone, protecting clients that are
// never updated.
func (self *SendSequence) scheduleRetiredReliableCarrierRecovery(
	currentTime time.Time,
) {
	provider, ok := self.contractMultiRouteWriter.(transferCarrierRouteStateProvider)
	if !ok {
		return
	}
	voidSelectiveAcks := self.sendBufferSettings.CarrierChangeVoidsSelectiveAck
	for _, item := range self.sendItems {
		if item == nil ||
			(item.selectiveAcked && !voidSelectiveAcks) ||
			!item.reliableCarrierObserved || item.reliableRoute == nil ||
			provider.transferRouteActive(item.reliableRoute) ||
			!currentTime.Before(item.resendTime) {
			continue
		}

		removed := self.detachResendItem(item.messageId)
		if removed != item {
			panic(errors.New("Missing retired-carrier recovery item"))
		}
		// Consume the retirement evidence before the write. If no replacement
		// route is ready, the failed attempt returns to ordinary bounded RTO
		// recovery instead of spinning on the same retired route.
		item.reliableCarrierObserved = false
		item.reliableRoute = nil
		item.hybridReliableCarrierObserved = false
		if item.selectiveAcked {
			// the lease is void: the route that earned the acknowledgement is
			// gone, and the hold may have dropped the item to make room
			self.reopen(item)
			if self.client != nil {
				self.client.carrierChangeSelectiveAckVoidCount.Add(1)
			}
		}
		item.resendTime = currentTime
		item.recoveryKind = sendRecoveryCarrierChange
		self.addResendItem(item)
	}
}

func (self *SendSequence) preferH3AfterH1Timeout(item *sendItem) bool {
	if item == nil || item.recoveryKind != sendRecoveryNone ||
		!item.reliableCarrierObserved || item.reliableRoute == nil {
		return false
	}
	provider, ok := self.contractMultiRouteWriter.(transferCarrierH1TimeoutFailoverProvider)
	return ok && provider.transferPreferH3AfterH1Timeout(item.reliableRoute)
}

// Schedules one conservative follow-up when a receiver-proven gap write is
// itself lost. One minimum probe interval gives a successful recovery time to
// produce its cumulative ACK; the item then returns to ordinary RTO ownership.
func (self *SendSequence) scheduleGapRecoveryProbe(
	item *sendItem,
	currentTime time.Time,
	ackDeadline time.Time,
) bool {
	if item.gapFollowupScheduled ||
		self.sendBufferSettings.AckTailProbeLimit <= int(item.ackTailProbeCount) ||
		!currentTime.Before(ackDeadline) {
		return false
	}

	probeInterval := self.rttWindow.probeRtt(currentTime)
	probeTime := currentTime.Add(probeInterval)
	if ackDeadline.Before(probeTime) {
		probeTime = ackDeadline
	}
	item.gapFollowupScheduled = true
	item.ackTailProbeCount += 1
	item.resendTime = probeTime
	item.recoveryKind = sendRecoveryAckTailProbe
	return true
}

// Implemented by the destination selector without expanding the public
// MultiRouteWriter contract. A custom writer therefore keeps historical
// unlimited behavior unless it explicitly exposes carrier semantics.
type transferFlightPolicyProvider interface {
	transferFlightPolicy() transferFlightPolicySnapshot
}

// Copies the worker-published handle before reading the immutable route
// generation. The provider call holds no sequence lock. An unopened selector
// or custom writer without policy support leaves admission unchanged.
func (self *SendSequence) transferFlightPolicy() transferFlightPolicySnapshot {
	if before := self.beforeContractWriterAccessForTest; before != nil {
		before(false)
	}
	writer := func() MultiRouteWriter {
		self.contractWriterStateLock.Lock()
		defer self.contractWriterStateLock.Unlock()
		return self.contractMultiRouteWriter
	}()
	if provider, ok := writer.(transferFlightPolicyProvider); ok {
		return provider.transferFlightPolicy()
	}
	return transferFlightPolicySnapshot{}
}

// ackTimeoutForPolicy keeps the ordinary reliable-carrier lifetime while
// allowing a carrier with no payload retransmission to recover through a
// longer burst-loss interval. The caller stores the result on each item so a
// later route change can extend, but never shorten, its established deadline.
func (self *SendSequence) ackTimeoutForPolicy(
	policy transferFlightPolicySnapshot,
) time.Duration {
	timeout := self.sendBufferSettings.AckTimeout
	if policy.limited && 0 < self.sendBufferSettings.UnreliableAckTimeout {
		timeout = max(timeout, self.sendBufferSettings.UnreliableAckTimeout)
	}
	return timeout
}

// resendIntervalForPolicy applies the existing per-item exponential backoff,
// with a lower ceiling only when the active route includes an unreliable
// payload carrier. Flight admission contracts once for each newly lost flight,
// which bounds duplicate queue pressure while this ceiling bounds silence.
func (self *SendSequence) resendIntervalForPolicy(
	policy transferFlightPolicySnapshot,
	sendCount int,
) time.Duration {
	maxInterval := self.sendBufferSettings.MaxResendInterval
	if policy.limited && 0 < self.sendBufferSettings.UnreliableMaxResendInterval {
		maxInterval = min(maxInterval, self.sendBufferSettings.UnreliableMaxResendInterval)
	}
	baseRtt := self.rttWindow.ScaledRtt()
	if self.sendBufferSettings.ReliableTimerUsesDeviation && !policy.limited {
		// §25.2: a reliable-carried item's timer follows the lane's own
		// spread. A direct-carried item keeps the scaled mean, since its cap
		// and its recovery are the unreliable flight's business.
		baseRtt = self.rttWindow.DeviationRtt()
	}
	interval := min(baseRtt, maxInterval)
	if shift := uint(min(max(sendCount-1, 0), 16)); 0 < shift {
		interval = min(interval<<shift, maxInterval)
	}
	return interval
}

// A message selected for a hybrid H3 reliable stream is already owned by
// QUIC's recovery. Keep the end-to-end Transfer ACK, but do not start a second
// rapid per-item retransmit train while that stream is draining. Ordinary H1
// retains its normal Transfer cadence; DATAGRAM-observed items retain the
// shorter unreliable cadence.
func (self *SendSequence) resendIntervalForItem(
	item *sendItem,
	sendCount int,
) time.Duration {
	if item.unreliableCarrierObserved {
		return self.resendIntervalForPolicy(item.unreliableRecoveryPolicy(), sendCount)
	}
	if item.hybridReliableCarrierObserved {
		return self.sendBufferSettings.MaxResendInterval
	}
	return self.resendIntervalForPolicy(transferFlightPolicySnapshot{}, sendCount)
}

// THROUGHPUTFIX §38.12's first stage: write first, queue second, drop third,
// one deadline.
//
// A no-acknowledgement Pack exists so a forwarder can hand a datagram off
// without waiting on the reliability machinery, and the boundary is the write
// (§38.11). So the first thing that happens to one is an immediate,
// non-blocking try at the writer, on the caller's goroutine, before admission.
// If a route takes it, it never queues. If none does, the whole of the caller's
// timeout is still there for the queue, whose wait is on the sequence
// goroutine rather than in the device or shard goroutine every flow shares.
//
// What the write needs is the sequence goroutine's — the writer handle and the
// contract snapshot — so the loop publishes it as an immutable value and the
// caller reads the pointer once. The design's other shape, taking the
// sequence's lock on the caller's goroutine, would put every fast-path write
// behind whatever the loop holds that lock for, which is a queue by another
// name. This shape has no such path: the caller never contends with the loop,
// and the loop pays one atomic store when the state changes.
//
// The one thing that cannot be a snapshot is the byte accounting, which is a
// mutation of the contract. The caller reserves room on the snapshot with a
// compare-and-swap against headroom shared with the loop's ordinary debits.
// Every snapshot of that contract retains the same budget, including a caller
// whose writer was retired before its try. The caller records what it wrote
// for the loop to apply on its own goroutine. Only the reservation is shared;
// the contract's used-byte counters still have one owner.
type noAckFastPathSnapshot struct {
	writer MultiRouteWriter
	// nil for a destination that requires no contract
	contract           *sequenceContract
	contractId         *Id
	minUpdateByteCount ByteCount
	metadataGeneration uint64
	// Shared across every publication of this contract and ordinary owner
	// debits. Only an unwritten rollback/release restores this headroom.
	remainingByteCount *atomic.Int64
	settled            chan<- struct{}
	// Snapshot-local attribution of reservations and their later accounting;
	// neither applying them nor republishing creates fresh capacity.
	reservedByteCount atomic.Int64
	// loop-owned
	appliedByteCount int64
}

// What callers wrote against a snapshot's contract since the loop's last pass,
// for the loop to apply. Successive writes against one snapshot share a
// record: no caller write wakes the loop, so a record for each would grow by
// 16 bytes a write for as long as nothing else did. There are usually one or
// two records. Each further snapshot published within a pass (a contract
// switch, its acknowledgement, a new writer) can add one, and so can a late
// write against an older snapshot.
type noAckFastPathAccounting struct {
	snapshot   *noAckFastPathSnapshot
	writeCount uint64
	// the sum of the writes' effectiveByteCount
	effectiveByteCount int64
}

func (self *noAckFastPathSnapshot) effectiveByteCount(byteCount ByteCount) int64 {
	return int64(max(self.minUpdateByteCount, byteCount))
}

// Reserves room for one write, or reports that the contract published here
// cannot take it. Lock-free: a compare-and-swap on the remaining room.
func (self *noAckFastPathSnapshot) reserve(byteCount ByteCount) bool {
	if self.contract == nil {
		return true
	}
	if !self.contract.acquireNoAckWriter() {
		self.notifySettled()
		return false
	}
	effective := self.effectiveByteCount(byteCount)
	if !reserveNoAckContractBytes(self.remainingByteCount, effective) {
		self.contract.releaseNoAckWriter()
		self.notifySettled()
		return false
	}
	self.reservedByteCount.Add(effective)
	self.wakeForSuccessorCheck()
	return true
}

// Wakes the owner once when a reservation has brought the contract's room down
// to its armed successor check. Nonblocking: the owner's wake channel holds
// one signal, and a full channel already means a pass is coming.
func (self *noAckFastPathSnapshot) wakeForSuccessorCheck() {
	level := self.contract.successorCheckRemainingByteCount.Load()
	if level <= 0 || level < self.remainingByteCount.Load() {
		return
	}
	if !self.contract.successorCheckRemainingByteCount.CompareAndSwap(level, 0) {
		return
	}
	select {
	case self.settled <- struct{}{}:
	default:
	}
}

func reserveNoAckContractBytes(remainingByteCount *atomic.Int64, effective int64) bool {
	for {
		remaining := remainingByteCount.Load()
		if remaining < effective {
			return false
		}
		if remainingByteCount.CompareAndSwap(remaining, remaining-effective) {
			return true
		}
	}
}

// Returns a reservation whose write did not happen.
func (self *noAckFastPathSnapshot) release(byteCount ByteCount) {
	if self.contract == nil {
		return
	}
	effective := self.effectiveByteCount(byteCount)
	self.remainingByteCount.Add(effective)
	self.reservedByteCount.Add(-effective)
	self.contract.releaseNoAckWriter()
	self.notifySettled()
}

// Publishes what a caller may write against right now, or nil. Called by the
// sequence goroutine wherever the writer or the contract state changes, and
// once per pass. Allocates only when something changed.
func (self *SendSequence) publishNoAckFastPath() {
	if self.client == nil {
		return
	}
	writer := self.contractMultiRouteWriter
	var contract *sequenceContract
	if !self.client.ContractManager().SendNoContract(self.destination) {
		// the same predicate the loop's own bypass reads: only an
		// acknowledged current contract on the current path may be charged
		// without the sequence goroutine in the loop
		metadata := self.contractMetadata()
		if self.sendContract == nil || !self.sendContractAcked ||
			self.sendContractMetadataGeneration != metadata.generation {
			self.retireNoAckFastPath()
			return
		}
		contract = self.sendContract
		if contract.expired() || contract.noAckWriterState.Load()&noAckContractRetired != 0 {
			self.retireNoAckFastPath()
			return
		}
	}
	if writer == nil {
		self.retireNoAckFastPath()
		return
	}
	previous := self.noAckFastPathPublished
	if previous != nil && previous.writer == writer && previous.contract == contract {
		// Ordinary debits and all snapshots already share the same headroom.
		return
	}
	snapshot := &noAckFastPathSnapshot{
		writer:   writer,
		contract: contract,
	}
	if contract != nil {
		if self.noAckFastPathSettled == nil {
			self.noAckFastPathSettled = make(chan struct{}, 1)
		}
		snapshot.settled = self.noAckFastPathSettled
		contractId := contract.contractId
		snapshot.contractId = &contractId
		snapshot.minUpdateByteCount = contract.minUpdateByteCount
		snapshot.metadataGeneration = self.sendContractMetadataGeneration
		if !contract.noAckBudgetPublished {
			// Lazy: receive contracts and send contracts without a published
			// caller path keep their ordinary owner-only accounting. The
			// embedded atomic adds no separate allocation at publication.
			remaining := int64(contract.effectiveTransferByteCount -
				(contract.ackedByteCount + contract.unackedByteCount))
			contract.noAckRemainingByteCount.Store(max(0, remaining))
			contract.noAckBudgetPublished = true
		}
		snapshot.remainingByteCount = &contract.noAckRemainingByteCount
	}
	self.noAckFastPathPublished = snapshot
	self.noAckFastPath.Store(snapshot)
}

func (self *SendSequence) retireNoAckFastPath() {
	if self.noAckFastPathPublished == nil {
		return
	}
	self.noAckFastPathPublished = nil
	self.noAckFastPath.Store(nil)
}

// The caller's half of the accounting: what it wrote, against which snapshot.
func (self *SendSequence) recordNoAckFastPathWrite(
	snapshot *noAckFastPathSnapshot,
	byteCount ByteCount,
) {
	if snapshot.contract == nil {
		return
	}
	effective := snapshot.effectiveByteCount(byteCount)
	func() {
		self.noAckFastPathAccountingMutex.Lock()
		defer self.noAckFastPathAccountingMutex.Unlock()
		if last := len(self.pendingNoAckFastPathAccounting) - 1; 0 <= last && self.pendingNoAckFastPathAccounting[last].snapshot == snapshot {
			accounting := &self.pendingNoAckFastPathAccounting[last]
			accounting.writeCount += 1
			accounting.effectiveByteCount += effective
			return
		}
		self.pendingNoAckFastPathAccounting = append(
			self.pendingNoAckFastPathAccounting,
			noAckFastPathAccounting{snapshot: snapshot, writeCount: 1, effectiveByteCount: effective},
		)
	}()
	snapshot.notifySettled()
}

// The loop's half: charges each fast-path write to the contract the caller
// read, on the sequence goroutine. A write is charged to the contract it was
// attributed to even if the sequence has since switched, which is what keeps
// the accounting and the wire in agreement across a republish.
func (self *SendSequence) applyNoAckFastPathAccounting() {
	self.applyNoAckFastPathAccountingReporting()
}

// applyNoAckFastPathAccounting, reporting whether any write was charged.
func (self *SendSequence) applyNoAckFastPathAccountingReporting() (applied bool) {
	var pending []noAckFastPathAccounting
	func() {
		self.noAckFastPathAccountingMutex.Lock()
		defer self.noAckFastPathAccountingMutex.Unlock()
		if 0 < len(self.pendingNoAckFastPathAccounting) {
			pending = self.pendingNoAckFastPathAccounting
			self.pendingNoAckFastPathAccounting = self.freeNoAckFastPathAccounting
			self.freeNoAckFastPathAccounting = nil
		}
	}()
	applied = 0 < len(pending)
	if applied {
		for _, accounting := range pending {
			self.applyNoAckFastPathWrites(accounting)
		}
		// no snapshot stays referenced by an applied record
		clear(pending)
		self.noAckFastPathAccountingMutex.Lock()
		self.freeNoAckFastPathAccounting = pending[:0]
		self.noAckFastPathAccountingMutex.Unlock()
	}
	// Failed physical writes have no accounting record, but their lease
	// release still wakes the owner to finish an already-retired contract.
	for _, contract := range self.pendingNoAckContractCloses {
		self.tryCloseRetiredSendContract(contract)
	}
	return
}

// Reads the snapshot once. Split from the write so the tear this shape has to
// rule out — a contract switch published between the read and the write — can
// be driven deterministically.
func (self *SendSequence) readNoAckFastPath(sendPack *SendPack) *noAckFastPathSnapshot {
	if len(sendPack.noAckFastPathFrames(self.chunkSettings())) == 0 {
		return nil
	}
	return self.noAckFastPath.Load()
}

// Only an untouched whole UDP group fitting the conservative shared chunk
// bounds can use one direct write. Split, reliable and compatibility groups
// retain their ordinary source-owned cursor and completion path.
func (self *SendPack) noAckFastPathFrames(settings SendBufferChunkSettings) []*protocol.Frame {
	if self.Ack || self.ForceUnwrapped {
		return nil
	}
	if !self.logicalGroup {
		if self.Frame == nil || self.Frames != nil {
			return nil
		}
		return self.frameList()
	}
	maxFrames, maxMessageByteCount := settings.sharedLimits()
	group, ok := self.ackTarget.(*parsedPacketGroup)
	if !ok || group.ipPath == nil || group.ipPath.Protocol != IpProtocolUdp ||
		self.groupFrameIndex != 0 || self.groupCompletion != nil ||
		len(self.Frames) == 0 || maxFrames < len(self.Frames) {
		return nil
	}
	for _, frame := range self.Frames {
		if frame == nil || !frame.Raw {
			return nil
		}
	}
	if maxMessageByteCount < MessageByteCount(self.Frames) {
		return nil
	}
	return self.Frames
}

// The immediate write: one non-blocking try at the writer with the snapshot's
// contract, and nothing else. Reports whether a route took the frame. On
// failure the pack is untouched and goes to the queue with its whole deadline.
func (self *SendSequence) writeNoAckFastPath(
	snapshot *noAckFastPathSnapshot,
	sendPack *SendPack,
) (written bool) {
	frames := sendPack.noAckFastPathFrames(self.chunkSettings())
	if len(frames) == 0 {
		return false
	}
	goesFirst, passes := self.packScheduler.mayGoFirst(sendPack), false
	if sendPack.logicalGroup {
		// Admission spans channel, scheduler and in-progress writes. Requiring
		// it empty preserves prior in-flow ownership, including split groups.
		// A datagram that goes first need not wait until the lane has written an
		// upload's message, when the connection has places for it.
		if self.packAdmission == nil {
			return false
		}
		admissionKey := sendPack.schedulingKey
		if !self.flowIsolation.Load() {
			admissionKey = sendSchedulingKey{}
		}
		admissionKey.datagram = sendPack.datagram()
		if !self.packAdmission.tryAcquireEmpty(admissionKey) {
			selector, _ := snapshot.writer.(*MultiRouteSelector)
			if !goesFirst || !selector.hasH1DatagramPlace() || !self.packAdmission.tryAcquirePassing(admissionKey) {
				return false
			}
			passes = true
		}
		sendPack.admission, sendPack.admissionKey = self.packAdmission, admissionKey
		defer func() {
			if !written {
				sendPack.releaseAdmission()
			}
		}()
	}
	messageByteCount := MessageByteCount(frames)
	if !snapshot.reserve(messageByteCount) {
		return false
	}
	var cipher *sequenceCipher
	if self.session != nil {
		// the cipher and its own epoch's verification come from one read
		sealing := self.session.sealingState()
		if hook := self.session.afterSealingEpochForTest; hook != nil {
			hook()
		}
		cipher = sealing.cipher
		if cipher == nil && self.session.RequireEncryption() {
			snapshot.release(messageByteCount)
			return false
		}
		if cipher == nil && self.session.establishHoldPending() {
			// the Opportunistic establish hold, as Pack's entry applies it: a
			// hold that began after that check (a server-role session whose
			// peer's ClientHello landed in between) gets no write here
			if holding, _, _ := self.session.establishHoldState(time.Now()); holding {
				snapshot.release(messageByteCount)
				return false
			}
		}
		if cipher != nil && !self.companionContract {
			// the loop verifies the sealing epoch's certificate against the
			// contract before it seals; here that has to be already settled
			// for the epoch whose cipher this write takes
			if sealing.requiresCertificateMatch() {
				snapshot.release(messageByteCount)
				return false
			}
		}
	}

	path := sendTransferPath(self.client.ClientId(), DestinationId(self.destination))
	sendTime := time.Now()
	messageId := NewId()
	var transferFrameBytes []byte
	if 2 <= self.sendBufferSettings.ProtocolVersion {
		spf := sendPackFrame{
			path:              path,
			messageId:         messageId,
			sequenceId:        self.sequenceId,
			nack:              true,
			frames:            frames,
			tagSendTime:       uint64(sendTime.UnixMilli()),
			contractId:        snapshot.contractId,
			forceStream:       self.forceStream,
			companionContract: self.companionContract,
			logicalLane:       self.logicalLane,
		}
		if self.encryptionRole == sequenceTlsRoleServer {
			spf.sessionRole = self.encryptionRole.toProtobuf()
			spf.sessionRoleSet = true
		}
		if self.encryptionCompanion {
			spf.companion = true
		}
		transferFrameBytes = marshalSendPackTransferFrame(&spf)
	} else {
		pack := &protocol.Pack{
			MessageId:         messageId.Bytes(),
			SequenceId:        self.sequenceId.Bytes(),
			Frames:            frames,
			Nack:              true,
			Tag:               &protocol.Tag{SendTime: uint64(sendTime.UnixMilli())},
			ForceStream:       self.forceStream,
			CompanionContract: self.companionContract,
			LogicalLane:       self.logicalLane,
		}
		if snapshot.contractId != nil {
			pack.ContractId = snapshot.contractId.Bytes()
		}
		packBytes, _ := ProtoMarshal(pack)
		transferFrame := &protocol.TransferFrame{
			TransferPath: path.ToProtobuf(),
			Frame: &protocol.Frame{
				MessageType:  protocol.MessageType_TransferPack,
				MessageBytes: packBytes,
			},
		}
		if self.encryptionRole == sequenceTlsRoleServer {
			sessionRole := self.encryptionRole.toProtobuf()
			transferFrame.SessionRole = &sessionRole
		}
		if self.encryptionCompanion {
			sessionCompanion := true
			transferFrame.SessionCompanion = &sessionCompanion
		}
		transferFrameBytes, _ = ProtoMarshal(transferFrame)
		MessagePoolReturn(packBytes)
	}

	// the non-blocking try each route already makes: timeout zero
	wireBytes := transferFrameBytes
	var wrapped []byte
	if cipher != nil {
		sealed, err := cipher.SealOuterFrame(
			path,
			transferFrameBytes,
			self.session.role.toProtobuf(),
			self.session.companion,
		)
		if err != nil {
			MessagePoolReturn(transferFrameBytes)
			snapshot.release(messageByteCount)
			return false
		}
		wrapped = sealed
		wireBytes = wrapped
	}
	messagePoolMarkSmallUnordered(wireBytes)
	shared := MessagePoolShareReadOnly(wireBytes)
	disposition, err := writeMultiRouteWithCarrier(snapshot.writer, self.ctx, shared, 0, false, streamForwardingWrite{
		inner:      transferFrameBytes,
		contractId: snapshot.contractId,
		goesFirst:  goesFirst,
		passes:     passes,
	})
	if err != nil {
		// no route consumer took the message, so ownership stays here
		MessagePoolReturn(shared)
	}
	if wrapped != nil {
		MessagePoolReturn(wrapped)
	}
	MessagePoolReturn(transferFrameBytes)
	if err != nil {
		snapshot.release(messageByteCount)
		return false
	}

	// written: the frame is consumed, and the pack completes exactly as the
	// loop completes a no-acknowledgement item after its write
	if sendPack.logicalGroup {
		target, _ := sendPack.ackTarget.(sendGroupAdmissionTarget)
		self.groupAdmitted(target)
		sendPack.dispositionRange(0, len(frames)).complete(false)
	}
	for _, frame := range frames {
		MessagePoolReturn(frame.MessageBytes)
	}
	self.writeCount.Add(1)
	self.writeByteCount.Add(uint64(len(wireBytes)))
	self.client.initialSendWriteCount.Add(1)
	self.client.initialSendFrameCount.Add(uint64(len(frames)))
	self.client.initialSendMessageByteCount.Add(uint64(messageByteCount))
	self.client.sendNoAckWriteCount.Add(1)
	self.client.sendNoAckFastPathWriteCount.Add(1)
	self.recordNoAckFastPathWrite(snapshot, messageByteCount)
	var acks sendAckSet
	acks.add(sendPack.ackRecord())
	acks.firstRouteWrite(nil)
	acks.observeTransportWrite(disposition.transportType)
	acks.invoke(nil)
	sendPack.completeNoAck(nil)
	sendPack.releaseRaw()
	return true
}

// noAckPackCanBypassRecoveryAdmission reports whether this exact queued Pack
// is guaranteed to remain outside the resend queue and unreliable Transfer
// flight. Only a contract the receiver has acknowledged may carry it that way:
// the acknowledged current contract, or, at a boundary, the acknowledged
// successor it switches to (FILLFRACTION.md), or an explicit no-contract
// destination. Without either it returns to ordinary admission to advance the
// contract. A logical group is evaluated one exact bounded chunk at a time; a
// later chunk that crosses a contract boundary is evaluated against the
// successor before it is serialized.
func (self *SendSequence) noAckPackCanBypassRecoveryAdmission(
	sendPack *SendPack,
) bool {
	if sendPack == nil || sendPack.Ack {
		return false
	}
	if self.client.ContractManager().SendNoContract(self.destination) {
		return true
	}
	byteCount := sendPack.nextSerializedMessageByteCount()
	// the headroom of a contract the receiver holds (FILLFRACTION.md)
	if self.noAckHeadroomCarrier(byteCount) != nil {
		return true
	}
	metadata := self.contractMetadata()
	if self.sendContract == nil || !self.sendContractAcked ||
		self.sendContractMetadataGeneration != metadata.generation {
		return false
	}
	return self.sendContractCanUpdate(byteCount) ||
		self.aheadSendContractCanCarryNoAck(byteCount)
}

// Whether the announced successor is one a no-acknowledgement Pack may switch
// to and ride: acknowledged by the receiver, on the current contract path,
// unexpired and clear of its own retirement margin, inside the carrier
// envelope, and with room for `byteCount`. These are the checks
// `setAheadContract` applies, read without changing anything, so the
// scheduler and the debit agree.
func (self *SendSequence) aheadSendContractCanCarryNoAck(byteCount ByteCount) bool {
	ahead := self.aheadSendContract
	if ahead == nil || !ahead.acknowledgedAhead {
		return false
	}
	if self.aheadSendContractMetadataGeneration != self.contractMetadata().generation ||
		ahead.expired() {
		return false
	}
	if retireTime, ok := self.contractRetireTime(ahead, time.Time{}); ok && !time.Now().Before(retireTime) {
		return false
	}
	return self.h1ContractEnvelopeFits(ahead.contract) && ahead.canUpdate(byteCount)
}

// Whether a contract a no-acknowledgement Pack would ride is still being
// introduced to the receiver: the current contract was opened, or switched to,
// and its introduction is unacknowledged; or the announced successor's
// announcement is. A Pack the current contract cannot carry waits for that
// acknowledgement rather than riding the acknowledged lane (FILLFRACTION.md).
func (self *SendSequence) noAckContractIntroductionPending() bool {
	generation := self.contractMetadata().generation
	if self.sendContract != nil && !self.sendContractAcked &&
		self.sendContractMetadataGeneration == generation &&
		!self.sendContract.expired() {
		return true
	}
	ahead := self.aheadSendContract
	return ahead != nil && !ahead.acknowledgedAhead &&
		self.aheadSendContractMetadataGeneration == generation &&
		!ahead.expired()
}

// FILLFRACTION.md. The acknowledged contract whose headroom can carry a
// no-acknowledgement Pack of `byteCount` now, or nil. It is one of:
//   - the acknowledged predecessor, kept open while the current contract,
//     opened or switched to by acknowledged traffic, is still unacknowledged;
//   - the acknowledged current contract, past its fill, while its announced
//     successor is still unacknowledged.
//
// The receiver holds either contract, so it accepts a Pack that names it
// however that Pack is ordered against the successor's acknowledged
// introduction. A Pack that named the successor before the receiver had it
// would be dropped there ("drop nack contract mismatch").
func (self *SendSequence) noAckHeadroomCarrier(byteCount ByteCount) *sequenceContract {
	generation := self.contractMetadata().generation
	now := time.Now()
	usable := func(contract *sequenceContract, setTime time.Time) bool {
		if contract == nil || contract.expired() {
			return false
		}
		if retireTime, ok := self.contractRetireTime(contract, setTime); ok && !now.Before(retireTime) {
			return false
		}
		return contract.canUpdateNoAckHeadroom(byteCount)
	}
	if carrier := self.noAckHeadroomContract; carrier != nil &&
		self.noAckHeadroomContractMetadataGeneration == generation &&
		self.sendContract != nil && !self.sendContractAcked &&
		usable(carrier, self.noAckHeadroomContractSetTime) {
		return carrier
	}
	if self.sendContract != nil && self.sendContractAcked &&
		self.sendContractMetadataGeneration == generation {
		ahead := self.aheadSendContract
		if ahead != nil && !ahead.acknowledgedAhead &&
			self.aheadSendContractMetadataGeneration == generation &&
			!ahead.expired() &&
			usable(self.sendContract, self.sendContractSetTime) {
			return self.sendContract
		}
	}
	return nil
}

// Retires the headroom contract once its headroom has done its part: the
// successor is acknowledged, a later switch replaces it, or the path changed.
// The Packs it carried stay attributed to it, and it closes once nothing it
// carries is outstanding.
func (self *SendSequence) endNoAckHeadroom() {
	carrier := self.noAckHeadroomContract
	if carrier == nil {
		return
	}
	self.noAckHeadroomContract = nil
	if carrier != self.sendContract {
		self.retireSendContract(carrier)
	}
}

// Rolls back the debit in progress, unwritten, on the contract it charged:
// the headroom contract when the debit rode the headroom, otherwise the
// current contract.
func (self *SendSequence) rollbackUnwrittenContractDebit(byteCount ByteCount) {
	if charge := self.noAckHeadroomCharge; charge != nil {
		self.noAckHeadroomCharge = nil
		charge.rollbackUnwrittenNoAckHeadroom(byteCount)
		return
	}
	if self.sendContract != nil {
		self.sendContract.rollbackUnwritten(byteCount)
	}
}

// Shrinks the debit in progress on the contract it charged.
func (self *SendSequence) reduceUnwrittenContractDebit(original ByteCount, reduced ByteCount) {
	if charge := self.noAckHeadroomCharge; charge != nil {
		charge.reduceUnwrittenNoAckHeadroomDebit(original, reduced)
		return
	}
	if self.sendContract != nil {
		self.sendContract.reduceUnwrittenDebit(original, reduced)
	}
}

// Records that this no-acknowledgement Pack waits at a contract boundary:
// counted once per Pack, and the loop wakes for its caller's deadline.
func (self *SendSequence) markNoAckContractHeld(sendPack *SendPack) {
	if !sendPack.contractHeld {
		sendPack.contractHeld = true
		if self.client != nil {
			self.client.noAckContractHoldCount.Add(1)
		}
	}
	self.noAckContractHoldActive = true
}

// Whether the scheduler must pass over this Pack because it is a
// no-acknowledgement Pack waiting at a contract boundary: no contract the
// receiver has acknowledged can carry it, and the one that will is being
// introduced. Before the sequence's first acknowledged contract nothing is
// held, and the opening promotes as it always has. A Pack whose caller's
// budget has run out is not held, so the loop takes it and the deadline drops
// it, counted (`SendPack.contractHeld`).
func (self *SendSequence) noAckPackHeldAtContract(sendPack *SendPack, now time.Time) bool {
	if sendPack == nil || sendPack.Ack || !self.sendContractEverAcknowledged {
		return false
	}
	if !sendPack.deadline.IsZero() && sendPack.deadline.Before(now) {
		return false
	}
	byteCount := sendPack.nextSerializedMessageByteCount()
	// the common case first: the acknowledged current contract carries it
	if self.sendContract != nil && self.sendContractAcked && self.sendContractCanUpdate(byteCount) {
		return false
	}
	if self.client.ContractManager().SendNoContract(self.destination) {
		return false
	}
	if self.aheadSendContractCanCarryNoAck(byteCount) {
		return false
	}
	// the headroom carries it while the introduction is in flight; only once
	// the headroom is used up does a Pack wait at the boundary
	if self.noAckHeadroomCarrier(byteCount) != nil {
		return false
	}
	return self.noAckContractIntroductionPending()
}

// A sequence loop's one lazily armed deadline. The loops wake once per Pack,
// ACK or flight change, and most passes leave their next deadline where it was
// or move it later, so the timer moves only when a pass needs an earlier
// deadline or the armed one has fired. A later deadline keeps the earlier one
// armed; its fire costs the loop one recompute pass, so no deadline is ever
// late.
//
// A channel timer whose channel the loop's blocking select waits on: the
// runtime's fire sends on that channel and wakes the loop directly. A
// time.AfterFunc instead starts a goroutine for every fire (time.goFunc), on
// every send, receive and forward sequence of every client, a provider's
// included, which is scratch no budget counts. The channel's cost is the
// runtime's block and unblock accounting while the loop waits, a heap insert
// or a zombie mark each, paid only by the blocking select: each loop takes
// what is ready without blocking first. Since Go 1.23 a Stop or Reset leaves
// no stale value on the channel, so a wake taken is always the armed
// deadline's or a passed one's, and the channel keeps a fire until the loop
// takes it. One loop goroutine owns it.
type sequenceDeadlineTimer struct {
	timer *time.Timer
	// the armed timer's channel; nil, which never wakes, until the first arm
	wake <-chan time.Time
	// the deadline armed and not yet taken as a wake; zero when none is
	armedDeadline time.Time
	// where the timer census counts the stop of a pending timer
	censusSite TimerCensusSite
}

func newSequenceDeadlineTimer() *sequenceDeadlineTimer {
	return newCensusSequenceDeadlineTimer(TimerCensusSiteSequenceDeadlineTimer)
}

// newSequenceDeadlineTimer for an owner with a timer census site of its own.
func newCensusSequenceDeadlineTimer(site TimerCensusSite) *sequenceDeadlineTimer {
	return &sequenceDeadlineTimer{
		censusSite: site,
	}
}

// Makes the next wake come no later than deadline. Reports whether it moved
// the timer.
//
// A pending timer is never moved. The runtime (Go 1.23+) marks a timer moved
// while it is in a P's timer heap, and once the moved deadline arrives, the
// next scheduler check walks that P's whole heap to re-sort it. A receive
// sequence moves its idle deadline in to the 10 ms ack compression deadline
// on most bursts, so in a server holding a million timers those walks were
// 8-12% of its CPU (server LBALTOPT2 §3.4). A stopped timer only marks itself
// deleted, and the runtime removes deleted timers in batches, so an earlier
// deadline stops the pending timer and arms a new one. A pending channel timer
// stays in the heap of the P its loop last blocked on, as a zombie, after the
// loop wakes, so pending is the test, not blocked. A timer whose fire the loop
// took is in no heap, so Reset only sets it, and the loop's next block adds
// it.
func (self *sequenceDeadlineTimer) armBy(deadline time.Time) bool {
	if !self.armedDeadline.IsZero() && !deadline.Before(self.armedDeadline) {
		return false
	}
	self.armedDeadline = deadline
	if self.timer != nil {
		if !self.timer.Stop() {
			self.timer.Reset(time.Until(deadline))
			return true
		}
		// the stopped pending timer waits in its P's heap until its time or a
		// walk, which the timer census counts; the Reset above meets a timer
		// that fired, in no heap, an insert it does not count
		censusTimerStop(self.censusSite)
	}
	self.timer = time.NewTimer(time.Until(deadline))
	self.wake = self.timer.C
	return true
}

// Records that the loop took a wake: the armed deadline has passed, so the
// next armBy moves the timer.
func (self *sequenceDeadlineTimer) woke() {
	self.armedDeadline = time.Time{}
}

func (self *sequenceDeadlineTimer) stop() {
	if self.timer != nil && self.timer.Stop() {
		censusTimerStop(self.censusSite)
	}
}

func (self *SendSequence) Run() {
	var liveDiagnosticsWake <-chan struct{}
	if self.liveDiagnostics != nil {
		liveDiagnosticsWake = self.liveDiagnostics.wake
	}
	defer self.clearSendHole()
	defer self.windowPacer.close()
	defer self.resetPacingReadyWrite()
	ackWindow := self.ackWindow
	if ackWindow == nil {
		// Directly constructed test sequences may predate constructor-owned ACK
		// state. Keep their historical channel-only handoff semantics; production
		// sequences publish the shared window before they are indexed.
		ackWindow = newSequenceAckWindow()
	}
	var ackWorkerDone chan struct{}
	ackWorkerStarted := false
	defer func() {
		if r := recover(); r != nil {
			self.log.Errorf("[s]%s->%s...%s s(%s) abnormal exit =  %s\n", self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId, r)
			panic(r)
		}
	}()
	defer func() {
		self.endAdmission()
		self.resendCapacityUnavailable.close()
		self.preparedFlightUnavailable.close()
		self.setResendBudgetBound(false)
		if ackWorkerStarted {
			<-ackWorkerDone
		}
		// Cancellation rejects future handoffs. Join the already-admitted
		// caller before contracts, retained identities or pools are released.
		self.ackMutex.Lock()
		self.ackMutex.Unlock()
		self.pendingRecovery = nil
		self.clearPendingEvictions()

		// what callers wrote on the fast path is charged before the contracts
		// report their final counts, and nothing may be written against a
		// sequence that is closing
		self.retireNoAckFastPath()
		self.joinNoAckContractWriters()

		// An announced successor that nothing rode still holds its opening
		// reservation, which no Pack carried and the receiver never counted
		// (FILLFRACTION.md §4). Release it, so the two parties close it with
		// the same count.
		if ahead := self.aheadSendContract; ahead != nil && ahead.openingReserved {
			ahead.openingReserved = false
			ahead.rollbackUnwritten(0)
		}

		// close contract
		for _, sendContract := range self.openSendContracts {
			self.client.ContractManager().CloseContract(
				sendContract.contractId,
				sendContract.ackedByteCount,
				sendContract.unackedByteCount,
			)
			// flush queued contracts for already sent contracts
			// contractKey = ContractKey{
			// 	Destination:       sendContract.path.DestinationMask(),
			// 	IntermediaryIds:   self.intermediaryIds,
			// 	CompanionContract: self.companionContract,
			// 	ForceStream:       self.forceStream,
			// }
			// self.client.ContractManager().FlushContractQueue(contractKey, true)
		}

		// Lifetime pointers must disappear before send-item pool ownership moves.
		self.ackLifetimes.clear()
		self.releaseRetainedSendItems(errors.New("Send sequence closed."))
		if self.resendQueue.budget != nil {
			// The share of a next message ends after the memory it stands for.
			self.resendQueue.budget.endNextMessage(&self.nextMessageTurn)
		}

		self.closeContractMultiRouteWriter()

		if self.session != nil {
			// No explicit close: a closing SendSequence must not tear down
			// the shared session (a concurrent ReceiveSequence may still be
			// using it) and must not emit anything on the wire. A future
			// initiator SendSequence resets the handshake when it resumes.
			self.session.Release()
		}
	}()

	self.prewarmOpeningContract()

	// Production feedback is already published by the receiving caller.
	// Start the historical queue worker only for an explicit legacy channel.
	if self.acks != nil {
		ackWorkerDone = make(chan struct{})
		ackWorkerStarted = true
		go func() {
			defer close(ackWorkerDone)
			HandleError(func() {
				defer func() {
					// Publish the worker cause before its cancellation wakes Run.
					// Ordinary parent/owner cancellation is not a worker failure.
					if self.ctx.Err() == nil {
						self.ackWorkerExited.Store(true)
					}
					self.cancel()
				}()

				for {
					if self.sendBuffer != nil && self.sendBuffer.beforeAckWorkerReceiveForTest != nil {
						self.sendBuffer.beforeAckWorkerReceiveForTest(self.id())
					}
					select {
					case <-self.ctx.Done():
						return
					case ack, ok := <-self.acks:
						if !ok {
							return
						}
						if self.sendBuffer != nil && self.sendBuffer.beforeAckWorkerCoalesceForTest != nil {
							self.sendBuffer.beforeAckWorkerCoalesceForTest(self.id())
						}
						self.coalesceReceivedAck(ackWindow, ack)
					}
				}
			}, self.cancel)
		}()
	}

	if self.logicalLaneBaseSequence != nil {
		// No Pack waits here yet: a data lane's first contract comes before
		// its first Pack (mayCarry).
		if updated, err := self.updateContractOutcome(0); !updated {
			self.classifyContractCreationFailure(err)
			self.endAdmission()
			return
		}
	}
	self.carries.Store(true)

	// The idle, resend and acknowledgement deadlines share one lazily armed
	// timer. This loop passes once per Pack, ACK and flight wake, and a timer
	// re-armed on every pass costs the runtime's timer heap a modify per Pack.
	deadlineTimer := newSequenceDeadlineTimer()
	defer deadlineTimer.stop()
	// The idle close counts from the last activity: the latest pass not
	// started by a timer wake alone, or one that applied feedback. A wake that
	// only recomputes, or an early fire, does not extend the idle period.
	idleSince := time.Now()
	// this sequence's class's (SendBufferSettings.IdleTimeout)
	idleTimeout := self.sendBufferSettings.sequenceIdleTimeout(self.destination, self.encryptionRole, self.logicalLane)
	timerWake := false
	// A counted sequence's idle reclaim (SendBuffer.openSendSequence)
	// and the idle start it last published for it.
	idleReclaim := self.idleReclaim
	envelopes := self.sharedEnvelopes()
	// Set while resendMemoryGrant holds what a queued next message reserved
	// past a root cut.
	nextMessagePasses := false
	// Set while this idle sequence waits for its handshake to end before it is
	// offered to a waiting sender.
	var handshakeEstablished, handshakeCanceled <-chan struct{}
	publishedIdleSince := int64(0)

	scheduler := self.packScheduler
	// FLIGHTGATEFIX §22: when the reliable admission bound first blocks, this
	// records the moment so the wait's duration is charged once.
	reliableAdmissionWaitStart := time.Time{}
	// FLIGHTGATEFIX §23.3: the route generation this sequence last saw, so a
	// change is counted beside the carrier-change writes it produces.
	lastRouteGeneration := uint64(0)
	var memoryCapacityNotify <-chan struct{}
	// This loop's place in the shared lifetime budget's line while retained
	// bytes are what hold it. Sequences of one client share that budget, and a
	// sequence applies its own acknowledgements here: woken by a wake-all, the
	// one whose acknowledgement freed the bytes took them back in the same
	// pass, ahead of every sibling it woke, and so won every release.
	var memoryWaiter *transferMemoryReserveWaiter
	defer func() {
		if memoryWaiter != nil {
			memoryWaiter.abandon()
		}
		if 0 < self.resendMemoryGrant {
			self.resendQueue.budget.Release(self.resendMemoryGrant)
			self.resendMemoryGrant = 0
		}
		if reserve := self.rewriteReserve.Load(); reserve != nil {
			reserve.drain()
		}
	}()
	disposeScheduledPack := func(sendPack *SendPack) {
		err := errors.New("Send sequence closed.")
		sendPack.disposeUnsentGroup(err)
	}
	defer scheduler.Drain(disposeScheduledPack)
	// The teardown owner of each Pack taken from the scheduler for this pass.
	// While serialization runs, a slot owns only the Pack itself: serialization
	// takes the frames and records at its call (see SendPack.serialized).
	var processingPacks [sendPackH1GroupMaxFrames]*SendPack
	defer func() {
		for packIndex, sendPack := range processingPacks {
			if sendPack != nil {
				disposeScheduledPack(sendPack)
				processingPacks[packIndex] = nil
			}
		}
	}()
	var pendingIngress *SendPack
	defer func() {
		if pendingIngress != nil {
			self.groupDequeued(pendingIngress)
			disposeScheduledPack(pendingIngress)
		}
	}()
	defer func() {
		// Those behind a turn that only waits don't wait for this teardown's callbacks.
		if self.nextMessageTurn.waiting {
			self.resendQueue.budget.endNextMessage(&self.nextMessageTurn)
		}
	}()
	packsClosed := false
	drainPreparedCancellation := false
	defer func() {
		// This defer runs before scheduler/retained callbacks and before the
		// cleanup cancellation. More specific owner paths record their cause
		// at the decision itself, including expiry during a blocked write.
		reason := "run_return"
		if packsClosed {
			reason = "packs_closed"
		}
		if self.ctx.Err() != nil {
			reason = "context"
		}
		if self.ackWorkerExited.Load() {
			reason = "ack_worker_exit"
		}
		self.recordSendSequenceExit(reason, nil, time.Time{}, nil)
	}()
	// Closes this counted sequence for a sender waiting for its place, as its
	// idle timeout would and on the same conditions. Packs already handed over
	// and not yet taken hold it too: a close now would fail them unsent.
	closeIdle := func(checkpointId uint64) bool {
		return self.resendQueue.Len() == 0 && scheduler.Len() == 0 && len(self.packs) == 0 &&
			(self.protocolPacks == nil || len(self.protocolPacks) == 0) &&
			self.tunnelPacks.Len() == 0 && self.idleCondition.Close(checkpointId)
	}
	reclaimed := func() {
		if self.logicalLaneBaseSequence != nil {
			self.sendBuffer.dataLaneClosedEarly(self.id(), idleSince)
		}
		self.recordSendSequenceExit("idle_reclaim", nil, time.Time{}, nil)
		if self.log.V(1).Enabled() {
			self.log.Infof("[s]%s->%s...%s s(%s) exit idle reclaim\n", self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId)
		}
	}
	drainPacks := func() {
		for !packsClosed {
			select {
			case sendPack, ok := <-self.packs:
				if !ok {
					packsClosed = true
					return
				}
				self.groupDequeued(sendPack)
				scheduler.Push(sendPack)
			default:
				return
			}
		}
	}
	// This is registered after the scheduler/raw Pack cleanup defers. Delivery
	// feedback accepted before cancellation settles before those later owners
	// receive a canceled/closed result; callbacks run without ackMutex held.
	defer func() {
		self.endAdmission()
		if ackWorkerStarted {
			<-ackWorkerDone
		}
		self.ackMutex.Lock()
		self.ackMutex.Unlock()
		self.finishAcceptedAcknowledgements(ackWindow)
	}()
sendSequenceLoop:
	for {
		flightPolicy := self.transferFlightPolicy()
		if flightPolicy.generation != lastRouteGeneration {
			if lastRouteGeneration != 0 {
				self.client.routeGenerationChangeCount.Add(1)
			}
			lastRouteGeneration = flightPolicy.generation
			// the same channel need not be the same carrier in a new
			// generation, and a retired carrier's recovery belongs to
			// scheduleRetiredReliableCarrierRecovery (FLIGHTGATEFIX §26.2)
			self.resetLaneAcks(flightPolicy.generation)
			self.rebaseSendHole(time.Now())
		}
		self.flowIsolation.Store(flightPolicy.flowIsolation)
		flightPolicyChanged := self.flightController.applyPolicy(flightPolicy)
		if flightPolicyChanged {
			self.client.observeUnreliableFlight(self.flightController)
		}

		// A paced write may have yielded at a renewed ACK deadline. Retire
		// that due ownership before an old pending SACK is consumed as fresh
		// progress; pending cumulative delivery still wins in the lifetime index.
		if self.ackTimeoutDisposition.Load() == sendAckTimeoutRetained {
			if err := self.retireAckLifetimes(time.Now()); err != nil {
				return
			}
		}

		// Capture receiver withdrawals before their causally preceding ACKs.
		evictionBatch := self.takePendingEvictions()
		if self.sendBuffer != nil && self.sendBuffer.afterTakePendingEvictionsForTest != nil {
			self.sendBuffer.afterTakePendingEvictionsForTest(self.id())
		}
		// apply the acks
		ackSnapshot := ackWindow.Snapshot(true)
		ackUpdated := 0 < ackSnapshot.ackUpdateCount || 0 < len(ackSnapshot.selectiveAcks)
		self.applyAcceptedAckSnapshot(ackSnapshot)
		// A recovery request is not delivery and is never processed by close.
		for messageId, ack := range ackSnapshot.contractMissingAcks {
			self.receiveContractMissing(messageId, ack.missingContractId)
		}
		self.observeSendHole(ackSnapshot, time.Now())
		if self.sendBuffer != nil && self.sendBuffer.afterApplyAckSnapshotForTest != nil {
			self.sendBuffer.afterApplyAckSnapshotForTest(self.id())
		}

		if pendingIngress != nil {
			self.groupDequeued(pendingIngress)
			scheduler.Push(pendingIngress)
			pendingIngress = nil
		}
		if 0 < self.tunnelPacks.Len() {
			var between func()
			if hook := self.sendBufferSettings.betweenTunnelPackReadsForTest; hook != nil {
				between = func() { hook(self.id()) }
			}
			waiting, closed := self.tunnelPacks.takeAfter(self.packs, between)
			packsClosed = packsClosed || closed
			for _, sendPack := range waiting {
				self.groupDequeued(sendPack)
				scheduler.Push(sendPack)
			}
		}
		select {
		case <-self.preparedHandoffWake:
			drainPreparedCancellation = true
		default:
		}
		if drainPreparedCancellation {
			// Admission slots still bound every drained owner. Cancellation
			// must reach a queued prepared Pack even behind a full flight window.
			drainPacks()
		}
		// Only after a cancellation: many Packs may wait, and all would be asked.
		for drainPreparedCancellation || scheduler.canceledArrived {
			canceled := scheduler.TakeCanceled()
			if canceled == nil {
				drainPreparedCancellation, scheduler.canceledArrived = false, false
				break
			}
			canceled.disposeUnsentGroup(errPreparedSendCanceled)
		}
		if flightPolicy.flowIsolation || self.packAdmission != nil {
			// A newly active flow has its turn only once it is in the scheduler.
			// Admission slots bound what waits here and in the channel together.
			drainPacks()
		}

		// what callers wrote on the fast path since the last pass is charged
		// here, before anything reads the contracts, and what they may write
		// against next is published after (THROUGHPUTFIX §38.12)
		fastPathCharged := self.applyNoAckFastPathAccountingReporting()
		self.publishNoAckFastPath()
		// fast-path writes are charged only here, so this is where they can
		// bring the current contract's successor due, and its announcement
		// (FILLFRACTION.md); a debit on this goroutine announces for itself
		self.maybeRequestSuccessorContract(0)
		if fastPathCharged || self.aheadSendContractMissed {
			self.maybeAnnounceContractAhead()
		}
		// a no-acknowledgement switch's activation, behind the Pack that
		// switched, or retried when its first try found no room
		self.maybeSendContractActivation()

		sendTime := time.Now()
		if !timerWake || ackUpdated {
			idleSince = sendTime
		}
		timerWake = false
		if err := self.retireAckLifetimes(sendTime); err != nil {
			return
		}
		if self.retainedDestinationSilent(sendTime) {
			return
		}
		// before the recovery scans, so an evicted item is due on this pass
		self.applyPendingEvictions(evictionBatch)
		if flightPolicyChanged {
			self.scheduleRetiredReliableCarrierRecovery(sendTime)
		}
		if ackUpdated && self.scheduleSelectiveAckRecoveryAfterFeedback(sendTime) {
			self.client.unreliableFlightGapCount.Add(1)
			self.client.observeUnreliableFlight(self.flightController)
		}
		var timeout time.Duration

		idle := self.resendQueue.Len() == 0
		if idle {
			timeout = idleTimeout
		} else {
			var written bool
			timeout, written = self.startEarlyResend(sendTime, self.sendBufferSettings.AckTimeout)
			if written {
				continue sendSequenceLoop
			}

			for {
				item := self.resendQueue.PeekFirst()
				if selected := self.selectedRecoveryItem(); selected != nil {
					item = selected
				}
				if item == nil {
					break
				}

				// Once an item has traversed an unreliable payload carrier, retain
				// that longer recovery lifetime even if routes reform before its
				// acknowledgement. A later unreliable generation may extend an item
				// that began on a reliable route; no transition may shorten it.
				item.ackTimeout = max(
					item.ackTimeout,
					self.ackTimeoutForPolicy(item.unreliableRecoveryPolicy()),
				)
				self.ackLifetimes.update(item)
				retainPastAckTimeout := item.acks.retainPastAckTimeout()
				// the lifetime the index judges, head progress and the
				// window's link evidence included (ackLifetimeDeadline)
				itemAckTimeout := self.ackLifetimeDeadline(item, sendTime).Sub(sendTime)
				if self.sendBuffer != nil && self.sendBuffer.forceAckTimeoutForTest != nil &&
					self.sendBuffer.forceAckTimeoutForTest(self.id()) {
					itemAckTimeout = 0
				}
				if itemAckTimeout <= 0 && !retainPastAckTimeout {
					delivered, renewedDeadline := self.pendingAckLifetime(item)
					if delivered || renewedDeadline.After(sendTime) {
						// Feedback arrived after this iteration's snapshot. Apply
						// it through the ordinary owner path before scanning again:
						// index removal alone cannot retire callbacks/credit/pools.
						continue sendSequenceLoop
					}
					if self.ackLifetimeDisposition(item, sendTime.Add(itemAckTimeout)) == errSendAckLifetime {
						self.expireSendItem(item, sendTime)
						continue sendSequenceLoop
					}
					// With no retained promise, preserve ordinary sequence retirement.
					if self.log.V(1).Enabled() {
						self.log.Infof(
							"[s]%s->%s...%s s(%s) exit ack timeout (%s) seq=%d sends=%d head=%t full_contract=%t compact_contract=%t promoted=%t selective=%t recovery=%d policy_limited=%t flight_limited=%t transport_write=%t pending=%d\n",
							self.client.ClientTag(),
							self.contractIntermediaryIds(),
							self.destination,
							self.contractMultiRouteWriterAlias.StreamId,
							item.ackTimeout,
							item.sequenceNumber,
							item.sendCount,
							item.head,
							item.hasContractFrame,
							item.contractId != nil && !item.hasContractFrame,
							item.promotedHead,
							item.selectiveAcked,
							item.recoveryKind,
							flightPolicy.limited,
							self.flightController.limited,
							item.transportWriteObserved,
							self.resendQueue.Len(),
						)
					}
					return
				}
				if !retainPastAckTimeout && itemAckTimeout < timeout {
					timeout = itemAckTimeout
				}
				if self.sendBuffer != nil && self.sendBuffer.forceResendForTest != nil &&
					self.sendBuffer.forceResendForTest(self.id()) {
					item.resendTime = sendTime
				}

				if sendTime.Before(item.resendTime) {
					itemResendTimeout := item.resendTime.Sub(sendTime)
					if itemResendTimeout < timeout {
						timeout = itemResendTimeout
					}
					break
				}
				var selection sendRecoverySelection
				if self.pendingRecovery != nil {
					if self.selectedRecoveryItem() != item {
						continue sendSequenceLoop
					}
					selection = *self.pendingRecovery
					self.pendingRecovery = nil
				} else {
					var outcome sendRecoverySelectionOutcome
					var err error
					selection, outcome, err = self.selectDueRecovery(item, sendTime, flightPolicy, ackWindow)
					if err != nil {
						return
					}
					if outcome == sendRecoverySelectionFeedback {
						continue sendSequenceLoop
					}
					if outcome == sendRecoverySelectionDeferred {
						continue
					}
				}
				// ACK preemption and item-local expiry return to this same
				// owner boundary before another original is admitted.
				self.writeSelectedRecovery(item, selection)
				continue sendSequenceLoop
			}
		}

		checkpointId := self.idleCondition.Checkpoint()

		if memoryCapacityNotify != nil {
			select {
			case <-memoryCapacityNotify:
				memoryCapacityNotify = nil
			default:
			}
		}
		if memoryWaiter != nil {
			select {
			case <-memoryWaiter.ready:
				self.resendMemoryGrant += memoryWaiter.byteCount
				memoryWaiter = nil
			default:
			}
		}
		minimumRetainedByteCount := ByteCount(0)
		if self.resendQueue.lifetimeBudget {
			minimumRetainedByteCount = (&sendItem{}).retainedMemoryByteCount(
				self.retainedSendFrameByteCount(0, 0), 0, self.sendBufferSettings.ProtocolVersion < 2)
		}
		windowEstimate := self.sendWindowEstimate(sendTime)
		if self.uploadRoom != nil {
			_, usedByteCount := self.resendQueue.QueueSize()
			self.uploadRoom.usedByteCount.Store(usedByteCount)
		}
		resendCapacity, resendWindowAdmits := self.resendQueue.canAddOutcome(
			0,
			minimumRetainedByteCount,
			windowEstimate.Window,
			0,
		)
		// the window admits what the shared pool has no room for
		resendBudgetRefused := resendWindowAdmits && !resendCapacity
		if !resendCapacity && 0 < self.resendMemoryGrant &&
			minimumRetainedByteCount <= self.resendQueue.budget.Available()+self.resendMemoryGrant {
			// The bytes reserved for this loop's turn are headroom only it can use.
			resendBudgetRefused = false
			resendCapacity = self.resendQueue.preparedWindowAvailable(self.sendWindowEstimate(sendTime).Window)
		}
		self.observeRouteStall(sendTime)
		// FLIGHTGATEFIX §22: a reliable lane may hold what it has shown it
		// can carry. Beyond that the queue only adds delay, the scaled timer
		// fires on depth rather than on loss, and the whole window is
		// rewritten against a lane that is still delivering.
		reliableAdmission := self.reliableAdmissionAvailable(flightPolicy, sendTime)
		if !reliableAdmission {
			if reliableAdmissionWaitStart.IsZero() {
				reliableAdmissionWaitStart = sendTime
				self.client.reliableAdmissionWaitCount.Add(1)
			}
		} else if !reliableAdmissionWaitStart.IsZero() {
			self.client.reliableAdmissionWaitNanos.Add(
				uint64(sendTime.Sub(reliableAdmissionWaitStart)),
			)
			reliableAdmissionWaitStart = time.Time{}
		}
		// Do not refill ahead of a fixed, already-passed recovery cohort.
		// Protocol and genuine NoAck selection below keep their existing path.
		cohortAdmission := !self.fifoRepair.admission.set
		if !cohortAdmission {
			if memoryWaiter != nil {
				memoryWaiter.abandon()
				memoryWaiter = nil
			}
			if self.resendMemoryGrant > 0 {
				self.resendQueue.budget.Release(self.resendMemoryGrant)
				self.resendMemoryGrant = 0
			}
		}
		resendCapacity = resendCapacity && reliableAdmission && cohortAdmission
		// Bytes that a queued next message reserved past a root cut are for it
		// alone: nothing else enters beside it.
		nextMessagePasses = nextMessagePasses && 0 < self.resendMemoryGrant
		// The line bounds what is written, not who comes in: here the connections
		// take turns, at a closed gate they do not. Each has what its next message
		// can take, so the rest of a download waits outside as at a closed gate.
		senderCapacity, flowPackCount := resendCapacity, 0
		if window := windowEstimate.windowBeforeLine; 0 < window {
			flowPackCount, _ = self.readyDrainChunkLimits(flightPolicy)
			if !resendCapacity && reliableAdmission && cohortAdmission {
				senderCapacity, _ = self.resendQueue.canAddOutcome(0, minimumRetainedByteCount, window, 0)
			}
		}
		self.packAdmission.limitFlows(flowPackCount)
		self.resendCapacityUnavailable.Store(!senderCapacity || nextMessagePasses)
		self.publishNextMessageOffer(resendBudgetRefused && reliableAdmission && cohortAdmission)
		preparedFlightAvailable := reliableAdmission && cohortAdmission &&
			self.resendQueue.preparedWindowAvailable(self.sendWindowEstimate(sendTime).Window)
		self.preparedFlightUnavailable.Store(!preparedFlightAvailable)
		self.observeImmediateCapacityWait(scheduler, sendTime)
		// The unreliable flight only gates admission while no reliable carrier
		// can take the overflow; otherwise a full flight is written reliable-only
		// (see writeMaybeWrappedBytes) instead of stalling the sequence.
		flightGates := self.unreliableFlightGates(flightPolicy)
		flightEligible := func(sendPack *SendPack) bool {
			return self.immediateSendAvailable(sendPack, sendTime) && scheduler.canPassTcpLifecycle(sendPack) && (sendPack.NoBudget || flightPolicy.flowIsolation &&
				self.noAckPackCanBypassRecoveryAdmission(sendPack) ||
				!flightGates ||
				self.flightController.canSendForKey(sendPack.schedulingKey))
		}
		// FILLFRACTION.md: a no-acknowledgement Pack waiting at a contract
		// boundary for the receiver to acknowledge its next contract is passed
		// over. No-acknowledgement data is unordered, so what is behind it may
		// go first; it is taken once the introduction is acknowledged, or once
		// its caller's budget has run out, for the deadline to drop.
		held := func(candidate *SendPack) bool {
			// Already-unordered pure TCP feedback, and a SYN-ACK, which its own
			// flow cannot pass, own no sequence-space dependency of another
			// flow. Their separate receipt count cannot hold eligible DATA.
			// DATA that asks for immediate delivery is not passed: it is no
			// barrier in its flow, so later DATA of the flow would overtake it.
			if (candidate.pureTcpAck || candidate.tcpOrderBarrier) && !self.immediateSendAvailable(candidate, sendTime) {
				return true
			}
			// Nor can what may not pass a held Pack of its own flow, such as the
			// FIN after a held acknowledgement. In turn order a Pack is met
			// behind another of its flow only when that one is held.
			if !scheduler.canPassTcpLifecycle(candidate) {
				return true
			}
			if !self.noAckPackHeldAtContract(candidate, sendTime) {
				return false
			}
			self.markNoAckContractHeld(candidate)
			return true
		}
		sendEligible := func(sendPack *SendPack) bool {
			return self.immediateSendAvailable(sendPack, sendTime) && scheduler.canPassTcpLifecycle(sendPack) && (sendPack.NoBudget || self.noAckPackCanBypassRecoveryAdmission(sendPack) ||
				(resendCapacity || preparedFlightAvailable && self.preparedPackFits(sendPack)) &&
					self.retainedSendPackFits(sendPack) &&
					(!flightGates || self.flightController.canSendForKey(sendPack.schedulingKey)))
		}
		var sendPack *SendPack
		bypassedRecoveryAdmission := false
		if !cohortAdmission {
			// A Pack already admitted before this hold keeps its absolute
			// caller deadline, even though it is no longer write-eligible.
			sendPack = scheduler.TakeUnorderedEligible(func(candidate *SendPack) bool {
				return !candidate.deadline.IsZero() && candidate.deadline.Before(sendTime)
			})
		}
		if sendPack == nil {
			if flightPolicy.flowIsolation {
				ordinaryFlightAvailable := self.flightController.canSend()
				fifoHead := scheduler.FifoHead()
				sendPack = scheduler.TakeEligible(held, sendEligible)
				if sendPack != nil {
					bypassedRecoveryAdmission =
						self.noAckPackCanBypassRecoveryAdmission(sendPack) &&
							(!resendCapacity || !ordinaryFlightAvailable)
					if fifoHead != nil && sendPack != fifoHead {
						self.client.unreliableFlowIsolationBypassCount.Add(1)
					}
					if !bypassedRecoveryAdmission && !ordinaryFlightAvailable {
						self.client.unreliableFlowReserveSelectionCount.Add(1)
					}
				}
			} else if resendCapacity {
				sendPack = scheduler.TakeInTurn(held, func(candidate *SendPack) bool {
					return flightEligible(candidate) &&
						(self.noAckPackCanBypassRecoveryAdmission(candidate) || self.retainedSendPackFits(candidate))
				})
			} else {
				// Capacity is unavailable, and a no-acknowledgement pack does not
				// need it: it will never enter the resend queue, so the bound it is
				// waiting behind is one it can never occupy. The flow-isolated
				// branch above already selects on that basis; without isolation the
				// whole selection used to be gated on capacity, so a pack that
				// could progress waited on packs that could not. That is the other
				// half of the same composition defect admission had
				// (THROUGHPUTFIX §38.11).
				sendPack = scheduler.TakeInTurn(held, func(candidate *SendPack) bool {
					return (candidate.NoBudget || self.noAckPackCanBypassRecoveryAdmission(candidate) ||
						preparedFlightAvailable && self.preparedPackFits(candidate)) &&
						flightEligible(candidate)
				})
				bypassedRecoveryAdmission = sendPack != nil && self.noAckPackCanBypassRecoveryAdmission(sendPack)
			}
		}
		if sendPack == nil {
			sendPack = scheduler.TakeUnorderedEligible(func(candidate *SendPack) bool {
				return (candidate.NoBudget || self.resendQueue.lifetimeBudget &&
					self.noAckPackCanBypassRecoveryAdmission(candidate)) && flightEligible(candidate)
			})
			// A reliable protocol original keeps its normal contract/ACK path.
			// Only a genuine NoAck bypass suppresses contract promotion.
			bypassedRecoveryAdmission = sendPack != nil && self.noAckPackCanBypassRecoveryAdmission(sendPack)
		}
		passesLine := false
		if sendPack == nil && senderCapacity && !resendCapacity && !nextMessagePasses {
			// only the line's bound is used up
			sendPack = scheduler.TakePastTurn(held, func(candidate *SendPack) bool {
				return flightEligible(candidate) && self.passesWindowLine(candidate, windowEstimate.Window) &&
					self.retainedSendPackFits(candidate)
			})
			passesLine = sendPack != nil
		}
		// The Pack that the memory is for when nothing could be taken: the one
		// that is written next.
		memoryHead := func(nothingInFlight bool) *SendPack {
			if !flightPolicy.flowIsolation {
				return scheduler.nextInTurn(func(candidate *SendPack) bool {
					// as in fifoBudgetHead
					return nothingInFlight && candidate.NoBudget || held(candidate)
				})
			}
			if nothingInFlight {
				return scheduler.fifoBudgetHead()
			}
			return scheduler.FifoHead()
		}
		if sendPack == nil && self.resendQueue.lifetimeBudget {
			if self.reserveNextRawGroup(memoryHead(true)) {
				nextMessagePasses = true
				continue
			}
			// A charged raw group must not hold the very memory its serializer
			// awaits. Dispose only its unmaterialized range, never its prefix.
			unfunded := scheduler.TakeUnorderedEligible(func(candidate *SendPack) bool {
				return self.unfundedRawGroup(candidate)
			})
			if unfunded != nil {
				unfunded.disposeUnsentGroup(unfunded.dispositionRange(unfunded.groupFrameIndex, len(unfunded.Frames)).capacityError(ErrSendPackNotAdmitted))
				continue
			}
		}
		if sendPack != nil {
			// a wait the budget alone held ends at the next selection
			self.setResendBudgetBound(false)
			if self.liveDiagnostics != nil && self.liveDiagnostics.requested.Load() {
				self.publishSendLiveSnapshot("ready", time.Now(), false)
			}
			// The caller's budget is absolute, so a pack that waited longer
			// than the caller was willing to wait is dropped here and counted,
			// rather than waiting in the scheduler with no bound at all —
			// which is what it did before, because the caller's timeout
			// covered admission only (THROUGHPUTFIX §38.12).
			if !sendPack.deadline.IsZero() && sendPack.deadline.Before(sendTime) {
				self.client.sendPackDeadlineDropCount.Add(1)
				if !sendPack.Ack {
					self.client.sendNoAckDiscardCount.Add(1)
					if sendPack.contractHeld {
						// it waited at a contract boundary for an
						// introduction that came too late (FILLFRACTION.md)
						self.client.noAckContractExpiredCount.Add(1)
					}
				}
				expiryErr := ErrSendPackNotAdmitted
				if !sendPack.logicalGroup {
					// Only a singleton proves that no earlier chunk was sent.
					expiryErr = errSendPackExpiredUnwritten
				}
				sendPack.disposeUnsentGroup(expiryErr)
				continue
			}
			self.currentPackDeadline = sendPack.deadline
			self.currentPackGoesFirst = sendPack.goesFirst
			self.currentLineFlow = 0
			if self.client.windowsBoundByLine.Load() {
				if !sendPack.NoBudget {
					self.currentLineFlow = sendPack.schedulingKey.windowLineFlow()
				}
				if senderCapacity && !resendCapacity {
					self.currentLineFlow |= windowLineFlowPassed
				}
			}
			processingPacks[0] = sendPack
			// The first selected Pack is the earliest point at which opening a
			// destination writer is useful. Refresh its carrier policy here so the
			// first H1 burst receives the H1 ready-drain bound; an H3/mixed first
			// burst still receives the conservative bound and flight policy.
			if self.contractMultiRouteWriter == nil && self.sendBuffer != nil {
				self.openContractMultiRouteWriter()
				flightPolicy = self.transferFlightPolicy()
				self.flowIsolation.Store(flightPolicy.flowIsolation)
				if self.flightController.applyPolicy(flightPolicy) {
					self.client.observeUnreliableFlight(self.flightController)
				}
			}
			// Returns a Pack that was taken and could not be written.
			putBack := func(sendPack *SendPack) {
				if flightPolicy.flowIsolation {
					scheduler.PushFront(sendPack)
					scheduler.returnTurn(sendPack)
				} else {
					scheduler.PutBack(sendPack)
				}
			}
			processPack := func() bool {
				if sendPack.logicalGroup {
					complete, success, deferForRecoveryAdmission :=
						self.processLogicalGroupChunk(
							sendPack,
							bypassedRecoveryAdmission,
							flightPolicy,
						)
					if deferForRecoveryAdmission {
						putBack(sendPack)
						processingPacks[0] = nil
						return !packsClosed
					}
					if !complete {
						// Physical chunks may rotate between active flows, but the
						// remaining cursor stays ahead of later groups in this flow.
						// Requeueing at the tail stripes one TCP stream's segments
						// across independently admitted provider-return groups.
						scheduler.PushFront(sendPack)
						scheduler.EndTurn(sendPack.schedulingKey)
					}
					processingPacks[0] = nil
					return success && !packsClosed
				}

				sendPacks := [sendPackH1GroupMaxFrames]*SendPack{sendPack}
				sendPackCount := 1
				frameCount := len(sendPack.frameList())
				messageByteCount := sendPack.serializedMessageByteCount()
				maxFrames, maxMessageByteCount := self.readyDrainChunkLimits(flightPolicy)

				// H3's explicit flow reserve needs same-flow coalescing. Carriers
				// without that reserve go on with the flows next in turn. H1 drains
				// only Packs that are already ready; it never waits to fill a batch,
				// so a sparse request or TCP ACK keeps its original latency.
				for !bypassedRecoveryAdmission && !passesLine &&
					sendPackCount < len(sendPacks) &&
					frameCount < maxFrames {
					var nextSendPack *SendPack
					// It stays in the scheduler until it is known to join.
					nextQueued := false
					if flightPolicy.flowIsolation {
						drainPacks()
						nextSendPack = scheduler.nextInFlow(sendPack.schedulingKey)
						nextQueued = nextSendPack != nil
					} else {
						if self.packAdmission != nil {
							drainPacks()
						}
						nextSendPack = scheduler.nextToJoin(sendPack.schedulingKey, held)
						nextQueued = nextSendPack != nil
						// What waits in the scheduler came before what is in the
						// channel, also when none of it can join.
						if nextSendPack == nil && self.packAdmission == nil && scheduler.Len() == 0 {
							select {
							case queuedSendPack, ok := <-self.packs:
								if !ok {
									packsClosed = true
								} else {
									self.groupDequeued(queuedSendPack)
									nextSendPack = queuedSendPack
								}
							default:
							}
						}
					}
					if nextSendPack == nil {
						break
					}
					if !nextQueued {
						processingPacks[sendPackCount] = nextSendPack
					}
					nextFrameCount := len(nextSendPack.frameList())
					nextMessageByteCount := messageByteCount + nextSendPack.serializedMessageByteCount()
					contractSafe := self.client.ContractManager().SendNoContract(self.destination) ||
						(self.sendContract != nil &&
							self.sendContractAcked &&
							0 < len(self.sendItems) &&
							self.sendContractCanUpdate(nextMessageByteCount))
					// A logical group serializes only through processLogicalGroupChunk,
					// which reports its range disposition before the write and checks
					// that the group is still current. Coalesced here, it would reach
					// the wire with neither.
					compatible := !nextSendPack.logicalGroup &&
						sendPack.DeliverImmediately == nextSendPack.DeliverImmediately &&
						sendPack.NoBudget == nextSendPack.NoBudget &&
						sendPack.Ack == nextSendPack.Ack &&
						sendPack.ForceUnwrapped == nextSendPack.ForceUnwrapped &&
						frameCount+nextFrameCount <= maxFrames &&
						nextMessageByteCount <= maxMessageByteCount &&
						contractSafe
					if compatible && !sendPack.NoBudget && self.resendQueue.lifetimeBudget && self.resendQueue.budget != nil {
						probe := sendItem{}
						if sendPackBatchMaxFrames < sendPackCount+1 {
							// Charge the bounded callback overflow without allocating it.
							probe.acks.overflow = &sendAckSetOverflow{}
						}
						requiredByteCount := probe.retainedMemoryByteCount(self.retainedSendFrameByteCount(
							nextMessageByteCount, frameCount+nextFrameCount), frameCount+nextFrameCount,
							self.sendBufferSettings.ProtocolVersion < 2)
						budget := self.resendQueue.budget
						freeByteCount := budget.Available() + self.resendMemoryGrant
						// what they have paid already counts too (reservePreparedMemory)
						compatible = requiredByteCount <= freeByteCount ||
							requiredByteCount <= freeByteCount+nextSendPack.preparedMemoryBytes(budget)+
								preparedMemoryByteCount(sendPacks[:sendPackCount], budget)
					}
					if compatible {
						if nextQueued {
							scheduler.take(held, nextSendPack)
							processingPacks[sendPackCount] = nextSendPack
						}
						sendPacks[sendPackCount] = nextSendPack
						sendPackCount += 1
						frameCount += nextFrameCount
						messageByteCount = nextMessageByteCount
					} else {
						if !nextQueued {
							scheduler.PushFront(nextSendPack)
							processingPacks[sendPackCount] = nil
						}
						break
					}
				}

				schedulingKey := sendPack.schedulingKey
				if !flightPolicy.flowIsolation {
					// A cross-flow Pack has no exact flow identity. Keep this local
					// metadata invalid if the carrier later changes generations.
					schedulingKey = sendSchedulingKey{}
				}

				// Messages smaller than MinMessageByteCount are still charged at
				// that minimum by the contract implementation.
				contractUpdated := false
				deferForRecoveryAdmission := false
				var contractErr error
				if sendPackCount == 1 {
					self.currentPreparedHandoff = sendPack.ackRecord().preparedHandoff()
				}
				heldAtContract := false
				if bypassedRecoveryAdmission {
					contractUpdated, deferForRecoveryAdmission, contractErr =
						self.updateContractWithoutAckPromotionOutcome(messageByteCount)
				} else if !sendPack.Ack {
					// it advances the contract itself and is never promoted to
					// (FILLFRACTION.md)
					contractUpdated, heldAtContract, contractErr =
						self.updateContractNoAckAdvanceOutcome(messageByteCount)
					deferForRecoveryAdmission = heldAtContract
				} else {
					contractUpdated, contractErr = self.updateContractOutcome(messageByteCount)
				}
				self.currentPreparedHandoff = nil
				if contractUpdated {
					// A contract wait may have replaced the carrier generation.
					envelopePolicy := self.transferFlightPolicy()
					chunkSettings := self.chunkSettings()
					lostKnownH1 := chunkSettings.knownH1Enabled(flightPolicy) && !chunkSettings.knownH1Enabled(envelopePolicy)
					currentFrames, currentBytes := self.readyDrainChunkLimits(envelopePolicy)
					checkEnvelope := envelopePolicy.h1Only && envelopePolicy.h1MaxMessageByteCount > 0
					if lostKnownH1 || checkEnvelope {
						originalMessageByteCount := messageByteCount
						for {
							var frameValues [sendPackH1GroupMaxFrames]*protocol.Frame
							frames := sendPack.frameList()
							if sendPackCount > 1 {
								frames = frameValues[:0]
								for packIndex := range sendPackCount {
									frames = append(frames, sendPacks[packIndex].frameList()...)
								}
							}
							fitsPolicy := !lostKnownH1 || sendPackCount == 1 ||
								(frameCount <= currentFrames && messageByteCount <= currentBytes)
							fitsEnvelope := !checkEnvelope || self.h1FramesEnvelopeFits(frames, envelopePolicy.h1MaxMessageByteCount)
							if fitsPolicy && fitsEnvelope {
								break
							}
							if sendPackCount == 1 {
								self.rollbackUnwrittenContractDebit(originalMessageByteCount)
								sendPack.disposeUnsentGroup(newUnwrittenSendPackError(errSendPackH1Envelope))
								processingPacks[0] = nil
								return !packsClosed
							}
							// Restore tails in reverse insertion order; each keeps its
							// original raw owner and independent completion records.
							sendPackCount -= 1
							tail := sendPacks[sendPackCount]
							frameCount -= len(tail.frameList())
							messageByteCount -= tail.serializedMessageByteCount()
							if tail.schedulingKey == sendPack.schedulingKey {
								// the flow's turn goes to what is written now
								scheduler.PushFront(tail)
								scheduler.EndTurn(tail.schedulingKey)
							} else {
								putBack(tail)
							}
							processingPacks[sendPackCount] = nil
							sendPacks[sendPackCount] = nil
						}
						self.reduceUnwrittenContractDebit(originalMessageByteCount, messageByteCount)
					}
					if bypassedRecoveryAdmission {
						self.client.unreliableNoAckAdmissionBypassCount.Add(1)
					}
					// Admitted data keeps its original Packs until the post-contract
					// aggregate reservation has actually succeeded.
					var frameValues [sendPackH1GroupMaxFrames]*protocol.Frame
					frames := sendPack.frameList()
					if sendPackCount > 1 {
						frames = frameValues[:0]
						for packIndex := range sendPackCount {
							frames = append(frames, sendPacks[packIndex].frameList()...)
						}
					}
					var acks sendAckSet
					var noAckSends noAckSendSet
					for packIndex := range sendPackCount {
						acks.add(sendPacks[packIndex].ackRecord())
						noAckSends.add(sendPacks[packIndex].noAckRecord())
					}
					ownRecords := true
					defer func() {
						if ownRecords {
							returnSendAckSetOverflow(acks.overflow)
							returnNoAckSendSetOverflow(noAckSends.overflow)
						}
					}()
					item, effectiveAck, groupMemoryBytes, prepareErr := self.prepareSendItem(
						frames, acks, sendPack.Ack, nil, sendGroupDisposition{}, true,
					)
					if item != nil {
						item.lineFlow = self.currentLineFlow
					}
					if prepareErr != nil {
						self.rollbackUnwrittenContractDebit(messageByteCount)
						if self.ctx.Err() == nil && (errors.Is(prepareErr, errPreparedSendCanceled) ||
							errors.Is(prepareErr, errPreparedSendMemoryUnavailable) ||
							sendPack.Ack && errors.Is(prepareErr, ErrSendPackNotAdmitted)) {
							// Each goes to the front: restore every original in
							// reverse order so no same-flow member crosses its sibling.
							// Offered again by its sender instead, one would come behind
							// those of its flow that wait here. Only a Pack whose sender
							// canceled it ends.
							for packIndex := sendPackCount - 1; packIndex >= 0; packIndex-- {
								if sendPacks[packIndex].ackRecord().preparedHandoff().cancellationRequested() {
									sendPacks[packIndex].disposeUnsentGroup(errPreparedSendCanceled)
								} else {
									putBack(sendPacks[packIndex])
								}
								processingPacks[packIndex] = nil
							}
							return !packsClosed
						}
						// Disposal ends these Packs only, as the taking serializer's
						// refusal did. A canceled sequence still finishes this
						// iteration, so its next drain cleanup-receives what is queued.
						// None has a message number yet: each error says that its
						// message never left, so its sender may send it again.
						prepareErr = newUnwrittenSendPackError(prepareErr)
						if !sendPack.Ack && self.client != nil {
							self.client.sendNoAckDiscardCount.Add(uint64(noAckSends.count))
						}
						for packIndex := range sendPackCount {
							sendPacks[packIndex].disposeUnsentGroup(prepareErr)
							processingPacks[packIndex] = nil
						}
						return !packsClosed
					}
					ownPreparedItem := true
					defer func() {
						if ownPreparedItem {
							item.acks = sendAckSet{}
							self.returnSendItem(item)
						}
					}()
					if !sendPack.Ack && self.client != nil {
						self.client.sendNoAckWriteCount.Add(1)
					}
					// Serialization takes every frame and record at the call,
					// on its refusal and an unwinding write too, so the slots
					// keep only the Packs until their release below.
					for packIndex := range sendPackCount {
						sendPacks[packIndex].serialized = true
					}
					ownRecords, ownPreparedItem = false, false
					self.sendPreparedWithSetContractDisposition(
						frames, item, noAckSends, effectiveAck, false,
						sendPack.ForceUnwrapped, schedulingKey, nil,
						sendGroupDisposition{}, groupMemoryBytes,
					)
					for packIndex := range sendPackCount {
						sendPacks[packIndex].releaseRaw()
						processingPacks[packIndex] = nil
					}
					return !packsClosed
				}
				if deferForRecoveryAdmission {
					// a hold only ever meets a lone Pack, since coalescing
					// needs an acknowledged contract with room, but every
					// Pack taken goes back, in order
					for packIndex := sendPackCount - 1; 0 <= packIndex; packIndex-- {
						if heldAtContract {
							self.markNoAckContractHeld(sendPacks[packIndex])
						}
						putBack(sendPacks[packIndex])
						processingPacks[packIndex] = nil
					}
					return !packsClosed
				}

				err := contractErr
				if !errors.Is(contractErr, errPreparedSendCanceled) {
					// Every current coalesced Pack still precedes serialization;
					// retained siblings and later teardown keep their own errors.
					err = newUnwrittenSendPackError(self.classifyContractCreationFailure(contractErr))
				}
				sequenceContinues := !packsClosed && (errors.Is(contractErr, errPreparedSendCanceled) ||
					errors.Is(contractErr, errSendPackH1Envelope))
				if !sequenceContinues {
					self.endAfterContractFailure()
				}
				for packIndex := range sendPackCount {
					// same silent discard as a failed write, by a different
					// route: no retry, and the error reaches nothing that counts
					if !sendPacks[packIndex].Ack && self.client != nil {
						self.client.sendNoAckDiscardCount.Add(1)
					}
					sendPacks[packIndex].completeLifecycleFirstRouteWrite(err)
					sendPacks[packIndex].completeNoAck(err)
					sendPacks[packIndex].invokeAck(err)
					sendPacks[packIndex].returnFrames()
					sendPacks[packIndex].releaseRaw()
					processingPacks[packIndex] = nil
				}
				return sequenceContinues
			}

			if !processPack() {
				return
			}
			continue
		}

		flightBlocked := flightGates &&
			(!self.flightController.canSend() ||
				0 < scheduler.Len() && !scheduler.HasEligible(held, flightEligible))
		if flightBlocked {
			self.client.unreliableFlightWaitCount.Add(1)
			if provider, ok := self.contractMultiRouteWriter.(transferReliableCapacityProvider); ok &&
				provider.reliableRouteHasCapacity() {
				// M1: the gate, not the carrier, is what holds this Pack.
				self.client.unreliableFlightBlockedWithReliableCapacity.Add(1)
			}
		}
		if (!resendCapacity || flightBlocked) && self.sendBuffer != nil &&
			self.sendBuffer.beforeResendCapacityWaitForTest != nil {
			self.sendBuffer.beforeResendCapacityWaitForTest(self.id())
		}
		var flightWaitStart time.Time
		if flightBlocked {
			flightWaitStart = time.Now()
		}
		retainedMemoryShort := false
		if budget := self.resendQueue.budget; self.resendQueue.lifetimeBudget && budget != nil {
			blocked := !resendCapacity || scheduler.Len() > 0
			producerWaiting := self.resendCapacityUnavailable.waiterCount.Load() != 0
			nothingInFlight := self.resendQueue.holdsNothing()
			head := memoryHead(nothingInFlight)
			need := ByteCount(0)
			if cohortAdmission && blocked && head != nil && !head.NoBudget && !self.noAckPackCanBypassRecoveryAdmission(head) &&
				!self.noAckPackHeldAtContract(head, sendTime) {
				// Only an actual retention owner takes a place in the line. A
				// no-acknowledgement Pack held at a contract boundary is none:
				// it will ride its contract unretained (FILLFRACTION.md).
				// Idle loops still watch capacity below to reopen producer
				// admission, but must not reserve bytes ahead of live writers.
				need = max(minimumRetainedByteCount,
					self.retainedSendPackByteCount(head)-head.preparedMemoryBytes(budget))
			} else if producerWaiting && preparedFlightAvailable {
				// Reliable producers wait before scheduler admission. Let their
				// first real Pack reopen that gate in FIFO budget order; watching
				// only the scheduler strands a newly active sequence behind
				// siblings whose backlogs recirculate every released byte.
				need = minimumRetainedByteCount
			}
			memoryShort := 0 < need && budget.Available()+self.resendMemoryGrant < need
			if self.nextMessageTurn.waiting && (!memoryShort || !nothingInFlight) ||
				self.nextMessageTurn.passed() && nothingInFlight && self.resendMemoryGrant == 0 {
				// it needs no turn, or its message is acknowledged
				budget.endNextMessage(&self.nextMessageTurn)
			}
			if memoryShort && nothingInFlight {
				// Nothing in flight holds memory, so no acknowledgement will
				// free its room. Its next message may pass a root cut
				// (transfer_send_next_message.go).
				if 0 < self.resendMemoryGrant {
					budget.Release(self.resendMemoryGrant)
					self.resendMemoryGrant = 0
				}
				var claim *nextMessageClaim
				if head != nil {
					claim = &head.nextMessageClaim
				}
				if budget.tryReserveNextMessage(need, &self.nextMessageTurn, claim) {
					if memoryWaiter != nil {
						// a grant that raced the abandon is released by it
						memoryWaiter.abandon()
						memoryWaiter = nil
					}
					self.resendMemoryGrant = need
					nextMessagePasses = head != nil
					continue sendSequenceLoop
				}
			}
			retainedMemoryShort = memoryShort
			if memoryShort && memoryWaiter == nil {
				// Retained bytes hold this loop: wait in the budget's line,
				// where a release reserves them for the oldest waiter it fits
				// before its releaser or anyone woken can take them back.
				if 0 < self.resendMemoryGrant {
					budget.Release(self.resendMemoryGrant)
					self.resendMemoryGrant = 0
				}
				reserved, waiter := budget.tryReserveOrQueue(need)
				if reserved {
					self.resendMemoryGrant = need
					continue sendSequenceLoop
				}
				memoryWaiter = waiter
			}
			keepProducerTurn := producerWaiting && head == nil && preparedFlightAvailable && !flightBlocked
			// The room of a next message past a cut would only be taken again.
			keepNextMessage := 0 < need && nothingInFlight && budget.Available() < need
			if !memoryShort && !keepProducerTurn && !keepNextMessage {
				// Something else holds this loop, or nothing does. A turn it
				// cannot use passes on now instead of idling here.
				if memoryWaiter != nil {
					memoryWaiter.abandon()
					memoryWaiter = nil
				}
				if 0 < self.resendMemoryGrant {
					budget.Release(self.resendMemoryGrant)
					self.resendMemoryGrant = 0
					if nothingInFlight {
						// The message these bytes were for is gone, and no
						// other event may come to end its share.
						budget.endNextMessage(&self.nextMessageTurn)
					}
					if nextMessagePasses {
						// what this pass published still counted these bytes
						continue sendSequenceLoop
					}
				}
			}
			if blocked && memoryCapacityNotify == nil {
				// Arm only a blocked loop, then repeat eligibility after arming.
				// This closes the sibling-release race without per-packet
				// channels, and a prepared credit's growth still wakes it here.
				memoryCapacityNotify = budget.CapacityNotify()
				continue sendSequenceLoop
			}
		}
		var memoryWaiterReady <-chan struct{}
		if memoryWaiter != nil {
			memoryWaiterReady = memoryWaiter.ready
		}
		packIngress := (<-chan *SendPack)(self.packs)
		// Inspect one bounded ingress owner even when reliable retention is
		// full. A cold no-contract NoAck has no fast-path writer yet and must
		// reach selection to open one. The Pack keeps its original admission
		// slot; no second queue or retained wire allocation is created here.
		inspectRetainedIngress := self.resendQueue.lifetimeBudget &&
			(self.packAdmission != nil || scheduler.Len() == 0)
		if self.packAdmission == nil && !flightPolicy.flowIsolation &&
			(!resendCapacity || flightBlocked || 0 < scheduler.Len()) && !inspectRetainedIngress {
			// Preserve the historical channel boundary on P2P/H1. Producers may
			// fill its fixed capacity, but this sequence does not hide those Packs
			// in a second queue while it is waiting for an Ack.
			packIngress = nil
		} else if self.packAdmission == nil && (!resendCapacity || 0 < scheduler.Len()) && !inspectRetainedIngress {
			// SequenceBufferSize == 0 is an explicit synchronous-admission
			// contract used by callers and memory-budget tests. Do not turn
			// that unbuffered handoff into a hidden scheduler queue while the
			// resend/flight boundary is closed.
			packIngress = nil
		}

		// The queue's deadlines count from this pass; the idle deadline counts
		// from the last activity.
		wakeDeadline := sendTime.Add(timeout)
		if idle {
			wakeDeadline = idleSince.Add(timeout)
		}
		// A flow-isolating carrier keeps ingress armed while one flow is
		// flight-limited. That exposes a newly active flow to the fair scheduler;
		// a carrier with a reserve may send it immediately, while an isolation-only
		// carrier gives it the next ordinary acknowledgement opening.
		if deadline, err := self.nextAckLifetime(time.Now()); err != nil {
			if errors.Is(err, errSendAckLifetime) {
				continue sendSequenceLoop
			}
			return
		} else if !deadline.IsZero() && deadline.Before(wakeDeadline) {
			wakeDeadline = deadline
		}
		if deadline, ok := self.retainedSilenceDeadline(); ok && deadline.Before(wakeDeadline) {
			wakeDeadline = deadline
		}
		// A no-acknowledgement Pack held at a contract boundary is dropped at
		// the first instant past its caller's budget even when nothing else
		// wakes the sequence; the take's check is strict, so that instant is
		// one tick after the deadline (FILLFRACTION.md).
		if self.noAckContractHoldActive {
			if deadline, ok := scheduler.earliestContractHeldDeadline(); ok {
				if expiry := deadline.Add(time.Nanosecond); expiry.Before(wakeDeadline) {
					wakeDeadline = expiry
				}
			} else {
				self.noAckContractHoldActive = false
			}
		}
		if !cohortAdmission {
			for _, queued := range scheduler.order {
				if !queued.deadline.IsZero() {
					if expiry := queued.deadline.Add(time.Nanosecond); expiry.Before(wakeDeadline) {
						wakeDeadline = expiry
					}
				}
			}
		}
		if deadline := self.queuedHandshakeAgeDeadline(scheduler, sendTime); !deadline.IsZero() && deadline.Before(wakeDeadline) {
			wakeDeadline = deadline
		}
		// Snapshot may drain a withdrawal's wake after the earlier cut.
		// Re-enter the ordinary capture-before-snapshot boundary, not a
		// second eviction apply against the already-consumed ACK snapshot.
		if self.pendingEvictionsRunnable() {
			continue sendSequenceLoop
		}
		if deadlineTimer.armBy(wakeDeadline) && self.sendBufferSettings.afterDeadlineTimerArmForTest != nil {
			self.sendBufferSettings.afterDeadlineTimerArmForTest(self.id())
		}
		// The shared budget alone holds this wait: something is waiting to be
		// admitted, the window would admit it, the pool has no room for it,
		// and no other gate holds it.
		self.setResendBudgetBound(
			(resendBudgetRefused || resendWindowAdmits && retainedMemoryShort) &&
				reliableAdmission && cohortAdmission && !flightBlocked &&
				(0 < scheduler.Len() || 0 < len(self.packs) ||
					self.resendCapacityUnavailable.waiterCount.Load() != 0),
		)
		if self.liveDiagnostics != nil && self.liveDiagnostics.requested.Load() {
			reason := "awaiting_work_or_ack"
			switch {
			case memoryWaiter != nil:
				reason = "retained_memory"
			case !reliableAdmission:
				reason = "reliable_delivery"
			case flightBlocked:
				reason = "unreliable_flight"
			case self.noAckContractHoldActive:
				reason = "contract_boundary"
			case !resendCapacity:
				reason = "resend_capacity"
			}
			self.publishSendLiveSnapshot(reason, time.Now(), false)
		}
		if idleReclaim != nil {
			// what an admission waiter reads to choose the least recently
			// active idle sequence; stored only when it changes
			reclaimIdleSince := int64(0)
			if self.resendQueue.Len() == 0 && scheduler.Len() == 0 {
				reclaimIdleSince = idleSince.UnixNano()
			}
			offer := reclaimIdleSince != publishedIdleSince || handshakeCanceled != nil
			handshakeEstablished, handshakeCanceled = nil, nil
			if reclaimIdleSince != publishedIdleSince {
				self.reclaimIdleSince.Store(reclaimIdleSince)
				wentIdle := publishedIdleSince == 0
				publishedIdleSince = reclaimIdleSince
				// A data lane in use when the envelopes went past their share
				// (a root cut) closes as it goes idle.
				if wentIdle && envelopes != nil && envelopes.closeForShare(self) {
					if closeIdle(checkpointId) {
						reclaimed()
						return
					}
					envelopes.laneDeclined(self)
				}
			}
			// A sender may wait for the next idle sequence. One between the
			// messages of its handshake is offered when that ends: closed now,
			// the rest would open another sequence, with another handshake.
			if offer && reclaimIdleSince != 0 && 0 < self.sendBuffer.sequenceIdleWantedCount.Load() {
				handshakeEstablished, handshakeCanceled = self.session.handshakeEnd()
				if handshakeCanceled == nil && self.sendBuffer.retireForWaiter(closeIdle, checkpointId) {
					reclaimed()
					return
				}
			}
		}
		select {
		case <-self.ctx.Done():
			if !flightWaitStart.IsZero() {
				self.client.observeUnreliableFlightWait(time.Since(flightWaitStart))
			}
			return
		case <-ackSnapshot.ackNotify:
		case <-liveDiagnosticsWake:
			// A diagnostic request is not traffic and cannot renew idle life.
			timerWake = true
		case <-idleReclaim:
			// A sender waiting for this client's sequence admission, or the
			// share of the budget tree's envelopes (retireIdleLanes), asked the
			// least recently active idle sequence to retire now. It closes as
			// its idle timeout would, on the same conditions; the request is
			// not traffic and cannot renew idle life.
			timerWake = true
			if closeIdle(checkpointId) {
				reclaimed()
				return
			}
			// Declined; the waiter asks the next one. A Pack since this pass,
			// which the NoAck fast path makes without waking this loop, is
			// activity and renews idle life as a failed idle close does, so
			// the next pass offers it as recently active. With no activity,
			// only an idle condition held open (an open Pack, a pinned lane
			// zero) declined: not offered again until a Pack opens on it.
			if self.idleCondition.Checkpoint() == checkpointId && self.resendQueue.Len() == 0 &&
				scheduler.Len() == 0 {
				self.reclaimDeclinedModId.Store(checkpointId + 1)
			} else {
				idleSince = time.Now()
				self.reclaimDeclinedModId.Store(0)
				if envelopes != nil {
					// not idle until the next pass, which offers it again
					self.reclaimIdleSince.Store(0)
					publishedIdleSince = 0
				}
			}
			if envelopes != nil {
				envelopes.laneDeclined(self)
			}
			func() {
				self.sendBuffer.mutex.Lock()
				defer self.sendBuffer.mutex.Unlock()
				self.sendBuffer.notifySequenceAdmissionWithLock()
			}()
		case <-handshakeEstablished:
			timerWake = true
		case <-handshakeCanceled:
			timerWake = true
		case <-self.noAckFastPathSettled:
		case <-self.preparedHandoffWake:
			drainPreparedCancellation = true
		case <-self.retainedAdmissionWake:
		case <-memoryCapacityNotify:
		case <-memoryWaiterReady:
		case <-flightPolicy.notify:
		case protocolPack, ok := <-self.protocolPacks:
			if !ok {
				return
			}
			pendingIngress = protocolPack
		case nextSendPack, ok := <-packIngress:
			if !ok {
				packsClosed = true
			} else {
				pendingIngress = nextSendPack
			}
		case <-deadlineTimer.wake:
			deadlineTimer.woke()
			timerWake = true
			// An early fire leaves the idle period running.
			if now := time.Now(); self.resendQueue.Len() == 0 &&
				!now.Before(idleSince.Add(idleTimeout)) {
				if scheduler.Len() == 0 {
					// IdleCondition atomically rejects retirement while Pack is open.
					// Waiting for packMutex here would strand Required application
					// admission and exclude the controls needed to finish its handshake.
					done := self.idleCondition.Close(checkpointId)
					if self.sendBufferSettings.afterIdleCloseForTest != nil {
						self.sendBufferSettings.afterIdleCloseForTest(self.id(), done)
					}
					if done {
						self.recordSendSequenceExit("idle", nil, time.Time{}, nil)
						if self.log.V(1).Enabled() {
							self.log.Infof("[s]%s->%s...%s s(%s) exit idle timeout\n", self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId)
						}
						return
					}
				}
				// Queued Packs or an open Pack hold the sequence. The next
				// check is a full idle timeout away, as it was when every pass
				// re-armed the timer.
				idleSince = now
			}
		}
		if !flightWaitStart.IsZero() {
			self.client.observeUnreliableFlightWait(time.Since(flightWaitStart))
		}
		if packsClosed {
			return
		}
	}
}

// Ends this sequence for new sends, on Run's goroutine: cancels it and flushes
// its queued contracts, once. Before any callback of the sequence's end, of a
// failed or a delivered Pack: a send it makes opens this sequence's replacement,
// whose contracts queue under the same key. Told earlier, a sender had its next
// send end with this sequence; flushed later, the replacement lost its first wait
// for a contract, or the contract queued for it.
//
// Keyed by (EncryptionRole, EncryptionCompanion) so this flush doesn't discard a
// peer-paired sequence's pending contracts — the EC carrier and normal data are
// separate sequences to the same destination.
//
// The flush may come before this sequence closes its own contracts because each
// contract answer reaches its queue once: a second answer with an open contract
// would find the queue drained, and report that contract closed unused.
func (self *SendSequence) endAdmission() {
	self.cancel()
	if self.admissionEnded {
		return
	}
	self.admissionEnded = true
	self.client.ContractManager().FlushContractQueue(self.contractMetadata().key, true)
}

// Ends this sequence, and with a lane zero its pair's data lanes, before the
// senders of the Packs that found no contract are told.
func (self *SendSequence) endAfterContractFailure() {
	self.endAdmission()
	if self.sendBuffer != nil {
		self.sendBuffer.endLogicalLanes(self)
	}
}

// Reports the exact terminal outcome captured inside contract acquisition.
// A later sequence cancellation cannot reclassify an already-live exhaustion.
func (self *SendSequence) classifyContractCreationFailure(err error) error {
	if errors.Is(err, errSendPackH1Envelope) {
		return err
	}
	if self.sendBuffer != nil && self.sendBuffer.beforeContractFailureClassifyForTest != nil {
		self.sendBuffer.beforeContractFailureClassifyForTest(self.id())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		self.recordSendSequenceExit("contract_canceled", nil, time.Time{}, err)
		if self.log.V(1).Enabled() {
			self.log.Infof(
				"[s]%s->%s...%s s(%s) exit contract creation canceled = %s\n",
				self.client.ClientTag(),
				self.contractIntermediaryIds(),
				self.destination,
				self.contractMultiRouteWriterAlias.StreamId,
				err,
			)
		}
		return err
	}

	if err == nil {
		err = errors.New("No contract")
	}
	self.recordSendSequenceExit("contract_creation", nil, time.Time{}, err)
	self.log.Errorf(
		"[s]%s->%s...%s s(%s) exit could not create contract.\n",
		self.client.ClientTag(),
		self.contractIntermediaryIds(),
		self.destination,
		self.contractMultiRouteWriterAlias.StreamId,
	)
	return err
}

func (self *SendSequence) updateContract(messageByteCount ByteCount) bool {
	updated, _ := self.updateContractOutcome(messageByteCount)
	return updated
}

// Preserves the terminal acquisition cause for the send loop's diagnostics.
func (self *SendSequence) updateContractOutcome(messageByteCount ByteCount) (bool, error) {
	updated, _, err := self.updateContractWithAckPromotion(messageByteCount, true)
	return updated, err
}

// updateContractWithoutAckPromotion debits only an established contract that
// keeps a requested NoAck Pack off the resend/flight path. The second return
// value asks the caller to retry through ordinary recovery admission when the
// contract changed between scheduler eligibility and debit. A genuine contract
// failure remains terminal and is not converted into an admission wait.
func (self *SendSequence) updateContractWithoutAckPromotion(
	messageByteCount ByteCount,
) (updated bool, deferForRecoveryAdmission bool) {
	updated, deferForRecoveryAdmission, _ =
		self.updateContractWithoutAckPromotionOutcome(messageByteCount)
	return
}

// Preserves the terminal acquisition cause while retaining the recovery-defer
// outcome used by unreliable no-ack admission.
func (self *SendSequence) updateContractWithoutAckPromotionOutcome(
	messageByteCount ByteCount,
) (updated bool, deferForRecoveryAdmission bool, err error) {
	return self.updateContractWithAckPromotion(messageByteCount, false)
}

// A no-acknowledgement Pack's contract debit through ordinary admission
// (FILLFRACTION.md). It advances the contract itself, the way an acknowledged
// Pack does — switching to an acknowledged successor, or opening the next
// contract with its contract-only head — and it is never promoted onto the
// acknowledged lane to do it: when what it would ride is still being
// introduced to the receiver, the second return value holds it, unwritten and
// uncharged, until the introduction is acknowledged or its caller's budget
// runs out. A sequence's opening contract, before any acknowledgement, keeps
// the acknowledged Pack's rule (`sendContractEverAcknowledged`).
func (self *SendSequence) updateContractNoAckAdvanceOutcome(
	messageByteCount ByteCount,
) (updated bool, hold bool, err error) {
	return self.updateContractForMode(messageByteCount, sendContractUpdateNoAckAdvance)
}

// What a contract debit may do to reach a contract that carries the Pack.
type sendContractUpdateMode int

const (
	// an acknowledged Pack: it may open a contract and ride it before the
	// receiver acknowledges it, since it is in sequence order behind the head
	sendContractUpdateAck sendContractUpdateMode = iota
	// a no-acknowledgement Pack taken around recovery admission: it rides only
	// an acknowledged contract, switching to an acknowledged successor at a
	// boundary, and otherwise returns to ordinary admission to advance
	sendContractUpdateNoAckBypass
	// a no-acknowledgement Pack in ordinary admission: it advances the
	// contract and waits for the receiver to acknowledge what it advanced to
	sendContractUpdateNoAckAdvance
)

func (self *SendSequence) updateContractWithAckPromotion(
	messageByteCount ByteCount,
	allowAckPromotion bool,
) (updated bool, deferForRecoveryAdmission bool, err error) {
	mode := sendContractUpdateNoAckBypass
	if allowAckPromotion {
		mode = sendContractUpdateAck
	}
	return self.updateContractForMode(messageByteCount, mode)
}

// The second return value defers the Pack: to ordinary admission for
// `sendContractUpdateNoAckBypass`, and as a hold at the contract boundary for
// `sendContractUpdateNoAckAdvance`. Neither charges or writes anything.
func (self *SendSequence) updateContractForMode(
	messageByteCount ByteCount,
	mode sendContractUpdateMode,
) (updated bool, deferForRecoveryAdmission bool, err error) {
	// a headroom charge belongs to one debit and its one Pack
	self.noAckHeadroomCharge = nil
	if mode == sendContractUpdateNoAckAdvance && !self.sendContractEverAcknowledged {
		// the opening: nothing the receiver holds exists yet for this Pack to
		// ride, and the head it opens with carries it in order
		mode = sendContractUpdateAck
	}
	allowAckPromotion := mode == sendContractUpdateAck
	handoff := self.currentPreparedHandoff
	if handoff.cancellationRequested() {
		return false, false, errPreparedSendCanceled
	}
	if self.sendBuffer != nil && self.sendBuffer.forceContractFailureForTest != nil &&
		self.sendBuffer.forceContractFailureForTest(self.id()) {
		return false, false, errors.New("No contract")
	}
	// `sendNoContract` is a mutual configuration
	// both sides must configure themselves to require no contract from each other
	if self.client.ContractManager().SendNoContract(self.destination) {
		// the destination newly requires no contract.
		// drop the active contract so that subsequent items are not attributed
		// to it: an item sent without a contract debit would over credit the
		// contract accounting when its ack arrives.
		// do not close the current contract unless it has no pending data;
		// the contract is tracked in `openSendContracts` and will be closed on ack
		self.endNoAckHeadroom()
		if self.sendContract != nil {
			self.retireSendContract(self.sendContract)
			self.sendContract = nil
			self.preparedContractByteCount.Store(0)
		}
		// lanes cost a pair without contracts nothing, so nothing holds them
		self.releaseLogicalLaneOpeningHold()
		return true, false, nil
	}

	metadata := self.contractMetadata()
	// a headroom contract on an earlier path cannot carry this path's Packs
	if self.noAckHeadroomContract != nil &&
		self.noAckHeadroomContractMetadataGeneration != metadata.generation {
		self.endNoAckHeadroom()
	}
	// Promotion changes the contract path required by every future pack. Keep
	// an obsolete head only in openSendContracts so outstanding ACK accounting
	// can finish; it must not debit or authenticate this promoted pack merely
	// because the old direct contract still has ample capacity.
	if self.sendContract != nil &&
		self.sendContractMetadataGeneration != metadata.generation {
		retiredContract := self.sendContract
		self.sendContract = nil
		self.preparedContractByteCount.Store(0)
		self.sendContractAcked = false
		self.retireSendContract(retiredContract)
	}
	// A contract within its margin of the signed deadline retires the same way
	// (ContractExpirationMargin): the messages it carries stay attributed to it
	// in openSendContracts and are acknowledged while the receiver still
	// admits it, and this message takes the successor.
	if self.sendContract != nil && self.sendContractRetiring(time.Now()) {
		retiredContract := self.sendContract
		// At most once per contract life, and only on a sequence too quiet to
		// fill its contract: the one trace that the deadline was met in time.
		self.log.Infof(
			"[s]%s->%s...%s s(%s) contract %s retires ahead of its deadline\n",
			self.client.ClientTag(),
			self.contractIntermediaryIds(),
			self.destination,
			self.contractMultiRouteWriterAlias.StreamId,
			retiredContract.contractId,
		)
		self.sendContract = nil
		self.preparedContractByteCount.Store(0)
		self.sendContractAcked = false
		self.retireSendContract(retiredContract)
	}
	if self.sendContract != nil &&
		(allowAckPromotion || self.sendContractAcked) &&
		self.sendContract.update(messageByteCount) {
		// the successor is requested once this contract is projected to run
		// out soon, ahead of its announcement below
		self.maybeRequestSuccessorContract(messageByteCount)
		// THROUGHPUTFIX §39.1: the successor is announced while the current
		// contract still has a threshold of room, so its acknowledgement is
		// back before the switch needs it.
		self.maybeAnnounceContractAhead()
		return true, false, nil
	}
	// The current contract cannot carry this message. A successor announced
	// ahead is already open at the receiver and ordinarily already
	// acknowledged, so it becomes current here with no contract round trip
	// and nothing promoted (THROUGHPUTFIX §39.1). A no-acknowledgement Pack
	// takes it too once the receiver has acknowledged it: the receiver holds
	// it, so the Pack advances the sequence itself rather than waiting for
	// acknowledged traffic to (FILLFRACTION.md). Its frame then rides a
	// contract-only control Pack, since no acknowledged Pack may follow.
	if (allowAckPromotion || self.aheadSendContractCanCarryNoAck(messageByteCount)) &&
		self.setAheadContract(messageByteCount) {
		if !allowAckPromotion {
			if self.client != nil {
				self.client.noAckContractAdvanceCount.Add(1)
			}
			// sent on the loop's next pass, behind this Pack
			self.sendContractActivationDue = true
		}
		self.maybeRequestSuccessorContract(messageByteCount)
		self.maybeAnnounceContractAhead()
		return true, false, nil
	}
	// The headroom (FILLFRACTION.md). No-acknowledgement Packs may arrive out
	// of order with a new contract, and a new contract is introduced with an
	// acknowledged Pack. So while the next contract's introduction is in
	// flight, this Pack rides the share above the fill of a contract the
	// receiver already holds, instead of waiting at the boundary. It names
	// that contract and is never promoted.
	if !allowAckPromotion && self.chargeNoAckHeadroom(messageByteCount) {
		return true, false, nil
	}
	if mode == sendContractUpdateNoAckBypass {
		return false, true, nil
	}
	// What this no-acknowledgement Pack would ride is being introduced: the
	// current contract's opening head, or the successor's announcement, is
	// unacknowledged. It waits for that rather than riding the acknowledged
	// lane. Otherwise nothing is being introduced, and it opens the next
	// contract below the way an acknowledged Pack does, without charging
	// itself to it, then waits for the opening head's acknowledgement.
	if mode == sendContractUpdateNoAckAdvance && self.noAckContractIntroductionPending() {
		return false, true, nil
	}
	// an advancing no-acknowledgement Pack opens the contract and is not
	// charged to it until it can ride it
	debitMessage := mode != sendContractUpdateNoAckAdvance

	var contractErr error
	createContract := func() bool {
		// the max overhead of the pack frame
		// this is needed because the size of the contract pack is counted against the contract
		// maxContractMessageByteCount := ByteCount(256)

		effectiveContractTransferByteCount := ByteCount(float32(self.client.ContractManager().StandardContractTransferByteCount()) * self.sendBufferSettings.ContractFillFraction)
		if effectiveContractTransferByteCount < messageByteCount+self.sendBufferSettings.MinMessageByteCount /*+ maxContractMessageByteCount*/ {
			// this pack does not fit into a standard contract
			// TODO allow requesting larger contracts
			panic(fmt.Errorf("Message too large for contract. It can never be sent (%d).", messageByteCount))
		}

		setNextContract := func(
			contract *protocol.Contract,
			metadata sendContractMetadata,
		) bool {
			nextSendContract, err := newSequenceContract(
				self.log,
				"s",
				contract,
				self.sendBufferSettings.MinMessageByteCount,
				self.sendBufferSettings.ContractFillFraction,
			)
			if err != nil {
				// malformed
				self.log.Errorf("[s]%s->%s...%s s(%s) exit next contract malformed error = %s\n", self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId, err)
				return false
			}
			nextSendContract.platformClock = self.client.PlatformClock()

			if _, ok := self.openSendContracts[nextSendContract.contractId]; ok {
				return false
			}

			if !self.h1ContractEnvelopeFits(nextSendContract.contract) {
				contractErr = errSendPackH1Envelope
				self.client.ContractManager().CloseContract(nextSendContract.contractId, 0, 0)
				return false
			}

			// note `update(0)` will use `MinMessageByteCount` byte count
			// the min message byte count is used to avoid spam
			if nextSendContract.update(0) && (!debitMessage || nextSendContract.update(messageByteCount)) {
				self.setContract(nextSendContract, metadata.generation)

				// A contract-only head must precede the plaintext handshake,
				// even during rekey when the application cipher stays available.
				// Keep its bootstrap pin across resends and local establishment.
				forceUnwrapped := self.session != nil && self.session.contractControlNeedsPlaintext()
				self.sendWithSetContract(
					nil,
					self.contractOpenAckCallback(nextSendContract),
					true,
					true,
					forceUnwrapped,
				)

				self.log.Infof("[s]%s->%s...%s s(%s) contract set %s sequence=%s role=%s encryption_companion=%t force_stream=%t companion_contract=%t logical_lane=%d\n", self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId, nextSendContract.contractId, self.sequenceId, self.encryptionRole, self.encryptionCompanion, self.forceStream, self.companionContract, self.logicalLane)

				// THROUGHPUTFIX §39.1 at set time, which is what the first
				// contract needs: it is a megabyte, below any threshold this
				// sequence derives, so its successor is announced immediately
				// rather than after a debit that never comes.
				self.maybeAnnounceContractAhead()

				return true

			} else {
				// this contract doesn't fit the message
				// the contract was requested with the correct size, so this is an error somewhere
				// just close it and let the platform time out the other side
				self.log.Errorf("[s]%s->%s...%s s(%s) contract too small %s\n", self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId, nextSendContract.contractId)
				self.client.ContractManager().CloseContract(nextSendContract.contractId, 0, 0)
				return false
			}
		}

		nextContract := func(timeout time.Duration) bool {
			metadata := self.contractMetadata()
			if self.sendBuffer != nil && self.sendBuffer.beforeTakeContractForTest != nil {
				self.sendBuffer.beforeTakeContractForTest(self.id())
			}
			contractContext, releaseContext := handoff.contractContext(metadata.ctx)
			defer releaseContext()
			contract := self.client.ContractManager().TakeContract(
				contractContext,
				metadata.key,
				timeout,
			)
			if contract == nil {
				return false
			}
			if self.contractTakenForTest != nil {
				self.contractTakenForTest(metadata)
			}
			if setNextContract(contract, metadata) {
				self.contractSeqIndex += 1
				// async queue up the next contract: here where successors are
				// requested eagerly, otherwise once this one is projected to
				// run out (see `ContractPrefetchLeadTime`)
				if self.successorContractEager {
					self.requestSuccessorContract(self.contractMetadata().key, messageByteCount)
				} else {
					self.maybeRequestSuccessorContract(messageByteCount)
				}
				return true
			}
			return false
		}
		traceNextContract := func(timeout time.Duration) bool {
			if self.log.V(2).Enabled() {
				return TraceWithReturn(
					fmt.Sprintf("[s]%s->%s...%s s(%s) next contract", self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId),
					func() bool {
						return nextContract(timeout)
					},
				)
			} else {
				return nextContract(timeout)
			}
		}

		endTime := time.Now().Add(self.sendBufferSettings.CreateContractTimeout)
		retryInterval := self.sendBufferSettings.CreateContractRetryInterval
		maxRetryInterval := self.sendBufferSettings.CreateContractRetryMaxInterval
		if maxRetryInterval <= 0 {
			maxRetryInterval = retryInterval
		}
		// The fast first retry exists to cover a single dropped control
		// message. While the backend is unreachable there is nothing to cover:
		// no contract can be authorized until it returns, so start at the
		// backed-off interval instead of walking up from 1s on every sequence.
		if self.backendDegraded() {
			retryInterval = maxRetryInterval
		}

		if self.sendContract != nil {
			// Expired prefetches cannot become usable while we wait. Poll once
			// for a live successor, then request renewal without spending the
			// caller's admission timeout on the ordinary exhaustion retry.
			initialWait := min(self.sendBufferSettings.CreateContractTimeout, retryInterval)
			if self.sendContract.expired() {
				initialWait = 0
			}
			if traceNextContract(initialWait) {
				return true
			}
			if 0 < initialWait {
				retryInterval = nextCreateContractRetryInterval(retryInterval, maxRetryInterval)
			}
		} else if self.sendBufferSettings.PrewarmOpeningContract &&
			self.sendBufferSettings.CreateContractTimeout > 0 &&
			traceNextContract(0) {
			// The opening contract requested as the sequence started
			// (`PrewarmOpeningContract`) may already be queued. Take it before
			// requesting: once that request has completed the one below is not
			// absorbed by it, and would mint a second opening contract that the
			// queue then holds unused.
			return true
		}

		// This wait is one operation for its contract need: its requests carry
		// the need's request id. Once it ends, with a contract, at its
		// deadline, or with its sequence, the operation is over and its id
		// with it, so a later wait for the same need is a new operation with a
		// new id (ContractManagerSettings.CreateContractRequestIdTimeout).
		needSeqIndex := self.contractSeqIndex
		needKeys := map[ContractKey]bool{}
		defer func() {
			for needKey := range needKeys {
				self.client.ContractManager().endCreateContractNeed(needKey, needSeqIndex)
			}
		}()

		for {
			if errors.Is(contractErr, errSendPackH1Envelope) {
				return false
			}
			if handoff.cancellationRequested() {
				contractErr = errPreparedSendCanceled
				return false
			}
			select {
			case <-self.ctx.Done():
				contractErr = self.ctx.Err()
				return false
			default:
			}

			timeout := endTime.Sub(time.Now())
			if timeout <= 0 {
				contractErr = errors.New("No contract")
				return false
			}

			// async queue up the next contract
			metadata := self.contractMetadata()
			// Skip the request entirely while the backend is unreachable. Each
			// CreateContract is an OOB control round-trip; with the API down
			// every one of them fails, and on a provider carrying many
			// sequences that is a continuous storm of requests that cannot
			// succeed. The loop still waits out the retry interval, so the
			// sequence resumes promptly once a successful auth or OOB
			// round-trip clears the degraded state.
			degraded := self.backendDegraded()
			if !degraded {
				needKeys[metadata.key] = true
				self.client.ContractManager().CreateContract(
					metadata.key,
					self.contractSeqIndex,
					ByteCount(32+float32(messageByteCount+messageByteCount+self.sendBufferSettings.MinMessageByteCount)/self.sendBufferSettings.ContractFillFraction),
				)
			}

			// Sequences refused together must not ask again together: a
			// deploy or a rate limit refuses a whole process's sequences in
			// one second, and the fixed schedule brought them back as one
			// burst at every step. A contract that arrives still ends the
			// wait at once.
			wait := min(timeout, jitterContractRetryWait(
				retryInterval,
				self.sendBufferSettings.CreateContractRetryJitter,
				self.sendBufferSettings.createContractRetryRandomForTest,
			))
			if baseRetryInterval := self.sendBufferSettings.CreateContractRetryInterval; degraded && 0 < baseRetryInterval {
				// nothing was requested, so this wait only has to notice the
				// gate clearing: a sequence that began waiting in a short
				// degraded spell (a network switch) then requests within the
				// base interval of recovery, not after the backed-off one.
				// Later requests keep the backed-off spacing.
				wait = min(wait, baseRetryInterval)
			}
			if traceNextContract(wait) {
				return true
			}
			retryInterval = nextCreateContractRetryInterval(retryInterval, maxRetryInterval)
		}
	}

	self.sendBufferSettings.providerEvaluation.beginContractWait(self.destination)
	createStartTime := time.Now()
	var ok bool
	if self.log.V(2).Enabled() {
		ok = TraceWithReturn(
			fmt.Sprintf("[s]create contract c=%t %s->%s...%s s(%s)", self.companionContract, self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId),
			createContract,
		)
	} else {
		ok = createContract()
	}
	self.sendBufferSettings.providerEvaluation.endContractWait(self.destination,
		!ok && self.ctx.Err() == nil && !errors.Is(contractErr, errPreparedSendCanceled))
	// surface slow contract acquisition at default verbosity. The send
	// sequence blocks here, so a slow create (e.g. a companion request that
	// cannot match an origin contract) stalls the entire sequence.
	//
	// The threshold was 1s, which hid the case that matters most. Device
	// measurements put ~350ms of unexplained latency between a connection being
	// established and its first byte arriving -- large enough to dominate every
	// request, small enough to never log. Contract acquisition blocks in exactly
	// that window, so it has to be observable well below a second to be ruled in
	// or out.
	contractWaitTime := time.Since(createStartTime)
	self.addContractWaitTime(contractWaitTime)
	if d := contractWaitTime; self.sendBufferSettings.ContractWaitLogThreshold <= d {
		self.log.Infof("[s]contract wait %.0fms ok=%t c=%t %s->%s...%s s(%s)\n", float64(d.Microseconds())/1000.0, ok, self.companionContract, self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId)
	}
	if !debitMessage {
		if !ok {
			return false, false, contractErr
		}
		// Opened, with its contract-only head in flight. Meanwhile the
		// acknowledged predecessor's headroom carries this Pack
		// (FILLFRACTION.md). Without room there, it rides the new contract
		// once the receiver acknowledges the head.
		if self.client != nil {
			self.client.noAckContractAdvanceCount.Add(1)
		}
		if self.chargeNoAckHeadroom(messageByteCount) {
			return true, false, nil
		}
		return false, true, nil
	}
	return ok, false, contractErr
}

// Charges a no-acknowledgement Pack to the headroom of the contract that can
// carry it (`noAckHeadroomCarrier`), and records the charge for the Pack's
// serialization and any rollback. Reports whether it charged.
func (self *SendSequence) chargeNoAckHeadroom(messageByteCount ByteCount) bool {
	carrier := self.noAckHeadroomCarrier(messageByteCount)
	if carrier == nil || !carrier.updateNoAckHeadroom(messageByteCount) {
		return false
	}
	self.noAckHeadroomCharge = carrier
	if self.client != nil {
		self.client.noAckContractHeadroomCount.Add(1)
	}
	return true
}

func nextCreateContractRetryInterval(current time.Duration, maximum time.Duration) time.Duration {
	if maximum <= 0 || maximum <= current {
		return current
	}
	if current <= 0 {
		return maximum
	}
	if maximum/2 < current {
		return maximum
	}
	return min(2*current, maximum)
}

// Whether this sequence requests a contract's successor as soon as it takes or
// announces the contract, which is how every sequence requested it before
// `ContractPrefetchLeadTime`. A same-network peer keeps that: its contracts
// escrow nothing, and the queue retains its newest successor past the expiry,
// so the early request is what makes its rollover immediate at any rate.
func (self *SendSequence) successorContractEagerForKey(key ContractKey) bool {
	return self.sendBufferSettings.ContractPrefetchLeadTime <= 0 ||
		self.client.ContractManager().isNetworkPeerContract(key)
}

// Queues one more contract for this sequence at the next sequence index, sized
// by the manager's ramp. An identical request still in flight absorbs it, which
// includes the one the exhaustion path makes for the same index.
//
// Skipped while the backend is unreachable. A sequence that still holds queued
// contracts keeps satisfying TakeContract, so without this check it would keep
// requesting and keep the OOB storm going for exactly the sequences that still
// have work to do. The contract in use is unaffected: only its successor waits
// for the backend.
//
// Returns whether a request for the successor is in flight. A request the
// client's rate-limit hold dropped is none, so the successor stays due and is
// asked for by the first write after the hold ends; reported as made, it was
// never asked for until the contract ran out.
func (self *SendSequence) requestSuccessorContract(key ContractKey, messageByteCount ByteCount) bool {
	if self.backendDegraded() {
		return false
	}
	return self.client.ContractManager().createContract(
		key,
		self.contractSeqIndex,
		ByteCount(32+float32(messageByteCount+self.sendBufferSettings.MinMessageByteCount)/self.sendBufferSettings.ContractFillFraction),
	)
}

// Requests the current contract's successor the first time it is due (see
// `successorContractDue`), and otherwise rearms the check that a caller's
// no-acknowledgement write makes. A successor already in the queue counts as
// requested. An eager sequence requests at take and at announcement instead,
// and a contract made obsolete by a route promotion is left to the exhaustion
// path, which retires it. Nothing here blocks.
func (self *SendSequence) maybeRequestSuccessorContract(messageByteCount ByteCount) {
	contract := self.sendContract
	if contract == nil || self.successorContractEager {
		return
	}
	if self.successorContractRequested && !self.successorContractRefused() {
		return
	}
	due, checkRemainingByteCount := self.successorContractDue(contract)
	if due {
		manager := self.client.ContractManager()
		// While the client's rate-limit hold, or for a contract it pays for
		// its out-of-balance hold, runs the request would only be dropped.
		// Leave the successor due for the first write after the hold, without
		// the queue and admission locks on every write until then. Lock-free:
		// a hold this read misses, admission still drops.
		now := time.Now()
		if manager.createContractRateLimitHeld(now) ||
			(!self.companionContract && manager.outOfBalanceHeld(now)) {
			contract.successorCheckRemainingByteCount.Store(int64(checkRemainingByteCount))
			return
		}
		metadata := self.contractMetadata()
		if self.sendContractMetadataGeneration != metadata.generation {
			return
		}
		if self.sendBufferSettings.beforeSuccessorContractRequestForTest != nil {
			self.sendBufferSettings.beforeSuccessorContractRequestForTest(self.id())
		}
		// read before asking: a refusal answered during the request, as a
		// synchronous control answers it, must read as after the mark
		refusals := manager.createContractRateLimitRefusalCount()
		if manager.hasQueuedContract(metadata.key) ||
			self.requestSuccessorContract(metadata.key, messageByteCount) {
			self.successorContractRequested = true
			self.successorContractRequestedRefusals = refusals
			checkRemainingByteCount = 0
		}
	}
	contract.successorCheckRemainingByteCount.Store(int64(checkRemainingByteCount))
}

// Whether the successor marked requested has since been refused as a rate
// limit. Such a request never queues a contract, so the successor is due
// again, as a request a hold dropped is. One atomic read per write until a
// refusal comes, then one locked read of the key; either way the mark is
// current again afterwards.
func (self *SendSequence) successorContractRefused() bool {
	manager := self.client.ContractManager()
	refusals := manager.createContractRateLimitRefusalCount()
	if refusals == self.successorContractRequestedRefusals {
		return false
	}
	self.successorContractRequestedRefusals = refusals
	if !manager.createContractRateLimitedKey(self.contractMetadata().key) {
		return false
	}
	self.successorContractRequested = false
	return true
}

// The successor is due once the contract has carried
// `ContractPrefetchMinUsedByteCount` (at most half of it) and, at the rate it
// has been consumed since it became current, the room left above the
// ahead-announcement floor would run out within `ContractPrefetchLeadTime`.
// Room at or below that floor is due at any rate.
//
// The second value is the room left at which to check again if no request goes
// out now: where the minimum is reached, or else where the projection would
// come due at the current rate, and no lower than half the room left so that a
// rate that rises is noticed within a halving. It is always below the room left
// now, so arming it cannot wake the owner on the very next write.
//
// Room is counted the way a caller's no-acknowledgement reservation counts it,
// including reservations whose writes have not been charged yet.
func (self *SendSequence) successorContractDue(contract *sequenceContract) (bool, ByteCount) {
	usedByteCount := contract.ackedByteCount + contract.unackedByteCount
	if contract.noAckBudgetPublished {
		usedByteCount = max(
			usedByteCount,
			contract.effectiveTransferByteCount-ByteCount(contract.noAckRemainingByteCount.Load()),
		)
	}
	remainingByteCount := contract.effectiveTransferByteCount - usedByteCount
	minUsedByteCount := min(
		self.sendBufferSettings.ContractPrefetchMinUsedByteCount,
		contract.effectiveTransferByteCount/2,
	)
	if usedByteCount < minUsedByteCount {
		return false, contract.effectiveTransferByteCount - minUsedByteCount
	}
	floorByteCount := ByteCount(0)
	if 0 < self.sendBufferSettings.ContractAheadScale {
		floorByteCount = self.sendBufferSettings.ContractAheadFloorByteCount
	}
	headroomByteCount := remainingByteCount - floorByteCount
	if headroomByteCount <= 0 {
		return true, max(0, remainingByteCount/2)
	}
	elapsed := self.successorContractNow().Sub(self.sendContractSetTime).Seconds()
	leadTime := self.sendBufferSettings.ContractPrefetchLeadTime.Seconds()
	// headroom / (used / elapsed) <= lead, without dividing by either
	if float64(headroomByteCount)*elapsed <= leadTime*float64(usedByteCount) {
		return true, remainingByteCount / 2
	}
	// the room at which the projection comes due if the rate holds
	dueRemainingByteCount := floorByteCount + ByteCount(leadTime*float64(usedByteCount)/elapsed)
	return false, max(dueRemainingByteCount, remainingByteCount/2)
}

// The clock the successor projection reads.
func (self *SendSequence) successorContractNow() time.Time {
	if self.successorContractNowForTest != nil {
		return self.successorContractNowForTest()
	}
	return time.Now()
}

// THROUGHPUTFIX §39.1's threshold, derived from the sequence's own rate ring
// and minimum path round trip: `max(scale x deliveredRate x rtt_min, floor)`.
// Contract lead time uses the path RTT; the flight window additionally covers
// receiver ACK compression residence.
//
// Read through the window estimate rather than from the ring directly, because
// the estimate is the one owner of those ingredients
// (TestTheWindowHasOneOwner): a consumer that reaches for an ingredient rather
// than for what the estimator returns is the shape of three defects this
// program has already paid for. The estimate reports the delivered bytes, the
// span they were measured over and the minimum path round trip.
//
// Derived where the evidence exists and the floor where it does not, and the
// caller cannot tell the two apart, which is why both are named here. A
// sequence with no round trip samples, or none spanning long enough to read a
// rate, has no bandwidth-delay product to scale and uses the configured floor.
func (self *SendSequence) announceAheadByteCount() ByteCount {
	scale := self.sendBufferSettings.ContractAheadScale
	if scale <= 0 {
		return 0
	}
	floor := self.sendBufferSettings.ContractAheadFloorByteCount
	estimate := self.sendWindowEstimate(time.Now())
	if estimate.Interval <= 0 || estimate.RoundTrip <= 0 {
		return floor
	}
	// Delivered bytes per minimum path round trip.
	hi, lo := bits.Mul64(uint64(estimate.DeliveredByteCount), uint64(estimate.RoundTrip))
	perRoundTrip, _ := bits.Div64(hi, lo, uint64(estimate.Interval))
	if perRoundTrip > uint64(math.MaxInt64)/uint64(scale) {
		return math.MaxInt64
	}
	return max(ByteCount(uint64(scale)*perRoundTrip), floor)
}

// What is left of the current contract, in the same terms the contract itself
// accounts in: its effective capacity less what this sequence has spent on it,
// acknowledged or not.
func (self *SendSequence) sendContractRemainingByteCount() ByteCount {
	if self.sendContract == nil {
		return 0
	}
	return max(0, self.sendContract.effectiveTransferByteCount-
		(self.sendContract.ackedByteCount+self.sendContract.unackedByteCount))
}

// Announces the successor contract when the current one is within a threshold
// of running out, so the switch at exhaustion costs no round trip
// (THROUGHPUTFIX §39.1). Called after every debit and after a contract is set,
// which is what makes the first contract — a megabyte, below any threshold —
// announce its successor immediately.
//
// Refuses when the announcement is configured off, the peer never advertised
// the capability or has stopped advertising it, a successor is already
// announced, or the destination queue has no contract ready yet, which a
// later pass retries. Nothing here blocks.
//
// Called after every debit, and on every pass of the sequence goroutine,
// because callers' fast-path writes are charged only there: a sequence that
// carries nothing but no-acknowledgement traffic reaches its threshold there
// (FILLFRACTION.md). Above the threshold it arms the callers' wake at it.
func (self *SendSequence) maybeAnnounceContractAhead() {
	if self.aheadSendContract != nil && self.aheadSendContract.expired() {
		self.discardAheadContract()
	}
	if self.sendContract == nil || self.aheadSendContract != nil {
		return
	}
	if self.aheadSendContractAttempted {
		return
	}
	if !self.contractAheadSupported.Load() {
		return
	}
	threshold := self.announceAheadByteCount()
	if threshold <= 0 {
		return
	}
	if threshold < self.sendContractRemainingByteCount() {
		self.armSuccessorCheckAt(threshold)
		return
	}
	if self.client == nil {
		return
	}
	// nothing queued: the prefetch has not landed yet, and a later pass, or
	// the boundary itself, takes it
	manager := self.client.ContractManager()
	generation := manager.queuedContractGeneration.Load()
	if self.aheadSendContractMissed && generation == self.aheadSendContractMissedGeneration {
		return
	}
	metadata := self.contractMetadata()
	if !manager.hasQueuedContract(metadata.key) {
		self.aheadSendContractMissed = true
		self.aheadSendContractMissedGeneration = generation
		return
	}
	self.aheadSendContractMissed = false
	// An idle receiver may have retired its verified contract. The first
	// outstanding Pack must be a recovering head under the current contract;
	// a successor announcement cannot authenticate that missing prefix. A
	// sequence with nothing reliable outstanding, which is what a
	// no-acknowledgement flow is, sends that head first.
	if len(self.sendItems) == 0 {
		if !self.sendContract.update(0) {
			return
		}
		self.sendWithSetContract(
			nil,
			nil,
			true,
			false,
			self.session != nil && self.session.contractControlNeedsPlaintext(),
		)
		if len(self.sendItems) == 0 {
			// the head was not admitted; a later pass tries again
			return
		}
	}
	self.aheadSendContractAttempted = true
	self.announceContractAhead()
}

// Raises the room left at which a caller's no-acknowledgement reservation wakes
// the owner (`successorCheckRemainingByteCount`), so a sequence written only
// on the fast path comes back for a decision a debit would otherwise make. A
// lower armed level is raised; a higher one already wakes earlier.
func (self *SendSequence) armSuccessorCheckAt(remainingByteCount ByteCount) {
	contract := self.sendContract
	if contract == nil || remainingByteCount <= 0 {
		return
	}
	for {
		level := contract.successorCheckRemainingByteCount.Load()
		if int64(remainingByteCount) <= level {
			return
		}
		if contract.successorCheckRemainingByteCount.CompareAndSwap(level, int64(remainingByteCount)) {
			return
		}
	}
}

// Sends the contract-only control Pack a no-acknowledgement switch left due
// (`sendContractActivationDue`): it carries the new contract's frame in
// sequence order, so the receiver makes the contract current and retires its
// predecessor where it does today, though no acknowledged data follows to
// carry the frame. An acknowledged Pack that carried it first ends the duty.
// A Pack refused for capacity leaves it due for a later pass.
func (self *SendSequence) maybeSendContractActivation() {
	if !self.sendContractActivationDue {
		return
	}
	if !self.sendContractFrameDue || self.sendContract == nil {
		self.sendContractActivationDue = false
		return
	}
	if !self.sendContract.update(0) {
		return
	}
	self.sendWithSetContract(
		nil,
		nil,
		true,
		false,
		self.session != nil && self.session.contractControlNeedsPlaintext(),
	)
	if !self.sendContractFrameDue {
		self.sendContractActivationDue = false
	}
}

// Takes the successor from the destination contract queue without blocking,
// opens it locally without making it current, and announces it.
func (self *SendSequence) announceContractAhead() {
	metadata := self.contractMetadata()
	contract := self.client.ContractManager().TakeContract(
		metadata.ctx,
		metadata.key,
		0,
	)
	if contract == nil {
		// nothing queued: the prefetch has not landed yet, and exhaustion
		// takes today's path
		return
	}
	aheadContract, err := newSequenceContract(
		self.log,
		"s",
		contract,
		self.sendBufferSettings.MinMessageByteCount,
		self.sendBufferSettings.ContractFillFraction,
	)
	if err != nil {
		self.log.Errorf("[s]%s->%s ahead contract malformed error = %s\n", self.client.ClientTag(), self.destination, err)
		return
	}
	aheadContract.platformClock = self.client.PlatformClock()
	if _, ok := self.openSendContracts[aheadContract.contractId]; ok {
		return
	}
	if !self.h1ContractEnvelopeFits(aheadContract.contract) {
		self.client.ContractManager().CloseContract(aheadContract.contractId, 0, 0)
		return
	}
	// The announcement's own bytes are charged to the current contract, like
	// every other control Pack on this sequence. A contract with no room for
	// one more minimum message is already exhausted, and announcing would
	// overdraw it.
	if !self.sendContract.update(0) {
		self.client.ContractManager().CloseContract(aheadContract.contractId, 0, 0)
		return
	}
	// the successor's opening reservation: it must have room for one more
	// minimum message, and it holds that room until it becomes current, where
	// `setAheadContract` releases it to the successor's own traffic
	if !aheadContract.update(0) {
		self.sendContract.rollbackUnwritten(0)
		self.client.ContractManager().CloseContract(aheadContract.contractId, 0, 0)
		return
	}
	aheadContract.openingReserved = true
	self.openSendContracts[aheadContract.contractId] = aheadContract
	self.aheadSendContract = aheadContract
	self.aheadSendContractMetadataGeneration = metadata.generation
	self.contractSeqIndex += 1
	if self.client != nil {
		self.client.contractAheadAnnounceCount.Add(1)
	}
	self.sendContractAheadAnnouncement(
		aheadContract,
		self.contractAheadAckCallback(aheadContract),
	)
	// Queue the one after it where successors are requested eagerly, the
	// same request a take makes. Otherwise the announced contract requests its
	// own successor once it is current and projected to run out.
	if self.successorContractEager {
		self.requestSuccessorContract(self.contractMetadata().key, 0)
	}
}

// Marks the announced successor acknowledged, which is what the switch reads
// (THROUGHPUTFIX §39.1). A failed announcement leaves nothing at the receiver
// to switch to: while the sequence lives it is withdrawn, so the contract may
// announce again and a boundary opens its successor rather than waiting on an
// announcement that will never be acknowledged (FILLFRACTION.md). A successor
// already switched to before its acknowledgement becomes acknowledged with
// it, which is what a held no-acknowledgement Pack waits for.
func (self *SendSequence) contractAheadAckCallback(
	aheadContract *sequenceContract,
) AckFunction {
	return func(err error) {
		if err != nil {
			if self.ctx != nil && self.ctx.Err() == nil && self.aheadSendContract == aheadContract {
				self.discardAheadContract()
			}
			return
		}
		aheadContract.acknowledgedAhead = true
		if self.client != nil {
			self.client.contractAheadAcknowledgedCount.Add(1)
		}
		if self.sendContract == aheadContract && !self.sendContractAcked {
			self.setContractAcked(aheadContract, true)
		}
	}
}

// Makes the announced successor current when the current contract cannot carry
// a message. Reports whether it took it.
//
// The whole point of the unit is the two lines at the end: `sendContractAcked`
// starts from the announcement's acknowledgement rather than from false, so no
// Pack is promoted while an opening contract is in flight, and the first Pack
// under the new contract carries its frame so the receiver switches where it
// switches today.
func (self *SendSequence) setAheadContract(messageByteCount ByteCount) bool {
	aheadContract := self.aheadSendContract
	if aheadContract == nil {
		return false
	}
	metadata := self.contractMetadata()
	// A successor already within its margin of its own deadline would retire on
	// the message after this one: no successor at all.
	if retireTime, ok := self.contractRetireTime(aheadContract, time.Time{}); self.aheadSendContractMetadataGeneration != metadata.generation ||
		aheadContract.expired() || (ok && !time.Now().Before(retireTime)) ||
		!self.h1ContractEnvelopeFits(aheadContract.contract) {
		self.discardAheadContract()
		return false
	}
	if !aheadContract.update(messageByteCount) {
		if aheadContract.expired() {
			self.discardAheadContract()
		}
		return false
	}
	// The opening reservation held room in the successor while it was only
	// announced. No Pack under the successor carried it, and the receiver
	// never counts it, so it is released here, where the successor's own
	// traffic takes over the accounting. Left in place it is an
	// unacknowledged byte for the contract's whole life, and a retired
	// contract with unacknowledged bytes never closes: the payer's escrow
	// stayed held until the sequence ended or the platform expired the
	// contract (FILLFRACTION.md).
	if aheadContract.openingReserved {
		aheadContract.openingReserved = false
		aheadContract.rollbackUnwritten(0)
	}
	self.aheadSendContract = nil
	acknowledgedAhead := aheadContract.acknowledgedAhead
	self.setContract(aheadContract, metadata.generation)
	self.sendContractAcked = acknowledgedAhead
	self.sendContractFrameDue = true
	if acknowledgedAhead {
		// the successor is already acknowledged, so no headroom is needed
		self.endNoAckHeadroom()
		self.sendContractEverAcknowledged = true
		// `setContract` withdrew the fast path with the predecessor; the
		// successor is one a caller may charge at once
		self.publishNoAckFastPath()
	}
	if self.client != nil {
		self.client.contractAheadSwitchCount.Add(1)
		if !acknowledgedAhead {
			self.client.contractAheadUnacknowledgedSwitchCount.Add(1)
		}
	}
	return true
}

// One lane-zero generation's hold on its class's data lanes
// (SendBuffer.logicalLaneOpeningHolds). Lifted once, by the lane gate at the
// transfer's mark or by the lane-zero worker, and never placed again. Safe for
// concurrent use.
type logicalLaneOpeningHold struct {
	// message bytes the class's flows offered lane zero under the hold
	admittedByteCount atomic.Int64
	lifted            atomic.Bool
}

// Whether the hold keeps its class's data lanes closed. Nil holds nothing.
func (self *logicalLaneOpeningHold) holds() bool {
	return self != nil && !self.lifted.Load()
}

// Whether this sequence's first contract holds its class's data lanes: lane
// zero of a client whose lanes can open (SendBufferSettings.LogicalDataLaneCount,
// LogicalLaneOpenByteCount).
func (self *SendSequence) logicalLaneOpeningHoldApplies() bool {
	return self.logicalLane == 0 && self.sendBuffer != nil &&
		0 < self.sendBufferSettings.LogicalDataLaneCount &&
		0 < self.sendBufferSettings.LogicalLaneOpenByteCount &&
		!self.client.settings.ContractManagerSettings.LegacyCreateContract
}

// Each data lane is its own send sequence and takes its own opening contract,
// so a page's six connections to one destination opened six or seven 1 MiB
// contracts at once, each carrying a SYN or a TLS hello. Lane zero's first
// contract therefore holds the class's data lanes closed, and every flow
// rides lane zero, until the pair shows that lanes pay: its flows offer a
// transfer's worth (the lane gate, SendBuffer.selectLogicalLane), lane zero
// loses a Pack once they ride it (releaseLogicalLaneOpeningHold from the
// resend), or lane zero moves off its opening contract (`rolled`). A pair that
// takes no contract never holds. Called by the send worker each time it sets a
// contract.
func (self *SendSequence) holdLogicalLanesBehindOpeningContract(rolled bool) {
	if self.logicalLaneOpeningHold != nil {
		if rolled {
			self.logicalLaneOpeningHold.lifted.Store(true)
		}
		return
	}
	if self.logicalLaneOpeningHoldSettled || !self.logicalLaneOpeningHoldApplies() {
		return
	}
	self.logicalLaneOpeningHoldSettled = true
	hold := &logicalLaneOpeningHold{}
	if self.sendBuffer.placeLogicalLaneOpeningHold(self, hold) {
		self.logicalLaneOpeningHold = hold
	}
}

// Lifts the opening hold for the rest of this generation's life. A sequence
// that has not placed one never will. Owned by the send worker.
func (self *SendSequence) releaseLogicalLaneOpeningHold() {
	self.logicalLaneOpeningHoldSettled = true
	if self.logicalLaneOpeningHold != nil {
		self.logicalLaneOpeningHold.lifted.Store(true)
	}
}

func (self *SendSequence) setContract(
	nextSendContract *sequenceContract,
	metadataGeneration uint64,
) {
	// a contract taken while another is current rolls off it; a contract
	// retired first (a route promotion, a deadline) is replaced, not rolled
	rolled := self.sendContract != nil && self.sendContract != nextSendContract
	defer self.holdLogicalLanesBehindOpeningContract(rolled)
	// do not close the current contract unless it has no pending data
	// the contract is tracked in `openSendContracts` and will be closed on ack
	if self.sendContract != nil && self.sendContract != nextSendContract {
		previous := self.sendContract
		// one switch's headroom at a time: an older one has done its part
		self.endNoAckHeadroom()
		if self.sendContractAcked && !previous.expired() &&
			previous.minUpdateByteCount <= previous.noAckHeadroomRemainingByteCount() {
			// FILLFRACTION.md. The receiver holds the predecessor and keeps it
			// open after the switch, so it stays open while the successor is
			// introduced. No-acknowledgement Packs ride its headroom until the
			// successor is acknowledged (`noAckHeadroomCarrier`).
			self.noAckHeadroomContract = previous
			self.noAckHeadroomContractSetTime = self.sendContractSetTime
			self.noAckHeadroomContractMetadataGeneration = self.sendContractMetadataGeneration
			// The fast path retires with the switch, exactly as before. A
			// caller that read the old snapshot and has not reserved is
			// refused, and returns to queue admission, where only the
			// sequence loop charges the headroom. The close waits for
			// `endNoAckHeadroom` (tryCloseRetiredSendContract).
			previous.noAckWriterState.Or(noAckContractRetired)
		} else {
			self.retireSendContract(previous)
		}
	}
	self.openSendContracts[nextSendContract.contractId] = nextSendContract
	self.sendContract = nextSendContract
	self.preparedContractByteCount.Store(int64(proto.Size(nextSendContract.contract)))
	self.sendContractAcked = false
	// a new contract announces its own successor (THROUGHPUTFIX §39.1)
	self.aheadSendContractAttempted = false
	self.aheadSendContractMissed = false
	// and requests it, at take when eager, otherwise once it is due; its
	// consumption rate is measured from here
	self.sendContractSetTime = self.successorContractNow()
	self.successorContractEager = self.successorContractEagerForKey(self.contractMetadata().key)
	self.successorContractRequested = false
	if !self.successorContractEager {
		_, checkRemainingByteCount := self.successorContractDue(nextSendContract)
		nextSendContract.successorCheckRemainingByteCount.Store(int64(checkRemainingByteCount))
	}
	self.sendContractMetadataGeneration = metadataGeneration
	// an unacknowledged contract is nothing a caller may write against
	self.publishNoAckFastPath()
	if self.client.streamManager != nil &&
		nextSendContract.path.StreamId != (Id{}) &&
		nextSendContract.path.SourceId == self.client.ClientId() &&
		nextSendContract.path.DestinationId == self.destination {
		self.client.streamManager.authenticateStreamDestination(
			nextSendContract.path.StreamId,
			self.destination,
		)
	}
	nextSendContract.statsEntry = self.client.ContractManager().registerContractStats(
		nextSendContract.contractId,
		false,
		self.companionContract,
		nextSendContract.path,
		nextSendContract.transferByteCount,
	)
	// The contract carries the destination's `ProvideTlsCertificate`
	// commitment (possibly empty). Fold the chain into the session's
	// trusted-peer-cert set so the peer's TLS-handshake cert can be matched
	// against any cert version the destination has ever published — both
	// the cert in this contract and any cert in a previously seen contract.
	// An empty chain turns off verification entirely (the destination is
	// not committing to a TLS identity).
	//
	// In addition, contracts carry the destination's long-lived client
	// public identity key plus the destination's signature over the cert
	// chain by that key. Pass the public key to the session so it can
	// (a) verify the cert chain before trusting it (defeats a platform
	// MITM that substitutes the cert), and (b) verify the post-handshake
	// identity proof exchanged inside the per-peer TLS session (defeats
	// an active MITM that re-handshakes TLS on each leg).
	if self.session != nil {
		if 0 < len(nextSendContract.destinationClientPublicKey) {
			self.session.SetPeerClientPublicKey(ed25519.PublicKey(nextSendContract.destinationClientPublicKey))
		}
		self.session.AddTrustedPeerCertChain(
			nextSendContract.provideTlsCertificate,
			nextSendContract.destinationClientKeySignedTlsCertificate,
		)
	}
}

func (self *SendSequence) setContractAcked(nextSendContract *sequenceContract, ack bool) {
	if self.sendContract == nextSendContract {
		self.sendContractAcked = ack
		if ack {
			self.sendContractEverAcknowledged = true
			// The receiver holds the successor now. No-acknowledgement Packs
			// advance to it, and the predecessor's headroom has done its part
			// (FILLFRACTION.md).
			self.endNoAckHeadroom()
		}
		// the moment the contract is acknowledged is the moment a caller may
		// charge it (THROUGHPUTFIX §38.12)
		self.publishNoAckFastPath()
	}
}

// A failed terminal disposition must not promote an opening contract. The
// current-contract guard also prevents a late callback from mutating its
// replacement.
func (self *SendSequence) contractOpenAckCallback(
	nextSendContract *sequenceContract,
) AckFunction {
	return func(err error) {
		self.setContractAcked(nextSendContract, err == nil)
	}
}

func (self *SendSequence) send(
	frames []*protocol.Frame,
	ackCallback AckFunction,
	ack bool,
	forceUnwrapped bool,
) {
	self.sendRecord(
		frames,
		sendAckRecord{callback: ackCallback},
		noAckSendRecord{},
		ack,
		forceUnwrapped,
	)
}

func (self *SendSequence) sendRecord(
	frames []*protocol.Frame,
	ack sendAckRecord,
	noAckSend noAckSendRecord,
	ackRequired bool,
	forceUnwrapped bool,
) {
	self.sendRecordForSchedulingKey(
		frames,
		ack,
		noAckSend,
		ackRequired,
		forceUnwrapped,
		sendSchedulingKey{},
	)
}

func (self *SendSequence) sendRecordForSchedulingKey(
	frames []*protocol.Frame,
	ack sendAckRecord,
	noAckSend noAckSendRecord,
	ackRequired bool,
	forceUnwrapped bool,
	schedulingKey sendSchedulingKey,
) {
	var acks sendAckSet
	acks.add(ack)
	var noAckSends noAckSendSet
	noAckSends.add(noAckSend)
	self.sendRecordsForSchedulingKey(
		frames,
		acks,
		noAckSends,
		ackRequired,
		forceUnwrapped,
		schedulingKey,
	)
}

func (self *SendSequence) sendWithSetContract(
	sendFrames []*protocol.Frame,
	ackCallback AckFunction,
	ack bool,
	setContract bool,
	forceUnwrapped bool,
) {
	var acks sendAckSet
	acks.add(sendAckRecord{callback: ackCallback})
	self.sendWithSetContractRecords(
		sendFrames,
		acks,
		noAckSendSet{},
		ack,
		setContract,
		forceUnwrapped,
		sendSchedulingKey{},
		nil,
	)
}

// The announcement Pack of THROUGHPUTFIX §39.1: sequence-numbered,
// acknowledged, no data frames, carrying the successor's contract frame with
// `contract_ahead` set. It is charged to the current contract, like any other
// control Pack on this sequence, and it takes one admission slot.
func (self *SendSequence) sendContractAheadAnnouncement(
	aheadContract *sequenceContract,
	ackCallback AckFunction,
) {
	var acks sendAckSet
	acks.add(sendAckRecord{callback: ackCallback})
	self.sendWithSetContractRecords(
		nil,
		acks,
		noAckSendSet{},
		true,
		false,
		self.session != nil && self.session.contractControlNeedsPlaintext(),
		sendSchedulingKey{},
		aheadContract,
	)
}

func (self *SendSequence) sendRecords(
	sendFrames []*protocol.Frame,
	acks sendAckSet,
	noAckSends noAckSendSet,
	ack bool,
	forceUnwrapped bool,
) {
	self.sendRecordsForSchedulingKey(
		sendFrames,
		acks,
		noAckSends,
		ack,
		forceUnwrapped,
		sendSchedulingKey{},
	)
}

func (self *SendSequence) sendRecordsForSchedulingKey(
	sendFrames []*protocol.Frame,
	acks sendAckSet,
	noAckSends noAckSendSet,
	ack bool,
	forceUnwrapped bool,
	schedulingKey sendSchedulingKey,
) {
	if !ack && self.client != nil {
		self.client.sendNoAckWriteCount.Add(1)
	}
	self.sendWithSetContractRecords(
		sendFrames,
		acks,
		noAckSends,
		ack,
		false,
		forceUnwrapped,
		schedulingKey,
		nil,
	)
}

// Separates transport-local stream steering from the end-to-end path encoded
// in a TransferFrame.
func sendTransferPath(sourceId Id, destination TransferPath) TransferPath {
	return destination.LocalMask().AddSource(sourceId)
}

func (self *SendSequence) sendWithSetContractRecords(
	sendFrames []*protocol.Frame,
	acks sendAckSet,
	noAckSends noAckSendSet,
	ack bool,
	setContract bool,
	forceUnwrapped bool,
	schedulingKey sendSchedulingKey,
	aheadContract *sequenceContract,
) {
	self.sendWithSetContractDisposition(sendFrames, acks, noAckSends, ack,
		setContract, forceUnwrapped, schedulingKey, aheadContract, sendGroupDisposition{})
}

// What an unwinding initial write still owned reports this. The sequence is
// closing, like the one whose retained items report the same text.
var errSendSequenceUnwound = errors.New("Send sequence closed.")

// Reports original member ownership at the actual serialization boundary,
// without retaining another descriptor in the resulting resend item.
//
// Takes every frame and record it is given, at the call: it disposes each of
// them once on every exit, its refusal, success, or a writer, observer or hook
// that unwinds the sequence. Each claim below is cleared as its part is handed
// on; the deferred release disposes only what an unwind left here.
func (self *SendSequence) sendPreparedWithSetContractDisposition(
	sendFrames []*protocol.Frame,
	item *sendItem,
	noAckSends noAckSendSet,
	ack bool,
	setContract bool,
	forceUnwrapped bool,
	schedulingKey sendSchedulingKey,
	aheadContract *sequenceContract,
	disposition sendGroupDisposition,
	groupMemoryBytes ByteCount,
) bool {
	acks := item.acks
	disposeErr := errSendSequenceUnwound
	ownDisposition, ownFrames, ownRouteWrite, ownNoAck, ownItem := true, true, true, true, true
	defer func() {
		if ownDisposition {
			disposition.complete(false)
		}
		if ownFrames {
			for _, frame := range sendFrames {
				MessagePoolReturn(frame.MessageBytes)
			}
		}
		// Route-write phases precede the terminal one: a group's terminal
		// waits until every chunk has reported its first route write.
		if ownRouteWrite {
			item.acks.firstRouteWrite(disposeErr)
		}
		if ownNoAck {
			noAckSends.complete(disposeErr)
		}
		if ownItem {
			item.acks.invoke(disposeErr)
			self.returnSendItem(item)
		}
	}()
	sendTime := time.Now()
	messageId := NewId()

	var contractId *Id
	if charge := self.noAckHeadroomCharge; !ack && charge != nil {
		// a headroom debit names the contract it charged, one the receiver
		// holds (FILLFRACTION.md)
		self.noAckHeadroomCharge = nil
		contractId = &charge.contractId
	} else if self.sendContract != nil {
		contractId = &self.sendContract.contractId
	}
	var head bool
	var connectRace bool
	var queuedOpeningFeedback bool
	var sequenceNumber uint64
	if ack {
		// An announcement is never a head: a head carries the current
		// contract's frame, and this Pack's frame is the successor's. The
		// sequence is established by construction, since a delivery
		// acknowledgement is what let this sender announce at all.
		assign := func() {
			head = (0 == len(self.sendItems)) && aheadContract == nil
			sequenceNumber = self.nextSequenceNumber
			self.nextSequenceNumber += 1
		}
		if group, ok := disposition.target.(*parsedPacketGroup); ok &&
			group.nativeAckRetry != nil && group.nativeAckRetry.replay {
			attempt := group.nativeAckRetry
			// Contract/route/preparation can wait. Native feedback and this
			// ordinal assignment share the flow lock, so supersession either
			// rejects an unwritten retry or follows an immutable original.
			allowed := func() bool {
				attempt.update.stateLock.Lock()
				defer attempt.update.stateLock.Unlock()
				if err := attempt.replayDispositionWithLock(self); err != nil {
					disposeErr = err
					return false
				}
				assign()
				return true
			}()
			if !allowed {
				self.rollbackUnwrittenContractDebit(MessageByteCount(sendFrames))
				return false
			}
		} else if group, ok := disposition.target.(*parsedPacketGroup); ok && group.nativeSynOpeningChecksOrdinal() {
			// A newer offer, a race winner and the first wire ordinal share
			// the flow lock. Normal reliable custody owns each assigned item.
			allowed := func() bool {
				update := group.synRetry.update
				update.stateLock.Lock()
				defer update.stateLock.Unlock()
				if !group.nativeSynOpeningCurrentWithLock() {
					return false
				}
				assign()
				if disposition.start == 0 && disposition.end == 1 && len(sendFrames) == 1 && !item.deliverImmediately {
					connectRace = group.noteConnectedRaceOpeningWithLock(self, sequenceNumber)
					queuedOpeningFeedback = connectRace
				}
				return true
			}()
			if !allowed {
				disposeErr = newUnwrittenSendPackError(errNativeSynOpeningSuperseded)
				self.rollbackUnwrittenContractDebit(MessageByteCount(sendFrames))
				return false
			}
		} else {
			assign()
			if group, ok := disposition.target.(*parsedPacketGroup); ok && group.nativeRaceReset != nil &&
				disposition.start == 0 && disposition.end == 1 && len(sendFrames) == 1 && !item.deliverImmediately {
				connectRace = group.solicitConnectedRaceReset(self, sequenceNumber)
			}
		}
		if item.deliverImmediately && immediateIpHandshakeFrames(sendFrames) &&
			(!self.immediateGapYoung(sendTime) || self.immediateSlotsFull()) {
			// Keep the SYN-ACK ordered behind an aged gap. If its age
			// changed after admission, a full receipt ledger still requires
			// ordered delivery. Decide before deriving the wire identity.
			item.deliverImmediately = false
		}
		if item.deliverImmediately && self.sendContractFrameDue && aheadContract == nil {
			// This Pack brings the contract the stream changes to, and keeps
			// its place in it. A receiver that takes it out of its place can
			// go on counting the data behind it on the last contract.
			item.deliverImmediately = false
		}
		if item.deliverImmediately {
			messageId = immediateMessageId(self.client.ClientId(), self.sequenceId, sequenceNumber)
		}
	} else {
		head = false
		sequenceNumber = 0
	}
	if ack {
		disposition.retainMemory(item, groupMemoryBytes)
	}

	compactContractHead := head && self.sendContract != nil &&
		self.sendContractAcked && self.sendBufferSettings.CompactContractHead &&
		self.sendContract.compactContractRecoverySupported &&
		self.receiverHoldsContract(sendTime) &&
		!setContract

	// The contract this Pack carries a frame for, and why.
	//
	// An announcement carries the successor's frame and does not open it
	// (§39.1). A switch to a contract that was announced ahead carries the new
	// contract's frame on the first Pack under it: the receiver switches where
	// it switches today, when a verified frame reaches its `setContract`, and
	// re-registering an id it already holds is idempotent there. The design's
	// compact form for that switch — the contract id alone, on a compact head
	// — is not reachable mid-stream, because a head is a Pack with nothing
	// outstanding and an exhausted contract is replaced with the sequence in
	// flight; a contract id on an ordinary Pack debits the right contract but
	// does not move the receiver's current one. The frame costs a few hundred
	// bytes once per contract against a megabyte of data, and no round trip,
	// which is what the change is for.
	frameContract := self.sendContract
	// Only an acknowledged Pack carries a due frame: it is in sequence order,
	// so the receiver switches behind everything sent under the predecessor.
	// A no-acknowledgement Pack is handled on arrival, and the receiver
	// already holds the contract it names (FILLFRACTION.md).
	contractFrameDue := self.sendContractFrameDue && ack
	if aheadContract != nil {
		frameContract = aheadContract
	}
	var contractFrame *protocol.Frame
	var contractMessageBytes []byte
	if (setContract || aheadContract != nil || contractFrameDue ||
		head && !compactContractHead) && frameContract != nil {
		contractMessageBytes, _ = ProtoMarshal(frameContract.contract)
		if ack && aheadContract == nil {
			if offer := self.streamForwardingIntroduction(frameContract, messageId, sequenceNumber, sendTime); offer != nil {
				if !offer.grant.reciprocal || self.reciprocalOfferFitsH1(sendFrames, len(contractMessageBytes)) {
					withOffer := appendStreamForwardingOffer(contractMessageBytes, offer.wire[:])
					MessagePoolReturn(contractMessageBytes)
					contractMessageBytes = withOffer
				} else {
					self.forwardingOffer.CompareAndSwap(offer, nil)
				}
			}
		}
		contractFrame = &protocol.Frame{
			MessageType:  protocol.MessageType_TransferContract,
			MessageBytes: contractMessageBytes,
		}
		if aheadContract == nil {
			self.sendContractFrameDue = false
		}
	}

	// var path TransferPath
	// if self.sendContract == nil {
	// 	path = self.destination.AddSource(self.client.ClientId())
	// } else {
	// 	path = self.sendContract.path.LocalMask()
	// }
	// The destination mask may carry the platform-authenticated stream used to
	// select a local route. Stream identity is transport-local and must not be
	// copied into the end-to-end TransferFrame: the final endpoint consumes a
	// local-mask path, while every intermediary already knows which stream to
	// forward from the P2P transport that delivered the frame.
	path := sendTransferPath(self.client.ClientId(), DestinationId(self.destination))
	messageByteCount := MessageByteCount(sendFrames)

	// Session role/companion stamping (applies to both encodings below):
	// A server-role sequence is the peer's EncryptedControl carrier. Stamp its
	// role on every pack — including the non-EC open/contract packs that carry no
	// EC frame to derive it from — so the receiver maps the whole sequence to one
	// complement session; otherwise the open pack splits into a separate receive
	// sequence and the handshake bytes (ServerHello, identity proof) gap forever.
	// Only the server role is marked: a client-role stream is the unencrypted
	// default, already the receiver's complement, so it stays off the wire.
	// Companion mirrors the role stamp (for either role): stamped only when true,
	// since false is the receiver's default and stays off the wire.

	var transferFrameBytes []byte
	if 2 <= self.sendBufferSettings.ProtocolVersion {
		// hand-rolled marshal of the hot TransferFrame{Pack}: wire-identical to
		// the proto structs in the legacy branch below (verified byte-for-byte in
		// frame_protobuf_test.go), without the intermediate Pack/TransferFrame/Tag/
		// TransferPath structs, the Id.Bytes() escapes, or reflection.
		spf := sendPackFrame{
			path:                  path,
			messageId:             messageId,
			sequenceId:            self.sequenceId,
			sequenceNumber:        sequenceNumber,
			head:                  head,
			nack:                  !ack,
			deliverImmediately:    ack && item.deliverImmediately,
			connectRace:           connectRace,
			queuedOpeningFeedback: queuedOpeningFeedback,
			frames:                sendFrames,
			contractFrame:         contractFrame,
			tagSendTime:           uint64(sendTime.UnixMilli()),
			groupedAck:            ack && !self.sendBufferSettings.SuppressGroupedAck,
		}
		if contractId != nil && (!ack || compactContractHead || item.deliverImmediately) {
			spf.contractId = contractId
		}
		if self.encryptionRole == sequenceTlsRoleServer {
			spf.sessionRole = self.encryptionRole.toProtobuf()
			spf.sessionRoleSet = true
		}
		if self.encryptionCompanion {
			spf.companion = true
		}
		// Sequence discriminators (Pack fields 10/11/12) make the sender's
		// local route options and bounded logical lane receiver-visible, so
		// distinct sequences coexist instead of superseding each other (see
		// receiveSequenceHeadKey).
		spf.forceStream = self.forceStream
		spf.companionContract = self.companionContract
		spf.logicalLane = self.logicalLane
		spf.contractAhead = (aheadContract != nil)
		transferFrameBytes = marshalSendPackTransferFrame(&spf)
	} else {
		// legacy (<v2) path: build and marshal via the proto structs.
		// ProtoMarshal's reflection makes Pack.Frames escape in compiler
		// analysis. Clone this legacy-only slice so that conservative escape
		// does not also force the v2 coalescer's fixed frame array onto the heap.
		legacyFrames := slices.Clone(sendFrames)
		pack := &protocol.Pack{
			MessageId:             messageId.Bytes(),
			SequenceId:            self.sequenceId.Bytes(),
			SequenceNumber:        sequenceNumber,
			Head:                  head,
			Frames:                legacyFrames,
			ContractFrame:         contractFrame,
			Nack:                  !ack,
			Tag:                   self.rttWindow.openTag(sendTime),
			ForceStream:           self.forceStream,
			CompanionContract:     self.companionContract,
			LogicalLane:           self.logicalLane,
			ContractAhead:         (aheadContract != nil),
			DeliverImmediately:    ack && item.deliverImmediately,
			ConnectRace:           connectRace,
			QueuedOpeningFeedback: queuedOpeningFeedback,
			GroupedAck:            ack && !self.sendBufferSettings.SuppressGroupedAck,
		}
		if contractId != nil && (!ack || compactContractHead || item.deliverImmediately) {
			pack.ContractId = contractId.Bytes()
		}
		packBytes, _ := ProtoMarshal(pack)
		transferFrame := &protocol.TransferFrame{
			TransferPath: path.ToProtobuf(),
			Frame: &protocol.Frame{
				MessageType:  protocol.MessageType_TransferPack,
				MessageBytes: packBytes,
			},
		}
		if self.encryptionRole == sequenceTlsRoleServer {
			sessionRole := self.encryptionRole.toProtobuf()
			transferFrame.SessionRole = &sessionRole
		}
		if self.encryptionCompanion {
			sessionCompanion := true
			transferFrame.SessionCompanion = &sessionCompanion
		}
		transferFrameBytes, _ = ProtoMarshal(transferFrame)
		MessagePoolReturn(packBytes)
	}

	// Serialization owns its independent wire representation. Contract scratch
	// can retire now; original frames retire after their retained disposition.
	if contractMessageBytes != nil {
		MessagePoolReturn(contractMessageBytes)
	}

	*item = sendItem{
		transferItem: transferItem{
			messageId:        messageId,
			sequenceNumber:   sequenceNumber,
			messageByteCount: messageByteCount,
			memoryBudget:     item.memoryBudget,
			queueByteCount:   item.queueByteCount,
		},
		contractId: contractId,
		sendTime:   sendTime,
		resendTime: sendTime.Add(self.resendIntervalForPolicy(
			transferFlightPolicySnapshot{},
			1,
		)),
		ackTimeout:         self.ackTimeoutForPolicy(transferFlightPolicySnapshot{}),
		sendCount:          1,
		expectsAck:         ack,
		head:               head,
		hasContractFrame:   (contractFrame != nil),
		transferFrameBytes: transferFrameBytes,
		acks:               acks,
		forceUnwrapped:     forceUnwrapped,
		contractControl:    len(sendFrames) == 0 && (setContract || aheadContract != nil),
		lineFlow:           item.lineFlow,
		noBudget:           item.noBudget,
		deliverImmediately: ack && item.deliverImmediately,
		schedulingKey:      schedulingKey,
	}
	self.client.initialSendWriteCount.Add(1)
	self.client.initialSendFrameCount.Add(uint64(len(sendFrames)))
	self.client.initialSendMessageByteCount.Add(uint64(messageByteCount))
	if ack {
		// the wire is built: the item keeps what it holds
		self.settleRetainedSendItem(item, len(sendFrames))
		if ledger := self.client.payloadOwnerLedger; ledger != nil {
			ledger.update(transferPayloadOwnerSendAck, self.sequenceId[15], 1, int64(cap(item.transferFrameBytes)))
		}
		// Publish acknowledgement identity before any observer or route can expose
		// the bytes to the peer. A direct route can return its Ack synchronously
		// inside the write; validation must find the item instead of discarding that
		// progress and leaving resend admission closed until the recovery timer.
		if acks.retainPastAckTimeout() {
			self.protectRetainedAdmission()
		}
		// The sequence's retained item owners release it from here.
		ownItem = false
		if item.deliverImmediately {
			self.immediateSendCount++
			item.immediateCounted = true
		}
		self.resendQueue.stateLock.Lock()
		self.sendItems = append(self.sendItems, item)
		self.resendQueue.stateLock.Unlock()
		self.lastMessageTime = sendTime
		self.addResendItem(item)
	}
	ownDisposition = false
	disposition.complete(ack)
	if hook := self.sendBufferSettings.afterGroupDispositionForTest; hook != nil {
		hook(self, disposition, sendFrames)
	}
	disposition.retainSynRetry(self, sendFrames)
	// Report source ownership before pool return, still synchronously and
	// before any observer or writer. No deferred frame slice is retained.
	ownFrames = false
	for _, frame := range sendFrames {
		MessagePoolReturn(frame.MessageBytes)
	}

	var writeDisposition transferWriteDisposition
	c := func() error {
		var writeErr error
		writeDisposition, writeErr = self.writeMaybeWrappedBytes(
			item.transferFrameBytes,
			path,
			item.forceUnwrapped,
			item,
			false,
			false,
		)
		return writeErr
	}
	var err error
	if self.log.V(2).Enabled() {
		err = TraceWithReturn(
			fmt.Sprintf("[s]multi route write %s->%s...%s s(%s)", self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId),
			c,
		)
	} else {
		err = c()
		if err != nil {
			if self.log.V(1).Enabled() {
				self.log.Infof("[s]drop = %s", err)
			}
		}
	}
	if err == nil {
		item.transportWriteObserved = true
		item.acks.observeTransportWrite(writeDisposition.transportType)
		self.writeCount.Add(1)
		self.writeByteCount.Add(uint64(len(item.transferFrameBytes)))
	}
	// The first physical writer attempt is distinct from terminal reliable
	// acknowledgement. Coalesced records retain one phase per original Pack.
	ownRouteWrite = false
	acks.firstRouteWrite(err)
	// Requested NoAck completion is an initial route-write disposition, not a
	// wire-ack disposition. Invoke it once here even when an unacknowledged
	// opening contract temporarily forced this Pack onto the Ack lane.
	//
	// A failure here is the end of the road for these packs: there is no retry
	// by construction, and the error goes only to an acknowledgement callback
	// that is a no-op for IP callers and to an observer that is nil by
	// default. Count it, or it is a silent discard that looks like ordinary
	// loss (THROUGHPUTFIX §37.23).
	if err != nil && 0 < noAckSends.count {
		self.client.sendNoAckDiscardCount.Add(uint64(noAckSends.count))
	}
	ownNoAck = false
	noAckSends.complete(err)

	if ack {
		if err == nil {
			self.observeCarrierWrite(item, writeDisposition)
			recoveryStart := sendTime
			if item.pacingByteCount > 0 && item.rttH1 && item.pacingSentAtNanos != 0 {
				// Local pacing precedes the first physical attempt. It cannot
				// consume that attempt's ordinary recovery interval.
				recoveryStart = self.firstPhysicalRecoveryTime(item)
			}
			self.setResendTime(item, recoveryStart.Add(self.resendIntervalForItem(item, 1)))
			self.observeEarlyResendWrite(item)
		}
		if self.sendBuffer != nil && self.sendBuffer.afterInitialWriteQueuedForTest != nil {
			self.sendBuffer.afterInitialWriteQueuedForTest(self.id(), sequenceNumber)
		}
		// ignore the write error since the item will be resent
	} else {
		// immediately ack
		ownItem = false
		if err == nil {
			self.ackItem(item)
		} else {
			item.acks.invoke(err)
			self.returnSendItem(item)
		}
	}
	return true
}

// Whether the receiver of a new head can be taken to still have the contract it
// acknowledged (CompactContractHeadMaxQuietTime). The message before a head was
// acknowledged, so it reached the receiver after its first write, or it ran out
// of time without an acknowledgement (expireSendItem). In that case the receiver
// may have the contract no longer, and asks for it. A wall clock set forward
// reads as a sleep and costs one complete contract; one set back changes nothing
// (hostElapsed).
func (self *SendSequence) receiverHoldsContract(now time.Time) bool {
	maxQuietTime := self.sendBufferSettings.CompactContractHeadMaxQuietTime
	return maxQuietTime <= 0 || hostElapsed(self.lastMessageTime, now) < maxQuietTime
}

func (self *SendSequence) setHead(
	item *sendItem,
	forceFullContract bool,
) ([]byte, bool, error) {
	if self.log.V(1).Enabled() {
		self.log.Infof("[s]set head %s->%s...%s s(%s)\n", self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId)
	}

	// Only the head borrows the rewrite reserve: what a Pack behind it
	// borrowed would be out until that Pack is acknowledged, after the head.
	// Both callers rewrite only the head (receiveContractMissing ignores a
	// Pack behind it); the check keeps the reserve the head's regardless.
	var reserve *sendRewriteReserve
	if 0 < len(self.sendItems) && self.sendItems[0] == item {
		reserve = self.rewriteReserve.Load()
	}
	head, err := self.headFrame(item, forceFullContract, func(byteCount ByteCount) bool {
		return item.reserveFrameRewrite(reserve, byteCount)
	})
	if err != nil {
		return nil, false, err
	}
	self.prepareFifoRepair(item, head.originalTag, head.tag, forceFullContract)
	return head.transferFrameBytes, head.hasContractFrame, nil
}

type sendHeadFrame struct {
	transferFrameBytes []byte
	hasContractFrame   bool
	originalTag        sequenceTag
	tag                sequenceTag
}

// The item's Pack as the head of the sequence, with a tag of its own. The item stays as
// it is.
func (self *SendSequence) headFrame(item *sendItem, forceFullContract bool, reserve func(ByteCount) bool) (head sendHeadFrame, err error) {
	var transferFrame protocol.TransferFrame
	err = ProtoUnmarshal(item.transferFrameBytes, &transferFrame)
	if err != nil {
		return head, err
	}

	var pack *protocol.Pack
	if transferFrame.Pack != nil {
		pack = transferFrame.Pack
	} else {
		pack = &protocol.Pack{}
		err = ProtoUnmarshal(transferFrame.Frame.MessageBytes, pack)
		if err != nil {
			return head, err
		}
	}

	head.originalTag = sequenceTagFromProtocol(pack.Tag)
	pack.Head = true
	pack.Tag = self.rttWindow.OpenTag()
	// A non-head promoted after cumulative progress references the contract the
	// receiver already verified when that contract negotiated recovery support.
	// Explicit missing-state recovery is the only path that forces the complete
	// proof back onto a negotiated compact item.
	if item.contractId != nil && !item.hasContractFrame {
		sendContract, ok := self.openSendContracts[*item.contractId]
		if !ok {
			return head, errors.New("Missing send contract")
		}
		if !forceFullContract && self.sendBufferSettings.CompactContractHead &&
			sendContract.compactContractRecoverySupported {
			pack.ContractId = item.contractId.Bytes()
		} else {
			contractMessageBytes, marshalErr := ProtoMarshal(sendContract.contract)
			if marshalErr != nil {
				return head, marshalErr
			}
			pack.ContractFrame = &protocol.Frame{
				MessageType:  protocol.MessageType_TransferContract,
				MessageBytes: contractMessageBytes,
			}
			defer MessagePoolReturn(contractMessageBytes)
		}
	}

	if transferFrame.Pack != nil {
		transferFrame.Pack = pack
	} else {
		packBytes, err := ProtoMarshal(pack)
		if err != nil {
			return head, err
		}
		defer MessagePoolReturn(packBytes)
		transferFrame.Frame.MessageBytes = packBytes
	}

	if !reserve(ByteCount(proto.Size(&transferFrame))) {
		return head, ErrSendPackNotAdmitted
	}
	head.transferFrameBytes, err = ProtoMarshal(&transferFrame)
	if err != nil {
		return head, err
	}
	head.hasContractFrame = pack.ContractFrame != nil
	head.tag = sequenceTagFromProtocol(pack.Tag)
	return head, nil
}

// Rebuilds the still-pending compact head after the receiver explicitly says
// it lost the verified contract. This signal is receiver state recovery, not a
// delivery Ack or congestion event, so it schedules an immediate full proof
// without changing the item's timeout backoff.
//
// Only the head is rebuilt (owner 2026-12-21). A receiver asks only for a
// compact head, and a compact head is the oldest unacknowledged Pack for as
// long as it is outstanding, so a request naming a Pack behind the head is
// ignored. Rebuilt, that Pack would be a second head holding a second
// rewrite, and a head past the receiver's next number moves the receiver to
// it, past any earlier Pack it has not received, which it then takes for a
// retransmit and acknowledges without delivering. The Pack goes out under the
// receiver's current contract through its normal resend, in order, and once
// it is the head a request for it is answered.
func (self *SendSequence) receiveContractMissing(
	messageId Id,
	missingContractId Id,
) bool {
	item := self.resendQueue.GetByMessageId(messageId)
	if item == nil || item.contractId == nil ||
		*item.contractId != missingContractId || item.hasContractFrame {
		return false
	}
	if len(self.sendItems) == 0 || self.sendItems[0] != item {
		if self.log.V(1).Enabled() {
			self.log.Infof(
				"[s]%s->%s...%s s(%s) ignore missing contract %s for %d behind the head\n",
				self.client.ClientTag(),
				self.contractIntermediaryIds(),
				self.destination,
				self.contractMultiRouteWriterAlias.StreamId,
				missingContractId,
				item.sequenceNumber,
			)
		}
		return false
	}
	removed := self.detachResendItem(messageId)
	if removed != item {
		panic(errors.New("Missing item"))
	}
	transferFrameBytes, hasContractFrame, err := self.setHead(item, true)
	if err != nil {
		self.addResendItem(item)
		self.log.Errorf(
			"[s]%s->%s...%s s(%s) could not restore missing contract = %s\n",
			self.client.ClientTag(),
			self.contractIntermediaryIds(),
			self.destination,
			self.contractMultiRouteWriterAlias.StreamId,
			err,
		)
		return false
	}
	self.replaceSendItemFrame(item, transferFrameBytes)
	item.head = true
	item.hasContractFrame = hasContractFrame
	item.sendTime = time.Now()
	item.resendTime = item.sendTime
	item.recoveryKind = sendRecoveryContractMissing
	self.addResendItem(item)
	return true
}

/*
func (self *SendSequence) setTag(item *sendItem) ([]byte, error) {
	self.log.V(1).Infof("[s]set tag %s->%s...%s s(%s)\n", self.client.ClientTag(), self.intermediaryIds, self.destination, self.contractMultiRouteWriterAlias.StreamId)

	var transferFrame protocol.TransferFrame
	err := proto.Unmarshal(item.transferFrameBytes, &transferFrame)
	if err != nil {
		return nil, err
	}

	var pack protocol.Pack
	err = proto.Unmarshal(transferFrame.Frame.MessageBytes, &pack)
	if err != nil {
		return nil, err
	}

	pack.Tag = self.rttWindow.OpenTag()

	packBytes, err := proto.Marshal(&pack)
	if err != nil {
		return nil, err
	}
	transferFrame.Frame.MessageBytes = packBytes

	transferFrameBytesWithTag, err := proto.Marshal(&transferFrame)
	if err != nil {
		return nil, err
	}

	return transferFrameBytesWithTag, nil
}
*/

func (self *sendItem) unreliableRecoveryPolicy() transferFlightPolicySnapshot {
	return transferFlightPolicySnapshot{limited: self.unreliableCarrierObserved}
}

// observeCarrierWrite makes DATAGRAM recovery sticky for an item once any
// successful attempt can be lost below Transfer. A later reliable retry cannot
// prove that the earlier DATAGRAM was delivered, so the item keeps the shorter
// retry ceiling and longer lifetime until its Transfer ACK arrives. Otherwise
// the exact reliable route is remembered so route retirement can recover
// immediately without running a competing Transfer retransmit train.
func (self *SendSequence) observeCarrierWrite(
	item *sendItem,
	disposition transferWriteDisposition,
) {
	defer self.observeFifoRepairWrite(item, disposition)
	// A written item awaits an answer; silence runs until any acknowledgement.
	if self.retainedSilenceStart.IsZero() {
		self.retainedSilenceStart = time.Now()
	}
	departedLane := uint32(0)
	if item.carrierRoute != nil && item.carrierRoute != disposition.route {
		// A changed-carrier item no longer owns its old lane's probe. Read
		// that ownership before changing the route or setting the exclusion.
		if self.laneProvenRecovery(item) && self.laneOldestOutstanding(item.carrierRoute) == item {
			if slot := self.laneSlotFor(item.carrierRoute); 0 <= slot {
				departedLane = uint32(1) << uint(slot)
			}
		}
		item.carrierChanged = true
	}
	item.carrierRoute = disposition.route
	item.lastWriteMillis = uint32(time.Now().UnixMilli())
	self.observeLaneSend(item)
	if departedLane != 0 {
		self.promoteLaneHeads(departedLane, time.Now())
	}
	if !disposition.unreliable {
		if disposition.reliable && !item.unreliableCarrierObserved {
			item.reliableCarrierObserved = true
			item.reliableRoute = disposition.route
			item.hybridReliableCarrierObserved = disposition.hybridReliable
		} else {
			item.reliableCarrierObserved = false
			item.reliableRoute = nil
			item.hybridReliableCarrierObserved = false
		}
		return
	}
	item.reliableCarrierObserved = false
	item.reliableRoute = nil
	item.hybridReliableCarrierObserved = false
	item.unreliableCarrierObserved = true
	item.ackTimeout = max(
		item.ackTimeout,
		self.ackTimeoutForPolicy(item.unreliableRecoveryPolicy()),
	)
	self.ackLifetimes.update(item)
	self.trackUnreliableFlight(item)
}

// trackUnreliableFlight adds a message only after the selected carrier says
// this exact write can use a lossy lane. TCP still remains ACK-required on
// reliable lanes; this accounting controls admission, not delivery semantics.
func (self *SendSequence) trackUnreliableFlight(item *sendItem) {
	if item.noBudget || item.unreliableFlightTracked {
		return
	}
	item.unreliableFlightTracked = true
	item.unreliableFlowReserve = self.flightController.sendForKey(
		item.MessageByteCount(),
		item.schedulingKey,
	)
	if item.unreliableFlowReserve {
		self.client.unreliableFlowReserveUseCount.Add(1)
	}
	self.client.observeUnreliableFlight(self.flightController)
}

// observeItemAck reports acknowledgement evidence for the lane that carried
// the item: the per-route progress clock on the writer, the unreliable last-ack
// age, and reordering suspected when a scheduled gap resend was never needed.
func (self *SendSequence) observeItemAck(item *sendItem) {
	if item.recoveryKind == sendRecoverySelectiveGap {
		self.client.unreliableFlightGapReorderSuspected.Add(1)
	}
	if item.carrierRoute != nil {
		if observer, ok := self.contractMultiRouteWriter.(transferRouteAckProgressObserver); ok {
			observer.observeRouteAckProgress(item.carrierRoute)
		}
	}
	if item.unreliableCarrierObserved {
		self.client.unreliableCarrierLastAckNanos.Store(time.Now().UnixNano())
	}
}

// Whether the connection that took the item's newest write has been silent ever
// since, and a copy has been waited for already. The first write doesn't count:
// what is under way when a connection dies was written before its last answer.
// One that answers, only slowly, keeps its share of the copies. False where that
// can't be told.
func (self *SendSequence) carrierSilentSinceWrite(item *sendItem) bool {
	reader, ok := self.contractMultiRouteWriter.(transferRouteAckProgressReader)
	if !ok || item.carrierRoute == nil || item.sendCount < 2 {
		return false
	}
	age, answered := reader.RouteAckProgressAge(item.carrierRoute)
	// sinceWrite counts whole milliseconds. An answer in the one of the write
	// can't be an answer to it.
	return !answered || item.sinceWrite(time.Now()) <= age+time.Millisecond
}

func (self *SendSequence) releaseUnreliableFlight(item *sendItem) {
	if !item.unreliableFlightTracked {
		return
	}
	item.unreliableFlightTracked = false
	self.flightController.acknowledgeForKey(
		item.MessageByteCount(),
		item.schedulingKey,
		item.unreliableFlowReserve,
	)
	item.unreliableFlowReserve = false
	self.client.observeUnreliableFlight(self.flightController)
}

// deliveredBytesRingSize is how many delivery samples a sequence keeps.
//
// The cadence starts at ten milliseconds and grows to retain two effective
// round trips at longer delays. A rate must cover several acknowledgement
// bursts; projecting one burst's rate instead underfills or inflates a window.
// The ring is allocated only for a sequence whose settings turn one of the
// delivery-sized rules on, so an unconfigured client keeps none of it.
const deliveredBytesRingSize = 64

// The window rule's sampling cadence. Fine enough that a rate can be read
// across a short round trip, against the pacing-floor quarter that serves the
// reliable-admission bound, which reads a sum over a horizon and does not care
// (THROUGHPUTFIX §36.6: the 75 ms cadence is coarser than a 25 ms round trip,
// which is why the sum form cannot serve a short path).
const deliverySizedWindowSampleInterval = 10 * time.Millisecond

// The receive hold a legacy peer is known to hold, which is the ceiling until
// that peer advertises its own (THROUGHPUTFIX §37.12). It is the shipping
// `ReceiveQueueMaxByteCount`, memory-scaled exactly as the hold is, so a small
// host advertises less rather than more.
func receiveHoldShippingByteCount() ByteCount {
	return MemoryScaledByteCount(mib(2)+kib(512), kib(320))
}

// deliveredBytesSample is one running total of acknowledged bytes and when
// it was taken.
type deliveredBytesSample struct {
	atNanos      int64
	total        ByteCount
	serviceTotal ByteCount
}

// observeDeliveredBytes advances the ring on a cumulative acknowledgement.
// The running total only grows, so a sample is a checkpoint rather than a
// rate, and the ring is sized by time rather than by acknowledgement count.
func (self *SendSequence) observeDeliveredBytes(byteCount ByteCount, at time.Time) {
	self.observeAckedBytes(byteCount, byteCount, at)
}

// Retained-window bytes leave on the cumulative head; service bytes count
// exactly once, including SACKs. Filling a hole must not credit the already
// delivered suffix as a new, impossibly fast serialization burst.
func (self *SendSequence) observeAckedBytes(cumulative, serviced ByteCount, at time.Time) {
	self.observeAckedBytesWithServiceCredit(cumulative, serviced, windowServiceAckCredit{bytes: serviced}, at)
}

// Logical delivery remains worker-owned after physical service was published.
func (self *SendSequence) observeAckedBytesWithServiceCredit(cumulative, serviced ByteCount, credit windowServiceAckCredit, at time.Time) {
	self.observeAckedBytesForWrite(cumulative, serviced, credit, at, credit.firstSentAtNanos)
}

// Cumulative prefixes carry their earliest first-write timestamp even when
// every physical service byte was already credited by the ACK coalescer.
func (self *SendSequence) observeAckedBytesForWrite(cumulative, serviced ByteCount, credit windowServiceAckCredit, at time.Time, firstSentAtNanos int64) {
	if (cumulative <= 0 && serviced <= 0) || self.deliveredBytes == nil {
		return
	}
	self.observePacingServiceCredit(credit, at)
	interval := self.deliveredBytesSampleIntervalAt(at).Nanoseconds()
	self.deliveredBytesMutex.Lock()
	defer self.deliveredBytesMutex.Unlock()
	if self.windowQualityAfterNanos != 0 && firstSentAtNanos <= self.windowQualityAfterNanos {
		return
	}
	self.deliveredByteTotal += cumulative
	self.deliveredServiceByteTotal += serviced
	atNanos := at.UnixNano()
	if 0 < self.deliveredBytesCount {
		newest := self.deliveredBytes[self.deliveredBytesHead]
		if atNanos-newest.atNanos < interval {
			// Keep the checkpoint's time and total paired. New bytes belong
			// to the next checkpoint, not to the beginning of this interval.
			return
		}
	}
	self.deliveredBytesHead = (self.deliveredBytesHead + 1) % len(self.deliveredBytes)
	self.deliveredBytes[self.deliveredBytesHead] = deliveredBytesSample{
		atNanos:      atNanos,
		total:        self.deliveredByteTotal,
		serviceTotal: self.deliveredServiceByteTotal,
	}
	if self.deliveredBytesCount < len(self.deliveredBytes) {
		self.deliveredBytesCount += 1
	}
}

// The cadence the ring advances at. The window rule needs samples fine enough
// to read a rate across a short round trip; the reliable-admission bound reads
// a sum over a horizon and keeps the pacing-floor quarter it was built with.
func (self *SendSequence) deliveredBytesSampleInterval() time.Duration {
	return self.deliveredBytesSampleIntervalAt(self.client.feedbackTime(time.Now()))
}

// Timestamped callers keep feedback and its paired residence on one clock.
func (self *SendSequence) deliveredBytesSampleIntervalAt(at time.Time) time.Duration {
	if 0 < self.sendBufferSettings.DeliverySizedWindowScale {
		interval := deliverySizedWindowSampleInterval
		if self.rttWindow != nil {
			_, residence, sampled := self.receiverWindowTiming(at)
			if !sampled {
				residence = self.rttWindow.estimate(at).Min + self.ackCompressionResidence()
			}
			interval = self.deliveredBytesSampleIntervalForResidence(residence)
		}
		return interval
	}
	return self.sendBufferSettings.RttMinResendInterval / 4
}

// The window rule's cadence for a flight residence the caller already read.
// Keep two acknowledgement cycles in the fixed ring even at long RTTs, and
// leave two slots for checkpoint quantization.
func (self *SendSequence) deliveredBytesSampleIntervalForResidence(residence time.Duration) time.Duration {
	slots := time.Duration(max(1, len(self.deliveredBytes)-2))
	return max(deliverySizedWindowSampleInterval, (2*residence+slots-1)/slots)
}

// deliveredRate reports the bytes acknowledged between the newest sample and
// the newest sample at least minSpan older than it, with the span it actually
// measured over. A rate rather than a sum over a horizon: the ring advances on
// its own cadence, so a sum returns whatever happened since the newest sample
// older than the horizon, between one and twelve times a short round trip's
// worth depending on where the ring happened to sit (THROUGHPUTFIX §36.6).
// Dividing by the span it measured removes that dependence.
func (self *SendSequence) deliveredRate(minSpan time.Duration) (ByteCount, time.Duration, int64, bool) {
	if self.deliveredBytes == nil {
		return 0, 0, 0, false
	}
	self.deliveredBytesMutex.Lock()
	defer self.deliveredBytesMutex.Unlock()
	if self.deliveredBytesCount < 2 {
		return 0, 0, 0, false
	}
	newest := self.deliveredBytes[self.deliveredBytesHead]
	horizon := newest.atNanos - max(0, minSpan).Nanoseconds()
	older := newest
	for offset := 1; offset < self.deliveredBytesCount; offset += 1 {
		index := (self.deliveredBytesHead - offset + len(self.deliveredBytes)) %
			len(self.deliveredBytes)
		older = self.deliveredBytes[index]
		if older.atNanos <= horizon {
			break
		}
	}
	span := time.Duration(newest.atNanos - older.atNanos)
	if span <= 0 || span < minSpan {
		return 0, 0, 0, false
	}
	return max(0, newest.total-older.total), span, older.atNanos, true
}

// A serialized ACK train reveals service before a whole flight window has
// returned. A shared service retains its discovery peak for one stable
// feedback interval and uses a sustained rate when queue residence is observed.
// Isolated checkpoint fixtures use the bounded local history below.
func (self *SendSequence) deliveredServiceRate(horizon time.Duration, now time.Time) (ByteCount, ByteCount, ByteCount) {
	return self.deliveryServiceEstimate(horizon, now, true)
}

// Reading statistics must not advance the service hold used by the sender.
// Standalone sequence histories already have no read-side mutation.
func (self *SendSequence) deliveryServiceEstimate(horizon time.Duration, now time.Time, retain bool) (ByteCount, ByteCount, ByteCount) {
	if service := self.windowPacer.service; service != nil {
		return service.measure(horizon, now, retain)
	}
	if self.sendBufferSettings != nil {
		interval := self.deliveredBytesSampleIntervalAt(now)
		_, residence, sampled := self.receiverWindowTiming(now)
		if !sampled {
			residence = self.ackCompressionResidence()
			if self.rttWindow != nil {
				residence += self.rttWindow.estimate(now).Min
			}
		}
		horizon = standaloneDeliveryServiceHorizon(horizon, interval, residence)
	}
	return self.standaloneDeliveryServiceEstimate(horizon, now)
}

// A standalone history spans a few checkpoints past one flight residence,
// never more than the caller's horizon.
func standaloneDeliveryServiceHorizon(horizon, interval, residence time.Duration) time.Duration {
	return min(horizon, max(4*interval, residence+2*interval))
}

// Reads the standalone checkpoint history over a horizon the caller bounded.
func (self *SendSequence) standaloneDeliveryServiceEstimate(horizon time.Duration, now time.Time) (ByteCount, ByteCount, ByteCount) {
	self.deliveredBytesMutex.Lock()
	defer self.deliveredBytesMutex.Unlock()
	rate, latest := deliveryServiceRates(self.deliveredBytes, self.deliveredBytesHead, self.deliveredBytesCount, horizon, now)
	return rate, self.deliveredServiceByteTotal, latest
}

// Reads a standalone sequence's checkpoint history. The caller owns or locks
// the sample storage; managed sequences use the shared service clock above.
func deliveryServiceRates(samples []deliveredBytesSample, head, count int, horizon time.Duration, now time.Time) (ByteCount, ByteCount) {
	if count < 2 || horizon <= 0 {
		return 0, 0
	}
	cutoff := now.Add(-horizon).UnixNano()
	rate := ByteCount(0)
	latest := ByteCount(0)
	newer := samples[head]
	for offset := 1; offset < count; offset++ {
		index := (head - offset + len(samples)) % len(samples)
		older := samples[index]
		if span := newer.atNanos - older.atNanos; span > 0 {
			measured := float64(max(0, newer.serviceTotal-older.serviceTotal)) * float64(time.Second) / float64(span)
			measuredRate := ByteCount(math.MaxInt64)
			if measured < float64(math.MaxInt64) {
				measuredRate = ByteCount(measured)
			}
			if latest == 0 {
				latest = measuredRate
			}
			if newer.atNanos >= cutoff {
				rate = max(rate, measuredRate)
			}
		}
		newer = older
	}
	return rate, latest
}

// Records the receiver's latest advertised hold. Stored atomically because it
// is written from the acknowledgement worker and read by the send loop when it
// sizes its window.
func (self *SendSequence) observeReceiveWindowAdvertisement(ack receiveAckMessage) {
	// Every acknowledgement, advertised or not: a sender that has heard
	// nothing is blind and takes the floor bet, while one whose peer answers
	// without the field has a peer that does not advertise and takes its own
	// constant. Those are different facts and the window is different for
	// each (THROUGHPUTFIX §37.21).
	firstAck := !self.ackSeen.Load() && !self.ackSeen.Swap(true)
	if firstAck && !ack.receiveWindowSet {
		// the sequence's first acknowledgement, once, carrying no window:
		// capability evidence that the peer answers and does not advertise.
		// An advertising first acknowledgement is recorded below together
		// with its window, in one step, so that no reader can see the
		// acknowledgement without the window and take the peer for legacy.
		// It always steps: receiveWindowSet is set only after ackSeen.
		self.peerCapabilityRecorder.observeAck(self.destination)
	}
	if ack.ackCompressTimeoutSet {
		self.receiveAckCompressMicros.Store(uint64(ack.ackCompressTimeoutMicros) + 1)
	}
	if !ack.receiveWindowSet {
		return
	}
	if !self.receiveWindowSet.Load() || self.receiveWindowByteCount.Load() < uint64(ack.receiveWindowByteCount) {
		self.receiveWindowSetAtNanos.Store(self.client.feedbackArrivalNanos(time.Now()))
		// the first advertisement or an increase, the only acknowledgements
		// that can raise the peer's largest advertised value; the recorder
		// marks the acknowledgement itself observed in the same step
		self.peerCapabilityRecorder.observeReceiveWindow(self.destination, ByteCount(ack.receiveWindowByteCount))
	}
	self.receiveWindowByteCount.Store(uint64(ack.receiveWindowByteCount))
	self.receiveWindowSet.Store(true)
}

// Receiver-owned delay is bounded independently of this sender's queue. Using
// the raw mean RTT here would make a standing queue increase its own window.
func (self *SendSequence) ackCompressionResidence() time.Duration {
	if encoded := self.receiveAckCompressMicros.Load(); encoded != 0 {
		return time.Duration(encoded-1) * time.Microsecond
	}
	return defaultAckCompressTimeout
}

// The latest hold the receiver advertised, and whether it has advertised one.
// A peer that never has is legacy, and the window rule holds at the shipping
// receive hold against it rather than growing to a size it could not take.
func (self *SendSequence) receivedWindowAdvertisement() (ByteCount, bool) {
	if !self.receiveWindowSet.Load() {
		return 0, false
	}
	return ByteCount(self.receiveWindowByteCount.Load()), true
}

// Records an eviction for the next acknowledgement to carry, and wakes the ACK
// worker so that acknowledgement is not left to the next unrelated arrival.
func (self *ReceiveSequence) noteEviction(sequenceNumber uint64) {
	if self.ackWindow != nil {
		self.ackWindow.letGo(sequenceNumber)
	}
	self.keepEviction(sequenceNumber)
}

// An eviction that its acknowledgement could not carry waits for the next. The
// message may be held again by now.
func (self *ReceiveSequence) keepEviction(sequenceNumber uint64) {
	func() {
		self.evictedMutex.Lock()
		defer self.evictedMutex.Unlock()
		if evictionNoticeMaxCount <= len(self.evictedSequenceNumbers) {
			self.client.receiveQueueEvictionNoticeOverflow.Add(1)
			return
		}
		self.evictedSequenceNumbers = append(self.evictedSequenceNumbers, sequenceNumber)
	}()
	if self.ackWindow != nil {
		self.ackWindow.Wake()
	}
}

// Takes the pending evictions for one acknowledgement to carry.
func (self *ReceiveSequence) takeEvictions() []uint64 {
	self.evictedMutex.Lock()
	defer self.evictedMutex.Unlock()
	if len(self.evictedSequenceNumbers) == 0 {
		return nil
	}
	count := min(len(self.evictedSequenceNumbers), evictionNoticeAckMaxCount)
	evicted := self.evictedSequenceNumbers[:count:count]
	self.evictedSequenceNumbers = self.evictedSequenceNumbers[count:]
	return evicted
}

// Advertise a numerical encoded-byte ceiling measured from the delivered
// point. Capacity stays independent of free space: SACKed originals remain in
// the sender's encoded debt until cumulative retirement.
//
// This legacy field does not promise retained-cost or shared-sequence credit.
// Physical-root admission and conservative predecessor reservations may refuse
// before that encoded ceiling is reached. An optional cap keeps an experiment
// or owner policy independent of its logical hold and physical RX capacities.
//
// The RX term follows the budget root's live limit, its share of the root's
// nominal total, down to AdvertisedReceiveWindowRootFloorByteCount: a root
// cut by the memory brake or a measured reserve lowers what the peers may
// send, so they slow down instead of having it refused. The limit is a
// capacity too, never current free bytes.
func (self *ReceiveSequence) receiveWindowAdvertisement() uint64 {
	share := self.receiveBufferSettings.ReceiveQueueMaxByteCount
	if budget := self.receiveQueue.Budget(); budget != nil {
		numerator := uint64(self.receiveBufferSettings.AdvertisedReceiveWindowBudgetScaleNumerator)
		denominator := uint64(self.receiveBufferSettings.AdvertisedReceiveWindowBudgetScaleDenominator)
		encoded := func(physical ByteCount) ByteCount {
			if physical > 0 && 0 < numerator && numerator < denominator {
				// Divide first; the remaining uint8 products cannot overflow. The
				// numerical permission follows capacity, never current free bytes.
				value := uint64(physical)
				physical = ByteCount(value/denominator*numerator + value%denominator*numerator/denominator)
			}
			return physical
		}
		physical := budget.TotalByteCount()
		capacity := encoded(physical)
		if floor := self.receiveBufferSettings.AdvertisedReceiveWindowRootFloorByteCount; 0 < floor {
			// The floor bounds only how far the root takes this term down. It
			// never raises the leaf's own capacity or the other terms.
			if followed := encoded(budget.rootShareByteCount(physical)); followed < capacity {
				capacity = max(followed, min(capacity, floor))
			}
		}
		share = min(share, capacity)
	}
	if maximum := self.receiveBufferSettings.AdvertisedReceiveWindowMaxByteCount; maximum > 0 {
		share = min(share, maximum)
	}
	return uint64(max(0, share))
}

// How many samples the ring holds, for the window rule's evidence.
func (self *SendSequence) deliveredSampleCount() int {
	if self.deliveredBytes == nil {
		return 0
	}
	self.deliveredBytesMutex.Lock()
	defer self.deliveredBytesMutex.Unlock()
	return self.deliveredBytesCount
}

// deliveredBytesOver reports what this lane acknowledged in the last d: the
// running total now, less the total at the newest sample older than d. A
// scan of at most sixty-four entries, allocation-free.
func (self *SendSequence) deliveredBytesOver(d time.Duration, now time.Time) ByteCount {
	if self.deliveredBytes == nil || d <= 0 {
		return 0
	}
	self.deliveredBytesMutex.Lock()
	defer self.deliveredBytesMutex.Unlock()
	if self.deliveredBytesCount == 0 {
		return 0
	}
	horizon := self.client.feedbackTime(now).Add(-d).UnixNano()
	base := ByteCount(0)
	found := false
	for offset := range self.deliveredBytesCount {
		index := (self.deliveredBytesHead - offset + len(self.deliveredBytes)) %
			len(self.deliveredBytes)
		sample := self.deliveredBytes[index]
		if sample.atNanos <= horizon {
			base = sample.total
			found = true
			break
		}
	}
	if !found {
		// the whole history is inside the window; the oldest sample is the
		// earliest total this sequence can attribute
		oldest := (self.deliveredBytesHead - self.deliveredBytesCount + 1 +
			len(self.deliveredBytes)) % len(self.deliveredBytes)
		base = self.deliveredBytes[oldest].total
	}
	return max(0, self.deliveredByteTotal-base)
}

// What the window rule computed and the evidence it computed it from, carried
// together for the same reason the round-trip estimate is: a campaign has to
// confirm the rule engaged, and this program has twice run campaigns against
// settings that silently did nothing.
type SendWindowEstimate struct {
	// what the sequence may hold unacknowledged, which is the initial size
	// when the rule is off or holding
	Window ByteCount
	// Retained capacity before current hard permission limits, and the latest
	// sizing candidate. Sized and ServiceSized distinguish qualified evidence
	// from bootstrap, independently of whether retention admits the candidate.
	// Only admission can learn the candidate.
	LearnedWindow   ByteCount
	CandidateWindow ByteCount
	// Whether the current candidate has qualified delivery and RTT evidence.
	// Missing evidence preserves the last learned window; Reason names the gap.
	Sized  bool
	Reason string
	// While the line bounds Window, what it is without that. Zero otherwise.
	windowBeforeLine ByteCount
	// Serialization can qualify growth before a small opening has delivered
	// enough whole flights for the cumulative-rate history to qualify Sized.
	ServiceSized bool
	// the rate the window was computed from: bytes acknowledged over the span
	// they were acknowledged in. The delivery bound multiplies that rate by
	// WindowRoundTrip and the configured scale.
	DeliveredByteCount ByteCount
	Interval           time.Duration
	RoundTrip          time.Duration
	// Minimum path RTT plus the peer's maximum compression delay. Both
	// target and delivery use this residence; recovery timers keep raw RTT.
	WindowRoundTrip    time.Duration
	AckCompressTimeout time.Duration
	SampleCount        int
	// The opening, minimum working allowance, and current hard byte permission.
	// The target's RTT-dependent sizing passes through retention rather than
	// narrowing Ceiling and silently shrinking a previously learned window.
	Initial ByteCount
	Floor   ByteCount
	Ceiling ByteCount
	// Obtainable is the admission's quantity: the floor, plus what this queue
	// has already borrowed, plus what is unreserved right now. Reported for
	// diagnosis and never used as a clamp, because it is a transient.
	Obtainable ByteCount
	// Distinguish an effective target bound from a lower qualified candidate
	// that retention did not admit. Campaigns must not conflate these cases.
	TargetBound          bool
	CandidateTargetBound bool
	// A fresh, qualified cumulative interval can guide cold pacing before a
	// serialization pair exists. This rate is never derived from retained bytes.
	DeliveryByteRate ByteCount
	// Once-only delivery across this H1 service prices its common pacing
	// clock. Logical delivery and learned window sizing remain per sequence.
	AggregateDeliveryByteRate ByteCount
	// The same owner computes pacing from recently serialized delivery, so
	// writers consume its result without interpreting the target themselves.
	ServiceByteRate      ByteCount
	PacingByteRate       ByteCount
	ServiceEstablished   bool
	ServiceBacklogged    bool
	PacingProbeByteRate  ByteCount
	PacingProbeByteCount ByteCount
	// Until the shared service observes queueing, measured delivery only
	// bounds capacity from below, so pacing may release the admitted window
	// over one residence. The held rate is the pace last granted by
	// admission; without congestion evidence the pace does not fall below it.
	PacingDiscovery    bool
	PacingHeldByteRate ByteCount
}

// Admission retains qualified growth from cumulative delivery or measured
// serialization: scale times rate times window residence, limited by target
// sizing. An advertisement alone grants no learned capacity. Ordinary slow or
// missing evidence preserves the learned window while the pacer remains
// adaptive. Hard peer, shared-memory and configured-byte permissions clamp the
// effective window without erasing the learned value.
//
// Residence includes a measured path RTT and receiver wait/compression. The
// minimum and exact unloaded probes avoid treating the sender's own queue as
// propagation; the mean raw RTT also contains that queue. Without a memory
// budget the configured constant is retained within known byte limits.
//
// All its evidence is stamped on the client's feedback clock, so the estimate
// is taken on it too.
func (self *SendSequence) sendWindowEstimate(now time.Time) SendWindowEstimate {
	now = self.client.feedbackTime(now)
	return self.reasonResendBudgetBound(self.boundWindowByLine(self.boundWindowByLatency(self.estimateSendWindow(now, true, false), now), now))
}

// Report current evidence without allowing a statistics consumer to change
// which service rate a later physical drain probe will preserve.
func (self *SendSequence) sendWindowSnapshot(now time.Time) SendWindowEstimate {
	now = self.client.feedbackTime(now)
	return self.reasonResendBudgetBound(self.boundWindowByLine(self.boundWindowByLatencyWithObservation(self.estimateSendWindow(now, false, false), now, false), now))
}

// A generation-bound H1-only write uses physical pacing evidence even when
// the aggregate route set must retain mixed-carrier window and group bounds.
func (self *SendSequence) sendWindowPacingEstimate(now time.Time) SendWindowEstimate {
	now = self.client.feedbackTime(now)
	return self.reasonResendBudgetBound(self.boundWindowByLine(self.boundWindowByLatency(self.estimateSendWindow(now, true, true), now), now))
}

// A sequence the shared resend budget alone holds names the budget as its
// binding term. The window still reads what the sequence may hold, often the
// peer's whole advertisement, while the pool lends it nothing past one item.
func (self *SendSequence) reasonResendBudgetBound(estimate SendWindowEstimate) SendWindowEstimate {
	if self.resendBudgetBound.Load() {
		estimate.Reason = "budget-bound"
	}
	return estimate
}

// The loop starts or ends a wait on the shared resend budget alone. Only the
// send loop calls this; the client counts each start and notifies its
// provider (Client.resendBudgetBoundChanged).
func (self *SendSequence) setResendBudgetBound(bound bool) {
	if self.resendBudgetBound.Load() == bound {
		return
	}
	self.resendBudgetBound.Store(bound)
	if self.client != nil {
		self.client.resendBudgetBoundChanged(self.destination, bound)
	}
}

// Admission and statistics share one window rule. Only admission retains
// measured service for a later no-evidence interval.
func (self *SendSequence) estimateSendWindow(now time.Time, retainService bool, h1PacingWrite bool) (estimate SendWindowEstimate) {
	self.windowQualityLock.RLock()
	defer self.windowQualityLock.RUnlock()
	serviceGeneration := time.Time{}
	if service := self.windowPacer.service; service != nil {
		serviceGeneration = service.qualityGeneration()
	}
	// Bootstrap from the configured opening. Ordinary feedback may grow it;
	// only an explicit quality remeasurement may authorize a reduction.
	// Pacing remains continuously adaptive and hard byte bounds apply below.
	initial := self.sendBufferSettings.ResendQueueMaxByteCount
	floor := self.sendBufferSettings.ResendQueueMinByteCount
	if floor <= 0 {
		floor = initial
	}
	estimate = SendWindowEstimate{Window: initial, Initial: initial, Floor: floor}
	scale := self.sendBufferSettings.DeliverySizedWindowScale
	if scale <= 0 || self.deliveredBytes == nil {
		estimate.Reason = "the rule is off"
		return estimate
	}
	if self.sendBufferSettings.TargetGoodputByteRate > 0 {
		// Floating conversion outside the integer range is architecture
		// dependent. Saturate before converting both target-derived values.
		targetRate := float64(self.sendBufferSettings.TargetGoodputByteRate) / goodputFactor
		estimate.PacingByteRate = ByteCount(math.MaxInt64)
		if targetRate < float64(math.MaxInt64) {
			estimate.PacingByteRate = ByteCount(targetRate)
		}
		estimate.PacingProbeByteRate = estimate.PacingByteRate
		estimate.PacingProbeByteCount = max(0, initial)
		// Every return uses the common pacing scope, including a new sibling
		// with no local RTT or cumulative sizing history.
		defer self.finalizeWindowPacing(now, retainService, serviceGeneration, h1PacingWrite, &estimate)
		// Two compressed ACK intervals can measure one complete service
		// interval even when the first and last replies are partial. Bound
		// discovery to twice the ordinary opening window on slow services.
		if initial > 0 {
			extra := 2*float64(estimate.PacingProbeByteRate)*self.ackCompressionResidence().Seconds() - float64(initial)
			if extra > 0 {
				added := initial
				if extra < float64(initial) {
					added = ByteCount(math.Ceil(extra))
				}
				estimate.PacingProbeByteCount += min(added, ByteCount(math.MaxInt64)-initial)
			}
		}
		// Another logical sequence may already have measured this shared
		// service before this sequence has its first RTT sample.
		if service := self.windowPacer.service; service != nil {
			rate, supported, latest, proofAtNanos := service.measureCapacityEvidence(time.Second, now, retainService)
			if supported >= kib(4) {
				estimate.ServiceByteRate = rate
				if rate == 0 {
					estimate.ServiceByteRate = latest
				}
				estimate.ServiceEstablished = true
				estimate.ServiceBacklogged = service.backloggedCapacityAt(estimate.ServiceByteRate, proofAtNanos, now)
			}
		}
	}
	// The same refusal at the point of use, so a cell that sets the fields
	// directly cannot have both either. With delivery-bounded admission on,
	// the sender's limit comes from delivery over a resend timer rather than
	// from this window, and it would sit below the ceiling whatever the
	// ceiling says (THROUGHPUTFIX §38.13).
	if self.sendBufferSettings.ReliableAdmissionBoundedByDelivery {
		estimate.Reason = "delivery-bounded admission owns the limit"
		return estimate
	}

	// Memory it can see: absent a shared budget there is nothing bounding what
	// every sequence of a provider holds together, so the window holds at the
	// initial size rather than growing against a per-sequence maximum that
	// forty downloaders would multiply.
	budget := self.resendQueue.Budget()
	if budget == nil {
		// Not a small share: the absence of the surface. An unbudgeted process
		// keeps today's constant rather than falling to a floor, which would
		// make every unbudgeted provider slower the moment the rule is on
		// (THROUGHPUTFIX §37.22). Named so it is legible rather than silent.
		// Holding the constant does not grant permission to exceed known
		// limits. Apply them even though memory cannot authorize growth.
		if configured := self.sendBufferSettings.DeliverySizedWindowCeilingByteCount; configured > 0 {
			estimate.Window = min(estimate.Window, configured)
		}
		if advertised, ok := self.receivedWindowAdvertisement(); ok {
			estimate.Window = min(estimate.Window, advertised)
		}
		estimate.Floor = min(estimate.Floor, estimate.Window)
		estimate.Ceiling = estimate.Window
		estimate.Reason = "no memory budget: holding today's constant within known limits"
		return estimate
	}
	// The share: what this queue's pool would lend it at full demand, read now
	// rather than frozen when the settings were built. The static permission
	// ceiling (THROUGHPUTFIX §38.9).
	//
	// Two things this deliberately is not. It is not the initial size: the
	// initial is a starting value the rule climbs away from and never a bound,
	// and defaulting the ceiling to it made every later term a minimum taken
	// against two mebibytes. And it is not `Available`, the admission's
	// quantity: that is a transient, zero whenever the pool happens to be
	// reserved elsewhere at that instant, and reading a transient as a limit
	// pins the window at its floor for reasons that have nothing to do with
	// the path. Obtainable is reported below for diagnosis and clamps nothing.
	//
	// A share of nothing is not the absence of a pool, which returned above. It
	// is a pool the other attached queues' floors take whole, which lends this
	// sequence nothing past its own floor, so the ceiling is the floor. Read as
	// no pool, it took the whole pool instead, and the queue whose floor filled
	// the pool raised every window from its floor to the pool.
	ceiling := self.resendQueue.LendableByteCount()
	ceiling = max(ceiling, floor)
	configuredCeiling := self.sendBufferSettings.DeliverySizedWindowCeilingByteCount
	if 0 < configuredCeiling {
		ceiling = min(ceiling, configuredCeiling)
	}
	estimate.Obtainable = self.resendQueue.ObtainableByteCount()

	// The receiver it can see, and the three cases are different facts
	// (THROUGHPUTFIX §37.21).
	//
	// Advertised: capacity grants permission but does not measure delivery.
	// The learned window starts small and grows within that permission.
	//
	// Answered without the field: a peer that does not advertise gets today's
	// window at this sender's own scale. Not the shipping hold constant, which
	// would be a raise on no evidence, and not the blind floor, which would be
	// a regression for every peer not yet updated. The status quo, whose stall
	// guard two mitigates.
	//
	// Silent: still blind, and a blind sender may assume only what every
	// receiver already ships, the receive hold's floor. That is a constant the
	// receiver owns rather than one configured here, which is the distinction
	// that removes the third knob: the surface is a target and a budget, and
	// the initial size is read rather than chosen. The blind period is one
	// round trip, not the life of the sequence, and it is ordinarily free: the
	// encryption handshake rides this sequence and is sent acknowledged, so
	// the advertisement returns before the first data pack, and where data
	// does come first a TCP flow needs four or five round trips of slow start
	// to reach 320 KiB of congestion window, so this window is not the binder
	// meanwhile. Only a datagram source at full rate on a fresh sequence pays
	// it, once per sequence, and it pays one round trip rather than a ramp.
	stepAtNanos := int64(0)
	if advertised, ok := self.receivedWindowAdvertisement(); ok {
		// An advertisement limits admission independently of learned capacity.
		ceiling = min(ceiling, advertised)
		stepAtNanos = self.receiveWindowSetAtNanos.Load()
	} else if self.ackSeen.Load() {
		ceiling = min(ceiling, initial)
	} else {
		// Blind: assume only what every receiver already ships, and never more
		// than this sender would have sent anyway. The bet is a reduction, not
		// a licence — on any configuration whose own constant is below the
		// receive hold's floor, the constant is the more conservative of the
		// two and is what a blind sender takes.
		ceiling = min(ceiling, min(defaultInitialWindowByteCount(), initial))
	}
	estimate.Ceiling = ceiling
	// A local working floor grants memory, not permission to overrun a
	// smaller peer or an explicit deployment ceiling.
	floor = min(floor, ceiling)
	estimate.Floor = floor
	// The rule, stated here because the next layer to gain an initial size
	// will need it and because omitting it is what this implementation got
	// wrong first.
	//
	// A peer's advertised bound is the outermost clamp. It applies to the
	// initial bet before there are samples and to the sized window after, from
	// the first Pack rather than from the first sample. A receiver's capacity
	// does not depend on the sender having measured a round trip, and
	// §37.16's rule — outstanding-from-delivered at most the advertised
	// capacity — has to hold from the first Pack or the opening burst is
	// exactly what overruns the hold. Measured before this clamp existed: a
	// 4 MiB initial against a 256 KiB advertised hold gave 35 evictions and
	// 330 refused arrivals while the sized window was reporting 64 KiB, which
	// is a window rule that looks correct in its own fields and overruns the
	// receiver anyway.
	//
	// The same applies to every layer that later takes its initial bet from
	// §37.4's configuration surface: the bet is what a layer believes about a
	// path it has not measured, and a bound its peer has stated is not a
	// belief. Clamp the bet, not only the estimate.
	estimate.Window = min(max(initial, floor), ceiling)
	serviceCandidate := ByteCount(0)
	serviceTargetBound := false
	// Candidate computation below never teaches an advertised maximum on its
	// own. Statistics report the last admitted value without learning growth.
	defer func() {
		candidate := estimate.Window
		candidateTargetBound := estimate.Sized && estimate.TargetBound && estimate.Reason == "target"
		serviceCandidateChosen := estimate.ServiceSized && (!estimate.Sized || candidate < serviceCandidate)
		if serviceCandidateChosen {
			candidate, candidateTargetBound = serviceCandidate, serviceTargetBound
			estimate.Reason = "measured service"
			if candidateTargetBound {
				estimate.Reason = "target"
			}
		}
		if self.beforeWindowRetentionForTest != nil {
			self.beforeWindowRetentionForTest()
		}
		qualified := estimate.Sized || estimate.ServiceSized
		fresh := false
		if service := self.windowPacer.service; service != nil && self.transferFlightPolicy().h1Only {
			var current bool
			current, fresh = service.qualityEstimateGeneration(serviceGeneration)
			qualified = qualified && current
		} else if self.rttWindow != nil && estimate.Sized {
			fresh = self.rttWindow.freshQualityEstimate()
		}
		learned := self.windowSize.estimateAt(max(initial, floor), candidate, qualified, retainService, now, fresh)
		estimate.LearnedWindow, estimate.CandidateWindow = learned, candidate
		estimate.Window = min(max(learned, floor), ceiling)
		estimate.CandidateTargetBound = candidateTargetBound
		estimate.TargetBound = candidateTargetBound && estimate.Window == candidate
		if estimate.Window != candidate {
			estimate.Reason = "retained window"
			if estimate.Window == ceiling {
				estimate.Reason = estimate.bindingTerm(self, configuredCeiling)
			}
		} else if serviceCandidateChosen && estimate.Window == ceiling {
			estimate.Reason = estimate.bindingTerm(self, configuredCeiling)
		}
	}()

	// A new sibling may already have shared receiver timing before its own
	// first ACK. Read that evidence before the local cold-window decision.
	adjustedRoundTrip, receiverResidence, receiverSampled := self.receiverWindowTiming(now)
	roundTrip := self.rttWindow.estimate(now)
	pathRoundTrip := self.observePathRoundTripAt(roundTrip.Min, roundTrip.MinSampleAt, now, retainService)
	if !roundTrip.Sampled() && !receiverSampled {
		estimate.Reason = "no round trip samples"
		return estimate
	}
	estimate.RoundTrip = roundTrip.Min
	if receiverSampled {
		estimate.RoundTrip = adjustedRoundTrip
	} else if service := self.windowPacer.service; service != nil {
		estimate.RoundTrip = max(estimate.RoundTrip, service.roundTripEvidence(now).minimum)
	}
	if override := self.sendBufferSettings.windowRoundTripOverrideForTest; override != nil {
		estimate.RoundTrip = max(0, *override)
	}
	estimate.AckCompressTimeout = self.ackCompressionResidence()
	if override := self.sendBufferSettings.ackCompressionResidenceOverrideForTest; override != nil {
		estimate.AckCompressTimeout = max(0, *override)
	}
	estimate.WindowRoundTrip = estimate.RoundTrip + estimate.AckCompressTimeout
	if receiverSampled && self.sendBufferSettings.windowRoundTripOverrideForTest == nil && self.sendBufferSettings.ackCompressionResidenceOverrideForTest == nil {
		// A measured receiver queue/application wait still occupies flight.
		// Pinned per-sample compression reserves only residence not observed.
		estimate.WindowRoundTrip = receiverResidence
	}
	// A queue-inflated round trip would size the window from its own queue.
	if 0 < pathRoundTrip {
		if pathRoundTrip < estimate.RoundTrip {
			estimate.RoundTrip = pathRoundTrip
		}
		if limit := pathRoundTrip + estimate.AckCompressTimeout + self.sendBufferSettings.WindowLatencyBudget; limit < estimate.WindowRoundTrip {
			estimate.WindowRoundTrip = limit
		}
	}
	estimate.SampleCount = self.deliveredSampleCount()
	// The cadence and the standalone horizon size from the same receiver
	// timing read above, rather than each scanning the ring again.
	sampleResidence := receiverResidence
	if !receiverSampled {
		sampleResidence = roundTrip.Min + self.ackCompressionResidence()
	}
	sampleInterval := self.deliveredBytesSampleIntervalForResidence(sampleResidence)
	serviceHorizon := max(2*estimate.WindowRoundTrip, 4*sampleInterval)
	var service, serviceSupported, latestService ByteCount
	var serviceProofAtNanos int64
	if sharedService := self.windowPacer.service; sharedService != nil {
		service, serviceSupported, latestService, serviceProofAtNanos = sharedService.measureCapacityEvidence(serviceHorizon, now, retainService)
	} else {
		// Standalone checkpoint histories have no shared physical epochs.
		service, serviceSupported, latestService = self.standaloneDeliveryServiceEstimate(
			standaloneDeliveryServiceHorizon(serviceHorizon, sampleInterval, sampleResidence), now)
	}
	estimate.ServiceByteRate = service
	// A few complete data frames establish serialization even when the
	// opening window takes seconds to drain on a slow link. Requiring that
	// whole window kept using the optimistic startup rate in the meantime.
	estimate.ServiceEstablished = min(initial, kib(4)) <= serviceSupported
	if service == 0 && estimate.ServiceEstablished {
		// An idle or recovery-only interval supplies no new delivery
		// evidence. Preserve the latest measured service rather than
		// raising a known slow path back to its optimistic initial rate.
		estimate.ServiceByteRate = latestService
	}
	if estimate.PacingByteRate > 0 {
		if service := self.windowPacer.service; service != nil {
			estimate.ServiceBacklogged = service.backloggedCapacityAt(estimate.ServiceByteRate, serviceProofAtNanos, now)
		}
	}

	// The target's own bandwidth-delay product, so a path faster than the
	// target does not take more than the target (§37.4). Framed bytes, so the
	// goodput target divides by the factor §36.3 derives.
	sizingCeiling := ceiling
	if 0 < self.sendBufferSettings.TargetGoodputByteRate {
		targetBytes := float64(self.sendBufferSettings.TargetGoodputByteRate) * estimate.WindowRoundTrip.Seconds() / goodputFactor
		targetWindow := ByteCount(math.MaxInt64)
		if targetBytes < float64(math.MaxInt64) {
			targetWindow = ByteCount(max(0, targetBytes))
		}
		if bounded := max(targetWindow, floor); bounded < sizingCeiling {
			sizingCeiling = bounded
			estimate.TargetBound = true
		}
	}
	// A window-limited opening cannot fill a multi-RTT delivery history at
	// the measured serialization rate. That independent service observation
	// can already size its required flight; an advertisement or one reply
	// alone supplies no positive measured rate and cannot take this path.
	if estimate.ServiceEstablished && estimate.ServiceByteRate > 0 && estimate.WindowRoundTrip > 0 &&
		(self.windowPacer.service == nil || self.transferFlightPolicy().h1Only) {
		serviceBytes := float64(estimate.ServiceByteRate) * estimate.WindowRoundTrip.Seconds() * float64(scale)
		serviceCandidate = ByteCount(math.MaxInt64)
		if serviceBytes < float64(math.MaxInt64) {
			serviceCandidate = ByteCount(serviceBytes)
		}
		serviceCandidate = min(max(serviceCandidate, floor), sizingCeiling)
		estimate.ServiceSized = true
		serviceTargetBound = estimate.TargetBound && serviceCandidate == sizingCeiling
	}

	// the rate must span several acknowledgement bursts, and at least a couple
	// of round trips where those are long
	minSpan := max(
		2*estimate.WindowRoundTrip,
		4*sampleInterval,
	)
	delivered, span, spanStartNanos, ok := self.deliveredRate(minSpan)
	if !ok {
		estimate.Reason = "no delivery rate samples"
		return estimate
	}
	estimate.DeliveredByteCount = delivered
	estimate.Interval = span

	// Delivery must belong to the current receiver permission and proved RTT
	// history. Its candidate is separate from the retained admission window.
	if service := self.windowPacer.service; service != nil && self.transferFlightPolicy().h1Only {
		stepAtNanos = max(stepAtNanos, service.windowDeliveryStep())
	}
	if spanStartNanos < stepAtNanos {
		estimate.Reason = "delivery measured before the window stepped"
		return estimate
	}
	estimate.Sized = true
	// A current whole-flight interval is a conservative pacing fallback, not
	// physical serialization evidence. Tiny control traffic and old endpoints
	// cannot reprice data; positive service remains authoritative in the pacer.
	latestDelivery := time.Unix(0, spanStartNanos).Add(span)
	if delivered > 0 && min(initial, kib(4)) <= delivered &&
		!now.Before(latestDelivery) && now.Sub(latestDelivery) <= minSpan &&
		(self.windowPacer.service == nil || self.transferFlightPolicy().h1Only) {
		deliveryRate := float64(delivered) / span.Seconds()
		estimate.DeliveryByteRate = ByteCount(math.MaxInt64)
		if deliveryRate < float64(math.MaxInt64) {
			estimate.DeliveryByteRate = ByteCount(deliveryRate)
		}
	}
	estimate.Window = sizingCeiling
	// The optional peer delay can be minutes. Multiply at 128-bit precision
	// before dividing, so a valid large residence cannot wrap a busy window.
	hi, lo := bits.Mul64(uint64(delivered), uint64(estimate.WindowRoundTrip))
	perRoundTrip, _ := bits.Div64(hi, lo, uint64(span)) // span >= 2 * residence
	estimate.Reason = estimate.bindingTerm(self, configuredCeiling)
	if estimate.TargetBound {
		estimate.Reason = "target"
	}
	if perRoundTrip <= uint64(estimate.Window)/uint64(scale) {
		capped := ByteCount(uint64(scale) * perRoundTrip)
		if capped < estimate.Window {
			estimate.Window = max(capped, floor)
			estimate.Reason = "delivery"
		}
	}
	return estimate
}

// Names the bound the window landed on, so a flow that cannot reach the target
// says why in its own fields rather than sitting silently at a number. That
// visibility is the difference between this rule and the constants it
// replaces: a phone on a long path is bound by its advertised capacity and
// says so, where before it was bound by a constant and said nothing.
func (self SendWindowEstimate) bindingTerm(sequence *SendSequence, configuredCeiling ByteCount) string {
	if self.Window <= self.Floor {
		return "floor"
	}
	if self.Window < self.Ceiling {
		return "the initial bet"
	}
	// The target first, because a target-clamped window is the one case a
	// reader must be able to recognise without checking anything else
	// (THROUGHPUTFIX §40). At short round trips the target is the binding
	// clamp rather than the window, so a comparison between two
	// target-clamped arms cannot show a window effect at all — both arms are
	// measuring the target. That was found by audit, and an audit is the wrong
	// instrument: anything that reports a window has to report which term
	// bound it, so a reader can tell a target-clamped comparison from a
	// meaningful one at a glance.
	if self.TargetBound {
		return "the target"
	}
	if advertised, ok := sequence.receivedWindowAdvertisement(); ok &&
		advertised <= self.Ceiling {
		return "the peer's advertised capacity"
	}
	if configuredCeiling > 0 && configuredCeiling <= self.Ceiling {
		return "the configured byte ceiling"
	}
	if share := sequence.resendQueue.LendableByteCount(); 0 < share &&
		share <= self.Ceiling {
		return "the memory budget's share"
	}
	return "sized"
}

// reliableAdmissionByteLimit is what this sequence may hold unacknowledged
// on a reliable lane: what the lane delivered over one scaled round trip,
// never below the per-sequence floor. A lane may hold what it has shown it
// can carry, which is a statement about the lane rather than an estimate of
// its rate (FLIGHTGATEFIX §22).
// The bytes a reliable lane has shown it can carry over one round trip.
//
// The horizon is the measured minimum round trip, not the scaled resend timer.
// Those are different quantities and the difference is the interval defect
// THROUGHPUTFIX §36.7 corrected for the window rule: ScaledRtt is floored at
// RttMinResendInterval, 300 ms, so on a 25 ms path it reads twelve times the
// round trip and on a 6.7 ms path forty-five. Measured across three paths
// before that correction: 300 ms flat against real round trips of 6.7, 27 and
// 102 ms, an overshoot of 2.9 to 44.8 times. A bound that admits what the lane
// delivered over the last twelve round trips is not a bandwidth-delay product.
//
// This is the same defect in a second place. It ships off, so it has never
// been the binder, but a campaign turning it on would have reimposed at
// admission exactly what the window rule had just removed.
func (self *SendSequence) reliableAdmissionByteLimit(now time.Time) ByteCount {
	floor := self.sendBufferSettings.ResendQueueMinByteCount
	horizon := self.rttWindow.ScaledRtt()
	if estimate := self.rttWindow.Estimate(); estimate.Sampled() && 0 < estimate.Min {
		horizon = estimate.Min
	}
	delivered := self.deliveredBytesOver(horizon, now)
	return max(floor, delivered)
}

// reliableUnackedBytes is what the reliable lane holds: everything awaiting
// acknowledgement less what the unreliable flight already bounds.
func (self *SendSequence) reliableUnackedBytes() ByteCount {
	_, queued := self.resendQueue.QueueSize()
	if self.flightController == nil {
		return queued
	}
	return max(0, queued-self.flightController.byteCount)
}

// reliableAdmissionAvailable reports whether a new Pack may be admitted to
// a reliable lane now. It applies to a Pack whose write would be
// reliable-only, and to every new Pack when no unreliable carrier is
// active; retransmits, probes and gap recoveries are not admissions.
func (self *SendSequence) reliableAdmissionAvailable(
	policy transferFlightPolicySnapshot,
	now time.Time,
) bool {
	if !self.sendBufferSettings.ReliableAdmissionBoundedByDelivery {
		return true
	}
	if policy.limited && !self.reliableOnlyWrite(policy) {
		// the unreliable flight admits this Pack and bounds it already
		return true
	}
	limit := self.reliableAdmissionByteLimit(now)
	if self.sendBufferSettings.ResendQueueMinByteCount < limit {
		for {
			current := self.client.reliableAdmissionByteLimitMinimum.Load()
			if current != 0 && current <= uint64(limit) {
				break
			}
			if self.client.reliableAdmissionByteLimitMinimum.CompareAndSwap(current, uint64(limit)) {
				break
			}
		}
	}
	return self.reliableUnackedBytes() < limit
}

// unreliableFlightGates reports whether a full unreliable flight must stop
// admitting packs. That is only the case when no reliable carrier is active:
// with one, the overflow is written reliable-only instead of stalling the
// sequence (and, on a client, its entire receive path behind it).
// observeAckRtt feeds the sequence's RTT window from an acknowledged item,
// except for items carried by an unreliable lane. A direct datagram lane
// answers in ~20 ms while the relay carrier takes 150-300 ms; mixing both into
// one window drags the scaled RTO down to its floor and every relay-carried
// item is resent before its ACK can arrive (thousands of spurious timeout
// resends per second while p2p is live). The unreliable lane has its own
// bounded recovery policy and does not depend on this estimate.
func (self *SendSequence) observeAckRtt(item *sendItem, tag sequenceTag) {
	if !tag.set || item == nil || item.unreliableCarrierObserved || self.receiverRttObserved(item) {
		return
	}
	self.rttWindow.closeSendTimeForWrite(tag.sendTime, time.Now(), item.pacingSentAtNanos)
}

func (self *SendSequence) unreliableFlightGates(
	policy transferFlightPolicySnapshot,
) bool {
	return self.flightController.limited && !policy.reliableRouteAvailable
}

// reliableOnlyWrite reports whether the next write must avoid the unreliable
// carrier because its flight is full and a reliable carrier can take it.
func (self *SendSequence) reliableOnlyWrite(
	policy transferFlightPolicySnapshot,
) bool {
	return reliableOnlyFlightWrite(policy, self.flightController, self.sendBufferSettings.UnreliableFloorSingleFlight)
}

// Project scalar admission only. The authoritative generation must remain for
// the outer owner's retired-carrier recovery; this shallow copy never mutates
// its shared per-flow map or sends/acknowledges an item.
func (self *SendSequence) projectedReliableOnlyWrite(policy transferFlightPolicySnapshot) bool {
	controller := *self.flightController
	controller.applyPolicy(policy)
	return reliableOnlyFlightWrite(policy, &controller, self.sendBufferSettings.UnreliableFloorSingleFlight)
}

// Pacing and dispatch project the same fresh flight decision without consuming
// the authoritative generation. The selector binds these facts to its snapshot.
func (self *SendSequence) h1PacingWrite(policy transferFlightPolicySnapshot, reliableOnlyRequested bool) bool {
	if reliableOnlyRequested || self.projectedReliableOnlyWrite(policy) {
		return policy.h1ReliableWriteOnly
	}
	return policy.h1WriteOnly
}

// A floor-limited carrier proves one outstanding message while an available
// reliable route carries overflow. Reads never spend flight admission.
func reliableOnlyFlightWrite(policy transferFlightPolicySnapshot, controller *sendFlightController, floorSingleFlight bool) bool {
	if !policy.reliableRouteAvailable || !controller.limited {
		return false
	}
	if !controller.canSend() {
		return true
	}
	return floorSingleFlight && controller.atFloor() && 0 < controller.messageCount
}

// observeUnreliableResendTimeout applies the RTO of an unreliable-tracked item.
// An RTO is the only congestion evidence available for a lost tail or a lost
// cumulative Ack. QUIC does not retransmit the DATAGRAM payload, so its
// lower-layer congestion response cannot release this Transfer flight; halve
// admission before retrying. When a reliable carrier is active the resend goes
// there, so the item leaves the unreliable flight now instead of holding the
// whole sequence until the (possibly dead) unreliable carrier acknowledges it.
// Returns whether the resend must be written reliable-only.
func (self *SendSequence) observeUnreliableResendTimeout(
	item *sendItem,
	policy transferFlightPolicySnapshot,
) bool {
	self.client.unreliableFlightTimeoutCount.Add(1)
	self.observeUnreliableFlightLoss(item)
	if !policy.reliableRouteAvailable {
		self.client.observeUnreliableFlight(self.flightController)
		return false
	}
	self.forgetUnreliableFlight(item)
	return true
}

// A timeout burst and selective gaps can describe the same original flight.
// Share their loss boundary so successive recovery passes cannot compound the
// congestion response before any newly admitted packet has itself been lost.
func (self *SendSequence) observeUnreliableFlightLoss(item *sendItem) {
	if !item.noBudget && self.flightController != nil &&
		self.flightController.reduceForSequenceLoss(item.sequenceNumber, self.nextSequenceNumber) &&
		self.client != nil {
		self.client.unreliableFlightReductionCount.Add(1)
	}
}

// forgetUnreliableFlight drops a timed-out item from the unreliable flight
// so the reliable lane can carry its resend; unlike releaseUnreliableFlight
// it credits no delivery, so the window that reduceForLoss just halved
// does not grow back on the same timeout.
func (self *SendSequence) forgetUnreliableFlight(item *sendItem) {
	if !item.unreliableFlightTracked {
		return
	}
	item.unreliableFlightTracked = false
	self.flightController.forget(
		item.MessageByteCount(),
		item.schedulingKey,
		item.unreliableFlowReserve,
	)
	item.unreliableFlowReserve = false
	self.client.observeUnreliableFlight(self.flightController)
}

func (self *SendSequence) receiveAck(
	messageId Id,
	selective bool,
	tag sequenceTag,
	compactContractRecoverySupported bool,
) {
	self.receiveAckAt(messageId, selective, tag, compactContractRecoverySupported, self.client.feedbackArrivalNanos(time.Now()))
}

// Apply cumulative bytes using the ACK's local arrival timestamp. Control
// state still advances in the send loop that owns the items and recovery.
func (self *SendSequence) receiveAckAt(
	messageId Id,
	selective bool,
	tag sequenceTag,
	compactContractRecoverySupported bool,
	receivedAtNanos int64,
) {
	self.receiveAckFeedbackAt(messageId, selective, tag, compactContractRecoverySupported, receivedAtNanos, false)
}

// Explicit receiver timing is sampled before this worker applies delivery.
// Rejected/ambiguous metadata must not re-enter through legacy RTT sampling.
func (self *SendSequence) receiveAckFeedbackAt(
	messageId Id,
	selective bool,
	tag sequenceTag,
	compactContractRecoverySupported bool,
	receivedAtNanos int64,
	receiverTiming bool,
	immediateBoundary ...sequenceAck,
) {
	deliveryTime := self.client.feedbackTime(time.Now())
	if receivedAtNanos != 0 {
		deliveryTime = time.Unix(0, receivedAtNanos)
	}
	item := self.resendQueue.GetByMessageId(messageId)
	ackSequenceNumber := uint64(0)
	retiredBoundary := false
	if item == nil && !selective && len(immediateBoundary) == 1 {
		boundary := immediateBoundary[0]
		if boundary.messageId == messageId && !boundary.selective && !boundary.deliveredImmediately && !boundary.contractMissing &&
			boundary.immediateSequenceNumberSet && boundary.immediateSequenceNumber == boundary.sequenceNumber {
			self.resendQueue.stateLock.Lock()
			ackSequenceNumber, retiredBoundary = self.resolveImmediateAckSequenceNumberWithLock(messageId, boundary.immediateSequenceNumber, true)
			self.resendQueue.stateLock.Unlock()
		}
	}
	if item == nil && !retiredBoundary {
		if self.log.V(1).Enabled() {
			self.log.Infof("[s]ack miss %s->%s...%s s(%s)\n", self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId)
		}
		// message not pending ack
		return
	}
	// Any acknowledgement of an outstanding item proves the destination live.
	self.retainedSilenceStart = time.Time{}

	// the answer to an extra copy
	earlyAnswer := !selective && self.takeEarlyResendAnswer(item, tag)
	if item != nil && !receiverTiming {
		self.observeAckRtt(item, tag)
		// Legacy service residence starts at the physical write and excludes
		// ambiguous copies; receiver metadata has its own confirmed path.
		if service := self.windowPacer.service; service != nil && item.pacingByteCount > 0 && item.pacingSentAtNanos != 0 && !self.receiverRttObserved(item) &&
			item.sendCount == 1 && !item.deliveryObserved && !item.unreliableCarrierObserved && !item.carrierChanged {
			service.observeBurstRoundTrip(item.pacingBurst, deliveryTime.Sub(time.Unix(0, item.pacingSentAtNanos)), self.ackCompressionResidence(), deliveryTime)
		}
	}

	if selective {
		self.selectiveAckObserved = true
		if !item.deliveryObserved {
			self.observeLiveSelectiveAck(item, receivedAtNanos)
			bytes := item.MessageByteCount()
			if self.windowPacer.service != nil {
				bytes = item.pacingByteCount
			}
			credit := self.takePacingServiceCredit(item)
			self.observeAckedBytesForWrite(0, bytes, credit, deliveryTime, item.pacingSentAtNanos)
			item.deliveryObserved = true
		}
		if self.log.V(1).Enabled() {
			self.log.Infof("[s]ack selective %s->%s...%s s(%s)\n", self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId)
		}
		removed := self.detachResendItem(messageId)
		if removed == nil {
			panic(errors.New("Missing item"))
		}
		if !item.selectiveAcked {
			self.observeItemAck(item)
			self.releaseUnreliableFlight(item)
		}
		ackTime := time.Now()
		// §34.3: whether this item was its lane's oldest unacknowledged has
		// to be read before it is marked, because that is what the mark
		// changes.
		laneHeadAcked := self.laneOldestOutstanding(item.carrierRoute) == item
		self.observeLaneAck(item, ackTime)
		self.observeReliableLaneAck(item, ackTime)
		self.keepEarlyResendOwnTime(item)
		// refresh sendTime so the ack-timeout deadline includes the selective-ack window
		item.sendTime = time.Now()
		item.resendTime = item.sendTime.Add(self.sendBufferSettings.SelectiveAckTimeout)
		self.mark(item)
		self.forgetFifoRepairItem(item)
		self.addResendItem(item)
		if laneHeadAcked && !item.carrierChanged && 1 < item.sendCount {
			if slot := self.laneSlotFor(item.carrierRoute); 0 <= slot {
				self.promoteLaneHeads(uint32(1)<<uint(slot), ackTime)
			}
		}
		return
	}

	// `ackItem` returns each acknowledged item to the process-wide send-item
	// pool. The target item can therefore be zeroed and reused by another
	// SendSequence while this cumulative-ack loop is still advancing. Snapshot
	// the boundary before returning anything; never read `item` afterward.
	fifoRepair := fifoRepairFence{}
	if item != nil {
		ackSequenceNumber = item.sequenceNumber
		fifoRepair = self.acknowledgedFifoRepair(item, tag)
		self.observeLastAnswer(item, tag, earlyAnswer, receiverTiming, deliveryTime)
	}
	if self.log.V(1).Enabled() {
		self.log.Infof("[s]ack %d %s->%s...%s s(%s)\n", ackSequenceNumber, self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId)
	}

	ackTime := time.Now()
	previousAckTime := self.lastCumulativeAckTime
	if !earlyAnswer {
		self.lastCumulativeAckTime = ackTime
	}
	// The connection of the newest write among what is confirmed, and its age.
	var confirmedRoute Route
	confirmedAge := time.Duration(0)
	// FLIGHTGATEFIX §22: what this lane delivered, the measure the reliable
	// admission bound reads.
	cumulativeByteCount := ByteCount(0)
	serviceByteCount := ByteCount(0)
	serviceCredit := windowServiceAckCredit{}
	firstSentAtNanos := int64(math.MaxInt64)
	// the last of the writes that were not repeated
	latestSentAtNanos := int64(0)
	// §34.3: an acknowledgement is cumulative, so every lane it touches has
	// had its oldest unacknowledged item acknowledged. Collect those lanes
	// and promote their new heads once the acknowledged prefix is gone.
	promoteLanes := uint32(0)
	// Resolve each exact optional result before ordinary cumulative delivery
	// retires any retained original. Unrelated progress pays no extra lookup.
	if len(immediateBoundary) == 1 && immediateBoundary[0].connectedRaceReset != 0 {
		receipt := immediateBoundary[0]
		if receipt.allowsConnectedRaceReset() {
			apply := func(outcome uint32) {
				distance := uint64(outcome >> 16)
				if distance <= ackSequenceNumber {
					if reset := self.resendQueue.GetBySequenceNumber(ackSequenceNumber - distance); reset != nil {
						receipt.connectedRaceReset = outcome
						self.applyConnectedRaceReset(reset, receipt, ackSequenceNumber)
					}
				}
			}
			apply(receipt.connectedRaceReset)
			for _, outcome := range receipt.connectedRaceResetPredecessors.values() {
				apply(outcome)
			}
		}
	}
	if len(immediateBoundary) == 1 {
		receipt := immediateBoundary[0]
		if result := receipt.queuedOpeningCancellation(); result != nil && result.resetOrdinal <= ackSequenceNumber {
			if reset := self.resendQueue.GetBySequenceNumber(result.resetOrdinal); reset != nil {
				self.applyQueuedOpeningCancellation(reset, receipt, ackSequenceNumber)
			}
		}
	}
	// acks are cumulative
	// implicitly ack all earlier items in the sequence
	covered := self.takeCoveredSendItems(ackSequenceNumber)
	for i, implicitItem := range covered {
		implicitSequenceNumber := implicitItem.sequenceNumber

		var a int
		var b ByteCount
		if self.log.V(2).Enabled() {
			a, b = self.resendQueue.QueueSize()
		}

		// self.ackedSequenceNumbers[implicitItem.sequenceNumber] = true
		removed := self.resendQueue.RemoveByMessageId(implicitItem.messageId)
		if removed == nil {
			panic(errors.New("Missing item"))
		}

		cumulativeByteCount += implicitItem.MessageByteCount()
		firstSentAtNanos = min(firstSentAtNanos, implicitItem.pacingSentAtNanos)
		if implicitItem.sendCount == 1 && !implicitItem.selectiveAcked && implicitItem.lineFlow&windowLineFlowPassed == 0 {
			latestSentAtNanos = max(latestSentAtNanos, implicitItem.pacingSentAtNanos)
		}
		if !implicitItem.deliveryObserved {
			if self.windowPacer.service != nil {
				serviceByteCount += implicitItem.pacingByteCount
			} else {
				serviceByteCount += implicitItem.MessageByteCount()
			}
			serviceCredit.add(self.takePacingServiceCredit(implicitItem))
			implicitItem.deliveryObserved = true
		}
		if !implicitItem.selectiveAcked && implicitItem.reliableCarrierObserved && !implicitItem.carrierChanged {
			if age := implicitItem.sinceWrite(ackTime); confirmedRoute == nil || age < confirmedAge {
				confirmedRoute, confirmedAge = implicitItem.carrierRoute, age
			}
		}
		self.observeLaneAck(implicitItem, ackTime)
		self.observeReliableLaneAck(implicitItem, ackTime)
		self.observeFifoRepairDelivery(implicitItem)
		if 1 < implicitItem.sendCount && implicitItem.carrierRoute != nil && !implicitItem.carrierChanged {
			// Any recovered item in the prefix advances its lane. An earlier
			// original write must not hide it; the mask deduplicates promotion.
			if slot := self.laneSlotFor(implicitItem.carrierRoute); 0 <= slot {
				promoteLanes |= uint32(1) << uint(slot)
			}
		}
		if !implicitItem.selectiveAcked {
			self.observeItemAck(implicitItem)
			self.releaseUnreliableFlight(implicitItem)
		}
		// A compact head is safe only after this receiver acknowledged a full
		// proof while explicitly advertising how it recovers missing state.
		// Scope the capability to the current contract so a rotation must prove
		// it again and a legacy peer never receives a compact-only head.
		if compactContractRecoverySupported && implicitItem.hasContractFrame &&
			implicitItem.contractId != nil {
			if itemSendContract, ok := self.openSendContracts[*implicitItem.contractId]; ok {
				if !itemSendContract.compactContractRecoverySupported {
					itemSendContract.compactContractRecoverySupported = true
					self.client.compactRecoveryContractCount.Add(1)
				}
			}
		}
		self.ackItem(implicitItem)
		if self.sendBuffer != nil && self.sendBuffer.afterAckSendItemForTest != nil {
			self.sendBuffer.afterAckSendItemForTest(self.id(), implicitSequenceNumber)
		}
		covered[i] = nil

		if self.log.V(2).Enabled() {
			c, d := self.resendQueue.QueueSize()
			self.log.Infof("[s]ack %d <> %d/%d (pass %d->%d %dB->%dB) %s->%s...%s s(%s)\n", ackSequenceNumber, implicitSequenceNumber, self.nextSequenceNumber-1, a, c, b, d, self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId)
		}
	}
	self.observeLiveCumulativeAck(ackSequenceNumber, len(covered), receivedAtNanos)
	if retiredBoundary && len(covered) == 0 {
		self.observeImmediateCumulativeBoundary(ackSequenceNumber, receivedAtNanos)
	}
	self.retireImmediateTerminalsThrough(ackSequenceNumber)
	self.retireFifoRepairAdmission()
	self.applyFifoRepair(fifoRepair, ackTime)
	if len(self.sendItems) > 0 && self.sendItems[0].sequenceNumber > ackSequenceNumber+1 {
		// An expired interior control becomes a skippable prefix only after
		// every older live owner has actually been acknowledged.
		self.scheduleAckTimeoutHead(ackTime)
	}
	if promoteLanes != 0 {
		self.promoteLaneHeads(promoteLanes, ackTime)
	}
	if len(covered) > 0 && len(self.sendItems) > 0 && !earlyAnswer && !self.sendBufferSettings.ReliableLaneProvenRecovery {
		head := self.sendItems[0]
		if head.sequenceNumber == ackSequenceNumber+1 && !head.selectiveAcked &&
			(head.deferralOutstanding || head.sendCount > 1) && head.recoveryKind == sendRecoveryNone &&
			self.sendBufferSettings.DeferTimeoutResendWhileCumulativeProgress && self.stablePacedFifo(head) &&
			!self.fifoRepairPassed(head) && !self.laneAcknowledgedPast(head) {
			// An initial write gets one fresh probe interval to finish draining.
			// A retried owner instead caps its inherited backoff at that interval,
			// preserving an already earlier firing.
			at := ackTime
			probeAt := at.Add(self.fifoRepairProbeInterval(head, at))
			if head.sendCount > 1 && head.resendTime.Before(probeAt) {
				probeAt = head.resendTime
			}
			if head.carrierRoute == confirmedRoute && head.lostInSilence(confirmedAge, previousAckTime, at) {
				probeAt = at
			}
			if self.setResendTimeIfRetained(head, probeAt) {
				// This ACK exposed the current owner. Its earlier or capped
				// firing must not reuse that same progress to defer again.
				head.timeoutDeferAckTime = at
			}
		}
	}
	self.observeAckedBytesForWrite(cumulativeByteCount, serviceByteCount, serviceCredit, deliveryTime, firstSentAtNanos)
	self.observeWindowLine(cumulativeByteCount, latestSentAtNanos, deliveryTime)
	if self.log.V(2).Enabled() {
		a, b := self.resendQueue.QueueSize()
		self.log.Infof("[s]ack %d/%d (stop %d %dB %d) %s->%s...%s s(%s)\n", ackSequenceNumber, self.nextSequenceNumber-1, a, b, len(self.sendItems), self.client.ClientTag(), self.contractIntermediaryIds(), self.destination, self.contractMultiRouteWriterAlias.StreamId)
	}
}

func (self *SendSequence) ackItem(item *sendItem) {
	self.ackLifetimes.remove(item)
	if item.contractId != nil {
		if itemSendContract, ok := self.openSendContracts[*item.contractId]; ok {
			itemSendContract.ack(item.messageByteCount)
			if item.hasContractFrame && !item.contractControl {
				// A surviving data head can deliver the full proof after its
				// original opening control expired. Ahead announcements carry
				// a different contract's proof and retain their own callback.
				self.setContractAcked(itemSendContract, true)
			}
			// not current and closed
			if self.sendContract != itemSendContract {
				self.retireSendContract(itemSendContract)
			}
		}
	}
	item.acks.invoke(nil)
	self.returnSendItem(item)
}

func (self *SendSequence) releaseRetainedSendItems(err error) {
	self.resendQueue.stateLock.Lock()
	self.detachedAck = sendAckIdentity{}
	clear(self.immediateTerminals)
	self.immediateTerminals = nil
	self.pendingEvictionSecondPhase = false
	self.pendingEvictionPhases = 0
	self.pendingEvictionInFlight = 0
	self.resendQueue.stateLock.Unlock()
	// A retry can exit while its item is temporarily outside the heap. The
	// acknowledgement identity list is the authoritative lifetime owner set.
	for _, item := range self.sendItems {
		if item != nil {
			self.resendQueue.RemoveByMessageId(item.messageId)
			item.acks.invoke(err)
			self.returnSendItem(item)
		}
	}
	self.sendItems = nil
	self.retireFifoRepairAdmission()
	// Also support direct/test queue construction without an identity list.
	for _, item := range self.resendQueue.Clear() {
		item.acks.invoke(err)
		self.returnSendItem(item)
	}
	self.closeWindowLine()
	if self.ackWindow != nil {
		self.ackWindow.close()
	}
	if reserve := self.rewriteReserve.Load(); reserve != nil {
		reserve.drain()
	}
	self.publishSendLiveSnapshot("closed", time.Now(), true)
}

// writeMaybeWrappedBytes writes `transferFrameBytes` through the contract
// multi-route writer. When the per-peer session has a cipher, the bytes are
// outer-wrapped as `TransferFrame{TransferPath, encryptedTransferFrame:
// <ciphertext>}` before being written. Encryption is a binary property of
// the session: cipher set → wrap; cipher nil → pass-through. `path` is the
// wire TransferPath the outer wrap reproduces so forwarders see the same
// routing path either way.
//
// `forceUnwrapped` pins this frame to plaintext regardless of cipher
// state. TLS handshake EncryptedControl frames use this to keep the
// handshake bootstrap legible to the peer — including on retransmit,
// where the local cipher may have become available after the original
// send but the peer has not yet completed its half of the handshake.
//
// Before wrapping, the peer's TLS certificate is verified against the
// active contract's `ProvideTlsCertificate` commitment. A mismatch is a
// loud error: the frame is dropped (the SendSequence will retry, and
// eventually time out, rather than transmit application data sealed under
// the wrong identity).
// What an initial write may spend: the smaller of the settings' write timeout
// and what is left of the caller's budget (THROUGHPUTFIX §38.12).
//
// A resend takes the ordinary write timeout. The caller's budget bounds getting
// the pack onto the wire once; retention past that belongs to the resend queue
// and its own timers, and letting an expired budget shorten a retransmission
// would make recovery worse the longer a flow had already waited.
// addResendItem puts an item into the retention queue, and guards the one
// invariant that queue rests on: everything in it expects an acknowledgement.
//
// An item there is charged to the window, resent on a timer, probed and
// lease-tracked by the selective-acknowledgement machinery, none of which a
// no-acknowledgement item can ever clear. The structure already keeps them out
// — the only add on the write path is inside the acknowledged branch — and this
// counts rather than panics so a regression is visible in the field rather than
// fatal in it (THROUGHPUTFIX §38.12).
func (self *SendSequence) addResendItem(item *sendItem) {
	if !item.expectsAck && self.client != nil {
		self.client.resendQueueUnackedItemCount.Add(1)
	}
	self.resendQueue.stateLock.Lock()
	self.resendQueue.add(item)
	if self.detachedAck.active && self.detachedAck.messageId == item.messageId &&
		self.detachedAck.sequenceNumber == item.sequenceNumber {
		item.pendingEvictionPhases |= self.detachedAck.pendingEvictionPhases
		self.detachedAck = sendAckIdentity{}
	}
	self.resendQueue.stateLock.Unlock()
	self.ackLifetimes.update(item)
}

func (self *SendSequence) writeTimeoutForPack(resend bool) time.Duration {
	writeTimeout := self.sendBufferSettings.WriteTimeout
	if resend || self.currentPackDeadline.IsZero() {
		return writeTimeout
	}
	remaining := time.Until(self.currentPackDeadline)
	if remaining <= 0 {
		// the budget is spent: one non-blocking attempt rather than none, so a
		// pack that reached the writer is never dropped for want of a moment
		return 0
	}
	return min(writeTimeout, remaining)
}

func (self *SendSequence) writeMaybeWrappedBytes(
	transferFrameBytes []byte,
	path TransferPath,
	forceUnwrapped bool,
	item *sendItem,
	resend bool,
	reliableOnly bool,
) (transferWriteDisposition, error) {
	// A synchronous contract announcement can return directly into another
	// initial write without passing Run. Drain selection before this entry
	// acquires its one wire share or reusable pacing waiter.
	if !resend {
		if selected := self.selectedRecoveryItem(); selected != nil {
			selection := *self.pendingRecovery
			self.pendingRecovery = nil
			if err := self.writeSelectedRecovery(selected, selection); err != nil &&
				!errors.Is(err, errWindowPacingAcknowledged) {
				return transferWriteDisposition{}, err
			}
		}
	}
	reliableOnlyRequested := reliableOnly
	writer := self.openContractMultiRouteWriter()
	policy := self.transferFlightPolicy()
	// Only the concrete selector owns the acquired-generation contract. Keep
	// the observation callback visible to escape analysis on this ready path.
	policyWriter, generationChecked := writer.(*MultiRouteSelector)
	routePolicyEnabled := generationChecked && item != nil && !item.noBudget && item.expectsAck &&
		self.sendBufferSettings.DeliverySizedWindowScale > 0 && !self.sendBufferSettings.disableWindowPacingForTest
	if resend {
		self.invalidateReceiverRttWrite(item)
	}
	if service := self.windowPacer.service; service != nil && item != nil &&
		(resend || item.pacingByteCount > 0 || item.deliveryObserved) {
		service.invalidateMessageProbe(self.sequenceId, item.messageId)
	}
	paced := false
	reservation := windowPacingReservation{}
	writeStart := windowPacingWriteStart{
		owner: self, recovery: resend, routePolicyEnabled: routePolicyEnabled,
		reliableOnlyRequested: reliableOnlyRequested,
	}
	defer self.windowPacer.releaseServiceReservation(&reservation, &writeStart, false)
	if item != nil {
		writeStart.sequenceId, writeStart.messageId, writeStart.number = self.sequenceId, item.messageId, item.sequenceNumber
		defer self.clearPacingReadyPending(writeStart.messageId)
	}
	paceWrite := func(byteCount int) error {
		if routePolicyEnabled {
			policy = self.transferFlightPolicy()
		}
		if reservation.complete {
			// Paid admission only revalidates routing. The writer retains its
			// existing precedence for previously observed lifetime outcomes.
			return nil
		}
		for item != nil && !item.noBudget && item.expectsAck && self.sendBufferSettings.ApplicationPacing && self.sendBufferSettings.DeliverySizedWindowScale > 0 &&
			!self.sendBufferSettings.disableWindowPacingForTest {
			h1Only := policy.h1Only
			if routePolicyEnabled {
				h1Only = self.h1PacingWrite(policy, reliableOnlyRequested)
			}
			if !h1Only {
				break
			}
			now := time.Now()
			if !reservation.started && (self.windowPacer.rateUpdated.IsZero() || now.Sub(self.windowPacer.rateUpdated) >= defaultAckCompressTimeout) {
				var estimate SendWindowEstimate
				if routePolicyEnabled {
					estimate = self.sendWindowPacingEstimate(now)
				} else {
					estimate = self.sendWindowEstimate(now)
				}
				self.windowPacer.rate = estimate.PacingByteRate
				self.windowPacer.estimateRate = estimate.ServiceByteRate
				self.windowPacer.probeRate = estimate.PacingProbeByteRate
				self.windowPacer.probeLimit = estimate.PacingProbeByteCount
				self.windowPacer.waiter.holdCompressionBurst = windowPacingHoldCompressionBurst(estimate, self.ackCompressionResidence())
				self.windowPacer.rateUpdated = now
			}
			if self.windowPacer.rate > 0 {
				alreadyCounted := item.pacingByteCount > 0 || item.deliveryObserved
				if !alreadyCounted {
					self.resendQueue.stateLock.Lock()
					item.pacingByteCount = ByteCount(byteCount)
					if routePolicyEnabled {
						self.pacingReadyWrite.pendingId = item.messageId
						self.pacingReadyWrite.pendingAtNanos = self.client.feedbackArrivalNanos(now)
						self.pacingReadyWrite.pendingGeneration = policy.generation
					}
					self.resendQueue.stateLock.Unlock()
				}
				if reservation.started {
					alreadyCounted = reservation.resend
				}
				err := self.windowPacer.waitForServiceReservation(self.ctx, byteCount, alreadyCounted, &writeStart, &reservation)
				paced = reservation.complete
				if paced && !alreadyCounted {
					item.pacingBurst = self.windowPacer.waiter.burst
				}
				if errors.Is(err, errTransferRoutePolicyChanged) {
					policy = self.transferFlightPolicy()
					continue
				}
				if err != nil {
					if errors.Is(err, context.DeadlineExceeded) {
						self.cancel()
					}
					return err
				}
				paced = true
			}
			break
		}
		return nil
	}
	finishPacedWrite := func(disposition transferWriteDisposition, err error) {
		generation := uint64(0)
		if routePolicyEnabled {
			generation = policy.generation
		}
		self.finishPacingReadyWrite(item, disposition, err, generation)
		self.finishReceiverRttWrite(item, disposition, err)
		if paced {
			self.windowPacer.service.finishWrite(self.sequenceId, item.messageId, err == nil && disposition.transportType == TransportTypeH1)
		}
	}
	// A full unreliable flight must not stall this sequence while a reliable
	// carrier is active: route the overflow reliable-only so it is neither
	// tracked in the flight nor lost with the unreliable carrier.
	reliableOnly = reliableOnlyRequested || self.reliableOnlyWrite(policy)
	// Takes the share on success. A lifetime wake that received valid feedback
	// retries the same unconsumed share within the original writer time budget.
	forwarding := streamForwardingWrite{inner: transferFrameBytes}
	if item != nil {
		forwarding.goesFirst = !item.expectsAck && self.currentPackGoesFirst
		forwarding.contractId = item.contractId
		if resend && self.carrierSilentSinceWrite(item) {
			// It would keep this copy as well. Another connection may bring it.
			forwarding.silentRoute = item.carrierRoute
		}
	}
	writeWithLifetime := func(bytes []byte) (transferWriteDisposition, error) {
		observed := false
		timingStarted, timingWithdrawn := false, false
		localWritePending := false
		defer func() {
			if localWritePending {
				self.sendBufferSettings.providerEvaluation.endLocalWrite(self.destination, false, item != nil && !item.contractControl)
			}
		}()
		observe := func() {
			if !timingStarted {
				self.beginReceiverRttWrite(item, resend)
				if timingWithdrawn && paced {
					self.windowPacer.waiter.sentAt = self.windowPacer.service.now()
				}
				timingStarted = true
			}
			if !observed {
				self.observeTransferWireMessage(bytes, transferFrameBytes, item, resend)
				observed = true
			}
		}
		commitDispatch := func() {
			observe()
			if !localWritePending {
				self.sendBufferSettings.providerEvaluation.noteProviderWrite(self.destination)
				self.sendBufferSettings.providerEvaluation.beginLocalWrite(self.destination)
				localWritePending = true
			}
		}
		if item != nil && !item.expectsAck && len(bytes) <= smallPacketPoolSize {
			messagePoolMarkSmallUnordered(bytes)
		}
		budget := self.writeTimeoutForPack(resend)
		var until time.Time
		if budget >= 0 {
			until = time.Now().Add(budget)
		}
		if self.sendBufferSettings.afterTransferWriteDeadlineForTest != nil {
			self.sendBufferSettings.afterTransferWriteDeadlineForTest(until)
		}
		var disposition transferWriteDisposition
		var writeErr error
		policyRecheck := false
		for {
			if routePolicyEnabled {
				if policyRecheck {
					writer = self.openContractMultiRouteWriter()
					var supported bool
					policyWriter, supported = writer.(*MultiRouteSelector)
					if !supported {
						// A protected bypass cannot cross an opaque replacement.
						return transferWriteDisposition{}, errTransferRoutePolicyChanged
					}
				}
				// A newly required H1 wait belongs to the writer budget already
				// started here, including the first inner policy revalidation.
				if budget >= 0 && !reservation.complete {
					writeStart.writeDeadline = until
					writeStart.writeReadyOnly = budget == 0
				}
				pacingErr := paceWrite(len(bytes))
				writeStart.writeDeadline = time.Time{}
				writeStart.writeReadyOnly = false
				if pacingErr != nil {
					if errors.Is(pacingErr, errWindowPacingAcknowledged) && observed && !policyRecheck {
						return disposition, writeErr
					}
					return transferWriteDisposition{}, pacingErr
				}
			}
			if err := self.ctx.Err(); err != nil {
				if !policyRecheck {
					observe()
				}
				return transferWriteDisposition{}, err
			}
			deadline, lifetimeErr := writeStart.lifetime(time.Now())
			if lifetimeErr != nil {
				if errors.Is(lifetimeErr, errWindowPacingAcknowledged) {
					if observed && !policyRecheck {
						// A prior lifetime wake already attempted this share.
						// Delivery cannot erase that real route outcome.
						return disposition, writeErr
					}
					return transferWriteDisposition{}, lifetimeErr
				}
				if !policyRecheck {
					observe()
				}
				if errors.Is(lifetimeErr, context.DeadlineExceeded) {
					self.cancel()
				}
				return transferWriteDisposition{}, lifetimeErr
			}
			recoveryDeadline, recoveryErr := writeStart.recoveryDeadline(time.Now())
			if recoveryErr != nil {
				return transferWriteDisposition{}, recoveryErr
			}
			if routePolicyEnabled {
				// Selection may release an old unreliable flight or prefer a
				// new route. Dispatch projects the resulting same-owner state.
				reliableOnly = reliableOnlyRequested || self.projectedReliableOnlyWrite(policy)
			}
			timeout := budget
			if budget > 0 {
				timeout = max(0, time.Until(until))
			}
			lifetimeBound := !deadline.IsZero() && (until.IsZero() || deadline.Before(until))
			if lifetimeBound {
				timeout = max(0, time.Until(deadline))
			}
			recoveryBound := !recoveryDeadline.IsZero() &&
				(until.IsZero() || recoveryDeadline.Before(until)) &&
				(deadline.IsZero() || recoveryDeadline.Before(deadline))
			if recoveryBound {
				timeout = max(0, time.Until(recoveryDeadline))
			}
			// The observation commits to this dispatch. Feedback that arrives
			// afterward belongs to the original delivery, not preflight.
			if routePolicyEnabled {
				var success bool
				success, disposition, writeErr = policyWriter.writeDetailedWithRoutePolicyGeneration(self.ctx, bytes, timeout, TransportTypeUnknown, reliableOnly, policy.generation, true, commitDispatch, forwarding)
				if errors.Is(writeErr, errTransferRoutePolicyChanged) {
					// The same share, reservation and absolute timeout survive.
					// No lifecycle outcome is published for an unconsumed policy.
					if timingStarted {
						// This generation accepted no bytes. A later H1 wait must
						// not inherit its pre-pacing RTT/recovery timestamp.
						self.invalidateReceiverRttWrite(item)
						timingStarted, timingWithdrawn = false, true
						if paced {
							self.windowPacer.service.invalidateMessageProbe(self.sequenceId, item.messageId)
						}
					}
					if budget >= 0 && !time.Now().Before(until) {
						return transferWriteDisposition{}, errTransferRouteWriteTimeout
					}
					policyRecheck = true
					continue
				}
				if writeErr == nil && !success {
					writeErr = errTransferRouteWriteTimeout
				}
				if writeErr == nil && disposition.transportType == "" {
					disposition.transportType = TransportTypeUnknown
				}
			} else {
				// Opaque/custom writers retain their existing observation and
				// pacing behavior; they cannot grant a route-aware bypass.
				commitDispatch()
				disposition, writeErr = writeMultiRouteWithCarrier(writer, self.ctx, bytes, timeout, reliableOnly, forwarding)
			}
			policyRecheck = false
			if localWritePending {
				self.sendBufferSettings.providerEvaluation.endLocalWrite(self.destination, writeErr == nil, item != nil && !item.contractControl)
				localWritePending = false
			}
			if writeErr == nil {
				return disposition, nil
			}
			if _, lifetimeErr = writeStart.lifetime(time.Now()); lifetimeErr != nil {
				if errors.Is(lifetimeErr, errWindowPacingAcknowledged) {
					return disposition, writeErr
				}
				if errors.Is(lifetimeErr, context.DeadlineExceeded) {
					self.cancel()
				}
				return transferWriteDisposition{}, lifetimeErr
			}
			if recoveryBound && errors.Is(writeErr, errTransferRouteWriteTimeout) && self.ctx.Err() == nil &&
				!time.Now().Before(recoveryDeadline) && (until.IsZero() || time.Now().Before(until)) {
				// This unconsumed share still belongs to the original writer.
				// Service its older recovery, then resume the absolute budget.
				continue
			}
			if !lifetimeBound || !errors.Is(writeErr, errTransferRouteWriteTimeout) || self.ctx.Err() != nil ||
				time.Now().Before(deadline) ||
				!until.IsZero() && !time.Now().Before(until) {
				return disposition, writeErr
			}
		}
	}
	// A rekey may begin after this contract-only item was queued or first
	// written. Pin at the writer too, so an unreadable retained head cannot
	// strand the replacement handshake behind a sequence gap. Data-bearing
	// contract heads never receive this exemption, even for an empty payload.
	if !forceUnwrapped && item != nil && item.contractControl && self.session != nil &&
		self.session.contractControlNeedsPlaintext() {
		item.forceUnwrapped = true
		forceUnwrapped = true
	}
	// One locked read pins the epoch whose cipher seals this frame. The
	// certificate check below is of that same epoch, so a rekey promoted in
	// between neither inherits this epoch's verification nor lends it its own.
	var sealing sealingEpochState
	if self.session != nil && !forceUnwrapped {
		sealing = self.session.sealingState()
		if hook := self.session.afterSealingEpochForTest; hook != nil {
			hook()
		}
	}
	cipher := sealing.cipher
	if cipher == nil && self.session != nil && !forceUnwrapped && self.session.RequireEncryption() {
		// Fail-closed backstop (EncryptionModeRequired): an application frame
		// reached the writer without a cipher. The entry gate
		// (`SendSequence.Pack`) admits application packs only once the cipher
		// is established, and an established session keeps serving a cipher
		// through rekeys (`Cipher()`), so this fires only on a narrow race
		// (e.g. the session torn down between enqueue and write). Refuse the
		// write — the item stays queued for resend and the sequence winds down
		// via its own timeouts — rather than ever emitting plaintext.
		return transferWriteDisposition{}, fmt.Errorf(
			"encryption required but no cipher for peer %s (fail-closed; not sent)",
			self.destination,
		)
	}
	if cipher == nil {
		// guard the V(2) diagnostic: this is the per-packet plaintext write path,
		// and the disabled-level call would still box ClientTag/DestinationId/
		// StreamId/len into []any on the heap every packet.
		if self.log.V(2).Enabled() {
			self.log.Infof(
				"[s]%s->%s s(%s) write plaintext %d bytes (forceUnwrapped=%t, session=%t, cipher=nil)\n",
				self.client.ClientTag(),
				self.destination,
				self.contractMultiRouteWriterAlias.StreamId,
				len(transferFrameBytes),
				forceUnwrapped,
				self.session != nil,
			)
		}
		bytes := transferFrameBytes
		if DebugTransferCopyOnWrite {
			bytes = MessagePoolCopy(transferFrameBytes)
			// the copy is scoped to this write; the item's transferFrameBytes stays
			// owned by the sequence
			defer MessagePoolReturn(bytes)
		}
		if err := paceWrite(len(bytes)); err != nil {
			return transferWriteDisposition{}, err
		}
		shared := MessagePoolShareReadOnly(bytes)
		disposition, err := writeWithLifetime(shared)
		finishPacedWrite(disposition, err)
		if err != nil {
			// on failure (abort/timeout) no route consumer took the message, so
			// ownership stays here: undo the consumer's share or the buffer can
			// never reach zero references and silently leaves the pool
			MessagePoolReturn(shared)
		}
		return disposition, err
	}
	if err := self.verifyPeerCertAgainstContract(sealing); err != nil {
		return transferWriteDisposition{}, err
	}
	wrapped, err := cipher.SealOuterFrame(
		path,
		transferFrameBytes,
		self.session.role.toProtobuf(),
		self.session.companion,
	)
	if err != nil {
		return transferWriteDisposition{}, fmt.Errorf("outer wrap seal: %w", err)
	}
	// guard the V(2) diagnostic: this is the per-packet wrapped write path; see
	// the plaintext branch above for why the disabled-level call still allocates.
	if self.log.V(2).Enabled() {
		self.log.Infof(
			"[s]%s->%s s(%s) write wrapped %d -> %d bytes\n",
			self.client.ClientTag(),
			self.destination,
			self.contractMultiRouteWriterAlias.StreamId,
			len(transferFrameBytes), len(wrapped),
		)
	}
	defer MessagePoolReturn(wrapped)
	if err := paceWrite(len(wrapped)); err != nil {
		return transferWriteDisposition{}, err
	}
	shared := MessagePoolShareReadOnly(wrapped)
	disposition, err := writeWithLifetime(shared)
	finishPacedWrite(disposition, err)
	if err != nil {
		// see the plaintext branch: a failed write leaves ownership here
		MessagePoolReturn(shared)
	}
	return disposition, err
}

// Publishes borrowed wire/Transfer bytes plus the send-item state needed to
// distinguish initial heads from cumulative-progress promotions. The contract
// lookup is skipped entirely when diagnostics are disabled.
func (self *SendSequence) observeTransferWireMessage(
	wireMessageBytes []byte,
	transferFrameBytes []byte,
	item *sendItem,
	resend bool,
) {
	// The ordinary build compiles this diagnostic-only call out entirely.
	if ackLineageTraceEnabled {
		observeAckLineagePacing(self, item, resend)
	}
	if progressObserver := self.sendBufferSettings.ProgressObserver; progressObserver != nil {
		beginTransferProgress(progressObserver, TransferProgressEvent{
			Stage: "send_attempt", ClientId: self.client.ClientId(), PeerId: self.destination,
			SequenceId: self.sequenceId, MessageId: item.messageId, SequenceNumber: item.sequenceNumber,
			NoAck: !item.expectsAck,
		}, wireMessageBytes)
	}
	observer := self.sendBufferSettings.TransferWireMessageObserver
	if observer == nil {
		return
	}
	compactContractRecoverySupported := false
	if item.contractId != nil {
		if sendContract, ok := self.openSendContracts[*item.contractId]; ok {
			compactContractRecoverySupported =
				sendContract.compactContractRecoverySupported
		}
	}
	safeTransferWireMessageObserve(
		observer,
		TransferWireMessageObservation{
			WireMessageBytes:                 wireMessageBytes,
			TransferFrameBytes:               transferFrameBytes,
			MessageId:                        item.messageId,
			SequenceNumber:                   item.sequenceNumber,
			SendCount:                        item.sendCount,
			Resend:                           resend,
			PromotedHead:                     item.promotedHead,
			CompactContractRecoverySupported: compactContractRecoverySupported,
		},
	)
}

// Local writers retain the native plaintext through this synchronous call.
// Custom writers continue to receive their original wire and selection policy.
func writeMultiRouteWithCarrier(
	writer MultiRouteWriter,
	ctx context.Context,
	transferFrameBytes []byte,
	timeout time.Duration,
	reliableOnly bool,
	forwarding streamForwardingWrite,
) (transferWriteDisposition, error) {
	var success bool
	var disposition transferWriteDisposition
	var err error
	if selector, ok := writer.(*MultiRouteSelector); ok {
		success, disposition, err = selector.writeDetailedWithRoutePolicyGeneration(ctx, transferFrameBytes,
			timeout, TransportTypeUnknown, reliableOnly, 0, false, nil, forwarding)
	} else if reliable, ok := writer.(transferReliableOnlyMultiRouteWriter); reliableOnly && ok {
		success, disposition, err = reliable.writeDetailedReliableOnly(ctx, transferFrameBytes, timeout)
	} else if carrier, ok := writer.(transferCarrierMultiRouteWriter); ok {
		success, disposition, err = carrier.writeDetailedWithCarrier(ctx, transferFrameBytes, timeout)
	} else if typed, ok := writer.(TransportMultiRouteWriter); ok {
		success, disposition.transportType, err = typed.WriteDetailedWithTransport(ctx, transferFrameBytes, timeout)
	} else {
		return transferWriteDisposition{transportType: TransportTypeUnknown}, writer.Write(ctx, transferFrameBytes, timeout)
	}
	if err != nil {
		return transferWriteDisposition{}, err
	}
	if !success {
		return transferWriteDisposition{}, errTransferRouteWriteTimeout
	}
	if disposition.transportType == "" {
		disposition.transportType = TransportTypeUnknown
	}
	return disposition, nil
}

// verifyPeerCertAgainstContract checks (and caches) that the peer's TLS cert
// matches a chain the destination committed to in some contract this session
// has seen. The trusted set is maintained by `AddTrustedPeerCertChain` (from
// `setContract`); every cert the peer has published is acceptable, so rotation
// is tolerated without breaking in-flight sessions. Skipped when:
//
//   - this is a companion-mode reply: the companion sender re-uses the session
//     cipher established by the original direction's handshake.
//   - the trusted set is empty (no contract seen, or all carried an empty
//     `ProvideTlsCertificate`): skip without latching, so a later contract with
//     a cert re-arms verification.
//
// The check is bound to `sealing.epoch`, the epoch whose cipher seals this
// frame: that epoch's own flag decides whether to check, its own cert is
// checked, and only it is marked. Once matched, the result is cached on that
// epoch; a rekey epoch starts unverified, so its own cert is checked before
// its cipher first seals.
func (self *SendSequence) verifyPeerCertAgainstContract(sealing sealingEpochState) error {
	if self.session == nil {
		return nil
	}
	if self.companionContract {
		if self.log.V(1).Enabled() {
			self.log.Infof(
				"[s]%s->%s s(%s) companion reply: reusing per-peer session cipher; skipping cert verification\n",
				self.client.ClientTag(),
				self.destination,
				self.contractMultiRouteWriterAlias.StreamId,
			)
		}
		return nil
	}
	if !sealing.requiresCertificateMatch() {
		return nil
	}
	expected := self.session.trustedPeerCertSnapshot()
	// V(2) diagnostic: logged so reaching this path (trusted set armed) is
	// observable.
	if self.log.V(2).Enabled() {
		self.log.Infof(
			"[s][cert-verify]%s->%s s(%s) verifying sealing-epoch peer certs (non-blocking); trustedSet=%d companion=%t\n",
			self.client.ClientTag(),
			self.destination,
			self.contractMultiRouteWriterAlias.StreamId,
			len(expected),
			self.companionContract,
		)
	}
	// The sealing epoch was promoted only after its handshake completed, so
	// reading its certs never blocks. An in-flight epoch's ConnectionState()
	// blocks on its running handshake, whose ClientHello can be waiting to be
	// packed onto this same send sequence: verifying it here deadlocked.
	peerCerts := self.session.peerCertificatesOfEpoch(sealing.epoch)
	ok, err := verifyPeerCertificateAgainstContract(peerCerts, expected)
	if err != nil {
		self.log.Errorf(
			"[s]%s->%s s(%s) sequence TLS cert verification failed: %s (peer presented %d cert(s); trusted set has %d)\n",
			self.client.ClientTag(),
			self.destination,
			self.contractMultiRouteWriterAlias.StreamId,
			err,
			len(peerCerts),
			len(expected),
		)
		return fmt.Errorf("sequence TLS cert verification failed: %w", err)
	}
	if !ok {
		self.log.Errorf(
			"[s]%s->%s s(%s) sequence TLS cert mismatch (peer presented %d cert(s); trusted set has %d)\n",
			self.client.ClientTag(),
			self.destination,
			self.contractMultiRouteWriterAlias.StreamId,
			len(peerCerts),
			len(expected),
		)
		return errors.New("sequence TLS cert verification failed")
	}
	if hook := self.session.beforeCertVerifiedMarkForTest; hook != nil {
		hook()
	}
	self.session.markCertVerifiedForEpoch(sealing.epoch)
	return nil
}

// Opens one destination-keyed writer. Verified stream contracts contribute
// shared route aliases without changing the logical or serialized path.
func (self *SendSequence) openContractMultiRouteWriter() MultiRouteWriter {
	self.updateContractMultiRouteWriterAlias()
	destination := DestinationId(self.destination)
	if self.contractMultiRouteWriter == nil || self.contractMultiRouteWriterDestination != destination {
		if self.contractMultiRouteWriter != nil {
			self.client.RouteManager().CloseMultiRouteWriter(self.contractMultiRouteWriter)
		}
		writer := self.client.RouteManager().OpenMultiRouteWriter(destination)
		if before := self.beforeContractWriterAccessForTest; before != nil {
			before(true)
		}
		func() {
			self.contractWriterStateLock.Lock()
			defer self.contractWriterStateLock.Unlock()
			self.contractMultiRouteWriter = writer
		}()
		self.contractMultiRouteWriterDestination = destination

		// associate the destination with this sequence to receive acks
		self.sendBuffer.AssociateDestination(self, self.destination)
		// a new writer handle is a new thing for a caller to write through
		self.publishNoAckFastPath()
	}
	return self.contractMultiRouteWriter
}

// Replaces the live stream route alias when the head contract changes.
func (self *SendSequence) updateContractMultiRouteWriterAlias() {
	alias := TransferPath{}
	if self.sendContract != nil && self.sendContract.path.IsStream() {
		alias = StreamId(self.sendContract.path.StreamId)
	}
	if self.contractMultiRouteWriterAlias == alias {
		return
	}
	if self.removeContractMultiRouteWriterAlias != nil {
		self.removeContractMultiRouteWriterAlias()
		self.removeContractMultiRouteWriterAlias = nil
		self.contractMultiRouteWriterAlias = TransferPath{}
	}
	if alias != (TransferPath{}) {
		self.removeContractMultiRouteWriterAlias = self.client.RouteManager().AddWriterDestinationAlias(
			DestinationId(self.destination),
			alias,
		)
		self.contractMultiRouteWriterAlias = alias
	}
}

// Releases the selector and any stream alias owned by this sequence.
func (self *SendSequence) closeContractMultiRouteWriter() {
	if self.removeContractMultiRouteWriterAlias != nil {
		self.removeContractMultiRouteWriterAlias()
		self.removeContractMultiRouteWriterAlias = nil
		self.contractMultiRouteWriterAlias = TransferPath{}
	}
	if self.contractMultiRouteWriter != nil {
		self.retireNoAckFastPath()
		self.client.RouteManager().CloseMultiRouteWriter(self.contractMultiRouteWriter)
		if before := self.beforeContractWriterAccessForTest; before != nil {
			before(true)
		}
		func() {
			self.contractWriterStateLock.Lock()
			defer self.contractWriterStateLock.Unlock()
			self.contractMultiRouteWriter = nil
		}()
		self.contractMultiRouteWriterDestination = TransferPath{}
	}
}

func (self *SendSequence) Close() {
	self.cancel()
	self.resendCapacityUnavailable.close()
	self.preparedFlightUnavailable.close()
	if self.packAdmission != nil {
		for _, uploadPack := range self.packAdmission.close() {
			uploadPack.disposeUnsentGroup(errors.New("Send sequence closed."))
		}
	}
	if self.protocolAdmission != nil {
		self.protocolAdmission.close()
	}

	func() {
		self.packMutex.Lock()
		defer self.packMutex.Unlock()
		close(self.packs)
		if self.protocolPacks != nil {
			close(self.protocolPacks)
		}
	}()

	func() {
		self.ackMutex.Lock()
		defer self.ackMutex.Unlock()
		if self.acks != nil {
			close(self.acks)
		}
	}()

	if self.protocolPacks != nil {
		for pack := range self.protocolPacks {
			pack.disposeUnsentGroup(errors.New("Send sequence closed."))
		}
	}
	for _, tunnelPack := range self.tunnelPacks.take() {
		tunnelPack.disposeUnsentGroup(errors.New("Send sequence closed."))
	}

	// drain the channel
	func() {
		for {
			select {
			case sendPack, ok := <-self.packs:
				if !ok {
					return
				}
				err := errors.New("Send sequence closed.")
				sendPack.disposeUnsentGroup(err)
			default:
				return
			}
		}
	}()
}

func (self *SendSequence) Cancel() {
	self.cancel()
	self.resendCapacityUnavailable.close()
	self.preparedFlightUnavailable.close()
}

// Classifies a receiver-evidenced resend so it does not advance timeout backoff
// and can be measured independently from ordinary RTO recovery.
type sendRecoveryKind uint8

const (
	sendRecoveryNone sendRecoveryKind = iota
	sendRecoveryCarrierChange
	sendRecoverySelectiveGap
	sendRecoveryAckTailProbe
	sendRecoveryCumulativeProbe
	sendRecoveryContractMissing
	// the receiver told us it removed an item it had already acknowledged
	// (THROUGHPUTFIX §37.16). Not a gap: the gap recovery's burst is sized for
	// a few late packets and an eviction generation is bounded by what was in
	// flight on a dead route, so these ride the unbounded path.
	sendRecoveryEviction
)

type sendItem struct {
	transferItem

	contractId         *Id
	sendTime           time.Time
	resendTime         time.Time
	ackTimeout         time.Duration
	ackLifetimeIndex   int
	sendCount          int
	transferFrameBytes []byte
	acks               sendAckSet
	// The paced wire envelope is credited once on delivery. The first-write
	// timestamp also serves receiver timing for unpaced acknowledged Packs;
	// publication is protected by resendQueue.stateLock.
	pacingByteCount   ByteCount
	pacingSentAtNanos int64
	pacingBurst       uint64
	// selectiveAcked marks an item whose resend is paused by a selective ack
	// (see receiveAck). selectiveGapRecovered and ackTailProbeCount bound receiver-
	// paced data recovery per item. recoveryKind marks the scheduled attempt so it
	// does not inflate ordinary timeout backoff and remains observable.
	selectiveAcked bool
	// Independent of recovery's SACK flag, which a resend can clear.
	deliveryObserved bool
	// Service publication is independent of worker-owned logical delivery.
	serviceCreditObserved bool
	// Exact first-write timing state; protected by resendQueue.stateLock.
	rttState              sendItemRttState
	rttH1                 bool
	selectiveGapRecovered bool
	// deferralOutstanding is set while this item's own retransmit is waiting
	// out a deferral and cleared when that retransmit is finally written. It
	// sits in the existing bool run, so the item gains no bytes
	// (FLIGHTGATEFIX §23.2).
	deferralOutstanding  bool
	gapFollowupScheduled bool
	ackTailProbeCount    int32
	// When carrierRoute took the newest write, in milliseconds. It wraps, so
	// only the time since then can be read from it.
	lastWriteMillis  uint32
	recoveryKind     sendRecoveryKind
	promotedHead     bool
	head             bool
	hasContractFrame bool
	// forceUnwrapped pins this item to plaintext on every (re)send, so the
	// outer wrap is skipped even if the per-peer cipher becomes available
	// between the initial send and a retransmit.
	forceUnwrapped                bool
	transportWriteObserved        bool
	unreliableCarrierObserved     bool
	reliableCarrierObserved       bool
	reliableRoute                 Route
	hybridReliableCarrierObserved bool
	unreliableFlightTracked       bool
	unreliableFlowReserve         bool
	// Use this trailing flag run's spare bytes; the run before reliableRoute
	// is already full and would add an entire alignment word for this flag.
	contractControl    bool
	noBudget           bool
	deliverImmediately bool
	immediateCounted   bool
	// Worker-owned FIFO cohorts occupy spare flag padding. A successful
	// later physical copy clears only this original's captured evidence.
	fifoRepairPending  bool
	fifoRepairAccepted bool
	fifoRepairMarks    uint8
	// expectsAck records whether this item was written on the acknowledged
	// lane. The resend queue is retention — an item there is charged to the
	// window, resent on a timer, probed and lease-tracked — so an item that
	// expects no acknowledgement has nothing to retain and must never be
	// there (THROUGHPUTFIX §38.12). Recorded rather than inferred, because
	// sequence number zero is both the unacknowledged marker and a legitimate
	// first reliable number.
	expectsAck bool
	// carrierChanged is set once a write of this item lands on a route other
	// than the one its previous write took. From then on an acknowledgement
	// of it proves nothing about either lane, since the copy the receiver
	// acknowledged may be any of them: a direct-lane item resent through the
	// relay while the direct flight was full is acknowledged by its direct
	// copy, and crediting that to the relay would prove every relay item
	// below it dropped. Such an item is excluded from lane attribution and
	// keeps merged's timer (FLIGHTGATEFIX §32.6).
	carrierChanged bool
	// The item's admission was settled to what it holds and its sequence's
	// rewrite reserve counts it (settleRetainedSendItem); in spare flag
	// padding, so the item gains no bytes.
	rewriteSettled bool
	// Two captured/current receiver-withdrawal bits, under queue.stateLock.
	pendingEvictionPhases uint8
	// The connection of the message on an exit, also where schedulingKey is
	// empty; in spare flag padding.
	lineFlow      windowLineFlow
	schedulingKey sendSchedulingKey
	// carrierRoute is the route of the newest successful write, any carrier;
	// acknowledgement progress is reported per route from it (M6 watchdog).
	carrierRoute Route
	// laneAckedAtLastFiring is the highest sequence number this item's own
	// lane had acknowledged when this item last looked, which is its timer's
	// last firing or the promotion that moved that firing forward. The next
	// firing asks whether anything below it has moved since. §34.5 expected
	// the per-route slots to carry this and they cannot: "since X's last
	// firing" is per item and per position, and a slot holds one number for
	// the whole lane. It sits against the 8-byte fields at the end of the
	// struct, so the item grows by its own 8 bytes and no padding
	// (FLIGHTGATEFIX §34.3).
	laneAckedAtLastFiring uint64
	// timeoutDeferCount is how many RTOs of this item were deferred while the
	// cumulative ack kept advancing (§13.5), and timeoutDeferAckTime is the
	// cumulative ack the last deferral saw: the next one requires the ack to
	// have advanced since, so a hole nothing can acknowledge is deferred at
	// most once (FLIGHTGATEFIX §16).
	timeoutDeferCount   int
	timeoutDeferAckTime time.Time

	// messageType protocol.MessageType
}

// How long before at a connection took the item's newest write.
func (self *sendItem) sinceWrite(at time.Time) time.Duration {
	return time.Duration(uint32(at.UnixMilli())-self.lastWriteMillis) * time.Millisecond
}

// Whether the next missing item is written again at once, when an answer at the
// time at confirms all before it. That is so for the first answer after a
// silence, if the newest copy of the item is older than confirmedAge, the age of
// what the same connection took last and is confirmed now. The copy is most
// likely lost then, the receiver waits for it, and written after a wait it would
// arrive behind all the new data that the window takes. Later answers don't
// decide so: where everything is late and nothing is lost, each of them would
// have one more item written again.
func (self *sendItem) lostInSilence(confirmedAge time.Duration, previousAckTime time.Time, at time.Time) bool {
	age := self.sinceWrite(at)
	return 1 < self.sendCount && confirmedAge < age && age < at.Sub(previousAckTime)
}

// sendItem survives until the transfer acknowledgement, so it cannot be
// stack-allocated. A process-wide bounded pool captures the steady in-flight
// working set without multiplying retained objects by every window Client.
// 1024 items cover the measured steady flight and bound retained struct data
// to 616 KiB on 64-bit targets, as guarded by the exact landing size test.
// Bursts beyond the cap fall back to GC.
const sendItemPoolCapacity = 1024

var sendItemPool = make(chan *sendItem, sendItemPoolCapacity)

func takeSendItem() *sendItem {
	select {
	case item := <-sendItemPool:
		return item
	default:
		return &sendItem{}
	}
}

func clearSendItemPool() {
	func() {
		for {
			select {
			case <-sendItemPool:
			default:
				return
			}
		}
	}()
	func() {
		for {
			select {
			case <-sendAckSetOverflowPool:
			default:
				return
			}
		}
	}()
	for {
		select {
		case <-noAckSendSetOverflowPool:
		default:
			return
		}
	}
}

func (self *sendItem) messagePoolReturn() {
	MessagePoolReturn(self.transferFrameBytes)
	self.releaseMemory()
	*self = sendItem{}
	select {
	case sendItemPool <- self:
	default:
		// Preserve a hard process-wide retention cap. An acknowledgement never
		// waits for reuse capacity.
	}
}

// the resend queue accounts items by their actual transfer frame size rather
// than the app message size (`messageByteCount`, which still drives contract
// accounting). For small messages the frame overhead dominates, and
// content-based accounting would let `ResendQueueMaxByteCount` admit tens of
// thousands of in-flight messages, far more than the path can ack inside the
// resend timeout under load.
// note the resend loop only mutates `transferFrameBytes` (set head) while the
// item is removed from the queue, so the add/remove accounting stays consistent.
func (self *sendItem) MessageByteCount() ByteCount {
	if self.noBudget {
		return 0
	}
	return ByteCount(len(self.transferFrameBytes))
}

// Send queues use the encoded frame length for both their per-sequence limit
// and their shared resend budget. transferItem.QueueByteCount cannot delegate
// to this type's MessageByteCount through the embedded receiver, so implement
// the retained-accounting method explicitly instead of silently charging the
// base transferItem's (unused) messageByteCount field.
func (self *sendItem) QueueByteCount() ByteCount {
	if self.noBudget {
		return 0
	}
	if self.memoryBudget != nil {
		return self.queueByteCount
	}
	return self.MessageByteCount()
}

// a send event queue which is the union of:
// - resend times
// - ack timeouts
type resendQueue = transferQueue[*sendItem]

func newResendQueue(budget *TransferMemoryBudget, minByteCount ByteCount) *resendQueue {
	queue := newTransferQueue[*sendItem](func(a *sendItem, b *sendItem) int {
		if a.resendTime.Before(b.resendTime) {
			return -1
		} else if b.resendTime.Before(a.resendTime) {
			return 1
			// This queue belongs to one sequence. Equal deadlines must recover
			// its earliest hole before spending service on later retained data.
		} else if a.sequenceNumber < b.sequenceNumber {
			return -1
		} else if b.sequenceNumber < a.sequenceNumber {
			return 1
		} else {
			return 0
		}
	})
	queue.setBudget(budget, minByteCount)
	return queue
}

// How a full receive hold treats an arrival earlier than what it holds.
type ReceiveHoldPolicyKind int

const (
	// Keep the hold sequence-earliest by evicting the latest held item, and
	// acknowledge a held item only once it can no longer be evicted
	// (THROUGHPUTFIX §37.20). The default, and receiver-only: it needs its own
	// capacity, its delivery point, its held set and a frame size, and nothing
	// of its peer.
	ReceiveHoldCommittedPrefix ReceiveHoldPolicyKind = iota
	// Evict the latest held item and acknowledge on admission, which is every
	// tree before §37.17. Kept as an arm: an evicted item was acknowledged, so
	// its removal is a withdrawal the sender learns of only when an
	// acknowledgement-tail probe reaches it, serialised, twice, and then a
	// minute (§37.19).
	ReceiveHoldEvict
	// Refuse the arrival and never evict, which is §37.17's guard one as first
	// landed. Truthful, and it starves at high overrun because the only way a
	// full hold empties is the head draining its contiguous prefix, and a
	// middle gap that would extend that prefix is refused: measured at a
	// 6.4 times overrun, none of four runs completed against evicting's two,
	// with 53,509 loss events against 25,227 (§37.20).
	ReceiveHoldRefuse
)

const defaultPeerReceiveSequenceLimit = 4096

type ReceiveBufferSettings struct {
	// Live ordinary peer workers, including retiring generations. A nonpositive
	// value uses the default. Platform control can still close or repair peers.
	// A head past it is dropped and its sender resends. Nothing charges a
	// sequence to a ledger, so a phone's memory target takes 40
	// (defaultReceiveBufferSettingsWithMemoryTarget).
	MaxPeerSequenceCount int
	// The immediate receipt histories a client keeps, one for each receive
	// head that took a reliable Pack ahead of its gap
	// (transfer_immediate_receive.go). A history outlives its sequence, so a
	// retry after the worker's exit is still answered. At the count a new
	// head's history takes the place of one with no pending receipt that
	// never secured a receipt, whose contract expired, or whose head has run
	// no sequence for IdleTimeout; with none, the new head's Packs wait for
	// their order instead of passing a gap. Nothing charges a history to a
	// ledger (up to 3.5 KiB, with its receipt ranges), so a phone's memory
	// target takes 256. A nonpositive value uses the default, 1024.
	ImmediateHistoryMaxCount int
	// The first Packs of a sequence that replaces another on its lane are kept
	// while the older one ends, so that a peer that starts again waits for no
	// resend (receiveSuccessor). What is kept is counted in the receive memory
	// and takes no room from another Pack. A Pack past one of these bounds is
	// dropped, and its sender sends it again. A nonpositive bound or no budget
	// keeps none.
	//
	// Packs of one sequence: what it sends before its first acknowledgement, a
	// handshake message or an identity proof and the first application
	// messages. Of a sequence seen to be replaced, one or two arrived too early.
	SuccessorPackMaxCount int
	// Bytes of one peer over all its lanes. The largest Pack a sequence opens
	// with, a post-quantum identity proof sent again, takes 17 KiB with the
	// pool roots of its frame and message; the rest is for those behind it.
	SuccessorPeerMaxByteCount ByteCount
	// Bytes of all peers, over every client that shares the budget, as a
	// device's clients share PackQueueBudget. The default, 256 KiB, holds the
	// first message of a handshake, 5 KiB, from about 50 peers that come back
	// at once. The older sequences end within milliseconds, and the room is
	// free again. A 32 MiB device runs up to nine clients, eight of them window
	// clients with two peers each, the exit and the platform: with a budget
	// each they could keep 768 KiB, so they share one. It bounds only: the
	// memory is counted in PackQueueBudget, or in ReceiveQueueBudget without
	// one.
	SuccessorBudget *TransferMemoryBudget
	// Nil by default. Metadata-only diagnostic trace; must not block.
	ProgressObserver func(TransferProgressEvent)
	// How long the delivery point may stand still behind a missing item before
	// the sequence ends. A delivery point that moves restarts it, however long
	// the later items have been held (ReceiveSequence.gapSince).
	GapTimeout time.Duration
	// A shorter gap timeout that ends a window client's sequence only while
	// its owner's evidence shows the device's link delivers
	// (transfer_link_evidence.go): a hole an exit has not repaired while the
	// tunnel receives from others is the exit's. Without that evidence the
	// sequence keeps GapTimeout. Zero, the default, or a value at or past
	// GapTimeout leaves only GapTimeout.
	WarmGapTimeout time.Duration
	// How often a sequence that holds nothing looks whether the room it keeps for a
	// refused message is still needed (expireReceiveMemoryPressure): others that give
	// memory back don't wake it, which would take a wake for every release. The
	// default, 5 s, is a small part of GapTimeout, which ends the wait anyway, and
	// costs a sequence that keeps no room nothing. Nonpositive: it looks only then.
	KeptRoomLookTimeout time.Duration
	IdleTimeout         time.Duration
	// Physical escrow reserved before acknowledging a retained original. One
	// exact same-identity promoted head may borrow it; nonpositive withholds
	// those commitments. The default covers a 16-KiB proof root plus the inline
	// owner. Custom larger contract envelopes need a matching value. An original
	// already carrying a larger proof cannot commit against a smaller slot.
	// Explicit no-contract peers reserve only the inline owner.
	ReceiveHeadContractRepairByteCount ByteCount

	SequenceBufferSize int
	// H1SequenceBufferSize optionally gives reliable H1 arrivals more burst
	// handoff slots than other carriers. Nonpositive values inherit
	// SequenceBufferSize. The channel is allocated at the larger count, while
	// Pack enforces the carrier-specific limit so H3 cannot consume H1's memory
	// spend. Encoded bytes remain independently bounded below.
	H1SequenceBufferSize int
	// H1SequenceBufferAdaptiveMaxSize optionally lets a continuously saturated
	// reliable H1 flow deepen beyond H1SequenceBufferSize. The channel reserves
	// pointer slots up to this hard maximum, while Pack ownership is admitted
	// incrementally and remains subject to the unchanged byte limits and shared
	// PackQueueBudget. Nonpositive or <= H1SequenceBufferSize disables growth.
	H1SequenceBufferAdaptiveMaxSize int
	// H1SequenceBufferAdaptiveStepSize is the number of slots granted per
	// qualifying saturation epoch. Nonpositive disables growth.
	H1SequenceBufferAdaptiveStepSize int
	// H1SequenceBufferAdaptiveSaturationThreshold is the number of distinct
	// full-queue Pack calls required before one step is granted.
	H1SequenceBufferAdaptiveSaturationThreshold int
	// H1SequenceBufferAdaptiveSaturationWindow bounds the elapsed time between
	// qualifying full-queue calls. A later episode starts a new streak.
	// Nonpositive disables growth.
	H1SequenceBufferAdaptiveSaturationWindow time.Duration
	// H1SequenceBufferAdaptiveMaxByteCount is the maximum logical encoded-byte
	// allowance earned alongside adaptive H1 count depth. The shared exact
	// retained-allocation budget remains the hard device-wide memory bound.
	// Nonpositive or <= H1SequenceBufferByteCount keeps the byte limit fixed.
	H1SequenceBufferAdaptiveMaxByteCount ByteCount
	// H1SequenceBufferAdaptiveStepByteCount is the logical byte allowance
	// granted with each qualifying count step. Nonpositive keeps bytes fixed.
	H1SequenceBufferAdaptiveStepByteCount ByteCount
	// SequenceBufferByteCount bounds encoded TransferFrame bytes waiting in
	// one ReceiveSequence handoff channel. Nonpositive values retain legacy
	// count-only behavior for explicitly constructed settings. H1 arrivals
	// have the already-funded exception documented below; other carriers
	// retain this per-sequence limit even when their physical owner is paid.
	SequenceBufferByteCount ByteCount
	// H1SequenceBufferByteCount optionally gives reliable H1 arrivals a larger
	// encoded-byte burst allowance. Nonpositive values inherit
	// SequenceBufferByteCount. Count and bytes are selected from the same
	// carrier, so an H3 arrival cannot consume this H1-only allowance. A
	// canonical H1 Pack fully funded in the same tree as PackQueueBudget uses
	// that shared quota instead of this local byte cap, including an inherited
	// base cap. Count/channel bounds and physical ownership still apply.
	// Unowned, legacy and separate-root H1 Packs retain the local byte limit.
	H1SequenceBufferByteCount ByteCount
	// PackQueueBudget, when set, is an exact byte budget shared across every
	// ReceiveSequence handoff channel using these settings. Per-sequence count
	// and channel bounds preserve local isolation. Canonical H1 decoded owners
	// in the same physical tree use this quota in place of their local byte
	// cap; all other Packs retain both limits. Every physical owner stays charged
	// until its actual return, independently of this handoff permission.
	PackQueueBudget *TransferMemoryBudget
	// PackQueueRetainedByteAccounting charges PackQueueBudget for the pooled
	// decoded message roots plus the decoded-owner envelope. The per-flow
	// SequenceBufferByteCount limits remain encoded logical bytes. This is an
	// opt-in diagnostic; default mobile, desktop, and server paths avoid the
	// extra scan.
	PackQueueRetainedByteAccounting bool
	// H1PackHandoffTimeout retains the legacy H1 policy for dedicated
	// per-sequence callers. The shared Client pump never inherits this wait.
	// Positive capacity waits begin after acquiring the admission mutex;
	// negative values wait for capacity or cancellation. Zero also refuses a
	// busy admission mutex without transferring ownership.
	H1PackHandoffTimeout time.Duration
	// ReliablePackHandoffTimeout is the dedicated-caller policy for an exact
	// reliable lane (H1, H3/DNS QUIC stream, SCTP or framed server exchange).
	// The default remains a cancellation-bounded wait for compatibility;
	// canonical shared Client admission is always zero, for every carrier.
	ReliablePackHandoffTimeout time.Duration
	// H1AckHandoffTimeout retains the dedicated legacy ACK-channel policy.
	// Production ACK state coalesces compact values, and the shared Client
	// pump always refuses a busy ACK admission owner without waiting.
	H1AckHandoffTimeout time.Duration
	// AckBufferSize int

	AckCompressTimeout time.Duration
	// Distinct selective ACKs above one cumulative head that end the wait
	// early, and enable the early wake on a head ack that advances past
	// selectively acked items. Should match the sender's
	// SelectiveAckGapThreshold. Zero keeps the fixed compression interval.
	AckGapWakeSelectiveCount int

	MinMessageByteCount ByteCount

	// min number of resends before checking abuse
	// ResendAbuseThreshold int
	// max legit fraction of sends that are resends
	// ResendAbuseMultiple float64

	MaxPeerAuditDuration time.Duration

	WriteTimeout time.Duration

	ReceiveQueueMaxByteCount ByteCount
	// ReceiveQueueMinByteCount is the guaranteed per-sequence floor when
	// `ReceiveQueueBudget` is set (see `ResendQueueMinByteCount`)
	ReceiveQueueMinByteCount ByteCount
	// ReceiveQueueBudget, when set, is a byte budget shared across sequences
	// (see `ResendQueueBudget`)
	ReceiveQueueBudget *TransferMemoryBudget
	// WindowSizing derives the hold from the surface, the same one switch the
	// send side takes (THROUGHPUTFIX §37.4). Constant is today's hold exactly.
	WindowSizing WindowSizingPolicyKind
	// AdvertiseReceiveWindow puts what this receiver can still hold out of
	// order on the acknowledgement, so the sender may clamp its window to it
	// (THROUGHPUTFIX §37.3). Off by default and held out of the landing until
	// the multi-route failover cell of §37.15 reports: the one reachable case
	// for it is a route dying with frames striped across two routes, which no
	// cell has yet run, and the shipping window is under the hold by an
	// accident of ordering rather than by design.
	AdvertiseReceiveWindow bool
	// SuppressAckTimingAdvertisement omits ACK compression and
	// receiver-residence fields. Its zero value preserves the historical and
	// shipping behavior: advertise timing. True is wire-compatible with a
	// provider predating paced-transfer feedback; local compression remains
	// unchanged.
	SuppressAckTimingAdvertisement bool
	// SuppressGroupedAck acknowledges each held message on its own, as a
	// receiver does that predates Pack.grouped_ack.
	SuppressGroupedAck bool
	// AcceptContractAhead advertises on every acknowledgement that this
	// receiver registers a successor contract announced ahead of its data
	// (THROUGHPUTFIX §39.1). On by default, because the receive side of the
	// change is one method that stores a verified contract and switches
	// nothing: a receiver that understands it has nothing to lose by saying
	// so, and a sender that does not announce is unaffected. Off makes this
	// receiver indistinguishable from a legacy peer, which is what a cell
	// measuring the difference in one binary needs.
	AcceptContractAhead bool
	// ReceiveHoldPolicy decides what a full hold does with an arrival that is
	// earlier than what it holds (THROUGHPUTFIX §37.20). One field with three
	// arms, because that is what made the two preceding policies measurable
	// against each other in one binary.
	ReceiveHoldPolicy ReceiveHoldPolicyKind
	// EvictionNotice puts the sequence numbers of items this receiver removed
	// from its hold after acknowledging them onto the next acknowledgement, so
	// the sender resends them instead of holding a sixty second lease on bytes
	// that are gone (THROUGHPUTFIX §37.16). On by default: silent reneging is a
	// correctness defect that exists without any window change, and a receiver
	// whose hold is smaller than its peer's window can reach it today. Off is
	// the pre-fix behaviour and exists so a cell can measure the difference in
	// one binary.
	EvictionNotice bool
	// ReceiveQueueRetainedByteAccounting charges the shared queue budget for
	// frame backing classes plus the decoded owner rather than payload bytes
	// alone. Per-sequence ReceiveQueueMaxByteCount remains a logical
	// payload window. Constrained mobile profiles enable this; server/default
	// paths retain their historical accounting and avoid the extra scan.
	ReceiveQueueRetainedByteAccounting bool
	// Optional shared head partition, a sibling of RX under the same immutable
	// parent with capacity at most RX. An exact-next FromProvider original may
	// use it after ordinary admission fails when a promise or actual paid later
	// data exists in its sequence. Actual paid consumer data also permits its
	// empty opening control or a full contract proof promoting that exact
	// tentative original. A registered provider's exact promised raw TCP/UDP
	// ToProvider head may also use it; actual TCP downstream custody is prepaid
	// before acceptance. Ordinary proof and packet policy govern delivery.
	// Every physical byte uses the same parent and root. The exact next message
	// of a sequence, its first one included, may fill the root up to its nominal
	// total past a lower live limit: it is delivered at once, and a cut below
	// what the tree holds must not stop every sequence. Where the sequence holds
	// later data, so may the run just above that message, within
	// ReceiveHeadRunMaxByteCount.
	ReceiveHeadRecoveryBudget *TransferMemoryBudget
	// The most retained bytes the head run of one receive sequence may hold
	// past a root cut. The head run is the consumer Packs just above the
	// delivery point whose every predecessor down to it is paid: delivering
	// the head delivers them. A gap retransmitted in order reaches the decoder
	// before the worker has delivered its head, so after a cut below the hold
	// (the memory brake, a measured reserve) each Pack behind the head was
	// refused at the cut and the gap closed one Pack a round trip. While its
	// sequence holds later data the run may fill the root up to its nominal
	// total, as the head does, until this sequence's run past the cut holds
	// this many bytes; it never passes another budget's total, and the run
	// stops 64 Packs past the delivery point. The bytes are transient: the run
	// delivers as its head does. The default, 256 KiB, passes about fourteen
	// full H1 Packs (eight 1280-byte packets each) or all 64 single-packet
	// Packs a round trip. A message above the delivery point that its sender marks as
	// its next counts here with all that it holds of ReceiveHeadRecoveryBudget, past a
	// root cut or not, at a provider with what its downstream owner takes, so that
	// budget has room for the next messages of the other sequences.
	// Values past 4 GiB act as 4 GiB. Nonpositive: only the exact head passes a root
	// cut, and no such message takes recovery memory.
	ReceiveHeadRunMaxByteCount ByteCount
	// What a sequence with an open gap leaves free of the memory it shares with
	// the other sequences, the admission root of ReceiveQueueBudget: one part in
	// ReceiveGapFreeDivisor of the root's nominal total, so a lowered limit
	// leaves the room as it is, but only a small part of the limit, or a very low
	// one would leave nothing to hold messages in. A message past the last one
	// held is refused where it would take that room, and asked for again only
	// once it fits beside it. Where the part comes to less than
	// ReceiveGapFreeMinByteCount nothing is left free: a room that the next
	// message does not fit into helps nobody.
	// Nothing held behind a gap can be delivered before the gap closes. Without
	// the room, pages through the other exits stood still for as long as a
	// download waited for its gap.
	// A message below the last one held fills the gap or a later hole and may
	// take the room, and so may a sequence without a gap, so a download that
	// loses nothing is never held back. The later holes count too: on a lossy
	// link much of what is sent again fills one, and a download that had to
	// wait for those slowed down.
	// The room lies below the root's live limit: the next message of every
	// sequence passes a lowered limit by itself (ReceiveHeadRecoveryBudget),
	// but not those that arrive with it.
	// Nonpositive divisor: nothing is left free. Only where received messages
	// are paid for as they are decoded (ownsDecodedReceiveMemory).
	ReceiveGapFreeDivisor      int
	ReceiveGapFreeMinByteCount ByteCount
	// Positive caps the legacy encoded-byte permission advertised on ACKs,
	// independently of logical hold and physical RX capacity. Nonpositive
	// preserves the existing advertisement; it does not reserve shared rights.
	AdvertisedReceiveWindowMaxByteCount ByteCount
	// Optional encoded/physical conversion for the attached RX budget total.
	// Positive numerator smaller than denominator applies that exact rational
	// scale; zero or identity preserves legacy sizing. This neither reserves
	// receive rights nor changes the wire field, logical hold or physical owner.
	AdvertisedReceiveWindowBudgetScaleNumerator   uint8
	AdvertisedReceiveWindowBudgetScaleDenominator uint8
	// Positive: the attached RX budget's term of the advertisement follows
	// its root's live limit (the sdk's memory brake or a measured reserve),
	// scaled by the root's total over its nominal total, but never below this
	// many encoded bytes. A root limit below its nominal total then slows the
	// peers rather than refusing what they send: a full-speed transfer holds
	// about the RX leaf's backing, and a root below the leaf refused those
	// packets at physical admission while the window still promised them.
	// Arrivals are never judged against the advertisement, so data already
	// sent under a larger one is admitted as physical capacity allows.
	//
	// A sender admits a message while its unacknowledged encoded bytes are
	// below the advertisement, so a positive floor always admits one message
	// to a sender with nothing outstanding, and its acknowledgement carries
	// the window back. The default, 16 KiB, is above one complete H1 Pack
	// (eight 1280-byte MTUs and its envelope). Nonpositive: the advertisement
	// ignores the root, as before.
	AdvertisedReceiveWindowRootFloorByteCount ByteCount

	// whether to allow nacks without a contract_id
	AllowLegacyNack bool

	MaxOpenReceiveContract int

	ProtocolVersion int

	// Nil test barriers expose exact worker and close-join boundaries without
	// changing production behavior.
	beforeCreateReceiveSequenceForTest func(receiveSequenceId)
	beforeRunReceiveSequenceForTest    func(receiveSequenceId)
	beforeCloseWaitForTest             func(receiveSequenceId)
	afterRunReceiveSequenceForTest     func(receiveSequenceId)
	beforeAckCompressWaitForTest       func(receiveSequenceId)
	afterAckWriteForTest               func(receiveSequenceId)
	h1SaturationNowForTest             func() time.Time
	beforeAckWorkerStopForTest         func(receiveSequenceId)
	afterAckWriterOpenForTest          func(receiveSequenceId, MultiRouteWriter)
	afterAckWritesCanceledForTest      func(receiveSequenceId)
	// Nil observer counts each arm of the ACK worker's compression and quiet
	// head timers: a timer created, one reset after its fire was taken, or a
	// pending one replaced for an earlier deadline.
	afterAckCompressTimerArmForTest func(receiveSequenceId)
	// Nil observer exposes an idle check while producer admission is held.
	afterIdleCloseForTest func(receiveSequenceId, bool)
	// Nil observer counts each arm of the receive loop's deadline timer.
	afterDeadlineTimerArmForTest func(receiveSequenceId)
	// Nil by default. Exposes the fixed handoff census without changing admission.
	afterGapHandoffSnapshotForTest func(receiveSequenceId, int)
	// Nil by default. Runs on the updating goroutine after each ACK window
	// Update or UpdateDeliveredPrefix, the edges where the ACK worker may
	// drain the window.
	afterAckWindowUpdateForTest func(receiveSequenceId)

	// Borrows the decoded owner at stable lifetime boundaries outside locks/callbacks.
	receiveOwnerStageForTest func(*ReceiveSequence, *decodedPackOwner, string)
}

func (self *ReceiveBufferSettings) packHandoffTimeout(
	transportType TransportType,
	reliabilities ...CarrierReliability,
) time.Duration {
	if self == nil {
		return 0
	}
	if 0 < len(reliabilities) {
		switch reliabilities[0] {
		case CarrierReliabilityReliable:
			return self.ReliablePackHandoffTimeout
		case CarrierReliabilityUnreliable:
			return 0
		}
	}
	if transportType == TransportTypeH1 {
		return self.H1PackHandoffTimeout
	}
	return 0
}

func (self *ReceiveBufferSettings) ackHandoffTimeout(transportType TransportType) time.Duration {
	if self != nil && transportType == TransportTypeH1 {
		return self.H1AckHandoffTimeout
	}
	return 0
}

type receiveSequenceId struct {
	Source      TransferPath
	SequenceId  Id
	LogicalLane uint32
	// EncryptionRole separates the inbound streams that map to our server
	// session (normal peer data — the default) from those that map to our
	// client session (the peer's EncryptedControl carrier + server replies).
	// SequenceId alone is already unique; the role makes the owning session
	// explicit and keys the per-role head tracking.
	EncryptionRole sequenceTlsRole
	// EncryptionCompanion separates the inbound streams owned by the companion
	// session from those owned by the regular session of the same role, so a
	// peer running both modes maps each stream to the right per-peer session.
	EncryptionCompanion bool
}

// receiveSequenceHeadKey identifies the head (newest) receive sequence for a
// given (source, companion, role, lane). Supersession — drop-older /
// upgrade-newer by SequenceId — happens within a single key: the peer's
// client and server streams, its companion and regular streams, and its
// sequence lanes (force-stream / companion-contract / logical lane, Pack
// fields 10/11/12)
// reform independently, so they must not supersede each other. Packs from
// peers that predate the lane fields decode to the false/false lane, which
// is exactly the legacy merged behavior.
type receiveSequenceHeadKey struct {
	Source              TransferPath
	EncryptionRole      sequenceTlsRole
	EncryptionCompanion bool
	ForceStream         bool
	CompanionContract   bool
	LogicalLane         uint32
}

// Converts the complete receive-buffer lane discriminator into callback and
// reply metadata. Transport-local StreamId is removed at this boundary.
func (self receiveSequenceHeadKey) transferKey() TransferKey {
	return TransferKey{
		ForceStream:         self.ForceStream,
		CompanionContract:   self.CompanionContract,
		EncryptionRole:      self.EncryptionRole.toProtobuf(),
		EncryptionCompanion: self.EncryptionCompanion,
		LogicalLane:         self.LogicalLane,
	}
}

// rejectedReceiveSequenceCapacity bounds permanent receive-sequence
// tombstones. One bad contract is deterministic for that sequence id; without
// a tombstone, every sender retransmit recreated the sequence, reverified the
// same contract, and emitted the same error chain at the cold resend cadence.
const rejectedReceiveSequenceCapacity = 1024

type ReceiveBuffer struct {
	ctx    context.Context
	client *Client
	log    Logger

	receiveBufferSettings *ReceiveBufferSettings

	mutex  sync.Mutex
	closed bool
	// the head receive sequences
	// source id -> receive sequence
	receiveSequences       map[receiveSequenceId]*ReceiveSequence
	headReceiveSequenceIds map[receiveSequenceHeadKey]receiveSequenceId
	// rejectedReceiveSequenceIds stores the newest permanently rejected
	// sequence per source/session key. Rejection applies to that exact id;
	// failed authentication cannot impose an ordering floor on other ids.
	// The FIFO bounds memory across hostile or stale peers.
	rejectedReceiveSequenceIds   map[receiveSequenceHeadKey]Id
	rejectedReceiveSequenceOrder []receiveSequenceHeadKey
	// activeReceiveSequences retains workers through their final Pack-channel
	// drain, which occurs after their public head/index entries are removed.
	activeReceiveSequences map[*ReceiveSequence]bool
	// Kept first Packs per lane whose older sequence still ends; nil until the
	// first.
	receiveSuccessors map[receiveSequenceHeadKey]*receiveSuccessor
	// what they hold for each peer
	receiveSuccessorPeerByteCounts map[Id]ByteCount
	// ended workers that hand over, whose place their successor takes
	handingOverCount int
	// Bounded successful immediate receipts outlive ordinary worker retirement.
	immediateHistories map[receiveSequenceHeadKey]*receiveImmediateHistory
	// the live sequence holding each open receive contract, for the
	// platform's close requests (CloseSequences). Its own lock.
	contractHolders *receiveContractHolders
	// Nonzero receive lanes share one fixed reorder pool when the caller did
	// not already install a device-wide ReceiveQueueBudget.
	logicalLaneReceiveBudget *TransferMemoryBudget

	beforeCreateReceiveSequenceForTest func(receiveSequenceId)
	beforeRunReceiveSequenceForTest    func(receiveSequenceId)
	beforeCloseWaitForTest             func(receiveSequenceId)
	afterRunReceiveSequenceForTest     func(receiveSequenceId)
}

func NewReceiveBuffer(ctx context.Context,
	client *Client,
	receiveBufferSettings *ReceiveBufferSettings) *ReceiveBuffer {
	return &ReceiveBuffer{
		ctx:                    ctx,
		client:                 client,
		log:                    client.log,
		receiveBufferSettings:  receiveBufferSettings,
		receiveSequences:       map[receiveSequenceId]*ReceiveSequence{},
		headReceiveSequenceIds: map[receiveSequenceHeadKey]receiveSequenceId{},
		activeReceiveSequences: map[*ReceiveSequence]bool{},
		contractHolders:        newReceiveContractHolders(),
		beforeCreateReceiveSequenceForTest: receiveBufferSettings.
			beforeCreateReceiveSequenceForTest,
		beforeRunReceiveSequenceForTest: receiveBufferSettings.
			beforeRunReceiveSequenceForTest,
		beforeCloseWaitForTest: receiveBufferSettings.beforeCloseWaitForTest,
		afterRunReceiveSequenceForTest: receiveBufferSettings.
			afterRunReceiveSequenceForTest,
	}
}

// removeRejectedReceiveSequenceWithLock removes one tombstone and its bounded
// FIFO entry. Caller holds mutex; rejection is rare, so the bounded linear
// removal avoids another index map.
func (self *ReceiveBuffer) removeRejectedReceiveSequenceWithLock(
	headKey receiveSequenceHeadKey,
) {
	if _, ok := self.rejectedReceiveSequenceIds[headKey]; !ok {
		return
	}
	delete(self.rejectedReceiveSequenceIds, headKey)
	for i, key := range self.rejectedReceiveSequenceOrder {
		if key != headKey {
			continue
		}
		copy(
			self.rejectedReceiveSequenceOrder[i:],
			self.rejectedReceiveSequenceOrder[i+1:],
		)
		lastIndex := len(self.rejectedReceiveSequenceOrder) - 1
		self.rejectedReceiveSequenceOrder[lastIndex] = receiveSequenceHeadKey{}
		self.rejectedReceiveSequenceOrder =
			self.rejectedReceiveSequenceOrder[:lastIndex]
		return
	}
}

// rejectReceiveSequenceWithLock records the newest deterministic contract
// failure for one source/session key. Caller holds mutex.
func (self *ReceiveBuffer) rejectReceiveSequenceWithLock(
	headKey receiveSequenceHeadKey,
	sequenceId Id,
) {
	// Contract rejection is exceptional. Allocating the full tombstone FIFO
	// for every Client made the normal provider path pay roughly 48 KiB per
	// receive buffer even when no peer had ever presented a bad contract.
	// Keep the exact bounded capacity, but materialize it only on first use.
	if self.rejectedReceiveSequenceIds == nil {
		self.rejectedReceiveSequenceIds = map[receiveSequenceHeadKey]Id{}
		self.rejectedReceiveSequenceOrder = make(
			[]receiveSequenceHeadKey,
			0,
			rejectedReceiveSequenceCapacity,
		)
	}
	if rejectedSequenceId, ok := self.rejectedReceiveSequenceIds[headKey]; ok {
		if rejectedSequenceId.LessThan(sequenceId) {
			self.rejectedReceiveSequenceIds[headKey] = sequenceId
		}
		return
	}
	if rejectedReceiveSequenceCapacity <= len(self.rejectedReceiveSequenceOrder) {
		oldestHeadKey := self.rejectedReceiveSequenceOrder[0]
		delete(self.rejectedReceiveSequenceIds, oldestHeadKey)
		copy(
			self.rejectedReceiveSequenceOrder,
			self.rejectedReceiveSequenceOrder[1:],
		)
		lastIndex := len(self.rejectedReceiveSequenceOrder) - 1
		self.rejectedReceiveSequenceOrder[lastIndex] = receiveSequenceHeadKey{}
		self.rejectedReceiveSequenceOrder =
			self.rejectedReceiveSequenceOrder[:lastIndex]
	}
	self.rejectedReceiveSequenceIds[headKey] = sequenceId
	self.rejectedReceiveSequenceOrder =
		append(self.rejectedReceiveSequenceOrder, headKey)
}

// Rejects only repeats of the failed generation. Its unauthenticated id cannot
// prevent another generation, even a lower one, from presenting a valid
// contract. Caller holds mutex.
func (self *ReceiveBuffer) rejectReceiveSequenceRetransmitWithLock(
	headKey receiveSequenceHeadKey,
	sequenceId Id,
) bool {
	rejectedSequenceId, ok := self.rejectedReceiveSequenceIds[headKey]
	if !ok {
		return false
	}
	if sequenceId == rejectedSequenceId {
		return true
	}
	self.removeRejectedReceiveSequenceWithLock(headKey)
	return false
}

// removeReceiveSequenceWithLock removes one completed worker without disturbing
// a newer worker that already became the head. Caller holds mutex. Run has
// returned (or WaitForExit has completed), so rejectRetransmits is stable.
func (self *ReceiveBuffer) removeReceiveSequenceWithLock(
	receiveSequenceId receiveSequenceId,
	headKey receiveSequenceHeadKey,
	receiveSequence *ReceiveSequence,
) {
	if receiveSequence != self.receiveSequences[receiveSequenceId] {
		return
	}
	if receiveSequence.rejectRetransmits {
		self.rejectReceiveSequenceWithLock(
			headKey,
			receiveSequenceId.SequenceId,
		)
	}
	delete(self.receiveSequences, receiveSequenceId)
	if self.headReceiveSequenceIds[headKey] == receiveSequenceId {
		delete(self.headReceiveSequenceIds, headKey)
		if history := self.immediateHistories[headKey]; history != nil {
			// the head's history starts its idle time
			history.sequenceExitTime = time.Now()
		}
	}
}

func (self *ReceiveBuffer) Pack(receivePack *ReceivePack, timeout time.Duration) (bool, error) {
	select {
	case <-receivePack.carrierDone():
		return false, errors.New("receive carrier closed")
	default:
	}
	logicalLane := uint32(0)
	if receivePack.Pack != nil {
		logicalLane = receivePack.Pack.LogicalLane
		if maxLogicalDataLaneCount < logicalLane {
			return false, fmt.Errorf("logical lane %d exceeds maximum %d", logicalLane, maxLogicalDataLaneCount)
		}
	}
	receiveSequenceId := receiveSequenceId{
		Source:              receivePack.Source,
		SequenceId:          receivePack.SequenceId,
		EncryptionRole:      receivePack.EncryptionRole,
		EncryptionCompanion: receivePack.EncryptionCompanion,
		LogicalLane:         logicalLane,
	}
	// Head/supersession is tracked per (source, companion, role, lane): the
	// peer's client and server streams, its companion and regular streams,
	// and its sequence lanes reform independently and must not supersede each
	// other. A pack without lane fields (a pre-lane peer, or a caller that
	// carries no Pack) maps to the false/false legacy lane.
	headKey := receiveSequenceHeadKey{
		Source:              receiveSequenceId.Source,
		EncryptionRole:      receiveSequenceId.EncryptionRole,
		EncryptionCompanion: receiveSequenceId.EncryptionCompanion,
	}
	if receivePack.Pack != nil {
		headKey.ForceStream = receivePack.Pack.ForceStream
		headKey.CompanionContract = receivePack.Pack.CompanionContract
		headKey.LogicalLane = logicalLane
	}

	initReceiveSequence := func(skip *ReceiveSequence) *ReceiveSequence {
		for {
			if self.beforeCreateReceiveSequenceForTest != nil {
				self.beforeCreateReceiveSequenceForTest(receiveSequenceId)
			}
			self.mutex.Lock()

			// Physical cancellation is not a logical generation update. Check
			// again under the head lock before creating or superseding work.
			select {
			case <-receivePack.carrierDone():
				self.mutex.Unlock()
				receivePack.messagePoolReturn()
				return nil
			default:
			}
			if self.closed {
				self.mutex.Unlock()
				receivePack.messagePoolReturn()
				return nil
			}
			if self.rejectReceiveSequenceRetransmitWithLock(
				headKey,
				receiveSequenceId.SequenceId,
			) {
				self.mutex.Unlock()
				receivePack.messagePoolReturn()
				return nil
			}

			if history := self.immediateHistories[headKey]; history != nil &&
				receivePack.SequenceId.LessThan(history.sequenceId) {
				self.mutex.Unlock()
				receivePack.messagePoolReturn()
				return nil
			}
			receiveSequence, ok := self.receiveSequences[receiveSequenceId]
			if ok {
				if skip == nil || skip != receiveSequence {
					self.mutex.Unlock()
					return receiveSequence
				}
				if headReceiveSequenceId := self.headReceiveSequenceIds[headKey]; headReceiveSequenceId != receiveSequenceId {
					// The id's live sequence is not this pack's lane head: it
					// opened on another lane (the lane flags are in the head key,
					// not the id), and a sender never reuses an id across lanes.
					// Drop the pack rather than judge the sequence, which its own
					// exit removes.
					self.mutex.Unlock()
					if self.log.V(1).Enabled() {
						self.log.Infof(
							"[r]drop pack of another lane for sequence %s (%s %s c=%t)\n",
							receivePack.SequenceId, receivePack.Source,
							receivePack.EncryptionRole, receivePack.EncryptionCompanion,
						)
					}
					receivePack.messagePoolReturn()
					return nil
				}

				// The shared receive pump passes a zero timeout. It must not wait
				// for a closing worker: cancel, drop, and let Transfer resend after
				// lifecycle cleanup removes the old generation.
				receiveSequence.Cancel()
				self.mutex.Unlock()
				if timeout == 0 {
					self.client.recordReceivePackHandoffDrop(receivePack.MessageByteCount)
					receivePack.messagePoolReturn()
					return nil
				}
				select {
				case <-receiveSequence.exit:
				case <-receivePack.carrierDone():
					receivePack.messagePoolReturn()
					return nil
				}
				self.mutex.Lock()
				self.removeReceiveSequenceWithLock(
					receiveSequenceId,
					headKey,
					receiveSequence,
				)
				self.mutex.Unlock()
				continue
			}

			keep := func() {
				kept := self.keepSuccessorPackWithLock(headKey, receivePack)
				self.mutex.Unlock()
				if !kept {
					self.client.recordReceivePackHandoffDrop(receivePack.MessageByteCount)
					receivePack.messagePoolReturn()
				}
			}
			if timeout == 0 && self.receiveSuccessors[headKey] != nil {
				// behind the Packs already kept
				keep()
				return nil
			}

			if headReceiveSequenceId, headOk := self.headReceiveSequenceIds[headKey]; headOk {
				if receivePack.SequenceId.LessThan(headReceiveSequenceId.SequenceId) {
					// drop older sequences for source
					// this case happens when a client closes a sequence, then opens a new one,
					// before messages from the first are received.
					// A PERSISTENT stream of these drops for one source is the
					// signature of a sender-side sequence-key fork: two live send
					// sequences whose frames are indistinguishable on the wire
					// (same source, role, companion) — see `carrierForceStream`.
					if self.log.V(1).Enabled() {
						self.log.Infof("[r]drop older sequence %s < %s (%s %s c=%t)\n",
							receivePack.SequenceId, headReceiveSequenceId.SequenceId,
							receivePack.Source, receivePack.EncryptionRole, receivePack.EncryptionCompanion)
					}
					self.mutex.Unlock()
					receivePack.messagePoolReturn()
					return nil
				}
				if headReceiveSequenceId.SequenceId == receivePack.SequenceId {
					// The id has no live sequence (looked up above), so an index
					// naming it is stale. Heal it, as for a missing older head
					// below, and open the sequence.
					delete(self.headReceiveSequenceIds, headKey)
					self.mutex.Unlock()
					continue
				}
				if self.log.V(1).Enabled() {
					self.log.Infof("[r]upgrade older sequence %s < %s (%s %s c=%t)\n",
						headReceiveSequenceId.SequenceId, receivePack.SequenceId,
						receivePack.Source, receivePack.EncryptionRole, receivePack.EncryptionCompanion)
				}
				headReceiveSequence := self.receiveSequences[headReceiveSequenceId]
				if headReceiveSequence == nil {
					// Heal a stale index defensively. Normal lifecycle cleanup
					// removes both entries atomically under this lock.
					delete(self.headReceiveSequenceIds, headKey)
					self.mutex.Unlock()
					continue
				}
				headReceiveSequence.Cancel()
				if timeout == 0 {
					// Do not install the replacement until the old worker has
					// finished, and do not wait for it here. Its first Packs are
					// kept for that moment. Dropping one is safe: it was not
					// admitted, and its sender retains it until a Transfer ACK
					// arrives.
					keep()
					return nil
				}
				self.mutex.Unlock()

				// Sequence shutdown must finish before replacement for this
				// source. Wait outside the buffer-wide map lock so other peers
				// can keep finding and creating their sequences.
				select {
				case <-headReceiveSequence.exit:
				case <-receivePack.carrierDone():
					receivePack.messagePoolReturn()
					return nil
				}
				self.mutex.Lock()
				self.removeReceiveSequenceWithLock(
					headReceiveSequenceId,
					headKey,
					headReceiveSequence,
				)
				self.mutex.Unlock()
				continue
			}

			limit := self.receiveBufferSettings.MaxPeerSequenceCount
			if limit <= 0 {
				limit = defaultPeerReceiveSequenceLimit
			}
			if !headKey.Source.IsControlSource() && len(self.activeReceiveSequences)-self.handingOverCount >= limit {
				self.mutex.Unlock()
				self.client.recordReceivePackHandoffDrop(receivePack.MessageByteCount)
				receivePack.messagePoolReturn()
				return nil
			}
			if self.log.V(2).Enabled() {
				self.log.Infof("[r]new sequence %s\n", receivePack.SequenceId)
			}

			logicalLaneReceiveBudget := self.logicalLaneReceiveBudget
			if logicalLane != 0 &&
				self.receiveBufferSettings.ReceiveQueueBudget == nil &&
				logicalLaneReceiveBudget == nil {
				// As on send, preserve the disabled path's allocation profile and
				// create exactly one fixed byte pool on first negotiated data lane.
				logicalLaneReceiveBudget = NewTransferMemoryBudget(
					self.receiveBufferSettings.ReceiveQueueMaxByteCount,
				)
				self.logicalLaneReceiveBudget = logicalLaneReceiveBudget
			}
			receiveSequence = newReceiveSequenceWithLogicalLaneBudget(
				self.ctx,
				self.client,
				headKey.Source,
				receivePack.SequenceId,
				headKey.transferKey(),
				self.receiveBufferSettings,
				logicalLaneReceiveBudget,
			)
			if receiveSequence.session == nil && receiveSequence.ctx.Err() != nil {
				self.mutex.Unlock()
				self.client.recordReceivePackHandoffDrop(receivePack.MessageByteCount)
				receivePack.messagePoolReturn()
				return nil
			}
			receiveSequence.contractHolders = self.contractHolders
			if history := self.immediateHistories[headKey]; history != nil && history.sequenceId == receivePack.SequenceId {
				receiveSequence.immediateHistory = history
				receiveSequence.immediateDeliveryHistory.Store(history)
				history.stateLock.Lock()
				if history.hasCumulative && history.cumulative.sequenceNumber != math.MaxUint64 {
					receiveSequence.nextSequenceNumber = history.cumulative.sequenceNumber + 1
				}
				history.stateLock.Unlock()
			}
			self.receiveSequences[receiveSequenceId] = receiveSequence
			self.headReceiveSequenceIds[headKey] = receiveSequenceId
			self.activeReceiveSequences[receiveSequence] = true
			if ledger := self.client.memoryOwnerLedger; ledger != nil {
				ledger.admit(transferMemoryOwnerReceive, receiveSequence.memoryOwnerChannelBytes())
			}
			go self.runReceiveSequence(
				receiveSequenceId,
				headKey,
				receiveSequence,
			)
			self.mutex.Unlock()
			return receiveSequence
		}
	}

	var receiveSequence *ReceiveSequence
	var success bool
	var err error
	for i := 0; i < 2; i += 1 {
		select {
		case <-receivePack.carrierDone():
			return false, errors.New("receive carrier closed")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		default:
		}
		receiveSequence = initReceiveSequence(receiveSequence)
		if receiveSequence == nil {
			// drop
			return true, nil
		}
		if success, err = receiveSequence.Pack(receivePack, timeout); err == nil {
			if !success {
				receiveSequence.ackWindow.turnedAway(receivePack.Pack.SequenceNumber, receivePack.Unwrapped, receivePack.TransportType)
			}
			return success, nil
		}
		// sequence closed
	}
	return success, err
}

// runReceiveSequence owns one admitted worker through index removal and the
// final Pack-channel drain. Completion is published under the admission lock,
// so CloseAndWait cannot miss a worker between removal and cleanup.
func (self *ReceiveBuffer) runReceiveSequence(
	receiveSequenceId receiveSequenceId,
	headKey receiveSequenceHeadKey,
	receiveSequence *ReceiveSequence,
) {
	cleanup := false
	defer func() {
		self.handOverToSuccessor(headKey)
		self.mutex.Lock()
		delete(self.activeReceiveSequences, receiveSequence)
		if ledger := self.client.memoryOwnerLedger; ledger != nil {
			ledger.finish(transferMemoryOwnerReceive, receiveSequence.memoryOwnerChannelBytes(), cleanup)
		}
		close(receiveSequence.done)
		self.mutex.Unlock()
	}()
	if self.beforeRunReceiveSequenceForTest != nil {
		self.beforeRunReceiveSequenceForTest(receiveSequenceId)
	}
	HandleError(func() {
		defer func() {
			if self.afterRunReceiveSequenceForTest != nil {
				self.afterRunReceiveSequenceForTest(receiveSequenceId)
			}
		}()
		defer receiveSequence.Close()
		defer func() {
			if ledger := self.client.memoryOwnerLedger; ledger != nil {
				ledger.beginCleanup(transferMemoryOwnerReceive, receiveSequence.memoryOwnerChannelBytes())
				cleanup = true
			}
			self.mutex.Lock()
			self.removeReceiveSequenceWithLock(
				receiveSequenceId,
				headKey,
				receiveSequence,
			)
			self.mutex.Unlock()
		}()
		receiveSequence.Run()
	})
}

// The first Packs of the newest sequence on a lane, in arrival order, kept
// while the worker of the one it replaces ends. That worker owns the entry's
// end: an entry exists only while its handover is still to come or runs.
// SuccessorPackMaxCount and the settings behind it bound what is kept.
type receiveSuccessor struct {
	sequenceId  Id
	packs       []receiveSuccessorPack
	handingOver bool
}

// A kept Pack. Its memory is counted in budget and not admitted: no other Pack
// is refused for it.
type receiveSuccessorPack struct {
	receivePack *ReceivePack
	byteCount   ByteCount
	// none for a protocol Pack, which counts itself (countReceiveMemory)
	countedByteCount ByteCount
	budget           *TransferMemoryBudget
}

// Keeps a Pack for the sequence that follows on its lane, and reports whether
// it took ownership. The newest sequence wins.
func (self *ReceiveBuffer) keepSuccessorPackWithLock(headKey receiveSequenceHeadKey, receivePack *ReceivePack) bool {
	settings := self.receiveBufferSettings
	successor := self.receiveSuccessors[headKey]
	if successor == nil {
		successor = &receiveSuccessor{sequenceId: receivePack.SequenceId}
	} else if receivePack.SequenceId.LessThan(successor.sequenceId) {
		return false
	} else if successor.sequenceId != receivePack.SequenceId {
		self.dropSuccessorPacksWithLock(headKey, successor)
		successor.sequenceId = receivePack.SequenceId
	}
	peerId := headKey.Source.SourceId
	byteCount := receivePack.receiveQueueByteCount()
	if settings.SuccessorPackMaxCount <= len(successor.packs) ||
		settings.SuccessorPeerMaxByteCount-self.receiveSuccessorPeerByteCounts[peerId] < byteCount ||
		receivePack.ingressSequence != nil ||
		slices.ContainsFunc(successor.packs, func(kept receiveSuccessorPack) bool {
			return kept.receivePack.Pack != nil && receivePack.Pack != nil &&
				slices.Equal(kept.receivePack.Pack.MessageId, receivePack.Pack.MessageId)
		}) {
		return false
	}
	budget := settings.PackQueueBudget
	if budget == nil {
		budget = settings.ReceiveQueueBudget
	}
	// a protocol Pack counts itself (countReceiveMemory)
	countsItself := receivePack.decodedOwner != nil && receivePack.decodedOwner.countedBudget != nil
	if !receivePack.receiveMemoryOwned && !countsItself && budget != nil && budget.Available() < byteCount {
		return false
	}
	if settings.SuccessorBudget == nil || !settings.SuccessorBudget.TryReserve(byteCount) {
		return false
	}
	if receivePack.receiveMemoryOwned {
		// the claim it came with, which it takes again at the handover
		item := &receivePack.decodedOwner.receiveItem
		budget = item.memoryBudget
		item.memoryBudget = nil
		budget.Release(byteCount)
	}
	countedByteCount := byteCount
	if countsItself {
		countedByteCount = 0
	}
	budget.Count(countedByteCount)
	successor.packs = append(successor.packs, receiveSuccessorPack{
		receivePack:      receivePack,
		byteCount:        byteCount,
		countedByteCount: countedByteCount,
		budget:           budget,
	})
	if self.receiveSuccessors == nil {
		self.receiveSuccessors = map[receiveSequenceHeadKey]*receiveSuccessor{}
		self.receiveSuccessorPeerByteCounts = map[Id]ByteCount{}
	}
	self.receiveSuccessors[headKey] = successor
	self.receiveSuccessorPeerByteCounts[peerId] += byteCount
	return true
}

// Takes the oldest kept Pack out. Caller owns it.
func (self *ReceiveBuffer) takeSuccessorPackWithLock(headKey receiveSequenceHeadKey, successor *receiveSuccessor) receiveSuccessorPack {
	kept := successor.packs[0]
	successor.packs = slices.Delete(successor.packs, 0, 1)
	kept.budget.Uncount(kept.countedByteCount)
	self.receiveBufferSettings.SuccessorBudget.Release(kept.byteCount)
	peerId := headKey.Source.SourceId
	if remaining := self.receiveSuccessorPeerByteCounts[peerId] - kept.byteCount; 0 < remaining {
		self.receiveSuccessorPeerByteCounts[peerId] = remaining
	} else {
		delete(self.receiveSuccessorPeerByteCounts, peerId)
	}
	return kept
}

func (self *ReceiveBuffer) dropSuccessorPacksWithLock(headKey receiveSequenceHeadKey, successor *receiveSuccessor) {
	for 0 < len(successor.packs) {
		kept := self.takeSuccessorPackWithLock(headKey, successor)
		self.client.recordReceivePackHandoffDrop(kept.receivePack.MessageByteCount)
		kept.receivePack.messagePoolReturn()
	}
}

// Opens the sequence that follows on the lane with the Packs kept for it. An
// ended worker calls it, after it has delivered what it held and recorded its
// contracts, and before it is done, so that closing the buffer joins it.
func (self *ReceiveBuffer) handOverToSuccessor(headKey receiveSequenceHeadKey) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	successor := self.receiveSuccessors[headKey]
	if successor == nil || successor.handingOver {
		return
	}
	successor.handingOver = true
	self.handingOverCount += 1
	for 0 < len(successor.packs) {
		kept := self.takeSuccessorPackWithLock(headKey, successor)
		self.mutex.Unlock()
		if !self.admitSuccessorPack(kept) {
			self.client.recordReceivePackHandoffDrop(kept.receivePack.MessageByteCount)
			kept.receivePack.messagePoolReturn()
		}
		self.mutex.Lock()
	}
	self.handingOverCount -= 1
	delete(self.receiveSuccessors, headKey)
}

// Hands a kept Pack to its sequence as an arriving one, and reports whether it
// was taken. Not on the shared receive loop, so it may wait.
func (self *ReceiveBuffer) admitSuccessorPack(kept receiveSuccessorPack) bool {
	if kept.receivePack.receiveMemoryOwned {
		if !kept.budget.TryReserve(kept.byteCount) {
			return false
		}
		kept.receivePack.decodedOwner.receiveItem.memoryBudget = kept.budget
	}
	success, err := self.Pack(kept.receivePack, self.receiveBufferSettings.WriteTimeout)
	return success && err == nil
}

func (self *ReceiveBuffer) ReceiveQueueSizeAndMessageTypes(source TransferPath, sequenceId Id) (int, ByteCount, []protocol.MessageType) {
	self.mutex.Lock()
	sequences := make([]*ReceiveSequence, 0, 1)
	for id, sequence := range self.receiveSequences {
		if id.Source == source && id.SequenceId == sequenceId {
			sequences = append(sequences, sequence)
		}
	}
	self.mutex.Unlock()

	var count int
	var byteSize ByteCount
	var messageTypes []protocol.MessageType
	for _, sequence := range sequences {
		sequenceCount, sequenceByteSize, sequenceMessageTypes :=
			sequence.ReceiveQueueSizeAndMessageTypes()
		count += sequenceCount
		byteSize += sequenceByteSize
		messageTypes = append(messageTypes, sequenceMessageTypes...)
	}
	return count, byteSize, messageTypes
}

func (self *ReceiveBuffer) ReceiveQueues(sourceId Id) []SequenceQueueStats {
	sequences := []*ReceiveSequence{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		for id, sequence := range self.receiveSequences {
			if id.Source.SourceId == sourceId {
				sequences = append(sequences, sequence)
			}
		}
	}()

	queues := make([]SequenceQueueStats, 0, len(sequences))
	for _, sequence := range sequences {
		itemCount, byteCount, messageTypes := sequence.ReceiveQueueSizeAndMessageTypes()
		queues = append(queues, SequenceQueueStats{
			SequenceId:        sequence.sequenceId,
			CompanionContract: sequence.transferKey.CompanionContract,
			ForceStream:       sequence.transferKey.ForceStream,
			LogicalLane:       sequence.transferKey.LogicalLane,
			ItemCount:         itemCount,
			ByteCount:         byteCount,
			MessageTypes:      messageTypes,
		})
	}
	return queues
}

// Cancels and joins every inbound Transfer sequence authenticated as one
// source. This prevents already-queued Packs from recreating provider work
// after the source gate has accepted a terminal verdict. Each exit
// checkpoints its current contract, which the source may resume.
func (self *ReceiveBuffer) cancelSourceAndWait(sourceId Id) {
	self.endSourceAndWait(sourceId, false)
}

// Like cancelSourceAndWait, for a source removed through the api
// (CloseSequences). The source has finished with every contract, so each
// exit reports a final for its current contract rather than a checkpoint.
func (self *ReceiveBuffer) closeSourceAndWait(sourceId Id) {
	self.endSourceAndWait(sourceId, true)
}

// Ends and joins every inbound sequence from one source. closeContracts
// selects a final rather than a checkpoint for each current contract.
func (self *ReceiveBuffer) endSourceAndWait(sourceId Id, closeContracts bool) {
	sequences := map[*ReceiveSequence]bool{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		for id, sequence := range self.receiveSequences {
			if id.Source.SourceId == sourceId {
				sequences[sequence] = true
			}
		}
		for headKey, successor := range self.receiveSuccessors {
			if headKey.Source.SourceId == sourceId {
				self.dropSuccessorPacksWithLock(headKey, successor)
			}
		}
	}()

	for sequence := range sequences {
		if closeContracts {
			sequence.closeContractsAndCancel()
		} else {
			sequence.Cancel()
		}
	}
	for sequence := range sequences {
		<-sequence.done
	}
}

func (self *ReceiveBuffer) Close() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.closed = true
	// cancel all open sequences
	// the control of the sequence will close it
	for _, receiveSequence := range self.receiveSequences {
		receiveSequence.Cancel()
	}
}

func (self *ReceiveBuffer) Cancel() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.closed = true
	// cancel all open sequences
	for _, receiveSequence := range self.receiveSequences {
		receiveSequence.Cancel()
	}
}

// closeAndWait closes receive-sequence admission and joins every admitted
// worker after its Run cleanup and queued ReceivePack drain are complete.
func (self *ReceiveBuffer) closeAndWait(ctx context.Context) error {
	self.Close()

	self.mutex.Lock()
	sequences := make([]*ReceiveSequence, 0, len(self.activeReceiveSequences))
	for receiveSequence := range self.activeReceiveSequences {
		sequences = append(sequences, receiveSequence)
	}
	self.mutex.Unlock()

	for _, receiveSequence := range sequences {
		if self.beforeCloseWaitForTest != nil {
			self.beforeCloseWaitForTest(receiveSequence.id())
		}
		if err := waitForLifecycleDone(ctx, receiveSequence.done, "receive sequence"); err != nil {
			return err
		}
	}
	return nil
}

func (self *ReceiveBuffer) Flush() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// cancel all open sequences
	for _, receiveSequence := range self.receiveSequences {
		// if !receiveSequenceId.Source.IsControlSource() {
		receiveSequence.Cancel()
		// }
	}
}

// Pending eviction evidence is bounded separately from its wire chunks. A
// uint64 sequence number can occupy ten bytes; 4096 notices cannot fit the
// minimum 8 KiB carrier. Overflow beyond the pending bound remains counted.
const evictionNoticeMaxCount = 4096
const evictionNoticeAckMaxCount = 512

// Each response contains at most 32 individually framed acknowledgements.
// Reserve 320 bytes per entry for all fixed fields, legacy framing and the
// encrypted outer frame, plus ten bytes per eviction on its first entry.
// Tests exercise maximal varints and both codecs against this reservation.
const ackResponseMaxCount = 32
const ackResponseEntryMaxByteCount = 320
const ackResponseMaxByteCount = 8 * 1024

type ReceiveSequence struct {
	// Only the receive worker touches these. It owns exactly one dequeued
	// input until it publishes an item to the hold or delivery batch.
	workerPack *ReceivePack
	workerItem *receiveItem
	// Logged once, by the receive worker (receiveImmediateInOrder).
	immediateInOrderLogged bool

	ctx    context.Context
	cancel context.CancelFunc
	// done closes after the owning ReceiveBuffer has removed the worker and
	// drained every queued ReceivePack. exit retains its older Run-only meaning.
	done chan struct{}

	client *Client
	log    Logger

	source     TransferPath
	sequenceId Id
	// Sequence numbers the hold removed after acknowledging them, drained onto
	// the next acknowledgement. Written by the pack worker and read by the ack
	// writer, so it takes its own leaf lock.
	evictedMutex           sync.Mutex
	evictedSequenceNumbers []uint64
	// The messages refused or let go of that are still missing
	// (transfer_receive_refused.go); nil without any. The root budget's
	// refusedMessages.stateLock guards it and refusedClosed.
	refused       atomic.Pointer[refusedMessages]
	refusedClosed bool
	// the largest message the hold has taken, the conservative estimate of
	// what a missing item below the boundary would cost
	maxHeldByteCount ByteCount
	// the largest retained charge the hold has taken, the same estimate for
	// the shared budget an exact-admission hold charges
	maxHeldQueueByteCount ByteCount
	// what the committed prefix promised its missing predecessors (see
	// transfer_receive_hold_promise.go)
	holdPromise receiveHoldPromise
	// finds the paid owners by number (see transfer_receive_ingress.go)
	receiveIngress receiveIngress
	// Bounded scalar pressure handoff; the RX root lock guards reservations.
	memoryPressure receiveMemoryPressure
	// The message that memoryPressure keeps room for, and since when the stream
	// stands still behind it. Owned by Run (expireReceiveMemoryPressure).
	pressureMessageId Id
	pressureSince     time.Time
	// Past the last held message that gave way to a missing one, zero with none.
	// The sequence goes on only through those before it (receiveWaitsForWithLock).
	// The RX root lock guards it.
	gaveWayEnd uint64
	// One paid repair copy can restore authority for already-owned originals.
	// The RX root admission lock guards the escrow and eligible-owner count.
	heldHeadRepair receiveHeldHeadRepair
	// reused by commitHeldPrefix so walking the hold in order allocates
	// nothing per arrival
	heldScratch []*receiveItem
	// immutable receiver-visible lane metadata copied into every Peer callback.
	transferKey TransferKey
	// encryptionRole is the local per-peer session role that owns this
	// inbound stream (complement of the sender's role): server for normal
	// peer data (the default), client for the peer's EncryptedControl
	// carrier + server replies.
	encryptionRole sequenceTlsRole
	// encryptionCompanion is the per-peer session identity companion that owns
	// this inbound stream (not complemented); with encryptionRole it selects
	// which session the sequence holds.
	encryptionCompanion bool

	receiveBufferSettings *ReceiveBufferSettings

	openReceiveContracts map[Id]*sequenceContract
	receiveContract      *sequenceContract
	// a contract read from an announcement ahead of its turn, and the
	// announcement's number (transfer_receive_announced_contract.go)
	earlyContractId           Id
	earlyContractNumber       uint64
	forwardingAnswer          atomic.Pointer[streamForwardingAnswer]
	contractWriterAlias       TransferPath
	removeContractWriterAlias func()
	// the owning buffer's index of open contracts by holding sequence; nil
	// for a sequence outside a ReceiveBuffer
	contractHolders *receiveContractHolders

	// closeStateLock guards the platform's close requests (CloseSequences):
	// the client's close worker adds them and Run takes them. A leaf lock.
	closeStateLock sync.Mutex
	// open contracts the other party has finished with
	closeContractIds map[Id]bool
	// whether the exit reports a final rather than a checkpoint for the
	// current contract
	closeCurrentContract bool
	// whether the exit reports finals alone, because the other party is gone
	closeAllContracts bool
	// set once the manager owns every exit report; a later request uses that
	// manager's pending report order to finalize the contract
	closeRequestsTaken bool
	// a coalesced edge that wakes Run for a new close request
	closeNotify chan struct{}

	packMutex         sync.Mutex
	packs             chan *ReceivePack
	protocolPackMutex sync.Mutex
	protocolPacks     chan *ReceivePack
	// H1 may use a larger reliable-carrier burst allowance than H3/unknown
	// without widening every mobile sequence queue. Producers are serialized by
	// packMutex; the worker decrements the atomic count as soon as it dequeues.
	packQueueCount                  atomic.Int64
	packQueueBaseLimit              int64
	packQueueH1Limit                int64
	packQueueH1AdaptiveMaxLimit     int64
	packQueueH1AdaptiveStep         int64
	packQueueH1SaturationThreshold  int
	packQueueH1SaturationWindow     time.Duration
	packQueueH1AdaptiveMaxByteLimit ByteCount
	packQueueH1AdaptiveByteStep     ByteCount
	packQueueH1SaturationStreak     int
	packQueueH1LastSaturationTime   time.Time
	packQueueH1Deepened             bool
	// Producers are serialized by packMutex, while the worker releases bytes
	// after a channel receive. The atomic keeps this byte budget independent of
	// the zero-wait channel admission operation.
	packQueueByteCount     atomic.Int64
	packQueueBaseByteLimit ByteCount
	packQueueH1ByteLimit   ByteCount
	// A coalesced edge wakes a bounded Pack waiter when the sequence worker
	// releases count/byte ownership. Producers are serialized by packMutex.
	packQueueSpace chan struct{}
	// packTimer is serialized by packMutex and reused by finite-timeout Pack
	// calls. An unbuffered receive sequence can briefly miss its consumer on
	// every packet; allocating time.After for each miss creates avoidable GC
	// pressure even when the channel becomes writable immediately afterward.
	packTimer *time.Timer

	receiveQueue       *receiveQueue
	nextSequenceNumber uint64
	// When nextSequenceNumber last moved; zero before the first move. A hole's
	// age counts from no earlier (gapSince). Owned by Run.
	deliveryPointTime time.Time
	// When the delivery point began to stand behind the open hole, as last
	// published to the client (publishReceiveGap); zero with no hole. Owned by
	// Run.
	publishedGapSince time.Time
	// The number of the last message held behind the open gap, zero when no gap
	// is open. Written by the worker, read as messages are admitted
	// (leavesGapFreeRoomWithLock).
	heldTailNumber atomic.Uint64

	idleCondition *IdleCondition

	peerAudit *SequencePeerAudit

	ackWindow *sequenceAckWindow

	exit chan struct{}

	// session is the per-peer TLS session that decrypts this inbound stream,
	// of role `encryptionRole` (the complement of the sender's role).
	// Acquired from the `EncryptionSessionManager` at construction without
	// starting a handshake — a ReceiveSequence follows the peer's handshake,
	// it never initiates one. Holding it keeps the session (and its cipher)
	// alive for the stream's lifetime; released when the sequence terminates.
	// Nil when encryption is disabled or this is control-plane traffic.
	session *peerEncryptionSession

	// rejectRetransmits is set when this sequence presents a malformed,
	// unverifiable, or otherwise unusable contract. The owning ReceiveBuffer
	// reads it after Run returns and tombstones the deterministic failure.
	rejectRetransmits bool

	// deliverItems/deliverFrames buffer consecutive in-order head items so
	// their app frames dispatch in ONE receive callback per drain burst
	// instead of one per pack (see receiveHead / flushDeliver). Batch depth
	// follows ready input: a drained mailbox flushes immediately, while frame,
	// item and processed-Pack bounds also flush a continuously ready stream.
	// Duplicates cannot postpone a buffered callback by adding no frames.
	// Flush sends the delivered items' ACKs and returns their pool buffers.
	deliverItems  []*receiveItem
	deliverFrames []*protocol.Frame
	deliverPeer   Peer
	// Lazily allocated after reliable ahead-of-gap delivery. This tiny
	// token does not keep the ReceiveSequence or packet owner alive.
	reliableReceiveToken *byte
	// Owned by the receive worker. Once a batch is refused, cleanup must
	// discard later controls too: their cumulative ACK would cover the gap.
	keyHistoryDeliveryRefused bool
	deliveryQueue             *receiveDeliveryQueue
	immediateDeliveryQueue    *receiveDeliveryQueue
	immediateHistory          *receiveImmediateHistory
	immediateDeliveryHistory  atomic.Pointer[receiveImmediateHistory]
}

// id reconstructs the immutable receive-buffer lookup identity used by test
// lifecycle barriers and close diagnostics.
func (self *ReceiveSequence) id() receiveSequenceId {
	return receiveSequenceId{
		Source:              self.source,
		SequenceId:          self.sequenceId,
		EncryptionRole:      self.encryptionRole,
		EncryptionCompanion: self.encryptionCompanion,
		LogicalLane:         self.transferKey.LogicalLane,
	}
}

// Separate bounds cover application frames, empty/filtered owners and input
// turns that contribute no new callback frames. Contiguous DATA keeps the same
// 64-frame callback; duplicate ingress cannot make its dispatch wait for quiet.
const (
	receiveDeliverBatchMaxFrames    = 64
	receiveDeliverBatchMaxItems     = 64
	receiveDeliverBatchMaxPackTurns = 64
)

func NewReceiveSequence(
	ctx context.Context,
	client *Client,
	source TransferPath,
	sequenceId Id,
	encryptionRole sequenceTlsRole,
	encryptionCompanion bool,
	receiveBufferSettings *ReceiveBufferSettings) *ReceiveSequence {
	return newReceiveSequence(
		ctx,
		client,
		source.LocalMask(),
		sequenceId,
		TransferKey{
			EncryptionRole:      encryptionRole.toProtobuf(),
			EncryptionCompanion: encryptionCompanion,
		},
		receiveBufferSettings,
	)
}

// Constructs a worker from the exact ReceiveBuffer head discriminator so its
// callback metadata cannot drift from the lane used for supersession.
func newReceiveSequence(
	ctx context.Context,
	client *Client,
	source TransferPath,
	sequenceId Id,
	transferKey TransferKey,
	receiveBufferSettings *ReceiveBufferSettings,
) *ReceiveSequence {
	return newReceiveSequenceWithLogicalLaneBudget(
		ctx,
		client,
		source,
		sequenceId,
		transferKey,
		receiveBufferSettings,
		nil,
	)
}

func newReceiveSequenceWithLogicalLaneBudget(
	ctx context.Context,
	client *Client,
	source TransferPath,
	sequenceId Id,
	transferKey TransferKey,
	receiveBufferSettings *ReceiveBufferSettings,
	logicalLaneReceiveBudget *TransferMemoryBudget,
) *ReceiveSequence {
	cancelCtx, cancel := context.WithCancel(ctx)
	encryptionRole, ok := sequenceTlsRoleFromProtobuf(transferKey.EncryptionRole)
	if !ok {
		encryptionRole = sequenceTlsRoleServer
		transferKey.EncryptionRole = encryptionRole.toProtobuf()
	}
	sequenceBufferSize := logicalLaneSequenceBufferSize(
		receiveBufferSettings.SequenceBufferSize,
		transferKey.LogicalLane,
	)
	h1SequenceBufferSize := receiveBufferSettings.H1SequenceBufferSize
	if h1SequenceBufferSize <= 0 {
		h1SequenceBufferSize = receiveBufferSettings.SequenceBufferSize
	}
	h1SequenceBufferSize = logicalLaneSequenceBufferSize(
		h1SequenceBufferSize,
		transferKey.LogicalLane,
	)
	h1SequenceBufferAdaptiveMaxSize := h1SequenceBufferSize
	h1SequenceBufferAdaptiveStepSize := 0
	h1SequenceBufferAdaptiveSaturationThreshold := 0
	h1SequenceBufferAdaptiveSaturationWindow := time.Duration(0)
	if h1SequenceBufferSize > 0 &&
		receiveBufferSettings.H1SequenceBufferAdaptiveMaxSize > 0 &&
		receiveBufferSettings.H1SequenceBufferAdaptiveStepSize > 0 &&
		receiveBufferSettings.H1SequenceBufferAdaptiveSaturationThreshold > 0 &&
		receiveBufferSettings.H1SequenceBufferAdaptiveSaturationWindow > 0 {
		configuredMax := logicalLaneSequenceBufferSize(
			receiveBufferSettings.H1SequenceBufferAdaptiveMaxSize,
			transferKey.LogicalLane,
		)
		if h1SequenceBufferSize < configuredMax {
			h1SequenceBufferAdaptiveMaxSize = configuredMax
			h1SequenceBufferAdaptiveStepSize = logicalLaneSequenceBufferSize(
				receiveBufferSettings.H1SequenceBufferAdaptiveStepSize,
				transferKey.LogicalLane,
			)
			h1SequenceBufferAdaptiveSaturationThreshold =
				receiveBufferSettings.H1SequenceBufferAdaptiveSaturationThreshold
			h1SequenceBufferAdaptiveSaturationWindow =
				receiveBufferSettings.H1SequenceBufferAdaptiveSaturationWindow
		}
	}
	h1SequenceBufferByteCount := receiveBufferSettings.H1SequenceBufferByteCount
	if h1SequenceBufferByteCount <= 0 {
		h1SequenceBufferByteCount = receiveBufferSettings.SequenceBufferByteCount
	}
	h1SequenceBufferAdaptiveMaxByteCount := h1SequenceBufferByteCount
	h1SequenceBufferAdaptiveStepByteCount := ByteCount(0)
	if h1SequenceBufferAdaptiveMaxSize > h1SequenceBufferSize &&
		receiveBufferSettings.H1SequenceBufferAdaptiveMaxByteCount > h1SequenceBufferByteCount &&
		receiveBufferSettings.H1SequenceBufferAdaptiveStepByteCount > 0 {
		h1SequenceBufferAdaptiveMaxByteCount =
			receiveBufferSettings.H1SequenceBufferAdaptiveMaxByteCount
		h1SequenceBufferAdaptiveStepByteCount =
			receiveBufferSettings.H1SequenceBufferAdaptiveStepByteCount
	}
	channelBufferSize := max(sequenceBufferSize, h1SequenceBufferAdaptiveMaxSize)
	receiveQueueBudget := receiveBufferSettings.ReceiveQueueBudget
	receiveQueueMinByteCount := receiveBufferSettings.ReceiveQueueMinByteCount
	if transferKey.LogicalLane != 0 {
		receiveQueueMinByteCount = 0
		if receiveQueueBudget == nil {
			receiveQueueBudget = logicalLaneReceiveBudget
		}
	}
	if receiveQueueBudget != nil && receiveQueueBudget.Parent() != nil && !receiveBufferSettings.ReceiveQueueRetainedByteAccounting {
		copy := *receiveBufferSettings
		copy.ReceiveQueueRetainedByteAccounting = true
		receiveBufferSettings = &copy
	}
	source = source.LocalMask()
	seq := &ReceiveSequence{
		ctx:                             cancelCtx,
		cancel:                          cancel,
		done:                            make(chan struct{}),
		client:                          client,
		log:                             client.log,
		source:                          source,
		sequenceId:                      sequenceId,
		transferKey:                     transferKey,
		encryptionRole:                  encryptionRole,
		encryptionCompanion:             transferKey.EncryptionCompanion,
		receiveBufferSettings:           receiveBufferSettings,
		openReceiveContracts:            map[Id]*sequenceContract{},
		receiveContract:                 nil,
		closeNotify:                     make(chan struct{}, 1),
		packs:                           make(chan *ReceivePack, channelBufferSize),
		protocolPacks:                   make(chan *ReceivePack, channelBufferSize),
		packQueueBaseLimit:              int64(sequenceBufferSize),
		packQueueH1Limit:                int64(h1SequenceBufferSize),
		packQueueH1AdaptiveMaxLimit:     int64(h1SequenceBufferAdaptiveMaxSize),
		packQueueH1AdaptiveStep:         int64(h1SequenceBufferAdaptiveStepSize),
		packQueueH1SaturationThreshold:  h1SequenceBufferAdaptiveSaturationThreshold,
		packQueueH1SaturationWindow:     h1SequenceBufferAdaptiveSaturationWindow,
		packQueueH1AdaptiveMaxByteLimit: h1SequenceBufferAdaptiveMaxByteCount,
		packQueueH1AdaptiveByteStep:     h1SequenceBufferAdaptiveStepByteCount,
		packQueueBaseByteLimit:          receiveBufferSettings.SequenceBufferByteCount,
		packQueueH1ByteLimit:            h1SequenceBufferByteCount,
		packQueueSpace:                  make(chan struct{}, 1),
		receiveQueue:                    newReceiveQueue(receiveQueueBudget, receiveQueueMinByteCount),
		nextSequenceNumber:              0,
		idleCondition:                   NewIdleCondition(),
		ackWindow:                       newSequenceAckWindowWithGapWake(receiveBufferSettings.AckGapWakeSelectiveCount),
		exit:                            make(chan struct{}),
	}
	seq.ackWindow.memoryBudget = receiveQueueBudget
	if receiveBufferSettings.ReceiveQueueRetainedByteAccounting {
		seq.receiveQueue.setLifetimeBudget()
	}
	if afterUpdate := receiveBufferSettings.afterAckWindowUpdateForTest; afterUpdate != nil {
		id := seq.id()
		seq.ackWindow.afterUpdateForTest = func() { afterUpdate(id) }
	}
	// Never encrypt control-plane traffic. A ReceiveSequence's data source is
	// the peer (source.SourceId) and its destination is always this client
	// (client.ClientId()); when `ReceiveNoSession` holds for either endpoint,
	// no session is acquired and inbound traffic is taken in plaintext.
	if client != nil && client.encryptionSessionManager != nil &&
		!client.encryptionSessionManager.ReceiveNoSession(source.SourceId) {
		seq.session = client.encryptionSessionManager.Acquire(
			source.SourceId,
			encryptionRole,
			transferKey.EncryptionCompanion,
		)
		if seq.session == nil && client.encryptionSessionManager.settings.Mode != EncryptionModeOff {
			seq.cancel()
		}
	}
	return seq
}

func (self *ReceiveSequence) ReceiveQueueSizeAndMessageTypes() (int, ByteCount, []protocol.MessageType) {
	unpackMessageTypes := func(item *receiveItem) any {
		var messageTypes []protocol.MessageType
		var transferFrame protocol.TransferFrame
		err := proto.Unmarshal(item.transferFrameBytes, &transferFrame)
		if err == nil && transferFrame.Pack != nil {
			for _, frame := range transferFrame.Pack.Frames {
				messageTypes = append(messageTypes, frame.MessageType)
			}
			if len(messageTypes) == 0 && transferFrame.Pack.ContractFrame != nil {
				messageTypes = append(messageTypes, transferFrame.Pack.ContractFrame.MessageType)
			}
		}
		return messageTypes
	}
	count, byteSize, summary := self.receiveQueue.QueueSizeAndSummary(unpackMessageTypes)
	var messageTypes []protocol.MessageType
	for _, summaryMessageTypes := range summary {
		messageTypes = append(messageTypes, summaryMessageTypes.([]protocol.MessageType)...)
	}
	return count, byteSize, messageTypes
}

// tryDeepenH1PackQueue grants one bounded count and/or logical-byte step only
// after distinct Pack calls repeatedly observe a full H1 queue without a
// substantial drain. It does not reserve message memory: the resulting
// per-flow limits and exact shared Pack budget still decide the subsequent
// admission.
func (self *ReceiveSequence) tryDeepenH1PackQueue(
	currentCount int64,
	currentByteCount ByteCount,
	byteCount ByteCount,
	budgetByteCount ByteCount,
	physicalBytePermission bool,
	saturationRecorded *bool,
	quotaStops ...*TransferMemoryBudget,
) bool {
	if *saturationRecorded {
		return false
	}
	*saturationRecorded = true
	self.client.receivePackHandoffSaturationCount.Add(1)

	threshold := self.packQueueH1SaturationThreshold
	if threshold <= 0 ||
		(self.packQueueH1AdaptiveMaxLimit <= self.packQueueH1Limit &&
			self.packQueueH1AdaptiveMaxByteLimit <= self.packQueueH1ByteLimit) {
		return false
	}
	now := time.Now()
	if nowForTest := self.receiveBufferSettings.h1SaturationNowForTest; nowForTest != nil {
		now = nowForTest()
	}
	if elapsed := now.Sub(self.packQueueH1LastSaturationTime); self.packQueueH1LastSaturationTime.IsZero() ||
		elapsed < 0 || self.packQueueH1SaturationWindow < elapsed {
		self.packQueueH1SaturationStreak = 0
	}
	self.packQueueH1LastSaturationTime = now
	if self.packQueueH1SaturationStreak < threshold {
		self.packQueueH1SaturationStreak++
	}
	if self.packQueueH1SaturationStreak < threshold {
		return false
	}

	previousLimit := self.packQueueH1Limit
	nextLimit := min(
		self.packQueueH1AdaptiveMaxLimit,
		previousLimit+self.packQueueH1AdaptiveStep,
	)
	previousByteLimit := self.packQueueH1ByteLimit
	nextByteLimit := previousByteLimit
	if 0 < self.packQueueH1AdaptiveByteStep &&
		previousByteLimit < self.packQueueH1AdaptiveMaxByteLimit {
		nextByteLimit = min(
			self.packQueueH1AdaptiveMaxByteLimit,
			previousByteLimit+self.packQueueH1AdaptiveByteStep,
		)
	}
	if nextLimit <= previousLimit && nextByteLimit <= previousByteLimit {
		return false
	}
	// Earning a limit allocates no Pack ownership, but require the next step to
	// admit the packet that demonstrated saturation. This avoids recording a
	// useless count increase when a fixed logical byte cap is the real bound.
	if 0 < nextLimit && nextLimit <= currentCount {
		return false
	}
	// Count growth shares Pack's exact already-paid H1 byte permission.
	// Its finite count ceiling and shared quota admission still apply.
	if !physicalBytePermission && 0 < nextByteLimit && currentByteCount != 0 &&
		(currentByteCount > nextByteLimit || nextByteLimit-currentByteCount < byteCount) {
		return false
	}
	if budget := self.receiveBufferSettings.PackQueueBudget; budget != nil {
		available := budget.Available()
		if len(quotaStops) != 0 && quotaStops[0] != nil {
			available = budget.receiveQuotaAvailable(quotaStops[0])
		}
		if available < budgetByteCount {
			return false
		}
	}
	self.packQueueH1Limit = nextLimit
	self.packQueueH1ByteLimit = nextByteLimit
	self.packQueueH1SaturationStreak = 0
	self.client.receivePackHandoffDepthGrowCount.Add(1)
	if !self.packQueueH1Deepened {
		self.packQueueH1Deepened = true
		self.client.receivePackHandoffDeepenedFlowCount.Add(1)
	}
	updateAtomicMaximum(
		&self.client.receivePackHandoffAdaptiveMaxDepth,
		uint64(nextLimit),
	)
	updateAtomicMaximum(
		&self.client.receivePackHandoffAdaptiveMaxByteCount,
		uint64(nextByteLimit),
	)
	return true
}

// success, error
// Dedicated callers may serialize and wait for capacity. A zero-time caller
// also refuses a busy admission owner before binding or charging its Pack; the
// shared Client pump must not wait behind an independent explicit-wait caller.
func (self *ReceiveSequence) Pack(receivePack *ReceivePack, timeout time.Duration) (bool, error) {
	if protocolOnlyReceivePack(receivePack) {
		return self.packProtocol(receivePack, timeout)
	}
	if timeout == 0 {
		if !self.packMutex.TryLock() {
			select {
			case <-receivePack.carrierDone():
				return false, errors.New("receive carrier closed")
			case <-self.ctx.Done():
				return false, errors.New("Done.")
			default:
				return false, nil
			}
		}
	} else {
		self.packMutex.Lock()
	}
	defer self.packMutex.Unlock()

	select {
	case <-receivePack.carrierDone():
		return false, errors.New("receive carrier closed")
	case <-self.ctx.Done():
		return false, errors.New("Done.")
	default:
	}

	if !self.idleCondition.UpdateOpen() {
		return false, errors.New("Done.")
	}
	defer self.idleCondition.UpdateClose()

	if !self.bindReceiveMemoryOwner(receivePack) {
		return false, nil
	}
	h1SaturationRecorded := false
	packQueueBudget := self.receiveBufferSettings.PackQueueBudget
	byteCount := max(ByteCount(len(receivePack.TransferFrameBytes)), receivePack.sequenceQueueByteCount)
	if byteCount <= 0 {
		byteCount = max(1, receivePack.MessageByteCount)
	}
	budgetByteCount := byteCount
	var quotaStop *TransferMemoryBudget
	var physicalBytePermission bool
	if receivePack.receiveMemoryOwned {
		owner := &receivePack.decodedOwner.receiveItem
		if owner.memoryBudget == nil || owner.QueueByteCount() < ByteCount(len(receivePack.TransferFrameBytes)) {
			panic("handoff lacks its physical backing")
		}
		quotaStop = receiveMemoryQuotaStop(packQueueBudget, owner.memoryBudget)
		// H1's canonical owner already paid these bytes. Keep count/channel
		// and shared quota admission; other carriers retain their byte limit.
		physicalBytePermission = receivePack.TransportType == TransportTypeH1 && quotaStop != nil &&
			receivePack == &receivePack.decodedOwner.receivePack &&
			receivePack.Pack == &receivePack.decodedOwner.pack &&
			byteCount <= owner.QueueByteCount()
	}
	if packQueueBudget != nil &&
		self.receiveBufferSettings.PackQueueRetainedByteAccounting {
		budgetByteCount = receivePack.receiveQueueByteCount()
	}
	// The Pack budget is shared by every sequence using these settings, and a
	// device shares it across all its clients, whose one receive loop each
	// waits here. A Pack that may wait and holds its count and byte slots
	// waits in line for its budget bytes, keeping the slots, and whatever
	// frees budget bytes reserves them for the oldest waiting Pack before any
	// receive loop runs. Waking every waiting loop let the oldest woken loop
	// reserve first, come straight back with its next Pack and wait again
	// ahead of the loops it beat, so one client took every freed byte.
	var budgetWaiter *transferMemoryReserveWaiter
	var budgetWaitCount int64
	var budgetWaitQueueByteCount ByteCount
	admit := func(count int64, queueByteCount ByteCount) {
		receivePack.sequenceQueueByteCount = byteCount
		receivePack.sequenceQueueReserved = true
		if packQueueBudget != nil {
			receivePack.sequenceQueueBudgetByteCount = budgetByteCount
			receivePack.sequenceQueueBudget = packQueueBudget
			receivePack.sequenceQueueQuota = quotaStop != nil
		}
		updateAtomicMaximum(&self.client.receivePackHandoffMaxCount, uint64(count))
		updateAtomicMaximum(
			&self.client.receivePackHandoffMaxByteCount,
			uint64(queueByteCount),
		)
	}
	unreserve := func() {
		if remaining := self.packQueueByteCount.Add(-byteCount); remaining < 0 {
			panic("negative receive sequence handoff byte count")
		}
		if remaining := self.packQueueCount.Add(-1); remaining < 0 {
			panic("negative receive sequence handoff count")
		}
	}
	reserve := func(wait bool) bool {
		countLimit := self.packQueueBaseLimit
		if receivePack.TransportType == TransportTypeH1 {
			countLimit = self.packQueueH1Limit
		}
		var count int64
		for {
			current := self.packQueueCount.Load()
			// A nonpositive count retains the legacy unbuffered/synchronous
			// behavior: channel readiness, rather than this reservation, decides.
			if 0 < countLimit && countLimit <= current {
				if receivePack.TransportType == TransportTypeH1 &&
					self.tryDeepenH1PackQueue(
						current,
						self.packQueueByteCount.Load(),
						byteCount,
						budgetByteCount,
						physicalBytePermission,
						&h1SaturationRecorded,
						quotaStop,
					) {
					countLimit = self.packQueueH1Limit
					continue
				}
				if timeout == 0 && receivePack.TransportType == TransportTypeH1 {
					self.client.h1PackCountLimitRefusalCount.Add(1)
				}
				return false
			}
			if self.packQueueCount.CompareAndSwap(current, current+1) {
				count = current + 1
				break
			}
		}
		byteLimit := self.packQueueBaseByteLimit
		if receivePack.TransportType == TransportTypeH1 {
			byteLimit = self.packQueueH1ByteLimit
		}
		for {
			current := self.packQueueByteCount.Load()
			// One oversized message may enter an empty queue so a configured
			// byte limit cannot deadlock progress.
			if !physicalBytePermission && 0 < byteLimit && current != 0 && byteLimit-current < byteCount {
				if receivePack.TransportType == TransportTypeH1 &&
					self.tryDeepenH1PackQueue(
						self.packQueueCount.Load(),
						current,
						byteCount,
						budgetByteCount,
						physicalBytePermission,
						&h1SaturationRecorded,
						quotaStop,
					) {
					byteLimit = self.packQueueH1ByteLimit
					continue
				}
				self.packQueueCount.Add(-1)
				if timeout == 0 && receivePack.TransportType == TransportTypeH1 {
					self.client.h1PackLocalByteLimitRefusalCount.Add(1)
				}
				return false
			}
			if self.packQueueByteCount.CompareAndSwap(current, current+byteCount) {
				if packQueueBudget != nil {
					reserved := false
					if quotaStop != nil {
						reserved, budgetWaiter = packQueueBudget.reserveReceiveQuota(budgetByteCount, quotaStop, wait)
					} else if wait {
						reserved, budgetWaiter = packQueueBudget.tryReserveOrQueue(budgetByteCount)
					} else {
						reserved = packQueueBudget.TryReserve(budgetByteCount)
					}
					if budgetWaiter != nil {
						budgetWaitCount, budgetWaitQueueByteCount = count, current+byteCount
						return false
					}
					if !reserved {
						unreserve()
						return false
					}
				}
				admit(count, current+byteCount)
				return true
			}
		}
	}
	abandonBudgetWait := func() {
		if budgetWaiter != nil {
			budgetWaiter.abandon()
			budgetWaiter = nil
			unreserve()
		}
	}
	release := func() {
		self.releasePackQueue(receivePack)
	}

	// Fast path without arming a timer. A failed reservation and a full channel
	// are both ordinary nonblocking loss when the caller selected timeout zero.
	// It holds no place in line: no waiting Pack fits the free budget bytes.
	if reserve(false) {
		select {
		case self.packs <- receivePack:
			return true, nil
		default:
			release()
		}
	}
	if timeout == 0 {
		self.noteRefusedAtQueue(receivePack)
		return false, nil
	}

	self.client.receivePackHandoffWaitCount.Add(1)
	var timeoutChan <-chan time.Time
	if 0 < timeout {
		timeoutChan = resetOrCreateCensusTimer(&self.packTimer, timeout, TimerCensusSiteReceiveHandoffTimer)
	}
	stopTimer := func() {
		if self.packTimer != nil {
			self.packTimer.Stop()
		}
	}

	// H1's carrier is already reliable. Wait for a coalesced release edge and
	// retry the count/byte reservation until the one total timeout expires,
	// then reserve while waiting for the channel send. This turns a short
	// scheduler mismatch into transport backpressure rather than a synthetic
	// Transfer loss/retransmission cycle. Once the slots are held, only the
	// budget grant can admit the Pack.
	for admitted := false; !admitted; {
		if budgetWaiter == nil && reserve(true) {
			break
		}
		packQueueSpace := self.packQueueSpace
		var budgetReady <-chan struct{}
		if budgetWaiter != nil {
			packQueueSpace, budgetReady = nil, budgetWaiter.ready
		}
		select {
		case <-receivePack.carrierDone():
			stopTimer()
			abandonBudgetWait()
			return false, errors.New("receive carrier closed")
		case <-self.ctx.Done():
			stopTimer()
			abandonBudgetWait()
			return false, errors.New("Done.")
		case <-packQueueSpace:
		case <-budgetReady:
			budgetWaiter = nil
			admit(budgetWaitCount, budgetWaitQueueByteCount)
			admitted = true
		case <-timeoutChan:
			abandonBudgetWait()
			return false, nil
		}
	}
	select {
	case <-receivePack.carrierDone():
		stopTimer()
		release()
		return false, errors.New("receive carrier closed")
	case <-self.ctx.Done():
		stopTimer()
		release()
		return false, errors.New("Done.")
	case self.packs <- receivePack:
		stopTimer()
		self.client.receivePackHandoffWaitSuccess.Add(1)
		return true, nil
	case <-timeoutChan:
		release()
		return false, nil
	}
}

// Releases bytes as soon as the sequence worker owns a dequeued Pack. Later
// receiveQueue ownership has its own budget and must not be double-counted as
// handoff-channel retention.
func (self *ReceiveSequence) releasePackQueue(receivePack *ReceivePack) {
	if receivePack == nil || !receivePack.sequenceQueueReserved {
		return
	}
	receivePack.sequenceQueueReserved = false
	byteCount := receivePack.sequenceQueueByteCount
	receivePack.sequenceQueueByteCount = 0
	budget := receivePack.sequenceQueueBudget
	receivePack.sequenceQueueBudget = nil
	if budget != nil {
		budgetByteCount := receivePack.sequenceQueueBudgetByteCount
		receivePack.sequenceQueueBudgetByteCount = 0
		if receivePack.sequenceQueueQuota {
			receivePack.sequenceQueueQuota = false
			stop := receiveMemoryQuotaStop(budget, receivePack.decodedOwner.receiveItem.memoryBudget)
			if stop == nil {
				panic("physical backing vanished before handoff release")
			}
			budget.releaseReceiveQuota(budgetByteCount, stop)
		} else {
			budget.Release(budgetByteCount)
		}
	}
	if remaining := self.packQueueByteCount.Add(-byteCount); remaining < 0 {
		panic("negative receive sequence handoff byte count")
	}
	if remaining := self.packQueueCount.Add(-1); remaining < 0 {
		panic("negative receive sequence handoff count")
	}
	select {
	case self.packQueueSpace <- struct{}{}:
	default:
	}
}

func (self *ReceiveSequence) Run() {
	ackWorkerDone := make(chan struct{})
	ackWorkerStop := make(chan struct{})
	ackWorkerStarted := false
	// Sequence cancellation stops Pack processing, but cleanup still has to
	// flush delivered items into the ACK window before it explicitly stops the
	// ACK worker. A sibling context keeps ordinary ACK writes alive until that
	// final drain begins; cleanup then cancels route waits before joining them.
	ackWriteCtx, cancelAckWrites := context.WithCancel(context.WithoutCancel(self.ctx))
	defer cancelAckWrites()
	defer func() {
		if r := recover(); r != nil {
			self.log.Errorf("[r]%s<-%s s(%s) abnormal exit =  %s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, r)
			panic(r)
		}
	}()
	defer func() {
		// an ended sequence holds no hole open for its owner
		self.publishReceiveGap(time.Time{})
		// deliver-then-die: an exit path (error, idle, cancel) must not strand
		// buffered head items — deliver their frames, send their acks, and
		// return their pool buffers
		var deliverPanic any
		func() {
			defer func() {
				deliverPanic = recover()
			}()
			self.flushDeliver()
		}()
		if self.deliveryQueue != nil {
			self.deliveryQueue.cancel()
		}
		if self.immediateDeliveryQueue != nil {
			self.immediateDeliveryQueue.cancel()
		}
		// The hold is discarded below. Withdraw what it acknowledged first, so
		// the stopping ACK worker carries the notices to the sender.
		self.withdrawHeldCommitments()
		// The ACK worker owns its route writer. Its stop path snapshots the final
		// ACK window before closing. Cancel route waits before joining: Write
		// still tries every immediately writable route before consulting the
		// context, preserving final ACK delivery without letting a backpressured
		// or absent route deadlock teardown (including an infinite WriteTimeout).
		if ackWorkerStarted {
			if self.receiveBufferSettings.beforeAckWorkerStopForTest != nil {
				self.receiveBufferSettings.beforeAckWorkerStopForTest(self.id())
			}
			close(ackWorkerStop)
			cancelAckWrites()
			if self.receiveBufferSettings.afterAckWritesCanceledForTest != nil {
				self.receiveBufferSettings.afterAckWritesCanceledForTest(self.id())
			}
			<-ackWorkerDone
		}
		self.closeContractWriterAlias()
		self.cancel()

		// close previous contracts and checkpoint the current contract,
		// or close it too when the other party has finished with it
		closeCurrentContract := self.takeCloseRequests()
		for _, receiveContract := range self.openReceiveContracts {
			if self.receiveContract != receiveContract {
				if self.exitAnnouncedContract(receiveContract) {
					continue
				}
				if receiveContract.unackedByteCount != 0 {
					self.log.Infof("[r]%s<-%s s(%s) close contract with unacked =  %d\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, receiveContract.unackedByteCount)
				}
				self.client.ContractManager().CloseContract(
					receiveContract.contractId,
					receiveContract.ackedByteCount,
					receiveContract.unackedByteCount,
				)
			}
		}
		if self.receiveContract != nil && closeCurrentContract {
			// the platform reported that the other party has finished with
			// this contract (CloseSequences), so no sender resumes it
			if self.receiveContract.unackedByteCount != 0 {
				self.log.Infof("[r]%s<-%s s(%s) close contract with unacked =  %d\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, self.receiveContract.unackedByteCount)
			}
			self.client.ContractManager().CloseContract(
				self.receiveContract.contractId,
				self.receiveContract.ackedByteCount,
				self.receiveContract.unackedByteCount,
			)
		} else if self.receiveContract != nil {
			// the sender may send again with this contract (set as head)
			// checkpoint the contract but do not close it
			if self.receiveContract.unackedByteCount != 0 {
				self.log.Infof("[r]%s<-%s s(%s) checkpoint contract with unacked =  %d\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, self.receiveContract.unackedByteCount)
			}
			self.client.ContractManager().CheckpointContract(
				self.receiveContract.contractId,
				self.receiveContract.ackedByteCount,
				self.receiveContract.unackedByteCount,
			)
		}
		self.finishCloseRequests()
		// The manager now owns the counts and any final requested during exit.
		for contractId := range self.openReceiveContracts {
			self.contractHolders.release(contractId, self)
		}

		// drain the buffer, releasing any borrowed budget
		for _, item := range self.receiveQueue.Clear() {
			self.peerAudit.Update(func(a *PeerAudit) {
				a.discard(item.messageByteCount)
			})
			// MessagePoolReturn(item.transferFrameBytes)
			item.messagePoolReturn()
		}
		self.ackWindow.close()
		// and what the hold reserved for the predecessors it promised
		self.releaseHoldPromise()
		self.closeRefused()

		self.peerAudit.Complete()

		if self.session != nil {
			self.session.Release()
		}

		close(self.exit)
		if deliverPanic != nil {
			panic(deliverPanic)
		}
	}()

	self.peerAudit = NewSequencePeerAudit(
		self.client,
		self.source,
		self.receiveBufferSettings.MaxPeerAuditDuration,
	)

	// compress and send acks
	ackWorkerStarted = true
	go HandleError(func() {
		defer close(ackWorkerDone)
		defer self.cancel()

		ackDestination := DestinationId(self.source.SourceId)
		ackMultiRouteWriter := self.client.RouteManager().OpenMultiRouteWriter(
			ackDestination,
		)
		defer self.client.RouteManager().CloseMultiRouteWriter(ackMultiRouteWriter)
		if self.receiveBufferSettings.afterAckWriterOpenForTest != nil {
			self.receiveBufferSettings.afterAckWriterOpenForTest(
				self.id(),
				ackMultiRouteWriter,
			)
		}

		// The receive window the last acknowledgement put to a write carried,
		// which a window update below compares against.
		writtenWindowByteCount := uint64(0)
		writtenWindowSet := false
		writeAck := func(sendAck sequenceAck, evictedSequenceNumbers []uint64) error {
			var held *heldMessages
			// it has room of its own beside the other fields
			heldByteCount := 0
			turn := uint64(0)
			maxByteCount := ackResponseEntryMaxByteCount + 10*len(evictedSequenceNumbers)
			if sendAck.grouped {
				all := self.ackWindow.heldMessages(sendAck)
				held = &all
				heldByteCount = held.fieldByteCount()
				turn = held.order
				maxByteCount += ackResponseHeldMaxByteCount
			}
			forwardingAcceptance := self.streamForwardingDeliveryAcceptance(sendAck)
			path := sendTransferPath(self.client.ClientId(), ackDestination)
			ackCompressMicros := uint32(min(max(0, self.receiveBufferSettings.AckCompressTimeout.Microseconds()), math.MaxUint32))
			advertiseAckTiming := !self.receiveBufferSettings.SuppressAckTimingAdvertisement
			receiverDelayMicros, receiverDelaySet := self.client.receiverAckDelayMicros(sendAck.receivedAtNanos, time.Now())
			receiverDelaySet = advertiseAckTiming && receiverDelaySet && sendAck.tag.set && !sendAck.contractMissing

			// what this receiver can still hold out of order, so the sender may
			// clamp its window to it (THROUGHPUTFIX §37.3). A receiver that
			// does not advertise is indistinguishable from a legacy peer, and
			// the sender falls back to assuming the shipped hold.
			receiveWindowByteCount := uint64(0)
			advertiseReceiveWindow := self.receiveBufferSettings.AdvertiseReceiveWindow
			if advertiseReceiveWindow {
				receiveWindowByteCount = self.receiveWindowAdvertisement()
				// Recorded whether or not the write succeeds: a failed
				// acknowledgement is retried with the window current then,
				// and a window update is not retried in a loop.
				writtenWindowByteCount, writtenWindowSet = receiveWindowByteCount, true
			}

			connectedRaceReset := sendAck.connectedRaceReset
			queuedCancellation := sendAck.queuedOpeningCancellation().protocol()
			var resetPredecessors []byte
			if !sendAck.allowsConnectedRaceReset() {
				connectedRaceReset = 0
				queuedCancellation = nil
			} else if connectedRaceReset != 0 && sendAck.connectedRaceResetPredecessors != nil {
				var resetBuffer [nativeConnectedRaceResetPredecessorBytes]byte
				resetPredecessors = sendAck.connectedRaceResetPredecessors.appendWire(resetBuffer[:0])
			}
			var transferFrameBytes []byte
			if 2 <= self.receiveBufferSettings.ProtocolVersion {
				// hand-rolled marshal of the hot Ack TransferFrame; wire-identical
				// to the proto structs in the legacy branch (see frame_protobuf_test.go).
				saf := sendAckFrame{
					path:                       path,
					messageId:                  sendAck.messageId,
					sequenceId:                 self.sequenceId,
					selective:                  sendAck.selective,
					deliveredImmediately:       sendAck.deliveredImmediately,
					immediateSequenceNumber:    sendAck.immediateSequenceNumber,
					immediateSequenceNumberSet: sendAck.immediateSequenceNumberSet,
					tagSendTime:                sendAck.tag.sendTime,
					tagSet:                     sendAck.tag.set,
					compactContractRecovery:    sendAck.compactContractRecoverySupported,
					contractAhead:              self.receiveBufferSettings.AcceptContractAhead,
					logicalLaneVersion:         transferLogicalLaneVersion,
					receiveWindowByteCount:     receiveWindowByteCount,
					receiveWindowSet:           advertiseReceiveWindow,
					ackCompressTimeoutMicros:   ackCompressMicros,
					ackCompressTimeoutSet:      advertiseAckTiming,
					receiverAckDelayMicros:     receiverDelayMicros,
					receiverAckDelaySet:        receiverDelaySet,
					evictedSequenceNumbers:     evictedSequenceNumbers,
					streamForwardingAcceptance: forwardingAcceptance,
					connectedRaceReset:         connectedRaceReset,
					held:                       held,
				}
				saf.connectedRaceResetPredecessors = resetPredecessors
				if sendAck.contractMissing {
					saf.missingContractId = &sendAck.missingContractId
				}
				if queuedCancellation != nil {
					saf.queuedOpeningCancellation, _ = proto.Marshal(queuedCancellation)
					if !nativeConnectedRaceAckFits(path, saf.size()-heldByteCount, len(evictedSequenceNumbers)) {
						saf.queuedOpeningCancellation = nil
					}
				}
				for saf.connectedRaceReset != 0 && !nativeConnectedRaceAckFits(path, saf.size()-heldByteCount, len(evictedSequenceNumbers)) {
					if n := len(saf.connectedRaceResetPredecessors); n != 0 {
						saf.connectedRaceResetPredecessors = saf.connectedRaceResetPredecessors[:n-4]
					} else {
						saf.connectedRaceReset = 0
					}
				}
				transferFrameBytes = marshalSendAckTransferFrame(&saf)
			} else {
				ack := &protocol.Ack{
					MessageId:                  sendAck.messageId.Bytes(),
					SequenceId:                 self.sequenceId.Bytes(),
					Selective:                  sendAck.selective,
					DeliveredImmediately:       sendAck.deliveredImmediately,
					Tag:                        sendAck.tag.protocol(),
					CompactContractRecovery:    sendAck.compactContractRecoverySupported,
					ContractAhead:              self.receiveBufferSettings.AcceptContractAhead,
					LogicalLaneVersion:         transferLogicalLaneVersion,
					StreamForwardingAcceptance: forwardingAcceptance,
					ConnectedRaceReset:         connectedRaceReset,
				}
				ack.ConnectedRaceResetPredecessors = resetPredecessors
				ack.QueuedOpeningCancellation = queuedCancellation
				if held != nil {
					ack.Held = held.protocol()
				}
				if sendAck.immediateSequenceNumberSet {
					ordinal := sendAck.immediateSequenceNumber
					ack.ImmediateSequenceNumber = &ordinal
				}
				if advertiseAckTiming {
					ack.AckCompressTimeoutMicros = &ackCompressMicros
				}
				if receiverDelaySet {
					ack.ReceiverAckDelayMicros = &receiverDelayMicros
				}
				if advertiseReceiveWindow {
					ack.ReceiveWindowByteCount = &receiveWindowByteCount
				}
				ack.EvictedSequenceNumbers = evictedSequenceNumbers
				if sendAck.contractMissing {
					ack.MissingContractId = sendAck.missingContractId.Bytes()
				}
				ackBytes, _ := ProtoMarshal(ack)
				transferFrame := &protocol.TransferFrame{
					TransferPath: path.ToProtobuf(),
					Frame: &protocol.Frame{
						MessageType:  protocol.MessageType_TransferAck,
						MessageBytes: ackBytes,
					},
				}
				if ack.QueuedOpeningCancellation != nil && !nativeConnectedRaceAckFits(path, proto.Size(transferFrame)-heldByteCount, len(evictedSequenceNumbers)) {
					MessagePoolReturn(ackBytes)
					ack.QueuedOpeningCancellation = nil
					ackBytes, _ = ProtoMarshal(ack)
					transferFrame.Frame.MessageBytes = ackBytes
				}
				for ack.ConnectedRaceReset != 0 && !nativeConnectedRaceAckFits(path, proto.Size(transferFrame)-heldByteCount, len(evictedSequenceNumbers)) {
					MessagePoolReturn(ackBytes)
					if n := len(ack.ConnectedRaceResetPredecessors); n != 0 {
						ack.ConnectedRaceResetPredecessors = ack.ConnectedRaceResetPredecessors[:n-4]
					} else {
						ack.ConnectedRaceReset = 0
					}
					ackBytes, _ = ProtoMarshal(ack)
					transferFrame.Frame.MessageBytes = ackBytes
				}
				defer MessagePoolReturn(ackBytes)
				transferFrameBytes, _ = ProtoMarshal(transferFrame)
			}
			defer MessagePoolReturn(transferFrameBytes)
			writeFrame := func(frameBytes []byte) error {
				if maxByteCount < len(frameBytes) {
					self.cancel()
					return fmt.Errorf("acknowledgement exceeds reserved response size: %d", len(frameBytes))
				}
				progressObserver := self.receiveBufferSettings.ProgressObserver
				progress := beginTransferProgress(progressObserver, TransferProgressEvent{
					Stage: "ack_write_begin", ClientId: self.client.ClientId(), PeerId: self.source.SourceId,
					SequenceId: self.sequenceId, MessageId: sendAck.messageId, SequenceNumber: sendAck.sequenceNumber,
					Selective: sendAck.selective, TransportType: sendAck.transportType,
				}, frameBytes)
				// Classify the final outer root before publication, including an
				// encrypted ACK whose type the physical carrier cannot inspect.
				messagePoolMarkSmallUnordered(frameBytes)
				shared := MessagePoolShareReadOnly(frameBytes)
				var writeErr error
				var disposition transferWriteDisposition
				blocked := false
				priority := false
				var waitDuration time.Duration
				// The carrier the acknowledgement actually left on, which is
				// what a campaign needs to read; the carrier of the Pack it
				// answers is only the preference (FLIGHTGATEFIX §20.3).
				writtenTransportType := sendAck.transportType
				if selector, ok := ackMultiRouteWriter.(*MultiRouteSelector); ok {
					if success, _ := selector.tryWriteH1AckPriorityWithCarrierPreference(
						shared,
						sendAck.transportType,
						turn,
					); success {
						priority = true
						writtenTransportType = TransportTypeH1
					} else {
						var success bool
						if sendAck.grouped {
							// It says all of it, so it need not wait for one connection, and the
							// next one takes another of the same kind. One that is dead can go on
							// accepting for long.
							success, disposition, writeErr = selector.writeDetailedWithRoutePolicyGeneration(
								ackWriteCtx, shared, self.receiveBufferSettings.WriteTimeout, sendAck.transportType,
								false, 0, false, nil, streamForwardingWrite{inner: transferFrameBytes, turn: turn},
							)
						} else if sendAck.transportType == TransportTypeUnknown {
							// The same generic policy as Write, retaining its disposition.
							success, disposition, writeErr = selector.writeDetailedWithRoutePolicyGeneration(
								ackWriteCtx, shared, self.receiveBufferSettings.WriteTimeout, TransportTypeUnknown,
								false, 0, false, nil, streamForwardingWrite{inner: transferFrameBytes},
							)
						} else {
							success, disposition, writeErr = selector.writeDetailedReplyWithCarrierPreference(
								ackWriteCtx, shared, self.receiveBufferSettings.WriteTimeout, sendAck.transportType,
								streamForwardingWrite{inner: transferFrameBytes},
							)
						}
						if sendAck.transportType != TransportTypeUnknown {
							blocked = disposition.initiallyBlocked
							waitDuration = disposition.initialWaitDuration
							if disposition.transportType != "" {
								writtenTransportType = disposition.transportType
							}
						}
						if writeErr == nil && !success {
							writeErr = errTransferRouteWriteTimeout
						}
					}
				} else {
					writeErr = ackMultiRouteWriter.Write(
						ackWriteCtx,
						shared,
						self.receiveBufferSettings.WriteTimeout,
					)
				}
				self.client.recordReceiveAckRouteWriteDisposition(
					writtenTransportType,
					waitDuration,
					blocked,
					priority,
					writeErr,
					disposition,
				)
				progress.TransportType = writtenTransportType
				endTransferProgress(progressObserver, progress, "ack_write_end", writeErr == nil, writeErr)
				if writeErr != nil {
					// A failed write leaves ownership here: undo the consumer's share.
					MessagePoolReturn(shared)
				}
				return writeErr
			}
			c := func() error {
				// outer-wrap the ack TransferFrame with the per-peer
				// session cipher when available. Mirror the wrap state
				// of the acked pack: if any pack covered by this ack
				// arrived plaintext, send the ack plaintext too — the
				// sender's cipher may not yet be established (it sent
				// plaintext because it had no cipher at send time), so
				// a wrapped ack would be unreadable on arrival.
				var cipher *sequenceCipher
				if self.session != nil && !sendAck.unwrapped {
					cipher = self.session.Cipher()
				}
				if cipher == nil {
					return writeFrame(transferFrameBytes)
				}
				wrapped, sealErr := cipher.SealOuterFrame(
					path,
					transferFrameBytes,
					self.session.role.toProtobuf(),
					self.session.companion,
				)
				if sealErr != nil {
					return fmt.Errorf("ack outer wrap seal: %w", sealErr)
				}
				defer MessagePoolReturn(wrapped)
				return writeFrame(wrapped)
			}
			var writeErr error
			if self.log.V(2).Enabled() {
				writeErr = TraceWithReturn(
					fmt.Sprintf(
						"[r]multi route write (ack %d) %s->%s s(%s)",
						sendAck.sequenceNumber,
						self.client.ClientTag(),
						self.source.SourceId,
						self.source.StreamId,
					),
					c,
				)
			} else {
				writeErr = c()
				if writeErr != nil {
					if ok, suppressed := shouldLogDropErr(); ok {
						if suppressed > 0 {
							self.log.Infof("[r]drop = %s (%d suppressed)", writeErr, suppressed)
						} else {
							self.log.Infof("[r]drop = %s", writeErr)
						}
					} else if v := self.log.V(1); v.Enabled() {
						v.Infof("[r]drop = %s", writeErr)
					}
				}
			}
			return writeErr
		}

		// The waits' two lazily armed deadlines (sequenceDeadlineTimer): the
		// compression deadline, which a retry's not-before shares, and a burst's
		// quiet head deadline. A wait waits on the one due first. Each timer's
		// deadlines move only later in practice, so a wait keeps a pending timer
		// armed for an earlier deadline and takes its fire as a recheck; a
		// timer is reset only once its fire was taken, when it is in no P's
		// heap, and an earlier deadline would replace a pending timer. One
		// timer for both, reset for each new deadline, moved a pending timer
		// whenever a quiet head came due before the compression deadline or a
		// turn ended early, and once a moved deadline came the runtime walked
		// its P's whole timer heap (server CPUOPT21). A wait woken with its
		// deadline unchanged, by the quantum signal or a drained cancellation,
		// arms nothing.
		ackCompressTimer := newCensusSequenceDeadlineTimer(TimerCensusSiteAckCompressTimer)
		defer ackCompressTimer.stop()
		ackQuietTimer := newCensusSequenceDeadlineTimer(TimerCensusSiteAckCompressTimer)
		defer ackQuietTimer.stop()
		// the next look at the refused messages, armed only while there are any
		var refusedTimer *sequenceDeadlineTimer
		defer func() {
			if refusedTimer != nil {
				refusedTimer.stop()
			}
		}()
		armAckCompressTimer := func(timer *sequenceDeadlineTimer, deadline time.Time) <-chan time.Time {
			if timer.armBy(deadline) && self.receiveBufferSettings.afterAckCompressTimerArmForTest != nil {
				self.receiveBufferSettings.afterAckCompressTimerArmForTest(self.id())
			}
			return timer.wake
		}
		var ackScratch [ackResponseMaxCount]sequenceAck
		lastAckWriteTime := time.Time{}
		var lastAck sequenceAck
		hasLastAck := false
		var lastHeadAck sequenceAck
		hasLastHeadAck := false
		continueResponse := false
		stopping := false
		retryNotBefore := time.Time{}
		restoreUnwrittenResponse := func(acks []sequenceAck, evicted []uint64, err error) bool {
			if !errors.Is(err, errTransferRouteWriteTimeout) || stopping ||
				self.ctx.Err() != nil || ackWriteCtx.Err() != nil {
				return false
			}
			// No carrier owns a timed-out local write. Return only unsent
			// feedback to the existing bounded compressor; newer cumulative
			// progress absorbs it without replaying stale heads or payload.
			self.ackWindow.Restore(acks)
			for _, sequenceNumber := range evicted {
				self.keepEviction(sequenceNumber)
			}
			// A configured zero-wait writer must not spin on a full route.
			// Reuse the worker's timer; there is no new queue or payload owner.
			retryNotBefore = time.Now().Add(max(time.Millisecond, self.receiveBufferSettings.AckCompressTimeout))
			return true
		}
		writePending := func(keepBurstCredit bool) bool {
			var evicted []uint64
			if self.receiveBufferSettings.EvictionNotice && (hasLastAck || self.ackWindow.Pending()) {
				evicted = self.takeEvictions()
			}
			countLimit := min(ackResponseMaxCount,
				(ackResponseMaxByteCount-10*len(evicted))/ackResponseEntryMaxByteCount)
			acks, overflow := self.ackWindow.takeResponseKeepingBurstCredit(ackScratch[:0], countLimit, keepBurstCredit)
			// SACK overflow belongs to this compression turn. Metadata alone
			// needs another ACK carrier, so pace it at the next deadline rather
			// than repeating a cumulative head in an immediate burst.
			continueResponse = overflow
			if len(acks) == 0 && len(evicted) != 0 {
				// Eviction metadata is receiver state, not a new SACK. Repeat
				// the most recent cumulative head when one exists, even if the
				// last bounded overflow response ended with a selective ACK.
				if hasLastHeadAck {
					acks = append(acks, lastHeadAck)
				} else if hasLastAck {
					// An out-of-order sequence may have no cumulative head yet;
					// retain the historical last-ACK fallback until one exists.
					acks = append(acks, lastAck)
				}
			}
			for i, ack := range acks {
				var writeErr error
				if i == 0 {
					writeErr = writeAck(ack, evicted)
				} else {
					writeErr = writeAck(ack, nil)
				}
				if writeErr != nil && restoreUnwrittenResponse(acks[i:], evicted, writeErr) {
					continueResponse = false
					lastAckWriteTime = time.Now()
					return true
				}
				evicted = nil
				lastAck, hasLastAck = ack, true
				if !ack.selective && !ack.contractMissing {
					lastHeadAck, hasLastHeadAck = ack, true
				}
			}
			if len(acks) != 0 {
				lastAckWriteTime = time.Now()
				if self.receiveBufferSettings.afterAckWriteForTest != nil {
					self.receiveBufferSettings.afterAckWriteForTest(self.id())
				}
				return true
			}
			return false
		}
		pending := func() bool {
			if self.ackWindow.Pending() {
				return true
			}
			self.evictedMutex.Lock()
			defer self.evictedMutex.Unlock()
			return hasLastAck && self.receiveBufferSettings.EvictionNotice && len(self.evictedSequenceNumbers) != 0
		}
		drainAndStop := func() {
			stopping = true
			for writePending(false) {
			}
		}
		// Asks for refused messages that are due, each in an acknowledgement of
		// its own beside the pending ones.
		writeRefusedAsks := func() {
			var room [refusedAskWriteCount]refusedMessage
			for {
				now := time.Now()
				if at := self.refusedLookTime(); at.IsZero() || now.Before(at) {
					return
				}
				asks, unwrapped := self.takeRefusedAsks(room[:0], now)
				for _, ask := range asks {
					if writeAck(refusedAsk(ask, unwrapped, lastAck.transportType), []uint64{ask.sequenceNumber}) != nil {
						// no carrier took it in all of the write's timeout: each
						// is overdue by now, and asked for again
						return
					}
				}
			}
		}
		// ctxDone is disabled after its first edge. Cancellation may drain the
		// ACKs already visible at that instant, but only ackWorkerStop may end
		// this worker: Run cleanup can publish more ACKs while flushing its final
		// delivered batch.
		ctxDone := self.ctx.Done()
		drainCanceledSequence := func() {
			ctxDone = nil
			writePending(false)
		}
		// A window update repeats the latest acknowledgement with the current
		// window, as eviction feedback repeats the latest head. It drops the
		// tag and receiver timing, so it is no round-trip evidence, and the
		// reset feedback the original already carried. A sender still holding
		// the acknowledged message reads the window, such as one stalled at a
		// small window behind selectively acknowledged items; a sender that
		// retired it ignores the repeat, and its next acknowledgement carries
		// the window instead. A grouped one is read in either case. A contract
		// request is not repeated.
		windowUpdateAck := func() (sequenceAck, bool) {
			if hasLastAck && !lastAck.contractMissing {
				return lastAck, true
			}
			return lastHeadAck, hasLastHeadAck
		}
		writeWindowUpdate := func(update sequenceAck) {
			update.tag = sequenceTag{}
			update.receivedAtNanos = 0
			update.arrivalSet = false
			update.connectedRaceReset = 0
			update.connectedRaceResetPredecessors = nil
			// A failure is not retried here: the window is recorded as
			// written, and the next acknowledgement carries the window then.
			writeAck(update, nil)
			if self.receiveBufferSettings.afterAckWriteForTest != nil {
				self.receiveBufferSettings.afterAckWriteForTest(self.id())
			}
		}

		for {
			select {
			case <-ctxDone:
				drainCanceledSequence()
			case <-ackWorkerStop:
				drainAndStop()
				return
			default:
			}

			if !retryNotBefore.IsZero() {
				if wait := time.Until(retryNotBefore); wait > 0 {
					retryReached := armAckCompressTimer(ackCompressTimer, retryNotBefore)
					select {
					case <-ctxDone:
						drainCanceledSequence()
					case <-ackWorkerStop:
						drainAndStop()
						return
					case <-retryReached:
						// an earlier deadline's fire rechecks the retry's
						ackCompressTimer.woke()
					}
					continue
				}
				retryNotBefore = time.Time{}
			}

			if !pending() {
				// A change of the RX budget tree's totals (the root's live
				// limit, a role's leaf) moves the window this receiver
				// advertises. Subscribe, then read: a window the last
				// acknowledgement did not carry is published at once, so a
				// root that grows back reopens its peers within a write.
				var resized <-chan struct{}
				if budget := self.receiveQueue.Budget(); budget != nil && ctxDone != nil && writtenWindowSet &&
					self.receiveBufferSettings.AdvertiseReceiveWindow &&
					0 < self.receiveBufferSettings.AdvertisedReceiveWindowRootFloorByteCount {
					if update, ok := windowUpdateAck(); ok {
						resized = budget.TotalNotify()
						if self.receiveWindowAdvertisement() != writtenWindowByteCount {
							writeWindowUpdate(update)
							continue
						}
					}
				}
				var refusedLook <-chan time.Time
				if at := self.refusedLookTime(); !at.IsZero() && ctxDone != nil {
					if refusedTimer == nil {
						refusedTimer = newSequenceDeadlineTimer()
					}
					refusedTimer.armBy(at)
					refusedLook = refusedTimer.wake
				}
				// wait for one ack
				select {
				case <-ctxDone:
					drainCanceledSequence()
				case <-ackWorkerStop:
					drainAndStop()
					return
				case <-self.ackWindow.Notify():
				case <-refusedLook:
					refusedTimer.woke()
				case <-resized:
					continue
				}
			}

			// An idle sequence has no ACK traffic to compress, so publish its first
			// cumulative ACK immediately. Full responses retain their compression
			// deadline; a delivered H1 burst can publish only its head earlier
			// under separate byte and quiet-time bounds.
			ackCompressWait := time.Duration(0)
			if timeout := self.receiveBufferSettings.AckCompressTimeout; 0 < timeout && !lastAckWriteTime.IsZero() && !continueResponse {
				ackCompressWait = time.Until(lastAckWriteTime.Add(timeout))
			}

			headOnly := false
			keepBurstCredit := false
			if 0 < ackCompressWait {
				// A quiet tenth of the configured interval allows at most
				// ten extra head turns per interval. The byte quantum bounds
				// their encoded cost; tiny positive intervals still wait at
				// least one nanosecond and the ordinary deadline wins ties.
				quiet := self.receiveBufferSettings.AckCompressTimeout / 10
				if self.receiveBufferSettings.AckCompressTimeout%10 != 0 {
					quiet++
				}
				compressDeadline := lastAckWriteTime.Add(self.receiveBufferSettings.AckCompressTimeout)
			compressWait:
				for {
					now := time.Now()
					if !now.Before(compressDeadline) {
						keepBurstCredit = true
						break
					}
					ack, ready, quietDeadline := self.ackWindow.takeQuietHead(now, quiet)
					if ready {
						writeErr := writeAck(ack, nil)
						if writeErr != nil {
							restoreUnwrittenResponse([]sequenceAck{ack}, nil, writeErr)
						}
						lastAck, hasLastAck = ack, true
						lastHeadAck, hasLastHeadAck = ack, true
						if self.receiveBufferSettings.afterAckWriteForTest != nil {
							self.receiveBufferSettings.afterAckWriteForTest(self.id())
						}
						headOnly = true
						break
					}
					deadline := compressDeadline
					deadlineTimer := ackCompressTimer
					if !quietDeadline.IsZero() && quietDeadline.Before(deadline) {
						deadline = quietDeadline
						deadlineTimer = ackQuietTimer
					}
					deadlineReached := armAckCompressTimer(deadlineTimer, deadline)
					if self.receiveBufferSettings.beforeAckCompressWaitForTest != nil {
						self.receiveBufferSettings.beforeAckCompressWaitForTest(self.id())
					}
					select {
					case <-ctxDone:
						drainCanceledSequence()
						break compressWait
					case <-ackWorkerStop:
						drainAndStop()
						return
					case <-deadlineReached:
						// the loop rechecks: an earlier deadline's fire, kept
						// for this one, waits again
						deadlineTimer.woke()
					case <-self.ackWindow.HeadQuietNotify():
					case <-self.ackWindow.GapNotify():
						break compressWait
					}
				}
			}
			if headOnly {
				continue
			}

			if writePending(keepBurstCredit) {
				self.lookAtRefusedSoon(time.Now())
			}
			if ctxDone != nil {
				writeRefusedAsks()
			}
		}
	}, self.cancel)

	// The idle and gap deadlines share one lazily armed timer (see
	// sequenceDeadlineTimer): this loop passes once per Pack.
	deadlineTimer := newSequenceDeadlineTimer()
	defer deadlineTimer.stop()
	// The delivery wait ends the sequence when its timer fires, so it keeps an
	// exact timer of its own, created on that path's first wait.
	var deliveryTimer *time.Timer
	defer func() {
		if deliveryTimer != nil {
			deliveryTimer.Stop()
		}
	}()
	// The idle close counts from the last activity: the latest pass not
	// started by a timer wake alone. A wake that only recomputes, or an early
	// fire, does not extend the idle period.
	idleSince := time.Now()
	timerWake := false
	protocolYieldData := false
	pendingDeliverPackTurns := 0

	// A timed-out hole may already have its predecessor in the local handoff
	// queue. Reconcile only the prefix present at first expiry, never replenish
	// it for newer traffic or duplicate arrivals that keep the same hole open.
	var immediateGapItem receiveItem
	startTime := time.Now()
	var gapHandoff struct {
		active bool
		next   uint64
		since  time.Time
		// the gap timer that fired: GapTimeout or WarmGapTimeout
		timeout           time.Duration
		dataRemaining     int
		protocolRemaining int
	}
	defer self.returnWorkerInput()
	for {
		if self.ctx.Err() != nil {
			return
		}
		active := !timerWake
		timerWake = false
		// a busy sequence takes close requests between Packs
		select {
		case <-self.closeNotify:
			if self.applyCloseRequests() {
				return
			}
		default:
		}
		self.applyReceiveMemoryPressure()
		if self.immediateDeliveryQueue != nil {
			self.immediateDeliveryQueue.pump()
		}
		self.drainImmediateRanges()
		var timeout time.Duration
		// the earliest hole's absolute deadline; zero when none
		var gapDeadline time.Time
		// when the stream began to stand behind that hole; zero when none
		var gapSince time.Time
		var expiredGap *receiveItem
		deliveryBlocked := false

		idle := false
		queueSize, _ := self.receiveQueue.QueueSize()
		if queueSize == 0 && self.immediateHistory != nil {
			if _, ok := self.immediateHistory.next(self.nextSequenceNumber); ok {
				queueSize = 1
			}
		}
		if 0 == queueSize {
			gapHandoff.active = false
			idle = true
			timeout = self.receiveBufferSettings.IdleTimeout
		} else {
			timeout = self.receiveBufferSettings.GapTimeout
			for {
				if self.ctx.Err() != nil {
					return
				}
				self.drainImmediateRanges()
				item := self.receiveQueue.PeekFirst()
				if self.immediateHistory != nil {
					if span, ok := self.immediateHistory.next(self.nextSequenceNumber); ok &&
						(item == nil || span.first < item.sequenceNumber) {
						if span.first <= self.nextSequenceNumber {
							deliveryBlocked = true
							timeout = self.receiveBufferSettings.IdleTimeout
							break
						}
						immediateGapItem = receiveItem{transferItem: transferItem{sequenceNumber: span.first}, receiveTime: span.received}
						item = &immediateGapItem
					}
				}
				if item == nil {
					break
				}

				if self.nextSequenceNumber < item.sequenceNumber {
					// Only a still-missing predecessor owns a gap deadline. Local
					// stalls cannot expire an item that is ready or already delivered.
					if gapHandoff.active && gapHandoff.next != self.nextSequenceNumber {
						gapHandoff.active = false
					}
					// the stream stands behind this hole since then
					gapSince = self.gapSince(item.receiveTime)
					gapTime := gapSince
					if item == &immediateGapItem && gapTime.Before(startTime) {
						// The history outlives a worker. A hole it brings here
						// gets a whole timeout of this one, or the worker could
						// exit before it reads the Pack that opened it, the
						// missing one included, and so would every one after it.
						gapTime = startTime
					}
					itemGapDeadline, itemGapTimer := self.gapTimeoutDeadline(gapTime, time.Now())
					itemGapTimeout := time.Until(itemGapDeadline)
					if itemGapTimeout <= 0 || gapHandoff.active {
						if !gapHandoff.active {
							gapHandoff.active = true
							gapHandoff.next = self.nextSequenceNumber
							gapHandoff.since = gapSince
							gapHandoff.timeout = itemGapTimer
							// Each mailbox owns a fixed prefix. Only an unbuffered
							// mailbox also gets one immediate rendezvous probe.
							gapHandoff.dataRemaining = len(self.packs)
							gapHandoff.protocolRemaining = len(self.protocolPacks)
							if cap(self.packs) == 0 {
								gapHandoff.dataRemaining = 1
							}
							if cap(self.protocolPacks) == 0 {
								gapHandoff.protocolRemaining = 1
							}
							if self.receiveBufferSettings.afterGapHandoffSnapshotForTest != nil {
								self.receiveBufferSettings.afterGapHandoffSnapshotForTest(self.id(), gapHandoff.dataRemaining+gapHandoff.protocolRemaining)
							}
						}
						expiredGap = item
						break
					}
					gapDeadline = itemGapDeadline
					if itemGapTimeout < timeout {
						timeout = itemGapTimeout
					}
					break
				}
				// item.sequenceNumber <= self.nextSequenceNumber
				if item.sequenceNumber == self.nextSequenceNumber && !self.prepareReceiveDelivery(item) {
					// Retain an existing SACK owner. This is local admission
					// pressure, not a missing predecessor or a new gap timeout.
					deliveryBlocked = true
					timeout = self.receiveBufferSettings.IdleTimeout
					break
				}

				if self.nextSequenceNumber == item.sequenceNumber && self.holdHead(item) {
					// The delivery ledger is full. The ready head stays held,
					// owns no gap deadline, and a ledger drain wakes this loop.
					break
				}

				self.receiveQueue.RemoveByMessageId(item.messageId)
				self.workerItem = item

				if self.nextSequenceNumber == item.sequenceNumber {
					// this item is the head of sequence
					if err := self.registerContracts(item); err != nil {
						self.log.Errorf("[r]%s<-%s s(%s) exit could not register contracts = %s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, err)
						self.returnWorkerInput()
						return
					}
					if self.updateContract(item) {
						if self.log.V(1).Enabled() {
							self.log.Infof("[r]seq+ %d->%d (queue) %s<-%s s(%s)\n", self.nextSequenceNumber, self.nextSequenceNumber+1, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
						}
						self.moveDeliveryPoint(self.nextSequenceNumber+1, time.Now())
						self.publishReceiveMemoryFloor()
						self.receiveHead(item)
					} else {
						// no valid contract. it should have been attached to the head
						self.log.Errorf("[r]drop head no contract %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
						self.returnWorkerInput()
						return
					}
				} else {
					// this item is a resend of a previous item
					if item.ack {
						self.sendDeliveredDuplicateAck(
							item.sequenceNumber,
							item.messageId,
							sequenceTag{},
							item.unwrapped,
							item.transportType,
						)
					}
					self.returnWorkerInput()
				}
			}
			// The delivery point has moved, so items that were held
			// tentatively may now be safe: fewer can be missing below them
			// (THROUGHPUTFIX §37.20).
			if self.receiveBufferSettings.ReceiveHoldPolicy == ReceiveHoldCommittedPrefix {
				self.commitHeldPrefix()
			}
		}
		// the owner reads how long the peer's stream has been frozen behind
		// this hole (transfer_receive_gap.go); stored only when it changes
		self.publishReceiveGap(gapSince)
		self.publishHeldTail(gapSince)
		self.countHeldRoom()

		processPack := func(receivePack *ReceivePack, ok bool) bool {
			if !ok {
				return false
			}
			self.workerPack = receivePack
			if hook := self.receiveBufferSettings.receiveOwnerStageForTest; hook != nil {
				hook(self, receivePack.decodedOwner, "pack_released")
			}
			// A ready channel can win a select concurrently with cancellation.
			// Return this new owner; exit still flushes earlier buffered heads.
			if self.ctx.Err() != nil {
				self.returnWorkerInput()
				return false
			}

			if receivePack.Pack.Nack {
				received, err := self.receiveNack(receivePack)
				if err != nil {
					// bad message
					// close the sequence
					self.log.Infof("[r]%s<-%s s(%s) exit could not receive nack = %s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, err)
					self.peerAudit.Update(func(a *PeerAudit) {
						a.badMessage(receivePack.MessageByteCount)
					})
					self.returnWorkerInput()
					return false
				} else if !received {
					if self.log.V(1).Enabled() {
						self.log.Infof("[r]drop nack %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
					}
					// drop the message
					self.peerAudit.Update(func(a *PeerAudit) {
						a.discard(receivePack.MessageByteCount)
					})
					self.returnWorkerInput()
				}

				// note messages of `size < MinMessageByteCount` get counted as `MinMessageByteCount` against the contract
			} else {
				if receivePack.Pack.GroupedAck && !self.receiveBufferSettings.SuppressGroupedAck {
					self.ackWindow.groupAcks()
				}
				received, err := self.receive(receivePack)
				if err != nil {
					// bad message
					// close the sequence
					self.log.Errorf("[r]%s<-%s s(%s) exit could not receive ack = %s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, err)
					self.peerAudit.Update(func(a *PeerAudit) {
						a.badMessage(receivePack.MessageByteCount)
					})
					self.returnWorkerInput()
					return false
				} else if !received {
					if self.log.V(1).Enabled() {
						self.log.Infof("[r]drop ack %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
					}
					// drop the message
					self.peerAudit.Update(func(a *PeerAudit) {
						a.discard(receivePack.MessageByteCount)
					})
					self.returnWorkerInput()
				}
			}
			// Both mailboxes pass here. A past or held duplicate can consume a
			// turn without appending frames, so ready input alone is not progress
			// toward dispatching the already-buffered application batch.
			if len(self.deliverItems) == 0 {
				pendingDeliverPackTurns = 0
			} else {
				pendingDeliverPackTurns++
				if receiveDeliverBatchMaxPackTurns <= pendingDeliverPackTurns {
					self.flushDeliver()
					pendingDeliverPackTurns = 0
				}
			}
			return true
		}

		if expiredGap != nil {
			if self.ctx.Err() != nil {
				return
			}
			var receivePack *ReceivePack
			var ok, received bool
			// Keep protocol/DATA alternation, but never let ordinary priority
			// consume traffic beyond either first-expiry prefix.
			for attempt := 0; attempt < 2; attempt++ {
				protocol := !protocolYieldData
				if attempt != 0 {
					protocol = !protocol
				}
				handoff, remaining := self.packs, &gapHandoff.dataRemaining
				if protocol {
					handoff, remaining = self.protocolPacks, &gapHandoff.protocolRemaining
				}
				if *remaining == 0 {
					continue
				}
				select {
				case receivePack, ok = <-handoff:
					*remaining--
					received = true
					protocolYieldData = protocol
					if !protocol {
						self.releasePackQueue(receivePack)
					}
				default:
					// An absent rendezvous is consumed now, not retried after
					// another mailbox gives a future producer time to arrive.
					*remaining = 0
				}
				if received {
					break
				}
			}
			if received {
				if !processPack(receivePack, ok) {
					return
				}
				continue
			}
			if self.ctx.Err() != nil {
				return
			}
			self.log.Errorf("[r]%s<-%s s(%s) exit gap timeout expected=%d queued=%d age=%s budget=%s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, self.nextSequenceNumber, expiredGap.sequenceNumber, time.Since(gapHandoff.since), gapHandoff.timeout)
			self.client.countReceiveGapTimeout()
			// the eviction notice: the peer's return stream on this sequence
			// stays frozen, so its owner moves the flows instead of waiting
			self.client.receiveGapTimedOut(self.source, gapHandoff.timeout)
			return
		}

		// One protocol turn yields to the existing ready-DATA and deadline
		// checks. A continuously refilled control mailbox cannot skip them.
		if protocolYieldData {
			protocolYieldData = false
		} else {
			select {
			case receivePack, ok := <-self.protocolPacks:
				if !processPack(receivePack, ok) {
					return
				}
				protocolYieldData = true
				continue
			default:
			}
		}

		// fast path without arming a timer
		select {
		case <-self.ctx.Done():
			return
		case receivePack, ok := <-self.packs:
			self.releasePackQueue(receivePack)
			if !processPack(receivePack, ok) {
				return
			}
			continue
		default:
		}

		// the packs channel is drained: dispatch the buffered head items in
		// one combined receive callback before waiting
		self.flushDeliver()
		pendingDeliverPackTurns = 0

		checkpointId := self.idleCondition.Checkpoint()
		now := time.Now()
		if active {
			idleSince = now
		}
		if self.deliveryQueue != nil && (deliveryBlocked || self.deliveryQueue.pending() ||
			self.immediateDeliveryQueue != nil && self.immediateDeliveryQueue.pending()) {
			pack, ok, shouldExit := self.waitDelivery(resetOrCreateCensusTimer(&deliveryTimer, timeout, TimerCensusSiteReceiveDeliveryTimer))
			if pack != nil {
				if hook := self.receiveBufferSettings.receiveOwnerStageForTest; hook != nil {
					hook(self, pack.decodedOwner, "delivery_wait_pack")
				}
			}
			// waitDelivery returns a Pack only with shouldExit=false. Let
			// processPack return its new custody if cancellation won meanwhile.
			if shouldExit {
				return
			}
			if pack != nil {
				protocolYieldData = protocolOnlyReceivePack(pack)
				if !processPack(pack, ok) {
					return
				}
			}
			continue
		}
		// A hole's deadline is absolute; the idle deadline counts from the
		// last activity.
		wakeDeadline := now.Add(timeout)
		if idle {
			wakeDeadline = idleSince.Add(timeout)
			if deadline := self.expireReceiveMemoryPressure(now); !deadline.IsZero() && deadline.Before(wakeDeadline) {
				wakeDeadline = deadline
			}
		} else if !gapDeadline.IsZero() && gapDeadline.Before(wakeDeadline) {
			wakeDeadline = gapDeadline
		}
		if deadlineTimer.armBy(wakeDeadline) && self.receiveBufferSettings.afterDeadlineTimerArmForTest != nil {
			self.receiveBufferSettings.afterDeadlineTimerArmForTest(self.id())
		}
		select {
		case <-self.ctx.Done():
			return
		case receivePack, ok := <-self.protocolPacks:
			if !processPack(receivePack, ok) {
				return
			}
			protocolYieldData = true
		case receivePack, ok := <-self.packs:
			self.releasePackQueue(receivePack)
			if !processPack(receivePack, ok) {
				return
			}
		case <-self.immediateWake():
		case <-self.deliveryWake():
			// The ledger drained after it refused a held head.
		case <-self.closeNotify:
			if self.applyCloseRequests() {
				return
			}
			timerWake = self.receiveMemoryPressurePending()
		case <-deadlineTimer.wake:
			deadlineTimer.woke()
			timerWake = true
			// An early fire leaves the idle period running.
			if now := time.Now(); 0 == self.receiveQueue.Len() &&
				!now.Before(idleSince.Add(self.receiveBufferSettings.IdleTimeout)) {
				// An open Pack can be waiting for this worker to receive; its idle
				// reservation, not its producer mutex, serializes retirement.
				done := self.idleCondition.Close(checkpointId)
				if self.receiveBufferSettings.afterIdleCloseForTest != nil {
					self.receiveBufferSettings.afterIdleCloseForTest(self.id(), done)
				}
				if done {
					// close the sequence
					if self.log.V(1).Enabled() {
						self.log.Infof("[r]%s<-%s s(%s) exit idle timeout\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
					}
					return
				}
				// An open Pack holds the sequence. The next check is a full
				// idle timeout away, as it was when every pass re-armed the timer.
				idleSince = now
			}
		}
	}
}

func (self *ReceiveSequence) sendAck(
	sequenceNumber uint64,
	messageId Id,
	selective bool,
	tag sequenceTag,
	unwrapped bool,
	transportType TransportType,
) {
	self.sendAckAt(sequenceNumber, messageId, selective, tag, unwrapped, transportType, 0)
}

// The ingress stamp and echoed tag name the same physical Pack copy.
func (self *ReceiveSequence) sendAckAt(
	sequenceNumber uint64,
	messageId Id,
	selective bool,
	tag sequenceTag,
	unwrapped bool,
	transportType TransportType,
	receivedAtNanos int64,
) {
	ack := sequenceAck{
		receivedAtNanos:                  receivedAtNanos,
		sequenceNumber:                   sequenceNumber,
		messageId:                        messageId,
		selective:                        selective,
		tag:                              tag,
		compactContractRecoverySupported: true,
		unwrapped:                        unwrapped,
		transportType:                    transportType,
	}
	self.ackWindow.Update(ack)
}

func (self *ReceiveSequence) sendContractMissing(
	sequenceNumber uint64,
	messageId Id,
	contractId Id,
	unwrapped bool,
	transportType TransportType,
) {
	self.client.missingContractRequestCount.Add(1)
	self.ackWindow.UpdateContractMissing(sequenceAck{
		sequenceNumber:                   sequenceNumber,
		messageId:                        messageId,
		contractMissing:                  true,
		missingContractId:                contractId,
		compactContractRecoverySupported: true,
		unwrapped:                        unwrapped,
		transportType:                    transportType,
	})
}

// Decodes the optional reference shared by compact acknowledged heads and
// Nack packets. The id is only useful inside this receive sequence's map of
// contracts that were already verified in full.
func receivePackContractId(pack *protocol.Pack) (*Id, error) {
	if pack == nil || pack.ContractId == nil {
		return nil, nil
	}
	contractId, err := IdFromBytes(pack.ContractId)
	if err != nil {
		return nil, errors.New("Bad contract_id")
	}
	return &contractId, nil
}

// Counts and answers a message that finds no room.
func (self *ReceiveSequence) refuse(item *receiveItem) {
	self.client.receiveQueueDropCount.Add(1)
	self.client.receiveQueueDropByteCount.Add(uint64(max(item.MessageByteCount(), 0)))
	self.ackWindow.turnedAway(item.sequenceNumber, item.unwrapped, item.transportType)
}

func (self *ReceiveSequence) receive(receivePack *ReceivePack) (bool, error) {
	receiveTime := time.Now()

	sequenceNumber := receivePack.Pack.SequenceNumber
	contractId, err := receivePackContractId(receivePack.Pack)
	if err != nil {
		return false, err
	}
	messageId, err := IdFromBytes(receivePack.Pack.MessageId)
	if err != nil {
		return false, errors.New("Bad message_id")
	}

	// note the receive contract is the contract active when this is at the head of the queue
	var item *receiveItem
	if receivePack.decodedOwner != nil {
		item = &receivePack.decodedOwner.receiveItem
	} else {
		item = &receiveItem{}
	}
	queueByteCount := receivePack.MessageByteCount
	if self.receiveBufferSettings.ReceiveQueueRetainedByteAccounting {
		queueByteCount = receivePack.receiveQueueByteCount()
	}
	// Classification may inspect the root-owned repair identity; do it before locking that root.
	noBudget := protocolOnlyReceivePack(receivePack)
	paidBudget, paidBytes, paidHeadRun := item.memoryBudget, item.queueByteCount, item.headRun
	if paidBudget != nil {
		queueByteCount = paidBytes
		paidBudget.admissionRoot().admissionLock.Lock()
	}
	*item = receiveItem{
		transferItem: transferItem{
			memoryBudget:     paidBudget,
			messageId:        messageId,
			sequenceNumber:   sequenceNumber,
			messageByteCount: receivePack.MessageByteCount,
			queueByteCount:   queueByteCount,
		},

		contractId:            contractId,
		receiveTime:           receiveTime,
		receivedAtNanos:       receivePack.receivedAtNanos,
		frames:                receivePack.Pack.Frames,
		contractFrame:         receivePack.Pack.ContractFrame,
		contractAhead:         receivePack.Pack.ContractAhead,
		noBudget:              noBudget,
		deliverImmediately:    receivePack.Pack.DeliverImmediately,
		connectRace:           receivePack.Pack.ConnectRace,
		queuedOpeningFeedback: receivePack.Pack.QueuedOpeningFeedback,
		receiveCallback:       receivePack.ReceiveCallback,
		head:                  receivePack.Pack.Head,
		ack:                   !receivePack.Pack.Nack,
		tagSendTime:           receivePack.Pack.GetTag().GetSendTime(),
		tagSet:                receivePack.Pack.Tag != nil,
		inUse:                 receivePack.decodedOwner != nil,
		decodedOwner:          receivePack.decodedOwner,
		transferFrameBytes:    receivePack.TransferFrameBytes,
		transportType:         receivePack.TransportType,
		unwrapped:             receivePack.Unwrapped,
		headRun:               paidHeadRun,
		countedByteCount:      item.countedByteCount,
	}
	if paidBudget != nil {
		paidBudget.admissionRoot().admissionLock.Unlock()
	}
	if self.workerPack == receivePack {
		self.workerPack, self.workerItem = nil, item
	}

	self.readAnnouncedContract(item)
	if handled, accepted := self.tryReceiveImmediate(item); handled {
		return accepted, nil
	}
	// A compact head is meaningful only against a contract verified earlier in
	// this sequence. Keep the sequence number pending and request the proof;
	// treating this as delivery or a malformed contract would either lose data
	// or tombstone a recoverable receiver restart.
	if item.head && item.contractFrame == nil && item.contractId != nil {
		if _, ok := self.openReceiveContracts[*item.contractId]; !ok {
			self.sendContractMissing(
				item.sequenceNumber,
				item.messageId,
				*item.contractId,
				item.unwrapped,
				item.transportType,
			)
			return false, nil
		}
	}

	// Resolve a retained duplicate before preflight. Its original owner, not
	// the refused copy, is the one that would advance after a head reset; a
	// duplicate must not spend predecessor credit promised to another Pack.
	var held *receiveItem
	if sequenceNumber >= self.nextSequenceNumber &&
		(self.receiveQueue.lifetimeBudget || sequenceNumber == self.nextSequenceNumber || item.head) {
		held = self.receiveQueue.GetByMessageId(messageId)
		if held == nil {
			held = self.receiveQueue.GetBySequenceNumber(sequenceNumber)
		}
	}
	if held == nil && self.receiveHeldHeadRepairCopy(receivePack) {
		return false, nil
	}
	// A sequence-number collision is not proof for the committed message.
	// Successor announcements also cannot become ordinary head authority.
	if held != nil && item.head && (held.messageId != item.messageId ||
		held.sequenceNumber != item.sequenceNumber || held.contractAhead != item.contractAhead) {
		item.releaseMemory()
		return false, nil
	}
	admissionItem := item
	if held != nil {
		admissionItem = held
	}
	// A past ordinal only repeats a receipt; it cannot need new downstream DATA custody.
	if sequenceNumber >= self.nextSequenceNumber && !self.prepareReceiveDeliveryCredit(admissionItem) {
		self.refuse(item)
		return false, nil
	}

	// Exact retained owners reserve before advancing; legacy heads reserve
	// receipts in holdHead and may use the bounded hold on pressure. Neither
	// mode may reset its head past a refused receipt.
	if (self.receiveQueue.lifetimeBudget && sequenceNumber == self.nextSequenceNumber ||
		item.head && self.nextSequenceNumber < sequenceNumber) &&
		!self.prepareReceiveDelivery(admissionItem) {
		self.refuse(item)
		return false, nil
	}

	if held != nil && item.head {
		// The retry's proof must survive as verified authority, not as a
		// borrowed frame attached to the original retained owner. Verify
		// before any prefix reset or repeated selective acknowledgement.
		if err := self.registerContracts(item); err != nil {
			item.releaseMemory()
			return false, err
		}
		var headContract *sequenceContract
		if item.contractFrame != nil && !item.contractAhead {
			headContract = self.receiveContract
		} else if !item.contractAhead && item.contractFrame == nil && item.contractId != nil {
			headContract = self.openReceiveContracts[*item.contractId]
			if headContract.expired() {
				item.releaseMemory()
				return false, errContractExpired
			}
		}
		if headContract != nil {
			held.contractId = &headContract.contractId
			// The decoded owner keeps its original proof root until return.
			// A legacy item owns that root directly. Neither may replay an
			// older proof when this retained payload reaches the drain.
			if held.decodedOwner == nil {
				returnDecodedFrameMessageBytes(held.contractFrame)
			}
			held.contractFrame = nil
		}
	}

	// this case happens when the receiver is reformed or loses state.
	// the sequence id guarantees the sender is the same for the sequence
	// past head items are retransmits. Future head items depend on previous ack,
	// which represent some state the sender has that the receiver is missing
	// advance the receiver state to the latest from the sender
	if item.head && self.nextSequenceNumber < item.sequenceNumber {
		if self.log.V(2).Enabled() {
			self.log.Infof("[r]seq= %d->%d %s<-%s s(%s)\n", self.nextSequenceNumber, item.sequenceNumber, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
		}
		self.moveDeliveryPoint(item.sequenceNumber, receiveTime)
		self.publishReceiveMemoryFloor()
		// the head must have a contract frame to reset the contract
	}

	// A duplicate must not surrender a committed owner's exact reservation:
	// another flow could take it before re-admission. Keep the original and
	// repeat its selective ACK. An arriving ordered/head item still takes the
	// direct-delivery path below and can drain a completely full hold, unless
	// the head itself is held for delivery capacity: then it is a duplicate.
	if held != nil {
		self.peerAudit.Update(func(a *PeerAudit) { a.resend(held.messageByteCount) })
		if held.committed && held.ack {
			self.sendAck(held.sequenceNumber, held.messageId, true,
				held.receiveTag(), held.unwrapped, held.transportType)
		} else {
			self.ackWindow.turnedAway(sequenceNumber, item.unwrapped, item.transportType)
		}
		item.releaseMemory()
		return false, nil
	}

	if removedItem := self.receiveQueue.RemoveBySequenceNumber(sequenceNumber); removedItem != nil {
		self.peerAudit.Update(func(a *PeerAudit) {
			a.resend(removedItem.messageByteCount)
		})
		removedItem.messagePoolReturn()
	}

	// replace with the latest value (check both messageId and sequenceNumber)
	if removedItem := self.receiveQueue.RemoveByMessageId(messageId); removedItem != nil {
		self.peerAudit.Update(func(a *PeerAudit) {
			a.resend(removedItem.messageByteCount)
		})
		removedItem.messagePoolReturn()
	}

	// A head the delivery ledger cannot take yet is held like a later
	// arrival, and the hold drain delivers it once the ledger has room.
	if sequenceNumber < self.nextSequenceNumber ||
		sequenceNumber == self.nextSequenceNumber && !self.holdHead(item) {
		if self.nextSequenceNumber == sequenceNumber {
			// this item is the head of sequence
			if self.log.V(2).Enabled() {
				self.log.Infof("[r]seq+ %d->%d %s<-%s s(%s)\n", self.nextSequenceNumber, self.nextSequenceNumber+1, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
			}
			if err := self.registerContracts(item); err != nil {
				self.log.Errorf("[r]%s<-%s s(%s) ack could not register contracts = %s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, err)
				self.discardReceiveDeliveryAdmission(item)
				item.releaseMemory()
				return false, err
			}
			if item.deliverImmediately {
				if handled, accepted := self.tryReceiveImmediate(item); handled {
					return accepted, nil
				}
			}
			if self.updateContract(item) {
				self.moveDeliveryPoint(self.nextSequenceNumber+1, receiveTime)
				self.publishReceiveMemoryFloor()
				self.adoptReceiveMemoryOwner(item)
				self.receiveHead(item)
				return true, nil
			} else {
				// no valid contract. it should have been attached to the head
				self.log.Errorf("[r]drop queue head no contract %s<-%s s(%s): head=%t, contract=%t, rcontract=%t\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, item.head, item.contractFrame != nil, self.receiveContract != nil)
				self.discardReceiveDeliveryAdmission(item)
				item.releaseMemory()
				return false, errors.New("No contract")
			}
		} else {
			if self.log.V(1).Enabled() {
				self.log.Infof("[r]drop past sequence number %d <> %d ack=%t %s<-%s s(%s)\n", sequenceNumber, self.nextSequenceNumber, item.ack, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
			}
			// this item is a resend of a previous item
			self.noteCopyAgain(sequenceNumber, time.Now())
			if item.ack {
				self.sendDeliveredDuplicateAck(
					sequenceNumber,
					messageId,
					sequenceTag{},
					item.unwrapped,
					item.transportType,
				)
			}
			return false, nil
		}
	} else {
		// Recovery-child ownership can cover a contiguous ingress train before
		// the worker advances. If a predecessor failed or has not arrived here,
		// this future consumer cannot enter the RX-owned retained queue. Refuse
		// before eviction can withdraw an unrelated paid suffix or its ACK.
		if sequenceNumber > self.nextSequenceNumber && !item.head &&
			self.receiveQueue.lifetimeBudget && item.decodedOwner != nil &&
			receivePack.receiveMemoryOwned && receivePack.receiveConsumerData &&
			receivePack.ingressSequence == self &&
			item.memoryBudget != nil && item.memoryBudget == self.receiveBufferSettings.receiveHeadRecoveryBudget() {
			self.refuse(item)
			self.noteRefusedItem(item)
			return false, nil
		}
		if !self.receiveDeliveryFits(item) {
			self.refuse(item)
			return false, nil
		}
		// store only up to a max size in the receive queue.
		// an empty queue always admits at least one item (see CanAdd).
		// A predecessor of an acknowledged item was promised admission when
		// that item committed, and draws on the reservation made for it then.
		promised := self.holdPromised(sequenceNumber)
		canQueue := func(item *receiveItem) bool {
			if item.noBudget {
				return self.canHoldProtocolItem()
			}
			credit := self.holdPromiseCredit(promised)
			if item.memoryBudget == self.receiveQueue.budget && item.memoryBudget != nil {
				credit = addReceiveQueueByteCount(credit, item.QueueByteCount())
			}
			return self.receiveQueue.CanAddWithQueueByteCountAndCredit(
				item.MessageByteCount(),
				item.QueueByteCount(),
				self.receiveBufferSettings.ReceiveQueueMaxByteCount,
				credit,
			)
		}

		// THROUGHPUTFIX §37.20: what a full hold does with an arrival that is
		// earlier than what it holds.
		//
		// Two things had to be true at once and the first two policies each
		// had one of them.
		//
		// Drainage. The only way a full hold empties is the head arriving and
		// draining the contiguous run behind it. A middle gap — earlier than
		// held items but not the head — must be held, so a hold that refuses
		// it never extends its run, and what it does hold is whatever arrived
		// first, an arbitrary set in sequence order. Evicting the latest held
		// item to admit an earlier one is monotone: the highest held sequence
		// number only falls and what replaces it is earlier, so the hold
		// converges on the items adjacent to the delivery point and the runs
		// are long. Measured at a 6.4 times overrun, four runs each: evicting
		// completed two of four with 25,227 loss events, refusing none of four
		// with 53,509.
		//
		// Truth. An evicted item had been acknowledged, and a selective
		// acknowledgement does not release the item at the sender: it leases
		// it, and every resend path skips a marked item except the
		// acknowledgement-tail probe, which fires twice and then leaves the
		// sixty second timeout. So eviction buys drainage with a lie.
		//
		// Committed-prefix acknowledgement has both. Keep the hold
		// sequence-earliest exactly as eviction does, and acknowledge a held
		// item only once it can no longer be evicted. Below that boundary an
		// item is acknowledged and never discarded; above it the item is held
		// tentatively, unacknowledged, and evictable with nothing withdrawn.
		// Against a sender honouring the advertisement every held item commits
		// at once and this is today's behaviour exactly; against one that does
		// not, the cost is that sender's resends of tentative items rather
		// than a lease.
		if policy := self.receiveBufferSettings.ReceiveHoldPolicy; !item.noBudget && policy != ReceiveHoldRefuse {
			for !canQueue(item) {
				lastItem := self.lastDataHeldItem()
				if lastItem == nil ||
					lastItem.sequenceNumber <= receivePack.Pack.SequenceNumber {
					break
				}
				if policy == ReceiveHoldCommittedPrefix && lastItem.committed {
					// Only a promised predecessor reaches an acknowledged
					// item here, and its commitment reserved what the largest
					// held Pack would need. Arriving larger than that is the one
					// way in; refusing it would leave the delivery point behind
					// a gap only one exact-next retransmission at a time could
					// close, past the gap timeout. Withdraw the newest
					// acknowledgement instead, with its eviction notice, so the
					// sender resends it rather than leasing it.
					self.client.receiveQueueCommitShortfallCount.Add(1)
					if !self.receiveBufferSettings.EvictionNotice {
						// Without notices the withdrawal could not reach the
						// sender, which would lease a Pack that is gone until
						// its selective acknowledgement timeout. Keep the
						// acknowledgement and turn the arrival away: it is
						// the delivery point's next Pack once the gap below
						// it fills, and then lands on the direct path.
						break
					}
				}
				self.receiveQueue.RemoveByMessageId(lastItem.messageId)
				if lastItem.committed {
					self.client.receiveQueueEvictionCount.Add(1)
					self.client.receiveQueueEvictionByteCount.Add(
						uint64(max(lastItem.MessageByteCount(), 0)))
					// the sender was told this item arrived; tell it that it
					// did not survive (THROUGHPUTFIX §37.16)
					self.noteEviction(lastItem.sequenceNumber)
				} else {
					self.client.receiveQueueTentativeEvictionCount.Add(1)
					self.client.receiveQueueTentativeEvictionByteCount.Add(
						uint64(max(lastItem.MessageByteCount(), 0)))
					self.noteRefusedItem(lastItem)
				}
				lastItem.messagePoolReturn()
			}
		}

		// Acknowledging on admission first needs the repair escrow. Check it
		// before the item reserves: a direct or otherwise unpaid item can never
		// fund it, and a refusal after reserveHeldItem would leave that queue
		// reservation with no owner to release it. A paid RX owner that gets
		// its escrow is already charged, so reserveHeldItem cannot then fail.
		if canQueue(item) &&
			(item.noBudget || self.receiveBufferSettings.ReceiveHoldPolicy == ReceiveHoldCommittedPrefix || self.reserveReceiveHeldHeadRepair(item)) &&
			self.reserveHeldItem(item, promised) {
			// the largest frame seen is the conservative gap estimate:
			// over-counting commits fewer items and costs churn at the
			// boundary, under-counting commits an item that is later evicted,
			// which is the lie the policy exists to remove
			self.maxHeldByteCount = max(self.maxHeldByteCount, item.MessageByteCount())
			self.maxHeldQueueByteCount = max(self.maxHeldQueueByteCount, item.QueueByteCount())
			self.receiveQueue.Add(item)
			self.workerItem = nil
			self.adoptReceiveMemoryOwner(item)
			if self.receiveBufferSettings.ReceiveHoldPolicy == ReceiveHoldCommittedPrefix {
				unwrapped, transportType := item.unwrapped, item.transportType
				self.commitHeldPrefix()
				if self.receiveQueue.GetByMessageId(messageId) != item || !item.committed {
					// it gave way to those before it, or is kept without a promise
					self.ackWindow.turnedAway(sequenceNumber, unwrapped, transportType)
				}
				if self.receiveQueue.GetByMessageId(messageId) == item && !item.committed && !self.heldStaysTentative(item) && !self.heldLeavesRoom(item) {
					self.receiveQueue.RemoveByMessageId(messageId)
					self.client.receiveQueueTentativeEvictionCount.Add(1)
					self.client.receiveQueueTentativeEvictionByteCount.Add(uint64(max(item.MessageByteCount(), 0)))
					self.noteRefusedItem(item)
					item.messagePoolReturn()
					return false, nil
				}
			} else {
				item.committed = true
				self.sendAckAt(
					sequenceNumber,
					messageId,
					true,
					item.receiveTag(),
					item.unwrapped,
					item.transportType,
					item.receivedAtNanos,
				)
			}
			return true, nil
		} else {
			// Repair admission can refuse after acquiring legacy hold credit.
			// Physical decoded owners keep their claim until actual root return.
			item.releaseMemory()
			self.refuse(item)
			if self.log.V(1).Enabled() {
				self.log.Infof("[r]drop ack cannot queue %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
			}
			return false, nil
		}
	}
}

// commitHeldPrefix acknowledges every held item whose missing predecessors the
// hold can still admit, and only those (THROUGHPUTFIX §37.20).
//
// An item is evicted only by an earlier arrival at a full hold, so it is safe
// once every item missing below it could arrive and would be admitted. With
// the delivery point D and the held items in ascending order, the number
// missing below the i-th excludes both earlier held items and secured immediate
// protocol positions. Already delivered ordinals owe no DATA memory. The item
// commits when the last real predecessor, at the largest message held, passes the
// window test every arrival passes,
//
//	held bytes through i + missing_below(i) x maxMessageBytes < capacity
//
// and, on an exact shared budget, when the room of those missing below it
// (holdPromiseByteCount) can be reserved now. The prefix property follows: a
// later item's test covers every earlier one's predecessors.
//
// The boundary only rises as the head drains, and an item's acknowledgement is
// sent as it crosses. One second-order cost: a tentative item gives the sender
// no proving acknowledgement, so a gap just below the boundary recovers on the
// paced resend rather than on gap recovery. Bounded, and removed along with
// the rest by the receive advertisement.
//
// A commitment the shared budget refuses, though the window admits it, is
// funded from the newest tentative items above it (reclaimHeldTail), so a full
// root keeps the hold nearest the delivery point rather than leaving it
// unacknowledged with its gaps refused. Under a root cut, tentative items that
// cannot fund it are evicted all the same, and their bytes return to the root.
func (self *ReceiveSequence) commitHeldPrefix() {
	// The queue owns these items; the reusable slice only borrows pointers
	// during this scan. An item embeds its decoded packet owner, which may
	// otherwise stay rooted here after delivery, beyond the bounded free pool.
	// Paid bytes of tentative items evicted to fund a commitment, not yet
	// taken by the promise or the repair escrow (reclaimHeldTail).
	credit := ByteCount(0)
	defer func() {
		clear(self.heldScratch)
		self.heldScratch = self.heldScratch[:0]
		self.releaseHoldCredit(credit)
	}()
	frameByteCount := max(self.maxHeldByteCount, 1)

	// The whole hold commits together whenever the newest held item would
	// survive every gap below it filling, which is the ordinary case: a sender
	// honouring the advertisement never gives the hold more than it can take,
	// and a hold well under capacity has room for its gaps whatever the
	// sender does. Deciding that needs only the newest held item, the count
	// and the byte total, all of which the queue answers without a walk, and
	// it skips the sort the general case pays on every out-of-order arrival.
	heldCount, heldTotal := self.receiveQueue.QueueSize()
	if heldCount == 0 {
		self.settleHoldPromise(false, 0, 0)
		return
	}
	if newest := self.receiveQueue.PeekLast(); newest != nil && !self.heldStaysTentative(newest) {
		missing := self.heldDataMissingBelow(newest.sequenceNumber, heldCount-1)
		required := self.holdPromiseByteCount(missing)
		if self.holdPromiseFits(heldTotal, missing, frameByteCount) && self.reserveHoldPromise(required) {
			self.heldScratch = self.receiveQueue.UnorderedItems(self.heldScratch)
			complete := true
			for _, held := range self.heldScratch {
				if !held.committed && !self.heldStaysTentative(held) {
					if _, ok := self.receiveHeldHeadRepairLimit(held); !ok {
						complete = false
						break
					}
				}
			}
			if complete {
				for _, held := range self.heldScratch {
					if !held.committed && !self.heldStaysTentative(held) && !self.commitHeldItem(held) {
						complete = false
						break
					}
				}
			}
			if complete {
				self.settleHoldPromise(true, newest.sequenceNumber, required)
				return
			}
		}
	}

	// Walk the whole hold: an item committed on an earlier pass stays
	// committed, and the newest of them is the boundary the reservation serves.
	// When the shared budget, not the window, refuses a commitment, the newest
	// tentative items above it fund it (reclaimHeldTail): the hold keeps the
	// items nearest the delivery point, acknowledges them, and reserves for the
	// gaps below them, which a full root (the memory brake's cut) would
	// otherwise refuse until each became the head.
	self.heldScratch = self.receiveQueue.AscendingItems(self.heldScratch)
	heldItems := self.heldScratch
	heldByteCount := ByteCount(0)
	committing := true
	boundarySet := false
	boundary := uint64(0)
	boundaryMissing := int64(0)
	for i := 0; i < len(heldItems); i++ {
		held := heldItems[i]
		heldByteCount += held.MessageByteCount()
		missing := self.heldDataMissingBelow(held.sequenceNumber, i)
		if committing && !held.committed && !self.heldStaysTentative(held) {
			required := self.holdPromiseByteCount(missing)
			commit := func() bool {
				return self.reserveHoldPromiseFrom(required, &credit) && self.commitHeldItemFrom(held, &credit)
			}
			if !self.holdPromiseFits(heldByteCount, missing, frameByteCount) {
				committing = false
			} else if !commit() {
				evicted := self.reclaimHeldTail(heldItems[i+1:], held, required, &credit)
				heldItems = heldItems[:len(heldItems)-evicted]
				committing = 0 < evicted && commit()
			}
		}
		if held.committed {
			boundarySet, boundary, boundaryMissing = true, held.sequenceNumber, missing
		}
	}
	self.settleHoldPromise(boundarySet, boundary, self.holdPromiseByteCount(boundaryMissing))
}

// heldStaysTentative reports whether a held item is only acknowledged at its
// turn. An exact budget acknowledges what paid for its custody, and a protocol
// item pays nothing. DATA pressure never evicts one either (lastDataHeldItem),
// so it is present, not missing, for the items behind it: commitHeldPrefix
// passes over it, or one held control would leave all DATA behind it
// unacknowledged until the hole below it closes.
func (self *ReceiveSequence) heldStaysTentative(held *receiveItem) bool {
	return held.noBudget && !held.committed && held.ack && !held.head &&
		self.receiveQueue.lifetimeBudget && self.receiveQueue.budget != nil
}

// Acknowledges one held item as it crosses the boundary.
func (self *ReceiveSequence) commitHeldItem(held *receiveItem) bool {
	return self.commitHeldItemFrom(held, nil)
}

// As commitHeldItem, its repair escrow drawing first on credit (reclaimHeldTail).
func (self *ReceiveSequence) commitHeldItemFrom(held *receiveItem, credit *ByteCount) bool {
	if !self.reserveReceiveHeldHeadRepairFrom(held, credit) {
		return false
	}
	held.committed = true
	self.client.receiveQueueCommitCount.Add(1)
	self.sendAckAt(
		held.sequenceNumber,
		held.messageId,
		true,
		held.receiveTag(),
		held.unwrapped,
		held.transportType,
		held.receivedAtNanos,
	)
	return true
}

func (self *ReceiveSequence) receiveNack(receivePack *ReceivePack) (bool, error) {
	if receivePack.Pack.DeliverImmediately {
		// Immediate is reliable; a malformed combination cannot borrow the
		// separate NoAck dispatch path or lose receipt/dedup authority.
		return false, nil
	}

	receiveTime := time.Now()

	sequenceNumber := receivePack.Pack.SequenceNumber
	// var contractId *Id
	// if self.receiveContract != nil {
	// 	contractId = &self.receiveContract.contractId
	// }
	messageId, err := IdFromBytes(receivePack.Pack.MessageId)
	if err != nil {
		return false, errors.New("Bad message_id")
	}

	contractId, err := receivePackContractId(receivePack.Pack)
	if err != nil {
		return false, err
	}

	if contractId == nil && !self.receiveBufferSettings.AllowLegacyNack {
		self.log.Infof("[r]drop nack required contract id %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
		return false, nil
	}

	var item *receiveItem
	if receivePack.decodedOwner != nil {
		item = &receivePack.decodedOwner.receiveItem
	} else {
		item = &receiveItem{}
	}
	queueByteCount := receivePack.MessageByteCount
	if self.receiveBufferSettings.ReceiveQueueRetainedByteAccounting {
		queueByteCount = receivePack.receiveQueueByteCount()
	}
	// Classification may inspect the root-owned repair identity; do it before locking that root.
	noBudget := protocolOnlyReceivePack(receivePack)
	paidBudget, paidBytes, paidHeadRun := item.memoryBudget, item.queueByteCount, item.headRun
	if paidBudget != nil {
		queueByteCount = paidBytes
		paidBudget.admissionRoot().admissionLock.Lock()
	}
	*item = receiveItem{
		transferItem: transferItem{
			memoryBudget:     paidBudget,
			messageId:        messageId,
			sequenceNumber:   sequenceNumber,
			messageByteCount: receivePack.MessageByteCount,
			queueByteCount:   queueByteCount,
		},
		contractId:            contractId,
		receiveTime:           receiveTime,
		receivedAtNanos:       receivePack.receivedAtNanos,
		frames:                receivePack.Pack.Frames,
		contractFrame:         receivePack.Pack.ContractFrame,
		contractAhead:         receivePack.Pack.ContractAhead,
		noBudget:              noBudget,
		deliverImmediately:    receivePack.Pack.DeliverImmediately,
		connectRace:           receivePack.Pack.ConnectRace,
		queuedOpeningFeedback: receivePack.Pack.QueuedOpeningFeedback,
		receiveCallback:       receivePack.ReceiveCallback,
		head:                  receivePack.Pack.Head,
		ack:                   !receivePack.Pack.Nack,
		tagSendTime:           receivePack.Pack.GetTag().GetSendTime(),
		tagSet:                receivePack.Pack.Tag != nil,
		inUse:                 receivePack.decodedOwner != nil,
		decodedOwner:          receivePack.decodedOwner,
		transferFrameBytes:    receivePack.TransferFrameBytes,
		transportType:         receivePack.TransportType,
		// nack items send no ack, so `unwrapped` was historically unused here;
		// the EncryptionModeRequired receive gate in `receiveHead` now reads it
		// to refuse plaintext application frames on this path too
		unwrapped:        receivePack.Unwrapped,
		headRun:          paidHeadRun,
		countedByteCount: item.countedByteCount,
	}

	if paidBudget != nil {
		paidBudget.admissionRoot().admissionLock.Unlock()
	}
	if self.workerPack == receivePack {
		self.workerPack, self.workerItem = nil, item
	}

	if err := self.registerContracts(item); err != nil {
		self.log.Errorf("[r]%s<-%s s(%s) nack could not register contracts = %s\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, err)
		return false, err
	}

	if contractId != nil {
		if _, ok := self.openReceiveContracts[*contractId]; !ok {
			// FILLFRACTION.md. This is where a no-acknowledgement Pack that
			// overtakes its contract's acknowledged introduction is lost: it
			// names a contract this receiver does not hold yet, and nothing
			// retries it. That is why a sender never puts no-acknowledgement
			// traffic on a contract the receiver has not acknowledged. While
			// the next contract is introduced, the sender keeps that traffic in
			// the headroom of the previous contract, which this receiver still
			// holds (see setContract).
			// TestAReceiverDropsANoAckThatOvertakesItsContractUnlessThePredecessorHasHeadroom.
			//
			// Fixed-size identities distinguish a wrong contract reference from
			// an empty or split receive lane without dumping signed proof bytes.
			currentContractId := Id{}
			if self.receiveContract != nil {
				currentContractId = self.receiveContract.contractId
			}
			self.log.Infof("[r]drop nack contract mismatch %s<-%s s(%s) sequence=%s role=%s encryption_companion=%t force_stream=%t companion_contract=%t logical_lane=%d contract=%s current_contract=%s open_contracts=%d next_sequence=%d unwrapped=%t\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, self.sequenceId, self.encryptionRole, self.encryptionCompanion, self.transferKey.ForceStream, self.transferKey.CompanionContract, self.transferKey.LogicalLane, *contractId, currentContractId, len(self.openReceiveContracts), self.nextSequenceNumber, receivePack.Unwrapped)
			return false, nil
		}
	}

	if self.updateContract(item) {
		self.adoptReceiveMemoryOwner(item)
		self.receiveHead(item)
		return true, nil
	} else {
		// no valid contract
		// drop the message. since this is a nack it will not block the sequence
		self.log.Infof("[r]drop nack no contract %s<-%s s(%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
		return false, nil
	}
}

// Extracts a platform-authenticated local stream without changing the
// end-to-end callback source. A mismatched contract cannot describe the
// observed relationship.
func receiveContractStreamId(
	source TransferPath,
	clientId Id,
	receiveContract *sequenceContract,
) Id {
	if receiveContract == nil ||
		receiveContract.path.StreamId == (Id{}) ||
		receiveContract.path.SourceId != source.SourceId ||
		receiveContract.path.DestinationId != clientId {
		return Id{}
	}
	return receiveContract.path.StreamId
}

func (self *ReceiveSequence) receiveHead(item *receiveItem) {
	if self.log.V(1).Enabled() {
		frameMessageTypes := []string{}
		for _, frame := range item.frames {
			frameMessageTypes = append(frameMessageTypes, fmt.Sprintf("%v", frame.MessageType))
		}
		frameMessageTypesStr := strings.Join(frameMessageTypes, ", ")
		if item.ack {
			self.log.Infof("[r]head %d (%s) %s<-%s s(%s)\n", item.sequenceNumber, frameMessageTypesStr, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
		} else {
			self.log.Infof("[r]head nack (%s) %s<-%s s(%s)\n", frameMessageTypesStr, self.client.ClientTag(), self.source.SourceId, self.source.StreamId)
		}
	}
	self.peerAudit.Update(func(a *PeerAudit) {
		a.received(item.messageByteCount)
	})
	var peer Peer

	if item.contractId != nil {
		receiveContract := self.openReceiveContracts[*item.contractId]
		receiveContract.ack(item.messageByteCount)
		peer = Peer{
			ProvideMode:   receiveContract.provideMode,
			Roles:         receiveContract.roles,
			Principal:     receiveContract.principal,
			TransferKey:   self.transferKey,
			TransportType: item.transportType,
			aheadOfGap:    item.aheadOfGap,
		}
	} else {
		// no contract peers are considered in network
		peer = Peer{
			ProvideMode:   protocol.ProvideMode_Network,
			TransferKey:   self.transferKey,
			TransportType: item.transportType,
			aheadOfGap:    item.aheadOfGap,
		}
	}
	if item.ack {
		if item.aheadOfGap && self.reliableReceiveToken == nil {
			self.reliableReceiveToken = new(byte)
		}
		peer.reliableReceiveToken = self.reliableReceiveToken
	}
	// EncryptedControl frames are routed into the per-peer session instead
	// of bubbling up to the receive callback. They carry the TLS handshake
	// bytes that bootstrap the per-peer cipher; the application shouldn't
	// see them.
	appFrames := item.frames
	if self.session != nil {
		appFrames = self.deliverEncryptedControlFrames(item.frames)
		if item.unwrapped && 0 < len(appFrames) && self.session.RequireEncryption() {
			// Fail-closed receive gate (EncryptionModeRequired): a plaintext
			// application frame from a peer for which a session is expected is
			// never delivered to the application — closing the downgrade where
			// a peer or on-path attacker strips the wrap and the receiver
			// accepts the plaintext. The item still advances the sequence and
			// is acked (ack-and-discard): withholding the ack would gap the
			// strictly-ordered sequence and starve handshake controls queued
			// behind the gap, wedging both sides. The handshake controls
			// themselves were already routed to the session above; the peer
			// audit records the policy violation.
			if self.log.V(1).Enabled() {
				self.log.Infof(
					"[r]%s<-%s s(%s) discarded %d plaintext application frame(s) (encryption required)\n",
					self.client.ClientTag(), self.source.SourceId, self.source.StreamId, len(appFrames),
				)
			}
			self.peerAudit.Update(func(a *PeerAudit) {
				a.badMessage(item.messageByteCount)
			})
			self.session.NotifyRequiredReceiveDiscarded(
				"plaintext application frames discarded",
			)
			appFrames = nil
		}
	}

	// buffer for a combined dispatch: a Peer identity change (contract
	// rotation) is a batch boundary because one callback carries one peer,
	// and so is a change between ordered and ahead-of-gap delivery
	peerEqual := func(a Peer, b Peer) bool {
		return a.ProvideMode == b.ProvideMode &&
			a.Principal == b.Principal &&
			a.TransferKey == b.TransferKey &&
			a.TransportType == b.TransportType &&
			a.aheadOfGap == b.aheadOfGap &&
			slices.Equal(a.Roles, b.Roles)
	}
	if 0 < len(self.deliverItems) {
		if !peerEqual(peer, self.deliverPeer) {
			self.flushDeliver()
		} else if peer.reliableReceiveToken != self.deliverPeer.reliableReceiveToken {
			// Preserve the existing burst boundaries. A mixed callback cannot
			// attest that a particular frame came from its reliable items.
			peer.reliableReceiveToken = nil
		}
	}
	self.deliverPeer = peer
	item.deliverFrameCount = int32(len(appFrames))
	item.deliverFrameCountSet = true
	self.deliverItems = append(self.deliverItems, item)
	self.workerItem = nil
	self.deliverFrames = append(self.deliverFrames, appFrames...)
	if hook := self.receiveBufferSettings.receiveOwnerStageForTest; hook != nil {
		hook(self, item.decodedOwner, "head_buffered")
	}
	if receiveDeliverBatchMaxFrames <= len(self.deliverFrames) ||
		receiveDeliverBatchMaxItems <= len(self.deliverItems) {
		self.flushDeliver()
	}
}

// flushDeliver dispatches the buffered head items' app frames in one receive
// callback, then publishes their acks in one compressor update
// (deliver-before-ack, as the per-item path did) and returns their pool
// buffers. The batch is taken out of the sequence
// fields BEFORE the callback runs. Client.receive isolates each registered
// application callback panic; this guard covers a failure in that internal
// dispatcher itself. Such a failure loses the un-acked batch so the sender can
// resend it, instead of letting the exit-path flush re-deliver a partially
// dispatched batch or ack frames whose dispatch failed.
func (self *ReceiveSequence) flushDeliver() {
	if len(self.deliverItems) == 0 {
		return
	}
	items := slices.Clone(self.deliverItems)
	frames := slices.Clone(self.deliverFrames)
	peer := self.deliverPeer
	progressObserver := self.receiveBufferSettings.ProgressObserver
	var progress TransferProgressEvent
	if progressObserver != nil {
		first := items[0]
		progress = beginTransferProgress(progressObserver, TransferProgressEvent{
			Stage: "deliver_begin", ClientId: self.client.ClientId(), PeerId: self.source.SourceId,
			SequenceId: self.sequenceId, MessageId: first.messageId, SequenceNumber: first.sequenceNumber,
			NoAck: !first.ack, TransportType: first.transportType, ByteCount: int(MessageByteCount(frames)),
		}, nil)
	}
	clear(self.deliverItems)
	self.deliverItems = self.deliverItems[:0]
	clear(self.deliverFrames)
	self.deliverFrames = self.deliverFrames[:0]
	if self.keyHistoryDeliveryRefused || 0 < len(frames) && self.session != nil && !self.session.admitInboundApplication() {
		for _, item := range items {
			self.discardUnadmittedApplication(item)
		}
		if self.deliveryQueue != nil {
			self.deliveryQueue.cancel()
		}
		endTransferProgress(progressObserver, progress, "deliver_end", false, errInboundKeyHistoryBlocked)
		return
	}
	if self.needsDeliveryReceipts(items, frames) {
		self.flushDeliveryReceipts(items, frames, peer)
		endTransferProgress(progressObserver, progress, "deliver_end", true, nil)
		return
	}

	// pool buffers return exactly once even when the callback panics
	defer func() {
		for _, item := range items {
			item.messagePoolReturn()
		}
	}()

	if 0 < len(frames) {
		// all items of one sequence share the client's receive callback
		items[0].receiveCallback(
			self.source,
			frames,
			peer,
		)
	}
	endTransferProgress(progressObserver, progress, "deliver_end", true, nil)
	if ackLineageTraceEnabled && progressObserver != nil {
		for _, item := range items {
			// Batch events name only the first item. Preserve each identity
			// after callback return, before cumulative ACK compression.
			beginTransferProgress(progressObserver, TransferProgressEvent{
				Stage: "deliver_item", ClientId: self.client.ClientId(), PeerId: self.source.SourceId,
				SequenceId: self.sequenceId, MessageId: item.messageId, SequenceNumber: item.sequenceNumber,
				NoAck: !item.ack, TransportType: item.transportType, ByteCount: int(item.messageByteCount), Success: true,
			}, nil)
		}
	}
	if !slices.ContainsFunc(items, func(item *receiveItem) bool { return item.ack }) {
		return
	}
	// The callback delivered the whole batch. The ACK worker drains
	// concurrently, so publish it at once: a hole filled by this batch is
	// acknowledged at its last item, never by a stale intermediate head.
	self.ackWindow.UpdateDeliveredPrefix(func() {
		for _, item := range items {
			if item.ack {
				self.ackWindow.updateDeliveredWithLock(sequenceAck{
					receivedAtNanos:                  item.receivedAtNanos,
					sequenceNumber:                   item.sequenceNumber,
					messageId:                        item.messageId,
					tag:                              item.receiveTag(),
					compactContractRecoverySupported: true,
					unwrapped:                        item.unwrapped,
					transportType:                    item.transportType,
				}, item.messageByteCount)
				self.immediateHistory.noteCumulative(sequenceAck{sequenceNumber: item.sequenceNumber, messageId: item.messageId, tag: item.receiveTag(), unwrapped: item.unwrapped, transportType: item.transportType})
			}
		}
	})
}

// Takes an undispatched item's ownership after identity admission closes.
// Retire only this sequence: its advanced head must never acknowledge the
// refused data. Withdraw any held lease before releasing roots/reservations;
// a pending history may later admit the sender's retry on a replacement worker.
func (self *ReceiveSequence) discardUnadmittedApplication(item *receiveItem) {
	self.keyHistoryDeliveryRefused = true
	self.cancel()
	self.discardReceiveDeliveryAdmission(item)
	if item.committed && self.receiveBufferSettings.EvictionNotice {
		self.client.receiveQueueExitWithdrawCount.Add(1)
		self.noteEviction(item.sequenceNumber)
	}
	self.client.receiveQueueDropCount.Add(1)
	self.client.receiveQueueDropByteCount.Add(uint64(max(item.messageByteCount, 0)))
	item.messagePoolReturn()
}

// deliverEncryptedControlFrames splits an incoming Pack's frames: any
// `TransferEncryptedControl` frames are decoded and routed into the per-peer
// session of the complement of the sender's role (a client-role control —
// the peer's ClientHello — drives our server session, and vice versa),
// creating that session if needed. The remaining application frames are
// returned for delivery to the receive callback.
func (self *ReceiveSequence) deliverEncryptedControlFrames(frames []*protocol.Frame) []*protocol.Frame {
	var passthrough []*protocol.Frame
	for _, frame := range frames {
		if frame == nil {
			continue
		}
		if frame.MessageType != protocol.MessageType_TransferEncryptedControl {
			passthrough = append(passthrough, frame)
			continue
		}
		if self.client == nil || self.client.encryptionSessionManager == nil {
			continue
		}
		ec := &protocol.EncryptedControl{}
		if err := ProtoUnmarshal(frame.MessageBytes, ec); err != nil {
			if self.log.V(1).Enabled() {
				self.log.Infof("[r]%s<-%s bad encrypted control = %s\n", self.client.ClientTag(), self.source.SourceId, err)
			}
			continue
		}
		senderRole, ok := sequenceTlsRoleFromProtobuf(ec.SessionRole)
		if !ok {
			if self.log.V(1).Enabled() {
				self.log.Infof("[r]%s<-%s encrypted control with no session role — dropped\n", self.client.ClientTag(), self.source.SourceId)
			}
			continue
		}
		self.client.encryptionSessionManager.DeliverEncryptedControl(self.source.SourceId, senderRole.complement(), ec)
	}
	return passthrough
}

// Checks a contract's bytes for this sequence and reads them. It has no other
// effect: the caller decides what a failure means. The message is nil when the
// bytes are not a contract at all.
func (self *ReceiveSequence) verifyReceiveContract(contractFrame *protocol.Frame) (*protocol.Contract, *sequenceContract, error) {
	contract := &protocol.Contract{}
	if err := ProtoUnmarshal(contractFrame.MessageBytes, contract); err != nil {
		return nil, nil, err
	}
	// check the hmac with the local provider secret key
	if !self.client.ContractManager().Verify(
		contract.StoredContractHmac,
		contract.StoredContractBytes,
		contract.ProvideMode) {
		return contract, nil, errReceiveContractVerification
	}
	receiveContract, err := newSequenceContract(
		self.log,
		"r",
		contract,
		self.receiveBufferSettings.MinMessageByteCount,
		1.0,
	)
	if err != nil {
		return contract, nil, err
	}
	receiveContract.platformClock = self.client.PlatformClock()
	if receiveContract.path.SourceId != self.source.SourceId ||
		receiveContract.path.DestinationId != self.client.ClientId() {
		return contract, nil, errReceiveContractPath
	}
	receiveContract.verifiedReceiveProof = sha256.Sum256(contractFrame.MessageBytes)
	receiveContract.verifiedReceiveProofSet = true
	return contract, receiveContract, nil
}

func (self *ReceiveSequence) registerContracts(item *receiveItem) error {
	if item.contractFrame == nil {
		return nil
	}

	contract, nextReceiveContract, err := self.verifyReceiveContract(item.contractFrame)
	if err != nil {
		self.rejectRetransmits = true
		if contract == nil {
			// bad message
			// close sequence
			self.peerAudit.Update(func(a *PeerAudit) {
				a.badMessage(item.messageByteCount)
			})
			return err
		}
		if errors.Is(err, errReceiveContractVerification) {
			self.log.Errorf("[r]%s<-%s s(%s) exit contract verification failed (%s)\n", self.client.ClientTag(), self.source.SourceId, self.source.StreamId, contract.ProvideMode)
			// Close only a stream authenticated by the last verified contract. The
			// callback source is a local mask, and the failing bytes are untrusted;
			// neither may name a stream to tear down.
			verifiedStreamId := receiveContractStreamId(
				self.source,
				self.client.ClientId(),
				self.receiveContract,
			)
			if self.client.streamManager != nil && verifiedStreamId != (Id{}) {
				self.client.streamManager.streamBuffer.CloseStream(verifiedStreamId)
			}
		}
		// bad contract
		// close sequence
		self.peerAudit.Update(func(a *PeerAudit) {
			a.badContract()
		})
		return err
	}
	// A valid signature cannot extend its signed admission deadline. Late
	// traffic is refused without treating an ordinary expiry as a trust fault.
	if nextReceiveContract.expired() {
		if item.contractAhead {
			// Ignore stale successor metadata. The enclosing control Pack
			// still needs an unexpired current contract for its own debit.
			return nil
		}
		return errContractExpired
	}

	// THROUGHPUTFIX §39.1. An announced successor is verified exactly as an
	// opening contract is — the same hmac, the same path check above — and
	// then stored without becoming current. Switching here would charge the
	// current contract's Packs to the successor: an acknowledged Pack carries
	// no contract id, so every Pack still in flight under the old contract
	// would resolve to whatever `receiveContract` points at.
	//
	// The switch happens where it happens today, when the first Pack under the
	// new contract arrives carrying its frame and reaches `setContract`, whose
	// early path finds the id already open and makes it current.
	if item.contractAhead {
		if err := self.registerContractAhead(nextReceiveContract); err != nil {
			if errors.Is(err, errContractExpired) {
				return nil
			}
			self.rejectRetransmits = true
			self.peerAudit.Update(func(a *PeerAudit) {
				a.badContract()
			})
			return err
		}
		return nil
	}
	if err := self.setContract(nextReceiveContract); err != nil {
		if errors.Is(err, errContractExpired) {
			return err
		}
		self.rejectRetransmits = true
		// the next contract has already been used
		// bad contract
		// close sequence
		self.peerAudit.Update(func(a *PeerAudit) {
			a.badContract()
		})
		return err
	}
	self.noteStreamForwardingIntroduction(item, nextReceiveContract, contract.StreamForwardingOffer)
	verifiedStreamId := receiveContractStreamId(
		self.source,
		self.client.ClientId(),
		self.receiveContract,
	)
	self.peerAudit.SetStreamId(verifiedStreamId)
	if self.client.streamManager != nil && verifiedStreamId != (Id{}) {
		self.client.streamManager.authenticateStreamDestination(
			verifiedStreamId,
			self.source.SourceId,
		)
	}

	// This contract verified against this client's own Network provider
	// secret key, so it authenticates the sender as a same-network endpoint.
	// The platform's peer list can never name this id — it belongs to an
	// ephemeral window client, and only top-level clients are registered as
	// peers — so this is the sole authenticated witness that lets provider
	// stream policy admit the peer's P2P stream. Reported here rather than
	// from `receiveHead`, which labels no-contract receives Network without
	// any such proof.
	if contract.ProvideMode == protocol.ProvideMode_Network &&
		self.client.streamManager != nil {
		self.client.streamManager.NetworkPeerWindowClientAuthenticated(self.source.SourceId)
	}

	return nil
}

// Stores a verified successor contract without making it current
// (THROUGHPUTFIX §39.1). Its stats are registered here rather than at the
// switch, because the switch takes `setContract`'s early path, which only
// moves the pointer: a contract opened here and never registered would carry
// its whole life without appearing as an open contract anywhere.
func (self *ReceiveSequence) registerContractAhead(
	aheadReceiveContract *sequenceContract,
) error {
	if aheadReceiveContract.expired() {
		return errContractExpired
	}
	if existing, ok := self.openReceiveContracts[aheadReceiveContract.contractId]; ok {
		if existing.expired() {
			return errContractExpired
		}
		// a retransmitted announcement: idempotent, and the stored contract
		// keeps whatever it has already accounted
		if existing != aheadReceiveContract {
			return nil
		}
		return nil
	}
	if aheadReceiveContract.contractId == self.earlyContractId {
		// read ahead of this turn, and finished with since then
		return nil
	}
	aheadReceiveContract.announced = true
	self.openReceiveContracts[aheadReceiveContract.contractId] = aheadReceiveContract
	self.contractHolders.hold(aheadReceiveContract.contractId, self)
	aheadReceiveContract.statsEntry = self.client.ContractManager().registerContractStats(
		aheadReceiveContract.contractId,
		true,
		false,
		aheadReceiveContract.path,
		aheadReceiveContract.transferByteCount,
	)
	return nil
}

func (self *ReceiveSequence) setContract(nextReceiveContract *sequenceContract) error {
	if nextReceiveContract.expired() {
		return errContractExpired
	}
	// contract already set
	if self.receiveContract != nil && self.receiveContract.contractId == nextReceiveContract.contractId {
		if self.receiveContract.expired() {
			return errContractExpired
		}
		return nil
	}

	if receiveContract, ok := self.openReceiveContracts[nextReceiveContract.contractId]; ok {
		if receiveContract.expired() {
			return errContractExpired
		}
		// switch to the current contract
		superseded := self.receiveContract
		receiveContract.announced = false
		self.receiveContract = receiveContract
		self.updateContractWriterAlias()
		// A contract announced ahead reaches this path rather than the one
		// below, so the predecessor's stats close here too. Without this a
		// pipelined sequence would show every contract it has ever used as
		// open (THROUGHPUTFIX §39.1).
		if superseded != nil && superseded != receiveContract {
			self.client.ContractManager().closeContractStats(superseded.contractId)
		}
		self.trimReceiveContracts()
		return nil
	}

	// FILLFRACTION.md. A superseded contract stays in `openReceiveContracts`,
	// and admits up to its signed size, after the switch on either path above.
	// That is what lets the sender keep no-acknowledgement traffic in the
	// predecessor's headroom while it introduces the successor. Those Packs
	// may arrive here before or after the successor's acknowledged
	// introduction, and either way they are accepted under the contract they
	// name. Receivers have kept this window (MaxOpenReceiveContract) since
	// 2024. TestNoAckRidesThePredecessorsHeadroomThroughADelayedContractIntroduction.
	//
	// a genuinely new (typically larger) contract supersedes the current one.
	// Close the superseded contract's STATS now so it stops showing as an open
	// contract, mirroring the send side, which closes a drained predecessor in
	// `ackItem`. This is a stats-only close, NOT a wire-level CloseContract: the
	// superseded contract stays in `openReceiveContracts` for the sender's
	// resend/reorder window (see MaxOpenReceiveContract), and the overflow trim
	// below does the real close once the buffer fills. Without this, up to
	// MaxOpenReceiveContract exhausted receive contracts linger open forever
	// under continuous traffic (the sequence never ends and the trim never
	// triggers at <= the buffer size), accumulating in the UI.
	superseded := self.receiveContract

	self.openReceiveContracts[nextReceiveContract.contractId] = nextReceiveContract
	self.contractHolders.hold(nextReceiveContract.contractId, self)
	self.receiveContract = nextReceiveContract
	self.updateContractWriterAlias()
	// the receive side does not know companion-ness (the wire contract does not
	// carry it). listeners pair contracts to companions with the peer client id
	nextReceiveContract.statsEntry = self.client.ContractManager().registerContractStats(
		nextReceiveContract.contractId,
		true,
		false,
		nextReceiveContract.path,
		nextReceiveContract.transferByteCount,
	)

	if superseded != nil {
		self.client.ContractManager().closeContractStats(superseded.contractId)
	}

	self.trimReceiveContracts()
	return nil
}

// Announced successors also need the existing retirement window when activated.
// Keep the current contract and any newer accepted announcements: activation
// may retire predecessors, but must not close a successor before its first use.
// An excess of not-yet-activated announcements can still exceed the window.
func (self *ReceiveSequence) trimReceiveContracts() {
	if d := len(self.openReceiveContracts) - self.receiveBufferSettings.MaxOpenReceiveContract; 0 < d {
		// remove the least recently added
		orderedReceiveContracts := slices.Collect(maps.Values(self.openReceiveContracts))
		// ascending where earliest created are first
		slices.SortFunc(orderedReceiveContracts, func(a *sequenceContract, b *sequenceContract) int {
			return a.localId.Cmp(b.localId)
		})
		for _, receiveContract := range orderedReceiveContracts[:d] {
			if receiveContract.localId.Cmp(self.receiveContract.localId) < 0 {
				self.client.ContractManager().CloseContract(
					receiveContract.contractId,
					receiveContract.ackedByteCount,
					receiveContract.unackedByteCount,
				)
				delete(self.openReceiveContracts, receiveContract.contractId)
				self.contractHolders.release(receiveContract.contractId, self)
			}
		}
	}
}

// Tracks the verified stream that can carry destination-only ACK traffic back
// to the final source. Contract rotation replaces the shared reference.
func (self *ReceiveSequence) updateContractWriterAlias() {
	streamId := receiveContractStreamId(
		self.source,
		self.client.ClientId(),
		self.receiveContract,
	)
	alias := TransferPath{}
	if streamId != (Id{}) {
		alias = StreamId(streamId)
	}
	if self.contractWriterAlias == alias {
		return
	}
	self.closeContractWriterAlias()
	if alias != (TransferPath{}) && self.source.SourceId != ControlId {
		self.removeContractWriterAlias = self.client.RouteManager().AddWriterDestinationAlias(
			DestinationId(self.source.SourceId),
			alias,
		)
		self.contractWriterAlias = alias
	}
}

// Releases the shared ACK route after the final ACK worker has drained.
func (self *ReceiveSequence) closeContractWriterAlias() {
	if self.removeContractWriterAlias != nil {
		self.removeContractWriterAlias()
		self.removeContractWriterAlias = nil
	}
	self.contractWriterAlias = TransferPath{}
}

func (self *ReceiveSequence) updateContract(item *receiveItem) bool {
	// always use a contract if present
	// the sender may send contracts even if `receiveNoContract` is set locally
	if item.contractId != nil {
		if receiveContract, ok := self.openReceiveContracts[*item.contractId]; ok {
			if receiveContract.expired() {
				return false
			}
			if receiveContract.update(item.messageByteCount) {
				return true
			}
		}
	} else if self.receiveContract != nil {
		if self.receiveContract.expired() {
			return false
		}
		if self.receiveContract.update(item.messageByteCount) {
			item.contractId = &self.receiveContract.contractId
			return true
		}
	}
	// `receiveNoContract` is a mutual configuration
	// both sides must configure themselves to require no contract from each other
	if self.client.ContractManager().ReceiveNoContract(self.source.SourceId) {
		return true
	}
	return false
}

func (self *ReceiveSequence) Close() {
	self.cancel()
	self.closeProtocolPacks()

	func() {
		self.packMutex.Lock()
		defer self.packMutex.Unlock()
		if self.packTimer != nil {
			self.packTimer.Stop()
		}
		close(self.packs)
	}()

	// drain the channel
	func() {
		for {
			select {
			case receivePack, ok := <-self.packs:
				if !ok {
					return
				}
				self.releasePackQueue(receivePack)
				receivePack.messagePoolReturn()
			default:
				return
			}
		}
	}()
}

func (self *ReceiveSequence) Cancel() {
	self.cancel()
}

func (self *ReceiveSequence) WaitForExit() {
	select {
	case <-self.exit:
	}
}

type receiveItem struct {
	transferItem

	contractId *Id
	// Ingress is independent of the existing reorder-gap timeout clock.
	receivedAtNanos   int64
	receiveTime       time.Time
	frames            []*protocol.Frame
	deliverFrameCount int32
	// What a protocol Pack counts in its owner's countedBudget
	// (countReceiveMemory), or a data Pack in its sequence's head run (headRun).
	// Alive through both item rebuilds.
	countedByteCount uint32
	// Extra downstream ownership credit, separately added before any SACK.
	// Only this exact portion may move to the NAT while receive roots live.
	deliveryPrepaid    ByteCount
	contractFrame      *protocol.Frame
	receiveCallback    ReceiveFunction
	tagSendTime        uint64
	decodedOwner       *decodedPackOwner
	transferFrameBytes []byte
	transportType      TransportType
	immediateReceipt   *receiveDeliveryReceipt
	// Keep flags together: this item is embedded in every decodedPackOwner,
	// whose allocation must fit the fixed 1-KiB receive-budget charge.
	head                 bool
	deliverFrameCountSet bool
	deliveryPrepared     bool
	ack                  bool
	// The contract frame announces a successor rather than opening it
	// (THROUGHPUTFIX §39.1): it is verified and stored, and the sequence does
	// not switch to it.
	contractAhead         bool
	noBudget              bool
	deliverImmediately    bool
	connectRace           bool
	queuedOpeningFeedback bool
	// Immediate delivery handed this item over ahead of an undelivered
	// earlier ordinal; see Peer.aheadOfGap.
	aheadOfGap bool
	tagSet     bool
	// Promoted through decodedPackOwner: alive through both item rebuilds.
	inUse bool
	// committed is set once this held item has been selectively acknowledged,
	// which under the committed-prefix policy happens only when it can no
	// longer be evicted (THROUGHPUTFIX §37.20). A committed item is never
	// discarded.
	committed bool
	// unwrapped is true when the originating TransferFrame arrived on
	// the wire as plaintext (no outer encrypted wrap). Propagated into
	// the sequenceAck so the ack format mirrors the incoming pack.
	unwrapped bool
	// Physical prepayment for an unbound opening; the worker supplies all
	// proof authority and clears this ingress-only flag on adoption.
	receiveFreshOpening bool
	// In its sequence's head run: admitted past a root cut, or marked by its sender
	// as its next. What it took there (countedByteCount) counts in
	// receiveHoldPromise's headRunByteCount until it returns. Alive through both
	// item rebuilds.
	headRun bool
}

// Reconstruct the exact optional wire tag without retaining its seven padding
// bytes in every queued receive owner. Present-zero is distinct from missing.
func (self *receiveItem) receiveTag() sequenceTag {
	return sequenceTag{sendTime: self.tagSendTime, set: self.tagSet}
}

func (self *receiveItem) messagePoolReturn() {
	if receipt := self.immediateReceipt; receipt != nil {
		receipt.immediateHistory.complete(receipt.immediateRange, receipt.immediateToken, false)
	}
	// The decoded owner embeds this item and may be recycled by release().
	// Capture its claim first, then release only after all roots are returned.
	if budget := self.memoryBudget; budget != nil &&
		(self.decodedOwner == nil || !self.decodedOwner.receivePack.receiveMemoryOwned) {
		self.memoryBudget = nil
		defer budget.Release(self.queueByteCount)
	}
	// Like ReceivePack, the owned hot-path item is embedded in decodedOwner.
	// Return the independent outer frame before releasing the owner so this
	// method never touches storage that may already have been reused.
	transferFrameBytes := self.transferFrameBytes
	self.transferFrameBytes = nil
	if self.decodedOwner != nil {
		owner := self.decodedOwner
		self.decodedOwner = nil
		MessagePoolReturn(transferFrameBytes)
		owner.release()
		return
	}
	for _, frame := range self.frames {
		returnDecodedFrameMessageBytes(frame)
	}
	returnDecodedFrameMessageBytes(self.contractFrame)
	self.frames = nil
	self.contractFrame = nil
	MessagePoolReturn(transferFrameBytes)
}

// ordered by sequenceNumber
type receiveQueue = transferQueue[*receiveItem]

func newReceiveQueue(budget *TransferMemoryBudget, minByteCount ByteCount) *receiveQueue {
	queue := newTransferQueue[*receiveItem](func(a *receiveItem, b *receiveItem) int {
		if a.sequenceNumber < b.sequenceNumber {
			return -1
		} else if b.sequenceNumber < a.sequenceNumber {
			return 1
		} else {
			return 0
		}
	})
	queue.setBudget(budget, minByteCount)
	return queue
}

type sequenceTag struct {
	sendTime uint64
	set      bool
}

func sequenceTagFromProtocol(tag *protocol.Tag) sequenceTag {
	if tag == nil {
		return sequenceTag{}
	}
	// Retain only the wire value. A generated protobuf message contains
	// protoimpl.MessageState (including synchronization state) and must not be
	// copied through ACK-window values/snapshots. Tag currently has one field,
	// so this is also the minimal, lifetime-independent representation.
	return sequenceTag{sendTime: tag.SendTime, set: true}
}

func (tag *sequenceTag) protocol() *protocol.Tag {
	if tag == nil || !tag.set {
		return nil
	}
	return &protocol.Tag{SendTime: tag.sendTime}
}

type sequenceAck struct {
	// Sender windows keep ACK arrival Unix nanos. Receiver windows keep the
	// named Pack's client-relative monotonic ingress (elapsed nanos plus one).
	receivedAtNanos         int64
	sequenceNumber          uint64
	messageId               Id
	immediateSequenceNumber uint64
	tag                     sequenceTag
	// transportType is the carrier that delivered the packet covered by this
	// ACK. The receiver uses it only as reply affinity; it is not serialized.
	transportType                    TransportType
	missingContractId                Id
	connectedRaceResetPredecessors   *nativeConnectedRaceResetPredecessors
	connectedRaceReset               uint32
	selective                        bool
	deliveredImmediately             bool
	immediateSequenceNumberSet       bool
	contractMissing                  bool
	compactContractRecoverySupported bool
	// unwrapped is true when any pack covered by this ack arrived on
	// the wire as plaintext. The ack writer mirrors that state — a
	// plaintext-acked window emits a plaintext ack — so peers whose
	// ciphers haven't been established yet can read the ack. Cumulative
	// head acks or-in the bit across every absorbed lower ack.
	unwrapped bool
	// Sender-only: metadata was handled at physical confirmation/coalescing,
	// including rejected timing that must not fall back to legacy sampling.
	receiverTiming bool
	// Receiver-only: it goes out with all that is held (transfer_ack_grouped.go).
	grouped bool
	// Receiver-only: the message that a grouped one answers, whose tag it returns.
	arrivalSet bool
	arrival    uint64
}

type sequenceContract struct {
	log        Logger
	localId    Id
	tag        string
	contract   *protocol.Contract
	contractId Id
	// Receive-only fingerprint of a proof already verified for this contract.
	// It permits scalar pressure checks to recognize exact legacy repetitions.
	verifiedReceiveProof       [32]byte
	verifiedReceiveProofSet    bool
	transferByteCount          ByteCount
	effectiveTransferByteCount ByteCount
	provideMode                protocol.ProvideMode
	expirationTimeUnixMilli    *int64
	// the clock `expirationTimeUnixMilli`, a platform time, is judged on: the
	// owning sequence's client's (platform_clock.go). Nil is the device clock.
	platformClock *PlatformClock

	minUpdateByteCount ByteCount

	path TransferPath

	ackedByteCount   ByteCount
	unackedByteCount ByteCount
	// Receive side only: the sender announced the contract and has not made it
	// current here. Whatever ends this sequence, the sender can go on with it.
	announced bool
	// Timed-out sends remain unacknowledged for reporting, but no longer
	// own a retransmission that could keep an obsolete contract open.
	abandonedByteCount ByteCount
	// FILLFRACTION.md. The bytes charged to the headroom above
	// effectiveTransferByteCount, by no-acknowledgement Packs only, while the
	// next contract was being introduced. Counted apart from ordinary debits:
	// ordinary and fast-path debits stay within the effective size, and
	// headroom debits within the headroom, so together they never pass the
	// signed size. Send side only; owned by the sequence goroutine.
	noAckHeadroomByteCount ByteCount
	// Activated by the send owner on first NoAck snapshot publication. Every
	// later snapshot and ordinary debit reserves this same atomic headroom;
	// delayed caller accounting therefore cannot be spent by another owner.
	// The flag is loop-owned; callers see only the immutable atomic pointer.
	noAckBudgetPublished    bool
	noAckRemainingByteCount atomic.Int64
	// High bit retires admission; lower bits count accepted writers through
	// accounting settlement, including zero-byte writes.
	noAckWriterState atomic.Uint64
	// The room left, in the terms of `noAckRemainingByteCount`, at or below
	// which a caller's reservation wakes the owner to decide whether to
	// request this contract's successor; zero is disarmed. Callers' writes
	// are charged only on the owner's next pass, so without the wake a
	// sequence carrying nothing but no-acknowledgement Packs would not decide
	// until the contract refused a write. The owner arms it and the caller
	// that crosses it disarms it, so each arming wakes the owner once.
	successorCheckRemainingByteCount atomic.Int64

	// Set on the send side while this contract, announced ahead, holds its
	// opening reservation: one minimum message charged when it was announced
	// and released when it becomes current. Owned by the sequence goroutine.
	openingReserved bool

	// Set on the send side when this contract was announced ahead of its data
	// and the announcement was acknowledged (THROUGHPUTFIX §39.1). The
	// sequence initialises `sendContractAcked` from it when the contract
	// becomes current, so the switch costs no round trip and promotes nothing.
	acknowledgedAhead bool

	// when set, the sequence stores the used byte count here on each debit,
	// so ongoing contract usage can be reported to stats listeners
	// (see transfer_contract_stats.go)
	statsEntry *contractStatsEntry

	// Set on the send side only after a delivery Ack covers this contract's
	// complete proof and advertises explicit missing-state recovery.
	compactContractRecoverySupported bool

	// provideTlsCertificate is the PEM-encoded X.509 chain (leaf first)
	// that the destination committed to as its server TLS identity for
	// this contract. Empty when the destination did not publish a
	// certificate via `ContractManager.SetProvideTlsCertificate`. The
	// SendSequence uses this to verify the peer presented during the
	// per-peer TLS handshake against the platform-signed contract.
	provideTlsCertificate [][]byte
	// destinationClientPublicKey is the peer's 32-byte Ed25519
	// long-lived public identity key, as committed by the platform in
	// `Contract.destination_client_public_key`. The sender uses it to
	// (a) verify `destinationClientKeySignedTlsCertificate` against
	// `provideTlsCertificate` — only then is the cert chain admitted
	// to the per-peer session's trusted set — and (b) verify the
	// peer's post-handshake identity proof exchanged inside the per-
	// peer TLS session. Empty when the contract carries no key.
	destinationClientPublicKey []byte
	// destinationClientKeySignedTlsCertificate is the peer's Ed25519
	// signature over the canonical concatenation of every PEM block
	// in `provideTlsCertificate`. The signing key is the peer's
	// long-lived client identity key (private half held only by the
	// peer); the verifier is `destinationClientPublicKey`. Empty when
	// the contract carries no signature.
	destinationClientKeySignedTlsCertificate []byte

	// roles and principal are the source client's identity, sealed into the
	// platform-signed contract bytes. Honored only when the provide mode is
	// network; nil/empty for all other provide modes.
	roles     []string
	principal string
}

func newSequenceContract(log Logger, tag string, contract *protocol.Contract, minUpdateByteCount ByteCount, contractFillFraction float32) (*sequenceContract, error) {
	storedContract := &protocol.StoredContract{}
	err := ProtoUnmarshal(contract.StoredContractBytes, storedContract)
	if err != nil {
		return nil, err
	}

	contractId, err := IdFromBytes(storedContract.ContractId)
	if err != nil {
		return nil, err
	}

	path, err := TransferPathFromBytes(
		storedContract.SourceId,
		storedContract.DestinationId,
		storedContract.StreamId,
	)
	if err != nil {
		return nil, err
	}

	// The platform-signed `StoredContract.ProvideTlsCertificate` is the
	// authoritative cert commitment (signed under `storedContractHmac`); the
	// outer `Contract.ProvideTlsCertificate` is a convenience copy for
	// clients that don't unmarshal the stored bytes. Prefer the stored value;
	// fall back to the outer value only when the inner is missing.
	provideTlsCertificate := storedContract.ProvideTlsCertificate
	if len(provideTlsCertificate) == 0 && contract != nil {
		provideTlsCertificate = contract.ProvideTlsCertificate
	}

	// Same prefer-stored-fallback-to-outer convention for the destination's
	// client-identity public key and the destination's signature over the
	// cert chain (Option 1 of the long-lived-identity verification design).
	destinationClientPublicKey := storedContract.DestinationClientPublicKey
	if len(destinationClientPublicKey) == 0 && contract != nil {
		destinationClientPublicKey = contract.DestinationClientPublicKey
	}
	destinationClientKeySignedTlsCertificate := storedContract.DestinationClientKeySignedTlsCertificate
	if len(destinationClientKeySignedTlsCertificate) == 0 && contract != nil {
		destinationClientKeySignedTlsCertificate = contract.DestinationClientKeySignedTlsCertificate
	}

	// roles/principal live only in the signed stored bytes (no outer copy)
	// and apply only to network provide mode
	var roles []string
	var principal string
	if contract.ProvideMode == protocol.ProvideMode_Network {
		roles = storedContract.Roles
		principal = storedContract.Principal
	}

	return &sequenceContract{
		log:                                      log,
		localId:                                  NewId(),
		tag:                                      tag,
		contract:                                 contract,
		contractId:                               contractId,
		transferByteCount:                        ByteCount(storedContract.TransferByteCount),
		effectiveTransferByteCount:               ByteCount(float32(storedContract.TransferByteCount) * contractFillFraction),
		provideMode:                              contract.ProvideMode,
		expirationTimeUnixMilli:                  storedContract.ExpirationTimeUnixMilli,
		minUpdateByteCount:                       minUpdateByteCount,
		path:                                     path,
		ackedByteCount:                           ByteCount(0),
		unackedByteCount:                         ByteCount(0),
		provideTlsCertificate:                    provideTlsCertificate,
		destinationClientPublicKey:               destinationClientPublicKey,
		destinationClientKeySignedTlsCertificate: destinationClientKeySignedTlsCertificate,
		roles:                                    roles,
		principal:                                principal,
	}, nil
}

func (self *sequenceContract) update(byteCount ByteCount) bool {
	if self.expired() {
		return false
	}
	effectiveByteCount := max(self.minUpdateByteCount, byteCount)

	fits := self.ackedByteCount+self.unackedByteCount+effectiveByteCount <= self.effectiveTransferByteCount
	if fits && self.noAckBudgetPublished {
		fits = reserveNoAckContractBytes(&self.noAckRemainingByteCount, int64(effectiveByteCount))
	}
	if !fits {
		// doesn't fit in contract
		// if self.log.V(1).Enabled() {
		self.log.Infof(
			"[%s]debit contract %s failed +%d->%d (%d/%d total %.1f%% full)\n",
			self.tag,
			self.contractId,
			effectiveByteCount,
			self.ackedByteCount+self.unackedByteCount+effectiveByteCount,
			self.ackedByteCount+self.unackedByteCount,
			self.effectiveTransferByteCount,
			100.0*float32(self.ackedByteCount+self.unackedByteCount)/float32(self.effectiveTransferByteCount),
		)
		// }
		return false
	}
	self.unackedByteCount += effectiveByteCount
	if self.statsEntry != nil {
		self.statsEntry.updateUsedByteCount(self.ackedByteCount + self.unackedByteCount)
	}
	if self.log.V(1).Enabled() {
		self.log.Infof(
			"[%s]debit contract %s passed +%d->%d (%d/%d total %.1f%% full)\n",
			self.tag,
			self.contractId,
			effectiveByteCount,
			self.ackedByteCount+self.unackedByteCount,
			self.ackedByteCount+self.unackedByteCount,
			self.effectiveTransferByteCount,
			100.0*float32(self.ackedByteCount+self.unackedByteCount)/float32(self.effectiveTransferByteCount),
		)
	}
	return true
}

// canUpdate reports whether byteCount can be debited without mutating the
// contract. The send sequence uses it before coalescing queued Packs: a batch
// must not cross a contract boundary, because a newly attached contract frame
// can push an otherwise-small batch over the transport message limit.
func (self *sequenceContract) canUpdate(byteCount ByteCount) bool {
	effectiveByteCount := max(self.minUpdateByteCount, byteCount)
	return !self.expired() && self.ackedByteCount+self.unackedByteCount+effectiveByteCount <= self.effectiveTransferByteCount &&
		(!self.noAckBudgetPublished || int64(effectiveByteCount) <= self.noAckRemainingByteCount.Load())
}

// An admission failure before wire publication spends no contract capacity.
func (self *sequenceContract) rollbackUnwritten(byteCount ByteCount) {
	effectiveByteCount := max(self.minUpdateByteCount, byteCount)
	if self.unackedByteCount < effectiveByteCount {
		panic("unwritten transfer contract debit missing")
	}
	self.unackedByteCount -= effectiveByteCount
	if self.noAckBudgetPublished {
		self.noAckRemainingByteCount.Add(int64(effectiveByteCount))
	}
	if self.statsEntry != nil {
		self.statsEntry.updateUsedByteCount(self.ackedByteCount + self.unackedByteCount)
	}
}

// Charges bytes that are on the wire and will never be acknowledged: a
// no-acknowledgement write's debit and acknowledgement in one step, applied by
// the sequence goroutine for a write the caller's goroutine made
// (THROUGHPUTFIX §38.12). Never refuses, because the bytes have already been
// sent; the caller's reservation against the published snapshot is what keeps
// this within the contract.
func (self *sequenceContract) accountWritten(byteCount ByteCount) {
	effectiveByteCount := max(self.minUpdateByteCount, byteCount)
	self.ackedByteCount += effectiveByteCount
	if self.statsEntry != nil {
		self.statsEntry.updateUsedByteCount(self.ackedByteCount + self.unackedByteCount)
	}
}

func (self *sequenceContract) ack(byteCount ByteCount) {
	effectiveByteCount := max(self.minUpdateByteCount, byteCount)

	if self.unackedByteCount < effectiveByteCount {
		// debug.PrintStack()
		panic(fmt.Errorf("Bad accounting %d <> %d", self.unackedByteCount, byteCount))
	}

	self.unackedByteCount -= effectiveByteCount
	self.ackedByteCount += effectiveByteCount
}

// FILLFRACTION.md. Room left in the contract's headroom: the share of its
// signed size above the effective size, less what headroom debits have
// already used.
func (self *sequenceContract) noAckHeadroomRemainingByteCount() ByteCount {
	return max(0, self.transferByteCount-self.effectiveTransferByteCount-self.noAckHeadroomByteCount)
}

// Whether a no-acknowledgement Pack of `byteCount` fits the headroom, with
// the contract's total still within its signed size.
func (self *sequenceContract) canUpdateNoAckHeadroom(byteCount ByteCount) bool {
	effectiveByteCount := max(self.minUpdateByteCount, byteCount)
	return !self.expired() &&
		effectiveByteCount <= self.noAckHeadroomRemainingByteCount() &&
		self.ackedByteCount+self.unackedByteCount+effectiveByteCount <= self.transferByteCount
}

// Debits a no-acknowledgement Pack to the headroom. Only the sequence
// goroutine calls this, and only while the next contract's acknowledged
// introduction is in flight (`SendSequence.noAckHeadroomCarrier`). It never
// touches the published fast-path budget, which covers the effective size
// only.
func (self *sequenceContract) updateNoAckHeadroom(byteCount ByteCount) bool {
	if !self.canUpdateNoAckHeadroom(byteCount) {
		return false
	}
	effectiveByteCount := max(self.minUpdateByteCount, byteCount)
	self.unackedByteCount += effectiveByteCount
	self.noAckHeadroomByteCount += effectiveByteCount
	if self.statsEntry != nil {
		self.statsEntry.updateUsedByteCount(self.ackedByteCount + self.unackedByteCount)
	}
	return true
}

// An admission failure before wire publication returns the headroom it took.
func (self *sequenceContract) rollbackUnwrittenNoAckHeadroom(byteCount ByteCount) {
	effectiveByteCount := max(self.minUpdateByteCount, byteCount)
	if self.unackedByteCount < effectiveByteCount || self.noAckHeadroomByteCount < effectiveByteCount {
		panic("unwritten transfer contract headroom debit missing")
	}
	self.unackedByteCount -= effectiveByteCount
	self.noAckHeadroomByteCount -= effectiveByteCount
	if self.statsEntry != nil {
		self.statsEntry.updateUsedByteCount(self.ackedByteCount + self.unackedByteCount)
	}
}

// Refunds the difference between two minimum-clamped headroom debits.
func (self *sequenceContract) reduceUnwrittenNoAckHeadroomDebit(original ByteCount, reduced ByteCount) {
	if reduced < 0 || original < reduced {
		panic("unwritten transfer debit must only shrink")
	}
	refund := max(self.minUpdateByteCount, original) - max(self.minUpdateByteCount, reduced)
	if self.unackedByteCount < refund || self.noAckHeadroomByteCount < refund {
		panic("unwritten transfer contract headroom debit missing")
	}
	self.unackedByteCount -= refund
	self.noAckHeadroomByteCount -= refund
	if self.statsEntry != nil {
		self.statsEntry.updateUsedByteCount(self.ackedByteCount + self.unackedByteCount)
	}
}

type ForwardBufferSettings struct {
	IdleTimeout time.Duration

	SequenceBufferSize int

	WriteTimeout time.Duration

	// The most live forward sequences one client keeps. Each is a goroutine
	// and a SequenceBufferSize-slot channel, made in full (32 KiB of slots at
	// a resident's 4096), kept for IdleTimeout after its last frame and
	// charged to no budget, so without a cap a client that forwards to many
	// destinations keeps one of each per destination. When a frame for a new
	// destination finds the client at the cap, its forwarder is held within
	// its timeout, its Pack's context and the buffer's, while the least
	// recently active idle forward sequence is asked to retire; past the
	// timeout, or at a zero timeout, the frame is refused like a full channel:
	// false and a nil error, the frame still the caller's. A sequence with a
	// frame queued, being written or being handed over is never retired, and
	// frames for a destination that has a sequence never wait here. 4096 is
	// the receive side's MaxPeerSequenceCount and the send side's
	// MaxSequenceCount; the platform resident, the one production forwarder,
	// keeps one forward sequence. Non-positive is unbounded.
	MaxSequenceCount int

	// Nil test barriers expose exact worker and close-join boundaries without
	// changing production behavior.
	beforeCreateForwardSequenceForTest func(TransferPath)
	beforeRunForwardSequenceForTest    func(TransferPath)
	beforeCloseWaitForTest             func(TransferPath)
	afterRunForwardSequenceForTest     func(TransferPath)
	// Nil observer exposes an idle check while producer admission is held.
	afterIdleCloseForTest func(TransferPath, bool)
	// Nil observer counts each arm of the forward loop's idle timer.
	afterDeadlineTimerArmForTest func(TransferPath)
}

type ForwardBuffer struct {
	ctx    context.Context
	client *Client

	forwardBufferSettings *ForwardBufferSettings

	mutex  sync.Mutex
	closed bool
	// destination -> forward sequence
	forwardSequences map[TransferPath]*ForwardSequence
	// activeForwardSequences retains workers after lookup removal until their
	// final queued ForwardPack drain has completed. Its size is what
	// MaxSequenceCount bounds.
	activeForwardSequences map[*ForwardSequence]bool
	// Closed and cleared under mutex when a forward sequence finishes, a
	// reclaim is declined or the buffer closes; forwarders waiting for a
	// sequence slot subscribe in the same locked scope as their check. Nil
	// with no waiter.
	sequenceAdmissionNotify chan struct{}

	beforeCreateForwardSequenceForTest func(TransferPath)
	beforeRunForwardSequenceForTest    func(TransferPath)
	beforeCloseWaitForTest             func(TransferPath)
	afterRunForwardSequenceForTest     func(TransferPath)
}

func NewForwardBuffer(ctx context.Context,
	client *Client,
	forwardBufferSettings *ForwardBufferSettings) *ForwardBuffer {
	return &ForwardBuffer{
		ctx:                    ctx,
		client:                 client,
		forwardBufferSettings:  forwardBufferSettings,
		forwardSequences:       map[TransferPath]*ForwardSequence{},
		activeForwardSequences: map[*ForwardSequence]bool{},
		beforeCreateForwardSequenceForTest: forwardBufferSettings.
			beforeCreateForwardSequenceForTest,
		beforeRunForwardSequenceForTest: forwardBufferSettings.
			beforeRunForwardSequenceForTest,
		beforeCloseWaitForTest: forwardBufferSettings.beforeCloseWaitForTest,
		afterRunForwardSequenceForTest: forwardBufferSettings.
			afterRunForwardSequenceForTest,
	}
}

func (self *ForwardBuffer) Pack(forwardPack *ForwardPack, timeout time.Duration) (bool, error) {
	var forwardSequence *ForwardSequence
	var success bool
	var err error
	for i := 0; i < 2; i += 1 {
		select {
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		default:
		}
		var refused bool
		// the wait for a sequence slot is part of this frame's timeout
		forwardSequence, timeout, refused = self.openForwardSequence(forwardPack, forwardSequence, timeout)
		if refused {
			// like a full channel: the caller still owns the frame
			return false, nil
		}
		if forwardSequence == nil {
			return false, errors.New("Done.")
		}
		if success, err = forwardSequence.Pack(forwardPack, timeout); err == nil {
			return success, nil
		}
		if forwardPack.Ctx.Err() != nil {
			// A canceled caller still owns this unadmitted frame; accepted
			// siblings belong to the healthy shared forward sequence.
			return false, err
		}
		// sequence closed
	}
	return success, err
}

// openForwardSequence finds or creates the forward sequence for the pack's
// destination. skip is a sequence the caller found closed: it is canceled and
// replaced.
//
// A new sequence takes one of the client's MaxSequenceCount slots, from its
// creation until runForwardSequence's cleanup has finished. A destination that
// has a sequence never waits here. When every slot is taken, the forwarder is
// held, as at a full channel: within its timeout, its Pack's context and the
// buffer's, holding no lock. While it waits it asks the client's least
// recently active idle forward sequence to retire now (ForwardSequence.Run's
// idle reclaim, the idle timeout's own close), whose exit admits it; a
// sequence with a frame queued, being written or being handed over is never
// retired. Past the timeout, or at a zero timeout, the frame is refused.
//
// Returns the sequence and what is left of timeout; or nil and true when it
// was refused; or nil and false when the buffer or the Pack is done.
func (self *ForwardBuffer) openForwardSequence(
	forwardPack *ForwardPack,
	skip *ForwardSequence,
	timeout time.Duration,
) (*ForwardSequence, time.Duration, bool) {
	if self.beforeCreateForwardSequenceForTest != nil {
		self.beforeCreateForwardSequenceForTest(forwardPack.Destination)
	}
	wait := timeout != 0
	// armed at the first wait; nil, never firing, for a negative timeout
	var deadline <-chan time.Time
	var waitStart time.Time
	remainingTimeout := func() time.Duration {
		if waitStart.IsZero() {
			return timeout
		}
		return max(0, timeout-time.Since(waitStart))
	}
	for {
		var forwardSequence *ForwardSequence
		var notify <-chan struct{}
		done := false
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			if self.closed || forwardPack.Ctx.Err() != nil || self.ctx.Err() != nil {
				done = true
				return
			}
			if existing, ok := self.forwardSequences[forwardPack.Destination]; ok {
				if skip == nil || skip != existing {
					forwardSequence = existing
					return
				}
				existing.Cancel()
			}
			if maxCount := self.forwardBufferSettings.MaxSequenceCount; 0 < maxCount &&
				maxCount <= len(self.activeForwardSequences) {
				// subscribed in the same locked scope as the check
				if self.sequenceAdmissionNotify == nil {
					self.sequenceAdmissionNotify = make(chan struct{})
				}
				notify = self.sequenceAdmissionNotify
				return
			}
			forwardSequence = self.createForwardSequenceWithLock(forwardPack.Destination)
		}()
		if done {
			return nil, remainingTimeout(), false
		}
		if forwardSequence != nil {
			return forwardSequence, remainingTimeout(), false
		}
		if !wait {
			return nil, 0, true
		}
		if deadline == nil && 0 < timeout {
			waitStart = time.Now()
			deadline = time.After(timeout)
		}
		self.reclaimIdleForwardSequence()
		select {
		case <-notify:
		case <-deadline:
			wait = false
		case <-forwardPack.Ctx.Done():
		case <-self.ctx.Done():
		}
	}
}

// Creates the forward sequence for destination and starts its worker. The
// caller holds mutex and has found no sequence for destination and a free
// slot.
func (self *ForwardBuffer) createForwardSequenceWithLock(destination TransferPath) *ForwardSequence {
	forwardSequence := NewForwardSequence(
		self.ctx,
		self.client,
		destination,
		self.forwardBufferSettings,
	)
	if 0 < self.forwardBufferSettings.MaxSequenceCount {
		// a capped client's sequences answer a waiting forwarder's reclaim
		forwardSequence.forwardBuffer = self
		forwardSequence.idleReclaim = make(chan int64, 1)
	}
	self.forwardSequences[destination] = forwardSequence
	self.activeForwardSequences[forwardSequence] = true
	if ledger := self.client.memoryOwnerLedger; ledger != nil {
		ledger.admit(transferMemoryOwnerForward, forwardSequence.memoryOwnerChannelBytes())
	}
	go self.runForwardSequence(destination, forwardSequence)
	return forwardSequence
}

// Asks this client's least recently active idle forward sequence, if any, to
// retire now. The sequence decides on its own loop: it retires only if it has
// been idle since it was chosen, as at its idle timeout, and otherwise
// declines, which notifies waiting forwarders so they can ask the next one. A
// sequence that declined with no activity since its pass is not asked again
// until a Pack opens on it (its idle condition's modification id moves) or it
// takes a frame. While a sequence is already retiring (canceled, closed idle
// or reclaimed, and not yet finished) none is asked: its exit frees a slot and
// notifies the waiters. A sequence already asked keeps the request and is the
// one chosen again until it retires or declines.
func (self *ForwardBuffer) reclaimIdleForwardSequence() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	var candidate *ForwardSequence
	candidateIdleSince := int64(0)
	for forwardSequence := range self.activeForwardSequences {
		if forwardSequence.ctx.Err() != nil {
			return
		}
		if forwardSequence.idleReclaim == nil {
			continue
		}
		idleSince := forwardSequence.reclaimIdleSince.Load()
		if idleSince == 0 || (candidate != nil && candidateIdleSince <= idleSince) {
			continue
		}
		if declined := forwardSequence.reclaimDeclinedModId.Load(); declined != 0 &&
			declined == forwardSequence.idleCondition.Checkpoint()+1 {
			continue
		}
		candidate = forwardSequence
		candidateIdleSince = idleSince
	}
	if candidate != nil {
		select {
		case candidate.idleReclaim <- candidateIdleSince:
		default:
		}
	}
}

func (self *ForwardBuffer) notifySequenceAdmissionWithLock() {
	if self.sequenceAdmissionNotify != nil {
		close(self.sequenceAdmissionNotify)
		self.sequenceAdmissionNotify = nil
	}
}

// runForwardSequence owns one admitted worker through lookup removal and its
// final ForwardPack drain.
func (self *ForwardBuffer) runForwardSequence(
	destination TransferPath,
	forwardSequence *ForwardSequence,
) {
	cleanup := false
	defer func() {
		self.mutex.Lock()
		delete(self.activeForwardSequences, forwardSequence)
		if ledger := self.client.memoryOwnerLedger; ledger != nil {
			ledger.finish(transferMemoryOwnerForward, forwardSequence.memoryOwnerChannelBytes(), cleanup)
		}
		// on every exit path, after cleanup and before done: the slot is free
		// for a forwarder waiting on MaxSequenceCount
		self.notifySequenceAdmissionWithLock()
		close(forwardSequence.done)
		self.mutex.Unlock()
	}()
	if self.beforeRunForwardSequenceForTest != nil {
		self.beforeRunForwardSequenceForTest(destination)
	}
	HandleError(func() {
		defer func() {
			if self.afterRunForwardSequenceForTest != nil {
				self.afterRunForwardSequenceForTest(destination)
			}
		}()
		defer forwardSequence.Close()
		defer func() {
			if ledger := self.client.memoryOwnerLedger; ledger != nil {
				ledger.beginCleanup(transferMemoryOwnerForward, forwardSequence.memoryOwnerChannelBytes())
				cleanup = true
			}
			self.mutex.Lock()
			if forwardSequence == self.forwardSequences[destination] {
				delete(self.forwardSequences, destination)
			}
			self.mutex.Unlock()
		}()
		forwardSequence.Run()
	})
}

func (self *ForwardBuffer) Close() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.closed = true
	// forwarders waiting for a sequence slot see the close
	self.notifySequenceAdmissionWithLock()
	// cancel all open sequences
	// the control of the sequence will close it
	for _, forwardSequence := range self.forwardSequences {
		forwardSequence.Cancel()
	}
}

func (self *ForwardBuffer) Cancel() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	self.closed = true
	self.notifySequenceAdmissionWithLock()
	// cancel all open sequences
	for _, forwardSequence := range self.forwardSequences {
		forwardSequence.Cancel()
	}
}

// closeAndWait closes forward-sequence admission and joins every admitted
// worker after its route writer and queued message ownership are released.
func (self *ForwardBuffer) closeAndWait(ctx context.Context) error {
	self.Close()

	self.mutex.Lock()
	sequences := make([]*ForwardSequence, 0, len(self.activeForwardSequences))
	for forwardSequence := range self.activeForwardSequences {
		sequences = append(sequences, forwardSequence)
	}
	self.mutex.Unlock()

	for _, forwardSequence := range sequences {
		if self.beforeCloseWaitForTest != nil {
			self.beforeCloseWaitForTest(forwardSequence.destination)
		}
		if err := waitForLifecycleDone(ctx, forwardSequence.done, "forward sequence"); err != nil {
			return err
		}
	}
	return nil
}

func (self *ForwardBuffer) Flush() {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	// cancel all open sequences
	for _, forwardSequence := range self.forwardSequences {
		// if !destination.IsControlDestination() {
		forwardSequence.Cancel()
		// }
	}
}

type ForwardSequence struct {
	ctx    context.Context
	cancel context.CancelFunc
	// done closes after the owning ForwardBuffer removes the worker, closes its
	// route writer, and drains all queued message-pool ownership.
	done chan struct{}

	client    *Client
	clientId  Id
	clientTag string
	log       Logger

	destination TransferPath

	forwardBufferSettings *ForwardBufferSettings

	// Pack callers independently wait on their own admission budget. Close
	// cancels all waiters, then excludes them before closing the channel.
	packMutex sync.RWMutex
	packs     chan *ForwardPack

	idleCondition *IdleCondition
	// The owning buffer, set with idleReclaim when MaxSequenceCount bounds
	// it: a declined reclaim notifies its waiting forwarders. Nil otherwise.
	forwardBuffer *ForwardBuffer
	// The loop publishes, as it parks with no frame queued or being written,
	// the unix nanoseconds of its last frame, and zero while it has work; the
	// idle reclaim of ForwardBuffer.openForwardSequence reads it to choose the
	// least recently active idle sequence.
	reclaimIdleSince atomic.Int64
	// A request to retire now if still idle since the value it carries, from
	// a forwarder waiting for a sequence slot. Buffered one; a full channel
	// already holds a request. Nil for an uncapped buffer's sequence.
	idleReclaim chan int64
	// One more than the idle condition's modification id at which this
	// sequence last declined a reclaim with no activity since its pass; zero
	// when it has not, or has taken a frame since.
	reclaimDeclinedModId atomic.Uint64

	multiRouteWriter MultiRouteWriter
}

func NewForwardSequence(
	ctx context.Context,
	client *Client,
	destination TransferPath,
	forwardBufferSettings *ForwardBufferSettings) *ForwardSequence {
	cancelCtx, cancel := context.WithCancel(ctx)
	return &ForwardSequence{
		ctx:                   cancelCtx,
		cancel:                cancel,
		done:                  make(chan struct{}),
		client:                client,
		log:                   client.log,
		destination:           destination,
		forwardBufferSettings: forwardBufferSettings,
		packs:                 make(chan *ForwardPack, forwardBufferSettings.SequenceBufferSize),
		idleCondition:         NewIdleCondition(),
	}
}

// success, error
func (self *ForwardSequence) Pack(forwardPack *ForwardPack, timeout time.Duration) (success bool, err error) {
	self.packMutex.RLock()
	defer self.packMutex.RUnlock()

	select {
	case <-forwardPack.Ctx.Done():
		return false, errors.New("Done.")
	case <-self.ctx.Done():
		return false, errors.New("Done.")
	default:
	}

	if !self.idleCondition.UpdateOpen() {
		return false, errors.New("Done.")
	}
	defer self.idleCondition.UpdateClose()

	if ledger := self.client.payloadOwnerLedger; ledger != nil {
		// Charge before publication: the worker may return the payload before
		// this sender resumes. A pending offer is included until refused.
		bytes := int64(cap(forwardPack.TransferFrameBytes))
		ledger.update(transferPayloadOwnerForward, self.destination.DestinationId[15], 1, bytes)
		defer func() {
			if !success {
				ledger.update(transferPayloadOwnerForward, self.destination.DestinationId[15], -1, -bytes)
			}
		}()
	}

	// fast path without arming a timer
	select {
	case self.packs <- forwardPack:
		return true, nil
	default:
	}

	if timeout < 0 {
		select {
		case <-forwardPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.packs <- forwardPack:
			return true, nil
		}
	} else if timeout == 0 {
		select {
		case <-forwardPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.packs <- forwardPack:
			return true, nil
		default:
			return false, nil
		}
	} else {
		select {
		case <-forwardPack.Ctx.Done():
			return false, errors.New("Done.")
		case <-self.ctx.Done():
			return false, errors.New("Done.")
		case self.packs <- forwardPack:
			return true, nil
		case <-time.After(timeout):
			return false, nil
		}
	}
}

func (self *ForwardSequence) Run() {
	defer self.cancel()

	self.multiRouteWriter = self.client.RouteManager().OpenMultiRouteWriter(self.destination)
	defer self.client.RouteManager().CloseMultiRouteWriter(self.multiRouteWriter)

	// The idle timer is armed once and moved only when it fires before the
	// idle deadline, which counts from the last Pack: this loop passes once per
	// Pack. Packs taken without blocking are stamped together when the loop
	// next waits.
	idleTimer := newSequenceDeadlineTimer()
	defer idleTimer.stop()
	lastPackTime := time.Now()
	packed := false
	armIdleTimer := func(deadline time.Time) {
		if idleTimer.armBy(deadline) && self.forwardBufferSettings.afterDeadlineTimerArmForTest != nil {
			self.forwardBufferSettings.afterDeadlineTimerArmForTest(self.destination)
		}
	}
	armIdleTimer(lastPackTime.Add(self.forwardBufferSettings.IdleTimeout))
	// A capped buffer's idle reclaim (ForwardBuffer.openForwardSequence) and
	// the idle start this loop last published for it.
	idleReclaim := self.idleReclaim
	publishedIdleSince := int64(0)
	// A frame taken: not a reclaim candidate until the loop parks again.
	// Stored only on the change, never without a capped buffer.
	markBusy := func() {
		if publishedIdleSince != 0 {
			self.reclaimIdleSince.Store(0)
			publishedIdleSince = 0
		}
	}

	for {
		processPack := func(forwardPack *ForwardPack, ok bool) bool {
			if !ok {
				return false
			}
			c := func() error {
				transferFrameBytes := forwardPack.TransferFrameBytes
				if DebugTransferCopyOnWrite {
					transferFrameBytes = MessagePoolCopy(forwardPack.TransferFrameBytes)
					// the write proceeds on the copy; the original is done here
					MessagePoolReturn(forwardPack.TransferFrameBytes)
					if ledger := self.client.payloadOwnerLedger; ledger != nil {
						ledger.update(transferPayloadOwnerForward, self.destination.DestinationId[15], 0, int64(cap(transferFrameBytes)-cap(forwardPack.TransferFrameBytes)))
					}
				}
				defer self.returnForwardPayload(transferFrameBytes)
				shared := MessagePoolShareReadOnly(transferFrameBytes)
				err := self.multiRouteWriter.Write(
					self.ctx,
					shared,
					self.forwardBufferSettings.WriteTimeout,
				)
				if err != nil {
					// a failed write leaves ownership here: undo the consumer's share
					MessagePoolReturn(shared)
				}
				return err
			}
			if self.log.V(2).Enabled() {
				TraceWithReturn(
					fmt.Sprintf("[f]multi route write %s->%s s(%s)", self.clientTag, self.destination.DestinationId, self.destination.StreamId),
					c,
				)
			} else {
				err := c()
				if err != nil {
					if self.log.V(2).Enabled() {
						self.log.Infof("[f]drop = %s", err)
					}
				}
			}
			return true
		}

		// fast path without arming a timer
		select {
		case <-self.ctx.Done():
			return
		case forwardPack, ok := <-self.packs:
			markBusy()
			if !processPack(forwardPack, ok) {
				return
			}
			packed = true
			continue
		default:
		}

		if packed {
			lastPackTime = time.Now()
			packed = false
		}
		checkpointId := self.idleCondition.Checkpoint()
		if idleReclaim != nil {
			// What a forwarder waiting for a sequence slot reads to choose the
			// least recently active idle sequence; stored only when it changes,
			// which is a frame taken since the last park, so an earlier
			// decline no longer holds.
			if idleSince := lastPackTime.UnixNano(); idleSince != publishedIdleSince {
				self.reclaimIdleSince.Store(idleSince)
				self.reclaimDeclinedModId.Store(0)
				publishedIdleSince = idleSince
			}
		}
		select {
		case <-self.ctx.Done():
			return
		case forwardPack, ok := <-self.packs:
			markBusy()
			if !processPack(forwardPack, ok) {
				return
			}
			packed = true
		case requestedIdleSince := <-idleReclaim:
			// A forwarder waiting for a sequence slot (MaxSequenceCount) asked
			// the least recently active idle sequence to retire now. It closes
			// as its idle timeout would, on the same conditions, and only if it
			// has taken no frame since it was chosen; the request is not
			// traffic and does not renew idle life. A frame already handed over
			// and not yet taken holds it too: a close now would drop it.
			idle := requestedIdleSince == publishedIdleSince && len(self.packs) == 0
			if idle && self.idleCondition.Close(checkpointId) {
				if self.log.V(1).Enabled() {
					self.log.Infof("[f]exit idle reclaim %s->%s s(%s)", self.clientTag, self.destination.DestinationId, self.destination.StreamId)
				}
				return
			}
			if idle && self.idleCondition.Checkpoint() == checkpointId {
				// Declined with no activity since this pass: only a Pack open
				// from before it holds the sequence. Not offered again until a
				// Pack opens on it or it takes a frame.
				self.reclaimDeclinedModId.Store(checkpointId + 1)
			}
			// the waiter asks the next one
			func() {
				self.forwardBuffer.mutex.Lock()
				defer self.forwardBuffer.mutex.Unlock()
				self.forwardBuffer.notifySequenceAdmissionWithLock()
			}()
		case <-idleTimer.wake:
			idleTimer.woke()
			now := time.Now()
			if idleDeadline := lastPackTime.Add(self.forwardBufferSettings.IdleTimeout); now.Before(idleDeadline) {
				// armed for an earlier Pack
				armIdleTimer(idleDeadline)
				continue
			}
			// An open Pack can be waiting for this worker to receive; its idle
			// reservation, not its producer mutex, serializes retirement.
			done := self.idleCondition.Close(checkpointId)
			if self.forwardBufferSettings.afterIdleCloseForTest != nil {
				self.forwardBufferSettings.afterIdleCloseForTest(self.destination, done)
			}
			if done {
				// close the sequence
				if self.log.V(1).Enabled() {
					self.log.Infof("[f]exit idle timeout %s->%s s(%s)", self.clientTag, self.destination.DestinationId, self.destination.StreamId)
				}
				return
			}
			// An open Pack holds the sequence: check again a full idle
			// timeout from now.
			lastPackTime = now
			armIdleTimer(lastPackTime.Add(self.forwardBufferSettings.IdleTimeout))
		}
	}
}

func (self *ForwardSequence) Close() {
	self.cancel()

	func() {
		self.packMutex.Lock()
		defer self.packMutex.Unlock()
		close(self.packs)
	}()

	// drain the channel (mirrors SendSequence.Close/ReceiveSequence.Close: queued
	// packs are owned by the sequence and must be returned)
	func() {
		for {
			select {
			case forwardPack, ok := <-self.packs:
				if !ok {
					return
				}
				self.returnForwardPayload(forwardPack.TransferFrameBytes)
			default:
				return
			}
		}
	}()
}

func (self *ForwardSequence) Cancel() {
	self.cancel()
}

type PeerAudit struct {
	startTime           time.Time
	lastModifiedTime    time.Time
	Abuse               bool
	BadContractCount    int
	DiscardedByteCount  ByteCount
	DiscardedCount      int
	BadMessageByteCount ByteCount
	BadMessageCount     int
	SendByteCount       ByteCount
	SendCount           int
	ResendByteCount     ByteCount
	ResendCount         int
}

func NewPeerAudit(startTime time.Time) *PeerAudit {
	return &PeerAudit{
		startTime:           startTime,
		lastModifiedTime:    startTime,
		BadContractCount:    0,
		DiscardedByteCount:  ByteCount(0),
		DiscardedCount:      0,
		BadMessageByteCount: ByteCount(0),
		BadMessageCount:     0,
		SendByteCount:       ByteCount(0),
		SendCount:           0,
		ResendByteCount:     ByteCount(0),
		ResendCount:         0,
	}
}

func (self *PeerAudit) badMessage(byteCount ByteCount) {
	self.BadMessageCount += 1
	self.BadMessageByteCount += byteCount
}

func (self *PeerAudit) discard(byteCount ByteCount) {
	self.DiscardedCount += 1
	self.DiscardedByteCount += byteCount
}

func (self *PeerAudit) badContract() {
	self.BadContractCount += 1
}

func (self *PeerAudit) received(byteCount ByteCount) {
	self.SendCount += 1
	self.SendByteCount += byteCount
}

func (self *PeerAudit) resend(byteCount ByteCount) {
	self.ResendCount += 1
	self.ResendByteCount += byteCount
}

// Collects one peer's audit and sends it to the platform's out-of-band
// control when it completes. Only when the client's settings send audits
// (`ClientSettings.SendPeerAudits`); otherwise every method returns at once,
// before reading the clock or building a frame.
type SequencePeerAudit struct {
	client           *Client
	log              Logger
	source           TransferPath
	maxAuditDuration time.Duration
	// from `ClientSettings.SendPeerAudits` at construction
	send bool

	peerAudit *PeerAudit
}

func NewSequencePeerAudit(client *Client, source TransferPath, maxAuditDuration time.Duration) *SequencePeerAudit {
	return &SequencePeerAudit{
		client:           client,
		log:              client.log,
		source:           source,
		maxAuditDuration: maxAuditDuration,
		send:             client.settings.SendPeerAudits,
		peerAudit:        nil,
	}
}

// Moves subsequent observations onto the stream authenticated by a verified
// contract. A route change completes the prior attribution first.
func (self *SequencePeerAudit) SetStreamId(streamId Id) {
	if !self.send {
		return
	}
	if self.source.StreamId == streamId {
		return
	}
	self.Complete()
	self.source.StreamId = streamId
}

func (self *SequencePeerAudit) Update(callback func(*PeerAudit)) {
	if !self.send {
		return
	}
	auditTime := time.Now()

	if self.peerAudit != nil && self.maxAuditDuration <= auditTime.Sub(self.peerAudit.startTime) {
		self.Complete()
	}
	if self.peerAudit == nil {
		self.peerAudit = NewPeerAudit(auditTime)
	}

	callback(self.peerAudit)
	self.peerAudit.lastModifiedTime = auditTime
	// TODO auto complete the peer audit after timeout
}

func (self *SequencePeerAudit) Complete() {
	if !self.send || self.peerAudit == nil {
		return
	}

	peerAudit := &protocol.PeerAudit{
		PeerId:              self.source.SourceId.Bytes(),
		StreamId:            self.source.StreamId.Bytes(),
		Duration:            uint64(math.Ceil((self.peerAudit.lastModifiedTime.Sub(self.peerAudit.startTime)).Seconds())),
		Abuse:               self.peerAudit.Abuse,
		BadContractCount:    uint64(self.peerAudit.BadContractCount),
		DiscardedByteCount:  uint64(self.peerAudit.DiscardedByteCount),
		DiscardedCount:      uint64(self.peerAudit.DiscardedCount),
		BadMessageByteCount: uint64(self.peerAudit.BadMessageByteCount),
		BadMessageCount:     uint64(self.peerAudit.BadMessageCount),
		SendByteCount:       uint64(self.peerAudit.SendByteCount),
		SendCount:           uint64(self.peerAudit.SendCount),
		ResendByteCount:     uint64(self.peerAudit.ResendByteCount),
		ResendCount:         uint64(self.peerAudit.ResendCount),
	}
	frame, err := ToFrame(peerAudit, DefaultProtocolVersion)
	if err != nil {
		self.log.Errorf("[c]could not create audit frame = %s", err)
		return
	}
	self.client.ClientOob().SendControl(
		[]*protocol.Frame{frame},
		func(resultFrames []*protocol.Frame, err error) {},
	)
	self.peerAudit = nil
}

// contract frames are not counted towards the message byte count
// this is required since contracts can be attached post-hoc
func MessageByteCount(frames []*protocol.Frame) ByteCount {
	// messageByteCount := ByteCount(0)
	// for _, frame := range frames {
	// 	if frame.MessageType != protocol.MessageType_TransferContract {
	// 		messageByteCount += ByteCount(len(frame.MessageBytes))
	// 	}
	// }
	// return messageByteCount
	messageByteCount := ByteCount(0)
	for _, frame := range frames {
		messageByteCount += ByteCount(len(frame.MessageBytes))
	}
	return messageByteCount
}

// func MessageFrames(frames []*protocol.Frame) []*protocol.Frame {
// 	messages := []*protocol.Frame{}
// 	for _, frame := range frames {
// 		if frame.MessageType != protocol.MessageType_TransferContract {
// 			messages = append(messages, frame)
// 		}
// 	}
// 	return messages
// }

// prewarmOpeningContract requests this sequence's first contract as the
// sequence starts, so the round trip to the platform overlaps producing the
// first message instead of blocking it.
//
// Contracts after the first are already queued the moment their predecessor is
// taken, which is why mid-stream renewals complete in under 50ms while the
// opening one costs ~260ms. Every new destination is a new sequence, so web
// browsing pays that opening cost constantly.
//
// The request is fire-and-forget: CreateContract hands the frame to the control
// channel with a callback and returns, so this never blocks the caller. The
// size is left to the contract manager's own ramp -- only a floor is passed.
//
// Deliberately not held by the degraded-backend gate (isBackendDegraded),
// unlike the acquisition loop and successor requests. While the gate is
// tripped, a new sequence's prewarm is the only contract request that still
// goes out, and its completed round trip is what clears the gate once the
// backend is back. Held by the gate, a process with nothing else succeeding
// waits out the gate's whole recency window (backendDegradedWindow) before any
// new sequence gets a contract, unless a transport dial happens to succeed.
// Bounding the prewarm during an outage needs a process-wide probe budget, not
// the gate.
func (self *SendSequence) prewarmOpeningContract() {
	if !self.sendBufferSettings.PrewarmOpeningContract {
		return
	}

	// mirror the first thing updateContract checks. A destination configured to
	// require no contract never takes one, so requesting it would open a queue
	// that is only cleaned up by the janitor -- and it charges a control round
	// trip for a contract that cannot be used.
	if self.client.ContractManager().SendNoContract(self.destination) {
		return
	}

	self.client.ContractManager().CreateContract(
		self.contractMetadata().key,
		self.contractSeqIndex,
		ByteCount(float32(self.sendBufferSettings.MinMessageByteCount)/self.sendBufferSettings.ContractFillFraction),
	)
}

// The process-wide degraded-backend gate (isBackendDegraded) that this
// sequence's contract acquisition and successor requests consult.
func (self *SendSequence) backendDegraded() bool {
	if self.sendBufferSettings.backendDegradedForTest != nil {
		return self.sendBufferSettings.backendDegradedForTest()
	}
	return isBackendDegraded()
}

// Whether a Pack handed over now need not wait for the sequence's first contract.
func (self *SendSequence) mayCarry() bool {
	return self.carries.Load() || self.client.ContractManager().SendNoContract(self.destination)
}

// addContractWaitTime records time the send sequence spent blocked acquiring a
// contract. Device measurements showed ~350ms unaccounted for between a
// connection being established and its first byte arriving; this is the one
// blocking step in that window, so it needs to be measurable rather than
// inferred.
func (self *SendSequence) addContractWaitTime(contractWaitTime time.Duration) {
	self.contractWaitNanos.Add(int64(contractWaitTime))
	self.contractWaitCount.Add(1)
}

// ContractWaitTime is the total time this sequence has spent blocked acquiring
// contracts, and how many acquisitions that covers.
func (self *SendSequence) ContractWaitTime() (time.Duration, int64) {
	return time.Duration(self.contractWaitNanos.Load()), self.contractWaitCount.Load()
}

// Shared receiver evidence describes confirmed H1 delivery. Other current
// carrier policies use this lane's paired samples without erasing H1 siblings.
func (self *SendSequence) receiverWindowTiming(at time.Time) (time.Duration, time.Duration, bool) {
	if self.beforeReceiverWindowTimingForTest != nil {
		self.beforeReceiverWindowTimingForTest()
	}
	if service := self.windowPacer.service; service != nil && self.transferFlightPolicy().h1Only {
		if adjusted, residence, sampled := service.receiverWindowEstimate(at); sampled {
			return adjusted, residence, true
		}
	}
	if self.rttWindow != nil {
		return self.rttWindow.receiverWindowEstimate(at)
	}
	return 0, 0, false
}
