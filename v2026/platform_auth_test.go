package connect

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The platform's names in these tests: visibly synthetic.
const (
	platformAuthTestApiHost     = "api.platform.example"
	platformAuthTestConnectHost = "connect.platform.example"
)

// A test ML-DSA-87 key from a fixed seed: seedByte, seedByte+1, ...
func platformAuthTestKey(t *testing.T, seedByte byte) *mldsa.PrivateKey {
	t.Helper()
	seed := make([]byte, mldsa.PrivateKeySize)
	for i := range seed {
		seed[i] = seedByte + byte(i)
	}
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// A front of the tests: a server key certified by a root, and what it does
// wrong, if anything.
type platformAuthTestFront struct {
	serverKey   *mldsa.PrivateKey
	certificate []byte
	// when set, signs this exporter in place of the connection's: a relay
	// that passes on another connection's proof
	otherExporter []byte
}

// A front whose server key the root certified for notBefore..notAfter.
func newPlatformAuthTestFront(t *testing.T, root *mldsa.PrivateKey, notBefore time.Time, notAfter time.Time) *platformAuthTestFront {
	t.Helper()
	serverKey := platformAuthTestKey(t, 0x41)
	certificate, err := protocol.SignPlatformCertificate(root, &protocol.PlatformCertificate{
		Serial:    [protocol.PlatformCertificateSerialSize]byte{0x01},
		Purpose:   protocol.PlatformKeyPurposeServer,
		NotBefore: notBefore,
		NotAfter:  notAfter,
		Names:     []string{protocol.PlatformServiceApi, protocol.PlatformServiceConnect},
		KeyKind:   protocol.PlatformKeyKindMlDsa87,
		PublicKey: serverKey.PublicKey().Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &platformAuthTestFront{
		serverKey:   serverKey,
		certificate: certificate,
	}
}

// The proof of a connection whose tls state is state, for service, wire form.
func (self *platformAuthTestFront) encodedProof(t *testing.T, service string, exporter []byte) []byte {
	t.Helper()
	if self.otherExporter != nil {
		exporter = self.otherExporter
	}
	hash := protocol.PlatformCertificateHash(self.certificate)
	signature, err := protocol.SignPlatformAuthProof(self.serverKey, hash, service, exporter)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := (&protocol.PlatformAuthProof{
		CertificateHash: hash,
		Certificate:     self.certificate,
		Signature:       signature,
	}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// The proof header of a server-side tls state.
func (self *platformAuthTestFront) proofHeader(t *testing.T, service string, state *tls.ConnectionState) string {
	t.Helper()
	exporter, err := state.ExportKeyingMaterial(protocol.PlatformAuthExporterLabel, nil, protocol.PlatformAuthExporterSize)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawStdEncoding.EncodeToString(self.encodedProof(t, service, exporter))
}

// The clock of these tests.
var platformAuthTestNow = time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

// A PQ-on policy pinning root, for the test names, at the test clock, with
// every outcome sent to outcomes when it is set.
func newPlatformAuthTestPolicy(t *testing.T, root *mldsa.PrivateKey, settings *PlatformAuthSettings) *PlatformAuthPolicy {
	t.Helper()
	roots, err := protocol.NewPlatformRoots(protocol.PlatformRootKey{
		Kind:      protocol.PlatformKeyKindMlDsa87,
		PublicKey: root.PublicKey().Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if settings == nil {
		settings = DefaultPlatformAuthSettings()
	}
	policy := NewPlatformAuthPolicy(roots, []string{platformAuthTestApiHost}, []string{platformAuthTestConnectHost}, "2026.12.9-1120000000", settings)
	policy.setNowForTest(func() time.Time { return platformAuthTestNow })
	policy.SetPostQuantum(true)
	return policy
}

// A self-signed tls certificate for the test names. Test only.
func platformAuthTestTlsCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: platformAuthTestApiHost},
		DNSNames:              []string{platformAuthTestApiHost, platformAuthTestConnectHost},
		NotBefore:             time.Now().Add(-1 * time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey, Leaf: leaf}, pool
}

// The outcomes counted so far, by name.
func platformAuthTestOutcomes(policy *PlatformAuthPolicy) map[string]uint64 {
	return policy.Stats().Outcomes
}

// An api server over h1 or h2 that proves on the first answer of each
// connection that asks, as the front does, and an http client of it dialing
// the test name.
func newPlatformAuthTestApiServer(t *testing.T, front *platformAuthTestFront, http2 bool) (*httptest.Server, *http.Client) {
	t.Helper()
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)
	type connKey struct{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proved := r.Context().Value(connKey{}).(*atomic.Bool)
		if asks, _ := ParsePlatformAuthRequestHeader(r.Header.Get(PlatformAuthRequestHeader)); asks && proved.CompareAndSwap(false, true) {
			w.Header().Set(PlatformAuthProofHeader, front.proofHeader(t, protocol.PlatformServiceApi, r.TLS))
		}
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "{}")
	}))
	server.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, connKey{}, &atomic.Bool{})
	}
	server.EnableHTTP2 = http2
	server.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCertificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	address := server.Listener.Addr().String()
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: platformAuthTestApiHost, MinVersion: tls.VersionTLS13},
		DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
		ForceAttemptHTTP2: http2,
	}
	t.Cleanup(transport.CloseIdleConnections)
	return server, &http.Client{Transport: transport}
}

