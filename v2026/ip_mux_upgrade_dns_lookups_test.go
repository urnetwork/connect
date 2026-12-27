package connect

// The mux's dns lookup log (ip_mux_upgrade_dns_lookups.go): the per-epoch cap
// and time order of a batch, one epoch's batching on a fake clock, a lookup for
// every way the mux answers a query (the resolver, its cache, a preset's
// block, URnetwork's blocker, a forwarded response, the TCP path, the locally
// served zone) and for a query it gives up on, and that nothing is recorded
// while no callback is registered. The DoH servers are the synthetic preset
// resolver of ip_mux_upgrade_preset_test.go; nothing touches the network.

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Collects the batches a lookup callback receives.
type testDnsLookupCollector struct {
	stateLock sync.Mutex
	batches   [][]*DnsLookup
}

func (self *testDnsLookupCollector) callback(lookups []*DnsLookup) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	// the slice is the callback's for the call only; the lookups may be kept
	self.batches = append(self.batches, slices.Clone(lookups))
}

func (self *testDnsLookupCollector) batchCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.batches)
}

func (self *testDnsLookupCollector) lookups() []*DnsLookup {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var lookups []*DnsLookup
	for _, batch := range self.batches {
		lookups = append(lookups, batch...)
	}
	return lookups
}

// The lookups of name, in the order they were handed over.
func (self *testDnsLookupCollector) lookupsOf(name string) []*DnsLookup {
	var lookups []*DnsLookup
	for _, lookup := range self.lookups() {
		if lookup.Name == name {
			lookups = append(lookups, lookup)
		}
	}
	return lookups
}

// Waits for the count-th lookup of name and returns it.
func (self *testDnsLookupCollector) await(t *testing.T, name string, count int) *DnsLookup {
	t.Helper()
	if !waitForCondition(20*time.Second, func() bool {
		return count <= len(self.lookupsOf(name))
	}) {
		t.Fatalf("lookup %d of %s was never handed over: %v", count, name, self.lookupsOf(name))
	}
	return self.lookupsOf(name)[count-1]
}

// One epoch's batch keeps at most the cap, the oldest first, in time order,
// with each lookup's latency from its arrival; the rest are dropped and
// counted, never carried into the next epoch.
func TestDnsLookupLogCapsEachEpochInTimeOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		dnsLookups := newDnsLookupLog(ctx, func() (time.Duration, int) { return time.Second, 3 }, NewNoopLogger())
		collector := &testDnsLookupCollector{}
		dnsLookups.addCallback(collector.callback)

		start := time.Now()
		for i := range 5 {
			dnsLookups.add(&DnsLookup{
				Name:        fmt.Sprintf("name-%d.example", i),
				arrivalTime: time.Now().Add(-time.Duration(i+1) * time.Millisecond),
			})
			time.Sleep(10 * time.Millisecond)
		}
		dropped := func() int {
			dnsLookups.stateLock.Lock()
			defer dnsLookups.stateLock.Unlock()
			return dnsLookups.droppedCount
		}()
		if dropped != 2 {
			t.Fatalf("dropped = %d, expected the 2 past the cap", dropped)
		}

		time.Sleep(time.Second)
		synctest.Wait()
		if collector.batchCount() != 1 {
			t.Fatalf("batches = %d, expected one epoch's", collector.batchCount())
		}
		lookups := collector.lookups()
		names := []string{}
		for _, lookup := range lookups {
			names = append(names, lookup.Name)
		}
		if !slices.Equal(names, []string{"name-0.example", "name-1.example", "name-2.example"}) {
			t.Fatalf("batch = %v, expected the oldest three", names)
		}
		for i, lookup := range lookups {
			if lookup.Time.Sub(start) != time.Duration(i)*10*time.Millisecond {
				t.Fatalf("lookup %d at %v, expected its add time", i, lookup.Time.Sub(start))
			}
			if 0 < i && lookup.Time.Before(lookups[i-1].Time) {
				t.Fatalf("lookup %d is older than the lookup before it", i)
			}
			if lookup.Latency != time.Duration(i+1)*time.Millisecond {
				t.Fatalf("lookup %d latency = %v, expected %v", i, lookup.Latency, time.Duration(i+1)*time.Millisecond)
			}
		}

		// the next epoch starts empty: the dropped lookups are gone, and the
		// count was reported with its flush
		if dropped := func() int {
			dnsLookups.stateLock.Lock()
			defer dnsLookups.stateLock.Unlock()
			return dnsLookups.droppedCount
		}(); dropped != 0 {
			t.Fatalf("dropped count = %d after the flush", dropped)
		}
		dnsLookups.add(&DnsLookup{Name: "later.example"})
		time.Sleep(time.Second)
		synctest.Wait()
		if collector.batchCount() != 2 || collector.lookups()[3].Name != "later.example" {
			t.Fatalf("the next epoch's batch = %v", collector.lookups())
		}
	})
}

