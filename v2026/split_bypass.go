package connect

// split_bypass.go -- a split tunnel bypass, as if URnetwork were off, in the
// two places the rules alone cannot say it (owner, 2026-12-21, sdk
// SPLIT-TUNNEL.md decisions 1 and 2):
//   - native DNS: a name a host bypass rule decides resolves with the device's
//     own resolver, never through the tunnel's. A tunnel-side answer is the
//     exit's view of the name, and can send a local connection to a far node.
//     Tunnelled names keep the tunnel's resolver.
//   - the kill switch holding traffic with no window: what a host bypass
//     decides still leaves from the device's own address, and its names still
//     resolve natively. Everything else stays held, its DNS included.
//
// One SplitBypass per device, for the device's life, given the same overrides
// as the device's multi client (SetBlockActionOverrides). Two paths use it:
//   - the upgrade mux while a window exists (UpgradeMux.SetSplitBypass): it
//     answers a bypassed name natively ahead of the tunnel resolver and puts
//     the addresses in its reverse index, so the multi client's local route
//     matches the destination by name, as before;
//   - the device's send path while the kill switch holds traffic with no
//     window (ClassifyHeld): there is no multi client then, and the device
//     sends what this says is a bypass through its own local nat.
//
// The native resolver is the platform's own (dialResolver), the one the
// device's calls to the operator's services use: the OS resolver on Android
// and Apple, whose lookups from the tunnel's own process leave outside the
// tunnel; the egress-bound in-process resolver on Windows and Linux, which
// asks the physical link's resolvers on sockets that leave outside the
// tunnel. Neither comes back into the tunnel. It answers addresses only, so a
// bypassed name's other record types (HTTPS, SVCB, TXT) answer empty: the
// tunnel's answer would carry the exit's address hints, and the client falls
// back to A and AAAA.
//
// What it cannot do: tell which app asked. A lookup an app makes through the
// system resolver (mDNSResponder, dnscache, systemd-resolved) reaches the
// tunnel's DNS like any other, so only the name decides here. Native DNS for
// the apps a rule takes outside the tunnel is each platform adapter's (sdk
// SPLIT-TUNNEL.md, "The adapter contract for excluded apps' DNS").
//
// A block wins over a bypass, as in the multi client (blockActionMatch.merge):
// a name or destination that a block rule also matches is neither resolved
// natively nor routed locally. A client with no local route (a hosted device,
// MultiClientSettings.NeverRouteLocally) has no SplitBypass.
//
// Safe for concurrent use.

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The device's own resolver: the addresses of one family ("ip4" or "ip6") a
// name has, looked up outside the tunnel. A not-found error
// (net.DNSError.IsNotFound) is an authoritative miss.
type NativeLookupFunction func(ctx context.Context, network string, host string) ([]netip.Addr, error)

type SplitBypassSettings struct {
	// Bounds one native lookup. A lookup still unanswered at the bound is
	// answered SERVFAIL, and the client retries. Sized for a slow cellular
	// resolver; the system resolvers bound their own attempts below it.
	// Non-positive: only the device's lifetime bounds it.
	NativeLookupTimeout time.Duration
	// The TTL (seconds) of a native answer. The platform resolver reports
	// none; short, so a changed record or rule takes effect soon.
	NativeAnswerTtl uint32
	// The most native lookups at once. A query past it is dropped, and the
	// client retries it. Non-positive allows one at a time.
	MaxInflightNativeLookups int
	// The most addresses a native answer carries. Non-positive removes this
	// count cap. Datagram answers also fit the 512-byte wire limit.
	MaxNativeAnswerAddrs int
	// How long an address a native answer gave keeps its name, for the held
	// route to match a bypass by name (ClassifyHeld). Longer than the
	// answer's TTL, since apps keep and reuse addresses past it.
	// Non-positive: an address keeps its name until evicted.
	LearnedNameTtl time.Duration
	// The most addresses that keep a name; the soonest to expire are evicted
	// past it. Sized for the iOS packet tunnel's memory: an entry holds an
	// address and up to four names, about 150 bytes, so 150 KB at most.
	// Non-positive keeps none, so the held route matches only address rules.
	LearnedNameMaxCount int
	// The device's own resolver. Nil uses the platform's (dialResolver).
	NativeLookup NativeLookupFunction
}

