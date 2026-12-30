// A page opened beside large downloads starts without waiting for the data of
// theirs that already stands in the sender's queue.
package connect

import (
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Stops a send loop at a pass, before it takes anything.
type sendLoopStop struct {
	// the condition of the next pass that stops, and what lets it go on
	when    atomic.Pointer[func() bool]
	release chan struct{}
}

// The loop's side, at the start of each pass. A loop can start before the
// fixture is complete, so done is asked only once a test has set the condition.
func (self *sendLoopStop) pass(done func() <-chan struct{}) {
	if when := self.when.Load(); when != nil && (*when)() {
		self.when.Store(nil)
		select {
		case <-self.release:
		case <-done():
		}
	}
}

// Runs offer while the loop's first pass that meets the condition is stopped,
// and lets the loop go on. cause is what makes the loop pass.
func (self *sendLoopStop) stop(t *testing.T, when func() bool, cause func(), offer func()) {
	t.Helper()
	self.when.Store(&when)
	cause()
	synctest.Wait()
	if self.when.Load() != nil {
		t.Fatal("premise: the send loop did not stop")
	}
	offer()
	self.release <- struct{}{}
	synctest.Wait()
}

// One reliable carrier and the real send sequence.
type connectionTurnsFixture struct {
	*windowRoundFixture
	loop sendLoopStop
	next map[int]uint32
}

func newConnectionTurnsFixture(t *testing.T, configure func(*SendBufferSettings)) *connectionTurnsFixture {
	t.Helper()
	return newConnectionTurnsFixtureOn(t, TransportTypeH1, configure)
}

func newConnectionTurnsFixtureOn(t *testing.T, carrier TransportType, configure func(*SendBufferSettings)) *connectionTurnsFixture {
	t.Helper()
	self := &connectionTurnsFixture{loop: sendLoopStop{release: make(chan struct{})}, next: map[int]uint32{}}
	self.windowRoundFixture = newWindowRoundFixture(t, func(s *SendBufferSettings) {
		s.SequenceBufferSize = 256
		s.afterApplyAckSnapshotForTest = func(sendSequenceId) {
			self.loop.pass(func() <-chan struct{} { return self.ctx.Done() })
		}
		if configure != nil {
			configure(s)
		}
	}, nil, carrier)
	if carrier == TransportTypeH3 {
		self.sender.RouteManager().UpdateTransportWithProperties(self.sendTransport, []Route{self.senderOut},
			TransferCarrierProperties{Unreliable: true, UnreliableFlowIsolation: true, UnreliableFlowReserve: true})
	}
	// the sequence, its writer and the receiver's
	self.offerGroup(40999, 1)
	self.forward(self.take(self.senderOut), self.receiverIn)
	self.acknowledge()
	return self
}

func (self *connectionTurnsFixture) path(port int) *IpPath {
	return &IpPath{Version: 4, Protocol: IpProtocolTcp,
		SourceIp: net.IPv4(192, 0, 2, 10).To4(), SourcePort: port,
		DestinationIp: net.IPv4(198, 51, 100, 10).To4(), DestinationPort: 443}
}

// Offers the next packets of the connection with this source port as one group,
// as an exit offers what it read from a server.
func (self *connectionTurnsFixture) offerGroup(port int, packetCount int) {
	self.t.Helper()
	self.offerGroupOf(port, packetCount, 1000)
}

func (self *connectionTurnsFixture) offerGroupOf(port int, packetCount int, payloadByteCount int) {
	self.t.Helper()
	path := self.path(port)
	frames := make([]*protocol.Frame, 0, packetCount)
	for range packetCount {
		payload := make([]byte, payloadByteCount)
		packet := MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagAck, self.next[port], payload))
		self.next[port] += uint32(len(payload))
		frame, err := ipPacketFromProviderFrame(packet, 2)
		if err != nil {
			self.t.Fatal(err)
		}
		frames = append(frames, frame)
	}
	admitted, err := self.sender.sendGroupWithTimeoutDetailed(frames, self.receiver.ClientId(), nil, 30*time.Second, scheduleIpFlow(path))
	if !admitted || err != nil {
		for _, frame := range frames {
			MessagePoolReturn(frame.MessageBytes)
		}
		self.t.Errorf("a group of port %d was not admitted: %v", port, err)
	}
}

type connectionTurnsMessage struct {
	port     int
	sequence uint32
	count    int
}

