package connect

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The default schedules (DefaultPlatformTransportSettings,
// DefaultClientStrategySettings), which race tests of each kind of candidate
// run under. Literals, so a synctest bubble builds no settings;
// TestQuicDialRaceDefaultSchedules holds them to the defaults.
var testingDirectRaceSchedule = quicDialRaceSchedule{stagger: 250 * time.Millisecond}
var testingWhodisRaceSchedule = quicDialRaceSchedule{
	stagger:      1 * time.Second,
	whodis:       true,
	stallTimeout: 2 * time.Second,
	retryTimeout: 120 * time.Second,
}

// A dns carrier races as whodis and every other H3 mode as direct H3, on the
// platform's and the api's default settings alike.
func TestQuicDialRaceDefaultSchedules(t *testing.T) {
	transport := &PlatformTransport{settings: DefaultPlatformTransportSettings()}
	for _, mode := range []TransportMode{TransportModeH3, TransportModeH3Dns, TransportModeH3DnsPump} {
		want := testingDirectRaceSchedule
		if mode != TransportModeH3 {
			want = testingWhodisRaceSchedule
		}
		if got := transport.h3DialRaceSchedule(mode, newPlatformQuicConfig(transport.settings, 4).HandshakeIdleTimeout); got != want {
			t.Errorf("%s schedule=%+v, want %+v", mode, got, want)
		}
	}
	settings := DefaultClientStrategySettings()
	if settings.AltH3RaceStagger != testingDirectRaceSchedule.stagger ||
		settings.AltWhodisRaceStagger != testingWhodisRaceSchedule.stagger ||
		settings.AltWhodisRaceStallTimeout != testingWhodisRaceSchedule.stallTimeout {
		t.Errorf("alt schedules=%s/%s/%s", settings.AltH3RaceStagger, settings.AltWhodisRaceStagger, settings.AltWhodisRaceStallTimeout)
	}
}

// A packet conn whose reads succeed or fail as the test says, and which
// records the buffer sizes it is given.
type receiveClockTestConn struct {
	net.PacketConn
	readErr         error
	readBufferSize  int
	writeBufferSize int
}

func (self *receiveClockTestConn) ReadFrom(b []byte) (int, net.Addr, error) {
	if self.readErr != nil {
		return 0, nil, self.readErr
	}
	return 1, &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 53}, nil
}

func (self *receiveClockTestConn) SetReadBuffer(byteCount int) error {
	self.readBufferSize = byteCount
	return nil
}

func (self *receiveClockTestConn) SetWriteBuffer(byteCount int) error {
	self.writeBufferSize = byteCount
	return nil
}

// A conn with no buffers to size.
type receiveClockTestBareConn struct {
	net.PacketConn
}

// The wrapper moves the clock on each packet it delivers and on nothing
// else, passes the buffer sizes through, and wraps nothing outside a whodis
// race.
func TestQuicDialReceiveClockConnTimesDeliveredPackets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &receiveClockTestConn{}
		if conn := quicDialReceiveClockPacketConn(t.Context(), inner); conn != inner {
			t.Fatal("a dial outside a whodis race was wrapped")
		}
		clock := newQuicDialReceiveClock(nil)
		ctx := context.WithValue(t.Context(), quicDialReceiveClockContextKey{}, clock)
		conn := quicDialReceiveClockPacketConn(ctx, inner)
		if !clock.silentSince().Equal(clock.startTime) {
			t.Fatal("a new clock has heard something")
		}

		time.Sleep(700 * time.Millisecond)
		if _, _, err := conn.ReadFrom(make([]byte, 8)); err != nil {
			t.Fatal(err)
		}
		heard := clock.silentSince()
		if want := clock.startTime.Add(700 * time.Millisecond); !heard.Equal(want) {
			t.Fatalf("silent since %s, want %s", heard.Sub(clock.startTime), want.Sub(clock.startTime))
		}

		time.Sleep(time.Second)
		inner.readErr = errors.New("synthetic read failure")
		if _, _, err := conn.ReadFrom(make([]byte, 8)); err == nil {
			t.Fatal("the failed read succeeded")
		}
		if !clock.silentSince().Equal(heard) {
			t.Fatal("a failed read moved the clock")
		}

		buffers := conn.(interface {
			SetReadBuffer(int) error
			SetWriteBuffer(int) error
		})
		if buffers.SetReadBuffer(4096) != nil || buffers.SetWriteBuffer(8192) != nil ||
			inner.readBufferSize != 4096 || inner.writeBufferSize != 8192 {
			t.Fatalf("buffer sizes did not pass through: %d %d", inner.readBufferSize, inner.writeBufferSize)
		}
		bare := quicDialReceiveClockPacketConn(ctx, &receiveClockTestBareConn{}).(interface {
			SetReadBuffer(int) error
			SetWriteBuffer(int) error
		})
		if bare.SetReadBuffer(4096) == nil || bare.SetWriteBuffer(4096) == nil {
			t.Fatal("a conn with no buffers accepted a size")
		}
	})
}

