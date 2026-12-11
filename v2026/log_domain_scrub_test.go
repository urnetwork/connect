package connect

import (
	"bytes"
	"strings"
	"testing"

	"golang.org/x/net/publicsuffix"
)

func testingDomainToken(domain []byte) []byte {
	return []byte("<domain:" + string(domain) + ">")
}

// Every way a log line names a site: bare, fully qualified, as a url's host,
// with a port, in a resolver's or a certificate's error, as a wildcard, in
// capitals but for its top label, below a public suffix with two labels, and
// as an email's domain when ids were not scrubbed first.
func TestScrubLogDomainsMasksEverySite(t *testing.T) {
	for _, test := range []struct {
		in   string
		want string
	}{
		{"[doh]serve stale A synthetic-site.com (3 addrs)", "[doh]serve stale A <domain:synthetic-site.com> (3 addrs)"},
		{"query synthetic-site.com. answered", "query <domain:synthetic-site.com>. answered"},
		{"GET https://www.synthetic-site.org/a/b?c=d = 200", "GET https://<domain:www.synthetic-site.org>/a/b?c=d = 200"},
		{"[tun]tcp connect (synthetic-site.net:443)->ok", "[tun]tcp connect (<domain:synthetic-site.net>:443)->ok"},
		{"lookup synthetic-site.io on 192.0.2.53:53: no such host", "lookup <domain:synthetic-site.io> on 192.0.2.53:53: no such host"},
		{"x509: certificate is valid for *.synthetic-a.dev, not synthetic-b.app", "x509: certificate is valid for *.<domain:synthetic-a.dev>, not <domain:synthetic-b.app>"},
		{"sni=Mixed.Synthetic-Site.com", "sni=<domain:mixed.synthetic-site.com>"},
		{"shop.synthetic-site.co.uk failed", "<domain:shop.synthetic-site.co.uk> failed"},
		{"_dmarc.synthetic-site.com TXT", "<domain:_dmarc.synthetic-site.com> TXT"},
		{"{\"host\":\"synthetic-site.de\"}", "{\"host\":\"<domain:synthetic-site.de>\"}"},
		{"to someone@synthetic-site.com", "to someone@<domain:synthetic-site.com>"},
		{"a two-label synthetic-site.pl and synthetic-site.rs and synthetic-site.ai", "a two-label <domain:synthetic-site.pl> and <domain:synthetic-site.rs> and <domain:synthetic-site.ai>"},
		{"proxy https://someone@synthetic-site.com/path", "proxy https://someone@<domain:synthetic-site.com>/path"},
		{"open synthetic-notes.so and SYNTHETIC-SITE.INFO", "open <domain:synthetic-notes.so> and <domain:synthetic-site.info>"},
		{"5.113.0.203.in-addr.arpa PTR", "<domain:5.113.0.203.in-addr.arpa> PTR"},
		{"a public suffix alone, co.uk, names no site", "a public suffix alone, co.uk, names no site"},
	} {
		got := string(ScrubLogDomainsFunc([]byte(test.in), DefaultLogDomainSettings(), testingDomainToken))
		if got != test.want {
			t.Errorf("%q\n got %q\nwant %q", test.in, got, test.want)
		}
	}
}

