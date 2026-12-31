// The app's last acknowledgement of an answer, refused while its lane is full,
// leaves by itself once the lane has room: also when it is the connection's first
// bare acknowledgement after the request, and when it came in a group. Repeats of one
// acknowledgement leave with it, since the exit counts them.
package connect

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// One connection of an app on a lane with one place, with the real source and the
// real reaper. The app is silent after its last offer.
type nativeAckAfterRequestFixture struct {
	*groupDispositionQueueFixture
	// Runs once, as the lane is about to be asked for a place.
	beforeOffer atomic.Pointer[func()]
	// What the app had received as it sent its request, and the room it had.
	firstAck    uint32
	firstWindow uint16
}

func newNativeAckAfterRequestFixture(t *testing.T) *nativeAckAfterRequestFixture {
	t.Helper()
	fixture := &nativeAckAfterRequestFixture{firstAck: 500, firstWindow: 4096}
	f := newGroupDispositionQueueFixture(t, nil, func(settings *ClientSettings) {
		settings.SendBufferSettings.SequenceBufferSize = 1
		observe := settings.SendBufferSettings.SendPackLifecycleObserver
		settings.SendBufferSettings.SendPackLifecycleObserver = func(observation SendPackLifecycleObservation) {
			observe(observation)
			if observation.MessageType == protocol.MessageType_IpIpPacketToProvider &&
				observation.Phase == SendPackLifecyclePhaseStarted {
				if beforeOffer := fixture.beforeOffer.Swap(nil); beforeOffer != nil {
					(*beforeOffer)()
				}
			}
		}
	})
	first := groupRecoveryParsed(t, groupDispositionControlPacket(100, 500, 4096, tcpFlagAck))
	f.update.ipPath = first.ipPath
	// The reaper reads the connection's path beside the app's offers.
	f.parent.sendClientPathForTest = func(_ *IpPath, _ flowPin, callback func(*multiClientChannelUpdate, *multiClientChannel)) {
		callback(f.update, f.update.client.Load())
	}
	f.update.receivedInbound.Store(true)
	f.parent.ip4PathUpdates = map[Ip4Path]*multiClientChannelUpdate{first.ipPath.ToIp4Path(): f.update}
	f.parent.flowReaperDone = make(chan struct{})
	f.parent.flowReaperWake = make(chan struct{}, 1)
	go f.parent.runFlowReaper()
	fixture.groupDispositionQueueFixture = f
	return fixture
}

// The app's tun hands over one batch and learns which packets were taken.
func (self *nativeAckAfterRequestFixture) offerNative(packets ...[]byte) []bool {
	self.t.Helper()
	originals := make([][]byte, len(packets))
	for index, packet := range packets {
		originals[index] = MessagePoolCopy(packet)
		self.witnesses = append(self.witnesses, MessagePoolShareReadOnly(originals[index]))
	}
	accepted := make([]bool, len(packets))
	self.parent.SendNativePacketBatchWithResults(self.groupDispositionQueueFixture.source,
		protocol.ProvideMode_Network, originals, 0, accepted)
	return accepted
}

// Leaves the lane's one place with the connection's first acknowledgement and the
// request in line behind it. Returns both.
func (self *nativeAckAfterRequestFixture) fillLane() (opening []byte, request []byte) {
	self.t.Helper()
	opening = groupDispositionControlPacket(100, self.firstAck, self.firstWindow, tcpFlagAck)
	request = groupRecoveryPacket(100, self.firstAck, self.firstWindow, tcpFlagAck|tcpFlagPsh, []byte("request"))
	if !self.offerNative(opening)[0] || !self.offerNative(request)[0] {
		self.t.Fatal("the lane refused the opening of the connection")
	}
	self.requireParked()
	return opening, request
}

func (self *nativeAckAfterRequestFixture) requireRefused(packets ...[]byte) {
	self.t.Helper()
	for index, accepted := range self.offerNative(packets...) {
		if accepted {
			self.t.Fatalf("the full lane took acknowledgement %d", index)
		}
	}
}