// A whodis race's attempt clock moves the dial's own clock, which a dns
// carrier's gate lease carries, with every packet it hears; a direct H3
// race's attempts carry the dial's clock untouched.
func TestQuicDialRaceAttemptClocksMoveTheDialClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dialClock := newQuicDialReceiveClock(nil)
		ctx := withQuicDialReceiveClock(t.Context(), dialClock)
		attempts := &quicDialRaceAttempts{schedule: testingWhodisRaceSchedule}
		attemptCtx, index := attempts.launch(ctx, "attempt")
		attemptClock := quicDialReceiveClockFromContext(attemptCtx)
		if attemptClock == dialClock || attemptClock.parent != dialClock || attempts.attempts[index].clock != attemptClock {
			t.Fatal("the attempt's clock is not under the dial's")
		}
		time.Sleep(time.Second)
		conn := quicDialReceiveClockPacketConn(attemptCtx, &receiveClockTestConn{})
		if _, _, err := conn.ReadFrom(make([]byte, 8)); err != nil {
			t.Fatal(err)
		}
		if !attemptClock.silentSince().Equal(attemptClock.startTime.Add(time.Second)) ||
			!dialClock.silentSince().Equal(dialClock.startTime.Add(time.Second)) {
			t.Fatal("a packet the attempt heard did not move both clocks")
		}
		attempts.cancelAll()

		direct := &quicDialRaceAttempts{schedule: testingDirectRaceSchedule}
		directCtx, _ := direct.launch(ctx, "direct")
		if quicDialReceiveClockFromContext(directCtx) != dialClock {
			t.Fatal("a direct H3 attempt lost the dial's clock")
		}
		direct.cancelAll()
	})
}