// Takes one message off the wire, hands it to the receiver, and returns its
// packets as runs of one connection.
func (self *connectionTurnsFixture) receive() (runs []connectionTurnsMessage) {
	self.t.Helper()
	wire := self.take(self.senderOut)
	if wire.pack == nil {
		self.t.Fatal("the sender wrote something else than a Pack")
	}
	for _, frame := range wire.pack.Frames {
		message, err := FromFrame(frame)
		if err != nil {
			self.t.Fatal(err)
		}
		path, err := ParseIpPath(message.(*protocol.IpPacketFromProvider).GetIpPacket().GetPacketBytes())
		if err != nil {
			self.t.Fatal(err)
		}
		if last := len(runs) - 1; 0 <= last && runs[last].port == path.SourcePort {
			runs[last].count += 1
		} else {
			runs = append(runs, connectionTurnsMessage{port: path.SourcePort, sequence: path.SequenceNumber, count: 1})
		}
	}
	self.forward(wire, self.receiverIn)
	return runs
}

// Root cause: four downloads have filled the window and wait behind it with many
// groups each. A page's answer that arrived then was written after all of them,
// and the next one again, on every round trip.
func TestPageStartsWithoutWaitingForDownloads(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const downloadCount, groupCount, packetCount = 4, 8, 16
		const page = 42000
		f := newConnectionTurnsFixture(t, func(s *SendBufferSettings) {
			s.ResendQueueMaxByteCount = kib(64)
		})
		// The downloads' groups are admitted while the loop is stopped before its
		// first message, then the window fills and the rest waits in the scheduler.
		f.loop.stop(t, func() bool { return true }, func() {
			f.offerGroup(41000, packetCount)
		}, func() {
			for index := 1; index < groupCount*downloadCount; index += 1 {
				f.offerGroup(41000+index%downloadCount, packetCount)
			}
		})
		sequence := f.sequence()
		inFlight := len(f.senderOut)
		waiting := sequence.packAdmission.count
		if waiting <= groupCount*downloadCount/2 || len(sequence.packs) != 0 || !sequence.resendCapacityUnavailable.Load() {
			t.Fatalf("premise: %d groups wait, %d of them in the channel, window full %t",
				waiting, len(sequence.packs), sequence.resendCapacityUnavailable.Load())
		}

		// The window opens for what was in flight. The loop stops with the first
		// message on the wire, and the page's answer arrives.
		for range inFlight {
			f.receive()
		}
		f.loop.stop(t, func() bool { return len(f.senderOut) != 0 }, f.acknowledge, func() {
			f.offerGroup(page, 1)
		})

		before := 0
		for messages := 0; ; messages += 1 {
			if len(f.senderOut) == 0 {
				f.acknowledge()
			}
			runs := f.receive()
			if runs[0].port == page {
				break
			}
			before += 1
			if packetCount*groupCount*downloadCount < messages {
				t.Fatal("the page's answer was not written")
			}
		}
		// the message on the wire, and at most one of each download
		if 1+downloadCount < before {
			t.Errorf("the page's answer left after %d messages of the downloads, want at most %d; %d groups waited",
				before, 1+downloadCount, waiting)
		}
	})
}

// Offers the next packet of the connection by itself, as a page's small packets
// come. A nonpositive port offers a message that belongs to no connection.
func (self *connectionTurnsFixture) offerPacket(port int, payloadByteCount int) {
	self.t.Helper()
	if port <= 0 {
		if admitted, err := self.send(payloadByteCount); !admitted {
			self.t.Fatalf("a message without a connection was not admitted: %v", err)
		}
		return
	}
	self.offerPacketWithFlags(port, tcpFlagAck, payloadByteCount)
}

func (self *connectionTurnsFixture) offerPacketWithFlags(port int, flags byte, payloadByteCount int, opts ...any) {
	self.t.Helper()
	path := self.path(port)
	packet := MessagePoolCopy(ipOosTcpPacketSequence(path, flags, self.next[port], make([]byte, payloadByteCount)))
	self.next[port] += uint32(payloadByteCount)
	frame, err := ipPacketFromProviderFrame(packet, 2)
	if err != nil {
		self.t.Fatal(err)
	}
	admitted, err := self.sender.SendWithTimeoutDetailed(frame, self.receiver.ClientId(), nil, 30*time.Second, append(opts, scheduleIpFlow(path))...)
	if !admitted || err != nil {
		MessagePoolReturn(packet)
		self.t.Fatalf("a packet of port %d was not admitted: %v", port, err)
	}
}

