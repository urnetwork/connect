// What a platform H3 dial does when a step of it fails: no answer, a refused
// send, a TLS or version the two ends don't share, a Retry, a lost datagram of
// any flight, a close or silence where the auth answer belongs, a rejected
// 0-RTT ticket, and a cancel in each phase. Every test runs on the in-memory
// network and virtual clock of h3_failure_fixture_test.go.
package connect

import (
	"context"
	"crypto/tls"
	"net"
	"net/netip"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
)

// Runs one bubble with a network and its authority.
func h3FailureTest(t *testing.T, run func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority)) {
	t.Helper()
	// the pool's lazy parts belong to no bubble
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		network := newH3FakeNetwork(t)
		run(t, network, newH3FailureAuthority(t))
	})
}

// The waits between consecutive failed dials, each of which took at most
// dialTook: the first within the reconnect timeout of the dial's start, fully
// jittered, or none once the dial outlasted it, then half to all of 5 s
// doubling to 60 s.
func h3FailureExpectBackoff(t *testing.T, what string, times []time.Time, dialTook time.Duration) {
	t.Helper()
	if len(times) < 4 {
		t.Errorf("%s: %d dials", what, len(times))
		return
	}
	backoff := 5 * time.Second
	for i := 1; i < len(times); i += 1 {
		least, most := time.Duration(0), max(5*time.Second, dialTook)
		if 1 < i {
			least, most = backoff/2, backoff+dialTook
			backoff = min(2*backoff, time.Minute)
		}
		if got := times[i].Sub(times[i-1]); got < least || most < got {
			t.Errorf("%s: dial %d came %s after the one before, want %s to %s", what, i, got, least, most)
		}
	}
}

// The control of every other H3 failure test: on a healthy path the carrier is
// published two round trips after its dial, over one socket.
func TestH3DialConnectsOnAHealthyPath(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		peer := newH3FakePeer(t, network, authority, h3FakePeerConfig{})
		fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
		took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 })
		if took != 4*h3FailureLatency {
			t.Fatalf("published after %s, want %s", took, 4*h3FailureLatency)
		}
		sockets, _ := network.clientSocketsMade()
		if len(sockets) != 1 || peer.authCount.Load() != 1 {
			t.Fatalf("sockets = %d, auth frames = %d, want one of each", len(sockets), peer.authCount.Load())
		}
	})
}

// A path that answers nothing ends each dial at the handshake timeout, with
// its socket closed, and the dials that follow back off: at once after the
// first failure, whose timeout outlasted the reconnect wait, then 5 s doubling
// to 60 s. The H3 dial that finds the path healthy again connects.
func TestH3DialUnansweredEndsAtTheHandshakeTimeoutAndBacksOff(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		newH3FakePeer(t, network, authority, h3FakePeerConfig{})
		network.setRule(func(h3FakePacket) bool { return false })
		start := time.Now()
		fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		sockets, times := network.clientSocketsMade()
		h3FailureExpectBackoff(t, "unanswered", times, 30*time.Second)
		if got := times[1].Sub(start); got != 30*time.Second {
			t.Errorf("dial 1 at %s, want the handshake timeout, 30s", got)
		}
		for i, socket := range sockets[:len(sockets)-1] {
			if !socket.isClosed() {
				t.Errorf("socket %d of a failed dial is open", i)
			}
		}
		if fixture.publishCount.Load() != 0 {
			t.Fatalf("published over a dead path")
		}
		network.setRule(nil)
		if took := fixture.waitFor(2*time.Minute, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
			t.Fatalf("did not connect once the path answered")
		}
	})
}

