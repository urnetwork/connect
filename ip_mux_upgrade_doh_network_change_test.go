package connect

// A network change in the middle of a session, while stalled tunnel DoH
// requests hold every request slot (UpgradeMux.NetworkChanged): the old
// path's requests are withdrawn, the new path's questions and its cold prober
// are admitted while the withdrawn requests have yet to return, and every
// attempt on the new path is capped well inside the question's deadline. On
// the Pixel logs of 2026-12-16 nothing resolved for about a minute after a
// Wi-Fi/cellular change with a healthy exit: the stalled requests kept their
// slots for the whole 60s question deadline, and the prober and every new
// question queued behind them.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The address the synthetic resolver answers every question with.
var testDohSwitchAddr = netip.MustParseAddr("192.0.2.1")

// What a testDohSwitchResolver saw.
type testDohSwitchStats struct {
	// stalled requests in flight
	stalledCount int
	// the stalled requests in flight when the prober's warm was admitted
	stalledAtWarm int
	// the most requests in flight at once
	maxInflightCount int
	// the most stalled requests with a live context in flight at a request
	// the resolver answered
	maxLiveStalledAtAnswer int
	// the most questions the mux had in flight at a request
	maxQuestionCount int
	// the longest time to its deadline of a request answered, and whether
	// one had none
	maxAnsweredTimeout time.Duration
	answeredUnbounded  bool
}

// A synthetic tunnel DoH resolver whose path can stall. While answering it
// answers every question with testDohSwitchAddr. While stalled a request
// blocks until its context ends, and then, unless the resolver honors
// cancellation, until release closes: a withdrawn request that is slow to
// return. It records what the mux sent it (testDohSwitchStats).
type testDohSwitchResolver struct {
	t *testing.T
	// the mux whose in-flight questions are sampled at each request
	mux *UpgradeMux

	answering        atomic.Bool
	honorsCancel     bool
	release          chan struct{}
	releaseOnce      sync.Once
	stalledEntered   chan context.Context
	stalledCanceled  chan context.Context
	stalledReturned  chan struct{}
	warmAdmitted     chan struct{}
	warmAdmittedOnce sync.Once

	stateLock sync.Mutex
	// the context of each stalled request in flight, and of each answered
	stalledCtxs  map[*http.Request]context.Context
	answeredCtxs map[*http.Request]context.Context
	stats        testDohSwitchStats
}

func newTestDohSwitchResolver(t *testing.T, mux *UpgradeMux, honorsCancel bool) *testDohSwitchResolver {
	return &testDohSwitchResolver{
		t:               t,
		mux:             mux,
		honorsCancel:    honorsCancel,
		release:         make(chan struct{}),
		stalledEntered:  make(chan context.Context, 1024),
		stalledCanceled: make(chan context.Context, 1024),
		stalledReturned: make(chan struct{}, 1024),
		warmAdmitted:    make(chan struct{}),
		stalledCtxs:     map[*http.Request]context.Context{},
		answeredCtxs:    map[*http.Request]context.Context{},
	}
}

// Releases the stalled requests that wait past their cancel. Idempotent.
func (self *testDohSwitchResolver) releaseStalled() {
	self.releaseOnce.Do(func() {
		close(self.release)
	})
}

