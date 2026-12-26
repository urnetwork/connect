// Memory bounds of a client's contract manager and peer encryption sessions
// (transfer_contract_balance_hold.go, transfer_contract_manager.go,
// transfer_encrypt.go). A phone at idle runs about 11 contract manager workers
// and 14 encryption session workers; these tests pin what bounds them, and the
// keyed state the contract holds keep:
//   - the out-of-balance hold's dropped keys are the keys asked for in one
//     step, cleared when the next step begins;
//   - the companion refusal holds stop at CompanionRefusalMaxDestinations;
//   - a manager's long-lived workers are singletons, whatever the contracts,
//     keys and listeners;
//   - live encryption sessions, and the supervisor each runs, stop at
//     EncryptionSettings.MaxSessionCount, and a released session ends its
//     supervisor.
package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A contract key the client pays for, to a new destination.
func memoryBoundContractKey() ContractKey {
	return ContractKey{Destination: DestinationId(NewId())}
}

// Steps of the out-of-balance hold asking for 16, 256, 4,096 and then 64
// distinct keys, each asked twice. A step keeps each key it dropped once, and
// the next step begins with none: the set is the keys of one step, never the
// sum of the steps. After a grant ends the hold, nothing more is added and the
// last step's keys wait to be cleared by the next step.
func TestMemoryBoundContractOutOfBalanceDroppedKeysPerStep(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		oob := &contractRetryOob{
			clientId: NewId(),
			answer:   func(int) contractRetryAnswer { return contractRetryInsufficientBalance },
		}
		client := newContractRetryTestClient(t, oob, outOfBalanceHoldTestSettings())
		manager := client.ContractManager()

		droppedKeyCount := func() int {
			manager.mutex.Lock()
			defer manager.mutex.Unlock()
			return len(manager.outOfBalance.droppedKeys)
		}
		admit := func(contractKey ContractKey) bool {
			manager.mutex.Lock()
			defer manager.mutex.Unlock()
			_, admitted := manager.admitOutOfBalanceWithLock(contractKey, time.Now())
			return admitted
		}
		// an InsufficientBalance answer to a request of the current round
		step := func() {
			t.Helper()
			manager.mutex.Lock()
			admission := outOfBalanceAdmission{generation: manager.outOfBalance.generation}
			manager.mutex.Unlock()
			if manager.noteOutOfBalanceAnswer(admission, outOfBalanceAnswerShort, time.Now()) <= 0 {
				t.Fatal("an InsufficientBalance answer started no step")
			}
		}

		totalKeyCount := 0
		for _, keyCount := range []int{16, 256, 4096, 64} {
			step()
			if n := droppedKeyCount(); n != 0 {
				t.Fatalf("a new step began with %d dropped keys of the step before", n)
			}
			for range keyCount {
				contractKey := memoryBoundContractKey()
				if admit(contractKey) || admit(contractKey) {
					t.Fatal("a request was sent during a step")
				}
			}
			if n := droppedKeyCount(); n != keyCount {
				t.Fatalf("a step of %d keys kept %d dropped keys", keyCount, n)
			}
			totalKeyCount += keyCount
		}
		if stats := manager.LocalStats(); stats.OutOfBalanceDropCount != int64(totalKeyCount) {
			t.Fatalf("%d drops counted, want each key once a step, %d", stats.OutOfBalanceDropCount, totalKeyCount)
		}

		manager.noteOutOfBalanceAnswer(outOfBalanceAdmission{}, outOfBalanceAnswerGranted, time.Now())
		for range 1000 {
			if !admit(memoryBoundContractKey()) {
				t.Fatal("a request was dropped after a grant ended the hold")
			}
		}
		if n := droppedKeyCount(); n != 64 {
			t.Fatalf("after the hold ended %d dropped keys, want the last step's 64", n)
		}
		step()
		if n := droppedKeyCount(); n != 0 {
			t.Fatalf("the next step began with %d dropped keys", n)
		}
	})
}

// Companion refusals from four times CompanionRefusalMaxDestinations
// destinations, each refused past the hold threshold: the manager holds at
// most its cap of destinations.
func TestMemoryBoundContractCompanionRefusalsCapped(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		oob := &contractRetryOob{
			clientId: NewId(),
			answer:   func(int) contractRetryAnswer { return contractRetryInsufficientBalance },
		}
		settings := outOfBalanceHoldTestSettings()
		client := newContractRetryTestClient(t, oob, settings)
		manager := client.ContractManager()
		maxDestinations := manager.settings.CompanionRefusalMaxDestinations
		if maxDestinations <= 0 {
			t.Fatal("the default settings leave the companion refusals unbounded")
		}
		for i := range 4 * maxDestinations {
			destinationId := NewId()
			for range manager.settings.CompanionRefusalHoldAfter {
				manager.noteCompanionContractRefused(destinationId, time.Now())
			}
			manager.mutex.Lock()
			refusalCount := len(manager.companionRefusals)
			manager.mutex.Unlock()
			if maxDestinations < refusalCount {
				t.Fatalf("destination %d: %d companion refusals held, over the cap %d", i, refusalCount, maxDestinations)
			}
			time.Sleep(time.Millisecond)
		}
	})
}