// Only an attempt out that has heard nothing for the stall timeout is
// ended, with the stall as its cause; the next one that could stall is when
// the silent one would; a direct H3 race never stalls an attempt.
func TestQuicDialRaceAttemptsCancelOnlyStalledAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := &quicDialRaceAttempts{schedule: testingWhodisRaceSchedule}
		silentCtx, silent := attempts.launch(t.Context(), "silent")
		hearingCtx, _ := attempts.launch(t.Context(), "hearing")
		endedCtx, ended := attempts.launch(t.Context(), "ended")
		attempts.ended(ended, errors.New("synthetic failure"))
		hearingClock := hearingCtx.Value(quicDialReceiveClockContextKey{}).(*quicDialReceiveClock)

		time.Sleep(1500 * time.Millisecond)
		hearingClock.received()
		launchTime := attempts.attempts[silent].clock.startTime
		if next := attempts.cancelStalled(time.Now()); !next.Equal(launchTime.Add(2 * time.Second)) {
			t.Fatalf("next stall in %s", next.Sub(launchTime))
		}
		if silentCtx.Err() != nil || hearingCtx.Err() != nil {
			t.Fatal("an attempt was ended before its stall timeout")
		}

		time.Sleep(500 * time.Millisecond)
		next := attempts.cancelStalled(time.Now())
		if !errors.Is(context.Cause(silentCtx), errQuicDialStalled) {
			t.Fatalf("silent attempt cause=%v", context.Cause(silentCtx))
		}
		if hearingCtx.Err() != nil || endedCtx.Err() != nil {
			t.Fatal("an attempt that heard alt, or had ended, was stalled")
		}
		if !next.Equal(launchTime.Add(3500 * time.Millisecond)) {
			t.Fatalf("next stall in %s, want the hearing attempt's", next.Sub(launchTime))
		}
		// a stalled attempt is ended once
		if again := attempts.cancelStalled(time.Now()); !again.Equal(next) {
			t.Fatal("the stalled attempt was counted again")
		}
		attempts.cancelAll()
		if !errors.Is(context.Cause(hearingCtx), context.Canceled) {
			t.Fatal("the race's end did not cancel its attempts")
		}

		direct := &quicDialRaceAttempts{schedule: testingDirectRaceSchedule}
		directCtx, _ := direct.launch(t.Context(), "direct")
		if directCtx.Value(quicDialReceiveClockContextKey{}) != nil {
			t.Fatal("a direct H3 attempt carries a receive clock")
		}
		time.Sleep(time.Hour)
		if next := direct.cancelStalled(time.Now()); !next.IsZero() || directCtx.Err() != nil {
			t.Fatal("a direct H3 race stalled an attempt")
		}
		direct.cancelAll()
	})
}

// One whodis race of each budgeted kind over two candidates: the alt
// dialer's (raceAltQuicDial) and a phone's dns carrier (raceH3DialWithMemory).
// The budget admits claims for at most `claims` attempts.
func runWhodisTestRace(
	ctx context.Context,
	kind string,
	claims int,
	candidates []*net.UDPAddr,
	dial func(context.Context, *net.UDPAddr, *platformTransportBudgetReservation) (*h3DialAttempt, error),
) (*h3DialAttempt, error) {
	const claimBytes = ByteCount(4096)
	switch kind {
	case "alt":
		budget := NewPlatformTransportBudget(claimBytes*ByteCount(claims), claims)
		policy := extenderQuicMemoryPolicy{budget: budget, byteCount: claimBytes, usesSlot: true}
		return raceAltQuicDial(ctx, candidates, policy, testingWhodisRaceSchedule, dial)
	default:
		// the first attempt takes the carrier's base lease, which the budget
		// already holds; each other takes an extra claim
		budget := NewPlatformTransportBudget(claimBytes*ByteCount(claims), claims)
		base := budget.register(platformTransportBudgetH3Explicit, claimBytes, true)
		if !base.TryAcquire() {
			return nil, errors.New("synthetic base admission")
		}
		defer base.Release()
		return raceH3DialWithMemory(ctx, candidates, budget, claimBytes, 0, testingWhodisRaceSchedule,
			func(ctx context.Context, address *net.UDPAddr) (*h3DialAttempt, error) {
				return dial(ctx, address, nil)
			})
	}
}

// One synthetic attempt: its launch time, and whether and why it ended.
type whodisTestAttempt struct {
	launchTime time.Time
	endTime    time.Time
	cause      error
}

type whodisTestAttempts struct {
	stateLock sync.Mutex
	attempts  map[int]*whodisTestAttempt
}

func (self *whodisTestAttempts) launched(port int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.attempts[port] = &whodisTestAttempt{launchTime: time.Now()}
}

func (self *whodisTestAttempts) ended(port int, cause error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.attempts[port].endTime = time.Now()
	self.attempts[port].cause = cause
}

func (self *whodisTestAttempts) get(port int) (whodisTestAttempt, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	attempt, ok := self.attempts[port]
	if !ok {
		return whodisTestAttempt{}, false
	}
	return *attempt, true
}

var whodisTestCandidates = []*net.UDPAddr{{IP: net.ParseIP("192.0.2.53"), Port: 53}, {IP: net.ParseIP("192.0.2.53"), Port: 4053}}

