// A window client that vanishes without its final reports (an iOS extension
// killed for memory, a phone offline at a restart) leaves the provider's
// returns to it unacknowledged. The provider keeps socket-owned TCP returns
// past the acknowledgement timeout, and every nonzero lane of its client
// borrows from one shared resend budget, so the orphan's returns hold that
// budget while every other client of the provider gets one message per round
// trip: an empty lane queue admits one item and nothing more. The provider
// released such a source only after ReturnSendAbandonTimeout, and only while
// one of its returns was parked. Under contention it now releases a source
// silent for ReturnSendContendedAbandonTimeout.
//
// The fixture is the composed path: a real provider Client with eight lanes
// and a shared resend budget, a real RemoteUserNatProvider and LocalUserNat
// dialing an in-memory origin, and real window-side Clients on in-memory
// routes whose Transfer acknowledgements return to the provider. Each
// source's TCP endpoint is emulated at the provider's receive callback, with
// its packets on the source's logical lane. Everything runs in a synctest
// bubble: rounds are quiescence barriers, and the clock moves only where a test
// sleeps.
package connect

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// What a source's route does with the provider's frames.
const (
	contendedRouteDeliver int32 = iota
	contendedRouteHold
	contendedRouteDrop
)

// the window a source's TCP endpoint advertises, as 65535 << 7 (8 MiB), so
// TCP never limits what the provider may return
const contendedTcpWindowScale = 7

type contendedProviderFixture struct {
	t        *testing.T
	ctx      context.Context
	cancel   context.CancelFunc
	client   *Client
	budget   *TransferMemoryBudget
	nat      *LocalUserNat
	provider *RemoteUserNatProvider

	originLock sync.Mutex
	origins    map[int]*contendedOrigin
	// what an origin waits after each 16 KiB, zero for none
	originPause time.Duration

	// the sources' TCP packets, in order, for the ingress worker
	ingress     chan contendedIngress
	workerDones []chan struct{}
	sources     []*contendedSource

	releaseLock       sync.Mutex
	releasedSourceIds []Id
	capacityWaitLock  sync.Mutex
	capacityWaitIds   map[sendSequenceId]int
	closed            bool
}

type contendedIngress struct {
	source *contendedSource
	packet []byte
}

// An origin writes its byte count into the NAT's socket once started, and
// stops at the first refused write, which is the NAT retiring the flow.
type contendedOrigin struct {
	local  net.Conn
	remote net.Conn
	start  chan struct{}
}

type contendedSource struct {
	fixture    *contendedProviderFixture
	client     *Client
	id         Id
	sourceIp   net.IP
	toSource   chan []byte
	ingress    chan []byte
	toProvider chan []byte
	route      atomic.Int32

	heldLock sync.Mutex
	held     [][]byte

	flowLock sync.Mutex
	flows    map[uint16]*contendedFlow
}

// One TCP flow of a source: its origin, and the bytes it received in order.
type contendedFlow struct {
	path              *IpPath
	origin            *contendedOrigin
	next              uint32
	receivedByteCount int
}

// The origin starts writing.
func (self *contendedFlow) start() {
	close(self.origin.start)
}

