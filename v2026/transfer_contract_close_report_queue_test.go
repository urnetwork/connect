// A client delivers at most CloseReportSyncMaxCount close reports at once, each
// through a ControlSync of its own; the rest wait as what their frames are
// built from, in the order they were made, until an earlier report's delivery
// ends, and go to the closed-client cleanup if the client closes first. Each
// is charged to the client's close report ledger until it retires, and a
// close that finds the ledger full waits for room. None is dropped: close
// reports settle escrow. The platform's acknowledgements are held at a real
// control receiver until released, so admission and delivery are separate.
package connect

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The contract ids of the close reports handed to a ControlSync, in the order
// of their first sends.
type closeReportQueueSends struct {
	stateLock   sync.Mutex
	contractIds []Id
}

func newCloseReportQueueSends(t *testing.T, manager *ContractManager) *closeReportQueueSends {
	t.Helper()
	sends := &closeReportQueueSends{}
	manager.beforeCloseControlSendForTest = func(frame *protocol.Frame) {
		message, err := FromFrame(frame)
		report, ok := message.(*protocol.CloseContract)
		if err != nil || !ok {
			t.Errorf("close control send of %v (%v), want a close report", message, err)
			return
		}
		sends.stateLock.Lock()
		defer sends.stateLock.Unlock()
		sends.contractIds = append(sends.contractIds, RequireIdFromBytes(report.ContractId))
	}
	return sends
}

func (self *closeReportQueueSends) get() []Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.contractIds)
}

// The manager's report state: pending contracts, live ControlSyncs and the
// contract ids of the queued reports, oldest first.
type closeReportQueueState struct {
	pendingCount     int
	controlSyncCount int
	queuedIds        []Id
}

func readCloseReportQueueState(manager *ContractManager) closeReportQueueState {
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	state := closeReportQueueState{
		pendingCount:     len(manager.pendingCloseReportKVs),
		controlSyncCount: len(manager.closeControlSyncs),
	}
	for _, delivery := range manager.queuedCloseReports {
		state.queuedIds = append(state.queuedIds, delivery.contractId)
	}
	return state
}

func newCloseReportQueueHarness(t *testing.T, syncMaxCount int) *closeSequencesHarness {
	t.Helper()
	return newCloseSequencesHarness(t, func(settings *ClientSettings) {
		settings.ContractManagerSettings.CloseReportSyncMaxCount = syncMaxCount
	})
}

// Past the bound a report holds no ControlSync and no goroutine: while the
// platform does not answer, closing four more contracts than the bound adds
// four queued reports in the order they were made, four more pending
// contracts, and not one goroutine or send.
func TestContractCloseReportQueueHoldsReportsPastTheBound(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportQueueHarness(t, 2)
		h.holdControlAcknowledgements()
		manager := h.client.ContractManager()
		sends := newCloseReportQueueSends(t, manager)
		contractIds := make([]Id, 6)
		for i := range contractIds {
			contractIds[i] = NewId()
		}
		for _, contractId := range contractIds[:2] {
			manager.CloseContract(contractId, 11, 3)
		}
		synctest.Wait()
		goroutineCount := memoryBoundIosContractEncryptionBubbleGoroutineCount(t)
		for _, contractId := range contractIds[2:] {
			manager.CloseContract(contractId, 11, 3)
		}
		synctest.Wait()
		if count := memoryBoundIosContractEncryptionBubbleGoroutineCount(t); count != goroutineCount {
			t.Fatalf("four queued reports moved the goroutines from %d to %d, want none of their own", goroutineCount, count)
		}
		state := readCloseReportQueueState(manager)
		if state.pendingCount != 6 || state.controlSyncCount != 2 || !slices.Equal(state.queuedIds, contractIds[2:]) {
			t.Fatalf("pending %d, ControlSyncs %d, queued %v, want 6, 2 and %v",
				state.pendingCount, state.controlSyncCount, state.queuedIds, contractIds[2:])
		}
		if sent := sends.get(); !slices.Equal(sent, contractIds[:2]) {
			t.Fatalf("sends %v, want only the first two reports %v", sent, contractIds[:2])
		}
	})
}

