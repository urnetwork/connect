package connect

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

func TestWindowEvaluationOwnsPingUntilAdmission(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		fixture, provider := newInitialPingPathFixture(t, func(*ClientSettings) {})
		var pings atomic.Int64
		secondPing := make(chan struct{})
		provider.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
			for _, frame := range frames {
				if frame.MessageType == protocol.MessageType_IpIpPing && pings.Add(1) == 2 {
					close(secondPing)
				}
			}
		})
		done := fixture.start()
		fixture.wait(t, "real evaluation ACK before admission", fixture.pingResultEntered)
		synctest.Wait()
		beforeAdmission := pings.Load()
		fixture.releasePing()
		if installed := fixture.result(t, done); installed != 1 {
			t.Fatalf("installed %d candidates, want one", installed)
		}
		if beforeAdmission != 1 {
			t.Fatalf("PERIODIC_PING_COMPETES_WITH_EVALUATION: provider received %d pings before admission, want one", beforeAdmission)
		}
		fixture.wait(t, "periodic ping after admission", secondPing)
	})
}

// Hold the actual provider ACK writer after opening it. Receiving the marked
// evaluation alone cannot install the candidate or turn its periodic ping on.
func TestWindowEvaluationUsesReceiptOnlyUntilPeerAck(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		var target atomic.Pointer[Id]
		var held atomic.Bool
		writerEntered := make(chan struct{})
		releaseAck := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(releaseAck) })
		defer unblock()
		fixture, provider := newInitialPingPathFixture(t, func(settings *ClientSettings) {
			settings.ReceiveBufferSettings.afterAckWriterOpenForTest = func(id receiveSequenceId, _ MultiRouteWriter) {
				wanted := target.Load()
				if wanted != nil && id.Source.SourceId == *wanted && held.CompareAndSwap(false, true) {
					close(writerEntered)
					<-releaseAck
				}
			}
		})
		clientId := expandLifecycleOfferedArgs(fixture).ClientId
		target.Store(&clientId)
		type observedPing struct {
			marked   bool
			ordinary bool
		}
		observed := make(chan observedPing, 2)
		var count atomic.Int32
		provider.AddReceiveCallback(func(source TransferPath, frames []*protocol.Frame, _ Peer) {
			for _, frame := range frames {
				if source.SourceId == clientId && frame.MessageType == protocol.MessageType_IpIpPing && count.Add(1) <= 2 {
					observed <- observedPing{
						marked:   !frame.Raw && bytes.Equal(frame.MessageBytes, []byte{0x08, 0x01}),
						ordinary: len(frame.MessageBytes) == 0,
					}
				}
			}
		})
		done := fixture.start()
		fixture.wait(t, "candidate's peer ACK writer", writerEntered)
		synctest.Wait()
		if count.Load() != 1 || fixture.clientCount() != 0 {
			t.Fatalf("with the peer ACK held: provider pings=%d installed=%d", count.Load(), fixture.clientCount())
		}
		select {
		case <-fixture.pingResultEntered:
			t.Fatal("the evaluation completed before the real peer ACK")
		default:
		}
		first := <-observed
		unblock()
		fixture.wait(t, "actual evaluation ACK callback", fixture.pingResultEntered)
		fixture.releasePing()
		if installed := fixture.result(t, done); installed != 1 || fixture.clientCount() != 1 {
			t.Fatalf("the peer ACK installed %d candidates, window has %d", installed, fixture.clientCount())
		}
		select {
		case next := <-observed:
			if !next.ordinary {
				t.Error("post-admission periodic ping lost its ordinary wire encoding")
			}
		case <-fixture.waitCtx.Done():
			t.Fatal("installed candidate did not issue an ordinary periodic ping")
		}
		if !first.marked {
			t.Fatal("initial window evaluation sent an echo-requesting ping")
		}
	})
}
