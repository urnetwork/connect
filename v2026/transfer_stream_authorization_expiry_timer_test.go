package connect

// A manager's live stream authorization leases end on one timer, armed for the
// earliest deadline, whose fire retires every lease due by then. Leases that
// end together retire on one fire, each lease still retires exactly at its
// own deadline, and the record cap follows the owner's memory target.

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A client whose stream manager reads its clock through observe, anchored to
// the platform clock at the current instant.
func newStreamAuthorizationExpiryTestClient(t *testing.T, settings *ClientSettings, observe func()) *Client {
	t.Helper()
	settings.Log = NewNoopLogger()
	settings.ControlPingTimeout = 0
	settings.WebRtcSettings.MemoryBudget = NewTransferMemoryBudget(0)
	ctx, cancel := context.WithCancel(t.Context())
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	t.Cleanup(func() {
		cancel()
		if err := client.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
	state := client.streamManager.authorization
	start := time.Now()
	state.Lock()
	defer state.Unlock()
	state.clockLocal, state.clockServer = start, start.UnixMilli()
	if observe != nil {
		state.now = func() time.Time {
			observe()
			return time.Now()
		}
	}
	return client
}

// Grants one stream a lease that ends lease from now.
func authorizeStreamAuthorizationExpiryTestLease(t *testing.T, manager *StreamManager, lease time.Duration) (Id, bool) {
	t.Helper()
	id := NewId()
	open := &protocol.StreamOpen{
		StreamId:                        id.Bytes(),
		AuthorizationGeneration:         NewId().Bytes(),
		AuthorizationLeaseMillis:        uint32(lease / time.Millisecond),
		AuthorizationDeadlineUnixMillis: time.Now().Add(MaxStreamAuthorizationLease + StreamAuthorizationClockMargin).UnixMilli(),
	}
	admitted := false
	if err := manager.authorizeStreamOpen(open, func() error { admitted = true; return nil }); err != nil {
		t.Fatal(err)
	}
	return id, admitted
}

// Counts the goroutines that read the clock inside a stream authorization
// expiry, by the goroutine id in their stack header.
type streamAuthorizationExpiryGoroutines struct {
	stateLock sync.Mutex
	ids       map[string]bool
}

func (self *streamAuthorizationExpiryGoroutines) observe() {
	buf := make([]byte, 64*1024)
	stack := string(buf[:runtime.Stack(buf, false)])
	if !strings.Contains(stack, "(*StreamManager).expire") {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.ids[strings.Fields(stack)[1]] = true
}

func (self *streamAuthorizationExpiryGoroutines) take() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := len(self.ids)
	clear(self.ids)
	return count
}

// Eight leases granted at one instant end together. They retire at their
// deadline, not before, on one expiry fire rather than one goroutine each.
func TestStreamAuthorizationLeasesEndingTogetherExpireOnOneFire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiries := &streamAuthorizationExpiryGoroutines{ids: map[string]bool{}}
		client := newStreamAuthorizationExpiryTestClient(t, DefaultClientSettings(), expiries.observe)
		manager := client.streamManager

		leaseCount := 8
		ids := []Id{}
		for range leaseCount {
			id, admitted := authorizeStreamAuthorizationExpiryTestLease(t, manager, MaxStreamAuthorizationLease)
			if !admitted {
				t.Fatal("a lease was not admitted")
			}
			ids = append(ids, id)
		}

		time.Sleep(MaxStreamAuthorizationLease - time.Nanosecond)
		synctest.Wait()
		for _, id := range ids {
			if !manager.streamAuthorizationActive(id) {
				t.Fatalf("a lease retired before its %s deadline", MaxStreamAuthorizationLease)
			}
		}
		if count := expiries.take(); count != 0 {
			t.Fatalf("%d expiry goroutines ran before any deadline", count)
		}

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		for _, id := range ids {
			if manager.streamAuthorizationActive(id) {
				t.Fatal("a lease outlived its deadline")
			}
		}
		if count := expiries.take(); count != 1 {
			t.Fatalf("%d leases ending together expired on %d goroutines, want 1", leaseCount, count)
		}
	})
}

