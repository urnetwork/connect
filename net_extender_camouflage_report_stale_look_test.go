package connect

import (
	"sync"
	"testing"
	"time"
)

// A look of the sender is stale when the account or the control changes under it
// (net_extender_camouflage_report.go, run). These hold one read of a look, its clock
// or its token, while the test makes the change, so each interleaving is the test's
// to choose and nothing waits on the scheduler.

// Holds one call of a wrapped function: once armed, the call after `skip` more waits
// until the test lets it go.
type testCamouflageReportGate struct {
	t       *testing.T
	held    chan struct{}
	release chan struct{}

	stateLock sync.Mutex
	// the calls to let pass before the held one; negative when not armed
	remaining int
}

func newTestCamouflageReportGate(t *testing.T) *testCamouflageReportGate {
	return &testCamouflageReportGate{
		t:         t,
		held:      make(chan struct{}),
		release:   make(chan struct{}),
		remaining: -1,
	}
}

// Called by the wrapped function before it does its work.
func (self *testCamouflageReportGate) pass() {
	hold := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		switch {
		case self.remaining < 0:
			return false
		case self.remaining == 0:
			self.remaining = -1
			return true
		default:
			self.remaining -= 1
			return false
		}
	}()
	if hold {
		self.held <- struct{}{}
		<-self.release
	}
}

// Holds the call after `skip` more, which `start` brings about, until `during` has
// run.
func (self *testCamouflageReportGate) hold(skip int, start func(), during func()) {
	self.t.Helper()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.remaining = skip
	}()
	start()
	select {
	case <-self.held:
	case <-time.After(30 * time.Second):
		self.t.Fatal("the sender made no such call")
	}
	during()
	self.release <- struct{}{}
}

// The sender's clock, which it reads first in each look, after it subscribed to
// the account and the control.
func (self *testCamouflageReportGate) wrapNow(settings *ExtenderCamouflageReporterSettings) {
	now := settings.Now
	settings.Now = func() time.Time {
		self.pass()
		return now()
	}
}

// The sender's token, which a look reads once, and a post once more.
func (self *testCamouflageReportGate) wrapByJwt(settings *ExtenderCamouflageReporterSettings) {
	byJwt := settings.ByJwt
	settings.ByJwt = func() string {
		self.pass()
		return byJwt()
	}
}

// The account changes while the sender looks: the look subscribed to the last
// account's generation and reads the next account's token. It sets no timer; the
// next look starts the new account once, and its timer brings the report. Before,
// the stale look set a timer and the change started the account over with a second
// one, so a timer fired for the first did not bring the report.
func TestExtenderCamouflageReporterParksOnceForAChangeDuringALook(t *testing.T) {
	gate := newTestCamouflageReportGate(t)
	harness := newTestCamouflageReportHarness(t, gate.wrapNow)
	harness.requireInactive("before it is on")
	gate.hold(0, func() {
		harness.reporter.SetEnabled(true)
	}, func() {
		harness.changeAccount("other-token")
	})
	wait := harness.requireParked("the new account's first look")
	harness.addCounts(func(counters *ExtenderTcpCamouflageClientStats) {
		counters.BothFailedCount = 3
	})
	post := harness.postAfter(wait, "the new account's report")
	if post.byJwt != "other-token" {
		t.Errorf("credential = %q", post.byJwt)
	}
	if count := post.args(t).Client.BothFailed; count != 3 {
		t.Errorf("reported %d, and the new account did 3", count)
	}
}

// The account changes while the sender looks at a report that is due: the look
// makes the last account's report and reads the next account's token. Nothing goes
// out under it; the report is dropped with everything counted, as an account change
// drops it, and the new account starts from nothing.
func TestExtenderCamouflageReporterNeverPostsALookStaleForAnAccountChange(t *testing.T) {
	gate := newTestCamouflageReportGate(t)
	harness := newTestCamouflageReportHarness(t, gate.wrapNow)
	wait := harness.enable()
	harness.addCounts(func(counters *ExtenderTcpCamouflageClientStats) {
		counters.BothFailedCount = 5
	})
	gate.hold(0, func() {
		harness.fireAfter(wait)
	}, func() {
		harness.changeAccount("other-token")
	})
	event := harness.next()
	if event.post != nil {
		t.Fatalf("the last account's report went out under %q", event.post.byJwt)
	}
	if !event.parked {
		t.Fatalf("event = %+v, want the new account's first look", event)
	}
	if stats := harness.reporter.Stats(); stats.DroppedCount != 1 || stats.AttemptCount != 0 {
		t.Errorf("stats = %+v", stats)
	}
}

// The account changes as the sender posts a report that was due: the look that made
// it had the last account, and the post reads the next account's token. Nothing
// goes out under it.
func TestExtenderCamouflageReporterNeverPostsUnderATokenReadAfterAChange(t *testing.T) {
	gate := newTestCamouflageReportGate(t)
	harness := newTestCamouflageReportHarness(t, gate.wrapByJwt)
	wait := harness.enable()
	harness.addCounts(func(counters *ExtenderTcpCamouflageClientStats) {
		counters.BothFailedCount = 5
	})
	// the look reads the token once, and the post a second time
	gate.hold(1, func() {
		harness.fireAfter(wait)
	}, func() {
		harness.changeAccount("other-token")
	})
	event := harness.next()
	if event.post != nil {
		t.Fatalf("the last account's report went out under %q", event.post.byJwt)
	}
	if !event.parked {
		t.Fatalf("event = %+v, want the new account's first look", event)
	}
	if stats := harness.reporter.Stats(); stats.DroppedCount != 1 || stats.AttemptCount != 0 {
		t.Errorf("stats = %+v", stats)
	}
}

// The sender is turned off while it looks at a report that is due, after the look
// read that it was on. Nothing goes out once it is off; the report is dropped.
func TestExtenderCamouflageReporterNeverPostsALookStaleForTurningOff(t *testing.T) {
	gate := newTestCamouflageReportGate(t)
	harness := newTestCamouflageReportHarness(t, gate.wrapByJwt)
	wait := harness.enable()
	harness.addCounts(func(counters *ExtenderTcpCamouflageClientStats) {
		counters.BothFailedCount = 5
	})
	// the look reads the token after it read that the sender is on
	gate.hold(0, func() {
		harness.fireAfter(wait)
	}, func() {
		harness.reporter.SetEnabled(false)
	})
	event := harness.next()
	if event.post != nil {
		t.Fatalf("a report went out after the sender was turned off")
	}
	if !event.inactive {
		t.Fatalf("event = %+v, want no schedule", event)
	}
	if stats := harness.reporter.Stats(); stats.DroppedCount != 1 || stats.AttemptCount != 0 {
		t.Errorf("stats = %+v", stats)
	}
}
