package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

func TestNatMemoryRefusesConstructionBeforeAllocating(t *testing.T) {
	settings := DefaultLocalUserNatSettings()
	settings.MemoryBudget = NewTransferMemoryBudget(natMemoryFixedBytes - 1)
	if allocations := testing.AllocsPerRun(100, func() {
		nat, err := TryNewLocalUserNat(context.Background(), "refused", settings)
		if nat != nil || !errors.Is(err, ErrNatMemoryBudget) {
			panic("construction was not refused")
		}
	}); allocations != 0 {
		t.Fatalf("refused constructor allocated %g objects", allocations)
	}
	if settings.MemoryBudget.UsedByteCount() != 0 {
		t.Fatal("refusal retained a claim")
	}
}

// The room a nat ledger keeps free beside its flows' lifetime claims
// (natFlowProgressByteCount) fits a flow's whole chunk with its replay copy
// beside an upload packet at its most, and three flows' chunks of one packet,
// at every mtu and either ip version: a flow whose reader waits for its chunk
// with nothing held (TcpSequence.awaitReturnChunk) always gets it once the
// others' chunks and uploads drain.
func TestNatFlowProgressRoomFundsReturnChunksWithTheirReplayCopies(t *testing.T) {
	for _, version := range []int{4, 6} {
		for mtu := 68; mtu <= DefaultTunnelMtu; mtu += 1 {
			natSettings := DefaultLocalUserNatSettings()
			natSettings.MemoryBudget = NewTransferMemoryBudget(mib(4))
			natSettings.TcpBufferSettings.Mtu = mtu
			settings := boundedNatMemorySettings(natSettings).TcpBufferSettings
			sequence := &TcpSequence{tcpBufferSettings: settings, ConnectionState: ConnectionState{ipVersion: version}}
			// an unfilled window and socket read
			chunkByteCount := func(maximumPacketCount int) ByteCount {
				byteCount, packetCount := sequence.returnChunkSizeWithLock(settings.ReadBufferByteCount, 1024*1024, maximumPacketCount)
				plan := sequence.planReturnChunkWithLock(byteCount)
				return ByteCount(packetCount)*natTcpReturnPacketChargeByteCount(settings) + plan.retainByteCount()
			}
			// a batch of one upload packet, its list and queue
			// (SendPacketBatch, reserveSendPacketsMemory), and the packet's
			// charge in its flow, taken while the batch holds it
			// (TcpBuffer.tcpSendWithOwner)
			packet := MessagePoolGet(mtu)
			uploadByteCount := ByteCount(128+24) + ByteCount(256+64) + 2*natPacketMemoryByteCount(packet)
			MessagePoolReturn(packet)
			room := natFlowProgressByteCount(mtu)
			whole := chunkByteCount(settings.MemoryColdWriteBatchSize)
			single := chunkByteCount(1)
			if room < whole+uploadByteCount || room < 3*single {
				t.Errorf("ipv%d at mtu %d: the room is %d bytes; a chunk of %d packets takes %d beside an upload's %d, and one of one packet %d",
					version, mtu, room, settings.MemoryColdWriteBatchSize, whole, uploadByteCount, single)
			}
		}
	}
}

// The room a reader's first return chunk takes (natReturnChunkByteCount)
// holds its chunk at its cold batch, its packets with their replay copy and
// its chunk rows, at every mtu and either ip version.
func TestNatReturnChunkRoomFundsAReadersWholeChunk(t *testing.T) {
	for _, version := range []int{4, 6} {
		for mtu := 68; mtu <= DefaultTunnelMtu; mtu += 1 {
			natSettings := DefaultLocalUserNatSettings()
			natSettings.MemoryBudget = NewTransferMemoryBudget(mib(4))
			natSettings.TcpBufferSettings.Mtu = mtu
			settings := boundedNatMemorySettings(natSettings).TcpBufferSettings
			sequence := &TcpSequence{tcpBufferSettings: settings, ConnectionState: ConnectionState{ipVersion: version}}
			// an unfilled window and socket read
			byteCount, packetCount := sequence.returnChunkSizeWithLock(settings.ReadBufferByteCount, 1024*1024, settings.MemoryColdWriteBatchSize)
			plan := sequence.planReturnChunkWithLock(byteCount)
			whole := ByteCount(packetCount)*natTcpReturnPacketChargeByteCount(settings) + plan.retainByteCount()
			if room := natReturnChunkByteCount(settings.Mtu); room < whole {
				t.Errorf("ipv%d at mtu %d: the room is %d bytes, short of a reader's chunk of %d packets, %d bytes",
					version, mtu, room, packetCount, whole)
			}
		}
	}
}