// The flush worker hands a batch over one epoch after its first lookup, and
// parks while nothing is pending: an idle log hands nothing over, ever.
func TestDnsLookupLogFlushesOneEpochAfterTheFirstLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		dnsLookups := newDnsLookupLog(ctx, func() (time.Duration, int) { return time.Second, 1024 }, NewNoopLogger())
		collector := &testDnsLookupCollector{}
		dnsLookups.addCallback(collector.callback)

		time.Sleep(time.Minute)
		synctest.Wait()
		if collector.batchCount() != 0 {
			t.Fatal("an idle log handed a batch over")
		}

		dnsLookups.add(&DnsLookup{Name: "first.example"})
		time.Sleep(500 * time.Millisecond)
		dnsLookups.add(&DnsLookup{Name: "second.example"})
		time.Sleep(499 * time.Millisecond)
		synctest.Wait()
		if collector.batchCount() != 0 {
			t.Fatal("the batch went out before its epoch ended")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if collector.batchCount() != 1 || len(collector.lookups()) != 2 {
			t.Fatalf("batches = %d with %d lookups, expected one with both", collector.batchCount(), len(collector.lookups()))
		}
	})
}

// A forwarded response is summarized off the packet path: its code, answer
// count, address records and SVCB/HTTPS hints, and a block; the DoH url is
// cut to its host, so a personal id in its path never reaches the lookup.
func TestDnsLookupSummarizesAForwardedResponse(t *testing.T) {
	response := testingDohPolicyWire(t, testingDnsClientQuery(t, "fwd.example.", dnsmessage.TypeA, 0x1201, false), testingDohNoError(-1, netip.MustParseAddr("203.0.113.90"), netip.MustParseAddr("203.0.113.91")))
	lookup := &DnsLookup{
		Name:      "fwd.example",
		Type:      dnsmessage.TypeA,
		Answered:  true,
		serverUrl: "https://dns.example/personal-id-1234/dns-query",
		response:  response,
	}
	lookup.summarize()
	if lookup.Rcode != dnsmessage.RCodeSuccess || lookup.AnswerCount != 2 ||
		!slices.Equal(lookup.Addrs, []netip.Addr{netip.MustParseAddr("203.0.113.90"), netip.MustParseAddr("203.0.113.91")}) {
		t.Fatalf("summary = %v %d %v", lookup.Rcode, lookup.AnswerCount, lookup.Addrs)
	}
	if lookup.Server != "dns.example" || lookup.response != nil || lookup.serverUrl != "" {
		t.Fatalf("server = %q, retained response %t, retained url %q", lookup.Server, lookup.response != nil, lookup.serverUrl)
	}

	blocked := &DnsLookup{
		Type:     dnsTypeHttps,
		Answered: true,
		response: testingDohPolicyWire(t, testingDnsClientQuery(t, "blocked.example.", dnsTypeHttps, 0x1202, false), testingDohNxdomain(17)),
	}
	blocked.summarize()
	if blocked.Rcode != dnsmessage.RCodeNameError || !blocked.Blocked || blocked.AnswerCount != 0 {
		t.Fatalf("blocked summary = %v blocked=%t answers=%d", blocked.Rcode, blocked.Blocked, blocked.AnswerCount)
	}
}

