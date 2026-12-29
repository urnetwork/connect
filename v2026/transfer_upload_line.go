// An upload's messages at a lane whose places are taken. A lane has few places for
// messages that wait for its loop (sendPackAdmission) on a device with little memory.
// An app sends at once all that an acknowledgement allows it, often more messages than
// that, while the lane and the memory have room for every byte. What found no place was
// refused, and the app's tcp took it for lost.
//
// So what lies inside the window the app was told (multiClientChannelUpdate.
// limitUpload) waits in line for a place, as a sender does that may wait, and in the
// same order. Its sender goes on. The device keeps no byte this way that it did not
// tell an app it may send:
//
//   - A connection has no more in line than its window.
//   - All of them together take no more than the packets that fit in the memory and in
//     what the device lets out at once, less a few for others, would take, each in a
//     message of its own. A message counts what it holds beside its packets too
//     (uploadMessageByteCount), so many small ones are bounded as well. An app is
//     promised no more than both have room for (uploadWindow.allowed), so what it was
//     told finds room here, on however many lanes. A lane's window is no bound for the
//     line, which is for all lanes, and what waits there comes beside a full window.
//     Without such limits the promises are the bound, for each connection its own. So a
//     client whose apps may open many connections needs a memory limit (SendBufferSettings.
//     ResendQueueBudget).
//   - Each needs its room in the memory at that moment. Without it, also after a
//     limit was lowered, the places are all there is, as for every other packet.
//     What waits already keeps its place in the line.
//
// A lane's window may be smaller than what an app was told already: a new lane has a
// small one until its receiver has answered, and a receiver may announce less. The
// window doesn't refuse what was told (takesPromised). It holds it in the places and
// in the line until there is room.
//
// The line fills each place as it comes free. So it waits for places of its own, as
// many as the lane has for an app's other packets, such as a call's
// (sendPackAdmission). What waited takes only those. Other data of a connection that
// uploads takes them first. Data that finds none and can't wait in line either is a
// packet like any other: it takes one of the other places when one is free, and only
// then is it refused. That is data past the window that the app was told, of a
// connection whose window the device can't lower, or data that comes while the line is
// full. Three kinds would fill those places when many uploads go on at once, and a call
// or a short request beside them would find none (otherPlaces):
//
//   - An upload's data that only finds the line full takes none of them. The line has
//     its connection's part, and its app sends it again.
//   - The first data of a connection that finds the line full takes one until half of
//     them are taken. So does an upload's whose window the device can't lower, except a
//     probe of a closed window: that is one packet now and then, and its app would wait
//     longer for the next.
//
// While an earlier packet of its connection waits in line, data stays refused, because
// it would leave before that one. A sender that waits instead of being refused waits for
// whichever place comes free first, of those that its data may take.
//
// A connection counts as an upload only once it has sent something. Until then its data
// takes the places for other packets, as a short request does, which would wait behind
// the whole line otherwise. Many uploads that start at once would fill those places, and
// a call would find none. So such data takes them only until half of them are taken, and
// the places of uploads after that. A connection whose start the device didn't see never
// counts as an upload, and keeps to the places for other packets.
//
// The messages count in the memory budget as every waiting one does (countQueued). A
// close or a new connect stays behind what waits of its connection; an
// acknowledgement without data may pass it, as it may everywhere.
package connect

import (
	"math"
	"sync/atomic"
	"time"
	"unsafe"
)

// What a waiting message holds beside its packets: its Pack, and what the device knows
// of its packets and their connection.
var uploadMessageByteCount = int64(HeapObjectByteCount(int(unsafe.Sizeof(SendPack{}))) +
	HeapObjectByteCount(int(unsafe.Sizeof(parsedPacketGroup{}))) +
	HeapObjectByteCount(int(unsafe.Sizeof(IpPath{}))))

// What waits in line at all lanes of all exits. The zero value is ready. Safe for
// concurrent use.
type uploadLineBound struct {
	count       atomic.Int32
	packetCount atomic.Int64
	byteCount   atomic.Int64
}

func (self *uploadLineBound) take(packetCount int64, byteCount int64, maxByteCount int64) bool {
	self.packetCount.Add(packetCount)
	if maxByteCount < self.byteCount.Add(byteCount)+int64(self.count.Add(1))*uploadMessageByteCount {
		self.release(packetCount, byteCount)
		return false
	}
	return true
}

func (self *uploadLineBound) release(packetCount int64, byteCount int64) {
	self.packetCount.Add(-packetCount)
	self.byteCount.Add(-byteCount)
	self.count.Add(-1)
}

