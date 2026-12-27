package connect

import (
	"context"
	"testing"
	"time"
)

// A client restarted in place after its clock was put back. An Id opens with the clock's milliseconds, and a receiver
// takes the sequence and the handshake attempt with the greater id for the later one. So everything the restarted
// client opens reads older than what its process before the correction left behind, on a peer that heard that process
// a moment ago, and is heard all the same.

// Makes every Id drawn from now on read ahead of the clock, until the answered function puts the ids back on it, as a
// new process does that starts after its clock was corrected.
func restartClockIdsAhead(t *testing.T, ahead time.Duration) (corrected func()) {
	t.Helper()
	set := func(ms uint64) {
		idGenState.stateLock.Lock()
		defer idGenState.stateLock.Unlock()
		idGenState.ms = ms
	}
	corrected = func() { set(0) }
	t.Cleanup(corrected)
	set(uint64(time.Now().Add(ahead).UnixMilli()))
	return corrected
}

// Has the restarted edge open anew, and the listener answer it, within ReachTimeout of the restart.
func (self *restartFirstStreamPair) requireReachedAfterRestart(startTime time.Time) {
	self.t.Helper()
	deadline := startTime.Add(self.settings.ReachTimeout)
	// a send waits for the session, whose handshake is what the restart may hold
	go self.currentEdge().SendWithTimeout(requiredGateFrame(self.t, "open after the restart"), self.listenerId, func(error) {}, self.settings.StepTimeout)
	open, ok := restartFirstStreamWait(self.listenerGot, "open after the restart", deadline)
	if !ok {
		self.t.Fatalf("the restarted edge's open did not reach the listener within %s", self.settings.ReachTimeout)
	}
	openTime := time.Since(startTime)
	self.listenerSends("answer after the restart", open.key)
	if _, ok := restartFirstStreamWait(self.edgeGot, "answer after the restart", deadline); !ok {
		self.t.Fatalf("the listener's answer did not reach the restarted edge within %s, its open having come after %s",
			self.settings.ReachTimeout, openTime)
	}
	self.t.Logf("the restarted edge's open came after %s and its answer after %s", openTime, time.Since(startTime))
}

// The session was established before the restart, so only the order of the send sequences is in the way.
func TestClientRestartedWithItsClockPutBackReachesItsListener(t *testing.T) {
	settings := defaultRestartFirstStreamTestSettings()
	ctx, cancel := context.WithTimeout(context.Background(), 3*settings.StepTimeout)
	defer cancel()
	corrected := restartClockIdsAhead(t, 2*time.Hour)
	pair := newRestartFirstStreamPair(t, ctx, settings, nil, nil)
	defer pair.close()

	kept, _ := pair.runToRestart()
	corrected()
	startTime := time.Now()
	pair.startEdge(kept)
	pair.requireReachedAfterRestart(startTime)
}

// Runs the pair until the listener answers the edge's first attempt, none of whose answers reaches the edge, and stops
// the edge there: the listener holds that attempt in flight, for TlsTimeout. Answers the identity the edge kept.
func (self *restartFirstStreamPair) runToRestartInHandshake() *restartedResponderIdentity {
	self.t.Helper()
	answered := make(chan struct{}, 1)
	self.setDropTowardEdge(func([]byte) bool {
		if self.listenerAttemptInFlight() {
			select {
			case answered <- struct{}{}:
			default:
			}
		}
		return true
	})
	go self.currentEdge().SendWithTimeout(requiredGateFrame(self.t, "open"), self.listenerId, func(error) {}, self.settings.StepTimeout)
	select {
	case <-answered:
	case <-time.After(self.settings.StepTimeout):
		self.t.Fatal("the listener did not answer the edge's first attempt")
	}
	kept := self.stopEdge()
	if !self.listenerAttemptInFlight() {
		self.t.Fatal("the listener's attempt ended before the restart")
	}
	self.setDropTowardEdge(nil)
	return kept
}

// Whether the listener holds a named attempt of the edge's in flight, and none established.
func (self *restartFirstStreamPair) listenerAttemptInFlight() bool {
	for _, session := range self.listener.EncryptionSessionManager().sessionsForPeerRole(self.edgeId, sequenceTlsRoleServer) {
		inFlight := func() bool {
			session.stateLock.Lock()
			defer session.stateLock.Unlock()
			return session.establishedEpoch == nil && session.epoch != nil && session.epoch.epochId != (Id{}) &&
				session.epoch.clientHelloAnswered && session.epoch.acceptsHandshakeWithLock()
		}()
		if inFlight {
			return true
		}
	}
	return false
}

// The restart came during a handshake, so the listener also holds an attempt in flight that reads newer than the
// restarted client's. The first process's sequence is still its lane's head.
func TestClientRestartedInItsHandshakeWithItsClockPutBackReachesItsListener(t *testing.T) {
	settings := defaultRestartFirstStreamTestSettings()
	ctx, cancel := context.WithTimeout(context.Background(), 3*settings.StepTimeout)
	defer cancel()
	corrected := restartClockIdsAhead(t, 2*time.Hour)
	pair := newRestartFirstStreamPair(t, ctx, settings, nil, nil)
	defer pair.close()

	kept := pair.runToRestartInHandshake()
	corrected()
	startTime := time.Now()
	pair.startEdge(kept)
	pair.requireReachedAfterRestart(startTime)
}

// As above, the first process's sequence having ended at the listener before the restarted client opens one, while the
// attempt that it carried is in flight still.
func TestClientRestartedInItsHandshakeAfterItsSequenceEndedReachesItsListener(t *testing.T) {
	settings := defaultRestartFirstStreamTestSettings()
	ctx, cancel := context.WithTimeout(context.Background(), 3*settings.StepTimeout)
	defer cancel()
	corrected := restartClockIdsAhead(t, 2*time.Hour)
	pair := newRestartFirstStreamPair(t, ctx, settings, func(s *ClientSettings) {
		s.ReceiveBufferSettings.IdleTimeout = 500 * time.Millisecond
	}, nil)
	defer pair.close()

	kept := pair.runToRestartInHandshake()
	for {
		live := func() int {
			pair.listener.receiveBuffer.mutex.Lock()
			defer pair.listener.receiveBuffer.mutex.Unlock()
			return len(pair.listener.receiveBuffer.activeReceiveSequences)
		}()
		if live == 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the first process's sequence did not end")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !pair.listenerAttemptInFlight() {
		t.Fatal("the attempt ended with its sequence")
	}
	corrected()
	startTime := time.Now()
	pair.startEdge(kept)
	pair.requireReachedAfterRestart(startTime)
}
