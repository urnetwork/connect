package connect

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

const (
	uploadTestSegmentByteCount = 1228
	uploadTestScale            = 8
)

// The app's end of one upload: a TCP sender as RFC 5681 and RFC 6582 describe
// it. It doubles what it has on the way until a loss, takes three repeats of an
// acknowledgement for a loss, and repairs one segment per round trip.
type uploadTestSender struct {
	path *IpPath
	// sequence numbers
	end       uint32
	una       uint32
	next      uint32
	received  uint32
	allowed   uint32
	scale     uint8
	opened    bool
	repeats   int
	repairing bool
	recover   uint32
	window    float64
	threshold float64
	timeout   *time.Timer
	send      func(packet []byte)
	// how much of a download on the same connection has arrived
	downloaded int
	// the end of what was sent, and how many segments were sent again
	sent  uint32
	again int
}

func (self *uploadTestSender) segment(sequence uint32) {
	size := min(uploadTestSegmentByteCount, self.end-sequence)
	if int32(sequence-self.sent) < 0 {
		self.again++
	} else {
		self.sent = sequence + size
	}
	self.send(downloadStartTestPacket(self.path, sequence, self.received, 0xffff, tcpFlagAck, -1, make([]byte, size)))
}

func (self *uploadTestSender) fill() {
	allowed := uint32(min(self.window, float64(self.allowed)))
	for int32(self.next-self.end) < 0 && self.next-self.una+min(uploadTestSegmentByteCount, self.end-self.next) <= allowed {
		self.segment(self.next)
		self.next += min(uploadTestSegmentByteCount, self.end-self.next)
	}
	if self.una == self.end {
		self.timeout.Stop()
	}
}

// The end sent nothing new for a second.
func (self *uploadTestSender) expire() {
	if self.una == self.end || !self.opened {
		return
	}
	self.threshold = max(float64(self.next-self.una)/2, 2*uploadTestSegmentByteCount)
	self.window, self.next, self.repairing, self.repeats = uploadTestSegmentByteCount, self.una, false, 0
	self.timeout.Reset(time.Second)
	self.fill()
}

func (self *uploadTestSender) hear(path *IpPath, payloadByteCount int) {
	window := uint32(path.TcpWindowSize) << self.scale
	ack := path.AckSequenceNumber
	switch news := int32(ack - self.una); {
	case 0 < news:
		self.una, self.repeats = ack, 0
		if int32(self.next-ack) < 0 {
			self.next = ack
		}
		self.timeout.Reset(time.Second)
		switch {
		case self.repairing && 0 <= int32(ack-self.recover):
			self.repairing, self.window = false, self.threshold
		case self.repairing:
			self.window = max(uploadTestSegmentByteCount, self.window-float64(news)) + uploadTestSegmentByteCount
			self.segment(self.una)
		case self.window < self.threshold:
			self.window += float64(news)
		default:
			self.window += uploadTestSegmentByteCount * float64(news) / self.window
		}
	case news == 0 && payloadByteCount == 0 && window == self.allowed && self.una != self.next:
		if self.repeats++; self.repairing {
			self.window += uploadTestSegmentByteCount
		} else if self.repeats == 3 {
			self.threshold = max(float64(self.next-self.una)/2, 2*uploadTestSegmentByteCount)
			self.recover, self.repairing = self.next, true
			self.window = self.threshold + 3*uploadTestSegmentByteCount
			self.segment(self.una)
		}
	case news < 0:
		return
	}
	self.allowed = window
	self.fill()
}

// What an app gives its connection to send, and when.
type uploadTestPiece struct {
	after     time.Duration
	byteCount int
}

type uploadTestOptions struct {
	version int
	uploads int
	// deliver in batches, as to a tunnel
	batches    bool
	byteCount  int
	bitRate    float64
	oneWay     time.Duration
	laneCount  int
	gate       ByteCount
	windowByte ByteCount
	limit      time.Duration
	// how many messages wait for a lane; zero is as few as on a phone
	places int
	// nil is byteCount at once
	pieces func(index int) []uploadTestPiece
	// what each connection downloads while it uploads
	downloadByteCount int
	// called with the phone's memory for unconfirmed messages, once half of an
	// upload has arrived
	half func(budget *TransferMemoryBudget)
}

type uploadTestResult struct {
	took []time.Duration
	// how many packets an app sent again because the device had no room
	again int
}

