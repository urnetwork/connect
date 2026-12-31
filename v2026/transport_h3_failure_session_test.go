// What a connected platform H3 carrier does when its path or its platform
// fails: silence shorter and longer than the idle timeout, a NAT that moves
// the client, a path that carries only small datagrams or stops carrying large
// ones, a stateless reset, a close, a reset or ended stream, a platform that
// stops reading, and a platform that restarts. Every test runs on the
// in-memory network and virtual clock of h3_failure_fixture_test.go.
package connect

import (
	"bytes"
	"context"
	"crypto/tls"
	mathrand "math/rand/v2"
	"net"
	"net/netip"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
)

// Runs one bubble with a connected carrier on a fresh network.
func h3FailureSessionTest(
	t *testing.T,
	config h3FakePeerConfig,
	run func(t *testing.T, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture),
) {
	t.Helper()
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		peer := newH3FakePeer(t, network, authority, config)
		fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
		if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
			t.Fatalf("the carrier did not connect")
		}
		run(t, network, peer, fixture)
	})
}

// A path that is silent for less than the idle timeout costs the carrier
// nothing, however long it was idle before; one silent for longer is found
// within PingTimeout plus the idle timeout of the last datagram, and replaced
// once the path answers.
func TestH3SessionSilentPath(t *testing.T) {
	for _, c := range []struct {
		idleBefore time.Duration
		silence    time.Duration
		survives   bool
		streamOnly bool
	}{
		{idleBefore: 0, silence: 10 * time.Second, survives: true},
		{idleBefore: 10 * time.Minute, silence: 10 * time.Second, survives: true},
		{idleBefore: 10 * time.Minute, silence: 15 * time.Second, survives: true},
		{idleBefore: 10 * time.Minute, silence: 15 * time.Second, survives: true, streamOnly: true},
		{idleBefore: 10 * time.Minute, silence: 60 * time.Second},
		{idleBefore: 10 * time.Minute, silence: 60 * time.Second, streamOnly: true},
	} {
		h3FailureSessionTest(t, h3FakePeerConfig{streamOnly: c.streamOnly}, func(t *testing.T, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
			time.Sleep(c.idleBefore)
			network.setRule(func(h3FakePacket) bool { return false })
			silent := time.Now()
			time.Sleep(c.silence)
			network.setRule(nil)
			if c.survives {
				time.Sleep(time.Minute)
				synctest.Wait()
				if fixture.publishCount.Load() != 1 || fixture.withdrawCount.Load() != 0 {
					t.Errorf("silent %s after %s: published %d, withdrawn %d", c.silence, c.idleBefore, fixture.publishCount.Load(), fixture.withdrawCount.Load())
				}
				return
			}
			count, withdrawn := fixture.withdrawn()
			bound := fixture.settings.PingTimeout + newPlatformQuicConfig(fixture.settings, 1).MaxIdleTimeout
			if count != 1 || withdrawn[0].Sub(silent) < newPlatformQuicConfig(fixture.settings, 1).MaxIdleTimeout-fixture.settings.PingTimeout || bound < withdrawn[0].Sub(silent) {
				t.Errorf("silent %s: withdrawn %d times at %v, want once within %s", c.silence, count, withdrawn, bound)
			}
			if took := fixture.waitFor(2*time.Minute, func() bool { return fixture.publishCount.Load() == 2 }); took < 0 {
				t.Errorf("silent %s: not replaced once the path answered", c.silence)
			}
		})
	}
}

