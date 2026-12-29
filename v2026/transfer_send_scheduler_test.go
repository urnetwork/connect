package connect

import (
	"context"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

func testSendSchedulingKey(port uint16) sendSchedulingKey {
	return sendSchedulingKey{
		ipFlow: ipPacketFlowKey{
			sourcePort: port,
			ipVersion:  4,
		},
		valid: true,
	}
}

func nothingHeld(*SendPack) bool { return false }

// A Pack with one full packet, which is a whole turn.
func testScheduledPack(key sendSchedulingKey) *SendPack {
	return testScheduledPackOf(key, DefaultMtu)
}

func testScheduledPackOf(key sendSchedulingKey, byteCount int) *SendPack {
	return &SendPack{schedulingKey: key, Frames: []*protocol.Frame{{MessageBytes: make([]byte, byteCount)}}}
}

func TestSendPackSchedulerRoundRobinsActiveFlows(t *testing.T) {
	bulkKey := testSendSchedulingKey(1000)
	interactiveKey := testSendSchedulingKey(2000)
	bulk1 := testScheduledPack(bulkKey)
	bulk2 := testScheduledPack(bulkKey)
	bulk3 := testScheduledPack(bulkKey)
	interactive1 := testScheduledPack(interactiveKey)
	interactive2 := testScheduledPack(interactiveKey)

	scheduler := newSendPackScheduler()
	scheduler.Push(bulk1)
	scheduler.Push(bulk2)
	scheduler.Push(bulk3)
	scheduler.Push(interactive1)
	scheduler.Push(interactive2)

	want := []*SendPack{bulk1, interactive1, bulk2, interactive2, bulk3}
	for index, wantPack := range want {
		got := scheduler.TakeEligible(nothingHeld, func(*SendPack) bool { return true })
		if got != wantPack {
			t.Fatalf("scheduled pack %d = %p, want %p", index, got, wantPack)
		}
	}
	if scheduler.Len() != 0 {
		t.Fatalf("scheduler retained %d packs after complete drain", scheduler.Len())
	}
}

// Every carrier gives its connections turns, in the order they came, and each
// connection keeps its own order.
func TestSendPackSchedulerTakesInTurn(t *testing.T) {
	scheduler := newSendPackScheduler()
	bulkKey := testSendSchedulingKey(1000)
	interactiveKey := testSendSchedulingKey(2000)
	bulk1 := testScheduledPack(bulkKey)
	bulk2 := testScheduledPack(bulkKey)
	interactive1 := testScheduledPack(interactiveKey)
	bulk3 := testScheduledPack(bulkKey)
	interactive2 := testScheduledPack(interactiveKey)
	for _, pack := range []*SendPack{bulk1, bulk2, interactive1, bulk3, interactive2} {
		scheduler.Push(pack)
	}

	held := func(*SendPack) bool { return false }
	eligible := func(*SendPack) bool { return true }
	for _, expected := range []*SendPack{bulk1, interactive1, bulk2, interactive2, bulk3} {
		if next := scheduler.nextInTurn(held); next != expected {
			t.Fatalf("next in turn = %p, want %p", next, expected)
		}
		if got := scheduler.TakeInTurn(held, eligible); got != expected {
			t.Fatalf("taken in turn = %p, want %p", got, expected)
		}
	}
	if scheduler.Len() != 0 || scheduler.FifoHead() != nil || scheduler.nextInTurn(held) != nil {
		t.Fatalf("scheduler retained %d packs after complete drain", scheduler.Len())
	}
}

// On every kind of carrier the small Packs of a flow share a turn as long as they fit in
// one full packet, also when one that was taken could not be written and came back.
func TestSmallPacksShareATurnThatFitsInAFullPacket(t *testing.T) {
	const small = DefaultMtu / 4
	held := func(*SendPack) bool { return false }
	eligible := func(*SendPack) bool { return true }
	for _, c := range []struct {
		name string
		take func(scheduler *sendPackScheduler) *SendPack
	}{
		{"in turn", func(scheduler *sendPackScheduler) *SendPack { return scheduler.TakeInTurn(held, eligible) }},
		{"in turn after it came back", func(scheduler *sendPackScheduler) *SendPack {
			scheduler.PutBack(scheduler.TakeInTurn(held, eligible))
			return scheduler.TakeInTurn(held, eligible)
		}},
		{"eligible", func(scheduler *sendPackScheduler) *SendPack { return scheduler.TakeEligible(held, eligible) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			scheduler := newSendPackScheduler()
			for range 10 {
				scheduler.Push(testScheduledPackOf(testSendSchedulingKey(1000), small))
			}
			for range 3 {
				scheduler.Push(testScheduledPackOf(testSendSchedulingKey(2000), 3*DefaultMtu))
				scheduler.Push(testScheduledPack(testSendSchedulingKey(3000)))
			}
			ports := []uint16{}
			for 0 < scheduler.Len() {
				ports = append(ports, c.take(scheduler).schedulingKey.ipFlow.sourcePort)
			}
			if want := []uint16{1000, 1000, 1000, 1000, 2000, 3000, 1000, 1000, 1000, 1000, 2000, 3000, 1000, 1000, 2000, 3000}; !slices.Equal(ports, want) {
				t.Errorf("the flows' Packs left as %v, want %v", ports, want)
			}
		})
	}
}

// No flow has more in its turn than what fits in one full packet, or one larger message,
// and a close right behind that, whatever else it has waiting that can't be sent yet, and
// whatever was put back before.
func TestTurnHoldsNoMoreThanFitsInAFullPacket(t *testing.T) {
	data := func(byteCount int) func() *SendPack {
		return func() *SendPack { return testScheduledPackOf(testSendSchedulingKey(1000), byteCount) }
	}
	ack := func() *SendPack {
		sendPack := data(40)()
		sendPack.pureTcpAck = true
		return sendPack
	}
	end := func() *SendPack {
		sendPack := data(40)()
		sendPack.tcpOrderBarrier = true
		return sendPack
	}
	// one message takes them all, which is settled only when it is written
	group := func() *SendPack {
		sendPack := data(40)()
		sendPack.logicalGroup = true
		for len(sendPack.Frames) < 8 {
			sendPack.Frames = append(sendPack.Frames, sendPack.Frames[0])
		}
		return sendPack
	}
	held := func(sendPack *SendPack) bool { return sendPack.pureTcpAck }
	eligible := func(*SendPack) bool { return true }
	for name, c := range map[string]struct{ first, then []func() *SendPack }{
		"small":                               {nil, []func() *SendPack{data(200)}},
		"small behind a held acknowledgement": {[]func() *SendPack{ack}, []func() *SendPack{data(200)}},
		"half a packet behind a held acknowledgement":   {[]func() *SendPack{ack}, []func() *SendPack{data(700)}},
		"almost a packet behind a held acknowledgement": {[]func() *SendPack{ack}, []func() *SendPack{data(1200)}},
		"held acknowledgements between data":            {nil, []func() *SendPack{data(500), ack, data(300)}},
		"small and half a packet by turns":              {nil, []func() *SendPack{data(60), data(600)}},
		"small packets and large messages by turns":     {nil, []func() *SendPack{data(60), data(8 * DefaultMtu)}},
		"data and closes by turns":                      {nil, []func() *SendPack{data(1250), end, data(1230), end}},
		"groups of acknowledgements":                    {nil, []func() *SendPack{group}},
	} {
		for carrier, take := range map[string]func(*sendPackScheduler) *SendPack{
			"in turn":  func(scheduler *sendPackScheduler) *SendPack { return scheduler.TakeInTurn(held, eligible) },
			"eligible": func(scheduler *sendPackScheduler) *SendPack { return scheduler.TakeEligible(held, eligible) },
			"in turn after it came back": func(scheduler *sendPackScheduler) *SendPack {
				if sendPack := scheduler.TakeInTurn(held, eligible); sendPack != nil {
					scheduler.PutBack(sendPack)
				}
				return scheduler.TakeInTurn(held, eligible)
			},
		} {
			t.Run(name+", "+carrier, func(t *testing.T) {
				scheduler, other := newSendPackScheduler(), testSendSchedulingKey(2000)
				for _, sendPack := range c.first {
					scheduler.Push(sendPack())
				}
				for index := range 48 {
					scheduler.Push(c.then[index%len(c.then)]())
					scheduler.Push(testScheduledPack(other))
				}
				turnByteCount, taken := ByteCount(0), 0
				for sendPack := take(scheduler); sendPack != nil; sendPack = take(scheduler) {
					taken += 1
					if sendPack.schedulingKey == other {
						turnByteCount = 0
						continue
					}
					byteCount := MessageByteCount(sendPack.Frames)
					if 0 < turnByteCount && DefaultMtu < turnByteCount+byteCount && !sendPack.tcpOrderBarrier && scheduler.flows[other] != nil {
						t.Fatalf("the flow sends %d bytes after %d while another one waits", byteCount, turnByteCount)
					}
					turnByteCount += byteCount
				}
				if taken < 48 {
					t.Errorf("premise: %d Packs left", taken)
				}
			})
		}
	}
}

// A flow that can send nothing more ends its turn, although it still holds what waits for
// room. Otherwise it would go before the others each time that it gets something to send.
func TestTurnEndsWhenTheRestIsHeld(t *testing.T) {
	first, second := testSendSchedulingKey(1000), testSendSchedulingKey(2000)
	held := func(sendPack *SendPack) bool { return sendPack.pureTcpAck }
	eligible := func(*SendPack) bool { return true }
	for name, take := range map[string]func(*sendPackScheduler) *SendPack{
		"in turn":  func(scheduler *sendPackScheduler) *SendPack { return scheduler.TakeInTurn(held, eligible) },
		"eligible": func(scheduler *sendPackScheduler) *SendPack { return scheduler.TakeEligible(held, eligible) },
	} {
		t.Run(name, func(t *testing.T) {
			scheduler := newSendPackScheduler()
			ack := testScheduledPackOf(first, 40)
			ack.pureTcpAck = true
			scheduler.Push(ack)
			for range 4 {
				scheduler.Push(testScheduledPack(second))
			}
			ports := []uint16{}
			for range 8 {
				if len(scheduler.flows[first].packs) == 1 {
					scheduler.Push(testScheduledPackOf(first, 200))
				}
				ports = append(ports, take(scheduler).schedulingKey.ipFlow.sourcePort)
			}
			if want := []uint16{1000, 2000, 1000, 2000, 1000, 2000, 1000, 2000}; !slices.Equal(ports, want) {
				t.Errorf("the flows' Packs left as %v, want %v", ports, want)
			}
		})
	}
}

// sharedLane is a scheduler with the places of a phone's lane, where eight uploads have
// messages waiting that are each as long as four datagrams. next takes the next message,
// gives an upload that sent one another, and returns the port.
type sharedLane struct {
	t         *testing.T
	scheduler *sendPackScheduler
	takeNext  func() *SendPack
}

const (
	sharedLaneUploadCount = 8
	sharedLanePlaceCount  = 21
	sharedLaneFirstUpload = 1000
	sharedLaneDatagram    = 1000
	sharedLaneUpload      = 4 * sharedLaneDatagram
)

func testDatagramKey(port uint16) sendSchedulingKey {
	key := testSendSchedulingKey(port)
	key.ipFlow.protocol = IpProtocolUdp
	return key
}

func (self *sharedLane) push(port uint16, ipProtocol IpProtocol) {
	key := testSendSchedulingKey(port)
	key.ipFlow.protocol = ipProtocol
	sendPack := testScheduledPack(key)
	sendPack.ackTarget = &parsedPacketGroup{}
	byteCount := sharedLaneDatagram
	if ipProtocol == IpProtocolTcp {
		sendPack.Ack, byteCount = true, sharedLaneUpload
	}
	sendPack.Frames = []*protocol.Frame{{MessageBytes: make([]byte, byteCount)}}
	self.scheduler.Push(sendPack)
}

func (self *sharedLane) next() uint16 {
	self.t.Helper()
	sendPack := self.takeNext()
	if sendPack == nil {
		self.t.Fatal("nothing was taken")
	}
	port := sendPack.schedulingKey.ipFlow.sourcePort
	if sendPack.Ack {
		self.push(port, IpProtocolTcp)
	}
	return port
}

// Runs test on every kind of carrier. Where a message that could not be written keeps
// its turn, each one is taken, returned and taken again.
func testSharedLane(t *testing.T, test func(t *testing.T, lane *sharedLane)) {
	eligible := func(*SendPack) bool { return true }
	held := func(*SendPack) bool { return false }
	for name, takeNext := range map[string]func(*sendPackScheduler) *SendPack{
		"in turn": func(scheduler *sendPackScheduler) *SendPack {
			sendPack := scheduler.TakeInTurn(held, eligible)
			scheduler.PutBack(sendPack)
			if again := scheduler.TakeInTurn(held, eligible); again != sendPack {
				t.Fatalf("after its return a message of %d was followed by one of %d", sendPack.schedulingKey.ipFlow.sourcePort, again.schedulingKey.ipFlow.sourcePort)
			}
			return sendPack
		},
		"eligible": func(scheduler *sendPackScheduler) *SendPack { return scheduler.TakeEligible(held, eligible) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				scheduler := newSendPackScheduler()
				scheduler.datagramsFirst = true
				lane := &sharedLane{t: t, scheduler: scheduler, takeNext: func() *SendPack { return takeNext(scheduler) }}
				for index := range 2 * sharedLaneUploadCount {
					lane.push(sharedLaneFirstUpload+uint16(index%sharedLaneUploadCount), IpProtocolTcp)
				}
				test(t, lane)
			})
		})
	}
}

