package connect

import (
	"bytes"
	"math"
	"slices"
	"testing"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

func TestNativeConnectedRaceResetPrefixWireCodecsKeepLegacyPrimary(t *testing.T) {
	path := TransferPath{SourceId: NewId(), DestinationId: NewId(), StreamId: NewId()}
	predecessors := &nativeConnectedRaceResetPredecessors{count: nativeConnectedRaceResetPredecessorMax}
	for index := range predecessors.outcomes {
		predecessors.outcomes[index] = uint32(index+1)<<16 | uint32(3+index)
	}
	raw := predecessors.appendWire(nil)
	wire := sendAckFrame{path: path, messageId: NewId(), sequenceId: NewId(), connectedRaceReset: 2,
		connectedRaceResetPredecessors: raw}
	expected := buildEquivalentAckFrame(&wire)
	expected.Ack.ConnectedRaceReset = wire.connectedRaceReset
	expected.Ack.ConnectedRaceResetPredecessors = raw
	want, err := proto.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	actual := marshalSendAckTransferFrame(&wire)
	defer MessagePoolReturn(actual)
	if !bytes.Equal(actual, want) {
		t.Fatal("optimized cumulative prefix differed from protobuf wire")
	}
	ackBody, err := proto.Marshal(expected.Ack)
	if err != nil {
		t.Fatal(err)
	}
	direct, ok := decodeAck(ackBody)
	var owned decodedTransferFrame
	if !ok || !decodeAckOwned(ackBody, &owned) {
		t.Fatal("a compatibility decoder lost the cumulative prefix")
	}
	for _, ack := range []*protocol.Ack{direct, &owned.ack} {
		handoff, err := receiveAckMessageFromProtocol(ack)
		if err != nil || handoff.connectedRaceReset != 2 || handoff.details == nil ||
			!slices.Equal(handoff.details.connectedRaceResetPredecessors.values(), predecessors.values()) {
			t.Fatalf("compact ACK handoff lost exact certified predecessors: %v", err)
		}
	}
	legacy, err := proto.Marshal(&protocol.TransferFrame{TransferPath: path.ToProtobuf(), Frame: &protocol.Frame{
		MessageType: protocol.MessageType_TransferAck, MessageBytes: ackBody}})
	if err != nil {
		t.Fatal(err)
	}
	for _, envelope := range [][]byte{actual, legacy} {
		if !nativeConnectedRaceAckFits(path, len(envelope), 0) {
			t.Fatal("bounded cumulative prefix did not fit the original encrypted ACK reservation")
		}
	}

	descriptor := protodesc.ToFileDescriptorProto(protocol.File_transfer_proto)
	for _, message := range descriptor.MessageType {
		if message.GetName() == "Ack" {
			// Reconstruct the old schema, not a new-reader heuristic about
			// whether an old peer can still parse its certified newest result.
			for index, field := range message.Field {
				if field.GetNumber() == 17 {
					message.Field = slices.Delete(message.Field, index, index+1)
					break
				}
			}
		}
	}
	oldFile, err := protodesc.NewFile(descriptor, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	oldAck := dynamicpb.NewMessage(oldFile.Messages().ByName("Ack"))
	if err := proto.Unmarshal(ackBody, oldAck); err != nil {
		t.Fatal(err)
	}
	if got := oldAck.Get(oldAck.Descriptor().Fields().ByNumber(protoreflect.FieldNumber(16))).Uint(); got != 2 {
		t.Fatalf("legacy peer lost its certified primary: %d", got)
	}
}

func TestNativeConnectedRaceResetPredecessorsDoNotChangeOrdinaryAck(t *testing.T) {
	message, sequence := NewId(), NewId()
	primary := uint32(2<<16 | 2)
	for _, test := range []struct {
		name string
		raw  []byte
	}{
		{"empty", nil},
		{"partial", []byte{1, 1, 3}},
		{"over-bound", make([]byte, nativeConnectedRaceResetPredecessorBytes+4)},
		{"duplicate-reset", []byte{1, 0, 2, 0}},
		{"older-first", []byte{1, 0, 4, 0, 1, 0, 3, 0}},
		{"zero-original-distance", []byte{0, 0, 3, 0}},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := &protocol.Ack{MessageId: message.Bytes(), SequenceId: sequence.Bytes(), ConnectedRaceReset: primary,
				ConnectedRaceResetPredecessors: test.raw, EvictedSequenceNumbers: []uint64{7}}
			handoff, err := receiveAckMessageFromProtocol(input)
			if err != nil || handoff.messageId != message || handoff.sequenceId != sequence ||
				handoff.connectedRaceReset != primary || handoff.details == nil || handoff.details.connectedRaceResetPredecessors != nil ||
				!slices.Equal(handoff.details.sequenceNumbers, []uint64{7}) {
				t.Fatalf("unusable optional metadata altered ordinary ACK or eviction progress: %v", err)
			}
		})
	}
	valid := []byte{1, 0, 3, 0}
	for _, ack := range []*protocol.Ack{
		{Selective: true},
		{MissingContractId: message.Bytes()},
		{ImmediateSequenceNumber: proto.Uint64(12)},
		{Selective: true, DeliveredImmediately: true, ImmediateSequenceNumber: proto.Uint64(12)},
	} {
		ack.MessageId, ack.SequenceId, ack.ConnectedRaceReset, ack.ConnectedRaceResetPredecessors = message.Bytes(), sequence.Bytes(), primary, valid
		if handoff, err := receiveAckMessageFromProtocol(ack); err != nil || handoff.details != nil {
			t.Fatalf("noncumulative ACK acquired reset authority, err=%v", err)
		}
	}
}

