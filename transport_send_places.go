package connect

// How many messages of up to 4 KiB have a place in a connection's send queue, beside a
// large one.
const smallSendPlaceCount = 3

// The places of a connection's send queue. A message has one from when it comes in until
// the connection has written it. A large message and the small ones have places of their
// own, so that neither keeps the other out. A writer waits for a place by sending on the
// channel, which serves the one that has waited longest.
type sendPlaces struct {
	large chan struct{}
	small chan struct{}
}

func newSendPlaces() *sendPlaces {
	return &sendPlaces{large: make(chan struct{}, 1), small: make(chan struct{}, smallSendPlaceCount)}
}

// A queue that always has room for a message with a place.
func (self *sendPlaces) newQueue() chan []byte {
	return make(chan []byte, cap(self.large)+cap(self.small))
}

// The places for a message with a buffer of this size. Nil when the route has none.
func (self *sendPlaces) of(byteCount ByteCount) chan struct{} {
	if self == nil {
		return nil
	}
	if platformH1QueueSlotByteCount < byteCount {
		return self.large
	}
	return self.small
}

// The connection has written a message with a buffer of this size, or dropped it. A small
// one may have had the large place (heldSendPlace.give). It gives that back when no small
// place is taken: beside a large message there is always one for each of the small ones.
func (self *sendPlaces) release(byteCount ByteCount) {
	if self == nil {
		return
	}
	switch self.of(byteCount) {
	case self.large:
		<-self.large
	default:
		select {
		case <-self.small:
		default:
			<-self.large
		}
	}
}

// The memory that the messages with a place may have.
func (self *PlatformTransportSettings) sendPlacesByteCount() ByteCount {
	return addReceiveQueueByteCount(self.h1RetainedQueueByteCount(0), smallSendPlaceCount*platformH1QueueSlotByteCount)
}

// The place that a lane has for its next message, with a buffer of up to this size, before
// it writes it. The zero value is none. Only the lane uses it.
type heldSendPlace struct {
	places    *sendPlaces
	byteCount ByteCount
}

func (self *heldSendPlace) place() chan struct{} {
	return self.places.of(self.byteCount)
}

// Whether the lane has the wanted place now, instead of the one it had.
func (self *heldSendPlace) take(wanted heldSendPlace) bool {
	if self.place() != wanted.place() {
		self.release()
		select {
		case wanted.place() <- struct{}{}:
		default:
			return false
		}
	}
	*self = wanted
	return true
}

// The message that is written now has the place, if it is on this connection and large
// enough.
func (self *heldSendPlace) give(places *sendPlaces, byteCount ByteCount) bool {
	if self == nil || self.places != places || self.byteCount < byteCount {
		return false
	}
	*self = heldSendPlace{}
	return true
}

func (self *heldSendPlace) release() {
	if self != nil {
		self.places.release(self.byteCount)
		*self = heldSendPlace{}
	}
}