func newContendedProviderFixture(
	t *testing.T,
	budgetByteCount ByteCount,
	configureProvider func(*RemoteUserNatProviderSettings),
	configureMemory ...func(*ClientSettings, *LocalUserNatSettings),
) *contendedProviderFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	self := &contendedProviderFixture{
		t:               t,
		ctx:             ctx,
		cancel:          cancel,
		budget:          NewTransferMemoryBudget(budgetByteCount),
		origins:         map[int]*contendedOrigin{},
		ingress:         make(chan contendedIngress, 4096),
		capacityWaitIds: map[sendSequenceId]int{},
	}
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
	// the window holds its configured size, so only the budget can refuse
	settings.SendBufferSettings.WindowSizing = WindowSizingConstant
	settings.SendBufferSettings.ApplyWindowSizing()
	settings.SendBufferSettings.ResendQueueMaxByteCount = mib(2)
	// a mobile H1 provider: download flows on eight lanes, one shared budget
	settings.SendBufferSettings.LogicalDataLaneCount = 8
	settings.SendBufferSettings.ResendQueueBudget = self.budget
	settings.SendBufferSettings.beforeResendCapacityWaitForTest = func(id sendSequenceId) {
		self.capacityWaitLock.Lock()
		defer self.capacityWaitLock.Unlock()
		self.capacityWaitIds[id] += 1
	}
	natSettings := DefaultLocalUserNatSettings()
	natSettings.Log = NewNoopLogger()
	for _, configure := range configureMemory {
		configure(settings, natSettings)
	}
	self.client = NewClient(ctx, NewId(), NewNoContractClientOob(), settings)

	natSettings.TcpBufferSettings.AckCompressTimeout = 0
	natSettings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
		DialContext: self.dial,
	}
	self.nat = NewLocalUserNat(ctx, "contended provider", natSettings)
	providerSettings := DefaultRemoteUserNatProviderSettings()
	providerSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
	if configureProvider != nil {
		configureProvider(providerSettings)
	}
	self.provider = NewRemoteUserNatProvider(self.client, self.nat, providerSettings)
	// A provider measures silence from the start of its process, and the clock of
	// a bubble reads the year 2000. Without this, no source is ever silent and
	// nothing is ever released.
	self.provider.returnSendNowForTest = silentSourceEvidenceNow
	// the backend state is process-wide, and the fixture's routes are not a
	// platform transport; both are decided here
	self.provider.hasActiveTransportForTest = func() bool { return true }
	self.provider.backendDegradedForTest = func() bool { return false }
	self.provider.afterUnreachableSourceReleaseForTest = func(sourceId Id) {
		self.releaseLock.Lock()
		defer self.releaseLock.Unlock()
		self.releasedSourceIds = append(self.releasedSourceIds, sourceId)
	}

	ingressDone := make(chan struct{})
	self.workerDones = append(self.workerDones, ingressDone)
	go func() {
		defer close(ingressDone)
		for {
			select {
			case <-ctx.Done():
				return
			case ingress := <-self.ingress:
				self.receive(ingress)
			}
		}
	}()
	t.Cleanup(self.close)
	return self
}

// The source's TCP packet through the provider's receive callback, as its
// Client would deliver it, borrowed for the call. The provider picks the
// return's lane itself (providerReplyTransferKey).
func (self *contendedProviderFixture) receive(ingress contendedIngress) {
	defer MessagePoolReturn(ingress.packet)
	frame, err := ipPacketToProviderFrame(ingress.packet, DefaultProtocolVersion)
	if err != nil {
		self.t.Errorf("frame a source packet: %v", err)
		return
	}
	if !frame.Raw {
		defer MessagePoolReturn(frame.MessageBytes)
	}
	self.provider.ClientReceive(SourceId(ingress.source.id), []*protocol.Frame{frame}, Peer{
		ProvideMode: protocol.ProvideMode_Network,
	})
}

func (self *contendedProviderFixture) dial(_ context.Context, _ string, address string) (net.Conn, error) {
	_, portString, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		return nil, err
	}
	self.originLock.Lock()
	defer self.originLock.Unlock()
	origin := self.origins[port]
	if origin == nil || origin.local == nil {
		return nil, fmt.Errorf("no synthetic origin at %s", address)
	}
	local := origin.local
	// one dial per origin
	origin.local = nil
	return local, nil
}

// An in-memory origin at the port that writes byteCount bytes once started.
func (self *contendedProviderFixture) addOrigin(port int, byteCount int) *contendedOrigin {
	local, remote := net.Pipe()
	origin := &contendedOrigin{local: local, remote: remote, start: make(chan struct{})}
	self.originLock.Lock()
	self.origins[port] = origin
	self.originLock.Unlock()
	done := make(chan struct{})
	self.workerDones = append(self.workerDones, done)
	go func() {
		defer close(done)
		select {
		case <-origin.start:
		case <-self.ctx.Done():
			return
		}
		chunk := make([]byte, 16*1024)
		for remaining := byteCount; 0 < remaining; {
			n := min(len(chunk), remaining)
			if _, err := remote.Write(chunk[:n]); err != nil {
				return
			}
			remaining -= n
			if 0 < self.originPause {
				time.Sleep(self.originPause)
			}
		}
	}()
	return origin
}

