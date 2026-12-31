// A receiver that holds messages behind an open one names all of them again in
// each answer. A sender that understands such answers must learn of everything
// else as soon as one that gets an answer for each message: that a connection
// carries nothing any more, that the receiver takes nothing more, that it was
// replaced, and what is missing among many gaps. The tests run in simulated time
// and carry every frame.
package connect

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// What a transfer took, the messages written for it, and those of them that the
// receiver had.
type groupedAnswerResult struct {
	took           time.Duration
	written, wrong int
}

// Not later than the other by more than a tenth or a fifth of a second, and
// without more writes.
func (self groupedAnswerResult) require(t *testing.T, name string, single groupedAnswerResult) {
	t.Helper()
	t.Logf("[grouped-answer] %s: %+v, and with an answer for each message %+v", name, self, single)
	if limit := single.took + max(single.took/10, 200*time.Millisecond); limit < self.took {
		t.Errorf("%s: it took %s; with an answer for each message it takes %s", name, self.took, single.took)
	}
	if single.written < self.written || single.wrong < self.wrong {
		t.Errorf("%s: %d messages were written, %d for nothing; with an answer for each message %d and %d", name, self.written, self.wrong, single.written, single.wrong)
	}
}

// One of two connections stops carrying anything without being closed. Messages
// that it brought before are held behind one that it lost. The other connection
// carries, so each answer that comes over it names those messages again.
func silentConnectionResult(t *testing.T, older bool) (result groupedAnswerResult) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		const count, more = 24, 40
		fixture := newTwoConnectionFixture(t)
		silent, sent := false, count
		// the messages that the other connection brought, and whether one of them
		// was written on the silent one after that: its answer may count for either
		brought, either, gap := map[uint64]bool{}, false, true
		look := func() {
			for synctest.Wait(); len(fixture.senderOut)+len(fixture.second) != 0; synctest.Wait() {
				route := fixture.second
				if len(route) == 0 {
					route = fixture.senderOut
				}
				frame := fixture.take(route)
				number, carries := frame.pack.SequenceNumber, len(frame.pack.Frames) != 0
				if older {
					withoutGroupedAck(fixture.windowRoundFixture, frame)
				}
				lost := route == fixture.senderOut && (silent || carries && (number == fixture.first || fixture.first+16 <= number))
				// the gap stays open until all messages are sent
				gap = gap && sent < count+more
				lost = lost || gap && carries && number == fixture.first
				if silent && carries {
					result.written++
					either = either || route == fixture.senderOut && brought[number]
					brought[number] = brought[number] || !lost
				}
				if !lost {
					fixture.forward(frame, fixture.receiverIn)
					continue
				}
				if silent && carries && route == fixture.senderOut {
					result.wrong++
				}
				fixture.drop(frame)
			}
		}
		carry := func(duration time.Duration) {
			for end := time.Now().Add(duration); time.Now().Before(end); {
				look()
				time.Sleep(5 * time.Millisecond)
				fixture.carryAnswers(nil)
			}
		}
		fixture.first = fixture.receiveSequence().nextSequenceNumber
		fixture.send(count, 8)
		carry(100 * time.Millisecond)
		if held, _ := fixture.receiveSequence().receiveQueue.QueueSize(); held != 15 || fixture.ackedCount != 3 {
			t.Fatalf("premise: the receiver holds %d messages and acknowledged %d", held, fixture.ackedCount-3)
		}
		silent = true
		silentSince, checked := time.Now(), 0
		requireSilent := func() {
			t.Helper()
			if either || !gap {
				return
			}
			checked++
			sequence := fixture.sequence()
			if last, answered := sequence.laneLastAck(fixture.senderOut); answered && silentSince.Before(last) {
				t.Fatalf("the sender takes an answer %s after the connection went silent for one to it", last.Sub(silentSince))
			}
			age, answered := sequence.contractMultiRouteWriter.(transferRouteAckProgressReader).RouteAckProgressAge(fixture.senderOut)
			if silence := time.Since(silentSince); answered && age < silence {
				t.Fatalf("the connection has been silent for %s, and the sender counts %s", silence, age)
			}
		}
		transport := fixture.join()
		start := time.Now()
		for range more {
			fixture.send(1, 8)
			carry(50 * time.Millisecond)
			requireSilent()
			sent++
		}
		for fixture.ackedCount < 3+count+more {
			if 5*time.Minute < time.Since(start) {
				t.Fatalf("%d of %d messages were acknowledged", fixture.ackedCount-3, count+more)
			}
			carry(10 * time.Millisecond)
			requireSilent()
		}
		result.took = time.Since(start)
		if checked < 10 {
			t.Fatalf("premise: the silent connection was looked at %d times", checked)
		}
		fixture.requireComplete(count + more)
		fixture.sender.RouteManager().RemoveTransport(transport)
	})
	return
}

