package connect

// The tunnel nat: every connection a device opens leaves its tuns from an
// address of one reserved list, drawn at random for that connection with a
// port, or a ping's identifier, drawn with it, by a source nat applied where
// packets enter the multi client (ip_remote_multi_client_tunnel_nat.go), the
// one boundary every provider-bound packet crosses. The source is rewritten
// before the packet enters the transport, and on return the destination, with
// an ICMP error's quote, is restored before delivery.
//
// A tun's local address was the source of every packet it sent, and the multi
// client handed each packet unchanged to whichever provider of the window
// carried the flow. The app's OS tun sends from 10.a.b.150, whose /24 follows
// the device's lans (TunnelLocalIpv4), and each gVisor tun (the upgrade mux,
// the sockets, a probe, a hosted device's tun) from an address the process
// pools hand out per tun. Either marked the device's flows at every slot of
// its window, which let colluding providers link the slots that the window's
// per-slot identities keep apart. The tuns keep their own addresses, so
// nothing on the device changes.
//
// The list is 8 IPv4 and 8 IPv6 addresses the pools never hand out:
//   - 10.0.0.2 to 10.0.0.9, the first leases of 10.0.0.0/24, the most common
//     home lan, so a provider reads a source like any client's. They are
//     outside the 169.254.0.0/16 pool, and never host 150, the host of every
//     TunnelLocalIpv4 address.
//   - fd00:7572:6e65:1::2 to fd00:7572:6e65:1::9, the same hosts in subnet 1
//     of the tunnel's own /48 (sdk tunnel_address_ipv6.go), beside the app
//     tun's fd00:7572:6e65::2 in subnet 0 and outside the fd75:726e:6574::/64
//     pool.
//
// Each connection draws its address uniformly at random (crypto/rand) from
// its family's eight when it opens, with its port, and holds the pair for its
// life (tunnel_nat_ports.go). Nothing feeds the draw, no device, client or
// account id and no destination, so two connections of one device show
// unrelated addresses and ports. No two live connections of a device to one
// remote address share an address and a port.
//
// Map tells the nat a tun's local addresses before the tun's first packet.
// Egress drops a packet from any source the nat does not hold (default deny),
// counted by family: sent, it would show a provider an address of the
// device's, unscrubbed. Such a drop is usually a tun that skipped its Map, so
// it is never silent: the nat logs it at most once an interval per family
// (TunnelNatSettings.UnheldSourceDropLogInterval), with the counts and the
// family and no address, and the multi client counts it in its packet stats
// (PacketStats.TunnelNatUnheldIpv4DropPacketCount and its siblings). No tun
// may take a listed address. A datagram the device fragments leaves whole
// from its flow's address: the multi client reassembles it first, and
// egressFragments rewrites every fragment. A fragment returning to the device
// is restored by the path of the datagram it belongs to (returnFragment).
//
// Per-packet checks read an immutable set of the held addresses through an
// atomic pointer; Map and unmap replace it under stateLock. The flows live in
// the port table, under its own lock. Safe for concurrent use.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// The length of each family's reserved list.
const tunnelNatAddressCount = 8

// The first host of each reserved list; entry i is host tunnelNatFirstHost+i.
const tunnelNatFirstHost = 2

// The reserved lists, by entry.
var (
	tunnelNatIpv4Addresses = func() (addresses [tunnelNatAddressCount]netip.Addr) {
		for i := range addresses {
			addresses[i] = netip.AddrFrom4([4]byte{10, 0, 0, byte(tunnelNatFirstHost + i)})
		}
		return
	}()
	tunnelNatIpv6Addresses = func() (addresses [tunnelNatAddressCount]netip.Addr) {
		for i := range addresses {
			addresses[i] = netip.AddrFrom16([16]byte{
				0xfd, 0x00, 0x75, 0x72, 0x6e, 0x65, 0x00, 0x01,
				0, 0, 0, 0, 0, 0, 0, byte(tunnelNatFirstHost + i),
			})
		}
		return
	}()
)

// TunnelNatAddresses returns the reserved list, IPv4 first. The slice is new.
func TunnelNatAddresses() []netip.Addr {
	addresses := make([]netip.Addr, 0, 2*tunnelNatAddressCount)
	addresses = append(addresses, tunnelNatIpv4Addresses[:]...)
	return append(addresses, tunnelNatIpv6Addresses[:]...)
}

// IsTunnelNatAddress reports whether addr is in the reserved list.
func IsTunnelNatAddress(addr netip.Addr) bool {
	_, _, ok := tunnelNatEntry(addr)
	return ok
}

