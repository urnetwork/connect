// A sequence loop's deadline fire wakes the loop without starting a goroutine.
// The send, receive and forward loops of every client, a provider's included,
// wait on one deadline timer each, and a time.AfterFunc timer started a
// goroutine for every fire (time.goFunc): 1-2 per operation in the iOS
// scratch-transfer windows (sdk memory_bound_scratch_transfer_test.go), about
// 44 over 4 s of an idle window's clock, scratch no budget counts.
package connect

import (
	"runtime/metrics"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Goroutines the process has started. The tests read it around clock steps of
// their own bubble, in which only the fires they count are due.
func deadlineTimerTestGoroutinesCreated() uint64 {
	samples := []metrics.Sample{{Name: "/sched/goroutines-created:goroutines"}}
	metrics.Read(samples)
	return samples[0].Value.Uint64()
}

// Each fire, whether it follows a Reset of a fired timer or a pending timer's
// replacement by an earlier deadline, comes exactly at its deadline and starts
// no goroutine.
func TestSequenceDeadlineTimerFiresStartNoGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		timer := newSequenceDeadlineTimer()
		defer timer.stop()
		const fireCount = 64
		const interval = 10 * time.Millisecond
		before := deadlineTimerTestGoroutinesCreated()
		for i := range fireCount {
			start := time.Now()
			if i%2 == 1 {
				// a far deadline first, so the next replaces a pending timer
				timer.armBy(start.Add(time.Hour))
			}
			if !timer.armBy(start.Add(interval)) {
				t.Fatalf("fire %d: the deadline did not arm the timer", i)
			}
			<-timer.wake
			if waited := time.Since(start); waited != interval {
				t.Fatalf("fire %d came after %s, want %s", i, waited, interval)
			}
			timer.woke()
		}
		if created := deadlineTimerTestGoroutinesCreated() - before; created != 0 {
			t.Fatalf("%d deadline fires started %d goroutines, want none", fireCount, created)
		}
	})
}

// A lost Pack's resends, each the send loop's deadline fire, start no
// goroutine.
func TestSendSequenceResendFiresStartNoGoroutine(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		pair := newDeadlineTimerTestPair(t, func(a *ClientSettings, b *ClientSettings) {
			// no idle close in the resends' span
			a.SendBufferSettings.IdleTimeout = time.Hour
		})
		pair.sendAcked(t, 0)
		synctest.Wait()

		// every copy of the next message is lost
		writes := atomic.Int64{}
		drop := func(pack *protocol.Pack) bool {
			if pack.SequenceNumber == 1 {
				writes.Add(1)
				return true
			}
			return false
		}
		pair.drop.Store(&drop)
		pair.send(t, 1)
		waitWrites := func(count int64) {
			t.Helper()
			for range 100_000 {
				if count <= writes.Load() {
					return
				}
				time.Sleep(time.Millisecond)
				synctest.Wait()
			}
			t.Fatalf("%d of %d writes of the lost message", writes.Load(), count)
		}
		// the first write and the first resend start what the path starts once
		waitWrites(2)

		const resendCount = 4
		before := deadlineTimerTestGoroutinesCreated()
		waitWrites(2 + resendCount)
		if created := deadlineTimerTestGoroutinesCreated() - before; created != 0 {
			t.Fatalf("%d resends started %d goroutines, want none", resendCount, created)
		}
	})
}

// A receive loop's early idle fire, which only re-arms, starts no goroutine.
// The clock steps to just before the fire and then past it, off the minute
// marks of the client's periodic work.
func TestReceiveSequenceEarlyIdleFireStartsNoGoroutine(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		const idleTimeout = 150 * time.Second
		arms := atomic.Int64{}
		sequence := newDeadlineTimerTestReceiveSequence(t, func(settings *ReceiveBufferSettings) {
			settings.IdleTimeout = idleTimeout
			settings.GapTimeout = time.Hour
			settings.afterDeadlineTimerArmForTest = func(receiveSequenceId) {
				arms.Add(1)
			}
		})
		// Pack 0 arms the idle deadline; Pack 1 moves it later, leaving the
		// timer armed for the earlier one
		receiveDeadlineTimerTestPack(t, sequence, 0)
		synctest.Wait()
		time.Sleep(idleTimeout / 2)
		receiveDeadlineTimerTestPack(t, sequence, 1)
		synctest.Wait()
		time.Sleep(idleTimeout/2 - time.Second)
		synctest.Wait()

		armCount := arms.Load()
		before := deadlineTimerTestGoroutinesCreated()
		time.Sleep(time.Second)
		synctest.Wait()
		created := deadlineTimerTestGoroutinesCreated() - before
		if got := arms.Load() - armCount; got != 1 {
			t.Fatalf("the early idle fire armed the timer %d times, want 1", got)
		}
		select {
		case <-sequence.exit:
			t.Fatal("the receive sequence closed at its early idle fire")
		default:
		}
		if created != 0 {
			t.Fatalf("the early idle fire started %d goroutines, want none", created)
		}
	})
}

// A forward loop's early idle fire, which only re-arms, starts no goroutine.
// The clock steps to just before the fire and then past it, off the minute
// marks of the client's periodic work.
func TestForwardSequenceEarlyIdleFireStartsNoGoroutine(t *testing.T) {
	assertMessagePoolOwnership(t)
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		const idleTimeout = 150 * time.Second
		arms := atomic.Int64{}
		closed := atomic.Bool{}
		sequence := newDeadlineTimerTestForwardSequence(t, func(settings *ForwardBufferSettings) {
			settings.IdleTimeout = idleTimeout
			settings.afterDeadlineTimerArmForTest = func(TransferPath) {
				arms.Add(1)
			}
			settings.afterIdleCloseForTest = func(_ TransferPath, done bool) {
				if done {
					closed.Store(true)
				}
			}
		})
		// the first Pack's idle deadline stays armed past the second's
		forwardDeadlineTimerTestPack(t, sequence)
		synctest.Wait()
		time.Sleep(idleTimeout / 2)
		forwardDeadlineTimerTestPack(t, sequence)
		synctest.Wait()
		time.Sleep(idleTimeout/2 - time.Second)
		synctest.Wait()

		armCount := arms.Load()
		before := deadlineTimerTestGoroutinesCreated()
		time.Sleep(time.Second)
		synctest.Wait()
		created := deadlineTimerTestGoroutinesCreated() - before
		if got := arms.Load() - armCount; got != 1 {
			t.Fatalf("the early idle fire armed the timer %d times, want 1", got)
		}
		if closed.Load() {
			t.Fatal("the forward sequence closed at its early idle fire")
		}
		if created != 0 {
			t.Fatalf("the early idle fire started %d goroutines, want none", created)
		}
	})
}
