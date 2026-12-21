// The ACK worker's compression wait re-arms its timers only for a new
// deadline, while every update is still acknowledged by its deadline and a
// burst's quiet head leaves exactly one quiet interval after its last arrival.
// Its compression and quiet head deadlines each keep a timer, and neither
// timer is moved while it is pending: a Reset of a pending timer, which a P's
// timer heap may hold, makes the runtime walk that whole heap once the moved
// deadline comes (server CPUOPT21). The census, which counts such a Reset at
// the ACK compression site, records none.
package connect

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Requires the census to have recorded no change at the ACK compression site:
// no Reset, which would move a pending timer, and no stop of one.
func requireNoAckCompressTimerMoves(t *testing.T, recorder *timerCensusRecorder, what string) {
	t.Helper()
	changes := recorder.matching(func(record timerCensusRecord) bool {
		return record.site == TimerCensusSiteAckCompressTimer
	})
	if len(changes) != 0 {
		t.Fatalf("%s: the census recorded %d changes at the ACK compression site, want none: %+v", what, len(changes), changes)
	}
}

// Wakes that leave the wait's deadline where it was do not re-arm the timer,
// and the quiet head still leaves at its exact deadline.
func TestReceiveSequenceAckCompressWaitKeepsAnUnchangedDeadlineArmed(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const compressTimeout = 10 * time.Millisecond
		const quiet = compressTimeout / 10
		const wakeCount = 16
		arms := atomic.Int64{}
		sequence := newAckGapTestSequence(t, func(settings *ReceiveBufferSettings) {
			settings.AckCompressTimeout = compressTimeout
			settings.AckGapWakeSelectiveCount = 0
			settings.afterAckCompressTimerArmForTest = func(receiveSequenceId) {
				arms.Add(1)
			}
		})
		sequence.prime(t)

		// a burst quantum lands, and the wait arms for its quiet deadline
		want := deliverBurstTailTestHead(t, sequence, 1, 100*ackResponseEntryMaxByteCount)
		deliveredAt := time.Now()
		synctest.Wait()
		before := arms.Load()
		// quantum signals that move no deadline, as a signal raised before the
		// worker saw the quantum does
		for range wakeCount {
			sequence.receiveSequence.ackWindow.headQuietNotify <- struct{}{}
			synctest.Wait()
		}
		if rearms := arms.Load() - before; rearms != 0 {
			t.Fatalf("the compression wait re-armed its timer %d times for %d wakes that left its deadline unchanged", rearms, wakeCount)
		}

		time.Sleep(quiet)
		ack := readBurstTailTestAck(t, sequence)
		got, err := IdFromBytes(ack.MessageId)
		if err != nil || got != want || ack.Selective {
			t.Fatalf("the quiet head was not the delivered head: %v", ack)
		}
		if elapsed := time.Since(deliveredAt); elapsed != quiet {
			t.Fatalf("the quiet head left %s after its arrival, want %s", elapsed, quiet)
		}
	})
}

// Continuous H1 progress keeps the burst tail's quiet check from ever firing
// early. Each interval still ends with exactly one cumulative ACK for the
// newest head at its deadline, and the first ACK after a lull leaves at once.
func TestReceiveSequenceAckCompressWaitHotIntervalsKeepTheirDeadlines(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const compressTimeout = 10 * time.Millisecond
		const arrivalInterval = 500 * time.Microsecond
		const intervalCount = 10
		sequence := newAckGapTestSequence(t, func(settings *ReceiveBufferSettings) {
			settings.AckCompressTimeout = compressTimeout
			settings.AckGapWakeSelectiveCount = 0
		})
		sequence.prime(t)

		number := uint64(0)
		for interval := range intervalCount {
			intervalStart := time.Now()
			var want Id
			// a full quantum every arrival keeps the head eligible and never quiet
			for range int(compressTimeout / arrivalInterval) {
				number++
				want = deliverBurstTailTestHead(t, sequence, number, 1024*1024)
				time.Sleep(arrivalInterval)
				synctest.Wait()
				if time.Now().Before(intervalStart.Add(compressTimeout)) && len(sequence.route) != 0 {
					t.Fatalf("interval %d: continuous progress was acknowledged before its deadline", interval)
				}
			}
			ack := readBurstTailTestAck(t, sequence)
			got, err := IdFromBytes(ack.MessageId)
			if err != nil || got != want || ack.Selective {
				t.Fatalf("interval %d: the deadline response did not carry the newest head", interval)
			}
			if len(sequence.route) != 0 {
				t.Fatalf("interval %d: more than one response at the deadline", interval)
			}
		}

		// a lull: the next ACK is immediate
		time.Sleep(2 * compressTimeout)
		number++
		want := deliverBurstTailTestHead(t, sequence, number, 1)
		ack := readBurstTailTestAck(t, sequence)
		got, err := IdFromBytes(ack.MessageId)
		if err != nil || got != want {
			t.Fatal("the first ACK after a lull waited for compression")
		}
	})
}

