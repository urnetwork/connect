package connect

// A nat TCP flow's claim on its ledger: established and idle it holds its
// lifetime claim (natTcpFlowMemoryByteCount) alone; while it moves data its
// reader reserves each chunk's packets, with the chunk's replay copy, before
// it builds them (natTcpReturnPacketChargeByteCount), each packet keeps its
// charge until its callback returns, and an idle flow again holds its lifetime
// claim alone; a chunk the ledger cannot fund holds the reader, and with it
// the stream, without dropping a byte.

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A budgeted flow's settings, normalized as the nat normalizes them.
func tcpWorkingSetSettings(budget *TransferMemoryBudget) *TcpBufferSettings {
	settings := DefaultLocalUserNatSettingsWithBufferSize(64)
	settings.MemoryBudget = budget
	return boundedNatMemorySettings(settings).TcpBufferSettings
}

// A chunk's packets are charged before the reader builds them, each packet's
// charge goes with it through the queue into its callback's batch, and the
// batch's charges go back once its callback returns: an idle queue holds
// nothing. A prepaid control carries no charge.
func TestTcpReturnReadQueueChargesEachPacketWhileItIsHeld(t *testing.T) {
	assertMessagePoolOwnership(t)
	budget := NewTransferMemoryBudget(mib(2))
	settings := tcpWorkingSetSettings(budget)
	packetCharge := natTcpReturnPacketChargeByteCount(settings)
	cold := ByteCount(settings.MemoryColdWriteBatchSize)
	if packetCharge <= 0 || cold != 2 {
		t.Fatalf("a budgeted flow charges %d a packet over a cold batch of %d", packetCharge, cold)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queue := newTcpReturnReadQueue(ctx, settings, newTcpReturnBatchWorkspace(ctx, settings))
	used := func(want ByteCount, what string) {
		t.Helper()
		if got := budget.UsedByteCount(); got != want {
			t.Fatalf("%s: the ledger holds %d, want %d", what, got, want)
		}
	}
	// builds count packets from one chunk and offers them, as the reader does
	chunk := func(count int) {
		t.Helper()
		before := budget.UsedByteCount()
		plan := tcpReturnChunkPlan{packetCount: count}
		_, chunkMemory, charged := queue.reserveChunk(plan, plan)
		if !charged {
			t.Fatal("the chunk's packets were refused")
		}
		used(before+ByteCount(count)*packetCharge, "a chunk's packets reserved before they are built")
		for range count {
			packet := MessagePoolCopy(make([]byte, DefaultMtu))
			charge := queue.packetCharge(&chunkMemory)
			if !queue.offer(packet, charge) {
				MessagePoolReturn(packet)
				charge.release()
				t.Fatal("the queue refused a packet")
			}
		}
		chunkMemory.release()
	}
	finish := func(batch [][]byte) {
		for _, packet := range batch {
			MessagePoolReturn(packet)
		}
		queue.finishBatch()
	}

	used(0, "a new queue")
	plan := tcpReturnChunkPlan{packetCount: int(cold)}
	_, chunkMemory, charged := queue.reserveChunk(plan, plan)
	if !charged {
		t.Fatal("the chunk's packets were refused")
	}
	used(cold*packetCharge, "a chunk's packets reserved before they are built")
	// a chunk that builds fewer packets gives back the rest
	packet := MessagePoolCopy(make([]byte, DefaultMtu))
	charge := queue.packetCharge(&chunkMemory)
	chunkMemory.release()
	used(packetCharge, "one packet built of a chunk's two")
	charge.release()
	MessagePoolReturn(packet)
	used(0, "a chunk that queued nothing")

	chunk(2)
	used(2*packetCharge, "two queued packets")
	batch, ok := queue.takeBatch(ctx, 0)
	if !ok || len(batch) != 2 {
		t.Fatalf("took %d packets", len(batch))
	}
	used(2*packetCharge, "a callback's batch")
	chunk(1)
	used(3*packetCharge, "a callback's batch and a chunk of one packet queued")
	finish(batch)
	used(packetCharge, "one queued packet")
	batch, ok = queue.takeBatch(ctx, 0)
	if !ok || len(batch) != 1 {
		t.Fatalf("took %d packets", len(batch))
	}
	finish(batch)
	used(0, "an idle flow")

	// a prepaid control carries no charge
	fin := MessagePoolCopy(make([]byte, 64))
	if !queue.offer(fin, natMemoryReservation{}) {
		MessagePoolReturn(fin)
		t.Fatal("the queue refused a control")
	}
	used(0, "a queued control")
	batch, ok = queue.takeBatch(ctx, 0)
	if !ok || len(batch) != 1 {
		t.Fatalf("took %d packets", len(batch))
	}
	finish(batch)
	used(0, "an idle flow")

	queue.close()
	queue.releaseAfterJoin()
	used(0, "a joined queue")
}

// A chunk whose packets the ledger cannot fund waits in the ledger's order,
// holding nothing, until the ledger has room; the flow's end ends the wait
// and gives back anything granted meanwhile.
func TestTcpReturnReadQueueUnfundedChunkWaitsForTheLedger(t *testing.T) {
	assertMessagePoolOwnership(t)
	settings := tcpWorkingSetSettings(NewTransferMemoryBudget(mib(2)))
	chunkBytes := ByteCount(settings.MemoryColdWriteBatchSize) * natTcpReturnPacketChargeByteCount(settings)
	budget := NewTransferMemoryBudget(chunkBytes)
	bounded := *settings
	bounded.MemoryBudget = budget
	waiting := make(chan struct{}, 1)
	bounded.beforeChunkPacketWaitForTest = func() {
		waiting <- struct{}{}
	}

	for _, cancelWait := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		queue := newTcpReturnReadQueue(ctx, &bounded, newTcpReturnBatchWorkspace(ctx, &bounded))
		other, ok := reserveNatMemory(budget, 1)
		if !ok {
			t.Fatal("the other owner was refused")
		}
		type reserved struct {
			memory natMemoryReservation
			ok     bool
		}
		held := make(chan reserved, 1)
		go func() {
			plan := tcpReturnChunkPlan{packetCount: bounded.MemoryColdWriteBatchSize}
			_, memory, ok := queue.reserveChunk(plan, plan)
			held <- reserved{memory: memory, ok: ok}
		}()
		<-waiting
		if used := budget.UsedByteCount(); used != 1 {
			t.Fatalf("a waiting chunk left the ledger at %d, want the other owner's 1", used)
		}
		if cancelWait {
			cancel()
		} else {
			other.release()
		}
		result := <-held
		if result.ok == cancelWait {
			t.Fatalf("the chunk's reservation returned %t, want %t", result.ok, !cancelWait)
		}
		if cancelWait {
			other.release()
			if used := budget.UsedByteCount(); used != 0 {
				t.Fatalf("an abandoned chunk left %d in the ledger", used)
			}
		} else {
			if used := budget.UsedByteCount(); used != chunkBytes || result.memory.bytes != chunkBytes {
				t.Fatalf("a granted chunk holds %d of the ledger's %d, want %d", result.memory.bytes, used, chunkBytes)
			}
			result.memory.release()
		}
		queue.close()
		queue.releaseAfterJoin()
		cancel()
	}
}