// A queued report holds what its frame is built from, not the frame: while
// the platform does not answer, 64 reports past the bound take no message
// pool buffer, and once it answers each goes out in the order made, with the
// counts and the identity it was made with.
func TestContractCloseReportQueueHoldsNoFrame(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportQueueHarness(t, 1)
		releaseAcknowledgements := h.holdControlAcknowledgements()
		manager := h.client.ContractManager()
		var sentStateLock sync.Mutex
		sent := []*protocol.CloseContract{}
		manager.beforeCloseControlSendForTest = func(frame *protocol.Frame) {
			message, err := FromFrame(frame)
			report, ok := message.(*protocol.CloseContract)
			if err != nil || !ok {
				t.Errorf("close control send of %v (%v), want a close report", message, err)
				return
			}
			sentStateLock.Lock()
			defer sentStateLock.Unlock()
			sent = append(sent, report)
		}
		contractIds := make([]Id, 65)
		for i := range contractIds {
			contractIds[i] = NewId()
		}
		manager.CloseContract(contractIds[0], 11, 3)
		synctest.Wait()
		outstandingCount := MessagePoolOutstandingCount()
		for i, contractId := range contractIds[1:] {
			manager.CloseContract(contractId, ByteCount(i+1), 3)
		}
		synctest.Wait()
		if count := MessagePoolOutstandingCount(); count != outstandingCount {
			t.Fatalf("64 queued reports moved the message pool's outstanding buffers from %d to %d, want none of their own",
				outstandingCount, count)
		}
		if state := readCloseReportQueueState(manager); len(state.queuedIds) != 64 {
			t.Fatalf("queued %d reports, want 64", len(state.queuedIds))
		}
		releaseAcknowledgements()
		synctest.Wait()
		sentStateLock.Lock()
		defer sentStateLock.Unlock()
		if len(sent) != len(contractIds) {
			t.Fatalf("%d reports sent, want %d", len(sent), len(contractIds))
		}
		for i, report := range sent {
			ackedByteCount := uint64(i)
			if i == 0 {
				ackedByteCount = 11
			}
			if RequireIdFromBytes(report.ContractId) != contractIds[i] || report.AckedByteCount != ackedByteCount ||
				report.UnackedByteCount != 3 || report.Checkpoint || len(report.ReportId) != 16 {
				t.Fatalf("send %d is %v, want contract %s with %d and 3 bytes", i, report, contractIds[i], ackedByteCount)
			}
		}
		h.stateLock.Lock()
		defer h.stateLock.Unlock()
		if len(h.reports) != len(contractIds) {
			t.Fatalf("%d reports made, want %d", len(h.reports), len(contractIds))
		}
		for i, report := range sent {
			if !proto.Equal(report, h.reports[i]) {
				t.Fatalf("send %d is %v, want the report as made %v", i, report, h.reports[i])
			}
		}
	})
}

// A queued report is sent once an earlier one is acknowledged, and reports go
// out in the order they were made; once the platform answers, every report is
// acknowledged and retired.
func TestContractCloseReportQueueAdmitsInOrderAsReportsAreAcknowledged(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportQueueHarness(t, 1)
		releaseAcknowledgements := h.holdControlAcknowledgements()
		manager := h.client.ContractManager()
		sends := newCloseReportQueueSends(t, manager)
		contractIds := make([]Id, 4)
		for i := range contractIds {
			contractIds[i] = NewId()
			manager.CloseContract(contractIds[i], 11, 3)
		}
		synctest.Wait()
		if sent := sends.get(); !slices.Equal(sent, contractIds[:1]) {
			t.Fatalf("sends %v before any acknowledgement, want only %v", sent, contractIds[:1])
		}
		releaseAcknowledgements()
		synctest.Wait()
		if sent := sends.get(); !slices.Equal(sent, contractIds) {
			t.Fatalf("sends %v, want every report in the order made %v", sent, contractIds)
		}
		for _, contractId := range contractIds {
			h.requireReports(contractId, closeSequencesReport{acked: 11, unacked: 3})
		}
		state := readCloseReportQueueState(manager)
		if state.pendingCount != 0 || state.controlSyncCount != 0 || len(state.queuedIds) != 0 {
			t.Fatalf("acknowledged reports left pending %d, ControlSyncs %d, queued %v",
				state.pendingCount, state.controlSyncCount, state.queuedIds)
		}
	})
}

