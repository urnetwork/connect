// A signed provider batch may split into ordered handshake and pure feedback
// wire originals. Each original retains its own delivery and receipt bounds.
package connect

import (
	"bytes"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A one-member public batch takes the existing single-packet provider path.
func TestProviderAgedSynAckSingleMemberBatchUsesPacketAdmission(t *testing.T) {
	observeProviderControlBehindGap(t, providerControlBatchSingletonFull, 2*time.Second+time.Millisecond)
}

// Both members of this logical return fit the real established H1 envelope.
func TestProviderAgedSynAckLogicalBatchDoesNotWaitForImmediateReceipt(t *testing.T) {
	observeProviderControlBehindGap(t, providerControlBatchPairFull, 2*time.Second+time.Millisecond)
}

// The ordered first wire original can progress at the limit. The remaining
// pure feedback original still needs its own actual receipt slot.
func TestProviderAgedSynAckLogicalBatchRetainsPureAckSuffixLimit(t *testing.T) {
	observeProviderControlBehindGap(t, providerControlBatchSuffixFull, 2*time.Second+time.Millisecond)
}

// Withholds the suffix wire until the signed predecessor repairs. The producer
// is allowed to serialize immediate feedback only after a real slot recycles.
func exerciseProviderAgedSynAckBatch(t *testing.T, shape providerControlGapShape, f *windowRoundFixture,
	provider *RemoteUserNatProvider, receiver *ReceiveSequence, controlPath *IpPath, synAckPacket, ackPacket []byte,
	controlVisits *atomic.Int32, repair *windowRoundFrame, receipts []*windowRoundFrame,
) {
	t.Helper()
	started := time.Now()
	sequence := f.sequence()
	limit := sequence.immediateSendLimit
	chunks := sequence.chunkSettings()
	if !chunks.knownH1Enabled(sequence.transferFlightPolicy()) || chunks.H1KnownMaxFrames != 8 ||
		sequence.immediateSendCount != limit || sequence.immediateGapYoung(started) {
		t.Fatal("batch did not start at the signed H1 chunk and aged-capacity boundary")
	}
	firstCount := 1
	total := 1
	switch shape {
	case providerControlBatchPairFull:
		firstCount, total = 2, 2
	case providerControlBatchSuffixFull:
		firstCount, total = chunks.H1KnownMaxFrames, chunks.H1KnownMaxFrames+1
	}
	packets := make([][]byte, total)
	packets[0] = synAckPacket
	for i := 1; i < len(packets); i++ {
		packets[i] = ackPacket
	}
	provider.ReceiveBatch(SourceId(f.receiver.ClientId()), protocol.ProvideMode_Network, controlPath, packets)
	synctest.Wait()
	queued := func() int {
		sequence.protocolAdmission.mutex.Lock()
		defer sequence.protocolAdmission.mutex.Unlock()
		return sequence.protocolAdmission.count
	}
	waited := len(f.senderOut) == 0
	released := 0
	if waited {
		if queued() != 1 || sequence.immediateSendCount != limit ||
			sequence.resendCapacityUnavailable.Load() || sequence.fifoRepair.admission.set {
			t.Fatal("a different admission boundary prevented the first original")
		}
		f.forward(receipts[0], f.senderIn)
		released++
	}
	first := synAckProviderApplicationWire(t, f, packets[:firstCount]...)
	base := repair.pack.SequenceNumber
	if first.pack.Head || first.pack.DeliverImmediately ||
		first.pack.SequenceNumber != base+2+uint64(limit) || !bytes.Equal(first.pack.SequenceId, repair.pack.SequenceId) ||
		controlVisits.Load() != 0 || receiver.nextSequenceNumber != base {
		t.Fatal("the physical handshake original lost its signed ordered prefix")
	}

	var suffix *windowRoundFrame
	if firstCount < total {
		if released == 0 {
			if len(f.senderOut) != 0 || queued() != 1 || sequence.immediateSendCount != limit {
				t.Fatal("PURE_ACK_SUFFIX_CROSSED_FULL_CUSTODY: the pure feedback suffix consumed no actual receipt")
			}
			f.forward(receipts[0], f.senderIn)
			released++
		}
		suffix = synAckProviderApplicationWire(t, f, packets[firstCount:]...)
		if suffix.pack.Head || !suffix.pack.DeliverImmediately || suffix.pack.SequenceNumber != first.pack.SequenceNumber+1 ||
			!bytes.Equal(suffix.pack.SequenceId, first.pack.SequenceId) || sequence.immediateSendCount != limit {
			t.Fatal("the physical feedback suffix did not retain one independently bounded immediate receipt")
		}
	}
	wantHeld := limit - released
	if suffix != nil {
		wantHeld++
	}
	if queued() != 0 || len(f.senderOut) != 0 || sequence.immediateSendCount != wantHeld ||
		receiver.nextSequenceNumber != base || !time.Now().Equal(started) {
		t.Fatal("batch handoff did not preserve bounded packet ownership at one instant")
	}
	f.forward(first, f.receiverIn)
	if controlVisits.Load() != 0 || receiver.nextSequenceNumber != base {
		t.Fatal("logical handshake delivered before its real predecessor")
	}
	f.forward(repair, f.receiverIn)
	if controlVisits.Load() != int32(firstCount) || receiver.nextSequenceNumber != first.pack.SequenceNumber+1 {
		t.Fatal("ordinary prefix repair did not deliver exactly the physical handshake original")
	}
	if suffix != nil {
		f.forward(suffix, f.receiverIn)
		if receiver.nextSequenceNumber != suffix.pack.SequenceNumber+1 {
			t.Fatal("the provider's separate feedback original lost its ordinal")
		}
	}
	for _, receipt := range receipts[released:] {
		f.forward(receipt, f.senderIn)
	}
	f.acknowledge()
	if controlVisits.Load() != int32(total) || sequence.immediateSendCount != 0 ||
		len(sequence.sendItems) != 0 || f.receiver.Ctx().Err() != nil || !time.Now().Equal(started) {
		t.Fatal("the signed batch did not deliver exactly once and retire every original")
	}
	t.Logf("aged_batch members=%d first_frames=%d first_waited=%t first_ordered=true suffix_immediate=%t receipts_released=%d limit=%d before_repair=0 after_repair=%d delivered=%d outstanding=0",
		total, firstCount, waited, suffix != nil, released, limit, firstCount, total)
	if waited {
		t.Error("AGED_PROVIDER_LOGICAL_SYNACK_WAITED_FOR_UNRELATED_IMMEDIATE_RECEIPT")
	}
}