// A NAT's TCP flows' lifetime claims leave its ledger room for flows to
// move data (natFlowProgressByteCount): at the iOS 32/32 device's nat ledger,
// connections opened until one is refused each echo a 4,000-byte exchange,
// one after another. Before the fix the claims took the ledger to 2,393 bytes
// free, short of one upload packet, so the admitted connections' data was
// refused and no connection got a byte back (the charging review's
// TestZzNatLedgerFullOfIdleFlows: 17 admitted, none answered).
func TestNatMemoryTcpFlowClaimsLeaveRoomForOneFlowToMoveData(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	// the nat ledger of the iOS packet tunnel at its 32-MiB target
	budget := NewTransferMemoryBudget(1398101)
	settings := DefaultLocalUserNatSettings()
	settings.MemoryBudget = budget
	settings.TcpBufferSettings.Log = NewNoopLogger()
	nat, err := TryNewLocalUserNat(ctx, "progress", settings)
	if err != nil {
		t.Fatal(err)
	}
	defer nat.Close()
	tun, err := CreateTunWithDefaults(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	source := SourceId(NewId())
	go func() {
		packets := make([][]byte, 64)
		for {
			n, err := tun.ReadBatch(packets)
			if err != nil {
				return
			}
			nat.SendPacketBatch(source, protocol.ProvideMode_Network, packets[:n], -1)
			clear(packets[:n])
		}
	}()
	remove := nat.AddReceivePacketCallback(func(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
		tun.Write(packet)
	})
	defer remove()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				io.Copy(conn, conn)
			}()
		}
	}()

	conns := []net.Conn{}
	defer func() {
		for _, conn := range conns {
			conn.Close()
		}
	}()
	for len(conns) < 64 {
		dialCtx, dialCancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		conn, err := tun.DialContext(dialCtx, "tcp", listener.Addr().String())
		dialCancel()
		if err != nil {
			break
		}
		conns = append(conns, conn)
	}
	if len(conns) == 0 || len(conns) == 64 {
		t.Fatalf("%d connections opened, want the ledger to refuse one", len(conns))
	}
	freeByteCount := budget.TotalByteCount() - budget.UsedByteCount()
	payload := bytes.Repeat([]byte{0x5a}, 4000)
	for i, conn := range conns {
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Write(payload); err != nil {
			t.Fatalf("connection %d of %d: %v", i, len(conns), err)
		}
		echo := make([]byte, len(payload))
		if n, err := io.ReadFull(conn, echo); err != nil {
			t.Fatalf("NAT_FLOW_CLAIMS_WEDGE_THE_LEDGER: connection %d of %d got %d of %d bytes back with %d bytes of the ledger free: %v",
				i, len(conns), n, len(payload), freeByteCount, err)
		}
	}
	t.Logf("%d connections, %d bytes of the ledger free beside their claims, each echoed its exchange", len(conns), freeByteCount)
}

// An upload batch of many flows' data packets that the ledger has no room for
// whole takes the packets, from its start, that it has room for, and drops
// the rest for their senders to resend: with the ledger at the progress room
// its flows' claims leave (natFlowProgressByteCount), a batch of one packet
// from each of 8 flows. Before the fix the batch was admitted whole or not at
// all, so when connections sent at once, as the charging review's 17 do with
// 12,393 bytes of the ledger free, every batch and every retransmission
// batch was refused and no connection got a byte back.
func TestNatMemoryUploadBatchTakesThePacketsItHasRoomFor(t *testing.T) {
	settings := DefaultLocalUserNatSettings()
	progressByteCount := natFlowProgressByteCount(settings.TcpBufferSettings.Mtu)
	budget := NewTransferMemoryBudget(natMemoryFixedBytes + progressByteCount)
	settings.MemoryBudget = budget
	settings.TcpBufferSettings.Log = NewNoopLogger()
	nat, err := TryNewLocalUserNat(t.Context(), "batch", settings)
	if err != nil {
		t.Fatal(err)
	}
	defer nat.CloseAndWait(context.Background())
	if available := budget.Available(); available != progressByteCount {
		t.Fatalf("the ledger has %d free, want the progress room %d", available, progressByteCount)
	}
	const flowCount = 8
	packets := [][]byte{}
	for i := range flowCount {
		path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(10, 0, 0, 1), SourcePort: 40000 + i,
			DestinationIp: net.IPv4(203, 0, 113, 1), DestinationPort: 443}
		packets = append(packets, MessagePoolCopy(ipOosTcpPacket(path, tcpFlagAck|tcpFlagPsh, bytes.Repeat([]byte{0x5a}, 1200))))
	}
	want := natSendPacketBatchAdmittableCount(budget, packets)
	if want < 1 || flowCount <= want {
		t.Fatalf("the progress room fits %d of the batch's %d packets, want some and not all", want, flowCount)
	}
	if accepted := nat.SendPacketBatch(SourceId(NewId()), protocol.ProvideMode_Network, packets, 0); accepted != want {
		t.Fatalf("NAT_UPLOAD_BATCH_SHUTS_OUT_THE_PROGRESS_ROOM: the nat took %d of the batch's %d packets with room for %d", accepted, flowCount, want)
	}
}

func TestNatMemoryRefusesPacketBeforeAllocating(t *testing.T) {
	settings := DefaultLocalUserNatSettings()
	// the nat's fixed claim leaves the flows' progress room
	// (reserveNatFixedMemory); the ledger then shrinks to the claim
	settings.MemoryBudget = NewTransferMemoryBudget(natMemoryFixedBytes + natFlowProgressByteCount(DefaultTunnelMtu))
	nat, err := TryNewLocalUserNat(t.Context(), "full", settings)
	if err != nil {
		t.Fatal(err)
	}
	defer nat.CloseAndWait(context.Background())
	settings.MemoryBudget.SetTotalByteCount(natMemoryFixedBytes)
	packet := []byte{0}
	packets := [][]byte{packet}
	for _, batch := range []bool{false, true} {
		if allocations := testing.AllocsPerRun(100, func() {
			var admitted bool
			if batch {
				admitted = nat.SendPacketsWithTimeout(TransferPath{}, protocol.ProvideMode_Network, packets, 0)
			} else {
				admitted = nat.SendPacketWithTimeout(TransferPath{}, protocol.ProvideMode_Network, packet, 0)
			}
			if admitted {
				panic("full NAT admitted data")
			}
		}); allocations != 0 {
			t.Fatalf("refused packet batch=%t allocated %g objects", batch, allocations)
		}
	}
}

