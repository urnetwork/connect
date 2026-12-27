package connect

// The handshake outbox (outboxLoop) sends each batch on its own worker. Each
// batch started a send worker of its own (sendEncryptedControl), which lived
// until its carrier took the control, so a carrier slow to take one held one
// more worker for every batch TLS wrote meanwhile.

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Three batches written while the carrier takes no control (each send waits
// for the epoch's end): the outbox starts no worker for them and holds one
// send at a time, the first batch's, and the batches after it wait in the
// outbox, in the order TLS wrote them, to go as the next control. Before,
// each batch started an "encrypted control send" worker, all three waiting at
// once.
func TestHandshakeOutboxSendsEachBatchOnItsOwnWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &receiveGapTestLogger{Logger: &captureLogger{}}
		client := &Client{log: log, settings: DefaultClientSettings()}
		manager := NewEncryptionSessionManager(t.Context(), client, nil, &EncryptionSettings{Mode: EncryptionModeOff})
		session := newPeerEncryptionSession(manager.ctx, manager, client, NewId(), sequenceTlsRoleClient, DefaultEncryptionSettings(), nil, false)
		epochCtx, epochCancel := context.WithCancelCause(session.ctx)
		epoch := &tlsHandshakeEpoch{
			ctx:               epochCtx,
			cancel:            func() { epochCancel(tlsEpochRetired) },
			transport:         newSequenceTlsTransport(epochCtx),
			handshakeDone:     make(chan struct{}),
			establishmentDone: make(chan struct{}),
		}
		func() {
			session.stateLock.Lock()
			defer session.stateLock.Unlock()
			session.epoch = epoch
		}()

		// a carrier that takes no control: each send waits for the epoch's end
		bufferCtx, bufferCancel := context.WithCancel(t.Context())
		var stateLock sync.Mutex
		inFlightCount := 0
		maxInFlightCount := 0
		var payloads [][]byte
		buffer := &SendBuffer{ctx: bufferCtx, client: client, log: log}
		buffer.beforeEncryptedControlPackForTest = func(ecBytes []byte) {
			ec := &protocol.EncryptedControl{}
			if err := ProtoUnmarshal(ecBytes, ec); err != nil {
				t.Errorf("a handshake control does not decode: %v", err)
			}
			if ec.ControlType != protocol.EncryptedControlType_EncryptedControlHandshake {
				t.Errorf("the outbox sent a %s control", ec.ControlType)
			}
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				inFlightCount += 1
				maxInFlightCount = max(maxInFlightCount, inFlightCount)
				payloads = append(payloads, bytes.Clone(ec.Payload))
			}()
			<-epochCtx.Done()
			stateLock.Lock()
			defer stateLock.Unlock()
			inFlightCount -= 1
		}
		client.sendBuffer = buffer

		// as buildAndStartEpochWithLock starts it
		session.startWorker("TLS outbox", func() { session.outboxLoop(epoch) }, func() { epochCancel(tlsWorkerRecovery) })
		var workerStartCount int
		session.workers.beforeStartLockForTest = func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			workerStartCount += 1
		}

		batches := [][]byte{{22, 3, 1, 0, 1, 1}, {22, 3, 3, 0, 1, 2}, {23, 3, 3, 0, 1, 3}}
		for _, batch := range batches {
			if _, err := epoch.transport.Write(batch); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}

		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			t.Logf("batches written=%d sent=%d workers started=%d sends in flight at most=%d", len(batches), len(payloads), workerStartCount, maxInFlightCount)
			if len(payloads) == 0 || !bytes.Equal(payloads[0], batches[0]) {
				t.Fatalf("the first control carried %x, want the first batch %x", payloads, batches[0])
			}
			if workerStartCount != 0 {
				t.Errorf("%d batches started %d workers, want none: each batch is sent on the outbox's own worker", len(batches), workerStartCount)
			}
			if 1 < maxInFlightCount {
				t.Errorf("%d batches waited for the carrier at once, want at most one", maxInFlightCount)
			}
		}()
		epoch.transport.outboxLock.Lock()
		queued := bytes.Clone(epoch.transport.outboxBuf)
		epoch.transport.outboxLock.Unlock()
		if want := append(bytes.Clone(batches[1]), batches[2]...); !bytes.Equal(queued, want) {
			t.Errorf("the outbox holds %x behind the first batch, want the next two in order %x", queued, want)
		}

		bufferCancel()
		session.close()
		session.workers.close()
		<-session.workers.Done()
		manager.Close()
	})
}
