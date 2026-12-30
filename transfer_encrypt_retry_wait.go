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

// How an attempt ends that its peer never answered, or not to its end, though another session verified the peer meanwhile
// (`awaitAnswer`).
type tlsHandshakeUnansweredError struct{}

func (self *tlsHandshakeUnansweredError) Error() string {
	return "the peer verified in another session and left this handshake unanswered"
}

// Waits for the end of the attempt e, and says whether it was TlsTimeout that ended the wait.
//
// A peer that restarted after it acknowledged an initiator's ClientHello has nothing of the attempt, and nothing sends it
// again. The new process shows itself as another session with it verifies. An attempt that is still unanswered a while after
// both (`answerWait`) is given up then, and the next one follows at once (`awaitWordWithLock`): under `EncryptionModeRequired`
// every message to that peer waits for it. So is one that the peer answered, and that lacks the peer's identity proof: a peer
// that is there sends it again by itself. A ClientHello with no acknowledgement still goes again too, to whichever process is
// there.
func (self *peerEncryptionSession) awaitAnswer(e *tlsHandshakeEpoch) (timedOut bool) {
	timeout := time.After(self.settings.TlsTimeout)
	peerVerified := e.peerVerified
	wait := self.answerWait()
	var look <-chan time.Time
	acknowledged, answered := false, false
	for {
		select {
		case <-e.ctx.Done():
			return false
		case <-e.establishmentDone:
			return false
		case <-timeout:
			return true
		case <-peerVerified:
			peerVerified = nil
		case <-look:
			if acknowledged {
				if self.settings.beforeGivingUpForTest != nil {
					self.settings.beforeGivingUpForTest(self.peerId, self.role)
				}
				// an attempt that has its answer by now goes on, and so does this wait
				self.completeHandshake(e, &tlsHandshakeUnansweredError{})
			}
			if answered {
				self.endWithoutProof(e, &tlsHandshakeUnansweredError{})
			}
		}
		acknowledged, answered = e.helloAcknowledged.Load(), isClosed(e.handshakeDone)
		if wait < self.settings.TlsTimeout {
			look = time.After(wait)
		}
	}
}

// How long the current attempt may lack an answer once the peer has acknowledged it and verified elsewhere: a sixteenth of
// TlsTimeout, and twice as long after each attempt in a row that was given up. A peer that restarted answers the next one.
// One that only takes its time, and that verifies elsewhere again and again meanwhile, loses the first few attempts and not
// every one. The fifth in a row has all of TlsTimeout, so a peer that never answers here is told as a failure then.
func (self *peerEncryptionSession) answerWait() time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.settings.TlsTimeout / 16 << min(self.unansweredAttemptCount, 4)
}

// How the attempt e ends that TlsTimeout cut off. An answer that its initiator never took up is no failure where another session
// verified the peer meanwhile: the initiator's process ended, and a new one of the peer has nothing of the attempt. No message
// waits for a responder's handshake. An initiator that is there and has lost the answer tells of it itself.
func (self *peerEncryptionSession) handshakeTimeoutError(e *tlsHandshakeEpoch) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.role == sequenceTlsRoleServer && self.epoch == e && self.verifiedInAttempt {
		return &tlsHandshakeUnansweredError{}
	}
	return &tlsHandshakeTimeoutError{timeout: self.settings.TlsTimeout}
}

// Whether e is an initial attempt of an initiator that no server flight has reached yet. Caller holds stateLock.
func (self *peerEncryptionSession) unansweredWithLock(e *tlsHandshakeEpoch) bool {
	return self.role == sequenceTlsRoleClient && self.epoch == e && self.establishedEpoch == nil && len(e.serverFlightDigests) == 0
}

// Whether e is an initial attempt of an initiator that completed TLS and has nothing of the peer's identity proof. Caller holds
// stateLock.
func (self *peerEncryptionSession) unprovenWithLock(e *tlsHandshakeEpoch) bool {
	return self.role == sequenceTlsRoleClient && self.epoch == e && self.establishedEpoch == nil &&
		isClosed(e.handshakeDone) && e.handshakeErr == nil && len(e.pendingPeerIdentityProof) == 0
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
// that restarted after it took the ClientHello (`awaitAnswer`), so there is nothing to wait for. Caller holds stateLock.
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
// attempt is still open waits for its answer a while longer only (awaitAnswer), and not after it (awaitWordWithLock). A
// responder's open attempt is known for one that may have lost its initiator (handshakeTimeoutError). Called outside the
// manager and session locks.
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
				if verified := other.epoch.peerVerified; verified != nil && !isClosed(verified) {
					close(verified)
				}
			} else if other.failedOnSilence {
				other.endInitialRetryWaitWithLock()
			}
		}()
	}
	for _, other := range self.sessionsForPeerRole(verified.peerId, sequenceTlsRoleServer) {
		if other == verified {
			continue
		}
		other.stateLock.Lock()
		if other.handshakeInFlightLocked() {
			other.verifiedInAttempt = true
		}
		other.stateLock.Unlock()
	}
}
