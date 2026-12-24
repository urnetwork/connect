package connect

// Passive TLS SNI capture for egress QUIC (UDP/443) flows, the QUIC half of
// ip_sni.go. An app that resolves names itself and then speaks HTTP/3 sends the
// mux no DNS query and no TCP ClientHello, so without this its destination
// address stays nameless and no host rule (a "*.<base>" local route, an exact
// host, a block) can match it. A client's first flight is QUIC Initials, whose
// protection keys derive from the client's own destination connection id and a
// version salt (RFC 9001 5.2, RFC 9369 3.3): any on-path observer can remove
// that protection. The sniffer does, reassembles the TLS ClientHello from the
// Initials' CRYPTO frames, and records dst_ip -> server name through the same
// record function as a TCP ClientHello, so the reverse index's learned
// callbacks re-decide the destination exactly as they do for a TCP SNI or a DNS
// answer. Like the TCP capture it never claims, holds or writes a packet: the
// Initial is copied into a scratch buffer before its protection is removed.
//
// Bounds, as this runs on the tunnel's send path:
//   - only a UDP/443 datagram that starts with a version 1 or 2 long-header
//     Initial and is padded to 1200 bytes (RFC 9000 14.1: every client
//     Initial datagram is) reaches the sniffer. The bulk of QUIC, 1-RTT
//     short-header packets, is refused at its first byte in peekClaim.
//   - a flow's first SniSettings.QuicMaxPackets Initials are decrypted, at
//     most. The flow is then done, named or not, and kept as done until
//     FlowTimeout so its later Initials (acks) cost one map lookup.
//   - the ClientHello is reassembled from CRYPTO frames in any order, within
//     and across packets, into a buffer of at most
//     QuicMaxClientHelloByteCount. The flows are bounded by MaxFlows,
//     MaxBufferedByteCount and FlowTimeout, in their own table, and charged to
//     the owner's dns memory target with the TCP partials (sniSniffer).
//
// ECH: a hello with the encrypted_client_hello extension names only its outer
// (client-facing) server, and as for TCP only that name's registrable domain is
// recorded (sniRecordName). The inner hello is never decrypted.
//
// The sniffer's lock guards the QUIC flows and the scratch buffer.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"slices"
	"time"
)

// quicVersion1 and quicVersion2 are ip_security_webstandard.go's.
const (
	// RFC 9000 14.1: a client pads every datagram that carries an Initial to
	// at least this
	quicMinClientInitialDatagramLength = 1200
	quicMaxConnectionIdLength          = 20

	// the Initial packets' aead is AES-128-GCM (RFC 9001 5.2)
	quicInitialSecretLength          = 32
	quicInitialKeyLength             = 16
	quicInitialIvLength              = 12
	quicAeadTagLength                = 16
	quicHeaderProtectionSampleLength = 16
	// RFC 9001 5.4.2: the sample starts 4 bytes past the packet number's start
	quicHeaderProtectionSampleOffset = 4

	// the frames a client Initial can carry (RFC 9000 12.4)
	quicFrameTypePadding         = 0x00
	quicFrameTypePing            = 0x01
	quicFrameTypeAck             = 0x02
	quicFrameTypeAckEcn          = 0x03
	quicFrameTypeCrypto          = 0x06
	quicFrameTypeConnectionClose = 0x1c

	// the disjoint ranges of a flow's CRYPTO stream held at once, which sizes
	// the flow's state; a ClientHello received in more pieces with gaps
	// between them than this is left unnamed. A client splits its hello into a
	// few frames per Initial, sometimes shuffled, and the pieces merge as they
	// arrive.
	quicSniMaxCryptoRanges = 16
)

// quicInitialVersion is what tells one QUIC version's Initials apart and
// derives their keys.
type quicInitialVersion struct {
	version uint32
	// the long-header type bits of an Initial (RFC 9000 17.2.2, RFC 9369 3.2)
	initialTypeBits byte
	salt            [20]byte
	keyLabel        string
	ivLabel         string
	hpLabel         string
}