// A window-side Client on in-memory routes. The provider writes to it on its
// own route, which the fixture delivers, holds for the test's round, or drops;
// its Transfer acknowledgements reach the provider directly.
func (self *contendedProviderFixture) addSource(route int32) *contendedSource {
	self.t.Helper()
	ctx := self.ctx
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
	settings.ReceiveBufferSettings.AckCompressTimeout = 0
	// the provider's lane window is its own configured size
	settings.ReceiveBufferSettings.AdvertiseReceiveWindow = false
	source := &contendedSource{
		fixture:    self,
		client:     NewClient(ctx, NewId(), NewNoContractClientOob(), settings),
		sourceIp:   net.IPv4(192, 0, 2, byte(10+len(self.sources))).To4(),
		toSource:   make(chan []byte, 1024),
		ingress:    make(chan []byte, 4096),
		toProvider: make(chan []byte, 1024),
		flows:      map[uint16]*contendedFlow{},
	}
	source.id = source.client.ClientId()
	source.route.Store(route)
	self.sources = append(self.sources, source)
	providerId := self.client.ClientId()
	self.client.ContractManager().AddNoContractPeer(source.id)
	source.client.ContractManager().AddNoContractPeer(providerId)
	self.client.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(source.id)), []Route{source.toSource})
	source.client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{source.ingress})
	source.client.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(providerId)), []Route{source.toProvider})
	self.client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{source.toProvider})
	source.client.AddReceiveCallback(source.receive)

	done := make(chan struct{})
	self.workerDones = append(self.workerDones, done)
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case frame := <-source.toSource:
				switch source.route.Load() {
				case contendedRouteDeliver:
					select {
					case source.ingress <- frame:
					default:
						MessagePoolReturn(frame)
						self.t.Error("a source's ingress route overflowed")
					}
				case contendedRouteHold:
					source.heldLock.Lock()
					source.held = append(source.held, frame)
					source.heldLock.Unlock()
				default:
					MessagePoolReturn(frame)
				}
			}
		}
	}()
	return source
}

// Opens a TCP flow to a new origin that sends originByteCount bytes. The
// provider's return sequence starts at the SYN's own sequence (initializeSyn
// WithLock), so the handshake's acknowledgement needs nothing returned.
func (self *contendedSource) open(sourcePort uint16, originPort int, originByteCount int) *contendedFlow {
	origin := self.fixture.addOrigin(originPort, originByteCount)
	flow := &contendedFlow{
		origin: origin,
		path: &IpPath{
			Version:         4,
			Protocol:        IpProtocolTcp,
			SourceIp:        self.sourceIp,
			SourcePort:      int(sourcePort),
			DestinationIp:   net.IPv4(198, 51, 100, 7).To4(),
			DestinationPort: originPort,
		},
		next: 1001,
	}
	self.flowLock.Lock()
	self.flows[sourcePort] = flow
	self.flowLock.Unlock()
	self.send(contendedTcpPacket(flow.path, tcpFlagSyn, 1000, 0, true))
	self.send(contendedTcpPacket(flow.path, tcpFlagAck, 1001, 1001, false))
	return flow
}

func (self *contendedSource) send(packet []byte) {
	select {
	case self.fixture.ingress <- contendedIngress{source: self, packet: packet}:
	default:
		MessagePoolReturn(packet)
		self.fixture.t.Error("the sources' ingress overflowed")
	}
}

// The source's TCP endpoint: in-order bytes are received and acknowledged,
// one acknowledgement per flow per delivered Pack.
func (self *contendedSource) receive(_ TransferPath, frames []*protocol.Frame, _ Peer) {
	var acknowledge []*contendedFlow
	func() {
		self.flowLock.Lock()
		defer self.flowLock.Unlock()
		for _, frame := range frames {
			if frame.MessageType != protocol.MessageType_IpIpPacketFromProvider {
				continue
			}
			packet, err := ipPacketFromProviderBytes(frame)
			if err != nil {
				continue
			}
			_, sourceIp, destinationIp, transport, ok := parseIpv4(packet)
			var tcp parsedTcp
			if !ok || !parseTcpPacket(sourceIp, destinationIp, transport, &tcp) {
				continue
			}
			flow := self.flows[tcp.destinationPort]
			if flow == nil || len(tcp.payload) == 0 || 0 < int32(tcp.seq-flow.next) {
				continue
			}
			// a repeat is acknowledged again
			if tcp.seq == flow.next {
				flow.next += uint32(len(tcp.payload))
				flow.receivedByteCount += len(tcp.payload)
			}
			acknowledged := false
			for _, other := range acknowledge {
				acknowledged = acknowledged || other == flow
			}
			if !acknowledged {
				acknowledge = append(acknowledge, flow)
			}
		}
	}()
	for _, flow := range acknowledge {
		self.flowLock.Lock()
		next := flow.next
		self.flowLock.Unlock()
		self.send(contendedTcpPacket(flow.path, tcpFlagAck, 1001, next, false))
	}
}

