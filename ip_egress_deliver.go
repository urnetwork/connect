package connect

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// C5's fourth verdict, Deliver: the amendment the sidecar compute design makes
// to owner decision 22's contract for its listeners (DESIGN-COMPUTE §26.7, its
// Appendix D's C5 row). A provider LocalUserNat whose hook answers Deliver for a
// flow dials nothing and terminates nothing. It writes the flow's packets, as
// they came, into the `EgressDeliverer` the provider installed, the host's own
// tun, and takes the host's replies back through `LocalUserNat.DeliverReply`,
// so the host's service sees the flow's own source and the host's firewall
// filters the flow as it filters that interface. Generic, additive and off by
// default: a NAT with no deliverer, under a hook that never answers Deliver,
// behaves exactly as before.
//
// A delivered flow stays its protocol's sequence, so it keeps its flow table's
// caps, its source's retirement, its idle timeout, the dial fence and
// `CloseFlows` by its tag. What changes is the sequence's loop:
//
//	start    after its decision registers (ip_egress_hook.go), the flow draws a
//	         port when the decision names a `DeliverSource`, enters the reply
//	         index under the tuple the host will answer, and rechecks the
//	         published generation before its first packet reaches the host
//	         (ip_egress_fence.go)
//	forward  each packet the sequence takes in goes to the host as it came, its
//	         source rewritten when the decision named one, checksums updated;
//	         nothing of the TCP buffer runs, so sequence numbers, windows and
//	         options pass as sent, and so do a reset and a new SYN
//	write    one writer goroutine per installed deliverer drains a queue bounded
//	         in packets and in bytes; a packet the queue cannot take drops and
//	         is counted (CODESTYLE's carrier adapter), so a deliverer that blocks
//	         holds no flow and no receive path
//	reply    `DeliverReply` matches a packet the host produced to its flow by the
//	         reversed tuple, restores a rewritten destination and sends it toward
//	         the flow's source as the NAT sends any reply, without waiting; a
//	         packet that matches no flow is not taken, and its caller routes it
//	         as before
//	end      idle, `CloseFlows`, a new hook or deliverer, the source's
//	         retirement, the table's cap, or a TCP reset either way ends the
//	         flow: it leaves the reply index, a TCP connection still open in the
//	         host is reset there, and its port goes back, to be drawn again only
//	         after the rest of its range
//
// Not matched: a fragmented reply, and an ICMP error the host sends about a
// delivered flow, are not taken; an ICMP error the source sends about one is
// not passed to the host.

// Where a provider NAT writes the flows its hook answered Deliver: the host's
// own tun. Each NAT calls it from one writer goroutine, so one NAT's calls never
// overlap; a deliverer installed on several NATs, as overlapping provider
// generations share their host's one tun, is called from each, and must be
// safe for concurrent use. It may block: each NAT's bounded queue absorbs that
// and drops past its bounds. A call that never returns holds its NAT's end, so
// a deliverer returns, with an error, once its device is gone.
//
// Borrows each packet: it is valid for the call only, and the deliverer copies
// what it keeps.
type EgressDeliverer interface {
	// Writes one whole IP packet into the host, as if it arrived on the host's
	// tun. An error drops that packet alone, counted; the flow goes on.
	WritePacket(packet []byte) error
}

// A NAT's settings for the flows it delivers (`EgressVerdictDeliver`).
type EgressDeliverSettings struct {
	// The range, first to last inclusive, from which the NAT draws the source
	// port, or for an ICMP echo the echo identifier, of a delivered flow whose
	// decision names a `DeliverSource`: one per flow, unique per protocol and
	// source address, so two such flows never meet in one tuple in the host.
	// The default is rfc 6335's dynamic range. A last port below the first
	// leaves the range empty, and every flow that needs a port is refused.
	SourcePortFirst uint16
	SourcePortLast  uint16
	// The most packets waiting for the deliverer. Past it a packet drops and is
	// counted. Non-positive keeps no queue: a packet passes only while the
	// writer waits for one.
	WriteQueuePacketCount int
	// The most bytes waiting for the deliverer, a bound apart from the count.
	// Past it a packet drops and is counted. Non-positive bounds only the
	// count.
	WriteQueueByteCount ByteCount
	// How long a delivered TCP flow lives without activity once each side has
	// sent its FIN, in place of its idle timeout when that is longer: enough for
	// the last acknowledgement and a retransmitted FIN to pass, as a connection
	// tracker keeps a closing connection, before its port goes back.
	// Non-positive keeps the flow's idle timeout.
	TcpClosedIdleTimeout time.Duration

	// Tests observe each packet offered to the queue, and whether the queue
	// took it. Nil is a production no-op.
	afterOfferForTest func(accepted bool)
	// Tests observe each delivered flow's end, once its port is back. Nil is a
	// production no-op.
	afterFlowFinishForTest func()
}

func DefaultEgressDeliverSettings() *EgressDeliverSettings {
	return &EgressDeliverSettings{
		SourcePortFirst: 49152,
		SourcePortLast:  65535,
		// a burst of a fast flow's segments, about 1.3 MB at the default mtu
		WriteQueuePacketCount: 1024,
		WriteQueueByteCount:   2 * 1024 * 1024,
		// a connection tracker's last-ack timeout (linux's
		// nf_conntrack_tcp_timeout_last_ack)
		TcpClosedIdleTimeout: 30 * time.Second,
	}
}

// What a NAT's delivered flows have done since it started.
type EgressDeliverStats struct {
	// Flows delivered, and those live now.
	FlowCount       uint64
	ActiveFlowCount int64
	// Flows decided Deliver and refused: no deliverer installed, no port free,
	// or their tuple in the host already another flow's.
	RefusedFlowCount uint64
	// Packets the writer's queue took, and those it dropped: over its bounds,
	// or still queued when their deliverer was replaced.
	QueuedPacketCount  uint64
	DroppedPacketCount uint64
	// Writes the deliverer failed.
	WriteErrorCount uint64
	// Replies taken back onto their flows.
	ReplyCount uint64
}

// The sequence number a TCP side sends next is known once this bit is set
// beside it.
const egressDeliverSequenceKnown = uint64(1) << 32

