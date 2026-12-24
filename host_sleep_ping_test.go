package connect

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

// A phone in a pocket naps: it is awake for a moment, then asleep for longer, for
// as long as it lies there. Its ping timers run only while it is awake, and the
// platform's 30 s read limit runs on, so five to ten seconds of timer could be
// more than the limit at the platform, which closed the connection, and the phone
// dialed again. These tests run the writers on a host that naps by a fixed
// pattern. Its awake time is the test's time; its real time, by which the peer
// judges, is the wall part of its readings.

const (
	napTestAwake  = time.Second
	napTestAsleep = 4 * time.Second
	// the platform's limit between two messages of a connection, and the
	// longest wait between its own heartbeats
	napTestPlatformReadTimeout = 30 * time.Second
	napTestPlatformHeartbeat   = 15 * time.Second
)

// Whose awake time is the time of the test, and whose naps move the wall clock
// alone. Safe for concurrent use.
type testNappingHost struct {
	hostClock *testHostClock
	stateLock sync.Mutex
	// the test's time at the last reading
	awakeTime time.Time
}

// The host starts phase past a boundary of the ping schedule, which its first
// pings depend on. hostClock is made outside the test's bubble, since readings
// inside one have no monotonic part.
func newTestNappingHost(hostClock *testHostClock, phase time.Duration) *testNappingHost {
	epoch := DefaultPlatformTransportSettings().PingTimeout
	hostClock.awake(WakeupTime(hostClock.Now(), epoch).Sub(hostClock.Now()) + phase)
	return &testNappingHost{
		hostClock: hostClock,
		awakeTime: time.Now(),
	}
}

// What time.Now would read on the host.
func (self *testNappingHost) Now() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	now := time.Now()
	self.hostClock.awake(now.Sub(self.awakeTime))
	self.awakeTime = now
	return self.hostClock.Now()
}

// What the peer's clock reads.
func (self *testNappingHost) realTime() time.Time {
	return self.Now().Round(0)
}

func (self *testNappingHost) nap(d time.Duration) {
	self.Now()
	self.hostClock.sleep(d)
}

// A detector whose waits the test makes, on the host's clock. Its own worker
// rests, since it would wait on the test's.
func newTestNapDetector(ctx context.Context) *SchedulerPauseDetector {
	settings := DefaultSchedulerPauseDetectorSettings()
	settings.ProbeInterval = 0
	return NewSchedulerPauseDetectorWithSettings(ctx, settings)
}

// One wait of the detector's timer, a second awake, with middle run halfway: a
// nap, and what the test looks at around it. A nil detector only lets the time
// pass.
func (self *testNappingHost) runProbe(detector *SchedulerPauseDetector, middle func()) {
	armed := self.Now()
	time.Sleep(napTestAwake / 2)
	synctest.Wait()
	middle()
	time.Sleep(napTestAwake / 2)
	synctest.Wait()
	if detector != nil {
		detector.observeSchedulerPause(nil, armed, self.Now())
		synctest.Wait()
	}
}

// Runs an idle writer for probeCount seconds awake, each with a nap, and returns
// the real time of its pings from the start, and how many fell in each second.
func runNappingPingPacer(t *testing.T, phase time.Duration, noticed bool, asleep time.Duration, probeCount int) (pingTimes []time.Duration, probePingCounts []int) {
	t.Helper()
	hostClock := newTestHostClock(t)
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultPlatformTransportSettings()
		host := newTestNappingHost(hostClock, phase)
		start := host.realTime()
		var detector *SchedulerPauseDetector
		if noticed {
			detector = newTestNapDetector(t.Context())
			defer detector.Close()
		}
		var stateLock sync.Mutex
		pingCount := func() int {
			stateLock.Lock()
			defer stateLock.Unlock()
			return len(pingTimes)
		}
		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			pacer := newPingPacer(settings.PingTimeout, settings.PingTimeout, 0, host.Now, nil)
			pacer.watchHostSleep(detector, settings.HostSleepPingTimeout)
			defer pacer.stop()
			for {
				select {
				case <-stop:
					return
				case <-pacer.timer.C:
					if !pacer.fired() {
						continue
					}
					func() {
						stateLock.Lock()
						defer stateLock.Unlock()
						pingTimes = append(pingTimes, host.realTime().Sub(start))
					}()
					pacer.pinged()
				}
			}
		}()
		synctest.Wait()
		for range probeCount {
			before := pingCount()
			host.runProbe(detector, func() {
				host.nap(asleep)
			})
			probePingCounts = append(probePingCounts, pingCount()-before)
		}
		close(stop)
		<-done
		if noticed && detector.hasSubscribers() {
			t.Error("the stopped writer is still told of sleeps")
		}
	})
	return
}

