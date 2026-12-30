package connect

import (
	"bytes"
	"fmt"
	"maps"
	"math"
	"math/big"
	mathrand "math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// Varints one after the other, as Ack.held has its ranges.
func varints(numbers ...uint64) (b []byte) {
	for _, number := range numbers {
		b = protowire.AppendVarint(b, number)
	}
	return
}

func varintsOf(t *testing.T, b []byte) (numbers []uint64) {
	t.Helper()
	for len(b) != 0 {
		number, n := protowire.ConsumeVarint(b)
		if n < 0 {
			t.Fatalf("%x is no list of varints", b)
		}
		numbers, b = append(numbers, number), b[n:]
	}
	return
}

func (self sequenceRanges) encoded() (b []byte) {
	next := uint64(0)
	for _, one := range self {
		b = append(b, varints(one.first-next, one.last-one.first+1)...)
		next = one.last + 1
	}
	return
}

func (self sequenceRanges) numbers() (numbers []uint64) {
	for _, one := range self {
		for number := one.first; number <= one.last; number++ {
			numbers = append(numbers, number)
		}
	}
	return
}

func (self sequenceRanges) without(other sequenceRanges) sequenceRanges {
	rest := slices.Clone(self)
	for _, one := range other {
		for number := one.first; number <= one.last; number++ {
			rest = rest.remove(number)
		}
	}
	return rest
}

// Ack.held with its ranges decoded.
type readHeldMessages struct {
	heldMessages
	ranges sequenceRanges
}

func (self *readHeldMessages) numbers() []uint64 {
	return self.ranges.numbers()
}

func readHeld(t *testing.T, held heldMessages) *readHeldMessages {
	t.Helper()
	read, next := &readHeldMessages{heldMessages: held}, uint64(0)
	numbers := varintsOf(t, held.ranges)
	if len(numbers)%2 != 0 {
		t.Fatalf("the ranges are %v", numbers)
	}
	for pair := range slices.Chunk(numbers, 2) {
		if pair[0] == 0 && next != 0 || pair[1] == 0 {
			t.Fatalf("the ranges are %v", numbers)
		}
		read.ranges = append(read.ranges, sequenceRange{first: next + pair[0], last: next + pair[0] + pair[1] - 1})
		next += pair[0] + pair[1]
	}
	return read
}

func heldMessagesOf(t *testing.T, ack *protocol.Ack) *readHeldMessages {
	t.Helper()
	held := ack.GetHeld()
	if held == nil {
		t.Fatalf("%+v does not tell what is held", ack)
	}
	return readHeld(t, heldMessages{receiver: held.Receiver, order: held.Order, arrival: held.GetArrival(),
		arrivalSet: held.Arrival != nil, ranges: held.Ranges, more: held.More})
}

// Runs a case with a receiver that answers each held message on its own, as one does that
// predates Pack.grouped_ack, and with one that names all that it holds each time.
func withBothAckForms(t *testing.T, run func(t *testing.T, grouped bool)) {
	t.Helper()
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprintf("grouped=%t", grouped), func(t *testing.T) { run(t, grouped) })
	}
}

// Whether the acknowledgement says, in either form, that this message is held beyond a
// missing one: on its own it is selective and is the message's, and a grouped one names it.
func ackHolds(t *testing.T, ack *protocol.Ack, pack *protocol.Pack) bool {
	t.Helper()
	if ack.Held != nil {
		return heldMessagesOf(t, ack).ranges.contains(pack.SequenceNumber)
	}
	return ack.Selective && slices.Equal(ack.MessageId, pack.MessageId)
}

// What a message brings that is refused, or kept without a promise. From a receiver that
// answers each held message on its own that is nothing. One that names all that it holds says
// once that this one came, and names what it had promised before (takePromiseless).
func (self *windowRoundFixture) wantNoPromise(grouped bool, frame *windowRoundFrame, held ...uint64) {
	self.t.Helper()
	synctest.Wait()
	if len(self.receiverOut) != 0 {
		self.t.Fatalf("message %d has no promise, and is answered with %+v", frame.pack.SequenceNumber, self.take(self.receiverOut).ack)
	}
	answers := 0
	for _, ack := range self.promiseless {
		if *ack.Held.Arrival != frame.pack.SequenceNumber {
			continue
		}
		answers++
		if got := heldMessagesOf(self.t, ack); !slices.Equal(got.numbers(), held) {
			self.t.Fatalf("message %d has no promise beside %v, and is answered with %+v", frame.pack.SequenceNumber, held, ack)
		}
	}
	if self.promiseless = nil; grouped != (answers == 1) || 1 < answers {
		self.t.Fatalf("message %d has %d answers without a promise", frame.pack.SequenceNumber, answers)
	}
}

// The one acknowledgement of the next turn. It names the newest message through which
// nothing is missing, and exactly the held ones.
func (self *windowRoundFixture) wantGroupedAck(through *windowRoundFrame, held ...uint64) *protocol.Ack {
	self.t.Helper()
	acks := self.turnAcks()
	if len(acks) != 1 {
		self.t.Fatalf("%d acknowledgements, not one", len(acks))
	}
	ack := acks[0].ack
	got := heldMessagesOf(self.t, ack)
	if !slices.Equal(ack.MessageId, through.pack.MessageId) || ack.Selective ||
		!slices.Equal(got.numbers(), held) {
		self.t.Fatalf("the acknowledgement names %+v and %v, not message %d and %v", ack, got.numbers(), through.pack.SequenceNumber, held)
	}
	return ack
}

// Several messages beyond a missing one have one answer. The next names them again, and one
// that the head has passed no more.
func TestGroupedAckNamesAllThatIsHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAckOrderFixture(t, nil, nil)
		opening := f.heldFrames[0]
		missing := f.write(1)
		second, third, fourth, fifth := f.write(1), f.write(1), f.write(1), f.write(1)
		// the first after a pause is answered at once, and what follows it in one turn
		f.forward(second, f.receiverIn)
		f.drop(f.take(f.receiverOut))
		f.forward(third, f.receiverIn)
		f.forward(fifth, f.receiverIn)
		f.wantGroupedAck(opening, 2, 3, 5)
		f.forward(missing, f.receiverIn)
		f.wantGroupedAck(third, 5)
		f.forward(fourth, f.receiverIn)
		f.wantGroupedAck(fifth)
	})
}

// A message that finds no room has the same answer: all that arrived, and that this one
// came. It returns no tag, for nothing measures a round trip then.
func TestGroupedAckAnswersAMessageThatFindsNoRoom(t *testing.T) {
	const payloadByteCount = 1024
	synctest.Test(t, func(t *testing.T) {
		f := newAckOrderFixture(t, nil, func(settings *ReceiveBufferSettings) {
			settings.ReceiveHoldPolicy = ReceiveHoldRefuse
			settings.ReceiveQueueMaxByteCount = 3 * payloadByteCount
		})
		opening := f.heldFrames[0]
		f.drop(f.write(1))
		f.forward(f.write(1), f.receiverIn)
		if ack := f.wantGroupedAck(opening, 2); ack.GetHeld().GetArrival() != 2 || ack.Tag == nil {
			t.Errorf("message 2 is held and answered with %+v", ack)
		}
		drops := f.receiver.ReceiveStats().ReceiveQueueDropCount
		f.forward(f.write(4*payloadByteCount), f.receiverIn)
		if refused := f.receiver.ReceiveStats().ReceiveQueueDropCount - drops; refused != 1 {
			t.Fatalf("premise: %d messages refused", refused)
		}
		if ack := f.wantGroupedAck(opening, 2); ack.GetHeld().GetArrival() != 3 || ack.Tag != nil {
			t.Errorf("message 3 found no room and is answered with %+v", ack)
		}
	})
}

// The room for what waits for its turn at the receiver is shared, and others can use all of it.
func TestGroupedAckAnswersAMessageThatFindsNoSharedRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shared := NewTransferMemoryBudget(mib(1))
		f := newAckOrderFixture(t, nil, func(settings *ReceiveBufferSettings) {
			settings.PackQueueBudget = shared
		})
		opening := f.heldFrames[0]
		f.drop(f.write(1))
		others := shared.Available()
		if !shared.TryReserve(others) {
			t.Fatal("premise: others cannot use the shared room")
		}
		defer shared.Release(others)
		f.forward(f.write(1), f.receiverIn)
		if ack := f.wantGroupedAck(opening); ack.Held.GetArrival() != 2 || ack.Tag != nil {
			t.Errorf("message 2 found no room and is answered with %+v", ack)
		}
	})
}

// One that finds no room beside one that is held leaves the answer to that one as it is. The
// tag of that is a round trip, and shows that the receiver still takes messages.
func TestGroupedAckOfAHeldMessageKeepsItsTag(t *testing.T) {
	const payloadByteCount = 1024
	synctest.Test(t, func(t *testing.T) {
		f := newAckOrderFixture(t, nil, func(settings *ReceiveBufferSettings) {
			settings.ReceiveHoldPolicy = ReceiveHoldRefuse
			settings.ReceiveQueueMaxByteCount = 3 * payloadByteCount
		})
		opening := f.heldFrames[0]
		f.drop(f.write(1))
		f.forward(f.write(1), f.receiverIn)
		f.drop(f.take(f.receiverOut))
		f.forward(f.write(1), f.receiverIn)
		f.forward(f.write(4*payloadByteCount), f.receiverIn)
		if ack := f.wantGroupedAck(opening, 2, 3); ack.Held.GetArrival() != 3 || ack.Tag == nil {
			t.Errorf("message 3 is held, message 4 found no room, and the answer is %+v", ack)
		}
	})
}

// A message that is kept without a promise is answered, but not named as held: it can still
// have to go. So is a copy of it.
func TestGroupedAckAnswersAMessageKeptWithoutAPromise(t *testing.T) {
	for _, retained := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) { testGroupedAckWithoutAPromise(t, retained) })
	}
}

func testGroupedAckWithoutAPromise(t *testing.T, retained bool) {
	const payloadByteCount = 1024
	f := newAckOrderFixture(t, nil, func(settings *ReceiveBufferSettings) {
		settings.ReceiveHoldPolicy = ReceiveHoldCommittedPrefix
		settings.ReceiveQueueMaxByteCount = 8 * payloadByteCount
		if retained {
			settings.ReceiveQueueBudget = NewTransferMemoryBudget(mib(4))
			settings.ReceiveQueueRetainedByteAccounting = true
		}
	})
	opening := f.heldFrames[0]
	for range 4 {
		f.drop(f.write(payloadByteCount))
	}
	var promised []uint64
	kept := 0
	for range 6 {
		pack := f.write(payloadByteCount)
		again := &windowRoundFrame{bytes: MessagePoolShareReadOnly(pack.bytes), pack: pack.pack}
		f.heldFrames = append(f.heldFrames, again)
		number := pack.pack.SequenceNumber
		f.forward(pack, f.receiverIn)
		held := f.receiveSequence().receiveQueue.GetBySequenceNumber(number)
		if held == nil {
			t.Fatalf("premise: message %d is not kept", number)
		}
		if held.committed {
			promised = append(promised, number)
		} else {
			kept++
		}
		if ack := f.wantGroupedAck(opening, promised...); ack.Held.GetArrival() != number || (ack.Tag != nil) != held.committed {
			t.Errorf("message %d, promised %v, is answered with %+v", number, held.committed, ack)
		}
		if held.committed {
			f.drop(again)
			continue
		}
		f.forward(again, f.receiverIn)
		if ack := f.wantGroupedAck(opening, promised...); ack.Held.GetArrival() != number || ack.Tag != nil {
			t.Errorf("a copy of message %d, kept without a promise, is answered with %+v", number, ack)
		}
	}
	if len(promised) == 0 || kept == 0 {
		t.Fatalf("premise: %d messages are promised, and %d kept without a promise", len(promised), kept)
	}
}

// A copy of a message that is held is answered with its tag, like the message.
func TestGroupedAckAnswersACopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAckOrderFixture(t, nil, func(settings *ReceiveBufferSettings) {
			settings.ReceiveQueueBudget = NewTransferMemoryBudget(mib(4))
			settings.ReceiveQueueRetainedByteAccounting = true
		})
		f.drop(f.write(1))
		second := f.write(1)
		again := &windowRoundFrame{bytes: MessagePoolShareReadOnly(second.bytes), pack: second.pack}
		f.heldFrames = append(f.heldFrames, again)
		f.forward(second, f.receiverIn)
		synctest.Wait()
		held := f.receiveSequence().receiveQueue.GetBySequenceNumber(2)
		f.forward(again, f.receiverIn)
		acks := f.turnAcks()
		if held == nil || f.receiveSequence().receiveQueue.GetBySequenceNumber(2) != held {
			t.Fatal("premise: the message is not kept, or the copy took its place")
		}
		if len(acks) != 2 {
			t.Fatalf("premise: %d acknowledgements, not one at once and one after a turn", len(acks))
		}
		for _, one := range acks {
			if !slices.Equal(heldMessagesOf(t, one.ack).numbers(), []uint64{2}) || one.ack.Held.GetArrival() != 2 || one.ack.Tag == nil {
				t.Errorf("message 2 is held and answered with %+v", one.ack)
			}
		}
	})
}

// An acknowledgement that only tells a new window answers no message. It names what is held.
func TestGroupedAckOfANewWindow(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveWindowRootFixture(t)
		for slot := 1; slot <= 2; slot++ {
			if !f.send(slot, time.Second) {
				t.Fatal("premise: the sender refused a message inside the window")
			}
		}
		written := f.written()
		f.forward(written[1], f.receiverIn)
		f.takeAcknowledgements()
		f.root.SetTotalByteCount(receiveWindowRootByteCount / 2)
		acks := f.takeAcknowledgements()
		ack := acks[len(acks)-1].ack
		if window := ack.GetReceiveWindowByteCount(); len(acks) != 1 || window != receiveWindowRootHalfWindow {
			t.Fatalf("premise: %d acknowledgements, the last with a window of %d", len(acks), window)
		}
		held := heldMessagesOf(t, ack)
		if !slices.Equal(held.numbers(), []uint64{written[1].pack.SequenceNumber}) || held.arrivalSet || ack.Tag != nil {
			t.Errorf("a new window is told with %+v", ack)
		}
		f.drop(written[0])
	})
}

// A message that has to go again is no longer named, and the notice says so too.
func TestGroupedAckOfAMessageThatHasToGo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAckOrderFixture(t, nil, func(settings *ReceiveBufferSettings) {
			settings.ReceiveQueueMaxByteCount = 2 * 1024
			settings.ReceiveHoldPolicy = ReceiveHoldEvict
			settings.EvictionNotice = true
		})
		opening := f.heldFrames[0]
		f.drop(f.write(1024))
		second, third := f.write(1024), f.write(1024)
		f.forward(third, f.receiverIn)
		f.wantGroupedAck(opening, 3)
		f.forward(second, f.receiverIn)
		if evicted := f.receiver.ReceiveStats().ReceiveQueueEvictionCount; evicted != 1 {
			t.Fatalf("premise: %d messages had to go", evicted)
		}
		// the notice can go before message 2 has its answer, and then has an acknowledgement
		// of its own, that names message 2 if it is held by then
		acks, evicted := f.turnAcks(), []uint64(nil)
		for i, one := range acks {
			named := heldMessagesOf(t, one.ack).numbers()
			if one.ack.Selective || !slices.Equal(one.ack.MessageId, opening.pack.MessageId) ||
				!slices.Equal(named, []uint64{2}) && (i == len(acks)-1 || len(named) != 0) {
				t.Errorf("message 3 had to go, and acknowledgement %d of %d is %+v", i+1, len(acks), one.ack)
			}
			evicted = append(evicted, one.ack.EvictedSequenceNumbers...)
		}
		if len(acks) == 0 || 2 < len(acks) || !slices.Equal(evicted, []uint64{3}) {
			t.Errorf("message 3 had to go, and the notice in %d acknowledgements names %v", len(acks), evicted)
		}
	})
}

