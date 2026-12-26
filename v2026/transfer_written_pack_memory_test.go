// What the packets that are written and wait for the peer's acknowledgement
// count in the ledger, against the heap they take.
package connect

import (
	"bytes"
	"fmt"
	"net"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/urnetwork/connect/v2026/protocol"
)

// What the program holds on the heap at rest besides what its pools hold free.
// A written packet's own buffer is free again.
func heapOutsidePoolsByteCount() ByteCount {
	synctest.Wait()
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return ByteCount(stats.HeapAlloc) - GetPoolRetainedStats().TotalByteCount()
}

// An app's packets on their way, waitingPackTestCount sends and messages.
type writtenPacketsTest struct {
	*tunnelFullLane
	// the sequence number of the app's next packet
	nextSequence uint32
	budget       *TransferMemoryBudget
	// what the lane held and counted before them, without its resend index
	heldBefore ByteCount
	acks       []protocol.Ack
}

func (self *writtenPacketsTest) heldByteCount() ByteCount {
	synctest.Wait()
	return self.budget.HeldByteCount() - self.resendIndexByteCount()
}

// Takes what the lane wrote from the route, to acknowledge it later.
func (self *writtenPacketsTest) takeWritten() (packetCount int) {
	self.t.Helper()
	synctest.Wait()
	for len(self.route) != 0 {
		wire := <-self.route
		pack := decodeSendPackLifecycleWirePack(self.t, wire)
		MessagePoolReturn(wire)
		packetCount += len(pack.Frames)
		self.acks = append(self.acks, protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId})
	}
	return packetCount
}

func (self *writtenPacketsTest) acknowledge() {
	self.t.Helper()
	for index := range self.acks {
		if !self.client.sendBuffer.Ack(self.peer, &self.acks[index], 0) {
			self.t.Fatal("premise: the lane refused the peer's acknowledgement")
		}
	}
	self.acks = self.acks[:0]
	synctest.Wait()
}

// Sends an app's packets, groupCount at a time, at a lane that runs and has had
// one acknowledged, and returns what they take on the heap and what they count
// once they are written.
func newWrittenPacketsTest(t *testing.T, groupCount int, configures ...func(*SendBufferSettings)) (written *writtenPacketsTest, heap ByteCount, counted ByteCount) {
	t.Helper()
	budget := NewTransferMemoryBudget(mib(4))
	written = &writtenPacketsTest{
		tunnelFullLane: newTunnelFullLaneWithSettings(t, budget, 0, func(settings *SendBufferSettings) {
			settings.SendPackLifecycleObserver = nil
			settings.SequenceBufferSize = 2 * waitingPackTestCount
			settings.ChunkSettings.SharedMaxFrames = groupCount
			settings.ChunkSettings.SharedMaxMessageByteCount = kib(2)
			for _, configure := range configures {
				configure(settings)
			}
		}),
		budget: budget,
		acks:   make([]protocol.Ack, 0, waitingPackTestCount),
	}
	payload := bytes.Repeat([]byte{0x5a}, 1000/groupCount)
	packetCount := waitingPackTestCount * groupCount
	written.nextSequence = uint32(2000 + len(payload)*packetCount)
	if written.offer(groupRecoveryPacket(1000, 500, 64, tcpFlagAck, payload)) != 1 {
		t.Fatal("premise: the first packet found no place")
	}
	written.unpark()
	if written.takeWritten() != 1 {
		t.Fatal("premise: the first packet was not written")
	}
	written.acknowledge()
	packets := [][]byte{}
	for index := range packetCount {
		packets = append(packets, groupRecoveryPacket(uint32(2000+len(payload)*index), 500, 64, tcpFlagAck, payload))
	}
	// what the test itself keeps of them is there before
	written.witnesses = append(make([][]byte, 0, len(written.witnesses)+len(packets)), written.witnesses...)
	heapOutsidePoolsByteCount()
	heapBefore, indexBefore := heapOutsidePoolsByteCount(), written.resendIndexByteCount()
	written.heldBefore = written.heldByteCount()
	for start := 0; start < len(packets); start += groupCount {
		if written.offer(packets[start:start+groupCount]...) != groupCount {
			t.Fatal("premise: the lane refused a packet")
		}
	}
	if count := written.takeWritten(); count != len(packets) {
		t.Fatalf("premise: the lane wrote %d packets, want %d", count, len(packets))
	}
	for index, witness := range written.witnesses {
		if !MessagePoolReturn(witness) {
			t.Errorf("the client still holds packet %d after its write", index)
		}
		written.witnesses[index] = nil
	}
	heap = heapOutsidePoolsByteCount() - heapBefore
	runtime.KeepAlive(packets)
	counted = written.heldByteCount() - written.heldBefore + written.resendIndexByteCount() - indexBefore
	return written, heap, counted
}