// A NAT that moves the client's outside port, or its address, costs the
// carrier nothing: what the client sends next reaches the same session, and
// what the platform sends comes back to the new address. Nor does a second
// move before the first is settled, nor one before the keepalive finds it.
func TestH3SessionSurvivesANatRebind(t *testing.T) {
	for _, c := range []struct {
		what  string
		moves []time.Duration
		// to another address as well
		address bool
		// sends nothing, and waits for a keepalive
		idle       bool
		streamOnly bool
	}{
		{what: "a new port", moves: []time.Duration{0}},
		{what: "a new address", moves: []time.Duration{0}, address: true},
		{what: "a new port, then silence until the keepalive", moves: []time.Duration{0}, idle: true},
		{what: "two ports, 5 s apart", moves: []time.Duration{0, 5 * time.Second}},
		{what: "two ports at once", moves: []time.Duration{0, 0}},
		{what: "a new port, the legacy stream", moves: []time.Duration{0}, streamOnly: true},
	} {
		h3FailureSessionTest(t, h3FakePeerConfig{streamOnly: c.streamOnly}, func(t *testing.T, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
			time.Sleep(time.Minute)
			sockets, _ := network.clientSocketsMade()
			for _, after := range c.moves {
				time.Sleep(after)
				if c.address {
					network.move(sockets[0])
				} else {
					network.rebind(sockets[0])
				}
				if !c.idle {
					fixture.offer(100)
					time.Sleep(time.Second)
				}
			}
			time.Sleep(2 * fixture.settings.PingTimeout)
			// the platform's own writes reach the new address
			_, stream := peer.last()
			received := fixture.received.Load()
			for range 8 {
				if err := peer.write(stream, make([]byte, 100)); err != nil {
					t.Fatalf("%s: the platform's write: %s", c.what, err)
				}
			}
			time.Sleep(5 * time.Second)
			synctest.Wait()
			if got := fixture.received.Load() - received; got != 8 {
				t.Errorf("%s: received %d of 8 messages after the move", c.what, got)
			}
			if want := int64(len(c.moves)); !c.idle && peer.readCount() != want {
				t.Errorf("%s: the platform read %d of %d messages", c.what, peer.readCount(), want)
			}
			if fixture.publishCount.Load() != 1 || fixture.withdrawCount.Load() != 0 || peer.acceptCount.Load() != 1 {
				t.Errorf("%s: published %d, withdrawn %d, accepted %d, want the one connection", c.what, fixture.publishCount.Load(), fixture.withdrawCount.Load(), peer.acceptCount.Load())
			}
		})
	}
}

// Moves that follow each other within a round trip, each with traffic, as a
// client that roams does, leave the carrier working or replaced: it never
// stays up without carrying messages.
func TestH3SessionQuickNatRebindsNeverStrandTheCarrier(t *testing.T) {
	for _, gap := range []time.Duration{time.Millisecond, 10 * time.Millisecond, 2 * h3FailureLatency, 3 * h3FailureLatency, 6 * h3FailureLatency} {
		for moves := 2; moves <= 6; moves += 1 {
			h3FailureSessionTest(t, h3FakePeerConfig{}, func(t *testing.T, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
				time.Sleep(time.Minute)
				sockets, _ := network.clientSocketsMade()
				for range moves {
					network.rebind(sockets[0])
					fixture.offer(100)
					time.Sleep(gap)
				}
				// one more message each second, until one is read
				sent := peer.readCount()
				took := fixture.waitFor(time.Minute, func() bool {
					if time.Now().UnixMilli()%1000 == 0 {
						fixture.offer(100)
					}
					return sent < peer.readCount()
				})
				bound := fixture.settings.PingTimeout + newPlatformQuicConfig(fixture.settings, 1).MaxIdleTimeout + fixture.settings.ReconnectTimeout
				if took < 0 || bound < took {
					t.Errorf("%d moves %s apart: carried a message after %s, want at most %s (published %d)", moves, gap, took, bound, fixture.publishCount.Load())
				} else if time.Second < took {
					t.Logf("%d moves %s apart: carried a message after %s (published %d)", moves, gap, took, fixture.publishCount.Load())
				}
			})
		}
	}
}