func (self *testDohSwitchResolver) roundTrip(request *http.Request) (*http.Response, error) {
	ctx := request.Context()
	query := testingDohRequestQuery(self.t, request)
	var p dnsmessage.Parser
	if _, err := p.Start(query); err != nil {
		return nil, err
	}
	question, err := p.Question()
	if err != nil {
		return nil, err
	}
	name := strings.TrimSuffix(question.Name.String(), ".")
	answering := self.answering.Load()

	questionCount := func() int {
		self.mux.inflightLock.Lock()
		defer self.mux.inflightLock.Unlock()
		return len(self.mux.inflight)
	}()
	inflightCtxs := self.stalledCtxs
	if answering {
		inflightCtxs = self.answeredCtxs
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		inflightCtxs[request] = ctx
		stats := &self.stats
		stats.stalledCount = len(self.stalledCtxs)
		stats.maxInflightCount = max(stats.maxInflightCount, len(self.stalledCtxs)+len(self.answeredCtxs))
		stats.maxQuestionCount = max(stats.maxQuestionCount, questionCount)
		if !answering {
			return
		}
		liveStalledCount := 0
		for _, stalledCtx := range self.stalledCtxs {
			if stalledCtx.Err() == nil {
				liveStalledCount += 1
			}
		}
		stats.maxLiveStalledAtAnswer = max(stats.maxLiveStalledAtAnswer, liveStalledCount)
		if deadline, ok := ctx.Deadline(); ok {
			stats.maxAnsweredTimeout = max(stats.maxAnsweredTimeout, time.Until(deadline))
		} else {
			stats.answeredUnbounded = true
		}
		if name == dohWarmDomain {
			self.warmAdmittedOnce.Do(func() {
				stats.stalledAtWarm = len(self.stalledCtxs)
				close(self.warmAdmitted)
			})
		}
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(inflightCtxs, request)
		self.stats.stalledCount = len(self.stalledCtxs)
	}()

	if !answering {
		self.stalledEntered <- ctx
		<-ctx.Done()
		self.stalledCanceled <- ctx
		if !self.honorsCancel {
			<-self.release
		}
		self.stalledReturned <- struct{}{}
		return nil, ctx.Err()
	}
	recorder := httptest.NewRecorder()
	recorder.Header().Set("Content-Type", "application/dns-message")
	recorder.Write(testingDohPolicyWire(self.t, query, testingDohNoError(-1, testDohSwitchAddr)))
	response := recorder.Result()
	response.Request = request
	return response, nil
}

// What the resolver saw so far.
func (self *testDohSwitchResolver) snapshot() testDohSwitchStats {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.stats
}

// Receives count values from c, or fails the test after timeout.
func testDohSwitchReceive[T any](t *testing.T, c chan T, count int, timeout time.Duration, what string) []T {
	t.Helper()
	values := make([]T, 0, count)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for len(values) < count {
		select {
		case value := <-c:
			values = append(values, value)
		case <-timer.C:
			t.Fatalf("%s: %d of %d within %v", what, len(values), count, timeout)
		}
	}
	return values
}

// A dns memory target that funds the most questions the mux holds in flight,
// each an address question's flight with its two goroutines
// (DnsUpgradeSettings.MaxInflightQueries, FlightMemoryByteCount,
// FlightGoroutineMemoryByteCount), beside the wave's requests, the recovery
// slots and the flights' request headroom, each request with the dial it may
// start (dohRequestReserveByteCount): 3,200 KiB at the defaults. A question
// stays in flight across the network changes, its deadline an hour, so the
// questions of a test's changes add up to the cap; a target that funds fewer
// holds the new path's requests back in the memory target's order rather than
// at their request slots, which is not what these tests test.
func testDohSwitchMemoryTargetByteCount(dns *DnsUpgradeSettings) ByteCount {
	doh := DefaultDohSettings()
	flightByteCount := dns.FlightMemoryByteCount + 2*dns.FlightGoroutineMemoryByteCount
	requestCount := dns.DohHttpWaveSize + doh.NetworkChangeRecoverySlots + dns.FlightRequestHeadroomCount
	return ByteCount(dns.MaxInflightQueries)*flightByteCount + ByteCount(requestCount)*dohRequestReserveByteCount(doh)
}

