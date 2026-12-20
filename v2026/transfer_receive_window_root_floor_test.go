// The root share's arithmetic, its notification, the advertisement's floor,
// and the progress a floor window and a root cut to nothing still make.
package connect

import (
	"math"
	"math/big"
	"testing"
	"testing/synctest"
	"time"
)

// A child's share scales by the admission root's live limit over its nominal
// total, exactly, at most the whole; intermediate parents and the budget's
// own total do not enter it.
func TestTransferMemoryBudgetRootShareFollowsLiveLimit(t *testing.T) {
	root := NewTransferMemoryBudget(mib(8))
	group := NewTransferMemoryBudgetWithParent(mib(12), root)
	rx := NewTransferMemoryBudgetWithParent(mib(6), group)
	if share := rx.rootShareByteCount(mib(6)); share != mib(6) {
		t.Fatalf("an untouched root scaled its child: %d", share)
	}
	root.SetTotalByteCount(mib(4))
	if share := rx.rootShareByteCount(mib(6)); share != mib(3) {
		t.Fatalf("a halved root left its grandchild %d; want %d", share, mib(3))
	}
	group.SetTotalByteCount(mib(1))
	if share := rx.rootShareByteCount(mib(6)); share != mib(3) {
		t.Fatalf("an intermediate parent's role total entered the root share: %d", share)
	}
	root.SetTotalByteCount(mib(16))
	if share := rx.rootShareByteCount(mib(6)); share != mib(6) {
		t.Fatalf("a root above its nominal total raised its child's share: %d", share)
	}
	root.SetTotalByteCount(0)
	if share := rx.rootShareByteCount(mib(6)); share != 0 {
		t.Fatalf("a root cut to nothing left its child a share: %d", share)
	}
	// a root is its own capacity, and an empty nominal total has no share
	root.SetTotalByteCount(mib(2))
	if share := root.rootShareByteCount(mib(8)); share != mib(8) {
		t.Fatalf("a root scaled its own capacity: %d", share)
	}
	empty := NewTransferMemoryBudget(0)
	empty.SetTotalByteCount(mib(1))
	if share := NewTransferMemoryBudgetWithParent(mib(1), empty).rootShareByteCount(mib(1)); share != mib(1) {
		t.Fatalf("a root constructed empty scaled its child: %d", share)
	}
	// the product needs 128 bits; an arbitrary-precision oracle checks it
	wide := NewTransferMemoryBudget(math.MaxInt64)
	leaf := NewTransferMemoryBudgetWithParent(math.MaxInt64, wide)
	for _, limit := range []int64{math.MaxInt64 - 1, math.MaxInt64 / 3, 1} {
		wide.SetTotalByteCount(limit)
		want := new(big.Int).Mul(big.NewInt(math.MaxInt64-2), big.NewInt(limit))
		want.Div(want, big.NewInt(math.MaxInt64))
		if share := leaf.rootShareByteCount(math.MaxInt64 - 2); share != want.Int64() {
			t.Fatalf("the share at limit %d is %d; want %s", limit, share, want.String())
		}
	}
}

// Only a change of a total closes TotalNotify, for every budget in the tree.
// Reservations, releases and a total set to its own value do not.
func TestTransferMemoryBudgetTotalNotifyOnlyOnTotalChange(t *testing.T) {
	root := NewTransferMemoryBudget(mib(8))
	rx := NewTransferMemoryBudgetWithParent(mib(6), root)
	closed := func(notify <-chan struct{}) bool {
		select {
		case <-notify:
			return true
		default:
			return false
		}
	}
	notify := rx.TotalNotify()
	if notify != root.TotalNotify() {
		t.Fatal("a child and its root do not share one notification")
	}
	if !rx.TryReserve(kib(64)) {
		t.Fatal("an empty child refused a reservation")
	}
	rx.Release(kib(64))
	root.SetTotalByteCount(mib(8))
	if closed(notify) {
		t.Fatal("a reservation, a release or an unchanged total closed the notification")
	}
	rx.SetTotalByteCount(mib(5))
	if !closed(notify) {
		t.Fatal("a child's new total did not close its tree's notification")
	}
	notify = rx.TotalNotify()
	if closed(notify) {
		t.Fatal("a new subscription was already closed")
	}
	root.SetTotalByteCount(mib(4))
	if !closed(notify) {
		t.Fatal("the root's new limit did not close the notification")
	}
	assertRetainedBudgetBalance(t, rx)
	assertRetainedBudgetBalance(t, root)
}

