package connect

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A strategy with a phone's HTTP/2 windows and an owner's 1-MiB ledger, over one
// route to an HTTP/2 server in the test's bubble. The server answers with as
// many bytes as the query's `bytes`, after a `held` request got its turn from
// answerHeld, without a Content-Length for an `unsized` one, and with the
// `status` asked for.
type canceledBodyWindowTest struct {
	strategy *ClientStrategy
	dialer   *clientDialer
	// the owner's ledger
	budget     *TransferMemoryBudget
	answerHeld chan struct{}
	dialCount  atomic.Int64
	// the requests the server has, and the bytes the clients' connections read
	requestCount     atomic.Int64
	arrivedByteCount atomic.Int64
	// the requests' `id`, as they came, and the server's ends of the
	// connections
	stateLock  sync.Mutex
	requestIds []string
	conns      []net.Conn
	// closed, the server reads nothing more from its connections so far
	deaf atomic.Pointer[chan struct{}]
	// set, what comes on the connections so far is lost, as on a path that
	// went dark
	dark atomic.Pointer[atomic.Bool]
	// how many times every connection there is ends, each once the server has
	// endRequestCount requests, which it leaves unanswered
	endCount        atomic.Int64
	endRequestCount int64
	// how many of the next requests have their stream alone reset, unanswered
	abortCount atomic.Int64
	// what a dial takes, and whether the server refuses it
	dialTime time.Duration
	away     atomic.Bool
	// the dials begun, those refused too, and the most at once
	dialStartCount   atomic.Int64
	dialingCount     atomic.Int64
	dialingMostCount atomic.Int64
	stop             func()
}

// A server's end of a connection that stops reading as the gate closes.
type canceledBodyWindowTestDeafConn struct {
	net.Conn
	deaf   chan struct{}
	dark   *atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func (self *canceledBodyWindowTestDeafConn) Read(b []byte) (int, error) {
	select {
	case <-self.deaf:
		<-self.closed
		return 0, net.ErrClosed
	default:
	}
	n, err := self.Conn.Read(b)
	for err == nil && self.dark.Load() {
		n, err = self.Conn.Read(b)
	}
	return n, err
}

func (self *canceledBodyWindowTestDeafConn) Close() error {
	self.once.Do(func() { close(self.closed) })
	return self.Conn.Close()
}

// A client's connection that counts what is read from it.
type canceledBodyWindowTestCountedConn struct {
	net.Conn
	readByteCount *atomic.Int64
}

func (self *canceledBodyWindowTestCountedConn) Read(b []byte) (int, error) {
	n, err := self.Conn.Read(b)
	self.readByteCount.Add(int64(n))
	return n, err
}

func newCanceledBodyWindowTest(t *testing.T) *canceledBodyWindowTest {
	const kib = 1024
	test := &canceledBodyWindowTest{
		budget:     NewTransferMemoryBudget(1024 * kib),
		answerHeld: make(chan struct{}),
	}
	deaf := make(chan struct{})
	test.deaf.Store(&deaf)
	test.dark.Store(&atomic.Bool{})
	certificate, rootCas := bodyLedgerTestCertificate(t)
	listener := newBodyLedgerTestPipeListener()
	httpServer := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestCount := test.requestCount.Add(1)
			defer test.requestCount.Add(-1)
			if 0 < test.endCount.Load() {
				if requestCount == test.endRequestCount {
					test.endCount.Add(-1)
					test.endConns()
				}
				<-r.Context().Done()
				return
			}
			if 0 <= test.abortCount.Add(-1) {
				panic(http.ErrAbortHandler)
			}
			byteCount, _ := strconv.Atoi(r.URL.Query().Get("bytes"))
			func() {
				test.stateLock.Lock()
				defer test.stateLock.Unlock()
				test.requestIds = append(test.requestIds, r.URL.Query().Get("id"))
			}()
			if r.URL.Query().Has("held") {
				select {
				case <-test.answerHeld:
				case <-r.Context().Done():
					return
				}
			}
			if r.URL.Query().Has("unsized") {
				w.(http.Flusher).Flush()
			} else {
				w.Header().Set("Content-Length", strconv.Itoa(byteCount))
			}
			if status, err := strconv.Atoi(r.URL.Query().Get("status")); err == nil {
				w.WriteHeader(status)
			}
			w.Write(bytes.Repeat([]byte{0x5a}, byteCount))
		}),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate}},
		ErrorLog:  log.New(io.Discard, "", 0),
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		httpServer.ServeTLS(listener, "", "")
	}()

	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.ConnectSettings.Log = settings.Log
	// the windows of a 28-MiB budget (DefaultClientStrategySettings)
	settings.Http2MaxReceiveBufferPerConnection = 448 * kib
	settings.Http2MaxReceiveBufferPerStream = 224 * kib
	settings.GetRetryCount = 0
	strategy := &ClientStrategy{
		ctx:               t.Context(),
		log:               settings.Log,
		settings:          settings,
		extenderIpSecrets: map[netip.Addr]string{},
	}
	dialer := &clientDialer{
		description:   "answering",
		minimumWeight: 1,
		settings:      settings,
		dialTlsContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			test.dialStartCount.Add(1)
			defer test.dialingCount.Add(-1)
			if dialingCount := test.dialingCount.Add(1); test.dialingMostCount.Load() < dialingCount {
				test.dialingMostCount.Store(dialingCount)
			}
			time.Sleep(test.dialTime)
			if test.away.Load() {
				return nil, net.ErrClosed
			}
			conn, peer := net.Pipe()
			func() {
				test.stateLock.Lock()
				defer test.stateLock.Unlock()
				test.conns = append(test.conns, peer)
			}()
			select {
			case listener.conns <- &canceledBodyWindowTestDeafConn{Conn: peer, deaf: *test.deaf.Load(), dark: test.dark.Load(), closed: make(chan struct{})}:
			case <-listener.closed:
				return nil, net.ErrClosed
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			owned, err := ownClientHttpPoolConn(ctx, &canceledBodyWindowTestCountedConn{Conn: conn, readByteCount: &test.arrivedByteCount})
			if err != nil {
				return nil, err
			}
			tlsConn := tls.Client(owned, &tls.Config{RootCAs: rootCas, ServerName: "api.example", NextProtos: []string{"h2"}})
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				tlsConn.Close()
				return nil, err
			}
			test.dialCount.Add(1)
			return tlsConn, nil
		},
		responseBodyShare: &strategy.responseBodyBudget,
	}
	strategy.dialers = map[*clientDialer]bool{dialer: true}
	strategy.SetResponseBodyBudget(test.budget)
	test.strategy = strategy
	test.dialer = dialer
	test.stop = func() {
		dialer.retire()
		httpServer.Close()
		<-served
	}
	return test
}