// Uploads through the real device client, Transfer, provider and NAT, over one
// line, in virtual time. The device refuses what it has no room for, as it does
// for the packets of a tunnel.
func runUploadTest(t *testing.T, options uploadTestOptions) (result uploadTestResult) {
	t.Helper()
	if options.pieces == nil {
		options.pieces = func(int) []uploadTestPiece { return []uploadTestPiece{{byteCount: options.byteCount}} }
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var workers sync.WaitGroup
		newClient := func(sequenceBufferSize int, memoryTarget ByteCount, inFlight ByteCount) *Client {
			settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(sequenceBufferSize, memoryTarget)
			settings.EncryptionSettings.Mode = EncryptionModeOff
			settings.ControlPingTimeout = 0
			settings.Log = NewNoopLogger()
			settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
			settings.SendBufferSettings.ResendQueueMaxByteCount = inFlight
			settings.SendBufferSettings.LogicalDataLaneCount = options.laneCount
			return NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		}
		if options.places == 0 {
			options.places = 16
		}
		phone, exit := newClient(options.places, mib(32), options.windowByte), newClient(256, mib(128), mib(8))
		phone.ContractManager().AddNoContractPeer(exit.ClientId())
		exit.ContractManager().AddNoContractPeer(phone.ClientId())

		// one line per direction: each message leaves at the line's rate and
		// arrives oneWay later
		routes := []Route{}
		link := func() (Route, Route) {
			in, out := make(Route, 32), make(Route, 32)
			type arrival struct {
				message []byte
				at      time.Time
			}
			line := make(chan arrival, 1<<14)
			routes = append(routes, in, out)
			workers.Go(func() {
				defer close(line)
				for {
					select {
					case message := <-in:
						time.Sleep(time.Duration(float64(8*len(message)) / options.bitRate * float64(time.Second)))
						line <- arrival{message, time.Now().Add(options.oneWay)}
					case <-ctx.Done():
						return
					}
				}
			})
			workers.Go(func() {
				for next := range line {
					time.Sleep(time.Until(next.at))
					select {
					case out <- next.message:
					case <-ctx.Done():
						MessagePoolReturn(next.message)
					}
				}
			})
			return in, out
		}
		upIn, upOut := link()
		downIn, downOut := link()
		phone.RouteManager().UpdateTransport(&lanePacingTestTransport{transportId: NewId()}, []Route{upIn})
		exit.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{upOut})
		exit.RouteManager().UpdateTransport(&lanePacingTestTransport{transportId: NewId()}, []Route{downIn})
		phone.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{downOut})

		// the servers read all of an upload, and the app all of its download
		type ended struct {
			index int
			at    time.Time
		}
		ends := make(chan ended, 2*options.uploads)
		half := make(chan struct{}, options.uploads)
		natSettings := DefaultLocalUserNatSettings()
		natSettings.Log = NewNoopLogger()
		natSettings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
			DialContext: func(_ context.Context, _ string, address string) (net.Conn, error) {
				local, origin := net.Pipe()
				var port int
				_, name, _ := net.SplitHostPort(address)
				fmt.Sscan(name, &port)
				total := 0
				for _, piece := range options.pieces(port - 8000) {
					total += piece.byteCount
				}
				if 0 < options.downloadByteCount {
					workers.Go(func() { origin.Write(make([]byte, options.downloadByteCount)) })
				}
				workers.Go(func() {
					defer origin.Close()
					stop := context.AfterFunc(ctx, func() { origin.Close() })
					defer stop()
					buffer := make([]byte, 64*1024)
					for received := 0; ; {
						n, err := origin.Read(buffer)
						if received < total/2 && total/2 <= received+n {
							half <- struct{}{}
						}
						if received += n; received == total {
							ends <- ended{port - 8000, time.Now()}
						}
						if err != nil {
							return
						}
					}
				})
				return local, nil
			},
		}
		nat := NewLocalUserNat(ctx, "uploads", natSettings)
		providerSettings := DefaultRemoteUserNatProviderSettings()
		providerSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
		provider := NewRemoteUserNatProvider(exit, nat, providerSettings)

		// the tunnel: what the apps sent
		tunnel := make(chan []byte, 1<<14)
		send := func(packet []byte) { tunnel <- packet }
		var lock sync.Mutex
		senders := map[int]*uploadTestSender{}
		opened := map[int]chan struct{}{}
		receive := func(packet []byte) {
			path, payload, err := ParseIpPathWithPayload(packet)
			if err != nil || path.Protocol != IpProtocolTcp {
				t.Error("unexpected packet", err)
				return
			}
			lock.Lock()
			defer lock.Unlock()
			sender := senders[path.DestinationPort]
			switch {
			case path.Rst:
				t.Errorf("upload %d was reset", path.DestinationPort)
			case path.Syn && !sender.opened:
				sender.opened, sender.scale = true, path.TcpWindowScale
				sender.received, sender.allowed = path.SequenceNumber+1, uint32(path.TcpWindowSize)
				sender.timeout.Reset(time.Second)
				sender.fill()
				close(opened[path.DestinationPort])
			case !path.Syn:
				next := sender.next
				if 0 < len(payload) && path.SequenceNumber == sender.received {
					sender.received += uint32(len(payload))
					if sender.downloaded += len(payload); sender.downloaded == options.downloadByteCount {
						ends <- ended{path.DestinationPort - 44000, time.Now()}
					}
				}
				sender.hear(path, len(payload))
				if 0 < len(payload) && sender.next == next {
					send(downloadStartTestPacket(sender.path, sender.next, sender.received, 0xffff, tcpFlagAck, -1, nil))
				}
			}
		}
		multiSettings := DefaultMultiClientSettings()
		multiSettings.Log = NewNoopLogger()
		multiSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
		multiSettings.LocalDialContextSettings = &DialContextSettings{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("unexpected local dial")
			},
		}
		uploadTestSetGate(multiSettings, options.gate)
		parent := NewRemoteUserNatMultiClient(ctx, &testingEmptyMultiClientGenerator{},
			tcpRecoveryReceivePacketCallback(ReceivePacketFunction(nil), receive), tcpRecoveryNetworkProvideMode, multiSettings)
		selected := newPacketTransferTestChannel()
		selected.ctx, selected.log, selected.settings, selected.client = ctx, NewNoopLogger(), parent.settings, phone
		selected.healthy = true
		selected.args = &multiClientChannelArgs{Destination: RequireMultiHopId(exit.ClientId()), FixedDestination: true}
		selected.clientReceivePacketCallback = parent.clientReceivePacket
		if options.batches {
			selected.args.ReceivePackets = parent.clientReceivePackets
			parent.SetReceivePacketsCallback(func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packets [][]byte) {
				for _, packet := range packets {
					receive(packet)
				}
			})
		}
		phone.AddReceiveCallback(selected.clientReceive)
		source := SourceId(NewId())

		// the device takes it in bursts of up to 32 packets
		workers.Go(func() {
			for {
				batch := [][]byte{}
				select {
				case packet := <-tunnel:
					batch = append(batch, MessagePoolCopy(packet))
				case <-ctx.Done():
					return
				}
				for more := true; more && len(batch) < 32; {
					select {
					case packet := <-tunnel:
						batch = append(batch, MessagePoolCopy(packet))
					default:
						more = false
					}
				}
				parent.SendNativePacketBatch(source, protocol.ProvideMode_Network, batch, 5*time.Second)
			}
		})

		begin := time.Now()
		for index := range options.uploads {
			port := 44000 + index
			path := &IpPath{Version: options.version, Protocol: IpProtocolTcp, SourcePort: port, DestinationPort: 8000 + index,
				SourceIp: net.IPv4(192, 0, 2, 91), DestinationIp: net.IPv4(198, 51, 100, 92)}
			if options.version == 6 {
				path.SourceIp, path.DestinationIp = net.ParseIP("2001:db8::91"), net.ParseIP("2001:db8:1::92")
			}
			pieces := options.pieces(index)
			sender := &uploadTestSender{path: path, una: 1001, next: 1001, sent: 1001, end: 1001 + uint32(pieces[0].byteCount),
				window: 10 * uploadTestSegmentByteCount, threshold: 1 << 30, send: send}
			lock.Lock()
			sender.timeout = time.AfterFunc(time.Hour, func() {
				lock.Lock()
				defer lock.Unlock()
				sender.expire()
			})
			senders[port], opened[port] = sender, make(chan struct{})
			lock.Unlock()
			syn := downloadStartTestPacket(path, 1000, 0, 0xffff, tcpFlagSyn, uploadTestScale, nil)
			synPath, err := ParseIpPath(syn)
			if err != nil {
				t.Fatal(err)
			}
			update, _, _ := parent.sendUpdate(synPath, flowPin{})
			update.client.Store(selected)
			parent.bindClientFlow(update, selected)
			send(syn)
			workers.Go(func() {
				for _, piece := range pieces[1:] {
					select {
					case <-time.After(time.Until(begin.Add(piece.after))):
					case <-ctx.Done():
						return
					}
					lock.Lock()
					sender.end += uint32(piece.byteCount)
					sender.timeout.Reset(time.Second)
					sender.fill()
					lock.Unlock()
				}
			})
		}
		if options.half != nil {
			workers.Go(func() {
				select {
				case <-half:
					options.half(phone.settings.SendBufferSettings.ResendQueueBudget)
				case <-ctx.Done():
				}
			})
		}
		result.took = make([]time.Duration, options.uploads)
		waiting := options.uploads
		if 0 < options.downloadByteCount {
			waiting *= 2
		}
		for limit := time.After(options.limit); 0 < waiting; waiting-- {
			select {
			case end := <-ends:
				result.took[end.index] = end.at.Sub(begin)
			case <-limit:
				t.Errorf("%d transfers did not end", waiting)
				waiting = 1
			}
		}

		cancel()
		lock.Lock()
		for _, sender := range senders {
			sender.timeout.Stop()
			result.again += sender.again
		}
		lock.Unlock()
		provider.Close()
		owner := context.Background()
		if err := nat.CloseAndWait(owner); err != nil {
			t.Error(err)
		}
		if err := parent.CloseAndWait(owner); err != nil {
			t.Error(err)
		}
		for _, client := range []*Client{phone, exit} {
			if err := client.CloseAndWait(owner); err != nil {
				t.Error(err)
			}
		}
		workers.Wait()
		for _, route := range routes {
			for len(route) != 0 {
				MessagePoolReturn(<-route)
			}
		}
	})
	return
}

