package protocol

import (
	"bytes"
	"crypto/ed25519"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// A signed original admission whose reservation is the stored contract plus
// one extra varint field, as a platform that sets the field issues it.
func retiredFieldAdmission(t *testing.T, number protowire.Number) (OriginalContractAdmission, error) {
	t.Helper()
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{81}, ed25519.SeedSize))
	request := &CreateContract{DestinationId: bytes.Repeat([]byte{82}, 16), TransferByteCount: 100}
	version := uint32(1)
	request.StreamVersion = &version
	body, err := proto.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := proto.Marshal(&Frame{MessageType: MessageType_TransferCreateContract, MessageBytes: body})
	if err != nil {
		t.Fatal(err)
	}
	original, err := SignOriginalContractRequest(t.Context(), OriginalContractRequest{DomainHash: [32]byte{83}, ClientId: [16]byte{84}, Generation: [16]byte{85}, RequestId: [16]byte{86}, RequestFrame: frame}, key)
	if err != nil {
		t.Fatal(err)
	}
	originalRaw, err := original.Bytes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	storedRaw, err := proto.Marshal(&StoredContract{ContractId: bytes.Repeat([]byte{87}, 16), SourceId: original.ClientId[:], DestinationId: request.DestinationId, TransferByteCount: 80})
	if err != nil {
		t.Fatal(err)
	}
	storedRaw = protowire.AppendTag(storedRaw, number, protowire.VarintType)
	storedRaw = protowire.AppendVarint(storedRaw, 100)
	resultBody, err := proto.Marshal(&CreateContractResult{CreateContract: request, Contract: &Contract{StoredContractBytes: storedRaw, ProvideMode: ProvideMode_Public}})
	if err != nil {
		t.Fatal(err)
	}
	resultFrame, err := proto.Marshal(&Frame{MessageType: MessageType_TransferCreateContractResult, MessageBytes: resultBody})
	if err != nil {
		t.Fatal(err)
	}
	return SignOriginalContractAdmission(t.Context(), OriginalContractAdmission{Request: originalRaw, ResultFrame: resultFrame}, key)
}

// Field 6 of StoredContract carried the payer's priority and is reserved now,
// so it decodes as unknown. A contract a platform from before still issues
// carries it, and its original evidence must still sign and verify, with the
// field ignored. A field this version does not understand is still refused.
func TestOriginalContractAdmissionIgnoresRetiredPriority(t *testing.T) {
	admission, err := retiredFieldAdmission(t, retiredStoredContractPriorityFieldNumber)
	if err != nil {
		t.Fatalf("an older platform's contract lost its original evidence: %v", err)
	}
	if err := admission.Verify(t.Context()); err != nil {
		t.Fatalf("an older platform's contract evidence does not verify: %v", err)
	}
	facts, err := admission.Facts(t.Context())
	if err != nil || facts.ReservedBytes != 80 {
		t.Fatalf("an older platform's contract facts = %+v, %v", facts, err)
	}

	if _, err := retiredFieldAdmission(t, 99); err == nil {
		t.Fatal("a stored contract field this version does not understand was accepted")
	}
}
