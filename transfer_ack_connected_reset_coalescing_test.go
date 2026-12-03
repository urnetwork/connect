package connect

import "testing"

func TestConnectedResetOutcomeJoinsPendingNewerHead(t *testing.T) {
	window := newSequenceAckWindow()
	reset := sequenceAck{sequenceNumber: 3, messageId: NewId(), connectedRaceReset: 2}
	newer := sequenceAck{sequenceNumber: 4, messageId: NewId()}
	window.Update(newer)
	window.Update(reset)
	receipt := window.Snapshot(true).headAck
	if receipt.messageId != newer.messageId || receipt.sequenceNumber != newer.sequenceNumber {
		t.Fatal("older receipt displaced newer cumulative delivery")
	}
	if receipt.connectedRaceReset != 1<<16|2 {
		t.Fatalf("CONNECTED_RESET_ACK_COALESCED_AWAY: got %x, want %x", receipt.connectedRaceReset, 1<<16|2)
	}
	window.Update(sequenceAck{sequenceNumber: 5, messageId: NewId()})
	if receipt := window.Snapshot(true).headAck; receipt.connectedRaceReset != 0 {
		t.Fatal("unrelated newer cumulative progress repeated an already emitted result")
	}
}