func uploadTestSetGate(settings *MultiClientSettings, byteCount ByteCount) {
	settings.EgressMaxOutstandingByteCount = byteCount
}

func (self uploadTestResult) check(t *testing.T, limit time.Duration) {
	t.Helper()
	t.Logf("the uploads took %v, %d packets sent again", self.took, self.again)
	for index, took := range self.took {
		if limit < took {
			t.Errorf("upload %d took %v, want at most %v", index, took, limit)
		}
	}
	if self.again != 0 {
		t.Errorf("the device had no room for %d packets", self.again)
	}
}

// An upload is over in the time its line takes, though the exit offers more room
// than the device has: 3 MiB at 100 Mbit/s and a round trip of 100 ms.
func TestUploadKeepsGoingAfterItsFirstSecond(t *testing.T) {
	for _, version := range []int{4, 6} {
		runUploadTest(t, uploadTestOptions{version: version, uploads: 1, batches: version == 4, byteCount: 3 << 20, bitRate: 100e6, oneWay: 50 * time.Millisecond,
			windowByte: mib(2) / 3, limit: 5 * time.Minute}).check(t, 3*time.Second)
	}
}

// A connection of the unit tests whose both ends said their scale, and that has
// sent more than its start.
type uploadUnitFlow struct {
	t      *testing.T
	update *multiClientChannelUpdate
	client *multiClientChannel
	path   *IpPath
	base   uint32
}

