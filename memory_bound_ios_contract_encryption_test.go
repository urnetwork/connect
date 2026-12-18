package connect

// Two counts on an iOS client that no ledger charges and the iOS policy does
// not scale: the encryption sessions an undecryptable wrap creates to carry
// its nack, and the contract close reports a client keeps until the platform
// acknowledges them. Each test builds a client with the settings the iOS
// device gives its own client (which its provider client copies), grows the
// input in rounds, each in its own synctest bubble with no transport, and
// reads at the bubble's quiescence the owners' counts and the bytes they
// retain (the live heap after two collections plus the goroutine stacks).
// The heap is read in the test's process with inputs of hundreds of owners
// that retain megabytes, so the noise of a few KiB is negligible.

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
)

// The iOS device's client buffer size (sdk deviceLocalSequenceBufferSize of
// the client share of the 28-MiB target), which its provider client copies.
const memoryBoundIosContractEncryptionBufferSize = 256

// The client settings of the iOS device, as the sdk builds them at the packet
// tunnel's target; the sdk's iOS policy leaves the encryption and contract
// counts here at connect's defaults. Opportunistic encryption is the
// provider's mode (sdk device_local_provider.go).
func memoryBoundIosContractEncryptionClientSettings() *ClientSettings {
	settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(
		memoryBoundIosContractEncryptionBufferSize,
		memoryBoundIosTargetByteCount,
	)
	settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	settings.Log = NewNoopLogger()
	return settings
}

// One client owned by the caller's synctest bubble, with no transport: the
// platform does not answer, so nothing it sends is acknowledged.
func newMemoryBoundIosContractEncryptionClient(t *testing.T, settings *ClientSettings) *Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(func() {
		cancel()
		if err := client.CloseAndWait(context.Background()); err != nil {
			t.Errorf("close client: %v", err)
		}
	})
	synctest.Wait()
	return client
}

// The goroutines of the caller's synctest bubble (a goroutine's header names
// its bubble), so goroutines outside the bubble never count.
func memoryBoundIosContractEncryptionBubbleGoroutineCount(t *testing.T) int {
	t.Helper()
	stacks := make([]byte, 1024*1024)
	for {
		n := runtime.Stack(stacks, true)
		if n < len(stacks) {
			stacks = stacks[:n]
			break
		}
		stacks = make([]byte, 2*len(stacks))
	}
	goroutines := strings.Split(string(stacks), "\n\n")
	// the first goroutine is the caller
	header, _, _ := strings.Cut(goroutines[0], "\n")
	start := strings.Index(header, "synctest bubble ")
	if start < 0 {
		t.Fatalf("goroutine scan outside a synctest bubble: %s", header)
	}
	bubble := header[start:]
	bubble = bubble[:strings.IndexAny(bubble, "],")]
	count := 0
	for _, goroutine := range goroutines {
		header, _, _ := strings.Cut(goroutine, "\n")
		if strings.Contains(header, bubble+"]") || strings.Contains(header, bubble+",") {
			count += 1
		}
	}
	return count
}

// One round of undecryptable wraps from distinct peers: the nack path's
// measures, and what the same number of sessions retain without the carrier
// send sequence each nack opens.
type memoryBoundIosUnknownWrapNackRound struct {
	peerCount        int
	limit            int
	nackSessionCount int
	sessionCount     int64
	carrierCount     int64
	goroutineCount   int
	retained         memoryBoundIosRetained
	sessionRetained  memoryBoundIosRetained
}

func (self memoryBoundIosUnknownWrapNackRound) perSessionByteCount() int64 {
	return self.sessionRetained.byteCount() / int64(max(1, min(self.peerCount, self.limit)))
}

func (self memoryBoundIosUnknownWrapNackRound) perCarrierByteCount() int64 {
	return (self.retained.byteCount() - self.sessionRetained.byteCount()) / max(1, self.carrierCount)
}

