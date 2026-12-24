package connect

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

var errSmtpEncryptionRequired = errors.New("SMTP encryption required")
var errSmtpConnectionLimit = errors.New("SMTP connection limit")

// SMTP routing and encryption policy is enforced before the general CFAA
// policy. Port 25 is deliberately local-only. Port 465 must begin with a TLS
// ClientHello; port 587 may send only bounded SMTP negotiation until STARTTLS
// is immediately followed by a TLS ClientHello.
//
// Mail services also offer submission on alternate ports, for networks that
// block 465 and 587. Each alternate takes the rules of the standard port it
// stands in for (smtpStandardPort) and counts toward the same mail connection
// limit (owner decisions, 2026-12-18): 2525, which most mail services offer,
// 2587, and 3535, which some hosting mail relays offer, negotiate STARTTLS as
// 587 does; 2465 opens with TLS as 465 does. Amazon SES documents 2587 and
// 2465.
const (
	smtpLocalPort                   = 25
	smtpImplicitTlsPort             = 465
	smtpStartTlsPort                = 587
	smtpAlternateImplicitTlsPort    = 2465
	smtpAlternateStartTlsPort       = 2525
	smtpSecondAlternateStartTlsPort = 2587
	smtpRelayAlternateStartTlsPort  = 3535
	smtpTlsRecordHeaderBytes        = 5
	smtpTlsHandshakeHeaderBytes     = 4
	smtpMaxTlsRecordBytes           = 16 * 1024
	smtpMaxTlsClientHelloBodyBytes  = 64 * 1024
	smtpMaxTlsClientHelloWireBytes  = 68 * 1024
	smtpMaxNegotiationBytes         = 2048
	smtpMaxCommandLineBytes         = 510 // RFC 5321's 512 includes CRLF.
	smtpFlowIdleTimeout             = 5 * time.Minute
	smtpFlowIdleReapInterval        = time.Minute
)

// The bounds of an smtp guard's flow table (smtpEgressGuard). A flow keeps
// about 200 bytes once it is secure or rejected; until then it is negotiating
// and keeps every byte of its pre-encryption prefix, up to
// smtpMaxTlsClientHelloWireBytes (68 KiB, 2 KiB more on 587 and its
// alternates), until it completes, ends (FIN, RST) or is idle for
// smtpFlowIdleTimeout. Past a bound a new flow is refused, never an admitted
// one evicted, and the app's connection is reset; it retries.
type SmtpGuardSettings struct {
	// The most flows the guard tracks, in any state. Nonpositive disables the
	// bound.
	MaxFlowCount int
	// The most flows of one provider sender (a non-zero owner), so one remote
	// client cannot fill a provider's table. Nonpositive disables the bound.
	MaxOwnerFlowCount int
	// The most negotiating flows, those still keeping a prefix. It applies
	// only to a guard with no memory budget, as the multi client's: a
	// budgeted guard charges each flow's prefix and parse scratch to its
	// ledger (natSmtpFlowBytes), which bounds them. Nonpositive disables the
	// bound.
	MaxNegotiatingFlowCount int

	// The rolling window of MaxOwnerConnectionCount. Nonpositive disables the
	// connection limit.
	OwnerConnectionWindow time.Duration
	// The most mail connections one owner opens in any OwnerConnectionWindow.
	// A connection is a SYN to TCP 465 or 587, or one of their alternates
	// (smtpStandardPort), that opens a flow; a retransmitted SYN is the same
	// connection. All the ports count toward one limit. On a provider an
	// owner is one remote client (the authenticated source), so this limits
	// each client on each provider it uses, which is all a provider can see.
	// A client's own guard has one owner, the device, so it limits the device
	// across all its providers. Past the limit the connection is refused with
	// a reset, and the owner may connect again once its oldest connection in
	// the window is older than the window. Nonpositive disables the limit.
	MaxOwnerConnectionCount int
	// The most owners whose connection times the guard keeps. An owner's
	// times are kept until they leave the window, across its flows,
	// reconnects and disconnects, so reconnecting does not reset its count.
	// With the table full a new owner's connection is refused, never another
	// owner's times dropped; times are expired at the idle reap
	// (smtpFlowIdleReapInterval). Nonpositive disables the bound.
	MaxConnectionOwnerCount int
}

// The bounds the multi client's guard, and a guard built without settings,
// take; MaxNegotiatingFlowCount scales with the process memory budget.
func DefaultSmtpGuardSettings() *SmtpGuardSettings {
	return &SmtpGuardSettings{
		MaxFlowCount:      1024,
		MaxOwnerFlowCount: 128,
		// A low-tier count (MemoryLowTierCount): 1024 unscaled, 8 at or below
		// the iOS packet tunnel's 32 MiB, whose runtime reserve could not hold
		// 1024 prefixes (72 MiB). A mail client's ClientHello is under 2 KiB
		// and completes in one round trip, after which the guard frees the
		// prefix, so 8 at once (0.6 MiB at most) is ample.
		MaxNegotiatingFlowCount: MemoryLowTierCount(1024, 8),
		// Mail through providers is for people's own mail apps, not bulk
		// sending (owner decision, 2026-12-17; docs/IP_SECURITY.md "Mail
		// connection limit"). A mail app opens one submission connection per
		// message it sends, two when IPv4 and IPv6 race on a slow path, plus
		// a few to set up an account or retry. A busy office worker sends a
		// few dozen messages a day, so even a whole day's mail sent in one
		// hour stays under 60. The bulk mail that got a provider's host to
		// warn it was 349 and then 2,491 connections an hour, to 114 and 569
		// servers: 6 and 40 times this limit.
		OwnerConnectionWindow:   time.Hour,
		MaxOwnerConnectionCount: 60,
		// as many owners as MaxFlowCount has flows
		MaxConnectionOwnerCount: 1024,
	}
}