// Takes every message off the wire until nothing is left to send.
func (self *connectionTurnsFixture) receiveAll() (messages [][]connectionTurnsMessage) {
	self.t.Helper()
	for {
		synctest.Wait()
		if len(self.senderOut) == 0 {
			self.acknowledge()
			if synctest.Wait(); len(self.senderOut) == 0 {
				return messages
			}
		}
		messages = append(messages, self.receive())
	}
}

// Root cause: a turn was one message, however small. The questions for a page's names
// come one by one on one connection, and each waited for a large message of every upload
// that always has one ready, so the last ones came too late for the page. The questions
// that fit in one full packet leave in one turn, and no upload waits for more than that
// and what joins the last message. Every packet of a message counts, also one that joined.
func TestSmallPacketsOfAConnectionShareATurnBesideUploads(t *testing.T) {
	groups := func(f *connectionTurnsFixture, port int, byteCount int) { f.offerGroupOf(port, 1, byteCount) }
	joining := func(f *connectionTurnsFixture, port int, byteCount int) { f.offerPacket(port, byteCount) }
	t.Run("H1", func(t *testing.T) { testSmallPacketsShareATurn(t, TransportTypeH1, groups, 130) })
	t.Run("H3", func(t *testing.T) { testSmallPacketsShareATurn(t, TransportTypeH3, groups, 130) })
	t.Run("H3, two in a message", func(t *testing.T) { testSmallPacketsShareATurn(t, TransportTypeH3, joining, 20, 560) })
}

func testSmallPacketsShareATurn(t *testing.T, carrier TransportType, offer func(f *connectionTurnsFixture, port int, byteCount int), sizes ...int) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const uploadCount, groupCount, questionCount = 4, 40, 64
		const upload, question = 41000, 42000
		f := newConnectionTurnsFixtureOn(t, carrier, nil)
		if apart := f.sequence().flowIsolation.Load(); apart != (carrier == TransportTypeH3) {
			t.Fatalf("premise: the connections are kept apart: %t", apart)
		}
		f.loop.stop(t, func() bool { return true }, func() { f.offerGroup(upload, 3) }, func() {
			for index := 1; index < uploadCount*groupCount; index += 1 {
				f.offerGroup(upload+index%uploadCount, 3)
			}
			for index := range questionCount {
				offer(f, question, sizes[index%len(sizes)])
			}
		})
		// with 40 bytes of headers
		most := slices.Max(sizes) + 40
		questions, uploads, between := 0, 0, 0
		for _, runs := range f.receiveAll() {
			for _, run := range runs {
				if run.port != question {
					uploads, between = uploads+run.count, 0
					continue
				}
				for range run.count {
					between += sizes[questions%len(sizes)] + 40
					questions += 1
				}
				if DefaultMtu+most <= between && uploads < uploadCount*groupCount*3 {
					t.Fatalf("an upload waited for %d bytes of the questions, want less than a full packet and one more", between)
				}
				// the message that was already next, and a round for each turn
				if turns := 1 + uploadCount*(1+(questions-1)/(DefaultMtu/most)); 3*turns < uploads {
					t.Fatalf("question %d left after %d packets of the uploads, want %d at most", questions, uploads, 3*turns)
				}
			}
		}
		if questions != questionCount || uploads != uploadCount*groupCount*3 {
			t.Errorf("%d questions and %d packets of the uploads left, want %d and %d", questions, uploads, questionCount, uploadCount*groupCount*3)
		}
	})
}

// Every connection keeps its own order and gets its turns, also beside one that
// has far more waiting: its nth message leaves within n rounds.
func TestConnectionsKeepTheirOrderWhileTheyTakeTurns(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const connectionCount = 40
		f := newConnectionTurnsFixture(t, nil)
		groupCounts := make([]int, connectionCount)
		waiting := 0
		for connection := range groupCounts {
			groupCounts[connection] = 1 + connection%4
			waiting += groupCounts[connection]
		}
		groupCounts[0] = 120
		waiting += groupCounts[0] - 1
		if 256 < waiting {
			t.Fatalf("premise: %d groups do not fit the places", waiting)
		}
		f.loop.stop(t, func() bool { return true }, func() { f.offerGroup(41000, 2) }, func() {
			for index := 1; index < groupCounts[0]; index += 1 {
				f.offerGroup(41000, 2)
				for connection := 1; connection < connectionCount; connection += 1 {
					if index <= groupCounts[connection] {
						f.offerGroup(41000+connection, 2)
					}
				}
			}
		})

		written := make([]int, connectionCount)
		received := map[int]uint32{}
		messages := f.receiveAll()
		for position, runs := range messages {
			for _, run := range runs {
				connection := run.port - 41000
				if run.sequence != received[run.port] {
					t.Fatalf("connection %d: a packet starts at %d, want %d", connection, run.sequence, received[run.port])
				}
				received[run.port] += uint32(1000 * run.count)
				written[connection] += 1
				if written[connection]*connectionCount < position+1 {
					t.Errorf("connection %d: message %d left after %d others", connection, written[connection], position)
				}
			}
		}
		for connection, count := range groupCounts {
			if received[41000+connection] != f.next[41000+connection] || written[connection] != count {
				t.Errorf("connection %d: %d messages with %d of %d bytes arrived, want %d messages",
					connection, written[connection], received[41000+connection], f.next[41000+connection], count)
			}
		}
	})
}

