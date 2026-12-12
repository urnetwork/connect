package connect

// The idempotency keys of group B's calls (the server's
// routeidempotency/routes.go), seen from the server's side of the wire: a
// sign-in, a device's exit rotation, a code redemption and an extender
// activation. One call, or one activation post, is one operation: a request
// whose outcome is unknown, resent by the transport or retried inside the
// call, carries the operation's key, so a server that deduplicates answers it
// with what the first request did, and the next operation carries a new key.
// These tests use only the public api, the activator and the wire, so they also
// run against a client without keys, where they fail.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// Serves a POST answering its first request as the server's record answers a
// copy of a request in progress, and every later one with the answer, and
// records each request's key.
func newIdempotencyTestInProgressServer(t *testing.T, posts *idempotencyTestPosts, answer string) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			fmt.Fprintf(w, "ok")
			return
		}
		io.Copy(io.Discard, r.Body)
		if posts.add(r.Header.Get(idempotencyTestKeyHeader)) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":"synthetic","code":"idempotency_in_progress"}`)
			return
		}
		fmt.Fprint(w, answer)
	}))
	t.Cleanup(server.Close)
	return server
}

// The retry inside the first call repeated its key, and the call made again
// carried a new one.
func requireIdempotencyTestRetryKeys(t *testing.T, name string, seen []string) {
	t.Helper()
	if len(seen) != 3 || seen[0] == "" || seen[1] != seen[0] || seen[2] == "" || seen[2] == seen[0] {
		t.Errorf("%s keys %q: want the retry inside the call to repeat its key and the call made again to carry a new one", name, seen)
	}
}

// A sign-in, a device's exit rotation and a code redemption whose first request
// met a copy in progress retry inside the call with the call's key, so a
// server that deduplicates mints one session, moves the exit once and redeems
// the code once; the call made again, as a user who tries again makes it,
// carries a new key.
func TestGroupBCallRetriesItsUnknownOutcomeWithItsKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, c := range []struct {
		name   string
		answer string
		call   func(api *BringYourApi) error
	}{
		{
			name:   "/auth/login",
			answer: `{"network":{"by_jwt":"synthetic"}}`,
			call: func(api *BringYourApi) error {
				callback, results := NewBlockingApiCallback[*AuthLoginResult](ctx)
				api.AuthLogin(&AuthLoginArgs{AuthJwt: "synthetic", AuthJwtType: "google"}, callback)
				select {
				case result := <-results:
					return result.Error
				case <-time.After(time.Minute):
					return fmt.Errorf("the sign-in never answered")
				}
			},
		},
		{
			name:   "/network/client-exit/rotate",
			answer: `{}`,
			call: func(api *BringYourApi) error {
				_, err := api.RotateClientExitSync()
				return err
			},
		},
		{
			name:   "/auth/code-login",
			answer: `{"by_jwt":"synthetic"}`,
			call: func(api *BringYourApi) error {
				_, err := api.AuthCodeLoginSync(&AuthCodeLoginArgs{AuthCode: "synthetic-code"})
				return err
			},
		},
	} {
		posts := &idempotencyTestPosts{}
		server := newIdempotencyTestInProgressServer(t, posts, c.answer)
		strategy := newIdempotencyTestStrategy(ctx)
		api := NewBringYourApi(ctx, strategy, server.URL)
		func() {
			defer strategy.Close()
			defer api.Close()
			if err := c.call(api); err != nil {
				t.Errorf("%s: the call whose first request met a copy in progress failed: %v", c.name, err)
				return
			}
			if err := c.call(api); err != nil {
				t.Errorf("%s: the call made again failed: %v", c.name, err)
				return
			}
			requireIdempotencyTestRetryKeys(t, c.name, posts.seen())
		}()
	}
}

