package connect

// A flow's uploads leave its nat's ledger a return chunk, its first upload
// exempt (natFlowUploads, owner 2026-12-21: keep a return chunk free, first
// upload exempt). An upload is charged until its upstream takes it, and an
// upstream that stops reading keeps it until the flow's write timeout; uploads
// that took the ledger's last room kept every other flow's reader from its
// next chunk for as long.
//
// The nats run in synctest bubbles: what a flow has not received by the end of
// a wait it receives only once the stalled flow's write timeout ends it.

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/protocol"
)

// One flow's upstream stops reading and its source uploads until the nat
// refuses its data; another flow's upstream then answers. On a ledger whose
// flows' lifetime claims leave it the progress room (natFlowProgressByteCount),
// the stalled flow's uploads held 9,904 of its 14,136 bytes, the other flow's
// reader waited for a chunk of 4,440 with 4,232 free, and its response arrived
// only once the stalled flow's write timeout, 60 s, ended it.
func TestNatTcpStalledUploadLeavesAReturnChunk(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		budget := NewTransferMemoryBudget(mib(2))
		source := newNatScriptedTcpSource(t, ctx, budget)
		defer func() {
			cancel()
			source.stateLock.Lock()
			for _, flow := range source.flows {
				flow.origin.Close()
			}
			source.stateLock.Unlock()
			source.nat.CloseAndWait(context.Background())
		}()
		settings := source.nat.settings.TcpBufferSettings
		stalled := source.open(net.IPv4(203, 0, 113, 1), 40001)
		answered := source.open(net.IPv4(203, 0, 113, 2), 40002)
		synctest.Wait()
		idleByteCount := natMemoryFixedBytes + 2*natTcpFlowMemoryByteCount(settings)
		if used := budget.UsedByteCount(); used != idleByteCount {
			t.Fatalf("two idle flows hold %d of the ledger, want their claims and the nat's, %d", used, idleByteCount)
		}
		// other flows' lifetime claims take the ledger down to the progress
		// room they leave free (reserveNatFlowMemory)
		progressByteCount := natFlowProgressByteCount(settings.Mtu)
		other, ok := reserveNatMemory(budget, budget.Available()-progressByteCount)
		if !ok {
			t.Fatal("the other claims were refused")
		}
		defer other.release()

		// the stalled flow's upstream never reads: its first payload holds its
		// writer, and the rest queue behind it until the ledger refuses them
		payload := bytes.Repeat([]byte{0x5a}, 1200)
		for i := range 16 {
			seq := 101 + uint32(i*len(payload))
			source.send(stalled.packet(tcpFlagAck|tcpFlagPsh, seq, source.receiveNext(stalled), payload))
			synctest.Wait()
		}
		heldByteCount := budget.UsedByteCount() - idleByteCount - other.bytes
		if heldByteCount <= 0 {
			t.Fatal("the stalled flow's uploads hold nothing; its upstream took them")
		}
		t.Logf("the stalled flow's uploads hold %d of the %d-byte progress room, %d free", heldByteCount, progressByteCount, budget.Available())

		response := testingEgressPayload(5, 16*1024)
		go func() {
			answered.origin.Write(response)
		}()
		synctest.Wait()
		if received := source.receivedBytes(answered); !bytes.Equal(received, response) {
			t.Fatalf("beside a stalled upload holding %d of the %d-byte progress room a flow received %d of its %d-byte response, with %d bytes of the ledger free",
				heldByteCount, progressByteCount, len(received), len(response), budget.Available())
		}

		// once the stalled upstream reads again it gets the held uploads, in
		// order, and the flows hold their claims alone
		var drainLock sync.Mutex
		drained := []byte{}
		go func() {
			buffer := make([]byte, 64*1024)
			for {
				n, err := stalled.origin.Read(buffer)
				drainLock.Lock()
				drained = append(drained, buffer[:n]...)
				drainLock.Unlock()
				if err != nil {
					return
				}
			}
		}()
		synctest.Wait()
		drainLock.Lock()
		drainedByteCount := len(drained)
		inOrder := bytes.Equal(drained, bytes.Repeat(payload, drainedByteCount/len(payload)))
		drainLock.Unlock()
		if drainedByteCount == 0 || drainedByteCount%len(payload) != 0 || !inOrder {
			t.Errorf("the stalled upstream read %d bytes of the held uploads, in order %t", drainedByteCount, inOrder)
		}
		if used := budget.UsedByteCount(); used != idleByteCount+other.bytes {
			t.Errorf("with every upload taken and every response acknowledged the ledger holds %d, want the claims' %d",
				used-other.bytes, idleByteCount)
		}
	})
}

