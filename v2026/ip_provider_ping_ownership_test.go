package connect

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// TestRemoteUserNatProviderPingOwnsAsyncEcho pins the callback-lifetime
// boundary at the provider ping echo. Receive frames are pooled and borrowed;
// an asynchronous send must own a distinct Frame and retain the message bytes.
//
// The production failure charged the empty IpPing's one-byte contract minimum,
// then the receive-frame pool reused that same Frame for a 49/88-byte message
// before serialization. Its later ACK panicked sequence accounting and stalled
// every packet behind that send sequence.
func TestRemoteUserNatProviderPingOwnsAsyncEcho(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	settings := DefaultClientSettings()
	settings.ControlPingTimeout = 0
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	defer client.Cancel()

	peerId := NewId()
	transferKey := TransferKey{
		EncryptionRole: protocol.SequenceRole_SequenceRoleServer,
	}
	id := sendSequenceId{
		Destination:       peerId,
		CompanionContract: true,
		EncryptionRole:    sequenceTlsRoleServer,
	}
	providerSettings := DefaultRemoteUserNatProviderSettings()
	provider := &RemoteUserNatProvider{
		ctx:                      ctx,
		client:                   client,
		settings:                 providerSettings,
		sourceProvideMode:        map[Id]protocol.ProvideMode{},
		sourceP2pPriorityRefresh: map[Id]time.Time{},
	}

	// Install a deliberately paused sequence. This makes the asynchronous
	// ownership boundary deterministic: ClientReceive can enqueue the echo,
	// but no sequence goroutine serializes it before we recycle the input.
	sequence := installProviderReturnTestSequence(t, provider, client, id)

	want := []byte{0x70, 0x69, 0x6e, 0x67}
	inboundBytes := MessagePoolCopy(want)
	inbound := &protocol.Frame{
		MessageType:  protocol.MessageType_IpIpPing,
		MessageBytes: inboundBytes,
		Raw:          true,
	}

	provider.ClientReceive(
		SourceId(peerId),
		[]*protocol.Frame{inbound},
		Peer{
			ProvideMode: protocol.ProvideMode_Public,
			TransferKey: transferKey,
		},
	)

	var queued *SendPack
	select {
	case queued = <-sequence.packs:
	default:
		t.Fatal("provider did not enqueue ping echo")
	}
	if queued.Frame == inbound {
		t.Fatal("ping echo retained the borrowed receive Frame")
	}
	if queued.Destination != peerId {
		t.Fatalf("ping echo destination = %s, want %s", queued.Destination, peerId)
	}

	// Simulate the receive owner returning and resetting its decoded Frame as
	// soon as the callback completes.
	MessagePoolReturn(inbound.MessageBytes)
	inbound.MessageType = protocol.MessageType_IpIpPacketFromProvider
	inbound.MessageBytes = []byte("reused receive frame")
	inbound.Raw = false

	if queued.Frame.MessageType != protocol.MessageType_IpIpPing {
		t.Fatalf("queued echo changed after input reuse: %v", queued.Frame.MessageType)
	}
	if !queued.Frame.Raw {
		t.Fatal("queued echo lost raw encoding after input reuse")
	}
	if string(queued.Frame.MessageBytes) != string(want) {
		t.Fatalf("queued echo bytes changed after input reuse: got %q want %q", queued.Frame.MessageBytes, want)
	}
	MessagePoolReturn(queued.Frame.MessageBytes)
}

// The same protobuf value must survive the compact codec. It is an unknown
// field on the stock schema, so both sides of the comparator compile.
func TestReceiptOnlyPingPreservesWireEncoding(t *testing.T) {
	want := []byte{0x08, 0x01}
	var marked protocol.IpPing
	if err := ProtoUnmarshal(want, &marked); err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{1, 2} {
		ordinary := RequireToFrame(&protocol.IpPing{}, version)
		markedFrame := RequireToFrame(&marked, version)
		if ordinary.MessageType != protocol.MessageType_IpIpPing || ordinary.Raw != (version >= 2) || len(ordinary.MessageBytes) != 0 {
			t.Errorf("v%d changed the ordinary empty ping", version)
		}
		if markedFrame.MessageType != protocol.MessageType_IpIpPing || markedFrame.Raw || !bytes.Equal(markedFrame.MessageBytes, want) {
			t.Errorf("v%d omitted the protobuf receipt-only marker: raw=%t payload=%x", version, markedFrame.Raw, markedFrame.MessageBytes)
		}
		MessagePoolReturn(ordinary.MessageBytes)
		MessagePoolReturn(markedFrame.MessageBytes)
	}
}