// One api request through the policy's arm and observe, as the strategy's
// attempts make them.
func platformAuthTestApiRequest(t *testing.T, policy *PlatformAuthPolicy, client *http.Client) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, "https://"+platformAuthTestApiHost+"/hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	armed, attempt := policy.armHttpRequest(request, nil)
	if attempt == nil {
		t.Fatal("a PQ-on client's api request was not armed")
	}
	if request.Header.Get(PlatformAuthRequestHeader) != "" {
		t.Fatal("arming wrote the caller's request header")
	}
	response, err := client.Do(armed)
	attempt.observe(response, err)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
}

// A valid chain and a proof over the client's own connection pass, on h1 and
// h2, and each connection is checked once however many answers it carries.
// Later checks name the held certificate and the front leaves it out.
func TestPlatformAuthValidChainAndProofPassOverHttp(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	for _, http2 := range []bool{false, true} {
		front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
		policy := newPlatformAuthTestPolicy(t, root, nil)
		_, client := newPlatformAuthTestApiServer(t, front, http2)
		for range 3 {
			platformAuthTestApiRequest(t, policy, client)
		}
		outcomes := platformAuthTestOutcomes(policy)
		if outcomes[PlatformAuthOutcomeVerified] != 1 || len(outcomes) != 1 {
			t.Fatalf("http2 %t: outcomes = %v, want one verified connection", http2, outcomes)
		}
		if value := policy.requestHeaderValue(); !strings.HasPrefix(value, PlatformAuthRequestVersion+"; have=") {
			t.Fatalf("http2 %t: request header after a verified certificate = %q", http2, value)
		}
	}
}

// An expired server certificate fails, a certificate of a root the client
// does not pin fails, and a proof over another connection's exporter fails;
// each is counted by its reason.
func TestPlatformAuthFailuresAreCountedByReason(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	other := platformAuthTestKey(t, 0x81)
	for _, c := range []struct {
		front   func() *platformAuthTestFront
		outcome string
	}{
		{
			front: func() *platformAuthTestFront {
				return newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-73*time.Hour), platformAuthTestNow.Add(-1*time.Hour))
			},
			outcome: protocol.PlatformAuthReasonExpired,
		},
		{
			front: func() *platformAuthTestFront {
				return newPlatformAuthTestFront(t, other, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
			},
			outcome: protocol.PlatformAuthReasonUnpinnedRoot,
		},
		{
			front: func() *platformAuthTestFront {
				front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
				// the exporter of the relay's own connection to the front
				front.otherExporter = make([]byte, protocol.PlatformAuthExporterSize)
				return front
			},
			outcome: protocol.PlatformAuthReasonProofSignature,
		},
	} {
		policy := newPlatformAuthTestPolicy(t, root, nil)
		_, client := newPlatformAuthTestApiServer(t, c.front(), true)
		// log mode: the request goes through, the failure is counted
		platformAuthTestApiRequest(t, policy, client)
		outcomes := platformAuthTestOutcomes(policy)
		if outcomes[c.outcome] != 1 || outcomes[PlatformAuthOutcomeVerified] != 0 {
			t.Errorf("outcomes = %v, want one %s", outcomes, c.outcome)
		}
		report := policy.takeReport()
		if report[c.outcome] != 1 {
			t.Errorf("report = %v, want one %s", report, c.outcome)
		}
	}
}

