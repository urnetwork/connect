package connect

// Group B's operations against the operation's own settings and fields: an
// activation post that fails at its deadline, and a code redemption with the
// caller's own request id. These build only against the change.

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A post whose outcome is still unknown at its deadline (the operator answers
// every request in progress) has failed: it is retried inside the post with
// its key until then, and never after. The family waits out its hold, and the
// post after it is a new operation with a new key.
func TestExtenderActivatorNeverPostsAFailedOperationsKeyAgain(t *testing.T) {
	fixture := newTestActivatorFixtureWithOperator(
		t,
		func(operator *testActivateOperator) {
			operator.setAnswer(testActivateAnswerInProgress)
		},
		func(settings *ExtenderActivatorSettings) {
			settings.ApiUrlV6 = ""
			settings.IdempotentOperation = &IdempotentOperationSettings{
				Timeout:          500 * time.Millisecond,
				RetryInterval:    20 * time.Millisecond,
				RetryMaxInterval: 50 * time.Millisecond,
			}
		},
	)
	startTime := fixture.clock.Now()
	fixture.waitPass()
	// the next pass begins once the failed post's pass ended; the family is
	// on its hold, so it posts nothing
	fixture.step(time.Minute)
	failedKeys := []string{}
	for drained := false; !drained; {
		select {
		case post := <-fixture.operator.posts:
			failedKeys = append(failedKeys, post.idempotencyKey)
		default:
			drained = true
		}
	}
	if len(failedKeys) < 2 || failedKeys[0] == "" {
		t.Fatalf("the failed post sent keys %q, want its key on its retries", failedKeys)
	}
	for _, key := range failedKeys {
		if key != failedKeys[0] {
			t.Fatalf("the failed post sent keys %q, want one key", failedKeys)
		}
	}
	if status := fixture.activator.Status().Family(4); status == nil || !strings.Contains(status.LastError, ErrIdempotentOperationFailed.Error()) {
		t.Fatalf("the failed post left status %+v, want its operation's failure", status)
	}

	// the post after the hold
	fixture.operator.setAnswer(testActivateAnswerActivated)
	retryTime := startTime.Add(10 * time.Minute)
	fixture.step(retryTime.Sub(fixture.clock.Now()) - time.Minute)
	fixture.clock.advance(time.Minute)
	fixture.wake()
	retried := fixture.waitPost()
	if ipVersion := fixture.waitActivation(); ipVersion != 4 {
		t.Fatalf("activated v%d, expected v4", ipVersion)
	}
	if retried.postTime != retryTime || retried.idempotencyKey == "" || retried.idempotencyKey == failedKeys[0] {
		t.Fatalf("the post after the hold went at %s with key %q, want at 10m with a new key (the failed post's was %q)", retried.postTime.Sub(startTime), retried.idempotencyKey, failedKeys[0])
	}
}

// A code redemption whose caller set its own request id sends it as it is; the
// call's key goes in the header alone.
func TestAuthCodeLoginSendsTheCallersRequestId(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requestIds := &idempotencyTestPosts{}
	keys := &idempotencyTestPosts{}
	server := newIdempotencyTestCodeLoginServer(t, requestIds, keys, func(w http.ResponseWriter) bool { return false })
	strategy := newIdempotencyTestStrategy(ctx)
	defer strategy.Close()
	api := NewBringYourApi(ctx, strategy, server.URL)
	defer api.Close()
	requestId := NewId()
	args := &AuthCodeLoginArgs{AuthCode: "synthetic-code", RequestId: &requestId}

	if _, err := api.AuthCodeLoginSync(args); err != nil {
		t.Fatalf("the redemption failed: %v", err)
	}
	if seen, sentKeys := requestIds.seen(), keys.seen(); len(seen) != 1 || seen[0] != requestId.String() || sentKeys[0] == "" || sentKeys[0] == seen[0] {
		t.Fatalf("sent request ids %q under keys %q, want the caller's %s under the call's own key", seen, sentKeys, requestId)
	}
	if *args.RequestId != requestId {
		t.Fatal("the caller's args were changed")
	}
}
