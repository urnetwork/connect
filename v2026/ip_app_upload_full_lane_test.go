// An app's upload at a lane whose places are taken and that writes nothing: what
// the app was told it may send waits in line for the places and leaves in order,
// bounded and counted. The lane is a real send sequence, held before its first pass
// (tunnelFullLane).
package connect

import (
	"bytes"
	"net"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Tells the app that it may send up to edge. The server has acknowledged all before
// 1000. Without an edge it is a connection that has sent too little for a window of
// its own, and may send uploadStartWindowByteCount.
func (self *tunnelFullLane) allowUpload(edge uint32) {
	self.update.stateLock.Lock()
	defer self.update.stateLock.Unlock()
	self.update.sequenceRecovery = tcpCollapseRecovery{client: self.selected, ack: 1000, seen: true, peerSeen: true, windowScaleEnabled: true}
	if edge != 0 {
		self.update.upload = &uploadWindow{edge: edge, ack: 1000, sent: 3000, packetByteCount: 1040, payloadByteCount: 1000, room: &uploadLaneRoom{}}
	}
}

// Offers the app's packets of 1000 bytes each from one sequence number to another,
// and returns those the lane took before it refused one.
func (self *tunnelFullLane) upload(from uint32, to uint32) [][]byte {
	self.t.Helper()
	packets := [][]byte{}
	for sequence := from; sequence < to; sequence += 1000 {
		packet := groupRecoveryPacket(sequence, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000))
		if self.offer(packet) != 1 {
			break
		}
		packets = append(packets, packet)
	}
	return packets
}

// More packets than the line has room for.
const fullLine = 1000

// Gives the lane, which has nothing unconfirmed, the memory with which the line has room
// for about count packets of 1000 bytes, each its own message: what so many take beside
// the four in the places, and no less than so many and the 32 that stay for others.
func (self *tunnelFullLane) boundLine(count int64) {
	self.t.Helper()
	held := int64(1040 + uploadPacketRetainedByteCount)
	self.sequence().uploadRoom.budget = NewTransferMemoryBudget(max((count+4)*(held+uploadMessageByteCount), (count+uploadReservePacketCount)*held))
}

// Has the upload take the lane's two places for uploads, and count packets more wait in
// line, or as many as it has room for.
func (self *tunnelFullLane) uploadInLine(count int) [][]byte {
	self.t.Helper()
	packets := self.fillUploads()
	if count == fullLine {
		self.boundLine(64)
	}
	packets = append(packets, self.upload(5000, uint32(5000+1000*count))...)
	waiting := len(packets) - 2
	if waiting < count != (count == fullLine) {
		self.t.Fatalf("premise: %d packets of the upload wait in line, want %d, or fewer than %d when it is full", waiting, count, fullLine)
	}
	self.requireLine(int32(waiting))
	return packets
}

// Counts the connection as an upload, as one does that has much on the way.
func (self *tunnelFullLane) countUpload() {
	self.update.stateLock.Lock()
	defer self.update.stateLock.Unlock()
	upload := self.update.upload
	upload.sent = upload.ack + uploadMinPacketCount*uint32(upload.payloadByteCount)
	upload.room.uploads.add(&upload.laneCounted, time.Now())
}

// Takes the lane's two places for uploads as well, with the next packets of the app,
// so that what comes now waits in line.
func (self *tunnelFullLane) fillUploads() [][]byte {
	self.t.Helper()
	packets := self.upload(3000, 5000)
	if len(packets) != 2 {
		self.t.Fatalf("premise: the places of uploads took %d packets, want 2", len(packets))
	}
	self.requireLine(0)
	return packets
}

// Offers another app's datagrams, one by one, and returns those the lane took.
func (self *tunnelFullLane) call(count int) [][]byte {
	self.t.Helper()
	path := &IpPath{Version: 4, Protocol: IpProtocolUdp, SourcePort: 45000, DestinationPort: 443,
		SourceIp: net.IPv4(192, 0, 2, 91), DestinationIp: net.IPv4(198, 51, 100, 93)}
	update := newMultiClientChannelUpdate(self.parent.ctx, nil)
	update.client.Store(self.selected)
	self.t.Cleanup(update.Close)
	others := self.parent.sendClientPathForTest
	self.parent.sendClientPathForTest = func(ipPath *IpPath, pin flowPin, callback func(*multiClientChannelUpdate, *multiClientChannel)) {
		if ipPath.Protocol != IpProtocolUdp {
			others(ipPath, pin, callback)
			return
		}
		update.ipPath = ipPath
		callback(update, self.selected)
	}
	packets := [][]byte{}
	for index := range count {
		packet := ipOosUdpPacket(path, bytes.Repeat([]byte{byte(index)}, 200))
		if self.offer(packet) == 1 {
			packets = append(packets, packet)
		}
	}
	return packets
}

// Offers the first packet of count more connections of apps, and returns those the lane
// took. The device saw each start, and none has sent enough to count as an upload.
func (self *tunnelFullLane) start(count int) [][]byte {
	self.t.Helper()
	return self.startWith(count, 0, func(path *IpPath, update *multiClientChannelUpdate) []byte {
		return ipOosTcpPacketSequence(path, tcpFlagAck, 1000, bytes.Repeat([]byte{byte(path.SourcePort)}, 1000))
	})
}

// The same with the packet that first returns for each connection. What a sender that
// may wait still waits with is not taken.
func (self *tunnelFullLane) startWith(count int, timeout time.Duration, first func(path *IpPath, update *multiClientChannelUpdate) []byte) [][]byte {
	self.t.Helper()
	updates := map[int]*multiClientChannelUpdate{}
	others := self.parent.sendClientPathForTest
	self.parent.sendClientPathForTest = func(ipPath *IpPath, pin flowPin, callback func(*multiClientChannelUpdate, *multiClientChannel)) {
		update, ok := updates[ipPath.SourcePort]
		if !ok || ipPath.Protocol != IpProtocolTcp {
			others(ipPath, pin, callback)
			return
		}
		update.ipPath = ipPath
		callback(update, self.selected)
	}
	packets := [][]byte{}
	for index := range count {
		path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourcePort: 46000 + index, DestinationPort: 443,
			SourceIp: net.IPv4(192, 0, 2, 91), DestinationIp: net.IPv4(198, 51, 100, 94)}
		update := newMultiClientChannelUpdate(self.parent.ctx, nil)
		update.client.Store(self.selected)
		update.synGenerationSeen, update.synGenerationNumber = true, 999
		update.sequenceRecovery = tcpCollapseRecovery{client: self.selected, ack: 1000, seen: true, peerSeen: true, windowScaleEnabled: true}
		self.t.Cleanup(update.Close)
		updates[path.SourcePort] = update
		packet := first(path, update)
		taken := make(chan int, 1)
		go func() { taken <- self.offerTimeout(timeout, packet) }()
		synctest.Wait()
		if len(taken) == 1 && <-taken == 1 {
			packets = append(packets, packet)
		}
	}
	return packets
}

