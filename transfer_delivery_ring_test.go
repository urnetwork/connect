package connect

import (
	"testing"
	"time"
)

// A sequence with a constant window keeps no delivery ring, and observing a
// delivery on it is safe.
func TestDeliveryIsObservedWithoutARing(t *testing.T) {
	sequence, _ := newSelectiveAckRecoveryTestSequence(1, time.Unix(1_700_000_000, 0))
	sequence.client = &Client{}
	if sequence.deliveredBytes != nil {
		t.Fatal("the fixture already holds a ring")
	}
	sequence.observeDeliveredBytes(1024, time.Now())
	if count := sequence.deliveredSampleCount(); count != 0 {
		t.Fatalf("%d samples without a ring", count)
	}
}

// The ring is built with the sequence, and observing into it does not
// allocate.
func TestDeliveredBytesRingAllocatesNothing(t *testing.T) {
	sequence, _ := newSelectiveAckRecoveryTestSequence(1, time.Unix(1_700_000_000, 0))
	sequence.client = &Client{}
	sequence.deliveredBytes = make([]deliveredBytesSample, deliveredBytesRingSize)
	now := time.Now()
	index := 0
	if allocs := testing.AllocsPerRun(1000, func() {
		index += 1
		sequence.observeDeliveredBytes(1024, now.Add(time.Duration(index)*time.Millisecond))
	}); allocs != 0 {
		t.Fatalf("a delivery allocates %.1f times", allocs)
	}
}
