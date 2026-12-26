// Operation boundaries at the retry timer and the strategy's transport handoff.
package connect

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// An overslept retry loses the right to invoke even a local transport.
func TestIdempotentOperationLateRetryTimer(t *testing.T) {
	settings := DefaultIdempotentOperationSettings()
	for _, extra := range []time.Duration{0, time.Second} {
		clock := newIdempotencyTestClock()
		lost := errors.New("synthetic missing answer")
		transport := &idempotencyTestTransport{outcomes: []error{lost}}
		operation := newIdempotentOperation(settings, clock.Now, func(time.Duration) <-chan time.Time {
			return clock.After(settings.Timeout + extra)
		})
		post := operation.HttpPostRaw(transport.post)
		for range 2 {
			body, err := post(t.Context(), idempotencyTestUrl, nil, "")
			if body != nil || !errors.Is(err, ErrIdempotentOperationFailed) || !errors.Is(err, lost) || len(transport.sent()) != 1 {
				t.Fatalf("overshoot %s, attempts %d, answer %q, error %v", extra, len(transport.sent()), body, err)
			}
		}
	}
	clock := newIdempotencyTestClock()
	transport := &idempotencyTestTransport{onSend: func(int) { clock.advance(settings.Timeout) }}
	post := newIdempotencyTestOperation(settings, clock).HttpPostRaw(transport.post)
	if _, err := post(t.Context(), idempotencyTestUrl, nil, ""); err != nil {
		t.Fatalf("discarded in-flight answer, %v", err)
	}
}

// Cancel on the first clock read after the retry timer fired. Only the
// timer is ready in the select. The live key is reusable by a new caller.
func TestIdempotentOperationCanceledRetryWake(t *testing.T) {
	clock := newIdempotencyTestClock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lost := errors.New("synthetic missing answer")
	transport := &idempotencyTestTransport{outcomes: []error{lost}}
	woke := false
	operation := newIdempotentOperation(DefaultIdempotentOperationSettings(), func() time.Time {
		if woke {
			cancel()
		}
		return clock.Now()
	}, func(wait time.Duration) <-chan time.Time {
		woke = true
		return clock.After(wait)
	})
	post := operation.HttpPostRaw(transport.post)
	if _, err := post(ctx, idempotencyTestUrl, nil, ""); !errors.Is(err, lost) || len(transport.sent()) != 1 {
		t.Fatalf("canceled retry attempted, %v", err)
	}
	if _, err := post(t.Context(), idempotencyTestUrl, nil, ""); err != nil || len(transport.sent()) != 2 {
		t.Fatalf("live operation ended, %v", err)
	}
}

// A parse or hello construction error cannot have written the post. The
// composed strategy preserves the original error and never retries it.
func TestIdempotentOperationLocalPostFailures(t *testing.T) {
	strategy, ledger := newApiMemoryTestStrategy(t, func(*http.Request) { t.Error("unexpected handoff") })
	for _, target := range []string{"https://api.example/%zz", "/no-origin"} {
		clock := newIdempotencyTestClock()
		start := clock.Now()
		attempts := 0
		operation := newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
		post := operation.HttpPostRaw(func(ctx context.Context, requestUrl string, body []byte, credential string) ([]byte, error) {
			attempts++
			return HttpPostWithStrategyRaw(ctx, strategy, requestUrl, body, credential)
		})
		_, err := post(t.Context(), target, nil, "")
		var cause *url.Error
		var unsent *RequestNotSentError
		if !errors.As(err, &unsent) || !errors.As(err, &cause) || cause.Error() != err.Error() || errors.Is(err, ErrIdempotentOperationFailed) || attempts != 1 || !start.Equal(clock.Now()) {
			t.Fatalf("target %q, attempts %d, error %v", target, attempts, err)
		}
		if _, err := post(t.Context(), target, nil, ""); !errors.Is(err, ErrIdempotentOperationEnded) || ledger.HeldByteCount() != 0 {
			t.Fatalf("unfinished local refusal, %v", err)
		}
	}
}

// A full slot pool cancels the admitted call before any transport attempt.
// A local error after an earlier ambiguous send cannot settle that send.
func TestIdempotentOperationAdmissionAndPriorWrite(t *testing.T) {
	strategy, _ := newApiMemoryTestStrategy(t, func(*http.Request) { t.Error("unexpected handoff") })
	slots := strategy.apiMemoryShare().requestSlots
	if !slots.TryReserve(slots.TotalByteCount()) {
		t.Fatal("slot reservation failed")
	}
	defer slots.Release(slots.TotalByteCount())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	strategy.settings.apiMemoryWaitForTest = cancel
	clock := newIdempotencyTestClock()
	op := newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
	post := op.HttpPostRaw(func(ctx context.Context, target string, body []byte, credential string) ([]byte, error) {
		return HttpPostWithStrategyRaw(ctx, strategy, target, body, credential)
	})
	_, err := post(ctx, idempotencyTestUrl, nil, "")
	var unsent *RequestNotSentError
	if !errors.As(err, &unsent) || !errors.Is(err, context.Canceled) || op.sent {
		t.Fatalf("admission failure %v, sent %v", err, op.sent)
	}
	attempts := 0
	op = newIdempotencyTestOperation(DefaultIdempotentOperationSettings(), clock)
	post = op.HttpPostRaw(func(ctx context.Context, target string, body []byte, credential string) ([]byte, error) {
		attempts++
		if attempts == 1 {
			return nil, errors.New("synthetic missing answer")
		}
		return HttpPostWithStrategyRaw(ctx, strategy, target, body, credential)
	})
	if _, err := post(t.Context(), "https://api.example/%zz", nil, ""); !errors.Is(err, ErrIdempotentOperationFailed) || attempts < 2 {
		t.Fatalf("local failure settled earlier write after %d attempts, %v", attempts, err)
	}
}
