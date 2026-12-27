package connect

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

// # Uploads that keep going
//
// An exit takes as much of an upload as its own memory has room for, and says so
// in the window of its acknowledgements. The device keeps every packet until the
// exit has confirmed it, and has less room: its lane's window, the memory all lanes
// share, and the packets it lets the apps have out at once. An app that sends all the
// exit allows fills the room within its first second. What is refused then the app's
// tcp sends again, one packet per round trip, and the upload stands almost still.
//
// So an app is told the smaller of the two rooms. The limit is written into the
// receive window of the packets the exit sends anyway, as limitDownloadStart does
// for the other direction.
//
// The active uploads divide a room evenly, less uploadReservePacketCount for
// requests and for what has no window. That is an upload's part, the most it has on
// the way. Beyond what it has sent it is promised no more than its part of what is
// free in the room now beside all that waits for the lane, because the exit confirms
// a packet some milliseconds after it acknowledged it to the app: the faster the line
// and the shorter the round trip, the more of the room such packets take. Where nothing
// is free it is promised nothing more, beside the few packets that every upload may send,
// until the exit has confirmed some: what it sent then would be refused.
//
// What was said once holds: the edge an app is promised never moves back. So the first
// window, in the answer to the SYN, is a small one already. And the edge stays close
// to what the app has sent: a quarter of its part ahead, which is enough for it to
// answer each acknowledgement. A connection that pauses keeps no more than that, so
// uploads that go on together aren't promised the same room as often as there are of
// them. A smaller part comes into force as the acknowledgements reach the old edge.
//
// While all uploads of the last while but one still send and none is new, each may use
// all of its part at any time. The parts of those that send are together no more than the
// room, and only what the one that has stopped may still use comes on top. An app that
// sends one piece after the other, each after the answer to the last, on one connection
// or on a few, would otherwise wait for another round trip in the middle of each, also
// long after another app has sent something.
//
// What waits for a lane takes a place, or memory for each message beside its packets. An
// app that sends a packet or two at each acknowledgement would hold much more of it than
// one that sends many at once. So an upload's room is also no more than what its lane has
// unconfirmed, what waits there, and as many more messages of its size as have a place or
// fit in the lane's window with all that they hold. This matters where the line is slow.
//
// An app hears of a delivery later than the lane does. With no more than the lane's
// window on the way it would leave a fast lane waiting for data. So where a lane has
// many places for messages that wait, those beyond uploadReservePacketCount are room
// too: as much as the upload's messages hold on average, and at most the window
// again (laneByteCount). A device with little memory has no such places.
//
// A connection counts as an upload for one to two seconds after it had more on the
// way than every connection may have. One that sends small requests or nothing
// takes no part from the others.

const (
	// What a connection may send before anything is known of it. It is more than
	// twice what a tcp begins with, so an upload alone grows as fast as its tcp lets
	// it, and uploads that start together don't fill the lane before their parts
	// come into force.
	uploadStartWindowByteCount = 32 * 1024
	// A connection that has sent less has no uploadWindow. It has no more on the
	// way than a tcp begins with, so all it can lose is that it sends a packet
	// twice when the exit says several windows for one number.
	uploadStateByteCount = 16 * 1024
	// The most a window with the largest scale can say.
	uploadMaxWindowByteCount = 1 << 30
	// What a connection may have on the way however many share the room, never
	// less than uploadStateByteCount, and what the uploads leave of the room.
	uploadMinPacketCount     = 16
	uploadReservePacketCount = 32
	// How long an upload counts at least, and for how many times as long the others mind
	// that one which has stopped may still use what it was promised, in so many steps.
	uploadActiveTime       = time.Second
	uploadLeavePeriodCount = 64
	uploadLeaveStepCount   = 8
	// The packets per message are an average over this many messages.
	uploadMessageCount = 8
	// What a lane counts for a packet beside its own bytes, and what the memory
	// for unconfirmed messages does.
	uploadPacketLaneByteCount     = 80
	uploadPacketRetainedByteCount = 1024
)

// How many uploads use one room. An upload counts itself once in each period in
// which it sends, so that this needs no list of them. The zero value is ready.
// Safe for concurrent use.
type uploadCount struct {
	mutex sync.Mutex
	// when the first period began, by the monotonic clock: setting the wall clock moves none
	start  monotonicTime
	period int64
	// in this period, and in the one before
	current  int
	previous int
	// how many sent last in each of the latest steps (uploadStep)
	latest [uploadLeaveStepCount]int32
	// the last period in which one sent that had not in the latest steps
	joined int64
}