func longestPingGap(pingTimes []time.Duration, end time.Duration) time.Duration {
	longest := time.Duration(0)
	last := time.Duration(0)
	for _, pingTime := range append(append([]time.Duration(nil), pingTimes...), end) {
		longest = max(longest, pingTime-last)
		last = pingTime
	}
	return longest
}

// Ten minutes of one second awake and four asleep. Without the notices a writer
// goes up to 45 s without a ping, by where it starts on the ping schedule. With
// them it never goes longer than HostSleepPingTimeout, the nap that crosses it,
// and the rest of the wait that notices the nap.
func TestPingPacerPingsWithinThePlatformLimitThroughNaps(t *testing.T) {
	const probeCount = 120
	end := probeCount * (napTestAwake + napTestAsleep)
	bound := DefaultPlatformTransportSettings().HostSleepPingTimeout + napTestAsleep + napTestAwake
	longestUnnoticed := time.Duration(0)
	for phase := time.Duration(0); phase < DefaultPlatformTransportSettings().PingTimeout; phase += time.Second {
		pingTimes, _ := runNappingPingPacer(t, phase, false, napTestAsleep, probeCount)
		longestUnnoticed = max(longestUnnoticed, longestPingGap(pingTimes, end))

		pingTimes, _ = runNappingPingPacer(t, phase, true, napTestAsleep, probeCount)
		if longest := longestPingGap(pingTimes, end); bound < longest || napTestPlatformReadTimeout <= longest {
			t.Errorf("phase %s: %s without a ping, want at most %s: pings at %v", phase, longest, bound, pingTimes)
		}
	}
	if longestUnnoticed < napTestPlatformReadTimeout {
		t.Errorf("without the notices the longest wait was %s: these naps do not show the fault", longestUnnoticed)
	}
}

// A host that stays awake pings at the same instants with the notices as
// without, so it sends nothing more.
func TestPingPacerSendsNothingMoreOnAHostThatStaysAwake(t *testing.T) {
	const probeCount = 600
	for phase := time.Duration(0); phase < DefaultPlatformTransportSettings().PingTimeout; phase += time.Second {
		want, _ := runNappingPingPacer(t, phase, false, 0, probeCount)
		got, _ := runNappingPingPacer(t, phase, true, 0, probeCount)
		if len(want) == 0 || len(got) != len(want) {
			t.Fatalf("phase %s: %d pings in ten minutes awake, want %d", phase, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("phase %s: ping %d at %s, want %s", phase, i, got[i], want[i])
			}
		}
	}
}

// A nap costs at most one ping, whatever its length, and naps in a row no more
// than one ping per HostSleepPingTimeout of real time: the platform sends its
// own heartbeats at the shortest gap between a client's pings.
func TestPingPacerSendsAtMostOnePingPerNap(t *testing.T) {
	const probeCount = 120
	settings := DefaultPlatformTransportSettings()
	for _, asleep := range []time.Duration{time.Second, 2 * time.Second, napTestAsleep, 8 * time.Second, 14 * time.Second, time.Minute} {
		for phase := time.Duration(0); phase < settings.PingTimeout; phase += time.Second {
			unnoticed, _ := runNappingPingPacer(t, phase, false, asleep, probeCount)
			pingTimes, probePingCounts := runNappingPingPacer(t, phase, true, asleep, probeCount)
			if len(unnoticed)+probeCount < len(pingTimes) {
				t.Errorf("naps of %s, phase %s: %d pings over %d naps, %d without the notices", asleep, phase, len(pingTimes), probeCount, len(unnoticed))
			}
			for i, pingCount := range probePingCounts {
				if 1 < pingCount {
					t.Errorf("naps of %s, phase %s: nap %d cost %d pings", asleep, phase, i, pingCount)
				}
			}
			// the writer's own cadence awake is a ping per five to ten seconds
			// of timer, which naps this long never bring under the timeout
			if settings.HostSleepPingTimeout <= 5*(napTestAwake+asleep) {
				for i := 1; i < len(pingTimes); i += 1 {
					if gap := pingTimes[i] - pingTimes[i-1]; gap < settings.HostSleepPingTimeout {
						t.Errorf("naps of %s, phase %s: pings %s apart, want at least %s", asleep, phase, gap, settings.HostSleepPingTimeout)
						break
					}
				}
			}
		}
	}
}