// The sender picks one of two equal connections at random, so the runs differ a
// little. What each must show is that the connection counts as silent, and that
// everything arrives.
func TestGroupedAnswersDoNotHideASilentConnection(t *testing.T) {
	GetMessagePoolAggregateStats()
	for range 2 {
		grouped, single := silentConnectionResult(t, false), silentConnectionResult(t, true)
		t.Logf("[grouped-answer] a silent connection: %+v, and with an answer for each message %+v", grouped, single)
	}
}

// An exit holds messages behind one that never reaches it, and takes nothing
// more, for good. It answers what it turns away. Its client gives it up as early
// as one whose answers don't arrive.
func TestGroupedAnswersDoNotKeepAnExitThatTakesNothing(t *testing.T) {
	GetMessagePoolAggregateStats()
	lifetime := func(answered bool) (took time.Duration, answers int) {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			fixture := newFifoRepairRoundFixture(t, func(receiver bool, settings *ClientSettings) {
				if receiver {
					return
				}
				// a window client whose link delivers
				warmSince := time.Now()
				settings.linkEvidence = func(time.Time) linkEvidence {
					return linkEvidence{warm: true, warmSince: warmSince}
				}
				settings.SendBufferSettings.AckTimeout = 30 * time.Second
				settings.SendBufferSettings.WarmAckTimeout = 12 * time.Second
			})
			sequence := fixture.sequence()
			fixture.flight(8, func(index int) bool { return index == 0 })
			fixture.carryAnswers(nil)
			if held, _ := fixture.receiveSequence().receiveQueue.QueueSize(); held != 7 {
				t.Fatalf("premise: the exit holds %d messages", held)
			}
			fixture.fill()
			defer fixture.release()
			fixture.send(4, 1)
			start := time.Now()
			for sequence.ctx.Err() == nil {
				if 5*time.Minute < time.Since(start) {
					t.Fatal("the client keeps the exit")
				}
				fixture.carryToReceiver(func(number uint64) bool { return number == fixture.first })
				time.Sleep(fifoRepairRoundTrip / 2)
				for synctest.Wait(); len(fixture.receiverOut) != 0; synctest.Wait() {
					answer := fixture.take(fixture.receiverOut)
					answers++
					if answered {
						fixture.forward(answer, fixture.senderIn)
					} else {
						fixture.drop(answer)
					}
				}
			}
			took = time.Since(start)
			if fixture.ackedCount != 3 {
				t.Fatalf("premise: the exit took %d messages", fixture.ackedCount-3)
			}
		})
		return
	}
	silent, _ := lifetime(false)
	took, answers := lifetime(true)
	t.Logf("[grouped-answer] given up after %s with %d answers, and after %s without", took, answers, silent)
	if silent+silent/10 < took {
		t.Fatalf("the client kept an exit that turned everything away for %s, and a silent one for %s", took, silent)
	}
}

// The state of a transfer over one connection, with a round trip between a
// message and its answer.
type groupedAnswerRun struct {
	*windowRoundFixture
	older bool
	// what the receiver has got
	arrived map[uint64]bool
}

const groupedAnswerRoundTrip = 200 * time.Millisecond

func newGroupedAnswerRun(t *testing.T, older bool) *groupedAnswerRun {
	t.Helper()
	self := &groupedAnswerRun{windowRoundFixture: newWindowRoundFixture(t, nil, nil), older: older, arrived: map[uint64]bool{}}
	self.everyAnswer = true
	for range 3 {
		self.offerMessage(false)
		self.answer()
	}
	return self
}

// Writes the next message and lets it arrive, or not.
func (self *groupedAnswerRun) offerMessage(lost bool) {
	self.t.Helper()
	frame := self.write(1024)
	if lost {
		self.drop(frame)
		return
	}
	self.bring(frame)
}

func (self *groupedAnswerRun) bring(frame *windowRoundFrame) {
	self.t.Helper()
	if self.older {
		withoutGroupedAck(self.windowRoundFixture, frame)
	}
	self.arrived[frame.pack.SequenceNumber] = true
	self.forward(frame, self.receiverIn)
}

func (self *groupedAnswerRun) answer() {
	self.t.Helper()
	time.Sleep(groupedAnswerRoundTrip)
	self.acknowledge()
}

