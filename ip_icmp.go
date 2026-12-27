package connect

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// icmp echo support for the user-space nat (see ICMP.md). the icmp path is
// echo-only by decision: an echo request creates a per-flow egress transaction
// through an unprivileged platform backend, and the echo reply returns along
// the flow's reverse path with the flow's inner identifier restored. every
// other icmp type fails the parse and drops. the flow is keyed like udp with
// the echo identifier standing in for the client-side port.

const IcmpHeaderSize = 8

// icmp echo types (rfc 792 / rfc 4443)
const (
	icmp4TypeEchoReply   = byte(0)
	icmp4TypeEchoRequest = byte(8)
	icmp6TypeEchoRequest = byte(128)
	icmp6TypeEchoReply   = byte(129)
)

// icmpv6 link-local control types (rfc 4443, rfc 4861, rfc 3810): multicast
// listener query/report/done (130-132), router solicitation/advertisement
// (133-134), neighbor solicitation/advertisement (135-136) and redirect
// (137). None has meaning across a point-to-point tunnel; they are dropped
// silently wherever they appear (see isIcmpv6LinkControlType).
const (
	icmp6TypeMulticastListenerQuery = byte(130)
	icmp6TypeRedirect               = byte(137)
)

// errIcmpv6LinkControl is the parse error for an icmpv6 link-local control
// message, distinct from a malformed packet so a caller can drop it quietly.
var errIcmpv6LinkControl = errors.New("icmpv6 link-local control message is not carried")

// isIcmpv6LinkControlType reports whether an icmpv6 type is link-local control
// chatter (mld, router and neighbor discovery, redirect).
func isIcmpv6LinkControlType(icmpType byte) bool {
	return icmp6TypeMulticastListenerQuery <= icmpType && icmpType <= icmp6TypeRedirect
}

// minimal parsed view of an icmp echo packet on the send path, matching the
// tcp/udp views. all slices alias the backing ip packet.
type parsedIcmp struct {
	sourceIp       net.IP
	destinationIp  net.IP
	echoRequest    bool
	identifier     uint16
	sequenceNumber uint16
	// ip header ttl (v4) or hop limit (v6), forwarded to the egress backend
	ttl     uint8
	payload []byte
	// the peer this echo came from, read when it opens a flow; nil for none
	egressPeer *Peer
}

// parses an icmp transport into `icmp`. echo request and reply with code 0
// are the only supported shapes (see ICMP.md); anything else fails.
func parseIcmpPacket(ipVersion int, sourceIp net.IP, destinationIp net.IP, transport []byte, icmp *parsedIcmp) bool {
	if len(transport) < IcmpHeaderSize {
		return false
	}
	if transport[1] != 0 {
		// echo code is always 0
		return false
	}
	echoRequest := false
	switch {
	case ipVersion == 4 && transport[0] == icmp4TypeEchoRequest,
		ipVersion == 6 && transport[0] == icmp6TypeEchoRequest:
		echoRequest = true
	case ipVersion == 4 && transport[0] == icmp4TypeEchoReply,
		ipVersion == 6 && transport[0] == icmp6TypeEchoReply:
	default:
		return false
	}
	icmp.sourceIp = sourceIp
	icmp.destinationIp = destinationIp
	icmp.echoRequest = echoRequest
	icmp.identifier = binary.BigEndian.Uint16(transport[4:6])
	icmp.sequenceNumber = binary.BigEndian.Uint16(transport[6:8])
	icmp.payload = transport[IcmpHeaderSize:]
	return true
}

// the platform backend for one flow's echo transactions. WriteEcho sends one
// echo request toward the flow destination; ReadEcho blocks until a matching
// echo reply, the deadline, or an error. Implementations own reply matching
// (socket identifier and peer address, and where the backend chose the
// identifier itself, the sequence numbers it sent and has not yet seen
// answered) and deliver only this flow's replies.
// The returned payload aliases an internal buffer and is valid only until the
// next ReadEcho call. WriteEcho and ReadEcho may be called from one writer and
// one reader goroutine concurrently.
//
// The flow passes each direction a lazily refreshed deadline (see
// ioDeadline): the same value until less than half its timeout remains. A
// socket backend installs a deadline only when the value changes, and a
// passed deadline fails with an error whose Timeout() is true, so the flow can
// tell an early expiry from a stall.
type icmpEgress interface {
	WriteEcho(deadline time.Time, ttl int, sequenceNumber uint16, payload []byte) error
	ReadEcho(deadline time.Time) (sequenceNumber uint16, payload []byte, err error)
	Close()
}

