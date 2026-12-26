package connect

import (
	"context"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A request whose answer is small.
var smallAnswerTestTarget = &url.URL{Scheme: "https", Host: "api.example", Path: "/connect/control"}

// Asks for a contract's answer of byteCount, a small one.
func (self *canceledBodyWindowTest) getSmall(ctx context.Context, byteCount int) ([]byte, error) {
	return HttpGetWithStrategyRaw(ctx, self.strategy, fmt.Sprintf("%s?bytes=%d", smallAnswerTestTarget, byteCount), "")
}

// Large answers asked for at once while others hold the API share all arrive
// once it has room, and a small one arrives beside them at once, with an owner's
// ledger and between owners.
//
// Root cause: the answers that waited for their first room left their streams
// unread, each took a stream's window of the connection's, and nothing limited
// how many did. Eleven of them took all of the window, so neither the small
// answer nor the rest of those that then had room arrived, and every one ended at
// its request's timeout.
func TestLargeAnswersThatWaitForRoomDoNotStopTheOthers(t *testing.T) {
	const kib = 1024
	for _, test := range []struct {
		name        string
		answerCount int
		byteCount   int
		unsized     bool
		unowned     bool
	}{
		{name: "24 of 200 KiB", answerCount: 24, byteCount: 200 * kib},
		{name: "24 of 200 KiB between owners", answerCount: 24, byteCount: 200 * kib, unowned: true},
		{name: "32 of 40 KiB of unknown length", answerCount: 32, byteCount: 40 * kib, unsized: true},
		{name: "32 of 40 KiB of unknown length between owners", answerCount: 32, byteCount: 40 * kib, unsized: true, unowned: true},
	} {
		var smallErr error
		var smallTime time.Duration
		var failedCount, dialCount int64
		var arrivedByteCount, heldByteCount ByteCount
		synctest.Test(t, func(t *testing.T) {
			api := newCanceledBodyWindowTest(t)
			defer api.stop()
			if test.unowned {
				api.strategy.ReleaseResponseBodyBudget(api.budget)
			}
			if failure := api.smallAnswerFailure(t.Context()); failure != "" {
				t.Fatalf("before the answers, %s", failure)
			}
			connectedByteCount := api.arrivedByteCount.Load()
			// other reads hold the share
			share := api.strategy.responseBodyBudget.Load().share
			shareByteCount := share.TotalByteCount()
			if !share.TryReserve(shareByteCount) {
				t.Fatal("the other reads could not reserve")
			}
			query := fmt.Sprintf("bytes=%d", test.byteCount)
			if test.unsized {
				query += "&unsized"
			}
			errs := make([]error, test.answerCount)
			var answers sync.WaitGroup
			for i := range errs {
				answers.Add(1)
				go func() {
					defer answers.Done()
					body, err := api.get(t.Context(), query)
					if err == nil && len(body) != test.byteCount {
						err = fmt.Errorf("read %d bytes of %d", len(body), test.byteCount)
					}
					errs[i] = err
				}()
			}
			// what comes has come, and the answers wait for room
			synctest.Wait()
			arrivedByteCount = ByteCount(api.arrivedByteCount.Load() - connectedByteCount)

			startTime := time.Now()
			smallCtx, smallCancel := context.WithTimeout(t.Context(), time.Second)
			defer smallCancel()
			_, smallErr = api.getSmall(smallCtx, 4*kib)
			smallTime = time.Since(startTime)

			share.Release(shareByteCount)
			answers.Wait()
			for _, err := range errs {
				if err != nil {
					failedCount += 1
				}
			}
			dialCount = api.dialCount.Load()
			heldByteCount = share.HeldByteCount()
		})
		t.Logf("%s: %d KiB arrived while they waited; a small one after %s: %v; %d failed", test.name, arrivedByteCount/kib, smallTime, smallErr, failedCount)
		if smallErr != nil {
			t.Errorf("ANSWER_PLACES: %s: a small answer beside those that waited for room: %v", test.name, smallErr)
		}
		if failedCount != 0 {
			t.Errorf("ANSWER_PLACES: %s: %d did not arrive once the share had room", test.name, failedCount)
		}
		// more than a stream's window of the connection's 512 KiB stays free
		if most := ByteCount(448 * kib); most < arrivedByteCount {
			t.Errorf("ANSWER_PLACES: %s: the answers that wait hold %d KiB of the connection's window, want at most %d", test.name, arrivedByteCount/kib, most/kib)
		}
		if dialCount != 1 {
			t.Errorf("%s: the answers came over %d connections, want one", test.name, dialCount)
		}
		if heldByteCount != 0 {
			t.Errorf("%s: %d bytes are held once the answers returned", test.name, heldByteCount)
		}
	}
}