func TestNatMemoryLegacyNilSettingsAndCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	nat := NewLocalUserNat(ctx, "canceled", nil)
	if nat == nil {
		t.Fatal("legacy unbudgeted constructor returned nil")
	}
	if err := nat.CloseAndWait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if nat, err := TryNewLocalUserNat(ctx, "canceled", nil); nat != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled admission = %v, %v", nat, err)
	}
}

func TestNatMemoryTwoNatsAndRetiringGenerationShareCeiling(t *testing.T) {
	assertMessagePoolOwnership(t)
	root := NewTransferMemoryBudget(mib(13))
	budget := NewTransferMemoryBudgetWithParent(mib(2), root)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var dials atomic.Int64
	newHeld := func() (*LocalUserNat, <-chan struct{}, func()) {
		settings := DefaultLocalUserNatSettings()
		settings.Log = NewNoopLogger()
		settings.MemoryBudget = budget
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		settings.TcpBufferSettings.beforeSequenceRunForTest = func() { close(entered); <-release }
		settings.TcpBufferSettings.DialContextSettings = &DialContextSettings{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			dials.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		nat, err := TryNewLocalUserNat(ctx, "held", settings)
		if err != nil {
			t.Fatal(err)
		}
		done := func() { once.Do(func() { close(release) }) }
		t.Cleanup(func() { done(); nat.CloseAndWait(context.Background()) })
		return nat, entered, done
	}
	first, firstEntered, releaseFirst := newHeld()
	second, secondEntered, releaseSecond := newHeld()
	if budget.UsedByteCount() != 2*natMemoryFixedBytes || root.UsedByteCount() != budget.UsedByteCount() {
		t.Fatal("two NAT graphs escaped the shared root")
	}
	sendSyn := func(nat *LocalUserNat, port int) {
		path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(10, 0, 0, 1), SourcePort: port,
			DestinationIp: net.IPv4(203, 0, 113, 1), DestinationPort: 443}
		packet := MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagSyn, 100, nil))
		if !nat.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, packet, 0) {
			MessagePoolReturn(packet)
			t.Fatal("initial SYN rejected")
		}
	}
	sendSyn(first, 40000)
	sendSyn(second, 40001)
	for _, entered := range []<-chan struct{}{firstEntered, secondEntered} {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	// Occupy remaining data headroom, then retire a NAT with a held flow.
	fill := budget.Available()
	if !budget.TryReserve(fill) {
		t.Fatal("fill refused")
	}
	first.Close()
	select {
	case <-first.runDone:
		t.Fatal("retirement released a still-running flow")
	default:
	}
	settings := DefaultLocalUserNatSettings()
	settings.MemoryBudget = budget
	if nat, err := TryNewLocalUserNat(ctx, "replacement", settings); nat != nil || !errors.Is(err, ErrNatMemoryBudget) {
		t.Fatal("replacement escaped retiring ownership")
	}
	if dials.Load() != 0 {
		t.Fatal("held/refused flows opened a socket")
	}
	budget.Release(fill)
	releaseFirst()
	if err := first.CloseAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	third, err := TryNewLocalUserNat(ctx, "replacement", settings)
	if err != nil {
		t.Fatal(err)
	}
	if budget.UsedByteCount() > mib(2) || root.UsedByteCount() != budget.UsedByteCount() {
		t.Fatal("replacement exceeded shared root")
	}
	third.CloseAndWait(ctx)
	second.Close()
	releaseSecond()
	if err := second.CloseAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	stats := budget.Stats()
	if stats.UsedByteCount != 0 || stats.ReservedByteCount != stats.ReleasedByteCount || root.UsedByteCount() != 0 {
		t.Fatalf("teardown imbalance: %+v root=%+v", stats, root.Stats())
	}
}

func TestNatMemoryNearCapacitySynDoesNotCreateFlow(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := DefaultTcpBufferSettingsWithBufferSize(4)
	settings.Log = NewNoopLogger()
	settings.MemoryBudget = NewTransferMemoryBudget(mib(2))
	settings = boundedNatTcpMemorySettings(settings, settings.MemoryBudget)
	settings.MemoryBudget = NewTransferMemoryBudget(natTcpFlowMemoryByteCount(settings) - 1)
	var dials atomic.Int64
	settings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("unexpected socket")
	}}
	buffer := NewTcp4Buffer(ctx, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, settings)
	defer func() { cancel(); buffer.waitForLifecycle() }()
	source := SourceId(NewId())
	for i := range 100 {
		path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(10, 0, 0, 1), DestinationIp: net.IPv4(203, 0, 113, 1),
			SourcePort: 40000 + i, DestinationPort: 443}
		packet := MessagePoolCopy(ipOosTcpPacket(path, tcpFlagSyn, nil))
		_, sourceIp, destinationIp, transport, valid := parseIpv4(packet)
		var tcp parsedTcp
		if !valid || !parseTcpPacket(sourceIp, destinationIp, transport, &tcp) {
			MessagePoolReturn(packet)
			t.Fatal("actual SYN fixture is malformed")
		}
		accepted, err := buffer.send(source, protocol.ProvideMode_Network, &tcp, 0, packet)
		if !accepted {
			MessagePoolReturn(packet)
		}
		if accepted || err != nil {
			t.Fatalf("near-full SYN admitted: %t %v", accepted, err)
		}
	}
	if len(buffer.sequences) != 0 || len(buffer.sourceSequences) != 0 || dials.Load() != 0 || settings.MemoryBudget.UsedByteCount() != 0 {
		t.Fatal("refused SYN installed idle flow state")
	}
}