// Lets the lane go on, and requires that everything leaves: the upload's packets in
// their order, and another connection's in theirs, behind no more of the upload's than
// the lane has places, two of each kind.
func (self *tunnelFullLane) requireLeave(upload [][]byte, others [][]byte) {
	self.t.Helper()
	self.unpark()
	isOther := func(packet []byte) bool {
		return slices.ContainsFunc(others, func(other []byte) bool { return bytes.Equal(packet, other) })
	}
	written := self.takeWritten()
	if before := slices.IndexFunc(written, isOther); before < 0 || 4 < before {
		self.t.Errorf("%d packets of the upload left before the other connection's first, want at most the 4 in the places", before)
	}
	left := [2][][]byte{}
	for _, packet := range written {
		index := 0
		if isOther(packet) {
			index = 1
		}
		left[index] = append(left[index], packet)
	}
	if !slices.EqualFunc(left[0], upload, bytes.Equal) || !slices.EqualFunc(left[1], others, bytes.Equal) {
		self.t.Errorf("%d packets of the upload and %d others left, want %d and %d, each in their order", len(left[0]), len(left[1]), len(upload), len(others))
	}
	self.requireLine(0)
}

func (self *tunnelFullLane) requireLine(count int32) {
	self.t.Helper()
	bound := &self.parent.uploadLineBound
	if got, byteCount := bound.count.Load(), bound.byteCount.Load(); got != count || (count == 0) != (byteCount == 0) {
		self.t.Errorf("%d messages with %d bytes wait in line, want %d", got, byteCount, count)
	}
}

// An app sends at once what an acknowledgement allows it. The lane has two places,
// and room for all of it: nothing is refused, and all leaves in order. Before, all but
// the first two were refused, and the app's tcp took them for lost.
func TestAppsUploadInsideItsWindowLeavesAFullLane(t *testing.T) {
	for _, c := range []struct {
		name string
		edge uint32
		end  uint32
	}{
		{"a window of its own", 9000, 9000},
		{"the first window", 0, 21000},
	} {
		t.Run(c.name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				lane := newTunnelFullLane(t, nil)
				sent := lane.fill()
				lane.allowUpload(c.edge)
				count := int(c.end-3000) / 1000
				sent = append(sent, lane.upload(3000, c.end)...)
				if len(sent) != 2+count {
					t.Fatalf("the full lane took %d packets inside the app's window, want %d", len(sent)-2, count)
				}
				// two of them in the places that uploads have
				lane.requireLine(int32(count - 2))
				if admission := lane.sequence().packAdmission; admission.count != 4 || admission.uploadCount != 2 {
					t.Errorf("%d places are taken, %d of them of uploads, want 4 and 2", admission.count, admission.uploadCount)
				}
				if c.edge != 0 && len(lane.upload(c.edge, c.edge+1000)) != 0 {
					t.Error("the full lane took a packet past the app's window")
				}
				lane.unpark()
				lane.acknowledgeAll(sent...)
				lane.requireLine(0)
			})
		})
	}
}

// A lane's window falls to a fraction after the app was told what it may send. The
// full window takes what was told, in the places and then in line, and nothing past
// it. Without the memory for it the window refuses, as it does every other packet.
func TestAppsUploadIsTakenByAFullWindow(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		root := NewTransferMemoryBudget(mib(4))
		lane := newTunnelFullLane(t, NewTransferMemoryBudgetWithParent(mib(4), root))
		sent := lane.fill()
		lane.allowUpload(9000)
		lane.sequence().resendCapacityUnavailable.Store(true)
		sent = append(sent, lane.upload(3000, 7000)...)
		root.SetTotalByteCount(kib(8))
		if short := lane.upload(7000, 8000); len(short) != 0 {
			t.Error("the full window took a packet without the memory for it")
		}
		root.SetTotalByteCount(mib(4))
		sent = append(sent, lane.upload(7000, 12000)...)
		if len(sent) != 2+6 {
			t.Fatalf("the full window took %d packets, want the 6 inside the app's window", len(sent)-2)
		}
		lane.requireLine(4)
		if lane.pump(lane.packet(100, tcpFlagAck, []byte{1})) {
			t.Error("the full window took a question that has no window")
		}
		lane.unpark()
		lane.acknowledgeAll(sent...)
		lane.requireLine(0)
	})
}

// An app that sends again what still waits has no more in line than its window. The
// device drops what it still holds (TcpCollapsePrevention); without that a second copy
// waits only as far as the window has room beside the first.
func TestAppsUploadSentAgainStaysInsideItsWindow(t *testing.T) {
	for name, c := range map[string]struct {
		dropsHeld bool
		again     int
	}{
		"dropped as held": {true, 0},
		"taken again":     {false, 4},
	} {
		t.Run(name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				lane := newTunnelFullLane(t, nil)
				lane.parent.settings.TcpCollapsePrevention = c.dropsHeld
				sent := lane.fill()
				lane.allowUpload(9000)
				sent = append(sent, lane.upload(3000, 9000)...)
				again := lane.upload(3000, 9000)
				if len(sent) != 8 || len(again) != c.again {
					t.Errorf("the full lane took %d packets and %d again, want 6 and %d", len(sent)-2, len(again), c.again)
				}
				lane.unpark()
				lane.acknowledgeAll(append(sent, again...)...)
				lane.requireLine(0)
			})
		})
	}
}

// A connection whose window the device can't lower, and one that another exit
// carries, keep to the places.
func TestAppsUploadWithoutAWindowKeepsToThePlaces(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		sent := lane.fill()
		for name, change := range map[string]func(recovery *tcpCollapseRecovery){
			"without a window scale":            func(recovery *tcpCollapseRecovery) { recovery.windowScaleEnabled = false },
			"before the server's first answer":  func(recovery *tcpCollapseRecovery) { recovery.seen = false },
			"that another exit answered before": func(recovery *tcpCollapseRecovery) { recovery.client = nil },
		} {
			lane.allowUpload(9000)
			change(&lane.update.sequenceRecovery)
			if len(lane.upload(3000, 4000)) != 0 {
				t.Errorf("the full lane took a packet of a connection %s", name)
			}
		}
		lane.unpark()
		lane.acknowledgeAll(sent...)
	})
}

// What waits in line is bounded by what one upload alone may have on the way, each packet
// in its own message. It counts in the lane's ledger until it is written.
func TestAppsUploadsInLineAreBoundedAndCounted(t *testing.T) {
	for _, c := range []struct {
		name  string
		count int
	}{
		{"with little memory", 20},
		{"with more", 100},
	} {
		t.Run(c.name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				budget := NewTransferMemoryBudget(mib(4))
				lane := newTunnelFullLane(t, budget)
				sent := lane.fill()
				lane.allowUpload(1000 + 1000*200)
				lane.boundLine(int64(c.count))
				sent = append(sent, lane.fillUploads()...)
				filledByteCount := budget.CountedByteCount()
				sent = append(sent, lane.upload(5000, 5000+1000*195)...)
				// a message may hold a little less than the room counts for it
				if count := len(sent) - 4; count < c.count || c.count+c.count/10 < count {
					t.Errorf("%d messages wait in line, want %d", count, c.count)
				}
				if byteCount := lane.parent.uploadLineBound.byteCount.Load(); int64(c.count)*(1040+uploadPacketLaneByteCount) < byteCount {
					t.Errorf("%d bytes wait in line", byteCount)
				}
				if counted := budget.CountedByteCount() - filledByteCount; counted < ByteCount(len(sent)-4)*1040 {
					t.Errorf("%d waiting messages count %d bytes", len(sent)-4, counted)
				}
				lane.unpark()
				lane.acknowledgeAll(sent...)
				lane.requireLine(0)
				if counted, index := budget.CountedByteCount(), lane.indexByteCount(); counted != index {
					t.Errorf("the lane's ledger still counts %d bytes, want the %d of its indexes", counted, index)
				}
			})
		})
	}
}

