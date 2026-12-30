// The root share's arithmetic, its notification, the advertisement's floor,
// and the progress a floor window and a root cut to nothing still make.
package connect

import (
	"encoding/binary"
	"math"
	"math/big"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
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
// outstanding, and a transfer over a real wire completes. The apps cut the root
// to half of its nominal total and no lower. This test cuts it to nothing, the
// hardest case: the floor is still advertised, never zero, and the transfer goes
// on. Only the exact next message of the sequence passes the cut, so the tree
// holds at most the one in delivery and the one behind it, and nothing once they
// are delivered. A message past it is refused and not acknowledged, so the
// sender sends it again, until its turn comes or the root grows back. The full
// window returns with the root, at the next acknowledgement.
func TestReceiveWindowRootFloorDoesNotDeadlock(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f := newReceiveWindowRootFixture(t)
		floor := f.receiver.settings.ReceiveBufferSettings.AdvertisedReceiveWindowRootFloorByteCount
		receive := f.receiveSequence()

		// While held is set each delivery waits for the test, which offers the
		// receiver what follows and measures what it holds beside the delivery.
		var held atomic.Bool
		delivering, resume := make(chan int), make(chan struct{})
		f.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
			if !held.Load() {
				return
			}
			slot := -1
			if len(frames) == 8 {
				slot = (int(binary.BigEndian.Uint32(frames[0].MessageBytes[24:])) - 1000) / 8
			}
			select {
			case delivering <- slot:
			case <-f.ctx.Done():
				return
			}
			select {
			case <-resume:
			case <-f.ctx.Done():
			}
		})
		expectDelivery := func(slot int) {
			t.Helper()
			synctest.Wait()
			select {
			case delivered := <-delivering:
				if delivered != slot {
					t.Fatalf("a root cut to nothing delivered message %d, want %d", delivered, slot)
				}
			default:
				t.Fatalf("a root cut to nothing did not deliver message %d: acked=%d refusals=%d used=%d",
					slot, f.acked.Load(), f.refusals(), f.root.UsedByteCount())
			}
		}
		// The Pack of slot, written and not yet at the receiver.
		write := func(slot int) *windowRoundFrame {
			t.Helper()
			if !f.send(slot, time.Second) {
				t.Fatalf("the sender refused Pack %d inside its window", slot)
			}
			written := f.written()
			if len(written) != 1 {
				t.Fatalf("the sender wrote %d Packs for Pack %d", len(written), slot)
			}
			return written[0]
		}
		// Offers a message the cut must refuse, and returns the one the sender
		// sends again for it.
		refuse := func(frame *windowRoundFrame) *windowRoundFrame {
			t.Helper()
			refusals, used, acked := f.refusals(), f.root.UsedByteCount(), f.acked.Load()
			f.forward(frame, f.receiverIn)
			if f.refusals() != refusals+1 || f.root.UsedByteCount() != used || len(f.receiverOut) != 0 || f.acked.Load() != acked {
				t.Fatalf("a root cut to nothing took a message past the next one: refusals=%d of %d used=%d of %d answers=%d",
					f.refusals()-refusals, 1, f.root.UsedByteCount(), used, len(f.receiverOut))
			}
			return f.naturalRetry(frame)
		}

		// three Packs leave under the full window before the root is cut
		first, second, third := write(1), write(2), write(3)
		f.root.SetTotalByteCount(0)
		if got := receive.receiveWindowAdvertisement(); got != uint64(floor) {
			t.Fatalf("a root cut to nothing advertised %d; want the floor %d", got, floor)
		}
		f.acknowledge() // the window alone
		second = refuse(second)
		held.Store(true)
		f.forward(first, f.receiverIn)
		expectDelivery(1)
		one := f.root.UsedByteCount()
		refusals := f.refusals()
		f.forward(second, f.receiverIn)
		peak := f.root.UsedByteCount()
		if one == 0 || f.refusals() != refusals || peak <= one || 2*one < peak {
			t.Fatalf("a delivery holds %d; with the message behind it %d, refusals=%d", one, peak, f.refusals()-refusals)
		}
		third = refuse(third)
		resume <- struct{}{}
		expectDelivery(2)
		resume <- struct{}{}
		f.acknowledge()
		if f.acked.Load() != 2 || f.root.UsedByteCount() != 0 {
			t.Fatalf("two messages were not acknowledged, or kept their bytes: acked=%d used=%d", f.acked.Load(), f.root.UsedByteCount())
		}
		held.Store(false)

		// the root grows back: it takes the message past the next one
		fourth := refuse(write(4))
		f.root.SetTotalByteCount(receiveWindowRootByteCount)
		refusals = f.refusals()
		f.forward(fourth, f.receiverIn)
		if f.refusals() != refusals || f.root.UsedByteCount() == 0 || f.acked.Load() != 2 {
			t.Fatalf("the grown root did not hold the message sent again: refusals=%d used=%d acked=%d",
				f.refusals()-refusals, f.root.UsedByteCount(), f.acked.Load())
		}
		f.forward(third, f.receiverIn)
		f.acknowledge()
		if f.acked.Load() != 4 || f.root.UsedByteCount() != 0 {
			t.Fatalf("the grown root did not deliver both messages: acked=%d used=%d", f.acked.Load(), f.root.UsedByteCount())
		}

		// ten messages with the root at nothing, each offered while the one
		// before it is in delivery
		f.root.SetTotalByteCount(0)
		f.acknowledge()
		held.Store(true)
		refusals = f.refusals()
		f.forward(write(5), f.receiverIn)
		for slot := 5; slot < 15; slot++ {
			expectDelivery(slot)
			if slot < 14 {
				f.forward(write(slot+1), f.receiverIn)
			}
			peak = max(peak, f.root.UsedByteCount())
			resume <- struct{}{}
			f.acknowledge()
			if f.acked.Load() != int64(slot) {
				t.Fatalf("message %d was not acknowledged in its turn: acked=%d", slot, f.acked.Load())
			}
		}
		held.Store(false)
		if 2*one < peak || f.root.UsedByteCount() != 0 || f.refusals() != refusals {
			t.Fatalf("the messages past the cut held up to %d and %d at the end, want at most two of %d, and nothing: refusals=%d",
				peak, f.root.UsedByteCount(), one, f.refusals()-refusals)
		}

		f.root.SetTotalByteCount(kib(64))
		if got := receive.receiveWindowAdvertisement(); got != uint64(floor) {
			t.Fatalf("a root below the floor's share advertised %d; want the floor %d", got, floor)
		}
		f.startWire(10*time.Millisecond, 0)
		f.startProducer(15, 20)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if advertised, _ := f.sequence.receivedWindowAdvertisement(); f.acked.Load() != 34 || advertised != floor {
			t.Fatalf("a transfer at the floor window did not complete: acked=%d of 34, advertised=%d", f.acked.Load(), advertised)
		}
		<-f.producerDone

		f.root.SetTotalByteCount(0)
		f.startProducer(35, 10)
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if advertised, _ := f.sequence.receivedWindowAdvertisement(); f.acked.Load() != 44 ||
			f.root.UsedByteCount() != 0 || advertised != floor {
			t.Fatalf("a transfer under a root cut to nothing did not complete: acked=%d of 44, used=%d, advertised=%d",
				f.acked.Load(), f.root.UsedByteCount(), advertised)
		}
		<-f.producerDone

		f.root.SetTotalByteCount(receiveWindowRootByteCount)
		f.startProducer(45, 1)
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if advertised, _ := f.sequence.receivedWindowAdvertisement(); f.acked.Load() != 45 ||
			advertised != ByteCount(receiveWindowRootFullWindow) {
			t.Fatalf("the full window did not return when the root grew back: acked=%d of 45, advertised=%d", f.acked.Load(), advertised)
		}
		f.ackedLock.Lock()
		defer f.ackedLock.Unlock()
		for index, slot := range f.ackedSlots {
			if 4 <= index && slot != index+1 {
				t.Fatalf("the messages were not acknowledged in order: %v", f.ackedSlots)
			}
		}
		t.Logf("[receive-window-root] floor=%d one=%d peak=%d", floor, one, peak)
	})
}