// What only looks like a domain is kept byte for byte: Go module and import
// paths with their versions, Go symbols in stack frames, paths, versions,
// addresses, numbers with units, Go identifiers, glog's file names and
// severities, reverse-domain bundle ids, the tokens of ids, file names whose
// extension is not a top-level domain, and URnetwork's own service domains.
func TestScrubLogDomainsKeepsLookalikes(t *testing.T) {
	for _, line := range []string{
		"github.com/urnetwork/connect/v2026.(*PlatformTransport).run(0x14000123456)",
		"created by github.com/urnetwork/connect.NewTransport in goroutine 1",
		"github.com/urnetwork/connect/v2026.newTransport.func1()",
		"golang.org/x/net/http2.(*ClientConn).roundTrip(0x14000123456)",
		"\t/Users/synthetic/go/pkg/mod/github.com/urnetwork/glog@v0.0.0-20261208000000-0123456789ab/glog.go:112 +0x5c",
		"golang.org/x/net@v0.63.0 google.golang.org/protobuf@v1.36.0 gopkg.in/yaml.v3",
		"version v1.2.3 built with go1.27.4 (1.2.3-beta.4)",
		"dial 203.0.113.5:443 and [2001:db8::5]:443",
		"took 1.5s, then 2.25ms, 3.5GB moved",
		"http.Client server.NewId glog.Infof self.log",
		"I1208 23:58:26.831869     376 transport.go:1692] [c]bad header",
		"Log file created: urnetwork.host.user.log.INFO.20261208-235826.376",
		"symlink urnetwork.INFO and connect.WARNING",
		"package com.bringyour.network started",
		"<id:0123456789ab>.extender.bringyour.com",
		"https://api.bringyour.com/network/auth-client connect.ur.network ur.io smoke.ur.io lag.dev",
		"e.g. this, i.e. that, etc.",
		"C:\\Users\\synthetic\\AppData\\Local\\example.com\\cache",
		`quoted "C:\\Users\\synthetic\\tools.com" path`,
		"time.Now errors.New os.Exit at main.go:42 and notes.txt",
		"at java.lang.Thread.run(Native Method) at android.os.Handler.dispatchMessage(Unknown Source)",
		"at kotlinx.coroutines.DispatchedTask.run(DispatchedTask.kt:108)",
		"lookup myrouter.local and printer.lan and site.test",
		"http/1.1 and tcp/443",
	} {
		got := string(ScrubLogDomainsFunc([]byte(line), DefaultLogDomainSettings(), testingDomainToken))
		if got != line {
			t.Errorf("a lookalike was changed:\n got %q\nwant %q", got, line)
		}
	}
}

// A line with no domain is returned as the same slice, without a copy.
func TestScrubLogDomainsReturnsALineWithoutADomainAsIs(t *testing.T) {
	line := []byte("I1208 23:58:26.831869 376 transport.go:1692] [c]nothing to mask here")
	got := ScrubLogDomainsFunc(line, DefaultLogDomainSettings(), testingDomainToken)
	if &got[0] != &line[0] || string(got) != string(line) {
		t.Fatalf("a line without a domain was copied or changed: %q", got)
	}
}

// The service domains are a setting: another deployment's own domain is kept
// when it is listed, and masked when it is not.
func TestScrubLogDomainsServiceDomainsAreASetting(t *testing.T) {
	settings := DefaultLogDomainSettings()
	line := "api.synthetic-operator.net and api.bringyour.com"
	if got := string(ScrubLogDomainsFunc([]byte(line), settings, testingDomainToken)); !strings.Contains(got, "<domain:api.synthetic-operator.net>") {
		t.Fatalf("an unlisted domain was kept: %q", got)
	}
	settings.ServiceDomains = append(settings.ServiceDomains, "synthetic-operator.net")
	if got := string(ScrubLogDomainsFunc([]byte(line), settings, testingDomainToken)); got != line {
		t.Fatalf("a listed service domain was masked: %q", got)
	}
}