// Carries everything until all messages are acknowledged.
func (self *groupedAnswerRun) finish(count int) (result groupedAnswerResult) {
	self.t.Helper()
	start := time.Now()
	for self.ackedCount < count {
		if 10*time.Minute < time.Since(start) {
			self.t.Fatalf("%d of %d messages were acknowledged after %s", self.ackedCount, count, time.Since(start))
		}
		for synctest.Wait(); len(self.senderOut) != 0; synctest.Wait() {
			frame := self.take(self.senderOut)
			result.written++
			if self.arrived[frame.pack.SequenceNumber] {
				result.wrong++
			}
			self.bring(frame)
		}
		if len(self.receiverOut) == 0 {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		self.answer()
	}
	result.took = time.Since(start)
	return
}

// Every second message is lost, and for a while the copies are lost too, so there
// are more gaps than one answer can name, and time for a sender to write again
// what it takes for missing. It writes nothing that arrived.
func TestGroupedAnswersWithMoreGapsThanFit(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, gaps := range []int{4, 60, 400} {
		result := func(older bool) (result groupedAnswerResult) {
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				run := newGroupedAnswerRun(t, older)
				for index := range 2 * gaps {
					run.offerMessage(index%2 == 0)
				}
				run.answer()
				lost := map[uint64]bool{}
				for index := range gaps {
					lost[uint64(3+2*index)] = true
				}
				for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
					for synctest.Wait(); len(run.senderOut) != 0; synctest.Wait() {
						frame := run.take(run.senderOut)
						if number := frame.pack.SequenceNumber; lost[number] {
							run.drop(frame)
						} else {
							result.wrong++
							run.bring(frame)
						}
					}
					run.acknowledge()
				}
				rest := run.finish(3 + 2*gaps)
				result.took, result.written, result.wrong = rest.took, rest.written+result.wrong, rest.wrong+result.wrong
				if result.written < gaps {
					t.Fatalf("premise: %d messages were written for %d gaps", result.written, gaps)
				}
			})
			return
		}
		result(false).require(t, "many gaps", result(true))
	}
}

// The receiver loses all that it knew, as an exit that starts again, or that is
// replaced by one of another version behind the same address. The sender goes on
// with the same transfer.
func (self *groupedAnswerRun) replaceReceiver(older bool) {
	self.t.Helper()
	// what it would have said at the end is lost with it
	self.replaceReceiverSaying(older, self.drop)
}

// The same, with what the first receiver says at its end.
func (self *groupedAnswerRun) replaceReceiverSaying(older bool, last func(*windowRoundFrame)) {
	self.t.Helper()
	settings, replaced := self.receiver.settings, self.receiver
	done := make(chan struct{})
	self.workerDones = append(self.workerDones, done)
	replaced.Close()
	go func() {
		// some of its work ends with the fixture
		defer close(done)
		if err := replaced.CloseAndWait(context.Background()); err != nil {
			self.t.Error(err)
		}
	}()
	for synctest.Wait(); len(self.receiverOut) != 0; synctest.Wait() {
		last(self.take(self.receiverOut))
	}
	self.older, self.arrived = older, map[uint64]bool{}
	self.receiver = NewClient(self.ctx, replaced.ClientId(), NewNoContractClientOob(), settings)
	self.receiver.ContractManager().AddNoContractPeer(self.sender.ClientId())
	self.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		self.deliveredCount += len(frames)
	})
	self.receiver.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{self.receiverOut})
	self.receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{self.receiverIn})
}

// The sender learns from the answers of the second receiver what the first one
// took with it, as fast as from a notice of the first. Without either it asks
// for one message after the other.
func TestGroupedAnswersOfAReplacedReceiver(t *testing.T) {
	GetMessagePoolAggregateStats()
	result := func(before bool, after bool, notice bool) (result groupedAnswerResult) {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			run := newGroupedAnswerRun(t, before)
			for index := range 20 {
				run.offerMessage(index == 0)
			}
			run.answer()
			notices := []*windowRoundFrame{}
			run.replaceReceiverSaying(after, func(last *windowRoundFrame) {
				if notice {
					notices = append(notices, last)
				} else {
					run.drop(last)
				}
			})
			// the second one misses a message too, and holds what follows
			for index := range 20 {
				run.offerMessage(index == 0)
			}
			// a notice comes with the next answers
			for _, last := range notices {
				run.forward(last, run.senderIn)
			}
			run.answer()
			result = run.finish(3 + 40)
		})
		return
	}
	noticed, silent := result(true, true, true), result(true, true, false)
	result(false, false, false).require(t, "the same version again", noticed)
	result(true, false, false).require(t, "a newer version after an older one", noticed)
	result(false, true, false).require(t, "an older version after a newer one", silent)
}