func TestNatMemoryProtocolAdmissionNeedsNoByteReserve(t *testing.T) {
	assertMessagePoolOwnership(t)
	// the nat's fixed claim leaves the flows' progress room
	// (reserveNatFixedMemory); the ledger then shrinks to the claim
	budget := NewTransferMemoryBudget(natMemoryFixedBytes + natFlowProgressByteCount(DefaultTunnelMtu))
	settings := DefaultLocalUserNatSettings()
	settings.MemoryBudget = budget
	nat, err := TryNewLocalUserNat(t.Context(), "control", settings)
	if err != nil {
		t.Fatal(err)
	}
	defer nat.CloseAndWait(context.Background())
	budget.SetTotalByteCount(natMemoryFixedBytes)
	if budget.Available() != 0 {
		t.Fatal("fixture did not fill the parent")
	}
	path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(10, 0, 0, 1), SourcePort: 1234,
		DestinationIp: net.IPv4(203, 0, 113, 1), DestinationPort: 443}
	packet := MessagePoolCopy(ipOosTcpPacket(path, tcpFlagAck, nil))
	defer MessagePoolReturn(packet)
	if !natControlPackets([][]byte{packet}) {
		t.Fatal("pure ACK not recognized")
	}
	before := budget.Stats()
	memory, admitted := nat.reserveSendPacketsMemory([][]byte{packet})
	if !admitted || memory.budget != nil || memory.bytes != 0 || budget.Stats() != before {
		t.Fatal("protocol admission acquired DATA or reserved protocol bytes")
	}
	packetWithHugeRoot := make([]byte, len(packet), 4096)
	copy(packetWithHugeRoot, packet)
	if natControlPackets([][]byte{packetWithHugeRoot}) {
		t.Fatal("large backing root escaped through control classification")
	}
	owned := MessagePoolShareReadOnly(packet)
	if !nat.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, owned, 0) {
		MessagePoolReturn(owned)
		t.Fatal("full data budget blocked pure ACK admission")
	}
}

func TestNatMemoryReplayMetadataAndSiblingWake(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		root := NewTransferMemoryBudget(kib(4))
		budget := NewTransferMemoryBudgetWithParent(kib(4), root)
		sequence := &TcpSequence{ctx: ctx, cancel: cancel, tcpBufferSettings: &TcpBufferSettings{MemoryBudget: budget},
			returnWake: make(chan struct{}, 1), returnCapacity: make(chan struct{}, 1), ConnectionState: ConnectionState{receiveSeq: 100}}
		for i := range 5 {
			if !sequence.retainReturnChunk([]byte{1}, uint32(i), false) {
				t.Fatal("return chunk refused")
			}
		}
		sequence.mutex.Lock()
		sequence.applySendAckWithLock(&parsedTcp{ack: true, ackNumber: 5, windowSize: 100})
		sequence.mutex.Unlock()
		// the last chunk's ACK drops the rows' backing with its charge
		if budget.UsedByteCount() != 0 || sequence.returnMetadataByteCount != 0 || cap(sequence.returnChunks) != 0 {
			t.Fatalf("a drained flow holds %d bytes, %d of them for %d chunk rows", budget.UsedByteCount(), sequence.returnMetadataByteCount, cap(sequence.returnChunks))
		}
		for i := range 3 {
			if !sequence.retainReturnChunk([]byte{1}, uint32(5+i), false) {
				t.Fatal("return chunk refused")
			}
		}
		sequence.mutex.Lock()
		sequence.applySendAckWithLock(&parsedTcp{ack: true, ackNumber: 6, windowSize: 100})
		sequence.mutex.Unlock()
		rowsByteCount := ByteCount(cap(sequence.returnChunks)) * ByteCount(unsafe.Sizeof(tcpReturnChunk{}))
		if rowsByteCount == 0 || sequence.returnMetadataByteCount != rowsByteCount || budget.UsedByteCount() != rowsByteCount+sequence.returnByteCount {
			t.Fatal("ACK freed retained replay-slice backing")
		}
		sequence.releaseReturnChunks()
		if budget.UsedByteCount() != 0 || root.UsedByteCount() != 0 {
			t.Fatal("metadata did not retire")
		}
	})
}

func TestNatMemoryPacketizationBoundsTinyMss(t *testing.T) {
	state := ConnectionState{ipVersion: 4, peerMss: 1}
	maximum := DefaultTcpBufferSettings().MemoryColdWriteBatchSize
	if got := state.natPacketizationByteLimit(DefaultMtu, maximum); got != maximum {
		t.Fatalf("MSS=1 packetization grew beyond charged producer roots: %d", got)
	}
}

