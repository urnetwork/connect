package connect

// A client sends no PeerAudit frame. The platform never read one, so the
// audits a receive sequence and the receive loop kept are gone.

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Counts the PeerAudit frames sent to it and answers every request empty, as
// the platform does. Takes the frames it is given, as every out-of-band
// control does.
type peerAuditCountingOob struct {
	auditCount atomic.Int64
}

func (self *peerAuditCountingOob) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
	for _, frame := range frames {
		if frame.MessageType == protocol.MessageType_TransferPeerAudit {
			self.auditCount.Add(1)
		}
		MessagePoolReturn(frame.MessageBytes)
	}
	if callback != nil {
		callback(nil, nil)
	}
}

// Malformed inbound transfer frames, one with neither an ack nor a pack and
// one whose frame is neither, are discarded without a report of their sender.
func TestClientSendsNoAuditForMalformedFrames(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		oob := &peerAuditCountingOob{}
		client := NewClient(ctx, NewId(), oob, settings)
		t.Cleanup(func() {
			cancel()
			if err := client.CloseAndWait(context.Background()); err != nil {
				t.Errorf("close the client: %v", err)
			}
		})

		inbound := make(Route, 4)
		client.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{inbound})
		path := TransferPath{SourceId: NewId(), DestinationId: client.ClientId()}.ToProtobuf()
		for _, transferFrame := range []*protocol.TransferFrame{
			{TransferPath: path},
			{TransferPath: path, Frame: &protocol.Frame{MessageType: protocol.MessageType_TestSimpleMessage}},
		} {
			transferFrameBytes, err := ProtoMarshal(transferFrame)
			if err != nil {
				t.Fatal(err)
			}
			inbound <- transferFrameBytes
		}
		synctest.Wait()
		if len(inbound) != 0 {
			t.Fatalf("%d malformed frames were not read", len(inbound))
		}
		if auditCount := oob.auditCount.Load(); auditCount != 0 {
			t.Fatalf("%d audits sent for two malformed frames, want none", auditCount)
		}
	})
}