func DefaultSplitBypassSettings() *SplitBypassSettings {
	return &SplitBypassSettings{
		NativeLookupTimeout:      10 * time.Second,
		NativeAnswerTtl:          60,
		MaxInflightNativeLookups: 32,
		MaxNativeAnswerAddrs:     16,
		LearnedNameTtl:           30 * time.Minute,
		LearnedNameMaxCount:      1024,
	}
}

// How the device's send path takes one packet while the kill switch holds
// traffic with no window (SplitBypass.ClassifyHeld).
type SplitBypassHeldRoute int

const (
	// held: the device drops it, as it drops every packet in that state
	SplitBypassHeldDrop SplitBypassHeldRoute = iota
	// a host bypass decides the destination: the device sends it through its
	// local nat
	SplitBypassHeldLocal
	// a dns query for a bypassed name: the answer comes through the deliver
	// function given, and the device drops the query packet
	SplitBypassHeldClaimed
)

type SplitBypass struct {
	ctx    context.Context
	cancel context.CancelFunc

	settings     *SplitBypassSettings
	nativeLookup NativeLookupFunction

	// the rules, nil while no rule routes locally
	rules atomic.Pointer[splitBypassRules]

	// one slot per native lookup in flight
	lookupSlots chan struct{}
	lookups     *lifecycleAdmission

	stateLock sync.Mutex
	// the names native answers gave each address
	learnedNames map[netip.Addr]*splitBypassLearned

	nativeLookupCount   atomic.Int64
	nativeRefusedCount  atomic.Int64
	heldLocalCount      atomic.Int64
	heldDnsAnswerCount  atomic.Int64
	heldDropPacketCount atomic.Int64
}

type splitBypassRules struct {
	matcher *blockActionMatcher
}

type splitBypassLearned struct {
	// never changed in place: a new name makes a new slice
	names      []string
	expiration time.Time
}

