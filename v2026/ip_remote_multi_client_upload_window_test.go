package connect

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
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
	// how long it waits for an answer (RFC 6298, a second at least), and the segment
	// whose round trip it measures; zero is none
	wait       time.Duration
	roundTrip  time.Duration
	variance   time.Duration
	measured   uint32
	measuredAt time.Time
	send       func(packet []byte)
	// how much of a download on the same connection has arrived
	downloaded int
	// the end of what was sent, when the last segment left, and how many were sent again
	sent   uint32
	sentAt time.Time
	again  int
	// how often no answer came in time
	timeouts int
	// when the latest answer for new data came, or when the app had more to send after a
	// pause, and the longest that the next answer took
	answeredAt time.Time
	standstill time.Duration
}

func (self *uploadTestSender) segment(sequence uint32) {
	size := min(uploadTestSegmentByteCount, self.end-sequence)
	if int32(sequence-self.sent) < 0 {
		// the answer may be to the first one
		self.again++
		self.measured = 0
	} else {
		self.sent = sequence + size
		if self.measured == 0 {
			self.measured, self.measuredAt = self.sent, time.Now()
		}
	}
	self.sentAt = time.Now()
	self.send(downloadStartTestPacket(self.path, sequence, self.received, 0xffff, tcpFlagAck, -1, make([]byte, size)))
}

