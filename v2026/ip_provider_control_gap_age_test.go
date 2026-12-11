// A provider return stream wedged behind a missing DATA Pack must not keep
// completing new handshakes across that gap once it is older than two seconds,
// while its pure ACKs keep crossing any gap and the gap is still repaired by
// the sender's own resend. Real provider, real signed Clients, controlled wire.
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

// Which return controls the provider offers behind the gap.
type providerControlGapShape int

const (
	// a new flow's SYN-ACK
	providerControlSynAck providerControlGapShape = iota
	// a new flow's SYN-ACK and its pure ACK in one provider batch
	providerControlSynAckBatch
	// a pure ACK on the stalled flow, as when the client uploads
	providerControlPureAck
	providerControlFullImmediate
	providerControlOneImmediateFree
	providerControlFullImmediateCrossing
	providerControlBatchSingletonFull
	providerControlBatchPairFull
	providerControlBatchSuffixFull
)

// What the client observed for the control original sent behind the gap.
type providerControlGapObservation struct {
	wireImmediate bool
	// control packets the client application saw while the gap was open
	beforeRepair int32
	// and after the sender's resend of the missing DATA filled the gap
	afterRepair int32
	want        int32
	// how long the gap was open when the resend filled it
	repairedAfter time.Duration
	gapTimeout    time.Duration
}