// A budgeted local nat bridged to a gVisor stack, as the device's local route
// is: the stack's TCP is the device's, the nat's flows dial loopback
// listeners. onReceive sees each packet the nat returns before the stack.
type tcpWorkingSetBridge struct {
	budget   *TransferMemoryBudget
	nat      *LocalUserNat
	tun      *Tun
	settings *TcpBufferSettings
	sequence atomic.Pointer[TcpSequence]
	// the nat's own claim, before any flow
	fixedByteCount ByteCount
}

// A bridge whose nat has a ledger of budgetByteCount. beforeChunkPacketWait
// is the flows' TcpBufferSettings.beforeChunkPacketWaitForTest; either hook
// may be nil.
func newTcpWorkingSetBridge(t *testing.T, ctx context.Context, budgetByteCount ByteCount, beforeChunkPacketWait func(), onReceive func([]byte)) *tcpWorkingSetBridge {
	t.Helper()
	bridge := &tcpWorkingSetBridge{budget: NewTransferMemoryBudget(budgetByteCount)}
	settings := DefaultLocalUserNatSettings()
	settings.MemoryBudget = bridge.budget
	settings.TcpBufferSettings.Log = NewNoopLogger()
	settings.TcpBufferSettings.beforeChunkPacketWaitForTest = beforeChunkPacketWait
	settings.TcpBufferSettings.beforeSequenceRunWithStateForTest = func(sequence *TcpSequence) {
		bridge.sequence.Store(sequence)
	}
	nat, err := TryNewLocalUserNat(ctx, "tcp-working-set", settings)
	if err != nil {
		t.Fatalf("admit the nat: %v", err)
	}
	bridge.nat = nat
	bridge.settings = nat.settings.TcpBufferSettings
	bridge.fixedByteCount = bridge.budget.UsedByteCount()
	tun, err := CreateTunWithDefaults(ctx)
	if err != nil {
		t.Fatalf("create the stack: %v", err)
	}
	bridge.tun = tun
	source := SourceId(NewId())
	done := make(chan struct{})
	go HandleError(func() {
		defer close(done)
		packets := make([][]byte, 64)
		for {
			n, err := tun.ReadBatch(packets)
			if err != nil {
				return
			}
			nat.SendPacketBatch(source, protocol.ProvideMode_Network, packets[:n], -1)
			clear(packets[:n])
		}
	})
	remove := nat.AddReceivePacketCallback(func(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
		if onReceive != nil {
			onReceive(packet)
		}
		tun.Write(packet)
	})
	t.Cleanup(func() {
		remove()
		nat.Close()
		tun.Close()
		<-done
	})
	return bridge
}