// The mnemonics a lookup row shows.
func TestDnsLookupTypeAndRcodeNames(t *testing.T) {
	types := []struct {
		qType dnsmessage.Type
		name  string
	}{
		{qType: dnsmessage.TypeA, name: "A"},
		{qType: dnsmessage.TypeAAAA, name: "AAAA"},
		{qType: dnsTypeHttps, name: "HTTPS"},
		{qType: dnsTypeSvcb, name: "SVCB"},
		{qType: dnsmessage.TypeTXT, name: "TXT"},
		{qType: dnsmessage.Type(4321), name: "TYPE4321"},
	}
	for _, c := range types {
		lookup := &DnsLookup{Type: c.qType}
		if name := lookup.TypeName(); name != c.name {
			t.Errorf("TypeName(%d) = %q, expected %q", c.qType, name, c.name)
		}
	}
	rcodes := []struct {
		answered bool
		rcode    dnsmessage.RCode
		name     string
	}{
		{answered: true, rcode: dnsmessage.RCodeSuccess, name: "NOERROR"},
		{answered: true, rcode: dnsmessage.RCodeNameError, name: "NXDOMAIN"},
		{answered: true, rcode: dnsmessage.RCodeServerFailure, name: "SERVFAIL"},
		{answered: true, rcode: dnsmessage.RCodeRefused, name: "REFUSED"},
		{answered: true, rcode: dnsmessage.RCode(11), name: "RCODE11"},
		{answered: false, rcode: dnsmessage.RCodeSuccess, name: ""},
	}
	for _, c := range rcodes {
		lookup := &DnsLookup{Answered: c.answered, Rcode: c.rcode}
		if name := lookup.RcodeName(); name != c.name {
			t.Errorf("RcodeName(%t, %d) = %q, expected %q", c.answered, c.rcode, name, c.name)
		}
	}
}

