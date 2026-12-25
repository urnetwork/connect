package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// The wait of an Auto transport's h3 carriers on h1's progress
// (PlatformTransport.waitH1DialProgress), by itself on a synctest clock: the
// tests write h1's progress as its runner and the attempts of its dial do. The
// carriers on a slow link are in transport_h1_dial_progress_network_test.go.

// A transport that is held by its owner, so that only the test moves h1.
func newH1ProgressTestTransport(
	t *testing.T,
	ctx context.Context,
	targetMode TransportMode,
) *carrierTestTransport {
	t.Helper()
	network := newCarrierTestNetwork(carrierTestLatency)
	certificate := newCarrierTestSpaceCertificate(t)
	strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
	settings := newCarrierTestTransportSettings(network, certificate.roots)
	settings.ReconnectJitter = DefaultPlatformTransportSettings().ReconnectJitter
	settings.StartDisabled = true
	// the test drives h1's dial by hand on the disabled transport, and its
	// election must run to hear it: claim and run while disabled, as before
	// claims were deferred to the first release
	settings.AcquireH1ClaimWhileDisabled = true
	return newCarrierTestTransport(ctx, strategy, settings, targetMode)
}

// How long the carrier of the mode waits on h1, and whether the wait ended
// with the context.
func (self *carrierTestTransport) waitH1DialProgress(ctx context.Context, mode TransportMode) (time.Duration, bool) {
	startTime := time.Now()
	waited := self.transport.waitH1DialProgress(ctx, mode)
	return time.Since(startTime), !waited
}

// h1's dial, as its runner and its attempts report it: the dial starts now
// and resolves its name, its tcp attempt begins after resolve, connects a
// round trip later, and the dial ends connected after handshake more, which
// the election hears 10 ms later. A negative resolve leaves the name
// resolving, a zero round trip the tcp unconnected, and a zero handshake the
// dial running.
func (self *carrierTestTransport) dialH1(resolve time.Duration, roundTrip time.Duration, handshake time.Duration) {
	generation, _ := self.transport.noteH1DialStart()
	observer := self.transport.h1DialObserver(generation)
	observer(TunDialDnsStarted)
	if resolve < 0 {
		return
	}
	time.AfterFunc(resolve, func() {
		observer(TunDialDnsAnswered)
		observer(TunDialTcpStarted)
	})
	if roundTrip <= 0 {
		return
	}
	time.AfterFunc(resolve+roundTrip, func() { observer(TunDialTcpConnected) })
	if handshake <= 0 {
		return
	}
	time.AfterFunc(resolve+roundTrip+handshake, func() {
		self.transport.noteH1DialEnd(generation, true)
	})
	time.AfterFunc(resolve+roundTrip+handshake+10*time.Millisecond, func() {
		self.transport.setModeAvailable(TransportModeH1, true)
	})
}

// Ends h1's connection as its runner does, before the election hears of it,
// and lets the election run.
func (self *carrierTestTransport) endH1(silence time.Duration, lost bool) {
	self.transport.noteH1ConnectionEnd(silence, lost)
	self.transport.setModeAvailable(TransportModeH1, false)
	synctest.Wait()
}

// Before h1 dials, the carriers wait its tcp budget, ModeInitialDelay with no
// round trip measured, from their wait's start, and each dns carrier a tier
// more. h1 and an explicit carrier never wait.
func TestWaitH1DialProgressBeforeH1Dials(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		auto := newH1ProgressTestTransport(t, ctx, TransportModeAuto)
		delay := auto.transport.settings.ModeInitialDelay
		for _, c := range []struct {
			mode TransportMode
			want time.Duration
		}{
			{mode: TransportModeH3, want: delay},
			{mode: TransportModeH3Dns, want: 2 * delay},
			{mode: TransportModeH3DnsPump, want: 3 * delay},
			{mode: TransportModeH1, want: 0},
		} {
			if wait, _ := auto.waitH1DialProgress(ctx, c.mode); wait != c.want {
				t.Errorf("%s waited %s before h1 dialed, want %s", c.mode, wait, c.want)
			}
		}

		explicit := newH1ProgressTestTransport(t, ctx, TransportModeH3)
		if wait, _ := explicit.waitH1DialProgress(ctx, TransportModeH3); wait != 0 {
			t.Errorf("an explicit h3 carrier waited %s", wait)
		}
		auto.close(t)
		explicit.close(t)
		carrierTestCancelAndWait(cancel)
	})
}