type IcmpBufferSettings struct {
	providerDialPolicy *providerNatDialPolicy
	// what a flow leaves its nat's ledger for data (natFlowDataRoomBytes)
	flowDataRoomByteCount ByteCount
	// the nat's FlowMemoryBudget, nil without one
	flowMemoryBudget *TransferMemoryBudget
	MemoryBudget     *TransferMemoryBudget
	// nil resolves to the local user nat `Log`
	Log          Logger
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	// an echo flow is chatty or dead, so the idle reap is short
	IdleTimeout         time.Duration
	Mtu                 int
	ReadBufferByteCount int
	SequenceBufferSize  int
	// the number of open flows per source
	// uses an lru cleanup where new flows over the limit close old flows
	UserLimit int
	// the number of open flows across all sources (per address family
	// buffer), an aggregate flow and fd ceiling. 0 is no limit.
	GlobalLimit int
	// transaction backends (windows): the maximum in-flight echo
	// transactions per flow; requests over the cap drop, which ping
	// tolerates
	OutstandingLimit int
	// socket backends that choose their own echo identifier (darwin, where
	// every datagram icmp socket on the host receives every echo reply): the
	// most echoes per flow that await a reply. A reply is kept only for a
	// sequence number the flow sent and has not yet seen answered (QD-1159);
	// past the limit the oldest awaited echo is forgotten, so a reply to it
	// drops. Each costs the flow two bytes of its reservation. A ping at its
	// default interval awaits one or two; 64 covers a fast interval or a
	// burst of probes over a slow path. Non-positive awaits one.
	InFlightEchoLimit int
	// what each source client may ping (ip_icmp_limit.go), over both address
	// families and every dispatch shard of the nat. nil limits nothing.
	EchoLimit *IcmpEchoLimitSettings

	// Set by the nat on its own copy when its tcp or udp egress is a proxy
	// (LocalUserNat construction): an echo socket is this host's, outside the
	// proxy, which carries no icmp, so no echo flow opens one.
	proxiedEgress bool
	// Set by the nat on its own copy when it has no egress from this host
	// (LocalUserNatSettings.NoEgress): no echo flow opens a socket.
	noEgress bool
	// Tests replace the platform echo backend. Nil is a production no-op.
	newEgressForTest func(ctx context.Context, ipVersion int, destinationIp net.IP, settings *IcmpBufferSettings) (icmpEgress, error)
	// Tests count the arms of a flow's idle timer. Runs on the flow's send
	// loop; nil is a production no-op.
	afterIdleTimerArmForTest func()
	// Tests order a flow's end before its first echo is queued. Runs on the
	// dispatch shard, after the flow's lookup; nil is a production no-op.
	beforeSequenceSendForTest func(*IcmpSequence)
}

const defaultIcmpFlowBufferSize = 64

func DefaultIcmpBufferSettings() *IcmpBufferSettings {
	return DefaultIcmpBufferSettingsWithBufferSize(MemoryScaledCount(defaultIcmpFlowBufferSize, 16))
}

func DefaultIcmpBufferSettingsWithBufferSize(bufferSize int) *IcmpBufferSettings {
	return defaultIcmpBufferSettingsWithMemoryTarget(bufferSize, MemoryBudget())
}

// Explicit NAT construction shares the process factory's complete ICMP policy.
func defaultIcmpBufferSettingsWithMemoryTarget(bufferSize int, memoryTargetByteCount ByteCount) *IcmpBufferSettings {
	globalLimit := 0
	if 0 < memoryTargetByteCount {
		globalLimit = memoryTargetScaledCount(memoryTargetByteCount, 512, 64)
	}
	return &IcmpBufferSettings{
		ReadTimeout:  300 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
		Mtu:          DefaultMtu,
		// a reply mirrors a request that fit the device mtu, plus slack for
		// platform framing (the darwin v4 read includes the ip header). the
		// backends allocate one read and one write buffer of this size per
		// flow, so it is the dominant per-flow heap item in the budget model
		// (see providerIcmpFlowByteCount)
		ReadBufferByteCount: DefaultTunnelMtu + 64,
		SequenceBufferSize:  bufferSize,
		UserLimit:           0,
		GlobalLimit:         globalLimit,
		OutstandingLimit:    4,
		InFlightEchoLimit:   64,
		EchoLimit:           defaultIcmpEchoLimitSettingsWithMemoryTarget(memoryTargetByteCount),
	}
}

// the ring of awaited sequence numbers a backend that chose its own echo
// identifier keeps for a flow, two bytes a sequence number (see
// InFlightEchoLimit)
func icmpEchoesInFlightByteCount(settings *IcmpBufferSettings) ByteCount {
	return ByteCount(max(1, settings.InFlightEchoLimit)) * 2
}

type Icmp4Buffer struct {
	IcmpBuffer[BufferId4]
}

func NewIcmp4Buffer(ctx context.Context, receiveCallback ReceivePacketFunction,
	icmpBufferSettings *IcmpBufferSettings) *Icmp4Buffer {
	return newIcmp4BufferWithTransferKey(
		ctx,
		receiveTransferPacketAdapter(receiveCallback),
		icmpBufferSettings,
	)
}

// Builds the provider form without dropping the transfer lane.
func newIcmp4BufferWithTransferKey(
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	icmpBufferSettings *IcmpBufferSettings,
) *Icmp4Buffer {
	return &Icmp4Buffer{
		IcmpBuffer: *newIcmpBuffer[BufferId4](ctx, receiveCallback, icmpBufferSettings),
	}
}

func (self *Icmp4Buffer) send(source TransferPath, provideMode protocol.ProvideMode,
	icmp *parsedIcmp, timeout time.Duration, ipPacket []byte) (bool, error) {
	return self.sendTransferKey(
		source,
		TransferKey{},
		provideMode,
		icmp,
		timeout,
		ipPacket,
	)
}

// Retains the reply lane separately from the ICMP flow identity.
func (self *Icmp4Buffer) sendTransferKey(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	icmp *parsedIcmp,
	timeout time.Duration,
	ipPacket []byte,
) (bool, error) {
	source = source.LocalMask()
	bufferId := NewBufferId4(
		source,
		icmp.sourceIp, int(icmp.identifier),
		icmp.destinationIp, 0,
	)

	return self.icmpSend(
		bufferId,
		source,
		transferKey,
		provideMode,
		4,
		icmp,
		timeout,
		ipPacket,
	)
}

type Icmp6Buffer struct {
	IcmpBuffer[BufferId6]
}

func NewIcmp6Buffer(ctx context.Context, receiveCallback ReceivePacketFunction,
	icmpBufferSettings *IcmpBufferSettings) *Icmp6Buffer {
	return newIcmp6BufferWithTransferKey(
		ctx,
		receiveTransferPacketAdapter(receiveCallback),
		icmpBufferSettings,
	)
}

