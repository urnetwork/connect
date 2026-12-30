// A sender and a receiver over a path that loses, doubles, delays and reorders
// what both write, against a model that only knows which messages have arrived.
// The sender may take a message for held only if it has arrived, and an answer
// that names what is held names all of it. A real sender and receiver in
// simulated time; the test carries every frame.
package connect

import (
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// What an answer says about the messages behind an open one.
type arrivedModelAnswer struct {
	receiver uint32
	order    uint64
	// every number below has arrived, as the answer's message id says
	next uint64
	// the numbers named. With more, the answer says nothing about the others.
	numbers map[uint64]bool
	more    bool
}

// nil for an answer that names a single message.
func (self *arrivedModel) newAnswer(ack *protocol.Ack) *arrivedModelAnswer {
	self.t.Helper()
	held := ack.GetHeld()
	if held == nil {
		return nil
	}
	ranges := varintsOf(self.t, held.Ranges)
	if len(ranges)%2 != 0 {
		self.t.Fatalf("an answer has the ranges %v", ranges)
	}
	answer := &arrivedModelAnswer{receiver: held.Receiver, order: held.Order, numbers: map[uint64]bool{}, more: held.More}
	if !ack.Selective {
		answer.next = self.messageIdNumbers[string(ack.MessageId)] + 1
	}
	number := uint64(0)
	for index := 0; index < len(ranges); index += 2 {
		gap, count := ranges[index], ranges[index+1]
		if gap == 0 && index != 0 || count == 0 {
			self.t.Fatalf("an answer has the ranges %v", ranges)
		}
		number += gap
		for range count {
			answer.numbers[number] = true
			number++
		}
	}
	return answer
}

// A frame under way.
type arrivedModelFrame struct {
	*windowRoundFrame
	to     Route
	at     time.Time
	answer *arrivedModelAnswer
	// the connection that takes the message
	connection int
}

type arrivedModel struct {
	*windowRoundFixture
	seed uint64
	// the application's
	generator *rand.Rand
	// the share of the frames lost and doubled, and how much later than the
	// others one can be
	lostShare, doubledShare float64
	lateMax                 time.Duration
	// how many messages wait for their acknowledgement at most, and how many are
	// written at once
	openMax, burst int
	// of each message
	byteCount int
	// a second connection for the messages, if any
	second Route
	// how much later each frame is than its fate says
	later func(*arrivedModelFrame) time.Duration
	// called every 2 ms
	look func()
	// the sender doesn't say that it understands an answer naming several
	// messages, as one of an older version
	older bool
	// the receiver gives up what it holds for earlier messages
	givesUp bool
	// the share of the answers that lose some of what they name, and say so
	shortShare float64
	// how often no connection takes a message for a while, of the looks
	blockedShare float64

	underWay []*arrivedModelFrame
	// while no connection takes a message
	blockedUntil time.Time
	blockedCount int
	shortCount   int
	arrived      map[uint64]bool
	// when a copy of the message came last
	arrivedAt map[uint64]time.Time
	// all below have arrived
	next uint64
	// of the messages by their ids, and how often each frame was written
	messageIdNumbers map[string]uint64
	frameCounts      map[[2]uint64]uint64
	sent             int
	// the messages written, and those of them that had arrived
	writes, needless int
	// of the answers written and taken in
	writtenBy                uint32
	writtenOrder, takenOrder uint64
	groupedCount             int
	// the last answer written since the last look
	written *arrivedModelAnswer
	// what the newest answer taken in says is held
	taken *arrivedModelFrame
}

// What happens to a frame depends on what it is, and not on the frames written
// before it. The order in which the answers of one moment are written varies.
func (self *arrivedModel) fate(frame *arrivedModelFrame) *rand.Rand {
	self.t.Helper()
	kind, number := uint64(0), uint64(0)
	if frame.pack != nil {
		number = frame.pack.SequenceNumber
		self.messageIdNumbers[string(frame.pack.MessageId)] = number
	} else {
		var known bool
		if number, known = self.messageIdNumbers[string(frame.ack.MessageId)]; !known {
			self.t.Fatalf("an answer names an unknown message: %+v", frame.ack)
		}
		if kind = 1; frame.ack.Selective {
			kind = 2
		}
	}
	key := [2]uint64{kind, number}
	self.frameCounts[key]++
	return rand.New(rand.NewPCG(self.seed, kind<<62|number<<24|self.frameCounts[key]))
}

func (self *arrivedModel) nextNumber() uint64 {
	for self.arrived[self.next] {
		self.next++
	}
	return self.next
}

// The number of the first message that the receiver misses.
func (self *arrivedModel) receiverNext() uint64 {
	self.t.Helper()
	if self.givesUp {
		return self.receiveSequence().nextSequenceNumber
	}
	return self.nextNumber()
}

// Every frame written since the last look gets its fate.
func (self *arrivedModel) collect() {
	self.t.Helper()
	synctest.Wait()
	for index, line := range []struct{ from, to Route }{{self.senderOut, self.receiverIn}, {self.second, self.receiverIn}, {self.receiverOut, self.senderIn}} {
		if index == 0 && self.blocked() {
			continue
		}
		for ; len(line.from) != 0; synctest.Wait() {
			frame := &arrivedModelFrame{windowRoundFrame: self.take(line.from), to: line.to, connection: index}
			if frame.pack != nil {
				self.writes++
				if self.arrived[frame.pack.SequenceNumber] {
					self.needless++
				}
				if self.older {
					withoutGroupedAck(self.windowRoundFixture, frame.windowRoundFrame)
				}
			} else {
				self.checkWritten(frame)
			}
			fate := self.fate(frame)
			if fate.Float64() < self.lostShare {
				self.drop(frame.windowRoundFrame)
				continue
			}
			if frame.answer != nil && fate.Float64() < self.shortShare {
				self.shorten(frame, fate)
			}
			if fate.Float64() < self.doubledShare {
				double := *frame
				double.windowRoundFrame = &windowRoundFrame{bytes: MessagePoolCopy(frame.bytes), pack: frame.pack, ack: frame.ack}
				self.heldFrames = append(self.heldFrames, double.windowRoundFrame)
				self.start(&double, fate)
			}
			self.start(frame, fate)
		}
	}
	if self.written != nil && self.written.next != self.receiverNext() && self.receiver.settings.ReceiveBufferSettings.AckCompressTimeout == 0 {
		self.t.Fatalf("the last answer says that all below %d have arrived; the next one is %d", self.written.next, self.receiverNext())
	}
	self.written = nil
}

// Takes away some of what the answer names, as if it had no room for all. Some
// is left, as it is with a receiver.
func (self *arrivedModel) shorten(frame *arrivedModelFrame, fate *rand.Rand) {
	self.t.Helper()
	all := varintsOf(self.t, frame.ack.Held.Ranges)
	ranges, from, next := []uint64{}, uint64(0), uint64(0)
	for index := 0; index < len(all); index += 2 {
		first := from + all[index]
		from = first + all[index+1]
		if last := index+2 == len(all); fate.IntN(2) == 0 || last && len(ranges) == 0 {
			ranges, next = append(ranges, first-next, from-first), from
		}
	}
	if len(ranges) != len(all) {
		frame.ack.Held.Ranges, frame.ack.Held.More = varints(ranges...), true
		self.rewrite(frame.windowRoundFrame)
		frame.answer = self.newAnswer(frame.ack)
		self.shortCount++
	}
}

// Fills the connection, so that the next message to be written waits.
func (self *arrivedModel) block(length time.Duration) {
	for self.blockedUntil = time.Now().Add(length); len(self.senderOut) < cap(self.senderOut); {
		self.senderOut <- MessagePoolGet(1)
	}
	self.blockedCount++
}

// Whether the connection takes no message. When it does again, what filled it
// goes first.
func (self *arrivedModel) blocked() bool {
	if self.blockedUntil.IsZero() {
		return false
	}
	if time.Now().Before(self.blockedUntil) {
		return true
	}
	self.blockedUntil = time.Time{}
	for range cap(self.senderOut) {
		MessagePoolReturn(<-self.senderOut)
	}
	synctest.Wait()
	return false
}

func (self *arrivedModel) start(frame *arrivedModelFrame, fate *rand.Rand) {
	frame.at = time.Now().Add(50*time.Millisecond + time.Duration(fate.Int64N(int64(self.lateMax)+1)))
	if self.later != nil {
		frame.at = frame.at.Add(self.later(frame))
	}
	self.underWay = append(self.underWay, frame)
}

// The answer against what the receiver has at this moment.
func (self *arrivedModel) checkWritten(frame *arrivedModelFrame) {
	self.t.Helper()
	answer := self.newAnswer(frame.ack)
	if frame.answer = answer; answer == nil {
		return
	}
	if self.older {
		self.t.Fatalf("a sender that didn't ask for it got the answer %+v", frame.ack)
	}
	self.groupedCount++
	if self.groupedCount == 1 {
		self.writtenBy = answer.receiver
	}
	if answer.receiver == 0 || answer.receiver != self.writtenBy {
		self.t.Fatalf("the receiver calls itself %d after %d", answer.receiver, self.writtenBy)
	}
	if answer.order <= self.writtenOrder {
		self.t.Fatalf("an answer has the order %d after %d", answer.order, self.writtenOrder)
	}
	self.writtenOrder = answer.order
	next, there := self.receiverNext(), func(number uint64) bool { return self.arrived[number] }
	if self.givesUp {
		sequence := self.receiveSequence()
		there = func(number uint64) bool {
			return number < next || sequence.receiveQueue.GetBySequenceNumber(number) != nil
		}
	}
	// an answer can be written while the receiver still hands messages on
	if self.written = answer; next < answer.next {
		self.t.Fatalf("an answer says that all below %d have arrived; the next one is %d", answer.next, next)
	}
	for number := answer.next; number < uint64(self.sent); number++ {
		if held, named := there(number), answer.numbers[number]; named && !held {
			self.t.Fatalf("an answer names %d, which isn't there", number)
		} else if held && !named && self.arrivedAt[number].Before(time.Now()) && !answer.more {
			// one that comes at the same time can be too late for this answer
			self.t.Fatalf("an answer that names all doesn't name %d, which is there since %s", number, time.Since(self.arrivedAt[number]))
		}
	}
}

// The next frame that is due, if any, reaches its end.
func (self *arrivedModel) arrive() bool {
	self.t.Helper()
	due := -1
	for index, frame := range self.underWay {
		if !frame.at.After(time.Now()) && (due < 0 || frame.at.Before(self.underWay[due].at)) {
			due = index
		}
	}
	if due < 0 {
		return false
	}
	frame := self.underWay[due]
	self.underWay = slices.Delete(self.underWay, due, due+1)
	if frame.pack != nil {
		if len(frame.pack.Frames) != 1 {
			self.t.Fatalf("premise: message %d has %d parts", frame.pack.SequenceNumber, len(frame.pack.Frames))
		}
		self.arrived[frame.pack.SequenceNumber], self.arrivedAt[frame.pack.SequenceNumber] = true, time.Now()
	}
	self.forward(frame.windowRoundFrame, frame.to)
	newest := frame.answer != nil && self.takenOrder < frame.answer.order
	if newest {
		self.takenOrder, self.taken = frame.answer.order, frame
	}
	self.checkTaken(newest)
	return true
}

// What the sender takes for held, against the model. It takes all that the newest
// answer names when that arrives, or once its write is done. Later it may ask
// again for one of them, and for the first open one at once.
func (self *arrivedModel) checkTaken(newest bool) {
	self.t.Helper()
	if !self.givesUp && uint64(self.deliveredCount) != self.nextNumber() {
		self.t.Fatalf("%d messages were delivered; the first %d have arrived", self.deliveredCount, self.nextNumber())
	}
	if self.deliveredCount < self.ackedCount {
		self.t.Fatalf("%d messages are acknowledged and only %d delivered", self.ackedCount, self.deliveredCount)
	}
	items := self.sequence().sendItems
	first := uint64(self.sent)
	for _, item := range items {
		first = min(first, item.sequenceNumber)
	}
	for _, item := range items {
		number := item.sequenceNumber
		if item.selectiveAcked && !self.arrived[number] {
			self.t.Fatalf("the sender takes message %d for held, which never arrived", number)
		}
		if self.taken == nil || number < self.taken.answer.next {
			continue
		}
		answer := self.taken.answer
		if newest && answer.numbers[number] && !item.selectiveAcked && number != first && self.blockedUntil.IsZero() {
			self.t.Fatalf("the sender doesn't take message %d for held, which the newest answer names", number)
		}
		if item.selectiveAcked && !answer.numbers[number] && !answer.more && self.blockedUntil.IsZero() {
			self.t.Fatalf("the sender takes message %d for held, which the newest answer doesn't name", number)
		}
	}
}

// While the test waits, the sender works on and changes what the test has read. Its lock
// says which came first, for time alone doesn't.
func (self *arrivedModel) handOver() {
	self.t.Helper()
	if 0 < self.sent {
		queue := self.sequence().resendQueue
		queue.stateLock.Lock()
		queue.stateLock.Unlock()
	}
}

// Lets time pass, and waits for what is due then.
func (self *arrivedModel) pass(duration time.Duration) {
	self.t.Helper()
	self.handOver()
	time.Sleep(duration)
	synctest.Wait()
}

// Sends the messages, not more than a few at a time, and carries everything
// until all are acknowledged. Returns how long it took.
func (self *arrivedModel) run(count int) time.Duration {
	self.t.Helper()
	start := time.Now()
	for self.ackedCount < count {
		if 10*time.Minute < time.Since(start) {
			self.t.Fatalf("after %s %d of %d messages are acknowledged and %d delivered", time.Since(start), self.ackedCount, count, self.deliveredCount)
		}
		for range self.burst {
			if self.sent < count && self.sent-self.ackedCount < self.openMax && self.generator.IntN(2) == 0 {
				self.handOver()
				if admitted, err := self.send(self.byteCount); !admitted {
					if err == nil && !self.blockedUntil.IsZero() {
						// the sender takes it once a connection takes messages
						break
					}
					self.t.Fatalf("message %d was refused: %v", self.sent, err)
				}
				self.sent++
			}
		}
		for self.collect(); self.arrive(); self.collect() {
		}
		if self.look != nil {
			self.look()
		}
		if 0 < self.blockedShare && self.blockedUntil.IsZero() && self.generator.Float64() < self.blockedShare {
			self.block(time.Duration(1+self.generator.IntN(300)) * time.Millisecond)
		}
		self.pass(2 * time.Millisecond)
	}
	took := time.Since(start)
	if !self.blockedUntil.IsZero() {
		self.pass(time.Until(self.blockedUntil))
		self.blocked()
	}
	if self.deliveredCount != count || len(self.sequence().sendItems) != 0 {
		self.t.Fatalf("%d of %d messages delivered, and the sender keeps %d", self.deliveredCount, count, len(self.sequence().sendItems))
	}
	return took
}

func newArrivedModel(t *testing.T, seed uint64, configureReceive func(*ReceiveBufferSettings), sendCarrier ...TransportType) *arrivedModel {
	t.Helper()
	self := &arrivedModel{
		windowRoundFixture: newWindowRoundFixture(t, nil, configureReceive, sendCarrier...),
		// a fixed seed, so that a failure names its run
		seed:             seed,
		burst:            1,
		byteCount:        1024,
		generator:        rand.New(rand.NewPCG(seed, 0)),
		arrived:          map[uint64]bool{},
		arrivedAt:        map[uint64]time.Time{},
		messageIdNumbers: map[string]uint64{},
		frameCounts:      map[[2]uint64]uint64{},
	}
	self.everyAnswer = true
	return self
}

func TestSenderTakesOnlyWhatArrivedForHeld(t *testing.T) {
	GetMessagePoolAggregateStats()
	const count = 200
	// grouped, and with an answer for each message
	total := [2]groupedAnswerResult{}
	for seed := range uint64(24) {
		for arm := range total {
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				model := newArrivedModel(t, seed, nil)
				model.older, model.openMax = arm == 1, 64
				model.lostShare, model.doubledShare = []float64{0, 0.02, 0.2}[seed%3], 0.1
				model.lateMax = []time.Duration{0, 20 * time.Millisecond, 200 * time.Millisecond, time.Second}[seed/3%4]
				result := groupedAnswerResult{took: model.run(count), written: model.writes, wrong: model.needless}
				t.Logf("[arrived] seed %d older %t lost %.2f late %s: %+v, %d answers naming all", seed, model.older, model.lostShare, model.lateMax, result, model.groupedCount)
				if !model.older && model.groupedCount == 0 && model.lateMax != 0 {
					t.Errorf("seed %d: no answer named what the receiver held", seed)
				}
				total[arm].took += result.took
				total[arm].written += result.written
				total[arm].wrong += result.wrong
			})
		}
	}
	total[0].require(t, "all seeds", total[1])
}

