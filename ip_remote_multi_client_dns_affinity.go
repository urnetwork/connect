package connect

import (
	"net"
	"net/netip"
	"time"
)

const dnsExitHintTtl = time.Hour

// The most names, and the most addresses, whose exit is remembered, at a sizing
// target of 128 MiB and above or none; a smaller target gets its share of it.
const (
	dnsExitHintMostCount                    = 4096
	dnsExitHintMostCountByteCount ByteCount = 128 * 1024 * 1024
	dnsExitHintLeastCount                   = 256
)

// dnsExitHintCountForMemoryTarget is that share: 1,024 at 32 MiB, where both
// lists full hold about 0.4 MB.
func dnsExitHintCountForMemoryTarget(memoryTargetByteCount ByteCount) int {
	if memoryTargetByteCount <= 0 || dnsExitHintMostCountByteCount <= memoryTargetByteCount {
		return dnsExitHintMostCount
	}
	return max(dnsExitHintLeastCount, int(dnsExitHintMostCount*memoryTargetByteCount/dnsExitHintMostCountByteCount))
}

type dnsExitHint struct {
	client       *multiClientChannel
	affinityName string
	createTime   time.Time
	// Answer refreshes retain provider and original creation age, not its flow.
	selection *multiClientAffinitySelection
}

// bindDnsResultToExit joins a successful DoH answer to the provider channel
// that carried its exact TCP flow, or to the one that its site has already
// (siteExitWithLock): the first answer places a site, and a later one through
// another exit does not move it. An address that the site's exit cannot carry
// goes to the answer's exit. It records no queried name or address in
// logs; the canonical name is retained only in the same bounded in-memory
// affinity state that already holds server-name groups. dohPath names the
// upgrade mux tun's own address, which the flow is keyed by on its entry.
func (self *RemoteUserNatMultiClient) bindDnsResultToExit(
	dohPath *IpPath,
	domain string,
	addrs []netip.Addr,
) bool {
	if dohPath == nil || domain == "" {
		return false
	}
	dohPath = self.tunnelNatEgressPath(dohPath)
	if self.reliabilitySettings().AffinityMaxTime <= 0 {
		// Disabled ordinary affinity retains no unused DNS provider graphs.
		return false
	}
	affinityName := affinityNameForServerName(domain)
	if affinityName == "" {
		return false
	}

	var client *multiClientChannel
	var selection *multiClientAffinitySelection
	now := time.Now()
	self.stateLock.Lock()
	// A runtime disable may have won after the lock-free entry gate.
	maxTime := self.reliabilitySettings().AffinityMaxTime
	if maxTime <= 0 {
		self.stateLock.Unlock()
		return false
	}
	switch dohPath.Version {
	case 4:
		if update := self.ip4PathUpdates[dohPath.ToIp4Path()]; update != nil && !update.IsDone() {
			selection = update.client.loadSelection()
		}
	case 6:
		if update := self.ip6PathUpdates[dohPath.ToIp6Path()]; update != nil && !update.IsDone() {
			selection = update.client.loadSelection()
		}
	}
	if selection != nil {
		client = selection.client
	}
	if !selection.eligible(client, now, maxTime) || client.IsDone() || client.affinityDonorEligible(false, 0) != donorEligible {
		self.stateLock.Unlock()
		return false
	}
	if self.dnsExitHints == nil {
		self.dnsExitHints = map[string]dnsExitHint{}
	}
	if self.dnsAddressExitHints == nil {
		self.dnsAddressExitHints = map[netip.Addr]dnsExitHint{}
	}
	maxCount := self.settings.DnsExitHintMaxCount
	if maxCount <= 0 {
		maxCount = dnsExitHintMostCount
	}
	if _, found := self.dnsExitHints[affinityName]; !found {
		dropOldestDnsExitHint(self.dnsExitHints, maxCount, now, self.siteOpenWithLock)
	}
	answerHint := dnsExitHint{client: client, affinityName: affinityName, createTime: now, selection: selection}
	siteHint := answerHint
	if siteSelection := self.siteExitWithLock(affinityName, addrs, now, maxTime); siteSelection != nil {
		siteHint.client, siteHint.selection = siteSelection.client, siteSelection
	}
	client = siteHint.client
	self.dnsExitHints[affinityName] = siteHint
	for _, addr := range addrs {
		addr = addr.Unmap()
		if !addr.IsValid() {
			continue
		}
		if _, found := self.dnsAddressExitHints[addr]; !found {
			dropOldestDnsExitHint(self.dnsAddressExitHints, maxCount, now, self.siteOpenWithLock)
		}
		hint := siteHint
		if !siteHint.client.supportsFlow(ipVersionOf(addr), IpProtocolTcp) {
			hint = answerHint
		}
		self.dnsAddressExitHints[addr] = hint
	}
	self.settleDnsExitHintsWithLock()
	self.stateLock.Unlock()

	has4, has6 := false, false
	for _, addr := range addrs {
		if addr.Unmap().Is4() {
			has4 = true
		} else if addr.Is6() {
			has6 = true
		}
	}
	answerFamily := "none"
	if has4 && has6 {
		answerFamily = "dual"
	} else if has4 {
		answerFamily = "v4"
	} else if has6 {
		answerFamily = "v6"
	}
	loggerOrDefault(self.log).Infof("%s\n", relEvent(
		"dns_exit_affinity",
		"resolver_family", dohPath.Version,
		"answer_family", answerFamily,
		"exit", client.ClientId(),
		"outcome", "bound",
	))
	return true
}

