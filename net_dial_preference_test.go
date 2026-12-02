package connect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
)

const testPreferenceHost = "api.space.example"

var (
	testPreferredAddr      = netip.MustParseAddr("192.0.2.40")
	testPreferredAddrOther = netip.MustParseAddr("198.51.100.40")
	testPreferredAddrIpv6  = netip.MustParseAddr("2001:db8::40")
)

// How one preferred dial ended.
type testDialPreferenceEnd struct {
	host string
	addr netip.Addr
	err  error
}

// A preference of fixed addresses that records the hosts it was asked for and
// how each preferred dial ended.
type testDialPreference struct {
	stateLock  sync.Mutex
	addrs      []netip.Addr
	askedHosts []string
	ends       []testDialPreferenceEnd
}

func (self *testDialPreference) PreferredDialAddrs(host string) []netip.Addr {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.askedHosts = append(self.askedHosts, host)
	return slices.Clone(self.addrs)
}

func (self *testDialPreference) PreferredDialEnded(host string, addr netip.Addr, err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.ends = append(self.ends, testDialPreferenceEnd{host: host, addr: addr, err: err})
}

func (self *testDialPreference) asked() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.askedHosts)
}

func (self *testDialPreference) ended() []testDialPreferenceEnd {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.ends)
}

func testPreferenceAddress(addr netip.Addr) string {
	return net.JoinHostPort(addr.String(), "443")
}

func testPreferenceHostAddress() string {
	return net.JoinHostPort(testPreferenceHost, "443")
}

// Settings whose stream dials go through `seam`, with the preference.
func testPreferenceSettings(preference DialPreference, seam *testFallbackDialSeam) *ConnectSettings {
	settings := DefaultConnectSettings()
	settings.DialPreference = preference
	settings.DialContextSettings = &DialContextSettings{DialContext: seam.dial}
	return settings
}

// Accepts connections and closes them: enough for a dial to connect.
func newTestPreferenceListener(t *testing.T) string {
	t.Helper()
	return newTestSilentServer(t)
}

// A preferred address that connects is the only one dialed, on the dial's own
// port, and is reported once with no error.
func TestDialPreferenceDialsThePreferredAddress(t *testing.T) {
	seam := newTestFallbackDialSeam()
	seam.servers[testPreferenceAddress(testPreferredAddr)] = newTestPreferenceListener(t)
	seam.servers[testPreferenceHostAddress()] = newTestPreferenceListener(t)
	preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
	conn, err := testPreferenceSettings(preference, seam).DialContext(context.Background(), "tcp", testPreferenceHostAddress())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if got := seam.dialed(); !slices.Equal(got, []string{testPreferenceAddress(testPreferredAddr)}) {
		t.Fatalf("dials = %v, want the preferred address only", got)
	}
	if got := preference.asked(); !slices.Equal(got, []string{testPreferenceHost}) {
		t.Fatalf("asked for %v, want the host once", got)
	}
	if got := preference.ended(); len(got) != 1 || got[0] != (testDialPreferenceEnd{host: testPreferenceHost, addr: testPreferredAddr}) {
		t.Fatalf("preferred dials ended %+v, want one connected", got)
	}
}

// A preferred address that refuses, or that does not answer within the
// preference's bound, is reported and the same dial resolves the name.
func TestDialPreferenceResolvesTheNameWhenTheAddressFails(t *testing.T) {
	for _, c := range []struct {
		name  string
		apply func(seam *testFallbackDialSeam)
		want  error
	}{
		{
			name: "refused",
			apply: func(seam *testFallbackDialSeam) {
				seam.errs[testPreferenceAddress(testPreferredAddr)] = syscall.ECONNREFUSED
			},
			want: syscall.ECONNREFUSED,
		},
		{
			name: "no local port left",
			apply: func(seam *testFallbackDialSeam) {
				seam.errs[testPreferenceAddress(testPreferredAddr)] = syscall.EADDRNOTAVAIL
			},
			want: syscall.EADDRNOTAVAIL,
		},
		{
			name: "unanswered",
			apply: func(seam *testFallbackDialSeam) {
				seam.hangs[testPreferenceAddress(testPreferredAddr)] = true
			},
			want: context.DeadlineExceeded,
		},
	} {
		seam := newTestFallbackDialSeam()
		c.apply(seam)
		seam.servers[testPreferenceHostAddress()] = newTestPreferenceListener(t)
		preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
		settings := testPreferenceSettings(preference, seam)
		settings.DialPreferenceTimeout = 50 * time.Millisecond
		conn, err := settings.DialContext(context.Background(), "tcp", testPreferenceHostAddress())
		if err != nil {
			t.Errorf("%s: the dial failed with its preference: %v", c.name, err)
			continue
		}
		conn.Close()
		if got, want := seam.dialed(), []string{testPreferenceAddress(testPreferredAddr), testPreferenceHostAddress()}; !slices.Equal(got, want) {
			t.Errorf("%s: dials = %v, want %v", c.name, got, want)
		}
		if got := preference.ended(); len(got) != 1 || got[0].addr != testPreferredAddr || !errors.Is(got[0].err, c.want) {
			t.Errorf("%s: preferred dials ended %+v, want one with %v", c.name, got, c.want)
		}
	}
}

