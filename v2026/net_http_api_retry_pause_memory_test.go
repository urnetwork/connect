// What an API call holds while it waits before a retry of its own
// (net_http_api_memory.go): nothing. Its request's slot and count go back
// before the pause and its turn after a refusal, and its next request takes
// its own.
package connect

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// A strategy over the backstop's line whose /retried answers refusal once and
// then ok, and whose other routes answer ok; every request that reaches a
// route is counted by its path.
func newApiRetryPauseTestStrategy(t *testing.T, refusal func() *http.Response) (strategy *ClientStrategy, ledger *TransferMemoryBudget, otherReached *atomic.Int64) {
	t.Helper()
	var retried atomic.Int64
	otherReached = &atomic.Int64{}
	strategy = newBodyLedgerTestStrategy(t.Context(), func(request *http.Request) *http.Response {
		if request.URL.Path == "/retried" && retried.Add(1) == 1 {
			return refusal()
		}
		if request.URL.Path == "/other" {
			otherReached.Add(1)
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			Status:        "200 OK",
			Header:        http.Header{},
			ContentLength: 2,
			Body:          io.NopCloser(bytes.NewBufferString("{}")),
		}
	})
	ledger = NewTransferMemoryBudget(1024 * 1024)
	strategy.SetResponseBodyBudget(ledger)
	backstopSettings := DefaultMemoryBackstopSettings()
	backstopSettings.LineByteCount = 1024
	backstopSettings.Measure = func() ByteCount {
		return backstopSettings.LineByteCount + 1
	}
	strategy.SetMemoryBackstop(NewMemoryBackstop(backstopSettings))
	return strategy, ledger, otherReached
}

// Checks that the retried call holds nothing of the ledger during its pause,
// and that another request, over the backstop's line, goes on meanwhile
// rather than waiting for the retried call's slot.
func checkApiRetryPauseHoldsNothing(t *testing.T, strategy *ClientStrategy, ledger *TransferMemoryBudget, otherReached *atomic.Int64) {
	t.Helper()
	slots := strategy.responseBodyBudget.Load().requestSlots
	if used := slots.UsedByteCount(); used != 0 {
		t.Errorf("the call holds %d slots of the requests' limit during its retry pause, want none", used)
	}
	if held := ledger.HeldByteCount(); held != 0 {
		t.Errorf("the call holds %d in the ledger during its retry pause, want nothing", held)
	}
	otherDone := make(chan error, 1)
	go func() {
		var result map[string]any
		_, err := HttpGetWithStrategy(t.Context(), strategy, "https://api.example/other", "", &result, NewNoopApiCallback[*map[string]any]())
		otherDone <- err
	}()
	synctest.Wait()
	if reached := otherReached.Load(); reached != 1 {
		t.Fatalf("%d other requests reached the platform during the retry pause, want the other request, which waits for the paused call's slot", reached)
	}
	if err := <-otherDone; err != nil {
		t.Fatal(err)
	}
}

// Over the backstop's line the API requests go one at a time. A GET's call
// holds its memory until it decodes its answer, but a gateway's blip it
// retries after a pause leaves no answer to decode: it gives its slot back
// before the pause and its turn after a refusal, so another request goes on
// meanwhile. Before, the call's scope kept the slot through the pause and
// the rate limit's wait, and every other API request waited up to a second
// and a Retry-After for it.
func TestApiGetCallHoldsNothingDuringItsRetryPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategy, ledger, otherReached := newApiRetryPauseTestStrategy(t, func() *http.Response {
			return &http.Response{
				StatusCode:    http.StatusServiceUnavailable,
				Status:        "503 Service Unavailable",
				Header:        http.Header{},
				ContentLength: 4,
				Body:          io.NopCloser(bytes.NewBufferString("busy")),
			}
		})
		done := make(chan error, 1)
		go func() {
			var result map[string]any
			_, err := HttpGetWithStrategy(t.Context(), strategy, "https://api.example/retried", "", &result, NewNoopApiCallback[*map[string]any]())
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("the GET ended with %v before its retry", err)
		default:
		}
		checkApiRetryPauseHoldsNothing(t, strategy, ledger, otherReached)
		// the retry takes a slot of its own, held until its answer is decoded
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if held, used := ledger.HeldByteCount(), strategy.responseBodyBudget.Load().requestSlots.UsedByteCount(); held != 0 || used != 0 {
			t.Fatalf("after the calls the ledger holds %d and the limit %d slots", held, used)
		}
	})
}

// As TestApiGetCallHoldsNothingDuringItsRetryPause for an idempotent
// operation's POST, whose retries pause up to RetryMaxInterval within its
// deadline: the operation's call gives its slot back before each pause.
func TestApiIdempotentPostCallHoldsNothingDuringItsRetryPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategy, ledger, otherReached := newApiRetryPauseTestStrategy(t, func() *http.Response {
			body := `{"code":"` + idempotencyErrorCodeInProgress + `"}`
			return &http.Response{
				StatusCode:    http.StatusConflict,
				Status:        "409 Conflict",
				Header:        http.Header{},
				ContentLength: int64(len(body)),
				Body:          io.NopCloser(bytes.NewBufferString(body)),
			}
		})
		operation := NewIdempotentOperation(DefaultIdempotentOperationSettings())
		done := make(chan error, 1)
		go func() {
			_, err := HttpPostWithRawFunction(
				t.Context(),
				operation.HttpPostRaw(func(ctx context.Context, requestUrl string, requestBodyBytes []byte, byJwt string) ([]byte, error) {
					return HttpPostWithStrategyRaw(ctx, strategy, requestUrl, requestBodyBytes, byJwt)
				}),
				"https://api.example/retried",
				map[string]any{},
				"",
				&map[string]any{},
				NewNoopApiCallback[*map[string]any](),
			)
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("the POST ended with %v before its retry", err)
		default:
		}
		checkApiRetryPauseHoldsNothing(t, strategy, ledger, otherReached)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if held, used := ledger.HeldByteCount(), strategy.responseBodyBudget.Load().requestSlots.UsedByteCount(); held != 0 || used != 0 {
			t.Fatalf("after the calls the ledger holds %d and the limit %d slots", held, used)
		}
	})
}