// Runs the wedged-return shape through the public provider return API: one
// DATA Pack is lost on every write, a later DATA Pack waits behind it at the
// client, the gap ages by gapAge, and the provider offers return controls.
// The gap is then filled by the newest recovery copy the sender itself wrote.
// The fake clock only moves inside time.Sleep.
func observeProviderControlBehindGap(t *testing.T, shape providerControlGapShape, gapAge time.Duration) providerControlGapObservation {
	t.Helper()
	var observation providerControlGapObservation
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		root := NewTransferMemoryBudget(kib(512))
		tx := NewTransferMemoryBudgetWithParent(kib(128), root)
		rx := NewTransferMemoryBudgetWithParent(kib(128), root)
		head := NewTransferMemoryBudgetWithParent(kib(128), root)
		pack := NewTransferMemoryBudgetWithParent(kib(128), root)
		t.Cleanup(func() {
			for _, budget := range []*TransferMemoryBudget{tx, rx, head, pack, root} {
				assertRetainedBudgetBalance(t, budget)
			}
		})
		fixture, _, _, _ := newConsumerPaidPackByteFixture(t,
			consumerPaidPackByteLayout{label: "provider-control-gap-age", byteLimit: kib(128), leafBytes: kib(128), rootBytes: kib(512), countLimit: 32},
			rx, head, pack, nil, func(receiver bool, settings *ClientSettings) {
				if !receiver {
					settings.SendBufferSettings.SequenceBufferSize = 32
					settings.SendBufferSettings.ResendQueueBudget = tx
					settings.SendBufferSettings.ResendQueueRetainedByteAccounting = true
					settings.SendBufferSettings.ResendQueueMinByteCount = 0
				}
			})
		observation.gapTimeout = fixture.receiver.settings.ReceiveBufferSettings.GapTimeout
		nat := NewLocalUserNatWithDefaults(fixture.ctx, "control-gap-age-test")
		settings := DefaultRemoteUserNatProviderSettings()
		settings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
		settings.ProtocolVersion = 2
		provider := NewRemoteUserNatProvider(fixture.sender, nat, settings)
		if provider == nil || nat == nil {
			t.Fatal("actual provider construction refused")
		}
		t.Cleanup(func() {
			provider.Close()
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := nat.CloseAndWait(closeCtx); err != nil {
				t.Error(err)
			}
		})
		path := reliableDeliveryTestPath(4)
		controlPath := *path
		controlPath.SourcePort++ // a new TCP flow on the same exit
		warmPacket := ipOosTcpPacketSequence(path, tcpFlagAck, 1000, []byte("warm"))
		missingPacket := ipOosTcpPacketSequence(path, tcpFlagAck, 1004, bytes.Repeat([]byte{0x58}, 1240))
		laterPacket := ipOosTcpPacketSequence(path, tcpFlagAck, 2244, bytes.Repeat([]byte{0x59}, 1240))
		synAckPacket := ipOosTcpPacketSequence(&controlPath, tcpFlagSyn|tcpFlagAck, 7000, nil)
		ackPacket := ipOosTcpPacketSequence(&controlPath, tcpFlagAck, 7001, nil)
		uploadAckPacket := ipOosTcpPacketSequence(path, tcpFlagAck, 3484, nil)
		var controlVisits atomic.Int32
		fixture.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
			for _, frame := range frames {
				actual, err := ipPacketFromProviderBytes(frame)
				if err == nil && (bytes.Equal(actual, synAckPacket) || bytes.Equal(actual, ackPacket) ||
					bytes.Equal(actual, uploadAckPacket)) {
					controlVisits.Add(1)
				}
			}
		})
		offer := func(packetPath *IpPath, packet []byte) *windowRoundFrame {
			provider.Receive(SourceId(fixture.receiver.ClientId()), protocol.ProvideMode_Network, packetPath, packet)
			return synAckProviderApplicationWire(t, fixture, packet)
		}

		warm := offer(path, warmPacket)
		fixture.forward(warm, fixture.receiverIn)
		fixture.acknowledge()
		missing := offer(path, missingPacket)
		later := offer(path, laterPacket)
		fixture.forward(later, fixture.receiverIn)
		fixture.acknowledge()
		receiver := fixture.receiveSequence()
		base := missing.pack.SequenceNumber
		if later.pack.SequenceNumber != base+1 || receiver.nextSequenceNumber != base || receiver.receiveQueue.Len() != 1 {
			t.Fatal("later DATA is not waiting at the client behind the missing DATA")
		}

		// The wedge: every write of the missing DATA is lost while the gap
		// ages, except that the newest recovery copy is kept so the sender's
		// own resend repairs the gap at the end. Contract control traffic and
		// any recovery of the control original still reach the client.
		var resend *windowRoundFrame
		var control *windowRoundFrame
		drain := func() {
			for len(fixture.senderOut) != 0 {
				retry := fixture.take(fixture.senderOut)
				if retry.pack != nil && (len(retry.pack.Frames) == 0 ||
					control != nil && bytes.Equal(retry.pack.MessageId, control.pack.MessageId)) {
					fixture.forward(retry, fixture.receiverIn)
					continue
				}
				if retry.pack == nil || retry.pack.SequenceNumber != base ||
					!bytes.Equal(retry.pack.SequenceId, missing.pack.SequenceId) ||
					!bytes.Equal(retry.pack.MessageId, missing.pack.MessageId) {
					t.Fatal("the aged gap produced provider traffic other than recovery of the missing DATA")
				}
				if resend != nil {
					fixture.drop(resend)
				}
				resend = retry
			}
			fixture.acknowledge()
		}
		started := time.Now()
		time.Sleep(gapAge)
		synctest.Wait()
		drain()
		if time.Since(started) != gapAge || receiver.nextSequenceNumber != base {
			t.Fatal("the gap did not stay open for exactly the requested age")
		}
		if shape >= providerControlFullImmediate {
			repair := missing
			if resend != nil {
				repair = resend
				fixture.drop(missing)
			}
			exerciseProviderAgedSynAckCustody(t, shape, fixture, provider, receiver, &controlPath,
				synAckPacket, ackPacket, &controlVisits, repair, base)
			return
		}
		fixture.drop(missing)

		switch shape {
		case providerControlSynAck:
			control = offer(&controlPath, synAckPacket)
			observation.want = 1
		case providerControlSynAckBatch:
			provider.ReceiveBatch(SourceId(fixture.receiver.ClientId()), protocol.ProvideMode_Network, &controlPath, [][]byte{synAckPacket, ackPacket})
			control = synAckProviderApplicationWire(t, fixture, synAckPacket, ackPacket)
			observation.want = 2
		case providerControlPureAck:
			control = offer(path, uploadAckPacket)
			observation.want = 1
		}
		if control.pack.SequenceNumber != base+2 || control.pack.Head || control.pack.Nack ||
			!bytes.Equal(control.pack.SequenceId, missing.pack.SequenceId) {
			t.Fatal("the control did not follow the waiting DATA in the same return generation")
		}
		observation.wireImmediate = control.pack.DeliverImmediately
		fixture.forward(control, fixture.receiverIn)
		fixture.acknowledge()
		observation.beforeRepair = controlVisits.Load()

		// The sender recovers the missing DATA within its longest resend
		// interval. Its newest recovery copy arrives and everything drains
		// in order.
		time.Sleep(fixture.sender.settings.SendBufferSettings.MaxResendInterval)
		synctest.Wait()
		drain()
		if resend == nil {
			t.Fatal("the sender wrote no recovery copy of the missing DATA within its longest resend interval")
		}
		if receiver.nextSequenceNumber != base {
			t.Fatal("the gap closed before the sender's resend arrived")
		}
		fixture.forward(resend, fixture.receiverIn)
		fixture.acknowledge()
		observation.afterRepair = controlVisits.Load()
		observation.repairedAfter = time.Since(started)
		if receiver.nextSequenceNumber != base+3 {
			t.Fatalf("the resend did not repair the return stream through the control original: floor=%d want=%d",
				receiver.nextSequenceNumber, base+3)
		}
		sequence := fixture.sequence()
		if len(sequence.sendItems) != 0 || sequence.immediateSendCount != 0 || fixture.receiver.Ctx().Err() != nil {
			t.Fatal("the repaired return stream left a provider original, an immediate count or a closed receiver")
		}
		t.Logf("PROVIDER_CONTROL_GAP shape=%d gap_age=%s wire_immediate=%t before_repair=%d after_repair=%d repaired_after=%s",
			shape, gapAge, observation.wireImmediate, observation.beforeRepair, observation.afterRepair, observation.repairedAfter)
	})
	return observation
}

