package connect

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

var smtpTestClientHello = []byte{
	0x16, 0x03, 0x01, 0x00, 0x2d, // TLS Handshake record, 45 bytes.
	0x01, 0x00, 0x00, 0x29, // ClientHello, 41-byte body.
	0x03, 0x03, // TLS 1.2 legacy version.
	0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
	0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
	0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17,
	0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
	0x00,       // Empty legacy session id.
	0x00, 0x02, // One cipher suite.
	0xc0, 0x2f,
	0x01, 0x00, // One null compression method.
}

func smtpTestPath(sourcePort int, destinationPort int, sequence uint32) *IpPath {
	return &IpPath{
		Version:           4,
		Protocol:          IpProtocolTcp,
		SourceIp:          net.ParseIP("10.0.0.2"),
		SourcePort:        sourcePort,
		DestinationIp:     net.ParseIP("203.0.113.10"),
		DestinationPort:   destinationPort,
		SequenceNumber:    sequence,
		AckSequenceNumber: 9000,
		Ack:               true,
	}
}

func smtpTestSyn(sourcePort int, destinationPort int, sequence uint32) *IpPath {
	path := smtpTestPath(sourcePort, destinationPort, sequence)
	path.Ack = false
	path.Syn = true
	return path
}

func requireSmtpVerdict(t *testing.T, want smtpEgressVerdict, got smtpEgressVerdict) {
	t.Helper()
	if got != want {
		t.Fatalf("SMTP verdict = %d, want %d", got, want)
	}
}

// Captures both policy edges so return-direction tests can assert exact paths.
type smtpReturnPathSecurityPolicy struct {
	inspectPath IpPath
	refreshPath IpPath
}

func (self *smtpReturnPathSecurityPolicy) Stats() *SecurityPolicyStatsCollector {
	return DefaultSecurityPolicyStatsCollector()
}

func (self *smtpReturnPathSecurityPolicy) InspectEgress(
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	payload []byte,
) (SecurityPolicyResult, error) {
	self.inspectPath = *ipPath
	return SecurityPolicyResultAllow, nil
}

func (self *smtpReturnPathSecurityPolicy) InspectIngress(
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	payload []byte,
) (SecurityPolicyResult, error) {
	return SecurityPolicyResultAllow, nil
}

func (self *smtpReturnPathSecurityPolicy) RefreshEgress(ipPath *IpPath) {
	self.refreshPath = *ipPath
}

func (self *smtpReturnPathSecurityPolicy) RefreshIngress(ipPath *IpPath) {}

func TestSmtpPortClassification(t *testing.T) {
	path := smtpTestPath(41000, smtpLocalPort, 1)
	if !smtpRoutesLocally(path) || !smtpNeedsOrderedSend(path) {
		t.Fatal("TCP/25 was not classified as the explicit local route")
	}
	if smtpNeedsEncryptionInspection(path) {
		t.Fatal("TCP/25 entered the encrypted SMTP inspector")
	}

	for _, port := range []int{
		smtpImplicitTlsPort,
		smtpStartTlsPort,
		smtpAlternateImplicitTlsPort,
		smtpAlternateStartTlsPort,
		smtpSecondAlternateStartTlsPort,
		smtpRelayAlternateStartTlsPort,
	} {
		path.DestinationPort = port
		if smtpRoutesLocally(path) || !smtpNeedsEncryptionInspection(path) || !smtpNeedsOrderedSend(path) {
			t.Fatalf("TCP/%d SMTP classification is wrong", port)
		}
	}

	path.DestinationPort = 443
	if smtpRoutesLocally(path) || smtpNeedsEncryptionInspection(path) || smtpNeedsOrderedSend(path) {
		t.Fatal("HTTPS was classified as SMTP")
	}
}

func TestSmtp465RequiresFragmentedTlsClientHello(t *testing.T) {
	var guard smtpEgressGuard
	const sourcePort = 41001
	const synSequence = uint32(1000)

	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestSyn(sourcePort, smtpImplicitTlsPort, synSequence), nil,
	))
	first := smtpTestClientHello[:3]
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpImplicitTlsPort, synSequence+1), first,
	))
	// An exact retransmission is accepted without advancing the stream.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpImplicitTlsPort, synSequence+1), first,
	))
	// An overlapping retransmission supplies the rest of the complete hello.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpImplicitTlsPort, synSequence+2), smtpTestClientHello[1:],
	))
	// Once the full hello is verified, opaque TLS records are no longer inspected.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpImplicitTlsPort, synSequence+10), []byte{0xff, 0x00, 0x7f},
	))
}

func TestSmtp465RejectsPlaintextAndLatchesFlow(t *testing.T) {
	var guard smtpEgressGuard
	const sourcePort = 41002
	const synSequence = uint32(2000)

	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestSyn(sourcePort, smtpImplicitTlsPort, synSequence), nil,
	))
	requireSmtpVerdict(t, smtpEgressReject, guard.inspect(
		smtpTestPath(sourcePort, smtpImplicitTlsPort, synSequence+1), []byte("EHLO plaintext.example\r\n"),
	))
	// A rejected connection cannot disguise a later segment as a new stream.
	requireSmtpVerdict(t, smtpEgressReject, guard.inspect(
		smtpTestPath(sourcePort, smtpImplicitTlsPort, synSequence+1), smtpTestClientHello,
	))
}

func TestSmtp465RejectsMalformedClientHelloPrefixes(t *testing.T) {
	tests := []struct {
		name   string
		prefix []byte
	}{
		{name: "application data record", prefix: []byte{0x17, 0x03, 0x03, 0x00, 0x40, 0x01, 0x00, 0x00, 0x3c}},
		{name: "non TLS version", prefix: []byte{0x16, 0x02, 0x00, 0x00, 0x40, 0x01, 0x00, 0x00, 0x3c}},
		{name: "SSLv3 version", prefix: []byte{0x16, 0x03, 0x00, 0x00, 0x40, 0x01, 0x00, 0x00, 0x3c}},
		{name: "oversized record", prefix: []byte{0x16, 0x03, 0x03, 0x40, 0x01, 0x01, 0x00, 0x00, 0x3c}},
		{name: "server hello", prefix: []byte{0x16, 0x03, 0x03, 0x00, 0x40, 0x02, 0x00, 0x00, 0x3c}},
		{name: "short client hello", prefix: []byte{0x16, 0x03, 0x03, 0x00, 0x40, 0x01, 0x00, 0x00, 0x28}},
	}
	for index, testCase := range tests {
		var guard smtpEgressGuard
		verdict := guard.inspect(
			smtpTestPath(41005+index, smtpImplicitTlsPort, 3600),
			testCase.prefix,
		)
		if verdict != smtpEgressReject {
			t.Errorf("%s verdict = %d, want reject", testCase.name, verdict)
		}
	}
}

func smtpTestClientHelloWithBody(body []byte) []byte {
	handshakeBytes := smtpTlsHandshakeHeaderBytes + len(body)
	record := make([]byte, smtpTlsRecordHeaderBytes+handshakeBytes)
	record[0] = 0x16
	record[1] = 0x03
	record[2] = 0x01
	binary.BigEndian.PutUint16(record[3:5], uint16(handshakeBytes))
	record[5] = 0x01
	record[6] = byte(len(body) >> 16)
	record[7] = byte(len(body) >> 8)
	record[8] = byte(len(body))
	copy(record[9:], body)
	return record
}

func TestSmtp465RejectsMalformedCompleteClientHello(t *testing.T) {
	validBody := smtpTestClientHello[smtpTlsRecordHeaderBytes+smtpTlsHandshakeHeaderBytes:]
	invalidLegacyVersion := append([]byte{}, validBody...)
	invalidLegacyVersion[0] = 0x02
	oversizedSessionId := append([]byte{}, validBody...)
	oversizedSessionId[34] = 33
	oddCipherSuites := append([]byte{}, validBody...)
	oddCipherSuites[35] = 0
	oddCipherSuites[36] = 1
	missingCompressionMethod := append([]byte{}, validBody...)
	missingCompressionMethod[39] = 0
	badExtensionLength := append(append([]byte{}, validBody...), 0x00, 0x01, 0x00)
	duplicateExtensions := append(
		append([]byte{}, validBody...),
		0x00, 0x08,
		0x00, 0x15, 0x00, 0x00,
		0x00, 0x15, 0x00, 0x00,
	)
	cases := []struct {
		name string
		body []byte
	}{
		{name: "legacy version", body: invalidLegacyVersion},
		{name: "session id length", body: oversizedSessionId},
		{name: "cipher suite length", body: oddCipherSuites},
		{name: "compression methods", body: missingCompressionMethod},
		{name: "extension vector length", body: badExtensionLength},
		{name: "duplicate extension", body: duplicateExtensions},
	}
	for index, testCase := range cases {
		var guard smtpEgressGuard
		verdict := guard.inspect(
			smtpTestPath(41100+index, smtpImplicitTlsPort, 3700),
			smtpTestClientHelloWithBody(testCase.body),
		)
		if verdict != smtpEgressReject {
			t.Errorf("%s verdict = %d, want reject", testCase.name, verdict)
		}
	}
}

