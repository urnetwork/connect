package connect

// The tunnel nat's flows (tunnel_nat.go): every TCP and UDP flow a device
// sends through its tunnel nat leaves from an address of the reserved list and
// a port drawn for that flow, and every ping (an ICMP or ICMPv6 echo flow)
// from an address and an identifier drawn for it, and their replies return to
// the address and port, or identifier, the device's stack chose.
//
// A device's stacks choose source ports in an order a provider can read: some
// hand out ephemeral ports in sequence, and Linux offsets a counter per
// destination (RFC 6056, algorithm 3), so connections a device opens a moment
// apart to one destination carry neighbouring ports. Two providers that each
// carry one of them could link both to one device by the ports alone. An echo
// identifier is a ping's port, and stacks derive it from a process id or a
// socket's port, so it links pings the same way. A source address shared by a
// device's flows would link them as well. The nat gives each flow, when it
// opens, an address of its family's eight uniformly at random, and with it a
// port from 49152 to 65535, the dynamic range (RFC 6335 section 6), or for a
// ping an identifier from 1 to 65535, uniformly at random, all from
// crypto/rand. Nothing else feeds the draw: no device, client or account id,
// no destination, and not the device's own address, port or identifier.
//
// A flow is its protocol, the device's address and port, and the remote's
// address and port, as the device sends it: a socket that talks to two
// remotes has two flows, each with its own address and port. A ping's port is
// its identifier, and its remote's is none. The flow is also where the scrub
// keeps a TCP connection's timestamp offset (ip_tunnel_scrub.go): one table,
// one lock and one lifetime for both. Its address and port hold for the
// flow's life, so a retransmit, a SYN retry (the same ISN), every packet of a
// QUIC connection and every request of a ping keep them:
//   - TCP: a flow opens only on a SYN without ACK, and lasts until 60 s after
//     a reset or a FIN each way, or 15 minutes idle. A SYN with another ISN
//     on the tuple opens a new flow with a new address and port. Any other
//     segment with no flow is dropped: a connection never moves mid-flow, and
//     never shows its own address or port.
//   - UDP and pings: 5 minutes idle (RFC 4787, REQ-5; RFC 5508, REQ-1). A
//     DNS query (UDP to port 53) ends 30 s after its last packet once a
//     reply has come, so a burst of lookups does not fill the table.
//
// Each outlives the reaping of the provider that carries the flow
// (DefaultTcpBufferSettings, 300 s idle; DefaultUdpBufferSettings,
// ReadTimeout 300 s; DefaultIcmpBufferSettings, 60 s idle), so a flow never
// changes address or port while a provider holds it. A tun's flows end when
// its mapping does (TunnelNat.release).
//
// No two live flows of one device to one remote address share an address and
// a port of one protocol, or two pings an address and an identifier, whatever
// their tuns or remote ports, so each reply belongs to exactly one flow. A
// drawn pair that a live flow holds is drawn again; after
// tunnelNatPortDrawCount draws a scan from a random pair takes the first free
// one, and a flow that finds none is dropped. A device holds at most
// tunnelNatPortMaxFlowCount flows, an eighth of the pairs toward any one
// remote, so a draw collides with at most that chance; a host may set a lower
// cap for a device with little memory (NewTunnelNatWithMaxFlowCount), or a
// ledger the cap follows (see "Memory" below).
//
// A reply is restored by its address, its port and its remote, and a packet to
// a listed address that no live flow holds is dropped, as is an echo request
// to one: nothing pings a device through its tunnel. An ICMP or ICMPv6 error
// (destination unreachable, packet too big, time exceeded, parameter problem)
// quotes the packet that failed, and the quote follows the mapping both ways,
// a quoted ping's identifier too, so port unreachables and path MTU discovery
// reach the socket. An error whose quote does not reach the ports names no
// flow, and is dropped. The paths the multi client hands out follow the
// mapping as well (TunnelNat.EgressPath, ReturnPath).
//
// A full table, at its cap, first drops its expired flows, then evicts the
// cheapest flows to lose by their recent activity, whatever their protocol, as
// the multi client's flow table retires its flows: a sixteenth of the cap by
// count of the closed TCP connections first, then of the flows unanswered or
// idle past the provider's reaper, the least recently active first; and only
// when the table holds none of those, the one least recently active live flow,
// answered and active within the reaper. So an active video call outlasts
// connections idle since their page loaded, and a new flow is never refused
// for a full table (owner 2026-12-19: least active first). TCP connections
// hold at most fifteen sixteenths of the table, so DNS and the other UDP flows
// always find room; a connection past that share evicts only connections, the
// same way.
//
// Cost: per TCP, UDP or echo packet, one lock, one map lookup, and a 2 byte
// rewrite with an incremental checksum repair, with no allocation once its
// flow is open. A new flow at a full table makes its room under the lock in
// one pass over the flows, which drops the expired ones and ranks the rest for
// eviction, and grows the eviction's candidates only where a scan of its own
// would: 67 µs a new flow at the iOS cap of 1,169 live flows and 0.98 ms at
// the default cap, where a sweep and then a scan took 90 µs and 1.7 ms
// (BenchmarkTunnelNatNewFlowAtAFullTableIosCap and DefaultCap, the same 3
// allocations a flow). Per flow, 220 to 380 bytes of heap measured at the cap,
// whatever its protocol (TestTunnelNatFlowMemory): the flow (88 bytes, in a
// 96-byte allocation) and an entry in each of the two maps, whose share
// depends on where the cap falls between two growths of a map, and grows
// where the tombstones of evicted and expired flows grew it, until the tables
// are remade (remakeTablesWithLock); and once the table has been full, 16
// bytes of eviction candidates. A full table holds about 4.5 MiB at the
// default cap of 16,384 flows.
//
// Memory: with a ledger (TunnelNatSettings.MemoryBudget, the sdk's tunnel nat
// share of its device's memory) each flow is counted at its real cost, under
// the table's lock (TransferMemoryBudget.Count). A new flow counts what its
// open allocates (FlowOpenMemoryByteCount) before it opens, and once it has
// opened keeps its own state (FlowMemoryByteCount) for its life and gives
// back the rest. The tables are counted for the most flows they have held at
// once since they were made (FlowTableMemoryByteCount each), from the open
// that first held that many: Go's maps keep their size once grown, so that
// count is held until the tables are remade, a cap's worth of ended flows
// later. A flow is small work: the ledger never refuses one (owner
// 2026-12-19: count all, limit the big). The cap, a plain count, is the
// ledger's total, less one open, over a flow's own and table counts, so a
// full table's flows count what the share was sized for. A live flow's
// packets count nothing. A closed table (TunnelNat.Close) holds no flow and
// opens none, and its tables and their count go with its flows.

import (
	cryptorand "crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"
)

const (
	// The dynamic range (RFC 6335 section 6), 49152 to 65535. Its size is a
	// power of two that divides 2^16, so a masked draw has no bias.
	tunnelNatPortFirst = 49152
	tunnelNatPortCount = 1 << 14
	// draws before a scan for a free port
	tunnelNatPortDrawCount = 16
	// Bounds a device's flows by default, and at most. A full table drops its
	// expired flows first, and then the cheapest sixteenth. An evicted flow
	// that is still open gets a new address and port on its next packet.
	tunnelNatPortMaxFlowCount = 16 * 1024
	// the least cap a table takes, so that a sixteenth of it is a flow
	tunnelNatPortMinFlowCount = 16
)

// One end of a flow: its address, an IPv4 address in its IPv4-mapped form, and
// its port.
type tunnelNatPortEndpoint struct {
	addr [16]byte
	port uint16
}