// version 1 (RFC 9001 5.2) and version 2 (RFC 9369 3.3)
var quicInitialVersions = [...]quicInitialVersion{
	{
		version:         quicVersion1,
		initialTypeBits: 0b00,
		salt: [20]byte{
			0x38, 0x76, 0x2c, 0xf7, 0xf5, 0x59, 0x34, 0xb3, 0x4d, 0x17,
			0x9a, 0xe6, 0xa4, 0xc8, 0x0c, 0xad, 0xcc, 0xbb, 0x7f, 0x0a,
		},
		keyLabel: "quic key",
		ivLabel:  "quic iv",
		hpLabel:  "quic hp",
	},
	{
		version:         quicVersion2,
		initialTypeBits: 0b01,
		salt: [20]byte{
			0x0d, 0xed, 0xe3, 0xde, 0xf7, 0x00, 0xa6, 0xdb, 0x81, 0x93,
			0x81, 0xbe, 0x6e, 0x26, 0x9d, 0xcb, 0xf9, 0xbd, 0x2e, 0xd9,
		},
		keyLabel: "quicv2 key",
		ivLabel:  "quicv2 iv",
		hpLabel:  "quicv2 hp",
	},
}

// The version of a long-header Initial, from its first byte and version field;
// nil for another version or packet type.
func quicInitialVersionOf(first byte, version uint32) *quicInitialVersion {
	for i := range quicInitialVersions {
		initialVersion := &quicInitialVersions[i]
		if initialVersion.version == version && (first>>4)&0x03 == initialVersion.initialTypeBits {
			return initialVersion
		}
	}
	return nil
}

// Reports whether a UDP payload starts like a client's QUIC Initial: a long
// header (form and fixed bits) of version 1 or 2 with the Initial type, in a
// datagram padded as a client's must be. Byte compares only; a short header
// is refused at the first.
func quicClientInitialStart(payload []byte) bool {
	return 0 < len(payload) && payload[0]&0xc0 == 0xc0 &&
		quicMinClientInitialDatagramLength <= len(payload) &&
		quicInitialVersionOf(payload[0], binary.BigEndian.Uint32(payload[1:5])) != nil
}

// The source port and UDP payload of a UDP/443 datagram that starts with a QUIC
// client Initial (quicClientInitialStart), from a packet whose IP header has
// already been parsed: udpOffset is the UDP header's offset and ipPayloadEnd
// bounds the L4 data. ok is false for anything else, before any address is
// built. The returned payload aliases packet.
func quicInitialDatagram443(packet []byte, udpOffset int, ipPayloadEnd int) (srcPort uint16, payload []byte, ok bool) {
	if ipPayloadEnd < udpOffset+8 || len(packet) < ipPayloadEnd {
		return 0, nil, false
	}
	udp := packet[udpOffset:ipPayloadEnd]
	if uint16(udp[2])<<8|uint16(udp[3]) != 443 {
		return 0, nil, false
	}
	if udpLength := int(udp[4])<<8 | int(udp[5]); 8 <= udpLength && udpLength < len(udp) {
		udp = udp[:udpLength]
	}
	payload = udp[8:]
	if !quicClientInitialStart(payload) {
		return 0, nil, false
	}
	return uint16(udp[0])<<8 | uint16(udp[1]), payload, true
}

// quicVarint reads a QUIC variable-length integer (RFC 9000 16). n is the bytes
// it took; ok is false when b is too short.
func quicVarint(b []byte) (value uint64, n int, ok bool) {
	if len(b) == 0 {
		return 0, 0, false
	}
	n = 1 << (b[0] >> 6)
	if len(b) < n {
		return 0, 0, false
	}
	value = uint64(b[0] & 0x3f)
	for i := 1; i < n; i++ {
		value = value<<8 | uint64(b[i])
	}
	return value, n, true
}