func (self *writtenPacketsTest) requireNothingHeld(end string) {
	self.t.Helper()
	if held := self.heldByteCount(); held != self.heldBefore {
		self.t.Errorf("the packets still count %d bytes %s", held-self.heldBefore, end)
	}
}

func checkWrittenAppPacketsCount(t *testing.T, groupCount int) {
	t.Helper()
	keepMessagePoolSizesForTest(t)
	// room for every buffer that a write gives back
	for _, pool := range orderedMessagePools() {
		pool.Resize(messagePoolShardCount * waitingPackTestCount * groupCount)
	}
	synctest.Test(t, func(t *testing.T) {
		written, heap, counted := newWrittenPacketsTest(t, groupCount)
		t.Logf("%d sends of %d written packets take %d bytes of the heap and count %d, each %d and %d", waitingPackTestCount,
			groupCount, heap, counted, heap/waitingPackTestCount, counted/waitingPackTestCount)
		if off := counted - heap; heap/10 < max(off, -off) {
			t.Errorf("%d sends of %d written packets count %d bytes, want the %d they take on the heap, within a tenth",
				waitingPackTestCount, groupCount, counted, heap)
		}
		written.acknowledge()
		written.requireNothingHeld("once they are acknowledged")
	})
}

// Root cause: what the client keeps to follow a packet to its acknowledgement
// counted only while the packet waited to be written.
func TestWrittenAppPacketsCountTheHeapTheyTake(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	checkWrittenAppPacketsCount(t, 1)
}

// The same for an app's small packets sent sixteen at a time.
func TestWrittenAppPacketGroupsCountTheHeapTheyTake(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	checkWrittenAppPacketsCount(t, 16)
}

// The packets of a connection that its app resets count until the peer
// acknowledges them, and nothing then.
func TestWrittenPacketsOfAResetConnectionCountUntilAcknowledged(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, groupCount := range []int{1, 16} {
		synctest.Test(t, func(t *testing.T) {
			written, _, _ := newWrittenPacketsTest(t, groupCount)
			heldWritten := written.heldByteCount()
			reset := groupRecoveryPacket(written.nextSequence, 500, 64, tcpFlagAck|tcpFlagRst, nil)
			if written.offer(reset) != 1 || written.takeWritten() != 1 {
				t.Fatal("premise: the reset was not written")
			}
			written.update.Close()
			if held := written.heldByteCount(); held < heldWritten {
				t.Errorf("the packets count %d bytes less after the reset, and are still under way", heldWritten-held)
			}
			written.acknowledge()
			written.requireNothingHeld("once the reset connection's packets are acknowledged")
		})
	}
}

// The packets under way when their client closes count nothing afterwards.
func TestWrittenPacketsCountNothingOnceTheirClientCloses(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, groupCount := range []int{1, 16} {
		synctest.Test(t, func(t *testing.T) {
			written, _, _ := newWrittenPacketsTest(t, groupCount)
			if err := written.closeClient(t.Context()); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if counted := written.budget.HeldByteCount(); counted != 0 {
				t.Errorf("%d bytes still count after the close, sent %d at a time", counted, groupCount)
			}
		})
	}
}