func (self *contendedSource) receivedByteCount(flow *contendedFlow) int {
	self.flowLock.Lock()
	defer self.flowLock.Unlock()
	return flow.receivedByteCount
}

// Hands every frame the route holds to the source, one at a time with a
// quiescence barrier after each, so the source's receive queue takes each one
// as a paced link would deliver it.
func (self *contendedSource) deliverHeld() int {
	self.heldLock.Lock()
	held := self.held
	self.held = nil
	self.heldLock.Unlock()
	for _, frame := range held {
		select {
		case self.ingress <- frame:
		default:
			MessagePoolReturn(frame)
			self.fixture.t.Error("a source's ingress route overflowed")
		}
		synctest.Wait()
	}
	return len(held)
}

// Hands the oldest frame the route holds to the source.
func (self *contendedSource) deliverOneHeld() bool {
	self.heldLock.Lock()
	if len(self.held) == 0 {
		self.heldLock.Unlock()
		return false
	}
	frame := self.held[0]
	self.held = self.held[1:]
	self.heldLock.Unlock()
	select {
	case self.ingress <- frame:
	default:
		MessagePoolReturn(frame)
		self.fixture.t.Error("a source's ingress route overflowed")
	}
	return true
}

// A pooled IPv4 TCP packet from the source. A SYN carries the window scale.
func contendedTcpPacket(path *IpPath, flags byte, sequenceNumber uint32, ackNumber uint32, syn bool) []byte {
	optionByteCount := 0
	if syn {
		// no-op, then window scale
		optionByteCount = 4
	}
	headerByteCount := TcpHeaderSizeWithoutExtensions + optionByteCount
	packet, tcp := ipTransportPacket(path, ipProtocolNumberTcp, headerByteCount)
	binary.BigEndian.PutUint16(tcp[0:2], uint16(path.SourcePort))
	binary.BigEndian.PutUint16(tcp[2:4], uint16(path.DestinationPort))
	binary.BigEndian.PutUint32(tcp[4:8], sequenceNumber)
	binary.BigEndian.PutUint32(tcp[8:12], ackNumber)
	tcp[12] = byte(headerByteCount/4) << 4
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:16], 65535)
	if syn {
		tcp[20] = 1
		tcp[21] = 3
		tcp[22] = 3
		tcp[23] = contendedTcpWindowScale
	}
	binary.BigEndian.PutUint16(tcp[16:18], ipPathTransportChecksum(path, ipProtocolNumberTcp, tcp))
	return MessagePoolCopy(packet)
}

// The provider's send sequences to the source on data lanes. One flow hashes
// to one lane.
func (self *contendedProviderFixture) laneSequences(source *contendedSource) []*SendSequence {
	self.client.sendBuffer.mutex.Lock()
	defer self.client.sendBuffer.mutex.Unlock()
	var sequences []*SendSequence
	for id, sequence := range self.client.sendBuffer.sendSequences {
		if id.Destination == source.id && id.LogicalLane != 0 {
			sequences = append(sequences, sequence)
		}
	}
	return sequences
}

// Unacknowledged items on the provider's data lanes to the source.
func (self *contendedProviderFixture) laneItemCount(source *contendedSource) int {
	count := 0
	for _, sequence := range self.laneSequences(source) {
		itemCount, _ := sequence.resendQueue.QueueSize()
		count += itemCount
	}
	return count
}