// A burst's quiet head coming due before the armed compression deadline arms a
// timer of its own and leaves the pending compression timer as it is. The
// quiet head leaves one quiet interval after its arrival, and the selective
// ACK at the compression deadline on the timer armed for it from the start.
func TestReceiveSequenceAckCompressWaitArmsAnEarlierQuietHeadWithoutMovingThePendingTimer(t *testing.T) {
	assertMessagePoolOwnership(t)
	recorder := installTimerCensusRecorder(t, 1)
	synctest.Test(t, func(t *testing.T) {
		const compressTimeout = 10 * time.Millisecond
		const quiet = compressTimeout / 10
		arms := atomic.Int64{}
		sequence := newAckGapTestSequence(t, func(settings *ReceiveBufferSettings) {
			settings.AckCompressTimeout = compressTimeout
			settings.AckGapWakeSelectiveCount = 0
			settings.afterAckCompressTimerArmForTest = func(receiveSequenceId) {
				arms.Add(1)
			}
		})
		sequence.prime(t)
		intervalStart := time.Now()

		// a selective ACK waits for the compression deadline
		wantSelective := sequence.updateSelective(50)
		synctest.Wait()
		if got := arms.Load(); got != 1 {
			t.Fatalf("the compression wait armed %d timers, want 1", got)
		}

		// 2 ms in, a burst quantum lands, and its quiet head comes due 1 ms
		// later, before the compression deadline
		time.Sleep(2 * time.Millisecond)
		wantHead := deliverBurstTailTestHead(t, sequence, 1, 100*ackResponseEntryMaxByteCount)
		deliveredAt := time.Now()
		synctest.Wait()
		if got := arms.Load(); got != 2 {
			t.Fatalf("the earlier quiet head deadline left %d arms, want 2", got)
		}
		requireNoAckCompressTimerMoves(t, recorder, "the earlier quiet head deadline")

		time.Sleep(quiet)
		ack := readBurstTailTestAck(t, sequence)
		got, err := IdFromBytes(ack.MessageId)
		if err != nil || got != wantHead || ack.Selective {
			t.Fatalf("the quiet head was not the delivered head: %v", ack)
		}
		if elapsed := time.Since(deliveredAt); elapsed != quiet {
			t.Fatalf("the quiet head left %s after its arrival, want %s", elapsed, quiet)
		}

		// the selective ACK waits on for the deadline its timer still holds
		synctest.Wait()
		if got := arms.Load(); got != 2 {
			t.Fatalf("the wait after the quiet head re-armed a timer: %d arms, want 2", got)
		}
		time.Sleep(time.Until(intervalStart.Add(compressTimeout)))
		ack = readBurstTailTestAck(t, sequence)
		got, err = IdFromBytes(ack.MessageId)
		if err != nil || got != wantSelective || !ack.Selective {
			t.Fatalf("the compression deadline did not carry the selective ACK: %v", ack)
		}
		if elapsed := time.Since(intervalStart); elapsed != compressTimeout {
			t.Fatalf("the selective ACK left %s into the interval, want %s", elapsed, compressTimeout)
		}
		if len(sequence.route) != 0 {
			t.Fatal("more than one response at the compression deadline")
		}
		requireNoAckCompressTimerMoves(t, recorder, "the interval")
	})
}

