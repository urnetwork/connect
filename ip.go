package connect

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"math"
	"math/bits"
	mathrand "math/rand/v2"
	"net"
	"net/netip"
	"os"
	// "runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	// "google.golang.org/protobuf/proto"

	"gvisor.dev/gvisor/pkg/tcpip/checksum"

	"github.com/urnetwork/connect/protocol"
)

// implements user-space NAT (UNAT) and packet inspection
// The UNAT emulates a raw socket using user-space sockets.

// use 0 for deadlock testing
const defaultIpBufferSize = 1024

// Every inner IP packetizer and native tunnel defaults to the IPv6 minimum
// link MTU. Carrier selection still uses the complete encoded Transfer size:
// H3 falls back to its reliable stream when one DATAGRAM cannot fit it.
const DefaultMtu = 1280

// Native interfaces and provider packetizers share one default. A smaller
// configured path or peer MSS remains a per-flow restriction.
const DefaultTunnelMtu = DefaultMtu
const Ipv4HeaderSizeWithoutExtensions = 20
const Ipv6HeaderSize = 40
const UdpHeaderSize = 8
const TcpHeaderSizeWithoutExtensions = 20

// RFC 9293 section 3.7.1 defines the send MSS when the peer omits its option.
const tcpDefaultIpv4Mss = 536
const tcpDefaultIpv6Mss = 1220

const debugVerifyHeaders = false

// send from a raw socket
// note `ipProtocol` is not supplied. The implementation must do a packet inspection to determine protocol
// `provideMode` is the relationship between the source and this device
type SendPacketFunction func(provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool

// receive into a raw socket. ipPath is the canonical outbound flow identity
// (client→server), while packet retains its actual wire direction
// (server→client on a normal return). A callee that needs the packet's source
// or destination must inspect packet rather than infer its direction from
// ipPath. Both are read-only for the duration of the callback. A callee that
// retains packet must call MessagePoolShareReadOnly; a callee that needs a
// mutable path must clone it. The callback runs inline and must not block,
// except when it is the documented final device-TUN injection boundary.
//
// Borrows the packet: the caller still owns it after the callback returns.
type ReceivePacketFunction func(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte)

// receive a batch of packets from one flow (same source, provideMode, ipPath)
// in a single call, so a consumer can coalesce them (see the provider return
// path, which packs the batch into one wire Pack). The packet buffers are
// read-only and valid only for the duration of the callback. A callee that
// retains one must call MessagePoolShareReadOnly before returning. It has the
// same inline/nonblocking contract and final device-TUN exception as
// ReceivePacketFunction.
type ReceivePacketsFunction func(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packets [][]byte)

// Identifies the provider return's recovery promise after failed admission. It
// is deliberately independent of the wire protocol: socket data stays retained,
// internal controls can be regenerated, and arbitrary public callbacks make no
// recovery promise.
type receiveRecoveryMode int

const (
	receiveRecoveryModeNonblocking receiveRecoveryMode = iota
	receiveRecoveryModeTcpSocket
	// A per-flow TCP worker may wait for bounded Transfer admission without
	// blocking a shared receive callback. Its control is regenerable, so it
	// does not retain data ownership past the ordinary ACK lifetime.
	receiveRecoveryModeDedicatedTcpControl
	// A synthesized ACK, reset, or unreachable response is safe to refuse
	// without blocking its producer: the peer's retry elicits another response.
	// Keep that promise distinct from arbitrary public callbacks.
	receiveRecoveryModeRegenerableControl
	// A prepaid socket read owns one datagram while a shared, nonblocking
	// provider actor waits for reliable Transfer ownership.
	receiveRecoveryModePreparedDatagram
)

// Only a producer dedicated to one TCP flow may propagate bounded Transfer
// admission pressure. Keeping this classification in one place prevents a new
// producer from gaining a blocking callback merely because its packet is TCP.
func (self receiveRecoveryMode) waitsForProviderReturnAdmission() bool {
	return self == receiveRecoveryModeTcpSocket || self == receiveRecoveryModeDedicatedTcpControl
}

// These owners can recover a refused send without treating it as delivered.
func (self receiveRecoveryMode) providerReturnUpstreamRecoverable() bool {
	return self.waitsForProviderReturnAdmission() || self == receiveRecoveryModeRegenerableControl ||
		self == receiveRecoveryModePreparedDatagram
}

// Internal provider delivery retains the receiver-visible transfer identity
// and recovery ownership while the public callback stays source-compatible.
type receiveTransferPacketFunction func(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	recoveryMode receiveRecoveryMode,
	ipPath *IpPath,
	packet []byte,
)

// Internal provider batch callbacks receive one flow's borrowed packet list
// and the recovery ownership shared by every packet in it.
type receiveTransferPacketsFunction func(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	recoveryMode receiveRecoveryMode,
	ipPath *IpPath,
	packets [][]byte,
)

// Internal batch delivery reports whether a keyed consumer borrowed the list.
type receiveTransferPacketsBatchFunction func(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	recoveryMode receiveRecoveryMode,
	ipPath *IpPath,
	packets [][]byte,
) (batched bool)

// Internal TCP lifecycle delivery carries the authenticated source and the
// canonical outbound tuple. Both are borrowed for the call.
type tcpFlowCloseFunction func(source TransferPath, ipPath *IpPath)

// sourceRetirementFunction applies one owner-refcounted provider rejection to
// every protocol buffer in a local NAT shard.
type sourceRetirementFunction func(sourceId Id, retired bool) []<-chan struct{}

// A flow's authenticated source is immutable while its receiver-visible reply
// lane may change. Keeping both under one lock prevents a callback from
// observing a source with another update's lane.
type transferState struct {
	stateLock   sync.RWMutex
	source      TransferPath
	transferKey TransferKey
}

// Initializes one flow's authenticated source and current reply lane.
func newTransferState(source TransferPath, transferKey TransferKey) transferState {
	return transferState{
		source:      source.LocalMask(),
		transferKey: transferKey,
	}
}

// Updates a reply lane only when it belongs to this flow's source.
func (self *transferState) update(source TransferPath, transferKey TransferKey) {
	source = source.LocalMask()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.source != (TransferPath{}) && source != self.source {
		return
	}
	self.source = source
	self.transferKey = transferKey
}

// Returns one stable source/lane pair for a callback invocation.
func (self *transferState) get() (TransferPath, TransferKey) {
	self.stateLock.RLock()
	defer self.stateLock.RUnlock()
	return self.source, self.transferKey
}

type UserNatClient interface {
	// `SendPacketFunction`
	SendPacket(source TransferPath, provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool
	Close()
	Shuffle()

	SecurityPolicyStats(reset bool) SecurityPolicyStats

	// allow traffic that fails the security policy of the peers to stay local
	SetLocalSecurityBypass(localSecurityBypass bool)
}

// UserNatBatchClient optionally admits an owned packet list. The method
// consumes every packet and returns the number accepted for delivery. The
// outer slice is borrowed only for the duration of the call; implementations
// that queue a batch asynchronously must copy that slice metadata.
type UserNatBatchClient interface {
	UserNatClient
	SendPacketBatch(
		source TransferPath,
		provideMode protocol.ProvideMode,
		packets [][]byte,
		timeout time.Duration,
	) int
}

// ipPacketFlowKey is one exact directional IP five-tuple. IpVersion keeps an
// IPv4 address distinct from the same bytes represented in IPv6.
type ipPacketFlowKey struct {
	sourceIp        [16]byte
	destinationIp   [16]byte
	protocol        IpProtocol
	sourcePort      uint16
	destinationPort uint16
	ipVersion       uint8
}

// ipPacketFlowKeyFromPath returns the exact directional tuple without
// retaining any of the packet-backed IP slices in ipPath.
func ipPacketFlowKeyFromPath(ipPath *IpPath) (ipPacketFlowKey, bool) {
	if ipPath == nil ||
		ipPath.SourcePort < 0 || 65535 < ipPath.SourcePort ||
		ipPath.DestinationPort < 0 || 65535 < ipPath.DestinationPort {
		return ipPacketFlowKey{}, false
	}

	var sourceIp net.IP
	var destinationIp net.IP
	switch ipPath.Version {
	case 4:
		sourceIp = ipPath.SourceIp.To4()
		destinationIp = ipPath.DestinationIp.To4()
	case 6:
		sourceIp = ipPath.SourceIp.To16()
		destinationIp = ipPath.DestinationIp.To16()
	default:
		return ipPacketFlowKey{}, false
	}
	if sourceIp == nil || destinationIp == nil {
		return ipPacketFlowKey{}, false
	}

	key := ipPacketFlowKey{
		protocol:        ipPath.Protocol,
		sourcePort:      uint16(ipPath.SourcePort),
		destinationPort: uint16(ipPath.DestinationPort),
		ipVersion:       uint8(ipPath.Version),
	}
	copy(key.sourceIp[:], sourceIp)
	copy(key.destinationIp[:], destinationIp)
	return key, true
}

// ipPacketGroup owns its packet-slice header and a canonical path whose
// addresses do not alias packet storage. The packet buffers remain with the
// caller until that caller transfers or returns them.
type ipPacketGroup struct {
	ipPath  *IpPath
	packets [][]byte
	// The packets' paths. A one-packet group's is its canonical path, not a
	// copy of it (ownsPacketPath); a second packet moves them to an array of
	// their own, where the later ones' addresses alias their packets.
	ipPaths   []IpPath
	payloads  [][]byte
	byteCount ByteCount
	// Present only during one synchronous batch offer/retry scope.
	batchAdmission *ipPacketGroupAdmission
}

// Whether the group's canonical path is its one packet's own path, so the
// packet needs no path beside it.
func (self *ipPacketGroup) ownsPacketPath() bool {
	return len(self.ipPaths) == 1 && self.ipPath == &self.ipPaths[0]
}

// Returns the path, which has a flow key (ipPacketFlowKeyFromPath), with owned
// canonical addresses, as a slice of that one path.
func ownIpPacketPath(ipPath *IpPath) []IpPath {
	ipByteCount := net.IPv4len
	if ipPath.Version == 6 {
		ipByteCount = net.IPv6len
	}
	sourceIp := ipPath.SourceIp[len(ipPath.SourceIp)-ipByteCount:]
	destinationIp := ipPath.DestinationIp[len(ipPath.DestinationIp)-ipByteCount:]

	ownedIpPaths := []IpPath{*ipPath}
	ipBacking := make(net.IP, 2*ipByteCount)
	copy(ipBacking[:ipByteCount], sourceIp)
	copy(ipBacking[ipByteCount:], destinationIp)
	ownedIpPaths[0].SourceIp = ipBacking[:ipByteCount:ipByteCount]
	ownedIpPaths[0].DestinationIp = ipBacking[ipByteCount:]
	return ownedIpPaths
}

// Adds a parsed packet while retaining the first-seen group and in-flow
// order. The packet remains owned by the caller.
func appendIpPacketGroup(
	groups *[]*ipPacketGroup,
	groupsByKey map[ipPacketFlowKey]*ipPacketGroup,
	ipPath *IpPath,
	payload []byte,
	packet []byte,
) bool {
	return appendIpPacketGroupBounded(
		groups,
		groupsByKey,
		ipPath,
		payload,
		packet,
		0,
		0,
	)
}

func appendIpPacketGroupBounded(
	groups *[]*ipPacketGroup,
	groupsByKey map[ipPacketFlowKey]*ipPacketGroup,
	ipPath *IpPath,
	payload []byte,
	packet []byte,
	maxPacketCount int,
	maxByteCount ByteCount,
) bool {
	key, ok := ipPacketFlowKeyFromPath(ipPath)
	if !ok {
		return false
	}
	group := groupsByKey[key]
	if group == nil || !group.hasRoom(packet, maxPacketCount, maxByteCount) {
		group = newIpPacketGroup(ipPath, payload, packet)
		groupsByKey[key] = group
		*groups = append(*groups, group)
		return true
	}
	group.add(ipPath, payload, packet)
	return true
}

// A group of one packet, whose path has a flow key (ipPacketFlowKeyFromPath).
func newIpPacketGroup(ipPath *IpPath, payload []byte, packet []byte) *ipPacketGroup {
	ownedIpPaths := ownIpPacketPath(ipPath)
	return &ipPacketGroup{
		ipPath:    &ownedIpPaths[0],
		packets:   [][]byte{packet},
		ipPaths:   ownedIpPaths,
		payloads:  [][]byte{payload},
		byteCount: ByteCount(len(packet)),
	}
}

// Whether packet fits the group's bounds; non-positive bounds do not apply.
func (self *ipPacketGroup) hasRoom(packet []byte, maxPacketCount int, maxByteCount ByteCount) bool {
	return !((0 < maxPacketCount && maxPacketCount <= len(self.packets)) ||
		(0 < maxByteCount && 0 < self.byteCount &&
			maxByteCount < self.byteCount+ByteCount(len(packet))))
}

// Adds a later packet of the group's flow. The group already owns its
// canonical addresses: they are copied only at a new group, not once for
// every packet.
func (self *ipPacketGroup) add(ipPath *IpPath, payload []byte, packet []byte) {
	self.packets = append(self.packets, packet)
	self.ipPaths = append(self.ipPaths, *ipPath)
	self.payloads = append(self.payloads, payload)
	self.byteCount += ByteCount(len(packet))
}

// The newest group of each flow of one batch, by flow key: open addressed
// positions in the batch's groups, plus one, 0 where free. The slots are a
// power of two and at least twice the batch's packets, so a free one ends
// every probe. A map of the keys and groups took 240 bytes a flow of a burst
// of new flows, one packet each, for as long as the grouping ran.
type ipPacketGroupIndex []uint32

// The slots a batch of up to 64 packets needs, which fit its caller's stack.
const ipPacketGroupIndexStackSlotCount = 128

var ipPacketGroupIndexSeed = maphash.MakeSeed()

// The slot of the flow's newest group, or the free slot for its first.
func (self ipPacketGroupIndex) slot(groups []*ipPacketGroup, key ipPacketFlowKey) *uint32 {
	mask := uint64(len(self) - 1)
	for i := maphash.Comparable(ipPacketGroupIndexSeed, key) & mask; ; i = (i + 1) & mask {
		slot := &self[i]
		if *slot == 0 {
			return slot
		}
		if groupKey, _ := ipPacketFlowKeyFromPath(groups[*slot-1].ipPath); groupKey == key {
			return slot
		}
	}
}

// Groups parseable packets by exact directional five-tuple. Groups retain
// first-seen order, packets retain in-flow order, and rejected packets remain
// caller-owned.
func groupIpPackets(packets [][]byte) (groups []*ipPacketGroup, rejected [][]byte) {
	return groupIpPacketsBounded(packets, 0, 0)
}

func groupIpPacketsBounded(
	packets [][]byte,
	maxPacketCount int,
	maxByteCount ByteCount,
) (groups []*ipPacketGroup, rejected [][]byte) {
	return groupIpPacketsBoundedIndexed(packets, maxPacketCount, maxByteCount, nil)
}

func groupIpPacketsBoundedIndexed(
	packets [][]byte,
	maxPacketCount int,
	maxByteCount ByteCount,
	packetIndexes map[*ipPacketGroup][]int,
) (groups []*ipPacketGroup, rejected [][]byte) {
	var slots [ipPacketGroupIndexStackSlotCount]uint32
	index := ipPacketGroupIndex(slots[:])
	if len(index) < 2*len(packets) {
		index = make(ipPacketGroupIndex, 1<<bits.Len(uint(2*len(packets)-1)))
	}
	for packetIndex, packet := range packets {
		var ipPath IpPath
		payload, err := parseIpPathWithPayloadBorrowed(packet, &ipPath)
		key, ok := ipPacketFlowKey{}, false
		if err == nil {
			key, ok = ipPacketFlowKeyFromPath(&ipPath)
		}
		if !ok {
			rejected = append(rejected, packet)
			continue
		}
		slot := index.slot(groups, key)
		var group *ipPacketGroup
		if *slot != 0 && groups[*slot-1].hasRoom(packet, maxPacketCount, maxByteCount) {
			group = groups[*slot-1]
			group.add(&ipPath, payload, packet)
		} else {
			group = newIpPacketGroup(&ipPath, payload, packet)
			groups = append(groups, group)
			*slot = uint32(len(groups))
		}
		if packetIndexes != nil {
			packetIndexes[group] = append(packetIndexes[group], packetIndex)
		}
	}
	return
}

// The per-flow channel depths dominate the nat's preallocated flow memory
// (three channels per flow at ~8-88 bytes per slot of backing array), so the
// defaults are scaled by the memory budget. UDP tolerates drops, so its queues
// are short. TCP keeps a bounded streaming queue independently of its maximum
// advertised window: making a 16 MiB high-BDP ceiling preallocate one entire
// window in every live flow would consume hundreds of MiB under ordinary
// provider fanout. A full queue applies backpressure and, at the nonblocking
// provider ingress boundary, ordinary inner TCP loss recovery.
const defaultUdpFlowBufferSize = 256
const defaultTcpFlowBufferSize = 1024

func DefaultUdpBufferSettings() *UdpBufferSettings {
	return DefaultUdpBufferSettingsWithBufferSize(MemoryScaledCount(defaultUdpFlowBufferSize, 32))
}

func DefaultUdpBufferSettingsWithBufferSize(bufferSize int) *UdpBufferSettings {
	return defaultUdpBufferSettingsWithMemoryTarget(bufferSize, MemoryBudget())
}

// Explicit construction and process defaults share all policy literals.
func defaultUdpBufferSettingsWithMemoryTarget(bufferSize int, memoryTargetByteCount ByteCount) *UdpBufferSettings {
	globalLimit := 0
	if 0 < memoryTargetByteCount {
		globalLimit = memoryTargetScaledCount(memoryTargetByteCount, 2048, 256)
	}
	return &UdpBufferSettings{
		FlowMemoryByteCount: kib(4),
		FlowStackByteCount:  kib(16),
		ReadTimeout:         300 * time.Second,
		WriteTimeout:        15 * time.Second,
		// short idle reap, standard for udp nats: single round trip flows
		// (dns, quic probes) dominate udp flow counts, and each idle flow
		// pins its channels, read buffer, and goroutines until reaped
		IdleTimeout: 60 * time.Second,
		Mtu:         DefaultMtu,
		// Receive complete ordinary QUIC/EDNS datagrams before packetization.
		// This accepted-payload bound is independent of the inner IP MTU;
		// a one-byte scratch sentinel detects and discards larger datagrams.
		ReadBufferByteCount: defaultUdpReadBufferByteCount,
		SequenceBufferSize:  bufferSize,
		WriteBatchSize:      64,
		// Flows are assigned round-robin to a bounded number of ordered
		// receive workers. Workers start lazily, so one active flow still uses
		// one receive worker; five or five thousand flows use at most four.
		ReceiveShardCount: 4,
		UserLimit:         0,
		// A process with an explicit memory budget is a constrained device and
		// gets a scaled hard cap. Unbudgeted server/provider callers are not
		// silently assigned the phone cap; provider entry points select their
		// explicit profile below.
		GlobalLimit:     globalLimit,
		MaxWindowSize:   uint32(MemoryTargetScaledByteCount(memoryTargetByteCount, mib(1), kib(256))),
		EgressTtlMode:   EgressTtlModeMirror,
		ConnectSettings: *DefaultConnectSettings(),
	}
}

func DefaultTcpBufferSettings() *TcpBufferSettings {
	return DefaultTcpBufferSettingsWithBufferSize(MemoryScaledCount(defaultTcpFlowBufferSize, 192))
}

func DefaultTcpBufferSettingsWithBufferSize(bufferSize int) *TcpBufferSettings {
	return defaultTcpBufferSettingsWithMemoryTarget(bufferSize, MemoryBudget())
}

// Keep socket, window and queue sizing on the same explicit owner target.
func defaultTcpBufferSettingsWithMemoryTarget(bufferSize int, memoryTargetByteCount ByteCount) *TcpBufferSettings {
	minWindowSize := uint32(kib(64))
	initialWindowSize := scaledPow2WindowSizeForMemoryTarget(
		memoryTargetByteCount,
		uint32(mib(1)),
		minWindowSize,
		uint32(kib(128)),
	)
	globalLimit := 0
	if 0 < memoryTargetByteCount {
		globalLimit = memoryTargetScaledCount(memoryTargetByteCount, 512, 64)
	}
	returnBudget := mib(64)
	if 0 < memoryTargetByteCount {
		returnBudget = max(kib(320), transferBudgetShareByteCountForTarget(memoryTargetByteCount))
	}
	tcpBufferSettings := &TcpBufferSettings{
		FlowMemoryByteCount: kib(12),
		FlowStackByteCount:  kib(42),
		// ConnectTimeout:     60 * time.Second,
		ReadTimeout:                  300 * time.Second,
		ReturnQueueBudget:            NewTransferMemoryBudget(returnBudget),
		ReturnResendTimeout:          time.Second,
		ReturnRecoveryMaxPacketCount: 1,
		ReturnPersistTimeout:         time.Second,
		ReturnPersistMaxTimeout:      30 * time.Second,
		// WriteTimeout bounds ZERO-progress time on the upstream socket (the
		// write pipeline re-arms it on partial progress). A closed window on
		// the tunnel side legitimately parks the whole pipeline — the device's
		// acks can starve for tens of seconds behind a saturated tunnel — and
		// a kill here tears down an alive flow with an RST. A dead upstream
		// peer normally surfaces as RST/EPIPE rather than eternal silence, and
		// the idle reaper (IdleTimeout/ReadTimeout) still bounds a truly
		// wedged flow, so patience is cheap.
		WriteTimeout:       60 * time.Second,
		AckCompressTimeout: 50 * time.Millisecond,
		// half the second that systems leave between keepalives at least
		KeepAliveAnswerInterval: 500 * time.Millisecond,
		// THROUGHPUTFIX §45.2. The candidate, not a measured optimum.
		SteadyAckEverySegments: 16,
		IdleTimeout:            300 * time.Second,
		SequenceBufferSize:     bufferSize,
		Mtu:                    DefaultMtu,
		// large socket reads are split into mtu-sized data packets by `DataPackets`
		ReadBufferByteCount:      int(MemoryTargetScaledByteCount(memoryTargetByteCount, kib(64), kib(16))),
		WriteBatchSize:           64,
		MemoryWriteBatchSize:     8,
		MemoryColdWriteBatchSize: 2,
		MinWindowSize:            minWindowSize,
		InitialWindowSize:        initialWindowSize,
		MaxWindowSize: scaledPow2WindowSizeForMemoryTarget(
			memoryTargetByteCount,
			uint32(mib(16)),
			minWindowSize,
			uint32(kib(256)),
		),
		UserLimit: 0,
		// See the UDP profile above. In particular, an unbudgeted provider
		// must not inherit a 512-flow phone cap and reset established users.
		GlobalLimit:        globalLimit,
		EnableOrphanRst:    true,
		OrphanRstPerSecond: 256,
		// on by default: the benchmark range is reserved (RFC 2544) and the
		// synthetic server only ever answers flows explicitly addressed to it
		EnableSyntheticSpeed: true,
		EgressTtlMode:        EgressTtlModeMirror,
		ConnectSettings:      *DefaultConnectSettings(),
	}
	// the upstream socket buffers are the kernel's unless an explicit request
	// beats its autotuning ceiling on this host (THROUGHPUTFIX §15); nil when
	// nothing is to be pinned
	tcpBufferSettings.ConnectSettings.DialControl = upstreamSocketBufferControl(
		int(tcpBufferSettings.MaxWindowSize),
		defaultSocketBufferPolicy(),
	)
	return tcpBufferSettings
}

// scaledPow2WindowSize scales `maxWindowSize` by the memory budget with a
// floor of `floorWindowSize`, rounded down to a power of 2 multiple of
// `minWindowSize` to preserve the `MaxWindowSize` contract (the window
// doubling ladder must land exactly on the max)
func scaledPow2WindowSize(maxWindowSize uint32, minWindowSize uint32, floorWindowSize uint32) uint32 {
	return scaledPow2WindowSizeForMemoryTarget(MemoryBudget(), maxWindowSize, minWindowSize, floorWindowSize)
}

// Use the same power-of-two ladder for explicit and process-sized owners.
func scaledPow2WindowSizeForMemoryTarget(memoryTargetByteCount ByteCount, maxWindowSize uint32, minWindowSize uint32, floorWindowSize uint32) uint32 {
	scaledWindowSize := uint32(MemoryTargetScaledByteCount(memoryTargetByteCount, ByteCount(maxWindowSize), ByteCount(floorWindowSize)))
	windowSize := minWindowSize
	for windowSize*2 <= scaledWindowSize {
		windowSize *= 2
	}
	return windowSize
}

func DefaultLocalUserNatSettings() *LocalUserNatSettings {
	return defaultLocalUserNatSettingsWithMemoryTarget(MemoryBudget())
}

// Every protocol receives one captured target, without changing host sizing.
func defaultLocalUserNatSettingsWithMemoryTarget(memoryTargetByteCount ByteCount) *LocalUserNatSettings {
	return &LocalUserNatSettings{
		// scaled by the memory budget: slots on the dispatch channel pin
		// in-flight pool buffers under backpressure
		SequenceBufferSize: memoryTargetScaledCount(memoryTargetByteCount, defaultIpBufferSize, 256),
		SendShardCount:     1,
		// BufferTimeout:      15 * time.Second,
		UdpBufferSettings:       defaultUdpBufferSettingsWithMemoryTarget(memoryTargetScaledCount(memoryTargetByteCount, defaultUdpFlowBufferSize, 32), memoryTargetByteCount),
		TcpBufferSettings:       defaultTcpBufferSettingsWithMemoryTarget(memoryTargetScaledCount(memoryTargetByteCount, defaultTcpFlowBufferSize, 192), memoryTargetByteCount),
		IcmpBufferSettings:      defaultIcmpBufferSettingsWithMemoryTarget(memoryTargetScaledCount(memoryTargetByteCount, defaultIcmpFlowBufferSize, 16), memoryTargetByteCount),
		EgressPrincipalMaxCount: defaultEgressPrincipalMaxCount(),
		EgressDeliverSettings:   DefaultEgressDeliverSettings(),
	}
}

// One kept principal answer per source a provider tracks, so the answers stay
// within the provider's own source bound (`MaxSourceCount`'s default).
func defaultEgressPrincipalMaxCount() int {
	return MemoryScaledCount(8192, 1024)
}

// providerUdpIdleTimeout is the udp idle reap for an unbudgeted
// provider/egress. The general 60s udp idle (tuned for constrained devices,
// where single round trip flows dominate and each idle flow pins memory) is
// too aggressive for an egress provider: long-lived plain-udp sessions
// (wireguard, voip, games) legitimately go quiet for minutes, and reaping
// their NAT bindings breaks the flow for the user. 300s is the historical
// provider default from before the idle reap was shortened.
const providerUdpIdleTimeout = 300 * time.Second

// per-flow byte cost model for deriving the provider flow caps from the
// provider memory target: the expected in-process bytes one flow pins
// (channel backing arrays and queued packets, read buffer occupancy, window
// bookkeeping). Kernel socket buffers are excluded — they live outside the
// process footprint. These are the calibration levers for the provider
// target; validate changes against the provider load measurement
// (sdk TestDeviceLocalProviderMemoryUnderLoad).
const providerUdpFlowByteCount = 2 * 1024
const providerTcpFlowByteCount = 8 * 1024

// the icmp item of the same model: the backend read and write buffers (one
// mtu each on unix; the windows transactor's bounded outstanding reply
// buffers are comparable), the send queue backing array, flow bookkeeping,
// and the packet-class pool buffer a live flow keeps in circulation.
// Calibrated to the marginal heap of a live flow (~7 KiB measured, see
// TestIcmpFlowMemoryFootprint), rounded up. Like its udp and tcp siblings
// this figure is heap attributable: goroutine stacks (~10 KiB for a flow's
// two goroutines) and kernel socket buffers live outside it.
const providerIcmpFlowByteCount = 8 * 1024

// the icmp share of the nat target. icmp is an additive item above the
// udp/tcp split (see the provider profile below), so the divisor bounds the
// overcommit rather than carving the other tables.
const providerIcmpTargetDivisor = 16

// A cold public page can fan out across more than 100 origins while the
// browser keeps prior http/2 and quic connections alive. The target-derived
// 4 MiB mobile provider profile used to cap one source at 51 tcp and 153 udp
// flows, so an ordinary page evicted live handshakes and fell onto the
// browser's 17/33/65 second syn retry ladder. These are bounded functional
// floors, not unlimited exceptions: the aggregate caps still contain the
// complete table, and larger provider targets continue to scale from the
// byte-cost model above.
const providerMinUdpUserLimit = 256
const providerMinUdpGlobalLimit = 512
const providerMinTcpUserLimit = 256
const providerMinTcpGlobalLimit = 512

// icmp functional floors, in the style of the udp/tcp floors above: echo
// flows are one per ping process, so even a tiny target keeps a working
// ping table (see ICMP.md).
const providerMinIcmpUserLimit = 64
const providerMinIcmpGlobalLimit = 128

// DefaultProviderLocalUserNatSettings is the explicit provider/egress profile
// for a provider without a memory target: the historical unlimited flow
// counts and the provider-tuned udp idle. Silently assigning a server-scale
// provider the phone's 512-TCP cap resets established provider traffic under
// ordinary load, so the caps are never a side effect of the process budget:
// a provider that installs a budget to size its transfer share (see
// `transferBudgetShareByteCount`) keeps exactly this profile. Flow caps come
// from a memory target and nothing else (the sdk device wiring passes the
// provider share). Keeping this choice here makes provider policy explicit
// without changing every generic LocalUserNat caller.
func DefaultProviderLocalUserNatSettings() *LocalUserNatSettings {
	return DefaultProviderLocalUserNatSettingsWithMemoryTarget(0)
}

// DefaultProviderLocalUserNatSettingsWithMemoryTarget sizes the provider
// profile from the owner's provider memory target (the per-device share, see
// the sdk device wiring). 0 is the targetless profile above: unlimited flow
// counts and the provider udp idle, whether or not a process budget is set.
func DefaultProviderLocalUserNatSettingsWithMemoryTarget(targetByteCount ByteCount) *LocalUserNatSettings {
	return DefaultProviderLocalUserNatSettingsWithMemoryTargets(targetByteCount, MemoryBudget())
}

// Select provider flow-table capacity and the containing device sizing target
// independently. The latter sizes complete TCP/UDP/ICMP defaults without
// consulting or changing another device's process target. Nonpositive sizing
// retains unscaled defaults; the one-target API preserves process defaults.
func DefaultProviderLocalUserNatSettingsWithMemoryTargets(targetByteCount ByteCount, memoryTargetByteCount ByteCount) *LocalUserNatSettings {
	settings := defaultLocalUserNatSettingsWithMemoryTarget(memoryTargetByteCount)
	policy := newProviderNatDialPolicy(processProviderLocalNetworks)
	settings.TcpBufferSettings.providerDialPolicy = policy
	settings.UdpBufferSettings.providerDialPolicy = policy
	settings.IcmpBufferSettings.providerDialPolicy = policy
	if 0 < targetByteCount {
		// the provider target has its own gate, independent of the process
		// budget. Half the target sizes the egress nat flow tables (60% udp /
		// 40% tcp by bytes, converted to flow counts by the per-flow cost
		// model above, keeping the historical user:global ratios and floors);
		// the other half sizes the provider client's transfer budgets (see
		// the sdk device wiring). Flows over a cap evict the
		// least-recently-active flow, so the tables remain predictably
		// bounded under load. The functional fanout floors above may exceed a
		// very small target's byte-derived count.
		natTarget := targetByteCount / 2
		udpGlobalLimit := max(providerMinUdpGlobalLimit, int(natTarget*3/5/providerUdpFlowByteCount))
		tcpGlobalLimit := max(providerMinTcpGlobalLimit, int(natTarget*2/5/providerTcpFlowByteCount))
		settings.UdpBufferSettings.UserLimit = max(providerMinUdpUserLimit, udpGlobalLimit/4)
		settings.UdpBufferSettings.GlobalLimit = udpGlobalLimit
		// One readiness shard per receive-dispatch shard removes the socket-read
		// goroutine from every provider UDP flow while preserving a bounded
		// callback failure domain. Unsupported platforms transparently retain the
		// portable per-flow reader.
		settings.UdpBufferSettings.SocketReadShardCount =
			settings.UdpBufferSettings.ReceiveShardCount
		settings.UdpBufferSettings.SharedSocketLifecycle = true
		settings.TcpBufferSettings.UserLimit = max(providerMinTcpUserLimit, tcpGlobalLimit/2)
		settings.TcpBufferSettings.GlobalLimit = tcpGlobalLimit
		// icmp is its own budget item, additive above the udp/tcp split: an
		// idle icmp path must not shrink the udp/tcp tables, so its bound is
		// not carved from their shares. The caps are ceilings — an unused
		// table holds zero bytes — and while icmp flows exist the worst-case
		// overcommit of the nat target is bounded by the divisor (like the
		// functional floors above at small targets).
		icmpGlobalLimit := max(
			providerMinIcmpGlobalLimit,
			int(natTarget/providerIcmpTargetDivisor/providerIcmpFlowByteCount),
		)
		settings.IcmpBufferSettings.UserLimit = max(providerMinIcmpUserLimit, icmpGlobalLimit/2)
		settings.IcmpBufferSettings.GlobalLimit = icmpGlobalLimit

		// A provider can hold hundreds of simultaneous page flows. Never grow a
		// per-flow channel to the high-BDP maximum window; the window is a
		// demand-driven streaming ceiling, while channel backing is allocated at
		// flow construction. When a constrained profile's window is smaller than
		// the generic queue, trim the queue to one window. Otherwise retain the
		// memory-scaled queue so a larger window does not multiply cold-flow
		// memory.
		tcpPayloadByteCount := max(
			1,
			settings.TcpBufferSettings.Mtu-Ipv6HeaderSize-TcpHeaderSizeWithoutExtensions,
		)
		windowPacketCount := int(
			(settings.TcpBufferSettings.MaxWindowSize +
				uint32(tcpPayloadByteCount) - 1) /
				uint32(tcpPayloadByteCount),
		)
		settings.TcpBufferSettings.SequenceBufferSize = min(
			settings.TcpBufferSettings.SequenceBufferSize,
			max(1, windowPacketCount),
		)
		return settings
	}
	// no target: unlimited flow counts, and plain-udp NAT bindings get the
	// provider-tuned idle instead of the general short reap. The generic
	// constructors above install a process-budget-scaled aggregate cap when a
	// budget is set; that cap is the constrained-device policy and is not the
	// provider's, so it is cleared here rather than inherited. A provider that
	// wants bounded tables passes a target.
	settings.UdpBufferSettings.UserLimit = 0
	settings.UdpBufferSettings.GlobalLimit = 0
	settings.UdpBufferSettings.IdleTimeout = providerUdpIdleTimeout
	settings.TcpBufferSettings.UserLimit = 0
	settings.TcpBufferSettings.GlobalLimit = 0
	settings.IcmpBufferSettings.UserLimit = 0
	settings.IcmpBufferSettings.GlobalLimit = 0
	return settings
}

// DefaultLocalUserNatSettingsWithBufferSize applies `bufferSize` verbatim to
// the nat dispatch channel and every per flow channel (no memory budget
// scaling of the depths; callers that pass an explicit size own the depth
// choice). The window and read buffer defaults still scale.
func DefaultLocalUserNatSettingsWithBufferSize(bufferSize int) *LocalUserNatSettings {
	return &LocalUserNatSettings{
		SequenceBufferSize:      bufferSize,
		SendShardCount:          1,
		UdpBufferSettings:       DefaultUdpBufferSettingsWithBufferSize(bufferSize),
		TcpBufferSettings:       DefaultTcpBufferSettingsWithBufferSize(bufferSize),
		IcmpBufferSettings:      DefaultIcmpBufferSettingsWithBufferSize(bufferSize),
		EgressPrincipalMaxCount: defaultEgressPrincipalMaxCount(),
		EgressDeliverSettings:   DefaultEgressDeliverSettings(),
	}
}

type LocalUserNatSettings struct {
	// Shared by every NAT and retiring generation belonging to one device.
	// Nil preserves the legacy flow-count-only provider policy.
	MemoryBudget *TransferMemoryBudget
	// With a MemoryBudget, the ledger of what the nat's flows hold for their
	// lifetime. MemoryBudget then holds the data they move and what the nat and
	// its providers hold for theirs, so downloads leave new flows their room.
	// Both have the same root: its limit holds for them together, and what
	// either gives back wakes a connect that waits for room. Default nil:
	// MemoryBudget admits the flows too, leaving room for data there.
	FlowMemoryBudget   *TransferMemoryBudget
	SequenceBufferSize int
	// the number of send dispatch shards.
	// flows are pinned to a shard by their address tuple, which preserves
	// the per flow lossless in-order assumption.
	// the default is 1, since the per flow sequences already parallelize the
	// heavy work and sharding measured neutral at eight parallel flows.
	// note the tcp/udp user limits apply per shard.
	SendShardCount int
	// BufferTimeout      time.Duration
	UdpBufferSettings *UdpBufferSettings
	TcpBufferSettings *TcpBufferSettings
	// nil resolves to the defaults, so settings constructed before icmp
	// support keep working
	IcmpBufferSettings *IcmpBufferSettings

	// NoEgress, when true, gives the nat no egress from this host: every tcp
	// and udp dial is refused with ErrNatNoEgress, whatever dialer or proxy
	// the buffer settings name, and no icmp echo socket opens. A client with
	// no local route (MultiClientSettings.NeverRouteLocally) builds its local
	// nat this way, so nothing it routes there leaves from this host. False
	// keeps the buffer settings' egress.
	NoEgress bool

	// Log, when set, is used by the local user nat and its udp/tcp/icmp
	// buffers and sequences (used for a buffer whose settings `Log` is nil,
	// via a private copy — the caller's settings are never mutated).
	// nil resolves to `DefaultLogger()`.
	Log Logger

	// The provider's per-flow egress policy (ip_egress_hook.go), installed at
	// construction; `LocalUserNat.SetEgressHook` changes it later. Nil, the
	// default, keeps every flow as it was before hooks existed. Install it only
	// on a NAT that egresses other clients' flows, never on one that carries
	// the device's own.
	EgressHook EgressHook
	// The most principal answers a hooked NAT keeps, one per source and
	// contract (`EgressHook.VerifyPrincipal`). The default matches the
	// provider's own source bound. Past it a finished answer is dropped and its
	// contract asks again on its next flow; zero or negative keeps none, so
	// every flow asks.
	EgressPrincipalMaxCount int
	// The flows the hook answers Deliver: their source ports' range and the
	// deliverer's queue bounds (ip_egress_deliver.go). Nil resolves to the
	// defaults. Unused until `LocalUserNat.SetEgressDeliverer` installs a
	// deliverer.
	EgressDeliverSettings *EgressDeliverSettings

	// Tests observe the terminal dispatch-to-flow join edge. Nil is a
	// production no-op.
	beforeFlowWorkersWaitForTest func()
	// Tests hold a flow that found another flow of its contract asking the
	// hook, before it waits for that answer. Nil is a production no-op.
	beforeEgressPrincipalWaitForTest func()
	// Tests count the egress state lock's acquisitions. Nil is a production
	// no-op.
	afterEgressStateLockForTest func()
}

// ErrNatNoEgress is the error of every dial of a nat with no egress
// (LocalUserNatSettings.NoEgress).
var ErrNatNoEgress = errors.New("the local nat has no egress from this host")

// noEgressDialContextSettings refuse every dial with ErrNatNoEgress.
func noEgressDialContextSettings() *DialContextSettings {
	return &DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return nil, ErrNatNoEgress
		},
	}
}

// Forwards packets using user-space sockets. Transfer is expected to remain
// lossless. Route promotion can briefly reorder source-side TCP packets, which
// each TCP sequence retains within a bounded crossover window.
type LocalUserNat struct {
	ctx       context.Context
	cancel    context.CancelFunc
	clientTag string
	log       Logger

	// datagrams the kernel dropped at a UDP flow's socket because its
	// receive buffer was full, summed over every UDP socket this NAT closed
	// (THROUGHPUTFIX §12). Read from the socket's own counter at close on
	// Linux; zero elsewhere. Invisible to every layer above the socket.
	udpKernelReceiveDropCount atomic.Uint64
	// Fixed-size local diagnostics, shared by all dispatch shards and families.
	egressRealism egressRealismCounters
	// flows held, peaks, refusals and evictions (FlowStats), shared likewise
	flowCounters natFlowCounters
	// what each source may ping, shared likewise
	icmpEchoLimiter *icmpEchoLimiter

	sendPackets      chan *SendPacket
	reliableCapacity receiveCapacitySignal
	sendLock         sync.Mutex
	sendClosed       bool
	sendWg           sync.WaitGroup
	runDone          chan struct{}

	settings *LocalUserNatSettings

	// receive callback
	receiveCallbacks *CallbackList[ReceivePacketFunction]
	// provider callback that retains the transfer lane
	receiveTransferCallbacks *CallbackList[receiveTransferPacketFunction]
	// batch receive callback (see receiveTransferPackets)
	receivePacketsCallbacks *CallbackList[ReceivePacketsFunction]
	// provider batch callback that retains the transfer lane
	receiveTransferPacketsCallbacks *CallbackList[receiveTransferPacketsFunction]
	providerDatagramSenders         *CallbackList[*providerDatagramSender]
	providerReturnCapacity          receiveCapacitySignal
	// TCP completion includes teardown, socket failure, capacity retirement,
	// and idle timeout.
	tcpFlowCloseCallbacks *CallbackList[tcpFlowCloseFunction]

	// Provider generations share a LocalUserNat during ordinary ownership
	// handoffs. A rejected source remains tombstoned until every generation
	// that claimed it releases its owner; no generation may clear a sibling's
	// rejection. The lock order is this state then a protocol buffer mutex.
	sourceRetirementLock      sync.Mutex
	nextSourceRetirementOwner uint64
	nextSourceRetirementCb    uint64
	sourceRetirementOwnerIds  map[uint64]map[Id]bool
	sourceRetirementSourceIds map[Id]map[uint64]bool
	sourceRetirementDoneIds   map[Id][]<-chan struct{}
	sourceRetirementCallbacks map[uint64]sourceRetirementFunction

	// The egress hook, its principal answers and its view of the flows.
	egress *localUserNatEgress

	// Test-only completed-disposition edge. Nil is a production no-op.
	// Tests can hold a queued owner before its final protocol admission.
	// Nil in production; it must never be used as a scheduling policy.
	beforeSendPacketForTest  func(*SendPacket)
	afterSendPacketForTest   func()
	beforeRunDoneWaitForTest func()
}

func NewLocalUserNatWithDefaults(ctx context.Context, clientTag string) *LocalUserNat {
	return NewLocalUserNat(ctx, clientTag, DefaultLocalUserNatSettings())
}

func NewLocalUserNat(ctx context.Context, clientTag string, settings *LocalUserNatSettings) *LocalUserNat {
	// Preserve the legacy unbudgeted constructor's non-nil canceled object.
	// Bounded hosts must use TryNewLocalUserNat to observe admission failure.
	if settings == nil {
		settings = DefaultLocalUserNatSettings()
	}
	if settings.MemoryBudget == nil {
		nat, _ := newAdmittedLocalUserNat(ctx, clientTag, settings, natMemoryReservation{})
		return nat
	}
	nat, _ := TryNewLocalUserNat(ctx, clientTag, settings)
	return nat
}

// TryNewLocalUserNat admits the fixed graph before creating runtime owners,
// leaving the ledger's flows their progress room (reserveNatFixedMemory).
// On refusal no socket, worker, queue, callback table or context is created.
// Bounded hosts can wait on settings.MemoryBudget.CapacityNotify and retry.
func TryNewLocalUserNat(ctx context.Context, clientTag string, settings *LocalUserNatSettings) (*LocalUserNat, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if settings == nil {
		settings = DefaultLocalUserNatSettings()
	}
	memory, admitted := reserveNatFixedMemory(settings.MemoryBudget, natMemoryFixedBytes)
	if !admitted {
		return nil, ErrNatMemoryBudget
	}
	return newAdmittedLocalUserNat(ctx, clientTag, settings, memory)
}

// Split from the admission function so the cleanup closure's captured
// reservation cannot escape/allocate on the refusal path.
func newAdmittedLocalUserNat(ctx context.Context, clientTag string, settings *LocalUserNatSettings, memory natMemoryReservation) (*LocalUserNat, error) {
	cancelCtx, cancel := context.WithCancel(ctx)

	log := loggerOrDefault(settings.Log)
	// propagate so a nat-level logger covers the udp/tcp/icmp buffers and
	// sequences. Copy instead of writing through the caller's settings: the
	// caller may share them with other components or concurrent
	// constructions (see the platform transport framer settings for the
	// same rule).
	{
		copied := *settings
		if copied.UdpBufferSettings == nil {
			copied.UdpBufferSettings = DefaultUdpBufferSettings()
		}
		if copied.TcpBufferSettings == nil {
			copied.TcpBufferSettings = DefaultTcpBufferSettings()
		}
		// Each NAT owns one policy slot. Attaching a provider after creation
		// can safely install its guard without changing another NAT's settings.
		policy := &providerNatDialPolicy{}
		policy.current.Store(copied.TcpBufferSettings.providerDialPolicy.guard())
		udpCopied, tcpCopied := *copied.UdpBufferSettings, *copied.TcpBufferSettings
		udpCopied.providerDialPolicy, tcpCopied.providerDialPolicy = policy, policy
		if udpCopied.Log == nil {
			udpCopied.Log = log
		}
		if tcpCopied.Log == nil {
			tcpCopied.Log = log
		}
		copied.UdpBufferSettings, copied.TcpBufferSettings = &udpCopied, &tcpCopied
		if copied.IcmpBufferSettings == nil {
			copied.IcmpBufferSettings = DefaultIcmpBufferSettings()
		}
		icmpCopied := *copied.IcmpBufferSettings
		icmpCopied.providerDialPolicy = policy
		if icmpCopied.Log == nil {
			icmpCopied.Log = log
		}
		copied.IcmpBufferSettings = &icmpCopied
		// an exit whose egress is a proxy dials tcp through it and udp only
		// through the owner's packet endpoint (ConnectSettings.DialContext), and
		// sends no icmp echo, whose socket would be this host's
		// (net_proxy_packet_path.go)
		if copied.TcpBufferSettings.ProxySettings != nil || copied.UdpBufferSettings.ProxySettings != nil {
			icmpCopied := *copied.IcmpBufferSettings
			icmpCopied.proxiedEgress = true
			copied.IcmpBufferSettings = &icmpCopied
		}
		if copied.EgressDeliverSettings == nil {
			copied.EgressDeliverSettings = DefaultEgressDeliverSettings()
		}
		// a nat with no egress refuses every tcp and udp dial, through no
		// proxy either, and opens no icmp echo socket
		if copied.NoEgress {
			noEgress := noEgressDialContextSettings()
			udpNoEgress, tcpNoEgress := *copied.UdpBufferSettings, *copied.TcpBufferSettings
			udpNoEgress.ProxySettings, tcpNoEgress.ProxySettings = nil, nil
			udpNoEgress.DialContextSettings, tcpNoEgress.DialContextSettings = noEgress, noEgress
			copied.UdpBufferSettings, copied.TcpBufferSettings = &udpNoEgress, &tcpNoEgress
			icmpNoEgress := *copied.IcmpBufferSettings
			icmpNoEgress.noEgress = true
			copied.IcmpBufferSettings = &icmpNoEgress
		}
		settings = &copied
	}
	settings = boundedNatMemorySettings(settings)
	localUserNat := &LocalUserNat{
		ctx:                             cancelCtx,
		cancel:                          cancel,
		clientTag:                       clientTag,
		log:                             log,
		sendPackets:                     make(chan *SendPacket, settings.SequenceBufferSize),
		runDone:                         make(chan struct{}),
		settings:                        settings,
		icmpEchoLimiter:                 newIcmpEchoLimiter(settings.IcmpBufferSettings.EchoLimit),
		receiveCallbacks:                NewCallbackList[ReceivePacketFunction](),
		receiveTransferCallbacks:        NewCallbackList[receiveTransferPacketFunction](),
		receivePacketsCallbacks:         NewCallbackList[ReceivePacketsFunction](),
		receiveTransferPacketsCallbacks: NewCallbackList[receiveTransferPacketsFunction](),
		providerDatagramSenders:         NewCallbackList[*providerDatagramSender](),
		tcpFlowCloseCallbacks:           NewCallbackList[tcpFlowCloseFunction](),
		sourceRetirementOwnerIds:        map[uint64]map[Id]bool{},
		sourceRetirementSourceIds:       map[Id]map[uint64]bool{},
		sourceRetirementDoneIds:         map[Id][]<-chan struct{}{},
		sourceRetirementCallbacks:       map[uint64]sourceRetirementFunction{},
		egress:                          newLocalUserNatEgress(settings),
	}
	// a retired source's principal answers go with it, so the answers stay
	// within the sources the provider tracks
	localUserNat.addSourceRetirementCallback(func(sourceId Id, retired bool) []<-chan struct{} {
		if retired {
			localUserNat.egress.dropSource(sourceId)
		}
		return nil
	})
	if settings.EgressHook != nil {
		localUserNat.egress.install(localUserNat, settings.EgressHook)
	}
	localUserNat.flowCounters.init()
	go func() {
		defer close(localUserNat.runDone)
		defer memory.release()
		// a hook bound to this NAT lets go of it once its flows have ended
		defer localUserNat.egress.close()
		HandleError(localUserNat.Run)
	}()

	return localUserNat, nil
}

// Allocates one provider-generation owner. The owner must be released after
// that provider has joined all source work.
func (self *LocalUserNat) newSourceRetirementOwner() uint64 {
	self.sourceRetirementLock.Lock()
	defer self.sourceRetirementLock.Unlock()
	for {
		self.nextSourceRetirementOwner += 1
		if self.nextSourceRetirementOwner != 0 {
			break
		}
	}
	ownerId := self.nextSourceRetirementOwner
	self.sourceRetirementOwnerIds[ownerId] = map[Id]bool{}
	return ownerId
}

// Publishes one exact-source tombstone for an owner. Protocol callbacks run
// under the retirement lock to serialize registration, retirement, and final
// release; callbacks only take their leaf buffer mutexes and never reenter the
// LocalUserNat.
func (self *LocalUserNat) retireSourceForOwner(
	ownerId uint64,
	sourceId Id,
) []<-chan struct{} {
	if ownerId == 0 || sourceId == (Id{}) {
		return nil
	}
	self.sourceRetirementLock.Lock()
	defer self.sourceRetirementLock.Unlock()
	ownerSourceIds, ok := self.sourceRetirementOwnerIds[ownerId]
	if !ok {
		return nil
	}
	if ownerSourceIds[sourceId] {
		return slices.Clone(self.sourceRetirementDoneIds[sourceId])
	}
	ownerSourceIds[sourceId] = true
	sourceOwnerIds := self.sourceRetirementSourceIds[sourceId]
	if sourceOwnerIds == nil {
		sourceOwnerIds = map[uint64]bool{}
		self.sourceRetirementSourceIds[sourceId] = sourceOwnerIds
	}
	firstOwner := len(sourceOwnerIds) == 0
	sourceOwnerIds[ownerId] = true
	if firstOwner {
		for _, callback := range self.sourceRetirementCallbacks {
			self.sourceRetirementDoneIds[sourceId] = append(
				self.sourceRetirementDoneIds[sourceId],
				callback(sourceId, true)...,
			)
		}
	}
	return slices.Clone(self.sourceRetirementDoneIds[sourceId])
}

// Releases only one generation's claims. A source becomes admissible again
// only after its final owner has gone away.
func (self *LocalUserNat) releaseSourceRetirementOwner(ownerId uint64) {
	if ownerId == 0 {
		return
	}
	self.sourceRetirementLock.Lock()
	defer self.sourceRetirementLock.Unlock()
	ownerSourceIds, ok := self.sourceRetirementOwnerIds[ownerId]
	if !ok {
		return
	}
	delete(self.sourceRetirementOwnerIds, ownerId)
	for sourceId := range ownerSourceIds {
		self.releaseSourceRetirementWithLock(ownerId, sourceId)
	}
}

// Releases the owner's claim on one source and keeps its others.
func (self *LocalUserNat) releaseSourceRetirement(ownerId uint64, sourceId Id) {
	self.sourceRetirementLock.Lock()
	defer self.sourceRetirementLock.Unlock()
	ownerSourceIds := self.sourceRetirementOwnerIds[ownerId]
	if !ownerSourceIds[sourceId] {
		return
	}
	delete(ownerSourceIds, sourceId)
	self.releaseSourceRetirementWithLock(ownerId, sourceId)
}

// Drops one owner of the source, and readmits it after its last. The caller
// removed the source from the owner's own claims.
func (self *LocalUserNat) releaseSourceRetirementWithLock(ownerId uint64, sourceId Id) {
	sourceOwnerIds := self.sourceRetirementSourceIds[sourceId]
	delete(sourceOwnerIds, ownerId)
	if len(sourceOwnerIds) != 0 {
		return
	}
	delete(self.sourceRetirementSourceIds, sourceId)
	delete(self.sourceRetirementDoneIds, sourceId)
	for _, callback := range self.sourceRetirementCallbacks {
		callback(sourceId, false)
	}
}

// Registers one shard and replays current tombstones before it can process a
// packet. The returned unsubscribe is idempotent.
func (self *LocalUserNat) addSourceRetirementCallback(callback sourceRetirementFunction) func() {
	self.sourceRetirementLock.Lock()
	for {
		self.nextSourceRetirementCb += 1
		if self.nextSourceRetirementCb != 0 {
			break
		}
	}
	callbackId := self.nextSourceRetirementCb
	self.sourceRetirementCallbacks[callbackId] = callback
	for sourceId := range self.sourceRetirementSourceIds {
		callback(sourceId, true)
	}
	self.sourceRetirementLock.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			self.sourceRetirementLock.Lock()
			delete(self.sourceRetirementCallbacks, callbackId)
			self.sourceRetirementLock.Unlock()
		})
	}
}

// UdpKernelReceiveDropCount is the running total of datagrams the kernel
// dropped at this NAT's UDP flow sockets, counted as each socket closes.
func (self *LocalUserNat) UdpKernelReceiveDropCount() uint64 {
	return self.udpKernelReceiveDropCount.Load()
}

func (self *LocalUserNat) SecurityPolicyStats(reset bool) SecurityPolicyStats {
	return SecurityPolicyStats{}
}

// Takes the packet on success only: a true return transfers ownership, and on
// false the caller still owns it and must return it.
func (self *LocalUserNat) SendPacketWithTimeout(source TransferPath, provideMode protocol.ProvideMode,
	packet []byte, timeout time.Duration) bool {
	memory, admitted := self.reserveSendPacketsMemory([][]byte{packet})
	if !admitted {
		return false
	}
	// This list escapes into the queue. Build it only after admission; the
	// temporary list used by reserveSendPacketsMemory stays on the stack.
	return self.sendAdmittedTransferPacketsWithTimeout(source, TransferKey{}, provideMode, nil,
		[][]byte{packet}, timeout, memory)
}

// `SendPacketWithTimeout` for a batch of packets from one source.
// queueing a batch is one channel operation, which reduces wakeups when the
// caller already has multiple packets in hand.
// on success the local user nat owns `packets` and each packet in it.
// on failure the caller keeps ownership of all of the packets.
func (self *LocalUserNat) SendPacketsWithTimeout(source TransferPath, provideMode protocol.ProvideMode,
	packets [][]byte, timeout time.Duration) bool {
	return self.sendTransferPacketsWithTimeout(
		source,
		TransferKey{},
		provideMode,
		packets,
		timeout,
	)
}

// SendPacketBatch consumes every input packet and borrows the outer slice.
// A protocol-only burst uses bounded local owners and returns the accepted
// prefix count; a refused chunk and its unoffered suffix are returned here.
// A DATA or mixed batch is admitted in one reservation: whole, or, when the
// ledger has no room for all of it, its longest prefix the ledger has room
// for (natSendPacketBatchAdmittableCount), the suffix returned here for its
// senders to resend. So a batch of many flows' packets never shuts out the
// packets the ledger's progress room is kept for (natFlowProgressByteCount).
func (self *LocalUserNat) SendPacketBatch(
	source TransferPath,
	provideMode protocol.ProvideMode,
	packets [][]byte,
	timeout time.Duration,
) int {
	if len(packets) == 0 {
		return 0
	}
	protocolOnly := natProtocolOnlyPackets(packets)
	if protocolOnly && providerReturnBatchMaxFrames < len(packets) {
		// Bound each queued protocol owner without rejecting a legal native
		// read burst merely because its caller collected more than one owner.
		// The recursive calls have at most the fixed frame count, so recursion
		// is one level. Each owns its copied slice and consumes its full input.
		var deadline time.Time
		if timeout > 0 {
			deadline = time.Now().Add(timeout)
		}
		accepted := 0
		for start := 0; start < len(packets); {
			end := min(start+providerReturnBatchMaxFrames, len(packets))
			remaining := timeout
			if timeout > 0 {
				remaining = max(time.Duration(0), time.Until(deadline))
			}
			count := self.SendPacketBatch(source, provideMode, packets[start:end], remaining)
			accepted += count
			if count != end-start {
				// This chunk already consumed its own rejected roots. Only
				// later, never-offered roots remain ours to return.
				for _, packet := range packets[end:] {
					MessagePoolReturn(packet)
				}
				return accepted
			}
			start = end
		}
		return accepted
	}
	var budget *TransferMemoryBudget
	if self.settings != nil {
		budget = self.settings.MemoryBudget
	}
	if protocolOnly {
		budget = nil
	}
	if count := natSendPacketBatchAdmittableCount(budget, packets); count < len(packets) {
		refusedByteCount := ByteCount(0)
		for _, packet := range packets[count:] {
			refusedByteCount = addReceiveQueueByteCount(refusedByteCount, 24+64+natPacketMemoryByteCount(packet))
			MessagePoolReturn(packet)
		}
		self.flowCounters.packetsLedgerRefused(budget, refusedByteCount, len(packets)-count)
		if count == 0 {
			return 0
		}
		packets = packets[:count]
	}
	metadata, admitted := reserveNatMemory(budget, ByteCount(128+24*len(packets)))
	if !admitted {
		self.flowCounters.packetsLedgerRefused(budget, ByteCount(128+24*len(packets)), len(packets))
		for _, packet := range packets {
			MessagePoolReturn(packet)
		}
		return 0
	}
	defer metadata.release()
	// SendPacketsWithTimeout queues the list itself. Preserve the batch-client
	// contract by owning the slice metadata while retaining packet ownership.
	ownedPackets := slices.Clone(packets)
	if self.SendPacketsWithTimeout(source, provideMode, ownedPackets, timeout) {
		return len(packets)
	}
	for _, packet := range packets {
		MessagePoolReturn(packet)
	}
	return 0
}

// Queues provider ingress without discarding its receiver-visible reply lane.
func (self *LocalUserNat) sendTransferPacketsWithTimeout(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	packets [][]byte,
	timeout time.Duration,
	completed ...func(),
) bool {
	return self.sendEgressTransferPacketsWithTimeout(source, transferKey, provideMode, nil,
		packets, timeout, completed...)
}

// Queues provider ingress with the peer it came from, so each flow the packets
// open reaches the egress hook with that peer's seals. A nil peer is a packet
// with none; a non-nil one must not be written after this call.
func (self *LocalUserNat) sendEgressTransferPacketsWithTimeout(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	egressPeer *Peer,
	packets [][]byte,
	timeout time.Duration,
	completed ...func(),
) bool {
	memory, admitted := self.reserveSendPacketsMemory(packets)
	if !admitted {
		if len(completed) > 0 && completed[0] != nil {
			completed[0]()
		}
		return false
	}
	return self.sendAdmittedTransferPacketsWithTimeout(source, transferKey, provideMode, egressPeer,
		packets, timeout, memory, completed...)
}

// How many of a DATA or mixed batch's packets, from its start, the ledger
// has room for now: SendPacketBatch's list (128 bytes and 24 a packet) and
// the batch's queue (256 bytes and 64 a packet, and each packet,
// reserveSendPacketsMemory). All of them without a ledger. A lost race for the
// room after this read leaves the batch's admission to refuse it, as before.
func natSendPacketBatchAdmittableCount(budget *TransferMemoryBudget, packets [][]byte) int {
	if budget == nil {
		return len(packets)
	}
	available := budget.Available()
	byteCount := ByteCount(128 + 256)
	for i, packet := range packets {
		byteCount = addReceiveQueueByteCount(byteCount, 24+64+natPacketMemoryByteCount(packet))
		if available < byteCount {
			return i
		}
	}
	return len(packets)
}

func (self *LocalUserNat) reserveSendPacketsMemory(packets [][]byte) (natMemoryReservation, bool) {
	if natProtocolOnlyPackets(packets) {
		// A public batch previously drew its packet-list/root bound from byte
		// admission. Retain a concrete owner-count limit after the exemption.
		return natMemoryReservation{}, len(packets) <= providerReturnBatchMaxFrames
	}
	if self.settings != nil && self.settings.MemoryBudget != nil {
		bytes := ByteCount(256 + 64*len(packets))
		for _, packet := range packets {
			bytes = addReceiveQueueByteCount(bytes, natPacketMemoryByteCount(packet))
		}
		budget := self.settings.MemoryBudget
		memory, admitted := reserveNatMemory(budget, bytes)
		if !admitted {
			self.flowCounters.packetsLedgerRefused(budget, bytes, len(packets))
		}
		return memory, admitted
	}
	return natMemoryReservation{}, true
}

// Keep closure capture and queue-owner allocation below the admission edge.
func (self *LocalUserNat) sendAdmittedTransferPacketsWithTimeout(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	egressPeer *Peer,
	packets [][]byte,
	timeout time.Duration,
	memory natMemoryReservation,
	completed ...func(),
) bool {
	var disposition *localUserNatSendDisposition
	if memory.budget != nil || 0 < len(completed) && completed[0] != nil {
		disposition = newLocalUserNatSendDisposition(func() {
			memory.release()
			if len(completed) > 0 && completed[0] != nil {
				completed[0]()
			}
		})
	}
	if !self.beginSend() {
		disposition.finish()
		return false
	}
	defer self.sendWg.Done()

	sendPacket := &SendPacket{
		source:      source.LocalMask(),
		transferKey: transferKey,
		provideMode: provideMode,
		egressPeer:  egressPeer,
		packets:     packets,
		disposition: disposition,
	}
	// fast path without arming a timer
	select {
	case self.sendPackets <- sendPacket:
		return true
	default:
	}
	if timeout < 0 {
		select {
		case <-self.ctx.Done():
			sendPacket.finish()
			return false
		case self.sendPackets <- sendPacket:
			return true
		}
	} else if 0 == timeout {
		select {
		case <-self.ctx.Done():
			sendPacket.finish()
			return false
		case self.sendPackets <- sendPacket:
			return true
		default:
			// full
			sendPacket.finish()
			return false
		}
	} else {
		select {
		case <-self.ctx.Done():
			sendPacket.finish()
			return false
		case self.sendPackets <- sendPacket:
			return true
		case <-time.After(timeout):
			// full
			sendPacket.finish()
			return false
		}
	}
}

// beginSend registers one sender before shutdown can start waiting for all
// possible channel publications. The lock makes WaitGroup.Add and Wait
// mutually exclusive, so a canceled NAT cannot acquire a late queued batch.
func (self *LocalUserNat) beginSend() bool {
	if !hostOpensSockets {
		return false
	}
	self.sendLock.Lock()
	defer self.sendLock.Unlock()
	if self.sendClosed || self.ctx.Err() != nil {
		return false
	}
	self.sendWg.Add(1)
	return true
}

// stopSending closes admission and releases senders blocked on a full queue.
func (self *LocalUserNat) stopSending() {
	self.sendLock.Lock()
	self.sendClosed = true
	self.sendLock.Unlock()
	self.cancel()
}

// `SendPacketFunction`
// Takes the packet on success only: a true return transfers ownership, and on
// false the caller still owns it and must return it.
func (self *LocalUserNat) SendPacket(source TransferPath, provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool {
	return self.SendPacketWithTimeout(source, provideMode, packet, timeout)
}

// `SendPackets` for a batch of packets from one source. see `SendPacketsWithTimeout`.
//
// Takes every packet on success only: a true return transfers ownership of all
// of them, and on false the caller still owns all of them and must return
// them. The batch is all-or-nothing, so the boolean is not a per-packet
// result.
func (self *LocalUserNat) SendPackets(source TransferPath, provideMode protocol.ProvideMode, packets [][]byte, timeout time.Duration) bool {
	return self.SendPacketsWithTimeout(source, provideMode, packets, timeout)
}

// func (self *LocalUserNat) ReceiveN(source TransferPath, provideMode protocol.ProvideMode, packet []byte, n int) {
//     self.Receive(source, provideMode, packet[0:n])
// }

func (self *LocalUserNat) AddReceivePacketCallback(receiveCallback ReceivePacketFunction) func() {
	callbackId := self.receiveCallbacks.Add(receiveCallback)
	return func() {
		self.receiveCallbacks.Remove(callbackId)
	}
}

// Registers an internal provider return callback that retains the transfer
// lane. Public packet consumers continue to receive only the source path.
func (self *LocalUserNat) addReceiveTransferPacketCallback(
	receiveCallback receiveTransferPacketFunction,
) func() {
	callbackId := self.receiveTransferCallbacks.Add(receiveCallback)
	return func() {
		self.receiveTransferCallbacks.Remove(callbackId)
	}
}

// func (self *LocalUserNat) RemoveReceivePacketCallback(receiveCallback ReceivePacketFunction) {
//     self.receiveCallbacks.Remove(receiveCallback)
// }

// Delivers one borrowed packet while retaining its key and recovery owner.
func (self *LocalUserNat) receiveTransfer(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	recoveryMode receiveRecoveryMode,
	ipPath *IpPath,
	packet []byte,
) {
	for _, receiveCallback := range self.receiveTransferCallbacks.Get() {
		HandleError(func() {
			receiveCallback(source, transferKey, provideMode, recoveryMode, ipPath, packet)
		})
	}
	for _, receiveCallback := range self.receiveCallbacks.Get() {
		HandleError(func() {
			receiveCallback(source, provideMode, ipPath, packet)
		})
	}
}

// Adapts legacy direct buffer construction to the keyed internal callback.
func receiveTransferPacketAdapter(receiveCallback ReceivePacketFunction) receiveTransferPacketFunction {
	return func(
		source TransferPath,
		_ TransferKey,
		provideMode protocol.ProvideMode,
		_ receiveRecoveryMode,
		ipPath *IpPath,
		packet []byte,
	) {
		receiveCallback(source, provideMode, ipPath, packet)
	}
}

// receiveTransferPackets fans a flow's packet batch to the registered batch
// callbacks (the provider return path coalesces it into one wire Pack).
// Batch consumers take the batch exclusively: when any is registered, the
// per-packet callbacks do not see these packets (the flow read-loop only
// falls back to per-packet delivery when receivePackets reports
// not-batched). A nat therefore has either batch consumers (the provider
// exit nat) or per-packet consumers (the device local nats), not both.
// The batch callback shares read-only what it retains; the read-loop keeps
// buffer ownership.
func (self *LocalUserNat) receiveTransferPackets(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	recoveryMode receiveRecoveryMode,
	ipPath *IpPath,
	packets [][]byte,
) (batched bool) {
	transferBatchCallbacks := self.receiveTransferPacketsCallbacks.Get()
	for _, receiveCallback := range transferBatchCallbacks {
		HandleError(func() {
			receiveCallback(source, transferKey, provideMode, recoveryMode, ipPath, packets)
		})
		batched = true
	}
	batchCallbacks := self.receivePacketsCallbacks.Get()
	for _, batchCallback := range batchCallbacks {
		HandleError(func() {
			batchCallback(source, provideMode, ipPath, packets)
		})
		batched = true
	}
	return batched
}

// AddReceivePacketsCallback registers a batch receive callback (see
// receiveTransferPackets). A batch callback borrows the flow's drained packet buffers
// for the duration of the call; the read loop retains ownership.
func (self *LocalUserNat) AddReceivePacketsCallback(receiveCallback ReceivePacketsFunction) func() {
	callbackId := self.receivePacketsCallbacks.Add(receiveCallback)
	return func() {
		self.receivePacketsCallbacks.Remove(callbackId)
	}
}

// Registers the keyed batch counterpart for the provider return path.
func (self *LocalUserNat) addReceiveTransferPacketsCallback(
	receiveCallback receiveTransferPacketsFunction,
) func() {
	callbackId := self.receiveTransferPacketsCallbacks.Add(receiveCallback)
	return func() {
		self.receiveTransferPacketsCallbacks.Remove(callbackId)
	}
}

// addTcpFlowCloseCallback registers an internal provider lifecycle consumer.
func (self *LocalUserNat) addTcpFlowCloseCallback(callback tcpFlowCloseFunction) func() {
	callbackId := self.tcpFlowCloseCallbacks.Add(callback)
	return func() {
		self.tcpFlowCloseCallbacks.Remove(callbackId)
	}
}

// closeTcpFlow delivers one synchronous, nonblocking lifecycle edge.
func (self *LocalUserNat) closeTcpFlow(source TransferPath, ipPath *IpPath) {
	for _, callback := range self.tcpFlowCloseCallbacks.Get() {
		HandleError(func() {
			callback(source, ipPath)
		})
	}
}

func (self *LocalUserNat) Run() {
	shardCount := max(1, self.settings.SendShardCount)
	var shardSendPackets []chan *SendPacket
	var shardWg sync.WaitGroup
	defer func() {
		self.stopSending()
		self.sendWg.Wait()
		shardWg.Wait()
		returnQueuedSendPackets(self.sendPackets)
		for _, sendPackets := range shardSendPackets {
			returnQueuedSendPackets(sendPackets)
		}
	}()

	if !hostOpensSockets {
		// beginSend takes no packet either
		<-self.ctx.Done()
		return
	}
	if shardCount == 1 {
		self.runSendShard(self.sendPackets)
		return
	}

	// shard the send dispatch. flows are pinned to a shard by their address
	// tuple, which preserves the per flow lossless in-order assumption.
	shardSendPackets = make([]chan *SendPacket, shardCount)
	for i := 0; i < shardCount; i += 1 {
		sendPackets := make(chan *SendPacket, self.settings.SequenceBufferSize)
		shardSendPackets[i] = sendPackets
		shardWg.Add(1)
		go func() {
			defer shardWg.Done()
			HandleError(func() {
				self.runSendShard(sendPackets)
			}, self.cancel)
		}()
	}

	forward := func(shard int, sendPacket *SendPacket) bool {
		select {
		case <-self.ctx.Done():
			if sendPacket.reliable == nil {
				for _, packet := range sendPacket.packets {
					MessagePoolReturn(packet)
				}
			}
			sendPacket.finish()
			return false
		case shardSendPackets[shard] <- sendPacket:
			return true
		}
	}

	route := func(sendPacket *SendPacket) bool {
		if len(sendPacket.packets) == 0 {
			sendPacket.finish()
			return true
		}
		// common case: all packets in the batch are for one shard
		shard := sendShard(sendPacket.packets[0], shardCount)
		split := false
		for _, packet := range sendPacket.packets[1:] {
			if sendShard(packet, shardCount) != shard {
				split = true
				break
			}
		}
		if !split {
			return forward(shard, sendPacket)
		}

		shardPackets := make([][][]byte, shardCount)
		for _, packet := range sendPacket.packets {
			packetShard := sendShard(packet, shardCount)
			shardPackets[packetShard] = append(shardPackets[packetShard], packet)
		}
		childCount := 0
		for _, packets := range shardPackets {
			if 0 < len(packets) {
				childCount += 1
			}
		}
		sendPacket.disposition.add(childCount - 1)
		for packetShard, packets := range shardPackets {
			if len(packets) == 0 {
				continue
			}
			shardSendPacket := &SendPacket{
				source:      sendPacket.source,
				transferKey: sendPacket.transferKey,
				provideMode: sendPacket.provideMode,
				egressPeer:  sendPacket.egressPeer,
				packets:     packets,
				disposition: sendPacket.disposition,
			}
			if !forward(packetShard, shardSendPacket) {
				for _, returnPackets := range shardPackets[packetShard+1:] {
					if len(returnPackets) == 0 {
						continue
					}
					for _, packet := range returnPackets {
						MessagePoolReturn(packet)
					}
					sendPacket.disposition.finish()
				}
				return false
			}
		}
		return true
	}

send:
	for {
		select {
		case <-self.ctx.Done():
			return
		case sendPacket := <-self.sendPackets:
			self.reliableCapacity.notify()
			if !route(sendPacket) {
				return
			}
			// opportunistically drain queued packets to reduce wakeups
			for {
				select {
				case <-self.ctx.Done():
					return
				case sendPacket := <-self.sendPackets:
					if !route(sendPacket) {
						return
					}
				default:
					continue send
				}
			}
		}
	}
}

// returnQueuedSendPackets releases packet ownership left in a retired dispatch
// queue. Callers first stop and join every possible producer of the queue.
func returnQueuedSendPackets(sendPackets chan *SendPacket) {
	for {
		select {
		case sendPacket := <-sendPackets:
			func() {
				defer sendPacket.finish()
				if sendPacket.reliable == nil {
					for _, packet := range sendPacket.packets {
						MessagePoolReturn(packet)
					}
				}
			}()
		default:
			return
		}
	}
}

// pins a packet to a send shard by its address tuple.
// all packets of a flow map to the same shard.
func sendShard(ipPacket []byte, shardCount int) int {
	// fnv-1a over the address tuple
	hash := uint32(2166136261)
	hashBytes := func(b []byte) {
		for _, c := range b {
			hash = (hash ^ uint32(c)) * 16777619
		}
	}
	if 0 < len(ipPacket) {
		switch uint8(ipPacket[0]) >> 4 {
		case 4:
			if Ipv4HeaderSizeWithoutExtensions <= len(ipPacket) {
				hashBytes(ipPacket[12:20])
				headerByteCount := int(ipPacket[0]&0xf) * 4
				flagsAndOffset := binary.BigEndian.Uint16(ipPacket[6:8])
				if flagsAndOffset&0x3fff != 0 {
					// Non-first fragments do not contain transport ports. Pin every
					// fragment of one datagram by its shared IPv4 identity instead.
					hashBytes(ipPacket[9:10])
					hashBytes(ipPacket[4:6])
				} else if ipProtocolNumber(ipPacket[9]) == ipProtocolNumberIcmp4 {
					// the first transport bytes are type/code/checksum, which
					// vary per packet; the echo identifier is the flow identity
					if headerByteCount+6 <= len(ipPacket) {
						hashBytes(ipPacket[headerByteCount+4 : headerByteCount+6])
					}
				} else if headerByteCount+4 <= len(ipPacket) {
					hashBytes(ipPacket[headerByteCount : headerByteCount+4])
				}
			}
		case 6:
			if Ipv6HeaderSize <= len(ipPacket) {
				hashBytes(ipPacket[8:40])
				nextHeader := ipProtocolNumber(ipPacket[6])
				transportOffset := Ipv6HeaderSize
				if isIpv6ExtensionHeader(ipPacket[6]) {
					// walk the chain so a flow with extension headers pins
					// to the same shard as its plain packets. Every fragment
					// of one datagram, including the first, pins by the
					// shared identification: non-first fragments carry no
					// transport ports.
					walk, ok := walkIpv6ExtensionHeaders(ipPacket)
					if !ok {
						break
					}
					if walk.fragmented {
						var identification [4]byte
						binary.BigEndian.PutUint32(identification[:], walk.fragment.identification)
						hashBytes(identification[:])
						break
					}
					nextHeader = walk.nextHeader
					transportOffset = walk.transportOffset
				}
				if nextHeader == ipProtocolNumberIcmp6 {
					// the echo identifier is the flow identity
					if transportOffset+6 <= len(ipPacket) {
						hashBytes(ipPacket[transportOffset+4 : transportOffset+6])
					}
				} else if transportOffset+4 <= len(ipPacket) {
					hashBytes(ipPacket[transportOffset : transportOffset+4])
				}
			}
		}
	}
	return int(hash % uint32(shardCount))
}

// One shard serves every flow pinned to it, so it never waits on one flow: it
// hands each packet to its flow's send queue without waiting
// (flowHandoffTimeout), and a flow whose queue is full, its upstream having
// stopped reading, drops the packet, counted (FlowQueueFullDropCount). The
// source's TCP resends a dropped segment, a SYN or FIN among them, as after
// any loss, the way reliable ingress retries a refusal. A reset, and a pure
// ACK on an established flow, never enter the queue (tcpSendWithOwner), and a
// new flow's SYN is the first item in its empty queue. A dropped UDP datagram
// or echo is lost, as at any full queue. A provider UDP flow on the shared
// readers has no send loop: its socket opens on a goroutine of its own, and
// the shard writes its datagrams without waiting on the socket, dropping, as
// at a full queue, one its kernel send buffer cannot take now
// (sendSharedSocket). Waiting the flow's WriteTimeout held every other flow's
// packets, the ACKs their downloads need among them, for up to 60 s behind
// one stalled upload, and a UDP flow's dial, inline under its buffer's lock,
// for as long as the dialer took (owner 2026-12-21: shared pumps never block
// on one flow).
func (self *LocalUserNat) runSendShard(sendPackets chan *SendPacket) {
	defer self.cancel()
	// never wait on a flow's send queue (above)
	const flowHandoffTimeout time.Duration = 0
	var fragmentMemory *natFragmentMemory
	if self.settings.MemoryBudget != nil {
		fragmentMemory = &natFragmentMemory{budget: self.settings.MemoryBudget}
	}
	defer fragmentMemory.releaseRebuilt()
	ipv4Fragments := newIpv4FragmentReassembler()
	if self.settings.MemoryBudget != nil {
		ipv4Fragments.maxRetainedBytes = natMemoryFragmentBytes
		ipv4Fragments.memory = fragmentMemory
	}
	defer ipv4Fragments.close()
	ipv6Fragments := newIpv6FragmentReassembler()
	if self.settings.MemoryBudget != nil {
		ipv6Fragments.maxRetainedBytes = natMemoryFragmentBytes
		ipv6Fragments.memory = fragmentMemory
	}
	defer ipv6Fragments.close()

	udp4Buffer := newUdp4BufferWithTransferKey(self.ctx, self.receiveTransfer, self.settings.UdpBufferSettings)
	udp6Buffer := newUdp6BufferWithTransferKey(self.ctx, self.receiveTransfer, self.settings.UdpBufferSettings)
	tcp4Buffer := newTcp4BufferWithTransferKey(self.ctx, self.receiveTransfer, self.settings.TcpBufferSettings)
	tcp6Buffer := newTcp6BufferWithTransferKey(self.ctx, self.receiveTransfer, self.settings.TcpBufferSettings)
	udp4Buffer.egressRealism = &self.egressRealism
	udp6Buffer.egressRealism = &self.egressRealism
	tcp4Buffer.egressRealism = &self.egressRealism
	tcp6Buffer.egressRealism = &self.egressRealism
	udp4Buffer.flowCounters = &self.flowCounters.udp
	udp6Buffer.flowCounters = &self.flowCounters.udp
	tcp4Buffer.flowCounters = &self.flowCounters.tcp
	tcp6Buffer.flowCounters = &self.flowCounters.tcp
	tcp4Buffer.admissionCapacity = &self.reliableCapacity
	tcp6Buffer.admissionCapacity = &self.reliableCapacity
	tcp4Buffer.flowCloseCallback = self.closeTcpFlow
	tcp6Buffer.flowCloseCallback = self.closeTcpFlow
	icmp4Buffer := newIcmp4BufferWithTransferKey(self.ctx, self.receiveTransfer, self.settings.IcmpBufferSettings)
	icmp6Buffer := newIcmp6BufferWithTransferKey(self.ctx, self.receiveTransfer, self.settings.IcmpBufferSettings)
	icmp4Buffer.flowCounters = &self.flowCounters.icmp
	icmp6Buffer.flowCounters = &self.flowCounters.icmp
	icmp4Buffer.echoLimiter = self.icmpEchoLimiter
	icmp6Buffer.echoLimiter = self.icmpEchoLimiter
	sourceRetirementUnsub := self.addSourceRetirementCallback(func(sourceId Id, retired bool) []<-chan struct{} {
		var doneChannels []<-chan struct{}
		doneChannels = append(doneChannels, udp4Buffer.setSourceRetired(sourceId, retired)...)
		doneChannels = append(doneChannels, udp6Buffer.setSourceRetired(sourceId, retired)...)
		doneChannels = append(doneChannels, tcp4Buffer.setSourceRetired(sourceId, retired)...)
		doneChannels = append(doneChannels, tcp6Buffer.setSourceRetired(sourceId, retired)...)
		doneChannels = append(doneChannels, icmp4Buffer.setSourceRetired(sourceId, retired)...)
		doneChannels = append(doneChannels, icmp6Buffer.setSourceRetired(sourceId, retired)...)
		return doneChannels
	})
	defer sourceRetirementUnsub()
	defer func() {
		// Dispatch has stopped and its context is terminal. Join every flow
		// owner before this shard can publish completion to LocalUserNat.Run.
		self.cancel()
		if self.settings.beforeFlowWorkersWaitForTest != nil {
			self.settings.beforeFlowWorkersWaitForTest()
		}
		udp4Buffer.waitForLifecycle()
		udp6Buffer.waitForLifecycle()
		tcp4Buffer.waitForLifecycle()
		tcp6Buffer.waitForLifecycle()
		icmp4Buffer.waitForLifecycle()
		icmp6Buffer.waitForLifecycle()
	}()
	// the per-flow read-loops route their drained batch through
	// receiveTransferPackets, which coalesces it into one wire Pack when a batch
	// consumer is registered (the provider return path) and otherwise
	// reports not-batched so the loop falls back to per-packet delivery.
	// The check is live (per batch), since the provider registers its batch
	// callback after this nat's Run starts.
	udp4Buffer.receiveTransferPacketsCallback = self.receiveTransferPackets
	udp6Buffer.receiveTransferPacketsCallback = self.receiveTransferPackets
	udp4Buffer.prepareReturnReadCallback = self.prepareUdpReturnRead
	udp6Buffer.prepareReturnReadCallback = self.prepareUdpReturnRead
	udp4Buffer.providerReturnCapacity = &self.providerReturnCapacity
	udp6Buffer.providerReturnCapacity = &self.providerReturnCapacity
	udp4Buffer.kernelReceiveDropCount = &self.udpKernelReceiveDropCount
	udp6Buffer.kernelReceiveDropCount = &self.udpKernelReceiveDropCount
	tcp4Buffer.receiveTransferPacketsCallback = self.receiveTransferPackets
	tcp6Buffer.receiveTransferPacketsCallback = self.receiveTransferPackets
	icmp4Buffer.receiveTransferPacketsCallback = self.receiveTransferPackets
	icmp6Buffer.receiveTransferPacketsCallback = self.receiveTransferPackets
	// every flow these buffers open asks the NAT's egress hook, and the hook's
	// closes reach them through this shard's scan
	udp4Buffer.egress = self.egress
	udp6Buffer.egress = self.egress
	tcp4Buffer.egress = self.egress
	tcp6Buffer.egress = self.egress
	icmp4Buffer.egress = self.egress
	icmp6Buffer.egress = self.egress
	egressScanUnsub := self.egress.addShardScan(func(
		match func(*egressFlowState) bool,
		handles []egressFlowHandle,
	) []egressFlowHandle {
		handles = tcp4Buffer.appendEgressFlows(match, handles)
		handles = tcp6Buffer.appendEgressFlows(match, handles)
		handles = udp4Buffer.appendEgressFlows(match, handles)
		handles = udp6Buffer.appendEgressFlows(match, handles)
		handles = icmp4Buffer.appendEgressFlows(match, handles)
		handles = icmp6Buffer.appendEgressFlows(match, handles)
		return handles
	})
	defer egressScanUnsub()

	// parsed per-packet views. these are copied by value into the send items,
	// so the locals can be reused across packets.
	var udpPacket parsedUdp
	var tcpPacket parsedTcp
	var icmpPacket parsedIcmp

	handleIpPacket := func(source TransferPath, transferKey TransferKey, provideMode protocol.ProvideMode, egressPeer *Peer, ipPacket []byte) {
		if len(ipPacket) == 0 {
			MessagePoolReturn(ipPacket)
			return
		}
		ipVersion := uint8(ipPacket[0]) >> 4
		switch ipVersion {
		case 4:
			ipPacket = ipv4Fragments.process(source, transferKey, provideMode, ipPacket)
			if ipPacket == nil {
				return
			}
			ipProtocol, sourceIp, destinationIp, transport, ok := parseIpv4(ipPacket)
			if !ok {
				// malformed, drop
				MessagePoolReturn(ipPacket)
				return
			}
			switch ipProtocol {
			case ipProtocolNumberUdp:
				if !parseUdpPacket(sourceIp, destinationIp, transport, &udpPacket) {
					// malformed, drop
					MessagePoolReturn(ipPacket)
					return
				}
				udpPacket.ttl = ipPacket[8]
				udpPacket.egressPeer = egressPeer
				c := func() bool {
					success, err := udp4Buffer.sendTransferKey(
						source,
						transferKey,
						provideMode,
						&udpPacket,
						flowHandoffTimeout,
						ipPacket,
					)
					return success && err == nil
				}
				delivered := false
				if self.log.V(2).Enabled() {
					delivered = TraceWithReturn(
						fmt.Sprintf("[lnr]send udp4 %s<-%s", self.clientTag, source.SourceId),
						c,
					)
				} else {
					delivered = c()
				}
				if !delivered {
					// full/timeout drop: the sequence never took ownership
					MessagePoolReturn(ipPacket)
				}
			case ipProtocolNumberTcp:
				if !parseTcpPacket(sourceIp, destinationIp, transport, &tcpPacket) {
					// malformed, drop
					MessagePoolReturn(ipPacket)
					return
				}
				tcpPacket.ttl = ipPacket[8]
				tcpPacket.egressPeer = egressPeer
				c := func() bool {
					success, err := tcp4Buffer.sendTransferKey(
						source,
						transferKey,
						provideMode,
						&tcpPacket,
						flowHandoffTimeout,
						ipPacket,
					)
					return success && err == nil
				}
				delivered := false
				if self.log.V(2).Enabled() {
					delivered = TraceWithReturn(
						fmt.Sprintf("[lnr]send tcp4 %s<-%s", self.clientTag, source.SourceId),
						c,
					)
				} else {
					delivered = c()
				}
				if !delivered {
					// full/timeout drop: the sequence never took ownership
					MessagePoolReturn(ipPacket)
				}
			case ipProtocolNumberIcmp4:
				if mtu, embedded, ok := ipParseIcmpv4FragmentationNeeded(transport); ok {
					// the source is telling us a packet we built toward it
					// was too big for its path: shrink that flow, then drop
					// the message itself (nothing to forward)
					applyPathMtu(source, 4, embedded, mtu, tcp4Buffer, udp4Buffer)
					MessagePoolReturn(ipPacket)
					return
				}
				if !parseIcmpPacket(4, sourceIp, destinationIp, transport, &icmpPacket) {
					// unsupported type or malformed, drop
					MessagePoolReturn(ipPacket)
					return
				}
				if !icmpPacket.echoRequest {
					// an outbound echo reply is always an orphan: unsolicited
					// inbound pings cannot reach a source, and the egress
					// backends cannot send one anyway (see ICMP.md)
					MessagePoolReturn(ipPacket)
					return
				}
				icmpPacket.ttl = ipPacket[8]
				icmpPacket.egressPeer = egressPeer
				c := func() bool {
					success, err := icmp4Buffer.sendTransferKey(
						source,
						transferKey,
						provideMode,
						&icmpPacket,
						flowHandoffTimeout,
						ipPacket,
					)
					return success && err == nil
				}
				delivered := false
				if self.log.V(2).Enabled() {
					delivered = TraceWithReturn(
						fmt.Sprintf("[lnr]send icmp4 %s<-%s", self.clientTag, source.SourceId),
						c,
					)
				} else {
					delivered = c()
				}
				if !delivered {
					// full/timeout drop: the sequence never took ownership
					MessagePoolReturn(ipPacket)
				}
			default:
				// no support for this protocol, drop
				MessagePoolReturn(ipPacket)
			}
		case 6:
			ipPacket = ipv6Fragments.process(source, transferKey, provideMode, ipPacket)
			if ipPacket == nil {
				return
			}
			ipProtocol, sourceIp, destinationIp, transport, ok := parseIpv6(ipPacket)
			if !ok {
				// malformed, drop
				MessagePoolReturn(ipPacket)
				return
			}
			switch ipProtocol {
			case ipProtocolNumberUdp:
				if !parseUdpPacket(sourceIp, destinationIp, transport, &udpPacket) {
					// malformed, drop
					MessagePoolReturn(ipPacket)
					return
				}
				udpPacket.ttl = ipPacket[7]
				udpPacket.egressPeer = egressPeer
				c := func() bool {
					success, err := udp6Buffer.sendTransferKey(
						source,
						transferKey,
						provideMode,
						&udpPacket,
						flowHandoffTimeout,
						ipPacket,
					)
					return success && err == nil
				}
				delivered := false
				if self.log.V(2).Enabled() {
					delivered = TraceWithReturn(
						fmt.Sprintf("[lnr]send udp6 %s<-%s", self.clientTag, source.SourceId),
						c,
					)
				} else {
					delivered = c()
				}
				if !delivered {
					// full/timeout drop: the sequence never took ownership
					MessagePoolReturn(ipPacket)
				}
			case ipProtocolNumberTcp:
				if !parseTcpPacket(sourceIp, destinationIp, transport, &tcpPacket) {
					// malformed, drop
					MessagePoolReturn(ipPacket)
					return
				}
				tcpPacket.ttl = ipPacket[7]
				tcpPacket.egressPeer = egressPeer
				c := func() bool {
					success, err := tcp6Buffer.sendTransferKey(
						source,
						transferKey,
						provideMode,
						&tcpPacket,
						flowHandoffTimeout,
						ipPacket,
					)
					return success && err == nil
				}
				delivered := false
				if self.log.V(2).Enabled() {
					delivered = TraceWithReturn(
						fmt.Sprintf("[lnr]send tcp6 %s<-%s", self.clientTag, source.SourceId),
						c,
					)
				} else {
					delivered = c()
				}
				if !delivered {
					// full/timeout drop: the sequence never took ownership
					MessagePoolReturn(ipPacket)
				}
			case ipProtocolNumberIcmp6:
				if 0 < len(transport) && isIcmpv6LinkControlType(transport[0]) {
					// neighbor discovery, router discovery, mld and redirect
					// are link-local chatter with no meaning across a
					// point-to-point tunnel: drop silently, never log
					MessagePoolReturn(ipPacket)
					return
				}
				if mtu, embedded, ok := ipParseIcmpv6PacketTooBig(transport); ok {
					// see the v4 fragmentation-needed case
					applyPathMtu(source, 6, embedded, mtu, tcp6Buffer, udp6Buffer)
					MessagePoolReturn(ipPacket)
					return
				}
				if !parseIcmpPacket(6, sourceIp, destinationIp, transport, &icmpPacket) {
					// unsupported type or malformed, drop
					MessagePoolReturn(ipPacket)
					return
				}
				if !icmpPacket.echoRequest {
					// an outbound echo reply is always an orphan (see the v4
					// case)
					MessagePoolReturn(ipPacket)
					return
				}
				// hop limit
				icmpPacket.ttl = ipPacket[7]
				icmpPacket.egressPeer = egressPeer
				c := func() bool {
					success, err := icmp6Buffer.sendTransferKey(
						source,
						transferKey,
						provideMode,
						&icmpPacket,
						flowHandoffTimeout,
						ipPacket,
					)
					return success && err == nil
				}
				delivered := false
				if self.log.V(2).Enabled() {
					delivered = TraceWithReturn(
						fmt.Sprintf("[lnr]send icmp6 %s<-%s", self.clientTag, source.SourceId),
						c,
					)
				} else {
					delivered = c()
				}
				if !delivered {
					// full/timeout drop: the sequence never took ownership
					MessagePoolReturn(ipPacket)
				}
			default:
				// no support for this protocol, drop
				MessagePoolReturn(ipPacket)
			}
		default:
			// unknown IP version, drop
			MessagePoolReturn(ipPacket)
		}
	}

	handleSendPacket := func(sendPacket *SendPacket) {
		self.reliableCapacity.notify()
		defer sendPacket.finish()
		if self.beforeSendPacketForTest != nil {
			self.beforeSendPacketForTest(sendPacket)
		}
		if owner := sendPacket.reliable; owner != nil {
			sendPacket.reliable = nil
			func() {
				defer func() {
					if failure := recover(); failure != nil {
						owner.operation.complete(false)
						panic(failure)
					}
				}()
				owner.enterTcp(tcp4Buffer, tcp6Buffer)
			}()
			if self.afterSendPacketForTest != nil {
				self.afterSendPacketForTest()
			}
			return
		}
		for _, ipPacket := range sendPacket.packets {
			handleIpPacket(sendPacket.source, sendPacket.transferKey, sendPacket.provideMode, sendPacket.egressPeer, ipPacket)
			fragmentMemory.releaseRebuilt()
			if self.afterSendPacketForTest != nil {
				self.afterSendPacketForTest()
			}
		}
	}

send:
	for {
		select {
		case <-self.ctx.Done():
			return
		case sendPacket := <-sendPackets:
			handleSendPacket(sendPacket)
			// opportunistically drain queued packets to reduce wakeups
			for {
				select {
				case <-self.ctx.Done():
					return
				case sendPacket := <-sendPackets:
					handleSendPacket(sendPacket)
				default:
					continue send
				}
			}
		}
	}
}

func (self *LocalUserNat) Close() {
	self.stopSending()
}

// A successful join is the ownership barrier for queued packets and every
// protocol-flow worker admitted before Close.
func (self *LocalUserNat) CloseAndWait(ctx context.Context) error {
	self.Close()
	if self.beforeRunDoneWaitForTest != nil {
		self.beforeRunDoneWaitForTest()
	}
	return waitForLifecycleDone(ctx, self.runDone, "local user NAT")
}

// a batch of packets from one source
type SendPacket struct {
	source      TransferPath
	transferKey TransferKey
	provideMode protocol.ProvideMode
	// the peer the packets came from, for the egress hook; nil for none
	egressPeer  *Peer
	packets     [][]byte
	disposition *localUserNatSendDisposition
	reliable    *providerReliablePacket
}

// One provider admission can fan into several LocalUserNat send shards. The
// shared disposition releases it only after every child has either handed all
// packets to protocol flow ownership or returned them to the message pool.
type localUserNatSendDisposition struct {
	remaining atomic.Int64
	completed func()
}

func newLocalUserNatSendDisposition(completed func()) *localUserNatSendDisposition {
	disposition := &localUserNatSendDisposition{completed: completed}
	disposition.remaining.Store(1)
	return disposition
}

func (self *localUserNatSendDisposition) add(count int) {
	if self != nil && 0 < count {
		self.remaining.Add(int64(count))
	}
}

func (self *localUserNatSendDisposition) finish() {
	if self != nil && self.remaining.Add(-1) == 0 {
		HandleError(self.completed)
	}
}

func (self *SendPacket) finish() {
	if self != nil {
		if owner := self.reliable; owner != nil {
			self.reliable = nil
			owner.operation.complete(false)
		}
		self.disposition.finish()
	}
}

// comparable
type BufferId4 struct {
	source          TransferPath
	sourceIp        [4]byte
	sourcePort      int
	destinationIp   [4]byte
	destinationPort int
}

func NewBufferId4(source TransferPath, sourceIp net.IP, sourcePort int, destinationIp net.IP, destinationPort int) BufferId4 {
	return BufferId4{
		source:          source,
		sourceIp:        [4]byte(sourceIp),
		sourcePort:      sourcePort,
		destinationIp:   [4]byte(destinationIp),
		destinationPort: destinationPort,
	}
}

// comparable
type BufferId6 struct {
	source          TransferPath
	sourceIp        [16]byte
	sourcePort      int
	destinationIp   [16]byte
	destinationPort int
}

func NewBufferId6(source TransferPath, sourceIp net.IP, sourcePort int, destinationIp net.IP, destinationPort int) BufferId6 {
	return BufferId6{
		source:          source,
		sourceIp:        [16]byte(sourceIp),
		sourcePort:      sourcePort,
		destinationIp:   [16]byte(destinationIp),
		destinationPort: destinationPort,
	}
}

// the smallest mtu a path-mtu signal may shrink a flow to: the link minimum
// of each family (rfc 791 §3.2 requires 68 but 576 is the practical floor
// every stack assumes; rfc 8200 §5 requires 1280)
const (
	ipv4MinimumPathMtu = 576
	ipv6MinimumPathMtu = 1280
)

func ipMinimumPathMtu(ipVersion int) int {
	if ipVersion == 6 {
		return ipv6MinimumPathMtu
	}
	return ipv4MinimumPathMtu
}

// applyPathMtu routes an icmp path-mtu signal from a source to the flow it
// describes. `embedded` is the packet the source could not carry -- one this
// NAT built toward the source, so it runs destination->source -- and the flow
// it belongs to is the reverse tuple. A signal for a flow this NAT does not
// hold is ignored: a source cannot shrink a flow it does not own.
func applyPathMtu(
	source TransferPath,
	ipVersion int,
	embedded *IpPath,
	mtu int,
	tcpBuffer interface {
		applyPathMtuFor(TransferPath, *IpPath, int) bool
	},
	udpBuffer interface {
		applyPathMtuFor(TransferPath, *IpPath, int) bool
	},
) bool {
	if embedded == nil || embedded.Version != ipVersion {
		return false
	}
	switch embedded.Protocol {
	case IpProtocolTcp:
		return tcpBuffer.applyPathMtuFor(source, embedded, mtu)
	case IpProtocolUdp:
		return udpBuffer.applyPathMtuFor(source, embedded, mtu)
	default:
		return false
	}
}

type UdpBufferSettings struct {
	// Snapshot checked again when a provider flow opens its numeric destination.
	providerDialPolicy *providerNatDialPolicy
	// what a flow leaves its nat's ledger for data (natFlowDataRoomBytes)
	flowDataRoomByteCount ByteCount
	// the nat's FlowMemoryBudget, nil without one
	flowMemoryBudget *TransferMemoryBudget
	MemoryBudget     *TransferMemoryBudget
	// With a MemoryBudget, the heap of a flow's own state its claim covers
	// (natUdpFlowMemoryByteCount): the sequence, its socket and its
	// registration with the shared readers. A flow on the shared readers
	// (SocketReadShardCount, SharedSocketLifecycle) holds 3.1 to 3.4 KB, and
	// its open allocates 5.4 KB with its datagram and the echo's return,
	// whose packets are charged on their own (sdk
	// TestMemoryBoundScratchProviderLocalRouteUdpFlowsInFlight,
	// TestMemoryBoundScratchProviderLocalRouteUdpFlowOpenAllocation). The
	// shared readers' workers, buffers and tables are the nat's, in its fixed
	// claim: 25 to 30 KB of heap and 96 KiB of stacks measured, which with the
	// nat's own 31 to 37 KB and 32 to 64 KiB is within it. 4 KiB. A flow on
	// the portable reader and send loop adds its read buffer, one datagram's
	// packetization and its send queue to this, and FlowStackByteCount.
	// Non-positive charges none.
	FlowMemoryByteCount ByteCount
	// With a MemoryBudget, the goroutine stacks of a flow on the portable
	// per-flow reader and send loop, which its claim adds when the flow runs
	// them: 11.2 to 12.2 KB measured for its two goroutines, beside 7.5 to
	// 7.8 KB of heap with its read buffer and send queue (the sdk tests above
	// with no readiness shards). 16 KiB, 8 KiB a goroutine. A flow on the
	// shared readers has no goroutine of its own once its socket is open;
	// while it opens, its claim holds its opener's stack, one goroutine's
	// (natUdpFlowOpenerMemoryByteCount). Non-positive charges none.
	FlowStackByteCount ByteCount
	// Shadow observes the socket default; mirror applies the first datagram's
	// TTL/hop limit. Native (including the zero value) leaves sockets untouched.
	EgressTtlMode EgressTtlMode
	// nil resolves to the local user nat `Log`
	Log Logger
	// How long a flow with its own reader may be quiet both ways before it
	// ends. Positive.
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	IdleTimeout  time.Duration
	Mtu          int
	// Maximum accepted UDP payload; readers add one bounded detection byte.
	ReadBufferByteCount int
	SequenceBufferSize  int
	// the maximum number of payloads to process under a single write deadline.
	// udp datagrams cannot be coalesced, so each payload is one socket write.
	WriteBatchSize int
	// Number of ordered receive-dispatch shards shared by every UDP flow in
	// this address-family buffer. Zero retains the default of four for custom
	// settings built before this field existed. Each shard queue has
	// SequenceBufferSize slots, making aggregate user-space receive
	// backpressure independent of flow count.
	ReceiveShardCount int
	// SocketReadShardCount replaces one blocking socket-reader goroutine per
	// UDP flow with this many OS-readiness workers per address family. Zero
	// retains the portable per-flow reader. Constrained provider profiles turn
	// this on; generic/custom callers keep the established implementation until
	// their platform and latency cohorts are measured.
	SocketReadShardCount int
	// SharedSocketLifecycle writes each provider UDP datagram directly under
	// its flow lock and uses one buffer-level idle timer instead of retaining a
	// send goroutine, channel, and timer per flow. The write never waits on
	// the socket: a datagram its kernel send buffer cannot take now is dropped
	// and counted (FlowQueueFullDropCount), so WriteTimeout does not apply. A
	// flow's socket opens on a goroutine of its own, which ends with the open,
	// and the flow holds its datagrams meanwhile, up to SequenceBufferSize. It
	// requires the readiness poller; unsupported platforms fall back to the
	// established Run loop, as does a flow whose socket the poller cannot take.
	SharedSocketLifecycle bool
	// the number of open sockets per user
	// uses an lru cleanup where new sockets over the limit close old sockets
	UserLimit int
	// the number of open sockets across all users (per address family
	// buffer), an aggregate flow state and fd ceiling for hosts with a hard
	// process memory budget. uses the same lru cleanup as `UserLimit`.
	// 0 (the default) is no limit.
	GlobalLimit   int
	MaxWindowSize uint32
	// Tests inspect the configured socket before the first datagram is written.
	// Runs on the flow's opener; nil is a production no-op.
	afterSocketOpenForTest func(*UdpSequence, net.Conn)
	// Tests count the readiness shards' returns from their kernel wait. Runs
	// on each shard's goroutine; nil is a production no-op.
	afterSocketPollWaitForTest func()
	// Tests count the arms of a flow's idle timer. Runs on the flow's send
	// loop; nil is a production no-op.
	afterIdleTimerArmForTest func()
	// Tests order a flow's end before its first datagram is queued. Runs on
	// the dispatch shard, after the flow's lookup; nil is a production no-op.
	beforeSequenceSendForTest func(*UdpSequence)

	ConnectSettings
}

// iana ip protocol numbers, as carried in the ipv4 protocol and ipv6 next
// header fields. tcp, udp, and icmp echo are handled; other protocols are
// dropped. the icmp numbers also label the flow-teardown unreachable
// messages built by `ipOosUnreachable`, which are injected toward the
// source.
type ipProtocolNumber uint8

const (
	ipProtocolNumberIcmp4 = ipProtocolNumber(1)
	ipProtocolNumberTcp   = ipProtocolNumber(6)
	ipProtocolNumberUdp   = ipProtocolNumber(17)
	ipProtocolNumberIcmp6 = ipProtocolNumber(58)
)

// minimal parsed views of packets on the send path.
// these avoid per-packet decode allocations in the hot dispatch.
// all slices alias the backing ip packet, which stays valid while the
// owning send item holds the packet.

type parsedUdp struct {
	sourceIp        net.IP
	destinationIp   net.IP
	ttl             uint8
	sourcePort      uint16
	destinationPort uint16
	payload         []byte
	// the peer this packet came from, read when it opens a flow; nil for none
	egressPeer *Peer
}

type parsedTcp struct {
	sourceIp          net.IP
	destinationIp     net.IP
	ttl               uint8
	sourcePort        uint16
	destinationPort   uint16
	fin               bool
	syn               bool
	rst               bool
	psh               bool
	ack               bool
	seq               uint32
	ackNumber         uint32
	windowSize        uint16
	options           []byte
	enableMss         bool
	mss               uint32
	enableWindowScale bool
	windowScale       uint32
	enableTimestamp   bool
	timestampValue    uint32
	timestampEcho     uint32
	payload           []byte
	// the peer this SYN came from, read when it opens a flow; nil for none
	egressPeer *Peer
}

func (self *parsedTcp) flagsString() string {
	flags := []string{}
	if self.fin {
		flags = append(flags, "FIN")
	}
	if self.syn {
		flags = append(flags, "SYN")
	}
	if self.rst {
		flags = append(flags, "RST")
	}
	if self.psh {
		flags = append(flags, "PSH")
	}
	if self.ack {
		flags = append(flags, "ACK")
	}
	return strings.Join(flags, ", ")
}

// parses the ipv4 header. the returned slices alias `ipPacket`.
func parseIpv4(ipPacket []byte) (ipProtocol ipProtocolNumber, sourceIp net.IP, destinationIp net.IP, transport []byte, ok bool) {
	if len(ipPacket) < Ipv4HeaderSizeWithoutExtensions {
		return
	}
	headerByteCount := int(ipPacket[0]&0xf) * 4
	totalByteCount := int(binary.BigEndian.Uint16(ipPacket[2:4]))
	if headerByteCount < Ipv4HeaderSizeWithoutExtensions || totalByteCount < headerByteCount || len(ipPacket) < totalByteCount {
		return
	}
	// fragments are not reassembled: a non-first fragment has no transport
	// header and a first fragment has a truncated payload, so either would
	// misparse payload bytes as transport fields. one 16 bit load covers mf
	// plus the whole offset field (0x3fff); df and the reserved bit pass.
	if binary.BigEndian.Uint16(ipPacket[6:8])&0x3fff != 0 {
		return
	}
	ipProtocol = ipProtocolNumber(ipPacket[9])
	sourceIp = net.IP(ipPacket[12:16])
	destinationIp = net.IP(ipPacket[16:20])
	transport = ipPacket[headerByteCount:totalByteCount]
	ok = true
	return
}

// parses the ipv6 header. the returned slices alias `ipPacket`.
// the extension chain is walked (see ip_ipv6_ext.go), so `transport` starts
// after any hop-by-hop, routing, destination-options or atomic fragment
// headers and `ipProtocol` is the real upper-layer protocol. a non-atomic
// fragment fails the parse, mirroring parseIpv4: fragments are reassembled
// before they reach a parser, and a lone fragment would misparse payload
// bytes as transport fields.
func parseIpv6(ipPacket []byte) (ipProtocol ipProtocolNumber, sourceIp net.IP, destinationIp net.IP, transport []byte, ok bool) {
	if len(ipPacket) < Ipv6HeaderSize {
		return
	}
	var transportOffset int
	var payloadEnd int
	if !isIpv6ExtensionHeader(ipPacket[6]) {
		// the common case, answered without the walk
		payloadEnd = Ipv6HeaderSize + int(binary.BigEndian.Uint16(ipPacket[4:6]))
		if len(ipPacket) < payloadEnd {
			return
		}
		ipProtocol = ipProtocolNumber(ipPacket[6])
		transportOffset = Ipv6HeaderSize
	} else {
		walk, walkOk := walkIpv6ExtensionHeaders(ipPacket)
		if !walkOk || walk.fragmented {
			return
		}
		ipProtocol = walk.nextHeader
		transportOffset = walk.transportOffset
		payloadEnd = walk.payloadEnd
	}
	sourceIp = net.IP(ipPacket[8:24])
	destinationIp = net.IP(ipPacket[24:40])
	transport = ipPacket[transportOffset:payloadEnd]
	ok = true
	return
}

// parses a udp packet into `udp`. the slices alias the backing packet.
func parseUdpPacket(sourceIp net.IP, destinationIp net.IP, transport []byte, udp *parsedUdp) bool {
	if len(transport) < UdpHeaderSize {
		return false
	}
	udpByteCount := int(binary.BigEndian.Uint16(transport[4:6]))
	if udpByteCount < UdpHeaderSize || len(transport) < udpByteCount {
		return false
	}
	udp.sourceIp = sourceIp
	udp.destinationIp = destinationIp
	udp.sourcePort = binary.BigEndian.Uint16(transport[0:2])
	udp.destinationPort = binary.BigEndian.Uint16(transport[2:4])
	udp.payload = transport[UdpHeaderSize:udpByteCount]
	return true
}

// parses a tcp packet into `tcp`. the slices alias the backing packet.
func parseTcpPacket(sourceIp net.IP, destinationIp net.IP, transport []byte, tcp *parsedTcp) bool {
	if len(transport) < TcpHeaderSizeWithoutExtensions {
		return false
	}
	headerByteCount := int(transport[12]>>4) * 4
	if headerByteCount < TcpHeaderSizeWithoutExtensions || len(transport) < headerByteCount {
		return false
	}
	flags := transport[13]
	tcp.sourceIp = sourceIp
	tcp.destinationIp = destinationIp
	tcp.sourcePort = binary.BigEndian.Uint16(transport[0:2])
	tcp.destinationPort = binary.BigEndian.Uint16(transport[2:4])
	tcp.seq = binary.BigEndian.Uint32(transport[4:8])
	tcp.ackNumber = binary.BigEndian.Uint32(transport[8:12])
	tcp.fin = (flags & 0x01) != 0
	tcp.syn = (flags & 0x02) != 0
	tcp.rst = (flags & 0x04) != 0
	tcp.psh = (flags & 0x08) != 0
	tcp.ack = (flags & 0x10) != 0
	tcp.windowSize = binary.BigEndian.Uint16(transport[14:16])
	tcp.options = transport[TcpHeaderSizeWithoutExtensions:headerByteCount]
	parseTcpOptions(tcp)
	tcp.payload = transport[headerByteCount:]
	return true
}

// Extracts the options needed by the synthetic provider endpoint. Unknown
// options remain opaque, and malformed tails stop parsing without turning an
// otherwise valid TCP segment into a malformed IP packet.
func parseTcpOptions(tcp *parsedTcp) {
	tcp.enableMss = false
	tcp.mss = 0
	tcp.enableWindowScale = false
	tcp.windowScale = 0
	tcp.enableTimestamp = false
	tcp.timestampValue = 0
	tcp.timestampEcho = 0
	for optionIndex := 0; optionIndex < len(tcp.options); {
		switch tcp.options[optionIndex] {
		case 0:
			return
		case 1:
			optionIndex += 1
		default:
			if len(tcp.options) < optionIndex+2 {
				return
			}
			optionByteCount := int(tcp.options[optionIndex+1])
			if optionByteCount < 2 || len(tcp.options) < optionIndex+optionByteCount {
				return
			}
			switch tcp.options[optionIndex] {
			case 2:
				if optionByteCount == 4 {
					mss := binary.BigEndian.Uint16(tcp.options[optionIndex+2 : optionIndex+4])
					if mss != 0 {
						tcp.enableMss = true
						tcp.mss = uint32(mss)
					}
				}
			case 3:
				if optionByteCount == 3 {
					tcp.enableWindowScale = true
					tcp.windowScale = min(uint32(tcp.options[optionIndex+2]), 14)
				}
			case 8:
				if optionByteCount == 10 {
					tcp.enableTimestamp = true
					tcp.timestampValue = binary.BigEndian.Uint32(tcp.options[optionIndex+2 : optionIndex+6])
					tcp.timestampEcho = binary.BigEndian.Uint32(tcp.options[optionIndex+6 : optionIndex+10])
				}
			}
			optionIndex += optionByteCount
		}
	}
}

// tcp flag bits
const (
	tcpFlagFin = byte(0x01)
	tcpFlagSyn = byte(0x02)
	tcpFlagRst = byte(0x04)
	tcpFlagPsh = byte(0x08)
	tcpFlagAck = byte(0x10)
)

const tcpTimestampOptionByteCount = 12

var tcpTimestampEpoch = time.Now()

// ones' complement sum in the style of rfc 1071.
// an odd final byte is padded high.
func checksumAdd(sum uint32, b []byte) uint32 {
	i := 0
	for ; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i : i+2]))
	}
	if i < len(b) {
		sum += uint32(b[i]) << 8
	}
	return sum
}

func checksumFinish(sum uint32) uint16 {
	for 0xffff < sum {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

// Computes the transport checksum with the ipv4 or ipv6 pseudo header.
// Use the word-at-a-time sum for the segment, starting from the folded
// pseudo-header sum. Complement only after adding the segment.
func transportChecksum(ipProtocol ipProtocolNumber, packetSourceIp net.IP, packetDestinationIp net.IP, transport []byte) uint16 {
	sum := checksumAdd(0, packetSourceIp)
	sum = checksumAdd(sum, packetDestinationIp)
	sum += uint32(ipProtocol)
	sum += uint32(len(transport))
	return ^checksum.Checksum(transport, ^checksumFinish(sum))
}

// writes an ipv4 header with no options.
// `packet` must be sized to the full packet.
func writeIpv4Header(packet []byte, ipProtocol ipProtocolNumber, packetSourceIp net.IP, packetDestinationIp net.IP) {
	// version 4, header length 5 words
	packet[0] = 0x45
	// tos
	packet[1] = 0
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	// id, flags, fragment offset
	packet[4] = 0
	packet[5] = 0
	packet[6] = 0
	packet[7] = 0
	// ttl
	packet[8] = 64
	packet[9] = byte(ipProtocol)
	// checksum, set below
	packet[10] = 0
	packet[11] = 0
	copy(packet[12:16], packetSourceIp)
	copy(packet[16:20], packetDestinationIp)
	binary.BigEndian.PutUint16(packet[10:12], checksumFinish(checksumAdd(0, packet[0:Ipv4HeaderSizeWithoutExtensions])))
}

// writes an ipv6 header with no extensions.
// `packet` must be sized to the full packet.
func writeIpv6Header(packet []byte, ipProtocol ipProtocolNumber, packetSourceIp net.IP, packetDestinationIp net.IP) {
	// version 6, traffic class and flow label zero
	packet[0] = 0x60
	packet[1] = 0
	packet[2] = 0
	packet[3] = 0
	binary.BigEndian.PutUint16(packet[4:6], uint16(len(packet)-Ipv6HeaderSize))
	packet[6] = byte(ipProtocol)
	// hop limit
	packet[7] = 64
	copy(packet[8:24], packetSourceIp)
	copy(packet[24:40], packetDestinationIp)
}

// udpReceiveDispatcher replaces one receive channel and one receive goroutine
// per UDP flow with a small set of shared FIFO shards. A flow is permanently
// assigned to one shard, and its socket has exactly one read producer, so its
// callback order is unchanged. The aggregate user-space queue is now
// shardCount*SequenceBufferSize rather than flowCount*SequenceBufferSize.
//
// A callback can still block unrelated flows in the same shard. Four shards
// bound that failure domain without reintroducing per-flow stacks/queues; the
// socket kernel buffers provide the next bounded absorption layer.
const defaultUdpReceiveShardCount = 4

type udpReceiveDispatchItem struct {
	memory         natMemoryReservation
	sequence       *UdpSequence
	packet         []byte
	preparedPublic *providerDatagramPublicDispatch
}

type udpReceiveDispatchShard struct {
	ctx       context.Context
	startOnce sync.Once
	items     chan udpReceiveDispatchItem
	batchSize int
	// Prepared actors are asynchronous producers. Closing this small gate
	// before the final drain prevents a late publication after worker exit.
	preparedMutex  sync.Mutex
	preparedClosed bool
}

type udpReceiveDispatcher struct {
	ctx       context.Context
	shards    []udpReceiveDispatchShard
	nextShard int
	waitGroup sync.WaitGroup
}

func newUdpReceiveDispatcher(ctx context.Context, settings *UdpBufferSettings) *udpReceiveDispatcher {
	shardCount := settings.ReceiveShardCount
	if shardCount <= 0 {
		shardCount = defaultUdpReceiveShardCount
	}
	dispatcher := &udpReceiveDispatcher{
		ctx:    ctx,
		shards: make([]udpReceiveDispatchShard, shardCount),
	}
	for i := range dispatcher.shards {
		dispatcher.shards[i] = udpReceiveDispatchShard{
			ctx:       ctx,
			items:     make(chan udpReceiveDispatchItem, max(0, settings.SequenceBufferSize)),
			batchSize: max(1, settings.WriteBatchSize),
		}
	}
	return dispatcher
}

// assignShard is called under UdpBuffer.mutex when a flow is created.
func (dispatcher *udpReceiveDispatcher) assignShard() int {
	shard := dispatcher.nextShard
	dispatcher.nextShard = (dispatcher.nextShard + 1) % len(dispatcher.shards)
	return shard
}

func (dispatcher *udpReceiveDispatcher) enqueue(sequence *UdpSequence, packet []byte) bool {
	if dispatcher == nil || sequence == nil || len(dispatcher.shards) == 0 {
		return false
	}
	if !sequence.startRetirementOperation() {
		return false
	}
	memory, admitted := reserveNatMemory(sequence.udpBufferSettings.MemoryBudget, natPacketMemoryByteCount(packet))
	if !admitted {
		sequence.finishRetirementOperation()
		return false
	}
	shard := &dispatcher.shards[sequence.receiveShard]
	dispatcher.startShard(shard)
	select {
	case <-dispatcher.ctx.Done():
		memory.release()
		sequence.finishRetirementOperation()
		return false
	case <-sequence.ctx.Done():
		memory.release()
		sequence.finishRetirementOperation()
		return false
	case shard.items <- udpReceiveDispatchItem{sequence: sequence, packet: packet, memory: memory}:
		return true
	}
}

func (dispatcher *udpReceiveDispatcher) startShard(shard *udpReceiveDispatchShard) {
	shard.startOnce.Do(func() {
		dispatcher.waitGroup.Add(1)
		go HandleError(func() {
			defer dispatcher.waitGroup.Done()
			shard.run()
		})
	})
}

func (shard *udpReceiveDispatchShard) closePreparedAdmission() {
	shard.preparedMutex.Lock()
	shard.preparedClosed = true
	shard.preparedMutex.Unlock()
}

// Completion means every receive shard returned its queued packet owners.
// The parent first joins every producer, so no shard can start during Wait.
func (dispatcher *udpReceiveDispatcher) waitForLifecycle() {
	if dispatcher == nil {
		return
	}
	for index := range dispatcher.shards {
		dispatcher.shards[index].closePreparedAdmission()
	}
	dispatcher.waitGroup.Wait()
	// Cancellation and a buffered send can become ready together. The worker's
	// first drain may therefore finish just before that already-admitted send
	// publishes. Every producer is joined before this method, so one terminal
	// drain closes that select race without polling.
	for i := range dispatcher.shards {
		returnQueuedUdpDispatchItems(dispatcher.shards[i].items)
	}
}

// Releases packet ownership left in a retired receive-dispatch queue.
func returnQueuedUdpDispatchItems(items chan udpReceiveDispatchItem) {
	for {
		select {
		case item := <-items:
			if item.preparedPublic != nil {
				item.preparedPublic.release()
				continue
			}
			MessagePoolReturn(item.packet)
			item.memory.release()
			item.sequence.finishRetirementOperation()
		default:
			return
		}
	}
}

func (shard *udpReceiveDispatchShard) run() {
	batch := make([][]byte, 0, shard.batchSize)
	memories := make([]natMemoryReservation, 0, shard.batchSize)
	var pending udpReceiveDispatchItem
	hasPending := false

	releaseQueued := func() {
		shard.closePreparedAdmission()
		if hasPending {
			if pending.preparedPublic != nil {
				pending.preparedPublic.release()
			} else {
				MessagePoolReturn(pending.packet)
				pending.memory.release()
				pending.sequence.finishRetirementOperation()
			}
			pending = udpReceiveDispatchItem{}
			hasPending = false
		}
		returnQueuedUdpDispatchItems(shard.items)
	}

	for {
		var item udpReceiveDispatchItem
		if hasPending {
			item = pending
			pending = udpReceiveDispatchItem{}
			hasPending = false
		} else {
			select {
			case <-shard.ctx.Done():
				releaseQueued()
				return
			case item = <-shard.items:
			}
		}

		if item.preparedPublic != nil {
			item.preparedPublic.deliver()
			continue
		}
		sequence := item.sequence
		batch = append(batch[:0], item.packet)
		memories = append(memories[:0], item.memory)

		// Coalesce only adjacent packets from the same flow. Holding one
		// different-flow item as pending preserves the shard's total FIFO
		// order while retaining the existing two-frame wire batching win.
	fill:
		for len(batch) < cap(batch) {
			select {
			case next := <-shard.items:
				if next.sequence != sequence || next.preparedPublic != nil {
					pending = next
					hasPending = true
					break fill
				}
				batch = append(batch, next.packet)
				memories = append(memories, next.memory)
			default:
				break fill
			}
		}
		func() {
			defer func() {
				for i := range batch {
					batch[i] = nil
					memories[i].release()
					sequence.finishRetirementOperation()
				}
			}()
			sequence.receiveBatch(batch)
		}()
	}
}

type Udp4Buffer struct {
	UdpBuffer[BufferId4]
}

func NewUdp4Buffer(ctx context.Context, receiveCallback ReceivePacketFunction,
	udpBufferSettings *UdpBufferSettings) *Udp4Buffer {
	return newUdp4BufferWithTransferKey(
		ctx,
		receiveTransferPacketAdapter(receiveCallback),
		udpBufferSettings,
	)
}

// Builds the provider form without dropping the transfer lane.
func newUdp4BufferWithTransferKey(
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	udpBufferSettings *UdpBufferSettings,
) *Udp4Buffer {
	return &Udp4Buffer{
		UdpBuffer: *newUdpBuffer[BufferId4](ctx, receiveCallback, udpBufferSettings),
	}
}

func (self *Udp4Buffer) send(source TransferPath, provideMode protocol.ProvideMode,
	udp *parsedUdp, timeout time.Duration, ipPacket []byte) (bool, error) {
	return self.sendTransferKey(
		source,
		TransferKey{},
		provideMode,
		udp,
		timeout,
		ipPacket,
	)
}

// Retains the reply lane separately from the UDP flow identity.
// applyPathMtuFor keys the reverse of `embedded` (a packet this NAT built
// toward the source) the way sendTransferKey keys the flow.
func (self *Udp4Buffer) applyPathMtuFor(source TransferPath, embedded *IpPath, mtu int) bool {
	return self.applyPathMtu(NewBufferId4(
		source.LocalMask(),
		embedded.DestinationIp.To4(), embedded.DestinationPort,
		embedded.SourceIp.To4(), embedded.SourcePort,
	), mtu)
}

func (self *Udp4Buffer) sendTransferKey(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	udp *parsedUdp,
	timeout time.Duration,
	ipPacket []byte,
) (bool, error) {
	source = source.LocalMask()
	bufferId := NewBufferId4(
		source,
		udp.sourceIp, int(udp.sourcePort),
		udp.destinationIp, int(udp.destinationPort),
	)

	return self.udpSend(
		bufferId,
		source,
		transferKey,
		provideMode,
		4,
		udp,
		timeout,
		ipPacket,
	)
}

type Udp6Buffer struct {
	UdpBuffer[BufferId6]
}

func NewUdp6Buffer(ctx context.Context, receiveCallback ReceivePacketFunction,
	udpBufferSettings *UdpBufferSettings) *Udp6Buffer {
	return newUdp6BufferWithTransferKey(
		ctx,
		receiveTransferPacketAdapter(receiveCallback),
		udpBufferSettings,
	)
}

// Builds the IPv6 provider form without dropping the transfer lane.
func newUdp6BufferWithTransferKey(
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	udpBufferSettings *UdpBufferSettings,
) *Udp6Buffer {
	return &Udp6Buffer{
		UdpBuffer: *newUdpBuffer[BufferId6](ctx, receiveCallback, udpBufferSettings),
	}
}

func (self *Udp6Buffer) send(source TransferPath, provideMode protocol.ProvideMode,
	udp *parsedUdp, timeout time.Duration, ipPacket []byte) (bool, error) {
	return self.sendTransferKey(
		source,
		TransferKey{},
		provideMode,
		udp,
		timeout,
		ipPacket,
	)
}

// Retains the reply lane separately from the IPv6 flow identity.
// applyPathMtuFor keys the reverse of `embedded` (a packet this NAT built
// toward the source) the way sendTransferKey keys the flow.
func (self *Udp6Buffer) applyPathMtuFor(source TransferPath, embedded *IpPath, mtu int) bool {
	return self.applyPathMtu(NewBufferId6(
		source.LocalMask(),
		embedded.DestinationIp.To16(), embedded.DestinationPort,
		embedded.SourceIp.To16(), embedded.SourcePort,
	), mtu)
}

func (self *Udp6Buffer) sendTransferKey(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	udp *parsedUdp,
	timeout time.Duration,
	ipPacket []byte,
) (bool, error) {
	source = source.LocalMask()
	bufferId := NewBufferId6(
		source,
		udp.sourceIp, int(udp.sourcePort),
		udp.destinationIp, int(udp.destinationPort),
	)

	return self.udpSend(
		bufferId,
		source,
		transferKey,
		provideMode,
		6,
		udp,
		timeout,
		ipPacket,
	)
}

type UdpBuffer[BufferId comparable] struct {
	ctx                            context.Context
	log                            Logger
	receiveCallback                receiveTransferPacketFunction
	receiveTransferPacketsCallback receiveTransferPacketsBatchFunction
	prepareReturnReadCallback      udpReturnReadPrepare
	providerReturnCapacity         *receiveCapacitySignal
	udpBufferSettings              *UdpBufferSettings
	receiveDispatcher              *udpReceiveDispatcher
	socketReadPoller               *udpSocketReadPoller
	sharedLifecycleOnce            sync.Once
	sharedLifecycleWake            chan struct{}
	sharedLifecycleWaitGroup       sync.WaitGroup
	// each flow's own work: its socket's opener, or its reader and send loop
	sequenceWaitGroup sync.WaitGroup
	// each flow on its own reader until the last of its operations has
	// finished, its queued packets among them. Joined after the
	// receiveDispatcher, whose final drain finishes those left in its queues.
	sequenceRetirementWaitGroup sync.WaitGroup
	// the owning NAT's kernel receive-drop counter, handed to each sequence
	// for its socket close; nil leaves the drops uncounted
	kernelReceiveDropCount *atomic.Uint64
	egressRealism          *egressRealismCounters
	// the owning nat's udp flow counters; nil counts nothing
	flowCounters *natProtocolFlowCounters
	// the NAT's egress hook, which each new flow asks before its socket
	// opens; nil for a buffer built outside a NAT
	egress *localUserNatEgress

	mutex sync.Mutex

	sequences        map[BufferId]*UdpSequence
	sourceSequences  map[TransferPath]map[BufferId]*UdpSequence
	retiredSourceIds map[Id]bool
}

func newUdpBuffer[BufferId comparable](
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	udpBufferSettings *UdpBufferSettings,
) *UdpBuffer[BufferId] {
	return &UdpBuffer[BufferId]{
		ctx:                 ctx,
		log:                 loggerOrDefault(udpBufferSettings.Log),
		receiveCallback:     receiveCallback,
		udpBufferSettings:   udpBufferSettings,
		sharedLifecycleWake: make(chan struct{}, 1),
		sequences:           map[BufferId]*UdpSequence{},
		sourceSequences:     map[TransferPath]map[BufferId]*UdpSequence{},
		retiredSourceIds:    map[Id]bool{},
	}
}

// applyPathMtu shrinks a live flow's path mtu (see applyPathMtu). false
// when no sequence holds the key.
func (self *UdpBuffer[BufferId]) applyPathMtu(bufferId BufferId, mtu int) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	sequence, ok := self.sequences[bufferId]
	if !ok {
		return false
	}
	sequence.applyPathMtu(mtu)
	return true
}

// Hands the datagram to its flow, opening one when none is live. A flow found
// in the index that closed before the handoff is replaced once. A flow this
// send opened is never replaced: it closes that early when its socket did not
// open (or the nat or the source is retiring), and a replacement would dial
// the same destination again for the same datagram.
func (self *UdpBuffer[BufferId]) udpSend(
	bufferId BufferId,
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipVersion int,
	udp *parsedUdp,
	timeout time.Duration,
	ipPacket []byte,
) (bool, error) {
	source = source.LocalMask()
	var createdSequence *UdpSequence
	var admissionErr error
	initSequence := func(skip *UdpSequence) *UdpSequence {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.retiredSourceIds[source.SourceId] {
			return nil
		}
		// An ended buffer opens no flow: its shared flows' lifecycle worker
		// removes every flow under this lock once the context ends and then
		// stops, so no one would remove one opened after, nor give back its
		// claim. The send shard may still hand over a packet after the end, and a
		// datagram waiting for this lock may outlive its buffer.
		if self.ctx.Err() != nil {
			admissionErr = errors.New("Done.")
			return nil
		}

		sequence, ok := self.sequences[bufferId]
		if ok {
			if skip == nil || skip != sequence {
				return sequence
			} else {
				self.removeSequenceWithLock(bufferId, sequence)
			}
		}

		// a foreign flow goes before a local one when the hook takes shares
		var udpShedFirst func(*UdpSequence) bool
		if shedFirst := self.egress.shedFirst(); shedFirst != nil {
			udpShedFirst = func(sequence *UdpSequence) bool { return shedFirst(sequence.provideMode) }
		}
		if 0 < self.udpBufferSettings.UserLimit {
			// limit the total connections per source to avoid blowing up the ulimit
			if sourceSequences := self.sourceSequences[source]; self.udpBufferSettings.UserLimit <= len(sourceSequences) {
				applyLruMapLimitPreferring(sourceSequences, self.udpBufferSettings.UserLimit-1, udpShedFirst, func(bufferId BufferId, sequence *UdpSequence) bool {
					self.flowCounters.flowLimitEvicted()
					if self.log.V(1).Enabled() {
						self.log.Infof(
							"[lnr]udp limit source %s->%s\n",
							source,
							net.JoinHostPort(
								sequence.destinationIp.String(),
								strconv.Itoa(int(sequence.destinationPort)),
							),
						)
					}
					self.removeSequenceWithLock(bufferId, sequence)
					return true
				})
			}
		}
		if 0 < self.udpBufferSettings.GlobalLimit {
			// limit the total connections across all sources, an aggregate
			// flow state and fd ceiling
			if self.udpBufferSettings.GlobalLimit <= len(self.sequences) {
				applyLruMapLimitPreferring(self.sequences, self.udpBufferSettings.GlobalLimit-1, udpShedFirst, func(bufferId BufferId, sequence *UdpSequence) bool {
					self.flowCounters.flowLimitEvicted()
					if self.log.V(1).Enabled() {
						self.log.Infof(
							"[lnr]udp limit global %s->%s\n",
							sequence.source,
							net.JoinHostPort(
								sequence.destinationIp.String(),
								strconv.Itoa(int(sequence.destinationPort)),
							),
						)
					}
					self.removeSequenceWithLock(bufferId, sequence)
					return true
				})
			}
		}

		// TODO
		// limit the number of new connections per second per source
		// self.sourceLimiter[source].Limit()

		sequence = newUdpSequenceWithTransferKey(
			self.ctx,
			self.receiveCallback,
			source,
			transferKey,
			provideMode,
			ipVersion,
			udp.sourceIp,
			udp.sourcePort,
			udp.destinationIp,
			udp.destinationPort,
			self.udpBufferSettings,
		)
		if sequence == nil {
			// the ledger refused the flow's claim
			self.flowCounters.flowLedgerRefused(
				self.udpBufferSettings.flowLedger(), natUdpFlowMemoryByteCount(self.udpBufferSettings),
				self.udpBufferSettings.flowRoom().ledgerByteCount(),
			)
			return nil
		}
		createdSequence = sequence
		// A shared flow's socket opens on its opener, off the shard and this
		// lock; the datagrams that arrive meanwhile wait in the flow.
		sequence.egressTarget = newProviderEgressTarget(
			self.udpBufferSettings.EgressTtlMode, udp.ttl, ipProtocolNumberUdp, self.egressRealism,
		)
		sequence.receiveTransferPacketsCallback = self.receiveTransferPacketsCallback
		sequence.prepareReturnReadCallback = self.prepareReturnReadCallback
		sequence.providerReturnCapacity = self.providerReturnCapacity
		// The first admitted flow owns setup under the buffer lock. An unused
		// address family needs no receive queues.
		if self.receiveDispatcher == nil {
			self.receiveDispatcher = newUdpReceiveDispatcher(self.ctx, self.udpBufferSettings)
		}
		sequence.receiveDispatcher = self.receiveDispatcher
		sequence.receiveShard = self.receiveDispatcher.assignShard()
		if self.socketReadPoller == nil {
			// The buffer mutex serializes this lazy construction. A TCP-only
			// provider and an unused address family retain no poll descriptors,
			// worker stacks, or scheduler wakeups.
			self.socketReadPoller = newUdpSocketReadPoller(self.ctx, self.udpBufferSettings)
		}
		sequence.socketReadPoller = self.socketReadPoller
		sequence.kernelReceiveDropCount = self.kernelReceiveDropCount
		sequence.flowCounters = self.flowCounters
		sequence.egressFlow.nat = self.egress
		sequence.egressFlow.source = newEgressSource(udp.egressPeer)
		// A hooked NAT's flows take the per-flow loop, where the hook runs on the
		// flow's own goroutine (plan-BRIDGE-small-readings #8). A shared flow opened
		// before a hook was installed holds no decision, so the install closes it.
		sequence.sharedSocketLifecycle =
			self.socketReadPoller != nil && self.udpBufferSettings.SharedSocketLifecycle &&
				!self.egress.hooked()
		sequence.sharedLifecycleWake = self.sharedLifecycleWake
		sequence.memoryIndexed.Store(true)
		if sequence.sharedSocketLifecycle {
			// its opener's stack, while its socket opens
			openerBytes := natUdpFlowOpenerMemoryByteCount(self.udpBufferSettings)
			if !sequence.memory.growLeaving(openerBytes, self.udpBufferSettings.flowRoom()) {
				self.flowCounters.flowLedgerRefused(
					self.udpBufferSettings.flowLedger(), openerBytes, self.udpBufferSettings.flowRoom().ledgerByteCount(),
				)
				// never indexed and no opener started: it ends here,
				// giving back its claim, and its datagram is refused
				sequence.sharedSocketErr = ErrNatMemoryBudget
				sequence.detachMemoryIndex()
				sequence.Close()
				return nil
			}
			sequence.sharedSocketOpening = true
			// the cached path the opener, this shard and the readers share
			sequence.IpPath()
			// the opener's, which it ends; a new flow admits it
			sequence.startRetirementOperation()
		} else {
			// the portable reader and send loop cost more than the shared
			// readers the claim may have covered
			fallbackBytes := natUdpFallbackFlowMemoryByteCount(self.udpBufferSettings)
			if !sequence.memory.growLeaving(fallbackBytes-sequence.memory.bytes, self.udpBufferSettings.flowRoom()) {
				self.flowCounters.flowLedgerRefused(
					self.udpBufferSettings.flowLedger(), fallbackBytes, self.udpBufferSettings.flowRoom().ledgerByteCount(),
				)
				// never indexed and no worker started: it ends here, as a
				// flow whose socket did not open, giving back its claim,
				// and its datagram is refused
				sequence.sharedSocketErr = ErrNatMemoryBudget
				sequence.sharedSocketLifecycle = true
				sequence.detachMemoryIndex()
				sequence.Close()
				return nil
			}
		}
		self.sequences[bufferId] = sequence
		self.flowCounters.indexed()
		sourceSequences := self.sourceSequences[source]
		if sourceSequences == nil {
			sourceSequences = map[BufferId]*UdpSequence{}
			self.sourceSequences[source] = sourceSequences
		}
		sourceSequences[bufferId] = sequence
		if sequence.sharedSocketLifecycle {
			self.sharedLifecycleOnce.Do(func() {
				self.sharedLifecycleWaitGroup.Add(1)
				go HandleError(func() {
					defer self.sharedLifecycleWaitGroup.Done()
					self.runSharedSocketLifecycle()
				})
			})
			self.wakeSharedSocketLifecycle()
			// the socket opens off the shard and this lock
			self.sequenceWaitGroup.Add(1)
			go HandleError(func() {
				defer self.sequenceWaitGroup.Done()
				sequence.openSharedSocket()
			})
		} else {
			sequence.ensureSendItems()
			self.sequenceWaitGroup.Add(1)
			self.sequenceRetirementWaitGroup.Add(1)
			go HandleError(func() {
				defer self.sequenceRetirementWaitGroup.Done()
				defer func() {
					sequence.Close()
					<-sequence.retirementOperations.Done()
					close(sequence.retirementDone)
				}()
				// the flow publishes no packet from here
				defer self.sequenceWaitGroup.Done()
				defer func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()
					sequence.Close()
					// clean up
					if sequence == self.sequences[bufferId] {
						delete(self.sequences, bufferId)
						self.flowCounters.unindexed()
						sourceSequences := self.sourceSequences[sequence.source]
						delete(sourceSequences, bufferId)
						if 0 == len(sourceSequences) {
							delete(self.sourceSequences, sequence.source)
						}
					}
					sequence.detachMemoryIndex()
				}()
				sequence.Run()
			})
		}
		return sequence
	}

	memory, admitted := reserveNatMemory(self.udpBufferSettings.MemoryBudget, natPacketMemoryByteCount(ipPacket))
	if !admitted {
		self.flowCounters.packetLedgerRefused(self.udpBufferSettings.MemoryBudget, natPacketMemoryByteCount(ipPacket))
		return false, nil
	}
	accepted := false
	sendItem := &UdpSendItem{
		memory:      memory,
		source:      source,
		transferKey: transferKey,
		provideMode: provideMode,
		udp:         *udp,
		ipPacket:    ipPacket,
	}
	// a flow reads its peer once, when it opens; a queued datagram keeps none
	sendItem.udp.egressPeer = nil
	defer func() {
		if !accepted {
			sendItem.flowUploads.release(memory.bytes)
			memory.release()
		}
	}()
	// held until the flow's socket takes it: a flow's first datagram may take
	// the ledger's last room, a later one leaves it a return chunk
	// (natFlowUploads)
	holdUpload := func(sequence *UdpSequence) bool {
		sendItem.flowUploads.release(memory.bytes)
		sendItem.flowUploads = nil
		if !sequence.uploads.hold(memory, self.udpBufferSettings.Mtu) {
			self.flowCounters.packetLedgerRefused(memory.budget, memory.bytes)
			return false
		}
		if memory.budget != nil {
			sendItem.flowUploads = &sequence.uploads
		}
		return true
	}
	sequence := initSequence(nil)
	if sequence == nil {
		return false, admissionErr
	}
	if !holdUpload(sequence) {
		return false, nil
	}
	if before := self.udpBufferSettings.beforeSequenceSendForTest; before != nil {
		before(sequence)
	}
	if success, full, err := sequence.sendReportingFull(sendItem, timeout); err == nil {
		if full {
			// dropped: the caller returns the datagram
			self.flowCounters.flowQueueFullDropped()
		}
		accepted = success
		return success, nil
	} else if sequence == createdSequence {
		// the flow this datagram opened has closed; drop the datagram
		return false, err
	} else {
		// sequence closed
		if sequence.egressFlow.closed.Load() {
			// the egress hook refused or closed this flow: its datagram goes with
			// it, rather than into a new flow that would ask the hook again
			return false, nil
		}
		sequence = initSequence(sequence)
		if sequence == nil {
			return false, admissionErr
		}
		if !holdUpload(sequence) {
			return false, nil
		}
		var err error
		var full bool
		accepted, full, err = sequence.sendReportingFull(sendItem, timeout)
		if full {
			self.flowCounters.flowQueueFullDropped()
		}
		return accepted, err
	}
}

// Completion means every sequence, readiness reader, lifecycle worker, and
// receive-dispatch shard has released its queued packet owners. The local NAT
// joins its send dispatcher before calling this method, so sequence admission
// is already terminal.
//
// A flow finishes only with the last of its queued packets, and a packet its
// reader queued as the dispatch shard's worker ended waits for the
// dispatcher's final drain. So the readers are joined first, then the
// dispatcher, and the flows last: joined before that drain, such a flow and
// the drain waited for each other, and the local NAT never finished closing.
func (self *UdpBuffer[BufferId]) waitForLifecycle() {
	self.sequenceWaitGroup.Wait()
	self.sharedLifecycleWaitGroup.Wait()
	if self.socketReadPoller != nil {
		self.socketReadPoller.waitForLifecycle()
	}
	self.receiveDispatcher.waitForLifecycle()
	self.sequenceRetirementWaitGroup.Wait()
}

// removeSequenceWithLock removes a UDP sequence from both indexes before
// canceling it. The sequence goroutine's deferred cleanup is identity-checked,
// so eager removal is safe and makes the configured cap exact under bursts.
// The caller holds mutex.
func (self *UdpBuffer[BufferId]) removeSequenceWithLock(bufferId BufferId, sequence *UdpSequence) {
	if self.sequences[bufferId] != sequence {
		return
	}
	delete(self.sequences, bufferId)
	self.flowCounters.unindexed()
	sourceSequences := self.sourceSequences[sequence.source]
	delete(sourceSequences, bufferId)
	if len(sourceSequences) == 0 {
		delete(self.sourceSequences, sequence.source)
	}
	sequence.detachMemoryIndex()
	sequence.Close()
}

// Applies one exact provider-source tombstone and cancels every matching UDP
// socket generation before allowing the retirement worker to join it.
func (self *UdpBuffer[BufferId]) setSourceRetired(
	sourceId Id,
	retired bool,
) (doneChannels []<-chan struct{}) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if !retired {
		delete(self.retiredSourceIds, sourceId)
		return nil
	}
	self.retiredSourceIds[sourceId] = true
	for source, sourceSequences := range self.sourceSequences {
		if source.SourceId != sourceId {
			continue
		}
		for bufferId, sequence := range sourceSequences {
			doneChannels = append(doneChannels, sequence.sourceRetirementDone())
			self.removeSequenceWithLock(bufferId, sequence)
		}
	}
	return doneChannels
}

func (self *UdpBuffer[BufferId]) wakeSharedSocketLifecycle() {
	select {
	case self.sharedLifecycleWake <- struct{}{}:
	default:
	}
}

func udpSequenceDone(sequence *UdpSequence) bool {
	if sequence == nil {
		return true
	}
	select {
	case <-sequence.ctx.Done():
		return true
	default:
		return false
	}
}

// runSharedSocketLifecycle replaces one idle timer and one parked send loop per
// readiness-managed UDP flow. Activity can only move a deadline later, so the
// worker needs a wakeup for construction/close but not for every packet; an
// early timer simply rescans and rearms to the new minimum.
func (self *UdpBuffer[BufferId]) runSharedSocketLifecycle() {
	var idleTimer *time.Timer
	var idleTimerChannel <-chan time.Time
	stopTimer := func() {
		if idleTimer == nil || !idleTimer.Stop() {
			return
		}
	}
	defer stopTimer()

	for {
		select {
		case <-self.ctx.Done():
			self.mutex.Lock()
			for bufferId, sequence := range self.sequences {
				self.removeSequenceWithLock(bufferId, sequence)
			}
			self.mutex.Unlock()
			return
		case <-self.sharedLifecycleWake:
		case <-idleTimerChannel:
		}

		now := time.Now()
		var nextDeadline time.Time
		self.mutex.Lock()
		for bufferId, sequence := range self.sequences {
			if !sequence.sharedSocketLifecycle {
				continue
			}
			// each flow's own idle: an egress decision's, else this buffer's
			deadline := sequence.LastActivityTime().Add(sequence.egressFlow.idleTimeout(self.udpBufferSettings.IdleTimeout))
			if udpSequenceDone(sequence) || !now.Before(deadline) {
				self.removeSequenceWithLock(bufferId, sequence)
				continue
			}
			if nextDeadline.IsZero() || deadline.Before(nextDeadline) {
				nextDeadline = deadline
			}
		}
		self.mutex.Unlock()

		// a non-positive idle reaps a flow at its first scan, so only flows
		// with a positive one remain to set the next deadline
		if nextDeadline.IsZero() {
			stopTimer()
			idleTimerChannel = nil
			continue
		}
		delay := max(time.Until(nextDeadline), time.Millisecond)
		if idleTimer == nil {
			idleTimer = time.NewTimer(delay)
		} else {
			stopTimer()
			idleTimer.Reset(delay)
		}
		idleTimerChannel = idleTimer.C
	}
}

type UdpSequence struct {
	memory natMemoryReservation
	// the datagrams its socket has yet to take
	uploads                        natFlowUploads
	memoryClosed                   atomic.Bool
	memoryIndexed                  atomic.Bool
	memoryReleaseOnce              sync.Once
	ctx                            context.Context
	cancel                         context.CancelFunc
	log                            Logger
	receiveCallback                receiveTransferPacketFunction
	receiveTransferPacketsCallback receiveTransferPacketsBatchFunction
	prepareReturnReadCallback      udpReturnReadPrepare
	providerReturnCapacity         *receiveCapacitySignal
	returnReadPending              atomic.Bool                            // a read, or a datagram without a place in the send queue yet
	returnReadPlacedCount          atomic.Int32                           // the datagrams that have one and are not written
	returnReadLast                 atomic.Pointer[providerDatagramReturn] // the last one that came to its sender, until it is done
	returnReadCapacity             receiveCapacitySignal
	receiveDispatcher              *udpReceiveDispatcher
	receiveShard                   int
	socketReadPoller               *udpSocketReadPoller
	socketReadPollShard            int
	socketReadPollFd               int
	sharedSocketLifecycle          bool
	sharedLifecycleWake            chan struct{}
	udpBufferSettings              *UdpBufferSettings
	egressTarget                   providerEgressTarget
	egressFlow                     egressFlowState
	sharedSocket                   net.Conn
	sharedSocketErr                error
	closeOnce                      sync.Once
	retirementOperations           *lifecycleAdmission
	retirementDone                 chan struct{}
	kernelReceiveDropCount         *atomic.Uint64
	// the nat's udp flow counters, for the datagrams the flow drops for want
	// of room: in its queue while its shared socket opens, or in the kernel;
	// nil counts nothing
	flowCounters *natProtocolFlowCounters

	// This flow's place in line for prepared return credit while its read
	// waits. Only the flow's one reader takes or parks it, inside a
	// retirement operation; retirement gives it up after the last one.
	returnReadCredit atomic.Pointer[transferMemoryReserveWaiter]

	sendMutex sync.Mutex
	sendItems chan *UdpSendItem
	// Lazily allocated only when the bounded send queue actually blocks.
	// sendMutex serializes Reset/Stop.
	sendTimer *time.Timer
	// A shared flow's socket, as its writes reach it: taken from the socket by
	// the first write. Under sendMutex.
	sharedRawConn syscall.RawConn
	// A shared flow whose socket its opener (openSharedSocket) has yet to
	// hand over, and the datagrams that arrived meanwhile, oldest first and
	// at most its queue's bound (sharedPendingBound). Written under
	// sendMutex and sharedSocketCloseMutex both.
	sharedSocketOpening bool
	sharedPendingHead   *UdpSendItem
	sharedPendingTail   *UdpSendItem
	sharedPendingCount  int
	// A shared flow whose socket the readiness readers could not take, which
	// runs the portable reader and send loop on it. Under sendMutex.
	sharedSocketPortable bool
	// Orders Close with the opener's handover: a socket still opening when
	// the flow closes is its opener's to close. The opener publishes
	// sharedSocket under sendMutex and this lock both, so either guards a
	// read.
	sharedSocketCloseMutex sync.Mutex
	sharedSocketClosed     bool

	idleCondition *IdleCondition
	transferState transferState

	StreamState
}

func NewUdpSequence(ctx context.Context, receiveCallback ReceivePacketFunction,
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipVersion int,
	sourceIp net.IP, sourcePort uint16,
	destinationIp net.IP, destinationPort uint16,
	udpBufferSettings *UdpBufferSettings) *UdpSequence {
	return newUdpSequenceWithTransferKey(
		ctx,
		receiveTransferPacketAdapter(receiveCallback),
		source,
		TransferKey{},
		provideMode,
		ipVersion,
		sourceIp,
		sourcePort,
		destinationIp,
		destinationPort,
		udpBufferSettings,
	)
}

// Builds one flow while separating its reply lane from its socket identity.
func newUdpSequenceWithTransferKey(
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipVersion int,
	sourceIp net.IP,
	sourcePort uint16,
	destinationIp net.IP,
	destinationPort uint16,
	udpBufferSettings *UdpBufferSettings,
) *UdpSequence {
	// the flow's lifetime claim, leaving the flows' progress room free
	// (reserveNatFlowMemory)
	memory, admitted := reserveNatFlowMemory(udpBufferSettings.flowLedger(), natUdpFlowMemoryByteCount(udpBufferSettings), udpBufferSettings.flowRoom())
	if !admitted {
		return nil
	}
	sourceIp = slices.Clone(sourceIp)
	destinationIp = slices.Clone(destinationIp)
	source = source.LocalMask()
	cancelCtx, cancel := context.WithCancel(ctx)
	var sendItems chan *UdpSendItem
	if !udpBufferSettings.SharedSocketLifecycle {
		sendItems = make(chan *UdpSendItem, udpBufferSettings.SequenceBufferSize)
	}
	sequence := &UdpSequence{
		memory:               memory,
		ctx:                  cancelCtx,
		cancel:               cancel,
		retirementOperations: newLifecycleAdmission(),
		retirementDone:       make(chan struct{}),
		log:                  loggerOrDefault(udpBufferSettings.Log),
		receiveCallback:      receiveCallback,
		sendItems:            sendItems,
		udpBufferSettings:    udpBufferSettings,
		idleCondition:        NewIdleCondition(),
		socketReadPollFd:     -1,
		transferState:        newTransferState(source, transferKey),
		StreamState: StreamState{
			source:          source,
			provideMode:     provideMode,
			ipVersion:       ipVersion,
			sourceIp:        sourceIp,
			sourcePort:      sourcePort,
			destinationIp:   destinationIp,
			destinationPort: destinationPort,
		},
	}
	sequence.UpdateLastActivityTime()
	return sequence
}

func (self *UdpSequence) ensureSendItems() {
	if self.sendItems == nil {
		self.sendItems = make(chan *UdpSendItem, self.udpBufferSettings.SequenceBufferSize)
	}
}

// Direct low-level fixtures may omit retirement tracking. Constructor-owned
// sequences always have it; the nil form preserves their historical behavior.
func (self *UdpSequence) startRetirementOperation() bool {
	return self != nil &&
		(self.retirementOperations == nil || self.retirementOperations.start())
}

func (self *UdpSequence) finishRetirementOperation() {
	if self != nil && self.retirementOperations != nil {
		self.retirementOperations.finish()
		self.releaseReturnReadCreditIfRetired()
		self.releaseMemoryIfRetired()
	}
}

func (self *UdpSequence) releaseMemoryIfRetired() {
	if !self.memoryClosed.Load() || self.memoryIndexed.Load() || self.retirementOperations == nil {
		return
	}
	select {
	case <-self.retirementOperations.Done():
		self.memoryReleaseOnce.Do(func() { self.memory.release() })
	default:
	}
}

// A retired socket can still be held by either flow index until its lifecycle
// worker runs. Keep its envelope charged until that final owner is detached.
func (self *UdpSequence) detachMemoryIndex() {
	self.memoryIndexed.Store(false)
	self.releaseMemoryIfRetired()
}

func (self *UdpSequence) send(sendItem *UdpSendItem, timeout time.Duration) (bool, error) {
	accepted, _, err := self.sendReportingFull(sendItem, timeout)
	return accepted, err
}

// As send, and whether a refusal was the queue still full at the timeout (at
// once for zero), which leaves sendItem with its caller. A shared flow's queue
// is its socket's kernel send buffer, or while the socket opens its held
// datagrams (sendSharedSocket), and it never waits.
func (self *UdpSequence) sendReportingFull(sendItem *UdpSendItem, timeout time.Duration) (accepted bool, full bool, err error) {
	if !self.startRetirementOperation() {
		return false, false, errors.New("Done.")
	}
	defer self.finishRetirementOperation()
	if self.sharedSocketLifecycle {
		var portable bool
		accepted, full, portable, err = self.sendSharedSocket(sendItem)
		if !portable {
			return accepted, full, err
		}
		// a socket the readiness readers could not take: the portable send
		// loop's queue, below
	}
	self.sendMutex.Lock()
	defer self.sendMutex.Unlock()

	select {
	case <-self.ctx.Done():
		return false, false, errors.New("Done.")
	default:
	}
	self.transferState.update(sendItem.source, sendItem.transferKey)

	if !self.idleCondition.UpdateOpen() {
		return false, false, nil
	}
	defer self.idleCondition.UpdateClose()

	select {
	case <-self.ctx.Done():
		return false, false, errors.New("Done.")
	default:
	}

	// fast path without arming a timer
	select {
	case self.sendItems <- sendItem:
		return true, false, nil
	default:
	}

	if timeout < 0 {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		case self.sendItems <- sendItem:
			return true, false, nil
		}
	} else if timeout == 0 {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		case self.sendItems <- sendItem:
			return true, false, nil
		default:
			return false, true, nil
		}
	} else {
		timeoutChan := resetOrCreateTimer(&self.sendTimer, timeout)
		select {
		case <-self.ctx.Done():
			self.sendTimer.Stop()
			return false, false, errors.New("Done.")
		case self.sendItems <- sendItem:
			self.sendTimer.Stop()
			return true, false, nil
		case <-timeoutChan:
			return false, true, nil
		}
	}
}

// A shared flow's datagram, never waiting on its socket. While the socket
// opens (openSharedSocket) the datagram is held behind those held before it,
// up to the flow's queue's bound; once it is open the datagram is written at
// once. full is a datagram dropped for want of room, past that bound or in a
// kernel send buffer that cannot take it now, which stays with its caller as
// at a full queue: before, the shard waited out WriteTimeout inside the
// write, and every flow's packets behind it. portable is a flow whose socket
// the readiness readers could not take, whose datagrams go to the portable
// send loop's queue instead.
func (self *UdpSequence) sendSharedSocket(sendItem *UdpSendItem) (accepted bool, full bool, portable bool, err error) {
	self.sendMutex.Lock()
	defer self.sendMutex.Unlock()
	select {
	case <-self.ctx.Done():
		if self.sharedSocketErr != nil {
			return false, false, false, self.sharedSocketErr
		}
		return false, false, false, errors.New("Done.")
	default:
	}
	if self.sharedSocketPortable {
		return false, false, true, nil
	}
	if self.sharedSocketOpening {
		self.transferState.update(sendItem.source, sendItem.transferKey)
		if self.sharedPendingBound() <= self.sharedPendingCount {
			return false, true, false, nil
		}
		self.holdSharedSendItemLocked(sendItem)
		return true, false, false, nil
	}
	if self.sharedSocket == nil {
		return false, false, false, errors.New("udp shared socket unavailable")
	}

	self.transferState.update(sendItem.source, sendItem.transferKey)
	wouldBlock, err := self.writeSharedSocketLocked(sendItem.udp.payload)
	if err != nil {
		self.sharedSocketErr = err
		self.Close()
		return false, false, false, err
	}
	if wouldBlock {
		return false, true, false, nil
	}
	sendItem.release()
	return true, false, false, nil
}

// One write of a shared flow's datagram that never waits on its socket:
// wouldBlock when the kernel send buffer cannot take the datagram now. Under
// sendMutex.
func (self *UdpSequence) writeSharedSocketLocked(payload []byte) (wouldBlock bool, err error) {
	if len(payload) == 0 {
		return false, nil
	}
	if self.sharedRawConn == nil {
		// the opener publishes only a socket the readiness readers took,
		// which has a descriptor
		rawConn, ok := socketRawConn(self.sharedSocket)
		if !ok {
			return false, errors.New("udp shared socket has no descriptor")
		}
		self.sharedRawConn = rawConn
	}
	n, err := writeUdpSocketNonblocking(self.sharedRawConn, payload)
	if err != nil {
		if datagramWriteFoundNoRoom(err) {
			return true, nil
		}
		return false, err
	}
	if n != len(payload) {
		return false, io.ErrShortWrite
	}
	self.UpdateLastActivityTime()
	return false, nil
}

// Whether a datagram write failed only for want of room in the kernel now:
// that datagram is lost, as at a full queue, and its socket is fine, so the
// flow goes on. EAGAIN (EWOULDBLOCK) is a nonblocking socket's full send
// buffer. ENOBUFS is a full interface output queue, which Darwin and the BSDs
// return for a datagram even on a nonblocking socket; the Linux send(2) page
// gives it as "The output queue for a network interface was full ... may be
// caused by transient congestion. (Normally, this does not occur in Linux.
// Packets are just silently dropped when a device queue overflows.)", the
// drop this makes it on every platform. Go's net writes wait for room only on
// EAGAIN (internal/poll FD.Write), so a net.Conn.Write returns ENOBUFS to its
// caller. 10055 is winsock's WSAENOBUFS; no other system returns it.
func datagramWriteFoundNoRoom(err error) bool {
	return errors.Is(err, syscall.EAGAIN) ||
		errors.Is(err, syscall.EWOULDBLOCK) ||
		errors.Is(err, syscall.ENOBUFS) ||
		errors.Is(err, syscall.Errno(10055))
}

// How many datagrams a shared flow holds while its socket opens: its queue's
// bound, the portable send loop's, and at least its first.
func (self *UdpSequence) sharedPendingBound() int {
	return max(1, self.udpBufferSettings.SequenceBufferSize)
}

// Under sendMutex.
func (self *UdpSequence) holdSharedSendItemLocked(sendItem *UdpSendItem) {
	if self.sharedPendingTail == nil {
		self.sharedPendingHead = sendItem
	} else {
		self.sharedPendingTail.next = sendItem
	}
	self.sharedPendingTail = sendItem
	self.sharedPendingCount += 1
}

// Takes a shared flow's held datagrams, oldest first, linked through next.
// Under sendMutex.
func (self *UdpSequence) takeSharedPendingLocked() *UdpSendItem {
	head := self.sharedPendingHead
	self.sharedPendingHead = nil
	self.sharedPendingTail = nil
	self.sharedPendingCount = 0
	return head
}

// Gives back each held datagram's charges, once.
func releaseUdpSendItems(head *UdpSendItem) {
	for head != nil {
		sendItem := head
		head = sendItem.next
		sendItem.next = nil
		sendItem.release()
	}
}

// Writes a shared flow's held datagrams to its just published socket, oldest
// first, as sendSharedSocket would have: one the kernel cannot take now is
// dropped and counted, and a write that fails closes the flow, dropping the
// rest. Under sendMutex.
func (self *UdpSequence) flushSharedPendingLocked(head *UdpSendItem) {
	for head != nil {
		sendItem := head
		head = sendItem.next
		sendItem.next = nil
		if self.ctx.Err() == nil {
			wouldBlock, err := self.writeSharedSocketLocked(sendItem.udp.payload)
			if err != nil {
				self.sharedSocketErr = err
				self.Close()
			} else if wouldBlock {
				self.flowCounters.flowQueueFullDropped()
			}
		}
		sendItem.release()
	}
}

func (self *UdpSequence) receivePacket(packet []byte) {
	source, transferKey := self.transferState.get()
	self.receiveCallback(
		source,
		transferKey,
		self.provideMode,
		receiveRecoveryModeNonblocking,
		self.IpPath(),
		packet,
	)
	MessagePoolReturn(packet)
}

// receiveBatch delivers a flow's drained batch in one call when a batch
// consumer is registered (coalesced into one wire Pack), else per packet. The
// dispatcher owns the buffers; the consumer shares read-only what it retains.
func (self *UdpSequence) receiveBatch(packets [][]byte) {
	source, transferKey := self.transferState.get()
	if self.receiveTransferPacketsCallback != nil &&
		self.receiveTransferPacketsCallback(
			source,
			transferKey,
			self.provideMode,
			receiveRecoveryModeNonblocking,
			self.IpPath(),
			packets,
		) {
		for _, packet := range packets {
			MessagePoolReturn(packet)
		}
		return
	}
	for _, packet := range packets {
		self.receivePacket(packet)
	}
}

func (self *UdpSequence) openSocket() (net.Conn, error) {
	self.log.V(2).Infof("[init]udp connect\n")
	// The egress hook decides the flow before its socket opens. A map dials
	// its target, while the flow keeps its destination for every datagram
	// built toward the source. A deliver opens no socket: its caller runs the
	// flow in the host (errEgressDeliver). The shared lifecycle opens under
	// the buffer mutex and is never hooked (see udpSend).
	dialHostPort := self.IpPath().DestinationHostPort()
	if self.sharedSocketLifecycle {
		self.egressFlow.resolved.Store(true)
	} else {
		_, transferKey := self.transferState.get()
		switch outcome, dial := self.egressFlow.resolve(self.ctx, self.source, transferKey, self.provideMode, self.IpPath()); outcome {
		case egressOutcomeDial:
			if dial.IsValid() {
				dialHostPort = dial.String()
			}
		case egressOutcomeDeny:
			self.denyEgress()
			return nil, errEgressRefused
		case egressOutcomeEnd:
			return nil, errEgressRefused
		case egressOutcomeDeliver:
			return nil, errEgressDeliver
		}
	}
	dialCtx, egressDial := self.egressTarget.dialContext(self.ctx)
	dialStart := time.Now()
	socket, err := dialProviderNatDestination(self.egressFlow.dialPolicy(self.udpBufferSettings.providerDialPolicy), &self.udpBufferSettings.ConnectSettings, self.provideMode,
		dialCtx,
		"udp",
		dialHostPort,
	)
	if err != nil {
		if self.log.V(1).Enabled() {
			self.log.Infof("[init]udp connect error = %s\n", err)
		}
		// A UDP dial cannot yield a meaningful refusal to the inner source. A
		// flow an egress close ended has had its one answer.
		if _, signal := classifyDialFailure(self.IpPath(), err, time.Since(dialStart)); signal != nil && !self.egressFlow.closed.Load() {
			self.receivePacket(MessagePoolCopy(signal))
		}
		return nil, err
	}
	egressDial.afterConnect(socket)
	self.UpdateLastActivityTime()
	self.log.V(2).Infof("[init]connect success\n")
	if udpConn, ok := socket.(*net.UDPConn); ok {
		// Deliberate, and not the TCP case (THROUGHPUTFIX §12): UDP has no
		// autotuning to lock, so this is a plain request for a larger buffer
		// than the default. The kernel clamps it to net.core.{r,w}mem_max and
		// doubles it, so on a stock host every profile gets 425,984, twice
		// the default; where the operator allows more, the request lands.
		// A datagram is charged its skb size, about 2,304 bytes for 1,400 of
		// payload, so the buffer holds about 0.6 of its number in payload.
		// Drops here are invisible above the socket and are counted at close
		// (closeSocket).
		udpConn.SetReadBuffer(int(self.udpBufferSettings.MaxWindowSize))
		udpConn.SetWriteBuffer(int(self.udpBufferSettings.MaxWindowSize))
	}
	if self.udpBufferSettings.afterSocketOpenForTest != nil {
		self.udpBufferSettings.afterSocketOpenForTest(self, socket)
	}
	return socket, nil
}

// Closes the flow's upstream socket, first adding the datagrams the kernel
// dropped at it to the NAT's counter. The read is one getsockopt per flow
// close, so it costs nothing on the packet path.
func (self *UdpSequence) closeSocket(socket net.Conn) {
	if self.kernelReceiveDropCount != nil {
		if dropCount := udpSocketReceiveDropCount(socket); 0 < dropCount {
			self.kernelReceiveDropCount.Add(dropCount)
		}
	}
	_ = socket.Close()
}

// Opens a shared flow's socket on a goroutine of its own, so that a dial that
// waits (a custom dialer's, a proxy's, a socket protector's) holds neither the
// nat's send shard nor the UDP buffer's lock, then hands the socket the
// datagrams the flow held meanwhile, oldest first. Its stack is in the flow's
// claim until then (natUdpFlowOpenerMemoryByteCount). It runs in a retirement
// operation initSequence took, so the flow's charges outlive it. A socket the
// readiness readers cannot take, such as a proxy's packet endpoint, has no
// descriptor: the flow then runs the portable reader and send loop on it, on
// this goroutine, its claim grown to theirs.
func (self *UdpSequence) openSharedSocket() {
	defer self.finishRetirementOperation()
	socket, err := self.openSocket()
	if err != nil {
		self.endSharedSocketOpen(nil, err)
		return
	}
	if self.socketReadPoller.register(self, socket) {
		if self.publishSharedSocket(socket) {
			// the opener's stack, done
			if opener, ok := self.memory.split(natUdpFlowOpenerMemoryByteCount(self.udpBufferSettings)); ok {
				opener.release()
			}
		}
		return
	}
	fallbackBytes := natUdpFallbackFlowMemoryByteCount(self.udpBufferSettings)
	room := self.udpBufferSettings.flowRoom()
	if !self.memory.growLeaving(fallbackBytes-self.memory.bytes, room) {
		// counted once its socket is closed, so a counted refusal holds no
		// upstream
		self.endSharedSocketOpen(socket, ErrNatMemoryBudget)
		self.flowCounters.flowLedgerRefused(self.udpBufferSettings.flowLedger(), fallbackBytes, room.ledgerByteCount())
		return
	}
	if !self.startSharedSocketPortable() {
		self.closeSocket(socket)
		self.Close()
		return
	}
	self.runSocket(socket)
}

// Ends a shared flow's open that handed over no socket: closes the socket it
// opened, if any, gives back each held datagram's charges, and closes the
// flow.
func (self *UdpSequence) endSharedSocketOpen(socket net.Conn, err error) {
	self.sendMutex.Lock()
	if self.sharedSocketErr == nil {
		self.sharedSocketErr = err
	}
	self.sharedSocketCloseMutex.Lock()
	self.sharedSocketOpening = false
	self.sharedSocketCloseMutex.Unlock()
	pending := self.takeSharedPendingLocked()
	self.sendMutex.Unlock()
	if socket != nil {
		self.closeSocket(socket)
	}
	releaseUdpSendItems(pending)
	self.Close()
}

// Hands a shared flow its registered socket and writes the datagrams it held,
// oldest first, before any later one: false, unregistering and closing the
// socket and giving back the held datagrams' charges, when the flow closed
// first, since Close left the socket to its opener.
func (self *UdpSequence) publishSharedSocket(socket net.Conn) bool {
	self.sendMutex.Lock()
	defer self.sendMutex.Unlock()
	self.sharedSocketCloseMutex.Lock()
	closed := self.sharedSocketClosed
	self.sharedSocketOpening = false
	if !closed {
		self.sharedSocket = socket
	}
	self.sharedSocketCloseMutex.Unlock()
	pending := self.takeSharedPendingLocked()
	if closed {
		self.socketReadPoller.unregister(self)
		self.closeSocket(socket)
		releaseUdpSendItems(pending)
		return false
	}
	self.flushSharedPendingLocked(pending)
	return true
}

// Moves a shared flow whose socket the readiness readers could not take to
// the portable send loop, its held datagrams to the loop's queue, oldest
// first: false, giving back their charges, when the flow closed first.
func (self *UdpSequence) startSharedSocketPortable() bool {
	self.sendMutex.Lock()
	defer self.sendMutex.Unlock()
	self.sharedSocketCloseMutex.Lock()
	closed := self.sharedSocketClosed
	self.sharedSocketOpening = false
	self.sharedSocketCloseMutex.Unlock()
	pending := self.takeSharedPendingLocked()
	if closed || self.ctx.Err() != nil {
		releaseUdpSendItems(pending)
		return false
	}
	self.ensureSendItems()
	for pending != nil {
		sendItem := pending
		pending = sendItem.next
		sendItem.next = nil
		select {
		case self.sendItems <- sendItem:
		default:
			// a queue shorter than the bound held, one of no slots
			sendItem.release()
			self.flowCounters.flowQueueFullDropped()
		}
	}
	self.sharedSocketPortable = true
	return true
}

func (self *UdpSequence) Run() {
	self.runSocket(nil)
}

// The portable reader and send loop, on the socket it opens, or on opened, a
// shared flow's socket that the readiness readers could not take
// (openSharedSocket).
func (self *UdpSequence) runSocket(opened net.Conn) {
	defer func() {
		self.Close()
		self.memoryClosed.Store(true)
		self.releaseMemoryIfRetired()
	}()
	var childWorkers sync.WaitGroup
	defer childWorkers.Wait()
	self.ensureSendItems()
	defer func() {
		self.cancel()

		func() {
			self.sendMutex.Lock()
			defer self.sendMutex.Unlock()
			close(self.sendItems)
		}()

		// drain the channel
		func() {
			for {
				select {
				case sendItem, ok := <-self.sendItems:
					if !ok {
						return
					}
					sendItem.release()
				default:
					return
				}
			}
		}()
	}()

	socket := opened
	if socket == nil {
		var err error
		socket, err = self.openSocket()
		if err != nil {
			if err == errEgressDeliver {
				self.runEgressDeliver()
			}
			return
		}
	}
	defer self.closeSocket(socket)
	// The dial fence: before the first datagram is written. The shared
	// lifecycle never registers a decision (a hooked NAT's flows take this
	// loop), so its first write needs no fence.
	if _, transferKey := self.transferState.get(); !self.egressFlow.recheck(self.ctx, self.source, transferKey, self.provideMode, self.IpPath()) {
		self.denyEgress()
		return
	}
	// f, _ := udpConn.File()
	// fd := SocketHandle(f.Fd())
	// syscall.SetsockoptInt(fd, syscall.IPPROTO_IP, syscall.IP_MTU, self.udpBufferSettings.Mtu)

	readSocket := func() {
		// The dispatcher owns every successfully enqueued packet. Canceling
		// the sequence closes the socket/main send loop, but already queued
		// packets remain valid and drain in shard FIFO order.
		defer self.cancel()

		buffer := make([]byte, udpReadScratchByteCount(self.udpBufferSettings.ReadBufferByteCount))
		maximumReadByteCount := len(buffer) - 1
		// the reader owns the socket's read deadline
		readDeadline := newIoDeadline(self.udpBufferSettings.ReadTimeout, socket.SetReadDeadline)

		for forwardIter := uint64(0); ; forwardIter += 1 {
			select {
			case <-self.ctx.Done():
				return
			default:
			}

			readStart, err := readDeadline.begin()
			if err != nil {
				return
			}
			var lease *udpReturnReadLease
			var n int
			for {
				// The readiness wait and the read share one bound. An expiry of
				// a deadline installed before this read began waits again, and
				// so does one that finds the source sending: a flow on which
				// only the source sends keeps its socket, and so its port.
				lease, err = self.awaitReturnRead(socket, buffer)
				if err != nil {
					if readDeadline.retry(self.quietStartTime(readStart), err) {
						continue
					}
					return
				}
				n, err = socket.Read(buffer)
				if n == 0 && err != nil && readDeadline.retry(self.quietStartTime(readStart), err) {
					lease.abort()
					continue
				}
				break
			}

			// An oversized datagram was consumed, not accepted. Never turn its
			// truncated prefix into a new, checksum-valid application datagram.
			if maximumReadByteCount < n {
				lease.abort()
				continue
			}

			if err != nil {
				if self.log.V(1).Enabled() {
					self.log.Infof("[f%d]udp receive err = %s\n", forwardIter, err)
				}
			}

			if 0 < n || n == 0 && err == nil && lease != nil {
				self.UpdateLastActivityTime()

				packets, packetsErr := self.DataPackets(buffer, n, self.udpBufferSettings.Mtu)
				if packetsErr != nil {
					lease.abort()
					self.log.Infof("[f%d]udp receive packets error = %s\n", forwardIter, packetsErr)
					return
				}
				if 1 < len(packets) {
					if self.log.V(2).Enabled() {
						self.log.Infof("[f%d]udp receive segemented packets = %d\n", forwardIter, len(packets))
					}
				}
				if lease != nil {
					lease.commit(packets)
				} else {
					for _, packet := range packets {
						if self.log.V(1).Enabled() {
							self.log.Infof("[f%d]udp receive %d\n", forwardIter, len(packet))
						}
						if self.receiveDispatcher == nil {
							// Directly constructed sequences (primarily focused
							// tests) retain synchronous ordered delivery.
							self.singleDataPacket[0] = packet
							self.receiveBatch(self.singleDataPacket[:])
						} else if !self.receiveDispatcher.enqueue(self, packet) {
							MessagePoolReturn(packet)
						}
					}
				}
			} else {
				lease.abort()
			}

			if err != nil {
				if err == io.EOF {
					return
				} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					if self.log.V(1).Enabled() {
						self.log.Infof("[f%d]timeout\n", forwardIter)
					}
					return
				} else {
					// some other error
					return
				}
			}
		}
	}
	if opened == nil && self.socketReadPoller != nil && self.socketReadPoller.register(self, socket) {
		defer self.socketReadPoller.unregister(self)
	} else {
		childWorkers.Add(1)
		go HandleError(func() {
			defer childWorkers.Done()
			readSocket()
		}, self.cancel)
	}

	sendIter := uint64(0)
	// The sequence goroutine owns the outbound socket writes directly. The
	// former write worker plus writePayloads channel duplicated both one
	// goroutine and one SequenceBufferSize queue per UDP flow. sendItems is
	// already the bounded producer/consumer queue, and net.Conn permits one
	// concurrent reader plus one writer, so the extra stage added memory,
	// scheduling, and a handoff without adding parallelism.
	writeBatch := make([]*UdpSendItem, 0, self.udpBufferSettings.WriteBatchSize)
	// the send loop owns the socket's write deadline
	writeDeadline := newIoDeadline(self.udpBufferSettings.WriteTimeout, socket.SetWriteDeadline)
	writeSendItems := func(first *UdpSendItem) bool {
		writeBatch = append(writeBatch[:0], first)
	drain:
		for len(writeBatch) < cap(writeBatch) {
			select {
			case sendItem, ok := <-self.sendItems:
				if !ok {
					break drain
				}
				writeBatch = append(writeBatch, sendItem)
			default:
				break drain
			}
		}

		writeStart, writeErr := writeDeadline.begin()
		for _, sendItem := range writeBatch {
			payload := sendItem.udp.payload
			if writeErr == nil && 0 < len(payload) {
				// Each payload is one datagram; writes cannot be coalesced, but
				// the drained batch shares one deadline and one scheduler wake.
				n, err := socket.Write(payload)
				for n == 0 && writeDeadline.retry(writeStart, err) {
					n, err = socket.Write(payload)
				}
				if err == nil {
					if self.log.V(2).Enabled() {
						self.log.Infof("[f%d]udp forward %d\n", sendIter, n)
					}
				} else if datagramWriteFoundNoRoom(err) {
					// lost, as at a full queue; the socket goes on
					self.flowCounters.flowQueueFullDropped()
					if self.log.V(1).Enabled() {
						self.log.Infof("[f%d]udp forward %d dropped = %s", sendIter, len(payload), err)
					}
					err = nil
				} else if self.log.V(1).Enabled() {
					self.log.Infof("[f%d]udp forward %d error = %s", sendIter, n, err)
				}
				if 0 < n {
					self.UpdateLastActivityTime()
				}
				writeErr = err
			}
			sendItem.release()
			sendIter += 1
		}
		clear(writeBatch)
		return writeErr == nil
	}

	// One idle timer for the loop's life, armed once rather than per datagram:
	// a send moves lastSendNanos, and a fire before IdleTimeout has passed since
	// it re-arms to that point, so a close is never early. The IdleCondition
	// checkpoint taken after the last send still decides the close, so a send
	// racing it keeps its datagram.
	idleTimeout := self.egressFlow.idleTimeout(self.udpBufferSettings.IdleTimeout)
	idleTimer := time.NewTimer(idleTimeout)
	defer idleTimer.Stop()
	armIdleTimer := func(timeout time.Duration) {
		idleTimer.Reset(timeout)
		if self.udpBufferSettings.afterIdleTimerArmForTest != nil {
			self.udpBufferSettings.afterIdleTimerArmForTest()
		}
	}
	if self.udpBufferSettings.afterIdleTimerArmForTest != nil {
		self.udpBufferSettings.afterIdleTimerArmForTest()
	}
	lastSendNanos := monotonicNanos()
	checkpointId := self.idleCondition.Checkpoint()

	for {
		select {
		case <-self.ctx.Done():
			return
		case sendItem, ok := <-self.sendItems:
			if !ok {
				return
			}
			if !writeSendItems(sendItem) {
				return
			}
			lastSendNanos = monotonicNanos()
			checkpointId = self.idleCondition.Checkpoint()
		case <-idleTimer.C:
			if remaining := time.Duration(lastSendNanos + int64(idleTimeout) - monotonicNanos()); 0 < remaining {
				armIdleTimer(remaining)
				continue
			}
			done := false
			func() {
				self.sendMutex.Lock()
				defer self.sendMutex.Unlock()
				if self.idleCondition.Close(checkpointId) {
					// close the sequence
					done = true
				}
			}()
			if done {
				// close the sequence
				return
			}
			// else there pending updates: a full window from now
			lastSendNanos = monotonicNanos()
			checkpointId = self.idleCondition.Checkpoint()
			armIdleTimer(idleTimeout)
		}
	}
}

func (self *UdpSequence) Cancel() {
	self.Close()
}

func (self *UdpSequence) egressState() *egressFlowState {
	return &self.egressFlow
}

// Answers a flow its hook refused with an unreachable, unless a close already
// ended it. The caller ends the flow.
func (self *UdpSequence) denyEgress() {
	if self.egressFlow.closed.CompareAndSwap(false, true) {
		self.sendEgressUnreachable()
	}
}

// Ends the flow from outside its goroutine, first answering the source with an
// unreachable when `answer` is set. The answer goes before the close, since a
// socket the close ends answers nothing.
func (self *UdpSequence) closeEgress(answer bool) bool {
	if !self.egressFlow.closed.CompareAndSwap(false, true) {
		return false
	}
	if answer {
		self.sendEgressUnreachable()
	}
	self.Close()
	return true
}

// The port unreachable a failed dial sends: the one ICMP error the provider's
// return path passes for this flow (`providerDialFailureReturnPath`).
func (self *UdpSequence) sendEgressUnreachable() {
	if signal, ok := ipOosUnreachable(self.IpPath()); ok {
		self.receivePacket(MessagePoolCopy(signal))
	}
}

func (self *UdpSequence) Close() {
	self.closeOnce.Do(func() {
		self.retirementOperations.close()
		self.releaseReturnReadCreditIfRetired()
		self.cancel()
		if self.sharedSocketLifecycle {
			self.sharedSocketCloseMutex.Lock()
			self.sharedSocketClosed = true
			// a socket still opening is its opener's to close
			// (publishSharedSocket)
			opening := self.sharedSocketOpening
			socket := self.sharedSocket
			self.sharedSocketCloseMutex.Unlock()
			if !opening {
				if self.socketReadPoller != nil {
					self.socketReadPoller.unregister(self)
				}
				if socket != nil {
					self.closeSocket(socket)
				}
			}
			select {
			case self.sharedLifecycleWake <- struct{}{}:
			default:
			}
			self.memoryClosed.Store(true)
			self.releaseMemoryIfRetired()
		}
	})
}

// Completion includes every send and queued receive callback. Nonshared
// sequences also wait for their socket worker and terminal queue drain.
func (self *UdpSequence) sourceRetirementDone() <-chan struct{} {
	if self.sharedSocketLifecycle {
		return self.retirementOperations.Done()
	}
	return self.retirementDone
}

type UdpSendItem struct {
	memory natMemoryReservation
	// the flow whose uploads count memory, nil when none do
	flowUploads *natFlowUploads
	source      TransferPath
	transferKey TransferKey
	provideMode protocol.ProvideMode
	udp         parsedUdp
	ipPacket    []byte
	// the next datagram a shared flow holds while its socket opens, within
	// the item's charge (natPacketMemoryByteCount)
	next *UdpSendItem
}

type StreamState struct {
	source          TransferPath
	provideMode     protocol.ProvideMode
	ipVersion       int
	sourceIp        net.IP
	sourcePort      uint16
	destinationIp   net.IP
	destinationPort uint16
	userLimited

	// cached immutable ip path for this stream (see IpPath). primed by the
	// first call, which happens at sequence setup (DialContext) before the
	// per-packet goroutines start, so it is written once and then read-only.
	ipPath *IpPath

	// reusable backing for the common single-datagram DataPackets result.
	// DataPackets is called from one goroutine and its result is consumed
	// before the next call, so the backing can be reused; fragmented payloads
	// allocate a fresh slice.
	singleDataPacket [1][]byte

	// pathMtu is the largest packet the source has told us its path toward
	// it can carry (icmp fragmentation-needed / packet-too-big), or zero when
	// nothing has been learned. Read by DataPackets, written from the NAT
	// dispatch goroutine, hence atomic.
	pathMtu atomic.Int32
}

// clampPathMtu lowers the configured mtu to a learned path mtu.
func (self *StreamState) clampPathMtu(mtu int) int {
	if pathMtu := int(self.pathMtu.Load()); 0 < pathMtu && pathMtu < mtu {
		return pathMtu
	}
	return mtu
}

// applyPathMtu records a smaller path mtu learned from the source. Never
// grows an existing value, and never goes below the family minimum.
func (self *StreamState) applyPathMtu(mtu int) {
	mtu = max(mtu, ipMinimumPathMtu(self.ipVersion))
	for {
		current := self.pathMtu.Load()
		if current != 0 && int(current) <= mtu {
			return
		}
		if self.pathMtu.CompareAndSwap(current, int32(mtu)) {
			return
		}
	}
}

// IpPath returns the immutable ip path for this stream. The path is built once
// and cached; the stream identity (version, ips, ports) never changes.
func (self *StreamState) IpPath() *IpPath {
	if self.ipPath == nil {
		self.ipPath = &IpPath{
			Version:         self.ipVersion,
			Protocol:        IpProtocolUdp,
			SourceIp:        self.sourceIp,
			SourcePort:      int(self.sourcePort),
			DestinationIp:   self.destinationIp,
			DestinationPort: int(self.destinationPort),
		}
	}
	return self.ipPath
}

// this must only be called from one goroutine
// this is called from the writer only and does not need to syncrhronize with the reader state
func (self *StreamState) DataPackets(payload []byte, n int, mtu int) ([][]byte, error) {
	if n < 0 || len(payload) < n {
		return nil, errors.New("invalid UDP payload length")
	}
	var headerByteCount int
	switch self.ipVersion {
	case 4:
		headerByteCount = Ipv4HeaderSizeWithoutExtensions + UdpHeaderSize
	case 6:
		headerByteCount = Ipv6HeaderSize + UdpHeaderSize
	default:
		return nil, errors.New("unsupported IP version")
	}
	if 0xffff-UdpHeaderSize < n {
		return nil, errors.New("UDP payload exceeds the datagram limit")
	}
	if 0xffff-Ipv4HeaderSizeWithoutExtensions-UdpHeaderSize < n && self.ipVersion == 4 {
		return nil, errors.New("UDP payload exceeds the IPv4 packet limit")
	}
	mtu = self.clampPathMtu(mtu)
	if n <= mtu-headerByteCount {
		// reuse the single-packet backing for the common unfragmented case
		// (see singleDataPacket); the result is consumed before the next call.
		self.singleDataPacket[0] = self.udpPacket(payload[0:n])
		return self.singleDataPacket[:], nil
	}
	// splitting one UDP payload into several independent datagrams would
	// corrupt application framing, so an oversized datagram is fragmented at
	// the ip layer in both families and reassembled by the source stack
	if self.ipVersion == 6 {
		return fragmentIpv6Packet(self.udpPacket(payload[:n]), mtu)
	}
	return fragmentIpv4Packet(self.udpPacket(payload[:n]), mtu)
}

// builds a udp packet from the stream destination to the stream source
// into a single pool buffer
func (self *StreamState) udpPacket(payload []byte) []byte {
	var ipHeaderByteCount int
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	}

	packet := MessagePoolGet(ipHeaderByteCount + UdpHeaderSize + len(payload))
	switch self.ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocolNumberUdp, self.destinationIp, self.sourceIp)
	case 6:
		writeIpv6Header(packet, ipProtocolNumberUdp, self.destinationIp, self.sourceIp)
	}

	udp := packet[ipHeaderByteCount:]
	binary.BigEndian.PutUint16(udp[0:2], uint16(self.destinationPort))
	binary.BigEndian.PutUint16(udp[2:4], uint16(self.sourcePort))
	binary.BigEndian.PutUint16(udp[4:6], uint16(UdpHeaderSize+len(payload)))
	// checksum, set below
	udp[6] = 0
	udp[7] = 0
	copy(udp[UdpHeaderSize:], payload)
	checksum := transportChecksum(ipProtocolNumberUdp, self.destinationIp, self.sourceIp, udp)
	if checksum == 0 {
		// zero means no checksum
		checksum = 0xffff
	}
	binary.BigEndian.PutUint16(udp[6:8], checksum)
	return packet
}

type TcpBufferSettings struct {
	// Snapshot checked again when a provider flow opens its numeric destination.
	providerDialPolicy *providerNatDialPolicy
	// what a flow leaves its nat's ledger for data (natFlowDataRoomBytes)
	flowDataRoomByteCount ByteCount
	// the nat's FlowMemoryBudget, nil without one
	flowMemoryBudget *TransferMemoryBudget
	MemoryBudget     *TransferMemoryBudget
	// With a MemoryBudget, the heap of a flow's own state its lifetime
	// claim covers (natTcpFlowMemoryByteCount), apart from its read buffer
	// and its queues' slots, which the claim adds: the sequence, its maps,
	// channels and timers, the socket, and its goroutines' descriptors.
	// Established and idle at the iOS 32/32 profile, a local route flow
	// holds 15.6 to 16.2 KB of heap and a provider exit flow 16.8 to 17.9 KB
	// (16 to 48 flows a process, fresh processes), each with its 4 KiB read
	// buffer and 2 KiB of queue slots: 9.4 to 11.8 KB of state, the
	// provider's with 0.9 KB of the client's send items for its SYN-ACKs.
	// Moving data leaves it 0.3 KB larger; the packets it returns are
	// charged only while it holds them (natTcpReturnPacketChargeByteCount).
	// 12 KiB. Non-positive charges none.
	FlowMemoryByteCount ByteCount
	// With a MemoryBudget, the goroutine stacks a flow's lifetime claim
	// covers, held from its admission to its end: its six goroutines once
	// established (its run, the socket reader, the upload writer, the return
	// delivery, the recovery and the ack compressor). Idle at the iOS 32/32
	// profile, a local route flow's stacks measure 27.3 to 32.8 KB and a
	// provider exit flow's 32.8 to 38.9 KB, 36.4 KB on average (16 to 48
	// flows a process, fresh processes; stacks are counted in 32-KiB spans,
	// 2 KiB a flow at 16 flows); moving data grows them by at most 2.7 KB
	// until the collector shrinks them. 42 KiB, 7 KiB a goroutine.
	// Non-positive charges none.
	FlowStackByteCount ByteCount
	// Shadow observes the socket default; mirror applies the first SYN's
	// TTL/hop limit. Native (including the zero value) leaves sockets untouched.
	EgressTtlMode EgressTtlMode
	// Kernel keepalive on the upstream socket of each flow, applied after
	// connect and independent of the control-plane ConnectSettings cadence the
	// dial uses. Nil, the default, keeps the dial's setting: a probe after 5 s
	// idle and a reset after one unanswered probe, or a host-supplied dialer's
	// own. A relayed flow carries arbitrary TCP with no heartbeat of ours, so
	// keepalive is what notices an upstream that vanished while the flow was
	// idle; without it the flow lingers until ReadTimeout or IdleTimeout
	// (300 s). An explicit config, including Enable:false, sets its own.
	ProviderKeepAliveConfig *net.KeepAliveConfig
	// Shared retained origin bytes awaiting inner TCP acknowledgement. Defaults
	// share one pool across this NAT's flows. Zero per-flow maximum borrows up
	// to the shared pool; nil budget uses the configured TCP window per flow.
	ReturnQueueBudget       *TransferMemoryBudget
	ReturnQueueMaxByteCount ByteCount
	ReturnResendTimeout     time.Duration
	// Maximum packets in one closed recovery flight of already-emitted data.
	// The default, and non-positive values, preserve single-packet recovery.
	// Larger values wait for the flight's cumulative ACK before issuing another;
	// a stalled flight retries only its oldest unacknowledged packet.
	ReturnRecoveryMaxPacketCount int
	// A socket reader with unsent bytes probes an ACKed zero window after
	// this interval. Non-positive disables persist; no idle flow is probed.
	ReturnPersistTimeout time.Duration
	// Exponential persist backoff cap. A value at or below the initial
	// interval keeps that interval fixed. Independent of data retry timing.
	ReturnPersistMaxTimeout time.Duration

	// nil resolves to the local user nat `Log`
	Log Logger
	// ConnectTimeout     time.Duration
	// How long a flow may be quiet both ways while a read waits for its
	// upstream, before it ends and its source gets a reset. Only bytes count: a
	// source that acknowledges or keeps its connection alive is quiet. Positive.
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	// coalesce pure acks for up to this duration.
	// an ack is sent sooner when the unacked byte count reaches half the window.
	// zero sends a pure ack on every send seq advance.
	AckCompressTimeout time.Duration
	// How long an answered keepalive, and a source's segment of a single
	// sequence number (one byte or a bare FIN), keep the next keepalive from
	// an answer. The acknowledgements that such a segment overtook look like
	// keepalives and arrive within this time; a keepalive follows a longer
	// quiet. Non-positive answers every one.
	KeepAliveAnswerInterval time.Duration
	// The steady-state acknowledgement cadence (THROUGHPUTFIX §45.2): one
	// acknowledgement every this many in-order segments that carry payload,
	// whatever the window is doing. Zero disables it.
	//
	// The half-window signal above is the only fast clock a saturated upload
	// has, and it keys on the advertised window, so it cannot fire until the
	// sender holds half a rung in flight. At the ladder's 16 MiB rung that
	// half is 8 MiB, 67 ms of data at a gigabit, and `AckCompressTimeout`
	// fires first: the sender's inner round trip becomes the path plus the
	// compression interval rather than the path. Since a sender is bounded by
	// its send buffer over that round trip, the timer rather than the window
	// is the ceiling — 4 MiB over `path + 60 ms` cannot reach a gigabit at any
	// path length or any memory budget.
	//
	// A cadence counted in segments gives the sender a clock that does not
	// depend on the window having grown. It is what TCP's delayed
	// acknowledgement does at two; k here can be larger because the only cost
	// is acknowledgement traffic, and there is no memory consequence at all
	// since acknowledgements are not retained. At 16 and 1,280 byte segments
	// that is one acknowledgement per 20 KB, about 6,000 a second at a
	// gigabit, under 0.3 per cent of the bytes, and the clock it leaves is
	// 20 KB over the rate, a fraction of a millisecond.
	//
	// This is not `QuickackEverySegments` below and does not replace it. That
	// phase is entered only on evidence that the peer's window is small and is
	// deliberately bounded so it cannot run in steady state; this rule is the
	// steady state and nothing else. Both may be on: the signal they share
	// coalesces, so the pair costs no more than the earlier of them. The
	// half-window signal and the compression timer remain as backstops for a
	// sender that stops short of k.
	//
	// 16 is the design's starting candidate rather than a measured optimum.
	// What a campaign measures to set it is k against acknowledgement traffic,
	// and the shape is expected to be flat above it.
	SteadyAckEverySegments int
	// The recovery phase (THROUGHPUTFIX §26). The half-window signal above
	// keys on the window rung, so it cannot fire while the peer keeps less
	// than half a rung in flight, which is every slow start and every
	// post-loss recovery. In exactly that period the compression timer is the
	// only clock, and since a peer grows its congestion window per
	// acknowledgement received rather than per byte acknowledged, its recovery
	// is throttled to one segment of growth per compression interval: a factor
	// of (RTT + T)/RTT, two at a 50 ms round trip and fifty-one at 1 ms.
	//
	// Inside the phase the NAT acknowledges every `QuickackEverySegments`
	// in-order segments, which restores exponential window growth. One
	// acknowledgement per burst would give linear growth and take 93 round
	// trips where doubling takes seven, so the counting rule is the substance
	// rather than an optimization.
	//
	// The phase is entered only on evidence that the peer's window is
	// genuinely small — loss evidence, connection start, or resumption after
	// idle — and never on a byte count. A predicate of the form "bytes since
	// the last acknowledgement are under half the rung" is true at the start
	// of every interval of every flow and would acknowledge every k segments
	// of a saturated upload for ever.
	//
	// Zero `QuickackEverySegments`, the shipping default, disables the phase
	// entirely so the tree behaves as it did before §26 and a campaign's trees
	// stay comparable.
	QuickackEverySegments int
	// How much of a new connection counts as start evidence: while the bytes
	// received on the connection are under this, the peer's window is the ten
	// segments its stack opens with, against an advertised half-window of
	// hundreds of kilobytes.
	StartQuickackByteCount ByteCount
	// The most one entry may cost, in bytes acknowledged since it. It exists
	// for a peer that never grows — an application-limited sender that would
	// otherwise keep the rule alive — rather than for the ordinary case, which
	// leaves the phase by reaching the half-window.
	RecoveryQuickackByteBound ByteCount
	// The first in-order segments after entry are acknowledged at once, one
	// each, before the every-k rule takes over. With the counting rule in
	// place a burst leaves at most k-1 segments unacknowledged at its end and
	// the peer is not stalled by them, because the next round's first counting
	// acknowledgement covers the tail cumulatively. The one genuine stall is a
	// burst smaller than k, which is the first round after a timeout, when the
	// window is a single segment; that round is the critical path of the whole
	// recovery and must not wait on any timer. This is Linux's quickack, and
	// it is what demotes the burst-end trigger below to a safety net.
	QuickackImmediateSegmentCount int
	// How long a burst with bytes outstanding must be silent before one
	// acknowledgement is sent regardless of the spacing, for a burst that ends
	// short of k later in the phase or a peer that stops with data
	// outstanding. It must exceed the gap between segments of one burst as the
	// tunnel delivers them, which is the reliable carrier's Pack spacing
	// rather than the peer's wire spacing, since a burst crosses Transfer in
	// Packs and arrives in clumps; below that it fires mid-burst, which costs
	// one extra acknowledgement rather than being a fault. It plus the path's
	// round trip must stay well under the peer's 200 ms retransmission floor,
	// or the held acknowledgement fires the same spurious timeout it exists to
	// avoid. Zero disables it.
	//
	// It arms on the first arrival after entry, re-arms on every arrival while
	// anything is outstanding, and disarms when an acknowledgement covers
	// everything outstanding. It asks only whether the last arrival was longer
	// ago than the bound, so a flow with no measured history needs no
	// estimate.
	QuiescenceBound time.Duration
	// ReadPollTimeout time.Duration
	// WritePollTimeout time.Duration
	IdleTimeout         time.Duration
	ReadBufferByteCount int
	// Maximum payloads in a socket write or ready return callback. A bounded
	// NAT normalizes non-positive values to one and applies MemoryWriteBatchSize.
	WriteBatchSize int
	// Maximum socket-write/ready-return batch packets with MemoryBudget.
	// Eight amortizes callbacks for already-ready work without a fill delay.
	// Non-positive disables expansion beyond the configured
	// cold working set. One selects single-packet callbacks. The real
	// queue and provider workspace envelopes can lower larger requests; extra
	// queued/held roots require exact optional credit before publication.
	// Ignored without MemoryBudget, preserving the unbudgeted WriteBatchSize.
	MemoryWriteBatchSize int
	// Prepaid producer, cold queue and callback packet count with MemoryBudget.
	// Two preserves the previous cold-flow claim and fanout; non-positive
	// means one. The constructor reduces it
	// to the requested hot limit and the original single-slot byte envelope.
	// Its exact effective value is charged before a flow or packet is created.
	// Ignored without MemoryBudget; this is not a global producer cap.
	MemoryColdWriteBatchSize int
	SequenceBufferSize       int
	Mtu                      int
	// the window size is the max amount of packet data in memory for each sequence
	// `WindowSize / 2^WindowScale` must fit in uint16
	// see https://datatracker.ietf.org/doc/html/rfc1323#page-8
	WindowScale uint32
	// the minimum window size after backpressure-driven contraction
	MinWindowSize uint32
	// the initial window after the literal, unscaled SYN handshake window
	InitialWindowSize uint32
	// `MaxWindowSize` should be a power of 2 multiple of `MinWindowSize`
	MaxWindowSize uint32
	// the number of open sockets per user
	// uses an lru cleanup where new sockets over the limit close old sockets
	UserLimit int
	// the number of open sockets across all users (per address family
	// buffer), an aggregate flow state and fd ceiling for hosts with a hard
	// process memory budget. uses the same lru cleanup as `UserLimit`.
	// 0 (the default) is no limit.
	GlobalLimit int
	// EnableOrphanRst replies with a RST to a non-SYN packet that matches no
	// sequence (PROXYDRAIN1.md §3.5). Without it a source whose flow state
	// was lost here (e.g. the source client restarted with a fresh identity,
	// orphaning its provider-side flows) retransmits into silence and the
	// application hangs to its own timeout; the RST makes it reconnect
	// immediately. Rate limited by `OrphanRstPerSecond`.
	EnableOrphanRst bool
	// OrphanRstPerSecond bounds orphan RST generation per buffer (an abuse
	// valve: orphan packets are attacker-influenceable). <= 0 is unlimited.
	OrphanRstPerSecond int

	// EnableSyntheticSpeed terminates TCP flows to the benchmark ranges
	// 198.18.0.0/15 (RFC 2544) and 2001:2::/48 (RFC 5180) at an in-memory
	// synthetic speed server instead of dialing upstream (see
	// ip_synthetic_speed.go). The ranges are never publicly routable, so no
	// real destination is shadowed. Serves measurement of the tunnel path
	// itself, isolated from origin and upstream network variability. False
	// refuses those flows; they are never dialed either way.
	EnableSyntheticSpeed bool
	// FlowClosedObserver is a nil-by-default integration seam that learns of
	// each flow whose two directions have both closed, before the flow's
	// context ends. The key is that of the flow's returns
	// (RemoteUserNatProviderSettings.ReturnSendObserver). A flow that ends in
	// any other way is not reported. It must not block; a panic is recovered
	// and logged.
	FlowClosedObserver func(RemoteUserNatProviderReturnFlowKey)
	// Tests may hold a newly admitted sequence before it can consume its first
	// pooled packet. Nil is a production no-op.
	beforeSequenceRunForTest func()
	// Tests can inspect the exact admitted queue without starting an upstream
	// socket. Called on that sequence's worker before Run; nil in production.
	beforeSequenceRunWithStateForTest func(*TcpSequence)
	// Nil in production. Orders flow retirement after index lookup but before
	// final packet admission without racing a real socket or cleanup worker.
	beforeSequenceSendForTest func(*TcpSequence)
	// Tests read the upstream socket the provider proxies through, once it is
	// connected and configured: which buffers it has and what the kernel says
	// about its window are only decidable on the real socket, and the flow
	// owns it for its whole life. Called on the sequence's own goroutine, so
	// an implementation must not block. Nil is a production no-op.
	afterUpstreamConnectForTest func(*net.TCPConn)
	// Tests count the arms of a flow's idle timer once it is established.
	// Runs on the flow's send loop; nil is a production no-op.
	afterIdleTimerArmForTest func()
	// Tests hold a flow whose next chunk the ledger cannot fund at once.
	// Called on the flow's socket reader before it waits for the ledger;
	// nil is a production no-op.
	beforeChunkPacketWaitForTest func()
	// Tests hold a flow's socket reader once its next chunk's charges are
	// reserved, before it builds the chunk, or fail it there. Called on the
	// reader; nil is a production no-op.
	afterChunkReservedForTest func()

	ConnectSettings
}

type Tcp4Buffer struct {
	TcpBuffer[BufferId4]
}

func NewTcp4Buffer(ctx context.Context, receiveCallback ReceivePacketFunction,
	tcpBufferSettings *TcpBufferSettings) *Tcp4Buffer {
	return newTcp4BufferWithTransferKey(
		ctx,
		receiveTransferPacketAdapter(receiveCallback),
		tcpBufferSettings,
	)
}

// Builds the provider form without dropping the transfer lane.
func newTcp4BufferWithTransferKey(
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	tcpBufferSettings *TcpBufferSettings,
) *Tcp4Buffer {
	return &Tcp4Buffer{
		TcpBuffer: *newTcpBuffer[BufferId4](ctx, receiveCallback, tcpBufferSettings),
	}
}

func (self *Tcp4Buffer) send(source TransferPath, provideMode protocol.ProvideMode,
	tcp *parsedTcp, timeout time.Duration, ipPacket []byte) (bool, error) {
	return self.sendTransferKey(
		source,
		TransferKey{},
		provideMode,
		tcp,
		timeout,
		ipPacket,
	)
}

// Retains the reply lane separately from the TCP flow identity.
// applyPathMtuFor keys the reverse of `embedded` (a packet this NAT built
// toward the source) the way sendTransferKey keys the flow.
func (self *Tcp4Buffer) applyPathMtuFor(source TransferPath, embedded *IpPath, mtu int) bool {
	return self.applyPathMtu(NewBufferId4(
		source.LocalMask(),
		embedded.DestinationIp.To4(), embedded.DestinationPort,
		embedded.SourceIp.To4(), embedded.SourcePort,
	), mtu)
}

func (self *Tcp4Buffer) sendTransferKey(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	tcp *parsedTcp,
	timeout time.Duration,
	ipPacket []byte,
	prepaid ...*natMemoryReservation,
) (bool, error) {
	var credit *natMemoryReservation
	if len(prepaid) != 0 {
		credit = prepaid[0]
	}
	return self.sendTransferKeyWithOwner(source, transferKey, provideMode, tcp, timeout, ipPacket, credit, nil)
}

func (self *Tcp4Buffer) sendTransferKeyWithOwner(
	source TransferPath, transferKey TransferKey, provideMode protocol.ProvideMode,
	tcp *parsedTcp, timeout time.Duration, ipPacket []byte,
	credit *natMemoryReservation, terminalOwner *providerReliablePacket,
) (bool, error) {
	source = source.LocalMask()
	bufferId := NewBufferId4(
		source,
		tcp.sourceIp, int(tcp.sourcePort),
		tcp.destinationIp, int(tcp.destinationPort),
	)

	return self.tcpSendWithOwner(
		bufferId,
		source,
		transferKey,
		provideMode,
		4,
		tcp,
		timeout,
		ipPacket,
		credit,
		terminalOwner,
	)
}

type Tcp6Buffer struct {
	TcpBuffer[BufferId6]
}

func NewTcp6Buffer(ctx context.Context, receiveCallback ReceivePacketFunction,
	tcpBufferSettings *TcpBufferSettings) *Tcp6Buffer {
	return newTcp6BufferWithTransferKey(
		ctx,
		receiveTransferPacketAdapter(receiveCallback),
		tcpBufferSettings,
	)
}

// Builds the IPv6 provider form without dropping the transfer lane.
func newTcp6BufferWithTransferKey(
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	tcpBufferSettings *TcpBufferSettings,
) *Tcp6Buffer {
	return &Tcp6Buffer{
		TcpBuffer: *newTcpBuffer[BufferId6](ctx, receiveCallback, tcpBufferSettings),
	}
}

func (self *Tcp6Buffer) send(source TransferPath, provideMode protocol.ProvideMode,
	tcp *parsedTcp, timeout time.Duration, ipPacket []byte) (bool, error) {
	return self.sendTransferKey(
		source,
		TransferKey{},
		provideMode,
		tcp,
		timeout,
		ipPacket,
	)
}

// Retains the reply lane separately from the IPv6 flow identity.
// applyPathMtuFor keys the reverse of `embedded` (a packet this NAT built
// toward the source) the way sendTransferKey keys the flow.
func (self *Tcp6Buffer) applyPathMtuFor(source TransferPath, embedded *IpPath, mtu int) bool {
	return self.applyPathMtu(NewBufferId6(
		source.LocalMask(),
		embedded.DestinationIp.To16(), embedded.DestinationPort,
		embedded.SourceIp.To16(), embedded.SourcePort,
	), mtu)
}

func (self *Tcp6Buffer) sendTransferKey(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	tcp *parsedTcp,
	timeout time.Duration,
	ipPacket []byte,
	prepaid ...*natMemoryReservation,
) (bool, error) {
	var credit *natMemoryReservation
	if len(prepaid) != 0 {
		credit = prepaid[0]
	}
	return self.sendTransferKeyWithOwner(source, transferKey, provideMode, tcp, timeout, ipPacket, credit, nil)
}

func (self *Tcp6Buffer) sendTransferKeyWithOwner(
	source TransferPath, transferKey TransferKey, provideMode protocol.ProvideMode,
	tcp *parsedTcp, timeout time.Duration, ipPacket []byte,
	credit *natMemoryReservation, terminalOwner *providerReliablePacket,
) (bool, error) {
	source = source.LocalMask()
	bufferId := NewBufferId6(
		source,
		tcp.sourceIp, int(tcp.sourcePort),
		tcp.destinationIp, int(tcp.destinationPort),
	)

	return self.tcpSendWithOwner(
		bufferId,
		source,
		transferKey,
		provideMode,
		6,
		tcp,
		timeout,
		ipPacket,
		credit,
		terminalOwner,
	)
}

type TcpBuffer[BufferId comparable] struct {
	log                            Logger
	ctx                            context.Context
	receiveCallback                receiveTransferPacketFunction
	receiveTransferPacketsCallback receiveTransferPacketsBatchFunction
	tcpBufferSettings              *TcpBufferSettings
	egressRealism                  *egressRealismCounters
	flowCloseCallback              tcpFlowCloseFunction
	admissionCapacity              *receiveCapacitySignal
	// the owning nat's tcp flow counters; nil counts nothing
	flowCounters *natProtocolFlowCounters
	// the NAT's egress hook, which each new flow asks before its dial; nil
	// for a buffer built outside a NAT
	egress *localUserNatEgress

	mutex sync.Mutex
	// The local NAT closes send admission before waiting, so no Add can race
	// the terminal Wait.
	sequenceWaitGroup sync.WaitGroup

	sequences        map[BufferId]*TcpSequence
	sourceSequences  map[TransferPath]map[BufferId]*TcpSequence
	retiredSourceIds map[Id]bool

	// orphan rst rate limiting (guarded by mutex; see EnableOrphanRst)
	orphanRstWindowStart time.Time
	orphanRstWindowCount int
}

func newTcpBuffer[BufferId comparable](
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	tcpBufferSettings *TcpBufferSettings,
) *TcpBuffer[BufferId] {
	tcpBufferSettings = boundedNatTcpMemorySettings(tcpBufferSettings, tcpBufferSettings.MemoryBudget)
	return &TcpBuffer[BufferId]{
		log:               loggerOrDefault(tcpBufferSettings.Log),
		ctx:               ctx,
		receiveCallback:   receiveCallback,
		tcpBufferSettings: tcpBufferSettings,
		sequences:         map[BufferId]*TcpSequence{},
		sourceSequences:   map[TransferPath]map[BufferId]*TcpSequence{},
		retiredSourceIds:  map[Id]bool{},
	}
}

// applyPathMtu shrinks a live flow's path mtu (see applyPathMtu). false
// when no sequence holds the key.
func (self *TcpBuffer[BufferId]) applyPathMtu(bufferId BufferId, mtu int) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	sequence, ok := self.sequences[bufferId]
	if !ok {
		return false
	}
	sequence.applyPathMtu(mtu)
	return true
}

// allowOrphanRstWithLock applies the orphan rst rate limit. The caller must
// hold `mutex`.
func (self *TcpBuffer[BufferId]) allowOrphanRstWithLock() bool {
	limit := self.tcpBufferSettings.OrphanRstPerSecond
	if limit <= 0 {
		return true
	}
	now := time.Now()
	if 1*time.Second <= now.Sub(self.orphanRstWindowStart) {
		self.orphanRstWindowStart = now
		self.orphanRstWindowCount = 0
	}
	if limit <= self.orphanRstWindowCount {
		return false
	}
	self.orphanRstWindowCount += 1
	return true
}

// Whether the flow tcp belongs to holds uploads (natFlowUploads).
func (self *Tcp4Buffer) holdsUploads(source TransferPath, tcp *parsedTcp) bool {
	source = source.LocalMask()
	return self.flowHoldsUploads(NewBufferId4(
		source,
		tcp.sourceIp, int(tcp.sourcePort),
		tcp.destinationIp, int(tcp.destinationPort),
	))
}

// Whether the flow tcp belongs to holds uploads (natFlowUploads).
func (self *Tcp6Buffer) holdsUploads(source TransferPath, tcp *parsedTcp) bool {
	source = source.LocalMask()
	return self.flowHoldsUploads(NewBufferId6(
		source,
		tcp.sourceIp, int(tcp.sourcePort),
		tcp.destinationIp, int(tcp.destinationPort),
	))
}

// Whether the flow at bufferId holds uploads (natFlowUploads).
func (self *TcpBuffer[BufferId]) flowHoldsUploads(bufferId BufferId) bool {
	self.mutex.Lock()
	sequence := self.sequences[bufferId]
	self.mutex.Unlock()
	return sequence != nil && 0 < sequence.uploads.byteCount.Load()
}

func (self *TcpBuffer[BufferId]) tcpSend(
	bufferId BufferId, source TransferPath, transferKey TransferKey,
	provideMode protocol.ProvideMode, ipVersion int, tcp *parsedTcp,
	timeout time.Duration, ipPacket []byte, prepaid ...*natMemoryReservation,
) (bool, error) {
	var credit *natMemoryReservation
	if len(prepaid) != 0 {
		credit = prepaid[0]
	}
	return self.tcpSendWithOwner(bufferId, source, transferKey, provideMode, ipVersion,
		tcp, timeout, ipPacket, credit, nil)
}

// Takes the packet on successful queue or terminal-control custody. Reliable
// terminal dispositions otherwise leave its existing operation as the owner.
func (self *TcpBuffer[BufferId]) tcpSendWithOwner(
	bufferId BufferId,
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipVersion int,
	tcp *parsedTcp,
	timeout time.Duration,
	ipPacket []byte,
	credit *natMemoryReservation,
	terminalOwner *providerReliablePacket,
) (bool, error) {
	source = source.LocalMask()
	protocolOnly := protocolOnlyFrame(protocol.MessageType_IpIpPacketToProvider, true, ipPacket)
	// A new flow must already own its initiating packet. Reserve that packet
	// first so a near-full pool cannot install an idle, SYN-less generation.
	var memory natMemoryReservation
	accepted := false
	if credit != nil {
		memory = *credit
		if !protocolOnly && tcp.syn && (memory.budget != self.tcpBufferSettings.MemoryBudget ||
			memory.budget != nil && memory.bytes < natPacketMemoryByteCount(ipPacket)) {
			return false, ErrNatMemoryBudget
		}
	} else if tcp.syn && !protocolOnly {
		var admitted bool
		memory, admitted = reserveNatMemory(self.tcpBufferSettings.MemoryBudget, natPacketMemoryByteCount(ipPacket))
		if !admitted {
			self.flowCounters.packetLedgerRefused(self.tcpBufferSettings.MemoryBudget, natPacketMemoryByteCount(ipPacket))
			return false, nil
		}
	}
	// the flow's uploads once they count memory
	var flowUploads *natFlowUploads
	defer func() {
		if !accepted {
			flowUploads.release(memory.bytes)
			if credit == nil {
				memory.release()
			}
		}
	}()
	var orphanRst []byte
	var orphanSourceIp net.IP
	var orphanDestinationIp net.IP
	handledTerminalControl := false
	var connectedRaceReset uint32
	var queuedOpeningCancellation *queuedOpeningCancellation
	obsoleteGeneration := false
	initSequence := func() *TcpSequence {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.ctx.Err() != nil || self.retiredSourceIds[source.SourceId] {
			return nil
		}
		if terminalOwner != nil && !terminalOwner.alive() {
			return nil
		}

		if sequence, ok := self.sequences[bufferId]; ok {
			// a delivered flow's segments go to the host as they came, a reset
			// and a new SYN among them (ip_egress_deliver.go)
			delivering := sequence.egressFlow.delivering()
			if tcp.rst && !delivering {
				if sequence.connectedRace != nil && sequence.ctx.Err() == nil {
					connectedRaceReset = sequence.connectedRace.cancelByReset(self.ctx, terminalOwner, tcp)
					if connectedRaceReset == 0 {
						queuedOpeningCancellation = sequence.connectedRace.cancelQueuedOpening(self.ctx, terminalOwner, tcp)
					}
				}
				// drop the packet
				sequence.Cancel()
				delete(self.sequences, bufferId)
				self.flowCounters.unindexed()
				sourceSequences := self.sourceSequences[sequence.source]
				delete(sourceSequences, bufferId)
				if 0 == len(sourceSequences) {
					delete(self.sourceSequences, sequence.source)
				}
				handledTerminalControl = true
				// Return false without consuming ipPacket; the LocalUserNat
				// dispatcher owns and returns every packet a sequence does not
				// accept.
				return nil
			}
			if sequence.ctx.Err() == nil && (delivering || !tcp.syn || tcp.seq == sequence.initialSynSeq) {
				if terminalOwner != nil && !tcp.syn {
					generation := sequence.ctx.Done()
					if terminalOwner.tcpGeneration == nil {
						terminalOwner.tcpGeneration = generation
					} else if terminalOwner.tcpGeneration != generation {
						// Only a canceled bound generation can become obsolete.
						// Preserve the live successor and never feed it old bytes
						// or a reset, including on a later capacity retry.
						select {
						case <-terminalOwner.tcpGeneration:
							obsoleteGeneration = true
						default:
						}
						return nil
					}
				}
				return sequence
			}

			// A source may reuse a four-tuple before the previous sequence's
			// goroutine reaches deferred map cleanup. Retire a canceled index
			// before applying the orphan-control decision below; sending a late
			// empty ACK/FIN to that sequence would instead reject the shared
			// Transfer receive lane. A fresh SYN sent to a live old sequence is
			// rejected by its established sequence-number check, leaving the
			// replacement connection silent until timeout.
			// Keep an exact live SYN retransmission on the current generation;
			// a different initial sequence number, or a canceled generation,
			// atomically replaces it.
			self.removeSequenceWithLock(bufferId, sequence)
		}

		if !tcp.syn {
			// An orphan RST, empty ACK, or empty FIN has a local terminal
			// outcome: this flow does not exist. Applying that TCP decision
			// is not congested data admission or a failed shared Transfer
			// lane. Payload-bearing segments still have no secured owner.
			// Retired sources return above and never gain this exception.
			handledTerminalControl = tcp.rst || len(tcp.payload) == 0 && (tcp.ack || tcp.fin)
			// drop the packet; only create a new sequence on SYN.
			// Reply with a RST so the source fails fast instead of
			// retransmitting into silence (PROXYDRAIN1.md §3.5) — sent
			// outside the lock, below. Never reset a reset.
			if self.tcpBufferSettings.EnableOrphanRst && !tcp.rst && self.allowOrphanRstWithLock() {
				orphanRst = tcpRstForOrphan(ipVersion, tcp)
				// parseIpv4/parseIpv6 return views into ipPacket, which is
				// returned below before the callback runs. Preserve the path
				// independently of that pooled backing. Use one allocation for
				// both address slices.
				ipBacking := make(net.IP, len(tcp.sourceIp)+len(tcp.destinationIp))
				sourceIpByteCount := copy(ipBacking, tcp.sourceIp)
				copy(ipBacking[sourceIpByteCount:], tcp.destinationIp)
				orphanSourceIp = ipBacking[:sourceIpByteCount:sourceIpByteCount]
				orphanDestinationIp = ipBacking[sourceIpByteCount:]
			}
			if self.log.V(2).Enabled() {
				self.log.Infof("[lnr]tcp drop no syn (%s)\n", tcp.flagsString())
			}
			// As above, false means ownership stays with the dispatcher.
			return nil
		}

		// else new sequence
		// if sequence, ok := self.sequences[bufferId]; ok {
		// 	sequence.Cancel()
		// 	delete(self.sequences, bufferId)
		// 	sourceSequences := self.sourceSequences[sequence.source]
		// 	delete(sourceSequences, bufferId)
		// 	if 0 == len(sourceSequences) {
		// 		delete(self.sourceSequences, sequence.source)
		// 	}
		// }
		// a foreign flow goes before a local one when the hook takes shares
		var tcpShedFirst func(*TcpSequence) bool
		if shedFirst := self.egress.shedFirst(); shedFirst != nil {
			tcpShedFirst = func(sequence *TcpSequence) bool { return shedFirst(sequence.provideMode) }
		}
		if 0 < self.tcpBufferSettings.UserLimit {
			// limit the total connections per source to avoid blowing up the ulimit
			if sourceSequences := self.sourceSequences[source]; self.tcpBufferSettings.UserLimit <= len(sourceSequences) {
				applyLruMapLimitPreferring(sourceSequences, self.tcpBufferSettings.UserLimit-1, tcpShedFirst, func(bufferId BufferId, sequence *TcpSequence) bool {
					self.flowCounters.flowLimitEvicted()
					if self.log.V(1).Enabled() {
						self.log.Infof(
							"[lnr]tcp limit source %s->%s\n",
							source,
							net.JoinHostPort(
								sequence.destinationIp.String(),
								strconv.Itoa(int(sequence.destinationPort)),
							),
						)
					}
					self.removeSequenceWithLock(bufferId, sequence)
					return true
				})
			}
		}
		if 0 < self.tcpBufferSettings.GlobalLimit {
			// limit the total connections across all sources, an aggregate
			// flow state and fd ceiling
			if self.tcpBufferSettings.GlobalLimit <= len(self.sequences) {
				applyLruMapLimitPreferring(self.sequences, self.tcpBufferSettings.GlobalLimit-1, tcpShedFirst, func(bufferId BufferId, sequence *TcpSequence) bool {
					self.flowCounters.flowLimitEvicted()
					if self.log.V(1).Enabled() {
						self.log.Infof(
							"[lnr]tcp limit global %s->%s\n",
							sequence.source,
							net.JoinHostPort(
								sequence.destinationIp.String(),
								strconv.Itoa(int(sequence.destinationPort)),
							),
						)
					}
					self.removeSequenceWithLock(bufferId, sequence)
					return true
				})
			}
		}

		// TODO
		// limit the number of new connections per second per source
		// self.sourceLimiter[source].Limit()

		sequence := newTcpSequenceWithTransferKey(
			self.ctx,
			self.receiveCallback,
			source,
			transferKey,
			provideMode,
			ipVersion,
			tcp.sourceIp,
			tcp.sourcePort,
			tcp.destinationIp,
			tcp.destinationPort,
			tcp.seq,
			self.tcpBufferSettings,
		)
		if sequence == nil {
			// the ledger refused the flow's claim
			self.flowCounters.flowLedgerRefused(
				self.tcpBufferSettings.flowLedger(), natTcpFlowMemoryByteCount(self.tcpBufferSettings),
				self.tcpBufferSettings.flowRoom().ledgerByteCount(),
			)
			return nil
		}
		if tcp.syn && !tcp.rst && !tcp.ack && !tcp.fin && !tcp.psh && len(tcp.payload) == 0 {
			if receipt := terminalOwner.connectedRaceReceipt(); receipt != nil {
				sequence.connectedRace = &providerRaceOpening{
					source: receipt.queue.sequence.ctx.Done(), ordinal: receipt.ack.sequenceNumber, cancel: sequence.cancel,
				}
				if receipt.queuedOpeningFeedback {
					sequence.connectedRace.generation = NewId()
				}
				sequence.cancel = sequence.connectedRace.cancelNormally
			}
		}
		sequence.receiveTransferPacketsCallback = self.receiveTransferPacketsCallback
		sequence.admissionCapacity = self.admissionCapacity
		sequence.egressRealism = self.egressRealism
		sequence.flowCloseCallback = self.flowCloseCallback
		sequence.egressFlow.nat = self.egress
		sequence.egressFlow.source = newEgressSource(tcp.egressPeer)
		flowMemory := sequence.memory
		sequence.memory = natMemoryReservation{}
		self.sequences[bufferId] = sequence
		self.flowCounters.indexed()
		sourceSequences := self.sourceSequences[source]
		if sourceSequences == nil {
			sourceSequences = map[BufferId]*TcpSequence{}
			self.sourceSequences[source] = sourceSequences
		}
		sourceSequences[bufferId] = sequence
		self.sequenceWaitGroup.Add(1)
		go HandleError(func() {
			defer self.sequenceWaitGroup.Done()
			defer close(sequence.retirementDone)
			defer flowMemory.release()
			defer func() {
				sequence.Close()
				self.mutex.Lock()
				defer self.mutex.Unlock()
				// clean up
				if sequence == self.sequences[bufferId] {
					delete(self.sequences, bufferId)
					self.flowCounters.unindexed()
					sourceSequences := self.sourceSequences[sequence.source]
					delete(sourceSequences, bufferId)
					if 0 == len(sourceSequences) {
						delete(self.sourceSequences, sequence.source)
					}
				}
			}()
			if self.tcpBufferSettings.beforeSequenceRunWithStateForTest != nil {
				self.tcpBufferSettings.beforeSequenceRunWithStateForTest(sequence)
			}
			sequence.Run()
		})
		return sequence
	}
	finishNoSequence := func() (bool, error) {
		if connectedRaceReset != 0 || queuedOpeningCancellation != nil {
			receipt := terminalOwner.connectedRaceReceipt()
			receipt.queue.mutex.Lock()
			receipt.ack.connectedRaceReset = connectedRaceReset
			receipt.ack.setQueuedOpeningCancellation(queuedOpeningCancellation)
			receipt.queue.mutex.Unlock()
		}
		if obsoleteGeneration {
			return false, errReliableIngressObsoleteFlow
		}
		if orphanRst != nil {
			path := &IpPath{
				Version:         ipVersion,
				Protocol:        IpProtocolTcp,
				SourceIp:        orphanSourceIp,
				SourcePort:      int(tcp.sourcePort),
				DestinationIp:   orphanDestinationIp,
				DestinationPort: int(tcp.destinationPort),
			}
			if terminalOwner != nil && credit != nil && len(tcp.payload) != 0 && !handledTerminalControl {
				// A payload orphan has no TCP data owner. Its explicit reset
				// owns the receipt until ACK or a regenerable capacity refusal;
				// the ordinary borrowed callback cannot report either outcome.
				defer MessagePoolReturn(orphanRst)
				terminalOwner.sendTerminalReset(path, orphanRst)
				return false, errReliableIngressResetPending
			}
			// The shared local-NAT shard owns this synthesized control, so its
			// callback must retain a nonblocking recovery contract.
			self.receiveCallback(
				source,
				transferKey,
				provideMode,
				receiveRecoveryModeRegenerableControl,
				path,
				orphanRst,
			)
			MessagePoolReturn(orphanRst)
		}
		if credit != nil && handledTerminalControl {
			// Secure only the already-applied local terminal-control action,
			// never application bytes or delivery of the regenerable reset
			// reply. Reset disable/rate-limit policy remains independent.
			// This exact control no longer needs downstream packet ownership;
			// consuming it must not strand another flow on this Transfer lane.
			MessagePoolReturn(ipPacket)
			credit.release()
			return true, nil
		}
		// sequence does not exist and not a syn packet, drop
		if credit != nil && !tcp.syn {
			// A deliberate orphan/reset is terminal, not queue pressure.
			// No final TCP owner was secured; do not park an impossible retry.
			return false, errReliableIngressNoFlow
		}
		return false, nil
	}
	sequence := initSequence()
	if sequence == nil {
		return finishNoSequence()
	}

	if before := self.tcpBufferSettings.beforeSequenceSendForTest; before != nil {
		before(sequence)
	}
	recheckRetirement := credit != nil && !tcp.syn &&
		(len(tcp.payload) == 0 && (tcp.ack || tcp.fin || tcp.rst) ||
			len(tcp.payload) != 0 && terminalOwner != nil)
	if recheckRetirement && sequence.ctx.Err() != nil {
		// A canceled pure ACK cannot apply inline, and its prepaid control
		// credit is intentionally not data-queue credit. Resolve retirement
		// before that unrelated budget check can reject the shared lane.
		sequence = initSequence()
		if sequence == nil {
			return finishNoSequence()
		}
	}

	// An established pure ACK has no sequence-space ordering dependency. Apply
	// its monotonic acknowledgement/window update directly so a download does
	// not allocate and schedule one TcpSendItem for every browser ACK. The
	// sequence method returns false until the SYN has initialized the flow, in
	// which case the ordinary queue preserves handshake order. A delivered
	// flow's ACK is the host's to read, so it takes the queue too.
	if tcp.ack && !tcp.syn && !tcp.fin && !tcp.rst && len(tcp.payload) == 0 &&
		!sequence.egressFlow.delivering() &&
		sequence.applyEstablishedPureAck(source, transferKey, tcp, ipPacket) {
		if credit != nil {
			credit.release()
		}
		return true, nil
	}
	if !protocolOnly && credit != nil && (memory.budget != self.tcpBufferSettings.MemoryBudget ||
		memory.budget != nil && memory.bytes < natPacketMemoryByteCount(ipPacket)) {
		if recheckRetirement && sequence.ctx.Err() != nil && initSequence() == nil {
			return finishNoSequence()
		}
		return false, ErrNatMemoryBudget
	}

	// held until the upstream takes it: a flow's first upload may take the
	// ledger's last room, a later one leaves it a return chunk (natFlowUploads)
	if !tcp.syn && credit == nil && !protocolOnly {
		var admitted bool
		memory, admitted = sequence.uploads.reserve(self.tcpBufferSettings.MemoryBudget, natPacketMemoryByteCount(ipPacket), self.tcpBufferSettings.Mtu)
		if !admitted {
			self.flowCounters.packetLedgerRefused(self.tcpBufferSettings.MemoryBudget, natPacketMemoryByteCount(ipPacket))
			return false, nil
		}
		flowUploads = &sequence.uploads
	} else if !protocolOnly && memory.budget != nil {
		// a SYN's charge, taken before its flow was known, or a provider's
		// packet credit
		if !sequence.uploads.hold(memory, self.tcpBufferSettings.Mtu) {
			if credit != nil {
				return false, errNatUploadReturnChunk
			}
			self.flowCounters.packetLedgerRefused(memory.budget, memory.bytes)
			return false, nil
		}
		flowUploads = &sequence.uploads
	}
	sendItem := &TcpSendItem{
		memory:      memory,
		flowUploads: flowUploads,
		source:      source,
		transferKey: transferKey,
		provideMode: provideMode,
		tcp:         *tcp,
		ipPacket:    ipPacket,
	}
	// a flow reads its peer once, when it opens; a queued segment keeps none
	sendItem.tcp.egressPeer = nil
	var err error
	var full bool
	accepted, full, err = sequence.sendReportingFull(sendItem, timeout)
	if !accepted && recheckRetirement && sequence.ctx.Err() != nil {
		// Retirement can race the lookup above. Recheck the map and source
		// authority before applying the same missing-owner reset decision.
		// A live replacement may receive one empty control attempt, but
		// application bytes must never cross into another TCP generation.
		replacement := initSequence()
		if replacement == nil {
			return finishNoSequence()
		}
		if len(tcp.payload) == 0 {
			accepted, err = replacement.send(sendItem, 0)
		} else {
			// Even a concurrent cancel after a capacity refusal must end this
			// attempt; retrying later could feed these bytes to the successor.
			return false, errReliableIngressNoFlow
		}
	}
	if !accepted && full && credit == nil {
		// dropped: the caller returns the packet, and the source's TCP resends
		// it. A prepaid caller keeps its packet and retries.
		self.flowCounters.flowQueueFullDropped()
	}
	if accepted && credit != nil {
		*credit = natMemoryReservation{}
	}
	if accepted && tcp.syn && terminalOwner != nil {
		terminalOwner.publishQueuedOpeningOwned(sequence)
	}
	return accepted, err
}

// Completion means every admitted TCP sequence and its child workers has
// released all packet ownership. The caller has already stopped dispatch.
func (self *TcpBuffer[BufferId]) waitForLifecycle() {
	self.sequenceWaitGroup.Wait()
}

// removeSequenceWithLock is the TCP counterpart of the UDP helper above.
// Eager index removal keeps the cap exact even when canceled sequence
// goroutines have not reached their deferred cleanup yet. The caller holds
// mutex.
func (self *TcpBuffer[BufferId]) removeSequenceWithLock(bufferId BufferId, sequence *TcpSequence) {
	if self.sequences[bufferId] != sequence {
		return
	}
	delete(self.sequences, bufferId)
	self.flowCounters.unindexed()
	sourceSequences := self.sourceSequences[sequence.source]
	delete(sourceSequences, bufferId)
	if len(sourceSequences) == 0 {
		delete(self.sourceSequences, sequence.source)
	}
	sequence.Cancel()
}

// Applies one exact provider-source tombstone and cancels matching TCP flow
// ownership without disturbing sibling sources.
func (self *TcpBuffer[BufferId]) setSourceRetired(
	sourceId Id,
	retired bool,
) (doneChannels []<-chan struct{}) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if !retired {
		delete(self.retiredSourceIds, sourceId)
		return nil
	}
	self.retiredSourceIds[sourceId] = true
	for source, sourceSequences := range self.sourceSequences {
		if source.SourceId != sourceId {
			continue
		}
		for bufferId, sequence := range sourceSequences {
			doneChannels = append(doneChannels, sequence.retirementDone)
			self.removeSequenceWithLock(bufferId, sequence)
		}
	}
	return doneChannels
}

// tcpRstForOrphan builds the RFC 793 reset for a segment that matched no
// sequence, addressed back to the segment's source: with ACK set the reset
// carries seq = segment.ack and no ack flag; otherwise seq 0 and
// ack = segment.seq + payload length (+1 each for syn/fin), with RST|ACK.
func tcpRstForOrphan(ipVersion int, tcp *parsedTcp) []byte {
	var ipHeaderByteCount int
	switch ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	default:
		return nil
	}

	packet := MessagePoolGet(ipHeaderByteCount + TcpHeaderSizeWithoutExtensions)
	switch ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocolNumberTcp, tcp.destinationIp, tcp.sourceIp)
	case 6:
		writeIpv6Header(packet, ipProtocolNumberTcp, tcp.destinationIp, tcp.sourceIp)
	}

	t := packet[ipHeaderByteCount:]
	binary.BigEndian.PutUint16(t[0:2], tcp.destinationPort)
	binary.BigEndian.PutUint16(t[2:4], tcp.sourcePort)
	var seq uint32
	var ackNumber uint32
	flags := byte(tcpFlagRst)
	if tcp.ack {
		seq = tcp.ackNumber
	} else {
		ackNumber = tcp.seq + uint32(len(tcp.payload))
		if tcp.syn {
			ackNumber += 1
		}
		if tcp.fin {
			ackNumber += 1
		}
		flags |= tcpFlagAck
	}
	binary.BigEndian.PutUint32(t[4:8], seq)
	binary.BigEndian.PutUint32(t[8:12], ackNumber)
	// data offset, no options
	t[12] = byte(TcpHeaderSizeWithoutExtensions/4) << 4
	t[13] = flags
	// window
	t[14] = 0
	t[15] = 0
	// checksum, set below
	t[16] = 0
	t[17] = 0
	// urgent
	t[18] = 0
	t[19] = 0
	binary.BigEndian.PutUint16(t[16:18], transportChecksum(ipProtocolNumberTcp, tcp.destinationIp, tcp.sourceIp, t))
	return packet
}

// One direction's deadline on a flow's socket, owned by the one goroutine (or
// lock holder) that does that direction's I/O. It is lazy: an operation
// installs a new deadline only when less than half the timeout remains on the
// installed one, so a busy flow sets it, a runtime timer modify, about twice
// per timeout rather than on every read or write. A deadline that fires before
// a full timeout has passed since the operation began is not a stall: retry
// installs that exact bound and the operation goes on, so a stall still ends a
// full timeout after the operation began, as a deadline set for each operation
// did.
type ioDeadline struct {
	timeout     time.Duration
	setDeadline func(time.Time) error
	// installed on the socket; zero before the first operation and after a
	// failed install
	deadline time.Time
	// called when the socket has taken a part of a write that goes on; nil for
	// none
	progress func()
}

func newIoDeadline(timeout time.Duration, setDeadline func(time.Time) error) *ioDeadline {
	return &ioDeadline{
		timeout:     timeout,
		setDeadline: setDeadline,
	}
}

// Begins an operation now, installing a full deadline when less than half the
// timeout remains on the installed one. Returns the operation's start.
func (self *ioDeadline) begin() (time.Time, error) {
	now := time.Now()
	if self.deadline.Sub(now) < self.timeout/2 {
		return now, self.install(now.Add(self.timeout))
	}
	return now, nil
}

// Begins a fresh attempt now with a full deadline, after progress.
func (self *ioDeadline) restart() (time.Time, error) {
	now := time.Now()
	return now, self.install(now.Add(self.timeout))
}

// Whether err is the expiry of a socket's deadline. The system giving up on the
// connection reads as a timeout too, and is not: the next read of that socket
// returns EOF, as if the peer had closed in order.
func isDeadlineExpiry(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout() && !errors.Is(err, syscall.ETIMEDOUT)
}

// Reports whether an operation that began at start and failed with err should
// try again, having installed the full bound start+timeout: err is a deadline
// expiry, and the deadline that expired was earlier than that bound. Any other
// failure, and an expiry at the full bound, is the operation's result.
func (self *ioDeadline) retry(start time.Time, err error) bool {
	if !isDeadlineExpiry(err) {
		return false
	}
	bound := start.Add(self.timeout)
	if !self.deadline.Before(bound) {
		return false
	}
	return self.install(bound) == nil
}

func (self *ioDeadline) install(deadline time.Time) error {
	if err := self.setDeadline(deadline); err != nil {
		self.deadline = time.Time{}
		return err
	}
	self.deadline = deadline
	return nil
}

// Writes to an upstream socket, bounding ZERO-PROGRESS time rather than total
// time: the deadline re-arms whenever a write advances, so a peer applying
// ordinary flow control (accepting data steadily but slowly) is not failed,
// while a peer that accepts nothing for a full timeout from the start of the
// write still is.
//
// A single deadline for the whole batch killed alive flows under sustained
// bulk transfer: the return path's acks stall behind saturated tunnel queues
// long enough that the upstream socket drains slower than one batch, and the
// partial write at the deadline tore the sequence down (observed as mid-stream
// resets in the full-stack tcp test).
func (self *ioDeadline) writeWithProgress(socket net.Conn, buffers net.Buffers) (int64, error) {
	n := int64(0)
	start, err := self.begin()
	if err != nil {
		return n, err
	}
	for {
		wn, err := buffers.WriteTo(socket)
		n += wn
		if err == nil {
			return n, nil
		}
		if 0 < wn && isDeadlineExpiry(err) {
			// progress inside this deadline window: the peer is alive and
			// draining, so give the remainder a fresh window
			if self.progress != nil {
				self.progress()
			}
			if start, err = self.restart(); err != nil {
				return n, err
			}
			continue
		}
		if wn == 0 && self.retry(start, err) {
			continue
		}
		return n, err
	}
}

// Describes the exact non-forwarding decision for one crossover segment.
type tcpReorderDisposition int

const (
	tcpReorderDispositionRetained tcpReorderDisposition = iota
	tcpReorderDispositionRejected
	tcpReorderDispositionStale
)

// Which rule asked for an acknowledgement in steady state (THROUGHPUTFIX
// §45.2). The half-window rule keys on the window rung; the cadence does not,
// which is the whole point of it. §26's recovery phase has its own signals and
// its own rows, and is not reported here.
type tcpAckClock int

const (
	tcpAckClockHalfWindow tcpAckClock = iota
	tcpAckClockSteadyCadence
)

// TcpSequence owns one user-NAT TCP flow and its bounded crossover reorder state.
type TcpSequence struct {
	memory natMemoryReservation
	// the packets its upstream has yet to take
	uploads natFlowUploads
	ctx     context.Context
	cancel  context.CancelFunc
	log     Logger
	// Closed by the owning buffer only after Run has joined child workers and
	// drained every queued packet.
	retirementDone chan struct{}

	receiveCallback                receiveTransferPacketFunction
	receiveTransferPacketsCallback receiveTransferPacketsBatchFunction

	tcpBufferSettings *TcpBufferSettings
	egressRealism     *egressRealismCounters
	egressTarget      providerEgressTarget
	egressFlow        egressFlowState

	// Guarded by the connection mutex. Chunk copies survive Transfer delivery
	// until the source's inner cumulative TCP acknowledgement releases them.
	returnChunks            []tcpReturnChunk
	returnHead              int
	returnByteCount         ByteCount
	returnMetadataByteCount ByteCount
	returnDuplicateAcks     int
	returnAttempts          int
	returnProgressTime      time.Time
	// Recovery keeps the original flight's frontier fixed. A partial ACK
	// permits one next replay; newly issued bytes retain their normal timer.
	returnRecoveryEnd    uint32
	returnRecoveryActive bool
	returnRecoveryReady  bool
	returnPersistPending bool
	// A validated zero-to-positive window update permits one oldest replay.
	// This flag uses the remaining byte before returnWake, without a new queue.
	returnReopenPending bool
	returnWake          chan struct{}
	returnCapacity      chan struct{}

	sendMutex         sync.Mutex
	sendItems         chan *TcpSendItem
	admissionCapacity *receiveCapacitySignal
	// Lazily allocated only when the bounded send queue actually blocks.
	// sendMutex serializes Reset/Stop.
	sendTimer *time.Timer
	// Pure return-path ACKs can update an established flow without occupying
	// the sequence-space data queue. The condition remains shared with the
	// socket reader so a direct window update wakes a blocked download. Some
	// focused tests build TcpSequence values directly, hence lazy initialization.
	receiveAckCondOnce sync.Once
	receiveAckCond     *sync.Cond
	established        bool // guarded by ConnectionState.mutex
	// The flow closed its upstream (closeUpstream in Run), whose reader then
	// ends with a reset to the source. Set under ConnectionState.mutex.
	upstreamClosed atomic.Bool
	// When the quiet that a keepalive must follow began (monotonicNanos):
	// the last answered keepalive, or the source's last segment of a single
	// sequence number. Zero before either. Guarded by ConnectionState.mutex.
	keepAliveQuietNanos int64

	idleCondition *IdleCondition
	transferState transferState
	// immutable generation identity used to distinguish a retransmitted SYN
	// from four-tuple reuse while the previous flow is still being reaped
	initialSynSeq uint32
	connectedRace *providerRaceOpening
	// handshakeAcked records that the source acknowledged the synthesized
	// SYN-ACK. Until then an identical SYN is a handshake retransmission and
	// must receive SYN-ACK again, not the pure ACK used for a stale SYN on an
	// established connection. Guarded by ConnectionState.mutex.
	handshakeAcked bool
	// Valid ACK headers keep their raw advertised window separately from the
	// greatest accepted right edge. Window progress is not duplicate evidence.
	// Guarded by ConnectionState.mutex.
	returnAckWindowSeen bool
	returnAckWindow     uint16
	flowCloseOnce       sync.Once
	// Called once after Run and its child workers release the socket lifecycle.
	flowCloseCallback tcpFlowCloseFunction

	// Tests observe exact reorder decisions without using negative socket-read
	// timeouts. The callback must not block; nil is a production no-op.
	afterReorderDispositionForTest func(tcpReorderDisposition)
	// Tests observe which steady-state rule asked for an acknowledgement
	// (THROUGHPUTFIX §45.2). Called from the send loop under the connection
	// mutex, where the decision is made. The decision is what a cadence row
	// has to count: the acknowledgement it leads to is built on another
	// goroutine, and signals coalesce in a one-deep channel, so the
	// acknowledgements that leave are not a count of the decisions taken. The
	// callback must not block; nil is a production no-op.
	afterAckClockForTest func(tcpAckClock)
	// Tests may hold a pool-owned pure acknowledgement after construction to force
	// cancellation at its ownership boundary. Nil is a production no-op.
	afterPureAckBuildForTest func([]byte)
	// Counts the acknowledgement goroutine's timer wakes, so a row can show
	// the burst-end trigger wakes on the quiescence cadence rather than per
	// arrival (THROUGHPUTFIX §26.10). Nil is a production no-op.
	afterAckWaitWakeForTest func()
	// Counts the return recovery goroutine's wakes from its wait. Set before
	// the goroutine starts; nil is a production no-op.
	afterReturnRecoveryWakeForTest func()
	// Tests join the pure-acknowledgement worker before inspecting ownership. Nil is a
	// production no-op.
	afterPureAckWorkerStopForTest func()
	// Tests can hold the upload producer while the socket writer enters its
	// terminal drain. Nil callbacks do not change production scheduling.
	beforeWritePayloadPublishForTest func([]byte)
	beforeWritePayloadDrainForTest   func()
	// Tests observe the exact Run boundary immediately before all child workers
	// are joined. Nil is a production no-op.
	beforeChildWorkersWaitForTest func()
	// Tests may hold Run before its first queued owner is consumed. Nil is a
	// production no-op.
	beforeRunForTest func()
	ConnectionState
}

func NewTcpSequence(ctx context.Context, receiveCallback ReceivePacketFunction,
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipVersion int,
	sourceIp net.IP, sourcePort uint16,
	destinationIp net.IP, destinationPort uint16,
	initialSynSeq uint32,
	tcpBufferSettings *TcpBufferSettings) *TcpSequence {
	return newTcpSequenceWithTransferKey(
		ctx,
		receiveTransferPacketAdapter(receiveCallback),
		source,
		TransferKey{},
		provideMode,
		ipVersion,
		sourceIp,
		sourcePort,
		destinationIp,
		destinationPort,
		initialSynSeq,
		tcpBufferSettings,
	)
}

// Builds one connection while separating its reply lane from its socket
// identity.
func newTcpSequenceWithTransferKey(
	ctx context.Context,
	receiveCallback receiveTransferPacketFunction,
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipVersion int,
	sourceIp net.IP,
	sourcePort uint16,
	destinationIp net.IP,
	destinationPort uint16,
	initialSynSeq uint32,
	tcpBufferSettings *TcpBufferSettings,
) *TcpSequence {
	tcpBufferSettings = boundedNatTcpMemorySettings(tcpBufferSettings, tcpBufferSettings.MemoryBudget)
	// the flow's lifetime claim, leaving the flows' progress room free
	// (reserveNatFlowMemory); the packets it returns are charged as it
	// builds them
	memory, admitted := reserveNatFlowMemory(tcpBufferSettings.flowLedger(), natTcpFlowMemoryByteCount(tcpBufferSettings), tcpBufferSettings.flowRoom())
	if !admitted {
		return nil
	}
	sourceIp = slices.Clone(sourceIp)
	destinationIp = slices.Clone(destinationIp)
	source = source.LocalMask()
	cancelCtx, cancel := context.WithCancel(ctx)

	initialWindowSize := tcpBufferSettings.InitialWindowSize
	if initialWindowSize == 0 {
		initialWindowSize = tcpBufferSettings.MinWindowSize
	}
	initialWindowSize = min(
		max(initialWindowSize, tcpBufferSettings.MinWindowSize),
		tcpBufferSettings.MaxWindowSize,
	)
	timestampOffset := newTcpTimestampOffset()

	sequence := &TcpSequence{
		memory:            memory,
		ctx:               cancelCtx,
		cancel:            cancel,
		log:               loggerOrDefault(tcpBufferSettings.Log),
		retirementDone:    make(chan struct{}),
		returnWake:        make(chan struct{}, 1),
		returnCapacity:    make(chan struct{}, 1),
		receiveCallback:   receiveCallback,
		tcpBufferSettings: tcpBufferSettings,
		sendItems:         make(chan *TcpSendItem, tcpBufferSettings.SequenceBufferSize),
		idleCondition:     NewIdleCondition(),
		transferState:     newTransferState(source, transferKey),
		initialSynSeq:     initialSynSeq,
		beforeRunForTest:  tcpBufferSettings.beforeSequenceRunForTest,
		ConnectionState: ConnectionState{
			source:          source,
			provideMode:     provideMode,
			ipVersion:       ipVersion,
			sourceIp:        sourceIp,
			sourcePort:      sourcePort,
			destinationIp:   destinationIp,
			destinationPort: destinationPort,
			// prime the cached ip path before the sequence goroutines start
			// (see IpPath)
			ipPath: &IpPath{
				Version:                 ipVersion,
				Protocol:                IpProtocolTcp,
				SourceIp:                sourceIp,
				SourcePort:              int(sourcePort),
				DestinationIp:           destinationIp,
				DestinationPort:         int(destinationPort),
				tcpReturnContext:        cancelCtx,
				tcpReturnBatchWorkspace: newTcpReturnBatchWorkspace(cancelCtx, tcpBufferSettings),
			},
			// The SYN advertises the protocol's literal 16-bit ceiling. The first
			// post-handshake ACK can immediately advertise this larger scaled
			// warmup window instead of spending several RTTs doubling from 64 KiB.
			enableWindowScale: false,
			windowSize:        initialWindowSize,
			windowScale:       0,
			timestampOffset:   timestampOffset,
		},
	}
	sequence.UpdateLastActivityTime()
	return sequence
}

func (self *TcpSequence) send(sendItem *TcpSendItem, timeout time.Duration) (bool, error) {
	accepted, _, err := self.sendReportingFull(sendItem, timeout)
	return accepted, err
}

// As send, and whether a refusal was the queue still full at the timeout (at
// once for zero), which leaves sendItem with its caller.
func (self *TcpSequence) sendReportingFull(sendItem *TcpSendItem, timeout time.Duration) (accepted bool, full bool, err error) {
	self.sendMutex.Lock()
	defer self.sendMutex.Unlock()
	sendItem.admissionCapacity = self.admissionCapacity

	select {
	case <-self.ctx.Done():
		return false, false, errors.New("Done.")
	default:
	}
	self.transferState.update(sendItem.source, sendItem.transferKey)

	if !self.idleCondition.UpdateOpen() {
		return false, false, nil
	}
	defer self.idleCondition.UpdateClose()

	select {
	case <-self.ctx.Done():
		return false, false, errors.New("Done.")
	default:
	}

	// fast path without arming a timer
	select {
	case self.sendItems <- sendItem:
		return true, false, nil
	default:
	}

	if timeout < 0 {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		case self.sendItems <- sendItem:
			return true, false, nil
		}
	} else if timeout == 0 {
		select {
		case <-self.ctx.Done():
			return false, false, errors.New("Done.")
		case self.sendItems <- sendItem:
			return true, false, nil
		default:
			return false, true, nil
		}
	} else {
		timeoutChan := resetOrCreateTimer(&self.sendTimer, timeout)
		select {
		case <-self.ctx.Done():
			self.sendTimer.Stop()
			return false, false, errors.New("Done.")
		case self.sendItems <- sendItem:
			self.sendTimer.Stop()
			return true, false, nil
		case <-timeoutChan:
			return false, true, nil
		}
	}
}

func (self *TcpSequence) receiveAckCondition() *sync.Cond {
	self.receiveAckCondOnce.Do(func() {
		self.receiveAckCond = sync.NewCond(&self.mutex)
	})
	return self.receiveAckCond
}

// applyEstablishedPureAck applies the independent ACK/window half of a TCP
// packet directly after the flow handshake. Pure ACKs consume no TCP sequence
// space, and applySendAckWithLock already preserves the greatest advertised
// window edge, so making them wait behind upload data only adds allocation and
// scheduler latency. Packets that arrive before initializeSynWithLock, carry
// payload, or change connection state retain the ordered sendItems path.
//
// A keepalive is answered: RFC 9293 3.10.7.4 acknowledges a segment outside
// the window, and the source gives up a connection whose keepalives go
// unanswered. An acknowledgement that the source's last segment overtook is
// not one (KeepAliveAnswerInterval).
//
// A true result transfers and returns ipPacket ownership. False leaves it with
// the caller, which must use the ordinary sequence queue or reject it.
func (self *TcpSequence) applyEstablishedPureAck(
	source TransferPath,
	transferKey TransferKey,
	tcp *parsedTcp,
	ipPacket []byte,
) bool {
	applied, keepAliveAck := self.applyEstablishedPureAckForAnswer(source, transferKey, tcp, ipPacket)
	if keepAliveAck != nil {
		// The caller is the shared local-NAT shard, so the answer must not
		// block it. One that is lost is asked for again.
		self.receivePacket(keepAliveAck, receiveRecoveryModeRegenerableControl)
	}
	return applied
}

// applyEstablishedPureAck without the answer to a keepalive, which it returns
// for the caller to send with no lock held.
func (self *TcpSequence) applyEstablishedPureAckForAnswer(
	source TransferPath,
	transferKey TransferKey,
	tcp *parsedTcp,
	ipPacket []byte,
) (applied bool, keepAliveAck []byte) {
	self.sendMutex.Lock()
	defer self.sendMutex.Unlock()

	select {
	case <-self.ctx.Done():
		return false, nil
	default:
	}

	self.mutex.Lock()
	if !self.established {
		self.mutex.Unlock()
		return false, nil
	}
	self.mutex.Unlock()

	self.transferState.update(source, transferKey)
	if !self.idleCondition.UpdateOpen() {
		return false, nil
	}
	defer self.idleCondition.UpdateClose()

	self.mutex.Lock()
	self.updateTimestampRecentWithLock(tcp)
	if self.applySendAckWithLock(tcp) {
		self.receiveAckCondition().Broadcast()
	}
	if tcp.seq == self.sendSeq-1 {
		// A keepalive repeats the last sequence number the source had
		// acknowledged. No other empty segment is answered: a source that
		// uploads sends acknowledgements a little behind its data all the
		// time, and duplicates of ours would read to it as loss. Behind a
		// segment of one sequence number they end here too, but at once and
		// not after a quiet.
		nowNanos := monotonicNanos()
		if self.keepAliveQuietNanos == 0 ||
			self.tcpBufferSettings.KeepAliveAnswerInterval <= time.Duration(nowNanos-self.keepAliveQuietNanos) {
			self.keepAliveQuietNanos = nowNanos
			var err error
			keepAliveAck, err = self.PureAck()
			if err != nil {
				self.log.Infof("[r]keepalive ack err = %s\n", err)
			}
		}
	}
	self.mutex.Unlock()

	MessagePoolReturn(ipPacket)
	return true, keepAliveAck
}

// initializeSynWithLock establishes sequence and window state from the first
// SYN. The sequence mutex must be held.
func (self *TcpSequence) initializeSynWithLock(tcp *parsedTcp) {
	self.egressTarget = newProviderEgressTarget(
		self.tcpBufferSettings.EgressTtlMode, tcp.ttl, ipProtocolNumberTcp, self.egressRealism,
	)
	// SYN and FIN consume one sequence number.
	self.sendSeq = tcp.seq + 1
	// The synthetic return sequence may start at the sender's sequence because
	// there is no transport-security boundary between the two sides.
	self.receiveSeq = tcp.seq
	self.receiveSeqAck = tcp.seq

	parseTcpOptions(tcp)
	self.enableWindowScale = tcp.enableWindowScale
	self.receiveWindowScale = tcp.windowScale
	self.enableTimestamp = tcp.enableTimestamp
	self.timestampRecent = tcp.timestampValue
	self.peerMss = tcpDefaultIpv4Mss
	if self.ipVersion == 6 {
		self.peerMss = tcpDefaultIpv6Mss
	}
	if tcp.enableMss {
		self.peerMss = tcp.mss
	}
	// RFC 7323 applies the negotiated scale only after the handshake. The
	// Window field in a SYN is always the literal, unscaled value.
	self.receiveWindowSize = uint32(tcp.windowSize)
	self.receiveWindowEnd = self.receiveSeqAck + self.receiveWindowSize
	self.receiveWindowEndSet = true
	self.returnAckWindowSeen = false
	self.returnAckWindow = 0
	self.established = true
	if self.enableWindowScale {
		bits := math.Log2(float64(self.tcpBufferSettings.MaxWindowSize) / float64(math.MaxUint16))
		if 0 <= bits {
			self.windowScale = uint32(math.Ceil(bits))
		} else {
			self.windowScale = 0
		}
	} else {
		self.windowScale = 0
	}
}

// Delivers one packet with its explicit recovery owner and current reply key.
//
// Takes the packet: it is returned here after the callback, so a caller must
// not return it and must not use it afterwards.
func (self *TcpSequence) receivePacket(packet []byte, recoveryMode receiveRecoveryMode) {
	source, transferKey := self.transferState.get()
	self.receiveCallback(
		source,
		transferKey,
		self.provideMode,
		recoveryMode,
		self.IpPath(),
		packet,
	)
	MessagePoolReturn(packet)
}

// Delivers a drained batch with one stable reply-key and recovery snapshot.
//
// Takes every packet in the batch, as receivePacket takes one: they are
// returned here after the callback, so a caller must not return them and must
// not use them afterwards.
func (self *TcpSequence) receiveBatch(packets [][]byte, recoveryMode receiveRecoveryMode) {
	source, transferKey := self.transferState.get()
	if self.receiveTransferPacketsCallback != nil &&
		self.receiveTransferPacketsCallback(
			source,
			transferKey,
			self.provideMode,
			recoveryMode,
			self.IpPath(),
			packets,
		) {
		for _, packet := range packets {
			MessagePoolReturn(packet)
		}
		return
	}
	for _, packet := range packets {
		self.receivePacket(packet, recoveryMode)
	}
}

// How long the reader waits at EOF for a write that is under way.
const tcpWriteErrorTimeout = 100 * time.Millisecond

func (self *TcpSequence) Run() {
	defer self.memory.release()
	var readPackets *tcpReturnReadQueue
	var childWorkers sync.WaitGroup
	defer func() {
		if self.beforeChildWorkersWaitForTest != nil {
			self.beforeChildWorkersWaitForTest()
		}
		childWorkers.Wait()
		readPackets.releaseAfterJoin()
		self.releaseReturnChunks()
	}()
	defer func() {
		self.cancel()

		func() {
			self.sendMutex.Lock()
			defer self.sendMutex.Unlock()
			close(self.sendItems)
		}()

		// drain the channel
		func() {
			for {
				select {
				case sendItem, ok := <-self.sendItems:
					if !ok {
						return
					}
					sendItem.release()
				default:
					return
				}
			}
		}()
	}()
	if self.beforeRunForTest != nil {
		self.beforeRunForTest()
	}
	runChildWorker := func(run func()) {
		childWorkers.Add(1)
		go HandleError(func() {
			defer childWorkers.Done()
			run()
		}, self.cancel)
	}

	// One timer serves the initial SYN wait and the steady-state idle wait.
	// The send loop wakes per segment, so time.After here previously allocated
	// a timer per packet even when the send channel was immediately ready.
	idleTimer := time.NewTimer(0)
	defer idleTimer.Stop()

	// f, _ := tcpConn.File()
	// fd := SocketHandle(f.Fd())
	// syscall.SetsockoptInt(fd, syscall.IPPROTO_IP, syscall.IP_MTU, self.tcpBufferSettings.Mtu)

	var packet []byte
	var packetErr error
	// the SYN itself, kept until the hook has decided, since a delivered flow
	// writes it to the host as it came (ip_egress_deliver.go)
	var synItem *TcpSendItem
	for syn := false; !syn; {
		checkpointId := self.idleCondition.Checkpoint()
		idleTimer.Reset(self.tcpBufferSettings.ConnectTimeout)
		select {
		case <-self.ctx.Done():
			idleTimer.Stop()
			return
		case sendItem := <-self.sendItems:
			idleTimer.Stop()
			self.admissionCapacity.notify()
			if self.log.V(2).Enabled() {
				self.log.Infof("[init]send(%d)\n", len(sendItem.tcp.payload))
			}
			// the first packet must be a syn
			if sendItem.tcp.syn {
				self.log.V(2).Infof("[init]SYN\n")

				func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()

					self.initializeSynWithLock(&sendItem.tcp)
					if self.log.V(2).Enabled() {
						self.log.Infof("[init]window=%d/%d, receive=%d/%d\n", self.windowSize, self.windowScale, self.receiveWindowSize, self.receiveWindowScale)
					}

					packet, packetErr = self.SynAck(self.tcpBufferSettings.Mtu)
					self.receiveSeq += 1
				}()

				syn = true
				synItem = sendItem
			} else {
				// an ACK here could be for a previous FIN
				if self.log.V(2).Enabled() {
					self.log.Infof("[init]waiting for SYN (%s)\n", sendItem.tcp.flagsString())
				}
			}
			if sendItem != synItem {
				sendItem.release()
			}
		case <-idleTimer.C:
			if self.idleCondition.Close(checkpointId) {
				// close the sequence
				self.log.V(2).Infof("[init]connect timeout\n")
				return
			}
			// else there pending updates
		}
	}

	if packetErr != nil {
		synItem.release()
		return
	}

	// connect to upstream before sending the syn+ack
	self.log.V(2).Infof("[init]tcp connect\n")
	// The egress hook decides the flow before anything dials, the synthetic
	// speed server included. A map dials its target, while the flow keeps its
	// destination for every packet built toward the source. A deliver dials
	// nothing: the host answers the SYN itself.
	dialHostPort := self.IpPath().DestinationHostPort()
	dialIp := self.IpPath().DestinationIp
	_, transferKey := self.transferState.get()
	outcome, dial := self.egressFlow.resolve(self.ctx, self.source, transferKey, self.provideMode, self.IpPath())
	if outcome == egressOutcomeDeliver {
		MessagePoolReturn(packet)
		self.runEgressDeliver(synItem)
		return
	}
	synItem.release()
	switch outcome {
	case egressOutcomeDial:
		if dial.IsValid() {
			dialHostPort = dial.String()
			dialIp = net.IP(dial.Addr().AsSlice())
		}
	case egressOutcomeDeny:
		MessagePoolReturn(packet)
		self.denyEgress()
		return
	case egressOutcomeEnd:
		MessagePoolReturn(packet)
		return
	}
	var socket net.Conn
	var err error
	var egressDial *providerEgressDial
	var dialDuration time.Duration
	if opening := self.connectedRace; opening != nil && opening.generation != (Id{}) &&
		!opening.dialStage.CompareAndSwap(queuedOpeningPending, queuedOpeningDialing) {
		MessagePoolReturn(packet)
		return
	}
	// the address the flow dials, after its hook's map, decides: a
	// benchmarking address is served or refused, never dialed
	registration := self.egressFlow.registration.Load()
	localTcp := registration != nil && registration.decision.Verdict == EgressVerdictLocalTcp
	synthetic := !localTcp && isSyntheticSpeedIp(dialIp)
	if localTcp {
		// A bound endpoint or refusal. Never use the operating system
		// dialer for a connection addressed to an in-process service.
		if !self.egressFlow.recheck(self.ctx, self.source, transferKey, self.provideMode, self.IpPath()) {
			MessagePoolReturn(packet)
			self.denyEgress()
			return
		}
		socket, err = self.egressFlow.openLocalTcp(self.ctx, self.egressFlow.registration.Load())
	} else if synthetic {
		// benchmark-range destination: terminate at the in-memory synthetic
		// speed server (see ip_synthetic_speed.go), or refuse it. It is never
		// dialed: the security policy admits tcp to this range only because
		// it is served here, and on a host the range can be a local proxy's
		// fake-ip space (ip_security_public.go).
		if self.tcpBufferSettings.EnableSyntheticSpeed {
			if self.log.V(1).Enabled() {
				self.log.Infof("[init]tcp connect synthetic %s\n", dialHostPort)
			}
			socket = newSyntheticSpeedConn()
		} else {
			err = errSyntheticSpeedDisabled
		}
	} else {
		var dialCtx context.Context
		dialCtx, egressDial = self.egressTarget.dialContext(self.ctx)
		dialStart := time.Now()
		socket, err = dialProviderNatDestination(self.egressFlow.dialPolicy(self.tcpBufferSettings.providerDialPolicy), &self.tcpBufferSettings.ConnectSettings, self.provideMode,
			dialCtx,
			"tcp",
			dialHostPort,
		)
		dialDuration = time.Since(dialStart)
	}
	if err != nil {
		// The source has not seen our synthetic syn-ack yet. Abandoning the
		// sequence silently makes it retransmit the syn on an exponential
		// schedule (17/33/65 seconds in Chromium under repeated provider dial
		// failure). Release the unsent syn-ack and reject the flow so the
		// source can fail or retry immediately. A parent cancellation is
		// teardown, not an upstream refusal, and must not generate new output.
		MessagePoolReturn(packet)
		if self.log.V(1).Enabled() {
			self.log.Infof("[init]tcp connect error = %s\n", err)
		}
		// answer the source instead of going silent: a refused destination gets
		// an honest RST+ACK, any other immediate failure a capacity-class
		// unreachable, and a timed-out dial nothing (classifyDialFailure says
		// why). both answers ride the same receive callback the SynAck uses
		// (from-destination orientation); then return as before -- no socket
		// exists. the ctx guard implements the comment above:
		// classifyDialFailure cannot tell a canceled parent from a capacity
		// failure, and teardown must not generate new output.
		if self.ctx.Err() == nil {
			switch action, signal := classifyDialFailure(self.IpPath(), err, dialDuration); action {
			case dialFailureRst:
				var rstPacket []byte
				var rstErr error
				func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()
					rstPacket, rstErr = self.RstAck()
				}()
				if rstErr == nil {
					self.receivePacket(rstPacket, receiveRecoveryModeRegenerableControl)
				}
			case dialFailureUnreachable:
				self.receivePacket(
					MessagePoolCopy(signal),
					receiveRecoveryModeRegenerableControl,
				)
			}
		}
		return
	}
	self.UpdateLastActivityTime()
	self.log.V(2).Infof("[init]connect success\n")

	if self.connectedRace != nil && !synthetic && socket != nil && self.ctx.Err() == nil {
		self.connectedRace.connected.Store(true)
	}
	defer socket.Close()
	egressDial.afterConnect(socket)
	if tcpConn, ok := socket.(*net.TCPConn); ok {
		// the default dialer ran the buffer control hook before connecting;
		// a host-supplied dial is opaque and gets the post-connect subset
		configureUpstreamTcpConn(
			tcpConn,
			int(self.tcpBufferSettings.MaxWindowSize),
			defaultSocketBufferPolicy(),
			self.tcpBufferSettings.DialContextSettings == nil,
		)
	}
	if !synthetic {
		// the synthetic server has no socket to configure
		configureProviderKeepAlive(socket, self.tcpBufferSettings.ProviderKeepAliveConfig, self.egressRealism)
	}
	if tcpConn, ok := socket.(*net.TCPConn); ok {
		if self.tcpBufferSettings.afterUpstreamConnectForTest != nil {
			self.tcpBufferSettings.afterUpstreamConnectForTest(tcpConn)
		}
	}

	// The dial fence: a decision the hook's published policy has since moved
	// past is asked again before the source sees the SYN+ACK, and a close
	// that ended the flow during its dial has already answered it.
	if !self.egressFlow.recheck(self.ctx, self.source, transferKey, self.provideMode, self.IpPath()) {
		MessagePoolReturn(packet)
		self.denyEgress()
		return
	}

	self.log.V(2).Infof("[init]receive SYN+ACK\n")
	// The upstream may be server-first (SMTP/587, SSH, IMAP): socket bytes can
	// be readable immediately after connect. Keep the SYN+ACK on the same
	// synchronous recovery lane as those bytes so the socket reader cannot
	// overtake a queued handshake packet. The provider has already consumed the
	// successful dial and the following stream is lossless, so this control is
	// part of that ordered ownership boundary too.
	self.receivePacket(packet, receiveRecoveryModeTcpSocket)

	/*
		if v, ok := socket.(*net.TCPConn); ok {
			if err := v.SetWriteBuffer(int(self.windowSize)); err != nil {
				self.log.Infof("[init]could not set write buffer = %d\n", self.windowSize)
			}
			// if err := v.SetReadBuffer(int(self.receiveWindowSize)); err != nil {
			// 	self.log.Infof("[init]could not set read buffer = %d\n", self.receiveWindowSize)
			// }
		}
	*/

	receiveAckCond := self.receiveAckCondition()
	ackCond := sync.NewCond(&self.mutex)
	defer func() {
		// Publish cancellation before waking waiters, or they can observe a
		// live flow, wait again, and strand the child-worker join.
		self.cancel()
		self.mutex.Lock()
		defer self.mutex.Unlock()

		receiveAckCond.Broadcast()
		ackCond.Broadcast()
	}()

	runChildWorker(self.runReturnRecovery)

	// signals the ack pipeline to send a coalesced ack now
	ackSignal := make(chan struct{}, 1)

	var ackedSendSeq uint32
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		ackedSendSeq = self.sendSeq
	}()

	// THROUGHPUTFIX §26. All four are read and written under self.mutex, by
	// the send loop and the acknowledgement goroutine, exactly as
	// ackedSendSeq is.
	//
	// `recovering` is the phase; `recoveryAckedByteCount` is what it has cost
	// since its entry, against RecoveryQuickackByteBound; `quiescentNanos` is
	// when the flow last had nothing outstanding, which is the only thing that
	// separates a recovering peer from a quiet one.
	quickackEverySegments := max(0, self.tcpBufferSettings.QuickackEverySegments)
	recovering := false
	recoveryAckedByteCount := uint32(0)
	quiescentNanos := monotonicNanos()
	// The phase's third exit, quiet for AckCompressTimeout, is not a separate
	// clearing of `recovering`: its effect is supplied by E3, whose fresh
	// entry on the next arrival after such a quiet resets every counter. The
	// behaviour is the same and the state is not, so `recovering` reads true
	// through a quiet period; anyone exporting it should know that.
	//
	// the first segments after entry, acknowledged one each
	recoveryImmediateSegmentCount := 0
	// in-order segments carrying payload since the last acknowledgement
	recoverySegmentCount := 0
	// when the last in-order segment arrived, which is what the burst-end
	// trigger asks about; zero means the trigger is disarmed
	lastArrivalNanos := int64(0)

	// THROUGHPUTFIX §45.2. In-order segments carrying payload since the last
	// acknowledgement this loop asked for, which is the cadence's whole state.
	// Read and written under self.mutex, as ackedSendSeq is.
	//
	// Only this loop's own decisions reset it. An acknowledgement the
	// compression timer sends does not, so the cadence is a pure count of
	// segments and its spacing does not depend on when that timer happens to
	// fire. The cost of that choice is at most one extra acknowledgement after
	// a timer acknowledgement, and what it buys is a rule whose behaviour is
	// the same at every round trip.
	steadyAckEverySegments := max(0, self.tcpBufferSettings.SteadyAckEverySegments)
	steadySegmentCount := 0

	// Entry is evidence of a small window and never a byte count: E1 loss
	// evidence, E2 connection start, E3 resumption after idle. Re-entry after
	// an exit starts fresh counters, so a peer that loses on every window pays
	// the bound each time, which is the right outcome for a path that needs
	// its acknowledgements.
	// A fresh entry, from not recovering, sets all of the phase's state. While
	// the phase already runs, connection start and resumption after idle are
	// conditions rather than events and do nothing: E2 holds on every arrival
	// of the start window, and re-entering on each would refill the immediate
	// counter before the arrival consumed it, acknowledging every segment
	// rather than the first few and then every k, and would zero the bound's
	// counter so the bound could never end the phase.
	//
	// A new loss is a new collapse, so it re-arms the immediate segments, and
	// it leaves the bound's counter alone: a peer that keeps losing pays the
	// bound and re-enters afresh (§26.3), rather than holding the phase open
	// for ever on a go-back-N run of stale arrivals.
	enterRecoveryWithLock := func(lossEvidence bool) {
		if quickackEverySegments <= 0 {
			return
		}
		immediateSegmentCount := max(
			0,
			self.tcpBufferSettings.QuickackImmediateSegmentCount,
		)
		if recovering {
			if lossEvidence {
				recoveryImmediateSegmentCount = immediateSegmentCount
			}
			return
		}
		recovering = true
		recoveryAckedByteCount = 0
		recoveryImmediateSegmentCount = immediateSegmentCount
		recoverySegmentCount = 0
	}

	// pipelines

	type writePayload struct {
		memory           natMemoryReservation
		sendIter         uint64
		ipPacket         []byte
		payloadOffset    uint16
		payloadByteCount uint16
		// the flow whose uploads count memory, nil when none do
		flowUploads *natFlowUploads
	}

	writePayloads := make(chan writePayload, self.tcpBufferSettings.SequenceBufferSize)
	writePayloadsClosed := false
	defer func() {
		if !writePayloadsClosed {
			close(writePayloads)
		}
	}()

	// RFC 9293 3.6: a FIN closes one direction. The source's FIN closes the
	// upload once the writer has written every payload before it and
	// half-closed the upstream; the upstream's EOF closes the download once
	// the source has acknowledged its FIN and every byte before it. The flow
	// goes on carrying the other direction until both have closed, and ends
	// with the second. Each direction closes at most once. An upstream that
	// fails or cannot half-close closes the upload too (closeUpstream).
	var closedDirectionCount atomic.Int32
	closeDirection := func() {
		if closedDirectionCount.Add(1) == 2 {
			if observer := self.tcpBufferSettings.FlowClosedObserver; observer != nil {
				HandleError(func() {
					observer(remoteUserNatProviderReturnFlowKey(self.source.SourceId, self.ipPath.Reverse()))
				})
			}
			self.cancel()
		}
	}
	// Set by the send loop before it closes `writePayloads` for the source's
	// FIN, and read by the writer once it sees the close.
	sourceFin := false
	// Closes an upstream that takes no more of the upload. Canceling the flow
	// here would leave the source told nothing: instead the reader stops at
	// once, resets the source behind what it has already returned, and so ends
	// the flow. If the upstream's FIN was returned before, the flow ends once
	// the source has acknowledged it.
	closeUpstream := func() {
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			// wakes a reader that waits for the source's window
			self.upstreamClosed.Store(true)
			receiveAckCond.Broadcast()
		}()
		socket.Close()
	}
	// A connection that fails gives its error to one call only. When a write
	// takes it, the reader's next read returns EOF, as if the upstream had
	// closed in order, and a part of a response would pass for the whole. Such a
	// write is about to close the upstream, so at EOF the reader first gives a
	// write that is under way a moment.
	//
	// Set from before a write until a failure of it has closed the upstream.
	var writeUnderWay atomic.Bool
	isUpstreamFin := func() bool {
		for end := time.Now().Add(tcpWriteErrorTimeout); writeUnderWay.Load() && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		// some sockets read EOF once the flow has closed them, which is not the
		// upstream's FIN
		return !self.upstreamClosed.Load()
	}
	// The reader has waited past its read's own deadline because the source
	// sent, and the upstream has said nothing since. Set by the reader until
	// the upstream speaks or closes. A flow that then falls quiet both ways
	// reaches the idle timer and the read deadline together, and the source may
	// still wait for an answer, so the idle timer has the reader end the flow.
	var readWaitsOnSource atomic.Bool
	// Closes the upload after the source's FIN: the writer half-closes the
	// upstream. An upstream that cannot half-close, or that has already failed,
	// is closed. False when the flow ends for another reason.
	closeUpload := func() bool {
		if !sourceFin || self.ctx.Err() != nil {
			return false
		}
		if closeWriter, ok := socket.(interface{ CloseWrite() error }); ok {
			err := closeWriter.CloseWrite()
			if err == nil {
				return true
			}
			if self.log.V(1).Enabled() {
				self.log.Infof("[final]tcp half-close error = %s\n", err)
			}
		}
		closeUpstream()
		return true
	}

	runChildWorker(func() {
		// Run is the sole producer and closes the channel after its last
		// publication. Cancellation alone cannot establish an empty queue:
		// the producer may still be holding the next packet when we stop.
		defer func() {
			if self.beforeWritePayloadDrainForTest != nil {
				self.beforeWritePayloadDrainForTest()
			}
			for writePayload := range writePayloads {
				MessagePoolReturn(writePayload.ipPacket)
				writePayload.flowUploads.release(writePayload.memory.bytes)
				writePayload.memory.release()
			}
		}()
		// A closed upload leaves the flow to the reader, which tells the source
		// how the flow ends; every other end of the writer ends it.
		uploadClosed := false
		defer func() {
			if uploadClosed {
				closeDirection()
			} else {
				self.cancel()
			}
		}()

		batch := make([]writePayload, 0, self.tcpBufferSettings.WriteBatchSize)
		bufferStorage := make([][]byte, 0, self.tcpBufferSettings.WriteBatchSize)
		// the writer owns the socket's write deadline
		writeDeadline := newIoDeadline(self.tcpBufferSettings.WriteTimeout, socket.SetWriteDeadline)
		// an upload that the upstream takes slowly is active before the whole
		// write is through
		writeDeadline.progress = self.UpdateLastActivityTime

		for {
			batch = batch[:0]
			closed := false
			select {
			case <-self.ctx.Done():
				return
			case writePayload, ok := <-writePayloads:
				if !ok {
					uploadClosed = closeUpload()
					return
				}
				batch = append(batch, writePayload)
			}
			// opportunistically coalesce queued payloads into a single socket write
		drain:
			for len(batch) < self.tcpBufferSettings.WriteBatchSize {
				select {
				case writePayload, ok := <-writePayloads:
					if !ok {
						closed = true
						break drain
					}
					batch = append(batch, writePayload)
				default:
					break drain
				}
			}

			bufferStorage = bufferStorage[:0]
			byteCount := 0
			for _, writePayload := range batch {
				payloadStart := int(writePayload.payloadOffset)
				payloadEnd := payloadStart + int(writePayload.payloadByteCount)
				payload := writePayload.ipPacket[payloadStart:payloadEnd]
				bufferStorage = append(bufferStorage, payload)
				byteCount += len(payload)
			}
			// `net.Buffers` uses a single vectored write when the socket supports it.
			// `WriteTo` retries partial writes until fully written, a timeout, or an error.
			buffers := net.Buffers(bufferStorage)

			writeUnderWay.Store(true)
			n, err := writeDeadline.writeWithProgress(socket, buffers)

			if err == nil {
				if self.log.V(2).Enabled() {
					self.log.Infof("[f%d]tcp forward %d/%d\n", batch[0].sendIter, n, byteCount)
				}
			} else {
				if self.log.V(1).Enabled() {
					self.log.Infof("[f%d]tcp forward %d/%d error = %s\n", batch[0].sendIter, n, byteCount, err)
				}
			}
			if 0 < n {
				self.UpdateLastActivityTime()
			}
			for _, writePayload := range batch {
				MessagePoolReturn(writePayload.ipPacket)
				writePayload.flowUploads.release(writePayload.memory.bytes)
				writePayload.memory.release()
			}
			clear(batch)
			clear(bufferStorage)
			if err != nil {
				// After EPIPE, where the upstream ended its response before it
				// closed, the reader goes on to the end of that response.
				if !errors.Is(err, syscall.EPIPE) {
					// timeout or socket error
					closeUpstream()
				}
				uploadClosed = true
			}
			writeUnderWay.Store(false)
			if uploadClosed {
				return
			}
			if closed {
				uploadClosed = closeUpload()
				return
			}
		}
	})

	// Configured cold queueing remains available without optional credit.
	// A full queue with another ready packet may fund larger ready-only drains.
	readPackets = newTcpReturnReadQueue(self.ctx, self.tcpBufferSettings, self.ipPath.tcpReturnBatchWorkspace)
	// Set by the socket reader before it closes `readPackets`, once the source
	// has acknowledged the upstream's FIN and every byte before it.
	var downloadClosed atomic.Bool
	runChildWorker(func() {
		// A closed download leaves the flow to the upload; any other end of
		// the reader ends the flow.
		defer func() {
			if downloadClosed.Load() {
				closeDirection()
			} else {
				self.cancel()
			}
		}()

		defer func() {
			// Preserve the original one-packet teardown drain until the socket
			// producer closes, then the Run owner joins every child.
			for {
				batch, ok := readPackets.takeBatch(context.Background(), 1)
				if !ok {
					return
				}
				func() {
					defer readPackets.finishBatch()
					self.receivePacket(batch[0], receiveRecoveryModeTcpSocket)
				}()
			}
		}()
		for {
			batch, ok := readPackets.takeBatch(self.ctx, 0)
			if !ok {
				return
			}
			func() {
				defer readPackets.finishBatch()
				self.receiveBatch(batch, receiveRecoveryModeTcpSocket)
			}()
		}
	})

	runChildWorker(func() {
		fin := false
		defer func() {
			// close without cancel so that the receive pipeline drains all
			// queued packets before the sequence cancels.
			// the receive pipeline cancels after the drain.
			// Do not synthesize a new reset for an already canceled flow.
			// Existing queued owners keep their drain and cancellation handling.
			if !fin && self.ctx.Err() == nil {
				var packet []byte
				var err error
				func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()

					packet, err = self.RstAck()
				}()
				if err == nil {
					if readPackets.offerFinal(packet) {
						fin = true
					} else {
						MessagePoolReturn(packet)
					}
				}
			}

			readPackets.close()
		}()

		buffer := make([]byte, self.tcpBufferSettings.ReadBufferByteCount)
		// the reader owns the socket's read deadline
		readDeadline := newIoDeadline(self.tcpBufferSettings.ReadTimeout, socket.SetReadDeadline)

		for forwardIter := uint64(0); ; forwardIter += 1 {
			select {
			case <-self.ctx.Done():
				return
			default:
			}

			readStart, err := readDeadline.begin()
			if err != nil {
				return
			}

			// An upload whose upstream answers at its end keeps the flow: while
			// the source sends, the deadline runs from its last bytes. An
			// upstream that vanished under a source that goes on sending ends
			// the flow at the write deadline, or when the system gives up on
			// bytes that nobody acknowledges.
			n, err := socket.Read(buffer)
			for n == 0 {
				quietStart := self.quietStartTime(readStart)
				if !readDeadline.retry(quietStart, err) {
					break
				}
				if readStart.Before(quietStart) {
					readWaitsOnSource.Store(true)
				}
				n, err = socket.Read(buffer)
			}
			upstreamFin := err == io.EOF && isUpstreamFin()
			if 0 < n || upstreamFin {
				readWaitsOnSource.Store(false)
			}

			if err != nil {
				if self.log.V(1).Enabled() {
					self.log.Infof("[f%d]tcp receive error = %s\n", forwardIter, err)
				}
			}

			if 0 < n {
				self.UpdateLastActivityTime()

				// Retain origin chunks until the inner TCP acknowledges delivery.
				// Transfer delivery alone does not prove a TUN kept the segment.
				// packetize and emit one window-sized chunk at a time, so that a
				// read larger than the receive window cannot stall. each chunk
				// must be emitted before waiting for window room for the next
				// chunk, since the window only opens as the source acks
				// emitted data.
				stop := false
				packetCount := 0
				for i := 0; i < n && !stop; {
					func() {
						// The reader waits for the source's window, then for the
						// ledger, holding nothing on it while it waits for
						// either, and reserves everything the chunk takes, its
						// packets and its replay copy, before it builds it; until
						// then the bytes wait in the buffer and the socket backs
						// up. What the chunk did not take goes back as it ends,
						// also when a panic ends the flow here.
						full, least, ok := self.awaitReturnChunk(n-i, forwardIter)
						if !ok {
							stop = true
							return
						}
						plan, chunkMemory, charged := readPackets.reserveChunk(full, least)
						defer chunkMemory.release()
						if !charged {
							stop = true
							return
						}
						if self.tcpBufferSettings.afterChunkReservedForTest != nil {
							self.tcpBufferSettings.afterChunkReservedForTest()
						}
						var chunkPackets [][]byte
						func() {
							self.mutex.Lock()
							defer self.mutex.Unlock()

							if self.ctx.Err() != nil {
								stop = true
								return
							}
							// The window still has room for the plan; a path mtu
							// learned meanwhile can leave fewer bytes to each of
							// the packets reserved.
							byteCount, _ := self.returnChunkSizeWithLock(plan.byteCount, self.returnWindowByteCountWithLock(), plan.packetCount)
							if byteCount == 0 {
								// plans again
								return
							}
							retained := self.planReturnChunkWithLock(byteCount)
							if plan.metadataCharge < retained.metadataCharge {
								// acknowledgements dropped the chunk rows it
								// planned to append to: plans again, for new ones
								return
							}
							chunkPayload := buffer[i : i+byteCount]
							var err error
							chunkPackets, err = self.DataPackets(chunkPayload, byteCount, self.tcpBufferSettings.Mtu)
							if err != nil {
								self.log.Infof("[f%d]tcp receive packets error = %s\n", forwardIter, err)
								stop = true
								return
							}
							chunkStart := self.receiveSeq
							self.receiveSeq += uint32(byteCount)
							ackedSendSeq = self.sendSeq
							// no more than the plan reserved
							chunkMemory.split(retained.retainByteCount())
							self.retainReturnChunkWithLock(chunkPayload, chunkStart, self.receiveSeq, false, retained)
							i += byteCount
						}()
						// what the chunk did not need, the offers below hold
						// only its packets' charges
						if spare, ok := chunkMemory.split(chunkMemory.bytes - ByteCount(len(chunkPackets))*readPackets.packetChargeByteCount); ok {
							spare.release()
						}
						var packetMemory natMemoryReservation
						defer packetMemory.release()
						for _, packet := range chunkPackets {
							if stop {
								MessagePoolReturn(packet)
								continue
							}
							packetMemory = readPackets.packetCharge(&chunkMemory)
							if readPackets.offer(packet, packetMemory) {
								packetMemory = natMemoryReservation{}
								packetCount += 1
							} else {
								MessagePoolReturn(packet)
								packetMemory.release()
								stop = true
							}
						}
					}()
				}
				if stop {
					return
				}

				if 1 < packetCount {
					if self.log.V(2).Enabled() {
						self.log.Infof("[f%d]tcp receive segmented packets %d\n", forwardIter, packetCount)
					}
				}
				if self.log.V(2).Enabled() {
					self.log.Infof("[f%d]tcp receive %d %d\n", forwardIter, n, packetCount)
				}
			}

			if err != nil {
				if upstreamFin {
					// closed (FIN)
					// propagate the FIN and close the download
					self.log.V(2).Infof("[final]FIN\n")
					var finPacket []byte
					var finErr error
					var finSeq uint32
					func() {
						self.mutex.Lock()
						defer self.mutex.Unlock()

						finSeq = self.receiveSeq
						finPacket, finErr = self.FinAck()
						self.receiveSeq += 1
					}()
					if finErr == nil && !self.retainReturnChunk(nil, finSeq, true) {
						MessagePoolReturn(finPacket)
						return
					}
					if finErr == nil {
						// a prepaid control
						if readPackets.offer(finPacket, natMemoryReservation{}) {
							fin = true
						} else {
							MessagePoolReturn(finPacket)
						}
					}
					// Keep the data/FIN replay owner alive after the origin's EOF.
					self.mutex.Lock()
					for self.ctx.Err() == nil && self.returnByteCount != 0 {
						receiveAckCond.Wait()
					}
					// The source has every byte and the FIN: the download is
					// closed, and the upload may still be open (closeDirection).
					if fin && self.ctx.Err() == nil {
						downloadClosed.Store(true)
					}
					self.mutex.Unlock()
					return
				} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					if self.log.V(2).Enabled() {
						self.log.Infof("[f%d]timeout\n", forwardIter)
					}
					return
				} else {
					// some other error
					return
				}
			}
		}
	})

	runChildWorker(func() {
		defer self.cancel()
		defer func() {
			if self.afterPureAckWorkerStopForTest != nil {
				self.afterPureAckWorkerStopForTest()
			}
		}()

		// reusable ack-compress timer (avoids a per-iteration time.After alloc
		// on the hot ack coalescing path)
		ackCompressTimer := time.NewTimer(0)
		defer ackCompressTimer.Stop()
		// The compression interval follows each acknowledgement, while
		// compressing, until compressDeadlineNanos. The timer is armed only for
		// data that arrives inside the interval, to coalesce it, so a flow
		// whose data comes further apart than AckCompressTimeout is
		// acknowledged on arrival with no timer at all. The schedule is the one
		// a wait after every acknowledgement gave.
		compressing := false
		compressDeadlineNanos := int64(0)

		for {
			select {
			case <-self.ctx.Done():
				return
			default:
			}

			// wait for data to acknowledge
			func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()
				for self.ctx.Err() == nil && self.sendSeq == ackedSendSeq {
					ackCond.Wait()
				}
			}()
			if self.ctx.Err() != nil {
				return
			}

			if compressing {
				// coalesce acks up to the timeout.
				// the send loop signals to ack sooner when the unacked byte
				// count reaches half the window, so the source never stalls
				// on a full window waiting for the timeout.
				//
				// Inside the recovery phase the wait is also cut short once a
				// burst with bytes outstanding has been silent for
				// QuiescenceBound (THROUGHPUTFIX §26.9). The deadline moves
				// with every arrival, so a wake that finds it has not passed
				// waits again rather than acknowledging mid-burst.
				// The wait is capped at QuiescenceBound while the phase is
				// active, so it wakes on that cadence rather than on arrivals:
				// over a recovery at a 50 ms round trip that is about a hundred
				// wakes against a wake per segment. Each firing re-reads the
				// last-arrival timestamp the send loop stores under the mutex
				// and either acknowledges or re-arms at the moved deadline.

				// armed, and whether the burst it watches has already ended
				burstEndStateWithoutLock := func() (bool, bool) {
					self.mutex.Lock()
					defer self.mutex.Unlock()
					if self.tcpBufferSettings.QuiescenceBound <= 0 || !recovering {
						return false, false
					}
					ended := self.sendSeq != ackedSendSeq &&
						lastArrivalNanos != 0 &&
						self.tcpBufferSettings.QuiescenceBound <=
							time.Duration(monotonicNanos()-lastArrivalNanos)
					return true, ended
				}
				for {
					remaining := time.Duration(compressDeadlineNanos - monotonicNanos())
					if remaining <= 0 {
						break
					}
					burstEndArmed, burstEnded := burstEndStateWithoutLock()
					if burstEndArmed && burstEnded {
						// Overdue: the burst went silent past the bound while
						// this goroutine was elsewhere, which the synchronous
						// admission of a pure ACK can make it. Waiting the
						// compression interval here is the starvation returning
						// on the slow acknowledgement path.
						break
					}
					waitTimeout := remaining
					if burstEndArmed && self.tcpBufferSettings.QuiescenceBound < waitTimeout {
						waitTimeout = self.tcpBufferSettings.QuiescenceBound
					}
					ackCompressTimer.Reset(waitTimeout)
					select {
					case <-ackCompressTimer.C:
						if self.afterAckWaitWakeForTest != nil {
							self.afterAckWaitWakeForTest()
						}
						if burstEndArmed && waitTimeout < remaining {
							// woken on the burst-end cadence: acknowledge only
							// once a burst with bytes outstanding has been
							// silent for the whole bound, and otherwise re-arm
							// at the deadline the arrivals moved
							if _, ended := burstEndStateWithoutLock(); !ended {
								continue
							}
						}
					case <-ackSignal:
					case <-self.ctx.Done():
						return
					}
					break
				}
				compressing = false
			}

			var packet []byte
			func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()

				select {
				case <-self.ctx.Done():
					return
				default:
				}

				var err error
				packet, err = self.PureAck()
				if err != nil {
					self.log.Infof("[r]ack err = %s\n", err)
				}
				acknowledgedByteCount := self.sendSeq - ackedSendSeq
				ackedSendSeq = self.sendSeq
				// nothing is outstanding from here, which is what separates a
				// recovering peer from a quiet one, and what disarms the
				// burst-end trigger
				quiescentNanos = monotonicNanos()
				lastArrivalNanos = 0
				if recovering {
					recoveryAckedByteCount += acknowledgedByteCount
					// the bound on what one entry may cost, for a peer that
					// never grows out of the phase by itself
					if 0 < self.tcpBufferSettings.RecoveryQuickackByteBound &&
						self.tcpBufferSettings.RecoveryQuickackByteBound <=
							ByteCount(recoveryAckedByteCount) {
						recovering = false
					}
				}
			}()
			if packet == nil {
				return
			}
			if self.afterPureAckBuildForTest != nil {
				self.afterPureAckBuildForTest(packet)
			}

			select {
			case <-self.ctx.Done():
				MessagePoolReturn(packet)
				return
			default:
			}

			self.receivePacket(packet, receiveRecoveryModeDedicatedTcpControl)

			if 0 < self.tcpBufferSettings.AckCompressTimeout {
				// A signal already waiting ends this interval at once, as it
				// would have ended a wait begun here.
				select {
				case <-ackSignal:
				default:
					compressing = true
					compressDeadlineNanos = monotonicNanos() +
						int64(self.tcpBufferSettings.AckCompressTimeout)
				}
			}
		}
	})

	// A route promotion can make a packet sent on the new path overtake one
	// already in flight on the old path. Retain that bounded crossover window
	// until its gap arrives. The item count shares the configured per-flow
	// packet bound, while owned packet bytes cannot exceed the configured
	// maximum TCP window.
	maxReorderItemCount := max(1, self.tcpBufferSettings.SequenceBufferSize)
	maxReorderPacketByteCount := max(
		1,
		max(int(self.tcpBufferSettings.MaxWindowSize), self.tcpBufferSettings.Mtu),
	)
	reorderItems := []*TcpSendItem{}
	reorderPacketByteCount := 0
	returnSendItem := func(sendItem *TcpSendItem) {
		if sendItem != nil && sendItem.ipPacket != nil {
			sendItem.release()
		}
	}
	defer func() {
		for _, sendItem := range reorderItems {
			returnSendItem(sendItem)
		}
	}()

	sequenceByteCount := func(tcp *parsedTcp) int64 {
		byteCount := int64(len(tcp.payload))
		if tcp.fin {
			byteCount += 1
		}
		return byteCount
	}
	sequenceBounds := func(sendItem *TcpSendItem, nextSeq uint32) (start int64, end int64) {
		start = int64(int32(sendItem.tcp.seq - nextSeq))
		end = start + sequenceByteCount(&sendItem.tcp)
		return
	}
	removeReorderItem := func(itemIndex int) *TcpSendItem {
		sendItem := reorderItems[itemIndex]
		reorderPacketByteCount -= len(sendItem.ipPacket)
		copy(reorderItems[itemIndex:], reorderItems[itemIndex+1:])
		reorderItems[len(reorderItems)-1] = nil
		reorderItems = reorderItems[:len(reorderItems)-1]
		return sendItem
	}
	bufferReorderItem := func(sendItem *TcpSendItem, nextSeq uint32) bool {
		start, end := sequenceBounds(sendItem, nextSeq)
		if start <= 0 || int64(maxReorderPacketByteCount) < end {
			return false
		}

		coveredItemCount := 0
		coveredPacketByteCount := 0
		for _, reorderItem := range reorderItems {
			reorderStart, reorderEnd := sequenceBounds(reorderItem, nextSeq)
			if reorderStart <= start && end <= reorderEnd {
				// The retained item already covers every sequence byte in this
				// retransmission, including FIN when present.
				return false
			}
			if start <= reorderStart && reorderEnd <= end {
				coveredItemCount += 1
				coveredPacketByteCount += len(reorderItem.ipPacket)
			}
		}

		retainedItemCount := len(reorderItems) - coveredItemCount
		retainedPacketByteCount := reorderPacketByteCount - coveredPacketByteCount
		if maxReorderItemCount < retainedItemCount+1 ||
			maxReorderPacketByteCount-retainedPacketByteCount < len(sendItem.ipPacket) {
			return false
		}

		// Prefer the widest retransmission and release items it fully covers.
		// Partial overlaps remain safe: the drain trims their accepted prefix.
		for itemIndex := 0; itemIndex < len(reorderItems); {
			reorderStart, reorderEnd := sequenceBounds(reorderItems[itemIndex], nextSeq)
			if start <= reorderStart && reorderEnd <= end {
				returnSendItem(removeReorderItem(itemIndex))
				continue
			}
			itemIndex += 1
		}
		reorderItems = append(reorderItems, sendItem)
		reorderPacketByteCount += len(sendItem.ipPacket)
		return true
	}
	takeReadyReorderItem := func(nextSeq uint32) *TcpSendItem {
		// A wider overlap can make retained retransmissions wholly stale. Purge
		// them before selecting the ready item that advances farthest.
		for itemIndex := 0; itemIndex < len(reorderItems); {
			_, end := sequenceBounds(reorderItems[itemIndex], nextSeq)
			if end <= 0 {
				returnSendItem(removeReorderItem(itemIndex))
				continue
			}
			itemIndex += 1
		}

		readyItemIndex := -1
		readyEnd := int64(0)
		for itemIndex, reorderItem := range reorderItems {
			start, end := sequenceBounds(reorderItem, nextSeq)
			if start <= 0 && (readyItemIndex < 0 || readyEnd < end) {
				readyItemIndex = itemIndex
				readyEnd = end
			}
		}
		if readyItemIndex < 0 {
			return nil
		}
		return removeReorderItem(readyItemIndex)
	}
	sendCurrentAck := func(retransmittedSyn bool) {
		var packet []byte
		recoveryMode := receiveRecoveryModeRegenerableControl
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()

			var err error
			if retransmittedSyn && !self.handshakeAcked {
				packet, err = self.synAckWithSequence(
					self.tcpBufferSettings.Mtu,
					self.initialSynSeq,
				)
				recoveryMode = receiveRecoveryModeTcpSocket
			} else {
				packet, err = self.PureAck()
			}
			if err != nil {
				self.log.Infof("[r]duplicate ack err = %s\n", err)
			}
		}()
		if packet == nil {
			return
		}
		select {
		case <-self.ctx.Done():
			MessagePoolReturn(packet)
		default:
			self.receivePacket(packet, recoveryMode)
		}
	}
	// The send loop acknowledges the source's FIN itself, before the writer
	// can half-close the upstream and so before either direction can end the
	// flow. Left to the acknowledgement worker, the acknowledgement could wait
	// out its coalescing past the end of the flow and never be sent, and the
	// source would retransmit its FIN into a reset. Built in the critical
	// section that accepts the FIN, so the worker finds nothing left to
	// acknowledge. The caller holds mutex.
	finAckWithLock := func() []byte {
		packet, err := self.PureAck()
		if err != nil {
			self.log.Infof("[r]fin ack err = %s\n", err)
		}
		ackedSendSeq = self.sendSeq
		quiescentNanos = monotonicNanos()
		lastArrivalNanos = 0
		return packet
	}
	sendFinAck := func(packet []byte) {
		if packet == nil {
			return
		}
		select {
		case <-self.ctx.Done():
			MessagePoolReturn(packet)
		default:
			self.receivePacket(packet, receiveRecoveryModeDedicatedTcpControl)
		}
	}

	// window scaling depends on `nonBlockingByteCount` and `blockingByteCount` per `self.windowSize`
	nonBlockingByteCount := uint32(0)
	blockingByteCount := uint32(0)
	// the source's FIN is in: its direction is closed (RFC 9293 3.6)
	finReceived := false
	sendIter := uint64(0)
	// returns false when the send loop must stop: a rst or cancel
	handleSendItem := func(sendItem *TcpSendItem) bool {
		for sendItem != nil {
			if self.log.V(2).Enabled() {
				if "ACK" != sendItem.tcp.flagsString() {
					self.log.Infof("[r%d]receive(%d %s)\n", sendIter, len(sendItem.tcp.payload), sendItem.tcp.flagsString())
				}
			}

			if sendItem.tcp.rst {
				// A RST typically appears for a bad TCP segment.
				if self.log.V(2).Enabled() {
					self.log.Infof("[r%d]RST\n", sendIter)
				}
				returnSendItem(sendItem)
				return false
			}

			var nextSeq uint32
			func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()

				self.updateTimestampRecentWithLock(&sendItem.tcp)
				if !sendItem.ackApplied {
					sendItem.ackApplied = true
					if self.applySendAckWithLock(&sendItem.tcp) {
						receiveAckCond.Broadcast()
					}
				}
				nextSeq = self.sendSeq
			}()

			if sendItem.tcp.syn {
				// Until the source ACKs the synthesized handshake, an identical
				// SYN means its SYN-ACK was lost and must be retransmitted. Once
				// acknowledged, the current pure ACK is the established-flow
				// response to a stale SYN.
				retransmittedSyn := sendItem.tcp.seq == self.initialSynSeq
				returnSendItem(sendItem)
				sendCurrentAck(retransmittedSyn)
				return true
			}

			itemSequenceByteCount := sequenceByteCount(&sendItem.tcp)
			if itemSequenceByteCount == 0 {
				// Pure ACKs consume no sequence space. Their independent return-path
				// window update was applied above regardless of callback ordering.
				returnSendItem(sendItem)
				return true
			}

			start, end := sequenceBounds(sendItem, nextSeq)
			if finReceived && 0 < end {
				// Nothing follows the FIN in sequence space, so these bytes lie
				// past it. RFC 9293 3.10.7.4: once the FIN is in, the text of a
				// later segment is ignored; the acknowledgement says what was
				// accepted. A retransmission of what came before the FIN, the
				// FIN included, is the stale case below.
				returnSendItem(sendItem)
				sendCurrentAck(false)
				return true
			}
			if 0 < start {
				retained := bufferReorderItem(sendItem, nextSeq)
				if !retained {
					returnSendItem(sendItem)
				}
				if self.afterReorderDispositionForTest != nil {
					disposition := tcpReorderDispositionRejected
					if retained {
						disposition = tcpReorderDispositionRetained
					}
					self.afterReorderDispositionForTest(disposition)
				}
				// Both retained gaps and bounded-buffer rejection need an immediate
				// duplicate ACK so ordinary TCP retransmission can recover.
				sendCurrentAck(false)
				// E1: a peer sending past a hole has taken a loss event, so its
				// window is collapsed or halved and the in-order data that
				// follows must not wait on the compression timer.
				func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()
					enterRecoveryWithLock(true)
				}()
				return true
			}
			if end <= 0 {
				// A retransmission wholly covered by bytes already accepted upstream
				// owns no new sequence space.
				returnSendItem(sendItem)
				if self.afterReorderDispositionForTest != nil {
					self.afterReorderDispositionForTest(tcpReorderDispositionStale)
				}
				sendCurrentAck(false)
				// E1: a retransmission is the same loss evidence as a gap.
				func() {
					self.mutex.Lock()
					defer self.mutex.Unlock()
					enterRecoveryWithLock(true)
				}()
				return true
			}

			if start < 0 {
				// Forward only the suffix beyond the accepted prefix. FIN follows the
				// payload in sequence space, so it remains when all payload bytes but
				// not the FIN have already been accepted.
				payloadTrimByteCount := min(int64(len(sendItem.tcp.payload)), -start)
				sendItem.payloadTrimByteCount += int32(payloadTrimByteCount)
				sendItem.tcp.payload = sendItem.tcp.payload[payloadTrimByteCount:]
				sendItem.tcp.seq += uint32(payloadTrimByteCount)
			}

			payload := sendItem.tcp.payload
			if 0 < len(payload) {
				ipHeaderByteCount := Ipv6HeaderSize
				if sendItem.ipPacket[0]>>4 == 4 {
					ipHeaderByteCount = int(sendItem.ipPacket[0]&0xf) * 4
				}
				writePayload := writePayload{
					memory:   sendItem.memory,
					sendIter: sendIter,
					ipPacket: sendItem.ipPacket,
					payloadOffset: uint16(
						ipHeaderByteCount +
							TcpHeaderSizeWithoutExtensions +
							len(sendItem.tcp.options) +
							int(sendItem.payloadTrimByteCount),
					),
					payloadByteCount: uint16(len(payload)),
					flowUploads:      sendItem.flowUploads,
				}
				// FIXME count the number of non-blocking versus blocking channel adds
				// FIXME every window size, check the count:
				// FIXME - if 0 blocking, double window size
				// FIXME - if >half blocking, half the window size
				// FIXME else leave the window size unchanged
				if self.beforeWritePayloadPublishForTest != nil {
					self.beforeWritePayloadPublishForTest(writePayload.ipPacket)
				}
				select {
				case writePayloads <- writePayload:
					nonBlockingByteCount += uint32(len(payload))
				default:
					select {
					case writePayloads <- writePayload:
						blockingByteCount += uint32(len(payload))
					case <-self.ctx.Done():
						returnSendItem(sendItem)
						return false
					}
				}
				// The socket writer now owns this packet.
				sendItem.ipPacket = nil
				sendItem.memory = natMemoryReservation{}
				sendItem.flowUploads = nil
				sendItem.clearPacketViews()
			} else {
				returnSendItem(sendItem)
			}

			advanceByteCount := uint32(len(payload))
			if sendItem.tcp.fin {
				advanceByteCount += 1
				if self.log.V(2).Enabled() {
					self.log.Infof("[r%d]FIN\n", sendIter)
				}
			}
			var finAckPacket []byte
			func() {
				self.mutex.Lock()
				defer self.mutex.Unlock()

				// self.log.Infof("[r%d]eval window size (%d, %d, %d)\n", sendIter, self.windowSize, nonBlockingByteCount, blockingByteCount)
				if 0 < len(payload) && self.windowSize <= blockingByteCount+nonBlockingByteCount {
					if self.windowSize <= nonBlockingByteCount {
						nextWindowSize := min(self.windowSize*2, self.tcpBufferSettings.MaxWindowSize)
						if self.windowSize != nextWindowSize {
							if self.log.V(1).Enabled() {
								self.log.Infof("[r%d]increase window size %d -> %d\n", sendIter, self.windowSize, nextWindowSize)
							}
							self.windowSize = nextWindowSize
						}
					} else if self.windowSize/2 <= blockingByteCount {
						nextWindowSize := max(self.windowSize/2, self.tcpBufferSettings.MinWindowSize)
						if self.windowSize != nextWindowSize {
							if self.log.V(1).Enabled() {
								self.log.Infof("[r%d]decrease window size %d -> %d\n", sendIter, self.windowSize, nextWindowSize)
							}
							self.windowSize = nextWindowSize
						}
					}
					// Else no change to the window. Reset the stats.
					nonBlockingByteCount = uint32(0)
					blockingByteCount = uint32(0)
				}

				outstandingBeforeByteCount := self.sendSeq - ackedSendSeq
				self.sendSeq += advanceByteCount
				if advanceByteCount == 1 {
					self.keepAliveQuietNanos = monotonicNanos()
				}
				nextSeq = self.sendSeq
				ackCond.Broadcast()
				halfWindowReached := 0 < len(payload) &&
					self.windowSize/2 <= self.sendSeq-ackedSendSeq
				// THROUGHPUTFIX §45.2, the steady-state cadence, ahead of the
				// phase rule below and beside the half-window rule above. The
				// half-window signal cannot fire until the sender holds half a
				// rung, so without this a saturated upload is clocked by the
				// compression timer and is bounded by its send buffer over the
				// path plus that interval. Counting segments gives it a clock
				// that does not wait on the window.
				if !halfWindowReached && 0 < len(payload) && 0 < steadyAckEverySegments {
					steadySegmentCount += 1
					if steadyAckEverySegments <= steadySegmentCount {
						steadySegmentCount = 0
						select {
						case ackSignal <- struct{}{}:
						default:
						}
						if self.afterAckClockForTest != nil {
							self.afterAckClockForTest(tcpAckClockSteadyCadence)
						}
					}
				}
				if halfWindowReached {
					select {
					case ackSignal <- struct{}{}:
					default:
					}
					// the half-window rule is the binding trigger again, so the
					// peer is out of the small-window region this phase serves
					recovering = false
					// an acknowledgement has just been asked for, so the
					// cadence counts its next k from here
					steadySegmentCount = 0
					if self.afterAckClockForTest != nil {
						self.afterAckClockForTest(tcpAckClockHalfWindow)
					}
				} else if 0 < quickackEverySegments && 0 < len(payload) {
					nowNanos := monotonicNanos()
					if outstandingBeforeByteCount == 0 {
						// E3: the flow resumed after a quiet longer than the
						// compression timeout, which returns a peer's stack to
						// slow start with no loss involved.
						if self.tcpBufferSettings.AckCompressTimeout <
							time.Duration(nowNanos-quiescentNanos) {
							enterRecoveryWithLock(false)
						}
					}
					// E2: a new connection's window is ten segments against an
					// advertised half-window of hundreds of kilobytes.
					if 0 < self.tcpBufferSettings.StartQuickackByteCount &&
						ByteCount(self.sendSeq-self.initialSynSeq-1) <
							self.tcpBufferSettings.StartQuickackByteCount {
						enterRecoveryWithLock(false)
					}
					// The counting rule, which is the remedy: inside the phase,
					// acknowledge every k in-order segments. It is the RFC 1122
					// receiver, applied only where the peer's window is small.
					if recovering {
						// arms the burst-end trigger, and re-arms it on every
						// arrival while anything is outstanding. The
						// acknowledgement goroutine reads this timestamp under
						// the same mutex and re-arms its own timer from it, so
						// an arrival costs a store rather than a wake
						// (THROUGHPUTFIX §26.10).
						lastArrivalNanos = nowNanos
						if 0 < recoveryImmediateSegmentCount {
							// the critical path of a recovery is its first
							// round, a single segment that no counting rule can
							// reach; it waits on nothing
							recoveryImmediateSegmentCount -= 1
							recoverySegmentCount = 0
							select {
							case ackSignal <- struct{}{}:
							default:
							}
						} else {
							// Segments, not bytes. What the rule clocks is the
							// peer's acknowledgement-counted growth, one step
							// per acknowledgement received, so the quantity is
							// acknowledgements per segment received; a byte
							// rule against peerMss under-acknowledges a peer
							// whose segments are small. The phase's own exits
							// bound the cost of a run of tiny segments, since
							// such a flow is application limited and leaves by
							// the quiet exit.
							recoverySegmentCount += 1
							if quickackEverySegments <= recoverySegmentCount {
								recoverySegmentCount = 0
								select {
								case ackSignal <- struct{}{}:
								default:
								}
							}
						}
					}
				}
				if sendItem.tcp.fin {
					finAckPacket = finAckWithLock()
				}
			}()

			if sendItem.tcp.fin {
				// The source's FIN closes its direction only. Acknowledge it, then
				// have the writer flush the payload queued before it and
				// half-close the upstream (closeDirection). The upstream's bytes
				// and its FIN go on returning to the source, and this loop goes
				// on taking the source's acknowledgements, retransmissions and
				// reset.
				sendFinAck(finAckPacket)
				finReceived = true
				sourceFin = true
				close(writePayloads)
				writePayloadsClosed = true
				// whatever the reorder buffer still holds lies past the FIN
				for _, reorderItem := range reorderItems {
					returnSendItem(reorderItem)
				}
				clear(reorderItems)
				reorderItems = reorderItems[:0]
				reorderPacketByteCount = 0
				return true
			}

			sendItem = takeReadyReorderItem(nextSeq)
		}
		return true
	}

	// The idle timer is armed once for the established flow rather than per
	// segment: a send moves lastSendNanos, and a fire before IdleTimeout has
	// passed since it re-arms to that point, so a close is never early. The
	// IdleCondition checkpoint taken after the last send still decides the
	// close, so a send or a pure ACK since then defers it a full window.
	idleTimeout := self.egressFlow.idleTimeout(self.tcpBufferSettings.IdleTimeout)
	armIdleTimer := func(timeout time.Duration) {
		idleTimer.Reset(timeout)
		if self.tcpBufferSettings.afterIdleTimerArmForTest != nil {
			self.tcpBufferSettings.afterIdleTimerArmForTest()
		}
	}
	armIdleTimer(idleTimeout)
	lastSendNanos := monotonicNanos()
	checkpointId := self.idleCondition.Checkpoint()
	// The loop ends the flow on a reset, the idle timeout or cancellation. The
	// source's FIN does not end it: the flow ends once both directions have
	// closed (closeDirection).
send:
	for {
		select {
		case <-self.ctx.Done():
			return
		case sendItem := <-self.sendItems:
			self.admissionCapacity.notify()
			if !handleSendItem(sendItem) {
				return
			}
			sendIter += 1
			// opportunistically drain queued send items to reduce wakeups
			for {
				select {
				case sendItem := <-self.sendItems:
					self.admissionCapacity.notify()
					if !handleSendItem(sendItem) {
						return
					}
					sendIter += 1
				default:
					lastSendNanos = monotonicNanos()
					checkpointId = self.idleCondition.Checkpoint()
					continue send
				}
			}
		case <-idleTimer.C:
			if remaining := time.Duration(lastSendNanos + int64(idleTimeout) - monotonicNanos()); 0 < remaining {
				armIdleTimer(remaining)
				continue
			}
			done := false
			func() {
				self.sendMutex.Lock()
				defer self.sendMutex.Unlock()
				if self.idleCondition.Close(checkpointId) {
					// close the sequence
					done = true
				}
			}()
			if done && readWaitsOnSource.Swap(false) {
				// The reader resets the source. The reset has as long to reach
				// it as a write has to make progress, then the flow ends
				// without it.
				closeUpstream()
				armIdleTimer(self.tcpBufferSettings.WriteTimeout)
				continue
			}
			if done {
				// close the sequence
				if self.log.V(2).Enabled() {
					self.log.Infof("[r%d]timeout\n", sendIter)
				}
				return
			}
			// else there pending updates: a full window from now
			lastSendNanos = monotonicNanos()
			checkpointId = self.idleCondition.Checkpoint()
			armIdleTimer(idleTimeout)
		}
	}
}

// Updates the return-path acknowledgment/window. The caller holds mutex.
func (self *TcpSequence) applySendAckWithLock(tcp *parsedTcp) (receiveAckUpdated bool) {
	if tcp.ack &&
		0 <= int32(tcp.ackNumber-self.receiveSeqAck) &&
		0 <= int32(self.receiveSeq-tcp.ackNumber) {
		reopenedPendingReturn := self.receiveWindowSize == 0 && tcp.ackNumber == self.receiveSeqAck
		duplicateAck := tcp.ackNumber == self.receiveSeqAck && self.returnAckWindowSeen &&
			tcp.windowSize == self.returnAckWindow && len(tcp.payload) == 0 && !tcp.syn && !tcp.fin && !tcp.rst
		self.returnAckWindowSeen, self.returnAckWindow = true, tcp.windowSize
		self.acknowledgeReturnWithLock(tcp.ackNumber, duplicateAck)
		if !self.handshakeAcked &&
			0 <= int32(tcp.ackNumber-(self.initialSynSeq+1)) {
			self.handshakeAcked = true
		}
		// ACK generation and upload packetization may run concurrently in the
		// source TCP stack. A pure ACK can therefore arrive with a sequence
		// just ahead of or behind upload payload already delivered here. Its
		// ACK field is independent and must still reopen the return window.
		// Bound it by receiveSeq so a corrupt/future ACK cannot acknowledge
		// bytes this sequence has not emitted.
		if !self.receiveWindowEndSet {
			self.receiveWindowEnd = self.receiveSeqAck + self.receiveWindowSize
			self.receiveWindowEndSet = true
		}

		// A TCP receiver never shrinks the right edge it has already
		// advertised. ACK generation and application reads can produce
		// duplicate window updates concurrently, so their callback order is
		// not a reliable chronology. Preserve the greatest advertised edge:
		// this accepts zero-window closure (the ACK advances to the existing
		// edge), accepts a later reopen (the edge grows), and ignores a stale
		// smaller-window duplicate that arrives after the reopen.
		receiveWindowEnd := tcp.ackNumber + (uint32(tcp.windowSize) << self.receiveWindowScale)
		if 0 < int32(receiveWindowEnd-self.receiveWindowEnd) {
			self.receiveWindowEnd = receiveWindowEnd
		}

		receiveSeqAck := tcp.ackNumber
		receiveWindowSize := uint32(0)
		if 0 < int32(self.receiveWindowEnd-receiveSeqAck) {
			receiveWindowSize = self.receiveWindowEnd - receiveSeqAck
		}
		if self.receiveSeqAck != receiveSeqAck || self.receiveWindowSize != receiveWindowSize {
			self.receiveSeqAck = receiveSeqAck
			self.receiveWindowSize = receiveWindowSize
			receiveAckUpdated = true
		}
		if receiveWindowSize > 0 {
			self.returnPersistPending = false
			if reopenedPendingReturn && self.returnHead < len(self.returnChunks) {
				// The normal reader condition handles unsent data. A retained
				// return (notably FIN emitted at a closed edge) has its own worker.
				self.returnAttempts = 0
				self.returnReopenPending = true
				self.signalReturnRecoveryWithLock()
			}
		}
	}

	return
}

func (self *TcpSequence) Cancel() {
	self.cancel()
	self.admissionCapacity.notify()
}

func (self *TcpSequence) egressState() *egressFlowState {
	return &self.egressFlow
}

// Answers a flow its hook refused with a reset, unless a close already ended
// it. The caller ends the flow.
func (self *TcpSequence) denyEgress() {
	if self.egressFlow.closed.CompareAndSwap(false, true) {
		self.sendEgressReset()
	}
}

// Ends the flow from outside its goroutine, first resetting the source when
// `answer` is set, which needs the SYN taken in. The reset goes before the
// cancel: a dial the cancel ends sends nothing of its own. A delivered flow
// that has written to the host resets the source at the host's sequence
// numbers, which only the flow follows (ip_egress_deliver.go).
func (self *TcpSequence) closeEgress(answer bool) bool {
	if !self.egressFlow.closed.CompareAndSwap(false, true) {
		return false
	}
	if answer && !self.egressFlow.resetDeliveredSource() {
		self.sendEgressReset()
	}
	self.Cancel()
	return true
}

// A reset toward the source on the lane a refused dial's reset takes.
func (self *TcpSequence) sendEgressReset() {
	var rstPacket []byte
	var rstErr error
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		rstPacket, rstErr = self.RstAck()
	}()
	if rstErr == nil {
		self.receivePacket(rstPacket, receiveRecoveryModeRegenerableControl)
	}
}

func (self *TcpSequence) Close() {
	self.flowCloseOnce.Do(func() {
		self.cancel()
		self.admissionCapacity.notify()
		if self.flowCloseCallback != nil {
			self.flowCloseCallback(self.source, self.ipPath)
		}
	})
}

type TcpSendItem struct {
	memory            natMemoryReservation
	admissionCapacity *receiveCapacitySignal
	source            TransferPath
	transferKey       TransferKey
	provideMode       protocol.ProvideMode
	tcp               parsedTcp
	ipPacket          []byte
	// the flow whose uploads count memory, nil when none do
	flowUploads *natFlowUploads
	// Number of already-accepted payload bytes at the front of ipPacket. A
	// crossover segment can overlap the current receive sequence; retaining the
	// offset lets the socket writer forward only its new suffix without copying.
	// At most a packet's payload; 32 bits keep the item's size, which every
	// packet's ledger charge counts (natPacketMemoryByteCount).
	payloadTrimByteCount int32
	// An out-of-order item applies its independent return-path ACK when it first
	// arrives. Draining it after the gap closes must not apply that update twice.
	ackApplied bool
}

type ConnectionState struct {
	source          TransferPath
	provideMode     protocol.ProvideMode
	ipVersion       int
	sourceIp        net.IP
	sourcePort      uint16
	destinationIp   net.IP
	destinationPort uint16

	mutex sync.Mutex

	sendSeq             uint32
	receiveSeq          uint32
	receiveSeqAck       uint32
	receiveWindowSize   uint32
	receiveWindowEnd    uint32
	receiveWindowEndSet bool
	receiveWindowScale  uint32
	enableWindowScale   bool
	windowSize          uint32
	windowScale         uint32
	enableTimestamp     bool
	timestampRecent     uint32
	timestampOffset     uint32
	peerMss             uint32
	// Tests provide an exact timestamp without sleeping. Nil uses elapsed
	// monotonic process time and is a production no-op.
	timestampValueForTest func() uint32
	// encodedWindowSize  uint16

	// cached immutable ip path for this connection (see IpPath). primed at
	// construction, before the sequence goroutines start, so it is written
	// once and then read-only
	ipPath *IpPath

	// reusable backing for the common single-packet DataPackets result.
	// DataPackets is called from one goroutine and its result is consumed
	// before the next call, so the backing can be reused; segmented payloads
	// allocate a fresh slice.
	singleDataPacket [1][]byte

	// pathMtu is the largest packet the source has told us its path toward
	// it can carry (icmp fragmentation-needed / packet-too-big), or zero when
	// nothing has been learned. Read by DataPackets, written from the NAT
	// dispatch goroutine, hence atomic.
	pathMtu atomic.Int32

	userLimited
}

// clampPathMtu lowers the configured mtu to a learned path mtu.
func (self *ConnectionState) clampPathMtu(mtu int) int {
	if pathMtu := int(self.pathMtu.Load()); 0 < pathMtu && pathMtu < mtu {
		return pathMtu
	}
	return mtu
}

// applyPathMtu records a smaller path mtu learned from the source. Never
// grows an existing value, and never goes below the family minimum.
func (self *ConnectionState) applyPathMtu(mtu int) {
	mtu = max(mtu, ipMinimumPathMtu(self.ipVersion))
	for {
		current := self.pathMtu.Load()
		if current != 0 && int(current) <= mtu {
			return
		}
		if self.pathMtu.CompareAndSwap(current, int32(mtu)) {
			return
		}
	}
}

// IpPath returns the immutable ip path for this connection. The path is
// primed at construction and cached; the connection identity (version, ips,
// ports) never changes. A zero-value state (tests) builds a fresh uncached
// path, since the sequence goroutines may race a lazy write.
func (self *ConnectionState) IpPath() *IpPath {
	if self.ipPath != nil {
		return self.ipPath
	}
	return &IpPath{
		Version:         self.ipVersion,
		Protocol:        IpProtocolTcp,
		SourceIp:        self.sourceIp,
		SourcePort:      int(self.sourcePort),
		DestinationIp:   self.destinationIp,
		DestinationPort: int(self.destinationPort),
	}
}

func (self *ConnectionState) encodedWindowSize() uint16 {
	return uint16(min(
		uint32(self.windowSize>>self.windowScale),
		uint32(math.MaxUint16),
	))
}

// Returns a nonzero millisecond timestamp for RFC 7323 packets. TCP compares
// these values modulo 32 bits, so process-relative monotonic time is enough.
func (self *ConnectionState) timestampValue() uint32 {
	if self.timestampValueForTest != nil {
		return self.timestampValueForTest()
	}
	return self.timestampOffset + uint32(time.Since(tcpTimestampEpoch)/time.Millisecond) + 1
}

// Tracks the newest timestamp observed from the source. The sequence mutex
// must be held. Reordered older packets do not move the echoed value backward.
func (self *ConnectionState) updateTimestampRecentWithLock(tcp *parsedTcp) {
	if !self.enableTimestamp || !tcp.enableTimestamp {
		return
	}
	// RFC 7323 updates the recent timestamp only when the segment begins at or
	// before the greatest cumulative acknowledgement already sent. A future
	// out-of-order segment is reconsidered when its gap closes; accepting its
	// timestamp here would move the echo clock ahead of the receive frontier.
	if 0 < int32(tcp.seq-self.sendSeq) {
		return
	}
	if self.timestampRecent == 0 || 0 <= int32(tcp.timestampValue-self.timestampRecent) {
		self.timestampRecent = tcp.timestampValue
	}
}

// SynAck builds the syn-ack for the connect handshake into a single pool
// buffer, advertising the mss and negotiated window/timestamp extensions.
func (self *ConnectionState) SynAck(mtu int) ([]byte, error) {
	return self.synAckWithSequence(mtu, self.receiveSeq)
}

// synAckWithSequence builds a SYN-ACK at the original handshake sequence.
// The ordinary first-send path passes receiveSeq; a retransmission passes the
// preserved initial value after receiveSeq has advanced past SYN's sequence
// byte.
func (self *ConnectionState) synAckWithSequence(mtu int, sequence uint32) ([]byte, error) {
	var ipHeaderByteCount int
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	}

	// MSS (kind 2, length 4), optional window scale (kind 3, length 3), and
	// timestamp (kind 8, length 10), zero padded to a header word.
	optionsByteCount := 4
	if self.enableWindowScale {
		optionsByteCount += 3
	}
	if self.enableTimestamp {
		optionsByteCount += 10
	}
	paddedOptionsByteCount := (optionsByteCount + 3) &^ 3

	tcpHeaderByteCount := TcpHeaderSizeWithoutExtensions + paddedOptionsByteCount
	packet := MessagePoolGet(ipHeaderByteCount + tcpHeaderByteCount)
	switch self.ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	case 6:
		writeIpv6Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	}

	tcp := packet[ipHeaderByteCount:]
	binary.BigEndian.PutUint16(tcp[0:2], uint16(self.destinationPort))
	binary.BigEndian.PutUint16(tcp[2:4], uint16(self.sourcePort))
	binary.BigEndian.PutUint32(tcp[4:8], sequence)
	binary.BigEndian.PutUint32(tcp[8:12], self.sendSeq)
	tcp[12] = byte(tcpHeaderByteCount/4) << 4
	tcp[13] = tcpFlagSyn | tcpFlagAck
	// RFC 7323 applies the negotiated scale only after the handshake. A SYN's
	// Window field is always the literal, unscaled 16-bit value.
	binary.BigEndian.PutUint16(tcp[14:16], uint16(min(self.windowSize, uint32(math.MaxUint16))))
	// checksum, set below
	tcp[16] = 0
	tcp[17] = 0
	// urgent
	tcp[18] = 0
	tcp[19] = 0
	options := tcp[TcpHeaderSizeWithoutExtensions:]
	clear(options)
	// advertise the mss so the source does not segment to a conservative default
	options[0] = 2
	options[1] = 4
	binary.BigEndian.PutUint16(options[2:4], uint16(mtu-ipHeaderByteCount-TcpHeaderSizeWithoutExtensions))
	optionIndex := 4
	if self.enableTimestamp {
		options[optionIndex] = 8
		options[optionIndex+1] = 10
		binary.BigEndian.PutUint32(options[optionIndex+2:optionIndex+6], self.timestampValue())
		binary.BigEndian.PutUint32(options[optionIndex+6:optionIndex+10], self.timestampRecent)
		optionIndex += 10
	}
	if self.enableWindowScale {
		if self.enableTimestamp {
			options[optionIndex] = 1
			optionIndex += 1
		}
		options[optionIndex] = 3
		options[optionIndex+1] = 3
		options[optionIndex+2] = byte(self.windowScale)
	}
	binary.BigEndian.PutUint16(tcp[16:18], transportChecksum(ipProtocolNumberTcp, self.destinationIp, self.sourceIp, tcp))
	return packet, nil
}

func (self *ConnectionState) PureAck() ([]byte, error) {
	return self.tcpPacket(tcpFlagAck, self.receiveSeq, nil), nil
}

func (self *ConnectionState) FinAck() ([]byte, error) {
	return self.tcpPacket(tcpFlagAck|tcpFlagFin, self.receiveSeq, nil), nil
}

func (self *ConnectionState) RstAck() ([]byte, error) {
	return self.tcpPacket(tcpFlagAck|tcpFlagRst, self.receiveSeq, nil), nil
}

func (self *ConnectionState) DataPackets(payload []byte, n int, mtu int) ([][]byte, error) {
	var ipHeaderByteCount int
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	}
	headerByteCount := ipHeaderByteCount + TcpHeaderSizeWithoutExtensions
	if self.enableTimestamp {
		headerByteCount += tcpTimestampOptionByteCount
	}

	mtu = self.clampPathMtu(mtu)
	packetByteCount := mtu - headerByteCount
	if self.peerMss != 0 {
		optionByteCount := headerByteCount - ipHeaderByteCount - TcpHeaderSizeWithoutExtensions
		packetByteCount = min(packetByteCount, int(self.peerMss)-optionByteCount)
	}
	packetByteCount = max(1, packetByteCount)
	if n <= packetByteCount {
		// reuse the single-packet backing for the common unsegmented case
		// (see singleDataPacket); the result is consumed before the next call
		self.singleDataPacket[0] = self.tcpPacket(tcpFlagAck, self.receiveSeq, payload[0:n])
		return self.singleDataPacket[:], nil
	}
	// segment
	packets := make([][]byte, 0, (n+packetByteCount-1)/packetByteCount)
	for i := 0; i < n; {
		j := min(i+packetByteCount, n)
		packets = append(packets, self.tcpPacket(tcpFlagAck, self.receiveSeq+uint32(i), payload[i:j]))
		i = j
	}
	return packets, nil
}

// builds a tcp packet from the stream destination to the stream source
// into a single pool buffer. the ack number is always set.
func (self *ConnectionState) tcpPacket(flags byte, seq uint32, payload []byte) []byte {
	var ipHeaderByteCount int
	switch self.ipVersion {
	case 4:
		ipHeaderByteCount = Ipv4HeaderSizeWithoutExtensions
	case 6:
		ipHeaderByteCount = Ipv6HeaderSize
	}

	tcpHeaderByteCount := TcpHeaderSizeWithoutExtensions
	if self.enableTimestamp {
		tcpHeaderByteCount += tcpTimestampOptionByteCount
	}
	packet := MessagePoolGet(ipHeaderByteCount + tcpHeaderByteCount + len(payload))
	switch self.ipVersion {
	case 4:
		writeIpv4Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	case 6:
		writeIpv6Header(packet, ipProtocolNumberTcp, self.destinationIp, self.sourceIp)
	}

	tcp := packet[ipHeaderByteCount:]
	binary.BigEndian.PutUint16(tcp[0:2], uint16(self.destinationPort))
	binary.BigEndian.PutUint16(tcp[2:4], uint16(self.sourcePort))
	binary.BigEndian.PutUint32(tcp[4:8], seq)
	binary.BigEndian.PutUint32(tcp[8:12], self.sendSeq)
	tcp[12] = byte(tcpHeaderByteCount/4) << 4
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:16], self.encodedWindowSize())
	// checksum, set below
	tcp[16] = 0
	tcp[17] = 0
	// urgent
	tcp[18] = 0
	tcp[19] = 0
	options := tcp[TcpHeaderSizeWithoutExtensions:tcpHeaderByteCount]
	optionIndex := 0
	if self.enableTimestamp {
		options[optionIndex] = 1
		options[optionIndex+1] = 1
		options[optionIndex+2] = 8
		options[optionIndex+3] = 10
		binary.BigEndian.PutUint32(options[optionIndex+4:optionIndex+8], self.timestampValue())
		binary.BigEndian.PutUint32(options[optionIndex+8:optionIndex+12], self.timestampRecent)
		optionIndex += tcpTimestampOptionByteCount
	}
	copy(tcp[tcpHeaderByteCount:], payload)
	binary.BigEndian.PutUint16(tcp[16:18], transportChecksum(ipProtocolNumberTcp, self.destinationIp, self.sourceIp, tcp))
	return packet
}

func DefaultRemoteUserNatProviderSettings() *RemoteUserNatProviderSettings {
	return DefaultRemoteUserNatProviderSettingsWithMemoryTarget(0)
}

// DefaultRemoteUserNatProviderSettingsWithMemoryTarget sizes the provider
// wrapper from the owner's provider memory target. 0 keeps the legacy
// process-budget-scaled bounds.
func DefaultRemoteUserNatProviderSettingsWithMemoryTarget(targetByteCount ByteCount) *RemoteUserNatProviderSettings {
	// bounds the per-source return provide mode map (see
	// `recordSourceProvideMode`): derived from the provider memory target
	// when set (~1 KiB of target per tracked source), else scaled by the
	// process memory budget
	maxSourceCount := MemoryScaledCount(8192, 1024)
	if 0 < targetByteCount {
		maxSourceCount = max(1024, int(targetByteCount/kib(1)))
	}
	return &RemoteUserNatProviderSettings{
		WriteTimeout:            30 * time.Second,
		UdpTransferNoAck:        true,
		ReturnSendRetryTimeout:  10 * time.Millisecond,
		ReturnSendWorkerCount:   8,
		ReturnSendQueueSize:     MemoryScaledCount(256, 64),
		ProtocolVersion:         DefaultProtocolVersion,
		SecurityPolicyGenerator: DefaultProviderSecurityPolicyWithStats,
		SmtpGuardSettings:       DefaultSmtpGuardSettings(),
		EventEpoch:              1 * time.Second,
		MaxSourceCount:          maxSourceCount,
		IngressDispatchTimeout:  0,

		// twice Transfer's own acknowledgement bound (`SendBufferSettings
		// .AckTimeout`), and above every acknowledgement gap the shipped tree
		// has been measured to produce (THROUGHPUTFIX §10.3)
		ReturnSendAbandonTimeout: 120 * time.Second,
		// a client lost without its final reports (an iOS extension killed
		// for memory, a phone offline at a restart) otherwise holds the
		// shared resend budget for ReturnSendAbandonTimeout, and every other
		// client of the provider gets one message per round trip meanwhile;
		// a live client acknowledges well within this on any working path
		ReturnSendContendedAbandonTimeout: 10 * time.Second,
	}
}

type RemoteUserNatProviderSettings struct {
	WriteTimeout time.Duration
	// UdpTransferNoAck defaults to true and selects datagram Transfer delivery
	// for actual UDP socket returns. The socket reader still reserves bounded
	// ownership before reading and retries a refused local handoff. Successful
	// route writes do not imply peer receipt and are never source-ACK evidence.
	// Set this to the same value
	// as MultiClientSettings.UdpTransferNoAck for a symmetric UDP policy.
	// Borrowed public callbacks and ICMP retain their existing policy.
	UdpTransferNoAck bool
	// ReturnSendRetryTimeout is the strict pacing floor between failed TCP
	// sender admissions. Zero retains the default.
	ReturnSendRetryTimeout time.Duration

	// ReturnSendAbandonTimeout bounds how long a source whose socket-owned
	// TCP return is parked may go without acknowledging any of the provider's
	// returns to it before it is treated as unreachable and released, then
	// readmitted (THROUGHPUTFIX §10). The clock is per source and advances
	// only on the destination's acknowledgements, so a client that
	// acknowledges anything, however slowly and however many flows it has
	// parked, is never released, and an admitted item never restarts it.
	// Time the provider spends without a transport is not counted, and
	// nothing is released while the backend is degraded, when the return
	// may have no contract. The check runs before an attempt and after a
	// failed one, and an attempt may wait WriteTimeout, so a release lands
	// up to WriteTimeout later. A non-positive value retries until the
	// source or provider closes.
	ReturnSendAbandonTimeout time.Duration
	// ReturnSendContendedAbandonTimeout is the same release with a shorter
	// bound, for when the source's silence costs other clients: the shared
	// resend budget of the provider's client alone holds a send sequence to
	// a destination that is not silent itself, one with room in its window
	// and none in the pool (ClientSendRecoveryStatsSnapshot
	// .ResendBudgetRefusalCount counts those waits). Then a source with
	// socket-owned returns outstanding whose acknowledgements have been
	// silent this long is released and readmitted as above, parked or not,
	// since a client that vanished holds its share of the budget until it is
	// released. The clock is the same per source evidence, so any
	// acknowledgement restarts it and a slow client that acknowledges is never
	// released. A source contending only with itself or with other silent
	// sources, as when the provider's own path stalls, and every source while
	// nothing contends, keeps ReturnSendAbandonTimeout. Time without a
	// transport is not counted, and nothing is released while the backend is
	// degraded. The client's notice wakes the check and, while contention
	// lasts, so does the time the next silent source reaches this bound, so a
	// release lands this long after a source's last acknowledgement or when
	// contention starts, whichever is later. Ten seconds is far beyond a live
	// client's acknowledgement gaps and far below the two minutes the other
	// clients would otherwise get one message per round trip for. A
	// non-positive value disables it.
	ReturnSendContendedAbandonTimeout time.Duration

	// ReturnSendWorkerCount is the number of datagram sender shards used after
	// the local NAT's borrowed-packet callback. Zero retains the default.
	ReturnSendWorkerCount int

	// ReturnSendQueueSize is the aggregate datagram item capacity divided
	// across return sender shards. Zero retains the default.
	ReturnSendQueueSize int

	ProtocolVersion int

	SecurityPolicyGenerator func(context.Context, *SecurityPolicyStatsCollector) SecurityPolicy
	// The bounds of the provider's own smtp guard, which checks the clients'
	// TCP/465 and 587 egress, and their alternate submission ports'
	// (smtpStandardPort), before any other policy, including each client's
	// mail connection limit (SmtpGuardSettings.MaxOwnerConnectionCount). Nil
	// is DefaultSmtpGuardSettings at the guard's first inspection.
	SmtpGuardSettings *SmtpGuardSettings

	// Prefixes the provider's built-in policy judges public unicast, its
	// `CfaaSecurityPolicySettings.PublicUnicastPrefixes`: the policy a
	// memory-bounded provider builds itself, and the default generator's,
	// take them. A custom generator's policy names its own, and these are not
	// read. Empty, the default, changes nothing.
	PublicUnicastPrefixes []netip.Prefix

	// epoch to flush packet stats events to listeners
	EventEpoch time.Duration

	// the maximum number of sources tracked for return provide modes.
	// 0 is no limit.
	MaxSourceCount int

	// IngressDispatchTimeout is retained for settings compatibility. Provider
	// ClientReceive always uses a zero-timeout NAT handoff because receive
	// callbacks may not block.
	IngressDispatchTimeout time.Duration

	// ReturnSendObserver is a nil-by-default integration seam that publishes one
	// Started/Completed pair for every provider return item. Completed follows
	// final send/drop accounting. It must not block; a panic is recovered and
	// logged without stopping return processing.
	ReturnSendObserver func(RemoteUserNatProviderReturnSendObservation)

	// SourceLifecycleSaturated reports once, when a source is to be noted as
	// gone, every note is taken, and no noted source is cleaned up yet. The
	// owner must schedule replacement and return promptly; provider callbacks
	// never join their own Client tree.
	SourceLifecycleSaturated func()

	// ShareLimiter, when set, paces every return the provider sends to the
	// clients it serves to the limiter's rate, the owner's maximum sharing
	// speed (provider_share_limiter.go). The owner keeps the limiter and
	// changes its rate in place. Nil does not pace.
	ShareLimiter *ProviderShareLimiter
}

// RemoteUserNatProviderReturnSendPhase identifies exact item admission and
// terminal send disposition boundaries.
type RemoteUserNatProviderReturnSendPhase uint8

const (
	// RemoteUserNatProviderReturnSendPhaseStarted publishes before queue
	// admission is attempted, so every item has an observable disposition.
	RemoteUserNatProviderReturnSendPhaseStarted RemoteUserNatProviderReturnSendPhase = iota + 1
	// RemoteUserNatProviderReturnSendPhaseCompleted publishes after cumulative
	// success or failure accounting for the same token.
	RemoteUserNatProviderReturnSendPhaseCompleted
)

// A comparable value identifies one authenticated peer's IP flow without
// retaining packet buffers or transport-route state. Valid is false when the
// first packet cannot be parsed; DestinationId still identifies its peer.
type RemoteUserNatProviderReturnFlowKey struct {
	DestinationId   Id
	SourceIp        [16]byte
	DestinationIp   [16]byte
	Protocol        IpProtocol
	SourcePort      uint16
	DestinationPort uint16
	IpVersion       uint8
	Valid           bool
}

// RemoteUserNatProviderReturnSendObservation identifies one return item's
// admission attempt and final disposition without cumulative-counter polling.
type RemoteUserNatProviderReturnSendObservation struct {
	Phase           RemoteUserNatProviderReturnSendPhase
	Token           uint64
	FlowKey         RemoteUserNatProviderReturnFlowKey
	PacketCount     int
	PacketByteCount ByteCount
	Sent            bool
	// Whether a TCP flow's own worker returns the item, and so offers it until
	// it is sent, or until the flow, its source or the provider ends. Any other
	// item is refused as soon as there is no room for it. Started only.
	Retained bool
	// What the item's first packet carries when it is TCP. Started only.
	Tcp RemoteUserNatProviderReturnTcp
}

// RemoteUserNatProviderReturnTcp is what one TCP segment asks and
// acknowledges. Zero for a packet that is not TCP.
type RemoteUserNatProviderReturnTcp struct {
	Syn               bool
	Ack               bool
	Fin               bool
	Rst               bool
	AckSequenceNumber uint32
	PayloadByteCount  int
}

// Cumulative admission and downstream-capacity failures remain separate from
// security-policy Block packet statistics.
type ProviderCongestionDrops struct {
	IngressNatPacketCount  int64
	IngressNatByteCount    ByteCount
	ReturnQueuePacketCount int64
	ReturnQueueByteCount   ByteCount
	ReturnSendPacketCount  int64
	ReturnSendByteCount    ByteCount
}

// Atomic provider congestion counters are safe at callback and sender-worker
// boundaries without adding a shared provider lock to either hot path.
type providerCongestionDropCounters struct {
	ingressNatPacketCount  atomic.Int64
	ingressNatByteCount    atomic.Int64
	returnQueuePacketCount atomic.Int64
	returnQueueByteCount   atomic.Int64
	returnSendPacketCount  atomic.Int64
	returnSendByteCount    atomic.Int64
}

// Returns one stable-enough cumulative snapshot of independent atomics.
func (self *providerCongestionDropCounters) snapshot() ProviderCongestionDrops {
	return ProviderCongestionDrops{
		IngressNatPacketCount:  self.ingressNatPacketCount.Load(),
		IngressNatByteCount:    ByteCount(self.ingressNatByteCount.Load()),
		ReturnQueuePacketCount: self.returnQueuePacketCount.Load(),
		ReturnQueueByteCount:   ByteCount(self.returnQueueByteCount.Load()),
		ReturnSendPacketCount:  self.returnSendPacketCount.Load(),
		ReturnSendByteCount:    ByteCount(self.returnSendByteCount.Load()),
	}
}

// Records packets rejected by the zero-timeout provider-to-NAT handoff.
func (self *providerCongestionDropCounters) addIngressNat(packetCount int, byteCount ByteCount) {
	self.ingressNatPacketCount.Add(int64(packetCount))
	self.ingressNatByteCount.Add(int64(byteCount))
}

// Records packet shares rejected by a full datagram queue or closed return
// admission.
func (self *providerCongestionDropCounters) addReturnQueue(packetCount int, byteCount ByteCount) {
	self.returnQueuePacketCount.Add(int64(packetCount))
	self.returnQueueByteCount.Add(int64(byteCount))
}

// Records return packets rejected by the downstream client send buffer.
func (self *providerCongestionDropCounters) addReturnSend(packetCount int, byteCount ByteCount) {
	self.returnSendPacketCount.Add(int64(packetCount))
	self.returnSendByteCount.Add(int64(byteCount))
}

// providerReturnItem owns packet shares once the local NAT callback hands them
// to provider return processing. Exactly one of packet or packets is set.
type providerReturnItem struct {
	memory          natMemoryReservation
	source          TransferPath
	transferKey     TransferKey
	provideMode     protocol.ProvideMode
	recoveryMode    receiveRecoveryMode
	ipProtocol      IpProtocol
	packet          []byte
	packets         [][]byte
	packetByteCount ByteCount
	batch           bool
	schedulingKey   sendSchedulingKey
	observer        func(RemoteUserNatProviderReturnSendObservation)
	observerToken   uint64
	observerFlowKey RemoteUserNatProviderReturnFlowKey
	// afterRelease runs only after this item's packet ownership has reached a
	// terminal disposition. Rare control-plane telemetry uses it to stay
	// behind a synthesized TCP reset instead of competing with that reset for
	// the same bounded send-sequence slot.
	afterRelease func()
	// A rare payload-orphan reset holds the exact incoming receipt until its
	// reliable return is acknowledged. Nil on every ordinary return. Before
	// Transfer admission this item owns failure completion; after admission
	// its ACK target owns completion independently of the pooled item.
	terminalReset *providerTerminalResetAckTarget
	// sourceLifecycle keeps the exact source behind the terminal verdict gate
	// until this queued or in-flight return reaches final disposition.
	sourceLifecycle *providerSourceLifecycle
	// The immutable originating generation and its temporary admission link.
	// Neither is selected by a tuple lookup after the return callback begins.
	flowContext          context.Context
	sendAdmissionContext context.Context
}

// One sender-worker result exposes the exact completed accounting edge to
// deterministic tests without polling cumulative counters.
type providerReturnSendResult struct {
	packetCount     int
	packetByteCount ByteCount
	sent            bool
}

// safeReturnSendObserve keeps optional integration code from terminating a
// NAT callback or its ordered provider return worker.
func safeReturnSendObserve(
	observer func(RemoteUserNatProviderReturnSendObservation),
	observation RemoteUserNatProviderReturnSendObservation,
) {
	if observer == nil {
		return
	}
	HandleError(func() {
		observer(observation)
	})
}

// Allocates a nonzero token even across the atomic counter's wrap boundary.
func (self *RemoteUserNatProvider) nextReturnSendToken() uint64 {
	for {
		token := self.nextReturnSendObserverToken.Add(1)
		if token != 0 {
			return token
		}
	}
}

// Observers only. Normalizes IPv4 into the first four address bytes and IPv6
// into all sixteen. The IP version keeps those representations distinct. A nil
// path is a packet that could not be parsed.
func remoteUserNatProviderReturnFlowKey(
	destinationId Id,
	ipPath *IpPath,
) RemoteUserNatProviderReturnFlowKey {
	key := RemoteUserNatProviderReturnFlowKey{DestinationId: destinationId}
	if ipPath == nil || destinationId == (Id{}) ||
		ipPath.SourcePort < 0 || 65535 < ipPath.SourcePort ||
		ipPath.DestinationPort < 0 || 65535 < ipPath.DestinationPort {
		return key
	}
	var sourceIp net.IP
	var destinationIp net.IP
	switch ipPath.Version {
	case 4:
		sourceIp = ipPath.SourceIp.To4()
		destinationIp = ipPath.DestinationIp.To4()
	case 6:
		sourceIp = ipPath.SourceIp.To16()
		destinationIp = ipPath.DestinationIp.To16()
	default:
		return key
	}
	if sourceIp == nil || destinationIp == nil || ipPath.Protocol == IpProtocolUnknown {
		return key
	}
	copy(key.SourceIp[:], sourceIp)
	copy(key.DestinationIp[:], destinationIp)
	key.Protocol = ipPath.Protocol
	key.SourcePort = uint16(ipPath.SourcePort)
	key.DestinationPort = uint16(ipPath.DestinationPort)
	key.IpVersion = uint8(ipPath.Version)
	key.Valid = true
	return key
}

// Captures the configured observer and publishes exactly one Started phase.
func (self *RemoteUserNatProvider) beginReturnSendObservation(item *providerReturnItem) {
	observer := self.settings.ReturnSendObserver
	if observer == nil || item.observerToken != 0 {
		return
	}
	item.observer = observer
	item.observerToken = self.nextReturnSendToken()
	ipPath, _ := ParseIpPath(item.firstPacket())
	item.observerFlowKey = remoteUserNatProviderReturnFlowKey(item.source.SourceId, ipPath)
	observation := RemoteUserNatProviderReturnSendObservation{
		Phase:           RemoteUserNatProviderReturnSendPhaseStarted,
		Token:           item.observerToken,
		FlowKey:         item.observerFlowKey,
		PacketCount:     item.packetCount(),
		PacketByteCount: item.packetByteCount,
		Retained:        item.recoveryMode.waitsForProviderReturnAdmission(),
	}
	if ipPath != nil && ipPath.Protocol == IpProtocolTcp {
		observation.Tcp = RemoteUserNatProviderReturnTcp{
			Syn:               ipPath.Syn,
			Ack:               ipPath.Ack,
			Fin:               ipPath.Fin,
			Rst:               ipPath.Rst,
			AckSequenceNumber: ipPath.AckSequenceNumber,
			PayloadByteCount:  ipPath.TcpPayloadByteCount,
		}
	}
	safeReturnSendObserve(observer, observation)
}

// Completion is the final exported observer publication for one admitted item.
func (self *RemoteUserNatProvider) completeReturnSendObservation(
	item *providerReturnItem,
	result providerReturnSendResult,
) {
	observer := item.observer
	token := item.observerToken
	flowKey := item.observerFlowKey
	item.observer = nil
	item.observerToken = 0
	item.observerFlowKey = RemoteUserNatProviderReturnFlowKey{}
	if observer == nil || token == 0 {
		return
	}
	safeReturnSendObserve(observer, RemoteUserNatProviderReturnSendObservation{
		Phase:           RemoteUserNatProviderReturnSendPhaseCompleted,
		Token:           token,
		FlowKey:         flowKey,
		PacketCount:     result.packetCount,
		PacketByteCount: result.packetByteCount,
		Sent:            result.sent,
	})
}

// Actual sender attempts also retain the older private deterministic hook.
func (self *RemoteUserNatProvider) observeReturnSend(
	item *providerReturnItem,
	result providerReturnSendResult,
) {
	self.completeReturnSendObservation(item, result)
	if self.afterReturnSendForTest != nil {
		self.afterReturnSendForTest(result)
	}
}

// packetCount reports the number of packet shares owned by this queue item.
func (self *providerReturnItem) packetCount() int {
	if self.batch {
		return len(self.packets)
	}
	return 1
}

// firstPacket returns the flow tuple used to select an ordered sender shard.
func (self *providerReturnItem) firstPacket() []byte {
	if self.packet != nil {
		return self.packet
	}
	if 0 < len(self.packets) {
		return self.packets[0]
	}
	return nil
}

// returnPackets releases packet shares that have not moved into a send pack.
func (self *providerReturnItem) returnPackets() {
	if self.packet != nil {
		MessagePoolReturn(self.packet)
		self.packet = nil
	}
	for packetIndex, packet := range self.packets {
		MessagePoolReturn(packet)
		self.packets[packetIndex] = nil
	}
	self.packets = self.packets[:0]
}

// Dedicated TCP callbacks link their originating generation to the exact
// source cancellation boundary. Unlinked fixtures keep the provider fallback.
func (self *providerReturnItem) sendContext(fallback context.Context) context.Context {
	if self.sendAdmissionContext != nil {
		return self.sendAdmissionContext
	}
	if self.sourceLifecycle != nil {
		return self.sourceLifecycle.ctx
	}
	return fallback
}

// One source gate linearizes callback admission with a terminal Reliability
// verdict. Healthy gates are reclaimed at the final admission; a terminal gate
// is the note that its source is gone, and remains until the provider needs
// the note for another source (takeCleanedSourceWithLock).
type providerSourceLifecycle struct {
	sourceId   Id
	ctx        context.Context
	cancel     context.CancelFunc
	admissions *lifecycleAdmission
	terminal   bool
	// Whether it holds one of the places, or only what a return brought with its
	// workspace (acquireReturnSourceLifecycle). Guarded by the provider's lock.
	placed bool
	// nothing of a terminal source is left in the NAT or in Transfer
	cleaned bool
	// Terminal lifecycles are their own pending cleanup nodes, and after it the
	// nodes of the line in which they are forgotten, so the status path
	// allocates no second capacity-sized queue.
	retirementNext *providerSourceLifecycle
	// the source's acknowledgement evidence, kept by the provider across the
	// source's lifecycles (THROUGHPUTFIX §10); nil on a terminal lifecycle
	evidence *sourceAckEvidence
}

// The acknowledgement evidence of one source (THROUGHPUTFIX §10): the
// provider's own record that its socket-owned returns to that client are
// deliverable. It outlives the source's lifecycles, which are reclaimed
// whenever the source has no admitted producer, so an acknowledgement that
// arrives between a flow's items still lands on the source. Bounded with the
// provider's other per-source maps. All times are monotonicNanos, and every
// field is atomic: the acknowledgement path is the send sequence goroutine,
// the readers are parked return producers.
type sourceAckEvidence struct {
	// socket-owned returns admitted to Transfer and not yet acknowledged or
	// failed, and when that count last rose from zero. While something is
	// outstanding, silence accrues from there or from the last
	// acknowledgement, whichever is later, so a further admission never
	// restarts it.
	outstanding           atomic.Int64
	outstandingSinceNanos atomic.Int64
	// when a producer first found its return unadmitted with nothing
	// outstanding, which is the only silence there is then; cleared by an
	// admission
	parkedSinceNanos atomic.Int64
	// when the destination last acknowledged one of the source's returns, or
	// a chunk of one
	lastAckNanos atomic.Int64
	// when a parked producer last found the provider without a transport,
	// since the provider's own silence is no evidence about the client
	carrierAbsentNanos atomic.Int64
	// runs in the admitting producer once outstanding includes its item;
	// nil in production, and fixed when the evidence is created
	afterAdmittedCountForTest func()
	// the provider's returnSendNowForTest when the evidence was created, so
	// every stamp and every check read one clock; nil in production
	nowForTest func() time.Time
}

// `sendAckTarget` for the source's socket-owned returns: one fewer
// outstanding, and on success the destination is reachable now. One clock
// read and two atomic operations per acknowledged item.
func (self *sourceAckEvidence) sendAckResult(value ByteCount, err error) {
	if self == nil {
		return
	}
	for {
		count := self.outstanding.Load()
		if count <= 0 || self.outstanding.CompareAndSwap(count, count-1) {
			break
		}
	}
	if err == nil {
		self.lastAckNanos.Store(self.nowNanos())
	}
}

// `sendAckProgressTarget`: the destination acknowledged a chunk of one of the
// source's returns, so it is reachable now, though the return is not done.
func (self *sourceAckEvidence) sendAckProgress() {
	if self == nil {
		return
	}
	self.lastAckNanos.Store(self.nowNanos())
}

// The evidence clock: monotonicNanos, or the test clock it was created with.
func (self *sourceAckEvidence) nowNanos() int64 {
	if self.nowForTest != nil {
		return int64(self.nowForTest().Sub(monotonicEpoch))
	}
	return monotonicNanos()
}

// One more socket-owned return admitted to Transfer. A rise from zero stores
// its stamp before the count that makes silence read it. Published the other
// way round, a parked sibling's check between the two measured from the
// previous rise, or from zero, the process start, and released a live source
// on its first admission.
func (self *sourceAckEvidence) admitted(nowNanos int64) {
	for {
		count := self.outstanding.Load()
		if count <= 0 {
			self.outstandingSinceNanos.Store(nowNanos)
		}
		if self.outstanding.CompareAndSwap(count, count+1) {
			break
		}
	}
	if self.afterAdmittedCountForTest != nil {
		self.afterAdmittedCountForTest()
	}
	self.parkedSinceNanos.Store(0)
}

// A producer found its return unadmitted. With nothing outstanding the start
// of that stall is the clock's floor, recorded once.
func (self *sourceAckEvidence) parked(nowNanos int64) {
	if self.outstanding.Load() <= 0 {
		self.parkedSinceNanos.CompareAndSwap(0, nowNanos)
	}
}

// How long the destination has acknowledged nothing while the provider had a
// return outstanding or parked for it and a carrier to deliver on: since the
// latest of the last acknowledgement, the outstanding count last rising from
// zero (or, with nothing outstanding, the stall's start), and the last
// observed carrier absence.
func (self *sourceAckEvidence) silence(nowNanos int64) time.Duration {
	var sinceNanos int64
	if 0 < self.outstanding.Load() {
		sinceNanos = self.outstandingSinceNanos.Load()
	} else {
		sinceNanos = self.parkedSinceNanos.Load()
		if sinceNanos == 0 {
			return 0
		}
	}
	floorNanos := max(
		sinceNanos,
		self.lastAckNanos.Load(),
		self.carrierAbsentNanos.Load(),
	)
	return time.Duration(nowNanos - floorNanos)
}

// The process-relative monotonic clock behind the evidence stamps, so a
// wall-clock step on the host cannot read as a silent client.
var monotonicEpoch = time.Now()

func monotonicNanos() int64 {
	return int64(time.Since(monotonicEpoch))
}

type RemoteUserNatProvider struct {
	memory                   natMemoryReservation
	retainedMemoryBudget     *TransferMemoryBudget
	tcpReturnMemory          *TransferMemoryBudget
	ingressControlMemory     *TransferMemoryBudget
	ingressMemory            *TransferMemoryBudget
	memoryOperations         *lifecycleAdmission
	fixedMemoryOwners        atomic.Int64
	packetStatsWorkers       sync.WaitGroup
	packetStatsSubscriptions map[int]*providerStatsSubscription
	ctx                      context.Context
	client                   *Client
	cancel                   context.CancelFunc
	localUserNat             *LocalUserNat
	securityPolicy           SecurityPolicy
	// Immutable provider identity sent to each authenticated source on its
	// first packet. The policy digest is computed once at construction, never
	// on a packet hot path.
	buildVersion             string
	securityPolicyHash       string
	securityPolicyGeneration uint64
	// Defense in depth at the exit. Client and provider policies are
	// intentionally independent, and multiple tunnel clients can share an IP
	// tuple, so smtpEgressGuard namespaces its state by the authenticated source.
	smtpIngressGuard     smtpEgressGuard
	ingressIpv4Fragments ipv4FragmentGate
	egressIpv4Fragments  ipv4FragmentGate
	settings             *RemoteUserNatProviderSettings
	localUserNatUnsub    func()
	clientUnsub          func()
	contractStatusUnsub  func()
	// Joins an inline status callback captured by ContractManager before the
	// callback was unsubscribed. The callback only closes one source gate and
	// appends its existing lifecycle node to the fixed-worker pending list.
	contractStatusAdmissions *lifecycleAdmission

	// cumulative packet counts relayed for remote clients, in the same
	// direction convention as the contracts: ingress is traffic received from
	// the tunnel (remote clients' egress), egress is the return into the tunnel
	packetStatsCounters         *packetStatsCounters
	packetStatsChange           *packetStatsChange
	packetStatsCallbacks        *CallbackList[PacketStatsFunction]
	congestionDrops             providerCongestionDropCounters
	nextReturnSendObserverToken atomic.Uint64

	// the return provide mode recorded per source (see recordSourceProvideMode),
	// so the return path can echo it. A source on the same network sends under
	// ProvideMode_Network and its return traffic should also be network mode,
	// which skips the public security rules and forgoes the companion contract.
	stateLock         sync.Mutex
	sourceProvideMode map[Id]protocol.ProvideMode
	// sourceDiagnostics holds source-scoped block counters and the publication
	// generation. It is bounded and evicted with sourceProvideMode.
	sourceDiagnostics map[Id]*providerSourceDiagnostics
	// sourceP2pPriorityRefresh rate-limits Network-peer admission promotion
	// on the provider packet path. Entries are bounded with
	// sourceProvideMode and removed on the same arbitrary safe eviction.
	sourceP2pPriorityRefresh map[Id]time.Time
	// sourceAckEvidences is the per-source acknowledgement evidence behind
	// the abandon decision (THROUGHPUTFIX §10): created with a source's first
	// lifecycle, bounded by MaxSourceCount with the same arbitrary eviction,
	// removed on an authoritative disconnect
	sourceAckEvidences map[Id]*sourceAckEvidence
	// sourceLifecycles contains only active healthy sources and the terminal
	// notes of sources that are gone. Healthy entries disappear at their final
	// admission; a terminal entry stays until another source needs its note.
	// The two kinds are bounded apart (sourcePlacesTakenWithLock).
	sourceLifecycles    map[Id]*providerSourceLifecycle
	terminalSourceCount int
	// the noted sources that are cleaned up, in the order they were
	cleanedSourceHead *providerSourceLifecycle
	cleanedSourceTail *providerSourceLifecycle
	// notes given to another source
	forgottenSourceCount atomic.Uint64
	// the healthy sources and those whose release is in progress, by what they
	// hold (providerSourceLifecycle.placed)
	sourcePlaceCount      int
	returnPlaceCount      int
	sourceLifecycleClosed bool
	// noted once and for good; the owner replaces this generation
	sourceLifecycleSaturated bool
	// a source found every place taken since one last came free, so the next
	// that does wakes those who wait (wakeSourcePlaceWaiters)
	sourcePlaceMissed           bool
	sourceRetirementOwnerId     uint64
	sourceRetirementNotify      chan struct{}
	sourceRetirementHead        *providerSourceLifecycle
	sourceRetirementTail        *providerSourceLifecycle
	sourceRetirementClosed      bool
	sourceRetirementWorkerCount int
	sourceRetirementWorkers     sync.WaitGroup

	// sources with an unreachable release in progress
	unreachableSourceReleases       map[Id]bool
	unreachableSourceReleaseWorkers sync.WaitGroup
	// runContendedSourceRelease, when ReturnSendContendedAbandonTimeout is on
	contendedSourceReleaseWorker sync.WaitGroup
	// the packet stats epoch worker started (on the first callback)
	packetStatsStarted bool

	// Nonblocking callbacks share borrowed packets into bounded sender shards
	// and drop when their shard is full. Actual upstream socket returns and the
	// per-flow pure-ACK worker bypass those queues and retry synchronously on
	// their dedicated TCP goroutine. Packet protocol alone never grants
	// synchronous recovery ownership. Identical source/flow tuples always
	// select the same worker.
	returnStateLock  sync.RWMutex
	returnClosed     bool
	returnSendQueues []chan *providerReturnItem
	returnItemPool   chan *providerReturnItem
	returnAdmissions sync.WaitGroup
	returnWorkers    sync.WaitGroup
	datagramSender   *providerDatagramSender
	closeOnce        sync.Once

	// Test-only synchronization seams. Nil keeps production callbacks and
	// sender workers unchanged.
	returnSendStarted                   func()
	beforeTcpReturnSendRetryForTest     func()
	beforeTcpReturnReleaseForTest       func()
	beforeReturnAdmissionsWaitForTest   func()
	afterReturnEnqueueForTest           func(bool)
	afterReturnSendAttemptForTest       func(providerReturnSendResult)
	afterReturnSendForTest              func(providerReturnSendResult)
	afterReturnReleaseForTest           func()
	returnAckTargetForTest              sendAckTarget
	afterContractStatusAdmissionForTest func()
	beforeSourceAdmissionForTest        func(Id)
	afterSourceAdmissionForTest         func(Id)
	// Nil in production. A test may pause a queued producer after its FIFO
	// grant, with its source and memory gates still held; set before use.
	afterReturnMemoryGrantForTest       func()
	beforeLocalUserNatAdmissionForTest  func(Id, [][]byte)
	beforeSourceRetirementWaitForTest   func(Id)
	afterReceiveSourceRetirementForTest func(Id)
	afterSendSourceRetirementForTest    func(Id)
	afterSourceRetirementForTest        func(Id)

	// Runs in an admitted socket-owned return's producer once the source's
	// outstanding count includes it. Nil in production; a source's evidence
	// copies it when created, so set it before the source's first return.
	afterReturnAdmissionCountForTest func()

	afterUnreachableSourceReleaseForTest func(Id)
	backendDegradedForTest               func() bool
	hasActiveTransportForTest            func() bool
	// returnSendNowForTest replaces the clock a source's acknowledgement
	// silence is stamped and measured on, against ReturnSendAbandonTimeout
	// and ReturnSendContendedAbandonTimeout. Set it before the first source.
	returnSendNowForTest func() time.Time
	// Observes each wake of the packet stats epoch worker. Set before the
	// first stats callback starts it; nil in production.
	packetStatsWakeForTest func()
}

func NewRemoteUserNatProviderWithDefaults(
	client *Client,
	localUserNat *LocalUserNat,
) *RemoteUserNatProvider {
	return NewRemoteUserNatProvider(client, localUserNat, DefaultRemoteUserNatProviderSettings())
}

func NewRemoteUserNatProvider(
	client *Client,
	localUserNat *LocalUserNat,
	settings *RemoteUserNatProviderSettings,
) *RemoteUserNatProvider {
	provider, _ := TryNewRemoteUserNatProvider(client, localUserNat, settings)
	return provider
}

// TryNewRemoteUserNatProvider admits the complete bounded topology before any
// context, policy factory, callback, map, retirement owner or worker exists,
// leaving the nat ledger's flows their progress room (reserveNatFixedMemory).
// ErrNatMemoryBudget is temporary; *NatMemoryPolicyError is configuration.
func TryNewRemoteUserNatProvider(client *Client, localUserNat *LocalUserNat, settings *RemoteUserNatProviderSettings) (*RemoteUserNatProvider, error) {
	provider, _, err := tryNewRemoteUserNatProvider(client, localUserNat, settings, nil)
	return provider, err
}

// TryNewRemoteUserNatProviderWithPacketStats atomically admits the provider and
// its required first stats registration. The callback receives the provider
// explicitly, so even an immediate epoch cannot race a caller's assignment.
func TryNewRemoteUserNatProviderWithPacketStats(client *Client, localUserNat *LocalUserNat, settings *RemoteUserNatProviderSettings, callback func(*RemoteUserNatProvider, *PacketStats)) (*RemoteUserNatProvider, func(), error) {
	return tryNewRemoteUserNatProvider(client, localUserNat, settings, callback)
}

func tryNewRemoteUserNatProvider(client *Client, localUserNat *LocalUserNat, settings *RemoteUserNatProviderSettings, callback func(*RemoteUserNatProvider, *PacketStats)) (*RemoteUserNatProvider, func(), error) {
	var budget *TransferMemoryBudget
	if localUserNat != nil && localUserNat.settings != nil {
		budget = localUserNat.settings.MemoryBudget
	}
	if budget != nil && !natProviderPolicySupported(settings) {
		return nil, nil, ErrNatMemoryPolicy
	}
	if budget != nil && (client.Ctx().Err() != nil || localUserNat.ctx.Err() != nil) {
		return nil, nil, context.Canceled
	}
	bytes := natProviderMemoryByteCount(natProviderSourceCount(settings))
	if callback != nil {
		bytes += kib(1)
	}
	// a fixed claim, leaving the flows their progress room
	memory, admitted := reserveNatFixedMemory(budget, bytes)
	if !admitted {
		return nil, nil, ErrNatMemoryBudget
	}
	var subscriptionMemory natMemoryReservation
	if callback != nil && memory.budget != nil {
		memory.bytes -= kib(1)
		subscriptionMemory = natMemoryReservation{budget: budget, bytes: kib(1)}
	}
	provider := newAdmittedRemoteUserNatProvider(client, localUserNat, settings, memory)
	var unsubscribe func()
	if callback != nil {
		provider.stateLock.Lock()
		unsubscribe = provider.addAdmittedPacketStatsCallbackWithLock(func(stats *PacketStats) { callback(provider, stats) }, subscriptionMemory)
		provider.stateLock.Unlock()
	}
	context.AfterFunc(provider.ctx, provider.Close)
	return provider, unsubscribe, nil
}

func newAdmittedRemoteUserNatProvider(client *Client, localUserNat *LocalUserNat, settings *RemoteUserNatProviderSettings, memory natMemoryReservation) *RemoteUserNatProvider {
	if settings == nil {
		settings = DefaultRemoteUserNatProviderSettings()
	}
	if memory.budget != nil {
		copied := *settings
		copied.MaxSourceCount = natProviderSourceCount(settings)
		copied.ReturnSendWorkerCount = min(max(1, copied.ReturnSendWorkerCount), 2)
		copied.ReturnSendQueueSize = min(max(1, copied.ReturnSendQueueSize), 16)
		settings = &copied
	}
	// the security policy runs a background scan goroutine; scope it to this provider (a child of
	// the client ctx) so Close stops it, rather than leaking it for the life of the client
	cancelCtx, cancel := context.WithCancel(client.Ctx())
	providerPolicy := newNatProviderSecurityPolicy(cancelCtx, settings, memory.budget != nil)
	if reverse, ok := providerPolicy.(*reverseSecurityPolicy); ok {
		if inner, ok := reverse.policy.(*securityPolicy); ok && inner.providerLocal != nil {
			localUserNat.settings.TcpBufferSettings.providerDialPolicy.current.Store(inner.providerLocal)
		}
	}
	userNatProvider := &RemoteUserNatProvider{
		memory:                   memory,
		retainedMemoryBudget:     memory.budget,
		memoryOperations:         newLifecycleAdmission(),
		ctx:                      cancelCtx,
		client:                   client,
		cancel:                   cancel,
		localUserNat:             localUserNat,
		securityPolicy:           providerPolicy,
		buildVersion:             BuildVersion(),
		securityPolicyHash:       SecurityPolicyHash(providerPolicy),
		securityPolicyGeneration: SecurityPolicyGeneration(providerPolicy),
		settings:                 settings,
		packetStatsCounters:      &packetStatsCounters{},
		packetStatsChange:        newPacketStatsChange(),
		packetStatsCallbacks:     NewCallbackList[PacketStatsFunction](),
		sourceProvideMode:        map[Id]protocol.ProvideMode{},
		sourceDiagnostics:        map[Id]*providerSourceDiagnostics{},
		sourceP2pPriorityRefresh: map[Id]time.Time{},
		sourceLifecycles:         map[Id]*providerSourceLifecycle{},
		contractStatusAdmissions: newLifecycleAdmission(),
	}
	userNatProvider.fixedMemoryOwners.Store(1)
	userNatProvider.smtpIngressGuard.settings = settings.SmtpGuardSettings
	if memory.budget != nil {
		userNatProvider.tcpReturnMemory = NewTransferMemoryBudget(natProviderTcpReturnBytes)
		userNatProvider.ingressControlMemory = NewTransferMemoryBudget(natProviderControlBytes)
		userNatProvider.ingressMemory = NewTransferMemoryBudget(natProviderIngressBytes)
		userNatProvider.smtpIngressGuard.memoryBudget = memory.budget
		userNatProvider.smtpIngressGuard.flowRoom = natFlowRoom{
			progressByteCount: natFlowProgressByteCount(natTcpMtu(localUserNat.settings)), dataByteCount: natFlowDataRoomBytes,
		}
		userNatProvider.ingressIpv4Fragments.maxRetainedBytes = natProviderFragmentBytes
		userNatProvider.egressIpv4Fragments.maxRetainedBytes = natProviderFragmentBytes
	}
	client.boundWindowsByLine()
	userNatProvider.sourceRetirementOwnerId = localUserNat.newSourceRetirementOwner()
	userNatProvider.startReturnSenders()
	userNatProvider.datagramSender = newProviderDatagramSender(userNatProvider)
	localUserNatDatagramUnsub := localUserNat.addProviderDatagramSender(userNatProvider.datagramSender)

	// Register both return paths. No-contract peers can take the NAT's drained
	// batch directly; contract-bearing peers are fanned back to Receive so the
	// transfer sequence can leave contract heads unbatched and only coalesce
	// already-queued frames when the current contract has room. Synthesized
	// control packets always arrive through the per-packet callback.
	localUserNatBatchUnsub := localUserNat.addReceiveTransferPacketsCallback(
		userNatProvider.receiveTransferBatchWithRecovery,
	)
	localUserNatPacketUnsub := localUserNat.addReceiveTransferPacketCallback(
		userNatProvider.receiveTransferWithRecovery,
	)
	localUserNatFlowCloseUnsub := localUserNat.addTcpFlowCloseCallback(
		userNatProvider.tcpFlowClosed,
	)
	localUserNatUnsub := func() {
		localUserNatDatagramUnsub()
		localUserNatBatchUnsub()
		localUserNatPacketUnsub()
		localUserNatFlowCloseUnsub()
	}
	userNatProvider.localUserNatUnsub = localUserNatUnsub
	clientUnsub := client.AddReceiveCallback(userNatProvider.ClientReceive)
	client.reliableProviderIngress.Store(true)
	userNatProvider.clientUnsub = clientUnsub
	userNatProvider.contractStatusUnsub = client.ContractManager().addContractStatusDispatchCallback(
		func(status *ContractStatus) {
			if !userNatProvider.contractStatusAdmissions.start() {
				return
			}
			defer userNatProvider.contractStatusAdmissions.finish()
			if userNatProvider.afterContractStatusAdmissionForTest != nil {
				userNatProvider.afterContractStatusAdmissionForTest()
			}
			userNatProvider.contractStatus(status)
		},
	)
	if 0 < settings.ReturnSendContendedAbandonTimeout {
		userNatProvider.contendedSourceReleaseWorker.Add(1)
		go HandleError(func() {
			defer userNatProvider.contendedSourceReleaseWorker.Done()
			userNatProvider.runContendedSourceRelease()
		})
	}
	return userNatProvider
}

// Resolves a hard bound even for legacy settings that used zero to leave only
// the return-mode cache unlimited. Permanent rejection state is never allowed
// to grow without a ceiling.
func (self *RemoteUserNatProvider) sourceLifecycleMaxCount() int {
	if self.settings != nil && 0 < self.settings.MaxSourceCount {
		return self.settings.MaxSourceCount
	}
	return MemoryScaledCount(8192, 1024)
}

// Starts a fixed cleanup cohort behind an intrusive pending list. Each
// terminal lifecycle already owns one node, so even a very large configured
// source ceiling does not allocate a capacity-sized channel backing array.
func (self *RemoteUserNatProvider) startSourceRetirementWorkers() {
	if self.sourceRetirementNotify != nil {
		return
	}
	self.sourceRetirementNotify = make(chan struct{}, 1)
	workerCount := 8
	if self.settings != nil && 0 < self.settings.ReturnSendWorkerCount {
		workerCount = min(8, self.settings.ReturnSendWorkerCount)
	}
	workerCount = max(1, workerCount)
	self.sourceRetirementWorkerCount = workerCount
	for range workerCount {
		self.sourceRetirementWorkers.Add(1)
		go HandleError(func() {
			defer self.sourceRetirementWorkers.Done()
			self.runSourceRetirementWorker()
		})
	}
}

// Wakes at most one cleanup consumer; each pop wakes another while work
// remains, allowing the fixed cohort to progress concurrently.
func (self *RemoteUserNatProvider) wakeSourceRetirementWorkers() {
	select {
	case self.sourceRetirementNotify <- struct{}{}:
	default:
	}
}

func (self *RemoteUserNatProvider) runSourceRetirementWorker() {
	for {
		<-self.sourceRetirementNotify
		for {
			self.stateLock.Lock()
			sourceLifecycle := self.sourceRetirementHead
			if sourceLifecycle != nil {
				self.sourceRetirementHead = sourceLifecycle.retirementNext
				sourceLifecycle.retirementNext = nil
				if self.sourceRetirementHead == nil {
					self.sourceRetirementTail = nil
				}
			}
			more := self.sourceRetirementHead != nil
			closed := self.sourceRetirementClosed && !more && sourceLifecycle == nil
			self.stateLock.Unlock()
			if more {
				self.wakeSourceRetirementWorkers()
			}
			if sourceLifecycle == nil {
				if closed {
					self.wakeSourceRetirementWorkers()
					return
				}
				break
			}
			self.retireSourceLifecycle(sourceLifecycle.sourceId, sourceLifecycle)
		}
	}
}

// Whether every place for a healthy source is taken. A tombstone takes none:
// its source is gone, so it must not crowd out those who are not. The two
// kinds are bounded apart.
func (self *RemoteUserNatProvider) sourcePlacesTakenWithLock() bool {
	return self.sourceLifecycleMaxCount() <= self.sourcePlaceCount
}

// Gives back a source's place: when its last producer finishes, when a verdict
// makes it a tombstone, or, if it is being released, when that ends, so no more
// release workers run than there are places. Returns what wakeSourcePlaceWaiters
// takes. Nobody waits for what a return brought.
func (self *RemoteUserNatProvider) freeSourcePlaceWithLock(sourceLifecycle *providerSourceLifecycle) (missed bool) {
	if !sourceLifecycle.placed {
		self.returnPlaceCount -= 1
		return false
	}
	self.sourcePlaceCount -= 1
	return self.takeSourcePlaceMissedWithLock()
}

// Whether what the source sends needs a place: it has no entry, or one that its
// return brought. One that is ending refuses it with a place, too.
func (self *RemoteUserNatProvider) needsSourcePlaceWithLock(sourceId Id, sourceLifecycle *providerSourceLifecycle) bool {
	return sourceLifecycle == nil ||
		!sourceLifecycle.placed && !sourceLifecycle.terminal && !self.unreachableSourceReleases[sourceId]
}

// Whether only a place is missing to admit the source, noted as
// acquireSourceLifecycleOrFull notes it.
func (self *RemoteUserNatProvider) missSourcePlace(sourceId Id) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.sourceLifecycleClosed || self.sourceLifecycleSaturated ||
		!self.needsSourcePlaceWithLock(sourceId, self.sourceLifecycles[sourceId]) || !self.sourcePlacesTakenWithLock() {
		return false
	}
	self.sourcePlaceMissed = true
	return true
}

// Wakes who found every place taken, once one came free or none will again:
// the reliable frames deferred on either workspace's edge
// (deferReliableFrame), and the paused datagram readers (prepareReturnRead).
// Both subscribe before they try. Called without stateLock, with what
// takeSourcePlaceMissedWithLock said under it.
func (self *RemoteUserNatProvider) wakeSourcePlaceWaiters(missed bool) {
	if !missed {
		return
	}
	if self.ingressMemory != nil {
		self.ingressMemory.notifyCapacityChanged()
	}
	if self.ingressControlMemory != nil {
		self.ingressControlMemory.notifyCapacityChanged()
	}
	self.localUserNat.providerReturnCapacity.notify()
}

// Takes the note that a source found every place taken. A source that had a
// place and gives it back noted nothing itself, so it does not wake itself.
func (self *RemoteUserNatProvider) takeSourcePlaceMissedWithLock() bool {
	missed := self.sourcePlaceMissed
	self.sourcePlaceMissed = false
	return missed
}

// As acquireSourceLifecycleOrFull, for a caller that has nothing to wait with.
func (self *RemoteUserNatProvider) acquireSourceLifecycle(sourceId Id) *providerSourceLifecycle {
	sourceLifecycle, _ := self.acquireSourceLifecycleOrFull(sourceId)
	return sourceLifecycle
}

// Admits one exact source operation against the terminal verdict boundary.
// The provider lock remains held through the gate admission, so a concurrent
// Reliability status either observes this producer or wins first and rejects
// it. full says that only a place was missing: healthy sources have them all,
// and one comes free when a source's last producer finishes. That is a moment
// and never noted for good.
func (self *RemoteUserNatProvider) acquireSourceLifecycleOrFull(sourceId Id) (admittedLifecycle *providerSourceLifecycle, full bool) {
	return self.admitSourceLifecycle(sourceId, false)
}

// As acquireSourceLifecycle, for a return that holds a workspace. If every place
// is taken it brings its own, so a download goes on beside however many others
// upload. There are as many of these as workspaces, also while a source that
// holds one is being released. What the source sends still needs a place.
func (self *RemoteUserNatProvider) acquireReturnSourceLifecycle(sourceId Id) *providerSourceLifecycle {
	sourceLifecycle, _ := self.admitSourceLifecycle(sourceId, true)
	return sourceLifecycle
}

func (self *RemoteUserNatProvider) admitSourceLifecycle(sourceId Id, holdsWorkspace bool) (admittedLifecycle *providerSourceLifecycle, full bool) {
	if sourceId == (Id{}) {
		return nil, false
	}
	if self.beforeSourceAdmissionForTest != nil {
		self.beforeSourceAdmissionForTest(sourceId)
	}
	self.stateLock.Lock()
	if self.sourceLifecycleClosed {
		self.stateLock.Unlock()
		return nil, false
	}
	if self.sourceLifecycles == nil {
		self.sourceLifecycles = map[Id]*providerSourceLifecycle{}
	}
	sourceLifecycle := self.sourceLifecycles[sourceId]
	if sourceLifecycle == nil || !holdsWorkspace && self.needsSourcePlaceWithLock(sourceId, sourceLifecycle) {
		taken := self.sourcePlacesTakenWithLock()
		if self.sourceLifecycleSaturated && (taken || sourceLifecycle == nil) {
			self.stateLock.Unlock()
			return nil, false
		}
		if taken && !(holdsWorkspace && self.returnPlaceCount < natProviderReturnPlaceLimit) {
			self.sourcePlaceMissed = true
			self.stateLock.Unlock()
			return nil, true
		}
		if sourceLifecycle == nil {
			sourceLifecycle = self.newSourceLifecycleWithLock(sourceId, !taken)
		} else {
			sourceLifecycle.placed = true
			self.returnPlaceCount -= 1
			self.sourcePlaceCount += 1
		}
	}
	admitted := sourceLifecycle.admissions.start()
	self.stateLock.Unlock()
	if !admitted {
		return nil, false
	}
	if self.afterSourceAdmissionForTest != nil {
		self.afterSourceAdmissionForTest(sourceId)
	}
	return sourceLifecycle, false
}

// A new healthy generation for the source, indexed, with a place or with what a
// return brought. The caller checked the closed, saturated and count bounds.
func (self *RemoteUserNatProvider) newSourceLifecycleWithLock(sourceId Id, placed bool) *providerSourceLifecycle {
	sourceCtx, cancel := context.WithCancel(self.ctx)
	sourceLifecycle := &providerSourceLifecycle{
		sourceId:   sourceId,
		ctx:        sourceCtx,
		cancel:     cancel,
		admissions: newLifecycleAdmission(),
		evidence:   self.sourceAckEvidenceWithLock(sourceId),
		placed:     placed,
	}
	self.sourceLifecycles[sourceId] = sourceLifecycle
	if placed {
		self.sourcePlaceCount += 1
	} else {
		self.returnPlaceCount += 1
	}
	return sourceLifecycle
}

// Releases one source operation and reclaims a healthy idle gate at the same
// provider-lock boundary as later admission and terminal status handling.
func (self *RemoteUserNatProvider) releaseSourceLifecycle(
	sourceId Id,
	sourceLifecycle *providerSourceLifecycle,
) {
	if sourceLifecycle == nil {
		return
	}
	missed := false
	self.stateLock.Lock()
	idle := sourceLifecycle.admissions.finishAndIdle()
	// An unreachable-source worker owns its closed, nonterminal generation
	// until all old NAT/Transfer owners join. Reclaiming that gate here would
	// let churn spawn unbounded concurrent retirement workers and tombstones.
	if idle && !sourceLifecycle.terminal && !self.unreachableSourceReleases[sourceId] &&
		self.sourceLifecycles[sourceId] == sourceLifecycle {
		delete(self.sourceLifecycles, sourceId)
		sourceLifecycle.cancel()
		missed = self.freeSourcePlaceWithLock(sourceLifecycle)
	}
	self.stateLock.Unlock()
	self.wakeSourcePlaceWaiters(missed)
}

// Receives one status on the provider-owned inline callback. Exact Reliability closes
// only the source gate and context synchronously; all protocol cancellation
// and joins run on a tracked source worker, so a stuck source cannot stall
// later status delivery. The verdict finds room beside the healthy sources
// (sourcePlacesTakenWithLock). When every note is taken, the source that was
// cleaned up first gives up its own; only when none is cleaned up yet must the
// owner replace this generation.
func (self *RemoteUserNatProvider) contractStatus(status *ContractStatus) {
	if status == nil || status.Error == nil ||
		*status.Error != protocol.ContractError_Reliability {
		return
	}
	destination := status.Key.Destination
	if destination.SourceId != (Id{}) || destination.StreamId != (Id{}) ||
		destination.DestinationId == (Id{}) ||
		destination.DestinationId == self.client.ClientId() {
		return
	}
	sourceId := destination.DestinationId
	var sourceLifecycle *providerSourceLifecycle
	var forgottenLifecycle *providerSourceLifecycle
	var saturationCallback func()
	wakeRetirement := false
	notifySaturated := false
	missed := false
	self.stateLock.Lock()
	if !self.sourceLifecycleClosed {
		if self.sourceLifecycles == nil {
			self.sourceLifecycles = map[Id]*providerSourceLifecycle{}
		}
		sourceLifecycle = self.sourceLifecycles[sourceId]
		if (sourceLifecycle == nil || !sourceLifecycle.terminal) &&
			!self.sourceLifecycleSaturated &&
			self.sourceLifecycleMaxCount() <= self.terminalSourceCount {
			forgottenLifecycle = self.takeCleanedSourceWithLock()
			if forgottenLifecycle == nil {
				self.sourceLifecycleSaturated = true
				notifySaturated = true
				missed = self.takeSourcePlaceMissedWithLock()
			}
		}
		if sourceLifecycle == nil {
			// a saturated generation admits no unknown source anyway
			if !self.sourceLifecycleSaturated {
				sourceCtx, cancel := context.WithCancel(self.ctx)
				sourceLifecycle = &providerSourceLifecycle{
					sourceId:   sourceId,
					ctx:        sourceCtx,
					cancel:     cancel,
					admissions: newLifecycleAdmission(),
					terminal:   true,
				}
				self.sourceLifecycles[sourceId] = sourceLifecycle
				self.terminalSourceCount += 1
				sourceLifecycle.admissions.close()
				sourceLifecycle.cancel()
			}
		} else if !sourceLifecycle.terminal {
			sourceLifecycle.terminal = true
			self.terminalSourceCount += 1
			sourceLifecycle.admissions.close()
			sourceLifecycle.cancel()
			if !self.unreachableSourceReleases[sourceId] {
				missed = self.freeSourcePlaceWithLock(sourceLifecycle) || missed
			}
		} else {
			sourceLifecycle = nil
		}
		if sourceLifecycle != nil {
			if self.sourceRetirementNotify == nil {
				self.startSourceRetirementWorkers()
			}
			if self.sourceRetirementTail == nil {
				self.sourceRetirementHead = sourceLifecycle
			} else {
				self.sourceRetirementTail.retirementNext = sourceLifecycle
			}
			self.sourceRetirementTail = sourceLifecycle
			wakeRetirement = true
		}
		if notifySaturated && self.settings != nil &&
			self.settings.SourceLifecycleSaturated != nil {
			saturationCallback = self.settings.SourceLifecycleSaturated
			self.retainSaturationCallbackWithLock(saturationCallback)
		}
	}
	self.stateLock.Unlock()

	if wakeRetirement {
		self.wakeSourceRetirementWorkers()
	}
	if forgottenLifecycle != nil {
		self.forgetSource(forgottenLifecycle)
	}
	self.wakeSourcePlaceWaiters(missed)
	if saturationCallback != nil {
		// Ownership transfers to the external provider owner. This callback
		// may need the owner's state lock while that owner is synchronously
		// closing this provider, so Close must not join the handoff.
		go self.runSaturationCallback(saturationCallback)
	}
}

// Puts a noted source that is cleaned up at the end of the line in which notes
// are given up.
func (self *RemoteUserNatProvider) lineUpCleanedSourceWithLock(sourceLifecycle *providerSourceLifecycle) {
	if self.cleanedSourceTail == nil {
		self.cleanedSourceHead = sourceLifecycle
	} else {
		self.cleanedSourceTail.retirementNext = sourceLifecycle
	}
	self.cleanedSourceTail = sourceLifecycle
}

// Takes the note of the source that was cleaned up first. Its entry goes on
// refusing the source until forgetSource. Nil when none is cleaned up.
func (self *RemoteUserNatProvider) takeCleanedSourceWithLock() *providerSourceLifecycle {
	sourceLifecycle := self.cleanedSourceHead
	if sourceLifecycle == nil {
		return nil
	}
	self.cleanedSourceHead = sourceLifecycle.retirementNext
	sourceLifecycle.retirementNext = nil
	if self.cleanedSourceHead == nil {
		self.cleanedSourceTail = nil
	}
	self.terminalSourceCount -= 1
	return sourceLifecycle
}

// Readmits a source whose note was taken. The NAT readmits it first, so no
// packet the provider admits is refused there. If the source is still gone, its
// next return asks for a contract once, and the answer notes it again.
func (self *RemoteUserNatProvider) forgetSource(sourceLifecycle *providerSourceLifecycle) {
	self.localUserNat.releaseSourceRetirement(self.sourceRetirementOwnerId, sourceLifecycle.sourceId)
	self.stateLock.Lock()
	delete(self.sourceLifecycles, sourceLifecycle.sourceId)
	self.stateLock.Unlock()
	self.forgottenSourceCount.Add(1)
}

// Publishes the LocalUserNat tombstone before waiting for already-admitted
// callbacks and return items. After that gate drains, both Transfer directions
// are canceled and joined, then source-scoped policy state is discarded.
func (self *RemoteUserNatProvider) retireSourceLifecycle(
	sourceId Id,
	sourceLifecycle *providerSourceLifecycle,
) {
	flowDoneChannels := self.localUserNat.retireSourceForOwner(
		self.sourceRetirementOwnerId,
		sourceId,
	)
	if self.beforeSourceRetirementWaitForTest != nil {
		self.beforeSourceRetirementWaitForTest(sourceId)
	}
	<-sourceLifecycle.admissions.Done()
	for _, done := range flowDoneChannels {
		<-done
	}
	self.client.receiveBuffer.cancelSourceAndWait(sourceId)
	if self.afterReceiveSourceRetirementForTest != nil {
		self.afterReceiveSourceRetirementForTest(sourceId)
	}
	self.client.sendBuffer.cancelDestinationAndWait(sourceId)
	if self.afterSendSourceRetirementForTest != nil {
		self.afterSendSourceRetirementForTest(sourceId)
	}
	self.senderDisconnected(sourceId)
	self.stateLock.Lock()
	sourceLifecycle.cleaned = true
	// a release in progress still holds the source, and lines it up when it ends
	if !self.unreachableSourceReleases[sourceId] {
		self.lineUpCleanedSourceWithLock(sourceLifecycle)
	}
	self.stateLock.Unlock()
	if self.afterSourceRetirementForTest != nil {
		self.afterSourceRetirementForTest(sourceId)
	}
}

// releaseUnreachableSource ends a source whose socket-owned TCP return made no
// Transfer admission progress for ReturnSendAbandonTimeout, or whose returns
// went unacknowledged for ReturnSendContendedAbandonTimeout while the shared
// resend budget refused a live client (releaseContendedSilentSources). Nothing
// else ends it: Reliability retirement needs the platform's answer to a new
// contract, which a sequence with a full window never requests, so without
// this the source's flows retry and retransmit until the provider restarts,
// and they throttle every other source of the provider while they do.
//
// It is the non-terminal counterpart of retireSourceLifecycle. The stalled
// generation closes its admissions and is cancelled exactly as a terminal one,
// so its retries return and new packets are refused rather than re-admitted
// under a fresh context. Once its producers finish, the source's NAT flows
// and Transfer sequences are retired and joined under a transient owner.
// Releasing that owner and unmapping the generation then readmits the source,
// because a client that reconnects keeps its id. A Reliability status that
// arrives meanwhile makes the generation terminal and keeps it.
func (self *RemoteUserNatProvider) releaseUnreachableSource(
	sourceId Id,
	sourceLifecycle *providerSourceLifecycle,
) {
	if sourceId == (Id{}) || sourceLifecycle == nil {
		return
	}
	self.stateLock.Lock()
	begun := self.beginUnreachableSourceReleaseWithLock(sourceId, sourceLifecycle)
	self.stateLock.Unlock()
	if begun {
		self.joinUnreachableSourceRelease(sourceId, sourceLifecycle)
	}
}

// Closes the generation's admissions and cancels it, under the provider lock
// that admission and terminal status take. False when the provider is
// closing, the generation is terminal or no longer the source's, or a release
// of the source is already in progress.
func (self *RemoteUserNatProvider) beginUnreachableSourceReleaseWithLock(
	sourceId Id,
	sourceLifecycle *providerSourceLifecycle,
) bool {
	if self.sourceLifecycleClosed ||
		sourceLifecycle.terminal ||
		self.sourceLifecycles[sourceId] != sourceLifecycle ||
		self.unreachableSourceReleases[sourceId] {
		return false
	}
	if self.unreachableSourceReleases == nil {
		self.unreachableSourceReleases = map[Id]bool{}
	}
	self.unreachableSourceReleases[sourceId] = true
	sourceLifecycle.admissions.close()
	sourceLifecycle.cancel()
	self.unreachableSourceReleaseWorkers.Add(1)
	return true
}

// Retires a begun release's flows and sequences and readmits the source.
func (self *RemoteUserNatProvider) joinUnreachableSourceRelease(
	sourceId Id,
	sourceLifecycle *providerSourceLifecycle,
) {
	// The caller is a producer of this generation and one of the flows being
	// retired, so the join runs apart from it. Close joins this worker; a
	// provider close cancels every wait.
	go HandleError(func() {
		defer self.unreachableSourceReleaseWorkers.Done()
		ownerId := self.retireUnreachableSource(sourceId, sourceLifecycle)
		missed := false
		self.stateLock.Lock()
		if sourceLifecycle.terminal && ownerId != 0 {
			// A Reliability status retired this generation during the release.
			// The note's own claim starts before the transient one ends, so the
			// NAT doesn't readmit the source in between, and nothing of the
			// release is left to outlive the note.
			self.stateLock.Unlock()
			self.localUserNat.retireSourceForOwner(self.sourceRetirementOwnerId, sourceId)
			self.localUserNat.releaseSourceRetirementOwner(ownerId)
			ownerId = 0
			self.stateLock.Lock()
		}
		delete(self.unreachableSourceReleases, sourceId)
		if sourceLifecycle.terminal {
			if sourceLifecycle.cleaned {
				self.lineUpCleanedSourceWithLock(sourceLifecycle)
			}
			missed = self.freeSourcePlaceWithLock(sourceLifecycle)
		} else if self.sourceLifecycles[sourceId] == sourceLifecycle {
			// a later Reliability status finds no generation and retires anew
			delete(self.sourceLifecycles, sourceId)
			missed = self.freeSourcePlaceWithLock(sourceLifecycle)
		}
		self.stateLock.Unlock()
		self.localUserNat.releaseSourceRetirementOwner(ownerId)
		self.wakeSourcePlaceWaiters(missed)
		if self.afterUnreachableSourceReleaseForTest != nil {
			self.afterUnreachableSourceReleaseForTest(sourceId)
		}
	})
}

// Applies ReturnSendContendedAbandonTimeout. While the client's shared resend
// budget alone holds some send sequence, it checks when the next silent
// source would reach the bound, and on the client's notice of a sequence
// starting such a wait if a silent source is only waiting for a live client
// to be refused; nothing else wakes it, so a provider whose budget refuses no
// one does no work here. Each check returns a later time to check again, so
// the timer cannot spin, and a notice checks at most once per wake. Started
// by the constructor when the bound is positive; Close joins it.
func (self *RemoteUserNatProvider) runContendedSourceRelease() {
	nextCheckNanos := int64(0)
	checkOnNotice := false
	noticed := false
	for {
		notify, boundDestinationCount := self.client.resendBudgetContention()
		var due <-chan time.Time
		if 0 < boundDestinationCount {
			nowNanos := self.returnSendNowNanos()
			if nextCheckNanos <= nowNanos || noticed && checkOnNotice {
				nextCheckNanos, checkOnNotice = self.releaseContendedSilentSources(nowNanos)
				noticed = false
				continue
			}
			due = time.After(time.Duration(nextCheckNanos - nowNanos))
		}
		noticed = false
		select {
		case <-self.ctx.Done():
			return
		case <-notify:
			noticed = true
		case <-due:
		}
	}
}

// Releases every source with socket-owned returns outstanding whose
// acknowledgements have been silent for ReturnSendContendedAbandonTimeout,
// while the shared resend budget alone holds a destination that is not silent
// itself, under abandonSilentSource's guards. A silent source is one with
// returns outstanding and no acknowledgement for the bound; a held destination
// with nothing outstanding is starved, not silent. When every held destination
// is silent, as when the provider's own path stalls, releasing one frees the
// budget for no one, so ReturnSendAbandonTimeout governs. A source with no
// live generation, whose returns were all admitted and none is parked, gets
// one to release, so its flows and sequences retire as a parked source's do.
// Returns when to check next, when the next outstanding source would reach
// the bound or one bound from now, and whether a silent source is waiting only
// for a live contender, which the next notice may bring.
func (self *RemoteUserNatProvider) releaseContendedSilentSources(nowNanos int64) (nextCheckNanos int64, checkOnNotice bool) {
	abandonTimeout := self.settings.ReturnSendContendedAbandonTimeout
	nextCheckNanos = nowNanos + int64(abandonTimeout)
	if !self.hasActiveTransport() {
		// nothing could be acknowledged, so no source's silence counts
		self.stateLock.Lock()
		for _, evidence := range self.sourceAckEvidences {
			evidence.carrierAbsentNanos.Store(nowNanos)
		}
		self.stateLock.Unlock()
		return
	}
	if self.backendDegraded() {
		return
	}
	boundDestinationIds := self.client.resendBudgetBoundDestinationIds()
	var releaseSourceIds []Id
	var releaseLifecycles []*providerSourceLifecycle
	self.stateLock.Lock()
	silent := func(evidence *sourceAckEvidence) bool {
		return evidence != nil && 0 < evidence.outstanding.Load() &&
			abandonTimeout <= evidence.silence(nowNanos)
	}
	liveContender := false
	for _, destinationId := range boundDestinationIds {
		if !silent(self.sourceAckEvidences[destinationId]) {
			liveContender = true
			break
		}
	}
	for sourceId, evidence := range self.sourceAckEvidences {
		if evidence.outstanding.Load() <= 0 || self.unreachableSourceReleases[sourceId] {
			continue
		}
		silence := evidence.silence(nowNanos)
		if silence < abandonTimeout {
			nextCheckNanos = min(nextCheckNanos, nowNanos+int64(abandonTimeout-silence))
			continue
		}
		if !liveContender {
			checkOnNotice = true
			continue
		}
		sourceLifecycle := self.sourceLifecycles[sourceId]
		if sourceLifecycle == nil {
			if self.sourceLifecycleClosed || self.sourceLifecycleSaturated ||
				self.sourcePlacesTakenWithLock() {
				continue
			}
			sourceLifecycle = self.newSourceLifecycleWithLock(sourceId, true)
		}
		if self.beginUnreachableSourceReleaseWithLock(sourceId, sourceLifecycle) {
			releaseSourceIds = append(releaseSourceIds, sourceId)
			releaseLifecycles = append(releaseLifecycles, sourceLifecycle)
		}
	}
	self.stateLock.Unlock()
	for index, sourceId := range releaseSourceIds {
		self.joinUnreachableSourceRelease(sourceId, releaseLifecycles[index])
	}
	return
}

// backendDegraded reports the process-wide backend state that gates releases.
func (self *RemoteUserNatProvider) backendDegraded() bool {
	if self.backendDegradedForTest != nil {
		return self.backendDegradedForTest()
	}
	return isBackendDegraded()
}

// Whether the provider's client has a carrier at all. Without one nothing it
// sends can be acknowledged, so a source's silence is the provider's own.
func (self *RemoteUserNatProvider) hasActiveTransport() bool {
	if self.hasActiveTransportForTest != nil {
		return self.hasActiveTransportForTest()
	}
	return self.client.RouteManager().HasActiveTransport()
}

// The clock a source's acknowledgement silence is measured on:
// monotonicNanos, or returnSendNowForTest.
func (self *RemoteUserNatProvider) returnSendNowNanos() int64 {
	if self.returnSendNowForTest != nil {
		return int64(self.returnSendNowForTest().Sub(monotonicEpoch))
	}
	return monotonicNanos()
}

// The source's acknowledgement evidence, created on first use. Called with
// stateLock held. At the cap an arbitrary entry is evicted; a source whose
// evidence is evicted starts a fresh record with its next lifecycle, which
// reads as nothing outstanding until its next admission.
func (self *RemoteUserNatProvider) sourceAckEvidenceWithLock(sourceId Id) *sourceAckEvidence {
	if self.sourceAckEvidences == nil {
		self.sourceAckEvidences = map[Id]*sourceAckEvidence{}
	}
	if evidence := self.sourceAckEvidences[sourceId]; evidence != nil {
		return evidence
	}
	if maxCount := self.settings.MaxSourceCount; 0 < maxCount && maxCount <= len(self.sourceAckEvidences) {
		for evictSourceId := range self.sourceAckEvidences {
			delete(self.sourceAckEvidences, evictSourceId)
			break
		}
	}
	evidence := &sourceAckEvidence{
		afterAdmittedCountForTest: self.afterReturnAdmissionCountForTest,
		nowForTest:                self.returnSendNowForTest,
	}
	self.sourceAckEvidences[sourceId] = evidence
	return evidence
}

// The evidence a return item is counted against: its source's, for a
// socket-owned item whose acknowledgement no test target intercepts. Datagram
// and control items have none; only socket-owned returns are outstanding.
func (self *RemoteUserNatProvider) returnSendAckEvidence(item *providerReturnItem) *sourceAckEvidence {
	if self.returnAckTargetForTest != nil ||
		item.recoveryMode != receiveRecoveryModeTcpSocket ||
		item.sourceLifecycle == nil {
		return nil
	}
	return item.sourceLifecycle.evidence
}

// The ack target of a return item: its source's evidence, whose clock the
// destination's acknowledgement advances. A test target wins.
func (self *RemoteUserNatProvider) returnSendAckTarget(item *providerReturnItem) sendAckTarget {
	if item.terminalReset != nil {
		return item.terminalReset
	}
	if self.returnAckTargetForTest != nil {
		return self.returnAckTargetForTest
	}
	if evidence := self.returnSendAckEvidence(item); evidence != nil {
		return evidence
	}
	return nil
}

// Releases a parked socket-owned return's source when the destination has
// acknowledged none of the source's returns for ReturnSendAbandonTimeout
// (THROUGHPUTFIX §10). The clock is the source's evidence: it advances on the
// destination's acknowledgements and is floored at the start of what is
// outstanding, so a client that acknowledges anything, however slowly, is
// never released and an admitted item never restarts it. While the provider
// has no transport nothing can be acknowledged, so that time is not counted
// against the client; while the backend is degraded the return may have no
// contract, likewise. Reports whether the source was released.
func (self *RemoteUserNatProvider) abandonSilentSource(item *providerReturnItem) bool {
	abandonTimeout := self.settings.ReturnSendAbandonTimeout
	evidence := self.returnSendAckEvidence(item)
	if abandonTimeout <= 0 || evidence == nil {
		return false
	}
	nowNanos := self.returnSendNowNanos()
	if !self.hasActiveTransport() {
		evidence.carrierAbsentNanos.Store(nowNanos)
		return false
	}
	evidence.parked(nowNanos)
	if evidence.silence(nowNanos) < abandonTimeout || self.backendDegraded() {
		return false
	}
	self.releaseUnreachableSource(item.source.SourceId, item.sourceLifecycle)
	return true
}

// Joins the released generation's producers, then retires its NAT flows and
// Transfer sequences. Returns the transient retirement owner, or zero if the
// provider closed first; releasing the owner readmits the NAT source unless
// another owner still retires it.
func (self *RemoteUserNatProvider) retireUnreachableSource(
	sourceId Id,
	sourceLifecycle *providerSourceLifecycle,
) uint64 {
	select {
	case <-sourceLifecycle.admissions.Done():
	case <-self.ctx.Done():
		return 0
	}
	ownerId := self.localUserNat.newSourceRetirementOwner()
	for _, done := range self.localUserNat.retireSourceForOwner(ownerId, sourceId) {
		select {
		case <-done:
		case <-self.ctx.Done():
			return ownerId
		}
	}
	if self.ctx.Err() != nil {
		return ownerId
	}
	self.client.receiveBuffer.cancelSourceAndWait(sourceId)
	if self.ctx.Err() != nil {
		return ownerId
	}
	self.client.sendBuffer.cancelDestinationAndWait(sourceId)
	return ownerId
}

// tcpFlowClosed retires policy state when the provider NAT releases the actual
// upstream TCP lifecycle, including failures without an observed FIN/RST.
func (self *RemoteUserNatProvider) tcpFlowClosed(source TransferPath, ipPath *IpPath) {
	if self.memoryOperations != nil && !self.memoryOperations.start() {
		return
	}
	if self.memoryOperations != nil {
		defer self.memoryOperations.finish()
	}
	senderClientId := source.LocalMask().SourceId
	self.smtpIngressGuard.retireForOwner(senderClientId, ipPath)
	retireIngressSecurityFlowForSender(self.securityPolicy, senderClientId, ipPath)
}

// Purges all state for a sender after an authenticated platform disconnect.
func (self *RemoteUserNatProvider) senderDisconnected(senderClientId Id) {
	self.smtpIngressGuard.retireOwner(senderClientId)
	retireSecuritySender(self.securityPolicy, senderClientId)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.sourceProvideMode, senderClientId)
		delete(self.sourceP2pPriorityRefresh, senderClientId)
		delete(self.sourceDiagnostics, senderClientId)
		delete(self.sourceAckEvidences, senderClientId)
	}()
}

// Applies the authoritative disconnect markers delivered on the control path.
func (self *RemoteUserNatProvider) retireDisconnectedSenders(frames []*protocol.Frame) {
	for _, frame := range frames {
		if frame.MessageType != protocol.MessageType_TransferNetworkPeersUpdate {
			continue
		}
		message, err := FromFrame(frame)
		if err != nil {
			continue
		}
		update, ok := message.(*protocol.NetworkPeersUpdate)
		if !ok {
			continue
		}
		for _, networkPeer := range update.Peers {
			if networkPeer.DisconnectTime == nil {
				continue
			}
			senderClientId, err := IdFromBytes(networkPeer.ClientId)
			if err == nil {
				self.senderDisconnected(senderClientId)
			}
		}
	}
}

// startReturnSenders creates fixed-capacity datagram shards before callbacks
// can admit work. Queue capacity is aggregate, not multiplied by worker count.
func (self *RemoteUserNatProvider) startReturnSenders() {
	workerCount := self.settings.ReturnSendWorkerCount
	if workerCount <= 0 {
		workerCount = 8
	}
	queueSize := self.settings.ReturnSendQueueSize
	if queueSize <= 0 {
		queueSize = MemoryScaledCount(256, 64)
	}
	workerCount = min(workerCount, max(1, queueSize))
	self.returnSendQueues = make([]chan *providerReturnItem, workerCount)
	self.returnItemPool = make(chan *providerReturnItem, queueSize+workerCount)
	for workerIndex := range workerCount {
		workerQueueSize := queueSize / workerCount
		if workerIndex < queueSize%workerCount {
			workerQueueSize += 1
		}
		queue := make(chan *providerReturnItem, workerQueueSize)
		self.returnSendQueues[workerIndex] = queue
		self.returnWorkers.Add(1)
		go HandleError(func() {
			defer self.returnWorkers.Done()
			self.runReturnSender(queue)
		}, self.cancel)
	}
}

// takeReturnItem reuses only provider-owned envelopes; packet buffers retain
// their independent message-pool ownership.
func (self *RemoteUserNatProvider) takeReturnItem() *providerReturnItem {
	select {
	case item := <-self.returnItemPool:
		return item
	default:
		return &providerReturnItem{}
	}
}

// Whether the return path can still admit work, so a refusal is congestion
// rather than shutdown.
func (self *RemoteUserNatProvider) returnPathOpen() bool {
	self.returnStateLock.RLock()
	defer self.returnStateLock.RUnlock()
	return !self.returnClosed && self.ctx.Err() == nil
}

// releaseReturnItem returns remaining packet shares and then recycles the
// bounded envelope without blocking its callback or datagram worker.
func (self *RemoteUserNatProvider) releaseReturnItem(item *providerReturnItem) {
	if item == nil {
		return
	}
	if item.observerToken != 0 {
		self.completeReturnSendObservation(item, providerReturnSendResult{
			packetCount:     item.packetCount(),
			packetByteCount: item.packetByteCount,
			sent:            false,
		})
	}
	item.returnPackets()
	item.memory.release()
	afterRelease := item.afterRelease
	item.afterRelease = nil
	terminalReset := item.terminalReset
	sourceId := item.source.SourceId
	sourceLifecycle := item.sourceLifecycle
	item.sourceLifecycle = nil
	packets := item.packets
	if self.memoryBudget() != nil {
		packets = nil
	}
	*item = providerReturnItem{}
	item.packets = packets
	select {
	case self.returnItemPool <- item:
	default:
	}
	// Released before Transfer took the ACK target: no reset was sent.
	self.refuseTerminalReset(terminalReset, sourceLifecycle)
	self.releaseSourceLifecycle(sourceId, sourceLifecycle)
	if afterRelease != nil {
		HandleError(afterRelease)
	}
}

// providerReturnSendShard combines the authenticated source with a datagram
// flow tuple so one flow remains ordered without coupling identical private
// tuples from every source.
func providerReturnSendShard(
	source TransferPath,
	packet []byte,
	shardCount int,
) int {
	if shardCount <= 1 {
		return 0
	}
	shard := uint32(sendShard(packet, shardCount))
	sourceHash := uint32(2166136261)
	for _, value := range source.SourceId {
		sourceHash = (sourceHash ^ uint32(value)) * 16777619
	}
	return int((shard + sourceHash) % uint32(shardCount))
}

// Admits one provider return without blocking shared receive pumps. A
// dedicated TCP socket reader may recover consumed upstream bytes, and one
// TCP flow's pure-ACK worker may retain its regenerable control until bounded
// Transfer admission. Other synthesized controls and public callbacks use the
// bounded nonblocking shards regardless of their IP protocol. Admission under
// the read lock lets shutdown stop and join every registered decision without
// holding a state lock across a synchronous send.
func (self *RemoteUserNatProvider) enqueueReturnItem(item *providerReturnItem) bool {
	return self.enqueueReturnItemForSource(item, nil)
}

// A prepaid callback pins its exact source once it holds its workspace. Its
// outer lease keeps that generation mapped; this item retains it directly
// through the same gate, without selecting a newer source by identity.
// Borrows the callback's lease; the item owns only its successful added retain.
func (self *RemoteUserNatProvider) enqueueReturnItemForSource(
	item *providerReturnItem,
	sourceLifecycle *providerSourceLifecycle,
) bool {
	self.beginReturnSendObservation(item)
	if sourceLifecycle == nil {
		sourceLifecycle = self.acquireSourceLifecycle(item.source.SourceId)
	} else if sourceLifecycle.sourceId != item.source.SourceId ||
		!sourceLifecycle.admissions.start() {
		sourceLifecycle = nil
	}
	if sourceLifecycle == nil {
		self.congestionDrops.addReturnQueue(item.packetCount(), item.packetByteCount)
		self.releaseReturnItem(item)
		return false
	}
	item.sourceLifecycle = sourceLifecycle
	if item.recoveryMode.waitsForProviderReturnAdmission() {
		admitted := false
		self.returnStateLock.RLock()
		if !self.returnClosed {
			self.returnAdmissions.Add(1)
			admitted = true
		}
		self.returnStateLock.RUnlock()
		if admitted {
			self.sendReturnItem(item)
			if self.beforeTcpReturnReleaseForTest != nil {
				self.beforeTcpReturnReleaseForTest()
			}
			self.releaseReturnItem(item)
			if self.afterReturnReleaseForTest != nil {
				self.afterReturnReleaseForTest()
			}
			self.returnAdmissions.Done()
			return true
		}
		self.congestionDrops.addReturnQueue(item.packetCount(), item.packetByteCount)
		self.releaseReturnItem(item)
		return false
	}

	shardIndex := providerReturnSendShard(
		item.source,
		item.firstPacket(),
		len(self.returnSendQueues),
	)
	queued := false
	var queue chan *providerReturnItem
	self.returnStateLock.RLock()
	if !self.returnClosed && 0 < len(self.returnSendQueues) {
		queue = self.returnSendQueues[shardIndex]
		self.returnAdmissions.Add(1)
	}
	self.returnStateLock.RUnlock()
	if queue != nil {
		select {
		case queue <- item:
			queued = true
		default:
		}
		self.returnAdmissions.Done()
	}
	if !queued {
		self.congestionDrops.addReturnQueue(item.packetCount(), item.packetByteCount)
		self.releaseReturnItem(item)
	}
	if self.afterReturnEnqueueForTest != nil {
		self.afterReturnEnqueueForTest(queued)
	}
	return queued
}

// Runs one nonblocking callback shard; packet protocol does not select it.
func (self *RemoteUserNatProvider) runReturnSender(queue <-chan *providerReturnItem) {
	defer func() {
		for {
			select {
			case item := <-queue:
				self.releaseReturnItem(item)
			default:
				return
			}
		}
	}()
	for {
		select {
		case <-self.ctx.Done():
			return
		default:
		}
		select {
		case <-self.ctx.Done():
			return
		case item := <-queue:
			self.sendReturnItem(item)
			self.releaseReturnItem(item)
			if self.afterReturnReleaseForTest != nil {
				self.afterReturnReleaseForTest()
			}
		}
	}
}

// Sends one provider-owned return from either a dedicated TCP socket callback
// or the selected nonblocking worker.
func (self *RemoteUserNatProvider) sendReturnItem(item *providerReturnItem) {
	if item.flowContext != nil && item.recoveryMode.waitsForProviderReturnAdmission() {
		returnContext := newProviderReturnContextLink(item.sendContext(self.ctx), item.flowContext)
		item.sendAdmissionContext = returnContext.ctx
		defer func() {
			// Stop or join cancellation before this pooled item is released.
			returnContext.close()
			item.sendAdmissionContext = nil
		}()
	}
	packetCount := item.packetCount()
	packetByteCount := item.packetByteCount
	// The owner's sharing speed. This runs on the flow's dedicated socket
	// reader or on a datagram shard worker, never on a shared receive
	// callback, so the wait slows only what this sender carries. A wait that
	// the return's own cancellation ends sends nothing, as a canceled send
	// does.
	if self.settings != nil && !self.settings.ShareLimiter.Wait(item.sendContext(self.ctx), packetByteCount) {
		self.congestionDrops.addReturnSend(packetCount, packetByteCount)
		self.observeReturnSend(item, providerReturnSendResult{
			packetCount:     packetCount,
			packetByteCount: packetByteCount,
			sent:            false,
		})
		return
	}
	if self.returnSendStarted != nil {
		self.returnSendStarted()
	}
	var sent bool
	if item.batch {
		sent = self.sendReturnBatch(item)
	} else if self.client.log.V(2).Enabled() {
		sent = TraceWithReturn(
			fmt.Sprintf(
				"[unps]%s %s->%s",
				item.ipProtocol,
				self.client.ClientTag(),
				item.source.SourceId,
			),
			func() bool {
				return self.sendReturnPacket(item)
			},
		)
	} else {
		sent = self.sendReturnPacket(item)
	}
	self.observeReturnSend(item, providerReturnSendResult{
		packetCount:     packetCount,
		packetByteCount: packetByteCount,
		sent:            sent,
	})
}

func (self *RemoteUserNatProvider) SecurityPolicyStats(reset bool) SecurityPolicyStats {
	return self.securityPolicy.Stats().Stats(reset)
}

// SecurityPolicyReasons returns the verdict-reason counts per port for the
// remote clients' traffic this provider inspected.
func (self *RemoteUserNatProvider) SecurityPolicyReasons(reset bool) SecurityPolicyReasonStats {
	return self.securityPolicy.Stats().Reasons(reset)
}

// PacketStats returns the cumulative packet counts relayed for remote clients.
// remote ingress is traffic received from the tunnel (remote clients' egress),
// remote egress is the return traffic sent back into the tunnel, and blocked is
// the traffic dropped by the provider security policy
func (self *RemoteUserNatProvider) PacketStats() *PacketStats {
	return self.packetStatsCounters.snapshot()
}

// Returns cumulative congestion losses without changing security Block
// statistics. The independent atomic fields form a stable-enough diagnostic
// snapshot; callers that need a transaction boundary must stop packet flow.
func (self *RemoteUserNatProvider) CongestionDropStats() ProviderCongestionDrops {
	return self.congestionDrops.snapshot()
}

// ForgottenSourceCount returns how many sources noted as gone gave up their note
// to another source since the provider started.
func (self *RemoteUserNatProvider) ForgottenSourceCount() uint64 {
	return self.forgottenSourceCount.Load()
}

// AddPacketStatsCallback registers a listener fired on the event epoch when the
// stats change. The epoch worker starts on the first callback. Callbacks must
// return before Close can join that worker; use RequestClose from a callback.
func (self *RemoteUserNatProvider) AddPacketStatsCallback(packetStatsCallback PacketStatsFunction) func() {
	unsubscribe, err := self.TryAddPacketStatsCallback(packetStatsCallback)
	if err != nil {
		return func() {}
	}
	return unsubscribe
}

// TryAddPacketStatsCallback exposes finite-profile registration refusal: the
// registration's charge leaves the nat ledger's flows their progress room
// (reserveNatFixedMemory). A removed registration stays charged while a
// captured callback is running.
// Like AddPacketStatsCallback, callback-initiated shutdown uses RequestClose.
func (self *RemoteUserNatProvider) TryAddPacketStatsCallback(callback PacketStatsFunction) (func(), error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.sourceLifecycleClosed {
		return nil, context.Canceled
	}
	// a fixed claim, leaving the flows their progress room
	memory, admitted := reserveNatFixedMemory(self.memoryBudget(), kib(1))
	if !admitted {
		return nil, ErrNatMemoryBudget
	}
	return self.addAdmittedPacketStatsCallbackWithLock(callback, memory), nil
}

func (self *RemoteUserNatProvider) addAdmittedPacketStatsCallbackWithLock(callback PacketStatsFunction, memory natMemoryReservation) func() {
	if !self.packetStatsStarted {
		self.packetStatsStarted = true
		self.packetStatsWorkers.Add(1)
		go HandleError(func() {
			defer self.packetStatsWorkers.Done()
			self.runPacketStats()
		}, self.cancel)
	}
	subscription := &providerStatsSubscription{memory: memory, gate: newLifecycleAdmission()}
	id := self.packetStatsCallbacks.Add(func(stats *PacketStats) {
		if !subscription.gate.start() {
			return
		}
		defer func() {
			subscription.gate.finish()
			subscription.releaseIfDone()
		}()
		callback(stats)
	})
	if self.packetStatsSubscriptions == nil {
		self.packetStatsSubscriptions = map[int]*providerStatsSubscription{}
	}
	self.packetStatsSubscriptions[id] = subscription
	// the next epoch reports the counts as they stand, if they changed since
	// the last report (the first report always)
	self.packetStatsChange.raise()
	return func() {
		self.stateLock.Lock()
		if self.packetStatsSubscriptions[id] == subscription {
			self.packetStatsCallbacks.Remove(id)
			delete(self.packetStatsSubscriptions, id)
			subscription.close()
		}
		self.stateLock.Unlock()
	}
}

// flushes packet stats events to listeners on the event epoch. One timer
// serves the worker's life. An epoch with no counted packet parks the worker
// until the next one raises `packetStatsChange`, and that packet is reported
// an epoch after it; an unchanged epoch compares the counters in place and
// allocates nothing.
func (self *RemoteUserNatProvider) runPacketStats() {
	var lastPacketStats *PacketStats
	epochTimer := time.NewTimer(self.settings.EventEpoch)
	defer epochTimer.Stop()
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-epochTimer.C:
		}
		if self.packetStatsWakeForTest != nil {
			self.packetStatsWakeForTest()
		}

		// take the edge before reading the counters, so a packet counted
		// during this pass raises it for the next one
		if self.packetStatsChange.take() {
			if callbacks := self.packetStatsCallbacks.Get(); 0 < len(callbacks) &&
				!self.packetStatsCounters.unchangedSince(lastPacketStats) {
				packetStats := self.packetStatsCounters.snapshot()
				lastPacketStats = packetStats
				for _, callback := range callbacks {
					HandleError(func() {
						callback(packetStats)
					})
				}
			}
		} else {
			select {
			case <-self.ctx.Done():
				return
			case <-self.packetStatsChange.wake:
			}
		}
		epochTimer.Reset(self.settings.EventEpoch)
	}
}

// The provider's packet stats change edge. Every counted packet raises it, and
// the stats epoch worker takes it each epoch and parks while it stays down.
// Raising a raised edge costs one atomic load, so the packet path pays nothing
// more while traffic moves. It is its own small object so a detached send's
// write observer can raise it without retaining the provider. Safe for
// concurrent use; a nil edge ignores raises.
type packetStatsChange struct {
	raised atomic.Bool
	// signaled when the edge rises, so the parked worker resumes
	wake chan struct{}
}

func newPacketStatsChange() *packetStatsChange {
	return &packetStatsChange{wake: make(chan struct{}, 1)}
}

func (self *packetStatsChange) raise() {
	if self == nil || self.raised.Load() || !self.raised.CompareAndSwap(false, true) {
		return
	}
	select {
	case self.wake <- struct{}{}:
	default:
	}
}

// Lowers the edge and reports whether it was raised. A wake from that rise is
// spent: the pass that takes the edge reads the counters itself.
func (self *packetStatsChange) take() bool {
	if !self.raised.Swap(false) {
		return false
	}
	select {
	case <-self.wake:
	default:
	}
	return true
}

// A write observer that moves an admitted return's remote egress to the
// carrier that wrote it, and raises the edge for the move.
func (self *packetStatsChange) transportWriteObserver(attribution *transportPacketAttribution) func(TransportType) {
	return func(transportType TransportType) {
		attribution.observe(transportType)
		self.raise()
	}
}

// Counts packets the provider security policy dropped from the tunnel.
func (self *RemoteUserNatProvider) countBlockIngress(packetCount int64, byteCount int64) {
	self.packetStatsCounters.blockIngressPacketCount.Add(packetCount)
	self.packetStatsCounters.blockIngressByteCount.Add(byteCount)
	self.packetStatsChange.raise()
}

// Counts returns the provider security policy dropped.
func (self *RemoteUserNatProvider) countBlockEgress(packetCount int64, byteCount int64) {
	self.packetStatsCounters.blockEgressPacketCount.Add(packetCount)
	self.packetStatsCounters.blockEgressByteCount.Add(byteCount)
	self.packetStatsChange.raise()
}

// Counts packets from the tunnel handed to the exit NAT.
func (self *RemoteUserNatProvider) countRemoteIngress(transportType TransportType, packetCount int64, byteCount ByteCount) {
	self.packetStatsCounters.recordRemoteIngress(transportType, packetCount, byteCount)
	self.packetStatsChange.raise()
}

// Counts a return Transfer admitted, under its carrier once observed.
func (self *RemoteUserNatProvider) countReturnAdmitted(attribution *transportPacketAttribution) {
	attribution.admit()
	self.packetStatsChange.raise()
}

// recordSourceProvideMode remembers the provide mode to echo on a source's
// return path. ProvideMode is a set of flags, not an ordered scale, so this is a
// per-case choice, never a numeric min: prefer the same-Network relationship once
// a source has used it — its Network contract is verified, so the return traffic
// can ride the network relationship and skip the public ingress rules — otherwise
// remember the source's (non-Network) mode so the echo rides a companion contract.
func (self *RemoteUserNatProvider) recordSourceProvideMode(sourceId Id, provideMode protocol.ProvideMode) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch existing, ok := self.sourceProvideMode[sourceId]; {
	case !ok:
		// bound the map: evict an arbitrary entry at the cap. Eviction is
		// safe — the return path falls back to the packet's carried provide
		// mode (see `sourceReturnProvideMode`), and an active source
		// re-records on its next inbound packet.
		if maxCount := self.settings.MaxSourceCount; 0 < maxCount && maxCount <= len(self.sourceProvideMode) {
			for evictSourceId := range self.sourceProvideMode {
				delete(self.sourceProvideMode, evictSourceId)
				delete(self.sourceP2pPriorityRefresh, evictSourceId)
				delete(self.sourceDiagnostics, evictSourceId)
				break
			}
		}
		self.sourceProvideMode[sourceId] = provideMode
	case existing == protocol.ProvideMode_Network:
		// already network; keep it
	case provideMode == protocol.ProvideMode_Network:
		self.sourceProvideMode[sourceId] = protocol.ProvideMode_Network
	default:
		self.sourceProvideMode[sourceId] = provideMode
	}
	self.ensureSourceDiagnosticsWithLock(sourceId)
}

const providerP2pPriorityRefreshInterval = 5 * time.Second

// refreshP2pPriority promotes an explicitly selected same-network source out
// of the provider's bounded public-peer admission lottery. The provider sees
// the relationship on relayed data before P2P is established, so it can
// reclaim one existing reservation without requiring new StreamOpen protocol
// fields or increasing the fixed memory ceiling.
func (self *RemoteUserNatProvider) refreshP2pPriority(sourceId Id, provideMode protocol.ProvideMode) {
	if provideMode != protocol.ProvideMode_Network || sourceId == (Id{}) {
		return
	}
	now := time.Now()
	shouldRefresh := false
	self.stateLock.Lock()
	if self.sourceP2pPriorityRefresh == nil {
		self.sourceP2pPriorityRefresh = map[Id]time.Time{}
	}
	if _, ok := self.sourceP2pPriorityRefresh[sourceId]; !ok {
		if maxCount := self.settings.MaxSourceCount; 0 < maxCount && maxCount <= len(self.sourceP2pPriorityRefresh) {
			for evictSourceId := range self.sourceP2pPriorityRefresh {
				delete(self.sourceP2pPriorityRefresh, evictSourceId)
				break
			}
		}
	}
	if next := self.sourceP2pPriorityRefresh[sourceId]; !now.Before(next) {
		self.sourceP2pPriorityRefresh[sourceId] = now.Add(providerP2pPriorityRefreshInterval)
		shouldRefresh = true
	}
	self.stateLock.Unlock()
	if shouldRefresh {
		self.client.webRtcManager.PrioritizePeer(sourceId)
	}
}

// sourceReturnProvideMode returns the recorded return provide mode for a source
// (see recordSourceProvideMode), falling back to the provide mode of the current
// return packet (carried back through the local nat conntrack) if the source is
// not yet tracked
func (self *RemoteUserNatProvider) sourceReturnProvideMode(sourceId Id, fallback protocol.ProvideMode) protocol.ProvideMode {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if provideMode, ok := self.sourceProvideMode[sourceId]; ok {
		return provideMode
	}
	return fallback
}

// The egress hook state of this provider's NAT; nil for a provider built
// without a NAT, which hooks nothing.
func (self *RemoteUserNatProvider) natEgress() *localUserNatEgress {
	if self.localUserNat == nil {
		return nil
	}
	return self.localUserNat.egress
}

// A return of a flow the egress hook passed or mapped for a FriendsAndFamily
// source (C18). Its replies come from a share's private address, which the
// reversed policy's source check would refuse, so they are admitted on the
// hook's decision alone; a flow the hook denied, or one it never decided, gets
// the policy as before.
func shareEgressReturn(ipPath *IpPath, provideMode protocol.ProvideMode) bool {
	return ipPath != nil && ipPath.egressAdmitted && provideMode == protocol.ProvideMode_FriendsAndFamily
}

// The mode a flow's returns ride: its source's recorded mode, except that a
// share's flow keeps its own, since a share never normalizes to Network
// (sidecar design §6.10.1).
func (self *RemoteUserNatProvider) flowReturnProvideMode(
	sourceId Id,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
) protocol.ProvideMode {
	if shareEgressReturn(ipPath, provideMode) {
		return provideMode
	}
	return self.sourceReturnProvideMode(sourceId, provideMode)
}

// Derives the provider's return contract, reproducing the session the client
// opened and not the lane it opened on. The authenticated source remains
// separate.
//
// Session identity is the force-stream flag, the encryption role and the
// encryption companion, all carried through unchanged, plus the contract
// policy set here from the provide mode. The lane is not part of that
// identity: it is a receiver-visible ordering domain, and reproducing it made
// a client at lane zero pin every return to lane zero whatever the provider's
// own count was, so the count was inert on the download direction — the
// direction lanes exist for (THROUGHPUTFIX §30.2, measured).
//
// Dropping it leaves the return's lane to the provider's own gate, which hashes
// under the existing capability gate using the flow key the isolation logic
// already computes, or answers lane zero when the destination has not
// advertised support or the Pack carries no scheduling key. A control reply
// with no scheduling key is therefore unaffected and stays on lane zero.
func providerReplyTransferKey(
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
) TransferKey {
	transferKey.CompanionContract = provideMode != protocol.ProvideMode_Network
	transferKey.LogicalLane = 0
	return transferKey
}

// Applies provider contract policy to the lane carried by a reply key.
func providerReturnTransferOptions(
	defaultOptions TransferOptions,
	provideMode protocol.ProvideMode,
	transferKey TransferKey,
) TransferOptions {
	defaultOptions.CompanionContract = transferKey.CompanionContract
	defaultOptions.ForceStream = transferKey.ForceStream
	defaultOptions.NetworkPeer = provideMode == protocol.ProvideMode_Network
	return defaultOptions
}

// Provider-return TCP always stays Transfer-reliable because the proxy may
// have already consumed upstream socket bytes. Carrier reliability cannot
// commit those bytes across a disconnect or route replacement. UDP and ICMP
// retain datagram semantics on a direct carrier; otherwise they retain the
// configured default.
func providerReturnIpTransferOptions(
	defaultOptions TransferOptions,
	provideMode protocol.ProvideMode,
	transferKey TransferKey,
	ipProtocol IpProtocol,
) TransferOptions {
	options := providerReturnTransferOptions(defaultOptions, provideMode, transferKey)
	if ipProtocol == IpProtocolTcp {
		options.Ack = true
	} else if transferKey.ForceStream {
		options.Ack = false
	}
	return options
}

// `ReceivePacketFunction`
// providerReturnBatchMaxFrames / providerReturnBatchMaxBytes bound one logical
// provider return group. SendSequence applies the actual carrier wire bound:
// H3 keeps the existing two-frame/one-MTU DATAGRAM-safe chunks, while H1 can
// amortize routing, encryption, and framing over a larger reliable-stream
// group. The byte cap also prevents one busy flow from monopolizing admission.
const providerReturnBatchMaxFrames = 16
const providerReturnBatchMaxBytes = 24 * 1024

// Retries caller-owned socket-return data or one per-flow pure ACK until
// Transfer accepts it, the provider closes, or the source has been silent for
// ReturnSendAbandonTimeout (abandonSilentSource). Every shared callback has one
// downstream disposition, even for a synthesized or public TCP packet. Failed
// dedicated attempts wait a strict pacing floor, including immediate no-route
// and full-buffer failures.
func (self *RemoteUserNatProvider) retryReturnSend(
	item *providerReturnItem,
	packetCount int,
	packetByteCount ByteCount,
	send func() bool,
) bool {
	retryTimeout := self.settings.ReturnSendRetryTimeout
	if retryTimeout <= 0 {
		retryTimeout = 10 * time.Millisecond
	}
	sendCtx := item.sendContext(self.ctx)
	for {
		// A parent's Done closes before cancellation reaches its children.
		// Observe every owner directly so a still-live child cannot hand
		// ownership to Transfer after one of its parents has already closed.
		if self.ctx.Err() != nil || sendCtx.Err() != nil ||
			item.sourceLifecycle != nil && item.sourceLifecycle.ctx.Err() != nil ||
			item.recoveryMode.waitsForProviderReturnAdmission() &&
				item.flowContext != nil && item.flowContext.Err() != nil {
			return false
		}
		if self.abandonSilentSource(item) {
			return false
		}
		retry := NewPacedReconnect(retryTimeout)
		sent := send()
		if self.afterReturnSendAttemptForTest != nil {
			self.afterReturnSendAttemptForTest(providerReturnSendResult{
				packetCount:     packetCount,
				packetByteCount: packetByteCount,
				sent:            sent,
			})
		}
		if sent {
			if evidence := self.returnSendAckEvidence(item); evidence != nil {
				evidence.admitted(evidence.nowNanos())
			}
			return true
		}
		if !item.recoveryMode.waitsForProviderReturnAdmission() {
			return false
		}
		if sendCtx.Err() != nil {
			// the attempt failed because the source or provider closed
			return false
		}
		if self.abandonSilentSource(item) {
			return false
		}
		if self.beforeTcpReturnSendRetryForTest != nil {
			self.beforeTcpReturnSendRetryForTest()
		}
		select {
		case <-sendCtx.Done():
			return false
		case <-retry.After():
		}
	}
}

// A dedicated TCP socket reader can retain consumed upstream bytes while
// Transfer admission waits. The per-flow pure-ACK worker can likewise retain
// one regenerable control. Datagram and shared callback workers serve unrelated
// flows, so one full destination must receive a zero-wait refusal instead of
// parking that worker for the provider-wide write timeout.
func (self *RemoteUserNatProvider) returnWriteTimeout(item *providerReturnItem) time.Duration {
	if item.recoveryMode.waitsForProviderReturnAdmission() {
		return self.settings.WriteTimeout
	}
	return 0
}

// A dedicated TCP socket reader retains the exact consumed bytes until
// Transfer admission. Admission moves the only recoverable copy into the
// bounded resend queue, which must keep retrying past the ordinary ACK timeout.
// A dedicated pure ACK is recoverable but remains regenerable, so it uses the
// ordinary ACK lifetime after admission. Other synthesized controls remain
// regenerable by the peer and need no admission wait or extended lease.
func (self *RemoteUserNatProvider) returnSendRecoveryOption(
	item *providerReturnItem,
) sendPackRecoveryOption {
	return sendPackRecoveryOption{
		upstreamRecoverable: item.recoveryMode.providerReturnUpstreamRecoverable(),
		retainAfterAckTimeout: item.recoveryMode == receiveRecoveryModeTcpSocket ||
			item.recoveryMode == receiveRecoveryModePreparedDatagram,
	}
}

// sendReturnPacket transfers one packet share to Transfer on success. A
// rejected socket-owned TCP attempt retains and retries the exact same bytes.
func (self *RemoteUserNatProvider) sendReturnPacket(item *providerReturnItem) bool {
	packet := item.packet
	item.packet = nil
	returnTransferKey := item.transferKey
	returnOption := providerReturnIpTransferOptions(
		self.client.settings.DefaultTransferOpts,
		item.provideMode,
		returnTransferKey,
		item.ipProtocol,
	)
	destinationId := item.source.SourceId
	writeTimeout := self.returnWriteTimeout(item)
	recoveryOption := self.returnSendRecoveryOption(item)
	transportAttribution := newTransportPacketAttribution(
		self.packetStatsCounters,
		1,
		item.packetByteCount,
	)
	ackTarget := self.returnSendAckTarget(item)
	var sent bool
	if 2 <= self.settings.ProtocolVersion {
		returnOption.NoBudget = protocolOnlyFrame(protocol.MessageType_IpIpPacketFromProvider, true, packet)
		returnOption.DeliverImmediately = immediateIpAckFrame(protocol.MessageType_IpIpPacketFromProvider, true, packet)
		sent = self.retryReturnSend(item, 1, item.packetByteCount, func() bool {
			attemptSent, _ := self.client.sendRawWithTimeoutDetailed(
				protocol.MessageType_IpIpPacketFromProvider,
				packet,
				destinationId,
				ackTarget,
				0,
				writeTimeout,
				returnOption,
				returnTransferKey,
				Ctx(item.sendContext(self.ctx)),
				sendSchedulingKeyOption{key: item.schedulingKey},
				observeTransportWrite(self.packetStatsChange.transportWriteObserver(transportAttribution)),
				recoveryOption,
			)
			return attemptSent
		})
		if !sent {
			MessagePoolReturn(packet)
		}
	} else {
		frame, err := ipPacketFromProviderFrame(packet, self.settings.ProtocolVersion)
		MessagePoolReturn(packet)
		if err != nil {
			if self.client.log.V(2).Enabled() {
				self.client.log.Infof(
					"drop remote user nat provider s packet ->%s = %s\n",
					item.source.SourceId,
					err,
				)
			}
			panic(err)
		}
		returnOption.NoBudget = protocolOnlyFrame(frame.MessageType, frame.Raw, frame.MessageBytes)
		returnOption.DeliverImmediately = immediateIpAckFrame(frame.MessageType, frame.Raw, frame.MessageBytes)
		sent = self.retryReturnSend(item, 1, item.packetByteCount, func() bool {
			return self.client.SendWithTimeout(
				frame,
				destinationId,
				func(err error) {},
				writeTimeout,
				returnOption,
				returnTransferKey,
				Ctx(item.sendContext(self.ctx)),
				sendSchedulingKeyOption{key: item.schedulingKey},
				observeTransportWrite(self.packetStatsChange.transportWriteObserver(transportAttribution)),
				recoveryOption,
				sendAckTargetOption{target: ackTarget},
			)
		})
		if !sent {
			MessagePoolReturn(frame.MessageBytes)
		}
	}
	if sent {
		// Transfer's ACK target now owns this exceptional receipt. Never
		// leave it on the return item that is immediately reused from a pool.
		item.terminalReset = nil
		self.countReturnAdmitted(transportAttribution)
	} else {
		self.congestionDrops.addReturnSend(1, item.packetByteCount)
	}
	return sent
}

// sendReturnBatch builds bounded logical frame groups. SendSequence splits each
// group into carrier-safe physical Packs after its route generation is known.
// Every packet share either moves into a raw frame or is returned after legacy
// wrapping before this function exits.
func (self *RemoteUserNatProvider) sendReturnBatch(item *providerReturnItem) bool {
	return self.sendReturnBatchWithLimits(
		item,
		providerReturnBatchMaxFrames,
		providerReturnBatchMaxBytes,
	)
}

// sendReturnBatchWithLimits keeps the production fairness bounds explicit and
// lets deterministic benchmarks compare candidate batch shapes without a
// mutable process-wide knob.
func (self *RemoteUserNatProvider) sendReturnBatchWithLimits(
	item *providerReturnItem,
	maxFrames int,
	maxBytes int64,
) bool {
	if maxFrames <= 0 || maxBytes <= 0 {
		panic("provider return batch limits must be positive")
	}
	packets := item.packets
	item.packets = nil
	defer func() {
		for _, packet := range packets {
			MessagePoolReturn(packet)
		}
	}()
	returnTransferKey := item.transferKey
	returnOption := providerReturnIpTransferOptions(
		self.client.settings.DefaultTransferOpts,
		item.provideMode,
		returnTransferKey,
		item.ipProtocol,
	)
	destinationId := item.source.SourceId
	writeTimeout := self.returnWriteTimeout(item)
	recoveryOption := self.returnSendRecoveryOption(item)
	ackTarget := self.returnSendAckTarget(item)
	frames := make([]*protocol.Frame, 0, maxFrames)
	wrappedShares := make([][]byte, 0, maxFrames)
	var chunkBytes int64
	var chunkPacketBytes int64
	allSent := true
	flush := func() {
		if len(frames) == 0 {
			return
		}
		sendFrames := frames
		frames = make([]*protocol.Frame, 0, maxFrames)
		groupOptions := returnOption
		groupOptions.NoBudget = protocolOnlyFrames(sendFrames)
		groupOptions.DeliverImmediately = immediateIpAckFrames(sendFrames)
		frameCount := len(sendFrames)
		packetBytes := chunkPacketBytes
		transportAttribution := newTransportPacketAttribution(
			self.packetStatsCounters,
			frameCount,
			ByteCount(packetBytes),
		)
		sent := self.retryReturnSend(
			item,
			frameCount,
			ByteCount(packetBytes),
			func() bool {
				admitted, _ := self.client.sendGroupWithTimeoutDetailed(
					sendFrames,
					destinationId,
					func(err error) {},
					writeTimeout,
					groupOptions,
					returnTransferKey,
					Ctx(item.sendContext(self.ctx)),
					sendSchedulingKeyOption{key: item.schedulingKey},
					observeTransportWrite(self.packetStatsChange.transportWriteObserver(transportAttribution)),
					recoveryOption,
					sendAckTargetOption{target: ackTarget},
				)
				return admitted
			},
		)
		if sent {
			self.countReturnAdmitted(transportAttribution)
		} else {
			allSent = false
			self.congestionDrops.addReturnSend(frameCount, ByteCount(packetBytes))
			for _, frame := range sendFrames {
				MessagePoolReturn(frame.MessageBytes)
			}
		}
		for _, share := range wrappedShares {
			MessagePoolReturn(share)
		}
		wrappedShares = wrappedShares[:0]
		chunkBytes = 0
		chunkPacketBytes = 0
	}
	defer func() {
		for _, frame := range frames {
			MessagePoolReturn(frame.MessageBytes)
		}
		for _, share := range wrappedShares {
			MessagePoolReturn(share)
		}
	}()
	for packetIndex, packet := range packets {
		frame, err := ipPacketFromProviderFrame(packet, self.settings.ProtocolVersion)
		if err != nil {
			panic(err)
		}
		// Keep a logical group within the provider fairness bound. The selected
		// SendSequence later applies its H1/H3 wire-size limit without rerunning
		// provider routing or changing packet order.
		if 0 < len(frames) &&
			(maxBytes < chunkBytes+int64(len(frame.MessageBytes)) ||
				protocolOnlyFrame(frame.MessageType, frame.Raw, frame.MessageBytes) !=
					protocolOnlyFrame(frames[0].MessageType, frames[0].Raw, frames[0].MessageBytes)) {
			flush()
		}
		if frame.Raw {
			packets[packetIndex] = nil
		} else {
			wrappedShares = append(wrappedShares, packet)
			packets[packetIndex] = nil
		}
		frames = append(frames, frame)
		chunkBytes += int64(len(frame.MessageBytes))
		chunkPacketBytes += int64(len(packet))
		if maxFrames <= len(frames) || maxBytes <= chunkBytes {
			flush()
		}
	}
	flush()
	return allSent
}

// `ReceivePacketsFunction`
// ReceiveBatch coalesces a flow's drained packet batch into bounded logical
// groups, collapsing per-packet policy/routing admission while leaving
// carrier-safe physical chunking to SendSequence. All packets share the flow's
// source/ipPath, so the egress policy is evaluated once. Ownership mirrors
// the per-packet Receive: each packet is shared read-only into a frame; the
// share/marshal buffers are freed on the same raw/wrapped rules.
//
// Borrows every packet in the batch, as Receive borrows one: a caller that
// built them still owns them after the call and must return them.
func (self *RemoteUserNatProvider) ReceiveBatch(
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packets [][]byte,
) {
	self.receiveTransferBatch(source, TransferKey{}, provideMode, ipPath, packets)
}

// Returns a public/shared batch with one nonblocking disposition.
//
// Borrows every packet in the batch, as receiveTransfer borrows one.
func (self *RemoteUserNatProvider) receiveTransferBatch(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packets [][]byte,
) {
	if self.memoryOperations != nil && !self.memoryOperations.start() {
		return
	}
	if self.memoryOperations != nil {
		defer self.memoryOperations.finish()
	}
	source = source.LocalMask()
	sourceLifecycle := self.acquireSourceLifecycle(source.SourceId)
	if sourceLifecycle == nil {
		return
	}
	defer self.releaseSourceLifecycle(source.SourceId, sourceLifecycle)
	self.receiveTransferBatchWithRecovery(
		source,
		transferKey,
		provideMode,
		receiveRecoveryModeNonblocking,
		ipPath,
		packets,
	)
}

// inspectReturnPacketsForSender evaluates actual server-to-client packet
// paths. LocalUserNat's callback path is the canonical outbound identity and
// intentionally does not contain return-direction endpoints or teardown flags.
func (self *RemoteUserNatProvider) inspectReturnPacketsForSender(
	senderClientId Id,
	provideMode protocol.ProvideMode,
	packets [][]byte,
) (SecurityPolicyResult, error) {
	return self.inspectReturnPacketsForFlow(senderClientId, provideMode, packets, false)
}

// inspectReturnPacketsForSender for one flow's packets. A share's return
// (shareEgressReturn) is admitted without the policy, whose source check would
// refuse its private address; its packets still retire SMTP state.
func (self *RemoteUserNatProvider) inspectReturnPacketsForFlow(
	senderClientId Id,
	provideMode protocol.ProvideMode,
	packets [][]byte,
	shareReturn bool,
) (SecurityPolicyResult, error) {
	var returnIpPath *IpPath
	for _, packet := range packets {
		packetIpPath, err := ParseIpPath(packet)
		if err != nil {
			return SecurityPolicyResultDrop, err
		}
		if returnIpPath == nil {
			returnIpPath = packetIpPath
		}
		self.smtpIngressGuard.retireReturnForOwner(senderClientId, packetIpPath)
	}
	if returnIpPath == nil {
		return SecurityPolicyResultDrop, errors.New("empty provider return packet group")
	}
	if shareReturn {
		return SecurityPolicyResultAllow, nil
	}
	return inspectAndRefreshEgressForSenderBorrowed(
		self.securityPolicy,
		senderClientId,
		provideMode,
		*returnIpPath,
		nil,
	)
}

// Performs the provider-side return policy on a complete UDP datagram and
// queues its original ip fragments (either family). The fragments are owned by
// the caller and transfer to the return item only on success.
func (self *RemoteUserNatProvider) enqueueFragmentedReturn(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	recoveryMode receiveRecoveryMode,
	canonicalIpPath *IpPath,
	reassembled []byte,
	fragments [][]byte,
	sourceLifecycle *providerSourceLifecycle,
) bool {
	if len(fragments) == 0 || canonicalIpPath == nil {
		return false
	}
	returnIpPath, err := ParseIpPath(reassembled)
	if err != nil || returnIpPath.Protocol != IpProtocolUdp {
		return false
	}
	self.smtpIngressGuard.retireReturnForOwner(source.SourceId, returnIpPath)
	r, err := SecurityPolicyResultAllow, error(nil)
	if !shareEgressReturn(canonicalIpPath, provideMode) {
		r, err = inspectAndRefreshEgressForSenderBorrowed(
			self.securityPolicy,
			source.SourceId,
			provideMode,
			*returnIpPath,
			nil,
		)
	}
	if err != nil {
		return false
	}
	var byteCount ByteCount
	for _, fragment := range fragments {
		byteCount += ByteCount(len(fragment))
	}
	if r != SecurityPolicyResultAllow {
		self.countBlockEgress(int64(len(fragments)), int64(byteCount))
		self.recordProviderBlock(source.SourceId, false, len(fragments), byteCount)
		self.publishProviderDiagnostics(source, transferKey, provideMode)
		return false
	}

	returnProvideMode := self.flowReturnProvideMode(source.SourceId, provideMode, canonicalIpPath)
	returnTransferKey := providerReplyTransferKey(transferKey, returnProvideMode)
	item := self.takeReturnItemForPackets(fragments, recoveryMode)
	if item == nil {
		return false
	}
	item.source = source.LocalMask()
	item.transferKey = returnTransferKey
	item.provideMode = returnProvideMode
	item.recoveryMode = recoveryMode
	item.ipProtocol = canonicalIpPath.Protocol
	if recoveryMode.waitsForProviderReturnAdmission() {
		item.flowContext = canonicalIpPath.tcpReturnContext
	}
	item.schedulingKey = ipSendSchedulingKey(canonicalIpPath)
	item.batch = true
	item.packets = append(item.packets, fragments...)
	item.packetByteCount = byteCount
	self.enqueueReturnItemForSource(item, sourceLifecycle)
	return true
}

// Returns a keyed NAT batch without dropping its explicit recovery owner.
func (self *RemoteUserNatProvider) receiveTransferBatchWithRecovery(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	recoveryMode receiveRecoveryMode,
	ipPath *IpPath,
	packets [][]byte,
) {
	if len(packets) == 1 {
		self.receiveTransferWithRecovery(source, transferKey, provideMode, recoveryMode, ipPath, packets[0])
		return
	}
	var flowCtx context.Context
	if ipPath != nil {
		flowCtx = ipPath.tcpReturnContext
	}
	var batchWorkspace *tcpReturnBatchWorkspace
	if self.tcpReturnMemory != nil && recoveryMode.waitsForProviderReturnAdmission() &&
		self.localUserNat.settings.TcpBufferSettings.MemoryColdWriteBatchSize < len(packets) {
		if ipPath == nil || !ipPath.tcpReturnBatchWorkspace.acquire() {
			return
		}
		batchWorkspace = ipPath.tcpReturnBatchWorkspace
		defer batchWorkspace.release()
	}
	memory, sourceLifecycle, admitted := self.startReturnMemoryOperationForSourceWithWorkspace(
		packets, recoveryMode, source.SourceId, flowCtx, batchWorkspace,
	)
	if !admitted {
		return
	}
	defer self.finishMemoryOperation(&memory)
	defer self.releaseSourceLifecycle(source.SourceId, sourceLifecycle)
	if len(packets) == 0 {
		return
	}
	source = source.LocalMask()
	if self.client.ClientId() == source.SourceId {
		if self.client.log.V(2).Enabled() {
			self.client.log.Infof("drop remote user nat provider s packet ->%s\n", source.SourceId)
		}
		return
	}
	containsFragments := false
	for _, packet := range packets {
		if isIpFragmentPacket(packet) {
			containsFragments = true
			break
		}
	}
	if containsFragments {
		for _, packet := range packets {
			if !isIpFragmentPacket(packet) {
				self.receiveTransferWithRecovery(
					source,
					transferKey,
					provideMode,
					recoveryMode,
					ipPath,
					packet,
				)
				continue
			}
			result := self.egressIpv4Fragments.processOwned(
				source,
				transferKey,
				provideMode,
				MessagePoolCopy(packet),
			)
			if result.packet != nil && self.enqueueFragmentedReturn(
				source,
				transferKey,
				provideMode,
				recoveryMode,
				ipPath,
				result.packet,
				result.fragments,
				sourceLifecycle,
			) {
				result.fragments = nil
			}
			returnIpFragmentProcessResult(result)
		}
		return
	}
	// Multi-packet drains remain one logical group even when a contract
	// must be attached: SendSequence owns contract-envelope-safe H1/H3 wire
	// chunking and keeps a single routing/admission decision for the group.
	// Every member has the same reverse tuple. Scan all members so a trailing
	// FIN/RST retires SMTP state before the flow-level policy decision.
	r, err := self.inspectReturnPacketsForFlow(
		source.SourceId,
		provideMode,
		packets,
		shareEgressReturn(ipPath, provideMode),
	)
	if err != nil {
		return
	}
	if r != SecurityPolicyResultAllow {
		var blockedBytes int64
		for _, packet := range packets {
			blockedBytes += int64(len(packet))
		}
		self.countBlockEgress(int64(len(packets)), blockedBytes)
		self.recordProviderBlock(source.SourceId, false, len(packets), ByteCount(blockedBytes))
		self.publishProviderDiagnostics(source, transferKey, provideMode)
		return
	}

	returnProvideMode := self.flowReturnProvideMode(source.SourceId, provideMode, ipPath)
	returnTransferKey := providerReplyTransferKey(transferKey, returnProvideMode)
	item := self.takeReturnItemForPackets(packets, recoveryMode)
	if item == nil {
		return
	}
	item.source = source
	item.transferKey = returnTransferKey
	item.provideMode = returnProvideMode
	item.recoveryMode = recoveryMode
	item.ipProtocol = ipPath.Protocol
	if recoveryMode.waitsForProviderReturnAdmission() {
		item.flowContext = ipPath.tcpReturnContext
	}
	item.schedulingKey = ipSendSchedulingKey(ipPath)
	item.batch = true
	for _, packet := range packets {
		item.packets = append(item.packets, MessagePoolShareReadOnly(packet))
		item.packetByteCount += ByteCount(len(packet))
	}
	self.enqueueReturnItemForSource(item, sourceLifecycle)
}

// Borrows the packet: it is valid for this call, a share is kept where the
// frame needs one, and the caller still owns the original afterwards.
func (self *RemoteUserNatProvider) Receive(
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packet []byte,
) {
	self.receiveTransfer(source, TransferKey{}, provideMode, ipPath, packet)
}

// Returns one public/shared packet with a nonblocking disposition.
//
// Borrows the packet, as Receive does.
func (self *RemoteUserNatProvider) receiveTransfer(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packet []byte,
) {
	if self.memoryOperations != nil && !self.memoryOperations.start() {
		return
	}
	if self.memoryOperations != nil {
		defer self.memoryOperations.finish()
	}
	source = source.LocalMask()
	sourceLifecycle := self.acquireSourceLifecycle(source.SourceId)
	if sourceLifecycle == nil {
		return
	}
	defer self.releaseSourceLifecycle(source.SourceId, sourceLifecycle)
	self.receiveTransferWithRecovery(
		source,
		transferKey,
		provideMode,
		receiveRecoveryModeNonblocking,
		ipPath,
		packet,
	)
}

// Returns one keyed NAT packet without dropping its explicit recovery owner.
//
// Borrows the packet. A fixture that builds its own must return it after the
// call; `MessagePoolCopy` into this entry and no return is a leak of one root
// per call, which is how two test cells and one adopted helper leaked before
// the contract was written down.
func (self *RemoteUserNatProvider) receiveTransferWithRecovery(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	recoveryMode receiveRecoveryMode,
	ipPath *IpPath,
	packet []byte,
) {
	self.receiveTransferWithRecoveryAndRelease(
		source,
		transferKey,
		provideMode,
		recoveryMode,
		ipPath,
		packet,
		nil,
	)
}

// receiveTransferWithRecoveryAndRelease attaches a rare lifecycle action to
// the packet's terminal return disposition. The action also runs on every
// early rejection, so callers never need a timeout or a second ownership
// channel to learn that the packet can no longer precede their control work.
func (self *RemoteUserNatProvider) receiveTransferWithRecoveryAndRelease(
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	recoveryMode receiveRecoveryMode,
	ipPath *IpPath,
	packet []byte,
	afterRelease func(),
	terminalReset ...*providerTerminalResetAckTarget,
) {
	pendingAfterRelease := afterRelease
	var pendingTerminalReset *providerTerminalResetAckTarget
	if len(terminalReset) != 0 {
		pendingTerminalReset = terminalReset[0]
	}
	defer func() {
		if pendingTerminalReset != nil {
			pendingTerminalReset.complete(false)
		}
		if pendingAfterRelease != nil {
			HandleError(pendingAfterRelease)
		}
	}()
	// One terminal-reset target belongs to one nonblocking admission attempt.
	// A retrying socket owner may report failed intermediate attempts to its
	// ACK target; it cannot share this final-disposition-only response state.
	if pendingTerminalReset != nil {
		if recoveryMode != receiveRecoveryModeRegenerableControl ||
			source.SourceId == self.client.ClientId() ||
			!providerTerminalResetPacket(ipPath, packet) {
			return
		}
	}
	var flowCtx context.Context
	if ipPath != nil {
		flowCtx = ipPath.tcpReturnContext
	}
	var memory natMemoryReservation
	var sourceLifecycle *providerSourceLifecycle
	var admitted bool
	if pendingTerminalReset != nil {
		memory, sourceLifecycle, admitted = self.startTerminalResetMemoryOperation(source.SourceId, packet, pendingTerminalReset)
	} else {
		memory, sourceLifecycle, admitted = self.startReturnMemoryOperationForSource(
			[][]byte{packet}, recoveryMode, source.SourceId, flowCtx,
		)
	}
	if !admitted {
		return
	}
	defer self.finishMemoryOperation(&memory)
	defer self.releaseSourceLifecycle(source.SourceId, sourceLifecycle)
	source = source.LocalMask()
	// self.client.log.Infof("[trace]provider return packet for %s\n", source.SourceId)

	if self.client.ClientId() == source.SourceId {
		// locally generated traffic should use a separate local user nat
		if self.client.log.V(2).Enabled() {
			self.client.log.Infof("drop remote user nat provider s packet ->%s\n", source.SourceId)
		}
		return
	}
	if isIpFragmentPacket(packet) {
		result := self.egressIpv4Fragments.processOwned(
			source,
			transferKey,
			provideMode,
			MessagePoolCopy(packet),
		)
		if result.packet != nil && self.enqueueFragmentedReturn(
			source,
			transferKey,
			provideMode,
			recoveryMode,
			ipPath,
			result.packet,
			result.fragments,
			sourceLifecycle,
		) {
			result.fragments = nil
		}
		returnIpFragmentProcessResult(result)
		return
	}
	// the provider's egress is the return into the tunnel (destination->client); the reversed
	// provider policy applies the client-ingress source check here, then refreshes the flow so an
	// active download isn't reclaimed while the outbound side is quiet
	shareReturn := shareEgressReturn(ipPath, provideMode)
	r, err := self.inspectReturnPacketsForFlow(
		source.SourceId,
		provideMode,
		[][]byte{packet},
		shareReturn,
	)
	if err != nil {
		// ParseIpPath rejects icmp errors. The one this provider originates
		// for this very flow, its dial-failure signal, is inspected as the
		// flow's return instead; anything else stays dropped (IPV6.md C7).
		returnIpPath, ok := providerDialFailureReturnPath(ipPath, packet)
		if !ok {
			return
		}
		r, err = SecurityPolicyResultAllow, nil
		if !shareReturn {
			r, err = inspectAndRefreshEgressForSenderBorrowed(
				self.securityPolicy,
				source.SourceId,
				provideMode,
				*returnIpPath,
				nil,
			)
		}
		if err != nil {
			return
		}
	}
	if r != SecurityPolicyResultAllow {
		self.countBlockEgress(1, int64(len(packet)))
		self.recordProviderBlock(source.SourceId, false, 1, ByteCount(len(packet)))
		self.publishProviderDiagnostics(source, transferKey, provideMode)
		return
	}

	// echo the recorded return provide mode for the source. A same-network source
	// sends under ProvideMode_Network; its return traffic is also network mode,
	// which uses the network relationship (no companion contract) so the device
	// receives it as network mode and skips the public ingress rules. Other
	// modes ride a companion contract (verified as Stream) as before.
	returnProvideMode := self.flowReturnProvideMode(source.SourceId, provideMode, ipPath)
	returnTransferKey := providerReplyTransferKey(transferKey, returnProvideMode)
	item := self.takeReturnItemForPackets([][]byte{packet}, recoveryMode)
	if item == nil {
		if pendingTerminalReset != nil {
			self.congestionDrops.addReturnQueue(1, ByteCount(len(packet)))
			self.refuseTerminalReset(pendingTerminalReset, sourceLifecycle)
		}
		return
	}
	item.source = source
	item.transferKey = returnTransferKey
	item.provideMode = returnProvideMode
	item.recoveryMode = recoveryMode
	item.ipProtocol = ipPath.Protocol
	if recoveryMode.waitsForProviderReturnAdmission() {
		item.flowContext = ipPath.tcpReturnContext
	}
	item.schedulingKey = ipSendSchedulingKey(ipPath)
	item.packet = MessagePoolShareReadOnly(packet)
	item.packetByteCount = ByteCount(len(packet))
	item.afterRelease = pendingAfterRelease
	pendingAfterRelease = nil
	item.terminalReset = pendingTerminalReset
	pendingTerminalReset = nil
	self.enqueueReturnItemForSource(item, sourceLifecycle)
}

// `connect.ReceiveFunction`
func (self *RemoteUserNatProvider) ClientReceive(source TransferPath, frames []*protocol.Frame, peer Peer) {
	if peer.ProvideMode == protocol.ProvideMode_Service {
		self.refuseServiceFrames(frames)
		return
	}
	if peer.delivery != nil {
		self.receiveReliableFrames(source, frames, peer)
		return
	}
	if natProtocolOnlyFrames(frames) {
		if providerReturnBatchMaxFrames < len(frames) || self.memoryOperations != nil && !self.memoryOperations.start() {
			return
		}
		if self.memoryOperations != nil {
			defer self.memoryOperations.finish()
		}
		self.clientReceiveAdmitted(source, frames, peer)
		return
	}
	memory, admitted := self.startMemoryOperation(providerFrameOperationBytes(frames))
	if !admitted {
		self.receiveControlFrames(source, frames, peer)
		self.receiveIngressFrames(source, frames, peer)
		return
	}
	defer self.finishMemoryOperation(&memory)
	self.clientReceiveAdmitted(source, frames, peer)
}

// A Service source gets no ip through a provider, whatever policy this provider
// runs: a disabled or custom one would pass it. The client refuses these frames
// before any callback (`Client.admitServiceFrames`), so this holds the rule at the
// provider should that ever change. It creates no source state and sends nothing
// back, since a provider never answers a Service source.
func (self *RemoteUserNatProvider) refuseServiceFrames(frames []*protocol.Frame) {
	var byteCount int64
	for _, frame := range frames {
		if frame != nil {
			byteCount += int64(len(frame.MessageBytes))
		}
	}
	self.client.subprotocols.droppedServiceIp.Add(uint64(len(frames)))
	self.countBlockIngress(int64(len(frames)), byteCount)
}

// Ordinary DATA admission retains its callback workspace. Validated protocol
// callbacks hold the same lifecycle gate without a packet-byte claim. full says
// that only a place among the healthy sources was missing
// (acquireSourceLifecycleOrFull); the frames are then untouched.
func (self *RemoteUserNatProvider) clientReceiveAdmitted(source TransferPath, frames []*protocol.Frame, peer Peer) (admitted bool, full bool) {
	// receive functions should be non-blocking
	// clients should manage their own congestion protocols on top to avoid overflowing the sequence queues
	if source.IsControlSource() {
		self.retireDisconnectedSenders(frames)
		return true, false
	}
	source = source.LocalMask()
	sourceLifecycle, full := self.acquireSourceLifecycleOrFull(source.SourceId)
	if sourceLifecycle == nil {
		return false, full
	}
	defer self.releaseSourceLifecycle(source.SourceId, sourceLifecycle)
	transferKey := peer.TransferKey
	// Every flow these frames open reaches the NAT's egress hook with this
	// peer's seals, contract and session key, on whichever lane it takes. A
	// NAT without a hook carries none, at no cost; one installed after this
	// callback meets these packets' flows unsealed, and denies them.
	var egressPeer *Peer
	if self.natEgress().hooked() {
		owned := peer
		owned.delivery = nil
		egressPeer = &owned
	}

	provideMode := peer.ProvideMode
	// C18: a hook that takes FriendsAndFamily flows to private destinations
	// decides them in place of the public rules, which would make each one
	// an incident (`EgressHook.FriendsAndFamilyEgress`).
	shareEgress := provideMode == protocol.ProvideMode_FriendsAndFamily &&
		self.natEgress().friendsAndFamilyEgress()
	// One observation per delivered Pack is enough. The former call inside
	// every packet case serialized a large coalesced return batch on this
	// provider-global lock even though every frame has the same source and
	// relationship.
	self.recordSourceProvideMode(source.SourceId, provideMode)
	self.refreshP2pPriority(source.SourceId, provideMode)

	// Collect allowed packets into exact directional flows before crossing the
	// LocalUserNat queue. This keeps every queued batch homogeneous without
	// changing first-seen group or in-flow order.
	var packetGroups []*ipPacketGroup
	packetGroupsByKey := map[ipPacketFlowKey]*ipPacketGroup{}
	// A synthesized policy reset must enter the bounded return sequence before
	// diagnostics for the same rejection. The barrier is allocated only on the
	// rare SMTP-block path; its completion never blocks a return worker.
	var diagnosticsAfterReset chan struct{}
	for _, frame := range frames {
		switch frame.MessageType {
		case protocol.MessageType_IpIpPing:
			if !frame.Raw && len(frame.MessageBytes) != 0 {
				var ping protocol.IpPing
				if ProtoUnmarshal(frame.MessageBytes, &ping) == nil && ping.GetReceiptOnly() {
					continue
				}
			}
			if self.client.log.V(1).Enabled() {
				self.client.log.Infof("[ip]provider ping <- %s(%d)\n", source, provideMode)
			}
			// Receive callback frames are borrowed and valid only until this
			// callback returns. The send queue is asynchronous, so forwarding
			// `frame` itself lets the decoded-frame pool reset/reuse it before
			// SendSequence serializes it. Besides corrupting the echo, that can
			// make contract accounting charge the original empty IpPing and
			// later acknowledge whatever larger frame reused the object,
			// terminating the whole send sequence with "Bad accounting".
			//
			// Keep the payload alive with a read-only share and give the send
			// its own frame object. IpPing is rare, so the one small object is
			// preferable to letting a callback-lifetime object escape.
			echoBytes := MessagePoolShareReadOnly(frame.MessageBytes)
			echoFrame := &protocol.Frame{
				MessageType:  frame.MessageType,
				MessageBytes: echoBytes,
				Raw:          frame.Raw,
			}
			// echo the recorded return provide mode for the source, like the
			// provider's other return traffic. A same-network source pings
			// under ProvideMode_Network; its echo is also network mode (no
			// companion contract). For other modes the source only provides
			// ProvideMode_Stream, so a forward contract would be rejected
			// (no permission); the echo rides a companion contract instead.
			returnProvideMode := self.sourceReturnProvideMode(source.SourceId, provideMode)
			returnTransferKey := providerReplyTransferKey(transferKey, returnProvideMode)
			returnOptions := providerReturnTransferOptions(
				self.client.settings.DefaultTransferOpts,
				returnProvideMode,
				returnTransferKey,
			)
			if !self.client.SendWithTimeout(
				echoFrame,
				source.SourceId,
				func(err error) {},
				0,
				returnOptions,
				returnTransferKey,
			) {
				self.congestionDrops.addReturnSend(1, ByteCount(len(echoBytes)))
				MessagePoolReturn(echoBytes)
			}
		case protocol.MessageType_IpIpPacketToProvider:
			packetBytes, err := ipPacketToProviderBytes(frame)
			if err != nil {
				panic(err)
			}
			if isIpFragmentPacket(packetBytes) {
				result := self.ingressIpv4Fragments.processOwned(
					source,
					transferKey,
					provideMode,
					MessagePoolCopy(packetBytes),
				)
				if result.packet != nil {
					var ipPath IpPath
					payload, parseErr := parseIpPathWithPayloadBorrowed(result.packet, &ipPath)
					if parseErr == nil && ipPath.Protocol == IpProtocolUdp {
						r, inspectErr := SecurityPolicyResultAllow, error(nil)
						if !shareEgress || !egressPrivateAddress(ipPath.DestinationIp) {
							r, inspectErr = inspectAndRefreshIngressForSenderBorrowed(
								self.securityPolicy,
								source.SourceId,
								provideMode,
								ipPath,
								payload,
							)
						}
						if inspectErr == nil && r == SecurityPolicyResultAllow {
							if 0 < len(result.fragments) && appendIpPacketGroup(
								&packetGroups,
								packetGroupsByKey,
								&ipPath,
								payload,
								result.fragments[0],
							) {
								for _, fragment := range result.fragments[1:] {
									if !appendIpPacketGroup(
										&packetGroups,
										packetGroupsByKey,
										&ipPath,
										payload,
										fragment,
									) {
										panic("validated IPv4 fragment group lost its flow identity")
									}
								}
								result.fragments = nil
							}
						} else if inspectErr == nil {
							var fragmentByteCount int64
							for _, fragment := range result.fragments {
								fragmentByteCount += int64(len(fragment))
							}
							self.countBlockIngress(int64(len(result.fragments)), fragmentByteCount)
							self.recordProviderBlock(
								source.SourceId,
								true,
								len(result.fragments),
								ByteCount(fragmentByteCount),
							)
							if r == SecurityPolicyResultIncident {
								self.client.ReportAbuse(source)
							}
						}
					}
				}
				returnIpFragmentProcessResult(result)
				continue
			}

			var ipPath IpPath
			payload, err := parseIpPathWithPayloadBorrowed(packetBytes, &ipPath)
			if err == nil {
				// The provider independently enforces the same SMTP encryption
				// boundary as the client. This must precede the reversed general
				// policy: TCP/587 (and its alternates, smtpStandardPort)
				// legitimately starts with a small plaintext EHLO/STARTTLS
				// exchange, while transaction/authentication commands are
				// forbidden until a TLS ClientHello has been observed.
				if self.smtpIngressGuard.inspectForOwner(
					source.SourceId,
					&ipPath,
					payload,
				) == smtpEgressReject {
					self.countBlockIngress(1, int64(len(packetBytes)))
					self.recordProviderBlock(source.SourceId, true, 1, ByteCount(len(packetBytes)))
					var afterResetRelease func()
					if diagnosticsAfterReset == nil {
						diagnosticsAfterReset = make(chan struct{})
						barrier := diagnosticsAfterReset
						afterResetRelease = func() {
							self.startMemoryWorker(func() {
								select {
								case <-barrier:
									self.publishProviderDiagnostics(source, transferKey, provideMode)
								case <-self.ctx.Done():
								}
							})
						}
					}
					deliverTcpPolicyReset(
						func(
							resetSource TransferPath,
							resetProvideMode protocol.ProvideMode,
							resetPath *IpPath,
							reset []byte,
						) {
							self.receiveTransferWithRecoveryAndRelease(
								resetSource,
								transferKey,
								resetProvideMode,
								receiveRecoveryModeRegenerableControl,
								resetPath,
								reset,
								afterResetRelease,
							)
						},
						source,
						provideMode,
						&ipPath,
						packetBytes,
					)
					continue
				}
				// the provider's ingress is the remote client's egress (outbound, received from the
				// tunnel); the reversed provider policy applies the client-egress DPI here, except
				// to a share's flow to a private destination, which the egress hook decides
				r, err := SecurityPolicyResultAllow, error(nil)
				if !shareEgress || !egressPrivateAddress(ipPath.DestinationIp) {
					r, err = inspectAndRefreshIngressForSenderBorrowed(
						self.securityPolicy,
						source.SourceId,
						provideMode,
						ipPath,
						payload,
					)
				}
				if err == nil {
					switch r {
					case SecurityPolicyResultAllow:
						var packet []byte
						if frame.Raw && !protocolOnlyFrame(frame.MessageType, true, packetBytes) {
							packet = MessagePoolShareReadOnly(packetBytes)
						} else {
							// A protocol owner must not retain the DATA root of
							// a larger mixed Pack after its ordinary credit retires.
							packet = MessagePoolCopy(packetBytes)
						}
						if !appendIpPacketGroup(
							&packetGroups,
							packetGroupsByKey,
							&ipPath,
							payload,
							packet,
						) {
							MessagePoolReturn(packet)
						}
					default:
						// drop or incident: blocked by the provider security policy
						self.countBlockIngress(1, int64(len(packetBytes)))
						self.recordProviderBlock(source.SourceId, true, 1, ByteCount(len(packetBytes)))
						if r == SecurityPolicyResultIncident {
							self.client.ReportAbuse(source)
						}
					}
				}
			}
		}
	}
	// A block observed while processing this callback increments the source's
	// generation. Normally publish that final state after the borrowed frame
	// loop. If a reset was synthesized, release its completion instead; that
	// makes diagnostics strictly lower priority than the recovery packet.
	if diagnosticsAfterReset == nil {
		self.publishProviderDiagnostics(source, transferKey, provideMode)
	} else {
		close(diagnosticsAfterReset)
	}

	for _, packetGroup := range packetGroups {
		if peer.delivery != nil && packetGroup.ipPath.Protocol == IpProtocolTcp {
			for _, packet := range packetGroup.packets {
				self.queueReliablePacket(source, peer, sourceLifecycle, packetGroup.ipPath, packet)
			}
			continue
		}
		c := func() bool {
			dropPacketGroup := func() {
				var count int
				var bytes ByteCount
				for _, packet := range packetGroup.packets {
					if packet == nil {
						continue
					}
					count++
					bytes += ByteCount(len(packet))
					MessagePoolReturn(packet)
				}
				self.congestionDrops.addIngressNat(count, bytes)
			}
			// Extend the exact-source admission through LocalUserNat queue and
			// shard disposition. The outer callback admission alone ends when
			// this handoff returns, before a queued packet reaches its protocol
			// tombstone.
			if self.beforeLocalUserNatAdmissionForTest != nil {
				self.beforeLocalUserNatAdmissionForTest(
					source.SourceId,
					packetGroup.packets,
				)
			}
			if !sourceLifecycle.admissions.start() {
				dropPacketGroup()
				return false
			}
			success := self.localUserNat.sendEgressTransferPacketsWithTimeout(
				source,
				transferKey,
				provideMode,
				egressPeer,
				packetGroup.packets,
				0,
				func() {
					self.releaseSourceLifecycle(source.SourceId, sourceLifecycle)
				},
			)
			if success {
				self.countRemoteIngress(
					peer.TransportType,
					int64(len(packetGroup.packets)),
					packetGroup.byteCount,
				)
			} else {
				// A flow group can contain both upload data and the ACKs
				// needed to release its download replay owners. If the data
				// admission refused the group, offer each small independent
				// control without a packet-byte claim before discarding it.
				// Each successful handoff owns its packet and source gate.
				if self.memoryBudget() != nil {
					for i, packet := range packetGroup.packets {
						if !smallNatControlPacket(packet) || !sourceLifecycle.admissions.start() {
							continue
						}
						if self.localUserNat.sendEgressTransferPacketsWithTimeout(
							source, transferKey, provideMode, egressPeer, [][]byte{packet}, 0,
							func() { self.releaseSourceLifecycle(source.SourceId, sourceLifecycle) },
						) {
							self.countRemoteIngress(peer.TransportType, 1, ByteCount(len(packet)))
							packetGroup.packets[i] = nil
						}
					}
				}
				dropPacketGroup()
			}
			return success
		}
		if self.client.log.V(2).Enabled() {
			TraceWithReturn(
				fmt.Sprintf("[unpr]%d %s<-%s", len(packetGroup.packets), self.client.ClientTag(), source.SourceId),
				c,
			)
		} else {
			c()
		}
	}
	return true, false
}

// RequestClose is safe from an inline stats callback. Cancellation schedules
// the constructor-owned Close join after the callback has returned.
func (self *RemoteUserNatProvider) RequestClose() {
	if self.cancel != nil {
		self.cancel()
	}
}

// Close joins packet and stats workers. Do not call it synchronously from a
// packet-stats callback; RequestClose is the callback-safe shutdown edge.
func (self *RemoteUserNatProvider) Close() {
	self.closeOnce.Do(func() {
		if self.memoryOperations != nil {
			self.memoryOperations.close()
		}
		if self.contractStatusUnsub != nil {
			self.contractStatusUnsub()
		}
		if self.clientUnsub != nil {
			self.clientUnsub()
		}
		if self.localUserNatUnsub != nil {
			self.localUserNatUnsub()
		}
		if self.contractStatusAdmissions != nil {
			self.contractStatusAdmissions.close()
			<-self.contractStatusAdmissions.Done()
		}
		// Cancel before closing admission so an in-flight synchronous TCP retry
		// can return. The admission wait makes packet ownership quiescent before
		// Close returns; the final drain covers datagrams admitted just before
		// cancellation stopped their sender worker.
		if self.cancel != nil {
			self.cancel()
		}
		self.stateLock.Lock()
		self.sourceLifecycleClosed = true
		self.sourceRetirementClosed = true
		sourceLifecycles := make(
			[]*providerSourceLifecycle,
			0,
			len(self.sourceLifecycles),
		)
		for _, sourceLifecycle := range self.sourceLifecycles {
			sourceLifecycle.admissions.close()
			sourceLifecycle.cancel()
			sourceLifecycles = append(sourceLifecycles, sourceLifecycle)
		}
		wakeSourceRetirement := self.sourceRetirementNotify != nil
		self.stateLock.Unlock()
		if wakeSourceRetirement {
			self.wakeSourceRetirementWorkers()
		}
		self.ingressIpv4Fragments.close()
		self.egressIpv4Fragments.close()
		self.returnStateLock.Lock()
		self.returnClosed = true
		self.returnStateLock.Unlock()
		if self.beforeReturnAdmissionsWaitForTest != nil {
			self.beforeReturnAdmissionsWaitForTest()
		}
		self.returnAdmissions.Wait()
		self.returnWorkers.Wait()
		if self.datagramSender != nil {
			<-self.datagramSender.done
		}
		for _, queue := range self.returnSendQueues {
		drainQueue:
			for {
				select {
				case item := <-queue:
					self.releaseReturnItem(item)
				default:
					break drainQueue
				}
			}
		}
		for _, sourceLifecycle := range sourceLifecycles {
			<-sourceLifecycle.admissions.Done()
		}
		if self.memoryOperations != nil {
			<-self.memoryOperations.Done()
		}
		self.packetStatsWorkers.Wait()
		waitNatProviderSecurityPolicy(self.securityPolicy)
		self.sourceRetirementWorkers.Wait()
		// the contended worker begins releases, so it stops before their join
		self.contendedSourceReleaseWorker.Wait()
		self.unreachableSourceReleaseWorkers.Wait()
		self.localUserNat.releaseSourceRetirementOwner(self.sourceRetirementOwnerId)
		self.smtpIngressGuard.close()
		if self.memoryBudget() != nil {
			clearNatProviderSecurityPolicy(self.securityPolicy)
		}
		self.ingressIpv4Fragments.close()
		self.egressIpv4Fragments.close()
		self.stateLock.Lock()
		self.sourceProvideMode = nil
		self.sourceP2pPriorityRefresh = nil
		self.sourceDiagnostics = nil
		self.sourceAckEvidences = nil
		self.sourceLifecycles = nil
		self.cleanedSourceHead = nil
		self.cleanedSourceTail = nil
		for id, subscription := range self.packetStatsSubscriptions {
			self.packetStatsCallbacks.Remove(id)
			subscription.close()
			delete(self.packetStatsSubscriptions, id)
		}
		self.stateLock.Unlock()
		for {
			select {
			case <-self.returnItemPool:
			default:
				self.releaseFixedMemoryOwner()
				return
			}
		}
	})
}

// this is a basic implementation. See `RemoteUserNatWindowedClient` for a more robust implementation
type RemoteUserNatClient struct {
	client                *Client
	cancel                context.CancelFunc
	receivePacketCallback ReceivePacketFunction
	securityPolicy        SecurityPolicy
	smtpEgressGuard       smtpEgressGuard
	egressIpv4Fragments   ipv4FragmentGate
	ingressIpv4Fragments  ipv4FragmentGate
	// the provider dial-failure signals admitted to the local stack
	// (ip_remote_user_nat_dial_failure.go)
	dialFailures remoteUserNatDialFailures
	pathTable    *pathTable
	// the provide mode of the source packets
	// for locally generated packets this is `ProvideMode_Network`
	provideMode       protocol.ProvideMode
	localUserNat      *LocalUserNat
	closeCallback     func()
	clientUnsub       func()
	localUserNatUnsub func()

	stateLock           sync.Mutex
	allowDirect         bool
	localSecurityBypass bool
}

func NewRemoteUserNatClient(
	client *Client,
	receivePacketCallback ReceivePacketFunction,
	destinations []MultiHopId,
	provideMode protocol.ProvideMode,
) *RemoteUserNatClient {
	return NewRemoteUserNatClientWithClose(client, receivePacketCallback, destinations, provideMode, nil)
}

func NewRemoteUserNatClientWithClose(
	client *Client,
	receivePacketCallback ReceivePacketFunction,
	destinations []MultiHopId,
	provideMode protocol.ProvideMode,
	closeCallback func(),
) *RemoteUserNatClient {
	return NewRemoteUserNatClientWithSettings(
		client,
		receivePacketCallback,
		destinations,
		provideMode,
		closeCallback,
		DefaultRemoteUserNatClientSettings(),
	)
}

// What a `RemoteUserNatClient` is built with beyond its destinations.
type RemoteUserNatClientSettings struct {
	// Builds the client's security policy, as
	// `MultiClientSettings.SecurityPolicyGenerator` does the multi client's.
	// Nil is the default, DefaultSecurityPolicyWithStats.
	SecurityPolicyGenerator func(context.Context, *SecurityPolicyStatsCollector) SecurityPolicy
}

// The client policy, as a `RemoteUserNatClient` has always built it. New
// settings on every call.
func DefaultRemoteUserNatClientSettings() *RemoteUserNatClientSettings {
	return &RemoteUserNatClientSettings{
		SecurityPolicyGenerator: DefaultSecurityPolicyWithStats,
	}
}

// NewRemoteUserNatClientWithClose on settings, nil the defaults.
func NewRemoteUserNatClientWithSettings(
	client *Client,
	receivePacketCallback ReceivePacketFunction,
	destinations []MultiHopId,
	provideMode protocol.ProvideMode,
	closeCallback func(),
	settings *RemoteUserNatClientSettings,
) *RemoteUserNatClient {
	if settings == nil {
		settings = DefaultRemoteUserNatClientSettings()
	}
	securityPolicyGenerator := settings.SecurityPolicyGenerator
	if securityPolicyGenerator == nil {
		securityPolicyGenerator = DefaultSecurityPolicyWithStats
	}
	pathTable := newPathTable(destinations)

	localUserNatSettings := DefaultLocalUserNatSettings()
	// no ulimit for local traffic
	localUserNatSettings.UdpBufferSettings.UserLimit = 0
	localUserNatSettings.TcpBufferSettings.UserLimit = 0
	localUserNat := NewLocalUserNat(client.Ctx(), "remote local", localUserNatSettings)

	// the security policy runs a background scan goroutine; scope it to this client (a child of
	// the client ctx) so Close stops it rather than leaking it for the life of the client
	cancelCtx, cancel := context.WithCancel(client.Ctx())
	userNatClient := &RemoteUserNatClient{
		client:                client,
		cancel:                cancel,
		receivePacketCallback: receivePacketCallback,
		securityPolicy:        securityPolicyGenerator(cancelCtx, DefaultSecurityPolicyStatsCollector()),
		pathTable:             pathTable,
		provideMode:           provideMode,
		localUserNat:          localUserNat,
		closeCallback:         closeCallback,
	}

	clientUnsub := client.AddReceiveCallback(userNatClient.ClientReceive)
	userNatClient.clientUnsub = clientUnsub

	userNatClient.localUserNatUnsub = localUserNat.AddReceivePacketCallback(receivePacketCallback)

	return userNatClient
}

func (self *RemoteUserNatClient) Destinations() []MultiHopId {
	return self.pathTable.Destinations()
}

func (self *RemoteUserNatClient) DestinationIds() []Id {
	return self.pathTable.DestinationIds()
}

func (self *RemoteUserNatClient) SecurityPolicyStats(reset bool) SecurityPolicyStats {
	return self.securityPolicy.Stats().Stats(reset)
}

// SecurityPolicyReasons returns the egress verdict-reason counts per port.
func (self *RemoteUserNatClient) SecurityPolicyReasons(reset bool) SecurityPolicyReasonStats {
	return self.securityPolicy.Stats().Reasons(reset)
}

// `SendPacketFunction`
func (self *RemoteUserNatClient) SendPacket(source TransferPath, provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool {
	if isIpFragmentPacket(packet) {
		result := self.egressIpv4Fragments.processOwned(
			source,
			TransferKey{},
			provideMode,
			packet,
		)
		if result.packet != nil {
			if self.sendReassembledUdpFragments(
				source,
				provideMode,
				result.packet,
				result.fragments,
				timeout,
			) {
				// The local NAT or Transfer now owns every original fragment.
				result.fragments = nil
			}
		}
		returnIpFragmentProcessResult(result)
		// Fragment admission consumes the input even when the completed
		// datagram is rejected by policy. Returning true preserves the
		// SendPacket ownership contract; block/drop accounting happens at the
		// completed-datagram boundary.
		return true
	}

	relationship := egressRelationship(provideMode, self.provideMode)

	var ipPath IpPath
	payload, err := parseIpPathWithPayloadBorrowed(packet, &ipPath)
	if err != nil {
		return false
	}
	// TCP/25 is a deliberate kill-switch exception: it is routed directly
	// before CFAA inspection so an SMTP relay attempt can never reach a
	// provider. Ports 465/587 and their alternates (smtpStandardPort) stay
	// remote, but only after their per-flow SMTP state has accepted this
	// segment.
	if smtpRoutesLocally(&ipPath) {
		return self.localUserNat.SendPacket(source, provideMode, packet, 0)
	}
	if self.smtpEgressGuard.inspect(&ipPath, payload) == smtpEgressReject {
		deliverTcpPolicyReset(
			self.receivePacketCallback,
			source,
			provideMode,
			&ipPath,
			packet,
		)
		return false
	}
	r, err := inspectAndRefreshEgressBorrowed(self.securityPolicy, relationship, ipPath, payload)
	if err != nil {
		return false
	}

	switch r {
	case SecurityPolicyResultAllow:
		destination, err := self.pathTable.SelectDestination(packet)
		if err != nil {
			// drop
			return false
		}
		if 0 < destination.Len() {
			// before the send consumes the packet that ipPath borrows
			self.dialFailures.syn(&ipPath, destination.Tail())
		}
		transferOptions := self.client.settings.DefaultTransferOpts
		transferOptions.NoBudget = protocolOnlyFrame(protocol.MessageType_IpIpPacketToProvider, true, packet)
		transferOptions.DeliverImmediately = immediateIpAckFrame(protocol.MessageType_IpIpPacketToProvider, true, packet)

		// The default v2 path embeds the raw frame in the pooled SendPack. It
		// consumes packet only when the send accepts it and avoids both a frame
		// allocation and the extra share that previously left the caller's
		// original reference outstanding after a successful send.
		if 2 <= DefaultProtocolVersion {
			success, _ := self.client.sendRawMultiHopWithTimeoutDetailed(
				protocol.MessageType_IpIpPacketToProvider,
				packet,
				destination,
				nil,
				0,
				timeout,
				transferOptions,
				// This layer has already parsed the packet for policy and
				// routing, so it knows the flow and the transfer layer does
				// not. Telling it costs nothing — the key never crosses the
				// wire — and it is the provider's own derivation rather than a
				// second five-tuple hash that would have to agree with it.
				//
				// Note what this is and is not. This single-destination client
				// is not a production path: the only non-test reference in
				// connect, the SDK or the server is a commented-out line, and
				// production client traffic goes through the multi client,
				// which already passes this option at both of its IP send
				// sites. So this is not a head-of-line fix; it is making the
				// fixture behave the way production does, which matters
				// because several cells drive traffic through this layer and
				// would otherwise measure a queueing behaviour the shipping
				// path does not have.
				scheduleIpFlow(&ipPath),
			)
			return success
		}

		frame, err := ipPacketToProviderFrame(packet, DefaultProtocolVersion)
		if err != nil {
			panic(err)
		}

		// the sender will control transfer
		// note udp is sent with ack because because otherwise the delivery reliability will mulitply with the egress
		success := self.client.SendMultiHopWithTimeout(
			frame,
			destination,
			func(err error) {},
			timeout,
			transferOptions,
			scheduleIpFlow(&ipPath),
		)
		if success {
			// Legacy serialization copied the packet into frame.MessageBytes;
			// consume the caller's packet only after the queue accepts the copy.
			MessagePoolReturn(packet)
		} else {
			MessagePoolReturn(frame.MessageBytes)
		}
		return success
	case SecurityPolicyResultDrop:
		if self.LocalSecurityBypass() {
			return self.localUserNat.SendPacket(source, provideMode, packet, 0)
		} else {
			return false
		}
	default:
		return false
	}
}

// Runs device-side policy once on a complete fragmented UDP datagram, then
// forwards the original MTU-sized ip fragments (either family) as one ordered
// Transfer group. Other fragmented protocols are rejected; TCP should segment
// at MSS, and accepting a partial TCP/SMTP header would create a
// policy-evasion path.
func (self *RemoteUserNatClient) sendReassembledUdpFragments(
	source TransferPath,
	provideMode protocol.ProvideMode,
	reassembled []byte,
	fragments [][]byte,
	timeout time.Duration,
) bool {
	if len(fragments) == 0 {
		return false
	}
	ipPath, payload, err := ParseIpPathWithPayload(reassembled)
	if err != nil || ipPath.Protocol != IpProtocolUdp {
		return false
	}
	relationship := egressRelationship(provideMode, self.provideMode)
	r, err := inspectAndRefreshEgressBorrowed(self.securityPolicy, relationship, *ipPath, payload)
	if err != nil {
		return false
	}
	if r == SecurityPolicyResultDrop && self.LocalSecurityBypass() {
		return self.localUserNat != nil && self.localUserNat.SendPackets(
			source,
			provideMode,
			fragments,
			timeout,
		)
	}
	if r != SecurityPolicyResultAllow || self.client == nil || self.pathTable == nil {
		return false
	}
	destination, err := self.pathTable.SelectDestination(reassembled)
	if err != nil {
		return false
	}
	frames := make([]*protocol.Frame, len(fragments))
	for i, fragment := range fragments {
		frame, frameErr := ipPacketToProviderFrame(fragment, DefaultProtocolVersion)
		if frameErr != nil {
			for _, built := range frames[:i] {
				if !built.Raw {
					MessagePoolReturn(built.MessageBytes)
				}
			}
			return false
		}
		frames[i] = frame
	}
	success, sendErr := self.client.sendMultiHopGroupWithTimeoutDetailed(
		frames,
		destination,
		func(error) {},
		timeout,
		scheduleIpFlow(ipPath),
	)
	if sendErr != nil || !success {
		for _, frame := range frames {
			if !frame.Raw {
				MessagePoolReturn(frame.MessageBytes)
			}
		}
		return false
	}
	for i, frame := range frames {
		if !frame.Raw {
			MessagePoolReturn(fragments[i])
		}
	}
	return true
}

// SendPacketBatch consumes every packet and reports the exact number accepted
// by the basic remote client's existing per-packet multi-hop send path.
func (self *RemoteUserNatClient) SendPacketBatch(
	source TransferPath,
	provideMode protocol.ProvideMode,
	packets [][]byte,
	timeout time.Duration,
) int {
	acceptedCount := 0
	for _, packet := range packets {
		if self.SendPacket(source, provideMode, packet, timeout) {
			acceptedCount += 1
		} else {
			MessagePoolReturn(packet)
		}
	}
	return acceptedCount
}

// `connect.ReceiveFunction`
func (self *RemoteUserNatClient) ClientReceive(source TransferPath, frames []*protocol.Frame, peer Peer) {
	// only process frames from the destinations
	// if allow := self.sourceFilter[source]; !allow {
	//     return
	// }

	for _, frame := range frames {
		// self.client.log.Infof("[trace]receive frame %s\n", frame.MessageType)
		switch frame.MessageType {
		case protocol.MessageType_IpIpPacketFromProvider:
			packet, err := ipPacketFromProviderBytes(frame)
			if err != nil {
				panic(err)
			}
			if isIpFragmentPacket(packet) {
				result := self.ingressIpv4Fragments.processOwned(
					source,
					peer.TransferKey,
					peer.ProvideMode,
					MessagePoolCopy(packet),
				)
				if result.packet != nil {
					ipPath, parseErr := ParseIpPath(result.packet)
					if parseErr == nil && ipPath.Protocol == IpProtocolUdp {
						self.smtpEgressGuard.retireReturn(ipPath)
						self.securityPolicy.RefreshIngress(ipPath)
						for _, fragment := range result.fragments {
							fragment := fragment
							HandleError(func() {
								self.receivePacketCallback(
									source,
									peer.ProvideMode,
									ipPath,
									fragment,
								)
							})
						}
					}
				}
				returnIpFragmentProcessResult(result)
				continue
			}

			ipPath, err := ParseIpPath(packet)
			if err == nil {
				self.smtpEgressGuard.retireReturn(ipPath)
				self.securityPolicy.RefreshIngress(ipPath)
				self.dialFailures.reply(ipPath)
				// Deliberate device-TUN exception from CODESTYLE.md: Transfer
				// acknowledges only after this borrowed packet returns, so the
				// synchronous final injection is its receive-side flow control.
				// This exception does not permit another send or queued wait here.
				HandleError(func() {
					self.receivePacketCallback(
						source,
						peer.ProvideMode,
						ipPath,
						packet,
					)
				})
			} else if ingressIpPath, ok := self.dialFailures.admit(source.SourceId, packet); ok {
				// the provider could not dial an outstanding syn: the local
				// stack fails that connect at once (IPV6.md C7)
				HandleError(func() {
					self.receivePacketCallback(
						source,
						peer.ProvideMode,
						ingressIpPath,
						packet,
					)
				})
			}
			// else not an ip packet, drop
		}
	}
}

func (self *RemoteUserNatClient) Shuffle() {
}

func (self *RemoteUserNatClient) Close() {
	// self.client.RemoveReceiveCallback(self.clientCallbackId)
	self.cancel()
	self.egressIpv4Fragments.close()
	self.ingressIpv4Fragments.close()
	self.localUserNat.Close()
	self.localUserNatUnsub()
	self.clientUnsub()
	if self.closeCallback != nil {
		self.closeCallback()
	}
}

// A successful join makes this client's local packet dispatcher and all of
// its protocol flows ownership-terminal. The underlying transfer client
// remains owned by its caller.
func (self *RemoteUserNatClient) CloseAndWait(ctx context.Context) error {
	self.Close()
	if self.localUserNat == nil {
		return nil
	}
	return self.localUserNat.CloseAndWait(ctx)
}

func (self *RemoteUserNatClient) SetAllowDirect(allowDirect bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.allowDirect = allowDirect
}

func (self *RemoteUserNatClient) AllowDirect() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.allowDirect
}

func (self *RemoteUserNatClient) SetLocalSecurityBypass(localSecurityBypass bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.localSecurityBypass = localSecurityBypass
}

func (self *RemoteUserNatClient) LocalSecurityBypass() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.localSecurityBypass
}

type pathTable struct {
	destinations []MultiHopId

	// TODO clean up entries that haven't been used in some time
	paths4 map[Ip4Path]MultiHopId
	paths6 map[Ip6Path]MultiHopId
}

func newPathTable(destinations []MultiHopId) *pathTable {
	return &pathTable{
		destinations: destinations,
		paths4:       map[Ip4Path]MultiHopId{},
		paths6:       map[Ip6Path]MultiHopId{},
	}
}

func (self *pathTable) Destinations() []MultiHopId {
	return slices.Clone(self.destinations)
}

func (self *pathTable) DestinationIds() []Id {
	var clientIds []Id
	for _, destination := range self.destinations {
		clientIds = append(clientIds, destination.Tail())
	}
	return clientIds
}

func (self *pathTable) SelectDestination(packet []byte) (MultiHopId, error) {
	if len(self.destinations) == 0 {
		return MultiHopId{}, fmt.Errorf("No destinations")
	}
	if len(self.destinations) == 1 {
		return self.destinations[0], nil
	}

	ipPath, err := ParseIpPath(packet)
	if err != nil {
		return MultiHopId{}, err
	}
	switch ipPath.Version {
	case 4:
		ip4Path := ipPath.ToIp4Path()
		if destination, ok := self.paths4[ip4Path]; ok {
			return destination, nil
		}
		i := mathrand.IntN(len(self.destinations))
		destination := self.destinations[i]
		self.paths4[ip4Path] = destination
		return destination, nil
	case 6:
		ip6Path := ipPath.ToIp6Path()
		if destination, ok := self.paths6[ip6Path]; ok {
			return destination, nil
		}
		i := mathrand.IntN(len(self.destinations))
		destination := self.destinations[i]
		self.paths6[ip6Path] = destination
		return destination, nil
	default:
		// no support for this version
		return MultiHopId{}, fmt.Errorf("No support for ip version %d", ipPath.Version)
	}
}

type IpProtocol int

const (
	IpProtocolUnknown IpProtocol = 0
	IpProtocolTcp     IpProtocol = 1
	IpProtocolUdp     IpProtocol = 2
	IpProtocolIcmp    IpProtocol = 3
)

func (self IpProtocol) String() string {
	switch self {
	case IpProtocolTcp:
		return "tcp"
	case IpProtocolUdp:
		return "udp"
	case IpProtocolIcmp:
		return "icmp"
	default:
		return "unknown"
	}
}

type IpPath struct {
	Version         int
	Protocol        IpProtocol
	SourceIp        net.IP
	SourcePort      int
	DestinationIp   net.IP
	DestinationPort int

	SequenceNumber    uint32
	AckSequenceNumber uint32
	// TcpWindowSize is the raw 16-bit advertised receive window. Keeping it in
	// the parsed path lets tunnel collapse prevention distinguish a genuine
	// zero-window close/reopen from a duplicate ACK; the negotiated scale is
	// irrelevant for that change detector.
	TcpWindowSize uint16
	// SYN negotiation metadata is scalar and does not retain option bytes.
	TcpWindowScale        uint8
	TcpWindowScaleEnabled bool
	// TcpPayloadByteCount makes the FIN edge unambiguous: a FIN can legally
	// share a segment with application bytes, and its acknowledged sequence is
	// therefore seq + payload + 1 rather than merely seq + 1.
	TcpPayloadByteCount int
	Syn                 bool
	Fin                 bool
	Rst                 bool
	Ack                 bool
	// Receive-local stream provenance; never serialized or part of a flow key.
	// The parent preserves it in TCP control receipts across ordinary dispatch.
	receiveAheadOfGap bool
	// The path and its addresses are never written again and alias no packet,
	// so a flow's generation holds the path itself, not a copy
	// (newMultiClientChannelUpdate). Set on a packet group's canonical path
	// once the tunnel nat has mapped it (sendPacketGroup).
	immutable bool
	// Private, positive reliable source supplied by the receive worker.
	// NoAck and mixed dispatches have no such sequence receipt.
	receiveReliableToken *byte

	ServerName string
	// Only a TCP constructor's immutable canonical callback path carries this
	// generation. Parsed, partial, and reversed packet identities carry none.
	tcpReturnContext context.Context
	// Borrowed only by this flow's synchronous socket-reader callback.
	// Its queue keeps optional credit through every borrowed batch; the base
	// flow claim remains owned until every callback worker joins.
	tcpReturnBatchWorkspace *tcpReturnBatchWorkspace
	// The egress hook passed or mapped this flow. Only a flow's own path
	// carries it, written before the flow's first reply; a provider's return
	// path reads it to admit a share's replies (C18).
	egressAdmitted bool
}

func ParseIpPath(ipPacket []byte) (*IpPath, error) {
	ipPath, _, err := ParseIpPathWithPayload(ipPacket)
	return ipPath, err
}

func ParseIpPathWithPayload(ipPacket []byte) (*IpPath, []byte, error) {
	var ipPath IpPath
	payload, err := parseIpPathWithPayloadBorrowed(ipPacket, &ipPath)
	if err != nil {
		return nil, nil, err
	}
	// The public result owns its addresses. Keep this copy outside the borrowed
	// parser so escape analysis does not conservatively apply this allocation
	// branch to every synchronous borrowed parse.
	ipBacking := make(net.IP, len(ipPath.SourceIp)+len(ipPath.DestinationIp))
	sourceByteCount := copy(ipBacking, ipPath.SourceIp)
	copy(ipBacking[sourceByteCount:], ipPath.DestinationIp)
	ipPath.SourceIp = ipBacking[:sourceByteCount:sourceByteCount]
	ipPath.DestinationIp = ipBacking[sourceByteCount:]
	return &ipPath, payload, nil
}

// IsTcpAckOnlyPacket identifies a TCP acknowledgement with no sequence-space
// payload or connection-state edge. SACK, ECN, duplicate ACK, and advertised
// window information may still be present. Callers may use the classification
// for bounded admission priority, but must preserve both the exact packet bytes
// and ordinary Transfer recovery. Parsing is synchronous and allocation-free.
func IsTcpAckOnlyPacket(ipPacket []byte) bool {
	var ipPath IpPath
	payload, err := parseIpPathWithPayloadBorrowed(ipPacket, &ipPath)
	return err == nil &&
		ipPath.Protocol == IpProtocolTcp &&
		ipPath.Ack &&
		!ipPath.Syn &&
		!ipPath.Fin &&
		!ipPath.Rst &&
		len(payload) == 0
}

// parseIpPathWithPayloadBorrowed fills ipPath without allocating address
// copies. The address slices alias ipPacket and are valid only while ipPacket
// is valid. It is for synchronous packet-policy hot paths; anything retaining
// an IpPath must use ParseIpPathWithPayload instead.
func parseIpPathWithPayloadBorrowed(ipPacket []byte, ipPath *IpPath) ([]byte, error) {
	if len(ipPacket) == 0 {
		return nil, fmt.Errorf("Empty packet.")
	}
	ipVersion := uint8(ipPacket[0]) >> 4
	var ipProtocol ipProtocolNumber
	var sourceIp net.IP
	var destinationIp net.IP
	var transport []byte
	var ok bool
	switch ipVersion {
	case 4:
		ipProtocol, sourceIp, destinationIp, transport, ok = parseIpv4(ipPacket)
	case 6:
		ipProtocol, sourceIp, destinationIp, transport, ok = parseIpv6(ipPacket)
	default:
		// no support for this version
		return nil, fmt.Errorf("No support for ip version %d", ipVersion)
	}
	if !ok {
		return nil, fmt.Errorf("Malformed ip packet.")
	}

	switch ipProtocol {
	case ipProtocolNumberUdp:
		var udp parsedUdp
		if !parseUdpPacket(sourceIp, destinationIp, transport, &udp) {
			return nil, fmt.Errorf("Malformed udp packet.")
		}

		*ipPath = IpPath{
			Version:         int(ipVersion),
			Protocol:        IpProtocolUdp,
			SourceIp:        sourceIp,
			SourcePort:      int(udp.sourcePort),
			DestinationIp:   destinationIp,
			DestinationPort: int(udp.destinationPort),
		}
		return udp.payload, nil
	case ipProtocolNumberTcp:
		var tcp parsedTcp
		if !parseTcpPacket(sourceIp, destinationIp, transport, &tcp) {
			return nil, fmt.Errorf("Malformed tcp packet.")
		}

		*ipPath = IpPath{
			Version:               int(ipVersion),
			Protocol:              IpProtocolTcp,
			SourceIp:              sourceIp,
			SourcePort:            int(tcp.sourcePort),
			DestinationIp:         destinationIp,
			DestinationPort:       int(tcp.destinationPort),
			SequenceNumber:        tcp.seq,
			AckSequenceNumber:     tcp.ackNumber,
			TcpWindowSize:         tcp.windowSize,
			TcpWindowScale:        uint8(tcp.windowScale),
			TcpWindowScaleEnabled: tcp.enableWindowScale,
			TcpPayloadByteCount:   len(tcp.payload),
			Syn:                   tcp.syn,
			Fin:                   tcp.fin,
			Rst:                   tcp.rst,
			Ack:                   tcp.ack,
		}
		return tcp.payload, nil
	default:
		// icmp and the unsupported protocols are parsed out of line: keeping
		// this switch at its original two hot cases preserves the tcp and udp
		// dispatch (adding cases here measurably slowed the udp parse)
		return parseIcmpIpPathBorrowed(ipVersion, ipProtocol, sourceIp, destinationIp, transport, ipPath)
	}
}

// parseIcmpIpPathBorrowed is the cold tail of parseIpPathWithPayloadBorrowed:
// icmp echo, else the unsupported protocol error. Split out so the hot tcp/udp
// dispatch above is unchanged by icmp support.
//
//go:noinline
func parseIcmpIpPathBorrowed(
	ipVersion uint8,
	ipProtocol ipProtocolNumber,
	sourceIp net.IP,
	destinationIp net.IP,
	transport []byte,
	ipPath *IpPath,
) ([]byte, error) {
	switch ipProtocol {
	case ipProtocolNumberIcmp4, ipProtocolNumberIcmp6:
	default:
		return nil, fmt.Errorf("No support for protocol %d", ipProtocol)
	}
	if (ipProtocol == ipProtocolNumberIcmp4) != (ipVersion == 4) {
		// the icmp variant must match the ip version
		return nil, fmt.Errorf("No support for protocol %d", ipProtocol)
	}
	var icmp parsedIcmp
	if !parseIcmpPacket(int(ipVersion), sourceIp, destinationIp, transport, &icmp) {
		if ipVersion == 6 && 0 < len(transport) && isIcmpv6LinkControlType(transport[0]) {
			// a distinct error so a caller can drop link-local control
			// chatter (neighbor/router discovery, mld) without logging it
			return nil, errIcmpv6LinkControl
		}
		return nil, fmt.Errorf("Unsupported or malformed icmp packet.")
	}

	// the echo identifier stands in for the port on the client side of the
	// flow: the source side of a request, the destination side of a reply,
	// so Reverse aligns the two directions (see ICMP.md)
	*ipPath = IpPath{
		Version:       int(ipVersion),
		Protocol:      IpProtocolIcmp,
		SourceIp:      sourceIp,
		DestinationIp: destinationIp,
	}
	if icmp.echoRequest {
		ipPath.SourcePort = int(icmp.identifier)
	} else {
		ipPath.DestinationPort = int(icmp.identifier)
	}
	return icmp.payload, nil
}

func (self *IpPath) SourceHostPort() string {
	return net.JoinHostPort(
		self.SourceIp.String(),
		strconv.Itoa(self.SourcePort),
	)
}

func (self *IpPath) DestinationHostPort() string {
	return net.JoinHostPort(
		self.DestinationIp.String(),
		strconv.Itoa(self.DestinationPort),
	)
}

func (self *IpPath) ToIp4Path() Ip4Path {
	var sourceIp [4]byte
	if self.SourceIp != nil {
		if sourceIp4 := self.SourceIp.To4(); sourceIp4 != nil {
			sourceIp = [4]byte(sourceIp4)
		}
	}
	var destinationIp [4]byte
	if self.DestinationIp != nil {
		if destinationIp4 := self.DestinationIp.To4(); destinationIp4 != nil {
			destinationIp = [4]byte(destinationIp4)
		}
	}
	return Ip4Path{
		Protocol:        self.Protocol,
		SourceIp:        sourceIp,
		SourcePort:      self.SourcePort,
		DestinationIp:   destinationIp,
		DestinationPort: self.DestinationPort,
		ServerName:      self.ServerName,
	}
}

func (self *IpPath) ToIp6Path() Ip6Path {
	var sourceIp [16]byte
	if self.SourceIp != nil {
		if sourceIp6 := self.SourceIp.To16(); sourceIp6 != nil {
			sourceIp = [16]byte(sourceIp6)
		}
	}
	var destinationIp [16]byte
	if self.DestinationIp != nil {
		if destinationIp6 := self.DestinationIp.To16(); destinationIp6 != nil {
			destinationIp = [16]byte(destinationIp6)
		}
	}
	return Ip6Path{
		Protocol:        self.Protocol,
		SourceIp:        sourceIp,
		SourcePort:      self.SourcePort,
		DestinationIp:   destinationIp,
		DestinationPort: self.DestinationPort,
		ServerName:      self.ServerName,
	}
}

// dialFailureAction classifies a failed upstream DialContext into the signal
// the provider sends back to the source in place of the SynAck. Without a
// signal the source sits in syn-retransmit backoff (3s..63s) and the blackhole
// timeout eventually removes the provider along with its working flows -- the
// bug this replaces for a dial that fails at once. A dial that times out is
// left to the source's own backoff and the client's silence inference (see
// classifyDialFailure).
type dialFailureAction int

const (
	// dialFailureNone: send nothing (a timed-out dial, a nil path, an
	// unsupported protocol or ip version).
	dialFailureNone dialFailureAction = iota
	// dialFailureRst: the destination itself refused the connection. The caller
	// answers with ConnectionState.RstAck() -- honest tcp semantics, forwarded
	// to the app.
	dialFailureRst
	// dialFailureUnreachable: capacity-class failure. The caller delivers the
	// icmp destination-unreachable packet returned alongside this action.
	dialFailureUnreachable
)

// classifyDialFailure maps an upstream DialContext error, and how long the dial
// took to fail, to the signal the provider should return in place of a SynAck.
// It is pure -- no live socket, no ConnectionState, no clock -- so the errno
// logic is unit-testable.
//
// For dialFailureUnreachable the built icmp packet is returned as well (a fresh
// non-pool buffer from ipOosUnreachable; the caller copies it into the pool
// before delivery). For dialFailureRst and dialFailureNone the packet is nil --
// a RST needs the ConnectionState's sequence state, so the caller builds it.
//
// A dial that timed out gets nothing (isDialTimeout), and neither does one
// that failed in any other way only after dialFailureSignalHorizon. A timed
// out dial fails at the dialer's ConnectTimeout, 15s after the SYN; a dial
// through a host-supplied dialer without a deadline can fail as late. By then
// the source has retransmitted at 1s and 3s, the multi client's silence
// inference has re-raced a flow that is still waiting, and an app racing
// address families has connected over the other family 250ms in and
// abandoned this attempt. A signal that late speeds nothing up. It only
// strikes the exit for a flow no one waits on, and three such strikes for a
// blackholed AAAA downgrade a healthy dual-stack exit to v4-only (IPV6.md C7).
//
// Every other failure is immediate and answered. tcp + ECONNREFUSED means the
// destination refused: RST+ACK. Anything else on tcp (no route, unreachable,
// EMFILE/ENFILE, EADDRNOTAVAIL, unrecognized) is capacity-class and gets an
// unreachable; defaulting unrecognized errors to the capacity class is
// deliberate -- new clients intercept the signal and old ones drop it at
// ParseIpPath, so a misclassification is cheap. errors.Is folds the Windows
// WSAECONNREFUSED onto syscall.ECONNREFUSED, but the providers this runs on
// are almost all linux, so linux errno semantics are what matter. udp "dial"
// cannot produce a meaningful ECONNREFUSED at connect time, so udp is always
// capacity-class.
func classifyDialFailure(ipPath *IpPath, err error, dialDuration time.Duration) (dialFailureAction, []byte) {
	if ipPath == nil || isDialTimeout(err) || dialFailureSignalHorizon <= dialDuration {
		return dialFailureNone, nil
	}
	switch ipPath.Protocol {
	case IpProtocolTcp:
		if errors.Is(err, syscall.ECONNREFUSED) {
			return dialFailureRst, nil
		}
		// otherwise fall through to the unreachable build below
	case IpProtocolUdp:
		// always capacity-class; fall through
	default:
		return dialFailureNone, nil
	}
	if packet, ok := ipOosUnreachable(ipPath); ok {
		return dialFailureUnreachable, packet
	}
	return dialFailureNone, nil
}

// dialFailureSignalHorizon is how long a dial may take to fail and still be
// answered with the dial-failure signal: the multi client's silence-inference
// horizon, the retransmit at which it re-races a flow on its own. A later
// failure reaches the source after the inference, or an app's family
// fallback, has acted.
const dialFailureSignalHorizon = inferredDialFailureTimeout

// isDialTimeout reports whether a dial failed by running out of time rather
// than at once. The dialer's own timeout surfaces as context.DeadlineExceeded
// (net's "i/o timeout" matches it), or as os.ErrDeadlineExceeded when the
// socket's write deadline fires before the context's timer; the kernel's own
// connect timeout is ETIMEDOUT.
func isDialTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, syscall.ETIMEDOUT)
}

func (self *IpPath) Source() *IpPath {
	return &IpPath{
		Protocol:   self.Protocol,
		Version:    self.Version,
		SourceIp:   self.SourceIp,
		SourcePort: self.SourcePort,
	}
}

func (self *IpPath) Destination() *IpPath {
	return &IpPath{
		Protocol:        self.Protocol,
		Version:         self.Version,
		DestinationIp:   self.DestinationIp,
		DestinationPort: self.DestinationPort,
	}
}

// ReverseValue returns the flow tuple in the opposite direction without
// allocating. Sequence/flag state is intentionally omitted, matching Reverse:
// synthetic packets built from a reversed path are out of sequence. Callback
// lifetime authority is likewise not inherited by an identity-only reversal.
func (self *IpPath) ReverseValue() IpPath {
	return IpPath{
		Protocol:        self.Protocol,
		Version:         self.Version,
		SourceIp:        self.DestinationIp,
		SourcePort:      self.DestinationPort,
		DestinationIp:   self.SourceIp,
		DestinationPort: self.SourcePort,
	}
}

func (self *IpPath) Reverse() *IpPath {
	reversed := self.ReverseValue()
	return &reversed
}

// comparable. The two addresses are side by side, so the struct has no
// padding: it keys the flow and affinity tables, which hold it several times a
// flow, in tables of eight slots or more.
type Ip4Path struct {
	Protocol        IpProtocol
	SourceIp        [4]byte
	DestinationIp   [4]byte
	SourcePort      int
	DestinationPort int
	ServerName      string
}

func (self *Ip4Path) Source() Ip4Path {
	return Ip4Path{
		Protocol:   self.Protocol,
		SourceIp:   self.SourceIp,
		SourcePort: self.SourcePort,
	}
}

func (self *Ip4Path) Destination() Ip4Path {
	return Ip4Path{
		Protocol:        self.Protocol,
		DestinationIp:   self.DestinationIp,
		DestinationPort: self.DestinationPort,
	}
}

// comparable
type Ip6Path struct {
	Protocol        IpProtocol
	SourceIp        [16]byte
	SourcePort      int
	DestinationIp   [16]byte
	DestinationPort int
	ServerName      string
}

func (self *Ip6Path) Source() Ip6Path {
	return Ip6Path{
		Protocol:   self.Protocol,
		SourceIp:   self.SourceIp,
		SourcePort: self.SourcePort,
	}
}

func (self *Ip6Path) Destination() Ip6Path {
	return Ip6Path{
		Protocol:        self.Protocol,
		DestinationIp:   self.DestinationIp,
		DestinationPort: self.DestinationPort,
	}
}

type UserLimited interface {
	LastActivityTime() time.Time
	Cancel()
}

// A flow's last activity, which the flow tables' LRU eviction and the shared
// UDP idle reap read. Its reader and writer stamp it on every packet, so the
// stamp is one store of monotonic nanoseconds (see monotonicNanos): one clock
// read and no lock per packet, and a wall clock step cannot make a flow look
// idle or fresh. Safe for concurrent use.
type userLimited struct {
	lastActivityNanos atomic.Int64
}

func newUserLimited() *userLimited {
	activity := &userLimited{}
	activity.UpdateLastActivityTime()
	return activity
}

func (self *userLimited) LastActivityTime() time.Time {
	return monotonicEpoch.Add(time.Duration(self.lastActivityNanos.Load()))
}

func (self *userLimited) UpdateLastActivityTime() {
	self.lastActivityNanos.Store(monotonicNanos())
}

// When the quiet began that a read of the upstream waits through: at the
// read's start, or at the flow's last activity since, which can only be bytes
// that the source sent and the socket took.
func (self *userLimited) quietStartTime(readStart time.Time) time.Time {
	if lastActivityTime := self.LastActivityTime(); readStart.Before(lastActivityTime) {
		return lastActivityTime
	}
	return readStart
}

const lruEvictionSampleSize = 32

// applyLruMapLimit bounds eviction work independently of table cardinality.
// Go map iteration starts at a pseudo-random bucket, so choosing the oldest of
// the first fixed-size sample is an approximate LRU without collecting and
// sorting the entire flow table under its dispatch lock. limitCallback must
// remove an accepted resource from resources; it owns any cancellation.
func applyLruMapLimit[K comparable, R UserLimited](
	resources map[K]R,
	limit int,
	limitCallback func(K, R) bool,
) {
	applyLruMapLimitPreferring(resources, limit, nil, limitCallback)
}

// applyLruMapLimit that sheds what `prefer` selects first: the oldest selected
// resource of the same bounded sample goes before any other, and a sample with
// none falls back to its oldest. A nil `prefer` is applyLruMapLimit.
func applyLruMapLimitPreferring[K comparable, R UserLimited](
	resources map[K]R,
	limit int,
	prefer func(R) bool,
	limitCallback func(K, R) bool,
) {
	for limit < len(resources) {
		var oldestKey K
		var oldest R
		var oldestTime time.Time
		found := false
		var preferredKey K
		var preferred R
		var preferredTime time.Time
		preferredFound := false
		sampled := 0
		for key, resource := range resources {
			activityTime := resource.LastActivityTime()
			if !found || activityTime.Before(oldestTime) {
				oldestKey = key
				oldest = resource
				oldestTime = activityTime
				found = true
			}
			if prefer != nil && prefer(resource) && (!preferredFound || activityTime.Before(preferredTime)) {
				preferredKey = key
				preferred = resource
				preferredTime = activityTime
				preferredFound = true
			}
			sampled += 1
			if lruEvictionSampleSize <= sampled {
				break
			}
		}
		if preferredFound {
			oldestKey = preferredKey
			oldest = preferred
		}
		if !found || !limitCallback(oldestKey, oldest) {
			return
		}
	}
}

// What a flow table at its cap sheds first: with a hook that takes
// FriendsAndFamily flows (C18), a foreign flow before a local one (sidecar
// design §17.9); otherwise nothing is preferred. It reads the hook's answer as
// last asked, never the hook itself, since a flow table calls it under its
// mutex. Nil-safe.
func (self *localUserNatEgress) shedFirst() func(protocol.ProvideMode) bool {
	if self == nil || !self.foreignFirst.Load() {
		return nil
	}
	return func(provideMode protocol.ProvideMode) bool {
		return provideMode == protocol.ProvideMode_FriendsAndFamily
	}
}
