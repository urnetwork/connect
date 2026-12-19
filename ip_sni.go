package connect

// Passive TLS SNI capture for egress TCP/443 flows (QUIC's UDP/443 Initials are
// ip_sni_quic.go's): the mux observes the ClientHello
// of each new HTTPS flow, extracts the Server Name Indication, and records the
// destination ip -> server name into the reverse index (firing the learned callbacks
// that invalidate stale block-action decisions). It never claims a flow — the packet
// always passes through unchanged — so it is a pure enrichment: it names flows the DNS
// path can't (a client dialing from its own long-TTL DNS cache emits no query the mux
// sees, so without this the block-action feed and ServerName path affinity fall back to
// the bare ip). ClientHellos split across TCP segments are reassembled in a bounded
// buffer. An ECH-protected ClientHello still carries a cleartext OUTER server_name (the
// client-facing server): ECH hides the exact destination hostname but not the trust
// domain, so when the encrypted_client_hello extension is present the outer name is
// reduced to its registrable (eTLD+1) domain before recording — the destination
// controls that domain, but the outer name is NEVER recorded as the precise host.

import (
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/publicsuffix"
)

const (
	tlsRecordTypeHandshake  = 0x16
	tlsVersionMajor         = 0x03
	tlsHandshakeClientHello = 0x01
	tlsExtensionServerName  = 0x0000
	// encrypted_client_hello (draft-ietf-tls-esni). Its presence means the
	// cleartext server_name is the OUTER (client-facing) name, not the
	// destination host.
	tlsExtensionEncryptedClientHello = 0xfe0d
	tlsSniTypeHostName               = 0x00

	// sniMaxClientHelloBytes caps the bytes buffered per flow while reassembling a
	// split ClientHello. A TLS record can be up to 16 KiB, and modern padded or
	// post-quantum ClientHellos can legitimately exceed 8 KiB. Keep the complete
	// record ceiling while preserving a fixed bound for malformed input.
	sniMaxClientHelloBytes = 16*1024 + 5
)

// SniSettings bounds the reassembly of ClientHellos split across segments,
// which the upgrade mux's sni capture does to read their server names
// (UpgradeMuxSettings.Sni), and of the ClientHellos QUIC Initials carry
// (ip_sni_quic.go). A local app chooses how much of a ClientHello it sends,
// and whether it ever finishes. The mux also charges what the capture holds to
// its dns memory target (DnsUpgradeSettings.MemoryTarget), which follows the
// owner's memory budget and can allow less than these.
type SniSettings struct {
	// MaxFlows caps the flows whose split ClientHello is reassembled at once;
	// a new partial past it drops the oldest. 128: a ClientHello completes
	// within a round trip, so partials are transient, and a page load opens a
	// few dozen TLS flows at once. Non-positive reassembles none (a split
	// ClientHello goes unnamed).
	MaxFlows int
	// MaxBufferedByteCount bounds what the partials hold together (the
	// capacity of each partial's buffer, up to sniMaxClientHelloBytes of
	// record grown by append to about 21 KiB); past it the oldest partials
	// are dropped first, then a partial that alone passes it. 512 KiB: an
	// honest partial is one or two segments (a post-quantum ClientHello spans
	// two that arrive together), so MaxFlows of them fit in about 384 KiB,
	// while partials stalled at the full record fit about 24, not 128 (2.7
	// MiB). Non-positive is no byte bound of its own.
	MaxBufferedByteCount ByteCount
	// FlowTimeout is how long a partial waits for the rest of its ClientHello.
	// Every segment the sniffer takes its lock for drops the partials past it,
	// once the oldest is, so abandoned partials go with the next TLS traffic,
	// and MaxBufferedByteCount bounds them until then. 10 seconds: far past a
	// round trip. Non-positive keeps a partial until it is evicted.
	FlowTimeout time.Duration
	// QuicMaxPackets caps the client Initials of one QUIC flow decrypted to
	// read its ClientHello (ip_sni_quic.go); past it the flow is done, named
	// or not, and its later Initials are not read. The QUIC flows are held in
	// their own table, under MaxFlows, MaxBufferedByteCount and FlowTimeout
	// like the partials. 4: a ClientHello with a post-quantum key share spans
	// two Initials, a large one three, and a lost one's retransmission one
	// more. Non-positive reads no QUIC Initial (QUIC destinations go unnamed).
	QuicMaxPackets int
	// QuicMaxClientHelloByteCount bounds the ClientHello reassembled from one
	// QUIC flow's CRYPTO frames; a longer hello is left unnamed. 8 KiB: about
	// four times a post-quantum hello, and more than QuicMaxPackets Initials
	// carry on a 1500-byte path. Non-positive reads no QUIC Initial.
	QuicMaxClientHelloByteCount ByteCount
}