// How many acknowledgements the app's connections have kept, once the reaper rests.
func (self *nativeAckAfterRequestFixture) keptCount() int {
	synctest.Wait()
	self.parent.stateLock.Lock()
	defer self.parent.stateLock.Unlock()
	return self.parent.nativeAckRetryCount
}

// Every packet the exit receives, in order, when it confirms each one and the app
// sends nothing more.
func (self *nativeAckAfterRequestFixture) received() [][]byte {
	self.t.Helper()
	packets := [][]byte{}
	for {
		synctest.Wait()
		if len(self.route) == 0 {
			return packets
		}
		wire := <-self.route
		pack := decodeSendPackLifecycleWirePack(self.t, wire)
		for _, frame := range pack.Frames {
			packets = append(packets, bytes.Clone(frame.MessageBytes))
		}
		accepted := self.client.sendBuffer.Ack(self.peer, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId}, 0)
		MessagePoolReturn(wire)
		if !accepted {
			self.t.Fatal("the source refused the exit's confirmation")
		}
	}
}

func (self *nativeAckAfterRequestFixture) requireReceived(packets ...[]byte) {
	self.t.Helper()
	received := self.received()
	if len(received) != len(packets) {
		self.t.Fatalf("the exit received %d packets, want %d", len(received), len(packets))
	}
	for index, packet := range packets {
		if !bytes.Equal(received[index], packet) {
			self.t.Fatalf("packet %d at the exit differs from the app's", index)
		}
	}
}

// The answer's data ends with the acknowledgement that the lane refused. Without it
// the exit waits until its repeats are answered, for seconds.
func TestNativeLastAckAfterRequestLeavesWhenLaneHasRoom(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		opening, request := f.fillLane()
		last := groupDispositionControlPacket(107, 9000, 4096, tcpFlagAck)
		f.requireRefused(last)
		f.unpark()
		f.requireReceived(opening, request, last)
	})
}

// A newer acknowledgement takes the place of the kept one: one packet per connection.
func TestNativeRefusedAcksAfterRequestLeaveAsTheNewest(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		opening, request := f.fillLane()
		for _, ack := range []uint32{9000, 18000, 27000} {
			f.requireRefused(groupDispositionControlPacket(107, ack, 4096, tcpFlagAck))
		}
		last := groupDispositionControlPacket(107, 30000, 4096, tcpFlagAck)
		f.requireRefused(last)
		if kept := f.keptCount(); kept != 1 {
			t.Fatalf("kept %d acknowledgements of one connection, want 1", kept)
		}
		f.unpark()
		f.requireReceived(opening, request, last)
	})
}

// The kept acknowledgement waits in the lane for the exit's confirmation of the one
// before it when the app repeats it, as it does for each repeat of the exit. The
// repeat finds the lane full, doesn't end the one that waits, and leaves after it.
func TestNativeKeptAckOutlivesItsRefusedRepeat(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		opening, request := f.fillLane()
		last := groupDispositionControlPacket(107, 9000, 4096, tcpFlagAck)
		f.requireRefused(last)
		f.unpark()
		if kept := f.keptCount(); kept != 0 || len(f.route) != 2 {
			t.Fatalf("kept %d, written %d: the kept acknowledgement isn't in the lane behind the first", kept, len(f.route))
		}
		f.requireRefused(last)
		f.requireReceived(opening, request, last, last)
	})
}

// The kept acknowledgement already has its place in the lane when a greater one is
// refused, alone or with its repeats. The source discards the first as overtaken, and
// the greater one still leaves, as often as the app said it.
func TestNativeGreaterAckOutlivesTheOvertakenKeptOne(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, count := range []int{1, 4} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeAckAfterRequestFixture(t)
			opening, request := f.fillLane()
			f.requireRefused(groupDispositionControlPacket(107, 9000, 4096, tcpFlagAck))
			f.unpark()
			if kept := f.keptCount(); kept != 0 || len(f.route) != 2 {
				t.Fatalf("kept %d, written %d: the kept acknowledgement isn't in the lane behind the first", kept, len(f.route))
			}
			greater := repeatedNativeAck(groupDispositionControlPacket(107, 18000, 4096, tcpFlagAck), count)
			f.requireRefused(greater...)
			f.requireReceived(append([][]byte{opening, request}, greater...)...)
		})
	}
}

