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

	quic "github.com/urnetwork/quic-go/v2026"
)

// Beside another carrier, once the hold forms, one probe carrier starts when
// its wait is over; an unanswered probe doubles the wait; a network change
// starts carriers at once and judges the new network from the start, beside
// the carrier of the new network.
func TestPlatformTransportProbesAHeldQuicPathAndResumesOnANetworkChange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := &captureLogger{enabled: true}
	strategy := newQuicHoldTestStrategy(ctx, func(settings *ClientStrategySettings) {
		settings.QuicUnansweredHandshakeCount = 2
		settings.QuicUnansweredProbeTimeout = time.Hour
		settings.QuicUnansweredProbeMaxTimeout = 4 * time.Hour
		settings.Log = log
	})
	t.Cleanup(strategy.Close)
	clock := &quicHoldTestClock{now: time.Now()}
	strategy.quicUnansweredHold.now = clock.Now
	noteQuicHoldTestCarrier(strategy)

	var carrierCount atomic.Int64
	waits := make(chan quicHoldTestWait, 4)
	newQuicHoldTestTransport(t, ctx, strategy, TransportModeAuto, &carrierCount, make(chan int64), waits, func(settings *PlatformTransportSettings) {
		settings.ModePreferences = quicHoldTestModes(TransportModeH3)
	})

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
	// the path afresh, at the base wait, beside its own carrier
	NetworkChanged()
	noteQuicHoldTestCarrier(strategy)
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

// An asker for which every carrier counts, so that the tests of the paths and
// their probes judge the paths alone, beside the carrier that
// newTestingQuicUnansweredHold notes.
var testingQuicHoldAsker = quicHoldAsker{counts: func(h3PathHoldKey) bool { return true }}

// A hold on its own clock beside which another carrier carries throughout: an
// h1 connection up since an hour before the clock starts, which counts for
// every asker but h1's own mode.
func newTestingQuicUnansweredHold(unansweredMax int, probeTimeout time.Duration, probeMaxTimeout time.Duration) (*quicUnansweredHold, *quicHoldTestClock, *captureLogger) {
	log := &captureLogger{enabled: true}
	clock := &quicHoldTestClock{now: time.Unix(1_800_000_000, 0)}
	carriers := newH3PathHold(*DefaultH3PathHoldSettings())
	carriers.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1}, carriers.generation(), clock.Now().Add(-time.Hour))
	hold := newQuicUnansweredHold(&ClientStrategySettings{
		QuicUnansweredHandshakeCount:  unansweredMax,
		QuicUnansweredProbeTimeout:    probeTimeout,
		QuicUnansweredProbeMaxTimeout: probeMaxTimeout,
	}, log, carriers)
	hold.now = clock.Now
	return hold, clock, log
}

