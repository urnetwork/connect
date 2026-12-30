package connect

// An unknown-wrap nack (sendUnknownWrapNack) is sent by its session's
// supervisor (Run). Each nack started a worker of its own, which lived until
// its carrier took the nack, so a carrier slow to take one held one more
// worker for every nack the rate limit let through meanwhile, one a second for
// each session at the defaults.

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A session run by its manager, as NotifyUndecryptableWrap gets one, whose
// carrier takes no nack until carrierCancel: each send records the epoch the
// nack names and waits. The session's worker starts are counted from here on.
type unknownWrapNackWorkerFixture struct {
	manager       *EncryptionSessionManager
	session       *peerEncryptionSession
	carrierCancel context.CancelFunc

	stateLock        sync.Mutex
	nackedEpochIds   []Id
	inFlightCount    int
	maxInFlightCount int
	workerStartCount int
}

func newUnknownWrapNackWorkerFixture(t *testing.T, idleTimeout time.Duration) *unknownWrapNackWorkerFixture {
	t.Helper()
	settings := DefaultEncryptionSettings()
	settings.Mode = EncryptionModeOff
	settings.IdleTimeout = idleTimeout
	log := &receiveGapTestLogger{Logger: &captureLogger{}}
	client := &Client{log: log, settings: DefaultClientSettings()}
	fixture := &unknownWrapNackWorkerFixture{}
	fixture.manager = NewEncryptionSessionManager(t.Context(), client, nil, settings)
	carrierCtx, carrierCancel := context.WithCancel(t.Context())
	fixture.carrierCancel = carrierCancel
	buffer := &SendBuffer{ctx: carrierCtx, client: client, log: log}
	buffer.beforeEncryptedControlPackForTest = func(ecBytes []byte) {
		ec := &protocol.EncryptedControl{}
		if err := ProtoUnmarshal(ecBytes, ec); err != nil {
			t.Errorf("a nack does not decode: %v", err)
		}
		if ec.ControlType != protocol.EncryptedControlType_EncryptedControlUnknownWrapNack {
			t.Errorf("a %s control, want only nacks", ec.ControlType)
		}
		epochId, _ := IdFromBytes(ec.GetEpochId())
		func() {
			fixture.stateLock.Lock()
			defer fixture.stateLock.Unlock()
			fixture.nackedEpochIds = append(fixture.nackedEpochIds, epochId)
			fixture.inFlightCount += 1
			fixture.maxInFlightCount = max(fixture.maxInFlightCount, fixture.inFlightCount)
		}()
		<-carrierCtx.Done()
		fixture.stateLock.Lock()
		defer fixture.stateLock.Unlock()
		fixture.inFlightCount -= 1
	}
	client.sendBuffer = buffer
	func() {
		fixture.manager.stateLock.Lock()
		defer fixture.manager.stateLock.Unlock()
		fixture.session = fixture.manager.getOrCreateWithLock(NewId(), sequenceTlsRoleServer, false)
	}()
	if fixture.session == nil {
		t.Fatal("the manager did not create the session")
	}
	func() {
		fixture.session.stateLock.Lock()
		defer fixture.session.stateLock.Unlock()
		// referenced, as by the sequence that carries its nacks
		fixture.session.refs = 1
	}()
	fixture.session.workers.beforeStartLockForTest = func() {
		fixture.stateLock.Lock()
		defer fixture.stateLock.Unlock()
		fixture.workerStartCount += 1
	}
	t.Cleanup(func() {
		carrierCancel()
		fixture.manager.Close()
		if err := fixture.manager.closeAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return fixture
}

// Nacks one undecryptable wrap with the session established on a new epoch,
// once the rate limit lets the next nack through, and returns the epoch.
func (self *unknownWrapNackWorkerFixture) nackOnNewEpoch() Id {
	time.Sleep(self.session.unknownWrapNackMinInterval())
	epochId := NewId()
	func() {
		self.session.stateLock.Lock()
		defer self.session.stateLock.Unlock()
		self.session.establishedEpoch = &tlsHandshakeEpoch{epochId: epochId}
	}()
	self.session.sendUnknownWrapNack()
	synctest.Wait()
	return epochId
}

// Three nacks, a rate limit interval apart, while the carrier takes none:
// they start no worker, and one waits for the carrier at a time. Before, each
// nack started an "unknown-wrap nack" worker, all three waiting at once. With
// and without the idle reaper.
func TestUnknownWrapNackStartsNoWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, idleTimeout := range []time.Duration{0, 10 * time.Minute} {
			fixture := newUnknownWrapNackWorkerFixture(t, idleTimeout)
			for range 3 {
				fixture.nackOnNewEpoch()
			}
			func() {
				fixture.stateLock.Lock()
				defer fixture.stateLock.Unlock()
				t.Logf("idle timeout %s: nacks sent=%d workers started=%d sends in flight at most=%d", idleTimeout, len(fixture.nackedEpochIds), fixture.workerStartCount, fixture.maxInFlightCount)
				if len(fixture.nackedEpochIds) == 0 {
					t.Fatalf("idle timeout %s: no nack was sent", idleTimeout)
				}
				if fixture.workerStartCount != 0 {
					t.Errorf("idle timeout %s: 3 nacks started %d workers, want none: the session's supervisor sends them", idleTimeout, fixture.workerStartCount)
				}
				if 1 < fixture.maxInFlightCount {
					t.Errorf("idle timeout %s: %d nacks waited for the carrier at once, want at most one", idleTimeout, fixture.maxInFlightCount)
				}
			}()
		}
	})
}

// A nack due while one waits for the carrier is sent after it, and a later
// one due before then replaces it: once the carrier is done with the first,
// the next send is the latest nack, naming the epoch the session holds now.
func TestUnknownWrapNackDueBehindAWaitingOneSendsTheLatestAfterIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newUnknownWrapNackWorkerFixture(t, 0)
		firstEpochId := fixture.nackOnNewEpoch()
		fixture.nackOnNewEpoch()
		lastEpochId := fixture.nackOnNewEpoch()
		fixture.carrierCancel()
		synctest.Wait()
		fixture.stateLock.Lock()
		defer fixture.stateLock.Unlock()
		if len(fixture.nackedEpochIds) != 2 || fixture.nackedEpochIds[0] != firstEpochId || fixture.nackedEpochIds[1] != lastEpochId {
			t.Fatalf("nacks sent naming %v, want the first %s then the latest %s", fixture.nackedEpochIds, firstEpochId, lastEpochId)
		}
	})
}