// Closes the server's end of every connection there is.
func (self *canceledBodyWindowTest) endConns() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, conn := range self.conns {
		conn.Close()
	}
	self.conns = nil
}

func (self *canceledBodyWindowTest) get(ctx context.Context, query string) ([]byte, error) {
	return HttpGetWithStrategyRaw(ctx, self.strategy, "https://api.example/answer?"+query, "")
}

// Why a small answer did not come within a second on the connection the
// test's others used; empty when it did.
func (self *canceledBodyWindowTest) smallAnswerFailure(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	body, err := self.get(ctx, "bytes=2048")
	if err != nil || len(body) != 2048 {
		return fmt.Sprintf("an answer read %d bytes of 2048 in a second: %v", len(body), err)
	}
	if got := self.dialCount.Load(); got != 1 {
		return fmt.Sprintf("the answers came over %d connections, want one", got)
	}
	return ""
}

// Waits until as many goroutines as want run a function whose frame has name,
// and returns the last count.
func waitCanceledBodyWindowTestGoroutines(ctx context.Context, name string, want func(count int) bool) int {
	for {
		stacks := make([]byte, 16*1024*1024)
		stacks = stacks[:runtime.Stack(stacks, true)]
		count := 0
		for stack := range bytes.SplitSeq(stacks, []byte("\n\n")) {
			if bytes.Contains(stack, []byte(name)) {
				count += 1
			}
		}
		if want(count) || ctx.Err() != nil {
			return count
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// The answers of a connection share its receive window, and one canceled
// unread gives back what it took of it: those that ended at their timeout,
// and those canceled while they waited for room in the body share, large or
// small.
//
// Root cause: a response whose request context had ended was dropped without
// closing its body, and net/http returns the window of bytes that came and
// were not read only as the body is read or closed. So each kept its unread
// bytes for the connection's life, and once they made up its window no later
// answer arrived on it.
func TestCanceledAnswersGiveTheirConnectionWindowBack(t *testing.T) {
	const kib = 1024
	for _, test := range []struct {
		name        string
		byteCount   int
		answerCount int
		// all asked for at once and left to their timeout, or canceled one
		// after another
		timeout bool
	}{
		{name: "after 24 of 200 KiB that timed out", byteCount: 200 * kib, answerCount: 24, timeout: true},
		{name: "after 12 of 100 KiB canceled waiting for room", byteCount: 100 * kib, answerCount: 12},
		{name: "after 300 of 2 KiB canceled waiting for room", byteCount: 2 * kib, answerCount: 300},
	} {
		var beforeFailure, failure string
		var heldByteCount ByteCount
		synctest.Test(t, func(t *testing.T) {
			api := newCanceledBodyWindowTest(t)
			defer api.stop()
			beforeFailure = api.smallAnswerFailure(t.Context())
			// other reads hold the share
			share := api.strategy.responseBodyBudget.Load().share
			shareByteCount := share.TotalByteCount()
			if !share.TryReserve(shareByteCount) {
				t.Fatal("the other reads could not reserve")
			}
			query := "bytes=" + strconv.Itoa(test.byteCount)
			if test.timeout {
				var answers sync.WaitGroup
				for range test.answerCount {
					answers.Add(1)
					go func() {
						defer answers.Done()
						api.get(t.Context(), query)
					}()
				}
				answers.Wait()
			} else {
				for range test.answerCount {
					ctx, cancel := context.WithCancel(t.Context())
					returned := make(chan struct{})
					go func() {
						defer close(returned)
						api.get(ctx, query)
					}()
					// the answer has come and waits for room
					synctest.Wait()
					cancel()
					<-returned
				}
			}
			share.Release(shareByteCount)
			failure = api.smallAnswerFailure(t.Context())
			heldByteCount = api.budget.HeldByteCount()
		})
		// reported outside the bubble, whose failure would end the loop
		if beforeFailure != "" {
			t.Errorf("before the answers, %s", beforeFailure)
		}
		if failure != "" {
			t.Errorf("CANCELED_BODY_WINDOW: %s, %s", test.name, failure)
		}
		if heldByteCount != 0 {
			t.Errorf("%s, the ledger holds %d", test.name, heldByteCount)
		}
	}
}

// A body whose read lets a race's other route answer first.
type canceledBodyWindowTestWinnerBody struct {
	answerOther func()
	read        bool
}

func (self *canceledBodyWindowTestWinnerBody) Read(b []byte) (int, error) {
	if self.read {
		return 0, io.EOF
	}
	self.read = true
	self.answerOther()
	return copy(b, "{}"), io.EOF
}

func (self *canceledBodyWindowTestWinnerBody) Close() error {
	return nil
}

// A route that loses a GET's race again and again, its small answer come and
// not read each time, still answers when it is the only one. Root cause as in
// TestCanceledAnswersGiveTheirConnectionWindowBack: 256 answers of 2 KiB made
// up the window of its connection, with no large answer and no wait.
func TestRaceLosersGiveTheirConnectionWindowBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const raceCount = 300
		api := newCanceledBodyWindowTest(t)
		defer api.stop()
		winner := &clientDialer{
			description:   "winning",
			minimumWeight: 1,
			settings:      api.strategy.settings,
			httpClient: &http.Client{Transport: cancelTestRoundTripper(func(request *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Status:        "200 OK",
					Header:        http.Header{},
					ContentLength: -1,
					Body: &canceledBodyWindowTestWinnerBody{answerOther: func() {
						// the winner is selected: the loser's answer comes now
						synctest.Wait()
						api.answerHeld <- struct{}{}
						synctest.Wait()
					}},
					Request: request,
				}, nil
			})},
		}
		routes := map[*clientDialer]bool{api.dialer: true, winner: true}
		api.strategy.dialers = routes
		for range raceCount {
			for dialer := range routes {
				// neither route goes first
				dialer.mutex.Lock()
				dialer.successCount, dialer.lastSuccessTime = 0, time.Time{}
				dialer.mutex.Unlock()
			}
			if body, err := api.get(t.Context(), "held&bytes=2048"); err != nil || string(body) != "{}" {
				t.Fatalf("a race answered %q: %v", body, err)
			}
		}
		api.strategy.dialers = map[*clientDialer]bool{api.dialer: true}
		if failure := api.smallAnswerFailure(t.Context()); failure != "" {
			t.Errorf("CANCELED_BODY_WINDOW: after %d races lost, %s", raceCount, failure)
		}
	})
}

