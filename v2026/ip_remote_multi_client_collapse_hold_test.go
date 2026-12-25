package connect

import (
	"context"
	"net"
	"testing"
	"time"
)

func collapseTestPacket(seq uint32, ack uint32, payload int, syn bool, rst bool) *parsedPacket {
	return &parsedPacket{
		payload: make([]byte, payload),
		ipPath: &IpPath{
			Version:             4,
			Protocol:            IpProtocolTcp,
			SourceIp:            net.ParseIP("10.11.12.13"),
			SourcePort:          54321,
			DestinationIp:       net.ParseIP("93.184.216.34"),
			DestinationPort:     443,
			SequenceNumber:      seq,
			AckSequenceNumber:   ack,
			TcpWindowSize:       32 * 1024,
			TcpPayloadByteCount: payload,
			Syn:                 syn,
			Rst:                 rst,
		},
	}
}

func collapseTestClient(maxHold time.Duration) (*RemoteUserNatMultiClient, *multiClientChannelUpdate) {
	client := &RemoteUserNatMultiClient{
		settings: &MultiClientSettings{
			TcpCollapsePrevention: true,
			TcpCollapseMaxHold:    maxHold,
		},
	}
	update := newMultiClientChannelUpdate(context.Background(), collapseTestPacket(0, 0, 0, false, false).ipPath)
	return client, update
}

// Uses a selected compatibility client whose IP packets require Transfer ACKs.
func collapseTestCanSend(
	client *RemoteUserNatMultiClient,
	update *multiClientChannelUpdate,
	packet *parsedPacket,
) bool {
	return client.canSendPacket(packet, update, &multiClientChannel{
		settings: client.settings,
	})
}

// An explicit positive compatibility hold admits an aged retransmit. The
// shipping default is a lifetime hold; this test pins the opt-in escape only.
func TestTcpCollapseHoldReleasesRetransmit(t *testing.T) {
	maxHold := 50 * time.Millisecond
	client, update := collapseTestClient(maxHold)

	// commit a data packet: this advances the sequence state
	first := collapseTestPacket(1000, 5000, 100, false, false)
	AssertEqual(t, collapseTestCanSend(client, update, first), true)
	update.updateSequence(first)

	// an identical retransmit is collapsed while inside the hold
	retransmit := collapseTestPacket(1000, 5000, 100, false, false)
	AssertEqual(t, collapseTestCanSend(client, update, retransmit), false)

	time.Sleep(maxHold + 20*time.Millisecond)

	// past the hold, the retransmit is let through
	AssertEqual(t, collapseTestCanSend(client, update, retransmit), true)

	// A gate check is read-only. Only successful queue admission consumes the
	// escape; a refused send must leave the immediate retry eligible.
	AssertEqual(t, collapseTestCanSend(client, update, retransmit), true)
	update.updateSequence(retransmit)
	// After that commit, the window restarts.
	AssertEqual(t, collapseTestCanSend(client, update, retransmit), false)
}

// Zero is the lifetime default: elapsed time alone never revokes ownership.
func TestTcpCollapseHoldDisabled(t *testing.T) {
	client, update := collapseTestClient(0)

	first := collapseTestPacket(1000, 5000, 100, false, false)
	AssertEqual(t, collapseTestCanSend(client, update, first), true)
	update.updateSequence(first)

	retransmit := collapseTestPacket(1000, 5000, 100, false, false)
	AssertEqual(t, collapseTestCanSend(client, update, retransmit), false)

	time.Sleep(60 * time.Millisecond)

	AssertEqual(t, collapseTestCanSend(client, update, retransmit), false)
}

// the hold must not interfere with packets that legitimately advance the flow,
// nor with a fresh SYN generation or RST
func TestTcpCollapseHoldAllowsProgress(t *testing.T) {
	client, update := collapseTestClient(50 * time.Millisecond)

	first := collapseTestPacket(1000, 5000, 100, false, false)
	AssertEqual(t, collapseTestCanSend(client, update, first), true)
	update.updateSequence(first)

	// new data later in sequence space
	next := collapseTestPacket(1100, 5000, 100, false, false)
	AssertEqual(t, collapseTestCanSend(client, update, next), true)

	// a pure ack that advances the ack number
	ack := collapseTestPacket(1100, 6000, 0, false, false)
	AssertEqual(t, collapseTestCanSend(client, update, ack), true)

	// A previously unseen SYN generation and RST pass.
	AssertEqual(t, collapseTestCanSend(client, update, collapseTestPacket(1000, 5000, 100, true, false)), true)
	AssertEqual(t, collapseTestCanSend(client, update, collapseTestPacket(1000, 5000, 100, false, true)), true)
}