// An http/1 server that never proves (an older front) counts unavailable on
// its connection's first answer; an h2 connection waits its grace first.
func TestPlatformAuthNoProofCountsUnavailable(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	policy := newPlatformAuthTestPolicy(t, root, nil)
	conn := &net.TCPConn{}
	policy.observeHttpResponse(platformAuthTestApiHost, protocol.PlatformServiceApi, conn, 1, "")
	if outcomes := platformAuthTestOutcomes(policy); outcomes[PlatformAuthOutcomeUnavailable] != 1 {
		t.Fatalf("http/1 outcomes = %v", outcomes)
	}

	h2Conn := &net.TCPConn{}
	now := platformAuthTestNow
	policy.setNowForTest(func() time.Time { return now })
	policy.observeHttpResponse(platformAuthTestApiHost, protocol.PlatformServiceApi, h2Conn, 2, "")
	if outcomes := platformAuthTestOutcomes(policy); outcomes[PlatformAuthOutcomeUnavailable] != 1 {
		t.Fatalf("an h2 connection counted before its grace: %v", outcomes)
	}
	now = now.Add(policy.settings.HttpConnectionGrace)
	if outcomes := platformAuthTestOutcomes(policy); outcomes[PlatformAuthOutcomeUnavailable] != 2 {
		t.Fatalf("an h2 connection past its grace: %v", outcomes)
	}
	// judged once
	policy.observeHttpResponse(platformAuthTestApiHost, protocol.PlatformServiceApi, h2Conn, 2, "")
	if outcomes := platformAuthTestOutcomes(policy); outcomes[PlatformAuthOutcomeUnavailable] != 2 {
		t.Fatalf("an h2 connection judged twice: %v", outcomes)
	}
}

