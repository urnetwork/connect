// The hold of a QUIC carrier mode on a network that ends its connections right
// after their handshake (transport_h3_path_hold.go): the hold's own counting,
// then Auto transports on the in-memory network and virtual clock of
// h3_failure_fixture_test.go, whose path lets each H3 handshake through and
// goes silent a second after the platform answers the auth.
package connect

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
)

func testingH3PathHoldEnd(lifetime time.Duration, silent bool) h3ConnectionEnd {
	return h3ConnectionEnd{
		lifetime:    lifetime,
		idleTimeout: 20 * time.Second,
		silent:      silent,
	}
}

// A hold, and an h1 connection that has carried for an hour beside it.
func testingH3PathHoldWithCarrier(now time.Time) (*h3PathHold, *H3PathHoldSettings, uint64) {
	settings := DefaultH3PathHoldSettings()
	pathHold := newH3PathHold(*settings)
	generation := pathHold.generation()
	pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1}, generation, now.Add(-time.Hour))
	return pathHold, settings, generation
}

// EarlyDeathCount early deaths in a row hold the mode for HoldTimeout; after a
// hold, one early death holds it again for twice as long, up to HoldMaxTimeout.
func TestH3PathHoldHoldsAfterEarlyDeathsAndDoubles(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	pathHold, settings, generation := testingH3PathHoldWithCarrier(now)
	key := h3PathHoldKey{mode: TransportModeH3}

	for i := range settings.EarlyDeathCount - 1 {
		if hold := pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now); hold != 0 {
			t.Fatalf("early death %d held for %s", i+1, hold)
		}
		now = now.Add(30 * time.Second)
	}
	want := settings.HoldTimeout
	for range 8 {
		hold := pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now)
		if hold != want {
			t.Fatalf("hold = %s, want %s", hold, want)
		}
		if heldUntil, _ := pathHold.heldUntil(key, now.Add(hold-time.Millisecond)); !heldUntil.Equal(now.Add(hold)) {
			t.Fatalf("held until %s, want %s", heldUntil, now.Add(hold))
		}
		if heldUntil, _ := pathHold.heldUntil(key, now.Add(hold)); !heldUntil.IsZero() {
			t.Fatalf("the hold outlived its end")
		}
		// a connection made before the hold that dies in it starts no hold
		if extra := pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now.Add(hold/2)); extra != 0 {
			t.Fatalf("a death inside the hold held again for %s", extra)
		}
		now = now.Add(hold + 25*time.Second)
		want = min(2*want, settings.HoldMaxTimeout)
	}
}

// A connection that outlived the early window ends the holds, however it
// ended; ends that say nothing of the path count as neither.
func TestH3PathHoldCountsOnlySilentEarlyDeaths(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	pathHold, settings, generation := testingH3PathHoldWithCarrier(now)
	key := h3PathHoldKey{mode: TransportModeH3}
	earlyDeath := testingH3PathHoldEnd(25*time.Second, true)
	early := func() time.Duration {
		now = now.Add(30 * time.Second)
		return pathHold.noteEnd(key, generation, earlyDeath, now)
	}

	if early() != 0 {
		t.Fatalf("one early death held")
	}
	// neither: a close of the platform, a network change or hold of the
	// transport, and an end on the network before this one
	neutralEnds := []h3ConnectionEnd{
		testingH3PathHoldEnd(5*time.Second, false),
		{lifetime: 25 * time.Second, idleTimeout: 20 * time.Second, silent: true, closedLocally: true},
	}
	for _, end := range neutralEnds {
		now = now.Add(30 * time.Second)
		if hold := pathHold.noteEnd(key, generation, end, now); hold != 0 {
			t.Fatalf("end %+v held for %s", end, hold)
		}
	}
	if hold := pathHold.noteEnd(key, generation+1, earlyDeath, now); hold != 0 {
		t.Fatalf("an end on another network held for %s", hold)
	}
	if early() != settings.HoldTimeout {
		t.Fatalf("the second early death in a row did not hold")
	}

	// a healthy connection, however it ended, ends the holds at once, and
	// wakes what waits them out
	_, notify := pathHold.heldUntil(key, now)
	now = now.Add(time.Second)
	healthy := testingH3PathHoldEnd(20*time.Second+settings.EarlySilenceTimeout, true)
	if hold := pathHold.noteEnd(key, generation, healthy, now); hold != 0 {
		t.Fatalf("a healthy connection held for %s", hold)
	}
	select {
	case <-notify:
	default:
		t.Fatalf("the end of the hold woke nothing")
	}
	if heldUntil, _ := pathHold.heldUntil(key, now); !heldUntil.IsZero() {
		t.Fatalf("held after a healthy connection")
	}
	if early() != 0 {
		t.Fatalf("one early death after a healthy connection held")
	}
	if early() != settings.HoldTimeout {
		t.Fatalf("after a healthy connection the holds did not start over")
	}
	// other modes and families are their own
	for _, otherKey := range []h3PathHoldKey{{mode: TransportModeH3Dns}, {mode: TransportModeH3, ipFamily: 6}} {
		if heldUntil, _ := pathHold.heldUntil(otherKey, now); !heldUntil.IsZero() {
			t.Fatalf("%+v is held", otherKey)
		}
	}
}