// A queued checkpoint keeps its contract's report ownership: repeated
// platform close requests coalesce behind it into one zero final, which is
// made only after the checkpoint is acknowledged, and a close that follows
// the checkpoint queues behind it as its own report.
func TestContractCloseReportQueueKeepsCheckpointOwnershipWhileQueued(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportQueueHarness(t, 1)
		releaseAcknowledgements := h.holdControlAcknowledgements()
		manager := h.client.ContractManager()
		sends := newCloseReportQueueSends(t, manager)
		holderId, requestedId, closedId := NewId(), NewId(), NewId()
		manager.CloseContract(holderId, 5, 0)
		manager.CheckpointContract(requestedId, 11, 3)
		for range 8 {
			manager.requestContractClose(requestedId)
		}
		manager.CheckpointContract(closedId, 13, 1)
		manager.CloseContract(closedId, 17, 2)
		synctest.Wait()
		manager.mutex.Lock()
		requested := manager.pendingCloseReportKVs[requestedId]
		coalesced := requested != nil && requested.pendingCount == 1 && requested.requested && !requested.final
		closed := manager.pendingCloseReportKVs[closedId]
		counted := closed != nil && closed.pendingCount == 2 && closed.final
		manager.mutex.Unlock()
		if !coalesced || !counted {
			t.Fatal("queued reports lost their contracts' counted ownership")
		}
		state := readCloseReportQueueState(manager)
		if want := []Id{requestedId, closedId, closedId}; !slices.Equal(state.queuedIds, want) {
			t.Fatalf("queued %v, want %v", state.queuedIds, want)
		}
		if sent := sends.get(); !slices.Equal(sent, []Id{holderId}) {
			t.Fatalf("sends %v before any acknowledgement, want only %v", sent, []Id{holderId})
		}
		h.requireReports(requestedId, closeSequencesReport{acked: 11, unacked: 3, checkpoint: true})
		releaseAcknowledgements()
		synctest.Wait()
		h.requireReports(requestedId, closeSequencesReport{acked: 11, unacked: 3, checkpoint: true}, closeSequencesReport{})
		h.requireReports(closedId, closeSequencesReport{acked: 13, unacked: 1, checkpoint: true}, closeSequencesReport{acked: 17, unacked: 2})
		if sent, want := sends.get(), []Id{holderId, requestedId, closedId, closedId, requestedId}; !slices.Equal(sent, want) {
			t.Fatalf("sends %v, want %v", sent, want)
		}
		state = readCloseReportQueueState(manager)
		if state.pendingCount != 0 || state.controlSyncCount != 0 || len(state.queuedIds) != 0 {
			t.Fatalf("acknowledged reports left pending %d, ControlSyncs %d, queued %v",
				state.pendingCount, state.controlSyncCount, state.queuedIds)
		}
	})
}

// A client that closes while reports wait hands every one of them, and every
// delivering one, to the closed-client cleanup exactly once with its original
// identity: none is dropped, and the joined manager keeps none.
func TestContractCloseReportQueueHandsQueuedReportsToTheCleanupAtClose(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		oob := &closeDeliveryTestOob{}
		settings := closeWaitClientSettings()
		settings.ContractManagerSettings.CloseReportSyncMaxCount = 2
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// no transport: the platform never acknowledges a report
		client := NewClient(ctx, NewId(), oob, settings)
		manager := client.ContractManager()
		var reportStateLock sync.Mutex
		reportIds := map[Id][]byte{}
		manager.beforeOriginalCloseFrameForTest = func(report *protocol.CloseContract) {
			reportStateLock.Lock()
			defer reportStateLock.Unlock()
			reportIds[RequireIdFromBytes(report.ContractId)] = slices.Clone(report.ReportId)
		}
		contractIds := make([]Id, 7)
		for i := range contractIds {
			contractIds[i] = NewId()
			manager.CloseContract(contractIds[i], 11, 3)
		}
		synctest.Wait()
		state := readCloseReportQueueState(manager)
		if state.pendingCount != 7 || state.controlSyncCount != 2 || len(state.queuedIds) != 5 {
			t.Fatalf("pending %d, ControlSyncs %d, queued %v, want 7, 2 and five", state.pendingCount, state.controlSyncCount, state.queuedIds)
		}
		if err := client.CloseAndWait(context.Background()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		oob.stateLock.Lock()
		bad := oob.bad
		cleanupReportIds := map[Id][]byte{}
		cleanupCounts := map[Id]int{}
		for _, frame := range oob.frames {
			message, err := FromFrame(frame)
			report, ok := message.(*protocol.CloseContract)
			if err != nil || !ok {
				bad = true
				continue
			}
			contractId := RequireIdFromBytes(report.ContractId)
			cleanupReportIds[contractId] = report.ReportId
			cleanupCounts[contractId] += 1
			if report.AckedByteCount != 11 || report.UnackedByteCount != 3 || report.Checkpoint {
				bad = true
			}
		}
		frameCount := len(oob.frames)
		oob.stateLock.Unlock()
		if bad || frameCount != len(contractIds) {
			t.Fatalf("cleanup took %d frames (bad %t), want each of the %d reports once", frameCount, bad, len(contractIds))
		}
		reportStateLock.Lock()
		defer reportStateLock.Unlock()
		for _, contractId := range contractIds {
			if cleanupCounts[contractId] != 1 || !slices.Equal(cleanupReportIds[contractId], reportIds[contractId]) {
				t.Fatalf("contract %s cleanup %d times with report %x, want once with its original report %x",
					contractId, cleanupCounts[contractId], cleanupReportIds[contractId], reportIds[contractId])
			}
		}
		state = readCloseReportQueueState(manager)
		if state.pendingCount != 0 || state.controlSyncCount != 0 || len(state.queuedIds) != 0 {
			t.Fatalf("joined manager kept pending %d, ControlSyncs %d, queued %v",
				state.pendingCount, state.controlSyncCount, state.queuedIds)
		}
	})
}