// A flow's first upload may take the ledger's last room; its second, while
// the first is held, is refused unless the ledger keeps a return chunk free
// after it. The ledger has room for the first packet beside its batch and less
// than a return chunk beside that, so only the exemption admits the first;
// then it has room for the second beside its batch and less than a return
// chunk beside that, so only the exemption would admit the second. The flow
// never runs: the test takes its packets from its queue, holding them as a
// stalled upstream's writer does.
func TestNatTcpSecondUploadLeavesAReturnChunk(t *testing.T) {
	for _, version := range []int{4, 6} {
		assertMessagePoolOwnership(t)
		synctest.Test(t, func(t *testing.T) {
			budget := NewTransferMemoryBudget(mib(2))
			f := newReliableTcpIngressFixture(t, version, budget)
			// the flow's SYN, a pure control charged nothing, goes
			(<-f.tcp.sendItems).release()
			synctest.Wait()
			returnChunkByteCount := natReturnChunkByteCount(f.nat.settings.TcpBufferSettings.Mtu)

			first := MessagePoolCopy(ipOosTcpPacketSequence(f.path, tcpFlagAck|tcpFlagPsh, 101, testingEgressPayload(3, 1000)))
			packetByteCount := natPacketMemoryByteCount(first)
			// the nat's batch of one packet, charged until its send shard
			// hands the packet to its flow (reserveSendPacketsMemory)
			batchByteCount := ByteCount(256+64) + packetByteCount
			other, ok := reserveNatMemory(budget, budget.Available()-(batchByteCount+packetByteCount+returnChunkByteCount-1))
			if !ok {
				t.Fatal("the other owners were refused")
			}
			defer other.release()
			if !f.nat.SendPacket(f.source, protocol.ProvideMode_Public, first, 0) {
				MessagePoolReturn(first)
				t.Fatal("the nat refused the first packet's batch")
			}
			<-f.processed
			synctest.Wait()
			var held *TcpSendItem
			select {
			case held = <-f.tcp.sendItems:
				defer held.release()
			default:
				t.Fatalf("ipv%d: a flow holding no uploads was refused its first, with room for it and %d bytes beside it, short of a return chunk of %d",
					version, returnChunkByteCount-1, returnChunkByteCount)
			}
			if held.tcp.seq != 101 {
				t.Fatalf("ipv%d: the flow's queue held seq %d, want its first upload's 101", version, held.tcp.seq)
			}
			heldAvailable := budget.Available()
			if want := batchByteCount + returnChunkByteCount - 1; heldAvailable != want {
				t.Fatalf("ipv%d: the flow's first upload leaves %d bytes of the ledger free, want %d", version, heldAvailable, want)
			}

			second := MessagePoolCopy(ipOosTcpPacketSequence(f.path, tcpFlagAck|tcpFlagPsh, 1101, testingEgressPayload(4, 1000)))
			if natPacketMemoryByteCount(second) != packetByteCount {
				MessagePoolReturn(second)
				t.Fatal("the second packet is charged differently from the first")
			}
			if !f.nat.SendPacket(f.source, protocol.ProvideMode_Public, second, 0) {
				MessagePoolReturn(second)
				t.Fatal("the nat refused the second packet's batch")
			}
			<-f.processed
			synctest.Wait()
			select {
			case admitted := <-f.tcp.sendItems:
				admitted.release()
				t.Errorf("ipv%d: a flow holding its first upload was admitted its second, seq %d, leaving %d bytes of the ledger free beside its batch, short of a return chunk of %d",
					version, admitted.tcp.seq, heldAvailable-batchByteCount-packetByteCount, returnChunkByteCount)
			default:
			}
			if available := budget.Available(); available != heldAvailable {
				t.Errorf("ipv%d: the refused second upload left %d bytes of the ledger free, want the %d its flow's first left", version, available, heldAvailable)
			}
		})
	}
}

