// On a slow line all that an exit has under way to a client waits in front of
// the line, and what is sent later, a page or the answer to a name, waits behind
// it. The exit sees that queue only in how long acknowledgements take.
//
// Once they take longer than about a second, an exit holds no more than what
// the client acknowledged in that time. The line keeps work for a second, and
// nothing waits much longer in front of it. While acknowledgements come in time
// the sequence has its whole window, so a fast line is not bounded.
//
//   - One late acknowledgement bounds nothing: what follows a packet that the
//     connection sends again is late too. A queue stands only when none came in
//     time for the whole period.
//   - Only the time in which acknowledgements come counts. They keep coming
//     from a slow line, so a pause says nothing about it.
//   - After a packet that the connection sends again all that waited for it comes
//     at once. The line needed as long for it as for any other data.
//   - While they come in time, the bound only grows. Little traffic then says
//     nothing about the line, and a line that gets faster opens the bound.
//   - Acknowledgements can also take long for another reason: what the client
//     sends is held up, or the data of others wait in front of the line. Less
//     under way then only means less delivered. So a bound is kept only when the
//     time falls with it, and while the line has work all the time. Otherwise
//     that time is the path's own: the bound ends, and is tried again after a
//     while. A change to a longer path shows in the same way. So a report that
//     the network changed measures nothing again: the next acknowledgements have
//     the queue in them, and would hide it.
//   - All this is measured against the fastest messages of the transfer. When it
//     begins while something else already waits in front of the line, that wait
//     looks like the path. Its own queue can then stay long, as without the
//     bound, until it pauses.
//   - A bound that was right can be too low later, with nothing in the
//     acknowledgements that shows it. So no bound stands for long without a
//     trial: more is under way for a round trip, and when more arrives, the bound
//     ends.
//   - The bound ends when the client is silent for long, so a client that is
//     asleep is kept as long as without it.
//   - The bound is on what is written. A connection comes into the sequence also
//     when the downloads have filled that, with as much as its next message can
//     take. Connections take turns there, so a page's answer is next.
//   - A connection that has only little under way goes past the bound: the answers
//     to a page's names, or the begin of a page. After a cut much more than the
//     bound can be under way, and they would wait here until that is acknowledged,
//     and in front of the line again. All of them together are a small part of the
//     bound, and the window behind it holds for them too. How long they take says
//     nothing about the bound, so it is not measured.
//   - Carriers with flow isolation have a control of their own and are not
//     bounded here.
package connect

import (
	"sync"
	"time"
	"unsafe"
)

const windowLineSampleCount = 16

type windowLineSample struct {
	clock time.Duration
	total ByteCount
}

// For how many round trips a result counts, that a time is the path's own or that
// a bound is right, until it is tried again.
const windowLineTrialCount = 20

// The part of a period that is one moment. What a pause held back comes in one,
// and behind the data of others at the line's pace, which takes longer.
const windowLineMomentPart = 32

// the part of a pause within which that comes after it
const windowLinePausePart = 8

// after how many round trips in a row with a gap a bound is too low
const windowLineGapCount = 2

// The part of the bound that connections with little under way may have beyond it.
// One of them may have three eighths of that, enough for the answers to all names of
// a page, which come over one connection.
const windowLineLittlePart = 4

// The first part of that, one of so many, is all that large messages may use. So a
// few of them leave room for small ones. A large one has several packets, and they
// are more than half full: answers to names that share a message are not large. But
// a server can join the answers to full packets, so a page's fit in this part too.
const windowLineLargePart = 3

// a full packet with its frame
const windowLinePacketByteCount = DefaultTunnelMtu + 64

// The connection of a message under way, as a hash, and in the lowest bit whether
// the message went past the bound. The hash is zero when the connection is not
// known, and for what always goes past it, as a bare acknowledgement.
//
// The hash is only a hint. Two connections with the same one count as one, so they
// wait earlier. When packets of several share a message, all of it counts for the
// first. Nothing else may be decided by it.
type windowLineFlow uint16

const windowLineFlowPassed = windowLineFlow(1)

