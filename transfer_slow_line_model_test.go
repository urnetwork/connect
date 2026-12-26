package connect

// A phone on a slow or a fast line behind the platform, in virtual time: the
// real multi client's connection handling, Transfer, provider and nat, joined
// by the exit's fast link to the platform, the platform's queue and connection
// to the phone, and the phone's line with its router queue.

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const slowLineAppWindowScale = 8

type slowLineCell struct {
	// the phone's line down, in bits per second, and what it becomes after
	// bitRateChangeAt when that is set
	bitRate         float64
	bitRateAfter    float64
	bitRateChangeAt time.Duration
	// the round trip of the whole path without queues; the exit's link to the
	// platform has a fifth of it
	roundTrip time.Duration
	// how long the router's queue in front of the line is
	routerQueue time.Duration
	// the share of the line's packets that are lost and sent again
	loss     float64
	lossSeed uint64

	downloadCount     int
	downloadByteCount int
	appWindow         int
	// each download again, this long after the last one's end, on the same
	// connection
	againAfter time.Duration

	// when the page opens beside the downloads; zero opens none
	pageAt        time.Duration
	pageNameCount int

	// the phone neither reads nor sends for sleepFor from sleepAt on
	sleepAt  time.Duration
	sleepFor time.Duration
	// what the phone sends reaches the platform only ackHoldFor after
	// ackHoldAt, while the line down goes on
	ackHoldAt  time.Duration
	ackHoldFor time.Duration
	// what the phone sends between upDelayAt and upDelayUntil, or from
	// upDelayAt on, comes this much later
	upDelayAt    time.Duration
	upDelayUntil time.Duration
	upDelay      time.Duration
	// the phone's signal changes this often, which it reports to the exit
	signalChangeEvery time.Duration
	// another sender keeps otherByteCount in front of the phone's line between
	// otherAt and otherUntil, or from otherAt on
	otherAt        time.Duration
	otherUntil     time.Duration
	otherByteCount int64

	exitMemory  ByteCount
	phoneMemory ByteCount

	limit time.Duration

	configure func(settings *SendBufferSettings)
	// takes a reading every quarter of a second
	trace func(at time.Duration, reading slowLineReading)
}

// Where the bytes stand that the exit sent and that are not acknowledged.
type slowLineReading struct {
	unacknowledged ByteCount
	// whether the line bounds the exit's window
	lineBound bool
	// what waits in the exit's queue, and how many senders wait to come into it
	queued, outside int
	// what the exit's memory budget counts in all
	held ByteCount
	// in the exit's connection to the platform, on its link included
	exitLink int64
	// in the platform's queue of messages for the phone
	platformQueue int64
	// in the platform's connection to the phone, not yet sent
	platformSocket int64
	// in the router's queue in front of the phone's line
	router int64
	// on the line, or read by the phone and not acknowledged yet
	lineAndPhone int64
	downloaded   int64
}

type slowLineResult struct {
	// when each download ended, counted from its own start
	downloads []time.Duration
	again     []time.Duration
	// answers of the names and the page's first byte, counted from when the
	// page opened; negative when none came
	names     []time.Duration
	firstByte time.Duration
	// when the exit gave the silent phone's messages up, zero if it did not
	releasedAt time.Duration
}

// The hop from the platform to the phone. Its queue holds messages in the
// order they came; the first of them stand in the router, the next in the
// platform's connection, and the others in the platform's own queue.
type slowLineHop struct {
	lock       sync.Mutex
	changed    chan struct{}
	queue      [][]byte
	queueBytes int64
	socket     int64
	router     int64
	// messages on the exit's link
	exitLink int64
	byteRate float64
}

// a message of the other sender, which goes no further than the line
var slowLineOtherMessage = make([]byte, 8600)

func isSlowLineOtherMessage(message []byte) bool {
	return &message[0] == &slowLineOtherMessage[0]
}