// quicHkdfExpandLabel is TLS 1.3's HKDF-Expand-Label (RFC 8446 7.1) with an
// empty context, which QUIC derives its Initial secrets with (RFC 9001 5.1).
func quicHkdfExpandLabel(secret []byte, label string, length int) ([]byte, error) {
	const labelPrefix = "tls13 "
	info := make([]byte, 0, 2+1+len(labelPrefix)+len(label)+1)
	info = binary.BigEndian.AppendUint16(info, uint16(length))
	info = append(info, byte(len(labelPrefix)+len(label)))
	info = append(info, labelPrefix...)
	info = append(info, label...)
	info = append(info, 0)
	return hkdf.Expand(sha256.New, secret, string(info), length)
}

// The key, iv and header protection key that protect a client's Initials sent
// to the destination connection id dcid (RFC 9001 5.2, RFC 9369 3.3).
func quicClientInitialSecrets(version *quicInitialVersion, dcid []byte) (key []byte, iv []byte, hp []byte, err error) {
	initialSecret, err := hkdf.Extract(sha256.New, dcid, version.salt[:])
	if err != nil {
		return nil, nil, nil, err
	}
	clientSecret, err := quicHkdfExpandLabel(initialSecret, "client in", quicInitialSecretLength)
	if err != nil {
		return nil, nil, nil, err
	}
	if key, err = quicHkdfExpandLabel(clientSecret, version.keyLabel, quicInitialKeyLength); err != nil {
		return nil, nil, nil, err
	}
	if iv, err = quicHkdfExpandLabel(clientSecret, version.ivLabel, quicInitialIvLength); err != nil {
		return nil, nil, nil, err
	}
	if hp, err = quicHkdfExpandLabel(clientSecret, version.hpLabel, quicInitialKeyLength); err != nil {
		return nil, nil, nil, err
	}
	return key, iv, hp, nil
}

// quicInitialKeys protects a client's Initials to one destination connection id.
type quicInitialKeys struct {
	aead             cipher.AEAD
	iv               [quicInitialIvLength]byte
	headerProtection cipher.Block
}

func newQuicClientInitialKeys(version *quicInitialVersion, dcid []byte) (*quicInitialKeys, error) {
	key, iv, hp, err := quicClientInitialSecrets(version, dcid)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	headerProtection, err := aes.NewCipher(hp)
	if err != nil {
		return nil, err
	}
	keys := &quicInitialKeys{
		aead:             aead,
		headerProtection: headerProtection,
	}
	copy(keys.iv[:], iv)
	return keys, nil
}

// quicInitialHeader is the unprotected part of a client Initial's long header
// (RFC 9000 17.2.2). Offsets are from the packet's first byte.
type quicInitialHeader struct {
	version *quicInitialVersion
	// aliases the packet
	dcid               []byte
	packetNumberOffset int
	// where the packet ends, and a coalesced packet would start
	end int
}

// Reads the long header of the Initial b starts with. ok is false for another
// packet, or a header whose lengths pass the bytes there are or leave no room
// for the header protection sample.
func parseQuicInitialHeader(b []byte) (header quicInitialHeader, ok bool) {
	if len(b) < 7 || b[0]&0xc0 != 0xc0 {
		return quicInitialHeader{}, false
	}
	version := quicInitialVersionOf(b[0], binary.BigEndian.Uint32(b[1:5]))
	if version == nil {
		return quicInitialHeader{}, false
	}
	offset := 5
	dcidLength := int(b[offset])
	offset += 1
	if quicMaxConnectionIdLength < dcidLength || len(b) < offset+dcidLength+1 {
		return quicInitialHeader{}, false
	}
	dcid := b[offset : offset+dcidLength]
	offset += dcidLength
	scidLength := int(b[offset])
	offset += 1
	if quicMaxConnectionIdLength < scidLength || len(b) < offset+scidLength {
		return quicInitialHeader{}, false
	}
	offset += scidLength
	tokenLength, n, ok := quicVarint(b[offset:])
	if !ok || uint64(len(b)-offset-n) < tokenLength {
		return quicInitialHeader{}, false
	}
	offset += n + int(tokenLength)
	length, n, ok := quicVarint(b[offset:])
	if !ok || uint64(len(b)-offset-n) < length {
		return quicInitialHeader{}, false
	}
	offset += n
	// the packet number and payload must hold the sample, and the payload the tag
	if length < quicHeaderProtectionSampleOffset+quicHeaderProtectionSampleLength {
		return quicInitialHeader{}, false
	}
	return quicInitialHeader{
		version:            version,
		dcid:               dcid,
		packetNumberOffset: offset,
		end:                offset + int(length),
	}, true
}