func TestSmtp465AcceptsClientHelloSplitAcrossTlsRecords(t *testing.T) {
	handshake := smtpTestClientHello[smtpTlsRecordHeaderBytes:]
	firstPayloadBytes := 7
	firstRecord := make([]byte, smtpTlsRecordHeaderBytes+firstPayloadBytes)
	copy(firstRecord, []byte{0x16, 0x03, 0x01})
	binary.BigEndian.PutUint16(firstRecord[3:5], uint16(firstPayloadBytes))
	copy(firstRecord[smtpTlsRecordHeaderBytes:], handshake[:firstPayloadBytes])
	secondPayload := handshake[firstPayloadBytes:]
	secondRecord := make([]byte, smtpTlsRecordHeaderBytes+len(secondPayload))
	copy(secondRecord, []byte{0x16, 0x03, 0x01})
	binary.BigEndian.PutUint16(secondRecord[3:5], uint16(len(secondPayload)))
	copy(secondRecord[smtpTlsRecordHeaderBytes:], secondPayload)
	wireHello := append(firstRecord, secondRecord...)

	var guard smtpEgressGuard
	sequence := uint32(3800)
	cut := len(firstRecord) + 3
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(41110, smtpImplicitTlsPort, sequence),
		wireHello[:cut],
	))
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(41110, smtpImplicitTlsPort, sequence+uint32(cut)),
		wireHello[cut:],
	))

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	for _, flow := range guard.flows {
		if !flow.secure || len(flow.stream) != 0 {
			t.Fatalf("record-fragmented ClientHello state: secure=%t retained=%d", flow.secure, len(flow.stream))
		}
	}
}

func TestSmtp465AcceptsLargeFirstTlsSegmentWithoutRetainingPayload(t *testing.T) {
	var guard smtpEgressGuard
	payload := append(append([]byte{}, smtpTestClientHello...), make([]byte, 4096)...)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(41003, smtpImplicitTlsPort, 3000), payload,
	))

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	for _, flow := range guard.flows {
		if !flow.secure || len(flow.stream) != 0 {
			t.Fatalf("verified 465 flow state: secure=%t retained bytes=%d", flow.secure, len(flow.stream))
		}
	}
}

func TestSmtpSecureFlowTreatsLaterSequenceSpaceAsOpaque(t *testing.T) {
	var guard smtpEgressGuard
	const sequence = uint32(3500)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(41004, smtpImplicitTlsPort, sequence), smtpTestClientHello,
	))

	// Exact retransmissions and opaque data after the validated prefix remain
	// valid once the flow is marked secure.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(41004, smtpImplicitTlsPort, sequence), smtpTestClientHello,
	))
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(41004, smtpImplicitTlsPort, sequence+uint32(len(smtpTestClientHello))), []byte{0x17, 0x03, 0x03},
	))
}

func TestSmtpSecureFlowAllowsOpaqueDataPastHalfSequenceSpace(t *testing.T) {
	var guard smtpEgressGuard
	const sequence = uint32(3700)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(41006, smtpImplicitTlsPort, sequence), smtpTestClientHello,
	))

	// Once TLS is established, a forward offset at the TCP half-sequence-space
	// boundary is opaque application data rather than a segment from before the
	// negotiation prefix.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(41006, smtpImplicitTlsPort, sequence+(uint32(1)<<31)),
		[]byte{0x17, 0x03, 0x03},
	))
}

func TestSmtpSecureFlowAllowsOpaqueDataAfterFullSequenceWrap(t *testing.T) {
	var guard smtpEgressGuard
	const sequence = uint32(3800)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(41007, smtpImplicitTlsPort, sequence), smtpTestClientHello,
	))

	// The same uint32 value represents baseSequence + 2^32 after one complete
	// sequence-space wrap. It must not alias the discarded negotiation prefix.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(41007, smtpImplicitTlsPort, sequence),
		[]byte{0x17, 0x03, 0x03},
	))
}

func TestSmtp587AllowsNegotiationThenRequiresClientHello(t *testing.T) {
	var guard smtpEgressGuard
	const sourcePort = 42001
	const synSequence = uint32(4000)
	sequence := synSequence + 1

	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestSyn(sourcePort, smtpStartTlsPort, synSequence), nil,
	))
	firstEhlo := []byte("eh")
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpStartTlsPort, sequence), firstEhlo,
	))
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpStartTlsPort, sequence), firstEhlo,
	))
	sequence += uint32(len(firstEhlo))
	restEhlo := []byte("lo client.example\r\n")
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpStartTlsPort, sequence), restEhlo,
	))
	sequence += uint32(len(restEhlo))

	startTls := []byte("STARTTLS\r\n")
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpStartTlsPort, sequence), startTls,
	))
	sequence += uint32(len(startTls))

	firstTls := smtpTestClientHello[:4]
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpStartTlsPort, sequence), firstTls,
	))
	// Overlap two verified bytes while completing the ClientHello prefix.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpStartTlsPort, sequence+2), smtpTestClientHello[2:],
	))
	sequence += uint32(len(smtpTestClientHello))

	// AUTH is opaque TLS application data after the ClientHello, not plaintext
	// SMTP, and therefore passes the now-secure connection marker.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpStartTlsPort, sequence), []byte("AUTH PLAIN encrypted"),
	))
}

func TestSmtp587AcceptsStartTlsSplitAcrossTcpSegments(t *testing.T) {
	var guard smtpEgressGuard
	const sourcePort = 42002
	sequence := uint32(4500)
	for _, fragment := range [][]byte{
		[]byte("EHLO client.example\r\nSTA"),
		[]byte("RT"),
		[]byte("TLS\r"),
		[]byte("\n"),
		smtpTestClientHello[:2],
		smtpTestClientHello[2:],
	} {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
			smtpTestPath(sourcePort, smtpStartTlsPort, sequence), fragment,
		))
		sequence += uint32(len(fragment))
	}
	// The split command and ClientHello must leave the flow in the secure,
	// opaque phase rather than continuing to parse TLS records as SMTP text.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpStartTlsPort, sequence), []byte{0x17, 0x03, 0x03},
	))
}

func TestSmtp587RejectsTransactionCommandsBeforeStartTls(t *testing.T) {
	commands := []string{
		"AUTH PLAIN secret\r\n",
		"MAIL FROM:<sender@example.com>\r\n",
		"RCPT TO:<recipient@example.com>\r\n",
		"DATA\r\n",
		"NOOP secret\r\n",
		"VRFY user\r\n",
	}
	for index, command := range commands {
		var guard smtpEgressGuard
		verdict := guard.inspect(
			smtpTestPath(43000+index, smtpStartTlsPort, 5000),
			[]byte(command),
		)
		if verdict != smtpEgressReject {
			t.Errorf("%q verdict = %d, want reject", command, verdict)
		}
	}
}

func TestSmtp587RejectsFragmentedTransactionCommandAtFirstDisallowedPrefix(t *testing.T) {
	commands := []string{"AUTH", "MAIL", "RCPT", "DATA"}
	for index, command := range commands {
		var guard smtpEgressGuard
		// None of the permitted pre-TLS negotiation commands starts with these
		// bytes, so reject before a later segment can carry private data.
		verdict := guard.inspect(
			smtpTestPath(43500+index, smtpStartTlsPort, 5500),
			[]byte(command[:1]),
		)
		if verdict != smtpEgressReject {
			t.Errorf("%s prefix verdict = %d, want reject", command, verdict)
		}
	}
}

func TestSmtp587RejectsPlaintextAfterStartTls(t *testing.T) {
	var guard smtpEgressGuard
	negotiation := []byte("EHLO client.example\r\nSTARTTLS\r\n")
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(44001, smtpStartTlsPort, 6000), negotiation,
	))
	requireSmtpVerdict(t, smtpEgressReject, guard.inspect(
		smtpTestPath(44001, smtpStartTlsPort, 6000+uint32(len(negotiation))), []byte("AUTH PLAIN secret\r\n"),
	))
}

func TestSmtp587BoundsNegotiationBuffer(t *testing.T) {
	var guard smtpEgressGuard
	sequence := uint32(6500)
	line := []byte("EHLO client.example\r\n")
	buffered := 0
	for buffered+len(line) <= smtpMaxNegotiationBytes {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
			smtpTestPath(44002, smtpStartTlsPort, sequence), line,
		))
		sequence += uint32(len(line))
		buffered += len(line)
	}
	requireSmtpVerdict(t, smtpEgressReject, guard.inspect(
		smtpTestPath(44002, smtpStartTlsPort, sequence), line,
	))

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	for _, flow := range guard.flows {
		if smtpMaxNegotiationBytes < len(flow.stream) {
			t.Fatalf("587 negotiation buffer retained %d bytes, max %d", len(flow.stream), smtpMaxNegotiationBytes)
		}
	}
}

func TestSmtpGuardRejectsSequenceGap(t *testing.T) {
	var guard smtpEgressGuard
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(45001, smtpStartTlsPort, 7000), []byte("EH"),
	))
	requireSmtpVerdict(t, smtpEgressReject, guard.inspect(
		smtpTestPath(45001, smtpStartTlsPort, 7003), []byte("LO client\r\n"),
	))
}

func TestSmtpGuardRejectsConflictingRetransmission(t *testing.T) {
	var guard smtpEgressGuard
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(45002, smtpStartTlsPort, 8000), []byte("EH"),
	))
	requireSmtpVerdict(t, smtpEgressReject, guard.inspect(
		smtpTestPath(45002, smtpStartTlsPort, 8000), []byte("EX"),
	))
}

func TestSmtpGuardFreshSynReplacesTupleState(t *testing.T) {
	var guard smtpEgressGuard
	const sourcePort = 46001
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpImplicitTlsPort, 9000), smtpTestClientHello,
	))
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestSyn(sourcePort, smtpImplicitTlsPort, 10000), nil,
	))
	requireSmtpVerdict(t, smtpEgressReject, guard.inspect(
		smtpTestPath(sourcePort, smtpImplicitTlsPort, 10001), []byte("plaintext"),
	))
}