func (self sendSchedulingKey) windowLineFlow() windowLineFlow {
	if !self.valid {
		return 0
	}
	hash := self.hash()
	hash ^= hash >> 32
	return windowLineFlow(max(1, uint16(hash^hash>>16)>>1)) << 1
}

// What the line of a sequence's destination carries, read from its
// acknowledgements. The send loop observes, statistics may read concurrently.
type windowLine struct {
	stateLock sync.Mutex

	// the time in which acknowledgements came, a longer gap in part
	clock      time.Duration
	answeredAt time.Time
	// acknowledged in all, and earlier values of it. The first is zero.
	total      ByteCount
	samples    [windowLineSampleCount]windowLineSample
	sampleHead int

	// the shortest time from a write to its acknowledgement on this path
	shortest time.Duration
	// what it takes without a queue of this sequence, where a cut showed that
	// this is longer, when it did, and what was under way then. Zero otherwise.
	ownTime         time.Duration
	ownTimeAt       time.Time
	ownTimeUnderWay ByteCount
	// what the cut before that one showed
	earlierOwnTime         time.Duration
	earlierOwnTimeUnderWay ByteCount
	// on the clock, when an acknowledgement last came in time
	inTimeAt time.Duration
	// the round trip that is measured now: its start, what was acknowledged in
	// all by then, the shortest and the longest time in it, and the longest time
	// in which the line had no work
	roundAt       time.Time
	roundTotal    ByteCount
	roundShortest time.Duration
	roundLongest  time.Duration
	roundGap      time.Duration
	// the shortest time in the one before, and how many in a row had a gap
	lastShortest time.Duration
	gapCount     int
	// the last pause, until it shows whether it held back what comes after it
	pause windowLinePause

	bounded bool
	limit   ByteCount
	// the last change of the limit, until messages show what it changed, and
	// when they last did
	change   windowLineChange
	judgedAt time.Time
}

// A pause in the acknowledgements. After a packet that the connection sends
// again what the pause held back comes at once, soon after its end, so the line
// worked all the time.
type windowLinePause struct {
	length  time.Duration
	endedAt time.Time
	// at its start: the clock, what was acknowledged in all, and the time that
	// the line needed for a byte
	clock   time.Duration
	total   ByteCount
	perByte float64
	// the last moments: when they began, and what was acknowledged in all then
	momentAt    time.Time
	momentTotal ByteCount
	// a good part of what the line carries in its length came in one moment
	heldBack bool
}

// A cut, or a trial with more.
type windowLineChange struct {
	pending bool
	more    bool
	// what was under way before, and what is from now on
	from ByteCount
	to   ByteCount
	// how long a message took with the former: before a cut the last one, which
	// also shows what the line did meanwhile
	before time.Duration
	// when as much as the latter was under way. What is written from then on is
	// judged: the shortest time, and on the clock when the first came.
	reachedAt  time.Time
	after      time.Duration
	answeredAt time.Duration
}

// An acknowledgement of byteCount that came at a time and left underWay
// unacknowledged. took is the time since the last write that it answers, zero
// when each of them was repeated: then the time is unknown.
type windowLineAck struct {
	byteCount ByteCount
	underWay  ByteCount
	took      time.Duration
	at        time.Time
}