// The receiver has room for a few messages and gives the later ones up for
// earlier ones, so what an old answer names may be gone.
func TestSenderTakesNothingForHeldThatWasGivenUp(t *testing.T) {
	GetMessagePoolAggregateStats()
	const count = 200
	for seed := range uint64(12) {
		for _, older := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				model := newArrivedModel(t, seed, func(settings *ReceiveBufferSettings) {
					settings.ReceiveQueueMaxByteCount = 12 * 1024
					settings.ReceiveHoldPolicy = ReceiveHoldEvict
					settings.EvictionNotice = true
				})
				model.older, model.givesUp, model.openMax = older, true, 24
				model.lostShare, model.doubledShare = []float64{0.02, 0.1, 0.2}[seed%3], 0.1
				model.lateMax = []time.Duration{20 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, time.Second}[seed/3%4]
				took := model.run(count)
				gone := model.receiver.ReceiveStats().ReceiveQueueEvictionCount
				t.Logf("[given-up] seed %d older %t lost %.2f late %s: %s, %d writes, %d given up", seed, older, model.lostShare, model.lateMax, took, model.writes, gone)
				if gone == 0 {
					t.Logf("premise: seed %d: the receiver gave nothing up", seed)
				}
			})
		}
	}
}

// Two connections take the messages in turn, and one is longer than the other.
// Nothing is lost, but the receiver misses every second message for a while. The
// sender writes no more for nothing than with an answer for each message, also
// where there are more gaps than one answer can name.
func TestTwoConnectionsInTurnCostNoMoreCopies(t *testing.T) {
	GetMessagePoolAggregateStats()
	const count, longer = 1500, 160 * time.Millisecond
	incomplete := false
	result := func(older bool) (result groupedAnswerResult) {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			model := newArrivedModel(t, 0, nil)
			model.older, model.openMax, model.burst = older, 1200, 40
			model.later = func(frame *arrivedModelFrame) time.Duration {
				if frame.pack != nil && frame.pack.SequenceNumber%2 == 0 {
					return longer
				}
				incomplete = incomplete || frame.answer != nil && frame.answer.more
				return 0
			}
			result.took = model.run(count)
			result.written, result.wrong = model.writes, model.needless
		})
		return
	}
	grouped := result(false)
	if !incomplete {
		t.Fatal("premise: each answer names all that arrived")
	}
	grouped.require(t, "two connections in turn", result(true))
}

