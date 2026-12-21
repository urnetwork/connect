// The reports a close counts past the reports' share show in the contract
// manager's stats, and their absolute bound: at CloseReportHoldByteCount the
// manager sends no contract requests of its own, which are what the reports
// come from, until acknowledgements bring the reports back under it. A close
// still never waits.
package connect

import (
	"testing"
	"testing/synctest"
)

// Reports made while the share is full are counted past it, and the stats
// show how many were and what those not yet retired hold.
func TestContractCloseReportsPastTheShareShowInStats(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseSequencesHarness(t, func(settings *ClientSettings) {
			settings.ContractManagerSettings.CloseReportSyncMaxCount = 1
			settings.ContractManagerSettings.CloseReportByteCount = 256
			settings.ContractManagerSettings.CloseReportQueueByteCount = 256
		})
		releaseAcknowledgements := h.holdControlAcknowledgements()
		manager := h.client.ContractManager()
		for range 3 {
			manager.CloseContract(NewId(), 11, 3)
		}
		synctest.Wait()
		stats := manager.LocalStats()
		if stats.CloseReportOverShareCount != 2 || stats.CloseReportOverShareByteCount != 2*256 {
			t.Fatalf("over the share: %d reports holding %d bytes, want 2 holding %d",
				stats.CloseReportOverShareCount, stats.CloseReportOverShareByteCount, 2*256)
		}

		releaseAcknowledgements()
		synctest.Wait()
		stats = manager.LocalStats()
		if stats.CloseReportOverShareCount != 2 || stats.CloseReportOverShareByteCount != 0 {
			t.Fatalf("after acknowledgement, over the share: %d reports holding %d bytes, want 2 holding none",
				stats.CloseReportOverShareCount, stats.CloseReportOverShareByteCount)
		}
		if _, held := manager.closeReportLedgerByteCounts(); held != 0 {
			t.Fatalf("the ledger holds %d bytes after every report was acknowledged", held)
		}
	})
}

// While the client's unretired reports hold CloseReportHoldByteCount or more,
// the manager sends no contract request of its own, and counts each it does
// not send; the closes that took them there returned at once. Once the
// platform acknowledges, requests go out again.
func TestContractCloseReportsAtTheirBoundHoldContractRequests(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseSequencesHarness(t, func(settings *ClientSettings) {
			settings.ContractManagerSettings.CloseReportSyncMaxCount = 1
			settings.ContractManagerSettings.CloseReportByteCount = 256
			settings.ContractManagerSettings.CloseReportQueueByteCount = 256
			settings.ContractManagerSettings.CloseReportHoldByteCount = 3 * 256
		})
		releaseAcknowledgements := h.holdControlAcknowledgements()
		manager := h.client.ContractManager()
		contractKey := ContractKey{Destination: DestinationId(NewId())}
		for range 2 {
			manager.CloseContract(NewId(), 11, 3)
		}
		synctest.Wait()
		if !manager.createContract(contractKey, 0, 0) {
			t.Fatal("a contract request was held with the reports under their bound")
		}
		manager.CloseContract(NewId(), 11, 3)
		synctest.Wait()
		if manager.createContract(contractKey, 0, 0) {
			t.Fatal("a contract request went out with the reports at their bound")
		}
		if count := manager.LocalStats().CloseReportHoldDropCount; count != 1 {
			t.Fatalf("%d held contract requests counted, want 1", count)
		}

		releaseAcknowledgements()
		synctest.Wait()
		if !manager.createContract(contractKey, 0, 0) {
			t.Fatal("a contract request was held after every report was acknowledged")
		}
		if count := manager.LocalStats().CloseReportHoldDropCount; count != 1 {
			t.Fatalf("%d held contract requests counted, want 1", count)
		}
	})
}

// The bound is twice the reports' share at every memory target, and twice
// the resolved share when it is not set.
func TestContractCloseReportHoldFollowsTheMemoryTarget(t *testing.T) {
	for _, memoryTargetByteCount := range []ByteCount{8 * 1024 * 1024, 28 * 1024 * 1024, 32 * 1024 * 1024, 64 * 1024 * 1024, 0} {
		settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(32, memoryTargetByteCount)
		contractManagerSettings := settings.ContractManagerSettings
		if contractManagerSettings.CloseReportHoldByteCount != 2*contractManagerSettings.CloseReportQueueByteCount {
			t.Errorf("target %d: CloseReportHoldByteCount %d, want twice CloseReportQueueByteCount %d",
				memoryTargetByteCount, contractManagerSettings.CloseReportHoldByteCount, contractManagerSettings.CloseReportQueueByteCount)
		}
	}
	if settings := DefaultContractManagerSettings(); settings.CloseReportHoldByteCount != 4*1024*1024 {
		t.Errorf("DefaultContractManagerSettings CloseReportHoldByteCount %d, want %d", settings.CloseReportHoldByteCount, 4*1024*1024)
	}
	synctest.Test(t, func(t *testing.T) {
		h := newCloseSequencesHarness(t, func(settings *ClientSettings) {
			settings.ContractManagerSettings.CloseReportQueueByteCount = 3 * 256
			settings.ContractManagerSettings.CloseReportHoldByteCount = 0
		})
		if holdByteCount := h.client.ContractManager().closeReportHoldByteCount; holdByteCount != 6*256 {
			t.Fatalf("an unset bound resolved to %d, want twice the share, %d", holdByteCount, 6*256)
		}
	})
}