// h1's first dial at a 1.5 s round trip: its name resolves in 400 ms, its tcp
// connects a round trip later, inside the 2 s tcp budget from its attempt, and
// its tls and upgrade take two round trips more, inside the handshake budget of
// four and the dial's 5 s deadline. No carrier starts while it does. The fixed
// 2 s head start raced every such dial.
func TestWaitH1DialProgressHoldsTheCarriersThroughASlowH1Dial(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		auto := newH1ProgressTestTransport(t, ctx, TransportModeAuto)
		const roundTrip = 1500 * time.Millisecond
		auto.dialH1(400*time.Millisecond, roundTrip, 2*roundTrip)
		want := 400*time.Millisecond + 3*roundTrip + 10*time.Millisecond
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != want {
			t.Errorf("direct H3 waited %s beside an h1 dial inside its budget, want %s, until h1 carried", wait, want)
		}
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3Dns); wait != 0 {
			t.Errorf("h3dns waited %s beside h1 carrying", wait)
		}
		progress := auto.transport.h1Progress.Value()
		if progress.roundTrip != roundTrip {
			t.Errorf("h1 measured a round trip of %s, want %s", progress.roundTrip, roundTrip)
		}
		auto.close(t)
		carrierTestCancelAndWait(cancel)
	})
}

// h1's name resolution holds the carriers until it has resolved, at most
// H1DialStallMaxTimeout: they resolve their names through the same resolver,
// so a carrier that started meanwhile would race h1 from the answer on. A dial
// that reports no progress, as through a proxy, holds them its tcp budget from
// its start, as the fixed head start did.
func TestWaitH1DialProgressWaitsOnH1sNameResolution(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		auto := newH1ProgressTestTransport(t, ctx, TransportModeAuto)
		settings := auto.transport.settings
		delay := settings.ModeInitialDelay

		// a name that resolves in 3 s, past the 2 s the carriers waited before
		auto.dialH1(3*time.Second, 50*time.Millisecond, 100*time.Millisecond)
		want := 3*time.Second + 150*time.Millisecond + 10*time.Millisecond
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != want {
			t.Errorf("direct H3 waited %s beside h1's resolution, want %s, until h1 carried", wait, want)
		}
		auto.endH1(0, false)

		// a resolution that does not end
		auto.dialH1(-1, 0, 0)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != settings.H1DialStallMaxTimeout {
			t.Errorf("direct H3 waited %s beside a resolution that stalled, want %s", wait, settings.H1DialStallMaxTimeout)
		}
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3Dns); wait != delay {
			t.Errorf("h3dns waited %s past direct H3's wait, want its tier, %s", wait, delay)
		}

		// a dial that reports nothing; the round trip of the dial above
		auto.transport.noteH1DialStart()
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != delay {
			t.Errorf("direct H3 waited %s beside a dial that reports no progress, want %s", wait, delay)
		}
		auto.close(t)
		carrierTestCancelAndWait(cancel)
	})
}