// Removes the header protection and the aead of the Initial packet starts with,
// which header describes, into scratch, and returns its frames (aliasing
// scratch). packet is only read. scratch must hold header.end bytes. ok is false
// when the keys do not open it.
func openQuicInitial(keys *quicInitialKeys, packet []byte, header quicInitialHeader, scratch []byte) (frames []byte, ok bool) {
	packetNumberOffset := header.packetNumberOffset
	sampleOffset := packetNumberOffset + quicHeaderProtectionSampleOffset
	var mask [aes.BlockSize]byte
	keys.headerProtection.Encrypt(mask[:], packet[sampleOffset:sampleOffset+quicHeaderProtectionSampleLength])
	// a long header protects the low 4 bits of its first byte
	first := packet[0] ^ (mask[0] & 0x0f)
	packetNumberLength := int(first&0x03) + 1
	headerLength := packetNumberOffset + packetNumberLength
	if header.end < headerLength+quicAeadTagLength {
		return nil, false
	}
	copy(scratch[:headerLength], packet[:headerLength])
	scratch[0] = first
	var packetNumber uint64
	for i := range packetNumberLength {
		scratch[packetNumberOffset+i] ^= mask[1+i]
		packetNumber = packetNumber<<8 | uint64(scratch[packetNumberOffset+i])
	}
	// a client's first Initials number from 0, so the truncated packet number
	// is the full one
	nonce := keys.iv
	for i := range 8 {
		nonce[len(nonce)-1-i] ^= byte(packetNumber >> (8 * i))
	}
	frames, err := keys.aead.Open(scratch[headerLength:headerLength], nonce[:], packet[headerLength:header.end], scratch[:headerLength])
	if err != nil {
		return nil, false
	}
	return frames, true
}

// Walks a client Initial's frames and hands each CRYPTO frame's stream offset
// and data to add, which returns false to stop. False when add stopped, or a
// frame is malformed or one an Initial cannot carry; the frames before it were
// handed over. Every length is checked against the bytes there are.
func quicInitialCryptoFrames(frames []byte, add func(offset uint64, data []byte) bool) bool {
	// reads count varints, false when one is short
	skipVarints := func(count uint64) bool {
		for range count {
			_, n, ok := quicVarint(frames)
			if !ok {
				return false
			}
			frames = frames[n:]
		}
		return true
	}
	for 0 < len(frames) {
		switch frames[0] {
		case quicFrameTypePadding:
			// padding is most of a client Initial
			i := 1
			for i < len(frames) && frames[i] == quicFrameTypePadding {
				i += 1
			}
			frames = frames[i:]
		case quicFrameTypePing:
			frames = frames[1:]
		case quicFrameTypeAck, quicFrameTypeAckEcn:
			ecn := frames[0] == quicFrameTypeAckEcn
			frames = frames[1:]
			// largest acknowledged and ack delay, then the range count
			if !skipVarints(2) {
				return false
			}
			rangeCount, n, ok := quicVarint(frames)
			if !ok {
				return false
			}
			frames = frames[n:]
			// the first range, then each range's gap and length, a byte each
			// at least
			if uint64(len(frames)) < 1+2*min(rangeCount, uint64(len(frames))) {
				return false
			}
			if !skipVarints(1 + 2*rangeCount) {
				return false
			}
			if ecn && !skipVarints(3) {
				return false
			}
		case quicFrameTypeCrypto:
			frames = frames[1:]
			offset, n, ok := quicVarint(frames)
			if !ok {
				return false
			}
			frames = frames[n:]
			length, n, ok := quicVarint(frames)
			if !ok || uint64(len(frames)-n) < length {
				return false
			}
			frames = frames[n:]
			if !add(offset, frames[:length]) {
				return false
			}
			frames = frames[length:]
		case quicFrameTypeConnectionClose:
			// the client gave up; nothing after it matters
			return true
		default:
			return false
		}
	}
	return true
}