// dropOldestDnsExitHint makes room for one more hint when there are maxCount:
// the expired ones go, or else the one whose answer is the oldest. The site of an
// open connection keeps its hint, unless every site has one.
func dropOldestDnsExitHint[K comparable](
	hints map[K]dnsExitHint,
	maxCount int,
	now time.Time,
	siteOpen func(affinityName string) bool,
) {
	if len(hints) < maxCount {
		return
	}
	var oldest, oldestClosed K
	var oldestTime, oldestClosedTime time.Time
	for key, hint := range hints {
		if dnsExitHintTtl <= now.Sub(hint.createTime) {
			delete(hints, key)
			continue
		}
		if oldestTime.IsZero() || hint.createTime.Before(oldestTime) {
			oldest, oldestTime = key, hint.createTime
		}
		if (oldestClosedTime.IsZero() || hint.createTime.Before(oldestClosedTime)) && !siteOpen(hint.affinityName) {
			oldestClosed, oldestClosedTime = key, hint.createTime
		}
	}
	if len(hints) < maxCount {
		return
	}
	if !oldestClosedTime.IsZero() {
		oldest = oldestClosed
	}
	delete(hints, oldest)
}

// Whether the site has a connection, over either ip version.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) siteOpenWithLock(affinityName string) bool {
	if group := self.affinityIp4Paths[Ip4Path{ServerName: affinityName}]; group != nil && 0 < group.size() {
		return true
	}
	group := self.affinityIp6Paths[Ip6Path{ServerName: affinityName}]
	return group != nil && 0 < group.size()
}

// siteExitWithLock is the exit that the site of affinityName has already, with
// the addresses just answered for it, or nil for a new site. That is the exit of
// its open connections, or of those that are open at one of the addresses under
// another name or none; then the one of its earlier answers, also once its
// connections have closed; and then the one of an earlier answer for one of the
// addresses. An exit that no longer takes new connections, or whose placement is
// AffinityMaxTime old, is none of them, nor is an earlier answer's that the site
// is known to reject.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) siteExitWithLock(
	affinityName string,
	addrs []netip.Addr,
	now time.Time,
	maxTime time.Duration,
) *multiClientAffinitySelection {
	usable := func(selection *multiClientAffinitySelection) bool {
		return selection.eligible(selection.client, now, maxTime) &&
			!selection.client.IsDone() && selection.client.affinityDonorEligible(false, 0) == donorEligible &&
			!selection.client.judgedUnhealthy()
	}
	open := siteConnectionSearch{
		multiClient: self, now: now, maxTime: maxTime,
		usable: func(_ *multiClientChannelUpdate, selection *multiClientAffinitySelection) bool {
			return usable(selection)
		},
	}
	open.noteNameWithLock(affinityName)
	if open.newest == nil && self.config.Load() != nil {
		for _, addr := range addrs {
			if addr = addr.Unmap(); !addr.IsValid() {
				continue
			}
			path := &IpPath{Version: ipVersionOf(addr), Protocol: IpProtocolTcp, DestinationIp: addr.AsSlice(), DestinationPort: 443}
			var pathArray [4]affinityGroupPath
			for _, group := range self.appendAffinityIpPathsWithLock(pathArray[:0], path) {
				open.noteNameWithLock(group.ServerName)
			}
			open.noteAddressWithLock(path)
		}
	}
	if open.newest != nil {
		return open.newest
	}
	usableHint := func(hint dnsExitHint) bool {
		// as when a connection is placed: a hint gives way to what is known of
		// the site's rejecting the exit, an open connection does not
		return hint.selection != nil && usable(hint.selection) &&
			!clientFailsAffinityPathReputation(hint.client, []affinityGroupPath{{ServerName: affinityName}})
	}
	if hint, ok := self.dnsExitHints[affinityName]; ok && usableHint(hint) {
		return hint.selection
	}
	for _, addr := range addrs {
		if hint, ok := self.dnsAddressExitHints[addr.Unmap()]; ok && usableHint(hint) {
			return hint.selection
		}
	}
	return nil
}