// A call that sends a packet for every three messages of the lane has each of them
// leave as one of the next two, though eight uploads have data waiting.
func TestCallsPacketsLeaveBetweenThoseOfUploads(t *testing.T) {
	testSharedLane(t, func(t *testing.T, lane *sharedLane) {
		uploads := map[uint16]int{}
		for packet := range 300 {
			lane.push(3000, IpProtocolUdp)
			waited := 0
			for messages := range 3 {
				if port := lane.next(); port != 3000 {
					uploads[port] += 1
				} else {
					waited = messages + 1
				}
			}
			if waited == 0 || 2 < waited {
				t.Fatalf("packet %d of the call left as message %d of the three after it came", packet, waited)
			}
		}
		for port, count := range uploads {
			if count < 600/sharedLaneUploadCount-1 {
				t.Errorf("upload %d sent %d of 600 messages, want an eighth", port, count)
			}
		}
	})
}

// What a call sent while the lane stood still fills its places. It keeps its messages
// until that has left, and the later packets don't wait again.
func TestCallCatchesUpAfterItsLaneStoodStill(t *testing.T) {
	testSharedLane(t, func(t *testing.T, lane *sharedLane) {
		waiting := 0
		for range sharedLanePlaceCount {
			lane.push(3000, IpProtocolUdp)
			waiting += 1
		}
		for message := range 300 {
			if lane.next() == 3000 {
				waiting -= 1
			}
			if message%3 == 2 && waiting < sharedLanePlaceCount {
				lane.push(3000, IpProtocolUdp)
				waiting += 1
			}
		}
		if 1 < waiting {
			t.Errorf("%d packets of the call wait after 300 messages, want at most 1", waiting)
		}
	})
}