// Builds the IPv6 provider form without dropping the transfer lane.
func newIcmp6BufferWithTransferKey(
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	icmpBufferSettings *IcmpBufferSettings,
) *Icmp6Buffer {
	return &Icmp6Buffer{
		IcmpBuffer: *newIcmpBuffer[BufferId6](ctx, receiveCallback, icmpBufferSettings),
	}
}

func (self *Icmp6Buffer) send(source TransferPath, provideMode protocol.ProvideMode,
	icmp *parsedIcmp, timeout time.Duration, ipPacket []byte) (bool, error) {
	return self.sendTransferKey(
		source,
		TransferKey{},
		provideMode,
		icmp,
		timeout,
		ipPacket,
	)
}

// Retains the reply lane separately from the IPv6 flow identity.
func (self *Icmp6Buffer) sendTransferKey(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	icmp *parsedIcmp,
	timeout time.Duration,
	ipPacket []byte,
) (bool, error) {
	source = source.LocalMask()
	bufferId := NewBufferId6(
		source,
		icmp.sourceIp, int(icmp.identifier),
		icmp.destinationIp, 0,
	)

	return self.icmpSend(
		bufferId,
		source,
		transferKey,
		provideMode,
		6,
		icmp,
		timeout,
		ipPacket,
	)
}

// the flow table for one address family, mirroring `UdpBuffer`: per-source and
// aggregate lru caps, and an identity-checked cleanup when a sequence exits.
type IcmpBuffer[BufferId comparable] struct {
	ctx                            context.Context
	log                            Logger
	receiveCallback                receiveTransferPacketFunction
	receiveTransferPacketsCallback receiveTransferPacketsBatchFunction
	icmpBufferSettings             *IcmpBufferSettings
	// the owning nat's icmp flow counters; nil counts nothing
	flowCounters *natProtocolFlowCounters
	// the NAT's egress hook, which each new flow asks before its first echo;
	// nil for a buffer built outside a NAT
	egress *localUserNatEgress
	// the owning nat's echo limit, shared by its buffers; nil limits nothing
	echoLimiter *icmpEchoLimiter

	mutex sync.Mutex
	// The local NAT closes send admission before waiting, so no Add can race
	// the terminal Wait.
	sequenceWaitGroup sync.WaitGroup

	sequences        map[BufferId]*IcmpSequence
	sourceSequences  map[TransferPath]map[BufferId]*IcmpSequence
	retiredSourceIds map[Id]bool
}

func newIcmpBuffer[BufferId comparable](
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	icmpBufferSettings *IcmpBufferSettings,
) *IcmpBuffer[BufferId] {
	return &IcmpBuffer[BufferId]{
		ctx:                ctx,
		log:                loggerOrDefault(icmpBufferSettings.Log),
		receiveCallback:    receiveCallback,
		icmpBufferSettings: icmpBufferSettings,
		sequences:          map[BufferId]*IcmpSequence{},
		sourceSequences:    map[TransferPath]map[BufferId]*IcmpSequence{},
		retiredSourceIds:   map[Id]bool{},
	}
}

