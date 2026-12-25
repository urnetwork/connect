package connect

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

// On 2026-12-21 network operators removed thousands of clients that were running
// extenders, and the extenders kept posting: every loop met the 401 of a removed
// client as a failure to retry, the ping reports every thirty seconds, for as long as
// the process ran. The operator also revoked their keys, which had every one of them
// post at once.

const (
	testRemovedJwt  = "removed-client-token"
	testSignedInJwt = "signed-in-again-token"
)

// An activator whose operator can refuse its token, and whose passes are waited for
// by the wait each one ends in: the address check the other fixture tests wait for
// asks the operator, which a refused token stops as well.
type testTokenActivatorFixture struct {
	*testActivatorFixture
	waits chan time.Duration

	tokenLock sync.Mutex
	byJwt     string
}

func newTestTokenActivatorFixture(
	t *testing.T,
	configure func(settings *ExtenderActivatorSettings),
) *testTokenActivatorFixture {
	t.Helper()
	fixture := &testTokenActivatorFixture{
		waits: make(chan time.Duration, 4096),
		byJwt: testRemovedJwt,
	}
	fixture.testActivatorFixture = newTestActivatorFixture(t, func(settings *ExtenderActivatorSettings) {
		settings.ByJwt = fixture.currentJwt
		settings.PassAfter = func(wait time.Duration) <-chan time.Time {
			fixture.waits <- wait
			return nil
		}
		// a resume check is a wait too
		settings.ResumeMinSleep = 0
		if configure != nil {
			configure(settings)
		}
	})
	return fixture
}

func (self *testTokenActivatorFixture) currentJwt() string {
	self.tokenLock.Lock()
	defer self.tokenLock.Unlock()
	return self.byJwt
}

func (self *testTokenActivatorFixture) setJwt(byJwt string) {
	self.tokenLock.Lock()
	defer self.tokenLock.Unlock()
	self.byJwt = byJwt
}

func (self *testTokenActivatorFixture) nextWait() time.Duration {
	self.t.Helper()
	select {
	case wait := <-self.waits:
		return wait
	case <-time.After(30 * time.Second):
		self.t.Fatal("the activator did not run a pass")
		return 0
	}
}

// Moves the clock and waits for the end of a pass that started after it, whose wait it
// returns. The first pass to end after the first wake may have started before the
// clock moved; the one after it did not.
func (self *testTokenActivatorFixture) pass(d time.Duration) time.Duration {
	self.t.Helper()
	self.clock.advance(d)
	for {
		select {
		case <-self.waits:
			continue
		default:
		}
		break
	}
	self.wake()
	self.nextWait()
	self.wake()
	return self.nextWait()
}

func (self *testTokenActivatorFixture) expectPostCounts(what string, count4 int, count6 int) {
	self.t.Helper()
	if got4, got6 := self.operator.postCount(4), self.operator.postCount(6); got4 != count4 || got6 != count6 {
		self.t.Fatalf("%s: posts = %d v4 and %d v6, expected %d and %d", what, got4, got6, count4, count6)
	}
}

// The operator removes the client, and the next tick is refused: one post tells the
// host, and no trigger or hold makes another within the day, on either family.
func TestExtenderActivatorPostsARefusedTokenOnce(t *testing.T) {
	for _, c := range []struct {
		name      string
		configure func(settings *ExtenderActivatorSettings)
		// the posts to each family's url at the start, and once the token is refused
		start4, start6, refused4, refused6 int
	}{
		{name: "family urls", start4: 1, start6: 1, refused4: 2, refused6: 1},
		{
			name: "the plain url",
			configure: func(settings *ExtenderActivatorSettings) {
				settings.ApiUrl = settings.ApiUrlV4
				settings.ApiUrlV4 = ""
				settings.ApiUrlV6 = ""
			},
			start4: 1, refused4: 2,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			fixture := newTestTokenActivatorFixture(t, c.configure)
			fixture.pass(0)
			fixture.expectPostCounts("at start", c.start4, c.start6)

			fixture.operator.setRefusedJwt(testRemovedJwt)
			fixture.pass(24 * time.Hour)
			fixture.expectPostCounts("at the refused tick", c.refused4, c.refused6)
			for _, family := range fixture.activator.Status().Families {
				if family.Activated || family.LastError != extenderActivateTokenRefusedMessage || family.LastRefused {
					t.Fatalf("v%d status = %+v, expected the refused token", family.IpVersion, family)
				}
			}

			for len(fixture.operator.hellos) != 0 {
				<-fixture.operator.hellos
			}
			for range 20 {
				fixture.pass(time.Hour)
			}
			fixture.expectPostCounts("after twenty hours", c.refused4, c.refused6)
			fixture.networkChanged()
			fixture.pass(time.Minute)
			fixture.expectPostCounts("after a network change", c.refused4, c.refused6)
			if _, err := fixture.directory.ApplyRevocation(signTestRevocation(
				t, fixture.operator.rootPrivateKey, fixture.publicKey, fixture.clock.Now())); err != nil {
				t.Fatal(err)
			}
			fixture.pass(time.Minute)
			fixture.pass(time.Hour)
			fixture.expectPostCounts("after the key's revocation", c.refused4, c.refused6)
			if count := len(fixture.operator.hellos); count != 0 {
				t.Fatalf("%d address checks under a refused token", count)
			}
		})
	}
}

