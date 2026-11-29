package connect

// transport_quic_unanswered_test.go -- a platform transport on a network that
// answers no QUIC handshake (quic_unanswered_hold.go).
//
// The field case: on a network that dropped QUIC to the platform's ingress,
// 130 of 136 h3, h3dns and h3dnspump handshakes in 6.4 minutes went unanswered
// ("[c]h3 handshake no response"), and each attempt held its socket and its
// claim on the carrier budget for its whole handshake bound, while extender
// carriers were refused for a full budget. The transports here dial into
// sockets that send every packet and hear nothing, as that network did.

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// A real loopback udp socket whose sends all succeed and reach nobody, so
// every handshake on it goes unanswered. Reads, deadlines and close are the
// socket's own, which quic-go's transport close relies on.
type quicSilentPacketConn struct {
	net.PacketConn
}

func (self *quicSilentPacketConn) WriteTo(packet []byte, addr net.Addr) (int, error) {
	return len(packet), nil
}

func newQuicSilentPacketConn() (net.PacketConn, error) {
	packetConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	return &quicSilentPacketConn{PacketConn: packetConn}, nil
}

// One pre-dial wait of a mode runner (pacingAfterForTest) that the test ends.
type quicHoldTestWait struct {
	delay time.Duration
	end   chan time.Time
}

// A transport of `targetMode` on `strategy` whose every QUIC carrier is a
// silent socket: each one started is counted in `carrierCount` and its count
// sent to `carriers`. Pre-dial waits under a minute end at once; longer ones,
// a probe's, go to `waits` and end when the test says. A handshake gives up
// after a second, past the first probe timeout (200 ms before any round trip
// is measured), so each attempt is unanswered. With no `adjust`, the
// transport has no budget, so an h3 target has no h1 fallback beside it.
func newQuicHoldTestTransport(
	t *testing.T,
	ctx context.Context,
	strategy *ClientStrategy,
	targetMode TransportMode,
	carrierCount *atomic.Int64,
	carriers chan int64,
	waits chan quicHoldTestWait,
	adjust func(settings *PlatformTransportSettings),
) *PlatformTransport {
	t.Helper()
	settings := testingPlatformTransportSettings()
	settings.PlatformTransportBudget = nil
	settings.ReconnectMaxTimeout = 100 * time.Millisecond
	settings.QuicConnectTimeout = 500 * time.Millisecond
	settings.QuicHandshakeTimeout = 500 * time.Millisecond
	settings.H3Port = 4433
	settings.resolveH3AddrsForTest = func(context.Context, string, int) ([]*net.UDPAddr, error) {
		return []*net.UDPAddr{{IP: net.ParseIP("192.0.2.1"), Port: 4433}}, nil
	}
	settings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) {
		n := carrierCount.Add(1)
		select {
		case carriers <- n:
		default:
		}
		return newQuicSilentPacketConn()
	}
	settings.pacingAfterForTest = func(delay time.Duration) <-chan time.Time {
		end := make(chan time.Time, 1)
		if delay < time.Minute {
			end <- time.Now()
			return end
		}
		select {
		case waits <- quicHoldTestWait{delay: delay, end: end}:
		case <-ctx.Done():
		}
		return end
	}
	if adjust != nil {
		adjust(settings)
	}
	transport := NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		NewRouteManager(ctx, "quic-hold"),
		"https://platform.quic.example",
		testingFamilyAuth(),
		targetMode,
		settings,
	)
	t.Cleanup(transport.Close)
	return transport
}

// Twice the handful of unanswered handshakes the hold allows: more QUIC
// carriers than this with no wait between them is the stream the field log
// shows.
const quicHoldTestCarrierMax = 8

// The root cause: on a network that answers no QUIC handshake, the transport
// kept starting QUIC carriers, one after another for as long as it ran, with
// nothing longer than its reconnect backoff between them. It now starts a few,
// sees them go unanswered, and waits at least a minute for a probe before it
// starts another.
func TestPlatformTransportStopsStartingQuicCarriersWhenNoHandshakeIsAnswered(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := NewClientStrategyWithDefaults(ctx)
	t.Cleanup(strategy.Close)
	var carrierCount atomic.Int64
	carriers := make(chan int64, 64)
	waits := make(chan quicHoldTestWait, 4)
	newQuicHoldTestTransport(t, ctx, strategy, TransportModeH3, &carrierCount, carriers, waits, nil)

	timeout := time.After(60 * time.Second)
	for {
		select {
		case n := <-carriers:
			if quicHoldTestCarrierMax < n {
				t.Fatalf("started %d QUIC carriers on a network that answered none, with no wait between them longer than the reconnect backoff", n)
			}
		case wait := <-waits:
			n := carrierCount.Load()
			if quicHoldTestCarrierMax < n {
				t.Fatalf("waited %s for a probe only after %d unanswered carriers", wait.delay, n)
			}
			return
		case <-timeout:
			t.Fatalf("no wait for a probe in 60 s; %d unanswered carriers started", carrierCount.Load())
		}
	}
}

// The same root cause in the budget: an Auto transport kept its optional H3
// lease, the budget the extender carriers' claims are refused for, as long as
// its QUIC carriers went on failing. It now gives the lease back once its
// handshakes go unanswered, and takes it again when a network change makes
// QUIC worth trying.
func TestPlatformTransportGivesBackItsH3LeaseWhenNoHandshakeIsAnswered(t *testing.T) {
	// the transport's QUIC paths are ipv4's alone, whatever the host has
	restore := swapControlFamilyProbe(func(family int) bool { return family == 4 })
	defer restore()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := NewClientStrategyWithDefaults(ctx)
	t.Cleanup(strategy.Close)
	budget := NewPlatformTransportBudget(mib(256), 0)
	var carrierCount atomic.Int64
	carriers := make(chan int64, 64)
	waits := make(chan quicHoldTestWait, 4)
	newQuicHoldTestTransport(t, ctx, strategy, TransportModeAuto, &carrierCount, carriers, waits, func(settings *PlatformTransportSettings) {
		settings.PlatformTransportBudget = budget
		// h3 alone: its lease is the only claim on the budget
		settings.ModePreferences = map[TransportMode]int{TransportModeH3: 1}
	})

	timeout := time.After(60 * time.Second)
	// waits until the budget's use is or is not zero, failing on a stream of
	// carriers meanwhile
	awaitLease := func(leased bool) {
		t.Helper()
		for {
			notify := budget.CapacityNotify()
			if used := budget.Stats().UsedByteCount; (0 < used) == leased {
				return
			}
			select {
			case n := <-carriers:
				if quicHoldTestCarrierMax < n {
					t.Fatalf("started %d QUIC carriers on a network that answered none, and kept the H3 lease (%d bytes in use)", n, budget.Stats().UsedByteCount)
				}
			case <-waits:
			case <-notify:
			case <-timeout:
				t.Fatalf("budget in use %d after 60 s and %d carriers, want leased %t", budget.Stats().UsedByteCount, carrierCount.Load(), leased)
			}
		}
	}
	awaitLease(true)
	awaitLease(false)
	if n := carrierCount.Load(); quicHoldTestCarrierMax < n {
		t.Fatalf("gave the lease back only after %d unanswered carriers", n)
	}
	// a network change: QUIC is worth trying again, with the lease
	NetworkChanged()
	awaitLease(true)
}