// Hands the echo to its flow, opening one when none is live. A flow found in
// the index that closed before the handoff is replaced once. A flow this send
// opened is never replaced: it closes that early when its egress did not open
// (or the nat or the source is retiring), and a replacement would open an
// egress to the same destination again for the same echo.
func (self *IcmpBuffer[BufferId]) icmpSend(
	bufferId BufferId,
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipVersion int,
	icmp *parsedIcmp,
	timeout time.Duration,
	ipPacket []byte,
) (bool, error) {
	source = source.LocalMask()
	if !self.echoLimiter.allow(source.SourceId, icmp.destinationIp, 1) {
		self.flowCounters.echoLimitDropped()
		return false, nil
	}
	var createdSequence *IcmpSequence
	initSequence := func(skip *IcmpSequence) *IcmpSequence {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.retiredSourceIds[source.SourceId] {
			return nil
		}

		sequence, ok := self.sequences[bufferId]
		if ok {
			if skip == nil || skip != sequence {
				return sequence
			} else {
				sequence.Cancel()
				delete(self.sequences, bufferId)
				self.flowCounters.unindexed()
				sourceSequences := self.sourceSequences[sequence.source]
				delete(sourceSequences, bufferId)
				if 0 == len(sourceSequences) {
					delete(self.sourceSequences, sequence.source)
				}
			}
		}

		// a foreign flow goes before a local one when the hook takes shares
		var icmpShedFirst func(*IcmpSequence) bool
		if shedFirst := self.egress.shedFirst(); shedFirst != nil {
			icmpShedFirst = func(sequence *IcmpSequence) bool { return shedFirst(sequence.provideMode) }
		}
		if 0 < self.icmpBufferSettings.UserLimit {
			// limit the total flows per source to avoid blowing up the ulimit
			if sourceSequences := self.sourceSequences[source]; self.icmpBufferSettings.UserLimit <= len(sourceSequences) {
				applyLruMapLimitPreferring(sourceSequences, self.icmpBufferSettings.UserLimit-1, icmpShedFirst, func(bufferId BufferId, sequence *IcmpSequence) bool {
					self.flowCounters.flowLimitEvicted()
					if self.log.V(1).Enabled() {
						self.log.Infof(
							"[lnr]icmp limit source %s->%s\n",
							source,
							sequence.destinationIp,
						)
					}
					self.removeSequenceWithLock(bufferId, sequence)
					return true
				})
			}
		}
		if 0 < self.icmpBufferSettings.GlobalLimit {
			// limit the total flows across all sources, an aggregate flow
			// and fd ceiling
			if self.icmpBufferSettings.GlobalLimit <= len(self.sequences) {
				applyLruMapLimitPreferring(self.sequences, self.icmpBufferSettings.GlobalLimit-1, icmpShedFirst, func(bufferId BufferId, sequence *IcmpSequence) bool {
					self.flowCounters.flowLimitEvicted()
					if self.log.V(1).Enabled() {
						self.log.Infof(
							"[lnr]icmp limit global %s->%s\n",
							sequence.source,
							sequence.destinationIp,
						)
					}
					self.removeSequenceWithLock(bufferId, sequence)
					return true
				})
			}
		}

		sequence = newIcmpSequenceWithTransferKey(
			self.ctx,
			self.receiveCallback,
			source,
			transferKey,
			provideMode,
			ipVersion,
			icmp.sourceIp,
			icmp.identifier,
			icmp.destinationIp,
			self.icmpBufferSettings,
		)
		if sequence == nil {
			// the ledger refused the flow's claim
			self.flowCounters.flowLedgerRefused(
				self.icmpBufferSettings.flowLedger(), natIcmpFlowMemoryByteCount(self.icmpBufferSettings),
				self.icmpBufferSettings.flowRoom().ledgerByteCount(),
			)
			return nil
		}
		createdSequence = sequence
		sequence.receiveTransferPacketsCallback = self.receiveTransferPacketsCallback
		sequence.flowCounters = self.flowCounters
		sequence.egressFlow.nat = self.egress
		sequence.egressFlow.source = newEgressSource(icmp.egressPeer)
		flowMemory := sequence.memory
		sequence.memory = natMemoryReservation{}
		self.sequences[bufferId] = sequence
		self.flowCounters.indexed()
		sourceSequences := self.sourceSequences[source]
		if sourceSequences == nil {
			sourceSequences = map[BufferId]*IcmpSequence{}
			self.sourceSequences[source] = sourceSequences
		}
		sourceSequences[bufferId] = sequence
		self.sequenceWaitGroup.Add(1)
		go HandleError(func() {
			defer self.sequenceWaitGroup.Done()
			defer close(sequence.retirementDone)
			defer flowMemory.release()
			defer func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()
				sequence.Close()
				// clean up
				if sequence == self.sequences[bufferId] {
					delete(self.sequences, bufferId)
					self.flowCounters.unindexed()
					sourceSequences := self.sourceSequences[sequence.source]
					delete(sourceSequences, bufferId)
					if 0 == len(sourceSequences) {
						delete(self.sourceSequences, sequence.source)
					}
				}
			}()
			sequence.Run()
		})
		return sequence
	}

	memory, admitted := reserveNatMemory(self.icmpBufferSettings.MemoryBudget, natPacketMemoryByteCount(ipPacket))
	if !admitted {
		self.flowCounters.packetLedgerRefused(self.icmpBufferSettings.MemoryBudget, natPacketMemoryByteCount(ipPacket))
		return false, nil
	}
	accepted := false
	sendItem := &IcmpSendItem{
		memory:      memory,
		source:      source,
		transferKey: transferKey,
		provideMode: provideMode,
		icmp:        *icmp,
		ipPacket:    ipPacket,
	}
	// a flow reads its peer once, when it opens; a queued echo keeps none
	sendItem.icmp.egressPeer = nil
	defer func() {
		if !accepted {
			sendItem.flowUploads.release(memory.bytes)
			memory.release()
		}
	}()
	// held until the flow's socket takes it: a flow's first echo may take the
	// ledger's last room, a later one leaves it a return chunk (natFlowUploads)
	holdUpload := func(sequence *IcmpSequence) bool {
		sendItem.flowUploads.release(memory.bytes)
		sendItem.flowUploads = nil
		if !sequence.uploads.hold(memory, self.icmpBufferSettings.Mtu) {
			self.flowCounters.packetLedgerRefused(memory.budget, memory.bytes)
			return false
		}
		if memory.budget != nil {
			sendItem.flowUploads = &sequence.uploads
		}
		return true
	}
	sequence := initSequence(nil)
	if sequence == nil || !holdUpload(sequence) {
		return false, nil
	}
	if before := self.icmpBufferSettings.beforeSequenceSendForTest; before != nil {
		before(sequence)
	}
	if success, full, err := sequence.sendReportingFull(sendItem, timeout); err == nil {
		if full {
			// dropped: the caller returns the echo
			self.flowCounters.flowQueueFullDropped()
		}
		accepted = success
		return success, nil
	} else if sequence == createdSequence {
		// the flow this echo opened has closed; drop the echo
		return false, err
	} else {
		// sequence closed
		if sequence.egressFlow.closed.Load() {
			// the egress hook refused or closed this flow: its echo goes with
			// it, rather than into a new flow that would ask the hook again
			return false, nil
		}
		sequence = initSequence(sequence)
		if sequence == nil || !holdUpload(sequence) {
			return false, nil
		}
		var err error
		var full bool
		accepted, full, err = sequence.sendReportingFull(sendItem, timeout)
		if full {
			self.flowCounters.flowQueueFullDropped()
		}
		return accepted, err
	}
}

// Completion means every admitted echo sequence and its socket reader has
// released all packet ownership. The caller has already stopped dispatch.
func (self *IcmpBuffer[BufferId]) waitForLifecycle() {
	self.sequenceWaitGroup.Wait()
}

// removeSequenceWithLock removes a sequence from both indexes before canceling
// it (see the udp counterpart). The caller holds mutex.
func (self *IcmpBuffer[BufferId]) removeSequenceWithLock(bufferId BufferId, sequence *IcmpSequence) {
	if self.sequences[bufferId] != sequence {
		return
	}
	delete(self.sequences, bufferId)
	self.flowCounters.unindexed()
	sourceSequences := self.sourceSequences[sequence.source]
	delete(sourceSequences, bufferId)
	if len(sourceSequences) == 0 {
		delete(self.sourceSequences, sequence.source)
	}
	sequence.Cancel()
}

