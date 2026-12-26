// Memory bounds of the transfer receive path. A real receiving Client reads
// complete wire Packs from its route and runs the production receive pump:
// owned decode (decodePackOwned, decodedPackOwnerPool.take), the handoff to a
// ReceiveSequence and its out-of-order hold. A synthetic source writes those
// Packs straight to the route, so no sender flow control limits what the
// receiver is offered; only the receiver's own budgets can bound it.
//
// The budgets are a synthetic unit-test geometry (transfer root, client, rx
// and encoded pack leaves), not an sdk profile. Every measure is structural
// (budget use, queue lengths) or the message pool's outstanding roots, read
// after a synctest quiescence barrier, so a run never depends on host speed.
package connect

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Settings of one receive-bound fixture.
type memoryBoundReceiveSettings struct {
	rootByteCount ByteCount
	rxByteCount   ByteCount
	packByteCount ByteCount
	// Frames per offered Pack. Each frame is one full-MTU raw IP packet.
	frameCount int
}

// A root larger than the rx leaf, so a missing rx charge would show as root
// use and pool growth past the leaf rather than as a refused reservation.
func memoryBoundReceiveTestSettings() memoryBoundReceiveSettings {
	return memoryBoundReceiveSettings{
		rootByteCount: mib(4),
		rxByteCount:   kib(128),
		packByteCount: kib(256),
		frameCount:    8,
	}
}

// One real receiving Client on in-memory routes, owned by a synctest bubble.
// Cleanup closes the client, drains both routes and checks every budget
// returns to zero.
type memoryBoundReceiveFixture struct {
	t                   *testing.T
	ctx                 context.Context
	settings            memoryBoundReceiveSettings
	root                *TransferMemoryBudget
	client              *TransferMemoryBudget
	rx                  *TransferMemoryBudget
	pack                *TransferMemoryBudget
	receiver            *Client
	in                  Route
	out                 Route
	source              Id
	sequenceId          Id
	frames              []*protocol.Frame
	deliveredFrameCount atomic.Int64
}

// park, when set, holds every receive sequence before its first dequeue until
// its channel closes, as a consumer that has stopped reading.
func newMemoryBoundReceiveFixture(t *testing.T, settings memoryBoundReceiveSettings, park <-chan struct{}) *memoryBoundReceiveFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	root := NewTransferMemoryBudget(settings.rootByteCount)
	client := NewTransferMemoryBudgetWithParent(settings.rootByteCount, root)
	rx := NewTransferMemoryBudgetWithParent(settings.rxByteCount, client)
	pack := NewTransferMemoryBudgetWithParent(settings.packByteCount, client)

	clientSettings := DefaultClientSettings()
	clientSettings.Log = NewNoopLogger()
	clientSettings.EncryptionSettings.Mode = EncryptionModeOff
	clientSettings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
	receive := clientSettings.ReceiveBufferSettings
	receive.WindowSizing = WindowSizingConstant
	receive.ApplyWindowSizing()
	receive.ReceiveQueueBudget = rx
	receive.PackQueueBudget = pack
	receive.ReceiveQueueRetainedByteAccounting = true
	receive.PackQueueRetainedByteAccounting = false
	receive.ReceiveQueueMinByteCount = 0
	receive.ReceiveQueueMaxByteCount = settings.rxByteCount
	// The handoff channel is deliberately far deeper than the budget allows,
	// so only the budgets can bound what the receiver keeps.
	receive.SequenceBufferSize = 4096
	receive.H1SequenceBufferSize = 4096
	receive.SequenceBufferByteCount = mib(64)
	receive.H1SequenceBufferByteCount = mib(64)
	receive.ReliablePackHandoffTimeout = -1
	receive.H1PackHandoffTimeout = -1
	receive.AckCompressTimeout = 0
	if park != nil {
		receive.beforeRunReceiveSequenceForTest = func(receiveSequenceId) {
			select {
			case <-park:
			case <-ctx.Done():
			}
		}
	}

	fixture := &memoryBoundReceiveFixture{
		t:          t,
		ctx:        ctx,
		settings:   settings,
		root:       root,
		client:     client,
		rx:         rx,
		pack:       pack,
		receiver:   NewClient(ctx, NewId(), NewNoContractClientOob(), clientSettings),
		in:         make(Route, 16),
		out:        make(Route, 4096),
		source:     NewId(),
		sequenceId: NewId(),
	}
	// Plain Go bytes: every offered Pack copies them into its own pooled wire.
	payload := bytes.Repeat([]byte{0x42}, 1280-Ipv4HeaderSizeWithoutExtensions-TcpHeaderSizeWithoutExtensions)
	for range settings.frameCount {
		frame, err := ipPacketFromProviderFrame(ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, 7, payload), DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		fixture.frames = append(fixture.frames, frame)
	}
	fixture.receiver.ContractManager().AddNoContractPeer(fixture.source)
	fixture.receiver.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{fixture.out})
	fixture.receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{fixture.in})
	fixture.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		fixture.deliveredFrameCount.Add(int64(len(frames)))
	})
	t.Cleanup(func() {
		cancel()
		if err := fixture.receiver.CloseAndWait(context.Background()); err != nil {
			t.Errorf("close receiver: %v", err)
		}
		fixture.drain()
		for _, budget := range []*TransferMemoryBudget{rx, pack, client, root} {
			assertRetainedBudgetBalance(t, budget)
		}
	})
	synctest.Wait()
	fixture.drain()
	return fixture
}

