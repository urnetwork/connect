package connect

// The name the DoH dials of servers addressed by ip carry
// (net_http_doh_tls_name.go). Root cause, 2026-12-02: every DoH dial of a
// resolver addressed by ip sent no tls server name and verified the
// certificate against the address, so a provider whose egress resets or
// garbles a handshake without a name failed every DoH lookup through it, and
// the egress probe failed the provider at its DNS step. The tests run the real
// DoH client (DohQuery, NewDohCache) against a local tls server that records
// each ClientHello and mints its certificate per handshake, and they walk the
// lists connect ships instead of naming real addresses: the addresses and
// names in them are the subject, and only documentation addresses and
// .example names appear here.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A local DoH server whose certificate a test authority mints at each
// handshake: for the server name the ClientHello carries, or, once
// certifyAddrOnly is set, for that address alone whatever the ClientHello
// carries. A ClientHello without a name gets a certificate that names nothing.
// Before that, helloAction may end the handshake instead, as a censor or a
// name-filtering proxy would (testDohHelloAction). It records the name of
// every ClientHello, "" for none, and answers every A and AAAA query with
// documentation addresses. Safe for concurrent use.
type testDohNameServer struct {
	listener net.Listener
	rootCas  *x509.CertPool
	caCert   *x509.Certificate
	caKey    *ecdsa.PrivateKey

	stateLock       sync.Mutex
	helloNames      []string
	certifyAddr     netip.Addr
	dialedAddresses []string
	// what to do with a ClientHello by its server name, nil to serve every one
	helloAction func(helloName string) testDohHelloAction
}

// What the test server does with a ClientHello, before any ServerHello.
type testDohHelloAction int

const (
	// answer it: a ServerHello and a minted certificate
	testDohHelloServe testDohHelloAction = iota
	// reset the connection
	testDohHelloReset
	// close the connection, an end of stream
	testDohHelloEnd
	// answer plaintext that is no tls, as a block page, and close
	testDohHelloGarbage
	// answer with a certificate for another name than the one asked
	testDohHelloWrongName
)

func newTestDohNameServer(t *testing.T) *testDohNameServer {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "doh name test authority"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDer, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDer)
	if err != nil {
		t.Fatal(err)
	}
	rootCas := x509.NewCertPool()
	rootCas.AddCert(caCert)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &testDohNameServer{
		listener: listener,
		rootCas:  rootCas,
		caCert:   caCert,
		caKey:    caKey,
	}
	tlsListener := tls.NewListener(listener, &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			action := server.record(hello.ServerName)
			switch action {
			case testDohHelloReset:
				if tcpConn, ok := hello.Conn.(*net.TCPConn); ok {
					tcpConn.SetLinger(0)
				}
				hello.Conn.Close()
				return nil, errors.New("reset")
			case testDohHelloEnd:
				hello.Conn.Close()
				return nil, errors.New("end of stream")
			case testDohHelloGarbage:
				hello.Conn.Write([]byte("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n"))
				hello.Conn.Close()
				return nil, errors.New("garbage")
			}
			var certificate tls.Certificate
			var err error
			if action == testDohHelloWrongName {
				certificate, err = server.mintFor("other.example", netip.Addr{})
			} else {
				certificate, err = server.mint(hello.ServerName)
			}
			if err != nil {
				return nil, err
			}
			return &tls.Config{
				Certificates: []tls.Certificate{certificate},
				NextProtos:   []string{"h2", "http/1.1"},
			}, nil
		},
	})
	httpServer := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeDohWire(w, r, []netip.Addr{testDocAddr(4, 7), testDocAddr(6, 7)}, 60, false)
		}),
		// the refused certificates are the point of some tests
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go httpServer.Serve(tlsListener)
	t.Cleanup(func() {
		httpServer.Close()
	})
	return server
}

// Records a ClientHello's name, and returns what to do with it.
func (self *testDohNameServer) record(helloName string) testDohHelloAction {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.helloNames = append(self.helloNames, helloName)
	if self.helloAction == nil {
		return testDohHelloServe
	}
	return self.helloAction(helloName)
}

// From here on, act on each ClientHello as helloAction says.
func (self *testDohNameServer) actOnHellos(helloAction func(helloName string) testDohHelloAction) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.helloAction = helloAction
}

// Mints the certificate a ClientHello is answered with: for helloName, or
// for certifyAddr once that is set (see testDohNameServer).
func (self *testDohNameServer) mint(helloName string) (tls.Certificate, error) {
	certifyAddr := func() netip.Addr {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.certifyAddr
	}()
	if certifyAddr.IsValid() {
		return self.mintFor("", certifyAddr)
	}
	return self.mintFor(helloName, netip.Addr{})
}

