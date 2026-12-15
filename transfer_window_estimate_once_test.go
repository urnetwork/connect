// A window estimate reads the receiver timing ring once, and the ring scans
// walk their samples without a division per sample.
package connect

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// Receiver-timed flights and a memory budget take the estimate through every
// term: the delivered-bytes cadence, the service horizon, the delivery rate
// and retention. Shared adds the H1 pacing service the proxies' lanes use.
func newWindowEstimateOnceFixture(t *testing.T, shared bool, sequenceId Id) (*SendSequence, time.Time) {
	t.Helper()
	sequence := newEstimatorFixture(t, func(settings *SendBufferSettings) {
		settings.DeliverySizedWindowScale = 2
		settings.ResendQueueMinByteCount = 16 * 1024
		settings.ResendQueueMaxByteCount = 128 * 1024
		settings.ResendQueueBudget = NewTransferMemoryBudget(16 * 1024 * 1024)
		settings.TargetGoodputByteRate = 64 * 1024 * 1024
	})
	sequence.sequenceId = sequenceId
	if shared {
		sequence.contractMultiRouteWriter = &windowPacingPolicyWriter{policy: transferFlightPolicySnapshot{h1Only: true}}
		sequence.windowPacer.service = newWindowPacingService(sequence.sendBufferSettings)
	}
	t.Cleanup(func() { sequence.resendQueue.Clear() })
	at := time.Unix(1700000000, 0)
	sequence.observeReceiveWindowAdvertisement(receiveAckMessage{
		receiveWindowSet: true, receiveWindowByteCount: 8 * 1024 * 1024,
		ackCompressTimeoutSet: true, ackCompressTimeoutMicros: 10000,
	})
	sequence.receiveWindowSetAtNanos.Store(at.UnixNano())
	return sequence, at
}

// One acknowledged flight with paired receiver timing, published to the
// sequence and, when present, its shared service, as the ACK worker does.
// The next flight starts when this one is acknowledged.
func windowEstimateOnceFlight(sequence *SendSequence, messageId Id, sentAt time.Time, bytes ByteCount, roundTrip, receiverDelay time.Duration) time.Time {
	at := sentAt.Add(roundTrip)
	if service := sequence.windowPacer.service; service != nil {
		number := uint64(sentAt.UnixNano())
		service.sent += bytes
		service.beginWrite(sequence.sequenceId, messageId, number, sentAt, false)
		service.finishWrite(sequence.sequenceId, messageId, true)
		service.acknowledgeWrite(sequence.sequenceId, messageId, number, false, 0, at)
		service.observe(bytes, at)
		service.observeReceiverRoundTrip(0, roundTrip, roundTrip-receiverDelay, 10*time.Millisecond, at)
		sequence.rttWindow.observeReceiverRoundTrip(roundTrip, receiverDelay, 10000, at)
		sequence.observeAckedBytesWithServiceCredit(bytes, 0, windowServiceAckCredit{}, at)
		return at
	}
	sequence.rttWindow.observeReceiverRoundTrip(roundTrip, receiverDelay, 10000, at)
	sequence.observeDeliveredBytes(bytes, at)
	return at
}

// Every term of one estimate shares one read of the receiver timing ring.
// Before, the cadence was read for the service horizon and again for the
// delivery span, and a standalone lane read it twice more for its horizon.
func TestWindowEstimateReadsReceiverTimingOnce(t *testing.T) {
	for _, shared := range []bool{false, true} {
		sequence, at := newWindowEstimateOnceFixture(t, shared, NewId())
		for range 64 {
			at = windowEstimateOnceFlight(sequence, NewId(), at, 32*1024, 30*time.Millisecond, 5*time.Millisecond)
		}
		reads := 0
		sequence.beforeReceiverWindowTimingForTest = func() { reads += 1 }
		estimate := sequence.sendWindowEstimate(at)
		sequence.beforeReceiverWindowTimingForTest = nil
		if !estimate.Sized {
			t.Fatalf("shared=%t: the fixture did not reach a sized estimate: %+v", shared, estimate)
		}
		if reads != 1 {
			t.Errorf("shared=%t: one window estimate read the receiver timing ring %d times, want 1", shared, reads)
		}
	}
}

// The scan the RTT window used before, kept as the reference: one modulo per
// sample from the tail.
func moduloRttWindowReceiverEstimate(window *RttWindow, at time.Time) (time.Duration, time.Duration, bool) {
	window.stateLock.Lock()
	defer window.stateLock.Unlock()
	cutoff := at.Add(-window.windowTimeout).UnixNano()
	adjustedMin, residenceMin, count := time.Duration(0), time.Duration(0), 0
	for offset := range window.windowCount {
		item := window.window[(window.windowTailIndex+offset)%len(window.window)]
		if item.receiverAdjustedNanos <= 0 || item.receiveUnixNano < cutoff || item.receiveUnixNano > at.UnixNano() {
			continue
		}
		adjusted := time.Duration(item.receiverAdjustedNanos - 1)
		compression := time.Duration(item.receiverCompressionMicros) * time.Microsecond
		residence := time.Duration(math.MaxInt64)
		if adjusted <= time.Duration(math.MaxInt64)-compression {
			residence = max(item.rtt, adjusted+compression)
		}
		if count == 0 || adjusted < adjustedMin {
			adjustedMin = adjusted
		}
		if count == 0 || residence < residenceMin {
			residenceMin = residence
		}
		count++
	}
	return adjustedMin, residenceMin, count > 0
}

