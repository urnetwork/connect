package connect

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

	"github.com/urnetwork/connect/v2026/protocol"
)

// Builds one TCP packet of the app, IPv4 or IPv6, with a full checksum. A SYN
// offers segments of 1400 bytes and windowScale.
func downloadStartTestPacket(path *IpPath, sequence, ack uint32, window uint16, flags byte, windowScale int, payload []byte) []byte {
	options := []byte{}
	if flags&tcpFlagSyn != 0 && 0 <= windowScale {
		options = []byte{2, 4, 1400 >> 8, 1400 & 0xff, 3, 3, byte(windowScale), 1}
	}
	tcp := make([]byte, TcpHeaderSizeWithoutExtensions+len(options)+len(payload))
	binary.BigEndian.PutUint16(tcp[0:], uint16(path.SourcePort))
	binary.BigEndian.PutUint16(tcp[2:], uint16(path.DestinationPort))
	binary.BigEndian.PutUint32(tcp[4:], sequence)
	binary.BigEndian.PutUint32(tcp[8:], ack)
	tcp[12] = byte((TcpHeaderSizeWithoutExtensions+len(options))/4) << 4
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:], window)
	copy(tcp[TcpHeaderSizeWithoutExtensions:], options)
	copy(tcp[TcpHeaderSizeWithoutExtensions+len(options):], payload)
	binary.BigEndian.PutUint16(tcp[16:], ipPathTransportChecksum(path, ipProtocolNumberTcp, tcp))
	if path.Version == 6 {
		packet := make([]byte, Ipv6HeaderSize, Ipv6HeaderSize+len(tcp))
		packet[0], packet[6], packet[7] = 0x60, byte(ipProtocolNumberTcp), 64
		binary.BigEndian.PutUint16(packet[4:], uint16(len(tcp)))
		copy(packet[8:24], path.SourceIp.To16())
		copy(packet[24:40], path.DestinationIp.To16())
		return append(packet, tcp...)
	}
	packet := make([]byte, Ipv4HeaderSizeWithoutExtensions, Ipv4HeaderSizeWithoutExtensions+len(tcp))
	packet[0], packet[8], packet[9] = 0x45, 64, byte(ipProtocolNumberTcp)
	binary.BigEndian.PutUint16(packet[2:], uint16(Ipv4HeaderSizeWithoutExtensions+len(tcp)))
	copy(packet[12:16], path.SourceIp.To4())
	copy(packet[16:20], path.DestinationIp.To4())
	binary.BigEndian.PutUint16(packet[10:], checksumFinish(checksumAdd(0, packet[:Ipv4HeaderSizeWithoutExtensions])))
	return append(packet, tcp...)
}

// Four downloads that start together put all the apps' windows allow in line at
// the exit within a round trip. What a page asks for then comes behind it.
func TestPageAnswerDoesNotWaitBehindStartingDownloads(t *testing.T) {
	standing, wait := pageAnswerBesideStartingDownloads(t)
	t.Logf("%d KiB of the downloads came before the page's answer, %s after its request", standing/1024, wait)
	// two first windows for each of the four
	if want := 4 * 2 * DefaultMultiClientSettings().DownloadStartWindowByteCount; want <= 0 || want < standing {
		t.Fatalf("%d KiB of the downloads came before the page's answer, want at most %d", standing/1024, want/1024)
	}
}

// Real multi client, Transfer, provider and NAT. Virtual time, one H1-typed
// route with 24 Mbit/s and 60 ms round trip. A page's connection is open when
// four downloads start that never pause, and asks once each of them received
// its first bytes. Returns what the downloads received between the page's
// request and its answer.
func pageAnswerBesideStartingDownloads(t *testing.T) (standing ByteCount, wait time.Duration) {
	const linkByteRate = 24e6 / 8
	const oneWay = 30 * time.Millisecond
	const downloadCount = 4
	const pagePort = 45000
	const windowScale = 8
	const appWindow = uint16(1536 * 1024 >> windowScale)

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
			return NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		}
		phone, exit := newClient(32, mib(32), mib(2)), newClient(256, mib(128), mib(2))
		phone.ContractManager().AddNoContractPeer(exit.ClientId())
		exit.ContractManager().AddNoContractPeer(phone.ClientId())

		// one line per direction: each message leaves at the link's rate and
		// arrives oneWay later
		routes := []Route{}
		link := func(byteRate float64) (Route, Route) {
			in, out := make(Route, 32), make(Route, 32)
			type arrival struct {
				message []byte
				at      time.Time
			}
			line := make(chan arrival, 4096)
			routes = append(routes, in, out)
			workers.Go(func() {
				defer close(line)
				for {
					select {
					case message := <-in:
						if 0 < byteRate {
							time.Sleep(time.Duration(float64(len(message)) / byteRate * float64(time.Second)))
						}
						line <- arrival{message, time.Now().Add(oneWay)}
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
		upIn, upOut := link(0)
		downIn, downOut := link(linkByteRate)
		phone.RouteManager().UpdateTransport(&lanePacingTestTransport{transportId: NewId()}, []Route{upIn})
		exit.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{upOut})
		exit.RouteManager().UpdateTransport(&lanePacingTestTransport{transportId: NewId()}, []Route{downIn})
		phone.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{downOut})

		// the servers: a download never ends, the page answers one request
		natSettings := DefaultLocalUserNatSettings()
		natSettings.Log = NewNoopLogger()
		natSettings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
			DialContext: func(_ context.Context, _ string, address string) (net.Conn, error) {
				local, origin := net.Pipe()
				_, port, _ := net.SplitHostPort(address)
				workers.Go(func() {
					defer origin.Close()
					stop := context.AfterFunc(ctx, func() { origin.Close() })
					defer stop()
					if port == "443" {
						if _, err := io.ReadFull(origin, make([]byte, 300)); err == nil {
							origin.Write(make([]byte, 4096))
						}
						<-ctx.Done()
						return
					}
					for content := make([]byte, 64*1024); ; {
						if _, err := origin.Write(content); err != nil {
							return
						}
					}
				})
				return local, nil
			},
		}
		nat := NewLocalUserNat(ctx, "downloads beside a page", natSettings)
		providerSettings := DefaultRemoteUserNatProviderSettings()
		providerSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
		provider := NewRemoteUserNatProvider(exit, nat, providerSettings)

		// the app
		type appFlow struct {
			path        *IpPath
			next        uint32
			sent        uint32
			received    ByteCount
			established chan struct{}
		}
		var lock sync.Mutex
		flows := map[int]*appFlow{}
		acknowledge := make(chan int, 64)
		waiting := map[int]bool{}
		var downloaded ByteCount
		answered := make(chan ByteCount, 1)
		started := make(chan struct{}, downloadCount)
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
			if path.Syn {
				if flow.next == 0 {
					flow.next = path.SequenceNumber + 1
					close(flow.established)
				}
				return
			}
			if len(payload) == 0 || path.SequenceNumber != flow.next {
				return
			}
			flow.next += uint32(len(payload))
			if port == pagePort {
				if flow.received == 0 {
					answered <- downloaded
				}
			} else {
				if flow.received == 0 {
					started <- struct{}{}
				}
				downloaded += ByteCount(len(payload))
			}
			flow.received += ByteCount(len(payload))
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
			flow := &appFlow{path: path, sent: 1001, established: make(chan struct{})}
			lock.Lock()
			flows[port] = flow
			lock.Unlock()
			syn := downloadStartTestPacket(path, 1000, 0, 65535, tcpFlagSyn, windowScale, nil)
			synPath, err := ParseIpPath(syn)
			if err != nil {
				t.Error(err)
				return flow
			}
			update, _, _ := parent.sendUpdate(synPath, flowPin{})
			update.client.Store(selected)
			parent.bindClientFlow(update, selected)
			send(syn)
			select {
			case <-flow.established:
			case <-time.After(20 * time.Second):
				t.Errorf("connection %d did not open", port)
			}
			lock.Lock()
			packet := downloadStartTestPacket(path, flow.sent, flow.next, appWindow, tcpFlagAck, 0, nil)
			lock.Unlock()
			send(packet)
			return flow
		}

		page := open(pagePort, 443)
		var opening sync.WaitGroup
		for i := range downloadCount {
			opening.Go(func() { open(44000+i, 8000+i) })
		}
		opening.Wait()
		for range downloadCount {
			<-started
		}
		lock.Lock()
		before := downloaded
		request := downloadStartTestPacket(page.path, page.sent, page.next, appWindow, tcpFlagAck, 0, make([]byte, 300))
		page.sent += 300
		lock.Unlock()
		requestTime := time.Now()
		send(request)
		select {
		case after := <-answered:
			standing, wait = after-before, time.Since(requestTime)
		case <-time.After(30 * time.Second):
			t.Error("the page got no answer")
		}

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
		for _, route := range routes {
			for len(route) != 0 {
				MessagePoolReturn(<-route)
			}
		}
	})
	return
}