// Writes one complete Pack of the source's sequence to the receive route and
// waits until the receive pump has admitted or refused it.
func (self *memoryBoundReceiveFixture) offer(sequenceNumber uint64) {
	self.t.Helper()
	wire := marshalSendPackTransferFrame(&sendPackFrame{
		path:           TransferPath{SourceId: self.source, DestinationId: self.receiver.ClientId()},
		messageId:      NewId(),
		sequenceId:     self.sequenceId,
		sequenceNumber: sequenceNumber,
		head:           sequenceNumber == 0,
		frames:         self.frames,
	})
	self.in <- wire
	synctest.Wait()
}

// Returns everything the receiver wrote (acknowledgements, notices) so the
// pool count afterwards holds only what the receiver itself retains.
func (self *memoryBoundReceiveFixture) drain() {
	for len(self.out) != 0 {
		MessagePoolReturn(<-self.out)
	}
	for len(self.in) != 0 {
		MessagePoolReturn(<-self.in)
	}
}

// The source's one receive sequence, read after quiescence.
func (self *memoryBoundReceiveFixture) sequence() *ReceiveSequence {
	self.t.Helper()
	synctest.Wait()
	self.receiver.receiveBuffer.mutex.Lock()
	defer self.receiver.receiveBuffer.mutex.Unlock()
	for _, sequence := range self.receiver.receiveBuffer.receiveSequences {
		if sequence.source.SourceId == self.source {
			return sequence
		}
	}
	self.t.Fatal("the receiver opened no sequence for the source")
	return nil
}

// Pool roots a Pack's decoded owner keeps: its payload copies alone are one
// 2 KiB root per frame, so no held Pack costs less than this.
func (self *memoryBoundReceiveFixture) minimumPackRootByteCount() ByteCount {
	return ByteCount(self.settings.frameCount) * kib(2)
}