// Mints a certificate of the test authority for name, or for addr when it is
// valid; for neither, one that names nothing.
func (self *testDohNameServer) mintFor(name string, addr netip.Addr) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	switch {
	case addr.IsValid():
		template.IPAddresses = []net.IP{net.IP(addr.AsSlice())}
	case name != "":
		template.DNSNames = []string{name}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, self.caCert, &key.PublicKey, self.caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// From here on, mint certificates for addr alone.
func (self *testDohNameServer) certifyAddrOnly(addr netip.Addr) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.certifyAddr = addr
}

// The names the ClientHellos so far carried, "" for none.
func (self *testDohNameServer) recordedHelloNames() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.helloNames)
}

// The addresses the client dialed, as it named them.
func (self *testDohNameServer) recordedDialedAddresses() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.dialedAddresses)
}

// DoH settings that query dohUrl alone over the remote path, trust the test
// authority, and route every dial to this server.
func (self *testDohNameServer) dohSettings(dohUrl string) *DohSettings {
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = 10 * time.Second
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh: true,
		TlsConfig:       &tls.Config{RootCAs: self.rootCas},
	}
	if testDohUrlAddr(dohUrl).Is6() {
		settings.DnsResolverSettings.RemoteDohUrlsIpv6 = []string{dohUrl}
	} else {
		settings.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{dohUrl}
	}
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.dialedAddresses = append(self.dialedAddresses, address)
			}()
			return (&net.Dialer{}).DialContext(ctx, "tcp", self.listener.Addr().String())
		},
	}
	return settings
}