func newUploadUnitFlow(t *testing.T, parent *RemoteUserNatMultiClient, version int, base uint32) *uploadUnitFlow {
	path := &IpPath{Version: version, Protocol: IpProtocolTcp, SourceIp: net.IPv4(192, 0, 2, 1), DestinationIp: net.IPv4(198, 51, 100, 1), SourcePort: 40000, DestinationPort: 443}
	if version == 6 {
		path.SourceIp, path.DestinationIp = net.ParseIP("2001:db8::1"), net.ParseIP("2001:db8::2")
	}
	client := &multiClientChannel{}
	return &uploadUnitFlow{t: t, path: path, base: base, client: client, update: &multiClientChannelUpdate{
		sequenceParent: parent, synGenerationSeen: true, synGenerationNumber: base - 1,
		sequenceRecovery: tcpCollapseRecovery{seen: true, ack: base, peerSeen: true, windowScaleEnabled: true, peerWindowScale: uploadTestScale, client: client},
	}}
}

// The lane takes count packets that begin at byte from of the upload.
func (self *uploadUnitFlow) send(room *uploadLaneRoom, from uint32, count int) {
	self.sendPackets(room, from, count, uploadTestSegmentByteCount)
}

func (self *uploadUnitFlow) sendPackets(room *uploadLaneRoom, from uint32, count int, byteCount int) {
	group := &parsedPacketGroup{ipPath: self.path}
	packet := make([]byte, byteCount+52)
	for index := range count {
		path := *self.path
		path.SequenceNumber = self.base + from + uint32(index*byteCount)
		group.packets = append(group.packets, parsedPacket{ipPath: &path, payload: packet[52:], packet: packet})
	}
	self.update.stateLock.Lock()
	defer self.update.stateLock.Unlock()
	self.update.noteUploadWithLock(room, group, time.Now())
}

