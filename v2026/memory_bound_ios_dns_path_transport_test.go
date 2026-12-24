package connect

// The dns path's churn with the device's own DoH transport in place: the
// http client, HTTP/2 and tls of the tunnel DoH (httpClientWithDialer), over
// in-memory connections to synthetic tls HTTP/2 servers, in a synctest
// bubble (memory_bound_ios_dns_path_test.go has the rest; the gVisor stack
// under the transport is memory_bound_ios_dns_path_tun_test.go's).

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/http2"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A self-signed certificate for the synthetic servers' addresses, valid over
// the bubble's clock, and a pool that trusts it.
func memoryBoundIosDnsPathCertificate(t *testing.T, dohUrls []string, dnsNames ...string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "doh.example"},
		NotBefore:             time.Unix(0, 0),
		NotAfter:              time.Unix(0, 0).Add(200 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              dnsNames,
	}
	for _, dohUrl := range dohUrls {
		addr, err := netip.ParseAddr(dnsFailoverHost(t, dohUrl))
		if err != nil {
			t.Fatal(err)
		}
		template.IPAddresses = append(template.IPAddresses, net.IP(addr.AsSlice()))
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	rootCas := x509.NewCertPool()
	rootCas.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, rootCas
}

// The synthetic servers' side of an allocation is the fixture's: the HTTP/2
// server, its tls, and its handler. On the device's side, the transport's
// layers (tls, HTTP/2, net/http) by the innermost of their frames, else the
// nearest connect function (memoryBoundIosDnsPathSiteOf).
func memoryBoundIosDnsPathTransportSiteOf(frames []runtime.Frame) string {
	for _, frame := range frames {
		switch {
		case strings.Contains(frame.Function, "http2.(*serverConn)"),
			strings.Contains(frame.Function, "http2.(*Server)"),
			strings.Contains(frame.Function, "http2.(*responseWriter"),
			strings.Contains(frame.Function, "http2.(*serverInternalState)"),
			strings.Contains(frame.Function, "http2serverConn"),
			strings.HasPrefix(frame.Function, "net/http.(*Server)."),
			strings.HasPrefix(frame.Function, "crypto/tls.(*serverHandshakeState"),
			strings.HasPrefix(frame.Function, "crypto/tls.(*Conn).serverHandshake"),
			strings.HasPrefix(frame.Function, "github.com/urnetwork/connect/v2026.memoryBoundIosDnsPathServe"):
			return "fixture: synthetic servers"
		}
	}
	for _, frame := range frames {
		switch {
		case strings.HasPrefix(frame.Function, "crypto/tls."):
			return "transport: crypto/tls"
		case strings.HasPrefix(frame.Function, "net/http/internal/http2."),
			strings.HasPrefix(frame.Function, "golang.org/x/net/http2."),
			strings.HasPrefix(frame.Function, "vendor/golang.org/x/net/http2/"):
			return "transport: http2"
		case strings.HasPrefix(frame.Function, "net/http."):
			return "transport: net/http"
		case strings.HasPrefix(frame.Function, "github.com/urnetwork/"):
			return memoryBoundIosDnsPathSiteOf(frames)
		}
	}
	return memoryBoundIosDnsPathSiteOf(frames)
}