// The checksum repaired in place equals the full one, whatever the packet.
func TestSetTcpWindowRepairsChecksum(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for i := range 20000 {
		address := func(version int) net.IP {
			b := make([]byte, 16)
			for k := range b {
				b[k] = byte(random.Uint32())
			}
			if version == 4 {
				return net.IP(b[:4])
			}
			return net.IP(b)
		}
		version := 4 + 2*(i%2)
		path := &IpPath{Version: version, Protocol: IpProtocolTcp,
			SourceIp: address(version), SourcePort: int(random.Uint32N(65536)),
			DestinationIp: address(version), DestinationPort: int(random.Uint32N(65536))}
		payload := make([]byte, random.IntN(64))
		for k := range payload {
			payload[k] = byte(random.Uint32())
		}
		sequence, ack, window := random.Uint32(), random.Uint32(), uint16(random.Uint32())
		packet := downloadStartTestPacket(path, sequence, ack, uint16(random.Uint32()), tcpFlagAck, 0, payload)
		want := downloadStartTestPacket(path, sequence, ack, window, tcpFlagAck, 0, payload)
		if !setTcpWindow(packet, window) {
			t.Fatal("not a TCP packet")
		}
		// one's complement has two zeros; both verify
		offset := len(packet) - len(payload) - TcpHeaderSizeWithoutExtensions
		got, full := binary.BigEndian.Uint16(packet[offset+16:]), binary.BigEndian.Uint16(want[offset+16:])
		if got != full && !(got == 0xffff && full == 0 || got == 0 && full == 0xffff) {
			t.Fatalf("packet %d (IPv%d): checksum %04x, want %04x", i, version, got, full)
		}
		binary.BigEndian.PutUint16(packet[offset+16:], full)
		if string(packet) != string(want) {
			t.Fatalf("packet %d (IPv%d): more than the window and checksum changed", i, version)
		}
	}
}

// The app's window counts in the unit its own SYN chose, whatever unit the
// exit chose for its side: here 64 bytes and 512.
func TestDownloadStartCountsInTheAppsScale(t *testing.T) {
	for _, scales := range [][2]int{{6, 9}, {9, 6}} {
		parent, update, client := tcpRecoveryUnitFlow(t, 1000)
		// the connection that had these addresses before was past its start
		update.downloadStartWindow = 0xffff
		syn := tcpRecoveryUnitScalePacket(t, groupRecoveryPacket(2000, 0, 2, tcpFlagSyn, nil), scales[0])
		group := &parsedPacketGroup{ipPath: syn.ipPath, packets: []parsedPacket{*syn}}
		if !group.prepareCollapseAdmission(update, parent) {
			t.Fatal("the connection request was not prepared")
		}
		reply := tcpRecoveryUnitScalePacket(t, groupRecoveryPacket(899, 2001, 4096, tcpFlagSyn|tcpFlagAck, nil), scales[1])
		update.markReceivedInbound(client, tcpControlFromIpPath(reply.ipPath))
		update.commitSequenceGroupForClient(group, client)
		// the connection received nothing yet: one ACK for its first bytes
		settings := DefaultMultiClientSettings()
		ack := groupRecoveryParsed(t, groupRecoveryPacket(2001, 900, 65535, tcpFlagAck, nil))
		update.limitDownloadStart(settings, &parsedPacketGroup{ipPath: ack.ipPath, packets: []parsedPacket{*ack}})
		path, err := ParseIpPath(ack.packet)
		if err != nil {
			t.Fatal(err)
		}
		if want := uint16(settings.DownloadStartWindowByteCount >> scales[0]); path.TcpWindowSize != want {
			t.Fatalf("app scale %d, exit scale %d: window %d, want %d", scales[0], scales[1], path.TcpWindowSize, want)
		}
	}
}

