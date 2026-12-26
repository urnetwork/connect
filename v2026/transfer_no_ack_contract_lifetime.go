package connect

const noAckContractRetired = uint64(1) << 63

// The reservation CAS, not merely loading a snapshot pointer, admits the
// writer. Retirement is linearized against this same word and never reopens
// a contract when its route snapshot is replaced.
func (self *sequenceContract) acquireNoAckWriter() bool {
	for {
		state := self.noAckWriterState.Load()
		if state&noAckContractRetired != 0 || self.expired() {
			return false
		}
		if self.noAckWriterState.CompareAndSwap(state, state+1) {
			// A caller can cross the deadline between loading and reserving.
			// Only a lease admitted before expiry may finish its pending write.
			if self.expired() {
				self.releaseNoAckWriter()
				return false
			}
			return true
		}
	}
}

func (self *sequenceContract) releaseNoAckWriter() {
	self.releaseNoAckWriters(1)
}

func (self *sequenceContract) releaseNoAckWriters(writerCount uint64) {
	self.noAckWriterState.Add(-writerCount)
}

func (self *noAckFastPathSnapshot) notifySettled() {
	// Ordinary accounting still rides the next Run pass. Only a retired
	// contract can have a close/join waiting on this settlement, so normal
	// caller writes do not add an extra scheduler wake per packet.
	if self.contract == nil || self.contract.noAckWriterState.Load()&noAckContractRetired == 0 {
		return
	}
	select {
	case self.settled <- struct{}{}:
	default:
	}
}

// Only Run mutates byte counters and finalizes closes. An accepted caller
// retains its lease until this accounting step, not merely until Write returns.
func (self *SendSequence) applyNoAckFastPathWrites(accounting noAckFastPathAccounting) {
	contract := accounting.snapshot.contract
	if contract == nil {
		return
	}
	accounting.snapshot.appliedByteCount += accounting.effectiveByteCount
	contract.accountWritten(ByteCount(accounting.effectiveByteCount))
	contract.releaseNoAckWriters(accounting.writeCount)
	self.tryCloseRetiredSendContract(contract)
}

func (self *SendSequence) retireSendContract(contract *sequenceContract) {
	contract.noAckWriterState.Or(noAckContractRetired)
	self.tryCloseRetiredSendContract(contract)
}

func (self *SendSequence) tryCloseRetiredSendContract(contract *sequenceContract) {
	state := contract.noAckWriterState.Load()
	if state&noAckContractRetired == 0 {
		return
	}
	if state&^noAckContractRetired != 0 {
		if self.pendingNoAckContractCloses == nil {
			self.pendingNoAckContractCloses = make(map[Id]*sequenceContract)
		}
		self.pendingNoAckContractCloses[contract.contractId] = contract
		return
	}
	delete(self.pendingNoAckContractCloses, contract.contractId)
	if contract.unackedByteCount != contract.abandonedByteCount || self.openSendContracts[contract.contractId] != contract {
		return
	}
	// FILLFRACTION.md. A predecessor kept for its headroom closes once the
	// headroom has done its part: `endNoAckHeadroom` clears it and retires it
	// again, which brings it back here.
	if contract == self.noAckHeadroomContract {
		return
	}
	self.client.ContractManager().CloseContract(contract.contractId, contract.ackedByteCount, contract.unackedByteCount)
	delete(self.openSendContracts, contract.contractId)
}

// Context cancellation stops further ordinary admission before this join.
// Retire every gate first, then drain accepted caller writes/accounting before
// Run emits final contract totals or releases its writer. No caller waits on
// this owner: physical tries are nonblocking, and failures signal settlement.
func (self *SendSequence) joinNoAckContractWriters() {
	for _, contract := range self.openSendContracts {
		self.retireSendContract(contract)
	}
	for {
		self.applyNoAckFastPathAccounting()
		if len(self.pendingNoAckContractCloses) == 0 {
			return
		}
		<-self.noAckFastPathSettled
	}
}