// A notice that comes while the owner re-arms its timer is not lost: whichever
// of the two resets is last, the timer fires at once and the owner sees the
// sleep.
func TestPingPacerKeepsANoticeThatRacesItsArm(t *testing.T) {
	for _, noticeFirst := range []bool{true, false} {
		hostClock := newTestHostClock(t)
		synctest.Test(t, func(t *testing.T) {
			settings := DefaultPlatformTransportSettings()
			host := newTestNappingHost(hostClock, 0)
			detector := newTestNapDetector(t.Context())
			defer detector.Close()
			pacer := newPingPacer(settings.PingTimeout, settings.PingTimeout, 0, host.Now, nil)
			pacer.watchHostSleep(detector, settings.HostSleepPingTimeout)
			defer pacer.stop()

			host.nap(settings.HostSleepPingTimeout)
			if noticeFirst {
				pacer.noticeHostSleep()
				pacer.arm(settings.PingTimeout)
			} else {
				pacer.arm(settings.PingTimeout)
				pacer.noticeHostSleep()
			}
			start := time.Now()
			<-pacer.timer.C
			if waited := time.Since(start); waited != 0 {
				t.Errorf("notice first %t: the timer fired after %s awake, want at once", noticeFirst, waited)
			}
			if !pacer.fired() {
				t.Errorf("notice first %t: the ping is not due after the nap", noticeFirst)
			}
		})
	}
}

// The detector's timer runs only while something is subscribed, so a host with
// nothing connected is not woken by it.
func TestSchedulerPauseDetectorRestsWithoutSubscribers(t *testing.T) {
	// the shared pools start their workers outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		var passCount atomic.Int64
		settings := DefaultSchedulerPauseDetectorSettings()
		settings.passForTest = func() { passCount.Add(1) }
		detector := NewSchedulerPauseDetectorWithSettings(t.Context(), settings)
		defer detector.Close()

		time.Sleep(time.Hour)
		synctest.Wait()
		AssertEqual(t, int64(0), passCount.Load())

		pacer := newPingPacer(time.Minute, time.Minute, 0, nil, nil)
		pacer.watchHostSleep(detector, time.Minute)
		time.Sleep(10*settings.ProbeInterval + settings.ProbeInterval/2)
		synctest.Wait()
		AssertEqual(t, int64(10), passCount.Load())

		// the wait under way ends, and no other begins
		pacer.stop()
		time.Sleep(time.Hour)
		synctest.Wait()
		AssertEqual(t, int64(11), passCount.Load())
	})
}