// A UDP flow's open answers this for a Deliver: no socket opens, and the flow
// runs in the host instead.
var errEgressDeliver = errors.New("egress delivered")

// A delivered flow as a reply from the host names it: the host's end, which is
// the flow's destination, and the peer the host saw, the flow's source or the
// rewritten one. An ICMP echo has no host port, and its peer port is the echo
// identifier.
type egressDeliverKey struct {
	protocol IpProtocol
	hostAddr netip.Addr
	hostPort uint16
	peerAddr netip.Addr
	peerPort uint16
}

// The ports drawn for one protocol and rewritten source address.
type egressDeliverPortScope struct {
	protocol IpProtocol
	source   netip.Addr
}

// A NAT's part in delivered flows, shared by its send shards' flows. The
// installed deliverer is one atomic load. The reply index, the ports and the
// writers' lifecycle sit under `stateLock`, which a reply takes for reading;
// nothing holds it across a call out. Safe for concurrent use.
type localUserNatDeliver struct {
	settings *EgressDeliverSettings
	// the NAT's own budget, which each queued packet is charged to until it is
	// written or dropped; nil charges nothing
	memoryBudget *TransferMemoryBudget
	log          Logger
	box          atomic.Pointer[egressDelivererBox]
	// live delivered flows, so a NAT with none answers a reply with one load
	activeFlowCount atomic.Int64

	stateLock sync.RWMutex
	// the delivered flows, by the tuple a reply from the host carries
	flows map[egressDeliverKey]*egressDeliverFlow
	// the ports drawn, by protocol and rewritten source
	ports map[egressDeliverPortScope]map[uint16]struct{}
	// each protocol's offset into the range where its next draw starts, so a
	// port that goes back is drawn again only after the rest of the range
	portCursors map[IpProtocol]int
	// the NAT has ended, and installs no deliverer again
	closed  bool
	writers sync.WaitGroup

	flowCount          atomic.Uint64
	refusedFlowCount   atomic.Uint64
	queuedPacketCount  atomic.Uint64
	droppedPacketCount atomic.Uint64
	writeErrorCount    atomic.Uint64
	replyCount         atomic.Uint64
}

func newLocalUserNatDeliver(
	settings *EgressDeliverSettings,
	memoryBudget *TransferMemoryBudget,
	log Logger,
) *localUserNatDeliver {
	if settings == nil {
		settings = DefaultEgressDeliverSettings()
	}
	return &localUserNatDeliver{
		settings:     settings,
		memoryBudget: memoryBudget,
		log:          log,
		flows:        map[egressDeliverKey]*egressDeliverFlow{},
		ports:        map[egressDeliverPortScope]map[uint16]struct{}{},
		portCursors:  map[IpProtocol]int{},
	}
}

// The installed deliverer; nil for none.
func (self *localUserNatDeliver) current() *egressDelivererBox {
	return self.box.Load()
}

// Swaps in `deliverer`, nil removing it, and starts its writer. The deliverer
// it replaces stops writing, and what was queued for it drops. False when the
// NAT has ended.
func (self *localUserNatDeliver) install(deliverer EgressDeliverer) bool {
	var box *egressDelivererBox
	var previous *egressDelivererBox
	installed := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return false
		}
		if deliverer != nil {
			box = newEgressDelivererBox(deliverer, self.settings, self.memoryBudget)
			self.writers.Add(1)
		}
		previous = self.box.Swap(box)
		return true
	}()
	if !installed {
		return false
	}
	if previous != nil {
		previous.replace()
	}
	if box != nil {
		go HandleError(func() {
			self.runWriter(box)
		})
	}
	return true
}

// Ends delivery when the NAT ends, after its flows have: the installed
// deliverer's writer writes what their ends queued, then stops, and this waits
// for every writer.
func (self *localUserNatDeliver) close() {
	var box *egressDelivererBox
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.closed = true
		box = self.box.Swap(nil)
	}()
	if box != nil {
		box.end()
	}
	self.writers.Wait()
}

// One deliverer's writer: writes each queued packet, in order, until its
// deliverer is replaced, when what is left drops, or the NAT ends, when what
// is left is written first. Every packet it takes goes back to the pool.
func (self *localUserNatDeliver) runWriter(box *egressDelivererBox) {
	defer self.writers.Done()
	write := func(queued egressDeliverQueued) {
		defer box.release(queued)
		HandleError(func() {
			if err := box.deliverer.WritePacket(queued.packet); err != nil {
				self.writeErrorCount.Add(1)
				if self.log.V(2).Enabled() {
					self.log.Infof("[deliver]write error = %s\n", err)
				}
			}
		}, func() {
			self.writeErrorCount.Add(1)
		})
	}
	stop := func(writeRest bool) {
		// no offer is admitted after this, so the drain below is the last
		box.offers.close()
		<-box.offers.Done()
		for {
			select {
			case queued := <-box.packets:
				if writeRest {
					write(queued)
				} else {
					self.droppedPacketCount.Add(1)
					box.release(queued)
				}
			default:
				return
			}
		}
	}
	for {
		select {
		case <-box.replaced:
			stop(false)
			return
		case <-box.ended:
			stop(true)
			return
		case queued := <-box.packets:
			select {
			case <-box.replaced:
				// replaced while it waited: it drops with what is left
				self.droppedPacketCount.Add(1)
				box.release(queued)
				stop(false)
				return
			default:
			}
			write(queued)
		}
	}
}

// Queues one packet for the box's deliverer without waiting, counting what the
// queue drops.
//
// Takes the packet on success only: a true return transfers ownership, and on
// false the caller still owns it and must return it.
func (self *localUserNatDeliver) offer(box *egressDelivererBox, packet []byte) bool {
	accepted := box.offer(packet)
	if accepted {
		self.queuedPacketCount.Add(1)
	} else {
		self.droppedPacketCount.Add(1)
	}
	if self.settings.afterOfferForTest != nil {
		self.settings.afterOfferForTest(accepted)
	}
	return accepted
}

