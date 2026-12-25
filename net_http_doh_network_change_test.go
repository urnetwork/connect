package connect

// A network change withdraws a DoH cache's work on the old path while the
// cache stays open (DohCache.NetworkChanged): the requests in flight, the
// dials they wait on, the dials net/http detached from a canceled request,
// and the connections dialed before the change, idle or in use, end at the
// change, and a lookup they served asks again on the new path.

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A tunnel resolver's settings with one synthetic server and timers that
// never end within a test, so only the network change can end a dial.
func testDohNetworkChangeSettings(dial DialContextFunction) *DohSettings {
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = time.Hour
	settings.TlsTimeout = time.Hour
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh:   true,
		RemoteDohUrlsIpv4: []string{"https://192.0.2.53/dns-query"},
	}
	settings.DialContextSettings = &DialContextSettings{DialContext: dial}
	return settings
}

// A dial that records its context and blocks until it ends.
type testDohBlockedDials struct {
	stateLock sync.Mutex
	dialCtxs  []context.Context
}

func (self *testDohBlockedDials) dial(ctx context.Context, _ string, _ string) (net.Conn, error) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.dialCtxs = append(self.dialCtxs, ctx)
	}()
	<-ctx.Done()
	return nil, ctx.Err()
}

func (self *testDohBlockedDials) ctxs() []context.Context {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]context.Context(nil), self.dialCtxs...)
}

// net/http detaches a dial from the request that started it, so that another
// request can use the connection. A dial whose request was canceled before
// the change ends at the change, and the cache keeps dialing for the new
// path. (On go1.27 the transport's own CloseIdleConnections already cancels a
// dial no request waits on; the dial a live request waits on is the one the
// change used to leave running, see
// TestTunnelDohDialOfAnInFlightRequestIsWithdrawnOnNetworkChange.)
func TestTunnelDohDetachedDialIsCanceledOnNetworkChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dials := &testDohBlockedDials{}
		cache := NewDohCache(testDohNetworkChangeSettings(dials.dial))
		defer cache.Close()

		query := func(name string) (context.CancelFunc, chan struct{}) {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				cache.QueryResult(ctx, "A", name)
			}()
			synctest.Wait()
			return cancel, done
		}
		cancel, done := query("detached.example")
		if count := len(dials.ctxs()); count != 1 {
			t.Fatalf("%d dials for one query, expected 1", count)
		}
		cancel()
		<-done
		synctest.Wait()
		detachedCtx := dials.ctxs()[0]
		if detachedCtx.Err() != nil {
			t.Fatal("the dial ended with its request: net/http did not detach it")
		}

		cache.NetworkChanged()
		if detachedCtx.Err() == nil {
			t.Fatal("the network change left the old path's detached dial running")
		}
		synctest.Wait()

		cancel, done = query("newpath.example")
		defer func() {
			cancel()
			<-done
		}()
		if count := len(dials.ctxs()); count != 2 {
			t.Fatalf("%d dials after the change, expected a new one for the new path", count)
		}
		if newCtx := dials.ctxs()[1]; newCtx.Err() != nil {
			t.Fatalf("the new path's dial was canceled: %v", context.Cause(newCtx))
		}
	})
}

// Root cause: the network change closed only the idle connections, which on
// go1.27 also cancels a dial no request waits on, but the requests in flight
// were never withdrawn, so a dial a live request still waited on kept running
// on the old path (for the tun's 30s while cold) and held its request and
// connection slots. Pinned: the change cancels the request and its dial, and
// the lookup, whose own deadline is far off, asks again on the new path at
// once rather than fail.
func TestTunnelDohDialOfAnInFlightRequestIsWithdrawnOnNetworkChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dials := &testDohBlockedDials{}
		cache := NewDohCache(testDohNetworkChangeSettings(dials.dial))
		defer cache.Close()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			cache.QueryResult(ctx, "A", "inflight.example")
		}()
		defer func() {
			cancel()
			<-done
		}()
		synctest.Wait()
		if count := len(dials.ctxs()); count != 1 {
			t.Fatalf("%d dials for one query, expected 1", count)
		}
		oldCtx := dials.ctxs()[0]

		cache.NetworkChanged()
		if oldCtx.Err() == nil {
			t.Fatal("the network change left running the old path's dial that a live request waits on")
		}
		if cause := context.Cause(oldCtx); !errors.Is(cause, errDohNetworkChanged) {
			t.Errorf("the old path's dial ended with %v, expected the network change", cause)
		}
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("the lookup failed at the change with its deadline far off")
		default:
		}
		if count := len(dials.ctxs()); count != 2 {
			t.Fatalf("%d dials after the change, expected the lookup to dial again on the new path", count)
		}
		if newCtx := dials.ctxs()[1]; newCtx.Err() != nil {
			t.Fatalf("the new path's dial was canceled: %v", context.Cause(newCtx))
		}
	})
}