// A line is bounded to no less than least, and not at all when it carries open
// in the period.
func (self *windowLine) observe(ack windowLineAck, lineTime time.Duration, least ByteCount, open ByteCount) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.advance(ack, lineTime)
	if 0 < ack.took {
		if self.shortest == 0 || ack.took < self.shortest {
			self.shortest = ack.took
		}
		self.roundLongest = max(self.roundLongest, ack.took)
		if self.roundShortest == 0 || ack.took < self.roundShortest {
			self.roundShortest = ack.took
		}
		if !ack.at.Add(-ack.took).Before(self.roundAt) {
			self.endRound(ack)
		}
	}
	if windowLineTrialCount*self.ownTime < ack.at.Sub(self.ownTimeAt) {
		self.ownTime, self.earlierOwnTime = 0, 0
	}
	period := max(self.shortest, self.ownTime) + lineTime
	// two samples more than the period needs, for its edge
	if period/(windowLineSampleCount-2) <= self.clock-self.samples[self.sampleHead].clock {
		self.sampleHead = (self.sampleHead + 1) % windowLineSampleCount
		self.samples[self.sampleHead] = windowLineSample{clock: self.clock, total: self.total}
	}
	if ack.took <= 0 {
		return
	}
	if ack.took <= period {
		self.inTimeAt = self.clock
	}
	acknowledged, _ := self.acknowledgedWithin(period)
	late := period <= self.clock-self.inTimeAt
	limit, before := max(acknowledged, least), ack.underWay+ack.byteCount
	// a smaller cut would be too small to judge
	cuts := late && 4*limit <= 3*before && limit < open
	if self.change.pending {
		// What was written before the change took effect shows the line: when less
		// of it is acknowledged, the line got slower.
		if cuts && !self.change.judges(ack) && 4*limit <= 3*min(self.change.from, self.change.to) {
			self.cutTo(limit, before, ack.took)
			return
		}
		if !self.judge(ack, lineTime) {
			return
		}
	}
	if !late {
		if self.bounded {
			self.limit = max(self.limit, acknowledged)
			self.bounded = self.limit < open
		}
		return
	}
	if cuts {
		self.cutTo(limit, before, ack.took)
		return
	}
	if !self.bounded {
		return
	}
	switch {
	case windowLineGapCount <= self.gapCount:
		// With a bound that is too low the line has nothing to do for a part of
		// each round trip.
		self.endBound(ack.took, ack.at, before)
	case windowLineTrialCount*self.lastShortest < ack.at.Sub(self.judgedAt):
		self.tryMore(open)
	}
}

// Counts an acknowledgement, and the time since the last.
func (self *windowLine) advance(ack windowLineAck, lineTime time.Duration) {
	moment, pause := lineTime/windowLineMomentPart, &self.pause
	if !self.answeredAt.IsZero() {
		gap := max(0, ack.at.Sub(self.answeredAt))
		if 0 < pause.length && max(moment, pause.length/windowLinePausePart) < ack.at.Sub(pause.endedAt) {
			if !pause.heldBack {
				// the line had no work
				self.roundGap = max(self.roundGap, pause.length)
			}
			*pause = windowLinePause{}
		}
		if max(moment, pause.length) < gap {
			acknowledged, took := self.acknowledgedWithin(lineTime)
			*pause = windowLinePause{length: gap, endedAt: ack.at, clock: self.clock, total: self.total,
				perByte: float64(took) / float64(max(1, acknowledged))}
		}
		self.clock += min(gap, lineTime/4)
	}
	if 0 < pause.length && moment < ack.at.Sub(pause.momentAt) {
		pause.momentAt, pause.momentTotal = ack.at, self.total
	}
	self.answeredAt = ack.at
	self.total += ack.byteCount
	if pause.length == 0 {
		return
	}
	if float64(pause.length) < 4*pause.perByte*float64(self.total-pause.momentTotal) {
		pause.heldBack = true
	}
	if pause.heldBack {
		// the line worked as long for it as before
		worked := time.Duration(pause.perByte * float64(self.total-pause.total))
		self.clock = max(self.clock, pause.clock+min(worked, pause.length+ack.at.Sub(pause.endedAt)))
	}
}

// Less than underWay is written from now on, until messages show what it changed.
func (self *windowLine) cutTo(limit ByteCount, underWay ByteCount, took time.Duration) {
	self.bounded, self.limit = true, limit
	if self.change.pending && !self.change.more {
		underWay = self.change.from
	}
	self.change = windowLineChange{pending: true, from: underWay, to: limit, before: took}
}

// More than the limit is written from now on, until messages show whether more
// arrives.
func (self *windowLine) tryMore(open ByteCount) {
	from := self.limit
	self.limit = min(from+from/2, open)
	self.change = windowLineChange{pending: true, more: true, from: from, to: self.limit, before: self.lastShortest}
}