// Enters a flow into the reply index under the tuple the host will answer,
// drawing its port first when its source is rewritten. False, the flow refused
// and counted, when the NAT has ended, no port is free, or the tuple is
// another flow's.
func (self *localUserNatDeliver) index(flow *egressDeliverFlow) bool {
	indexed := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closed {
			return false
		}
		peer := flow.source
		if flow.deliverSource.IsValid() {
			port, ok := self.drawPortWithLock(flow.portScope())
			if !ok {
				return false
			}
			flow.deliverPort = port
			flow.portDrawn = true
			peer = netip.AddrPortFrom(flow.deliverSource, port)
		}
		flow.key = egressDeliverKey{
			protocol: flow.protocol,
			hostAddr: flow.destination.Addr(),
			hostPort: flow.destination.Port(),
			peerAddr: peer.Addr(),
			peerPort: peer.Port(),
		}
		if _, taken := self.flows[flow.key]; taken {
			self.releasePortWithLock(flow)
			return false
		}
		self.flows[flow.key] = flow
		flow.indexed = true
		self.activeFlowCount.Add(1)
		return true
	}()
	if !indexed {
		self.refusedFlowCount.Add(1)
		return false
	}
	self.flowCount.Add(1)
	return true
}

// Takes a flow out of the reply index, so no reply finds it again.
func (self *localUserNatDeliver) unindex(flow *egressDeliverFlow) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if flow.indexed && self.flows[flow.key] == flow {
		delete(self.flows, flow.key)
		self.activeFlowCount.Add(-1)
	}
	flow.indexed = false
}

// Gives a flow's drawn port back to its range.
func (self *localUserNatDeliver) releasePort(flow *egressDeliverFlow) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.releasePortWithLock(flow)
}

func (self *localUserNatDeliver) releasePortWithLock(flow *egressDeliverFlow) {
	if !flow.portDrawn {
		return
	}
	scope := flow.portScope()
	if ports := self.ports[scope]; ports != nil {
		delete(ports, flow.deliverPort)
		if len(ports) == 0 {
			delete(self.ports, scope)
		}
	}
	flow.portDrawn = false
}

// Draws the next free port of the range in `scope`, starting where its
// protocol's last draw left off. False when the range is empty or every port
// in it is drawn.
func (self *localUserNatDeliver) drawPortWithLock(scope egressDeliverPortScope) (uint16, bool) {
	first := int(self.settings.SourcePortFirst)
	last := int(self.settings.SourcePortLast)
	if last < first {
		return 0, false
	}
	size := last - first + 1
	ports := self.ports[scope]
	if size <= len(ports) {
		return 0, false
	}
	if ports == nil {
		ports = map[uint16]struct{}{}
		self.ports[scope] = ports
	}
	offset := self.portCursors[scope.protocol] % size
	for i := 0; i < size; i += 1 {
		port := uint16(first + (offset+i)%size)
		if _, drawn := ports[port]; !drawn {
			ports[port] = struct{}{}
			self.portCursors[scope.protocol] = (offset + i + 1) % size
			return port, true
		}
	}
	return 0, false
}

// Whether `port` of `scope` is drawn now. For tests.
func (self *localUserNatDeliver) portDrawn(scope egressDeliverPortScope, port uint16) bool {
	self.stateLock.RLock()
	defer self.stateLock.RUnlock()
	_, drawn := self.ports[scope][port]
	return drawn
}

// Takes one packet the host produced back onto its delivered flow. See
// `LocalUserNat.DeliverReply`.
//
// Borrows the packet: the flow sends a copy.
func (self *localUserNatDeliver) reply(packet []byte) bool {
	if self.activeFlowCount.Load() == 0 {
		return false
	}
	key, ok := egressDeliverReplyKey(packet)
	if !ok {
		return false
	}
	var flow *egressDeliverFlow
	func() {
		self.stateLock.RLock()
		defer self.stateLock.RUnlock()
		flow = self.flows[key]
	}()
	if flow == nil || !flow.replies.start() {
		return false
	}
	defer flow.replies.finish()
	owned := MessagePoolCopy(packet)
	if flow.deliverSource.IsValid() && !egressDeliverRewrite(owned, false, flow.source) {
		// it parsed for its key, so this cannot fail; nothing goes on if it does
		MessagePoolReturn(owned)
		return true
	}
	keep := true
	if flow.protocol == IpProtocolTcp {
		keep = flow.observeTcp(owned, false)
	}
	flow.activity.UpdateLastActivityTime()
	self.replyCount.Add(1)
	flow.receive(owned, receiveRecoveryModeNonblocking)
	MessagePoolReturn(owned)
	if !keep {
		// the host reset the connection: the flow ends once the reset has passed
		flow.end()
	}
	return true
}

func (self *localUserNatDeliver) stats() EgressDeliverStats {
	return EgressDeliverStats{
		FlowCount:          self.flowCount.Load(),
		ActiveFlowCount:    self.activeFlowCount.Load(),
		RefusedFlowCount:   self.refusedFlowCount.Load(),
		QueuedPacketCount:  self.queuedPacketCount.Load(),
		DroppedPacketCount: self.droppedPacketCount.Load(),
		WriteErrorCount:    self.writeErrorCount.Load(),
		ReplyCount:         self.replyCount.Load(),
	}
}

// One packet waiting for the writer, with what it is charged to the NAT's
// budget.
type egressDeliverQueued struct {
	packet []byte
	memory natMemoryReservation
}

// One installed deliverer and its writer's queue: bounded in packets and in
// bytes, each packet charged to the NAT's budget while it waits, offered to
// without waiting, and drained by one goroutine, which a replacement or the
// NAT's end stops (CODESTYLE's carrier adapter).
type egressDelivererBox struct {
	deliverer EgressDeliverer
	packets   chan egressDeliverQueued
	// bytes queued now, against `byteLimit`; non-positive is no byte bound
	queuedByteCount atomic.Int64
	byteLimit       int64
	// nil charges nothing
	memoryBudget *TransferMemoryBudget
	// admits offers until the writer stops, so its last drain sees every
	// packet an offer queued
	offers *lifecycleAdmission
	// closed when the deliverer is replaced or removed: the writer stops and
	// what is queued drops
	replaced    chan struct{}
	replaceOnce sync.Once
	// closed when the NAT ends: the writer writes what is queued, then stops
	ended   chan struct{}
	endOnce sync.Once
}

