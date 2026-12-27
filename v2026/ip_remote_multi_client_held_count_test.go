// What the ledger counts for an app's packets goes back to where it began, over
// many connections with losses between them. The test runs a real multi client
// over in-process providers (newReraceHarness) in a synctest bubble.
package connect

import (
	"bytes"
	"context"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const (
	heldCountTestConnectionCount = 200
	heldCountTestGroupCount      = 16
	// one frame in this many is lost, each way
	heldCountTestLossOneIn = 10
	// the test destinations that one exit answers (connectAt)
	heldCountTestPinnedIndex = 130
	heldCountTestPinnedCount = 40
	// the destinations of the connections that race while an exit fails
	heldCountTestRacedIndex = 180
	// The most that a lane's scheduler may keep here, for 8 flows with packets
	// waiting at once: the index of the flows 576 (8 slots of 64 bytes and 8 control
	// bytes, as the heap sizes them), 8 queues of 80 with room for 8 packets each
	// 1152, and three lists of 16 pointers 384. The connections send one after the
	// other, so one flow waits at a time, and a lane keeps less than half of it.
	heldCountTestSchedulerMaxByteCount = ByteCount(576 + 1152 + 384)
)

// Carries the frames of one direction between an exit and its source clients,
// and loses some of them. Each source client has a fixed seed, so its n-th frame
// is lost in every run or in none. Safe for concurrent use.
type heldCountTestRelay struct {
	seed uint64
	// one frame in this many is lost, none for 0
	lossOneIn atomic.Int64
	lostCount atomic.Int64
	// while held no frame passes, and the writer of the next one waits
	stall      *reraceProviderHold
	relayCount atomic.Uint64
}

// Implements reraceProviderRelay.
func (self *heldCountTestRelay) relay(ctx context.Context, from <-chan []byte, to chan<- []byte) {
	random := rand.New(rand.NewPCG(self.seed, self.relayCount.Add(1)))
	for {
		stalled, changed := self.stall.snapshot()
		next := from
		if stalled {
			next = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case frame := <-next:
			if oneIn := self.lossOneIn.Load(); 0 < oneIn && random.Int64N(oneIn) == 0 {
				self.lostCount.Add(1)
				MessagePoolReturn(frame)
				continue
			}
			select {
			case <-ctx.Done():
				MessagePoolReturn(frame)
				return
			case to <- frame:
			}
		}
	}
}

// Three exits whose clients count in one ledger, root. The lanes of exit "c"
// have no queue: a send there is counted, and then waits for the lane to take it.
type heldCountTest struct {
	*reraceHarness
	root *TransferMemoryBudget
	// what root holds for packets before the first connection (packetByteCount)
	startByteCount ByteCount
	fromDevice     map[string]*heldCountTestRelay
	toDevice       map[string]*heldCountTestRelay
	// holds the lanes of exit "c" at the packets they took
	lane *reraceProviderHold
	// holds the sends whose packet a lane of exit "c" took, before they return
	returns *reraceProviderHold
	// the exit that answers the pinned destinations
	pinnedExit   atomic.Pointer[string]
	pinCount     int
	resentCount  atomic.Int64
	refusedCount int
	// the next connection's source port
	sourcePort int
}

func newHeldCountTest(t *testing.T) *heldCountTest {
	f := &heldCountTest{
		root:       NewTransferMemoryBudget(mib(32)),
		fromDevice: map[string]*heldCountTestRelay{},
		toDevice:   map[string]*heldCountTestRelay{},
		lane:       newReraceProviderHold(),
		returns:    newReraceProviderHold(),
		sourcePort: 40001,
	}
	specs := []reraceExitSpec{}
	for index, name := range []string{"a", "b", "c"} {
		f.fromDevice[name] = &heldCountTestRelay{seed: uint64(2*index + 1), stall: newReraceProviderHold()}
		f.toDevice[name] = &heldCountTestRelay{seed: uint64(2*index + 2), stall: newReraceProviderHold()}
		specs = append(specs, reraceExitSpec{
			name:          name,
			sourceRelay:   f.fromDevice[name],
			providerRelay: f.toDevice[name],
			answer: func(path *IpPath) reraceAnswer {
				index := int(path.DestinationIp.To4()[3]) - 10
				if heldCountTestPinnedIndex <= index && index < heldCountTestRacedIndex && *f.pinnedExit.Load() != name {
					return reraceSignal
				}
				return reraceAccept
			},
			clientSettings: func(settings *ClientSettings) {
				send := settings.SendBufferSettings
				send.ResendQueueBudget = NewTransferMemoryBudgetWithParent(mib(4), f.root)
				send.beforeDueResendForTest = func(sendSequenceId, uint64) { f.resentCount.Add(1) }
				if name == "c" {
					send.SequenceBufferSize = 0
					send.beforeGroupRetainForTest = func() { heldCountTestWait(f.lane) }
					send.afterGroupAdmissionForTest = func(sendGroupAdmissionTarget) { heldCountTestWait(f.returns) }
				}
			},
		})
	}
	f.reraceHarness = newReraceHarness(t, specs, nil)
	f.startByteCount = f.packetByteCount()
	return f
}

// Returns once hold lets go.
func heldCountTestWait(hold *reraceProviderHold) {
	for held, changed := hold.snapshot(); held; held, changed = hold.snapshot() {
		<-changed
	}
}

// Loses one frame in oneIn between the device and every exit, none for 0.
func (self *heldCountTest) lose(oneIn int64) {
	for _, relays := range []map[string]*heldCountTestRelay{self.fromDevice, self.toDevice} {
		for _, relay := range relays {
			relay.lossOneIn.Store(oneIn)
		}
	}
}

// Calls each for every lane of the device's clients, also one that ends.
func (self *heldCountTest) eachLane(each func(*SendSequence)) {
	synctest.Wait()
	for _, client := range self.generator.clientList() {
		func() {
			client.sendBuffer.mutex.Lock()
			defer client.sendBuffer.mutex.Unlock()
			for sequence := range client.sendBuffer.activeSendSequences {
				each(sequence)
			}
		}()
	}
}

// What the ledger holds for packets: all but what each lane keeps until it
// closes: for itself, for the index of its resend queue, for the queues and lists
// of its scheduler, and for the acknowledgements that came out of order. The last
// three follow the most there ever were, the scheduler's the most flows that had
// packets waiting at once (requireNothingHeld limits it).
func (self *heldCountTest) packetByteCount() ByteCount {
	synctest.Wait()
	keptByteCount := ByteCount(self.root.sendSequences.byteCount.Load())
	self.eachLane(func(sequence *SendSequence) {
		sequence.ackWindow.ackLock.Lock()
		defer sequence.ackWindow.ackLock.Unlock()
		keptByteCount += sequence.resendQueue.indexByteCount + sequence.packScheduler.indexByteCount + sequence.ackWindow.countedByteCount
	})
	return self.root.HeldByteCount() - keptByteCount
}

// Ends the losses, waits until the exits have acknowledged everything, and
// checks that nothing of it counts any more.
func (self *heldCountTest) requireNothingHeld(after string) {
	self.t.Helper()
	self.lose(0)
	for deadline := time.Now().Add(10 * time.Minute); len(self.liveChannels()) < 3 && time.Now().Before(deadline); {
		self.sleep(time.Second)
	}
	self.waitForExits(3)
	underWayCount := func() (count int) {
		self.eachLane(func(sequence *SendSequence) {
			// no platform acknowledges here, and what the clients send to it
			// is not charged
			if sequence.destination != ControlId {
				itemCount, _ := sequence.resendQueue.QueueSize()
				count += itemCount
			}
		})
		return count
	}
	for deadline := time.Now().Add(5 * time.Minute); 0 < underWayCount(); self.sleep(time.Second) {
		if deadline.Before(time.Now()) {
			self.t.Fatalf("premise: %d messages are not acknowledged %s", underWayCount(), after)
		}
	}
	self.eachLane(func(sequence *SendSequence) {
		scheduler := sequence.packScheduler
		if waiting, kept := scheduler.Len(), scheduler.indexByteCount; waiting != 0 || heldCountTestSchedulerMaxByteCount < kept {
			self.t.Errorf("%s, with everything acknowledged, a lane's scheduler has %d messages and keeps %d bytes, want none and at most %d",
				after, waiting, kept, heldCountTestSchedulerMaxByteCount)
		}
	})
	if held := self.packetByteCount(); held != self.startByteCount {
		self.t.Errorf("%s, with everything acknowledged, the ledger holds %d bytes for packets, want the %d it began with",
			after, held, self.startByteCount)
	}
}

// Hands the app's packet to the multi client. Whether an exit took it.
func (self *heldCountTest) offer(packet []byte, timeout time.Duration) bool {
	packet = MessagePoolCopy(packet)
	if !self.multiClient.SendPacket(self.source, protocol.ProvideMode_Network, packet, timeout) {
		MessagePoolReturn(packet)
		return false
	}
	return true
}

// A segment of the app's upload, the index-th.
func heldCountTestSegment(flow *IpPath, index int) []byte {
	payload := bytes.Repeat([]byte{0x5a}, 400)
	return reraceSegment(flow, uint32(index*len(payload)), payload)
}

// Sends count segments of the app's upload from the index-th on: one at a time,
// or as one burst from a computer's (batch) or a phone's (native) tunnel.
func (self *heldCountTest) upload(flow *IpPath, index int, count int, batch bool, native bool) {
	defer self.settle()
	if !batch {
		for end := index + count; index < end; index += 1 {
			if !self.offer(heldCountTestSegment(flow, index), reraceSendTimeout) {
				self.refusedCount += 1
			}
		}
		return
	}
	packets, accepted := [][]byte{}, make([]bool, count)
	for offset := range count {
		packets = append(packets, MessagePoolCopy(heldCountTestSegment(flow, index+offset)))
	}
	send := self.multiClient.SendPacketBatchWithResults
	if native {
		send = self.multiClient.SendNativePacketBatchWithResults
	}
	self.refusedCount += count - send(self.source, protocol.ProvideMode_Network, packets, reraceSendTimeout, accepted)
}

func (self *heldCountTest) nextFlow(destinationIndex int) *IpPath {
	self.sourcePort += 1
	return reraceFlow(4, destinationIndex, self.sourcePort)
}

// Whether the named exit carries the flow.
func (self *heldCountTest) carries(name string, flow *IpPath) bool {
	client := self.boundTo(flow)
	return client != nil && !client.IsDone() && client.Destination() == self.exit(name).destination
}

// Opens a connection that the named exit carries, to a destination that no other
// exit reaches. The exit may be on its way back into the window: then the next
// connection finds it.
func (self *heldCountTest) connectAt(name string) *IpPath {
	self.t.Helper()
	self.pinnedExit.Store(&name)
	for range 10 {
		flow := self.nextFlow(heldCountTestPinnedIndex + self.pinCount%heldCountTestPinnedCount)
		self.pinCount += 1
		if _, _, ok := self.connect(flow); ok && self.carries(name, flow) {
			return flow
		}
	}
	self.t.Fatalf("premise: exit %s carries no connection", name)
	return nil
}

// Opens a flow of datagrams that the named exit carries, as connectAt. A flow
// that an exit has answered stays with the exit it is moved to later, so each
// attempt is a new one.
func (self *heldCountTest) datagramsAt(name string) *IpPath {
	self.t.Helper()
	self.pinnedExit.Store(&name)
	for range 10 {
		self.sourcePort += 1
		flow := reraceUdpFlow(4, heldCountTestPinnedIndex+heldCountTestPinnedCount, self.sourcePort)
		for range 6 {
			self.offer(ipOosUdpPacket(flow, []byte("datagram")), reraceSendTimeout)
			self.sleep(time.Second)
			if self.carries(name, flow) {
				return flow
			}
		}
	}
	self.t.Fatalf("premise: exit %s carries no datagrams", name)
	return nil
}

// One of the many connections: it opens and uploads, and a third of them are
// closed by the app, a third reset, a third stay open. Reports whether it connected, and
// whether the ledger still held packets when it had ended.
func (self *heldCountTest) runConnection(index int) (connected bool, underWay bool) {
	flow := self.nextFlow(index / 2)
	_, _, connected = self.connect(flow)
	self.offer(reraceTcpPacket(flow, tcpFlagAck, flow.SequenceNumber+1, reraceServerIsn+1, nil), reraceSendTimeout)
	self.upload(flow, 0, heldCountTestGroupCount, index%2 == 1, index%4 == 3)
	sequenceNumber := flow.SequenceNumber + 1 + uint32(heldCountTestGroupCount*400)
	switch index % 3 {
	case 0:
		self.offer(reraceTcpPacket(flow, tcpFlagFin|tcpFlagAck, sequenceNumber, reraceServerIsn+1, nil), reraceSendTimeout)
	case 1:
		self.offer(reraceTcpPacket(flow, tcpFlagRst|tcpFlagAck, sequenceNumber, reraceServerIsn+1, nil), reraceSendTimeout)
	}
	return connected, self.packetByteCount() != self.startByteCount
}

// Holds what every exit sends to the device, or lets it pass.
func (self *heldCountTest) stallAnswers(stalled bool) {
	for _, relay := range self.toDevice {
		relay.stall.set(stalled)
	}
	self.settle()
}

// An exit ends with an upload's packets under way, while it takes part in
// another connection's race.
func (self *heldCountTest) failExitDuringRace() {
	self.t.Helper()
	names := []string{"a", "b", "c"}
	flows := []*IpPath{}
	for _, name := range names {
		flows = append(flows, self.connectAt(name))
	}
	before := self.packetByteCount()
	self.stallAnswers(true)
	for _, flow := range flows {
		self.upload(flow, 0, 1, false, false)
		self.upload(flow, 1, heldCountTestGroupCount, true, true)
	}
	// a race may begin at one exit
	var raced *IpPath
	racing := []string{}
	for index := 0; index < 10 && len(racing) < 2; index += 1 {
		raced = self.nextFlow(heldCountTestRacedIndex + index)
		self.syn(raced)
		racing = slices.DeleteFunc(slices.Clone(names), func(name string) bool { return len(self.exit(name).syns(raced)) == 0 })
	}
	if len(racing) == 0 || self.boundTo(raced) != nil || self.packetByteCount() <= before {
		self.t.Fatalf("premise: no exit takes part in an open race with packets under way (%v)", racing)
	}
	self.t.Logf("exit %s fails in a race over %v", racing[0], racing)
	self.channel(racing[0]).Cancel()
	self.settle()
	self.stallAnswers(false)
	if _, _, ok := self.connect(raced); !ok {
		self.t.Fatal("premise: the connection did not open over the exits that are left")
	}
}

// Ends the lanes that carry flow to the named exit.
func (self *heldCountTest) endLanes(flow *IpPath, name string) {
	client, destination := self.boundTo(flow).client, self.exit(name).provider.ClientId()
	lanes := []*SendSequence{}
	func() {
		client.sendBuffer.mutex.Lock()
		defer client.sendBuffer.mutex.Unlock()
		for id, sequence := range client.sendBuffer.sendSequences {
			if id.Destination == destination {
				lanes = append(lanes, sequence)
			}
		}
	}()
	for _, lane := range lanes {
		lane.Cancel()
	}
}

// A lane that takes no more packets refuses one, an upload's or a datagram, and
// then has it wait. The lane ends meanwhile, and the lane after it takes the
// packet (laneEnds), or it goes on and has written the packet before the
// packet's send returns. The connection of the packet that ends with the lane is
// over, so the other packet is not of that connection.
func (self *heldCountTest) refuseThenTake(datagram bool, laneEnds bool) {
	self.t.Helper()
	const name = "c"
	flow := self.connectAt(name)
	var other *IpPath
	var waiting []byte
	if datagram {
		other = self.datagramsAt(name)
		waiting = ipOosUdpPacket(other, []byte("datagram"))
	} else {
		other = self.connectAt(name)
		waiting = heldCountTestSegment(other, 0)
	}
	if self.boundTo(flow) != self.boundTo(other) {
		self.t.Fatalf("premise: exit %s was replaced", name)
	}
	self.lane.set(true)
	defer self.lane.set(false)
	if !self.offer(heldCountTestSegment(flow, 0), reraceSendTimeout) {
		self.t.Fatal("premise: the lane did not take the first packet")
	}
	self.settle()
	if self.offer(waiting, reraceSendTimeout) {
		self.t.Fatal("premise: the held lane took a second packet")
	}
	self.refusedCount += 1
	taken := make(chan bool, 1)
	go func() { taken <- self.offer(waiting, 5*time.Second) }()
	synctest.Wait()
	if len(taken) != 0 {
		self.t.Fatal("premise: the packet does not wait for the lane")
	}
	if laneEnds {
		self.endLanes(flow, name)
	} else {
		self.returns.set(true)
		defer self.returns.set(false)
		self.lane.set(false)
		synctest.Wait()
		if len(taken) != 0 {
			self.t.Fatal("premise: the send returned before its packet was written")
		}
		self.returns.set(false)
	}
	synctest.Wait()
	if len(taken) == 0 || !<-taken {
		self.t.Fatal("premise: no lane took the waiting packet")
	}
}

// The client closes with packets on their way at each exit: some wait for an
// acknowledgement that does not come, some to be written.
func (self *heldCountTest) closeWithPacketsUnderWay() {
	self.t.Helper()
	flows := []*IpPath{self.connectAt("a"), self.connectAt("b"), self.connectAt("c")}
	before := self.packetByteCount()
	self.stallAnswers(true)
	self.fromDevice["b"].stall.set(true)
	for _, flow := range flows {
		self.upload(flow, 0, 2, false, false)
		self.upload(flow, 2, heldCountTestGroupCount, true, true)
	}
	if self.packetByteCount() <= before {
		self.t.Fatal("premise: no packet is under way at the close")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := self.multiClient.CloseAndWait(ctx); err != nil {
		self.t.Fatal(err)
	}
	for _, client := range self.generator.clientList() {
		if err := client.CloseAndWait(ctx); err != nil {
			self.t.Fatal(err)
		}
	}
	synctest.Wait()
	if held := self.root.HeldByteCount(); held != 0 {
		self.t.Errorf("the ledger still holds %d bytes once the client has closed", held)
	}
}

// Every packet gives back what it counted, once, however it ends:
// acknowledged, refused, waiting as its lane ends and handed to the next one, at
// an exit that fails during a race, or as the client closes. What one end leaves
// out or gives back twice is small, and adds up over the connections.
func TestPacketsOfManyConnectionsLeaveNothingInTheLedger(t *testing.T) {
	assertMessagePoolOwnership(t)
	previousLogger, ledgerLog := DefaultLogger(), newRecordingLogger()
	SetDefaultLogger(ledgerLog)
	t.Cleanup(func() {
		SetDefaultLogger(previousLogger)
		if lines := ledgerLog.linesWith("below zero"); len(lines) != 0 {
			t.Errorf("more was given back than was counted, %d times, the first: %s", len(lines), lines[0])
		}
	})
	loserResetTest(t, func(t *testing.T) {
		f := newHeldCountTest(t)
		connectedCount, underWayCounts := 0, [3]int{}
		for index := range heldCountTestConnectionCount {
			if index == heldCountTestConnectionCount/2 {
				f.requireNothingHeld("after half of the connections")
				f.failExitDuringRace()
				f.requireNothingHeld("after an exit that failed")
				for _, datagram := range []bool{false, true} {
					f.refuseThenTake(datagram, true)
					f.requireNothingHeld("after a lane that ended")
					f.refuseThenTake(datagram, false)
					f.requireNothingHeld("after a send that returned last")
				}
			}
			f.lose(heldCountTestLossOneIn)
			connected, underWay := f.runConnection(index)
			if connected {
				connectedCount += 1
			}
			if underWay {
				underWayCounts[index%3] += 1
			}
		}
		f.requireNothingHeld("after all connections")
		lostCount := int64(0)
		for name := range f.fromDevice {
			lostCount += f.fromDevice[name].lostCount.Load() + f.toDevice[name].lostCount.Load()
		}
		t.Logf("%d of %d connections opened, %d frames were lost, %d sent again, %d packets refused; %v ended with packets under way (closed, reset, left open)",
			connectedCount, heldCountTestConnectionCount, lostCount, f.resentCount.Load(), f.refusedCount, underWayCounts)
		if connectedCount < heldCountTestConnectionCount/2 || lostCount == 0 || f.resentCount.Load() == 0 || f.refusedCount == 0 ||
			underWayCounts[0] == 0 || underWayCounts[1] == 0 || underWayCounts[2] == 0 {
			t.Error("premise: the connections did not meet the losses and refusals they are for")
		}
		f.closeWithPacketsUnderWay()
	})
}