// The last packet of an upload is short. It finds the room in line that the full ones
// before it left: without it, the app's tcp waits for its timeout.
func TestAppsUploadsShortLastPacketWaitsInLine(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		// the device lets out 52 packets, less the 32 that stay for others
		lane.parent.settings.EgressMaxOutstandingByteCount = 52 * packetPoolSize
		sent := lane.fill()
		lane.allowUpload(100000)
		sent = append(sent, lane.fillUploads()...)
		sent = append(sent, lane.upload(5000, 20000)...)
		if len(sent) != 4+15 {
			t.Fatalf("premise: %d full packets wait in line, want 15", len(sent)-4)
		}
		short := groupRecoveryPacket(20000, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 100))
		if lane.offer(short) != 1 {
			t.Error("the line has room for a full packet and refused a short one")
		} else {
			sent = append(sent, short)
			lane.requireLine(16)
		}
		lane.unpark()
		lane.acknowledgeAll(sent...)
		lane.requireLine(0)
		if packets := lane.parent.uploadLineBound.packetCount.Load(); packets != 0 {
			t.Errorf("%d packets still count in line", packets)
		}
	})
}

// When memory gets short, the places are all there is at once. What waits already
// keeps its place in the line and leaves, and with the memory back the line is open
// again.
func TestAppsUploadsKeepToThePlacesWhenMemoryIsShort(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		root := NewTransferMemoryBudget(mib(4))
		budget := NewTransferMemoryBudgetWithParent(mib(4), root)
		lane := newTunnelFullLane(t, budget)
		sent := lane.fill()
		lane.allowUpload(1000 + 1000*50)
		sent = append(sent, lane.fillUploads()...)
		sent = append(sent, lane.upload(5000, 10000)...)
		root.SetTotalByteCount(kib(8))
		if short := lane.upload(10000, 11000); len(sent) != 9 || len(short) != 0 {
			t.Fatalf("%d packets waited in line, want 5, and %d more after the memory's limit fell", len(sent)-4, len(short))
		}
		lane.requireLine(5)
		root.SetTotalByteCount(mib(4))
		sent = append(sent, lane.upload(10000, 12000)...)
		lane.requireLine(7)
		lane.unpark()
		lane.acknowledgeAll(sent...)
		lane.requireLine(0)
	})
}

// The exit has room for everything and acknowledges the app's data up to a sequence
// number. Returns the number up to which the app may send then, as its tcp reads it.
func (self *tunnelFullLane) hearUpload(ack uint32) uint32 {
	self.t.Helper()
	packet := groupRecoveryPacket(1, ack, 0xffff, tcpFlagAck, nil)
	path, err := ParseIpPath(packet)
	if err != nil {
		self.t.Fatal(err)
	}
	self.update.limitUpload(self.selected, tcpControlFromIpPath(path), packet)
	if path, err = ParseIpPath(packet); err != nil {
		self.t.Fatal(err)
	}
	return ack + uint32(path.TcpWindowSize)<<uploadTestScale
}

// The exit acknowledges an upload's packets to the app before the lane knows that they
// arrived. So they still hold the lane's memory, while many of the next ones wait for
// the lane. The app then sends at once all that it was told it may send, and nothing is
// refused. Before, it was told the room of those that waited a second time. The refused
// ones were lost to its tcp, which sent them again one by one, and the upload stood still.
func TestAppsUploadIsNotToldTheRoomOfWhatWaits(t *testing.T) {
	for _, c := range []struct {
		name string
		// of the 264 packets that the memory holds in messages of one, how many the
		// lane has written, how many wait for it, and how many more the app may send at least
		written, waiting, more int
	}{
		{"few wait", 20, 20, 192},
		{"as many wait as are written", 100, 100, 32},
		{"most wait", 60, 140, 32},
		{"what waits needs all the memory", 60, 200, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				held := ByteCount(1040 + uploadPacketRetainedByteCount + uploadMessageByteCount)
				budget := NewTransferMemoryBudgetWithParent(264*held, NewTransferMemoryBudget(mib(4)))
				lane := newTunnelFullLane(t, budget)
				waiting := lane.fill()
				room := lane.sequence().uploadRoom
				lane.allowUpload(1000 + uint32(1000*c.waiting))
				lane.update.sequenceRecovery.peerWindowScale = uploadTestScale
				upload := lane.update.upload
				upload.room, upload.messagePacketCount = room, uploadMessageCount
				room.uploads.add(&upload.laneCounted, time.Now())
				lane.parent.uploads.add(&upload.allCounted, time.Now())
				// the lane has so much under way that only the memory limits the app
				room.usedByteCount.Store(mib(64))
				if !budget.TryReserve(ByteCount(c.written) * held) {
					t.Fatal("premise: the memory has no room for what the lane has written")
				}
				waiting = append(waiting, lane.upload(3000, upload.edge)...)
				if len(waiting) != c.waiting {
					t.Fatalf("premise: %d packets wait for the lane, want %d", len(waiting), c.waiting)
				}
				// the exit has all that the lane has written, up to the first that waits
				upload.ack, upload.sent = 0, upload.edge
				told := int(lane.hearUpload(1000)-upload.sent) / 1000
				burst := lane.upload(upload.sent, upload.sent+uint32(1000*told))
				if told < c.more || len(burst) != told {
					t.Errorf("the app was told that it may send %d packets more, want at least %d, and the lane took %d", told, c.more, len(burst))
				}
				budget.Release(ByteCount(c.written) * held)
				lane.unpark()
				lane.acknowledgeAll(append(waiting, burst...)...)
				lane.requireLine(0)
			})
		})
	}
}