// A whodis attempt on 53 that hears from alt every half second and completes
// its handshake at 3 s, past the stagger and the stall timeout, is never
// ended for 4053 when the budget holds one claim; the race waits for it and
// it wins.
func TestWhodisRaceKeepsAnAttemptHearingFromAlt(t *testing.T) {
	for _, kind := range []string{"alt", "platform"} {
		synctest.Test(t, func(t *testing.T) {
			attempts := &whodisTestAttempts{attempts: map[int]*whodisTestAttempt{}}
			var live atomic.Int32
			dial := func(ctx context.Context, address *net.UDPAddr, claim *platformTransportBudgetReservation) (*h3DialAttempt, error) {
				attempts.launched(address.Port)
				live.Add(1)
				attempt := &h3DialAttempt{
					udpAddr: address, budgetReservation: claim,
					packetConn: &progressiveUdpTestSocket{onClose: func() { live.Add(-1) }},
				}
				clock := ctx.Value(quicDialReceiveClockContextKey{}).(*quicDialReceiveClock)
				heard := time.NewTicker(500 * time.Millisecond)
				defer heard.Stop()
				complete := time.After(3 * time.Second)
				for {
					select {
					case <-heard.C:
						clock.received()
					case <-complete:
						attempts.ended(address.Port, nil)
						return attempt, nil
					case <-ctx.Done():
						attempts.ended(address.Port, context.Cause(ctx))
						attempt.close()
						return nil, context.Cause(ctx)
					}
				}
			}
			winner, err := runWhodisTestRace(t.Context(), kind, 1, whodisTestCandidates, dial)
			if err != nil || winner == nil || winner.udpAddr.Port != 53 {
				t.Fatalf("%s: the hearing attempt did not win: %v %v", kind, winner, err)
			}
			if _, ok := attempts.get(4053); ok {
				t.Fatalf("%s: 4053 launched while 53 heard from alt on the only claim", kind)
			}
			winner.close()
			if live.Load() != 0 {
				t.Fatalf("%s: sockets leaked", kind)
			}
		})
	}
}

// A silent attempt on 53 holding the only claim is ended once it has heard
// nothing for the stall timeout, not at the stagger, with the stall as its
// cause; 4053 then launches on its claim and wins.
func TestWhodisRaceStalledAttemptYieldsTheOnlyClaim(t *testing.T) {
	for _, kind := range []string{"alt", "platform"} {
		synctest.Test(t, func(t *testing.T) {
			attempts := &whodisTestAttempts{attempts: map[int]*whodisTestAttempt{}}
			start := time.Now()
			dial := func(ctx context.Context, address *net.UDPAddr, claim *platformTransportBudgetReservation) (*h3DialAttempt, error) {
				attempts.launched(address.Port)
				attempt := &h3DialAttempt{udpAddr: address, budgetReservation: claim}
				if address.Port == 4053 {
					attempts.ended(address.Port, nil)
					return attempt, nil
				}
				<-ctx.Done()
				attempts.ended(address.Port, context.Cause(ctx))
				attempt.close()
				return nil, context.Cause(ctx)
			}
			winner, err := runWhodisTestRace(t.Context(), kind, 1, whodisTestCandidates, dial)
			if err != nil || winner == nil || winner.udpAddr.Port != 4053 {
				t.Fatalf("%s: the fallback did not win: %v %v", kind, winner, err)
			}
			winner.close()
			first, _ := attempts.get(53)
			fallback, ok := attempts.get(4053)
			if !ok {
				t.Fatalf("%s: 4053 never launched", kind)
			}
			if !errors.Is(first.cause, errQuicDialStalled) {
				t.Fatalf("%s: 53 ended by %v", kind, first.cause)
			}
			if got := first.endTime.Sub(start); got != testingWhodisRaceSchedule.stallTimeout {
				t.Fatalf("%s: 53 ended at %s, want the stall timeout", kind, got)
			}
			if fallback.launchTime.Before(first.endTime) {
				t.Fatalf("%s: 4053 launched before 53 gave up the claim", kind)
			}
		})
	}
}