// The family (0 for IPv4, 1 for IPv6) and entry of a reserved address.
func tunnelNatEntry(addr netip.Addr) (family int, index int, ok bool) {
	addr = addr.Unmap()
	if addr.Is4() {
		bytes := addr.As4()
		index, ok = tunnelNatIpv4Index(bytes[:])
		return 0, index, ok
	}
	if addr.Is6() && addr.Zone() == "" {
		bytes := addr.As16()
		index, ok = tunnelNatIpv6Index(bytes[:])
		return 1, index, ok
	}
	return 0, 0, false
}

// The entry of a 4 byte IPv4 address field. Allocation free.
func tunnelNatIpv4Index(ip []byte) (int, bool) {
	if ip[0] != 10 || ip[1] != 0 || ip[2] != 0 ||
		ip[3] < tunnelNatFirstHost || tunnelNatFirstHost+tunnelNatAddressCount <= ip[3] {
		return 0, false
	}
	return int(ip[3]) - tunnelNatFirstHost, true
}

// The entry of a 16 byte IPv6 address field. Allocation free.
func tunnelNatIpv6Index(ip []byte) (int, bool) {
	first := tunnelNatIpv6Addresses[0].As16()
	for i := 0; i < 15; i += 1 {
		if ip[i] != first[i] {
			return 0, false
		}
	}
	if ip[15] < tunnelNatFirstHost || tunnelNatFirstHost+tunnelNatAddressCount <= ip[15] {
		return 0, false
	}
	return int(ip[15]) - tunnelNatFirstHost, true
}

// A family with more held addresses than this is looked up in a set rather
// than scanned. A device holds a handful: its platform tun, its upgrade mux,
// its sockets' tun, a probe's, and on a proxy one for each WireGuard peer.
const tunnelNatHeldScanCount = 8

// One continuous hold of an address. A remap after the last release gets a
// fresh generation, even when a sender still has the old snapshot.
type tunnelNatMapping struct {
	local   netip.Addr
	holders int  // guarded by the nat's state lock
	retired bool // guarded by the port table's state lock
}

// The local addresses the nat holds, by family, and for a family with more
// than tunnelNatHeldScanCount of them, the same as a set. Immutable once
// published.
type tunnelNatHeld struct {
	locals [2][]*tunnelNatMapping
	sets   [2]map[netip.Addr]*tunnelNatMapping
}

// The held generation of local, or nil. Allocation free.
func (self *tunnelNatHeld) mapping(family int, local netip.Addr) *tunnelNatMapping {
	if set := self.sets[family]; set != nil {
		return set[local]
	}
	for _, held := range self.locals[family] {
		if held.local == local {
			return held
		}
	}
	return nil
}

// The entry of family at index.
func tunnelNatEntryAddr(family int, index int) netip.Addr {
	if family == 0 {
		return tunnelNatIpv4Addresses[index]
	}
	return tunnelNatIpv6Addresses[index]
}

// TunnelNat sends a device's connections from the reserved list. See the file
// comment. A nil TunnelNat maps nothing and passes every packet as it is.
type TunnelNat struct {
	stateLock sync.Mutex
	// each held local address, with how many holders share it
	localMappings map[netip.Addr]*tunnelNatMapping
	held          atomic.Pointer[tunnelNatHeld]
	// each flow's address and port, and each TCP connection's timestamp
	// offset for the scrub of the header fields the device's stacks write,
	// which runs in the same pass as each rewrite (tunnel_nat_ports.go,
	// ip_tunnel_scrub.go)
	ports *tunnelNatPorts
	// packets Egress dropped for a source the nat does not hold: IPv4, IPv6,
	// and anything that is neither (tunnelNatUnheldFamily)
	unheldDropCounts [3]atomic.Uint64
	// the log line of unheld drops, by the family of unheldDropCounts, each
	// once an interval; nil when the line is off
	unheldDropLogThrottles [3]*logThrottle
	// unheldDropCounts at each family's last line
	unheldDropLoggedCounts [3]atomic.Uint64
	log                    Logger
	// packets Egress dropped from a held address: a TCP segment of no
	// connection the nat holds, a new flow with no room or no address and port
	// free, a packet of no flow, or one it could not rewrite whole
	mappedDropCount atomic.Uint64
}

// TunnelNatMaxFlowCount is the most flows a TunnelNat holds, by default and at
// most (tunnel_nat_ports.go): about 4.5 MiB at 264 to 313 bytes a flow.
const TunnelNatMaxFlowCount = tunnelNatPortMaxFlowCount

