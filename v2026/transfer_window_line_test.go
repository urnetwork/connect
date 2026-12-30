package connect

// A page beside large downloads keeps its names on a slow line, and what the
// exit does for it leaves fast lines and silent clients as they are.

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// how long an app waits for the answer to a name before it asks again
const slowLineNameTimeout = 4 * time.Second

// Four downloads run and a page opens beside them. Its answers wait behind
// everything that the exit has under way, so that must never be more than what
// the line carries while an app waits for a name.
func TestAPageBesideDownloadsKeepsItsNamesOnASlowLine(t *testing.T) {
	testAPageBesideDownloadsKeepsItsNames(t, 0)
}

// The same while the phone's signal comes and goes. It is still the same slow
// line, and what waits in front of it stays bounded.
func TestAPageKeepsItsNamesWhileTheSignalChanges(t *testing.T) {
	testAPageBesideDownloadsKeepsItsNames(t, 6*time.Second)
}

func testAPageBesideDownloadsKeepsItsNames(t *testing.T, signalChangeEvery time.Duration) {
	longest := time.Duration(0)
	cell := slowLineCell{
		signalChangeEvery: signalChangeEvery,
		bitRate:           3e6, roundTrip: 100 * time.Millisecond, routerQueue: 500 * time.Millisecond,
		downloadCount: 4, downloadByteCount: 3 * 1024 * 1024, pageAt: 15 * time.Second, pageNameCount: 48,
		exitMemory: 128 * 1024 * 1024, phoneMemory: 32 * 1024 * 1024, limit: 120 * time.Second,
	}
	// the first of the downloads' data finds the line unknown
	cell.trace = func(at time.Duration, reading slowLineReading) {
		if cell.pageAt <= at {
			longest = max(longest, time.Duration(float64(8*reading.unacknowledged)/cell.bitRate*float64(time.Second)))
		}
	}
	result := runSlowLine(t, cell)
	if slowLineNameTimeout/2 < longest {
		t.Errorf("the exit had %.2f s of the line under way beside the page", longest.Seconds())
	}
	if result.firstByte < 0 {
		t.Error("the page got no answer")
	}
	for i, took := range result.names {
		if took < 0 || slowLineNameTimeout < took {
			t.Errorf("name %d was answered after %.2f s", i, took.Seconds())
		}
	}
	for i, took := range result.downloads {
		if took <= 0 {
			t.Errorf("download %d did not end", i)
		}
	}
}

// A line that carries the whole window in time is never bounded, also when its
// round trip is long.
func TestAFastLineIsNotBounded(t *testing.T) {
	for _, roundTrip := range []time.Duration{100 * time.Millisecond, 300 * time.Millisecond} {
		runSlowLine(t, slowLineCell{
			bitRate: 50e6, roundTrip: roundTrip, routerQueue: 100 * time.Millisecond,
			downloadCount: 4, downloadByteCount: 5 * 1024 * 1024, appWindow: 8 * 1024 * 1024,
			exitMemory: 128 * 1024 * 1024, phoneMemory: 32 * 1024 * 1024, limit: 120 * time.Second,
			trace: func(at time.Duration, reading slowLineReading) {
				if reading.lineBound {
					t.Errorf("round trip %s: bounded at %.2f s", roundTrip, at.Seconds())
				}
			},
		})
	}
}

// While the line bounds what is written, a sender still comes into the
// sequence, where its connection has its turn. It doesn't wait until the
// downloads' data that stands there is written.
func TestABoundedLineLetsSendersIn(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const downloadCount, groupCount, packetCount = 3, 12, 16
		const page = 42000
		f := newConnectionTurnsFixture(t, func(s *SendBufferSettings) {
			s.ResendQueueMinByteCount = kib(64)
		})
		f.sender.boundWindowsByLine()
		sequence := f.sequence()
		sequence.windowLine.Store(&windowLine{bounded: true, limit: kib(64), answeredAt: time.Now()})
		sequence.resendQueue.budget.Count(windowLineByteCount())
		// the downloads fill what may be written, and several times as much waits
		// in the sequence
		f.loop.stop(t, func() bool { return true }, func() {
			f.offerGroup(41000, packetCount)
		}, func() {
			for index := 1; index < groupCount*downloadCount; index += 1 {
				f.offerGroup(41000+index%downloadCount, packetCount)
			}
		})
		window := sequence.sendWindowEstimate(time.Now()).Window
		if _, held := sequence.resendQueue.QueueSize(); window != kib(64) || held < window || sequence.packAdmission.count < groupCount*downloadCount/2 {
			t.Fatalf("premise: %d of %d bytes are under way, %d groups wait", held, window, sequence.packAdmission.count)
		}

		entered := make(chan struct{})
		go func() {
			defer close(entered)
			f.offerGroup(page, 1)
		}()
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Error("the page's answer waits until the downloads' data is written")
		}
		// while lost messages are repaired nobody comes in, as without the bound
		f.loop.stop(t, func() bool { return true }, func() {
			f.offerGroup(page, 1)
		}, func() {
			sequence.fifoRepair.admission = fifoRepairAdmission{set: true, through: sequence.nextSequenceNumber - 1}
		})
		if !sequence.fifoRepair.admission.set {
			t.Fatal("premise: the repair is over")
		}
		if !sequence.resendCapacityUnavailable.Load() {
			t.Error("a sender comes in while lost messages are repaired")
		}
		f.receiveAll()
		<-entered
		f.receiveAll()
	})
}

// The rest of a download does not collect in the sequence while the line bounds
// what is written: of each connection only what its next message can take comes
// in. When the bound ends, the download goes on as without it.
func TestABoundedLineLeavesTheRestOfADownloadOutside(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const download, groupCount, packetCount = 41000, 40, 16
		const page = 42000
		f := newConnectionTurnsFixture(t, func(s *SendBufferSettings) {
			s.ResendQueueMinByteCount = kib(64)
		})
		f.sender.boundWindowsByLine()
		sequence := f.sequence()
		sequence.windowLine.Store(&windowLine{bounded: true, limit: kib(64), answeredAt: time.Now()})
		sequence.resendQueue.budget.Count(windowLineByteCount())
		flowPackCount, _ := sequence.readyDrainChunkLimits(sequence.transferFlightPolicy())
		// the send loop has seen the bound
		f.offerGroup(download, 1)
		received := f.receiveAll()

		// a connection has one sender, which offers what follows only when this
		// has come in
		var entered atomic.Int64
		go func() {
			for range groupCount {
				f.offerGroup(download, packetCount)
				entered.Add(1)
			}
		}()
		synctest.Wait()
		inside := sequence.packAdmission.count
		if inside == 0 {
			t.Fatal("premise: nothing waits in the sequence")
		}
		if flowPackCount < inside {
			t.Errorf("%d groups of a download wait in the sequence, want at most %d", inside, flowPackCount)
		}
		pageEntered := make(chan struct{})
		go func() {
			defer close(pageEntered)
			f.offerGroup(page, 1)
		}()
		synctest.Wait()
		select {
		case <-pageEntered:
		default:
			t.Error("the page's answer waits behind the download")
		}

		sequence.closeWindowLine()
		received = append(received, f.receive())
		f.acknowledge()
		synctest.Wait()
		if entered.Load() != groupCount {
			t.Errorf("%d of %d groups came in after the bound ended", entered.Load(), groupCount)
		}
		received = append(received, f.receiveAll()...)
		next := uint32(0)
		for _, runs := range received {
			for _, run := range runs {
				if run.port != download {
					continue
				}
				if run.sequence != next {
					t.Fatalf("a packet of the download starts at %d, want %d", run.sequence, next)
				}
				next += uint32(1000 * run.count)
			}
		}
		if next != f.next[download] {
			t.Errorf("%d of %d bytes of the download arrived", next, f.next[download])
		}
	})
}