// On a connection that takes no more bytes the close of a canceled answer
// waits, and nothing waits for it: each canceled request returns while the
// closes wait, with its slot, its memory and its client's lease given back.
// The closes that wait are at most the answers that had come, however many
// requests are canceled on the connection after them, and all end with it: at
// its write's own timeout (ConnectTimeout), or when the route drops its
// client, as a network change does. In real time: a goroutine that waits for a
// mutex is not durably blocked, so a test bubble's time would stand still.
func TestCanceledAnswersOnAConnectionThatCannotWriteReturnAtOnce(t *testing.T) {
	const answerCount = 8
	for _, test := range []struct {
		name           string
		connectTimeout time.Duration
		dropsClient    bool
	}{
		{name: "the write times out", connectTimeout: 2 * time.Second},
		{name: "the route drops its client", connectTimeout: time.Hour, dropsClient: true},
	} {
		func() {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			api := newCanceledBodyWindowTest(t)
			defer api.stop()
			api.strategy.settings.ConnectSettings.ConnectTimeout = test.connectTimeout
			// A request that finds its connection dead asks again on a new one
			// after a pause drawn from the whole of this, and the default is as
			// long as the request's timeout.
			api.strategy.settings.ReconnectTimeout = 100 * time.Millisecond
			if body, err := api.get(ctx, "bytes=2048"); err != nil || len(body) != 2048 {
				t.Fatalf("%s: before, an answer read %d bytes: %v", test.name, len(body), err)
			}
			share := api.strategy.responseBodyBudget.Load()
			shareByteCount := share.share.TotalByteCount()
			if !share.share.TryReserve(shareByteCount) {
				t.Fatal("the other reads could not reserve")
			}
			pool := api.dialer.httpPool

			// asks for count answers with get, and once each runs in name ends
			// them
			cancelRequests := func(count int, get func(ctx context.Context), name string, beforeCancel func()) {
				requestCtx, requestCancel := context.WithCancel(ctx)
				defer requestCancel()
				var requests sync.WaitGroup
				for range count {
					requests.Add(1)
					go func() {
						defer requests.Done()
						get(requestCtx)
					}()
				}
				if got := waitCanceledBodyWindowTestGoroutines(ctx, name, func(got int) bool { return got == count }); got != count {
					t.Fatalf("%s: %d of %d requests are in %s", test.name, got, count, name)
				}
				beforeCancel()
				requestCancel()
				returned := make(chan struct{})
				go func() {
					defer close(returned)
					requests.Wait()
				}()
				select {
				case <-returned:
				case <-ctx.Done():
					t.Fatalf("%s: canceled requests wait for the connection", test.name)
				}
			}
			// the goroutines that close canceled answers, from their start
			closing := "created by github.com/urnetwork/connect.closeCanceledHttpResponseBody"
			atMostAnswers := func(count int) bool { return 1 <= count && count <= answerCount }
			// the answers have come and wait for room
			cancelRequests(answerCount, func(ctx context.Context) { api.get(ctx, "bytes=2048") }, "readHttpResponseBodyReserved(", func() { close(*api.deaf.Load()) })
			// what the requests held is back while the closes wait
			if held := api.budget.HeldByteCount() - shareByteCount; held != 0 {
				t.Errorf("%s: the canceled requests hold %d of the ledger", test.name, held)
			}
			if used := share.requestSlots.UsedByteCount(); used != 0 {
				t.Errorf("%s: the canceled requests hold %d slots", test.name, used)
			}
			activeCount := func() int {
				pool.stateLock.Lock()
				defer pool.stateLock.Unlock()
				return pool.activeCount
			}()
			if activeCount != 0 {
				t.Errorf("%s: the canceled requests hold %d leases of their client", test.name, activeCount)
			}
			if test.dropsClient {
				if count := waitCanceledBodyWindowTestGoroutines(ctx, closing, atMostAnswers); !atMostAnswers(count) {
					t.Errorf("%s: %d closes wait for the connection once the requests returned, want 1 to %d", test.name, count, answerCount)
				}
				// no request is sent on the connection, so no answer comes;
				// requests for small answers, which take no turns
				cancelRequests(4*answerCount, func(ctx context.Context) { api.getSmall(ctx, 2048) }, "http2.(*ClientConn).roundTrip(", func() {})
				if count := waitCanceledBodyWindowTestGoroutines(ctx, closing, atMostAnswers); !atMostAnswers(count) {
					t.Errorf("%s: %d closes wait after more requests were canceled, want 1 to %d", test.name, count, answerCount)
				}
				api.dialer.Close()
			}
			if count := waitCanceledBodyWindowTestGoroutines(ctx, closing, func(count int) bool { return count == 0 }); count != 0 {
				t.Errorf("%s: %d closes wait after the connection ended", test.name, count)
			}
			share.share.Release(shareByteCount)
			// The next request dials: at once, or after the write's timeout, whose
			// connection is still pooled, once an attempt has failed on it.
			deaf := make(chan struct{})
			api.deaf.Store(&deaf)
			if body, err := api.get(ctx, "bytes=2048"); err != nil || len(body) != 2048 {
				t.Errorf("%s: the next connection's answer read %d bytes: %v", test.name, len(body), err)
			}
		}()
	}
}