// The sni capture's defaults, a new instance on every call.
func DefaultSniSettings() *SniSettings {
	return &SniSettings{
		MaxFlows:                    128,
		MaxBufferedByteCount:        kib(512),
		FlowTimeout:                 10 * time.Second,
		QuicMaxPackets:              4,
		QuicMaxClientHelloByteCount: kib(8),
	}
}

// sniFlowKey identifies a client TCP flow (the 4-tuple) for ClientHello reassembly.
type sniFlowKey struct {
	srcAddr netip.Addr
	srcPort uint16
	dstAddr netip.Addr
	dstPort uint16
}

// tlsSegment is a TCP/443 segment's flow identity and payload, or a UDP/443
// datagram's (a QUIC Initial, ip_sni_quic.go), extracted from a raw packet without
// allocation. payload aliases the packet buffer — copy before retaining.
type tlsSegment struct {
	flow    sniFlowKey
	payload []byte
}

type sniPartial struct {
	buf        []byte
	total      int // the full TLS record length (5 + record body), the reassembly target
	firstNanos int64
	// what the partial is charged to the sniffer's memory target
	// (sniPartialByteCount)
	chargeByteCount ByteCount
}

// Estimates of Go object sizes, what a partial and a QUIC flow hold beside
// their buffer: the object, and its slot in its table with the table at its
// emptiest, just after it doubled. Measured as the live heap of fresh
// processes holding 20 to 128 of them: about 220 and 560 bytes each, less the
// reading's own noise of about 5 KiB.
const (
	sniPartialBaseByteCount  ByteCount = 256
	quicSniFlowBaseByteCount ByteCount = 576
)

// The bytes a partial holds: its buffer's whole allocation, which append makes
// the capacity say, and the partial itself.
func sniPartialByteCount(partial *sniPartial) ByteCount {
	return sniPartialBaseByteCount + ByteCount(cap(partial.buf))
}

// sniSniffer extracts the TLS SNI from the ClientHello of egress TCP/443 flows and
// records dst_ip -> server_name via record. Self-contained + independently testable: it
// holds no tun/mux, reassembles split ClientHellos in a buffer bounded by its settings,
// and never retains a reference to a packet buffer.
//
// Each partial and QUIC flow is charged to the owner's dns memory target while the
// sniffer holds it (chargeLocked), as retained state: without waiting, and never into the
// headroom kept for the dns requests. When the target lacks the room, the ones that have
// waited longest go, then the one that asked, and its flow goes unnamed; a ClientHello
// that is whole once its segment arrives holds nothing and is always read. The target's
// lock is taken under the sniffer's, never the reverse.
type sniSniffer struct {
	// settings returns the live settings, read at each locked segment; a nil
	// result uses defaultSettings (DefaultSniSettings).
	settings        func() *SniSettings
	defaultSettings *SniSettings
	// the target the partials and QUIC flows are charged to; nil bounds nothing
	memoryTarget *MemoryTarget
	// record is called with a captured (dstAddr, serverName), outside the sniffer lock.
	record func(dstAddr netip.Addr, serverName string)

	lock     sync.Mutex
	partials map[sniFlowKey]*sniPartial
	// what the partials hold, the capacity of each buffer
	bufferedByteCount int
	// the bytes the partials and the QUIC flows are charged to memoryTarget:
	// the sum of their chargeByteCount
	chargeByteCount ByteCount
	// the owner closed: nothing is held any more
	closed bool
	// the earliest time (unix nanos) a partial passes FlowTimeout, or earlier:
	// a locked segment past it drops every expired partial. Zero when none can
	// expire.
	nextSweepNanos int64
	// partialCount mirrors len(partials) for a lock-free fast path: a non-ClientHello
	// segment with no reassembly in flight is ignored without taking the lock.
	partialCount atomic.Int64

	// the QUIC flows whose Initials are read (ip_sni_quic.go): in progress,
	// or done and kept so their later Initials are not read again
	quicFlows map[sniFlowKey]*quicSniFlow
	// what the QUIC flows hold, the capacity of each buffer
	quicBufferedByteCount int
	// as nextSweepNanos, for the QUIC flows
	quicNextSweepNanos int64
	// the decrypted Initial, reused by each one under the lock
	quicScratch []byte
}