func (self *slowLineHop) add(message []byte) {
	self.lock.Lock()
	self.queue = append(self.queue, message)
	self.queueBytes += int64(len(message))
	if !isSlowLineOtherMessage(message) {
		self.exitLink -= int64(len(message))
	}
	close(self.changed)
	self.changed = make(chan struct{})
	self.lock.Unlock()
}

func runSlowLine(t *testing.T, cell slowLineCell) (result slowLineResult) {
	const dnsPort, pagePort, downloadPort = 45000, 45001, 44000
	const questionByteCount, answerByteCount = 100, 400
	const pageRequestByteCount, pageAnswerByteCount = 300, 32 * 1024
	const serverDelay = 20 * time.Millisecond
	const socketByteCount = 1024 * 1024
	if cell.appWindow == 0 {
		cell.appWindow = 1536 * 1024
	}
	appWindow := uint16(cell.appWindow >> slowLineAppWindowScale)

	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		var workers sync.WaitGroup
		newClient := func(sequenceBufferSize int, memoryTarget ByteCount, configure func(settings *SendBufferSettings)) *Client {
			settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(sequenceBufferSize, memoryTarget)
			settings.EncryptionSettings.Mode = EncryptionModeOff
			settings.ControlPingTimeout = 0
			settings.Log = NewNoopLogger()
			settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
			if configure != nil {
				configure(settings.SendBufferSettings)
			}
			return NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		}
		phone, exit := newClient(32, cell.phoneMemory, nil), newClient(256, cell.exitMemory, cell.configure)
		phone.ContractManager().AddNoContractPeer(exit.ClientId())
		exit.ContractManager().AddNoContractPeer(phone.ClientId())

		type arrival struct {
			message []byte
			at      time.Time
		}
		routes := []Route{}
		newRoute := func() Route {
			route := make(Route, 32)
			routes = append(routes, route)
			return route
		}
		awake := func() {
			if since := time.Since(start) - cell.sleepAt; 0 < cell.sleepFor && 0 <= since && since < cell.sleepFor {
				time.Sleep(cell.sleepFor - since)
			}
		}
		// passes messages on in order, each at its time
		arrive := func(line chan arrival, wait func(), next func(message []byte) bool) {
			workers.Go(func() {
				for message := range line {
					time.Sleep(time.Until(message.at))
					if wait != nil {
						wait()
					}
					if ctx.Err() != nil || !next(message.message) {
						MessagePoolReturn(message.message)
					}
				}
			})
		}
		toRoute := func(out Route) func(message []byte) bool {
			return func(message []byte) bool {
				select {
				case out <- message:
					return true
				case <-ctx.Done():
					return false
				}
			}
		}

		// up: no queue, the phone's acknowledgements are small
		upIn, upOut := newRoute(), newRoute()
		up := make(chan arrival, 65536)
		workers.Go(func() {
			defer close(up)
			var latest time.Time
			for {
				select {
				case message := <-upIn:
					awake()
					if since := time.Since(start) - cell.ackHoldAt; 0 < cell.ackHoldFor && 0 <= since && since < cell.ackHoldFor {
						time.Sleep(cell.ackHoldFor - since)
					}
					at := time.Now().Add(cell.roundTrip / 2)
					if since := time.Since(start); 0 < cell.upDelay && cell.upDelayAt <= since && (cell.upDelayUntil == 0 || since < cell.upDelayUntil) {
						at = at.Add(cell.upDelay)
					}
					if at.Before(latest) {
						at = latest
					}
					latest = at
					up <- arrival{message, at}
				case <-ctx.Done():
					return
				}
			}
		})
		arrive(up, nil, toRoute(upOut))

		// down: the exit's link, one Gbit/s, then the platform and the line
		downIn, downOut := newRoute(), newRoute()
		hop := &slowLineHop{changed: make(chan struct{}), byteRate: cell.bitRate / 8}
		platform := make(chan arrival, 65536)
		workers.Go(func() {
			defer close(platform)
			for {
				select {
				case message := <-downIn:
					hop.lock.Lock()
					hop.exitLink += int64(len(message))
					hop.lock.Unlock()
					time.Sleep(time.Duration(float64(len(message)) / (1e9 / 8) * float64(time.Second)))
					platform <- arrival{message, time.Now().Add(cell.roundTrip / 10)}
				case <-ctx.Done():
					return
				}
			}
		})
		arrive(platform, nil, func(message []byte) bool {
			hop.add(message)
			return true
		})
		if 0 < cell.signalChangeEvery {
			workers.Go(func() {
				for {
					select {
					case <-time.After(cell.signalChangeEvery):
						exit.sendBuffer.networkQualityChanged(phone.ClientId(), time.Now())
					case <-ctx.Done():
						return
					}
				}
			})
		}
		if 0 < cell.otherByteCount {
			time.AfterFunc(cell.otherAt, func() {
				for sent := int64(0); sent < cell.otherByteCount; sent += int64(len(slowLineOtherMessage)) {
					hop.add(slowLineOtherMessage)
				}
			})
		}
		line := make(chan arrival, 65536)
		random := rand.New(rand.NewPCG(cell.lossSeed, 1))
		oneWay := cell.roundTrip/2 - cell.roundTrip/10
		workers.Go(func() {
			defer close(line)
			var latest time.Time
			// the connection takes more only once half of it is free, as the
			// connections in the full test do
			filling := true
			for {
				var message []byte
				var changed chan struct{}
				var byteRate float64
				func() {
					hop.lock.Lock()
					defer hop.lock.Unlock()
					if 0 < cell.bitRateAfter && cell.bitRateChangeAt <= time.Since(start) {
						hop.byteRate = cell.bitRateAfter / 8
					}
					byteRate = hop.byteRate
					if hop.router+hop.socket <= socketByteCount/2 {
						filling = true
					}
					if filling {
						if standing := min(hop.queueBytes, socketByteCount); standing == socketByteCount || standing < hop.queueBytes {
							filling = false
						}
						hop.socket = min(hop.queueBytes, socketByteCount)
					}
					hop.router = min(hop.queueBytes, int64(byteRate*cell.routerQueue.Seconds()))
					hop.socket = max(0, min(hop.socket, hop.queueBytes)-hop.router)
					if 0 < len(hop.queue) {
						message = hop.queue[0]
					} else {
						changed = hop.changed
					}
				}()
				if message == nil {
					select {
					case <-changed:
						continue
					case <-ctx.Done():
						return
					}
				}
				time.Sleep(time.Duration(float64(len(message)) / byteRate * float64(time.Second)))
				at := time.Now().Add(oneWay)
				for range (len(message) + 1399) / 1400 {
					if random.Float64() < cell.loss {
						// sent again after a round trip of this connection, behind
						// the router's queue
						hop.lock.Lock()
						standing := time.Duration(float64(hop.router) / byteRate * float64(time.Second))
						hop.lock.Unlock()
						at = time.Now().Add(3*oneWay + standing)
						break
					}
				}
				// one connection: what comes behind a lost packet waits for it
				if at.Before(latest) {
					at = latest
				}
				latest = at
				hop.lock.Lock()
				hop.queue[0] = nil
				hop.queue = hop.queue[1:]
				hop.queueBytes -= int64(len(message))
				hop.socket = max(0, hop.socket-int64(len(message)))
				hop.lock.Unlock()
				if isSlowLineOtherMessage(message) {
					if since := time.Since(start); ctx.Err() == nil && (cell.otherUntil == 0 || since < cell.otherUntil) {
						time.AfterFunc(cell.roundTrip, func() { hop.add(message) })
					}
					continue
				}
				select {
				case line <- arrival{message, at}:
				case <-ctx.Done():
					MessagePoolReturn(message)
					return
				}
			}
		})
		arrive(line, awake, toRoute(downOut))
		phone.RouteManager().UpdateTransport(&lanePacingTestTransport{transportId: NewId()}, []Route{upIn})
		exit.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{upOut})
		exit.RouteManager().UpdateTransport(&lanePacingTestTransport{transportId: NewId()}, []Route{downIn})
		phone.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{downOut})

		// the servers
		serve := func(origin net.Conn, port string) {
			switch port {
			case "53":
				question := make([]byte, questionByteCount)
				var writes sync.Mutex
				for {
					if _, err := io.ReadFull(origin, question); err != nil {
						return
					}
					workers.Go(func() {
						time.Sleep(serverDelay)
						writes.Lock()
						defer writes.Unlock()
						origin.Write(make([]byte, answerByteCount))
					})
				}
			case "443":
				// the handshake's round trip, then the page
				if _, err := io.ReadFull(origin, make([]byte, pageRequestByteCount)); err != nil {
					return
				}
				time.Sleep(serverDelay)
				origin.Write(make([]byte, answerByteCount))
				if _, err := io.ReadFull(origin, make([]byte, pageRequestByteCount)); err != nil {
					return
				}
				time.Sleep(serverDelay)
				origin.Write(make([]byte, pageAnswerByteCount))
				<-ctx.Done()
			default:
				for {
					if _, err := io.ReadFull(origin, make([]byte, pageRequestByteCount)); err != nil {
						return
					}
					content := make([]byte, 64*1024)
					for left := cell.downloadByteCount; 0 < left; {
						n, err := origin.Write(content[:min(left, len(content))])
						if err != nil {
							return
						}
						left -= n
					}
				}
			}
		}
		natSettings := DefaultLocalUserNatSettings()
		natSettings.Log = NewNoopLogger()
		natSettings.TcpBufferSettings.Log = NewNoopLogger()
		natSettings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
			DialContext: func(_ context.Context, _ string, address string) (net.Conn, error) {
				local, origin := net.Pipe()
				_, port, _ := net.SplitHostPort(address)
				workers.Go(func() {
					defer origin.Close()
					stop := context.AfterFunc(ctx, func() { origin.Close() })
					defer stop()
					serve(origin, port)
				})
				return local, nil
			},
		}
		nat := NewLocalUserNat(ctx, "a page beside downloads", natSettings)
		providerSettings := DefaultRemoteUserNatProviderSettings()
		providerSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
		provider := NewRemoteUserNatProvider(exit, nat, providerSettings)

		// the apps
		type appFlow struct {
			path     *IpPath
			next     uint32
			sent     uint32
			received int64
			// segments that arrived after a gap, their ends by their starts
			afterGap    map[uint32]uint32
			established chan struct{}
			progress    chan struct{}
		}
		var lock sync.Mutex
		flows := map[int]*appFlow{}
		acknowledge := make(chan int, 1024)
		waiting := map[int]bool{}
		downloaded := int64(0)
		receive := func(packet []byte) {
			path, payload, err := ParseIpPathWithPayload(packet)
			if err != nil || path.Protocol != IpProtocolTcp {
				t.Error("unexpected packet", err)
				return
			}
			lock.Lock()
			defer lock.Unlock()
			port := path.DestinationPort
			flow := flows[port]
			if flow == nil {
				return
			}
			if path.Syn {
				if flow.next == 0 {
					flow.next = path.SequenceNumber + 1
					close(flow.established)
				}
				return
			}
			if len(payload) == 0 || flow.next == 0 {
				return
			}
			start, end := path.SequenceNumber, path.SequenceNumber+uint32(len(payload))
			if held, ok := flow.afterGap[start]; !ok || 0 < int32(end-held) {
				flow.afterGap[start] = end
			}
			before := flow.next
			for advanced := true; advanced; {
				advanced = false
				for start, end := range flow.afterGap {
					if 0 < int32(start-flow.next) {
						continue
					}
					delete(flow.afterGap, start)
					if 0 < int32(end-flow.next) {
						flow.next, advanced = end, true
					}
				}
			}
			if progress := int64(flow.next - before); 0 < progress {
				flow.received += progress
				if downloadPort <= port && port < downloadPort+cell.downloadCount {
					downloaded += progress
				}
				close(flow.progress)
				flow.progress = make(chan struct{})
			}
			if !waiting[port] {
				waiting[port] = true
				acknowledge <- port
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
		parent := NewRemoteUserNatMultiClient(ctx, &testingEmptyMultiClientGenerator{},
			tcpRecoveryReceivePacketCallback(ReceivePacketFunction(nil), receive), tcpRecoveryNetworkProvideMode, multiSettings)
		selected := newPacketTransferTestChannel()
		selected.ctx, selected.log, selected.settings, selected.client = ctx, NewNoopLogger(), parent.settings, phone
		selected.healthy = true
		selected.args = &multiClientChannelArgs{Destination: RequireMultiHopId(exit.ClientId())}
		selected.clientReceivePacketCallback = parent.clientReceivePacket
		phone.AddReceiveCallback(selected.clientReceive)
		source := SourceId(NewId())
		send := func(packet []byte) {
			pooled := MessagePoolCopy(packet)
			if !parent.SendPacket(source, tcpRecoveryNetworkProvideMode, pooled, 5*time.Second) {
				MessagePoolReturn(pooled)
			}
		}
		workers.Go(func() {
			for {
				select {
				case port := <-acknowledge:
					lock.Lock()
					waiting[port] = false
					flow := flows[port]
					packet := downloadStartTestPacket(flow.path, flow.sent, flow.next, appWindow, tcpFlagAck, 0, nil)
					lock.Unlock()
					send(packet)
				case <-ctx.Done():
					return
				}
			}
		})
		open := func(port, serverPort int) *appFlow {
			path := &IpPath{Version: 4, Protocol: IpProtocolTcp,
				SourceIp: net.IPv4(192, 0, 2, 91), SourcePort: port,
				DestinationIp: net.IPv4(198, 51, 100, 92), DestinationPort: serverPort}
			flow := &appFlow{path: path, sent: 1001, afterGap: map[uint32]uint32{}, established: make(chan struct{}), progress: make(chan struct{})}
			lock.Lock()
			flows[port] = flow
			lock.Unlock()
			syn := downloadStartTestPacket(path, 1000, 0, 65535, tcpFlagSyn, slowLineAppWindowScale, nil)
			synPath, err := ParseIpPath(syn)
			if err != nil {
				t.Error(err)
				return flow
			}
			update, _, _ := parent.sendUpdate(synPath, flowPin{})
			update.client.Store(selected)
			parent.bindClientFlow(update, selected)
			// it is sent again after a second, two more, and so on, for a minute
			opened := false
			for wait := time.Second; !opened && ctx.Err() == nil && wait < time.Minute; wait *= 2 {
				send(syn)
				select {
				case <-flow.established:
					opened = true
				case <-time.After(wait):
				case <-ctx.Done():
				}
			}
			if !opened {
				return flow
			}
			lock.Lock()
			packet := downloadStartTestPacket(path, flow.sent, flow.next, appWindow, tcpFlagAck, 0, nil)
			lock.Unlock()
			send(packet)
			return flow
		}
		request := func(flow *appFlow, byteCount int) {
			lock.Lock()
			payload := make([]byte, byteCount)
			binary.BigEndian.PutUint32(payload, flow.sent)
			packet := downloadStartTestPacket(flow.path, flow.sent, flow.next, appWindow, tcpFlagAck, 0, payload)
			flow.sent += uint32(byteCount)
			lock.Unlock()
			send(packet)
		}
		// whether the flow received byteCount in all before the run's end
		await := func(flow *appFlow, byteCount int64) bool {
			for {
				lock.Lock()
				received, progress := flow.received, flow.progress
				lock.Unlock()
				if byteCount <= received {
					return true
				}
				select {
				case <-progress:
				case <-ctx.Done():
					return false
				}
			}
		}

		if cell.trace != nil {
			workers.Go(func() {
				for {
					select {
					case <-time.After(250 * time.Millisecond):
					case <-ctx.Done():
						return
					}
					var reading slowLineReading
					func() {
						exit.sendBuffer.mutex.Lock()
						defer exit.sendBuffer.mutex.Unlock()
						for sequence := range exit.sendBuffer.sendSequencesByDestination[phone.ClientId()] {
							_, byteCount := sequence.resendQueue.QueueSize()
							reading.unacknowledged += byteCount
							if admission := sequence.packAdmission; admission != nil {
								func() {
									admission.mutex.Lock()
									defer admission.mutex.Unlock()
									reading.queued += admission.count
									reading.outside += len(admission.waiters)
								}()
							}
							reading.outside += int(sequence.resendCapacityUnavailable.waiterCount.Load())
							if budget := sequence.resendQueue.budget; budget != nil {
								reading.held = budget.admissionRoot().HeldByteCount()
							}
							if line := sequence.windowLine.Load(); line != nil {
								_, bounded := line.bound(exit.feedbackTime(time.Now()), sequence.sendBufferSettings.windowLineSilence)
								reading.lineBound = reading.lineBound || bounded
							}
						}
					}()
					hop.lock.Lock()
					reading.exitLink = hop.exitLink
					reading.router = hop.router
					reading.platformSocket = hop.socket
					reading.platformQueue = hop.queueBytes - hop.router - hop.socket
					hop.lock.Unlock()
					reading.lineAndPhone = int64(reading.unacknowledged) - reading.exitLink - reading.router - reading.platformSocket - reading.platformQueue
					lock.Lock()
					reading.downloaded = downloaded
					lock.Unlock()
					cell.trace(time.Since(start), reading)
					if since := time.Since(start) - cell.sleepAt; 0 < cell.sleepFor && time.Second < since && since < cell.sleepFor &&
						reading.unacknowledged == 0 && result.releasedAt == 0 {
						result.releasedAt = since
					}
				}
			})
		}

		dns := open(dnsPort, 53)
		var tasks sync.WaitGroup
		result.downloads = make([]time.Duration, cell.downloadCount)
		result.again = make([]time.Duration, cell.downloadCount)
		var first sync.WaitGroup
		first.Add(cell.downloadCount)
		for i := range cell.downloadCount {
			tasks.Go(func() {
				begin := time.Now()
				flow := open(downloadPort+i, 8000+i)
				request(flow, pageRequestByteCount)
				result.downloads[i], result.again[i] = -1, -1
				if await(flow, int64(cell.downloadByteCount)) {
					result.downloads[i] = time.Since(begin)
				}
				first.Done()
				if 0 < cell.againAfter {
					first.Wait()
					select {
					case <-time.After(cell.againAfter):
					case <-ctx.Done():
						return
					}
					begin = time.Now()
					request(flow, pageRequestByteCount)
					if await(flow, 2*int64(cell.downloadByteCount)) {
						result.again[i] = time.Since(begin)
					}
				}
			})
		}
		result.firstByte = -1
		result.names = slices.Repeat([]time.Duration{-1}, cell.pageNameCount)
		if 0 < cell.pageAt {
			tasks.Go(func() {
				select {
				case <-time.After(cell.pageAt):
				case <-ctx.Done():
					return
				}
				begin := time.Now()
				tasks.Go(func() {
					page := open(pagePort, 443)
					request(page, pageRequestByteCount)
					if !await(page, answerByteCount) {
						return
					}
					request(page, pageRequestByteCount)
					if await(page, answerByteCount+1) {
						result.firstByte = time.Since(begin)
					}
				})
				for range cell.pageNameCount {
					request(dns, questionByteCount)
				}
				for i := range cell.pageNameCount {
					if !await(dns, int64(i+1)*answerByteCount) {
						return
					}
					result.names[i] = time.Since(begin)
				}
			})
		}
		limit := time.AfterFunc(cell.limit, cancel)
		tasks.Wait()
		limit.Stop()
		cancel()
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
		for _, message := range hop.queue {
			if !isSlowLineOtherMessage(message) {
				MessagePoolReturn(message)
			}
		}
		for _, route := range routes {
			for len(route) != 0 {
				MessagePoolReturn(<-route)
			}
		}
	})
	return
}