// The exit acknowledges the upload up to byte acked and says window. Returns the
// window the app reads.
func (self *uploadUnitFlow) hear(acked uint32, window uint16, payload ...byte) uint16 {
	self.t.Helper()
	back := &IpPath{Version: self.path.Version, Protocol: IpProtocolTcp, SourceIp: self.path.DestinationIp, DestinationIp: self.path.SourceIp,
		SourcePort: self.path.DestinationPort, DestinationPort: self.path.SourcePort}
	packet := downloadStartTestPacket(back, 7, self.base+acked, window, tcpFlagAck, -1, payload)
	path, err := ParseIpPath(packet)
	if err != nil {
		self.t.Fatal(err)
	}
	self.update.limitUpload(self.client, tcpControlFromIpPath(path), packet)
	read, err := ParseIpPath(packet)
	if err != nil {
		self.t.Fatal(err)
	}
	if want := downloadStartTestPacket(back, 7, self.base+acked, read.TcpWindowSize, tcpFlagAck, -1, payload); string(want) != string(packet) {
		self.t.Fatalf("the packet differs in more than its window of %d", read.TcpWindowSize)
	}
	return read.TcpWindowSize
}

const uploadUnitPacketByteCount = uploadTestSegmentByteCount + 52 + uploadPacketLaneByteCount

func newUploadUnitRoom(packetCount int64) *uploadLaneRoom {
	return newUploadLaneRoom(packetCount*uploadUnitPacketByteCount, nil)
}

// The window that lets an app have count packets on the way.
func uploadUnitWindow(count int64) uint16 {
	return uint16((count*uploadTestSegmentByteCount + 1<<uploadTestScale - 1) >> uploadTestScale)
}

// Whatever the exit says and however the lane's room changes, the app is never
// offered more than the exit offers or an edge below the last one, a repeat says
// the same, and a new window of the exit is never taken for a repeat.
func TestUploadWindowOnlyEverLowersTheExitsWindow(t *testing.T) {
	random := rand.New(rand.NewPCG(5, 6))
	for run := range 20 {
		flow := newUploadUnitFlow(t, nil, 4+2*(run%2), random.Uint32())
		room := newUploadUnitRoom(500)
		flow.send(room, 0, 16)
		acked, edge, sent := int64(0), int64(uploadStartWindowByteCount), int64(16*uploadTestSegmentByteCount)
		exitEdge := int64(0)
		for step := range 200 {
			room.windowByteCount.Store(random.Int64N(2000 * uploadUnitPacketByteCount))
			room.usedByteCount.Store(random.Int64N(1000 * uploadUnitPacketByteCount))
			// what the last window allowed, in whole packets
			for sent+uploadTestSegmentByteCount <= edge && random.UintN(8) != 0 {
				count := min(32, (edge-sent)/uploadTestSegmentByteCount)
				flow.send(room, uint32(sent), int(count))
				sent += count * uploadTestSegmentByteCount
			}
			before := acked
			acked += random.Int64N(sent - acked + 1)
			exitEdge = max(exitEdge, acked+random.Int64N(4<<20))
			said := uint16(min(0xffff, (exitEdge-acked)>>uploadTestScale))
			read := flow.hear(uint32(acked), said)
			allowed := acked + int64(read)<<uploadTestScale
			switch {
			case said < read:
				t.Fatalf("run %d step %d: window %d, the exit's is %d", run, step, read, said)
			case allowed < edge && read != said:
				t.Fatalf("run %d step %d: the edge moves back from %d to %d", run, step, edge, allowed)
			case before < acked && read != said && int64(read)<<uploadTestScale < uploadMinPacketCount*uploadTestSegmentByteCount:
				t.Fatalf("run %d step %d: %d bytes allowed", run, step, int64(read)<<uploadTestScale)
			}
			room.usedByteCount.Store(0)
			if again := flow.hear(uint32(acked), said); again != read {
				t.Fatalf("run %d step %d: a repeat says %d after %d", run, step, again, read)
			}
			exitEdge += random.Int64N(1 << 20)
			if more := uint16(min(0xffff, (exitEdge-acked)>>uploadTestScale)); more != said {
				if next := flow.hear(uint32(acked), more); next <= read && read < said {
					t.Fatalf("run %d step %d: the exit's new window %d says %d after %d", run, step, more, next, read)
				} else {
					allowed = acked + int64(next)<<uploadTestScale
				}
			}
			edge = max(edge, allowed)
		}
	}
}

// Uploads share a lane's room evenly, and one that stopped takes none of it.
func TestUploadsShareTheRoomOfTheirLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		room := newUploadUnitRoom(500)
		flows := []*uploadUnitFlow{}
		for index := range 3 {
			flows = append(flows, newUploadUnitFlow(t, nil, 4, uint32(1000*index)))
		}
		sent := make([]uint32, len(flows))
		// each sends 500 packets and hears of 100, so 400 are on the way
		turn := func(want int64, indexes ...int) {
			t.Helper()
			for _, index := range indexes {
				flows[index].send(room, sent[index], 500)
				sent[index] += 500 * uploadTestSegmentByteCount
			}
			for _, index := range indexes {
				if read := flows[index].hear(sent[index]-400*uploadTestSegmentByteCount, 0xffff); read != uploadUnitWindow(want) {
					t.Fatalf("upload %d of %d may have a window of %d, want %d for %d packets", index, len(indexes), read, uploadUnitWindow(want), want)
				}
			}
		}
		turn(468, 0)
		time.Sleep(2 * uploadActiveTime)
		turn(234, 0, 1)
		time.Sleep(2 * uploadActiveTime)
		turn(156, 0, 1, 2)
		time.Sleep(2 * uploadActiveTime)
		turn(468, 2)
	})
}

