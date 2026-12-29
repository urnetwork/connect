// A transfer root cut below what a provider's receive hold already holds must
// not pin it either. A provider's TCP head also prepays its downstream owner
// before acceptance, and that growth must pass the cut too. Real Client
// ingress, a real provider NAT and its held TCP queue, and an RX sibling for
// head recovery under the root, as the sdk's provider generation has. Every
// transition is a synctest wait boundary; the sender's own retransmission
// timer supplies the head's retransmissions.
package connect

import (
	"bytes"
	"context"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

type receiveRootCutProviderFixture struct {
	*windowRoundFixture
	root, rx, recovery, natBudget *TransferMemoryBudget
	nat                           *LocalUserNat
	provider                      *RemoteUserNatProvider
	tcp                           *TcpSequence
	path                          *IpPath
	sequence                      *ReceiveSequence
	ackCounts                     map[uint64]int
	nextTcpSequence               uint32
	closed                        bool
}

// The warm round delivers one Pack before the provider exists. The NAT's TCP
// sequence is created by a SYN and held, so its queue keeps what it admits.
func newReceiveRootCutProviderFixture(t *testing.T) *receiveRootCutProviderFixture {
	t.Helper()
	root := NewTransferMemoryBudget(mib(4))
	self := &receiveRootCutProviderFixture{
		root:            root,
		rx:              NewTransferMemoryBudgetWithParent(kib(64), root),
		recovery:        NewTransferMemoryBudgetWithParent(kib(64), root),
		natBudget:       NewTransferMemoryBudgetWithParent(mib(3), root),
		path:            reliableDeliveryTestPath(4),
		ackCounts:       map[uint64]int{},
		nextTcpSequence: 101,
	}
	self.windowRoundFixture = newWindowRoundFixture(t, func(settings *SendBufferSettings) {
		settings.ProtocolVersion = 2
		settings.ResendQueueMaxByteCount = kib(64)
	}, func(settings *ReceiveBufferSettings) {
		settings.ReceiveQueueBudget = self.rx
		settings.ReceiveHeadRecoveryBudget = self.recovery
		settings.ReceiveQueueRetainedByteAccounting = true
		settings.ReceiveQueueMinByteCount = 0
		settings.ReceiveQueueMaxByteCount = kib(64)
		settings.ReceiveHoldPolicy = ReceiveHoldCommittedPrefix
		settings.AdvertiseReceiveWindow = false
		settings.PackQueueBudget = nil
		settings.PackQueueRetainedByteAccounting = false
	}, TransportTypeH1)
	t.Cleanup(func() { self.close() })
	warm := self.write(1280)
	self.forward(warm, self.receiverIn)
	self.acknowledge()
	self.sequence = self.receiveSequence()
	if self.ackedCount != 1 || self.deliveredCount != 1 || root.UsedByteCount() != 0 {
		t.Fatal("the warm round was not delivered and released")
	}

	natSettings := DefaultLocalUserNatSettingsWithBufferSize(16)
	natSettings.Log, natSettings.MemoryBudget = NewNoopLogger(), self.natBudget
	natSettings.TcpBufferSettings.WriteTimeout = 0
	captured := make(chan *TcpSequence, 1)
	natSettings.TcpBufferSettings.beforeSequenceRunWithStateForTest = func(sequence *TcpSequence) {
		captured <- sequence
		<-sequence.ctx.Done()
	}
	natSettings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, context.Canceled
		},
	}
	self.nat = NewLocalUserNat(self.ctx, "receive root cut provider", natSettings)
	processed := make(chan struct{}, 32)
	self.nat.afterSendPacketForTest = func() {
		select {
		case processed <- struct{}{}:
		default:
		}
	}
	providerSettings := DefaultRemoteUserNatProviderSettings()
	providerSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
	self.provider = NewRemoteUserNatProvider(self.receiver, self.nat, providerSettings)
	syn := MessagePoolCopy(ipOosTcpPacketSequence(self.path, tcpFlagSyn, 100, nil))
	if !self.nat.SendPacket(SourceId(self.sender.ClientId()), protocol.ProvideMode_Public, syn, 0) {
		MessagePoolReturn(syn)
		t.Fatal("the SYN did not create the provider's TCP queue")
	}
	self.tcp = <-captured
	<-processed
	synctest.Wait()
	(<-self.tcp.sendItems).release()
	if len(self.tcp.sendItems) != 0 || root.UsedByteCount() != self.natBudget.UsedByteCount() {
		t.Fatal("the provider's TCP queue did not start empty")
	}
	return self
}