// Applies one exact provider-source tombstone and cancels matching echo-flow
// ownership without disturbing sibling sources.
func (self *IcmpBuffer[BufferId]) setSourceRetired(
	sourceId Id,
	retired bool,
) (doneChannels []<-chan struct{}) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if !retired {
		delete(self.retiredSourceIds, sourceId)
		return nil
	}
	self.retiredSourceIds[sourceId] = true
	for source, sourceSequences := range self.sourceSequences {
		if source.SourceId != sourceId {
			continue
		}
		for bufferId, sequence := range sourceSequences {
			doneChannels = append(doneChannels, sequence.retirementDone)
			self.removeSequenceWithLock(bufferId, sequence)
		}
	}
	return doneChannels
}

type IcmpSendItem struct {
	memory natMemoryReservation
	// the flow whose uploads count memory, nil when none do
	flowUploads *natFlowUploads
	source      TransferPath
	transferKey TransferKey
	provideMode protocol.ProvideMode
	icmp        parsedIcmp
	ipPacket    []byte
}

// one echo flow: a bounded send queue feeding the platform backend, and a
// read goroutine returning matched replies toward the source with the inner
// identifier restored. transfer to this sequence is lossless and in order;
// the backend is datagram best-effort like the network itself.
type IcmpSequence struct {
	memory natMemoryReservation
	// the echoes its socket has yet to take
	uploads                        natFlowUploads
	ctx                            context.Context
	cancel                         context.CancelFunc
	log                            Logger
	receiveCallback                receiveTransferPacketFunction
	receiveTransferPacketsCallback receiveTransferPacketsBatchFunction
	icmpBufferSettings             *IcmpBufferSettings
	// Closed by the owning buffer after Run joins its echo backend and drains
	// queued packet ownership.
	retirementDone chan struct{}

	sendMutex sync.Mutex
	sendItems chan *IcmpSendItem
	// Lazily allocated only when the bounded send queue actually blocks.
	// sendMutex serializes Reset/Stop.
	sendTimer *time.Timer

	idleCondition *IdleCondition
	// the owning nat's icmp flow counters, for the echoes the kernel had no
	// room for; nil counts nothing
	flowCounters *natProtocolFlowCounters
	egressFlow   egressFlowState

	source        TransferPath
	transferState transferState
	provideMode   protocol.ProvideMode
	ipVersion     int
	sourceIp      net.IP
	identifier    uint16
	destinationIp net.IP

	// cached immutable ip path for this flow, written once before the
	// per-packet goroutines start
	ipPath *IpPath
	// reusable backing for single-packet receive delivery
	singlePacket [1][]byte

	userLimited
}

func NewIcmpSequence(ctx context.Context, receiveCallback ReceivePacketFunction,
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipVersion int,
	sourceIp net.IP,
	identifier uint16,
	destinationIp net.IP,
	icmpBufferSettings *IcmpBufferSettings) *IcmpSequence {
	return newIcmpSequenceWithTransferKey(
		ctx,
		receiveTransferPacketAdapter(receiveCallback),
		source,
		TransferKey{},
		provideMode,
		ipVersion,
		sourceIp,
		identifier,
		destinationIp,
		icmpBufferSettings,
	)
}

// Builds the provider form without dropping the transfer lane.
func newIcmpSequenceWithTransferKey(
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipVersion int,
	sourceIp net.IP,
	identifier uint16,
	destinationIp net.IP,
	icmpBufferSettings *IcmpBufferSettings,
) *IcmpSequence {
	// the flow's lifetime claim, leaving the flows' progress room free
	// (reserveNatFlowMemory)
	memory, admitted := reserveNatFlowMemory(icmpBufferSettings.flowLedger(), natIcmpFlowMemoryByteCount(icmpBufferSettings), icmpBufferSettings.flowRoom())
	if !admitted {
		return nil
	}
	sourceIp = slices.Clone(sourceIp)
	destinationIp = slices.Clone(destinationIp)
	source = source.LocalMask()
	cancelCtx, cancel := context.WithCancel(ctx)
	sequence := &IcmpSequence{
		memory:             memory,
		ctx:                cancelCtx,
		cancel:             cancel,
		log:                loggerOrDefault(icmpBufferSettings.Log),
		receiveCallback:    receiveCallback,
		icmpBufferSettings: icmpBufferSettings,
		retirementDone:     make(chan struct{}),
		sendItems:          make(chan *IcmpSendItem, icmpBufferSettings.SequenceBufferSize),
		idleCondition:      NewIdleCondition(),
		source:             source,
		transferState:      newTransferState(source, transferKey),
		provideMode:        provideMode,
		ipVersion:          ipVersion,
		sourceIp:           sourceIp,
		identifier:         identifier,
		destinationIp:      destinationIp,
	}
	sequence.UpdateLastActivityTime()
	return sequence
}

// the immutable ip path for this flow. the identifier stands in for the
// client-side (source) port; the destination side has no port.
func (self *IcmpSequence) IpPath() *IpPath {
	if self.ipPath == nil {
		self.ipPath = &IpPath{
			Version:       self.ipVersion,
			Protocol:      IpProtocolIcmp,
			SourceIp:      self.sourceIp,
			SourcePort:    int(self.identifier),
			DestinationIp: self.destinationIp,
		}
	}
	return self.ipPath
}

func (self *IcmpSequence) send(sendItem *IcmpSendItem, timeout time.Duration) (bool, error) {
	accepted, _, err := self.sendReportingFull(sendItem, timeout)
	return accepted, err
}