func TestSmtpGuardRstClearsTupleState(t *testing.T) {
	var guard smtpEgressGuard
	const sourcePort = 46003
	const sequence = uint32(10500)

	requireSmtpVerdict(t, smtpEgressReject, guard.inspect(
		smtpTestPath(sourcePort, smtpImplicitTlsPort, sequence), []byte("plaintext"),
	))
	rstPath := smtpTestPath(sourcePort, smtpImplicitTlsPort, sequence)
	rstPath.Rst = true
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(rstPath, nil))
	// Reusing the tuple after teardown must start from empty state rather than
	// inherit the prior connection's latched rejection.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestPath(sourcePort, smtpImplicitTlsPort, sequence), smtpTestClientHello,
	))
}

func TestSmtpGuardFinClearsTupleState(t *testing.T) {
	var guard smtpEgressGuard
	const sequence = uint32(10700)

	var path IpPath
	payload, err := parseIpPathWithPayloadBorrowed(
		smtpTestTcp4Packet(byte(tcpFlagAck|tcpFlagPsh), sequence, 9000, smtpTestClientHello),
		&path,
	)
	if err != nil {
		t.Fatal(err)
	}
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(&path, payload))

	payload, err = parseIpPathWithPayloadBorrowed(
		smtpTestTcp4Packet(
			byte(tcpFlagAck|tcpFlagFin),
			sequence+uint32(len(smtpTestClientHello)),
			9000,
			nil,
		),
		&path,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !path.Fin {
		t.Fatal("TCP FIN was not exposed on the SMTP inspection path")
	}
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(&path, payload))

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	if len(guard.flows) != 0 {
		t.Fatalf("SMTP flow table retained %d entries after FIN, want 0", len(guard.flows))
	}
}

func TestSmtpGuardServerTeardownClearsOnlyMatchingOwner(t *testing.T) {
	var guard smtpEgressGuard
	firstOwnerId := NewId()
	secondOwnerId := NewId()
	path := smtpTestPath(46004, smtpImplicitTlsPort, 10800)
	for _, ownerId := range []Id{firstOwnerId, secondOwnerId} {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
			ownerId,
			path,
			smtpTestClientHello,
		))
	}
	returnPath := path.Reverse()
	returnPath.Fin = true
	guard.retireReturnForOwner(firstOwnerId, returnPath)
	firstKey, firstOk := smtpFlowKeyForOwnerPath(firstOwnerId, path)
	secondKey, secondOk := smtpFlowKeyForOwnerPath(secondOwnerId, path)
	if !firstOk || !secondOk {
		t.Fatal("could not build server teardown flow keys")
	}

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	if _, ok := guard.flows[firstKey]; ok {
		t.Fatal("server FIN retained the matching owner flow")
	}
	if flow := guard.flows[secondKey]; flow == nil || !flow.secure {
		t.Fatal("server FIN retired another owner's identical tuple")
	}
}

func TestProviderTcpFlowCloseRetiresSmtpAndDmcaState(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	policy := Reverse(DefaultSecurityPolicy(ctx))
	provider := &RemoteUserNatProvider{securityPolicy: policy}
	senderClientId := NewId()
	source := SourceId(senderClientId)

	smtpPath := smtpTestPath(46005, smtpImplicitTlsPort, 10900)
	requireSmtpVerdict(t, smtpEgressAllow, provider.smtpIngressGuard.inspectForOwner(
		senderClientId,
		smtpPath,
		smtpTestClientHello,
	))
	dmcaIpPath := dmcaPath(IpProtocolTcp, 46006, 50000, false)
	result, err := inspectAndRefreshIngressForSenderBorrowed(
		policy,
		senderClientId,
		protocol.ProvideMode_Public,
		*dmcaIpPath,
		[]byte("GET / HTTP/1.1\r\n\r\n"),
	)
	if err != nil || result != SecurityPolicyResultAllow {
		t.Fatalf("provider DMCA setup result = (%d, %v), want allow", result, err)
	}
	provider.tcpFlowClosed(source, smtpPath)
	provider.tcpFlowClosed(source, dmcaIpPath)

	provider.smtpIngressGuard.stateLock.Lock()
	smtpFlowCount := len(provider.smtpIngressGuard.flows)
	provider.smtpIngressGuard.stateLock.Unlock()
	if smtpFlowCount != 0 {
		t.Fatalf("provider TCP close retained %d SMTP flows, want 0", smtpFlowCount)
	}
	flowCounter := policy.(interface{ Testing_FlowCount() int })
	if dmcaFlowCount := flowCounter.Testing_FlowCount(); dmcaFlowCount != 0 {
		t.Fatalf("provider TCP close retained %d DMCA flows, want 0", dmcaFlowCount)
	}
}

func TestProviderAuthenticatedDisconnectRetiresOnlySenderState(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	policy := Reverse(DefaultSecurityPolicy(ctx))
	provider := &RemoteUserNatProvider{
		securityPolicy:           policy,
		sourceProvideMode:        map[Id]protocol.ProvideMode{},
		sourceP2pPriorityRefresh: map[Id]time.Time{},
	}
	firstSenderClientId := NewId()
	secondSenderClientId := NewId()
	smtpPath := smtpTestPath(46007, smtpImplicitTlsPort, 10950)
	dmcaIpPath := dmcaPath(IpProtocolTcp, 46008, 50000, false)
	for _, senderClientId := range []Id{firstSenderClientId, secondSenderClientId} {
		requireSmtpVerdict(t, smtpEgressAllow, provider.smtpIngressGuard.inspectForOwner(
			senderClientId,
			smtpPath,
			smtpTestClientHello,
		))
		result, err := inspectAndRefreshIngressForSenderBorrowed(
			policy,
			senderClientId,
			protocol.ProvideMode_Public,
			*dmcaIpPath,
			[]byte("GET / HTTP/1.1\r\n\r\n"),
		)
		if err != nil || result != SecurityPolicyResultAllow {
			t.Fatalf("provider sender setup result = (%d, %v), want allow", result, err)
		}
		provider.sourceProvideMode[senderClientId] = protocol.ProvideMode_Public
		provider.sourceP2pPriorityRefresh[senderClientId] = time.Unix(1700000000, 0)
	}

	disconnectTime := uint64(1700000000000)
	disconnectFrame := RequireToFrameWithDefaultProtocolVersion(&protocol.NetworkPeersUpdate{
		Peers: []*protocol.NetworkPeer{
			{
				ClientId:       firstSenderClientId.Bytes(),
				DisconnectTime: &disconnectTime,
			},
		},
	})
	provider.ClientReceive(
		SourceId(ControlId),
		[]*protocol.Frame{disconnectFrame},
		Peer{ProvideMode: protocol.ProvideMode_Network},
	)

	firstSmtpKey, firstOk := smtpFlowKeyForOwnerPath(firstSenderClientId, smtpPath)
	secondSmtpKey, secondOk := smtpFlowKeyForOwnerPath(secondSenderClientId, smtpPath)
	if !firstOk || !secondOk {
		t.Fatal("could not build disconnect flow keys")
	}
	var firstSmtpPresent bool
	var secondSmtpSecure bool
	func() {
		provider.smtpIngressGuard.stateLock.Lock()
		defer provider.smtpIngressGuard.stateLock.Unlock()
		_, firstSmtpPresent = provider.smtpIngressGuard.flows[firstSmtpKey]
		secondSmtpFlow := provider.smtpIngressGuard.flows[secondSmtpKey]
		secondSmtpSecure = secondSmtpFlow != nil && secondSmtpFlow.secure
	}()
	if firstSmtpPresent {
		t.Fatal("authenticated disconnect retained the matching SMTP owner")
	}
	if !secondSmtpSecure {
		t.Fatal("authenticated disconnect retired another SMTP owner")
	}
	flowCounter := policy.(interface{ Testing_FlowCount() int })
	if dmcaFlowCount := flowCounter.Testing_FlowCount(); dmcaFlowCount != 1 {
		t.Fatalf("authenticated disconnect retained %d DMCA flows, want other sender only", dmcaFlowCount)
	}
	var firstModePresent bool
	var secondModePresent bool
	var firstRefreshPresent bool
	var secondRefreshPresent bool
	func() {
		provider.stateLock.Lock()
		defer provider.stateLock.Unlock()
		_, firstModePresent = provider.sourceProvideMode[firstSenderClientId]
		_, secondModePresent = provider.sourceProvideMode[secondSenderClientId]
		_, firstRefreshPresent = provider.sourceP2pPriorityRefresh[firstSenderClientId]
		_, secondRefreshPresent = provider.sourceP2pPriorityRefresh[secondSenderClientId]
	}()
	if firstModePresent || firstRefreshPresent {
		t.Fatal("authenticated disconnect retained matching provider sender metadata")
	}
	if !secondModePresent || !secondRefreshPresent {
		t.Fatal("authenticated disconnect retired another sender's provider metadata")
	}
}