func uploadStep(period int64) int64 {
	return period / (uploadLeavePeriodCount / uploadLeaveStepCount)
}

func (self *uploadCount) advanceWithLock(now time.Time) {
	if self.start.IsZero() {
		self.start = monotonicTimeOf(now)
	}
	period := int64(now.Sub(self.start.time())/uploadActiveTime) + 1
	for step := max(uploadStep(self.period), uploadStep(period)-uploadLeaveStepCount) + 1; step <= uploadStep(period); step++ {
		self.latest[step%uploadLeaveStepCount] = 0
	}
	switch {
	case period <= self.period:
	case period == self.period+1:
		self.period, self.previous, self.current = period, self.current, 0
	default:
		self.period, self.previous, self.current = period, 0, 0
	}
}

// Counts an upload that sends now. counted is the period it was counted in last,
// and becomes this one.
func (self *uploadCount) add(counted *int64, now time.Time) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.advanceWithLock(now)
	if *counted != self.period {
		self.current++
		last, step := uploadStep(*counted), uploadStep(self.period)
		if *counted != 0 && step-uploadLeaveStepCount < last {
			self.latest[last%uploadLeaveStepCount]--
		} else {
			self.joined = self.period
		}
		self.latest[step%uploadLeaveStepCount]++
		*counted = self.period
	}
}

// The uploads that sent within the last one to two periods, at least one.
func (self *uploadCount) active(now time.Time) int {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.advanceWithLock(now)
	return max(1, self.current, self.previous)
}

// Whether an upload that was counted in this period last still counts.
func (self *uploadCount) counts(counted int64, now time.Time) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.countsWithLock(counted, now)
}

func (self *uploadCount) countsWithLock(counted int64, now time.Time) bool {
	self.advanceWithLock(now)
	return counted != 0 && self.period <= counted+1
}

// The same, and all that sent in the last while but one still do, and did before this
// period and the one before. One alone needs no such wait.
func (self *uploadCount) complete(counted int64, now time.Time) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if !self.countsWithLock(counted, now) {
		return false
	}
	count := 0
	for _, latest := range self.latest {
		count += int(latest)
	}
	return count <= max(self.current, self.previous)+1 && (count == 1 || self.joined+1 < self.period)
}

// The room of one lane that its uploads share. A flow keeps a pointer to it, not
// to the lane, which it may outlive.
type uploadLaneRoom struct {
	// what the lane may hold unconfirmed and what it holds, as its loop read it
	// last, and what waits for that loop, in a place or in line
	windowByteCount  atomic.Int64
	usedByteCount    atomic.Int64
	waitingByteCount atomic.Int64
	// of what waits, the messages of uploads
	waitingUploadCount atomic.Int64
	// the window it is set up with, which it may fall below and rise above
	fullWindowByteCount int64
	// how many messages may wait for the loop
	placeCount int64
	// the memory for unconfirmed messages that the lane shares with the others
	budget  *TransferMemoryBudget
	uploads uploadCount
}

func newUploadLaneRoom(windowByteCount ByteCount, budget *TransferMemoryBudget) *uploadLaneRoom {
	room := &uploadLaneRoom{budget: budget, fullWindowByteCount: windowByteCount}
	room.windowByteCount.Store(windowByteCount)
	return room
}

// What a connection that uploads was told, and where it sends. Guarded by its
// generation's stateLock.
type uploadWindow struct {
	// the sequence number the app was told that it may send up to, the one it is
	// promised, which a window can't always tell exactly, the newest one acknowledged,
	// and the end of what it has sent
	edge     uint32
	promised uint32
	ack      uint32
	sent     uint32
	// the window the exit said last, and the one that left in its place
	said uint16
	left uint16
	// the largest packet, and what of it is the app's
	packetByteCount  uint16
	payloadByteCount uint16
	// how many packets a message holds, times uploadMessageCount
	messagePacketCount int32
	// the lane that took its last packet, and when each room counted it last
	room        *uploadLaneRoom
	laneCounted int64
	allCounted  int64
}

var uploadWindowMemoryByteCount = HeapObjectByteCount(int(unsafe.Sizeof(uploadWindow{})))