// The endpoint of a 4 or 16 byte address field and a 2 byte port field, or of
// the address alone for a nil port, a ping's remote.
func tunnelNatPortEndpointOf(ip []byte, port []byte) tunnelNatPortEndpoint {
	var endpoint tunnelNatPortEndpoint
	if len(ip) == 4 {
		endpoint.addr[10] = 0xff
		endpoint.addr[11] = 0xff
		copy(endpoint.addr[12:], ip)
	} else {
		copy(endpoint.addr[:], ip)
	}
	if port != nil {
		endpoint.port = binary.BigEndian.Uint16(port)
	}
	return endpoint
}

// The endpoint of a path's address and port.
func tunnelNatPortPathEndpoint(ip net.IP, port int) (tunnelNatPortEndpoint, bool) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok || port < 0 || 0xffff < port {
		return tunnelNatPortEndpoint{}, false
	}
	return tunnelNatPortEndpoint{addr: addr.As16(), port: uint16(port)}, true
}

// The protocol number of a path's protocol, for the protocols with ports: a
// ping's path holds its identifier as its port (ParseIpPath).
func tunnelNatPortPathProtocol(protocol IpProtocol, version int) (ipProtocolNumber, bool) {
	switch protocol {
	case IpProtocolTcp:
		return ipProtocolNumberTcp, true
	case IpProtocolUdp:
		return ipProtocolNumberUdp, true
	case IpProtocolIcmp:
		if version == 4 {
			return ipProtocolNumberIcmp4, true
		}
		return ipProtocolNumberIcmp6, true
	}
	return 0, false
}

// Whether protocol is ICMP or ICMPv6, whose flows are pings.
func tunnelNatPortEcho(protocol ipProtocolNumber) bool {
	return protocol == ipProtocolNumberIcmp4 || protocol == ipProtocolNumberIcmp6
}

// The range a protocol's flows draw from: TCP and UDP ports from the dynamic
// range, and echo identifiers from 1 to 65535.
func tunnelNatPortRange(protocol ipProtocolNumber) (first int, count int) {
	if tunnelNatPortEcho(protocol) {
		return 1, 65535
	}
	return tunnelNatPortFirst, tunnelNatPortCount
}

// The type of an echo request and of an echo reply, in each family.
func tunnelNatEchoTypes(ipv4 bool) (request byte, reply byte) {
	if ipv4 {
		return icmp4TypeEchoRequest, icmp4TypeEchoReply
	}
	return icmp6TypeEchoRequest, icmp6TypeEchoReply
}

// A flow as the device sends it.
type tunnelNatPortKey struct {
	protocol ipProtocolNumber
	local    tunnelNatPortEndpoint
	remote   tunnelNatPortEndpoint
}

// A flow as its replies name it: its entry and port, and its remote's
// address. Unique among a device's live flows.
type tunnelNatPortReturnKey struct {
	protocol ipProtocolNumber
	// the flow's entry: its index in its family's list
	entry  uint8
	port   uint16
	remote [16]byte
}

type tunnelNatPortFlow struct {
	key tunnelNatPortKey
	// the flow's entry, its index in its family's list, and its port
	entry uint8
	ipv4  bool
	port  uint16
	// IPv4: the counter the flow numbers its datagrams without DF by, behind
	// its own keyed permutation (nextIpv4Id), both drawn when the flow opens
	ipv4IdNext uint16
	// TCP: the connection's timestamp offset (ip_tunnel_scrub.go), drawn when
	// the flow opens
	timestampOffset uint32
	// TCP: the ISN of the SYN that opened the flow
	synSeq uint32
	finOut bool
	finIn  bool
	reset  bool
	// a reply has come
	replied bool
	// IPv4: the key of the flow's permutation of its ids
	ipv4IdKey  uint64
	activeTime time.Time
}

// The rounds of a flow's permutation of its IPv4 ids.
const tunnelNatIpv4IdRoundCount = 8

// A key and a starting counter for a flow's IPv4 ids, from crypto/rand.
func newTunnelNatIpv4Ids() (key uint64, next uint16) {
	var b [10]byte
	// crypto/rand never fails (go 1.24)
	if _, err := cryptorand.Read(b[:]); err != nil {
		panic(err)
	}
	return binary.BigEndian.Uint64(b[0:8]), binary.BigEndian.Uint16(b[8:10])
}

// A keyed permutation of the 16-bit ids: a Feistel network over the two
// bytes, whose round keys come from key, mixed as the fragment generator mixes
// (fragmentIdMix).
func tunnelNatIpv4IdPermute(key uint64, value uint16) uint16 {
	left, right := uint64(value>>8), uint64(value&0xff)
	for round := range tunnelNatIpv4IdRoundCount {
		roundKey := key + uint64(round)*0x9e3779b97f4a7c15
		left, right = right, left^(fragmentIdMix(roundKey^right)&0xff)
	}
	return uint16(left<<8 | right)
}

// The id of the flow's next IPv4 datagram without DF: its counter through its
// permutation. The counter moves on, past the one value the permutation takes
// to zero, so each of 65,535 ids comes once a cycle: unique within the flow,
// as reassembly needs, and, by the flow's own key and start, unrelated to any
// other flow's.
func (self *tunnelNatPortFlow) nextIpv4Id() uint16 {
	for {
		id := tunnelNatIpv4IdPermute(self.ipv4IdKey, self.ipv4IdNext)
		self.ipv4IdNext += 1
		if id != 0 {
			return id
		}
	}
}

// What a packet takes from its flow as it leaves.
type tunnelNatPortLeave struct {
	entry netip.Addr
	port  uint16
	// TCP: the connection's timestamp offset
	timestampOffset uint32
	// IPv4: the id of a datagram without DF, the next of its flow's; 0 for a
	// packet that needs none
	ipv4Id uint16
}

// Whether an IPv4 packet is a datagram without DF, which takes an id from its
// flow: not a fragment, and not atomic.
func tunnelNatIpv4NeedsId(packet []byte) bool {
	flags := binary.BigEndian.Uint16(packet[6:8])
	return flags&(ipv4FlagDontFragment|ipv4FlagsMoreFragmentsOffset) == 0
}

func (self *tunnelNatPortFlow) returnKey() tunnelNatPortReturnKey {
	return tunnelNatPortReturnKey{
		protocol: self.key.protocol,
		entry:    self.entry,
		port:     self.port,
		remote:   self.key.remote.addr,
	}
}

// The listed address the flow leaves from.
func (self *tunnelNatPortFlow) entryAddr() netip.Addr {
	if self.ipv4 {
		return tunnelNatEntryAddr(0, int(self.entry))
	}
	return tunnelNatEntryAddr(1, int(self.entry))
}

// The device's address of the flow.
func (self *tunnelNatPortFlow) localAddr() netip.Addr {
	return netip.AddrFrom16(self.key.local.addr).Unmap()
}

// Applies this table's idle lifetimes to the flow.
func (self *tunnelNatPortFlow) expired(now time.Time, settings *TunnelNatSettings) bool {
	idle := now.Sub(self.activeTime)
	switch {
	case self.key.protocol == ipProtocolNumberTcp && self.closed():
		return settings.TcpCloseTimeout <= idle
	case self.key.protocol == ipProtocolNumberTcp:
		return settings.TcpIdleTimeout <= idle
	case self.key.protocol == ipProtocolNumberUdp && self.key.remote.port == 53 && self.replied:
		return settings.DnsAnsweredTimeout <= idle
	default:
		return settings.UdpIdleTimeout <= idle
	}
}

// A TCP connection that was reset, or closed each way.
func (self *tunnelNatPortFlow) closed() bool {
	return self.reset || self.finOut && self.finIn
}

// The rank of a live flow in eviction (tunnelNatPortFlow.evictionRank).
const tunnelNatPortLiveRank = 2