// TunnelNatSettings configures a TunnelNat. Construct with
// DefaultTunnelNatSettings and change what differs.
type TunnelNatSettings struct {
	// The most flows the nat holds, for a host that bounds a device's memory
	// below the default: a full table evicts as one at the default does, a
	// sixteenth of its cap, the cheapest first. A count that is not positive,
	// or is above TunnelNatMaxFlowCount, takes TunnelNatMaxFlowCount. With a
	// MemoryBudget the cap is what the ledger holds, at most this.
	MaxFlowCount int
	// Idle lifetime of a connection. Outlasts the provider's idle reaper
	// so a live connection keeps its port. Non-positive uses the default.
	TcpIdleTimeout time.Duration
	// Idle lifetime after reset or both closes, allowing final retransmits.
	// Non-positive uses the default.
	TcpCloseTimeout time.Duration
	// Idle time after which eviction ranks a flow with unanswered ones,
	// matching the provider's reaper. Non-positive uses the default.
	TcpReapTimeout time.Duration
	// Idle lifetime of datagrams and pings. Non-positive uses the default.
	UdpIdleTimeout time.Duration
	// Shorter idle lifetime of answered name queries to clear lookup bursts.
	// Non-positive uses the default.
	DnsAnsweredTimeout time.Duration
	// Minimum interval between idle sweeps on open while the table has room.
	// A full table always sweeps. Non-positive uses the default.
	SweepInterval time.Duration
	// The ledger the nat's flows are counted in, a share of its device's
	// memory (tunnel_nat_ports.go, "Memory"). A new flow counts
	// FlowOpenMemoryByteCount before it opens and keeps FlowMemoryByteCount,
	// and FlowTableMemoryByteCount while the tables grow, so the nat's cap is
	// the ledger's total, less an open, over their sum. The ledger never
	// refuses a flow (owner 2026-12-19: count all, limit the big; a flow is
	// small work): the cap, a plain count, bounds the table, and a live flow's
	// packets count nothing. The ledger's total is read once, at
	// construction. Nil counts nothing, and MaxFlowCount alone caps the table.
	MemoryBudget *TransferMemoryBudget
	// The heap one flow holds for its life, its own state: the flow, 88
	// bytes in a 96-byte allocation (TestTunnelNatFlowMemory). Given back
	// when the flow ends: expired, evicted, ended with its tun's mapping, or
	// replaced by a new connection on its tuple. Non-positive counts none.
	FlowMemoryByteCount ByteCount
	// The heap the nat's tables hold for each flow they have held at once
	// since they were made: the flow's entry in each of the two maps, at the
	// load a map that has just grown has, and grown again where the
	// tombstones of evicted and expired flows grew it, and its entry in the
	// eviction's candidates, 16 bytes. The tables are remade once a cap's
	// worth of flows has ended (tunnel_nat_ports.go remakeTablesWithLock), so
	// that growth is bounded: a full table at the sdk's caps of 1,022 to
	// 2,339 flows, offered up to 128 times its cap, held 264 to 313 bytes for
	// each flow of its cap with the flow and its candidate; at caps of 1,000
	// to 3,300, a cap's worth of flows offered past a full table, up to 382
	// (TestTunnelNatFlowMemory). 352 bytes, 448 with the flow's own. Go's maps
	// keep their size once grown, so this is held until the tables are
	// remade or the nat is closed (Close). Non-positive counts none.
	FlowTableMemoryByteCount ByteCount
	// The heap a new flow's open allocates: the flow, its map entries and
	// their share of each map's growth, and the draws of its address, port
	// and ids. 338 to 511 bytes measured a flow over 1,000 to 3,300 flows
	// opened, 429 to 480 to the sdk's caps (TestTunnelNatFlowMemory; 455 at
	// the iOS packet tunnel's sdk bound,
	// TestMemoryBoundScratchProviderTunnelNatFlowOpenAllocation). 576 bytes.
	// Counted before a flow opens, what the flow keeps (FlowMemoryByteCount
	// and FlowTableMemoryByteCount) taken from it and the rest given back
	// once it has opened. At least the two it keeps.
	FlowOpenMemoryByteCount ByteCount
	// How often, at most, the nat logs the packets Egress dropped from a
	// source it does not hold, once for each family (IPv4, IPv6, and anything
	// that is neither), an unguarded Info line (log.go: abnormal behavior).
	// The first drop of a family logs at once. A minute, as the other
	// throttled lines of a sustained fault (log_throttle.go): a tun that
	// skipped its Map drops every packet it sends, and one line a minute names
	// the fault without flooding the log. Non-positive turns the line off;
	// the drops are still counted.
	UnheldSourceDropLogInterval time.Duration
	// Nil resolves to DefaultLogger() at construction.
	Log Logger
}

