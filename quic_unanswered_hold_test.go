package connect

// quic_unanswered_hold_test.go -- the QUIC hold's judgment of a path, its
// probes and its network changes, and the carriers that ask it
// (quic_unanswered_hold.go). transport_quic_unanswered_test.go holds the
// field case.

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go"
)

// Once the hold forms, one probe carrier starts when its wait is over; an
// unanswered probe doubles the wait; a network change starts carriers at once
// and judges the new network from the start.
func TestPlatformTransportProbesAHeldQuicPathAndResumesOnANetworkChange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategySettings := DefaultClientStrategySettings()
	strategySettings.QuicUnansweredHandshakeCount = 2
	strategySettings.QuicUnansweredProbeTimeout = time.Hour
	strategySettings.QuicUnansweredProbeMaxTimeout = 4 * time.Hour
	log := &captureLogger{enabled: true}
	strategySettings.Log = log
	strategy := NewClientStrategy(ctx, strategySettings)
	t.Cleanup(strategy.Close)
	clock := &quicHoldTestClock{now: time.Now()}
	strategy.quicUnansweredHold.now = clock.Now

	var carrierCount atomic.Int64
	waits := make(chan quicHoldTestWait, 4)
	newQuicHoldTestTransport(t, ctx, strategy, TransportModeH3, &carrierCount, make(chan int64), waits, nil)

	nextWait := func() quicHoldTestWait {
		t.Helper()
		select {
		case wait := <-waits:
			return wait
		case <-time.After(60 * time.Second):
			t.Fatalf("no wait for a probe; %d carriers started", carrierCount.Load())
			return quicHoldTestWait{}
		}
	}

	first := nextWait()
	if first.delay != time.Hour || carrierCount.Load() != 2 {
		t.Fatalf("first wait %s after %d carriers, want an hour after 2", first.delay, carrierCount.Load())
	}
	if lines := captureLoggerLinesWith(log, "[quic]ipv4 udp/4433 quic held after 2 unanswered handshakes"); len(lines) != 1 {
		t.Fatalf("hold lines = %q, want one", lines)
	}

	// the probe comes due: exactly one carrier, unanswered, then twice the wait
	clock.Advance(time.Hour)
	first.end <- time.Now()
	second := nextWait()
	if second.delay != 2*time.Hour || carrierCount.Load() != 3 {
		t.Fatalf("wait after the probe %s with %d carriers, want two hours with 3", second.delay, carrierCount.Load())
	}
	if lines := captureLoggerLinesWith(log, "probe unanswered: next probe in 2h0m0s"); len(lines) != 1 {
		t.Fatalf("probe lines = %q, want one", lines)
	}

	// a network change: carriers start at once, and the new network holds
	// the path afresh, at the base wait
	NetworkChanged()
	third := nextWait()
	if third.delay != time.Hour || carrierCount.Load() != 5 {
		t.Fatalf("wait on the new network %s after %d carriers, want an hour after 5", third.delay, carrierCount.Load())
	}
}

// A settable clock for the hold.
type quicHoldTestClock struct {
	stateLock sync.Mutex
	now       time.Time
}

func (self *quicHoldTestClock) Now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.now
}

func (self *quicHoldTestClock) Advance(duration time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.now = self.now.Add(duration)
}

func newTestingQuicUnansweredHold(unansweredMax int, probeTimeout time.Duration, probeMaxTimeout time.Duration) (*quicUnansweredHold, *quicHoldTestClock, *captureLogger) {
	log := &captureLogger{enabled: true}
	hold := newQuicUnansweredHold(&ClientStrategySettings{
		QuicUnansweredHandshakeCount:  unansweredMax,
		QuicUnansweredProbeTimeout:    probeTimeout,
		QuicUnansweredProbeMaxTimeout: probeMaxTimeout,
	}, log)
	clock := &quicHoldTestClock{now: time.Unix(1_800_000_000, 0)}
	hold.now = clock.Now
	return hold, clock, log
}