// A mux with the synthetic resolver behind its tunnel DoH, no host fallback,
// a question deadline no test reaches, and a dns memory target as a device
// sets one, which opens the tunnel DoH's full wave of request slots
// (DnsUpgradeSettings.DohHttpWaveSize) and funds a test's every question's
// flight beside the wave's requests (testDohSwitchMemoryTargetByteCount). It is mid-session: its tunnel DoH has
// answered once, and the warm lease of that answer has passed, as on a phone
// left idle, so the tunnel DoH is cold without a cap before the change, as
// the field logs show it.
func newTestDohSwitchMux(t *testing.T, honorsCancel bool) (*UpgradeMux, *ipMuxRecorder, *testDohSwitchResolver) {
	t.Helper()
	mux, rec := newTestPresetMux(t, func(settings *UpgradeMuxSettings) {
		settings.Dns.ResolveTimeout = time.Hour
		settings.Dns.MemoryTarget = NewMemoryTarget(testDohSwitchMemoryTargetByteCount(settings.Dns))
	})
	resolver := newTestDohSwitchResolver(t, mux, honorsCancel)
	// runs before the mux closes, so a request that waits past its cancel
	// cannot hold the close
	t.Cleanup(resolver.releaseStalled)
	mux.mux.Tun().DohCache().remoteClient.httpClient.Transport = dohRoundTripperFunc(resolver.roundTrip)

	resolver.answering.Store(true)
	if _, addrs := testPresetReplyAnswers(t, testPresetQuery(t, mux, rec, "session.example", dnsmessage.TypeA, 0x5100)); !slices.Equal(addrs, []netip.Addr{testDohSwitchAddr}) {
		t.Fatalf("the session's first answer = %v, expected %s", addrs, testDohSwitchAddr)
	}
	if mux.tunnelDohCold() {
		t.Fatal("the tunnel DoH is cold after its first answer")
	}
	warmLease := mux.settings.Load().Dns.WarmLease
	mux.tunnelDohLastSuccessNanos.Store(time.Now().Add(-warmLease - time.Millisecond).UnixNano())
	if !mux.tunnelDohCold() {
		t.Fatal("the tunnel DoH is warm past its warm lease")
	}
	resolver.answering.Store(false)
	// what the session's first answer left is not the test's
	func() {
		resolver.stateLock.Lock()
		defer resolver.stateLock.Unlock()
		resolver.stats = testDohSwitchStats{}
	}()
	return mux, rec, resolver
}

