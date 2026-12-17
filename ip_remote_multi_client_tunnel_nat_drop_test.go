package connect

// A packet the tunnel nat drops because no tun mapped its source is never
// silent: the nat logs it, an unguarded Info line, at most once an interval
// per family, with the counts and the family and no address (tunnel_nat.go
// dropUnheld), and the multi client counts it in its packet stats by family
// (ip_remote_multi_client_tunnel_nat_drop_stats_test.go). Before, the nat only
// counted it where nothing read it (UnheldSourceDropCounts), so a fixture's
// unmapped tun read as a provider that never answered.

import (
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A source of each family that no tun maps.
var (
	tunnelNatDropTestUnheldIpv4 = netip.MustParseAddr("192.0.2.99")
	tunnelNatDropTestUnheldIpv6 = netip.MustParseAddr("2001:db8:aaaa::99")
)

// A segment with payload of a flow from source, which no tun maps, and port to
// the first test destination.
func tunnelNatDropTestSegment(source netip.Addr, port int, payload []byte) []byte {
	version := 4
	if source.Is6() {
		version = 6
	}
	path := reraceFlow(version, 0, port)
	path.SourceIp = net.IP(source.AsSlice())
	return tunnelScrubTestPathSegment(path, tcpFlagAck|tcpFlagPsh, path.SequenceNumber+1, 1, nil, payload, 0, 0)
}

// A packet of neither family: version 5.
func tunnelNatDropTestOther() []byte {
	packet := make([]byte, Ipv4HeaderSizeWithoutExtensions)
	packet[0] = 0x55
	return packet
}

// A real multi client over one test provider whose tunnel nat maps the first
// test flow's tun. Must run inside a synctest bubble.
func tunnelNatDropTestHarness(t *testing.T, nat *TunnelNat) (*reraceHarness, *IpPath) {
	t.Helper()
	held := reraceFlow(4, 0, tunnelNatTestLocalPort)
	local, _ := netip.AddrFromSlice(held.SourceIp)
	unmap, err := nat.Map([]netip.Addr{local.Unmap()})
	if err != nil {
		t.Fatalf("map the tun: %s", err)
	}
	t.Cleanup(unmap)
	harness := newReraceHarness(t, []reraceExitSpec{{name: "a", tier: 0}}, func(settings *MultiClientSettings) {
		settings.TunnelNat = nat
	})
	return harness, held
}

// The nat's log lines, kept: only unguarded Info lines count, since a
// verbose level is off in a device's log and a warning is for crash details
// (log.go).
type tunnelNatDropTestLogger struct {
	stateLock sync.Mutex
	lines     []string
}

func (self *tunnelNatDropTestLogger) record(line string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines = append(self.lines, strings.TrimRight(line, "\n"))
}

func (self *tunnelNatDropTestLogger) Info(args ...any) {
	self.record(fmt.Sprint(args...))
}

func (self *tunnelNatDropTestLogger) Infof(format string, args ...any) {
	self.record(fmt.Sprintf(format, args...))
}

func (self *tunnelNatDropTestLogger) Warningf(format string, args ...any) {
}

func (self *tunnelNatDropTestLogger) Errorf(format string, args ...any) {
}

func (self *tunnelNatDropTestLogger) V(level int32) Verbose {
	return noopVerbose{}
}

// The nat's lines of unheld drops so far.
func (self *tunnelNatDropTestLogger) unheldLines() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	lines := []string{}
	for _, line := range self.lines {
		if strings.HasPrefix(line, "[tnat]") {
			lines = append(lines, line)
		}
	}
	return lines
}

// What one line says: the family, the drops since the family's last line,
// and the drops in all.
type tunnelNatDropTestReport struct {
	family string
	since  int
	total  int
}

var tunnelNatDropTestReportPattern = regexp.MustCompile(`^\[tnat\].* family=(\w+), (\d+) since the last report, (\d+) in all$`)

