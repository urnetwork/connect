// A packet that waits behind a missing one keeps its own contents and nothing
// more. The message it came in is free again once its packets are read, so the
// same memory holds more of a download while a lost packet is sent again.
// Real clients over in-memory routes, in the clear and encrypted; the counts
// are the message pool's own.
package connect

import (
	"bytes"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// How the messages of one case look.
type heldMessageShape struct {
	encrypted       bool
	packetCount     int
	packetByteCount int
}

func heldMessageShapes() []heldMessageShape {
	shapes := []heldMessageShape{}
	for _, encrypted := range []bool{false, true} {
		shapes = append(shapes,
			heldMessageShape{encrypted: encrypted, packetCount: 1, packetByteCount: 212},
			heldMessageShape{encrypted: encrypted, packetCount: 1, packetByteCount: 1280},
			heldMessageShape{encrypted: encrypted, packetCount: 8, packetByteCount: 1280},
		)
	}
	return shapes
}

// The payload roots one held message keeps: each packet in its pool class.
func (self heldMessageShape) packetRootByteCount() ByteCount {
	return ByteCount(self.packetCount) * receiveMemoryScanCopyRoot(self.packetByteCount)
}

// A sender whose messages the test carries to a receiver one at a time.
type heldMessageFixture struct {
	*tlsWirePair
	t     *testing.T
	shape heldMessageShape
	root  *TransferMemoryBudget
	// messages the sender wrote and the receiver has not seen, by send order
	wires [][]byte
	// every packet in send order, and what reached the receiver's application
	sent      [][]byte
	delivered [][]byte
}

func newHeldMessageFixture(t *testing.T, shape heldMessageShape, rootByteCount ByteCount) *heldMessageFixture {
	t.Helper()
	fixture := &heldMessageFixture{t: t, shape: shape, root: NewTransferMemoryBudget(rootByteCount)}
	rx := NewTransferMemoryBudgetWithParent(rootByteCount, fixture.root)
	fixture.tlsWirePair = newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
		if !shape.encrypted {
			settings.EncryptionSettings.Mode = EncryptionModeOff
		}
		if side == 0 {
			settings.SendBufferSettings.ChunkSettings = DefaultSendBufferChunkSettings()
			return
		}
		receive := settings.ReceiveBufferSettings
		receive.ReceiveQueueBudget = rx
		receive.ReceiveQueueRetainedByteAccounting = true
		receive.ReceiveQueueMinByteCount = 0
		receive.ReceiveQueueMaxByteCount = rootByteCount
	})
	t.Cleanup(func() {
		fixture.close()
		for _, wire := range fixture.wires {
			MessagePoolReturn(wire)
		}
		if used, counted := fixture.root.UsedByteCount(), fixture.root.CountedByteCount(); used != 0 || counted != 0 {
			t.Errorf("the closed receiver still accounts for %d + %d bytes", used, counted)
		}
	})
	// an H1 route that takes a whole group of packets in one message
	manager := fixture.clients[0].RouteManager()
	for _, transport := range func() []Transport {
		manager.mutex.Lock()
		defer manager.mutex.Unlock()
		return slices.Collect(maps.Keys(manager.writerMatchState.transportRoutes))
	}() {
		if transport.MatchesSend(DestinationId(fixture.ids[1])) {
			manager.RemoveTransport(transport)
		}
	}
	manager.UpdateTransportWithProperties(newPrivateH1PeerGateway(fixture.ids[1], TransportTypeH1),
		[]Route{fixture.out[0]}, TransferCarrierProperties{MaxMessageByteCount: 16 * 1024})
	fixture.clients[1].AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			if frame.MessageType == protocol.MessageType_IpIpPacketFromProvider {
				fixture.delivered = append(fixture.delivered, bytes.Clone(frame.MessageBytes))
			}
		}
	})
	if err := fixture.waitResult("the first message", fixture.send("warm")); err != nil {
		t.Fatal(err)
	}
	// from here the test is the route
	fixture.setWirePolicy(func(side int, wire []byte) bool {
		if side == 0 {
			fixture.wires = append(fixture.wires, MessagePoolCopy(wire))
			return false
		}
		return true
	})
	return fixture
}

// Sends one message of the case's shape and takes it off the route.
func (self *heldMessageFixture) write() {
	self.t.Helper()
	frames := []*protocol.Frame{}
	for range self.shape.packetCount {
		headerByteCount := Ipv4HeaderSizeWithoutExtensions + TcpHeaderSizeWithoutExtensions
		payload := bytes.Repeat([]byte{byte(len(self.sent) + 1)}, self.shape.packetByteCount-headerByteCount)
		packet := MessagePoolCopy(ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, uint32(101+len(self.sent)), payload))
		self.sent = append(self.sent, bytes.Clone(packet))
		frame, err := ipPacketFromProviderFrame(packet, 2)
		if err != nil {
			self.t.Fatal(err)
		}
		frames = append(frames, frame)
	}
	written := len(self.wires)
	accepted, err := self.clients[0].sendGroupWithTimeoutDetailed(frames, self.ids[1], func(error) {}, time.Second)
	if !accepted || err != nil {
		self.t.Fatalf("the sender refused a message: accepted=%t err=%v", accepted, err)
	}
	synctest.Wait()
	if len(self.wires) != written+1 {
		self.t.Fatalf("one message went out as %d", len(self.wires)-written)
	}
}