// Root cause: a network change marked the tunnel DoH cold and closed only its
// idle connections. The requests in flight on the old path were never
// withdrawn, cold lifted the attempt cap to the whole question deadline, and
// new questions and the cold prober queued behind the stalled requests for
// their request slots, so nothing resolved until the stalled requests' 60s
// deadlines passed, even through a healthy exit. Pinned: every request of the
// old path is canceled by the change itself; the cold prober's warm and a new
// question are admitted and answered while the withdrawn requests still have
// not returned; every request on the new path ends within the network change
// attempt cap; the questions the withdrawn requests served are answered on
// the new path within their own deadline; and the live requests never exceed
// the request slots, nor all requests the slots and the recovery slots.
func TestUpgradeMuxNetworkChangeWithdrawsStalledTunnelDohAndAnswersNewQuestions(t *testing.T) {
	mux, rec, resolver := newTestDohSwitchMux(t, false)
	cache := mux.mux.Tun().DohCache()
	dns := mux.settings.Load().Dns
	waveSize := cap(cache.remoteClient.httpSem)
	if waveSize != dns.DohHttpWaveSize {
		t.Fatalf("the tunnel DoH has %d request slots, expected the %d of its wave", waveSize, dns.DohHttpWaveSize)
	}
	recoverySlotCount := cache.settings.NetworkChangeRecoverySlots
	attemptCap := dns.NetworkChangeAttemptTimeout
	if attemptCap <= 0 || dns.ResolveTimeout/2 < attemptCap {
		t.Errorf("network change attempt cap %v, expected one well inside the %v question deadline", attemptCap, dns.ResolveTimeout)
	}

	const questionCount = 16
	ids := make([]uint16, questionCount)
	for i := range questionCount {
		ids[i] = 0x5200 + uint16(i)
		testPresetSend(t, mux, fmt.Sprintf("stall-%02d.example", i), dnsmessage.TypeA, ids[i])
	}
	// every slot held by a stalled request; the other questions' requests
	// wait for a slot
	stalledCtxs := testDohSwitchReceive(t, resolver.stalledEntered, waveSize, 10*time.Second, "stalled requests in flight")
	if count := len(cache.remoteClient.httpSem); count != waveSize {
		t.Fatalf("%d request slots held, expected all %d", count, waveSize)
	}
	for _, stalledCtx := range stalledCtxs {
		if deadline, ok := stalledCtx.Deadline(); !ok || time.Until(deadline) <= dns.ResolveTimeout/2 {
			t.Fatal("a stalled request before the change ends early: not the cold phase without a cap")
		}
	}

	resolver.answering.Store(true)
	mux.NetworkChanged()

	for i, stalledCtx := range stalledCtxs {
		if stalledCtx.Err() == nil {
			t.Errorf("stalled request %d of the old path still has a live context after the change", i)
		} else if cause := context.Cause(stalledCtx); !errors.Is(cause, errDohNetworkChanged) {
			t.Errorf("stalled request %d ended with %v, expected the network change", i, cause)
		}
	}
	select {
	case <-resolver.warmAdmitted:
	case <-time.After(10 * time.Second):
		t.Fatal("the cold prober's warm was not admitted while the withdrawn requests held their slots")
	}
	if stalledAtWarm := resolver.snapshot().stalledAtWarm; stalledAtWarm != waveSize {
		t.Fatalf("%d withdrawn requests in flight at the prober's warm, expected all %d still blocked", stalledAtWarm, waveSize)
	}

	reply := testPresetQuery(t, mux, rec, "fresh.example", dnsmessage.TypeA, 0x5300)
	if reply == nil {
		t.Fatal("a question after the change was not answered while the withdrawn requests held their slots")
	}
	if _, addrs := testPresetReplyAnswers(t, reply); !slices.Equal(addrs, []netip.Addr{testDohSwitchAddr}) {
		t.Fatalf("the answer after the change = %v, expected %s", addrs, testDohSwitchAddr)
	}
	// the questions of the withdrawn requests, asked again on the new path
	for i, id := range ids {
		reply := testPresetAwait(t, mux, rec, fmt.Sprintf("stall-%02d.example", i), dnsmessage.TypeA, id)
		if reply == nil {
			t.Fatalf("question %d of the withdrawn requests failed with its deadline far off", i)
		}
		if _, addrs := testPresetReplyAnswers(t, reply); !slices.Equal(addrs, []netip.Addr{testDohSwitchAddr}) {
			t.Fatalf("question %d answered %v, expected %s", i, addrs, testDohSwitchAddr)
		}
	}
	if stalledCount := resolver.snapshot().stalledCount; stalledCount != waveSize {
		t.Fatalf("%d withdrawn requests in flight, expected the %d that never returned", stalledCount, waveSize)
	}

	resolver.releaseStalled()
	testDohSwitchReceive(t, resolver.stalledReturned, waveSize, 10*time.Second, "withdrawn requests returned")
	if !waitForCondition(10*time.Second, func() bool {
		return cache.lifecycle.withdrawnSlots() == 0 && len(cache.remoteClient.httpSem) == 0
	}) {
		t.Fatalf("the withdrawn requests hold %d slots after they returned (%d held), expected none", cache.lifecycle.withdrawnSlots(), len(cache.remoteClient.httpSem))
	}

	stats := resolver.snapshot()
	if stats.answeredUnbounded || attemptCap < stats.maxAnsweredTimeout {
		t.Errorf("a request after the change had %v to its deadline (unbounded %t), expected at most the %v cap", stats.maxAnsweredTimeout, stats.answeredUnbounded, attemptCap)
	}
	if 0 < stats.maxLiveStalledAtAnswer {
		t.Errorf("%d withdrawn requests still had a live context while the new path's ran, expected none", stats.maxLiveStalledAtAnswer)
	}
	if waveSize+recoverySlotCount < stats.maxInflightCount {
		t.Errorf("%d requests in flight at once, expected at most %d slots and %d recovery slots", stats.maxInflightCount, waveSize, recoverySlotCount)
	}
	if dns.MaxInflightQueries < stats.maxQuestionCount {
		t.Errorf("%d questions in flight, expected at most %d", stats.maxQuestionCount, dns.MaxInflightQueries)
	}
}

// The goroutines whose stacks run DoH resolution code.
func testDohSwitchGoroutineCount(t *testing.T) int {
	t.Helper()
	var stacks strings.Builder
	if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, stack := range strings.Split(stacks.String(), "\n\n") {
		if strings.Contains(stack, "connect.(*DohCache)") || strings.Contains(stack, "connect.(*dohClient)") {
			count += 1
		}
	}
	return count
}