// Notes what a lane took of the connection. Called with stateLock.
func (self *multiClientChannelUpdate) noteUploadWithLock(room *uploadLaneRoom, sendPacketGroup *parsedPacketGroup, now time.Time) {
	recovery := &self.sequenceRecovery
	if room == nil || sendPacketGroup.ipPath.Protocol != IpProtocolTcp || !self.synGenerationSeen || !recovery.seen {
		return
	}
	var largest, last *parsedPacket
	for index := range sendPacketGroup.packets {
		sendPacket := &sendPacketGroup.packets[index]
		if 0 < len(sendPacket.payload) {
			if last = sendPacket; largest == nil || len(largest.payload) < len(sendPacket.payload) {
				largest = sendPacket
			}
		}
	}
	if largest == nil {
		return
	}
	sent := last.ipPath.SequenceNumber + uint32(len(last.payload))
	upload := self.upload
	if upload == nil || upload.room == nil {
		if sent-(self.synGenerationNumber+1) < uploadStateByteCount {
			return
		}
		if upload == nil {
			self.addFlowMemory(uploadWindowMemoryByteCount)
			upload = &uploadWindow{}
			self.upload = upload
		}
		edge := recovery.ack + uploadStartWindowByteCount
		*upload = uploadWindow{edge: edge, promised: edge, ack: recovery.ack, sent: recovery.ack,
			messagePacketCount: int32(len(sendPacketGroup.packets)) * uploadMessageCount}
	}
	if 0 < int32(sent-upload.sent) {
		upload.sent = sent
	}
	if int(upload.payloadByteCount) < len(largest.payload) {
		upload.packetByteCount = uint16(min(0xffff, len(largest.packet)))
		upload.payloadByteCount = uint16(min(0xffff, len(largest.payload)))
	}
	upload.messagePacketCount += int32(len(sendPacketGroup.packets)) - upload.messagePacketCount/uploadMessageCount
	if upload.room != room {
		upload.room, upload.laneCounted = room, 0
	}
	if int32(upload.sent-upload.ack) < uploadMinPacketCount*int32(upload.payloadByteCount) {
		return
	}
	room.uploads.add(&upload.laneCounted, now)
	if self.sequenceParent != nil {
		self.sequenceParent.uploads.add(&upload.allCounted, now)
	}
}

// Whether the connection counts as an upload now, on the lane that took its last
// packet.
func (self *multiClientChannelUpdate) uploads(now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	upload := self.upload
	return upload != nil && upload.room != nil && upload.room.uploads.counts(upload.laneCounted, now)
}

// Whether the connection can come to count as an upload: the device saw it start.
func (self *multiClientChannelUpdate) mayUpload() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.synGenerationSeen
}

// The most packets one of uploads connections may have on the way in a room of
// total bytes.
func uploadPartPacketCount(total int64, packetByteCount int64, uploads int) int64 {
	return max(uploadMinPacketCount, (total/packetByteCount-uploadReservePacketCount)/int64(uploads))
}

// The room of a lane: its window, and what its places hold where there are many.
func (self *uploadWindow) laneByteCount(lane *uploadLaneRoom, packetByteCount int64) int64 {
	total := lane.windowByteCount.Load()
	placeCount := max(0, lane.placeCount-uploadReservePacketCount)
	return total + min(total, placeCount*int64(self.messagePacketCount)/uploadMessageCount*packetByteCount)
}

