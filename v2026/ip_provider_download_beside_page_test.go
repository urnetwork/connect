package connect

// A download through a phone that shares its connection, and another page that
// opens beside it: a client and an exit with a phone's memory for connections,
// joined by a line of a few Mbit/s, all in a synctest bubble.

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The client's side is scripted: each app reads all it receives and
// acknowledges every packet, as natScriptedTcpSource does for one nat.
type exitPageFixture struct {
	t         *testing.T
	ctx       context.Context
	exitNat   *LocalUserNat
	budget    *TransferMemoryBudget
	client    *Client
	clientNat *RemoteUserNatClient
	// connects one more client to the exit
	addClient func() (*Client, *RemoteUserNatClient)

	stateLock sync.Mutex
	// the clients beside the first one, by their flows' source ports
	otherClients    map[int]*Client
	otherClientNats map[int]*RemoteUserNatClient
	// the exit's way to each client
	clientRoutes map[Id]Route
	// by the flow's source port
	flows map[int]*natScriptedTcpFlow
	// what each flow has received, by the same
	receivedByteCounts map[int]int64
}

// The exit's ledger is the iOS device's at its 32-MiB target, with the device's
// two nats and its provider. The line back carries bytesPerSecond. configure changes
// the exit's settings.
func newExitPageFixture(t *testing.T, bytesPerSecond int, configure ...func(*ClientSettings)) *exitPageFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	self := &exitPageFixture{t: t, ctx: ctx, budget: NewTransferMemoryBudgetWithParent(1398101, NewTransferMemoryBudget(mib(8))),
		flows: map[int]*natScriptedTcpFlow{}, receivedByteCounts: map[int]int64{},
		otherClients: map[int]*Client{}, otherClientNats: map[int]*RemoteUserNatClient{}, clientRoutes: map[Id]Route{}}

	newClient := func(configure ...func(*ClientSettings)) *Client {
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		for _, configure := range configure {
			configure(settings)
		}
		return NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	}
	exit := newClient(configure...)

	routes := []Route{}
	newRoutes := func(client *Client) (Route, Route) {
		out, in := make(Route, 32), make(Route, 32)
		routes = append(routes, out, in)
		client.RouteManager().UpdateTransport(NewSendGatewayTransportWithType(TransportTypeH1), []Route{out})
		client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{in})
		return out, in
	}
	exitOut, exitIn := newRoutes(exit)
	var lines sync.WaitGroup
	line := func(from Route, to func(frame []byte) Route, serialization func(frame []byte) time.Duration) {
		forwardFlightGateTestLane(ctx, &lines, from, flightGateTestLaneSettings{
			latency: 30 * time.Millisecond, queueFrames: 256,
			prepare: func(frame []byte) (bool, <-chan struct{}) {
				time.Sleep(serialization(frame))
				return true, nil
			},
			deliver: func(frame []byte, _ uint64) {
				select {
				case to(frame) <- frame:
				case <-ctx.Done():
					MessagePoolReturn(frame)
				}
			},
		})
	}
	line(exitOut, func(frame []byte) Route {
		path, err := FilteredTransferPath(frame)
		if err != nil {
			t.Error(err)
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.clientRoutes[path.DestinationId]
	}, func(frame []byte) time.Duration {
		return time.Duration(len(frame)) * time.Second / time.Duration(bytesPerSecond)
	})

	idleSettings := DefaultLocalUserNatSettings()
	idleSettings.Log = NewNoopLogger()
	idleSettings.MemoryBudget = self.budget
	idleNat, err := TryNewLocalUserNat(ctx, "the device's other nat", idleSettings)
	if err != nil {
		t.Fatal(err)
	}
	natSettings := DefaultLocalUserNatSettings()
	natSettings.Log = NewNoopLogger()
	natSettings.MemoryBudget = self.budget
	natSettings.TcpBufferSettings.Log = NewNoopLogger()
	natSettings.TcpBufferSettings.DialContextSettings = &DialContextSettings{DialContext: self.dial}
	self.exitNat, err = TryNewLocalUserNat(ctx, "exit", natSettings)
	if err != nil {
		t.Fatal(err)
	}
	providerSettings := DefaultRemoteUserNatProviderSettings()
	providerSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
	provider, err := TryNewRemoteUserNatProvider(exit, self.exitNat, providerSettings)
	if err != nil {
		t.Fatal(err)
	}
	// as on a provider that has been up an hour
	provider.returnSendNowForTest = silentSourceEvidenceNow
	clients, clientNats := []*Client{}, []*RemoteUserNatClient{}
	self.addClient = func() (*Client, *RemoteUserNatClient) {
		client := newClient()
		client.ContractManager().AddNoContractPeer(exit.ClientId())
		exit.ContractManager().AddNoContractPeer(client.ClientId())
		out, in := newRoutes(client)
		self.stateLock.Lock()
		self.clientRoutes[client.ClientId()] = in
		self.stateLock.Unlock()
		line(out, func([]byte) Route { return exitIn }, func([]byte) time.Duration { return 0 })
		clientNat := NewRemoteUserNatClient(client, self.receive, []MultiHopId{RequireMultiHopId(exit.ClientId())}, protocol.ProvideMode_Public)
		clients, clientNats = append(clients, client), append(clientNats, clientNat)
		return client, clientNat
	}
	self.client, self.clientNat = self.addClient()

	t.Cleanup(func() {
		cancel()
		self.stateLock.Lock()
		for _, flow := range self.flows {
			flow.origin.Close()
			flow.local.Close()
		}
		self.stateLock.Unlock()
		lines.Wait()
		for _, clientNat := range clientNats {
			clientNat.Close()
		}
		provider.Close()
		closes := []func(context.Context) error{self.exitNat.CloseAndWait, idleNat.CloseAndWait}
		for _, client := range clients {
			closes = append(closes, client.CloseAndWait)
		}
		for _, close := range append(closes, exit.CloseAndWait) {
			if err := close(context.Background()); err != nil {
				t.Error(err)
			}
		}
		for _, route := range routes {
			for len(route) != 0 {
				MessagePoolReturn(<-route)
			}
		}
	})
	return self
}

