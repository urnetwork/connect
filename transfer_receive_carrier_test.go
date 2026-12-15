// Local receive observations follow the delivered owner through callbacks.
package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// Missing, contradictory and forwarded evidence must remain inconclusive.
func TestReceiveCarrierRequiresMatchingLane(t *testing.T) {
	if (Peer{}).ReceiveCarrier() != ReceiveCarrierUnknown ||
		(Peer{TransportType: TransportTypeH1}).ReceiveCarrier() != ReceiveCarrierUnknown {
		t.Fatal("a callback without provenance reported a carrier")
	}
	clientId, sourceId := NewId(), NewId()
	owner := newPlatformReceiveOwner(clientId, t.Context().Done(), nil, true)
	h1 := transferReceiveDisposition{transportType: TransportTypeH1, platformReceive: owner.provenance(platformReceiveH1)}
	if h1.observedCarrier(NewId(), sourceId, false) != ReceiveCarrierUnknown {
		t.Fatal("a different client inherited the observation")
	}
	h1.platformReceive = owner.provenance(platformReceiveH3Stream)
	if h1.observedCarrier(clientId, sourceId, false) != ReceiveCarrierUnknown {
		t.Fatal("an H1 label inherited an H3 observation")
	}
	adjacent := transferReceiveDisposition{transportType: TransportTypeP2p, peerId: sourceId, boundSourceId: sourceId}
	if adjacent.observedCarrier(clientId, sourceId, true) != ReceiveCarrierUnknown ||
		adjacent.observedCarrier(clientId, NewId(), false) != ReceiveCarrierUnknown {
		t.Fatal("forwarding or a different source was reported as direct")
	}
}

// Real Pack admission, including both rebuilds and the raw and typed listeners.
// The fixture supplies the private lane receipt normally issued after login.
func TestReceiveCarrierPlatformAndCustomRoutes(t *testing.T) {
	// Start the process-wide pool statistics worker outside the test clock.
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		f := newWindowRoundFixture(t, nil, nil)
		receipts := newSubprotocolSourceReceipts()
		receipts.register(t, f.receiver, subprotocolSourceTestId)
		f.frameFactory = func(int) *protocol.Frame {
			return subprotocolTestFrame(subprotocolSourceTestId, []byte("sample"))
		}
		owner := newPlatformReceiveOwner(f.receiver.ClientId(), f.ctx.Done(), nil, true)
		unverified := newPlatformReceiveOwner(f.receiver.ClientId(), f.ctx.Done(), nil, false)
		for index, test := range []struct {
			label      TransportType
			properties TransferCarrierProperties
			want       ReceiveCarrier
		}{
			{label: TransportTypeH1, properties: TransferCarrierProperties{platformReceive: owner.provenance(platformReceiveH1)}, want: ReceiveCarrierRelay},
			{label: TransportTypeH1, properties: TransferCarrierProperties{platformReceive: unverified.provenance(platformReceiveH1)}, want: ReceiveCarrierUnknown},
			{label: TransportTypeP2p, properties: TransferCarrierProperties{}.WithAuthenticatedSource(f.sender.ClientId()), want: ReceiveCarrierUnknown},
			{label: TransportTypeH3, properties: TransferCarrierProperties{platformReceive: owner.provenance(platformReceiveH3Stream)}, want: ReceiveCarrierRelay},
			{label: TransportTypeH3Dns, properties: TransferCarrierProperties{platformReceive: owner.provenance(platformReceiveH3Datagram)}, want: ReceiveCarrierRelay},
			{label: TransportTypeH3DnsPump, properties: TransferCarrierProperties{platformReceive: owner.provenance(platformReceiveH3Stream)}, want: ReceiveCarrierRelay},
		} {
			route := make(Route, 1)
			gateway := NewReceiveGatewayTransportWithType(test.label)
			f.receiver.RouteManager().UpdateTransportWithProperties(gateway, []Route{route}, test.properties)
			f.forward(f.write(6), route)
			f.acknowledge()
			frame := f.frameFactory(6)
			accepted, err := f.sender.SendWithTimeoutDetailed(frame, f.receiver.ClientId(), func(error) {}, time.Second, NoAck())
			if !accepted {
				MessagePoolReturn(frame.MessageBytes)
				t.Fatalf("NoAck admission failed with %v", err)
			}
			wire := f.take(f.senderOut)
			if wire.pack == nil || !wire.pack.Nack {
				t.Fatal("expected a NoAck Pack")
			}
			f.forward(wire, route)
			f.receiver.RouteManager().RemoveTransport(gateway)
			for _, listener := range []string{"typed", "raw"} {
				got := receipts.get(listener)
				if len(got) != 2*(index+1) {
					t.Fatalf("route %d %s received %d callbacks", index, listener, len(got))
				}
				for _, delivery := range got[2*index:] {
					if delivery.peer.TransportType != test.label || delivery.peer.ReceiveCarrier() != test.want {
						t.Fatalf("route %d %s got label %s observation %d", index, listener, delivery.peer.TransportType, delivery.peer.ReceiveCarrier())
					}
				}
			}
		}
		owner.retire()
		if receipts.get("raw")[0].peer.ReceiveCarrier() != ReceiveCarrierRelay {
			t.Fatal("retirement changed the retained observation")
		}
	})
}