// A host that can't send to a candidate, as an IPv4-only or an IPv6-only host
// to the other family's, fails that candidate at once, and the next is dialed
// without its Happy Eyeballs delay.
func TestH3DialFailsARefusedSendAtOnce(t *testing.T) {
	for _, c := range []struct {
		candidates []netip.AddrPort
		sockets    int
	}{
		{candidates: []netip.AddrPort{h3FailurePlatformV6, h3FailurePlatformV4}, sockets: 2},
		{candidates: []netip.AddrPort{h3FailurePlatformV4, h3FailurePlatformV6}, sockets: 2},
	} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			for _, candidate := range c.candidates {
				newH3FakePeer(t, network, authority, h3FakePeerConfig{addr: candidate})
			}
			network.setWriteErr(func(platform netip.AddrPort) error {
				if platform == c.candidates[0] {
					return &net.OpError{Op: "write", Net: "udp", Err: syscall.ENETUNREACH}
				}
				return nil
			})
			fixture := newH3FailureFixture(t, network, authority, c.candidates)
			took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 })
			if took != 4*h3FailureLatency {
				t.Errorf("%v: published after %s, want %s", c.candidates, took, 4*h3FailureLatency)
			}
			sockets, _ := network.clientSocketsMade()
			if len(sockets) != c.sockets || !sockets[0].isClosed() {
				t.Errorf("%v: sockets = %d, want two with the first closed", c.candidates, len(sockets))
			}
		})
	}
}

// With every candidate's send refused the dial fails at once, not at the
// handshake timeout.
func TestH3DialFailsWhenEverySendIsRefused(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		newH3FakePeer(t, network, authority, h3FakePeerConfig{})
		network.setWriteErr(func(netip.AddrPort) error {
			return &net.OpError{Op: "write", Net: "udp", Err: syscall.ENETUNREACH}
		})
		fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV6, h3FailurePlatformV4})
		// no time passes: the next dial's wait, however short, has not begun
		synctest.Wait()
		sockets, _ := network.clientSocketsMade()
		if len(sockets) != 2 {
			t.Fatalf("sockets = %d, want one for each candidate", len(sockets))
		}
		for i, socket := range sockets {
			if !socket.isClosed() {
				t.Errorf("socket %d is open after its send was refused", i)
			}
		}
		network.setWriteErr(nil)
		if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
			t.Fatalf("did not connect once the host had a route")
		}
	})
}

// A dead family costs its Happy Eyeballs delay, whichever family it is, and a
// healthy first candidate opens no second socket.
func TestH3DialOneDeadFamilyCostsOneStagger(t *testing.T) {
	candidates := []netip.AddrPort{h3FailurePlatformV6, h3FailurePlatformV4}
	for _, c := range []struct {
		dead    []netip.AddrPort
		took    time.Duration
		sockets int
	}{
		{dead: nil, took: 4 * h3FailureLatency, sockets: 1},
		{dead: []netip.AddrPort{h3FailurePlatformV4}, took: 4 * h3FailureLatency, sockets: 1},
		{dead: []netip.AddrPort{h3FailurePlatformV6}, took: 250*time.Millisecond + 4*h3FailureLatency, sockets: 2},
	} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			for _, candidate := range candidates {
				newH3FakePeer(t, network, authority, h3FakePeerConfig{addr: candidate})
			}
			network.setRule(func(packet h3FakePacket) bool {
				for _, dead := range c.dead {
					if packet.platform == dead {
						return false
					}
				}
				return true
			})
			fixture := newH3FailureFixture(t, network, authority, candidates)
			took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 })
			sockets, _ := network.clientSocketsMade()
			if took != c.took || len(sockets) != c.sockets {
				t.Errorf("dead %v: published after %s over %d sockets, want %s and %d", c.dead, took, len(sockets), c.took, c.sockets)
			}
		})
	}
}

