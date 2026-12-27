package connect

// The identity proof resend of an established epoch
// (resendIdentityProofForEstablishment) sends on its own worker. Each resend
// of the establishment window (TlsTimeout) started a send worker of its own
// (sendEncryptedControl), which lived until its carrier took the control, so
// a stalled carrier held one more worker for every resend.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Over a whole establishment window whose carrier takes no control (each send
// waits until the epoch ends), the resend starts no worker and holds at most
// one send at a time, and that send is an identity proof of the session. The
// window is the default resend interval and a 60 s TlsTimeout on the bubble's
// clock: resends come at 2, 6, 14 and 30 s. Before, each resend started an
// "encrypted control send" worker, all four waiting at once.
func TestIdentityProofResendHoldsOneWorkerPerSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultEncryptionSettings()
		settings.TlsTimeout = 60 * time.Second
		settings.IdentityProofResendInterval = 2 * time.Second
		_, privateKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		log := &receiveGapTestLogger{Logger: &captureLogger{}}
		client := &Client{log: log, settings: DefaultClientSettings()}
		manager := NewEncryptionSessionManager(t.Context(), client, &ClientKeyManager{privateKey: privateKey}, &EncryptionSettings{Mode: EncryptionModeOff})
		session := newPeerEncryptionSession(manager.ctx, manager, client, NewId(), sequenceTlsRoleClient, settings, nil, false)
		epochCtx, epochCancel := context.WithCancel(session.ctx)
		epoch := &tlsHandshakeEpoch{
			ctx:               epochCtx,
			cancel:            epochCancel,
			handshakeDone:     make(chan struct{}),
			establishmentDone: make(chan struct{}),
			tlsExporter:       make([]byte, 32),
			identityProofSent: true,
		}
		session.epoch = epoch
		session.refs = 1

		// a carrier that takes no control: each send waits for the epoch's end
		bufferCtx, bufferCancel := context.WithCancel(t.Context())
		var stateLock sync.Mutex
		sendCount := 0
		inFlightCount := 0
		maxInFlightCount := 0
		var controlTypes []protocol.EncryptedControlType
		buffer := &SendBuffer{ctx: bufferCtx, client: client, log: log}
		buffer.beforeEncryptedControlPackForTest = func(ecBytes []byte) {
			ec := &protocol.EncryptedControl{}
			if err := ProtoUnmarshal(ecBytes, ec); err != nil {
				t.Errorf("a resent control does not decode: %v", err)
			}
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				sendCount += 1
				inFlightCount += 1
				maxInFlightCount = max(maxInFlightCount, inFlightCount)
				controlTypes = append(controlTypes, ec.ControlType)
			}()
			<-epochCtx.Done()
			stateLock.Lock()
			defer stateLock.Unlock()
			inFlightCount -= 1
		}
		client.sendBuffer = buffer

		// as completeHandshake starts it
		session.startWorker("identity proof resend", func() {
			session.resendIdentityProofForEstablishment(epoch)
		}, epoch.cancel)
		var workerStartCount int
		session.workers.beforeStartLockForTest = func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			workerStartCount += 1
		}

		// the whole window and past it
		time.Sleep(settings.TlsTimeout + 2*settings.IdentityProofResendInterval)
		synctest.Wait()

		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			t.Logf("resends sent=%d workers started=%d sends in flight at most=%d", sendCount, workerStartCount, maxInFlightCount)
			if sendCount == 0 {
				t.Fatal("no identity proof was resent")
			}
			for _, controlType := range controlTypes {
				if controlType != protocol.EncryptedControlType_EncryptedControlIdentityProof {
					t.Fatalf("a resend sent a %s control", controlType)
				}
			}
			if workerStartCount != 0 {
				t.Errorf("%d resends started %d workers, want none: each resend is sent on the resend's own worker", sendCount, workerStartCount)
			}
			if 1 < maxInFlightCount {
				t.Errorf("%d resends waited for the carrier at once, want at most one", maxInFlightCount)
			}
		}()

		bufferCancel()
		session.close()
		session.workers.close()
		<-session.workers.Done()
		manager.Close()
	})
}
