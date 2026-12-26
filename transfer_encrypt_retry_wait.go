// What ends the wait between two initial attempts of a client-role session (`EncryptionSettings.TlsInitialRetryInterval`)
// before its time: a word from the peer, a session with it that verified, or a carrier of this client that came back.
//
// The wait paces attempts at a peer that does not answer. A peer that was out of reach and is back is not such a one: the
// next attempt follows its first sign, since under `EncryptionModeRequired` every message to that peer waits for it.
package connect

import (
	"fmt"
	"time"
)

// How an attempt ends that TlsTimeout cut off: the peer had not answered it.
type tlsHandshakeTimeoutError struct {
	timeout time.Duration
}

func (self *tlsHandshakeTimeoutError) Error() string {
	return fmt.Sprintf("tls handshake timeout after %s", self.timeout)
}

// When the next initial attempt may start: zero for at once. A carrier that came up only after the attempt that found no
// answer had begun says that this client was away for a part of it, and the silence then says nothing of the peer. An
// attempt that the peer answered and that failed keeps its whole wait, or a line that drops every few seconds would ask a
// peer that refuses this client each time it is back. Caller holds stateLock.
func (self *peerEncryptionSession) initialRetryTimeWithLock() time.Time {
	if self.nextInitialHandshakeRetryTime.IsZero() || !self.failedOnSilence || self.client == nil {
		return self.nextInitialHandshakeRetryTime
	}
	routeManager := self.client.RouteManager()
	if routeManager == nil || routeManager.CarrierUpSince().IsZero() || self.failedAttemptCarrierUpCount == routeManager.carrierUpCount.Load() {
		return self.nextInitialHandshakeRetryTime
	}
	return time.Time{}
}

// How often this client's carrier has come up, 0 for a session without a client's routes. The order of two times says it
// only as long as nobody sets the clock.
func (self *peerEncryptionSession) carrierUpCount() uint64 {
	if self.client == nil || self.client.RouteManager() == nil {
		return 0
	}
	return self.client.RouteManager().carrierUpCount.Load()
}

// Closes when this client's carrier next comes or goes. Nil, which never closes, for a session without a client's routes.
func (self *peerEncryptionSession) carrierChange() <-chan struct{} {
	if self.client == nil || self.client.RouteManager() == nil {
		return nil
	}
	_, changed := self.client.RouteManager().ActiveTransportNotify()
	return changed
}

// Ends the wait. Whoever waits to send wakes and starts the attempt, as the next send sequence does where nobody waits.
// Caller holds stateLock.
func (self *peerEncryptionSession) endInitialRetryWaitWithLock() {
	if self.nextInitialHandshakeRetryTime.IsZero() {
		return
	}
	self.nextInitialHandshakeRetryTime = time.Time{}
	self.notifyRequiredCipherChangedWithLock()
}

// An attempt ran out with no answer. The next word of the peer, an acknowledgement or a resend included, says that it is
// there and ends the wait. A peer that speaks and never answers a handshake keeps the whole wait after the one attempt that
// its word started: it acknowledged that ClientHello, and spoke on. One that did not was away again, also where older words of
// it came meanwhile, and its next word counts as the first did, or a second outage would hold it back for minutes. Such
// words start one attempt in TlsTimeout at most.
//
// A peer that another session verified during the attempt is there and answers handshakes. This one it never had, as one
// that restarted after it took the ClientHello, so there is nothing to wait for. Caller holds stateLock.
func (self *peerEncryptionSession) awaitWordWithLock() {
	if self.role != sequenceTlsRoleClient || self.manager == nil || self.nextInitialHandshakeRetryTime.IsZero() {
		return
	}
	self.failedOnSilence = true
	if self.verifiedInAttempt {
		self.endInitialRetryWaitWithLock()
		return
	}
	if !self.heardInAttempt {
		self.wordEndedRetryWait = false
	}
	if !self.wordEndedRetryWait {
		self.manager.awaitPeerWord(self.peerId, time.Time{})
	}
}

// Listens in the current attempt whether the peer speaks and does not answer, once a word of it has ended a wait. It counts
// from half of TlsTimeout on: what the peer said earlier can be the end of what it wrote before it was gone again. Caller
// holds stateLock.
func (self *peerEncryptionSession) listenInAttemptWithLock() {
	self.listenInAttemptFromWithLock(self.epoch.startTime.Add(self.settings.TlsTimeout / 2))
}