// The small packets of many connections share messages also when the data of
// downloads stands between them, so a page costs no more messages for not
// waiting behind it.
func TestSmallPacketsOfManyConnectionsShareMessages(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const connectionCount, downloadCount = 64, 4
		f := newConnectionTurnsFixture(t, nil)
		sequence := f.sequence()
		policy := sequence.transferFlightPolicy()
		maxFrames, _ := sequence.readyDrainChunkLimits(policy)
		if maxFrames < 2 || connectionCount%maxFrames != 0 {
			t.Fatalf("premise: a message takes %d packets, want a part of %d", maxFrames, connectionCount)
		}
		f.loop.stop(t, func() bool { return true }, func() { f.offerGroup(41000, 16) }, func() {
			for connection := range connectionCount {
				f.offerPacket(42000+connection, 100)
				f.offerGroup(41000+connection%downloadCount, 16)
			}
		})
		small := 0
		for _, runs := range f.receiveAll() {
			if 42000 <= runs[0].port {
				small += 1
			}
		}
		if want := connectionCount / maxFrames; want < small {
			t.Errorf("%d small packets of %d connections took %d messages, want at most %d",
				connectionCount, connectionCount, small, want)
		}
	})
}

// Messages without a connection, such as a handshake's, keep their order among
// themselves and do not wait behind the downloads either.
func TestMessagesWithoutAConnectionKeepTheirOrder(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const messageCount = 5
		f := newConnectionTurnsFixture(t, func(s *SendBufferSettings) {
			// one packet in a message, so none shares another's
			s.ChunkSettings.H1UnknownMaxFrames = 1
			s.ChunkSettings.H1KnownMaxFrames = 1
			s.ChunkSettings.SharedMaxFrames = 1
		})
		f.loop.stop(t, func() bool { return true }, func() { f.offerGroup(41000, 16) }, func() {
			f.offerGroup(41000, 16)
			f.offerGroup(41001, 16)
			for index := range messageCount {
				// the length tells them apart
				f.offerPacket(0, 100+index)
			}
		})
		lengths, before := []int{}, 0
		for len(lengths) < messageCount {
			wire := f.take(f.senderOut)
			if frame := wire.pack.Frames[0]; frame.MessageType == protocol.MessageType_TestSimpleMessage {
				message, err := FromFrame(frame)
				if err != nil {
					t.Fatal(err)
				}
				lengths = append(lengths, len(message.(*protocol.SimpleMessage).Content))
			} else {
				before += 1
			}
			f.forward(wire, f.receiverIn)
		}
		for index, length := range lengths {
			if length != 100+index {
				t.Fatalf("messages without a connection left in the order %v", lengths)
			}
		}
		if 2*messageCount < before {
			t.Errorf("%d messages without a connection left after %d of the two downloads, want at most %d",
				messageCount, before, 2*messageCount)
		}
		f.receiveAllFrames()
	})
}

// Hands everything on the wire to the receiver, whatever it is.
func (self *connectionTurnsFixture) receiveAllFrames() {
	self.t.Helper()
	for {
		synctest.Wait()
		if len(self.senderOut) == 0 {
			self.acknowledge()
			if synctest.Wait(); len(self.senderOut) == 0 {
				return
			}
		}
		self.forward(self.take(self.senderOut), self.receiverIn)
	}
}

