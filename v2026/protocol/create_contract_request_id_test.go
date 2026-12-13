// CreateContract.request_id is a wire addition that every older reader must
// read past: a request without one keeps its exact legacy bytes, and a
// platform built before the field reads a request that carries one as if it
// did not, and echoes the id back intact when it keeps unknown fields.
package protocol

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

// The request id is one trailing length-delimited field: a CreateContract
// without one keeps its exact legacy bytes.
func TestCreateContractRequestIdAppendsOneField(t *testing.T) {
	streamVersion := uint32(1)
	request := &CreateContract{
		DestinationId:     bytes.Repeat([]byte{0x31}, 16),
		TransferByteCount: 1024,
		StreamVersion:     &streamVersion,
	}
	legacy, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	request.RequestId = bytes.Repeat([]byte{0x7e}, 16)
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(encoded, legacy) {
		t.Fatal("the old fields changed their bytes")
	}
	rest := encoded[len(legacy):]
	number, wireType, n := protowire.ConsumeTag(rest)
	if n < 0 || number != 10 || wireType != protowire.BytesType {
		t.Fatalf("the new field is %d/%d", number, wireType)
	}
	value, m := protowire.ConsumeBytes(rest[n:])
	if m < 0 || n+m != len(rest) || !bytes.Equal(value, request.RequestId) {
		t.Fatal("the new field is not the one length-delimited request id")
	}
}

// A descriptor of CreateContract without field 10 models a platform from
// before it. It reads a request that carries an id exactly as one that does
// not, both when it keeps unknown fields (generated code, which echoes them in
// its CreateContractResult) and when it drops them.
func TestCreateContractRequestIdIsSkippedByOlderPlatforms(t *testing.T) {
	file := protodesc.ToFileDescriptorProto(File_transfer_proto)
	found := false
	for _, message := range file.MessageType {
		if message.GetName() != "CreateContract" {
			continue
		}
		fields := message.Field[:0]
		for _, field := range message.Field {
			if field.GetNumber() == 10 {
				found = true
				continue
			}
			fields = append(fields, field)
		}
		message.Field = fields
	}
	if !found {
		t.Fatal("the request id field is missing from the current descriptor")
	}
	legacyFile, err := protodesc.NewFile(file, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	legacyCreateContract := legacyFile.Messages().ByName("CreateContract")
	if legacyCreateContract.Fields().ByNumber(10) != nil {
		t.Fatal("legacy descriptor still knows the request id")
	}

	streamVersion := uint32(1)
	forceStream := true
	senderRole := SequenceRole_SequenceRoleClient
	request := &CreateContract{
		DestinationId:     bytes.Repeat([]byte{0x31}, 16),
		TransferByteCount: 1024,
		Companion:         true,
		IntermediaryIds:   [][]byte{bytes.Repeat([]byte{0x32}, 16)},
		ForceStream:       &forceStream,
		StreamVersion:     &streamVersion,
		SenderRole:        &senderRole,
	}
	withoutId, err := proto.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	request.RequestId = bytes.Repeat([]byte{0x7e}, 16)
	withId, err := proto.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	want := dynamicpb.NewMessage(legacyCreateContract)
	if err := proto.Unmarshal(withoutId, want); err != nil {
		t.Fatal(err)
	}
	for _, discardUnknown := range []bool{false, true} {
		legacy := dynamicpb.NewMessage(legacyCreateContract)
		if err := (proto.UnmarshalOptions{DiscardUnknown: discardUnknown}).Unmarshal(withId, legacy); err != nil {
			t.Fatal(err)
		}
		legacyFields := legacyCreateContract.Fields()
		for index := range legacyFields.Len() {
			field := legacyFields.Get(index)
			if legacy.Has(field) != want.Has(field) || !legacy.Get(field).Equal(want.Get(field)) {
				t.Fatalf("discard_unknown=%t: %s reads differently", discardUnknown, field.Name())
			}
		}
		if discardUnknown != (len(legacy.GetUnknown()) == 0) {
			t.Fatalf("discard_unknown=%t: unknown bytes %d", discardUnknown, len(legacy.GetUnknown()))
		}
		if !discardUnknown {
			// an older platform that echoes the request returns the id intact
			echoed, err := proto.Marshal(legacy)
			if err != nil {
				t.Fatal(err)
			}
			current := &CreateContract{}
			if err := proto.Unmarshal(echoed, current); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(current.RequestId, request.RequestId) {
				t.Fatal("an older platform's echo lost the request id")
			}
		}
	}
}