// A fixture whose downloads have the bound under way, more than it allows from then
// on, and wait with more. Nothing is left on the wire.
func newUsedUpLineFixture(t *testing.T, configure ...func(*SendBufferSettings)) *connectionTurnsFixture {
	t.Helper()
	const downloadCount, groupCount, packetCount = 3, 18, 16
	const bound, begins = 256 * 1024, 288 * 1024
	f := newConnectionTurnsFixture(t, func(s *SendBufferSettings) {
		s.ResendQueueMinByteCount = bound
		for _, change := range configure {
			change(s)
		}
	})
	f.sender.boundWindowsByLine()
	sequence := f.sequence()
	line := &windowLine{bounded: true, limit: begins, answeredAt: time.Now()}
	sequence.windowLine.Store(line)
	sequence.resendQueue.budget.Count(windowLineByteCount())
	f.loop.stop(t, func() bool { return true }, func() {
		f.offerGroup(41000, packetCount)
	}, func() {
		for index := 1; index < groupCount*downloadCount; index += 1 {
			f.offerGroup(41000+index%downloadCount, packetCount)
		}
	})
	line.stateLock.Lock()
	line.limit = bound
	line.stateLock.Unlock()
	window := sequence.sendWindowEstimate(time.Now()).Window
	if _, held := sequence.resendQueue.QueueSize(); window != bound || held < begins || sequence.packAdmission.count < downloadCount {
		t.Fatalf("premise: %d bytes are under way with a bound of %d, %d groups wait", held, window, sequence.packAdmission.count)
	}
	// the receiver has them, and its acknowledgements are lost
	for len(f.senderOut) != 0 {
		f.receive()
	}
	synctest.Wait()
	for len(f.receiverOut) != 0 {
		f.drop(f.take(f.receiverOut))
	}
	return f
}

// What is under way beyond the bound, once the sender rests.
func (self *connectionTurnsFixture) passedByteCount() (byteCount ByteCount) {
	for _, item := range self.sequence().sendItems {
		if item.lineFlow&windowLineFlowPassed != 0 {
			byteCount += item.messageByteCount
		}
	}
	return byteCount
}

// Takes everything off the wire. That are packets of the connection from sequence
// on, in order and nothing else. Returns how many.
func (self *connectionTurnsFixture) receivePackets(port int, sequence uint32, payloadByteCount int) (count int) {
	self.t.Helper()
	for len(self.senderOut) != 0 {
		runs := self.receive()
		if next := sequence + uint32(count*payloadByteCount); len(runs) != 1 || runs[0].port != port || runs[0].sequence != next {
			self.t.Fatalf("a message past the bound has %+v, want packets of port %d from %d on", runs, port, next)
		}
		count += runs[0].count
	}
	return count
}

// Root cause: after a cut more than the bound is under way, for many seconds on a
// slow line. A page asks for all its names over one connection, and the small
// answers were written only when that had been acknowledged. They go out at once
// now, in their order, also after many bare acknowledgements on the connection, when
// many of them come together, and when the server joined them to full packets. The
// downloads wait for their turn, and nothing goes along with an answer.
func TestAPagesNamesGoPastTheLinesBound(t *testing.T) {
	t.Run("one by one", func(t *testing.T) { testAPagesNamesGoPastTheLinesBound(t, 48, 400, 0) })
	t.Run("the last of them together", func(t *testing.T) { testAPagesNamesGoPastTheLinesBound(t, 48, 400, 27) })
	t.Run("all together", func(t *testing.T) { testAPagesNamesGoPastTheLinesBound(t, 48, 400, 48) })
	t.Run("joined to full packets", func(t *testing.T) { testAPagesNamesGoPastTheLinesBound(t, 16, 1200, 16) })
}

func testAPagesNamesGoPastTheLinesBound(t *testing.T, packetCount int, payloadByteCount int, togetherCount int) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const names, acknowledgementCount = 42000, 100
		f := newUsedUpLineFixture(t)
		for range acknowledgementCount {
			f.offerPacketWithFlags(names, tcpFlagAck, 0, NoBudget())
		}
		synctest.Wait()
		for len(f.senderOut) != 0 {
			f.receive()
		}
		sequence := f.next[names]
		for range packetCount - togetherCount {
			f.offerPacket(names, payloadByteCount)
		}
		if togetherCount != 0 {
			f.offerGroupOf(names, togetherCount, payloadByteCount)
		}
		synctest.Wait()
		if written := f.receivePackets(names, sequence, payloadByteCount); written != packetCount {
			t.Errorf("%d packets with answers were written past the bound, want %d", written, packetCount)
		}
		f.receiveAll()
	})
}

// A connection's message that is too large to go past the bound holds back the small
// one behind it. When the bound has room again, they come in their order.
func TestMessagesKeepTheirOrderAtTheLinesBound(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const page, smallCount, largePacketCount, payloadByteCount = 42000, 48, 8, 400
		f := newUsedUpLineFixture(t)
		for range smallCount {
			f.offerPacket(page, payloadByteCount)
		}
		synctest.Wait()
		before, sequence := len(f.senderOut), f.next[page]
		f.offerGroup(page, largePacketCount)
		f.offerPacket(page, payloadByteCount)
		synctest.Wait()
		if written := len(f.senderOut) - before; written != 0 {
			t.Errorf("%d messages were written behind one that has to wait, want none", written)
		}
		arrived, want := []uint32{}, []uint32{}
		for _, runs := range f.receiveAll() {
			for _, run := range runs {
				for index := range run.count {
					if at := run.sequence + uint32(1000*index); run.port == page && sequence <= at {
						arrived = append(arrived, at)
					}
				}
			}
		}
		for index := range largePacketCount + 1 {
			want = append(want, sequence+uint32(1000*index))
		}
		if !slices.Equal(arrived, want) {
			t.Errorf("the page's last packets arrived as %d, want %d", arrived, want)
		}
	})
}

// A message that may go past the bound needs memory too. While others have it, the
// message waits, and the send loop rests. It goes out when there is room again.
func TestAMessagePastTheLinesBoundWaitsForMemory(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const page, packetCount, payloadByteCount = 42000, 2, 1200
		budget := NewTransferMemoryBudget(8 * 1024 * 1024)
		f := newUsedUpLineFixture(t, func(s *SendBufferSettings) {
			s.ResendQueueBudget, s.ResendQueueRetainedByteAccounting = budget, true
		})
		sequence := f.sequence()
		others, turns := ByteCount(0), 0
		f.loop.stop(t, func() bool { return true }, func() {
			f.offerGroupOf(page, packetCount, payloadByteCount)
		}, func() {
			// room for the smallest message, and not for this one
			needs := func(byteCount ByteCount, frameCount int) ByteCount {
				return (&sendItem{}).retainedMemoryByteCount(sequence.retainedSendFrameByteCount(byteCount, frameCount),
					frameCount, sequence.sendBufferSettings.ProtocolVersion < 2)
			}
			room := needs(packetCount*payloadByteCount, packetCount) - 1
			if room < needs(0, 0) {
				t.Fatal("premise: this message needs no more memory than the smallest")
			}
			others = budget.Available() - room
			if !budget.TryReserve(others) {
				t.Fatal("premise: the memory was not filled")
			}
			// Without a rest the loop never gives the time a chance to go on.
			when := func() bool {
				if turns += 1; turns == 1000 {
					budget.Release(others)
					others = 0
				}
				return false
			}
			f.loop.when.Store(&when)
		})
		f.loop.when.Store(nil)
		if 1000 <= turns {
			t.Error("the send loop doesn't rest while a message past the bound waits for memory")
		} else if written := len(f.senderOut); written != 0 {
			t.Errorf("%d messages were written without memory for them", written)
		}
		time.Sleep(100 * time.Millisecond)
		budget.Release(others)
		synctest.Wait()
		if written := f.receivePackets(page, f.next[page]-packetCount*payloadByteCount, payloadByteCount); written != packetCount {
			t.Errorf("%d packets went past the bound when there was memory again, want %d", written, packetCount)
		}
		f.receiveAll()
	})
}