// The manager's admitted workers.
func memoryBoundContractWorkerCount(manager *ContractManager) int {
	manager.workers.stateLock.Lock()
	defer manager.workers.stateLock.Unlock()
	return manager.workers.activeCount
}

// 1,000 queued contracts for 1,000 keys and 1,000 contract stats listeners
// leave the manager with its singleton workers: the provide ping, one contract
// expiry and one contract stats epoch.
func TestMemoryBoundContractManagerWorkersAreSingletons(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		defer func() {
			cancel()
			if err := client.CloseAndWait(context.Background()); err != nil {
				t.Errorf("client close: %v", err)
			}
		}()
		manager := client.ContractManager()
		synctest.Wait()
		baseWorkerCount := memoryBoundContractWorkerCount(manager)

		const keyCount = 1000
		for i := range keyCount {
			contractKey := memoryBoundContractKey()
			destinationId := contractKey.Destination.DestinationId
			storedContractBytes, err := proto.Marshal(&protocol.StoredContract{
				ContractId:        NewId().Bytes(),
				TransferByteCount: 1024,
				SourceId:          client.ClientId().Bytes(),
				DestinationId:     destinationId.Bytes(),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.addContract(contractKey, &protocol.Contract{StoredContractBytes: storedContractBytes}); err != nil {
				t.Fatalf("contract %d: %v", i, err)
			}
		}
		unsubs := []func(){}
		for range keyCount {
			unsubs = append(unsubs, manager.AddContractStatsCallback(func([]*ContractStatsEvent) {}))
		}
		synctest.Wait()
		workerCount := memoryBoundContractWorkerCount(manager)
		// at most one expiry and one stats epoch over the base
		if baseWorkerCount+2 < workerCount || 4 < workerCount {
			t.Fatalf("%d workers for %d keys and listeners, base %d: want the singletons only", workerCount, keyCount, baseWorkerCount)
		}
		t.Logf("workers: %d at idle, %d with %d queued keys and %d stats listeners", baseWorkerCount, workerCount, keyCount, keyCount)
		for _, unsub := range unsubs {
			unsub()
		}
	})
}

// The supervisors a manager runs: one admitted worker per live session.
func memoryBoundEncryptionWorkerCount(manager *EncryptionSessionManager) int {
	manager.workers.stateLock.Lock()
	defer manager.workers.stateLock.Unlock()
	return manager.workers.activeCount
}

// Rounds of 4, 16 and 64 times MaxSessionCount peers acquire a session. Past
// the cap an acquire is refused, so live sessions and their supervisors stop
// at the cap whatever the peer count; once released, every session is reaped
// at its idle deadline (EncryptionSettings.IdleTimeout) and ends its
// supervisor.
func TestMemoryBoundEncryptionSessionsCappedAndReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const maxSessionCount = 16
		ctx, cancel := context.WithCancel(context.Background())
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
		settings.EncryptionSettings.MaxSessionCount = maxSessionCount
		settings.EncryptionSettings.beforeEncryptedKeyPublishForTest = func() { <-ctx.Done() }
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		defer func() {
			cancel()
			if err := client.CloseAndWait(context.Background()); err != nil {
				t.Errorf("client close: %v", err)
			}
		}()
		manager := client.encryptionSessionManager
		synctest.Wait()
		baseWorkerCount := memoryBoundEncryptionWorkerCount(manager)

		for _, scale := range []int{4, 16, 64} {
			sessions := []*peerEncryptionSession{}
			for range scale * maxSessionCount {
				// a receive sequence's acquire, which starts no handshake
				if session := manager.Acquire(NewId(), sequenceTlsRoleServer, false); session != nil {
					sessions = append(sessions, session)
				}
			}
			synctest.Wait()
			manager.stateLock.Lock()
			liveSessionCount, sessionCount := manager.liveSessionCount, len(manager.sessions)
			manager.stateLock.Unlock()
			workerCount := memoryBoundEncryptionWorkerCount(manager)
			if len(sessions) != maxSessionCount || maxSessionCount < liveSessionCount || maxSessionCount < sessionCount {
				t.Fatalf("x%d: %d acquired, %d live and %d held sessions, want the cap %d", scale, len(sessions), liveSessionCount, sessionCount, maxSessionCount)
			}
			if baseWorkerCount+maxSessionCount < workerCount {
				t.Fatalf("x%d: %d workers, over the base %d and one supervisor a session", scale, workerCount, baseWorkerCount)
			}

			for _, session := range sessions {
				session.Release()
			}
			// an unreferenced session is reaped at its idle deadline
			time.Sleep(settings.EncryptionSettings.IdleTimeout)
			synctest.Wait()
			manager.stateLock.Lock()
			liveSessionCount, sessionCount = manager.liveSessionCount, len(manager.sessions)
			manager.stateLock.Unlock()
			if liveSessionCount != 0 || sessionCount != 0 {
				t.Fatalf("x%d: %d live and %d held sessions after every release", scale, liveSessionCount, sessionCount)
			}
			if workerCount := memoryBoundEncryptionWorkerCount(manager); workerCount != baseWorkerCount {
				t.Fatalf("x%d: %d workers after every release, want the base %d", scale, workerCount, baseWorkerCount)
			}
		}
	})
}