// Where the flow stands in eviction by its recent activity, whatever its
// protocol, 0 first: 0 a closed TCP connection, 1 a flow with no reply or idle
// past the provider's reaper, and tunnelNatPortLiveRank a live flow, one that
// has had a reply and has been active within the reaper.
func (self *tunnelNatPortFlow) evictionRank(now time.Time, settings *TunnelNatSettings) int {
	if self.key.protocol == ipProtocolNumberTcp && self.closed() {
		return 0
	}
	if !self.replied || settings.TcpReapTimeout <= now.Sub(self.activeTime) {
		return 1
	}
	return tunnelNatPortLiveRank
}

// Records a packet of the flow, sent or received, with a TCP segment's flags.
func (self *tunnelNatPortFlow) observe(flags byte, egress bool, now time.Time) {
	self.activeTime = now
	if !egress {
		self.replied = true
	}
	if self.key.protocol != ipProtocolNumberTcp {
		return
	}
	if flags&tcpFlagRst != 0 {
		self.reset = true
	}
	if flags&tcpFlagFin != 0 {
		if egress {
			self.finOut = true
		} else {
			self.finIn = true
		}
	}
}

// The ledger a table's flows are charged to (see the file comment), from
// TunnelNatSettings. A zero budget charges nothing.
type tunnelNatPortMemory struct {
	budget *TransferMemoryBudget
	// held by each flow for its life
	flowByteCount ByteCount
	// held for each flow the tables have held at once, at most
	tableByteCount ByteCount
	// reserved before a flow opens, at least flowByteCount and tableByteCount
	openByteCount ByteCount
}

// An eviction's candidate: a flow and its rank (tunnelNatPortFlow.evictionRank).
type tunnelNatPortEvictionCandidate struct {
	flow *tunnelNatPortFlow
	rank int
}

// One device's flows and their ports. Safe for concurrent use.
type tunnelNatPorts struct {
	settings TunnelNatSettings
	// Test barrier after a send captures its source and before flow publication.
	beforeEgressLockForTest func()
	stateLock               sync.Mutex
	flows                   map[tunnelNatPortKey]*tunnelNatPortFlow
	returns                 map[tunnelNatPortReturnKey]*tunnelNatPortFlow
	// the most flows the table holds, at most tunnelNatPortMaxFlowCount
	maxFlowCount int
	memory       tunnelNatPortMemory
	// the most flows the tables have held at once since they were made,
	// which their ledger charge covers
	tableChargedFlowCount int
	// flows ended since the tables were made; a cap's worth remakes them
	// (remakeTablesWithLock)
	removedFlowCount int
	// eviction's candidates, kept from one eviction to the next so that an
	// eviction allocates nothing once the table has been full; its entries
	// are in the tables' charge
	evictionCandidates []tunnelNatPortEvictionCandidate
	// the TCP connections the table holds, at most tcpMaxFlowCount
	tcpFlowCount int
	// the table opens no flow from here on (close)
	closed    bool
	sweepTime time.Time
	// the source of every draw: crypto/rand, which a test may replace
	random io.Reader
}

// Snapshot this owner's settings and cap the table at the flow count its
// ledger holds, with the same minimum as an uncharged table.
func newTunnelNatPorts(settings TunnelNatSettings) *tunnelNatPorts {
	defaults := DefaultTunnelNatSettings()
	if settings.TcpIdleTimeout <= 0 {
		settings.TcpIdleTimeout = defaults.TcpIdleTimeout
	}
	if settings.TcpCloseTimeout <= 0 {
		settings.TcpCloseTimeout = defaults.TcpCloseTimeout
	}
	if settings.TcpReapTimeout <= 0 {
		settings.TcpReapTimeout = defaults.TcpReapTimeout
	}
	if settings.UdpIdleTimeout <= 0 {
		settings.UdpIdleTimeout = defaults.UdpIdleTimeout
	}
	if settings.DnsAnsweredTimeout <= 0 {
		settings.DnsAnsweredTimeout = defaults.DnsAnsweredTimeout
	}
	if settings.SweepInterval <= 0 {
		settings.SweepInterval = defaults.SweepInterval
	}
	maxFlowCount := settings.MaxFlowCount
	memory := tunnelNatPortMemory{
		budget:         settings.MemoryBudget,
		flowByteCount:  settings.FlowMemoryByteCount,
		tableByteCount: settings.FlowTableMemoryByteCount,
		openByteCount:  settings.FlowOpenMemoryByteCount,
	}
	if maxFlowCount <= 0 || tunnelNatPortMaxFlowCount < maxFlowCount {
		maxFlowCount = tunnelNatPortMaxFlowCount
	}
	if memory.budget != nil {
		memory.flowByteCount = max(0, memory.flowByteCount)
		memory.tableByteCount = max(0, memory.tableByteCount)
		memory.openByteCount = max(memory.openByteCount, memory.flowByteCount+memory.tableByteCount)
		if perFlow := memory.flowByteCount + memory.tableByteCount; 0 < perFlow {
			maxFlowCount = min(maxFlowCount, int(max(0, memory.budget.TotalByteCount()-memory.openByteCount)/perFlow))
		}
	} else {
		memory = tunnelNatPortMemory{}
	}
	maxFlowCount = max(maxFlowCount, tunnelNatPortMinFlowCount)
	return &tunnelNatPorts{
		settings:     settings,
		flows:        map[tunnelNatPortKey]*tunnelNatPortFlow{},
		returns:      map[tunnelNatPortReturnKey]*tunnelNatPortFlow{},
		maxFlowCount: maxFlowCount,
		memory:       memory,
		random:       cryptorand.Reader,
	}
}

// An entry, an index in a family's list, uniformly at random: the list's size
// divides 256, so the draw has no bias.
func (self *tunnelNatPorts) drawEntryWithLock() uint8 {
	var b [1]byte
	// crypto/rand never fails (go 1.24); a test source that does is a broken
	// test
	if _, err := io.ReadFull(self.random, b[:]); err != nil {
		panic(err)
	}
	return b[0] % tunnelNatAddressCount
}

// A port from the count ports from first, uniformly at random: a draw past
// the last whole multiple of count is drawn again.
func (self *tunnelNatPorts) drawWithLock(first int, count int) uint16 {
	limit := 1<<16 - (1<<16)%count
	for {
		var b [2]byte
		// crypto/rand never fails (go 1.24); a test source that does is a
		// broken test
		if _, err := io.ReadFull(self.random, b[:]); err != nil {
			panic(err)
		}
		if value := int(binary.BigEndian.Uint16(b[:])); value < limit {
			return uint16(first + value%count)
		}
	}
}

// An entry and a port, or for a ping an identifier, that no live flow of
// protocol to remote holds, each drawn uniformly at random, or false when
// every pair is held.
func (self *tunnelNatPorts) allocateWithLock(protocol ipProtocolNumber, remote [16]byte) (uint8, uint16, bool) {
	first, count := tunnelNatPortRange(protocol)
	free := func(entry uint8, port uint16) bool {
		_, held := self.returns[tunnelNatPortReturnKey{protocol: protocol, entry: entry, port: port, remote: remote}]
		return !held
	}
	for range tunnelNatPortDrawCount {
		entry := self.drawEntryWithLock()
		if port := self.drawWithLock(first, count); free(entry, port) {
			return entry, port, true
		}
	}
	// a remote whose flows hold most of the pairs
	pairCount := tunnelNatAddressCount * count
	start := int(self.drawEntryWithLock())*count + int(self.drawWithLock(first, count)) - first
	for i := range pairCount {
		pair := (start + i) % pairCount
		if entry, port := uint8(pair/count), uint16(first+pair%count); free(entry, port) {
			return entry, port, true
		}
	}
	return 0, 0, false
}