// A new head and a message that finds no room in the same turn have one answer, that of the
// head with its tag. The other message still gets there.
func TestGroupedAckNewHeadAndNoRoomInOneTurn(t *testing.T) {
	const payloadByteCount = 1024
	synctest.Test(t, func(t *testing.T) {
		f := newAckOrderFixture(t, nil, func(settings *ReceiveBufferSettings) {
			settings.ReceiveHoldPolicy = ReceiveHoldRefuse
			settings.ReceiveQueueMaxByteCount = 3 * payloadByteCount
		})
		missing, held, large, last := f.write(1), f.write(1), f.write(4*payloadByteCount), f.write(1)
		f.forward(held, f.receiverIn)
		f.wantGroupedAck(f.heldFrames[0], 2)
		// the first after a pause is answered at once
		f.forward(last, f.receiverIn)
		f.drop(f.take(f.receiverOut))
		drops := f.receiver.ReceiveStats().ReceiveQueueDropCount
		f.forward(large, f.receiverIn)
		if refused := f.receiver.ReceiveStats().ReceiveQueueDropCount - drops; refused != 1 {
			t.Fatalf("premise: %d messages refused", refused)
		}
		f.forward(missing, f.receiverIn)
		if ack := f.wantGroupedAck(held, 4); ack.Held.Arrival != nil || ack.Tag == nil {
			t.Errorf("the new head is answered with %+v", ack)
		}
		for range 600 {
			time.Sleep(5 * time.Millisecond)
			synctest.Wait()
			for len(f.senderOut) != 0 {
				f.forward(f.take(f.senderOut), f.receiverIn)
			}
			for len(f.receiverOut) != 0 {
				f.forward(f.take(f.receiverOut), f.senderIn)
			}
		}
		if f.deliveredCount != 5 || f.ackedCount != 5 {
			t.Errorf("%d of 5 messages delivered and %d acknowledged", f.deliveredCount, f.ackedCount)
		}
	})
}

// The answer goes out over the connection that the message came over if it has room, and
// otherwise over any other that has.
func TestGroupedAckTakesAnyConnectionWithRoom(t *testing.T) {
	kinds := []TransportType{TransportTypeH1, TransportTypeH3}
	for _, full := range kinds {
		for _, over := range kinds {
			synctest.Test(t, func(t *testing.T) {
				f := newAckOrderFixture(t, nil, nil)
				ins, outs := map[TransportType]Route{}, map[TransportType]Route{}
				for _, kind := range kinds {
					ins[kind], outs[kind] = make(Route, 8), make(Route, 8)
					f.receiver.RouteManager().UpdateTransport(NewSendGatewayTransportWithType(kind), []Route{outs[kind]})
					f.receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(kind), []Route{ins[kind]})
				}
				for len(f.receiverOut) < cap(f.receiverOut) {
					f.receiverOut <- MessagePoolGet(64)
				}
				for len(outs[full]) < cap(outs[full]) {
					outs[full] <- MessagePoolGet(64)
				}
				f.drop(f.write(1))
				f.forward(f.write(1), ins[over])
				time.Sleep(ackOrderTurn)
				synctest.Wait()
				open := TransportTypeH1
				if full == open {
					open = TransportTypeH3
				}
				if len(outs[open]) != 1 {
					t.Errorf("%v is full: the answer to a message over %v is not on the other connection", full, over)
				}
			})
		}
	}
}

// Two connections of one kind. One is dead and goes on accepting. The answers take both in
// turn, so the sender hears of each message after two of them at most. That is so as well on
// the fast lane that an H1 connection can have for them. A connection of another kind gets
// none while these have room.
func TestGroupedAckTakesConnectionsOfOneKindInTurn(t *testing.T) {
	for _, fast := range []bool{false, true} {
		for dead := range 2 {
			synctest.Test(t, func(t *testing.T) {
				f := newAckOrderFixture(t, nil, nil)
				manager := f.receiver.RouteManager()
				in, other := make(Route, 8), make(Route, 32)
				var outs, waiting []Route
				for range 2 {
					out := make(Route, 32)
					outs, waiting = append(outs, out), append(waiting, out)
					manager.UpdateTransport(NewSendGatewayTransportWithType(TransportTypeH1), []Route{out})
				}
				manager.UpdateTransport(NewSendGatewayTransportWithType(TransportTypeH3), []Route{other})
				manager.UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{in})
				if fast {
					for index, out := range outs {
						waiting[index] = make(Route, 32)
						registerH1AckPriorityRoute(out, waiting[index])
						defer unregisterH1AckPriorityRoute(out)
					}
				}
				for count := range 12 {
					f.forward(f.write(1), in)
					time.Sleep(ackOrderTurn)
					synctest.Wait()
					for len(waiting[1-dead]) != 0 {
						f.forward(f.take(waiting[1-dead]), f.senderIn)
					}
					synctest.Wait()
					if f.ackedCount < 1+count {
						t.Fatalf("connection %d is dead, fast lane %v: the sender heard of %d messages, not of the %d before the last",
							dead, fast, f.ackedCount-1, count)
					}
				}
				if len(waiting[dead]) == 0 || len(other) != 0 {
					t.Errorf("%d answers on the dead connection, %d on one of another kind", len(waiting[dead]), len(other))
				}
				for _, route := range append(waiting, other) {
					for len(route) != 0 {
						MessagePoolReturn(<-route)
					}
				}
			})
		}
	}
}

// The routes of one kind change places, also if one of another kind is between them.
func TestRoutesOfOneKindTakeTurns(t *testing.T) {
	first, between, second := make(Route), make(Route), make(Route)
	routes := []Route{first, between, second}
	snapshot := &routeSnapshot{routeTransportTypes: map[Route]TransportType{
		first: TransportTypeH1, between: TransportTypeH3, second: TransportTypeH1}}
	for turn, want := range [][]Route{{first, between, second}, {second, between, first}, {first, between, second}} {
		if got := snapshot.inTurn(routes, uint64(turn)); !slices.Equal(got, want) {
			t.Errorf("turn %d: the order is %v, not %v", turn, got, want)
		}
	}
	if !slices.Equal(routes, []Route{first, between, second}) {
		t.Error("the order that others read changed")
	}
}

// A sender that is told by hand what its receiver has.
type groupedAckSender struct {
	*windowRoundFixture
	receiver uint32
	order    uint64
	packs    []*windowRoundFrame
}

// The messages 0 through count-1 are on their way, and 0 is acknowledged.
func newGroupedAckSender(t *testing.T, count int, payloadByteCount int) *groupedAckSender {
	t.Helper()
	f := &groupedAckSender{windowRoundFixture: newAckOrderFixture(t, nil, nil), receiver: 7}
	f.packs = append(f.packs, f.heldFrames[0])
	for len(f.packs) < count {
		pack := f.write(payloadByteCount)
		f.drop(pack)
		f.packs = append(f.packs, pack)
	}
	return f
}

func (self *groupedAckSender) ack(through uint64, held ...uint64) *protocol.Ack {
	self.order++
	message, ranges := heldMessages{receiver: self.receiver, order: self.order}, sequenceRanges{}
	for _, number := range held {
		ranges = ranges.add(number)
	}
	message.ranges = ranges.encoded()
	return &protocol.Ack{MessageId: self.packs[through].pack.MessageId, SequenceId: self.packs[0].pack.SequenceId,
		CompactContractRecovery: true, Held: message.protocol()}
}

func (self *groupedAckSender) tell(ack *protocol.Ack) {
	self.t.Helper()
	path := sendTransferPath(self.windowRoundFixture.receiver.ClientId(), DestinationId(self.sender.ClientId()))
	frame, err := ProtoMarshal(&protocol.TransferFrame{TransferPath: path.ToProtobuf(), Ack: ack})
	if err != nil {
		self.t.Fatal(err)
	}
	self.senderIn <- frame
	synctest.Wait()
}

func (self *groupedAckSender) wantState(want string) {
	self.t.Helper()
	if state := self.senderState(); state != want {
		self.t.Errorf("the sender %s, but should be one that %s", state, want)
	}
}

// What is held counts although the acknowledgement's own message is gone at the sender.
func TestGroupedAckCountsWhenItsMessageIsRetired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 5, 1)
		f.tell(f.ack(0, 2, 4))
		f.wantState("keeps [1 2 3 4], of which [2 4] are held there")
	})
}

// An older acknowledgement takes back nothing and adds nothing. Its head still counts.
func TestGroupedAckOlderOneChangesNothingHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 8, 1)
		first, second := f.ack(0, 3, 6), f.ack(1, 6)
		f.tell(f.ack(0, 4, 5))
		f.tell(first)
		f.wantState("keeps [1 2 3 4 5 6 7], of which [4 5] are held there")
		f.tell(second)
		f.wantState("keeps [2 3 4 5 6 7], of which [4 5] are held there")
	})
}

// Numbers that the sender never used name nothing. A sum past the last number is no
// acknowledgement at all.
func TestGroupedAckOfUnknownMessages(t *testing.T) {
	defer time.AfterFunc(time.Minute, func() { panic("the sender looks for each number that is named") }).Stop()
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 4, 1)
		f.tell(f.ack(0, 3, 4, 900))
		f.wantState("keeps [1 2 3], of which [3] are held there")
		for _, ranges := range [][]uint64{{1}, {1, 0}, {1, 1, 0, 1}, {math.MaxUint64, 1}, {1, math.MaxUint64}, {1, 1, math.MaxUint64 - 1, 1}} {
			ack := f.ack(0, 2)
			ack.Held.Ranges = varints(ranges...)
			f.tell(ack)
			f.wantState("keeps [1 2 3], of which [3] are held there")
		}
		f.tell(f.ack(0, 2))
		f.wantState("keeps [1 2 3], of which [2] are held there")
	})
}

// A message that the newest acknowledgement no longer names is gone at the receiver, and is
// written again at once. So it is after a notice, and at the same pace: a receiver that
// lost everything it held gets it back like one that let go of each message.
func TestGroupedAckTakesBackWhatIsGoneAsANoticeDoes(t *testing.T) {
	const count = 60
	times := map[string][]time.Duration{}
	for _, how := range []string{"notice", "another receiver", "not named"} {
		synctest.Test(t, func(t *testing.T) {
			f := newGroupedAckSender(t, count, 1024)
			var all []uint64
			for number := uint64(2); number < count; number++ {
				all = append(all, number)
			}
			f.tell(f.ack(0, all...))
			f.writesWithin(ackOrderTurn)
			begin := time.Now()
			ack := f.ack(0)
			switch how {
			case "notice":
				ack = f.ack(0, all...)
				ack.EvictedSequenceNumbers = all
			case "another receiver":
				f.receiver, f.order = f.receiver+1, 0
				ack = f.ack(0)
			}
			f.tell(ack)
			written := map[uint64]bool{}
			for range 400 {
				for _, number := range f.writesWithin(5 * time.Millisecond) {
					if 2 <= number && !written[number] {
						written[number] = true
						times[how] = append(times[how], time.Since(begin))
					}
				}
			}
			if len(written) != len(all) {
				t.Errorf("%s: %d of %d messages are written again", how, len(written), len(all))
			}
		})
	}
	for _, how := range []string{"another receiver", "not named"} {
		if !slices.Equal(times[how], times["notice"]) {
			t.Errorf("%s: written again after %v, but after a notice at %v", how, times[how], times["notice"])
		}
	}
}

// An acknowledgement of the receiver before comes late. The next one of the new receiver
// puts it right.
func TestGroupedAckLateOneOfTheReceiverBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 6, 1)
		f.tell(f.ack(0, 2, 3))
		late := f.ack(0, 2, 3, 4)
		f.receiver, f.order = f.receiver+1, 0
		f.tell(f.ack(0, 5))
		f.wantState("keeps [1 2 3 4 5], of which [5] are held there")
		f.tell(late)
		f.tell(f.ack(0, 5))
		f.wantState("keeps [1 2 3 4 5], of which [5] are held there")
	})
}

// A receiver that answers each message on its own is replaced by one that groups them and has
// nothing beyond the head. What the one before had is gone.
func TestGroupedAckAfterAReceiverWithoutIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 4, 1)
		for _, pack := range f.packs[2:] {
			f.tell(&protocol.Ack{MessageId: pack.pack.MessageId, SequenceId: pack.pack.SequenceId, Selective: true, CompactContractRecovery: true})
		}
		f.wantState("keeps [1 2 3], of which [2 3] are held there")
		f.tell(f.ack(0))
		f.wantState("keeps [1 2 3], of which [] are held there")
	})
}

// Before the first message has arrived there is no head. The acknowledgement has the id of a
// message that is held, and says no more by it than by its ranges.
func TestGroupedAckBeforeTheFirstMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWindowRoundFixture(t, nil, func(settings *ReceiveBufferSettings) {
			settings.AckCompressTimeout = ackOrderTurn
		})
		sender := &groupedAckSender{windowRoundFixture: f, receiver: 7}
		for range 4 {
			sender.packs = append(sender.packs, f.write(1))
		}
		first, second := sender.packs[1], sender.packs[2]
		f.forward(first, f.receiverIn)
		f.drop(f.take(f.receiverOut))
		f.forward(second, f.receiverIn)
		acks := f.turnAcks()
		if len(acks) != 1 || !acks[0].ack.Selective || !slices.Equal(acks[0].ack.MessageId, second.pack.MessageId) ||
			!slices.Equal(heldMessagesOf(t, acks[0].ack).numbers(), []uint64{1, 2}) {
			t.Fatalf("%d acknowledgements, the first %+v", len(acks), acks[0].ack)
		}
		f.forward(acks[0], f.senderIn)
		sender.wantState("keeps [0 1 2 3], of which [1 2] are held there")
		earlier := acks[0].ack.Held
		sender.tell(&protocol.Ack{MessageId: second.pack.MessageId, SequenceId: second.pack.SequenceId, Selective: true,
			Held: (&heldMessages{receiver: earlier.Receiver, order: earlier.Order + 1, ranges: varints(1, 1)}).protocol()})
		sender.wantState("keeps [0 1 2 3], of which [1] are held there")
		// the earlier one comes again
		sender.tell(&protocol.Ack{MessageId: second.pack.MessageId, SequenceId: second.pack.SequenceId, Selective: true, Held: earlier})
		sender.wantState("keeps [0 1 2 3], of which [1] are held there")
	})
}