// Admits an attempt on path and reports its outcome, failing when the hold
// refuses it.
func admitAndReport(t *testing.T, hold *quicUnansweredHold, path quicPath, outcome quicHandshakeOutcome) {
	t.Helper()
	ticket, admitted := hold.admit(path, nil)
	if !admitted {
		t.Fatalf("%s refused", path)
	}
	ticket.report(outcome)
}

// A path is held after the unanswered handshakes in a row; an answer between
// them starts the count again; other paths, families and the dns kind of the
// same port are judged on their own.
func TestQuicUnansweredHoldHoldsAPathAfterUnansweredHandshakes(t *testing.T) {
	hold, _, log := newTestingQuicUnansweredHold(3, time.Minute, time.Hour)
	plain4 := quicPath{ipFamily: 4, port: 443}
	dns4 := quicPath{ipFamily: 4, port: 443, dns: true}
	plain6 := quicPath{ipFamily: 6, port: 443}
	other4 := quicPath{ipFamily: 4, port: 8443}

	admitAndReport(t, hold, plain4, quicHandshakeUnanswered)
	admitAndReport(t, hold, plain4, quicHandshakeUnanswered)
	admitAndReport(t, hold, plain4, quicHandshakeAnswered)
	admitAndReport(t, hold, plain4, quicHandshakeUnanswered)
	admitAndReport(t, hold, plain4, quicHandshakeUnanswered)
	if hold.refuses(plain4, nil) {
		t.Fatal("held after two unanswered handshakes since an answer, with three needed")
	}
	admitAndReport(t, hold, plain4, quicHandshakeUnanswered)
	if !hold.refuses(plain4, nil) {
		t.Fatal("not held after three unanswered handshakes in a row")
	}
	if _, admitted := hold.admit(plain4, nil); admitted {
		t.Fatal("a held path admitted an attempt before its probe")
	}
	for _, path := range []quicPath{dns4, plain6, other4} {
		if hold.refuses(path, nil) {
			t.Fatalf("%s held by another path's handshakes", path)
		}
	}
	if admissible, untilProbe, _ := hold.waitState([]quicPath{plain4}); admissible || untilProbe != time.Minute {
		t.Fatalf("wait state of the held path = %t %s, want held for a minute", admissible, untilProbe)
	}
	if admissible, _, _ := hold.waitState([]quicPath{plain4, plain6}); !admissible {
		t.Fatal("a dial with one path open was not admissible")
	}
	if lines := captureLoggerLinesWith(log, "[quic]ipv4 udp/443 quic held after 3 unanswered handshakes"); len(lines) != 1 {
		t.Fatalf("hold lines = %q, want one", lines)
	}

	// non-positive never holds
	never, _, _ := newTestingQuicUnansweredHold(0, time.Minute, time.Hour)
	for range 10 {
		admitAndReport(t, never, plain4, quicHandshakeUnanswered)
	}
	if never.refuses(plain4, nil) {
		t.Fatal("a hold with no count held a path")
	}
	// a nil hold admits everything
	var none *quicUnansweredHold
	if ticket, admitted := none.admit(plain4, nil); !admitted || ticket != nil {
		t.Fatal("a nil hold refused or ticketed an attempt")
	}
	if none.refuses(plain4, nil) {
		t.Fatal("a nil hold refused a path")
	}
	none.networkChanged()
}

