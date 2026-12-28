package connect

// A split tunnel bypass, as if URnetwork were off (owner, 2026-12-21; sdk
// SPLIT-TUNNEL.md decisions 1 and 2). The root cause these pin: a name a host
// bypass rule decides was resolved by the tunnel's resolver, the exit's view
// of it, so the local connection the rule sends out could go to a far node;
// and while the kill switch held traffic with no window the device dropped
// every packet, so a bypassed host could not go out at all. The leak tests
// pin the other side: a tunnelled name never resolves natively, a tunnelled
// destination never leaves while held, and a block wins over a bypass.
//
// The native resolver is a fake that records each name it is asked; addresses
// are RFC 5737 and RFC 3849, names .example.

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A native resolver that answers from a table and records every name asked.
type testingNativeResolver struct {
	stateLock sync.Mutex
	asked     []string
	addrs     map[string][]netip.Addr
	failing   map[string]error
}

func newTestingNativeResolver() *testingNativeResolver {
	return &testingNativeResolver{
		addrs: map[string][]netip.Addr{
			"bypass.example":     {netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("2001:db8::10")},
			"www.bypass.example": {netip.MustParseAddr("192.0.2.11")},
			"blocked.example":    {netip.MustParseAddr("192.0.2.12")},
			"tunnel.example":     {netip.MustParseAddr("192.0.2.13")},
		},
		failing: map[string]error{},
	}
}

func (self *testingNativeResolver) lookup(ctx context.Context, network string, host string) ([]netip.Addr, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.asked = append(self.asked, host)
	if err, ok := self.failing[host]; ok {
		return nil, err
	}
	addrs, ok := self.addrs[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	var family []netip.Addr
	for _, addr := range addrs {
		if (network == "ip4") == addr.Is4() {
			family = append(family, addr)
		}
	}
	return family, nil
}

func (self *testingNativeResolver) askedNames() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.asked)
}

// bypass.example and its subdomains bypass; blocked.example bypasses but a
// block rule also matches it; 198.51.100.0/24 bypasses by address.
func testingSplitBypassOverrides() []*BlockActionOverride {
	return []*BlockActionOverride{
		{
			OverrideId:    NewId(),
			Hosts:         []string{"**.bypass.example", "blocked.example", "198.51.100.0/24"},
			BlockOverride: &BlockOverride{Block: false},
			RouteOverride: &RouteOverride{Local: true},
		},
		{
			OverrideId:    NewId(),
			Hosts:         []string{"blocked.example"},
			BlockOverride: &BlockOverride{Block: true},
		},
		{
			OverrideId:    NewId(),
			Hosts:         []string{"pinned.example"},
			RouteOverride: &RouteOverride{Pin: true},
		},
	}
}

func testingSplitBypass(t *testing.T, resolver *testingNativeResolver) *SplitBypass {
	t.Helper()
	settings := DefaultSplitBypassSettings()
	settings.NativeLookup = resolver.lookup
	splitBypass := NewSplitBypass(context.Background(), settings)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := splitBypass.CloseAndWait(ctx); err != nil {
			t.Errorf("the native lookups did not end: %v", err)
		}
	})
	splitBypass.SetBlockActionOverrides(testingSplitBypassOverrides())
	return splitBypass
}

// A mux whose tunnel resolver never answers, so a query that reaches it stays
// in flight, observable (UpgradeMux.inflight), and sends nothing back.
func testingSplitBypassMux(t *testing.T, splitBypass *SplitBypass) (*UpgradeMux, *ipMuxRecorder) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rec := &ipMuxRecorder{}
	settings := DefaultUpgradeMuxSettings()
	settings.Dns.Resolver = &DnsResolverSettings{
		EnableRemoteDoh:   true,
		RemoteDohUrlsIpv4: []string{"https://203.0.113.53/dns-query"},
	}
	settings.Dns.Fallback = nil
	settings.Dns.ResolveTimeout = 30 * time.Second
	mux, err := NewUpgradeMux(ctx, TransferPath{}, protocol.ProvideMode_Network, 0, rec.receive, settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mux.Close)
	mux.SetUpstream(rec.upstream)
	mux.SetSplitBypass(splitBypass)
	return mux, rec
}

func testingMuxInflight(mux *UpgradeMux, recordType string, domain string) bool {
	mux.inflightLock.Lock()
	defer mux.inflightLock.Unlock()
	_, ok := mux.inflight[NewDohKey(recordType, domain)]
	return ok
}