// DefaultTunnelNatSettings returns new settings for a TunnelNat on every call.
func DefaultTunnelNatSettings() *TunnelNatSettings {
	return &TunnelNatSettings{
		MaxFlowCount:                TunnelNatMaxFlowCount,
		TcpIdleTimeout:              15 * time.Minute,
		TcpCloseTimeout:             60 * time.Second,
		TcpReapTimeout:              300 * time.Second,
		UdpIdleTimeout:              5 * time.Minute,
		DnsAnsweredTimeout:          30 * time.Second,
		SweepInterval:               30 * time.Second,
		FlowMemoryByteCount:         96,
		FlowTableMemoryByteCount:    352,
		FlowOpenMemoryByteCount:     576,
		UnheldSourceDropLogInterval: 1 * time.Minute,
	}
}

// NewTunnelNat returns a TunnelNat with the default settings, which holds up
// to TunnelNatMaxFlowCount flows.
func NewTunnelNat() *TunnelNat {
	return NewTunnelNatWithSettings(DefaultTunnelNatSettings())
}

// NewTunnelNatWithMaxFlowCount returns a TunnelNat with the default settings
// but for its cap of maxFlowCount flows (TunnelNatSettings.MaxFlowCount).
func NewTunnelNatWithMaxFlowCount(maxFlowCount int) *TunnelNat {
	settings := DefaultTunnelNatSettings()
	settings.MaxFlowCount = maxFlowCount
	return NewTunnelNatWithSettings(settings)
}

// NewTunnelNatWithSettings returns a TunnelNat with settings.
func NewTunnelNatWithSettings(settings *TunnelNatSettings) *TunnelNat {
	self := &TunnelNat{
		localMappings: map[netip.Addr]*tunnelNatMapping{},
		ports:         newTunnelNatPorts(*settings),
		log:           loggerOrDefault(settings.Log),
	}
	if 0 < settings.UnheldSourceDropLogInterval {
		for family := range self.unheldDropLogThrottles {
			self.unheldDropLogThrottles[family] = newLogThrottle(settings.UnheldSourceDropLogInterval)
		}
	}
	self.held.Store(&tunnelNatHeld{})
	return self
}

// MaxFlowCount returns the most flows the nat holds: its settings'
// MaxFlowCount, or with a MemoryBudget what the ledger holds, at most that.
func (self *TunnelNat) MaxFlowCount() int {
	if self == nil {
		return 0
	}
	return self.ports.maxFlowCount
}

// Map holds each local address until unmap, so that what it sends leaves from
// the reserved list. It takes at most one address per family, and maps all or
// nothing: it errors, mapping nothing, for an address that is invalid, zoned,
// or listed. unmap is idempotent; a local address mapped twice is held until
// both unmap, and its flows end with its last holder. Map a tun before its
// first packet: Egress drops what a source it does not hold sends.
func (self *TunnelNat) Map(localAddresses []netip.Addr) (unmap func(), err error) {
	if self == nil {
		return nil, errors.New("tunnel nat: no tunnel nat")
	}
	var familyLocals [2]netip.Addr
	for _, local := range localAddresses {
		local = local.Unmap()
		if !local.IsValid() || local.Zone() != "" {
			return nil, fmt.Errorf("tunnel nat: local address %s cannot be mapped", local)
		}
		if IsTunnelNatAddress(local) {
			return nil, fmt.Errorf("tunnel nat: local address %s is listed", local)
		}
		family := 0
		if local.Is6() {
			family = 1
		}
		if familyLocals[family].IsValid() {
			return nil, fmt.Errorf("tunnel nat: more than one local address of the family of %s", local)
		}
		familyLocals[family] = local
	}
	if !familyLocals[0].IsValid() && !familyLocals[1].IsValid() {
		return nil, errors.New("tunnel nat: no local address")
	}

	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	var mapped []netip.Addr
	for _, local := range familyLocals {
		if local.IsValid() {
			mapping := self.localMappings[local]
			if mapping == nil {
				mapping = &tunnelNatMapping{local: local}
				self.localMappings[local] = mapping
			}
			mapping.holders += 1
			mapped = append(mapped, local)
		}
	}
	self.publishWithLock()

	var once sync.Once
	unmap = func() {
		once.Do(func() {
			self.release(mapped)
		})
	}
	return unmap, nil
}

// Publishes the held addresses. Callers hold stateLock.
func (self *TunnelNat) publishWithLock() {
	next := &tunnelNatHeld{}
	for local, mapping := range self.localMappings {
		family := 0
		if local.Is6() {
			family = 1
		}
		next.locals[family] = append(next.locals[family], mapping)
	}
	for family, locals := range next.locals {
		if tunnelNatHeldScanCount < len(locals) {
			set := make(map[netip.Addr]*tunnelNatMapping, len(locals))
			for _, local := range locals {
				set[local.local] = local
			}
			next.sets[family] = set
		}
	}
	self.held.Store(next)
}

