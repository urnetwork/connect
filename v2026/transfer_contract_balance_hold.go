// The out-of-balance hold of the contract requests a client pays for
// (ContractManagerSettings.OutOfBalanceHoldMin).
//
// From 2026-12-12 a free provider farm grew to about 1,350 clients that open
// contracts to each other, paid from their own network's balance. The escrow
// of its open contracts held its whole daily grant, so the platform answered
// most of its requests InsufficientBalance, up to about 11,000 a minute, each
// a control request the api answered after its client state query and a
// balance proof. Every refused need asked again every 1 to 5 s for its 30 s
// budget, about ten requests a client a minute, none of which could succeed
// until the balance changed.
//
// One hold per client covers the requests it pays for, its non-companion ones:
//   - An InsufficientBalance answer to one of them while no hold runs starts a
//     step: none of them is sent until the step ends.
//   - When the step ends, the next one is the probe and goes alone; the rest
//     wait for its answer. InsufficientBalance starts the next, longer step. A
//     contract ends the hold and its streak. Any other outcome (another
//     refusal, a rate limit, a failed round trip) ends the hold and keeps the
//     streak, so the next InsufficientBalance steps on from it. A probe that
//     goes unanswered for a longest step is replaced by the next request.
//   - A contract granted to any of them, whenever it was asked for, ends the
//     hold and its streak: the balance changed.
//   - An answer to a request admitted before the running step began, or
//     before the hold last ended, starts and steps nothing: it was in flight
//     when that happened and belongs to the round already answered.
//   - A streak whose last step ended more than a longest step before its next
//     InsufficientBalance starts over.
//
// Generations order answers by admission under the manager's mutex, as the
// rate-limit hold's do (noteCreateContractRateLimited): a clock read cannot
// tell a request admitted just before a step began from one admitted just
// after.
//
// Nothing else moves: no sequence, window or transport is closed, no status
// is made up, and each sequence's wait, deadline and failure stay as they
// were. The client's contract status keeps the out-of-balance answer it
// reported until a contract or the probe's next answer.
package connect

