// The exit that an established quic connection is moved to can refuse it, and the
// packet that it refused is lost. The app sends its next one only after its own wait,
// which doubles each time. So the app's latest packet is kept while the connection
// waits for its new exit's first answer, and goes to the next exit with it
// (movedFlowRefused).
package connect

import (
	"sync/atomic"
	"unsafe"
)

// How much the kept packets of all connections may hold together. Past it a
// connection keeps none, and its next exit waits for the app's next packet.
const movedPacketsMaxByteCount = ByteCount(64 * 1024)

// movedPacket is one kept packet, and its bytes in the flows' ledger.
type movedPacket struct {
	parent    *RemoteUserNatMultiClient
	packet    []byte
	pin       flowPin
	byteCount ByteCount
}

// movedPacketSlot holds the kept packet of a connection, until the connection ends.
type movedPacketSlot struct {
	kept atomic.Pointer[movedPacket]
}

// in the slot of a connection that has ended
var movedPacketEnded = &movedPacket{}

// put keeps next, nil for none, instead of the packet before it, which it gives back.
func (self *movedPacketSlot) put(next *movedPacket) {
	for {
		previous := self.kept.Load()
		if previous == movedPacketEnded {
			next.release()
			return
		}
		if self.kept.CompareAndSwap(previous, next) {
			previous.release()
			return
		}
	}
}

// take hands the kept packet to the caller, nil for none.
func (self *movedPacketSlot) take() *movedPacket {
	for {
		kept := self.kept.Load()
		if kept == nil || kept == movedPacketEnded {
			return nil
		}
		if self.kept.CompareAndSwap(kept, nil) {
			return kept
		}
	}
}

// end gives the kept packet back, and every later one.
func (self *movedPacketSlot) end() {
	if kept := self.kept.Swap(movedPacketEnded); kept != movedPacketEnded {
		kept.release()
	}
}

// newMovedPacket copies packet and counts the copy, nil when the limit is reached.
func (self *RemoteUserNatMultiClient) newMovedPacket(packet []byte, pin flowPin) *movedPacket {
	byteCount := addReceiveQueueByteCount(
		retainedMessageCapacity(ByteCount(len(packet))),
		(ByteCount(unsafe.Sizeof(movedPacket{}))+63)/64*64,
	)
	if int64(movedPacketsMaxByteCount) < self.movedPacketsByteCount.Add(int64(byteCount)) {
		self.movedPacketsByteCount.Add(-int64(byteCount))
		return nil
	}
	self.flowMemoryBudget().countGivingWay(byteCount)
	return &movedPacket{parent: self, packet: MessagePoolCopy(packet), pin: pin, byteCount: byteCount}
}

func (self *movedPacket) release() {
	if self == nil {
		return
	}
	MessagePoolReturn(self.packet)
	self.parent.flowMemoryBudget().Uncount(self.byteCount)
	self.parent.movedPacketsByteCount.Add(-int64(self.byteCount))
}

// keepMovedPacket keeps the group's last packet while client, which the connection
// was moved to, has not answered it. A pinned connection ends at its first refusal,
// and keeps none.
func (self *RemoteUserNatMultiClient) keepMovedPacket(update *multiClientChannelUpdate, client *multiClientChannel, group *parsedPacketGroup) {
	if update.pinned || !quicFlow(update.ipPath) {
		return
	}
	// what it held before is given back first, for the limit
	update.movedPacket.put(nil)
	latest := &group.packets[len(group.packets)-1]
	kept := self.newMovedPacket(latest.packet, group.pin())
	if kept == nil {
		return
	}
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	if !update.movedToWithLock(client) {
		// answered, or moved on, since the group was offered
		kept.release()
		return
	}
	update.movedPacket.put(kept)
}

// sendMovedPacket sends the connection's kept packet to client, which it has gone to
// from the exit that refused it, and keeps the packet for the exit after that. It is
// no packet of the app: a measurement, which records nothing about the exit.
//
// client can get the packet twice: when the refusal comes while the app's send of the
// packet to the refusing exit still waits, that send is offered to client as well. The
// app's quic drops the second copy by its number.
//
// Must be called with no lock held.
func (self *RemoteUserNatMultiClient) sendMovedPacket(update *multiClientChannelUpdate, client *multiClientChannel, kept *movedPacket) {
	if kept == nil {
		return
	}
	packet := MessagePoolCopy(kept.packet)
	pin := kept.pin
	sent := false
	defer func() {
		if !sent {
			MessagePoolReturn(packet)
		}
	}()
	if !func() bool {
		update.stateLock.Lock()
		defer update.stateLock.Unlock()
		return update.movedToWithLock(client) && update.movedPacket.kept.CompareAndSwap(nil, kept)
	}() {
		// the exit has answered, or got a newer packet from the app
		kept.release()
		return
	}
	selection := update.client.loadSelection()
	if selection == nil || selection.client != client {
		return
	}
	ipPath, payload, err := ParseIpPathWithPayload(packet)
	if err != nil {
		return
	}
	group := &parsedPacketGroup{
		ipPath:              ipPath,
		pinAppId:            pin.appId,
		pinSite:             pin.site,
		byteCount:           ByteCount(len(packet)),
		packets:             []parsedPacket{{packet: packet, ipPath: ipPath, payload: payload, pin: pin}},
		completionSelection: selection,
	}
	group.setMeasurement(true)
	success, err := client.SendGroupDetailed(group, 0)
	sent = success && err == nil
}