type smtpEgressVerdict uint8

const (
	smtpEgressNotApplicable smtpEgressVerdict = iota
	smtpEgressAllow
	smtpEgressReject
)

// Carries the verdict plus one-shot state transitions for in-package
// diagnostics without coupling enforcement to any telemetry format.
type smtpEgressInspection struct {
	verdict        smtpEgressVerdict
	becameSecure   bool
	becameRejected bool
	// the rejection is the owner's connection limit
	// (SmtpGuardSettings.MaxOwnerConnectionCount)
	connectionLimited bool
}

func smtpRoutesLocally(ipPath *IpPath) bool {
	return ipPath != nil &&
		ipPath.Protocol == IpProtocolTcp &&
		ipPath.DestinationPort == smtpLocalPort
}

// smtpStandardPort returns the standard submission port whose rules a TCP
// destination port takes: 465 for 465 and its alternate, 587 for 587 and its
// alternates, and 0 for a port that is not a mail submission port.
func smtpStandardPort(port int) int {
	switch port {
	case smtpImplicitTlsPort, smtpAlternateImplicitTlsPort:
		return smtpImplicitTlsPort
	case smtpStartTlsPort,
		smtpAlternateStartTlsPort,
		smtpSecondAlternateStartTlsPort,
		smtpRelayAlternateStartTlsPort:
		return smtpStartTlsPort
	default:
		return 0
	}
}

func smtpNeedsEncryptionInspection(ipPath *IpPath) bool {
	if ipPath == nil || ipPath.Protocol != IpProtocolTcp {
		return false
	}
	return smtpStandardPort(ipPath.DestinationPort) != 0
}

func smtpNeedsOrderedSend(ipPath *IpPath) bool {
	return smtpRoutesLocally(ipPath) || smtpNeedsEncryptionInspection(ipPath)
}

// smtpFlowKey is the exact outbound tuple. The IP version is explicit so an
// IPv4 flow cannot collide with an IPv4-mapped IPv6 flow.
type smtpFlowKey struct {
	// ownerId namespaces provider-side flows by the authenticated remote
	// client. Tunnel clients can reuse the same virtual IP address and TCP
	// tuple, so the provider must not let one client's verdict latch another
	// client's connection. Client-side guards use the zero Id.
	ownerId         Id
	sourceIp        [net.IPv6len]byte
	destinationIp   [net.IPv6len]byte
	sourcePort      uint16
	destinationPort uint16
	ipVersion       uint8
}

func smtpFlowKeyForOwnerPath(ownerId Id, ipPath *IpPath) (smtpFlowKey, bool) {
	if ipPath == nil ||
		ipPath.Protocol != IpProtocolTcp ||
		ipPath.SourcePort < 0 || 65535 < ipPath.SourcePort ||
		ipPath.DestinationPort < 0 || 65535 < ipPath.DestinationPort {
		return smtpFlowKey{}, false
	}

	var sourceIp net.IP
	var destinationIp net.IP
	switch ipPath.Version {
	case 4:
		sourceIp = ipPath.SourceIp.To4()
		destinationIp = ipPath.DestinationIp.To4()
	case 6:
		sourceIp = ipPath.SourceIp.To16()
		destinationIp = ipPath.DestinationIp.To16()
	default:
		return smtpFlowKey{}, false
	}
	if sourceIp == nil || destinationIp == nil {
		return smtpFlowKey{}, false
	}

	key := smtpFlowKey{
		ownerId:         ownerId,
		sourcePort:      uint16(ipPath.SourcePort),
		destinationPort: uint16(ipPath.DestinationPort),
		ipVersion:       uint8(ipPath.Version),
	}
	copy(key.sourceIp[:], sourceIp)
	copy(key.destinationIp[:], destinationIp)
	return key, true
}

// retireForOwner removes one outbound tuple after its transport lifecycle ends.
func (self *smtpEgressGuard) retireForOwner(ownerId Id, ipPath *IpPath) {
	if !smtpNeedsEncryptionInspection(ipPath) {
		return
	}
	key, ok := smtpFlowKeyForOwnerPath(ownerId, ipPath)
	if !ok {
		return
	}
	self.stateLock.Lock()
	self.deleteFlowWithLock(key)
	self.stateLock.Unlock()
}

// retireReturnForOwner maps a server-side FIN/RST back to its outbound tuple.
func (self *smtpEgressGuard) retireReturnForOwner(ownerId Id, ipPath *IpPath) {
	if ipPath == nil || ipPath.Protocol != IpProtocolTcp ||
		(!ipPath.Fin && !ipPath.Rst) {
		return
	}
	self.retireForOwner(ownerId, ipPath.Reverse())
}

