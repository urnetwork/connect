package connect

// At EncryptionSettings.MaxSessionCount a new peer's session retires the
// least recently active session that no sequence references and that is not
// establishing (EncryptionSessionManager.retireIdleSessionWithLock), so idle
// sessions, which outlive their sequences by IdleTimeout, never keep a new
// peer out; a referenced or establishing session is never retired, and with
// every session in use the new one is refused as before.

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func newEncryptionSessionCapacityClient(t *testing.T, maxSessionCount int) (*Client, *EncryptionSessionManager) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	settings := closeWaitClientSettings()
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.EncryptionSettings.MaxSessionCount = maxSessionCount
	settings.EncryptionSettings.IdleTimeout = 300 * time.Second
	settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(func() {
		cancel()
		client.CloseAndWait(context.Background())
	})
	return client, client.EncryptionSessionManager()
}

func encryptionSessionCapacityCounts(manager *EncryptionSessionManager) (sessionCount int, liveSessionCount int) {
	manager.stateLock.Lock()
	defer manager.stateLock.Unlock()
	return len(manager.sessions), manager.liveSessionCount
}

// Two idle sessions and a referenced one fill a limit of three: the next two
// peers retire the idle sessions oldest first, each retired session's
// supervisor exits without counting itself out twice, and the peer after
// them, with every session referenced, is refused until one is released.
func TestEncryptionSessionLimitRetiresLeastRecentlyActiveIdleSession(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		_, manager := newEncryptionSessionCapacityClient(t, 3)
		oldest, older, held := NewId(), NewId(), NewId()
		sessions := map[Id]*peerEncryptionSession{}
		for _, peer := range []Id{oldest, older, held} {
			session := manager.Acquire(peer, sequenceTlsRoleServer, false)
			if session == nil {
				t.Fatalf("session for peer %s refused under the limit", peer)
			}
			sessions[peer] = session
		}
		sessions[oldest].Release()
		time.Sleep(time.Second)
		sessions[older].Release()
		time.Sleep(time.Second)
		synctest.Wait()

		first := NewId()
		firstSession := manager.Acquire(first, sequenceTlsRoleServer, false)
		if firstSession == nil {
			t.Fatal("a new peer was refused while idle sessions held the limit")
		}
		synctest.Wait()
		if sessions[oldest].ctx.Err() == nil || sessions[older].ctx.Err() != nil {
			t.Fatal("the new peer did not retire the least recently active idle session")
		}
		if manager.Lookup(oldest, sequenceTlsRoleServer, false) != nil {
			t.Fatal("a retired session is still reachable")
		}
		if sessionCount, liveSessionCount := encryptionSessionCapacityCounts(manager); sessionCount != 3 || liveSessionCount != 3 {
			t.Fatalf("%d sessions and %d live after retiring one for a new peer, want 3 and 3", sessionCount, liveSessionCount)
		}

		second := NewId()
		secondSession := manager.Acquire(second, sequenceTlsRoleServer, false)
		if secondSession == nil {
			t.Fatal("a new peer was refused while an idle session held the limit")
		}
		synctest.Wait()
		if sessions[older].ctx.Err() == nil || sessions[held].ctx.Err() != nil || firstSession.ctx.Err() != nil {
			t.Fatal("the second new peer retired a session other than the last idle one")
		}

		// held, first and second are referenced: nothing may be retired
		if manager.Acquire(NewId(), sequenceTlsRoleServer, false) != nil {
			t.Fatal("a new peer was admitted past the limit with every session referenced")
		}
		if sessionCount, liveSessionCount := encryptionSessionCapacityCounts(manager); sessionCount != 3 || liveSessionCount != 3 {
			t.Fatalf("%d sessions and %d live with every session referenced, want 3 and 3", sessionCount, liveSessionCount)
		}

		firstSession.Release()
		third := NewId()
		thirdSession := manager.Acquire(third, sequenceTlsRoleServer, false)
		if thirdSession == nil {
			t.Fatal("a released session did not make room for a new peer")
		}
		synctest.Wait()
		if firstSession.ctx.Err() == nil {
			t.Fatal("the released session was not the one retired")
		}
		if sessionCount, liveSessionCount := encryptionSessionCapacityCounts(manager); sessionCount != 3 || liveSessionCount != 3 {
			t.Fatalf("%d sessions and %d live after a third retirement, want 3 and 3", sessionCount, liveSessionCount)
		}
		for _, session := range []*peerEncryptionSession{sessions[held], secondSession, thirdSession} {
			session.Release()
		}
	})
}

// An unreferenced session whose handshake is still in flight is never retired
// for capacity: tearing it down would abort the handshake its peer drives.
func TestEncryptionSessionLimitKeepsEstablishingSession(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		_, manager := newEncryptionSessionCapacityClient(t, 1)
		peer := NewId()
		session := manager.Acquire(peer, sequenceTlsRoleServer, false)
		if session == nil {
			t.Fatal("first session refused")
		}
		epochCtx, epochCancel := context.WithCancel(session.ctx)
		defer epochCancel()
		session.stateLock.Lock()
		session.epoch = &tlsHandshakeEpoch{
			ctx:               epochCtx,
			cancel:            epochCancel,
			handshakeDone:     make(chan struct{}),
			establishmentDone: make(chan struct{}),
		}
		session.stateLock.Unlock()
		session.Release()
		synctest.Wait()

		if manager.Acquire(NewId(), sequenceTlsRoleServer, false) != nil {
			t.Fatal("a new peer retired a session whose handshake is in flight")
		}
		if session.ctx.Err() != nil || manager.Lookup(peer, sequenceTlsRoleServer, false) != session {
			t.Fatal("the establishing session was torn down")
		}
		manager.Testing_DropSessions(peer)
	})
}