// A connection the cache dialed, which reports its close.
type testDohClosingConn struct {
	net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func (self *testDohClosingConn) Close() error {
	self.closeOnce.Do(func() {
		close(self.closed)
	})
	return self.Conn.Close()
}

// Root cause: the network change closed only the idle connections. An HTTP/2
// connection carrying a request at the change was in use, so it stayed
// pooled after the request ended, and the new path's requests rode the old
// path's connection. Pinned: the change closes it under the stalled request,
// so the request's lookup and a lookup after the change answer on the new
// path over a connection of its own.
func TestTunnelDohInUseConnectionOfTheOldPathIsClosedOnNetworkChange(t *testing.T) {
	const ipVersion = 4
	answerAddr := netip.MustParseAddr("192.0.2.80")
	stallEntered := make(chan struct{})
	var stallCount atomic.Int32
	server := newFamilyHttptestUnstartedServer(t, ipVersion, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wire, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var p dnsmessage.Parser
		if _, err := p.Start(wire); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		question, err := p.Question()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// the first request of the stalled name rides a stalled path: it
		// gets no answer while its connection lives
		if strings.HasPrefix(question.Name.String(), "stall.") && stallCount.Add(1) == 1 {
			close(stallEntered)
			<-r.Context().Done()
			return
		}
		writeDohWire(w, r, []netip.Addr{answerAddr}, 60, false)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	serverAddress := server.Listener.Addr().String()
	connsLock := sync.Mutex{}
	var conns []*testDohClosingConn
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = time.Hour
	settings.DnsResolverSettings = remoteDohResolverSettings(ipVersion, server.URL+"/dns-query")
	settings.DnsResolverSettings.TlsConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			if address != serverAddress {
				return nil, &net.AddrError{Err: "unexpected DoH address", Addr: address}
			}
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			closingConn := &testDohClosingConn{Conn: conn, closed: make(chan struct{})}
			connsLock.Lock()
			defer connsLock.Unlock()
			conns = append(conns, closingConn)
			return closingConn, nil
		},
	}
	cache := NewDohCache(settings)
	defer cache.Close()
	dialedConns := func() []*testDohClosingConn {
		connsLock.Lock()
		defer connsLock.Unlock()
		return append([]*testDohClosingConn(nil), conns...)
	}

	stalledDone := make(chan []netip.Addr, 1)
	go func() {
		addrs, _ := cache.QueryResult(context.Background(), "A", "stall.example")
		stalledDone <- addrs
	}()
	select {
	case <-stallEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the stalled request did not reach the server")
	}
	if count := len(dialedConns()); count != 1 {
		t.Fatalf("%d connections for one request, expected 1", count)
	}
	oldConn := dialedConns()[0]

	cache.NetworkChanged()
	select {
	case <-oldConn.closed:
	default:
		t.Fatal("the network change left open the old path's connection that a request was using")
	}
	select {
	case addrs := <-stalledDone:
		if len(addrs) != 1 || addrs[0] != answerAddr {
			t.Fatalf("the stalled lookup answered %v on the new path, expected %s", addrs, answerAddr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stalled lookup did not answer on the new path")
	}
	if addrs, _ := cache.QueryResult(context.Background(), "A", "after.example"); len(addrs) != 1 || addrs[0] != answerAddr {
		t.Fatalf("a lookup after the change answered %v, expected %s", addrs, answerAddr)
	}
	if connCount := len(dialedConns()); connCount < 2 {
		t.Fatalf("%d connections, expected the new path's own beside the closed old one", connCount)
	}
}

// The mux's host fallback is withdrawn at a network change like the tunnel's
// resolvers, but its lookups do not ask the host again: an ask after the
// change could come after the fallback's connect window closed
// (DnsUpgradeSettings.FallbackUntilTunnelReady). Its dial ends at the change,
// and the lookup ends with it, with no second dial.
func TestHostFallbackDohIsWithdrawnWithoutAskingAgainOnNetworkChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dials := &testDohBlockedDials{}
		settings := testDohNetworkChangeSettings(dials.dial)
		cache := NewDohCache(settings)
		defer cache.Close()

		done := make(chan struct{})
		var authoritative bool
		go func() {
			defer close(done)
			_, authoritative = cache.QueryResult(context.Background(), "A", "fallback.example")
		}()
		synctest.Wait()
		if count := len(dials.ctxs()); count != 1 {
			t.Fatalf("%d dials for one query, expected 1", count)
		}
		oldCtx := dials.ctxs()[0]

		cache.networkChangedWithoutRetry()
		if oldCtx.Err() == nil {
			t.Fatal("the network change left the host path's dial running")
		}
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("the withdrawn host lookup did not end")
		}
		if authoritative {
			t.Fatal("the withdrawn host lookup answered")
		}
		if count := len(dials.ctxs()); count != 1 {
			t.Fatalf("%d dials, expected the withdrawn host lookup not to ask again", count)
		}
	})
}