// The app's bytes in the group and the window it was told, in bytes after what the
// exit has acknowledged. Zero bytes when some of them are past the window, or when
// the device did not limit the connection.
func (self *multiClientChannelUpdate) insideUploadWindow(group *parsedPacketGroup) (byteCount int64, windowByteCount int64) {
	if group.ipPath.Protocol != IpProtocolTcp || group.ipPath.Syn {
		return 0, 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	recovery := &self.sequenceRecovery
	if client := self.client.Load(); client == nil || client != group.completionClient || client != recovery.client ||
		!recovery.seen || !recovery.peerSeen || !recovery.windowScaleEnabled {
		return 0, 0
	}
	edge := recovery.ack + uploadStartWindowByteCount
	if upload := self.upload; upload != nil && upload.room != nil {
		edge = upload.edge
	}
	for index := range group.packets {
		path := group.packets[index].ipPath
		if 0 < int32(path.SequenceNumber+uint32(path.TcpPayloadByteCount)-edge) {
			return 0, 0
		}
		byteCount += int64(path.TcpPayloadByteCount)
	}
	return byteCount, int64(int32(edge - recovery.ack))
}

// What the memory for unconfirmed messages has free beside all that waits for the loop
// on this lane, some of it in line, or in line on any, and messageCount more messages
// with byteCount, in packets of packetByteCount on average: below zero without room for
// them. What waits has its room yet to take, so nothing else may count on that.
func (self *uploadLaneRoom) freeByteCount(bound *uploadLineBound, packetByteCount int64, byteCount int64, messageCount int64) int64 {
	waiting := max(self.waitingByteCount.Load(), bound.byteCount.Load()) + byteCount
	messages := max(self.waitingUploadCount.Load(), int64(bound.count.Load())) + messageCount
	// the line counts a message's packets before their bytes, so the average may be zero
	packetByteCount = max(1, packetByteCount)
	packets := (waiting + packetByteCount - 1) / packetByteCount
	return int64(self.budget.Available()) - waiting - packets*uploadPacketRetainedByteCount - messages*uploadMessageByteCount
}

// The most that may be in line when packetCount packets with byteCount come, with what
// the messages hold beside their packets: none without the memory for all of it now.
// Packets have the average size of all that is in line then, so a short last one finds
// the room that the others left.
func (self *uploadLaneRoom) lineByteCount(parent *RemoteUserNatMultiClient, packetCount int64, byteCount int64) int64 {
	bound := &parent.uploadLineBound
	packetByteCount := (bound.byteCount.Load() + byteCount) / max(1, bound.packetCount.Load()+packetCount)
	alone := int64(math.MaxInt64)
	if total := parent.settings.EgressMaxOutstandingByteCount; 0 < total {
		if total < MessagePoolDeviceTunEgressOutstandingByteCount() {
			return 0
		}
		alone = uploadPartPacketCount(total, packetPoolSize, 1)
	}
	if self.budget != nil {
		if self.freeByteCount(bound, packetByteCount, byteCount, 1) < 0 {
			return 0
		}
		alone = min(alone, uploadPartPacketCount(self.budget.TotalByteCount(), packetByteCount+uploadPacketRetainedByteCount, 1))
	}
	messageByteCount := packetByteCount + uploadPacketLaneByteCount + uploadMessageByteCount
	return min(math.MaxInt64/messageByteCount, alone) * messageByteCount
}

// What a Pack takes in line when the app was told that it may send it: its app's
// bytes, its message's, and the most that may be in line with it (lineByteCount). nil
// for every other Pack.
func (self *SendPack) uploadPromise(admission *sendPackAdmission, group *parsedPacketGroup) (bound *uploadLineBound, appByteCount int64, byteCount int64, maxByteCount int64) {
	update, lane := group.collapseAdmission.update, admission.uploadRoom
	if self.NoBudget || lane == nil || update == nil {
		return
	}
	parent := update.sequenceParentSnapshot()
	if parent == nil {
		return
	}
	appByteCount, windowByteCount := update.insideUploadWindow(group)
	if appByteCount == 0 || windowByteCount < admission.packByteCount(self.schedulingKey)+appByteCount {
		return
	}
	byteCount = int64(self.serializedMessageByteCount())
	return &parent.uploadLineBound, appByteCount, byteCount, lane.lineByteCount(parent, int64(len(group.packets)), byteCount)
}

// Whether the Pack has data that may be an upload's.
func (self *SendPack) hasUploadData(admission *sendPackAdmission) bool {
	group, ok := self.ackTarget.(*parsedPacketGroup)
	return ok && !self.NoBudget && admission.uploadRoom != nil && group.hasTcpData()
}

// Whether such a Pack takes one of the places that uploads have of their own: its
// connection uploads, or it may come to and half of the other places are taken, or an
// earlier one of its connection waits in line, which it must not pass.
func (self *SendPack) takesUploadPlace(admission *sendPackAdmission) bool {
	update := self.ackTarget.(*parsedPacketGroup).collapseAdmission.update
	if update != nil && (update.uploads(time.Now()) || admission.halfTaken() && update.mayUpload()) {
		return true
	}
	return admission.packWaits(self.schedulingKey)
}

// Whether a full window takes the Pack all the same, because the app was told that
// it may send it. It then waits in a place or in line.
func (self *SendSequence) takesPromised(sendPack *SendPack) bool {
	group, ok := sendPack.ackTarget.(*parsedPacketGroup)
	if !ok || self.packAdmission == nil {
		return false
	}
	bound, _, byteCount, maxByteCount := sendPack.uploadPromise(self.packAdmission, group)
	return bound != nil && bound.byteCount.Load()+byteCount+int64(bound.count.Load()+1)*uploadMessageByteCount <= maxByteCount
}

// Lets a Pack that found no place wait in line for one when it is an upload's and has
// its room. Pack then hands it to the line (waitInUploadLine).
func (self *SendPack) enterUploadLine(admission *sendPackAdmission, admissionKey sendSchedulingKey, group *parsedPacketGroup) bool {
	bound, appByteCount, byteCount, maxByteCount := self.uploadPromise(admission, group)
	packetCount := int32(len(group.packets))
	if bound == nil || !bound.take(int64(packetCount), byteCount, maxByteCount) {
		return false
	}
	if !admission.enterBeyond() {
		bound.release(int64(packetCount), byteCount)
		return false
	}
	// for the slot it gets later: the line has those of uploads
	admissionKey.upload = true
	self.admission, self.admissionKey = admission, admissionKey
	self.uploadLineBound, self.uploadLineByteCount, self.uploadLineMessageByteCount, self.uploadLinePacketCount = bound, int32(appByteCount), int32(byteCount), packetCount
	return true
}

// How many of the places that are not for uploads may be taken for such a Pack to take
// one too when it can't wait in line now: none of them for an upload's that the line had
// no room for, half for a new connection's, which may come to upload, and for an
// upload's that can never wait there, and all for the rest. One byte alone is how a tcp
// asks whether a closed window has opened.
func (self *SendPack) otherPlaces(admission *sendPackAdmission) int {
	group := self.ackTarget.(*parsedPacketGroup)
	update, half := group.collapseAdmission.update, admission.capacity-admission.capacity/2
	uploads := update != nil && update.uploads(time.Now())
	if bound, _, _, _ := self.uploadPromise(admission, group); bound != nil {
		if uploads {
			return 0
		}
		return half
	}
	if !uploads || len(group.packets) == 1 && group.ipPath.TcpPayloadByteCount == 1 {
		return admission.capacity
	}
	return half
}

// Ends the Pack's part in the bound: it has a place now, or never gets one.
func (self *SendPack) leaveUploadLine() {
	self.uploadLineBound.release(int64(self.uploadLinePacketCount), int64(self.uploadLineMessageByteCount))
	self.uploadLineBound, self.uploadLineByteCount, self.uploadLineMessageByteCount, self.uploadLinePacketCount = nil, 0, 0, 0
}

// Has an admitted Pack wait for its place in line, and a close or a connect behind
// what waits there of its connection. The caller holds packMutex, so Close sees
// every Pack.
func (self *SendSequence) waitInUploadLine(sendPack *SendPack) (waits bool, closed bool) {
	switch {
	case self.packAdmission == nil:
		return false, false
	case sendPack.uploadLineBound != nil:
		return self.packAdmission.waitPack(sendPack, false)
	case sendPack.tcpOrderBarrier:
		return self.packAdmission.waitPack(sendPack, true)
	default:
		return false, false
	}
}

// Hands the loop a Pack from the line that has its place now, or that needs none.
// Called with the admission's mutex, which close takes before the channel closes.
func (self *SendSequence) handOffFromUploadLine(sendPack *SendPack) {
	if self.handOffTunnelPack(sendPack) {
		return
	}
	select {
	case self.packs <- sendPack:
	default:
		self.waitBesideChannel(sendPack)
	}
}
