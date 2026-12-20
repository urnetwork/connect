package connect

// A UDP flow's claim (ip_nat_memory.go natUdpFlowMemoryByteCount): its own
// state on the shared readers, grown to the portable reader and send loop's
// cost, their goroutines' stacks among it, when the flow falls back to them.

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A nat whose UDP flows would run on the shared readers, dialing upstreams
// that have no pollable descriptor (net.Pipe), so each flow falls back to its
// own reader and send loop. Each socket a flow opens reports the bytes the
// flow's claim holds then on opens; each packet's disposition on processed.
func newNatUdpFlowClaimTestNat(t *testing.T, ctx context.Context, budget *TransferMemoryBudget) (nat *LocalUserNat, opens chan ByteCount, processed chan struct{}) {
	t.Helper()
	settings := DefaultLocalUserNatSettings()
	settings.Log = NewNoopLogger()
	settings.MemoryBudget = budget
	settings.UdpBufferSettings.SocketReadShardCount = 2
	settings.UdpBufferSettings.SharedSocketLifecycle = true
	settings.UdpBufferSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			local, remote := net.Pipe()
			go io.Copy(io.Discard, remote)
			return local, nil
		},
	}
	opens = make(chan ByteCount, 4)
	settings.UdpBufferSettings.afterSocketOpenForTest = func(sequence *UdpSequence, socket net.Conn) {
		opens <- sequence.memory.bytes
	}
	nat, err := TryNewLocalUserNat(ctx, "udp-flow-claim", settings)
	if err != nil {
		t.Fatal(err)
	}
	processed = make(chan struct{}, 4)
	nat.afterSendPacketForTest = func() { processed <- struct{}{} }
	t.Cleanup(func() {
		if err := nat.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
		if stats := budget.Stats(); stats.UsedByteCount != 0 || stats.ReservedByteCount != stats.ReleasedByteCount {
			t.Errorf("the nat's claims did not balance: %+v", stats)
		}
	})
	return nat, opens, processed
}

// A datagram that opens a flow from source port 10000.
func natUdpFlowClaimTestDatagram() []byte {
	return MessagePoolCopy(ipOosUdpPacket(&IpPath{
		Version:         4,
		Protocol:        IpProtocolUdp,
		SourceIp:        net.IPv4(192, 0, 2, 10).To4(),
		SourcePort:      10000,
		DestinationIp:   net.IPv4(203, 0, 113, 1).To4(),
		DestinationPort: 443,
	}, []byte("ping")))
}

func natUdpFlowClaimTestWait[T any](t *testing.T, ctx context.Context, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-ctx.Done():
		t.Fatalf("%s did not arrive: %v", what, ctx.Err())
		var zero T
		return zero
	}
}

// A flow on the shared readers claims its own state alone: the readers'
// buffers and workers are the nat's, and the packets it reads are charged
// where they are queued. One that falls back to its own reader and send loop
// grows its claim to theirs, its two goroutines' stacks among it, before it
// starts them.
func TestNatUdpFlowOnItsOwnReaderGrowsItsClaim(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	budget := NewTransferMemoryBudget(mib(1))
	nat, opens, processed := newNatUdpFlowClaimTestNat(t, ctx, budget)
	udp := nat.settings.UdpBufferSettings
	sharedBytes := natUdpFlowMemoryByteCount(udp)
	fallbackBytes := natUdpFallbackFlowMemoryByteCount(udp)
	if sharedBytes != udp.FlowMemoryByteCount {
		t.Fatalf("a flow on the shared readers claims %d, want its own state's %d", sharedBytes, udp.FlowMemoryByteCount)
	}
	if fallbackBytes < sharedBytes+udp.FlowStackByteCount+ByteCount(udp.ReadBufferByteCount) {
		t.Fatalf("a flow on its own reader claims %d, short of its state, stacks and read buffer", fallbackBytes)
	}

	packet := natUdpFlowClaimTestDatagram()
	if !nat.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, packet, time.Second) {
		MessagePoolReturn(packet)
		t.Fatal("the nat refused the datagram")
	}
	// the socket the shared readers could not take, then the flow's own
	if claim := natUdpFlowClaimTestWait(t, ctx, opens, "the shared socket's open"); claim != sharedBytes {
		t.Fatalf("the flow opened its shared socket with a claim of %d, want %d", claim, sharedBytes)
	}
	if claim := natUdpFlowClaimTestWait(t, ctx, opens, "the flow's own socket's open"); claim != fallbackBytes {
		t.Fatalf("the flow opened its own socket with a claim of %d, want %d", claim, fallbackBytes)
	}
	natUdpFlowClaimTestWait(t, ctx, processed, "the datagram's disposition")
}

// A flow whose fallback the ledger refuses ends before it starts a worker or
// is indexed: its datagram is refused, its claim given back, no socket of its
// own opens, and the nat never counts it a flow.
func TestNatUdpFlowOnItsOwnReaderRefusedByTheLedgerEnds(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	budget := NewTransferMemoryBudget(mib(1))
	nat, opens, processed := newNatUdpFlowClaimTestNat(t, ctx, budget)
	udp := nat.settings.UdpBufferSettings
	packet := natUdpFlowClaimTestDatagram()
	// room for the datagram, the nat's handling of it and the shared claim,
	// a byte short of the fallback's
	fill := budget.Available() - natUdpFallbackFlowMemoryByteCount(udp) - natPacketMemoryByteCount(packet) + 1
	if !budget.TryReserve(fill) {
		t.Fatal("could not fill the ledger")
	}
	defer budget.Release(fill)
	refusedBefore := nat.FlowStats()

	if !nat.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, packet, time.Second) {
		MessagePoolReturn(packet)
		t.Fatal("the nat refused the datagram at its queue")
	}
	natUdpFlowClaimTestWait(t, ctx, opens, "the shared socket's open")
	natUdpFlowClaimTestWait(t, ctx, processed, "the datagram's disposition")
	select {
	case claim := <-opens:
		t.Fatalf("a refused flow opened its own socket with a claim of %d", claim)
	default:
	}
	if used := budget.UsedByteCount(); used != natMemoryFixedBytes+fill {
		t.Fatalf("the ledger holds %d after the refusal, want the nat's fixed %d and the fill", used-fill, natMemoryFixedBytes)
	}
	if stats := nat.FlowStats(); stats.UdpFlowCount != 0 || stats.UdpPeakFlowCount != 0 || stats.UdpFlowLedgerRefusalCount != refusedBefore.UdpFlowLedgerRefusalCount+1 {
		t.Fatalf("after the refusal: %d flows, a peak of %d and %d ledger refusals, want none, none and one more than %d",
			stats.UdpFlowCount, stats.UdpPeakFlowCount, stats.UdpFlowLedgerRefusalCount, refusedBefore.UdpFlowLedgerRefusalCount)
	}
}
