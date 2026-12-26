// The first message of a lane that has no round trip, over a relayed H1 connection. A
// real sender and receiver in simulated time; the link loses the writes that a test
// names.
package connect

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

type earlyResendFixture struct {
	*fifoRepairRoundFixture
	stateLock sync.Mutex
	roundTrip time.Duration
	messages  []*earlyResendMessage
	// those without a payload, for each lane
	contracts map[uint32]*earlyResendMessage
	// the sender's link takes nothing for so long
	hold chan time.Duration
	// not nil: the same messages without extra copies. A write at any other time is one
	// more, and lost.
	before *earlyResendFixture
	// not nil: whether an answer written now is lost
	loseAnswer func() bool
	// how long the other side's app takes for a message
	handleTime time.Duration
}

type earlyResendMessage struct {
	lane uint32
	// so many of its writes are lost
	lost      int
	writes    []time.Duration
	arrivedAt time.Duration
	before    *earlyResendMessage
	extra     int
}

func newEarlyResendFixture(t *testing.T, roundTrip time.Duration, configure ...func(receiver bool, settings *ClientSettings)) *earlyResendFixture {
	t.Helper()
	configure = append([]func(receiver bool, settings *ClientSettings){withEarlyResend}, configure...)
	return restEarlyResendFixture(startEarlyResendFixture(newFifoRepairRoundFixture(t, configure...), roundTrip))
}

func restEarlyResendFixture(self *earlyResendFixture) *earlyResendFixture {
	self.t.Helper()
	// the lane's window forgets the round trips of the warm rounds
	self.rest()
	self.request(0, 0)
	return self
}

func startEarlyResendFixture(fixture *fifoRepairRoundFixture, roundTrip time.Duration) *earlyResendFixture {
	self := &earlyResendFixture{
		fifoRepairRoundFixture: fixture,
		roundTrip:              roundTrip,
		contracts:              map[uint32]*earlyResendMessage{},
	}
	self.receiver.AddReceiveCallback(self.received)
	self.startLink(self.senderOut, self.receiverIn, true)
	self.startLink(self.receiverOut, self.senderIn, false)
	self.setCarrier(TransportTypeH1)
	return self
}

// An exit of an earlier version doesn't tell how long it kept a message.
func withoutAckTiming(receiver bool, settings *ClientSettings) {
	settings.ReceiveBufferSettings.SuppressAckTimingAdvertisement = true
}

func withEarlyResend(receiver bool, settings *ClientSettings) {
	settings.SendBufferSettings.EarlyResendRttScale = 2.0
}

func withoutEarlyResend(receiver bool, settings *ClientSettings) {
	settings.SendBufferSettings.EarlyResendRttScale = 0
}

// Carries a route, half a round trip long, and each lane in order. No two messages of a
// lane arrive at the same moment: whether the other side answers them together would be
// open, with extra copies or without. And each takes a little longer than the one before,
// so that no answer comes at the very moment that another one makes a message due.
func (self *earlyResendFixture) startLink(from Route, to Route, data bool) {
	type arrival struct {
		at      time.Time
		message []byte
	}
	done := make(chan struct{})
	self.workerDones = append(self.workerDones, done)
	var hold chan time.Duration
	if data {
		hold = make(chan time.Duration)
		self.hold = hold
	}
	go func() {
		defer close(done)
		var underWay []arrival
		arrivesAt, longer := map[uint32]time.Time{}, map[uint32]time.Duration{}
		defer func() {
			for _, next := range underWay {
				MessagePoolReturn(next.message)
			}
		}()
		for {
			var next <-chan time.Time
			if len(underWay) != 0 {
				next = time.After(time.Until(underWay[0].at))
			}
			select {
			case <-self.ctx.Done():
				return
			case message := <-from:
				self.stateLock.Lock()
				delay := self.roundTrip / 2
				lost := !data && self.loseAnswer != nil && self.loseAnswer()
				self.stateLock.Unlock()
				var lane uint32
				if data {
					lane, lost = self.written(message)
				}
				if lost {
					MessagePoolReturn(message)
					continue
				}
				at := time.Now().Add(delay)
				if data {
					longer[lane] += 17 * time.Microsecond
					at = at.Add(longer[lane])
					if next := arrivesAt[lane].Add(1013 * time.Microsecond); at.Before(next) {
						at = next
					}
					arrivesAt[lane] = at
				}
				index := len(underWay)
				for 0 < index && at.Before(underWay[index-1].at) {
					index--
				}
				underWay = slices.Insert(underWay, index, arrival{at: at, message: message})
			case duration := <-hold:
				time.Sleep(duration)
			case <-next:
				select {
				case <-self.ctx.Done():
					return
				case to <- underWay[0].message:
					underWay = underWay[1:]
				}
			}
		}
	}()
}