// inheritOpenSiteExitWithLock puts a new flow that a DNS answer would place on the
// exit that its site's open connections are on, if that can carry it. The site can
// be on another exit than its answer's: with an address the application had saved,
// or after the answer's exit did not reach it. For a pinned site the age of a
// placement does not count, as in its own group.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) inheritOpenSiteExitWithLock(
	update *multiClientChannelUpdate,
	ipPath *IpPath,
	affinityPaths []affinityGroupPath,
	now time.Time,
) bool {
	reliabilitySettings := self.reliabilitySettings()
	open := siteConnectionSearch{
		multiClient: self, now: now, maxTime: reliabilitySettings.AffinityMaxTime, anyAge: update.pinned,
		usable: func(flow *multiClientChannelUpdate, selection *multiClientAffinitySelection) bool {
			client := selection.client
			if client == nil || client.IsDone() || !client.supportsIpPath(ipPath) || client.judgedUnhealthy() ||
				client.affinityDonorEligible(false, 0) != donorEligible ||
				!reliabilitySettings.AffinityStickyPastCap && self.clientAtFlowCapWithLock(client) ||
				self.affinityDonorServiceFailedWithLock(update, client, now) {
				return false
			}
			return update.pinned || selection.eligible(client, now, reliabilitySettings.AffinityMaxTime) &&
				self.affinityPerformanceAllowsFlowDonor(client, flow, ipPath)
		},
	}
	// where several sites share the address, the one that was last answered with
	// it is probably the one that opens now
	if addr, ok := ipAssocAddr(ipPath.DestinationIp); ok {
		hint := self.dnsAddressExitHints[addr]
		for i := range affinityPaths {
			if hint.affinityName != "" && affinityPaths[i].ServerName == hint.affinityName {
				open.noteNameWithLock(hint.affinityName)
			}
		}
	}
	if open.newest == nil {
		for i := range affinityPaths {
			open.noteNameWithLock(affinityPaths[i].ServerName)
		}
		open.noteAddressWithLock(ipPath)
	}
	return open.newest != nil && self.adoptAffinityClientWithLock(update, open.newest.client, open.newest, true)
}

// siteConnectionSearch finds the exit of the newest open connection among those
// noted, of the answered ones if there are any: a connection still waiting for its
// answer may be one that its exit cannot reach. usable says whether an exit counts.
type siteConnectionSearch struct {
	multiClient *RemoteUserNatMultiClient
	now         time.Time
	maxTime     time.Duration
	anyAge      bool
	usable      func(flow *multiClientChannelUpdate, selection *multiClientAffinitySelection) bool

	newest         *multiClientAffinitySelection
	newestTime     time.Time
	newestAnswered bool
}

// Notes the site's connections over both ip versions.
//
// called with the parent's stateLock
func (self *siteConnectionSearch) noteNameWithLock(name string) {
	if name != "" {
		self.noteGroup4WithLock(Ip4Path{ServerName: name}, nil)
		self.noteGroup6WithLock(Ip6Path{ServerName: name}, nil)
	}
}

// Notes the connections to the path's destination that opened before it had a
// name.
//
// called with the parent's stateLock
func (self *siteConnectionSearch) noteAddressWithLock(ipPath *IpPath) {
	var pathArray [2]affinityGroupPath
	for _, group := range self.multiClient.appendAffinityFallbackIpPathsWithLock(pathArray[:0], ipPath) {
		// the group of addresses that are used together holds others too
		if ipPath.Version == 4 {
			self.noteGroup4WithLock(group.ToIp4Path(), ipPath.DestinationIp)
		} else {
			self.noteGroup6WithLock(group.ToIp6Path(), ipPath.DestinationIp)
		}
	}
}