// A path that carries only the smallest QUIC datagrams carries a session and
// its bulk both ways: nothing the carrier needs is larger, and the platform's
// path MTU probes are lost without a cost.
func TestH3SessionCarriesBulkOverASmallMtu(t *testing.T) {
	for _, mtu := range []int{H3InitialPacketByteCount, 1252, 1472} {
		h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
			peer := newH3FakePeer(t, network, authority, h3FakePeerConfig{})
			network.setRule(func(packet h3FakePacket) bool { return packet.byteCount <= mtu })
			fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
			if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took != 4*h3FailureLatency {
				t.Errorf("mtu %d: published after %s", mtu, took)
				return
			}
			const messageCount = 200
			_, stream := peer.last()
			go func() {
				for range messageCount {
					if peer.write(stream, make([]byte, 4096)) != nil {
						return
					}
				}
			}()
			sent := int64(0)
			took := fixture.waitFor(time.Minute, func() bool {
				for sent < messageCount && fixture.offer(4096) {
					sent += 1
				}
				return peer.readCount() == messageCount && fixture.received.Load() == messageCount
			})
			if took < 0 || 10*time.Second < took {
				t.Errorf("mtu %d: the platform read %d and the client %d of %d messages in %s", mtu, peer.readCount(), fixture.received.Load(), messageCount, took)
			}
			if fixture.withdrawCount.Load() != 0 {
				t.Errorf("mtu %d: withdrawn %d times", mtu, fixture.withdrawCount.Load())
			}
			if fromPlatform, _ := network.maxByteCounts(); fromPlatform <= H3InitialPacketByteCount {
				t.Errorf("mtu %d: the platform's largest datagram was %d, its path MTU discovery did not run", mtu, fromPlatform)
			}
		})
	}
}

// Bulk on a path whose MTU shrinks below what path MTU discovery had found is
// lost, and quic-go has no black hole detection: the same packets are sent
// again at the size the path no longer carries, for as long as the connection
// lives, and its keepalives still cross. What ends it is the write deadline,
// which every carrier write has: the write that blocks fails within
// WriteTimeout, and the replacement's handshake fits the path.
func TestH3StreamWriteFailsWithinItsDeadlineWhenThePathMtuShrinks(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		peer := newH3FakePeer(t, network, authority, h3FakePeerConfig{serve: func(peer *h3FakePeer, conn *quic.Conn) {
			stream, err := conn.AcceptStream(peer.ctx)
			if err != nil {
				return
			}
			buffer := make([]byte, 64*1024)
			for {
				n, err := stream.Read(buffer)
				if err != nil {
					return
				}
				peer.byteCount.Add(int64(n))
			}
		}})
		settings := testingDefaultPlatformTransportSettings()
		settings.H3QuicPacketStats = nil
		socket := network.newClientSocket()
		transport := &quic.Transport{Conn: socket}
		dial := func() *quic.Conn {
			conn, err := transport.Dial(context.Background(), net.UDPAddrFromAddrPort(h3FailurePlatformV4),
				&tls.Config{RootCAs: authority.rootCas, ServerName: h3FailureServerName}, newPlatformQuicConfig(settings, 1))
			if err != nil {
				t.Fatal(err)
			}
			return conn
		}
		conn := dial()
		stream, err := conn.OpenStreamSync(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		message := make([]byte, 4096)
		for range 200 {
			stream.SetWriteDeadline(time.Now().Add(settings.WriteTimeout))
			if _, err := stream.Write(message); err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if _, toPlatform := network.maxByteCounts(); toPlatform < 1400 {
			t.Fatalf("the largest datagram was %d, path MTU discovery did not run", toPlatform)
		}
		network.setRule(func(packet h3FakePacket) bool { return packet.byteCount <= 1250 })
		shrunk := time.Now()
		for err == nil && time.Since(shrunk) < 2*time.Minute {
			stream.SetWriteDeadline(time.Now().Add(settings.WriteTimeout))
			_, err = stream.Write(message)
			time.Sleep(100 * time.Millisecond)
		}
		// the writes before it fill what the connection may buffer and send
		if took := time.Since(shrunk); err == nil || settings.WriteTimeout+15*time.Second < took {
			t.Errorf("the write failed %s after the path shrank, err %v", took, err)
		}
		if conn.Context().Err() != nil {
			t.Errorf("quic ended the connection itself: %s", context.Cause(conn.Context()))
		}
		conn.CloseWithError(0, "")
		replacement := dial()
		stream, err = replacement.OpenStreamSync(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		read := peer.byteCount.Load()
		for range 20 {
			stream.SetWriteDeadline(time.Now().Add(settings.WriteTimeout))
			if _, err := stream.Write(message); err != nil {
				t.Fatalf("the replacement's write: %s", err)
			}
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := peer.byteCount.Load() - read; got != 20*int64(len(message)) {
			t.Errorf("the replacement carried %d bytes", got)
		}
		replacement.CloseWithError(0, "")
		transport.Close()
		time.Sleep(time.Minute)
	})
}

// A platform that lost its state answers the next datagram with a stateless
// reset, and the carrier is gone a round trip later, not at its idle timeout,
// and back on the restarted platform.
func TestH3SessionStatelessResetEndsTheCarrierAtOnce(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		resetKey := &quic.StatelessResetKey{1, 2, 3}
		config := h3FakePeerConfig{transport: func(transport *quic.Transport) { transport.StatelessResetKey = resetKey }}
		peer := newH3FakePeer(t, network, authority, config)
		fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
		if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
			t.Fatalf("the carrier did not connect")
		}
		time.Sleep(time.Minute)
		peer.crash()
		restarted := newH3FakePeer(t, network, authority, config)
		start := time.Now()
		fixture.offer(1000)
		if took := fixture.waitFor(time.Minute, func() bool { return fixture.withdrawCount.Load() == 1 }); took < 0 || 2*h3FailureLatency+time.Millisecond < took {
			t.Errorf("withdrawn %s after the next datagram, want a round trip", took)
		}
		if took := fixture.waitFor(time.Minute, func() bool { return restarted.sessionCount.Load() == 1 && fixture.publishCount.Load() == 2 }); took < 0 || fixture.settings.ReconnectTimeout+time.Second < time.Since(start) {
			t.Errorf("back on the restarted platform %s after it, want the reconnect timeout", time.Since(start))
		}
	})
}