func (self *exitPageFixture) dial(_ context.Context, _ string, address string) (net.Conn, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, flow := range self.flows {
		if flow.path.DestinationHostPort() == address {
			return flow.local, nil
		}
	}
	return nil, net.ErrClosed
}

// The exit's packets to the apps, each acknowledged at once.
func (self *exitPageFixture) receive(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
	_, sourceIp, destinationIp, transport, ok := parseIpv4(packet)
	var tcp parsedTcp
	if !ok || !parseTcpPacket(sourceIp, destinationIp, transport, &tcp) || (!tcp.syn && len(tcp.payload) == 0) {
		return
	}
	var ack []byte
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		flow := self.flows[int(tcp.destinationPort)]
		if flow == nil {
			return
		}
		if tcp.syn && !flow.synAcked {
			flow.synAcked = true
			flow.receiveNext = tcp.seq + 1
			close(flow.established)
		} else if !tcp.syn && tcp.seq == flow.receiveNext {
			flow.receiveNext += uint32(len(tcp.payload))
			self.receivedByteCounts[int(tcp.destinationPort)] += int64(len(tcp.payload))
		}
		if !flow.silent {
			ack = flow.packet(tcpFlagAck, 101, flow.receiveNext, nil)
		}
	}()
	if ack != nil {
		self.send(ack)
	}
}

// Sends an app's packet through its client, the first one unless its source port
// is another's.
func (self *exitPageFixture) send(packet []byte) {
	client, clientNat := self.client, self.clientNat
	sourcePort := int(binary.BigEndian.Uint16(packet[Ipv4HeaderSizeWithoutExtensions:]))
	self.stateLock.Lock()
	if other := self.otherClients[sourcePort]; other != nil {
		client, clientNat = other, self.otherClientNats[sourcePort]
	}
	self.stateLock.Unlock()
	if !clientNat.SendPacket(SourceId(client.ClientId()), protocol.ProvideMode_Network, packet, 0) {
		MessagePoolReturn(packet)
	}
}

// Sends a connect of an app, whose site is the port's last number.
func (self *exitPageFixture) connect(sourcePort int) *natScriptedTcpFlow {
	local, origin := net.Pipe()
	flow := &natScriptedTcpFlow{
		path: &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(10, 0, 0, 1).To4(), SourcePort: sourcePort,
			DestinationIp: net.IPv4(203, 0, 113, byte(sourcePort)).To4(), DestinationPort: 443},
		local: local, origin: origin, established: make(chan struct{}),
	}
	self.stateLock.Lock()
	self.flows[sourcePort] = flow
	self.stateLock.Unlock()
	self.sendConnect(flow)
	return flow
}

func (self *exitPageFixture) sendConnect(flow *natScriptedTcpFlow) {
	self.send(MessagePoolCopy(ipOosTcpPacketSequence(flow.path, tcpFlagSyn, 100, nil)))
}

