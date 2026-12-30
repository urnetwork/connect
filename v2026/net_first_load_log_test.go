package connect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Keeps every line written at the default level: its verbose levels are off.
type defaultLevelTestLogger struct {
	Logger
	lines chan string
}

func newDefaultLevelTestLogger() *defaultLevelTestLogger {
	return &defaultLevelTestLogger{Logger: NewNoopLogger(), lines: make(chan string, 4096)}
}

func (self *defaultLevelTestLogger) write(line string) {
	select {
	case self.lines <- strings.TrimSuffix(line, "\n"):
	default:
	}
}

func (self *defaultLevelTestLogger) Info(args ...any) {
	self.write(fmt.Sprint(args...))
}

func (self *defaultLevelTestLogger) Infof(format string, args ...any) {
	self.write(fmt.Sprintf(format, args...))
}

func (self *defaultLevelTestLogger) Warningf(format string, args ...any) {
	self.write(fmt.Sprintf(format, args...))
}

func (self *defaultLevelTestLogger) Errorf(format string, args ...any) {
	self.write(fmt.Sprintf(format, args...))
}

// All lines up to and with the count-th that starts with prefix.
func (self *defaultLevelTestLogger) until(t *testing.T, prefix string, count int) []string {
	t.Helper()
	lines := []string{}
	timeout := time.After(30 * time.Second)
	for 0 < count {
		select {
		case line := <-self.lines:
			lines = append(lines, line)
			if strings.HasPrefix(line, prefix) {
				count -= 1
			}
		case <-timeout:
			t.Fatalf("%d lines with %q are missing in %q", count, prefix, lines)
		}
	}
	return lines
}

// The first load's lines say which lookup or flow of the connect it was, how
// long each stage took and what kind of answer came, and nothing of what was
// looked up or reached. The samples in the process keep that.
func TestFirstLoadLogHasPlacesAndTimesAlone(t *testing.T) {
	log := newDefaultLevelTestLogger()
	timeline := newFirstLoadTimeline(log)
	defer timeline.Close()

	names := []string{"one.private-name.example", "two.private-name.example"}
	local4 := netip.MustParseAddr("192.0.2.10")
	server4, server6 := netip.MustParseAddr("203.0.113.77"), netip.MustParseAddr("2001:db8:77::1")

	first, second := NewDohKey("A", names[0]), NewDohKey("HTTPS", names[1])
	timeline.dnsStart(first)
	timeline.dnsStart(second)
	// the answers come in the other order
	timeline.dnsDone(second, false)
	timeline.dnsDone(first, true)

	timeline.observeSend(buildTestTcp4Packet(local4, 40001, server4, 443, 0x02, 0))
	timeline.observeReceive(buildTestTcp4Packet(server4, 443, local4, 40001, 0x12, 0))
	timeline.observeReceive(buildTestTcp4Packet(server4, 443, local4, 40001, 0x18, 256))
	timeline.observeSend(testIpv6Tcp("2001:db8::10", server6.String(), nil, 40002, 443, 0x02, 1, nil))
	// the second flow is never answered, and the next one's start ends its wait
	func() {
		timeline.lock.Lock()
		defer timeline.lock.Unlock()
		for key, flow := range timeline.flows {
			if key.remoteAddr == server6 {
				flow.synTime = flow.synTime.Add(-firstLoadFlowExpiration - time.Second)
			}
		}
	}()
	timeline.observeSend(buildTestTcp4Packet(local4, 40003, server4, 443, 0x02, 0))

	lines := log.until(t, "[firstload]", 4)
	for index, expected := range []string{
		`^\[firstload\]dns 2 HTTPS \d+ms fail \(t\+\d+\.\ds\)$`,
		`^\[firstload\]dns 1 A \d+ms ok \(t\+\d+\.\ds\)$`,
		`^\[firstload\]tcp 1 ipv4 synack \d+ms firstbyte \d+ms \(t\+\d+\.\ds\)$`,
		`^\[firstload\]tcp 2 ipv6 synack -1ms firstbyte -1ms \(t\+-?\d+\.\ds\)$`,
	} {
		if !regexp.MustCompile(expected).MatchString(lines[index]) {
			t.Errorf("line %d is %q, want %s", index, lines[index], expected)
		}
	}
	targets := []string{}
	for _, sample := range timeline.Samples() {
		targets = append(targets, sample.Target)
	}
	if expected := []string{names[1], names[0], "203.0.113.77:443", "[2001:db8:77::1]:443"}; !slices.Equal(targets, expected) {
		t.Errorf("the samples are of %q, want %q", targets, expected)
	}
}

