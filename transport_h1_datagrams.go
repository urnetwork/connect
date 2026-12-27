package connect

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// How long after a datagram the lanes keep from waiting inside a write (h1OrdinaryRoom).
const h1DatagramActiveTime = time.Second

// The datagrams of a device's apps that go before the other messages of an H1 connection
// (sendPackScheduler.goesBefore). Every lane writes to the connection by itself, so a call
// would wait behind a long message of each lane that uploads, whatever its own lane does.
//
// Acknowledgements go first, and have their own places (H1AckPriorityBufferSize). Datagrams
// have others, enough for what comes from all lanes while a write holds the connection up:
// a lane whose datagram finds none here waits, and has only few places itself. They wait
// for one in order, so that those of a call stay so. After each ordinary message they may
// send several times its bytes, as in a lane (addDatagramRoom), so ordinary messages
// always go on.
type h1DatagramQueue struct {
	queue    chan []byte
	retained *platformH1RetainedLane
	// The bytes that datagrams may still send before the next ordinary message. Only the
	// connection's writer uses it.
	roomByteCount ByteCount
	// when the last datagram found its place, a monotonicTime
	placedAt atomic.Int64
}

// For a connection with so many places for acknowledgements and for ordinary messages.
// Nil on one that has none for acknowledgements, and then datagrams are ordinary messages.
func newH1DatagramQueue(ackPriorityBufferSize int, bufferSize int, retained *platformH1RetainedLane) *h1DatagramQueue {
	if ackPriorityBufferSize < 2 {
		return nil
	}
	queue := make(chan []byte, max(ackPriorityBufferSize/2, bufferSize*datagramTurnShare/(datagramTurnShare+1)))
	return &h1DatagramQueue{
		queue:    queue,
		retained: retained,
	}
}

func (self *h1DatagramQueue) fits(message []byte) bool {
	return self.retained == nil || ByteCount(cap(message)) <= self.retained.byteLimit
}

// A datagram has found its place.
func (self *h1DatagramQueue) notePlaced(now time.Time) {
	self.placedAt.Store(int64(monotonicTimeOf(now)))
}

// Whether datagrams come now.
func (self *h1DatagramQueue) active(now time.Time) bool {
	if self == nil {
		return false
	}
	placedAt := monotonicTime(self.placedAt.Load())
	return !placedAt.IsZero() && now.Sub(placedAt.time()) < h1DatagramActiveTime
}

// The room of a lane's next ordinary message at an H1 connection that carries datagrams
// too. The lane has it before it takes the message. A lane that waits for the room in the
// write takes nothing else until then, and one datagram that came to it meanwhile keeps
// every later one of its app from the places that the connection has for them. The zero
// value holds nothing. Only the lane's loop uses it.
type h1OrdinaryRoom struct {
	lane      *transportSendLane
	byteCount ByteCount
}

func (self *h1OrdinaryRoom) release() {
	if self.lane != nil {
		self.lane.release(self.byteCount)
		*self = h1OrdinaryRoom{}
	}
}

// Takes the room for a message of any size. When there is none, returns what tells of
// some. A connection without datagrams needs none, and any other carrier.
func (self *MultiRouteSelector) takeH1OrdinaryRoom(room *h1OrdinaryRoom, now time.Time) (wait <-chan struct{}) {
	if self == nil {
		return nil
	}
	snapshot := self.activeRoutesSnapshot.Load()
	if len(snapshot.routes) != 1 {
		return nil
	}
	properties := snapshot.routeCarrierProperties[snapshot.routes[0]]
	lane := properties.sendLane
	if lane == nil || !properties.h1Datagrams.active(now) {
		return nil
	}
	byteCount := retainedMessageCapacity(ByteCount(properties.MaxMessageByteCount))
	taken, wait := lane.holdOrSubscribe(byteCount)
	if taken {
		*room = h1OrdinaryRoom{lane: lane, byteCount: byteCount}
	}
	return wait
}

// The queue when a datagram may be next, nil otherwise. A writer that finds nothing else
// ready may always take one.
func (self *h1DatagramQueue) next(ordinary <-chan []byte) <-chan []byte {
	if self == nil || self.roomByteCount <= 0 && 0 < len(ordinary) {
		return nil
	}
	return self.queue
}

// The connection sends this message next.
func (self *h1DatagramQueue) noteTurn(kind h1SendKind, message []byte, ordinary <-chan []byte) {
	if self == nil {
		return
	}
	switch byteCount := ByteCount(len(message)); kind {
	case h1SendOrdinary:
		self.roomByteCount = addDatagramRoom(self.roomByteCount, byteCount)
	case h1SendDatagram:
		if 0 < len(ordinary) {
			self.roomByteCount -= byteCount
		}
	}
}

const (
	h1WriteRetry = iota
	h1WriteCallerClosed
	h1WriteSelectorClosed
	h1WriteTimeout
	h1WriteAccepted
)

// Waits for a place in the queue, or for one of the other events. Takes the
// message on h1WriteAccepted. A connection without the queue has no place.
func (self *h1DatagramQueue) waitWrite(
	ctx context.Context,
	selectorDone <-chan struct{},
	changed <-chan struct{},
	timeout <-chan time.Time,
	message []byte,
) (outcome int) {
	byteCount := ByteCount(cap(message))
	reserved, notify := self.retained.tryReserveOrSubscribe(byteCount)
	queue := self.queue
	if !reserved {
		queue = nil
	}
	select {
	case <-ctx.Done():
		outcome = h1WriteCallerClosed
	case <-selectorDone:
		outcome = h1WriteSelectorClosed
	case <-changed:
		outcome = h1WriteRetry
	case <-timeout:
		outcome = h1WriteTimeout
	case <-notify:
		outcome = h1WriteRetry
	case queue <- message:
		return h1WriteAccepted
	}
	if reserved {
		self.retained.release(byteCount)
	}
	return outcome
}

