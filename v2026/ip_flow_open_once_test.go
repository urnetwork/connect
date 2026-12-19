// A packet whose new flow fails to open is dropped after one open: the send
// that opened the flow never opens a second one for the same packet. The
// dialers and egress backends are synthetic, and no socket connects.
package connect

import (
	"context"
	"net"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A datagram whose new flow fails to open dials its destination once, and its
// source gets one dial-failure signal. The hook hands the datagram over only
// once the flow has closed, the order in which the send opened a second flow
// for the same datagram. The per-flow lifecycle dials on the flow's worker, so
// a send met that order when it lost the race to the failed dial; the shared
// lifecycle dials inline, so every failed open met it. Without a readiness
// poller the shared settings run the per-flow lifecycle.
func TestUdpDatagramWhoseFlowFailsToOpenDialsOnce(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, shared := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		settings := DefaultUdpBufferSettingsWithBufferSize(1)
		settings.Log = NewNoopLogger()
		if shared {
			settings.SocketReadShardCount = 1
			settings.SharedSocketLifecycle = true
		}
		var dialCount atomic.Int64
		settings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
			dialCount.Add(1)
			return nil, syscall.ENETUNREACH
		}}
		settings.beforeSequenceSendForTest = func(sequence *UdpSequence) {
			<-sequence.ctx.Done()
		}
		var signalCount atomic.Int64
		buffer := NewUdp4Buffer(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {
			signalCount.Add(1)
		}, settings)
		packet := MessagePoolGet(32)
		udp := &parsedUdp{
			sourceIp:        net.IPv4(192, 0, 2, 2).To4(),
			destinationIp:   net.IPv4(203, 0, 113, 89).To4(),
			ttl:             64,
			sourcePort:      42000,
			destinationPort: 443,
			payload:         packet[:2],
		}
		if success, _ := buffer.send(SourceId(NewId()), protocol.ProvideMode_Public, udp, 0, packet); !success {
			MessagePoolReturn(packet)
		}
		// each flow the datagram opened has failed its dial and exited
		buffer.sequenceWaitGroup.Wait()
		lifecycle := "per-flow"
		if buffer.socketReadPoller != nil {
			lifecycle = "shared"
		}
		if dialCount.Load() != 1 || signalCount.Load() != 1 {
			t.Errorf("%s lifecycle: %d dials and %d dial-failure signals, want 1 each",
				lifecycle, dialCount.Load(), signalCount.Load())
		}
		cancel()
		buffer.waitForLifecycle()
	}
}

// An echo whose new flow fails to open its egress opens it once. The hook
// hands the echo over only once the flow has closed, the order in which the
// send opened a second flow, and a second egress, for the same echo.
func TestIcmpEchoWhoseFlowFailsToOpenOpensOneEgress(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithCancel(t.Context())
	settings := DefaultIcmpBufferSettingsWithBufferSize(1)
	settings.Log = NewNoopLogger()
	var egressCount atomic.Int64
	settings.newEgressForTest = func(context.Context, int, net.IP, *IcmpBufferSettings) (icmpEgress, error) {
		egressCount.Add(1)
		return nil, syscall.ENETUNREACH
	}
	settings.beforeSequenceSendForTest = func(sequence *IcmpSequence) {
		<-sequence.ctx.Done()
	}
	buffer := NewIcmp4Buffer(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, settings)
	packet := MessagePoolGet(32)
	icmp := &parsedIcmp{
		sourceIp:       net.IPv4(192, 0, 2, 2).To4(),
		destinationIp:  net.IPv4(203, 0, 113, 89).To4(),
		echoRequest:    true,
		identifier:     42000,
		sequenceNumber: 1,
		ttl:            64,
		payload:        packet[:4],
	}
	if success, _ := buffer.send(SourceId(NewId()), protocol.ProvideMode_Public, icmp, 0, packet); !success {
		MessagePoolReturn(packet)
	}
	// each flow the echo opened has failed to open its egress and exited
	buffer.sequenceWaitGroup.Wait()
	if egressCount.Load() != 1 {
		t.Errorf("%d egress opens, want 1", egressCount.Load())
	}
	cancel()
	buffer.waitForLifecycle()
}
