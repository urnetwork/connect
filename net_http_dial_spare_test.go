package connect

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

// The pacing of a platform transport's h1 dial (net_http_dial_spare.go), by
// itself on a synctest clock: the tests report each attempt's progress as its
// dial does.

// The pacing of the transport's default timing, with nothing measured before
// the dial: a least wait of 1 s, two round trips for the tcp, and four for the
// tls and the upgrade.
func newTestingH1DialSpare(roundTrip time.Duration) *h1DialSpare {
	settings := DefaultPlatformTransportSettings()
	return newH1DialSpare(&h1DialTiming{
		roundTrip:           roundTrip,
		handshakeRoundTrips: settings.H1DialRoundTrips,
		tcpRoundTrips:       settings.H1TcpStallRoundTrips,
		maxTimeout:          settings.H1DialMaxTimeout,
		spareRoundTrips:     settings.H1HandshakeStallRoundTrips,
		spareMinTimeout:     settings.H1DialSpareMinTimeout,
		spareMaxTimeout:     settings.H1DialStallMaxTimeout,
	})
}

// One launched attempt: when the pacing admitted it, its context, and its end.
type testingSpareAttempt struct {
	admitted  chan struct{}
	admitTime time.Time
	ctx       context.Context
	end       func(final bool)
	ok        bool
}

// Launches an attempt, which waits for its place.
func launchTestingSpareAttempt(ctx context.Context, spare *h1DialSpare) *testingSpareAttempt {
	attempt := &testingSpareAttempt{admitted: make(chan struct{})}
	ticket := spare.ticket()
	go func() {
		attempt.ctx, attempt.end, attempt.ok = spare.acquire(ctx, ticket)
		attempt.admitTime = time.Now()
		close(attempt.admitted)
	}()
	return attempt
}

// Whether the attempt was admitted by now.
func (self *testingSpareAttempt) started() bool {
	synctest.Wait()
	select {
	case <-self.admitted:
		return self.ok
	default:
		return false
	}
}

// Reports the attempt's progress as its dial does.
func (self *testingSpareAttempt) observe(events ...TunDialEvent) {
	observer := tunDialObserver(self.ctx)
	for _, event := range events {
		observer(event)
	}
}

// One attempt dials at a time. Its name's resolution holds the spare, whose
// own resolution would wait on the same lookup; the spare starts beside it
// once its tls and upgrade have not ended within four of its tcp's round
// trips, at least 1 s; a third waits for one of the two to end, and starts at
// once when one does. The dial's result starts no more.
func TestH1DialSpareStartsOneAttemptAndASpare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		spare := newTestingH1DialSpare(0)
		startTime := time.Now()
		first := launchTestingSpareAttempt(ctx, spare)
		second := launchTestingSpareAttempt(ctx, spare)
		third := launchTestingSpareAttempt(ctx, spare)
		if !first.started() || second.started() {
			t.Fatalf("the first attempt did not start alone")
		}
		// a resolution of 3 s holds the spare
		first.observe(TunDialDnsStarted)
		time.Sleep(3 * time.Second)
		if second.started() {
			t.Fatalf("the spare started while the first attempt resolved its name")
		}
		// its tcp connects 50 ms after the answer: the spare is due 1 s after
		first.observe(TunDialDnsAnswered, TunDialTcpStarted)
		time.Sleep(50 * time.Millisecond)
		first.observe(TunDialTcpConnected)
		time.Sleep(999 * time.Millisecond)
		if second.started() {
			t.Fatalf("the spare started %s in, before the first attempt's tls and upgrade stalled", time.Since(startTime))
		}
		time.Sleep(time.Millisecond)
		if !second.started() {
			t.Fatalf("the spare did not start beside the stalled attempt")
		}
		if wait := second.admitTime.Sub(startTime); wait != 4050*time.Millisecond {
			t.Errorf("the spare started %s in, want 4.05 s", wait)
		}
		// two attempts dial: the third waits for one to end
		second.observe(TunDialTcpStarted)
		time.Sleep(10 * time.Millisecond)
		second.observe(TunDialTcpConnected)
		time.Sleep(10 * time.Second)
		if third.started() {
			t.Fatalf("a third attempt started beside two")
		}
		first.end(false)
		if !third.started() || third.admitTime.Sub(startTime) != 14060*time.Millisecond {
			t.Fatalf("the third attempt did not start as the first ended")
		}
		// the dial's result
		third.end(true)
		fourth := launchTestingSpareAttempt(ctx, spare)
		second.end(false)
		time.Sleep(time.Minute)
		if fourth.started() {
			t.Errorf("an attempt started after the dial had its result")
		}
		<-fourth.admitted
	})
}