// The marked ping suppresses its echo while preserving independent provider
// diagnostics on the ordinary public return sequence.
func TestProviderReceiptOnlyPingSuppressesEcho(t *testing.T) {
	assertMessagePoolOwnership(t)
	provider, sequence, source, key := ipProtocolProviderOffer(t, 2, true)
	message := MessagePoolCopy([]byte{0x08, 0x01})
	provider.ClientReceive(source, []*protocol.Frame{{
		MessageType: protocol.MessageType_IpIpPing, MessageBytes: message,
	}}, Peer{ProvideMode: protocol.ProvideMode_Public, TransferKey: key})
	MessagePoolReturn(message)
	var echoes, diagnostics int
	for len(sequence.packs) != 0 {
		pack := ipProtocolTakeOffer(t, sequence, true)
		switch pack.Frame.MessageType {
		case protocol.MessageType_IpIpPing:
			echoes++
		case protocol.MessageType_IpIpProviderDiagnostics:
			diagnostics++
		default:
			t.Errorf("unexpected provider return %v", pack.Frame.MessageType)
		}
		pack.returnFrames()
		pack.releaseRaw()
	}
	if echoes != 0 || diagnostics != 1 {
		t.Fatalf("EVALUATION_PING_UNNEEDED_ECHO: ping=%d diagnostics=%d, want 0 and 1", echoes, diagnostics)
	}
}

// Old raw payloads are opaque even when their bytes happen to encode the new
// flag. Unmarked, unknown and malformed protobuf pings retain the original echo.
func TestProviderOrdinaryPingPreservesEchoBytes(t *testing.T) {
	assertMessagePoolOwnership(t)
	provider, sequence, source, key := ipProtocolProviderOffer(t, 2, true)
	for _, c := range []struct {
		name    string
		raw     bool
		payload []byte
	}{
		{name: "legacy empty"},
		{name: "compact empty", raw: true},
		{name: "compact marker lookalike", raw: true, payload: []byte{0x08, 0x01}},
		{name: "disabled flag", payload: []byte{0x08, 0x00}},
		{name: "unknown field", payload: []byte{0x10, 0x01}},
		{name: "malformed protobuf", payload: []byte{0x08}},
	} {
		input := &protocol.Frame{MessageType: protocol.MessageType_IpIpPing, MessageBytes: MessagePoolCopy(c.payload), Raw: c.raw}
		provider.ClientReceive(source, []*protocol.Frame{input}, Peer{ProvideMode: protocol.ProvideMode_Public, TransferKey: key})
		MessagePoolReturn(input.MessageBytes)
		pack := ipProtocolTakeOffer(t, sequence, true)
		if pack.Frame == input || pack.Frame.MessageType != protocol.MessageType_IpIpPing ||
			pack.Frame.Raw != c.raw || !bytes.Equal(pack.Frame.MessageBytes, c.payload) ||
			pack.Destination != source.SourceId || !pack.CompanionContract || !pack.Ack {
			t.Errorf("%s changed the owned public return echo", c.name)
		}
		pack.returnFrames()
		pack.releaseRaw()
		for len(sequence.packs) != 0 {
			other := ipProtocolTakeOffer(t, sequence, true)
			if other.Frame.MessageType != protocol.MessageType_IpIpProviderDiagnostics {
				t.Errorf("%s produced an extra %v", c.name, other.Frame.MessageType)
			}
			other.returnFrames()
			other.releaseRaw()
		}
	}
}

