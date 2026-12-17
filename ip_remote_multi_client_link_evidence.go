package connect

// ip_remote_multi_client_link_evidence.go -- the evidence about the device's
// own link that the multi client gives the exit timers of its window clients
// (transfer_link_evidence.go).
//
// It is the evidence the channels' verdicts already rest on, read rather than
// judged: the uplink gate's rebase point, which the end of a stale epoch, a
// network change (NotifyNetworkChanged) and a resume from a scheduler pause
// move; the pause's recovery window; and the ingress stamp, which says
// whether, and since when, the tunnel receives return traffic. The exit
// timers read it from transfer workers that hold locks of their own, so it
// takes only the leaf uplinkStateLock and never the parent's or a channel's
// lock, and changes nothing.
//
// A tunnel-wide silence on registered routes is not held here: past the
// platform transport's ReadTimeout the channel's no-send-ack verdict
// (BlackholeTimeout) ends the exit whatever the transfer timers do, as the
// carrier's own read deadline does, and short of it the full bounds outlast
// the silence. The timers hold for the silence the device can name: its own
// carrier down, which the client adds (exitTimerDeadline), and a pause.

import (
	"time"
)

// How long the tunnel may go without return traffic and still read as warm:
// UplinkStalenessGate, else the ack freshness interval, as windowWarmAt.
func uplinkFreshnessBar(reliabilitySettings *ReliabilitySettings) time.Duration {
	if freshness := reliabilitySettings.UplinkStalenessGate; 0 < freshness {
		return freshness
	}
	return blackholeAckFreshnessInterval
}

// The device's link at now, for the exit timers of every window client:
//   - silent while a scheduler pause's recovery window is open: the host was
//     just suspended, and its transports re-register and their first return
//     packets land;
//   - fresh since the last rebase of the uplink gate: the end of a stale
//     epoch, a network change or a resume;
//   - warm while the tunnel received return traffic within the freshness
//     bar, since the first arrival after the last longer break
//     (uplinkWarmSinceNanos);
//   - stale while the uplink gate holds a stale epoch, up to its hold cap
//     (UplinkStalenessMaxHold), as the gate itself reads it.
//
// Safe for concurrent use.
func (self *RemoteUserNatMultiClient) linkEvidence(now time.Time) linkEvidence {
	reliabilitySettings := self.reliabilitySettings()
	evidence := linkEvidence{
		warm: windowWarmAt(self.uplinkLastIngress(), now, reliabilitySettings),
	}
	if warmSinceNanos := self.uplinkWarmSinceNanos.Load(); evidence.warm && warmSinceNanos != 0 {
		evidence.warmSince = time.Unix(0, warmSinceNanos)
	}
	maxHold := reliabilitySettings.UplinkStalenessMaxHold
	self.uplinkStateLock.Lock()
	defer self.uplinkStateLock.Unlock()
	evidence.silent = !self.schedulerPauseHoldUntil.IsZero() && now.Before(self.schedulerPauseHoldUntil)
	evidence.freshSince = self.uplinkFreshSince
	evidence.stale = !self.uplinkStaleSince.IsZero() && !evidence.warm &&
		(maxHold <= 0 || now.Sub(self.uplinkStaleSince) < maxHold)
	return evidence
}
