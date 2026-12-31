package connect

import (
	"bytes"
	"testing"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The free decoded Pack owners a traffic burst leaves behind. Each shard is
// read under its own lock, so the total is not one cut across shards.
func decodedPackOwnerPoolFree(pool *decodedPackOwnerPool) []*decodedPackOwner {
	free := []*decodedPackOwner{}
	for i := range pool.shards {
		shard := &pool.shards[i]
		shard.mu.Lock()
		free = append(free, shard.free...)
		shard.mu.Unlock()
	}
	return free
}

// One received Pack transfer frame with distinct frame payloads.
func decodedPackOwnerTrimTestFrame(t *testing.T) ([]byte, []*protocol.Frame) {
	t.Helper()
	frames := make([]*protocol.Frame, sendPackBatchMaxFrames)
	for i := range frames {
		frames[i] = &protocol.Frame{
			MessageType:  protocol.MessageType_IpIpPacketFromProvider,
			MessageBytes: bytes.Repeat([]byte{byte(i + 1)}, 64),
			Raw:          true,
		}
	}
	encoded := marshalSendPackTransferFrame(&sendPackFrame{
		path:        TransferPath{DestinationId: NewId(), SourceId: NewId()},
		messageId:   NewId(),
		sequenceId:  NewId(),
		frames:      frames,
		tagSendTime: 1,
	})
	t.Cleanup(func() {
		MessagePoolReturn(encoded)
	})
	return encoded, frames
}

// Decodes the frame and checks the Pack it carries. The caller releases it.
func decodeTrimTestFrame(t *testing.T, encoded []byte, frames []*protocol.Frame) *decodedTransferFrame {
	t.Helper()
	decoded := &decodedTransferFrame{}
	if !unmarshalOwnedTransferFrame(encoded, decoded, true) {
		t.Fatal("the pack does not decode")
	}
	if decoded.packOwner == nil || decoded.frame.Pack == nil {
		t.Fatal("the pack decoded without an owner")
	}
	if len(decoded.frame.Pack.Frames) != len(frames) {
		t.Fatalf("decoded %d frames, want %d", len(decoded.frame.Pack.Frames), len(frames))
	}
	for i, frame := range decoded.frame.Pack.Frames {
		if !bytes.Equal(frame.MessageBytes, frames[i].MessageBytes) {
			t.Fatalf("frame %d decoded other bytes", i)
		}
	}
	return decoded
}

// After a burst the receive path keeps its full cap of free decoded Pack
// owners, 256 KiB that no ledger charges, through the whole idle connection.
// The idle trim and the host's memory-pressure release clear the message
// pools (ClearMessagePools), and they now clear these owners too. Traffic
// after the trim decodes as before and refills the list.
func TestClearMessagePoolsClearsDecodedPackOwners(t *testing.T) {
	encoded, frames := decodedPackOwnerTrimTestFrame(t)

	// a burst: as many Packs in flight at once as the list keeps
	inFlight := make([]*decodedTransferFrame, decodedPackOwnerPoolCapacity)
	burstOwners := map[*decodedPackOwner]bool{}
	for i := range inFlight {
		inFlight[i] = decodeTrimTestFrame(t, encoded, frames)
		burstOwners[inFlight[i].packOwner] = true
	}
	for _, decoded := range inFlight {
		decoded.release()
	}
	retained := 0
	for _, owner := range decodedPackOwnerPoolFree(inboundDecodedPackOwners) {
		if burstOwners[owner] {
			retained += 1
		}
	}
	if retained != decodedPackOwnerPoolCapacity {
		t.Fatalf("the burst left %d free owners, want the cap %d", retained, decodedPackOwnerPoolCapacity)
	}

	ClearMessagePools()

	if free := decodedPackOwnerPoolFree(inboundDecodedPackOwners); len(free) != 0 {
		t.Fatalf("after the trim the list holds %d owners, want 0", len(free))
	}

	// traffic after the trim
	decoded := decodeTrimTestFrame(t, encoded, frames)
	owner := decoded.packOwner
	if burstOwners[owner] {
		t.Fatal("a decode after the trim reused an owner the trim dropped")
	}
	decoded.release()
	free := decodedPackOwnerPoolFree(inboundDecodedPackOwners)
	if len(free) != 1 || free[0] != owner {
		t.Fatalf("after one more Pack the list holds %d owners, want its one owner", len(free))
	}
}

// The clear drops only free owners: a Pack in use when the trim runs keeps
// its frames, and its owner returns to the list on release. The cleared list
// refills to the same cap.
func TestDecodedPackOwnerPoolClearKeepsOwnersInUse(t *testing.T) {
	encoded, frames := decodedPackOwnerTrimTestFrame(t)
	inUse := decodeTrimTestFrame(t, encoded, frames)
	owner := inUse.packOwner

	ClearMessagePools()

	for i, frame := range inUse.frame.Pack.Frames {
		if !bytes.Equal(frame.MessageBytes, frames[i].MessageBytes) {
			t.Fatalf("the trim changed frame %d of a Pack in use", i)
		}
	}
	inUse.release()
	free := decodedPackOwnerPoolFree(inboundDecodedPackOwners)
	if len(free) != 1 || free[0] != owner {
		t.Fatalf("after its release the list holds %d owners, want the one in use", len(free))
	}

	pool := newDecodedPackOwnerPool()
	for range decodedPackOwnerPoolCapacity {
		pool.put(&decodedPackOwner{})
	}
	pool.clear()
	if free := decodedPackOwnerPoolFree(pool); len(free) != 0 {
		t.Fatalf("the cleared list holds %d owners, want 0", len(free))
	}
	for range decodedPackOwnerPoolCapacity + 1 {
		pool.put(&decodedPackOwner{})
	}
	if free := decodedPackOwnerPoolFree(pool); len(free) != decodedPackOwnerPoolCapacity {
		t.Fatalf("the cleared list refilled to %d owners, want the cap %d", len(free), decodedPackOwnerPoolCapacity)
	}
}