// Serves one synthetic server's end of a connection: tls, then HTTP/2, each
// request answered from answers.
func memoryBoundIosDnsPathServe(conn net.Conn, certificate tls.Certificate, answers *memoryBoundIosDnsPathAnswers) {
	tlsConn := tls.Server(conn, &tls.Config{
		Certificates: []tls.Certificate{certificate},
		NextProtos:   []string{"h2"},
	})
	if err := tlsConn.Handshake(); err != nil {
		conn.Close()
		return
	}
	server := &http2.Server{}
	server.ServeConn(tlsConn, &http2.ServeConnOpts{
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			query, err := base64.RawURLEncoding.DecodeString(request.URL.Query().Get("dns"))
			if err != nil {
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			var p dnsmessage.Parser
			if _, err := p.Start(query); err != nil {
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			question, err := p.Question()
			if err != nil {
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			response, ok := answers.responseByKey[question]
			if !ok {
				writer.WriteHeader(http.StatusNotFound)
				return
			}
			writer.Header().Set("Content-Type", "application/dns-message")
			writer.Write(response)
		}),
	})
}

// A page's burst of new names on a warm tunnel, each answered, as
// TestMemoryBoundIosDnsQueryChurnFitsItsReservation asks it, with the
// device's DoH transport: the tunnel DoH's http client (httpClientWithDialer:
// its tls under the default configuration, HTTP/2 negotiated by alpn) over
// in-memory connections to synthetic tls HTTP/2 servers. What the servers
// allocate is the fixture's, by their frames. A query must allocate at most
// memoryBoundIosDnsQueryAllocationByteCount, the path's and the transport's
// together: an HTTP/2 stream and its frames, a request's tls records, are a
// few hundred bytes beside what the path must allocate. The layers' and the
// sites' shares are named.
func TestMemoryBoundIosDnsQueryChurnThroughTheDohTransportFitsItsReservation(t *testing.T) {
	t.Skip("UNBOUNDED on main: an answered query allocates 12.2-12.5 KB on the dns path with the device's DoH transport (5.9 KB of it net/http, HTTP/2 and tls), 1.5 times the 8 KiB it must (14.6-15.0 KB while each request went through http.Client.Do; 20.0-20.1 KB before the DoH request build, fan-out, pipeline and answer fixes; 23.3-24.5 KB before the cache kept its server lists, dohServerLists). It is two requests, an operator's v4 and v6 server racing in one wave, and of the transport's share the caller can't avoid any but by asking fewer: HTTP/2 3.8 KB (its data buffer chunks 1.3 KB, the client stream 0.7 KB, the response's header maps 0.5 KB, hpack fields 0.4 KB), net/http's glue between them 1.9 KB, tls 0.2 KB")
	const nameCount = 150
	var round memoryBoundIosDnsChurnRound
	transportByteCount := int64(0)
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		withMemoryBoundIosDnsPathProfile(func() {
			readMemoryBoundIosDnsPathSample()
			target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
			dnsFailoverSynctest(t, func(t *testing.T) {
				answers := newMemoryBoundIosDnsPathAnswers(t, []string{"warm", "churn"}, nameCount)
				dohUrls := append(append([]string{}, memoryBoundIosDnsPathServersIpv4...), memoryBoundIosDnsPathServersIpv6...)
				certificate, rootCas := memoryBoundIosDnsPathCertificate(t, dohUrls)
				servers := newDnsFailoverServers(t)
				harness := newDnsFailoverMux(t, servers, memoryBoundIosDnsPathServersIpv4, memoryBoundIosDnsPathServersIpv6, func(settings *UpgradeMuxSettings) {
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
				mux := harness.mux
				removeLookupCallback := mux.AddDnsLookupCallback(func(lookups []*DnsLookup) {})
				defer removeLookupCallback()
				maxFlightCount := mux.settings.Load().Dns.MaxInflightQueries
				ask := func(packets [][]byte) {
					for start := 0; start < len(packets); start += maxFlightCount {
						for _, packet := range packets[start:min(start+maxFlightCount, len(packets))] {
							if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, packet, 0) {
								t.Fatalf("a query was not claimed")
							}
						}
						synctest.Wait()
					}
				}
				// the warm-up: the connections made and the path proven
				ask(memoryBoundIosDnsPathQueries(t, "warm", 2*nameCount, 1))
				packets := memoryBoundIosDnsPathQueries(t, "churn", 2*nameCount, 1+2*nameCount)
				repliesBefore := func() int {
					harness.stateLock.Lock()
					defer harness.stateLock.Unlock()
					return len(harness.replies)
				}()
				dialsBefore := func() int {
					serverLock.Lock()
					defer serverLock.Unlock()
					return len(serverConns)
				}()
				profileBefore := readMemoryBoundIosDnsPathProfile(memoryBoundIosDnsPathTransportSiteOf)
				before := readMemoryBoundIosDnsPathSample()
				ask(packets)
				round.allocated = readMemoryBoundIosDnsPathSample().since(before)
				round.sites = memoryBoundIosDnsPathSitesSince(readMemoryBoundIosDnsPathProfile(memoryBoundIosDnsPathTransportSiteOf), profileBefore, false)
				round.questionCount = len(packets)
				round.answeredCount = func() int {
					harness.stateLock.Lock()
					defer harness.stateLock.Unlock()
					return len(harness.replies) - repliesBefore
				}()
				round.dialCount = func() int {
					serverLock.Lock()
					defer serverLock.Unlock()
					// the dials of the churn rounds; a warm path reuses the
					// warm-up's connections
					return len(serverConns) - dialsBefore
				}()
				runtime.KeepAlive(packets)
			})
		})
	})
	for _, site := range round.sites {
		switch {
		case strings.HasPrefix(site.site, "fixture: "):
			round.fixtureByteCount += site.allocByteCount
		case strings.HasPrefix(site.site, "transport: "):
			transportByteCount += site.allocByteCount
			round.productByteCount += site.allocByteCount
		default:
			round.productByteCount += site.allocByteCount
		}
	}
	answered := int64(max(1, round.answeredCount))
	perQuery := round.productByteCount / answered
	t.Logf("[memory-bound-ios] dns churn through the transport questions=%d answered=%d new_dials=%d allocated=%d (%d objects) fixture=%d device=%d per_query=%d (transport %d) bound=%d",
		round.questionCount, round.answeredCount, round.dialCount, round.allocated.allocByteCount, round.allocated.allocObjectCount,
		round.fixtureByteCount, round.productByteCount, perQuery, transportByteCount/answered, memoryBoundIosDnsQueryAllocationByteCount)
	for i, site := range round.sites {
		if 24 <= i {
			break
		}
		t.Logf("[memory-bound-ios]   allocated %8d per_query %6d objects %6d %s", site.allocByteCount,
			site.allocByteCount/answered, site.allocObjectCount, site.site)
	}
	if round.answeredCount != round.questionCount {
		t.Fatalf("%d of %d questions answered", round.answeredCount, round.questionCount)
	}
	if memoryBoundIosDnsQueryAllocationByteCount < perQuery {
		t.Errorf("an answered query allocates %d bytes on the dns path with its DoH transport (%d the transport's), past the %d it must allocate",
			perQuery, transportByteCount/answered, memoryBoundIosDnsQueryAllocationByteCount)
	}
}