// The answer records of a reply the mux delivered.
func testingDnsReplyAddrs(t *testing.T, packet []byte) (dnsmessage.Header, []netip.Addr, []uint32) {
	t.Helper()
	header, _, answers := parseDnsBlockedReply(t, packet)
	var addrs []netip.Addr
	var ttls []uint32
	for _, answer := range answers {
		switch body := answer.Body.(type) {
		case *dnsmessage.AResource:
			addrs = append(addrs, netip.AddrFrom4(body.A))
		case *dnsmessage.AAAAResource:
			addrs = append(addrs, netip.AddrFrom16(body.AAAA))
		}
		ttls = append(ttls, answer.Header.TTL)
	}
	return header, addrs, ttls
}

func TestSplitBypassNameResolvesNativelyNeverThroughTheTunnel(t *testing.T) {
	resolver := newTestingNativeResolver()
	splitBypass := testingSplitBypass(t, resolver)
	mux, rec := testingSplitBypassMux(t, splitBypass)
	// the blocker lists the bypassed name: a bypass is as if URnetwork were
	// off, so the blocker does not answer it (phase 1's reading, pending the
	// owner)
	mux.SetBlocker(blockerTestNew([]string{"bypass.example"}, nil, nil))

	lookups := make(chan *DnsLookup, 16)
	removeCallback := mux.AddDnsLookupCallback(func(batch []*DnsLookup) {
		for _, lookup := range batch {
			lookups <- lookup
		}
	})
	defer removeCallback()

	cases := []struct {
		ipVersion int
		qType     dnsmessage.Type
		want      netip.Addr
	}{
		{ipVersion: 4, qType: dnsmessage.TypeA, want: netip.MustParseAddr("192.0.2.10")},
		{ipVersion: 6, qType: dnsmessage.TypeAAAA, want: netip.MustParseAddr("2001:db8::10")},
	}
	for i, c := range cases {
		id := uint16(0x5100 + i)
		if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, dnsQueryPacketTypedVersion(t, c.ipVersion, "Bypass.Example.", c.qType, id), 0) {
			t.Fatalf("%v query not claimed", c.qType)
		}
		// answered ahead of the tunnel's resolver: no flight was started
		if testingMuxInflight(mux, c.qType.String(), "bypass.example") {
			t.Fatalf("%v: the bypassed name reached the tunnel's resolver", c.qType)
		}
		if !waitForCondition(5*time.Second, func() bool {
			_, received := rec.counts()
			return i+1 <= received
		}) {
			t.Fatalf("%v: no native answer", c.qType)
		}
		header, addrs, ttls := testingDnsReplyAddrs(t, rec.receivedPackets()[i])
		if header.ID != id || header.RCode != dnsmessage.RCodeSuccess || !slices.Equal(addrs, []netip.Addr{c.want}) {
			t.Fatalf("%v answer = %+v %v, want %v", c.qType, header, addrs, c.want)
		}
		if ttls[0] != DefaultSplitBypassSettings().NativeAnswerTtl {
			t.Fatalf("%v answer ttl %d", c.qType, ttls[0])
		}
		// named for the multi client's local route
		if names := mux.ServerNames(c.want.String()); !slices.Contains(names, "bypass.example") {
			t.Fatalf("%v: the reverse index names %v", c.qType, names)
		}
	}
	if asked := resolver.askedNames(); !slices.Equal(asked, []string{"bypass.example", "bypass.example"}) {
		t.Fatalf("the native resolver was asked %v", asked)
	}
	if sent, _ := rec.counts(); sent != 0 {
		t.Fatalf("%d packets went up the tunnel", sent)
	}
	for range cases {
		select {
		case lookup := <-lookups:
			if lookup.Source != DnsLookupSourceNative || !lookup.Answered || len(lookup.Addrs) != 1 {
				t.Fatalf("lookup = %+v, want a native answer", lookup)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no lookup recorded")
		}
	}

	// another record type answers empty: the tunnel's answer would carry the
	// exit's address hints, and the platform resolver has none
	if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, dnsQueryPacketTyped(t, "www.bypass.example.", dnsTypeHttps, 0x5200), 0) {
		t.Fatal("HTTPS query not claimed")
	}
	if testingMuxInflight(mux, dnsTypeHttps.String(), "www.bypass.example") {
		t.Fatal("the bypassed name's HTTPS query reached the tunnel's resolver")
	}
	if !waitForCondition(5*time.Second, func() bool {
		_, received := rec.counts()
		return 3 <= received
	}) {
		t.Fatal("no answer to the HTTPS query")
	}
	if header, addrs, _ := testingDnsReplyAddrs(t, rec.receivedPackets()[2]); header.RCode != dnsmessage.RCodeSuccess || len(addrs) != 0 {
		t.Fatalf("HTTPS answer = %+v %v, want empty NOERROR", header, addrs)
	}
	if asked := resolver.askedNames(); len(asked) != 2 {
		t.Fatalf("the native resolver was asked %v for an HTTPS query", asked)
	}
}