// As send, and whether a refusal was the queue still full at the timeout (at
// once for zero), which leaves sendItem with its caller.
func (self *IcmpSequence) sendReportingFull(sendItem *IcmpSendItem, timeout time.Duration) (accepted bool, full bool, err error) {
	self.sendMutex.Lock()
	defer self.sendMutex.Unlock()

	select {
	case <-self.ctx.Done():
		return false, false, errors.New("Done.")
	default:
	}

	if !self.idleCondition.UpdateOpen() {
		return false, false, nil
	}
	defer self.idleCondition.UpdateClose()
	self.transferState.update(sendItem.source, sendItem.transferKey)

	select {
	case <-self.ctx.Done():
		return false, false, errors.New("Done.")
	default:
	}

	// fast path without arming a timer
	select {
	case self.sendItems <- sendItem:
		return true, false, nil
	default:
	}

	if timeout < 0 {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		case self.sendItems <- sendItem:
			return true, false, nil
		}
	} else if timeout == 0 {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		case self.sendItems <- sendItem:
			return true, false, nil
		default:
			return false, true, nil
		}
	} else {
		timeoutChan := resetOrCreateTimer(&self.sendTimer, timeout)
		select {
		case <-self.ctx.Done():
			self.sendTimer.Stop()
			return false, false, errors.New("Done.")
		case self.sendItems <- sendItem:
			self.sendTimer.Stop()
			return true, false, nil
		case <-timeoutChan:
			return false, true, nil
		}
	}
}

// delivers one reply packet, coalescing through the batch consumer when one
// is registered (the provider return path), else per packet
func (self *IcmpSequence) receivePacket(packet []byte) {
	self.singlePacket[0] = packet
	source, transferKey := self.transferState.get()
	if self.receiveTransferPacketsCallback != nil &&
		self.receiveTransferPacketsCallback(
			source,
			transferKey,
			self.provideMode,
			receiveRecoveryModeNonblocking,
			self.IpPath(),
			self.singlePacket[:],
		) {
		MessagePoolReturn(packet)
		return
	}
	self.receiveCallback(
		source,
		transferKey,
		self.provideMode,
		receiveRecoveryModeNonblocking,
		self.IpPath(),
		packet,
	)
	MessagePoolReturn(packet)
}