// A download that is made of small messages goes past the bound only until it has
// a little under way, and leaves room for the small messages of others. All of it
// arrives in order.
func TestADownloadOfSmallMessagesWaitsAtTheLinesBound(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const download, name, messageCount, payloadByteCount = 42000, 42001, 300, 400
		f := newUsedUpLineFixture(t)
		offered := make(chan struct{})
		go func() {
			defer close(offered)
			for range messageCount {
				f.offerPacket(download, payloadByteCount)
			}
		}()
		synctest.Wait()
		if passed, most := f.passedByteCount(), ByteCount(kib(256)/windowLineLittlePart/2); passed == 0 || most <= passed {
			t.Errorf("the download has %d bytes under way beyond the bound, want some and less than %d", passed, most)
		}
		before := len(f.senderOut)
		f.offerPacket(name, payloadByteCount)
		synctest.Wait()
		if written := len(f.senderOut) - before; written != 1 {
			t.Errorf("%d messages were written when a name was answered beside the download, want one", written)
		}
		next, end := uint32(0), uint32(messageCount*payloadByteCount)
		for next < end {
			messages := f.receiveAll()
			if len(messages) == 0 {
				t.Fatalf("%d of %d bytes of the download arrived", next, end)
			}
			for _, runs := range messages {
				for _, run := range runs {
					if run.port != download {
						continue
					}
					if run.sequence != next {
						t.Fatalf("a packet of the download starts at %d, want %d", run.sequence, next)
					}
					next += uint32(run.count * payloadByteCount)
				}
			}
		}
		<-offered
		f.receiveAll()
	})
}

// Many connections that begin at once with large messages don't undo the bound, and
// they leave room for a page's names, also when those come together.
func TestConnectionsThatBeginLeaveRoomAtTheLinesBound(t *testing.T) {
	t.Run("names one by one", func(t *testing.T) { testConnectionsThatBeginLeaveRoomAtTheLinesBound(t, false) })
	t.Run("names together", func(t *testing.T) { testConnectionsThatBeginLeaveRoomAtTheLinesBound(t, true) })
}

func testConnectionsThatBeginLeaveRoomAtTheLinesBound(t *testing.T, together bool) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const connectionCount, packetCount = 40, 8
		const names, nameCount, answerByteCount = 42000, 48, 400
		f := newUsedUpLineFixture(t)
		for index := range connectionCount {
			f.offerGroup(43000+index, packetCount)
		}
		synctest.Wait()
		if f.passedByteCount() == 0 {
			t.Error("no connection began while the bound was used up")
		}
		for len(f.senderOut) != 0 {
			f.receive()
		}
		sequence := f.next[names]
		if together {
			f.offerGroupOf(names, nameCount, answerByteCount)
		} else {
			for range nameCount {
				f.offerPacket(names, answerByteCount)
			}
		}
		synctest.Wait()
		if passed, most := f.passedByteCount(), ByteCount(kib(256)/windowLineLittlePart); most < passed {
			t.Errorf("%d bytes are under way beyond the bound, want at most %d", passed, most)
		}
		if written := f.receivePackets(names, sequence, answerByteCount); written != nameCount {
			t.Errorf("%d answers were written beside connections that begin, want %d", written, nameCount)
		}
		f.receiveAll()
	})
}

// Root cause: a cut is judged by the first message that is written after it. One
// that went past the bound had more in front of it than the bound allows, took
// longer for that, and the bound ended as if it changed nothing.
func TestWhatGoesPastTheLinesBoundIsNotMeasured(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		// too soon for anything to be written again
		const later, took = 100 * time.Millisecond, 200 * time.Millisecond
		f := newUsedUpLineFixture(t)
		line, before := f.sequence().windowLine.Load(), len(f.senderOut)
		time.Sleep(later)
		f.offerGroup(42000, 1)
		synctest.Wait()
		if written := len(f.senderOut) - before; written != 1 {
			t.Fatalf("premise: %d messages went past the bound, want one", written)
		}
		time.Sleep(took - later)
		for range before + 1 {
			f.receive()
		}
		f.acknowledge()
		line.stateLock.Lock()
		shortest := line.shortest
		line.stateLock.Unlock()
		if shortest != took {
			t.Errorf("a message took %s, want the %s of the downloads' last", shortest, took)
		}
		f.receiveAll()
	})
}

// A message that waits at the bound looks once for the message under way that has
// to be acknowledged first, and again only when it is.
func TestAMessageAtTheLinesBoundWaitsForOneUnderWay(t *testing.T) {
	const connectionCount, messageCount = 10, 1000
	f := newUsedUpBound(messageCount, func(number int) int { return number%connectionCount + 1 })
	waits, other := f.pack(1), f.pack(2000)
	if f.sequence.passesWindowLine(waits, f.limit) {
		t.Fatal("a message goes past the bound while its connection has much under way")
	}
	if !f.sequence.passesWindowLine(other, f.limit) {
		t.Error("a message of a connection with nothing under way waits")
	}
	// what has arrived, behind a lost message, is not under way
	for _, item := range f.sequence.sendItems[1:] {
		item.selectiveAcked = true
	}
	if !f.sequence.passesWindowLine(f.pack(1), f.limit) {
		t.Error("a message waits for others of its connection that have arrived")
	}
	// nothing counts for its connection any more, which the message doesn't notice
	for _, item := range f.sequence.sendItems {
		item.lineFlow = 0
	}
	waitsFor := uint64(waits.lineWaitsFor)
	if waitsFor <= messageCount-3*connectionCount || messageCount < waitsFor {
		t.Fatalf("the message waits for %d of %d, want one of its connection's last", waitsFor, messageCount)
	}
	for len(f.sequence.sendItems) != 0 {
		oldest := f.sequence.sendItems[0].sequenceNumber
		if passes := f.sequence.passesWindowLine(waits, f.limit); passes != (waitsFor < oldest) {
			t.Fatalf("the message waits for %d, and passes when %d is the oldest under way: %t", waitsFor, oldest, passes)
		}
		f.sequence.sendItems = f.sequence.sendItems[1:]
	}
	large := f.pack(2001)
	large.Frame.MessageBytes = make([]byte, f.limit/windowLineLittlePart)
	if f.sequence.passesWindowLine(large, f.limit) {
		t.Error("a message as large as all that may go past the bound does")
	}
}

// What a wake of the send loop adds while the bound is used up: 1,000 messages are
// under way, and each of 32 connections waits behind its last ones.
func BenchmarkMessagesAtTheLinesBound(b *testing.B) {
	const count = 1000
	f := newUsedUpBound(count, func(number int) int { return number%32 + 1 })
	scheduler := newSendPackScheduler()
	for index := range 32 {
		scheduler.Push(f.pack(index + 1))
	}
	held := func(*SendPack) bool { return false }
	without := func(b *testing.B) {
		if scheduler.TakeInTurn(held, func(*SendPack) bool { return false }) != nil {
			b.Fatal("a message is taken without room")
		}
	}
	with := func(b *testing.B) {
		without(b)
		if scheduler.TakePastTurn(held, func(sendPack *SendPack) bool { return f.sequence.passesWindowLine(sendPack, f.limit) }) != nil {
			b.Fatal("a message goes past the bound while its connection has much under way")
		}
	}
	b.Run("nothing goes past the bound", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			without(b)
		}
	})
	b.Run("small ones go past the bound", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			with(b)
		}
	})
	b.Run("each looks again at every wake", func(b *testing.B) {
		for b.Loop() {
			for _, flow := range scheduler.active {
				flow.packs[0].lineWaitsFor = 0
			}
			with(b)
		}
	})
}