// Message 0 is never held: it is the head as soon as it comes. So it is if it comes late, if it
// found no room before, and if it comes while the acknowledgement of later ones is made.
func TestGroupedAckFirstMessageIsTheHeadAtOnce(t *testing.T) {
	cases := []string{"first", "late", "again after it found no room"}
	for range 20 {
		cases = append(cases, "while an acknowledgement is made")
	}
	for _, comes := range cases {
		synctest.Test(t, func(t *testing.T) {
			shared := NewTransferMemoryBudget(mib(1))
			f := newWindowRoundFixture(t, nil, func(settings *ReceiveBufferSettings) {
				settings.AckCompressTimeout = ackOrderTurn
				settings.PackQueueBudget = shared
			})
			f.everyAnswer = true
			first, second, third := f.write(1), f.write(1), f.write(1)
			var acks []*windowRoundFrame
			switch comes {
			case "first":
				f.forward(first, f.receiverIn)
			case "again after it found no room":
				copied, others := f.decode(MessagePoolCopy(first.bytes)), shared.Available()
				if !shared.TryReserve(others) {
					t.Fatal("premise: others cannot use the shared room")
				}
				f.forward(first, f.receiverIn)
				shared.Release(others)
				if f.deliveredCount != 0 {
					t.Fatal("premise: message 0 found room")
				}
				first = copied
			}
			f.forward(second, f.receiverIn)
			f.forward(third, f.receiverIn)
			switch comes {
			case "late", "again after it found no room":
				if acks = f.turnAcks(); len(acks) == 0 || !acks[len(acks)-1].ack.Selective {
					t.Fatalf("premise: %d acknowledgements before message 0, the last not without a head", len(acks))
				}
				f.forward(first, f.receiverIn)
			case "while an acknowledgement is made":
				time.Sleep(ackOrderTurn)
				f.forward(first, f.receiverIn)
			}
			acks = append(append(acks, f.turnAcks()...), f.turnAcks()...)
			for _, one := range acks {
				if held := heldMessagesOf(t, one.ack); held.ranges.contains(0) {
					t.Errorf("%s: message 0 is named as held: %v", comes, held.ranges)
				}
			}
			if last := acks[len(acks)-1].ack; last.Selective || !slices.Equal(last.MessageId, third.pack.MessageId) || f.deliveredCount != 3 {
				t.Errorf("%s: %d messages are handed on, and the last acknowledgement is %+v", comes, f.deliveredCount, last)
			}
		})
	}
}

// An exit holds messages behind one that never reaches it, and takes nothing more, for good.
// It answers what it turns away. Its client gives it up as early as one that is silent.
func TestGroupedAckKeepsNoExitThatTakesNothing(t *testing.T) {
	GetMessagePoolAggregateStats()
	lifetime := func(answered bool) (took time.Duration) {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			f := newFifoRepairRoundFixture(t, func(receiver bool, settings *ClientSettings) {
				if receiver {
					return
				}
				// the client's own link delivers
				warmSince := time.Now()
				settings.linkEvidence = func(time.Time) linkEvidence {
					return linkEvidence{warm: true, warmSince: warmSince}
				}
				settings.SendBufferSettings.AckTimeout = 30 * time.Second
				settings.SendBufferSettings.WarmAckTimeout = 12 * time.Second
			})
			sequence := f.sequence()
			f.flight(8, func(index int) bool { return index == 0 })
			f.carryAnswers(nil)
			f.fill()
			defer f.release()
			f.send(4, 1)
			start, answers := time.Now(), 0
			for sequence.ctx.Err() == nil && time.Since(start) < 5*time.Minute {
				f.carryToReceiver(func(number uint64) bool { return number == f.first })
				time.Sleep(fifoRepairRoundTrip / 2)
				for synctest.Wait(); len(f.receiverOut) != 0; synctest.Wait() {
					answer := f.take(f.receiverOut)
					answers++
					if answered {
						f.forward(answer, f.senderIn)
					} else {
						f.drop(answer)
					}
				}
			}
			took = time.Since(start)
			if answers == 0 || f.ackedCount != 3 {
				t.Fatalf("premise: the exit gave %d answers and took %d messages", answers, f.ackedCount-3)
			}
		})
		return
	}
	silent, answered := lifetime(false), lifetime(true)
	if silent+silent/10 < answered {
		t.Errorf("the client kept an exit that takes nothing for %v, and a silent one for %v", answered, silent)
	}
}

// Two acknowledgements arrive before the sender gets to work. The second lacks a message that
// the first names.
func TestGroupedAckTakesBackAnAnswerThatStillWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 6, 1)
		work := make(chan struct{})
		f.sequence().beforeSelectiveAckRecoveryForTest = sync.OnceFunc(func() { <-work })
		f.tell(f.ack(0, 4))
		f.tell(f.ack(0, 2, 4))
		f.tell(f.ack(0, 4))
		close(work)
		synctest.Wait()
		f.wantState("keeps [1 2 3 4 5], of which [4] are held there")
	})
}

// A message that was delivered at once, ahead of those before it, has a receipt of its own.
// The receiver doesn't hold it, so it isn't named, and is not gone for that.
func TestGroupedAckLeavesAReceiptOfItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 5, 1)
		f.eachKept(func(item *sendItem) { item.deliverImmediately = item.sequenceNumber == 2 })
		receipt := f.packs[2].pack
		f.tell(&protocol.Ack{MessageId: receipt.MessageId, SequenceId: receipt.SequenceId, Selective: true})
		f.wantState("keeps [1 2 3 4], of which [2] are held there")
		f.tell(f.ack(0, 3))
		f.tell(f.ack(0, 4))
		f.wantState("keeps [1 2 3 4], of which [2 4] are held there")
	})
}

// The receiver holds this sequence back. An acknowledgement that answers a later message brings
// the head too, but not how long that waited. Only one that answers the head says that the
// receiver goes on.
func TestGroupedAckOfALaterMessageDoesNotEndTheReceiversHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 6, 1)
		sequence := f.sequence()
		service := newWindowPacingService(sequence.sendBufferSettings)
		sequence.windowPacer.service = service
		service.observeReceiverRoundTrip(0, 50*time.Millisecond, 50*time.Millisecond, 0, time.Now())
		service.observeReceiverHoldWithLock(&sequence.windowPacer, time.Second, time.Now())
		if !sequence.windowPacer.receiverHeld {
			t.Fatal("premise: the receiver holds nothing back")
		}
		later := f.ack(1, 4)
		later.Held.Arrival = new(uint64(4))
		later.ReceiverAckDelayMicros = new(uint32(10))
		f.tell(later)
		f.wantState("keeps [2 3 4 5], of which [4] are held there")
		if !sequence.windowPacer.receiverHeld {
			t.Error("the answer to a later message says that the receiver goes on with the head")
		}
		head := f.ack(2, 4)
		head.ReceiverAckDelayMicros = new(uint32(10))
		f.tell(head)
		if sequence.windowPacer.receiverHeld {
			t.Error("the answer to the head does not say that the receiver goes on")
		}
	})
}

// After a large burst the head is acknowledged early. That names what is held too.
func TestGroupedAckAfterALargeBurst(t *testing.T) {
	window := newSequenceAckWindow()
	window.groupAcks()
	window.Update(sequenceAck{sequenceNumber: 5, messageId: NewId(), selective: true, transportType: TransportTypeH1})
	head := sequenceAck{sequenceNumber: 1, messageId: NewId(), transportType: TransportTypeH1}
	window.UpdateDeliveredPrefix(func() { window.updateDeliveredWithLock(head, ackBurstTailByteCount) })
	ack, ready, _ := window.takeQuietHead(time.Now(), 0)
	if !ready || !ack.grouped || ack.messageId != head.messageId {
		t.Fatalf("ready %v, the early acknowledgement is %+v", ready, ack)
	}
	var scratch [ackResponseMaxCount]sequenceAck
	if acks, _ := window.takeResponse(scratch[:0], len(scratch)); len(acks) != 0 {
		t.Errorf("%d acknowledgements follow that say nothing new", len(acks))
	}
}

// Writing and reading acknowledgements takes no memory, however many gaps there are and also if
// not all of them have room. What a receiver keeps for the next one is counted.
func TestGroupedAckTakesNoMemory(t *testing.T) {
	for _, gapCount := range []uint64{0, 1, 20, 400, 5000} {
		budget := NewTransferMemoryBudget(mib(1))
		receiver, sender := newSequenceAckWindow(), newSequenceAckWindow()
		receiver.memoryBudget = budget
		receiver.groupAcks()
		sender.group.held = make(sequenceRanges, 0, gapCount+1)
		head, last := sequenceAck{messageId: NewId()}, sequenceAck{sequenceNumber: 2 * gapCount, messageId: NewId(), selective: true}
		receiver.Update(head)
		for number := uint64(2); number <= last.sequenceNumber; number += 2 {
			receiver.Update(sequenceAck{sequenceNumber: number, messageId: last.messageId, selective: true})
		}
		var ackHeld decodedHeldMessages
		more, names := false, 0
		exchange := func() {
			if gapCount == 0 {
				receiver.Update(head)
			} else {
				receiver.Update(last)
				sender.letGo(last.sequenceNumber)
			}
			var scratch [ackResponseMaxCount]sequenceAck
			acks, _ := receiver.takeResponse(scratch[:0], ackResponseMaxCount)
			held := receiver.heldMessages(acks[0])
			more = held.more
			frame := marshalSendAckTransferFrame(&sendAckFrame{messageId: acks[0].messageId, held: &held})
			decoded := inboundDecodedTransferFrames.take()
			decoded.ackHeld = &ackHeld
			if !unmarshalOwnedTransferFrame(frame, decoded, false) {
				panic("the acknowledgement is not read")
			}
			ack, err := receiveAckMessageFromProtocol(decoded.frame.Ack)
			if newest, _ := sender.newestHeld(ack); err != nil || !newest {
				panic("the acknowledgement does not count")
			}
			names = 0
			named := readHeldRanges(ack.held.Ranges)
			for news, ok := sender.nextNews(&named); ok; news, ok = sender.nextNews(&named) {
				for number := news.first; number <= news.last; number++ {
					sender.hold(number)
					names++
				}
			}
			sender.lackedBy(ack.held, func(uint64) { panic("something is gone") })
			inboundDecodedTransferFrames.put(decoded)
			MessagePoolReturn(frame)
		}
		exchange()
		counted := budget.CountedByteCount()
		if count := testing.AllocsPerRun(100, exchange); count != 0 {
			t.Errorf("%d gaps: an acknowledgement takes memory %v times", gapCount, count)
		}
		if names != int(min(1, gapCount)) || more != (gapCount == 5000) {
			t.Errorf("premise: %d gaps: the last one tells of %d new messages, more: %v", gapCount, names, more)
		}
		group := &receiver.group
		if kept := ByteCount(cap(group.ranges) + 8*cap(group.chosen) + 8*cap(group.recent) + 16*cap(group.held)); counted < kept || budget.CountedByteCount() != counted {
			t.Errorf("%d gaps: %d bytes are kept, and %d counted, %d of them after one", gapCount, kept, budget.CountedByteCount(), counted)
		}
		receiver.close()
		if count := budget.CountedByteCount(); count != 0 {
			t.Errorf("%d gaps: %d bytes stay counted after the end", gapCount, count)
		}
	}
}

// The ranges are read where they came in. The frame goes back to its pool as soon as the
// sender has taken the acknowledgement, and its bytes are another message's then.
func TestGroupedAckIsReadBeforeItsFrameGoes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 12, 1)
		sequence := f.sequence()
		for _, held := range [][]uint64{{2, 4, 5, 9}, {2, 4, 5, 9, 11}, {4, 9, 11}} {
			ack := f.ack(0, held...)
			frame := marshalSendAckTransferFrame(&sendAckFrame{messageId: Id(ack.MessageId), sequenceId: Id(ack.SequenceId),
				held: &heldMessages{receiver: ack.Held.Receiver, order: ack.Held.Order, ranges: ack.Held.Ranges}})
			var ackHeld decodedHeldMessages
			decoded := &decodedTransferFrame{ackHeld: &ackHeld}
			if !unmarshalOwnedTransferFrame(frame, decoded, false) {
				t.Fatal("the acknowledgement is not read")
			}
			message, err := receiveAckMessageFromProtocol(decoded.frame.Ack)
			if err != nil {
				t.Fatal(err)
			}
			if taken, err := sequence.ackMessage(message, 0); !taken {
				t.Fatalf("premise: the sender does not take it: %v", err)
			}
			for index := range frame {
				frame[index] = 0x03
			}
			ackHeld = decodedHeldMessages{}
			MessagePoolReturn(frame)
			time.Sleep(time.Millisecond)
			synctest.Wait()
			f.wantState(fmt.Sprintf("keeps [1 2 3 4 5 6 7 8 9 10 11], of which %v are held there", held))
		}
	})
}

// The ranges as a list of numbers, and whether they are any: each is complete and has 64 bits,
// they come in pairs, none is empty or touches the one before it, and none ends past the last
// number.
func rangesByNumbers(b []byte) (ranges sequenceRanges, ok bool) {
	var numbers []uint64
	for len(b) != 0 {
		number, length := uint64(0), 0
		for ; ; length++ {
			if length == len(b) || length == 10 || length == 9 && 1 < b[length] {
				return nil, false
			}
			number |= uint64(b[length]&0x7f) << (7 * length)
			if b[length] < 0x80 {
				break
			}
		}
		numbers, b = append(numbers, number), b[length+1:]
	}
	next := new(big.Int)
	for index := 0; index < len(numbers); index += 2 {
		if index+1 == len(numbers) || numbers[index+1] == 0 || numbers[index] == 0 && index != 0 {
			return nil, false
		}
		first := new(big.Int).Add(next, new(big.Int).SetUint64(numbers[index]))
		next = new(big.Int).Add(first, new(big.Int).SetUint64(numbers[index+1]))
		if !next.IsUint64() {
			return nil, false
		}
		ranges = append(ranges, sequenceRange{first: first.Uint64(), last: next.Uint64() - 1})
	}
	return ranges, true
}

// Bytes that are no ranges are no acknowledgement, whichever way it is decoded.
func TestGroupedAckRefusesWhatIsNoRange(t *testing.T) {
	messageId, sequenceId := NewId().Bytes(), NewId().Bytes()
	read := func(b []byte) (ranges sequenceRanges, ok bool) {
		body, err := proto.Marshal(&protocol.Ack{MessageId: messageId, SequenceId: sequenceId, Held: &protocol.HeldMessages{Receiver: 7, Order: 1, Ranges: b}})
		if err != nil {
			t.Fatal(err)
		}
		ack, decodes := decodeAck(body)
		var owned decodedTransferFrame
		if !decodes || !decodeAckOwned(body, &owned) || !bytes.Equal(ack.Held.Ranges, b) || !proto.Equal(ack.Held, owned.ack.Held) {
			t.Fatalf("%x is decoded as %+v and %+v", b, ack, &owned.ack)
		}
		message, err := receiveAckMessageFromProtocol(ack)
		_, ownedErr := receiveAckMessageFromProtocol(&owned.ack)
		if (err == nil) != (ownedErr == nil) {
			t.Fatalf("%x: %v, and %v when decoded in place", b, err, ownedErr)
		}
		if err != nil {
			return nil, false
		}
		for reader := readHeldRanges(message.held.Ranges); reader.ok; reader.read() {
			ranges = append(ranges, reader.sequenceRange)
		}
		return ranges, true
	}
	longest := bytes.Repeat([]byte{0xff}, 9)
	for what, b := range map[string][]byte{
		"a number that is cut off":           {1, 0x80},
		"a gap that is cut off":              {1, 1, 0x80},
		"a gap alone":                        {1, 1, 1},
		"a number of more than 64 bits":      append(append([]byte{1}, longest...), 2),
		"a number of eleven bytes":           append(append([]byte{1}, longest...), 0x80, 1),
		"an empty range":                     {1, 0},
		"a range that touches the last":      {1, 1, 0, 1},
		"a range past the last number":       append(append([]byte{1}, longest...), 1),
		"a second range past the last":       append(append([]byte{1, 1}, longest...), 1, 1),
		"a gap that leads back to the start": append(append([]byte{5, 5}, longest...), 1, 5),
	} {
		if ranges, ok := read(b); ok {
			t.Errorf("%s is read as %v", what, ranges)
		}
	}
	random := mathrand.New(mathrand.NewPCG(1, 5))
	accepted, refused := 0, 0
	for range 50000 {
		var b []byte
		for range random.IntN(7) {
			switch random.IntN(8) {
			case 0:
				b = append(b, longest...)
			case 1:
				b = append(b, byte(random.Uint32()))
			case 2:
				b = protowire.AppendVarint(b, random.Uint64()>>random.IntN(64))
			default:
				b = append(b, byte(random.IntN(4)))
			}
		}
		want, wantOk := rangesByNumbers(b)
		if ranges, ok := read(b); ok != wantOk || !slices.Equal(ranges, want) {
			t.Fatalf("%x is read as %v, %v, and is %v, %v", b, ranges, ok, want, wantOk)
		}
		if wantOk {
			accepted++
		} else {
			refused++
		}
	}
	if accepted < 5000 || refused < 5000 {
		t.Errorf("premise: %d are ranges, and %d are not", accepted, refused)
	}
}