// A dial whose tcp does not connect within its budget, or whose tls and
// upgrade stall within theirs, or cannot end before the dial's deadline,
// starts the carriers; the budgets scale with the round trip h1 measured on
// the network, at least 2 s and with at most 10 s from the round trips.
func TestWaitH1DialProgressStartsTheCarriersAtAStall(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		auto := newH1ProgressTestTransport(t, ctx, TransportModeAuto)
		settings := auto.transport.settings
		delay := settings.ModeInitialDelay

		// no round trip yet: the tcp budget is the floor, from the attempt
		auto.dialH1(time.Second, 0, 0)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != time.Second+delay {
			t.Errorf("direct H3 waited %s for a tcp that did not connect, want %s", wait, time.Second+delay)
		}
		// a tcp connect at a 50 ms round trip: the handshake budget is the
		// floor, so a stalled upgrade starts the carriers as the fixed 2 s did
		auto.dialH1(0, 50*time.Millisecond, 0)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != 50*time.Millisecond+delay {
			t.Errorf("direct H3 waited %s for a stalled upgrade at a 50 ms round trip", wait)
		}
		// a tcp connect at a 1.5 s round trip: four of them for tls and the
		// upgrade, and for the next dial's tcp two of them
		roundTrip := 1500 * time.Millisecond
		auto.dialH1(0, roundTrip, 0)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != roundTrip+time.Duration(settings.H1HandshakeStallRoundTrips)*roundTrip {
			t.Errorf("direct H3 waited %s for a stalled upgrade at a 1.5 s round trip", wait)
		}
		auto.dialH1(0, 0, 0)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != time.Duration(settings.H1TcpStallRoundTrips)*roundTrip {
			t.Errorf("direct H3 waited %s for a tcp at a measured 1.5 s round trip", wait)
		}
		// the dns carriers trail it by a tier each
		auto.dialH1(0, 0, 0)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3DnsPump); wait != time.Duration(settings.H1TcpStallRoundTrips)*roundTrip+2*delay {
			t.Errorf("h3dnspump waited %s for a tcp at a measured 1.5 s round trip", wait)
		}
		// a tcp that connected after 1.8 s: tls and the upgrade, two round
		// trips, end at 5.4 s, past the strategy's 5 s handshake timeout,
		// which ended such a dial there, but inside the deadline the round
		// trips past the connect give it (http_upgrade_deadline.go), so the
		// carriers wait out the handshake budget of four
		roundTrip = 1800 * time.Millisecond
		auto.dialH1(0, roundTrip, 0)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != roundTrip+time.Duration(settings.H1HandshakeStallRoundTrips)*roundTrip {
			t.Errorf("direct H3 waited %s beside a dial that makes its deadline at a 1.8 s round trip, want %s", wait, roundTrip+time.Duration(settings.H1HandshakeStallRoundTrips)*roundTrip)
		}
		// a tcp that connected after 3.5 s, inside the tcp budget of two of
		// the 1.8 s round trips: tls and the upgrade end at 10.5 s, inside the
		// 15 s the round trips extend the deadline to at most, and the
		// carriers wait at most 10 s past the connect
		auto.dialH1(0, 3500*time.Millisecond, 0)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != 3500*time.Millisecond+settings.H1DialStallMaxTimeout {
			t.Errorf("direct H3 waited %s beside a dial that makes its deadline at a 3.5 s round trip", wait)
		}
		// a tcp that connected after 6 s, inside the tcp budget of two of the
		// 3.5 s round trips: tls and the upgrade would end at 18 s, past the
		// 15 s, where the dial fails. The carriers start at the connect.
		auto.dialH1(0, 6*time.Second, 0)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != 6*time.Second {
			t.Errorf("direct H3 waited %s beside a dial that cannot make its deadline, want 6 s", wait)
		}
		// with a dial deadline of 30 s, a tcp that connected after 5 s: the
		// round trips add at most 10 s to the upgrade's budget. The wait
		// starts after the connect, which the tcp budget would have ended
		// first.
		auto.transport.clientStrategy.settings.HandshakeTimeout = 30 * time.Second
		auto.dialH1(0, 5*time.Second, 0)
		time.Sleep(6 * time.Second)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != 5*time.Second+settings.H1DialStallMaxTimeout-6*time.Second {
			t.Errorf("direct H3 waited %s for a stalled upgrade at a 5 s round trip", wait)
		}
		auto.close(t)
		carrierTestCancelAndWait(cancel)
	})
}

// After h1 lost a connection whose peer was heard to its end, as when a server
// restarts or drains, direct H3 waits too: for h1's longest re-dial spread and
// its tcp budget while h1 has not dialed, and on its dial once it has. A
// connection whose path went silent holds nothing, and one a hold closed holds
// from its end.
func TestWaitH1DialProgressAfterALostH1Connection(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		auto := newH1ProgressTestTransport(t, ctx, TransportModeAuto)
		settings := auto.transport.settings
		delay := settings.ModeInitialDelay
		connected := func() {
			t.Helper()
			auto.dialH1(0, 10*time.Millisecond, 10*time.Millisecond)
			time.Sleep(time.Second)
			if mode, _ := auto.transport.activeMode(); mode != TransportModeH1 {
				t.Fatalf("h1 did not carry: the active mode is %s", mode)
			}
		}

		connected()
		auto.endH1(0, true)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != settings.ReconnectJitter+delay {
			t.Errorf("direct H3 waited %s after a lost h1 that did not dial again, want %s", wait, settings.ReconnectJitter+delay)
		}

		connected()
		auto.endH1(0, true)
		time.AfterFunc(time.Second, func() { auto.dialH1(0, 0, 0) })
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3Dns); wait != time.Second+2*delay {
			t.Errorf("h3dns waited %s after a lost h1 that dialed again 1 s later, want %s", wait, time.Second+2*delay)
		}

		connected()
		auto.endH1(settings.WriteTimeout, true)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != 0 {
			t.Errorf("direct H3 waited %s after h1's path went silent", wait)
		}

		connected()
		auto.endH1(0, false)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != delay {
			t.Errorf("direct H3 waited %s after a hold closed h1, want %s", wait, delay)
		}
		auto.close(t)
		carrierTestCancelAndWait(cancel)
	})
}