// Whatever a connection receives and the app allows, the exit is never offered
// more than the app offers or an edge below the last one, never nothing where
// the app offers something, and a repeat always says the same. Once the
// connection has received more than any window says, the app's stands, also when
// the numbers come round.
func TestDownloadStartOnlyEverLowersTheAppsWindow(t *testing.T) {
	settings := DefaultMultiClientSettings()
	random := rand.New(rand.NewPCG(3, 4))
	path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(192, 0, 2, 1), DestinationIp: net.IPv4(198, 51, 100, 1), SourcePort: 40000, DestinationPort: 443}
	for run := range 200 {
		scale := uint8(random.UintN(15))
		first := random.Uint32()
		update := &multiClientChannelUpdate{sequenceRecovery: tcpCollapseRecovery{peerSeen: true, peerSynSequence: first - 1, windowScale: scale, windowScaleEnabled: true}}
		windows := func(ack uint32, appWindow uint16, count int) (said []uint16) {
			group := &parsedPacketGroup{}
			for range count {
				packet := downloadStartTestPacket(path, 1, ack, appWindow, tcpFlagAck, -1, nil)
				packetPath, err := ParseIpPath(packet)
				if err != nil {
					t.Fatal(err)
				}
				group.packets = append(group.packets, parsedPacket{packet: packet, ipPath: packetPath})
			}
			group.ipPath = group.packets[0].ipPath
			offer := update.limitDownloadStart(settings, group)
			for index := range group.packets {
				said = append(said, binary.BigEndian.Uint16(group.packets[index].packet[Ipv4HeaderSizeWithoutExtensions+14:]))
			}
			// it left
			update.commitLimitedGroup(offer, group, nil, nil)
			return
		}
		received, edge, appEdge := int64(0), int64(0), int64(0)
		started := int64(0xffff) << scale
		for step := 0; received < 5<<30; step++ {
			if started < received && received < 5<<30-1<<20 && step%10 == 0 {
				// on, to where the numbers come round
				skipped := min(random.Int64N(1<<30), 5<<30-1<<20-received)
				received, edge, appEdge = received+skipped, edge+skipped, appEdge+skipped
			}
			ack := first + uint32(received)
			// an app takes nothing back either
			appWindow := uint16(min(0xffff, max(0, (appEdge-received+1<<scale-1)>>scale)+int64(random.UintN(3000))))
			appEdge = max(appEdge, received+int64(appWindow)<<scale)
			said := windows(ack, appWindow, 1+random.IntN(3))
			said = append(said, windows(ack, appWindow, 1)...)
			for _, window := range said {
				if window != said[0] {
					t.Fatalf("run %d: a repeat at %d says %d, the first one %d", run, received, window, said[0])
				}
			}
			allowed := int64(said[0]) << scale
			switch {
			case appWindow < said[0]:
				t.Fatalf("run %d: window %d at %d, the app's is %d", run, said[0], received, appWindow)
			case said[0] == 0 && appWindow != 0:
				t.Fatalf("run %d: a closed window at %d, the app's is %d", run, received, appWindow)
			case received+allowed < edge:
				t.Fatalf("run %d: the edge moves back from %d to %d", run, edge, received+allowed)
			case said[0] < appWindow && allowed < max(int64(settings.DownloadStartWindowByteCount), received):
				t.Fatalf("run %d: %d bytes allowed at %d", run, allowed, received)
			case int64(0xffff)<<scale <= received && said[0] != appWindow:
				t.Fatalf("run %d: window %d at %d after the start, the app's is %d", run, said[0], received, appWindow)
			}
			if appWindow != 0 && random.IntN(3) == 0 {
				// the app reads, and says so with the same number
				read := uint16(min(0xffff, int(appWindow)+random.IntN(3000)))
				next := windows(ack, read, 2)
				if next[0] != next[1] || read < next[0] || next[0] < said[0] || said[0] < appWindow && said[0]+1 < next[0] ||
					next[0] == said[0] && read != appWindow && said[0] != read {
					t.Fatalf("run %d: the app's window goes from %d to %d at %d, the exit's from %d to %d", run, appWindow, read, received, said[0], next)
				}
				appEdge = max(appEdge, received+int64(read)<<scale)
				allowed = int64(next[0]) << scale
			}
			edge = received + allowed
			received += random.Int64N(max(2, allowed+1))
			if said[0] == 0 {
				received++
				appEdge = max(appEdge, received)
				edge = max(edge, received)
			}
		}
	}
}

// An app that reads says a new window for the same number, again and again. Each
// is news to the exit, not a repeat, so it sends nothing twice.
func TestDownloadStartKeepsWindowUpdatesFromLookingLikeRepeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			segmentByteCount = 4 // the fixture's
			windowScale      = 2 // a window counts segments
			startByteCount   = 2 * segmentByteCount
			updateCount      = 4
		)
		f := newNativeDuplicateAckFixtureWithWindow(t, false, startByteCount)
		defer f.close()
		f.parent.settings.DownloadStartWindowByteCount = startByteCount
		f.update.stateLock.Lock()
		f.update.sequenceRecovery.windowScale, f.update.sequenceRecovery.windowScaleEnabled = windowScale, true
		f.update.stateLock.Unlock()
		sequence := f.providerSequence.Load()
		sequence.mutex.Lock()
		sequence.receiveWindowScale = windowScale
		sequence.mutex.Unlock()
		f.consumer.stateLock.Lock()
		base := f.consumer.next
		f.consumer.stateLock.Unlock()
		var writer sync.WaitGroup
		writer.Go(func() { f.origin.Write(make([]byte, 12*segmentByteCount)) })
		// what arrived, each segment once
		arrived := func(when string, want int, wantRepeats int) {
			t.Helper()
			synctest.Wait()
			f.consumer.stateLock.Lock()
			packets, next := f.consumer.packets, f.consumer.next-base
			f.consumer.stateLock.Unlock()
			sequence.mutex.Lock()
			repeats := sequence.returnDuplicateAcks
			sequence.mutex.Unlock()
			if packets != want || next != uint32(want*segmentByteCount) || int(repeats) != wantRepeats {
				t.Fatalf("%s: %d packets with %d bytes arrived and the exit counted %d repeats, want %d with %d and %d",
					when, packets, next, repeats, want, want*segmentByteCount, wantRepeats)
			}
		}
		say := func(ack uint32, windows ...uint16) {
			packets := [][]byte{}
			for _, window := range windows {
				packets = append(packets, MessagePoolCopy(groupRecoveryPacket(f.initial+1, base+ack, window, tcpFlagAck, nil)))
			}
			if f.parent.SendNativePacketBatch(SourceId(f.sender.ClientId()), protocol.ProvideMode_Network, packets, 0) != len(windows) {
				t.Fatalf("an acknowledgement of byte %d was refused", ack)
			}
		}
		arrived("first window", 2, 0)
		say(segmentByteCount, 4096)
		arrived("first acknowledgement", 3, 0)
		for index := range uint16(updateCount) {
			say(segmentByteCount, 5120+1024*index)
			arrived("window update", 4+int(index), 0)
		}
		// several of them in one group
		say(2*segmentByteCount, 5120, 6144, 7168, 8192)
		arrived("window updates in one group", 11, 0)
		// a repeat stays one
		say(2*segmentByteCount, 8192)
		arrived("repeat", 11, 1)
		f.origin.Close()
		writer.Wait()
	})
}