// What is held is decoded by hand. That gives what the generated code gives, and refuses the
// same.
func TestGroupedAckHeldPartIsDecodedAsGenerated(t *testing.T) {
	random := mathrand.New(mathrand.NewPCG(1, 6))
	accepted, refused := 0, 0
	for range 50000 {
		held := &protocol.HeldMessages{Receiver: random.Uint32() >> random.IntN(32), Order: random.Uint64() >> random.IntN(64), More: random.IntN(2) == 0}
		if random.IntN(2) == 0 {
			held.Arrival = proto.Uint64(random.Uint64() >> random.IntN(64))
		}
		if random.IntN(3) != 0 {
			held.Ranges = varints(random.Uint64()>>random.IntN(64), 1+random.Uint64N(200))
		}
		body, err := proto.Marshal(held)
		if err != nil {
			t.Fatal(err)
		}
		for range random.IntN(3) {
			switch at := random.IntN(len(body) + 1); {
			case at == len(body):
				body = append(body, byte(random.Uint32()))
			case random.IntN(3) == 0:
				body = body[:at]
			default:
				body[at] = byte(random.Uint32())
			}
		}
		var want protocol.HeldMessages
		wantErr := proto.Unmarshal(body, &want)
		var got decodedHeldMessages
		field := protowire.AppendBytes(nil, body)
		length := got.consume(protowire.BytesType, append(field, 1, 2, 3))
		if (length < 0) != (wantErr != nil) || 0 <= length && length != len(field) {
			t.Fatalf("%x of %d bytes is read as %d: %v", body, len(field), length, wantErr)
		}
		if wantErr != nil {
			refused++
			continue
		}
		accepted++
		if got.message.Receiver != want.Receiver || got.message.Order != want.Order || got.message.More != want.More ||
			(got.message.Arrival == nil) != (want.Arrival == nil) || got.message.GetArrival() != want.GetArrival() || !bytes.Equal(got.message.Ranges, want.Ranges) {
			t.Fatalf("%x is read as %+v, and is %+v", body, &got.message, &want)
		}
	}
	if accepted < 5000 || refused < 5000 {
		t.Errorf("premise: %d are read, and %d are not", accepted, refused)
	}
	if held := (&decodedHeldMessages{}); 0 <= held.consume(protowire.VarintType, []byte{1}) {
		t.Error("a number is read as what is held")
	}
}

// The same at a client that sends: an acknowledgement that names many messages, one of them
// for the first time, takes no more memory than one that names only this one. Now and then
// something else in the process takes some, with either: the least of three counts.
func TestGroupedAckTakesNoMemoryAtTheClient(t *testing.T) {
	t.Run("without a budget", func(t *testing.T) { groupedAckTakesNoMemoryAtTheClient(t, nil) })
	// it reads every frame by the budget's own reader
	t.Run("with a budget", func(t *testing.T) { groupedAckTakesNoMemoryAtTheClient(t, NewTransferMemoryBudget(mib(8))) })
}

func groupedAckTakesNoMemoryAtTheClient(t *testing.T, budget *TransferMemoryBudget) {
	const count = 100
	taken := map[string]uint64{}
	for _, form := range []string{"one", "all", "one", "all", "one", "all"} {
		synctest.Test(t, func(t *testing.T) {
			f := newGroupedAckSender(t, 700, 1)
			synctest.Wait()
			receive := f.sender.settings.ReceiveBufferSettings
			receive.ReceiveQueueBudget, receive.ReceiveQueueRetainedByteAccounting = budget, budget != nil
			if receive.ownsDecodedReceiveMemory() != (budget != nil) {
				t.Fatal("premise: the budget does not decide how a frame is read")
			}
			path := sendTransferPath(f.windowRoundFixture.receiver.ClientId(), DestinationId(f.sender.ClientId()))
			var held []uint64
			for number := uint64(2); number < 400; number += 2 {
				held = append(held, number)
			}
			var frames [][]byte
			for index := range uint64(count + 10) {
				held = append(held, 400+index)
				ack := f.ack(0, held...)
				if form == "one" && index != 0 {
					ack = &protocol.Ack{MessageId: f.packs[400+index].pack.MessageId, SequenceId: ack.SequenceId, Selective: true, CompactContractRecovery: true}
				}
				frame, err := ProtoMarshal(&protocol.TransferFrame{TransferPath: path.ToProtobuf(), Ack: ack})
				if err != nil {
					t.Fatal(err)
				}
				frames = append(frames, frame)
			}
			var before, after runtime.MemStats
			for index, frame := range frames {
				if index == len(frames)-count {
					runtime.ReadMemStats(&before)
				}
				f.senderIn <- frame
				synctest.Wait()
				// what is missing is written again after the first ones
				for len(f.senderOut) != 0 {
					MessagePoolReturn(<-f.senderOut)
					synctest.Wait()
				}
			}
			runtime.ReadMemStats(&after)
			if least, ok := taken[form]; !ok || after.Mallocs-before.Mallocs < least {
				taken[form] = after.Mallocs - before.Mallocs
			}
			if marks := f.marks(); !marks[2] || !marks[held[len(held)-1]] || marks[3] {
				t.Errorf("premise: not what is named is marked: %v", marks)
			}
		})
	}
	t.Logf("%d acknowledgements take memory %v times", count, taken)
	// the race detector drops a part of what is pooled, more of it the more there is
	if !raceEnabled && taken["one"]+count/10 < taken["all"] {
		t.Errorf("%d acknowledgements take memory %d times, and those of one message %d times", count, taken["all"], taken["one"])
	}
}

// Acknowledgements that name one half of the messages, and then the other, take back the first
// half each time. That takes no memory either, however many there are.
func TestGroupedAckThatTakesBackTakesNoMemory(t *testing.T) {
	for _, count := range []uint64{2, 20, 600, 10000} {
		var numbers []uint64
		var halves [2]sequenceRanges
		window := newSequenceAckWindow()
		for number := uint64(1); number <= count; number++ {
			numbers = append(numbers, number)
			window.hold(number)
			halves[number%2] = append(halves[number%2], sequenceRange{first: number, last: number})
		}
		sequence, items := newPendingEvictionOwners(t, numbers...)
		sequence.ackWindow = window
		encoded := [2][]byte{halves[0].encoded(), halves[1].encoded()}
		held := &protocol.HeldMessages{Receiver: 7}
		ack := receiveAckMessage{messageId: NewId(), sequenceId: sequence.sequenceId, held: held}
		taken := testing.AllocsPerRun(20, func() {
			held.Order++
			held.Ranges = encoded[held.Order%2]
			sequence.coalesceReceivedAck(window, ack)
		})
		if taken != 0 {
			t.Errorf("an acknowledgement that takes back half of %d messages takes memory %v times", count, taken)
		}
		for _, item := range items {
			if item.pendingEvictionPhases == 0 {
				t.Fatalf("premise: %d of %d is not taken back", item.sequenceNumber, count)
			}
		}
	}
}

// The news of many messages, as one acknowledgement can bring them.
func newsOfMany(count int) (news []sequenceAck) {
	for number := range count {
		news = append(news, sequenceAck{messageId: NewId(), sequenceNumber: uint64(number + 1), selective: true})
	}
	return
}

func wantNewsTaken(t *testing.T, taken sequenceAckWindowSnapshot, news ...sequenceAck) {
	t.Helper()
	if len(taken.selectiveAcks) != len(news) {
		t.Fatalf("%d messages are taken, and not %d", len(taken.selectiveAcks), len(news))
	}
	for _, one := range news {
		if taken.selectiveAcks[one.messageId] != one {
			t.Fatalf("%d is taken as %+v", one.sequenceNumber, taken.selectiveAcks[one.messageId])
		}
	}
}

// An acknowledgement can bring the news of many messages at once. The sender takes those of the
// next ones without memory, however many there were. What it took stays as it is until it takes
// more, and has nothing that the head covers.
func TestGroupedAckNewsTakeNoMemoryAfterMany(t *testing.T) {
	window, news := newSequenceAckWindow(), newsOfMany(600)
	for range 2 {
		for _, one := range news {
			window.Update(one)
		}
		wantNewsTaken(t, window.Snapshot(true), news...)
	}
	next := 0
	if taken := testing.AllocsPerRun(100, func() {
		window.Update(news[next])
		window.Snapshot(true)
		next++
	}); taken != 0 {
		t.Errorf("the news of one message take memory %v times after those of %d", taken, len(news))
	}
	window.Update(news[5])
	window.Update(news[6])
	first := window.Snapshot(true)
	window.Update(news[7])
	wantNewsTaken(t, window.Snapshot(false), news[7])
	window.Update(sequenceAck{messageId: news[7].messageId, sequenceNumber: news[7].sequenceNumber})
	window.Update(news[8])
	wantNewsTaken(t, window.Snapshot(false), news[8])
	wantNewsTaken(t, first, news[5], news[6])
	wantNewsTaken(t, window.Snapshot(true), news[8])
	wantNewsTaken(t, window.Snapshot(true))
}

// Both of what the sender takes its news from are counted, each with the most that it had.
func TestGroupedAckNewsAreCounted(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	news := newsOfMany(2000)
	for _, counts := range [][]int{{700}, {700, 700}, {2000, 8}, {8, 255, 700}} {
		budget := NewTransferMemoryBudget(mib(64))
		var window *sequenceAckWindow
		heapByteCount, countedByteCount := measureCountedHeap(budget, func() {
			window = newSequenceAckWindow()
			window.memoryBudget = budget
		}, func() {
			for _, count := range counts {
				for _, one := range news[:count] {
					window.Update(one)
				}
				window.Snapshot(true)
			}
		}, func() {
			window.close()
			window = nil
		})
		t.Logf("%v at once: the window holds %d bytes and counts %d", counts, heapByteCount, countedByteCount)
		if tolerance := max(heapByteCount/4, 512); countedByteCount < heapByteCount-tolerance || heapByteCount+tolerance < countedByteCount {
			t.Errorf("%v at once: the window holds %d bytes and counts %d", counts, heapByteCount, countedByteCount)
		}
		window.close()
		if held := budget.HeldByteCount(); held != 0 {
			t.Errorf("a closed window holds %d bytes in its ledger", held)
		}
	}
}

// Acknowledgements arrive while the sender still reads what it took. It gets each of the news
// once.
func TestGroupedAckNewsArriveWhileTheLastAreRead(t *testing.T) {
	window, news := newSequenceAckWindow(), newsOfMany(20000)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, one := range news {
			window.Update(one)
		}
	}()
	taken := map[Id]int{}
	for arriving := true; arriving; {
		select {
		case <-done:
			arriving = false
		default:
		}
		for messageId, one := range window.Snapshot(true).selectiveAcks {
			if one != news[one.sequenceNumber-1] || one.messageId != messageId {
				t.Fatalf("%d is taken as %+v", one.sequenceNumber, one)
			}
			taken[messageId]++
		}
	}
	for _, one := range news {
		if taken[one.messageId] != 1 {
			t.Fatalf("%d is taken %d times", one.sequenceNumber, taken[one.messageId])
		}
	}
}

// Naming a message again is no news. A message that is missing is written again when its
// own time comes, however often the one behind it is named.
func TestGroupedAckRepeatedDoesNotTouchTheMissingMessage(t *testing.T) {
	var after []time.Duration
	for _, repeats := range []int{0, 12} {
		synctest.Test(t, func(t *testing.T) {
			f := newGroupedAckSender(t, 3, 1)
			begin := time.Now()
			f.tell(f.ack(0, 2))
			due := func() (at time.Time) {
				f.eachKept(func(item *sendItem) {
					if item.sequenceNumber == 2 {
						at = item.resendTime
					}
				})
				return
			}
			waits := due()
			if waits.IsZero() {
				t.Fatal("premise: message 2 is not kept")
			}
			for step := range 2000 {
				if step < repeats {
					f.tell(f.ack(0, 2))
					if now := due(); !now.Equal(waits) {
						t.Fatalf("naming message 2 again changed its timer from %v to %v", waits, now)
					}
				}
				if slices.Contains(f.writesWithin(5*time.Millisecond), 1) {
					after = append(after, time.Since(begin))
					return
				}
			}
			t.Error("the missing message is never written again")
		})
	}
	if len(after) == 2 && after[0] != after[1] {
		t.Errorf("the missing message is written again after %v, but after %v if the one behind it is named again", after[0], after[1])
	}
}

// The missing message is written again when it would be if each held one had an answer of its
// own, and no more often.
func TestGroupedAckRepeatsTheMissingMessageAsSingleAcksDo(t *testing.T) {
	writes := map[bool][]time.Duration{}
	for _, grouped := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := newGroupedAckSender(t, 6, 1)
			begin := time.Now()
			if grouped {
				f.tell(f.ack(0, 2, 3, 4, 5))
			} else {
				for _, pack := range f.packs[2:] {
					f.tell(&protocol.Ack{MessageId: pack.pack.MessageId, SequenceId: pack.pack.SequenceId, Selective: true, CompactContractRecovery: true})
				}
			}
			for step := range 1000 {
				if grouped && step < 20 {
					f.tell(f.ack(0, 2, 3, 4, 5))
				}
				for _, number := range f.writesWithin(5 * time.Millisecond) {
					if number != 1 {
						t.Errorf("grouped %v: message %d is written again although it arrived", grouped, number)
					}
					writes[grouped] = append(writes[grouped], time.Since(begin))
				}
			}
		})
	}
	if len(writes[false]) == 0 || !slices.Equal(writes[true], writes[false]) {
		t.Errorf("the missing message is written again at %v, but with an answer to each held one at %v", writes[true], writes[false])
	}
}

