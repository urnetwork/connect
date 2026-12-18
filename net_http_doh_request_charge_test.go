package connect

// The charges of DoH requests and their dials against the owner's dns memory
// target (DohSettings.RequestMemoryByteCount, DialMemoryByteCount): a request
// reserves its own charge and that of the dial it may start; the dial it
// starts takes the dial's charge over and holds it until the dial ends, past
// the request when net/http goes on with the dial; a request that rides a
// pooled connection gives the dial's charge back once it has its connection;
// and a dial with no request's charge to take waits for its own.

import (
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A request canceled while its dial is in its tls handshake gives back its own
// charge at once; net/http goes on with the dial for the next request, and the
// dial holds its charge until it ends.
func TestDohDialChargeOutlivesItsCanceledRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := NewMemoryTarget(1024 * 1024)
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.MaxConcurrentHttpRequests = 1
		settings.RequestTimeout = time.Hour
		settings.TlsTimeout = time.Hour
		settings.MemoryTarget = target
		settings.DnsResolverSettings = &DnsResolverSettings{
			EnableRemoteDoh:   true,
			RemoteDohUrlsIpv4: []string{"https://192.0.2.53/dns-query"},
		}
		// the server's end never reads: the handshake waits on its hello
		peers := make(chan net.Conn, 1)
		settings.DialContextSettings = &DialContextSettings{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				client, peer := net.Pipe()
				peers <- peer
				return client, nil
			},
		}
		cache := NewDohCache(settings)
		defer cache.Close()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			cache.QueryResult(ctx, "A", "detached.example")
		}()
		synctest.Wait()
		if used, expected := target.Used(), settings.RequestMemoryByteCount+settings.DialMemoryByteCount; used != expected {
			t.Fatalf("a request in its dial's handshake holds %d bytes, expected its own and its dial's %d", used, expected)
		}

		cancel()
		<-done
		synctest.Wait()
		if used := target.Used(); used != settings.DialMemoryByteCount {
			t.Fatalf("the canceled request's dial, still in its handshake, holds %d bytes, expected the dial's %d", used, settings.DialMemoryByteCount)
		}

		peer := <-peers
		peer.Close()
		synctest.Wait()
		if used := target.Used(); used != 0 {
			t.Fatalf("the ended dial left %d bytes reserved", used)
		}
	})
}

// A request that dials holds its own charge once its dial has ended; a request
// that rides the pooled connection has given the dial's charge back by the
// time the server has it. An answered request leaves only the charge of the
// answers the cache keeps (DohCache.storeLocked), and nothing once the cache
// drops them.
func TestDohRequestGivesBackItsDialChargeWithAPooledConnection(t *testing.T) {
	arrived := make(chan struct{})
	release := make(chan struct{})
	server := newFamilyHttptestUnstartedServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wire, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		var msg dnsmessage.Message
		if err == nil {
			err = msg.Unpack(wire)
		}
		if err != nil || len(msg.Questions) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case arrived <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		msg.Response = true
		msg.Answers = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: msg.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
			Body:   &dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}},
		}}
		out, err := msg.Pack()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		w.Write(out)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	target := NewMemoryTarget(1024 * 1024)
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = 15 * time.Second
	settings.MemoryTarget = target
	settings.DnsResolverSettings = remoteDohResolverSettings(4, server.URL+"/dns-query")
	settings.DnsResolverSettings.TlsConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
	var dialCount atomic.Int32
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			dialCount.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
	}
	cache := NewDohCache(settings)
	defer cache.Close()

	for index, name := range []string{"dialed.example", "pooled.example"} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			cache.QueryResult(context.Background(), "A", name)
		}()
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the server never had the request", name)
		}
		_, cachedByteCount := dohCacheTargetTestCached(cache)
		if used, expected := target.Used(), settings.RequestMemoryByteCount+cachedByteCount; used != expected {
			t.Errorf("%s: %d bytes are used with the request at the server, expected its own %d beside the cached answers' %d", name, used, settings.RequestMemoryByteCount, cachedByteCount)
		}
		release <- struct{}{}
		<-done
		cachedCount, cachedByteCount := dohCacheTargetTestCached(cache)
		if used := target.Used(); cachedCount != index+1 || used != cachedByteCount {
			t.Errorf("%s: the answered request left %d bytes reserved, expected the charge of %d cached answers, %d (%d answers)", name, used, index+1, cachedByteCount, cachedCount)
		}
	}
	cache.ShedMemory()
	if used := target.Used(); used != 0 {
		t.Errorf("%d bytes stayed reserved once the cache dropped its answers", used)
	}
	if count := dialCount.Load(); count != 1 {
		t.Errorf("%d dials for two requests, expected the second to ride the pooled connection", count)
	}
}

// A dial with no request's charge to take waits for its own within its
// context, and holds it until it ends.
func TestDohDialWithoutARequestChargeWaitsForItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := NewMemoryTarget(64 * 1024)
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.TlsTimeout = time.Hour
		settings.MemoryTarget = target
		var dialCount atomic.Int32
		peers := make(chan net.Conn, 1)
		httpClient := httpClientWithDialer(settings, func(context.Context, string, string) (net.Conn, error) {
			dialCount.Add(1)
			client, peer := net.Pipe()
			peers <- peer
			return client, nil
		}, &dohTlsNameCounts{}, nil)
		defer httpClient.CloseIdleConnections()

		// another owner's charge holds the whole target
		if !target.TryReserve(target.Capacity()) {
			t.Fatal("the target did not admit the other charge")
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			request, err := http.NewRequestWithContext(ctx, "GET", "https://192.0.2.53/dns-query", nil)
			if err != nil {
				t.Error(err)
				return
			}
			if response, err := httpClient.Do(request); err == nil {
				response.Body.Close()
			}
		}()
		synctest.Wait()
		if count := dialCount.Load(); count != 0 {
			t.Fatalf("%d dials started without their charge", count)
		}

		target.Release(target.Capacity())
		synctest.Wait()
		if count, used := dialCount.Load(), target.Used(); count != 1 || used != settings.DialMemoryByteCount {
			t.Fatalf("%d dials holding %d bytes once the target had room, expected one holding %d", count, used, settings.DialMemoryByteCount)
		}

		cancel()
		<-done
		peer := <-peers
		peer.Close()
		synctest.Wait()
		if used := target.Used(); used != 0 {
			t.Fatalf("the ended dial left %d bytes reserved", used)
		}
	})
}