// An upload is promised what its lane has room for now: a packet the exit has not
// confirmed yet still takes room, though the app was told that it arrived. It
// keeps half its part whatever else fills the lane.
func TestUploadWindowCountsWhatTheLaneStillHolds(t *testing.T) {
	flow := newUploadUnitFlow(t, nil, 4, 1)
	acked := uint32(0)
	for _, c := range []struct{ used, waiting, want int64 }{
		// alone it may double what it has on the way, where there is room
		{0, 0, 400}, {400, 0, 268}, {380, 40, 248}, {400, 40, 234}, {500, 32, 234}, {0, 0, 400},
	} {
		// 200 packets are on the way, and nothing of the last promise is left
		acked += 700 * uploadTestSegmentByteCount
		room := newUploadLaneRoom(500*uploadUnitPacketByteCount, nil)
		flow.send(room, acked+199*uploadTestSegmentByteCount, 1)
		room.usedByteCount.Store(c.used * uploadUnitPacketByteCount)
		room.waitingByteCount.Store(c.waiting * uploadUnitPacketByteCount)
		if read := flow.hear(acked, 0xffff); read != uploadUnitWindow(c.want) {
			t.Fatalf("with %d packets in the lane and %d before it: window %d, want %d for %d packets", c.used, c.waiting, read, uploadUnitWindow(c.want), c.want)
		}
	}
}

// The memory limit falls and rises in the middle of an upload. What was promised
// stays, and new promises follow the limit.
func TestUploadWindowFollowsTheMemoryLimit(t *testing.T) {
	const retained = uploadTestSegmentByteCount + 52 + uploadPacketRetainedByteCount
	budget := NewTransferMemoryBudget(1032 * retained)
	room := newUploadLaneRoom(mib(64), budget)
	parent := &RemoteUserNatMultiClient{settings: &MultiClientSettings{}}
	flow := newUploadUnitFlow(t, parent, 4, 1)
	// 900 packets are on the way whenever it hears of a new promise
	acked := uint32(2000 * uploadTestSegmentByteCount)
	flow.send(room, acked+899*uploadTestSegmentByteCount, 1)
	if read := flow.hear(acked, 0xffff); read != uploadUnitWindow(1000) {
		t.Fatalf("window %d, want %d", read, uploadUnitWindow(1000))
	}
	budget.SetTotalByteCount(232 * retained)
	acked += 300 * uploadTestSegmentByteCount
	if read := flow.hear(acked, 0xffff); read != uploadUnitWindow(700) {
		t.Fatalf("the promise ends at a window of %d, want %d", read, uploadUnitWindow(700))
	}
	acked += 700 * uploadTestSegmentByteCount
	flow.send(room, acked+899*uploadTestSegmentByteCount, 1)
	if read := flow.hear(acked, 0xffff); read != uploadUnitWindow(200) {
		t.Fatalf("window %d under the lower limit, want %d", read, uploadUnitWindow(200))
	}
	budget.SetTotalByteCount(1032 * retained)
	acked += 200 * uploadTestSegmentByteCount
	flow.send(room, acked+899*uploadTestSegmentByteCount, 1)
	if read := flow.hear(acked, 0xffff); read != uploadUnitWindow(1000) {
		t.Fatalf("window %d after the limit rose, want %d", read, uploadUnitWindow(1000))
	}
}

// The uploads of all exits share what the device lets out, each lane has its own
// room besides, and a connection that goes over to another lane counts there.
func TestUploadsOfSeveralLanesShareWhatTheDeviceLetsOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := &RemoteUserNatMultiClient{settings: &MultiClientSettings{EgressMaxOutstandingByteCount: 512 * packetPoolSize}}
		lanes := []*uploadLaneRoom{newUploadUnitRoom(400), newUploadUnitRoom(400)}
		flows := []*uploadUnitFlow{newUploadUnitFlow(t, parent, 4, 1), newUploadUnitFlow(t, parent, 6, 1)}
		sent := make([]uint32, len(flows))
		turn := func(lane []int, want int64) {
			t.Helper()
			for index, flow := range flows {
				flow.send(lanes[lane[index]], sent[index], 500)
				sent[index] += 500 * uploadTestSegmentByteCount
			}
			for index, flow := range flows {
				if read := flow.hear(sent[index]-400*uploadTestSegmentByteCount, 0xffff); read != uploadUnitWindow(want) {
					t.Fatalf("upload %d on lanes %v: window %d, want %d for %d packets", index, lane, read, uploadUnitWindow(want), want)
				}
			}
			time.Sleep(2 * uploadActiveTime)
		}
		turn([]int{0, 1}, 240)
		turn([]int{0, 0}, 184)
		turn([]int{1, 0}, 240)
	})
}