func TestNativeConnectedRaceResetPredecessorsDecodeUsesOneBoundedOwner(t *testing.T) {
	earlier := []byte{1, 0, 1, 0}
	later := []byte{2, 0, 1, 0}
	wire, err := proto.Marshal(&protocol.Ack{
		MessageId: NewId().Bytes(), SequenceId: NewId().Bytes(),
		ConnectedRaceReset: 3, ConnectedRaceResetPredecessors: earlier,
	})
	if err != nil {
		t.Fatal(err)
	}
	appendPredecessor := func(b []byte, tail []byte) []byte {
		b = protowire.AppendTag(b, 17, protowire.BytesType)
		return protowire.AppendBytes(b, tail)
	}
	two := appendPredecessor(bytes.Clone(wire), later)
	for _, repeated := range []int{0, 15} {
		multiple := bytes.Clone(two)
		for range repeated {
			multiple = appendPredecessor(multiple, later)
		}
		// A type-mismatched occurrence is ignored, not last-byte-field wins.
		multiple = protowire.AppendTag(multiple, 17, protowire.VarintType)
		multiple = protowire.AppendVarint(multiple, 1)
		decodeAllocs := func(b []byte) float64 {
			t.Helper()
			return testing.AllocsPerRun(50, func() {
				var owned decodedTransferFrame
				if !decodeAckOwned(b, &owned) || !bytes.Equal(owned.ack.ConnectedRaceResetPredecessors, later) {
					t.Fatal("bounded decoder lost the final bytes after an ignored type mismatch")
				}
				plain, ok := decodeAck(b)
				if !ok || !bytes.Equal(plain.ConnectedRaceResetPredecessors, later) {
					t.Fatal("allocating compatibility decoder disagreed")
				}
			})
		}
		if single, copies := decodeAllocs(two), decodeAllocs(multiple); single != copies {
			t.Fatalf("repeated optional field changed allocation count: one %.2f, repeated %.2f", single, copies)
		}
	}
}

func TestNativeConnectedRaceResetOwnedMergeKeepsOptionalPresence(t *testing.T) {
	before := []byte{1, 0, 1, 0}
	after := []byte{2, 0, 1, 0}
	first, err := proto.Marshal(&protocol.Ack{
		MessageId: NewId().Bytes(), SequenceId: NewId().Bytes(),
		ConnectedRaceReset: 3, ConnectedRaceResetPredecessors: before,
	})
	if err != nil {
		t.Fatal(err)
	}
	firstOuter := protowire.AppendBytes(protowire.AppendTag(nil, 5, protowire.BytesType), first)
	nextField := func(typ protowire.Type, body []byte) []byte {
		tag := protowire.AppendTag(nil, 17, typ)
		if typ == protowire.BytesType {
			return protowire.AppendBytes(tag, body)
		}
		return protowire.AppendVarint(tag, 1)
	}
	for _, test := range []struct {
		name string
		body []byte
		want []byte
	}{
		{"absent", protowire.AppendVarint(protowire.AppendTag(nil, 6, protowire.VarintType), 1), before},
		{"wrong-type", nextField(protowire.VarintType, nil), before},
		{"replace", nextField(protowire.BytesType, after), after},
		{"empty", nextField(protowire.BytesType, nil), nil},
		{"over-bound", nextField(protowire.BytesType, make([]byte, nativeConnectedRaceResetPredecessorBytes+4)), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			secondOuter := protowire.AppendTag(bytes.Clone(firstOuter), 5, protowire.BytesType)
			merged := protowire.AppendBytes(secondOuter, test.body)
			var decoded decodedTransferFrame
			if !unmarshalOwnedTransferFrame(merged, &decoded, false) || decoded.frame.Ack == nil ||
				decoded.frame.Ack.ConnectedRaceReset != 3 ||
				!bytes.Equal(decoded.frame.Ack.ConnectedRaceResetPredecessors, test.want) {
				t.Fatal("split ACK message did not merge optional field presence without changing its primary")
			}
		})
	}
}