// A platform that crashed and answers nothing is found within PingTimeout plus
// the idle timeout, and the carrier is back once it serves again.
func TestH3SessionReturnsAfterASilentCrash(t *testing.T) {
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		peer := newH3FakePeer(t, network, authority, h3FakePeerConfig{})
		fixture := newH3FailureFixture(t, network, authority, []netip.AddrPort{h3FailurePlatformV4})
		if took := fixture.waitFor(10*time.Second, func() bool { return fixture.publishCount.Load() == 1 }); took < 0 {
			t.Fatalf("the carrier did not connect")
		}
		time.Sleep(time.Minute)
		peer.crash()
		newH3FakePeer(t, network, authority, h3FakePeerConfig{})
		bound := fixture.settings.PingTimeout + newPlatformQuicConfig(fixture.settings, 1).MaxIdleTimeout
		if took := fixture.waitFor(2*time.Minute, func() bool { return fixture.withdrawCount.Load() == 1 }); took < 0 || bound < took {
			t.Errorf("withdrawn %s after the crash, want at most %s", took, bound)
		}
		if took := fixture.waitFor(2*time.Minute, func() bool { return fixture.publishCount.Load() == 2 }); took < 0 || fixture.settings.ReconnectTimeout+time.Second < took {
			t.Errorf("back %s after the crash was found", took)
		}
	})
}

// What the platform ends, the carrier lets go of within a one way trip and
// replaces: a close with code 0 or with any code the client knows no meaning
// of, a reset stream, a stream its reading side ended, and an ended stream.
func TestH3SessionThePlatformEndsIsReplaced(t *testing.T) {
	for _, c := range []struct {
		what string
		end  func(conn *quic.Conn, stream *quic.Stream)
	}{
		{what: "a code 0 close", end: func(conn *quic.Conn, _ *quic.Stream) { conn.CloseWithError(0, "") }},
		{what: "an unknown code", end: func(conn *quic.Conn, _ *quic.Stream) { conn.CloseWithError(0x1234, "") }},
		{what: "a reset stream", end: func(_ *quic.Conn, stream *quic.Stream) { stream.CancelWrite(1) }},
		{what: "a stopped stream", end: func(_ *quic.Conn, stream *quic.Stream) { stream.CancelRead(1) }},
		{what: "an ended stream", end: func(_ *quic.Conn, stream *quic.Stream) { stream.Close() }},
	} {
		h3FailureSessionTest(t, h3FakePeerConfig{}, func(t *testing.T, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
			time.Sleep(time.Minute)
			conn, stream := peer.last()
			c.end(conn, stream)
			// a stopped stream is found by the next write, at most a ping away
			bound := h3FailureLatency + 2*fixture.settings.PingTimeout
			if c.what != "a stopped stream" {
				bound = h3FailureLatency
			}
			if took := fixture.waitFor(time.Minute, func() bool { return fixture.withdrawCount.Load() == 1 }); took < 0 || bound < took {
				t.Errorf("%s: withdrawn after %s, want %s", c.what, took, bound)
			}
			if took := fixture.waitFor(time.Minute, func() bool { return fixture.publishCount.Load() == 2 }); took < 0 || fixture.settings.ReconnectTimeout+time.Second < took {
				t.Errorf("%s: replaced after %s", c.what, took)
			}
			if sockets, _ := network.clientSocketsMade(); len(sockets) != 2 || !sockets[0].isClosed() {
				t.Errorf("%s: sockets = %d, want the ended one closed and its replacement", c.what, len(sockets))
			}
		})
	}
}