// A sequence that has count messages under way, of the connections that portOf
// gives.
type usedUpBound struct {
	sequence *SendSequence
	limit    ByteCount
}

func newUsedUpBound(count int, portOf func(number int) int) *usedUpBound {
	self := &usedUpBound{limit: kib(256), sequence: &SendSequence{}}
	for number := range count {
		self.sequence.sendItems = append(self.sequence.sendItems, &sendItem{
			transferItem: transferItem{sequenceNumber: uint64(number) + 1, messageByteCount: 8600},
			lineFlow:     self.pack(portOf(number)).schedulingKey.windowLineFlow(),
		})
	}
	return self
}

func (self *usedUpBound) pack(port int) *SendPack {
	key := sendSchedulingKey{ipFlow: ipPacketFlowKey{sourcePort: uint16(port), protocol: IpProtocolTcp, ipVersion: 4}, valid: true}
	return &SendPack{Frame: &protocol.Frame{MessageBytes: make([]byte, 400)}, schedulingKey: key}
}

// The senders of a connection that wait for its places come in as soon as it has
// more of them, also when none becomes free meanwhile.
func TestSendersOfAConnectionComeInWhenTheBoundEnds(t *testing.T) {
	const capacity, waiterCount = 8, 4
	key := testSendSchedulingKey(41000)
	admission := newSendPackAdmission(capacity)
	admission.limitFlows(1)
	if acquired, _, _ := admission.tryAcquire(key, true); !acquired {
		t.Fatal("premise: the first sender does not come in")
	}
	waiters := []*sendPackAdmissionWaiter{}
	for range waiterCount {
		_, _, waiter := admission.tryAcquire(key, true)
		if waiter == nil {
			t.Fatal("premise: a sender comes in beside the first")
		}
		waiters = append(waiters, waiter)
	}
	for _, test := range []struct{ flowPackCount, want int }{{1, 0}, {3, 2}, {0, waiterCount}} {
		admission.limitFlows(test.flowPackCount)
		granted := 0
		for _, waiter := range waiters {
			if waiter.granted {
				granted++
			}
		}
		if granted != test.want || admission.count != 1+test.want {
			t.Errorf("with %d places for a connection %d of %d senders came in, want %d", test.flowPackCount, granted, waiterCount, test.want)
		}
	}
}

// A call's packet that stands in line for a place keeps it when the bound of the
// line comes and ends. The bound shares the places among the downloads.
func TestACallKeepsItsPlaceWhenTheBoundComes(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.SequenceBufferSize = 4
		})
		f.fillLine()
		f.downloadsThatWait(10)
		f.sends(f.call, 1)
		admission := f.sequence().packAdmission
		index := slices.IndexFunc(admission.waiters, func(waiter *sendPackAdmissionWaiter) bool { return waiter.wake != nil })
		if index < 0 {
			t.Fatal("premise: the call's packet does not wait for a place")
		}
		waiter := admission.waiters[index]
		for _, flowPackCount := range []int{1, 0} {
			admission.limitFlows(flowPackCount)
			// the packet is offered again meanwhile
			time.Sleep(time.Second)
			synctest.Wait()
			if at := slices.Index(admission.waiters, waiter); at != index {
				t.Errorf("with %d places for a download the call stands at %d, before at %d", flowPackCount, at, index)
			}
		}
		f.emptyLine()
		f.messagesBeforeCall(1000)
	})
}

// The phone sleeps for longer than an exit keeps a silent client. It gives the
// client up no sooner than without the bound, and the downloads go on when the
// phone wakes up. A phone that wakes up after a minute finds the bound. Soon
// after that what waits for it at the exit is written as without the bound.
func TestASilentClientIsKeptAsLongOnASlowLine(t *testing.T) {
	const sleepAt = 10 * time.Second
	asleep, afterAMinute, afterTwo := slowLineReading{}, slowLineReading{}, slowLineReading{}
	result := runSlowLine(t, slowLineCell{
		bitRate: 2e6, roundTrip: 100 * time.Millisecond, routerQueue: time.Second,
		downloadCount: 4, downloadByteCount: 2 * 1024 * 1024,
		sleepAt: sleepAt, sleepFor: 400 * time.Second,
		exitMemory: 128 * 1024 * 1024, phoneMemory: 32 * 1024 * 1024, limit: 600 * time.Second,
		trace: func(at time.Duration, reading slowLineReading) {
			if at <= sleepAt {
				asleep = reading
			}
			if at <= sleepAt+time.Minute {
				afterAMinute = reading
			}
			if at <= sleepAt+2*time.Minute {
				afterTwo = reading
			}
		},
	})
	if !asleep.lineBound {
		t.Fatal("premise: the line is not bounded when the phone falls asleep")
	}
	if !afterAMinute.lineBound {
		t.Error("the bound ended within a minute")
	}
	// nothing is acknowledged meanwhile, so more is written only without the bound
	if afterTwo.lineBound || afterTwo.unacknowledged <= afterAMinute.unacknowledged {
		t.Errorf("after two minutes %d bytes are written, bounded %t, after one %d", afterTwo.unacknowledged, afterTwo.lineBound, afterAMinute.unacknowledged)
	}
	retained := DefaultSendBufferSettings().RetainedAckTimeout
	if at := result.releasedAt; at != 0 && at < retained {
		t.Errorf("the client was given up after %.2f s, it is kept for %.2f s", at.Seconds(), retained.Seconds())
	}
	for i, took := range result.downloads {
		if took <= 0 {
			t.Errorf("download %d did not end after the phone woke up", i)
		}
	}
}

// Acknowledgements take long also when the phone's own sending is held up or
// when another exit's data stand in front of its line. The exit can't make them
// earlier then, so the downloads take about as long as without the bound.
func TestDownloadsKeepTheirSpeedWhenTheQueueIsNotTheExits(t *testing.T) {
	for _, test := range []struct {
		name string
		cell slowLineCell
	}{
		{"what the phone sends is held up", slowLineCell{upDelayAt: 3 * time.Second, upDelay: 3 * time.Second}},
		{"another sender", slowLineCell{otherAt: 5 * time.Second, otherByteCount: 2 * 1024 * 1024}},
	} {
		run := func(bounded bool) (last time.Duration) {
			cell := test.cell
			cell.bitRate, cell.roundTrip, cell.routerQueue = 4e6, 100*time.Millisecond, 500*time.Millisecond
			cell.downloadCount, cell.downloadByteCount, cell.appWindow = 2, 10*1024*1024, 8*1024*1024
			cell.exitMemory, cell.phoneMemory, cell.limit = 128*1024*1024, 32*1024*1024, 600*time.Second
			cell.trace = func(time.Duration, slowLineReading) {}
			cell.configure = func(settings *SendBufferSettings) {
				if !bounded {
					settings.windowLineTime = 0
				}
			}
			for i, took := range runSlowLine(t, cell).downloads {
				if took <= 0 {
					t.Errorf("%s: download %d did not end", test.name, i)
				}
				last = max(last, took)
			}
			return
		}
		without, with := run(false), run(true)
		if without*6/5 < with {
			t.Errorf("%s: the downloads took %.1f s, without the bound %.1f s", test.name, with.Seconds(), without.Seconds())
		}
	}
}

const windowLineTestTime, windowLineTestSilence = time.Second, 30 * time.Second
const windowLineTestLeast, windowLineTestOpen = 256 * ByteCount(1024), 2 * ByteCount(1024*1024)

