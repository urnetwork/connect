// A new contract with a peer whose current one the platform may no longer know.
//
// The platform forwards a pair's messages while its packet path holds evidence
// of an open contract between the two, and that evidence is soft state: when it
// is lost, every message of the pair is dropped without a word, whatever the
// contract still allows, until a new contract of the pair is created
// (CODESTYLE.md, contract-hole keys). A sequence asks for a new contract when
// its own runs out, or when it is made again, which is after AckTimeout of
// silence. A caller that gives a silent peer up sooner asks here.

package connect

// Asks the platform for one new contract with destinationId, of the class of a
// live send sequence toward it, whatever that sequence still holds. The
// sequence keeps its contract, and what it has unacknowledged goes again on its
// ordinary schedule, at most MaxResendInterval apart; the new contract waits in
// its queue as the next one. One contract is enough for both directions.
//
// False when nothing was asked: no sequence to the destination is live, the
// destination takes no contract, or the contract manager holds requests back
// (createContract). Does no I/O of its own and never waits for the answer.
func (self *Client) RenewContract(destinationId Id) bool {
	return self.sendBuffer.renewContract(destinationId)
}

func (self *SendBuffer) renewContract(destinationId Id) bool {
	contractManager := self.client.ContractManager()
	if contractManager.SendNoContract(destinationId) {
		return false
	}
	sendSequence := func() *SendSequence {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		var renewed *SendSequence
		for id, sequence := range self.sendSequences {
			if id.Destination != destinationId {
				continue
			}
			if renewed == nil || renewContractBefore(sequence, renewed) {
				renewed = sequence
			}
		}
		return renewed
	}()
	if sendSequence == nil {
		return false
	}
	return contractManager.createContract(
		sendSequence.contractMetadata().key,
		// the smallest of the size ramp: it stands for the pair, and carries
		// little more than what the current contract has no room for
		0,
		ByteCount(float32(self.sendBufferSettings.MinMessageByteCount)/self.sendBufferSettings.ContractFillFraction),
	)
}

// Which of two sequences to one peer a contract is renewed for: one whose
// contract this client opens, since a companion's needs one of the peer's to
// stand beside, and then the lowest lane.
func renewContractBefore(sequence *SendSequence, other *SendSequence) bool {
	if sequence.companionContract != other.companionContract {
		return !sequence.companionContract
	}
	return sequence.logicalLane < other.logicalLane
}
