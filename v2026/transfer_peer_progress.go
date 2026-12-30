package connect

// transfer_peer_progress.go -- what a window client's send-ack lifetime knows
// about its peer's progress.
//
// The send-ack lifetime (SendBufferSettings.AckTimeout) ends a sequence whose
// head has not advanced, which ends the channel and resets every tcp flow on
// the exit. It reads a missing acknowledgement as a peer, or a path to it, that
// is gone. On a very slow, lossy downlink that reading is wrong: the peer's own
// traffic to the device queues ahead of its acknowledgements of the device's
// sends. At 0.5 Mbit/s with 8% bursty loss a provider's download put about a
// minute of data in the edge's queues toward the phone, its acknowledgements
// of the window's sends waited behind it, and the window's sequence closed on
// the 30 s lifetime 50-70 s into every very-poor run while the provider had
// received every one of those sends and the phone kept receiving and
// acknowledging the download (cellular-1210 §4.4).
//
// So a window client's lifetime also counts from the last arrival of any frame
// from the peer: its traffic, its acknowledgements of any sequence (a
// selective one for a later item while one item's copies are lost), and its
// resends. The peer is there and the path from it delivers. A resend of an item
// already delivered counts too: the peer resends what it has not yet seen
// acknowledged, and on a queued downlink its resends wait ahead of the
// acknowledgements just like its new items. Once a download ends, its resends
// can fill the queue for another half minute before the acknowledgements
// behind them arrive.
//
// One frame does not count: the peer's report that it cannot open what this
// client sealed (EncryptedControlUnknownWrapNack). It shows no delivery: the
// sends it answers arrived, and no acknowledgement of them is on its way. An
// exchange that recovers the session arrives as frames that count.
//
// A peer that is gone sends nothing more. Once the queue toward the device has
// drained, nothing arrives, and the lifetime ends the full or short bound after
// the last arrival (Client.exitTimerDeadline). A peer that keeps resending
// because it never hears the device's acknowledgements stops at its own ack
// lifetime. The multi client's no-send-ack verdict counts from the same
// arrivals (multiClientChannel.exitArrivedAt). A client whose owner gives no
// link evidence (a provider's, a server's, a bare fixture's) keeps its
// lifetime on its own acknowledgements, as before, and stamps nothing.

import (
	"slices"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Whether this client's send-ack lifetimes follow its peers' progress: a
// window client, whose owner gives link evidence.
func (self *Client) followsPeerProgress() bool {
	return self != nil && self.settings != nil && self.settings.linkEvidence != nil
}

// Whether a Pack carries nothing but the peer's report that it cannot open
// what this client sealed.
func unknownWrapReport(pack *protocol.Pack) bool {
	return 0 < len(pack.GetFrames()) && !slices.ContainsFunc(pack.Frames, func(frame *protocol.Frame) bool {
		if frame.GetMessageType() != protocol.MessageType_TransferEncryptedControl {
			return true
		}
		ec := &protocol.EncryptedControl{}
		return ProtoUnmarshal(frame.MessageBytes, ec) != nil ||
			ec.ControlType != protocol.EncryptedControlType_EncryptedControlUnknownWrapNack
	})
}

// Whether a grouped acknowledgement answers no message for the first time: an answer
// returns the message's tag. One may tell of a delivery whose first answer was lost. That
// advances the head, and the lifetime counts from that by itself.
func namesNoArrival(ack *protocol.Ack) bool {
	return ack != nil && ack.Held != nil && ack.Tag == nil
}

// Records that a frame from peer arrived. Runs on the receive pump; a stamp is
// rewritten at most once per uplinkStampCoarseness. A client that does not
// follow peer progress stamps nothing.
func (self *Client) notePeerArrival(peer Id) {
	self.notePeerArrivalAt(peer, time.Now())
}

func (self *Client) notePeerArrivalAt(peer Id, now time.Time) {
	if !self.followsPeerProgress() {
		return
	}
	value, ok := self.peerArrivals.Load(peer)
	if !ok {
		value, _ = self.peerArrivals.LoadOrStore(peer, &atomic.Int64{})
	}
	arrivalTime := value.(*atomic.Int64)
	arrivedAt := monotonicTime(arrivalTime.Load())
	if !arrivedAt.IsZero() && now.Sub(arrivedAt.time()) < uplinkStampCoarseness {
		return
	}
	arrivalTime.Store(int64(monotonicTimeOf(now)))
}

// When a frame from peer last arrived, at most uplinkStampCoarseness older
// than the truth, for a lifetime to count from: neither a step of the wall clock
// nor the host's sleep counts. Zero for a client that does not follow peer
// progress or has heard nothing from peer.
func (self *Client) peerArrivedAt(peer Id) time.Time {
	if !self.followsPeerProgress() {
		return time.Time{}
	}
	value, ok := self.peerArrivals.Load(peer)
	if !ok {
		return time.Time{}
	}
	return monotonicTime(value.(*atomic.Int64).Load()).time()
}