// The leak side: a name no bypass decides, a name a block rule also matches,
// and a pinned name never reach the native resolver; they go to the tunnel's.
func TestSplitBypassTunnelledNameNeverResolvesNatively(t *testing.T) {
	resolver := newTestingNativeResolver()
	splitBypass := testingSplitBypass(t, resolver)
	mux, rec := testingSplitBypassMux(t, splitBypass)

	for i, name := range []string{"tunnel.example", "blocked.example", "pinned.example", "bypass.example.other.example"} {
		if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, dnsQueryPacketTyped(t, name+".", dnsmessage.TypeA, uint16(0x5300+i)), 0) {
			t.Fatalf("%s query not claimed", name)
		}
		if !testingMuxInflight(mux, "A", name) {
			t.Fatalf("%s did not go to the tunnel's resolver", name)
		}
	}
	if asked := resolver.askedNames(); len(asked) != 0 {
		t.Fatalf("tunnelled names were resolved natively: %v", asked)
	}
	if _, received := rec.counts(); received != 0 {
		t.Fatalf("%d answers came from somewhere other than the tunnel", received)
	}

	// with no rule that routes locally, nothing resolves natively
	splitBypass.SetBlockActionOverrides(nil)
	if splitBypass.ResolvesNatively("bypass.example") || splitBypass.HasBypass() {
		t.Fatal("the rules are gone and a name still resolves natively")
	}
}