// The kept acknowledgement is about to get its place when another connection takes
// it, and the app's next one is refused at that moment. A greater one is kept alone,
// and a repeat with the first.
func TestNativeAckRefusedDuringTheKeptOnesOfferLeaves(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, row := range []struct {
		ack   uint32
		count int
	}{{ack: 18000, count: 1}, {ack: 9000, count: 2}} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeAckAfterRequestFixture(t)
			opening, request := f.fillLane()
			f.requireRefused(groupDispositionControlPacket(107, 9000, 4096, tcpFlagAck))
			if kept := f.keptCount(); kept != 1 {
				t.Fatalf("kept %d acknowledgements of one connection, want 1", kept)
			}
			admission := f.update.nativeAckRetry.attempt.source.protocolAdmission
			next := groupDispositionControlPacket(107, row.ack, 4096, tcpFlagAck)
			taken, accepted := false, true
			beforeOffer := func() {
				taken, _, _ = admission.tryAcquire(sendSchedulingKey{}, false)
				accepted = f.offerNative(next)[0]
			}
			f.beforeOffer.Store(&beforeOffer)
			f.unpark()
			synctest.Wait()
			if !taken || accepted {
				t.Fatalf("place taken %t, next one accepted %t: the offers didn't meet", taken, accepted)
			}
			admission.release(sendSchedulingKey{})
			f.requireReceived(append([][]byte{opening, request}, repeatedNativeAck(next, row.count)...)...)
		})
	}
}

func repeatedNativeAck(packet []byte, count int) [][]byte {
	packets := make([][]byte, count)
	for index := range packets {
		packets[index] = packet
	}
	return packets
}

// The exit takes three repeats of one acknowledgement for a lost packet. They leave
// with the kept one, one by one or in a batch, and no more than the exit counts. A
// greater one shows that the packet has arrived and leaves alone.
func TestNativeRefusedRepeatsLeaveWithTheKeptAck(t *testing.T) {
	assertMessagePoolOwnership(t)
	ack := groupDispositionControlPacket(107, 9000, 4096, tcpFlagAck)
	greater := groupDispositionControlPacket(107, 18000, 4096, tcpFlagAck)
	for _, row := range []struct {
		offers [][][]byte
		want   [][]byte
	}{
		{offers: [][][]byte{{ack}, {ack}, {ack}}, want: repeatedNativeAck(ack, 3)},
		{offers: [][][]byte{{ack, ack}, {ack}, {ack}}, want: repeatedNativeAck(ack, 4)},
		{offers: [][][]byte{{ack}, {ack}, {ack, ack, ack, ack, ack}}, want: repeatedNativeAck(ack, 4)},
		{offers: [][][]byte{{ack}, {ack, ack, ack}, {greater}}, want: repeatedNativeAck(greater, 1)},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeAckAfterRequestFixture(t)
			opening, request := f.fillLane()
			for _, offer := range row.offers {
				f.requireRefused(offer...)
			}
			if kept := f.keptCount(); kept != 1 {
				t.Fatalf("kept %d acknowledgements of one connection, want 1", kept)
			}
			f.unpark()
			f.requireReceived(append([][]byte{opening, request}, row.want...)...)
		})
	}
}

// The lane took the acknowledgement itself, and its repeats come when it is full.
func TestNativeRefusedRepeatsOfAnAcceptedAckLeave(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		opening, request := f.fillLane()
		repeat := groupDispositionControlPacket(107, f.firstAck, 4096, tcpFlagAck)
		for range 3 {
			f.requireRefused(repeat)
		}
		f.unpark()
		f.requireReceived(opening, request, repeat, repeat, repeat)
	})
}