// The provider's live send sequences to the source, and what their queues
// borrow from the shared budget.
func (self *contendedProviderFixture) holdings(source *contendedSource) (int, ByteCount) {
	self.client.sendBuffer.mutex.Lock()
	var sequences []*SendSequence
	for id, sequence := range self.client.sendBuffer.sendSequences {
		if id.Destination == source.id {
			sequences = append(sequences, sequence)
		}
	}
	self.client.sendBuffer.mutex.Unlock()
	borrowed := ByteCount(0)
	for _, sequence := range sequences {
		sequence.resendQueue.stateLock.Lock()
		borrowed += sequence.resendQueue.borrowedByteCount
		sequence.resendQueue.stateLock.Unlock()
	}
	return len(sequences), borrowed
}

func (self *contendedProviderFixture) released() []Id {
	self.releaseLock.Lock()
	defer self.releaseLock.Unlock()
	return append([]Id(nil), self.releasedSourceIds...)
}

func (self *contendedProviderFixture) capacityWaits(source *contendedSource) int {
	self.capacityWaitLock.Lock()
	defer self.capacityWaitLock.Unlock()
	count := 0
	for id, waits := range self.capacityWaitIds {
		if id.Destination == source.id && id.LogicalLane != 0 {
			count += waits
		}
	}
	return count
}

func (self *contendedProviderFixture) close() {
	if self.closed {
		return
	}
	self.closed = true
	self.cancel()
	self.provider.Close()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	if err := self.nat.CloseAndWait(closeCtx); err != nil {
		self.t.Errorf("join the provider NAT: %v", err)
	}
	self.originLock.Lock()
	for _, origin := range self.origins {
		if origin.local != nil {
			origin.local.Close()
		}
		origin.remote.Close()
	}
	self.originLock.Unlock()
	clients := []*Client{self.client}
	for _, source := range self.sources {
		clients = append(clients, source.client)
	}
	for _, client := range clients {
		if err := client.CloseAndWait(closeCtx); err != nil {
			self.t.Errorf("join a client: %v", err)
		}
	}
	for _, done := range self.workerDones {
		<-done
	}
	drain := func(route chan []byte) {
		for {
			select {
			case frame := <-route:
				MessagePoolReturn(frame)
			default:
				return
			}
		}
	}
	for _, source := range self.sources {
		drain(source.toSource)
		drain(source.ingress)
		drain(source.toProvider)
		source.heldLock.Lock()
		for _, frame := range source.held {
			MessagePoolReturn(frame)
		}
		source.held = nil
		source.heldLock.Unlock()
	}
	for {
		select {
		case ingress := <-self.ingress:
			MessagePoolReturn(ingress.packet)
		default:
			return
		}
	}
}

