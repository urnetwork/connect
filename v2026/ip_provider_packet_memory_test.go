package connect

import (
	"bytes"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// An exit with several open connections of one client, which take nothing until the
// test does. It follows the packets of one message from there to the connections.
type packetMemoryFixture struct {
	*missingRoomFixture
	paths       []*IpPath
	connections []*TcpSequence
	// the message's packets, and which connection each is for
	packets        [][]byte
	connectionOf   []int
	handedOn       chan struct{}
	goOn           chan struct{}
	heldBefore     int
	paidBefore     ByteCount
	natPaidBefore  ByteCount
	messageOwnPaid ByteCount
}

func newPacketMemoryFixture(t *testing.T, connectionCount int) *packetMemoryFixture {
	t.Helper()
	self := &packetMemoryFixture{
		missingRoomFixture: openMissingRoomFixture(t, 1, NewTransferMemoryBudget(mib(4))),
		handedOn:           make(chan struct{}, 1),
		goOn:               make(chan struct{}),
	}
	// runs after the exit's own callback, so the packets are handed on by then
	self.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		if frames[0].MessageType == protocol.MessageType_IpIpPacketToProvider {
			self.handedOn <- struct{}{}
			select {
			case <-self.goOn:
			case <-self.ctx.Done():
			}
		}
	})
	for i := range connectionCount {
		path := reliableDeliveryTestPath(4)
		path.SourcePort += 1 + i
		syn := MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagSyn, 100, nil))
		if !self.nat.SendPacket(SourceId(self.sender.ClientId()), protocol.ProvideMode_Public, syn, 0) {
			MessagePoolReturn(syn)
			t.Fatal("the connection was not opened")
		}
		self.paths = append(self.paths, path)
		self.connections = append(self.connections, <-self.opened)
		synctest.Wait()
	}
	return self
}

// Sends one message whose packets go to the connections in turn. It arrives, and its
// callback stays open after the packets were handed on.
func (self *packetMemoryFixture) send(packetCount int, wrapped bool) {
	self.t.Helper()
	version := DefaultProtocolVersion
	if wrapped {
		version = 1
	}
	frames := []*protocol.Frame{}
	next := make([]uint32, len(self.connections))
	for i := range packetCount {
		connection := i % len(self.connections)
		payload := bytes.Repeat([]byte{byte(7 + i)}, 1240)
		packet := ipOosTcpPacketSequence(self.paths[connection], tcpFlagAck, 101+next[connection], payload)
		next[connection] += uint32(len(payload))
		self.packets = append(self.packets, slices.Clone(packet))
		self.connectionOf = append(self.connectionOf, connection)
		if !wrapped {
			packet = MessagePoolCopy(packet)
		}
		frame, err := ipPacketToProviderFrame(packet, version)
		if err != nil || frame.Raw == wrapped {
			self.t.Fatalf("the packet has another form: %v %v", frame, err)
		}
		frames = append(frames, frame)
	}
	// behind one that has no answer yet, as only the first carries the contract
	self.forward(self.offered(), self.receiverIn)
	message := self.offered(frames...)
	scan := self.scanned(message)
	if scan.contractFrameSet || len(message.pack.Frames) != packetCount {
		self.t.Fatalf("the message holds %d packets instead of %d, and a contract: %t",
			len(message.pack.Frames), packetCount, scan.contractFrameSet)
	}
	self.messageOwnPaid = scan.retainedByteCount - scan.payloadRootByteCount +
		(receiveDeliveryReceiptByteCount+ByteCount(packetCount)*receiveDeliveryPacketByteCount+63)/64*64
	// the wire has a buffer of another kind, so only the packets are counted
	wire := slices.Clone(message.bytes)
	MessagePoolReturn(message.bytes)
	message.bytes = wire
	self.heldBefore = fullPacketBufferCount()
	self.paidBefore, self.natPaidBefore = self.root.UsedByteCount(), self.natBudget().UsedByteCount()
	self.forward(message, self.receiverIn)
	select {
	case <-self.handedOn:
	default:
		self.t.Fatal("the message wasn't delivered")
	}
}

func (self *packetMemoryFixture) natBudget() *TransferMemoryBudget {
	return self.nat.settings.MemoryBudget
}

// Runs step while others overwrite every buffer that nobody holds, and once more after it.
func (self *packetMemoryFixture) step(step func()) {
	self.t.Helper()
	go func() {
		for range 8 {
			overwriteFreeBuffers()
		}
	}()
	step()
	synctest.Wait()
	overwriteFreeBuffers()
}

// Takes the packet that its connection has waiting in the queue, and compares it.
func (self *packetMemoryFixture) take(index int) *TcpSendItem {
	self.t.Helper()
	select {
	case item := <-self.connections[self.connectionOf[index]].sendItems:
		if !bytes.Equal(item.ipPacket, self.packets[index]) {
			self.t.Fatalf("packet %d of %d has other bytes", index, len(self.packets))
		}
		return item
	default:
		self.t.Fatalf("packet %d of %d didn't reach its connection", index, len(self.packets))
		return nil
	}
}