// The wrapping walk answers exactly what the modulo walk answered, for every
// tail position, fill, legacy mix and read time.
func TestRttWindowReceiverEstimateMatchesModuloWalk(t *testing.T) {
	// A fixed seed makes every generated ring reproducible.
	random := rand.New(rand.NewPCG(1215, 20261215))
	for trial := range 2000 {
		size := 1 + random.IntN(16)
		window := NewRttWindow(NewNoopLogger(), size, 500*time.Millisecond, 1.5, 300*time.Millisecond, 100*time.Millisecond, 5*time.Second)
		at := time.Unix(1700000000, 0)
		for range random.IntN(3*size + 1) {
			at = at.Add(time.Duration(random.IntN(100)) * time.Millisecond)
			roundTrip := time.Duration(1+random.IntN(200)) * time.Millisecond
			if random.IntN(4) == 0 {
				window.closeSendTime(uint64(at.Add(-roundTrip).UnixMilli()), at)
			} else {
				receiverDelay := time.Duration(random.Int64N(int64(roundTrip) + 1))
				window.observeReceiverRoundTrip(roundTrip, receiverDelay, uint32(random.IntN(50000)), at)
			}
		}
		readAt := at.Add(time.Duration(random.IntN(800)-100) * time.Millisecond)
		adjusted, residence, sampled := window.receiverWindowEstimate(readAt)
		wantAdjusted, wantResidence, wantSampled := moduloRttWindowReceiverEstimate(window, readAt)
		if adjusted != wantAdjusted || residence != wantResidence || sampled != wantSampled {
			t.Fatalf("trial %d (size %d, tail %d, count %d): got (%v, %v, %t), want (%v, %v, %t)",
				trial, size, window.windowTailIndex, window.windowCount,
				adjusted, residence, sampled, wantAdjusted, wantResidence, wantSampled)
		}
	}
}

// The shared service's scan before, kept as the reference.
func moduloWindowReceiverRoundTripsEstimate(self *windowReceiverRoundTrips, at time.Time) windowReceiverRoundTripEstimate {
	estimate := windowReceiverRoundTripEstimate{}
	cutoff, atNanos := at.Add(-self.windowTimeout).UnixNano(), at.UnixNano()
	for offset := 0; offset < self.count; offset++ {
		sample := self.samples[(self.tail+offset)%len(self.samples)]
		if sample.atNanos < cutoff || atNanos < sample.atNanos {
			continue
		}
		estimate.feedbackPaired = sample.adjusted >= 0
		if sample.adjusted < 0 {
			continue
		}
		residence := windowReceiverRoundTripResidence(sample.raw, sample.adjusted, sample.compression)
		if estimate.count == 0 {
			estimate.minimum, estimate.residence = sample.adjusted, residence
		} else {
			estimate.minimum = min(estimate.minimum, sample.adjusted)
			estimate.residence = min(estimate.residence, residence)
		}
		receiverResidence := max(sample.raw-sample.adjusted, sample.compression)
		if estimate.count == 0 || receiverResidence < estimate.receiverResidence {
			estimate.receiverResidence = receiverResidence
		}
		estimate.latest, estimate.latestRaw = sample.adjusted, sample.raw
		estimate.count++
	}
	return estimate
}

// The same for the shared service's ring, including baseline confirmations
// that compact it in place.
func TestWindowReceiverRoundTripsEstimateMatchesModuloWalk(t *testing.T) {
	// A fixed seed makes every generated ring reproducible.
	random := rand.New(rand.NewPCG(1216, 20261215))
	for trial := range 2000 {
		size := 1 + random.IntN(16)
		roundTrips := &windowReceiverRoundTrips{windowSize: size, windowTimeout: 500 * time.Millisecond}
		at := time.Unix(1700000000, 0)
		for range random.IntN(3*size + 1) {
			at = at.Add(time.Duration(random.IntN(100)) * time.Millisecond)
			raw := time.Duration(1+random.IntN(200)) * time.Millisecond
			adjusted := time.Duration(random.Int64N(int64(raw) + 1))
			if random.IntN(5) == 0 {
				adjusted = -1
			}
			compression := time.Duration(random.IntN(50)) * time.Millisecond
			roundTrips.add(raw, adjusted, compression, at)
			if random.IntN(10) == 0 && roundTrips.count > 0 {
				index := (roundTrips.tail + random.IntN(roundTrips.count)) % len(roundTrips.samples)
				roundTrips.confirmBaseline(roundTrips.samples[index])
			}
		}
		readAt := at.Add(time.Duration(random.IntN(800)-100) * time.Millisecond)
		got := roundTrips.estimate(readAt)
		want := windowReceiverRoundTripEstimate{}
		if roundTrips.samples != nil {
			want = moduloWindowReceiverRoundTripsEstimate(roundTrips, readAt)
		}
		if got != want {
			t.Fatalf("trial %d (size %d, tail %d, count %d): got %+v, want %+v",
				trial, size, roundTrips.tail, roundTrips.count, got, want)
		}
	}
}
