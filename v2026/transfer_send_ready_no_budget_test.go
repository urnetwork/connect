// Requests right behind an acknowledgement under a root cut, as an app sends its
// first one when the connect is answered. SYNs and bare acknowledgements hold no
// bytes of the budget, so nothing of theirs keeps a next message back.
package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// Offers a bare acknowledgement of a flow, which holds no bytes of the budget.
func (self *laneShareFixture) acknowledge(exit int, flow int) bool {
	return self.offerGroup(exit, flow, 0, 1, 0)
}

// The acknowledgement of the connect is on its way, for a round trip. The
// request behind it was refused at once, or taken and dropped: the sequence
// waited for an acknowledgement that frees no memory. The app sent the request
// again only after its own timeout. It now passes, a small one and an upload's.
func TestPacketGroupPassesARootCutBehindAnAcknowledgement(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const packetCount = 8
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(packetCount))
		limit := self.cutToWhatStays()
		_, sequence := self.open(0)
		arrived := self.countArrivals()
		want := int64(0)
		for i := range 4 {
			payloadByteCount, count := 120, 1
			if i%2 == 1 {
				payloadByteCount, count = 1240, packetCount
			}
			if !self.acknowledge(0, i) {
				t.Fatalf("premise: acknowledgement %d was refused", i)
			}
			synctest.Wait()
			if inFlight, _ := sequence.resendQueue.QueueSize(); inFlight != 1 || self.root.UsedByteCount() != limit {
				t.Fatalf("premise: %d messages are in flight and %d bytes are held, want one that holds none of %d", inFlight, self.root.UsedByteCount(), limit)
			}
			if !self.offerGroup(0, i, payloadByteCount, count, 0) {
				t.Fatalf("request %d was refused behind the acknowledgement", i)
			}
			self.carry()
			want += int64(1 + count)
			if got := arrived.Load(); got != want {
				t.Fatalf("%d of %d packets arrived", got, want)
			}
		}
		self.requireNoShare()
	})
}

// As many acknowledgements as the sequence may have on their way are in flight,
// and another one waits in its queue, as beside a download. The one that waits
// needs no memory, and neither closes the door for a request nor takes its
// place.
func TestPacketGroupPassesARootCutBesideAcknowledgementsThatWait(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(1), func(phone bool, settings *ClientSettings) {
			if phone {
				settings.SendBufferSettings.SequenceBufferSize = 1
			}
		})
		self.cutToWhatStays()
		arrived := self.countArrivals()
		self.fillAcknowledgements()
		if !self.offerGroup(0, 2, 120, 1, 0) {
			t.Fatal("the request was refused beside an acknowledgement that waits")
		}
		self.carry()
		if got := arrived.Load(); got != 3 {
			t.Fatalf("%d of 3 packets arrived", got)
		}
		self.requireNoShare()
	})
}

// Has one acknowledgement in flight and one wait for its turn, on a sequence
// with one place.
func (self *laneShareFixture) fillAcknowledgements() {
	self.t.Helper()
	_, sequence := self.open(0)
	for i := range 2 {
		if !self.acknowledge(0, i) {
			self.t.Fatalf("premise: acknowledgement %d was refused", i)
		}
		synctest.Wait()
	}
	if inFlight, _ := sequence.resendQueue.QueueSize(); inFlight != 1 {
		self.t.Fatalf("premise: %d acknowledgements are in flight, want one and one that waits", inFlight)
	}
}

// The same for a packet outside a group, and for a sender that waits: it had to
// wait for the acknowledgement of the acknowledgement.
func TestReadyOfferPassesARootCutBesideAcknowledgementsThatWait(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(1), func(phone bool, settings *ClientSettings) {
			if phone {
				settings.SendBufferSettings.SequenceBufferSize = 1
			}
		})
		self.cutToWhatStays()
		_, sequence := self.open(0)
		for _, timeout := range []time.Duration{0, time.Second} {
			self.fillAcknowledgements()
			start := time.Now()
			packet := ipOosTcpPacketSequence(self.path(41002), tcpFlagAck, 1, make([]byte, 120))
			if !self.send(0, [][]byte{packet}, func(error) {}, timeout, scheduleIpFlow(self.path(41002))) || time.Since(start) != 0 {
				t.Fatalf("a sender that waits %v did not pass at once", timeout)
			}
			synctest.Wait()
			if inFlight, _ := sequence.resendQueue.QueueSize(); inFlight != 2 {
				t.Fatalf("a sender that waits %v: %d messages are in flight, want the request as well", timeout, inFlight)
			}
			self.carry()
		}
		self.requireNoShare()
	})
}