// Contracts change while connections take turns. Every message is delivered
// once, each connection's in order, and a contract pays for no more than it has.
func TestConnectionsTakeTurnsAcrossContractChanges(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const connectionCount, messageCount, messageByteCount = 4, 14, 10 * 1024
		loop := sendLoopStop{release: make(chan struct{})}
		var receiverId atomic.Pointer[Id]
		f := newNoAckAdvanceFixture(t, func(s *ClientSettings) {
			s.SendBufferSettings.afterApplyAckSnapshotForTest = func(id sendSequenceId) {
				if receiver := receiverId.Load(); receiver != nil && id.Destination == *receiver {
					loop.pass(t.Context().Done)
				}
			}
		})
		defer f.close()
		id := f.receiver.ClientId()
		receiverId.Store(&id)
		path := func(connection int) *IpPath {
			return &IpPath{Version: 4, Protocol: IpProtocolTcp,
				SourceIp: net.IPv4(192, 0, 2, 10).To4(), SourcePort: 41000 + connection,
				DestinationIp: net.IPv4(198, 51, 100, 10).To4(), DestinationPort: 443}
		}
		acks := []<-chan error{}
		send := func(connection int, index int) {
			content := fmt.Sprintf("%d-%02d-%s", connection, index, strings.Repeat("x", messageByteCount))
			acks = append(acks, f.startSend(content, scheduleIpFlow(path(connection))))
		}
		loop.stop(t, func() bool { return true }, func() { send(0, 0) }, func() {
			for index := 1; index < messageCount; index += 1 {
				send(0, index)
			}
			for connection := 1; connection < connectionCount; connection += 1 {
				for index := range messageCount {
					send(connection, index)
				}
			}
		})
		for _, ack := range acks {
			f.finishSend(ack)
		}
		f.stateLock.Lock()
		contracts := len(f.signedContracts)
		order := make([][]string, connectionCount)
		for _, content := range f.deliveryOrder {
			connection := int(content[0] - '0')
			order[connection] = append(order[connection], content[2:4])
		}
		f.stateLock.Unlock()
		if contracts < 3 {
			t.Fatalf("premise: %d contracts, want changes in between", contracts)
		}
		for connection, indexes := range order {
			if len(indexes) != messageCount || !slices.IsSorted(indexes) || len(slices.Compact(slices.Clone(indexes))) != messageCount {
				t.Errorf("connection %d: messages arrived as %v", connection, indexes)
			}
		}
		f.settle()
		f.close()
		for contractId, byteCount := range f.authority.terminalReportsByContract() {
			if signed, ok := f.signedContracts[contractId]; ok && signed < byteCount {
				t.Errorf("a contract of %d bytes was closed with %d", signed, byteCount)
			}
		}
	})
}

// A send sequence whose retained bytes come from a budget that another owner
// has filled, and what stands behind it in the budget's line.
type turnsBudgetFixture struct {
	t        *testing.T
	loop     sendLoopStop
	round    *windowRoundFixture
	budget   *TransferMemoryBudget
	sequence *SendSequence
	done     chan struct{}
	filled   ByteCount
}

func newTurnsBudgetFixture(t *testing.T) *turnsBudgetFixture {
	t.Helper()
	self := &turnsBudgetFixture{
		t:      t,
		loop:   sendLoopStop{release: make(chan struct{})},
		budget: NewTransferMemoryBudget(kib(256)),
		done:   make(chan struct{}),
	}
	self.round = newWindowRoundFixture(t, func(s *SendBufferSettings) {
		s.afterApplyAckSnapshotForTest = func(sendSequenceId) {
			self.loop.pass(func() <-chan struct{} { return self.round.ctx.Done() })
		}
	}, nil)
	settings := DefaultSendBufferSettings()
	settings.SequenceBufferSize = 16
	settings.ResendQueueBudget = self.budget
	settings.ResendQueueRetainedByteAccounting = true
	self.sequence = NewSendSequence(self.round.ctx, self.round.sender, self.round.sender.sendBuffer,
		self.round.receiver.ClientId(), MultiHopId{}, false, false, false, sequenceTlsRoleClient, false, settings)
	// only what the messages retain is to move the budget
	self.sequence.packAdmission.memoryBudget = nil
	return self
}

// Queues one message of the connection and returns what it retains.
func (self *turnsBudgetFixture) offer(port uint16, payloadByteCount int) ByteCount {
	self.t.Helper()
	frame := budgetTestFrame(payloadByteCount)
	pack := &SendPack{
		TransferOptions:  TransferOptions{Ack: true},
		Frame:            frame,
		Ctx:              self.round.ctx,
		Destination:      self.round.receiver.ClientId(),
		MessageByteCount: ByteCount(len(frame.MessageBytes)),
		schedulingKey:    testSendSchedulingKey(port),
	}
	byteCount := self.sequence.retainedSendPackByteCount(pack)
	if admitted, err := self.sequence.Pack(pack, 0); !admitted || err != nil {
		pack.returnFrames()
		self.t.Fatalf("a message of connection %d was not admitted: %v", port, err)
	}
	return byteCount
}