// A message that is named for the first time has a round trip of its own, like the one whose tag
// comes back. It has none if it was written again, or if an acknowledgement is missing before
// this one, because it can have arrived long ago then.
func TestGroupedAckRoundTrips(t *testing.T) {
	for _, before := range []string{"none is missing", "one is missing", "another receiver"} {
		synctest.Test(t, func(t *testing.T) {
			f := newGroupedAckSender(t, 6, 1)
			f.tell(f.ack(0))
			f.confirmWrites()
			f.eachKept(func(item *sendItem) {
				if item.sequenceNumber == 2 {
					item.rttState = sendItemRttUnavailable
				}
			})
			time.Sleep(50 * time.Millisecond)
			want := []uint64{4}
			switch before {
			case "none is missing":
				want = []uint64{3, 4, 5}
			case "one is missing":
				f.order++
			case "another receiver":
				f.receiver++
			}
			ack := f.ack(0, 2, 3, 4, 5)
			arrival, delay := uint64(4), uint32(1000)
			ack.Held.Arrival, ack.ReceiverAckDelayMicros, ack.Tag = &arrival, &delay, f.packs[arrival].pack.Tag
			f.tell(ack)
			var measured []uint64
			f.eachKept(func(item *sendItem) {
				if item.rttState == sendItemRttObserved {
					measured = append(measured, item.sequenceNumber)
				}
			})
			if !slices.Equal(measured, want) {
				t.Errorf("before this one %s: round trips are measured of %d, not of %d", before, measured, want)
			}
		})
	}
}

// A new head can have waited long for the gap below it. That time is its own, and is not taken
// off the round trip of a message that is named beside it.
func TestGroupedAckRoundTripBesideAHeadThatWaited(t *testing.T) {
	const way, waited = 50 * time.Millisecond, 40 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 5, 1)
		f.tell(f.ack(0))
		f.confirmWrites()
		f.eachKept(func(item *sendItem) {
			if item.sequenceNumber == 2 {
				item.pacingSentAtNanos -= waited.Nanoseconds()
			}
		})
		time.Sleep(way)
		ack := f.ack(2, 4)
		delay := uint32(waited.Microseconds())
		ack.ReceiverAckDelayMicros, ack.Tag = &delay, f.packs[2].pack.Tag
		f.tell(ack)
		window, measured := f.sequence().rttWindow, 0
		for _, sample := range window.window[:window.windowCount] {
			if sample.receiveUnixNano != time.Now().UnixNano() {
				continue
			}
			measured++
			if trip := time.Duration(sample.receiverAdjustedNanos - 1); trip < way {
				t.Errorf("a round trip of %v is taken for one of %v", way, trip)
			}
		}
		if measured != 2 {
			t.Errorf("%d round trips are measured, not those of the head and of message 4", measured)
		}
	})
}

// The messages on the way count as written over a connection whose round trips are measured.
func (self *groupedAckSender) confirmWrites() {
	self.eachKept(func(item *sendItem) {
		item.rttState = sendItemRttWriteConfirmed
		item.pacingSentAtNanos = item.sendTime.UnixNano()
	})
}

// A receiver that a sender did not ask, and one that does not know the question, answer each
// message on its own.
func TestGroupedAckOnlyIfBothKnowIt(t *testing.T) {
	for _, old := range []string{"sender", "receiver"} {
		synctest.Test(t, func(t *testing.T) {
			f := newAckOrderFixture(t, func(settings *SendBufferSettings) {
				settings.SuppressGroupedAck = old == "sender"
			}, func(settings *ReceiveBufferSettings) {
				settings.SuppressGroupedAck = old == "receiver"
			})
			missing := f.write(1)
			var packs []*windowRoundFrame
			for range 3 {
				packs = append(packs, f.write(1))
			}
			if asks := packs[0].pack.GroupedAck; asks == (old == "sender") {
				t.Errorf("the %s is old: the sender asks for grouped acknowledgements: %v", old, asks)
			}
			want := func(selective bool, packs ...*windowRoundFrame) {
				t.Helper()
				acks := f.turnAcks()
				if len(acks) != len(packs) {
					t.Fatalf("the %s is old: %d acknowledgements, not %d", old, len(acks), len(packs))
				}
				for i, pack := range packs {
					ack := acks[i].ack
					if !slices.Equal(ack.MessageId, pack.pack.MessageId) || ack.Selective != selective ||
						ack.Tag.GetSendTime() != pack.pack.Tag.GetSendTime() || ack.Held != nil {
						t.Errorf("the %s is old: acknowledgement %d is %+v", old, i, ack)
					}
				}
			}
			for _, pack := range packs {
				f.forward(pack, f.receiverIn)
			}
			want(true, packs...)
			f.forward(missing, f.receiverIn)
			want(false, packs[2])
			f.drop(f.write(1))
			last := f.write(1)
			f.forward(last, f.receiverIn)
			want(true, last)
		})
	}
}

// The next response of a receiver's window as it goes out: the grouped acknowledgement, and
// the messages that have one of their own.
func takeGroupedResponse(t *testing.T, window *sequenceAckWindow) (ack sequenceAck, held readHeldMessages, others []uint64, ok bool) {
	t.Helper()
	var scratch [ackResponseMaxCount]sequenceAck
	acks, _ := window.takeResponse(scratch[:0], ackResponseMaxCount)
	for _, one := range acks {
		if one.grouped {
			ack, held, ok = one, *readHeld(t, window.heldMessages(one)), true
			held.heldMessages.ranges = slices.Clone(held.heldMessages.ranges)
		} else {
			others = append(others, one.sequenceNumber)
		}
	}
	return
}

// Message 6 comes, and the receiver hands on what it held through 194. An acknowledgement that
// is written meanwhile has the head of a moment ago, 5. It also names what was handed on since.
// Otherwise its sender takes that for gone and writes it again. What the receiver let go of in
// the same moment is gone, and nothing else, also if the sequence ends then.
func TestGroupedAckWrittenWhileTheHeadMovesOn(t *testing.T) {
	for _, ends := range []bool{false, true} {
		budget := NewTransferMemoryBudget(mib(1))
		window, sender := newSequenceAckWindow(), newSequenceAckWindow()
		window.memoryBudget = budget
		window.groupAcks()
		arrives := func(number uint64, selective bool) {
			window.Update(sequenceAck{sequenceNumber: number, messageId: NewId(), selective: selective})
		}
		arrives(5, false)
		for number := uint64(7); number <= 210; number++ {
			arrives(number, true)
			sender.hold(number)
		}
		var scratch [ackResponseMaxCount]sequenceAck
		acks, _ := window.takeResponse(scratch[:0], ackResponseMaxCount)
		if len(acks) != 1 || acks[0].sequenceNumber != 5 {
			t.Fatalf("premise: the acknowledgements are %+v, and not one with the head 5", acks)
		}
		for number := uint64(6); number <= 194; number++ {
			arrives(number, false)
		}
		for number := uint64(195); number <= 199; number++ {
			window.letGo(number)
		}
		if ends {
			window.close()
		}
		held := readHeld(t, window.heldMessages(acks[0]))
		if want := (sequenceRanges{{first: 7, last: 194}, {first: 200, last: 210}}); held.more || !slices.Equal(held.ranges, want) {
			t.Errorf("with the head 5 it names %v, more: %v, and not %v", held.ranges, held.more, want)
		}
		if gone := goneOf(sender, held.protocol()); !slices.Equal(gone, []uint64{195, 196, 197, 198, 199}) {
			t.Errorf("the sender takes %v for gone, and not what was let go of", gone)
		}
		if ends {
			if used := budget.CountedByteCount(); used != 0 {
				t.Errorf("%d bytes stay counted after the end", used)
			}
			continue
		}
		if ack, held, _, ok := takeGroupedResponse(t, window); !ok || ack.sequenceNumber != 194 || !slices.Equal(held.ranges, sequenceRanges{{first: 200, last: 210}}) {
			t.Errorf("the next one has the head %d and names %v", ack.sequenceNumber, held.ranges)
		}
	}
}

// To the sender such an acknowledgement is one written a moment earlier. The missing message
// has been repaired once, and no message is written again because of it.
func TestGroupedAckWrittenWhileTheHeadMovesOnRepeatsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 12, 1)
		window := newSequenceAckWindow()
		window.groupAcks()
		arrives := func(number uint64, selective bool) {
			window.Update(sequenceAck{sequenceNumber: number, messageId: Id(f.packs[number].pack.MessageId), selective: selective})
		}
		arrives(5, false)
		for number := uint64(7); number < 12; number++ {
			arrives(number, true)
		}
		var scratch [ackResponseMaxCount]sequenceAck
		acks, _ := window.takeResponse(scratch[:0], ackResponseMaxCount)
		f.tell(f.ack(5, 7, 8, 9, 10, 11))
		if repaired := f.writesWithin(0); !slices.Equal(repaired, []uint64{6}) {
			t.Fatalf("premise: %v are written again, and not the missing message once", repaired)
		}
		for number := uint64(6); number < 10; number++ {
			arrives(number, false)
		}
		held := readHeld(t, window.heldMessages(acks[0]))
		f.tell(f.ack(5, held.numbers()...))
		if again := f.writesWithin(20 * time.Millisecond); len(again) != 0 {
			t.Errorf("%v are written again", again)
		}
	})
}

// The same moment before the receiver has message 0. The acknowledgement has no head, and
// names what was handed on since, from the first number on.
func TestGroupedAckWithoutAHeadWrittenWhileOneComes(t *testing.T) {
	window := newSequenceAckWindow()
	window.groupAcks()
	arrives := func(number uint64, selective bool) {
		window.Update(sequenceAck{sequenceNumber: number, messageId: NewId(), selective: selective})
	}
	for _, number := range []uint64{1, 2, 3, 5} {
		arrives(number, true)
	}
	var scratch [ackResponseMaxCount]sequenceAck
	acks, _ := window.takeResponse(scratch[:0], ackResponseMaxCount)
	if len(acks) != 1 || !acks[0].selective {
		t.Fatalf("premise: the acknowledgements are %+v, and not one without a head", acks)
	}
	for number := range uint64(3) {
		arrives(number, false)
	}
	if held := readHeld(t, window.heldMessages(acks[0])); !slices.Equal(held.numbers(), []uint64{1, 2, 3, 5}) {
		t.Errorf("without a head it names %v", held.numbers())
	}
}

// With more gaps than one acknowledgement has room for, those are named that a message came to
// last. It can have a low number, and can be a copy of one that is held. Once there is room for
// all, the acknowledgement is complete again.
func TestGroupedAckWithMoreGapsThanFit(t *testing.T) {
	const gapCount = 1500
	window := newSequenceAckWindow()
	window.groupAcks()
	window.Update(sequenceAck{sequenceNumber: 0, messageId: NewId()})
	arrives := func(number uint64) {
		window.Update(sequenceAck{sequenceNumber: number, messageId: NewId(), selective: true})
	}
	named := func() readHeldMessages {
		t.Helper()
		_, held, others, ok := takeGroupedResponse(t, window)
		if !ok || len(others) != 0 || ackResponseHeldMaxByteCount < held.byteCount() {
			t.Fatalf("%d bytes name %v, and %v are answered beside", held.byteCount(), held.ranges, others)
		}
		return held
	}
	for gap := uint64(1); gap <= gapCount; gap++ {
		arrives(100 * gap)
	}
	if held := named(); !held.more || len(held.ranges) < heldRecentCount-2 ||
		held.ranges[0].first != uint64(100*(gapCount-len(held.ranges)+1)) || held.ranges[len(held.ranges)-1].last != 100*gapCount {
		t.Errorf("more: %v, and not the last %d are named, but %v", held.more, heldRecentCount, held.ranges)
	}
	if kept := len(window.group.recent); 2*heldRecentCount < kept {
		t.Errorf("%d arrivals are remembered, and an acknowledgement can name %d at most", kept, heldRecentCount)
	}
	arrives(301)
	arrives(500)
	held := named()
	if !held.more || !held.ranges.contains(300) || !held.ranges.contains(301) || !held.ranges.contains(500) || !held.ranges.contains(100*gapCount) {
		t.Errorf("more: %v, and not what came last is named, but %v", held.more, held.ranges)
	}
	// two connections bring one range each on, which takes no room from the others
	for number := range uint64(2 * heldRecentCount) {
		arrives(200*gapCount + number)
		arrives(300*gapCount + number)
	}
	if grown := named(); !grown.ranges.contains(200*gapCount) || !grown.ranges.contains(300*gapCount) || len(grown.ranges) < len(held.ranges)-10 {
		t.Errorf("after two ranges grew, %d are named instead of %d", len(grown.ranges), len(held.ranges))
	}
	sender := newSequenceAckWindow()
	sender.hold(200)
	if gone := goneOf(sender, held.protocol()); len(gone) != 0 {
		t.Errorf("an incomplete acknowledgement takes back %v", gone)
	}
	window.Update(sequenceAck{sequenceNumber: 100 * (gapCount - 300), messageId: NewId()})
	if held := named(); held.more || len(held.ranges) != 302 {
		t.Errorf("more: %v, and %d ranges are named, not the 302 that are left", held.more, len(held.ranges))
	}
}

// A long sequence with many gaps, one after the other, remembers no arrivals of those that
// are closed.
func TestGroupedAckForgetsTheArrivalsOfClosedGaps(t *testing.T) {
	window := newSequenceAckWindow()
	window.groupAcks()
	for number := uint64(0); number < 20000; number += 2 {
		window.Update(sequenceAck{sequenceNumber: number, messageId: NewId()})
		window.Update(sequenceAck{sequenceNumber: number + 2, messageId: NewId(), selective: true})
		takeGroupedResponse(t, window)
		window.Update(sequenceAck{sequenceNumber: number + 2, messageId: NewId()})
		takeGroupedResponse(t, window)
	}
	if count := cap(window.group.recent); 16 < count {
		t.Errorf("room for %d arrivals is kept, though never more than one was held", count)
	}
}

// The size is that of the ranges that are named. Leaving some out makes the gaps between the
// others wider, and their numbers longer.
func TestGroupedAckOfWideGapsUsesItsRoom(t *testing.T) {
	random := mathrand.New(mathrand.NewPCG(1, 3))
	for bits := 1; bits <= 50; bits++ {
		group := &ackGroup{}
		var numbers []uint64
		number := uint64(0)
		for range 1500 {
			number += 2 + random.Uint64N(1<<bits)
			numbers = append(numbers, number)
		}
		for round := range 3 {
			for _, index := range random.Perm(len(numbers)) {
				group.held = group.held.add(numbers[index])
				group.noteRecent(numbers[index])
				if round == 1 && index%3 == 0 {
					break
				}
			}
			more := group.encodeRanges()
			byteCount, ranges := len(group.ranges), readHeld(t, heldMessages{ranges: group.ranges}).ranges
			// the messages of one range that came apart from each other are named once
			if !more || heldRangesMaxByteCount < byteCount || byteCount < heldRangesMaxByteCount*3/4 && len(ranges) < heldRecentCount*3/4 {
				t.Fatalf("gaps up to 2^%d: more: %v, and %d ranges take %d of %d bytes", bits, more, len(ranges), byteCount, heldRangesMaxByteCount)
			}
		}
	}
}