// An app that reads slowly says one number with a growing window. That isn't a repeat:
// the exit would take equal ones for a lost packet.
func TestNativeRefusedWindowUpdatesLeaveAsTheLast(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, row := range []struct {
		windows []uint16
		count   int
	}{
		{windows: []uint16{1000, 2000, 3000}, count: 1},
		// One repeat with each window.
		{windows: []uint16{1000, 1000, 3000, 3000}, count: 3},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeAckAfterRequestFixture(t)
			opening, request := f.fillLane()
			for _, window := range row.windows {
				f.requireRefused(groupDispositionControlPacket(107, 9000, window, tcpFlagAck))
			}
			f.unpark()
			last := groupDispositionControlPacket(107, 9000, 3000, tcpFlagAck)
			f.requireReceived(append([][]byte{opening, request}, repeatedNativeAck(last, row.count)...)...)
		})
	}
}

// Two of the app's threads offer at once: the older acknowledgement passes between
// the greater one's offer and its refusal. The greater one is kept.
func TestNativeGreaterAckIsKeptWhenOffersCross(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		opening, request := f.fillLane()
		older := groupDispositionControlPacket(107, 9000, 4096, tcpFlagAck)
		greater := groupDispositionControlPacket(107, 18000, 4096, tcpFlagAck)
		accepted := true
		beforeOffer := func() { accepted = f.offerNative(older)[0] }
		f.beforeOffer.Store(&beforeOffer)
		f.requireRefused(greater)
		if accepted {
			t.Fatal("the full lane took the older acknowledgement")
		}
		f.unpark()
		f.requireReceived(opening, request, greater)
	})
}

// The app closes its side and still reads. Its close, with an older number, crosses the
// offer of its newest acknowledgement, which is refused after that and still leaves.
func TestNativeGreaterAckIsKeptWhenTheAppsCloseCrosses(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		opening, request := f.fillLane()
		greater := groupDispositionControlPacket(107, 18000, 4096, tcpFlagAck)
		accepted := true
		beforeOffer := func() {
			accepted = f.offerNative(groupDispositionControlPacket(107, 9000, 4096, tcpFlagAck|tcpFlagFin))[0]
		}
		f.beforeOffer.Store(&beforeOffer)
		f.requireRefused(greater)
		if accepted {
			t.Fatal("the full lane took the app's close")
		}
		f.unpark()
		f.requireReceived(opening, request, greater)
	})
}

// The app had no room, sent its request, and then has room again. Its request has
// moved its position since it said that it had none.
func TestNativeReopeningAfterRequestLeaves(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		f.firstWindow = 0
		opening, request := f.fillLane()
		reopening := groupDispositionControlPacket(107, f.firstAck, 4096, tcpFlagAck)
		f.requireRefused(reopening)
		f.unpark()
		f.requireReceived(opening, request, reopening)
	})
}

// A SYN carries no acknowledgement and leaves 0 as the last accepted one. The app's
// first ones, refused, are newer than that whatever number the exit starts with.
func TestNativeFirstAcksAfterTheSynLeave(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, start := range []uint32{1000, 3_000_000_000} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeAckAfterRequestFixture(t)
			opening, request := f.fillLane()
			func() {
				f.update.stateLock.Lock()
				defer f.update.stateLock.Unlock()
				syn := groupRecoveryParsed(t, groupDispositionControlPacket(99, 0, 4096, tcpFlagSyn))
				f.update.updateSequenceWithLock(syn)
			}()
			f.requireRefused(groupDispositionControlPacket(107, start+1, 4096, tcpFlagAck))
			last := groupDispositionControlPacket(107, start+101, 4096, tcpFlagAck)
			f.requireRefused(last)
			f.unpark()
			f.requireReceived(opening, request, last)
		})
	}
}

// The app's stack can hand over two acknowledgements out of order. The greater one
// leaves, whether it is kept or already waits in the lane as the older one comes,
// and also when the number has passed 2^32 between them.
func TestNativeOlderAckNeverReplacesTheGreaterOne(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, firstAck := range []uint32{500, ^uint32(0) - 1500} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeAckAfterRequestFixture(t)
			f.firstAck = firstAck
			opening, request := f.fillLane()
			older := groupDispositionControlPacket(107, firstAck+1000, 4096, tcpFlagAck)
			greater := groupDispositionControlPacket(107, firstAck+2000, 4096, tcpFlagAck)
			f.requireRefused(greater)
			f.requireRefused(older)
			f.unpark()
			synctest.Wait()
			f.requireRefused(older)
			f.requireReceived(opening, request, greater)
		})
	}
}