// Acknowledgements one by one, each a tenth of a second after the last.
type windowLineFixture struct {
	line windowLine
	now  time.Time
}

func newWindowLineFixture() *windowLineFixture {
	fixture := &windowLineFixture{now: time.Unix(1000, 0)}
	fixture.acknowledge(1000, 100*time.Millisecond)
	return fixture
}

func (self *windowLineFixture) acknowledge(byteCount ByteCount, took time.Duration) {
	self.now = self.now.Add(100 * time.Millisecond)
	self.line.observe(windowLineAck{byteCount: byteCount, underWay: windowLineTestOpen, took: took, at: self.now},
		windowLineTestTime, windowLineTestLeast, windowLineTestOpen)
}

func (self *windowLineFixture) bound() (ByteCount, bool) {
	return self.line.bound(self.now, windowLineTestSilence)
}

// A line that passes one message on after the other, and a sequence that always
// has data for it. Only the bound is the real one.
type countedLine struct {
	bitRate func(at time.Duration) float64
	// how much later an acknowledgement comes than the line and a round trip of
	// a tenth of a second make it
	later func(at time.Duration) time.Duration
	// how much of another sender stands in front of the line
	other func(at time.Duration) ByteCount
	// how much the sequence has to send at once, the whole window if not set
	wanted func(at time.Duration) ByteCount
	// without the bound
	unbounded bool

	line     windowLine
	now      time.Time
	received ByteCount
	took     time.Duration
	limit    ByteCount
	bounded  bool
}

func constantly[T any](value T) func(time.Duration) T {
	return func(time.Duration) T { return value }
}

// Runs for duration and calls see after each acknowledgement.
func (self *countedLine) run(duration time.Duration, see func(at time.Duration)) *countedLine {
	const messageByteCount, tick, roundTrip = ByteCount(8600), 5 * time.Millisecond, 100 * time.Millisecond
	type message struct {
		other  bool
		sentAt time.Duration
		at     time.Duration
	}
	var queue, delivered []message
	underWay, otherByteCount, room := ByteCount(0), ByteCount(0), 0.0
	begin, answeredAt := time.Unix(1000, 0), time.Duration(0)
	for at := time.Duration(0); at < duration; at += tick {
		self.now = begin.Add(at)
		for 0 < len(delivered) && delivered[0].at <= at {
			next := delivered[0]
			delivered = delivered[1:]
			underWay -= messageByteCount
			self.received += messageByteCount
			self.took = at - next.sentAt
			self.line.observe(windowLineAck{byteCount: messageByteCount, underWay: underWay, took: self.took, at: self.now},
				windowLineTestTime, windowLineTestLeast, windowLineTestOpen)
			self.limit, self.bounded = self.line.bound(self.now, windowLineTestSilence)
			if see != nil {
				see(at)
			}
		}
		window := windowLineTestOpen
		if self.bounded && !self.unbounded {
			window = max(self.limit, windowLineTestLeast)
		}
		if self.wanted != nil {
			window = min(window, self.wanted(at))
		}
		if self.other != nil {
			for otherByteCount < self.other(at) {
				queue = append(queue, message{other: true})
				otherByteCount += messageByteCount
			}
		}
		for underWay+messageByteCount <= window {
			queue = append(queue, message{sentAt: at})
			underWay += messageByteCount
		}
		room += self.bitRate(at) / 8 * tick.Seconds()
		for 0 < len(queue) && float64(messageByteCount) <= room {
			next := queue[0]
			queue = queue[1:]
			room -= float64(messageByteCount)
			if next.other {
				otherByteCount -= messageByteCount
				continue
			}
			answeredAt = max(answeredAt, at+roundTrip)
			if self.later != nil {
				answeredAt = max(answeredAt, at+roundTrip+self.later(at))
			}
			next.at = answeredAt
			delivered = append(delivered, next)
		}
		if len(queue) == 0 {
			room = 0
		}
	}
	return self
}

// A queue that stands for the whole period bounds the sequence to what the
// line carries in it.
func TestWindowLineBoundsAStandingQueue(t *testing.T) {
	line := &countedLine{bitRate: constantly(4e6)}
	line.run(20*time.Second, func(at time.Duration) {
		if line.bounded && at < windowLineTestTime {
			t.Fatalf("bounded after %.2f s, before the period ended", at.Seconds())
		}
	})
	// 1.1 s of 500 kB a second, and up to one sample more
	if !line.bounded || line.limit < 500_000 || 650_000 < line.limit {
		t.Errorf("limit %d, bounded %t", line.limit, line.bounded)
	}
	if 1500*time.Millisecond < line.took {
		t.Errorf("a message still takes %.2f s", line.took.Seconds())
	}
}

// Late acknowledgements with some in time between them are not a queue.
func TestWindowLineIgnoresSingleLateAcknowledgements(t *testing.T) {
	fixture := newWindowLineFixture()
	for i := range 100 {
		took := 3 * time.Second
		if i%8 == 7 {
			took = 900 * time.Millisecond
		}
		fixture.acknowledge(50_000, took)
		if _, bounded := fixture.bound(); bounded {
			t.Fatalf("bounded at acknowledgement %d", i)
		}
	}
}

// After a pause everything that was under way comes late. That is no queue
// either, and the pause doesn't make a bounded line look slower.
func TestWindowLineIgnoresAPause(t *testing.T) {
	fixture := newWindowLineFixture()
	for range 10 {
		fixture.acknowledge(50_000, 500*time.Millisecond)
	}
	for range 10 {
		fixture.now = fixture.now.Add(5 * time.Second)
		for range 5 {
			fixture.acknowledge(50_000, 6*time.Second)
		}
		if _, bounded := fixture.bound(); bounded {
			t.Fatal("bounded after a pause")
		}
		fixture.acknowledge(50_000, 500*time.Millisecond)
	}

	before := ByteCount(0)
	line := &countedLine{bitRate: constantly(4e6), later: func(at time.Duration) time.Duration {
		// everything that would come within these five seconds comes after them
		if 20*time.Second <= at && at < 25*time.Second {
			return 25*time.Second - at
		}
		return 0
	}}
	line.run(30*time.Second, func(at time.Duration) {
		if at < 20*time.Second {
			before = line.limit
		} else if !line.bounded || line.limit < before*3/4 {
			t.Fatalf("a pause changed the bound from %d to %d, bounded %t", before, line.limit, line.bounded)
		}
	})
}

// After a packet that the connection sends again what waited for it comes at
// once, soon after the pause. The line does not look faster by that, which would
// bound it to too much, nor as if it had no work, which would end the bound.
func TestWindowLineIsBoundedAlsoWhenPacketsAreLost(t *testing.T) {
	for _, bitRate := range []float64{3e6, 4e6} {
		for _, test := range []struct{ pause, every time.Duration }{
			{pause: 150 * time.Millisecond, every: 1100 * time.Millisecond},
			{pause: 600 * time.Millisecond, every: 1100 * time.Millisecond},
			{pause: 600 * time.Millisecond, every: 3100 * time.Millisecond},
			{pause: 1500 * time.Millisecond, every: 7300 * time.Millisecond},
		} {
			line := &countedLine{bitRate: constantly(bitRate), later: func(at time.Duration) time.Duration {
				// the first messages still come one by one
				first, at := test.pause/12, at%test.every
				if at < first {
					return test.pause
				}
				return max(0, test.pause+first-at)
			}}
			slow, count := 0, 0
			line.run(120*time.Second, func(at time.Duration) {
				// a pause within the first period makes the first bound larger
				if at < 30*time.Second {
					return
				}
				count += 1
				if slowLineNameTimeout < line.took {
					slow += 1
				}
			})
			if 0 < slow {
				t.Errorf("%.0f Mbit/s, %s without an answer every %s: %d of %d messages took longer than %s",
					bitRate/1e6, test.pause, test.every, slow, count, slowLineNameTimeout)
			}
		}
	}
}

