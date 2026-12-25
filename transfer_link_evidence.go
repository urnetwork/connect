package connect

// transfer_link_evidence.go -- what a window client's exit timers know about
// the device's own link.
//
// Two transfer timers end a window client's exit. The send-ack lifetime
// (SendBufferSettings.AckTimeout) closes a sequence whose head has not
// advanced, and the receive gap timeout (ReceiveBufferSettings.GapTimeout)
// closes a sequence whose return stream holds a hole. Either ends the
// channel, which resets every tcp flow on the exit and rebuilds the window.
// On wall time they cannot tell a provider that is gone from an outage of the
// device's own: a handover's re-dial at a 1.5 s round trip takes 6-9 s, and a
// fade or a carrier NAT rebind the device never reports black-holes a carrier
// that stays registered. On the app windows' former 12 s lifetime such an
// outage ended the channel 12-22 s in.
//
// The owner of a window client, the multi client, gives the timers its
// evidence about the device's link (linkEvidence): a network change, a
// scheduler pause, the end of a tunnel-wide silence the uplink gate held, and
// whether, and since when, the tunnel has received return traffic without a
// break longer than the uplink freshness bar. The client adds its own carrier:
// while its route set is empty nothing it sends can leave, a carrier that
// comes back starts a fresh epoch, and a carrier that reads from the platform,
// its heartbeats included, shows the link delivers even with one exit or an
// idle tunnel (transfer_route_carrier_receive.go). With that evidence an exit
// timer (exitTimerDeadline):
//
//   - never ends an exit while the link is silent, its own carrier down or
//     black-holed while registered (it read before and now reads nothing, not
//     even the platform's heartbeats); it is judged again a short bound later;
//   - counts from no earlier than the end of the last silence, so time the
//     link spent silent, between networks or re-dialing, is not counted
//     against the exit;
//   - ends an exit at its short bound (SendBufferSettings.WarmAckTimeout,
//     ReceiveBufferSettings.WarmGapTimeout) only while the link is warm, and
//     counts that bound from no earlier than the start of the warm run: the
//     link delivers, from other exits or the platform's heartbeats, so this
//     exit's silence is its own, and a provider that is gone still leaves
//     fast. Nor does it count the time before the system last had no room for
//     the client's packets, which were lost on the device while its heartbeats
//     went on arriving (transport_send_room.go);
//   - otherwise gives the exit its full timeout, which outlasts a blackout no
//     signal reports, at a 1.5 s round trip and an 8 s resend cap.
//
// A client whose owner gives no evidence (a provider's, a server's, a bare
// fixture's) keeps wall-time timers, exactly as before.

import (
	"time"
)

// What the owner of a window client knows about the device's own link at an
// instant (ClientSettings.linkEvidence).
type linkEvidence struct {
	// Nothing an exit sends can be judged now: the host was just suspended.
	// The client adds its own carrier being down (exitTimerDeadline).
	silent bool
	// When the last silence ended: a network change, a resume, or the end of
	// a tunnel-wide silence; the exit timers count from no earlier. Zero when
	// there has been none.
	freshSince time.Time
	// The tunnel has received return traffic within the uplink freshness bar:
	// the device's link delivers.
	warm bool
	// When the current run of return traffic began: the first arrival after
	// a break longer than the freshness bar. Meaningful while warm.
	warmSince time.Time
	// The uplink gate holds a stale epoch: the whole tunnel silent while two
	// or more exits wait for answers. The exit timers do not hold for it (the
	// channel's no-send-ack verdict bounds such a silence, as the carrier's
	// read deadline does); a window does not judge a candidate's provider on
	// an evaluation it ran (candidateLinkLate).
	stale bool
}

// The owner's evidence about the device's link, read by the exit timers of a
// window client. It must not block and must take no lock the client's own
// workers can hold. Nil, the default, keeps the timers on wall time.
type linkEvidenceFunction = func(now time.Time) linkEvidence

// When an exit timer that started at anchor ends, judged at now (see the file
// comment). timeout is the full bound and warmTimeout the short one; a
// non-positive warmTimeout, or one past timeout, leaves only the full bound.
// Before the short bound has passed it returns that bound without reading any
// evidence, so a timer far from its end costs nothing. Safe on a nil client
// and from any goroutine.
func (self *Client) exitTimerDeadline(
	anchor time.Time,
	timeout time.Duration,
	warmTimeout time.Duration,
	now time.Time,
) time.Time {
	deadline, _ := self.exitTimer(anchor, timeout, warmTimeout, now)
	return deadline
}

// exitTimerDeadline, and which of the two bounds that deadline is, for the
// line that names the timer that fired.
func (self *Client) exitTimer(
	anchor time.Time,
	timeout time.Duration,
	warmTimeout time.Duration,
	now time.Time,
) (time.Time, time.Duration) {
	if self == nil || self.settings == nil || self.settings.linkEvidence == nil || self.routeManager == nil {
		return anchor.Add(timeout), timeout
	}
	shortTimeout := timeout
	if 0 < warmTimeout && warmTimeout < timeout {
		shortTimeout = warmTimeout
	}
	if now.Before(anchor.Add(shortTimeout)) {
		return anchor.Add(shortTimeout), shortTimeout
	}
	evidence := self.settings.linkEvidence(now)
	// the client's own carrier: an empty route set is our silence, and a
	// carrier that came back starts a fresh epoch
	if carrierUpSince := self.routeManager.CarrierUpSince(); carrierUpSince.IsZero() {
		evidence.silent = true
	} else if evidence.freshSince.Before(carrierUpSince) {
		evidence.freshSince = carrierUpSince
	}
	// a carrier that read before and now reads nothing, not even the
	// platform's heartbeats, is black-holed while registered
	if silent, _ := self.routeManager.carrierSilent(now); silent {
		evidence.silent = true
	}
	if evidence.silent {
		return now.Add(shortTimeout), shortTimeout
	}
	// the carrier's own reads, the platform's heartbeats included: the link
	// delivers even with one exit or an idle tunnel, and a run of reads that
	// ended a silence is a fresh epoch
	if receiving, receivingSince := self.routeManager.carrierReceiving(now); receiving {
		if !evidence.warm || receivingSince.Before(evidence.warmSince) {
			evidence.warmSince = receivingSince
		}
		evidence.warm = true
		if evidence.freshSince.Before(receivingSince) {
			evidence.freshSince = receivingSince
		}
	}
	if anchor.Before(evidence.freshSince) {
		anchor = evidence.freshSince
	}
	deadline, fires := anchor.Add(timeout), timeout
	if evidence.warm && shortTimeout < timeout {
		warmAnchor := anchor
		if warmAnchor.Before(evidence.warmSince) {
			warmAnchor = evidence.warmSince
		}
		if refusedAt := self.routeManager.carriersRefusedAt(); warmAnchor.Before(refusedAt) {
			warmAnchor = refusedAt
		}
		if warmDeadline := warmAnchor.Add(shortTimeout); warmDeadline.Before(deadline) {
			deadline, fires = warmDeadline, shortTimeout
		}
	}
	return deadline, fires
}
