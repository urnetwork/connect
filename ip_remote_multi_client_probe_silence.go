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
// So a silent pass counts only when the device's link delivered while the
// questions were out:
//   - the exit's carrier was up for all of that time, and
//   - after the first question something arrived: a read on that carrier, the
//     platform's heartbeats included, which arrive on an idle tunnel too
//     (transfer_route_carrier_receive.go), or return traffic from any exit.
// Any other silent pass records nothing, neither silence nor life, and the
// next pass asks again. An exit that is gone while the link works is warned as
// before.

import (
	"time"
)

// Whether a pass that asked this exit from askedSince until now, and got no
// answer, is evidence about the exit rather than about the device's own link.
// A channel without a client, as a bare fixture is, has no carrier to ask and
// counts every silence. Lock-free.
func (self *multiClientChannel) probeSilenceIsEvidence(askedSince time.Time) bool {
	if self.client == nil {
		return true
	}
	routeManager := self.client.RouteManager()
	if routeManager == nil {
		return true
	}
	carrierUpSince := routeManager.CarrierUpSince()
	if carrierUpSince.IsZero() || askedSince.Before(carrierUpSince) {
		return false
	}
	if askedSince.Before(routeManager.carrierReceivedTime.Load().time()) {
		return true
	}
	return self.uplinkLastIngressFunc != nil && askedSince.Before(self.uplinkLastIngressFunc().time())
}