func TestNativeConnectedRaceResetPrefixKeepsOnlyBoundedDistinctPairs(t *testing.T) {
	window := newSequenceAckWindow()
	for ordinal := uint64(10); ordinal < 10+nativeConnectedRaceResetMaxCount+5; ordinal++ {
		window.Update(sequenceAck{sequenceNumber: ordinal, messageId: NewId(), connectedRaceReset: 1})
	}
	head := window.Snapshot(false).headAck
	if head.connectedRaceReset != 1 || len(head.connectedRaceResetPredecessors.values()) != nativeConnectedRaceResetPredecessorMax {
		t.Fatal("coalesced optional results escaped their existing exact-opening slot bound")
	}
	for index, outcome := range head.connectedRaceResetPredecessors.values() {
		if want := uint32(index+1)<<16 | 1; outcome != want {
			t.Fatalf("bounded prefix kept a non-nearest or rebased pair: got %#x want %#x", outcome, want)
		}
	}
	future := sequenceAck{sequenceNumber: head.sequenceNumber + math.MaxUint16 - 2}
	future.inheritConnectedRaceReset(head)
	if want := uint32(math.MaxUint16-2)<<16 | 1; future.connectedRaceReset != want ||
		!slices.Equal(future.connectedRaceResetPredecessors.values(), []uint32{
			uint32(math.MaxUint16-1)<<16 | 1, uint32(math.MaxUint16)<<16 | 1,
		}) {
		t.Fatal("unrepresentable predecessor distances wrapped or displaced a remaining exact pair")
	}
	conflict := sequenceAck{sequenceNumber: head.sequenceNumber, connectedRaceReset: 2}
	before := head
	head.inheritConnectedRaceReset(conflict)
	if head.connectedRaceReset != before.connectedRaceReset || head.connectedRaceResetPredecessors != before.connectedRaceResetPredecessors {
		t.Fatal("a contradictory pair acquired a second claim on the same reset or copied unchanged state")
	}
}

func TestNativeConnectedRaceResetPrefixRetryRetainsOnlyItsOwnHead(t *testing.T) {
	window := newSequenceAckWindow()
	first := sequenceAck{sequenceNumber: 5, messageId: NewId(), connectedRaceReset: 1}
	last := sequenceAck{sequenceNumber: 6, messageId: NewId(), connectedRaceReset: 3}
	window.Update(first)
	window.Update(last)
	var scratch [ackResponseMaxCount]sequenceAck
	taken, _ := window.takeResponse(scratch[:0], len(scratch))
	if len(taken) != 1 || taken[0].connectedRaceReset != 3 ||
		!slices.Equal(taken[0].connectedRaceResetPredecessors.values(), []uint32{1<<16 | 1}) {
		t.Fatal("initial emission lost one certified reset")
	}
	duplicate := last
	duplicate.connectedRaceReset = 0
	window.Update(duplicate)
	retry := window.Snapshot(true).headAck
	if retry.connectedRaceReset != 3 || !slices.Equal(retry.connectedRaceResetPredecessors.values(), []uint32{1<<16 | 1}) {
		t.Fatal("same cumulative head could not return its exact retained vector")
	}
	window.Update(sequenceAck{sequenceNumber: 7, messageId: NewId()})
	later := window.Snapshot(false).headAck
	if later.connectedRaceReset != 0 || later.connectedRaceResetPredecessors != nil {
		t.Fatal("unrelated delivery replayed previously emitted reset receipts")
	}
	window.Restore(taken)
	restored := window.Snapshot(false).headAck
	if restored.sequenceNumber != 7 || restored.connectedRaceReset != 1<<16|3 ||
		!slices.Equal(restored.connectedRaceResetPredecessors.values(), []uint32{2<<16 | 1}) {
		t.Fatal("restoring an unwritten prefix did not rebase every exact result")
	}
}