func TestProviderReturnInspectionUsesPacketDirectionAndTeardown(t *testing.T) {
	policy := &smtpReturnPathSecurityPolicy{}
	provider := &RemoteUserNatProvider{securityPolicy: policy}
	senderClientId := NewId()
	outboundPath := smtpTestPath(47001, smtpImplicitTlsPort, 11000)
	requireSmtpVerdict(t, smtpEgressAllow, provider.smtpIngressGuard.inspectForOwner(
		senderClientId,
		outboundPath,
		smtpTestClientHello,
	))

	outboundPacket := smtpTestTcp4Packet(byte(tcpFlagAck), 11000, 12000, nil)
	returnReset := tcpRstForPolicyReject(outboundPacket)
	if returnReset == nil {
		t.Fatal("could not build deterministic provider return reset")
	}
	defer MessagePoolReturn(returnReset)
	result, err := provider.inspectReturnPacketsForSender(
		senderClientId,
		protocol.ProvideMode_Public,
		[][]byte{returnReset},
	)
	if err != nil || result != SecurityPolicyResultAllow {
		t.Fatalf("provider return inspection = (%d, %v), want allow", result, err)
	}
	for _, captured := range []struct {
		name string
		path IpPath
	}{
		{name: "inspection", path: policy.inspectPath},
		{name: "refresh", path: policy.refreshPath},
	} {
		path := captured.path
		if !path.SourceIp.Equal(net.IPv4(203, 0, 113, 10)) ||
			path.SourcePort != smtpImplicitTlsPort ||
			!path.DestinationIp.Equal(net.IPv4(10, 0, 0, 2)) ||
			path.DestinationPort != 47001 || !path.Rst {
			t.Fatalf("provider return %s path = %v, want server-to-client RST", captured.name, path)
		}
	}
	provider.smtpIngressGuard.stateLock.Lock()
	flowCount := len(provider.smtpIngressGuard.flows)
	provider.smtpIngressGuard.stateLock.Unlock()
	if flowCount != 0 {
		t.Fatalf("provider return RST retained %d SMTP flows, want 0", flowCount)
	}
}

func TestSmtpGuardNamespacesProviderFlowsBySource(t *testing.T) {
	var guard smtpEgressGuard
	firstSource := NewId()
	secondSource := NewId()
	path := smtpTestPath(46002, smtpImplicitTlsPort, 11000)

	// The first remote client poisons only its own exact tuple.
	requireSmtpVerdict(t, smtpEgressReject, guard.inspectForOwner(
		firstSource,
		path,
		[]byte("plaintext"),
	))
	// A different authenticated client may legitimately reuse the same tunnel
	// address, ports, and sequence number without inheriting that rejection.
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
		secondSource,
		path,
		smtpTestClientHello,
	))
}

func TestSmtpGuardRejectsProviderOwnerOverflowWithoutEviction(t *testing.T) {
	settings := DefaultSmtpGuardSettings()
	// one owner opens more connections than its connection limit allows in a
	// window (TestProviderLimitsEachClientsMailConnectionsPerHour), so the
	// limit is off to reach the flow bound
	settings.MaxOwnerConnectionCount = 0
	guard := smtpEgressGuard{settings: settings}
	maxOwnerFlowCount := settings.MaxOwnerFlowCount
	ownerId := NewId()
	for index := 0; index < maxOwnerFlowCount; index++ {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
			ownerId,
			smtpTestSyn(18000+index, smtpImplicitTlsPort, uint32(index+1)),
			nil,
		))
	}
	firstPath := smtpTestSyn(18000, smtpImplicitTlsPort, 1)
	firstKey, ok := smtpFlowKeyForOwnerPath(ownerId, firstPath)
	if !ok {
		t.Fatal("could not build first owner flow key")
	}
	overflowPath := smtpTestSyn(
		18000+maxOwnerFlowCount,
		smtpImplicitTlsPort,
		uint32(maxOwnerFlowCount+1),
	)
	requireSmtpVerdict(t, smtpEgressReject, guard.inspectForOwner(ownerId, overflowPath, nil))
	overflowKey, ok := smtpFlowKeyForOwnerPath(ownerId, overflowPath)
	if !ok {
		t.Fatal("could not build owner overflow flow key")
	}

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	ownerFlowCount := 0
	for key := range guard.flows {
		if key.ownerId == ownerId {
			ownerFlowCount += 1
		}
	}
	if ownerFlowCount != maxOwnerFlowCount {
		t.Fatalf("provider owner retained %d SYN entries, want %d", ownerFlowCount, maxOwnerFlowCount)
	}
	if _, ok := guard.flows[firstKey]; !ok {
		t.Fatal("owner overflow evicted an admitted flow")
	}
	if _, ok := guard.flows[overflowKey]; ok {
		t.Fatal("owner overflow was admitted")
	}
}

func TestSmtpGuardDoesNotTrustClientHelloHeader(t *testing.T) {
	var guard smtpEgressGuard
	ownerId := NewId()
	path := smtpTestPath(19000, smtpImplicitTlsPort, 1000)
	headerBytes := smtpTlsRecordHeaderBytes + smtpTlsHandshakeHeaderBytes
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
		ownerId,
		path,
		smtpTestClientHello[:headerBytes],
	))
	key, ok := smtpFlowKeyForOwnerPath(ownerId, path)
	if !ok {
		t.Fatal("could not build incomplete ClientHello flow key")
	}
	guard.stateLock.Lock()
	flow := guard.flows[key]
	secure := flow != nil && flow.secure
	guard.stateLock.Unlock()
	if secure {
		t.Fatal("nine-byte TLS/handshake header marked an incomplete ClientHello secure")
	}
	malformedBody := make([]byte, len(smtpTestClientHello)-headerBytes)
	requireSmtpVerdict(t, smtpEgressReject, guard.inspectForOwner(
		ownerId,
		smtpTestPath(19000, smtpImplicitTlsPort, 1000+uint32(headerBytes)),
		malformedBody,
	))
}

func TestSmtpGuardIdleTimeoutExpiresSecureTuple(t *testing.T) {
	now := time.Unix(1700000000, 0)
	guard := smtpEgressGuard{
		timeNow: func() time.Time {
			return now
		},
	}
	ownerId := NewId()
	path := smtpTestPath(22000, smtpImplicitTlsPort, 30000)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
		ownerId,
		path,
		smtpTestClientHello,
	))

	now = now.Add(smtpFlowIdleTimeout)
	// The identical tuple must no longer inherit the old secure marker. With
	// no fresh ClientHello, its first post-timeout payload fails closed.
	requireSmtpVerdict(t, smtpEgressReject, guard.inspectForOwner(
		ownerId,
		path,
		[]byte("plaintext after idle timeout"),
	))
}

func TestSmtpGuardIdleReaperKeepsRecentlyActiveFlow(t *testing.T) {
	now := time.Unix(1700000000, 0)
	guard := smtpEgressGuard{
		timeNow: func() time.Time {
			return now
		},
	}
	ownerId := NewId()
	stalePath := smtpTestSyn(22001, smtpImplicitTlsPort, 31000)
	activePath := smtpTestSyn(22002, smtpImplicitTlsPort, 32000)
	triggerPath := smtpTestSyn(22003, smtpImplicitTlsPort, 33000)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(ownerId, stalePath, nil))

	now = now.Add(smtpFlowIdleTimeout / 2)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(ownerId, activePath, nil))

	now = now.Add(smtpFlowIdleTimeout / 2)
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(ownerId, triggerPath, nil))

	staleKey, staleOk := smtpFlowKeyForOwnerPath(ownerId, stalePath)
	activeKey, activeOk := smtpFlowKeyForOwnerPath(ownerId, activePath)
	triggerKey, triggerOk := smtpFlowKeyForOwnerPath(ownerId, triggerPath)
	if !staleOk || !activeOk || !triggerOk {
		t.Fatal("could not build SMTP idle-reaper flow keys")
	}
	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	if _, ok := guard.flows[staleKey]; ok {
		t.Fatal("idle SMTP flow survived its deterministic timeout")
	}
	if _, ok := guard.flows[activeKey]; !ok {
		t.Fatal("recently active SMTP flow was reaped")
	}
	if _, ok := guard.flows[triggerKey]; !ok {
		t.Fatal("flow that triggered SMTP idle reaping was not retained")
	}
}

func TestSmtpGuardBoundsFlowTable(t *testing.T) {
	settings := DefaultSmtpGuardSettings()
	// the device opens more connections than its connection limit allows in a
	// window, so the limit is off to reach the flow bound
	settings.MaxOwnerConnectionCount = 0
	guard := smtpEgressGuard{settings: settings}
	maxFlowCount := settings.MaxFlowCount
	for index := 0; index < maxFlowCount; index++ {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
			smtpTestSyn(10000+index, smtpImplicitTlsPort, uint32(index+1)), nil,
		))
	}
	firstPath := smtpTestSyn(10000, smtpImplicitTlsPort, 1)
	firstKey, ok := smtpFlowKeyForOwnerPath(Id{}, firstPath)
	if !ok {
		t.Fatal("could not build first global flow key")
	}
	overflowPath := smtpTestSyn(10000+maxFlowCount, smtpImplicitTlsPort, uint32(maxFlowCount+1))
	requireSmtpVerdict(t, smtpEgressReject, guard.inspect(overflowPath, nil))
	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	if len(guard.flows) != maxFlowCount {
		t.Fatalf("SMTP flow table size = %d, want %d", len(guard.flows), maxFlowCount)
	}
	if _, ok := guard.flows[firstKey]; !ok {
		t.Fatal("global overflow evicted an admitted flow")
	}
}