// Drops one holder of each local address; an address left with none is no
// longer held, and its flows end with it.
func (self *TunnelNat) release(locals []netip.Addr) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, local := range locals {
		mapping := self.localMappings[local]
		mapping.holders -= 1
		if 0 < mapping.holders {
			continue
		}
		delete(self.localMappings, local)
		// a later mapping of the address starts fresh
		self.ports.forget(mapping)
	}
	self.publishWithLock()
}

// Ends every flow, whoever mapped its source, and gives back the flows'
// tables, with all the nat counts in its ledger. For the nat's owner, once
// its multi clients have closed: the tables keep their size while the nat
// lives, and a tun may never unmap, so a nat no one sends through would hold
// both for as long as anything references its owner. A packet that comes after
// it, a send already past its multi client's close, is dropped: it opens no
// flow, and Egress counts it as one from a held source with no room. Map and
// unmap still work, and hold nothing but the addresses. Idempotent, and safe
// for concurrent use as the rest is.
func (self *TunnelNat) Close() {
	if self == nil {
		return
	}
	self.ports.close()
}

// Holds reports whether the nat holds a local address, for tests and logs.
func (self *TunnelNat) Holds(local netip.Addr) bool {
	if self == nil {
		return false
	}
	local = local.Unmap()
	family := 0
	if local.Is6() {
		family = 1
	}
	return self.held.Load().mapping(family, local) != nil
}

// Bind a send to the generation holding its source before parsing the flow.
func (self *TunnelNat) heldMapping(packet []byte) *tunnelNatMapping {
	family := tunnelNatUnheldFamily(packet)
	var local netip.Addr
	switch family {
	case 0:
		if Ipv4HeaderSizeWithoutExtensions <= len(packet) {
			local = netip.AddrFrom4([4]byte(packet[ipv4SourceOffset : ipv4SourceOffset+4]))
		}
	case 1:
		if Ipv6HeaderSize <= len(packet) {
			local = netip.AddrFrom16([16]byte(packet[ipv6SourceOffset : ipv6SourceOffset+16]))
		}
	}
	if local.IsValid() {
		if mapping := self.held.Load().mapping(family, local); mapping != nil {
			return mapping
		}
	}
	self.dropUnheld(family, 1)
	return nil
}

// The family a packet from a source the nat does not hold is counted by, the
// index of unheldDropCounts: 0 for IPv4, 1 for IPv6, and 2 for anything that
// is neither, or no packet at all.
func tunnelNatUnheldFamily(packet []byte) int {
	if len(packet) == 0 {
		return 2
	}
	switch packet[0] >> 4 {
	case 4:
		return 0
	case 6:
		return 1
	default:
		return 2
	}
}

// The family token of each unheld family in a log line: literal, since a
// redacted log rewrites an address of either family to one opaque shape
// (control_family.go controlDialFamilyLine).
var tunnelNatUnheldFamilyNames = [3]string{"4", "6", "other"}

// Counts count packets of family dropped from a source the nat does not hold,
// and logs them at most once an interval per family: how many it dropped
// since the family's last line and in all. The line names no address, since
// a source the nat does not hold is the device's own, unscrubbed. Allocation
// free unless it logs.
func (self *TunnelNat) dropUnheld(family int, count int) {
	if count <= 0 {
		return
	}
	total := self.unheldDropCounts[family].Add(uint64(count))
	throttle := self.unheldDropLogThrottles[family]
	if throttle == nil {
		return
	}
	if ok, _ := throttle.Allow(time.Now()); !ok {
		return
	}
	// one caller wins each interval; the count at the last line only
	// advances, so the counts since stay disjoint whatever order the winners
	// of two intervals reach here in
	logged := &self.unheldDropLoggedCounts[family]
	previous := logged.Load()
	for previous < total && !logged.CompareAndSwap(previous, total) {
		previous = logged.Load()
	}
	if total <= previous {
		return
	}
	since := total - previous
	self.log.Infof(
		"[tnat]dropped packets from a source no tun mapped: family=%s, %d since the last report, %d in all\n",
		tunnelNatUnheldFamilyNames[family],
		since,
		total,
	)
}

// Rewrites the source of a packet, and the quoted destination of an ICMP error,
// to entry.
func tunnelNatRewriteSource(packet []byte, entry netip.Addr) bool {
	if entry.Is4() {
		return rewriteIpv4Addr(packet, ipv4SourceOffset, entry, ipv4DestinationOffset)
	}
	return rewriteIpv6Addr(packet, ipv6SourceOffset, entry, ipv6DestinationOffset)
}

// Restores the destination of a packet, and the quoted source of an ICMP
// error, to local.
func tunnelNatRewriteDestination(packet []byte, local netip.Addr) bool {
	if local.Is4() {
		return rewriteIpv4Addr(packet, ipv4DestinationOffset, local, ipv4SourceOffset)
	}
	return rewriteIpv6Addr(packet, ipv6DestinationOffset, local, ipv6SourceOffset)
}