// The app's data is still on its way through the lane, or was refused and comes
// again later. Neither holds back what the app has received.
func TestNativeLastAckPastUnsentDataLeavesWhenLaneHasRoom(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		opening, request := f.fillLane()
		if f.offerNative(groupRecoveryPacket(107, 500, 4096, tcpFlagAck|tcpFlagPsh, []byte("more")))[0] {
			t.Fatal("the full lane took more data")
		}
		last := groupDispositionControlPacket(111, 9000, 4096, tcpFlagAck)
		f.requireRefused(last)
		f.unpark()
		f.requireReceived(opening, request, last)
	})
}

// A batch of the app's tun holds several acknowledgements of one connection. The
// refused group leaves as its newest one, which need not be the last in it.
func TestNativeRefusedAckGroupLeavesAsTheNewest(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		opening, request := f.fillLane()
		newest := groupDispositionControlPacket(107, 27000, 4096, tcpFlagAck)
		f.requireRefused(
			groupDispositionControlPacket(107, 9000, 4096, tcpFlagAck), newest,
			groupDispositionControlPacket(107, 18000, 4096, tcpFlagAck))
		if kept := f.keptCount(); kept != 1 {
			t.Fatalf("kept %d acknowledgements of one connection, want 1", kept)
		}
		f.unpark()
		f.requireReceived(opening, request, newest)
	})
}

// The same for the acknowledgements beside data of the same connection.
func TestNativeRefusedAcksBesideDataLeaveAsTheNewest(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		opening, request := f.fillLane()
		last := groupDispositionControlPacket(111, 18000, 4096, tcpFlagAck)
		f.requireRefused(
			groupRecoveryPacket(107, 500, 4096, tcpFlagAck|tcpFlagPsh, []byte("more")),
			groupDispositionControlPacket(111, 9000, 4096, tcpFlagAck), last)
		f.unpark()
		f.requireReceived(opening, request, last)
	})
}

// The app sends data with the same acknowledgement while its repeats wait, kept or in
// the lane. The data says it once, so the repeats still leave, and no more than the
// app made.
func TestNativeRepeatsOutliveDataWithTheSameAck(t *testing.T) {
	assertMessagePoolOwnership(t)
	ack := groupDispositionControlPacket(107, 18000, 4096, tcpFlagAck)
	data := groupRecoveryPacket(107, 18000, 4096, tcpFlagAck|tcpFlagPsh, []byte("more"))
	count := func(packets [][]byte) (acks int, datas int) {
		for _, packet := range packets {
			if bytes.Equal(packet, ack) {
				acks++
			} else if bytes.Equal(packet, data) {
				datas++
			}
		}
		return acks, datas
	}
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		f.waitInLane(groupDispositionControlPacket(100, 9000, 4096, tcpFlagAck))
		for range 3 {
			f.requireRefused(ack)
		}
		if !f.offerNative(data)[0] {
			t.Fatal("the lane refused the data")
		}
		if acks, datas := count(f.received()); acks != 2 || datas != 1 {
			t.Fatalf("kept: the exit received the data %d times and %d repeats, want 1 and 2", datas, acks)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		f.fillLane()
		for range 3 {
			f.requireRefused(ack)
		}
		f.unpark()
		if kept := f.keptCount(); kept != 0 || len(f.route) != 2 {
			t.Fatalf("kept %d, written %d: the kept acknowledgement isn't in the lane behind the first", kept, len(f.route))
		}
		if !f.offerNative(data)[0] {
			t.Fatal("the lane refused the data")
		}
		if acks, datas := count(f.received()); acks != 3 || datas != 1 {
			t.Fatalf("in the lane: the exit received the data %d times and %d acknowledgements, want 1 and 3", datas, acks)
		}
	})
}