// retireReturn is the single-owner client-side form.
func (self *smtpEgressGuard) retireReturn(ipPath *IpPath) {
	self.retireReturnForOwner(Id{}, ipPath)
}

// retireOwner removes every tuple owned by an authenticated provider sender.
// It keeps the sender's connection times, so a sender that disconnects and
// reconnects keeps its count toward MaxOwnerConnectionCount.
func (self *smtpEgressGuard) retireOwner(ownerId Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for key := range self.flows {
		if key.ownerId == ownerId {
			self.deleteFlowWithLock(key)
		}
	}
}

type smtp587Phase uint8

const (
	smtp587Negotiating smtp587Phase = iota
	smtp587ExpectClientHello
)

type smtpFlowState struct {
	memory          natMemoryReservation
	tlsScratch      *smtpTlsScratch
	destinationPort int

	synSeen bool
	synSeq  uint32

	baseSequence uint32
	baseSet      bool
	stream       []byte
	parseOffset  int
	phase587     smtp587Phase

	secure       bool
	rejected     bool
	lastUsed     uint64
	lastUsedTime time.Time
}

// Whether the flow still keeps, or may keep, its pre-encryption prefix.
func (self *smtpFlowState) negotiating() bool {
	return !self.secure && !self.rejected
}

// A finite-profile flow owns TLS scratch on the heap for its whole charged
// lifetime. Keeping the 8-KiB bitset here avoids permanently growing arbitrary
// caller goroutine stacks after their short-lived packet admission is released.
type smtpTlsScratch struct {
	handshake      []byte
	extensionTypes [1024]uint64
}

// smtpEgressGuard keeps only the bounded, pre-encryption prefix of each SMTP
// flow. Once TLS is identified the prefix is discarded and all later sequence
// space stays opaque. A fresh SYN replaces the marker on tuple reuse, while
// RST and FIN retire it. Only a SYN or a payload opens a flow: a bare ACK,
// FIN or RST of a tuple the guard does not hold, such as the last ACK of a
// closed connection, passes with nothing to inspect, so a closed connection
// holds no slot of the flow bounds (SmtpGuardSettings).
//
// The guard also limits how many mail connections each owner opens in a
// rolling window (SmtpGuardSettings.MaxOwnerConnectionCount), so a client
// cannot send bulk mail from a provider's address. It counts the SYNs that
// open a flow, as the provider's nat opens an upstream connection only on a
// SYN, and keeps each owner's connection times apart from its flows.
//
// One lock is intentionally sufficient: it is touched only by the submission
// ports (465, 587 and their alternates), and a single SMTP stream's packets
// are ordered through the lock. The map and every field have useful zero
// values, which keeps fixture-built clients safe: nil settings take
// DefaultSmtpGuardSettings at the first inspection.
type smtpEgressGuard struct {
	memoryBudget *TransferMemoryBudget
	// The room the guard's claims leave its ledger for the flows to move data
	// (natFlowProgressByteCount at its nat's mtu), as a flow's lifetime claim
	// leaves it (reserveNatFlowMemory): a flow's prefix is held until the flow
	// ends or idles out, and its owner's connection times for the window.
	progressByteCount ByteCount
	settings          *SmtpGuardSettings
	stateLock         sync.Mutex
	flows             map[smtpFlowKey]*smtpFlowState
	// the flows that are negotiating (smtpFlowState.negotiating)
	negotiatingFlowCount int
	clock                uint64
	timeNow              func() time.Time
	nextIdleReapTime     time.Time
	// each owner's mail connections in the window
	ownerConnections map[Id]*smtpOwnerConnections
	// the time the connection offsets count from, the guard's first
	// connection check; it keeps the clock's monotonic reading
	connectionTimeOrigin time.Time
}

// One owner's mail connections in the window: their start times as offsets
// from the guard's connectionTimeOrigin, oldest first. The offsets have the
// capacity of SmtpGuardSettings.MaxOwnerConnectionCount from the start, and the
// record is charged to the guard's memory budget for as long as it is kept.
type smtpOwnerConnections struct {
	memory       natMemoryReservation
	startOffsets []time.Duration
}

// Drops the start times that are window or more before nowOffset.
func (self *smtpOwnerConnections) expire(nowOffset time.Duration, window time.Duration) {
	expiredCount := 0
	for expiredCount < len(self.startOffsets) && window <= nowOffset-self.startOffsets[expiredCount] {
		expiredCount += 1
	}
	if 0 < expiredCount {
		keptCount := copy(self.startOffsets, self.startOffsets[expiredCount:])
		self.startOffsets = self.startOffsets[:keptCount]
	}
}

// What one owner's record is charged: the record and its map slot, and its
// offsets.
func smtpOwnerConnectionsByteCount(maxOwnerConnectionCount int) ByteCount {
	return natSmtpOwnerConnectionsFixedBytes + ByteCount(maxOwnerConnectionCount)*8
}

func (self *smtpEgressGuard) inspect(ipPath *IpPath, payload []byte) smtpEgressVerdict {
	return self.inspectForOwnerResult(Id{}, ipPath, payload).verdict
}

// inspectForOwner is the provider-side form of inspect. The authenticated
// source id is part of the key because separate remote clients commonly use
// identical tunnel addresses and ephemeral TCP tuples.
func (self *smtpEgressGuard) inspectForOwner(
	ownerId Id,
	ipPath *IpPath,
	payload []byte,
) smtpEgressVerdict {
	return self.inspectForOwnerResult(ownerId, ipPath, payload).verdict
}