// quicCryptoRange is a received range [start, end) of a flow's CRYPTO stream.
type quicCryptoRange struct {
	start int
	end   int
}

// quicSniFlow is one QUIC flow's progress toward its ClientHello.
type quicSniFlow struct {
	firstNanos int64
	// the Initials decrypted, or tried
	packetCount int
	// named, or given up: its later Initials are not read
	done bool
	// the first Initial's destination connection id. A client keeps the keys
	// it derives for every Initial it sends, even after the server's Initial
	// changes the id it sends to (RFC 9001 5.2).
	firstDcid       [quicMaxConnectionIdLength]byte
	firstDcidLength int
	hasFirstDcid    bool
	// the CRYPTO stream received so far, from offset 0, and its received
	// ranges, ordered and disjoint
	buf              []byte
	cryptoRanges     [quicSniMaxCryptoRanges]quicCryptoRange
	cryptoRangeCount int
	// what the flow is charged to the sniffer's memory target
	// (quicSniFlowByteCount)
	chargeByteCount ByteCount
}

// The bytes a flow holds: its buffer's whole allocation, which addCrypto makes
// the capacity say, and the flow itself, a done one's place included.
func quicSniFlowByteCount(flow *quicSniFlow) ByteCount {
	return quicSniFlowBaseByteCount + ByteCount(cap(flow.buf))
}

// Copies one CRYPTO frame's data into the stream, clipped to maxByteCount, and
// merges its range. False when the received ranges would pass
// quicSniMaxCryptoRanges.
func (self *quicSniFlow) addCrypto(offset uint64, data []byte, maxByteCount int) bool {
	if uint64(maxByteCount) <= offset || len(data) == 0 {
		return true
	}
	start := int(offset)
	end := start + min(len(data), maxByteCount-start)
	if len(self.buf) < end {
		if cap(self.buf) < end {
			// grown as append grows, so the capacity counted is the whole
			// allocation
			buf := slices.Grow([]byte(nil), min(maxByteCount, max(end, 2*cap(self.buf))))[:end]
			copy(buf, self.buf)
			self.buf = buf
		} else {
			self.buf = self.buf[:end]
		}
	}
	copy(self.buf[start:end], data)

	var mergedRanges [quicSniMaxCryptoRanges + 1]quicCryptoRange
	mergedCount := 0
	added := quicCryptoRange{start: start, end: end}
	inserted := false
	for _, cryptoRange := range self.cryptoRanges[:self.cryptoRangeCount] {
		switch {
		case cryptoRange.end < added.start:
			mergedRanges[mergedCount] = cryptoRange
			mergedCount += 1
		case added.end < cryptoRange.start:
			if !inserted {
				mergedRanges[mergedCount] = added
				mergedCount += 1
				inserted = true
			}
			mergedRanges[mergedCount] = cryptoRange
			mergedCount += 1
		default:
			// overlapping or adjacent: one range
			added.start = min(added.start, cryptoRange.start)
			added.end = max(added.end, cryptoRange.end)
		}
	}
	if !inserted {
		mergedRanges[mergedCount] = added
		mergedCount += 1
	}
	if quicSniMaxCryptoRanges < mergedCount {
		return false
	}
	copy(self.cryptoRanges[:], mergedRanges[:mergedCount])
	self.cryptoRangeCount = mergedCount
	return true
}

