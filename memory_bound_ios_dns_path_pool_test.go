package connect

// The tunnel DoH's pooled HTTP/2 connections at the iOS packet tunnel's 32/32
// settings, measured against what the device's dns ledger charges for them
// (memory_bound_ios_dns_path_test.go measures held queries). The http client,
// HTTP/2 and tls are the device's own, over in-memory connections to
// synthetic tls HTTP/2 servers, in a synctest bubble.

import (
	"context"
	"crypto/tls"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// One round's measures.
type memoryBoundIosDnsPoolRound struct {
	connCount       int
	answeredCount   int
	ledgerByteCount int64
	// the live heap the device's side retains, by allocation site
	heapByteCount int64
	// the goroutine stacks gained by both ends of the connections, and the
	// device's part of them by goroutine count
	bothEndsStackByteCount int64
	stackByteCount         int64
	creators               map[string]int
	sites                  []memoryBoundIosDnsPathSite
}

// The connections a page's lookups leave pooled, idle, every query answered
// and the http client's timers of the requests that lost their races past
// (they hold a request's state until DohSettings.RequestTimeout).
// Root cause: no ledger charged a connection of the DoH http client, dialing
// or pooled, though it stays open 15 minutes past its last request. What the
// device's side of them retains, with the answers the cache kept, must fit
// what the dns ledger charges (MemoryTarget.Used) and
// memoryBoundIosDnsPathAllowanceByteCount: the heap by allocation site, less
// the synthetic servers', and the stacks, which the readings cannot tell
// apart by owner, in proportion to the device's goroutines among both ends'.
// The first round builds the process's lazy tls state and is not judged.
func TestMemoryBoundIosDnsPooledConnectionsFitTheDnsLedger(t *testing.T) {
	var round memoryBoundIosDnsPoolRound
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		withMemoryBoundIosDnsPathProfile(func() {
			readMemoryBoundIosDnsPathSample()
			for range 2 {
				round = memoryBoundIosDnsPoolRound{creators: map[string]int{}}
				target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
				dnsFailoverSynctest(t, func(t *testing.T) {
					const nameCount = 8
					answers := newMemoryBoundIosDnsPathAnswers(t, []string{"pool"}, nameCount)
					dohUrls := append(append([]string{}, memoryBoundIosDnsPathServersIpv4...), memoryBoundIosDnsPathServersIpv6...)
					certificate, rootCas := memoryBoundIosDnsPathCertificate(t, dohUrls)
					harness := newDnsFailoverMux(t, newDnsFailoverServers(t), memoryBoundIosDnsPathServersIpv4, memoryBoundIosDnsPathServersIpv6, func(settings *UpgradeMuxSettings) {
						memoryBoundIosDnsPathConfigure(target)(settings)
						settings.Dns.Resolver.TlsConfig = &tls.Config{RootCAs: rootCas}
					})
					harness.order(dnsFailoverServerA, dnsFailoverServerA6, dnsFailoverServerB, dnsFailoverServerB6)
					var serverLock sync.Mutex
					serverConns := []net.Conn{}
					harness.cache.remoteClient.httpClient = httpClientWithDialer(
						harness.cache.settings,
						harness.cache.lifecycle.connDialContext(func(ctx context.Context, network string, address string) (net.Conn, error) {
							client, server := net.Pipe()
							serverLock.Lock()
							serverConns = append(serverConns, server)
							serverLock.Unlock()
							go memoryBoundIosDnsPathServe(server, certificate, answers)
							return client, nil
						}),
						&dohTlsNameCounts{},
						nil,
					)
					defer func() {
						serverLock.Lock()
						defer serverLock.Unlock()
						for _, conn := range serverConns {
							conn.Close()
						}
					}()
					defer harness.close()
					packets := memoryBoundIosDnsPathQueries(t, "pool", 2*nameCount, 1)
					synctest.Wait()
					creatorsBefore := memoryBoundIosDnsPathBubbleGoroutines(t)
					profileBefore := readMemoryBoundIosDnsPathProfile(memoryBoundIosDnsPathTransportSiteOf)
					before := readMemoryBoundIosDnsPathSample()
					for _, packet := range packets {
						if !harness.mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, packet, 0) {
							t.Fatalf("a query was not claimed")
						}
					}
					synctest.Wait()
					time.Sleep(2 * harness.cache.settings.RequestTimeout)
					synctest.Wait()
					retained := readMemoryBoundIosDnsPathSample().since(before)
					round.sites = memoryBoundIosDnsPathSitesSince(readMemoryBoundIosDnsPathProfile(memoryBoundIosDnsPathTransportSiteOf), profileBefore, true)
					for creator, n := range memoryBoundIosDnsPathBubbleGoroutines(t) {
						if d := n - creatorsBefore[creator]; d != 0 {
							round.creators[creator] = d
						}
					}
					goroutineCount := memoryBoundIosDnsPathGoroutineCount(round.creators)
					deviceGoroutineCount := 0
					for creator, n := range round.creators {
						if !strings.Contains(creator, "TestMemoryBoundIosDnsPooledConnections") && !strings.Contains(creator, "(*serverConn)") {
							deviceGoroutineCount += n
						}
					}
					round.bothEndsStackByteCount = retained.withStackFloor(goroutineCount).stackByteCount
					round.stackByteCount = round.bothEndsStackByteCount * int64(deviceGoroutineCount) / int64(max(1, goroutineCount))
					for _, site := range round.sites {
						if !strings.HasPrefix(site.site, "fixture: ") {
							round.heapByteCount += site.inUseByteCount
						}
					}
					round.ledgerByteCount = int64(target.Used())
					round.connCount = func() int {
						harness.cache.lifecycle.stateLock.Lock()
						defer harness.cache.lifecycle.stateLock.Unlock()
						return len(harness.cache.lifecycle.pathConns)
					}()
					round.answeredCount = func() int {
						harness.stateLock.Lock()
						defer harness.stateLock.Unlock()
						return len(harness.replies)
					}()
					if round.answeredCount != len(packets) {
						t.Fatalf("%d of %d questions answered", round.answeredCount, len(packets))
					}
					runtime.KeepAlive(packets)
				})
			}
		})
	})
	t.Logf("[memory-bound-ios] pooled dns connections=%d answered=%d ledger=%d heap=%d stacks=%d (both ends %d) goroutines=%v",
		round.connCount, round.answeredCount, round.ledgerByteCount, round.heapByteCount, round.stackByteCount, round.bothEndsStackByteCount, round.creators)
	for i, site := range round.sites {
		if 16 <= i {
			break
		}
		t.Logf("[memory-bound-ios]   in use %8d %s", site.inUseByteCount, site.site)
	}
	if round.connCount == 0 {
		t.Fatal("no connection stayed pooled: the round measures nothing")
	}
	if bound, retained := round.ledgerByteCount+memoryBoundIosDnsPathAllowanceByteCount, round.heapByteCount+round.stackByteCount; bound < retained {
		t.Errorf("%d pooled DoH connections retain %d bytes (heap %d, stacks %d), past the %d the dns ledger charges and the %d allowance",
			round.connCount, retained, round.heapByteCount, round.stackByteCount, round.ledgerByteCount, memoryBoundIosDnsPathAllowanceByteCount)
	}
}