// A provider's reliable ingress charges a TCP packet's credit to the nat
// ledger from its admission until its flow's upstream takes it, so a packet
// whose flow holds uploads leaves the ledger a reader's whole chunk, as the
// nat's own uploads do. A packet whose charge does not fit beside a chunk
// waits for the ledger, holding nothing of it, and is admitted, the same
// packet, once the ledger has the room. The flow never runs: the test takes
// its first upload from its queue, holding it as a stalled upstream's writer
// does.
func TestProviderReliableTcpStalledUploadLeavesAReturnChunk(t *testing.T) {
	for _, version := range []int{4, 6} {
		assertMessagePoolOwnership(t)
		synctest.Test(t, func(t *testing.T) {
			budget := NewTransferMemoryBudget(mib(2))
			f := newReliableTcpIngressFixture(t, version, budget)
			settings := f.nat.settings.TcpBufferSettings
			reader := &TcpSequence{tcpBufferSettings: settings, ConnectionState: ConnectionState{ipVersion: version}}
			// an unfilled window and socket read
			byteCount, packetCount := reader.returnChunkSizeWithLock(settings.ReadBufferByteCount, 1024*1024, settings.MemoryColdWriteBatchSize)
			plan := reader.planReturnChunkWithLock(byteCount)
			whole := ByteCount(packetCount)*natTcpReturnPacketChargeByteCount(settings) + plan.retainByteCount()

			// the flow's SYN, a pure control charged nothing, goes
			(<-f.tcp.sendItems).release()
			synctest.Wait()
			// the stalled flow's first upload
			firstPayload := testingEgressPayload(3, 1000)
			f.deliverSequence(101, firstPayload)
			synctest.Wait()
			var held *TcpSendItem
			select {
			case held = <-f.tcp.sendItems:
				defer held.release()
			default:
				t.Fatalf("ipv%d: the flow's first upload was not admitted", version)
			}

			payload := testingEgressPayload(4, 1000)
			seq := 101 + uint32(len(firstPayload))
			// the packet as the fixture delivers it
			packet := MessagePoolCopy(ipOosTcpPacketSequence(f.path, tcpFlagAck, seq, payload))
			packetByteCount := natPacketMemoryByteCount(packet)
			MessagePoolReturn(packet)
			// other owners leave the ledger room for the packet's charge, which
			// its flow holds once it is admitted, and less than a whole chunk
			// beside it; its credit, with its owner's 320 bytes, fits
			other, ok := reserveNatMemory(budget, budget.Available()-(packetByteCount+whole-1))
			if !ok {
				t.Fatal("the other owners were refused")
			}
			f.deliverSequence(seq, payload)
			synctest.Wait()
			t.Logf("ipv%d: with the stalled flow's first upload held and its next, of %d bytes, delivered, %d bytes of the ledger are free; a reader's whole chunk takes %d",
				version, len(payload), budget.Available(), whole)
			if available := budget.Available(); available < whole {
				t.Errorf("ipv%d: the stalled flow's next upload leaves %d bytes of the ledger free, short of a reader's whole chunk of %d",
					version, available, whole)
			}

			other.release()
			synctest.Wait()
			select {
			case item := <-f.tcp.sendItems:
				if item.tcp.seq != seq || !bytes.Equal(item.tcp.payload, payload) {
					t.Errorf("ipv%d: the waiting packet was admitted changed: seq=%d payload=%d bytes", version, item.tcp.seq, len(item.tcp.payload))
				}
				item.release()
			default:
				t.Errorf("ipv%d: the waiting packet was not admitted once the ledger had room", version)
			}
		})
	}
}