// The ClientHello's recorded name once the stream holds the whole hello. done is
// true once the flow is finished, named or not: a hello longer than maxByteCount
// is left unnamed, since an encrypted_client_hello extension past the bytes read
// would make its outer name pass for the destination's own.
func (self *quicSniFlow) clientHelloName(maxByteCount int) (name string, done bool) {
	if self.cryptoRangeCount == 0 || self.cryptoRanges[0].start != 0 {
		return "", false
	}
	receivedEnd := self.cryptoRanges[0].end
	if receivedEnd < 4 {
		return "", false
	}
	if self.buf[0] != tlsHandshakeClientHello {
		return "", true
	}
	helloEnd := 4 + (int(self.buf[1])<<16 | int(self.buf[2])<<8 | int(self.buf[3]))
	if maxByteCount < helloEnd {
		return "", true
	}
	if receivedEnd < helloEnd {
		return "", false
	}
	return sniRecordName(sniFromHandshakeClientHello(self.buf[:helloEnd])), true
}

// observeQuic reads the client Initials a UDP/443 datagram starts with toward
// the flow's ClientHello, and records the hello's server name once it is whole.
// seg is the flow and the UDP payload (peekClaim's peekQuic); the datagram is
// only read and always passes through.
func (self *sniSniffer) observeQuic(seg tlsSegment) {
	var name string
	func() {
		self.lock.Lock()
		defer self.lock.Unlock()

		settings := self.currentSettings()
		maxByteCount := int(min(settings.QuicMaxClientHelloByteCount, ByteCount(math.MaxInt32)))
		if settings.QuicMaxPackets <= 0 || maxByteCount <= 0 {
			return
		}
		nowNanos := time.Now().UnixNano()
		self.sweepExpiredQuicLocked(settings, nowNanos)

		flow := self.quicFlows[seg.flow]
		held := flow != nil
		if flow == nil {
			flow = &quicSniFlow{
				firstNanos: nowNanos,
			}
			// with no flows held, a flow is read for this datagram alone
			if 0 < settings.MaxFlows && !self.closed {
				if settings.MaxFlows <= len(self.quicFlows) {
					self.evictOldestQuicLocked()
				}
				self.quicFlows[seg.flow] = flow
				held = true
				if 0 < settings.FlowTimeout {
					if deadlineNanos := nowNanos + int64(settings.FlowTimeout); self.quicNextSweepNanos == 0 || deadlineNanos < self.quicNextSweepNanos {
						self.quicNextSweepNanos = deadlineNanos
					}
				}
			}
		} else if flow.done {
			return
		}

		previousCap := cap(flow.buf)
		// a datagram may coalesce several Initials
		packet := seg.payload
		for !flow.done && flow.packetCount < settings.QuicMaxPackets {
			header, ok := parseQuicInitialHeader(packet)
			if !ok {
				break
			}
			flow.packetCount += 1
			if frames, ok := self.openQuicInitialLocked(flow, packet, header); ok {
				addCrypto := func(offset uint64, data []byte) bool {
					return flow.addCrypto(offset, data, maxByteCount)
				}
				if !quicInitialCryptoFrames(frames, addCrypto) {
					flow.done = true
				}
			}
			packet = packet[header.end:]
		}
		if !flow.done {
			name, flow.done = flow.clientHelloName(maxByteCount)
		}
		if settings.QuicMaxPackets <= flow.packetCount {
			flow.done = true
		}
		if flow.done {
			// a done flow holds nothing but its place
			flow.buf = nil
			flow.cryptoRangeCount = 0
		}
		if held {
			self.quicBufferedByteCount += cap(flow.buf) - previousCap
			self.fitQuicLocked(settings, seg.flow)
			if !self.chargeLocked(&flow.chargeByteCount, quicSniFlowByteCount(flow), nil, flow) {
				// no room for its buffer: the flow is given up, and dropped if
				// there is no room for its place either
				self.giveUpQuicLocked(flow)
				if !self.chargeLocked(&flow.chargeByteCount, quicSniFlowByteCount(flow), nil, flow) {
					self.deleteQuicLocked(seg.flow, flow)
				}
			}
		}
	}()

	// record outside the lock, as observeSegment does
	if name != "" {
		self.record(seg.flow.dstAddr, name)
	}
}

