package connect

// The deadline of the api's sign-in and password reset calls (the server's
// group A routes). The test shortens the call's operation
// (idempotentOperationSettings), so it builds only against a client with
// operations (api_idempotency.go).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A sign-in or a password reset whose outcome is still unknown at its
// deadline (every request meets another copy in progress) fails as its
// operation's failure, after requests that all carried its key, and nothing
// is sent under that key after it; the call made after it carries a new key.
func TestLoginAndPasswordResetFailAtTheirDeadline(t *testing.T) {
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
				posts.add(r.Header.Get(idempotencyTestKeyHeader))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":"synthetic","code":"idempotency_in_progress"}`)
			}))
			defer server.Close()
			strategy := newIdempotencyTestStrategy(ctx)
			defer strategy.Close()
			api := NewBringYourApi(ctx, strategy, server.URL)
			defer api.Close()
			// a short operation, which retries a few times
			api.idempotentOperationSettings.Timeout = 500 * time.Millisecond
			api.idempotentOperationSettings.RetryInterval = 50 * time.Millisecond

			if err := c.call(ctx, api); !errors.Is(err, ErrIdempotentOperationFailed) {
				t.Errorf("%s: the call whose outcome stayed unknown ended with %v", c.path, err)
				return
			}
			failed := posts.seen()
			if len(failed) < 2 || failed[0] == "" {
				t.Errorf("%s: keys %q, want the call to retry with its key", c.path, failed)
				return
			}
			for _, key := range failed {
				if key != failed[0] {
					t.Errorf("%s: keys %q, want every request of the call to carry its key", c.path, failed)
					return
				}
			}
			if err := c.call(ctx, api); !errors.Is(err, ErrIdempotentOperationFailed) {
				t.Errorf("%s: the call made again ended with %v", c.path, err)
				return
			}
			again := posts.seen()[len(failed):]
			if len(again) == 0 {
				t.Errorf("%s: the call made again sent nothing", c.path)
				return
			}
			for _, key := range again {
				if key == "" || key == failed[0] {
					t.Errorf("%s: the call made again carried keys %q after the failed call's %q, want a new one", c.path, again, failed[0])
					return
				}
			}
		}()
	}
}