// The numbers of the messages that the sender takes for held.
func (self *windowRoundFixture) marked() []uint64 {
	self.t.Helper()
	numbers := []uint64{}
	sequence := self.sequence()
	sequence.resendQueue.stateLock.Lock()
	defer sequence.resendQueue.stateLock.Unlock()
	for _, item := range sequence.sendItems {
		if item.selectiveAcked {
			numbers = append(numbers, item.sequenceNumber)
		}
	}
	slices.Sort(numbers)
	return numbers
}

func (self *groupedAnswerRun) requireMarked(when string, first uint64, last uint64) {
	self.t.Helper()
	want := []uint64{}
	for number := first; number <= last; number++ {
		want = append(want, number)
	}
	if marked := self.marked(); !slices.Equal(marked, want) {
		self.t.Fatalf("%s the sender takes the messages %v for held; want %v", when, marked, want)
	}
}

// The first receiver has given many answers and holds all but the first of
// count messages, whose last answer comes late or never. The second knows
// nothing of them and gets the next message.
func replacedReceiverRun(t *testing.T, count int) (run *groupedAnswerRun, late *windowRoundFrame) {
	t.Helper()
	run = newGroupedAnswerRun(t, false)
	for range 40 {
		run.offerMessage(false)
		run.acknowledge()
	}
	first := run.nextNumber
	for index := range count {
		run.offerMessage(index == 0)
	}
	answers := run.takeAcknowledgements()
	for _, answer := range answers {
		run.forward(answer, run.senderIn)
	}
	// the last answer once more
	last := answers[len(answers)-1]
	late = &windowRoundFrame{ack: last.ack}
	var err error
	if late.bytes, err = ProtoMarshal(&protocol.TransferFrame{
		TransferPath: TransferPath{SourceId: run.receiver.ClientId(), DestinationId: run.sender.ClientId()}.ToProtobuf(),
		Ack:          last.ack,
	}); err != nil {
		t.Fatal(err)
	}
	run.heldFrames = append(run.heldFrames, late)
	run.requireMarked("premise: with the first receiver's answers", first+1, first+uint64(count)-1)
	run.replaceReceiver(false)
	run.offerMessage(false)
	return
}

// The first answer of the second receiver counts, however many the first one
// has given. It names one message, so the sender takes no other for held.
func TestFirstAnswerOfAReplacedReceiverCounts(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		run, _ := replacedReceiverRun(t, 20)
		last := run.nextNumber - 1
		run.acknowledge()
		run.requireMarked("after the second receiver's first answer", last, last)
		run.finish(int(run.nextNumber))
	})
}

// An answer of the first receiver comes after the first of the second one. What
// it says is wrong until the next answer. If the sender writes nothing new, the
// next answer is the one to the message that was open all the time.
func TestLateAnswerOfAReplacedReceiverIsPutRight(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, more := range []bool{false, true} {
		result := func(withLate bool) (result groupedAnswerResult) {
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				run, late := replacedReceiverRun(t, 20)
				first := run.nextNumber - 1
				run.acknowledge()
				if withLate {
					run.forward(late, run.senderIn)
				}
				if more {
					run.offerMessage(false)
					run.acknowledge()
					run.requireMarked("after the next answer", first, first+1)
				}
				result = run.finish(int(run.nextNumber))
			})
			return
		}
		with, without := result(true), result(false)
		t.Logf("[grouped-answer] another message %t: %+v with the late answer, %+v without", more, with, without)
		if without.took+2*groupedAnswerRoundTrip < with.took {
			t.Errorf("another message %t: an old answer put the rest off to %s; without it that takes %s", more, with.took, without.took)
		}
	}
}

// A full message of a connection that takes them.
const goneMessageByteCount = 8 * DefaultMtu