// Whether the flow's connect was answered within timeout.
func (self *exitPageFixture) opened(flow *natScriptedTcpFlow, timeout time.Duration) bool {
	select {
	case <-flow.established:
		return true
	case <-time.After(timeout):
		return false
	}
}

// Opens a flow, whose site sends nothing yet.
func (self *exitPageFixture) open(sourcePort int) *natScriptedTcpFlow {
	self.t.Helper()
	flow := self.connect(sourcePort)
	if !self.opened(flow, 5*time.Second) {
		self.t.Fatal("the connect was not answered")
	}
	return flow
}

// As open, through one more client.
func (self *exitPageFixture) openThroughAnotherClient(sourcePort int) *natScriptedTcpFlow {
	self.t.Helper()
	client, clientNat := self.addClient()
	self.stateLock.Lock()
	self.otherClients[sourcePort], self.otherClientNats[sourcePort] = client, clientNat
	self.stateLock.Unlock()
	return self.open(sourcePort)
}

// The flow's app acknowledges nothing until acknowledge.
func (self *exitPageFixture) keepSilent(flow *natScriptedTcpFlow) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	flow.silent = true
}

// The flow's app acknowledges all that it has, and what comes from now on.
func (self *exitPageFixture) acknowledge(flow *natScriptedTcpFlow) {
	self.stateLock.Lock()
	flow.silent = false
	ack := flow.packet(tcpFlagAck, 101, flow.receiveNext, nil)
	self.stateLock.Unlock()
	self.send(ack)
}

// The flow's app sends the packets after what its site has, and behind each one an
// acknowledgement alone, all in messages of their own.
func (self *exitPageFixture) upload(flow *natScriptedTcpFlow, site *natGapUpstream, packetCount int) {
	const payloadByteCount = 1200
	next := 101 + uint32(len(site.bytes()))
	send := func(payload []byte) {
		self.stateLock.Lock()
		packet := flow.packet(tcpFlagAck, next, flow.receiveNext, payload)
		self.stateLock.Unlock()
		self.send(packet)
		next += uint32(len(payload))
		time.Sleep(time.Millisecond)
	}
	for range packetCount {
		send(make([]byte, payloadByteCount))
		send(nil)
	}
}

// The flow's app uploads without an end and has at most packetCount packets under way.
// Behind each one it sends an acknowledgement alone.
func (self *exitPageFixture) uploadUnderWay(flow *natScriptedTcpFlow, site *natGapUpstream, packetCount int) {
	go func() {
		const payloadByteCount = 1200
		start := site.byteCount()
		for sent := 0; ; {
			select {
			case <-self.ctx.Done():
				return
			case <-time.After(time.Millisecond):
			}
			if packetCount*payloadByteCount <= start+sent-site.byteCount() {
				continue
			}
			for _, payload := range [][]byte{make([]byte, payloadByteCount), nil} {
				self.stateLock.Lock()
				packet := flow.packet(tcpFlagAck, 101+uint32(start+sent), flow.receiveNext, payload)
				self.stateLock.Unlock()
				self.send(packet)
				sent += len(payload)
			}
		}
	}()
}

// The flow's site sends without an end.
func (self *exitPageFixture) download(flow *natScriptedTcpFlow) {
	go func() {
		block := make([]byte, 16*1024)
		for {
			if _, err := flow.origin.Write(block); err != nil {
				return
			}
		}
	}()
}

// The phone's other work leaves so much of the exit's ledger until it is over.
func (self *exitPageFixture) leaveFree(byteCount ByteCount) (over func()) {
	self.t.Helper()
	synctest.Wait()
	others := self.budget.Available() - byteCount
	if others <= 0 || !self.budget.TryReserve(others) {
		self.t.Fatal("the phone has no room for its other work")
	}
	return func() { self.budget.Release(others) }
}

// Takes so much of the exit's ledger that it is just short of the room for one
// more connect while the open flows hold no data: they go on, with that room.
func (self *exitPageFixture) leaveNoRoomForAConnect() (others ByteCount) {
	self.t.Helper()
	settings := self.exitNat.settings.TcpBufferSettings
	needed := natTcpFlowMemoryByteCount(settings) + settings.flowRoom().ledgerByteCount()
	synctest.Wait()
	others = self.budget.Available() - needed + 1
	if others <= 0 || !self.budget.TryReserve(others) {
		self.t.Fatalf("the exit has %d bytes free, and a connect needs %d", self.budget.Available(), needed)
	}
	return others
}

