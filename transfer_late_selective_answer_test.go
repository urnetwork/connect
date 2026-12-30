// A receiver acknowledges messages that it holds, gives them up for earlier
// ones, and says so. Over two connections, or a path that changes the order,
// the first answers can arrive after the withdrawal. A real sender and receiver
// in simulated time; the test carries every frame.
package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// The time from the withdrawal of the last count messages until they are
// acknowledged. The copies that the withdrawal brings are lost, and then the
// old answers arrive if late is set, before or after the first message closes
// the gap.
func lateSelectiveAnswerWait(t *testing.T, count int, late bool, gapClosed bool) (waited time.Duration) {
	const warmCount, roundTrip = 3, 200 * time.Millisecond
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		fixture := newWindowRoundFixture(t, nil, func(settings *ReceiveBufferSettings) {
			settings.ReceiveQueueMaxByteCount = ByteCount(count+1) * 1024
			settings.ReceiveHoldPolicy = ReceiveHoldEvict
			settings.EvictionNotice = true
		})
		fixture.everyAnswer = true
		for range warmCount {
			answer := fixture.receive(fixture.write(1024))
			time.Sleep(roundTrip)
			fixture.forward(answer, fixture.senderIn)
		}
		first := fixture.write(1024)
		var middle, last, old []*windowRoundFrame
		for range count {
			middle = append(middle, fixture.write(1024))
		}
		for range count {
			last = append(last, fixture.write(1024))
		}
		for _, message := range last {
			old = append(old, fixture.receive(message))
		}
		for _, message := range middle {
			fixture.forward(message, fixture.receiverIn)
		}
		time.Sleep(roundTrip)
		fixture.acknowledge()
		if gone := fixture.receiver.ReceiveStats().ReceiveQueueEvictionCount; gone != uint64(count) {
			t.Fatalf("premise: the receiver gave up %d messages, not %d", gone, count)
		}
		for synctest.Wait(); len(fixture.senderOut) != 0; synctest.Wait() {
			fixture.drop(fixture.take(fixture.senderOut))
		}
		answerLate := func() {
			for _, answer := range old {
				if !answer.ack.Selective && answer.ack.GetHeld() == nil || len(answer.ack.EvictedSequenceNumbers) != 0 {
					t.Fatalf("premise: a held message was answered with %+v", answer.ack)
				}
				if late {
					fixture.forward(answer, fixture.senderIn)
				}
			}
		}
		if !gapClosed {
			answerLate()
		}
		fixture.forward(fixture.receive(first), fixture.senderIn)
		if want := warmCount + 1 + count; fixture.deliveredCount != want || fixture.ackedCount != want {
			t.Fatalf("premise: %d messages delivered and %d acknowledged, want %d", fixture.deliveredCount, fixture.ackedCount, want)
		}
		if gapClosed {
			answerLate()
		}
		start := time.Now()
		for fixture.ackedCount != warmCount+1+2*count {
			if 5*time.Minute < time.Since(start) {
				t.Fatalf("only %d of %d messages were acknowledged", fixture.ackedCount, warmCount+1+2*count)
			}
			for synctest.Wait(); len(fixture.senderOut) != 0; synctest.Wait() {
				fixture.forward(fixture.take(fixture.senderOut), fixture.receiverIn)
			}
			if len(fixture.receiverOut) == 0 {
				time.Sleep(10 * time.Millisecond)
				continue
			}
			time.Sleep(roundTrip)
			fixture.acknowledge()
		}
		waited = time.Since(start)
	})
	return
}

// An old answer changes nothing. That needs a receiver that names all it holds;
// with an answer for each message, the sender has no way to tell the old ones.
func TestLateAnswersDoNotHoldBackMessagesThatWereGivenUp(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, count := range []int{1, 4, 16} {
		for _, gapClosed := range []bool{false, true} {
			without := lateSelectiveAnswerWait(t, count, false, gapClosed)
			with := lateSelectiveAnswerWait(t, count, true, gapClosed)
			t.Logf("[late-answer] %d messages, gap closed %t: acknowledged after %s, and after %s with the old answers", count, gapClosed, without, with)
			if without != with {
				t.Errorf("%d messages, gap closed %t: with the old answers the copies arrive after %s; without them after %s", count, gapClosed, with, without)
			}
		}
	}
}