func newEgressDelivererBox(
	deliverer EgressDeliverer,
	settings *EgressDeliverSettings,
	memoryBudget *TransferMemoryBudget,
) *egressDelivererBox {
	return &egressDelivererBox{
		deliverer:    deliverer,
		packets:      make(chan egressDeliverQueued, max(0, settings.WriteQueuePacketCount)),
		byteLimit:    int64(settings.WriteQueueByteCount),
		memoryBudget: memoryBudget,
		offers:       newLifecycleAdmission(),
		replaced:     make(chan struct{}),
		ended:        make(chan struct{}),
	}
}

// Gives back what a dequeued packet held: its bytes in the queue, its charge
// to the budget, and its buffer.
func (self *egressDelivererBox) release(queued egressDeliverQueued) {
	self.queuedByteCount.Add(-int64(len(queued.packet)))
	queued.memory.release()
	MessagePoolReturn(queued.packet)
}

func (self *egressDelivererBox) replace() {
	self.replaceOnce.Do(func() {
		close(self.replaced)
	})
}

func (self *egressDelivererBox) end() {
	self.endOnce.Do(func() {
		close(self.ended)
	})
}

// Queues one packet without waiting: false when the deliverer has been
// replaced or removed, the writer has stopped, the queue is at either bound, or
// the NAT's budget cannot take it. Nothing offered after a replacement reaches
// the replaced deliverer.
//
// Takes the packet on success only: a true return transfers ownership, and on
// false the caller still owns it and must return it.
func (self *egressDelivererBox) offer(packet []byte) bool {
	if !self.offers.start() {
		return false
	}
	defer self.offers.finish()
	select {
	case <-self.replaced:
		return false
	default:
	}
	byteCount := int64(len(packet))
	if 0 < self.byteLimit && self.byteLimit < self.queuedByteCount.Add(byteCount) {
		self.queuedByteCount.Add(-byteCount)
		return false
	}
	memory, admitted := reserveNatMemory(self.memoryBudget, natPacketMemoryByteCount(packet))
	if !admitted {
		self.queuedByteCount.Add(-byteCount)
		return false
	}
	select {
	case self.packets <- egressDeliverQueued{packet: packet, memory: memory}:
		return true
	default:
		memory.release()
		self.queuedByteCount.Add(-byteCount)
		return false
	}
}

// One delivered flow. Its sequence's goroutine forwards and ends it; replies
// arrive on whatever goroutine calls `DeliverReply`. The fields above the
// atomics are written before the flow enters the reply index and only read
// after, but for `deliverPort`, `portDrawn`, `key` and `indexed`, which the
// NAT's `stateLock` guards.
type egressDeliverFlow struct {
	nat       *localUserNatDeliver
	box       *egressDelivererBox
	ipVersion int
	protocol  IpProtocol
	// the flow's own ends, as its packets carry them; a rewritten reply's
	// destination takes the source back
	source      netip.AddrPort
	destination netip.AddrPort
	// the source the host sees in place of the flow's own; invalid when the
	// flow's source is its own
	deliverSource netip.Addr
	deliverPort   uint16
	portDrawn     bool
	key           egressDeliverKey
	indexed       bool
	// the sequence's activity, for its idle timeout and its table's cap, which
	// forwards and replies both move
	activity *userLimited
	// sends one packet toward the flow's source as the flow's sequence sends a
	// reply; borrows the packet
	receive func(packet []byte, recoveryMode receiveRecoveryMode)
	// ends the flow from outside its loop, with no answer to its source
	end func()
	// admits replies until the flow leaves the reply index; the flow's end
	// waits for the replies it admitted
	replies    *lifecycleAdmission
	finishOnce sync.Once
	// signaled once each side of a TCP flow has sent its FIN, so the flow's
	// loop takes the shorter idle at once
	closing chan struct{}

	// a packet of the flow reached the writer's queue
	forwarded atomic.Bool
	// tcp: the sequence number each side sends next, marked known once that
	// side has sent (egressDeliverSequenceKnown), and each side's FIN
	sourceNext atomic.Uint64
	hostNext   atomic.Uint64
	sourceFin  atomic.Bool
	hostFin    atomic.Bool
	// a reset passed either way: the connection is gone at both ends
	reset atomic.Bool
}

func newEgressDeliverFlow(
	nat *localUserNatDeliver,
	registration *egressRegistration,
	ipPath *IpPath,
	activity *userLimited,
	receive func(packet []byte, recoveryMode receiveRecoveryMode),
	end func(),
) *egressDeliverFlow {
	deliverSource := registration.decision.DeliverSource
	if deliverSource.IsValid() && ipPath.Version == 4 {
		deliverSource = deliverSource.Unmap()
	}
	return &egressDeliverFlow{
		nat:       nat,
		box:       registration.deliverer,
		ipVersion: ipPath.Version,
		protocol:  ipPath.Protocol,
		source: netip.AddrPortFrom(
			egressDeliverAddr(ipPath.SourceIp, ipPath.Version),
			uint16(ipPath.SourcePort),
		),
		destination: netip.AddrPortFrom(
			egressDeliverAddr(ipPath.DestinationIp, ipPath.Version),
			uint16(ipPath.DestinationPort),
		),
		deliverSource: deliverSource,
		activity:      activity,
		receive:       receive,
		end:           end,
		replies:       newLifecycleAdmission(),
		closing:       make(chan struct{}, 1),
	}
}

func (self *egressDeliverFlow) portScope() egressDeliverPortScope {
	return egressDeliverPortScope{protocol: self.protocol, source: self.deliverSource}
}

// The source the host sees: the rewritten one with its drawn port, else the
// flow's own.
func (self *egressDeliverFlow) peer() netip.AddrPort {
	if self.deliverSource.IsValid() {
		return netip.AddrPortFrom(self.deliverSource, self.deliverPort)
	}
	return self.source
}

// Writes one packet of the flow into the host: its source rewritten when the
// flow's is, then offered to the writer's queue, which drops and counts it
// when full. False when the flow ends with this packet, a TCP reset, which
// still passes first.
//
// Takes the packet: it is queued or returned here.
func (self *egressDeliverFlow) forward(packet []byte) bool {
	self.activity.UpdateLastActivityTime()
	keep := true
	if self.protocol == IpProtocolTcp {
		keep = self.observeTcp(packet, true)
	}
	if self.deliverSource.IsValid() && !egressDeliverRewrite(packet, true, self.peer()) {
		// the sequence took it in parsed, so this cannot fail; nothing is
		// written if it does
		MessagePoolReturn(packet)
		return keep
	}
	if self.nat.offer(self.box, packet) {
		self.forwarded.Store(true)
	} else {
		MessagePoolReturn(packet)
	}
	return keep
}