// The app has more to send. After a silence of more than the wait for an answer its tcp
// starts small again (RFC 5681, 4.1).
func (self *uploadTestSender) add(byteCount int) {
	if self.una == self.next && max(self.wait, time.Second) < time.Since(self.sentAt) {
		self.window = min(self.window, 10*uploadTestSegmentByteCount)
	}
	if self.una == self.end {
		self.answeredAt = time.Now()
	}
	self.end += uint32(byteCount)
	self.rearm()
	self.fill()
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

// Starts the wait for the next answer again.
func (self *uploadTestSender) rearm() {
	self.timeout.Reset(max(self.wait, time.Second))
}

// Takes the round trip that an answer up to ack ends, if any.
func (self *uploadTestSender) measure(ack uint32) {
	if self.measured == 0 || int32(ack-self.measured) < 0 {
		return
	}
	sample := time.Since(self.measuredAt)
	if self.measured = 0; self.roundTrip == 0 {
		self.roundTrip, self.variance = sample, sample/2
	} else {
		self.variance += ((self.roundTrip - sample).Abs() - self.variance) / 4
		self.roundTrip += (sample - self.roundTrip) / 8
	}
	self.wait = self.roundTrip + 4*self.variance
}

// The end sent nothing new for that long.
func (self *uploadTestSender) expire() {
	if self.una == self.end || !self.opened {
		return
	}
	self.threshold = max(float64(self.next-self.una)/2, 2*uploadTestSegmentByteCount)
	self.window, self.next, self.repairing, self.repeats = uploadTestSegmentByteCount, self.una, false, 0
	self.wait = min(2*max(self.wait, time.Second), time.Minute)
	self.timeouts++
	self.rearm()
	self.fill()
}

func (self *uploadTestSender) hear(path *IpPath, payloadByteCount int) {
	window := uint32(path.TcpWindowSize) << self.scale
	ack := path.AckSequenceNumber
	switch news := int32(ack - self.una); {
	case 0 < news:
		self.standstill = max(self.standstill, time.Since(self.answeredAt))
		self.answeredAt = time.Now()
		self.una, self.repeats = ack, 0
		if int32(self.next-ack) < 0 {
			self.next = ack
		}
		self.measure(ack)
		self.rearm()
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

// the ports of another app's call, and of a third app's stream of datagrams
const (
	uploadTestCallPort   = 45000
	uploadTestStreamPort = 46000
)

type uploadTestOptions struct {
	version int
	uploads int
	// deliver in batches, as to a tunnel
	batches bool
	// when the apps begin to send packet by packet, as small acknowledgements make them;
	// until then, and always when it is zero, up to 32 packets come at once
	apart      time.Duration
	byteCount  int
	bitRate    float64
	oneWay     time.Duration
	laneCount  int
	gate       ByteCount
	windowByte ByteCount
	limit      time.Duration
	// the shared lane keeps the connections apart, as over h3
	isolation bool
	// how many messages wait for a lane; zero is as few as on a phone
	places int
	// SendBufferSettings.WindowLatencyBudget of the phone
	latencyBudget time.Duration
	// nil is byteCount at once
	pieces func(index int) []uploadTestPiece
	// what each connection downloads while it uploads
	downloadByteCount int
	// called with the phone's memory for unconfirmed messages, once half of an
	// upload has arrived
	half func(budget *TransferMemoryBudget)
	// how often another app sends a datagram of 1000 bytes; zero is never
	datagramEvery time.Duration
	// how often a third app sends one, never when zero
	streamEvery time.Duration
	// how long the line to the exit stands after standsAt
	standsAt, stands time.Duration
	// the phone's memory for unconfirmed messages, zero for the default
	memory ByteCount
}

type uploadTestResult struct {
	took []time.Duration
	// the longest that a piece was on its way
	slowest []time.Duration
	// how often the window of the first upload's lane fell by a quarter or more
	falls int
	// the most that waited for that lane in each uploadTestWaitTime
	waited []int64
	// how many packets an app sent again because the device had no room, and how often
	// it waited for an answer in vain
	again    int
	timeouts int
	// the longest that an upload got no answer for new data
	standstill time.Duration
	// the packets, and of these the datagrams, that the device's packet gate stopped,
	// before any lane saw them
	stopped          int
	stoppedDatagrams int
	// the packets of the apps' connections that a lane had no room for
	uploadRefused int
	// the same for each app
	refusedOf []int
	// the other app's datagrams, those the device had no room for, and of these the
	// ones after the first second
	datagrams   int
	refused     int
	refusedLate int
	// the third app's, and those the device had no room for
	streamed      int
	streamRefused int
	// of each, those that arrived after a later one
	datagramsPassed int
	streamedPassed  int
}

// Uploads through the real device client, Transfer, provider and NAT, over one
// line, in virtual time. The device refuses what it has no room for, as it does
// for the packets of a tunnel.
func runUploadTest(t *testing.T, options uploadTestOptions) (result uploadTestResult) {
	t.Helper()
	if options.pieces == nil {
		options.pieces = func(int) []uploadTestPiece { return []uploadTestPiece{{byteCount: options.byteCount}} }
	}
	result.refusedOf = make([]int, options.uploads)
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
			settings.SendBufferSettings.WindowLatencyBudget = options.latencyBudget
			return NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		}
		if options.places == 0 {
			options.places = 16
		}
		phone, exit := newClient(options.places, mib(32), options.windowByte), newClient(256, mib(128), mib(8))
		phone.ContractManager().AddNoContractPeer(exit.ClientId())
		exit.ContractManager().AddNoContractPeer(phone.ClientId())
		if 0 < options.memory {
			phone.settings.SendBufferSettings.ResendQueueBudget.SetTotalByteCount(options.memory)
		}

		// one line per direction: each message leaves at the line's rate and
		// arrives oneWay later
		routes, began := []Route{}, time.Now()
		link := func(in Route, h1 *uploadTestH1) (Route, Route) {
			out := make(Route, 32)
			if h1 != nil {
				in = h1.ordinary
				routes = append(routes, h1.queues()...)
			}
			type arrival struct {
				message []byte
				at      time.Time
			}
			line := make(chan arrival, 1<<14)
			routes = append(routes, in, out)
			workers.Go(func() {
				defer close(line)
				send := func(message []byte) {
					if now := time.Since(began); h1 != nil && options.standsAt <= now && now < options.standsAt+options.stands {
						time.Sleep(options.standsAt + options.stands - now)
					}
					time.Sleep(time.Duration(float64(8*len(message)) / options.bitRate * float64(time.Second)))
					line <- arrival{message, time.Now().Add(options.oneWay)}
				}
				if h1 != nil {
					h1.run(ctx, send)
					return
				}
				for {
					select {
					case message := <-in:
						send(message)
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
		var h1 *uploadTestH1
		carrier := TransferCarrierProperties{Unreliable: true, UnreliableFlowIsolation: true, UnreliableFlowReserve: true}
		if !options.isolation {
			h1 = newUploadTestH1()
			carrier = h1.properties()
		}
		upIn, upOut := link(make(Route, platformH3MemoryQueueCount), h1)
		downIn, downOut := link(make(Route, 32), nil)
		phone.RouteManager().UpdateTransportWithProperties(&lanePacingTestTransport{transportId: NewId()}, []Route{upIn}, carrier)
		exit.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{upOut})
		exit.RouteManager().UpdateTransport(&lanePacingTestTransport{transportId: NewId()}, []Route{downIn})
		phone.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{downOut})

		// the servers read all of an upload, and the app all of its download
		type ended struct {
			index   int
			at      time.Time
			slowest time.Duration
		}
		var begin, closed time.Time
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
				total, pieces := 0, options.pieces(port-8000)
				for _, piece := range pieces {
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
					var slowest time.Duration
					for received, due := 0, pieces[0].byteCount; ; {
						n, err := origin.Read(buffer)
						if received < total/2 && total/2 <= received+n {
							half <- struct{}{}
						}
						for received += n; 0 < len(pieces) && due <= received; {
							slowest = max(slowest, time.Since(begin.Add(pieces[0].after)))
							if pieces = pieces[1:]; 0 < len(pieces) {
								due += pieces[0].byteCount
							} else {
								ends <- ended{port - 8000, time.Now(), slowest}
							}
						}
						if err != nil {
							return
						}
					}
				})
				return local, nil
			},
		}
		natSettings.UdpBufferSettings.DialContextSettings = &DialContextSettings{
			DialContext: func(_ context.Context, _ string, address string) (net.Conn, error) {
				local, origin := net.Pipe()
				workers.Go(func() {
					defer origin.Close()
					stop := context.AfterFunc(ctx, func() { origin.Close() })
					defer stop()
					buffer := make([]byte, 64*1024)
					passed := &result.datagramsPassed
					if strings.HasSuffix(address, fmt.Sprint(":", uploadTestStreamPort)) {
						passed = &result.streamedPassed
					}
					for last := uint64(0); ; {
						n, err := origin.Read(buffer)
						if err != nil {
							return
						}
						if number := binary.BigEndian.Uint64(buffer[n-8:]); number < last {
							*passed++
						} else {
							last = number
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
				if ctx.Err() != nil {
					t.Logf("connection %d was reset %v after the device was closed", path.DestinationPort, time.Since(closed))
					return
				}
				t.Errorf("connection %d was reset after %v, with %d of %d bytes downloaded", path.DestinationPort, time.Since(begin), sender.downloaded, options.downloadByteCount)
			case path.Syn && !sender.opened:
				sender.opened, sender.scale = true, path.TcpWindowScale
				sender.answeredAt = time.Now()
				sender.received, sender.allowed = path.SequenceNumber+1, uint32(path.TcpWindowSize)
				sender.rearm()
				sender.fill()
				close(opened[path.DestinationPort])
			case !path.Syn:
				next := sender.next
				if 0 < len(payload) && path.SequenceNumber == sender.received {
					sender.received += uint32(len(payload))
					if sender.downloaded += len(payload); sender.downloaded == options.downloadByteCount {
						ends <- ended{path.DestinationPort - 44000, time.Now(), 0}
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
				burst := 32
				if options.apart != 0 {
					if options.apart <= time.Since(begin) {
						burst = 1
					} else {
						// all that the apps send at this moment, however the goroutines run
						time.Sleep(time.Microsecond)
					}
				}
				for more := true; more && len(batch) < burst; {
					select {
					case packet := <-tunnel:
						batch = append(batch, MessagePoolCopy(packet))
					default:
						more = false
					}
				}
				// the port of a datagram, zero of anything else, and the app of a
				// tcp packet, both read before the send takes the packets
				datagrams, apps, within := []int{}, []int{}, batch[:0]
				for _, packet := range batch {
					port, app := 0, -1
					if path, err := ParseIpPath(packet); err == nil {
						if path.Protocol == IpProtocolUdp {
							port = path.SourcePort
						} else {
							app = path.SourcePort - 44000
						}
					}
					// the device lets so much out at once and no more (sdk
					// mobile_packet_pressure.go)
					if MessagePoolMarkDeviceTunEgress(packet); 0 < options.gate && options.gate < MessagePoolDeviceTunEgressOutstandingByteCount() {
						if result.stopped++; port != 0 {
							result.stoppedDatagrams++
						}
						MessagePoolReturn(packet)
						continue
					}
					datagrams, apps, within = append(datagrams, port), append(apps, app), append(within, packet)
				}
				accepted := make([]bool, len(within))
				parent.SendNativePacketBatchWithResults(source, protocol.ProvideMode_Network, within, 5*time.Second, accepted)
				for index, port := range datagrams {
					if port == uploadTestStreamPort {
						if result.streamed++; !accepted[index] {
							result.streamRefused++
						}
					} else if port == 0 {
						if !accepted[index] {
							result.uploadRefused++
							if app := apps[index]; 0 <= app {
								result.refusedOf[app]++
							}
						}
					} else {
						result.datagrams++
						if !accepted[index] {
							result.refused++
							if time.Second < time.Since(begin) {
								result.refusedLate++
							}
						}
					}
				}
			}
		})

		begin = time.Now()
		for port, every := range map[int]time.Duration{uploadTestCallPort: options.datagramEvery, uploadTestStreamPort: options.streamEvery} {
			if every == 0 {
				continue
			}
			path := &IpPath{Version: 4, Protocol: IpProtocolUdp, SourcePort: port, DestinationPort: port,
				SourceIp: net.IPv4(192, 0, 2, 91), DestinationIp: net.IPv4(198, 51, 100, 93)}
			update, _, _ := parent.sendUpdate(path, flowPin{})
			update.client.Store(selected)
			parent.bindClientFlow(update, selected)
			number := uint64(0)
			payload := func() []byte {
				payload := make([]byte, 1000)
				number++
				binary.BigEndian.PutUint64(payload[len(payload)-8:], number)
				return payload
			}
			workers.Go(func() {
				for {
					select {
					case <-time.After(every):
						send(ipOosUdpPacket(path, payload()))
					case <-ctx.Done():
						return
					}
				}
			})
		}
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
			if index == 0 {
				var path *pathLatencyState
				if 0 < options.latencyBudget {
					path = phone.pathLatency(exit.ClientId())
				}
				workers.Go(func() {
					result.falls, result.waited = uploadTestWindowFalls(ctx, phone, update, path, ByteCount(options.bitRate/8))
				})
			}
			send(syn)
			workers.Go(func() {
				for _, piece := range pieces[1:] {
					select {
					case <-time.After(time.Until(begin.Add(piece.after))):
					case <-ctx.Done():
						return
					}
					lock.Lock()
					sender.add(piece.byteCount)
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
		result.took, result.slowest = make([]time.Duration, options.uploads), make([]time.Duration, options.uploads)
		waiting := options.uploads
		if 0 < options.downloadByteCount {
			waiting *= 2
		}
		for limit := time.After(options.limit); 0 < waiting; waiting-- {
			select {
			case end := <-ends:
				result.took[end.index] = end.at.Sub(begin)
				result.slowest[end.index] = max(result.slowest[end.index], end.slowest)
			case <-limit:
				t.Errorf("%d transfers did not end", waiting)
				waiting = 1
			}
		}

		lock.Lock()
		closed = time.Now()
		cancel()
		for _, sender := range senders {
			sender.timeout.Stop()
			result.again += sender.again
			result.timeouts += sender.timeouts
			result.standstill = max(result.standstill, sender.standstill)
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

// The window of the lane with this room, or zero when it has ended.
func uploadTestLaneWindow(phone *Client, room *uploadLaneRoom) ByteCount {
	phone.sendBuffer.mutex.Lock()
	defer phone.sendBuffer.mutex.Unlock()
	for _, sequence := range phone.sendBuffer.sendSequences {
		if sequence.uploadRoom == room {
			return sequence.sendWindowSnapshot(time.Now()).Window
		}
	}
	return 0
}

const uploadTestWaitTime = 10 * time.Second

// Counts how often the window of the lane that carries the connection falls by a
// quarter or more at once, until ctx ends, and takes the most that waits for that lane.
// With a path, the lane has to measure it again every pathRoundTripProbeInterval, as
// after that time without a sample near the minimum: how full the line is doesn't
// decide it.
func uploadTestWindowFalls(ctx context.Context, phone *Client, update *multiClientChannelUpdate, path *pathLatencyState, byteRate ByteCount) (falls int, waited []int64) {
	begin, last, due := time.Now(), int64(0), time.Now().Add(pathRoundTripProbeInterval)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Millisecond):
		}
		update.stateLock.Lock()
		upload := update.upload
		update.stateLock.Unlock()
		if upload == nil || upload.room == nil {
			continue
		}
		for len(waited) <= int(time.Since(begin)/uploadTestWaitTime) {
			waited = append(waited, 0)
		}
		waited[len(waited)-1] = max(waited[len(waited)-1], upload.room.waitingByteCount.Load())
		window := uploadTestLaneWindow(phone, upload.room)
		if window < last*3/4 {
			falls++
			due = time.Now().Add(pathRoundTripProbeInterval)
		}
		last = window
		if now := time.Now(); path != nil && !now.Before(due) {
			// what the lane sets when it measures its path (boundWindowByLatency)
			path.stateLock.Lock()
			path.deliveryByteRate, path.deliveryObservedAt = byteRate, now
			path.probeUntil, path.nearMinimumAt = now.Add(pathRoundTripProbeDuration), now
			path.stateLock.Unlock()
		}
	}
}

func uploadTestSetGate(settings *MultiClientSettings, byteCount ByteCount) {
	settings.EgressMaxOutstandingByteCount = byteCount
}

func (self uploadTestResult) check(t *testing.T, limit time.Duration) {
	t.Helper()
	t.Logf("the uploads took %v, %d packets sent again, %d stopped by the packet gate", self.took, self.again, self.stopped)
	for index, took := range self.took {
		if limit < took {
			t.Errorf("upload %d took %v, want at most %v", index, took, limit)
		}
	}
	if self.again != 0 {
		t.Errorf("the device had no room for %d packets", self.again)
	}
}

// Uploads that share a slow line: none of them stands still, and the device refuses at
// most so many of their packets. How long they take and how much they send again is only
// logged: after a few refused packets an upload may end late, or send again what has
// arrived.
func (self uploadTestResult) checkOnASlowLine(t *testing.T, limit int) {
	t.Helper()
	refused := self.uploadRefused + self.stopped
	t.Logf("the uploads took %v, the longest standstill %v, no room for %d packets, %d sent again", self.took, self.standstill, refused, self.again)
	// well above the pauses that uploads take while they send packets again
	if limit := 3 * time.Second; limit < self.standstill {
		t.Errorf("an upload stood still for %v, want at most %v", self.standstill, limit)
	}
	if limit < refused {
		t.Errorf("the device had no room for %d packets, want at most %d", refused, limit)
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

// A lane that has so many packets unconfirmed, while so many wait for it.
func newUploadUnitRoom(usedPacketCount int64, waitingPacketCount int64) *uploadLaneRoom {
	room := &uploadLaneRoom{}
	room.usedByteCount.Store(usedPacketCount * uploadUnitPacketByteCount)
	room.waitingByteCount.Store(waitingPacketCount * uploadUnitPacketByteCount)
	return room
}

// The window that lets an app have count packets on the way.
func uploadUnitWindow(count int64) uint16 {
	return uint16((count*uploadTestSegmentByteCount + 1<<uploadTestScale - 1) >> uploadTestScale)
}

// Whatever the exit says and however the lane's room changes, the app is never
// offered more than the exit offers or an edge two units of its window below the last one,
// a repeat says the same, and a new window of the exit is never taken for a repeat.
func TestUploadWindowOnlyEverLowersTheExitsWindow(t *testing.T) {
	random := rand.New(rand.NewPCG(5, 6))
	for run := range 20 {
		flow := newUploadUnitFlow(t, nil, 4+2*(run%2), random.Uint32())
		room := newUploadUnitRoom(0, 0)
		flow.send(room, 0, 16)
		acked, edge, sent := int64(0), int64(uploadStartWindowByteCount), int64(16*uploadTestSegmentByteCount)
		exitEdge := int64(0)
		for step := range 200 {
			room.usedByteCount.Store(random.Int64N(1000 * uploadUnitPacketByteCount))
			room.waitingByteCount.Store(random.Int64N(2000 * uploadUnitPacketByteCount))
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
			case allowed <= edge-2<<uploadTestScale && read != said:
				t.Fatalf("run %d step %d: the edge moves back from %d to %d", run, step, edge, allowed)
			case before < acked && read != said && int64(read)<<uploadTestScale < uploadMinPacketCount*uploadTestSegmentByteCount:
				t.Fatalf("run %d step %d: %d bytes allowed", run, step, int64(read)<<uploadTestScale)
			}
			room.waitingByteCount.Store(0)
			if again := flow.hear(uint32(acked), said); again != read {
				t.Fatalf("run %d step %d: a repeat says %d after %d", run, step, again, read)
			}
			exitEdge += random.Int64N(1 << 20)
			if more := uint16(min(0xffff, (exitEdge-acked)>>uploadTestScale)); more != said {
				if next := flow.hear(uint32(acked), more); next == read && read < said {
					t.Fatalf("run %d step %d: the exit's new window %d says %d after %d", run, step, more, next, read)
				} else {
					allowed = acked + int64(next)<<uploadTestScale
				}
			}
			edge = max(edge, allowed)
		}
	}
}

// The exit acknowledges many packets while the lane has confirmed none of them, so the
// upload is promised nothing new. A window tells that only in whole units, and the edge
// that the app reads stays where it is to within one, however many acknowledgements come.
// Before, each moved it on by a part of a unit, past what the memory has room for. New
// windows of the exit for the same number move it on by no more than another unit, and
// no two in a row look the same.
func TestUploadWindowStaysWhereItIsWithoutNewRoom(t *testing.T) {
	for _, scale := range []uint8{0, uploadTestScale, 9, 10, 14} {
		room := newUploadUnitRoom(1000, 2000)
		flow := newUploadUnitFlow(t, nil, 4, 1)
		flow.update.sequenceRecovery.peerWindowScale = scale
		flow.send(room, 0, 1000)
		const end = 1000 * uploadTestSegmentByteCount
		// down to the few packets that an upload may always send
		acked := uint32(0)
		for acked < (1000-uploadMinPacketCount)*uploadTestSegmentByteCount {
			acked += uploadTestSegmentByteCount
			told := acked + uint32(flow.hear(acked, 0xffff))<<scale
			if want := min(uint32(end), acked+0xffff<<scale); told < want || want+1<<scale <= told {
				t.Errorf("scale %d: after %d packets the app may send up to %d, want %d and less than a unit more", scale, acked/uploadTestSegmentByteCount, told, want)
				break
			}
			if edge := flow.update.upload.edge; edge < told || told+1<<scale <= edge-flow.base {
				t.Errorf("scale %d: the lane takes data up to %d, and the app was told %d", scale, edge-flow.base, told)
				break
			}
		}
		last := flow.hear(acked, 0xffff)
		for said := uint16(0xffff - 1); 0xffff-100 < said; said-- {
			window := flow.hear(acked, said)
			if told := acked + uint32(window)<<scale; window == last || end+2<<scale <= told {
				t.Errorf("scale %d: for a new window the app may send up to %d, want less than two units after %d, and it reads %d after %d", scale, told, end, window, last)
				break
			}
			if again := flow.hear(acked, said); again != window {
				t.Errorf("scale %d: a repeat says %d after %d", scale, again, window)
			}
			last = window
		}
	}
}

// Uploads share evenly what may wait for their lane beside what it has unconfirmed, and
// one that stopped takes none of it.
func TestUploadsShareTheRoomOfTheirLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		room := newUploadUnitRoom(400, 0)
		flows := []*uploadUnitFlow{}
		for index := range 3 {
			flows = append(flows, newUploadUnitFlow(t, nil, 4, uint32(1000*index)))
		}
		sent := make([]uint32, len(flows))
		// each sends 1000 packets and hears of 100, so 900 are on the way
		turn := func(want int64, indexes ...int) {
			t.Helper()
			for _, index := range indexes {
				flows[index].send(room, sent[index], 1000)
				sent[index] += 1000 * uploadTestSegmentByteCount
			}
			for _, index := range indexes {
				if read := flows[index].hear(sent[index]-900*uploadTestSegmentByteCount, 0xffff); read != uploadUnitWindow(want) {
					t.Fatalf("upload %d of %d may have a window of %d, want %d for %d packets", index, len(indexes), read, uploadUnitWindow(want), want)
				}
			}
		}
		turn(832, 0)
		time.Sleep(2 * uploadActiveTime)
		turn(416, 0, 1)
		time.Sleep(2 * uploadActiveTime)
		turn(277, 0, 1, 2)
		time.Sleep(2 * uploadActiveTime)
		turn(832, 2)
	})
}

// An upload that pauses may send a quarter of its part more, whether it had filled its
// part or was still growing, when two others have stopped not long before. Otherwise it
// may use all of its part, but not right after another one has begun. Lanes don't matter
// here: the uploads of all count.
func TestUploadThatPausesIsPromisedLittleWhenOthersHaveStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := &RemoteUserNatMultiClient{settings: &MultiClientSettings{EgressMaxOutstandingByteCount: 500 * packetPoolSize}}
		flows, sent := []*uploadUnitFlow{}, make([]uint32, 4)
		for range sent {
			flows = append(flows, newUploadUnitFlow(t, parent, 4, 1))
		}
		// An upload sends count packets at once and hears of 64 at a time, whose bytes a
		// window tells exactly, until all have arrived. Then it may send want more.
		uploads := func(index int, count int, want int64) {
			t.Helper()
			// it has more unconfirmed than the device lets out
			room := newUploadUnitRoom(1000, 0)
			for range count / 16 {
				flows[index].send(room, sent[index], 16)
				sent[index] += 16 * uploadTestSegmentByteCount
			}
			read := uint16(0)
			for left := count - 64; 0 <= left; left -= 64 {
				read = flows[index].hear(sent[index]-uint32(left*uploadTestSegmentByteCount), 0xffff)
			}
			if read != uploadUnitWindow(want) {
				t.Errorf("%v: upload %d sent %d packets and may send a window of %d now, want %d for %d packets", time.Since(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)), index, count, read, uploadUnitWindow(want), want)
			}
		}
		uploads(0, 448, 468)
		time.Sleep(12 * uploadActiveTime)
		uploads(1, 448, 117)
		time.Sleep(12 * uploadActiveTime)
		uploads(2, 192, 117)
		time.Sleep(12 * uploadActiveTime)
		uploads(1, 64, 117)
		// the others have sent nothing for long enough
		time.Sleep((uploadLeavePeriodCount - 12) * uploadActiveTime)
		uploads(1, 448, 468)
		time.Sleep(uploadLeavePeriodCount * uploadActiveTime)
		// two that both go on may use all of a part each, once the first has used what it
		// was promised while the other paused
		uploads(1, 448, 468)
		uploads(2, 192, 58)
		time.Sleep(2 * uploadActiveTime)
		uploads(1, 192, 468)
		uploads(2, 192, 234)
		uploads(1, 192, 468-192)
		for range 3 {
			time.Sleep(uploadActiveTime)
			uploads(1, 192, 234)
			uploads(2, 192, 234)
		}
		// one that has stopped changes nothing, two do
		time.Sleep(12 * uploadActiveTime)
		uploads(1, 192, 468)
		time.Sleep(12 * uploadActiveTime)
		uploads(3, 192, 117)
		time.Sleep(2 * uploadActiveTime)
		uploads(3, 64, 117)
	})
}

// A phone sets its clock back or ahead while apps upload. Uploads that send one after the
// other still count one by one, and one that sent long ago no more. One that sent nothing
// doesn't count, also at the very start.
func TestUploadsCountTheSameWhenTheClockIsSet(t *testing.T) {
	for _, back := range []time.Duration{0, time.Hour, 24 * time.Hour, -time.Hour} {
		clock, uploads := newTestHostClock(t), uploadCount{}
		counted := make([]int64, 9)
		for index := range counted {
			if index == 1 {
				clock.setBack(back)
			}
			clock.awake(5 * uploadActiveTime)
			now := clock.Now()
			uploads.add(&counted[index], now)
			if active := uploads.active(now); active != 1 {
				t.Errorf("set back by %v: %d uploads count after upload %d, want 1", back, active, index)
			}
			if 0 < index && uploads.counts(counted[index-1], now) {
				t.Errorf("set back by %v: upload %d still counts", back, index-1)
			}
		}
		clock.awake(uploadLeavePeriodCount * uploadActiveTime)
		uploads.add(&counted[8], clock.Now())
		if now := clock.Now(); !uploads.complete(counted[8], now) || uploads.complete(counted[7], now) {
			t.Errorf("set back by %v: an upload that stopped still counts, or the one that goes on doesn't", back)
		}
	}
	uploads, counted, now := uploadCount{}, int64(0), time.Now()
	if uploads.counts(counted, now) || uploads.complete(counted, now) {
		t.Error("a connection that sent nothing counts")
	}
	if uploads.add(&counted, now); !uploads.counts(counted, now) || !uploads.complete(counted, now) {
		t.Error("the first upload doesn't count")
	}
}

// No more may wait for a lane than it has unconfirmed, and a few packets beside, which the
// uploads of all lanes divide, whether they come one by one or many in a message. Where more
// waits already, what the app has on the way is all.
func TestUploadWindowCountsWhatMayWait(t *testing.T) {
	for _, c := range []struct {
		messagePackets, used, waiting int64
		// on the way, and whether an upload on another lane shares the packets beside
		sent    int64
		beside  bool
		want    int64
		comment string
	}{
		{1, 0, 0, 1000, false, 32, "one packet per message"},
		{20, 0, 0, 1000, false, 32, "large messages"},
		{1, 100, 0, 1000, false, 232, "100 packets unconfirmed"},
		{20, 100, 0, 1000, false, 232, "100 packets unconfirmed, large messages"},
		{2, 0, 0, 1000, true, 16, "half of the packets beside"},
		{2, 100, 0, 1000, true, 216, "half of them, and 100 packets unconfirmed on its own lane"},
		{1, 100, 50, 100, false, 182, "some wait already"},
		{1, 50, 300, 100, false, 100, "more waits than may, so what is on the way"},
	} {
		parent := &RemoteUserNatMultiClient{settings: &MultiClientSettings{}}
		if c.beside {
			newUploadUnitFlow(t, parent, 4, 1).send(newUploadUnitRoom(0, 0), 0, 100)
		}
		room := newUploadUnitRoom(c.used, c.waiting)
		flow := newUploadUnitFlow(t, parent, 4, 1)
		for sent := int64(0); sent < 500+c.sent; sent += c.messagePackets {
			flow.send(room, uint32(sent*uploadTestSegmentByteCount), int(c.messagePackets))
		}
		if read := flow.hear(500*uploadTestSegmentByteCount, 0xffff); read != uploadUnitWindow(c.want) {
			t.Errorf("%s: window %d, want %d for %d packets", c.comment, read, uploadUnitWindow(c.want), c.want)
		}
	}
}

// An app uses at once all that it is told it may send. The line takes it, beside what the
// lane has unconfirmed and what waits, whatever size the waiting packets have: small ones
// take more of the memory for their bytes than large ones. This holds however much of what
// the lane has unconfirmed the exit has acknowledged to the app already. Before, the app
// was told that it may always send half of its part.
func TestUploadIsToldNoMoreThanTheLineTakes(t *testing.T) {
	const packet = uploadTestSegmentByteCount + 52
	// onTheWay is what the app has sent and knows no acknowledgement of
	for _, c := range []struct{ messagePackets, unconfirmed, waiting, waitingByteCount, onTheWay int64 }{
		{16, 300, 0, packet, 500}, {16, 300, 512, packet, 500}, {16, 450, 512, 100, 500}, {16, 300, 96, 2000, 500},
		{1, 300, 200, packet, 500}, {1, 100, 300, 100, 500}, {16, 800, 96, packet, 96}, {16, 600, 320, packet, 320},
	} {
		// the memory for 1032 of the upload's packets
		retained := packet + uploadPacketRetainedByteCount + uploadMessageByteCount/c.messagePackets
		budget := NewTransferMemoryBudget(ByteCount(1032 * retained))
		budget.Reserve(ByteCount(c.unconfirmed * retained))
		parent := &RemoteUserNatMultiClient{settings: &MultiClientSettings{}}
		room := &uploadLaneRoom{budget: budget}
		// the lane has so much under way that only the memory limits the app
		room.usedByteCount.Store(mib(64))
		// messages of messagePackets packets come to the line, as many as it takes
		line := func(packets int64, byteCount int64) (taken int64) {
			for ; taken < packets; taken += c.messagePackets {
				if !parent.uploadLineBound.take(c.messagePackets, c.messagePackets*byteCount, room.lineByteCount(parent, c.messagePackets, c.messagePackets*byteCount)) {
					return
				}
			}
			return packets
		}
		if line(c.waiting, c.waitingByteCount) != c.waiting {
			t.Fatalf("%+v: premise: the line has no room for what waits", c)
		}
		flow, sent := newUploadUnitFlow(t, parent, 4, 1), int64(0)
		for ; sent < 1500; sent += c.messagePackets {
			flow.send(room, uint32(sent*uploadTestSegmentByteCount), int(c.messagePackets))
		}
		flow.hear(uint32((sent-c.onTheWay)*uploadTestSegmentByteCount), 0xffff)
		upload := flow.update.upload
		more := int64(upload.edge-upload.sent) / uploadTestSegmentByteCount
		if taken := line(more, packet); more < c.messagePackets || taken < more {
			t.Errorf("%+v: the app was told that it may send %d packets more, and the line took %d", c, more, taken)
		}
	}
}

// Every lane holds as much unconfirmed as its window or its part of the memory lets it,
// and its app sends at once all that it is told, again and again. All that waits beside
// the full windows finds room in the line, whatever the window, the packets, the messages
// and the number of lanes, also of a client without a memory limit. Before, the line had
// room for one lane's window at most: of an app that sends packet by packet it refused
// packets which that app had been told it may send.
func TestUploadsOfFullLanesFindRoomForAllTheyAreTold(t *testing.T) {
	for _, windowByteCount := range []ByteCount{kib(256), mib(2) / 3, mib(2), mib(8)} {
		for _, memoryByteCount := range []ByteCount{0, mib(2), mib(4), mib(32)} {
			for _, payloadByteCount := range []int64{500, 1000, uploadTestSegmentByteCount} {
				for _, messagePackets := range []int64{1, 4, 16} {
					for _, laneCount := range []int64{1, 2, 4} {
						name := fmt.Sprintf("a window of %d, a memory of %d, packets of %d, %d in a message, %d lanes", windowByteCount, memoryByteCount, payloadByteCount, messagePackets, laneCount)
						parent := &RemoteUserNatMultiClient{settings: &MultiClientSettings{}}
						packetByteCount := payloadByteCount + 52
						unconfirmed := windowByteCount / (packetByteCount + uploadPacketLaneByteCount)
						var budget *TransferMemoryBudget
						if 0 < memoryByteCount {
							budget = NewTransferMemoryBudget(memoryByteCount)
							retained := packetByteCount + uploadPacketRetainedByteCount + uploadMessageByteCount/messagePackets
							unconfirmed = min(unconfirmed, memoryByteCount/2/retained/laneCount)
							budget.Reserve(laneCount * unconfirmed * retained)
						}
						type upload struct {
							flow *uploadUnitFlow
							room *uploadLaneRoom
							// in packets
							sent, acked int64
						}
						uploads := []*upload{}
						for range laneCount {
							upload := &upload{flow: newUploadUnitFlow(t, parent, 4, 1), room: &uploadLaneRoom{budget: budget}}
							upload.room.usedByteCount.Store(unconfirmed * (packetByteCount + uploadPacketLaneByteCount))
							for ; upload.sent < unconfirmed; upload.sent += messagePackets {
								upload.flow.sendPackets(upload.room, uint32(upload.sent*payloadByteCount), int(messagePackets), int(payloadByteCount))
							}
							uploads = append(uploads, upload)
						}
						waiting, refused := int64(0), int64(0)
						for range 20 {
							for _, upload := range uploads {
								// the exit has a few more, and the lane doesn't know yet
								upload.acked++
								upload.flow.hear(uint32(upload.acked*payloadByteCount), 0xffff)
								more := int64(int32(upload.flow.update.upload.edge-upload.flow.update.upload.sent)) / payloadByteCount
								for ; 0 < more && refused == 0; more -= messagePackets {
									count := min(more, messagePackets)
									byteCount := count * packetByteCount
									if !parent.uploadLineBound.take(count, byteCount, upload.room.lineByteCount(parent, count, byteCount)) {
										refused = more
										break
									}
									upload.room.waitingByteCount.Add(byteCount)
									upload.room.waitingUploadCount.Add(1)
									upload.flow.sendPackets(upload.room, uint32(upload.sent*payloadByteCount), int(count), int(payloadByteCount))
									upload.sent += count
									waiting += count
								}
							}
						}
						if waiting == 0 || refused != 0 {
							t.Errorf("%s: %d packets wait beside %d unconfirmed ones, and %d that an app was told it may send found no room", name, waiting, laneCount*unconfirmed, refused)
						}
					}
				}
			}
		}
	}
}

// The memory limit falls and rises in the middle of an upload. What was promised
// stays, and new promises follow the limit.
func TestUploadWindowFollowsTheMemoryLimit(t *testing.T) {
	// in messages of four packets
	retained := uploadTestSegmentByteCount + 52 + uploadPacketRetainedByteCount + uploadMessageByteCount/4
	budget := NewTransferMemoryBudget(1032 * retained)
	room := &uploadLaneRoom{budget: budget}
	parent := &RemoteUserNatMultiClient{settings: &MultiClientSettings{}}
	flow := newUploadUnitFlow(t, parent, 4, 1)
	// 900 packets are on the way whenever it hears of a new promise, in messages of
	// four, and the lane holds them
	room.usedByteCount.Store(900 * uploadUnitPacketByteCount)
	acked := uint32(2000 * uploadTestSegmentByteCount)
	flow.send(room, acked+896*uploadTestSegmentByteCount, 4)
	if read := flow.hear(acked, 0xffff); read != uploadUnitWindow(1000) {
		t.Fatalf("window %d, want %d", read, uploadUnitWindow(1000))
	}
	budget.SetTotalByteCount(232 * retained)
	acked += 300 * uploadTestSegmentByteCount
	if read := flow.hear(acked, 0xffff); read != uploadUnitWindow(700) {
		t.Fatalf("the promise ends at a window of %d, want %d", read, uploadUnitWindow(700))
	}
	acked += 700 * uploadTestSegmentByteCount
	flow.send(room, acked+896*uploadTestSegmentByteCount, 4)
	if read := flow.hear(acked, 0xffff); read != uploadUnitWindow(200) {
		t.Fatalf("window %d under the lower limit, want %d", read, uploadUnitWindow(200))
	}
	budget.SetTotalByteCount(1032 * retained)
	acked += 200 * uploadTestSegmentByteCount
	flow.send(room, acked+896*uploadTestSegmentByteCount, 4)
	if read := flow.hear(acked, 0xffff); read != uploadUnitWindow(1000) {
		t.Fatalf("window %d after the limit rose, want %d", read, uploadUnitWindow(1000))
	}
}

// The uploads of all exits share what the device lets out, no more waits for each lane than
// it may have besides, and a connection that goes over to another lane counts there.
func TestUploadsOfSeveralLanesShareWhatTheDeviceLetsOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := &RemoteUserNatMultiClient{settings: &MultiClientSettings{EgressMaxOutstandingByteCount: 512 * packetPoolSize}}
		lanes := []*uploadLaneRoom{newUploadUnitRoom(200, 0), newUploadUnitRoom(200, 0)}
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
		turn([]int{0, 0}, 216)
		turn([]int{1, 0}, 240)
	})
}

