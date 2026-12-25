// The DATAGRAM reader of a platform H3 connection waits for room in its route
// (offerReceive), where it dropped. Every test runs on the in-memory network
// and virtual clock of h3_failure_fixture_test.go, with a client that stands
// still while the platform sends.
package connect

import (
	"context"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
)

// The queues between quic-go's packet loop and the client, for a client with a
// memory target and one without.
var h3DatagramWaitCases = []struct {
	what      string
	configure func(settings *PlatformTransportSettings)
	// the route's depth and the length of quic-go's receive queue
	routeCount int
	quicCount  int
}{
	{
		what:       "a memory target of 32 MiB",
		configure:  func(settings *PlatformTransportSettings) { applyPlatformH3MemoryPolicy(settings, mib(32)) },
		routeCount: 4,
		quicCount:  32,
	},
	{
		what:       "no memory target",
		configure:  func(*PlatformTransportSettings) {},
		routeCount: 32,
		quicCount:  128,
	},
}

// Runs one bubble for each case, with a connected carrier.
func h3DatagramWaitTest(t *testing.T, run func(
	t *testing.T,
	what string,
	routeCount int,
	quicCount int,
	network *h3FakeNetwork,
	peer *h3FakePeer,
	fixture *h3FailureFixture,
)) {
	t.Helper()
	for _, c := range h3DatagramWaitCases {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			peer := newH3FakePeer(t, network, authority, h3FakePeerConfig{})
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, c.configure)
			if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
				t.Fatalf("%s: the carrier did not connect", c.what)
			}
			run(t, c.what, c.routeCount, c.quicCount, network, peer, fixture)
		})
	}
}

