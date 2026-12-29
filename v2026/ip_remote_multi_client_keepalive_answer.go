package connect

// The answer to a tcp keepalive, which is no delivery.
//
// A provider answers a keepalive itself (TcpSequence.applyEstablishedPureAck).
// The answer shows that the provider and the way to it work, and nothing of
// the destination. Counted as a delivery, it ended the exit's silence: one
// idle connection with keepalives closer together than the stats window kept
// an exit that no longer reached anything from both silence verdicts, for as
// long as the provider held the connection.
//
// So a channel remembers the keepalives it sends, and takes the empty
// acknowledgement of one's sequence number as its answer (addKeepAliveAnswer).
// An answer it does not recognize counts as a delivery, as before. The
// question's side is receiveAckAsks: a keepalive asks its destination nothing.

import (
	"sync/atomic"
	"time"
	"unsafe"
)

// The keepalives a channel remembers at once. They stay until answered, or
// until newer ones need the place.
const keepAliveSendMaxCount = 16

// What the list of them retains, in bytes: 640.
const keepAliveSendsByteCount = ByteCount(unsafe.Sizeof([keepAliveSendMaxCount]keepAliveSend{}))

// One keepalive sent: its flow, and the acknowledgement that answers it. The
// zero value is none.
type keepAliveSend struct {
	destination receiveAckDestination
	sourcePort  uint16
	sent        bool
	ackNumber   uint32
}

// The channel's keepalives without an answer. Guarded by the channel's
// stateLock but for count, which the receive path reads first.
type keepAliveSends struct {
	count atomic.Int32
	// nil until the first keepalive
	sends *[keepAliveSendMaxCount]keepAliveSend
	next  int
}

// Whether the empty acknowledgement is a keepalive of the flow: at the last
// sequence number of what the flow already sent, not after it.
func (self *multiClientChannelUpdate) keepAlive(path *IpPath) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.sequencePacketCount != 0 && path.SequenceNumber == self.sequenceNumber-1
}

func emptyTcpAck(path *IpPath) bool {
	return path.Protocol == IpProtocolTcp && path.Ack && !path.Syn && !path.Fin && !path.Rst && path.TcpPayloadByteCount == 0
}

// Remembers the keepalives of a send of the flow, before the provider can
// answer them. The caller holds no lock.
func (self *multiClientChannel) noteKeepAliveSends(update *multiClientChannelUpdate, packets ...parsedPacket) {
	if update == nil {
		return
	}
	for index := range packets {
		if path := packets[index].ipPath; emptyTcpAck(path) && update.keepAlive(path) {
			self.noteKeepAliveSend(path)
		}
	}
}

func (self *multiClientChannel) noteKeepAliveSend(path *IpPath) {
	send := keepAliveSend{
		destination: receiveAckDestinationOf(path),
		sourcePort:  uint16(path.SourcePort),
		sent:        true,
		ackNumber:   path.SequenceNumber + 1,
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	keepAlives := &self.keepAlives
	if keepAlives.sends == nil {
		// counted beside the exit's stats window, until the exit ends
		if !self.reserveWindowStatsMemoryWithLock(keepAliveSendsByteCount) {
			// it has ended
			return
		}
		keepAlives.sends = &[keepAliveSendMaxCount]keepAliveSend{}
	}
	for i := range keepAlives.sends {
		if keepAlives.sends[i] == send {
			// sent again
			return
		}
	}
	if !keepAlives.sends[keepAlives.next].sent {
		keepAlives.count.Add(1)
	}
	keepAlives.sends[keepAlives.next] = send
	keepAlives.next = (keepAlives.next + 1) % keepAliveSendMaxCount
}

// Accounts for a packet from the exit that answers a keepalive, and reports
// whether it was one. Its bytes count toward the exit's traffic, and its time
// as traffic that crossed the device's link. It is no delivery: it does not
// end the exit's silence, lift its quarantine or qualify it.
func (self *multiClientChannel) addKeepAliveAnswer(path *IpPath, byteCount ByteCount) bool {
	if self.keepAlives.count.Load() == 0 || !emptyTcpAck(path) {
		return false
	}
	flow := path.ReverseValue()
	send := keepAliveSend{
		destination: receiveAckDestinationOf(&flow),
		sourcePort:  uint16(flow.SourcePort),
		sent:        true,
		ackNumber:   path.AckSequenceNumber,
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	keepAlives := &self.keepAlives
	for i := range keepAlives.sends {
		if keepAlives.sends[i] != send {
			continue
		}
		keepAlives.sends[i] = keepAliveSend{}
		keepAlives.count.Add(-1)
		self.lastKeepAliveAnswerTime = time.Now()
		self.packetStats.receiveAckByteCount += byteCount
		self.eventBucket().receiveAckByteCount += byteCount
		return true
	}
	return false
}

// When return traffic last arrived, a keepalive's answer included. The caller
// holds stateLock.
func (self *multiClientChannel) lastReceiveTimeWithLock() time.Time {
	if self.lastReceiveAckTime.Before(self.lastKeepAliveAnswerTime) {
		return self.lastKeepAliveAnswerTime
	}
	return self.lastReceiveAckTime
}