// The provider receives the marked Pack under the real signed opening. The
// original sender can complete only after the receiver's own cumulative ACK.
func TestReceiptOnlyPingRequiresSignedTransferAck(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		fixture, _ := newHeldHeadContractFixture(t, nil)
		local := NewLocalUserNatWithDefaults(fixture.ctx, "signed-ping")
		t.Cleanup(local.Close)
		provider, err := TryNewRemoteUserNatProvider(fixture.receiver, local, DefaultRemoteUserNatProviderSettings())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(provider.Close)
		// The provider's echo and its diagnostics are sent without waiting, and
		// the fixture's send buffers hold nothing, so either left only when its
		// new sequence was already waiting for it. With room for one, an echo
		// always leaves, and the count below sees it.
		fixture.receiver.settings.SendBufferSettings.SequenceBufferSize = 1
		// The provider's identity is already published to this source, so the
		// ping publishes no diagnostics, which the count would take for an echo.
		identity := provider.providerDiagnosticsMessage(fixture.sender.ClientId())
		if identity == nil {
			t.Fatal("the provider has no identity to publish to a new source")
		}
		provider.markProviderDiagnosticsPublished(fixture.sender.ClientId(), identity.Sequence)

		marker := []byte{0x08, 0x01}
		received := 0
		fixture.receiver.AddReceiveCallback(func(source TransferPath, frames []*protocol.Frame, peer Peer) {
			for _, frame := range frames {
				if source.SourceId == fixture.sender.ClientId() && peer.ProvideMode == protocol.ProvideMode_Network &&
					frame.MessageType == protocol.MessageType_IpIpPing && !frame.Raw && bytes.Equal(frame.MessageBytes, marker) {
					received++
				}
			}
		})
		fixture.frameFactory = func(int) *protocol.Frame {
			return &protocol.Frame{MessageType: protocol.MessageType_IpIpPing, MessageBytes: MessagePoolCopy(marker)}
		}
		if ok, err := fixture.send(len(marker)); !ok || err != nil {
			t.Fatalf("signed ping admission: ok=%t err=%v", ok, err)
		}
		var ping *protocol.Pack
		for range cap(fixture.senderOut) {
			wire := fixture.take(fixture.senderOut)
			if wire.pack == nil {
				t.Fatal("sender did not publish an opening or an application Pack")
			}
			for _, frame := range wire.pack.Frames {
				if frame.MessageType == protocol.MessageType_IpIpPing {
					ping = wire.pack
				}
			}
			fixture.forward(wire, fixture.receiverIn)
			if ping != nil {
				break
			}
			fixture.acknowledge()
		}
		if ping == nil || received != 1 || fixture.ackedCount != 0 {
			t.Fatalf("before the peer receipt: ping=%t received=%d completions=%d", ping != nil, received, fixture.ackedCount)
		}
		contract := fixture.receiveSequence().receiveContract
		if contract == nil || contract.contractId == (Id{}) {
			t.Fatal("provider processed the ping without a verified signed contract")
		}
		var receipt *windowRoundFrame
		returnPacks := 0
		for len(fixture.receiverOut) != 0 {
			wire := fixture.take(fixture.receiverOut)
			if wire.pack != nil {
				returnPacks++
			}
			ack := wire.ack
			if ack != nil && !ack.Selective && len(ack.MissingContractId) == 0 &&
				bytes.Equal(ack.MessageId, ping.MessageId) && bytes.Equal(ack.SequenceId, ping.SequenceId) {
				if receipt != nil {
					t.Fatal("multiple cumulative receipts for the same ping")
				}
				receipt = wire
			}
		}
		if receipt == nil {
			t.Fatal("provider did not emit the matched cumulative receipt")
		}
		fixture.forward(receipt, fixture.senderIn)
		if fixture.ackedCount != 1 || received != 1 {
			t.Fatalf("after returning the peer receipt: completions=%d delivered=%d", fixture.ackedCount, received)
		}
		if returnPacks != 0 {
			t.Fatalf("signed receipt-only delivery also emitted %d reverse application or opening Packs", returnPacks)
		}
	})
}