// Repeated network changes while the tunnel DoH stays stalled, with new
// questions each time, never grow the DoH work past its caps: the requests in
// flight stay within the request slots and the recovery slots, the questions
// within MaxInflightQueries, and the DoH goroutines within the questions, the
// resolutions and the requests. A withdrawn request that returns at its
// cancel frees its slot for the new path; one that never returns keeps it,
// and the recovery slots stay the only addition.
func TestMemoryBoundTunnelDohAcrossNetworkChanges(t *testing.T) {
	// the DoH goroutines of other tests' owners, which this test's owners add
	// to and leave behind
	baseGoroutineCount := testDohSwitchGoroutineCount(t)
	for _, honorsCancel := range []bool{true, false} {
		func() {
			mux, _, resolver := newTestDohSwitchMux(t, honorsCancel)
			defer func() {
				resolver.releaseStalled()
				mux.Close()
				if !waitForCondition(10*time.Second, func() bool {
					return testDohSwitchGoroutineCount(t) <= baseGoroutineCount
				}) {
					t.Errorf("honors cancel %t: %d DoH goroutines after the mux closed, expected %d", honorsCancel, testDohSwitchGoroutineCount(t), baseGoroutineCount)
				}
			}()
			cache := mux.mux.Tun().DohCache()
			dns := mux.settings.Load().Dns
			waveSize := cap(cache.remoteClient.httpSem)
			recoverySlotCount := cache.settings.NetworkChangeRecoverySlots
			goroutineBound := baseGoroutineCount + dns.MaxInflightQueries + cap(cache.resolveSem) + waveSize + recoverySlotCount + 8
			// waits until stalledCount requests are stalled in flight
			waitStalled := func(change int, stalledCount int) {
				t.Helper()
				if !waitForCondition(10*time.Second, func() bool {
					return stalledCount <= resolver.snapshot().stalledCount
				}) {
					t.Fatalf("honors cancel %t change %d: %d stalled requests in flight, expected %d", honorsCancel, change, resolver.snapshot().stalledCount, stalledCount)
				}
			}

			const changeCount = 8
			const questionCount = 16
			nextId := uint16(0x5400)
			if honorsCancel {
				nextId = 0x5800
			}
			for change := range changeCount {
				for i := range questionCount {
					nextId += 1
					testPresetSend(t, mux, fmt.Sprintf("bound-%t-%d-%02d.example", honorsCancel, change, i), dnsmessage.TypeA, nextId)
				}
				switch {
				case honorsCancel || change == 0:
					// every slot held by a stalled request of this path, once
					// the withdrawn requests returned theirs
					waitStalled(change, waveSize)
				case change == 1:
					// the withdrawn requests keep every slot: the new path
					// stalls in the recovery slots alone
					waitStalled(change, waveSize+recoverySlotCount)
				}
				mux.NetworkChanged()
				if honorsCancel && !waitForCondition(10*time.Second, func() bool {
					return cache.lifecycle.withdrawnSlots() == 0
				}) {
					t.Fatalf("honors cancel %t change %d: the withdrawn requests hold %d slots, expected them returned", honorsCancel, change, cache.lifecycle.withdrawnSlots())
				}
				if count := testDohSwitchGoroutineCount(t); goroutineBound < count {
					t.Fatalf("honors cancel %t change %d: %d DoH goroutines, expected at most %d", honorsCancel, change, count, goroutineBound)
				}
				if count := len(cache.remoteClient.httpSem); waveSize < count {
					t.Fatalf("honors cancel %t change %d: %d request slots held of %d", honorsCancel, change, count, waveSize)
				}
			}
			stats := resolver.snapshot()
			if !honorsCancel && stats.stalledCount != waveSize+recoverySlotCount {
				t.Errorf("%d requests in flight after %d changes, expected the %d slots and %d recovery slots that never returned", stats.stalledCount, changeCount, waveSize, recoverySlotCount)
			}
			if waveSize+recoverySlotCount < stats.maxInflightCount {
				t.Errorf("honors cancel %t: %d requests in flight at once, expected at most %d slots and %d recovery slots", honorsCancel, stats.maxInflightCount, waveSize, recoverySlotCount)
			}
			if dns.MaxInflightQueries < stats.maxQuestionCount {
				t.Errorf("honors cancel %t: %d questions in flight, expected at most %d", honorsCancel, stats.maxQuestionCount, dns.MaxInflightQueries)
			}
		}()
	}
}