// One Pack of raw TCP ToProvider packets with these payload sizes.
func (self *receiveRootCutProviderFixture) send(number uint64, payloads ...int) *windowRoundFrame {
	self.t.Helper()
	frames := make([]*protocol.Frame, len(payloads))
	for index, payload := range payloads {
		packet := MessagePoolCopy(ipOosTcpPacketSequence(self.path, tcpFlagAck, self.nextTcpSequence,
			bytes.Repeat([]byte{byte(number)}, payload)))
		self.nextTcpSequence += uint32(payload)
		frame, err := ipPacketToProviderFrame(packet, DefaultProtocolVersion)
		if err != nil || !frame.Raw {
			MessagePoolReturn(packet)
			self.t.Fatal("the fixture did not build a raw TCP frame")
		}
		frames[index] = frame
	}
	if !self.sender.SendMultiWithTimeout(frames, self.receiver.ClientId(), func(err error) {
		if err == nil {
			self.ackedCount++
			self.ackCounts[number]++
		}
	}, time.Second) {
		for _, frame := range frames {
			MessagePoolReturn(frame.MessageBytes)
		}
		self.t.Fatal("the sender refused a Pack inside its window")
	}
	original := self.takePack(number)
	if original.pack.Nack || len(original.pack.Frames) != len(payloads) {
		self.t.Fatal("the sender regrouped the provider packets")
	}
	return original
}

// Forwards acknowledgements. The provider's reverse diagnostics stay in the
// fixture's custody; the source has nothing to say about them here.
func (self *receiveRootCutProviderFixture) feedback() {
	self.t.Helper()
	synctest.Wait()
	for len(self.receiverOut) != 0 {
		wire := self.take(self.receiverOut)
		if wire.ack != nil {
			self.forward(wire, self.senderIn)
			continue
		}
		if wire.pack == nil || len(wire.pack.Frames) != 1 ||
			wire.pack.Frames[0].MessageType != protocol.MessageType_IpIpProviderDiagnostics {
			self.t.Fatal("unexpected reverse provider feedback")
		}
	}
}

// The retained bytes the receiver must pay to decode this wire.
func (self *receiveRootCutProviderFixture) decodeCost(frame *windowRoundFrame) ByteCount {
	self.t.Helper()
	scan, status := scanReceiveMemoryPack(frame.bytes,
		TransferPath{SourceId: self.sender.ClientId(), DestinationId: self.receiver.ClientId()})
	if status != receiveMemoryPackScanReady || scan.retainedByteCount <= 0 {
		self.t.Fatal("the Pack has no payable decode envelope")
	}
	return scan.retainedByteCount
}

// The decode cost plus the downstream owner the head prepays.
func (self *receiveRootCutProviderFixture) fullCost(frame *windowRoundFrame) ByteCount {
	self.t.Helper()
	probe := &receiveItem{transferItem: transferItem{queueByteCount: self.decodeCost(frame)},
		ack: true, frames: frame.pack.Frames}
	if !self.sequence.prepareReceiveDeliveryCredit(probe) || !probe.deliveryPrepared {
		self.t.Fatal("the unowned prepayment probe was refused")
	}
	return probe.QueueByteCount()
}