// Every way the mux answers a query is one lookup with its result and its
// source: a resolution by the selected resolver, naming its DoH server; the
// same name again from its cache; a preset's sink and extended-error blocks; a
// plain miss; URnetwork's blocker; a forwarded block; the TCP path; and the
// locally served resolver.arpa zone. Queries sent one after another are handed
// over in that order.
func TestUpgradeMuxDnsLookupsRecordEachAnswerAndItsSource(t *testing.T) {
	mux, rec := newTestPresetMux(t, func(settings *UpgradeMuxSettings) {
		// hand each lookup over as soon as the flush worker wakes
		settings.Dns.LookupEpoch = 0
	})
	resolver := newTestPresetResolver(t, func(host string, question dnsmessage.Question) (testingDohPolicyAnswer, bool) {
		switch strings.TrimSuffix(question.Name.String(), ".") {
		case "zero.example", "zerotcp.example":
			return testingDohNoError(-1, netip.IPv4Unspecified()), true
		case "ede17.example", "ede17https.example":
			return testingDohNxdomain(17), true
		case "nxdomain.example":
			return testingDohNxdomain(-1), true
		default:
			return testingDohNoError(-1, netip.MustParseAddr("203.0.113.83")), true
		}
	})
	resolver.installPrimary(mux)
	mux.SetBlocker(blockerTestNew([]string{"blocker.example"}, nil, nil))
	collector := &testDnsLookupCollector{}
	mux.AddDnsLookupCallback(collector.callback)

	expect := func(lookup *DnsLookup, answered bool, rcode dnsmessage.RCode, source string, blocked bool, addrs ...netip.Addr) {
		t.Helper()
		if lookup.Answered != answered || lookup.Rcode != rcode || lookup.Source != source || lookup.Blocked != blocked {
			t.Fatalf("%s %s: answered=%t rcode=%v source=%q blocked=%t, expected %t %v %q %t",
				lookup.Name, lookup.TypeName(), lookup.Answered, lookup.Rcode, lookup.Source, lookup.Blocked, answered, rcode, source, blocked)
		}
		if !slices.Equal(lookup.Addrs, addrs) {
			t.Fatalf("%s %s: addrs = %v, expected %v", lookup.Name, lookup.TypeName(), lookup.Addrs, addrs)
		}
		if lookup.Time.IsZero() || lookup.Latency < 0 {
			t.Fatalf("%s %s: time %v latency %v", lookup.Name, lookup.TypeName(), lookup.Time, lookup.Latency)
		}
	}

	testPresetQuery(t, mux, rec, "real.example", dnsmessage.TypeA, 0x0c01)
	fresh := collector.await(t, "real.example", 1)
	expect(fresh, true, dnsmessage.RCodeSuccess, DnsLookupSourceResolver, false, netip.MustParseAddr("203.0.113.83"))
	if fresh.Cached || fresh.Stale || fresh.Server != "192.0.2.91" || fresh.TypeName() != "A" {
		t.Fatalf("fresh answer: cached=%t stale=%t server=%q type=%s", fresh.Cached, fresh.Stale, fresh.Server, fresh.TypeName())
	}

	testPresetQuery(t, mux, rec, "real.example", dnsmessage.TypeA, 0x0c02)
	cached := collector.await(t, "real.example", 2)
	expect(cached, true, dnsmessage.RCodeSuccess, DnsLookupSourceResolver, false, netip.MustParseAddr("203.0.113.83"))
	if !cached.Cached || cached.Server != "" {
		t.Fatalf("cached answer: cached=%t server=%q", cached.Cached, cached.Server)
	}

	testPresetQuery(t, mux, rec, "zero.example", dnsmessage.TypeA, 0x0c03)
	expect(collector.await(t, "zero.example", 1), true, dnsmessage.RCodeSuccess, DnsLookupSourceResolver, true, netip.IPv4Unspecified())

	// the filter's NXDOMAIN reaches the client as NODATA, and is a block
	testPresetQuery(t, mux, rec, "ede17.example", dnsmessage.TypeA, 0x0c04)
	expect(collector.await(t, "ede17.example", 1), true, dnsmessage.RCodeSuccess, DnsLookupSourceResolver, true)

	testPresetQuery(t, mux, rec, "nxdomain.example", dnsmessage.TypeA, 0x0c05)
	expect(collector.await(t, "nxdomain.example", 1), true, dnsmessage.RCodeSuccess, DnsLookupSourceResolver, false)

	testPresetQuery(t, mux, rec, "blocker.example", dnsmessage.TypeA, 0x0c06)
	expect(collector.await(t, "blocker.example", 1), true, dnsmessage.RCodeSuccess, DnsLookupSourceBlocker, true, netip.IPv4Unspecified())

	testPresetQuery(t, mux, rec, "ede17https.example", dnsTypeHttps, 0x0c07)
	forwarded := collector.await(t, "ede17https.example", 1)
	expect(forwarded, true, dnsmessage.RCodeNameError, DnsLookupSourceResolver, true)
	if forwarded.TypeName() != "HTTPS" || forwarded.response != nil {
		t.Fatalf("forwarded lookup type %s, retained response %t", forwarded.TypeName(), forwarded.response != nil)
	}

	mux.resolveDnsTcpQuery(testingDnsClientQuery(t, "zerotcp.example.", dnsmessage.TypeA, 0x0c08, false))
	tcp := collector.await(t, "zerotcp.example", 1)
	expect(tcp, true, dnsmessage.RCodeSuccess, DnsLookupSourceResolver, true, netip.IPv4Unspecified())
	if tcp.AnswerCount != 1 {
		t.Fatalf("tcp answer count = %d", tcp.AnswerCount)
	}

	testPresetQuery(t, mux, rec, "_dns.resolver.arpa", dnsTypeSvcb, 0x0c09)
	expect(collector.await(t, "_dns.resolver.arpa", 1), true, dnsmessage.RCodeSuccess, DnsLookupSourceLocal, false)

	// handed over in the order the queries were answered, and the latency of
	// each is the time from its arrival to its answer
	lookups := collector.lookups()
	order := []string{}
	for i, lookup := range lookups {
		order = append(order, lookup.Name)
		if 0 < i && lookup.Time.Before(lookups[i-1].Time) {
			t.Fatalf("lookup %d (%s) is older than the lookup before it", i, lookup.Name)
		}
	}
	expectedOrder := []string{
		"real.example", "real.example", "zero.example", "ede17.example", "nxdomain.example",
		"blocker.example", "ede17https.example", "zerotcp.example", "_dns.resolver.arpa",
	}
	if !slices.Equal(order, expectedOrder) {
		t.Fatalf("lookups = %v, expected %v", order, expectedOrder)
	}
}

