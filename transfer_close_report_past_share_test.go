// The reports a close counts past the reports' share show in the contract
// manager's stats.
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
