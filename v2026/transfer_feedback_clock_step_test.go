// The sender reads its ACK evidence on the clock that stamped it, also after
// the wall clock and the elapsed time of the device have parted.
package connect

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// An ACK arrival and a first write are stamped with the time elapsed since the
// client started, added to the date of that start. A device that sleeps, or
// whose clock is set, moves the date of time.Now away from that clock and never
// back while the client lives. A read that compared the two found every sample
// out of date after a sleep, and every sample in the future after a set back:
// the sender had no round trip, no measured speed and only the cold resend
// timer until the app made a new client.
//
// Each test runs without a step first, so that a wrong fixture shows itself
// there, then after a sleep of an hour, then after a set back of an hour.
var feedbackClockSteps = []time.Duration{0, time.Hour, -time.Hour}

// One real client with one paced H1 sequence, on a clock that has stepped since
// the client started. The send worker stops behind its write of holdNumber, so
// the test owns every later event.
type feedbackClockStepFixture struct {
	client      *Client
	destination Id
	written     chan uint64
	sequence    *SendSequence
}

func newFeedbackClockStepFixture(t *testing.T, step time.Duration, holdNumber uint64) *feedbackClockStepFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	self := &feedbackClockStepFixture{destination: NewId(), written: make(chan uint64, 8)}
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
	settings.SendBufferSettings.WindowSizing = WindowSizingFromDelivery
	settings.SendBufferSettings.ApplicationPacing = true
	settings.SendBufferSettings.ApplyWindowSizing()
	// without a budget the window keeps its constant and reads no evidence
	settings.SendBufferSettings.ResendQueueBudget = NewTransferMemoryBudget(mib(48))
	settings.SendBufferSettings.afterInitialWriteQueuedForTest = func(id sendSequenceId, number uint64) {
		if id.Destination != self.destination {
			return
		}
		self.written <- number
		if number == holdNumber {
			<-ctx.Done()
		}
	}
	self.client = NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	// The host has slept, or its clock was set, by step since this base was
	// read: the wall part of time.Now has moved and its elapsed part has not.
	hostClock := newTestHostClock(t)
	hostClock.sleep(-step)
	self.client.feedbackTimeBase = hostClock.Now()
	route := make(Route, 8)
	t.Cleanup(func() {
		cancel()
		if err := self.client.CloseAndWait(context.Background()); err != nil {
			t.Errorf("client cleanup: %v", err)
		}
		for len(route) > 0 {
			MessagePoolReturn(<-route)
		}
	})
	self.client.ContractManager().AddNoContractPeer(self.destination)
	self.client.RouteManager().UpdateTransport(&h1SendClientTransportForGroupTest{sendClientTransport: NewSendClientTransport(DestinationId(self.destination))}, []Route{route})
	for number := uint64(0); number <= holdNumber; number++ {
		frame := &protocol.Frame{MessageType: protocol.MessageType_TransferExchangeSignals, MessageBytes: MessagePoolGet(1280)}
		clear(frame.MessageBytes)
		if !self.client.SendWithTimeout(frame, self.destination, func(error) {}, time.Second) {
			MessagePoolReturn(frame.MessageBytes)
			t.Fatal("Pack not admitted")
		}
		if got := <-self.written; got != number {
			t.Fatalf("wrote number %d, want %d", got, number)
		}
		self.sequence = self.client.sendBuffer.lookupSendSequence(sendSequenceId{Destination: self.destination}, nil)
		if number < holdNumber {
			self.acknowledge(t, number, time.Now())
		}
	}
	return self
}

// The stamp the receive path gives an ACK that arrives at `at`.
func (self *feedbackClockStepFixture) stamp(at time.Time) time.Time {
	return time.Unix(0, self.client.feedbackArrivalNanos(at))
}

// A cumulative ACK of a peer that reports no wait of its own. The send worker
// does not see it: the test keeps the ACK window.
func (self *feedbackClockStepFixture) acknowledge(t *testing.T, number uint64, at time.Time) *sendItem {
	t.Helper()
	item := self.sequence.resendQueue.GetBySequenceNumber(number)
	if item == nil {
		t.Fatalf("number %d is not retained", number)
	}
	self.sequence.coalesceReceivedAck(newSequenceAckWindow(), receiveAckMessage{messageId: item.messageId, receivedAtNanos: self.stamp(at).UnixNano()})
	return item
}

