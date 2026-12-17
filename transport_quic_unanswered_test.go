package connect

// transport_quic_unanswered_test.go -- a platform transport on a network that
// answers no QUIC handshake (quic_unanswered_hold.go).
//
// The field case: on a network that dropped QUIC to the platform's ingress,
// 130 of 136 h3, h3dns and h3dnspump handshakes in 6.4 minutes went unanswered
// ("[c]h3 handshake no response"), and each attempt held its socket and its
// claim on the carrier budget for its whole handshake bound, while extender
// carriers were refused for a full budget. The transports here dial into
// sockets that send every packet and hear nothing, as that network did. They
// are Auto transports that offer h1 beside their QUIC mode, as a transport the
// network can hold does, and their h1 is refused on the host, so what carries
// is what a test notes among the strategy's carriers, as another transport of
// the strategy carrying would (noteQuicHoldTestCarrier).

import (
	"context"
	"errors"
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

// A strategy whose h1 is refused on the host at once, with no lookup and no
// extender, so a transport's h1 never carries. `adjust` may change the
// settings first.
func newQuicHoldTestStrategy(ctx context.Context, adjust func(settings *ClientStrategySettings)) *ClientStrategy {
	settings := DefaultClientStrategySettings()
	settings.EnableResilient = false
	settings.ExtenderConfigs = nil
	settings.DnsTlds = nil
	settings.InternalDohDomains = nil
	settings.MinNextConnectDelay = 0
	settings.MaxNextConnectDelay = 0
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("synthetic: connection refused")
		},
	}
	if adjust != nil {
		adjust(settings)
	}
	return NewClientStrategy(ctx, settings)
}

// The modes of a test transport: h1 first, as by default, so that an h1
// carrier lets the hold refuse the paths of its QUIC mode, ranked second.
func quicHoldTestModes(mode TransportMode) map[TransportMode]int {
	return map[TransportMode]int{TransportModeH1: 1, mode: 2}
}

// Notes an h1 connection of the strategy's network that has carried for an
// hour, as another transport of the strategy would report it, and returns the
// token that ends it.
func noteQuicHoldTestCarrier(strategy *ClientStrategy) uint64 {
	return strategy.h3PathHold.noteCarrierUp(
		h3PathHoldKey{mode: TransportModeH1},
		strategy.h3PathHold.generation(),
		time.Now().Add(-time.Hour),
	)
}

