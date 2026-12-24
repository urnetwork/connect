package connect

// A UDP flow's claim (ip_nat_memory.go natUdpFlowMemoryByteCount): its own
// state on the shared readers, and its opener's stack while its socket opens,
// grown to the portable reader and send loop's cost, their goroutines' stacks
// among it, when the flow falls back to them.

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A nat whose UDP flows would run on the shared readers, dialing upstreams
// that have no pollable descriptor (net.Pipe), so each flow falls back to its
// own reader and send loop. Each socket a flow opens reports the bytes the
// flow's claim holds then on opens; each datagram an upstream reads, on
// written; each packet's disposition on processed.
func newNatUdpFlowClaimTestNat(t *testing.T, ctx context.Context, budget *TransferMemoryBudget) (nat *LocalUserNat, opens chan ByteCount, written chan struct{}, processed chan struct{}) {
	t.Helper()
	settings := DefaultLocalUserNatSettings()
	settings.Log = NewNoopLogger()
	settings.MemoryBudget = budget
	settings.UdpBufferSettings.SocketReadShardCount = 2
	settings.UdpBufferSettings.SharedSocketLifecycle = true
	written = make(chan struct{}, 4)
	settings.UdpBufferSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			local, remote := net.Pipe()
			go func() {
				buffer := make([]byte, 2048)
				for {
					if _, err := remote.Read(buffer); err != nil {
						return
					}
					written <- struct{}{}
				}
			}()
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
	return nat, opens, written, processed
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

func natUdpFlowClaimTestEventually(t *testing.T, ctx context.Context, what string, done func() bool) {
	t.Helper()
	for !done() {
		select {
		case <-ctx.Done():
			t.Fatalf("%s did not happen: %v", what, ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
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

// A flow on the shared readers claims its own state alone, and its opener's
// stack while its socket opens: the readers' buffers and workers are the
// nat's, and the packets it reads are charged where they are queued. One
// whose socket the readers cannot take runs its own reader and send loop on
// that socket, its claim grown to theirs, its two goroutines' stacks among
// it, before it starts them; it opens no second socket.
func TestNatUdpFlowOnItsOwnReaderGrowsItsClaim(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	budget := NewTransferMemoryBudget(mib(1))
	nat, opens, written, processed := newNatUdpFlowClaimTestNat(t, ctx, budget)
	udp := nat.settings.UdpBufferSettings
	sharedBytes := natUdpFlowMemoryByteCount(udp)
	openerBytes := natUdpFlowOpenerMemoryByteCount(udp)
	fallbackBytes := natUdpFallbackFlowMemoryByteCount(udp)
	if sharedBytes != udp.FlowMemoryByteCount {
		t.Fatalf("a flow on the shared readers claims %d, want its own state's %d", sharedBytes, udp.FlowMemoryByteCount)
	}
	if openerBytes != udp.FlowStackByteCount/2 {
		t.Fatalf("a flow's opener claims %d, want one of its two goroutines' stacks, %d", openerBytes, udp.FlowStackByteCount/2)
	}
	if fallbackBytes < sharedBytes+udp.FlowStackByteCount+ByteCount(udp.ReadBufferByteCount) {
		t.Fatalf("a flow on its own reader claims %d, short of its state, stacks and read buffer", fallbackBytes)
	}

	packet := natUdpFlowClaimTestDatagram()
	if !nat.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, packet, time.Second) {
		MessagePoolReturn(packet)
		t.Fatal("the nat refused the datagram")
	}
	if claim := natUdpFlowClaimTestWait(t, ctx, opens, "the flow's socket's open"); claim != sharedBytes+openerBytes {
		t.Fatalf("the flow opened its socket with a claim of %d, want %d and its opener's %d", claim, sharedBytes, openerBytes)
	}
	natUdpFlowClaimTestWait(t, ctx, processed, "the datagram's disposition")
	natUdpFlowClaimTestWait(t, ctx, written, "the datagram's write")
	// the send loop gives back the datagram's charges after its write
	natUdpFlowClaimTestEventually(t, ctx, "the claim's growth to the portable loop's", func() bool {
		return budget.UsedByteCount() == natMemoryFixedBytes+fallbackBytes
	})
	select {
	case claim := <-opens:
		t.Fatalf("the flow opened a second socket with a claim of %d", claim)
	default:
	}
}

// A flow whose fallback the ledger refuses ends before it starts a worker: its
// held datagram is dropped, never written, its claim given back, no socket of
// its own opens, and the nat counts the refusal. It was a flow while its
// socket opened.
func TestNatUdpFlowOnItsOwnReaderRefusedByTheLedgerEnds(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	budget := NewTransferMemoryBudget(mib(1))
	nat, opens, written, processed := newNatUdpFlowClaimTestNat(t, ctx, budget)
	udp := nat.settings.UdpBufferSettings
	packet := natUdpFlowClaimTestDatagram()
	// room for the datagram and the nat's handling of it, the shared claim
	// and the opener's, a byte short of the fallback's beside the progress
	// room a flow's claim leaves free
	fill := budget.Available() - natPacketMemoryByteCount(packet) -
		natUdpFallbackFlowMemoryByteCount(udp) - natFlowProgressByteCount(udp.Mtu) + 1
	if !budget.TryReserve(fill) {
		t.Fatal("could not fill the ledger")
	}
	defer budget.Release(fill)
	refusedBefore := nat.FlowStats()

	if !nat.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, packet, time.Second) {
		MessagePoolReturn(packet)
		t.Fatal("the nat refused the datagram at its queue")
	}
	natUdpFlowClaimTestWait(t, ctx, opens, "the flow's socket's open")
	natUdpFlowClaimTestWait(t, ctx, processed, "the datagram's disposition")
	natUdpFlowClaimTestEventually(t, ctx, "the refused flow's end", func() bool {
		return budget.UsedByteCount() == natMemoryFixedBytes+fill && nat.FlowStats().UdpFlowCount == 0
	})
	select {
	case claim := <-opens:
		t.Fatalf("a refused flow opened its own socket with a claim of %d", claim)
	case <-written:
		t.Fatal("a refused flow wrote its datagram")
	default:
	}
	if stats := nat.FlowStats(); stats.UdpPeakFlowCount != 1 || stats.UdpFlowLedgerRefusalCount != refusedBefore.UdpFlowLedgerRefusalCount+1 {
		t.Fatalf("after the refusal: a peak of %d flows and %d ledger refusals, want one and one more than %d",
			stats.UdpPeakFlowCount, stats.UdpFlowLedgerRefusalCount, refusedBefore.UdpFlowLedgerRefusalCount)
	}
}