func TestTcpCollapseAllowsReceiveWindowCloseAndReopen(t *testing.T) {
	client, update := collapseTestClient(time.Hour)
	selected := &multiClientChannel{settings: client.settings}
	canSend := func(packet *parsedPacket) bool {
		return client.canSendPacketGroup(&parsedPacketGroup{
			packets: []parsedPacket{*packet},
			ipPath:  packet.ipPath,
		}, update, selected)
	}

	open := collapseTestPacket(1000, 5000, 0, false, false)
	open.ipPath.Ack = true
	if !canSend(open) {
		t.Fatal("initial open-window ACK was not admitted")
	}
	update.updateSequence(open)
	if update.tcpWindowSize != open.ipPath.TcpWindowSize || update.sequenceAdmissionWindow != open.ipPath.TcpWindowSize {
		t.Fatal("initial open-window ACK did not record its window")
	}

	closed := collapseTestPacket(1000, 5000, 0, false, false)
	closed.ipPath.Ack = true
	closed.ipPath.TcpWindowSize = 0
	if !canSend(closed) {
		t.Fatal("zero-window update was collapsed as a duplicate ACK")
	}
	update.updateSequence(closed)
	if update.tcpWindowSize != 0 || update.sequenceAdmissionWindow != 0 {
		t.Fatal("zero-window ACK did not record its closed window")
	}

	reopened := collapseTestPacket(1000, 5000, 0, false, false)
	reopened.ipPath.Ack = true
	if !canSend(reopened) {
		t.Fatal("receive-window reopen was collapsed as a duplicate ACK")
	}
	update.updateSequence(reopened)
	if update.tcpWindowSize != reopened.ipPath.TcpWindowSize || update.sequenceAdmissionWindow != reopened.ipPath.TcpWindowSize {
		t.Fatal("reopened-window ACK did not record its window")
	}
	if !canSend(reopened) {
		t.Fatal("repeated reopened-window ACK was collapsed")
	}
}

func TestTcpCollapseAccountsForFinSequenceSpace(t *testing.T) {
	client, update := collapseTestClient(time.Hour)

	data := collapseTestPacket(1000, 5000, 100, false, false)
	if !collapseTestCanSend(client, update, data) {
		t.Fatal("initial data was not admitted")
	}
	update.updateSequence(data)

	fin := collapseTestPacket(1100, 5000, 0, false, false)
	fin.ipPath.Fin = true
	if !collapseTestCanSend(client, update, fin) {
		t.Fatal("FIN at the data edge was collapsed as a retransmission")
	}
	update.updateSequence(fin)
	if got := update.sequenceNumber; got != 1101 {
		t.Fatalf("sequence after FIN = %d, want 1101", got)
	}
	if collapseTestCanSend(client, update, fin) {
		t.Fatal("duplicate FIN bypassed collapse prevention")
	}
}

// with collapse prevention off entirely, the hold is irrelevant and everything
// passes as before
func TestTcpCollapseHoldIgnoredWhenPreventionOff(t *testing.T) {
	client := &RemoteUserNatMultiClient{
		settings: &MultiClientSettings{
			TcpCollapsePrevention: false,
			TcpCollapseMaxHold:    50 * time.Millisecond,
		},
	}
	update := newMultiClientChannelUpdate(context.Background(), collapseTestPacket(0, 0, 0, false, false).ipPath)

	first := collapseTestPacket(1000, 5000, 100, false, false)
	AssertEqual(t, collapseTestCanSend(client, update, first), true)
	update.updateSequence(first)

	AssertEqual(t, collapseTestCanSend(client, update, collapseTestPacket(1000, 5000, 100, false, false)), true)
}

// udp is unaffected by the tcp collapse path
func TestTcpCollapseHoldUdpUnaffected(t *testing.T) {
	client, update := collapseTestClient(50 * time.Millisecond)

	udp := collapseTestPacket(1000, 5000, 100, false, false)
	udp.ipPath.Protocol = IpProtocolUdp
	AssertEqual(t, collapseTestCanSend(client, update, udp), true)
	AssertEqual(t, collapseTestCanSend(client, update, udp), true)
}

// Direct and platform clients both retain Transfer recovery for TCP, so both
// apply the same bounded collapse policy. An unbound flow remains conservative
// and retains that policy too.
func TestTcpCollapseIncludesDirectSelectedClient(t *testing.T) {
	client, update := collapseTestClient(time.Hour)
	first := collapseTestPacket(1000, 5000, 100, false, false)
	acknowledgedClient := &multiClientChannel{
		settings:           client.settings,
		performanceProfile: &PerformanceProfile{},
	}
	directClient := &multiClientChannel{
		settings: client.settings,
		performanceProfile: &PerformanceProfile{
			AllowDirect: true,
		},
	}

	if !client.canSendPacket(first, update, acknowledgedClient) {
		t.Fatal("initial acknowledged packet was not admitted")
	}
	update.updateSequence(first)
	retransmit := collapseTestPacket(1000, 5000, 100, false, false)

	if client.canSendPacket(retransmit, update, acknowledgedClient) {
		t.Fatal("acknowledged Transfer retransmit bypassed collapse prevention")
	}
	if client.canSendPacket(retransmit, update, directClient) {
		t.Fatal("direct acknowledged Transfer retransmit bypassed collapse prevention")
	}
	if client.canSendPacket(retransmit, update, directClient) {
		t.Fatal("second direct acknowledged Transfer retransmit bypassed collapse prevention")
	}
	if client.canSendPacket(retransmit, update, nil) {
		t.Fatal("unbound flow changed the established collapse policy")
	}
}

func TestDefaultMultiClientSettingsSetsTcpCollapseMaxHold(t *testing.T) {
	maxHold := DefaultMultiClientSettings().TcpCollapseMaxHold
	AssertEqual(t, maxHold, time.Duration(0))
}