// Little traffic leaves the bound, a faster line opens it.
func TestWindowLineGrowsWithTheLine(t *testing.T) {
	line := (&countedLine{bitRate: constantly(4e6)}).run(20*time.Second, nil)
	for range 50 {
		line.now = line.now.Add(100 * time.Millisecond)
		line.line.observe(windowLineAck{byteCount: 400, took: 150 * time.Millisecond, at: line.now},
			windowLineTestTime, windowLineTestLeast, windowLineTestOpen)
	}
	if after, bounded := line.line.bound(line.now, windowLineTestSilence); !bounded || after != line.limit {
		t.Errorf("little traffic changed the bound from %d to %d, bounded %t", line.limit, after, bounded)
	}

	line = &countedLine{bitRate: func(at time.Duration) float64 {
		if at < 20*time.Second {
			return 4e6
		}
		return 50e6
	}}
	line.run(20*time.Second, nil)
	if !line.bounded {
		t.Fatal("premise: the slow line is not bounded")
	}
	line = &countedLine{bitRate: line.bitRate}
	if line.run(30*time.Second, nil); line.bounded {
		t.Error("a line that carries the whole window in time is still bounded")
	}
}

// A line that gets slower, at once or bit by bit, is bounded to what it carries
// then.
func TestWindowLineFollowsASlowerLine(t *testing.T) {
	for name, bitRate := range map[string]func(time.Duration) float64{
		"at once": func(at time.Duration) float64 {
			if at < 15*time.Second {
				return 10e6
			}
			return 2e6
		},
		"bit by bit": func(at time.Duration) float64 {
			return 20e6 - 16e6*min(1, max(0, (at-10*time.Second).Seconds()/20))
		},
	} {
		took := []time.Duration{}
		line := &countedLine{bitRate: bitRate}
		line.run(2*time.Minute, func(at time.Duration) {
			if 40*time.Second <= at {
				took = append(took, line.took)
			}
		})
		slices.Sort(took)
		// a trial, for one or two of twenty round trips, takes longer
		usual, longest := took[len(took)*9/10], took[len(took)-1]
		if !line.bounded || 1500*time.Millisecond < usual || 2200*time.Millisecond < longest {
			t.Errorf("%s: a message takes %.2f s, at most %.2f s, bounded %t", name, usual.Seconds(), longest.Seconds(), line.bounded)
		}
	}
}

// The bound follows while the queue drains, so what is written soon after the
// line got slower waits no longer than an app does for a name.
func TestWindowLineFollowsASlowerLineAtOnce(t *testing.T) {
	const slower = 15 * time.Second
	line := &countedLine{bitRate: func(at time.Duration) float64 {
		if at < slower {
			return 10e6
		}
		return 2e6
	}}
	line.run(60*time.Second, func(at time.Duration) {
		if writtenAt := at - line.took; slower+5*time.Second <= writtenAt && slowLineNameTimeout < line.took {
			t.Fatalf("a message written %.1f s after the change took %.2f s", (writtenAt - slower).Seconds(), line.took.Seconds())
		}
	})
}

// A line that was slow for a while and then fast gets slow again. Its messages are in
// time as soon as on a line that was never slow before.
func TestALineThatGetsSlowAgainIsBoundedAsSoon(t *testing.T) {
	for _, fast := range []float64{20e6, 50e6} {
		slowest := map[bool]time.Duration{}
		for _, slowBefore := range []bool{false, true} {
			line := &countedLine{bitRate: func(at time.Duration) float64 {
				if at < 20*time.Second && slowBefore || 40*time.Second <= at {
					return 1e6
				}
				return fast
			}}
			line.run(100*time.Second, func(at time.Duration) {
				// What was under way when the line got slow has arrived by then.
				if 60*time.Second <= at {
					slowest[slowBefore] = max(slowest[slowBefore], line.took)
				}
			})
		}
		if slowest[false] == 0 || slowest[false]+500*time.Millisecond < slowest[true] {
			t.Errorf("from %.0f to 1 Mbit/s: messages take up to %s when the line was slow before, and up to %s when it wasn't", fast/1e6, slowest[true], slowest[false])
		}
	}
}

// The line swings between two rates. The queue of the slow stretches is the
// sequence's own, also while a cut is judged, so messages stay in time.
func TestWindowLineStaysBoundedOnALineThatSwings(t *testing.T) {
	for _, rates := range [][2]float64{{4e6, 1e6}, {4e6, 2e6}, {6e6, 3e6}, {8e6, 4e6}} {
		for _, every := range []time.Duration{5 * time.Second, 7 * time.Second, 10 * time.Second, 15 * time.Second} {
			count, lateCount := 0, 0
			line := &countedLine{bitRate: func(at time.Duration) float64 { return rates[int(at/every)%2] }}
			line.run(4*time.Minute, func(at time.Duration) {
				if at < 20*time.Second {
					return
				}
				count++
				if slowLineNameTimeout < line.took {
					lateCount++
				}
			})
			if count < 10*lateCount {
				t.Errorf("%.0f and %.0f Mbit/s, %s each: %d of %d messages took longer than %s", rates[0]/1e6, rates[1]/1e6, every, lateCount, count, slowLineNameTimeout)
			}
		}
	}
}

// Acknowledgements also take long when the client's own sending is held up, or
// when another sender's data stand in front of the line. Less under way does not
// make them earlier then, so the sequence keeps what it had and stays about as
// fast as without the bound.
func TestWindowLineKeepsTheSpeedWhenTheQueueIsNotItsOwn(t *testing.T) {
	from := func(begin time.Duration, value time.Duration) func(time.Duration) time.Duration {
		return func(at time.Duration) time.Duration {
			if at < begin {
				return 0
			}
			return value
		}
	}
	for _, bitRate := range []float64{4e6, 10e6} {
		for _, test := range []struct {
			name  string
			later func(time.Duration) time.Duration
			other func(time.Duration) ByteCount
		}{
			{name: "1.1 s later", later: from(3*time.Second, 1100*time.Millisecond)},
			{name: "1.5 s later", later: from(3*time.Second, 1500*time.Millisecond)},
			{name: "3 s later", later: from(3*time.Second, 3*time.Second)},
			{name: "another sender", other: func(at time.Duration) ByteCount {
				if at < 5*time.Second {
					return 0
				}
				return windowLineTestOpen
			}},
		} {
			run := func(unbounded bool) ByteCount {
				line := &countedLine{bitRate: constantly(bitRate), later: test.later, other: test.other, unbounded: unbounded}
				return line.run(90*time.Second, nil).received
			}
			without, with := run(true), run(false)
			if with < without*9/10 {
				t.Errorf("%.0f Mbit/s, %s: %d bytes arrived, without the bound %d", bitRate/1e6, test.name, with, without)
			}
		}
	}
}

// Behind another sender's data a message takes as long as what was under way when
// it was written. When less is under way by its acknowledgement, because one
// download ended, that is no sign of a queue of this sequence.
func TestWindowLineKeepsTheOwnTimeWhenADownloadEnds(t *testing.T) {
	line := &countedLine{bitRate: constantly(4e6), other: func(at time.Duration) ByteCount {
		if at < 5*time.Second {
			return 0
		}
		return windowLineTestOpen
	}, wanted: func(at time.Duration) ByteCount {
		if at < 60*time.Second {
			return windowLineTestOpen
		}
		return windowLineTestOpen / 3
	}}
	bounded := false
	line.run(80*time.Second, func(at time.Duration) {
		bounded = bounded || line.bounded
		if 40*time.Second < at && line.bounded {
			t.Fatalf("bounded again after %.1f s", at.Seconds())
		}
	})
	if !bounded {
		t.Error("premise: the sequence was never bounded")
	}
}

