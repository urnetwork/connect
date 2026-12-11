package connect

import (
	"context"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A device's log at the default level names no domain the person looked up
// (owner, 2026-12-08: "Mask them everywhere"). A stale serve used to log the
// domain it served at the default level, so every site whose lookup leaned on
// the cache was in the device's log, and in every upload of it. V(1) still
// names the domain, for a person who turns on verbose logging.
func TestDohStaleServeLogNamesNoDomainByDefault(t *testing.T) {
	for _, verbosity := range []int32{0, 1} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		domain := "stale-site.example"
		staleIp := testDocAddr(4, 41)
		var failing atomic.Bool
		server := newFamilyHttptestServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failing.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			writeDohWire(w, r, []netip.Addr{staleIp}, 60, false)
		}))
		defer server.Close()

		settings := DefaultDohSettings()
		settings.RequestTimeout = 1 * time.Second
		settings.DnsResolverSettings.EnableRemoteDoh = true
		settings.DnsResolverSettings.EnableRemoteDns = false
		settings.DnsResolverSettings.EnableLocalDns = false
		setRemoteDohUrls(settings, 4, server.URL)

		dohCache := NewDohCache(settings)
		log := newVerboseRecordingLogger(verbosity)
		dohCache.log = log

		if addrs, _ := dohCache.QueryResult(ctx, testDnsRecordType(4), domain); !slices.Contains(addrs, staleIp) {
			t.Fatalf("the first lookup did not resolve: %v", addrs)
		}
		expireCachedDohEntry(t, dohCache, testDnsRecordType(4), domain, 1*time.Second)
		failing.Store(true)
		if addrs, _ := dohCache.QueryResult(ctx, testDnsRecordType(4), domain); !slices.Contains(addrs, staleIp) {
			t.Fatalf("the stale answer was not served: %v", addrs)
		}

		lines := log.linesWith("[doh]serve stale")
		if len(lines) != 1 {
			t.Fatalf("at V(%d), stale serve lines = %q, want one (all lines %q)", verbosity, lines, log.lines())
		}
		named := strings.Contains(lines[0], domain)
		if verbosity == 0 && named {
			t.Errorf("at the default level, the stale serve names the looked-up domain: %q", lines[0])
		}
		if verbosity == 1 && !named {
			t.Errorf("at V(1), the stale serve does not name the domain: %q", lines[0])
		}
	}
}
