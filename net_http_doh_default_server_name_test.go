package connect

// Alert 231: the egress probe's DoH step and app tunnels that use connect's
// default resolvers dialed them by ip with no tls server name, and fleets of
// providers behind proxies that route or filter by server name reset every
// such handshake. These pin the owner's rule (2026-12-17) at the dial itself:
// each default resolver is dialed under its operator's name and verified
// against that name, and a user's own DoH url keeps the name it was given.

import (
	"context"
	"crypto/tls"
	"net"
	"net/url"
	"slices"
	"testing"
	"time"
)

// DoH settings that query dohUrl alone over the remote path, as the family
// dohIpVersion, trust the test authority, and route every dial to server.
func testDohNameSettingsFor(server *testDohNameServer, dohUrl string, dohIpVersion int) *DohSettings {
	settings := DefaultDohSettings()
	settings.Log = NewNoopLogger()
	settings.RequestTimeout = 10 * time.Second
	settings.DnsResolverSettings = &DnsResolverSettings{
		EnableRemoteDoh: true,
		TlsConfig:       &tls.Config{RootCAs: server.rootCas},
	}
	if dohIpVersion == 6 {
		settings.DnsResolverSettings.RemoteDohUrlsIpv6 = []string{dohUrl}
	} else {
		settings.DnsResolverSettings.RemoteDohUrlsIpv4 = []string{dohUrl}
	}
	settings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", server.listener.Addr().String())
		},
	}
	return settings
}

// Every default DoH url, remote and local, both families, is dialed under its
// operator's name (dohOperatorTlsNames), answered under a certificate for that
// name, and the defaults name exactly Cloudflare, Quad9's unfiltered service
// and DNS.SB.
func TestDohDialSendsEachDefaultResolverItsOperatorsName(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	resolver := DefaultDnsResolverSettings()
	defaultNames := map[string]bool{}
	for _, dohUrl := range slices.Concat(
		resolver.RemoteDohUrlsIpv4, resolver.RemoteDohUrlsIpv6,
		resolver.LocalDohUrlsIpv4, resolver.LocalDohUrlsIpv6,
	) {
		wantName, ok := DohTlsServerName(testDohUrlAddr(dohUrl).String())
		if !ok || !testIsTlsHostName(wantName) {
			t.Errorf("%s: no operator name (%q)", dohUrl, wantName)
			continue
		}
		defaultNames[wantName] = true
		server := newTestDohNameServer(t)
		dohIpVersion := 4
		if testDohUrlAddr(dohUrl).Is6() {
			dohIpVersion = 6
		}
		if addrs := testDohNameQuery(ctx, dohUrl, testDohNameSettingsFor(server, dohUrl, dohIpVersion)); len(addrs) == 0 {
			t.Errorf("%s: no answer under a certificate for %s", dohUrl, wantName)
		}
		if helloNames := server.recordedHelloNames(); !slices.Equal(helloNames, []string{wantName}) {
			t.Errorf("%s: handshake server names %q, want one handshake under %q", dohUrl, helloNames, wantName)
		}
	}
	wantNames := map[string]bool{"cloudflare-dns.com": true, "dns10.quad9.net": true, "doh.dns.sb": true}
	for name := range wantNames {
		if !defaultNames[name] {
			t.Errorf("no default resolver is dialed under %s", name)
		}
	}
	for name := range defaultNames {
		if !wantNames[name] {
			t.Errorf("a default resolver is dialed under %s, which is none of the default operators", name)
		}
	}
}

// A default resolver answered under a certificate for another name is
// refused, and the dial does not retry it without the name: the server
// engaged under the name, so the failure is the server's.
func TestDohDialRefusesADefaultResolversCertificateForAnotherName(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	resolver := DefaultDnsResolverSettings()
	for _, dohUrl := range slices.Concat(resolver.RemoteDohUrlsIpv4, resolver.RemoteDohUrlsIpv6) {
		wantName, _ := DohTlsServerName(testDohUrlAddr(dohUrl).String())
		server := newTestDohNameServer(t)
		server.actOnHellos(func(helloName string) testDohHelloAction {
			return testDohHelloWrongName
		})
		dohIpVersion := 4
		if testDohUrlAddr(dohUrl).Is6() {
			dohIpVersion = 6
		}
		if addrs := testDohNameQuery(ctx, dohUrl, testDohNameSettingsFor(server, dohUrl, dohIpVersion)); len(addrs) != 0 {
			t.Errorf("%s: answered %v under a certificate for another name, want it refused", dohUrl, addrs)
		}
		for _, helloName := range server.recordedHelloNames() {
			if helloName != wantName {
				t.Errorf("%s: a handshake carried %q, want only %q", dohUrl, helloName, wantName)
			}
		}
	}
}

// A user's own DoH url by host name is dialed under that name and verified
// against it: the operator table names only addresses, and a certificate for
// another name is refused.
func TestDohDialOfAUserNamedUrlKeepsItsOwnName(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dohUrl := "https://resolver.example/dns-query"
	u, err := url.Parse(dohUrl)
	if err != nil {
		t.Fatal(err)
	}

	server := newTestDohNameServer(t)
	if addrs := DohQuery(ctx, 4, "A", testDohNameSettingsFor(server, dohUrl, 4), "probe.example"); len(addrs) == 0 {
		t.Errorf("%s: no answer under a certificate for its own name", dohUrl)
	}
	if helloNames := server.recordedHelloNames(); !slices.Equal(helloNames, []string{u.Hostname()}) {
		t.Errorf("%s: handshake server names %q, want one handshake under %q", dohUrl, helloNames, u.Hostname())
	}

	wrongServer := newTestDohNameServer(t)
	wrongServer.actOnHellos(func(helloName string) testDohHelloAction {
		return testDohHelloWrongName
	})
	if addrs := DohQuery(ctx, 4, "A", testDohNameSettingsFor(wrongServer, dohUrl, 4), "probe.example"); len(addrs) != 0 {
		t.Errorf("%s: answered %v under a certificate for another name, want it refused", dohUrl, addrs)
	}
}