// The request ids and keys of the code redemptions a test server received, in
// order. firstAnswer answers the first request, and returns false to answer it
// as every later one is answered.
func newIdempotencyTestCodeLoginServer(t *testing.T, requestIds *idempotencyTestPosts, keys *idempotencyTestPosts, firstAnswer func(w http.ResponseWriter) bool) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			fmt.Fprintf(w, "ok")
			return
		}
		var body struct {
			AuthCode  string `json:"auth_code"`
			RequestId string `json:"request_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.AuthCode == "" {
			http.Error(w, "unreadable", http.StatusBadRequest)
			return
		}
		keys.add(r.Header.Get(idempotencyTestKeyHeader))
		if requestIds.add(body.RequestId) == 1 && firstAnswer(w) {
			return
		}
		fmt.Fprint(w, `{"by_jwt":"synthetic"}`)
	}))
	t.Cleanup(server.Close)
	return server
}

// A code redemption whose answer is lost, here a connection the server closes
// after reading the request, is sent again with the first request's request
// id, which is the call's key, and the server redeems the code once for it.
// Before, no request carried an id: the second redeemed the code again, so a
// single-use code was refused as used and the session the first minted was
// lost, and a code of several uses spent a second use on a second session.
func TestAuthCodeLoginResendCarriesOneRequestId(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requestIds := &idempotencyTestPosts{}
	keys := &idempotencyTestPosts{}
	server := newIdempotencyTestCodeLoginServer(t, requestIds, keys, func(w http.ResponseWriter) bool {
		// read and run, then the answer is lost
		connection, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return true
		}
		connection.Close()
		return true
	})
	strategy := newIdempotencyTestStrategy(ctx)
	defer strategy.Close()
	api := NewBringYourApi(ctx, strategy, server.URL)
	defer api.Close()

	if _, err := api.AuthCodeLoginSync(&AuthCodeLoginArgs{AuthCode: "synthetic-code"}); err != nil {
		t.Fatalf("the redemption sent again failed: %s", err)
	}
	seen := requestIds.seen()
	if len(seen) != 2 {
		t.Fatalf("the server received %d redemptions, want the first and the one sent again", len(seen))
	}
	if seen[0] == "" || seen[1] != seen[0] {
		t.Fatalf("the second request carried request id %q, the first %q", seen[1], seen[0])
	}
	if sentKeys := keys.seen(); sentKeys[0] != seen[0] {
		t.Fatalf("the request id %q is not the call's key %q", seen[0], sentKeys[0])
	}
}

// A code redemption whose first request met a copy in progress is retried
// inside the call with its request id; the redemption made again carries a
// new one.
func TestAuthCodeLoginRetriesItsUnknownOutcomeWithItsRequestId(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requestIds := &idempotencyTestPosts{}
	keys := &idempotencyTestPosts{}
	server := newIdempotencyTestCodeLoginServer(t, requestIds, keys, func(w http.ResponseWriter) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		fmt.Fprint(w, `{"error":"synthetic","code":"idempotency_in_progress"}`)
		return true
	})
	strategy := newIdempotencyTestStrategy(ctx)
	defer strategy.Close()
	api := NewBringYourApi(ctx, strategy, server.URL)
	defer api.Close()
	args := &AuthCodeLoginArgs{AuthCode: "synthetic-code"}

	if _, err := api.AuthCodeLoginSync(args); err != nil {
		t.Fatalf("the redemption whose first request met a copy in progress failed: %v", err)
	}
	if _, err := api.AuthCodeLoginSync(args); err != nil {
		t.Fatalf("the redemption made again failed: %v", err)
	}
	requireIdempotencyTestRetryKeys(t, "/auth/code-login request ids", requestIds.seen())
}

// A post that failed is never sent again under its key: the post after the
// failure's hold is a new operation with a new key, and so is the activation
// after an answer, on its tick. The operator answered the failed post with a
// server error, which no operation retries.
func TestExtenderActivatorPostAfterAFailureCarriesANewKey(t *testing.T) {
	fixture := newTestActivatorFixtureWithOperator(
		t,
		func(operator *testActivateOperator) {
			operator.setAnswer(testActivateAnswerUnavailable)
		},
		func(settings *ExtenderActivatorSettings) {
			settings.ApiUrlV6 = ""
		},
	)
	startTime := fixture.clock.Now()

	fixture.waitPass()
	failed := fixture.waitPost()

	// the post after the failure's hold is answered
	fixture.operator.setAnswer(testActivateAnswerActivated)
	retryTime := startTime.Add(10 * time.Minute)
	fixture.step(retryTime.Sub(fixture.clock.Now()) - time.Minute)
	fixture.clock.advance(time.Minute)
	fixture.wake()
	retried := fixture.waitPost()
	if ipVersion := fixture.waitActivation(); ipVersion != 4 {
		t.Fatalf("activated v%d, expected v4", ipVersion)
	}

	// the next activation, on its tick
	tickTime := retryTime.Add(24 * time.Hour)
	fixture.step(tickTime.Sub(fixture.clock.Now()) - time.Minute)
	fixture.clock.advance(time.Minute)
	fixture.wake()
	next := fixture.waitPost()

	if retried.postTime != retryTime || next.postTime != tickTime {
		t.Fatalf("posted at %s and %s, expected the post after the hold at 10m and the tick 24h later", retried.postTime.Sub(startTime), next.postTime.Sub(startTime))
	}
	keys := []string{failed.idempotencyKey, retried.idempotencyKey, next.idempotencyKey}
	if slices.Contains(keys, "") || retried.idempotencyKey == failed.idempotencyKey || next.idempotencyKey == failed.idempotencyKey || next.idempotencyKey == retried.idempotencyKey {
		t.Fatalf("the failed post, the post after its hold and the tick carried keys %q, want a key each", keys)
	}
}

// A post whose first request met a copy in progress at the operator is retried
// inside the post with its key, at once rather than after a hold, and
// activates; an operator that ran the first request answers the retry with what
// it did instead of probing the host and spending its budgets again.
func TestExtenderActivatorRetriesAnUnknownOutcomeInsideThePost(t *testing.T) {
	fixture := newTestActivatorFixtureWithOperator(
		t,
		func(operator *testActivateOperator) {
			operator.setInProgressCount(1)
		},
		func(settings *ExtenderActivatorSettings) {
			settings.ApiUrlV6 = ""
		},
	)
	fixture.waitPass()
	first := fixture.waitPost()
	retried := fixture.waitPost()
	if ipVersion := fixture.waitActivation(); ipVersion != 4 {
		t.Fatalf("activated v%d, expected v4", ipVersion)
	}
	if first.idempotencyKey == "" || retried.idempotencyKey != first.idempotencyKey {
		t.Fatalf("the retry inside the post carried key %q, the first request %q", retried.idempotencyKey, first.idempotencyKey)
	}
	if retried.postTime != first.postTime {
		t.Fatalf("the retry went at %s, expected inside the post at %s", retried.postTime, first.postTime)
	}
}

// The post without webrtc that follows an operator's refusal of the carrier
// (S8) has a different body, and is a new operation with a key of its own.
func TestExtenderActivatorPostWithoutWebRtcIsANewOperation(t *testing.T) {
	fixture := newTestActivatorFixtureWithPrepare(t, func(fixture *testActivatorFixture) {
		fixture.carriers = []string{ExtenderCarrierTcp, ExtenderCarrierQuic, ExtenderCarrierWebRtc}
		fixture.operator.predatesWebRtc = true
	}, func(settings *ExtenderActivatorSettings) {
		settings.ApiUrlV6 = ""
	})
	fixture.waitPass()
	refused := fixture.waitPost()
	again := fixture.waitPost()
	fixture.waitActivation()
	if !slices.Contains(refused.args.Carriers, ExtenderCarrierWebRtc) || slices.Contains(again.args.Carriers, ExtenderCarrierWebRtc) {
		t.Fatalf("posted %v then %v, expected webrtc first and then without it", refused.args.Carriers, again.args.Carriers)
	}
	if refused.idempotencyKey == "" || again.idempotencyKey == "" || again.idempotencyKey == refused.idempotencyKey {
		t.Fatalf("the refused post carried key %q and the post without webrtc %q, want a key each", refused.idempotencyKey, again.idempotencyKey)
	}
}