func (self *IcmpSequence) Run() {
	defer self.memory.release()
	var childWorkers sync.WaitGroup
	defer childWorkers.Wait()
	defer func() {
		self.cancel()

		func() {
			self.sendMutex.Lock()
			defer self.sendMutex.Unlock()
			close(self.sendItems)
		}()

		// drain the channel
		func() {
			for {
				select {
				case sendItem, ok := <-self.sendItems:
					if !ok {
						return
					}
					sendItem.release()
				default:
					return
				}
			}
		}()
	}()

	self.log.V(2).Infof("[init]icmp connect\n")
	// The egress hook decides the flow before its first echo. A map echoes its
	// target, while every reply keeps the flow's destination as its source
	// (echoReplyPacket). A refused echo gets no answer. A deliver opens no
	// backend: the host answers each echo itself (ip_egress_deliver.go).
	echoIp := self.destinationIp
	_, transferKey := self.transferState.get()
	switch outcome, dial := self.egressFlow.resolve(self.ctx, self.source, transferKey, self.provideMode, self.IpPath()); outcome {
	case egressOutcomeDial:
		if dial.IsValid() {
			echoIp = net.IP(dial.Addr().AsSlice())
		}
	case egressOutcomeDeny:
		self.egressFlow.closed.Store(true)
		return
	case egressOutcomeEnd:
		return
	case egressOutcomeDeliver:
		self.runEgressDeliver()
		return
	}
	if self.icmpBufferSettings.proxiedEgress {
		// an exit whose egress is a proxy sends no echo from this host: the
		// flow drops, as it does where the platform has no echo socket
		// (net_proxy_packet_path.go)
		self.log.V(1).Infof("[init]icmp connect refused: the exit's egress is a proxy, which carries no icmp\n")
		return
	}
	if self.icmpBufferSettings.noEgress {
		// a nat with no egress from this host opens no echo socket
		self.log.V(1).Infof("[init]icmp connect refused: the nat has no egress from this host\n")
		return
	}
	newEgress := newIcmpEgress
	if self.icmpBufferSettings.newEgressForTest != nil {
		newEgress = self.icmpBufferSettings.newEgressForTest
	}
	// the guard judges the address echoed, the hook's map target included
	if guard := self.egressFlow.dialPolicy(self.icmpBufferSettings.providerDialPolicy).guard(); guard != nil && self.provideMode != protocol.ProvideMode_Network {
		if err := guard.networks.inspectDial(net.JoinHostPort(echoIp.String(), "0"), guard.settings); err != nil {
			return
		}
	}
	egress, err := newEgress(self.ctx, self.ipVersion, echoIp, self.icmpBufferSettings)
	if err != nil {
		// fail soft: the platform cannot open an unprivileged echo socket,
		// so the flow drops exactly as before icmp support
		if self.log.V(1).Enabled() {
			self.log.Infof("[init]icmp connect error = %s\n", err)
		}
		return
	}
	defer egress.Close()
	// The dial fence: before the first echo. A refused echo gets no answer.
	if !self.egressFlow.recheck(self.ctx, self.source, transferKey, self.provideMode, self.IpPath()) {
		self.egressFlow.closed.Store(true)
		return
	}
	self.UpdateLastActivityTime()
	self.log.V(2).Infof("[init]icmp connect success\n")

	childWorkers.Add(1)
	go HandleError(func() {
		defer childWorkers.Done()
		defer self.cancel()

		// the backend installs what this deadline passes it
		var readAt time.Time
		readDeadline := newIoDeadline(self.icmpBufferSettings.ReadTimeout, func(deadline time.Time) error {
			readAt = deadline
			return nil
		})

		for replyIter := uint64(0); ; replyIter += 1 {
			select {
			case <-self.ctx.Done():
				return
			default:
			}

			readStart, _ := readDeadline.begin()
			sequenceNumber, payload, err := egress.ReadEcho(readAt)
			for err != nil && readDeadline.retry(readStart, err) {
				sequenceNumber, payload, err = egress.ReadEcho(readAt)
			}
			if err != nil {
				if self.log.V(1).Enabled() {
					self.log.Infof("[r%d]icmp receive err = %s\n", replyIter, err)
				}
				return
			}
			self.UpdateLastActivityTime()

			packet := self.echoReplyPacket(sequenceNumber, payload)
			if packet == nil {
				// oversized for the device mtu, drop
				continue
			}
			if self.log.V(1).Enabled() {
				self.log.Infof("[r%d]icmp receive %d\n", replyIter, len(packet))
			}
			self.receivePacket(packet)
		}
	}, self.cancel)

	// the backend installs what this deadline passes it
	var writeAt time.Time
	writeDeadline := newIoDeadline(self.icmpBufferSettings.WriteTimeout, func(deadline time.Time) error {
		writeAt = deadline
		return nil
	})

	// One idle timer for the loop's life, armed once rather than per request:
	// a send moves lastSendNanos, and a fire before IdleTimeout has passed since
	// it re-arms to that point, so a close is never early. The IdleCondition
	// checkpoint taken after the last send still decides the close.
	idleTimeout := self.egressFlow.idleTimeout(self.icmpBufferSettings.IdleTimeout)
	idleTimer := time.NewTimer(idleTimeout)
	defer idleTimer.Stop()
	armIdleTimer := func(timeout time.Duration) {
		idleTimer.Reset(timeout)
		if self.icmpBufferSettings.afterIdleTimerArmForTest != nil {
			self.icmpBufferSettings.afterIdleTimerArmForTest()
		}
	}
	if self.icmpBufferSettings.afterIdleTimerArmForTest != nil {
		self.icmpBufferSettings.afterIdleTimerArmForTest()
	}
	lastSendNanos := monotonicNanos()
	checkpointId := self.idleCondition.Checkpoint()

	for sendIter := uint64(0); ; {
		select {
		case <-self.ctx.Done():
			return
		case sendItem, ok := <-self.sendItems:
			if !ok {
				return
			}
			writeStart, _ := writeDeadline.begin()
			err := egress.WriteEcho(
				writeAt,
				int(sendItem.icmp.ttl),
				sendItem.icmp.sequenceNumber,
				sendItem.icmp.payload,
			)
			for err != nil && writeDeadline.retry(writeStart, err) {
				err = egress.WriteEcho(
					writeAt,
					int(sendItem.icmp.ttl),
					sendItem.icmp.sequenceNumber,
					sendItem.icmp.payload,
				)
			}
			if err == nil {
				self.UpdateLastActivityTime()
				if self.log.V(2).Enabled() {
					self.log.Infof("[f%d]icmp forward %d\n", sendIter, len(sendItem.icmp.payload))
				}
			} else if datagramWriteFoundNoRoom(err) {
				// lost, as at a full queue; the egress goes on
				self.flowCounters.flowQueueFullDropped()
				if self.log.V(1).Enabled() {
					self.log.Infof("[f%d]icmp forward %d dropped = %s\n", sendIter, len(sendItem.icmp.payload), err)
				}
				err = nil
			} else if self.log.V(1).Enabled() {
				self.log.Infof("[f%d]icmp forward error = %s\n", sendIter, err)
			}
			sendItem.release()
			sendIter += 1
			if err != nil {
				return
			}
			lastSendNanos = monotonicNanos()
			checkpointId = self.idleCondition.Checkpoint()
		case <-idleTimer.C:
			if remaining := time.Duration(lastSendNanos + int64(idleTimeout) - monotonicNanos()); 0 < remaining {
				armIdleTimer(remaining)
				continue
			}
			done := false
			func() {
				self.sendMutex.Lock()
				defer self.sendMutex.Unlock()
				if self.idleCondition.Close(checkpointId) {
					// close the sequence
					done = true
				}
			}()
			if done {
				// close the sequence
				return
			}
			// else there are pending updates: a full window from now
			lastSendNanos = monotonicNanos()
			checkpointId = self.idleCondition.Checkpoint()
			armIdleTimer(idleTimeout)
		}
	}
}

// builds the echo reply toward the flow source with the inner identifier
// restored, in a single pool buffer. returns nil when the reply would exceed
// the device mtu.
func (self *IcmpSequence) echoReplyPacket(sequenceNumber uint16, payload []byte) []byte {
	var ipHeaderByteCount int
	var icmpType byte
	var ipProtocol ipProtocolNumber
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
		icmpType = icmp4TypeEchoReply
		ipProtocol = ipProtocolNumberIcmp4
	default:
		ipHeaderByteCount = Ipv6HeaderSize
		icmpType = icmp6TypeEchoReply
		ipProtocol = ipProtocolNumberIcmp6
	}
	packetByteCount := ipHeaderByteCount + IcmpHeaderSize + len(payload)
	if self.icmpBufferSettings.Mtu < packetByteCount {
		return nil
	}

	packet := MessagePoolGet(packetByteCount)
	switch self.ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocol, self.destinationIp, self.sourceIp)
	default:
		writeIpv6Header(packet, ipProtocol, self.destinationIp, self.sourceIp)
	}

	icmp := packet[ipHeaderByteCount:]
	icmp[0] = icmpType
	icmp[1] = 0
	// checksum, set below
	icmp[2] = 0
	icmp[3] = 0
	binary.BigEndian.PutUint16(icmp[4:6], self.identifier)
	binary.BigEndian.PutUint16(icmp[6:8], sequenceNumber)
	copy(icmp[IcmpHeaderSize:], payload)
	var checksum uint16
	switch self.ipVersion {
	case 4:
		// icmpv4 has no pseudo header (rfc 792)
		checksum = checksumFinish(checksumAdd(0, icmp))
	default:
		// icmpv6 uses the pseudo header (rfc 4443)
		checksum = transportChecksum(ipProtocol, self.destinationIp, self.sourceIp, icmp)
	}
	binary.BigEndian.PutUint16(icmp[2:4], checksum)
	return packet
}