// A hold holds the mode only while another mode carries on its family: a
// connection up for CarrierProvenTimeout, or one that ended with its peer
// still heard within CarrierRecentTimeout. Nothing else that is up counts.
func TestH3PathHoldHoldsOnlyWhileAnotherModeCarries(t *testing.T) {
	settings := DefaultH3PathHoldSettings()
	pathHold := newH3PathHold(*settings)
	key := h3PathHoldKey{mode: TransportModeH3}
	now := time.Unix(1_000_000, 0)
	generation := pathHold.generation()
	for range settings.EarlyDeathCount {
		now = now.Add(30 * time.Second)
		pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now)
	}
	holdEndTime := now.Add(settings.HoldTimeout)
	held := func(at time.Time) time.Time {
		heldUntil, _ := pathHold.heldUntil(key, at)
		return heldUntil
	}
	if !held(now).IsZero() {
		t.Fatalf("held with nothing else up")
	}
	// the held mode itself, another family, and a connection too young to
	// have outlived an early death show nothing
	pathHold.noteCarrierUp(key, generation, now.Add(-time.Hour))
	pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1, ipFamily: 6}, generation, now.Add(-time.Hour))
	h1Token := pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1}, generation, now)
	if !held(now).IsZero() || !held(now.Add(settings.CarrierProvenTimeout-time.Millisecond)).IsZero() {
		t.Fatalf("held by a carrier that shows nothing")
	}
	now = now.Add(settings.CarrierProvenTimeout)
	if !held(now).Equal(holdEndTime) {
		t.Fatalf("held until %s beside a proven h1, want %s", held(now), holdEndTime)
	}
	// h1 goes silent: the hold no longer holds, and what waits it out wakes
	_, notify := pathHold.heldUntil(key, now)
	pathHold.noteCarrierDown(h1Token, false, now)
	select {
	case <-notify:
	default:
		t.Fatalf("the end of the carrier woke nothing")
	}
	if !held(now).IsZero() {
		t.Fatalf("held after the carrier went silent")
	}
	// a dns carrier that a better mode replaced, its peer heard: it counts
	// for CarrierRecentTimeout after its end
	dnsToken := pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH3Dns}, generation, now)
	now = now.Add(time.Second)
	pathHold.noteCarrierDown(dnsToken, true, now)
	recentEndTime := now.Add(settings.CarrierRecentTimeout)
	want := holdEndTime
	if recentEndTime.Before(want) {
		want = recentEndTime
	}
	if !held(now).Equal(want) {
		t.Fatalf("held until %s after a replaced dns carrier, want %s", held(now), want)
	}
	if !held(recentEndTime).IsZero() {
		t.Fatalf("held past the recent carrier")
	}
}