// A question the resolver cannot answer is recorded when the mux gives up on
// it: a lookup with no response and no source, after its query's wait.
func TestUpgradeMuxDnsLookupsRecordAGiveUp(t *testing.T) {
	mux, rec := newTestPresetMux(t, func(settings *UpgradeMuxSettings) {
		settings.Dns.LookupEpoch = 0
		settings.Dns.ResolveTimeout = 300 * time.Millisecond
		settings.Dns.RetryBackoffs = nil
	})
	resolver := newTestPresetResolver(t, func(host string, question dnsmessage.Question) (testingDohPolicyAnswer, bool) {
		// every request fails
		return testingDohPolicyAnswer{}, false
	})
	resolver.installPrimary(mux)
	collector := &testDnsLookupCollector{}
	mux.AddDnsLookupCallback(collector.callback)

	if reply := testPresetQuery(t, mux, rec, "down.example", dnsmessage.TypeA, 0x0c11); reply != nil {
		t.Fatalf("a failing resolver was answered: %x", reply)
	}
	lookup := collector.await(t, "down.example", 1)
	if lookup.Answered || lookup.Source != "" || lookup.Blocked || 0 < len(lookup.Addrs) || lookup.RcodeName() != "" {
		t.Fatalf("give-up lookup: answered=%t source=%q blocked=%t addrs=%v rcode=%q", lookup.Answered, lookup.Source, lookup.Blocked, lookup.Addrs, lookup.RcodeName())
	}
	if lookup.Latency <= 0 {
		t.Fatalf("give-up latency = %v, expected the wait", lookup.Latency)
	}
}

// With no callback registered the mux records nothing: no lookup is queued,
// and none is handed over to a callback added later. Removing the last
// callback stops the recording again.
func TestUpgradeMuxDnsLookupsOffWithoutACallback(t *testing.T) {
	mux, rec := newTestPresetMux(t, func(settings *UpgradeMuxSettings) {
		settings.Dns.LookupEpoch = 0
	})
	newTestPresetResolver(t, nil).installPrimary(mux)
	mux.SetBlocker(blockerTestNew([]string{"blocker.example"}, nil, nil))
	pending := func() int {
		mux.dnsLookups.stateLock.Lock()
		defer mux.dnsLookups.stateLock.Unlock()
		return len(mux.dnsLookups.pendingLookups) + mux.dnsLookups.droppedCount
	}

	testPresetQuery(t, mux, rec, "quiet.example", dnsmessage.TypeA, 0x0c21)
	testPresetQuery(t, mux, rec, "blocker.example", dnsmessage.TypeA, 0x0c22)
	if mux.dnsLookups.enabled() || pending() != 0 {
		t.Fatalf("recorded without a callback: enabled=%t pending=%d", mux.dnsLookups.enabled(), pending())
	}

	collector := &testDnsLookupCollector{}
	remove := mux.AddDnsLookupCallback(collector.callback)
	testPresetQuery(t, mux, rec, "watched.example", dnsmessage.TypeA, 0x0c23)
	collector.await(t, "watched.example", 1)
	if names := len(collector.lookups()); names != 1 {
		t.Fatalf("a callback added later got %d lookups, expected only the one made after it", names)
	}

	remove()
	// a second removal is harmless
	remove()
	testPresetQuery(t, mux, rec, "after.example", dnsmessage.TypeA, 0x0c24)
	if mux.dnsLookups.enabled() || pending() != 0 || len(collector.lookupsOf("after.example")) != 0 {
		t.Fatalf("recorded after the last callback was removed: pending=%d", pending())
	}
}