// A platform whose TLS the client must not accept, or that won't speak with
// it, fails the dial within two round trips. The auth frame, which carries the
// client's credential, never leaves for a peer that did not prove the name.
func TestH3DialFailsAtOnceOnTlsTheClientRefuses(t *testing.T) {
	for _, c := range []struct {
		what string
		tls  func(authority *h3FailureAuthority) *tls.Config
		// a platform that won't speak with the client ends its own side
		configure func(settings *PlatformTransportSettings)
	}{
		{what: "another name", tls: func(authority *h3FailureAuthority) *tls.Config {
			return &tls.Config{Certificates: []tls.Certificate{authority.leaf("other.example", -time.Hour, time.Hour)}}
		}},
		{what: "expired", tls: func(authority *h3FailureAuthority) *tls.Config {
			return &tls.Config{Certificates: []tls.Certificate{authority.leaf(h3FailureServerName, -2*time.Hour, -time.Hour)}}
		}},
		{what: "not yet valid", tls: func(authority *h3FailureAuthority) *tls.Config {
			return &tls.Config{Certificates: []tls.Certificate{authority.leaf(h3FailureServerName, time.Hour, 2*time.Hour)}}
		}},
		{what: "an unknown authority", tls: func(authority *h3FailureAuthority) *tls.Config {
			return &tls.Config{Certificates: []tls.Certificate{newH3FailureAuthority(authority.t).leaf(h3FailureServerName, -time.Hour, time.Hour)}}
		}},
		{what: "no certificate for the name", tls: func(*h3FailureAuthority) *tls.Config {
			return &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				return nil, net.ErrClosed
			}}
		}},
		{what: "an alpn the client does not offer", tls: func(authority *h3FailureAuthority) *tls.Config {
			return &tls.Config{
				Certificates: []tls.Certificate{authority.leaf(h3FailureServerName, -time.Hour, time.Hour)},
				NextProtos:   []string{"other-protocol"},
			}
		}},
	} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			peer := newH3FakePeer(t, network, authority, h3FakePeerConfig{tlsConfig: c.tls(authority)})
			authorizationClosedCount := atomic.Int64{}
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, func(settings *PlatformTransportSettings) {
				settings.AuthorizationClosed = func(AuthorizationCloseCause) { authorizationClosedCount.Add(1) }
			})
			time.Sleep(4 * h3FailureLatency)
			synctest.Wait()
			// the next dial's wait is fully jittered, so it may have come
			sockets, _ := network.clientSocketsMade()
			if !sockets[0].isClosed() {
				t.Errorf("%s: the dial was not over within two round trips", c.what)
			}
			// the retries back off as any failure's do
			time.Sleep(time.Minute)
			synctest.Wait()
			if peer.authCount.Load() != 0 {
				t.Errorf("%s: the platform read %d auth frames", c.what, peer.authCount.Load())
			}
			if fixture.publishCount.Load() != 0 || authorizationClosedCount.Load() != 0 {
				t.Errorf("%s: published %d, authorization closes %d, want neither", c.what, fixture.publishCount.Load(), authorizationClosedCount.Load())
			}
			if sockets, _ := network.clientSocketsMade(); len(sockets) < 3 || 8 < len(sockets) {
				t.Errorf("%s: %d dials in a minute", c.what, len(sockets))
			}
		})
	}
}

// Two ends with no QUIC version in common fail the dial within one round trip
// of the Version Negotiation packet, and a platform that offers only the
// client's second choice costs one round trip.
func TestH3DialVersionNegotiation(t *testing.T) {
	for _, c := range []struct {
		platform []quic.Version
		client   QuicVersionPolicy
		// zero for a dial that fails
		took time.Duration
	}{
		{platform: []quic.Version{quic.Version2, quic.Version1}, client: QuicVersionPolicyPreferV2, took: 4 * h3FailureLatency},
		{platform: []quic.Version{quic.Version1}, client: QuicVersionPolicyPreferV2, took: 6 * h3FailureLatency},
		{platform: []quic.Version{quic.Version1}, client: QuicVersionPolicyV1, took: 4 * h3FailureLatency},
		{platform: []quic.Version{quic.Version1}, client: QuicVersionPolicyV2},
		{platform: []quic.Version{quic.Version2}, client: QuicVersionPolicyV1},
	} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			peer := newH3FakePeer(t, network, authority, h3FakePeerConfig{quicConfig: &quic.Config{
				Versions:          c.platform,
				InitialPacketSize: H3InitialPacketByteCount,
			}})
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, func(settings *PlatformTransportSettings) {
				settings.QuicVersionPolicy = c.client
			})
			if c.took == 0 {
				time.Sleep(2 * h3FailureLatency)
				synctest.Wait()
				sockets, _ := network.clientSocketsMade()
				if !sockets[0].isClosed() || peer.acceptCount.Load() != 0 {
					t.Errorf("%s to %v: accepted %d, want a closed socket and no connection", c.client, c.platform, peer.acceptCount.Load())
				}
				return
			}
			if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took != c.took {
				t.Errorf("%s to %v: published after %s, want %s", c.client, c.platform, took, c.took)
			}
		})
	}
}

