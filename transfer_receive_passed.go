// The handshake of a peer whose Pack comes after the worker went past its number.
//
// A Pack that says it is the head takes the worker to its number: its sender has everything before it acknowledged. Of a
// peer that must seal, only a sealed Pack says that. After one in plaintext the peer may still send handshake controls under
// the numbers up to that one, which come in plaintext too, and wait for the answer. So the worker reads the controls of such
// a Pack also when it is past its number.
//
//	once      A Pack is read once, in its order or late: the worker knows it by its message id, also one that it read
//	          before the peer had to seal. A further copy only has its receipt again.
//	workers   What was read is kept with the sequence's lane, for the workers that take the sequence up again. The message
//	          id says that a Pack was read, not its number: a later worker reads one that none before it read, once, and
//	          none that one before it read.
//	controls  Nothing else of the Pack is taken. A message in plaintext is not delivered from such a peer in any order.
//	contract  The Pack counts against the contract as in its order. Where it has no room there, it counts against the
//	          one that it brings itself, which the worker opens for it but does not go over to. Where it brings none that
//	          stands, it stays unread and has no receipt, one that it had while it was held is taken back, and its
//	          sender's next copy asks again.
//	session   A ClientHello of an attempt before the one the session has, or before the one that serves, is dropped
//	          (deliverAttemptHandshake), and a control that names no attempt is not read: only its order says what it
//	          belongs to.
//	bound     A sequence remembers ReceiveBufferSettings.ReadControlPackCount of the Packs that were read, the last ones.
//	          Under the numbers up to one that it had no room for, a later worker takes the number for the Pack. With a
//	          sealed head it forgets those before it, for the sender itself says there that nothing before it is to come.
//
// The number that the worker delivers next stays as it is, and so does what its receipts say.

package connect

import (
	"crypto/sha256"
	"slices"
	"sync"

	"github.com/urnetwork/connect/protocol"
)

func isEncryptedControlFrame(frame *protocol.Frame) bool {
	return frame != nil && frame.MessageType == protocol.MessageType_TransferEncryptedControl
}

func encryptedControlFrames(frames []*protocol.Frame) []*protocol.Frame {
	controls := []*protocol.Frame{}
	for _, frame := range frames {
		if isEncryptedControlFrame(frame) {
			controls = append(controls, frame)
		}
	}
	return controls
}

// A Pack in plaintext whose handshake controls were read.
type readControlPack struct {
	messageId      Id
	sequenceNumber uint64
}

// The Packs of a sequence whose handshake controls its workers read.
type readControlPacks struct {
	stateLock sync.Mutex
	// the last ones, in the order in which they were read
	packs []readControlPack
	// the number of the last sealed head, below which none is to come any more
	sealedHead uint64
	// the number after the greatest one that is no longer among packs for want of room
	forgottenFloor uint64
}

// Adds a Pack that is read now, and forgets the first ones over the bound.
func (self *readControlPacks) note(messageId Id, sequenceNumber uint64, bound int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.packs = append(self.packs, readControlPack{messageId: messageId, sequenceNumber: sequenceNumber})
	if over := len(self.packs) - bound; 0 < over {
		for _, pack := range self.packs[:over] {
			self.forgottenFloor = max(self.forgottenFloor, pack.sequenceNumber+1)
		}
		self.packs = slices.Delete(self.packs, 0, over)
	}
}

// Notes a sealed head. A later worker can meet one again that is before others, and before Packs that were read since.
func (self *readControlPacks) noteSealedHead(sequenceNumber uint64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.sealedHead = max(self.sealedHead, sequenceNumber)
	self.packs = slices.DeleteFunc(self.packs, func(pack readControlPack) bool { return pack.sequenceNumber < sequenceNumber })
}

func (self *readControlPacks) has(messageId Id) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.ContainsFunc(self.packs, func(pack readControlPack) bool { return pack.messageId == messageId })
}

// Whether a Pack whose number was passed is not to be read: it was read, or the sender has none left there. With
// earlierWorker, a worker before the one that asks took a Pack under the number, and what is forgotten counts as read.
func (self *readControlPacks) settled(messageId Id, sequenceNumber uint64, earlierWorker bool) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return sequenceNumber < self.sealedHead || earlierWorker && sequenceNumber < self.forgottenFloor ||
		slices.ContainsFunc(self.packs, func(pack readControlPack) bool { return pack.messageId == messageId })
}

// What the workers of the sequence read, this one's own where no buffer opened it.
func (self *ReceiveSequence) readControls() *readControlPacks {
	if self.laneSequence != nil {
		return &self.laneSequence.readControls
	}
	return &self.ownReadControls
}

// Whether the worker reads the handshake controls of a Pack in plaintext that comes late.
func (self *ReceiveSequence) readsPassedControls() bool {
	return self.session != nil && self.session.RequireEncryption() && 0 < self.receiveBufferSettings.ReadControlPackCount
}

