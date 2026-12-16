package connect

// A password reset or a verification code whose send failed is answered with
// a coded result, which the server keeps for the request's idempotency key,
// only when the request asks for one (`result_errors`). Without it the server
// answers 502, which it does not keep, so a retry under the key runs again
// and sends another code: after an answer lost on the way back, the call's
// own retry mailed a second code. AuthPasswordReset and AuthVerifySend ask
// for the coded result on every request and return it as their error (owner
// 2026-12-11). These tests run a server that keeps answers as the server's
// record of keys does: a final answer is kept for its key and given to a
// repeat, a 5xx is not.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// A server for one send route whose every send fails. It runs a request once
// per key while the answer it kept for the key lives, and loses the answer of
// the first request it reads.
type authSendTestServer struct {
	stateLock sync.Mutex
	path      string
	// the answers kept, by key
	keptAnswers map[string]string
	// the keys of the requests read, in order
	keys []string
	// the requests that asked for a coded result
	resultErrorCount int
	sendCount        int
}

func newAuthSendTestServer(path string) *authSendTestServer {
	return &authSendTestServer{
		path:        path,
		keptAnswers: map[string]string{},
	}
}

func (self *authSendTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fmt.Fprintf(w, "ok")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil || r.URL.Path != self.path {
		http.Error(w, "no such route", http.StatusNotFound)
		return
	}
	key := r.Header.Get(idempotencyTestKeyHeader)
	var args struct {
		ResultErrors bool `json:"result_errors"`
	}
	if err := json.Unmarshal(body, &args); err != nil {
		http.Error(w, "malformed", http.StatusBadRequest)
		return
	}
	answer, requestIndex := func() (string, int) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.keys = append(self.keys, key)
		if args.ResultErrors {
			self.resultErrorCount += 1
		}
		if kept, ok := self.keptAnswers[key]; ok && key != "" {
			return kept, len(self.keys)
		}
		// the request runs: its code is made and its send fails
		self.sendCount += 1
		if !args.ResultErrors {
			// 502, kept for no key
			return "", len(self.keys)
		}
		answer := `{"user_auth":"synthetic@example.com","error":{"code":"verify_send_failed","message":"The code could not be sent. Please try again."}}`
		if key != "" {
			self.keptAnswers[key] = answer
		}
		return answer, len(self.keys)
	}()
	if requestIndex == 1 {
		// it ran, and its answer is lost on the way back
		connection, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			connection.Close()
		}
		return
	}
	if answer == "" {
		http.Error(w, "The code could not be sent. Please try again.", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, answer)
}

func (self *authSendTestServer) counts() (sends int, resultErrors int, keys []string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.sendCount, self.resultErrorCount, append([]string{}, self.keys...)
}

// The password reset and verification calls, each returning its error.
func authSendTestCalls() map[string]func(ctx context.Context, t *testing.T, api *BringYourApi) error {
	return map[string]func(ctx context.Context, t *testing.T, api *BringYourApi) error{
		"/auth/password-reset": func(ctx context.Context, t *testing.T, api *BringYourApi) error {
			callback, results := NewBlockingApiCallback[*AuthPasswordResetResult](ctx)
			api.AuthPasswordReset(&AuthPasswordResetArgs{UserAuth: "synthetic@example.com"}, callback)
			return idempotencyMessageTestAwait(t, results)
		},
		"/auth/verify-send": func(ctx context.Context, t *testing.T, api *BringYourApi) error {
			callback, results := NewBlockingApiCallback[*AuthVerifySendResult](ctx)
			api.AuthVerifySend(&AuthVerifySendArgs{UserAuth: "synthetic@example.com"}, callback)
			return idempotencyMessageTestAwait(t, results)
		},
	}
}

// The root cause: a password reset, or a verification code, whose send
// failed and whose answer was then lost is retried by the call with its key,
// and the retry gets the kept refusal: one send, and the call reports the
// code the server did not send. Before, the request asked for no coded
// result, the server answered the failed send 502 and kept nothing, and the
// call's retry ran again and sent a second code.
func TestAuthSendFailedSendIsKeptForTheCallsKey(t *testing.T) {
	for path, call := range authSendTestCalls() {
		func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sendServer := newAuthSendTestServer(path)
			server := httptest.NewServer(sendServer)
			defer server.Close()
			strategy := newIdempotencyTestStrategy(ctx)
			defer strategy.Close()
			api := NewBringYourApi(ctx, strategy, server.URL)
			defer api.Close()

			err := call(ctx, t, api)

			sends, resultErrors, keys := sendServer.counts()
			if sends != 1 {
				t.Errorf("%s: a failed send whose answer was lost was sent %d times, want once (keys %q)", path, sends, keys)
			}
			if resultErrors != len(keys) {
				t.Errorf("%s: %d of %d requests asked for a coded result", path, resultErrors, len(keys))
			}
			if len(keys) != 2 || keys[0] == "" || keys[1] != keys[0] {
				t.Errorf("%s: keys %q, want the call's retry to repeat its key", path, keys)
			}
			var sendError *AuthVerifySendError
			if !errors.As(err, &sendError) || sendError.Code != "verify_send_failed" || sendError.Message == "" {
				t.Errorf("%s: the call returned %v, want the code the server did not send", path, err)
			}
		}()
	}
}

// A code the server sent is the call's result, with no error, and the
// request asked for a coded result.
func TestAuthSendSentCodeIsTheCallsResult(t *testing.T) {
	for path, call := range authSendTestCalls() {
		func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var stateLock sync.Mutex
			bodies := []string{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					fmt.Fprintf(w, "ok")
					return
				}
				body, _ := io.ReadAll(r.Body)
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					bodies = append(bodies, string(body))
				}()
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"user_auth":"synthetic@example.com"}`)
			}))
			defer server.Close()
			strategy := newIdempotencyTestStrategy(ctx)
			defer strategy.Close()
			api := NewBringYourApi(ctx, strategy, server.URL)
			defer api.Close()

			if err := call(ctx, t, api); err != nil {
				t.Errorf("%s: a sent code returned %v", path, err)
			}
			stateLock.Lock()
			defer stateLock.Unlock()
			if len(bodies) != 1 {
				t.Fatalf("%s: %d requests, want one", path, len(bodies))
			}
			var sent map[string]any
			if err := json.Unmarshal([]byte(bodies[0]), &sent); err != nil || sent["result_errors"] != true || sent["user_auth"] != "synthetic@example.com" {
				t.Errorf("%s: the request was %s, want the caller's args with result_errors", path, bodies[0])
			}
		}()
	}
}