// An upload's packets come in one group and leave in several messages, as the lane has
// room. Only those that have not left wait: what has left holds its room in the memory,
// and counted a second time it would take the room that the app was promised. When the
// lane refuses the rest, or closes, nothing waits.
func TestAppsUploadWaitsOnlyWithWhatHasNotLeft(t *testing.T) {
	for _, c := range []struct {
		name            string
		windowByteCount ByteCount
		memoryByteCount ByteCount
		refuses         bool
		closes          bool
	}{
		{"all leave", 5000, mib(4), false, false},
		{"the memory has no room for the rest", mib(1), kib(40), true, false},
		{"the lane closes halfway", 5000, mib(4), false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				budget := NewTransferMemoryBudgetWithParent(c.memoryByteCount, NewTransferMemoryBudget(mib(4)))
				lane := newTunnelFullLaneWithSettings(t, budget, 0, func(settings *SendBufferSettings) { settings.ResendQueueMaxByteCount = c.windowByteCount })
				packets := [][]byte{}
				for index := range 32 {
					packets = append(packets, groupRecoveryPacket(uint32(1000+1000*index), 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000)))
				}
				if taken := lane.offer(packets...); taken != len(packets) {
					t.Fatalf("premise: the lane took %d packets of %d", taken, len(packets))
				}
				lane.requireParked()
				room, places := lane.sequence().uploadRoom, lane.sequence().packAdmission
				requireWaiting := func(count int) {
					t.Helper()
					if waiting := room.waitingByteCount.Load(); waiting != int64(1040*count) {
						t.Errorf("%d bytes wait for the lane, want the %d packets that have not left", waiting, count)
					}
				}
				requireWaiting(len(packets))
				lane.unpark()
				turns, left, halfway := 0, len(packets), c.refuses || c.closes
				for ; 0 < left && !(halfway && left < len(packets)); turns++ {
					synctest.Wait()
					if len(lane.route) == 0 {
						t.Fatalf("%d packets have not left", left)
					}
					var confirm []*protocol.Ack
					for len(lane.route) != 0 {
						wire := <-lane.route
						pack := decodeSendPackLifecycleWirePack(t, wire)
						left -= len(pack.Frames)
						confirm = append(confirm, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId})
						MessagePoolReturn(wire)
					}
					if c.refuses {
						requireWaiting(0)
					} else {
						requireWaiting(left)
					}
					for _, ack := range confirm {
						if !halfway && !lane.client.sendBuffer.Ack(lane.peer, ack, 0) {
							t.Fatal("the lane refused the peer's confirmation")
						}
					}
				}
				switch {
				case halfway && left == 0:
					t.Fatal("premise: the whole group left at once")
				case c.closes:
					if err := lane.closeClient(t.Context()); err != nil {
						t.Fatal(err)
					}
				case !halfway && turns < 3:
					t.Fatalf("premise: the group left at %d times, want 3 or more", turns)
				}
				requireWaiting(0)
				if places.count != 0 || room.waitingUploadCount.Load() != 0 {
					t.Errorf("%d places are still taken, and %d messages of uploads wait", places.count, room.waitingUploadCount.Load())
				}
			})
		})
	}
}

// A question of the tunnel at a lane with a line of an upload's messages leaves as
// early as without the line: behind the places at the latest.
func TestTunnelDnsQuestionPassesTheUploadsInLine(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		places := lane.fill()
		lane.allowUpload(2000 * fullLine)
		line := lane.uploadInLine(fullLine)
		question := lane.packet(7000, tcpFlagAck, bytes.Repeat([]byte{0x11}, 108))
		if !lane.pump(question) {
			t.Fatal("the uploads took the room of the tunnel's question")
		}
		lane.requireLeave(append(places, line...), [][]byte{question})
	})
}

// An upload fills each of its places as it comes free. Another app's datagrams have the
// lane's two places all the same, so a call goes on beside the upload, and no more than
// on a lane without one.
func TestAppsCallHasItsPlacesBesideAnUpload(t *testing.T) {
	for name, first := range map[string]bool{"the upload first": true, "the call first": false} {
		t.Run(name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				lane := newTunnelFullLane(t, nil)
				lane.allowUpload(9000)
				lane.countUpload()
				var upload, call [][]byte
				if first {
					upload = lane.upload(3000, 9000)
				}
				call = lane.call(3)
				if !first {
					upload = lane.upload(3000, 9000)
				}
				if len(upload) != 6 || len(call) != 2 {
					t.Errorf("the lane took %d packets of the upload, want 6, and %d datagrams, want 2", len(upload), len(call))
				}
				lane.requireLeave(upload, call)
				if admission := lane.sequence().packAdmission; admission.count != 0 || admission.uploadCount != 0 || len(admission.byKey) != 0 {
					t.Errorf("%d places are still taken, %d of them by the upload", admission.count, admission.uploadCount)
				}
			})
		})
	}
}

// Many uploads start at once, and none has sent enough yet to count as one. They leave
// another app's datagram a place, and none of their own packets is refused.
func TestAppsCallHasAPlaceWhenManyUploadsStart(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		uploads := lane.start(8)
		call := lane.call(1)
		if len(uploads) != 8 || len(call) != 1 {
			t.Errorf("the lane took %d first packets of uploads, want 8, and %d datagrams of the call, want 1", len(uploads), len(call))
		}
		lane.requireLeave(uploads, call)
	})
}

// A short request beside an upload whose messages wait in line passes them all: it takes
// a place that uploads don't have.
func TestAppsRequestPassesTheUploadInLine(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.allowUpload(1000 + 1000*100)
		lane.countUpload()
		upload := lane.upload(3000, 3000+1000*40)
		if len(upload) != 40 {
			t.Fatalf("premise: the lane took %d packets of the upload, want 40", len(upload))
		}
		request := lane.start(1)
		if len(request) != 1 {
			t.Fatal("the lane had no place for a request")
		}
		lane.requireLeave(upload, request)
	})
}