import (
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The hold's state, protected by the manager's mutex.
type outOfBalanceHold struct {
	// steps begun in the streak
	count int
	// advanced when a step begins and when the hold ends; a request records it
	// when admitted
	generation uint64
	// a hold runs, from the answer that started it to its end
	held bool
	// the end of the running step, or of the last one once the hold ended
	stepEnd time.Time
	// the running hold's probe is in flight, since probeTime
	probe     bool
	probeTime time.Time
	// keys whose requests the running hold dropped, each counted once
	droppedKeys map[ContractKey]bool
}

// What admission decided for a request the client pays for.
type outOfBalanceAdmission struct {
	generation uint64
	probe      bool
}

// What a request's answer says about the payer's balance.
type outOfBalanceAnswer int

const (
	// nothing: another refusal, a rate limit, a failed round trip or no answer
	outOfBalanceAnswerUndecided outOfBalanceAnswer = iota
	// InsufficientBalance
	outOfBalanceAnswerShort
	// a contract
	outOfBalanceAnswerGranted
)

// Whether the client pays for a request for `contractKey`. The platform
// escrows a companion contract from the network whose forward contract it
// answers, which can be another's.
func outOfBalancePaidByClient(contractKey ContractKey) bool {
	return !contractKey.CompanionContract
}

// Reads a contract request's answer. The frames are the control's, read only
// during its callback.
func createContractBalanceAnswer(resultFrames []*protocol.Frame, err error) outOfBalanceAnswer {
	if err != nil {
		return outOfBalanceAnswerUndecided
	}
	answer := outOfBalanceAnswerUndecided
	for _, frame := range resultFrames {
		if frame.GetMessageType() != protocol.MessageType_TransferCreateContractResult {
			continue
		}
		result := &protocol.CreateContractResult{}
		if ProtoUnmarshal(frame.MessageBytes, result) != nil {
			continue
		}
		if result.Contract != nil {
			return outOfBalanceAnswerGranted
		}
		if result.Error != nil && *result.Error == protocol.ContractError_InsufficientBalance {
			answer = outOfBalanceAnswerShort
		}
	}
	return answer
}

// Decides whether a request the client pays for, for `contractKey`, is sent at
// `now`, and records the decision for its answer. A request sent while the
// hold's step is over is its probe.
func (self *ContractManager) admitOutOfBalanceWithLock(contractKey ContractKey, now time.Time) (outOfBalanceAdmission, bool) {
	hold := &self.outOfBalance
	if !hold.held {
		return outOfBalanceAdmission{generation: hold.generation}, true
	}
	longest := max(self.settings.OutOfBalanceHoldMin, self.settings.OutOfBalanceHoldMax)
	if now.Before(hold.stepEnd) || (hold.probe && now.Before(hold.probeTime.Add(longest))) {
		if !hold.droppedKeys[contractKey] {
			if hold.droppedKeys == nil {
				hold.droppedKeys = map[ContractKey]bool{}
			}
			hold.droppedKeys[contractKey] = true
			self.localStats.OutOfBalanceDropCount += 1
		}
		return outOfBalanceAdmission{}, false
	}
	hold.probe = true
	hold.probeTime = now
	return outOfBalanceAdmission{generation: hold.generation, probe: true}, true
}

// A probe admitted as `admission` sent nothing, so the next request may go.
func (self *ContractManager) withdrawOutOfBalanceProbe(admission outOfBalanceAdmission) {
	if !admission.probe {
		return
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.withdrawOutOfBalanceProbeWithLock(admission)
}

func (self *ContractManager) withdrawOutOfBalanceProbeWithLock(admission outOfBalanceAdmission) {
	hold := &self.outOfBalance
	if admission.probe && hold.probe && hold.generation == admission.generation {
		hold.probe = false
	}
}

// Records the answer at `now` to a request the client pays for, admitted as
// `admission`. Returns the step it started, 0 when it started none.
func (self *ContractManager) noteOutOfBalanceAnswer(admission outOfBalanceAdmission, answer outOfBalanceAnswer, now time.Time) time.Duration {
	if self.settings.OutOfBalanceHoldMin <= 0 {
		return 0
	}
	step := func() time.Duration {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		hold := &self.outOfBalance
		end := func() {
			hold.held = false
			hold.probe = false
			hold.generation += 1
			self.outOfBalanceHoldUntil.Store(nil)
		}
		switch answer {
		case outOfBalanceAnswerGranted:
			hold.count = 0
			if hold.held {
				end()
			}
			return 0
		case outOfBalanceAnswerShort:
			if admission.generation != hold.generation {
				return 0
			}
			longest := max(self.settings.OutOfBalanceHoldMin, self.settings.OutOfBalanceHoldMax)
			if !hold.held && !hold.stepEnd.IsZero() && longest < now.Sub(hold.stepEnd) {
				hold.count = 0
			}
			hold.count += 1
			step := jitterContractRetryWait(
				createContractRateLimitBackoff(
					hold.count,
					self.settings.OutOfBalanceHoldMin,
					self.settings.OutOfBalanceHoldMax,
				),
				self.settings.CreateContractRateLimitJitter,
				self.settings.outOfBalanceRandomForTest,
			)
			if step <= 0 {
				return 0
			}
			hold.held = true
			hold.probe = false
			hold.generation += 1
			hold.stepEnd = now.Add(step)
			hold.droppedKeys = nil
			stepEnd := hold.stepEnd
			self.outOfBalanceHoldUntil.Store(&stepEnd)
			self.localStats.OutOfBalanceHoldCount += 1
			return step
		default:
			if hold.held && admission.probe && admission.generation == hold.generation {
				end()
			}
			return 0
		}
	}()
	if 0 < step {
		if v := self.client.log.V(1); v.Enabled() {
			v.Infof("[contract]out of balance, hold %s\n", step)
		}
	}
	return step
}

// Whether a step of the out-of-balance hold runs at `now`. Lock-free, so a
// send sequence can ask on every write: a step this read misses, admission
// still drops what it lets through, and after the step admission decides the
// probe.
func (self *ContractManager) outOfBalanceHeld(now time.Time) bool {
	if stepEnd := self.outOfBalanceHoldUntil.Load(); stepEnd != nil {
		return now.Before(*stepEnd)
	}
	return false
}