// A call's packet passes the messages of uploads that wait in its lane, though they have
// every place. It passes no earlier packet of a call, neither one that is being sent nor
// one that has a place or waits for it.
func TestCallsPacketPassesOnlyMessagesOfOthers(t *testing.T) {
	admission := newSendPackAdmission(3)
	upload, other, datagram := sendSchedulingKey{upload: true}, sendSchedulingKey{}, sendSchedulingKey{datagram: true}
	for range 3 {
		for _, key := range []sendSchedulingKey{upload, other} {
			if acquired, _, _ := admission.tryAcquire(key, false); !acquired {
				t.Fatal("no place in an empty lane")
			}
		}
	}
	passes := func(want bool, when string) {
		t.Helper()
		if passed := admission.tryAcquirePassing(datagram); passed != want {
			t.Errorf("a call's packet passed: %t, %s", passed, when)
		}
	}
	passes(true, "beside messages of others")
	passes(false, "while an earlier one is sent")
	admission.release(datagram)
	_, _, waiter := admission.tryAcquire(datagram, true)
	passes(false, "while an earlier one waits for a place")
	admission.release(other)
	if !waiter.granted {
		t.Error("the packet that waited did not get the place that came free")
	}
	passes(false, "while an earlier one has a place")
	admission.release(datagram)
	passes(true, "after the earlier ones have left")
	admission.release(datagram)
	admission.close()
	passes(false, "in a lane that has ended")
	if admission.count != 5 || admission.uploadCount != 3 {
		t.Errorf("%d places are taken, %d of them by uploads, want 5 and 3", admission.count, admission.uploadCount)
	}
}