func NewSplitBypass(ctx context.Context, settings *SplitBypassSettings) *SplitBypass {
	if settings == nil {
		settings = DefaultSplitBypassSettings()
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	nativeLookup := settings.NativeLookup
	if nativeLookup == nil {
		nativeLookup = func(ctx context.Context, network string, host string) ([]netip.Addr, error) {
			return dialResolver(nil).LookupNetIP(ctx, network, host)
		}
	}
	return &SplitBypass{
		ctx:          cancelCtx,
		cancel:       cancel,
		settings:     settings,
		nativeLookup: nativeLookup,
		lookupSlots:  make(chan struct{}, max(1, settings.MaxInflightNativeLookups)),
		lookups:      newLifecycleAdmission(),
		learnedNames: map[netip.Addr]*splitBypassLearned{},
	}
}

// Ends the lookups in flight; their queries go unanswered.
func (self *SplitBypass) Close() {
	self.lookups.close()
	self.cancel()
}

// Close, and waits for the lookups in flight to end.
func (self *SplitBypass) CloseAndWait(ctx context.Context) error {
	self.Close()
	select {
	case <-self.lookups.Done():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Sets the rules: the device's overrides as its multi client has them, so a
// hosted device's (no local route) bypass nothing.
func (self *SplitBypass) SetBlockActionOverrides(overrides []*BlockActionOverride) {
	routesLocally := false
	for _, override := range overrides {
		if override.RouteOverride != nil && override.RouteOverride.Local && 0 < len(override.Hosts) {
			routesLocally = true
			break
		}
	}
	if !routesLocally {
		self.rules.Store(nil)
		return
	}
	self.rules.Store(&splitBypassRules{
		matcher: newBlockActionMatcher(overrides),
	})
}

// Whether a host rule bypasses anything.
func (self *SplitBypass) HasBypass() bool {
	return self.rules.Load() != nil
}

// Whether a name resolves natively: a host bypass decides it, and no block
// rule matches it. The name is as the mux keys it, lower case with no
// trailing dot.
func (self *SplitBypass) ResolvesNatively(domain string) bool {
	rules := self.rules.Load()
	if rules == nil || domain == "" {
		return false
	}
	var names [1]string
	names[0] = domain
	return rules.decide(netip.Addr{}, names[:])
}

// Whether a destination leaves outside the tunnel: a host bypass decides the
// address, or a name a native answer gave it, and no block rule matches. A
// local route applies only to the destination it matches, as in the multi
// client (matchClusterMember).
func (self *SplitBypass) routesLocally(addr netip.Addr) bool {
	rules := self.rules.Load()
	if rules == nil || !addr.IsValid() {
		return false
	}
	return rules.decide(addr.Unmap(), self.learnedNamesFor(addr.Unmap()))
}

// The merge of the overrides that match the address or one of the names,
// as blockActionMatch.merge makes it, without recording what matched: a
// local route, and no block.
func (self *splitBypassRules) decide(addr netip.Addr, names []string) bool {
	var match blockActionMatch
	if addr.IsValid() {
		for _, override := range self.matcher.addrs[addr] {
			match.merge(override)
		}
		for _, blockActionPrefix := range self.matcher.prefixes {
			if blockActionPrefix.prefix.Contains(addr) {
				match.merge(blockActionPrefix.override)
			}
		}
	}
	for _, name := range names {
		lower := strings.ToLower(name)
		for _, override := range self.matcher.exactHosts[lower] {
			match.merge(override)
		}
		for _, wildcardHost := range self.matcher.wildcardHosts {
			if strings.HasSuffix(lower, wildcardHost.dotSuffix) || lower == wildcardHost.base {
				match.merge(wildcardHost.override)
			}
		}
	}
	if match.blockOverride != nil && match.blockOverride.Block {
		return false
	}
	return match.routeOverride != nil && match.routeOverride.Local
}

// Resolves synchronously with the same admission and answer limits as held
// datagrams. No answer is returned on cancellation or refusal.
func (self *SplitBypass) ResolveNatively(ctx context.Context, id uint16, question dnsmessage.Question, domain string) ([]byte, []netip.Addr, dnsmessage.RCode) {
	var response []byte
	var addrs []netip.Addr
	rcode := dnsmessage.RCodeServerFailure
	self.nativeQuery(ctx, nil, nativeQueryDirect, id, question, domain, func(wire []byte, addresses []netip.Addr, code dnsmessage.RCode) {
		response, addrs, rcode = wire, addresses, code
	})
	return response, addrs, rcode
}

// Address questions ask the native resolver. Other types and misses answer
// empty. A lookup failure answers with a server failure.
func (self *SplitBypass) resolveNativeQuery(ctx context.Context, tcp bool, id uint16, question dnsmessage.Question, domain string) ([]byte, []netip.Addr, dnsmessage.RCode) {
	var network string
	switch question.Type {
	case dnsmessage.TypeA:
		network = "ip4"
	case dnsmessage.TypeAAAA:
		network = "ip6"
	default:
		response, _ := buildDnsResponse(id, question, nil, self.settings.NativeAnswerTtl)
		return response, nil, dnsmessage.RCodeSuccess
	}
	if 0 < self.settings.NativeLookupTimeout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, self.settings.NativeLookupTimeout)
		defer cancel()
	}
	self.nativeLookupCount.Add(1)
	resolvedAddrs, err := self.nativeLookup(ctx, network, domain)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			response, _ := buildDnsResponse(id, question, nil, self.settings.NativeAnswerTtl)
			return response, nil, dnsmessage.RCodeSuccess
		}
		response, _ := buildDnsStatusResponse(id, question, dnsmessage.RCodeServerFailure, false)
		return response, nil, dnsmessage.RCodeServerFailure
	}
	limit := len(resolvedAddrs)
	if 0 < self.settings.MaxNativeAnswerAddrs {
		limit = min(limit, self.settings.MaxNativeAnswerAddrs)
	}
	if !tcp {
		// The held path has no stream fallback, even for an extended query.
		const dnsDatagramByteCount = 512
		base, perAddr := dnsResponseSizes(question)
		limit = min(limit, (dnsDatagramByteCount-base)/perAddr)
	}
	addrs := make([]netip.Addr, 0, limit)
	for _, addr := range resolvedAddrs {
		addr = addr.Unmap()
		switch {
		case network == "ip4" && !addr.Is4():
			continue
		case network == "ip6" && !addr.Is6():
			continue
		case addr.IsUnspecified() || !addr.IsValid():
			continue
		}
		if containsAddr(addrs, addr) {
			continue
		}
		addrs = append(addrs, addr)
		if len(addrs) == limit {
			break
		}
	}
	response, err := buildDnsResponse(id, question, addrs, self.settings.NativeAnswerTtl)
	if err != nil {
		response, _ = buildDnsStatusResponse(id, question, dnsmessage.RCodeServerFailure, false)
		return response, nil, dnsmessage.RCodeServerFailure
	}
	return response, addrs, dnsmessage.RCodeSuccess
}