// An undecryptable wrap from a peer the platform attributes makes the receiver
// create the session the peer's re-handshake will drive and send the peer a
// nack on it (EncryptionSessionManager.NotifyUndecryptableWrap). The sessions
// this path creates are bounded only by min(UnknownWrapNackMaxSessionCount,
// MaxSessionCount/4), and nothing charges them to a ledger. On an iOS provider
// every client with an active contract to it can drive one each, and a
// provider that restarts hears from every client that was sealing to it.
// Rounds of 64, 512 and 1536 peers hold exactly min(peers, limit) nack
// sessions, and what those sessions retain must fit
// memoryBoundIosUnledgeredByteCount, as must the limit times what one retains.
// Each nack also opens a carrier send sequence to its peer; send sequences have
// their own fix, so the carriers are counted and logged here, not judged.
// Before the phone's memory target took its own counts, the limit was
// min(1024, 4096/4) and 1024 sessions retained 6.6 MB.
func TestMemoryBoundIosUnknownWrapNackSessionsFitTheUnledgeredAllowance(t *testing.T) {
	GetMessagePoolAggregateStats()
	rounds := []memoryBoundIosUnknownWrapNackRound{}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		for _, peerCount := range []int{64, 512, 1536} {
			round := memoryBoundIosUnknownWrapNackRound{peerCount: peerCount}
			synctest.Test(t, func(t *testing.T) {
				settings := memoryBoundIosContractEncryptionClientSettings()
				round.limit = min(
					settings.EncryptionSettings.UnknownWrapNackMaxSessionCount,
					settings.EncryptionSettings.sessionLimit()/4,
				)
				client := newMemoryBoundIosContractEncryptionClient(t, settings)
				manager := client.encryptionSessionManager
				peers := make([]Id, peerCount)
				for i := range peers {
					peers[i] = NewId()
				}
				census := client.MemoryOwnerCensus()
				goroutineCount := memoryBoundIosContractEncryptionBubbleGoroutineCount(t)
				before := readMemoryBoundIosRetained()
				for _, peer := range peers {
					// a client-role wrap pins the receiver's server-role session
					manager.NotifyUndecryptableWrap(peer, sequenceTlsRoleClient, false, true)
				}
				synctest.Wait()
				after := readMemoryBoundIosRetained()
				nackCensus := client.MemoryOwnerCensus()
				manager.stateLock.Lock()
				round.nackSessionCount = manager.unknownWrapNackSessionCount
				manager.stateLock.Unlock()
				round.sessionCount = nackCensus.EncryptionSessions - census.EncryptionSessions
				round.carrierCount = nackCensus.SendWorkers - census.SendWorkers
				round.goroutineCount = memoryBoundIosContractEncryptionBubbleGoroutineCount(t) - goroutineCount
				round.retained = after.since(before)
			})
			// the same sessions through the same constructor, without a nack
			synctest.Test(t, func(t *testing.T) {
				client := newMemoryBoundIosContractEncryptionClient(t, memoryBoundIosContractEncryptionClientSettings())
				manager := client.encryptionSessionManager
				peers := make([]Id, min(peerCount, round.limit))
				for i := range peers {
					peers[i] = NewId()
				}
				before := readMemoryBoundIosRetained()
				for _, peer := range peers {
					if manager.getOrCreate(peer, sequenceTlsRoleServer, false) == nil {
						t.Errorf("session for peer %s refused", peer)
						return
					}
				}
				synctest.Wait()
				after := readMemoryBoundIosRetained()
				round.sessionRetained = after.since(before)
			})
			rounds = append(rounds, round)
		}
	})
	for _, round := range rounds {
		t.Logf("[memory-bound-ios] unknown-wrap nack sessions peers=%d limit=%d nack_sessions=%d sessions=%d carriers=%d goroutines=%d "+
			"nack_heap=%d nack_stack=%d nack_retained=%d session_heap=%d session_stack=%d session_retained=%d per_session=%d per_carrier=%d limit_bound=%d allowance=%d",
			round.peerCount, round.limit, round.nackSessionCount, round.sessionCount, round.carrierCount, round.goroutineCount,
			round.retained.heapByteCount, round.retained.stackByteCount, round.retained.byteCount(),
			round.sessionRetained.heapByteCount, round.sessionRetained.stackByteCount, round.sessionRetained.byteCount(),
			round.perSessionByteCount(), round.perCarrierByteCount(),
			int64(round.limit)*round.perSessionByteCount(), memoryBoundIosUnledgeredByteCount)
	}
	for _, round := range rounds {
		if round.nackSessionCount != min(round.peerCount, round.limit) {
			t.Errorf("%d unknown-wrap nack sessions for %d peers under a limit of %d", round.nackSessionCount, round.peerCount, round.limit)
		}
		if round.sessionCount != int64(round.nackSessionCount) {
			t.Errorf("%d sessions live for %d unknown-wrap nack sessions", round.sessionCount, round.nackSessionCount)
		}
		if memoryBoundIosUnledgeredByteCount < round.sessionRetained.byteCount() {
			t.Errorf("%d peers' unknown-wrap nack sessions retain %d bytes without their carriers, past the %d an unledgered count may hold on iOS",
				round.peerCount, round.sessionRetained.byteCount(), memoryBoundIosUnledgeredByteCount)
		}
		if bound := int64(round.limit) * round.perSessionByteCount(); memoryBoundIosUnledgeredByteCount < bound {
			t.Errorf("min(UnknownWrapNackMaxSessionCount, MaxSessionCount/4) %d allows %d bytes of unknown-wrap nack sessions (%d each, without carriers), past the %d an unledgered count may hold on iOS",
				round.limit, bound, round.perSessionByteCount(), memoryBoundIosUnledgeredByteCount)
		}
	}
}