func (self *turnsBudgetFixture) run() {
	go func() {
		defer close(self.done)
		self.sequence.Run()
	}()
}

// The payload sizes of what left since the last call.
func (self *turnsBudgetFixture) left() (sizes []int) {
	self.t.Helper()
	synctest.Wait()
	for len(self.round.senderOut) != 0 {
		wire := self.round.take(self.round.senderOut)
		for _, frame := range wire.pack.Frames {
			message, err := FromFrame(frame)
			if err != nil {
				self.t.Fatal(err)
			}
			sizes = append(sizes, len(message.(*protocol.SimpleMessage).Content))
		}
		self.round.drop(wire)
	}
	return sizes
}

func (self *turnsBudgetFixture) release(byteCount ByteCount) {
	self.t.Helper()
	self.budget.Release(byteCount)
	self.filled -= byteCount
	synctest.Wait()
}

func (self *turnsBudgetFixture) close() {
	self.t.Helper()
	self.sequence.Close()
	<-self.done
	self.budget.Release(self.filled)
	assertRetainedBudgetBalance(self.t, self.budget)
}

// Memory is short and a large message is next. The room that comes free is
// reserved for it and stays its own: not for the older message of a connection
// that has had its turn, not for the small one of a connection that comes later,
// and not for another owner behind it in the line.
func TestRoomIsReservedForTheMessageWhoseTurnItIs(t *testing.T) {
	assertMessagePoolOwnership(t)
	// Keep the process-global pool statistics worker outside the bubble.
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		const first, second, large, late = 100, 1200, 4000, 102
		f := newTurnsBudgetFixture(t)
		firstByteCount := f.offer(1, first)
		// the first has no room for it in its message
		secondByteCount := f.offer(1, second)
		largeByteCount := f.offer(2, large)
		if largeByteCount < 2*secondByteCount {
			t.Fatalf("premise: the large message retains %d bytes, a small one %d", largeByteCount, secondByteCount)
		}
		f.filled = f.budget.TotalByteCount() - firstByteCount - f.budget.UsedByteCount()
		if !f.budget.TryReserve(f.filled) {
			t.Fatal("premise: the budget could not be filled")
		}
		f.loop.stop(t, func() bool { return len(f.round.senderOut) != 0 }, f.run, func() {
			f.offer(3, late)
			// the first took less than what was left for it
			rest := f.budget.Available()
			if !f.budget.TryReserve(rest) {
				t.Fatal("premise: the budget could not be filled")
			}
			f.filled += rest
		})
		if sizes := f.left(); !slices.Equal(sizes, []int{first}) {
			t.Fatalf("premise: messages of %v bytes left, want the first alone", sizes)
		}

		// the large one waits in the line, another owner behind it for as much
		reserved, other := f.budget.tryReserveOrQueue(largeByteCount)
		if reserved || other == nil {
			t.Fatal("premise: the other owner did not wait")
		}
		f.release(secondByteCount)
		if sizes := f.left(); len(sizes) != 0 {
			t.Fatalf("messages of %v bytes took the room of the large one, which was next", sizes)
		}
		f.release(largeByteCount - secondByteCount)
		if sizes := f.left(); !slices.Equal(sizes, []int{large}) {
			t.Fatalf("messages of %v bytes left, want the large one", sizes)
		}
		select {
		case <-other.ready:
			t.Fatal("another owner took the room of the large message, which was before it in the line")
		default:
		}
		// the other owner's turn comes after it
		f.release(largeByteCount)
		select {
		case <-other.ready:
		default:
			t.Fatal("the room after the large message's did not go to the other owner")
		}
		other.abandon()
		f.release(kib(8))
		if sizes := f.left(); !slices.Equal(sizes, []int{second, late}) {
			t.Fatalf("messages of %v bytes left, want the two small ones", sizes)
		}
		f.close()
	})
}

