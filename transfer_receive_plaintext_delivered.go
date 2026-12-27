// The messages that reached the application in plaintext and may come once more sealed. With
// EncryptionSettings.StickyRequired a peer writes in plaintext until the two seal. What it has no receipt for by then goes
// again sealed, as the same message under the same number. From a peer that must seal, a number that came in plaintext says
// nothing of the sealed Packs (ReceiveSequence.numberStands), so a worker that takes the sequence up again knows by the
// message itself that the application has it.
//
//	once     A sealed copy of a message that reached the application in plaintext is acknowledged and not delivered again.
//	same     It is a copy where the number, the message id and the frames are the same. Any other sealed Pack is delivered
//	         before it is acknowledged.
//	reached  A message counts once the worker that handed it over delivered it in its order (ReceiveSequence.noteDelivered)
//	         with all its frames, not while it is on its way to the application. One that the application refused, or that
//	         its worker did not see through, goes with that worker, whatever another one receives under its number.
//	bound    A sequence remembers ReceiveBufferSettings.PlaintextDeliveredPackCount messages, the last ones, each for
//	         PlaintextDeliveredTimeout, and none that a sealed Pack delivered after it already speaks for.

package connect

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sync"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// One message in plaintext that was handed to the application.
type plaintextDelivery struct {
	messageId      Id
	sequenceNumber uint64
	framesDigest   [sha256.Size]byte
	offerTime      time.Time
}

// Messages in plaintext in the order in which they were handed over: those a worker has on their way to the application, or
// those a sequence remembers that it has. The workers of the sequence write the latter, also one that has ended.
type plaintextDeliveries struct {
	stateLock  sync.Mutex
	deliveries []plaintextDelivery
}

// Adds a message in place of one before it with its number or its id, and keeps the last count of them, at least one, that
// are not older than timeout.
func (self *plaintextDeliveries) add(delivery plaintextDelivery, count int, timeout time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.deliveries = slices.DeleteFunc(self.deliveries, func(before plaintextDelivery) bool {
		return before.sequenceNumber == delivery.sequenceNumber || before.messageId == delivery.messageId ||
			timeout < delivery.offerTime.Sub(before.offerTime)
	})
	if over := len(self.deliveries) + 1 - count; 0 < over {
		self.deliveries = slices.Delete(self.deliveries, 0, over)
	}
	self.deliveries = append(self.deliveries, delivery)
}

// Removes the messages numbered from first to last and answers them.
func (self *plaintextDeliveries) take(first uint64, last uint64) []plaintextDelivery {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var taken []plaintextDelivery
	self.deliveries = slices.DeleteFunc(self.deliveries, func(delivery plaintextDelivery) bool {
		if delivery.sequenceNumber < first || last < delivery.sequenceNumber {
			return false
		}
		taken = append(taken, delivery)
		return true
	})
	return taken
}

// The digest of the frames of the message that the application has under that number and id, false for none that is not older
// than timeout.
func (self *plaintextDeliveries) find(sequenceNumber uint64, messageId Id, timeout time.Duration) (framesDigest [sha256.Size]byte, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for i := range self.deliveries {
		delivery := &self.deliveries[i]
		if delivery.sequenceNumber == sequenceNumber && delivery.messageId == messageId {
			return delivery.framesDigest, time.Since(delivery.offerTime) <= timeout
		}
	}
	return framesDigest, false
}

// What tells the frames that a Pack has for the application from any others, and how many they are.
func applicationFramesDigest(frames []*protocol.Frame) (framesDigest [sha256.Size]byte, count int) {
	hash := sha256.New()
	for _, frame := range frames {
		if frame == nil || isEncryptedControlFrame(frame) {
			continue
		}
		count++
		var header [17]byte
		binary.BigEndian.PutUint64(header[:8], uint64(frame.MessageType))
		binary.BigEndian.PutUint64(header[8:16], uint64(len(frame.MessageBytes)))
		if frame.Raw {
			header[16] = 1
		}
		hash.Write(header[:])
		hash.Write(frame.MessageBytes)
	}
	hash.Sum(framesDigest[:0])
	return framesDigest, count
}

// Remembers the message of an item in plaintext before the application gets it, from a peer that may have to seal later on.
// One that the application gets only in part is not remembered.
func (self *ReceiveSequence) offerPlaintext(item *receiveItem) {
	settings := self.receiveBufferSettings
	if !item.unwrapped || !item.ack || item.deliverFrameCount <= 1 || self.laneSequence == nil ||
		self.session == nil || self.session.stickyRequired == nil ||
		settings.PlaintextDeliveredPackCount <= 0 || settings.PlaintextDeliveredTimeout <= 0 {
		return
	}
	framesDigest, count := applicationFramesDigest(item.frames)
	if count != int(item.deliverFrameCount)-1 {
		return
	}
	self.plaintextOffered.add(plaintextDelivery{
		messageId:      item.messageId,
		sequenceNumber: item.sequenceNumber,
		framesDigest:   framesDigest,
		offerTime:      time.Now(),
	}, settings.PlaintextDeliveredPackCount, settings.PlaintextDeliveredTimeout)
}

// Keeps with the lane, for the workers after this one, the messages numbered from first to last that this worker handed over
// in plaintext and the application now has.
func (self *ReceiveSequence) keepPlaintextDelivered(first uint64, last uint64) {
	settings := self.receiveBufferSettings
	for _, delivery := range self.plaintextOffered.take(first, last) {
		self.laneSequence.plaintextDelivered.add(delivery, settings.PlaintextDeliveredPackCount, settings.PlaintextDeliveredTimeout)
	}
}

// Whether the application has the message of a sealed item from a Pack that came in plaintext.
func (self *ReceiveSequence) deliveredInPlaintext(item *receiveItem) bool {
	if item.unwrapped || self.laneSequence == nil {
		return false
	}
	delivered, ok := self.laneSequence.plaintextDelivered.find(item.sequenceNumber, item.messageId, self.receiveBufferSettings.PlaintextDeliveredTimeout)
	if !ok {
		return false
	}
	framesDigest, _ := applicationFramesDigest(item.frames)
	return framesDigest == delivered
}