// A packet the lane refuses, and one the peer never acknowledges, as an app's
// datagram, count nothing once their send returns.
func TestRefusedAndUnacknowledgedPacketsCountNothingAfterwards(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		lane := &writtenPacketsTest{tunnelFullLane: newWaitingPackTestLane(t, budget, 2), budget: budget}
		apps := lane.fill()
		filled := lane.heldByteCount()
		if lane.offer(groupRecoveryPacket(3000, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000))) != 0 {
			t.Fatal("premise: a third packet of the app found a place")
		}
		if held := lane.heldByteCount(); held != filled {
			t.Errorf("the refused packet still counts %d bytes", held-filled)
		}
		lane.unpark()
		lane.acknowledgeAll(apps...)
		empty := lane.heldByteCount()
		datagram := ipOosUdpPacket(&IpPath{Version: 4, Protocol: IpProtocolUdp,
			SourceIp: net.IPv4(192, 0, 2, 91), DestinationIp: net.IPv4(198, 51, 100, 92),
			SourcePort: 44001, DestinationPort: 443}, bytes.Repeat([]byte{0x5a}, 1000))
		if lane.offer(datagram) != 1 {
			t.Fatal("premise: the lane refused the datagram")
		}
		synctest.Wait()
		wire := <-lane.route
		pack := decodeSendPackLifecycleWirePack(t, wire)
		MessagePoolReturn(wire)
		if !pack.Nack {
			t.Fatal("premise: the datagram asks for an acknowledgement")
		}
		if held := lane.heldByteCount(); held != empty {
			t.Errorf("the written datagram still counts %d bytes", held-empty)
		}
	})
}

// A packet that opens a connection at several exits at once is reserved with
// its message once it is written. It does not count a second time.
func TestWrittenPacketOfARaceCountsOnce(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		written, _, _ := newWrittenPacketsTest(t, 1)
		written.acknowledge()
		count := func(raceOrders ...uint64) (held ByteCount, counted ByteCount) {
			packet := MessagePoolCopy(groupRecoveryPacket(written.nextSequence, 500, 64, tcpFlagAck, []byte{1}))
			written.witnesses = append(written.witnesses, MessagePoolShareReadOnly(packet))
			group := &parsedPacketGroup{packets: []parsedPacket{*groupRecoveryParsed(t, packet)}, byteCount: ByteCount(len(packet))}
			group.ipPath = group.packets[0].ipPath
			group.prepareCollapseAdmission(written.update)
			before := written.budget.CountedByteCount() - written.resendIndexByteCount()
			if accepted, err := written.selected.SendGroupDetailedWithAck(group, 0, true, raceOrders...); !accepted || err != nil {
				t.Fatalf("premise: the lane refused the packet: %v", err)
			}
			if written.takeWritten() != 1 {
				t.Fatal("premise: the packet was not written")
			}
			counted = written.budget.CountedByteCount() - written.resendIndexByteCount() - before
			held = group.heldByteCount()
			written.acknowledge()
			return held, counted
		}
		if held, counted := count(); counted != held {
			t.Errorf("the packet of one exit counts %d bytes while it is under way, want %d", counted, held)
		}
		if _, counted := count(1); counted != 0 {
			t.Errorf("the packet of a race counts %d bytes beside what is reserved for it", counted)
		}
		written.requireNothingHeld("once they are acknowledged")
	})
}

// Root cause: the client kept the bytes of a written packet until the peer
// acknowledged it, although it had given the buffer back and never read it
// again. Full pools drop such a buffer, and it has to be free then, whether the
// app's send returns before the write or after it. The message is still sent
// again whole.
func TestWrittenAppPacketsFreeTheirBuffersBeforeTheyAreAcknowledged(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	keepMessagePoolSizesForTest(t)
	// the pools are full at once
	for _, pool := range orderedMessagePools() {
		pool.Clear()
		pool.Resize(0)
	}
	for _, udp := range []bool{false, true} {
		for _, writeFirst := range []bool{false, true} {
			for _, counts := range [][2]int{{1, 1}, {16, 16}, {16, 8}} {
				label := fmt.Sprintf("udp=%t write first=%t, %d packets in messages of %d", udp, writeFirst, counts[0], counts[1])
				synctest.Test(t, func(t *testing.T) {
					checkWrittenAppPacketsFreeTheirBuffers(t, label, udp, writeFirst, counts[0], counts[1])
				})
			}
		}
	}
}