// Decrypts an Initial of flow into the scratch buffer, with the keys of its own
// destination connection id, else those of the flow's first.
func (self *sniSniffer) openQuicInitialLocked(flow *quicSniFlow, packet []byte, header quicInitialHeader) ([]byte, bool) {
	if cap(self.quicScratch) < header.end {
		self.quicScratch = make([]byte, header.end)
	}
	scratch := self.quicScratch[:header.end]
	open := func(dcid []byte) ([]byte, bool) {
		keys, err := newQuicClientInitialKeys(header.version, dcid)
		if err != nil {
			return nil, false
		}
		return openQuicInitial(keys, packet, header, scratch)
	}
	if !flow.hasFirstDcid {
		flow.firstDcidLength = copy(flow.firstDcid[:], header.dcid)
		flow.hasFirstDcid = true
	}
	if frames, ok := open(header.dcid); ok {
		return frames, true
	}
	if firstDcid := flow.firstDcid[:flow.firstDcidLength]; !bytes.Equal(firstDcid, header.dcid) {
		return open(firstDcid)
	}
	return nil, false
}

// Drops every QUIC flow past FlowTimeout, once nowNanos is past the earliest
// deadline (as sweepExpiredLocked does for the partials).
func (self *sniSniffer) sweepExpiredQuicLocked(settings *SniSettings, nowNanos int64) {
	if self.quicNextSweepNanos == 0 || nowNanos <= self.quicNextSweepNanos {
		return
	}
	self.quicNextSweepNanos = 0
	if settings.FlowTimeout <= 0 {
		return
	}
	for key, flow := range self.quicFlows {
		deadlineNanos := flow.firstNanos + int64(settings.FlowTimeout)
		if deadlineNanos < nowNanos {
			self.deleteQuicLocked(key, flow)
		} else if self.quicNextSweepNanos == 0 || deadlineNanos < self.quicNextSweepNanos {
			self.quicNextSweepNanos = deadlineNanos
		}
	}
}

func (self *sniSniffer) deleteQuicLocked(key sniFlowKey, flow *quicSniFlow) {
	delete(self.quicFlows, key)
	self.quicBufferedByteCount -= cap(flow.buf)
	self.chargeLocked(&flow.chargeByteCount, 0, nil, flow)
}

// Gives a QUIC flow up: it is done and holds nothing but its place, which is
// all it stays charged for.
func (self *sniSniffer) giveUpQuicLocked(flow *quicSniFlow) {
	self.quicBufferedByteCount -= cap(flow.buf)
	flow.buf = nil
	flow.cryptoRangeCount = 0
	flow.done = true
	// a flow not charged yet is charged by observeQuic
	self.chargeLocked(&flow.chargeByteCount, min(flow.chargeByteCount, quicSniFlowByteCount(flow)), nil, flow)
}

// Drops the least-recently-started QUIC flow.
func (self *sniSniffer) evictOldestQuicLocked() {
	var oldestKey sniFlowKey
	var oldest *quicSniFlow
	for key, flow := range self.quicFlows {
		if oldest == nil || flow.firstNanos < oldest.firstNanos {
			oldestKey = key
			oldest = flow
		}
	}
	if oldest != nil {
		self.deleteQuicLocked(oldestKey, oldest)
	}
}

// Gives up the oldest QUIC flows that hold a buffer, other than keep, until what
// they hold fits MaxBufferedByteCount, then keep itself (giveUpQuicLocked).
func (self *sniSniffer) fitQuicLocked(settings *SniSettings, keep sniFlowKey) {
	for 0 < settings.MaxBufferedByteCount && int(settings.MaxBufferedByteCount) < self.quicBufferedByteCount {
		var oldest *quicSniFlow
		for key, flow := range self.quicFlows {
			if key != keep && 0 < cap(flow.buf) && (oldest == nil || flow.firstNanos < oldest.firstNanos) {
				oldest = flow
			}
		}
		if oldest == nil {
			if flow := self.quicFlows[keep]; flow != nil {
				self.giveUpQuicLocked(flow)
			}
			return
		}
		self.giveUpQuicLocked(oldest)
	}
}