// A network change ends every hold at once, wakes what waits it out, and
// counts no connection of the network before.
func TestH3PathHoldEndsOnANetworkChange(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	pathHold, settings, generation := testingH3PathHoldWithCarrier(now)
	key := h3PathHoldKey{mode: TransportModeH3}
	h1Token := pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1}, generation, now.Add(-time.Hour))
	for range settings.EarlyDeathCount {
		now = now.Add(30 * time.Second)
		pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now)
	}
	heldUntil, notify := pathHold.heldUntil(key, now)
	if heldUntil.IsZero() {
		t.Fatalf("not held")
	}
	pathHold.networkChanged()
	select {
	case <-notify:
	default:
		t.Fatalf("the network change woke nothing")
	}
	if heldUntil, _ := pathHold.heldUntil(key, now); !heldUntil.IsZero() {
		t.Fatalf("held after the network change")
	}
	// the old network's connections count for nothing
	pathHold.noteCarrierDown(h1Token, true, now)
	if token := pathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1}, generation, now.Add(-time.Hour)); token != 0 {
		t.Fatalf("a connection of the old network counted")
	}
	for range settings.EarlyDeathCount {
		now = now.Add(30 * time.Second)
		if hold := pathHold.noteEnd(key, generation, testingH3PathHoldEnd(25*time.Second, true), now); hold != 0 {
			t.Fatalf("an end on the old network held for %s", hold)
		}
	}
	// the strategy forgets on its network change listener and a new id
	strategySettings := DefaultClientStrategySettings()
	strategySettings.Log = NewNoopLogger()
	strategy := NewClientStrategy(context.Background(), strategySettings)
	defer strategy.Close()
	for _, change := range []func(){strategy.networkChanged, func() { strategy.SetNetworkId("synthetic-network") }} {
		strategyGeneration := strategy.h3PathHold.generation()
		change()
		if strategy.h3PathHold.generation() == strategyGeneration {
			t.Fatalf("the strategy kept its network's holds")
		}
	}
}

// An Auto transport that prefers H3 to H1, the H1 it falls back to, and a path
// whose H3 flows go silent a second after the platform answers the auth while
// hostile is set.
type h3PathHoldFixture struct {
	t       *testing.T
	network *h3FakeNetwork
	peer    *h3FakePeer
	h1      *h3FallbackH1
	fixture *h3FailureFixture
	// the host has no H3 socket to give: an H3 dial fails before it makes one
	refuseH3 atomic.Bool
	// the path drops the flows of each H3 connection a second after its auth
	hostile atomic.Bool
	// the H3 flow of the newest connection is dropped
	silent atomic.Bool

	stateLock sync.Mutex
	// platform connections accepted while one the platform accepted before
	// was still open
	platformOverlapCount int
	// client dials made while an earlier H3 socket of the transport was open
	clientOverlapCount int
}

// Runs the test on the fixture. With refuseH3 the host has no H3 socket to
// give from the transport's start: the transport, which prefers H3, makes its
// first H3 dial the moment it starts, at the virtual instant the test starts
// at, so a refusal the test set itself could come after that dial had its
// socket, and H3 would then carry the healthy path.
func h3PathHoldTest(t *testing.T, refuseH3 bool, run func(t *testing.T, test *h3PathHoldFixture)) {
	t.Helper()
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		test := &h3PathHoldFixture{t: t, network: network}
		test.refuseH3.Store(refuseH3)
		network.setRule(func(h3FakePacket) bool { return !test.silent.Load() })
		test.peer = newH3FakePeer(t, network, authority, h3FakePeerConfig{serve: test.serve})
		test.h1 = &h3FallbackH1{t: t}
		test.h1.up.Store(true)
		test.fixture = newH3FailureFixtureWithMode(t, network, authority, []netip.AddrPort{h3FailurePlatformV4}, TransportModeAuto, test.h1.dial, func(settings *PlatformTransportSettings) {
			settings.EnableH1Plus = false
			settings.ModePreferences = map[TransportMode]int{TransportModeH3: 1, TransportModeH1: 2}
			newSocket := settings.H3PacketConnFactory
			settings.H3PacketConnFactory = func(ctx context.Context) (net.PacketConn, error) {
				if test.refuseH3.Load() {
					return nil, errors.New("synthetic: no udp socket")
				}
				sockets, _ := network.clientSocketsMade()
				for _, socket := range sockets {
					if !socket.isClosed() {
						test.stateLock.Lock()
						test.clientOverlapCount += 1
						test.stateLock.Unlock()
						break
					}
				}
				// a new flow, which the path carries until its auth
				test.silent.Store(false)
				return newSocket(ctx)
			}
		})
		t.Cleanup(test.h1.down)
		run(t, test)
	})
}