// A platform that stops reading blocks the carrier's write, which ends the
// carrier at the write timeout: the connection's keepalives alone would hold
// it up, and nothing more would cross.
func TestH3SessionBlockedWriteEndsTheCarrier(t *testing.T) {
	for _, streamOnly := range []bool{false, true} {
		quicConfig := h3FakePeerQuicConfig()
		quicConfig.InitialStreamReceiveWindow = 16 * 1024
		quicConfig.MaxStreamReceiveWindow = 16 * 1024
		quicConfig.InitialConnectionReceiveWindow = 32 * 1024
		quicConfig.MaxConnectionReceiveWindow = 32 * 1024
		config := h3FakePeerConfig{quicConfig: quicConfig, streamOnly: streamOnly, notReading: true}
		h3FailureSessionTest(t, config, func(t *testing.T, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
			time.Sleep(time.Minute)
			if fixture.withdrawCount.Load() != 0 {
				t.Fatalf("stream only %t: withdrawn while idle", streamOnly)
			}
			for range 16 {
				fixture.offer(4096)
			}
			took := fixture.waitFor(time.Minute, func() bool { return fixture.withdrawCount.Load() == 1 })
			if took < fixture.settings.WriteTimeout || fixture.settings.WriteTimeout+time.Second < took {
				t.Errorf("stream only %t: withdrawn %s after the write blocked, want %s", streamOnly, took, fixture.settings.WriteTimeout)
			}
			if took := fixture.waitFor(time.Minute, func() bool { return fixture.publishCount.Load() == 2 }); took < 0 {
				t.Errorf("stream only %t: not replaced", streamOnly)
			}
		})
	}
}

// A path that stalls the carrier's writes past the write timeout, and then
// works again before the idle timeout would have ended the connection, leaves
// a carrier that carries: the one it ended, replaced.
func TestH3SessionCarriesAfterAStallPastTheWriteTimeout(t *testing.T) {
	for _, stall := range []time.Duration{4 * time.Second, 12 * time.Second, 15 * time.Second, 18 * time.Second, 40 * time.Second} {
		h3FailureSessionTest(t, h3FakePeerConfig{}, func(t *testing.T, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
			time.Sleep(time.Minute)
			network.setRule(func(h3FakePacket) bool { return false })
			// more than the connection may send unacknowledged, so the writer
			// blocks
			stalled := time.Now()
			for time.Since(stalled) < stall {
				fixture.offer(4096)
				time.Sleep(time.Millisecond)
			}
			network.setRule(nil)
			// what was offered into the stall is lost or late; what is offered
			// once the path works again arrives
			time.Sleep(fixture.settings.PingTimeout + newPlatformQuicConfig(fixture.settings, 1).MaxIdleTimeout)
			read := peer.readCount()
			for range 4 {
				fixture.offer(4096)
				time.Sleep(time.Second)
			}
			synctest.Wait()
			if got := peer.readCount() - read; got < 4 {
				t.Errorf("stalled %s: the platform read %d of 4 messages offered after it (published %d, withdrawn %d)", stall, got, fixture.publishCount.Load(), fixture.withdrawCount.Load())
			}
		})
	}
}