// Performs one atomic state-machine step and reports any new terminal state.
func (self *smtpEgressGuard) inspectForOwnerResult(
	ownerId Id,
	ipPath *IpPath,
	payload []byte,
) smtpEgressInspection {
	if !smtpNeedsEncryptionInspection(ipPath) {
		return smtpEgressInspection{verdict: smtpEgressNotApplicable}
	}
	key, ok := smtpFlowKeyForOwnerPath(ownerId, ipPath)
	if !ok {
		return smtpEgressInspection{
			verdict:        smtpEgressReject,
			becameRejected: true,
		}
	}

	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.flows == nil {
		self.flows = map[smtpFlowKey]*smtpFlowState{}
	}
	now := self.currentTimeWithLock()
	self.reapIdleFlowsWithLock(now)
	if ipPath.Rst {
		self.deleteFlowWithLock(key)
		return smtpEgressInspection{verdict: smtpEgressAllow}
	}
	if ipPath.Fin {
		// A FIN may carry the last payload bytes, so inspect it before retiring
		// the tuple. A retransmitted FIN also leaves no empty replacement state.
		defer self.deleteFlowWithLock(key)
	}

	flow := self.flows[key]
	segmentSequence := ipPath.SequenceNumber
	if ipPath.Syn {
		segmentSequence += 1
		if flow == nil || !flow.synSeen || flow.synSeq != ipPath.SequenceNumber {
			// a new connection, which counts toward the owner's limit only
			// once it is admitted
			if !self.connectionAllowedWithLock(key.ownerId, now) {
				return smtpEgressInspection{
					verdict:           smtpEgressReject,
					becameRejected:    true,
					connectionLimited: true,
				}
			}
			var admitted bool
			flow, admitted = self.newFlowWithLock(key, ipPath.DestinationPort, now)
			if !admitted {
				return smtpEgressInspection{
					verdict:        smtpEgressReject,
					becameRejected: true,
				}
			}
			if !self.recordConnectionWithLock(key.ownerId, now) {
				self.deleteFlowWithLock(key)
				return smtpEgressInspection{
					verdict:        smtpEgressReject,
					becameRejected: true,
				}
			}
			flow.synSeen = true
			flow.synSeq = ipPath.SequenceNumber
			flow.baseSequence = segmentSequence
			flow.baseSet = true
		}
	} else if flow == nil {
		if len(payload) == 0 {
			// a bare ACK or FIN of a tuple the guard does not hold, such as
			// the last ACK after a FIN or RST retired it, has nothing to
			// inspect. A flow opened for it would hold its slots until the
			// idle reap; the tuple's next SYN or payload opens one.
			return smtpEgressInspection{verdict: smtpEgressAllow}
		}
		var admitted bool
		flow, admitted = self.newFlowWithLock(key, ipPath.DestinationPort, now)
		if !admitted {
			return smtpEgressInspection{
				verdict:        smtpEgressReject,
				becameRejected: true,
			}
		}
	}

	self.clock += 1
	flow.lastUsed = self.clock
	flow.lastUsedTime = now
	if flow.rejected {
		return smtpEgressInspection{verdict: smtpEgressReject}
	}
	if len(payload) == 0 {
		return smtpEgressInspection{verdict: smtpEgressAllow}
	}
	if !flow.baseSet {
		flow.baseSequence = segmentSequence
		flow.baseSet = true
	}
	wasSecure := flow.secure
	if !flow.inspectPayload(segmentSequence, payload) {
		if flow.negotiating() {
			self.negotiatingFlowCount -= 1
		}
		flow.stream = nil
		flow.parseOffset = 0
		flow.rejected = true
		return smtpEgressInspection{
			verdict:        smtpEgressReject,
			becameRejected: true,
		}
	}
	if !wasSecure && flow.secure {
		self.negotiatingFlowCount -= 1
		return smtpEgressInspection{
			verdict:      smtpEgressAllow,
			becameSecure: true,
		}
	}
	return smtpEgressInspection{verdict: smtpEgressAllow}
}

// settingsWithLock returns the guard's settings, the defaults when it was
// given none. Caller holds stateLock.
func (self *smtpEgressGuard) settingsWithLock() *SmtpGuardSettings {
	if self.settings == nil {
		self.settings = DefaultSmtpGuardSettings()
	}
	return self.settings
}

// currentTimeWithLock returns the guard's time source. Caller holds stateLock.
func (self *smtpEgressGuard) currentTimeWithLock() time.Time {
	if self.timeNow != nil {
		return self.timeNow()
	}
	return time.Now()
}