// Egress gives a packet from a held local address its flow's address and port
// (tunnel_nat_ports.go): a TCP segment, a UDP datagram or a ping, or an ICMP
// error about one, whose quote follows. Reports false to drop the packet,
// which a nil TunnelNat never does:
//   - It is from a source the nat does not hold, whatever it is: an address no
//     tun mapped (a tun that skipped its Map, a peer attached without one, a
//     platform's fallback address, a socket bound to a lan address), a listed
//     address, a family with no mapping, or no IP packet at all. Sent, it
//     would show a provider an address of the device's, unscrubbed. Counted by
//     family (UnheldSourceDropCounts), and logged at most once an interval per
//     family (TunnelNatSettings.UnheldSourceDropLogInterval).
//   - It is from a held address but belongs to no flow (a TCP segment of a
//     connection the nat does not hold, a protocol with no ports, a fragment,
//     which leaves by egressFragments), has no room or no address and port
//     free, or could not be rewritten whole (MappedSourceDropCount).
//
// Rewrites in place.
func (self *TunnelNat) Egress(packet []byte) bool {
	return self.egress(packet) == tunnelNatEgressLeft
}

// What egress made of a packet the device sends.
type tunnelNatEgressResult int

const (
	// it leaves, rewritten
	tunnelNatEgressLeft tunnelNatEgressResult = iota
	// it is dropped (see Egress)
	tunnelNatEgressDropped
	// it is dropped, a TCP segment, not a reset, of no connection the nat
	// holds, such as a connection idle past its flow's life sends: its socket
	// is owed the reset a provider that holds no such connection sends (ip.go
	// tcpRstForOrphan), so that it fails at once rather than retransmitting
	// into silence (PROXYDRAIN1.md section 3.5)
	tunnelNatEgressNoConnection
	// it is dropped, from a source the nat does not hold (see Egress), and
	// counted by family (dropUnheld)
	tunnelNatEgressUnheld
)

// Egress, saying why a packet is dropped where its sender is owed an answer.
// Rewrites in place.
func (self *TunnelNat) egress(packet []byte) tunnelNatEgressResult {
	if self == nil {
		return tunnelNatEgressLeft
	}
	mapping := self.heldMapping(packet)
	if mapping == nil {
		return tunnelNatEgressUnheld
	}
	leave, ok, noConnection := self.ports.egress(mapping, packet, false, time.Now())
	if !ok || !tunnelNatRewriteSource(packet, leave.entry) {
		self.mappedDropCount.Add(1)
		if noConnection {
			return tunnelNatEgressNoConnection
		}
		return tunnelNatEgressDropped
	}
	tunnelScrubEgress(packet, leave.timestampOffset, leave.ipv4Id)
	return tunnelNatEgressLeft
}

// admitFragment reports whether the nat holds the source of a fragment the
// device sends, which waits for its datagram's other fragments and then leaves
// with them (egressFragments). A fragment from a source the nat does not hold
// is dropped, and counted, as Egress drops any packet from one.
func (self *TunnelNat) admitFragment(packet []byte) (*tunnelNatMapping, bool) {
	if self == nil {
		return nil, true
	}
	mapping := self.heldMapping(packet)
	return mapping, mapping != nil
}

// egressFragments gives the fragments of one datagram from a held local
// address its flow's address and port, as Egress gives a whole datagram.
// reassembled is the datagram the multi client's fragment gate reassembled
// from them; it is rewritten too. Every fragment leaves from the flow's
// address, the first with the flow's port, so the provider reassembles them as
// one datagram. An IPv4 datagram's fragments take one id, the next of their
// flow's (tunnel_nat_ports.go), and an IPv6 datagram's keep the one the gate
// drew for them (ip_ipv6_fragment.go), so the device's own never shows; an
// IPv6 fragment's flow label is cleared. Anything but tunnelNatEgressLeft
// drops them all; as egress reports for a whole segment,
// tunnelNatEgressNoConnection reports a TCP segment, not a reset, of no
// connection the nat holds, whose socket is owed a reset, and leaves the
// datagram and its fragments as they were. tunnelNatEgressUnheld reports a
// source the nat no longer holds, each fragment counted. Rewrites in place.
func (self *TunnelNat) egressFragments(reassembled []byte, fragments [][]byte) tunnelNatEgressResult {
	return self.egressMappedFragments(nil, reassembled, fragments)
}