// The names that got past the recognizer: a top-level domain in capitals, a
// host with a path and no scheme, a host after a protocol and a "/", a host
// after an escape in quoted text, a host with a word run onto it by a hyphen
// or an underscore, an internationalized name, and a file whose extension is
// also a top-level domain, which is masked rather than risk a site's name.
func TestScrubLogDomainsMasksNamesThatGotPast(t *testing.T) {
	for _, test := range []struct {
		in   string
		want string
	}{
		{"sni=Synthetic-Site.INFO and syntheticsite.COM", "sni=<domain:synthetic-site.info> and <domain:syntheticsite.com>"},
		{"fetch synthetic-site.com/path/page.html failed", "fetch <domain:synthetic-site.com>/path/page.html failed"},
		{"open synthetic-site.org/ and synthetic-site.net/@synthetic", "open <domain:synthetic-site.org>/ and <domain:synthetic-site.net>/@synthetic"},
		{"dial tcp/synthetic-site.com:443 then udp/synthetic-site.net", "dial tcp/<domain:synthetic-site.com>:443 then udp/<domain:synthetic-site.net>"},
		{"route /synthetic-site.com:8443", "route /<domain:synthetic-site.com>:8443"},
		{`err "lookup\tsynthetic-site.com\nretry synthetic-b.dev\x1bsynthetic-c.app"`, `err "lookup\t<domain:synthetic-site.com>\nretry <domain:synthetic-b.dev>\x1b<domain:synthetic-c.app>"`},
		{"synthetic-site.com-failed and synthetic-site.org_timeout", "<domain:synthetic-site.com>-failed and <domain:synthetic-site.org>_timeout"},
		{"-synthetic-site.com and synthetic-site.net-", "-<domain:synthetic-site.com> and <domain:synthetic-site.net>-"},
		{"lookup bücher-synthetic.de failed", "lookup <domain:bücher-synthetic.de> failed"},
		{"quoted “synthetic-site.com” here", "quoted “<domain:synthetic-site.com>” here"},
		{"see README.md and main.py, then run build.sh", "see <domain:readme.md> and <domain:main.py>, then run <domain:build.sh>"},
		{"clip.mov notes.zip main.cc Main.java app.pid", "<domain:clip.mov> <domain:notes.zip> <domain:main.cc> <domain:main.java> <domain:app.pid>"},
		{"dlopen libgojni.so failed", "dlopen <domain:libgojni.so> failed"},
	} {
		got := string(ScrubLogDomainsFunc([]byte(test.in), DefaultLogDomainSettings(), testingDomainToken))
		if got != test.want {
			t.Errorf("%q\n got %q\nwant %q", test.in, got, test.want)
		}
	}
}

// The domain scan's work is linear in the length of the text, whatever the
// text holds: a name before a "/" reads at most a bounded part of the path
// after it, and each other rule reads a few bytes around the name.
func TestScrubLogDomainsWorkIsLinear(t *testing.T) {
	const length = 64 * 1024
	repeat := func(unit string) []byte {
		return bytes.Repeat([]byte(unit), length/len(unit)+1)[:length]
	}
	for _, unit := range []string{
		"a.co/",
		"a.co/*",
		"a.co/" + strings.Repeat("x", 200) + " ",
		"synthetic-site.com-x ",
		`\ta.co`,
		"tcp/a.co:1 ",
		"a.",
		"x",
		"ü.de ",
		"README.md ",
		"synthetic-site.com/x.Y ",
		"a" + strings.Repeat(".a", 200) + " ",
	} {
		line := repeat(unit)
		_, work := scanLogDomains(line, DefaultLogDomainSettings(), testingDomainToken)
		if limit := 64 * len(line); limit < work {
			t.Errorf("%q: a scan of %d bytes did %d work, more than %d", unit, len(line), work, limit)
		}
	}
}

// A line without a domain costs no allocation, however many names it holds
// that are not domains, such as a glog line's file name, versions and Go
// identifiers. A line used to allocate for every word with a dot in it.
func TestScrubLogDomainsAllocatesNothingForALineWithoutADomain(t *testing.T) {
	line := []byte("I1208 23:58:26.831869 376 transport.go:1692] [c]window 1.5s v1.2.3 http.Client glog.Infof urnetwork.INFO myrouter.local 203.0.113.5:443\n")
	settings := DefaultLogDomainSettings()
	allocs := testing.AllocsPerRun(100, func() {
		ScrubLogDomainsFunc(line, settings, testingDomainToken)
	})
	if allocs != 0 {
		t.Fatalf("a line without a domain allocated %.1f times", allocs)
	}
}

// Every label the scan keeps without the suffix lookup is no top-level
// domain: the suffix list holds none of the default file extensions and none
// of the special-use labels, so skipping the lookup masks no less.
func TestLogDomainLabelsKeptWithoutTheLookupAreNoTopLevelDomain(t *testing.T) {
	labels := append([]string{}, DefaultLogDomainSettings().FileExtensions...)
	labels = append(labels, logDomainSpecialUseLabels...)
	for _, label := range labels {
		suffix, icann := publicsuffix.PublicSuffix("synthetic." + label)
		if icann || strings.Contains(suffix, ".") {
			t.Errorf("%q is a top-level domain (suffix %q)", label, suffix)
		}
	}
}
