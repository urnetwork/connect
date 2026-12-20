package connect

// The idempotency keys of the api's sign-in and password reset calls (the
// server's group A routes), seen from the server's side of the wire. These
// tests use only the public api and name the header themselves
// (api_idempotency_route_test.go), so they also run against a client without
// keys, and against one that infers an operation from a request's url and
// body, where they fail.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A call of the api, with the path it posts to and an answer of its route.
type idempotencyMessageTestCall struct {
	path   string
	answer string
	call   func(ctx context.Context, api *BringYourApi) error
}

// The sign-in and password reset calls.
func idempotencyMessageTestCalls(t *testing.T) []*idempotencyMessageTestCall {
	return []*idempotencyMessageTestCall{
		{
			path:   "/auth/login-with-password",
			answer: `{"network":{"by_jwt":"synthetic"}}`,
			call: func(ctx context.Context, api *BringYourApi) error {
				callback, results := NewBlockingApiCallback[*AuthLoginWithPasswordResult](ctx)
				api.AuthLoginWithPassword(&AuthLoginWithPasswordArgs{UserAuth: "synthetic@example.com", Password: "synthetic"}, callback)
				return idempotencyMessageTestAwait(t, results)
			},
		},
		{
			path:   "/auth/password-reset",
			answer: `{"user_auth":"synthetic@example.com"}`,
			call: func(ctx context.Context, api *BringYourApi) error {
				callback, results := NewBlockingApiCallback[*AuthPasswordResetResult](ctx)
				api.AuthPasswordReset(&AuthPasswordResetArgs{UserAuth: "synthetic@example.com"}, callback)
				return idempotencyMessageTestAwait(t, results)
			},
		},
	}
}

// One call of a sign-in or a password reset is one operation. Its first
// request is read and its answer lost (the server closes the connection), and
// its resend meets another copy in progress; the call retries with its key
// until the server answers, so a server that deduplicates answers it with
// what the first request did: one session, or one code. The call made again,
// as a user who tries again makes it, is a new operation with a new key.
func TestLoginAndPasswordResetRetryTheirUnknownOutcomeWithTheirKey(t *testing.T) {
	for _, c := range idempotencyMessageTestCalls(t) {
		func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			posts := &idempotencyTestPosts{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					fmt.Fprintf(w, "ok")
					return
				}
				io.Copy(io.Discard, r.Body)
				if r.URL.Path != c.path {
					http.Error(w, "no such route", http.StatusNotFound)
					return
				}
				switch posts.add(r.Header.Get(idempotencyTestKeyHeader)) {
				case 1:
					// read and run, then the answer is lost
					connection, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					connection.Close()
				case 2:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, `{"error":"synthetic","code":"idempotency_in_progress"}`)
				default:
					fmt.Fprint(w, c.answer)
				}
			}))
			defer server.Close()
			strategy := newIdempotencyTestStrategy(ctx)
			defer strategy.Close()
			api := NewBringYourApi(ctx, strategy, server.URL)
			defer api.Close()

			if err := c.call(ctx, api); err != nil {
				t.Errorf("%s: the call whose answer was lost failed: %v", c.path, err)
				return
			}
			if err := c.call(ctx, api); err != nil {
				t.Errorf("%s: the call made again failed: %v", c.path, err)
				return
			}
			seen := posts.seen()
			if len(seen) != 4 || seen[0] == "" || seen[1] != seen[0] || seen[2] != seen[0] || seen[3] == "" || seen[3] == seen[0] {
				t.Errorf("%s: keys %q, want the retries inside the call to repeat its key and the call made again to carry a new one", c.path, seen)
			}
		}()
	}
}

// The error of an asynchronous api call's callback. A minute bounds a call to
// a local server, which answers at once.
func idempotencyMessageTestAwait[R any](t *testing.T, results chan ApiCallbackResult[R]) error {
	t.Helper()
	select {
	case result := <-results:
		return result.Error
	case <-time.After(time.Minute):
		t.Fatal("the api call never called back")
		return nil
	}
}