// A platform that asks for a Retry costs one round trip. A lost Retry, or a
// lost second Initial, costs the client's own retransmission, not the dial.
func TestH3DialThroughARetry(t *testing.T) {
	for _, c := range []struct {
		what string
		rule func(packet h3FakePacket) bool
		most time.Duration
	}{
		{what: "a Retry", most: 6 * h3FailureLatency},
		{what: "a lost Retry", rule: func(packet h3FakePacket) bool { return !(packet.fromPlatform && packet.index == 1) }, most: 2 * time.Second},
		{what: "two lost Retries", rule: func(packet h3FakePacket) bool { return !(packet.fromPlatform && packet.index <= 2) }, most: 4 * time.Second},
		{what: "a lost Initial after the Retry", rule: func(packet h3FakePacket) bool { return packet.fromPlatform || packet.index != 2 }, most: 2 * time.Second},
	} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			newH3FakePeer(t, network, authority, h3FakePeerConfig{transport: func(transport *quic.Transport) {
				transport.VerifySourceAddress = func(net.Addr) bool { return true }
			}})
			network.setRule(c.rule)
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
			took := fixture.waitFor(30*time.Second, func() bool { return fixture.publishCount.Load() == 1 })
			sockets, _ := network.clientSocketsMade()
			if took < 0 || c.most < took || len(sockets) != 1 {
				t.Errorf("%s: published after %s over %d sockets, want at most %s over one", c.what, took, len(sockets), c.most)
			}
		})
	}
}

// A Retry token that doesn't hold, here because a NAT moved the client to
// another address before it answered, ends the dial at once with the
// platform's INVALID_TOKEN, and the next dial connects.
func TestH3DialRecoversFromAnInvalidRetryToken(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		peer := newH3FakePeer(t, network, authority, h3FakePeerConfig{transport: func(transport *quic.Transport) {
			transport.VerifySourceAddress = func(net.Addr) bool { return true }
		}})
		fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
		// the Retry is on its way back; the client's answer leaves from the
		// new address
		time.Sleep(h3FailureLatency + h3FailureLatency/2)
		synctest.Wait()
		sockets, _ := network.clientSocketsMade()
		first := sockets[0]
		time.Sleep(h3FailureLatency/2 - time.Nanosecond)
		network.move(first)
		took := fixture.waitFor(20*time.Second, func() bool { return fixture.publishCount.Load() == 1 })
		if took < 0 {
			t.Fatalf("did not connect after a refused Retry token")
		}
		if sockets, _ := network.clientSocketsMade(); len(sockets) != 2 || !first.isClosed() {
			t.Fatalf("sockets = %d, want the refused dial's, closed, and one more", len(sockets))
		}
		if peer.sessionCount.Load() != 1 {
			t.Fatalf("sessions = %d, want one", peer.sessionCount.Load())
		}
	})
}

// No datagram of the handshake and the auth exchange, either way, costs the
// dial: each is retransmitted, over one socket and one session.
func TestH3DialSurvivesTheLossOfAnyDatagram(t *testing.T) {
	for _, fromPlatform := range []bool{false, true} {
		for index := 1; index <= 8; index += 1 {
			h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
				peer := newH3FakePeer(t, network, authority, h3FakePeerConfig{})
				network.setRule(func(packet h3FakePacket) bool {
					return packet.fromPlatform != fromPlatform || packet.index != index
				})
				fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
				took := fixture.waitFor(30*time.Second, func() bool { return fixture.publishCount.Load() == 1 })
				sockets, _ := network.clientSocketsMade()
				if took < 0 || time.Second < took || len(sockets) != 1 || peer.sessionCount.Load() != 1 {
					t.Errorf("without datagram %d from platform %t: published after %s, %d sockets, %d sessions",
						index, fromPlatform, took, len(sockets), peer.sessionCount.Load())
				}
			})
		}
	}
}