// A consumer that stops reading must not let the decoded Packs waiting for it
// grow with what the peer sends. Packs offered past a parked sequence are paid
// from the rx leaf before the pump decodes them; the rest are refused and
// their wire buffers returned. The Packs held, the rx and root use, and the
// pool roots the receiver keeps are the same for 16 offered Packs as for 256,
// and stay under the rx leaf. 256 unbounded Packs would hold about 7 MiB.
func TestMemoryBoundTransferReceiveQueuedPacksHeldByRoot(t *testing.T) {
	assertMessagePoolOwnership(t)
	settings := memoryBoundReceiveTestSettings()
	heldCounts := map[int]int{}
	for _, offerCount := range []int{16, 256} {
		synctest.Test(t, func(t *testing.T) {
			park := make(chan struct{})
			fixture := newMemoryBoundReceiveFixture(t, settings, park)
			defer func() {
				select {
				case <-park:
				default:
					close(park)
				}
			}()
			beforeRoots, beforeBytes := messagePoolOutstandingSnapshot()
			for number := range offerCount {
				fixture.offer(uint64(number))
			}
			sequence := fixture.sequence()
			fixture.drain()
			afterRoots, afterBytes := messagePoolOutstandingSnapshot()
			held := len(sequence.packs)
			heldCounts[offerCount] = held
			newBytes := afterBytes - beforeBytes
			t.Logf("[memory-bound-receive-queued] offered=%d held=%d rx_used=%d root_used=%d new_pool_roots=%d new_pool_bytes=%d refused=%d",
				offerCount, held, fixture.rx.UsedByteCount(), fixture.root.UsedByteCount(),
				int64(afterRoots)-int64(beforeRoots), newBytes, fixture.receiver.receivePackDecodeOwnerRefusalCount.Load())

			if held == 0 {
				t.Fatal("the parked sequence holds no Pack: the fixture did not reach the receive handoff")
			}
			if maxHeld := int(settings.rxByteCount / fixture.minimumPackRootByteCount()); maxHeld < held {
				t.Fatalf("%d decoded Packs held past a parked consumer, more than the %d the rx leaf of %d bytes can pay for", held, maxHeld, settings.rxByteCount)
			}
			if used := fixture.rx.UsedByteCount(); settings.rxByteCount < used {
				t.Fatalf("rx use %d is over its leaf %d", used, settings.rxByteCount)
			}
			// The root has room for the whole offer; only the rx leaf can stop it.
			if used := fixture.root.UsedByteCount(); settings.rxByteCount < used {
				t.Fatalf("root use %d is over the rx leaf %d: receive memory was charged outside it", used, settings.rxByteCount)
			}
			// Each held Pack's carrier and payload copies are pool roots it
			// charged to rx; nothing else in the bubble holds a root here.
			if settings.rxByteCount < newBytes {
				t.Fatalf("the receiver keeps %d new pool bytes, more than its rx leaf %d", newBytes, settings.rxByteCount)
			}
			if refused := fixture.receiver.receivePackDecodeOwnerRefusalCount.Load(); refused == 0 {
				t.Fatal("no Pack was refused: the offer never exceeded the rx leaf")
			}

			// The consumer resumes: every held Pack is delivered in order and
			// its memory returns.
			close(park)
			synctest.Wait()
			if delivered := fixture.deliveredFrameCount.Load(); delivered != int64(held*settings.frameCount) {
				t.Fatalf("resumed sequence delivered %d frames, want the %d of its %d held Packs", delivered, held*settings.frameCount, held)
			}
		})
	}
	if heldCounts[16] != heldCounts[256] {
		t.Fatalf("Packs held past a parked consumer grew with the offer: %d for 16, %d for 256", heldCounts[16], heldCounts[256])
	}
}