// The app allowed less than the start, or nothing, and then opens its window for
// the same number. That is news to the exit, and the download goes on at once.
func TestDownloadStartTellsWhenTheAppsSmallWindowOpens(t *testing.T) {
	const (
		segmentByteCount = 4 // the fixture's
		windowScale      = 2 // a window counts segments
		startByteCount   = 2 * segmentByteCount
	)
	for _, small := range []uint16{0, 1} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeDuplicateAckFixtureWithWindow(t, false, startByteCount)
			defer f.close()
			f.parent.settings.DownloadStartWindowByteCount = startByteCount
			f.update.stateLock.Lock()
			f.update.sequenceRecovery.windowScale, f.update.sequenceRecovery.windowScaleEnabled = windowScale, true
			f.update.stateLock.Unlock()
			sequence := f.providerSequence.Load()
			sequence.mutex.Lock()
			sequence.receiveWindowScale = windowScale
			sequence.mutex.Unlock()
			f.consumer.stateLock.Lock()
			base := f.consumer.next
			f.consumer.stateLock.Unlock()
			var writer sync.WaitGroup
			writer.Go(func() { f.origin.Write(make([]byte, 8*4)) })
			startTime := time.Now()
			for _, step := range []struct {
				window uint16
				next   uint32
			}{
				{small, startByteCount + uint32(small)<<windowScale},
				{4096, 2 * startByteCount},
				// lowered as the one before, so one unit larger
				{8192, 2*startByteCount + 1<<windowScale},
			} {
				synctest.Wait()
				packet := MessagePoolCopy(groupRecoveryPacket(f.initial+1, base+startByteCount, step.window, tcpFlagAck, nil))
				if f.parent.SendNativePacketBatch(SourceId(f.sender.ClientId()), protocol.ProvideMode_Network, [][]byte{packet}, 0) != 1 {
					t.Fatalf("the window of %d was refused", step.window)
				}
				synctest.Wait()
				f.consumer.stateLock.Lock()
				next := f.consumer.next - base
				f.consumer.stateLock.Unlock()
				if next != step.next || !time.Now().Equal(startTime) {
					t.Fatalf("app window %d, then %d: %d bytes arrived after %v, want %d at once", small, step.window, next, time.Since(startTime), step.next)
				}
			}
			f.origin.Close()
			writer.Wait()
		})
	}
}

// A sender whose packet finds no room keeps it, and may send it another way. It
// gets it back as the app wrote it.
func TestDownloadStartGivesARefusedPacketBackAsItWas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newNativeDuplicateAckFixture(t, false)
		defer f.close()
		f.parent.settings.DownloadStartWindowByteCount = 8
		f.update.stateLock.Lock()
		// the fixture's connection counts its window in bytes
		f.update.sequenceRecovery.windowScale, f.update.sequenceRecovery.windowScaleEnabled = 0, true
		f.update.stateLock.Unlock()
		f.consumer.stateLock.Lock()
		base := f.consumer.next
		f.consumer.stateLock.Unlock()
		synctest.Wait()
		makeRoom := fillNativeAckLane(f)
		defer makeRoom()
		want := groupRecoveryPacket(f.initial+1, base, 9000, tcpFlagAck, nil)
		packet := MessagePoolCopy(want)
		offered := uint16(0)
		f.selected.beforeGroupCompletionForTest = func() {
			offered = binary.BigEndian.Uint16(packet[Ipv4HeaderSizeWithoutExtensions+14:])
		}
		f.laneFull.Store(true)
		if f.parent.SendPacket(SourceId(f.sender.ClientId()), protocol.ProvideMode_Network, packet, 0) {
			t.Fatal("the packet found room in a full lane")
		}
		f.laneFull.Store(false)
		if offered != 8 {
			t.Fatalf("the refused packet was offered with a window of %d, want 8", offered)
		}
		if string(packet) != string(want) {
			t.Fatal("the packet that was not sent differs from the app's")
		}
		MessagePoolReturn(packet)
	})
}

// The exit never saw a packet that the device had no room for, so that packet
// does not change what the app's next repeat looks like there. Real native entry,
// Transfer and exit: the exit has two repeats, the device refuses one or two new
// windows and then the third repeat, and that one leaves when there is room. The
// exit takes it for the third and sends the lost segment at once, as without the
// limit.
func TestDownloadStartRepeatAfterARefusedWindowIsStillARepeat(t *testing.T) {
	const (
		windowScale = 2
		appWindow   = 4096
		want        = "abcdefghijklmnop"
	)
	for _, c := range []struct {
		startByteCount ByteCount
		refused        []uint16
	}{
		{0, []uint16{2 * appWindow}},
		{ByteCount(len(want)), []uint16{2 * appWindow}},
		{ByteCount(len(want)), []uint16{2 * appWindow, 2 * appWindow}},
		{ByteCount(len(want)), []uint16{2 * appWindow, 3 * appWindow}},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeDuplicateAckFixtureWithWindow(t, true, appWindow)
			defer f.close()
			f.parent.settings.DownloadStartWindowByteCount = c.startByteCount
			f.update.stateLock.Lock()
			f.update.sequenceRecovery.windowScale, f.update.sequenceRecovery.windowScaleEnabled = windowScale, true
			f.update.stateLock.Unlock()
			sequence := f.providerSequence.Load()
			sequence.mutex.Lock()
			sequence.receiveWindowScale = windowScale
			sequence.mutex.Unlock()
			f.consumer.stateLock.Lock()
			base := f.consumer.base
			f.consumer.stateLock.Unlock()
			say := func(window uint16, taken bool) {
				if f.offer(groupRecoveryPacket(f.initial+1, base, window, tcpFlagAck, nil)) != taken {
					t.Fatalf("the window of %d: taken is not %t", window, taken)
				}
				synctest.Wait()
			}
			// the first one with the scale
			say(appWindow, true)
			if _, err := f.origin.Write([]byte(want)); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			lostTime := time.Now()
			say(appWindow, true)
			say(appWindow, true)
			makeRoom := fillNativeAckLane(f)
			f.laneFull.Store(true)
			for _, window := range c.refused {
				say(window, false)
			}
			say(appWindow, false)
			f.laneFull.Store(false)
			makeRoom()
			synctest.Wait()
			f.consumer.stateLock.Lock()
			received := f.consumer.received
			f.consumer.stateLock.Unlock()
			if received != want || !time.Now().Equal(lostTime) {
				sequence.mutex.Lock()
				repeats, window := sequence.returnDuplicateAcks, sequence.returnAckWindow
				sequence.mutex.Unlock()
				t.Errorf("limit %d, refused %v: the app has %q after its third repeat, want %q: the exit counts %d repeats, the last window is %d", c.startByteCount, c.refused, received, want, repeats, window)
			}
		})
	}
}