func TestSmtpGuardRejectsGlobalOwnerOverflowWithoutEviction(t *testing.T) {
	var guard smtpEgressGuard
	settings := DefaultSmtpGuardSettings()
	maxFlowCount := settings.MaxFlowCount
	maxOwnerFlowCount := settings.MaxOwnerFlowCount
	ownerCount := maxFlowCount / maxOwnerFlowCount
	ownerIds := make([]Id, ownerCount)
	for ownerIndex := range ownerIds {
		ownerIds[ownerIndex] = NewId()
	}
	for index := 0; index < maxFlowCount; index++ {
		ownerId := ownerIds[index/maxOwnerFlowCount]
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
			ownerId,
			smtpTestPath(20000+index, smtpImplicitTlsPort, uint32(index+1)),
			smtpTestClientHello,
		))
	}
	protectedPath := smtpTestPath(20000, smtpImplicitTlsPort, 1)
	protectedKey, ok := smtpFlowKeyForOwnerPath(ownerIds[0], protectedPath)
	if !ok {
		t.Fatal("could not build protected global flow key")
	}
	overflowOwnerId := NewId()
	overflowPath := smtpTestSyn(20000+maxFlowCount, smtpImplicitTlsPort, 50000)
	requireSmtpVerdict(t, smtpEgressReject, guard.inspectForOwner(
		overflowOwnerId,
		overflowPath,
		nil,
	))

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	protectedFlow := guard.flows[protectedKey]
	if protectedFlow == nil || !protectedFlow.secure {
		t.Fatal("global overflow evicted an admitted secure flow")
	}
	if len(guard.flows) != maxFlowCount {
		t.Fatalf("SMTP flow table size = %d, want %d", len(guard.flows), maxFlowCount)
	}
}

func TestSmtpGuardTupleReplacementAtCapacityDoesNotEvictAnotherFlow(t *testing.T) {
	var guard smtpEgressGuard
	settings := DefaultSmtpGuardSettings()
	maxFlowCount := settings.MaxFlowCount
	const firstSourcePort = 12000
	for index := 0; index < maxFlowCount; index++ {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
			smtpTestPath(firstSourcePort+index, smtpImplicitTlsPort, uint32(index+1)),
			smtpTestClientHello,
		))
	}

	firstPath := smtpTestPath(firstSourcePort, smtpImplicitTlsPort, 1)
	firstKey, ok := smtpFlowKeyForOwnerPath(Id{}, firstPath)
	if !ok {
		t.Fatal("could not build the first SMTP flow key")
	}
	lastSourcePort := firstSourcePort + maxFlowCount - 1
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
		smtpTestSyn(lastSourcePort, smtpImplicitTlsPort, 50000),
		nil,
	))

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	if len(guard.flows) != maxFlowCount {
		t.Fatalf("SMTP tuple replacement left %d flows, want %d", len(guard.flows), maxFlowCount)
	}
	if _, ok := guard.flows[firstKey]; !ok {
		t.Fatal("SMTP tuple replacement evicted an unrelated established flow")
	}
}

func smtpTestTcp4Packet(flags byte, sequence uint32, ack uint32, payload []byte) []byte {
	return smtpTestTcp4PacketToPort(smtpImplicitTlsPort, flags, sequence, ack, payload)
}

func smtpTestTcp4PacketToPort(destinationPort int, flags byte, sequence uint32, ack uint32, payload []byte) []byte {
	return smtpTestTcp4PacketBetweenPorts(47001, destinationPort, flags, sequence, ack, payload)
}

// smtpTestTcp4PacketBetweenPorts is smtpTestTcp4PacketToPort from the app's
// sourcePort, so each connection of a test has its own tuple.
func smtpTestTcp4PacketBetweenPorts(
	sourcePort int,
	destinationPort int,
	flags byte,
	sequence uint32,
	ack uint32,
	payload []byte,
) []byte {
	sourceIp := net.IPv4(10, 0, 0, 2).To4()
	destinationIp := net.IPv4(203, 0, 113, 10).To4()
	packet := make([]byte, Ipv4HeaderSizeWithoutExtensions+TcpHeaderSizeWithoutExtensions+len(payload))
	writeIpv4Header(packet, ipProtocolNumberTcp, sourceIp, destinationIp)
	tcp := packet[Ipv4HeaderSizeWithoutExtensions:]
	binary.BigEndian.PutUint16(tcp[0:2], uint16(sourcePort))
	binary.BigEndian.PutUint16(tcp[2:4], uint16(destinationPort))
	binary.BigEndian.PutUint32(tcp[4:8], sequence)
	binary.BigEndian.PutUint32(tcp[8:12], ack)
	tcp[12] = byte(TcpHeaderSizeWithoutExtensions/4) << 4
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:16], 65535)
	copy(tcp[TcpHeaderSizeWithoutExtensions:], payload)
	binary.BigEndian.PutUint16(tcp[16:18], transportChecksum(
		ipProtocolNumberTcp,
		sourceIp,
		destinationIp,
		tcp,
	))
	return packet
}

func TestTcpRstForSmtpPolicyReject(t *testing.T) {
	packet := smtpTestTcp4Packet(byte(tcpFlagAck|tcpFlagPsh), 12000, 34000, []byte("plaintext"))
	reset := tcpRstForPolicyReject(packet)
	if reset == nil {
		t.Fatal("SMTP policy rejection did not build a TCP reset")
	}
	defer MessagePoolReturn(reset)

	ipProtocol, sourceIp, destinationIp, transport, ok := parseIpv4(reset)
	if !ok || ipProtocol != ipProtocolNumberTcp {
		t.Fatal("SMTP policy reset is not valid IPv4/TCP")
	}
	var tcp parsedTcp
	if !parseTcpPacket(sourceIp, destinationIp, transport, &tcp) {
		t.Fatal("could not parse SMTP policy reset")
	}
	if !tcp.rst || tcp.ack || tcp.seq != 34000 {
		t.Fatalf("reset flags/sequence = rst:%t ack:%t seq:%d", tcp.rst, tcp.ack, tcp.seq)
	}
	if !sourceIp.Equal(net.IPv4(203, 0, 113, 10)) || !destinationIp.Equal(net.IPv4(10, 0, 0, 2)) {
		t.Fatalf("reset addresses were not reversed: %s -> %s", sourceIp, destinationIp)
	}
	if tcp.sourcePort != smtpImplicitTlsPort || tcp.destinationPort != 47001 {
		t.Fatalf("reset ports = %d -> %d", tcp.sourcePort, tcp.destinationPort)
	}
	if checksum := transportChecksum(ipProtocolNumberTcp, sourceIp, destinationIp, transport); checksum != 0 {
		t.Fatalf("reset TCP checksum verification = %#x, want 0", checksum)
	}

	rstPacket := smtpTestTcp4Packet(byte(tcpFlagRst), 1, 0, nil)
	if secondReset := tcpRstForPolicyReject(rstPacket); secondReset != nil {
		MessagePoolReturn(secondReset)
		t.Fatal("policy reset builder answered a reset with another reset")
	}
}

// A full negotiating count refuses a new flow, and every way a flow stops
// negotiating (its ClientHello completes, its stream is rejected, FIN, RST,
// the idle reap) admits the next one; secure and rejected flows keep their
// table slots but do not count.
func TestSmtpGuardNegotiatingFlowsAdmitTheNextOnceOneStopsNegotiating(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	guard := smtpEgressGuard{
		settings: &SmtpGuardSettings{
			MaxFlowCount:            1024,
			MaxOwnerFlowCount:       128,
			MaxNegotiatingFlowCount: 1,
		},
		timeNow: func() time.Time {
			return now
		},
	}
	const synSequence = uint32(1000)
	sourcePort := 42000
	open := func() (int, smtpEgressVerdict) {
		sourcePort += 1
		return sourcePort, guard.inspect(smtpTestSyn(sourcePort, smtpImplicitTlsPort, synSequence), nil)
	}
	stops := []struct {
		name string
		stop func(port int)
	}{
		{name: "secure", stop: func(port int) {
			requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(
				smtpTestPath(port, smtpImplicitTlsPort, synSequence+1), smtpTestClientHello,
			))
		}},
		{name: "rejected", stop: func(port int) {
			requireSmtpVerdict(t, smtpEgressReject, guard.inspect(
				smtpTestPath(port, smtpImplicitTlsPort, synSequence+1), []byte("EHLO a.example\r\n"),
			))
		}},
		{name: "fin", stop: func(port int) {
			path := smtpTestPath(port, smtpImplicitTlsPort, synSequence+1)
			path.Fin = true
			requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(path, nil))
		}},
		{name: "rst", stop: func(port int) {
			path := smtpTestPath(port, smtpImplicitTlsPort, synSequence+1)
			path.Rst = true
			requireSmtpVerdict(t, smtpEgressAllow, guard.inspect(path, nil))
		}},
		{name: "idle", stop: func(port int) {
			// the next flow's packet runs the reap
			now = now.Add(smtpFlowIdleTimeout + smtpFlowIdleReapInterval)
		}},
	}
	port, verdict := open()
	requireSmtpVerdict(t, smtpEgressAllow, verdict)
	for _, s := range stops {
		if _, verdict := open(); verdict != smtpEgressReject {
			t.Fatalf("before %s: a flow past the negotiating cap was admitted", s.name)
		}
		s.stop(port)
		if port, verdict = open(); verdict != smtpEgressAllow {
			t.Fatalf("after %s: the next flow was refused", s.name)
		}
	}

	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	negotiatingFlowCount := 0
	for _, flow := range guard.flows {
		if flow.negotiating() {
			negotiatingFlowCount += 1
		}
	}
	if negotiatingFlowCount != 1 || guard.negotiatingFlowCount != negotiatingFlowCount {
		t.Fatalf("%d negotiating flows counted as %d, want 1", negotiatingFlowCount, guard.negotiatingFlowCount)
	}
}

