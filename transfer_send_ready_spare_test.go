package connect

import (
	"testing"
)

// The dial of a probe holds memory that nobody waits for, and other work holds the
// rest. An app's packet of a connection with nothing on the way asks for its share
// past a lowered limit and finds no room. That refusal is the only one, and it asks
// the probe for its memory, so the next packet passes. Without it the packets were
// refused for as long as the probe dialed.
func TestReadyOfferWithoutRoomEndsTheDialNobodyWaitsFor(t *testing.T) {
	root := NewTransferMemoryBudget(mib(1))
	dials := NewTransferMemoryBudgetWithParent(mib(1), root)
	messages := NewTransferMemoryBudgetWithParent(mib(1), root)
	const dialByteCount, messageByteCount, queuedByteCount = 256 * 1024, 8 * 1024, 1024
	refused, reserved := dials.tryReserveSpare(dialByteCount)
	if !reserved || !root.TryReserve(root.TotalByteCount()-dialByteCount) {
		t.Fatal("premise: the dial and the other work do not fill the memory")
	}
	root.SetTotalByteCount(root.TotalByteCount() / 2)
	select {
	case <-refused:
		t.Fatal("premise: the dial was asked for its memory before the packet came")
	default:
	}

	var claim nextMessageClaim
	if messages.tryClaimNextMessage(messageByteCount, queuedByteCount, &claim) {
		t.Fatal("premise: there is room for the packet")
	}
	select {
	case <-refused:
	default:
		t.Fatal("the packet was refused, and the dial that nobody waits for keeps its memory")
	}
	dials.Release(dialByteCount)
	if !messages.tryClaimNextMessage(messageByteCount, queuedByteCount, &claim) {
		t.Fatal("the packet was refused once the dial had given its memory back")
	}
}