// Only those to destinationIp, unless it is nil.
func (self *siteConnectionSearch) noteGroup4WithLock(group Ip4Path, destinationIp net.IP) {
	parent := self.multiClient
	for path, joinTime := range affinityDonorMembers(
		parent.affinityIp4Paths[group], parent.staleAffinityIp4Paths[group], self.anyAge, self.now, self.maxTime,
	) {
		self.noteWithLock(parent.ip4PathUpdates[path], joinTime, destinationIp)
	}
}

func (self *siteConnectionSearch) noteGroup6WithLock(group Ip6Path, destinationIp net.IP) {
	parent := self.multiClient
	for path, joinTime := range affinityDonorMembers(
		parent.affinityIp6Paths[group], parent.staleAffinityIp6Paths[group], self.anyAge, self.now, self.maxTime,
	) {
		self.noteWithLock(parent.ip6PathUpdates[path], joinTime, destinationIp)
	}
}

func (self *siteConnectionSearch) noteWithLock(flow *multiClientChannelUpdate, joinTime time.Time, destinationIp net.IP) {
	// a DNS connection of the tunnel is no site's
	if flow == nil || flow.dnsConnection || destinationIp != nil && !flow.ipPath.DestinationIp.Equal(destinationIp) {
		return
	}
	answered := flow.receivedInbound.Load()
	if self.newest != nil && (self.newestAnswered && !answered ||
		self.newestAnswered == answered && !joinTime.After(self.newestTime)) {
		return
	}
	if selection := flow.client.loadSelection(); selection != nil && self.usable(flow, selection) {
		self.newest, self.newestTime, self.newestAnswered = selection, joinTime, answered
	}
}

func ipVersionOf(addr netip.Addr) int {
	if addr.Unmap().Is4() {
		return 4
	}
	return 6
}

// Estimates of what an exit hint holds, for the flows' ledger: its slot in a map
// that has just doubled, and, by name, the name (up to 80 B). The placement it
// keeps is the DNS connection's or the site's own.
const (
	dnsExitHintMapBaseByteCount     ByteCount = 640
	dnsExitHintSlotByteCount        ByteCount = 176
	dnsExitHintNameByteCount        ByteCount = 80
	dnsAddressExitHintSlotByteCount ByteCount = 192
)

// settleDnsExitHintsWithLock counts what the hints hold in the flows' ledger. A
// map keeps its slots when entries leave, so each counts the most it has held.
//
// called with stateLock
func (self *RemoteUserNatMultiClient) settleDnsExitHintsWithLock() {
	self.dnsExitHintPeakCount = max(self.dnsExitHintPeakCount, len(self.dnsExitHints))
	self.dnsAddressExitHintPeakCount = max(self.dnsAddressExitHintPeakCount, len(self.dnsAddressExitHints))
	self.dnsExitHintMemory.settleWithLock(
		windowRecordMapByteCount(self.dnsExitHintPeakCount, len(self.dnsExitHints),
			dnsExitHintMapBaseByteCount, dnsExitHintSlotByteCount, dnsExitHintNameByteCount) +
			windowRecordMapByteCount(self.dnsAddressExitHintPeakCount, len(self.dnsAddressExitHints),
				dnsExitHintMapBaseByteCount, dnsAddressExitHintSlotByteCount, 0))
}

// forgetDnsExitHintsWithLock deletes every name and address hint that names
// client, and returns how many it deleted. A hint keeps its channel reachable,
// with the channel's closed client and stats, until a later flow looks up the
// same name or address or the ttl passes with the table full, so the channel's
// departure (removeClient, whatever the cause) and a quarantine (bench) both
// forget it. The parent stateLock must be held.
func (self *RemoteUserNatMultiClient) forgetDnsExitHintsWithLock(client *multiClientChannel) int {
	forgottenCount := 0
	for name, hint := range self.dnsExitHints {
		if hint.client == client {
			delete(self.dnsExitHints, name)
			forgottenCount += 1
		}
	}
	for addr, hint := range self.dnsAddressExitHints {
		if hint.client == client {
			delete(self.dnsAddressExitHints, addr)
			forgottenCount += 1
		}
	}
	self.settleDnsExitHintsWithLock()
	return forgottenCount
}