// Beside an upload whose messages wait in line, a packet of another connection is not
// refused while the lane has a place that uploads don't have, whatever it carries,
// whatever the device knows of its connection. The first data of a connection that finds
// the line full takes one while fewer than half of them are taken, and so does an
// upload's that can never wait there, except a probe of a closed window. An upload's that
// can wait there has no other place. A sender that may wait doesn't wait then.
func TestAppsPacketsHaveAPlaceBesideAnUpload(t *testing.T) {
	for _, c := range []struct {
		name     string
		sequence uint32
		flags    byte
		count    int
		// it may wait in line when that has room
		waits bool
		// its connection uploads, and it can't wait in line
		uploads bool
		// its connection uploads, and it has no place but the line's
		lineOnly bool
		change   func(update *multiClientChannelUpdate)
	}{
		{name: "opening with data", sequence: 999, flags: tcpFlagSyn, count: 1000},
		{name: "reset with data", sequence: 1000, flags: tcpFlagAck | tcpFlagRst, count: 1000},
		{name: "close with data", sequence: 1000, flags: tcpFlagAck | tcpFlagFin, count: 1000, waits: true},
		{name: "close", sequence: 1000, flags: tcpFlagAck | tcpFlagFin},
		{name: "acknowledgement", sequence: 1000, flags: tcpFlagAck},
		{name: "first data", sequence: 1000, flags: tcpFlagAck, count: 1000, waits: true},
		{name: "data again", sequence: 1000, flags: tcpFlagAck, count: 1000, waits: true, change: func(update *multiClientChannelUpdate) {
			update.sequenceRecovery.ack = 2000
		}},
		{name: "data of another upload", sequence: 1000, flags: tcpFlagAck, count: 1000, lineOnly: true, change: func(update *multiClientChannelUpdate) {
			update.upload = &uploadWindow{edge: 9000, ack: 1000, sent: 1000 + uploadMinPacketCount*1000, packetByteCount: 1040, payloadByteCount: 1000, room: &uploadLaneRoom{}}
			update.upload.room.uploads.add(&update.upload.laneCounted, time.Now())
		}},
		{name: "probe of an idle connection", sequence: 999, flags: tcpFlagAck, count: 1, waits: true},
		{name: "probe of a closed window", sequence: 1000, flags: tcpFlagAck, count: 1, change: func(update *multiClientChannelUpdate) {
			update.upload = &uploadWindow{edge: 1000, ack: 1000, sent: 1000 + uploadMinPacketCount*1000, packetByteCount: 1040, payloadByteCount: 1000, room: &uploadLaneRoom{}}
			update.upload.room.uploads.add(&update.upload.laneCounted, time.Now())
		}},
		{name: "data without a window scale", sequence: 1000, flags: tcpFlagAck, count: 1000, change: func(update *multiClientChannelUpdate) {
			update.sequenceRecovery.windowScaleEnabled = false
		}},
		{name: "upload without a window scale", sequence: 1000, flags: tcpFlagAck, count: 1000, uploads: true, change: func(update *multiClientChannelUpdate) {
			update.sequenceRecovery.windowScaleEnabled = false
			update.upload = &uploadWindow{edge: 9000, ack: 1000, sent: 1000 + uploadMinPacketCount*1000, packetByteCount: 1040, payloadByteCount: 1000, room: &uploadLaneRoom{}}
			update.upload.room.uploads.add(&update.upload.laneCounted, time.Now())
		}},
		{name: "probe of an upload without a window scale", sequence: 1000, flags: tcpFlagAck, count: 1, change: func(update *multiClientChannelUpdate) {
			update.sequenceRecovery.windowScaleEnabled = false
			update.upload = &uploadWindow{edge: 9000, ack: 1000, sent: 1000 + uploadMinPacketCount*1000, packetByteCount: 1040, payloadByteCount: 1000, room: &uploadLaneRoom{}}
			update.upload.room.uploads.add(&update.upload.laneCounted, time.Now())
		}},
		{name: "data that another exit answered before", sequence: 1000, flags: tcpFlagAck, count: 1000, change: func(update *multiClientChannelUpdate) {
			update.sequenceRecovery.client = nil
		}},
		{name: "data the server did not answer yet", sequence: 1000, flags: tcpFlagAck, count: 1000, change: func(update *multiClientChannelUpdate) {
			update.sequenceRecovery.seen, update.sequenceRecovery.peerSeen = false, false
		}},
	} {
		for name, waiting := range map[string]int{"": 38, " with a full line": fullLine} {
			if c.lineOnly && waiting == fullLine {
				continue
			}
			for sender, timeout := range map[string]time.Duration{"": 0, " of a sender that waits": -1} {
				t.Run(c.name+name+sender, func(t *testing.T) {
					assertMessagePoolOwnership(t)
					synctest.Test(t, func(t *testing.T) {
						lane := newTunnelFullLane(t, nil)
						lane.allowUpload(2000 * fullLine)
						lane.countUpload()
						upload := lane.uploadInLine(waiting)
						// one of the two other places is taken
						calls := 1
						if c.uploads || c.waits && waiting == fullLine {
							calls = 0
						}
						others := lane.call(calls)
						if len(others) != calls {
							t.Fatalf("premise: the lane took %d packets of a call, want %d", len(others), calls)
						}
						packet := lane.startWith(1, timeout, func(path *IpPath, update *multiClientChannelUpdate) []byte {
							if c.change != nil {
								c.change(update)
							}
							return ipOosTcpPacketSequence(path, c.flags, c.sequence, bytes.Repeat([]byte{0x11}, c.count))
						})
						if len(packet) != 1 {
							t.Fatal("the lane had no place for it")
						}
						lane.requireLeave(upload, append(others, packet...))
					})
				})
			}
		}
	}
}

// Many uploads that go on at once fill the line. What they send then leaves half of the
// other places to a call beside them.
func TestAppsCallHasAPlaceWhenTheLineIsFull(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.allowUpload(2000 * fullLine)
		lane.countUpload()
		upload := lane.uploadInLine(fullLine)
		others := lane.start(3)
		call := lane.call(1)
		if len(others) != 1 || len(call) != 1 {
			t.Errorf("the lane took %d packets of others that upload, want 1, and %d of a call, want 1", len(others), len(call))
		}
		lane.requireLeave(upload, append(call, others...))
	})
}

// When uploads fill the line, what they send beyond it leaves the other places to the
// first data of a new connection, such as a short request, and to a call.
func TestAppsRequestHasAPlaceWhenTheLineIsFull(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.allowUpload(2000 * fullLine)
		lane.countUpload()
		upload := lane.uploadInLine(fullLine)
		uploads := lane.startWith(3, 0, func(path *IpPath, update *multiClientChannelUpdate) []byte {
			update.upload = &uploadWindow{edge: 9000, ack: 1000, sent: 1000 + uploadMinPacketCount*1000, packetByteCount: 1040, payloadByteCount: 1000, room: &uploadLaneRoom{}}
			update.upload.room.uploads.add(&update.upload.laneCounted, time.Now())
			return ipOosTcpPacketSequence(path, tcpFlagAck, 1000, bytes.Repeat([]byte{byte(path.SourcePort)}, 1000))
		})
		request, call := lane.start(1), lane.call(1)
		if len(uploads) != 0 || len(request) != 1 || len(call) != 1 {
			t.Errorf("the lane took %d packets of other uploads, want 0, %d of a request, want 1, and %d of a call, want 1", len(uploads), len(request), len(call))
		}
		lane.requireLeave(upload, append(call, request...))
	})
}

// An upload that was refused because the line was full doesn't stand still while others
// keep it full: when nothing of it was taken for a while, its next try finds a place as
// a new connection's data does.
func TestAppsUploadThatFoundTheLineFullGetsAPlaceLater(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.allowUpload(2000 * fullLine)
		lane.countUpload()
		upload := lane.uploadInLine(fullLine)
		var packet []byte
		var other *multiClientChannelUpdate
		first := lane.startWith(1, 0, func(path *IpPath, update *multiClientChannelUpdate) []byte {
			update.upload = &uploadWindow{edge: 9000, ack: 1000, sent: 1000 + uploadMinPacketCount*1000, packetByteCount: 1040, payloadByteCount: 1000, room: &uploadLaneRoom{}}
			update.upload.room.uploads.add(&update.upload.laneCounted, time.Now())
			other, packet = update, ipOosTcpPacketSequence(path, tcpFlagAck, 1000, bytes.Repeat([]byte{0x11}, 1000))
			return packet
		})
		if len(first) != 0 {
			t.Error("an upload took a place that a call or a request needs")
		}
		// its tcp waits longer each time
		for wait := time.Second; len(first) == 0 && wait <= 4*time.Second; wait *= 2 {
			time.Sleep(wait)
			counts := other.uploads(time.Now())
			if lane.offer(packet) == 1 {
				first = append(first, packet)
			}
			if taken := len(first) == 1; taken == counts {
				t.Errorf("after %v more the lane took the packet: %t, and the connection counted as an upload: %t", wait, taken, counts)
			}
		}
		if len(first) != 1 {
			t.Fatalf("the lane took %d packets of an upload that tried again, want 1", len(first))
		}
		lane.requireLeave(upload, first)
	})
}

