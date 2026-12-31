package connect

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/urnetwork/connect/v2026/protocol"
)

func TestEvaluationPingReceiptFrameCompatibility(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprintf("protocol-%d", version), func(t *testing.T) {
			for _, receiptOnly := range []bool{false, true} {
				frame, err := ToFrame(&protocol.IpPing{ReceiptOnly: receiptOnly}, version)
				if err != nil {
					t.Fatal(err)
				}
				defer MessagePoolReturn(frame.MessageBytes)
				if frame.MessageType != protocol.MessageType_IpIpPing {
					t.Fatalf("unexpected ping type %v", frame.MessageType)
				}
				if receiptOnly {
					if frame.Raw || !bytes.Equal(frame.MessageBytes, []byte{8, 1}) {
						t.Fatalf("invalid evaluation ping encoding raw=%v data=%x", frame.Raw, frame.MessageBytes)
					}
				} else if frame.Raw != (version >= 2) || len(frame.MessageBytes) != 0 {
					t.Fatalf("legacy ping encoding changed raw=%v data=%x", frame.Raw, frame.MessageBytes)
				}
				message, err := FromFrame(frame)
				if ping, ok := message.(*protocol.IpPing); err != nil || !ok || ping.GetReceiptOnly() != receiptOnly {
					t.Fatalf("ping decode disagreed with request: message=%T err=%v", message, err)
				}
			}
		})
	}
}