// Data that the app's stack hands over late, with an older acknowledgement.
func TestNativeOlderDataNeverEndsTheGreaterAck(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		opening, request := f.fillLane()
		greater := groupDispositionControlPacket(107, 18000, 4096, tcpFlagAck)
		f.requireRefused(greater)
		f.requireRefused(groupRecoveryPacket(107, 9000, 4096, tcpFlagAck|tcpFlagPsh, []byte("more")))
		f.unpark()
		f.requireReceived(opening, request, greater)
	})
}

// Leaves the connection's first acknowledgement unconfirmed on its way and ack in
// the lane's one place behind it. Returns what left.
func (self *nativeAckAfterRequestFixture) waitInLane(ack []byte) (opening []byte, request []byte) {
	self.t.Helper()
	opening, request = self.fillLane()
	self.unpark()
	synctest.Wait()
	if !self.offerNative(ack)[0] {
		self.t.Fatal("the lane has no place behind the first acknowledgement")
	}
	synctest.Wait()
	if len(self.route) != 2 {
		self.t.Fatalf("%d packets left, want 2: the acknowledgement doesn't wait", len(self.route))
	}
	return opening, request
}

// Two of a refused group say the same number, and the app has read in between. The exit
// hears the later one, also when the first said that there is no room.
func TestNativeRefusedAckGroupLeavesWithTheLaterWindow(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, window := range []uint16{0, 1024} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeAckAfterRequestFixture(t)
			opening, request := f.fillLane()
			later := groupDispositionControlPacket(107, 9000, 4096, tcpFlagAck)
			f.requireRefused(groupDispositionControlPacket(107, 9000, window, tcpFlagAck), later)
			f.unpark()
			f.requireReceived(opening, request, later)
		})
	}
}

// The lane has taken the acknowledgement and refuses its one repeat. Data with the same
// number says the first again, not the repeat, which still leaves.
func TestNativeRefusedRepeatOutlivesData(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNativeAckAfterRequestFixture(t)
		ack := groupDispositionControlPacket(107, 18000, 4096, tcpFlagAck)
		f.waitInLane(ack)
		f.requireRefused(ack)
		if !f.offerNative(groupRecoveryPacket(107, 18000, 4096, tcpFlagAck|tcpFlagPsh, []byte("more")))[0] {
			t.Fatal("the lane refused the data")
		}
		count := 0
		for _, packet := range f.received() {
			if bytes.Equal(packet, ack) {
				count++
			}
		}
		if count != 2 {
			t.Fatalf("the exit received the acknowledgement %d times, want 2", count)
		}
	})
}

// Eight busy connections have one acknowledgement kept each when a new connection's
// first packet is refused. It leaves before them, and they leave in their order.
func TestNativeRefusedSynLeavesBeforeTheKeptAcks(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newFirstSynPressureFixture(t, 1, 51877)
		parent := f.harness.multiClient
		updates := map[Ip4Path]*multiClientChannelUpdate{}
		parent.sendClientPathForTest = func(path *IpPath, _ flowPin, callback func(*multiClientChannelUpdate, *multiClientChannel)) {
			callback(updates[path.ToIp4Path()], f.base.selected)
		}
		want := [][]byte{f.acks[0], f.syn}
		for index := range 8 {
			path := *f.path
			path.SourcePort = 45000 + index
			update := newMultiClientChannelUpdate(parent.ctx, &path)
			update.receivedInbound.Store(true)
			update.client.Store(f.base.selected)
			updates[path.ToIp4Path()] = update
			parent.stateLock.Lock()
			parent.ip4PathUpdates[path.ToIp4Path()] = update
			parent.stateLock.Unlock()
			packet := reraceTcpPacket(&path, tcpFlagAck, 107, 9000, nil)
			want = append(want, packet)
			original := MessagePoolCopy(packet)
			f.base.witnesses = append(f.base.witnesses, MessagePoolShareReadOnly(original))
			if synRetryControlOffer(t, f.harness, original) {
				t.Fatal("the full lane took an acknowledgement")
			}
		}
		parent.sendClientPathForTest = nil
		if f.offer(t) {
			t.Fatal("the full lane took the new connection's first packet")
		}
		f.base.unpark()
		received := (&nativeAckAfterRequestFixture{groupDispositionQueueFixture: f.base}).received()
		if len(received) != len(want) {
			t.Fatalf("the exit received %d packets, want %d", len(received), len(want))
		}
		for index, packet := range want {
			if !bytes.Equal(received[index], packet) {
				t.Fatalf("packet %d at the exit isn't the one that comes next", index)
			}
		}
	})
}

