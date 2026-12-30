package connect

import (
	"bytes"
	"context"
	"math"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

func TestNativeConnectedRaceWireKeepsBothEncodingsWithinExistingCredit(t *testing.T) {
	path := TransferPath{SourceId: NewId(), DestinationId: NewId(), StreamId: NewId()}
	opening := sendPackFrame{path: path, messageId: NewId(), sequenceId: NewId(), sequenceNumber: math.MaxUint64,
		head: true, tagSendTime: math.MaxUint64, connectRace: true}
	expectedPack := buildEquivalentTransferFrame(&opening)
	expectedPack.Pack.ConnectRace = true
	wire := marshalSendPackTransferFrame(&opening)
	defer MessagePoolReturn(wire)
	want, err := proto.Marshal(expectedPack)
	if err != nil || !bytes.Equal(want, wire) {
		t.Fatalf("solicited Pack disagrees with protobuf: err=%v", err)
	}
	body, err := proto.Marshal(expectedPack.Pack)
	if err != nil {
		t.Fatal(err)
	}
	decodedPack, ok := decodePack(body)
	if !ok || !decodedPack.ConnectRace {
		t.Fatal("ordinary Pack decoder lost solicited native opening")
	}
	ownedPack, ok := decodePackOwned(body)
	if !ok || !ownedPack.pack.ConnectRace {
		t.Fatal("owned Pack decoder lost solicited native opening")
	}
	ownedPack.release()

	ack := sendAckFrame{path: path, messageId: NewId(), sequenceId: NewId(),
		tagSet: true, tagSendTime: math.MaxUint64, logicalLaneVersion: math.MaxUint32,
		compactContractRecovery: true, contractAhead: true, receiveWindowSet: true, receiveWindowByteCount: math.MaxUint64,
		ackCompressTimeoutSet: true, ackCompressTimeoutMicros: math.MaxUint32,
		receiverAckDelaySet: true, receiverAckDelayMicros: math.MaxUint32, connectedRaceReset: math.MaxUint32,
		streamForwardingAcceptance: make([]byte, streamForwardingAnswerByteCount),
		evictedSequenceNumbers:     []uint64{math.MaxUint64, math.MaxUint64 - 1, math.MaxUint64 - 2}}
	expected := buildEquivalentAckFrame(&ack)
	expected.Ack.ConnectedRaceReset = math.MaxUint32
	actual := marshalSendAckTransferFrame(&ack)
	defer MessagePoolReturn(actual)
	want, err = proto.Marshal(expected)
	if err != nil || !bytes.Equal(want, actual) {
		t.Fatalf("connected-reset Ack disagrees with protobuf: err=%v", err)
	}
	ackBody, err := proto.Marshal(expected.Ack)
	if err != nil {
		t.Fatal(err)
	}
	direct, ok := decodeAck(ackBody)
	var owned decodedTransferFrame
	if !ok || direct.ConnectedRaceReset != math.MaxUint32 || !decodeAckOwned(ackBody, &owned) || owned.ack.ConnectedRaceReset != math.MaxUint32 {
		t.Fatal("a decoder lost the connected-reset outcome")
	}
	legacy, err := proto.Marshal(&protocol.TransferFrame{TransferPath: path.ToProtobuf(), Frame: &protocol.Frame{
		MessageType: protocol.MessageType_TransferAck, MessageBytes: ackBody}})
	if err != nil {
		t.Fatal(err)
	}
	cipher := newFrameCodecTestSequenceCipher(t)
	for _, raw := range [][]byte{actual, legacy} {
		sealed, err := cipher.SealOuterFrame(path, raw, protocol.SequenceRole_SequenceRoleServer, true)
		if err != nil {
			t.Fatal(err)
		}
		size := len(sealed)
		MessagePoolReturn(sealed)
		limit := ackResponseEntryMaxByteCount + 10*len(ack.evictedSequenceNumbers)
		if max(size, len(raw)) > limit || !nativeConnectedRaceAckFits(path, len(raw), len(ack.evictedSequenceNumbers)) {
			t.Fatalf("forwarding and eviction coexistence exceeded existing responder credit: plain=%d sealed=%d max=%d", len(raw), size, limit)
		}
		// Increasing only the inner bytes crosses the same bound on both
		// encodings, even at a protobuf length-prefix size transition.
		at := len(raw)
		for nativeConnectedRaceAckFits(path, at, len(ack.evictedSequenceNumbers)) {
			at++
		}
		for _, proposed := range []int{at - 1, at} {
			b, err := cipher.SealOuterFrame(path, make([]byte, proposed), protocol.SequenceRole_SequenceRoleServer, true)
			if err != nil {
				t.Fatal(err)
			}
			fits := len(b) <= limit
			MessagePoolReturn(b)
			if fits != nativeConnectedRaceAckFits(path, proposed, len(ack.evictedSequenceNumbers)) || fits != (proposed < at) {
				t.Fatal("optional outcome did not respect the exact encrypted response boundary")
			}
		}
	}
}

func TestNativeConnectedRaceCompressedAckPreservesOnlyRepresentableOriginal(t *testing.T) {
	previous := sequenceAck{sequenceNumber: 10, connectedRaceReset: 3}
	window := newSequenceAckWindow()
	window.Update(previous)
	window.Update(sequenceAck{sequenceNumber: 14})
	if got := window.Snapshot(false).headAck.connectedRaceReset; got != 4<<16|3 {
		t.Fatalf("cumulative head lost its opening and reset: %x", got)
	}
	window.Update(sequenceAck{sequenceNumber: 15, connectedRaceReset: 2})
	if got := window.Snapshot(false).headAck.connectedRaceReset; got != 2 {
		t.Fatalf("older optional evidence displaced the new owner: %x", got)
	}
	var scratch [1]sequenceAck
	taken, _ := window.takeResponse(scratch[:0], 1)
	if len(taken) != 1 || taken[0].connectedRaceReset != 2 {
		t.Fatal("the existing response did not own its optional receipt")
	}
	window.Update(sequenceAck{sequenceNumber: 16})
	if got := window.Snapshot(false).headAck.connectedRaceReset; got != 0 {
		t.Fatalf("an ordinary later response repeated an already emitted outcome: %x", got)
	}
	window.Restore(taken)
	if got := window.Snapshot(false).headAck.connectedRaceReset; got != 1<<16|2 {
		t.Fatalf("local write refusal dropped the restored optional outcome: %x", got)
	}
	for _, ack := range []sequenceAck{{sequenceNumber: 9}, {sequenceNumber: 10 + math.MaxUint16 + 1}, {sequenceNumber: 11, selective: true}} {
		ack.inheritConnectedRaceReset(previous)
		if ack.connectedRaceReset != 0 {
			t.Fatalf("unqualified head acquired an original: %x", ack.connectedRaceReset)
		}
	}
}

func TestNativeConnectedRaceSenderRequiresBothExactRetainedOrdinals(t *testing.T) {
	source := &SendSequence{ctx: t.Context()}
	channel := &multiClientChannel{}
	offer := &connectSynOffer{}
	offer.materialized.Store(true)
	group := &parsedPacketGroup{completionClient: channel, nativeRaceReset: &nativeRaceOpening{
		source: source.ctx.Done(), ordinal: 3, resetOrdinal: 8, offer: offer,
	}}
	item := &sendItem{transferItem: transferItem{sequenceNumber: 8}}
	item.acks.add(sendAckRecord{target: group})
	const valid = 4<<16 | 5
	for _, ack := range []sequenceAck{
		{sequenceNumber: 12, connectedRaceReset: 4<<16 | 4},
		{sequenceNumber: 12, connectedRaceReset: 3<<16 | 5},
		{sequenceNumber: 12, connectedRaceReset: 4 << 16},
		{sequenceNumber: 12, connectedRaceReset: valid, selective: true},
		{sequenceNumber: 12, connectedRaceReset: valid, contractMissing: true},
		{sequenceNumber: 12, connectedRaceReset: valid, immediateSequenceNumberSet: true},
	} {
		source.applyConnectedRaceReset(item, ack, 12)
		if offer.orderedAnswer.Load() {
			t.Fatal("wrong source ordinals or noncumulative ACK retired an opening")
		}
	}
	group.nativeRaceReset.source = make(chan struct{})
	ack := sequenceAck{sequenceNumber: 12, connectedRaceReset: valid}
	source.applyConnectedRaceReset(item, ack, 12)
	if offer.orderedAnswer.Load() {
		t.Fatal("another source generation retired an opening")
	}
	group.nativeRaceReset.source = source.ctx.Done()
	source.applyConnectedRaceReset(item, ack, 12)
	if !offer.orderedAnswer.Load() || !channel.connectSynAnswersPending.Load() {
		t.Fatal("exact cumulative original and reset failed to settle their offer")
	}
}

// Two different connected losing TCP generations on the same Transfer
// sequence prove that resets 5 and 6 canceled openings 4 and 3 respectively.
// Both are an ordered prefix's final delivery, not two separate ACK writes.
// The cited ordinals match the two distinct live NAT reset results from the
// retained native Fast failure. Only the optional reset outcome is injected:
// real receive-owner compaction, ACK publication/drain, source validation,
// retained send disposal and connect-health adjudication handle it below.
func TestNativeConnectedRaceCumulativePrefixRetiresBothExactOpenings(t *testing.T) {
	for _, mode := range []string{"ack-head-advance", "adjacent-secured-receipts"} {
		t.Run(mode, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newTimeoutProgressFreshnessFixture(t, 7)
			source := f.sequence
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			source.ctx = ctx
			settings := DefaultMultiClientSettings()
			channel := evidenceTestChannel(ctx, settings)
			start := time.Unix(1000, 0)
			makeOffer := func(at time.Time) *connectSynOffer {
				channel.packetTransferNowForTest = func() time.Time { return at }
				channel.stateLock.Lock()
				offer := channel.newConnectSynOfferWithLock(0)
				channel.stateLock.Unlock()
				offer.orderedReturnEligible = true
				offer.materialized.Store(true)
				channel.resolveConnectSynAdmission(offer, true)
				channel.finishConnectSynOffer(offer, true)
				return offer
			}
			earlierAt, laterAt, silentAt := start, start.Add(time.Second), start.Add(2*time.Second)
			earlier, later, silent := makeOffer(earlierAt), makeOffer(laterAt), makeOffer(silentAt)
			bindReset := func(original, reset uint64, offer *connectSynOffer) {
				item := f.items[reset]
				if item.sequenceNumber != reset || item.acks.count != 1 || item.acks.records[0].callback == nil {
					t.Fatal("fixture lost the exact source item or its terminal callback")
				}
				record := &item.acks.records[0]
				record.target = &parsedPacketGroup{completionClient: channel, nativeRaceReset: &nativeRaceOpening{
					source: source.ctx.Done(), ordinal: original, resetOrdinal: reset, offer: offer,
				}}
				// An exact target replaces the ordinary callback in invoke.
				// Keep the retained fixture's genuine terminal counter on
				// the same dispatch's independent lifecycle observer.
				callback := record.callback
				record.callback = nil
				record.lifecycle.observer = func(observation SendPackLifecycleObservation) {
					if observation.Phase == SendPackLifecyclePhaseTerminal {
						callback(observation.Err)
					}
				}
			}
			bindReset(4, 5, later)
			bindReset(3, 6, earlier)
			reset5 := sequenceAck{sequenceNumber: 5, messageId: f.items[5].messageId, connectedRaceReset: 1, transportType: TransportTypeH1}
			reset6 := sequenceAck{sequenceNumber: 6, messageId: f.items[6].messageId, connectedRaceReset: 3, transportType: TransportTypeH1}

			var window *sequenceAckWindow
			switch mode {
			case "ack-head-advance":
				window = newSequenceAckWindow()
				window.UpdateDeliveredPrefix(func() {
					window.updateDeliveredWithLock(reset5, 64)
					window.updateDeliveredWithLock(reset6, 64)
				})
			case "adjacent-secured-receipts":
				q, _ := testReceiveDeliveryLedger(t, 4)
				window = q.sequence.ackWindow
				admitHeld := func(item *receiveItem) (*receiveDeliveryReceipt, *receiveDeliveryClaim) {
					t.Helper()
					r, ok := q.append(item, true)
					if !ok {
						item.messagePoolReturn()
						t.Fatal("fixture could not admit an original")
					}
					claim := r.hold()
					r.seal()
					return r, claim
				}
				_, gapClaim := admitHeld(testReceiveDeliveryItem(4))
				t.Cleanup(func() { gapClaim.complete(false) })
				control := func(ack sequenceAck) (*receiveDeliveryReceipt, *receiveDeliveryClaim) {
					item := testReceiveDeliveryTcpControl(ack.sequenceNumber)
					item.messageId, item.transportType, item.messageByteCount = ack.messageId, ack.transportType, 64
					r, claim := admitHeld(item)
					q.mutex.Lock()
					r.ack.connectedRaceReset = ack.connectedRaceReset
					q.mutex.Unlock()
					return r, claim
				}
				_, claim5 := control(reset5)
				t.Cleanup(func() { claim5.complete(false) })
				_, claim6 := control(reset6)
				t.Cleanup(func() { claim6.complete(false) })
				claim6.complete(true)
				claim5.complete(true)
				if present, _ := reliableIngressCumulativeHead(q.sequence); present || len(q.items) != 2 ||
					q.items[1].firstSequenceNumber != 5 || q.items[1].ack.sequenceNumber != 6 {
					t.Fatal("two secured adjacent resets did not compact behind the still-owned gap")
				}
				gapClaim.complete(true)
				if len(q.items) != 0 || q.bytes != 0 || q.controlCount != 0 || q.controlBytes != 0 {
					t.Fatal("secured reset prefix leaked receive ownership")
				}
			}
			var buffer [ackResponseMaxCount]sequenceAck
			acks, _ := window.takeResponse(buffer[:0], len(buffer))
			if len(acks) != 1 || acks[0].selective || acks[0].sequenceNumber != 6 || acks[0].messageId != reset6.messageId {
				t.Fatal("receiver did not preserve one ordinary cumulative head at the actual retained reset6 boundary")
			}
			ack := acks[0]
			source.receiveAckFeedbackAt(ack.messageId, false, ack.tag, false, 0, true, ack)
			if len(source.sendItems) != 0 || source.resendQueue.Len() != 0 {
				t.Fatal("ordinary cumulative delivery failed to retire its requested prefix")
			}
			// Repeated feedback may not reuse a disposed original.
			source.receiveAckFeedbackAt(ack.messageId, false, ack.tag, false, 0, true, ack)
			for index, terminals := range f.terminal {
				if terminals != 1 || f.success[index] != 1 {
					t.Fatalf("retained owner %d terminal=%d successes=%d, want one each", index, terminals, f.success[index])
				}
			}

			stats, err := channel.WindowStats()
			if err != nil {
				t.Fatal(err)
			}
			if !earlier.orderedAnswer.Load() || !later.orderedAnswer.Load() || silent.orderedAnswer.Load() || !unansweredConnectSince(stats).Equal(silentAt) {
				t.Fatalf("CONNECTED_RESET_CUMULATIVE_PREFIX_LOST: reset5 answered=%t reset6 answered=%t silent answered=%t clock=%s want=%s",
					later.orderedAnswer.Load(), earlier.orderedAnswer.Load(), silent.orderedAnswer.Load(), unansweredConnectSince(stats), silentAt)
			}
			resolve := func(now time.Time) blackholeReason {
				reason, _ := blackholeReasonFromStats(now, stats, 0, 0, settings.BlackholeConnectTimeout, blackholeGates{})
				return reason
			}
			deadline := silentAt.Add(settings.BlackholeConnectTimeout)
			if resolve(deadline.Add(-time.Nanosecond)) != blackholeNone || resolve(deadline) != blackholeNoReceiveSyn {
				t.Fatal("independently silent opening lost its exact original deadline")
			}
		})
	}
}