// An attempt whose tcp has not connected within two of the round trips the
// dial knows, at least 1 s, gives its place to the next and dials on, so a
// path that drops the dial's packets reaches every dialer about as soon as a
// race of them all did. Its connection, if it comes, takes the place again,
// and the round trip its retransmitted syn measured scales its spare's wait to
// at most 10 s.
func TestH1DialSpareGivesAStalledTcpItsPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// the transport measured 800 ms before the dial: a tcp budget of 1.6 s
		spare := newTestingH1DialSpare(800 * time.Millisecond)
		startTime := time.Now()
		attempts := []*testingSpareAttempt{}
		for range 4 {
			attempts = append(attempts, launchTestingSpareAttempt(ctx, spare))
		}
		for i, attempt := range attempts {
			if !attempt.started() {
				t.Fatalf("attempt %d did not start", i)
			}
			if wait, want := attempt.admitTime.Sub(startTime), time.Duration(i)*1600*time.Millisecond; wait != want {
				t.Errorf("attempt %d started %s in, want %s", i, wait, want)
			}
			if i == len(attempts)-1 {
				break
			}
			attempt.observe(TunDialTcpStarted)
			time.Sleep(1599 * time.Millisecond)
			if attempts[i+1].started() {
				t.Fatalf("attempt %d started before attempt %d's tcp stalled", i+1, i)
			}
			time.Sleep(time.Millisecond)
		}
		// the first two connect late, 4.8 s in: they hold their places again,
		// and a fifth waits for the places
		attempts[0].observe(TunDialTcpConnected)
		attempts[1].observe(TunDialTcpConnected)
		fifth := launchTestingSpareAttempt(ctx, spare)
		if fifth.started() {
			t.Fatalf("a fifth attempt started beside three")
		}
		for _, attempt := range attempts[1:] {
			attempt.end(false)
		}
		time.Sleep(10*time.Second - time.Millisecond)
		if fifth.started() {
			t.Fatalf("the fifth attempt started %s in, before the first's 10 s budget past its connect", time.Since(startTime))
		}
		time.Sleep(time.Millisecond)
		if !fifth.started() {
			t.Fatalf("the fifth attempt did not start beside one stalled connection")
		}
	})
}

// A dial with no timing, as every dial but the platform transport's h1, keeps
// the strategy's race: every attempt starts at once.
func TestH1DialSpareWithoutTimingStartsEveryAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		spare := newH1DialSpare(nil)
		for i := range 4 {
			attempt := launchTestingSpareAttempt(context.Background(), spare)
			if !attempt.started() {
				t.Fatalf("attempt %d did not start at once", i)
			}
		}
	})
}

// A strategy of the count of dialers, all to the peer, as a platform dial's
// normal and resilient dialers reach one front.
func newH1SpareTestStrategy(t *testing.T, peer *h1DeadlinePeer, roundTrip time.Duration, count int) *ClientStrategy {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	settings := DefaultClientStrategySettings()
	dialers := map[*clientDialer]bool{}
	for i := range count {
		dialer := &websocket.Dialer{HandshakeTimeout: 5 * time.Second, NetDialTLSContext: peer.observedDial(roundTrip)}
		dialers[&clientDialer{
			description: fmt.Sprintf("spare-test-%d", i), minimumWeight: 1, settings: settings,
			dialTlsContext: dialer.NetDialTLSContext, websocketDialer: dialer,
		}] = true
	}
	return &ClientStrategy{
		ctx: ctx, log: loggerOrDefault(nil), settings: settings,
		dialers: dialers,
	}
}

// The strategy raced four of a platform dial's five dialers at once: four tcp
// connections, four tls handshakes and four upgrades for one logical dial. A
// dial the platform transport times makes one, at the same speed; and when
// that one's upgrade stalls, a spare beside it a second after its tcp
// connected, which connects.
func TestH1StrategyTimedDialMakesOneAttempt(t *testing.T) {
	const roundTrip = 50 * time.Millisecond
	settings := DefaultPlatformTransportSettings()
	timing := &h1DialTiming{
		handshakeRoundTrips: settings.H1DialRoundTrips,
		tcpRoundTrips:       settings.H1TcpStallRoundTrips,
		maxTimeout:          settings.H1DialMaxTimeout,
		spareRoundTrips:     settings.H1HandshakeStallRoundTrips,
		spareMinTimeout:     settings.H1DialSpareMinTimeout,
		spareMaxTimeout:     settings.H1DialStallMaxTimeout,
	}
	type spareCase struct {
		timed             bool
		blackholeAttempts int
		wantAttempts      int
		wantElapsed       time.Duration
	}
	for _, c := range []spareCase{
		{timed: false, blackholeAttempts: 0, wantAttempts: 4, wantElapsed: 3 * roundTrip},
		{timed: true, blackholeAttempts: 0, wantAttempts: 1, wantElapsed: 3 * roundTrip},
		{timed: true, blackholeAttempts: 1, wantAttempts: 2, wantElapsed: roundTrip + time.Second + 3*roundTrip},
	} {
		synctest.Test(t, func(t *testing.T) {
			resetH1UpgradeTestState(t)
			peer := newH1DeadlinePeer(t, roundTrip, http.StatusSwitchingProtocols)
			peer.dialDelay = 0
			peer.blackholeAttempts = c.blackholeAttempts
			strategy := newH1SpareTestStrategy(t, peer, roundTrip, 5)
			ctx := context.Background()
			if c.timed {
				ctx = withH1DialTiming(ctx, timing)
			}
			start := time.Now()
			conn, _, err := strategy.H1DialContextWithDialer(ctx, h1DeadlineAddress, nil, 65535, false, nil)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("%+v: the dial failed after %s: %v", c, elapsed, err)
			}
			defer conn.Close()
			synctest.Wait()
			if attempts := peer.snapshot(); len(attempts) != c.wantAttempts {
				t.Errorf("%+v: the dial made %d attempts, want %d", c, len(attempts), c.wantAttempts)
			}
			if elapsed != c.wantElapsed {
				t.Errorf("%+v: connected after %s, want %s", c, elapsed, c.wantElapsed)
			}
		})
	}
}