// Which queue of an H1 connection a message comes from.
type h1SendKind uint8

const (
	h1SendOrdinary h1SendKind = iota
	h1SendAck
	h1SendDatagram
)

// What counts the messages of each queue until they are written.
type h1SendLanes struct {
	ordinary  *transportSendLane
	acks      *platformH1RetainedLane
	datagrams *platformH1RetainedLane
}

func (self *h1SendLanes) lane(kind h1SendKind) messageLane {
	switch kind {
	case h1SendAck:
		return self.acks
	case h1SendDatagram:
		return self.datagrams
	default:
		return self.ordinary
	}
}

// The next message for a batch, when one is ready: an acknowledgement, a datagram, or an
// ordinary one. After a run of acknowledgements the others have a turn.
func h1NextReady(
	acks <-chan []byte,
	datagrams *h1DatagramQueue,
	ordinary <-chan []byte,
	ackCount int,
) (message []byte, kind h1SendKind, open bool, ready bool) {
	if len(acks) == 0 || platformWebSocketAckPriorityBurstMaxMessages <= ackCount {
		select {
		case message = <-datagrams.next(ordinary):
			datagrams.noteTurn(h1SendDatagram, message, ordinary)
			return message, h1SendDatagram, true, true
		default:
		}
	}
	message, ack, open, ready := platformWebSocketWriteBatchNextReady(acks, ordinary, ackCount)
	if !ready || !open {
		return nil, h1SendOrdinary, open, ready
	}
	if ack {
		return message, h1SendAck, true, true
	}
	datagrams.noteTurn(h1SendOrdinary, message, ordinary)
	return message, h1SendOrdinary, true, true
}

// Whether the one H1 connection that would carry a datagram has a place for it. Another
// may take that first.
func (self *MultiRouteSelector) hasH1DatagramPlace() bool {
	if self == nil {
		return false
	}
	snapshot := self.activeRoutesSnapshot.Load()
	if len(snapshot.routes) != 1 {
		return false
	}
	datagrams := snapshot.routeCarrierProperties[snapshot.routes[0]].h1Datagrams
	return datagrams != nil && len(datagrams.queue) < cap(datagrams.queue) && datagrams.retained.available()
}

// Writes a datagram that goes before the ordinary messages of the one H1 connection that
// would carry it, and waits for its place there. Reports false for handled when there is
// no such connection, and then the datagram is an ordinary message. Takes the message on
// success only.
func (self *MultiRouteSelector) writeH1Datagram(
	ctx context.Context,
	message []byte,
	timeout time.Duration,
	reliableOnly bool,
	scope streamForwardingWrite,
) (handled bool, success bool, disposition transferWriteDisposition, err error) {
	enterTime := time.Now()
	// The first pass takes no lock, as for an ordinary message. A write that waits holds
	// the lock of the selector's timer.
	blocked := false
	for {
		snapshot := self.acquireWriterSnapshot()
		routes, _ := snapshot.forwardingWriteRoutes(TransportTypeUnknown, reliableOnly, scope, len(message))
		// while there is no connection it waits for the next one
		datagrams := &h1DatagramQueue{}
		if len(routes) == 1 {
			datagrams = snapshot.routeCarrierProperties[routes[0]].h1Datagrams
		}
		if 1 < len(routes) || datagrams == nil || !datagrams.fits(message) {
			snapshot.releaseWriter()
			return false, false, transferWriteDisposition{}, nil
		}
		outcome := h1WriteTimeout
		if len(routes) == 1 && tryWriteH1RetainedRoute(datagrams.queue, datagrams.retained, message) {
			outcome = h1WriteAccepted
		} else if remaining := timeout - time.Since(enterTime); timeout < 0 || 0 < remaining {
			if !blocked {
				snapshot.releaseWriter()
				blocked = true
				self.writeMutex.Lock()
				defer self.writeMutex.Unlock()
				continue
			}
			var expired <-chan time.Time
			if 0 <= timeout {
				expired = resetOrCreateCensusTimer(&self.writeTimer, remaining, TimerCensusSiteRouteWriteTimer)
			}
			outcome = datagrams.waitWrite(ctx, self.ctx.Done(), snapshot.notify, expired, message)
			if self.writeTimer != nil {
				self.writeTimer.Stop()
			}
		}
		if outcome == h1WriteAccepted {
			datagrams.notePlaced(time.Now())
			route := routes[0]
			self.updateSendStats(route, 1, ByteCount(len(message)), time.Since(enterTime))
			snapshot.observeDirectAffinityWrite(route)
			disposition = snapshot.writeDisposition(route, message)
			if blocked {
				disposition = snapshot.blockedWriteDisposition(route, message, time.Since(enterTime))
			}
			snapshot.releaseWriter()
			return true, true, disposition, nil
		}
		snapshot.releaseWriter()
		switch outcome {
		case h1WriteCallerClosed:
			return true, false, failedTransferWriteDisposition(transferWriteCallerFailure(ctx), enterTime, blocked), errors.New("Context done")
		case h1WriteSelectorClosed:
			return true, false, failedTransferWriteDisposition(transferWriteFailureSelectorClosed, enterTime, blocked), errors.New("Done")
		case h1WriteTimeout:
			return true, false, failedTransferWriteDisposition(transferWriteFailureRouteTimeout, enterTime, true), nil
		}
	}
}