// As listenInAttemptWithLock, for a word that comes at from or later. Caller holds stateLock.
func (self *peerEncryptionSession) listenInAttemptFromWithLock(from time.Time) {
	if self.role == sequenceTlsRoleClient && self.manager != nil && self.establishedEpoch == nil && self.wordEndedRetryWait {
		self.manager.awaitPeerWord(self.peerId, from)
	}
}

// A word of the peer arrived while the current attempt was open. It counts once the peer has acknowledged the ClientHello
// before it. The acknowledgement comes in a word of its own, which can be the last one before the peer is gone again, and
// what comes before it says no more. Until then this looks again a sixteenth of TlsTimeout later and not at each frame,
// since a look takes the manager lock. Caller holds stateLock.
func (self *peerEncryptionSession) hearInAttemptWithLock() {
	now := time.Now()
	switch {
	case now.Sub(self.epoch.startTime) < self.settings.TlsTimeout/2:
		// another session's wait ended by it
		self.listenInAttemptWithLock()
	case !self.epoch.helloAcknowledged.Load():
		self.listenInAttemptFromWithLock(now.Add(self.settings.TlsTimeout / 16))
	default:
		self.heardInAttempt = true
	}
}

// Awaits a word of peerId that comes at from or later, zero for the next one. Another session may await one earlier.
func (self *EncryptionSessionManager) awaitPeerWord(peerId Id, from time.Time) {
	for {
		awaited, waiting := self.silentPeers.LoadOrStore(peerId, from)
		if !waiting {
			self.silentPeerCount.Add(1)
			return
		}
		if !from.Before(awaited.(time.Time)) || self.silentPeers.CompareAndSwap(peerId, awaited, from) {
			return
		}
	}
}

// Whether a word of peerId counts now. Then it is awaited no longer.
func (self *EncryptionSessionManager) hearPeerWord(peerId Id) bool {
	from, waiting := self.silentPeers.Load(peerId)
	return waiting && !time.Now().Before(from.(time.Time)) && self.forgetSilentPeer(peerId)
}

// Drops peerId from those whose next word is awaited, and says whether it was one.
func (self *EncryptionSessionManager) forgetSilentPeer(peerId Id) bool {
	_, waiting := self.silentPeers.LoadAndDelete(peerId)
	if waiting {
		self.silentPeerCount.Add(-1)
	}
	return waiting
}

// A session with peerId ended: with the last client-role one goes what its next word would end. Called outside the manager
// and session locks.
func (self *EncryptionSessionManager) forgetSilentPeerWithoutSession(peerId Id) {
	if self.silentPeerCount.Load() != 0 && len(self.sessionsForPeerRole(peerId, sequenceTlsRoleClient)) == 0 {
		self.forgetSilentPeer(peerId)
	}
}

// A frame of the peer arrived. Runs on the receive pump for every frame, which costs one load while no peer is awaited.
// The next attempt starts here, also where nobody waits to send: the peer may just have answered the ClientHello that had
// waited for it, and without another it would hold that handshake open for TlsTimeout, for nobody. Called outside the
// manager and session locks.
func (self *EncryptionSessionManager) notePeerWord(peerId Id) {
	if self == nil || self.silentPeerCount.Load() == 0 || !self.hearPeerWord(peerId) {
		return
	}
	for _, session := range self.sessionsForPeerRole(peerId, sequenceTlsRoleClient) {
		ended := func() bool {
			session.stateLock.Lock()
			defer session.stateLock.Unlock()
			if session.handshakeInFlightLocked() {
				session.hearInAttemptWithLock()
				return false
			}
			if session.wordEndedRetryWait || !session.failedOnSilence {
				return false
			}
			session.wordEndedRetryWait = true
			session.endInitialRetryWaitWithLock()
			return true
		}()
		if ended {
			session.restartHandshake()
		}
	}
}

// A session with the peer has just verified it, so it is there and seals: its other sessions wait no longer, and one whose
// attempt is still open does not wait after it (awaitWordWithLock). Called outside the manager and session locks.
func (self *EncryptionSessionManager) endInitialRetryWaits(verified *peerEncryptionSession) {
	for _, other := range self.sessionsForPeerRole(verified.peerId, sequenceTlsRoleClient) {
		if other == verified {
			continue
		}
		func() {
			other.stateLock.Lock()
			defer other.stateLock.Unlock()
			if other.handshakeInFlightLocked() {
				other.verifiedInAttempt = true
			} else if other.failedOnSilence {
				other.endInitialRetryWaitWithLock()
			}
		}()
	}
}