// Follows one TCP segment of the flow, from its source or from the host: the
// sequence number that side sends next, its FIN, and a reset. False for a
// reset, after which the flow ends.
func (self *egressDeliverFlow) observeTcp(packet []byte, fromSource bool) bool {
	transport, ok := egressDeliverTransport(packet)
	if !ok || len(transport) < TcpHeaderSizeWithoutExtensions {
		return true
	}
	flags := transport[13]
	if flags&tcpFlagRst != 0 {
		self.reset.Store(true)
		return false
	}
	dataOffset := int(transport[12]>>4) * 4
	if dataOffset < TcpHeaderSizeWithoutExtensions || len(transport) < dataOffset {
		return true
	}
	next := binary.BigEndian.Uint32(transport[4:8]) + uint32(len(transport)-dataOffset)
	if flags&tcpFlagSyn != 0 {
		next += 1
	}
	if flags&tcpFlagFin != 0 {
		next += 1
	}
	sideNext, sideFin := &self.hostNext, &self.hostFin
	if fromSource {
		sideNext, sideFin = &self.sourceNext, &self.sourceFin
	}
	egressDeliverAdvance(sideNext, next)
	if flags&tcpFlagFin != 0 && !sideFin.Swap(true) && self.sourceFin.Load() && self.hostFin.Load() {
		select {
		case self.closing <- struct{}{}:
		default:
		}
	}
	return true
}

// The flow's idle timeout, from its decision's or its NAT's: the shorter
// closed timeout once each side of a TCP flow has sent its FIN.
func (self *egressDeliverFlow) idleTimeout(flowIdleTimeout time.Duration) time.Duration {
	closedIdleTimeout := self.nat.settings.TcpClosedIdleTimeout
	if 0 < closedIdleTimeout && closedIdleTimeout < flowIdleTimeout && self.sourceFin.Load() && self.hostFin.Load() {
		return closedIdleTimeout
	}
	return flowIdleTimeout
}

// How long until the flow has been idle for its idle timeout; non-positive
// once it has.
func (self *egressDeliverFlow) idleRemaining(flowIdleTimeout time.Duration) time.Duration {
	return time.Duration(
		self.activity.lastActivityNanos.Load() + int64(self.idleTimeout(flowIdleTimeout)) - monotonicNanos(),
	)
}

// Resets the flow's source, as a close answers a TCP flow: from the flow's
// destination, at the sequence number the source expects next from the host,
// acknowledging what the source sent, or, before the host has answered, as a
// refusal of the source's SYN. Rfc 5961 has a stack take a reset only at
// exactly that sequence number.
func (self *egressDeliverFlow) resetSource() {
	sourceNext := self.sourceNext.Load()
	if sourceNext&egressDeliverSequenceKnown == 0 {
		return
	}
	var sequenceNumber uint32
	if hostNext := self.hostNext.Load(); hostNext&egressDeliverSequenceKnown != 0 {
		sequenceNumber = uint32(hostNext)
	}
	path := &IpPath{
		Version:         self.ipVersion,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.IP(self.destination.Addr().AsSlice()),
		SourcePort:      int(self.destination.Port()),
		DestinationIp:   net.IP(self.source.Addr().AsSlice()),
		DestinationPort: int(self.source.Port()),
	}
	reset := MessagePoolCopy(egressDeliverTcpReset(path, tcpFlagRst|tcpFlagAck, sequenceNumber, uint32(sourceNext)))
	self.receive(reset, receiveRecoveryModeRegenerableControl)
	MessagePoolReturn(reset)
}

// Resets the connection in the host, as a terminated flow's end closes its
// socket: from the source the host saw, at the sequence number the host
// expects next.
func (self *egressDeliverFlow) resetHost() {
	sourceNext := self.sourceNext.Load()
	if sourceNext&egressDeliverSequenceKnown == 0 {
		return
	}
	peer := self.peer()
	path := &IpPath{
		Version:         self.ipVersion,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.IP(peer.Addr().AsSlice()),
		SourcePort:      int(peer.Port()),
		DestinationIp:   net.IP(self.destination.Addr().AsSlice()),
		DestinationPort: int(self.destination.Port()),
	}
	reset := MessagePoolCopy(egressDeliverTcpReset(path, tcpFlagRst, uint32(sourceNext), 0))
	if !self.nat.offer(self.box, reset) {
		MessagePoolReturn(reset)
	}
}

// Ends the flow's part in its NAT, on its sequence's goroutine: it leaves the
// reply index, the replies it admitted finish, a TCP connection still open in
// the host is reset there, and its port goes back. Idempotent.
func (self *egressDeliverFlow) finish() {
	self.finishOnce.Do(func() {
		self.nat.unindex(self)
		self.replies.close()
		<-self.replies.Done()
		if self.protocol == IpProtocolTcp && self.forwarded.Load() && !self.reset.Load() &&
			!(self.sourceFin.Load() && self.hostFin.Load()) {
			// queued before the port goes back, so a later flow's first packet
			// on it reaches the host after this
			self.resetHost()
		}
		self.nat.releasePort(self)
		if self.nat.settings.afterFlowFinishForTest != nil {
			self.nat.settings.afterFlowFinishForTest()
		}
	})
}

// Starts the flow its hook answered Deliver, on the flow's goroutine, before
// its first packet reaches the host: the flow enters the reply index, its port
// drawn when its decision names a `DeliverSource`, and its decision is checked
// once more against the published generation (the fence's recheck). Nil when
// the flow is refused: its deliverer is gone, no port is free, its tuple in the
// host is another flow's, or the recheck ended it. The caller then answers its
// source as a deny and ends it.
func (self *egressFlowState) startDeliver(
	ctx context.Context,
	source TransferPath,
	transferKey TransferKey,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	activity *userLimited,
	receive func(packet []byte, recoveryMode receiveRecoveryMode),
	end func(),
) *egressDeliverFlow {
	registration := self.registration.Load()
	if registration == nil || registration.deliverer == nil ||
		self.nat.deliver.current() != registration.deliverer {
		return nil
	}
	flow := newEgressDeliverFlow(self.nat.deliver, registration, ipPath, activity, receive, end)
	if !self.nat.deliver.index(flow) {
		return nil
	}
	self.deliverFlow.Store(flow)
	if !self.recheck(ctx, source, transferKey, provideMode, ipPath) {
		flow.finish()
		return nil
	}
	return flow
}