// Source A's window client vanished with the provider's returns to it in
// flight: its route drops everything, and its returns fill the provider's
// 256 KiB shared resend budget. Source B, a live client of the same provider
// on another lane, then downloads. The budget refuses B's lane every round
// although its window admits, so B's lane holds the one item an empty queue
// admits. The clock moves past the contended timeout and stays below
// ReturnSendAbandonTimeout.
//
// Before the fix nothing released A: its returns were all admitted, none
// parked, and the 120 s rule had not run out, so the budget stayed A's and B
// got one item per round for the rest of the test. Now the provider releases
// A under contention: its sequences are cancelled and joined, the budget
// drops to what B holds, B's lane holds more than one item and B finishes,
// and A comes back as a new source and downloads.
func TestProviderReturnContendedSilentSourceReleasesSharedResendBudget(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const contendedTimeout = 10 * time.Second
		const silentTime = 30 * time.Second
		const downloadByteCount = 512 * 1024
		// one item per round is at most one 24 KiB return group, so the
		// download cannot finish in these rounds without a release
		const maxRoundCount = 16
		f := newContendedProviderFixture(t, kib(256), func(settings *RemoteUserNatProviderSettings) {
			settings.ReturnSendContendedAbandonTimeout = contendedTimeout
		})
		if !(contendedTimeout < silentTime && silentTime < DefaultRemoteUserNatProviderSettings().ReturnSendAbandonTimeout) {
			t.Fatal("the clock step must pass the contended timeout and stay below the abandon timeout")
		}

		// each window client acknowledges the handshake, which tells the
		// provider it takes data lanes, before its download starts
		a := f.addSource(contendedRouteDeliver)
		aFlow := a.open(40001, 8001, 4*1024*1024)
		synctest.Wait()
		a.route.Store(contendedRouteDrop)
		aFlow.start()
		synctest.Wait()
		aSequenceCount, aHeld := f.holdings(a)
		if len(f.laneSequences(a)) == 0 || f.budget.Available() >= kib(24) || aHeld < f.budget.TotalByteCount()-kib(24) {
			t.Fatalf("premise: A holds %d of the %d budget on %d sequences (%d data lanes), %d available",
				aHeld, f.budget.TotalByteCount(), aSequenceCount, len(f.laneSequences(a)), f.budget.Available())
		}

		b := f.addSource(contendedRouteDeliver)
		bFlow := b.open(40002, 8002, downloadByteCount)
		synctest.Wait()
		b.route.Store(contendedRouteHold)
		bFlow.start()
		synctest.Wait()
		if f.laneItemCount(b) != 1 || f.capacityWaits(b) == 0 {
			t.Fatalf("premise: B's lane holds %d items and waited for capacity %d times, want one item and a wait",
				f.laneItemCount(b), f.capacityWaits(b))
		}

		var roundItemCounts []int
		releaseRound := -1
		releaseChecked := false
		for round := 0; round < maxRoundCount && b.receivedByteCount(bFlow) < downloadByteCount; round++ {
			synctest.Wait()
			itemCount := f.laneItemCount(b)
			roundItemCounts = append(roundItemCounts, itemCount)
			if round < 2 && itemCount != 1 {
				t.Fatalf("premise: round %d B's lane held %d items, want the one an empty queue admits", round, itemCount)
			}
			if round == 2 {
				// A has acknowledged nothing for this long
				time.Sleep(silentTime)
			}
			b.deliverHeld()
			synctest.Wait()
			released := f.released()
			if 0 < len(released) && releaseRound < 0 {
				releaseRound = round
			}
			if 0 <= releaseRound && !releaseChecked {
				releaseChecked = true
				for _, sourceId := range released {
					if sourceId != a.id {
						t.Fatalf("a source other than the silent one was released: %s", sourceId)
					}
				}
				aSequenceCount, aHeld = f.holdings(a)
				_, bHeld := f.holdings(b)
				if aSequenceCount != 0 || aHeld != 0 || f.budget.UsedByteCount() != bHeld {
					t.Fatalf("after the release A keeps %d sequences holding %d; the budget holds %d, B %d",
						aSequenceCount, aHeld, f.budget.UsedByteCount(), bHeld)
				}
			}
		}
		_, aHeld = f.holdings(a)
		if releaseRound < 0 {
			t.Fatalf("the silent source was never released: it holds %d of the %d budget; B's lane held %v items per round and B received %d of %d bytes",
				aHeld, f.budget.TotalByteCount(), roundItemCounts, b.receivedByteCount(bFlow), downloadByteCount)
		}
		if releaseRound < 2 {
			t.Fatalf("the silent source was released in round %d, before its silence reached the contended timeout", releaseRound)
		}
		moreThanOne := false
		for _, itemCount := range roundItemCounts[releaseRound+1:] {
			moreThanOne = moreThanOne || 1 < itemCount
		}
		if !moreThanOne || b.receivedByteCount(bFlow) != downloadByteCount {
			t.Fatalf("after the release in round %d B's lane held %v items per round and B received %d of %d bytes",
				releaseRound, roundItemCounts, b.receivedByteCount(bFlow), downloadByteCount)
		}
		if released := f.released(); len(released) != 1 {
			t.Fatalf("%d releases, want the one silent source", len(released))
		}

		// A's window client comes back under the same id with a new flow
		a.route.Store(contendedRouteDeliver)
		returnFlow := a.open(40003, 8003, 64*1024)
		synctest.Wait()
		a.route.Store(contendedRouteHold)
		returnFlow.start()
		for round := 0; round < maxRoundCount && a.receivedByteCount(returnFlow) < 64*1024; round++ {
			synctest.Wait()
			a.deliverHeld()
		}
		if received := a.receivedByteCount(returnFlow); received != 64*1024 {
			t.Fatalf("the released source came back and received %d of %d bytes", received, 64*1024)
		}
		t.Logf("[contended-silent-source] released in round %d; B's lane items per round %v", releaseRound, roundItemCounts)
	})
}