// A turn the gap wake ends early leaves its compression timer pending, and the
// next turn's later deadline keeps it. Its fire at the old deadline is a
// recheck, which re-arms the timer once it is out of the heap, and the next
// ACK leaves at its own deadline, never at the old one.
func TestReceiveSequenceAckCompressWaitKeepsThePendingTimerForALaterDeadline(t *testing.T) {
	assertMessagePoolOwnership(t)
	recorder := installTimerCensusRecorder(t, 1)
	synctest.Test(t, func(t *testing.T) {
		const compressTimeout = 10 * time.Millisecond
		arms := atomic.Int64{}
		sequence := newAckGapTestSequence(t, func(settings *ReceiveBufferSettings) {
			settings.AckCompressTimeout = compressTimeout
			settings.AckGapWakeSelectiveCount = 3
			settings.afterAckCompressTimerArmForTest = func(receiveSequenceId) {
				arms.Add(1)
			}
		})
		sequence.prime(t)
		intervalStart := time.Now()

		// two selective ACKs wait for the compression deadline
		sequence.updateSelective(2)
		sequence.updateSelective(3)
		synctest.Wait()
		if got := arms.Load(); got != 1 {
			t.Fatalf("the compression wait armed %d timers, want 1", got)
		}

		// 4 ms in, a third makes the hole provable: the turn ends at once with
		// its timer pending
		time.Sleep(4 * time.Millisecond)
		sequence.updateSelective(4)
		gapAt := time.Now()
		for range 3 {
			if ack := readBurstTailTestAck(t, sequence); !ack.Selective {
				t.Fatalf("the gap response carried a head: %v", ack)
			}
		}

		// a selective ACK 1 ms later waits for a deadline a compression
		// interval after the gap response, later than the pending timer's
		time.Sleep(time.Millisecond)
		want := sequence.updateSelective(6)
		synctest.Wait()
		if got := arms.Load(); got != 1 {
			t.Fatalf("the later deadline moved the pending timer: %d arms, want 1", got)
		}
		requireNoAckCompressTimerMoves(t, recorder, "the later deadline")

		// the kept timer fires at the old deadline: a recheck, nothing written
		time.Sleep(time.Until(intervalStart.Add(compressTimeout)))
		synctest.Wait()
		if len(sequence.route) != 0 {
			t.Fatal("an ACK left at the earlier deadline the kept timer fired for")
		}
		if got := arms.Load(); got != 2 {
			t.Fatalf("the recheck armed %d timers in all, want 2", got)
		}

		time.Sleep(time.Until(gapAt.Add(compressTimeout)))
		ack := readBurstTailTestAck(t, sequence)
		got, err := IdFromBytes(ack.MessageId)
		if err != nil || got != want || !ack.Selective {
			t.Fatalf("the later deadline did not carry the selective ACK: %v", ack)
		}
		if elapsed := time.Since(gapAt); elapsed != compressTimeout {
			t.Fatalf("the selective ACK left %s after the gap response, want %s", elapsed, compressTimeout)
		}
		requireNoAckCompressTimerMoves(t, recorder, "the turns")
	})
}