// Root cause: a provider whose return stream is wedged behind a gap older
// than two seconds still sent a new flow's SYN-ACK for immediate delivery, so
// the client completed a handshake through a stuck exit while that flow's
// data would wait behind the gap until GapTimeout.
func TestProviderSynAckBehindGapOlderThanTwoSecondsWaitsForRepair(t *testing.T) {
	observation := observeProviderControlBehindGap(t, providerControlSynAck, 2*time.Second+time.Millisecond)
	if observation.wireImmediate || observation.beforeRepair != 0 {
		t.Errorf("SYNACK_AHEAD_OF_AGED_GAP: a provider wedged behind a 2.001s gap still delivered its SYN-ACK ahead of the gap: wire_immediate=%t delivered_before_repair=%d",
			observation.wireImmediate, observation.beforeRepair)
	}
	if observation.afterRepair != observation.want {
		t.Errorf("the SYN-ACK was not delivered in order once the gap repaired: delivered=%d want=%d",
			observation.afterRepair, observation.want)
	}
}

// Root cause, batch form: a pure ACK sharing the SYN-ACK's original waits
// with it, so the handshake still cannot complete across the old gap.
func TestProviderSynAckAndAckBatchBehindGapOlderThanTwoSecondsWaitsForRepair(t *testing.T) {
	observation := observeProviderControlBehindGap(t, providerControlSynAckBatch, 2*time.Second+time.Millisecond)
	if observation.wireImmediate || observation.beforeRepair != 0 {
		t.Errorf("ACK_AHEAD_OF_AGED_GAP: a provider wedged behind a 2.001s gap still delivered a SYN-ACK and pure ACK ahead of the gap: wire_immediate=%t delivered_before_repair=%d",
			observation.wireImmediate, observation.beforeRepair)
	}
	if observation.afterRepair != observation.want {
		t.Errorf("the controls were not delivered in order once the gap repaired: delivered=%d want=%d",
			observation.afterRepair, observation.want)
	}
}

// A pure ACK behind a gap older than two seconds still crosses it at once:
// it carries the window and acknowledgement another flow needs while the gap
// is repaired. The sender's own resend then fills the gap, long before the
// receiver's GapTimeout would end the stream.
func TestProviderPureAckBehindGapOlderThanTwoSecondsCrossesItAndGapRepairs(t *testing.T) {
	observation := observeProviderControlBehindGap(t, providerControlPureAck, 2*time.Second+time.Millisecond)
	if !observation.wireImmediate || observation.beforeRepair != observation.want {
		t.Errorf("PURE_ACK_HELD_BEHIND_AGED_GAP: a pure ACK behind a 2.001s gap waited for the repair: wire_immediate=%t delivered_before_repair=%d want=%d",
			observation.wireImmediate, observation.beforeRepair, observation.want)
	}
	if observation.afterRepair != observation.want || observation.gapTimeout <= 0 ||
		observation.gapTimeout/4 < observation.repairedAfter {
		t.Errorf("the sender's resend did not repair the gap well before GapTimeout: delivered=%d repaired_after=%s gap_timeout=%s",
			observation.afterRepair, observation.repairedAfter, observation.gapTimeout)
	}
}