// Some answers have no room for all, and at times no connection takes the next
// message. The receiver keeps all that it holds, or gives some of it up.
func TestSenderFollowsAnswersThatSayLess(t *testing.T) {
	GetMessagePoolAggregateStats()
	const count = 200
	for seed := range uint64(24) {
		for _, givesUp := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				model := newArrivedModel(t, seed, func(settings *ReceiveBufferSettings) {
					if givesUp {
						settings.ReceiveQueueMaxByteCount = 12 * 1024
						settings.ReceiveHoldPolicy = ReceiveHoldEvict
						settings.EvictionNotice = true
					}
				})
				if model.givesUp, model.openMax = givesUp, 64; givesUp {
					model.openMax = 24
				}
				model.shortShare, model.blockedShare = 0.5, 0.01
				model.lostShare, model.doubledShare = []float64{0, 0.05, 0.2}[seed%3], 0.1
				model.lateMax = []time.Duration{20 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, time.Second}[seed/3%4]
				took := model.run(count)
				t.Logf("[say-less] seed %d gives up %t lost %.2f late %s: %s, %d writes, %d for nothing; %d answers say less, and %d times no connection took a message", seed, givesUp, model.lostShare, model.lateMax, took, model.writes, model.needless, model.shortCount, model.blockedCount)
				if model.shortCount == 0 || model.blockedCount == 0 {
					t.Errorf("premise: seed %d: %d answers say less, and %d times no connection took a message", seed, model.shortCount, model.blockedCount)
				}
			})
		}
	}
}