// The platform's session: the auth answered, the heartbeat, and the frames
// read. On a hostile path the flow goes silent a second after the auth.
func (self *h3PathHoldFixture) serve(peer *h3FakePeer, conn *quic.Conn) {
	func() {
		peer.stateLock.Lock()
		defer peer.stateLock.Unlock()
		for _, other := range peer.conns {
			if other != conn && other.Context().Err() == nil {
				self.stateLock.Lock()
				self.platformOverlapCount += 1
				self.stateLock.Unlock()
				return
			}
		}
	}()
	stream, authBytes := peer.readAuth(conn)
	if stream == nil {
		return
	}
	if !peer.answerAuth(conn, stream, authBytes) {
		return
	}
	peer.sessionCount.Add(1)
	if self.hostile.Load() {
		time.AfterFunc(time.Second, func() { self.silent.Store(true) })
	}
	go func() {
		for {
			select {
			case <-conn.Context().Done():
				return
			case <-time.After(h3FakePeerHeartbeat):
			}
			if peer.write(stream, nil) != nil {
				return
			}
		}
	}()
	peer.readFrames(stream)
}

func (self *h3PathHoldFixture) mode() TransportMode {
	mode, _ := self.fixture.transport.activeMode()
	return mode
}

// H3 dials made so far, and how many of their sockets have closed.
func (self *h3PathHoldFixture) h3Dials() (dialCount int, closedCount int, times []time.Time) {
	sockets, times := self.network.clientSocketsMade()
	for _, socket := range sockets {
		if socket.isClosed() {
			closedCount += 1
		}
	}
	return len(sockets), closedCount, times
}

// Waits for the H3 connection of dial `count` to die, and returns when it did.
func (self *h3PathHoldFixture) waitForDeath(count int, timeout time.Duration) time.Time {
	self.t.Helper()
	if took := self.fixture.waitFor(timeout, func() bool {
		_, closedCount, _ := self.h3Dials()
		return count <= closedCount
	}); took < 0 {
		dialCount, closedCount, _ := self.h3Dials()
		self.t.Fatalf("H3 connection %d not dead after %s: %d dials, %d closed", count, timeout, dialCount, closedCount)
	}
	return time.Now()
}

// H1 carries alone until it has been up long enough to show it carries, with
// no H3 socket to be had since the transport started (h3PathHoldTest's
// refuseH3); then H3 can dial again, on a path whose flows die right after
// their handshake.
func (self *h3PathHoldFixture) h1CarriesThenHostileH3() {
	self.t.Helper()
	if !self.refuseH3.Load() {
		self.t.Fatalf("the transport started with an H3 socket to give")
	}
	if took := self.fixture.waitFor(time.Minute, func() bool { return self.mode() == TransportModeH1 }); took < 0 {
		self.t.Fatalf("H1 did not carry")
	}
	time.Sleep(2 * DefaultH3PathHoldSettings().CarrierProvenTimeout)
	if dialCount, _, _ := self.h3Dials(); dialCount != 0 || self.mode() != TransportModeH1 {
		self.t.Fatalf("%d H3 dials without a socket, carrier %q", dialCount, self.mode())
	}
	self.hostile.Store(true)
	self.refuseH3.Store(false)
}

