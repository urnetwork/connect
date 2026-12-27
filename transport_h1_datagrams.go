package connect

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// How long after a datagram the lanes keep from waiting inside a write (h1PlacesBesideDatagrams).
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
	return &h1DatagramQueue{
		queue:    make(chan []byte, max(ackPriorityBufferSize/2, bufferSize*datagramTurnShare/(datagramTurnShare+1))),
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

// The places of the lane's H1 connection when it carries datagrams too, nil otherwise. The
// lane has its place there before it takes the next ordinary message. One that waits for it
// in the write takes nothing else until then, and one datagram that came to it meanwhile
// keeps every later one of its app from the places that the connection has for them.
func (self *MultiRouteSelector) h1PlacesBesideDatagrams(now time.Time) *sendPlaces {
	if self == nil {
		return nil
	}
	snapshot := self.activeRoutesSnapshot.Load()
	if len(snapshot.routes) != 1 {
		return nil
	}
	properties := snapshot.routeCarrierProperties[snapshot.routes[0]]
	if !properties.h1Datagrams.active(now) {
		return nil
	}
	return properties.sendPlaces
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

// Which queue of an H1 connection a message comes from.
type h1SendKind uint8

const (
	h1SendOrdinary h1SendKind = iota
	h1SendAck
	h1SendDatagram
)

// What counts the messages of each queue until they are written.
type h1SendLanes struct {
	ordinary  *sendPlaces
	acks      *platformH1RetainedLane
	datagrams *platformH1RetainedLane
}

func (self *h1SendLanes) lane(kind h1SendKind) messageRoom {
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

// Sends the message once it has its place. While there is no connection the queue is nil,
// and only the rest is waited for.
func (self *h1DatagramQueue) wait(ctx context.Context, selectorDone, changed <-chan struct{}, timeout <-chan time.Time, message []byte) (outcome int) {
	byteCount, queue := ByteCount(cap(message)), self.queue
	reserved, room := self.retained.tryReserveOrSubscribe(byteCount)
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
	case <-room:
		outcome = h1WriteRetry
	case queue <- message:
		return h1WriteAccepted
	}
	if reserved {
		self.retained.release(byteCount)
	}
	return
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
			outcome = datagrams.wait(ctx, self.ctx.Done(), snapshot.notify, expired, message)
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