// Later deadlines asked for while a timer is pending coalesce into that
// timer's one fire: wakes that find a burst's quiet head moved later arm
// nothing, and the fire re-arms once, for the head's last arrival, which the
// quiet head still leaves exactly one quiet interval after.
func TestReceiveSequenceAckCompressWaitCoalescesLaterDeadlinesIntoOneArm(t *testing.T) {
	assertMessagePoolOwnership(t)
	recorder := installTimerCensusRecorder(t, 1)
	synctest.Test(t, func(t *testing.T) {
		const compressTimeout = 10 * time.Millisecond
		const quiet = compressTimeout / 10
		const laterCount = 8
		const arrivalInterval = 100 * time.Microsecond
		arms := atomic.Int64{}
		sequence := newAckGapTestSequence(t, func(settings *ReceiveBufferSettings) {
			settings.AckCompressTimeout = compressTimeout
			settings.AckGapWakeSelectiveCount = 0
			settings.afterAckCompressTimerArmForTest = func(receiveSequenceId) {
				arms.Add(1)
			}
		})
		sequence.prime(t)

		// a burst quantum lands at once: its quiet head is due 1 ms later
		number := uint64(1)
		deliverBurstTailTestHead(t, sequence, number, 100*ackResponseEntryMaxByteCount)
		firstArrival := time.Now()
		synctest.Wait()
		if got := arms.Load(); got != 1 {
			t.Fatalf("the quiet head wait armed %d timers, want 1", got)
		}

		// more of the burst lands every 100 µs, each arrival moving the quiet
		// head later, and the worker wakes after each
		var want Id
		var lastArrival time.Time
		for range laterCount {
			time.Sleep(arrivalInterval)
			number++
			want = deliverBurstTailTestHead(t, sequence, number, 100*ackResponseEntryMaxByteCount)
			lastArrival = time.Now()
			sequence.receiveSequence.ackWindow.headQuietNotify <- struct{}{}
			synctest.Wait()
		}
		if got := arms.Load(); got != 1 {
			t.Fatalf("%d later deadlines left %d arms, want 1: a pending timer was moved", laterCount, got)
		}
		requireNoAckCompressTimerMoves(t, recorder, "the later deadlines")

		// the timer fires at the first deadline and re-arms once, for the last arrival
		time.Sleep(time.Until(firstArrival.Add(quiet)))
		synctest.Wait()
		if len(sequence.route) != 0 {
			t.Fatal("the quiet head left before the burst was quiet")
		}
		if got := arms.Load(); got != 2 {
			t.Fatalf("the burst's timer fire left %d arms, want 2", got)
		}
		time.Sleep(time.Until(lastArrival.Add(quiet)))
		ack := readBurstTailTestAck(t, sequence)
		got, err := IdFromBytes(ack.MessageId)
		if err != nil || got != want || ack.Selective {
			t.Fatalf("the quiet head was not the burst's last head: %v", ack)
		}
		if elapsed := time.Since(lastArrival); elapsed != quiet {
			t.Fatalf("the quiet head left %s after the last arrival, want %s", elapsed, quiet)
		}
		requireNoAckCompressTimerMoves(t, recorder, "the burst")
	})
}