// A connection that sent much in small packets may still send some full ones, and
// one that has little on the way takes no part from an upload.
func TestUploadWindowOfAConnectionWithSmallPackets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		room := newUploadUnitRoom(40)
		small, upload := newUploadUnitFlow(t, nil, 4, 1), newUploadUnitFlow(t, nil, 4, 1)
		small.sendPackets(room, 0, 2000, 50)
		if read := small.hear(2000*50, 0xffff); read != uploadStateByteCount>>uploadTestScale {
			t.Errorf("a connection with small packets has a window of %d, want %d", read, uploadStateByteCount>>uploadTestScale)
		}
		time.Sleep(2 * uploadActiveTime)
		upload.send(room, 0, 100)
		small.sendPackets(room, 2000*50, uploadMinPacketCount-1, 50)
		if uploads := room.uploads.active(time.Now()); uploads != 1 {
			t.Errorf("%d uploads beside a small request, want 1", uploads)
		}
		small.sendPackets(room, (2000+uploadMinPacketCount-1)*50, 1, 50)
		if uploads := room.uploads.active(time.Now()); uploads != 2 {
			t.Errorf("%d uploads, want 2", uploads)
		}
	})
}

// Nothing but a TCP packet of a connection that both ends scaled is touched, and
// touching one takes no memory.
func TestUploadWindowLeavesOtherPacketsAsTheyAre(t *testing.T) {
	flow := newUploadUnitFlow(t, nil, 4, 1000)
	if read := flow.hear(0, 0xffff); read != uploadStartWindowByteCount>>uploadTestScale {
		t.Errorf("a connection starts with a window of %d", read)
	}
	if read := flow.hear(0, 100); read != 100 {
		t.Errorf("the exit's small window becomes %d", read)
	}
	back := &IpPath{Version: 4, SourceIp: flow.path.DestinationIp, DestinationIp: flow.path.SourceIp, SourcePort: 443, DestinationPort: 40000}
	unchanged := func(name string, packet []byte) {
		t.Helper()
		path, err := ParseIpPath(packet)
		if err != nil {
			t.Fatal(err)
		}
		before := string(packet)
		flow.update.limitUpload(flow.client, tcpControlFromIpPath(path), packet)
		if before != string(packet) {
			t.Errorf("%s was changed", name)
		}
	}
	back.Protocol = IpProtocolTcp
	unchanged("the answer to a SYN", downloadStartTestPacket(back, 6, 1000, 0xffff, tcpFlagSyn|tcpFlagAck, uploadTestScale, nil))
	unchanged("a reset", downloadStartTestPacket(back, 7, 1000, 0xffff, tcpFlagRst|tcpFlagAck, -1, nil))
	unchanged("a packet without an acknowledgement", downloadStartTestPacket(back, 7, 1000, 0xffff, 0, -1, nil))
	udp := *back
	udp.Protocol = IpProtocolUdp
	unchanged("a datagram", ipOosUdpPacket(&udp, make([]byte, 100)))
	ack := downloadStartTestPacket(back, 7, 1000, 0xffff, tcpFlagAck, -1, nil)
	for name, change := range map[string]func(){
		"without the exit's SYN":     func() { flow.update.sequenceRecovery.peerSeen = false },
		"without a scale":            func() { flow.update.sequenceRecovery.windowScaleEnabled = false },
		"from an exit it moved from": func() { flow.update.sequenceRecovery.client = &multiClientChannel{} },
	} {
		recovery := flow.update.sequenceRecovery
		change()
		unchanged("an acknowledgement "+name, append([]byte(nil), ack...))
		flow.update.sequenceRecovery = recovery
	}
	flow.send(newUploadUnitRoom(500), 0, 64)
	path, err := ParseIpPath(ack)
	if err != nil {
		t.Fatal(err)
	}
	acked := uint32(0)
	if allocations := testing.AllocsPerRun(1000, func() {
		acked += uploadTestSegmentByteCount
		path.AckSequenceNumber = 1000 + acked
		flow.update.limitUpload(flow.client, tcpControlFromIpPath(path), ack)
	}); allocations != 0 {
		t.Errorf("%v allocations for a packet", allocations)
	}
}