// A guard with a memory budget charges every flow to its ledger, so the
// negotiating count does not refuse its flows.
func TestSmtpGuardNegotiatingFlowsDoNotBindABudgetedGuard(t *testing.T) {
	guard := smtpEgressGuard{
		memoryBudget: NewTransferMemoryBudget(4 * natSmtpFlowBytes),
		settings: &SmtpGuardSettings{
			MaxFlowCount:            1024,
			MaxOwnerFlowCount:       128,
			MaxNegotiatingFlowCount: 1,
		},
	}
	defer guard.close()
	for index := range 3 {
		requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(
			NewId(),
			smtpTestSyn(43000+index, smtpImplicitTlsPort, 1000),
			nil,
		))
	}
}

// The negotiating flows are a low-tier count: the unscaled 1024 unbudgeted
// and at Android's 64 MiB, 8 at the iOS packet tunnel's 32 MiB.
func TestSmtpGuardSettingsNegotiatingFlowsAreALowTierCount(t *testing.T) {
	previous := MemoryBudget()
	defer SetMemoryBudget(previous)
	for _, c := range []struct {
		budgetByteCount ByteCount
		want            int
	}{
		{budgetByteCount: 0, want: 1024},
		{budgetByteCount: mib(64), want: 1024},
		{budgetByteCount: mib(32), want: 8},
	} {
		SetMemoryBudget(c.budgetByteCount)
		settings := DefaultSmtpGuardSettings()
		if settings.MaxNegotiatingFlowCount != c.want || settings.MaxFlowCount != 1024 {
			t.Errorf("at a %d-byte budget the smtp guard keeps %d negotiating of %d flows, want %d of 1024",
				c.budgetByteCount, settings.MaxNegotiatingFlowCount, settings.MaxFlowCount, c.want)
		}
	}
}

// An smtp guard with the settings the iOS packet tunnel's multi client takes,
// whose negotiating flows are the low tier's (8), and whose clock stands
// still, so no idle reap retires a flow during a test.
func newSmtpTestIosGuard(t *testing.T) *smtpEgressGuard {
	t.Helper()
	var settings *SmtpGuardSettings
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		settings = DefaultMultiClientSettings().SmtpGuardSettings
	})
	if settings.MaxNegotiatingFlowCount <= 0 || settings.MaxFlowCount <= settings.MaxNegotiatingFlowCount {
		t.Fatalf("the iOS smtp guard keeps %d negotiating of %d flows, want a negotiating cap below the flow cap",
			settings.MaxNegotiatingFlowCount, settings.MaxFlowCount)
	}
	now := time.Unix(1_000_000, 0)
	return &smtpEgressGuard{
		settings: settings,
		timeNow: func() time.Time {
			return now
		},
	}
}

// One mail client's smtp connection through a guard, each segment parsed from
// a packet as the tun hands it. An app segment is inspected, and a server
// segment retires the app's tuple on FIN or RST (retireReturnForOwner), as the
// multi client and the provider do. The zero owner is the client side.
type smtpTestConnection struct {
	t          *testing.T
	guard      *smtpEgressGuard
	ownerId    Id
	appPort    int
	serverPort int
	// the app's next sequence number
	sequence uint32
	// the server's next sequence number
	serverSequence uint32
}

// A connection from an app port to an smtp server port, at the given owner.
func newSmtpTestConnection(t *testing.T, guard *smtpEgressGuard, ownerId Id, appPort int, serverPort int) *smtpTestConnection {
	return &smtpTestConnection{
		t:              t,
		guard:          guard,
		ownerId:        ownerId,
		appPort:        appPort,
		serverPort:     serverPort,
		sequence:       1000,
		serverSequence: 9000,
	}
}

// Sends one segment at sequence, from the app or from the server; a server
// segment's verdict is always allow.
func (self *smtpTestConnection) segment(fromServer bool, flags byte, sequence uint32, payload []byte) smtpEgressVerdict {
	self.t.Helper()
	path := &IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.IPv4(192, 0, 2, 2).To4(),
		SourcePort:      self.appPort,
		DestinationIp:   net.IPv4(203, 0, 113, 25).To4(),
		DestinationPort: self.serverPort,
	}
	if fromServer {
		path = path.Reverse()
	}
	ipPath, segmentPayload, err := ParseIpPathWithPayload(ipOosTcpPacketSequence(path, flags, sequence, payload))
	if err != nil {
		self.t.Fatal(err)
	}
	if fromServer {
		self.guard.retireReturnForOwner(self.ownerId, ipPath)
		return smtpEgressAllow
	}
	return self.guard.inspectForOwner(self.ownerId, ipPath, segmentPayload)
}

// Sends the app's next segment; SYN and FIN take a sequence number each.
func (self *smtpTestConnection) app(flags byte, payload []byte) smtpEgressVerdict {
	self.t.Helper()
	verdict := self.segment(false, flags, self.sequence, payload)
	self.sequence += uint32(len(payload))
	if flags&(tcpFlagSyn|tcpFlagFin) != 0 {
		self.sequence += 1
	}
	return verdict
}

// Sends the server's next payload-less segment.
func (self *smtpTestConnection) server(flags byte) {
	self.t.Helper()
	self.segment(true, flags, self.serverSequence, nil)
	if flags&(tcpFlagSyn|tcpFlagFin) != 0 {
		self.serverSequence += 1
	}
}

// SYN, the ACK of the server's SYN-ACK, the bytes that make the flow secure (a
// TLS ClientHello on 465 and its alternate; EHLO, STARTTLS, then a ClientHello
// on 587 and its alternates), and an opaque TLS record, each allowed.
func (self *smtpTestConnection) open() {
	self.t.Helper()
	requireSmtpVerdict(self.t, smtpEgressAllow, self.app(tcpFlagSyn, nil))
	requireSmtpVerdict(self.t, smtpEgressAllow, self.app(tcpFlagAck, nil))
	if smtpStandardPort(self.serverPort) == smtpStartTlsPort {
		requireSmtpVerdict(self.t, smtpEgressAllow, self.app(tcpFlagAck|tcpFlagPsh, []byte("EHLO device.example\r\n")))
		requireSmtpVerdict(self.t, smtpEgressAllow, self.app(tcpFlagAck|tcpFlagPsh, []byte("STARTTLS\r\n")))
	}
	requireSmtpVerdict(self.t, smtpEgressAllow, self.app(tcpFlagAck|tcpFlagPsh, smtpTestClientHello))
	requireSmtpVerdict(self.t, smtpEgressAllow, self.app(tcpFlagAck|tcpFlagPsh, []byte{0x17, 0x03, 0x03, 0x00, 0x02, 0xaa, 0xbb}))
}

// The flows the guard holds, and of those the negotiating ones, as counted.
func smtpTestGuardFlowCounts(guard *smtpEgressGuard) (flowCount int, negotiatingFlowCount int) {
	guard.stateLock.Lock()
	defer guard.stateLock.Unlock()
	return len(guard.flows), guard.negotiatingFlowCount
}

// A mail client that closes its connection first sends its last ACK, of the
// server's FIN, after its own FIN ended the flow. With the iOS cap, as many
// closed connections as the cap must leave the next connection's SYN
// admitted: the last ACK of each holds no negotiating slot.
func TestSmtpGuardClosedConnectionsReleaseTheirNegotiatingSlots(t *testing.T) {
	guard := newSmtpTestIosGuard(t)
	limit := guard.settings.MaxNegotiatingFlowCount
	for index := range limit {
		serverPort := smtpImplicitTlsPort
		if index%2 == 1 {
			serverPort = smtpStartTlsPort
		}
		connection := newSmtpTestConnection(t, guard, Id{}, 30000+index, serverPort)
		connection.open()
		requireSmtpVerdict(t, smtpEgressAllow, connection.app(tcpFlagFin|tcpFlagAck, nil))
		connection.server(tcpFlagFin | tcpFlagAck)
		requireSmtpVerdict(t, smtpEgressAllow, connection.app(tcpFlagAck, nil))
	}
	next := newSmtpTestConnection(t, guard, Id{}, 30000+limit, smtpStartTlsPort)
	if verdict := next.app(tcpFlagSyn, nil); verdict != smtpEgressAllow {
		flowCount, negotiatingFlowCount := smtpTestGuardFlowCounts(guard)
		t.Fatalf("after %d closed connections the next SYN was refused; the guard holds %d flows, %d negotiating",
			limit, flowCount, negotiatingFlowCount)
	}
}