// A lost Pack at the head of a running sequence makes the receiver hold every
// later Pack until the gap fills. That hold must stay under the rx leaf however
// far the peer runs ahead: the Packs held out of order, the rx and root use and
// the receiver's pool roots are the same for 16 Packs past the gap as for 256.
func TestMemoryBoundTransferReceiveOutOfOrderPacksHeldByRoot(t *testing.T) {
	assertMessagePoolOwnership(t)
	settings := memoryBoundReceiveTestSettings()
	heldCounts := map[int]int{}
	for _, offerCount := range []int{16, 256} {
		synctest.Test(t, func(t *testing.T) {
			fixture := newMemoryBoundReceiveFixture(t, settings, nil)
			fixture.offer(0)
			if delivered := fixture.deliveredFrameCount.Load(); delivered != int64(settings.frameCount) {
				t.Fatalf("the head Pack delivered %d frames, want %d", delivered, settings.frameCount)
			}
			fixture.drain()
			beforeRoots, beforeBytes := messagePoolOutstandingSnapshot()
			// Pack 1 is lost; the peer keeps sending.
			for number := range offerCount {
				fixture.offer(uint64(2 + number))
			}
			sequence := fixture.sequence()
			fixture.drain()
			afterRoots, afterBytes := messagePoolOutstandingSnapshot()
			held, heldByteCount := sequence.receiveQueue.QueueSize()
			heldCounts[offerCount] = held
			newBytes := afterBytes - beforeBytes
			t.Logf("[memory-bound-receive-out-of-order] offered=%d held=%d held_bytes=%d rx_used=%d root_used=%d new_pool_roots=%d new_pool_bytes=%d",
				offerCount, held, heldByteCount, fixture.rx.UsedByteCount(), fixture.root.UsedByteCount(),
				int64(afterRoots)-int64(beforeRoots), newBytes)

			if delivered := fixture.deliveredFrameCount.Load(); delivered != int64(settings.frameCount) {
				t.Fatalf("frames past the gap were delivered: %d", delivered)
			}
			if held == 0 {
				t.Fatal("the sequence holds no Pack past the gap: the fixture did not reach the out-of-order hold")
			}
			if maxHeld := int(settings.rxByteCount / fixture.minimumPackRootByteCount()); maxHeld < held {
				t.Fatalf("%d Packs held past the gap, more than the %d the rx leaf of %d bytes can pay for", held, maxHeld, settings.rxByteCount)
			}
			if used := fixture.root.UsedByteCount(); settings.rxByteCount < used {
				t.Fatalf("root use %d is over the rx leaf %d: receive memory was charged outside it", used, settings.rxByteCount)
			}
			if settings.rxByteCount < newBytes {
				t.Fatalf("the receiver keeps %d new pool bytes past the gap, more than its rx leaf %d", newBytes, settings.rxByteCount)
			}
		})
	}
	if heldCounts[16] != heldCounts[256] {
		t.Fatalf("Packs held past a gap grew with the offer: %d for 16, %d for 256", heldCounts[16], heldCounts[256])
	}
}