// The flows' ledger counts one kept acknowledgement of a connection, whatever number
// of them the lane refused, until it has left or its connection or the client ends.
func TestNativeKeptAckCountsInTheFlowsLedger(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, end := range []func(f *nativeAckAfterRequestFixture){
		func(f *nativeAckAfterRequestFixture) {
			f.unpark()
			f.received()
		},
		func(f *nativeAckAfterRequestFixture) {
			f.parent.stateLock.Lock()
			delete(f.parent.ip4PathUpdates, f.update.ipPath.ToIp4Path())
			f.parent.stateLock.Unlock()
			f.parent.notifyFlowReaper()
		},
		func(f *nativeAckAfterRequestFixture) { f.parent.cancel() },
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeAckAfterRequestFixture(t)
			synctest.Wait()
			budget := NewTransferMemoryBudget(1024 * 1024)
			f.parent.settings.FlowMemoryBudget = budget
			f.fillLane()
			before := budget.HeldByteCount()
			for _, ack := range []uint32{9000, 18000} {
				packet := groupDispositionControlPacket(107, ack, 4096, tcpFlagAck)
				want := before + nativeAckRetryByteCount(len(packet))
				f.requireRefused(packet)
				// two while the reaper still offers the first
				if kept, held := f.keptCount(), budget.HeldByteCount(); kept != 1 || held != want {
					t.Fatalf("the ledger holds %d bytes with %d kept acknowledgements, want %d with one", held, kept, want)
				}
			}
			end(f)
			synctest.Wait()
			if held := budget.HeldByteCount(); held != before {
				t.Fatalf("the ledger holds %d bytes after the kept acknowledgement, want %d", held, before)
			}
		})
	}
}

// The lane that the connection's packets take to the exit.
func (self *nativeDuplicateAckFixture) lane() *SendSequence {
	self.t.Helper()
	self.sender.sendBuffer.mutex.Lock()
	defer self.sender.sendBuffer.mutex.Unlock()
	for id, sequence := range self.sender.sendBuffer.sendSequences {
		if id.Destination == self.receiver.ClientId() {
			return sequence
		}
	}
	self.t.Fatal("the connection has no lane")
	return nil
}

// Takes every free place of the lane, as other connections do. Returns them on call.
func (self *nativeDuplicateAckFixture) fillLane(sequence *SendSequence) (release func()) {
	self.t.Helper()
	taken := 0
	for {
		acquired, closed, _ := sequence.protocolAdmission.tryAcquire(sendSchedulingKey{}, false)
		if closed {
			self.t.Fatal("the lane is closed")
		}
		if !acquired {
			break
		}
		taken++
	}
	self.laneFull.Store(true)
	return func() {
		self.laneFull.Store(false)
		for range taken {
			sequence.protocolAdmission.release(sendSchedulingKey{})
		}
	}
}