// Lets the first packet of a connection into its queue, past the one that opened it.
func (self *packetMemoryFixture) begin(connection int) {
	self.t.Helper()
	opening := <-self.connections[connection].sendItems
	self.paidBefore -= opening.memory.bytes
	opening.release()
}

// Whether each packet that isn't given back yet has one buffer, which is paid for once,
// with its place on the way. waiting packets have not reached their connection; the
// message pays for itself until all have.
func (self *packetMemoryFixture) check(when string, waiting int, reached int) {
	self.t.Helper()
	self.checkBeside(when, waiting, reached, 0)
}

// Like check, with buffers beside those of the packets that nobody pays for.
func (self *packetMemoryFixture) checkBeside(when string, waiting int, reached int, unpaid int) {
	self.t.Helper()
	const buffer = packetPoolSize + MessagePoolMetaByteCount
	paid := self.root.UsedByteCount() - self.paidBefore
	wantPaid := ByteCount(waiting)*(buffer+receiveDeliveryTcpItemByteCount) +
		ByteCount(reached)*natPacketMemoryByteCount(make([]byte, buffer))
	if 0 < waiting {
		wantPaid += self.messageOwnPaid
	}
	if held := fullPacketBufferCount() - self.heldBefore; held != waiting+reached+unpaid {
		self.t.Errorf("%s: %d buffers are held for %d packets, %d of them unpaid", when, held, waiting+reached, unpaid)
	}
	if paid != wantPaid {
		self.t.Errorf("%s: %d bytes are paid, want %d: %d buffers of %d bytes are held",
			when, paid, wantPaid, fullPacketBufferCount()-self.heldBefore, buffer)
	}
}

// The buffers for a full packet that somebody holds.
func fullPacketBufferCount() (count int) {
	eachMessagePoolShard(func(pool *messagePool, shard *messagePoolShard) {
		if pool.size == packetPoolSize {
			count += int(shard.taken - shard.returned)
		}
	})
	return
}

func overwriteFreeBuffers() {
	eachMessagePoolShard(func(pool *messagePool, shard *messagePoolShard) {
		for _, buffer := range shard.pool[:shard.count] {
			for i := range pool.size {
				buffer[i] = 0xff
			}
		}
	})
}

func eachMessagePoolShard(look func(pool *messagePool, shard *messagePoolShard)) {
	for _, pool := range orderedMessagePools() {
		for i := range pool.shards {
			func() {
				shard := &pool.shards[i]
				shard.stateLock.Lock()
				defer shard.stateLock.Unlock()
				look(pool, shard)
			}()
		}
	}
}

// The memory of a packet that is on its way to its connection is paid for once at every
// step: by its message, by the exit's connections, and by the message again when those
// have no room. The packets of one message can go at different times and in any order.
func TestAPacketsMemoryIsCountedOnce(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		for _, packetCount := range []int{1, 2, 8} {
			for _, turnedRound := range []bool{false, true} {
				testPacketsToTheirOwnConnections(t, packetCount, turnedRound, wrapped)
				testPacketsToOneConnection(t, packetCount, turnedRound, wrapped)
			}
		}
	}
}

// Up to where the packets wait for their connections.
func (self *packetMemoryFixture) handOver(packetCount int, wrapped bool) {
	self.t.Helper()
	self.send(packetCount, wrapped)
	overwriteFreeBuffers()
	// nothing goes on before the message has been handed on as a whole
	if used := self.natBudget().UsedByteCount(); used != self.natPaidBefore {
		self.t.Errorf("the connections took %d bytes while the message was handed on", used-self.natPaidBefore)
	}
	// An older client wraps its packets. The exit takes each out into a buffer of its own,
	// and what it came in is held beside that until the message has been handed on.
	unpaid := 0
	if wrapped {
		unpaid = packetCount
	}
	self.checkBeside("while the message is handed on", packetCount, 0, unpaid)
	room := self.natBudget().TotalByteCount()
	self.natBudget().SetTotalByteCount(self.natBudget().UsedByteCount())
	self.step(func() { self.goOn <- struct{}{} })
	self.check("while the connections have no room", packetCount, 0)
	self.step(func() { self.natBudget().SetTotalByteCount(room) })
	if used := self.natBudget().UsedByteCount(); used <= self.natPaidBefore {
		self.t.Error("the connections took no packet")
	}
	self.check("while the packets wait for their connections", packetCount, 0)
}