// reapIdleFlowsWithLock periodically retires abandoned tuples. Caller holds
// stateLock. Packet-driven reaping avoids a background goroutine and still
// cleans the bounded table before a newly observed flow is admitted.
func (self *smtpEgressGuard) reapIdleFlowsWithLock(now time.Time) {
	if !self.nextIdleReapTime.IsZero() && now.Before(self.nextIdleReapTime) {
		return
	}
	for key, flow := range self.flows {
		if !flow.lastUsedTime.IsZero() &&
			!now.Before(flow.lastUsedTime.Add(smtpFlowIdleTimeout)) {
			self.deleteFlowWithLock(key)
		}
	}
	if 0 < len(self.ownerConnections) {
		// an owner whose connections have all left the window frees its slot
		nowOffset := self.connectionOffsetWithLock(now)
		window := self.settingsWithLock().OwnerConnectionWindow
		for ownerId, connections := range self.ownerConnections {
			connections.expire(nowOffset, window)
			if len(connections.startOffsets) == 0 {
				connections.memory.release()
				delete(self.ownerConnections, ownerId)
			}
		}
	}
	self.nextIdleReapTime = now.Add(smtpFlowIdleReapInterval)
}

// connectionOffsetWithLock returns now as an offset from the guard's
// connection time origin, which the first call sets. Caller holds stateLock.
func (self *smtpEgressGuard) connectionOffsetWithLock(now time.Time) time.Duration {
	if self.connectionTimeOrigin.IsZero() {
		self.connectionTimeOrigin = now
	}
	return now.Sub(self.connectionTimeOrigin)
}

// connectionAllowedWithLock reports whether ownerId may open another mail
// connection at now: fewer than MaxOwnerConnectionCount in the window, and a
// slot for a new owner's times. It only expires the owner's old times, and
// allocates nothing, so a refused SYN costs nothing. Caller holds stateLock.
func (self *smtpEgressGuard) connectionAllowedWithLock(ownerId Id, now time.Time) bool {
	settings := self.settingsWithLock()
	if settings.OwnerConnectionWindow <= 0 || settings.MaxOwnerConnectionCount <= 0 {
		return true
	}
	connections := self.ownerConnections[ownerId]
	if connections == nil {
		return settings.MaxConnectionOwnerCount <= 0 ||
			len(self.ownerConnections) < settings.MaxConnectionOwnerCount
	}
	connections.expire(self.connectionOffsetWithLock(now), settings.OwnerConnectionWindow)
	return len(connections.startOffsets) < settings.MaxOwnerConnectionCount
}

// recordConnectionWithLock counts an admitted connection of ownerId at now,
// after connectionAllowedWithLock allowed it. A new owner's record is charged
// to the memory budget; false means the charge was refused, and the caller
// refuses the connection. Caller holds stateLock.
func (self *smtpEgressGuard) recordConnectionWithLock(ownerId Id, now time.Time) bool {
	settings := self.settingsWithLock()
	if settings.OwnerConnectionWindow <= 0 || settings.MaxOwnerConnectionCount <= 0 {
		return true
	}
	connections := self.ownerConnections[ownerId]
	if connections == nil {
		memory, admitted := reserveNatFlowMemory(
			self.memoryBudget,
			smtpOwnerConnectionsByteCount(settings.MaxOwnerConnectionCount),
			self.progressByteCount,
		)
		if !admitted {
			return false
		}
		connections = &smtpOwnerConnections{
			memory:       memory,
			startOffsets: make([]time.Duration, 0, settings.MaxOwnerConnectionCount),
		}
		if self.ownerConnections == nil {
			self.ownerConnections = map[Id]*smtpOwnerConnections{}
		}
		self.ownerConnections[ownerId] = connections
	}
	connections.startOffsets = append(connections.startOffsets, self.connectionOffsetWithLock(now))
	return true
}

// ownerFlowCountWithLock returns the number of provider-side flows belonging
// to ownerId. Caller holds stateLock.
func (self *smtpEgressGuard) ownerFlowCountWithLock(ownerId Id) int {
	count := 0
	for key := range self.flows {
		if key.ownerId == ownerId {
			count += 1
		}
	}
	return count
}

// Allocates state without evicting a live tuple. Overflow is rejected so one
// sender, or a group of senders, cannot reset an admitted flow. A new flow is
// negotiating, so a full negotiating count refuses it too, even when it would
// replace a secure or rejected tuple. Caller holds stateLock and has already
// reaped idle flows.
func (self *smtpEgressGuard) newFlowWithLock(
	key smtpFlowKey,
	destinationPort int,
	now time.Time,
) (*smtpFlowState, bool) {
	settings := self.settingsWithLock()
	replaced, replacing := self.flows[key]
	if !replacing && key.ownerId != (Id{}) && 0 < settings.MaxOwnerFlowCount &&
		settings.MaxOwnerFlowCount <= self.ownerFlowCountWithLock(key.ownerId) {
		return nil, false
	}
	if !replacing && 0 < settings.MaxFlowCount && settings.MaxFlowCount <= len(self.flows) {
		return nil, false
	}
	if self.memoryBudget == nil && 0 < settings.MaxNegotiatingFlowCount {
		negotiatingFlowCount := self.negotiatingFlowCount
		if replacing && replaced.negotiating() {
			negotiatingFlowCount -= 1
		}
		if settings.MaxNegotiatingFlowCount <= negotiatingFlowCount {
			return nil, false
		}
	}
	memory, admitted := reserveNatFlowMemory(self.memoryBudget, natSmtpFlowBytes, self.progressByteCount)
	if !admitted {
		return nil, false
	}
	flow := &smtpFlowState{
		memory:          memory,
		destinationPort: destinationPort,
		lastUsedTime:    now,
	}
	if memory.budget != nil {
		flow.tlsScratch = &smtpTlsScratch{handshake: make([]byte, 0, smtpMaxTlsClientHelloWireBytes)}
	}
	self.deleteFlowWithLock(key)
	self.flows[key] = flow
	self.negotiatingFlowCount += 1
	return flow, true
}

