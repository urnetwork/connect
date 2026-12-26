//go:build !js

package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const httpPostOnceTestBearer = "synthetic-mutation-credential"

// Uses only the fixture's routes. A warm route skips discovery when the test
// needs to observe the connection established by the mutation itself.
func newHttpPostOnceTestStrategy(t *testing.T, warm bool, clients ...*http.Client) *ClientStrategy {
	t.Helper()
	settings := DefaultClientStrategySettings()
	settings.ExtraHeaders = http.Header{
		"Authorization":   {"Bearer synthetic-inherited-credential"},
		"Cookie":          {"synthetic_test=ignored"},
		"Idempotency-Key": {"synthetic-ignored-key"},
		"X-Test-Mutation": {"kept"},
	}
	strategy := &ClientStrategy{
		ctx:      t.Context(),
		log:      NewNoopLogger(),
		settings: settings,
		dialers:  make(map[*clientDialer]bool),
	}
	for priority, client := range clients {
		dialer := &clientDialer{minimumWeight: 1, priority: priority, settings: settings, httpClient: client}
		if warm {
			dialer.successCount = 1
			dialer.lastSuccessTime = time.Now()
		}
		strategy.dialers[dialer] = true
	}
	t.Cleanup(strategy.Close)
	return strategy
}

// Both native HTTP legs establish the selected connection before asking for
// admission. A later successful call still sends only one request. Both hold on
// a transport that caps its connections to a host, as the strategy's own does
// (HttpMaxConnsPerHost).
func TestHttpPostOnceNativeChecksAdmissionOnOpenedConnection(t *testing.T) {
	for _, test := range []struct {
		enableHttp2     bool
		maxConnsPerHost int
	}{
		{},
		{enableHttp2: true},
		{maxConnsPerHost: 2},
		{enableHttp2: true, maxConnsPerHost: 2},
	} {
		enableHttp2 := test.enableHttp2
		var posts, established atomic.Int32
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			posts.Add(1)
			body, err := io.ReadAll(r.Body)
			if r.Method != http.MethodPost || r.URL.Path != "/mutation" || err != nil || string(body) != `{}` ||
				r.Header.Get("Authorization") != "Bearer "+httpPostOnceTestBearer || r.Header.Get("Cookie") != "" ||
				r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-Test-Mutation") != "kept" || (r.ProtoMajor == 2) != enableHttp2 {
				t.Error("the native request did not keep the selected protocol, credential and body")
			}
			w.Write([]byte("ok"))
		}))
		server.EnableHTTP2 = enableHttp2
		if enableHttp2 {
			server.StartTLS()
		} else {
			server.Start()
		}
		t.Cleanup(server.Close)
		transport := server.Client().Transport.(*http.Transport)
		transport.MaxConnsPerHost = test.maxConnsPerHost
		dial := transport.DialContext
		transport.DialContext = func(ctx context.Context, network string, address string) (net.Conn, error) {
			conn, err := dial(ctx, network, address)
			if err == nil {
				established.Add(1)
			}
			return conn, err
		}
		strategy := newHttpPostOnceTestStrategy(t, true, server.Client(), server.Client())
		refused := errors.New("synthetic screen closed")
		requestUrl := server.URL + "/mutation"
		body, err := HttpPostOnceWithStrategyRaw(t.Context(), strategy, requestUrl, []byte(`{}`), httpPostOnceTestBearer, func(context.Context) error {
			if established.Load() != 1 || posts.Load() != 0 {
				t.Error("admission did not run between native connection establishment and HTTP dispatch")
			}
			return refused
		})
		if !errors.Is(err, refused) || body != nil || posts.Load() != 0 || established.Load() != 1 {
			t.Fatal("refused native admission reached an HTTP handler or tried another route")
		}
		body, err = HttpPostOnceWithStrategyRaw(t.Context(), strategy, requestUrl, []byte(`{}`), httpPostOnceTestBearer, func(context.Context) error {
			if established.Load() != 2 || posts.Load() != 0 {
				t.Error("the second operation did not admit on its own connection")
			}
			return nil
		})
		if err != nil || string(body) != "ok" || posts.Load() != 1 {
			t.Fatal("the admitted native POST did not complete once")
		}
	}
}