// A close made while the reports' share of the client's close report ledger
// is full never waits (owner 2026-12-21, "Never wait"; until then it waited on
// its caller for an earlier report to retire): its report is counted past the
// share, in the same ledger, and goes out in the order made. With one
// ControlSync and room for three reports, a fourth and a fifth close return
// at once while the platform does not answer, the ledger holds their bytes
// past its share, and every report goes out in order once it answers; the
// ledger then holds nothing.
func TestContractCloseReportLedgerCountsClosesPastItsShare(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseSequencesHarness(t, func(settings *ClientSettings) {
			settings.ContractManagerSettings.CloseReportSyncMaxCount = 1
			settings.ContractManagerSettings.CloseReportByteCount = 256
			settings.ContractManagerSettings.CloseReportQueueByteCount = 3 * 256
		})
		releaseAcknowledgements := h.holdControlAcknowledgements()
		manager := h.client.ContractManager()
		sends := newCloseReportQueueSends(t, manager)
		contractIds := make([]Id, 5)
		for i := range contractIds {
			contractIds[i] = NewId()
		}
		for _, contractId := range contractIds[:3] {
			manager.CloseContract(contractId, 11, 3)
		}
		synctest.Wait()
		for i, contractId := range contractIds[3:] {
			done := make(chan struct{})
			go func() {
				defer close(done)
				manager.CloseContract(contractId, 11, 3)
			}()
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Fatalf("close %d waits while the reports' share is full", 3+i)
			}
		}
		syncByteCount := manager.closeReportSyncByteCount
		if _, held := manager.closeReportLedgerByteCounts(); held != 5*256+syncByteCount {
			t.Fatalf("the ledger holds %d bytes, want five reports and one ControlSync, %d", held, 5*256+syncByteCount)
		}
		if used := manager.closeReportLedger.UsedByteCount(); used != 3*256+syncByteCount {
			t.Fatalf("the reports' share and the ControlSync hold %d bytes, want three reports and one ControlSync, %d", used, 3*256+syncByteCount)
		}
		state := readCloseReportQueueState(manager)
		if state.pendingCount != 5 || state.controlSyncCount != 1 || !slices.Equal(state.queuedIds, contractIds[1:]) {
			t.Fatalf("pending %d, ControlSyncs %d, queued %v, want 5, 1 and %v",
				state.pendingCount, state.controlSyncCount, state.queuedIds, contractIds[1:])
		}
		if sent := sends.get(); !slices.Equal(sent, contractIds[:1]) {
			t.Fatalf("sends %v before any acknowledgement, want only %v", sent, contractIds[:1])
		}
		releaseAcknowledgements()
		synctest.Wait()
		if sent := sends.get(); !slices.Equal(sent, contractIds) {
			t.Fatalf("sends %v, want every report in the order made %v", sent, contractIds)
		}
		for _, contractId := range contractIds {
			h.requireReports(contractId, closeSequencesReport{acked: 11, unacked: 3})
		}
		charged, held := manager.closeReportLedgerByteCounts()
		if held != 0 || charged != 5*(256+syncByteCount) {
			t.Fatalf("the ledger holds %d bytes after %d charged, want none after five reports and five ControlSyncs, %d",
				held, charged, 5*(256+syncByteCount))
		}
		state = readCloseReportQueueState(manager)
		if state.pendingCount != 0 || state.controlSyncCount != 0 || len(state.queuedIds) != 0 {
			t.Fatalf("acknowledged reports left pending %d, ControlSyncs %d, queued %v",
				state.pendingCount, state.controlSyncCount, state.queuedIds)
		}
	})
}