// A PQ-off client never asks: no api header, no H1 check, no QUIC stream.
func TestPlatformAuthPostQuantumOffNeverAsks(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	policy := newPlatformAuthTestPolicy(t, root, nil)
	policy.SetPostQuantum(false)
	request, err := http.NewRequest(http.MethodGet, "https://"+platformAuthTestApiHost+"/hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	armed, attempt := policy.armHttpRequest(request, nil)
	if attempt != nil || armed != request || armed.Header.Get(PlatformAuthRequestHeader) != "" {
		t.Fatal("a PQ-off client's api request asked")
	}
	if policy.h1Check("wss://"+platformAuthTestConnectHost+"/") != nil {
		t.Fatal("a PQ-off client's upgrade asked")
	}
	if err := policy.checkQuic(context.Background(), platformAuthTestConnectHost, nil, ""); err != nil {
		t.Fatal(err)
	}
	// a host the policy does not hold is never asked either
	policy.SetPostQuantum(true)
	other, _ := http.NewRequest(http.MethodGet, "https://other.example/", nil)
	if _, attempt := policy.armHttpRequest(other, nil); attempt != nil {
		t.Fatal("a request to another host asked")
	}
	// an alt dialer's http3 is not asked of: net/http reports no connection
	altDialer := &clientDialer{httpClientFactory: func() *http.Client { return nil }}
	if _, attempt := policy.armHttpRequest(request, altDialer); attempt != nil {
		t.Fatal("an alt dialer's request asked")
	}
	var nilPolicy *PlatformAuthPolicy
	if _, attempt := nilPolicy.armHttpRequest(request, nil); attempt != nil {
		t.Fatal("a nil policy asked")
	}
}

// A connect upgrade asks, and the 101 proves; a 101 that proves another
// connection is counted and the dial still succeeds (log mode), over the
// WebSocket fallback and H1+ alike.
func TestPlatformAuthUpgradeProofLogMode(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	for _, c := range []struct {
		framed  bool
		relay   bool
		outcome string
	}{
		{framed: false, relay: false, outcome: PlatformAuthOutcomeVerified},
		{framed: false, relay: true, outcome: protocol.PlatformAuthReasonProofSignature},
		{framed: true, relay: false, outcome: PlatformAuthOutcomeVerified},
		{framed: true, relay: true, outcome: protocol.PlatformAuthReasonProofSignature},
	} {
		front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
		if c.relay {
			front.otherExporter = make([]byte, protocol.PlatformAuthExporterSize)
		}
		policy := newPlatformAuthTestPolicy(t, root, nil)
		tlsCertificate, pool := platformAuthTestTlsCertificate(t)
		var reportSeen atomic.Value
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reportSeen.Store(r.Header.Get(PlatformAuthReportHeader))
			header := http.Header{}
			if asks, _ := ParsePlatformAuthRequestHeader(r.Header.Get(PlatformAuthRequestHeader)); asks {
				header.Set(PlatformAuthProofHeader, front.proofHeader(t, protocol.PlatformServiceConnect, r.TLS))
			}
			if IsFramedUpgrade(r, H1FramerProtocol) {
				conn, err := AcceptFramedUpgradeWithHeader(w, r, H1FramerProtocol, 5*time.Second, header)
				if err == nil {
					conn.Close()
				}
				return
			}
			upgrader := websocket.Upgrader{}
			ws, err := upgrader.Upgrade(w, r, header)
			if err == nil {
				ws.Close()
			}
		}))
		server.TLS = &tls.Config{Certificates: []tls.Certificate{tlsCertificate}}
		server.StartTLS()
		address := server.Listener.Addr().String()
		dialer := &websocket.Dialer{
			NetDialTLSContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
				return (&tls.Dialer{Config: &tls.Config{RootCAs: pool, ServerName: platformAuthTestConnectHost, MinVersion: tls.VersionTLS13}}).DialContext(ctx, network, address)
			},
		}
		check := policy.h1Check("wss://" + platformAuthTestConnectHost + "/")
		if check == nil {
			t.Fatal("a PQ-on client's upgrade did not ask")
		}
		// a pending report rides the attempt
		policy.note(platformAuthTestConnectHost, PlatformAuthOutcomeUnavailable)
		header, _ := check.attemptHeader(http.Header{})
		ctx := testingWithoutH1UpgradeProbe(context.Background())
		conn, err := dialH1MessagesWithinDeadline(ctx, "wss://"+platformAuthTestConnectHost+"/", header, dialer, H1FramerProtocol, 32*1024, c.framed, nil, check)
		if err != nil {
			t.Fatalf("framed %t relay %t: a log mode dial failed: %v", c.framed, c.relay, err)
		}
		conn.Close()
		server.Close()
		outcomes := platformAuthTestOutcomes(policy)
		if outcomes[c.outcome] != 1 {
			t.Errorf("framed %t relay %t: outcomes = %v, want one %s", c.framed, c.relay, outcomes, c.outcome)
		}
		if seen, _ := reportSeen.Load().(string); seen != "unavailable=1" {
			t.Errorf("framed %t relay %t: report header = %q", c.framed, c.relay, seen)
		}
	}
}

// A tcp server for the pre-request: answers GET PlatformAuthPath with a proof
// (or a bad one), then serves the next request on the same connection,
// recording every request line it reads.
func newPlatformAuthTestPreRequestServer(t *testing.T, front *platformAuthTestFront) (string, *x509.CertPool, func() []string) {
	t.Helper()
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tlsCertificate}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	var stateLock sync.Mutex
	lines := []string{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				tlsConn := conn.(*tls.Conn)
				reader := bufio.NewReader(tlsConn)
				for {
					request, err := http.ReadRequest(reader)
					if err != nil {
						return
					}
					func() {
						stateLock.Lock()
						defer stateLock.Unlock()
						lines = append(lines, request.Method+" "+request.URL.Path+" "+request.Header.Get("Authorization"))
					}()
					response := &http.Response{StatusCode: http.StatusOK, ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}}
					if request.URL.Path == PlatformAuthPath {
						state := tlsConn.ConnectionState()
						response.Header.Set(PlatformAuthProofHeader, front.proofHeader(t, protocol.PlatformServiceConnect, &state))
					}
					response.ContentLength = 0
					if err := response.Write(tlsConn); err != nil {
						return
					}
				}
			}()
		}
	}()
	return listener.Addr().String(), pool, func() []string {
		stateLock.Lock()
		defer stateLock.Unlock()
		return append([]string{}, lines...)
	}
}

