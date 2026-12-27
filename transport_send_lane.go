// The queue of messages to send that belongs to one connection, bounded in
// bytes. A message in that queue stays with its connection. One that finds the
// queue full waits before a connection is chosen, and takes the first
// connection with room.
package connect

import (
	"sync"
)

// Counts what one connection has taken to send, from the choice of the
// connection until the message is written or dropped. While that is less than
// byteLimit, one more message gets in, whatever its size. Nil counts nothing:
// the depth of the connection's route is then the queue's only bound.
type transportSendLane struct {
	byteLimit ByteCount
	// The least a message counts. It bounds how many are in at once, so the
	// route has a slot for every message that gets in (routeDepth).
	messageByteCount ByteCount
	// A full queue that has room again signals the writer that has waited
	// longest. That writer passes the signal on while there is room.
	room chan struct{}

	stateLock sync.Mutex
	// closed with the signal, for those who try again later instead of waiting
	notify        chan struct{}
	usedByteCount ByteCount
	// a waiting writer took the signal and has not used the room yet, which
	// nobody else takes ahead of it
	signaled bool
}

func newTransportSendLane(byteLimit ByteCount, messageByteCount ByteCount) *transportSendLane {
	return &transportSendLane{
		byteLimit:        max(1, byteLimit),
		messageByteCount: max(1, messageByteCount),
		room:             make(chan struct{}, 1),
	}
}

// How many messages the queue can hold at once.
func (self *transportSendLane) routeDepth() int {
	return int((self.byteLimit-1)/self.messageByteCount) + 1
}

// What a message counts: the buffer it keeps, not only its length.
func (self *transportSendLane) charge(message []byte) ByteCount {
	if self == nil {
		return 0
	}
	return max(self.messageByteCount, ByteCount(cap(message)))
}

// Lets the message in if the queue has room and no waiting writer is about to
// use it. The caller then sends it on the route, or releases it.
func (self *transportSendLane) tryAdmit(message []byte) bool {
	if self == nil {
		return true
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return !self.signaled && self.admitWithLock(message)
}

// Lets in the message of a writer that took the signal from room. passSignal
// follows, once the message is on the route.
func (self *transportSendLane) admitSignaled(message []byte) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.signaled = false
	return self.admitWithLock(message)
}

func (self *transportSendLane) admitWithLock(message []byte) bool {
	if self.byteLimit <= self.usedByteCount {
		return false
	}
	self.usedByteCount += self.charge(message)
	return true
}

// Holds room as tryAdmit does, for a message that is not chosen yet. release
// gives it back. Refused, returns what tells when to try again.
func (self *transportSendLane) holdOrSubscribe(byteCount ByteCount) (bool, <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.signaled && self.usedByteCount < self.byteLimit {
		self.usedByteCount += byteCount
		return true, nil
	}
	if self.notify == nil {
		self.notify = make(chan struct{})
	}
	return false, self.notify
}

func (self *transportSendLane) hasRoom() bool {
	if self == nil {
		return true
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.usedByteCount < self.byteLimit
}

// Signals the next waiting writer while there is room.
func (self *transportSendLane) passSignal() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.signalWithLock()
}

func (self *transportSendLane) signalWithLock() {
	if self.usedByteCount < self.byteLimit {
		if self.notify != nil {
			close(self.notify)
			self.notify = nil
		}
		select {
		case self.room <- struct{}{}:
		default:
		}
		// a signal nobody waited for stays in the channel
		self.signaled = len(self.room) == 0
	}
}

func (self *transportSendLane) releaseMessage(message []byte) {
	self.release(self.charge(message))
}

// Follows the end of messages that counted byteCount in all.
func (self *transportSendLane) release(byteCount ByteCount) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if byteCount < 0 || self.usedByteCount < byteCount {
		panic("a send queue released bytes it does not hold")
	}
	wasFull := self.byteLimit <= self.usedByteCount
	self.usedByteCount -= byteCount
	if wasFull {
		self.signalWithLock()
	}
}

// A copy takes the place of a message the queue holds.
func (self *transportSendLane) replaceMessage(message []byte, replacement []byte) {
	if self == nil {
		return
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.usedByteCount += self.charge(replacement)
	}()
	self.releaseMessage(message)
}

// The count of a connection's queue that a message leaves.
type messageLane interface {
	releaseMessage(message []byte)
}

// Returns a message to the pool, and what it counted to its queue.
func returnLaneMessage(message []byte, lane messageLane) {
	MessagePoolReturn(message)
	lane.releaseMessage(message)
}

// The largest message a connection takes, as the buffer it keeps.
func (self *PlatformTransportSettings) largestMessageByteCount() ByteCount {
	transport := &PlatformTransport{settings: self, framerSettings: self.FramerSettings}
	return retainedMessageCapacity(ByteCount(transport.h1MaxMessageByteCount()))
}

// The lane TransportSendBufferByteCount sets, which holds as many of the
// smallest messages as fit. Nil when it is unset.
func (self *PlatformTransportSettings) newSendLane() *transportSendLane {
	if self.TransportSendBufferByteCount <= 0 {
		return nil
	}
	return newTransportSendLane(self.TransportSendBufferByteCount, retainedMessageCapacity(0))
}

// Unset, an H1 connection with accounted memory keeps the claim of
// TransportBufferSize messages, the one past the limit and the datagrams'
// share included, and takes at most that many.
func (self *PlatformTransportSettings) newH1SendLane() *transportSendLane {
	if lane := self.newSendLane(); lane != nil || !self.h1RetainedByteAccounting {
		return lane
	}
	claim := self.h1RetainedQueueByteCount(self.TransportBufferSize) - self.h1DatagramQueueByteCount()
	byteLimit := max(1, claim-self.largestMessageByteCount())
	messageCount := ByteCount(max(1, self.TransportBufferSize))
	return newTransportSendLane(byteLimit, (byteLimit-1)/messageCount+1)
}

// What a set send queue can hold: its limit, the one message past it, and the
// route's slots.
func (self *PlatformTransportSettings) sendLaneClaimByteCount() ByteCount {
	lane := self.newSendLane()
	return addReceiveQueueByteCount(
		addReceiveQueueByteCount(lane.byteLimit, self.largestMessageByteCount()),
		ByteCount(lane.routeDepth())*24,
	)
}

// A connection's route to its writer, as deep as its lane, or without one
// messageCount deep.
func newSendRoute(lane *transportSendLane, messageCount int) Route {
	if lane != nil {
		messageCount = lane.routeDepth()
	}
	return make(Route, messageCount)
}
