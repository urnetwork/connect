package connect

// The pace of a serial request's resends (SerialRetryMinTimeout). A far side
// that answers the hello and takes the request, then closes the connection
// without an answer, as a server whose handler fails, a proxy or a middlebox
// can, made the serial loop send the request and a hello again at once, as
// fast as the client could, for the whole request budget: over a thousand
// times a second. These run on fake time, so every send's time is exact. A
// loop with no pause cannot advance fake time, so each test stops the call at
// the first send past the ones it expects, and fails rather than hangs.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// What the far side of a resend pace test received: each POST's time from
// the start and its key.
type resendPaceTestPosts struct {
	stateLock sync.Mutex
	times     []time.Duration
	keys      []string
}

func (self *resendPaceTestPosts) add(offset time.Duration, key string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.times = append(self.times, offset)
	self.keys = append(self.keys, key)
	return len(self.times)
}

func (self *resendPaceTestPosts) seen() ([]time.Duration, []string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]time.Duration{}, self.times...), append([]string{}, self.keys...)
}

// A strategy whose one route has delivered before, on a far side that
// answers every hello and answers the POST with `answer`, given the POST's
// count from 1. A nil answer closes the connection after taking the POST: the
// transport's error with no response. The POST past `maxPostCount` cancels
// the caller's ctx and is refused, so a loop with no pause ends.
func newResendPaceTestStrategy(
	ctx context.Context,
	settings *ClientStrategySettings,
	start time.Time,
	posts *resendPaceTestPosts,
	maxPostCount int,
	cancel context.CancelFunc,
	answer func(postCount int) *http.Response,
) *ClientStrategy {
	dialer := &clientDialer{
		description:     "dropping",
		minimumWeight:   1,
		successCount:    1,
		lastSuccessTime: time.Now(),
		settings:        settings,
		httpClient: &http.Client{Transport: serialTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			if request.Body != nil {
				io.Copy(io.Discard, request.Body)
				request.Body.Close()
			}
			if request.Method == http.MethodGet {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     http.Header{},
					Body:       io.NopCloser(bytes.NewBufferString("ok")),
					Request:    request,
				}, nil
			}
			postCount := posts.add(time.Since(start), request.Header.Get(UrIdempotencyKeyHeader))
			if maxPostCount < postCount {
				cancel()
				return nil, context.Canceled
			}
			if response := answer(postCount); response != nil {
				response.Request = request
				return response, nil
			}
			// taken, then the connection closed without an answer
			return nil, io.EOF
		})},
	}
	return &ClientStrategy{
		ctx:               ctx,
		log:               NewNoopLogger(),
		settings:          settings,
		dialers:           map[*clientDialer]bool{dialer: true},
		extenderIpSecrets: map[netip.Addr]string{},
	}
}

// The settings the pace tests use: the defaults, a pace of 500 ms that
// doubles to 5 s (SerialRetryMinTimeout, SerialRetryMaxTimeout), which the
// expected times below follow, with the default request budget written out.
func newResendPaceTestSettings() *ClientStrategySettings {
	settings := DefaultClientStrategySettings()
	settings.RequestTimeout = 15 * time.Second
	return settings
}

// A keyed POST whose answers keep getting lost is sent again at once, once,
// and then no sooner than the pace after the start of the round before,
// doubling to its cap: seven sends in the 15 s budget, all with the call's
// key, where the loop sent it over a thousand times a second.
func TestHttpSerialPacesTheResendsOfAKeyedPostWhoseAnswersAreLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategyCtx, strategyCancel := context.WithCancel(t.Context())
		defer strategyCancel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		key := "synthetic-resend-pace-key"
		start := time.Now()
		wantTimes := []time.Duration{
			0,
			0,
			500 * time.Millisecond,
			1500 * time.Millisecond,
			3500 * time.Millisecond,
			7500 * time.Millisecond,
			12500 * time.Millisecond,
		}
		posts := &resendPaceTestPosts{}
		strategy := newResendPaceTestStrategy(strategyCtx, newResendPaceTestSettings(), start, posts, len(wantTimes), cancel, func(int) *http.Response {
			return nil
		})

		_, err := HttpPostWithStrategyRaw(WithIdempotencyKey(ctx, key), strategy, "https://api.example/synthetic-keyed", []byte(`{"synthetic":true}`), "")
		elapsed := time.Since(start)
		times, keys := posts.seen()
		if err == nil {
			t.Fatal("a POST whose every answer was lost succeeded")
		}
		if len(times) != len(wantTimes) {
			t.Fatalf("the POST was sent %d times in %s, at %v; want %d, at %v", len(times), elapsed, times, len(wantTimes), wantTimes)
		}
		for i := range wantTimes {
			if times[i] != wantTimes[i] {
				t.Fatalf("the POST was sent at %v, want %v", times, wantTimes)
			}
			if keys[i] != key {
				t.Fatalf("send %d carried key %q, want the call's %q", i+1, keys[i], key)
			}
		}
		if elapsed != 15*time.Second {
			t.Fatalf("the call ended after %s, want its budget of 15s", elapsed)
		}
	})
}