// A context a network change withdraws after a request's admission checked it
// and before the admission waits: Err reports it live at the first call and
// canceled from then on, and Done never fires, so the wait can end only at a
// slot.
type testDohLateCanceledCtx struct {
	context.Context
	errCallCount atomic.Int32
}

func (self *testDohLateCanceledCtx) Done() <-chan struct{} {
	return nil
}

func (self *testDohLateCanceledCtx) Err() error {
	if self.errCallCount.Add(1) == 1 {
		return nil
	}
	return context.Canceled
}

// Root cause: a request of the old path that passed its admission's check
// just before a network change read the recovery slots only when it went to
// wait, after the change had opened them, and took one with its context
// already canceled: an old-path request in a slot reserved for the new path.
// Pinned: a request whose context ended by the time it holds a slot gives
// the slot back and is not admitted, while a live request of the new path is.
func TestTunnelDohWaiterWithdrawnBeforeItsWaitTakesNoRecoverySlot(t *testing.T) {
	settings := testDohNetworkChangeSettings((&testDohBlockedDials{}).dial)
	settings.MaxConcurrentHttpRequests = 2
	cache := NewDohCache(settings)
	defer cache.Close()
	client := cache.remoteClient
	recoverySlotCount := cap(cache.lifecycle.recoverySem)
	if recoverySlotCount == 0 {
		t.Fatal("the cache has no recovery slots")
	}

	// the old path's requests hold every slot when the network changes
	var heldAdmissions []dohRequestAdmission
	for range cap(client.httpSem) {
		admission, admitted := client.admitRequest(context.Background(), false, false)
		if !admitted || admission.recovery {
			t.Fatal("an ordinary slot was not admitted")
		}
		heldAdmissions = append(heldAdmissions, admission)
	}
	defer func() {
		for _, admission := range heldAdmissions {
			client.releaseRequest(admission)
		}
	}()
	cache.NetworkChanged()
	if count := cache.lifecycle.withdrawnSlots(); count != len(heldAdmissions) {
		t.Fatalf("%d withdrawn slots, expected %d", count, len(heldAdmissions))
	}

	if admission, admitted := client.admitRequest(&testDohLateCanceledCtx{Context: context.Background()}, false, false); admitted {
		client.releaseRequest(admission)
		t.Fatalf("a request withdrawn before its wait was admitted (recovery slot %t)", admission.recovery)
	}
	if count := len(cache.lifecycle.recoverySem); count != 0 {
		t.Fatalf("%d recovery slots held after a withdrawn request's admission, expected none", count)
	}

	admission, admitted := client.admitRequest(context.Background(), false, false)
	if !admitted || !admission.recovery {
		t.Fatalf("a live request of the new path was not admitted to a recovery slot (admitted %t)", admitted)
	}
	client.releaseRequest(admission)
}