// With the real exit: an app with a small window has received all it allowed, and the
// lane refuses its last acknowledgements, one or two together. The app has nothing more
// to say. The download goes on once the lane has room, before any timer of the exit.
func TestNativeFullWindowOpensAfterRefusedAcks(t *testing.T) {
	assertMessagePoolOwnership(t)
	const windowByteCount = 8 // two of the fixture's segments
	for _, ackCount := range []uint32{1, 2} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeDuplicateAckFixtureWithWindow(t, false, windowByteCount)
			defer f.close()
			f.consumer.stateLock.Lock()
			base := f.consumer.next
			f.consumer.stateLock.Unlock()
			var writer sync.WaitGroup
			writer.Go(func() { f.origin.Write(make([]byte, 8*windowByteCount)) })
			requireReceived := func(want uint32) {
				synctest.Wait()
				f.consumer.stateLock.Lock()
				defer f.consumer.stateLock.Unlock()
				if count := f.consumer.next - base; count != want {
					t.Fatalf("group of %d: the app received %d bytes, want %d", ackCount, count, want)
				}
			}
			requireReceived(windowByteCount)
			release := f.fillLane(f.lane())
			packets := [][]byte{}
			for later := ackCount; 0 < later; later-- {
				ack := base + windowByteCount - 4*(later-1)
				packets = append(packets, MessagePoolCopy(groupRecoveryPacket(f.initial+1, ack, windowByteCount, tcpFlagAck, nil)))
			}
			if count := f.parent.SendNativePacketBatch(SourceId(f.sender.ClientId()), protocol.ProvideMode_Network, packets, 0); count != 0 {
				t.Fatalf("the full lane took %d acknowledgements", count)
			}
			requireReceived(windowByteCount)
			roomTime := time.Now()
			release()
			requireReceived(2 * windowByteCount)
			if wait := time.Since(roomTime); wait != 0 {
				t.Fatalf("group of %d: the download went on after %v", ackCount, wait)
			}
			f.origin.Close()
			writer.Wait()
		})
	}
}

// With the real exit: the app has received the answer's first piece, a packet after it
// is lost, and the lane refuses the acknowledgement and its three repeats. They leave
// together, in one message or in two, and the exit sends the lost packet again at
// once and once, before any timer.
func TestNativeKeptRepeatsReachTheExitsFastRecovery(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, maxFrames := range []int{8, 2} {
		synctest.Test(t, func(t *testing.T) {
			f := newNativeDuplicateAckFixture(t, true)
			defer f.close()
			lane := f.lane()
			chunk := &lane.sendBufferSettings.ChunkSettings
			chunk.SharedMaxFrames, chunk.PureTcpAckMaxFrames = maxFrames, maxFrames
			chunk.H1KnownMaxFrames, chunk.H1UnknownMaxFrames = maxFrames, maxFrames
			f.consumer.stateLock.Lock()
			f.consumer.base += 4
			ack := f.consumer.base
			f.consumer.stateLock.Unlock()
			for _, piece := range []string{"abcd", "efghijklmnopqrst"} {
				if _, err := f.origin.Write([]byte(piece)); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
			}
			release := f.fillLane(lane)
			firstMessage, before := lane.nextSequenceNumber, time.Now()
			accepted := make([]bool, 1)
			for range 4 {
				f.parent.SendNativePacketBatchWithResults(SourceId(f.sender.ClientId()), protocol.ProvideMode_Network,
					[][]byte{groupRecoveryPacket(f.initial+1, ack, f.window, tcpFlagAck, nil)}, 0, accepted)
				if accepted[0] {
					t.Fatal("the full lane took an acknowledgement")
				}
			}
			release()
			synctest.Wait()
			sequence := f.providerSequence.Load()
			state := func() (attempts int, retained ByteCount, replays int, received string) {
				sequence.mutex.Lock()
				attempts, retained = sequence.returnAttempts, sequence.returnByteCount
				sequence.mutex.Unlock()
				f.consumer.stateLock.Lock()
				defer f.consumer.stateLock.Unlock()
				return attempts, retained, f.consumer.replays, f.consumer.received
			}
			messages := lane.nextSequenceNumber - firstMessage
			if attempts, _, replays, received := state(); attempts != 1 || replays != 1 || received != "abcdefghijklmnopqrst" || !time.Now().Equal(before) {
				t.Fatalf("group of %d: %d messages, the exit sent the lost packet again %d times in %d attempts, the app has %q",
					maxFrames, messages, replays, attempts, received)
			}
			if want := uint64(max(1, 4/maxFrames)); messages != want {
				t.Fatalf("the four left in %d messages, want %d", messages, want)
			}
			if !f.offer(groupRecoveryPacket(f.initial+1, ack+16, f.window, tcpFlagAck, nil)) {
				t.Fatal("the lane refused the acknowledgement of the whole answer")
			}
			synctest.Wait()
			if _, retained, replays, _ := state(); retained != 0 || replays != 1 {
				t.Fatalf("the exit keeps %d bytes and sent the lost packet again %d times", retained, replays)
			}
		})
	}
}