// Runs an idle H1 connection on a napping host against a peer with the
// platform's read limit and heartbeats, both in real time. Returns how long the
// connection lived, zero when it outlived the ten minutes.
func runNappingH1Connection(t *testing.T, h1Plus bool, noticed bool, phase time.Duration) (cutOff time.Duration) {
	t.Helper()
	hostClock := newTestHostClock(t)
	synctest.Test(t, func(t *testing.T) {
		host := newTestNappingHost(hostClock, phase)
		var detector *SchedulerPauseDetector
		if noticed {
			detector = newTestNapDetector(t.Context())
			defer detector.Close()
		}
		fixture := newH1LivenessFixture(t, withH1Plus(h1Plus), func(settings *PlatformTransportSettings) {
			defaults := DefaultPlatformTransportSettings()
			settings.PingTimeout = defaults.PingTimeout
			settings.ReadTimeout = defaults.ReadTimeout
			settings.HostSleepPingTimeout = defaults.HostSleepPingTimeout
			settings.SchedulerPauseDetector = detector
			settings.hostNowForTest = host.Now
		})
		start := host.realTime()
		lastHeard := start
		lastHeartbeat := start
		heartbeatCount := fixture.heartbeats.Load()
		hear := func() {
			if count := fixture.heartbeats.Load(); count != heartbeatCount {
				heartbeatCount = count
				lastHeard = host.realTime()
			}
		}
		for host.realTime().Sub(start) < 10*time.Minute && cutOff == 0 {
			host.runProbe(detector, func() {
				hear()
				host.nap(napTestAsleep)
				// the limit runs out during the nap
				if now := host.realTime(); napTestPlatformReadTimeout <= now.Sub(lastHeard) {
					cutOff = lastHeard.Add(napTestPlatformReadTimeout).Sub(start)
				}
			})
			hear()
			if now := host.realTime(); cutOff == 0 && napTestPlatformHeartbeat <= now.Sub(lastHeartbeat) {
				lastHeartbeat = now
				if err := fixture.peer.WriteMessage(websocket.BinaryMessage, nil); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
			}
		}
		if cutOff == 0 {
			fixture.assertConnected(t)
		}
	})
	return
}

// The connection of a phone that naps stays up against the platform's limit, on
// H1+ and WebSocket. Without the notices the platform cuts it off in the first
// minute.
func TestH1ConnectionOutlivesNaps(t *testing.T) {
	resetH1UpgradeTestState(t)
	MessagePoolReturn(MessagePoolGet(1))
	for _, h1Plus := range []bool{true, false} {
		// a second past a ping boundary, where the pings of these naps fall
		// furthest apart
		const phase = time.Second
		if cutOff := runNappingH1Connection(t, h1Plus, true, phase); cutOff != 0 {
			t.Errorf("h1+=%t: the platform cut the connection off after %s", h1Plus, cutOff)
		}
		if cutOff := runNappingH1Connection(t, h1Plus, false, phase); cutOff == 0 || time.Minute < cutOff {
			t.Errorf("h1+=%t: cut off after %s without the notices: these naps do not show the fault", h1Plus, cutOff)
		}
	}
}

// The H3 stream's writer hears of a nap as the H1 writers do. Its ping timer is
// an hour from firing, so only the notice brings the ping the peer receives.
func TestH3WriterPingsAfterANap(t *testing.T) {
	forEachIpVersion(t, func(t *testing.T, ipVersion int) {
		const nextProto = "urnetwork-platform-nap-test"
		host := newTestNappingHost(newTestHostClock(t), 0)
		detector := newTestNapDetector(t.Context())
		defer detector.Close()
		peer := newH3ExactPeer(t, ipVersion, nextProto, true)
		var sleepTimeout time.Duration
		newH3ExactOwner(t, ipVersion, peer.addr.Port, nextProto, func(settings *PlatformTransportSettings) {
			settings.PingTimeout = time.Hour
			settings.SchedulerPauseDetector = detector
			settings.hostNowForTest = host.Now
			sleepTimeout = settings.HostSleepPingTimeout
		})
		deadline := time.Now().Add(5 * time.Second)
		for !detector.hasSubscribers() {
			if deadline.Before(time.Now()) {
				t.Fatal("the H3 writer is not told of sleeps")
			}
			time.Sleep(time.Millisecond)
		}
		if received := len(peer.received); received != 0 {
			t.Fatalf("the idle peer received %d messages before the nap", received)
		}
		armed := host.Now()
		host.nap(sleepTimeout)
		detector.observeSchedulerPause(nil, armed, host.Now())
		select {
		case <-peer.received:
		case err := <-peer.errs:
			t.Fatal(err)
		case <-time.After(5 * time.Second):
			t.Fatal("no ping after the nap")
		}
	})
}
