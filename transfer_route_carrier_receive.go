package connect

// transfer_route_carrier_receive.go -- what a client's carrier reads, as
// evidence that the device's own link delivers.
//
// A window client's exit timers take their short bounds only while the
// device's link delivers (transfer_link_evidence.go). The tunnel's return
// traffic shows that only while some exit sends to the device: with one exit,
// as a Fixed IP window has, or on an idle tunnel, a provider that is gone left
// nothing to read, and it kept its exit for the full bound. The platform
// transport's readers record every read here, the platform's heartbeats
// included (they follow the transport's pings, every 5 s), so a carrier that
// reads shows the link delivers whatever the exits send.
//
// A carrier's reads form runs: a gap longer than carrierReceiveRunBreak ends
// one, and the next read starts another. A carrier that came up again starts
// over (CarrierUpSince).

import (
	"time"
)

// Records that a carrier read something from the platform. Called by the
// platform transport's readers on every read; the stamp is rewritten at most
// once per uplinkStampCoarseness. Safe on a nil route manager and from any
// goroutine.
func (self *RouteManager) noteCarrierReceive() {
	if self == nil {
		return
	}
	nowNanos := time.Now().UnixNano()
	lastNanos := self.carrierReceivedNanos.Load()
	if 0 < lastNanos && nowNanos-lastNanos < int64(uplinkStampCoarseness) {
		return
	}
	if lastNanos == 0 || int64(self.carrierReceiveRunBreak) < nowNanos-lastNanos {
		self.carrierReceivingSinceNanos.Store(nowNanos)
	}
	self.carrierReceivedNanos.Store(nowNanos)
}

// The carrier's reads at now: whether it reads within carrierReceiveRunBreak,
// and since when its run of reads has lasted. Reads before the carrier last
// came up (CarrierUpSince) belong to a carrier that is gone. Not receiving
// while no carrier is up, no carrier has read since it came up, or the route
// manager keeps no runs. Lock-free.
func (self *RouteManager) carrierReceiving(now time.Time) (receiving bool, receivingSince time.Time) {
	if self == nil || self.carrierReceiveRunBreak <= 0 {
		return false, time.Time{}
	}
	carrierUpSince := self.CarrierUpSince()
	receivedNanos := self.carrierReceivedNanos.Load()
	if carrierUpSince.IsZero() || receivedNanos == 0 {
		return false, time.Time{}
	}
	receivedAt := time.Unix(0, receivedNanos)
	if receivedAt.Before(carrierUpSince) || self.carrierReceiveRunBreak < now.Sub(receivedAt) {
		return false, time.Time{}
	}
	receivingSince = time.Unix(0, self.carrierReceivingSinceNanos.Load())
	if receivingSince.Before(carrierUpSince) {
		receivingSince = carrierUpSince
	}
	return true, receivingSince
}