// Ends a flow, and gives back its own charge; the tables keep theirs.
func (self *tunnelNatPorts) removeWithLock(flow *tunnelNatPortFlow) {
	delete(self.flows, flow.key)
	returnKey := flow.returnKey()
	if self.returns[returnKey] == flow {
		delete(self.returns, returnKey)
	}
	if flow.key.protocol == ipProtocolNumberTcp {
		self.tcpFlowCount -= 1
	}
	self.removedFlowCount += 1
	if self.memory.budget != nil && 0 < self.memory.flowByteCount {
		self.memory.budget.Uncount(self.memory.flowByteCount)
	}
}

// Remakes the tables at the size of the flows they hold once a cap's worth of
// flows has ended since they were made. Go's maps keep their size once
// grown, and the tombstones a stream of ended flows leaves in them grow them
// further: offered thirty-two times its cap, a full table of 954 flows that
// was never remade held 537 bytes for each flow of its cap, where remade
// tables of 1,022 to 2,339 flows offered 128 times their cap held at most 313
// (TestTunnelNatFlowMemory). The remade tables are charged for the flows they
// hold, and the old tables' charge for more is given back. A copy of each
// map, once a cap's worth of flows has ended: once in sixteen evictions of a
// full table.
func (self *tunnelNatPorts) remakeTablesWithLock() {
	if self.removedFlowCount < self.maxFlowCount {
		return
	}
	self.makeTablesWithLock()
}

// Makes the tables anew for the flows they hold, and gives back the old
// tables' charge for more.
func (self *tunnelNatPorts) makeTablesWithLock() {
	self.removedFlowCount = 0
	flows := make(map[tunnelNatPortKey]*tunnelNatPortFlow, len(self.flows))
	for key, flow := range self.flows {
		flows[key] = flow
	}
	returns := make(map[tunnelNatPortReturnKey]*tunnelNatPortFlow, len(self.returns))
	for key, flow := range self.returns {
		returns[key] = flow
	}
	self.flows, self.returns = flows, returns
	// the next eviction makes candidates for the flows the table holds then
	self.evictionCandidates = nil
	if self.memory.budget != nil && len(self.flows) < self.tableChargedFlowCount {
		self.memory.budget.Uncount(ByteCount(self.tableChargedFlowCount-len(self.flows)) * self.memory.tableByteCount)
	}
	self.tableChargedFlowCount = len(self.flows)
}

// Counts what a new flow's open allocates, before it opens. The ledger never
// refuses it: a tunnel nat flow is small work, counted only, and the table's
// count cap bounds the flows (see the file comment).
func (self *tunnelNatPorts) countOpenWithLock() {
	if self.memory.budget != nil && 0 < self.memory.openByteCount {
		self.memory.budget.Count(self.memory.openByteCount)
	}
}

// Gives back an open's count when no flow opened.
func (self *tunnelNatPorts) uncountOpenWithLock() {
	if self.memory.budget != nil && 0 < self.memory.openByteCount {
		self.memory.budget.Uncount(self.memory.openByteCount)
	}
}

// Adds a new flow to the table, which has room for it, keeping from its open's
// reservation (reserveOpenWithLock) the flow's own charge, and the tables'
// for one more flow when the tables hold more than they have held, and giving
// back the rest.
func (self *tunnelNatPorts) addWithLock(flow *tunnelNatPortFlow) {
	self.remakeTablesWithLock()
	self.flows[flow.key] = flow
	self.returns[flow.returnKey()] = flow
	if flow.key.protocol == ipProtocolNumberTcp {
		self.tcpFlowCount += 1
	}
	if self.memory.budget == nil {
		return
	}
	kept := self.memory.flowByteCount
	if self.tableChargedFlowCount < len(self.flows) {
		self.tableChargedFlowCount = len(self.flows)
		kept += self.memory.tableByteCount
	}
	if given := self.memory.openByteCount - kept; 0 < given {
		self.memory.budget.Uncount(given)
	}
}

// Records a packet of a flow, sent or received, with a TCP segment's flags.
func (self *tunnelNatPorts) observeWithLock(flow *tunnelNatPortFlow, flags byte, egress bool, now time.Time) {
	flow.observe(flags, egress, now)
}

// The most TCP connections the table holds: fifteen sixteenths of it, so the
// last sixteenth is DNS's and the other UDP flows'.
func (self *tunnelNatPorts) tcpMaxFlowCount() int {
	return self.maxFlowCount - self.maxFlowCount/16
}

// Whether a new flow, of TCP when tcp, finds the table or its TCP share full.
func (self *tunnelNatPorts) fullWithLock(tcp bool) (full bool, tcpFull bool) {
	tcpFull = tcp && self.tcpMaxFlowCount() <= self.tcpFlowCount
	return tcpFull || self.maxFlowCount <= len(self.flows), tcpFull
}

// Drops the expired flows, at most once a sweep interval while the table has
// room (makeRoomWithLock).
func (self *tunnelNatPorts) sweepWithLock(now time.Time) {
	self.sweepTime = now
	for _, flow := range self.flows {
		if flow.expired(now, &self.settings) {
			self.removeWithLock(flow)
		}
	}
}

// Drops the expired flows of a full table and, when the table, or the TCP
// share for a new connection (tcp), is still full, evicts the cheapest flows
// to lose (evictWithLock), in one pass over the flows where the sweep and the
// eviction's scan took one each. A flow's expiry and rank depend on the flow
// and now alone, so the pass ranks each flow that does not expire as a scan
// after the sweep would, and drops and evicts the same flows in the same
// order: the expired as the map gives them, then the evicted, cheapest first.
// The eviction takes the TCP connections alone when the TCP share is full
// after the drop, and whenever the table is still full that is tcpFull, the
// share before the drop: a drop leaves a table that held at most its cap
// below it, so a table still full is full by its TCP share, and a drop only
// lowers the share's count. The pass ranks within the candidates' capacity
// alone, so it allocates nothing. When that is too small, or the table held
// more than its cap, a scan after the pass ranks the flows as before
// (evictWithLock), so the candidates grow only where that scan grew them.
func (self *tunnelNatPorts) sweepEvictWithLock(now time.Time, tcp bool, tcpFull bool) {
	self.sweepTime = now
	candidates := self.evictionCandidates[:0]
	var leastActiveLive *tunnelNatPortFlow
	// every flow left is ranked
	ranked := true
	for _, flow := range self.flows {
		if flow.expired(now, &self.settings) {
			self.removeWithLock(flow)
			continue
		}
		if !ranked || tcpFull && flow.key.protocol != ipProtocolNumberTcp {
			continue
		}
		if rank := flow.evictionRank(now, &self.settings); rank < tunnelNatPortLiveRank {
			if len(candidates) == cap(candidates) {
				ranked = false
				continue
			}
			candidates = append(candidates, tunnelNatPortEvictionCandidate{flow: flow, rank: rank})
		} else if leastActiveLive == nil || flow.activeTime.Before(leastActiveLive.activeTime) {
			leastActiveLive = flow
		}
	}
	full, tcpFullAfter := self.fullWithLock(tcp)
	if !full || !ranked || tcpFullAfter != tcpFull {
		// keep the capacity, not the flows
		clear(candidates)
		if full {
			self.evictWithLock(now, tcpFullAfter)
		}
		return
	}
	self.evictRankedWithLock(candidates, leastActiveLive)
}