// A held path lets exactly one probe through once its wait is over; an
// unanswered probe doubles the wait up to the cap; an answered probe ends the
// hold; a probe that said nothing lets the next attempt probe.
func TestQuicUnansweredHoldLetsOneProbeThroughAndDoublesTheWait(t *testing.T) {
	hold, clock, log := newTestingQuicUnansweredHold(1, time.Minute, 3*time.Minute)
	path := quicPath{ipFamily: 4, port: 53, dns: true}
	admitAndReport(t, hold, path, quicHandshakeUnanswered)

	for _, expected := range []time.Duration{2 * time.Minute, 3 * time.Minute, 3 * time.Minute} {
		if _, admitted := hold.admit(path, nil); admitted {
			t.Fatal("admitted before the probe was due")
		}
		_, untilProbe, _ := hold.waitState([]quicPath{path})
		clock.Advance(untilProbe)
		probe, admitted := hold.admit(path, nil)
		if !admitted || !probe.probe {
			t.Fatal("the due probe was refused")
		}
		if _, admitted := hold.admit(path, nil); admitted {
			t.Fatal("a second attempt started beside the probe")
		}
		probe.report(quicHandshakeUnanswered)
		if _, untilProbe, _ := hold.waitState([]quicPath{path}); untilProbe != expected {
			t.Fatalf("wait after an unanswered probe = %s, want %s", untilProbe, expected)
		}
	}

	// a probe that says nothing hands the probe to the next attempt at once
	clock.Advance(3 * time.Minute)
	probe, _ := hold.admit(path, nil)
	probe.report(quicHandshakeInconclusive)
	next, admitted := hold.admit(path, nil)
	if !admitted || !next.probe {
		t.Fatal("an inconclusive probe kept the probe")
	}

	// an answered probe ends the hold and forgets the doubling
	next.report(quicHandshakeAnswered)
	if hold.refuses(path, nil) {
		t.Fatal("still held after an answered probe")
	}
	if lines := captureLoggerLinesWith(log, "[quic]ipv4 udp/53 dns answered: carriers start on it again"); len(lines) != 1 {
		t.Fatalf("answer lines = %q, want one", lines)
	}
	admitAndReport(t, hold, path, quicHandshakeUnanswered)
	_, untilProbe, _ := hold.waitState([]quicPath{path})
	if untilProbe != time.Minute {
		t.Fatalf("wait of a new hold = %s, want the base", untilProbe)
	}

	// a report counts once, and an attempt that started before the hold adds
	// nothing to it
	late := &quicHoldTicket{hold: hold, path: path}
	late.report(quicHandshakeUnanswered)
	late.report(quicHandshakeAnswered)
	if !hold.refuses(path, nil) {
		t.Fatal("a second report of a ticket counted")
	}
	if _, after, _ := hold.waitState([]quicPath{path}); after != untilProbe {
		t.Fatalf("an attempt from before the hold moved the probe from %s to %s", untilProbe, after)
	}
}

// A network change ends every hold and forgets every count, an attempt that
// started on the old network reports nothing, and a dial refused on the old
// network does not wait on its refusals. The transports' kicks wake their
// waits, so the change itself notifies no waiter.
func TestQuicUnansweredHoldForgetsEveryPathOnANetworkChange(t *testing.T) {
	hold, _, _ := newTestingQuicUnansweredHold(2, time.Hour, time.Hour)
	held := quicPath{ipFamily: 4, port: 443}
	counted := quicPath{ipFamily: 6, port: 443}
	admitAndReport(t, hold, held, quicHandshakeUnanswered)
	admitAndReport(t, hold, held, quicHandshakeUnanswered)
	admitAndReport(t, hold, counted, quicHandshakeUnanswered)
	stale, _ := hold.admit(counted, nil)
	refusals := &quicDialRefusals{}
	if _, admitted := hold.admit(held, refusals); admitted {
		t.Fatal("a held path admitted an attempt")
	}
	_, _, changed := hold.waitState([]quicPath{held})

	hold.networkChanged()
	select {
	case <-changed:
		t.Fatal("a network change woke a waiter ahead of its transport's kick")
	default:
	}
	if now, _, _ := hold.refusalWaitState(refusals); !now {
		t.Fatal("a dial refused before the network change waited on its refusals")
	}
	if hold.refuses(held, nil) {
		t.Fatal("held across a network change")
	}
	stale.report(quicHandshakeUnanswered)
	admitAndReport(t, hold, counted, quicHandshakeUnanswered)
	if hold.refuses(counted, nil) {
		t.Fatal("an old network's count, or its late attempt, counted on the new one")
	}
}