// With the release gate at or before the app's release, a PQ-on client checks
// a new tcp connection before its credential: a good proof leaves the
// connection at a request boundary for the credential's request; a bad one
// refuses the connection and nothing else is sent on it. A PQ-off client is
// never checked, gate or not.
func TestPlatformAuthRefusesFromReleaseBeforeTheCredential(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	for _, relay := range []bool{false, true} {
		front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
		if relay {
			front.otherExporter = make([]byte, protocol.PlatformAuthExporterSize)
		}
		settings := DefaultPlatformAuthSettings()
		settings.RefuseFromRelease = "2026.12.9"
		policy := newPlatformAuthTestPolicy(t, root, settings)
		if !policy.refuses() {
			t.Fatal("the gate at the app's release does not refuse")
		}
		address, pool, lines := newPlatformAuthTestPreRequestServer(t, front)
		_, port, _ := net.SplitHostPort(address)
		conn, err := tls.Dial("tcp", address, &tls.Config{RootCAs: pool, ServerName: platformAuthTestConnectHost, MinVersion: tls.VersionTLS13})
		if err != nil {
			t.Fatal(err)
		}
		checked, err := policy.checkH1Dial(context.Background(), net.JoinHostPort(platformAuthTestConnectHost, port), conn)
		if relay {
			var refusal *PlatformAuthRefusal
			if !errors.As(err, &refusal) || !errors.Is(err, ErrPlatformAuthRefused) || refusal.Outcome != protocol.PlatformAuthReasonProofSignature {
				t.Fatalf("a relayed proof: err = %v", err)
			}
			if got := lines(); len(got) != 1 || got[0] != "GET "+PlatformAuthPath+" " {
				t.Fatalf("a refused connection carried %v", got)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		// the credential's request follows on the same connection
		request, _ := http.NewRequest(http.MethodGet, "https://"+platformAuthTestConnectHost+"/", nil)
		request.Header.Set("Authorization", "Bearer synthetic-test")
		if err := request.Write(checked); err != nil {
			t.Fatal(err)
		}
		response, err := http.ReadResponse(bufio.NewReader(checked), request)
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("the request after the check: %v %v", response, err)
		}
		checked.Close()
		if got := lines(); len(got) != 2 || got[0] != "GET "+PlatformAuthPath+" " || got[1] != "GET / Bearer synthetic-test" {
			t.Fatalf("requests = %v, want the check before the credential", got)
		}
		if outcomes := platformAuthTestOutcomes(policy); outcomes[PlatformAuthOutcomeVerified] != 1 {
			t.Fatalf("outcomes = %v", outcomes)
		}

		// PQ-off: the connection is left alone
		policy.SetPostQuantum(false)
		if policy.refuses() {
			t.Fatal("a PQ-off client refuses")
		}
		plain, err := tls.Dial("tcp", address, &tls.Config{RootCAs: pool, ServerName: platformAuthTestConnectHost, MinVersion: tls.VersionTLS13})
		if err != nil {
			t.Fatal(err)
		}
		if left, err := policy.checkH1Dial(context.Background(), net.JoinHostPort(platformAuthTestConnectHost, port), plain); err != nil || left != net.Conn(plain) {
			t.Fatalf("a PQ-off client's connection was checked: %v", err)
		}
		plain.Close()
		if got := lines(); len(got) != 2 {
			t.Fatalf("a PQ-off client asked: %v", got)
		}
	}
}

// Log mode does not refuse: with the gate empty, a failed pre-request check
// would only count. The built-in gate is empty in this release.
func TestPlatformAuthRefuseFromRelease(t *testing.T) {
	if PlatformAuthRefuseFromRelease != "" {
		t.Fatalf("PlatformAuthRefuseFromRelease = %q: refusing starts only with the owner's go, in its own change", PlatformAuthRefuseFromRelease)
	}
	root := platformAuthTestKey(t, 0x01)
	policy := newPlatformAuthTestPolicy(t, root, nil)
	if policy.refuses() {
		t.Fatal("the default settings refuse")
	}
	if err := policy.note(platformAuthTestConnectHost, protocol.PlatformAuthReasonProofSignature); err != nil {
		t.Fatalf("log mode refused a failure: %v", err)
	}
	if outcomes := platformAuthTestOutcomes(policy); outcomes[protocol.PlatformAuthReasonProofSignature] != 1 {
		t.Fatalf("log mode did not count a failure: %v", outcomes)
	}
	for _, c := range []struct {
		release string
		from    string
		atLeast bool
	}{
		{release: "2026.12.9-1120000000", from: "", atLeast: false},
		{release: "2026.12.9-1120000000", from: "2026.12.9", atLeast: true},
		{release: "2026.12.10", from: "2026.12.9", atLeast: true},
		{release: "2027.1.1", from: "2026.12.31", atLeast: true},
		{release: "2026.12.8-1119934620", from: "2026.12.9", atLeast: false},
		{release: "", from: "2026.12.9", atLeast: false},
		{release: "garbage", from: "2026.12.9", atLeast: false},
		{release: "2026.12.9", from: "garbage", atLeast: false},
	} {
		if got := platformAuthReleaseAtLeast(c.release, c.from); got != c.atLeast {
			t.Errorf("%q at least %q = %t", c.release, c.from, got)
		}
	}
}

// A report header carries only the closed set of outcomes, each capped.
func TestPlatformAuthReportParse(t *testing.T) {
	report := ParsePlatformAuthReport("verified=3,unavailable=7,made_up=9,proof_signature=99999,verified=4,expired=x", 1000)
	if len(report) != 3 || report["verified"] != 3 || report["unavailable"] != 7 || report["proof_signature"] != 1000 {
		t.Fatalf("report = %v", report)
	}
	if formatPlatformAuthReport(map[string]uint32{"verified": 2, "expired": 1, "malformed": 0}) != "expired=1,verified=2" {
		t.Fatal("report format")
	}
	asks, prefixes := ParsePlatformAuthRequestHeader("v1; have=" + base64.RawURLEncoding.EncodeToString(make([]byte, 16)) + ",bad")
	if !asks || len(prefixes) != 1 {
		t.Fatalf("request header = %t %v", asks, prefixes)
	}
	if asks, _ := ParsePlatformAuthRequestHeader("v2"); asks {
		t.Fatal("another version asked")
	}
}

// A QUIC server that answers the client's request stream on a stream of its
// own, as the front does.
func newPlatformAuthTestQuicServer(t *testing.T, front *platformAuthTestFront, status uint8) (string, *x509.CertPool) {
	t.Helper()
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)
	listener, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tlsCertificate}, NextProtos: []string{"platform-auth-test"}, MinVersion: tls.VersionTLS13}, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept(context.Background())
			if err != nil {
				return
			}
			go func() {
				requestStream, err := conn.AcceptUniStream(context.Background())
				if err != nil {
					return
				}
				encodedRequest, err := io.ReadAll(requestStream)
				if err != nil {
					return
				}
				if _, err := protocol.ParsePlatformAuthRequest(encodedRequest); err != nil {
					conn.CloseWithError(1, "bad request")
					return
				}
				var answer []byte
				if status == protocol.PlatformAuthResponseStatusProof {
					state := conn.ConnectionState().TLS
					exporter, err := state.ExportKeyingMaterial(protocol.PlatformAuthExporterLabel, nil, protocol.PlatformAuthExporterSize)
					if err != nil {
						return
					}
					answer = protocol.EncodePlatformAuthResponse(status, front.encodedProof(t, protocol.PlatformServiceConnect, exporter))
				} else {
					answer = protocol.EncodePlatformAuthResponse(status, nil)
				}
				answerStream, err := conn.OpenUniStream()
				if err != nil {
					return
				}
				answerStream.Write(answer)
				answerStream.Close()
				// hold the connection until the client is done
				<-conn.Context().Done()
			}()
		}
	}()
	return listener.Addr().String(), pool
}

