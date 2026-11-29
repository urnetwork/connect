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

// An explicit h3 transport on `strategy` whose every carrier is a silent
// socket: each one started is counted in `carrierCount` and its count sent to
// `carriers`. Pre-dial waits under a minute end at once; longer ones, a
// probe's, go to `waits` and end when the test says. A handshake gives up
// after a second, past the first probe timeout (200 ms before any round trip
// is measured), so each attempt is unanswered.
func newQuicHoldTestTransport(
	t *testing.T,
	ctx context.Context,
	strategy *ClientStrategy,
	carrierCount *atomic.Int64,
	carriers chan int64,
	waits chan quicHoldTestWait,
) *PlatformTransport {
	t.Helper()
	settings := testingPlatformTransportSettings()
	// the h3 runner alone: no budget, so no h1 fallback beside it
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
	transport := NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		NewRouteManager(ctx, "quic-hold"),
		"https://platform.quic.example",
		testingFamilyAuth(),
		TransportModeH3,
		settings,
	)
	t.Cleanup(transport.Close)
	return transport
}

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
	newQuicHoldTestTransport(t, ctx, strategy, &carrierCount, carriers, waits)

	// twice the handful the hold allows: more than this with no wait is the
	// stream of carriers the field log shows
	const carrierMax = 8
	timeout := time.After(60 * time.Second)
	for {
		select {
		case n := <-carriers:
			if carrierMax < n {
				t.Fatalf("started %d QUIC carriers on a network that answered none, with no wait between them longer than the reconnect backoff", n)
			}
		case wait := <-waits:
			n := carrierCount.Load()
			if carrierMax < n {
				t.Fatalf("waited %s for a probe only after %d unanswered carriers", wait.delay, n)
			}
			return
		case <-timeout:
			t.Fatalf("no wait for a probe in 60 s; %d unanswered carriers started", carrierCount.Load())
		}
	}
}