// The first message that was written in the round trip is acknowledged.
func (self *windowLine) endRound(ack windowLineAck) {
	// a line that has work all the time has no gap
	self.gapCount += 1
	if self.roundGap < ack.took/8 {
		self.gapCount = 0
	}
	// What was under way when it was written has been acknowledged since. When
	// the time grew with that after the bound ended, it was this sequence's queue
	// after all, of a line that got slower during the cut. What an earlier cut
	// showed still holds then.
	underWay := self.total - self.roundTotal
	if 5*self.ownTimeUnderWay < 4*underWay &&
		9*float64(underWay)*float64(self.ownTime) < 10*float64(self.ownTimeUnderWay)*float64(ack.took) {
		self.ownTime, self.ownTimeUnderWay = self.earlierOwnTime, self.earlierOwnTimeUnderWay
		self.earlierOwnTime = 0
	}
	self.lastShortest, self.roundShortest = self.roundShortest, 0
	self.ownTime, self.roundLongest = min(self.ownTime, self.roundLongest), 0
	self.roundAt, self.roundTotal, self.roundGap = ack.at, self.total, 0
}

// Whether as much as the change allows was under way when the message was written.
func (self *windowLineChange) judges(ack windowLineAck) bool {
	return !self.reachedAt.IsZero() && !ack.at.Add(-ack.took).Before(self.reachedAt)
}

// Whether the sequence is measured on after the change. False while the change
// has to wait for messages, after a trial, and when the bound ended.
func (self *windowLine) judge(ack windowLineAck, lineTime time.Duration) bool {
	change := &self.change
	if !change.more && !change.judges(ack) {
		// the last message that was written before the cut
		change.before = ack.took
	}
	if change.reachedAt.IsZero() {
		// One message more or less. A trial waits here as long as the sequence has
		// too little to send for it, and the bound costs nothing then.
		if change.more && change.to-change.to/8 <= ack.underWay+ack.byteCount || !change.more && ack.underWay <= change.to+change.to/8 {
			change.reachedAt = ack.at
		}
		return false
	}
	if !change.judges(ack) {
		return false
	}
	if change.after == 0 {
		change.after, change.answeredAt = ack.took, self.clock
	}
	change.after = min(change.after, ack.took)
	// The queue is this sequence's when the time follows what is under way. Then
	// all beyond the shortest time is that queue.
	queued := float64(change.before - self.shortest)
	expected := self.shortest + time.Duration(queued*float64(change.to)/float64(change.from))
	follows, bar := false, expected-(expected-change.before)/4
	if change.more {
		follows = bar <= change.after
	} else {
		follows = change.after <= bar
	}
	isCut := !change.more
	if !(isCut && follows) && self.clock-change.answeredAt < lineTime/4 {
		// a shorter time may still come
		return false
	}
	if !follows {
		self.endBound(change.after, ack.at, change.to)
		return false
	}
	if !isCut {
		self.limit = change.from
	}
	self.change, self.judgedAt = windowLineChange{}, ack.at
	return isCut
}

// The acknowledgements take as long with less under way, or with more.
func (self *windowLine) endBound(ownTime time.Duration, at time.Time, underWay ByteCount) {
	self.earlierOwnTime, self.earlierOwnTimeUnderWay = self.ownTime, self.ownTimeUnderWay
	self.ownTime, self.ownTimeAt, self.ownTimeUnderWay = ownTime, at, underWay
	self.inTimeAt, self.gapCount = self.clock, 0
	self.bounded = false
	self.change = windowLineChange{}
}

// What was acknowledged within span of the clock, and in how much of it, to the
// next sample.
func (self *windowLine) acknowledgedWithin(span time.Duration) (ByteCount, time.Duration) {
	sample := windowLineSample{}
	for offset := range windowLineSampleCount {
		sample = self.samples[(self.sampleHead-offset+windowLineSampleCount)%windowLineSampleCount]
		if sample.clock <= self.clock-span {
			break
		}
	}
	return self.total - sample.total, self.clock - sample.clock
}

// What the sequence may hold, and whether the line bounds it.
func (self *windowLine) bound(now time.Time, silence time.Duration) (ByteCount, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.limit, self.bounded && now.Sub(self.answeredAt) < silence
}

func windowLineByteCount() ByteCount {
	return HeapObjectByteCount(int(unsafe.Sizeof(windowLine{})))
}

// This client is an exit: it bounds what it holds for each of its clients by
// what their lines carry.
func (self *Client) boundWindowsByLine() {
	self.windowsBoundByLine.Store(true)
}