// The flow's lifetime claim and what its return chunks' metadata keeps: what
// an idle flow holds.
func (self *tcpWorkingSetBridge) idleByteCount() ByteCount {
	idle := self.fixedByteCount + natTcpFlowMemoryByteCount(self.settings)
	if sequence := self.sequence.Load(); sequence != nil {
		sequence.mutex.Lock()
		idle += sequence.returnMetadataByteCount
		sequence.mutex.Unlock()
	}
	return idle
}

// Waits on the ledger's releases until it holds want, or fails.
func (self *tcpWorkingSetBridge) awaitUsed(t *testing.T, want func() ByteCount, what string) {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		notify := self.budget.CapacityNotify()
		if self.budget.UsedByteCount() == want() {
			return
		}
		select {
		case <-notify:
		case <-timeout:
			t.Fatalf("%s: the ledger holds %d, want %d", what, self.budget.UsedByteCount(), want())
		}
	}
}

// A loopback listener whose one connection echoes what it reads.
func tcpWorkingSetEcho(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go HandleError(func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.Copy(conn, conn)
	})
	return listener
}

// Established and idle, a flow holds its lifetime claim alone. Moving data,
// each packet it returns is charged while the flow holds it, and once idle
// again the flow holds its lifetime claim alone.
func TestNatTcpFlowChargesItsPacketsOnlyWhileBusy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var bridge *tcpWorkingSetBridge
	var dataPackets atomic.Int64
	var shortCharges atomic.Int64
	bridge = newTcpWorkingSetBridge(t, ctx, mib(4), nil, func(packet []byte) {
		ipProtocol, sourceIp, destinationIp, transport, valid := parseIpv4(packet)
		var tcp parsedTcp
		if !valid || ipProtocol != ipProtocolNumberTcp ||
			!parseTcpPacket(sourceIp, destinationIp, transport, &tcp) || len(tcp.payload) == 0 {
			return
		}
		dataPackets.Add(1)
		// the packet was built under its charge, which it holds until its
		// callback returns
		if bridge.budget.UsedByteCount() < bridge.fixedByteCount+
			natTcpFlowMemoryByteCount(bridge.settings)+natTcpReturnPacketChargeByteCount(bridge.settings) {
			shortCharges.Add(1)
		}
	})
	listener := tcpWorkingSetEcho(t)
	conn, err := bridge.tun.DialContext(ctx, "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	bridge.awaitUsed(t, bridge.idleByteCount, "an established idle flow")
	if bridge.idleByteCount() != bridge.fixedByteCount+natTcpFlowMemoryByteCount(bridge.settings) {
		t.Fatal("a flow that moved no data kept return metadata")
	}

	payload := testingEgressPayload(5, 64*1024)
	echo := make([]byte, len(payload))
	readErr := make(chan error, 1)
	go HandleError(func() {
		_, err := readFullWithProgressDeadline(ctx, conn, echo, 10*time.Second)
		readErr <- err
	})
	if err := writeConnPhaseWithDeadline(ctx, conn, payload, 10*time.Second); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := <-readErr; err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(payload, echo) {
		t.Fatal("the echo differs")
	}
	if dataPackets.Load() == 0 || shortCharges.Load() != 0 {
		t.Fatalf("%d of %d returned data packets were not charged while held", shortCharges.Load(), dataPackets.Load())
	}

	bridge.awaitUsed(t, bridge.idleByteCount, "the flow idle again")
}