// Root cause: a pass reads its clock once, before it takes what woke it, and a refusal
// that another loop met in between lay ahead of that clock. It counted as none, so the
// pass posted under the refused token, once for every family. Observable: a network
// change right after another loop's 401 posts nothing, though the clock of the pass
// is behind the refusal, and every family says why.
func TestExtenderActivatorHoldsATokenRefusedAfterItsPassBegan(t *testing.T) {
	tokenRefusal := NewExtenderTokenRefusal()
	fixture := newTestTokenActivatorFixture(t, func(settings *ExtenderActivatorSettings) {
		settings.TokenRefusal = tokenRefusal
		settings.Now = time.Now
	})
	fixture.pass(0)
	fixture.expectPostCounts("at start", 1, 1)

	// ahead of every clock the passes below read
	refused := &HttpStatusError{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"}
	if !tokenRefusal.Observe(testRemovedJwt, refused, time.Now().Add(time.Hour)) {
		t.Fatal("a 401 did not refuse its token")
	}
	fixture.networkChanged()
	fixture.pass(0)
	fixture.expectPostCounts("after another loop's 401", 1, 1)
	for _, family := range fixture.activator.Status().Families {
		if family.Activated || family.LastError != extenderActivateTokenRefusedMessage {
			t.Fatalf("v%d status = %+v, expected the refused token", family.IpVersion, family)
		}
	}
}

// A host that signs in again activates every family under its new token, at once when
// it says so and within the floor when nothing does.
func TestExtenderActivatorPostsANewTokenAfterARefusal(t *testing.T) {
	for _, told := range []bool{true, false} {
		t.Run(fmt.Sprintf("told %t", told), func(t *testing.T) {
			fixture := newTestTokenActivatorFixture(t, nil)
			fixture.operator.setRefusedJwt(testRemovedJwt)
			fixture.pass(24 * time.Hour)
			wait := fixture.pass(time.Hour)
			if DefaultExtenderActivatorSettings().MinBackoff < wait {
				t.Fatalf("the next look for a token is in %s", wait)
			}
			before4, before6 := fixture.operator.postCount(4), fixture.operator.postCount(6)
			for len(fixture.operator.posts) != 0 {
				<-fixture.operator.posts
			}

			fixture.setJwt(testSignedInJwt)
			if told {
				fixture.activator.TokenChanged()
			} else {
				fixture.pass(wait)
			}
			for _, ipVersion := range []int{4, 6} {
				if post := fixture.waitPost(); post.ipVersion != ipVersion || post.byJwt != testSignedInJwt || post.postTime != fixture.clock.Now() {
					t.Fatalf("post = v%d with %q at %s", post.ipVersion, post.byJwt, post.postTime)
				}
			}
			fixture.pass(time.Minute)
			fixture.expectPostCounts("after the new token", before4+1, before6+1)
			for _, family := range fixture.activator.Status().Families {
				if !family.Activated || family.LastError != "" {
					t.Fatalf("v%d status = %+v, expected activated", family.IpVersion, family)
				}
			}
		})
	}
}

// A refusal the operator got wrong ends within the day for a host whose token never
// changes, at one post a day while it stands.
func TestExtenderActivatorTriesARefusedTokenOnceADay(t *testing.T) {
	fixture := newTestTokenActivatorFixture(t, nil)
	fixture.pass(0)
	fixture.operator.setRefusedJwt(testRemovedJwt)
	fixture.pass(24 * time.Hour)
	fixture.expectPostCounts("at the refused tick", 2, 1)
	fixture.pass(23 * time.Hour)
	fixture.expectPostCounts("within the day", 2, 1)
	fixture.pass(time.Hour)
	fixture.expectPostCounts("a day later", 3, 1)

	fixture.operator.setRefusedJwt("")
	fixture.pass(23 * time.Hour)
	fixture.expectPostCounts("within the second day", 3, 1)
	fixture.pass(time.Hour)
	fixture.expectPostCounts("once the operator takes the token", 4, 2)
}

// The mesh tells every host of a revoked key within moments, so each posts after its
// own draw rather than at once.
func TestExtenderActivatorSpreadsThePostOfARevocation(t *testing.T) {
	draws := make(chan time.Duration, 16)
	fixture := newTestTokenActivatorFixture(t, func(settings *ExtenderActivatorSettings) {
		settings.RevokedPostJitter = 0
		settings.postJitterForTest = func(maxJitter time.Duration) time.Duration {
			draws <- maxJitter
			return 3 * time.Minute
		}
	})
	fixture.pass(0)
	fixture.expectPostCounts("at start", 1, 1)
	// a revocation no newer than the record it names is not one
	fixture.clock.advance(time.Minute)
	if _, err := fixture.directory.ApplyRevocation(signTestRevocation(
		t, fixture.operator.rootPrivateKey, fixture.publicKey, fixture.clock.Now())); err != nil {
		t.Fatal(err)
	}
	fixture.pass(0)
	for range 2 {
		select {
		case maxJitter := <-draws:
			if maxJitter != 5*time.Minute {
				t.Fatalf("the spread is %s", maxJitter)
			}
		default:
			t.Fatal("the pass posted a family without a draw of its own")
		}
	}
	fixture.pass(3*time.Minute - time.Second)
	fixture.expectPostCounts("before the draw", 1, 1)
	fixture.pass(time.Second)
	fixture.expectPostCounts("at the draw", 2, 2)
	if state := fixture.directoryState(testActivateIpv4); state != ExtenderStateActive {
		t.Fatalf("state after the post = %q, expected active", state)
	}
}

// A batch under a refused token is dropped with it, and so is each one after it until
// the host has another token.
func TestExtenderPingReporterStopsWhileItsTokenIsRefused(t *testing.T) {
	var stateLock sync.Mutex
	byJwt := testRemovedJwt
	postCounts := map[string]int{}
	posted := make(chan string, 1024)
	currentJwt := func() string {
		stateLock.Lock()
		defer stateLock.Unlock()
		return byJwt
	}
	reporter := newTestPingReporter(t, newTestPingPosts(), func(settings *ExtenderPingReporterSettings) {
		settings.MaxBatchCount = 1
		settings.FlushTimeout = time.Millisecond
		settings.ByJwt = currentJwt
		settings.Post = func(ctx context.Context, args *ExtenderPingReportArgs) (*ExtenderPingReportResult, error) {
			postJwt := currentJwt()
			stateLock.Lock()
			postCounts[postJwt] += 1
			stateLock.Unlock()
			posted <- postJwt
			if postJwt == testRemovedJwt {
				return nil, &HttpStatusError{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"}
			}
			return &ExtenderPingReportResult{Accepted: len(args.Pings)}, nil
		}
	})
	report := testPingReportWithRtt(t, 7)
	reporter.Report(report)
	select {
	case <-posted:
	case <-time.After(30 * time.Second):
		t.Fatal("the report was not posted")
	}
	for range 5 {
		reporter.Report(report)
		deadline := time.Now().Add(30 * time.Second)
		for reporter.PendingCount() != 0 {
			if deadline.Before(time.Now()) {
				t.Fatal("a batch was kept for a refused token")
			}
			select {
			case postJwt := <-posted:
				t.Fatalf("posted again with %q", postJwt)
			case <-time.After(time.Millisecond):
			}
		}
	}
	func() {
		stateLock.Lock()
		defer stateLock.Unlock()
		byJwt = testSignedInJwt
	}()
	reporter.Report(report)
	select {
	case postJwt := <-posted:
		if postJwt != testSignedInJwt {
			t.Fatalf("posted again with %q", postJwt)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("nothing was posted with the new token")
	}
	stateLock.Lock()
	defer stateLock.Unlock()
	if postCounts[testRemovedJwt] != 1 {
		t.Fatalf("%d posts with the refused token", postCounts[testRemovedJwt])
	}
}

// The camouflage report is neither retried nor made again while its token is refused,
// and what was counted meanwhile goes out under the next one.
func TestExtenderCamouflageReporterStopsWhileItsTokenIsRefused(t *testing.T) {
	harness := newTestCamouflageReportHarness(t, nil)
	wait := harness.enable()
	count := func() {
		harness.addCounts(func(counters *ExtenderTcpCamouflageClientStats) {
			counters.RefusedCount += 1
		})
	}
	count()
	harness.postAfter(wait, "the report").fail(
		&HttpStatusError{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"})
	for i := range 3 {
		wait := harness.requireParked("refused")
		if wait != 6*time.Hour {
			t.Fatalf("wait %d = %s", i, wait)
		}
		count()
		if i == 2 {
			harness.setByJwt(testSignedInJwt)
		}
		harness.fireAfter(wait)
	}
	post := harness.requirePost("the report under the new token")
	if post.byJwt != testSignedInJwt {
		t.Fatalf("posted with %q", post.byJwt)
	}
	if client := post.args(t).Client; client == nil || client.Refused != 3 {
		t.Fatalf("client counts = %+v, expected the three counted meanwhile", client)
	}
	post.answer(ExtenderCamouflageReportAccepted)
	harness.requireParked("delivered")
	if stats := harness.reporter.Stats(); stats.AttemptCount != 2 || stats.RefusedCount != 1 || stats.DeliveredCount != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestExtenderTokenRefusal(t *testing.T) {
	refused := &HttpStatusError{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"}
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	tokenRefusal := NewExtenderTokenRefusal()
	if tokenRefusal.Refused("", now) || tokenRefusal.Refused("a", now) {
		t.Fatal("refused before the operator said so")
	}
	if tokenRefusal.Observe("", refused, now) || tokenRefusal.Refused("", now) {
		t.Fatal("a request without a token refused one")
	}
	if tokenRefusal.Observe("a", errors.New("the operator is away"), now) || tokenRefusal.Refused("a", now) {
		t.Fatal("a failed request refused its token")
	}
	if !tokenRefusal.Observe("a", refused, now) {
		t.Fatal("a 401 did not refuse its token")
	}
	for _, c := range []struct {
		byJwt   string
		elapsed time.Duration
		refused bool
	}{
		{byJwt: "a", refused: true},
		{byJwt: "b"},
		{byJwt: "a", elapsed: ExtenderTokenRefusalTimeout - time.Second, refused: true},
		{byJwt: "a", elapsed: ExtenderTokenRefusalTimeout},
		// a clock set back behind the refusal
		{byJwt: "a", elapsed: -time.Second},
	} {
		if got := tokenRefusal.Refused(c.byJwt, now.Add(c.elapsed)); got != c.refused {
			t.Fatalf("refused(%q after %s) = %t", c.byJwt, c.elapsed, got)
		}
	}
}

// Only a failure whose every cause is a 401 is the operator's word on the token.
func TestHttpTokenRefused(t *testing.T) {
	status := func(statusCode int) error {
		return &HttpStatusError{StatusCode: statusCode, Status: http.StatusText(statusCode)}
	}
	for _, c := range []struct {
		name    string
		err     error
		refused bool
	}{
		{name: "none"},
		{name: "401", err: status(http.StatusUnauthorized), refused: true},
		{name: "a wrapped 401", err: fmt.Errorf("post: %w", status(http.StatusUnauthorized)), refused: true},
		{name: "every attempt 401", err: errors.Join(status(http.StatusUnauthorized), status(http.StatusUnauthorized)), refused: true},
		{name: "a 401 and a timeout", err: errors.Join(status(http.StatusUnauthorized), context.DeadlineExceeded)},
		{name: "403", err: status(http.StatusForbidden)},
		{name: "503", err: status(http.StatusServiceUnavailable)},
		{name: "a nil status", err: (*HttpStatusError)(nil)},
		{name: "a timeout", err: context.DeadlineExceeded},
	} {
		if got := httpTokenRefused(c.err); got != c.refused {
			t.Errorf("%s: refused = %t, expected %t", c.name, got, c.refused)
		}
	}
}