// Notes when a message was written, and returns its lane and whether this write is lost.
func (self *earlyResendFixture) written(message []byte) (uint32, bool) {
	var frame protocol.TransferFrame
	if err := ProtoUnmarshal(message, &frame); err != nil || frame.Pack == nil {
		return 0, false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	sent := self.message(frame.Pack.Frames)
	if len(frame.Pack.Frames) == 0 {
		sent = self.contract(frame.Pack.GetLogicalLane())
	}
	return frame.Pack.GetLogicalLane(), sent != nil && sent.written()
}

func (self *earlyResendFixture) received(_ TransferPath, frames []*protocol.Frame, _ Peer) {
	self.stateLock.Lock()
	handleTime := self.handleTime
	self.stateLock.Unlock()
	defer time.Sleep(handleTime)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for index := range frames {
		if sent := self.message(frames[index:]); sent != nil && sent.arrivedAt == 0 {
			sent.arrivedAt = time.Duration(time.Now().UnixNano())
		}
	}
}

const earlyResendTestSequence = 1 << 20

// The message that starts with these frames; its packet has the number. Caller holds
// stateLock.
func (self *earlyResendFixture) message(frames []*protocol.Frame) *earlyResendMessage {
	if len(frames) == 0 || len(frames[0].MessageBytes) < 28 {
		return nil
	}
	number := int(binary.BigEndian.Uint32(frames[0].MessageBytes[24:28])) - earlyResendTestSequence
	if number < 0 || len(self.messages) <= number {
		return nil
	}
	return self.messages[number]
}

// Caller holds stateLock.
func (self *earlyResendFixture) contract(lane uint32) *earlyResendMessage {
	if self.contracts[lane] == nil {
		self.contracts[lane] = &earlyResendMessage{}
		if self.before != nil {
			self.contracts[lane].before = self.before.contract(lane)
		}
	}
	return self.contracts[lane]
}

func (self *earlyResendMessage) written() bool {
	at := time.Duration(time.Now().UnixNano())
	writesNow := func(message *earlyResendMessage) (count int) {
		for _, writtenAt := range message.writes {
			if earlyResendTestSameTime(writtenAt, at) {
				count++
			}
		}
		return count
	}
	if self.before != nil && writesNow(self.before) <= writesNow(self) {
		self.extra++
		return true
	}
	self.writes = append(self.writes, at)
	return len(self.writes) <= self.lost
}

func earlyResendTestSameTime(one time.Duration, other time.Duration) bool {
	return (one - other).Abs() < 5*time.Millisecond
}

// The first writes of the lane's contracts are lost.
func (self *earlyResendFixture) loseContracts(lane uint32, lost int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.contracts[lane] = nil
	self.contract(lane).lost = lost
}

// Sends one message on the lane. The first of its writes are lost.
func (self *earlyResendFixture) sendOn(lane uint32, lost int) *earlyResendMessage {
	self.t.Helper()
	sent := &earlyResendMessage{lane: lane, lost: lost}
	self.stateLock.Lock()
	number := len(self.messages)
	if self.before != nil {
		sent.before = self.before.messages[number]
	}
	self.messages = append(self.messages, sent)
	self.stateLock.Unlock()
	packet := ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, uint32(earlyResendTestSequence+number), bytes.Repeat([]byte{0x58}, 400))
	frame := &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketFromProvider, Raw: true, MessageBytes: MessagePoolCopy(packet)}
	go func() {
		if !self.sender.SendMultiWithTimeout([]*protocol.Frame{frame}, self.receiver.ClientId(), func(error) {}, time.Minute, TransferKey{LogicalLane: lane}) {
			MessagePoolReturn(frame.MessageBytes)
			self.t.Error("the sender refused a message inside its window")
		}
	}()
	// the next message is written after it
	synctest.Wait()
	return sent
}

// Sends one message on the lane and waits until it is answered.
func (self *earlyResendFixture) request(lane uint32, lost int) *earlyResendMessage {
	self.t.Helper()
	sent := self.sendOn(lane, lost)
	time.Sleep(20 * time.Second)
	synctest.Wait()
	return sent
}

func (self *earlyResendFixture) sendSequence() *SendSequence {
	self.t.Helper()
	buffer := self.sender.sendBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	for id, sequence := range buffer.sendSequences {
		if id.Destination == self.receiver.ClientId() && sequence.logicalLane == 0 {
			return sequence
		}
	}
	self.t.Fatal("the lane is not open")
	return nil
}

// An answer for the oldest message that has no tag, as a receiver repeats one for its
// window, or its ask for that message.
func (self *earlyResendFixture) answerTheOldest(ask bool) {
	self.t.Helper()
	sequence := self.sendSequence()
	ack := &protocol.Ack{SequenceId: sequence.sequenceId.Bytes(), Selective: ask}
	func() {
		sequence.resendQueue.stateLock.Lock()
		defer sequence.resendQueue.stateLock.Unlock()
		ack.MessageId = sequence.sendItems[0].messageId.Bytes()
		if ask {
			ack.EvictedSequenceNumbers = []uint64{sequence.sendItems[0].sequenceNumber}
		}
	}()
	if !self.sender.sendBuffer.Ack(self.receiver.ClientId(), ack, 0) {
		self.t.Fatal("the sender did not take the answer")
	}
	synctest.Wait()
}

func (self *earlyResendFixture) loseAnswers(lose func() bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.loseAnswer = lose
}

func (self *earlyResendFixture) setRoundTrip(roundTrip time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.roundTrip = roundTrip
}

func (self *earlyResendFixture) setHandleTime(handleTime time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.handleTime = handleTime
}

// Moves the sender to another connection.
func (self *earlyResendFixture) setCarrier(transportType TransportType) {
	routes := self.sender.RouteManager()
	var replaced []Transport
	func() {
		routes.mutex.Lock()
		defer routes.mutex.Unlock()
		for transport := range routes.writerMatchState.transportRoutes {
			if _, ok := transport.(*privateH1PeerGateway); ok {
				replaced = append(replaced, transport)
			}
		}
	}()
	self.addCarrier(transportType)
	for _, transport := range replaced {
		routes.RemoveTransport(transport)
	}
	synctest.Wait()
}