// Guard: a gap at most two seconds old keeps ba795437's immediate SYN-ACK.
// Two seconds exactly is still young.
func TestGuardProviderSynAckBehindTwoSecondGapStaysImmediate(t *testing.T) {
	for _, shape := range []providerControlGapShape{providerControlSynAck, providerControlSynAckBatch} {
		observation := observeProviderControlBehindGap(t, shape, 2*time.Second)
		if !observation.wireImmediate || observation.beforeRepair != observation.want || observation.afterRepair != observation.want {
			t.Errorf("guard: a 2s gap lost immediate delivery: shape=%d wire_immediate=%t delivered_before_repair=%d after_repair=%d want=%d",
				shape, observation.wireImmediate, observation.beforeRepair, observation.afterRepair, observation.want)
		}
	}
}

// An already ordered provider handshake must not spend a receipt belonging to
// another flow. The peer still cannot deliver it until the signed gap repairs.
func TestProviderAgedSynAckDoesNotWaitForUnrelatedImmediateReceipt(t *testing.T) {
	observeProviderControlBehindGap(t, providerControlFullImmediate, 2*time.Second+time.Millisecond)
}

// One available immediate slot provides the same ordered wire item under nearly
// identical pressure without debiting that slot.
func TestProviderAgedSynAckWithOneImmediateSlotFree(t *testing.T) {
	observeProviderControlBehindGap(t, providerControlOneImmediateFree, 2*time.Second+time.Millisecond)
}

// Exactly at the age bound immediate delivery is still due. One nanosecond
// later the same already queued handshake is eligible for ordered serialization.
func TestProviderQueuedSynAckRechecksAgedGapAtFullImmediateCustody(t *testing.T) {
	observeProviderControlBehindGap(t, providerControlFullImmediateCrossing, 2*time.Second)
}

