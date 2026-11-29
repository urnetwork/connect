package connect

import (
	"testing"
	"time"
)

func TestConnectedResetOutcomeSurvivesLostAck(t *testing.T) {
	for _, drain := range []string{"snapshot", "response", "quiet"} {
		t.Run(drain, func(t *testing.T) {
			window := newSequenceAckWindow()
			reset := sequenceAck{sequenceNumber: 3, messageId: NewId(), connectedRaceReset: 2, transportType: TransportTypeH1}
			window.UpdateDeliveredPrefix(func() { window.updateDeliveredWithLock(reset, ackBurstTailByteCount) })
			var first sequenceAck
			switch drain {
			case "snapshot":
				first = window.Snapshot(true).headAck
			case "response":
				var scratch [ackResponseMaxCount]sequenceAck
				acks, _ := window.takeResponse(scratch[:0], len(scratch))
				if len(acks) != 1 {
					t.Fatalf("expected one response, got %d", len(acks))
				}
				first = acks[0]
			case "quiet":
				var ok bool
				first, ok, _ = window.takeQuietHead(time.Now(), 0)
				if !ok {
					t.Fatal("quiet cumulative ACK not eligible")
				}
			}
			if first.connectedRaceReset != 2 || window.Pending() {
				t.Fatal("initial response failed to carry the exact reset or left unsolicited work")
			}

			// The sender retries the already-delivered reset because the
			// first cumulative ACK did not reach it. NAT cannot run it twice.
			duplicate := reset
			duplicate.connectedRaceReset = 0
			window.Update(duplicate)
			response := window.Snapshot(true)
			if response.ackUpdateCount != 1 || response.headAck.connectedRaceReset != 2 {
				t.Errorf("CONNECTED_RESET_ACK_LOST: duplicate got outcome %d, want 2", response.headAck.connectedRaceReset)
			}
			advanced := sequenceAck{sequenceNumber: 4, messageId: NewId()}
			window.Update(advanced)
			latest := window.Snapshot(true).headAck
			if latest.connectedRaceReset != 0 {
				t.Errorf("unrelated later head carried previously emitted reset outcome %d", latest.connectedRaceReset)
			}
		})
	}
}