// Over TCP (the truncation fallback) a bypassed name resolves natively too.
func TestSplitBypassTcpQueryResolvesNatively(t *testing.T) {
	resolver := newTestingNativeResolver()
	splitBypass := testingSplitBypass(t, resolver)
	mux, _ := testingSplitBypassMux(t, splitBypass)

	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 0x5400, RecursionDesired: true})
	if err := builder.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := builder.Question(dnsmessage.Question{Name: dnsmessage.MustNewName("bypass.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}); err != nil {
		t.Fatal(err)
	}
	query, err := builder.Finish()
	if err != nil {
		t.Fatal(err)
	}
	response := mux.resolveDnsTcpQuery(query)
	var parser dnsmessage.Parser
	header, err := parser.Start(response)
	if err != nil || header.ID != 0x5400 || header.RCode != dnsmessage.RCodeSuccess {
		t.Fatalf("tcp answer header = %+v, %v", header, err)
	}
	if err := parser.SkipAllQuestions(); err != nil {
		t.Fatal(err)
	}
	answers, err := parser.AllAnswers()
	if err != nil || len(answers) != 1 {
		t.Fatalf("tcp answers = %v, %v", answers, err)
	}
	if a, ok := answers[0].Body.(*dnsmessage.AResource); !ok || netip.AddrFrom4(a.A) != netip.MustParseAddr("192.0.2.10") {
		t.Fatalf("tcp answer = %v", answers[0].Body)
	}
	if !slices.Contains(mux.ServerNames("192.0.2.10"), "bypass.example") {
		t.Fatal("the tcp answer was not named for the local route")
	}
}

// A native miss answers empty NOERROR, as the tunnel's resolver does, and a
// native failure SERVFAIL: neither falls back to the tunnel.
func TestSplitBypassNativeMissAndFailureNeverFallBackToTheTunnel(t *testing.T) {
	resolver := newTestingNativeResolver()
	resolver.failing["down.bypass.example"] = errors.New("the network is down")
	splitBypass := testingSplitBypass(t, resolver)
	question := func(name string) dnsmessage.Question {
		return dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	}
	response, addrs, rcode := splitBypass.ResolveNatively(context.Background(), 1, question("missing.bypass.example."), "missing.bypass.example")
	if rcode != dnsmessage.RCodeSuccess || len(addrs) != 0 || response == nil {
		t.Fatalf("a miss answered %v %v", rcode, addrs)
	}
	response, addrs, rcode = splitBypass.ResolveNatively(context.Background(), 2, question("down.bypass.example."), "down.bypass.example")
	if rcode != dnsmessage.RCodeServerFailure || len(addrs) != 0 || response == nil {
		t.Fatalf("a failure answered %v %v", rcode, addrs)
	}
}

// The composed path while a window exists: once the mux answers a bypassed
// name natively, the multi client sends the destination out its local nat by
// that name, and never to a provider. Before the answer it knows no name for
// the address, which is then not a bypass.
func TestSplitBypassNativeAnswerRoutesTheDestinationLocally(t *testing.T) {
	resolver := newTestingNativeResolver()
	splitBypass := testingSplitBypass(t, resolver)
	mux, rec := testingSplitBypassMux(t, splitBypass)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	multiClient, _, localDials := newBlockActionTestMultiClient(ctx)
	defer multiClient.Close()
	multiClient.SetServerNameLookup(mux)
	multiClient.SetBlockActionOverrides(testingSplitBypassOverrides())

	destination := netip.MustParseAddr("192.0.2.11")
	decide := func() *blockActionDecision {
		return multiClient.blockActionDecision(
			multiClient.blockActionState.Load(),
			nil,
			false,
			&IpPath{Version: 4, Protocol: IpProtocolTcp, DestinationIp: destination.AsSlice(), DestinationPort: 443},
		)
	}
	if decision := decide(); decision != nil && decision.match != nil && decision.match.routeOverride != nil {
		t.Fatal("an address with no name matched the bypass")
	}

	if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, dnsQueryPacketTyped(t, "www.bypass.example.", dnsmessage.TypeA, 0x5500), 0) {
		t.Fatal("query not claimed")
	}
	if !waitForCondition(5*time.Second, func() bool {
		_, received := rec.counts()
		return 1 <= received
	}) {
		t.Fatal("no native answer")
	}
	decision := decide()
	if decision == nil || decision.match == nil || decision.match.routeOverride == nil || !decision.match.routeOverride.Local {
		t.Fatalf("the natively answered address is not routed locally: %+v", decision)
	}

	syn := MessagePoolCopy(ipOosTcpPacketSequence(&IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.ParseIP("10.0.0.20"),
		SourcePort:      43122,
		DestinationIp:   destination.AsSlice(),
		DestinationPort: 443,
	}, tcpFlagSyn, 1000, nil))
	if !multiClient.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, syn, 0) {
		MessagePoolReturn(syn)
	}
	select {
	case address := <-localDials:
		if address != "192.0.2.11:443" {
			t.Fatalf("the local nat dialed %s", address)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the bypassed destination did not go out the local nat")
	}
	if stats := multiClient.PacketStats(); stats.RemoteEgressPacketCount != 0 {
		t.Fatalf("%d packets went to a provider", stats.RemoteEgressPacketCount)
	}
}

