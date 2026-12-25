// What the packets that wait for a lane count in the ledger, against the heap
// they take.
package connect

import (
	"bytes"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

const waitingPackTestCount = 64

// A lane that stands still, with room for all the packets at its places or for
// the first two alone, and without the observers a test sets.
func newWaitingPackTestLane(t *testing.T, budget *TransferMemoryBudget, placeCount int) *tunnelFullLane {
	t.Helper()
	return newTunnelFullLaneWithSettings(t, budget, 0, func(settings *SendBufferSettings) {
		settings.SendPackLifecycleObserver = nil
		settings.SequenceBufferSize = placeCount
	})
}

// Has offer make the packets wait, and requires that they count what they take
// on the heap, within a tenth, and nothing once they are written. held are the
// packets that hold the lane.
func (self *tunnelFullLane) checkWaitingPacketsCount(budget *TransferMemoryBudget, held [][]byte, packets [][]byte, offer func(packets [][]byte) bool) {
	self.t.Helper()
	// what the test itself keeps of them is there before
	self.witnesses = append(make([][]byte, 0, len(self.witnesses)+len(packets)), self.witnesses...)
	heapByteCount := func() ByteCount {
		synctest.Wait()
		// nothing is taken from a free list or lies in one
		for _, pool := range orderedMessagePools() {
			pool.Clear()
		}
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return ByteCount(stats.HeapAlloc)
	}
	heapByteCount()
	heapBefore, countedBefore := heapByteCount(), budget.CountedByteCount()
	if !offer(packets) {
		self.t.Fatal("premise: the lane refused a packet")
	}
	heap := heapByteCount() - heapBefore
	counted := budget.CountedByteCount() - countedBefore
	self.t.Logf("%d waiting packets take %d bytes of the heap and count %d, each %d and %d", len(packets), heap, counted, heap/ByteCount(len(packets)), counted/ByteCount(len(packets)))
	if off := counted - heap; heap/10 < max(off, -off) {
		self.t.Errorf("%d waiting packets count %d bytes, want the %d they take on the heap, within a tenth", len(packets), counted, heap)
	}
	self.unpark()
	self.acknowledgeConnections(self.packetsByConnection(append(held, packets...))...)
	// the lane keeps the index of what waited and of its resend queue
	if counted, index := budget.CountedByteCount(), self.indexByteCount(); counted != index {
		self.t.Errorf("the written packets still count %d bytes", counted-index)
	}
}

// Each connection's packets in the order they were offered. The app's and the
// tunnel's connection take turns at the lane.
func (self *tunnelFullLane) packetsByConnection(packets [][]byte) (connections [][][]byte) {
	self.t.Helper()
	indexes := map[sendSchedulingKey]int{}
	for _, packet := range packets {
		path, err := ParseIpPath(packet)
		if err != nil {
			self.t.Fatal(err)
		}
		key := ipSendSchedulingKey(path)
		index, ok := indexes[key]
		if !ok {
			index = len(connections)
			indexes[key] = index
			connections = append(connections, nil)
		}
		connections[index] = append(connections[index], packet)
	}
	return
}

// Root cause: a waiting packet counted its envelope, its frame and the size of
// its pool class alone. What the client keeps to follow it, its addresses and
// what the heap rounds up counted nothing: 713 of the 1729 bytes a tunnel's
// packet takes.
func TestWaitingTunnelPacketsCountTheHeapTheyTake(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		lane := newWaitingPackTestLane(t, budget, 2)
		held := lane.fill()
		packets := [][]byte{}
		for index := range waitingPackTestCount {
			packets = append(packets, lane.packet(uint32(1+60*index), tcpFlagAck, bytes.Repeat([]byte{byte(index)}, 60)))
		}
		lane.checkWaitingPacketsCount(budget, held, packets, func(packets [][]byte) bool {
			for _, packet := range packets {
				if !lane.pump(packet) {
					return false
				}
			}
			return true
		})
	})
}

// An app's packets of 1000 bytes that wait at the lane's places, sent
// groupCount at a time.
func checkWaitingAppPacketsCount(t *testing.T, groupCount int) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		lane := newWaitingPackTestLane(t, budget, 2*waitingPackTestCount)
		payload := bytes.Repeat([]byte{0x5a}, 1000)
		first := groupRecoveryPacket(1000, 500, 64, tcpFlagAck, payload)
		if lane.offer(first) != 1 {
			t.Fatal("premise: the first packet found no place")
		}
		lane.requireParked()
		packets := [][]byte{}
		for index := range waitingPackTestCount {
			packets = append(packets, groupRecoveryPacket(uint32(2000+1000*index), 500, 64, tcpFlagAck, payload))
		}
		lane.checkWaitingPacketsCount(budget, [][]byte{first}, packets, func(packets [][]byte) bool {
			for start := 0; start < len(packets); start += groupCount {
				if lane.offer(packets[start:start+groupCount]...) != groupCount {
					return false
				}
			}
			return true
		})
	})
}

