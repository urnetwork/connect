// A window with no exit asks for providers again soon after a listing the
// platform did not answer, and a platform that stays away is not asked much
// more often than before. Every identity and destination here is synthetic.
package connect

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// What an API request that gets no answer takes before it gives up, the
// client's own request deadline.
const unansweredListingTestTimeout = 15 * time.Second

var errUnansweredListingTest = errors.New("http request attempts exhausted")

// The test providers' generator, behind a platform that answers no listing
// asked before answersFrom. Such a listing fails at its request's deadline,
// also when the platform answers others by then.
type slowStartGenerator struct {
	*reraceGenerator

	answersFrom time.Time
}

func (self *slowStartGenerator) awaitAnswer() error {
	if time.Now().Before(self.answersFrom) {
		time.Sleep(unansweredListingTestTimeout)
		return errUnansweredListingTest
	}
	return nil
}

func (self *slowStartGenerator) NextDestinations(count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	if err := self.awaitAnswer(); err != nil {
		return nil, err
	}
	return self.reraceGenerator.NextDestinations(count, excludeDestinations, rankMode)
}

func (self *slowStartGenerator) NextDestinationsWithIpFamily(count int, excludeDestinations []MultiHopId, rankMode string, ipFamily IpFamilyFilter) (map[MultiHopId]DestinationStats, error) {
	if err := self.awaitAnswer(); err != nil {
		return nil, err
	}
	return self.reraceGenerator.NextDestinationsWithIpFamily(count, excludeDestinations, rankMode, ipFamily)
}

// The production multi client on a network whose first 14 s reach no platform.
// The first listing gives up at 15 s, as the pass that waits for it ends, and
// the platform has answered for a second by then. The next listing waits only
// for the failed one's retry, at most 1 s. Before, the pass deferred the next
// expansion by another 5-10 s, and the first exit came after 20 s or more.
func TestWindowFirstExitAfterAnUnansweredListing(t *testing.T) {
	// the process-wide message pool worker must not start inside the bubble
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := newReraceHarnessWithGenerator(t, []reraceExitSpec{{name: "a"}}, nil, func(g *reraceGenerator) MultiClientGenerator {
			return &slowStartGenerator{reraceGenerator: g, answersFrom: start.Add(14 * time.Second)}
		})
		firstExit := h.start.Sub(start)
		t.Logf("first live exit after %s", firstExit)
		if firstExit < unansweredListingTestTimeout {
			t.Fatalf("the first exit went live after %s, before the unanswered listing gave up", firstExit)
		}
		// the retry's 1 s and the exit's own evaluation
		if limit := unansweredListingTestTimeout + 2*time.Second; limit < firstExit {
			t.Fatalf("the first exit went live after %s, want at most %s", firstExit, limit)
		}
	})
}

// Every listing fails with err after delay. Each is stamped with its fake time.
type unansweredGenerator struct {
	testingEmptyMultiClientGenerator

	err   error
	delay time.Duration

	stateLock    sync.Mutex
	listingTimes []time.Time
}

func (self *unansweredGenerator) NextDestinations(count int, excludeDestinations []MultiHopId, rankMode string) (map[MultiHopId]DestinationStats, error) {
	self.stateLock.Lock()
	self.listingTimes = append(self.listingTimes, time.Now())
	self.stateLock.Unlock()
	time.Sleep(self.delay)
	return nil, self.err
}