// Real native entry, retry, Transfer and exit: the app loses a segment, the device
// has no room for its new window, and the retry of that one meets the app's repeats.
// The exit takes the app's third repeat for the third and sends the segment at once.
func TestDownloadStartRepeatBesideTheRetryIsStillARepeat(t *testing.T) {
	const (
		windowScale = 2
		appWindow   = 4096
		want        = "abcdefghijklmnop"
	)
	type fixture struct {
		*nativeDuplicateAckFixture
		say func(window uint16, taken bool)
	}
	for _, c := range []struct {
		name string
		// how often the app repeats before the new window
		before int
		// the lane's answer to the retry, and the app meanwhile
		retry func(f *fixture, send func() (bool, error)) (bool, error)
		after []uint16
	}{
		{"the retry left before the repeats", 0,
			func(_ *fixture, send func() (bool, error)) (bool, error) { return send() },
			[]uint16{2 * appWindow, 2 * appWindow, 2 * appWindow}},
		{"the first repeat leaves before the retry returns", 0,
			func(f *fixture, send func() (bool, error)) (bool, error) {
				taken, err := send()
				f.say(2*appWindow, true)
				return taken, err
			},
			[]uint16{2 * appWindow, 2 * appWindow}},
		{"the retry is refused again", 2,
			func(*fixture, func() (bool, error)) (bool, error) { return false, nil },
			[]uint16{appWindow}},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := &fixture{nativeDuplicateAckFixture: newNativeDuplicateAckFixtureWithWindow(t, true, appWindow)}
			defer f.close()
			f.parent.settings.DownloadStartWindowByteCount = ByteCount(len(want))
			f.update.stateLock.Lock()
			f.update.sequenceRecovery.windowScale, f.update.sequenceRecovery.windowScaleEnabled = windowScale, true
			f.update.stateLock.Unlock()
			sequence := f.providerSequence.Load()
			sequence.mutex.Lock()
			sequence.receiveWindowScale = windowScale
			sequence.mutex.Unlock()
			f.consumer.stateLock.Lock()
			base := f.consumer.base
			f.consumer.stateLock.Unlock()
			f.say = func(window uint16, taken bool) {
				if f.offer(groupRecoveryPacket(f.initial+1, base, window, tcpFlagAck, nil)) != taken {
					t.Errorf("%s: the window of %d: taken is not %t", c.name, window, taken)
				}
			}
			say := func(window uint16, taken bool) {
				f.say(window, taken)
				synctest.Wait()
			}
			// the first one with the scale
			say(appWindow, true)
			if _, err := f.origin.Write([]byte(want)); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			lostTime := time.Now()
			for range c.before {
				say(appWindow, true)
			}
			makeRoom := fillNativeAckLane(f.nativeDuplicateAckFixture)
			f.laneFull.Store(true)
			say(2*appWindow, false)
			f.laneFull.Store(false)
			retries := 0
			f.selected.sendGroupForTest = func(group *parsedPacketGroup, timeout time.Duration, ack bool) (bool, error) {
				f.selected.sendGroupForTest = nil
				if group.nativeAckRetry == nil || !group.nativeAckRetry.replay {
					t.Errorf("%s: the app's packet came before the retry", c.name)
				}
				retries++
				return c.retry(f, func() (bool, error) { return f.selected.SendGroupDetailedWithAck(group, timeout, ack) })
			}
			makeRoom()
			synctest.Wait()
			if retries != 1 {
				t.Fatalf("%s: %d retries, want 1", c.name, retries)
			}
			for _, window := range c.after {
				say(window, true)
			}
			f.consumer.stateLock.Lock()
			received := f.consumer.received
			f.consumer.stateLock.Unlock()
			if received != want || !time.Now().Equal(lostTime) {
				sequence.mutex.Lock()
				repeats, window := sequence.returnDuplicateAcks, sequence.returnAckWindow
				sequence.mutex.Unlock()
				t.Errorf("%s: the app has %q after its third repeat, want %q: the exit counts %d repeats, the last window is %d", c.name, received, want, repeats, window)
			}
		})
	}
}

// How the limit learns that a group left: the lane takes it, or its send returns.
var downloadStartGroupLeft = map[string]func(update *multiClientChannelUpdate, offer downloadStartOffer, group *parsedPacketGroup){
	"the lane took it": func(update *multiClientChannelUpdate, _ downloadStartOffer, group *parsedPacketGroup) {
		update.stateLock.Lock()
		defer update.stateLock.Unlock()
		group.observeCollapseAdmissionWithLock(false)
	},
	"its send returned": func(update *multiClientChannelUpdate, offer downloadStartOffer, group *parsedPacketGroup) {
		update.commitLimitedGroup(offer, group, nil, nil)
	},
}

// Only what left moves the limit, and never back, in whatever order the offers of
// a connection leave: the app's sends and the retry of a refused acknowledgement
// can be under way at the same time.
func TestDownloadStartLimitIsTheLargestThatLeft(t *testing.T) {
	const (
		windowScale = 2
		startWindow = 4 // in units
		first       = 900
	)
	settings := DefaultMultiClientSettings()
	settings.DownloadStartWindowByteCount = startWindow << windowScale
	type offered struct {
		ack       uint32
		appWindow uint16
		window    uint16 // that it is offered with
	}
	for _, test := range []struct {
		name   string
		offers []offered
		left   []int // indexes into offers, in their order
		want   uint16
	}{
		{"a new window is refused", []offered{{0, 8192, 5}}, nil, 4},
		{"a new window left", []offered{{0, 8192, 5}}, []int{0}, 5},
		{"more data is refused", []offered{{40, 4096, 10}}, nil, 4},
		{"all are refused", []offered{{0, 8192, 5}, {40, 4096, 10}, {80, 4096, 20}}, nil, 4},
		{"the end of the limit is refused", []offered{{1 << 20, 0xffff, 0xffff}}, nil, 4},
		{"the larger one is refused", []offered{{0, 8192, 5}, {40, 4096, 10}}, []int{0}, 5},
		{"the smaller one is refused", []offered{{0, 8192, 5}, {40, 4096, 10}}, []int{1}, 10},
		{"the smaller one left last", []offered{{0, 8192, 5}, {40, 4096, 10}}, []int{1, 0}, 10},
		{"one new window is offered twice", []offered{{0, 8192, 5}, {0, 8192, 5}}, []int{0, 1}, 5},
	} {
		for how, left := range downloadStartGroupLeft {
			update := &multiClientChannelUpdate{sequenceRecovery: tcpCollapseRecovery{peerSeen: true, peerSynSequence: first - 1, windowScale: windowScale, windowScaleEnabled: true}}
			limit := func(ack uint32, appWindow uint16) (downloadStartOffer, *parsedPacketGroup, uint16) {
				packet := groupRecoveryParsed(t, groupRecoveryPacket(2001, first+ack, appWindow, tcpFlagAck, nil))
				group := &parsedPacketGroup{ipPath: packet.ipPath, packets: []parsedPacket{*packet}, collapseAdmission: tcpCollapseAdmission{update: update}}
				offer := update.limitDownloadStart(settings, group)
				return offer, group, binary.BigEndian.Uint16(packet.packet[Ipv4HeaderSizeWithoutExtensions+14:])
			}
			offer, group, window := limit(0, 4096)
			if window != startWindow {
				t.Fatalf("%s: the first window is %d, want %d", test.name, window, startWindow)
			}
			left(update, offer, group)
			offers, groups := []downloadStartOffer{}, []*parsedPacketGroup{}
			for index, o := range test.offers {
				offer, group, window := limit(o.ack, o.appWindow)
				if window != o.window {
					t.Fatalf("%s: offer %d has a window of %d, want %d", test.name, index, window, o.window)
				}
				offers, groups = append(offers, offer), append(groups, group)
			}
			for _, index := range test.left {
				left(update, offers[index], groups[index])
			}
			if update.downloadStartWindow != test.want {
				t.Errorf("%s, %s: the limit is %d, want %d", test.name, how, update.downloadStartWindow, test.want)
			}
		}
	}
}