// The floor bounds only how far the root takes the RX term down. It never
// raises the leaf's own capacity, the logical hold or an explicit cap, and a
// nonpositive floor leaves the advertisement as it was before it followed.
func TestReceiveWindowRootFloorBoundsTheFollowedTerm(t *testing.T) {
	floor := DefaultReceiveBufferSettings().AdvertisedReceiveWindowRootFloorByteCount
	if floor != kib(16) {
		t.Fatalf("the default floor is %d; want one H1 Pack's 16 KiB", floor)
	}
	root := NewTransferMemoryBudget(receiveWindowRootByteCount)
	rx := NewTransferMemoryBudgetWithParent(receiveWindowRootRxByteCount, root)
	settings := &ReceiveBufferSettings{ReceiveQueueMaxByteCount: math.MaxInt64, AdvertisedReceiveWindowRootFloorByteCount: floor}
	setReceiveWindowBackingScaleForTest(t, settings, 2, 7)
	sequence := &ReceiveSequence{receiveQueue: newReceiveQueue(rx, 0), receiveBufferSettings: settings}
	cases := []struct {
		limit ByteCount
		want  uint64
	}{
		{receiveWindowRootByteCount, receiveWindowRootFullWindow},
		{receiveWindowRootByteCount / 2, receiveWindowRootHalfWindow},
		// 3/4 of 64 KiB is 48 KiB of RX, a 13.7 KiB window under the floor
		{kib(64), uint64(floor)},
		{0, uint64(floor)},
	}
	for _, c := range cases {
		root.SetTotalByteCount(c.limit)
		if got := sequence.receiveWindowAdvertisement(); got != c.want {
			t.Errorf("a root limit of %d advertised %d; want %d", c.limit, got, c.want)
		}
	}
	settings.AdvertisedReceiveWindowMaxByteCount = kib(8)
	if got := sequence.receiveWindowAdvertisement(); got != uint64(kib(8)) {
		t.Errorf("the floor raised an explicit cap: %d", got)
	}
	settings.AdvertisedReceiveWindowMaxByteCount = 0
	settings.ReceiveQueueMaxByteCount = kib(4)
	if got := sequence.receiveWindowAdvertisement(); got != uint64(kib(4)) {
		t.Errorf("the floor raised the logical hold: %d", got)
	}
	settings.ReceiveQueueMaxByteCount = math.MaxInt64
	small := NewTransferMemoryBudgetWithParent(kib(28), root)
	smallSequence := &ReceiveSequence{receiveQueue: newReceiveQueue(small, 0), receiveBufferSettings: settings}
	if got := smallSequence.receiveWindowAdvertisement(); got != uint64(kib(8)) {
		t.Errorf("the floor raised a leaf whose own window is below it: %d", got)
	}
	settings.AdvertisedReceiveWindowRootFloorByteCount = 0
	if got := sequence.receiveWindowAdvertisement(); got != receiveWindowRootFullWindow {
		t.Errorf("a nonpositive floor still followed the root: %d", got)
	}
	// a standalone RX budget is its own root: its live total alone counts
	settings.AdvertisedReceiveWindowRootFloorByteCount = floor
	standalone := NewTransferMemoryBudget(receiveWindowRootRxByteCount)
	standalone.SetTotalByteCount(receiveWindowRootRxByteCount / 2)
	standaloneSequence := &ReceiveSequence{receiveQueue: newReceiveQueue(standalone, 0), receiveBufferSettings: settings}
	if got := standaloneSequence.receiveWindowAdvertisement(); got != receiveWindowRootHalfWindow {
		t.Errorf("a standalone RX budget's live total was scaled again: %d", got)
	}
}

// Below the floor, the window is the floor: a sender keeps one Pack or two
// outstanding, and a transfer over a real wire completes. A root cut to
// nothing still advertises the floor, never zero. Nothing it is sent can be
// held, so the sender keeps probing with retransmissions; when the root grows
// back, the next one is admitted and acknowledged, the full window returns,
// and the transfer completes.
func TestReceiveWindowRootFloorDoesNotDeadlock(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveWindowRootFixture(t)
		floor := f.receiver.settings.ReceiveBufferSettings.AdvertisedReceiveWindowRootFloorByteCount
		receive := f.receiveSequence()
		f.root.SetTotalByteCount(kib(64))
		if got := receive.receiveWindowAdvertisement(); got != uint64(floor) {
			t.Fatalf("a root below the floor's share advertised %d; want the floor %d", got, floor)
		}
		f.startWire(10*time.Millisecond, 0)
		f.startProducer(1, 20)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if advertised, _ := f.sequence.receivedWindowAdvertisement(); f.acked.Load() != 20 || advertised != floor {
			t.Fatalf("a transfer at the floor window did not complete: acked=%d of 20, advertised=%d", f.acked.Load(), advertised)
		}
		<-f.producerDone

		f.root.SetTotalByteCount(0)
		if got := receive.receiveWindowAdvertisement(); got != uint64(floor) {
			t.Fatalf("a root cut to nothing advertised %d; want the floor %d", got, floor)
		}
		resends := f.resends.Load()
		f.startProducer(21, 10)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if f.acked.Load() != 20 || f.resends.Load() == resends || f.root.UsedByteCount() != 0 {
			t.Fatalf("a root cut to nothing admitted data or silenced the sender: acked=%d resends=%d used=%d",
				f.acked.Load(), f.resends.Load()-resends, f.root.UsedByteCount())
		}
		f.root.SetTotalByteCount(receiveWindowRootByteCount)
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if advertised, _ := f.sequence.receivedWindowAdvertisement(); f.acked.Load() != 30 ||
			advertised != ByteCount(receiveWindowRootFullWindow) {
			t.Fatalf("the transfer did not resume when the root grew back: acked=%d of 30, advertised=%d",
				f.acked.Load(), advertised)
		}
		t.Logf("[receive-window-root] floor=%d probes=%d", floor, f.resends.Load()-resends)
	})
}
