// The announcement of a sender's next contract can arrive while an earlier Pack
// is still missing. Its contract is read then, so that Packs sent for early
// delivery on that contract need not wait for the missing one. The contract
// becomes current at the same place in the stream as before.
package connect

import "errors"

var errReceiveContractVerification = errors.New("Contract verification failed.")
var errReceiveContractPath = errors.New("Contract path does not match receive path.")

// Whether the session takes the contents of a Pack for the application before
// its turn.
func (self *ReceiveSequence) sessionAdmitsEarly(item *receiveItem) bool {
	return self.session == nil || !(item.unwrapped && self.session.RequireEncryption()) && self.session.admitInboundApplication()
}

// Reads the contract of an announcement that a missing Pack keeps from its
// turn. At most one such contract waits at a time: a sender announces the next
// only after it has switched to this one. A contract that fails a check is left
// to the announcement's turn, which gives the verdict on it.
func (self *ReceiveSequence) readAnnouncedContract(item *receiveItem) {
	if !item.contractAhead || item.contractFrame == nil || self.receiveContract == nil ||
		item.sequenceNumber <= self.nextSequenceNumber || self.earlyContractWaits() || !self.sessionAdmitsEarly(item) {
		return
	}
	_, contract, err := self.verifyReceiveContract(item.contractFrame)
	if err != nil || self.openReceiveContracts[contract.contractId] != nil {
		return
	}
	if err := self.registerContractAhead(contract); err != nil {
		return
	}
	self.earlyContractId = contract.contractId
	self.earlyContractNumber = item.sequenceNumber
}

// Whether a contract was read early and its announcement's turn is still to come.
func (self *ReceiveSequence) earlyContractWaits() bool {
	return self.earlyContractId != (Id{}) && self.nextSequenceNumber <= self.earlyContractNumber
}

// Reports an announced contract at the sequence's exit, and returns whether it
// did. Its sender may already send on it, and goes on with it in this client's
// next sequence. So its use is a checkpoint, like the current contract's: a
// final would end the contract for both. A contract that was read early and has
// no use has nothing to report, as if it had not been read.
func (self *ReceiveSequence) exitAnnouncedContract(contract *sequenceContract) bool {
	if !contract.announced {
		return false
	}
	if contract.ackedByteCount == 0 && contract.unackedByteCount == 0 {
		if !self.earlyContractWaits() || self.earlyContractId != contract.contractId {
			return false
		}
		self.client.ContractManager().closeContractStats(contract.contractId)
		return true
	}
	self.client.ContractManager().CheckpointContract(
		contract.contractId,
		contract.ackedByteCount,
		contract.unackedByteCount,
	)
	return true
}