// Evicts, of the TCP connections alone when tcpOnly, the cheapest flows to
// lose by their recent activity (see the file comment): a sixteenth of the cap
// by count of the closed, unanswered and idle flows, the least recently active
// first within a rank, or when the table holds none of those, the least
// recently active live flow. A pass of its own over the flows, for a full
// table whose drop could not rank them (sweepEvictWithLock).
func (self *tunnelNatPorts) evictWithLock(now time.Time, tcpOnly bool) {
	candidates := self.evictionCandidates[:0]
	var leastActiveLive *tunnelNatPortFlow
	for _, flow := range self.flows {
		if tcpOnly && flow.key.protocol != ipProtocolNumberTcp {
			continue
		}
		if rank := flow.evictionRank(now, &self.settings); rank < tunnelNatPortLiveRank {
			candidates = append(candidates, tunnelNatPortEvictionCandidate{flow: flow, rank: rank})
		} else if leastActiveLive == nil || flow.activeTime.Before(leastActiveLive.activeTime) {
			leastActiveLive = flow
		}
	}
	self.evictRankedWithLock(candidates, leastActiveLive)
}

// Evicts the cheapest of the ranked candidates, a sixteenth of the cap, the
// least recently active first within a rank, or when there are none
// leastActiveLive. candidates is evictionCandidates appended to: its capacity
// is kept for the next eviction, and none of its flows.
func (self *tunnelNatPorts) evictRankedWithLock(candidates []tunnelNatPortEvictionCandidate, leastActiveLive *tunnelNatPortFlow) {
	if len(candidates) == 0 {
		// every flow is live: the one least recently active goes
		if leastActiveLive != nil {
			self.removeWithLock(leastActiveLive)
		}
		return
	}
	slices.SortFunc(candidates, func(a tunnelNatPortEvictionCandidate, b tunnelNatPortEvictionCandidate) int {
		if a.rank != b.rank {
			return a.rank - b.rank
		}
		return a.flow.activeTime.Compare(b.flow.activeTime)
	})
	for _, candidate := range candidates[:min(len(candidates), max(1, self.maxFlowCount/16))] {
		self.removeWithLock(candidate.flow)
	}
	// keep the capacity, not the flows
	clear(candidates)
	self.evictionCandidates = candidates[:0]
}

// Makes room for a new flow, of TCP when tcp: drops the expired flows, at
// most once a sweep interval and whenever the table or the TCP share is full,
// and when it is still full evicts the cheapest flows to lose (see the file
// comment), a full table in one pass over its flows (sweepEvictWithLock).
// False only when it found nothing to evict.
func (self *tunnelNatPorts) makeRoomWithLock(now time.Time, tcp bool) bool {
	full, tcpFull := self.fullWithLock(tcp)
	if !full {
		if self.settings.SweepInterval <= now.Sub(self.sweepTime) {
			self.sweepWithLock(now)
		}
		return true
	}
	self.sweepEvictWithLock(now, tcp, tcpFull)
	full, _ = self.fullWithLock(tcp)
	return !full
}

// The flow that one segment, datagram or ping the device sends belongs to,
// opening it when it is new: the first datagram or ping of a tuple, or a SYN
// without ACK, on a tuple with no live flow or with a flow another ISN opened.
// flags and seq are a TCP segment's, and needIpv4Id says the packet is an
// IPv4 datagram without DF. Returns what the packet takes from the flow. False
// drops the packet: a TCP segment other than an opening SYN with no flow,
// which reports noConnection unless it is a reset, or a new flow with no room
// or no pair free. A closed table drops every packet and reports nothing.
func (self *tunnelNatPorts) egressFlow(mapping *tunnelNatMapping, key tunnelNatPortKey, ipv4 bool, flags byte, seq uint32, needIpv4Id bool, now time.Time) (leave tunnelNatPortLeave, ok bool, noConnection bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.closed || mapping.retired {
		return tunnelNatPortLeave{}, false, false
	}
	tcp := key.protocol == ipProtocolNumberTcp
	opening := tcp && flags&(tcpFlagSyn|tcpFlagAck) == tcpFlagSyn
	flow := self.flows[key]
	if flow != nil && (flow.expired(now, &self.settings) || opening && flow.synSeq != seq) {
		self.removeWithLock(flow)
		flow = nil
	}
	if flow == nil {
		if tcp && !opening {
			return tunnelNatPortLeave{}, false, flags&tcpFlagRst == 0
		}
		// the open's count, before anything is evicted for it
		self.countOpenWithLock()
		if !self.makeRoomWithLock(now, tcp) {
			self.uncountOpenWithLock()
			return tunnelNatPortLeave{}, false, false
		}
		entryIndex, port, ok := self.allocateWithLock(key.protocol, key.remote.addr)
		if !ok {
			self.uncountOpenWithLock()
			return tunnelNatPortLeave{}, false, false
		}
		flow = &tunnelNatPortFlow{
			key:   key,
			entry: entryIndex,
			port:  port,
			ipv4:  ipv4,
		}
		if tcp {
			flow.timestampOffset = newTcpTimestampOffset()
			flow.synSeq = seq
		}
		if ipv4 {
			flow.ipv4IdKey, flow.ipv4IdNext = newTunnelNatIpv4Ids()
		}
		self.addWithLock(flow)
	}
	self.observeWithLock(flow, flags, true, now)
	leave = tunnelNatPortLeave{
		entry:           flow.entryAddr(),
		port:            flow.port,
		timestampOffset: flow.timestampOffset,
	}
	if needIpv4Id {
		leave.ipv4Id = flow.nextIpv4Id()
	}
	return leave, true, false
}

// The live flow of key, without touching it. Callers hold stateLock.
func (self *tunnelNatPorts) peekEgressWithLock(key tunnelNatPortKey, now time.Time) (*tunnelNatPortFlow, bool) {
	flow := self.flows[key]
	if flow == nil || flow.expired(now, &self.settings) {
		return nil, false
	}
	return flow, true
}

// The live flow that holds entry and port toward remote. Callers hold
// stateLock.
func (self *tunnelNatPorts) peekReturnWithLock(
	protocol ipProtocolNumber,
	entry uint8,
	port uint16,
	remote tunnelNatPortEndpoint,
	now time.Time,
) (*tunnelNatPortFlow, bool) {
	flow := self.returns[tunnelNatPortReturnKey{protocol: protocol, entry: entry, port: port, remote: remote.addr}]
	if flow == nil || flow.key.remote.port != remote.port || flow.expired(now, &self.settings) {
		return nil, false
	}
	return flow, true
}

// The entry, an index in its family's list, of a listed address field, 4 or
// 16 bytes.
func tunnelNatPortEntryOf(ip []byte) (uint8, bool) {
	var index int
	var ok bool
	if len(ip) == 4 {
		index, ok = tunnelNatIpv4Index(ip)
	} else {
		index, ok = tunnelNatIpv6Index(ip)
	}
	return uint8(index), ok
}

// Ends every flow from local, whose mapping ended.
func (self *tunnelNatPorts) forget(mapping *tunnelNatMapping) {
	addr := mapping.local.As16()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	// Retire even a snapshot already read by a sender before the last unmap.
	mapping.retired = true
	for _, flow := range self.flows {
		if flow.key.local.addr == addr {
			self.removeWithLock(flow)
		}
	}
}

// Ends every flow and gives back the tables, with everything counted for
// both; egressFlow opens none from here on.
func (self *tunnelNatPorts) close() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		return
	}
	self.closed = true
	for _, flow := range self.flows {
		self.removeWithLock(flow)
	}
	self.makeTablesWithLock()
}

// Where a TCP, UDP, ICMP or ICMPv6 header keeps its checksum.
func tunnelNatPortChecksumOffset(protocol ipProtocolNumber) int {
	switch protocol {
	case ipProtocolNumberTcp:
		return 16
	case ipProtocolNumberUdp:
		return 6
	}
	return 2
}