func newSniSniffer(settings func() *SniSettings, memoryTarget *MemoryTarget, record func(dstAddr netip.Addr, serverName string)) *sniSniffer {
	return &sniSniffer{
		settings:        settings,
		defaultSettings: DefaultSniSettings(),
		memoryTarget:    memoryTarget,
		record:          record,
		partials:        map[sniFlowKey]*sniPartial{},
		quicFlows:       map[sniFlowKey]*quicSniFlow{},
	}
}

func (self *sniSniffer) currentSettings() *SniSettings {
	if self.settings != nil {
		if settings := self.settings(); settings != nil {
			return settings
		}
	}
	return self.defaultSettings
}

// observe inspects one egress TCP/443 packet: if it starts (or continues) a ClientHello,
// the SNI is extracted once the record is complete and recorded. Never claims the flow.
// observe parses an egress packet and, if it is TCP/443, feeds it to the reassembler. The
// mux hot path avoids this second parse by calling observeSegment directly with the segment
// peekClaim already extracted; observe remains for callers (tests) that start from a packet.
func (self *sniSniffer) observe(packet []byte) {
	if seg, ok := peekTlsSegment(packet); ok {
		self.observeSegment(seg)
	}
}

// observeSegment reassembles a TCP/443 flow toward a complete ClientHello and records the SNI
// name when one is recovered. seg is the already-extracted flow 4-tuple and TCP payload.
func (self *sniSniffer) observeSegment(seg tlsSegment) {
	total, isHello := clientHelloRecordLen(seg.payload)
	// fast path: a non-ClientHello segment is only interesting as a continuation of a
	// flow already being reassembled; skip the lock when nothing is pending
	if !isHello && self.partialCount.Load() == 0 {
		return
	}

	var name string
	var dstAddr netip.Addr
	func() {
		self.lock.Lock()
		defer self.lock.Unlock()

		settings := self.currentSettings()
		nowNanos := time.Now().UnixNano()
		self.sweepExpiredLocked(settings, nowNanos)
		partial := self.partials[seg.flow]
		if partial == nil && !isHello {
			// a continuation for a flow we aren't reassembling (or an expired one)
			return
		}

		var record []byte
		var recordTotal int
		if partial != nil {
			// continuation: append, bounded by the per-flow cap
			if room := sniMaxClientHelloBytes - len(partial.buf); 0 < room {
				add := seg.payload
				if room < len(add) {
					add = add[:room]
				}
				previousCap := cap(partial.buf)
				partial.buf = append(partial.buf, add...)
				self.bufferedByteCount += cap(partial.buf) - previousCap
				if !self.fitLocked(settings, seg.flow) {
					return
				}
			}
			record = partial.buf
			recordTotal = partial.total
		} else {
			record = seg.payload
			recordTotal = total
		}

		if len(record) < recordTotal && len(record) < sniMaxClientHelloBytes {
			// the record isn't complete yet — buffer this flow for the continuation
			if partial == nil && 0 < settings.MaxFlows && !self.closed {
				if settings.MaxFlows <= len(self.partials) {
					self.evictOldestLocked()
				}
				// append, so the capacity counted is the whole allocation
				buf := append([]byte(nil), seg.payload...)
				self.partials[seg.flow] = &sniPartial{
					buf:        buf,
					total:      total,
					firstNanos: nowNanos,
				}
				self.bufferedByteCount += cap(buf)
				self.partialCount.Store(int64(len(self.partials)))
				if 0 < settings.FlowTimeout {
					if deadlineNanos := nowNanos + int64(settings.FlowTimeout); self.nextSweepNanos == 0 || deadlineNanos < self.nextSweepNanos {
						self.nextSweepNanos = deadlineNanos
					}
				}
				self.fitLocked(settings, seg.flow)
			}
			if partial := self.partials[seg.flow]; partial != nil {
				if !self.chargeLocked(&partial.chargeByteCount, sniPartialByteCount(partial), partial, nil) {
					self.deleteLocked(seg.flow, partial)
				}
			}
			return
		}

		// the record is complete (or hit the cap): parse it and retire the flow
		if partial != nil {
			self.deleteLocked(seg.flow, partial)
		}
		parseLen := recordTotal
		if len(record) < parseLen {
			parseLen = len(record)
		}
		name = sniRecordName(sniFromClientHello(record[:parseLen]))
		dstAddr = seg.flow.dstAddr
	}()

	// record outside the lock: it fires the reverse index's learned callbacks, which
	// reach into the multi-client — never hold the sniffer lock across that
	if name != "" {
		self.record(dstAddr, name)
	}
}