// The lines as what they say, failing on a line that names an address.
func tunnelNatDropTestReports(t *testing.T, log *tunnelNatDropTestLogger, addresses ...netip.Addr) []tunnelNatDropTestReport {
	t.Helper()
	reports := []tunnelNatDropTestReport{}
	for _, line := range log.unheldLines() {
		for _, address := range addresses {
			if strings.Contains(line, address.String()) {
				t.Errorf("a line names the address %s: %q", address, line)
			}
		}
		match := tunnelNatDropTestReportPattern.FindStringSubmatch(line)
		if match == nil {
			t.Fatalf("a line says neither the family nor the counts: %q", line)
		}
		since, _ := strconv.Atoi(match[2])
		total, _ := strconv.Atoi(match[3])
		reports = append(reports, tunnelNatDropTestReport{family: match[1], since: since, total: total})
	}
	return reports
}

// The nat a device builds with the default settings, whose lines go to the
// default logger, drops packets from sources no tun maps through a real multi
// client. The first drop of each family logs at once, with the family, the
// drops since the family's last line and in all, and no address. Further
// drops of a family log no more until a whole interval has passed since the
// family's last line, and then once, with the drops in between; each family
// keeps its own interval. Before, the nat logged nothing.
func TestTunnelNatLogsUnheldSourceDropsOncePerIntervalPerFamily(t *testing.T) {
	// the pool's stats worker starts outside the bubble
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		log := &tunnelNatDropTestLogger{}
		previousLog := DefaultLogger()
		SetDefaultLogger(log)
		defer SetDefaultLogger(previousLog)
		nat := NewTunnelNat()
		harness, held := tunnelNatDropTestHarness(t, nat)
		heldSource, _ := netip.AddrFromSlice(held.SourceIp)
		addresses := []netip.Addr{tunnelNatDropTestUnheldIpv4, tunnelNatDropTestUnheldIpv6, heldSource.Unmap()}
		// the default interval
		interval := time.Minute

		port := 41000
		drop := func(source netip.Addr, count int) {
			t.Helper()
			for range count {
				if harness.send(tunnelNatDropTestSegment(source, port, nil)) {
					t.Fatalf("a packet from %s was sent", source)
				}
				port += 1
			}
		}
		expect := func(when string, want []tunnelNatDropTestReport) {
			t.Helper()
			if got := tunnelNatDropTestReports(t, log, addresses...); !slices.Equal(got, want) {
				t.Fatalf("%s: the nat logged %+v, want %+v", when, got, want)
			}
		}

		loggedAt := time.Now()
		drop(tunnelNatDropTestUnheldIpv4, 3)
		drop(tunnelNatDropTestUnheldIpv6, 2)
		if harness.send(tunnelNatDropTestOther()) {
			t.Fatal("a packet of neither family was sent")
		}
		want := []tunnelNatDropTestReport{
			{family: "4", since: 1, total: 1},
			{family: "6", since: 1, total: 1},
			{family: "other", since: 1, total: 1},
		}
		expect("the first drops", want)

		harness.sleep(loggedAt.Add(interval - time.Second).Sub(time.Now()))
		drop(tunnelNatDropTestUnheldIpv4, 2)
		expect("a second before the interval", want)

		harness.sleep(loggedAt.Add(interval).Sub(time.Now()))
		drop(tunnelNatDropTestUnheldIpv4, 1)
		want = append(want, tunnelNatDropTestReport{family: "4", since: 5, total: 6})
		expect("an interval after the first line", want)

		// IPv6's interval passed too, and it logs once the drop it was spared
		// and this one; IPv4's began again
		drop(tunnelNatDropTestUnheldIpv6, 1)
		drop(tunnelNatDropTestUnheldIpv4, 1)
		want = append(want, tunnelNatDropTestReport{family: "6", since: 2, total: 3})
		expect("the other families", want)
	})
}