// Answers a delivered TCP flow's source with a reset through the flow, once the
// flow has written to the host and so carries the host's sequence numbers.
// False leaves the answer to the sequence's own reset, which answers the
// source's SYN.
func (self *egressFlowState) resetDeliveredSource() bool {
	flow := self.deliverFlow.Load()
	if flow == nil || !flow.forwarded.Load() {
		return false
	}
	flow.resetSource()
	return true
}

// A delivered flow's loop, on its sequence's goroutine in place of the
// sequence's own: the sequence's queue in, the writer's queue out, until the
// flow's context ends, its queue closes, it idles out or a reset passes. The
// idle close takes the sequence's send mutex and idle condition, as the
// sequence's own loop does, so a packet racing it stays with the flow.
type egressDeliverLoop[Item any] struct {
	ctx           context.Context
	flow          *egressDeliverFlow
	sendItems     chan Item
	sendMutex     *sync.Mutex
	idleCondition *IdleCondition
	// the flow's idle timeout: its decision's, else its NAT's
	idleTimeout time.Duration
	// the item's packet, the rest of the item released
	take func(Item) []byte
}

// Runs the loop, writing `first` before anything queued; nil for none. Takes
// `first`.
func (self *egressDeliverLoop[Item]) run(first []byte) {
	defer self.flow.finish()
	if first != nil && !self.flow.forward(first) {
		self.flow.end()
		return
	}
	idleTimer := time.NewTimer(self.flow.idleTimeout(self.idleTimeout))
	defer idleTimer.Stop()
	checkpointId := self.idleCondition.Checkpoint()
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-self.flow.closing:
			idleTimer.Reset(max(0, self.flow.idleRemaining(self.idleTimeout)))
		case item, ok := <-self.sendItems:
			if !ok {
				return
			}
			packet := self.take(item)
			checkpointId = self.idleCondition.Checkpoint()
			if !self.flow.forward(packet) {
				self.flow.end()
				return
			}
		case <-idleTimer.C:
			if remaining := self.flow.idleRemaining(self.idleTimeout); 0 < remaining {
				idleTimer.Reset(remaining)
				continue
			}
			done := false
			func() {
				self.sendMutex.Lock()
				defer self.sendMutex.Unlock()
				done = self.idleCondition.Close(checkpointId)
			}()
			if done {
				return
			}
			// a packet is on its way in: a full window from now
			checkpointId = self.idleCondition.Checkpoint()
			idleTimer.Reset(self.flow.idleTimeout(self.idleTimeout))
		}
	}
}

// What a delivered flow's sequence sends a reply with: its receive callback,
// on its current reply lane, along its own path.
func egressDeliverReceive(
	receiveCallback receiveTransferPacketFunction,
	transferState *transferState,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
) func(packet []byte, recoveryMode receiveRecoveryMode) {
	return func(packet []byte, recoveryMode receiveRecoveryMode) {
		source, transferKey := transferState.get()
		receiveCallback(source, transferKey, provideMode, recoveryMode, ipPath, packet)
	}
}

// Runs this flow as its hook's Deliver, on its goroutine, in place of its dial
// and all of the TCP machinery: the SYN and every later segment go to the host
// as they came. Takes `synItem`.
func (self *TcpSequence) runEgressDeliver(synItem *TcpSendItem) {
	_, transferKey := self.transferState.get()
	flow := self.egressFlow.startDeliver(
		self.ctx,
		self.source,
		transferKey,
		self.provideMode,
		self.IpPath(),
		&self.userLimited,
		egressDeliverReceive(self.receiveCallback, &self.transferState, self.provideMode, self.IpPath()),
		func() {
			self.egressFlow.closed.Store(true)
			self.Cancel()
		},
	)
	if flow == nil {
		synItem.release()
		// no SYN-ACK has gone out, so this answers the SYN
		self.denyEgress()
		return
	}
	loop := &egressDeliverLoop[*TcpSendItem]{
		ctx:           self.ctx,
		flow:          flow,
		sendItems:     self.sendItems,
		sendMutex:     &self.sendMutex,
		idleCondition: self.idleCondition,
		idleTimeout:   self.egressFlow.idleTimeout(self.tcpBufferSettings.IdleTimeout),
		take:          takeTcpSendItemPacket,
	}
	loop.run(takeTcpSendItemPacket(synItem))
}

func takeTcpSendItemPacket(item *TcpSendItem) []byte {
	packet := item.ipPacket
	item.ipPacket = nil
	item.release()
	return packet
}

// Runs this flow as its hook's Deliver, on its goroutine, in place of its
// socket: every datagram goes to the host as it came.
func (self *UdpSequence) runEgressDeliver() {
	_, transferKey := self.transferState.get()
	flow := self.egressFlow.startDeliver(
		self.ctx,
		self.source,
		transferKey,
		self.provideMode,
		self.IpPath(),
		&self.userLimited,
		egressDeliverReceive(self.receiveCallback, &self.transferState, self.provideMode, self.IpPath()),
		func() {
			self.egressFlow.closed.Store(true)
			self.Close()
		},
	)
	if flow == nil {
		self.denyEgress()
		return
	}
	loop := &egressDeliverLoop[*UdpSendItem]{
		ctx:           self.ctx,
		flow:          flow,
		sendItems:     self.sendItems,
		sendMutex:     &self.sendMutex,
		idleCondition: self.idleCondition,
		idleTimeout:   self.egressFlow.idleTimeout(self.udpBufferSettings.IdleTimeout),
		take:          takeUdpSendItemPacket,
	}
	loop.run(nil)
}

func takeUdpSendItemPacket(item *UdpSendItem) []byte {
	packet := item.ipPacket
	item.ipPacket = nil
	item.release()
	return packet
}