// deleteLocked retires one partial reassembly and what it held.
func (self *sniSniffer) deleteLocked(key sniFlowKey, partial *sniPartial) {
	delete(self.partials, key)
	self.bufferedByteCount -= cap(partial.buf)
	self.partialCount.Store(int64(len(self.partials)))
	self.chargeLocked(&partial.chargeByteCount, 0, partial, nil)
}

// chargeLocked moves what keepPartial or keepFlow is charged, heldChargeByteCount, to
// byteCount. A shrink always succeeds. What it gains is taken from the memory target
// (reserveDnsTargetRetained), the partials and QUIC flows that have waited longest, other
// than keepPartial and keepFlow, going while the target lacks the room. False, with the
// charge as it was, when letting all of them go would not make it.
func (self *sniSniffer) chargeLocked(heldChargeByteCount *ByteCount, byteCount ByteCount, keepPartial *sniPartial, keepFlow *quicSniFlow) bool {
	if byteCount < *heldChargeByteCount {
		self.memoryTarget.Release(*heldChargeByteCount - byteCount)
	} else if gainByteCount := byteCount - *heldChargeByteCount; 0 < gainByteCount {
		evict := func() bool {
			return self.evictLongestHeldLocked(keepPartial, keepFlow)
		}
		if !reserveDnsTargetRetained(self.memoryTarget, gainByteCount, self.chargeByteCount-*heldChargeByteCount, evict) {
			return false
		}
	}
	self.chargeByteCount += byteCount - *heldChargeByteCount
	*heldChargeByteCount = byteCount
	return true
}

// evictLongestHeldLocked drops the partial or QUIC flow that has waited longest, other
// than keepPartial and keepFlow. False when there is none.
func (self *sniSniffer) evictLongestHeldLocked(keepPartial *sniPartial, keepFlow *quicSniFlow) bool {
	var partialKey sniFlowKey
	var longestPartial *sniPartial
	for key, partial := range self.partials {
		if partial != keepPartial && (longestPartial == nil || partial.firstNanos < longestPartial.firstNanos) {
			partialKey = key
			longestPartial = partial
		}
	}
	var flowKey sniFlowKey
	var longestFlow *quicSniFlow
	for key, flow := range self.quicFlows {
		if flow != keepFlow && (longestFlow == nil || flow.firstNanos < longestFlow.firstNanos) {
			flowKey = key
			longestFlow = flow
		}
	}
	switch {
	case longestPartial != nil && (longestFlow == nil || longestPartial.firstNanos <= longestFlow.firstNanos):
		self.deleteLocked(partialKey, longestPartial)
		return true
	case longestFlow != nil:
		self.deleteQuicLocked(flowKey, longestFlow)
		return true
	default:
		return false
	}
}

// sweepExpiredLocked drops every partial past FlowTimeout, once nowNanos is past
// the earliest deadline, so an abandoned partial does not wait for a newer one to
// evict it. Most segments compare one time.
func (self *sniSniffer) sweepExpiredLocked(settings *SniSettings, nowNanos int64) {
	if self.nextSweepNanos == 0 || nowNanos <= self.nextSweepNanos {
		return
	}
	self.nextSweepNanos = 0
	if settings.FlowTimeout <= 0 {
		return
	}
	for key, partial := range self.partials {
		deadlineNanos := partial.firstNanos + int64(settings.FlowTimeout)
		if deadlineNanos < nowNanos {
			self.deleteLocked(key, partial)
		} else if self.nextSweepNanos == 0 || deadlineNanos < self.nextSweepNanos {
			self.nextSweepNanos = deadlineNanos
		}
	}
}

