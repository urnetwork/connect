package connect

// A manager's stream authorization records and pending grants are counted in
// its ledger (StreamManagerSettings.MemoryBudget) at what they hold.

import (
	"context"
	"runtime"
	"runtime/metrics"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// At a 32-MiB memory target the manager keeps up to 2,048 records. With a
// ledger each is counted there while the manager holds it, and so is each
// pending grant held while the platform clock is unknown; the counts cover
// the heap they hold, measured, a ledger with no room refuses none of them,
// and the counts go when the client closes. Before, no ledger counted them,
// so a device's ledgers did not see what 2,048 records held.
func TestStreamAuthorizationLedgerCountsWhatTheRecordsHold(t *testing.T) {
	if tunnelNatMemoryTestIsolated(t) {
		return
	}
	// the maps' directories and table headers, whatever their entries
	const allowance = 16 * 1024
	samples := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	heap := func() int64 {
		runtime.GC()
		runtime.GC()
		metrics.Read(samples)
		return int64(samples[0].Value.Uint64())
	}
	newOpens := func(count int) []*protocol.StreamOpen {
		opens := make([]*protocol.StreamOpen, count)
		for i := range opens {
			opens[i] = &protocol.StreamOpen{
				SourceId:                        NewId().Bytes(),
				DestinationId:                   NewId().Bytes(),
				StreamId:                        NewId().Bytes(),
				AuthorizationGeneration:         NewId().Bytes(),
				AuthorizationLeaseMillis:        uint32(MaxStreamAuthorizationLease / time.Millisecond),
				AuthorizationDeadlineUnixMillis: time.Now().Add(MaxStreamAuthorizationLease + StreamAuthorizationClockMargin).UnixMilli(),
			}
		}
		return opens
	}

	// the records: live leases, as many as the manager keeps
	ledger := NewTransferMemoryBudget(0)
	settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(32, mib(32))
	settings.StreamManagerSettings.MemoryBudget = ledger
	client := newStreamAuthorizationExpiryTestClient(t, settings, nil)
	recordCount := client.streamManager.authorization.recordLimit
	if recordCount != 2048 {
		t.Fatalf("the manager keeps %d records at 32 MiB, want 2048", recordCount)
	}
	opens := newOpens(recordCount)
	heapBefore := heap()
	for i, open := range opens {
		admitted := false
		if err := client.streamManager.authorizeStreamOpen(open, func() error { admitted = true; return nil }); err != nil {
			t.Fatal(err)
		}
		if !admitted {
			t.Fatalf("lease %d of %d was not admitted beside a ledger with no room", i, recordCount)
		}
	}
	held := heap() - heapBefore
	runtime.KeepAlive(opens)
	counted := ledger.Stats().CountedByteCount
	t.Logf("%d records hold %d bytes, %d a record; the ledger counts %d", recordCount, held, held/int64(recordCount), counted)
	if want := ByteCount(recordCount) * streamAuthorizationRecordMemoryByteCount; counted != want {
		t.Fatalf("STREAM_AUTHORIZATION_RECORDS_UNCOUNTED: %d records holding %d bytes; the ledger counts %d, want %d",
			recordCount, held, counted, want)
	}
	if int64(counted)+allowance < held {
		t.Errorf("%d records hold %d bytes, past the %d their ledger counts (+%d allowance)", recordCount, held, counted, allowance)
	}

	// the pending grants: a manager whose clock is unknown, its clock request
	// held off, with room for as many grants as records
	pendingLedger := NewTransferMemoryBudget(0)
	pendingSettings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(32, mib(32))
	pendingSettings.Log = NewNoopLogger()
	pendingSettings.ControlPingTimeout = 0
	pendingSettings.WebRtcSettings.MemoryBudget = NewTransferMemoryBudget(0)
	pendingSettings.StreamManagerSettings.MemoryBudget = pendingLedger
	pendingSettings.StreamManagerSettings.MaxPendingStreamAuthorizationCount = recordCount
	ctx, cancel := context.WithCancel(t.Context())
	pendingClient := NewClient(ctx, NewId(), NewNoContractClientOob(), pendingSettings)
	defer func() {
		cancel()
		pendingClient.CloseAndWait(context.Background())
	}()
	state := pendingClient.streamManager.authorization
	state.Lock()
	state.clockPending = true
	state.Unlock()
	pendingOpens := newOpens(recordCount)
	heapBefore = heap()
	for _, open := range pendingOpens {
		if err := pendingClient.streamManager.authorizeStreamOpen(open, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	held = heap() - heapBefore
	runtime.KeepAlive(pendingOpens)
	state.Lock()
	pendingCount := len(state.pending)
	state.Unlock()
	pendingCounted := pendingLedger.Stats().CountedByteCount
	t.Logf("%d pending grants hold %d bytes, %d a grant; the ledger counts %d", pendingCount, held, held/int64(max(1, pendingCount)), pendingCounted)
	if pendingCount != recordCount {
		t.Fatalf("%d grants pending, want %d", pendingCount, recordCount)
	}
	if want := ByteCount(pendingCount) * streamAuthorizationPendingMemoryByteCount; pendingCounted != want {
		t.Fatalf("STREAM_AUTHORIZATION_RECORDS_UNCOUNTED: %d pending grants holding %d bytes; the ledger counts %d, want %d",
			pendingCount, held, pendingCounted, want)
	}
	if int64(pendingCounted)+allowance < held {
		t.Errorf("%d pending grants hold %d bytes, past the %d their ledger counts (+%d allowance)", pendingCount, held, pendingCounted, allowance)
	}

	// closed, the records go with the client
	if err := client.CloseAndWait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if counted := ledger.Stats().CountedByteCount; counted != 0 {
		t.Fatalf("a closed client's records still count %d bytes", counted)
	}
}