// Several uploads share the lane and what the device lets out at once.
func TestUploadsBesideEachOtherKeepGoing(t *testing.T) {
	for _, uploads := range []int{2, 4, 8, 16} {
		runUploadTest(t, uploadTestOptions{version: 4, uploads: uploads, batches: true, byteCount: (12 << 20) / uploads, bitRate: 100e6, oneWay: 50 * time.Millisecond,
			windowByte: mib(2) / 3, gate: 512 * packetPoolSize, limit: 5 * time.Minute}).check(t, 4*time.Second)
	}
}

// Many messages may wait for a lane, as on a computer. A lane whose window is full
// takes none of them, so an app is promised the window alone.
func TestUploadKeepsGoingAtALaneWithManyPlaces(t *testing.T) {
	runUploadTest(t, uploadTestOptions{version: 4, uploads: 1, batches: true, byteCount: 24 << 20, bitRate: 300e6, oneWay: 25 * time.Millisecond,
		windowByte: mib(2), places: 256, limit: 5 * time.Minute}).check(t, 3*time.Second)
}

// A connection that downloads while it uploads: the acknowledgements of the upload
// come with the download's data.
func TestUploadKeepsGoingBesideADownloadOnItsConnection(t *testing.T) {
	runUploadTest(t, uploadTestOptions{version: 4, uploads: 1, batches: true, byteCount: 3 << 20, downloadByteCount: 3 << 20, bitRate: 100e6, oneWay: 50 * time.Millisecond,
		windowByte: mib(2) / 3, gate: 512 * packetPoolSize, limit: 5 * time.Minute}).check(t, 3*time.Second)
}

// The memory for unconfirmed messages falls in the middle of the upload to less
// than what is on the way.
func TestUploadKeepsGoingWhenTheMemoryLimitFalls(t *testing.T) {
	runUploadTest(t, uploadTestOptions{version: 4, uploads: 1, batches: true, byteCount: 3 << 20, bitRate: 100e6, oneWay: 50 * time.Millisecond,
		windowByte: mib(2) / 3, gate: 512 * packetPoolSize, limit: 5 * time.Minute,
		half: func(budget *TransferMemoryBudget) { budget.SetTotalByteCount(kib(700)) }}).check(t, 4*time.Second)
}

// Connections that send a small request each second take no part of an upload's
// room, though each has sent much in all.
func TestUploadKeepsItsRoomBesideSmallRequests(t *testing.T) {
	result := runUploadTest(t, uploadTestOptions{version: 4, uploads: 11, batches: true, bitRate: 100e6, oneWay: 50 * time.Millisecond,
		windowByte: mib(2) / 3, gate: 512 * packetPoolSize, limit: 5 * time.Minute,
		pieces: func(index int) (pieces []uploadTestPiece) {
			if index == 0 {
				return []uploadTestPiece{{byteCount: 1000}, {after: 3 * time.Second, byteCount: 3 << 20}}
			}
			pieces = []uploadTestPiece{{byteCount: 32 << 10}}
			for second := 1; second < 8; second++ {
				pieces = append(pieces, uploadTestPiece{after: time.Duration(second)*time.Second + time.Duration(index)*50*time.Millisecond, byteCount: 1000})
			}
			return
		}})
	result.check(t, 9*time.Second)
	if took := result.took[0] - 3*time.Second; 2*time.Second < took {
		t.Errorf("the upload took %v", took)
	}
}

// What an acknowledgement of an upload costs on its way to the app, with every
// room to look at, and one that acknowledges nothing new, as each packet of a
// download does.
func BenchmarkUploadWindow(b *testing.B) {
	for _, step := range []uint32{uploadTestSegmentByteCount, 0} {
		b.Run(fmt.Sprintf("acknowledges %d", step), func(b *testing.B) {
			budget := NewTransferMemoryBudgetWithParent(mib(2), NewTransferMemoryBudget(mib(8)))
			parent := &RemoteUserNatMultiClient{settings: &MultiClientSettings{EgressMaxOutstandingByteCount: 512 * packetPoolSize}}
			flow := newUploadUnitFlow(nil, parent, 4, 1)
			flow.send(newUploadLaneRoom(mib(2)/3, budget), 0, 64)
			back := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: flow.path.DestinationIp, DestinationIp: flow.path.SourceIp, SourcePort: 443, DestinationPort: 40000}
			packet := downloadStartTestPacket(back, 7, 1, 0xffff, tcpFlagAck, -1, nil)
			path, err := ParseIpPath(packet)
			if err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				path.AckSequenceNumber += step
				flow.update.limitUpload(flow.client, tcpControlFromIpPath(path), packet)
			}
		})
	}
}