// Encrypted traffic adds the decrypt step (Client.unwrapFrame and
// sequenceCipher.Open) ahead of the owned decode. Its transient plaintext and
// wrapper overlap are paid once, as a fixed scratch reservation sized by the
// largest carrier; the decrypted carrier a held Pack keeps is charged to the
// rx leaf. With the receiver's consumer stalled after the handshake, a sender
// offering 64 or 512 messages leaves the same scratch, rx and root use, all
// under the rx leaf plus that scratch; once the consumer resumes every
// accepted message ends and rx drains to zero.
func TestMemoryBoundTransferReceiveDecryptedPacksHeldByRoot(t *testing.T) {
	const rxByteCount = 64 * 1024
	const messageByteCount = 1024
	assertMessagePoolOwnership(t)
	scratchByteCounts := map[int]int64{}
	for _, offerCount := range []int{64, 512} {
		ownedTestWireSynctest(t, func(t *testing.T) {
			root := NewTransferMemoryBudget(mib(4))
			client := NewTransferMemoryBudgetWithParent(mib(4), root)
			rx := NewTransferMemoryBudgetWithParent(rxByteCount, client)
			ids := [2]Id{NewId(), NewId()}
			p := newTlsWirePair(t, ids, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
				if side != 1 {
					return
				}
				receive := settings.ReceiveBufferSettings
				receive.ReceiveQueueBudget = rx
				receive.ReceiveQueueRetainedByteAccounting = true
				receive.ReceiveQueueMinByteCount = 0
				receive.ReceiveQueueMaxByteCount = rxByteCount
				receive.SequenceBufferSize = 4096
				receive.H1SequenceBufferSize = 4096
				receive.SequenceBufferByteCount = mib(64)
				receive.H1SequenceBufferByteCount = mib(64)
				receive.ReliablePackHandoffTimeout = -1
				receive.H1PackHandoffTimeout = -1
			})
			var stalled atomic.Bool
			resume := make(chan struct{})
			resumeOnce := func() {
				select {
				case <-resume:
				default:
					close(resume)
				}
			}
			defer func() {
				resumeOnce()
				p.close()
				for _, budget := range []*TransferMemoryBudget{rx, client, root} {
					assertRetainedBudgetBalance(t, budget)
				}
			}()
			// The consumer, as a tun write that has stopped draining.
			p.clients[1].AddReceiveCallback(func(TransferPath, []*protocol.Frame, Peer) {
				if stalled.Load() {
					select {
					case <-resume:
					case <-p.ctx.Done():
					}
				}
			})
			if err := p.waitResult("handshake and first delivery", p.send("warm")); err != nil {
				t.Fatalf("warm message: %v", err)
			}
			receiver := p.clients[1]
			scratch := receiver.receiveDecodeReservedByteCount.Load()
			if scratch == 0 {
				t.Fatal("the encrypted receive pump paid no decrypt scratch: the decrypt path did not run")
			}

			stalled.Store(true)
			accepted := 0
			var acked, terminal atomic.Int64
			for index := range offerCount {
				frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{
					Content: string(bytes.Repeat([]byte{byte('a' + index%26)}, messageByteCount)),
				})
				ok, _ := p.clients[0].SendWithTimeoutDetailed(frame, ids[1], func(err error) {
					if err == nil {
						acked.Add(1)
					}
					terminal.Add(1)
				}, 0)
				if !ok {
					MessagePoolReturn(frame.MessageBytes)
					continue
				}
				accepted++
			}
			// Let the sender's retransmit timers run against the stalled
			// receiver for a while of synctest time.
			for range 30 {
				time.Sleep(time.Second)
			}
			synctest.Wait()
			heldScratch := receiver.receiveDecodeReservedByteCount.Load()
			scratchByteCounts[offerCount] = heldScratch
			t.Logf("[memory-bound-receive-decrypted] offered=%d accepted=%d scratch=%d rx_used=%d root_used=%d",
				offerCount, accepted, heldScratch, rx.UsedByteCount(), root.UsedByteCount())

			if accepted == 0 {
				t.Fatal("the sender accepted nothing")
			}
			if heldScratch != scratch {
				t.Fatalf("decrypt scratch moved from %d to %d under load: it is not a fixed reservation", scratch, heldScratch)
			}
			if used := rx.UsedByteCount(); rxByteCount < used {
				t.Fatalf("rx use %d is over its leaf %d", used, rxByteCount)
			}
			if used := root.UsedByteCount(); ByteCount(rxByteCount)+ByteCount(heldScratch) < used {
				t.Fatalf("root use %d is over the rx leaf %d plus decrypt scratch %d", used, rxByteCount, heldScratch)
			}
			// Some of the offer is held: the bound is reached, not avoided.
			if used := rx.UsedByteCount(); used < rxByteCount/2 {
				t.Fatalf("rx use %d is under half its leaf %d: the stalled consumer was never filled", used, rxByteCount)
			}

			// The consumer resumes: every accepted message ends, delivered and
			// acknowledged or expired by the sender's own deadline while the
			// consumer was stalled, and the receiver's memory drains.
			resumeOnce()
			for range 600 {
				if terminal.Load() == int64(accepted) {
					break
				}
				time.Sleep(time.Second)
			}
			synctest.Wait()
			if terminal.Load() != int64(accepted) || acked.Load() == 0 {
				t.Fatalf("after the consumer resumed %d of %d accepted messages ended (%d acknowledged)", terminal.Load(), accepted, acked.Load())
			}
			// Packs the sender gave up on can still sit past a gap it will
			// never fill; the receive sequence's own gap and idle timeouts
			// return them.
			for range 600 {
				if rx.UsedByteCount() == 0 {
					break
				}
				time.Sleep(time.Second)
			}
			if used := rx.UsedByteCount(); used != 0 {
				t.Fatalf("rx still holds %d bytes ten minutes after every message ended", used)
			}
		})
	}
	if scratchByteCounts[64] != scratchByteCounts[512] {
		t.Fatalf("decrypt scratch grew with the offer: %d for 64, %d for 512", scratchByteCounts[64], scratchByteCounts[512])
	}
}