// Losing the first datagrams of one or both directions together costs the
// retransmissions' backoff, inside the handshake timeout.
func TestH3DialSurvivesABurstLossAtItsStart(t *testing.T) {
	for _, c := range []struct {
		toPlatform   int
		fromPlatform int
	}{
		{toPlatform: 3}, {fromPlatform: 3}, {toPlatform: 2, fromPlatform: 4}, {toPlatform: 5},
	} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			newH3FakePeer(t, network, authority, h3FakePeerConfig{})
			network.setRule(func(packet h3FakePacket) bool {
				if packet.fromPlatform {
					return c.fromPlatform < packet.index
				}
				return c.toPlatform < packet.index
			})
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
			took := fixture.waitFor(30*time.Second, func() bool { return fixture.publishCount.Load() == 1 })
			if sockets, _ := network.clientSocketsMade(); took < 0 || 8*time.Second < took || len(sockets) != 1 {
				t.Errorf("without the first %d to and %d from the platform: published after %s over %d sockets", c.toPlatform, c.fromPlatform, took, len(sockets))
			}
		})
	}
}

// A platform that closes with code 0 where the auth answer belongs, as one
// that is draining, over a limit or without its store does, is a failed dial
// and nothing more: no credential hold, no authorization close, no client
// limit hold, and the next dials back off until one is answered.
func TestH3DialCodeZeroCloseIsAFailedDial(t *testing.T) {
	for _, c := range []struct {
		what  string
		serve func(peer *h3FakePeer, conn *quic.Conn)
	}{
		{what: "before the first stream", serve: func(peer *h3FakePeer, conn *quic.Conn) {
			<-conn.HandshakeComplete()
			conn.CloseWithError(0, "draining")
		}},
		{what: "after the auth frame", serve: func(peer *h3FakePeer, conn *quic.Conn) {
			if stream, authBytes := peer.readAuth(conn); stream != nil {
				MessagePoolReturn(authBytes)
				conn.CloseWithError(0, "")
			}
		}},
		{what: "a reset stream", serve: func(peer *h3FakePeer, conn *quic.Conn) {
			if stream, authBytes := peer.readAuth(conn); stream != nil {
				MessagePoolReturn(authBytes)
				stream.CancelRead(1)
				stream.CancelWrite(1)
			}
		}},
		{what: "an ended stream", serve: func(peer *h3FakePeer, conn *quic.Conn) {
			if stream, authBytes := peer.readAuth(conn); stream != nil {
				MessagePoolReturn(authBytes)
				stream.Close()
			}
		}},
	} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			refuse := atomic.Bool{}
			refuse.Store(true)
			newH3FakePeer(t, network, authority, h3FakePeerConfig{serve: func(peer *h3FakePeer, conn *quic.Conn) {
				if refuse.Load() {
					c.serve(peer, conn)
					return
				}
				peer.serveSession(conn)
			}})
			authorizationClosedCount := atomic.Int64{}
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, func(settings *PlatformTransportSettings) {
				settings.AuthorizationClosed = func(AuthorizationCloseCause) { authorizationClosedCount.Add(1) }
				settings.credentialRefusalHoldForTest = func() { t.Errorf("%s: held the credential", c.what) }
				settings.clientLimitHoldForTest = func() { t.Errorf("%s: held for the client limit", c.what) }
			})
			time.Sleep(time.Minute)
			synctest.Wait()
			_, times := network.clientSocketsMade()
			h3FailureExpectBackoff(t, c.what, times, 4*h3FailureLatency)
			if fixture.publishCount.Load() != 0 || authorizationClosedCount.Load() != 0 {
				t.Errorf("%s: published %d, authorization closes %d", c.what, fixture.publishCount.Load(), authorizationClosedCount.Load())
			}
			refuse.Store(false)
			if took := fixture.waitFor(2*time.Minute, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
				t.Errorf("%s: did not connect once answered", c.what)
			}
		})
	}
}