// The run goroutine's, for each acknowledgement. The times are of the client's
// feedback clock; latestSentAtNanos is of the last write that it answers and
// that was not repeated and did not go past the bound, zero for none.
func (self *SendSequence) observeWindowLine(byteCount ByteCount, latestSentAtNanos int64, at time.Time) {
	lineTime := self.sendBufferSettings.windowLineTime
	if lineTime <= 0 || byteCount <= 0 || !self.client.windowsBoundByLine.Load() {
		return
	}
	line := self.windowLine.Load()
	if line == nil {
		line = &windowLine{}
		self.windowLine.Store(line)
		self.resendQueue.budget.Count(windowLineByteCount())
	}
	took := time.Duration(0)
	if 0 < latestSentAtNanos {
		took = at.Sub(time.Unix(0, latestSentAtNanos))
	}
	_, underWay := self.resendQueue.QueueSize()
	line.observe(windowLineAck{byteCount: byteCount, underWay: underWay, took: took, at: at}, lineTime,
		self.sendBufferSettings.ResendQueueMinByteCount, self.sendBufferSettings.ResendQueueMaxByteCount)
}

// Whether the message, for which the bound has no room, goes past it: its connection
// has only little under way, also with it. The run goroutine's. A message that has to
// wait keeps the one under way that it waits for, and looks again only when that is
// acknowledged, not each time the loop comes by.
func (self *SendSequence) passesWindowLine(sendPack *SendPack, limit ByteCount) bool {
	flow := sendPack.schedulingKey.windowLineFlow()
	if flow == 0 || len(self.sendItems) != 0 && sendPack.lineWaitsFor != 0 && int32(uint32(self.sendItems[0].sequenceNumber)-sendPack.lineWaitsFor) <= 0 {
		return false
	}
	if sendPack.logicalGroup && self.contractMultiRouteWriter != nil {
		// as in retainedSendPackFits, or the message can become larger than it counts here
		self.pinLogicalGroupChunkLimits(sendPack, self.transferFlightPolicy())
	}
	byteCount := sendPack.nextSerializedMessageByteCount()
	// what is left for the message, of what all may have and of what one may
	all := limit/windowLineLittlePart - byteCount
	one := limit*3/8/windowLineLittlePart - byteCount
	if windowLinePacketByteCount < byteCount && windowLinePacketByteCount/2*ByteCount(sendPack.nextSerializedMessageFrameCount()) < byteCount {
		all = limit/windowLineLittlePart/windowLineLargePart - byteCount
	}
	if all < 0 || one < 0 {
		return false
	}
	count := func(item *sendItem, sign ByteCount) {
		if item.selectiveAcked {
			// it has arrived
			return
		}
		if item.lineFlow&windowLineFlowPassed != 0 && item.lineFlow != windowLineFlowPassed {
			all += sign * item.messageByteCount
		}
		if item.lineFlow&^windowLineFlowPassed == flow {
			one += sign * item.messageByteCount
		}
	}
	for _, item := range self.sendItems {
		count(item, -1)
	}
	if 0 <= all && 0 <= one {
		return true
	}
	for _, item := range self.sendItems {
		// they are acknowledged in this order
		if count(item, 1); 0 <= all && 0 <= one {
			sendPack.lineWaitsFor = uint32(item.sequenceNumber)
			break
		}
	}
	return false
}

// The run goroutine's, at the end of the sequence.
func (self *SendSequence) closeWindowLine() {
	if self.windowLine.Swap(nil) != nil {
		self.resendQueue.budget.Uncount(windowLineByteCount())
	}
}

func (self *SendSequence) boundWindowByLine(estimate SendWindowEstimate, now time.Time) SendWindowEstimate {
	line := self.windowLine.Load()
	if line == nil || self.flowIsolation.Load() {
		return estimate
	}
	limit, bounded := line.bound(now, self.sendBufferSettings.windowLineSilence)
	if bounded && limit < estimate.Window {
		estimate.windowBeforeLine = estimate.Window
		estimate.Window = limit
		estimate.Reason = "line bound"
	}
	return estimate
}