// A connection that sent much in small packets may still send some full ones, and
// one that has little on the way takes no part from an upload.
func TestUploadWindowOfAConnectionWithSmallPackets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// nothing more may wait for it
		room := newUploadUnitRoom(0, 1000)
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

// What the device keeps for a connection that sends more than a small request counts as
// memory of its flow, once, and is given back with the rest.
func TestUploadCountsAsMemoryOfItsFlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const flowByteCount = 1000
		budget, room, flow := NewTransferMemoryBudget(mib(1)), newUploadUnitRoom(0, 0), newUploadUnitFlow(t, nil, 4, 1)
		budget.Count(flowByteCount)
		flow.update.holdFlowMemory(budget, flowByteCount)
		for _, c := range []struct {
			packetCount int
			want        ByteCount
		}{{10, flowByteCount}, {30, flowByteCount + uploadWindowMemoryByteCount}, {100, flowByteCount + uploadWindowMemoryByteCount}} {
			flow.send(room, 0, c.packetCount)
			if counted := budget.CountedByteCount(); counted != c.want {
				t.Errorf("%d bytes count for a flow that sent %d packets, want %d", counted, c.packetCount, c.want)
			}
		}
		if flow.update.releaseFlowMemory(); budget.CountedByteCount() != 0 {
			t.Errorf("%d bytes still count for a flow that ended", budget.CountedByteCount())
		}
	})
}