// A platform that holds the auth without an answer, as one that delays an
// address over its limit does, is given up at AuthTimeout after the handshake,
// and told so: it sees the close a one way trip later, not its own timeout.
func TestH3DialGivesUpOnAHeldAuthAtTheAuthTimeout(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		start := time.Now()
		closedAfter := make(chan time.Duration, 8)
		newH3FakePeer(t, network, authority, h3FakePeerConfig{serve: func(peer *h3FakePeer, conn *quic.Conn) {
			_, authBytes := peer.readAuth(conn)
			MessagePoolReturn(authBytes)
			<-conn.Context().Done()
			closedAfter <- time.Since(start)
		}})
		fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
		time.Sleep(8 * time.Second)
		synctest.Wait()
		want := 2*h3FailureLatency + fixture.settings.AuthTimeout + h3FailureLatency
		select {
		case got := <-closedAfter:
			if got != want {
				t.Fatalf("the platform saw the close after %s, want %s", got, want)
			}
		default:
			t.Fatalf("the platform still holds the connection")
		}
		if sockets, _ := network.clientSocketsMade(); !sockets[0].isClosed() || fixture.publishCount.Load() != 0 {
			t.Fatalf("the held dial's socket is open or it published")
		}
	})
}

// A dial never sends early data, whatever the platform's ticket allows: the
// platform transport offers no application protocol, which 0-RTT needs. So no
// ticket can be rejected with the auth frame in it, and none can replay one. A
// resumed dial takes the same two round trips, and a platform that restarted
// without the ticket's key costs neither a dial nor a round trip.
func TestH3DialResumesWithoutEarlyData(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		platformTlsConfig := func() *tls.Config {
			return &tls.Config{
				Certificates: []tls.Certificate{authority.leaf(h3FailureServerName, -time.Hour, 24*time.Hour)},
			}
		}
		config := h3FakePeerConfig{
			tlsConfig: platformTlsConfig(),
			quicConfig: &quic.Config{
				Allow0RTT:         true,
				MaxIdleTimeout:    time.Minute,
				InitialPacketSize: H3InitialPacketByteCount,
			},
		}
		peer := newH3FakePeer(t, network, authority, config)
		fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, func(settings *PlatformTransportSettings) {
			settings.QuicTlsConfig.ClientSessionCache = tls.NewLRUClientSessionCache(4)
		})
		if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
			t.Fatalf("the first session did not connect")
		}
		for _, c := range []struct {
			what    string
			restart bool
			resumed bool
		}{
			{what: "the platform that granted the ticket", resumed: true},
			{what: "a platform that restarted without its key", restart: true},
		} {
			// the ticket comes after the handshake
			time.Sleep(time.Second)
			conn, _ := peer.last()
			conn.CloseWithError(0, "ended")
			time.Sleep(h3FailureLatency / 2)
			if c.restart {
				peer.crash()
				config.tlsConfig = platformTlsConfig()
				peer = newH3FakePeer(t, network, authority, config)
			}
			_, before := network.clientSocketsMade()
			publishCount := fixture.publishCount.Load()
			if took := fixture.waitFor(30*time.Second, func() bool { return fixture.publishCount.Load() == publishCount+1 }); took < 0 {
				t.Fatalf("%s: did not connect", c.what)
			}
			_, after := network.clientSocketsMade()
			_, published := fixture.published()
			if len(after) != len(before)+1 || published[len(published)-1].Sub(after[len(after)-1]) != 4*h3FailureLatency {
				t.Errorf("%s: %d dials, published %s after the last", c.what, len(after)-len(before), published[len(published)-1].Sub(after[len(after)-1]))
			}
			conn, _ = peer.last()
			if state := conn.ConnectionState(); state.TLS.DidResume != c.resumed || state.Used0RTT {
				t.Errorf("%s: resumed %t, early data %t, want %t and none", c.what, state.TLS.DidResume, state.Used0RTT, c.resumed)
			}
		}
	})
}