// Every TCP item the held queue admitted, in order, released, as an upstream
// takes each: a flow that holds an upload takes its next only beside a return
// chunk (natFlowUploads), which the cut root does not have, so each release
// lets the flow's next upload in. It returns once the queue stays empty.
func (self *receiveRootCutProviderFixture) admitted() []uint32 {
	var sequenceNumbers []uint32
	for {
		synctest.Wait()
		if len(self.tcp.sendItems) == 0 {
			return sequenceNumbers
		}
		for len(self.tcp.sendItems) != 0 {
			item := <-self.tcp.sendItems
			if item.memory.budget != self.natBudget {
				self.t.Error("a TCP item reached the queue without its NAT claim")
			}
			sequenceNumbers = append(sequenceNumbers, item.tcp.seq)
			item.release()
		}
	}
}

func (self *receiveRootCutProviderFixture) close() {
	if self.closed {
		return
	}
	self.closed = true
	self.cancel()
	if self.provider != nil {
		self.provider.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if self.nat != nil {
		if err := self.nat.CloseAndWait(ctx); err != nil {
			self.t.Errorf("join the provider NAT: %v", err)
		}
	}
	for _, client := range []*Client{self.sender, self.receiver} {
		if err := client.CloseAndWait(ctx); err != nil {
			self.t.Errorf("join a client: %v", err)
		}
	}
	for _, frame := range self.heldFrames {
		if frame.bytes != nil {
			MessagePoolReturn(frame.bytes)
			frame.bytes = nil
		}
	}
	for _, route := range []Route{self.senderOut, self.senderIn, self.receiverOut, self.receiverIn} {
		for len(route) != 0 {
			MessagePoolReturn(<-route)
		}
	}
	for _, budget := range []*TransferMemoryBudget{self.root, self.rx, self.recovery, self.natBudget} {
		stats := budget.Stats()
		if stats.UsedByteCount != 0 || stats.QuotaByteCount != 0 || stats.ReservedByteCount != stats.ReleasedByteCount {
			self.t.Errorf("the provider fixture kept a claim after join: %+v", stats)
		}
	}
}

// A provider's TCP head is lost behind three 1-byte TCP Packs that the hold
// commits: each is selectively acknowledged, and the promise reserved for the
// missing head has the room of one whole packet. The root is then cut to half
// of what it holds, and the head's retransmission costs more than its promise
// once it prepays its downstream owner. Before the fix the worker refused it on
// every retransmission, the hold could not drain without it, and the root
// stayed full. Its prepayment now fills the root up to its nominal total too:
// the head and the tails reach the NAT's TCP queue in order, every Pack is
// acknowledged once, and nothing is evicted or withdrawn. recovery says the
// head's decode itself exceeds its promise and pays in the recovery sibling.
func testReceiveRootCutProviderTcpHead(t *testing.T, label string, payloads []int, recovery bool) {
	t.Helper()
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutProviderFixture(t)

		head := f.send(1, payloads...)
		var tails []*windowRoundFrame
		for number := uint64(2); number <= 4; number++ {
			tails = append(tails, f.send(number, 1))
		}
		for _, tail := range tails {
			f.forward(tail, f.receiverIn)
		}
		f.feedback()
		committed := 0
		for _, tail := range tails {
			if item := f.sequence.receiveQueue.GetBySequenceNumber(tail.pack.SequenceNumber); item != nil && item.committed {
				committed++
			}
		}
		promise := f.sequence.holdPromise.reservedByteCount
		decode, full := f.decodeCost(head), f.fullCost(head)
		// the head decodes in RX from its promise, or in the recovery sibling
		shortfall := decode <= promise && promise < full
		if recovery {
			shortfall = promise < decode
		}
		if committed != len(tails) || len(f.admitted()) != 0 || !shortfall {
			t.Fatalf("%s premise: %d of %d tails committed, promise %d for a head decoding %d of %d",
				label, committed, len(tails), promise, decode, full)
		}

		// the brake cuts the root to half of what it holds, below the hold
		before := f.receiver.ReceiveStats()
		held := f.root.UsedByteCount()
		f.root.SetTotalByteCount(held / 2)

		// the original head was lost; the sender's timer retransmits it
		f.drop(head)
		retransmissions := 0
		var admitted []uint32
		for retransmissions < 3 && len(admitted) == 0 {
			head = f.naturalRetry(head)
			retransmissions++
			f.forward(head, f.receiverIn)
			f.feedback()
			admitted = append(admitted, f.admitted()...)
		}
		if len(admitted) == 0 || retransmissions != 1 {
			after := f.receiver.ReceiveStats()
			t.Fatalf("%s: the cut root pinned the provider hold behind its head: %d retransmissions, "+
				"%d refused at decode, %d at the worker, held %d, root %d of %d (nominal %d)",
				label, retransmissions,
				after.PackHandoffDecodeOwnerRefusalCount-before.PackHandoffDecodeOwnerRefusalCount,
				after.ReceiveQueueDropCount-before.ReceiveQueueDropCount, f.sequence.receiveQueue.Len(),
				f.root.UsedByteCount(), f.root.TotalByteCount(), mib(4))
		}
		admitted = append(admitted, f.admitted()...)
		f.feedback()
		want := make([]uint32, 0, len(payloads)+len(tails))
		tcpSequence := uint32(101)
		for _, payload := range payloads {
			want = append(want, tcpSequence)
			tcpSequence += uint32(payload)
		}
		for range tails {
			want = append(want, tcpSequence)
			tcpSequence++
		}
		if !slices.Equal(admitted, want) {
			t.Fatalf("%s: the TCP queue admitted %v; want the head then the tails %v", label, admitted, want)
		}
		if f.sequence.receiveQueue.Len() != 0 || f.sequence.nextSequenceNumber != 5 || f.ackedCount != 5 {
			t.Fatalf("%s: the drained hold kept custody: held=%d next=%d acked=%d",
				label, f.sequence.receiveQueue.Len(), f.sequence.nextSequenceNumber, f.ackedCount)
		}
		for number := uint64(1); number <= 4; number++ {
			if f.ackCounts[number] != 1 {
				t.Fatalf("%s: Pack %d was acknowledged %d times", label, number, f.ackCounts[number])
			}
		}
		after := f.receiver.ReceiveStats()
		if after.ReceiveQueueEvictionCount != before.ReceiveQueueEvictionCount ||
			after.ReceiveQueueTentativeEvictionCount != before.ReceiveQueueTentativeEvictionCount ||
			after.ReceiveQueueCommitShortfallCount != before.ReceiveQueueCommitShortfallCount {
			t.Fatalf("%s: the receiver withdrew held data to admit the head", label)
		}
		if f.rx.UsedByteCount() != 0 || f.recovery.UsedByteCount() != 0 || f.root.UsedByteCount() != f.natBudget.UsedByteCount() {
			t.Fatalf("%s: receive custody survived delivery: rx=%d recovery=%d root=%d nat=%d",
				label, f.rx.UsedByteCount(), f.recovery.UsedByteCount(), f.root.UsedByteCount(), f.natBudget.UsedByteCount())
		}
		t.Logf("[receive-root-cut-provider] %s held=%d cut=%d promise=%d decode=%d full=%d retransmissions=%d",
			label, held, held/2, promise, decode, full, retransmissions)
		f.close()
	})
}