// Gives the sender one more connection, which takes a message only when its link does.
func (self *earlyResendFixture) addCarrier(transportType TransportType) {
	route := make(Route)
	self.sender.RouteManager().UpdateTransportWithProperties(newPrivateH1PeerGateway(self.receiver.ClientId(), transportType), []Route{route}, TransferCarrierProperties{MaxMessageByteCount: 16 * 1024})
	self.startLink(route, self.receiverIn, true)
	synctest.Wait()
}

// The sender learns that the network changed. The other side is not told: the answer to
// that notice would come among the messages of a test.
func (self *earlyResendFixture) changeNetwork() {
	self.sender.sendBuffer.networkQualityChanged(Id{}, time.Now())
	// what is written now is written after it
	time.Sleep(time.Millisecond)
	synctest.Wait()
}

// Until no lane has a round trip of the last minute.
func (self *earlyResendFixture) rest() {
	time.Sleep(61 * time.Second)
	synctest.Wait()
}

// When the message was written, counted from its first write.
func (self *earlyResendFixture) writesOf(sent *earlyResendMessage) []time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	writes := []time.Duration{}
	for _, at := range sent.writes {
		writes = append(writes, (at - sent.writes[0]).Round(10*time.Millisecond))
	}
	return writes
}

func (self *earlyResendFixture) requireWrites(sent *earlyResendMessage, want ...time.Duration) {
	self.t.Helper()
	if writes := self.writesOf(sent); !slices.Equal(writes, want) {
		self.t.Fatalf("the message was written at %v; want %v", writes, want)
	}
}

// The messages from here on are those of the other fixture, in the same order. Nothing to
// expect if it is nil.
func (self *earlyResendFixture) expectWritesOf(before *earlyResendFixture) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.before = before; before != nil {
		for lane, contract := range self.contracts {
			contract.before = before.contract(lane)
		}
	}
}

// Checks that every message was written at the times it has without extra copies. Returns
// how many of those there were.
func (self *earlyResendFixture) requireWritesAsBefore(name string) (extra int) {
	self.t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	require := func(what string, sent *earlyResendMessage, before *earlyResendMessage) {
		extra += sent.extra
		if !slices.EqualFunc(sent.writes, before.writes, earlyResendTestSameTime) {
			self.t.Errorf("%s: %s was written at %v; before at %v", name, what, sent.writes, before.writes)
		}
	}
	for number, sent := range self.messages {
		require(fmt.Sprintf("message %d on lane %d", number, sent.lane), sent, self.before.messages[number])
	}
	for lane, sent := range self.contracts {
		require(fmt.Sprintf("the contract of lane %d", lane), sent, self.before.contracts[lane])
	}
	return extra
}

// A page is opened after a minute without traffic, and its request is lost. Before the
// fix the sender had forgotten how long an answer takes, and the page waited far longer
// for the next copy. If the extra copy is lost as well, the message is written when it
// was before the fix.
func TestEarlyResendAfterARest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.rest()
		f.requireWrites(f.request(0, 1), 0, 300*time.Millisecond)
		f.request(0, 0)
		f.rest()
		f.requireWrites(f.request(0, 3), 0, 300*time.Millisecond, 2*time.Second, 6*time.Second)
	})
}

// The first request on a new lane is lost. The contract in front of it was answered, but
// before the fix that did not bring the next copy of the request sooner.
func TestEarlyResendOnANewLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 250*time.Millisecond)
		f.requireWrites(f.request(1, 1), 0, 500*time.Millisecond)
		f.requireWrites(f.request(2, 0), 0)
	})
}

// The path fails when a new lane opens, and the contract is lost with the request.
// Another lane had the last answer of this destination. The contract's copy leaves the
// request its own, which is written when the contract's is answered. If that one is lost
// too, the request is written at the time it was before the fix.
func TestEarlyResendOfAContractAndItsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.loseContracts(1, 1)
		sent := f.request(1, 1)
		f.requireWrites(f.contracts[1], 0, 300*time.Millisecond)
		f.requireWrites(sent, 0, 440*time.Millisecond)
		f.request(0, 0)
		f.loseContracts(2, 1)
		sent = f.request(2, 2)
		f.requireWrites(f.contracts[2], 0, 300*time.Millisecond)
		f.requireWrites(sent, 0, 440*time.Millisecond, 2*time.Second)
	})
}

// Two messages are lost, and the copy of the first is answered. Without the copy no
// answer would have come yet, so it gives the second no more time: besides its own copy
// that one is written at each time it was before the fix. Also if another connection
// joins meanwhile.
func TestEarlyResendPostponesNothing(t *testing.T) {
	requireSecond := func(join TransportType) {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newEarlyResendFixture(t, 140*time.Millisecond)
			f.rest()
			first := f.sendOn(0, 1)
			second := f.sendOn(0, 4)
			time.Sleep(100 * time.Millisecond)
			if join != TransportTypeH1 {
				f.addCarrier(join)
			}
			time.Sleep(20 * time.Second)
			f.requireWrites(first, 0, 300*time.Millisecond)
			f.requireWrites(second, 0, 440*time.Millisecond, 2*time.Second, 6*time.Second, 14*time.Second)
		})
	}
	requireSecond(TransportTypeH1)
	requireSecond(TransportTypeH3)
	requireSecond(TransportTypeP2p)
}