// A connection with the addresses of an earlier one starts at its own limit, also
// when a packet of the earlier one leaves meanwhile.
func TestDownloadStartOfferOfAnEarlierConnectionLeavesNoLimit(t *testing.T) {
	settings := DefaultMultiClientSettings()
	settings.DownloadStartWindowByteCount = 16
	for how, left := range downloadStartGroupLeft {
		update := &multiClientChannelUpdate{synGenerationSeen: true, synGenerationNumber: 2000,
			sequenceRecovery: tcpCollapseRecovery{peerSeen: true, peerSynSequence: 899, windowScale: 2, windowScaleEnabled: true}}
		packet := groupRecoveryParsed(t, groupRecoveryPacket(2001, 1300, 4096, tcpFlagAck, nil))
		group := &parsedPacketGroup{ipPath: packet.ipPath, packets: []parsedPacket{*packet}, collapseAdmission: tcpCollapseAdmission{update: update}}
		offer := update.limitDownloadStart(settings, group)
		update.stateLock.Lock()
		update.resetSequenceWithLock(groupRecoveryParsed(t, groupRecoveryPacket(3000, 0, 4096, tcpFlagSyn, nil)))
		update.stateLock.Unlock()
		left(update, offer, group)
		if offer.window != 100 || update.downloadStartWindow != 0 {
			t.Errorf("%s: the earlier connection's packet has %d, and the new one starts with %d", how, offer.window, update.downloadStartWindow)
		}
	}
}

// Of the groups of one call only the first leaves. The limit is that group's, and
// a repeat of its last acknowledgement leaves with the window that it had.
func TestDownloadStartLimitOfACallThatLeftInPart(t *testing.T) {
	const windowScale, segmentCount = 2, 8
	synctest.Test(t, func(t *testing.T) {
		f := newNativeDuplicateAckFixture(t, false)
		defer f.close()
		f.parent.settings.DownloadStartWindowByteCount = 16
		f.parent.settings.PacketGroupMaxPacketCount = segmentCount / 2
		f.update.stateLock.Lock()
		f.update.sequenceRecovery.windowScale, f.update.sequenceRecovery.windowScaleEnabled = windowScale, true
		f.update.stateLock.Unlock()
		f.consumer.stateLock.Lock()
		base := f.consumer.base
		f.consumer.stateLock.Unlock()
		full, calls := false, 0
		lastAck, lastWindow := uint32(0), uint16(0)
		f.selected.sendGroupForTest = func(group *parsedPacketGroup, _ time.Duration, _ bool) (bool, error) {
			calls++
			if full {
				return false, nil
			}
			full = true
			for index := range group.packets {
				packet := group.packets[index].packet
				lastAck = group.packets[index].ipPath.AckSequenceNumber
				lastWindow = binary.BigEndian.Uint16(packet[Ipv4HeaderSizeWithoutExtensions+14:])
				MessagePoolReturn(packet)
			}
			return true, nil
		}
		packets := [][]byte{}
		for index := range uint32(segmentCount) {
			packets = append(packets, MessagePoolCopy(groupRecoveryPacket(f.initial+1, base+40*(index+1), 4096, tcpFlagAck, nil)))
		}
		count := f.parent.SendNativePacketBatch(SourceId(f.sender.ClientId()), protocol.ProvideMode_Network, packets, 0)
		if count != segmentCount/2 || calls != 2 {
			t.Fatalf("%d of %d packets left and %d groups were offered, want half and 2", count, segmentCount, calls)
		}
		left := lastWindow
		f.update.stateLock.Lock()
		limit := f.update.downloadStartWindow
		f.update.invalidateNativeAckRetryWithLock()
		f.update.stateLock.Unlock()
		if limit != left {
			t.Fatalf("the limit is %d, the last packet that left had %d", limit, left)
		}
		full = false
		if !f.offer(groupRecoveryPacket(f.initial+1, lastAck, 4096, tcpFlagAck, nil)) || lastWindow != left {
			t.Fatalf("a repeat leaves with a window of %d, want %d", lastWindow, left)
		}
	})
}

// Takes every place the device has for the app's acknowledgements, until the
// returned call.
func fillNativeAckLane(f *nativeDuplicateAckFixture) (makeRoom func()) {
	f.sender.sendBuffer.mutex.Lock()
	sources := []*SendSequence{}
	for _, source := range f.sender.sendBuffer.sendSequences {
		sources = append(sources, source)
	}
	f.sender.sendBuffer.mutex.Unlock()
	taken := []*SendSequence{}
	for _, source := range sources {
		for {
			acquired, closed, _ := source.protocolAdmission.tryAcquire(sendSchedulingKey{}, false)
			if !acquired || closed {
				break
			}
			taken = append(taken, source)
		}
	}
	return func() {
		for _, source := range taken {
			source.protocolAdmission.release(sendSchedulingKey{})
		}
	}
}