// With a second claim, 4053 launches beside a silent 53 at the stagger, and
// 53 is not ended for it.
func TestWhodisRaceLaunchesBesideWithASecondClaim(t *testing.T) {
	for _, kind := range []string{"alt", "platform"} {
		synctest.Test(t, func(t *testing.T) {
			attempts := &whodisTestAttempts{attempts: map[int]*whodisTestAttempt{}}
			start := time.Now()
			dial := func(ctx context.Context, address *net.UDPAddr, claim *platformTransportBudgetReservation) (*h3DialAttempt, error) {
				attempts.launched(address.Port)
				attempt := &h3DialAttempt{udpAddr: address, budgetReservation: claim}
				if address.Port == 4053 {
					// 53 must still be out when 4053 completes
					time.Sleep(10 * time.Millisecond)
					if first, _ := attempts.get(53); !first.endTime.IsZero() {
						t.Errorf("%s: 53 ended for the fallback", kind)
					}
					return attempt, nil
				}
				<-ctx.Done()
				attempts.ended(address.Port, context.Cause(ctx))
				attempt.close()
				return nil, context.Cause(ctx)
			}
			winner, err := runWhodisTestRace(t.Context(), kind, 2, whodisTestCandidates, dial)
			if err != nil || winner == nil || winner.udpAddr.Port != 4053 {
				t.Fatalf("%s: the fallback did not win: %v %v", kind, winner, err)
			}
			winner.close()
			fallback, _ := attempts.get(4053)
			if got := fallback.launchTime.Sub(start); got != testingWhodisRaceSchedule.stagger {
				t.Fatalf("%s: 4053 launched at %s, want the stagger", kind, got)
			}
			if first, _ := attempts.get(53); errors.Is(first.cause, errQuicDialStalled) {
				t.Fatalf("%s: 53 was stalled though a claim was free", kind)
			}
		})
	}
}

// Runs a whodis race of each budgeted kind over 53 and 4053 with one claim,
// and returns what it launched, in order.
type whodisTestLaunch struct {
	port  int
	after time.Duration
}

type whodisTestLaunches struct {
	startTime time.Time
	stateLock sync.Mutex
	launches  []whodisTestLaunch
}

// Records a launch, and returns how often the port had launched before.
func (self *whodisTestLaunches) add(port int) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for _, launch := range self.launches {
		if launch.port == port {
			count += 1
		}
	}
	self.launches = append(self.launches, whodisTestLaunch{port: port, after: time.Since(self.startTime)})
	return count
}

func (self *whodisTestLaunches) all() []whodisTestLaunch {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.launches)
}

// A dial that hears nothing and ends with its context.
func whodisTestSilentDial(ctx context.Context, address *net.UDPAddr, claim *platformTransportBudgetReservation) (*h3DialAttempt, error) {
	attempt := &h3DialAttempt{udpAddr: address, budgetReservation: claim}
	<-ctx.Done()
	attempt.close()
	return nil, context.Cause(ctx)
}

// A candidate that stalled goes again behind the others, so the one that the
// path passes wins once the path is up: 53 launches at 0 s and 4 s, 4053
// between, and 53 again while 4053, which the path does not pass, is silent.
// The claim moved on once, and stayed with 4053 to its handshake bound.
func TestWhodisRaceTriesAStalledCandidateAgain(t *testing.T) {
	stallTimeout := testingWhodisRaceSchedule.stallTimeout
	for _, kind := range []string{"alt", "platform"} {
		synctest.Test(t, func(t *testing.T) {
			launches := &whodisTestLaunches{startTime: time.Now()}
			winner, err := runWhodisTestRace(t.Context(), kind, 1, whodisTestCandidates,
				func(ctx context.Context, address *net.UDPAddr, claim *platformTransportBudgetReservation) (*h3DialAttempt, error) {
					if launched := launches.add(address.Port); address.Port == 53 && launched == 1 {
						return &h3DialAttempt{udpAddr: address, budgetReservation: claim}, nil
					}
					return whodisTestSilentDial(ctx, address, claim)
				})
			want := []whodisTestLaunch{{port: 53}, {port: 4053, after: stallTimeout}, {port: 53, after: 2 * stallTimeout}}
			if err != nil || winner.udpAddr.Port != 53 || !slices.Equal(launches.all(), want) {
				t.Fatalf("%s: %v launched %v, want %v", kind, err, launches.all(), want)
			}
			winner.close()
		})
	}
}