// A dial whose every candidate was refused waits from what the refusals
// recorded: a change of the hold after the first refusal, such as a probe's
// report that lands before the wait begins, or a refused path's probe coming
// due, dials again at once; otherwise it waits for the soonest refused probe,
// or, while each refused path has its probe out, for the next change.
func TestQuicUnansweredHoldRefusalWaitMissesNoChange(t *testing.T) {
	hold, clock, _ := newTestingQuicUnansweredHold(1, time.Minute, time.Hour)
	probing := quicPath{ipFamily: 4, port: 443}
	waiting := quicPath{ipFamily: 4, port: 53, dns: true}
	admitAndReport(t, hold, probing, quicHandshakeUnanswered)
	clock.Advance(time.Minute)
	probe, _ := hold.admit(probing, nil)
	admitAndReport(t, hold, waiting, quicHandshakeUnanswered)

	// refused while the probe is out: wait for its report
	refusals := &quicDialRefusals{}
	if _, admitted := hold.admit(probing, refusals); admitted {
		t.Fatal("admitted beside the probe")
	}
	now, untilProbe, changed := hold.refusalWaitState(refusals)
	if now || untilProbe != 0 || changed == nil {
		t.Fatalf("refusal wait while the probe is out = %t %s", now, untilProbe)
	}
	// the report lands before the dial waits: the wait sees it
	refusals = &quicDialRefusals{}
	hold.admit(probing, refusals)
	probe.report(quicHandshakeUnanswered)
	if now, _, _ := hold.refusalWaitState(refusals); !now {
		t.Fatal("a probe's report between the refusal and the wait was missed")
	}

	// refused before a probe is due: wait for the soonest refused probe, and
	// dial at once once it is due
	refusals = &quicDialRefusals{}
	hold.refuses(waiting, refusals)
	hold.refuses(probing, refusals)
	if now, untilProbe, _ := hold.refusalWaitState(refusals); now || untilProbe != time.Minute {
		t.Fatalf("refusal wait = %t %s, want the dns path's probe in a minute", now, untilProbe)
	}
	clock.Advance(time.Minute)
	if now, _, _ := hold.refusalWaitState(refusals); !now {
		t.Fatal("a refused path's due probe did not end the wait")
	}
	// a dial that recorded no refusal has nothing to wait for
	if now, _, _ := hold.refusalWaitState(&quicDialRefusals{}); !now {
		t.Fatal("a dial with no refusal waited")
	}
}

// A group of paths is idle, and an Auto h3 group gives its lease back, only
// while every path is held with no probe out and none due: a probe out on one
// path keeps the lease while another path's probe reports.
func TestQuicUnansweredHoldIdleOnlyWithNoCarrierToStartOrOut(t *testing.T) {
	hold, clock, _ := newTestingQuicUnansweredHold(1, time.Minute, time.Hour)
	dns53 := quicPath{ipFamily: 4, port: 53, dns: true}
	dns4053 := quicPath{ipFamily: 4, port: 4053, dns: true}
	paths := []quicPath{dns53, dns4053}
	admitAndReport(t, hold, dns53, quicHandshakeUnanswered)
	if idle, _ := hold.idleState(paths); idle {
		t.Fatal("idle with a path not held")
	}
	admitAndReport(t, hold, dns4053, quicHandshakeUnanswered)
	if idle, _ := hold.idleState(paths); !idle {
		t.Fatal("not idle with every path held")
	}

	// both probes due: not idle; both out: not idle; one reports, the other
	// still out: not idle
	clock.Advance(time.Minute)
	if idle, _ := hold.idleState(paths); idle {
		t.Fatal("idle with probes due")
	}
	probe53, _ := hold.admit(dns53, nil)
	probe4053, _ := hold.admit(dns4053, nil)
	if idle, _ := hold.idleState(paths); idle {
		t.Fatal("idle with probes out")
	}
	_, changed := hold.idleState(paths)
	probe53.report(quicHandshakeUnanswered)
	select {
	case <-changed:
	default:
		t.Fatal("a probe's report was no change")
	}
	if idle, _ := hold.idleState(paths); idle {
		t.Fatal("idle with a probe still out")
	}
	probe4053.report(quicHandshakeUnanswered)
	if idle, _ := hold.idleState(paths); !idle {
		t.Fatal("not idle once every probe reported unanswered")
	}
	if idle, changed := hold.idleState(nil); idle || changed != nil {
		t.Fatal("no paths were idle")
	}
}