// Whether transport holds a whole TCP, UDP or echo header.
func tunnelNatPortHeaderWhole(protocol ipProtocolNumber, transport []byte) bool {
	if protocol == ipProtocolNumberTcp {
		return TcpHeaderSizeWithoutExtensions <= len(transport)
	}
	return 8 <= len(transport)
}

// Where a header's port fields are, 0 when it has none: a TCP or UDP header's
// source and destination ports, or an echo message's identifier for both, the
// device's side and the remote's (which has none, at 0). A quote need only
// reach them.
func tunnelNatPortFields(protocol ipProtocolNumber, ipv4 bool, transport []byte) (source int, destination int, end int, ok bool) {
	switch protocol {
	case ipProtocolNumberTcp, ipProtocolNumberUdp:
		return 0, 2, 4, true
	case ipProtocolNumberIcmp4, ipProtocolNumberIcmp6:
		if (protocol == ipProtocolNumberIcmp4) != ipv4 || len(transport) == 0 {
			return 0, 0, 0, false
		}
		request, reply := tunnelNatEchoTypes(ipv4)
		if transport[0] != request && transport[0] != reply {
			return 0, 0, 0, false
		}
		return 4, 4, 6, true
	}
	return 0, 0, 0, false
}

// Sets the port at transport[at:at+2], 0 for the source or 2 for the
// destination, and repairs the header's checksum when transport reaches it, a
// quote's possibly not. A zero UDP checksum over IPv4 means none and stays
// zero, and a computed zero UDP checksum is sent as all ones (RFC 768).
func tunnelNatPortSet(protocol ipProtocolNumber, ipv4 bool, transport []byte, at int, port uint16) {
	var prior [2]byte
	copy(prior[:], transport[at:at+2])
	binary.BigEndian.PutUint16(transport[at:at+2], port)
	checksumAt := tunnelNatPortChecksumOffset(protocol)
	if len(transport) < checksumAt+2 {
		return
	}
	checksum := binary.BigEndian.Uint16(transport[checksumAt : checksumAt+2])
	if protocol == ipProtocolNumberUdp && ipv4 && checksum == 0 {
		return
	}
	updated := incrementalChecksum(checksum, prior[:], transport[at:at+2])
	if protocol == ipProtocolNumberUdp && updated == 0 {
		updated = 0xffff
	}
	binary.BigEndian.PutUint16(transport[checksumAt:checksumAt+2], updated)
}

// What the port mapping reads of an IP header chain: the address fields, and
// the upper-layer protocol and where its header starts.
type tunnelNatPortHeaders struct {
	ipv4              bool
	protocol          ipProtocolNumber
	sourceOffset      int
	destinationOffset int
	addrSize          int
	transportOffset   int
	// where the packet ends: its length, or for a quote what of it is there
	end int
	// a fragment other than the first, with no upper-layer header
	laterFragment bool
}

func (self *tunnelNatPortHeaders) source(packet []byte) []byte {
	return packet[self.sourceOffset : self.sourceOffset+self.addrSize]
}

func (self *tunnelNatPortHeaders) destination(packet []byte) []byte {
	return packet[self.destinationOffset : self.destinationOffset+self.addrSize]
}

func (self *tunnelNatPortHeaders) transport(packet []byte) []byte {
	return packet[self.transportOffset:self.end]
}

// Parses a packet, or an ICMP error's quote of one, which may stop anywhere
// past its IP header. Allocation free.
func tunnelNatPortParse(packet []byte, quote bool) (headers tunnelNatPortHeaders, ok bool) {
	if len(packet) == 0 {
		return
	}
	switch packet[0] >> 4 {
	case 4:
		if len(packet) < Ipv4HeaderSizeWithoutExtensions {
			return
		}
		headerSize := int(packet[0]&0x0f) * 4
		end := int(binary.BigEndian.Uint16(packet[2:4]))
		if quote {
			end = min(end, len(packet))
		}
		if headerSize < Ipv4HeaderSizeWithoutExtensions || end < headerSize || len(packet) < end {
			return
		}
		headers.ipv4 = true
		headers.protocol = ipProtocolNumber(packet[9])
		headers.sourceOffset = ipv4SourceOffset
		headers.destinationOffset = ipv4DestinationOffset
		headers.addrSize = 4
		headers.transportOffset = headerSize
		headers.end = end
		headers.laterFragment = binary.BigEndian.Uint16(packet[6:8])&0x1fff != 0
		return headers, true
	case 6:
		if len(packet) < Ipv6HeaderSize {
			return
		}
		end := Ipv6HeaderSize + int(binary.BigEndian.Uint16(packet[4:6]))
		if quote {
			end = min(end, len(packet))
		}
		if len(packet) < end {
			return
		}
		walk, walkOk := walkIpv6NatHeaders(packet, end)
		if !walkOk {
			return
		}
		headers.protocol = walk.protocol
		headers.sourceOffset = ipv6SourceOffset
		headers.destinationOffset = ipv6DestinationOffset
		headers.addrSize = 16
		headers.transportOffset = walk.transportOffset
		headers.end = end
		headers.laterFragment = walk.laterFragment
		return headers, true
	}
	return
}

// The quote of an ICMP or ICMPv6 error, and its headers. isError is false for
// any other message, which carries no quote to follow.
func tunnelNatPortIcmpErrorQuote(headers *tunnelNatPortHeaders, packet []byte) (quote []byte, quoteHeaders tunnelNatPortHeaders, isError bool, ok bool) {
	icmp := headers.transport(packet)
	if len(icmp) < 8 {
		// too short to be an error; the address rewrite judges it
		return nil, quoteHeaders, false, true
	}
	if headers.ipv4 {
		switch icmp[0] {
		case 3, 11, 12: // destination unreachable, time exceeded, parameter problem
		default:
			return nil, quoteHeaders, false, true
		}
	} else {
		switch icmp[0] {
		case 1, 2, 3, 4: // destination unreachable, packet too big, time exceeded, parameter problem
		default:
			return nil, quoteHeaders, false, true
		}
	}
	quote = icmp[8:]
	quoteHeaders, ok = tunnelNatPortParse(quote, true)
	if !ok || quoteHeaders.ipv4 != headers.ipv4 {
		return nil, quoteHeaders, true, false
	}
	// a quote's upper-layer header starts on an even offset of the message,
	// which the ICMP checksum repair relies on
	if quoteHeaders.transportOffset%2 != 0 {
		return nil, quoteHeaders, true, false
	}
	return quote, quoteHeaders, true, true
}

// Sets the port at a quoted TCP or UDP header's at, with the quoted checksum
// when the quote reaches it, and repairs the ICMP checksum for both.
func tunnelNatPortSetQuoted(icmp []byte, quoteHeaders *tunnelNatPortHeaders, quote []byte, at int, port uint16) {
	transport := quoteHeaders.transport(quote)
	prefix := min(len(transport), TcpHeaderSizeWithoutExtensions) &^ 1
	var before [TcpHeaderSizeWithoutExtensions]byte
	copy(before[:], transport[:prefix])
	tunnelNatPortSet(quoteHeaders.protocol, quoteHeaders.ipv4, transport, at, port)
	binary.BigEndian.PutUint16(icmp[2:4], incrementalChecksum(
		binary.BigEndian.Uint16(icmp[2:4]), before[:prefix], transport[:prefix],
	))
}

