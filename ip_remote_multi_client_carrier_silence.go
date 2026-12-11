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
// silence; an empty route set past the transport-down hold still ends the
// channel (transportDownExpired).

import (
	"time"
)

// Whether this channel's carrier has gone silent at now, and its last sign of
// life (RouteManager.carrierSilent). Never silent for a channel without a
// client.
func (self *multiClientChannel) carrierSilent(now time.Time) (bool, time.Time) {
	if self.client == nil {
		return false, time.Time{}
	}
	return self.client.RouteManager().carrierSilent(now)
}

// Asks the generator to re-dial this channel's carrier once it has been silent
// since silentSince for CarrierSilenceTimeout, once per silence.
// redialedSilence is the silence this channel last re-dialed, which it returns
// updated. Called by the channel's health loop with no lock held.
func (self *multiClientChannel) redialSilentCarrier(now time.Time, silentSince time.Time, redialedSilence time.Time) time.Time {
	timeout := self.settings.CarrierSilenceTimeout
	if timeout <= 0 || self.carrierRedial == nil || silentSince.Equal(redialedSilence) || now.Sub(silentSince) < timeout {
		return redialedSilence
	}
	redialed := self.carrierRedial.RedialClientCarrier(self.client)
	self.log.Infof("%s\n", relEvent(
		"carrier",
		"exit", self.ClientId(),
		"state", "silent",
		"silence", now.Sub(silentSince),
		"redial", redialed,
	))
	return silentSince
}