// Retains real terminal receipts on the reliable signed return lane. A refused
// target is rescued by releasing exactly one of them at the same virtual instant,
// so the failure also proves its serialized policy, repair and final accounting.
func exerciseProviderAgedSynAckCustody(t *testing.T, shape providerControlGapShape,
	f *windowRoundFixture, provider *RemoteUserNatProvider, receiver *ReceiveSequence, controlPath *IpPath,
	synAckPacket, ackPacket []byte, controlVisits *atomic.Int32, repair *windowRoundFrame, base uint64,
) {
	t.Helper()
	started := time.Now()
	sequence := f.sequence()
	limit := sequence.immediateSendLimit
	if limit != 32 || sequence.logicalLane != 0 || sequence.sendContract == nil ||
		receiver.receiveContract == nil || sequence.sendContract.contractId != receiver.receiveContract.contractId ||
		sequence.immediateSendCount != 0 || receiver.nextSequenceNumber != base ||
		sequence.immediateGapYoung(started) != (shape == providerControlFullImmediateCrossing) {
		t.Fatal("signed lane, gap age or initial custody did not match the fixture")
	}

	occupied := limit
	if shape == providerControlOneImmediateFree {
		occupied--
	}
	feedbackPath := *controlPath
	feedbackPath.SourcePort++
	var receipts []*windowRoundFrame
	for i := range occupied {
		packet := ipOosTcpPacketSequence(&feedbackPath, tcpFlagAck, uint32(9000+i), nil)
		provider.Receive(SourceId(f.receiver.ClientId()), protocol.ProvideMode_Network, &feedbackPath, packet)
		original := synAckProviderApplicationWire(t, f, packet)
		if original.pack.SequenceNumber != base+2+uint64(i) ||
			!bytes.Equal(original.pack.SequenceId, repair.pack.SequenceId) {
			t.Fatal("feedback did not use the existing signed return generation")
		}
		f.forward(original, f.receiverIn)
		receipts = append(receipts, takePureAckCustodyReceipts(t, f, original)...)
		if receiver.nextSequenceNumber != base || sequence.immediateSendCount != i+1 ||
			f.deliveredCount != i+2 || len(f.senderOut) != 0 {
			t.Fatalf("peer feedback custody differed at %d: floor=%d held=%d delivered=%d queued=%d",
				i, receiver.nextSequenceNumber, sequence.immediateSendCount, f.deliveredCount, len(f.senderOut))
		}
	}
	if !time.Now().Equal(started) || controlVisits.Load() != 0 {
		t.Fatal("filling the custody limit moved the clock or delivered the handshake")
	}

	if shape >= providerControlBatchSingletonFull {
		exerciseProviderAgedSynAckBatch(t, shape, f, provider, receiver, controlPath,
			synAckPacket, ackPacket, controlVisits, repair, receipts)
		return
	}

	provider.Receive(SourceId(f.receiver.ClientId()), protocol.ProvideMode_Network, controlPath, synAckPacket)
	synctest.Wait()
	queued := func() int {
		sequence.protocolAdmission.mutex.Lock()
		defer sequence.protocolAdmission.mutex.Unlock()
		return sequence.protocolAdmission.count
	}
	if shape == providerControlFullImmediateCrossing {
		if len(f.senderOut) != 0 || queued() != 1 || !time.Now().Equal(started) {
			t.Fatal("exactly at the cutoff the immediate handshake did not wait behind its occupied capacity")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
	}
	now := time.Now()
	if receiver.nextSequenceNumber != base ||
		sequence.immediateSendCount != occupied || controlVisits.Load() != 0 {
		t.Fatal("aged gap, occupied receipts or withheld handshake changed before the decision")
	}
	waited := len(f.senderOut) == 0
	released := 0
	if waited {
		if queued() != 1 || occupied != limit || sequence.resendCapacityUnavailable.Load() ||
			sequence.fifoRepair.admission.set {
			t.Fatalf("additional admission boundary at the stall: queued=%d custody=%d resend_unavailable=%t repair_gate=%t",
				queued(), occupied, sequence.resendCapacityUnavailable.Load(), sequence.fifoRepair.admission.set)
		}
		f.forward(receipts[0], f.senderIn)
		released = 1
	}
	target := synAckProviderApplicationWire(t, f, synAckPacket)
	if target.pack.Head || target.pack.DeliverImmediately || target.pack.SequenceNumber != base+2+uint64(occupied) ||
		!bytes.Equal(target.pack.SequenceId, repair.pack.SequenceId) ||
		sequence.immediateSendCount != occupied-released || queued() != 0 || !time.Now().Equal(now) {
		t.Fatal("the aged handshake changed signed generation, order, immediate count, time or protocol custody")
	}
	f.forward(target, f.receiverIn)
	if receiver.nextSequenceNumber != base || controlVisits.Load() != 0 {
		t.Fatal("the peer delivered the handshake before receiving the missing predecessor")
	}
	f.forward(repair, f.receiverIn)
	if controlVisits.Load() != 1 || receiver.nextSequenceNumber != target.pack.SequenceNumber+1 ||
		sequence.immediateSendCount != occupied-released || !time.Now().Equal(now) {
		t.Fatalf("real prefix repair did not deliver the handshake exactly once: visits=%d floor=%d held=%d",
			controlVisits.Load(), receiver.nextSequenceNumber, sequence.immediateSendCount)
	}
	for _, receipt := range receipts[released:] {
		f.forward(receipt, f.senderIn)
	}
	f.acknowledge()
	if sequence.immediateSendCount != 0 || len(sequence.sendItems) != 0 ||
		controlVisits.Load() != 1 || f.receiver.Ctx().Err() != nil || !time.Now().Equal(now) {
		t.Fatal("reliable completion left retained custody, repeated delivery or closed a live receiver")
	}
	t.Logf("aged_synack shape=%d limit=%d occupied=%d receipt_released=%d ordered=true before_repair=0 after_repair=1 outstanding=0 decision_elapsed=%s",
		shape, limit, occupied, released, time.Since(started))
	if waited {
		t.Error("AGED_PROVIDER_SYNACK_WAITED_FOR_UNRELATED_IMMEDIATE_RECEIPT")
	}
}
