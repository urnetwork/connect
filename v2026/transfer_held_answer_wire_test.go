// Changes messages and answers on the wire, for a peer of an older version and
// for an answer that no receiver would write.
package connect

import (
	"testing"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Writes the frame's message or answer again after a change.
func (self *windowRoundFixture) rewrite(frame *windowRoundFrame) {
	self.t.Helper()
	path := TransferPath{SourceId: self.sender.ClientId(), DestinationId: self.receiver.ClientId()}
	if frame.ack != nil {
		path = path.Reverse()
	}
	written, err := ProtoMarshal(&protocol.TransferFrame{TransferPath: path.ToProtobuf(), Pack: frame.pack, Ack: frame.ack})
	if err != nil {
		self.t.Fatal(err)
	}
	MessagePoolReturn(frame.bytes)
	frame.bytes = written
}

// Takes away the message's sign that its sender understands an answer naming
// all that is held.
func withoutGroupedAck(fixture *windowRoundFixture, frame *windowRoundFrame) {
	fixture.t.Helper()
	if frame.pack.GroupedAck {
		frame.pack.GroupedAck = false
		fixture.rewrite(frame)
	}
}

// Changes the answer to say that all of the first count messages are held.
func withFirstHeld(t *testing.T, fixture *windowRoundFixture, frame *windowRoundFrame, count uint64) {
	t.Helper()
	if frame.ack.GetHeld() == nil {
		t.Fatalf("premise: the answer names one message: %+v", frame.ack)
	}
	frame.ack.Held.Ranges = varints(0, count)
	fixture.rewrite(frame)
}