// Uploads whose window the device can't lower never wait in line. What they send leaves
// half of the places that uploads don't have of their own to a call beside them, also
// when they are many. Senders that wait go on as places come free.
func TestAppsCallHasAPlaceBesideUploadsWithoutAWindowScale(t *testing.T) {
	for sender, timeout := range map[string]time.Duration{"": 0, "their senders wait": -1} {
		t.Run(sender, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				lane := newTunnelFullLane(t, nil)
				uploads := lane.startWith(6, timeout, func(path *IpPath, update *multiClientChannelUpdate) []byte {
					update.sequenceRecovery.windowScaleEnabled = false
					update.upload = &uploadWindow{edge: 9000, ack: 1000, sent: 1000 + uploadMinPacketCount*1000, packetByteCount: 1040, payloadByteCount: 1000, room: &uploadLaneRoom{}}
					update.upload.room.uploads.add(&update.upload.laneCounted, time.Now())
					return ipOosTcpPacketSequence(path, tcpFlagAck, 1000, bytes.Repeat([]byte{byte(path.SourcePort)}, 1000))
				})
				// two in the places for uploads, one in half of the others
				if len(uploads) != 3 {
					t.Errorf("the lane took %d packets of the uploads, want 3", len(uploads))
				}
				if call := lane.call(1); len(call) != 1 {
					t.Error("the lane had no place for a call")
				}
				lane.requireLine(0)
				// the senders that wait get either kind of place, and each comes free as
				// the kind it was
				want := 4
				if timeout != 0 {
					want = 7
				}
				lane.unpark()
				if written := lane.takeWritten(); len(written) != want {
					t.Errorf("%d packets left, want %d", len(written), want)
				}
				lane.requireNoPlaceTaken()
			})
		})
	}
}

// Data that can't wait in line takes no other place while an earlier packet of its
// connection waits there, which it would pass: the app sends it again later. Data past
// the window it was told is such, and what comes while the line is full.
func TestAppsDataDoesNotPassItsUploadInLine(t *testing.T) {
	for name, waiting := range map[string]int{"past its window": 4, "with a full line": fullLine} {
		t.Run(name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				lane := newTunnelFullLane(t, nil)
				lane.allowUpload(uint32(3000 + 1000*(2+waiting)))
				lane.countUpload()
				upload := lane.uploadInLine(waiting)
				next := uint32(3000 + 1000*len(upload))
				if len(lane.upload(next, next+1000)) != 0 {
					t.Fatal("the lane took a packet that passes those in line")
				}
				lane.unpark()
				lane.acknowledgeAll(upload...)
				lane.requireLine(0)
				again := lane.upload(next, next+1000)
				if len(again) != 1 {
					t.Error("the lane had no place for the last packet when it was sent again")
				}
				lane.acknowledgeAll(again...)
			})
		})
	}
}

// A connection that no longer counts as an upload keeps its order: while its packets
// wait in line the next ones stay behind them, though the lane has a place for them.
func TestAppsUploadKeepsItsOrderAfterAPause(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.allowUpload(9000)
		lane.countUpload()
		upload := lane.upload(1000, 7000)
		time.Sleep(3 * uploadActiveTime)
		if lane.update.uploads(time.Now()) {
			t.Fatal("premise: the connection still counts as an upload")
		}
		upload = append(upload, lane.upload(7000, 9000)...)
		if len(upload) != 8 {
			t.Fatalf("the lane took %d packets of the upload, want 8", len(upload))
		}
		lane.requireLine(6)
		lane.unpark()
		lane.acknowledgeAll(upload...)
		lane.requireLine(0)
	})
}

// The end of an upload, also one that carries data, and a new connect from its port stay
// behind its data in line.
func TestAppsCloseStaysBehindItsUploadInLine(t *testing.T) {
	for _, c := range []struct {
		name  string
		flags byte
		data  []byte
	}{
		{"close", tcpFlagAck | tcpFlagFin, nil},
		{"reset", tcpFlagAck | tcpFlagRst, nil},
		{"close with data", tcpFlagAck | tcpFlagFin, []byte{1}},
		{"reset with data", tcpFlagAck | tcpFlagRst, []byte{1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				lane := newTunnelFullLane(t, nil)
				sent := lane.fill()
				lane.allowUpload(9000 + 1)
				sent = append(sent, lane.upload(3000, 9000)...)
				closing := groupRecoveryPacket(9000, 500, 64, c.flags, c.data)
				if len(sent) != 8 || lane.offer(closing) != 1 {
					t.Fatalf("the full lane took %d packets, want 8, or refused the end", len(sent))
				}
				connect := groupRecoveryPacket(90000, 0, 64, tcpFlagSyn, nil)
				if lane.offer(connect) != 1 {
					t.Fatal("premise: the next connect found no place")
				}
				lane.unpark()
				lane.acknowledgeAll(append(sent, closing, connect)...)
				lane.requireLine(0)
			})
		})
	}
}

// A slow line's bound leaves each connection only a few places. When it ends, what an
// upload has in line gets its places at once, though none comes free meanwhile, and its
// close goes with it.
func TestAppsUploadInLineGetsItsPlacesWhenTheLinesBoundEnds(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLaneWithSettings(t, nil, 0, func(settings *SendBufferSettings) { settings.SequenceBufferSize = 8 })
		lane.allowUpload(1000 + 1000*100)
		lane.countUpload()
		sent := lane.upload(3000, 4000)
		admission := lane.laneZero().packAdmission
		admission.limitFlows(2)
		sent = append(sent, lane.upload(4000, 11000)...)
		closing := groupRecoveryPacket(11000, 500, 64, tcpFlagAck|tcpFlagFin, nil)
		if len(sent) != 8 || lane.offer(closing) != 1 {
			t.Fatalf("premise: the lane took %d packets, want 8, or refused the close", len(sent))
		}
		lane.requireLine(5)
		admission.limitFlows(0)
		lane.requireLine(0)
		if len(admission.waiters) != 0 || admission.uploadCount != 8 {
			t.Errorf("the upload has %d places and %d messages still wait, want 8 and none", admission.uploadCount, len(admission.waiters))
		}
		lane.unpark()
		lane.acknowledgeAll(append(sent, closing)...)
		lane.requireNoPlaceTaken()
	})
}

