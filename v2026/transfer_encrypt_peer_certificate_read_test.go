package connect

// A send sequence reads its sealing epoch's peer certificates on every sealed
// write until they are verified (verifyPeerCertAgainstContract), and the
// client-role handshake reads them once to log them. At V(2) each read
// started a "peer certificate watchdog" worker that waited, up to two
// seconds, for the read to return, so a verbose client started a goroutine
// for every such write. The read is timed on its caller instead, and a long
// one is logged with the caller's stack after it returns.

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A session of a client logging at every level, with its worker starts
// counted, and an epoch whose TLS handshake has not started, so reading its
// certificates returns at once with none.
func newPeerCertificateReadTestSession(t *testing.T, log Logger) (*peerEncryptionSession, *tlsHandshakeEpoch, *atomic.Int32) {
	t.Helper()
	settings := DefaultEncryptionSettings()
	settings.Mode = EncryptionModeOff
	client := &Client{log: log, settings: DefaultClientSettings()}
	manager := NewEncryptionSessionManager(t.Context(), client, nil, settings)
	t.Cleanup(func() {
		manager.Close()
		if err := manager.closeAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
	var session *peerEncryptionSession
	func() {
		manager.stateLock.Lock()
		defer manager.stateLock.Unlock()
		session = manager.getOrCreateWithLock(NewId(), sequenceTlsRoleClient, false)
	}()
	if session == nil {
		t.Fatal("the manager did not create the session")
	}
	workerStartCount := &atomic.Int32{}
	session.workers.beforeStartLockForTest = func() {
		workerStartCount.Add(1)
	}
	conn, peerConn := net.Pipe()
	t.Cleanup(func() {
		conn.Close()
		peerConn.Close()
	})
	epoch := &tlsHandshakeEpoch{
		epochId: NewId(),
		tlsConn: tls.Client(conn, &tls.Config{InsecureSkipVerify: true}),
	}
	return session, epoch, workerStartCount
}

// Sixteen reads of an epoch's peer certificates at V(2), as sixteen sealed
// writes before the certificate is verified make: they start no worker. Before,
// each started a "peer certificate watchdog".
func TestPeerCertificateReadStartsNoWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &captureLogger{enabled: true}
		session, epoch, workerStartCount := newPeerCertificateReadTestSession(t, log)
		readCount := 16
		for range readCount {
			if certificates := session.peerCertificatesOfEpoch(epoch); certificates != nil {
				t.Fatalf("an epoch whose handshake has not completed read %d certificates", len(certificates))
			}
		}
		synctest.Wait()
		if count := workerStartCount.Load(); count != 0 {
			t.Fatalf("%d peer certificate reads at V(2) started %d workers, want none", readCount, count)
		}
	})
}

// A read that waits at least PeerCertificateBlockLogThreshold is logged once
// it returns, with the stack of the caller it parked; a read that waits less
// is not, nor is any read below V(2), which is not timed at all.
func TestPeerCertificateReadLogsALongWaitWithItsCallersStack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &captureLogger{enabled: true}
		session, epoch, workerStartCount := newPeerCertificateReadTestSession(t, log)
		threshold := session.settings.PeerCertificateBlockLogThreshold
		if threshold != 2*time.Second {
			t.Fatalf("a %s threshold, want the 2s default", threshold)
		}
		blockLines := func() []string {
			log.mu.Lock()
			defer log.mu.Unlock()
			lines := []string{}
			for _, line := range log.info {
				if strings.Contains(line, "[tls][peercert-block]") {
					lines = append(lines, line)
				}
			}
			return lines
		}

		// the read waits just short of the threshold
		var wait time.Duration
		timedCount := 0
		session.beforePeerCertificateStateForTest = func() {
			timedCount += 1
			time.Sleep(wait)
		}
		wait = threshold - time.Nanosecond
		session.peerCertificatesOfEpoch(epoch)
		if lines := blockLines(); len(lines) != 0 {
			t.Fatalf("a read that waited %s logged %q", wait, lines)
		}

		// and the threshold itself
		wait = threshold
		session.peerCertificatesOfEpoch(epoch)
		lines := blockLines()
		if len(lines) != 1 {
			t.Fatalf("a read that waited %s logged %d lines, want 1", wait, len(lines))
		}
		if !strings.Contains(lines[0], "blocked 2s") {
			t.Errorf("the line does not say how long the read waited: %q", lines[0])
		}
		if !strings.Contains(lines[0], "TestPeerCertificateReadLogsALongWaitWithItsCallersStack") {
			t.Errorf("the line does not carry its caller's stack: %q", lines[0])
		}

		// below V(2) the read is not timed
		quietSession, quietEpoch, quietWorkerStartCount := newPeerCertificateReadTestSession(t, &captureLogger{})
		quietSession.beforePeerCertificateStateForTest = session.beforePeerCertificateStateForTest
		quietSession.peerCertificatesOfEpoch(quietEpoch)
		if timedCount != 2 {
			t.Errorf("%d reads timed, want the 2 at V(2)", timedCount)
		}

		synctest.Wait()
		if count := workerStartCount.Load() + quietWorkerStartCount.Load(); count != 0 {
			t.Fatalf("the reads started %d workers, want none", count)
		}
	})
}