func (self *smtpEgressGuard) deleteFlowWithLock(key smtpFlowKey) {
	if flow := self.flows[key]; flow != nil {
		delete(self.flows, key)
		if flow.negotiating() {
			self.negotiatingFlowCount -= 1
		}
		flow.stream = nil
		flow.tlsScratch = nil
		flow.memory.release()
	}
}

func (self *smtpEgressGuard) close() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for key := range self.flows {
		self.deleteFlowWithLock(key)
	}
	self.flows = nil
	for _, connections := range self.ownerConnections {
		connections.memory.release()
	}
	self.ownerConnections = nil
}

func (self *smtpFlowState) inspectPayload(sequence uint32, payload []byte) bool {
	if self.secure {
		return true
	}

	// TCP serial arithmetic is safe here because the retained prefix is at
	// most about 70 KiB, far below the half-sequence-space ambiguity boundary.
	relative := int64(int32(sequence - self.baseSequence))
	if relative < 0 || int64(len(self.stream)) < relative {
		// A gap cannot be forwarded safely: bytes hidden in the gap could turn
		// an apparently harmless suffix into AUTH or plaintext credentials.
		return false
	}

	offset := int(relative)
	overlap := len(self.stream) - offset
	if len(payload) < overlap {
		overlap = len(payload)
	}
	if 0 < overlap && !bytes.Equal(self.stream[offset:offset+overlap], payload[:overlap]) {
		// A retransmission must reproduce the bytes already validated for that
		// sequence range. Conflicting overlap is a fail-closed stream splice.
		return false
	}
	if overlap == len(payload) {
		return true
	}

	newBytes := payload[overlap:]
	standardPort := smtpStandardPort(self.destinationPort)
	limit := smtpMaxTlsClientHelloWireBytes
	if standardPort == smtpStartTlsPort {
		limit += smtpMaxNegotiationBytes
	}
	remainingCapacity := limit - len(self.stream)
	retainedBytes := newBytes
	if remainingCapacity < len(retainedBytes) {
		retainedBytes = retainedBytes[:remainingCapacity]
	}
	if self.memory.budget != nil && len(self.stream)+len(retainedBytes) > cap(self.stream) {
		// The flow prepaid one complete prefix and parse scratch. Allocate the
		// bounded prefix once, avoiding geometric old/new backing overlap.
		stream := make([]byte, len(self.stream), limit)
		copy(stream, self.stream)
		self.stream = stream
	}
	self.stream = append(self.stream, retainedBytes...)

	var valid bool
	switch standardPort {
	case smtpImplicitTlsPort:
		valid, self.secure = tlsClientHelloStreamWithScratch(self.stream, self.tlsScratch)
	case smtpStartTlsPort:
		valid, self.secure = self.inspect587Stream()
	default:
		return false
	}
	if self.secure {
		// The negotiation bytes have already been accepted. Retaining and
		// comparing them would alias opaque data whenever TCP sequence space wraps.
		self.stream = nil
		self.parseOffset = 0
		return valid
	}
	// More unverified bytes than the bounded prefix can represent fail closed.
	return valid && len(retainedBytes) == len(newBytes)
}

// tlsHandshakeRecordHeaderPrefix validates an incomplete or complete TLS
// Handshake record header.
func tlsHandshakeRecordHeaderPrefix(header []byte) bool {
	for index, value := range header {
		switch index {
		case 0:
			if value != 0x16 {
				return false
			}
		case 1:
			if value != 0x03 {
				return false
			}
		case 2:
			if value < 0x01 || 0x04 < value {
				return false
			}
		}
	}
	if smtpTlsRecordHeaderBytes <= len(header) {
		recordBytes := int(binary.BigEndian.Uint16(header[3:5]))
		if recordBytes == 0 || smtpMaxTlsRecordBytes < recordBytes {
			return false
		}
	}
	return true
}

// validTlsClientHelloBody validates every length-delimited field in a complete
// ClientHello, including the extension vector and duplicate-extension rule.
func validTlsClientHelloBody(body []byte) bool {
	var extensionTypes [1024]uint64
	return validTlsClientHelloBodyWithScratch(body, &extensionTypes)
}