// A message that was taken and not written is next again, ahead of the turns
// that came after it, and in its own connection's order.
func TestSendPackSchedulerPutBackKeepsTheTurn(t *testing.T) {
	first, second, third := testSendSchedulingKey(1000), testSendSchedulingKey(2000), testSendSchedulingKey(3000)
	first1, first2 := testScheduledPack(first), testScheduledPack(first)
	second1 := testScheduledPack(second)
	third1 := testScheduledPack(third)
	scheduler := newSendPackScheduler()
	for _, pack := range []*SendPack{first1, first2, second1, third1} {
		scheduler.Push(pack)
	}
	held := func(*SendPack) bool { return false }
	eligible := func(*SendPack) bool { return true }
	// one message of the first connection's two packs and the second's one
	message := []*SendPack{scheduler.TakeInTurn(held, eligible)}
	for scheduler.Len() != 1 {
		message = append(message, scheduler.take(held, scheduler.nextToJoin(first, held)))
	}
	if !slices.Equal(message, []*SendPack{first1, first2, second1}) {
		t.Fatal("the message did not join its own connection's next pack and then the next in turn")
	}
	for index := len(message) - 1; 0 <= index; index -= 1 {
		scheduler.PutBack(message[index])
	}
	for _, expected := range []*SendPack{first1, second1, third1, first2} {
		if got := scheduler.TakeInTurn(held, eligible); got != expected {
			t.Fatalf("after the return, taken in turn = %p, want %p", got, expected)
		}
	}
	if scheduler.Len() != 0 {
		t.Fatalf("remaining Pack count = %d, want 0", scheduler.Len())
	}
}

func TestSendPackSchedulerCoalescesOnlySameFlow(t *testing.T) {
	bulkKey := testSendSchedulingKey(1000)
	interactiveKey := testSendSchedulingKey(2000)
	bulk1 := testScheduledPack(bulkKey)
	interactive := testScheduledPack(interactiveKey)
	bulk2 := testScheduledPack(bulkKey)

	scheduler := newSendPackScheduler()
	scheduler.Push(bulk1)
	scheduler.Push(interactive)
	scheduler.Push(bulk2)
	if got := scheduler.TakeEligible(nothingHeld, func(*SendPack) bool { return true }); got != bulk1 {
		t.Fatalf("first scheduled pack = %p, want first bulk %p", got, bulk1)
	}
	if got := scheduler.nextInFlow(bulkKey); got != bulk2 {
		t.Fatalf("same-flow coalescer = %p, want second bulk %p", got, bulk2)
	}
	scheduler.take(nothingHeld, bulk2)
	if got := scheduler.TakeEligible(nothingHeld, func(*SendPack) bool { return true }); got != interactive {
		t.Fatalf("remaining scheduled pack = %p, want interactive %p", got, interactive)
	}
}

func TestSendPackSchedulerEligibilityObservesFlowHeadPack(t *testing.T) {
	scheduler := newSendPackScheduler()
	bulkKey := testSendSchedulingKey(1000)
	interactiveKey := testSendSchedulingKey(2000)
	bulk := testScheduledPack(bulkKey)
	bulk.Ack = true
	interactive := testScheduledPack(interactiveKey)
	interactive.Ack = false
	scheduler.Push(bulk)
	scheduler.Push(interactive)

	noAckEligible := func(sendPack *SendPack) bool { return !sendPack.Ack }
	if !scheduler.HasEligible(nothingHeld, noAckEligible) {
		t.Fatal("NoAck flow head was not eligible behind an Ack-required flow")
	}
	if got := scheduler.TakeEligible(nothingHeld, noAckEligible); got != interactive {
		t.Fatalf("eligible Pack = %p, want NoAck interactive %p", got, interactive)
	}
	if head := scheduler.FifoHead(); head != bulk {
		t.Fatalf("FIFO head = %p, want blocked Ack Pack %p", head, bulk)
	}
	if got := scheduler.TakeInTurn(func(*SendPack) bool { return false }, noAckEligible); got != nil {
		t.Fatalf("a carrier that takes the next in turn bypassed the blocked one with %p", got)
	}
}

func TestSendPackAdmissionReservesSlotForNewFlow(t *testing.T) {
	bulkKey := testSendSchedulingKey(1000)
	interactiveKey := testSendSchedulingKey(2000)
	admission := newSendPackAdmission(4)
	for count := range 3 {
		acquired, closed, _ := admission.tryAcquire(bulkKey, false)
		if !acquired || closed {
			t.Fatalf("bulk admission %d = acquired %t closed %t", count, acquired, closed)
		}
	}
	if acquired, closed, _ := admission.tryAcquire(bulkKey, false); acquired || closed {
		t.Fatalf("fourth bulk admission = acquired %t closed %t, want reserved", acquired, closed)
	}
	if acquired, closed, _ := admission.tryAcquire(interactiveKey, false); !acquired || closed {
		t.Fatalf("interactive reserve = acquired %t closed %t", acquired, closed)
	}
	if acquired, closed, _ := admission.tryAcquire(testSendSchedulingKey(3000), false); acquired || closed {
		t.Fatalf("admission beyond total cap = acquired %t closed %t", acquired, closed)
	}

	admission.release(bulkKey)
	if acquired, closed, _ := admission.tryAcquire(bulkKey, false); !acquired || closed {
		t.Fatalf("bulk admission after release = acquired %t closed %t", acquired, closed)
	}
}