// The same if a message in between arrived. The exit held it until the copy came, and
// answers for that one. Its first answer gave the lane a round trip, which sets the
// intervals after the last one's own first time, as without the copy.
func TestEarlyResendPostponesNothingBehindAHeldMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.rest()
		first := f.sendOn(0, 1)
		f.sendOn(0, 0)
		last := f.sendOn(0, 4)
		time.Sleep(20 * time.Second)
		f.requireWrites(first, 0, 300*time.Millisecond)
		f.requireWrites(last, 0, 440*time.Millisecond, 2*time.Second, 2600*time.Millisecond, 3800*time.Millisecond)
	})
}

// The same if the first message arrived and only its answer was lost. The copy makes the
// exit answer again, with the tag of the first write. The exit tells how long it had the
// message, so this is not taken for a slow answer. A message in between arrived as well,
// and the answer is for that one.
func TestEarlyResendPostponesNothingAfterALostAnswer(t *testing.T) {
	for _, between := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newEarlyResendFixture(t, 140*time.Millisecond)
			f.rest()
			until := time.Now().Add(300 * time.Millisecond)
			f.loseAnswers(func() bool { return time.Now().Before(until) })
			first := f.sendOn(0, 0)
			if between {
				f.sendOn(0, 0)
			}
			second := f.sendOn(0, 4)
			time.Sleep(200 * time.Millisecond)
			f.setRoundTrip(160 * time.Millisecond)
			time.Sleep(20 * time.Second)
			f.requireWrites(first, 0, 300*time.Millisecond)
			f.requireWrites(second, 0, 460*time.Millisecond, 2*time.Second, 6*time.Second, 14*time.Second)
		})
	}
}

// Nothing on a rested lane could be measured, because each of its messages was lost once.
// Another lane's last answer took long. So the next message has its extra copy only after
// its own time and that of the message behind it were put off once, for the answer before
// them. The answer to the copy does not put that one off again.
func TestEarlyResendPostponesNothingASecondTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.rest()
		f.request(1, 0)
		f.requireWrites(f.sendOn(0, 1), 0)
		time.Sleep(310 * time.Millisecond)
		before := f.sendOn(0, 2)
		time.Sleep(2200 * time.Millisecond)
		f.requireWrites(before, 0, 300*time.Millisecond, 2*time.Second)
		first := f.sendOn(0, 1)
		second := f.sendOn(0, 2)
		last := f.sendOn(1, 2)
		time.Sleep(20 * time.Second)
		f.requireWrites(last, 0, 300*time.Millisecond, 900*time.Millisecond)
		f.requireWrites(first, 0, 2080*time.Millisecond)
		f.requireWrites(second, 0, 2220*time.Millisecond, 4*time.Second)
	})
}

// The contract of a new lane and the first requests are lost, and all but the last arrive
// with their extra copies. The last one is lost again and again. Its own timer writes it
// at the times it had before the fix, and none of the copies makes an interval longer or
// shorter. If the first request's copy is lost too, its own answer counts as before.
func TestEarlyResendKeepsTheIntervals(t *testing.T) {
	requireWrites := func(lane uint32, lostFirst int, lostSecond int, wantFirst []time.Duration, wantSecond []time.Duration) {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newEarlyResendFixture(t, 140*time.Millisecond)
			if lane == 0 {
				f.rest()
			} else {
				f.loseContracts(lane, 1)
			}
			first := f.sendOn(lane, lostFirst)
			second := f.sendOn(lane, lostSecond)
			time.Sleep(20 * time.Second)
			f.requireWrites(first, wantFirst...)
			f.requireWrites(second, wantSecond...)
		})
	}
	ms := time.Millisecond
	requireWrites(0, 1, 4, []time.Duration{0, 300 * ms}, []time.Duration{0, 440 * ms, 2000 * ms, 6000 * ms, 14000 * ms})
	requireWrites(1, 1, 4, []time.Duration{0, 440 * ms}, []time.Duration{0, 580 * ms, 2000 * ms, 6000 * ms, 14000 * ms})
	requireWrites(0, 2, 2, []time.Duration{0, 300 * ms, 2000 * ms}, []time.Duration{0, 2000 * ms, 4140 * ms})
}

// The path became slower, or the other side's app takes long, so the first message has an
// extra copy that was not needed. The answer to its first write counts as without the
// copy: it gives the lost message behind it more time once, and that one is written at the
// times it has without extra copies, after a rest and on a new lane.
func TestEarlyResendKeepsTheTimesAfterASlowAnswer(t *testing.T) {
	for _, slow := range []struct{ roundTrip, handleTime time.Duration }{
		{roundTrip: 400 * time.Millisecond},
		{roundTrip: 900 * time.Millisecond},
		{roundTrip: 1200 * time.Millisecond},
		{roundTrip: 140 * time.Millisecond, handleTime: 250 * time.Millisecond},
		{roundTrip: 140 * time.Millisecond, handleTime: 350 * time.Millisecond},
		{roundTrip: 140 * time.Millisecond, handleTime: 500 * time.Millisecond},
		{roundTrip: 140 * time.Millisecond, handleTime: time.Second},
	} {
		for lane := range uint32(2) {
			var before *earlyResendFixture
			for _, configure := range [][]func(bool, *ClientSettings){{withoutEarlyResend}, nil} {
				synctest.Test(t, func(t *testing.T) {
					assertMessagePoolOwnership(t)
					f := newEarlyResendFixture(t, 140*time.Millisecond, configure...)
					f.rest()
					f.setRoundTrip(slow.roundTrip)
					f.setHandleTime(slow.handleTime)
					f.expectWritesOf(before)
					f.sendOn(lane, 0)
					f.sendOn(lane, 5)
					time.Sleep(50 * time.Second)
					if before != nil && f.requireWritesAsBefore(fmt.Sprint(slow)) == 0 {
						t.Fatal("no message had an extra copy")
					}
					before = f
				})
			}
		}
	}
}