// A network that lets each H3 handshake through and then drops the flow costs
// an Auto transport EarlyDeathCount early deaths of H3, while H1 carries. Then
// H1 carries it for the hold, in which H3 dials nothing.
func TestH3PathHoldFallsBackToH1AfterEarlyDeaths(t *testing.T) {
	h3PathHoldTest(t, true, func(t *testing.T, test *h3PathHoldFixture) {
		holdSettings := DefaultH3PathHoldSettings()
		test.h1CarriesThenHostileH3()
		holdStart := test.waitForDeath(holdSettings.EarlyDeathCount, 5*time.Minute)
		// the carrier comes back on H1 within its reconnect bound, and stays
		h1Bound := test.fixture.settings.ReconnectMaxTimeout + time.Second
		for time.Since(holdStart) < holdSettings.HoldTimeout-time.Second {
			time.Sleep(time.Second)
			synctest.Wait()
			if dialCount, _, _ := test.h3Dials(); dialCount != holdSettings.EarlyDeathCount {
				t.Fatalf("%d H3 dials %s into the hold, want the %d that died early", dialCount, time.Since(holdStart), holdSettings.EarlyDeathCount)
			}
			if h1Bound <= time.Since(holdStart) && test.mode() != TransportModeH1 {
				t.Fatalf("the carrier is %q %s into the hold, want h1", test.mode(), time.Since(holdStart))
			}
		}
	})
}

// With nothing else to carry the transport, H3 dials on at its own pace,
// however early its connections die: on a network where it gives the only
// seconds of service, it keeps giving them. Once H1 comes up and carries, the
// hold those deaths built holds H3 off.
func TestH3PathHoldDialsOnWhileNothingElseCarries(t *testing.T) {
	h3PathHoldTest(t, false, func(t *testing.T, test *h3PathHoldFixture) {
		holdSettings := DefaultH3PathHoldSettings()
		test.h1.down()
		test.hostile.Store(true)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		dialCount, closedCount, times := test.h3Dials()
		if dialCount < 15 || closedCount < dialCount-1 {
			t.Fatalf("%d H3 dials, %d dead, in 10 minutes with nothing else up", dialCount, closedCount)
		}
		for i := 1; i < len(times); i += 1 {
			// a round is the idle timeout, the keepalive and the re-dial
			if gap := times[i].Sub(times[i-1]); time.Minute < gap {
				t.Fatalf("H3 dial %d came %s after the one before, with nothing else up", i+1, gap)
			}
		}

		test.h1.up.Store(true)
		if took := test.fixture.waitFor(3*time.Minute, func() bool { return test.mode() == TransportModeH1 }); took < 0 {
			t.Fatalf("H1 did not carry once it was up")
		}
		// H1 shows it carries, and the next early death of H3 holds it
		time.Sleep(holdSettings.CarrierProvenTimeout + time.Minute)
		synctest.Wait()
		heldDialCount, _, _ := test.h3Dials()
		time.Sleep(holdSettings.HoldTimeout)
		synctest.Wait()
		if dialCount, _, _ := test.h3Dials(); dialCount != heldDialCount || test.mode() != TransportModeH1 {
			t.Fatalf("%d H3 dials in %s of the hold beside H1, carrier %q", dialCount-heldDialCount, holdSettings.HoldTimeout, test.mode())
		}
	})
}

// A healthy H3 path is never held: H3 carries the transport on one connection.
// A connection that dies of silence long after its handshake costs it no hold
// either: H3 dials again once the path answers.
func TestH3PathHoldNeverHoldsAHealthyPath(t *testing.T) {
	h3PathHoldTest(t, false, func(t *testing.T, test *h3PathHoldFixture) {
		if took := test.fixture.waitFor(10*time.Second, func() bool { return test.mode() == TransportModeH3 }); took < 0 {
			t.Fatalf("H3 did not carry")
		}
		for range 30 {
			time.Sleep(time.Minute)
			synctest.Wait()
			if dialCount, closedCount, _ := test.h3Dials(); dialCount != 1 || closedCount != 0 || test.mode() != TransportModeH3 {
				t.Fatalf("%d H3 dials, %d closed, carrier %q", dialCount, closedCount, test.mode())
			}
		}
		// five connections, each a minute old when its path goes silent, until
		// ten seconds after it died
		newest := func() *h3FakeSocket {
			sockets, _ := test.network.clientSocketsMade()
			return sockets[len(sockets)-1]
		}
		for death := range 5 {
			live := newest()
			test.network.setRule(func(h3FakePacket) bool { return false })
			if took := test.fixture.waitFor(2*time.Minute, live.isClosed); took < 0 {
				t.Fatalf("death %d: the connection outlived its silence", death+1)
			}
			time.Sleep(10 * time.Second)
			test.network.setRule(func(h3FakePacket) bool { return !test.silent.Load() })
			if took := test.fixture.waitFor(10*time.Minute, func() bool {
				return !newest().isClosed() && test.mode() == TransportModeH3
			}); took < 0 || test.fixture.settings.ReconnectMaxTimeout+time.Second < took {
				t.Fatalf("death %d: H3 back %s after the path answered", death+1, took)
			}
			time.Sleep(time.Minute)
		}
	})
}