// The address a DoH url is addressed by, or the zero address for a url
// addressed by name.
func testDohUrlAddr(dohUrl string) netip.Addr {
	u, err := url.Parse(dohUrl)
	if err != nil {
		return netip.Addr{}
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap()
}

// One query of dohUrl's family through settings: the addresses it answered.
func testDohNameQuery(ctx context.Context, dohUrl string, settings *DohSettings) map[netip.Addr]int {
	if testDohUrlAddr(dohUrl).Is6() {
		return DohQuery(ctx, 6, "AAAA", settings, "probe.example")
	}
	return DohQuery(ctx, 4, "A", settings, "probe.example")
}

// The ip addressed DoH urls of every list connect ships, without repeats: the
// defaults, the tunnel resolver of the mux, the host-side fallback, the
// control-name and internal resolvers, the ingress lists of every country
// with presets and of an undisclosed one, and every regional bootstrap
// preset.
func testShippedIpAddressedDohUrls(t *testing.T) []string {
	t.Helper()
	lists := [][]string{}
	addResolver := func(resolver *DnsResolverSettings) {
		if resolver == nil {
			t.Fatal("a shipped resolver is missing")
		}
		lists = append(lists,
			resolver.RemoteDohUrlsIpv4, resolver.RemoteDohUrlsIpv6,
			resolver.LocalDohUrlsIpv4, resolver.LocalDohUrlsIpv6,
		)
	}
	addResolver(DefaultDnsResolverSettings())
	addResolver(DefaultDohSettings().DnsResolverSettings)
	muxSettings := DefaultUpgradeMuxSettings()
	if muxSettings == nil || muxSettings.Dns == nil {
		t.Fatal("default mux dns settings missing")
	}
	addResolver(muxSettings.Dns.Resolver)
	addResolver(DefaultDnsUpgradeFallbackSettings())
	addResolver(builtInDohServerSettings(nil).DnsResolverSettings)
	addResolver(internalDohSettings(nil, []string{"api.example.test"}).DnsResolverSettings)
	for _, countryCode := range append([]string{""}, IngressCountryCodes()...) {
		lists = append(lists, remoteDohUrls(IngressDohSettings(countryCode, nil, nil), 0))
		dohUrlsIpv4, dohUrlsIpv6 := RegionalControlDohUrls(countryCode)
		lists = append(lists, dohUrlsIpv4, dohUrlsIpv6)
	}
	for _, server := range regionalControlDohServers {
		lists = append(lists, []string{server.DohUrlIpv4, server.DohUrlIpv6})
	}
	dohUrls := []string{}
	for _, list := range lists {
		for _, dohUrl := range list {
			if testDohUrlAddr(dohUrl).IsValid() && !slices.Contains(dohUrls, dohUrl) {
				dohUrls = append(dohUrls, dohUrl)
			}
		}
	}
	if len(dohUrls) == 0 {
		t.Fatal("no shipped list addresses a DoH server by ip")
	}
	return dohUrls
}

// Whether name is a host name a ClientHello can carry: not empty, not an
// address, and dot-separated labels of letters, digits and hyphens.
func testIsTlsHostName(name string) bool {
	if name == "" || strings.HasSuffix(name, ".") {
		return false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return false
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if label == "" || 63 < len(label) || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, r := range label {
			if !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// Root cause: the dial of a shipped DoH server addressed by ip carried no tls
// server name. Every one of them must send a host name, be answered under a
// certificate for that name, and send the same name as the same operator's
// endpoint of the other family (knownDohUrlPairs).
func TestDohDialSendsEveryShippedResolverAddressAName(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	urlHelloNames := map[string]string{}
	for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
		server := newTestDohNameServer(t)
		addrs := testDohNameQuery(ctx, dohUrl, server.dohSettings(dohUrl))
		helloNames := server.recordedHelloNames()
		if len(helloNames) == 0 {
			t.Errorf("%s: no tls handshake reached the server (dialed %v)", dohUrl, server.recordedDialedAddresses())
			continue
		}
		for _, helloName := range helloNames {
			if !testIsTlsHostName(helloName) {
				t.Errorf("%s: handshake server name %q, want the operator's host name", dohUrl, helloName)
			}
		}
		if len(addrs) == 0 {
			t.Errorf("%s: no answer under a certificate for the name the handshake carried (%q)", dohUrl, helloNames)
		}
		urlHelloNames[dohUrl] = helloNames[0]
	}
	for _, pair := range knownDohUrlPairs {
		ipv4Name, ipv4Ok := urlHelloNames[pair[0]]
		ipv6Name, ipv6Ok := urlHelloNames[pair[1]]
		if ipv4Ok && ipv6Ok && ipv4Name != ipv6Name {
			t.Errorf("one operator's endpoints %s and %s sent %q and %q, want one name", pair[0], pair[1], ipv4Name, ipv6Name)
		}
	}
}

// Root cause: a shipped DoH server addressed by ip had its certificate
// verified against the address. A certificate that names only the address
// must be refused, and the handshake must still have carried the name.
func TestDohDialVerifiesEveryShippedResolverAgainstItsNameNotItsAddress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, dohUrl := range testShippedIpAddressedDohUrls(t) {
		server := newTestDohNameServer(t)
		server.certifyAddrOnly(testDohUrlAddr(dohUrl))
		if addrs := testDohNameQuery(ctx, dohUrl, server.dohSettings(dohUrl)); len(addrs) != 0 {
			t.Errorf("%s: answered %v under a certificate naming only its address, want it refused", dohUrl, addrs)
		}
		helloNames := server.recordedHelloNames()
		if len(helloNames) == 0 || !testIsTlsHostName(helloNames[0]) {
			t.Errorf("%s: handshake server names %q, want the operator's host name", dohUrl, helloNames)
		}
	}
}

// A url addressed by an ip no operator in the table serves, as a user may
// type into their own list, has no name to send: it is dialed by address,
// without a server name, and verified against the address.
func TestDohDialOfAnUnknownAddressVerifiesTheAddress(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, addr := range []netip.Addr{testDocAddr(4, 10), testDocAddr(6, 10)} {
		dohUrl := "https://" + net.JoinHostPort(addr.String(), "443") + "/dns-query"
		server := newTestDohNameServer(t)
		server.certifyAddrOnly(addr)
		if addrs := testDohNameQuery(ctx, dohUrl, server.dohSettings(dohUrl)); len(addrs) == 0 {
			t.Errorf("%s: no answer under a certificate for its address", dohUrl)
		}
		if helloNames := server.recordedHelloNames(); !slices.Equal(helloNames, []string{""}) {
			t.Errorf("%s: handshake server names %q, want one handshake without a name", dohUrl, helloNames)
		}
	}
}

// A tls config of the caller's that names a server keeps that name on every
// dial, as net/http's own dial keeps it.
func TestDohDialKeepsTheServerNameOfTheCallersTlsConfig(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dohUrl := testShippedIpAddressedDohUrls(t)[0]
	server := newTestDohNameServer(t)
	settings := server.dohSettings(dohUrl)
	settings.DnsResolverSettings.TlsConfig.ServerName = "resolver.example"
	if addrs := testDohNameQuery(ctx, dohUrl, settings); len(addrs) == 0 {
		t.Errorf("%s: no answer under the caller's server name", dohUrl)
	}
	if helloNames := server.recordedHelloNames(); !slices.Equal(helloNames, []string{"resolver.example"}) {
		t.Errorf("%s: handshake server names %q, want the caller's", dohUrl, helloNames)
	}
}

// Nothing dials a shipped resolver by ip without a name: every ip addressed
// DoH url of every list connect ships, and every endpoint a user may name
// (knownDohUrlPairs), has its operator's name in the table, a host name, and
// one operator's endpoints of both families share it.
func TestDohOperatorTlsNamesCoverEveryShippedAndKnownAddress(t *testing.T) {
	dohUrls := testShippedIpAddressedDohUrls(t)
	for _, pair := range knownDohUrlPairs {
		dohUrls = append(dohUrls, pair[0], pair[1])
	}
	for _, dohUrl := range dohUrls {
		u, err := url.Parse(dohUrl)
		if err != nil {
			t.Fatalf("%s: %v", dohUrl, err)
		}
		tlsServerName, ok := DohTlsServerName(u.Hostname())
		if !ok || !testIsTlsHostName(tlsServerName) {
			t.Errorf("%s: dial name %q (operator known %t), want its operator's host name", dohUrl, tlsServerName, ok)
		}
	}
	for _, pair := range knownDohUrlPairs {
		ipv4Name, _ := DohTlsServerName(testDohUrlAddr(pair[0]).String())
		ipv6Name, _ := DohTlsServerName(testDohUrlAddr(pair[1]).String())
		if ipv4Name != ipv6Name {
			t.Errorf("one operator's endpoints %s and %s are named %q and %q", pair[0], pair[1], ipv4Name, ipv6Name)
		}
	}
}

// The table is well formed: each operator's name is a host name, and each
// address parses, has no zone and is listed once.
func TestDohOperatorTlsNamesAreWellFormed(t *testing.T) {
	seenAddrs := map[netip.Addr]string{}
	for _, operator := range dohOperatorTlsNames {
		if !testIsTlsHostName(operator.tlsServerName) {
			t.Errorf("operator name %q is not a host name", operator.tlsServerName)
		}
		if len(operator.addrs) == 0 {
			t.Errorf("operator %q serves no address", operator.tlsServerName)
		}
		for _, value := range operator.addrs {
			addr, err := netip.ParseAddr(value)
			if err != nil || addr.Zone() != "" || addr != addr.Unmap() {
				t.Errorf("operator %q address %q does not parse as a plain address", operator.tlsServerName, value)
				continue
			}
			if seen, ok := seenAddrs[addr]; ok {
				t.Errorf("address %s is listed for %q and %q", addr, seen, operator.tlsServerName)
			}
			seenAddrs[addr] = operator.tlsServerName
		}
	}
	// a host name is its own dial name, and an address outside the table
	// is dialed as an address, a bracketed v6 one included
	for _, host := range []string{"resolver.example", testDocAddr(4, 11).String(), testDocAddr(6, 11).String(), "[" + testDocAddr(6, 11).String() + "]"} {
		tlsServerName, ok := DohTlsServerName(host)
		wantName := strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
		_, err := netip.ParseAddr(wantName)
		wantOk := err != nil
		if tlsServerName != wantName || ok != wantOk {
			t.Errorf("DohTlsServerName(%q) = %q %t, want %q %t", host, tlsServerName, ok, wantName, wantOk)
		}
	}
}

// The handshake bound the dial now applies itself (the transport's
// TLSHandshakeTimeout does not apply to a DialTLSContext): a handshake the
// server never answers ends at TlsTimeout, well inside the request's own
// deadline, as a timeout, which demotes the server as a stalled path.
func TestDohDialTlsHandshakeEndsAtTlsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const tlsTimeout = 7 * time.Second
		dohUrl := "https://" + testDocAddr(4, 12).String() + "/dns-query"
		settings := DefaultDohSettings()
		settings.Log = NewNoopLogger()
		settings.RequestTimeout = time.Hour
		settings.TlsTimeout = tlsTimeout
		settings.DnsResolverSettings = &DnsResolverSettings{
			EnableRemoteDoh:   true,
			RemoteDohUrlsIpv4: []string{dohUrl},
		}
		peers := make(chan net.Conn, 4)
		settings.DialContextSettings = &DialContextSettings{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				client, peer := net.Pipe()
				// reads the ClientHello and never answers it
				go io.Copy(io.Discard, peer)
				peers <- peer
				return client, nil
			},
		}
		cache := NewDohCache(settings)
		defer cache.Close()
		defer func() {
			close(peers)
			for peer := range peers {
				peer.Close()
			}
			synctest.Wait()
		}()

		startTime := time.Now()
		result := cache.remoteClient.queryResult(context.Background(), []string{dohUrl}, "A", settings, "stalled.example")
		if elapsed := time.Since(startTime); elapsed != tlsTimeout {
			t.Errorf("a stalled handshake ended after %v, want at TlsTimeout %v", elapsed, tlsTimeout)
		}
		if 0 < len(result.AddrTtls) || result.Miss {
			t.Errorf("a stalled handshake answered %+v", result)
		}
		if !cache.remoteClient.stats.stalled(dohUrl, time.Now()) {
			t.Errorf("a handshake that ended at TlsTimeout did not demote %s as stalled", dohUrl)
		}
	})
}