// Every other message is lost, and every third acknowledgement. There are more gaps than an
// acknowledgement has room for. Still nothing that arrived is written again, and at the end
// the sender knows of all of it.
func TestGroupedAckWithMoreGapsThanFitRepeatsNothingThatArrived(t *testing.T) {
	const gapCount = 1200
	synctest.Test(t, func(t *testing.T) {
		f := newAckOrderFixture(t, nil, nil)
		acks, incomplete := 0, 0
		pass := func() {
			for len(f.receiverOut) != 0 {
				ack := f.take(f.receiverOut)
				if ack.ack.Held.GetMore() {
					incomplete++
				}
				if acks++; acks%3 == 0 {
					f.drop(ack)
				} else {
					f.forward(ack, f.senderIn)
				}
			}
			// what arrived is not written again
			for _, frame := range f.heldFrames {
				if frame.pack != nil && frame.bytes != nil {
					if frame.pack.SequenceNumber%2 == 0 {
						t.Fatalf("message %d is written again although it arrived", frame.pack.SequenceNumber)
					}
					f.drop(frame)
				}
			}
			f.heldFrames = f.heldFrames[:0]
		}
		for range gapCount {
			f.drop(f.write(1))
			f.forward(f.write(1), f.receiverIn)
			time.Sleep(time.Millisecond)
			pass()
		}
		for range 100 {
			for _, number := range f.writesWithin(ackOrderTurn) {
				if number%2 == 0 {
					t.Fatalf("message %d is written again although it arrived", number)
				}
			}
			pass()
		}
		marked := 0
		for number, mark := range f.marks() {
			if mark != (number%2 == 0) {
				t.Fatalf("the mark of message %d is %v", number, mark)
			}
			if mark {
				marked++
			}
		}
		if marked != gapCount || incomplete < 10 {
			t.Errorf("%d of %d are marked, after %d incomplete acknowledgements", marked, gapCount, incomplete)
		}
	})
}

// Incomplete acknowledgements name numbers without end that were never sent. The sender keeps
// only those of its messages.
func TestGroupedAckKeepsOnlyNumbersOfItsMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 6, 1)
		for turn := range uint64(300) {
			ack := f.ack(0, 2, 1000+10*turn, 1<<40+10*turn)
			ack.Held.More = true
			f.tell(ack)
		}
		f.wantState("keeps [1 2 3 4 5], of which [2] are held there")
		window := f.sequence().ackWindow
		if len(window.group.held) != 1 || 100 < window.countedHeldByteCount {
			t.Errorf("%v are kept, and %d bytes counted", window.group.held, window.countedHeldByteCount)
		}
	})
}

// Every other message is lost, and for three seconds its copies too. Nothing that arrived is
// written again.
func TestGroupedAckWithManyGapsRepeatsNothingThatArrived(t *testing.T) {
	for _, gapCount := range []int{100, 400} {
		synctest.Test(t, func(t *testing.T) {
			f := newAckOrderFixture(t, nil, nil)
			for range gapCount {
				f.drop(f.write(1))
				f.forward(f.write(1), f.receiverIn)
			}
			copies := 0
			for range 300 {
				for len(f.receiverOut) != 0 {
					f.forward(f.take(f.receiverOut), f.senderIn)
				}
				for _, number := range f.writesWithin(ackOrderTurn) {
					copies++
					if number%2 == 0 {
						t.Fatalf("%d gaps: message %d is written again although it arrived", gapCount, number)
					}
				}
			}
			if copies < gapCount {
				t.Errorf("%d gaps: only %d messages are written again", gapCount, copies)
			}
		})
	}
}

// A response stays within its bound, also with contract requests beside.
func TestGroupedAckResponseKeepsItsBound(t *testing.T) {
	window := newSequenceAckWindow()
	window.groupAcks()
	window.Update(sequenceAck{sequenceNumber: 0, messageId: NewId()})
	for range 40 {
		window.UpdateContractMissing(sequenceAck{messageId: NewId(), contractMissing: true, missingContractId: NewId()})
	}
	var scratch [ackResponseMaxCount]sequenceAck
	acks, _ := window.takeResponse(scratch[:0], ackResponseMaxByteCount/ackResponseEntryMaxByteCount)
	if most := len(acks)*ackResponseEntryMaxByteCount + ackResponseHeldMaxByteCount; len(acks) < 2 || !acks[0].grouped || ackResponseMaxByteCount < most {
		t.Errorf("%d acknowledgements can take %d bytes, more than %d", len(acks), most, ackResponseMaxByteCount)
	}
}

// An answer that no connection took is due again, for the same message and with what is held
// by then.
func TestGroupedAckThatWasNotWrittenIsDueAgain(t *testing.T) {
	window := newSequenceAckWindow()
	window.groupAcks()
	head, tag := NewId(), sequenceTag{sendTime: 5, set: true}
	window.Update(sequenceAck{sequenceNumber: 0, messageId: head})
	window.Update(sequenceAck{sequenceNumber: 2, messageId: NewId(), selective: true})
	takeGroupedResponse(t, window)
	window.Update(sequenceAck{sequenceNumber: 4, messageId: NewId(), selective: true, tag: tag})
	first, _, _, _ := takeGroupedResponse(t, window)
	window.letGo(4)
	window.Restore([]sequenceAck{first})
	again, held, others, ok := takeGroupedResponse(t, window)
	if !ok || len(others) != 0 || again.messageId != head || again.tag != tag || held.arrival != 4 || !held.arrivalSet || !slices.Equal(held.numbers(), []uint64{2}) {
		t.Errorf("due again are %+v with %+v, and %v", again, held, others)
	}
}

// The largest acknowledgement fits what a response reserves for it, and every connection.
// Without notices it goes in one datagram on an ordinary path.
func TestGroupedAckFitsItsReserve(t *testing.T) {
	held := heldMessages{receiver: math.MaxUint32, order: math.MaxUint64, arrival: math.MaxUint64, arrivalSet: true, more: true}
	held.ranges = varints(1<<62, 1)
	for len(held.ranges)+2 <= heldRangesMaxByteCount {
		held.ranges = append(held.ranges, 1, 1)
	}
	cipher := newFrameCodecTestSequenceCipher(t)
	missing := NewId()
	for _, evictionCount := range []int{0, evictionNoticeAckMaxCount} {
		ack := sendAckFrame{
			path: TransferPath{SourceId: NewId(), DestinationId: NewId(), StreamId: NewId()}, messageId: NewId(), sequenceId: NewId(), selective: true,
			tagSet: true, tagSendTime: math.MaxUint64, missingContractId: &missing, compactContractRecovery: true, contractAhead: true,
			logicalLaneVersion: math.MaxUint32, receiveWindowSet: true, receiveWindowByteCount: math.MaxUint64,
			ackCompressTimeoutSet: true, ackCompressTimeoutMicros: math.MaxUint32, held: &held,
			evictedSequenceNumbers: slices.Repeat([]uint64{math.MaxUint64}, evictionCount),
		}
		inner := marshalSendAckTransferFrame(&ack)
		wrapped, err := cipher.SealOuterFrame(ack.path, inner, protocol.SequenceRole_SequenceRoleServer, true)
		MessagePoolReturn(inner)
		if err != nil {
			t.Fatal(err)
		}
		size := len(wrapped)
		MessagePoolReturn(wrapped)
		t.Logf("%d gaps and %d notices take %d bytes", len(varintsOf(t, held.ranges))/2, evictionCount, size)
		if most := ackResponseEntryMaxByteCount + ackResponseHeldMaxByteCount + 10*evictionCount; most < size {
			t.Errorf("%d bytes, more than the %d reserved", size, most)
		}
		if most := int(DefaultClientSettings().MinimumMessageLenLimit()); most < size {
			t.Errorf("%d bytes, more than the %d that a connection takes", size, most)
		}
		if evictionCount == 0 && !DefaultH3DatagramSettings().UseDatagramForPathWithHeader(size, DefaultH3DatagramSettings().TargetDatagramByteCount, h3DatagramMaxMessageHeaderByteCount) {
			t.Errorf("%d bytes do not go in one datagram", size)
		}
	}
}

// Nothing is said twice: the answer to a sender that has nothing open is hardly larger than
// one that does not group.
func TestGroupedAckEncoding(t *testing.T) {
	plain := sendAckFrame{path: TransferPath{SourceId: NewId(), DestinationId: NewId()}, messageId: NewId(), sequenceId: NewId(), tagSet: true, tagSendTime: 1}
	for _, one := range []struct {
		held heldMessages
		most int
	}{
		{heldMessages{}, 3},
		{heldMessages{receiver: math.MaxUint32, order: 100000}, 12},
		{heldMessages{receiver: math.MaxUint32, order: 100000, arrival: 100400, arrivalSet: true, ranges: sequenceRanges{{100002, 100021}}.encoded()}, 22},
		{heldMessages{receiver: 1, order: 1, arrivalSet: true, ranges: sequenceRanges{{0, 0}}.encoded()}, 16},
		{heldMessages{receiver: 1, order: math.MaxUint64, arrival: math.MaxUint64, arrivalSet: true, more: true,
			ranges: sequenceRanges{{3, 300}, {302, 1 << 40}, {1 << 41, math.MaxUint64 - 1}}.encoded()}, 70},
	} {
		grouped := plain
		grouped.held = &one.held
		assertAckCodecMatches(t, &grouped)
		if more := grouped.size() - plain.size(); one.most < more {
			t.Errorf("%+v takes %d bytes, more than %d", one.held, more, one.most)
		}
		var ranges sequenceRanges
		for reader := readHeldRanges(one.held.ranges); reader.ok; reader.read() {
			ranges = append(ranges, reader.sequenceRange)
		}
		if !validHeldRanges(one.held.ranges) || !slices.Equal(ranges, readHeld(t, one.held).ranges) {
			t.Errorf("%+v is read as %+v", one.held, ranges)
		}
		frame := marshalSendAckTransferFrame(&grouped)
		var transferFrame protocol.TransferFrame
		if err := ProtoUnmarshal(frame, &transferFrame); err != nil || !proto.Equal(transferFrame.Ack.Held, one.held.protocol()) {
			t.Errorf("%+v is read as %+v: %v", one.held, transferFrame.Ack.GetHeld(), err)
		}
		MessagePoolReturn(frame)
	}
}

// What the windows of both ends keep of the messages held is counted, and given back at the end.
func TestGroupedAckCountsWhatItKeeps(t *testing.T) {
	for _, sender := range []bool{false, true} {
		budget := NewTransferMemoryBudget(mib(1))
		window := newSequenceAckWindow()
		window.memoryBudget = budget
		if !sender {
			window.groupAcks()
		}
		window.Update(sequenceAck{sequenceNumber: 0, messageId: NewId()})
		before := budget.CountedByteCount()
		for gap := uint64(1); gap <= 1000; gap++ {
			if sender {
				window.hold(2 * gap)
			} else {
				window.Update(sequenceAck{sequenceNumber: 2 * gap, messageId: NewId(), selective: true})
			}
		}
		kept := ByteCount(cap(window.group.held))*16 + ByteCount(cap(window.group.recent))*8
		if used := budget.CountedByteCount(); kept < 16000 || window.countedHeldByteCount != kept || used != window.countedByteCount || used-before < kept {
			t.Errorf("sender: %v, %d bytes are counted, %d of them for %d kept", sender, used, window.countedHeldByteCount, kept)
		}
		window.close()
		if used := budget.CountedByteCount(); used != 0 {
			t.Errorf("sender: %v, %d bytes stay counted", sender, used)
		}
	}
}

// Messages arrive, are let go of and turned away in random order. Their acknowledgements are
// lost, or arrive in any order. After each one the sender holds for there exactly what the
// newest one names, and at the end exactly what is there.
func TestGroupedAckRandomOrder(t *testing.T) {
	const count = 40
	for seed := range uint64(40) {
		synctest.Test(t, func(t *testing.T) {
			random := mathrand.New(mathrand.NewPCG(seed, 1))
			f := newGroupedAckSender(t, count, 1)
			window := newSequenceAckWindow()
			window.groupAcks()
			window.Update(sequenceAck{sequenceNumber: 0, messageId: Id(f.packs[0].pack.MessageId)})
			there := make([]bool, count)
			there[0] = true
			through := uint64(0)
			sequenceId := Id(f.packs[0].pack.SequenceId)
			type written struct {
				frame   []byte
				order   uint64
				through uint64
				held    []uint64
			}
			var way []written
			newest, highest := written{}, uint64(0)
			deliver := func(one written) {
				f.senderIn <- one.frame
				synctest.Wait()
				if newest.order < one.order {
					newest = one
				}
				highest = max(highest, one.through)
				var kept, held []uint64
				for number := highest + 1; number < count; number++ {
					kept = append(kept, number)
					if slices.Contains(newest.held, number) {
						held = append(held, number)
					}
				}
				if want, got := fmt.Sprintf("keeps %v, of which %v are held there", kept, held), f.senderState(); got != want && len(kept) != 0 {
					t.Fatalf("seed %d: the sender %s, but should be one that %s", seed, got, want)
				}
			}
			write := func() {
				ack, held, _, ok := takeGroupedResponse(t, window)
				if !ok {
					return
				}
				frame := sendAckFrame{path: sendTransferPath(f.windowRoundFixture.receiver.ClientId(), DestinationId(f.sender.ClientId())),
					messageId: ack.messageId, sequenceId: sequenceId, selective: ack.selective, held: &held.heldMessages}
				way = append(way, written{marshalSendAckTransferFrame(&frame), held.order, through, held.numbers()})
			}
			for range 200 {
				number := through + 1 + random.Uint64N(8)
				switch action := random.IntN(10); {
				case count <= number:
				case action < 5 && !there[number]:
					there[number] = true
					window.Update(sequenceAck{sequenceNumber: number, messageId: Id(f.packs[number].pack.MessageId), selective: true})
					if number == through+1 {
						for through+1 < count && there[through+1] {
							through++
						}
						window.Update(sequenceAck{sequenceNumber: through, messageId: Id(f.packs[through].pack.MessageId)})
					}
				case action == 5 && there[number]:
					there[number] = false
					window.letGo(number)
				case action == 6:
					window.turnedAway(number, false, TransportTypeUnknown)
				}
				if random.IntN(3) == 0 {
					write()
				}
				if 0 < len(way) && random.IntN(3) == 0 {
					index := random.IntN(len(way))
					one := way[index]
					way = slices.Delete(way, index, index+1)
					if random.IntN(4) == 0 {
						MessagePoolReturn(one.frame)
					} else {
						deliver(one)
					}
				}
				f.writesWithin(0)
			}
			window.turnedAway(count, false, TransportTypeUnknown)
			write()
			deliver(way[len(way)-1])
			for _, one := range way[:len(way)-1] {
				MessagePoolReturn(one.frame)
			}
			if !slices.Equal(newest.held, func() (held []uint64) {
				for number := through + 1; number < count; number++ {
					if there[number] {
						held = append(held, number)
					}
				}
				return
			}()) {
				t.Errorf("seed %d: the last acknowledgement names %v", seed, newest.held)
			}
		})
	}
}

// The new field is counted in the largest head, so one that is let through still fits H1.
func TestGroupedAckFieldIsCountedInTheLargestHead(t *testing.T) {
	cipher := newFrameCodecTestSequenceCipher(t)
	contractId := NewId()
	pack := sendPackFrame{
		path: TransferPath{SourceId: NewId(), DestinationId: NewId()}, messageId: NewId(), sequenceId: NewId(),
		sequenceNumber: math.MaxUint64, head: true, nack: true, tagSendTime: math.MaxUint64, contractId: &contractId,
		sessionRole: protocol.SequenceRole_SequenceRoleServer, sessionRoleSet: true, companion: true,
		forceStream: true, companionContract: true, logicalLane: 8, contractAhead: true, deliverImmediately: true, groupedAck: true,
		frames: []*protocol.Frame{{MessageType: protocol.MessageType_TestSimpleMessage, MessageBytes: make([]byte, 1024)}},
	}
	inner := marshalSendPackTransferFrame(&pack)
	wrapped, err := cipher.SealOuterFrame(pack.path, inner, protocol.SequenceRole_SequenceRoleServer, true)
	MessagePoolReturn(inner)
	if err != nil {
		t.Fatal(err)
	}
	size := len(wrapped)
	MessagePoolReturn(wrapped)
	if counted := h1FullHeadEnvelopeByteCount(h1FrameWireByteCount(pack.frames), 0, false, false); counted < size {
		t.Errorf("the largest head takes %d bytes, and %d are counted", size, counted)
	}
}