// A waiter can be granted a slot just as its caller gives up. Abandoning it
// passes the slot to the next waiter rather than losing it; abandoning a
// waiter not yet granted only takes it out of the queue.
func TestSendPackAdmissionAbandonedGrantPassesToNextWaiter(t *testing.T) {
	key := sendSchedulingKey{}
	admission := newSendPackAdmission(1)
	if acquired, closed, _ := admission.tryAcquire(key, false); !acquired || closed {
		t.Fatalf("holder admission = acquired %t closed %t", acquired, closed)
	}
	if acquired, closed, waiter := admission.tryAcquire(key, false); acquired || closed || waiter != nil {
		t.Fatalf("full admission without waiting = acquired %t closed %t waiter %p", acquired, closed, waiter)
	}
	_, _, first := admission.tryAcquire(key, true)
	_, _, second := admission.tryAcquire(key, true)
	_, _, third := admission.tryAcquire(key, true)
	if first == nil || second == nil || third == nil {
		t.Fatal("full admission did not queue its waiters")
	}
	granted := func(waiter *sendPackAdmissionWaiter) bool {
		select {
		case <-waiter.ready:
			return waiter.granted
		default:
			return false
		}
	}

	admission.abandon(second)
	admission.release(key)
	if !granted(first) || granted(second) || granted(third) {
		t.Fatal("release did not grant the oldest waiter alone")
	}
	admission.abandon(first)
	if granted(second) || !granted(third) {
		t.Fatal("abandoned grant did not pass to the next waiter in the queue")
	}
	if admission.count != 1 || len(admission.waiters) != 0 {
		t.Fatalf("admission after the hand-off holds %d slots and %d waiters, want 1 and 0", admission.count, len(admission.waiters))
	}
	admission.release(key)
	if admission.count != 0 {
		t.Fatalf("admission holds %d slots after every slot released", admission.count)
	}
}

func TestSendSequencePackAdmissionUsesFullCapacityWithoutFlowIsolation(t *testing.T) {
	sequence := &SendSequence{
		ctx:           context.Background(),
		packAdmission: newSendPackAdmission(4),
	}
	key := testSendSchedulingKey(1000)
	var sendPacks []*SendPack
	for index := range 4 {
		sendPack := testScheduledPack(key)
		acquired, err, _ := sequence.acquirePackAdmission(sendPack, 0)
		if err != nil || !acquired {
			t.Fatalf("Pack %d admission = %t, %v", index, acquired, err)
		}
		sendPacks = append(sendPacks, sendPack)
	}
	if acquired, err, _ := sequence.acquirePackAdmission(testScheduledPack(key), 0); err != nil || acquired {
		t.Fatalf("Pack beyond total capacity = %t, %v", acquired, err)
	}
	for _, sendPack := range sendPacks {
		sendPack.releaseAdmission()
	}
}

func TestSendSequencePackAdmissionReservesFlowSlotWhenIsolated(t *testing.T) {
	sequence := &SendSequence{
		ctx:           context.Background(),
		packAdmission: newSendPackAdmission(4),
	}
	sequence.flowIsolation.Store(true)
	bulkKey := testSendSchedulingKey(1000)
	interactiveKey := testSendSchedulingKey(2000)
	var sendPacks []*SendPack
	for index := range 3 {
		sendPack := testScheduledPack(bulkKey)
		acquired, err, _ := sequence.acquirePackAdmission(sendPack, 0)
		if err != nil || !acquired {
			t.Fatalf("bulk Pack %d admission = %t, %v", index, acquired, err)
		}
		sendPacks = append(sendPacks, sendPack)
	}
	if acquired, err, _ := sequence.acquirePackAdmission(testScheduledPack(bulkKey), 0); err != nil || acquired {
		t.Fatalf("bulk Pack in reserved slot = %t, %v", acquired, err)
	}
	interactivePack := testScheduledPack(interactiveKey)
	if acquired, err, _ := sequence.acquirePackAdmission(interactivePack, 0); err != nil || !acquired {
		t.Fatalf("interactive Pack reserve = %t, %v", acquired, err)
	}
	sendPacks = append(sendPacks, interactivePack)
	for _, sendPack := range sendPacks {
		sendPack.releaseAdmission()
	}
}

func TestRawSendPackRecycleReleasesAdmission(t *testing.T) {
	key := testSendSchedulingKey(1000)
	admission := newSendPackAdmission(1)
	acquired, closed, _ := admission.tryAcquire(key, false)
	if !acquired || closed {
		t.Fatalf("initial admission = acquired %t closed %t", acquired, closed)
	}
	pool := make(chan *SendPack, 1)
	sendPack := &SendPack{
		schedulingKey: key,
		admission:     admission,
		admissionKey:  key,
		rawPool:       pool,
	}
	sendPack.releaseRaw()
	if recycled := <-pool; recycled != sendPack {
		t.Fatalf("recycled pack = %p, want %p", recycled, sendPack)
	}
	if acquired, closed, _ := admission.tryAcquire(key, false); !acquired || closed {
		t.Fatalf("admission after raw recycle = acquired %t closed %t", acquired, closed)
	}
}

func TestSendFlightControllerReservesMessageForNewFlow(t *testing.T) {
	settings := DefaultSendBufferSettings()
	settings.UnreliableInitialFlightByteCount = 4096
	settings.UnreliableMinimumFlightByteCount = 4096
	settings.UnreliableMaximumFlightByteCount = 4096
	settings.UnreliableInitialFlightMessageCount = 4
	settings.UnreliableMinimumFlightMessageCount = 4
	settings.UnreliableMaximumFlightMessageCount = 4
	controller := newSendFlightController(settings)
	controller.applyPolicy(transferFlightPolicySnapshot{
		generation:  1,
		limited:     true,
		flowReserve: true,
	})
	bulkKey := testSendSchedulingKey(1000)
	interactiveKey := testSendSchedulingKey(2000)

	for range 4 {
		if !controller.canSendForKey(bulkKey) {
			t.Fatal("bulk flow closed before reaching the ordinary total cap")
		}
		controller.sendForKey(100, bulkKey)
	}
	if controller.canSendForKey(bulkKey) {
		t.Fatal("bulk flow exceeded the ordinary total cap")
	}
	if !controller.canSendForKey(interactiveKey) {
		t.Fatal("new interactive flow could not consume on-demand reserve")
	}
	if reserved := controller.sendForKey(100, interactiveKey); !reserved {
		t.Fatal("interactive message was not marked as the on-demand reserve")
	}
	if controller.canSendForKey(testSendSchedulingKey(3000)) {
		t.Fatal("controller admitted more than one on-demand reserve")
	}

	controller.acknowledgeForKey(100, interactiveKey, true)
	if controller.canSendForKey(bulkKey) {
		t.Fatal("full ordinary bulk flight reopened without a bulk acknowledgement")
	}
	controller.acknowledgeForKey(100, bulkKey, false)
	if !controller.canSendForKey(bulkKey) {
		t.Fatal("bulk flow did not reopen after one ordinary acknowledgement")
	}
}