// Gives a TCP or UDP packet the device sends from a held address its flow's
// port, a ping (an echo request) its flow's identifier, or an ICMP error the
// device sends about one of its flows the flow's port in its quote, and
// returns the flow's entry, which the address rewrite that follows gives the
// packet. Reports false to drop the packet: it belongs to no flow (a protocol
// with no ports, an ICMP message that is neither a ping nor an error, an error
// about a flow the nat does not hold, whose quote would show the device's
// port, or a fragment, which leaves by TunnelNat.egressFragments), it is
// truncated, or no pair is free. noConnection reports a TCP segment, not a
// reset, of no connection the nat holds. reassembled says the packet is a
// datagram the fragment gate reassembled, whose fragments take an IPv4 id
// whatever its flags. Rewrites in place.
func (self *tunnelNatPorts) egress(mapping *tunnelNatMapping, packet []byte, reassembled bool, now time.Time) (leave tunnelNatPortLeave, ok bool, noConnection bool) {
	if self.beforeEgressLockForTest != nil {
		self.beforeEgressLockForTest()
	}
	headers, ok := tunnelNatPortParse(packet, false)
	if !ok || headers.laterFragment || isIpFragmentPacket(packet) {
		return tunnelNatPortLeave{}, false, false
	}
	transport := headers.transport(packet)
	needIpv4Id := headers.ipv4 && (reassembled || tunnelNatIpv4NeedsId(packet))
	switch headers.protocol {
	case ipProtocolNumberTcp, ipProtocolNumberUdp:
		if !tunnelNatPortHeaderWhole(headers.protocol, transport) {
			return tunnelNatPortLeave{}, false, false
		}
		var flags byte
		var seq uint32
		if headers.protocol == ipProtocolNumberTcp {
			flags = transport[13]
			seq = binary.BigEndian.Uint32(transport[4:8])
		}
		key := tunnelNatPortKey{
			protocol: headers.protocol,
			local:    tunnelNatPortEndpointOf(headers.source(packet), transport[0:2]),
			remote:   tunnelNatPortEndpointOf(headers.destination(packet), transport[2:4]),
		}
		leave, ok, noConnection := self.egressFlow(mapping, key, headers.ipv4, flags, seq, needIpv4Id, now)
		if !ok {
			return tunnelNatPortLeave{}, false, noConnection
		}
		tunnelNatPortSet(headers.protocol, headers.ipv4, transport, 0, leave.port)
		return leave, true, false
	case ipProtocolNumberIcmp4, ipProtocolNumberIcmp6:
		if (headers.protocol == ipProtocolNumberIcmp4) != headers.ipv4 {
			return tunnelNatPortLeave{}, false, false
		}
		if request, _ := tunnelNatEchoTypes(headers.ipv4); 0 < len(transport) && transport[0] == request {
			if !tunnelNatPortHeaderWhole(headers.protocol, transport) {
				return tunnelNatPortLeave{}, false, false
			}
			key := tunnelNatPortKey{
				protocol: headers.protocol,
				local:    tunnelNatPortEndpointOf(headers.source(packet), transport[4:6]),
				remote:   tunnelNatPortEndpointOf(headers.destination(packet), nil),
			}
			leave, ok, _ := self.egressFlow(mapping, key, headers.ipv4, 0, 0, needIpv4Id, now)
			if !ok {
				return tunnelNatPortLeave{}, false, false
			}
			tunnelNatPortSet(headers.protocol, headers.ipv4, transport, 4, leave.port)
			return leave, true, false
		}
		leave, ok := self.egressQuote(mapping, &headers, packet, needIpv4Id, now)
		return leave, ok, false
	}
	return tunnelNatPortLeave{}, false, false
}

// An ICMP or ICMPv6 error the device sends quotes a packet it received, from
// the remote to its own address and port, or a reply to its ping: the quote's
// port or identifier becomes the flow's, and what the error takes from the
// flow is returned: the flow's entry, and when needIpv4Id the next of its
// IPv4 ids. False drops the message: it is no error, or it quotes no flow the
// nat holds, or too little of one to name it.
func (self *tunnelNatPorts) egressQuote(mapping *tunnelNatMapping, headers *tunnelNatPortHeaders, packet []byte, needIpv4Id bool, now time.Time) (tunnelNatPortLeave, bool) {
	quote, quoteHeaders, isError, ok := tunnelNatPortIcmpErrorQuote(headers, packet)
	if !isError || !ok || quoteHeaders.laterFragment {
		return tunnelNatPortLeave{}, false
	}
	transport := quoteHeaders.transport(quote)
	sourceAt, destinationAt, end, ok := tunnelNatPortFields(quoteHeaders.protocol, quoteHeaders.ipv4, transport)
	if !ok || len(transport) < end {
		return tunnelNatPortLeave{}, false
	}
	key := tunnelNatPortKey{
		protocol: quoteHeaders.protocol,
		local:    tunnelNatPortEndpointOf(quoteHeaders.destination(quote), transport[destinationAt:destinationAt+2]),
		remote:   tunnelNatPortEndpointOf(quoteHeaders.source(quote), transport[sourceAt:sourceAt+2]),
	}
	if tunnelNatPortEcho(quoteHeaders.protocol) {
		key.remote.port = 0
	}
	self.stateLock.Lock()
	if mapping.retired {
		self.stateLock.Unlock()
		return tunnelNatPortLeave{}, false
	}
	flow, ok := self.peekEgressWithLock(key, now)
	var leave tunnelNatPortLeave
	if ok {
		leave.entry = flow.entryAddr()
		leave.port = flow.port
		if needIpv4Id {
			leave.ipv4Id = flow.nextIpv4Id()
		}
	}
	self.stateLock.Unlock()
	if !ok {
		return tunnelNatPortLeave{}, false
	}
	tunnelNatPortSetQuoted(headers.transport(packet), &quoteHeaders, quote, destinationAt, leave.port)
	return leave, true
}

// Restores the destination port of a TCP or UDP packet to an entry, the
// identifier of an echo reply to one, or the quoted port or identifier of an
// ICMP error about one of the device's flows, to the flow's, and returns the
// flow's local address, which the address restore that follows gives the
// packet, with a TCP flow's timestamp offset. Reports false to drop the
// packet: no live flow holds its entry and port, it is truncated, it belongs
// to no flow (a protocol with no ports, an ICMP message that is neither a
// reply nor an error, or a fragment, which returns by
// TunnelNat.returnFragment), or it is an echo request, since nothing pings a
// device through its tunnel. Rewrites in place.
func (self *tunnelNatPorts) restore(packet []byte, now time.Time) (local netip.Addr, timestampOffset uint32, tcp bool, ok bool) {
	headers, ok := tunnelNatPortParse(packet, false)
	if !ok || headers.laterFragment || isIpFragmentPacket(packet) {
		return netip.Addr{}, 0, false, false
	}
	entry, ok := tunnelNatPortEntryOf(headers.destination(packet))
	if !ok {
		return netip.Addr{}, 0, false, false
	}
	transport := headers.transport(packet)
	switch headers.protocol {
	case ipProtocolNumberTcp, ipProtocolNumberUdp:
		if !tunnelNatPortHeaderWhole(headers.protocol, transport) {
			return netip.Addr{}, 0, false, false
		}
		var flags byte
		if headers.protocol == ipProtocolNumberTcp {
			flags = transport[13]
		}
		remote := tunnelNatPortEndpointOf(headers.source(packet), transport[0:2])
		local, localPort, timestampOffset, ok := self.restorePort(headers.protocol, entry, binary.BigEndian.Uint16(transport[2:4]), remote, flags, now)
		if !ok {
			return netip.Addr{}, 0, false, false
		}
		tunnelNatPortSet(headers.protocol, headers.ipv4, transport, 2, localPort)
		return local, timestampOffset, headers.protocol == ipProtocolNumberTcp, true
	case ipProtocolNumberIcmp4, ipProtocolNumberIcmp6:
		if (headers.protocol == ipProtocolNumberIcmp4) != headers.ipv4 || len(transport) == 0 {
			return netip.Addr{}, 0, false, false
		}
		request, reply := tunnelNatEchoTypes(headers.ipv4)
		switch transport[0] {
		case request:
			return netip.Addr{}, 0, false, false
		case reply:
			if !tunnelNatPortHeaderWhole(headers.protocol, transport) {
				return netip.Addr{}, 0, false, false
			}
			remote := tunnelNatPortEndpointOf(headers.source(packet), nil)
			local, identifier, _, ok := self.restorePort(headers.protocol, entry, binary.BigEndian.Uint16(transport[4:6]), remote, 0, now)
			if !ok {
				return netip.Addr{}, 0, false, false
			}
			tunnelNatPortSet(headers.protocol, headers.ipv4, transport, 4, identifier)
			return local, 0, false, true
		}
		local, ok := self.restoreQuote(&headers, packet, now)
		return local, 0, false, ok
	}
	return netip.Addr{}, 0, false, false
}