// The root cause: on a network that answers no QUIC handshake, while another
// carrier carried, the transport kept starting QUIC carriers, one after
// another for as long as it ran, with nothing longer than its reconnect
// backoff between them. It now starts a few, sees them go unanswered, and
// waits at least a minute for a probe before it starts another.
func TestPlatformTransportStopsStartingQuicCarriersWhenNoHandshakeIsAnswered(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := newQuicHoldTestStrategy(ctx, nil)
	t.Cleanup(strategy.Close)
	noteQuicHoldTestCarrier(strategy)
	var carrierCount atomic.Int64
	carriers := make(chan int64, 64)
	waits := make(chan quicHoldTestWait, 4)
	newQuicHoldTestTransport(t, ctx, strategy, TransportModeAuto, &carrierCount, carriers, waits, func(settings *PlatformTransportSettings) {
		settings.ModePreferences = quicHoldTestModes(TransportModeH3)
	})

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
// its QUIC carriers went on failing while another carrier carried. It now
// gives the lease back once its handshakes go unanswered, and takes it again
// when a network change makes QUIC worth trying, which also forgets what
// carried.
func TestPlatformTransportGivesBackItsH3LeaseWhenNoHandshakeIsAnswered(t *testing.T) {
	// the transport's QUIC paths are ipv4's alone, whatever the host has
	restore := swapControlFamilyProbe(func(family int) bool { return family == 4 })
	defer restore()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := newQuicHoldTestStrategy(ctx, nil)
	t.Cleanup(strategy.Close)
	noteQuicHoldTestCarrier(strategy)
	budget := NewPlatformTransportBudget(mib(256), 0)
	var carrierCount atomic.Int64
	carriers := make(chan int64, 64)
	waits := make(chan quicHoldTestWait, 4)
	transport := newQuicHoldTestTransport(t, ctx, strategy, TransportModeAuto, &carrierCount, carriers, waits, func(settings *PlatformTransportSettings) {
		settings.PlatformTransportBudget = budget
		settings.ModePreferences = quicHoldTestModes(TransportModeH3)
	})

	timeout := time.After(60 * time.Second)
	// waits until the H3 lease is or is not held, failing on a stream of
	// carriers meanwhile
	awaitLease := func(leased bool) {
		t.Helper()
		for {
			notify := budget.CapacityNotify()
			if transport.h3BudgetReservation.IsAcquired() == leased {
				return
			}
			select {
			case n := <-carriers:
				if quicHoldTestCarrierMax < n {
					t.Fatalf("started %d QUIC carriers on a network that answered none, and kept the H3 lease", n)
				}
			case <-waits:
			case <-notify:
			case <-timeout:
				t.Fatalf("H3 lease held %t after 60 s and %d carriers, want %t", transport.h3BudgetReservation.IsAcquired(), carrierCount.Load(), leased)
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

// The hold holds only while another carrier carries, for a plain path (h3) and
// a dns path (h3dns). On a network that answers none of a mode's handshakes,
// while nothing else carries, its carriers keep starting at the transport's
// reconnect pace, as QUIC may be all that network gives, like the dns-only
// networks of transport_dns_carrier_failure_test.go. Once another carrier
// carries, the transport waits for a probe; when that carrier stops, it starts
// carriers again at once, its probe still an hour off.
func TestPlatformTransportHoldsQuicOnlyWhileAnotherCarrierCarries(t *testing.T) {
	// the transport's QUIC paths are ipv4's alone, whatever the host has
	restore := swapControlFamilyProbe(func(family int) bool { return family == 4 })
	defer restore()
	for _, c := range []struct {
		mode TransportMode
		// the dns carrier dials alt's whodis ports, named by an address so
		// that no lookup stands between it and its sockets
		altUrl string
	}{
		{mode: TransportModeH3},
		{mode: TransportModeH3Dns, altUrl: "https://192.0.2.1:4433"},
	} {
		mode := c.mode
		func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			strategy := newQuicHoldTestStrategy(ctx, func(settings *ClientStrategySettings) {
				settings.QuicUnansweredHandshakeCount = 2
				settings.QuicUnansweredProbeTimeout = time.Hour
				settings.QuicUnansweredProbeMaxTimeout = time.Hour
			})
			defer strategy.Close()
			var carrierCount atomic.Int64
			carriers := make(chan int64, 256)
			waits := make(chan quicHoldTestWait, 64)
			transport := newQuicHoldTestTransport(t, ctx, strategy, TransportModeAuto, &carrierCount, carriers, waits, func(settings *PlatformTransportSettings) {
				settings.ModePreferences = quicHoldTestModes(mode)
				settings.AltUrl = c.altUrl
			})
			defer transport.Close()

			timeout := time.After(60 * time.Second)
			// nothing else carries: more carriers than hold the path start,
			// with no wait for a probe
			for carrierCount.Load() < quicHoldTestCarrierMax {
				select {
				case <-carriers:
				case wait := <-waits:
					t.Fatalf("%s: waited %s for a probe after %d carriers with nothing else carrying", mode, wait.delay, carrierCount.Load())
				case <-timeout:
					t.Fatalf("%s: %d carriers in 60 s with nothing else carrying", mode, carrierCount.Load())
				}
			}
			if !strategy.quicHold().holding() {
				t.Fatalf("%s: no path held after %d unanswered carriers", mode, carrierCount.Load())
			}

			// another carrier carries: the transport waits for its probe
			token := noteQuicHoldTestCarrier(strategy)
			select {
			case <-waits:
			case <-timeout:
				t.Fatalf("%s: no wait for a probe in 60 s beside a carrier; %d carriers started", mode, carrierCount.Load())
			}
			for drained := false; !drained; {
				select {
				case <-carriers:
				default:
					drained = true
				}
			}

			// the carrier stops: a carrier starts again, with the probe's wait
			// never ended
			strategy.h3PathHold.noteCarrierDown(token, false, time.Now())
			select {
			case <-carriers:
			case <-timeout:
				t.Fatalf("%s: no carrier in 60 s after the other carrier stopped", mode)
			}
		}()
	}
}