// Runs this flow as its hook's Deliver, on its goroutine, in place of its echo
// backend: every echo goes to the host as it came.
func (self *IcmpSequence) runEgressDeliver() {
	_, transferKey := self.transferState.get()
	flow := self.egressFlow.startDeliver(
		self.ctx,
		self.source,
		transferKey,
		self.provideMode,
		self.IpPath(),
		&self.userLimited,
		egressDeliverReceive(self.receiveCallback, &self.transferState, self.provideMode, self.IpPath()),
		func() {
			self.egressFlow.closed.Store(true)
			self.Cancel()
		},
	)
	if flow == nil {
		// a refused echo gets no answer
		self.egressFlow.closed.Store(true)
		return
	}
	loop := &egressDeliverLoop[*IcmpSendItem]{
		ctx:           self.ctx,
		flow:          flow,
		sendItems:     self.sendItems,
		sendMutex:     &self.sendMutex,
		idleCondition: self.idleCondition,
		idleTimeout:   self.egressFlow.idleTimeout(self.icmpBufferSettings.IdleTimeout),
		take:          takeIcmpSendItemPacket,
	}
	loop.run(nil)
}

func takeIcmpSendItemPacket(item *IcmpSendItem) []byte {
	packet := item.ipPacket
	item.ipPacket = nil
	item.release()
	return packet
}

// Installs, replaces or removes (nil) the deliverer this NAT writes the flows
// its hook answers Deliver to (ip_egress_deliver.go). Each install starts one
// writer goroutine with its own bounded queue; a replaced deliverer's writer
// stops, and what was queued for it drops, counted. Every live flow delivered
// to an earlier deliverer is closed, its source answered with a reset for TCP,
// an unreachable for UDP and nothing for an ICMP echo, so no delivered flow
// outlives the path its packets and replies take. A NAT that has ended
// installs nothing.
//
// Safe for concurrent use, but not from a packet path: it scans every flow.
func (self *LocalUserNat) SetEgressDeliverer(deliverer EgressDeliverer) {
	if !self.egress.deliver.install(deliverer) {
		return
	}
	// judged against the deliverer installed when each flow is scanned, so a
	// later install's flows are never closed by an earlier one's sweep
	stale := self.egress.flows(func(state *egressFlowState) bool {
		registration := state.registration.Load()
		return registration != nil && registration.deliverer != nil &&
			registration.deliverer != self.egress.deliver.current()
	})
	for _, handle := range stale {
		handle.closeEgress(true)
	}
}

// Takes one packet the host produced, the host's tun read it, back onto the
// delivered flow it answers: matched by its reversed tuple, its destination
// restored when the flow's source was rewritten, and sent toward the flow's
// source as the NAT sends any reply, without waiting, so a full return path
// drops it as it would any datagram and TCP's own retransmission recovers it.
// False when it answers no live delivered flow, a fragment or an ICMP error
// included, and the caller routes it as it would have before. A reset from the
// host ends its flow once the reset has passed.
//
// Borrows the packet: it is valid for the call only, and the caller still owns
// it after the call, taken or not.
//
// Safe for concurrent use, from any goroutine but a hook's.
func (self *LocalUserNat) DeliverReply(packet []byte) bool {
	return self.egress.deliver.reply(packet)
}

// What this NAT's delivered flows have done since it started.
func (self *LocalUserNat) EgressDeliverStats() EgressDeliverStats {
	return self.egress.deliver.stats()
}

// The key a packet from the host names, read as a reply: its source the host's
// end, its destination the peer. False for anything a delivered flow is not
// answered with: a protocol but TCP, UDP or an ICMP echo reply, a fragment, or
// a malformed packet.
func egressDeliverReplyKey(packet []byte) (egressDeliverKey, bool) {
	if len(packet) == 0 {
		return egressDeliverKey{}, false
	}
	var ipVersion int
	var ipProtocol ipProtocolNumber
	var sourceIp, destinationIp net.IP
	var transport []byte
	var ok bool
	switch packet[0] >> 4 {
	case 4:
		ipVersion = 4
		ipProtocol, sourceIp, destinationIp, transport, ok = parseIpv4(packet)
	case 6:
		ipVersion = 6
		ipProtocol, sourceIp, destinationIp, transport, ok = parseIpv6(packet)
	}
	if !ok {
		return egressDeliverKey{}, false
	}
	key := egressDeliverKey{
		hostAddr: egressDeliverAddr(sourceIp, ipVersion),
		peerAddr: egressDeliverAddr(destinationIp, ipVersion),
	}
	switch {
	case ipProtocol == ipProtocolNumberTcp && TcpHeaderSizeWithoutExtensions <= len(transport):
		key.protocol = IpProtocolTcp
		key.hostPort = binary.BigEndian.Uint16(transport[0:2])
		key.peerPort = binary.BigEndian.Uint16(transport[2:4])
	case ipProtocol == ipProtocolNumberUdp && UdpHeaderSize <= len(transport):
		key.protocol = IpProtocolUdp
		key.hostPort = binary.BigEndian.Uint16(transport[0:2])
		key.peerPort = binary.BigEndian.Uint16(transport[2:4])
	case ipVersion == 4 && ipProtocol == ipProtocolNumberIcmp4 && IcmpHeaderSize <= len(transport) &&
		transport[0] == icmp4TypeEchoReply && transport[1] == 0,
		ipVersion == 6 && ipProtocol == ipProtocolNumberIcmp6 && IcmpHeaderSize <= len(transport) &&
			transport[0] == icmp6TypeEchoReply && transport[1] == 0:
		key.protocol = IpProtocolIcmp
		key.peerPort = binary.BigEndian.Uint16(transport[4:6])
	default:
		return egressDeliverKey{}, false
	}
	if !key.hostAddr.IsValid() || !key.peerAddr.IsValid() {
		return egressDeliverKey{}, false
	}
	return key, true
}

