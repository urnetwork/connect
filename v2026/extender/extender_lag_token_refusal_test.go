package extender

// The lifecycle's requests while the operator refuses the host's token, as it does
// once the network removes the client (connect.ExtenderTokenRefusal), against the test
// operator and clock of extender_lag_cert_test.go.

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

func (self *testLagApi) expectUnauthorizedCount(expected int) {
	self.t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.unauthorizedCount != expected {
		self.t.Fatalf("%d requests with the refused token, expected %d", self.unauthorizedCount, expected)
	}
}

// Waits for the report loop to take what is pending.
func (self *extenderLagLifecycle) waitReportsTaken(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for self.reporter.pendingCount() != 0 {
		if deadline.Before(time.Now()) {
			t.Fatal("reports were kept for a refused token")
		}
		time.Sleep(time.Millisecond)
	}
}

// The certificate state is read once with a refused token, and then not until the host
// has another, which each hourly look checks for.
func TestLagCertIsNotReadWhileTheTokenIsRefused(t *testing.T) {
	clock := newTestLagClock()
	api := newTestLagApi(t)
	var byJwt atomic.Value
	byJwt.Store("test-removed-jwt")
	newTestLagLifecycle(t, api, clock, newTestLagCertificate(t), func(settings *ExtenderLagLifecycleSettings) {
		settings.ByJwt = func() string {
			return byJwt.Load().(string)
		}
	})
	for i := range 5 {
		if wait := clock.nextWait(t); wait != time.Hour {
			t.Fatalf("wait %d = %s, expected the check timeout", i, wait)
		}
		api.expectUnauthorizedCount(1)
		if i < 4 {
			clock.advance(time.Hour)
		}
	}
	byJwt.Store(testLagJwt)
	clock.advance(time.Hour)
	api.waitPoll()
	api.expectUnauthorizedCount(1)
}

// The reports due while the token is refused are dropped, one post having told the
// host, and the first due under another token are posted.
func TestLagReportStopsWhileTheTokenIsRefused(t *testing.T) {
	clock := newTestLagClock()
	api := newTestLagApi(t)
	var byJwt atomic.Value
	byJwt.Store("test-removed-jwt")
	lifecycle := newTestLagLifecycle(t, api, clock, nil, func(settings *ExtenderLagLifecycleSettings) {
		settings.ByJwt = func() string {
			return byJwt.Load().(string)
		}
	})
	for i := range 4 {
		lifecycle.Submit(testLagReport(i))
		if wait := clock.nextWait(t); wait != 10*time.Second {
			t.Fatalf("wait %d = %s, expected the flush timeout and no retry hold", i, wait)
		}
		api.expectUnauthorizedCount(min(i, 1))
		clock.advance(10 * time.Second)
		lifecycle.waitReportsTaken(t)
	}
	next := testLagReport(4)
	lifecycle.Submit(next)
	if wait := clock.nextWait(t); wait != 10*time.Second {
		t.Fatalf("wait = %s, expected the flush timeout", wait)
	}
	byJwt.Store(testLagJwt)
	clock.advance(10 * time.Second)
	expectTestLagReports(t, api.waitPost(), []*protocol.LagReport{next})
	api.expectUnauthorizedCount(1)
}