// The frames that an item delivered in its order still has for this side, and whether a worker before this one went past its
// number. Of such an item only the handshake controls are left, where no worker has read that Pack.
func (self *ReceiveSequence) framesInOrder(item *receiveItem) (frames []*protocol.Frame, passed bool) {
	if self.deliveredEarlier(item) {
		if self.passedControlsUnread(item) {
			return encryptedControlFrames(item.frames), true
		}
		if !item.unwrapped && self.sealedBefore <= item.sequenceNumber && !self.listedBefore.has(item.sequenceNumber) {
			// the workers before went past the number without a sealed Pack, and no receipt has said so yet
			self.notePlaintextNumbers(item.sequenceNumber, item.sequenceNumber+1)
		}
		return nil, true
	}
	if item.unwrapped && item.ack && item.sequenceNumber < self.deliveredBefore && self.readControls().has(item.messageId) {
		// the numbers that the worker before delivered last do not reach back to it
		return nil, false
	}
	return item.frames, false
}

// Notes an item that is delivered in its order, for the ones that come later: the controls in frames, what the item still
// has, are read now, and before a sealed head no more are to come.
func (self *ReceiveSequence) noteControlsInOrder(item *receiveItem, frames []*protocol.Frame) {
	if !item.unwrapped {
		if item.head {
			self.readControls().noteSealedHead(item.sequenceNumber)
		}
		return
	}
	// Whether the peer must seal is not asked: a handshake that is read now may be what makes it so, and a copy of the Pack
	// comes after that.
	if self.session != nil && slices.ContainsFunc(frames, isEncryptedControlFrame) {
		self.noteControlsRead(item)
	}
}

// Remembers that the Pack of an item was read.
func (self *ReceiveSequence) noteControlsRead(item *receiveItem) {
	if bound := self.receiveBufferSettings.ReadControlPackCount; 0 < bound {
		self.readControls().note(item.messageId, item.sequenceNumber, bound)
	}
}

// Whether the handshake controls of an item, whose number this worker or one before it is past, are to be read now.
func (self *ReceiveSequence) passedControlsUnread(item *receiveItem) bool {
	return item.unwrapped && item.ack && self.readsPassedControls() &&
		!self.readControls().settled(item.messageId, item.sequenceNumber, self.deliveredEarlier(item))
}

// Reads the handshake controls of an item whose number the worker is past, unless it or a worker before it has read that
// Pack. Answers whether the caller sends the receipt: not for controls that the contract has no room for, which are still to
// be read.
func (self *ReceiveSequence) receivePassedControls(item *receiveItem) bool {
	if !self.passedControlsUnread(item) {
		return true
	}
	controls := encryptedControlFrames(item.frames)
	if len(controls) == 0 {
		return true
	}
	if !self.updateContract(item) && !(self.openPassedContract(item) && self.updateContract(item)) {
		return false
	}
	if item.contractId != nil {
		if contract := self.openReceiveContracts[*item.contractId]; contract != nil {
			contract.ack(item.messageByteCount)
		}
	}
	self.noteControlsRead(item)
	self.deliverEncryptedControlFrames(controls, item.sequenceNumber, true)
	return true
}

// Opens the contract that an item brings whose number the worker is past, and puts the item under it. The worker's own stays
// the one that the Packs after it count against. A contract that does not stand leaves the item unread and is no reason to end
// the sequence, which goes on from a later Pack.
func (self *ReceiveSequence) openPassedContract(item *receiveItem) bool {
	if item.contractFrame == nil || item.contractAhead {
		return false
	}
	var contract protocol.Contract
	if err := ProtoUnmarshal(item.contractFrame.MessageBytes, &contract); err != nil {
		return false
	}
	verified, _, _ := self.client.ContractManager().verifyProvided(contract.StoredContractHmac, contract.StoredContractBytes, contract.ProvideMode)
	if !verified {
		return false
	}
	passed, err := newSequenceContract(self.log, "r", &contract, self.receiveBufferSettings.MinMessageByteCount, 1.0)
	if err != nil || passed.path.SourceId != self.source.SourceId || passed.path.DestinationId != self.client.ClientId() {
		return false
	}
	passed.verifiedReceiveProof = sha256.Sum256(item.contractFrame.MessageBytes)
	passed.verifiedReceiveProofSet = true
	if err := self.registerContractAhead(passed); err != nil {
		return false
	}
	item.contractId = &passed.contractId
	return true
}

// Whether the attempt is under way or came about, so that one before it is given up. Caller holds the session's stateLock.
func (self *tlsHandshakeEpoch) standsWithLock() bool {
	return self != nil && self.handshakeErr == nil && !self.identityFailed && self.ctx.Err() == nil
}