// Two 1240-byte packets decode in RX from the promise, and their prepayment moves
// them into the recovery sibling (recoverProviderReceiveDeliveryCredit).
func TestReceiveRootCutAdmitsHeldProviderTcpHeadDecodedInRx(t *testing.T) {
	testReceiveRootCutProviderTcpHead(t, "rx-decode", []int{1240, 1240}, false)
}

// Four 1240-byte packets decode in the recovery sibling past the cut, and their
// prepayment grows there (receiveItem.growReceiveMemory).
func TestReceiveRootCutAdmitsHeldProviderTcpHeadDecodedInRecovery(t *testing.T) {
	testReceiveRootCutProviderTcpHead(t, "recovery-decode", []int{1240, 1240, 1240, 1240}, true)
}

// The head of the cut hold reaches the provider's flow first and its upstream
// does not take it yet, as a stalled upstream's writer holds it. The flow then
// holds an upload, and the cut root leaves no return chunk free, so the first
// tail is refused (errNatUploadReturnChunk) and waits holding none of the NAT
// ledger. Its charge, which it moved out of its receive item's prepaid
// delivery credit, goes back to that credit: the root holds what it held, and
// the tail takes the charge again by the same move once the upstream takes the
// head, needing no new room. Before the fix the tail released its charge to
// the root and then needed new room there, which the root, cut below what the
// hold holds, refused for as long as the cut lasted: no tail reached the flow
// after its head and the hold kept the root full.
func TestReceiveRootCutProviderTcpTailWaitingForAReturnChunkKeepsItsPrepaidCredit(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveRootCutProviderFixture(t)

		head := f.send(1, 200)
		var tails []*windowRoundFrame
		for number := uint64(2); number <= 4; number++ {
			tails = append(tails, f.send(number, 1))
		}
		for _, tail := range tails {
			f.forward(tail, f.receiverIn)
		}
		f.feedback()
		first := f.sequence.receiveQueue.GetBySequenceNumber(tails[0].pack.SequenceNumber)
		if first == nil || !first.committed || !first.deliveryPrepared || first.deliveryPrepaid <= 0 || len(f.admitted()) != 0 {
			t.Fatal("premise: the first tail is not held, committed, with a prepaid delivery credit")
		}
		prepaid := first.deliveryPrepaid

		// the brake cuts the root to half of what it holds, below the hold
		held := f.root.UsedByteCount()
		cut := held / 2
		f.root.SetTotalByteCount(cut)

		// the original head was lost; the sender's timer retransmits it
		f.drop(head)
		head = f.naturalRetry(head)
		f.forward(head, f.receiverIn)
		f.feedback()
		synctest.Wait()
		if len(f.tcp.sendItems) != 1 {
			t.Fatalf("the flow's queue holds %d items after the head's retransmission; want the head alone", len(f.tcp.sendItems))
		}
		headItem := <-f.tcp.sendItems
		if headItem.tcp.seq != 101 {
			headItem.release()
			t.Fatalf("the flow's queue holds TCP sequence %d; want the head, 101", headItem.tcp.seq)
		}
		if first.deliveryPrepaid != prepaid {
			t.Errorf("the first tail waits for a return chunk with %d of its %d prepaid bytes in receive custody: "+
				"it gave %d to the cut root (%d of %d used)",
				first.deliveryPrepaid, prepaid, prepaid-first.deliveryPrepaid, f.root.UsedByteCount(), f.root.TotalByteCount())
		}

		// the upstream takes the head, then each tail as the flow admits it
		headItem.release()
		admitted := f.admitted()
		if want := []uint32{301, 302, 303}; !slices.Equal(admitted, want) {
			t.Fatalf("with the root still cut to %d (%d used), the flow admitted %v after its head; want the tails %v",
				f.root.TotalByteCount(), f.root.UsedByteCount(), admitted, want)
		}
		f.feedback()
		if f.root.TotalByteCount() != cut {
			t.Fatalf("the root's cut changed to %d; want %d throughout", f.root.TotalByteCount(), cut)
		}
		if f.sequence.receiveQueue.Len() != 0 || f.sequence.nextSequenceNumber != 5 || f.ackedCount != 5 {
			t.Fatalf("the drained hold kept custody: held=%d next=%d acked=%d",
				f.sequence.receiveQueue.Len(), f.sequence.nextSequenceNumber, f.ackedCount)
		}
		for number := uint64(1); number <= 4; number++ {
			if f.ackCounts[number] != 1 {
				t.Fatalf("Pack %d was acknowledged %d times", number, f.ackCounts[number])
			}
		}
		if f.rx.UsedByteCount() != 0 || f.recovery.UsedByteCount() != 0 || f.root.UsedByteCount() != f.natBudget.UsedByteCount() {
			t.Fatalf("receive custody survived delivery: rx=%d recovery=%d root=%d nat=%d",
				f.rx.UsedByteCount(), f.recovery.UsedByteCount(), f.root.UsedByteCount(), f.natBudget.UsedByteCount())
		}
		f.close()
	})
}