func TestNatMemoryUdpFragmentWorkingSetFitsFlowClaim(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, mtu := range []int{56, ipv4MinimumPathMtu, DefaultMtu, DefaultTunnelMtu} {
		settings := DefaultUdpBufferSettings()
		settings.ReadBufferByteCount = natMemoryReadBytes
		settings.Mtu = mtu
		claim := natUdpFlowMemoryByteCount(settings)
		for _, ipVersion := range []int{4, 6} {
			path := udpTestPath(ipVersion)
			state := StreamState{ipVersion: ipVersion, sourceIp: path.SourceIp, destinationIp: path.DestinationIp}
			state.applyPathMtu(ipMinimumPathMtu(ipVersion))
			payload := make([]byte, settings.ReadBufferByteCount)
			packets, err := state.DataPackets(payload, len(payload), mtu)
			if err != nil {
				t.Fatal(err)
			}
			header := Ipv4HeaderSizeWithoutExtensions
			if ipVersion == 6 {
				header = Ipv6HeaderSize
			}
			working := ByteCount(len(payload)+cap(packets)*24) +
				retainedMessageCapacity(ByteCount(len(payload)+header+UdpHeaderSize))
			for _, packet := range packets {
				working += ByteCount(cap(packet))
				MessagePoolReturn(packet)
			}
			if claim < kib(16)+ByteCount(settings.SequenceBufferSize)*16+working {
				t.Fatalf("IPv%d mtu=%d working=%d exceeds claim=%d", ipVersion, mtu, working, claim)
			}
		}
	}
}

func TestNatMemoryUdpCallbackRetainsFlowThroughClose(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "portable", true: "shared"}[shared], func(t *testing.T) {
			assertMessagePoolOwnership(t)
			port, stopEcho := startUdpLoopbackEcho(t, 4)
			defer stopEcho()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			budget := NewTransferMemoryBudget(mib(2))
			settings := DefaultProviderLocalUserNatSettingsWithMemoryTarget(mib(4))
			settings.MemoryBudget = budget
			if !shared {
				settings.UdpBufferSettings.SocketReadShardCount = 0
				settings.UdpBufferSettings.SharedSocketLifecycle = false
			}
			nat, err := TryNewLocalUserNat(ctx, "udp-retirement", settings)
			if err != nil {
				t.Fatal(err)
			}
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer func() { unblock(); nat.CloseAndWait(context.Background()) }()
			nat.AddReceivePacketCallback(func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {
				close(entered)
				<-release
			})
			path := udpTestPath(4)
			path.DestinationIp, path.DestinationPort = net.IPv4(127, 0, 0, 1), int(port)
			packet := MessagePoolCopy(ipOosUdpPacket(path, []byte("echo")))
			if !nat.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, packet, 0) {
				MessagePoolReturn(packet)
				t.Fatal("UDP rejected")
			}
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			nat.Close()
			if budget.UsedByteCount() <= natMemoryFixedBytes {
				t.Fatal("close returned live UDP callback/flow memory")
			}
			unblock()
			if err := nat.CloseAndWait(ctx); err != nil {
				t.Fatal(err)
			}
			if stats := budget.Stats(); stats.UsedByteCount != 0 || stats.ReservedByteCount != stats.ReleasedByteCount {
				t.Fatalf("UDP teardown leaked claims: %+v", stats)
			}
		})
	}
}

func TestNatMemoryTcpAckProgressAtFullDataBudget(t *testing.T) {
	assertMessagePoolOwnership(t)
	testNatMemoryTcpAckProgressAtFullDataBudget(t, 0, false)
}

func TestNatProviderMemoryTcpAckProgressAtFullDataBudget(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		assertMessagePoolOwnership(t)
		testNatMemoryTcpAckProgressAtFullDataBudget(t, 1, false)
	})
	t.Run("raw", func(t *testing.T) {
		assertMessagePoolOwnership(t)
		testNatMemoryTcpAckProgressAtFullDataBudget(t, 2, false)
	})
}

// The NAT dispatch shard is held from the pressure boundary until the bubble
// is idle, so no ACK is applied while the synthetic peer answers every segment
// it has. At a full data budget the source then holds only the return chunk
// that was in flight at the fill, and the NAT has admitted its ACKs.
//
// The fixture used to fill the budget while the flow's adaptive return queue
// held its optional hot funding. The queue's demotion returned that credit,
// the reader retained the rest of the download with no ACK applied, and the
// peer's ACK per segment overran the NAT's 16-KiB control partition whenever
// the shard lagged 16 ACKs behind it.
func TestNatMemoryTcpAckProgressAtFullDataBudgetWithHeldDispatch(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, providerProtocolVersion := range []int{0, 1, 2} {
		t.Logf("provider protocol version %d", providerProtocolVersion)
		synctest.Test(t, func(t *testing.T) {
			testNatMemoryTcpAckProgressAtFullDataBudget(t, providerProtocolVersion, true)
		})
	}
}