// Every extra copy in random walks is lost, so nothing else may differ: each message is
// written at the times it has without them. In every other pair of walks some answers are
// lost too.
func TestEarlyResendKeepsTheTimesOfRandomWalks(t *testing.T) {
	extra := 0
	for seed := range int64(100) {
		var before *earlyResendFixture
		for _, configure := range [][]func(bool, *ClientSettings){{withoutEarlyResend}, nil} {
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				f := newEarlyResendFixture(t, 140*time.Millisecond, configure...)
				f.expectWritesOf(before)
				if seed%4 < 2 {
					f.loseAnswers(func() bool {
						return rand.New(rand.NewSource(seed+time.Now().UnixNano())).Intn(4) == 0
					})
				}
				f.walk(seed)
				if before != nil {
					extra += f.requireWritesAsBefore(fmt.Sprintf("walk %d", seed))
				}
				before = f
			})
		}
	}
	if extra < 100 {
		t.Fatalf("the walks had only %d extra copies", extra)
	}
}

// Random messages on three lanes and random losses, with and without the extra copies.
// The same writes are lost on both sides, counted for each message. The round trip and
// the network change, and the sender moves to other connections.
//
// A few messages arrive later with the copies: once one came sooner, the answers that
// time those behind it come at other times. Far more messages arrive sooner.
func TestEarlyResendAgainstRandomLosses(t *testing.T) {
	sooner, later := 0, 0
	for seed := range int64(100) {
		var arrivals [2][]time.Duration
		for side, configure := range [][]func(bool, *ClientSettings){{withoutEarlyResend}, {}} {
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				arrivals[side] = newEarlyResendFixture(t, 140*time.Millisecond, configure...).walk(seed)
			})
		}
		for number, before := range arrivals[0] {
			after := arrivals[1][number]
			if before == 0 || after == 0 {
				t.Errorf("walk %d: message %d did not arrive", seed, number)
			} else if after+earlyResendTestTick < before {
				sooner++
			} else if before+earlyResendTestTick < after {
				later++
				t.Logf("walk %d: message %d arrived %s later", seed, number, after-before)
			}
		}
	}
	if sooner == 0 || sooner < 10*later {
		t.Fatalf("%d messages arrived sooner and %d later", sooner, later)
	}
	t.Logf("%d messages arrived sooner and %d later", sooner, later)
}

// Two arrivals closer than this are the same: the answers are collected so long.
const earlyResendTestTick = 2 * defaultAckCompressTimeout

// Returns when each message arrived.
func (self *earlyResendFixture) walk(seed int64) []time.Duration {
	random := rand.New(rand.NewSource(seed))
	pick := func(milliseconds ...time.Duration) time.Duration {
		return milliseconds[random.Intn(len(milliseconds))] * time.Millisecond
	}
	loss := []float64{0.1, 0.3, 0.5}[random.Intn(3)]
	lost := func() int {
		count := 0
		for count < 4 && random.Float64() < loss {
			count++
		}
		return count
	}
	for lane := range uint32(3) {
		self.loseContracts(lane, lost())
	}
	for range 4 {
		if random.Intn(3) == 0 {
			// no answer comes at the moment a message is due
			self.setRoundTrip(pick(43, 141, 253, 407, 911))
		}
		if random.Intn(8) == 0 {
			self.changeNetwork()
		}
		// far from the times after which a lane forgets its round trip, or closes
		time.Sleep(pick(75000, 75000, 10000, 5000))
		for range 1 + random.Intn(5) {
			if random.Intn(8) == 0 {
				// only one at a time: among several the sender chooses at random
				self.setCarrier([]TransportType{TransportTypeH1, TransportTypeH1, TransportTypeH3, TransportTypeP2p}[random.Intn(4)])
			}
			self.sendOn(uint32(random.Intn(3)), lost())
			// no two messages are due at the same moment
			time.Sleep(pick(0, 0, 20, 100, 350, 700, 1500) + time.Duration(1+random.Intn(9999))*time.Microsecond)
		}
	}
	time.Sleep(2 * time.Minute)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	arrivals := []time.Duration{}
	for _, sent := range self.messages {
		arrivals = append(arrivals, sent.arrivedAt)
	}
	return arrivals
}

// The first message after a rest is answered and the second, already under way, is
// lost. Nothing follows it that could show the loss.
func TestEarlyResendOfTheNextMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.rest()
		first := f.sendOn(0, 0)
		time.Sleep(50 * time.Millisecond)
		second := f.sendOn(0, 1)
		time.Sleep(20 * time.Second)
		f.requireWrites(first, 0)
		f.requireWrites(second, 0, 300*time.Millisecond)
	})
}