// A page's small packets each stand alone in their connection's queue. They
// pass the scheduler without an allocation for each.
func TestSendPackSchedulerAllocatesNothingForSmallPackets(t *testing.T) {
	scheduler := newSendPackScheduler()
	packs := make([]*SendPack, 250)
	for i := range packs {
		packs[i] = &SendPack{schedulingKey: ipSendSchedulingKey(&IpPath{
			Version: 4, Protocol: IpProtocolTcp,
			SourceIp: []byte{192, 0, 2, 1}, SourcePort: 1000 + i,
			DestinationIp: []byte{198, 51, 100, 1}, DestinationPort: 443,
		})}
	}
	none := func(*SendPack) bool { return false }
	every := func(*SendPack) bool { return true }
	next := 0
	message := func() {
		for i := range 8 {
			scheduler.Push(packs[(next+i)%len(packs)])
		}
		for i := range 8 {
			if sendPack := scheduler.TakeInTurn(none, every); sendPack != packs[(next+i)%len(packs)] {
				t.Fatalf("packet %d of the message is not the next one", i)
			}
		}
		next += 8
	}
	message()
	if count := testing.AllocsPerRun(1000, message); count != 0 {
		t.Fatalf("a message of 8 small packets allocates %v times", count)
	}
}

// A connect, close or reset leaves right behind the data before it and costs
// its connection no turn. Alone it has a turn as data has, and repeats share that
// as other small packets do.
func TestSendPackSchedulerClosesInTheTurnOfTheDataBefore(t *testing.T) {
	const data, barrier = false, true
	for _, c := range []struct {
		name string
		// what one connection has waiting, and how many Packs of the other one,
		// which has only data, leave before each of its own
		waiting []bool
		before  []int
	}{
		{"data and a close", []bool{data, barrier}, []int{0, 0}},
		{"data, a close and a reset", []bool{data, barrier, barrier}, []int{0, 0, 1}},
		{"two data and a close", []bool{data, data, barrier}, []int{0, 1, 1}},
		{"a connect and data", []bool{barrier, data}, []int{0, 1}},
		{"a connect, data and a close", []bool{barrier, data, barrier}, []int{0, 1, 1}},
		{"repeated closes", []bool{barrier, barrier, barrier, barrier}, []int{0, 0, 0, 0}},
	} {
		t.Run(c.name, func(t *testing.T) {
			scheduler := newSendPackScheduler()
			key := func(port int) sendSchedulingKey {
				return ipSendSchedulingKey(&IpPath{Version: 4, Protocol: IpProtocolTcp,
					SourceIp: []byte{192, 0, 2, 1}, SourcePort: port,
					DestinationIp: []byte{198, 51, 100, 1}, DestinationPort: 443})
			}
			own := []*SendPack{}
			for _, tcpOrderBarrier := range c.waiting {
				byteCount := DefaultMtu
				if tcpOrderBarrier {
					byteCount = 40
				}
				own = append(own, testScheduledPackOf(key(1000), byteCount))
				own[len(own)-1].tcpOrderBarrier = tcpOrderBarrier
				scheduler.Push(own[len(own)-1])
			}
			for range len(c.waiting) + 1 {
				scheduler.Push(testScheduledPack(key(2000)))
			}
			others, before := 0, []int{}
			for 0 < scheduler.Len() {
				sendPack := scheduler.TakeInTurn(func(*SendPack) bool { return false }, func(*SendPack) bool { return true })
				if sendPack.schedulingKey == key(2000) {
					others += 1
					continue
				}
				if sendPack != own[len(before)] {
					t.Fatalf("Pack %d of the connection left out of order", len(before))
				}
				before = append(before, others)
			}
			if !slices.Equal(before, c.before) {
				t.Errorf("%v Packs of the other connection left before each, want %v", before, c.before)
			}
		})
	}
}

// What cannot be sent yet is passed on every kind of carrier, and what comes after it has
// the turn: of its own connection first, then of the next one. The same for what may join.
// So a request doesn't wait until its connection's acknowledgement before it finds room.
func TestSendPackSchedulerPassesWhatIsHeld(t *testing.T) {
	first, second := testSendSchedulingKey(1000), testSendSchedulingKey(2000)
	for _, test := range []struct {
		name  string
		held  []int // of the Packs first, first, second
		next  int
		other int // the next to join a message of a third flow
	}{
		{"nothing", nil, 0, 0},
		{"the first Pack of a flow", []int{0}, 1, 1},
		{"every Pack of a flow", []int{0, 1}, 2, 2},
		{"every Pack", []int{0, 1, 2}, -1, -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			scheduler := newSendPackScheduler()
			packs := []*SendPack{testScheduledPack(first), testScheduledPack(first), testScheduledPack(second)}
			for _, sendPack := range packs {
				scheduler.Push(sendPack)
			}
			held := func(sendPack *SendPack) bool {
				return slices.Contains(test.held, slices.Index(packs, sendPack))
			}
			// a nil Pack has the index -1
			if next := slices.Index(packs, scheduler.nextInTurn(held)); next != test.next {
				t.Errorf("Pack %d is next in turn, want %d", next, test.next)
			}
			if next := slices.Index(packs, scheduler.nextToJoin(testSendSchedulingKey(3000), held)); next != test.other {
				t.Errorf("Pack %d is next to join, want %d", next, test.other)
			}
			every := func(*SendPack) bool { return true }
			if eligible := scheduler.HasEligible(held, every); eligible != (0 <= test.next) {
				t.Errorf("a Pack may be taken: %t", eligible)
			}
			if next := slices.Index(packs, scheduler.TakeEligible(held, every)); next != test.next {
				t.Errorf("Pack %d is taken where flows are kept apart, want %d", next, test.next)
			}
		})
	}
}