// fitLocked drops the oldest partials other than keep until what the partials hold
// fits MaxBufferedByteCount, then keep itself if it alone does not fit. Returns
// whether keep is still reassembled.
func (self *sniSniffer) fitLocked(settings *SniSettings, keep sniFlowKey) bool {
	for 0 < settings.MaxBufferedByteCount && int(settings.MaxBufferedByteCount) < self.bufferedByteCount {
		var oldestKey sniFlowKey
		var oldest *sniPartial
		for key, partial := range self.partials {
			if key != keep && (oldest == nil || partial.firstNanos < oldest.firstNanos) {
				oldestKey = key
				oldest = partial
			}
		}
		if oldest == nil {
			if partial := self.partials[keep]; partial != nil {
				self.deleteLocked(keep, partial)
			}
			return false
		}
		self.deleteLocked(oldestKey, oldest)
	}
	return true
}

// evictOldestLocked drops the least-recently-started partial reassembly (approximate:
// the one that has waited longest for its continuation, most likely abandoned).
func (self *sniSniffer) evictOldestLocked() {
	var oldestKey sniFlowKey
	var oldest *sniPartial
	for key, partial := range self.partials {
		if oldest == nil || partial.firstNanos < oldest.firstNanos {
			oldestKey = key
			oldest = partial
		}
	}
	if oldest != nil {
		self.deleteLocked(oldestKey, oldest)
	}
}

// shed drops all in-flight reassemblies under host memory pressure. Captured names are
// already recorded in the reverse index; only the transient partials are released.
func (self *sniSniffer) shed() {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.clearLocked()
}

// reclaim lets the partials and QUIC flows that have waited longest go until they give at
// least byteCount back to the memory target, or none are left, and returns what they gave
// back: in-flight dns work that lacks the room goes before them
// (MemoryTarget.AddReclaimer).
func (self *sniSniffer) reclaim(byteCount ByteCount) ByteCount {
	self.lock.Lock()
	defer self.lock.Unlock()
	heldByteCount := self.chargeByteCount
	for heldByteCount-self.chargeByteCount < byteCount && self.evictLongestHeldLocked(nil, nil) {
	}
	return heldByteCount - self.chargeByteCount
}

// close ends the capture with its owner: every partial and QUIC flow goes, with its
// charge, and none is held after it. A ClientHello that arrives whole is still read.
func (self *sniSniffer) close() {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.closed = true
	self.clearLocked()
}

// clearLocked drops every partial and QUIC flow, their tables and the scratch buffer,
// and gives the charges back.
func (self *sniSniffer) clearLocked() {
	self.partials = map[sniFlowKey]*sniPartial{}
	self.bufferedByteCount = 0
	self.nextSweepNanos = 0
	self.partialCount.Store(0)
	self.quicFlows = map[sniFlowKey]*quicSniFlow{}
	self.quicBufferedByteCount = 0
	self.quicNextSweepNanos = 0
	self.quicScratch = nil
	if 0 < self.chargeByteCount {
		self.memoryTarget.Release(self.chargeByteCount)
		self.chargeByteCount = 0
	}
}

// peekTlsSegment extracts the flow 4-tuple and TCP payload of an egress TCP/443 packet
// from the header offsets, without allocating. ok is false for anything that isn't a
// well-formed TCP/443 packet. IPv6 extension headers are walked (ip_ipv6_ext.go); a v6
// fragment has no transport header to read and is not classified. The returned payload
// aliases packet.
func peekTlsSegment(packet []byte) (tlsSegment, bool) {
	if len(packet) < 20 {
		return tlsSegment{}, false
	}
	var ipHeaderLen int
	var ipPayloadEnd int
	var srcAddr, dstAddr netip.Addr
	switch packet[0] >> 4 {
	case 4:
		ihl := int(packet[0]&0x0f) * 4
		if ihl < 20 || len(packet) < ihl {
			return tlsSegment{}, false
		}
		if packet[9] != 6 { // not TCP
			return tlsSegment{}, false
		}
		totalLen := int(packet[2])<<8 | int(packet[3])
		if totalLen < ihl || len(packet) < totalLen {
			// a truncated capture or a bad length: bound to what we actually have
			totalLen = len(packet)
		}
		srcAddr, _ = netip.AddrFromSlice(packet[12:16])
		dstAddr, _ = netip.AddrFromSlice(packet[16:20])
		ipHeaderLen = ihl
		ipPayloadEnd = totalLen
	case 6:
		nextHeader, transportOffset, end, ok := ipv6TransportOffset(packet)
		if !ok || nextHeader != ipProtocolNumberTcp {
			return tlsSegment{}, false
		}
		srcAddr, _ = netip.AddrFromSlice(packet[8:24])
		dstAddr, _ = netip.AddrFromSlice(packet[24:40])
		ipHeaderLen = transportOffset
		ipPayloadEnd = end
	default:
		return tlsSegment{}, false
	}

	return tcpSegment443(packet, ipHeaderLen, ipPayloadEnd, srcAddr, dstAddr)
}

