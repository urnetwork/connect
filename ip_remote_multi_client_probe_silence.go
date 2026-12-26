package connect

// ip_remote_multi_client_probe_silence.go -- when a probe pass without an
// answer says something about the exit it asked.
//
// Consecutive passes without any answer warn an exit out of placement, and the
// window makes another one in its place (ReliabilitySettings.
// ProbeSilenceWarnStreak). But a pass also goes unanswered when its questions
// never left the device or the answers had no way back to it, and then it does
// so for every exit at once. That is the common state of a host that just woke:
// the apps ask every exit at a wake (ProbeAllExits), while the carriers it
// slept on are dead or being re-dialed. Counted against the exits, a few such
// wakes warned the whole window, which then replaced exits that nothing was
// wrong with, and kept warning them after the link was back until a later pass
// reached them.
//
// So a silent pass counts only when the exit's own carrier delivered for the
// whole of it: it was reading when the first question went out, and has read
// again since, in one run (transfer_route_carrier_receive.go). The platform's
// heartbeats are reads, so an idle tunnel shows this too, and a carrier that
// comes back during a pass does not. Any other silent pass records nothing,
// neither silence nor life, and the next pass asks again.
//
// An exit that is gone while the link works is warned as before: a pass with
// names to resolve lasts two ProbeTimeouts, longer than the 5 s between two
// heartbeats, so it always holds a read. A pass with none to resolve lasts one,
// shorter than that, so a few of those hold no read and record nothing, which
// puts the warning off by a pass.

import (
	"time"
)

// Whether a pass that asked this exit from askedSince until now, and got no
// answer, is evidence about the exit rather than about the device's own link.
// A carrier that records no reads cannot say; there the return traffic of any
// exit since askedSince does. A channel without a client, as a bare fixture is,
// has no carrier to ask and counts every silence. Lock-free.
func (self *multiClientChannel) probeSilenceIsEvidence(askedSince time.Time, now time.Time) bool {
	if self.client == nil {
		return true
	}
	routeManager := self.client.RouteManager()
	if routeManager == nil {
		return true
	}
	receivedAt := routeManager.carrierReceivedTime.Load()
	if !receivedAt.IsZero() && 0 < routeManager.carrierReceiveRunBreak {
		receiving, receivingSince := routeManager.carrierReceiving(now)
		return receiving && !askedSince.Before(receivingSince) && askedSince.Before(receivedAt.time())
	}
	carrierUpSince := routeManager.CarrierUpSince()
	return !carrierUpSince.IsZero() && !askedSince.Before(carrierUpSince) &&
		self.uplinkLastIngressFunc != nil && askedSince.Before(self.uplinkLastIngressFunc().time())
}