// Version 0 sends the synthetic peer's packets to the NAT directly; versions 1
// and 2 send them through provider ingress. heldDispatch requires a synctest
// bubble. Callers assert pool ownership first, outside any bubble, which also
// starts the pool's lazy stats worker outside it.
func testNatMemoryTcpAckProgressAtFullDataBudget(t *testing.T, providerProtocolVersion int, heldDispatch bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	budget := NewTransferMemoryBudget(mib(2))
	settings := DefaultLocalUserNatSettings()
	settings.MemoryBudget = budget
	settings.Log = NewNoopLogger()
	local, origin := net.Pipe()
	defer origin.Close()
	settings.TcpBufferSettings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) { return local, nil }}
	sequences := make(chan *TcpSequence, 1)
	settings.TcpBufferSettings.beforeSequenceRunWithStateForTest = func(sequence *TcpSequence) {
		select {
		case sequences <- sequence:
		default:
		}
	}
	nat, err := TryNewLocalUserNat(ctx, "tcp-full", settings)
	if err != nil {
		t.Fatal(err)
	}
	processed := make(chan struct{}, 1)
	nat.afterSendPacketForTest = func() {
		select {
		case processed <- struct{}{}:
		default:
		}
	}
	var dispatchHeld atomic.Bool
	var heldSendPacketCount atomic.Int64
	releaseDispatch := make(chan struct{})
	var releaseDispatchOnce sync.Once
	unblockDispatch := func() { releaseDispatchOnce.Do(func() { close(releaseDispatch) }) }
	if heldDispatch {
		// Installed before the first packet, so the shard reads it race-free.
		nat.beforeSendPacketForTest = func(*SendPacket) {
			if dispatchHeld.Load() {
				heldSendPacketCount.Add(1)
				<-releaseDispatch
			}
		}
	}
	var provider *RemoteUserNatProvider
	if providerProtocolVersion != 0 {
		provider = newNatProviderMemory(t, newNatProviderMemoryClient(t), nat, func(settings *RemoteUserNatProviderSettings) {
			settings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
		})
		// The callback below is the receiving TCP peer. Exercise real provider
		// ingress and NAT replay ownership without an unrelated Transfer rig.
		provider.localUserNatUnsub()
	}
	source := SourceId(NewId())
	sendPacket := func(packet []byte) bool {
		if provider == nil {
			return nat.SendPacket(source, protocol.ProvideMode_Network, packet, 0)
		}
		frame, err := ipPacketToProviderFrame(packet, providerProtocolVersion)
		if err != nil {
			t.Error(err)
			return false
		}
		before := provider.packetStatsCounters.remoteIngressPacketCount.Load()
		provider.ClientReceive(source, []*protocol.Frame{frame}, Peer{ProvideMode: protocol.ProvideMode_Network})
		if !frame.Raw {
			MessagePoolReturn(frame.MessageBytes)
		}
		accepted := before < provider.packetStatsCounters.remoteIngressPacketCount.Load()
		if accepted {
			MessagePoolReturn(packet) // ClientReceive borrowed the caller's root.
		}
		return accepted
	}
	path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(10, 0, 0, 1).To4(), SourcePort: 40000,
		DestinationIp: net.IPv4(203, 0, 113, 1).To4(), DestinationPort: 443}
	handshake, firstData, allowAck, complete := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	var allowAckOnce sync.Once
	unblockAck := func() { allowAckOnce.Do(func() { close(allowAck) }) }
	defer func() {
		// A setup failure must release the callback and dispatch barriers
		// before joining the NAT, rather than waiting for the test deadline and
		// reporting teardown cancellation as additional ACK-admission failures.
		cancel()
		unblockAck()
		unblockDispatch()
		nat.CloseAndWait(context.Background())
	}()
	var handshakeOnce sync.Once
	var dataStarted atomic.Bool
	var received atomic.Int64
	var receiveLock sync.Mutex
	var receiveBase, receiveNext uint32
	var receiveStarted bool
	var queueRefusals, ackAdmissions atomic.Int64
	const total = 32 * 1024
	nat.AddReceivePacketCallback(func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		if ctx.Err() != nil {
			return
		}
		_, sourceIp, destinationIp, transport, ok := parseIpv4(packet)
		var tcp parsedTcp
		if !ok || !parseTcpPacket(sourceIp, destinationIp, transport, &tcp) || (!tcp.syn && len(tcp.payload) == 0) {
			return
		}
		if len(tcp.payload) != 0 && dataStarted.CompareAndSwap(false, true) {
			close(firstData)
			select {
			case <-allowAck:
			case <-ctx.Done():
				return
			}
		}
		// A replay is not a second delivery. This peer acknowledges only its
		// contiguous frontier and never counts duplicate payload toward total.
		receiveLock.Lock()
		if tcp.syn && !receiveStarted {
			receiveBase = tcp.seq + 1
			receiveNext = receiveBase
			receiveStarted = true
		}
		end := tcp.seq + uint32(len(tcp.payload))
		if receiveStarted && !tcp.syn && int32(tcp.seq-receiveNext) <= 0 && 0 < int32(end-receiveNext) {
			receiveNext = end
		}
		ackNumber := receiveNext
		uniqueReceived := int64(uint32(receiveNext - receiveBase))
		received.Store(uniqueReceived)
		receiveLock.Unlock()
		state := ConnectionState{ipVersion: 4, sourceIp: path.DestinationIp, sourcePort: uint16(path.DestinationPort),
			destinationIp: path.SourceIp, destinationPort: uint16(path.SourcePort), sendSeq: ackNumber, windowSize: 65535}
		ack := state.tcpPacket(tcpFlagAck, 101, nil)
		memory, permitted := nat.reserveSendPacketsMemory([][]byte{ack})
		if !protocolOnlyFrame(protocol.MessageType_IpIpPacketToProvider, true, ack) || !permitted || memory.budget != nil || memory.bytes != 0 {
			memory.release()
			MessagePoolReturn(ack)
			t.Error("actual cumulative TCP ACK acquired or required packet-byte credit")
			return
		}
		if !sendPacket(ack) {
			MessagePoolReturn(ack)
			if ctx.Err() == nil {
				// This is a shared, nonblocking callback. With byte permission
				// proved above and the lifecycle open, false is queue capacity;
				// the next cumulative ACK/replay can regenerate this feedback.
				nat.sendLock.Lock()
				closing := nat.sendClosed
				nat.sendLock.Unlock()
				if closing {
					t.Error("live ACK fixture unexpectedly closed NAT admission")
				} else {
					queueRefusals.Add(1)
				}
			}
		} else {
			ackAdmissions.Add(1)
		}
		if tcp.syn {
			handshakeOnce.Do(func() { close(handshake) })
		}
		if uniqueReceived == total {
			select {
			case complete <- struct{}{}:
			default:
			}
		}
	})
	syn := MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagSyn, 100, nil))
	if !sendPacket(syn) {
		MessagePoolReturn(syn)
		t.Fatal("SYN rejected")
	}
	select {
	case <-handshake:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var sequence *TcpSequence
	select {
	case sequence = <-sequences:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The origin sends exactly one return chunk before the fill and the rest
	// after it. The reader cuts chunks at the read queue's cold depth (its
	// window and replay limits are larger here), so these segments fit that
	// queue without promotion and the fill captures no optional funding that a
	// later demotion could hand back to the reader. Every later chunk is then
	// retained only after an ACK releases an earlier one, which bounds the
	// peer's outstanding ACKs to about one chunk's segments.
	firstChunkByteCount := func() int {
		sequence.mutex.Lock()
		defer sequence.mutex.Unlock()
		tcp := sequence.tcpBufferSettings
		return min(tcp.ReadBufferByteCount, sequence.natPacketizationByteLimit(tcp.Mtu, tcp.MemoryColdWriteBatchSize))
	}()
	payload := bytes.Repeat([]byte{1}, total)
	pressured := make(chan struct{})
	written := make(chan error, 1)
	writerJoined := false
	defer func() {
		if !writerJoined {
			cancel()
			origin.Close()
			select {
			case <-written:
			case <-time.After(5 * time.Second):
				t.Error("origin writer did not join after cancellation")
			}
		}
	}()
	go func() {
		if _, err := origin.Write(payload[:firstChunkByteCount]); err != nil {
			written <- err
			return
		}
		select {
		case <-pressured:
		case <-ctx.Done():
			written <- ctx.Err()
			return
		}
		_, err := origin.Write(payload[firstChunkByteCount:])
		written <- err
	}()
	select {
	case <-firstData:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if heldDispatch {
		// The reader has retained the first chunk and waits on the origin.
		synctest.Wait()
	}
	// Fill atomically with respect to other legitimate claims; Available
	// followed by TryReserve is only an advisory snapshot and can correctly
	// fail under contention before this test starts.
	admissionRoot := budget.admissionRoot()
	admissionRoot.admissionLock.Lock()
	fill := budget.Available()
	filled := budget.tryReserveWithLock(fill)
	full := budget.UsedByteCount() == budget.TotalByteCount()
	admissionRoot.admissionLock.Unlock()
	if !filled {
		t.Fatal("could not fill data budget")
	}
	defer budget.Release(fill)
	if !full {
		t.Fatal("data budget was not full at the pressure boundary")
	}
	if workspace := sequence.IpPath().tcpReturnBatchWorkspace; workspace != nil && workspace.funded.Load() {
		t.Fatal("the fill captured the return queue's optional funding")
	}
	dispatchHeld.Store(heldDispatch)
	close(pressured)
	unblockAck()
	if heldDispatch {
		synctest.Wait()
		if heldSendPacketCount.Load() != 1 {
			t.Fatalf("dispatch held %d packets, want the first ACK after the fill", heldSendPacketCount.Load())
		}
		if got := received.Load(); got != int64(firstChunkByteCount) {
			t.Fatalf("source received %d bytes with every ACK held, want only the %d in flight at the fill", got, firstChunkByteCount)
		}
		// The first chunk's callback returned, so its packets' charges went
		// back, and only those: its replay copy is held until an ACK, and the
		// reader waits for its next chunk with nothing held.
		returnedByteCount := ByteCount(sequence.tcpBufferSettings.MemoryColdWriteBatchSize) * natTcpReturnPacketChargeByteCount(sequence.tcpBufferSettings)
		if free := budget.Available(); free != returnedByteCount {
			t.Fatalf("data budget has %d bytes free before any ACK was applied, want the first chunk's packets' %d", free, returnedByteCount)
		}
		unblockDispatch()
	}
	select {
	case <-complete:
	case <-ctx.Done():
		t.Fatalf("ACKs failed to release replay pressure: %v, bytes=%d", ctx.Err(), received.Load())
	}
	writeErr := <-written
	writerJoined = true
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	receiveLock.Lock()
	wantAck := receiveNext
	uniqueReceived := uint32(receiveNext - receiveBase)
	receiveLock.Unlock()
	if uniqueReceived != total || ackAdmissions.Load() == 0 {
		t.Fatalf("unique cumulative progress=%d, admitted ACKs=%d", uniqueReceived, ackAdmissions.Load())
	}
	for {
		sequence.mutex.Lock()
		actualAck, retained := sequence.receiveSeqAck, sequence.returnByteCount
		sequence.mutex.Unlock()
		if actualAck == wantAck && retained == 0 {
			if sequence.ctx.Err() != nil {
				t.Fatal("flow teardown cannot stand in for cumulative ACK progress")
			}
			break
		}
		select {
		case <-processed:
		case <-ctx.Done():
			t.Fatalf("final cumulative ACK did not retire actual return chunks: ack=%d want=%d retained=%d queue_refusals=%d", actualAck, wantAck, retained, queueRefusals.Load())
		}
	}
	if budget.UsedByteCount() > budget.TotalByteCount() {
		t.Fatal("TCP progress overdrew its budget")
	}
	t.Logf("unique_bytes=%d final_ack=%d retained_return_bytes=0 ack_admissions=%d zero_wait_queue_refusals=%d packet_byte_claim=0 ingress_count_cap=%d", uniqueReceived, wantAck, ackAdmissions.Load(), queueRefusals.Load(), cap(nat.sendPackets))
}

// A shared callback may regenerate an ACK refused by the existing count
// boundary. Refusal must leave its exact root with the caller; clearing that
// queue makes the same owner admissible without releasing DATA budget.
func TestNatMemoryProtocolQueueFullRefusalKeepsOwnerAndRecovers(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	budget := NewTransferMemoryBudget(mib(2))
	settings := DefaultLocalUserNatSettings()
	settings.MemoryBudget = budget
	settings.Log = NewNoopLogger()
	settings.TcpBufferSettings.EnableOrphanRst = false
	nat, err := TryNewLocalUserNat(ctx, "protocol-count-full", settings)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var held atomic.Bool
	processed := make(chan struct{}, natMemoryQueueCount+2)
	nat.beforeSendPacketForTest = func(*SendPacket) {
		if held.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	nat.afterSendPacketForTest = func() { processed <- struct{}{} }
	var fill ByteCount
	defer func() {
		cancel()
		unblock()
		if err := nat.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
		budget.Release(fill)
		if stats := budget.Stats(); stats.UsedByteCount != 0 || stats.ReservedByteCount != stats.ReleasedByteCount {
			t.Errorf("protocol queue cleanup leaked roots or DATA claims: %+v", stats)
		}
	}()
	available := budget.Available()
	if !budget.TryReserve(available) {
		t.Fatal("could not fill DATA before protocol admission")
	}
	fill = available
	if cap(nat.sendPackets) != natMemoryQueueCount || budget.Available() != 0 {
		t.Fatal("fixture lost the full ingress queue or full DATA budget")
	}
	path := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IPv4(10, 0, 0, 1), SourcePort: 40000,
		DestinationIp: net.IPv4(203, 0, 113, 1), DestinationPort: 443}
	template := ipOosTcpPacket(path, tcpFlagAck, nil)
	source := SourceId(NewId())
	offer := func() {
		packet := MessagePoolCopy(template)
		if !nat.SendPacket(source, protocol.ProvideMode_Network, packet, 0) {
			MessagePoolReturn(packet)
			t.Fatal("protocol ACK was refused before the fixed queue filled")
		}
	}
	offer()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first actual shard owner did not reach its barrier")
	}
	for range natMemoryQueueCount {
		offer()
	}
	if len(nat.sendPackets) != natMemoryQueueCount {
		t.Fatal("real shard barrier did not saturate exact ingress count")
	}
	refused := MessagePoolCopy(template)
	defer func() { MessagePoolReturn(refused) }()
	memory, permitted := nat.reserveSendPacketsMemory([][]byte{refused})
	if !permitted || memory.budget != nil || memory.bytes != 0 {
		memory.release()
		t.Fatal("protocol ACK did not have zero-byte permission at the count boundary")
	}
	before := budget.Stats()
	if nat.SendPacket(source, protocol.ProvideMode_Network, refused, 0) {
		refused = nil
		t.Fatal("zero-wait protocol send bypassed the full ingress queue")
	}
	if !bytes.Equal(refused, template) || budget.Stats() != before || len(nat.sendPackets) != natMemoryQueueCount {
		t.Fatal("count refusal consumed caller ownership or modified byte admission")
	}
	unblock()
	for range natMemoryQueueCount + 1 {
		select {
		case <-processed:
		case <-ctx.Done():
			t.Fatal("admitted protocol owners did not drain after the shard barrier")
		}
	}
	if !nat.SendPacket(source, protocol.ProvideMode_Network, refused, 0) {
		t.Fatal("same retained ACK owner did not recover after queue capacity returned")
	}
	refused = nil
	select {
	case <-processed:
	case <-ctx.Done():
		t.Fatal("recovered exact ACK owner did not reach final NAT disposition")
	}
	after := budget.Stats()
	// only counted, and only while they wait
	after.CountedByteCount = before.CountedByteCount
	if after != before || budget.Available() != 0 {
		t.Fatal("protocol count recovery required DATA capacity or a byte reserve")
	}
	t.Logf("queue_count_cap=%d forced_zero_wait_refusals=1 same_owner_recovered=true packet_byte_claim=0", cap(nat.sendPackets))
}