// What is held has room of its own: it doesn't push out what the acknowledgement says about
// connections that were given up.
func TestGroupedAckLeavesRoomForRaceFeedback(t *testing.T) {
	for _, version := range []int{1, 2} {
		synctest.Test(t, func(t *testing.T) {
			f := newAckGapTestSequence(t, func(settings *ReceiveBufferSettings) {
				settings.ProtocolVersion = version
				settings.AckCompressTimeout = ackOrderTurn
			})
			window := f.receiveSequence.ackWindow
			window.groupAcks()
			window.Update(sequenceAck{sequenceNumber: 10, messageId: NewId()})
			for number := uint64(12); number < 412; number += 2 {
				window.Update(sequenceAck{sequenceNumber: number, messageId: NewId(), selective: true})
			}
			time.Sleep(2 * ackOrderTurn)
			synctest.Wait()
			for len(f.route) != 0 {
				MessagePoolReturn(<-f.route)
			}
			head := sequenceAck{sequenceNumber: 11, messageId: NewId(), connectedRaceReset: 1<<16 | 3,
				connectedRaceResetPredecessors: &nativeConnectedRaceResetPredecessors{count: 2, outcomes: [nativeConnectedRaceResetPredecessorMax]uint32{2<<16 | 3, 3<<16 | 3}}}
			head.setQueuedOpeningCancellation(&queuedOpeningCancellation{openingOrdinal: 7, resetOrdinal: 9, generation: NewId()})
			window.Update(head)
			time.Sleep(ackOrderTurn)
			ack := readGroupedTestAck(t, f)
			if held := heldMessagesOf(t, ack); len(held.ranges) != 200 {
				t.Fatalf("premise: %d ranges", len(held.ranges))
			}
			if ack.ConnectedRaceReset != head.connectedRaceReset || len(ack.ConnectedRaceResetPredecessors) != 8 || ack.QueuedOpeningCancellation == nil {
				t.Errorf("version %d: beside 200 ranges the acknowledgement says %d, %v and %v of connections that were given up", version,
					ack.ConnectedRaceReset, ack.ConnectedRaceResetPredecessors, ack.QueuedOpeningCancellation)
			}
		})
	}
}

// A message that had to go can be held again before a notice of it finds a connection with
// room. The notice then still goes out, and the message stays named.
func TestGroupedAckNoticeThatWaitedLeavesWhatIsHeldAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newAckGapTestSequence(t, func(settings *ReceiveBufferSettings) {
			settings.EvictionNotice = true
			settings.AckCompressTimeout = ackOrderTurn
			settings.WriteTimeout = 5 * ackOrderTurn
		})
		sequence, third := f.receiveSequence, NewId()
		sequence.ackWindow.groupAcks()
		sequence.sendAck(0, NewId(), false, sequenceTag{}, false, TransportTypeUnknown)
		sequence.sendAck(2, NewId(), true, sequenceTag{}, false, TransportTypeUnknown)
		sequence.sendAck(3, third, true, sequenceTag{}, false, TransportTypeUnknown)
		time.Sleep(2 * ackOrderTurn)
		synctest.Wait()
		for len(f.route) != 0 {
			MessagePoolReturn(<-f.route)
		}
		for range cap(f.route) {
			f.route <- nil
		}
		sequence.noteEviction(3)
		time.Sleep(2 * ackOrderTurn)
		synctest.Wait()
		sequence.sendAck(3, third, true, sequenceTag{}, false, TransportTypeUnknown)
		time.Sleep(4 * ackOrderTurn)
		synctest.Wait()
		if sequence.client.receiveAckRouteWriteErrorCount.Load() == 0 {
			t.Fatal("premise: the notice has not waited in vain")
		}
		for range cap(f.route) {
			if wire := <-f.route; wire != nil {
				MessagePoolReturn(wire)
				t.Fatal("premise: an acknowledgement found room")
			}
		}
		ack := readGroupedTestAck(t, f)
		if !slices.Equal(ack.EvictedSequenceNumbers, []uint64{3}) || !slices.Equal(heldMessagesOf(t, ack).numbers(), []uint64{2, 3}) {
			t.Errorf("messages 2 and 3 are held, and the acknowledgement says %+v", ack)
		}
	})
}

// Like readBurstTailTestAck, for one that names much.
func readGroupedTestAck(t *testing.T, f *ackGapTestSequence) *protocol.Ack {
	t.Helper()
	synctest.Wait()
	select {
	case wire := <-f.route:
		defer MessagePoolReturn(wire)
		var frame protocol.TransferFrame
		if err := ProtoUnmarshal(wire, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Ack != nil {
			return frame.Ack
		}
		var ack protocol.Ack
		if err := ProtoUnmarshal(frame.GetFrame().GetMessageBytes(), &ack); err != nil {
			t.Fatal(err)
		}
		return &ack
	default:
		t.Fatal("no acknowledgement")
		return nil
	}
}

// What an acknowledgement names and is not marked yet.
func newsOf(window *sequenceAckWindow, ranges sequenceRanges) (all sequenceRanges) {
	named := readHeldRanges(ranges.encoded())
	for news, ok := window.nextNews(&named); ok; news, ok = window.nextNews(&named) {
		all = append(all, news)
	}
	return
}

// What is new in an acknowledgement and what it lacks is the difference between two sets of
// numbers.
func TestGroupedAckDifferenceIsThatOfTheNumbers(t *testing.T) {
	random := mathrand.New(mathrand.NewPCG(1, 1))
	set := func() (ranges sequenceRanges) {
		for range random.IntN(30) {
			ranges = ranges.add(random.Uint64N(40))
		}
		return
	}
	for range 5000 {
		window, named := newSequenceAckWindow(), set()
		window.group.held = set()
		var wantNews, wantGone []uint64
		for number := range uint64(41) {
			switch marked := window.group.held.contains(number); {
			case named.contains(number) && !marked:
				wantNews = append(wantNews, number)
			case marked && !named.contains(number):
				wantGone = append(wantGone, number)
			}
		}
		if news := newsOf(window, named).numbers(); !slices.Equal(news, wantNews) {
			t.Fatalf("%v names the new %v beside %v, and not %v", named, news, window.group.held, wantNews)
		}
		if gone := goneOf(window, &protocol.HeldMessages{Ranges: named.encoded()}); !slices.Equal(gone, wantGone) {
			t.Fatalf("%v lacks %v of %v, and not %v", named, gone, window.group.held, wantGone)
		}
	}
}

// What an acknowledgement takes back.
func goneOf(window *sequenceAckWindow, held *protocol.HeldMessages) (gone []uint64) {
	window.lackedBy(held, func(number uint64) { gone = append(gone, number) })
	return
}

// What the head covers is neither new nor gone.
func TestGroupedAckHeadTakesNothingBack(t *testing.T) {
	window := newSequenceAckWindow()
	for _, number := range []uint64{2, 3, 4, 8, 12, 13, 14} {
		window.hold(number)
	}
	window.Update(sequenceAck{sequenceNumber: 10, messageId: NewId()})
	named := sequenceRanges{{first: 9, last: 9}, {first: 12, last: 15}}
	news, gone := newsOf(window, named), goneOf(window, &protocol.HeldMessages{Ranges: named.encoded()})
	if want := (sequenceRanges{{first: 15, last: 15}}); !slices.Equal(news, want) || len(gone) != 0 {
		t.Errorf("%v is new and %v is gone", news, gone)
	}
}

// An acknowledgement can name numbers without end. It costs no more than the messages kept.
func TestGroupedAckOfNumbersWithoutEnd(t *testing.T) {
	defer time.AfterFunc(time.Minute, func() { panic("the sender looks for each number that is named") }).Stop()
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 6, 1)
		ack := f.ack(0)
		ack.Held.Ranges = varints(3, 1<<62)
		f.tell(ack)
		f.wantState("keeps [1 2 3 4 5], of which [3 4 5] are held there")
		f.tell(f.ack(0, 4))
		f.wantState("keeps [1 2 3 4 5], of which [4] are held there")
	})
}

// The same if so many messages were delivered between those that are kept.
func TestGroupedAckPastManyThatAreGone(t *testing.T) {
	defer time.AfterFunc(time.Minute, func() { panic("the sender looks for each number that is named") }).Stop()
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 4, 1)
		const next = 1 << 40
		f.sequence().nextSequenceNumber, f.nextNumber = next, next
		for range 3 {
			f.drop(f.write(1))
		}
		f.tell(f.ack(0, 2))
		ack := f.ack(0)
		ack.Held.Ranges = varints(2, next-1)
		f.tell(ack)
		f.wantState("keeps [1 2 3 1099511627776 1099511627777 1099511627778], of which [2 3 1099511627776] are held there")
		f.tell(f.ack(0, 2, next+1))
		f.wantState("keeps [1 2 3 1099511627776 1099511627777 1099511627778], of which [2 1099511627777] are held there")
	})
}

// The mark of a message goes with it, also if one below it stays: an acknowledgement is read
// against the messages that are kept.
func TestGroupedAckMarksLeaveWithTheirMessages(t *testing.T) {
	marked := func(sequence *SendSequence) (count uint64) {
		sequence.ackWindow.ackLock.Lock()
		defer sequence.ackWindow.ackLock.Unlock()
		for _, one := range sequence.ackWindow.group.held {
			count += one.last - one.first + 1
		}
		return
	}
	t.Run("without an answer in time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newGroupedAckSender(t, 6, 1)
			sequence := f.sequence()
			f.tell(f.ack(0, 2, 3, 4))
			sequence.expireSendItem(sequence.sendItems[2], time.Now())
			f.wantState("keeps [1 2 4 5], of which [2 4] are held there")
			if count := marked(sequence); count != 2 {
				t.Errorf("%d messages are marked", count)
			}
		})
	})
	// Each message is delivered while the first one is open, and its receipt lets the sender
	// send the next. Grouped acknowledgements name it too. Some of them are lost.
	for _, one := range []struct {
		lost  string
		every int
	}{{"none", 0}, {"one in ten", 10}, {"all", 1}} {
		t.Run(one.lost+" lost", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newOpenMessageFixture(t)
				sequence := f.sequence()
				grouped := 0
				for range 10 {
					for range 100 {
						f.forward(f.control(), f.receiverIn)
					}
					time.Sleep(openMessageAckInterval)
					synctest.Wait()
					for len(f.receiverOut) != 0 {
						ack := f.take(f.receiverOut)
						if ack.ack.Held != nil {
							if grouped++; one.every != 0 && grouped%one.every == 0 {
								f.drop(ack)
								continue
							}
						}
						f.forward(ack, f.senderIn)
						synctest.Wait()
						if count, kept := marked(sequence), uint64(sequence.resendQueue.Len()); kept < count {
							t.Fatalf("%d messages are marked, and %d are kept", count, kept)
						}
					}
				}
				if grouped < 10 {
					t.Errorf("premise: %d grouped acknowledgements", grouped)
				}
				f.closeOpenMessage()
			})
		})
	}
}

// A message is out of the queue for a moment while it is chosen for another write. An
// acknowledgement that names it then counts, and in the order of the numbers.
func TestGroupedAckFindsAMessageThatIsBeingChosen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 30, 1)
		sequence := f.sequence()
		item := sequence.detachResendItem(Id(f.packs[5].pack.MessageId))
		for _, ranges := range []sequenceRanges{{{first: 3, last: 6}, {first: 20, last: 21}}, {{first: 3, last: 6}, {first: 20, last: 21}, {first: 100, last: 1 << 62}}} {
			var numbers []uint64
			window := newSequenceAckWindow()
			for _, news := range ranges {
				for one, ok := sequence.holdNext(window, news); ok; one, ok = sequence.holdNext(window, news) {
					news.first = one.sequenceNumber + 1
					numbers = append(numbers, one.sequenceNumber)
					if one.messageId != Id(f.packs[one.sequenceNumber].pack.MessageId) || one.tag.set == (one.sequenceNumber == 5) {
						t.Errorf("%d is %+v", one.sequenceNumber, one)
					}
				}
			}
			if want := []uint64{3, 4, 5, 6, 20, 21}; !slices.Equal(numbers, want) {
				t.Errorf("%v names %v, but should name %v", ranges, numbers, want)
			}
		}
		sequence.addResendItem(item)
		// one that is about to go doesn't hide those after it
		going := f.packs[8]
		sequence.resendQueue.RemoveByMessageId(Id(going.pack.MessageId))
		if one, ok := sequence.holdNext(newSequenceAckWindow(), sequenceRange{first: 8, last: 9}); !ok || one.sequenceNumber != 9 {
			t.Errorf("%d is named, but should be 9", one.sequenceNumber)
		}
	})
}

// The marks of the messages kept here: whether each needs no copy, because it is held there.
func (self *windowRoundFixture) marks() map[uint64]bool {
	marks := map[uint64]bool{}
	self.eachKept(func(item *sendItem) { marks[item.sequenceNumber] = item.selectiveAcked })
	return marks
}

// The marks after an acknowledgement, by looking at every message. The sender only looks at
// what differs from the marks, and must come to the same.
func comparedInFull(marks map[uint64]bool, held *readHeldMessages) {
	for number := range marks {
		if held.ranges.contains(number) {
			marks[number] = true
		} else if !held.more {
			marks[number] = false
		}
	}
}

// Fills the connection for a while, up to room messages. The first one that is written again
// when these are used up waits. release empties the connection, and says what was written.
func (self *groupedAckSender) block(room int, duration time.Duration) (release func() []uint64) {
	self.writesWithin(0)
	count := cap(self.senderOut) - room
	for range count {
		self.senderOut <- MessagePoolGet(1)
	}
	time.Sleep(duration)
	synctest.Wait()
	return func() []uint64 {
		for range count {
			MessagePoolReturn(<-self.senderOut)
		}
		return self.writesWithin(0)
	}
}

// Those of these messages that are written again now. One that is missing can be too.
func (self *groupedAckSender) writtenAgain(numbers ...uint64) (again []uint64) {
	for _, number := range self.writesWithin(0) {
		if slices.Contains(numbers, number) {
			again = append(again, number)
		}
	}
	slices.Sort(again)
	return
}