// tcpSegment443 builds the flow 4-tuple and TCP payload from a packet whose IP header has
// already been parsed: ipHeaderLen is the TCP header offset, ipPayloadEnd bounds the L4 data,
// and srcAddr/dstAddr are the parsed IP addresses. ok is false unless this is a well-formed
// TCP segment to port 443. The returned payload aliases packet. This is the shared tail of
// both peekTlsSegment (which parses the IP header itself) and the mux's peekClaim (which has
// already parsed it while classifying), so a TCP/443 packet's headers are walked only once.
func tcpSegment443(packet []byte, ipHeaderLen, ipPayloadEnd int, srcAddr, dstAddr netip.Addr) (tlsSegment, bool) {
	tcp := packet[ipHeaderLen:ipPayloadEnd]
	if len(tcp) < 20 {
		return tlsSegment{}, false
	}
	dstPort := uint16(tcp[2])<<8 | uint16(tcp[3])
	if dstPort != 443 {
		return tlsSegment{}, false
	}
	dataOffset := int(tcp[12]>>4) * 4
	if dataOffset < 20 || len(tcp) < dataOffset {
		return tlsSegment{}, false
	}
	srcPort := uint16(tcp[0])<<8 | uint16(tcp[1])
	return tlsSegment{
		flow: sniFlowKey{
			srcAddr: srcAddr.Unmap(),
			srcPort: srcPort,
			dstAddr: dstAddr.Unmap(),
			dstPort: dstPort,
		},
		payload: tcp[dataOffset:],
	}, true
}

// clientHelloRecordLen reports whether payload begins a TLS handshake record carrying a
// ClientHello, and if so the full record length (5-byte record header + body) — the
// target size for reassembly.
func clientHelloRecordLen(payload []byte) (total int, ok bool) {
	if len(payload) < 6 {
		return 0, false
	}
	if payload[0] != tlsRecordTypeHandshake || payload[1] != tlsVersionMajor {
		return 0, false
	}
	if payload[5] != tlsHandshakeClientHello {
		return 0, false
	}
	recordBodyLen := int(payload[3])<<8 | int(payload[4])
	return 5 + recordBodyLen, true
}

// sniFromClientHello walks a (complete) TLS ClientHello record and returns the SNI
// host_name plus whether the hello carries the encrypted_client_hello extension (in
// which case the name is the OUTER server name — see the header comment). ok is false
// when there is no server_name extension, the hostname is not a plausible host, or the
// record is malformed/truncated. Every field length is bounds checked against the
// remaining bytes — the input is attacker-controlled.
func sniFromClientHello(record []byte) (name string, ech bool, ok bool) {
	// 5-byte record header, then the handshake message
	if len(record) < 9 || record[0] != tlsRecordTypeHandshake {
		return "", false, false
	}
	return sniFromHandshakeClientHello(record[5:])
}

