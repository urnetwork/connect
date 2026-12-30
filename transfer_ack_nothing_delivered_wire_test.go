// Ack.nothing_delivered and Ack.connected_race_reset_predecessors were each
// given field 17 on a branch of its own. The predecessors kept 17 and
// nothing_delivered took 18; main then gave 18 to queued_opening_cancellation,
// so nothing_delivered took 19, and 21 once main had released 19 for held. One
// Ack carries both, and a peer that does not know 21 reads the rest of the Ack
// as it was sent.
package connect

import (
	"bytes"
	"slices"
	"testing"

	"github.com/urnetwork/connect/protocol"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

// An Ack with both fields, and the predecessors' wire bytes.
func ackWithNothingDeliveredAndResetPredecessors() (*sendAckFrame, []byte) {
	predecessors := &nativeConnectedRaceResetPredecessors{count: nativeConnectedRaceResetPredecessorMax}
	for index := range predecessors.outcomes {
		predecessors.outcomes[index] = uint32(index+1)<<16 | uint32(3+index)
	}
	raw := predecessors.appendWire(nil)
	return &sendAckFrame{
		path:                           TransferPath{SourceId: NewId(), DestinationId: NewId(), StreamId: NewId()},
		messageId:                      NewId(),
		sequenceId:                     NewId(),
		selective:                      true,
		tagSendTime:                    1_700_000_000_000,
		tagSet:                         true,
		connectedRaceReset:             2,
		connectedRaceResetPredecessors: raw,
		nothingDelivered:               true,
	}, raw
}

// The protobuf message the hand-written encoder must match.
func ackProtocolWithNothingDeliveredAndResetPredecessors(frame *sendAckFrame) *protocol.TransferFrame {
	expected := buildEquivalentAckFrame(frame)
	expected.Ack.ConnectedRaceReset = frame.connectedRaceReset
	expected.Ack.ConnectedRaceResetPredecessors = frame.connectedRaceResetPredecessors
	return expected
}

// The hand-written encoder writes both fields as protobuf does, each under its
// own number, and every decoder reads both back.
func TestAckCarriesNothingDeliveredAndResetPredecessorsTogether(t *testing.T) {
	frame, raw := ackWithNothingDeliveredAndResetPredecessors()
	expected := ackProtocolWithNothingDeliveredAndResetPredecessors(frame)
	want, err := proto.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	wire := marshalSendAckTransferFrame(frame)
	defer MessagePoolReturn(wire)
	if !bytes.Equal(wire, want) {
		t.Fatalf("hand-written ack bytes differ from protobuf's\n got (%d): %x\nwant (%d): %x", len(wire), wire, len(want), want)
	}

	ackBody, err := proto.Marshal(expected.Ack)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[protowire.Number]int{}
	for rest := ackBody; 0 < len(rest); {
		number, wireType, tagByteCount := protowire.ConsumeTag(rest)
		if tagByteCount < 0 {
			t.Fatal(protowire.ParseError(tagByteCount))
		}
		rest = rest[tagByteCount:]
		valueByteCount := protowire.ConsumeFieldValue(number, wireType, rest)
		if valueByteCount < 0 {
			t.Fatal(protowire.ParseError(valueByteCount))
		}
		counts[number] += 1
		switch number {
		case 17:
			value, n := protowire.ConsumeBytes(rest)
			if wireType != protowire.BytesType || n < 0 || !bytes.Equal(value, raw) {
				t.Fatalf("field 17 (wire type %d) is not the reset predecessors", wireType)
			}
		case 21:
			value, n := protowire.ConsumeVarint(rest)
			if wireType != protowire.VarintType || n < 0 || !protowire.DecodeBool(value) {
				t.Fatalf("field 21 (wire type %d) is not nothing_delivered", wireType)
			}
		}
		rest = rest[valueByteCount:]
	}
	if counts[17] != 1 || counts[21] != 1 {
		t.Fatalf("the ack wrote field 17 %d times and field 21 %d times, want each once", counts[17], counts[21])
	}

	var decodedByProtobuf protocol.TransferFrame
	if err := proto.Unmarshal(wire, &decodedByProtobuf); err != nil {
		t.Fatal(err)
	}
	var allocated protocol.TransferFrame
	if !unmarshalTransferFrame(wire, &allocated, true) {
		t.Fatal("the allocating decoder refused the ack")
	}
	var owned decodedTransferFrame
	if !unmarshalOwnedTransferFrame(wire, &owned, true) {
		t.Fatal("the owned decoder refused the ack")
	}
	direct, ok := decodeAck(ackBody)
	if !ok {
		t.Fatal("the ack decoder refused the ack")
	}
	for index, ack := range []*protocol.Ack{decodedByProtobuf.Ack, allocated.Ack, owned.frame.Ack, direct} {
		if ack == nil || !ack.NothingDelivered || ack.ConnectedRaceReset != frame.connectedRaceReset ||
			!bytes.Equal(ack.ConnectedRaceResetPredecessors, raw) {
			t.Errorf("decoder %d lost one of the two fields: %v", index, ack)
		}
	}
}

// A peer without field 21, or without 17 and 21, skips what it does not know
// and reads every other field as it was sent.
func TestAckFieldsAnOldPeerDoesNotKnowAreIgnored(t *testing.T) {
	frame, _ := ackWithNothingDeliveredAndResetPredecessors()
	ack := ackProtocolWithNothingDeliveredAndResetPredecessors(frame).Ack
	ackBody, err := proto.Marshal(ack)
	if err != nil {
		t.Fatal(err)
	}
	deterministic := proto.MarshalOptions{Deterministic: true}
	for _, unknown := range [][]int32{{21}, {17, 21}} {
		// the old peer's schema: today's without the fields it does not know
		descriptor := protodesc.ToFileDescriptorProto(protocol.File_transfer_proto)
		removed := 0
		for _, message := range descriptor.MessageType {
			if message.GetName() != "Ack" {
				continue
			}
			kept := message.Field[:0]
			for _, field := range message.Field {
				if slices.Contains(unknown, field.GetNumber()) {
					removed += 1
					continue
				}
				kept = append(kept, field)
			}
			message.Field = kept
		}
		if removed != len(unknown) {
			t.Fatalf("the schema has %d of the fields %v", removed, unknown)
		}
		oldFile, err := protodesc.NewFile(descriptor, protoregistry.GlobalFiles)
		if err != nil {
			t.Fatal(err)
		}
		oldAck := dynamicpb.NewMessage(oldFile.Messages().ByName("Ack"))
		if err := proto.Unmarshal(ackBody, oldAck); err != nil {
			t.Fatalf("a peer without fields %v refused the ack: %v", unknown, err)
		}
		if len(oldAck.GetUnknown()) == 0 {
			t.Fatalf("a peer without fields %v read them as known", unknown)
		}
		oldAck.SetUnknown(nil)
		read, err := deterministic.Marshal(oldAck)
		if err != nil {
			t.Fatal(err)
		}
		known := proto.Clone(ack).(*protocol.Ack)
		known.NothingDelivered = false
		if slices.Contains(unknown, 17) {
			known.ConnectedRaceResetPredecessors = nil
		}
		sent, err := deterministic.Marshal(known)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(read, sent) {
			t.Errorf("a peer without fields %v read %x of the ack, want %x", unknown, read, sent)
		}
	}
}

// Field 17 or 18 as a varint, the numbers nothing_delivered had before the
// predecessors and then queued_opening_cancellation took them, is none of
// those fields to either decoder, and neither refuses the ack.
func TestAckVarintField17IsNeitherField(t *testing.T) {
	for _, number := range []protowire.Number{17, 18} {
		wire, err := proto.Marshal(&protocol.Ack{
			MessageId: NewId().Bytes(), SequenceId: NewId().Bytes(), Selective: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		wire = protowire.AppendTag(wire, number, protowire.VarintType)
		wire = protowire.AppendVarint(wire, 1)
		direct, ok := decodeAck(wire)
		if !ok {
			t.Fatalf("the ack decoder refused a varint field %d", number)
		}
		var owned decodedTransferFrame
		if !decodeAckOwned(wire, &owned) {
			t.Fatalf("the owned ack decoder refused a varint field %d", number)
		}
		for _, ack := range []*protocol.Ack{direct, &owned.ack} {
			if !ack.Selective || ack.NothingDelivered || ack.ConnectedRaceResetPredecessors != nil || ack.QueuedOpeningCancellation != nil {
				t.Errorf("a varint field %d was read as %v", number, ack)
			}
		}
	}
}