// Messages arrive, are let go of, and the receiver starts anew. Its acknowledgements are lost,
// late, out of order and incomplete. The sender writes again, doubts what it was told, and
// waits for a connection that takes nothing. After each acknowledgement it has the marks
// that a look at every message gives.
func TestGroupedAckDifferenceGivesTheMarksOfAFullComparison(t *testing.T) {
	const count = 40
	compared, blocked, repeated, older, shortened, noticed := 0, 0, 0, 0, 0, 0
	asked := map[uint64]int{}
	for seed := range uint64(60) {
		synctest.Test(t, func(t *testing.T) {
			random := mathrand.New(mathrand.NewPCG(seed, 2))
			f := newGroupedAckSender(t, count, 1)
			sequence := f.sequence()
			sequence.sendBufferSettings.SelectiveAckTimeout = 2 * time.Second
			there, through := make([]bool, count), uint64(0)
			var way []*protocol.Ack
			var gone []uint64
			receiver, order, head := uint32(0), uint64(0), uint64(0)
			deliver := func(ack *protocol.Ack, compare bool) {
				held := heldMessagesOf(t, ack)
				marks := f.marks()
				newest := held.receiver != receiver || order < held.order
				if newest {
					receiver, order = held.receiver, held.order
					comparedInFull(marks, held)
				} else {
					older++
				}
				for _, number := range ack.EvictedSequenceNumbers {
					noticed++
					marks[number] = false
				}
				for number := range uint64(count) {
					if slices.Equal(ack.MessageId, f.packs[number].pack.MessageId) {
						head = max(head, number)
					}
				}
				f.tell(ack)
				if !compare {
					return
				}
				compared++
				now := f.marks()
				oldest := slices.Min(slices.Collect(maps.Keys(now)))
				again := f.writesWithin(0)
				repeated += len(again)
				for number, mark := range now {
					// scheduleSelectiveAckRecovery: nothing is missing before a marked message that is the
					// oldest one kept. It is written once more, to ask for the cumulative acknowledgement.
					if number == oldest && !mark && marks[number] && slices.Contains(again, number) {
						marks[number] = false
						asked[seed]++
					}
					if number <= head || mark != marks[number] {
						t.Fatalf("seed %d: after an acknowledgement (newest: %v) through %d of %v, more: %v, the mark of %d is %v (%v are written)",
							seed, newest, head, held.numbers(), held.more, number, mark, again)
					}
				}
			}
			write := func() *protocol.Ack {
				var held []uint64
				for number := through + 1; number < count; number++ {
					if there[number] {
						held = append(held, number)
					}
				}
				more := random.IntN(3) == 0
				if more {
					held = slices.DeleteFunc(held, func(uint64) bool { return random.IntN(3) == 0 })
					shortened++
				}
				ack := f.ack(through, held...)
				ack.Held.More = more
				if random.IntN(2) == 0 {
					for _, number := range gone {
						if through < number && !there[number] {
							ack.EvictedSequenceNumbers = append(ack.EvictedSequenceNumbers, number)
						}
					}
					gone = nil
				}
				return ack
			}
			take := func() *protocol.Ack {
				index := random.IntN(len(way))
				ack := way[index]
				way = slices.Delete(way, index, index+1)
				return ack
			}
			for range 300 {
				// the last message stays missing, so that there is always one to wait for
				number := min(through+1+random.Uint64N(12), count-2)
				switch action := random.IntN(40); {
				case action < 20 && through < number:
					there[number] = true
					for there[through+1] {
						through++
					}
				case action < 24 && through < number && there[number]:
					there[number] = false
					gone = append(gone, number)
				case action == 24:
					clear(there[through+1:])
					gone = nil
					f.receiver, f.order = f.receiver+1, 0
				case action < 28:
					repeated += len(f.writesWithin(time.Duration(random.IntN(700)) * time.Millisecond))
				case action < 31:
					f.eachKept(func(item *sendItem) {
						if item.selectiveAcked && random.IntN(4) == 0 {
							sequence.reopen(item)
						}
					})
				case action < 34 && 0 < len(way):
					release := f.block(0, time.Duration(random.IntN(3000))*time.Millisecond)
					for 0 < len(way) && random.IntN(3) != 0 {
						deliver(take(), false)
					}
					// what is due is written at once, so something waited if anything comes now
					if waited := len(release()); 0 < waited {
						blocked++
						repeated += waited
					}
				}
				if random.IntN(3) == 0 {
					way = append(way, write())
				}
				if 0 < len(way) && random.IntN(3) == 0 {
					if ack := take(); random.IntN(4) != 0 {
						deliver(ack, true)
					}
				}
				repeated += len(f.writesWithin(0))
			}
			deliver(f.ack(through), true)
		})
	}
	if min(compared, blocked, repeated, older, shortened, noticed) < 100 {
		t.Errorf("premise: %d compared, %d with a write that waits, %d messages written again, %d older ones, %d incomplete, %d notices",
			compared, blocked, repeated, older, shortened, noticed)
	}
	t.Logf("%d compared, copies of the oldest message that ask for the cumulative acknowledgement, by seed: %v", compared, asked)
}

// The acknowledgements of one receiver come in every order, and some are incomplete. After each
// one the marks are those that the newest gives. An older one never takes its place, not even
// a complete one that of an incomplete one: it counts for its head alone.
func TestGroupedAckInEveryOrder(t *testing.T) {
	const count = 9
	type said struct {
		through uint64
		held    []uint64
		more    bool
	}
	all := []said{{0, []uint64{2, 5}, false}, {0, []uint64{5, 7}, true}, {2, []uint64{5, 7}, false}, {2, []uint64{4}, true}, {2, []uint64{4, 8}, false}, {2, []uint64{6}, true}}
	var orders func(done []int)
	orders = func(done []int) {
		if len(done) < 4 {
			for index := range all {
				if !slices.Contains(done, index) {
					orders(append(slices.Clone(done), index))
				}
			}
			return
		}
		synctest.Test(t, func(t *testing.T) {
			f := newGroupedAckSender(t, count, 1)
			var acks []*protocol.Ack
			for _, one := range all {
				ack := f.ack(one.through, one.held...)
				ack.Held.More = one.more
				acks = append(acks, ack)
			}
			newest, want := -1, f.marks()
			for _, index := range done {
				f.tell(acks[index])
				if newest < index {
					newest = index
					comparedInFull(want, heldMessagesOf(t, acks[index]))
				}
				for number := range want {
					if number <= all[index].through {
						delete(want, number)
					}
				}
				if marks := f.marks(); !maps.Equal(marks, want) {
					t.Errorf("in the order %v the marks after %d are %v, but should be %v", done, index, marks, want)
				}
				if order := f.sequence().ackWindow.group.order; order != uint64(newest+1) {
					t.Errorf("in the order %v the one that counts after %d is %d, but should be %d", done, index, order, newest+1)
				}
			}
		})
	}
	orders(nil)
}

// Another receiver starts with nothing. Its first complete acknowledgement takes back all that
// the one before had and it does not name. An incomplete one takes back nothing.
func TestGroupedAckOfAnotherReceiverReplacesTheOneBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 10, 1)
		f.tell(f.ack(0, 2, 3, 4, 6, 8))
		f.tell(f.ack(0, 2, 3, 4, 6, 8))
		f.receiver, f.order = f.receiver+1, 0
		incomplete := f.ack(0, 3, 5)
		incomplete.Held.More = true
		f.tell(incomplete)
		f.wantState("keeps [1 2 3 4 5 6 7 8 9], of which [2 3 4 5 6 8] are held there")
		if again := f.writtenAgain(2, 3, 4, 5, 6, 8); len(again) != 0 {
			t.Errorf("%v are written again", again)
		}
		f.tell(f.ack(0, 3, 5, 8))
		f.wantState("keeps [1 2 3 4 5 6 7 8 9], of which [3 5 8] are held there")
		if again := f.writtenAgain(2, 3, 4, 5, 6, 8); !slices.Equal(again, []uint64{2, 4, 6}) {
			t.Errorf("%v are written again, but should be the three that are gone", again)
		}
	})
}

// A mark ends with its time, and the message is written again. An acknowledgement that names
// it then marks it, though the last one named it too, and also if it was written before the
// copy. One that does not name it leaves it open.
func TestGroupedAckAfterAMarkedMessageIsWrittenAgain(t *testing.T) {
	for _, next := range []string{"names it", "names it and is older than the copy", "does not name it"} {
		synctest.Test(t, func(t *testing.T) {
			f := newGroupedAckSender(t, 4, 1)
			f.sequence().sendBufferSettings.SelectiveAckTimeout = time.Second
			f.tell(f.ack(0, 2, 3))
			f.wantState("keeps [1 2 3], of which [2 3] are held there")
			early := f.ack(0, 2, 3)
			var again []uint64
			for range 100 {
				if again = append(again, f.writesWithin(100*time.Millisecond)...); slices.Contains(again, 2) && slices.Contains(again, 3) {
					break
				}
			}
			f.wantState("keeps [1 2 3], of which [] are held there")
			switch next {
			case "names it":
				f.tell(f.ack(0, 2, 3))
				f.wantState("keeps [1 2 3], of which [2 3] are held there")
			case "names it and is older than the copy":
				f.tell(early)
				f.wantState("keeps [1 2 3], of which [2 3] are held there")
			case "does not name it":
				f.tell(f.ack(0, 3))
				f.wantState("keeps [1 2 3], of which [3] are held there")
			}
		})
	}
}

// An acknowledgement comes while the message that it names is written again and waits for the
// connection. It is marked, and not written once more, unlike the one before it that is missing.
func TestGroupedAckOfAMessageWhoseCopyWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 5, 1)
		// the timers are put off once, as the first message was acknowledged a moment ago
		untilDue := func() (wait time.Duration) {
			f.eachKept(func(item *sendItem) {
				if item.sequenceNumber == 1 {
					wait = time.Until(item.resendTime) + 10*time.Millisecond
				}
			})
			return
		}
		if early := f.writesWithin(untilDue()); len(early) != 0 {
			t.Fatalf("premise: %v are written again before the connection takes nothing", early)
		}
		release := f.block(1, untilDue())
		f.tell(f.ack(0, 2, 3, 4))
		// it is no news a second time, though the marks wait for the write
		if news := newsOf(f.sequence().ackWindow, sequenceRanges{{first: 2, last: 4}}); len(news) != 0 {
			t.Errorf("%v are news a second time", news)
		}
		missing := func(number uint64) bool { return number == 1 }
		if written := release(); !slices.Equal(slices.DeleteFunc(written, missing), []uint64{2}) {
			t.Errorf("%v are written, and not the one that was waiting", written)
		}
		f.wantState("keeps [1 2 3 4], of which [2 3 4] are held there")
		again := f.writesWithin(f.sequence().sendBufferSettings.SelectiveAckTimeout / 2)
		if again = slices.DeleteFunc(again, missing); len(again) != 0 {
			t.Errorf("%v are written again although they are held there", again)
		}
	})
}

// What an incomplete acknowledgement does not name may still be held, also between two that it
// names. It stays marked, and is gone once a complete one lacks it.
func TestGroupedAckIncompleteOneTakesNothingBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 12, 1)
		f.tell(f.ack(0, 2, 6, 8, 10))
		f.writesWithin(0)
		for _, held := range [][]uint64{{4, 10}, {}} {
			incomplete := f.ack(0, held...)
			incomplete.Held.More = true
			f.tell(incomplete)
			f.wantState("keeps [1 2 3 4 5 6 7 8 9 10 11], of which [2 4 6 8 10] are held there")
			if again := f.writtenAgain(2, 4, 6, 8, 10); len(again) != 0 {
				t.Errorf("%v are written again", again)
			}
		}
		f.tell(f.ack(0, 2, 4, 6, 10))
		f.wantState("keeps [1 2 3 4 5 6 7 8 9 10 11], of which [2 4 6 10] are held there")
		if again := f.writtenAgain(2, 4, 6, 8, 10); !slices.Equal(again, []uint64{8}) {
			t.Errorf("%v are written again, but should be the one that is gone", again)
		}
	})
}

// An older acknowledgement comes late. What it names does not count, but its notice does, for a
// newer one that is incomplete cannot say that a message is gone. If the message is there after
// all, that costs one copy, and the next acknowledgement marks it.
func TestGroupedAckLateNoticeCounts(t *testing.T) {
	for _, incomplete := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := newGroupedAckSender(t, 6, 1)
			f.tell(f.ack(0, 2, 3))
			late := f.ack(0, 3, 4)
			late.EvictedSequenceNumbers = []uint64{2}
			newer := f.ack(0, 2, 3)
			if incomplete {
				newer = f.ack(0, 3)
				newer.Held.More = true
			}
			f.tell(newer)
			f.wantState("keeps [1 2 3 4 5], of which [2 3] are held there")
			f.tell(late)
			f.wantState("keeps [1 2 3 4 5], of which [3] are held there")
			if again := f.writesWithin(0); !slices.Equal(again, []uint64{2}) {
				t.Errorf("incomplete: %v, %v are written again, but should be 2 alone", incomplete, again)
			}
			f.tell(f.ack(0, 2, 3))
			f.wantState("keeps [1 2 3 4 5], of which [2 3] are held there")
			if again := f.writesWithin(ackOrderTurn); len(again) != 0 {
				t.Errorf("incomplete: %v, %v are written again", incomplete, again)
			}
		})
	}
}

// That nothing was delivered goes out with the group, also when another message or a new head
// comes before it is written, and after a response that no connection took, and once.
func TestGroupedAckSaysThatNothingWasDelivered(t *testing.T) {
	window := newSequenceAckWindow()
	window.groupAcks()
	holds := func(number uint64, nothingDelivered bool) {
		window.Update(sequenceAck{sequenceNumber: number, messageId: NewId(), selective: true, nothingDelivered: nothingDelivered})
	}
	want := func(step string, nothingDelivered bool) sequenceAck {
		t.Helper()
		ack, _, _, ok := takeGroupedResponse(t, window)
		if !ok || ack.nothingDelivered != nothingDelivered {
			t.Errorf("%s: the group is %+v, %t, want it to say %t", step, ack, ok, nothingDelivered)
		}
		return ack
	}
	holds(4, true)
	holds(6, false)
	want("a later message in the same response", true)
	holds(8, false)
	want("the next response", false)
	holds(9, true)
	unwritten := want("another one", true)
	holds(10, false)
	window.Restore([]sequenceAck{unwritten})
	want("a later message before the one that was not written", true)
	holds(12, true)
	window.Update(sequenceAck{sequenceNumber: 0, messageId: NewId()})
	withHead := want("a new head", true)
	window.Restore([]sequenceAck{withHead})
	want("the one with the head that was not written", true)
	window.Update(sequenceAck{sequenceNumber: 1, messageId: NewId()})
	want("the next head", false)
}

// The sender reads it with a group: each message that is news there carries it on, and says
// whether the group named all that is held. One that has more to name says nothing of the
// others, so the marks that they have from the receiver before are not to be trusted.
func TestGroupedAckTellsTheSenderThatNothingWasDelivered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGroupedAckSender(t, 8, 1)
		for _, nothingDelivered := range []bool{true, false} {
			for _, more := range []bool{false, true} {
				told := f.ack(0, 3, 5)
				told.NothingDelivered, told.Held.More = nothingDelivered, more
				ack, err := receiveAckMessageFromProtocol(told)
				if err != nil {
					t.Fatal(err)
				}
				window := newSequenceAckWindow()
				f.sequence().acceptHeld(window, ack, false)
				news := window.Snapshot(true).selectiveAcks
				for _, number := range []int{3, 5} {
					one, ok := news[Id(f.packs[number].pack.MessageId)]
					if !ok || one.nothingDelivered != nothingDelivered || one.grouped == more {
						t.Errorf("message %d is %+v, %t, want it to say %t, with more to name: %t", number, one, ok, nothingDelivered, more)
					}
				}
				if len(news) != 2 {
					t.Errorf("%d messages are news, want 2", len(news))
				}
			}
		}
	})
}
