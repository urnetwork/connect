//go:build urnetwork_synthetic_fixture

// These finite controls exercise observation availability and lock independence
// through the counter readers a provider accounting capture uses:
// Client.ReceiveStats, Client.SendRecoveryStats and
// RemoteUserNatMultiClient.ClientTransferStats. Counter values are isolated
// test inputs, never packet or contract authority.
package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// A window channel without a client has no counter row, while a real zero
// counter is a row of zeros. Client/provider values must not be interchanged
// or summed.
func TestProviderAccountingPerfCountersDistinguishUnavailableFromZero(t *testing.T) {
	client := &Client{clientId: NewId(), ctx: context.Background()}
	provider := &Client{clientId: NewId(), ctx: context.Background()}
	destination := RequireMultiHopId(NewId())
	multiClient := &RemoteUserNatMultiClient{windows: map[WindowType]*multiClientWindow{
		WindowTypeQuality: {clients: map[Id]*multiClientChannel{
			NewId():           {args: &multiClientChannelArgs{Destination: RequireMultiHopId(NewId())}},
			client.ClientId(): {client: client, args: &multiClientChannelArgs{Destination: destination}},
		}},
	}}
	zero := multiClient.ClientTransferStats()
	// the channel without a client must contribute no row at all
	for _, row := range zero {
		if row.Destination != destination {
			t.Fatal("unavailable endpoint became observed zero counters")
		}
	}
	if len(zero) != 1 || zero[0].WindowType != WindowTypeQuality || zero[0].Receive.PackHandoffDropCount != 0 || zero[0].Receive.AckHandoffDropCount != 0 || zero[0].Receive.ReceiveDecodePressureDropCount != 0 {
		t.Fatal("actual endpoint zero counters were unavailable")
	}
	client.receivePackHandoffDropCount.Store(17)
	client.receivePackHandoffDropByteCount.Store(1700)
	client.receiveAckHandoffDropCount.Store(19)
	client.receiveAckHandoffQueueFullCount.Store(23)
	client.receiveDecodePressureDropCount.Store(29)
	client.receiveQueueDropCount.Store(31)
	client.receiveQueueCommitShortfallCount.Store(37)
	client.receiveAckRouteWriteErrorCount.Store(41)
	provider.receivePackHandoffDropCount.Store(53)
	provider.receivePackHandoffDropByteCount.Store(5300)
	provider.receiveAckHandoffDropCount.Store(59)
	provider.receiveAckHandoffQueueFullCount.Store(61)
	provider.receiveDecodePressureDropCount.Store(67)
	provider.receiveQueueDropCount.Store(71)
	provider.receiveQueueCommitShortfallCount.Store(73)
	provider.receiveAckRouteWriteErrorCount.Store(79)
	rows := multiClient.ClientTransferStats()
	consumerCut, providerCut := client.ReceiveStats(), provider.ReceiveStats()
	if len(rows) != 1 || rows[0].Destination != destination || rows[0].Receive.PackHandoffDropCount != 17 || rows[0].Receive.AckRouteWriteErrorCount != 41 ||
		consumerCut.PackHandoffDropCount != 17 || consumerCut.PackHandoffDropByteCount != 1700 || consumerCut.AckHandoffDropCount != 19 || consumerCut.AckHandoffQueueFullCount != 23 || consumerCut.ReceiveDecodePressureDropCount != 29 || consumerCut.ReceiveQueueDropCount != 31 || consumerCut.ReceiveQueueCommitShortfallCount != 37 || consumerCut.AckRouteWriteErrorCount != 41 ||
		providerCut.PackHandoffDropCount != 53 || providerCut.PackHandoffDropByteCount != 5300 || providerCut.AckHandoffDropCount != 59 || providerCut.AckHandoffQueueFullCount != 61 || providerCut.ReceiveDecodePressureDropCount != 67 || providerCut.ReceiveQueueDropCount != 71 || providerCut.ReceiveQueueCommitShortfallCount != 73 || providerCut.AckRouteWriteErrorCount != 79 {
		t.Fatal("client/provider ingress boundaries lost their separate exact counters")
	}
}

// The ordinary pump/queue locks stay held at real barriers while the capture
// finishes; no timer or sleep lets a blocking implementation pass. synctest
// does not count a mutex wait as durably blocked, so a capture that waited on
// one of these locks would stall synctest.Wait and the bubble's clock forever.
// The test waits instead on a real-clock bound made outside the bubble, which
// only turns that hang into a prompt failure. Waiting on it is not durable
// either, so the bubble's clock stands still and a capture that waits on a
// timer cannot finish. A correct capture returns at once with the locks held.
func TestProviderAccountingPerfCounterCaptureDoesNotWaitForPumpLocks(t *testing.T) {
	// made outside the bubble, so it fires on the real clock
	captureDeadline := time.After(10 * time.Second)
	synctest.Test(t, func(t *testing.T) {
		client := &Client{clientId: NewId(), ctx: context.Background(), sendBuffer: &SendBuffer{}, receiveBuffer: &ReceiveBuffer{}}
		client.receivePackHandoffDropCount.Store(17)
		client.timeoutResendWriteCount.Store(19)
		queue := newResendQueue(nil, 0)
		sequence := &SendSequence{resendQueue: queue}
		client.sendBuffer.activeSendSequences = map[*SendSequence]bool{sequence: true}
		client.sendBuffer.mutex.Lock()
		client.receiveBuffer.mutex.Lock()
		queue.stateLock.Lock()
		var receive ClientReceiveStatsSnapshot
		var recovery ClientSendRecoveryStatsSnapshot
		captured := make(chan struct{})
		go func() {
			receive, recovery = client.ReceiveStats(), client.SendRecoveryStats()
			close(captured)
		}()
		select {
		case <-captured:
		case <-captureDeadline:
			t.Error("counter capture waited for packet-needed locks")
		}
		queue.stateLock.Unlock()
		client.receiveBuffer.mutex.Unlock()
		client.sendBuffer.mutex.Unlock()
		<-captured
		if receive.PackHandoffDropCount != 17 || recovery.TimeoutResendWriteCount != 19 {
			t.Fatal("counter capture lost actual endpoint counters")
		}
	})
}

// Removing SDK/window membership must not erase the known endpoint's final
// atomics. Cancellation remains distinct from proof that an owner was joined.
func TestProviderAccountingPerfRetiredClientCountersRemainAvailable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &Client{clientId: NewId(), ctx: ctx}
	client.receivePackHandoffDropCount.Store(17)
	client.receiveAckHandoffQueueFullCount.Store(23)
	cancel()
	var closed *RemoteUserNatMultiClient
	rows := closed.ClientTransferStats()
	receive := client.ReceiveStats()
	if rows != nil || client.ctx.Err() == nil || receive.PackHandoffDropCount != 17 || receive.AckHandoffQueueFullCount != 23 {
		t.Fatal("retired endpoint became unavailable/zero or was mislabeled as active membership")
	}
}