// The platform's own rate limit, which it answers at once.
func refusedListingTestError() error {
	return &HttpStatusError{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests"}
}

// A platform that stays away for ten minutes, with the production enumerator
// and resize loops: the window excuses its first three passes, then defers as
// before, so it lists at most three times more than the 14 passes that the
// expansion backoff allows (TestDiscoveryWindowExpansionIsPacedAfterUnproductivePasses).
// A platform that refuses every listing for rate is paced the same.
func TestWindowWhoseListingsAreNeverAnsweredIsStillPaced(t *testing.T) {
	t.Run("no answer", func(t *testing.T) {
		checkUnansweredListingsArePaced(t, &unansweredGenerator{err: errUnansweredListingTest, delay: unansweredListingTestTimeout})
	})
	t.Run("refused for rate", func(t *testing.T) {
		checkUnansweredListingsArePaced(t, &unansweredGenerator{err: refusedListingTestError()})
	})
}

func checkUnansweredListingsArePaced(t *testing.T, generator *unansweredGenerator) {
	t.Helper()
	// the process-wide message pool worker must not start inside the bubble
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		log := newRecordingLogger()
		ctx, cancel := context.WithCancel(t.Context())
		window := outcomeTestWindow(ctx, log)
		window.cancel = cancel
		window.generator = generator
		window.windowSizeLimit = 1
		window.settings.EvaluationPoolMultiple = 1
		window.clientChannelArgs = make(chan *multiClientChannelArgs)
		window.contractStatusCallbacks = NewCallbackList[*contractStatusCallbackWorker]()
		window.budgetFailThrottle = newLogThrottle(window.settings.EvaluationFailureLogInterval)
		window.backendDegradedForTest = func() bool { return false }

		start := time.Now()
		var loops sync.WaitGroup
		loops.Add(2)
		go func() {
			defer loops.Done()
			window.randomEnumerateClientArgs()
		}()
		go func() {
			defer loops.Done()
			window.resize()
		}()
		excused := window.settings.DiscoveryExpandUnansweredMaxCount
		// the excused passes, and none of the next
		time.Sleep(time.Duration(excused)*window.settings.WindowExpandTimeout + window.settings.WindowExpandTimeout/2)
		if lines := log.linesWith("event=discovery_expand_deferred"); 0 < len(lines) {
			t.Errorf("one of the first %d unanswered passes deferred the expansion: %v", excused, lines)
		}
		time.Sleep(10*time.Minute - time.Since(start))
		cancel()
		loops.Wait()
		// a listing in flight outlives the window that asked for it
		time.Sleep(generator.delay)
		synctest.Wait()

		generator.stateLock.Lock()
		listingCount := len(generator.listingTimes)
		generator.stateLock.Unlock()
		deferredCount := len(log.linesWith("event=discovery_expand_deferred"))
		t.Logf("ten unanswered minutes: %d listings, %d deferrals", listingCount, deferredCount)
		if deferredCount == 0 {
			t.Fatal("a platform that stays away never deferred the expansion")
		}
		if limit := 14 + excused; limit < listingCount {
			t.Fatalf("%d listings in ten minutes, want at most %d", listingCount, limit)
		}
	})
}

// Which passes are excused, and until when.
func TestExpandPassThatOnlyWaitedForAnUnansweredListingIsRecognized(t *testing.T) {
	window := outcomeTestWindow(t.Context(), newRecordingLogger())
	maxCount := window.settings.DiscoveryExpandUnansweredMaxCount
	if maxCount <= 0 {
		t.Fatalf("the defaults excuse %d passes", maxCount)
	}
	// a pass during which `during` happened
	pass := func(during func()) bool {
		candidateCount := window.expandCandidateCount.Load()
		progressCount := window.unansweredListing.progressCount.Load()
		during()
		return window.expandPassOnlyUnansweredListing(candidateCount, progressCount)
	}
	nothing := func() {}

	if pass(nothing) {
		t.Fatal("a pass of a window that asked for nothing is excused")
	}
	if !pass(window.unansweredListing.noteAsked) {
		t.Fatal("a pass whose listing is still out counts against the providers")
	}
	// it failed, and the next is asked only as the next pass runs
	if !pass(nothing) {
		t.Fatal("a pass whose listing failed counts against the providers")
	}
	// the platform answered, but with a refusal, which lists no provider
	if !pass(func() {
		window.unansweredListing.noteAsked()
		window.recordEvaluationFailure(windowFailurePlatform, refusedListingTestError())
	}) {
		t.Fatal("a pass whose listing was refused for rate counts against the providers")
	}

	for name, during := range map[string]func(){
		"an answered listing": window.unansweredListing.noteAnswered,
		"an answered listing and an unanswered one": func() {
			window.unansweredListing.noteAnswered()
			window.unansweredListing.noteAsked()
		},
		"a mint and an unanswered listing": func() {
			window.unansweredListing.noteMintAsked()
			window.unansweredListing.noteAsked()
		},
		"a tried provider": func() {
			window.unansweredListing.noteAsked()
			window.expandCandidateCount.Add(1)
		},
	} {
		if pass(during) {
			t.Fatalf("a pass with %s is excused", name)
		}
	}

	// a bounded number in a row, until an answer or another network
	spell := func(name string) {
		t.Helper()
		window.unansweredListing.noteAsked()
		for i := range maxCount {
			if !pass(nothing) {
				t.Fatalf("%s: unanswered pass %d counts against the providers", name, i+1)
			}
		}
		for range 2 {
			if pass(nothing) {
				t.Fatalf("%s: more than %d unanswered passes in a row are excused", name, maxCount)
			}
		}
	}
	window.unansweredListing.noteAnswered()
	spell("after an answer")
	window.notifyNetworkChanged()
	spell("after a network change")

	// a window with an exit keeps its pacing
	window.unansweredListing.noteAnswered()
	window.unansweredListing.noteAsked()
	closeClient := addRegistrationBusyTestClient(t, window)
	if pass(nothing) {
		t.Fatal("a pass of a window with a usable exit is excused")
	}
	closeClient()
	if !pass(nothing) {
		t.Fatal("a pass after the exit ended counts against the providers")
	}
	window.settings.DiscoveryExpandUnansweredMaxCount = 0
	if pass(nothing) {
		t.Fatal("a window whose settings excuse none excused a pass")
	}
}
