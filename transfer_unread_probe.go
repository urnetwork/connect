package connect

import (
	"time"
)

// A message that the peer could not open goes again before its own timer.
//
// A peer can hold this side's identity proof and still lack what it judges the proof by: this side's key, or the listing of
// it, which it asks the platform for. What comes sealed meanwhile it drops, and its nack owes it a reseal, taken once it seals
// under the epoch (peerEncryptionSession.oweResealForNack). But a peer with nothing of its own to send seals only the receipt
// of a wrap that it opened. Each side then waited for the other until the message's own timer, about two seconds.
//
// So while the reseal is owed, the oldest message that the peer may not have read goes again after
// EncryptionSettings.UnreadProbeInterval, then after twice as long each time, until the peer seals, the message is
// acknowledged, or its own timer is as soon. The peer's first seal then brings the others (SendSequence.resealUnreadable). A
// sequence does this at most once for each established epoch, so repeated or forged nacks cost no more copies.
type unreadProbe struct {
	// the seal generation of the epoch that the reseal is owed under
	generation uint8
	// the message, zero until the sequence holds one
	messageId Id
	interval  time.Duration
	at        time.Time
}

// The seal generation of the established epoch while this side seals under it and owes the peer, not yet seen sealing under
// it, a reseal under it. Zero otherwise, also for an epoch that the peer said it does not hold.
func (self *peerEncryptionSession) unreadSealGeneration() uint8 {
	if !self.resealOwed.Load() {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	e := self.establishedEpoch
	if e == nil || e.derivedTlsCipher == nil || self.peerSealsEstablished.Load() || self.sealingEpochWithLock() != e ||
		e.derivedTlsCipher.sealGeneration == self.resealOwedPastGeneration {
		return 0
	}
	return e.derivedTlsCipher.sealGeneration
}

// Has each send sequence of the session write its oldest unread message again soon, where a reseal is owed under the
// established epoch. Called where either comes about, outside the session's lock.
func (self *peerEncryptionSession) probeUnread() {
	if self.unreadSealGeneration() == 0 || self.client == nil || self.client.sendBuffer == nil {
		return
	}
	for _, sequence := range self.client.sendBuffer.sessionSequences(self) {
		sequence.unreadProbeRequested.Store(true)
		if sequence.ackWindow != nil {
			sequence.ackWindow.Wake()
		}
	}
}

// Sets when the oldest unread message goes again (unreadProbe). Runs on the send worker on each pass, before the resends.
func (self *SendSequence) probeUnread(at time.Time) {
	if self.unreadProbeRequested.Swap(false) && self.session != nil && self.session.settings != nil {
		interval := self.session.settings.UnreadProbeInterval
		generation := self.session.unreadSealGeneration()
		if 0 < interval && generation != 0 && generation != self.unreadProbedGeneration {
			self.unreadProbedGeneration = generation
			self.unreadProbe = &unreadProbe{generation: generation, interval: interval}
		}
	}
	probe := self.unreadProbe
	if probe == nil {
		return
	}
	if self.session.unreadSealGeneration() != probe.generation {
		self.unreadProbe = nil
		return
	}
	var oldest *sendItem
	for _, item := range self.sendItems {
		// the peer reads what went in plaintext; one that was refused for want of a key never went at all
		if item != nil && !item.selectiveAcked && (item.sealGeneration != 0 || !item.readable) {
			oldest = item
			break
		}
	}
	if oldest == nil {
		return
	}
	if probe.messageId == (Id{}) {
		probe.messageId = oldest.messageId
		probe.at = at.Add(probe.interval)
	}
	if probe.messageId != oldest.messageId || self.resendIntervalForItem(oldest, 1) <= probe.interval {
		self.unreadProbe = nil
		return
	}
	due := probe.at
	if !at.Before(due) {
		due = at
		probe.interval *= 2
		probe.at = at.Add(probe.interval)
	}
	if oldest.resendTime.After(due) && self.setResendTimeIfRetained(oldest, due) {
		oldest.recoveryKind = sendRecoveryResealed
	}
}
