// The answer to a ClientHello reaches an initiator that holds no established epoch from the receive loop, ahead of the ordered
// receive sequence, as the ClientHello reaches such a responder (`optimisticallyDeliverClientHelloForEpoch`).
//
// The answer rides the responder's send sequence. A client restarted in place meets there, before the answer, what the
// responder had sealed for its former process and nobody acknowledged. It cannot open that, and the responder seals it again
// only once the client seals under a new epoch, which needs the answer. In order the handshake would wait on itself until the
// responder's sequence had ended, and then for the client's next attempt.
//
// Only the attempt that the answer names takes it, and each flight once, whichever path brings it first: at most a
// HelloRetryRequest and the ServerHello's flight after it.
package connect

import (
	"bytes"
	"crypto/sha256"
	"slices"
)

// Whether b begins with a TLS handshake record whose first message is a ServerHello, which a HelloRetryRequest is as well.
func isServerHelloRecord(b []byte) bool {
	return 6 <= len(b) && b[0] == 22 && b[5] == 2
}

// What a HelloRetryRequest has in place of a random value (RFC 8446, 4.1.3).
var helloRetryRequestRandom = sha256.Sum256([]byte("HelloRetryRequest"))

// Whether b begins with the ServerHello that a responder's whole flight follows, and is no HelloRetryRequest. An initiator that
// has read that flight is done with its handshake, whatever its version, so the flight may go again. After a HelloRetryRequest
// it still reads, so that one goes once.
func isWholeAnswerRecord(b []byte) bool {
	// the headers of the record and of the message, and the version
	const randomAt = 5 + 4 + 2
	return isServerHelloRecord(b) && randomAt+len(helloRetryRequestRandom) <= len(b) &&
		!bytes.Equal(b[randomAt:randomAt+len(helloRetryRequestRandom)], helloRetryRequestRandom[:])
}

// Feeds the server flight payload to the attempt that epochId names, if it is the current one of an initiator with no
// established epoch. It stood at place. Runs on the receive loop, for named controls alone.
func (self *peerEncryptionSession) optimisticallyDeliverServerFlightForEpoch(payload []byte, epochId Id, place controlPlace) {
	if self.role != sequenceTlsRoleClient || epochId == (Id{}) || !isServerHelloRecord(payload) {
		return
	}
	e := func() *tlsHandshakeEpoch {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		e := self.epoch
		if self.ctx.Err() != nil || self.establishedEpoch != nil || !e.acceptsHandshakeWithLock() || e.transport == nil ||
			e.epochId != epochId || !e.takeServerFlightWithLock(payload, place) {
			return nil
		}
		return e
	}()
	if e != nil {
		// a later reset can retire this epoch, but cannot change which transport receives the bytes
		e.transport.Deliver(payload)
	}
}

// Whether the attempt has yet to be fed the server flight payload, which stood at place and which it then counts as fed.
// Caller holds the session's stateLock.
func (self *tlsHandshakeEpoch) takeServerFlightWithLock(payload []byte, place controlPlace) bool {
	digest := sha256.Sum256(payload)
	if slices.Contains(self.serverFlightDigests, digest) {
		return false
	}
	self.serverFlightDigests = append(self.serverFlightDigests, digest)
	self.peerPlace = place
	return true
}

// Where a control stands among all that its sender wrote: the number of its Pack in one of the sender's sequences. Zero for
// one that came on no sequence.
type controlPlace struct {
	sequenceId     Id
	sequenceNumber uint64
}

// Whether the sender certainly wrote this one first. Of two sequences nothing is known.
func (self controlPlace) before(other controlPlace) bool {
	return self.sequenceId != (Id{}) && self.sequenceId == other.sequenceId && self.sequenceNumber < other.sequenceNumber
}

// Whether the ClientHello of the current attempt, or of the one whose epoch serves, stood at place or after it in the same
// sequence. Caller holds stateLock.
func (self *peerEncryptionSession) answeredPastWithLock(place controlPlace) bool {
	answered := func(e *tlsHandshakeEpoch) bool {
		return e != nil && place.sequenceId != (Id{}) && (place == e.peerPlace || place.before(e.peerPlace))
	}
	return answered(self.epoch) || answered(self.establishedEpoch)
}

// Whether the peer wrote a nack that names nackEpochId, and stood at place, before it wrote its part in the handshake of the
// established epoch. The handshake can overtake such a nack, for the receive loop takes it ahead of its order, and a nack can
// come after the worker went past its number. It says what the peer could read at that time, and nothing of an epoch that the
// peer did not have yet. That one stands, and what the peer lost before was made good as the attempt began.
func (self *peerEncryptionSession) nackPrecedesEpoch(nackEpochId Id, place controlPlace) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	established := self.establishedEpoch
	return established != nil && nackEpochId != established.epochId && place.before(established.peerPlace)
}
