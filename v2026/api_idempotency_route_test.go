package connect

// The api's idempotency keys seen from the server's side of the wire. These
// tests use only the public api and name the header themselves, so they also
// run against a client without keys, and against one that infers an
// operation from a request's url and body, where they fail.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// The header the server reads the key from (UrIdempotencyKeyHeader).
const idempotencyTestKeyHeader = "X-UR-Idempotency-Key"

// A strategy with the normal dialer only, so every POST attempt reaches the
// test server.
func newIdempotencyTestStrategy(ctx context.Context) *ClientStrategy {
	settings := DefaultClientStrategySettings()
	settings.EnableNormal = true
	settings.EnableResilient = false
	settings.RequestTimeout = 30 * time.Second
	return NewClientStrategy(ctx, settings)
}

// The keys of the POSTs a test server received, in order.
type idempotencyTestPosts struct {
	stateLock sync.Mutex
	keys      []string
}

func (self *idempotencyTestPosts) add(key string) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.keys = append(self.keys, key)
	return len(self.keys)
}

func (self *idempotencyTestPosts) seen() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]string{}, self.keys...)
}

// The transport resends a written POST whose answer is lost, here a connection
// the server closes after reading the request, and the resend carries the
// first attempt's key, so a server that deduplicates mints one client.
func TestAuthNetworkClientResendCarriesOneKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	posts := &idempotencyTestPosts{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			fmt.Fprintf(w, "ok")
			return
		}
		io.Copy(io.Discard, r.Body)
		if posts.add(r.Header.Get(idempotencyTestKeyHeader)) == 1 {
			// read and run, then the answer is lost
			connection, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			connection.Close()
			return
		}
		fmt.Fprintf(w, `{"by_client_jwt":"synthetic"}`)
	}))
	defer server.Close()
	strategy := newIdempotencyTestStrategy(ctx)
	defer strategy.Close()
	api := NewBringYourApi(ctx, strategy, server.URL)
	defer api.Close()

	if _, err := api.AuthNetworkClientSync(&AuthNetworkClientArgs{Description: "resend", DeviceSpec: "resend"}); err != nil {
		t.Fatalf("the resent mint failed: %s", err)
	}
	seen := posts.seen()
	if len(seen) != 2 {
		t.Fatalf("the server received %d POSTs, want the first and its resend", len(seen))
	}
	if seen[0] == "" || seen[1] != seen[0] {
		t.Fatalf("the resend carried key %q, the first attempt %q", seen[1], seen[0])
	}
}

// One call of the api's auth-client is one operation: an answer that another
// copy of the request is in progress is no answer, and the call retries with
// its key until it gets the mint.
func TestAuthNetworkClientRetriesACopyInProgressWithItsKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	posts := &idempotencyTestPosts{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			fmt.Fprintf(w, "ok")
			return
		}
		io.Copy(io.Discard, r.Body)
		if posts.add(r.Header.Get(idempotencyTestKeyHeader)) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			fmt.Fprintf(w, `{"error":"synthetic","code":"idempotency_in_progress"}`)
			return
		}
		fmt.Fprintf(w, `{"by_client_jwt":"synthetic"}`)
	}))
	defer server.Close()
	strategy := newIdempotencyTestStrategy(ctx)
	defer strategy.Close()
	api := NewBringYourApi(ctx, strategy, server.URL)
	defer api.Close()

	if result, err := api.AuthNetworkClientSync(&AuthNetworkClientArgs{Description: "in progress", DeviceSpec: "in progress"}); err != nil || result.ByClientJwt != "synthetic" {
		t.Fatalf("the mint whose copy was in progress failed: %v", err)
	}
	seen := posts.seen()
	if len(seen) != 2 || seen[0] == "" || seen[1] != seen[0] {
		t.Fatalf("keys %q: want the retry inside the call to repeat the first request's key", seen)
	}
}

// A caller that calls auth-client again after a failed call, as a user who
// tries again does, starts a new operation with a new key, even with the
// same arguments.
func TestAuthNetworkClientCalledAgainCarriesANewKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	posts := &idempotencyTestPosts{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			fmt.Fprintf(w, "ok")
			return
		}
		io.Copy(io.Discard, r.Body)
		if posts.add(r.Header.Get(idempotencyTestKeyHeader)) == 1 {
			http.Error(w, "synthetic failure", http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"by_client_jwt":"synthetic"}`)
	}))
	defer server.Close()
	strategy := newIdempotencyTestStrategy(ctx)
	defer strategy.Close()
	api := NewBringYourApi(ctx, strategy, server.URL)
	defer api.Close()
	args := &AuthNetworkClientArgs{Description: "again", DeviceSpec: "again"}

	if _, err := api.AuthNetworkClientSync(args); err == nil {
		t.Fatal("the failed mint answered")
	}
	if result, err := api.AuthNetworkClientSync(args); err != nil || result.ByClientJwt != "synthetic" {
		t.Fatalf("the call made again failed: %v", err)
	}
	seen := posts.seen()
	if len(seen) != 2 || seen[0] == "" || seen[1] == "" || seen[1] == seen[0] {
		t.Fatalf("keys %q: want the call made again to carry a new key", seen)
	}
}