// Root cause: the answers of a client come late on its path, and a cut shows that.
// While they came in groups, a later cut took the sequence's own queue for the path.
// When that showed, what the first one had found was gone as well, and the downloads
// were held to much less than the path needs.
func TestWindowLineKeepsWhatThePathNeeds(t *testing.T) {
	const bitRate, path, together = 1.5e6, 3 * time.Second, 1500 * time.Millisecond
	line := &countedLine{bitRate: constantly(bitRate), later: func(at time.Duration) time.Duration {
		switch {
		case at < 3*time.Second:
			return 0
		case 28*time.Second <= at && at < 34*time.Second:
			return path + together - at%together
		}
		return path
	}}
	needs := ByteCount(bitRate / 8 * path.Seconds())
	found, mistaken, showed := false, false, false
	line.run(70*time.Second, func(at time.Duration) {
		ownTime := line.line.ownTime
		found = found || path <= ownTime && ownTime < path+500*time.Millisecond
		mistaken = mistaken || found && path+time.Second < ownTime
		showed = showed || mistaken && ownTime < path+500*time.Millisecond
		if showed && line.bounded && line.limit < needs {
			t.Fatalf("after %.1f s %d bytes may be under way, the path needs %d", at.Seconds(), line.limit, needs)
		}
	})
	if !showed {
		t.Errorf("premise: the path was found %t, a queue was taken for it %t, and that showed %t", found, mistaken, showed)
	}
}

// The line is weak for a while and fast again, and from then on, or all the time,
// what the client sends takes long. The bound of the weak line is too low then.
// It ends, so the transfer gets its speed back: also when all that is under way
// comes back at once, or evenly spread as on a line that has work all the time.
func TestWindowLineEndsAfterAWeakSpell(t *testing.T) {
	for _, spell := range []struct {
		from, until, laterFrom, regained time.Duration
		weak                             []float64
	}{
		{until: 30 * time.Second, laterFrom: 30 * time.Second, regained: time.Minute, weak: []float64{1e6, 2e6, 4e6}},
		{from: 20 * time.Second, until: 35 * time.Second, laterFrom: 35 * time.Second, regained: 65 * time.Second, weak: []float64{1e6, 2e6, 4e6}},
		// evenly spread, so only a trial shows it
		{from: 30 * time.Second, until: 70 * time.Second, laterFrom: 5 * time.Second, regained: 130 * time.Second, weak: []float64{1e6, 1.5e6, 2e6, 4e6}},
	} {
		for _, weak := range spell.weak {
			for _, bitRate := range []float64{10e6, 20e6, 50e6} {
				for _, later := range []time.Duration{1200 * time.Millisecond, 1400 * time.Millisecond, 2 * time.Second, 3 * time.Second} {
					run := func(unbounded bool) ByteCount {
						before := ByteCount(0)
						line := &countedLine{unbounded: unbounded, bitRate: func(at time.Duration) float64 {
							if spell.from <= at && at < spell.until {
								return weak
							}
							return bitRate
						}, later: func(at time.Duration) time.Duration {
							if at < spell.laterFrom {
								return 0
							}
							return later
						}}
						line.run(spell.regained+2*time.Minute, func(at time.Duration) {
							if at < spell.regained {
								before = line.received
							}
						})
						return line.received - before
					}
					without, with := run(true), run(false)
					if with < without*3/4 {
						t.Errorf("%.1f and %.0f Mbit/s, weak until %s, %s later from %s on: %d bytes from %s on, without the bound %d",
							weak/1e6, bitRate/1e6, spell.until, later, spell.laterFrom, with, spell.regained, without)
					}
				}
			}
		}
	}
}

// Whatever the line did before: once it stays as it is, the bound costs little,
// and a queue of the sequence's own is short. The histories are random, but the
// same in each run. The first messages find no queue.
func TestWindowLineEndsWhereItCosts(t *testing.T) {
	const steady = 6 * time.Minute
	type stretch struct {
		until        time.Duration
		bitRate      float64
		later        time.Duration
		other        ByteCount
		wanted       ByteCount
		pause, every time.Duration
	}
	seeds := []uint64{}
	for seed := range uint64(40) {
		seeds = append(seeds, seed)
	}
	// in these a bound of an earlier stretch would stay for good without trials
	seeds = append(seeds, 359, 741, 836, 902, 923)
	for _, seed := range seeds {
		random := rand.New(rand.NewPCG(seed, 1))
		one := func(length time.Duration) stretch {
			pick := func(values ...float64) float64 { return values[random.IntN(len(values))] }
			s := stretch{until: length, bitRate: pick(1, 1.5, 2, 3, 4, 6, 10, 20, 50) * 1e6, wanted: windowLineTestOpen,
				later: time.Duration(pick(0, 0, 0, 0.2, 0.5, 0.9, 1.2, 1.5, 2, 3) * float64(time.Second))}
			if random.IntN(6) == 0 {
				s.other = ByteCount(pick(256, 1024, 2048)) * 1024
			}
			if random.IntN(6) == 0 {
				s.wanted = ByteCount(pick(20, 100, 400)) * 1024
			}
			if random.IntN(4) == 0 {
				s.pause, s.every = time.Duration(pick(0.15, 0.6, 1.5, 3)*float64(time.Second)), time.Duration(pick(3.7, 7.3, 15.1)*float64(time.Second))
			}
			return s
		}
		stretches, text := []stretch{}, ""
		from := time.Duration(0)
		for range 1 + random.IntN(4) {
			s := one(time.Duration(5<<random.IntN(5)) * time.Second)
			if len(stretches) == 0 {
				s.later, s.other = 0, 0
			}
			text += fmt.Sprintf("%.0f s of %.1f Mbit/s, %.1f s later, %dK of another sender, %dK wanted, %.1f s without an answer every %.1f s; ",
				s.until.Seconds(), s.bitRate/1e6, s.later.Seconds(), s.other/1024, s.wanted/1024, s.pause.Seconds(), s.every.Seconds())
			from += s.until
			s.until = from
			stretches = append(stretches, s)
		}
		last := one(from + steady)
		last.other, last.wanted, last.pause = 0, windowLineTestOpen, 0
		stretches = append(stretches, last)
		text += fmt.Sprintf("then %.1f Mbit/s, %.1f s later", last.bitRate/1e6, last.later.Seconds())
		at := func(at time.Duration) *stretch {
			for i := range stretches {
				if at < stretches[i].until {
					return &stretches[i]
				}
			}
			return &stretches[len(stretches)-1]
		}
		run := func(unbounded bool) (received ByteCount, took []time.Duration) {
			before := ByteCount(0)
			line := &countedLine{unbounded: unbounded,
				bitRate: func(now time.Duration) float64 { return at(now).bitRate },
				other:   func(now time.Duration) ByteCount { return at(now).other },
				wanted:  func(now time.Duration) ByteCount { return at(now).wanted },
				later: func(now time.Duration) time.Duration {
					s := at(now)
					if 0 < s.pause && now%s.every < s.pause {
						return s.later + s.pause - now%s.every
					}
					return s.later
				}}
			line.run(last.until, func(now time.Duration) {
				if now < last.until-steady/2 {
					before = line.received
				} else {
					took = append(took, line.took)
				}
			})
			slices.Sort(took)
			return line.received - before, took
		}
		without, _ := run(true)
		with, took := run(false)
		// trials cost where the path itself takes longer than the period
		least := without * 9 / 10
		if last.later < time.Second {
			least = without * 19 / 20
		}
		if with < least {
			t.Errorf("history %d: %d bytes arrive, without the bound %d: %s", seed, with, without, text)
		}
		// what the line carries in the period, or the least
		allowed := last.later + 1100*time.Millisecond + time.Duration(float64(windowLineTestLeast)*8/last.bitRate*float64(time.Second))
		if usual := took[len(took)/2]; allowed*3/2 < usual {
			t.Errorf("history %d: a message takes %.1f s, want at most %.1f s: %s", seed, usual.Seconds(), (allowed * 3 / 2).Seconds(), text)
		}
	}
}