func validTlsClientHelloBodyWithScratch(body []byte, extensionTypes *[1024]uint64) bool {
	if len(body) < 41 || body[0] != 0x03 || body[1] < 0x01 || 0x03 < body[1] {
		return false
	}
	offset := 2 + 32
	sessionIdBytes := int(body[offset])
	offset += 1
	if 32 < sessionIdBytes || len(body) < offset+sessionIdBytes+2 {
		return false
	}
	offset += sessionIdBytes
	cipherSuiteBytes := int(binary.BigEndian.Uint16(body[offset : offset+2]))
	offset += 2
	if cipherSuiteBytes < 2 || cipherSuiteBytes%2 != 0 || len(body) < offset+cipherSuiteBytes+1 {
		return false
	}
	offset += cipherSuiteBytes
	compressionMethodBytes := int(body[offset])
	offset += 1
	if compressionMethodBytes == 0 || len(body) < offset+compressionMethodBytes {
		return false
	}
	offset += compressionMethodBytes
	if offset == len(body) {
		return true
	}
	if len(body) < offset+2 {
		return false
	}
	extensionBytes := int(binary.BigEndian.Uint16(body[offset : offset+2]))
	offset += 2
	if extensionBytes != len(body)-offset {
		return false
	}
	// All extension types fit this exact 8-KiB bitset. An attacker can send
	// thousands of zero-length extensions; a map scales with that count.
	clear(extensionTypes[:])
	for offset < len(body) {
		if len(body) < offset+4 {
			return false
		}
		extensionType := binary.BigEndian.Uint16(body[offset : offset+2])
		extensionDataBytes := int(binary.BigEndian.Uint16(body[offset+2 : offset+4]))
		offset += 4
		word, bit := extensionType/64, uint64(1)<<(extensionType%64)
		if extensionTypes[word]&bit != 0 || len(body) < offset+extensionDataBytes {
			return false
		}
		extensionTypes[word] |= bit
		offset += extensionDataBytes
	}
	return true
}

// tlsClientHelloStream validates complete TLS records until a complete,
// structurally valid ClientHello has arrived. Handshake bytes may span records;
// both logical and wire sizes are bounded before the flow can become secure.
func tlsClientHelloStream(stream []byte) (valid bool, complete bool) {
	return tlsClientHelloStreamWithScratch(stream, nil)
}

func tlsClientHelloStreamWithScratch(stream []byte, scratch *smtpTlsScratch) (valid bool, complete bool) {
	if smtpMaxTlsClientHelloWireBytes < len(stream) {
		return false, false
	}
	var handshake []byte
	if scratch != nil {
		handshake = scratch.handshake[:0]
	} else {
		handshake = make([]byte, 0, len(stream))
	}
	for recordOffset := 0; ; {
		remaining := stream[recordOffset:]
		if len(remaining) < smtpTlsRecordHeaderBytes {
			return tlsHandshakeRecordHeaderPrefix(remaining), false
		}
		header := remaining[:smtpTlsRecordHeaderBytes]
		if !tlsHandshakeRecordHeaderPrefix(header) {
			return false, false
		}
		recordBytes := int(binary.BigEndian.Uint16(header[3:5]))
		recordEnd := recordOffset + smtpTlsRecordHeaderBytes + recordBytes
		if smtpMaxTlsClientHelloWireBytes < recordEnd {
			return false, false
		}
		if len(stream) < recordEnd {
			handshake = append(handshake, stream[recordOffset+smtpTlsRecordHeaderBytes:]...)
			if 0 < len(handshake) && handshake[0] != 0x01 {
				return false, false
			}
			if smtpTlsHandshakeHeaderBytes <= len(handshake) {
				handshakeBodyBytes := int(handshake[1])<<16 |
					int(handshake[2])<<8 |
					int(handshake[3])
				if handshakeBodyBytes < 41 || smtpMaxTlsClientHelloBodyBytes < handshakeBodyBytes {
					return false, false
				}
			}
			return true, false
		}
		handshake = append(handshake, stream[recordOffset+smtpTlsRecordHeaderBytes:recordEnd]...)
		if 0 < len(handshake) && handshake[0] != 0x01 {
			return false, false
		}
		if smtpTlsHandshakeHeaderBytes <= len(handshake) {
			handshakeBodyBytes := int(handshake[1])<<16 |
				int(handshake[2])<<8 |
				int(handshake[3])
			if handshakeBodyBytes < 41 || smtpMaxTlsClientHelloBodyBytes < handshakeBodyBytes {
				return false, false
			}
			handshakeEnd := smtpTlsHandshakeHeaderBytes + handshakeBodyBytes
			if handshakeEnd <= len(handshake) {
				body := handshake[smtpTlsHandshakeHeaderBytes:handshakeEnd]
				var valid bool
				if scratch != nil {
					valid = validTlsClientHelloBodyWithScratch(body, &scratch.extensionTypes)
				} else {
					valid = validTlsClientHelloBody(body)
				}
				if !valid {
					return false, false
				}
				return true, true
			}
		}
		recordOffset = recordEnd
		if recordOffset == len(stream) {
			return true, false
		}
	}
}

func (self *smtpFlowState) inspect587Stream() (valid bool, secure bool) {
	for {
		if self.phase587 == smtp587ExpectClientHello {
			return tlsClientHelloStreamWithScratch(self.stream[self.parseOffset:], self.tlsScratch)
		}
		if self.parseOffset == len(self.stream) {
			return true, false
		}

		remaining := self.stream[self.parseOffset:]
		lineEnd := bytes.Index(remaining, []byte("\r\n"))
		if lineEnd < 0 {
			return len(self.stream) <= smtpMaxNegotiationBytes &&
				validPartialSmtpNegotiationLine(remaining), false
		}
		if smtpMaxCommandLineBytes < lineEnd ||
			bytes.IndexByte(remaining[:lineEnd], '\r') >= 0 ||
			bytes.IndexByte(remaining[:lineEnd], '\n') >= 0 {
			return false, false
		}

		command, ok := completeSmtpNegotiationCommand(remaining[:lineEnd])
		if !ok {
			return false, false
		}
		self.parseOffset += lineEnd + 2
		if smtpMaxNegotiationBytes < self.parseOffset {
			return false, false
		}
		if command == smtpCommandStartTls {
			self.phase587 = smtp587ExpectClientHello
		}
	}
}