// A generation captured at the fragment gate must still own the address
// when reassembly completes and when the port table admits the send.
func (self *TunnelNat) egressMappedFragments(admitted *tunnelNatMapping, reassembled []byte, fragments [][]byte) tunnelNatEgressResult {
	if self == nil {
		return tunnelNatEgressLeft
	}
	mapping := self.heldMapping(reassembled)
	if mapping != nil && admitted != nil && admitted != mapping {
		self.dropUnheld(tunnelNatUnheldFamily(reassembled), len(fragments))
		return tunnelNatEgressUnheld
	}
	if mapping == nil {
		// every fragment is dropped, and the datagram counted one
		self.dropUnheld(tunnelNatUnheldFamily(reassembled), len(fragments)-1)
		return tunnelNatEgressUnheld
	}
	for _, fragment := range fragments {
		if len(fragment) == 0 || fragment[0]>>4 != reassembled[0]>>4 {
			self.mappedDropCount.Add(1)
			return tunnelNatEgressDropped
		}
	}
	leave, ok, noConnection := self.ports.egress(mapping, reassembled, true, time.Now())
	if !ok {
		self.mappedDropCount.Add(1)
		if noConnection {
			return tunnelNatEgressNoConnection
		}
		return tunnelNatEgressDropped
	}
	port, ok := tunnelNatPacketSourcePort(reassembled)
	if !ok || !tunnelNatRewriteSource(reassembled, leave.entry) {
		self.mappedDropCount.Add(1)
		return tunnelNatEgressDropped
	}
	for _, fragment := range fragments {
		if !tunnelNatSetFragmentPort(fragment, true, uint16(port)) || !tunnelNatRewriteSource(fragment, leave.entry) {
			self.mappedDropCount.Add(1)
			return tunnelNatEgressDropped
		}
		if fragment[0]>>4 == 4 {
			// one id for the datagram, the next of its flow's
			setIpv4Identification(fragment[:int(fragment[0]&0x0f)*4], leave.ipv4Id)
		}
		tunnelScrubEgress(fragment, 0, 0)
	}
	return tunnelNatEgressLeft
}

// MappedSourceDropCount returns how many packets Egress dropped from a held
// address: a TCP segment of no connection the nat holds (a stale segment of
// an ended one), a packet of no flow, a new flow with no room or no address
// and port free, or a packet it could not rewrite whole.
func (self *TunnelNat) MappedSourceDropCount() uint64 {
	if self == nil {
		return 0
	}
	return self.mappedDropCount.Load()
}

// UnheldSourceDropCounts returns how many packets Egress dropped for a source
// the nat does not hold, by family, and how many were no IP packet.
func (self *TunnelNat) UnheldSourceDropCounts() (ipv4 uint64, ipv6 uint64, other uint64) {
	if self == nil {
		return 0, 0, 0
	}
	return self.unheldDropCounts[0].Load(), self.unheldDropCounts[1].Load(), self.unheldDropCounts[2].Load()
}

// Whether a packet's destination is a listed address: a return to one of the
// device's flows, or nothing the nat lets through.
func tunnelNatToEntry(packet []byte) bool {
	switch packet[0] >> 4 {
	case 4:
		if len(packet) < Ipv4HeaderSizeWithoutExtensions {
			return false
		}
		_, ok := tunnelNatIpv4Index(packet[ipv4DestinationOffset : ipv4DestinationOffset+4])
		return ok
	case 6:
		if len(packet) < Ipv6HeaderSize {
			return false
		}
		_, ok := tunnelNatIpv6Index(packet[ipv6DestinationOffset : ipv6DestinationOffset+16])
		return ok
	}
	return false
}

// Return restores a packet to a listed address to the flow it answers: its
// destination to the flow's local address and port, with an ICMP error's
// quote. Every packet to an address that is not listed passes untouched.
// Reports false when a packet to a listed address answers no live flow (an
// echo request among them: nothing pings a device through its tunnel), is a
// fragment, which returns by returnFragment, or could not be restored whole:
// drop it. Rewrites in place.
func (self *TunnelNat) Return(packet []byte) bool {
	if self == nil || len(packet) == 0 || !tunnelNatToEntry(packet) {
		return true
	}
	local, timestampOffset, tcp, ok := self.ports.restore(packet, time.Now())
	if !ok {
		return false
	}
	if tcp {
		tunnelScrubIngress(packet, timestampOffset)
	}
	return tunnelNatRewriteDestination(packet, local)
}