// A flow whose next packets the ledger cannot fund holds the bytes it read
// until the ledger has room, then returns every byte of the stream in order:
// none is dropped, and the flow is not reset.
func TestNatTcpUnfundedPacketsHoldTheStreamWithoutDroppingBytes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	waiting := make(chan struct{}, 1)
	var returnedBeforeFunding atomic.Int64
	var funded atomic.Bool
	bridge := newTcpWorkingSetBridge(t, ctx, mib(4), func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}, func(packet []byte) {
		if !funded.Load() {
			ipProtocol, sourceIp, destinationIp, transport, valid := parseIpv4(packet)
			var tcp parsedTcp
			if valid && ipProtocol == ipProtocolNumberTcp &&
				parseTcpPacket(sourceIp, destinationIp, transport, &tcp) && len(tcp.payload) != 0 {
				returnedBeforeFunding.Add(1)
			}
		}
	})

	payload := testingEgressPayload(9, 256*1024)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	write := make(chan struct{})
	go HandleError(func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		select {
		case <-write:
		case <-ctx.Done():
			return
		}
		conn.Write(payload)
	})
	conn, err := bridge.tun.DialContext(ctx, "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	bridge.awaitUsed(t, bridge.idleByteCount, "an established idle flow")

	// another owner takes every free byte, then the upstream writes
	other, ok := reserveNatMemory(bridge.budget, bridge.budget.TotalByteCount()-bridge.budget.UsedByteCount())
	if !ok {
		t.Fatal("the other owner was refused")
	}
	close(write)
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("the reader did not wait for its packets' charge")
	}
	if n := returnedBeforeFunding.Load(); n != 0 {
		t.Fatalf("%d data packets returned without their charge", n)
	}
	funded.Store(true)
	other.release()

	received := make([]byte, len(payload))
	if _, err := readFullWithProgressDeadline(ctx, conn, received, 10*time.Second); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(payload, received) {
		t.Fatal("the stream differs from what the upstream wrote")
	}
	var end [1]byte
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if n, err := conn.Read(end[:]); n != 0 || err != io.EOF {
		t.Fatalf("after the stream: %d bytes, %v; want the upstream's close", n, err)
	}
}