// The preferred addresses are tried in order, within the dial network's
// family, and unusable ones are skipped.
func TestDialPreferenceTriesAddressesInOrder(t *testing.T) {
	seam := newTestFallbackDialSeam()
	seam.errs[testPreferenceAddress(testPreferredAddr)] = syscall.ECONNREFUSED
	seam.servers[testPreferenceAddress(testPreferredAddrOther)] = newTestPreferenceListener(t)
	preference := &testDialPreference{addrs: []netip.Addr{
		testPreferredAddrIpv6,
		netip.IPv4Unspecified(),
		testPreferredAddr,
		testPreferredAddrOther,
	}}
	conn, err := testPreferenceSettings(preference, seam).DialContext(context.Background(), "tcp4", testPreferenceHostAddress())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if got, want := seam.dialed(), []string{testPreferenceAddress(testPreferredAddr), testPreferenceAddress(testPreferredAddrOther)}; !slices.Equal(got, want) {
		t.Fatalf("dials = %v, want %v", got, want)
	}
}

// A dial with nothing to resolve or nothing to learn from is not preferred: an
// ip literal, a datagram dial, a dial through a proxy, a dial a move or a
// placement already redirected, and any dial without a preference.
func TestDialPreferenceAppliesOnlyToNamesOfStreams(t *testing.T) {
	listener := newTestPreferenceListener(t)
	for _, c := range []struct {
		name    string
		ctx     context.Context
		network string
		address string
		apply   func(settings *ConnectSettings)
		// the address the dial goes to
		want string
	}{
		{name: "ip literal", network: "tcp", address: testPreferenceAddress(testPreferredAddrOther), want: testPreferenceAddress(testPreferredAddrOther)},
		{name: "datagram", network: "udp", address: testPreferenceHostAddress(), want: testPreferenceHostAddress()},
		{
			name:    "through a proxy",
			network: "tcp",
			address: testPreferenceHostAddress(),
			apply: func(settings *ConnectSettings) {
				settings.ProxySettings = &ProxySettings{Network: "tcp", Address: "proxy.example:1080"}
			},
			want: testPreferenceHostAddress(),
		},
		{
			name: "redirected",
			ctx: withMoveDialOverride(context.Background(), &moveDialOverride{
				host:      testPreferenceHost,
				targetIps: []netip.Addr{testPreferredAddrOther},
			}),
			network: "tcp",
			address: testPreferenceHostAddress(),
			want:    testPreferenceAddress(testPreferredAddrOther),
		},
		{
			name:    "no preference",
			network: "tcp",
			address: testPreferenceHostAddress(),
			apply: func(settings *ConnectSettings) {
				settings.DialPreference = nil
			},
			want: testPreferenceHostAddress(),
		},
	} {
		seam := newTestFallbackDialSeam()
		seam.servers[c.want] = listener
		preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
		settings := testPreferenceSettings(preference, seam)
		if c.apply != nil {
			c.apply(settings)
		}
		ctx := c.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		conn, err := settings.DialContext(ctx, c.network, c.address)
		if c.network == "udp" && err != nil {
			// a datagram dial of a name is the resolver's, which this seam is not
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		conn.Close()
		if got := seam.dialed(); !slices.Equal(got, []string{c.want}) {
			t.Errorf("%s: dials = %v, want %s only", c.name, got, c.want)
		}
		if got := preference.asked(); 0 < len(got) {
			t.Errorf("%s: the preference was asked for %v", c.name, got)
		}
	}
}

// A dial its caller ends during the preferred connect reports nothing and
// dials nothing more.
func TestDialPreferenceDoesNotBlameACanceledDial(t *testing.T) {
	seam := newTestFallbackDialSeam()
	seam.hangs[testPreferenceAddress(testPreferredAddr)] = true
	preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
	settings := testPreferenceSettings(preference, seam)
	settings.DialPreferenceTimeout = 0
	ctx, cancel := context.WithCancel(context.Background())
	dialDone := make(chan error, 1)
	go func() {
		conn, err := settings.DialContext(ctx, "tcp", testPreferenceHostAddress())
		if conn != nil {
			conn.Close()
		}
		dialDone <- err
	}()
	if !waitForCondition(10*time.Second, func() bool { return len(seam.dialed()) == 1 }) {
		t.Fatal("the preferred address was not dialed")
	}
	cancel()
	if err := receiveTestMoveValue(t, dialDone, "the canceled dial did not end"); err == nil {
		t.Fatal("a canceled dial connected")
	}
	if got := preference.ended(); 0 < len(got) {
		t.Fatalf("a canceled dial was reported: %+v", got)
	}
}

// Through a client strategy: the request reaches the preferred address with the
// certificate verified for the name and the name as the HTTP host, the
// preference is asked once per connection even where the name is the space's
// own domain, and a preferred address that presents another certificate carries
// nothing.
func TestDialPreferenceKeepsTheNameThroughAStrategy(t *testing.T) {
	newServer := func(certificateHost string) (string, *x509.CertPool, chan string) {
		certPem, keyPem, err := selfSign([]string{certificateHost}, "preference-test", time.Hour, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		certificate, err := tls.X509KeyPair(certPem, keyPem)
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(certPem) {
			t.Fatal("could not add the test certificate root")
		}
		hosts := make(chan string, 16)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			hosts <- request.Host
			w.Write([]byte("{}"))
		}))
		server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
		server.StartTLS()
		t.Cleanup(server.Close)
		return server.Listener.Addr().String(), roots, hosts
	}
	get := func(serverAddress string, roots *x509.CertPool, preference *testDialPreference) ([]byte, error) {
		seam := newTestFallbackDialSeam()
		seam.servers[testPreferenceAddress(testPreferredAddr)] = serverAddress
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		settings := testMoveStrategySettings(roots, seam.dial)
		settings.InternalDohDomains = []string{"space.example"}
		settings.DialPreference = preference
		strategy := NewClientStrategy(ctx, settings)
		defer strategy.Close()
		return HttpGetWithStrategyRaw(ctx, strategy, "https://"+testPreferenceHost+"/hello", "")
	}

	address, roots, hosts := newServer(testPreferenceHost)
	preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
	if _, err := get(address, roots, preference); err != nil {
		t.Fatalf("the request did not reach the preferred address: %v", err)
	}
	if host := receiveTestMoveValue(t, hosts, "no request"); host != testPreferenceHost {
		t.Fatalf("HTTP host = %q, want %q", host, testPreferenceHost)
	}
	if got := preference.asked(); !slices.Equal(got, []string{testPreferenceHost}) {
		t.Fatalf("asked for %v, want the host once", got)
	}

	otherAddress, otherRoots, otherHosts := newServer("other.space.example")
	if _, err := get(otherAddress, otherRoots, &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}); err == nil {
		t.Fatal("a request completed on another name's certificate")
	}
	if 0 < len(otherHosts) {
		t.Fatal("a preferred address without the name's certificate carried a request")
	}
}