// Hands the receiver the message at index of those it has not seen, and returns
// the pool bytes it keeps of it.
func (self *heldMessageFixture) deliver(index int) ByteCount {
	self.t.Helper()
	// Without what the test itself keeps: what the sender wrote, now also the
	// missing message again.
	outstanding := func() ByteCount {
		_, byteCount := messagePoolOutstandingSnapshot()
		for _, wire := range self.wires {
			byteCount -= MessagePoolRootByteCount(wire)
		}
		return byteCount
	}
	before := outstanding()
	wire := self.wires[index]
	self.wires = slices.Delete(self.wires, index, index+1)
	self.in[1] <- wire
	synctest.Wait()
	return outstanding() - before
}

// What the receiver holds behind the missing message, in order.
func (self *heldMessageFixture) held() []*receiveItem {
	items := []*receiveItem{}
	receiveBuffer := self.clients[1].receiveBuffer
	receiveBuffer.mutex.Lock()
	defer receiveBuffer.mutex.Unlock()
	for _, sequence := range receiveBuffer.receiveSequences {
		items = append(items, sequence.receiveQueue.AscendingItems(nil)...)
	}
	return items
}

// Every message behind the missing one keeps its packets in the pool, and is
// charged for them and its own record. Kept with the message it came in, a
// 1280-byte packet took 5,120 bytes instead of 3,072, and a 212-byte one 3,328
// instead of 1,280.
func TestMessageHeldBehindAMissingOneKeepsOnlyItsPackets(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, shape := range heldMessageShapes() {
		ownedTestWireSynctest(t, func(t *testing.T) {
			const heldCount = 5
			fixture := newHeldMessageFixture(t, shape, mib(2))
			for range 1 + heldCount {
				fixture.write()
			}
			largest := ByteCount(0)
			for index := range heldCount {
				largest = max(largest, MessagePoolRootByteCount(fixture.wires[1]))
				if kept := fixture.deliver(1); kept != shape.packetRootByteCount() {
					t.Errorf("%+v: message %d keeps %d pool bytes, its packets %d", shape, index, kept, shape.packetRootByteCount())
				}
			}
			items := fixture.held()
			if len(items) != heldCount || len(fixture.delivered) != 0 {
				t.Fatalf("%+v: %d messages wait and %d packets came through", shape, len(items), len(fixture.delivered))
			}
			for index, item := range items {
				if want := shape.packetRootByteCount() + item.decodedOwner.metadataQueueByteCount(); item.QueueByteCount() != want {
					t.Errorf("%+v: message %d is charged %d bytes and holds %d", shape, index, item.QueueByteCount(), want)
				}
			}
			// The message being read is accounted for while the packets are
			// copied out of it: by the decrypt slot, or counted.
			slot := fixture.root.CountedByteCount()
			if shape.encrypted {
				slot = fixture.clients[1].receiveDecodeReservedByteCount.Load()
			}
			if slot < largest {
				t.Errorf("%+v: a message of %d bytes is read with %d accounted for", shape, largest, slot)
			}
			fixture.deliver(0)
			if len(fixture.delivered) != len(fixture.sent) || len(fixture.held()) != 0 {
				t.Fatalf("%+v: %d of %d packets came through once the missing one arrived", shape, len(fixture.delivered), len(fixture.sent))
			}
		})
	}
}

// The memory of a message that was read goes to the next one, while its packets
// still wait. They reach the application unchanged, and in order.
func TestPacketsHeldBehindAMissingOneOutliveTheMessageTheyCameIn(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, shape := range heldMessageShapes() {
		// full free lists would drop the message instead of keeping it for reuse
		ClearMessagePools()
		ownedTestWireSynctest(t, func(t *testing.T) {
			const heldCount = 5
			fixture := newHeldMessageFixture(t, shape, mib(2))
			for range 1 + heldCount {
				fixture.write()
			}
			for index := range heldCount {
				wire := fixture.wires[1]
				read := bytes.Clone(wire)
				fixture.deliver(1)
				// It is overwritten here, unless another message has it already.
				overwriteFreeMessagesForTest()
				if bytes.Equal(wire, read) {
					t.Fatalf("%+v: message %d was not free again once it was read", shape, index)
				}
			}
			fixture.deliver(0)
			overwriteFreeMessagesForTest()
			if len(fixture.delivered) != len(fixture.sent) {
				t.Fatalf("%+v: %d of %d packets came through", shape, len(fixture.delivered), len(fixture.sent))
			}
			for index, packet := range fixture.delivered {
				if !bytes.Equal(packet, fixture.sent[index]) {
					t.Fatalf("%+v: packet %d changed while it waited", shape, index)
				}
			}
		})
	}
}

// Takes every free buffer of the pool, overwrites it and gives it back: what a
// later message does to them. Only for a test whose other goroutines wait.
func overwriteFreeMessagesForTest() {
	for _, pool := range orderedMessagePools() {
		taken := [][]byte{}
		for 0 < pool.snapshot().retained {
			message := MessagePoolGet(pool.size)
			for index := range message {
				message[index] = 0xa5
			}
			taken = append(taken, message)
		}
		for _, message := range taken {
			MessagePoolReturn(message)
		}
	}
}