// inheritDnsExitHintWithLock applies a fresh DNS placement only when the
// flow's ordinary affinity groups have no live donor. Its site's open connections
// go before the hint (inheritOpenSiteExitWithLock). A failure remembered for
// this exact destination+port vetoes the hint, allowing SMTP rerace memory to
// outrank topology locality after an exit proves it cannot reach the service.
// The parent stateLock must be held.
func (self *RemoteUserNatMultiClient) inheritDnsExitHintWithLock(
	update *multiClientChannelUpdate,
	ipPath *IpPath,
	affinityPaths []affinityGroupPath,
) bool {
	if update == nil || update.client.Load() != nil || ipPath == nil {
		return false
	}
	if !update.pinned && self.reliabilitySettings().AffinityMaxTime <= 0 {
		return false
	}
	now := time.Now()
	eligible := func(hint dnsExitHint) bool {
		client := hint.client
		if dnsExitHintTtl <= now.Sub(hint.createTime) || client == nil || client.IsDone() {
			return false
		}
		if !update.pinned && !hint.selection.eligible(client, now, self.reliabilitySettings().AffinityMaxTime) {
			return false
		}
		// a hint learned from one family's answer must not place a flow of
		// the other on an exit that cannot carry it (IPV6.md B3): the AAAA
		// answer for a name may have come back through a v4-only exit. Nor
		// a quic flow on the tcp exit the lookup went through (server
		// FP2-PROTOCOL.md §7.2)
		if !client.supportsIpPath(ipPath) {
			return false
		}
		if key, ok := destinationServiceFailureKeyFor(ipPath, client); ok {
			if failure, failed := self.destinationServiceFailures[key]; failed &&
				now.Sub(failure.time) < destinationServiceFailureTtl {
				return false
			}
		}
		if !self.reliabilitySettings().AffinityStickyPastCap && self.clientAtFlowCapWithLock(client) {
			return false
		}
		// A DNS result is a fresh-session placement hint, not an established
		// site binding. Do not donate an exit that an external probe currently
		// knows the resolved domain rejects. Ordinary established affinity is
		// intentionally left untouched by this check.
		if clientFailsAffinityPathReputation(client, affinityPaths) {
			return false
		}
		if !self.affinityPerformanceAllowsDonor(client, ipPath) {
			return false
		}
		return client.affinityDonorEligible(false, 0) == donorEligible && !client.judgedUnhealthy()
	}
	siteAsked := false
	adopt := func(hint dnsExitHint) bool {
		if !siteAsked {
			siteAsked = true
			if self.inheritOpenSiteExitWithLock(update, ipPath, affinityPaths, now) {
				return true
			}
		}
		return self.adoptAffinityClientWithLock(update, hint.client, hint.selection, true)
	}
	if destinationAddr, ok := ipAssocAddr(ipPath.DestinationIp); ok {
		if hint, found := self.dnsAddressExitHints[destinationAddr]; found {
			// One CDN address can front several unrelated names resolved in
			// parallel. Use the address fast path only when its originating
			// name is among this flow's reverse-DNS affinity groups (or no
			// name is available); otherwise fall through to the domain map.
			nameMatches := len(affinityPaths) == 0
			for i := range affinityPaths {
				if affinityPaths[i].ServerName == hint.affinityName {
					nameMatches = true
					break
				}
			}
			if nameMatches && eligible(hint) && adopt(hint) {
				return true
			}
			if dnsExitHintTtl <= now.Sub(hint.createTime) || hint.client == nil || hint.client.IsDone() {
				delete(self.dnsAddressExitHints, destinationAddr)
			}
		}
	}
	for i := range affinityPaths {
		affinityPath := &affinityPaths[i]
		if affinityPath.ServerName == "" {
			continue
		}
		hint, found := self.dnsExitHints[affinityPath.ServerName]
		if !found {
			continue
		}
		client := hint.client
		if dnsExitHintTtl <= now.Sub(hint.createTime) || client == nil || client.IsDone() {
			delete(self.dnsExitHints, affinityPath.ServerName)
			continue
		}
		if !eligible(hint) {
			continue
		}
		if adopt(hint) {
			return true
		}
	}
	return false
}
