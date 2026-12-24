package connect

// Group B's operations against the operation's own settings and fields: an
// activation post that fails at its deadline, and a code redemption with the
// caller's own request id. These build only against the change.

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// What an activator sent: the idempotency key of each activation post, and the
// fixture's clock as it was written. The operator's own list has a post when its
// handler runs, which can be after the caller gave the post up and went on.
type testActivatorSends struct {
	clock     *testClock
	stateLock sync.Mutex
	sends     []testActivatorSend
}

type testActivatorSend struct {
	idempotencyKey string
	sendTime       time.Time
}

func (self *testActivatorSends) dialContext(ctx context.Context, network string, address string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &testActivatorSendConn{Conn: conn, sends: self}, nil
}

func (self *testActivatorSends) all() []testActivatorSend {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.sends)
}

type testActivatorSendConn struct {
	net.Conn
	sends *testActivatorSends
}

// net/http writes a small request in one piece, and none once its caller gave
// it up, which closes the connection. The lock is held across the write, so a
// post that was answered is listed.
func (self *testActivatorSendConn) Write(b []byte) (int, error) {
	self.sends.stateLock.Lock()
	defer self.sends.stateLock.Unlock()
	sendTime := self.sends.clock.Now()
	n, err := self.Conn.Write(b)
	if err != nil {
		return n, err
	}
	if request, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(b))); err == nil && request.URL.Path == ExtenderActivatePath {
		self.sends.sends = append(self.sends.sends, testActivatorSend{
			idempotencyKey: request.Header.Get(idempotencyTestKeyHeader),
			sendTime:       sendTime,
		})
	}
	return n, nil
}

// A post whose outcome is still unknown at its deadline (the operator answers
// every request in progress) has failed: it is retried inside the post with
// its key until then, and never after. The family waits out its hold, and the
// post after it is a new operation with a new key. Judged by what the activator
// sent and when, not by when the operator had it.
func TestExtenderActivatorNeverPostsAFailedOperationsKeyAgain(t *testing.T) {
	sends := &testActivatorSends{}
	fixture := newTestActivatorFixtureWithOperator(
		t,
		func(operator *testActivateOperator) {
			operator.setAnswer(testActivateAnswerInProgress)
			sends.clock = operator.clock
		},
		func(settings *ExtenderActivatorSettings) {
			strategySettings := DefaultClientStrategySettings()
			strategySettings.EnableResilient = false
			strategySettings.DialContextSettings = &DialContextSettings{DialContext: sends.dialContext}
			settings.ClientStrategy = NewDirectClientStrategy(t.Context(), strategySettings, 0)
			t.Cleanup(settings.ClientStrategy.Close)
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
	failedEndTime := fixture.clock.Now()
	failedSends := sends.all()
	if len(failedSends) < 2 || failedSends[0].idempotencyKey == "" {
		t.Fatalf("the failed post sent %v, want its key on its retries", failedSends)
	}
	failedKey := failedSends[0].idempotencyKey
	if status := fixture.activator.Status().Family(4); status == nil || !strings.Contains(status.LastError, ErrIdempotentOperationFailed.Error()) {
		t.Fatalf("the failed post left status %+v, want its operation's failure", status)
	}

	// the post after the hold
	fixture.operator.setAnswer(testActivateAnswerActivated)
	retryTime := startTime.Add(10 * time.Minute)
	fixture.step(retryTime.Sub(fixture.clock.Now()) - time.Minute)
	fixture.clock.advance(time.Minute)
	fixture.wake()
	if ipVersion := fixture.waitActivation(); ipVersion != 4 {
		t.Fatalf("activated v%d, expected v4", ipVersion)
	}
	retriedCount := 0
	for _, send := range sends.all() {
		switch {
		case !send.sendTime.After(failedEndTime):
			if send.idempotencyKey != failedKey {
				t.Errorf("the failed post sent key %q at %s, want its one key %q", send.idempotencyKey, send.sendTime.Sub(startTime), failedKey)
			}
		case send.sendTime != retryTime || send.idempotencyKey == "" || send.idempotencyKey == failedKey:
			t.Errorf("a post after the failed one went at %s with key %q, want at 10m with a new key (the failed post's was %q)", send.sendTime.Sub(startTime), send.idempotencyKey, failedKey)
		default:
			retriedCount += 1
		}
	}
	if retriedCount == 0 {
		t.Error("nothing was posted after the hold")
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