// One round of contract closes the platform does not acknowledge.
type memoryBoundIosPendingCloseRound struct {
	closeCount         int
	syncMaxCount       int
	pendingReportCount int
	controlSyncCount   int
	goroutineCount     int
	retained           memoryBoundIosRetained
}

func (self memoryBoundIosPendingCloseRound) perReportByteCount() int64 {
	return self.retained.byteCount() / int64(max(1, self.pendingReportCount))
}

// A client reports each contract it closes or checkpoints to the platform
// through a ControlSync of its own (ContractManager.deliverCloseReport): a
// retry worker that resends the report until the platform acknowledges it, a
// worker of the manager that waits for it, and the report's frame. The sends
// are NoBudget, so while the platform does not answer (a network change, an
// outage) every contract that closes adds a report. Rounds of 64, 512 and
// 2048 closes on a client with the iOS device's settings and no transport
// keep every report pending (none may be dropped: reports settle escrow),
// deliver at most ContractManagerSettings.CloseReportSyncMaxCount through
// ControlSyncs at once, and what they retain must fit
// memoryBoundIosUnledgeredByteCount. Each report is charged to the client's
// close report ledger, whose share for reports at this target (896 KiB)
// holds every round without a wait. Before the bound, every report had its
// ControlSync: 2048 retained 34-36 MB; before the reports waited as what
// their frames are built from, 1.40-1.49 MB.
func TestMemoryBoundIosPendingCloseReportsFitTheUnledgeredAllowance(t *testing.T) {
	GetMessagePoolAggregateStats()
	rounds := []memoryBoundIosPendingCloseRound{}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		for _, closeCount := range []int{64, 512, 2048} {
			synctest.Test(t, func(t *testing.T) {
				settings := memoryBoundIosContractEncryptionClientSettings()
				client := newMemoryBoundIosContractEncryptionClient(t, settings)
				contractManager := client.contractManager
				contractIds := make([]Id, closeCount)
				for i := range contractIds {
					contractIds[i] = NewId()
				}
				goroutineCount := memoryBoundIosContractEncryptionBubbleGoroutineCount(t)
				before := readMemoryBoundIosRetained()
				for _, contractId := range contractIds {
					contractManager.CloseContract(contractId, kib(1), 0)
				}
				synctest.Wait()
				after := readMemoryBoundIosRetained()
				round := memoryBoundIosPendingCloseRound{
					closeCount:     closeCount,
					syncMaxCount:   settings.ContractManagerSettings.CloseReportSyncMaxCount,
					goroutineCount: memoryBoundIosContractEncryptionBubbleGoroutineCount(t) - goroutineCount,
					retained:       after.since(before),
				}
				contractManager.mutex.Lock()
				round.pendingReportCount = len(contractManager.pendingCloseReportKVs)
				round.controlSyncCount = len(contractManager.closeControlSyncs)
				contractManager.mutex.Unlock()
				rounds = append(rounds, round)
			})
		}
	})
	for _, round := range rounds {
		t.Logf("[memory-bound-ios] pending close reports closes=%d sync_max=%d pending_reports=%d control_syncs=%d goroutines=%d heap=%d stack=%d retained=%d per_report=%d allowance=%d",
			round.closeCount, round.syncMaxCount, round.pendingReportCount, round.controlSyncCount, round.goroutineCount,
			round.retained.heapByteCount, round.retained.stackByteCount, round.retained.byteCount(),
			round.perReportByteCount(), memoryBoundIosUnledgeredByteCount)
	}
	for _, round := range rounds {
		if round.pendingReportCount != round.closeCount {
			t.Errorf("%d pending close reports for %d unacknowledged closes: a report was dropped",
				round.pendingReportCount, round.closeCount)
		}
		if round.syncMaxCount <= 0 || round.controlSyncCount != min(round.closeCount, round.syncMaxCount) {
			t.Errorf("%d ControlSyncs deliver %d unacknowledged closes under a bound of %d",
				round.controlSyncCount, round.closeCount, round.syncMaxCount)
		}
		if memoryBoundIosUnledgeredByteCount < round.retained.byteCount() {
			t.Errorf("%d unacknowledged close reports retain %d bytes (%d each), past the %d an unledgered count may hold on iOS",
				round.closeCount, round.retained.byteCount(), round.perReportByteCount(), memoryBoundIosUnledgeredByteCount)
		}
	}
}
