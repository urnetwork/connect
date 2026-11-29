package connect

import (
	"bytes"
	"context"
	"math"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

func inPlaceReturnSettings(settings *TcpBufferSettings) {
	settings.ReadBufferByteCount = 64
	settings.ReturnInPlaceReadByteCount = 16
	settings.ReturnReadBufferCacheCount = 1
}

// Recovery replays the exact bytes with reads kept in place.
func TestTcpReturnInPlaceRecoversHoles(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, row := range []struct {
		initial                 uint32
		dropOffset, payloadSize int
		deadline                time.Duration
		closeOrigin             bool
		ipVersion               int
	}{
		{100, 4, 32, 100 * time.Millisecond, false, 4},
		{100, 60, 64, 2100 * time.Millisecond, true, 4},
		{math.MaxUint32 - 10, 4, 32, 100 * time.Millisecond, false, 6},
		{100, 4, 3 * 64, 100 * time.Millisecond, false, 4},
	} {
		synctest.Test(t, func(t *testing.T) {
			checkTcpReturnHole(t, row.initial, row.dropOffset, row.payloadSize, row.deadline, row.closeOrigin, row.ipVersion, inPlaceReturnSettings)
		})
	}
}

func acknowledgeInPlaceReturn(seq *TcpSequence, ack uint32) {
	seq.mutex.Lock()
	defer seq.mutex.Unlock()
	seq.applySendAckWithLock(&parsedTcp{ack: true, ackNumber: ack, windowSize: 4096})
}

// A buffer is charged once and released, unwritten, with its last chunk, to the
// NAT's bounded list while a flow is open and the reader holds another; a read
// under half a buffer, or on a budgeted or disabled NAT, is copied.
func TestTcpReturnInPlaceBufferLifecycle(t *testing.T) {
	assertMessagePoolOwnership(t)
	budgeted, disabled := DefaultTcpBufferSettings(), DefaultTcpBufferSettings()
	budgeted.MemoryBudget = NewTransferMemoryBudget(mib(8))
	disabled.ReturnInPlaceReadByteCount = 0
	bulk := &tcpReturnSlab{buffer: make([]byte, 64), inPlace: true}
	if newTcpReadBufferCache(budgeted) != nil || newTcpReadBufferCache(disabled) != nil || (&TcpSequence{tcpBufferSettings: budgeted}).returnInPlace(bulk, 64) {
		t.Fatal("budgeted or disabled")
	}
	ctx, cancel := context.WithCancel(context.Background())
	budget := NewTransferMemoryBudget(4096)
	settings := &TcpBufferSettings{ReturnQueueBudget: budget}
	inPlaceReturnSettings(settings)
	cache := newTcpReadBufferCache(settings)
	seq := &TcpSequence{ctx: ctx, cancel: cancel, tcpBufferSettings: settings, readBuffers: cache,
		returnWake: make(chan struct{}, 1), returnCapacity: make(chan struct{}, 1),
		ConnectionState: ConnectionState{receiveSeq: 4096, receiveWindowSize: 4096},
	}
	if cache.put(bulk); cache.slabs != nil {
		t.Fatal("no open flow")
	}
	cache.openFlow()
	check := func(step string, used ByteCount, free *tcpReturnSlab) {
		t.Helper()
		if got := budget.UsedByteCount(); got != used || seq.returnFreeSlab != free {
			t.Fatal(step, got, used, seq.returnFreeSlab, free)
		}
	}
	slab := seq.takeReturnSlab()
	if !seq.returnInPlace(slab, len(slab.buffer)) || seq.returnInPlace(slab, len(slab.buffer)/2-1) {
		t.Fatal("threshold")
	}
	copy(slab.buffer, bytes.Repeat([]byte{7}, len(slab.buffer)))
	if !seq.retainReturnSlabChunk(slab, slab.buffer[:32], 0) || !seq.retainReturnSlabChunk(slab, slab.buffer[32:], 32) {
		t.Fatal("retain")
	}
	seq.releaseReturnSlab(slab)
	// the buffer once, two chunk records
	check("retained", 64+2*128, nil)
	next := seq.takeReturnSlab()
	if &next.buffer[0] == &slab.buffer[0] {
		t.Fatal("held")
	}
	acknowledgeInPlaceReturn(seq, 32)
	check("first chunk acknowledged", 64+128, nil)
	acknowledgeInPlaceReturn(seq, 64)
	check("last chunk acknowledged", 0, nil)
	if !bytes.Equal(slab.buffer, bytes.Repeat([]byte{7}, len(slab.buffer))) || !slices.Equal(cache.slabs, []*tcpReturnSlab{slab}) {
		t.Fatal("written or not listed")
	}
	// the reader's buffer becomes the flow's free one
	seq.releaseReturnSlab(next)
	cache.put(bulk)
	if seq.returnFreeSlab != next || !slices.Equal(cache.slabs, []*tcpReturnSlab{slab}) {
		t.Fatal("not free or unbounded")
	}
	if cache.take() != slab {
		t.Fatal("not taken")
	}
	cancel()
	seq.releaseReturnChunks()
	if seq.returnFreeSlab != nil || len(cache.slabs) != 0 || budget.UsedByteCount() != 0 {
		t.Fatal("listed or charged")
	}
	cache.put(bulk)
	cache.closeFlow()
	if cache.slabs != nil {
		t.Fatal("left")
	}
}

type readBufferFlow struct {
	seq    *TcpSequence
	origin net.Conn
	ack    func(ackNumber uint32)
	end    func()
}

// A flow run by TcpSequence.Run whose source acknowledges unless hold.
func startReadBufferFlow(t *testing.T, cache *tcpReadBufferCache, sourcePort uint16, hold bool) *readBufferFlow {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	local, origin := net.Pipe()
	settings := DefaultTcpBufferSettingsWithBufferSize(16)
	inPlaceReturnSettings(settings)
	settings.Log = NewNoopLogger()
	settings.Mtu = 44
	settings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) { return local, nil }}
	next := uint32(101)
	var seq *TcpSequence
	ack := func(ackNumber uint32) {
		packet := MessagePoolGet(40)
		if !seq.applyEstablishedPureAck(seq.source, TransferKey{}, &parsedTcp{ack: true, seq: 101, ackNumber: ackNumber, windowSize: math.MaxUint16}, packet) {
			MessagePoolReturn(packet)
		}
	}
	var callbackMutex sync.Mutex
	seq = NewTcpSequence(ctx, func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		callbackMutex.Lock()
		defer callbackMutex.Unlock()
		_, source, destination, transport, ok := parseIpv4(packet)
		var tcp parsedTcp
		if !ok || !parseTcpPacket(source, destination, transport, &tcp) {
			t.Error(packet)
		} else if tcp.syn {
			ack(next)
		} else if len(tcp.payload) != 0 && tcp.seq == next {
			next += uint32(len(tcp.payload))
			if !hold {
				ack(next)
			}
		}
	}, SourceId(NewId()), protocol.ProvideMode_Network, 4, net.IPv4(192, 0, 2, 2).To4(), sourcePort, net.IPv4(198, 51, 100, 2).To4(), 443, 100, settings)
	// as the NAT's TcpBuffer wires its flows
	seq.readBuffers = cache
	done := make(chan struct{})
	go func() { defer close(done); seq.Run() }()
	flow := &readBufferFlow{seq: seq, origin: origin, ack: ack, end: func() { cancel(); origin.Close(); <-done }}
	t.Cleanup(flow.end)
	packet := MessagePoolGet(40)
	if accepted, err := seq.send(&TcpSendItem{ipPacket: packet, tcp: parsedTcp{syn: true, seq: 100, windowSize: math.MaxUint16}}, -1); !accepted {
		MessagePoolReturn(packet)
		t.Fatal(err)
	}
	synctest.Wait()
	return flow
}