// The scheduler keeps only a few KiB of the queues that were emptied.
func TestSendPackSchedulerKeepsLittleOfEmptiedQueues(t *testing.T) {
	scheduler := newSendPackScheduler()
	for port := range uint16(200) {
		for range 1 + port%64 {
			scheduler.Push(testScheduledPack(testSendSchedulingKey(1000 + port)))
		}
	}
	none := func(*SendPack) bool { return false }
	every := func(*SendPack) bool { return true }
	for scheduler.TakeInTurn(none, every) != nil {
	}
	places := 0
	for _, flow := range scheduler.spare {
		places += cap(flow.packs)
	}
	if scheduler.Len() != 0 || len(scheduler.flows) != 0 || len(scheduler.spare) == 0 ||
		sendPackSpareFlowCount < len(scheduler.spare) || sendPackSpareFlowCount*sendPackSpareFlowPackCount < places {
		t.Errorf("%d Packs and %d flows wait; %d emptied queues with room for %d Packs are kept, want at most %d with %d",
			scheduler.Len(), len(scheduler.flows), len(scheduler.spare), places,
			sendPackSpareFlowCount, sendPackSpareFlowCount*sendPackSpareFlowPackCount)
	}
}

// The target of a Pack that its caller may cancel, or, without a handoff, not.
// It counts how often it is asked.
type testScheduledTarget struct {
	handoff *preparedSendHandoff
	asked   int
}

func (self *testScheduledTarget) sendAckResult(ByteCount, error) {}

func (self *testScheduledTarget) preparedHandoff() *preparedSendHandoff {
	self.asked += 1
	return self.handoff
}

// A pass of the send loop asks no waiting Pack whether its caller canceled it
// when no caller can, so what waits does not slow the passes down.
func TestSendPackSchedulerAsksNoPackThatCannotBeCanceled(t *testing.T) {
	scheduler := newSendPackScheduler()
	targets := []*testScheduledTarget{}
	for i := range 256 {
		target := &testScheduledTarget{}
		targets = append(targets, target)
		scheduler.Push(&SendPack{schedulingKey: testSendSchedulingKey(uint16(1000 + i%4)), ackTarget: target})
	}
	for _, target := range targets {
		target.asked = 0
	}
	for range 10 {
		if canceled := scheduler.TakeCanceled(); canceled != nil {
			t.Fatal("a Pack that nobody canceled left as canceled")
		}
	}
	for i, target := range targets {
		if target.asked != 0 {
			t.Fatalf("10 passes asked waiting Pack %d %d times", i, target.asked)
		}
	}
}

// A canceled Pack is found wherever it waits and whatever left or came back
// before its caller canceled it.
func TestSendPackSchedulerTakesCanceledPacks(t *testing.T) {
	first, second := testSendSchedulingKey(1000), testSendSchedulingKey(2000)
	none, every := func(*SendPack) bool { return false }, func(*SendPack) bool { return true }
	take := func(scheduler *sendPackScheduler) *SendPack { return scheduler.TakeInTurn(none, every) }
	for _, test := range []struct {
		name string
		// what happens between the Packs' arrival and the cancellation
		before func(t *testing.T, scheduler *sendPackScheduler)
	}{
		{"waiting", func(*testing.T, *sendPackScheduler) {}},
		{"put back after its turn began", func(t *testing.T, scheduler *sendPackScheduler) {
			scheduler.PutBack(take(scheduler))
		}},
		{"put back in its flow", func(t *testing.T, scheduler *sendPackScheduler) {
			sendPack := take(scheduler)
			scheduler.PushFront(sendPack)
			scheduler.EndTurn(sendPack.schedulingKey)
		}},
		{"after others left", func(t *testing.T, scheduler *sendPackScheduler) {
			for range 2 {
				sendPack := take(scheduler)
				scheduler.PutBack(sendPack)
				if other := scheduler.TakeUnorderedEligible(func(sendPack *SendPack) bool { return sendPack.ackTarget == nil }); other == nil {
					t.Fatal("premise: no other Pack waits")
				}
			}
		}},
		{"after another prepared Pack left", func(t *testing.T, scheduler *sendPackScheduler) {
			sendPack := scheduler.nextInFlow(second)
			if sendPack == nil {
				t.Fatal("premise: no other prepared Pack waits")
			}
			scheduler.take(none, sendPack)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			scheduler := newSendPackScheduler()
			target := &testScheduledTarget{handoff: &preparedSendHandoff{}}
			prepared := &SendPack{schedulingKey: first, ackTarget: target}
			scheduler.Push(prepared)
			scheduler.Push(&SendPack{schedulingKey: second, ackTarget: &testScheduledTarget{handoff: &preparedSendHandoff{}}})
			for _, key := range []sendSchedulingKey{first, second, second} {
				scheduler.Push(testScheduledPack(key))
			}
			test.before(t, scheduler)
			if canceled := scheduler.TakeCanceled(); canceled != nil {
				t.Fatal("a Pack left as canceled before its caller canceled it")
			}
			count := scheduler.Len()
			target.handoff.cancelBeforeHandoff()
			if canceled := scheduler.TakeCanceled(); canceled != prepared {
				t.Fatalf("took %p, want the canceled Pack %p", canceled, prepared)
			}
			if canceled := scheduler.TakeCanceled(); canceled != nil || scheduler.Len() != count-1 {
				t.Fatalf("after the canceled Pack %d of %d wait, and another one left as canceled: %v", scheduler.Len(), count, canceled != nil)
			}
			scheduler.Drain(func(*SendPack) {})
			if scheduler.preparedCount != 0 {
				t.Errorf("an empty scheduler still expects %d Packs to be canceled", scheduler.preparedCount)
			}
		})
	}
}