// A name the strategy's own resolver leaves to the settings beneath it is asked
// for once, above the resolver: a preferred address that fails is dialed once,
// and then the name.
func TestDialPreferenceIsAskedOnceAboveTheResolver(t *testing.T) {
	seam := newTestFallbackDialSeam()
	seam.errs[testPreferenceAddress(testPreferredAddr)] = syscall.ECONNREFUSED
	seam.servers[testPreferenceHostAddress()] = newTestPreferenceListener(t)
	preference := &testDialPreference{addrs: []netip.Addr{testPreferredAddr}}
	settings := DefaultClientStrategySettings()
	settings.ConnectSettings = *testPreferenceSettings(preference, seam)
	settings.InternalDohDomains = []string{"other.example"}
	resolving, resolver := clientStrategySettingsWithInternalDoh(settings)
	if resolver == nil {
		t.Fatal("the settings installed no resolver")
	}
	defer resolver.Close()
	conn, err := resolving.ConnectSettings.DialContext(context.Background(), "tcp", testPreferenceHostAddress())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if got := preference.asked(); !slices.Equal(got, []string{testPreferenceHost}) {
		t.Fatalf("asked for %v, want the host once", got)
	}
	if got, want := seam.dialed(), []string{testPreferenceAddress(testPreferredAddr), testPreferenceHostAddress()}; !slices.Equal(got, want) {
		t.Fatalf("dials = %v, want the preferred address and then the name, once each", got)
	}
}