// The hold ends on time, and H3 dials once when it does. Dead early again, it
// is held twice as long; once the path carries the flows, H3 carries the
// transport again for good.
func TestH3PathHoldRetriesH3AfterTheBackoff(t *testing.T) {
	h3PathHoldTest(t, true, func(t *testing.T, test *h3PathHoldFixture) {
		holdSettings := DefaultH3PathHoldSettings()
		test.h1CarriesThenHostileH3()
		holdStart := test.waitForDeath(holdSettings.EarlyDeathCount, 5*time.Minute)
		hold := holdSettings.HoldTimeout
		for retry := range 3 {
			dialCount := holdSettings.EarlyDeathCount + retry + 1
			if retry == 2 {
				// the path carries the flows from here
				test.hostile.Store(false)
			}
			if took := test.fixture.waitFor(hold+time.Minute, func() bool {
				dials, _, _ := test.h3Dials()
				return dialCount <= dials
			}); took < 0 {
				t.Fatalf("retry %d: no H3 dial %s after the hold began", retry+1, hold+time.Minute)
			}
			_, _, times := test.h3Dials()
			// the death is seen within a millisecond of the virtual clock
			if waited := times[dialCount-1].Sub(holdStart); waited < hold-time.Second || hold+time.Second < waited {
				t.Fatalf("retry %d: H3 dialed %s after the hold began, want after %s", retry+1, waited, hold)
			}
			if retry < 2 {
				holdStart = test.waitForDeath(dialCount, time.Minute)
				hold = min(2*hold, holdSettings.HoldMaxTimeout)
			}
		}
		if took := test.fixture.waitFor(10*time.Second, func() bool { return test.mode() == TransportModeH3 }); took < 0 {
			t.Fatalf("H3 does not carry once the path does")
		}
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		if dialCount, closedCount, _ := test.h3Dials(); dialCount != holdSettings.EarlyDeathCount+3 || closedCount != dialCount-1 || test.mode() != TransportModeH3 {
			t.Fatalf("%d H3 dials, %d closed, carrier %q", dialCount, closedCount, test.mode())
		}
	})
}

// A dial never starts while an earlier H3 connection of the transport is open.
// With traffic, a silent path ends a connection at its write deadline, which
// the platform does not hear of, so a re-dial meets the platform still holding
// the given up connection; while H1 carries, the hold stops those re-dials
// after the early deaths it counts.
func TestH3PathHoldRedialsNeverOverlap(t *testing.T) {
	h3PathHoldTest(t, true, func(t *testing.T, test *h3PathHoldFixture) {
		holdSettings := DefaultH3PathHoldSettings()
		// traffic on the stream lane, as a busy carrier has
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
				test.fixture.offer(4096)
			}
		}()
		test.h1CarriesThenHostileH3()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		cancel()
		dialCount, _, _ := test.h3Dials()
		test.stateLock.Lock()
		platformOverlapCount := test.platformOverlapCount
		clientOverlapCount := test.clientOverlapCount
		test.stateLock.Unlock()
		if clientOverlapCount != 0 {
			t.Errorf("%d H3 dials while an earlier H3 socket was open", clientOverlapCount)
		}
		// the dials before the hold, and one at the end of each hold
		if maxDialCount := holdSettings.EarlyDeathCount + 3; maxDialCount < dialCount {
			t.Errorf("%d H3 dials in 10 minutes, want at most %d", dialCount, maxDialCount)
		}
		if maxOverlapCount := holdSettings.EarlyDeathCount - 1; maxOverlapCount < platformOverlapCount {
			t.Errorf("the platform held a given up connection at %d of %d dials, want at most %d", platformOverlapCount, dialCount, maxOverlapCount)
		}
	})
}