// Nothing but a TCP packet of a connection that both ends scaled is touched, only its
// window is, and touching one takes no memory.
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
	// the first window an app hears has no scale, and it is no larger than the next
	answer := func(window uint16) []byte {
		return downloadStartTestPacket(back, 6, 1000, window, tcpFlagSyn|tcpFlagAck, uploadTestScale, nil)
	}
	first := answer(0xffff)
	if path, err := ParseIpPath(first); err != nil {
		t.Fatal(err)
	} else if flow.update.limitUpload(flow.client, tcpControlFromIpPath(path), first); string(first) != string(answer(uploadStartWindowByteCount)) {
		t.Error("the answer to a SYN differs in more than its window, or says another one than the start")
	}
	unchanged("the answer to a SYN with a small window", answer(1000))
	flow.update.sequenceRecovery.windowScaleEnabled = false
	unchanged("the answer to a SYN without a scale", answer(0xffff))
	flow.update.sequenceRecovery.windowScaleEnabled = true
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
	flow.send(newUploadUnitRoom(0, 0), 0, 64)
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

// Uploads that start together on a slow line, where each acknowledgement lets an app
// send a packet or two: the lane has a place for nearly every message they send, over h1
// and over h3.
func TestUploadsThatStartTogetherOnASlowLineKeepGoing(t *testing.T) {
	const byteCount = 2 << 20
	for _, isolation := range []bool{false, true} {
		for _, uploads := range []int{4, 8} {
			// one packet in twenty, halfway between the most that are refused when each
			// upload is told only what the lane has a place for, and the least, 153 in a
			// run, when it is told more
			runUploadTest(t, uploadTestOptions{version: 4, uploads: uploads, batches: true, byteCount: byteCount / uploads, bitRate: 5e6, oneWay: 40 * time.Millisecond,
				windowByte: mib(2) / 3, gate: 512 * packetPoolSize, isolation: isolation, limit: 5 * time.Minute}).checkOnASlowLine(t, byteCount/uploadTestSegmentByteCount/20)
		}
	}
}