// returnFragment restores a fragment of a datagram to a listed address, which
// the multi client reassembled and delivers fragment by fragment with the
// datagram's path, ipPath, in either direction: the fragment's destination
// becomes the flow's local address, and the first fragment's port the
// device's. A packet that is no fragment returns as Return restores it.
// Reports false to drop it. Rewrites in place.
func (self *TunnelNat) returnFragment(packet []byte, ipPath *IpPath) bool {
	if self == nil || len(packet) == 0 || !tunnelNatToEntry(packet) {
		return true
	}
	if !isIpFragmentPacket(packet) {
		return self.Return(packet)
	}
	headers, ok := tunnelNatPortParse(packet, false)
	if !ok || ipPath == nil {
		return false
	}
	entry := net.IP(headers.destination(packet))
	remote := net.IP(headers.source(packet))
	var entryPort, remotePort int
	switch {
	case ipPath.DestinationIp.Equal(entry) && ipPath.SourceIp.Equal(remote):
		entryPort, remotePort = ipPath.DestinationPort, ipPath.SourcePort
	case ipPath.SourceIp.Equal(entry) && ipPath.DestinationIp.Equal(remote):
		entryPort, remotePort = ipPath.SourcePort, ipPath.DestinationPort
	default:
		return false
	}
	if ipPath.Protocol != IpProtocolUdp {
		return false
	}
	if headers.laterFragment {
		local, _, ok := self.ports.pathLocal(ipPath.Protocol, ipPath.Version, entry, entryPort, remote, remotePort, time.Now())
		return ok && tunnelNatRewriteDestination(packet, local)
	}
	// The gate delivers a complete datagram in offset order. Only the
	// first fragment has ports and records the reply, as a whole packet does.
	transport := headers.transport(packet)
	index, ok := tunnelNatPortEntryOf(entry)
	if !ok || headers.protocol != ipProtocolNumberUdp || !tunnelNatPortHeaderWhole(headers.protocol, transport) ||
		int(binary.BigEndian.Uint16(transport[:2])) != remotePort || int(binary.BigEndian.Uint16(transport[2:4])) != entryPort {
		return false
	}
	endpoint := tunnelNatPortEndpointOf(remote, transport[:2])
	local, port, _, ok := self.ports.restorePort(headers.protocol, index, uint16(entryPort), endpoint, 0, time.Now())
	if !ok {
		return false
	}
	tunnelNatPortSet(headers.protocol, headers.ipv4, transport, 2, port)
	return tunnelNatRewriteDestination(packet, local)
}

// The family and address of an IpPath address, 4 or 16 bytes.
func tunnelNatPathAddr(ip net.IP) (int, netip.Addr, bool) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return 0, netip.Addr{}, false
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return 0, addr, true
	}
	return 1, addr, true
}

// ReturnPath restores a delivered path: an endpoint at a listed address becomes
// the local address and port of the live flow it names, the source first,
// since a delivery carries its flow's egress orientation. Returns ipPath
// itself when nothing changes, else a copy.
func (self *TunnelNat) ReturnPath(ipPath *IpPath) *IpPath {
	if self == nil || ipPath == nil {
		return ipPath
	}
	now := time.Now()
	if local, localPort, ok := self.ports.pathLocal(ipPath.Protocol, ipPath.Version, ipPath.SourceIp, ipPath.SourcePort, ipPath.DestinationIp, ipPath.DestinationPort, now); ok {
		restored := *ipPath
		restored.SourceIp = net.IP(local.AsSlice())
		restored.SourcePort = localPort
		return &restored
	}
	if local, localPort, ok := self.ports.pathLocal(ipPath.Protocol, ipPath.Version, ipPath.DestinationIp, ipPath.DestinationPort, ipPath.SourceIp, ipPath.SourcePort, now); ok {
		restored := *ipPath
		restored.DestinationIp = net.IP(local.AsSlice())
		restored.DestinationPort = localPort
		return &restored
	}
	return ipPath
}

// EgressPath maps a path from a held local address to its live flow's address
// and port. Returns ipPath itself when nothing changes, else a copy.
func (self *TunnelNat) EgressPath(ipPath *IpPath) *IpPath {
	if self == nil || ipPath == nil {
		return ipPath
	}
	entry, port, ok := self.ports.pathEntry(ipPath, time.Now())
	if !ok {
		return ipPath
	}
	mapped := *ipPath
	mapped.SourceIp = net.IP(entry.AsSlice())
	mapped.SourcePort = int(port)
	return &mapped
}

// Maps a path's source in place, in the address bytes the path holds, to its
// live flow's address and port. For paths that own their addresses, such as a
// packet group's canonical path, after the group's packets are rewritten.
func (self *TunnelNat) egressPathInPlace(ipPath *IpPath) {
	if self == nil || ipPath == nil {
		return
	}
	entry, port, ok := self.ports.pathEntry(ipPath, time.Now())
	if !ok {
		return
	}
	ipPath.SourcePort = int(port)
	if entry.Is4() {
		bytes := entry.As4()
		copy(ipPath.SourceIp[len(ipPath.SourceIp)-4:], bytes[:])
	} else {
		bytes := entry.As16()
		copy(ipPath.SourceIp, bytes[:])
	}
}