// On a provider's reliable ingress a flow's first upload may take the
// ledger's last room; its second, while the first is held, waits for the
// ledger holding none of its charge, and is admitted, the same packet, as the
// first goes. The ledger has room for the first packet's credit and less than
// a return chunk beside it, so only the exemption admits the first; then it has
// room for the second's credit and less than a return chunk beside that.
// The flow never runs: the test takes its packets from its queue, holding them
// as a stalled upstream's writer does.
func TestProviderReliableTcpSecondUploadWaitsHoldingNothing(t *testing.T) {
	for _, version := range []int{4, 6} {
		assertMessagePoolOwnership(t)
		synctest.Test(t, func(t *testing.T) {
			budget := NewTransferMemoryBudget(mib(2))
			f := newReliableTcpIngressFixture(t, version, budget)
			// the flow's SYN, a pure control charged nothing, goes
			(<-f.tcp.sendItems).release()
			synctest.Wait()
			returnChunkByteCount := natReturnChunkByteCount(f.nat.settings.TcpBufferSettings.Mtu)

			firstPayload := testingEgressPayload(3, 1000)
			secondPayload := testingEgressPayload(4, 1000)
			// the packets as the fixture delivers them
			packet := MessagePoolCopy(ipOosTcpPacketSequence(f.path, tcpFlagAck, 101, firstPayload))
			creditByteCount := providerReliablePacketByteCount + natPacketMemoryByteCount(packet)
			MessagePoolReturn(packet)
			other, ok := reserveNatMemory(budget, budget.Available()-(creditByteCount+returnChunkByteCount-1))
			if !ok {
				t.Fatal("the other owners were refused")
			}
			defer other.release()

			f.deliverSequence(101, firstPayload)
			synctest.Wait()
			var held *TcpSendItem
			select {
			case held = <-f.tcp.sendItems:
			default:
				t.Fatalf("ipv%d: a flow holding no uploads was refused its first, with room for its %d-byte credit and %d beside it, short of a return chunk of %d",
					version, creditByteCount, returnChunkByteCount-1, returnChunkByteCount)
			}
			// the packet's charge stays with its flow, and its owner's 320
			// bytes go back as it is admitted
			heldAvailable := budget.Available()
			if want := creditByteCount + returnChunkByteCount - 1 - natPacketMemoryByteCount(held.ipPacket); heldAvailable != want {
				held.release()
				t.Fatalf("ipv%d: the flow's first upload leaves %d bytes of the ledger free, want %d", version, heldAvailable, want)
			}

			f.deliverSequence(101+uint32(len(firstPayload)), secondPayload)
			synctest.Wait()
			select {
			case admitted := <-f.tcp.sendItems:
				admitted.release()
				t.Errorf("ipv%d: a flow holding its first upload was admitted its second, seq %d, leaving %d bytes of the ledger free, short of a return chunk of %d",
					version, admitted.tcp.seq, heldAvailable-creditByteCount, returnChunkByteCount)
			default:
			}
			if available := budget.Available(); available != heldAvailable {
				t.Errorf("ipv%d: the waiting second upload left %d bytes of the ledger free, want the %d its flow's first left: it holds %d of its charge",
					version, available, heldAvailable, heldAvailable-available)
			}

			// the first goes, and the second is admitted as the flow's first
			held.release()
			synctest.Wait()
			select {
			case item := <-f.tcp.sendItems:
				if item.tcp.seq != 101+uint32(len(firstPayload)) || !bytes.Equal(item.tcp.payload, secondPayload) {
					t.Errorf("ipv%d: the waiting packet was admitted changed: seq=%d payload=%d bytes", version, item.tcp.seq, len(item.tcp.payload))
				}
				item.release()
			default:
				t.Errorf("ipv%d: the waiting packet was not admitted once its flow's first upload went", version)
			}
		})
	}
}