// Over QUIC: a refusing client waits for the proof before its auth and
// passes a good one; a log mode client reads a bad one beside its auth,
// counts it and goes on; a server without a key counts unavailable.
func TestPlatformAuthQuicProof(t *testing.T) {
	root := platformAuthTestKey(t, 0x01)
	for _, c := range []struct {
		relay   bool
		refuse  bool
		status  uint8
		outcome string
	}{
		{relay: false, refuse: true, status: protocol.PlatformAuthResponseStatusProof, outcome: PlatformAuthOutcomeVerified},
		{relay: true, refuse: false, status: protocol.PlatformAuthResponseStatusProof, outcome: protocol.PlatformAuthReasonProofSignature},
		{relay: false, refuse: false, status: protocol.PlatformAuthResponseStatusNoKey, outcome: PlatformAuthOutcomeUnavailable},
		{relay: true, refuse: true, status: protocol.PlatformAuthResponseStatusProof, outcome: protocol.PlatformAuthReasonProofSignature},
	} {
		front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-1*time.Hour), platformAuthTestNow.Add(71*time.Hour))
		if c.relay {
			front.otherExporter = make([]byte, protocol.PlatformAuthExporterSize)
		}
		settings := DefaultPlatformAuthSettings()
		if c.refuse {
			settings.RefuseFromRelease = "2026.12.1"
		}
		policy := newPlatformAuthTestPolicy(t, root, settings)
		noted := make(chan string, 1)
		policy.noteObserverForTest = func(serverName string, outcome string) {
			noted <- outcome
		}
		address, pool := newPlatformAuthTestQuicServer(t, front, c.status)
		conn, err := dialLoopbackQuic(context.Background(), address, &tls.Config{RootCAs: pool, ServerName: platformAuthTestConnectHost, NextProtos: []string{"platform-auth-test"}, MinVersion: tls.VersionTLS13}, &quic.Config{})
		if err != nil {
			t.Fatal(err)
		}
		err = policy.checkQuic(context.Background(), platformAuthTestConnectHost, conn, `{"v":1,"device_type":"android","app_version":"2026.12.9"}`)
		if c.refuse && c.outcome != PlatformAuthOutcomeVerified {
			if !errors.Is(err, ErrPlatformAuthRefused) {
				t.Fatalf("relay %t refuse %t: err = %v, want a refusal", c.relay, c.refuse, err)
			}
		} else if err != nil {
			t.Fatalf("relay %t refuse %t: err = %v", c.relay, c.refuse, err)
		}
		// log mode counts beside the auth: wait for the count, not a time
		if outcome := <-noted; outcome != c.outcome {
			t.Fatalf("relay %t refuse %t status %d: outcome = %s, want %s", c.relay, c.refuse, c.status, outcome, c.outcome)
		}
		conn.CloseWithError(0, "")
	}
}