// A page's answer leaves after at most one turn of each connection before it, also
// when that has many closes waiting: as many as fit in one full packet.
func TestPageStartsBesideAConnectionThatCloses(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const closeCount = 64
		const download, closing, page = 41000, 41001, 42000
		f := newConnectionTurnsFixture(t, nil)
		f.loop.stop(t, func() bool { return true }, func() {
			f.offerGroup(download, 1)
		}, func() {
			for range closeCount {
				f.offerPacketWithFlags(closing, tcpFlagFin|tcpFlagAck, 0)
			}
			f.offerGroup(page, 1)
		})
		answered, downloads, closes, closesBefore := false, 0, 0, 0
		for _, runs := range f.receiveAll() {
			for _, run := range runs {
				switch run.port {
				case page:
					answered, closesBefore = true, closes
				case closing:
					closes += run.count
				case download:
					if !answered {
						downloads += 1
					}
				}
			}
		}
		if closes != closeCount {
			t.Errorf("%d closes left, want %d", closes, closeCount)
		}
		if !answered || 1 < downloads || DefaultMtu/40 < closesBefore {
			t.Errorf("the page's answer left: %t, after %d messages of the download and %d closes, want at most one and what fits in a full packet",
				answered, downloads, closesBefore)
		}
	})
}

// A sequence without places reads its channel as it goes. What comes from there
// stays behind what already waits, also when that is the rest of a group, which
// no other packet joins.
func TestConnectionKeepsItsOrderWithoutPlaces(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const packetCount = 64
		const download, other = 41000, 43000
		f := newConnectionTurnsFixture(t, func(s *SendBufferSettings) {
			s.SequenceBufferSize = 0
			s.ResendQueueMaxByteCount = kib(20)
		})
		offers := make(chan struct{}, 2)
		f.loop.stop(t, func() bool { return true }, func() {
			f.offerGroup(download, packetCount)
		}, func() {
			// The reset needs no room in the window, so it is sent as soon as it
			// is read, and the download's next packet stands behind it.
			go func() {
				defer func() { offers <- struct{}{} }()
				reset := DefaultTransferOpts()
				reset.NoBudget, reset.DeliverImmediately = true, true
				f.offerPacketWithFlags(other, tcpFlagRst, 0, reset)
			}()
			synctest.Wait()
			go func() {
				defer func() { offers <- struct{}{} }()
				f.offerPacketWithFlags(download, tcpFlagAck, 1000)
			}()
			synctest.Wait()
		})
		next, others := uint32(0), 0
		for _, runs := range f.receiveAll() {
			for _, run := range runs {
				if run.port == other {
					others += run.count
					continue
				}
				if run.sequence != next {
					t.Fatalf("packet %d of the download left before packet %d", run.sequence/1000, next/1000)
				}
				next += uint32(1000 * run.count)
			}
		}
		if next != 1000*(packetCount+1) || others != 1 {
			t.Errorf("%d packets of the download and %d of the other connection left, want %d and 1", next/1000, others, packetCount+1)
		}
		<-offers
		<-offers
	})
}

