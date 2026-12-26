// An expansion pass that waited for a provider listing nobody answered.
//
// A device that does not reach the platform yet, in its first seconds on a
// slow network or at the end of an outage, asks for providers and gets no
// answer: the listing fails at its deadline, or is still out when the pass
// that waits for its candidates ends. Such a pass tried no provider and minted
// nothing, so it is no evidence against providers. It deferred the window's
// next expansion all the same, by 5-10 s
// (ip_remote_multi_client_discovery_retry.go), and the enumerator asks nothing
// while the window is deferred. A platform that answered again a second later
// was asked only once that had passed, and the connection waited for it.
//
// A window with no usable exit therefore leaves the expansion backoff alone
// after such a pass. The failed listing's own retry paces it
// (WindowEnumerateErrorTimeout doubling to WindowErrorBackoffMax), and the pass
// waits out its whole acquisition, so passes stay one per WindowExpandTimeout.
//
// At most DiscoveryExpandUnansweredMaxCount passes in a row are excused, until
// the platform answers a listing or the network changes. Past that the
// expansion backoff applies from its start, so windows do not keep asking a
// platform that stays away at the listing's faster pace.
//
// Every failed listing counts as unanswered, also one the platform refused, for
// rate or for the sign-in. A refusal says as little of the providers as no
// answer does, and one for rate keeps its own, longer retry
// (WindowRateLimitBackoffMin doubling to WindowRateLimitBackoffMax).
package connect

import (
	"sync/atomic"
)

// What an expansion pass reads to tell whether it only waited for a listing.
type unansweredListingState struct {
	// the last listing failed, refused or without an answer, or is still out
	unanswered atomic.Bool
	// the listings the platform answered and the mints asked of it
	progressCount atomic.Uint64
	// the passes excused since the platform last answered a listing or the
	// network changed
	excusedPassCount atomic.Int64
}

// A listing is asked of the platform.
func (self *unansweredListingState) noteAsked() {
	self.unanswered.Store(true)
}

// The platform answered a listing, with or without providers.
func (self *unansweredListingState) noteAnswered() {
	self.unanswered.Store(false)
	self.progressCount.Add(1)
	self.excusedPassCount.Store(0)
}

// A mint is asked of the platform for a listed provider.
func (self *unansweredListingState) noteMintAsked() {
	self.progressCount.Add(1)
}

// The failures so far were the old network's.
func (self *unansweredListingState) noteNetworkChanged() {
	self.excusedPassCount.Store(0)
}

// Whether the expansion pass that started at `passCandidateCount` and
// `passProgressCount` built no candidate because no listing was answered while
// it ran, in a window with no usable exit. True counts the pass as excused,
// and the bound's last one is the last for which it is true.
func (self *multiClientWindow) expandPassOnlyUnansweredListing(passCandidateCount uint64, passProgressCount uint64) bool {
	// bare fixture windows carry no settings
	if self.settings == nil {
		return false
	}
	if self.expandCandidateCount.Load() != passCandidateCount {
		return false
	}
	if !self.unansweredListing.unanswered.Load() || self.unansweredListing.progressCount.Load() != passProgressCount {
		return false
	}
	if self.hasUsableExit() {
		return false
	}
	if int64(self.settings.DiscoveryExpandUnansweredMaxCount) < self.unansweredListing.excusedPassCount.Add(1) {
		return false
	}
	if log := loggerOrDefault(self.log); log.V(1).Enabled() {
		log.Infof("%s\n", relEvent(
			"discovery_expand_unanswered_listing",
			"window", self.windowName(),
		))
	}
	return true
}