// The Chrome hello's connection reports its tls state in crypto/tls's type,
// which has no exporter, so the check reads uTLS's own state: the client's
// exporter equals the server's. Reading it from the converted state is an
// error, never a panic.
func TestPlatformAuthChromeHelloExporter(t *testing.T) {
	tlsCertificate, pool := platformAuthTestTlsCertificate(t)
	config := newClientTlsConfig(&tls.Config{RootCAs: pool}, clientWebSocketNextProtos)
	handshaker := newClientTlsHandshaker(TlsClientHelloFingerprintChrome, config)
	if !handshaker.chrome {
		t.Fatal("the websocket path does not present the Chrome hello")
	}
	dialConfig := config.Clone()
	dialConfig.ServerName = platformAuthTestConnectHost

	clientConn, serverConn := net.Pipe()
	server := tls.Server(serverConn, &tls.Config{Certificates: []tls.Certificate{tlsCertificate}, NextProtos: []string{"http/1.1"}})
	serverErrs := make(chan error, 1)
	go func() {
		serverErrs <- server.HandshakeContext(t.Context())
	}()
	conn, err := handshaker.handshake(t.Context(), clientConn, dialConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-serverErrs; err != nil {
		t.Fatal(err)
	}
	// the pipe's ends, not the tls close, which waits for its peer to read
	// the close alert
	defer clientConn.Close()
	defer serverConn.Close()
	chromeConn, ok := conn.(*chromeTlsConn)
	if !ok {
		t.Fatalf("the Chrome hello's connection is %T", conn)
	}

	serverState := server.ConnectionState()
	serverExporter, err := serverState.ExportKeyingMaterial(protocol.PlatformAuthExporterLabel, nil, protocol.PlatformAuthExporterSize)
	if err != nil {
		t.Fatal(err)
	}
	clientExporter, err := platformAuthConnExporter(NewWebSocketWriteBatchConn(chromeConn))
	if err != nil {
		t.Fatal(err)
	}
	if string(clientExporter) != string(serverExporter) {
		t.Fatal("the Chrome hello's exporter differs from the server's")
	}
	converted := chromeConn.ConnectionState()
	if _, err := platformAuthExport(converted.HandshakeComplete, converted.ExportKeyingMaterial); err == nil {
		t.Fatal("the converted state exported keying material")
	}
}