func readBufferCacheState(cache *tcpReadBufferCache) (flowCount int, slabs []*tcpReturnSlab, closed bool) {
	cache.stateLock.Lock()
	defer cache.stateLock.Unlock()
	return cache.flowCount, slices.Clone(cache.slabs), cache.closed
}

// Through Run: a bulk read acknowledged while the reader waits goes to the
// NAT's list: an idle flow keeps one read buffer.
func TestTcpReturnIdleFlowKeepsOneReadBuffer(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		settings := &TcpBufferSettings{}
		inPlaceReturnSettings(settings)
		cache := newTcpReadBufferCache(settings)
		flow := startReadBufferFlow(t, cache, 41005, true)
		seq := flow.seq
		flow.origin.Write(make([]byte, 64))
		synctest.Wait()
		seq.mutex.Lock()
		held, end := seq.returnChunks[seq.returnHead].slab, seq.receiveSeq
		seq.mutex.Unlock()
		flow.ack(end)
		synctest.Wait()
		seq.mutex.Lock()
		free := seq.returnFreeSlab
		seq.mutex.Unlock()
		if _, listed, _ := readBufferCacheState(cache); held == nil || free != nil || !slices.Equal(listed, []*tcpReturnSlab{held}) {
			t.Fatal(held, free)
		}
	})
}