// An address as a packet of `ipVersion` carries it: four bytes for IPv4,
// sixteen for IPv6, a v4-mapped one included, so a key never mixes the two.
func egressDeliverAddr(ip net.IP, ipVersion int) netip.Addr {
	if ipVersion == 4 {
		if ip4 := ip.To4(); ip4 != nil {
			return netip.AddrFrom4([4]byte(ip4))
		}
		return netip.Addr{}
	}
	if ip16 := ip.To16(); ip16 != nil {
		return netip.AddrFrom16([16]byte(ip16))
	}
	return netip.Addr{}
}

// The transport of a whole packet; false for a fragment or a malformed packet.
func egressDeliverTransport(packet []byte) ([]byte, bool) {
	if len(packet) == 0 {
		return nil, false
	}
	switch packet[0] >> 4 {
	case 4:
		_, _, _, transport, ok := parseIpv4(packet)
		return transport, ok
	case 6:
		_, _, _, transport, ok := parseIpv6(packet)
		return transport, ok
	default:
		return nil, false
	}
}

// Moves a TCP side's next sequence number forward to `next`, never back, in
// sequence space.
func egressDeliverAdvance(value *atomic.Uint64, next uint32) {
	for {
		previous := value.Load()
		if previous&egressDeliverSequenceKnown != 0 && int32(next-uint32(previous)) <= 0 {
			return
		}
		if value.CompareAndSwap(previous, egressDeliverSequenceKnown|uint64(next)) {
			return
		}
	}
}

// Rewrites one end of a packet in place, its source when `source` is set, else
// its destination, to `end`: the address, and the port, or for an ICMP echo
// the identifier. The IPv4 header checksum and the transport checksum are
// updated incrementally (rfc 1624), so a packet that came with a bad checksum
// keeps it, and an IPv4 UDP datagram sent with no checksum keeps none. False,
// the packet unchanged, for a packet that does not parse as TCP, UDP or an
// ICMP echo of `end`'s family.
func egressDeliverRewrite(packet []byte, source bool, end netip.AddrPort) bool {
	if len(packet) == 0 {
		return false
	}
	var ipVersion int
	var ipProtocol ipProtocolNumber
	var sourceIp, destinationIp net.IP
	var transport []byte
	var ok bool
	switch packet[0] >> 4 {
	case 4:
		ipVersion = 4
		ipProtocol, sourceIp, destinationIp, transport, ok = parseIpv4(packet)
	case 6:
		ipVersion = 6
		ipProtocol, sourceIp, destinationIp, transport, ok = parseIpv6(packet)
	}
	if !ok {
		return false
	}
	var addr []byte
	if ipVersion == 4 {
		addr4 := end.Addr().Unmap()
		if !addr4.Is4() {
			return false
		}
		bytes := addr4.As4()
		addr = bytes[:]
	} else {
		if !end.Addr().Is6() {
			return false
		}
		bytes := end.Addr().As16()
		addr = bytes[:]
	}
	var port [2]byte
	binary.BigEndian.PutUint16(port[:], end.Port())

	ipField := destinationIp
	portOffset := 2
	if source {
		ipField = sourceIp
		portOffset = 0
	}
	var checksumOffset int
	// whether the transport checksum covers the addresses (a pseudo header)
	pseudo := true
	switch {
	case ipProtocol == ipProtocolNumberTcp && TcpHeaderSizeWithoutExtensions <= len(transport):
		checksumOffset = 16
	case ipProtocol == ipProtocolNumberUdp && UdpHeaderSize <= len(transport):
		checksumOffset = 6
	case ipVersion == 4 && ipProtocol == ipProtocolNumberIcmp4 && IcmpHeaderSize <= len(transport) &&
		(transport[0] == icmp4TypeEchoRequest || transport[0] == icmp4TypeEchoReply):
		// icmpv4 checksums the message alone
		checksumOffset = 2
		portOffset = 4
		pseudo = false
	case ipVersion == 6 && ipProtocol == ipProtocolNumberIcmp6 && IcmpHeaderSize <= len(transport) &&
		(transport[0] == icmp6TypeEchoRequest || transport[0] == icmp6TypeEchoReply):
		checksumOffset = 2
		portOffset = 4
	default:
		return false
	}
	checksum := binary.BigEndian.Uint16(transport[checksumOffset : checksumOffset+2])
	if !(ipProtocol == ipProtocolNumberUdp && ipVersion == 4 && checksum == 0) {
		if pseudo {
			checksum = checksumReplace(checksum, ipField, addr)
		}
		checksum = checksumReplace(checksum, transport[portOffset:portOffset+2], port[:])
		if ipProtocol == ipProtocolNumberUdp && checksum == 0 {
			// zero means no checksum
			checksum = 0xffff
		}
		binary.BigEndian.PutUint16(transport[checksumOffset:checksumOffset+2], checksum)
	}
	if ipVersion == 4 {
		headerChecksum := checksumReplace(binary.BigEndian.Uint16(packet[10:12]), ipField, addr)
		binary.BigEndian.PutUint16(packet[10:12], headerChecksum)
	}
	copy(ipField, addr)
	copy(transport[portOffset:portOffset+2], port[:])
	return true
}

// A ones' complement checksum updated for the 16-bit words `old` replaced by
// `new`, of equal and even length: rfc 1624's HC' = ~(~HC + ~m + m').
func checksumReplace(checksum uint16, old []byte, new []byte) uint16 {
	sum := uint32(^checksum)
	for i := 0; i+1 < len(old) && i+1 < len(new); i += 2 {
		sum += uint32(^binary.BigEndian.Uint16(old[i : i+2]))
		sum += uint32(binary.BigEndian.Uint16(new[i : i+2]))
	}
	for 0xffff < sum {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

// A TCP reset in the path's direction with the flags, sequence number and
// acknowledgement number given. A plain allocation, as ip_packet.go's builders
// are, which the caller copies into a pool buffer.
func egressDeliverTcpReset(path *IpPath, flags byte, sequenceNumber uint32, ackNumber uint32) []byte {
	packet := ipOosTcpPacketSequence(path, flags, sequenceNumber, nil)
	tcp := packet[len(packet)-TcpHeaderSizeWithoutExtensions:]
	binary.BigEndian.PutUint32(tcp[8:12], ackNumber)
	tcp[16] = 0
	tcp[17] = 0
	binary.BigEndian.PutUint16(tcp[16:18], ipPathTransportChecksum(path, ipProtocolNumberTcp, tcp))
	return packet
}
