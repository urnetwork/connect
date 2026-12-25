package connect

// ip_remote_multi_client_carrier_silence.go -- a window client's carrier that
// goes silent while registered is re-dialed before any exit is judged on it.
//
// A carrier NAT rebind or a fade the device never reports black-holes the
// platform connection while it stays registered. The transport's own read
// deadline (PlatformTransportSettings.ReadTimeout, 30 s) ends it only after
// the exit timers and the channel's verdicts have judged the exit on the
// silence: every build lost its download 16-26 s after a silent rebind, while
// new connections worked again after about 22 s (cellular-1210 §4.2).
//
// The carrier's reads say when it went silent: it read from the platform,
// the heartbeats included, and then nothing for longer than
// MultiClientSettings.CarrierReceiveRunBreak (transfer_route_carrier_receive.go).
// From then the exit timers hold (transfer_link_evidence.go) and the channel's
// health loop holds its verdicts as it does for an empty route set. At
// MultiClientSettings.CarrierSilenceTimeout the window asks its generator for
// a new connection (MultiClientGeneratorCarrierRedial); the API generator
// closes the dead one and dials again at once (PlatformTransport.Kick). Once
// the new connection reads, the exit timers and the verdict clocks count from
// then, the sequences resend what the dead connection lost, and the flows go
// on where they stopped. A carrier that stays silent is re-dialed once per
// silence, and a silence that spans a suspend of the host only once the
// connection has had the time to read again after the wake. A silence past the
// transport-down hold still ends the channel (transportDownExpired).

import (
	"time"
)

// Whether this channel's carrier has gone silent at now, and its last sign of
// life (RouteManager.carrierSilent). Never silent for a channel without a
// client.
func (self *multiClientChannel) carrierSilent(now time.Time) (bool, hostTime) {
	if self.client == nil {
		return false, hostTime{}
	}
	return self.client.RouteManager().carrierSilent(now)
}

// A channel health loop's record of its carrier's silences. The zero value
// watches none.
type carrierSilenceWatch struct {
	// the last sign of life of the silence being watched; zero while the
	// carrier is not silent
	silentSince hostTime
	// the loop pass that first found this silence
	observedAt time.Time
	// whether the generator was asked to re-dial this silence
	redialed bool
	// when the last silence ended (blackholeGates.sendFreshSince)
	endedAt time.Time
}

// Updates watch for the health loop's pass at now and returns whether this
// channel's carrier is silent. Asks the generator, once per silence, to re-dial
// a carrier silent for CarrierSilenceTimeout, counted from no earlier than
// freshSince, the multi client's last resume from a suspend or end of an
// uplink-stale epoch (uplinkGate). The loop must also have watched the silence
// itself for CarrierSilenceTimeout - CarrierReceiveRunBreak: on the first pass
// after the host wakes, a connection that was only asleep has read nothing yet,
// and its silence spans the suspend before the pause detector has rebased
// freshSince to the resume. A resume is not a path change; re-dialing every
// connection on every wake is the churn the scheduler pause detector avoids.
// Called with no lock held.
func (self *multiClientChannel) watchCarrierSilence(now time.Time, freshSince time.Time, watch *carrierSilenceWatch) bool {
	silent, silentSince := self.carrierSilent(now)
	if !silent {
		if !watch.silentSince.IsZero() {
			watch.endedAt = now
		}
		watch.silentSince = hostTime{}
		watch.redialed = false
		return false
	}
	if silentSince != watch.silentSince {
		if !watch.silentSince.IsZero() {
			// the last silence ended between two passes, and this one
			// started at its last read
			watch.endedAt = silentSince.time()
		}
		watch.silentSince = silentSince
		watch.observedAt = now
		watch.redialed = false
	}
	timeout := self.settings.CarrierSilenceTimeout
	if watch.redialed || timeout <= 0 || self.carrierRedial == nil {
		return true
	}
	silence := silentSince.elapsed(now)
	countedSilence := silence
	if silentSince.time().Before(freshSince) {
		countedSilence = hostElapsed(freshSince, now)
	}
	watchTimeout := timeout - self.settings.CarrierReceiveRunBreak
	if countedSilence < timeout || now.Sub(watch.observedAt) < watchTimeout {
		return true
	}
	watch.redialed = true
	redialed := self.carrierRedial.RedialClientCarrier(self.client)
	self.log.Infof("%s\n", relEvent(
		"carrier",
		"exit", self.ClientId(),
		"state", "silent",
		"silence", silence,
		"redial", redialed,
	))
	return true
}