// With the iOS cap, as many connections as the cap that are truly
// negotiating (a ClientHello one byte short) refuse the next SYN, and the data
// of a tuple the guard does not hold, which it would have to inspect; a
// payload-less segment of such a tuple has nothing to inspect and passes with
// no flow. Once one of them ends, the next SYN is admitted.
func TestSmtpGuardNegotiatingConnectionsStillHoldTheIosCap(t *testing.T) {
	guard := newSmtpTestIosGuard(t)
	limit := guard.settings.MaxNegotiatingFlowCount
	connections := []*smtpTestConnection{}
	for index := range limit {
		connection := newSmtpTestConnection(t, guard, Id{}, 31000+index, smtpImplicitTlsPort)
		requireSmtpVerdict(t, smtpEgressAllow, connection.app(tcpFlagSyn, nil))
		requireSmtpVerdict(t, smtpEgressAllow, connection.app(tcpFlagAck, nil))
		requireSmtpVerdict(t, smtpEgressAllow, connection.app(
			tcpFlagAck|tcpFlagPsh, smtpTestClientHello[:len(smtpTestClientHello)-1],
		))
		connections = append(connections, connection)
	}

	overflowPort := 31000 + limit
	if verdict := newSmtpTestConnection(t, guard, Id{}, overflowPort, smtpImplicitTlsPort).app(tcpFlagSyn, nil); verdict != smtpEgressReject {
		t.Fatalf("%d negotiating connections admitted another SYN", limit)
	}
	if verdict := newSmtpTestConnection(t, guard, Id{}, overflowPort+1, smtpImplicitTlsPort).app(
		tcpFlagAck|tcpFlagPsh, smtpTestClientHello,
	); verdict != smtpEgressReject {
		t.Fatalf("%d negotiating connections admitted the data of an unheld tuple", limit)
	}
	for _, flags := range []byte{tcpFlagAck, tcpFlagFin | tcpFlagAck, tcpFlagRst} {
		if verdict := newSmtpTestConnection(t, guard, Id{}, overflowPort+2, smtpImplicitTlsPort).app(flags, nil); verdict != smtpEgressAllow {
			t.Fatalf("a payload-less segment (flags %#x) of an unheld tuple was refused", flags)
		}
	}
	if flowCount, negotiatingFlowCount := smtpTestGuardFlowCounts(guard); flowCount != limit || negotiatingFlowCount != limit {
		t.Fatalf("the guard holds %d flows, %d negotiating, want %d of each", flowCount, negotiatingFlowCount, limit)
	}

	requireSmtpVerdict(t, smtpEgressAllow, connections[0].app(tcpFlagFin|tcpFlagAck, nil))
	if verdict := newSmtpTestConnection(t, guard, Id{}, overflowPort, smtpImplicitTlsPort).app(tcpFlagSyn, nil); verdict != smtpEgressAllow {
		t.Fatal("the next SYN was refused after a negotiating connection ended")
	}
}

// However a connection ends (the app's FIN first, the server's FIN first, a
// RST from either side), no segment that arrives after it ended (the last ACK,
// a retransmitted FIN, a duplicate ACK, a RST) opens a flow, on the client's
// guard and on a provider's, which charges each flow to its ledger.
func TestSmtpGuardLatePacketsOfAClosedConnectionOpenNoFlow(t *testing.T) {
	closes := []struct {
		name  string
		close func(connection *smtpTestConnection)
	}{
		{name: "app fin first", close: func(connection *smtpTestConnection) {
			connection.app(tcpFlagFin|tcpFlagAck, nil)
			connection.server(tcpFlagFin | tcpFlagAck)
		}},
		{name: "server fin first", close: func(connection *smtpTestConnection) {
			connection.server(tcpFlagFin | tcpFlagAck)
		}},
		{name: "app rst", close: func(connection *smtpTestConnection) {
			connection.app(tcpFlagRst|tcpFlagAck, nil)
		}},
		{name: "server rst", close: func(connection *smtpTestConnection) {
			connection.server(tcpFlagRst)
		}},
	}
	lates := []struct {
		name  string
		flags byte
	}{
		{name: "last ack", flags: tcpFlagAck},
		{name: "fin", flags: tcpFlagFin | tcpFlagAck},
		{name: "duplicate ack", flags: tcpFlagAck},
		{name: "rst", flags: tcpFlagRst},
	}
	for _, c := range closes {
		ledger := NewTransferMemoryBudget(4 * natSmtpFlowBytes)
		clientGuard := newSmtpTestIosGuard(t)
		providerGuard := &smtpEgressGuard{
			memoryBudget: ledger,
			timeNow:      clientGuard.timeNow,
		}
		for _, connection := range []*smtpTestConnection{
			newSmtpTestConnection(t, clientGuard, Id{}, 32000, smtpStartTlsPort),
			newSmtpTestConnection(t, providerGuard, NewId(), 32000, smtpImplicitTlsPort),
		} {
			connection.open()
			c.close(connection)
			for _, late := range lates {
				if verdict := connection.app(late.flags, nil); verdict != smtpEgressAllow {
					t.Fatalf("%s: the late %s of a closed connection was refused", c.name, late.name)
				}
				if flowCount, negotiatingFlowCount := smtpTestGuardFlowCounts(connection.guard); flowCount != 0 || negotiatingFlowCount != 0 {
					t.Fatalf("%s: the late %s of a closed connection opened a flow (%d flows, %d negotiating)",
						c.name, late.name, flowCount, negotiatingFlowCount)
				}
			}
		}
		// the owner's connection times outlive the connection, to hold its
		// connection limit for the window; no flow's bytes do
		ownerConnectionsByteCount := smtpOwnerConnectionsByteCount(DefaultSmtpGuardSettings().MaxOwnerConnectionCount)
		if ledger.UsedByteCount() != ownerConnectionsByteCount {
			t.Fatalf("%s: the provider's ledger holds %d bytes for a closed connection, want the owner's connection times (%d)",
				c.name, ledger.UsedByteCount(), ownerConnectionsByteCount)
		}
		providerGuard.close()
		if ledger.UsedByteCount() != 0 {
			t.Fatalf("%s: the provider's ledger holds %d bytes after the guard closed", c.name, ledger.UsedByteCount())
		}
	}
}

// smtpTestConnectionClock is a guard clock a test moves by hand.
type smtpTestConnectionClock struct {
	now time.Time
}

func (self *smtpTestConnectionClock) advance(duration time.Duration) {
	self.now = self.now.Add(duration)
}

// smtpTestMailConnection opens connection index of ownerId through guard: a
// SYN to 465, or to 587 for an odd index, from its own app port.
func smtpTestMailConnection(guard *smtpEgressGuard, ownerId Id, index int) smtpEgressInspection {
	destinationPort := smtpImplicitTlsPort
	if index%2 == 1 {
		destinationPort = smtpStartTlsPort
	}
	return guard.inspectForOwnerResult(
		ownerId,
		smtpTestSyn(20000+index, destinationPort, uint32(100000+index)),
		nil,
	)
}

// smtpTestCloseMailConnection resets connection index of ownerId, so the
// guard holds no flow of it.
func smtpTestCloseMailConnection(t *testing.T, guard *smtpEgressGuard, ownerId Id, index int) {
	t.Helper()
	destinationPort := smtpImplicitTlsPort
	if index%2 == 1 {
		destinationPort = smtpStartTlsPort
	}
	rst := smtpTestPath(20000+index, destinationPort, uint32(100000+index+1))
	rst.Rst = true
	requireSmtpVerdict(t, smtpEgressAllow, guard.inspectForOwner(ownerId, rst, nil))
}