func (self *exitPageFixture) receivedByteCount(sourcePort int) int64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.receivedByteCounts[sourcePort]
}

// An app that sends a little all the time, every interval.
func (self *exitPageFixture) sendALittle(flow *natScriptedTcpFlow, interval time.Duration) {
	go io.Copy(io.Discard, flow.origin)
	go func() {
		for sequenceNumber := uint32(101); ; sequenceNumber += 100 {
			select {
			case <-self.ctx.Done():
				return
			case <-time.After(interval):
			}
			self.stateLock.Lock()
			ack := flow.receiveNext
			self.stateLock.Unlock()
			self.send(flow.packet(tcpFlagAck, sequenceNumber, ack, make([]byte, 100)))
		}
	}()
}

// A download through a phone that shares its connection goes on when another
// page opens whose connect finds no room, also beside an app that sends a little
// all the time.
func TestDownloadThroughAPhoneGoesOnWhenAnotherPageOpens(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		fixture := newExitPageFixture(t, 250000)
		const downloadPort, pagePort, littlePort = 40001, 40002, 40003
		download, little := fixture.open(downloadPort), fixture.open(littlePort)
		fixture.leaveNoRoomForAConnect()
		fixture.download(download)
		time.Sleep(3 * time.Second)
		alone := fixture.receivedByteCount(downloadPort)
		fixture.sendALittle(little, 100*time.Millisecond)
		page := fixture.connect(pagePort)
		if fixture.opened(page, 2*time.Second) || fixture.exitNat.FlowStats().TcpFlowLedgerRefusalCount == 0 {
			t.Fatal("the phone has room for the page's connect, so this shows nothing")
		}
		last := fixture.receivedByteCount(downloadPort)
		t.Logf("the download got %d bytes in 3 s alone, and %d in the 2 s after the connect", alone, last-alone)
		for second := range 30 {
			time.Sleep(time.Second)
			received := fixture.receivedByteCount(downloadPort)
			if received == last {
				t.Fatalf("the download got nothing in second %d after another page opened", second+3)
			}
			last = received
		}
		t.Logf("and %d in the 32 s after it", last-alone)
	})
}

// A connect that finds no room waits a moment for some and then opens at once.
// Without any, the phone drops it, and it opens when its app sends it again.
func TestConnectThroughAFullPhoneWaitsAMoment(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		fixture := newExitPageFixture(t, 250000)
		others := fixture.leaveNoRoomForAConnect()

		soon := fixture.connect(40001)
		if fixture.opened(soon, providerOpeningHoldTime/2) {
			t.Fatal("the phone has room for a connect, so this shows nothing")
		}
		fixture.budget.Release(others)
		if !fixture.opened(soon, 100*time.Millisecond) {
			t.Fatal("a connect that waits did not open as room came free")
		}

		others = fixture.leaveNoRoomForAConnect()
		late := fixture.connect(40002)
		if fixture.opened(late, providerOpeningHoldTime-100*time.Millisecond) || fixture.exitNat.FlowStats().TcpOpeningDropCount != 0 {
			t.Fatal("the connect did not wait")
		}
		if fixture.opened(late, 200*time.Millisecond) || fixture.exitNat.FlowStats().TcpOpeningDropCount != 1 {
			t.Fatalf("%d connects were dropped, want the one that waited", fixture.exitNat.FlowStats().TcpOpeningDropCount)
		}
		fixture.budget.Release(others)
		if fixture.opened(late, time.Second) {
			t.Fatal("a dropped connect opened")
		}
		fixture.sendConnect(late)
		if !fixture.opened(late, 100*time.Millisecond) {
			t.Fatal("the app's next try did not open its connection")
		}
	})
}