// What the connection may have on the way after ack.
func (self *uploadWindow) allowed(parent *RemoteUserNatMultiClient, ack uint32, now time.Time) uint32 {
	most := int64(math.MaxInt64)
	// what it has on the way
	sent := int64(max(0, int32(self.sent-ack))) / int64(self.payloadByteCount)
	lane := self.room
	complete := lane.uploads.complete(self.laneCounted, now)
	if parent != nil {
		complete = parent.uploads.complete(self.allCounted, now)
	}
	// One room of total bytes with free of them unused, which the packets of
	// uploads connections take.
	fit := func(total int64, free int64, packetByteCount int64, uploads int) {
		part := uploadPartPacketCount(total, packetByteCount, uploads)
		free = max(0, (free/packetByteCount-uploadReservePacketCount)/int64(uploads))
		ahead := max(uploadMinPacketCount, part/4)
		if complete {
			ahead = part
		}
		most = min(most, part, sent+min(ahead, free))
	}
	packetByteCount := int64(self.packetByteCount) + uploadPacketLaneByteCount
	total := self.laneByteCount(lane, packetByteCount)
	fit(total, total-lane.usedByteCount.Load()-lane.waitingByteCount.Load(), packetByteCount, lane.uploads.active(now))
	if parent != nil {
		laneUploads, uploads := lane.uploads.active(now), parent.uploads.active(now)
		// how many more packets may wait in messages of their size, in the lane's places
		// and in its part of the line that all lanes share
		packets := int64(self.messagePacketCount) * packetByteCount / uploadMessageCount
		message := packets + uploadMessageByteCount
		free := lane.placeCount*message + total*int64(min(laneUploads, uploads))/int64(uploads) -
			lane.waitingByteCount.Load() - lane.waitingUploadCount.Load()*uploadMessageByteCount
		free = max(0, free) * packets / message
		fit(lane.usedByteCount.Load()+lane.waitingByteCount.Load()+free, free, packetByteCount, laneUploads)
		if total := parent.settings.EgressMaxOutstandingByteCount; 0 < total {
			fit(total, total-MessagePoolDeviceTunEgressOutstandingByteCount(), packetPoolSize, uploads)
		}
		if lane.budget != nil {
			retainedByteCount := int64(self.packetByteCount) + uploadPacketRetainedByteCount +
				uploadMessageByteCount*uploadMessageCount/int64(self.messagePacketCount)
			// the packets in line may be of any size
			bound, waitingByteCount := &parent.uploadLineBound, int64(self.packetByteCount)
			if count := bound.packetCount.Load(); 0 < count {
				waitingByteCount = bound.byteCount.Load() / count
			}
			fit(lane.budget.TotalByteCount(), lane.freeByteCount(bound, waitingByteCount, 0, 0), retainedByteCount, uploads)
		}
	}
	return uint32(min(uploadMaxWindowByteCount, max(uploadStateByteCount, max(uploadMinPacketCount, most)*int64(self.payloadByteCount))))
}

// Lowers the window of a packet from the exit that is about to reach the app.
// control keeps what the exit said.
func (self *multiClientChannelUpdate) limitUpload(client *multiClientChannel, control tcpControlObservation, packet []byte) {
	if !control.valid || !control.ack || control.rst {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	recovery := &self.sequenceRecovery
	if !recovery.peerSeen || !recovery.windowScaleEnabled || recovery.client != client {
		return
	}
	ack, said, scale := control.ackSequenceNumber, control.windowSize, recovery.peerWindowScale
	if control.syn {
		// its window has no scale
		if uploadStartWindowByteCount < said {
			setTcpWindow(packet, uploadStartWindowByteCount)
		}
		return
	}
	unit := int64(1) << scale
	upload := self.upload
	if upload == nil || upload.room == nil {
		// the same for every number, so the edge only moves on
		if window := uint16(min(0xffff, (uploadStartWindowByteCount+unit-1)/unit)); window < said {
			setTcpWindow(packet, window)
		}
		return
	}
	advanced := int32(ack - upload.ack)
	if 0 < advanced {
		upload.ack = ack
		if edge := ack + upload.allowed(self.sequenceParent, ack, time.Now()); 0 < int32(edge-upload.promised) {
			upload.promised = edge
		}
	}
	// Up to the next whole unit, each time from what is promised: from what the app was
	// told, the edge would move on with each acknowledgement. So a window may end a little
	// before the last one, less than two units. Every tcp must expect that (RFC 7323, 2.4),
	// and the lane takes all that the app was ever told (insideUploadWindow).
	window := uint16(min(0xffff, (max(0, int64(int32(upload.promised-ack)))+unit-1)/unit))
	switch {
	case advanced != 0:
	case said == upload.said:
		// the exit repeats itself, and the app's tcp takes that for a loss after three
		window = upload.left
	case window == upload.left && window < said && control.payloadByteCount == 0:
		// The exit said a new window for the same number, so a new one leaves. The one
		// after that is the first one again, so the edge doesn't move on.
		window++
	}
	if said <= window {
		window = said
	} else {
		setTcpWindow(packet, window)
	}
	if 0 <= advanced {
		upload.said, upload.left = said, window
	}
	if edge := ack + uint32(window)<<scale; 0 < int32(edge-upload.edge) {
		upload.edge = edge
	}
}

// How much of the apps' packets the device lets out at once
// (MultiClientSettings.EgressMaxOutstandingByteCount).
func (self *RemoteUserNatMultiClient) EgressMaxOutstandingByteCount() ByteCount {
	return self.settings.EgressMaxOutstandingByteCount
}