// The production P2P route publisher attaches the adjacent peer to both lanes.
func TestReceiveCarrierNativePeer(t *testing.T) {
	peerId := NewId()
	fixture := newP2pSourceFixture(t, peerId, nil)
	fixture.client.ContractManager().AddNoContractPeer(peerId)
	sequence := newSourceRuleSequence(peerId)
	for _, write := range []func(*sourceRuleSequence, ...*protocol.Frame){fixture.writeReliable, fixture.writeFast} {
		write(sequence, sourceRuleSimpleFrame("adjacent"))
		delivery := fixture.requireDelivery("adjacent")
		if delivery.source.SourceId != peerId || delivery.peer.ReceiveCarrier() != ReceiveCarrierDirect {
			t.Fatal("native delivery lost the adjacent peer observation")
		}
	}
}

// Unchanged callback boundaries are essential to the existing ACK schedule.
// Only receipt dispatch has a separate callback for each item.
func TestReceiveCarrierBatchAndItemCallbacks(t *testing.T) {
	q, _ := testReceiveDeliveryLedger(t, 4)
	sequence := q.sequence
	sequence.client = &Client{}
	sequence.log = NewNoopLogger()
	sequence.peerAudit = &SequencePeerAudit{}
	sequence.receiveBufferSettings = DefaultReceiveBufferSettings()
	type delivery struct {
		count   int
		carrier ReceiveCarrier
	}
	var got []delivery
	appendItem := func(number uint64, carrier ReceiveCarrier, ack bool) {
		item := testReceiveDeliveryItem(number)
		item.ack = ack
		item.transportType = TransportTypeH1
		item.receiveCarrier = carrier
		item.receiveCallback = func(_ TransferPath, frames []*protocol.Frame, peer Peer) {
			got = append(got, delivery{count: len(frames), carrier: peer.ReceiveCarrier()})
		}
		sequence.receiveHead(item)
	}
	appendItem(0, ReceiveCarrierRelay, false)
	sequence.receiveHead(&receiveItem{transportType: TransportTypeH1})
	sequence.flushDeliver()
	for _, receipts := range []bool{false, true} {
		if receipts {
			sequence.deliveryQueue = q
		}
		appendItem(0, ReceiveCarrierRelay, true)
		appendItem(1, ReceiveCarrierUnknown, false)
		appendItem(2, ReceiveCarrierRelay, false)
		sequence.flushDeliver()
	}
	want := []delivery{
		{count: 1, carrier: ReceiveCarrierRelay},
		{count: 3, carrier: ReceiveCarrierUnknown},
		{count: 1, carrier: ReceiveCarrierRelay},
		{count: 1, carrier: ReceiveCarrierUnknown},
		{count: 1, carrier: ReceiveCarrierRelay},
	}
	if !slices.Equal(got, want) || q.pending() || q.bytes != 0 {
		t.Fatalf("got callbacks %v, want %v, retained bytes %d", got, want, q.bytes)
	}
}