// The same for an app's packets, each sent alone: 944 of the 3752 bytes one
// takes counted nothing.
func TestWaitingAppPacketsCountTheHeapTheyTake(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	checkWaitingAppPacketsCount(t, 1)
}

// The same for an app's packets sent sixteen at a time: 595 of the 2766 bytes
// one takes counted nothing.
func TestWaitingAppPacketGroupsCountTheHeapTheyTake(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	checkWaitingAppPacketsCount(t, 16)
}

// The same for the closes of an app's connections, which wait beyond the
// places.
func TestWaitingClosesCountTheHeapTheyTake(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		lane := newWaitingPackTestLane(t, budget, 2)
		lane.acknowledged(1000)
		held := append(lane.fill(), lane.fillControls(3000)...)
		packets := [][]byte{}
		for index := range waitingPackTestCount {
			packets = append(packets, groupRecoveryPacket(3000, uint32(502+index), 64, tcpFlagAck|tcpFlagFin, nil))
		}
		lane.checkWaitingPacketsCount(budget, held, packets, func(packets [][]byte) bool {
			for _, packet := range packets {
				if lane.offer(packet) != 1 {
					return false
				}
			}
			return true
		})
	})
}

// Nothing waits for what waiting packets count: when they hold a budget past
// its total by their count alone, each finds its place and is written, and
// large work that fits beside what the budget admits is admitted.
func TestWaitingPacketsPastTheBudgetHoldNothingBack(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		lane := newWaitingPackTestLane(t, budget, 2)
		sent := lane.fill()
		large := budget.Available() - kib(16)
		if !budget.TryReserve(large) {
			t.Fatal("premise: the large work finds no room")
		}
		for index := range waitingPackTestCount {
			packet := lane.packet(uint32(1+60*index), tcpFlagAck, bytes.Repeat([]byte{byte(index)}, 60))
			if !lane.pump(packet) {
				t.Fatalf("the lane refused packet %d", index)
			}
			sent = append(sent, packet)
		}
		if held := budget.HeldByteCount(); held <= mib(4) {
			t.Fatalf("premise: the budget holds %d bytes, which is not past its total", held)
		}
		if budget.TryReserve(kib(8)) {
			budget.Release(kib(8))
		} else {
			t.Error("large work was refused for what the waiting packets count")
		}
		budget.Release(large)
		lane.unpark()
		lane.acknowledgeConnections(lane.packetsByConnection(sent)...)
	})
}

// A group passes a root cut without the share of a ready offer, as its sequence
// did not know of the cut yet. It takes the share then, with the bytes it holds
// until it is written: the same whether the sequence has a queue or not. Without
// one the group has no place that counts them.
func TestPacketGroupWithoutAQueueCountsWhatItHoldsPastARootCut(t *testing.T) {
	const packetCount, payloadByteCount = 8, 1240
	counted := map[int]ByteCount{}
	for _, queueCount := range []int{32, 0} {
		synctest.Test(t, func(t *testing.T) {
			var write atomic.Pointer[chan struct{}]
			self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(packetCount), func(phone bool, settings *ClientSettings) {
				if phone {
					settings.SendBufferSettings.SequenceBufferSize = queueCount
					settings.SendBufferSettings.beforeGroupRetainForTest = func() {
						if hold := write.Load(); hold != nil {
							<-*hold
						}
					}
				}
			})
			self.cutUnseen()
			hold := make(chan struct{})
			write.Store(&hold)
			if !self.offerGroup(0, 0, payloadByteCount, packetCount, 0) {
				t.Fatal("premise: the sequence saw the cut before its first group")
			}
			synctest.Wait()
			self.root.admissionLock.Lock()
			passed := self.root.nextMessages.passedByteCount
			counted[queueCount] = self.root.nextMessages.countedByteCount
			self.root.admissionLock.Unlock()
			if passed == 0 {
				t.Error("premise: the group did not pass the cut")
			}
			write.Store(nil)
			close(hold)
			self.carry()
			self.requireNoShare()
		})
	}
	if counted[32] < packetCount*payloadByteCount || counted[0] != counted[32] {
		t.Errorf("the group counts %d without a queue and %d with one", counted[0], counted[32])
	}
}