// Admits an attempt on path and reports its outcome, failing when the hold
// refuses it.
func admitAndReport(t *testing.T, hold *quicUnansweredHold, path quicPath, outcome quicHandshakeOutcome) {
	t.Helper()
	ticket, admitted := hold.admit(path, testingQuicHoldAsker, nil)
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
	if hold.refuses(plain4, testingQuicHoldAsker, nil) {
		t.Fatal("held after two unanswered handshakes since an answer, with three needed")
	}
	admitAndReport(t, hold, plain4, quicHandshakeUnanswered)
	if !hold.refuses(plain4, testingQuicHoldAsker, nil) {
		t.Fatal("not held after three unanswered handshakes in a row")
	}
	if _, admitted := hold.admit(plain4, testingQuicHoldAsker, nil); admitted {
		t.Fatal("a held path admitted an attempt before its probe")
	}
	for _, path := range []quicPath{dns4, plain6, other4} {
		if hold.refuses(path, testingQuicHoldAsker, nil) {
			t.Fatalf("%s held by another path's handshakes", path)
		}
	}
	if admissible, wait := hold.waitState([]quicPath{plain4}, testingQuicHoldAsker); admissible || wait.untilProbe != time.Minute {
		t.Fatalf("wait state of the held path = %t %s, want held for a minute", admissible, wait.untilProbe)
	}
	if admissible, _ := hold.waitState([]quicPath{plain4, plain6}, testingQuicHoldAsker); !admissible {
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
	if never.refuses(plain4, testingQuicHoldAsker, nil) {
		t.Fatal("a hold with no count held a path")
	}
	// a nil hold admits everything
	var none *quicUnansweredHold
	if ticket, admitted := none.admit(plain4, testingQuicHoldAsker, nil); !admitted || ticket != nil {
		t.Fatal("a nil hold refused or ticketed an attempt")
	}
	if none.refuses(plain4, testingQuicHoldAsker, nil) {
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
		if _, admitted := hold.admit(path, testingQuicHoldAsker, nil); admitted {
			t.Fatal("admitted before the probe was due")
		}
		_, wait := hold.waitState([]quicPath{path}, testingQuicHoldAsker)
		clock.Advance(wait.untilProbe)
		probe, admitted := hold.admit(path, testingQuicHoldAsker, nil)
		if !admitted || !probe.probe {
			t.Fatal("the due probe was refused")
		}
		if _, admitted := hold.admit(path, testingQuicHoldAsker, nil); admitted {
			t.Fatal("a second attempt started beside the probe")
		}
		probe.report(quicHandshakeUnanswered)
		if _, wait := hold.waitState([]quicPath{path}, testingQuicHoldAsker); wait.untilProbe != expected {
			t.Fatalf("wait after an unanswered probe = %s, want %s", wait.untilProbe, expected)
		}
	}

	// a probe that says nothing hands the probe to the next attempt at once
	clock.Advance(3 * time.Minute)
	probe, _ := hold.admit(path, testingQuicHoldAsker, nil)
	probe.report(quicHandshakeInconclusive)
	next, admitted := hold.admit(path, testingQuicHoldAsker, nil)
	if !admitted || !next.probe {
		t.Fatal("an inconclusive probe kept the probe")
	}

	// an answered probe ends the hold and forgets the doubling
	next.report(quicHandshakeAnswered)
	if hold.refuses(path, testingQuicHoldAsker, nil) {
		t.Fatal("still held after an answered probe")
	}
	if lines := captureLoggerLinesWith(log, "[quic]ipv4 udp/53 dns answered: carriers start on it again"); len(lines) != 1 {
		t.Fatalf("answer lines = %q, want one", lines)
	}
	admitAndReport(t, hold, path, quicHandshakeUnanswered)
	_, wait := hold.waitState([]quicPath{path}, testingQuicHoldAsker)
	untilProbe := wait.untilProbe
	if untilProbe != time.Minute {
		t.Fatalf("wait of a new hold = %s, want the base", untilProbe)
	}

	// a report counts once, and an attempt that started before the hold adds
	// nothing to it
	late := &quicHoldTicket{hold: hold, path: path}
	late.report(quicHandshakeUnanswered)
	late.report(quicHandshakeAnswered)
	if !hold.refuses(path, testingQuicHoldAsker, nil) {
		t.Fatal("a second report of a ticket counted")
	}
	if _, after := hold.waitState([]quicPath{path}, testingQuicHoldAsker); after.untilProbe != untilProbe {
		t.Fatalf("an attempt from before the hold moved the probe from %s to %s", untilProbe, after.untilProbe)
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
	stale, _ := hold.admit(counted, testingQuicHoldAsker, nil)
	refusals := &quicDialRefusals{}
	if _, admitted := hold.admit(held, testingQuicHoldAsker, refusals); admitted {
		t.Fatal("a held path admitted an attempt")
	}
	_, wait := hold.waitState([]quicPath{held}, testingQuicHoldAsker)
	changed := wait.changed

	hold.networkChanged()
	select {
	case <-changed:
		t.Fatal("a network change woke a waiter ahead of its transport's kick")
	default:
	}
	if now, _ := hold.refusalWaitState(refusals, testingQuicHoldAsker); !now {
		t.Fatal("a dial refused before the network change waited on its refusals")
	}
	if hold.refuses(held, testingQuicHoldAsker, nil) {
		t.Fatal("held across a network change")
	}
	stale.report(quicHandshakeUnanswered)
	admitAndReport(t, hold, counted, quicHandshakeUnanswered)
	if hold.refuses(counted, testingQuicHoldAsker, nil) {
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
	probe, _ := hold.admit(probing, testingQuicHoldAsker, nil)
	admitAndReport(t, hold, waiting, quicHandshakeUnanswered)

	// refused while the probe is out: wait for its report
	refusals := &quicDialRefusals{}
	if _, admitted := hold.admit(probing, testingQuicHoldAsker, refusals); admitted {
		t.Fatal("admitted beside the probe")
	}
	now, wait := hold.refusalWaitState(refusals, testingQuicHoldAsker)
	if now || wait.untilProbe != 0 || wait.changed == nil {
		t.Fatalf("refusal wait while the probe is out = %t %s", now, wait.untilProbe)
	}
	// the report lands before the dial waits: the wait sees it
	refusals = &quicDialRefusals{}
	hold.admit(probing, testingQuicHoldAsker, refusals)
	probe.report(quicHandshakeUnanswered)
	if now, _ := hold.refusalWaitState(refusals, testingQuicHoldAsker); !now {
		t.Fatal("a probe's report between the refusal and the wait was missed")
	}

	// refused before a probe is due: wait for the soonest refused probe, and
	// dial at once once it is due
	refusals = &quicDialRefusals{}
	hold.refuses(waiting, testingQuicHoldAsker, refusals)
	hold.refuses(probing, testingQuicHoldAsker, refusals)
	if now, wait := hold.refusalWaitState(refusals, testingQuicHoldAsker); now || wait.untilProbe != time.Minute {
		t.Fatalf("refusal wait = %t %s, want the dns path's probe in a minute", now, wait.untilProbe)
	}
	clock.Advance(time.Minute)
	if now, _ := hold.refusalWaitState(refusals, testingQuicHoldAsker); !now {
		t.Fatal("a refused path's due probe did not end the wait")
	}
	// a dial that recorded no refusal has nothing to wait for
	if now, _ := hold.refusalWaitState(&quicDialRefusals{}, testingQuicHoldAsker); !now {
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
	if idle, _ := hold.idleState(paths, testingQuicHoldAsker); idle {
		t.Fatal("idle with a path not held")
	}
	admitAndReport(t, hold, dns4053, quicHandshakeUnanswered)
	if idle, _ := hold.idleState(paths, testingQuicHoldAsker); !idle {
		t.Fatal("not idle with every path held")
	}

	// both probes due: not idle; both out: not idle; one reports, the other
	// still out: not idle
	clock.Advance(time.Minute)
	if idle, _ := hold.idleState(paths, testingQuicHoldAsker); idle {
		t.Fatal("idle with probes due")
	}
	probe53, _ := hold.admit(dns53, testingQuicHoldAsker, nil)
	probe4053, _ := hold.admit(dns4053, testingQuicHoldAsker, nil)
	if idle, _ := hold.idleState(paths, testingQuicHoldAsker); idle {
		t.Fatal("idle with probes out")
	}
	_, wait := hold.idleState(paths, testingQuicHoldAsker)
	probe53.report(quicHandshakeUnanswered)
	select {
	case <-wait.changed:
	default:
		t.Fatal("a probe's report was no change")
	}
	if idle, _ := hold.idleState(paths, testingQuicHoldAsker); idle {
		t.Fatal("idle with a probe still out")
	}
	probe4053.report(quicHandshakeUnanswered)
	if idle, _ := hold.idleState(paths, testingQuicHoldAsker); !idle {
		t.Fatal("not idle once every probe reported unanswered")
	}
	if idle, wait := hold.idleState(nil, testingQuicHoldAsker); idle || wait.changed != nil || wait.carriersChanged != nil {
		t.Fatal("no paths were idle")
	}
}

// A held path is refused only while another carrier carries, for a plain path
// and a dns path alike. With nothing else carrying, every attempt starts, none
// of them a probe, and nothing waits or is idle. Neither the mode's own
// carrier, another family's, one of a mode the transport ranks lower, nor one
// up for less than CarrierProvenTimeout carries; a proven one of a mode it
// ranks at least as high does, until it stops, which wakes what waits at once;
// one that ended with its peer heard carries for CarrierRecentTimeout. The alt
// dialers count a carrier of any family, and the zero asker is never refused.
func TestQuicUnansweredHoldRefusesAPathOnlyWhileAnotherCarrierCarries(t *testing.T) {
	for _, c := range []struct {
		path quicPath
		mode TransportMode
		// a mode ranked below `mode`, whose carrier holds nothing
		lower TransportMode
		// a mode ranked above `mode`, whose carrier carries
		higher TransportMode
	}{
		{path: quicPath{ipFamily: 4, port: 443}, mode: TransportModeH3, lower: TransportModeH3Dns, higher: TransportModeH1},
		{path: quicPath{ipFamily: 4, port: 53, dns: true}, mode: TransportModeH3Dns, lower: TransportModeH3DnsPump, higher: TransportModeH3},
	} {
		settings := DefaultH3PathHoldSettings()
		carriers := newH3PathHold(*settings)
		generation := carriers.generation()
		clock := &quicHoldTestClock{now: time.Unix(1_800_000_000, 0)}
		hold := newQuicUnansweredHold(&ClientStrategySettings{
			QuicUnansweredHandshakeCount:  2,
			QuicUnansweredProbeTimeout:    time.Hour,
			QuicUnansweredProbeMaxTimeout: time.Hour,
		}, &captureLogger{enabled: true}, carriers)
		hold.now = clock.Now
		// a transport of the default ranking, unpinned
		asker := newQuicHoldAsker(c.mode, 0, false, modePreference)
		paths := []quicPath{c.path}

		for range 4 {
			ticket, admitted := hold.admit(c.path, asker, nil)
			if !admitted || ticket.probe {
				t.Fatalf("%s: an attempt with nothing else carrying was refused or made a probe", c.path)
			}
			ticket.report(quicHandshakeUnanswered)
		}
		if !hold.holding() {
			t.Fatalf("%s: not held after its unanswered handshakes", c.path)
		}
		if hold.refuses(c.path, asker, nil) {
			t.Fatalf("%s: refused with nothing else carrying", c.path)
		}
		if admissible, _ := hold.waitState(paths, asker); !admissible {
			t.Fatalf("%s: a wait with nothing else carrying", c.path)
		}
		if idle, _ := hold.idleState(paths, asker); idle {
			t.Fatalf("%s: idle with nothing else carrying", c.path)
		}

		// the mode's own carrier, another family's and a lower mode's carry
		// nothing for it, nor does one that has just come up, though it is a
		// change
		carriers.noteCarrierUp(h3PathHoldKey{mode: c.mode}, generation, clock.Now().Add(-time.Hour))
		carriers.noteCarrierUp(h3PathHoldKey{mode: c.higher, ipFamily: 6}, generation, clock.Now().Add(-time.Hour))
		carriers.noteCarrierUp(h3PathHoldKey{mode: c.lower}, generation, clock.Now().Add(-time.Hour))
		_, wait := hold.idleState(paths, asker)
		token := carriers.noteCarrierUp(h3PathHoldKey{mode: c.higher}, generation, clock.Now())
		select {
		case <-wait.carriersChanged:
		default:
			t.Fatalf("%s: a carrier coming up woke nothing", c.path)
		}
		if hold.refuses(c.path, asker, nil) {
			t.Fatalf("%s: refused beside carriers that carry nothing for it", c.path)
		}
		if idle, wait := hold.idleState(paths, asker); idle || wait.untilCarriers != settings.CarrierProvenTimeout {
			t.Fatalf("%s: idle %t, carriers change in %s, want not idle until the young carrier proves itself in %s", c.path, idle, wait.untilCarriers, settings.CarrierProvenTimeout)
		}

		// proven, it carries: refused until the probe, which waits
		clock.Advance(settings.CarrierProvenTimeout)
		if !hold.refuses(c.path, asker, nil) {
			t.Fatalf("%s: not refused beside a proven %s carrier", c.path, c.higher)
		}
		if _, admitted := hold.admit(c.path, asker, nil); admitted {
			t.Fatalf("%s: admitted beside a proven carrier before the probe", c.path)
		}
		admissible, wait := hold.waitState(paths, asker)
		if admissible || wait.untilProbe != time.Hour-settings.CarrierProvenTimeout || wait.untilCarriers != 0 {
			t.Fatalf("%s: wait state %t %s %s, want a wait for the probe alone", c.path, admissible, wait.untilProbe, wait.untilCarriers)
		}
		if idle, _ := hold.idleState(paths, asker); !idle {
			t.Fatalf("%s: not idle beside a proven carrier", c.path)
		}

		// it goes silent: what waits wakes, and attempts start again, none a
		// probe
		carriers.noteCarrierDown(token, false, clock.Now())
		select {
		case <-wait.carriersChanged:
		default:
			t.Fatalf("%s: the end of the carrier woke nothing", c.path)
		}
		if hold.refuses(c.path, asker, nil) {
			t.Fatalf("%s: refused after the carrier went silent", c.path)
		}
		ticket, admitted := hold.admit(c.path, asker, nil)
		if !admitted || ticket.probe {
			t.Fatalf("%s: an attempt after the carrier went silent was refused or made a probe", c.path)
		}
		ticket.report(quicHandshakeUnanswered)

		// one that ended with its peer heard carries for CarrierRecentTimeout,
		// and the wait times its end
		recentToken := carriers.noteCarrierUp(h3PathHoldKey{mode: c.higher}, generation, clock.Now())
		carriers.noteCarrierDown(recentToken, true, clock.Now())
		if admissible, wait := hold.waitState(paths, asker); admissible || wait.untilCarriers != settings.CarrierRecentTimeout {
			t.Fatalf("%s: wait state %t, carriers change in %s, want held until the recent carrier ends in %s", c.path, admissible, wait.untilCarriers, settings.CarrierRecentTimeout)
		}
		clock.Advance(settings.CarrierRecentTimeout)
		if hold.refuses(c.path, asker, nil) {
			t.Fatalf("%s: refused past the recent carrier", c.path)
		}

		// the alt dialers count the higher mode's carrier of another family,
		// which is up; the zero asker is never refused
		if !hold.refuses(c.path, quicAltHoldAsker(c.path.dns), nil) {
			t.Fatalf("%s: the alt dialers were not refused beside a carrier", c.path)
		}
		if hold.refuses(c.path, quicHoldAsker{}, nil) {
			t.Fatalf("%s: the zero asker was refused", c.path)
		}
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
		schedule.quicHold = &quicRaceHold{hold: hold, asker: testingQuicHoldAsker}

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

// The api's alt dialers start no carrier on a held path while a carrier of the
// strategy carries: the dial returns errQuicHeld without opening a socket.
// With nothing carrying, the held path's dial opens its socket, and the dns
// kind of the same port, which is not held, dials either way.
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
	held := newQuicPath(altAddr, false)
	ticket, _ := strategy.quicHold().admit(held, quicHoldAsker{}, nil)
	ticket.report(quicHandshakeUnanswered)
	if !strategy.quicHold().holding() {
		t.Fatal("the path is not held after its unanswered handshake")
	}

	// nothing else carries: the held path's dial opens its socket
	tlsConfig := &tls.Config{ServerName: "api.quic.example"}
	if _, err := strategy.dialAltQuic(ctx, false, tlsConfig, &quic.Config{}); err == nil || !strings.Contains(err.Error(), factoryErr.Error()) {
		t.Fatalf("alt h3 dial on a held path with nothing else carrying = %v, want the factory's error", err)
	}
	if n := socketCount.Load(); n != 1 {
		t.Fatalf("alt h3 opened %d sockets on a held path with nothing else carrying, want 1", n)
	}

	// a carrier of the strategy carries: the held path's dial opens none
	strategy.h3PathHold.noteCarrierUp(h3PathHoldKey{mode: TransportModeH1}, strategy.h3PathHold.generation(), time.Now().Add(-time.Hour))
	if _, err := strategy.dialAltQuic(ctx, false, tlsConfig, &quic.Config{}); !errors.Is(err, errQuicHeld) {
		t.Fatalf("alt h3 dial on a held path beside a carrier = %v, want errQuicHeld", err)
	}
	if n := socketCount.Load(); n != 1 {
		t.Fatalf("alt h3 opened %d sockets on a held path beside a carrier, want none more", n-1)
	}
	_, err := strategy.dialAltQuic(ctx, true, tlsConfig, &quic.Config{})
	if err == nil || !strings.Contains(err.Error(), factoryErr.Error()) {
		t.Fatalf("alt whodis dial on an open path = %v, want the factory's error", err)
	}
	if n := socketCount.Load(); n != 2 {
		t.Fatalf("alt whodis opened %d sockets on an open path, want 1", n-1)
	}
}