// Leases ending at different instants each retire exactly at their own
// deadline. A renewal of the earliest moves its expiry later, and a revoked
// lease's deadline passes with no expiry fire.
func TestStreamAuthorizationLeasesExpireAtTheirOwnDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiries := &streamAuthorizationExpiryGoroutines{ids: map[string]bool{}}
		client := newStreamAuthorizationExpiryTestClient(t, DefaultClientSettings(), expiries.observe)
		manager := client.streamManager
		state := manager.authorization

		// renewed ends at 10 s, then is renewed at 5 s to end at 65 s; revoked
		// ends at 20 s and is revoked at 5 s; plain ends at 30 s
		renewedId, _ := authorizeStreamAuthorizationExpiryTestLease(t, manager, 10*time.Second)
		revokedId, _ := authorizeStreamAuthorizationExpiryTestLease(t, manager, 20*time.Second)
		plainId, _ := authorizeStreamAuthorizationExpiryTestLease(t, manager, 30*time.Second)
		state.Lock()
		renewedGeneration := state.records[renewedId].generation
		revokedGeneration := state.records[revokedId].generation
		state.Unlock()

		time.Sleep(5 * time.Second)
		renewal := &protocol.StreamOpen{
			StreamId:                        renewedId.Bytes(),
			AuthorizationGeneration:         renewedGeneration.Bytes(),
			AuthorizationLeaseMillis:        uint32(MaxStreamAuthorizationLease / time.Millisecond),
			AuthorizationDeadlineUnixMillis: time.Now().Add(time.Minute + StreamAuthorizationClockMargin).UnixMilli(),
		}
		if err := manager.authorizeStreamOpen(renewal, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		manager.retireStreamAuthorization(revokedId, revokedGeneration.Bytes())

		active := func() []bool {
			return []bool{
				manager.streamAuthorizationActive(renewedId),
				manager.streamAuthorizationActive(revokedId),
				manager.streamAuthorizationActive(plainId),
			}
		}
		steps := []struct {
			at         time.Duration
			active     []bool
			expiryRuns int
		}{
			// the renewed lease's first deadline and the revoked one's pass
			// with no expiry
			{at: 30*time.Second - time.Nanosecond, active: []bool{true, false, true}, expiryRuns: 0},
			{at: 30 * time.Second, active: []bool{true, false, false}, expiryRuns: 1},
			{at: 65*time.Second - time.Nanosecond, active: []bool{true, false, false}, expiryRuns: 0},
			{at: 65 * time.Second, active: []bool{false, false, false}, expiryRuns: 1},
		}
		start := time.Now().Add(-5 * time.Second)
		for _, step := range steps {
			time.Sleep(time.Until(start.Add(step.at)))
			synctest.Wait()
			got := active()
			for i := range got {
				if got[i] != step.active[i] {
					t.Errorf("at %s: leases active %v, want %v", step.at, got, step.active)
					break
				}
			}
			if count := expiries.take(); count != step.expiryRuns {
				t.Errorf("at %s: %d expiry goroutines ran, want %d", step.at, count, step.expiryRuns)
			}
		}
	})
}

// The record cap follows the owner's memory target: a 32 MiB client keeps
// half the records of an unscaled one, which keeps the 4096 it always had.
func TestStreamAuthorizationRecordCapFollowsTheMemoryTarget(t *testing.T) {
	cases := []struct {
		memoryTargetByteCount ByteCount
		recordCount           int
	}{
		{memoryTargetByteCount: 0, recordCount: 4096},
		{memoryTargetByteCount: mib(64), recordCount: 4096},
		{memoryTargetByteCount: mib(32), recordCount: 2048},
	}
	for _, c := range cases {
		settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(32, c.memoryTargetByteCount)
		client := newStreamAuthorizationExpiryTestClient(t, settings, nil)
		admittedCount := 0
		for {
			_, admitted := authorizeStreamAuthorizationExpiryTestLease(t, client.streamManager, MaxStreamAuthorizationLease)
			if !admitted {
				break
			}
			admittedCount += 1
			if c.recordCount < admittedCount {
				break
			}
		}
		if c.recordCount < admittedCount {
			t.Errorf("memory target %d: more than %d leases admitted", c.memoryTargetByteCount, c.recordCount)
		} else if admittedCount < c.recordCount {
			t.Errorf("memory target %d: %d leases admitted, want %d", c.memoryTargetByteCount, admittedCount, c.recordCount)
		}
	}
}