func checkWrittenAppPacketsFreeTheirBuffers(t *testing.T, label string, udp bool, writeFirst bool, groupCount int, messagePacketCount int) {
	t.Helper()
	var returnFirst atomic.Bool
	var admitted atomic.Pointer[parsedPacketGroup]
	var holdReturn atomic.Pointer[chan struct{}]
	written, _, _ := newWrittenPacketsTest(t, groupCount, func(settings *SendBufferSettings) {
		settings.ChunkSettings.SharedMaxFrames = messagePacketCount
		settings.beforeGroupRetainForTest = func() {
			// Only the return itself is waited for: what the sender still
			// does afterwards runs beside the write.
			for returnFirst.Load() {
				if group := admitted.Load(); group != nil && group.completionFlags.Load()&groupCompletionReturned != 0 {
					return
				}
				runtime.Gosched()
			}
		}
		settings.afterGroupDispositionForTest = func(*SendSequence, sendGroupDisposition, []*protocol.Frame) {
			if hold := holdReturn.Swap(nil); hold != nil {
				close(*hold)
			}
		}
		settings.afterGroupAdmissionForTest = func(target sendGroupAdmissionTarget) {
			admitted.Store(target.(*parsedPacketGroup))
			if hold := holdReturn.Load(); hold != nil {
				<-*hold
			}
		}
	})
	written.acknowledge()
	written.selected.settings.UdpCollapsePrevention = false
	written.selected.settings.UdpTransferNoAck = false
	path := &IpPath{Version: 4, Protocol: IpProtocolUdp, SourceIp: net.IPv4(192, 0, 2, 91), DestinationIp: net.IPv4(198, 51, 100, 92),
		SourcePort: 44000, DestinationPort: 443}
	packets := [][]byte{}
	for index := range groupCount {
		payload := bytes.Repeat([]byte{byte(index)}, 1000/groupCount)
		packet := groupRecoveryPacket(written.nextSequence+uint32(index*len(payload)), 500, 64, tcpFlagAck, payload)
		if udp {
			packet = ipOosUdpPacket(path, payload)
		}
		packets = append(packets, packet)
	}
	if writeFirst {
		hold := make(chan struct{})
		holdReturn.Store(&hold)
	} else {
		admitted.Store(nil)
		returnFirst.Store(true)
	}
	first := len(written.witnesses)
	if written.offer(packets...) != groupCount {
		t.Fatalf("premise: %s: the lane refused a packet", label)
	}
	if count := written.takeWritten(); count != groupCount {
		t.Fatalf("premise: %s: %d packets were written, want %d", label, count, groupCount)
	}
	buffers := make([]weak.Pointer[byte], 0, groupCount)
	for index, witness := range written.witnesses[first:] {
		buffers = append(buffers, weak.Make(&witness[0]))
		written.witnesses[first+index] = nil
		if !MessagePoolReturn(witness) {
			t.Errorf("%s: the client still holds packet %d after its write", label, index)
		}
	}
	runtime.GC()
	keptCount := 0
	for _, buffer := range buffers {
		if buffer.Value() != nil {
			keptCount++
		}
	}
	if written.heldByteCount() <= written.heldBefore {
		t.Fatalf("premise: %s: the packets are no longer under way", label)
	}
	if keptCount != 0 {
		t.Errorf("%s: %d written packets keep their buffer on the heap until they are acknowledged", label, keptCount)
	}
	// the peer stays silent until every message comes again
	again := make([]bool, groupCount)
	for range 20 {
		if !slices.Contains(again, false) {
			break
		}
		time.Sleep(time.Second)
		synctest.Wait()
		for len(written.route) != 0 {
			wire := <-written.route
			for _, frame := range decodeSendPackLifecycleWirePack(t, wire).Frames {
				index := slices.IndexFunc(packets, func(packet []byte) bool { return bytes.Equal(packet, frame.MessageBytes) })
				if index < 0 {
					t.Fatalf("%s: a packet came again with other bytes", label)
				}
				again[index] = true
			}
			MessagePoolReturn(wire)
		}
	}
	if slices.Contains(again, false) {
		t.Errorf("%s: not every packet came again: %v", label, again)
	}
	written.acknowledge()
	written.requireNothingHeld("once they are acknowledged")
}