// Many messages may wait for a lane, as on a computer. An app is promised no more of them than
// on a phone, and its lane still has something to send on a fast line.
func TestUploadKeepsGoingAtALaneWithManyPlaces(t *testing.T) {
	runUploadTest(t, uploadTestOptions{version: 4, uploads: 1, batches: true, byteCount: 24 << 20, bitRate: 300e6, oneWay: 25 * time.Millisecond,
		windowByte: mib(2), places: 256, limit: 5 * time.Minute}).check(t, 3*time.Second)
}

// The windows of the lanes are full on a fast line. All that an app was told it may send
// beside that finds room, whether it sends packet by packet or in groups, also on several
// lanes, and nothing limits the packets of the device. Before, the line had room for one
// lane's window at most, and the refused packets went again one by one.
func TestUploadKeepsGoingWhenTheWindowsOfItsLanesAreFull(t *testing.T) {
	for _, c := range []struct {
		name               string
		uploads, laneCount int
		apart              time.Duration
	}{
		{"one, packet by packet", 1, 0, time.Nanosecond},
		{"four on a lane, packet by packet", 4, 0, time.Nanosecond},
		{"four on several lanes, packet by packet", 4, 8, time.Nanosecond},
		{"four on several lanes, in groups", 4, 8, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			result := runUploadTest(t, uploadTestOptions{version: 4, uploads: c.uploads, laneCount: c.laneCount, batches: true, apart: c.apart, byteCount: (16 << 20) / c.uploads, bitRate: 500e6, oneWay: 50 * time.Millisecond,
				windowByte: mib(2) / 3, places: 21, memory: mib(9), limit: 5 * time.Minute})
			result.check(t, 4*time.Second)
			if 0 < result.uploadRefused {
				t.Errorf("the lanes refused %d packets that the apps were told they may send", result.uploadRefused)
			}
		})
	}
}