// The first requests of a page are lost together. Each is written once more as soon as
// the one before it has arrived, and not at its own time.
func TestEarlyResendOfEachMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.rest()
		var sent []*earlyResendMessage
		for range 3 {
			sent = append(sent, f.sendOn(0, 1))
		}
		time.Sleep(20 * time.Second)
		for index, at := range []time.Duration{300 * time.Millisecond, 440 * time.Millisecond, 580 * time.Millisecond} {
			f.requireWrites(sent[index], 0, at)
		}
	})
}

// The first message is lost, and its copy too. It has no second copy: after that it is
// written at the times it was before the fix.
func TestEarlyResendWritesOneCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.rest()
		f.requireWrites(f.request(0, 3), 0, 300*time.Millisecond, 2*time.Second, 6*time.Second)
	})
}

// The answer to an extra copy shows no round trip to a lane that is paced. The answer to
// the first write does, though a copy was written since.
func TestEarlyResendAnswerIsNoRoundTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		requireRoundTrip := func(lost int, want time.Duration) {
			t.Helper()
			f.rest()
			f.sendOn(0, lost)
			sequence := f.sendSequence()
			service := sequence.windowPacer.service
			func() {
				sequence.resendQueue.stateLock.Lock()
				defer sequence.resendQueue.stateLock.Unlock()
				sequence.sendItems[0].pacingByteCount = 1
			}()
			time.Sleep(time.Second)
			synctest.Wait()
			service.stateLock.Lock()
			defer service.stateLock.Unlock()
			if service.latestRoundTrip.Round(10*time.Millisecond) != want {
				t.Fatalf("the lane took %s for the round trip; want %s", service.latestRoundTrip, want)
			}
		}
		requireRoundTrip(0, 140*time.Millisecond)
		f.setRoundTrip(200 * time.Millisecond)
		requireRoundTrip(1, 140*time.Millisecond)
		f.setRoundTrip(900 * time.Millisecond)
		requireRoundTrip(0, 900*time.Millisecond)
	})
}

// A message is written just before the extra copy of the lost one in front of it. Its
// answer is its first, and gives the lane a round trip as without the copy: the next lost
// message is not written by the times of a lane that has none.
func TestEarlyResendKeepsTheRoundTripOfANeighbour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.rest()
		first := f.sendOn(0, 1)
		time.Sleep(290 * time.Millisecond)
		f.sendOn(0, 0)
		time.Sleep(time.Second)
		f.requireWrites(first, 0, 300*time.Millisecond)
		f.requireWrites(f.request(0, 3), 0, 300*time.Millisecond, 900*time.Millisecond, 2100*time.Millisecond)
	})
}

// The first message arrives with its extra copy, but the answer is lost. The one to a
// message written since ends both. It postpones nothing either, and it is the answer
// that shows how long one takes.
func TestEarlyResendPostponesNothingAfterTheCopysLostAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		sendFirst := func(until time.Duration) {
			f.request(0, 0)
			f.rest()
			start := time.Now()
			f.loseAnswers(func() bool { return time.Since(start) < 400*time.Millisecond })
			first := f.sendOn(0, 1)
			time.Sleep(until)
			f.requireWrites(first, 0, 300*time.Millisecond)
			f.sendOn(0, 0)
		}
		sendFirst(350 * time.Millisecond)
		last := f.sendOn(0, 4)
		time.Sleep(20 * time.Second)
		f.requireWrites(last, 0, 300*time.Millisecond, 2*time.Second, 2600*time.Millisecond, 3800*time.Millisecond)
		sendFirst(800 * time.Millisecond)
		f.rest()
		f.requireWrites(f.request(0, 1), 0, 300*time.Millisecond)
	})
}

// During the rest the round trip became longer than the last answer took. That costs
// one copy that was not needed. The answer shows it, so the next first message is
// written at the times it had before the fix, and a shorter round trip counts again
// with its first answer.
func TestEarlyResendLearnsALongerRoundTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 70*time.Millisecond)
		f.rest()
		f.setRoundTrip(time.Second)
		f.requireWrites(f.request(0, 0), 0, 300*time.Millisecond)
		f.rest()
		f.requireWrites(f.request(0, 0), 0)
		f.rest()
		f.setRoundTrip(70 * time.Millisecond)
		f.requireWrites(f.request(0, 0), 0)
		f.rest()
		f.requireWrites(f.request(0, 1), 0, 300*time.Millisecond)
	})
}

func TestEarlyResendLearnsARoundTripLongerThanTheTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 70*time.Millisecond)
		f.rest()
		f.setRoundTrip(3 * time.Second)
		f.requireWrites(f.request(0, 0), 0, 300*time.Millisecond, 2*time.Second)
		f.rest()
		f.requireWrites(f.request(0, 0), 0, 2*time.Second)
	})
}

// A lane with a round trip of its own keeps its own time, though another lane's last
// answer was faster.
func TestEarlyResendNotOnAMeasuredLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 500*time.Millisecond)
		f.requireWrites(f.request(1, 0), 0)
		f.setRoundTrip(100 * time.Millisecond)
		f.requireWrites(f.request(0, 0), 0)
		f.requireWrites(f.request(1, 1), 0, time.Second)
	})
}

