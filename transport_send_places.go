package connect

// The length of a small message at most.
const smallSendPlaceByteCount = platformH1QueueSlotByteCount - MessagePoolMetaByteCount

// The places of a connection's send queue. A message has one from when it comes in until
// the connection has written it. A large message and the small ones have places of their
// own, so that neither keeps the other out. A writer waits for a place by sending on the
// channel, which serves the one that has waited longest.
type sendPlaces struct {
	large chan struct{}
	small chan struct{}
}

func newSendPlaces(smallCount int) *sendPlaces {
	return &sendPlaces{large: make(chan struct{}, 1), small: make(chan struct{}, smallCount)}
}

// A queue that always has room for a message with a place.
func (self *sendPlaces) newQueue() chan []byte {
	return make(chan []byte, cap(self.large)+cap(self.small))
}

// The places for a message of this length. Nil when the route has none.
func (self *sendPlaces) of(byteCount ByteCount) chan struct{} {
	if self == nil {
		return nil
	}
	if smallSendPlaceByteCount < byteCount {
		return self.large
	}
	return self.small
}

// The connection has written a message of this length, or dropped it. One that came without
// a place leaves none.
func (self *sendPlaces) release(byteCount ByteCount) {
	select {
	case <-self.of(byteCount):
	default:
	}
}

func (self *sendPlaces) releaseMessage(message []byte) {
	self.release(ByteCount(len(message)))
}

// How many small messages have a place in a connection's send queue, beside a large one.
// Each more lets the messages of many senders wait less beside a large one, and leaves a
// large one less of the line.
func (self *PlatformTransportSettings) smallSendPlaceCount() int {
	return memoryTargetScaledCount(self.memoryTarget, 16, 8) - 1
}

// The memory that the messages with a place may have.
func (self *PlatformTransportSettings) sendPlacesByteCount() ByteCount {
	return addReceiveQueueByteCount(self.h1RetainedQueueByteCount(0), ByteCount(self.smallSendPlaceCount())*platformH1QueueSlotByteCount)
}