// Unanswered is packets sent, a probe timeout passed and nothing heard;
// anything heard is an answer; a send the routing refused, which fails before
// any probe timeout, or an attempt with no packet stats, says nothing.
func TestQuicHandshakeAttemptOutcome(t *testing.T) {
	stats := &H3QuicPacketStats{}
	for _, c := range []struct {
		sent     uint64
		received uint64
		pto      uint64
		outcome  quicHandshakeOutcome
	}{
		{sent: 13, received: 0, pto: 5, outcome: quicHandshakeUnanswered},
		{sent: 1, received: 0, pto: 1, outcome: quicHandshakeUnanswered},
		{sent: 2, received: 0, pto: 0, outcome: quicHandshakeInconclusive},
		{sent: 0, received: 0, pto: 0, outcome: quicHandshakeInconclusive},
		{sent: 9, received: 1, pto: 3, outcome: quicHandshakeAnswered},
		{sent: 0, received: 1, pto: 0, outcome: quicHandshakeAnswered},
	} {
		attempt := stats.beginHandshakeAttempt()
		attempt.sent.Store(c.sent)
		attempt.received.Store(c.received)
		attempt.pto.Store(c.pto)
		if outcome := attempt.outcome(); outcome != c.outcome {
			t.Errorf("sent %d received %d pto %d: outcome %d, want %d", c.sent, c.received, c.pto, outcome, c.outcome)
		}
	}
	var none *h3QuicHandshakeAttempt
	if none.outcome() != quicHandshakeInconclusive {
		t.Error("an attempt with no packet stats had an outcome")
	}
}

// A race that takes a claim per candidate fails a candidate whose path the
// hold refuses at once: it takes no claim and is never dialed, so on a budget
// that holds one claim it does not end the attempt out at the stagger, as a
// candidate the budget refuses would.
func TestQuicRacesSkipAHeldCandidateWithoutAClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold, _, _ := newTestingQuicUnansweredHold(1, time.Hour, time.Hour)
		open := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 443}
		held := &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 443}
		admitAndReport(t, hold, newQuicPath(held, false), quicHandshakeUnanswered)
		schedule := testingDirectRaceSchedule
		schedule.quicHold = &quicRaceHold{hold: hold}

		budget := NewPlatformTransportBudget(mib(3), 1)
		inner := budget.register(platformTransportBudgetH3Explicit, mib(3), true)
		if !inner.TryAcquire() {
			t.Fatal("inner admission")
		}
		var heldDialCount atomic.Int32
		// the open candidate answers after four staggers
		dial := func(ctx context.Context, address *net.UDPAddr) (*h3DialAttempt, error) {
			if address.String() == held.String() {
				heldDialCount.Add(1)
				return nil, errors.New("dialed a held candidate")
			}
			select {
			case <-time.After(4 * schedule.stagger):
				return &h3DialAttempt{udpAddr: address}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		winner, err := raceH3DialWithMemory(t.Context(), []*net.UDPAddr{open, held}, budget, testingH3DialTransientByteCount, 0, schedule, dial)
		if err != nil || winner == nil || winner.udpAddr != open {
			t.Fatalf("platform race = %v %v, want the open candidate", winner, err)
		}
		// every candidate held: nothing is dialed, and the race says so
		if _, err := raceH3DialWithMemory(t.Context(), []*net.UDPAddr{held}, budget, testingH3DialTransientByteCount, 0, schedule, dial); !errors.Is(err, errQuicHeld) {
			t.Fatalf("race of a held candidate = %v, want errQuicHeld", err)
		}
		inner.Release()

		// the alt race, on a budget that holds one alt claim
		policy := extenderQuicMemoryPolicy{budget: budget, byteCount: mib(3)}
		winner, err = raceAltQuicDial(t.Context(), []*net.UDPAddr{open, held}, policy, schedule, func(ctx context.Context, address *net.UDPAddr, claim *platformTransportBudgetReservation) (*h3DialAttempt, error) {
			attempt, err := dial(ctx, address)
			if attempt != nil {
				attempt.budgetReservation = claim
			}
			return attempt, err
		})
		if err != nil || winner == nil || winner.udpAddr != open {
			t.Fatalf("alt race = %v %v, want the open candidate", winner, err)
		}
		winner.close()
		if heldDialCount.Load() != 0 {
			t.Fatalf("the races dialed the held candidate %d times", heldDialCount.Load())
		}
		if stats := budget.Stats(); stats.UsedByteCount != 0 {
			t.Fatalf("the races left claims: %+v", stats)
		}
	})
}