// Sixteen hundred kilobytes a second on a path of 100 ms, with a receiver that
// waits 8 ms before it answers. The window estimate finds the path and the
// delivery, and the resend timer finds the round trip.
func TestFeedbackClockStepKeepsSendWindowEvidence(t *testing.T) {
	const (
		count = 400
		bytes = ByteCount(1600)
		path  = 100 * time.Millisecond
		wait  = 8 * time.Millisecond
	)
	for _, step := range feedbackClockSteps {
		fixture := newFeedbackClockStepFixture(t, step, 0)
		first := fixture.sequence.resendQueue.GetBySequenceNumber(0)
		credit := &windowReceiverCreditFixture{
			sequence: fixture.sequence, service: fixture.sequence.windowPacer.service,
			ackWindow: newSequenceAckWindow(), compression: 10 * time.Millisecond,
		}
		start := time.Now()
		var items [count]*sendItem
		for i := range items {
			items[i] = credit.write(uint64(i+1), bytes, fixture.stamp(start.Add(time.Duration(i)*time.Millisecond)))
		}
		readAt := start
		for i, item := range items {
			readAt = start.Add(time.Duration(i)*time.Millisecond + path + wait)
			credit.sequence.coalesceReceivedAck(credit.ackWindow, credit.ack(item, fixture.stamp(readAt), wait))
		}
		estimate := fixture.sequence.sendWindowPacingEstimate(readAt)
		if estimate.RoundTrip != path {
			t.Errorf("step %s: round trip %s, want %s (%s)", step, estimate.RoundTrip, path, estimate.Reason)
		}
		if rate := estimate.AggregateDeliveryByteRate; rate < 800000 || 3200000 < rate {
			t.Errorf("step %s: delivery %d B/s, want about 1600000", step, rate)
		}
		// twice the raw round trip, with the receiver's wait in it
		if interval := fixture.sequence.sharedRawRecoveryInterval(first, readAt); interval != 2*(path+wait) {
			t.Errorf("step %s: shared recovery interval %s, want %s", step, interval, 2*(path+wait))
		}
		// only the real Pack belongs to the client's cleanup
		for _, item := range items {
			fixture.sequence.resendQueue.RemoveByMessageId(item.messageId)
		}
	}
}

// A sample serves the resend timer until it is RttWindowTimeout old, no shorter
// after a sleep and no longer after a set back.
func TestFeedbackClockStepKeepsRoundTripLifetime(t *testing.T) {
	for _, step := range feedbackClockSteps {
		fixture := newFeedbackClockStepFixture(t, step, 0)
		settings := fixture.sequence.sendBufferSettings
		window := fixture.sequence.rttWindow
		at := time.Now()
		window.observeReceiverRoundTrip(20*time.Millisecond, 0, 0, fixture.stamp(at))
		if got := window.ScaledRtt(); got != settings.RttMinResendInterval {
			t.Errorf("step %s: resend timer %s behind a 20 ms round trip, want %s", step, got, settings.RttMinResendInterval)
		}
		if estimate := window.estimate(at.Add(settings.RttWindowTimeout - time.Second)); estimate.Min != 20*time.Millisecond {
			t.Errorf("step %s: sample gone a second before its time: %+v", step, estimate)
		}
		if estimate := window.estimate(at.Add(settings.RttWindowTimeout + time.Second)); estimate.Sampled() {
			t.Errorf("step %s: sample still used a second after its time: %+v", step, estimate)
		}
	}
}

// The first write after a drained flight measures the round trip. The pacer
// dates the write itself and the receive path dates its ACK.
func TestFeedbackClockStepTimesPacedWriteAgainstItsAck(t *testing.T) {
	const roundTrip = 20 * time.Millisecond
	for _, step := range feedbackClockSteps {
		fixture := newFeedbackClockStepFixture(t, step, 1)
		service := fixture.sequence.windowPacer.service
		item := fixture.sequence.resendQueue.GetBySequenceNumber(1)
		service.stateLock.Lock()
		probe := service.roundTripProbe
		service.stateLock.Unlock()
		if item == nil || probe.messageId != item.messageId || !probe.written {
			t.Fatalf("step %s: the write after the drain measures no round trip", step)
		}
		at := time.Now().Add(roundTrip)
		fixture.acknowledge(t, 1, at)
		// from the pacer's release of the write to the ACK, with the time this
		// test took in between
		if got := service.roundTripEvidence(fixture.stamp(at)).latest; got < roundTrip || time.Minute < got {
			t.Errorf("step %s: round trip %s, want %s and a little more", step, got, roundTrip)
		}
	}
}

// Delivery counts toward a raised peer window from the ACK that raised it, and
// the delivered bytes of a horizon are those of that horizon.
func TestFeedbackClockStepDatesPeerWindowAndDelivery(t *testing.T) {
	for _, step := range feedbackClockSteps {
		fixture := newFeedbackClockStepFixture(t, step, 0)
		sequence := fixture.sequence
		// the two parts of one time.Now may lie some microseconds apart, so an
		// exact bound would also fail without a step
		const tolerance = time.Second
		before := fixture.stamp(time.Now().Add(-tolerance)).UnixNano()
		sequence.observeReceiveWindowAdvertisement(receiveAckMessage{receiveWindowSet: true, receiveWindowByteCount: 1 << 20})
		after := fixture.stamp(time.Now().Add(tolerance)).UnixNano()
		if got := sequence.receiveWindowSetAtNanos.Load(); got < before || after < got {
			t.Errorf("step %s: the peer window is dated %s from the ACK clock", step, time.Duration(got-before)-tolerance)
		}
		at := time.Now()
		sequence.observeDeliveredBytes(1000, fixture.stamp(at.Add(-3*time.Second)))
		sequence.observeDeliveredBytes(200, fixture.stamp(at.Add(-2*time.Second)))
		sequence.observeDeliveredBytes(30, fixture.stamp(at))
		if got := sequence.deliveredBytesOver(time.Second, at); got != 30 {
			t.Errorf("step %s: %d bytes delivered in the last second, want 30", step, got)
		}
	}
}