// Real native entry, Transfer and exit: a download is held back, all it was
// allowed has arrived, and the device has no room for the app's last
// acknowledgement. The download goes on as soon as there is room, with no
// packet from the exit in between and before the exit's resend timer, and the
// exit is told the lowered window, not the app's.
func TestDownloadStartGoesOnAfterARefusedAcknowledgement(t *testing.T) {
	const heldByteCount = 8 // two of the fixture's segments
	const appWindow = 4096
	for _, groupSize := range []int{1, 2} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeDuplicateAckFixtureWithWindow(t, false, heldByteCount)
			defer f.close()
			f.parent.settings.DownloadStartWindowByteCount = heldByteCount
			f.update.stateLock.Lock()
			// the fixture's connection counts its window in bytes
			f.update.sequenceRecovery.windowScale, f.update.sequenceRecovery.windowScaleEnabled = 0, true
			f.update.stateLock.Unlock()
			f.consumer.stateLock.Lock()
			base := f.consumer.next
			f.consumer.stateLock.Unlock()
			var writer sync.WaitGroup
			writer.Go(func() {
				f.origin.Write(make([]byte, 8*heldByteCount))
			})
			received := func() uint32 {
				synctest.Wait()
				f.consumer.stateLock.Lock()
				defer f.consumer.stateLock.Unlock()
				return f.consumer.next - base
			}
			if count := received(); count != heldByteCount {
				t.Fatalf("%d bytes arrived in the first window, want %d", count, heldByteCount)
			}

			makeRoom := fillNativeAckLane(f)
			packets := [][]byte{}
			for index := range groupSize {
				ack := base + heldByteCount - 4*uint32(groupSize-1-index)
				packets = append(packets, MessagePoolCopy(groupRecoveryPacket(f.initial+1, ack, appWindow, tcpFlagAck, nil)))
			}
			f.laneFull.Store(true)
			if count := f.parent.SendNativePacketBatch(SourceId(f.sender.ClientId()), protocol.ProvideMode_Network, packets, 0); count != 0 {
				t.Fatalf("%d acknowledgements found room in a full lane", count)
			}
			f.laneFull.Store(false)
			if count := received(); count != heldByteCount {
				t.Fatalf("%d bytes arrived before the exit was told of any", count)
			}
			roomTime := time.Now()
			makeRoom()
			if count := received(); count != 2*heldByteCount || !time.Now().Equal(roomTime) {
				t.Fatalf("group of %d: %d bytes arrived %v after there was room, want %d at once", groupSize, count, time.Since(roomTime), 2*heldByteCount)
			}
			sequence := f.providerSequence.Load()
			sequence.mutex.Lock()
			allowed := sequence.receiveWindowEnd - base
			sequence.mutex.Unlock()
			if allowed != 2*heldByteCount {
				t.Fatalf("group of %d: the exit may send up to byte %d, want %d", groupSize, allowed, 2*heldByteCount)
			}
			f.origin.Close()
			writer.Wait()
		})
	}
}

// Without the connection's first number or the unit of its window there is no
// limit rather than a wrong one, and none when it is turned off.
func TestDownloadStartWithoutBothSynsPassesTheAppsWindow(t *testing.T) {
	path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(192, 0, 2, 1), DestinationIp: net.IPv4(198, 51, 100, 1), SourcePort: 40000, DestinationPort: 443}
	off := DefaultMultiClientSettings()
	off.DownloadStartWindowByteCount = 0
	for _, c := range []struct {
		name     string
		settings *MultiClientSettings
		recovery tcpCollapseRecovery
	}{
		{"no SYN of the exit", DefaultMultiClientSettings(), tcpCollapseRecovery{windowScale: 8, windowScaleEnabled: true}},
		{"no window scale", DefaultMultiClientSettings(), tcpCollapseRecovery{peerSeen: true}},
		{"turned off", off, tcpCollapseRecovery{peerSeen: true, windowScale: 8, windowScaleEnabled: true}},
	} {
		packet := downloadStartTestPacket(path, 1, 1, 60000, tcpFlagAck, -1, nil)
		want := string(packet)
		packetPath, err := ParseIpPath(packet)
		if err != nil {
			t.Fatal(err)
		}
		update := &multiClientChannelUpdate{sequenceRecovery: c.recovery}
		update.limitDownloadStart(c.settings, &parsedPacketGroup{ipPath: packetPath, packets: []parsedPacket{{packet: packet, ipPath: packetPath}}})
		if string(packet) != want {
			t.Errorf("%s: the packet was changed", c.name)
		}
	}
}

// An upload with small answers: its data leaves as the app sent it but for the
// window, which stays far above what the answers need.
func TestDownloadStartLeavesAnUploadAsItIs(t *testing.T) {
	const scale = 8
	settings := DefaultMultiClientSettings()
	update := &multiClientChannelUpdate{sequenceRecovery: tcpCollapseRecovery{peerSeen: true, windowScale: scale, windowScaleEnabled: true}}
	path := &IpPath{Version: 6, Protocol: IpProtocolTcp, SourceIp: net.ParseIP("2001:db8::1"), SourcePort: 1,
		DestinationIp: net.ParseIP("2001:db8::2"), DestinationPort: 2}
	payload := make([]byte, 1380)
	for index := range payload {
		payload[index] = byte(index)
	}
	packet := downloadStartTestPacket(path, 1, 1, 60000, tcpFlagAck, -1, payload)
	packetPath, err := ParseIpPath(packet)
	if err != nil {
		t.Fatal(err)
	}
	group := &parsedPacketGroup{ipPath: packetPath, packets: []parsedPacket{{packet: packet, ipPath: packetPath, payload: payload}}}
	allocations := testing.AllocsPerRun(1000, func() {
		update.limitDownloadStart(settings, group)
		restoreTcpWindow(group)
	})
	if allocations != 0 {
		t.Errorf("%v allocations for a packet", allocations)
	}
	for sent := uint32(0); sent < 64*uint32(len(payload)); sent += uint32(len(payload)) {
		answered := sent / 100
		packet := downloadStartTestPacket(path, 1+sent, 1+answered, 60000, tcpFlagAck, -1, payload)
		packetPath, err := ParseIpPath(packet)
		if err != nil {
			t.Fatal(err)
		}
		update.limitDownloadStart(settings, &parsedPacketGroup{ipPath: packetPath, packets: []parsedPacket{{packet: packet, ipPath: packetPath, payload: payload}}})
		window := uint16(settings.DownloadStartWindowByteCount >> scale)
		if want := downloadStartTestPacket(path, 1+sent, 1+answered, window, tcpFlagAck, -1, payload); string(packet) != string(want) {
			t.Fatalf("byte %d: the packet differs in more than a window of %d", sent, window)
		}
	}
}

// The device had no room for an acknowledgement and sends the one it kept
// later. It leaves with the window that holds then; the app's own window would
// hand the exit everything the download was held to.
func TestKeptAcknowledgementLeavesWithTheLoweredWindow(t *testing.T) {
	f := newNativeAckRetryOwnerFixture(t, 4)
	packet := downloadStartTestPacket(f.update.ipPath, 100, 500, 60000, tcpFlagAck, 0, nil)
	client := f.update.client.Load()
	client.settings = DefaultMultiClientSettings()
	f.parent.settings = client.settings
	f.update.sequenceRecovery = tcpCollapseRecovery{peerSeen: true, peerSynSequence: 399, windowScale: 8, windowScaleEnabled: true}
	sent := []uint16{}
	client.sendGroupForTest = func(group *parsedPacketGroup, _ time.Duration, _ bool) (bool, error) {
		for _, sendPacket := range group.packets {
			path, err := ParseIpPath(sendPacket.packet)
			if err != nil {
				t.Error(err)
				continue
			}
			sent = append(sent, path.TcpWindowSize)
			MessagePoolReturn(sendPacket.packet)
		}
		return true, nil
	}
	f.retain(t, f.prepare(t, packet))
	f.source.protocolAdmission.release(sendSchedulingKey{})
	f.parent.drainNativeAckRetries()
	want := uint16(client.settings.DownloadStartWindowByteCount >> 8)
	if len(sent) != 1 || sent[0] != want {
		t.Fatalf("the kept acknowledgement left with windows %v, want one of %d", sent, want)
	}
	if acquired, closed, _ := f.source.protocolAdmission.tryAcquire(sendSchedulingKey{}, false); !acquired || closed {
		t.Fatal("the fixture's place was not free")
	}
}