// Later messages arrived, so the loss of the first is known and it was written again.
func TestEarlyResendNotAfterAnotherCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 200*time.Millisecond)
		f.rest()
		first := f.sendOn(0, 2)
		for range 6 {
			time.Sleep(10 * time.Millisecond)
			f.sendOn(0, 0)
		}
		time.Sleep(20 * time.Second)
		f.requireWrites(first, 0, 230*time.Millisecond, 630*time.Millisecond)
	})
}

// The network changed since the last answer, or before it. A message keeps its own times
// until the new path has answered one.
func TestEarlyResendNotAfterANetworkChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.rest()
		f.changeNetwork()
		f.requireWrites(f.request(0, 1), 0, 2*time.Second)
		f.sendOn(0, 0)
		time.Sleep(50 * time.Millisecond)
		f.changeNetwork()
		f.rest()
		f.requireWrites(f.request(0, 1), 0, 2*time.Second)
		f.request(0, 0)
		f.rest()
		f.requireWrites(f.request(0, 1), 0, 300*time.Millisecond)
	})
}

// The time a direct or an H3 connection takes does not stand for a relayed H1 one.
func TestEarlyResendNotByAnotherCarriersAnswer(t *testing.T) {
	for _, carrier := range []TransportType{TransportTypeP2p, TransportTypeH3} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newEarlyResendFixture(t, 40*time.Millisecond)
			// the new network has no H1 answer yet
			f.changeNetwork()
			f.setCarrier(carrier)
			f.requireWrites(f.request(0, 0), 0)
			f.setCarrier(TransportTypeH1)
			f.rest()
			f.requireWrites(f.request(0, 1), 0, 2*time.Second)
			f.request(0, 0)
			f.rest()
			f.requireWrites(f.request(0, 1), 0, 300*time.Millisecond)
		})
	}
}

// And the time of an H1 connection does not stand for a direct or an H3 one.
func TestEarlyResendNotOnAnotherCarrier(t *testing.T) {
	for _, carrier := range []TransportType{TransportTypeP2p, TransportTypeH3} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newEarlyResendFixture(t, 140*time.Millisecond)
			f.rest()
			f.setCarrier(carrier)
			f.requireWrites(f.request(0, 1), 0, 2*time.Second)
		})
	}
}

// The other side had no room for the message and asks for it while the extra copy is on
// its way. That copy is what it asks for. Only if it is lost too the message is written
// for the ask, when the copy's answer would have been there, or at its own time if that
// comes first.
func TestEarlyResendNotAgainForAnAsk(t *testing.T) {
	for _, ask := range []struct {
		roundTrip time.Duration
		at        time.Duration
		lost      int
		writes    []time.Duration
	}{
		{roundTrip: 140 * time.Millisecond, at: 320 * time.Millisecond, lost: 1, writes: []time.Duration{0, 300 * time.Millisecond}},
		{roundTrip: 140 * time.Millisecond, at: 320 * time.Millisecond, lost: 2, writes: []time.Duration{0, 300 * time.Millisecond, 600 * time.Millisecond}},
		{roundTrip: 140 * time.Millisecond, at: 700 * time.Millisecond, lost: 2, writes: []time.Duration{0, 300 * time.Millisecond, 700 * time.Millisecond}},
		{roundTrip: 140 * time.Millisecond, at: 200 * time.Millisecond, lost: 1, writes: []time.Duration{0, 200 * time.Millisecond}},
		{roundTrip: 800 * time.Millisecond, at: 1700 * time.Millisecond, lost: 2, writes: []time.Duration{0, 1600 * time.Millisecond, 2 * time.Second}},
	} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newEarlyResendFixture(t, ask.roundTrip)
			f.rest()
			sent := f.sendOn(0, ask.lost)
			time.Sleep(ask.at)
			synctest.Wait()
			f.answerTheOldest(true)
			time.Sleep(20 * time.Second)
			f.requireWrites(sent, ask.writes...)
		})
	}
}

// The other side has not answered yet, so nothing shows how long an answer takes, or
// whether it tells how long it kept a message.
func TestEarlyResendNotBeforeTheFirstAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := startEarlyResendFixture(newUnusedFifoRepairRoundFixture(t, withEarlyResend), 140*time.Millisecond)
		f.loseContracts(0, 1)
		sent := f.request(0, 1)
		f.requireWrites(f.contracts[0], 0, 2*time.Second)
		f.requireWrites(sent, 0, 2*time.Second)
		f.request(0, 0)
		f.rest()
		f.requireWrites(f.request(0, 1), 0, 300*time.Millisecond)
	})
}

// A request after a rest is lost. With the default settings it is written again only at its
// own time, as with extra copies turned off.
func TestEarlyResendNotByDefault(t *testing.T) {
	for _, mode := range []struct {
		configure []func(bool, *ClientSettings)
		again     time.Duration
	}{
		{configure: []func(bool, *ClientSettings){withEarlyResend}, again: 300 * time.Millisecond},
		{configure: []func(bool, *ClientSettings){withoutEarlyResend}, again: 2 * time.Second},
		{again: 2 * time.Second},
	} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := restEarlyResendFixture(startEarlyResendFixture(newFifoRepairRoundFixture(t, mode.configure...), 140*time.Millisecond))
			f.rest()
			f.requireWrites(f.request(0, 1), 0, mode.again)
		})
	}
}

