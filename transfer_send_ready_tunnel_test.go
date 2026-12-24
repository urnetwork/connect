// The tunnel's own packets, a page's DNS questions, beside the ready offers of
// the apps under a root cut: they may enter a full lane beyond its places
// (transfer_tunnel_packs.go).
package connect

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// How many Packs wait for the sequence beyond its places.
func (self *sendPackAdmission) beyondCountForTest() int {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.beyondCount
}

// A question of the tunnel has entered beyond the places and is not in the queue
// yet, and what held the places was written and acknowledged since. The sequence
// saw no taken place and let an app's packet in as its next message: two came for
// the room of one, and one of them was dropped although it was taken.
func TestReadyOfferIsRefusedWhileATunnelPacketEntersBeyondThePlaces(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(1))
		self.cutToWhatStays()
		arrived := self.countArrivals()
		_, sequence := self.open(0)
		if !sequence.packAdmission.enterBeyond() {
			t.Fatal("premise: the lane is closed")
		}
		sequence.notifyRetainedAdmissionDemand()
		synctest.Wait()
		if self.offerGroup(0, 0, 120, 1, 0) {
			t.Error("an app's packet was let in beside the tunnel's")
		}
		self.carry()
		sequence.packAdmission.leaveBeyond()
		sequence.notifyRetainedAdmissionDemand()
		synctest.Wait()
		before := arrived.Load()
		if !self.offerGroup(0, 1, 120, 1, 0) {
			t.Fatal("the next packet was refused after the tunnel's had left")
		}
		self.carry()
		if got := arrived.Load() - before; got != 1 {
			t.Fatalf("%d of 1 packets arrived", got)
		}
		self.requireNoShare()
	})
}

// While an app's packet is let in as the next message, and while it is written,
// a question of the tunnel is refused at once, as it is at any lane without
// memory: the room beyond the places is for a lane that lacks a place only.
func TestTunnelPacketStaysOutWhileAReadyOfferIsTaken(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		var write atomic.Pointer[func()]
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(1), func(phone bool, settings *ClientSettings) {
			if phone {
				settings.SendBufferSettings.SequenceBufferSize = 1
				settings.SendBufferSettings.beforeGroupRetainForTest = func() {
					if ask := write.Swap(nil); ask != nil {
						(*ask)()
					}
				}
			}
		})
		self.cutToWhatStays()
		arrived := self.countArrivals()
		tunnel := &RemoteUserNatMultiClient{}
		_, sequence := self.open(0)
		asked := 0
		ask := func() {
			asked++
			if self.offerGroupOf(tunnel, 0, 10+asked, 120, 1, 0) {
				t.Errorf("question %d was taken without room for it", asked)
			}
			if count := sequence.packAdmission.beyondCountForTest(); count != 0 || tunnel.tunnelPackBound.count.Load() != 0 {
				t.Errorf("question %d waits beyond the places", asked)
			}
		}
		self.whenLetIn(0, ask)
		write.Store(&ask)
		if !self.offerGroup(0, 0, 120, 1, 0) {
			t.Fatal("premise: the app's packet was refused")
		}
		self.carry()
		if got := arrived.Load(); asked != 2 || got != 1 {
			t.Fatalf("asked %d times, and %d of 1 packets arrived", asked, got)
		}
		self.requireNoShare()
	})
}

// A question entered beyond the places before its sequence saw the cut, behind
// two uploads that find no share. It passes as the next message with a share of
// its own, and gives it back when it is written, like a packet in a place.
func TestTunnelPacketBeyondThePlacesGivesItsShareBack(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const packetCount = 8
		var hold atomic.Bool
		held, goOn := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(goOn) })
		defer release()
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(packetCount), func(phone bool, settings *ClientSettings) {
			if phone {
				settings.SendBufferSettings.SequenceBufferSize = 2
				settings.SendBufferSettings.beforeGroupDequeueForTest = func(*SendSequence) {
					if hold.CompareAndSwap(true, false) {
						close(held)
						<-goOn
					}
				}
			}
		})
		limit := self.cutUnseen()
		arrived := self.countArrivals()
		// large messages of others: one passed the cut, and one waits for it
		var passed, waits nextMessageTurn
		if !self.root.tryReserveNextMessage(kib(200), &passed, nil) || self.root.tryReserveNextMessage(kib(100), &waits, nil) {
			t.Fatal("premise: the second large message has to wait for the first")
		}
		tunnel := &RemoteUserNatMultiClient{}
		_, sequence := self.open(0)
		hold.Store(true)
		for flow := range 2 {
			if !self.offerGroup(0, flow, 1240, packetCount, 0) {
				t.Fatalf("premise: upload %d was refused", flow)
			}
			if flow == 0 {
				<-held
			}
		}
		if !self.offerGroupOf(tunnel, 0, 2, 120, 1, 0) || sequence.packAdmission.beyondCountForTest() != 1 {
			t.Fatal("premise: the question did not enter beyond the places")
		}
		release()
		self.carry()
		if got := arrived.Load(); got != 1 {
			t.Errorf("%d packets arrived, want the question alone", got)
		}
		if count := sequence.packAdmission.beyondCountForTest(); count != 0 || tunnel.tunnelPackBound.count.Load() != 0 {
			t.Error("the question still holds its room beyond the places")
		}
		self.root.endNextMessage(&waits)
		self.root.Release(kib(200))
		self.root.endNextMessage(&passed)
		if used := self.root.UsedByteCount(); used != limit {
			t.Errorf("%d are held after everything was acknowledged, want %d", used, limit)
		}
		self.requireNoShare()
	})
}

// A question is let in as the next message, and memory is back for a moment
// before it is queued: two packets of an app take the places, and the question
// waits beyond them. Its offer ends there as in a place, or its sequence would
// let no other one in.
func TestReadyOfferOfATunnelPacketBeyondThePlacesOpensTheDoor(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		var hold atomic.Bool
		held, goOn := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(goOn) })
		defer release()
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(1), func(phone bool, settings *ClientSettings) {
			if phone {
				// all on one lane, also while memory is back
				settings.SendBufferSettings.LogicalDataLaneCount = 0
				settings.SendBufferSettings.SequenceBufferSize = 2
				settings.SendBufferSettings.beforeGroupDequeueForTest = func(*SendSequence) {
					if hold.CompareAndSwap(true, false) {
						close(held)
						<-goOn
					}
				}
			}
		})
		limit := self.cutToWhatStays()
		_, sequence := self.open(0)
		first := true
		self.whenLetIn(0, func() {
			if !first {
				return
			}
			first = false
			self.root.SetTotalByteCount(mib(4))
			sequence.notifyRetainedAdmissionDemand()
			synctest.Wait()
			hold.Store(true)
			for flow := range 2 {
				if !self.offerGroup(0, flow, 120, 1, 0) {
					t.Fatalf("premise: packet %d of the app found no room", flow)
				}
				if flow == 0 {
					<-held
				}
			}
			self.root.SetTotalByteCount(limit)
		})
		tunnel := &RemoteUserNatMultiClient{}
		if queued := self.offerGroupOf(tunnel, 0, 2, 120, 1, 0); !queued || first || sequence.packAdmission.beyondCountForTest() != 1 {
			t.Fatalf("premise: the question was not let in beyond the places: queued=%t, let in=%t, %d in a place, %d beyond", queued, !first, sequence.packAdmission.count, sequence.packAdmission.beyondCountForTest())
		}
		release()
		self.carry()
		if !self.offerGroup(0, 3, 120, 1, 0) {
			t.Fatal("the door stayed closed after the question's offer")
		}
		self.carry()
		self.requireNoShare()
	})
}