func testPacketsToTheirOwnConnections(t *testing.T, packetCount int, turnedRound bool, wrapped bool) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newPacketMemoryFixture(t, packetCount)
		f.handOver(packetCount, wrapped)
		for count := range packetCount {
			index := count
			if turnedRound {
				index = packetCount - 1 - count
			}
			f.step(func() { f.begin(index) })
			f.check("in the connection's queue", packetCount-count-1, 1)
			item := f.take(index)
			f.step(item.release)
			f.check("after the connection has sent it", packetCount-count-1, 0)
		}
	})
}

func testPacketsToOneConnection(t *testing.T, packetCount int, turnedRound bool, wrapped bool) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newPacketMemoryFixture(t, 1)
		f.handOver(packetCount, wrapped)
		f.step(func() { f.begin(0) })
		items := []*TcpSendItem{}
		for index := range packetCount {
			f.check("in the connection's queue", packetCount-index-1, index+1)
			items = append(items, f.take(index))
			// the connection keeps it and has a place for the next one
			f.step(items[index].admissionCapacity.notify)
		}
		if turnedRound {
			slices.Reverse(items)
			slices.Reverse(f.packets)
		}
		for index, item := range items {
			if !bytes.Equal(item.ipPacket, f.packets[index]) {
				t.Errorf("packet %d of %d changed at its connection", index, packetCount)
			}
			f.step(item.release)
			f.check("after the connection has sent it", 0, packetCount-index-1)
		}
	})
}

// A client that goes while its packets are on their way leaves no memory paid and none
// held but for the packets that its connections have, and those keep their bytes.
func TestAPacketsMemoryGoesBackWithItsClient(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		for _, packetCount := range []int{1, 2, 8} {
			testPacketsWhoseClientGoes(t, packetCount, wrapped)
		}
	}
}

func testPacketsWhoseClientGoes(t *testing.T, packetCount int, wrapped bool) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newPacketMemoryFixture(t, packetCount)
		f.handOver(packetCount, wrapped)
		items := []*TcpSendItem{}
		for index := range packetCount / 2 {
			f.step(func() { f.begin(index) })
			items = append(items, f.take(index))
		}
		sequence := f.receiveSequence()
		f.step(sequence.Cancel)
		f.check("after the client went", 0, len(items))
		for index, item := range items {
			if !bytes.Equal(item.ipPacket, f.packets[index]) {
				t.Errorf("packet %d of %d changed when its client went", index, packetCount)
			}
			f.step(item.release)
		}
		f.check("after the connections have sent the rest", 0, 0)
	})
}

// However full an exit's memory is, everything gets through once the connections take
// packets again, for one client and beside others.
func TestAFullExitPassesEverythingOnLater(t *testing.T) {
	for _, clientCount := range []int{1, 3} {
		assertMessagePoolOwnership(t)
		synctest.Test(t, func(t *testing.T) {
			const messageCount = 12
			root := NewTransferMemoryBudget(mib(4))
			clients := []*missingRoomFixture{}
			for range clientCount {
				client := openMissingRoomFixture(t, 1, root)
				for i := range messageCount {
					payload := bytes.Repeat([]byte{byte(7 + i)}, 1240)
					client.payloads = append(client.payloads, payload)
				}
				clients = append(clients, client)
			}
			clients[0].leave(kib(40))
			for _, client := range clients {
				for i, payload := range client.payloads {
					client.forward(client.offered(client.packet(101+uint32(i*len(payload)), payload)), client.receiverIn)
				}
			}
			// the connections take nothing
			for range 3 {
				carryAll(clients)
			}
			refused := uint64(0)
			for _, client := range clients {
				refused += client.receiver.ReceiveStats().PackHandoffDropCount
			}
			if refused == 0 {
				t.Fatal("the exit's memory was never full")
			}
			arrived := make([]int, clientCount)
			for round := 0; ; round++ {
				left := 0
				for i, client := range clients {
					select {
					case item := <-client.tcp.sendItems:
						if !bytes.Equal(item.tcp.payload, client.payloads[arrived[i]]) {
							t.Fatalf("the connection got other bytes after %d packets", arrived[i])
						}
						item.release()
						arrived[i]++
					default:
					}
					left += messageCount - arrived[i]
				}
				if left == 0 {
					t.Logf("%d clients: all arrived after %d rounds, %d messages were refused", clientCount, round, refused)
					return
				}
				if 20*messageCount*clientCount < round {
					t.Fatalf("%d of %d packets never arrived: %v", left, messageCount*clientCount, arrived)
				}
				carryAll(clients)
			}
		})
	}
}

// Carries everything that is on the wires, both ways, and lets a little time pass.
func carryAll(clients []*missingRoomFixture) {
	for _, client := range clients {
		client.answer()
		for len(client.senderOut) != 0 {
			client.forward(client.take(client.senderOut), client.receiverIn)
		}
		client.answer()
	}
	time.Sleep(100 * time.Millisecond)
	synctest.Wait()
}