// The receiver is replaced while it holds a window of messages. Either it says at
// the end that they are gone, or that is lost, and the first answer of the next
// one doesn't name them. Returns when each was written again, counted from then.
func goneMessagesWrittenAfter(t *testing.T, count int, notice bool) (writtenAfter []time.Duration) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		run := &groupedAnswerRun{windowRoundFixture: newWindowRoundFixture(t, func(settings *SendBufferSettings) {
			settings.WindowSizing = WindowSizingFromDelivery
			settings.ResendQueueBudget = NewTransferMemoryBudget(mib(8))
			settings.ApplyWindowSizing()
		}, nil, TransportTypeH1), older: notice, arrived: map[uint64]bool{}}
		run.everyAnswer = true
		// the sender paces what it writes
		offer := func(lost bool) {
			if admitted, err := run.send(goneMessageByteCount); !admitted {
				t.Fatalf("message %d was refused: %v", run.nextNumber, err)
			}
			run.nextNumber++
			var frame *windowRoundFrame
			for frame == nil || frame.pack.SequenceNumber != run.nextNumber-1 {
				if frame != nil {
					// a copy of the lost one
					run.drop(frame)
				}
				for synctest.Wait(); len(run.senderOut) == 0; synctest.Wait() {
					time.Sleep(time.Millisecond)
				}
				frame = run.take(run.senderOut)
			}
			if lost {
				run.drop(frame)
			} else {
				run.bring(frame)
			}
		}
		// warm rounds, for the pace
		for range 8 {
			for range 16 {
				offer(false)
			}
			run.answer()
		}
		if run.sequence().windowPacer.service == nil {
			t.Fatal("premise: the sender doesn't pace")
		}
		first := run.nextNumber
		for index := range count {
			offer(index == 0)
		}
		run.acknowledge()
		if marked := run.marked(); len(marked) != count-1 {
			t.Fatalf("premise: the sender takes %d messages for held, not %d", len(marked), count-1)
		}
		run.replaceReceiverSaying(notice, func(last *windowRoundFrame) {
			if notice {
				run.forward(last, run.senderIn)
			} else {
				run.drop(last)
			}
		})
		if !notice {
			offer(false)
			run.acknowledge()
		}
		start := time.Now()
		times := map[uint64]time.Duration{}
		for len(times) < count-1 && time.Since(start) < 2*time.Minute {
			for synctest.Wait(); len(run.senderOut) != 0; synctest.Wait() {
				frame := run.take(run.senderOut)
				number := frame.pack.SequenceNumber
				if _, again := times[number]; !again && first < number && number < first+uint64(count) {
					times[number] = time.Since(start)
				}
				// none arrives, so that no answer brings the next one
				run.drop(frame)
			}
			time.Sleep(time.Millisecond)
		}
		if len(times) != count-1 {
			t.Fatalf("notice %t: %d of %d messages were written again", notice, len(times), count-1)
		}
		for _, after := range times {
			writtenAfter = append(writtenAfter, after)
		}
		slices.Sort(writtenAfter)
	})
	return
}

// The most messages written within the time.
func mostWithin(times []time.Duration, window time.Duration) (most int) {
	for index, from := range times {
		count := 0
		for _, at := range times[index:] {
			if at < from+window {
				count++
			}
		}
		most = max(most, count)
	}
	return
}

// What the newest answer no longer names goes out again as after a notice that
// the messages are gone: as soon, and not faster.
func TestMessagesNoLongerNamedGoAtThePaceOfANotice(t *testing.T) {
	GetMessagePoolAggregateStats()
	const count = 100
	noticed := goneMessagesWrittenAfter(t, count, true)
	last := len(noticed) - 1
	t.Logf("[grouped-answer] notice: %s to %s, at most %d in 10ms", noticed[0], noticed[last], mostWithin(noticed, 10*time.Millisecond))
	absent := goneMessagesWrittenAfter(t, count, false)
	t.Logf("[grouped-answer] not named: %s to %s, at most %d in 10ms", absent[0], absent[last], mostWithin(absent, 10*time.Millisecond))
	if noticed[last]+groupedAnswerRoundTrip < absent[last] {
		t.Errorf("the last message no longer named was written again after %s; after a notice that takes %s", absent[last], noticed[last])
	}
	if most, want := mostWithin(absent, 10*time.Millisecond), mostWithin(noticed, 10*time.Millisecond); want+want/10+1 < most {
		t.Errorf("%d messages no longer named were written within 10ms; after a notice at most %d", most, want)
	}
}

// Only the id of an answer acknowledges. An answer that names every message as
// held, also the one that its id shows to be missing, retires nothing.
func TestAnswerRetiresOnlyWhatItsIdShows(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		run := newGroupedAnswerRun(t, false)
		first := run.nextNumber
		for index := range 10 {
			run.offerMessage(index == 0)
		}
		answers := run.takeAcknowledgements()
		last := answers[len(answers)-1]
		withFirstHeld(t, run.windowRoundFixture, last, first+8)
		acked := run.ackedCount
		open, openByteCount := run.sequence().resendQueue.QueueSize()
		run.forward(last, run.senderIn)
		if count, byteCount := run.sequence().resendQueue.QueueSize(); count != open || byteCount != openByteCount || run.ackedCount != acked {
			t.Fatalf("an answer that shows nothing retired %d messages: %d bytes are open, not %d", open-count, byteCount, openByteCount)
		}
		run.finish(int(run.nextNumber))
	})
}