// A sender that waits for a place, and an upload's messages in line, get the places
// in the order they came.
func TestAppsUploadsInLineKeepTheOrderOfTheSendersThatWait(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		sent := lane.fill()
		lane.allowUpload(7000)
		sent = append(sent, lane.fillUploads()...)
		sent = append(sent, lane.upload(5000, 7000)...)
		waits := groupRecoveryPacket(7000, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000))
		taken := make(chan int, 1)
		go func() { taken <- lane.offerTimeout(-1, waits) }()
		synctest.Wait()
		if len(sent) != 6 || len(taken) != 0 {
			t.Fatalf("premise: %d packets in the places and in line, want 6, and a sender that waits", len(sent))
		}
		lane.unpark()
		lane.acknowledgeAll(append(sent, waits)...)
		if count := <-taken; count != 1 {
			t.Error("the sender that waited found no place")
		}
	})
}

// What waits in line was taken from its sender, also from one that would have waited for
// a place. So its buffers are given back once however it ends: with its lane, with its
// client, or written, though the sender has closed or its wait would be over by then.
// One that waits behind it is told that its own packet was not taken.
func TestAppsUploadsInLineAreGivenBackOnce(t *testing.T) {
	for _, c := range []struct {
		name    string
		written bool
		end     func(t *testing.T, lane *tunnelFullLane)
	}{
		{"its lane ends", false, func(t *testing.T, lane *tunnelFullLane) {
			lane.sequence().Cancel()
			lane.unpark()
		}},
		{"its client closes", false, func(t *testing.T, lane *tunnelFullLane) {
			if err := lane.closeClient(t.Context()); err != nil {
				t.Error(err)
			}
		}},
		{"its sender closes", true, func(t *testing.T, lane *tunnelFullLane) {
			lane.parent.cancel()
		}},
		{"its connection ends", true, func(t *testing.T, lane *tunnelFullLane) {
			lane.update.Close()
		}},
		{"the wait would be over", true, func(t *testing.T, lane *tunnelFullLane) {
			time.Sleep(3 * time.Second)
		}},
	} {
		for name, timeout := range map[string]time.Duration{"": 0, " and its sender may wait": time.Second} {
			t.Run(c.name+name, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				synctest.Test(t, func(t *testing.T) {
					budget := NewTransferMemoryBudget(mib(4))
					lane := newTunnelFullLane(t, budget)
					sent := lane.fill()
					lane.allowUpload(9000)
					sent = append(sent, lane.fillUploads()...)
					start := time.Now()
					for sequence := uint32(5000); sequence < 9000; sequence += 1000 {
						sent = append(sent, groupRecoveryPacket(sequence, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000)))
						if lane.offerTimeout(timeout, sent[len(sent)-1]) != 1 {
							t.Fatal("premise: the line had no room")
						}
					}
					lane.requireLine(4)
					if waited := time.Since(start); waited != 0 {
						t.Errorf("the sender waited %v", waited)
					}
					late := make(chan int, 1)
					go func() {
						late <- lane.offerTimeout(timeout, groupRecoveryPacket(9000, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000)))
					}()
					synctest.Wait()
					c.end(t, lane)
					if c.written {
						if count := <-late; count != 0 {
							t.Error("the lane took a packet that passes those in line")
						}
						lane.unpark()
						lane.acknowledgeAll(sent...)
					}
					synctest.Wait()
					lane.requireLine(0)
					if err := lane.closeClient(t.Context()); err != nil {
						t.Error(err)
					}
					synctest.Wait()
					if used := budget.UsedByteCount() + budget.CountedByteCount(); used != 0 {
						t.Errorf("the closed lane's ledger still counts %d bytes", used)
					}
					if started, ended := lane.started.Load(), lane.terminal.Load(); started == 0 || started != ended {
						t.Errorf("%d of %d packets had their end reported", ended, started)
					}
				})
			})
		}
	}
}

// The lanes beside a lane that was replaced end with it, and with them what waits in
// line there. Nothing of it leaves the old lane, and what the app's tcp sends again
// takes the new one.
func TestAppsUploadInLineEndsWithTheLaneThatWasReplaced(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		lane := newTunnelFullLaneWithCount(t, budget, maxLogicalDataLaneCount)
		lane.allowUpload(1000 + 1000*100)
		lane.countUpload()
		upload := lane.upload(3000, 3000+1000*8)
		lane.requireParked()
		if len(upload) != 8 {
			t.Fatalf("premise: the lane took %d packets of the upload, want 8", len(upload))
		}
		lane.requireLine(6)

		zero := lane.laneZero()
		zero.Cancel()
		lane.client.sendBuffer.lookupSendSequence(zero.id(), zero)
		lane.unpark()
		synctest.Wait()
		lane.requireLine(0)
		if written := lane.takeWritten(); len(written) != 0 {
			t.Errorf("%d packets left a lane that had ended", len(written))
		}
		if started, ended := lane.started.Load(), lane.terminal.Load(); started != ended {
			t.Errorf("%d of %d packets had their end reported", ended, started)
		}

		again := lane.upload(3000, 3000+1000*8)
		if written := lane.takeWritten(); len(again) != 8 || !slices.EqualFunc(written, again, bytes.Equal) {
			t.Errorf("%d packets left of the %d that the app sent again, want all 8 in their order", len(written), len(again))
		}
		if next := lane.laneZero(); next == zero {
			t.Error("premise: the lane was not replaced")
		}
		if err := lane.closeClient(t.Context()); err != nil {
			t.Error(err)
		}
		synctest.Wait()
		if used := budget.UsedByteCount() + budget.CountedByteCount(); used != 0 {
			t.Errorf("the closed lanes' ledger still counts %d bytes", used)
		}
	})
}

func (self *tunnelFullLane) requireNoPlaceTaken() {
	self.t.Helper()
	admission := self.laneZero().packAdmission
	admission.mutex.Lock()
	defer admission.mutex.Unlock()
	if admission.count != 0 || admission.uploadCount != 0 || len(admission.byKey) != 0 || len(admission.waiters) != 0 {
		self.t.Errorf("%d places are still taken, %d of them by uploads, and %d senders wait", admission.count, admission.uploadCount, len(admission.waiters))
	}
}

func (self *tunnelFullLane) laneZero() *SendSequence {
	self.t.Helper()
	self.client.sendBuffer.mutex.Lock()
	defer self.client.sendBuffer.mutex.Unlock()
	for id, sequence := range self.client.sendBuffer.sendSequences {
		if id.Destination == self.peer && id.LogicalLane == 0 {
			return sequence
		}
	}
	self.t.Fatal("premise: no lane zero to the peer")
	return nil
}

// A call's connection that lost its exit goes to one that has an upload in line, also
// when the line is full. Its kept packet finds a place there and leaves before what
// waits, once.
func TestMovedConnectionsPacketPassesTheUploadInLine(t *testing.T) {
	for name, waiting := range map[string]int{"": 38, "with a full line": fullLine} {
		t.Run(name, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				lane := newTunnelFullLane(t, nil)
				lane.allowUpload(2000 * fullLine)
				lane.countUpload()
				upload := lane.uploadInLine(waiting)

				path := &IpPath{Version: 4, Protocol: IpProtocolUdp, SourcePort: 45000, DestinationPort: 443,
					SourceIp: net.IPv4(192, 0, 2, 91), DestinationIp: net.IPv4(198, 51, 100, 93)}
				update := newMultiClientChannelUpdate(lane.parent.ctx, nil)
				t.Cleanup(update.Close)
				update.ipPath = path
				update.client.Store(lane.selected)
				update.receivedInbound.Store(true)
				update.receivedInbound.move()
				packet := ipOosUdpPacket(path, bytes.Repeat([]byte{0x11}, 200))
				lane.parent.sendMovedPacket(update, lane.selected, lane.parent.newMovedPacket(packet, flowPin{}))
				lane.requireLeave(upload, [][]byte{packet})
				update.movedPacket.put(nil)
				if held := lane.parent.movedPacketsByteCount.Load(); held != 0 {
					t.Errorf("%d bytes are still kept", held)
				}
			})
		})
	}
}