// The held state: with the kill switch holding traffic and no window, only a
// query for a bypassed name is answered, and only a destination a bypass
// decides goes out; everything else, its DNS included, stays held.
func TestSplitBypassHeldLetsOnlyBypassOut(t *testing.T) {
	resolver := newTestingNativeResolver()
	splitBypass := testingSplitBypass(t, resolver)

	var deliverLock sync.Mutex
	var delivered [][]byte
	deliver := func(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
		deliverLock.Lock()
		defer deliverLock.Unlock()
		delivered = append(delivered, append([]byte(nil), packet...))
	}
	deliveredCount := func() int {
		deliverLock.Lock()
		defer deliverLock.Unlock()
		return len(delivered)
	}
	tcpPacket := func(destination string) []byte {
		return ipOosTcpPacketSequence(&IpPath{
			Version:         4,
			Protocol:        IpProtocolTcp,
			SourceIp:        net.ParseIP("10.0.0.20"),
			SourcePort:      43123,
			DestinationIp:   net.ParseIP(destination),
			DestinationPort: 443,
		}, tcpFlagSyn, 1000, nil)
	}

	// tunnelled names stay held: no answer, the native resolver never asked
	for i, name := range []string{"tunnel.example.", "blocked.example.", "pinned.example."} {
		if route := splitBypass.ClassifyHeld(TransferPath{}, protocol.ProvideMode_Network, dnsQueryPacketTyped(t, name, dnsmessage.TypeA, uint16(0x5600+i)), deliver); route != SplitBypassHeldDrop {
			t.Fatalf("%s: route %v, want held", name, route)
		}
	}
	// destinations no bypass decides stay held, the blocked one too
	for _, destination := range []string{"192.0.2.13", "203.0.113.7", "192.0.2.12"} {
		if route := splitBypass.ClassifyHeld(TransferPath{}, protocol.ProvideMode_Network, tcpPacket(destination), deliver); route != SplitBypassHeldDrop {
			t.Fatalf("%s: route %v, want held", destination, route)
		}
	}
	// a bypassed name's address is held until a native answer names it
	if route := splitBypass.ClassifyHeld(TransferPath{}, protocol.ProvideMode_Network, tcpPacket("192.0.2.10"), deliver); route != SplitBypassHeldDrop {
		t.Fatalf("an unnamed address: route %v, want held", route)
	}
	if asked := resolver.askedNames(); len(asked) != 0 {
		t.Fatalf("held names were resolved natively: %v", asked)
	}

	// a bypassed name is answered natively, as from the server asked
	if route := splitBypass.ClassifyHeld(TransferPath{}, protocol.ProvideMode_Network, dnsQueryPacketTyped(t, "bypass.example.", dnsmessage.TypeA, 0x5700), deliver); route != SplitBypassHeldClaimed {
		t.Fatalf("bypassed name: route %v, want claimed", route)
	}
	if !waitForCondition(5*time.Second, func() bool { return 1 <= deliveredCount() }) {
		t.Fatal("no native answer while held")
	}
	deliverLock.Lock()
	answer := delivered[0]
	deliverLock.Unlock()
	answerPath, err := ParseIpPath(answer)
	if err != nil || answerPath.SourcePort != 53 || !answerPath.SourceIp.Equal(net.ParseIP("10.0.0.1")) {
		t.Fatalf("the answer is not from the server asked: %+v %v", answerPath, err)
	}
	if header, addrs, _ := testingDnsReplyAddrs(t, answer); header.ID != 0x5700 || !slices.Equal(addrs, []netip.Addr{netip.MustParseAddr("192.0.2.10")}) {
		t.Fatalf("held answer %+v %v", header, addrs)
	}

	// now its address goes out by the name, and an address rule's too
	for _, destination := range []string{"192.0.2.10", "198.51.100.7"} {
		if route := splitBypass.ClassifyHeld(TransferPath{}, protocol.ProvideMode_Network, tcpPacket(destination), deliver); route != SplitBypassHeldLocal {
			t.Fatalf("%s: route %v, want local", destination, route)
		}
	}
	// still nothing else
	if route := splitBypass.ClassifyHeld(TransferPath{}, protocol.ProvideMode_Network, tcpPacket("192.0.2.13"), deliver); route != SplitBypassHeldDrop {
		t.Fatalf("tunnelled destination after a bypass answer: route %v", route)
	}

	// with the rules gone the held state holds everything again
	splitBypass.SetBlockActionOverrides(nil)
	for _, packet := range [][]byte{tcpPacket("192.0.2.10"), tcpPacket("198.51.100.7"), dnsQueryPacketTyped(t, "bypass.example.", dnsmessage.TypeA, 0x5701)} {
		if route := splitBypass.ClassifyHeld(TransferPath{}, protocol.ProvideMode_Network, packet, deliver); route != SplitBypassHeldDrop {
			t.Fatalf("no rules: route %v, want held", route)
		}
	}
}

// A hosted device's overrides carry no local route (sdk
// connectBlockActionOverrides), and then nothing bypasses: no native DNS and
// no held route, whatever the hosts.
func TestSplitBypassWithoutLocalRouteBypassesNothing(t *testing.T) {
	resolver := newTestingNativeResolver()
	splitBypass := testingSplitBypass(t, resolver)
	splitBypass.SetBlockActionOverrides([]*BlockActionOverride{{
		OverrideId:    NewId(),
		Hosts:         []string{"**.bypass.example", "198.51.100.0/24"},
		BlockOverride: &BlockOverride{Block: false},
		RouteOverride: &RouteOverride{Local: false},
	}})
	if splitBypass.HasBypass() || splitBypass.ResolvesNatively("bypass.example") {
		t.Fatal("a rule with no local route bypasses")
	}
	packet := ipOosTcpPacketSequence(&IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.ParseIP("10.0.0.20"),
		SourcePort:      43124,
		DestinationIp:   net.ParseIP("198.51.100.7"),
		DestinationPort: 443,
	}, tcpFlagSyn, 1000, nil)
	if route := splitBypass.ClassifyHeld(TransferPath{}, protocol.ProvideMode_Network, packet, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}); route != SplitBypassHeldDrop {
		t.Fatalf("route %v, want held", route)
	}
}