// Through Run: an ended flow leaves its buffers to the open flow, which reads
// into one; the last flow takes them with it.
func TestTcpReturnNatFreeBuffersLiveOnlyWhileAFlowRuns(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		settings := &TcpBufferSettings{}
		inPlaceReturnSettings(settings)
		settings.ReturnReadBufferCacheCount = 4
		cache := newTcpReadBufferCache(settings)
		first := startReadBufferFlow(t, cache, 41001, false)
		second := startReadBufferFlow(t, cache, 41002, true)
		first.origin.Write(make([]byte, 3*64))
		synctest.Wait()
		first.end()
		flowCount, listed, _ := readBufferCacheState(cache)
		if flowCount != 1 || len(listed) == 0 {
			t.Fatal(flowCount, len(listed))
		}
		// a held read, then one into the NAT's buffer
		for range 2 {
			second.origin.Write(make([]byte, 64))
			synctest.Wait()
		}
		second.seq.mutex.Lock()
		chunks := slices.Clone(second.seq.returnChunks[second.seq.returnHead:])
		second.seq.mutex.Unlock()
		if len(chunks) != 2 || !slices.Contains(listed, chunks[1].slab) {
			t.Fatal(len(chunks))
		}
		second.end()
		if flowCount, slabs, _ := readBufferCacheState(cache); flowCount != 0 || slabs != nil {
			t.Fatal(flowCount, len(slabs))
		}
	})
}

// An unbudgeted NAT's free list ends with its close.
func TestLocalUserNatFreeReadBuffersEndWithTheNat(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	nat := NewLocalUserNat(ctx, "readBuffers", DefaultLocalUserNatSettings())
	if nat.tcpReadBuffers == nil {
		t.Fatal()
	}
	nat.tcpReadBuffers.openFlow()
	nat.tcpReadBuffers.put(&tcpReturnSlab{buffer: make([]byte, nat.tcpReadBuffers.bufferByteCount), inPlace: true})
	if err := nat.CloseAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	if _, slabs, closed := readBufferCacheState(nat.tcpReadBuffers); !closed || slabs != nil {
		t.Fatal(closed, len(slabs))
	}
}

func unsizedPoolsForTest(t *testing.T) func() (c [5]int) {
	n := InitialMessagePoolByteCount
	ResizeMessagePools(n/3, n-n/3)
	poolsLock.Lock()
	poolsSized = false
	clear(poolHolders)
	poolsLock.Unlock()
	t.Cleanup(func() { ResizeMessagePools(n/2, n/2) })
	return func() (c [5]int) {
		for i, pool := range orderedMessagePools() {
			c[i] = pool.capacity()
		}
		return
	}
}

func startPoolTestProvider(t *testing.T, share ByteCount) *RemoteUserNatProvider {
	settings := DefaultClientSettings()
	if 0 < share {
		settings.SendBufferSettings.ResendQueueBudget = NewTransferMemoryBudget(share)
	}
	client := NewClient(t.Context(), NewId(), NewNoContractClientOob(), settings)
	provider, err := TryNewRemoteUserNatProvider(client, NewLocalUserNat(t.Context(), "pool", DefaultLocalUserNatSettings()), nil)
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

// A provider holds its reachable window until Close (twice over where a packet
// shares the Pack's class); a client alone, or a sized host, holds nothing.
func TestProviderHoldsItsWindowUntilClose(t *testing.T) {
	group, pack := ByteCount(sendPackH1EstablishedGroupMaxMessageByteCount), orderedMessagePools()[providerPackPoolIndex]
	classes := ByteCount(1)
	if held := providerHoldPools(); held[0] == held[1] {
		classes = 2
	}
	for _, c := range []struct{ budget, share, frames ByteCount }{{0, 0, mib(8)/group + 1}, {3 * mib(273), mib(273) * 3 / 70, mib(8)/group + 1}, {3 * mib(64), mib(64) * 3 / 70, mib(64)*3/70/group + 1}, {mib(64), 0, mib(4) / ByteCount(pack.size)}} {
		capacities := unsizedPoolsForTest(t)
		initial := capacities()
		SetMemoryBudget(c.budget)
		NewClient(t.Context(), NewId(), NewNoContractClientOob(), DefaultClientSettings())
		unraised := capacities()
		provider := startPoolTestProvider(t, c.share)
		frames := make([][]byte, mib(2)/group)
		for i := range frames {
			frames[i] = MessagePoolGet(int(group))
		}
		for _, frame := range frames {
			MessagePoolReturn(frame)
		}
		held, kept := capacities(), pack.snapshot().retained
		provider.Close()
		SetMemoryBudget(0)
		if unraised != initial || held[providerPackPoolIndex] != int(c.frames*classes) || kept < len(frames) || capacities() != initial {
			t.Fatal(c, unraised, held, kept, capacities())
		}
	}
	ResizeMessagePools(mib(1), mib(1))
	sized := pack.capacity()
	startPoolTestProvider(t, 0)
	if got := pack.capacity(); got != sized {
		t.Fatal(sized, got)
	}
}