// The contract and the request of a new lane are lost, and extra copies are turned off, the
// lane is paced, or it takes its silence as one event of the whole lane and writes only
// the oldest message, so the request waits for the contract.
func TestEarlyResendNotWhenOff(t *testing.T) {
	paced := func(receiver bool, settings *ClientSettings) {
		settings.SendBufferSettings.ApplicationPacing = true
	}
	laneProven := func(receiver bool, settings *ClientSettings) {
		settings.SendBufferSettings.ReliableLaneProvenRecovery = true
	}
	for _, mode := range []struct {
		configure func(bool, *ClientSettings)
		again     time.Duration
	}{
		{configure: withoutEarlyResend, again: 2 * time.Second},
		{configure: paced, again: 2 * time.Second},
		{configure: laneProven, again: 4140 * time.Millisecond},
	} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newEarlyResendFixture(t, 140*time.Millisecond, mode.configure)
			f.loseContracts(1, 1)
			sent := f.request(1, 1)
			f.requireWrites(f.contracts[1], 0, 2*time.Second)
			f.requireWrites(sent, 0, mode.again)
		})
	}
}

// An exit of an earlier version doesn't tell how long it kept a message. An extra copy
// that it answers because its first answer was lost looked like a longer round trip, and
// a message lost behind that one waited longer than before. So it gets none.
func TestEarlyResendNotWithoutAckTiming(t *testing.T) {
	var before [2][]time.Duration
	for _, configure := range [][]func(bool, *ClientSettings){{withoutAckTiming, withoutEarlyResend}, {withoutAckTiming}} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newEarlyResendFixture(t, 407*time.Millisecond, configure...)
			f.rest()
			f.sendOn(0, 0)
			time.Sleep(350 * time.Millisecond)
			loseFrom := time.Now()
			f.loseAnswers(func() bool { return time.Since(loseFrom) < 500*time.Millisecond })
			first := f.sendOn(0, 0)
			second := f.sendOn(0, 1)
			time.Sleep(20 * time.Second)
			for index, sent := range []*earlyResendMessage{first, second} {
				if len(before[index]) == 0 {
					before[index] = f.writesOf(sent)
				}
				f.requireWrites(sent, before[index]...)
			}
		})
	}
	if len(before[0]) < 2 || len(before[1]) < 2 {
		t.Fatalf("premise: both messages are written again, at %v", before)
	}
}

// The exit goes back to an earlier version. After its first answer it gets no more extra
// copies.
func TestEarlyResendNotAfterAnAnswerWithoutTiming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.rest()
		withoutAckTiming(true, f.receiver.settings)
		f.requireWrites(f.request(1, 0), 0)
		f.requireWrites(f.request(0, 1), 0, 2*time.Second)
	})
}

// The exit's answer is lost, and it repeats it for its window. That one doesn't tell how
// long it kept the message, but others still do.
func TestEarlyResendAfterAWindowUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.rest()
		f.loseAnswers(func() bool { return true })
		f.sendOn(0, 0)
		time.Sleep(200 * time.Millisecond)
		f.answerTheOldest(false)
		f.loseAnswers(nil)
		f.rest()
		f.requireWrites(f.request(0, 1), 0, 300*time.Millisecond)
	})
}

// The message's own timer would write it soon after the copy.
func TestEarlyResendNotShortlyBeforeTheOwnTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 800*time.Millisecond)
		f.rest()
		f.requireWrites(f.request(0, 1), 0, 1600*time.Millisecond, 2*time.Second)
		f.setRoundTrip(900 * time.Millisecond)
		f.request(0, 0)
		f.rest()
		f.requireWrites(f.request(0, 1), 0, 2*time.Second)
	})
}

// The sender has no memory left for the copy. The message has its own time, and the copy
// that isn't made keeps no memory.
func TestEarlyResendNotWithoutMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond, func(receiver bool, settings *ClientSettings) {
			settings.SendBufferSettings.ResendQueueRetainedByteAccounting = true
		})
		requireWrites := func(taken func(available ByteCount) ByteCount, want ...time.Duration) {
			f.rest()
			budget := f.sendSequence().resendQueue.budget
			free := budget.Available()
			sent := f.sendOn(0, 1)
			byteCount := taken(budget.Available())
			budget.Reserve(byteCount)
			time.Sleep(20 * time.Second)
			f.requireWrites(sent, want...)
			budget.Release(byteCount)
			if available := budget.Available(); available != free {
				t.Fatalf("the sender has %d bytes left; want %d", available, free)
			}
		}
		requireWrites(func(available ByteCount) ByteCount { return available }, 0, 2*time.Second)
		f.request(0, 0)
		requireWrites(func(ByteCount) ByteCount { return 0 }, 0, 300*time.Millisecond)
	})
}

// The connection takes nothing until the message is due at its own time. An extra copy
// would only double it then.
func TestEarlyResendNotAfterTheOwnTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newEarlyResendFixture(t, 140*time.Millisecond)
		f.rest()
		first := f.sendOn(0, 2)
		time.Sleep(100 * time.Millisecond)
		f.hold <- 2400 * time.Millisecond
		f.sendOn(0, 2)
		time.Sleep(20 * time.Second)
		f.requireWrites(first, 0, 2500*time.Millisecond, 6500*time.Millisecond)
	})
}