// The resend the idempotency design relies on stays at once: a POST whose
// first answer was lost is sent again, with its key, as soon as the hello
// finds the route, and gets its answer then.
func TestHttpSerialResendsAKeyedPostWhoseAnswerWasLostAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategyCtx, strategyCancel := context.WithCancel(t.Context())
		defer strategyCancel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		key := "synthetic-lost-answer-key"
		start := time.Now()
		posts := &resendPaceTestPosts{}
		strategy := newResendPaceTestStrategy(strategyCtx, newResendPaceTestSettings(), start, posts, 2, cancel, func(postCount int) *http.Response {
			if postCount == 1 {
				return nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{},
				Body:       io.NopCloser(bytes.NewBufferString(`{"synthetic":"answer"}`)),
			}
		})

		bodyBytes, err := HttpPostWithStrategyRaw(WithIdempotencyKey(ctx, key), strategy, "https://api.example/synthetic-keyed", []byte(`{"synthetic":true}`), "")
		if err != nil || string(bodyBytes) != `{"synthetic":"answer"}` {
			t.Fatalf("the resend of a lost answer got %q, %v", bodyBytes, err)
		}
		times, keys := posts.seen()
		if len(times) != 2 || times[0] != 0 || times[1] != 0 {
			t.Fatalf("the POST was sent at %v, want twice at once", times)
		}
		if keys[0] != key || keys[1] != key {
			t.Fatalf("the sends carried keys %q, want the call's %q on both", keys, key)
		}
	})
}

// The sdk's keyed call: an operation of a minute over the strategy's 15 s
// requests. Each request paces its resends, and the operation waits between
// requests (IdempotentOperationSettings), so a far side that drops the POST
// every time gets it 27 times in the minute, all with one key, and the call
// fails at its deadline, where the loop sent it about a thousand times a
// second for the whole minute.
func TestIdempotentOperationOverTheStrategyPacesTheResendsOfLostAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategyCtx, strategyCancel := context.WithCancel(t.Context())
		defer strategyCancel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		// each request's sends from its start: at once twice, then paced
		requestTimes := []time.Duration{0, 0, 500 * time.Millisecond, 1500 * time.Millisecond, 3500 * time.Millisecond, 7500 * time.Millisecond, 12500 * time.Millisecond}
		wantTimes := []time.Duration{}
		// the requests start after the operation's waits of 1 s, 2 s and 4 s,
		// and the last ends at the operation's deadline, 60 s
		for _, requestStart := range []time.Duration{0, 16 * time.Second, 33 * time.Second, 52 * time.Second} {
			for _, offset := range requestTimes {
				if requestStart+offset < 60*time.Second {
					wantTimes = append(wantTimes, requestStart+offset)
				}
			}
		}
		posts := &resendPaceTestPosts{}
		strategy := newResendPaceTestStrategy(strategyCtx, newResendPaceTestSettings(), start, posts, len(wantTimes), cancel, func(int) *http.Response {
			return nil
		})
		operationSettings := DefaultIdempotentOperationSettings()
		operationSettings.Timeout = time.Minute
		operation := NewIdempotentOperation(operationSettings)
		post := operation.HttpPostRaw(func(ctx context.Context, requestUrl string, requestBodyBytes []byte, byJwt string) ([]byte, error) {
			return HttpPostWithStrategyRaw(ctx, strategy, requestUrl, requestBodyBytes, byJwt)
		})

		_, err := post(ctx, "https://api.example/synthetic-keyed", []byte(`{"synthetic":true}`), "")
		elapsed := time.Since(start)
		times, keys := posts.seen()
		if !errors.Is(err, ErrIdempotentOperationFailed) {
			t.Fatalf("the operation whose every answer was lost ended with %v after %s and %d sends, want it failed", err, elapsed, len(times))
		}
		if len(times) != len(wantTimes) {
			t.Fatalf("the POST was sent %d times in %s, at %v; want %d, at %v", len(times), elapsed, times, len(wantTimes), wantTimes)
		}
		for i := range wantTimes {
			if times[i] != wantTimes[i] {
				t.Fatalf("the POST was sent at %v, want %v", times, wantTimes)
			}
			if keys[i] != operation.Key() {
				t.Fatalf("send %d carried key %q, want the operation's %q", i+1, keys[i], operation.Key())
			}
		}
		if elapsed != time.Minute {
			t.Fatalf("the operation ended after %s, want its deadline of 1m", elapsed)
		}
	})
}