// Ends the transport in one phase of its dial, or after it, and expects it
// gone at once: the socket closed, nothing published, and a platform that has
// the connection told.
func TestH3DialCancelInEachPhase(t *testing.T) {
	type cancelPhase struct {
		what  string
		peer  h3FakePeerConfig
		rule  func(packet h3FakePacket) bool
		after time.Duration
		// the platform accepted a connection, which the cancel closes
		accepted bool
	}
	holdAuth := func(peer *h3FakePeer, conn *quic.Conn) {
		_, authBytes := peer.readAuth(conn)
		MessagePoolReturn(authBytes)
		<-conn.Context().Done()
	}
	for _, c := range []cancelPhase{
		{what: "before any answer", rule: func(packet h3FakePacket) bool { return !packet.fromPlatform }, after: time.Second, accepted: true},
		{what: "a dead path", rule: func(h3FakePacket) bool { return false }, after: 10 * time.Second},
		{what: "the platform's flight on its way", after: h3FailureLatency + time.Millisecond, accepted: true},
		{what: "the auth answer pending", peer: h3FakePeerConfig{serve: holdAuth}, after: time.Second, accepted: true},
		{what: "no stream allowed", peer: h3FakePeerConfig{
			quicConfig: &quic.Config{MaxIncomingStreams: -1, InitialPacketSize: H3InitialPacketByteCount},
			serve:      func(_ *h3FakePeer, conn *quic.Conn) { <-conn.Context().Done() },
		}, after: time.Second, accepted: true},
		{what: "the auth write blocked", peer: h3FakePeerConfig{
			quicConfig: &quic.Config{InitialStreamReceiveWindow: 8, MaxStreamReceiveWindow: 8, InitialPacketSize: H3InitialPacketByteCount},
			serve:      func(_ *h3FakePeer, conn *quic.Conn) { <-conn.Context().Done() },
		}, after: time.Second, accepted: true},
		{what: "connected", after: time.Second, accepted: true},
	} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			peer := newH3FakePeer(t, network, authority, c.peer)
			network.setRule(c.rule)
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
			time.Sleep(c.after)
			synctest.Wait()
			publishCount := fixture.publishCount.Load()
			if publishCount == 1 != (c.what == "connected") {
				t.Errorf("%s: published %d", c.what, publishCount)
			}
			start := time.Now()
			closeCtx, cancelClose := context.WithTimeout(context.Background(), time.Minute)
			err := fixture.transport.CloseAndWait(closeCtx)
			cancelClose()
			// a canceled dial waits at most 100 ms for its close to be sent
			if took := time.Since(start); err != nil || 100*time.Millisecond < took {
				t.Errorf("%s: closed after %s, err %v", c.what, took, err)
			}
			sockets, _ := network.clientSocketsMade()
			if len(sockets) != 1 || !sockets[0].isClosed() {
				t.Errorf("%s: sockets = %d, want one, closed", c.what, len(sockets))
			}
			if fixture.publishCount.Load() != fixture.withdrawCount.Load() {
				t.Errorf("%s: published %d, withdrawn %d", c.what, fixture.publishCount.Load(), fixture.withdrawCount.Load())
			}
			network.setRule(nil)
			time.Sleep(h3FailureLatency)
			synctest.Wait()
			if conn, _ := peer.last(); c.accepted && c.rule == nil && (conn == nil || conn.Context().Err() == nil) {
				t.Errorf("%s: the platform still has the connection", c.what)
			}
		})
	}
}

// A network change in each phase of a dial ends the attempt and dials again at
// once, without the failure's backoff.
func TestH3DialKickInEachPhaseRedialsAtOnce(t *testing.T) {
	for _, c := range []struct {
		what  string
		serve func(peer *h3FakePeer, conn *quic.Conn)
		dead  bool
		after time.Duration
	}{
		{what: "a dead path", dead: true, after: 10 * time.Second},
		{what: "the auth answer pending", serve: func(peer *h3FakePeer, conn *quic.Conn) {
			_, authBytes := peer.readAuth(conn)
			MessagePoolReturn(authBytes)
			<-conn.Context().Done()
		}, after: time.Second},
		{what: "connected", after: time.Second},
	} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			broken := atomic.Bool{}
			broken.Store(true)
			newH3FakePeer(t, network, authority, h3FakePeerConfig{serve: func(peer *h3FakePeer, conn *quic.Conn) {
				if broken.Load() && c.serve != nil {
					c.serve(peer, conn)
					return
				}
				peer.serveSession(conn)
			}})
			network.setRule(func(h3FakePacket) bool { return !(broken.Load() && c.dead) })
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
			time.Sleep(c.after)
			synctest.Wait()
			before := fixture.publishCount.Load()
			broken.Store(false)
			fixture.transport.Kick()
			took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == before+1 })
			// the kick's own jitter is at most 250 ms
			if took < 0 || 250*time.Millisecond+100*time.Millisecond+4*h3FailureLatency < took {
				t.Errorf("%s: connected %s after the kick", c.what, took)
			}
		})
	}
}
