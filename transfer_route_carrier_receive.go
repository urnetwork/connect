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
//
// A carrier that read before and then reads nothing for longer than the break
// is silent: a fade, or a carrier NAT rebind the device never reports, has
// black-holed it while it stays registered. The exit timers hold while it is
// silent and count from the end of the silence, and the multi client re-dials
// it (MultiClientSettings.CarrierSilenceTimeout), so the dead connection is
// replaced before any exit is judged on it.
//
// How long a carrier has read nothing counts the host's sleep (hostElapsed): a
// connection the host slept on may be gone, so it is silent at the wake until it
// reads again. It does not follow the wall clock back: a carrier that died
// before the clock was set back goes silent on time. The times returned for the
// exit timers to count from are time.Now readings as those timers' own are, so
// they compare in the order they were taken, and no sleep counts against an
// exit.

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
	self.noteCarrierReceiveAt(time.Now())
}

func (self *RouteManager) noteCarrierReceiveAt(now time.Time) {
	receivedAt := self.carrierReceivedTime.Load()
	if !receivedAt.IsZero() && receivedAt.elapsed(now) < uplinkStampCoarseness {
		return
	}
	if receivedAt.IsZero() || self.carrierReceiveRunBreak < receivedAt.elapsed(now) {
		self.carrierReceivingSinceTime.Store(now)
	}
	self.carrierReceivedTime.Store(now)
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
	receivedAt := self.carrierReceivedTime.Load()
	if carrierUpSince.IsZero() || receivedAt.IsZero() {
		return false, time.Time{}
	}
	if receivedAt.time().Before(carrierUpSince) || self.carrierReceiveRunBreak < receivedAt.elapsed(now) {
		return false, time.Time{}
	}
	receivingSince = self.carrierReceivingSinceTime.Load().time()
	if receivingSince.Before(carrierUpSince) {
		receivingSince = carrierUpSince
	}
	return true, receivingSince
}

// Whether the carrier has gone silent at now: it has read from the platform
// before, and nothing, not even a heartbeat, for longer than
// carrierReceiveRunBreak since its last read or since it came up, whichever is
// later. silentSince is that later time, the carrier's last sign of life. A
// carrier that never read, as one whose transport records no reads, is never
// silent: it gives no evidence either way. Lock-free.
func (self *RouteManager) carrierSilent(now time.Time) (silent bool, silentSince hostTime) {
	if self == nil || self.carrierReceiveRunBreak <= 0 {
		return false, hostTime{}
	}
	carrierUpSince := self.carrierUpSinceTime.Load()
	silentSince = self.carrierReceivedTime.Load()
	if carrierUpSince.IsZero() || silentSince.IsZero() {
		return false, hostTime{}
	}
	if silentSince.time().Before(carrierUpSince.time()) {
		silentSince = carrierUpSince
	}
	if silentSince.elapsed(now) <= self.carrierReceiveRunBreak {
		return false, hostTime{}
	}
	return true, silentSince
}
