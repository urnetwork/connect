package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A request url with a space's env secret as its first path segment, as every
// api and platform url has one (sdk ServiceUrl), an id in its query, and the
// parts of it no log line may name.
const testingSecretRequestPath = "/syntheticEnvSecret0123456789/network/auth-client?client_id=01a25961-bacb-95d7-c9cc-9817ca582cac&ref=synthetic-query"

var testingSecretRequestParts = []string{"syntheticEnvSecret", "auth-client", "client_id", "01a25961", "synthetic-query"}

// Fails the test when a line names a part of the request url's path or query.
func requireNoSecretRequestParts(t *testing.T, name string, lines []string) {
	t.Helper()
	for _, line := range lines {
		for _, part := range testingSecretRequestParts {
			if strings.Contains(line, part) {
				t.Errorf("%s: the request line names %q of the url: %q", name, part, line)
			}
		}
	}
}

// Fails the test when lines does not hold want.
func requireLogLine(t *testing.T, name string, lines []string, want string) {
	t.Helper()
	for _, line := range lines {
		if line == want {
			return
		}
	}
	t.Errorf("%s: want the line %q, got %q", name, want, lines)
}

// A strategy of one dialer whose requests go to roundTrip, logging to log.
func newTestRequestLogStrategy(ctx context.Context, log Logger, roundTrip func(request *http.Request) (*http.Response, error)) *ClientStrategy {
	settings := DefaultClientStrategySettings()
	settings.RequestTimeout = time.Minute
	dialer := &clientDialer{
		description:   "synthetic",
		minimumWeight: 1,
		settings:      settings,
		httpClient:    &http.Client{Transport: cancelTestRoundTripper(roundTrip)},
	}
	return &ClientStrategy{
		ctx:               ctx,
		log:               log,
		settings:          settings,
		dialers:           map[*clientDialer]bool{dialer: true},
		extenderIpSecrets: map[netip.Addr]string{},
	}
}

func testingRequestLogResponse(request *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("{}")),
		Request:    request,
	}
}

// A request's verbose log line names its scheme and host, never its path or
// query: a space's env secret is the first segment of every api path (sdk
// ServiceUrl), and the path and query carry ids (owner, 2026-12-08: "Make no
// logs true - logs should not include unhashed ids"). The line used to print
// the url whole, and the error, which quotes it, whole too. A failed attempt
// ends the request, so the strategy does not retry until its timeout.
func TestHttpRequestLogLinesNameNoPathOrQuery(t *testing.T) {
	for _, test := range []struct {
		name string
		fail bool
		want string
	}{
		{name: "answered", want: "[net]http parallel GET https://api.synthetic.example = 200 OK"},
		{name: "failed", fail: true, want: "[net]http parallel GET https://api.synthetic.example = Get: synthetic transport failure"},
	} {
		log := newVerboseRecordingLogger(2)
		ctx, cancel := context.WithCancel(context.Background())
		strategy := newTestRequestLogStrategy(ctx, log, func(request *http.Request) (*http.Response, error) {
			if test.fail {
				cancel()
				return nil, errors.New("synthetic transport failure")
			}
			return testingRequestLogResponse(request), nil
		})
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.synthetic.example"+testingSecretRequestPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		strategy.HttpParallel(request)
		cancel()

		lines := log.linesWith("[net]http parallel")
		requireNoSecretRequestParts(t, test.name, lines)
		requireLogLine(t, test.name, lines, test.want)
	}
}

// The serial strategy's request and hello lines name the scheme and host
// alone, answered or failed: the hello first, then the request on the route
// the hello found. Both lines used to print the url whole.
func TestHttpSerialRequestLogLinesNameNoPathOrQuery(t *testing.T) {
	for _, test := range []struct {
		name        string
		failHello   bool
		failRequest bool
		wants       []string
	}{
		{
			name: "answered",
			wants: []string{
				"[net]http serial hello GET https://api.synthetic.example = 200 OK",
				"[net]http serial POST https://api.synthetic.example = 200 OK",
			},
		},
		{
			name:        "request failed",
			failRequest: true,
			wants: []string{
				"[net]http serial hello GET https://api.synthetic.example = 200 OK",
				"[net]http serial POST https://api.synthetic.example = Post: synthetic request failure",
			},
		},
		{
			name:      "hello failed",
			failHello: true,
			wants: []string{
				"[net]http serial hello GET https://api.synthetic.example = Get: synthetic hello failure",
			},
		},
	} {
		log := newVerboseRecordingLogger(2)
		ctx, cancel := context.WithCancel(context.Background())
		strategy := newTestRequestLogStrategy(ctx, log, func(request *http.Request) (*http.Response, error) {
			if request.Method == http.MethodGet && test.failHello {
				cancel()
				return nil, errors.New("synthetic hello failure")
			}
			if request.Method == http.MethodPost && test.failRequest {
				cancel()
				return nil, errors.New("synthetic request failure")
			}
			return testingRequestLogResponse(request), nil
		})
		body := []byte(`{"synthetic":true}`)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.synthetic.example"+testingSecretRequestPath, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		hello, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.synthetic.example"+testingSecretRequestPath+"&hello=1", nil)
		if err != nil {
			t.Fatal(err)
		}
		strategy.HttpSerial(request, hello)
		cancel()

		lines := log.linesWith("[net]http serial")
		requireNoSecretRequestParts(t, test.name, lines)
		for _, want := range test.wants {
			requireLogLine(t, test.name, lines, want)
		}
	}
}

// A websocket dial's line names the scheme and host alone, upgraded or
// refused. It used to print the dialed url whole, with its path and query.
func TestWsDialLogLinesNameNoPathOrQuery(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("refuse") != "" {
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		conn.Close()
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")

	for _, test := range []struct {
		name   string
		suffix string
		want   string
	}{
		{name: "upgraded", want: "[net]ws dial ws://" + host + " = 101 Switching Protocols"},
		{name: "refused", suffix: "&refuse=1", want: "[net]ws dial ws://" + host + " = websocket: bad handshake"},
	} {
		log := newVerboseRecordingLogger(2)
		settings := DefaultClientStrategySettings()
		settings.EnableResilient = false
		settings.Log = log
		ctx, cancel := context.WithCancel(context.Background())
		strategy := NewClientStrategy(ctx, settings)
		conn, _, err := strategy.WsDialContext(ctx, "ws://"+host+testingSecretRequestPath+test.suffix, nil)
		if conn != nil {
			conn.Close()
		}
		cancel()
		if test.suffix == "" && err != nil {
			t.Fatalf("%s: the dial failed: %v", test.name, err)
		}

		lines := log.linesWith("[net]ws dial")
		requireNoSecretRequestParts(t, test.name, lines)
		requireLogLine(t, test.name, lines, test.want)
	}
}