// A lane that closes gives up what waits in line, and what follows it there.
func TestAppsUploadsInLineEndWithTheLane(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		lane := newTunnelFullLane(t, budget)
		lane.fill()
		lane.allowUpload(9000)
		lane.fillUploads()
		if count := len(lane.upload(5000, 9000)); count != 4 || lane.offer(groupRecoveryPacket(9000, 500, 64, tcpFlagAck|tcpFlagFin, nil)) != 1 {
			t.Fatalf("premise: %d messages wait in line, want 4, with the end behind them", count)
		}
		if err := lane.closeClient(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		lane.requireLine(0)
		if used := budget.UsedByteCount() + budget.CountedByteCount(); used != 0 {
			t.Errorf("the closed lane's ledger still counts %d bytes", used)
		}
		if started, ended := lane.started.Load(), lane.terminal.Load(); started == 0 || started != ended {
			t.Errorf("%d of %d packets had their end reported", ended, started)
		}
	})
}

// The same when the lane's loop ends before it takes anything, so that all of it still
// waits in line when the lane closes.
func TestAppsUploadsInLineEndWithALaneThatTookNothing(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		lane := newTunnelFullLaneWithSettings(t, budget, 0, func(settings *SendBufferSettings) {
			settings.afterTakePendingEvictionsForTest = func(sendSequenceId) { runtime.Goexit() }
		})
		lane.fill()
		lane.allowUpload(9000)
		lane.fillUploads()
		if count := len(lane.upload(5000, 9000)); count != 4 || lane.offer(groupRecoveryPacket(9000, 500, 64, tcpFlagAck|tcpFlagFin, nil)) != 1 {
			t.Fatalf("premise: %d messages wait in line, want 4, with the end behind them", count)
		}
		admission := lane.laneZero().packAdmission
		lane.unpark()
		synctest.Wait()
		lane.requireLine(0)
		if len(lane.route) != 0 {
			t.Fatal("premise: the lane's loop took something")
		}
		if admission.count != 0 || admission.uploadCount != 0 || admission.beyondCount != 0 {
			t.Errorf("the closed lane has %d places taken, %d of them by uploads, and %d packets beside them", admission.count, admission.uploadCount, admission.beyondCount)
		}
		if started, ended := lane.started.Load(), lane.terminal.Load(); started == 0 || started != ended {
			t.Errorf("%d of %d packets had their end reported", ended, started)
		}
		if err := lane.closeClient(t.Context()); err != nil {
			t.Fatal(err)
		}
		if used := budget.UsedByteCount() + budget.CountedByteCount(); used != 0 {
			t.Errorf("the closed lane's ledger still counts %d bytes", used)
		}
	})
}

// A sender that waits with an upload's packet gets whichever slot comes free first. It
// gets only one of the uploads' while an earlier packet of its connection waits in line,
// or while half of the others are taken when it has to leave those. It gives back the
// one it got.
func TestSendPackAdmissionGivesAWaitingUploadTheFirstFreeSlot(t *testing.T) {
	upload, other := sendSchedulingKey{upload: true}, sendSchedulingKey{}
	connection := sendSchedulingKey{valid: true}
	for _, c := range []struct {
		name       string
		behind     bool
		otherLimit int
		want       bool
	}{{name: "any", otherLimit: 2, want: true}, {name: "behind its own", behind: true, otherLimit: 2}, {name: "half kept", otherLimit: 1}, {name: "only its own"}} {
		for freed, kept := range map[sendSchedulingKey]sendSchedulingKey{upload: other, other: upload} {
			admission := newSendPackAdmission(2)
			for _, key := range []sendSchedulingKey{upload, upload, other, other} {
				if acquired, _, _ := admission.tryAcquire(key, false); !acquired {
					t.Fatal("premise: a slot is missing")
				}
			}
			if c.behind {
				admission.waiters = append(admission.waiters, &sendPackAdmissionWaiter{key: upload, follows: true, pack: &SendPack{schedulingKey: connection}})
			}
			_, acquired, closed, waiter := admission.tryAcquireAnyKind(upload, connection, c.otherLimit, true)
			if acquired || closed || waiter == nil {
				t.Fatal("a sender got a slot though none was free")
			}
			admission.release(freed)
			if want := freed.upload || c.want; waiter.granted != want || waiter.granted && waiter.key != freed {
				t.Errorf("%s: the slot of the upload's kind %t went to the sender %t as %t, want %t", c.name, freed.upload, waiter.granted, waiter.key.upload, want)
			}
			admission.abandon(waiter)
			for _, key := range []sendSchedulingKey{freed, kept, kept} {
				admission.release(key)
			}
			if admission.count != 0 || admission.uploadCount != 0 || len(admission.byKey) != 0 {
				t.Errorf("%s: %d slots are still taken, %d of them by uploads", c.name, admission.count, admission.uploadCount)
			}
		}
	}
}

// Uploads have as many slots of their own as everything else has. So neither keeps the
// other from its slots, a call or a sender that nobody can slow down, and a slot that
// comes free goes to the oldest that waits for one of its kind.
func TestSendPackAdmissionKeepsUploadsAndOthersApart(t *testing.T) {
	admission := newSendPackAdmission(2)
	upload, other := sendSchedulingKey{upload: true}, sendSchedulingKey{}
	waiting := map[sendSchedulingKey]*sendPackAdmissionWaiter{}
	for _, key := range []sendSchedulingKey{other, upload} {
		for _, want := range []bool{true, true, false} {
			if acquired, closed, _ := admission.tryAcquire(key, false); acquired != want || closed {
				t.Fatalf("a slot of the upload's kind %t was taken %t, want %t", key.upload, acquired, want)
			}
		}
		_, _, waiting[key] = admission.tryAcquire(key, true)
	}
	for _, key := range []sendSchedulingKey{upload, other} {
		admission.release(key)
		if !waiting[key].granted || key.upload && waiting[other].granted {
			t.Fatalf("the freed slot of the upload's kind %t went to the upload %t and to the other sender %t", key.upload, waiting[upload].granted, waiting[other].granted)
		}
	}
	for _, key := range []sendSchedulingKey{upload, other, upload, other} {
		admission.release(key)
	}
	if admission.count != 0 || admission.uploadCount != 0 || len(admission.byKey) != 0 {
		t.Fatalf("%d slots are still taken, %d of them by uploads", admission.count, admission.uploadCount)
	}
}