func (self *IcmpSequence) Cancel() {
	self.cancel()
}

func (self *IcmpSequence) egressState() *egressFlowState {
	return &self.egressFlow
}

// Ends the flow from outside its goroutine. A refused echo is dropped without
// an answer (plan-BRIDGE-small-readings #9), so `answer` changes nothing.
func (self *IcmpSequence) closeEgress(answer bool) bool {
	if !self.egressFlow.closed.CompareAndSwap(false, true) {
		return false
	}
	self.Cancel()
	return true
}

func (self *IcmpSequence) Close() {
	self.cancel()
}

// icmpEgressUnsupportedError is the shared fail-soft error for platforms with
// no echo backend (see the build-tagged newIcmpEgress implementations)
func icmpEgressUnsupportedError(ipVersion int) error {
	return fmt.Errorf("No icmp egress support for ip version %d on this platform.", ipVersion)
}

const (
	icmp4TypeDestinationUnreachable = byte(3)
	icmp4CodePortUnreachable        = byte(3)
	icmp6TypeDestinationUnreachable = byte(1)
	icmp6CodePortUnreachable        = byte(4)
	// rfc 792 quotes the ip header and the first 8 transport bytes
	icmp4UnreachableQuotedTransport = 8
	// rfc 4443 2.4: an error must not exceed the minimum ipv6 mtu
	icmp6MinMtu = 1280
)

// icmpUnreachableForPolicyReject returns a port-unreachable error addressed to
// the source of a rejected UDP datagram, as if from its destination (v4 type 3
// code 3 per rfc 792 quoting the ip header and 8 transport bytes; v6 type 1
// code 4 per rfc 4443 quoting as much as fits in 1280 bytes). It returns nil
// for anything that is not a complete UDP datagram, so an error is never sent
// about an error. The returned packet is a pool buffer owned by the caller.
func icmpUnreachableForPolicyReject(packet []byte) []byte {
	if len(packet) == 0 {
		return nil
	}
	ipVersion := int(packet[0] >> 4)
	switch ipVersion {
	case 4:
		ipProtocol, sourceIp, destinationIp, transport, ok := parseIpv4(packet)
		if !ok || ipProtocol != ipProtocolNumberUdp || len(transport) < UdpHeaderSize {
			return nil
		}
		ipHeaderByteCount := int(packet[0]&0x0f) * 4
		quoted := packet[:ipHeaderByteCount+min(len(transport), icmp4UnreachableQuotedTransport)]
		reply := MessagePoolGet(Ipv4HeaderSizeWithoutExtensions + IcmpHeaderSize + len(quoted))
		writeIpv4Header(reply, ipProtocolNumberIcmp4, destinationIp, sourceIp)
		icmp := reply[Ipv4HeaderSizeWithoutExtensions:]
		icmp[0] = icmp4TypeDestinationUnreachable
		icmp[1] = icmp4CodePortUnreachable
		clear(icmp[2:IcmpHeaderSize])
		copy(icmp[IcmpHeaderSize:], quoted)
		binary.BigEndian.PutUint16(icmp[2:4], checksumFinish(checksumAdd(0, icmp)))
		return reply
	case 6:
		ipProtocol, sourceIp, destinationIp, transport, ok := parseIpv6(packet)
		if !ok || ipProtocol != ipProtocolNumberUdp || len(transport) < UdpHeaderSize {
			return nil
		}
		quotedByteCount := min(len(packet), icmp6MinMtu-Ipv6HeaderSize-IcmpHeaderSize)
		reply := MessagePoolGet(Ipv6HeaderSize + IcmpHeaderSize + quotedByteCount)
		writeIpv6Header(reply, ipProtocolNumberIcmp6, destinationIp, sourceIp)
		icmp := reply[Ipv6HeaderSize:]
		icmp[0] = icmp6TypeDestinationUnreachable
		icmp[1] = icmp6CodePortUnreachable
		clear(icmp[2:IcmpHeaderSize])
		copy(icmp[IcmpHeaderSize:], packet[:quotedByteCount])
		binary.BigEndian.PutUint16(icmp[2:4], transportChecksum(ipProtocolNumberIcmp6, destinationIp, sourceIp, icmp))
		return reply
	default:
		return nil
	}
}

// deliverIcmpPolicyUnreachable hands a port-unreachable for a rejected UDP
// datagram to the local receive callback. The datagram is borrowed.
func deliverIcmpPolicyUnreachable(
	receive ReceivePacketFunction,
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packet []byte,
) {
	unreachable := icmpUnreachableForPolicyReject(packet)
	if unreachable == nil {
		return
	}
	defer MessagePoolReturn(unreachable)
	if receive != nil {
		HandleError(func() {
			receive(source, provideMode, ipPath, unreachable)
		})
	}
}