// Acknowledgements take long for another reason for a while, and then no longer.
// What was the path's own time doesn't count then, so the queue is soon short
// again. Also when the line gets slower at that moment, and they take as long as
// before.
func TestWindowLineIsBoundedSoonAfterADelay(t *testing.T) {
	const begin, end = 10 * time.Second, 70 * time.Second
	for _, test := range []struct {
		before, after float64
		later         time.Duration
	}{
		{4e6, 4e6, 5 * time.Second},
		{16e6, 4e6, 3 * time.Second},
	} {
		late := map[time.Duration]bool{}
		line := &countedLine{bitRate: func(at time.Duration) float64 {
			if at < end {
				return test.before
			}
			return test.after
		}, later: func(at time.Duration) time.Duration {
			if at < begin || end <= at {
				return 0
			}
			return test.later
		}}
		line.run(end+3*time.Minute, func(at time.Duration) {
			if end+10*time.Second <= at && slowLineNameTimeout < line.took {
				late[at/time.Second] = true
			}
		})
		if 10 < len(late) {
			t.Errorf("%.0f and then %.0f Mbit/s, %s later before: messages take longer than %s in %d of 170 s", test.before/1e6, test.after/1e6, test.later, slowLineNameTimeout, len(late))
		}
	}
}

// On a line that stays as it is a trial brings nothing. The bound is then what it
// was before.
func TestWindowLineGoesBackAfterATrial(t *testing.T) {
	line := &countedLine{bitRate: constantly(4e6)}
	trialCount, tries, before := 0, false, ByteCount(0)
	line.run(2*time.Minute, func(at time.Duration) {
		if more := line.line.change.more; more != tries {
			tries = more
			if !more {
				trialCount++
				if !line.bounded || line.limit != before {
					t.Errorf("after the trial at %.1f s the bound is %d, %t, before %d", at.Seconds(), line.limit, line.bounded, before)
				}
			}
		}
		if !tries {
			before = line.limit
		}
	})
	if trialCount == 0 {
		t.Error("premise: there was no trial")
	}
}

// Something makes the acknowledgements late after the transfer began. Once that
// is over, the queue is bounded again.
func TestWindowLineIsBoundedAgainAfterALaterDelay(t *testing.T) {
	const until = 30 * time.Second
	for name, line := range map[string]*countedLine{
		"acknowledgements held up": {bitRate: constantly(4e6), later: func(at time.Duration) time.Duration {
			if at < 3*time.Second || until <= at {
				return 0
			}
			return 3 * time.Second
		}},
		"another sender": {bitRate: constantly(4e6), other: func(at time.Duration) ByteCount {
			if at < 5*time.Second || until <= at {
				return 0
			}
			return windowLineTestOpen
		}},
	} {
		line.run(3*time.Minute, nil)
		if !line.bounded || 1500*time.Millisecond < line.took {
			t.Errorf("%s: a message takes %.2f s long after it, bounded %t", name, line.took.Seconds(), line.bounded)
		}
	}
}

// A silent client is not bounded, and the bound is back with its next
// acknowledgement.
func TestWindowLineEndsWithSilence(t *testing.T) {
	line := (&countedLine{bitRate: constantly(4e6)}).run(20*time.Second, nil)
	bounded := func(after time.Duration) bool {
		_, bounded := line.line.bound(line.now.Add(after), windowLineTestSilence)
		return bounded
	}
	if !bounded(windowLineTestSilence - time.Second) {
		t.Error("the bound ended before the silence was over")
	}
	if bounded(windowLineTestSilence + time.Second) {
		t.Error("a silent client is bounded")
	}
	line.now = line.now.Add(windowLineTestSilence + time.Second)
	line.line.observe(windowLineAck{byteCount: 8600, underWay: line.limit, took: windowLineTestSilence, at: line.now},
		windowLineTestTime, windowLineTestLeast, windowLineTestOpen)
	if !bounded(0) {
		t.Error("the bound did not come back")
	}
}

// How long a message took is unknown when it was written twice, and when it came
// before one that was lost, because it is acknowledged for good only with that.
func TestWindowLineTakesTheTimeOfMessagesWrittenOnce(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const took = 200 * time.Millisecond
		f := newWindowRoundFixture(t, nil, nil, TransportTypeH1)
		f.sender.boundWindowsByLine()
		message := f.write(1000)
		time.Sleep(took)
		f.forward(message, f.receiverIn)
		f.acknowledge()
		sequence := f.sequence()
		line := sequence.windowLine.Load()
		if line == nil || line.shortest != took || line.lastShortest != took {
			t.Fatalf("premise: the first message does not count with %s: %+v", took, line)
		}
		total := line.total
		lost := f.write(1000)
		f.drop(lost)
		f.forward(f.write(1000), f.receiverIn)
		f.acknowledge()
		time.Sleep(5 * time.Second)
		f.forward(f.recovery(lost), f.receiverIn)
		f.acknowledge()
		if line.total < total+2000 {
			t.Fatalf("premise: %d bytes are acknowledged after the first message, want both", line.total-total)
		}
		if line.shortest != took || line.lastShortest != took {
			t.Errorf("a message takes %s at least, and %s in the last round trip, want %s", line.shortest, line.lastShortest, took)
		}
		sequence.Cancel()
		synctest.Wait()
		if sequence.windowLine.Load() != nil {
			t.Error("what the sequence measured with still counts after its end")
		}
	})
}

// Only an exit bounds what it sends by the line. What it measures with counts as
// long as the sequence has it.
func TestWindowLineIsOnlyForExits(t *testing.T) {
	client := &Client{}
	budget := NewTransferMemoryBudget(mib(1))
	sequence := &SendSequence{client: client, sendBufferSettings: DefaultSendBufferSettings(), resendQueue: newResendQueue(budget, 0)}
	counted := budget.CountedByteCount()
	acknowledge := func() {
		at := time.Unix(1000, 0)
		sequence.observeWindowLine(1000, at.UnixNano(), at.Add(time.Second))
	}
	acknowledge()
	if sequence.windowLine.Load() != nil || budget.CountedByteCount() != counted {
		t.Fatal("a client that is no exit measures the line")
	}
	client.boundWindowsByLine()
	acknowledge()
	if sequence.windowLine.Load() == nil {
		t.Fatal("an exit does not measure the line")
	}
	if held := budget.CountedByteCount() - counted; held != windowLineByteCount() {
		t.Errorf("the measurement counts %d bytes, want %d", held, windowLineByteCount())
	}
	line, now := sequence.windowLine.Load(), time.Unix(1001, 0)
	line.bounded, line.limit = true, kib(64)
	window := func() ByteCount { return sequence.boundWindowByLine(SendWindowEstimate{Window: mib(1)}, now).Window }
	if at := window(); at != kib(64) {
		t.Errorf("the window of a bounded line is %d", at)
	}
	sequence.flowIsolation.Store(true)
	if at := window(); at != mib(1) {
		t.Errorf("the window on a carrier with a control of its own is %d", at)
	}
	sequence.closeWindowLine()
	sequence.closeWindowLine()
	if held := budget.CountedByteCount() - counted; held != 0 {
		t.Errorf("%d bytes still count after the sequence ended", held)
	}
}