// A connect whose apps look up names, one answered and one not, leaves neither
// the names nor the answered address in any line of the default level.
func TestLookupsOfAConnectLeaveNoNameInTheDefaultLog(t *testing.T) {
	const answeredName, refusedName = "answered.private-name.example.test.", "refused.private-name.example.test."
	const answerAddress = "203.0.113.66"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var parser dnsmessage.Parser
		header, err := parser.Start(raw)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		question, err := parser.Question()
		if err != nil || question.Name.String() != answeredName {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		w.Write(buildHttpsAnswer(t, header.ID, question, []string{answerAddress}, nil))
	}))
	defer server.Close()
	serverPool := x509.NewCertPool()
	serverPool.AddCert(server.Certificate())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := newDefaultLevelTestLogger()
	rec := &ipMuxRecorder{}
	settings := DefaultUpgradeMuxSettings()
	settings.Dns.Resolver = &DnsResolverSettings{
		EnableLocalDoh:   true,
		LocalDohUrlsIpv4: []string{server.URL},
		TlsConfig:        &tls.Config{RootCAs: serverPool},
	}
	settings.Dns.Fallback = nil
	settings.Dns.ResolveTimeout = 3 * time.Second
	mux, err := NewUpgradeMux(ctx, TransferPath{}, protocol.ProvideMode_Network, 0, rec.receive, settings, log)
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	mux.SetUpstream(rec.upstream)
	for index, name := range []string{answeredName, refusedName} {
		if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, dnsQueryPacketTyped(t, name, dnsTypeHttps, uint16(0x6601+index)), 0) {
			t.Fatalf("the query %d was not claimed", index)
		}
	}

	lines := log.until(t, "[firstload]dns ", 2)
	for _, line := range lines {
		for _, secret := range []string{"private-name", answerAddress} {
			if strings.Contains(line, secret) {
				t.Errorf("the default log has %q", line)
			}
		}
	}
	kept := 0
	for _, sample := range mux.FirstLoadSamples() {
		if strings.Contains(sample.Target, "private-name") {
			kept += 1
		}
	}
	if kept != 2 {
		t.Errorf("the samples keep %d of 2 names", kept)
	}
}

// The line on how a flow was classed says whether a pinned app owns the flow,
// and neither which app that is nor where the flow goes.
func TestClassifyLogHasNoAppAndNoDestination(t *testing.T) {
	log := newDefaultLevelTestLogger()
	parent, clients := flowCapTestParent(t, 0, 50, 1)
	parent.log = log
	throttle := classifyLogThrottle
	defer func() { classifyLogThrottle = throttle }()

	for _, c := range []struct {
		appId  string
		pinned string
	}{
		{appId: "", pinned: " pinned=0 "},
		{appId: "example.private.app", pinned: " pinned=1 "},
	} {
		classifyLogThrottle = newLogThrottle(classifyLogInterval)
		parent.scoredPlacementReorder(clients, testLightIpPath(IpProtocolTcp, "203.0.113.77", 48123), c.appId)
		lines := log.until(t, relPrefix, 1)
		line := lines[len(lines)-1]
		if !strings.Contains(line, "event=classify") || !strings.Contains(line, c.pinned) {
			t.Errorf("the line for the app %q is %q", c.appId, line)
		}
		for _, secret := range []string{"203.0.113.77", "48123", "private.app"} {
			if strings.Contains(line, secret) {
				t.Errorf("the default log has %q", line)
			}
		}
	}
}