// The device's address and port of the live flow that holds entry and port
// toward remote, which a reply with flags keeps alive, and a TCP flow's
// timestamp offset.
func (self *tunnelNatPorts) restorePort(
	protocol ipProtocolNumber,
	entry uint8,
	port uint16,
	remote tunnelNatPortEndpoint,
	flags byte,
	now time.Time,
) (netip.Addr, uint16, uint32, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	flow, ok := self.peekReturnWithLock(protocol, entry, port, remote, now)
	if !ok {
		return netip.Addr{}, 0, 0, false
	}
	self.observeWithLock(flow, flags, false, now)
	return flow.localAddr(), flow.key.local.port, flow.timestampOffset, true
}

// An ICMP or ICMPv6 error to an entry quotes a packet that left the device,
// from the flow's entry and port or identifier to the remote: the quote's
// port becomes the device's, and the flow's local address is returned. The
// address restore requires the quote's source to be the error's destination.
// False drops the message: it is no error, or no live flow holds the quoted
// entry and port, or the quote is too short to name one.
func (self *tunnelNatPorts) restoreQuote(headers *tunnelNatPortHeaders, packet []byte, now time.Time) (netip.Addr, bool) {
	quote, quoteHeaders, isError, ok := tunnelNatPortIcmpErrorQuote(headers, packet)
	if !isError || !ok || quoteHeaders.laterFragment {
		return netip.Addr{}, false
	}
	transport := quoteHeaders.transport(quote)
	sourceAt, destinationAt, end, ok := tunnelNatPortFields(quoteHeaders.protocol, quoteHeaders.ipv4, transport)
	if !ok || len(transport) < end {
		return netip.Addr{}, false
	}
	entry, ok := tunnelNatPortEntryOf(quoteHeaders.source(quote))
	if !ok {
		return netip.Addr{}, false
	}
	remote := tunnelNatPortEndpointOf(quoteHeaders.destination(quote), transport[destinationAt:destinationAt+2])
	if tunnelNatPortEcho(quoteHeaders.protocol) {
		remote.port = 0
	}
	self.stateLock.Lock()
	flow, ok := self.peekReturnWithLock(quoteHeaders.protocol, entry, binary.BigEndian.Uint16(transport[sourceAt:sourceAt+2]), remote, now)
	var local netip.Addr
	var port uint16
	if ok {
		local = flow.localAddr()
		port = flow.key.local.port
	}
	self.stateLock.Unlock()
	if !ok {
		return netip.Addr{}, false
	}
	tunnelNatPortSetQuoted(headers.transport(packet), &quoteHeaders, quote, sourceAt, port)
	return local, true
}

// The flow key of a path from the device's side.
func tunnelNatPortPathKey(ipPath *IpPath) (tunnelNatPortKey, bool) {
	protocol, ok := tunnelNatPortPathProtocol(ipPath.Protocol, ipPath.Version)
	if !ok {
		return tunnelNatPortKey{}, false
	}
	local, ok := tunnelNatPortPathEndpoint(ipPath.SourceIp, ipPath.SourcePort)
	if !ok {
		return tunnelNatPortKey{}, false
	}
	remote, ok := tunnelNatPortPathEndpoint(ipPath.DestinationIp, ipPath.DestinationPort)
	if !ok {
		return tunnelNatPortKey{}, false
	}
	return tunnelNatPortKey{protocol: protocol, local: local, remote: remote}, true
}

// The entry and port the flow of a path from a held address leaves by, while
// the flow is live.
func (self *tunnelNatPorts) pathEntry(ipPath *IpPath, now time.Time) (netip.Addr, uint16, bool) {
	key, ok := tunnelNatPortPathKey(ipPath)
	if !ok {
		return netip.Addr{}, 0, false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	flow, ok := self.peekEgressWithLock(key, now)
	if !ok {
		return netip.Addr{}, 0, false
	}
	return flow.entryAddr(), flow.port, true
}

// The device's address and port of a path endpoint at a listed address, ip
// and port, whose other end is remote, while its flow is live: a delivered
// path's source, or a received one's destination.
func (self *tunnelNatPorts) pathLocal(
	protocol IpProtocol,
	version int,
	ip net.IP,
	port int,
	remoteIp net.IP,
	remotePort int,
	now time.Time,
) (netip.Addr, int, bool) {
	protocolNumber, ok := tunnelNatPortPathProtocol(protocol, version)
	if !ok || port < 0 || 0xffff < port {
		return netip.Addr{}, 0, false
	}
	_, addr, ok := tunnelNatPathAddr(ip)
	if !ok {
		return netip.Addr{}, 0, false
	}
	_, entry, ok := tunnelNatEntry(addr)
	if !ok {
		return netip.Addr{}, 0, false
	}
	remote, ok := tunnelNatPortPathEndpoint(remoteIp, remotePort)
	if !ok {
		return netip.Addr{}, 0, false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	flow, ok := self.peekReturnWithLock(protocolNumber, uint8(entry), uint16(port), remote, now)
	if !ok {
		return netip.Addr{}, 0, false
	}
	return flow.localAddr(), int(flow.key.local.port), true
}

// Sets the port of a fragment of a UDP datagram: the source port on egress,
// the destination port on return. Only the first fragment holds the UDP
// header, whose checksum, over the whole datagram, is repaired; a later
// fragment is left as it is. False for a first fragment whose UDP header is
// not whole.
func tunnelNatSetFragmentPort(fragment []byte, egress bool, port uint16) bool {
	headers, ok := tunnelNatPortParse(fragment, false)
	if !ok {
		return false
	}
	if headers.laterFragment {
		return true
	}
	transport := headers.transport(fragment)
	if headers.protocol != ipProtocolNumberUdp || !tunnelNatPortHeaderWhole(headers.protocol, transport) {
		return false
	}
	at := 2
	if egress {
		at = 0
	}
	tunnelNatPortSet(headers.protocol, headers.ipv4, transport, at, port)
	return true
}

// The port a TCP or UDP packet leaves from, or the identifier of an echo
// request, as an IpPath holds it. False for any other packet, and for a
// fragment other than the first.
func tunnelNatPacketSourcePort(packet []byte) (int, bool) {
	headers, ok := tunnelNatPortParse(packet, false)
	if !ok || headers.laterFragment {
		return 0, false
	}
	transport := headers.transport(packet)
	switch headers.protocol {
	case ipProtocolNumberTcp, ipProtocolNumberUdp:
		if len(transport) < 4 {
			return 0, false
		}
		return int(binary.BigEndian.Uint16(transport[0:2])), true
	case ipProtocolNumberIcmp4, ipProtocolNumberIcmp6:
		request, _ := tunnelNatEchoTypes(headers.ipv4)
		if (headers.protocol == ipProtocolNumberIcmp4) != headers.ipv4 || len(transport) < 8 || transport[0] != request {
			return 0, false
		}
		return int(binary.BigEndian.Uint16(transport[4:6])), true
	}
	return 0, false
}