func containsAddr(addrs []netip.Addr, addr netip.Addr) bool {
	for _, a := range addrs {
		if a == addr {
			return true
		}
	}
	return false
}

// ResolveNatively off the caller's goroutine: answer gets the result once it
// is in. Returns false, and starts nothing, while every lookup slot is taken
// (MaxInflightNativeLookups) or the bypass is closed: the query is dropped and
// the client retries.
func (self *SplitBypass) AnswerNatively(id uint16, question dnsmessage.Question, domain string, answer func(response []byte, addrs []netip.Addr, rcode dnsmessage.RCode)) bool {
	return self.nativeQuery(self.ctx, nil, nativeQueryDatagram, id, question, domain, answer)
}

// Only datagram queries need a worker. Stream handlers already have one.
type nativeQueryMode int

const (
	nativeQueryDirect nativeQueryMode = iota
	nativeQueryDatagram
	nativeQueryStream
)

// Register through delivery with both owners before launching a worker. A
// held query has no mux owner. All transports share the device's lookup cap.
func (self *SplitBypass) nativeQuery(ctx context.Context, mux *UpgradeMux, mode nativeQueryMode, id uint16, question dnsmessage.Question, domain string, answer func([]byte, []netip.Addr, dnsmessage.RCode)) bool {
	if ctx.Err() != nil || self.ctx.Err() != nil || !self.lookups.start() {
		return false
	}
	if mux != nil && !mux.nativeLookups.start() {
		self.lookups.finish()
		return false
	}
	finish := func() {
		if mux != nil {
			mux.nativeLookups.finish()
		}
		self.lookups.finish()
	}
	select {
	case self.lookupSlots <- struct{}{}:
	default:
		self.nativeRefusedCount.Add(1)
		finish()
		return false
	}
	run := func() {
		defer finish()
		defer func() {
			<-self.lookupSlots
		}()
		lookupCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(self.ctx, cancel)()
		if self.ctx.Err() != nil || lookupCtx.Err() != nil {
			return
		}
		response, addrs, rcode := self.resolveNativeQuery(lookupCtx, mode == nativeQueryStream, id, question, domain)
		if self.ctx.Err() != nil || lookupCtx.Err() != nil || response == nil {
			return
		}
		// Learn only the addresses going out, before the first packet can arrive.
		self.learn(addrs, domain)
		if mux != nil && 0 < len(addrs) {
			mux.reverse.record(addrs, domain)
		}
		// A learned-name callback can synchronously close either owner.
		if self.ctx.Err() != nil || lookupCtx.Err() != nil {
			return
		}
		answer(response, addrs, rcode)
	}
	if mode == nativeQueryDatagram {
		go HandleError(run)
	} else {
		run()
	}
	return true
}