// Each time a candidate goes again it may hear nothing for twice as long, so a
// path slower than the stall timeout completes: here one whose first packet
// takes three seconds.
func TestWhodisRaceGivesACandidateLongerEachTime(t *testing.T) {
	stallTimeout := testingWhodisRaceSchedule.stallTimeout
	for _, kind := range []string{"alt", "platform"} {
		synctest.Test(t, func(t *testing.T) {
			launches := &whodisTestLaunches{startTime: time.Now()}
			winner, err := runWhodisTestRace(t.Context(), kind, 1, whodisTestCandidates,
				func(ctx context.Context, address *net.UDPAddr, claim *platformTransportBudgetReservation) (*h3DialAttempt, error) {
					launches.add(address.Port)
					if address.Port == 53 {
						select {
						case <-time.After(3 * stallTimeout / 2):
							return &h3DialAttempt{udpAddr: address, budgetReservation: claim}, nil
						case <-ctx.Done():
						}
					}
					return whodisTestSilentDial(ctx, address, claim)
				})
			want := []whodisTestLaunch{{port: 53}, {port: 4053, after: stallTimeout}, {port: 53, after: 2 * stallTimeout}}
			if err != nil || winner.udpAddr.Port != 53 || !slices.Equal(launches.all(), want) {
				t.Fatalf("%s: %v launched %v, want %v", kind, err, launches.all(), want)
			}
			winner.close()
		})
	}
}

// A peer that refuses an attempt ends the retries: its answer is the path's,
// and the silent candidate is the one the path does not pass. The race ends
// with it, as it did before any went again.
func TestWhodisRaceTriesNoCandidateAgainAfterARefusal(t *testing.T) {
	stallTimeout := testingWhodisRaceSchedule.stallTimeout
	refusal := errors.New("synthetic refusal")
	for _, kind := range []string{"alt", "platform"} {
		synctest.Test(t, func(t *testing.T) {
			launches := &whodisTestLaunches{startTime: time.Now()}
			_, err := runWhodisTestRace(t.Context(), kind, 1, whodisTestCandidates,
				func(ctx context.Context, address *net.UDPAddr, claim *platformTransportBudgetReservation) (*h3DialAttempt, error) {
					launches.add(address.Port)
					if address.Port == 4053 {
						quicDialReceiveClockFromContext(ctx).received()
						attempt := &h3DialAttempt{udpAddr: address, budgetReservation: claim}
						attempt.close()
						return nil, refusal
					}
					return whodisTestSilentDial(ctx, address, claim)
				})
			launched := launches.all()
			if err == nil || len(launched) < 2 || 3 < len(launched) || launched[1] != (whodisTestLaunch{port: 4053, after: stallTimeout}) {
				t.Fatalf("%s: %v launched %v", kind, err, launched)
			}
			if len(launched) == 3 {
				t.Fatalf("%s: 53 went again after 4053 refused: %v", kind, launched)
			}
		})
	}
}

// A refusal on one port ends the race once the other has stalled, rather than at
// the handshake bound of a port that the path does not pass.
func TestWhodisRaceEndsWithARefusalOnceTheOthersStall(t *testing.T) {
	stallTimeout := testingWhodisRaceSchedule.stallTimeout
	refusal := errors.New("synthetic refusal")
	for _, kind := range []string{"alt", "platform"} {
		for _, claims := range []int{1, 2} {
			synctest.Test(t, func(t *testing.T) {
				launches := &whodisTestLaunches{startTime: time.Now()}
				_, err := runWhodisTestRace(t.Context(), kind, claims, whodisTestCandidates,
					func(ctx context.Context, address *net.UDPAddr, claim *platformTransportBudgetReservation) (*h3DialAttempt, error) {
						launches.add(address.Port)
						if address.Port == 53 {
							quicDialReceiveClockFromContext(ctx).received()
							attempt := &h3DialAttempt{udpAddr: address, budgetReservation: claim}
							attempt.close()
							return nil, refusal
						}
						return whodisTestSilentDial(ctx, address, claim)
					})
				want := []whodisTestLaunch{{port: 53}, {port: 4053}}
				if took := time.Since(launches.startTime); !errors.Is(err, refusal) || took != stallTimeout || !slices.Equal(launches.all(), want) {
					t.Fatalf("%s, %d claims: %v after %s, launched %v", kind, claims, err, took, launches.all())
				}
			})
		}
	}
}