type smtpCommand uint8

const (
	smtpCommandEhlo smtpCommand = iota
	smtpCommandHelo
	smtpCommandQuit
	smtpCommandStartTls
)

var smtpNegotiationCommands = [...]struct {
	name    string
	command smtpCommand
}{
	// Keep the pre-TLS vocabulary deliberately smaller than SMTP itself:
	// identify the client, request TLS, or leave. Transaction commands and
	// extensible commands such as NOOP are unnecessary before encryption and
	// could otherwise carry arbitrary caller-supplied text.
	{name: "EHLO", command: smtpCommandEhlo},
	{name: "HELO", command: smtpCommandHelo},
	{name: "QUIT", command: smtpCommandQuit},
	{name: "STARTTLS", command: smtpCommandStartTls},
}

func validPartialSmtpNegotiationLine(line []byte) bool {
	if smtpMaxCommandLineBytes+1 < len(line) {
		return false
	}
	if 0 < len(line) && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	if smtpMaxCommandLineBytes < len(line) {
		return false
	}
	if bytes.IndexByte(line, '\r') >= 0 || bytes.IndexByte(line, '\n') >= 0 ||
		!validSmtpAscii(line) {
		return false
	}

	token, argument, separated := splitSmtpCommand(line)
	if !separated {
		for _, candidate := range smtpNegotiationCommands {
			if asciiCasePrefix(candidate.name, token) {
				return true
			}
		}
		return false
	}

	command, ok := smtpNegotiationCommand(token)
	if !ok {
		return false
	}
	switch command {
	case smtpCommandEhlo, smtpCommandHelo:
		return true
	case smtpCommandQuit, smtpCommandStartTls:
		return len(bytes.Trim(argument, " \t")) == 0
	default:
		return false
	}
}

func completeSmtpNegotiationCommand(line []byte) (smtpCommand, bool) {
	if len(line) == 0 || !validSmtpAscii(line) {
		return 0, false
	}
	token, argument, _ := splitSmtpCommand(line)
	command, ok := smtpNegotiationCommand(token)
	if !ok {
		return 0, false
	}
	switch command {
	case smtpCommandEhlo, smtpCommandHelo:
		if len(bytes.Trim(argument, " \t")) == 0 {
			return 0, false
		}
	case smtpCommandQuit, smtpCommandStartTls:
		if len(bytes.Trim(argument, " \t")) != 0 {
			return 0, false
		}
	}
	return command, true
}

func splitSmtpCommand(line []byte) (token []byte, argument []byte, separated bool) {
	for index, value := range line {
		if value == ' ' || value == '\t' {
			return line[:index], line[index+1:], true
		}
	}
	return line, nil, false
}

func smtpNegotiationCommand(token []byte) (smtpCommand, bool) {
	for _, candidate := range smtpNegotiationCommands {
		if asciiCaseEqual(candidate.name, token) {
			return candidate.command, true
		}
	}
	return 0, false
}

func asciiCasePrefix(candidate string, prefix []byte) bool {
	if len(candidate) < len(prefix) {
		return false
	}
	return asciiCaseEqual(candidate[:len(prefix)], prefix)
}

func asciiCaseEqual(candidate string, value []byte) bool {
	if len(candidate) != len(value) {
		return false
	}
	for index, b := range value {
		if 'a' <= b && b <= 'z' {
			b -= 'a' - 'A'
		}
		if candidate[index] != b {
			return false
		}
	}
	return true
}

func validSmtpAscii(value []byte) bool {
	for _, b := range value {
		if b == '\t' {
			continue
		}
		if b < 0x20 || 0x7e < b {
			return false
		}
	}
	return true
}

// tcpRstForPolicyReject returns an RFC 793 reset addressed to the source of a
// rejected TCP packet. It shares the LocalUserNat orphan-reset builder so ACK
// and sequence behavior, IP checksums, and TCP checksums stay identical.
func tcpRstForPolicyReject(packet []byte) []byte {
	if len(packet) == 0 {
		return nil
	}
	ipVersion := int(packet[0] >> 4)
	var ipProtocol ipProtocolNumber
	var sourceIp net.IP
	var destinationIp net.IP
	var transport []byte
	var ok bool
	switch ipVersion {
	case 4:
		ipProtocol, sourceIp, destinationIp, transport, ok = parseIpv4(packet)
	case 6:
		ipProtocol, sourceIp, destinationIp, transport, ok = parseIpv6(packet)
	default:
		return nil
	}
	if !ok || ipProtocol != ipProtocolNumberTcp {
		return nil
	}
	var tcp parsedTcp
	if !parseTcpPacket(sourceIp, destinationIp, transport, &tcp) || tcp.rst {
		return nil
	}
	return tcpRstForOrphan(ipVersion, &tcp)
}

func deliverTcpPolicyReset(
	receive ReceivePacketFunction,
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packet []byte,
) {
	reset := tcpRstForPolicyReject(packet)
	if reset == nil {
		return
	}
	defer MessagePoolReturn(reset)
	if receive != nil {
		HandleError(func() {
			receive(source, provideMode, ipPath, reset)
		})
	}
}