// A connect that waits for room is not tried again before there is some, however
// much is given back elsewhere on the phone, and opens as soon as there is:
// where the exit has none, by the exit's, and where the phone has none, by
// anyone's.
func TestConnectWaitingForRoomIsTriedWhenThereIsSome(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		fixture := newExitPageFixture(t, 250000)
		phone := fixture.budget.Parent()
		refusals := func() uint64 { return fixture.exitNat.FlowStats().TcpFlowLedgerRefusalCount }

		others := fixture.leaveNoRoomForAConnect()
		page := fixture.connect(40001)
		if fixture.opened(page, 100*time.Millisecond) || refusals() != 1 {
			t.Fatalf("the exit refused the connect %d times, want once", refusals())
		}
		for range 1000 {
			if !phone.TryReserve(1024) {
				t.Fatal("the phone has room")
			}
			phone.Release(1024)
			synctest.Wait()
		}
		if refusals() != 1 {
			t.Fatalf("the exit refused the connect %d times, want no more tries without room", refusals())
		}
		fixture.budget.Release(others)
		if !fixture.opened(page, 100*time.Millisecond) || refusals() != 1 {
			t.Fatalf("the connect did not open with room at the exit, or was refused %d times", refusals())
		}

		others = phone.Available()
		if !phone.TryReserve(others) {
			t.Fatal("the phone has room")
		}
		page = fixture.connect(40002)
		if fixture.opened(page, 100*time.Millisecond) {
			t.Fatal("a connect opened on a phone without room")
		}
		phone.Release(others)
		if !fixture.opened(page, 100*time.Millisecond) {
			t.Fatal("the connect did not open with room on the phone")
		}
	})
}

// Beside apps that are busy, a connect that finds no room is decided sooner, so
// that they go on.
func TestConnectBesideBusyAppsIsDecidedSooner(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		fixture := newExitPageFixture(t, 250000)
		download, little := fixture.open(40001), fixture.open(40002)
		fixture.leaveNoRoomForAConnect()
		fixture.download(download)
		fixture.sendALittle(little, 20*time.Millisecond)
		time.Sleep(time.Second)
		if fixture.opened(fixture.connect(40003), providerOpeningHoldTime*3/4) {
			t.Fatal("the phone has room for a connect, so this shows nothing")
		}
		if dropped := fixture.exitNat.FlowStats().TcpOpeningDropCount; dropped != 1 {
			t.Fatalf("%d connects were decided before their time was over, want 1", dropped)
		}
	})
}

// A connect that waits because the phone's limit was lowered opens as soon as it
// is raised again.
func TestConnectOpensWhenThePhonesLimitIsRaised(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		fixture := newExitPageFixture(t, 250000)
		for index, ledger := range []*TransferMemoryBudget{fixture.budget, fixture.budget.Parent()} {
			total := ledger.TotalByteCount()
			ledger.SetTotalByteCount(ledger.UsedByteCount())
			page := fixture.connect(40001 + index)
			if fixture.opened(page, 100*time.Millisecond) {
				t.Fatal("the phone has room for a connect, so this shows nothing")
			}
			ledger.SetTotalByteCount(total)
			if !fixture.opened(page, 100*time.Millisecond) {
				t.Fatalf("the connect did not open once limit %d was raised", index)
			}
		}
	})
}

// What a waiting connect looks at says the same as its claim, at every edge of
// its ledger and of the root above it, also under lowered limits.
func TestLookForAFlowsRoomAgreesWithItsClaim(t *testing.T) {
	const flowByteCount = ByteCount(1000)
	room := natFlowRoom{progressByteCount: 200, dataByteCount: 300}
	fitCount, refusalCount := 0, 0
	for _, follows := range []bool{false, true} {
		for _, rootFree := range []ByteCount{-500, 0, 1199, 1200, 1201, 5000} {
			for _, ownFree := range []ByteCount{-500, 0, 1199, 1200, 1499, 1500, 1501, 5000} {
				const usedByteCount = 2000
				root := NewTransferMemoryBudget(usedByteCount + 10000)
				ledger := NewTransferMemoryBudgetWithParent(usedByteCount+10000, root)
				if follows {
					ledger = NewTransferMemoryBudgetFollowingRootWithParent(usedByteCount+10000, root)
				}
				if !ledger.TryReserve(usedByteCount) {
					t.Fatal("the empty ledger has room")
				}
				root.SetTotalByteCount(usedByteCount + rootFree)
				ledger.SetTotalByteCount(usedByteCount + ownFree)
				fits := natFlowMemoryFits(ledger, flowByteCount, room)
				claim, admitted := reserveNatFlowMemory(ledger, flowByteCount, room)
				if fits != admitted {
					t.Errorf("follows %t, %d free in the root and %d in the ledger: the look says %t, the claim %t", follows, rootFree, ownFree, fits, admitted)
				}
				if admitted {
					fitCount += 1
					claim.release()
				} else {
					refusalCount += 1
				}
			}
		}
	}
	if fitCount == 0 || refusalCount == 0 {
		t.Fatalf("%d claims fit and %d did not, so this shows nothing", fitCount, refusalCount)
	}
}