// Another app's call beside uploads that fill the lane: the device has room for its
// datagrams, 50 or 100 a second. In the first second it may refuse some, because
// uploads that start together only get places of their own once each has sent enough
// to count as one.
func TestCallKeepsItsRoomBesideUploads(t *testing.T) {
	for name, way := range map[string]uploadTestOptions{"one lane": {}, "one lane that keeps connections apart": {isolation: true}, "lanes of their own": {laneCount: 8}} {
		for _, bitRate := range []float64{20e6, 5e6} {
			for _, uploads := range []int{1, 4, 8} {
				for _, every := range []time.Duration{20 * time.Millisecond, 10 * time.Millisecond} {
					way.version, way.uploads, way.batches, way.byteCount, way.bitRate, way.oneWay = 4, uploads, true, int(bitRate*0.3)/uploads, bitRate, 40*time.Millisecond
					way.windowByte, way.gate, way.limit, way.datagramEvery = mib(2)/3, 512*packetPoolSize, 5*time.Minute, every
					result := runUploadTest(t, way)
					t.Logf("%s, %.0f Mbit/s, %d uploads, one every %v: no room for %d of %d datagrams, %d of them after the first second, took %v, %d packets sent again", name, bitRate/1e6, uploads, every, result.refused, result.datagrams, result.refusedLate, result.took, result.again)
					if result.datagrams < 100 || 0 < result.refusedLate {
						t.Errorf("after the first second the device had no room for %d of %d datagrams beside %d uploads", result.refusedLate, result.datagrams, uploads)
					}
					if 0 < result.datagramsPassed {
						t.Errorf("%d of %d datagrams arrived after a later one", result.datagramsPassed, result.datagrams)
					}
				}
			}
		}
	}
}

// Many uploads start at the same moment beside another app's call, and none counts as one
// yet. The device has room for each of the call's datagrams, also in the first second.
func TestCallKeepsItsRoomWhenManyUploadsStart(t *testing.T) {
	for _, isolation := range []bool{false, true} {
		for _, uploads := range []int{16, 64} {
			result := runUploadTest(t, uploadTestOptions{version: 4, uploads: uploads, batches: true, byteCount: (2 << 20) / uploads, bitRate: 5e6, oneWay: 40 * time.Millisecond,
				windowByte: mib(2) / 3, gate: 512 * packetPoolSize, isolation: isolation, limit: 5 * time.Minute, datagramEvery: 20 * time.Millisecond})
			t.Logf("%d uploads, connections kept apart %t: no room for %d of %d datagrams, %d stopped before, %d of the uploads' packets sent again", uploads, isolation, result.refused, result.datagrams, result.stoppedDatagrams, result.again)
			if result.datagrams < 100 || 0 < result.refused {
				t.Errorf("the device had no room for %d of %d datagrams beside %d uploads that start", result.refused, result.datagrams, uploads)
			}
			if 0 < result.datagramsPassed {
				t.Errorf("%d of %d datagrams arrived after a later one", result.datagramsPassed, result.datagrams)
			}
		}
	}
}