// A race whose candidates the hold refused and dialed returns the dialed
// candidate's error, and errQuicHeld only when nothing was dialed.
func TestQuicRaceErrorPrefersADialedCandidate(t *testing.T) {
	dialed := errors.New("dialed and failed")
	for _, c := range []struct {
		firstErr error
		err      error
		replaces bool
	}{
		{firstErr: nil, err: errQuicHeld, replaces: true},
		{firstErr: errQuicHeld, err: dialed, replaces: true},
		{firstErr: errQuicHeld, err: errQuicHeld, replaces: false},
		{firstErr: dialed, err: errQuicHeld, replaces: false},
		{firstErr: dialed, err: errors.New("later"), replaces: false},
	} {
		if replaces := quicRaceErrorReplaces(c.firstErr, c.err); replaces != c.replaces {
			t.Errorf("first %v, then %v: replaces %t, want %t", c.firstErr, c.err, replaces, c.replaces)
		}
	}
}

// The api's alt dialers start no carrier on a held path: the dial returns
// errQuicHeld without opening a socket, while the dns kind of the same port,
// which is not held, still dials.
func TestAltQuicDialRefusesAHeldPathWithoutASocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	settings := DefaultClientStrategySettings()
	settings.EnableNormal = false
	settings.EnableResilient = false
	settings.ExpandExtenderProfileCount = 0
	settings.AltUrl = "https://192.0.2.1:4433"
	settings.QuicUnansweredHandshakeCount = 1
	var socketCount atomic.Int32
	factoryErr := errors.New("the test's socket factory ends the dial")
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{
		PacketConnFactory: func(context.Context) (net.PacketConn, error) {
			socketCount.Add(1)
			return nil, factoryErr
		},
	}
	strategy := NewClientStrategy(ctx, settings)
	t.Cleanup(strategy.Close)
	altAddr := &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 4433}
	admitAndReport(t, strategy.quicHold(), newQuicPath(altAddr, false), quicHandshakeUnanswered)

	tlsConfig := &tls.Config{ServerName: "api.quic.example"}
	if _, err := strategy.dialAltQuic(ctx, false, tlsConfig, &quic.Config{}); !errors.Is(err, errQuicHeld) {
		t.Fatalf("alt h3 dial on a held path = %v, want errQuicHeld", err)
	}
	if n := socketCount.Load(); n != 0 {
		t.Fatalf("alt h3 opened %d sockets on a held path", n)
	}
	_, err := strategy.dialAltQuic(ctx, true, tlsConfig, &quic.Config{})
	if err == nil || !strings.Contains(err.Error(), factoryErr.Error()) {
		t.Fatalf("alt whodis dial on an open path = %v, want the factory's error", err)
	}
	if n := socketCount.Load(); n != 1 {
		t.Fatalf("alt whodis opened %d sockets on an open path, want 1", n)
	}
}