// The ACK worker's compression waits among a server's pending timers. "move"
// is the one timer the worker reset for each new deadline before; "keep" is its
// compression and quiet head timers now. Each op is one compression interval
// of a receiving sequence: its wait for the compression deadline, which a
// burst's quiet head, due 1 ms after the burst lands, interrupts, and then its
// wait on for the deadline. The background timers are spread over every P's
// heap and scattered through memory, as a server's are, since a heap walk
// costs a cache miss per timer, and the process CPU per op includes the walks
// a moved pending timer sets off. pending-resets/op counts the Resets the
// runtime reported active, changes/op every runtime timer the waits touched.
func BenchmarkAckCompressWaitAmongManyTimers(b *testing.B) {
	const backgroundCount = 400_000
	const fillerByteCount = 512
	const loops = 256
	const compressTimeout = 10 * time.Millisecond
	const quiet = compressTimeout / 10
	workers := runtime.GOMAXPROCS(0)
	background := make([][]*time.Timer, workers)
	filler := make([][][]byte, workers)
	var setup sync.WaitGroup
	for w := 0; w < workers; w += 1 {
		setup.Add(1)
		go func() {
			defer setup.Done()
			for i := 0; i < backgroundCount/workers; i += 1 {
				background[w] = append(background[w], time.AfterFunc(time.Hour+time.Duration(i)*time.Millisecond, func() {}))
				filler[w] = append(filler[w], make([]byte, fillerByteCount))
				if i%1024 == 0 {
					runtime.Gosched()
				}
			}
		}()
	}
	setup.Wait()
	defer func() {
		for _, timers := range background {
			for _, timer := range timers {
				timer.Stop()
			}
		}
		runtime.KeepAlive(filler)
	}()

	type waitTimers struct {
		// a channel that fires no later than deadline, from the quiet head's
		// timer when quietHead
		arm  func(quietHead bool, deadline time.Time) <-chan time.Time
		woke func(quietHead bool)
		stop func()
	}
	pendingResets := atomic.Int64{}
	changes := atomic.Int64{}
	// the worker's one timer before: reset for each deadline but the armed one
	move := func() waitTimers {
		timer := time.NewTimer(0)
		armedDeadline := time.Time{}
		return waitTimers{
			arm: func(quietHead bool, deadline time.Time) <-chan time.Time {
				if !deadline.Equal(armedDeadline) {
					if timer.Reset(time.Until(deadline)) {
						pendingResets.Add(1)
					}
					changes.Add(1)
					armedDeadline = deadline
				}
				return timer.C
			},
			woke: func(bool) {
				armedDeadline = time.Time{}
			},
			stop: func() {
				timer.Stop()
			},
		}
	}
	keep := func() waitTimers {
		compressTimer := newCensusSequenceDeadlineTimer(TimerCensusSiteAckCompressTimer)
		quietTimer := newCensusSequenceDeadlineTimer(TimerCensusSiteAckCompressTimer)
		pick := func(quietHead bool) *sequenceDeadlineTimer {
			if quietHead {
				return quietTimer
			}
			return compressTimer
		}
		return waitTimers{
			arm: func(quietHead bool, deadline time.Time) <-chan time.Time {
				timer := pick(quietHead)
				if timer.armBy(deadline) {
					changes.Add(1)
				}
				return timer.wake
			},
			woke: func(quietHead bool) {
				pick(quietHead).woke()
			},
			stop: func() {
				compressTimer.stop()
				quietTimer.stop()
			},
		}
	}
	for _, c := range []struct {
		name      string
		newTimers func() waitTimers
	}{
		{name: "move", newTimers: move},
		{name: "keep", newTimers: keep},
	} {
		b.Run(c.name, func(b *testing.B) {
			pendingResets.Store(0)
			changes.Store(0)
			startCpu := processCpu()
			b.ResetTimer()
			var run sync.WaitGroup
			for l := 0; l < loops; l += 1 {
				run.Add(1)
				go func() {
					defer run.Done()
					timers := c.newTimers()
					defer timers.stop()
					// the burst lands 1 to 4.5 ms into each interval
					landing := time.Millisecond + time.Duration(l%8)*500*time.Microsecond
					started := make(chan struct{}, 1)
					landed := make(chan struct{}, 1)
					done := make(chan struct{})
					defer close(done)
					go func() {
						for {
							select {
							case <-done:
								return
							case <-started:
							}
							time.Sleep(landing)
							landed <- struct{}{}
						}
					}()
					for i := l; i < b.N; i += loops {
						compressDeadline := time.Now().Add(compressTimeout)
						started <- struct{}{}
						quietDeadline := time.Time{}
						for {
							now := time.Now()
							if !now.Before(compressDeadline) {
								break
							}
							if !quietDeadline.IsZero() && !now.Before(quietDeadline) {
								// the quiet head leaves, and the wait goes on for the deadline
								quietDeadline = time.Time{}
							}
							deadline, quietHead := compressDeadline, false
							if !quietDeadline.IsZero() && quietDeadline.Before(deadline) {
								deadline, quietHead = quietDeadline, true
							}
							select {
							case <-timers.arm(quietHead, deadline):
								timers.woke(quietHead)
							case <-landed:
								quietDeadline = time.Now().Add(quiet)
							}
						}
						// a burst landing late belongs to this interval
						select {
						case <-landed:
						default:
						}
					}
				}()
			}
			run.Wait()
			b.StopTimer()
			b.ReportMetric(float64(processCpu()-startCpu)/float64(b.N), "cpu-ns/op")
			b.ReportMetric(float64(pendingResets.Load())/float64(b.N), "pending-resets/op")
			b.ReportMetric(float64(changes.Load())/float64(b.N), "changes/op")
		})
	}
}