// Remembers the name a native answer gave each address.
func (self *SplitBypass) learn(addrs []netip.Addr, domain string) {
	if len(addrs) == 0 || self.settings.LearnedNameMaxCount <= 0 {
		return
	}
	var expiration time.Time
	if 0 < self.settings.LearnedNameTtl {
		expiration = time.Now().Add(self.settings.LearnedNameTtl)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, addr := range addrs {
		learned, ok := self.learnedNames[addr]
		if ok {
			names := learned.names
			if !containsName(names, domain) {
				names = append([]string{domain}, names...)
				if maxServerNamesPerIp < len(names) {
					names = names[:maxServerNamesPerIp]
				}
			}
			self.learnedNames[addr] = &splitBypassLearned{names: names, expiration: expiration}
			continue
		}
		if self.settings.LearnedNameMaxCount <= len(self.learnedNames) {
			self.evictLearnedWithLock()
		}
		self.learnedNames[addr] = &splitBypassLearned{names: []string{domain}, expiration: expiration}
	}
}

func containsName(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// Makes room for one address: drops the expired ones, else the soonest to
// expire of a sample (map order is random).
func (self *SplitBypass) evictLearnedWithLock() {
	now := time.Now()
	for addr, learned := range self.learnedNames {
		if !learned.expiration.IsZero() && learned.expiration.Before(now) {
			delete(self.learnedNames, addr)
		}
	}
	if len(self.learnedNames) < self.settings.LearnedNameMaxCount {
		return
	}
	var evictAddr netip.Addr
	var evictExpiration time.Time
	sampleCount := 0
	for addr, learned := range self.learnedNames {
		if !evictAddr.IsValid() || learned.expiration.Before(evictExpiration) {
			evictAddr = addr
			evictExpiration = learned.expiration
		}
		sampleCount += 1
		if reverseEvictSampleSize <= sampleCount {
			break
		}
	}
	delete(self.learnedNames, evictAddr)
}

// The names native answers gave the address, while they last.
func (self *SplitBypass) learnedNamesFor(addr netip.Addr) []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	learned, ok := self.learnedNames[addr]
	if !ok {
		return nil
	}
	if !learned.expiration.IsZero() && learned.expiration.Before(time.Now()) {
		delete(self.learnedNames, addr)
		return nil
	}
	return learned.names
}

// How the device's send path takes one packet while the kill switch holds
// traffic with no window (owner decision 2):
//   - a UDP/53 query whose name a host bypass decides is answered natively
//     through deliver (as a reply from the server the query went to), and
//     every other query stays held: tunnelled names never resolve in the
//     clear while held (the support inbox 10136 sweep);
//   - a packet to a destination a host bypass decides goes out the device's
//     local nat (SplitBypassHeldLocal);
//   - everything else stays held.
//
// It claims DNS ahead of the destination, as the mux does while a window
// exists, so a name answers the same way in both states. TCP/53 stays held:
// native answers fit UDP (MaxNativeAnswerAddrs). Borrows the packet; deliver
// borrows the answer packet.
func (self *SplitBypass) ClassifyHeld(source TransferPath, provideMode protocol.ProvideMode, packet []byte, deliver ReceivePacketFunction) SplitBypassHeldRoute {
	if self.rules.Load() == nil {
		self.heldDropPacketCount.Add(1)
		return SplitBypassHeldDrop
	}
	var ipPath IpPath
	payload, err := parseIpPathWithPayloadBorrowed(packet, &ipPath)
	if err != nil {
		self.heldDropPacketCount.Add(1)
		return SplitBypassHeldDrop
	}
	if ipPath.DestinationPort == 53 && (ipPath.Protocol == IpProtocolUdp || ipPath.Protocol == IpProtocolTcp) {
		if ipPath.Protocol == IpProtocolUdp && self.answerHeldDns(source, provideMode, packet, payload, deliver) {
			self.heldDnsAnswerCount.Add(1)
			return SplitBypassHeldClaimed
		}
		self.heldDropPacketCount.Add(1)
		return SplitBypassHeldDrop
	}
	destination, ok := netip.AddrFromSlice(ipPath.DestinationIp)
	if ok && self.routesLocally(destination) {
		self.heldLocalCount.Add(1)
		return SplitBypassHeldLocal
	}
	self.heldDropPacketCount.Add(1)
	return SplitBypassHeldDrop
}

// Starts the native answer of a held query for a bypassed name. Returns false
// for a query this leaves held.
func (self *SplitBypass) answerHeldDns(source TransferPath, provideMode protocol.ProvideMode, packet []byte, payload []byte, deliver ReceivePacketFunction) bool {
	var parser dnsmessage.Parser
	header, err := parser.Start(payload)
	if err != nil || header.Response {
		return false
	}
	question, err := parser.Question()
	if err != nil {
		return false
	}
	domain := strings.ToLower(strings.TrimSuffix(question.Name.String(), "."))
	if !self.ResolvesNatively(domain) {
		return false
	}
	// the answer outlives the packet: an owned path to reply on
	ownedPath, err := ParseIpPath(packet)
	if err != nil {
		return false
	}
	reverse := ownedPath.Reverse()
	return self.AnswerNatively(header.ID, question, domain, func(response []byte, addrs []netip.Addr, rcode dnsmessage.RCode) {
		if answerPacket := ipOosPacket(reverse, response); answerPacket != nil {
			deliver(source, provideMode, reverse, answerPacket)
		}
	})
}

// What the bypass did, for tests and diagnostics.
type SplitBypassStats struct {
	NativeLookupCount   int64
	NativeRefusedCount  int64
	HeldLocalCount      int64
	HeldDnsAnswerCount  int64
	HeldDropPacketCount int64
}

func (self *SplitBypass) Stats() SplitBypassStats {
	return SplitBypassStats{
		NativeLookupCount:   self.nativeLookupCount.Load(),
		NativeRefusedCount:  self.nativeRefusedCount.Load(),
		HeldLocalCount:      self.heldLocalCount.Load(),
		HeldDnsAnswerCount:  self.heldDnsAnswerCount.Load(),
		HeldDropPacketCount: self.heldDropPacketCount.Load(),
	}
}