// The app said it four times, and the exit takes three repeats for a lost packet. So
// all of them leave with the same lowered window, also at the second attempt, while
// the kept one keeps the app's.
func TestKeptRepeatsLeaveWithOneLoweredWindow(t *testing.T) {
	assertMessagePoolOwnership(t)
	f := newNativeAckRetryOwnerFixture(t, 4)
	packet := downloadStartTestPacket(f.update.ipPath, 100, 500, 60000, tcpFlagAck, 0, nil)
	client := f.update.client.Load()
	client.settings = DefaultMultiClientSettings()
	f.parent.settings = client.settings
	f.update.sequenceRecovery = tcpCollapseRecovery{peerSeen: true, peerSynSequence: 399, windowScale: 8, windowScaleEnabled: true}
	gate := f.source.protocolAdmission.protocolReadinessGate()
	var owner *tcpNativeAckRetry
	attempts := [][]uint16{}
	client.sendGroupForTest = func(group *parsedPacketGroup, _ time.Duration, _ bool) (bool, error) {
		windows := []uint16{}
		for _, sendPacket := range group.packets {
			path, err := ParseIpPath(sendPacket.packet)
			if err != nil {
				t.Error(err)
				continue
			}
			windows = append(windows, path.TcpWindowSize)
		}
		attempts = append(attempts, windows)
		if string(owner.packet) != string(packet) {
			t.Error("the kept acknowledgement lost the app's window")
		}
		if len(attempts) == 1 {
			group.noteNativeAckCapacityRefusal(f.source, gate)
			return false, nil
		}
		for _, sendPacket := range group.packets {
			MessagePoolReturn(sendPacket.packet)
		}
		return true, nil
	}
	for range 4 {
		owner = f.retain(t, f.prepare(t, packet))
	}
	f.source.protocolAdmission.release(sendSchedulingKey{})
	f.parent.drainNativeAckRetries()
	f.parent.drainNativeAckRetries()
	want := uint16(client.settings.DownloadStartWindowByteCount >> 8)
	if len(attempts) != 2 {
		t.Fatalf("%d attempts, want a refused one and one that leaves", len(attempts))
	}
	for _, windows := range attempts {
		if !slices.Equal(windows, []uint16{want, want, want, want}) {
			t.Fatalf("the four left with windows %v, want four of %d", windows, want)
		}
	}
	if acquired, closed, _ := f.source.protocolAdmission.tryAcquire(sendSchedulingKey{}, false); !acquired || closed {
		t.Fatal("the fixture's place was not free")
	}
}

// An acknowledgement that was not sent is the app's again, so the next attempt
// and a kept copy start from what the app asked for.
func TestUnsentAcknowledgementKeepsTheAppsWindow(t *testing.T) {
	path := &IpPath{Version: 6, Protocol: IpProtocolTcp, SourceIp: net.ParseIP("2001:db8::1"), SourcePort: 1,
		DestinationIp: net.ParseIP("2001:db8::2"), DestinationPort: 2}
	want := downloadStartTestPacket(path, 1, 1, 60000, tcpFlagAck, 0, nil)
	packet := append([]byte{}, want...)
	parsed, err := ParseIpPath(packet)
	if err != nil {
		t.Fatal(err)
	}
	group := &parsedPacketGroup{ipPath: parsed, packets: []parsedPacket{{packet: packet, ipPath: parsed}}}
	update := &multiClientChannelUpdate{sequenceRecovery: tcpCollapseRecovery{peerSeen: true, windowScale: 8, windowScaleEnabled: true}}
	update.limitDownloadStart(DefaultMultiClientSettings(), group)
	if string(packet) == string(want) {
		t.Fatal("the window was not lowered")
	}
	restoreTcpWindow(group)
	if string(packet) != string(want) {
		t.Fatal("the packet differs from the app's")
	}
}

// Whatever the app allowed before, a larger window for the same number is said as
// a larger one, up to the app's own, so the exit never takes it for a repeat. That
// holds in the smallest steps too. The same window again stays the same.
func TestDownloadStartSaysEveryLargerWindowOfTheAppAsLarger(t *testing.T) {
	const scale = 14
	settings := DefaultMultiClientSettings()
	path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(192, 0, 2, 1), DestinationIp: net.IPv4(198, 51, 100, 1), SourcePort: 40000, DestinationPort: 443}
	for start := uint16(1); start <= 4; start++ {
		settings.DownloadStartWindowByteCount = ByteCount(start) << scale
		for before := range uint16(8) {
			for after := before; after < 8; after++ {
				for _, grouped := range []bool{false, true} {
					update := &multiClientChannelUpdate{sequenceRecovery: tcpCollapseRecovery{peerSeen: true, peerSynSequence: 999, windowScale: scale, windowScaleEnabled: true}}
					say := func(appWindows ...uint16) (said []uint16) {
						group := &parsedPacketGroup{}
						for _, appWindow := range appWindows {
							packet := downloadStartTestPacket(path, 1, 1000, appWindow, tcpFlagAck, -1, nil)
							packetPath, err := ParseIpPath(packet)
							if err != nil {
								t.Fatal(err)
							}
							group.packets = append(group.packets, parsedPacket{packet: packet, ipPath: packetPath})
						}
						group.ipPath = group.packets[0].ipPath
						offer := update.limitDownloadStart(settings, group)
						for index := range group.packets {
							said = append(said, binary.BigEndian.Uint16(group.packets[index].packet[Ipv4HeaderSizeWithoutExtensions+14:]))
						}
						// it left
						update.commitLimitedGroup(offer, group, nil, nil)
						return
					}
					var said []uint16
					if grouped {
						said = say(before, after)
					} else {
						said = append(say(before), say(after)...)
					}
					if said[0] != min(before, start) || after < said[1] ||
						(before == after) != (said[0] == said[1]) || said[1] < said[0] {
						t.Fatalf("start %d, in one group %t: the app's window goes from %d to %d, the exit hears %d", start, grouped, before, after, said)
					}
				}
			}
		}
	}
}