// The retries end one handshake bound after the race's start, each within its
// own stall, so a blackholed dial ends about when one attempt's would.
func TestWhodisRaceTriesForOneHandshakeBound(t *testing.T) {
	for _, kind := range []string{"alt", "platform"} {
		synctest.Test(t, func(t *testing.T) {
			launches := &whodisTestLaunches{startTime: time.Now()}
			bound := testingWhodisRaceSchedule.retryTimeout
			_, err := runWhodisTestRace(t.Context(), kind, 1, whodisTestCandidates,
				func(ctx context.Context, address *net.UDPAddr, claim *platformTransportBudgetReservation) (*h3DialAttempt, error) {
					launches.add(address.Port)
					ctx, cancel := context.WithTimeout(ctx, bound)
					defer cancel()
					return whodisTestSilentDial(ctx, address, claim)
				})
			took := time.Since(launches.startTime)
			launched := launches.all()
			if err == nil || took < bound || 2*bound+time.Minute < took || len(launched) < 8 || 12 < len(launched) {
				t.Fatalf("%s: %v after %s, launched %v", kind, err, took, launched)
			}
			if last := launched[len(launched)-1]; bound+time.Minute < last.after {
				t.Fatalf("%s: launched again %s after the start", kind, last.after)
			}
		})
	}
}

// A candidate that goes again moves no clock but its own until it hears
// something, so a dial that hears nothing is as silent as after its last first
// launch, and the platform's gate can end it (platform_h3_gate.go).
func TestQuicDialRaceRetryLeavesTheDialSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dialClock := newQuicDialReceiveClock(nil)
		ctx := withQuicDialReceiveClock(t.Context(), dialClock)
		attempts := &quicDialRaceAttempts{schedule: testingWhodisRaceSchedule}
		stallTimeout := testingWhodisRaceSchedule.stallTimeout
		time.Sleep(time.Second)
		_, first := attempts.launch(ctx, "candidate")
		launchTime := time.Now()
		if !dialClock.silentSince().Equal(launchTime) {
			t.Fatal("a first launch did not start the dial's clock")
		}
		time.Sleep(stallTimeout)
		attempts.cancelStalled(time.Now())
		attempts.ended(first, errQuicDialStalled)
		if !attempts.retries(first) {
			t.Fatal("a stalled candidate does not go again")
		}
		retryCtx, retry := attempts.launch(ctx, "candidate")
		if !dialClock.silentSince().Equal(launchTime) {
			t.Fatal("a retry started the dial's clock again")
		}
		quicDialReceiveClockFromContext(retryCtx).launch()
		if !dialClock.silentSince().Equal(launchTime) {
			t.Fatal("a retry's packets started the dial's clock again")
		}
		time.Sleep(2*stallTimeout - time.Nanosecond)
		if next := attempts.cancelStalled(time.Now()); retryCtx.Err() != nil || !next.Equal(time.Now().Add(time.Nanosecond)) {
			t.Fatalf("the retry ended within twice the stall timeout, next stall %s", time.Until(next))
		}
		quicDialReceiveClockFromContext(retryCtx).received()
		if !dialClock.silentSince().Equal(time.Now()) || attempts.attempts[retry].stalled {
			t.Fatal("what a retry heard did not move the dial's clock")
		}
		attempts.cancelAll()
	})
}