// sniFromHandshakeClientHello is sniFromClientHello for the bare handshake
// message (its 4-byte type and length header, then the body), as QUIC's CRYPTO
// frames carry it with no record layer (ip_sni_quic.go). A message shorter than
// its declared length is read as far as it goes.
func sniFromHandshakeClientHello(b []byte) (name string, ech bool, ok bool) {
	if len(b) < 4 || b[0] != tlsHandshakeClientHello {
		return "", false, false
	}
	hsLen := int(b[1])<<16 | int(b[2])<<8 | int(b[3])
	b = b[4:]
	if len(b) > hsLen {
		b = b[:hsLen]
	}
	// client_version (2) + random (32)
	if len(b) < 34 {
		return "", false, false
	}
	b = b[34:]
	// session_id: 1-byte length + id
	if len(b) < 1 {
		return "", false, false
	}
	sessionIdLen := int(b[0])
	b = b[1:]
	if len(b) < sessionIdLen {
		return "", false, false
	}
	b = b[sessionIdLen:]
	// cipher_suites: 2-byte length + suites
	if len(b) < 2 {
		return "", false, false
	}
	cipherLen := int(b[0])<<8 | int(b[1])
	b = b[2:]
	if len(b) < cipherLen {
		return "", false, false
	}
	b = b[cipherLen:]
	// compression_methods: 1-byte length + methods
	if len(b) < 1 {
		return "", false, false
	}
	compressionLen := int(b[0])
	b = b[1:]
	if len(b) < compressionLen {
		return "", false, false
	}
	b = b[compressionLen:]
	// extensions: 2-byte length + extensions (absent in SSLv3-style hellos)
	if len(b) < 2 {
		return "", false, false
	}
	extensionsLen := int(b[0])<<8 | int(b[1])
	b = b[2:]
	if len(b) > extensionsLen {
		b = b[:extensionsLen]
	}
	// walk EVERY extension: the encrypted_client_hello extension may come
	// before or after server_name, and both must be seen
	for len(b) >= 4 {
		extType := int(b[0])<<8 | int(b[1])
		extLen := int(b[2])<<8 | int(b[3])
		b = b[4:]
		if len(b) < extLen {
			// truncated extension list: keep a name already found (matching
			// the previous first-win behavior), reject when the server_name
			// extension was not yet reached
			if ok {
				break
			}
			return "", false, false
		}
		extData := b[:extLen]
		b = b[extLen:]
		switch extType {
		case tlsExtensionServerName:
			if !ok {
				name, ok = sniFromServerNameExtension(extData)
			}
		case tlsExtensionEncryptedClientHello:
			ech = true
		}
	}
	if !ok {
		return "", false, false
	}
	return name, ech, true
}

// sniRecordName is the name a captured hello records (sniFromClientHello's
// results): its server name, or with ECH only the outer name's registrable
// (eTLD+1) trust domain. The exact destination host is encrypted; the outer
// name must still be under a domain the destination controls, so it is never
// recorded as if it were the precise destination host. Empty when there is no
// name.
func sniRecordName(name string, ech bool, ok bool) string {
	if !ok || name == "" {
		return ""
	}
	if ech {
		return registrableDomain(name)
	}
	return name
}

// registrableDomain reduces a hostname to its registrable (effective-TLD+1)
// domain per the public suffix list, e.g. "ech-front.example-cdn.co.uk" ->
// "example-cdn.co.uk". A name that is itself a public suffix (or otherwise
// has no registrable form) is returned unchanged — it already identifies no
// specific host.
func registrableDomain(name string) string {
	if domain, err := publicsuffix.EffectiveTLDPlusOne(name); err == nil {
		return domain
	}
	return name
}

// sniFromServerNameExtension parses a server_name extension body and returns the first
// host_name entry.
func sniFromServerNameExtension(data []byte) (string, bool) {
	// ServerNameList: 2-byte list length, then entries
	if len(data) < 2 {
		return "", false
	}
	listLen := int(data[0])<<8 | int(data[1])
	data = data[2:]
	if len(data) > listLen {
		data = data[:listLen]
	}
	for len(data) >= 3 {
		nameType := data[0]
		nameLen := int(data[1])<<8 | int(data[2])
		data = data[3:]
		if len(data) < nameLen {
			return "", false
		}
		name := data[:nameLen]
		data = data[nameLen:]
		if nameType == tlsSniTypeHostName {
			return normalizeSni(name)
		}
	}
	return "", false
}

// normalizeSni validates and lowercases a wire SNI host_name, so it keys the reverse
// index consistently with DNS-recorded names and can't inject control bytes into the
// block-action feed or logs. Rejects empty, over-long, or non-hostname bytes.
func normalizeSni(name []byte) (string, bool) {
	if len(name) == 0 || 253 < len(name) {
		return "", false
	}
	for _, c := range name {
		switch {
		case 'a' <= c && c <= 'z':
		case 'A' <= c && c <= 'Z':
		case '0' <= c && c <= '9':
		case c == '.' || c == '-' || c == '_':
		default:
			return "", false
		}
	}
	return strings.ToLower(string(name)), true
}