// A host whose sends are refused under a live carrier, as by a route that went
// away for a moment, loses the carrier at the first refused send, since quic-go
// ends a connection on any send error but a size one, and has another within
// the reconnect wait of the route's return.
func TestH3SessionRefusedSendEndsTheCarrierAtOnce(t *testing.T) {
	h3FailureSessionTest(t, h3FakePeerConfig{}, func(t *testing.T, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
		time.Sleep(time.Minute)
		network.setWriteErr(func(netip.AddrPort) error {
			return &net.OpError{Op: "write", Net: "udp", Err: syscall.ENETUNREACH}
		})
		fixture.offer(100)
		if took := fixture.waitFor(time.Minute, func() bool { return fixture.withdrawCount.Load() == 1 }); took != 0 {
			t.Errorf("withdrawn %s after the refused send", took)
		}
		time.Sleep(time.Second)
		network.setWriteErr(nil)
		if took := fixture.waitFor(time.Minute, func() bool { return fixture.publishCount.Load() == 2 }); took < 0 || 2*fixture.settings.ReconnectTimeout+time.Second < took {
			t.Errorf("replaced %s after the route came back", took)
		}
	})
}

// Bytes no framer or datagram envelope made: a datagram that isn't an envelope
// is dropped and counted, and the carrier goes on; a stream frame past the
// framer's bound ends the carrier, which is replaced.
func TestH3SessionMalformedBytes(t *testing.T) {
	h3FailureSessionTest(t, h3FakePeerConfig{}, func(t *testing.T, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
		time.Sleep(time.Minute)
		conn, stream := peer.last()
		for byteCount := range 64 {
			if err := conn.SendDatagram(bytes.Repeat([]byte{0xff}, byteCount)); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Second)
		for range 4 {
			if err := peer.write(stream, make([]byte, 100)); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if fixture.received.Load() != 4 || fixture.withdrawCount.Load() != 0 {
			t.Errorf("after malformed datagrams: received %d of 4 messages, withdrawn %d", fixture.received.Load(), fixture.withdrawCount.Load())
		}
		if dropped := fixture.transport.DatagramStats().MalformedFragmentCount; dropped == 0 {
			t.Errorf("no malformed datagram was counted")
		}
		if _, err := stream.Write([]byte{0xff, 0xff, 0xff, 0xff}); err != nil {
			t.Fatal(err)
		}
		if took := fixture.waitFor(time.Minute, func() bool { return fixture.withdrawCount.Load() == 1 }); took != h3FailureLatency {
			t.Errorf("after an oversized frame: withdrawn after %s", took)
		}
		if took := fixture.waitFor(time.Minute, func() bool { return fixture.publishCount.Load() == 2 }); took < 0 || fixture.settings.ReconnectTimeout+time.Second < took {
			t.Errorf("after an oversized frame: replaced after %s", took)
		}
	})
}

// A path that loses a tenth to a third of its datagrams at random both ways
// costs the carrier time, never the connection, and no stream message.
func TestH3SessionCarriesOverALossyPath(t *testing.T) {
	for _, loss := range []float64{0.05, 0.1, 0.2, 0.3} {
		h3FailureSessionTest(t, h3FakePeerConfig{streamOnly: true}, func(t *testing.T, network *h3FakeNetwork, peer *h3FakePeer, fixture *h3FailureFixture) {
			// a fixed seed: the same datagrams are lost in every run
			lost := mathrand.New(mathrand.NewPCG(1, uint64(loss*100)))
			network.setRule(func(h3FakePacket) bool { return loss <= lost.Float64() })
			const messageCount = 100
			sent := int64(0)
			took := fixture.waitFor(5*time.Minute, func() bool {
				for sent < messageCount && fixture.offer(4096) {
					sent += 1
				}
				return peer.readCount() == messageCount
			})
			if took < 0 || fixture.withdrawCount.Load() != 0 {
				t.Errorf("loss %.2f: the platform read %d of %d messages in %s, withdrawn %d", loss, peer.readCount(), messageCount, took, fixture.withdrawCount.Load())
			}
		})
	}
}