// A third app's steady stream of datagrams beside the uploads and the call, on a slow line
// that has room for the two of them. Nobody sends a datagram again, so the uploads take
// what those leave.
//
// With a call's datagram every 10 ms the two take over three quarters of the line, and the
// lanes then have no place for some of them. Before datagrams had places of their own on a
// connection, that was 4 to 15 % in ten runs. Since then it's up to 12 % in one lane.
func TestAnotherAppsStreamKeepsItsRoomBesideUploads(t *testing.T) {
	for name, way := range map[string]uploadTestOptions{"one lane": {}, "one lane that keeps connections apart": {isolation: true}, "lanes of their own": {laneCount: 8}} {
		for _, every := range []time.Duration{20 * time.Millisecond, 10 * time.Millisecond} {
			way.version, way.uploads, way.batches, way.byteCount, way.bitRate, way.oneWay = 4, 8, true, 256<<10, 5e6, 40*time.Millisecond
			way.windowByte, way.gate, way.limit = mib(2)/3, 512*packetPoolSize, 5*time.Minute
			way.datagramEvery, way.streamEvery = every, 3200*time.Microsecond
			result := runUploadTest(t, way)
			t.Logf("%s, a call's datagram every %v: no room for %d of %d and for %d of %d of the stream, took %v, %d packets sent again", name, every, result.refused, result.datagrams, result.streamRefused, result.streamed, result.took, result.again)
			most := 5
			if every == 10*time.Millisecond {
				most = 15
			}
			if result.datagrams < 100 || most*result.datagrams < 100*result.refused {
				t.Errorf("%s: the device had no room for %d of %d datagrams of a call", name, result.refused, result.datagrams)
			}
			if result.streamed < 1000 || most*result.streamed < 100*result.streamRefused {
				t.Errorf("%s: the device had no room for %d of %d datagrams of a stream", name, result.streamRefused, result.streamed)
			}
			if 0 < result.datagramsPassed+result.streamedPassed {
				t.Errorf("%s: %d datagrams arrived after a later one", name, result.datagramsPassed+result.streamedPassed)
			}
		}
	}
}

// An app that sends datagrams as fast as it can, more than the line takes, doesn't hold
// up what confirms a download. The download takes no longer than without it.
func TestDownloadKeepsItsSpeedBesideAStreamOfDatagrams(t *testing.T) {
	for _, lanes := range []int{0, 8} {
		took := func(every time.Duration) time.Duration {
			result := runUploadTest(t, uploadTestOptions{version: 4, uploads: 1, batches: true, byteCount: 1000, downloadByteCount: 8 << 20, bitRate: 20e6, oneWay: 20 * time.Millisecond,
				laneCount: lanes, windowByte: mib(2) / 3, gate: 512 * packetPoolSize, limit: 5 * time.Minute, datagramEvery: every})
			t.Logf("%d of %d datagrams arrived after a later one", result.datagramsPassed, result.datagrams-result.refused)
			return result.took[0]
		}
		alone, beside := took(0), took(200*time.Microsecond)
		t.Logf("with %d lanes the download took %v, and %v beside the datagrams", lanes, alone, beside)
		if alone*21/20 < beside {
			t.Errorf("with %d lanes the download took %v beside the datagrams, and %v without", lanes, beside, alone)
		}
	}
}

// The connection's own lane opens in the middle of its upload, while the first
// lane still holds what it took.
func TestUploadKeepsGoingWhenItsLaneOpens(t *testing.T) {
	runUploadTest(t, uploadTestOptions{version: 4, uploads: 1, batches: true, byteCount: 3 << 20, bitRate: 100e6, oneWay: 50 * time.Millisecond,
		windowByte: mib(2) / 3, laneCount: 4, gate: 512 * packetPoolSize, limit: 5 * time.Minute}).check(t, 3*time.Second)
}

// A long upload, as it is and with a lane that measures its path again every 10 s
// (WindowLatencyBudget): its window falls each time, and the app has been told more
// by then.
func TestLongUploadKeepsGoing(t *testing.T) {
	for _, latencyBudget := range []time.Duration{0, 50 * time.Millisecond} {
		result := runUploadTest(t, uploadTestOptions{version: 4, uploads: 1, batches: true, byteCount: 80 << 20, bitRate: 20e6, oneWay: 50 * time.Millisecond,
			windowByte: mib(2) / 3, latencyBudget: latencyBudget, gate: 512 * packetPoolSize, limit: 5 * time.Minute})
		result.check(t, 38*time.Second)
		if t.Logf("the window fell %d times", result.falls); 0 < latencyBudget && result.falls < 3 {
			t.Errorf("premise: the window fell %d times in %v", result.falls, result.took[0])
		}
	}
}

// Two uploads start at the same moment, and each still counts itself alone. Another
// connection's questions in their first two seconds find room, and wait only for
// what is on the line already.
func TestQuestionsPassTwoUploadsThatStartTogether(t *testing.T) {
	for _, lanes := range []int{0, 4} {
		result := runUploadTest(t, uploadTestOptions{version: 4, uploads: 3, batches: true, bitRate: 100e6, oneWay: 50 * time.Millisecond,
			windowByte: mib(2) / 3, laneCount: lanes, gate: 512 * packetPoolSize, limit: 5 * time.Minute,
			pieces: func(index int) (pieces []uploadTestPiece) {
				if index < 2 {
					return []uploadTestPiece{{byteCount: 6 << 20}}
				}
				for question := range 21 {
					pieces = append(pieces, uploadTestPiece{after: time.Duration(question) * 100 * time.Millisecond, byteCount: 400})
				}
				return
			}})
		result.check(t, 4*time.Second)
		t.Logf("the slowest question took %v", result.slowest[2])
		if 250*time.Millisecond < result.slowest[2] {
			t.Errorf("a question took %v to the server", result.slowest[2])
		}
	}
}