// The wait ends once h1 has failed on the network, direct H3's at once and a
// dns carrier's a tier later; once a better mode carries the transport; and
// with its context.
func TestWaitH1DialProgressEndsEarly(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		auto := newH1ProgressTestTransport(t, ctx, TransportModeAuto)
		delay := auto.transport.settings.ModeInitialDelay

		auto.dialH1(0, 0, 0)
		time.AfterFunc(time.Second, func() { auto.transport.setH1DialFailed(true) })
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != time.Second {
			t.Errorf("direct H3 waited %s past an h1 that failed 1 s in", wait)
		}
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3Dns); wait != delay {
			t.Errorf("h3dns waited %s past an h1 that failed, want its tier, %s", wait, delay)
		}
		// h1 dials again on the network where it failed: the carriers do not
		// wait on its retries
		auto.dialH1(0, 0, 0)
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != 0 {
			t.Errorf("direct H3 waited %s on a retry of an h1 that failed", wait)
		}
		auto.transport.setH1DialFailed(false)

		auto.dialH1(0, 0, 0)
		time.AfterFunc(time.Second, func() { auto.transport.setModeAvailable(TransportModeH1, true) })
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != time.Second {
			t.Errorf("direct H3 waited %s past h1 carrying", wait)
		}
		auto.transport.setModeAvailable(TransportModeH1, false)
		synctest.Wait()

		auto.dialH1(0, 0, 0)
		waitCtx, waitCancel := context.WithCancel(ctx)
		time.AfterFunc(time.Second, waitCancel)
		if wait, ended := auto.waitH1DialProgress(waitCtx, TransportModeH3); wait != time.Second || !ended {
			t.Errorf("direct H3 waited %s past its context, ended %t", wait, ended)
		}
		auto.close(t)
		carrierTestCancelAndWait(cancel)
	})
}

// A network change starts h1's progress over: the round trip measured on the
// old path no longer scales the budgets, an attempt of the dial on the old
// path reports nothing, and the carriers wait from the change. A failure on
// the old path is forgotten.
func TestWaitH1DialProgressStartsOverAtANetworkChange(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		auto := newH1ProgressTestTransport(t, ctx, TransportModeAuto)
		delay := auto.transport.settings.ModeInitialDelay

		// a 1.5 s round trip on the old path, and a dial there whose tcp then
		// connects after the change
		auto.dialH1(0, 1500*time.Millisecond, 10*time.Millisecond)
		time.Sleep(5 * time.Second)
		auto.endH1(0, false)
		oldGeneration, _ := auto.transport.noteH1DialStart()
		auto.transport.setH1DialFailed(true)
		auto.transport.Kick()
		auto.transport.h1DialObserver(oldGeneration)(TunDialTcpStarted)
		auto.transport.h1DialObserver(oldGeneration)(TunDialTcpConnected)
		progress := auto.transport.h1Progress.Value()
		if progress.roundTrip != 0 || progress.failed || progress.dialing || !progress.tcpConnectTime.IsZero() {
			t.Errorf("after the change h1's progress kept the old path's: %+v", progress)
		}
		if wait, _ := auto.waitH1DialProgress(ctx, TransportModeH3); wait != delay {
			t.Errorf("direct H3 waited %s after the change, want %s", wait, delay)
		}
		auto.close(t)
		carrierTestCancelAndWait(cancel)
	})
}
