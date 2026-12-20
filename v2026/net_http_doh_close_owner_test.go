package connect

// A closed DohCache lets go of its owner (DohCache.Close): net/http keeps an
// HTTP/2 connection's transport reachable after the connection ends, until
// the connection's health check timer fires (DohSettings.Http2ReadIdleTimeout),
// so what a closed cache's transports reach stays live with it.

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
	"weak"
)

// What a cache's settings and dial path reach: on a device, the UpgradeMux
// whose tunnel DoH the cache is, and the multi client behind it. Its pointer
// keeps it out of the runtime's tiny allocations, whose shared 16-byte blocks
// another object would keep live.
type testDohCacheOwner struct {
	dialedAddress atomic.Pointer[string]
	warm          atomic.Bool
}

// Root cause: the DoH transports' dial functions held the cache's settings and
// its dial path, and net/http's HTTP/2 health check timer holds a transport for
// Http2ReadIdleTimeout after its connection ends. A device's closed
// UpgradeMux, and the multi client behind it, stayed live for 10 s after a
// disconnect, and a reconnect inside that held two generations at once.
// Pinned: once the cache is closed, its transports reach neither its settings
// nor its dial path.
func TestDohCacheClosedLetsGoOfItsOwner(t *testing.T) {
	owner := testDohCacheOwnerOfClosedCache(t)
	runtime.GC()
	runtime.GC()
	if owner.Value() != nil {
		t.Fatal("the closed cache's transports keep its owner live")
	}
}

// The owner of a cache that answered one lookup over an HTTP/2 connection and
// was closed.
func testDohCacheOwnerOfClosedCache(t *testing.T) weak.Pointer[testDohCacheOwner] {
	const ipVersion = 4
	answerAddr := netip.MustParseAddr("192.0.2.81")
	server := newFamilyHttptestUnstartedServer(t, ipVersion, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeDohWire(w, r, []netip.Addr{answerAddr}, 60, false)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	owner := &testDohCacheOwner{}
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	// the health check never fires inside the test: the connection's timer
	// holds its transport throughout
	settings.Http2ReadIdleTimeout = time.Hour
	settings.DnsResolverSettings = remoteDohResolverSettings(ipVersion, server.URL+"/dns-query")
	settings.DnsResolverSettings.TlsConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
	settings.DohPathWarm = owner.warm.Load
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			owner.dialedAddress.Store(&address)
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
	}
	cache := NewDohCache(settings)
	if addrs, _ := cache.QueryResult(t.Context(), "A", "owner.example"); len(addrs) != 1 || addrs[0] != answerAddr {
		t.Fatalf("the lookup answered %v, expected %s", addrs, answerAddr)
	}
	if owner.dialedAddress.Load() == nil {
		t.Fatal("the lookup dialed no connection")
	}
	cache.Close()
	return weak.Make(owner)
}