// Another owner takes the memory between a message's turn and its write. What
// was taken for the message goes back whole: each connection's packets in their
// order, and the message is still the next one.
func TestMessageWithoutRoomKeepsItsOrderAndItsTurn(t *testing.T) {
	const download, page = 41000, 42000
	type offer struct {
		port    int
		packets int
	}
	for _, test := range []struct {
		name string
		// offered in this order; a packet by itself, or a group
		single bool
		offers []offer
		want   [][]connectionTurnsMessage
	}{
		{"the packets of two connections in one message", true,
			[]offer{{page, 1}, {page, 1}, {page, 1}, {page + 1, 1}, {page + 1, 1}},
			[][]connectionTurnsMessage{{{page, 0, 3}, {page + 1, 0, 2}}}},
		{"a download's group beside a page", false,
			[]offer{{download, 3}, {download, 3}, {page, 1}},
			[][]connectionTurnsMessage{{{download, 0, 3}}, {{page, 0, 1}}, {{download, 3000, 3}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			// Keep the process-global pool statistics worker outside the bubble.
			MessagePoolReturn(MessagePoolGet(1))
			synctest.Test(t, func(t *testing.T) {
				budget := NewTransferMemoryBudget(mib(1))
				refuse := atomic.Bool{}
				other := ByteCount(0)
				f := newConnectionTurnsFixture(t, func(s *SendBufferSettings) {
					s.ResendQueueBudget = budget
					s.ResendQueueRetainedByteAccounting = true
					s.beforeGroupRetainForTest = func() {
						if refuse.CompareAndSwap(true, false) {
							other = budget.Available()
							if !budget.TryReserve(other) {
								t.Error("premise: the other owner did not get the memory")
							}
						}
					}
				})
				send := func(offer offer) {
					if test.single {
						f.offerPacket(offer.port, 500)
					} else {
						f.offerGroup(offer.port, offer.packets)
					}
				}
				f.loop.stop(t, func() bool { return true }, func() { send(test.offers[0]) }, func() {
					for _, offer := range test.offers[1:] {
						send(offer)
					}
					refuse.Store(true)
				})
				if refuse.Load() || other == 0 || len(f.senderOut) != 0 {
					t.Fatalf("premise: the other owner has %d bytes, %d messages left", other, len(f.senderOut))
				}
				budget.Release(other)
				if messages := f.receiveAll(); !slices.EqualFunc(messages, test.want, slices.Equal) {
					t.Errorf("messages left as %v, want %v", messages, test.want)
				}
			})
		})
	}
}

// A request may pass its connection's acknowledgements that wait for room, on every kind
// of carrier. The exit then hears the newest of them first, with the request. Each older
// one after it changes nothing: the exit keeps what is unconfirmed and no more, and the
// greatest window, and sends nothing again.
func TestAcknowledgementsPassedByARequestChangeNothingAtTheExit(t *testing.T) {
	const base, request = uint32(101), 3
	type state struct {
		confirmed, windowEnd uint32
		unconfirmed          ByteCount
	}
	// The exit's states from the request on, for packets in this order.
	run := func(t *testing.T, order []int) (states []state) {
		synctest.Test(t, func(t *testing.T) {
			f := newTcpReturnFlightFixture(t, 1, base, []byte("abcdefghijklmnop"), 128, nil)
			defer f.close()
			for _, index := range order {
				f.sequence.mutex.Lock()
				f.sequence.applySendAckWithLock(&[]parsedTcp{
					{ack: true, ackNumber: base + 4, windowSize: 124},
					{ack: true, ackNumber: base + 8, windowSize: 60},
					{ack: true, ackNumber: base + 12, windowSize: 116},
					{ack: true, ackNumber: base + 12, windowSize: 116, payload: []byte("request")},
				}[index])
				f.sequence.mutex.Unlock()
				synctest.Wait()
				f.sequence.mutex.Lock()
				if 0 < len(states) || index == request {
					states = append(states, state{f.sequence.receiveSeqAck, f.sequence.receiveWindowEnd, f.sequence.returnByteCount})
				}
				if 1 < f.sequence.returnDuplicateAcks || 0 < f.sequence.returnAttempts || 0 < len(f.snapshot()) {
					t.Errorf("after packet %d of %v there are %d repeated acknowledgements, %d attempts and %d packets sent again",
						index, order, f.sequence.returnDuplicateAcks, f.sequence.returnAttempts, len(f.snapshot()))
				}
				f.sequence.mutex.Unlock()
			}
		})
		return states
	}
	want := run(t, []int{0, 1, 2, request})[0]
	if want.confirmed != base+12 || want.windowEnd != base+128 || want.unconfirmed <= 0 {
		t.Fatalf("premise: in order the exit has %+v", want)
	}
	every := func(*SendPack) bool { return true }
	for name, next := range map[string]func(*sendPackScheduler, func(*SendPack) bool) *SendPack{
		"in turn":         func(s *sendPackScheduler, held func(*SendPack) bool) *SendPack { return s.TakeInTurn(held, every) },
		"flow by flow":    func(s *sendPackScheduler, held func(*SendPack) bool) *SendPack { return s.TakeEligible(held, every) },
		"past the window": func(s *sendPackScheduler, held func(*SendPack) bool) *SendPack { return s.TakePastTurn(held, every) },
	} {
		t.Run(name, func(t *testing.T) {
			scheduler, packs, order := newSendPackScheduler(), []*SendPack{}, []int{}
			for index := range request + 1 {
				packs = append(packs, testScheduledPackOf(testSendSchedulingKey(1000), 40))
				packs[index].pureTcpAck = index < request
				scheduler.Push(packs[index])
			}
			room := false
			held := func(sendPack *SendPack) bool { return sendPack.pureTcpAck && !room }
			for sendPack := next(scheduler, held); sendPack != nil; sendPack = next(scheduler, held) {
				order, room = append(order, slices.Index(packs, sendPack)), true
			}
			if !slices.Equal(order, []int{request, 0, 1, 2}) {
				t.Fatalf("premise: the packets leave in the order %v", order)
			}
			for index, got := range run(t, order) {
				if got != want {
					t.Errorf("after packet %d of %v the exit has %+v, want %+v as in order", order[index], order, got, want)
				}
			}
		})
	}
}