// The platform's side of a connection's DATAGRAM lane, which numbers its
// messages.
func h3DatagramWaitFragmenter(t *testing.T) *H3DatagramFragmenter {
	t.Helper()
	fragmenter, err := NewH3DatagramFragmenter(DefaultH3DatagramSettings(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return fragmenter
}

// Sends messages of the size to the client, each in one DATAGRAM, and lets
// them arrive.
func h3DatagramWaitSend(t *testing.T, fragmenter *H3DatagramFragmenter, conn *quic.Conn, count int, byteCount int) {
	t.Helper()
	for range count {
		message := MessagePoolGet(byteCount)
		fragmentCount, err := fragmenter.Send(message, int(H3InitialPacketByteCount)-64, conn.SendDatagram)
		MessagePoolReturn(message)
		if err != nil || fragmentCount != 1 {
			t.Fatalf("a %d byte message went out in %d DATAGRAMs: %v", byteCount, fragmentCount, err)
		}
	}
	time.Sleep(time.Second)
	synctest.Wait()
}

// A burst of DATAGRAMs longer than the route, for a client that comes to read
// it late, arrives whole: what the route has no room for waits in quic-go's
// receive queue behind the reader. Before, the reader dropped it, so a client
// with a memory target got the first few packets of a burst.
func TestH3DatagramBurstWaitsForALateReader(t *testing.T) {
	h3DatagramWaitTest(t, func(t *testing.T, what string, routeCount int, quicCount int, _ *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
		conn, _ := peer.last()
		release := fixture.standStill()
		burst := routeCount + quicCount/2
		h3DatagramWaitSend(t, h3DatagramWaitFragmenter(t), conn, burst, 900)
		if got := fixture.received.Load(); got != 0 {
			t.Fatalf("%s: a client that stands still read %d messages", what, got)
		}
		release()
		time.Sleep(time.Second)
		synctest.Wait()
		if got := fixture.received.Load(); got != int64(burst) {
			t.Errorf("%s: %d of %d messages of the burst arrived", what, got, burst)
		}
		stats := fixture.transport.ReceiveStats().H3
		if stats.QueueDropMessageCount != 0 || stats.QueueBackpressureMessageCount == 0 {
			t.Errorf("%s: receive stats %+v, want waits and no drop", what, stats)
		}
	})
}

// A client that stands still for minutes costs the newest DATAGRAMs beyond
// quic-go's receive queue, counted as they are dropped, and nothing else: the
// connection lives, messages cross it both ways on the stream and as DATAGRAMs
// to the platform, and what the queues hold arrives once the client reads
// again.
func TestH3DatagramStandstillEndsInTheQuicQueue(t *testing.T) {
	h3DatagramWaitTest(t, func(t *testing.T, what string, routeCount int, quicCount int, _ *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
		const dropped = 50
		conn, stream := peer.last()
		fragmenter := h3DatagramWaitFragmenter(t)
		release := fixture.standStill()
		// the client's one, the route's, the reader's one, and quic-go's
		held := 1 + routeCount + 1 + quicCount
		h3DatagramWaitSend(t, fragmenter, conn, held+dropped, 900)
		stats := fixture.transport.ReceiveStats().H3
		if stats.QueueDropMessageCount != dropped || stats.QueueDropByteCount != dropped*(900+H3DatagramHeaderByteCount) {
			t.Errorf("%s: counted %d drops of %d bytes during the standstill, want %d DATAGRAMs of a 900 byte message", what, stats.QueueDropMessageCount, stats.QueueDropByteCount, dropped)
		}

		// the stream lane, read past the client
		var streamRoute Route
		for _, route := range fixture.reader.GetActiveRoutes() {
			if cap(route) == 0 {
				streamRoute = route
			}
		}
		if streamRoute == nil {
			t.Fatalf("%s: no stream route", what)
		}
		sent := peer.readCount()
		for minute := range 5 {
			time.Sleep(time.Minute)
			go peer.write(stream, make([]byte, 100))
			select {
			case message := <-streamRoute:
				MessagePoolReturn(message)
			case <-time.After(time.Second):
				t.Errorf("%s: minute %d: a stream message waited behind the DATAGRAMs", what, minute)
			}
			if !fixture.offer(100) || !fixture.offer(4000) {
				t.Errorf("%s: minute %d: the client could not send", what, minute)
			}
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := peer.readCount() - sent; got != 10 {
			t.Errorf("%s: the platform read %d of the 10 messages sent during the standstill", what, got)
		}
		if fixture.publishCount.Load() != 1 || fixture.withdrawCount.Load() != 0 || peer.acceptCount.Load() != 1 {
			t.Errorf("%s: published %d, withdrawn %d, accepted %d, want the one connection", what, fixture.publishCount.Load(), fixture.withdrawCount.Load(), peer.acceptCount.Load())
		}

		release()
		time.Sleep(time.Second)
		synctest.Wait()
		if got := fixture.received.Load(); got != int64(held) {
			t.Errorf("%s: %d messages arrived after the standstill, want the %d the queues hold", what, got, held)
		}
		h3DatagramWaitSend(t, fragmenter, conn, 1, 900)
		if got := fixture.received.Load(); got != int64(held)+1 {
			t.Errorf("%s: a message after the standstill did not arrive", what)
		}
		if got := fixture.transport.ReceiveStats().H3.QueueDropMessageCount; got != dropped {
			t.Errorf("%s: %d drops counted in the end, want %d", what, got, dropped)
		}
	})
}

// The wait ends with its connection, whoever ends that: the platform's close
// reaches a client whose readers are both held within the path's latency, a
// silent path ends it as it ends any other, and the client's own close and
// network change end it at once. No worker and no claim is left.
func TestH3DatagramWaitEndsWithTheConnection(t *testing.T) {
	for _, c := range []struct {
		what string
		end  func(network *h3FakeNetwork, conn *quic.Conn, fixture *h3FailureFixture)
		// how long the end may take to withdraw the carrier
		within func(settings *PlatformTransportSettings) time.Duration
	}{
		{
			what:   "the platform closes",
			end:    func(_ *h3FakeNetwork, conn *quic.Conn, _ *h3FailureFixture) { conn.CloseWithError(0, "") },
			within: func(*PlatformTransportSettings) time.Duration { return 2 * h3FailureLatency },
		},
		{
			what: "the path goes silent",
			end: func(network *h3FakeNetwork, _ *quic.Conn, _ *h3FailureFixture) {
				network.setRule(func(h3FakePacket) bool { return false })
			},
			within: func(settings *PlatformTransportSettings) time.Duration {
				return settings.PingTimeout + newPlatformQuicConfig(settings, 1).MaxIdleTimeout
			},
		},
		{
			what:   "the network changes",
			end:    func(_ *h3FakeNetwork, _ *quic.Conn, fixture *h3FailureFixture) { fixture.transport.Kick() },
			within: func(*PlatformTransportSettings) time.Duration { return 0 },
		},
		{
			what:   "the transport closes",
			end:    func(_ *h3FakeNetwork, _ *quic.Conn, fixture *h3FailureFixture) { fixture.transport.Close() },
			within: func(*PlatformTransportSettings) time.Duration { return 0 },
		},
	} {
		h3DatagramWaitTest(t, func(t *testing.T, what string, routeCount int, quicCount int, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
			conn, stream := peer.last()
			release := fixture.standStill()
			defer release()
			h3DatagramWaitSend(t, h3DatagramWaitFragmenter(t), conn, 1+routeCount+1+quicCount, 900)
			// and the stream reader is held too
			if err := peer.write(stream, make([]byte, 100)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if stats := fixture.transport.ReceiveStats().H3; stats.QueueBackpressureMessageCount != 2 {
				t.Fatalf("%s, %s: receive stats %+v, want both readers waiting", what, c.what, stats)
			}

			ended := time.Now()
			c.end(network, conn, fixture)
			within := c.within(fixture.settings)
			if took := fixture.waitFor(within+time.Second, func() bool { return fixture.withdrawCount.Load() == 1 }); took < 0 {
				t.Errorf("%s, %s: the carrier was still up %s later", what, c.what, time.Since(ended))
			} else if within < took {
				t.Errorf("%s, %s: the carrier ended after %s, want at most %s", what, c.what, took, within)
			}

			closed := time.Now()
			if err := fixture.transport.CloseAndWait(context.Background()); err != nil {
				t.Error(err)
			}
			if took := time.Since(closed); 0 < took {
				t.Errorf("%s, %s: the transport's workers ended %s after its close", what, c.what, took)
			}
			if stats := fixture.settings.PlatformTransportBudget.Stats(); stats.UsedByteCount != 0 || stats.UsedTransportCount != 0 {
				t.Errorf("%s, %s: the closed transport keeps a claim: %+v", what, c.what, stats)
			}
		})
	}
}