// An admitted mutation's final HTTP status or broken transfer ends the call,
// including on a strategy with a second ready route.
func TestHttpPostOnceNativeReturnsTerminalVerdicts(t *testing.T) {
	for _, test := range []struct {
		status     int
		incomplete bool
		noHeaders  bool
	}{
		{status: http.StatusTemporaryRedirect},
		{status: http.StatusForbidden},
		{status: http.StatusUnauthorized, incomplete: true},
		{incomplete: true},
		{noHeaders: true},
	} {
		var posts, unexpected atomic.Int32
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/mutation" {
				unexpected.Add(1)
				return
			}
			posts.Add(1)
			io.Copy(io.Discard, r.Body)
			if test.noHeaders {
				panic(http.ErrAbortHandler)
			}
			if test.incomplete {
				w.Header().Set("Content-Length", "256")
			}
			if test.status == http.StatusTemporaryRedirect {
				w.Header().Set("Location", "/different-route")
			}
			if test.status != 0 {
				w.WriteHeader(test.status)
			}
			w.Write([]byte(httpPostOnceTestBearer))
		}))
		strategy := newHttpPostOnceTestStrategy(t, true, server.Client(), server.Client())
		admissions := 0
		body, err := HttpPostOnceWithStrategyRaw(t.Context(), strategy, server.URL+"/mutation", []byte(`{}`), httpPostOnceTestBearer, func(context.Context) error {
			admissions++
			return nil
		})
		if err == nil || body != nil || posts.Load() != 1 || unexpected.Load() != 0 || admissions != 1 {
			t.Fatalf("terminal HTTP %d reached %d original and %d other requests with %d admissions", test.status, posts.Load(), unexpected.Load(), admissions)
		}
		var status *HttpStatusError
		if errors.As(err, &status) != (test.status != 0) || status != nil && (status.StatusCode != test.status || len(status.Body) != 0) {
			t.Fatalf("HTTP %d verdict did not retain only the canonical status", test.status)
		}
		if errors.Is(err, errHttpPostOnceIncomplete) != test.incomplete || strings.Contains(fmt.Sprintf("%v %#v", err, err), httpPostOnceTestBearer) {
			t.Fatal("the error lost the incomplete-response verdict or retained provider bytes")
		}
	}
}

// A refusal's code is kept and nothing else of its body, so that a caller can
// tell a sign-in that is too old from a role that may not.
func TestHttpPostOnceKeepsARefusalsCodeAlone(t *testing.T) {
	for _, test := range []struct {
		body string
		want string
	}{
		{body: `{"error":"Sign in again to do this.","code":"sign_in_again"}`, want: `{"code":"sign_in_again"}`},
		{body: `{"error":"no"}`},
		{body: `{"code":7}`},
		{body: `{"code":"` + httpPostOnceTestBearer + `."}`},
		{body: `{"code":"` + strings.Repeat("a", httpPostOnceCodeMaxByteCount+1) + `"}`},
		{body: `[{"code":"sign_in_again"}]`},
	} {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				return
			}
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, test.body)
		}))
		strategy := newHttpPostOnceTestStrategy(t, true, server.Client(), server.Client())
		_, err := HttpPostOnceWithStrategyRaw(t.Context(), strategy, server.URL+"/mutation", []byte(`{}`), httpPostOnceTestBearer, func(context.Context) error { return nil })
		var status *HttpStatusError
		if !errors.As(err, &status) || status.StatusCode != http.StatusForbidden || string(status.Body) != test.want {
			t.Errorf("%s: %+v", test.want, status)
		}
	}
}

// Alt discovery carries no bearer. A refused stream releases its slot and a
// later operation sends one request on its qualified Alt route.
func TestHttpPostOnceAltAdmissionAndDiscovery(t *testing.T) {
	var posts, discovery, unexpected atomic.Int32
	client, connections := newAltMemoryFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/hello" && r.Method == http.MethodGet:
			discovery.Add(1)
			if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
				t.Error("Alt discovery received inherited account credentials")
			}
		case r.URL.Path == "/mutation" && r.Method == http.MethodPost:
			posts.Add(1)
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != `{}` || r.Header.Get("Authorization") != "Bearer "+httpPostOnceTestBearer {
				t.Error("the Alt request did not carry the explicit credential and body")
			}
		default:
			unexpected.Add(1)
		}
		w.Write([]byte("ok"))
	}))
	strategy := newHttpPostOnceTestStrategy(t, false, client)
	requestUrl := "https://" + testAltApiHost + "/mutation"
	refused := errors.New("synthetic enrollment closed")
	body, err := HttpPostOnceWithStrategyRaw(t.Context(), strategy, requestUrl, []byte(`{}`), httpPostOnceTestBearer, func(context.Context) error {
		if discovery.Load() == 0 || connections.Load() == 0 || posts.Load() != 0 {
			t.Error("Alt admission ran outside the ready-stream boundary")
		}
		return refused
	})
	if !errors.Is(err, refused) || body != nil || posts.Load() != 0 {
		t.Fatal("refused Alt admission reached the mutation endpoint")
	}
	waitAltMemorySlot(t, client)
	body, err = HttpPostOnceWithStrategyRaw(t.Context(), strategy, requestUrl, []byte(`{}`), httpPostOnceTestBearer, func(context.Context) error { return nil })
	if err != nil || string(body) != "ok" || posts.Load() != 1 || unexpected.Load() != 0 {
		t.Fatal("the next Alt operation did not complete once")
	}
	waitAltMemorySlot(t, client)
}