// A provider limits each remote client's mail connections, not only its
// concurrent flows (owner decision 2026-12-17, alert 234): a client that opens
// and closes one connection after another stayed under the flow bounds
// (MaxOwnerFlowCount) however many it opened, so a provider sent its bulk mail.
// Each connection here closes before the next. The client's first
// MaxOwnerConnectionCount connections in an hour are allowed; the next is
// refused as connection limited, and so is every retry while the window is
// full. A retransmitted SYN is the same connection, a refused one is not
// counted, and another client keeps its own count. An hour after its first
// connection the client may open one more.
func TestSmtpGuardLimitsEachOwnersMailConnectionsPerHour(t *testing.T) {
	settings := DefaultSmtpGuardSettings()
	limit := settings.MaxOwnerConnectionCount
	if limit <= 0 || settings.OwnerConnectionWindow != time.Hour {
		t.Fatalf("default mail connection limit = %d per %s, want a limit per hour", limit, settings.OwnerConnectionWindow)
	}
	clock := &smtpTestConnectionClock{now: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	guard := smtpEgressGuard{settings: settings, timeNow: func() time.Time { return clock.now }}
	ownerId := NewId()
	// the connections are spread over half the window, all inside it
	spacing := settings.OwnerConnectionWindow / time.Duration(2*limit)
	for index := range limit {
		inspection := smtpTestMailConnection(&guard, ownerId, index)
		if inspection.verdict != smtpEgressAllow {
			t.Fatalf("mail connection %d of %d in the hour was refused", index+1, limit)
		}
		// a retransmitted SYN is the same connection
		if retransmit := smtpTestMailConnection(&guard, ownerId, index); retransmit.verdict != smtpEgressAllow {
			t.Fatalf("the retransmitted SYN of mail connection %d was refused", index+1)
		}
		smtpTestCloseMailConnection(t, &guard, ownerId, index)
		clock.advance(spacing)
	}
	if flowCount, _ := smtpTestGuardFlowCounts(&guard); flowCount != 0 {
		t.Fatalf("the guard holds %d flows of closed connections", flowCount)
	}

	for retry := range 3 {
		inspection := smtpTestMailConnection(&guard, ownerId, limit+retry)
		if inspection.verdict != smtpEgressReject || !inspection.connectionLimited {
			t.Fatalf("mail connection %d in the hour: verdict %d, connection limited %t; want refused by the limit",
				limit+1+retry, inspection.verdict, inspection.connectionLimited)
		}
	}
	// a client that disconnects and reconnects keeps its count
	guard.retireOwner(ownerId)
	if inspection := smtpTestMailConnection(&guard, ownerId, limit+3); inspection.verdict != smtpEgressReject {
		t.Fatal("a reconnected client's mail connection past the limit was allowed")
	}

	otherOwnerId := NewId()
	if inspection := smtpTestMailConnection(&guard, otherOwnerId, 0); inspection.verdict != smtpEgressAllow {
		t.Fatal("another client's first mail connection was refused")
	}

	// the first connection leaves the window an hour after it opened; the
	// refused ones were not counted, so exactly one more is allowed
	clock.advance(settings.OwnerConnectionWindow - spacing*time.Duration(limit))
	if inspection := smtpTestMailConnection(&guard, ownerId, limit+4); inspection.verdict != smtpEgressAllow {
		t.Fatal("the client's mail connection an hour after its first was refused")
	}
	if inspection := smtpTestMailConnection(&guard, ownerId, limit+5); inspection.verdict != smtpEgressReject {
		t.Fatal("the client's second mail connection an hour after its first was allowed")
	}
}

// The device's own guard (the multi client's, one owner) limits the device's
// mail connections across all its providers the same way.
func TestSmtpGuardLimitsTheDevicesMailConnectionsPerHour(t *testing.T) {
	settings := DefaultSmtpGuardSettings()
	limit := settings.MaxOwnerConnectionCount
	clock := &smtpTestConnectionClock{now: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	guard := smtpEgressGuard{settings: settings, timeNow: func() time.Time { return clock.now }}
	for index := range limit {
		if inspection := smtpTestMailConnection(&guard, Id{}, index); inspection.verdict != smtpEgressAllow {
			t.Fatalf("device mail connection %d of %d in the hour was refused", index+1, limit)
		}
		smtpTestCloseMailConnection(t, &guard, Id{}, index)
		clock.advance(time.Second)
	}
	inspection := smtpTestMailConnection(&guard, Id{}, limit)
	if inspection.verdict != smtpEgressReject || !inspection.connectionLimited {
		t.Fatal("the device's mail connection past the limit was not refused by the limit")
	}
}

// The guard keeps connection times for at most MaxConnectionOwnerCount
// clients. With the table full a new client's mail connection is refused,
// and no other client's times are dropped to make room; once a client's
// connections have all left the window, the idle reap frees its slot.
func TestSmtpGuardConnectionOwnerTableRefusesNewOwnersWithoutDroppingOthers(t *testing.T) {
	settings := DefaultSmtpGuardSettings()
	settings.MaxConnectionOwnerCount = 2
	settings.MaxOwnerConnectionCount = 1
	clock := &smtpTestConnectionClock{now: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	guard := smtpEgressGuard{settings: settings, timeNow: func() time.Time { return clock.now }}
	firstOwnerId, secondOwnerId, thirdOwnerId := NewId(), NewId(), NewId()
	for _, ownerId := range []Id{firstOwnerId, secondOwnerId} {
		if inspection := smtpTestMailConnection(&guard, ownerId, 0); inspection.verdict != smtpEgressAllow {
			t.Fatal("a client's first mail connection was refused with room in the table")
		}
	}
	if inspection := smtpTestMailConnection(&guard, thirdOwnerId, 0); inspection.verdict != smtpEgressReject {
		t.Fatal("a new client's mail connection was allowed with the table full")
	}
	// the first client's time was kept: its next connection is still limited
	if inspection := smtpTestMailConnection(&guard, firstOwnerId, 1); !inspection.connectionLimited {
		t.Fatal("a full table dropped another client's connection times")
	}
	clock.advance(settings.OwnerConnectionWindow + smtpFlowIdleReapInterval)
	if inspection := smtpTestMailConnection(&guard, thirdOwnerId, 1); inspection.verdict != smtpEgressAllow {
		t.Fatal("the table kept clients whose connections had all left the window")
	}
}

// The alternate submission ports mail services offer, and the standard port
// whose rules each takes (owner decision 2026-12-18: "treat like 587").
var smtpTestAlternateSubmissionPorts = []struct {
	port         int
	standardPort int
}{
	{port: smtpAlternateStartTlsPort, standardPort: smtpStartTlsPort},
	{port: smtpSecondAlternateStartTlsPort, standardPort: smtpStartTlsPort},
	{port: smtpRelayAlternateStartTlsPort, standardPort: smtpStartTlsPort},
	{port: smtpAlternateImplicitTlsPort, standardPort: smtpImplicitTlsPort},
}

// Each alternate submission port gets the encryption rule of its standard
// port. Before, the guard inspected only 465 and 587 (and then not 3535), so
// the alternates had no rule. Each script here, a new connection's SYN, its ACK and
// then the app's segments, gets the same verdict on every segment as on the
// standard port: plaintext mail commands are refused before encryption, and
// EHLO, STARTTLS and a ClientHello on the STARTTLS ports, or a ClientHello on
// the TLS ports, secure the connection.
func TestSmtpAlternateSubmissionPortsTakeTheirStandardPortsEncryptionRule(t *testing.T) {
	opaque := []byte{0x17, 0x03, 0x03, 0x00, 0x02, 0xaa, 0xbb}
	scripts := []struct {
		name     string
		payloads [][]byte
		// the plaintext mail command of the last segment is refused on
		// every port
		refused bool
	}{
		{name: "auth first", payloads: [][]byte{[]byte("AUTH PLAIN c2VjcmV0\r\n")}, refused: true},
		{name: "mail first", payloads: [][]byte{[]byte("MAIL FROM:<sender@example.com>\r\n")}, refused: true},
		{name: "auth after ehlo", payloads: [][]byte{
			[]byte("EHLO client.example\r\n"),
			[]byte("AUTH LOGIN\r\n"),
		}, refused: true},
		{name: "mail after starttls", payloads: [][]byte{
			[]byte("EHLO client.example\r\n"),
			[]byte("STARTTLS\r\n"),
			[]byte("MAIL FROM:<sender@example.com>\r\n"),
		}, refused: true},
		{name: "starttls then tls", payloads: [][]byte{
			[]byte("EHLO client.example\r\n"),
			[]byte("STARTTLS\r\n"),
			smtpTestClientHello,
			opaque,
		}},
		{name: "tls first", payloads: [][]byte{smtpTestClientHello, opaque}},
	}
	verdicts := func(guard *smtpEgressGuard, serverPort int, appPort int, payloads [][]byte) []smtpEgressVerdict {
		connection := newSmtpTestConnection(t, guard, Id{}, appPort, serverPort)
		result := []smtpEgressVerdict{
			connection.app(tcpFlagSyn, nil),
			connection.app(tcpFlagAck, nil),
		}
		for _, payload := range payloads {
			result = append(result, connection.app(tcpFlagAck|tcpFlagPsh, payload))
		}
		return result
	}
	for _, alternate := range smtpTestAlternateSubmissionPorts {
		for index, script := range scripts {
			var standardGuard smtpEgressGuard
			var alternateGuard smtpEgressGuard
			want := verdicts(&standardGuard, alternate.standardPort, 33000+index, script.payloads)
			got := verdicts(&alternateGuard, alternate.port, 33000+index, script.payloads)
			for segment := range want {
				if got[segment] != want[segment] {
					t.Errorf("TCP/%d %s: segment %d verdict %d, want %d as on TCP/%d",
						alternate.port, script.name, segment, got[segment], want[segment], alternate.standardPort)
				}
			}
			if script.refused && got[len(got)-1] != smtpEgressReject {
				t.Errorf("TCP/%d %s: the plaintext mail command was not refused", alternate.port, script.name)
			}
		}
	}
}

// Every submission port counts toward one mail connection limit per owner.
// Before, the guard counted only 465 and 587, so the alternates had no limit.
// An owner that fills its hour on 587 alone is refused on each alternate, and
// one that fills it on the alternates is refused on 465 and 587, on a
// provider (a client's owner id) and on the device (the zero owner).
func TestSmtpAlternateSubmissionPortsShareTheMailConnectionLimit(t *testing.T) {
	settings := DefaultSmtpGuardSettings()
	limit := settings.MaxOwnerConnectionCount
	alternatePorts := []int{}
	for _, alternate := range smtpTestAlternateSubmissionPorts {
		alternatePorts = append(alternatePorts, alternate.port)
	}
	fills := []struct {
		name      string
		fillPorts []int
		nextPorts []int
	}{
		{name: "587", fillPorts: []int{smtpStartTlsPort}, nextPorts: alternatePorts},
		{name: "alternates", fillPorts: alternatePorts, nextPorts: []int{smtpImplicitTlsPort, smtpStartTlsPort}},
	}
	for _, ownerId := range []Id{NewId(), {}} {
		for _, fill := range fills {
			clock := &smtpTestConnectionClock{now: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
			guard := smtpEgressGuard{settings: settings, timeNow: func() time.Time { return clock.now }}
			for index := range limit {
				port := fill.fillPorts[index%len(fill.fillPorts)]
				connection := newSmtpTestConnection(t, &guard, ownerId, 34000+index, port)
				if verdict := connection.app(tcpFlagSyn, nil); verdict != smtpEgressAllow {
					t.Fatalf("filling on %s: mail connection %d of %d (TCP/%d) verdict %d, want allowed",
						fill.name, index+1, limit, port, verdict)
				}
				requireSmtpVerdict(t, smtpEgressAllow, connection.app(tcpFlagRst|tcpFlagAck, nil))
				clock.advance(time.Second)
			}
			for index, port := range fill.nextPorts {
				path := smtpTestSyn(35000+index, port, uint32(500000+index))
				inspection := guard.inspectForOwnerResult(ownerId, path, nil)
				if inspection.verdict != smtpEgressReject || !inspection.connectionLimited {
					t.Errorf("after %d mail connections on %s, TCP/%d: verdict %d, connection limited %t; want refused by the limit",
						limit, fill.name, port, inspection.verdict, inspection.connectionLimited)
				}
			}
		}
	}
}
