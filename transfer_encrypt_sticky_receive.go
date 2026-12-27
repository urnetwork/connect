package connect

import "time"

// The receive gate of `EncryptionSettings.StickyRequired` (C16).
//
// This side seals before it can know that the peer has. What the peer wrote in
// plaintext until its own seal is then still on its way, up to a round trip of
// it, and a gate that closed at this side's seal would acknowledge and discard
// it: a peer that sends at a steady rate lost everything it had in flight
// (transfer_encrypt_sticky_receive_test.go has the numbers). So the gate closes
// at the peer's first sealed frame, and at the latest
// `EncryptionSettings.StickyRequiredReceiveTimeout` after this side's seal:
//
//	in order   A receive sequence refuses plaintext from the first sealed frame
//	           it delivered. The peer numbers its frames as it writes them, so
//	           whatever comes after that one in plaintext was not in flight.
//	new        A sequence that starts once the peer has shown that it seals
//	           refuses plaintext from its first frame.
//	unordered  A frame that asks for no acknowledgement has no place in that
//	           order, so a sealed one closes the gate for its kind alone.
//	bound      A peer that never shows that it seals wins the time of the bound,
//	           once: a reset and another seal inside the latch start none.
//
// Only what this side receives waits. What it sends is held to the latch from
// its own seal. A plaintext frame that passes carries no verified key
// (`ReceiveSequence.verifiedClientKeyFor`), so a host that asks for a sealed
// flow refuses it as it did before.

// Whether StickyRequired and ExposeVerifiedPeerClientKey act now.
func (self *EncryptionSettings) verifiedHost() bool {
	return self.StickyRequiredWhile == nil || self.StickyRequiredWhile.Load()
}

// The latch began, at a seal of this side's.
func (self *stickyRequiredPeer) beginReceive() {
	now := time.Now()
	self.sealTime.Store(&now)
	self.peerSealed.Store(false)
}

// Whether plaintext application frames of a latched peer are refused, where
// sealed says whether the sequence that asks has seen the peer seal.
func (self *stickyRequiredPeer) receiveLatched(sealed bool, timeout time.Duration) bool {
	if sealed || timeout <= 0 {
		return true
	}
	sealTime := self.sealTime.Load()
	return sealTime == nil || timeout <= time.Since(*sealTime)
}

// Whether the peer has shown that it seals, for a sequence that starts now.
func (self *peerEncryptionSession) peerHasSealed() bool {
	return self.stickyRequired != nil && self.stickyRequired.peerSealed.Load()
}

// A sealed frame of the peer's was delivered.
func (self *peerEncryptionSession) notePeerSealed() {
	if self.stickyRequired != nil {
		self.stickyRequired.peerSealed.Store(true)
	}
}

// Whether the receive gate refuses a plaintext application frame, where sealed
// says whether the sequence that asks has seen the peer seal.
func (self *peerEncryptionSession) refusesPlaintext(sealed bool) bool {
	if self.settings != nil && self.settings.Mode == EncryptionModeRequired {
		return true
	}
	if self.stickyRequired == nil || !self.stickyRequired.latched() {
		return false
	}
	timeout := self.settings.StickyRequiredReceiveTimeout
	if timeout == 0 {
		timeout = self.settings.TlsTimeout
	}
	return self.stickyRequired.receiveLatched(sealed, timeout)
}

// Whether the gate refuses item's plaintext application frames, and the note
// that the peer seals where item came sealed. Only the receive worker calls it.
func (self *ReceiveSequence) refusesPlaintextItem(item *receiveItem) bool {
	if !item.unwrapped {
		if item.ack {
			if !self.peerSealedInOrder {
				self.peerSealedInOrder = true
				self.session.notePeerSealed()
			}
		} else if !self.peerSealedUnordered {
			self.peerSealedUnordered = true
			self.session.notePeerSealed()
		}
		return false
	}
	return self.session.refusesPlaintext(self.peerSealedInOrder || !item.ack && self.peerSealedUnordered)
}