// A report counted past the reports' share when the client closes goes to the
// closed-client cleanup, with the reports delivering and queued then: none is
// dropped, each goes once, and the joined manager's ledger holds nothing.
func TestContractCloseReportLedgerHandsAReportPastItsShareToTheCleanup(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		oob := &closeDeliveryTestOob{}
		settings := closeWaitClientSettings()
		settings.ContractManagerSettings.CloseReportSyncMaxCount = 1
		settings.ContractManagerSettings.CloseReportByteCount = 256
		settings.ContractManagerSettings.CloseReportQueueByteCount = 2 * 256
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// no transport: the platform never acknowledges a report
		client := NewClient(ctx, NewId(), oob, settings)
		manager := client.ContractManager()
		contractIds := make([]Id, 3)
		for i := range contractIds {
			contractIds[i] = NewId()
		}
		for _, contractId := range contractIds[:2] {
			manager.CloseContract(contractId, 11, 3)
		}
		synctest.Wait()
		done := make(chan struct{})
		go func() {
			defer close(done)
			manager.CloseContract(contractIds[2], 11, 3)
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("the third close waits while the reports' share is full")
		}
		if err := client.CloseAndWait(context.Background()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		oob.stateLock.Lock()
		bad := oob.bad
		cleanupCounts := map[Id]int{}
		for _, frame := range oob.frames {
			message, err := FromFrame(frame)
			report, ok := message.(*protocol.CloseContract)
			if err != nil || !ok {
				bad = true
				continue
			}
			cleanupCounts[RequireIdFromBytes(report.ContractId)] += 1
			if report.AckedByteCount != 11 || report.UnackedByteCount != 3 || report.Checkpoint {
				bad = true
			}
		}
		frameCount := len(oob.frames)
		oob.stateLock.Unlock()
		if bad || frameCount != len(contractIds) {
			t.Fatalf("cleanup took %d frames (bad %t), want each of the %d reports once", frameCount, bad, len(contractIds))
		}
		for _, contractId := range contractIds {
			if cleanupCounts[contractId] != 1 {
				t.Fatalf("contract %s went to the cleanup %d times, want once", contractId, cleanupCounts[contractId])
			}
		}
		if _, held := manager.closeReportLedgerByteCounts(); held != 0 {
			t.Fatalf("the joined manager's ledger holds %d bytes, want none", held)
		}
	})
}

// A memory target sizes the reports delivering at once and the bytes the
// ledger keeps for reports: 8 and a thirty-second of the target, at least
// 512 KiB, on a phone; 64 and 2 MiB at and above 64 MiB and with no target.
// Every target has a bound.
func TestContractCloseReportSyncMaxCountFollowsTheMemoryTarget(t *testing.T) {
	cases := []struct {
		memoryTargetByteCount ByteCount
		syncMaxCount          int
		queueByteCount        ByteCount
	}{
		{memoryTargetByteCount: 8 * 1024 * 1024, syncMaxCount: 8, queueByteCount: 512 * 1024},
		{memoryTargetByteCount: 28 * 1024 * 1024, syncMaxCount: 8, queueByteCount: 896 * 1024},
		{memoryTargetByteCount: 32 * 1024 * 1024, syncMaxCount: 8, queueByteCount: 1024 * 1024},
		{memoryTargetByteCount: 64 * 1024 * 1024, syncMaxCount: 64, queueByteCount: 2 * 1024 * 1024},
		{memoryTargetByteCount: 0, syncMaxCount: 64, queueByteCount: 2 * 1024 * 1024},
	}
	for _, c := range cases {
		settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(32, c.memoryTargetByteCount)
		if count := settings.ContractManagerSettings.CloseReportSyncMaxCount; count != c.syncMaxCount {
			t.Errorf("target %d: CloseReportSyncMaxCount %d, want %d", c.memoryTargetByteCount, count, c.syncMaxCount)
		}
		if byteCount := settings.ContractManagerSettings.CloseReportQueueByteCount; byteCount != c.queueByteCount {
			t.Errorf("target %d: CloseReportQueueByteCount %d, want %d", c.memoryTargetByteCount, byteCount, c.queueByteCount)
		}
	}
	settings := DefaultContractManagerSettings()
	if settings.CloseReportSyncMaxCount != 64 || settings.CloseReportQueueByteCount != 2*1024*1024 {
		t.Errorf("DefaultContractManagerSettings CloseReportSyncMaxCount %d and CloseReportQueueByteCount %d, want 64 and %d",
			settings.CloseReportSyncMaxCount, settings.CloseReportQueueByteCount, 2*1024*1024)
	}
}