// What the scheduler holds beside the Packs counts in the ledger, also what it
// keeps when nothing waits, and none of it once the sequence closed.
func TestSendPackSchedulerCountsWhatItHolds(t *testing.T) {
	heapByteCount := func() ByteCount {
		runtime.GC()
		runtime.GC()
		stats := runtime.MemStats{}
		runtime.ReadMemStats(&stats)
		return ByteCount(stats.HeapAlloc)
	}
	for _, test := range []struct {
		name                 string
		flowCount, packCount int
	}{
		{"one flow", 1, 256},
		{"a page beside downloads", 40, 256},
		{"every Pack its own flow", 256, 256},
		{"a flow of many", 1, 4096},
	} {
		t.Run(test.name, func(t *testing.T) {
			// many alike, so that nothing else on the heap matters
			const schedulerCount = 256
			budget := NewTransferMemoryBudget(mib(64))
			schedulers, sendPacks := make([]*sendPackScheduler, schedulerCount), make([]*SendPack, test.packCount)
			for i := range sendPacks {
				sendPacks[i] = testScheduledPack(testSendSchedulingKey(uint16(1000 + i%test.flowCount)))
			}
			for i := range schedulers {
				schedulers[i] = newCountedSendPackScheduler(budget)
			}
			// the scheduler itself is a part of its sequence
			empty := heapByteCount()
			check := func(when string, least ByteCount) {
				t.Helper()
				heap, counted := (heapByteCount()-empty)/schedulerCount, budget.CountedByteCount()/schedulerCount
				t.Logf("%s: %d bytes of the heap, %d counted", when, heap, counted)
				if heap < least || heap/10 < max(heap-counted, counted-heap) {
					t.Errorf("%s the scheduler counts %d bytes, want the %d it takes on the heap, within a tenth, and at least %d", when, counted, heap, least)
				}
			}
			for _, scheduler := range schedulers {
				for _, sendPack := range sendPacks {
					scheduler.Push(sendPack)
				}
			}
			check("while Packs wait", ByteCount(16*test.packCount))
			for _, scheduler := range schedulers {
				for range sendPacks {
					scheduler.TakeEligible(nothingHeld, func(*SendPack) bool { return true })
				}
			}
			check("when nothing waits", ByteCount(8*test.packCount))
			for _, scheduler := range schedulers {
				scheduler.Drain(func(*SendPack) {})
			}
			if counted := budget.CountedByteCount(); counted != 0 {
				t.Errorf("a closed sequence's scheduler still counts %d bytes", counted)
			}
			runtime.KeepAlive(sendPacks)
			runtime.KeepAlive(schedulers)
		})
	}
}

// Another app's stream and a call need two thirds of the lane between them, and eight
// uploads take what they get. Every packet of the two finds a place, and the uploads
// have the rest.
func TestAnotherAppsStreamKeepsItsPacketsBesideUploads(t *testing.T) {
	testSharedLane(t, func(t *testing.T, lane *sharedLane) {
		const byteCount = 3_000_000
		every := map[uint16]int{3000: 6 * sharedLaneDatagram, 3001: 2 * sharedLaneDatagram}
		sent, next, waiting, most, refused, uploaded := 0, map[uint16]int{}, 0, 0, 0, 0
		for sent < byteCount {
			for port := range every {
				for ; next[port] <= sent; next[port] += every[port] {
					if waiting == sharedLanePlaceCount {
						refused += 1
						continue
					}
					lane.push(port, IpProtocolUdp)
					waiting += 1
				}
			}
			most = max(most, waiting)
			if lane.next() < 3000 {
				sent += sharedLaneUpload
				uploaded += sharedLaneUpload
			} else {
				sent += sharedLaneDatagram
				waiting -= 1
			}
		}
		if refused != 0 {
			t.Errorf("%d packets of the call and the other app found no place, and %d waited at most", refused, most)
		}
		if uploaded < byteCount*3/10 {
			t.Errorf("the uploads sent %d of %d bytes, want the third that the others leave", uploaded, byteCount)
		}
	})
}

// However many datagrams there are, uploads go on, and small ones as well as long ones.
// The flows of datagrams share what they get, so a call beside a stream that takes every
// place still has its packets leave at once.
func TestUploadsGoOnBesideAStreamThatNeverEnds(t *testing.T) {
	testSharedLane(t, func(t *testing.T, lane *sharedLane) {
		const flowCount, messageCount = 10, 4000
		for index := range sharedLanePlaceCount - 1 {
			lane.push(3000+uint16(index%flowCount), IpProtocolUdp)
		}
		sent, datagrams, uploads, callWaits := map[uint16]int{}, 0, 0, -1
		for message := range messageCount {
			if callWaits < 0 && message%50 == 0 {
				lane.push(4000, IpProtocolUdp)
				callWaits = 0
			}
			port := lane.next()
			if 0 <= callWaits {
				callWaits += 1
			}
			switch {
			case port < 3000:
				uploads += 1
			case port == 4000:
				if flowCount+2 < callWaits {
					t.Fatalf("a packet of the call was message %d after it came, beside %d other flows", callWaits, flowCount)
				}
				callWaits = -1
				datagrams += 1
			default:
				datagrams += 1
				sent[port] += 1
				lane.push(port, IpProtocolUdp)
			}
			if datagramTurnShare*(uploads*sharedLaneUpload+int(datagramTurnMaxByteCount)) < datagrams*sharedLaneDatagram {
				t.Fatalf("after %d messages the uploads sent %d bytes and the datagrams %d", message+1, uploads*sharedLaneUpload, datagrams*sharedLaneDatagram)
			}
		}
		for index := range flowCount {
			if count := sent[3000+uint16(index)]; count < datagrams/flowCount*9/10-2 {
				t.Errorf("flow %d sent %d of the %d datagrams of ten", index, count, datagrams)
			}
		}
	})
}