// A fast upload on a connection's own lane at a short round trip, as on a phone
// whose transport is set to H1.
func TestUploadKeepsGoingOnItsOwnLaneAtAShortRoundTrip(t *testing.T) {
	for _, batches := range []bool{true, false} {
		result := runUploadTest(t, uploadTestOptions{version: 4, uploads: 1, batches: batches, byteCount: 24 << 20, bitRate: 100e6, oneWay: 10 * time.Millisecond,
			windowByte: mib(2) / 3, laneCount: 4, gate: 512 * packetPoolSize, limit: 5 * time.Minute})
		result.check(t, 4*time.Second)
		t.Logf("the window fell %d times", result.falls)
	}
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

// The line of a fast upload stands for a moment. The exit goes on to acknowledge what it
// has, the app sends the next at each acknowledgement, and all of it waits for the lane:
// none is refused for want of memory. Before, uploads that met this came to a fraction of
// their speed, one alone and several on two lanes that share the memory.
func TestUploadKeepsGoingWhenItsLineStandsForAMoment(t *testing.T) {
	for _, uploads := range []int{1, 3} {
		lanes := map[uint32]bool{}
		for index := range uploads {
			lanes[ipSendSchedulingKey(&IpPath{Version: 4, Protocol: IpProtocolTcp, SourcePort: 44000 + index, DestinationPort: 8000 + index,
				SourceIp: net.IPv4(192, 0, 2, 91), DestinationIp: net.IPv4(198, 51, 100, 92)}).logicalLaneForCount(maxLogicalDataLaneCount)] = true
		}
		if len(lanes) < min(uploads, 2) {
			t.Fatalf("premise: %d uploads are on lanes %v, want two or more", uploads, lanes)
		}
		result := runUploadTest(t, uploadTestOptions{version: 4, uploads: uploads, batches: true, byteCount: 24 << 20 / uploads, bitRate: 100e6, oneWay: 40 * time.Millisecond,
			windowByte: mib(2), laneCount: maxLogicalDataLaneCount, limit: 5 * time.Minute, standsAt: 1500 * time.Millisecond, stands: 60 * time.Millisecond, memory: kib(2633)})
		result.check(t, 4*time.Second)
		if result.uploadRefused != 0 {
			t.Errorf("of %d uploads, the device refused %d packets", uploads, result.uploadRefused)
		}
	}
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

// Uploads that each had the room alone pause and then go on together, all at once: some
// that filled their part before, and some that ended while they still grew. What each was
// promised alone holds still, also when it was alone for longer.
func uploadsGoOnTogether(t *testing.T, uploads int, byteCount int, every time.Duration, isolation bool, bitRate float64) (result uploadTestResult, together time.Duration) {
	t.Helper()
	together = time.Duration(uploads)*every + 4*time.Second
	return runUploadTest(t, uploadTestOptions{version: 4, uploads: uploads, batches: true, bitRate: bitRate, oneWay: 50 * time.Millisecond,
		windowByte: mib(2) / 3, gate: 512 * packetPoolSize, isolation: isolation, limit: 5 * time.Minute,
		pieces: func(index int) []uploadTestPiece {
			return []uploadTestPiece{{byteCount: 1000}, {after: time.Second + time.Duration(index)*every, byteCount: byteCount}, {after: together, byteCount: 1 << 20}}
		}}), together
}

func TestUploadsThatGoOnTogetherKeepGoing(t *testing.T) {
	for _, c := range []struct {
		uploads   int
		byteCount int
		every     time.Duration
		isolation bool
		limit     time.Duration
	}{{4, 600 << 10, 3 * time.Second, false, 2 * time.Second}, {4, 3 << 20, 3 * time.Second, false, 2 * time.Second}, {4, 300 << 10, 12 * time.Second, true, 3 * time.Second}} {
		result, together := uploadsGoOnTogether(t, c.uploads, c.byteCount, c.every, c.isolation, 100e6)
		result.check(t, together+c.limit)
	}
}

// The same on a slow line, where the lane may have no place for a few of their messages.
// This does not notice when one part of the rule for uploads that pause is missing;
// TestUploadThatPausesIsPromisedLittleWhenOthersHaveStopped does.
func TestUploadsThatGoOnTogetherOnASlowLineKeepGoing(t *testing.T) {
	result, _ := uploadsGoOnTogether(t, 3, 3<<20, 15*time.Second, false, 5e6)
	// one in ten of the packets that they send together, halfway between the most that are
	// refused and the least, 637 in a run, when the apps are not told what the device has
	// room for
	result.checkOnASlowLine(t, 3*(1<<20)/uploadTestSegmentByteCount/10)
}

// What a slow line keeps waiting is what the apps were told that they may send. The device
// refuses none of it while its memory has room, also when the apps begin to send it packet
// by packet, each a message of its own.
func TestUploadsThatSendPacketByPacketOnASlowLineAreNotRefused(t *testing.T) {
	result := runUploadTest(t, uploadTestOptions{version: 4, uploads: 4, batches: true, byteCount: 1 << 20, bitRate: 1e6, oneWay: 50 * time.Millisecond,
		windowByte: mib(1), places: 32, apart: 3 * time.Second, limit: 5 * time.Minute})
	t.Logf("the uploads took %v, the longest standstill %v", result.took, result.standstill)
	if refused := result.uploadRefused + result.stopped; refused != 0 || result.again != 0 {
		t.Errorf("the device had no room for %d packets, and %d were sent again", refused, result.again)
	}
}

// An upload has gone on for a while on a slow line, so its app's tcp sends all that it is told
// it may. Another app sends a photo then. No more of the upload stands before it than goes out
// in a moment, and the device refuses none of its packets, whether the device lets out only so
// much at once, as a phone does, or not. On one lane it refuses none of the uploads' either. On
// one of several, an upload's tcp may wait in vain for its answer when the photo comes before
// it, and send again what still waits, which is refused as it would wait twice.
func TestPhotoWaitsLittleBehindAnUploadOnASlowLine(t *testing.T) {
	const after, photoByteCount = 20 * time.Second, 100 << 10
	for _, c := range []struct {
		uploads   int
		laneCount int
		gate      ByteCount
	}{{1, 0, 512 * packetPoolSize}, {1, 0, 0}, {4, 0, 512 * packetPoolSize}, {4, 0, 0}, {1, 8, 512 * packetPoolSize}, {4, 8, 512 * packetPoolSize}, {4, 8, 0}} {
		result := runUploadTest(t, uploadTestOptions{version: 4, uploads: c.uploads + 1, batches: true, bitRate: 1e6, oneWay: 50 * time.Millisecond,
			windowByte: mib(5) / 2, memory: mib(4), gate: c.gate, laneCount: c.laneCount, limit: 5 * time.Minute,
			pieces: func(index int) []uploadTestPiece {
				if index < c.uploads {
					return []uploadTestPiece{{byteCount: (4 << 20) / c.uploads}}
				}
				return []uploadTestPiece{{byteCount: 1000}, {after: after, byteCount: photoByteCount}}
			}})
		took, refused := result.took[c.uploads]-after, result.refusedOf[c.uploads]+result.stopped
		if c.laneCount == 0 {
			refused = result.uploadRefused + result.stopped
		}
		t.Logf("%+v: the photo took %v, no room for %d packets, %d of them the photo's", c, took, result.uploadRefused+result.stopped, result.refusedOf[c.uploads])
		// alone it takes 0.9 s, and with its part of the line as many times longer as apps send
		if limit := time.Duration(c.uploads+1)*time.Second + 2*time.Second; limit < took {
			t.Errorf("%+v: the photo took %v, want at most %v", c, took, limit)
		}
		if refused != 0 {
			t.Errorf("%+v: the device had no room for %d packets", c, refused)
		}
	}
}

// An app that always sends all that it is told it may makes larger messages when it may send
// more at once. What waits for its lane doesn't grow with them.
func TestWhatWaitsForASlowLaneStaysTheSame(t *testing.T) {
	for _, laneCount := range []int{0, 8} {
		result := runUploadTest(t, uploadTestOptions{version: 4, uploads: 1, batches: true, byteCount: 8 << 20, bitRate: 1e6, oneWay: 50 * time.Millisecond,
			windowByte: mib(5) / 2, memory: mib(4), gate: 512 * packetPoolSize, laneCount: laneCount, limit: 5 * time.Minute})
		t.Logf("%d lanes: at most %d bytes waited in each %v", laneCount, result.waited, uploadTestWaitTime)
		// a second of the line
		if waited := slices.Max(result.waited); 125_000 < waited {
			t.Errorf("%d lanes: %d bytes waited, want at most what the line takes in a second", laneCount, waited)
		}
	}
}

// An app sends one piece after the other, on its one connection or on four at once. When
// their tcps have grown, each piece leaves at once, without a wait for the first answer,
// over h1 and over h3, and also when another app has sent a picture in between. Of a piece
// larger than what may wait for the lane, on a line as fast as this, the end waits for the
// first answer.
func TestUploadInPiecesWaitsForNoAnswerWithinAPiece(t *testing.T) {
	const oneWay, last = 50 * time.Millisecond, 9 * 500 * time.Millisecond
	for _, c := range []struct {
		uploads   int
		others    int
		isolation bool
		byteCount int
	}{{1, 0, false, 200 << 10}, {1, 0, false, 400 << 10}, {1, 0, true, 200 << 10}, {4, 0, false, 70 << 10}, {4, 0, true, 50 << 10},
		{1, 1, false, 200 << 10}, {1, 1, true, 200 << 10}} {
		result := runUploadTest(t, uploadTestOptions{version: 4, uploads: c.uploads + c.others, batches: true, bitRate: 100e6, oneWay: oneWay,
			windowByte: mib(2) / 3, gate: 512 * packetPoolSize, isolation: c.isolation, limit: 5 * time.Minute,
			pieces: func(index int) (pieces []uploadTestPiece) {
				if c.uploads <= index {
					return []uploadTestPiece{{byteCount: 1000}, {after: 1200 * time.Millisecond, byteCount: 100 << 10}}
				}
				for after := time.Duration(0); after <= last; after += 500 * time.Millisecond {
					pieces = append(pieces, uploadTestPiece{after: after, byteCount: c.byteCount})
				}
				return
			}})
		limit := last + 2*oneWay
		if 400<<10 <= c.byteCount {
			limit += 2 * oneWay
		}
		result.check(t, limit)
		t.Logf("the last pieces of %d bytes took %v", c.byteCount, slices.Max(result.took)-last)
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
			flow.send(&uploadLaneRoom{budget: budget}, 0, 64)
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
