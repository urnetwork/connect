package connect

import (
	"encoding/binary"
)

// # A gentle start for downloads
//
// An exit sends a new connection whatever the app's receive window allows, as
// fast as it gets it from the server. A few downloads that start together put
// megabytes in line at the exit within their first round trip. What else the
// device asks for then waits behind them, and when the line overflows on the
// way, also for its repair.
//
// A connection may therefore have on the way what it received so far, and at
// least MultiClientSettings.DownloadStartWindowByteCount: twice as much from one
// round trip to the next, as a server starts, until the app's own window is
// reached. The limit is written into the receive window of the packets the app
// sends anyway.
//
// It follows from the acknowledgement number, so there is nothing to measure, and
// it never falls, so the edge that was announced never moves back. Only a group
// that left announces: every group is limited by what left before it, so one that
// did not leave changes nothing for the next. The first number and the unit of the
// window come from the connection's two SYNs. A connection whose SYNs were not
// seen, or that has no window scale, keeps the app's window.
//
// The exit takes an acknowledgement for a repeat when it has the number and the
// window of the one before, and sends again what it takes for lost after three. A
// repeat therefore leaves with the same window. An app that reads says a new
// window for the same number, and where both would be lowered to one, the new one
// leaves one unit larger.

// The limit that a group is offered with, and its connection.
type downloadStartOffer struct {
	window    uint16
	synNumber uint32
}

// Lowers the windows of a group that is about to leave. The packets' ipPath
// keeps what the app said. The offer becomes the connection's limit when the lane
// takes the group (observeCollapseAdmissionWithLock), in one step with what the app
// said last: another send of the connection can be prepared before this one returns.
func (self *multiClientChannelUpdate) limitDownloadStart(settings *MultiClientSettings, sendPacketGroup *parsedPacketGroup) (offer downloadStartOffer) {
	sendPacketGroup.downloadStartWindow = 0
	if settings == nil || settings.DownloadStartWindowByteCount <= 0 || sendPacketGroup.ipPath.Protocol != IpProtocolTcp {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	recovery := &self.sequenceRecovery
	if self.downloadStartWindow == 0xffff || !recovery.peerSeen || !recovery.windowScaleEnabled {
		return
	}
	offer = downloadStartOffer{window: self.downloadStartWindow, synNumber: self.synGenerationNumber}
	// what the app said last, as far as it left
	said, saidAck, saidWindow := self.sequenceAdmissionStateSeen, self.sequenceAdmissionAck, self.sequenceAdmissionWindow
	for index := range sendPacketGroup.packets {
		sendPacket := &sendPacketGroup.packets[index]
		path := sendPacket.ipPath
		if !path.Ack || path.Syn || path.Rst {
			continue
		}
		received := int64(int32(path.AckSequenceNumber - (recovery.peerSynSequence + 1)))
		if received < 0 {
			continue
		}
		// up to the next whole unit, so that it is never zero
		allowed := max(int64(settings.DownloadStartWindowByteCount), received)
		window := uint16(min(0xffff, (allowed+1<<recovery.windowScale-1)>>recovery.windowScale))
		window = max(window, offer.window)
		if window == offer.window && sendPacket.pureTcpAck() &&
			said && saidAck == path.AckSequenceNumber && saidWindow != path.TcpWindowSize &&
			window <= saidWindow && window < path.TcpWindowSize {
			window++
		}
		said, saidAck, saidWindow = true, path.AckSequenceNumber, path.TcpWindowSize
		offer.window, sendPacketGroup.downloadStartWindow = window, window
		if window == 0xffff {
			// the app can say no more, and the number may come round to the first
			return
		}
		if window < path.TcpWindowSize {
			setTcpWindow(sendPacket.packet, window)
		}
	}
	return
}

// commitSequenceGroupForClient for a group that limitDownloadStart prepared. Raises
// the limit also when the lane took it without a record (groupCompletionTracked), or
// under another state of the connection. A later group may have left before it, and a
// new connection may have taken its addresses.
func (self *multiClientChannelUpdate) commitLimitedGroup(offer downloadStartOffer, sendPacketGroup *parsedPacketGroup, client *multiClientChannel, selection *multiClientAffinitySelection) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if offer.synNumber == self.synGenerationNumber {
		self.downloadStartWindow = max(self.downloadStartWindow, offer.window)
	}
	self.commitSequenceGroupForClientWithLock(sendPacketGroup, client, selection)
}

// Gives a group that did not leave the app's windows back: its caller may keep
// it or send it another way.
func restoreTcpWindow(sendPacketGroup *parsedPacketGroup) {
	if sendPacketGroup.ipPath.Protocol != IpProtocolTcp {
		return
	}
	for index := range sendPacketGroup.packets {
		sendPacket := &sendPacketGroup.packets[index]
		setTcpWindow(sendPacket.packet, sendPacket.ipPath.TcpWindowSize)
	}
}

// Writes window into the TCP header of an IPv4 or IPv6 packet and repairs the
// checksum in place. Any other packet, and one that has it, stays as it is.
func setTcpWindow(packet []byte, window uint16) bool {
	offset := 0
	switch {
	case Ipv4HeaderSizeWithoutExtensions <= len(packet) && packet[0]>>4 == 4:
		if ipProtocolNumber(packet[9]) != ipProtocolNumberTcp || binary.BigEndian.Uint16(packet[6:8])&0x3fff != 0 {
			return false
		}
		offset = int(packet[0]&0x0f) * 4
	case Ipv6HeaderSize <= len(packet) && packet[0]>>4 == 6:
		if ipProtocolNumber(packet[6]) != ipProtocolNumberTcp {
			return false
		}
		offset = Ipv6HeaderSize
	default:
		return false
	}
	if offset < Ipv4HeaderSizeWithoutExtensions || len(packet) < offset+TcpHeaderSizeWithoutExtensions {
		return false
	}
	tcp := packet[offset:]
	if binary.BigEndian.Uint16(tcp[14:16]) == window {
		return true
	}
	var before [2]byte
	copy(before[:], tcp[14:16])
	binary.BigEndian.PutUint16(tcp[14:16], window)
	binary.BigEndian.PutUint16(tcp[16:18], incrementalChecksum(binary.BigEndian.Uint16(tcp[16:18]), before[:], tcp[14:16]))
	return true
}
