package connect

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Window honesty: the stall-reason diagnosis and the outcome deadline.
//
// The defect this file exists for (2026-08-11 forensics, both testers): a
// connect window with zero Added providers rendered climbing yellow dots
// FOREVER. Every evaluation failure was logged at V(1)/V(2) — invisible in the
// field, where glog's level is pinned to 0 — terminal states are deleted from
// the monitor map, and nothing anywhere owned the question "is this attempt
// going to succeed". The capture hole that CAUSED those failures is closed on
// its own track (egress-bound resolution); this file is the honesty layer that
// makes any future stall visible and bounded:
//
//  1. every evaluation-failure transition logs one default-level line
//     (count-suppressed on the logThrottle pattern, like the egress-dial
//     evidence lines);
//  2. the monitor's WindowExpandEvent carries a machine-readable stall reason
//     derived from the dominant recent failure class, so the app can say WHY
//     the window is yellow instead of only that it is;
//  3. a window that has Added nothing by WindowOutcomeDeadline gets ONE
//     automatic silent rebuild — the programmatic form of the manual
//     disconnect+reconnect that reliably recovered in the field — and a window
//     that has still Added nothing WindowOutcomeRebuildDeadline after that is
//     declared failed, terminally, with the reason. No infinite yellow, ever.
//
// The failed state is terminal for the UI, not for the machinery: enumeration
// and expansion keep running, and a provider that lands afterwards clears the
// state (noteClientAdded). The user's Retry rebuilds the whole session.

// The stall reasons surfaced through WindowExpandEvent.Reason (and from there
// through the sdk's WindowStatus). Machine-readable: the app switches on these
// exact strings, and the checkpoint test greps them.
const (
	WindowStallEvaluating            = "evaluating"
	WindowStallPlatformUnreachable   = "platform-unreachable"
	WindowStallProvidersUnresponsive = "providers-unresponsive"
	WindowStallRateLimited           = "rate-limited"
	WindowStallAuthFailing           = "auth-failing"
	// platform-unreachable while the device's clock is measured wrong
	// (MultiClientSettings.PlatformClock, PlatformClockSkew.Wrong): the app
	// asks the user to set the clock right, not to pick a connection region.
	// A clock wrong by more than PlatformClockSettings.MaxOffset leaves every
	// contract judged on it; a clock wrong by less still fails the checks that
	// stay on the device clock (the extender records, the platform's
	// post-quantum certificates, other apps' TLS), and is the first thing to
	// fix whatever else is wrong.
	WindowStallDeviceClockWrong = "device-clock-wrong"
)

// Whether a stall reason says the platform cannot be reached: by the network,
// or for the device's clock. Both turn only after
// MultiClientSettings.WindowPlatformUnreachableHold.
func windowStallUnreachable(reason string) bool {
	return reason == WindowStallPlatformUnreachable || reason == WindowStallDeviceClockWrong
}

// windowFailureClass buckets one evaluation failure for the dominance count.
type windowFailureClass int

const (
	// the platform api did not answer (enumerate/create-args timeouts)
	windowFailurePlatform windowFailureClass = iota
	// a provider did not answer (channel create, evaluation ping)
	windowFailureProvider
	// the platform said slow down
	windowFailureRateLimit
	// the platform rejected our credentials
	windowFailureAuth

	windowFailureClassCount
)

func (self windowFailureClass) reason() string {
	switch self {
	case windowFailurePlatform:
		return WindowStallPlatformUnreachable
	case windowFailureRateLimit:
		return WindowStallRateLimited
	case windowFailureAuth:
		return WindowStallAuthFailing
	default:
		return WindowStallProvidersUnresponsive
	}
}

// stallReasonRank orders reasons for tie-breaks and for the merged monitor's
// pick across windows: the sharper the diagnosis, the higher the rank.
// platform-unreachable outranks everything because it names the root cause the
// other classes are usually downstream of. Across windows it is the exception:
// the merged monitor takes it only when every trying window says it
// (MergedMultiClientMonitor.WindowExpandEvent), never by rank.
func stallReasonRank(reason string) int {
	switch reason {
	case WindowStallDeviceClockWrong:
		return 5
	case WindowStallPlatformUnreachable:
		return 4
	case WindowStallAuthFailing:
		return 3
	case WindowStallRateLimited:
		return 2
	case WindowStallProvidersUnresponsive:
		return 1
	default:
		return 0
	}
}

// classifyWindowFailure refines a call-site fallback class by sniffing the
// error text for the two classes only the message can reveal. String matching
// over error text is crude but honest to what the generator hands back: the
// platform api errors arrive as formatted strings, not typed values.
func classifyWindowFailure(err error, fallback windowFailureClass) windowFailureClass {
	if err == nil {
		return fallback
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "rate limit") ||
		strings.Contains(message, "too many requests") ||
		strings.Contains(message, "429"):
		return windowFailureRateLimit
	case strings.Contains(message, "auth") ||
		strings.Contains(message, "unauthorized") ||
		strings.Contains(message, "forbidden") ||
		strings.Contains(message, "401") ||
		strings.Contains(message, "403"):
		return windowFailureAuth
	}
	return fallback
}

// suppressedSuffix renders the "(N suppressed)" tail the throttled lines
// share with the existing "[t]auth error" and "[egress]dial" lines.
func suppressedSuffix(suppressed int64) string {
	if suppressed <= 0 {
		return ""
	}
	return " (" + strconv.FormatInt(suppressed, 10) + " suppressed)"
}

// windowFailureRecorder counts recent evaluation failures per class, at most
// MultiClientSettings.WindowFailureClassMaxCount of each, over the last
// MultiClientSettings.WindowFailureHorizon; the window passes both in. What
// the lists hold is counted in the window's ledger until the window closes
// (ip_remote_multi_client_window_records.go). Its own small lock, never held
// while logging or dispatching.
type windowFailureRecorder struct {
	lock  sync.Mutex
	times [windowFailureClassCount][]time.Time
	// the capacity each class's list was given when it last grew: a trim at
	// its front keeps the backing array until an append outgrows it
	allocatedCounts [windowFailureClassCount]int
	memory          windowRecordMemory
}

// Records a failure of class at now, keeping the newest maxCount of the
// class; non-positive keeps none.
func (self *windowFailureRecorder) record(class windowFailureClass, now time.Time, maxCount int) {
	if self == nil || class < 0 || windowFailureClassCount <= class {
		// a bare fixture window has no recorder; a diagnosis must never panic
		return
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	times := self.times[class]
	times, self.allocatedCounts[class] = appendWindowRecordTime(times, self.allocatedCounts[class], now)
	maxCount = max(0, maxCount)
	if maxCount < len(times) {
		times = times[len(times)-maxCount:]
	}
	self.times[class] = times
	self.settleMemoryWithLock()
}

// Drops a class's list once it holds no failure, which gives its backing
// array back, and counts what the lists hold in the window's ledger.
//
// called with lock
func (self *windowFailureRecorder) settleMemoryWithLock() {
	byteCount := ByteCount(0)
	for class := range self.times {
		if len(self.times[class]) == 0 {
			self.times[class] = nil
			self.allocatedCounts[class] = 0
		}
		byteCount += windowRecordSliceByteCount(self.allocatedCounts[class], timeByteCount)
	}
	self.memory.settleWithLock(byteCount)
}

// Gives back what the lists count in the window's ledger, for the window's
// close; the recorder counts nothing after.
func (self *windowFailureRecorder) endMemory() {
	if self == nil {
		return
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	self.memory.endWithLock()
}

// Counts the failures of each class over the horizon before now, and drops
// the older ones. A non-positive horizon counts none and drops them all.
func (self *windowFailureRecorder) counts(now time.Time, horizon time.Duration) [windowFailureClassCount]int {
	var counts [windowFailureClassCount]int
	if self == nil {
		return counts
	}
	horizonStart := now.Add(-horizon)
	self.lock.Lock()
	defer self.lock.Unlock()
	for class := range self.times {
		times := self.times[class]
		if horizon <= 0 {
			times = nil
		}
		i := 0
		for ; i < len(times) && times[i].Before(horizonStart); i += 1 {
		}
		times = times[i:]
		self.times[class] = times
		counts[class] = len(times)
	}
	self.settleMemoryWithLock()
	return counts
}

// Forgets the recorded failures of one class and returns whether there were
// any. The platform answering (a listing, a mint, an installed client)
// ends what its earlier failures said: without this one timeout kept the
// diagnosis platform-unreachable for the whole horizon after the platform had
// answered again.
func (self *windowFailureRecorder) clear(class windowFailureClass) bool {
	if self == nil || class < 0 || windowFailureClassCount <= class {
		return false
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	cleared := 0 < len(self.times[class])
	self.times[class] = nil
	self.settleMemoryWithLock()
	return cleared
}

// deriveStallReason picks the dominant recent failure class; ties break to the
// sharper diagnosis (stallReasonRank). No failures at all is plain evaluating.
func deriveStallReason(counts [windowFailureClassCount]int) string {
	reason := WindowStallEvaluating
	best := 0
	for class, count := range counts {
		if count <= 0 {
			continue
		}
		classReason := windowFailureClass(class).reason()
		if best < count || (best == count && stallReasonRank(reason) < stallReasonRank(classReason)) {
			best = count
			reason = classReason
		}
	}
	return reason
}

// --- the window integration -------------------------------------------------

// windowName renders the window type for the [rel] grammar.
func (self *multiClientWindow) windowName() string {
	if self.windowType == WindowTypeLimited {
		return "limited"
	}
	if name := self.windowType.RankMode(); name != "" {
		return name
	}
	return "auto"
}

// evalEpochContext is the context evaluation channels are built under. Between
// rebuilds it is simply a child of the window ctx, so nothing changes for a
// window that never rebuilds; a rebuild cancels the current epoch, which
// fails every in-flight evaluation candidate fast (their pings error out and
// take the ordinary fail() cleanup) so the fresh pass dials fresh sockets NOW
// instead of waiting out 15s timeouts on the old ones.
func (self *multiClientWindow) evalEpochContext() context.Context {
	self.outcomeLock.Lock()
	defer self.outcomeLock.Unlock()
	if self.evalEpochCtx == nil {
		// a bare fixture window: fall back to the window ctx, the pre-change
		// behavior
		return self.ctx
	}
	return self.evalEpochCtx
}

// A pass publishes this only after accepting a candidate. Its immutable
// deadline and identity prevent a late release from clearing a successor.
type multiClientEvaluationOwner struct {
	deadline time.Time
}

// Captures the epoch and its candidate ownership atomically with a watchdog
// rebuild. No callback or network operation runs under the outcome lock.
func (self *multiClientWindow) beginOutcomeEvaluation(owner *multiClientEvaluationOwner) context.Context {
	self.outcomeLock.Lock()
	defer self.outcomeLock.Unlock()
	self.outcomeEvaluationOwner = owner
	if self.evalEpochCtx == nil {
		return self.ctx
	}
	return self.evalEpochCtx
}

// Terminal pass cleanup releases only its own protection after joining pings.
func (self *multiClientWindow) releaseOutcomeEvaluation(owner *multiClientEvaluationOwner) {
	self.outcomeLock.Lock()
	defer self.outcomeLock.Unlock()
	if self.outcomeEvaluationOwner == owner {
		self.outcomeEvaluationOwner = nil
	}
}

// Empty windows retain the configured rescue time. An accepted candidate may
// finish inside one phase envelope from the epoch's original arm time; later
// passes cannot keep extending that cap. Must be called with outcomeLock.
func (self *multiClientWindow) outcomeEvaluationDeadlineWithLock(configured time.Duration) time.Duration {
	if configured <= 0 || self.outcomeEvaluationOwner == nil || self.outcomeArmTime.IsZero() {
		return configured
	}
	phaseBudget := max(time.Duration(0), self.settings.WindowExpandTimeout) +
		self.settings.clientSetupTimeout() + max(time.Duration(0), self.settings.PingTimeout)
	protected := min(self.outcomeEvaluationOwner.deadline.Sub(self.outcomeArmTime), max(configured, phaseBudget))
	return max(configured, protected)
}

// armOutcome starts the outcome clock the first time the window actually tries
// to expand. Deliberately not construction time: the speed window can sit
// disabled (target 0) under a fixed-window profile, and a clock armed on a
// window that is not trying would rebuild a window that was never asked to
// form.
func (self *multiClientWindow) armOutcome() {
	self.outcomeLock.Lock()
	defer self.outcomeLock.Unlock()
	if self.outcomeArmTime.IsZero() {
		self.outcomeArmTime = time.Now()
	}
}

// noteClientAdded records that this window has installed a provider, which
// permanently disarms the outcome watchdog (the machinery past first-Added —
// blackhole verdicts, resize, rotation — owns recovery from there) and clears
// a latched failed state: reality improved, the UI must follow.
func (self *multiClientWindow) noteClientAdded(client *multiClientChannel) {
	if client != nil && client.IsDone() {
		// a straggler admitted from a cancelled evaluation epoch: it is already
		// dead and the resize pass will reap it. It must not count as the added
		// provider that disarms the watchdog.
		return
	}
	clearedFailed := false
	func() {
		self.outcomeLock.Lock()
		defer self.outcomeLock.Unlock()
		self.everAdded = true
		clearedFailed = self.outcomeFailed
		self.outcomeFailed = false
	}()
	if clearedFailed {
		self.log.Infof("%s\n", relEvent(
			"window_recovered",
			"window", self.windowName(),
		))
	}
	// the install went through the platform's mint and contract
	self.failures.clear(windowFailurePlatform)
	self.publishStallStatus()
}

// recordEvaluationFailure counts one classified failure and refreshes the
// published reason. Called with no locks held.
// Returns the class it recorded. The caller needs it: a rate limit is the one
// failure whose correct response is to SLOW DOWN, and the verdict used to be
// computed here, filed for the stall label, and thrown away — so the retry
// cadence for "the platform is refusing you for asking too often" was the same
// 1s as for any other error. See WindowRateLimitBackoffMin.
func (self *multiClientWindow) recordEvaluationFailure(fallback windowFailureClass, err error) windowFailureClass {
	class := classifyWindowFailure(err, fallback)
	self.failures.record(class, time.Now(), self.windowFailureClassMaxCount())
	self.publishStallStatus()
	return class
}

// windowRetryDelay converts a recorded failure into how long the expander
// should wait before asking again.
//
// A rate limit doubles from WindowRateLimitBackoffMin toward
// WindowRateLimitBackoffMax per CONSECUTIVE rate limit. Every other failure
// (a deadline, an exhausted pool, a 503, an auth refusal) doubles the same way
// from WindowEnumerateErrorTimeout toward WindowErrorBackoffMax on its own
// streak. Both take uniform jitter across [delay/2, delay). The counters are
// shared by every expander in the window. A successful mint resets both
// (windowRetryReset); a listing the platform answered resets only the error
// streak (windowListingRetryReset). So a one-off failure costs one short wait,
// a sustained dependency outage is not re-asked every second by every window,
// and a refused mint is not re-asked after every listing.
func (self *multiClientWindow) windowRetryDelay(class windowFailureClass) time.Duration {
	if class != windowFailureRateLimit {
		max := self.settings.WindowErrorBackoffMax
		if max <= 0 {
			// legacy settings literal: the flat cadence
			return self.settings.WindowEnumerateErrorTimeout
		}
		return self.windowBackoff(&self.errorStreak, self.settings.WindowEnumerateErrorTimeout, max)
	}
	min := self.settings.WindowRateLimitBackoffMin
	if min <= 0 {
		min = self.settings.WindowEnumerateErrorTimeout
	}
	return self.windowBackoff(&self.rateLimitStreak, min, self.settings.WindowRateLimitBackoffMax)
}

// Doubles from min toward max per consecutive count on `streak`, jittered.
func (self *multiClientWindow) windowBackoff(streak *atomic.Uint64, min time.Duration, max time.Duration) time.Duration {
	if min <= 0 {
		// a zero floor (test fixtures) retries at once without doubling
		return 0
	}
	if max < min {
		max = min
	}
	// Bounded shift: consecutive counts climb without limit during a long
	// outage, and 1<<64 is not a delay.
	n := streak.Add(1) - 1
	delay := min
	for i := uint64(0); i < n && delay < max; i++ {
		delay *= 2
	}
	if delay > max {
		delay = max
	}
	// Jitter DOWNWARD only, so the cap is a real ceiling: dozens of expanders
	// that failed in the same instant must not retry in lockstep.
	return self.retryJitter(delay)
}

// windowRetryReset clears both failure streaks after a mint that succeeded.
// Without this the window would stay in a long backoff after the platform
// recovered.
func (self *multiClientWindow) windowRetryReset() {
	self.rateLimitStreak.Store(0)
	self.errorStreak.Store(0)
	self.notePlatformAnswered()
}

// Clears the error streak after a listing the platform answered. The
// rate-limit streak is kept: an answered listing says nothing about the mint
// admission refusing this window, and resetting it here restarted the mint
// backoff at every expansion round (2026-10-22: about 464 refused hosted mints
// a second). Only a mint that succeeds ends it (windowRetryReset).
func (self *multiClientWindow) windowListingRetryReset() {
	self.errorStreak.Store(0)
	self.notePlatformAnswered()
}

// Ends the platform failures' part in the diagnosis: the platform just
// answered, so it is not unreachable. The reason is published
// again only when there was something to forget. Called with no locks held.
func (self *multiClientWindow) notePlatformAnswered() {
	if self.failures.clear(windowFailurePlatform) && self.monitor != nil {
		self.publishStallStatus()
	}
}

// networkChangeNotify is the channel that ends a retry wait when the host's
// network path changes. Fetch it before the platform call whose failure is
// waited out, so a change that lands during the call still ends the wait. nil
// (a bare fixture without the monitor) never fires.
func (self *multiClientWindow) networkChangeNotify() <-chan struct{} {
	if self.networkChangeMonitor == nil {
		return nil
	}
	return self.networkChangeMonitor.NotifyChannel()
}

// waitWindowRetry waits out windowRetryDelay for a failure of `class` and
// returns false when ctx ends first. A network change (networkChanged, from
// networkChangeNotify) ends the wait early unless the failure was a rate
// limit: a rate limit is the platform's answer, not the path's, so it is
// always waited out.
func (self *multiClientWindow) waitWindowRetry(
	ctx context.Context,
	class windowFailureClass,
	networkChanged <-chan struct{},
) bool {
	if class == windowFailureRateLimit {
		networkChanged = nil
	}
	select {
	case <-ctx.Done():
		return false
	case <-networkChanged:
		return true
	case <-time.After(self.windowRetryDelay(class)):
		return true
	}
}

// notifyNetworkChanged starts the window's error backoff over and ends every
// wait on it (waitWindowRetry): failures recorded while the path was
// changing, or gone, say nothing about the platform over the new one, and
// without this the first round on a working path can wait out a backoff of up
// to WindowErrorBackoffMax grown during the outage. The rate-limit streak is
// the platform's own and is kept. The resize loop is woken too, so a window
// short of exits re-evaluates on the new path now. Mirrors the transport
// layer's noteBackendNetworkChanged.
func (self *multiClientWindow) notifyNetworkChanged() {
	self.errorStreak.Store(0)
	// a discovery window's expansion backoff grew on the old path too
	self.clearDiscoveryExpandRetry()
	// as were the passes without an answer
	// (ip_remote_multi_client_unanswered_listing.go)
	self.unansweredListing.noteNetworkChanged()
	// and the providers it found failing failed on the old path, but for a
	// verdict whose failure already outlived an earlier change
	// (ip_remote_multi_client_cooloff.go)
	self.clearCooloffForNetworkChange()
	if self.networkChangeMonitor != nil {
		self.networkChangeMonitor.NotifyAll()
	}
	self.resizeMonitor.NotifyAll()
}

// stallReason derives the current diagnosis.
//
// The cheap platform-unreachable detector runs first: installed clients whose
// transports are ALL down is the live form of "verdicts held with no matching
// transport restored" (detectBlackhole's hold), and it outranks the failure
// counts because every other failure class is downstream of a dead platform
// transport.
func (self *multiClientWindow) stallReason() string {
	clients := self.unorderedClients()
	if 0 < len(clients) {
		anyTransport := false
		for _, client := range clients {
			if client.hasActiveTransport() {
				anyTransport = true
				break
			}
		}
		if !anyTransport {
			return self.clockStallReason(WindowStallPlatformUnreachable)
		}
	}
	return self.clockStallReason(deriveStallReason(self.failureCounts(time.Now())))
}

// The window's evaluation failures of each class over its horizon before now
// (windowFailureHorizon).
func (self *multiClientWindow) failureCounts(now time.Time) [windowFailureClassCount]int {
	return self.failures.counts(now, self.windowFailureHorizon())
}

// The most failures of each class the window keeps for its diagnosis
// (MultiClientSettings.WindowFailureClassMaxCount). A bare window with no
// settings keeps none.
func (self *multiClientWindow) windowFailureClassMaxCount() int {
	if self.settings == nil {
		return 0
	}
	return self.settings.WindowFailureClassMaxCount
}

// How far back the window's diagnosis counts its failures
// (MultiClientSettings.WindowFailureHorizon). A bare window with no settings
// counts none.
func (self *multiClientWindow) windowFailureHorizon() time.Duration {
	if self.settings == nil {
		return 0
	}
	return self.settings.WindowFailureHorizon
}

// A platform-unreachable diagnosis on a device whose clock is measured wrong
// names the clock (WindowStallDeviceClockWrong).
func (self *multiClientWindow) clockStallReason(reason string) string {
	if reason == WindowStallPlatformUnreachable && self.settings != nil && self.settings.PlatformClock.Skew().Wrong {
		return WindowStallDeviceClockWrong
	}
	return reason
}

// publishStallStatus pushes the current reason (and the failed latch) to the
// monitor, which dispatches to listeners only on change. The transition is
// logged here — once per change, never per pass — so the field capture carries
// the diagnosis timeline.
//
// A turn to platform-unreachable is held back for
// MultiClientSettings.WindowPlatformUnreachableHold: until the diagnosis has
// stayed there that long, the reason published before it stays. Every app
// offers its "Can't reach URnetwork" prompt when the published reason turns to
// platform-unreachable (sdk CantReachOnStall), and stallReason's transport
// detector reads it the moment a connect server restart drops the window's
// transports, which come back seconds later; the prompt fired on every such
// drop (2026-11-13). While the diagnosis is platform-unreachable, held or
// published, a watch re-reads it every WindowPlatformUnreachablePollTimeout
// (watchPlatformUnreachable), so a transport that came back ends the episode
// and a later drop starts a new hold.
func (self *multiClientWindow) publishStallStatus() {
	reason := self.stallReason()
	now := time.Now()
	var hold time.Duration
	if self.settings != nil {
		hold = self.settings.WindowPlatformUnreachableHold
	}
	var failed bool
	held := false
	startWatch := false
	func() {
		self.outcomeLock.Lock()
		defer self.outcomeLock.Unlock()
		failed = self.outcomeFailed
		if !windowStallUnreachable(reason) || hold <= 0 {
			self.platformUnreachableSince = time.Time{}
			return
		}
		if self.platformUnreachableSince.IsZero() {
			self.platformUnreachableSince = now
		}
		held = now.Sub(self.platformUnreachableSince) < hold
		if !self.platformUnreachableWatch && self.ctx != nil && 0 < self.settings.WindowPlatformUnreachablePollTimeout {
			self.platformUnreachableWatch = true
			startWatch = true
		}
	}()
	if startWatch {
		go HandleError(self.watchPlatformUnreachable)
	}
	if held {
		// the turn waits out the hold: what was published before stays
		reason = self.monitor.WindowExpandEvent().Reason
		if reason == "" {
			reason = WindowStallEvaluating
		}
	}
	if self.monitor.SetStallStatus(reason, failed) {
		self.log.Infof("%s\n", relEvent(
			"window_stall",
			"window", self.windowName(),
			"reason", reason,
			"failed", failed,
		))
	}
}

// Re-reads a platform-unreachable diagnosis every
// WindowPlatformUnreachablePollTimeout until the episode ends or the window
// does. Nothing else publishes on a timer once the window has installed a
// provider (watchOutcome stops there), so without it a held turn would wait
// for the next failure to land, and a transport that came back would leave
// the published reason platform-unreachable until then. One per window at a
// time: publishStallStatus starts it under outcomeLock, and it gives the slot
// back in the same critical section that sees the episode over.
func (self *multiClientWindow) watchPlatformUnreachable() {
	release := func() bool {
		self.outcomeLock.Lock()
		defer self.outcomeLock.Unlock()
		if self.ctx.Err() == nil && !self.platformUnreachableSince.IsZero() {
			return false
		}
		self.platformUnreachableWatch = false
		return true
	}
	for {
		select {
		case <-self.ctx.Done():
			release()
			return
		case <-time.After(self.settings.WindowPlatformUnreachablePollTimeout):
		}
		self.publishStallStatus()
		if release() {
			return
		}
	}
}

// windowOutcomeArms reports whether a window of the type ever arms its outcome
// clock. The limited window does not: the clock exists for the user's
// connection, which the normal windows carry, and a location with no tcp
// provider leaves the limited window empty by design. Its clock never armed,
// a watchOutcome would only poll, never publish a stall status, rebuild or
// fail (windowOutcomeAction decides nothing unarmed, and only watchOutcome's
// own rebuild re-arms), so the limited window gets none.
func windowOutcomeArms(windowType WindowType) bool {
	return windowType != WindowTypeLimited
}

// outcomeAction is what one watchdog pass decided.
type outcomeAction int

const (
	outcomeNone outcomeAction = iota
	outcomeRebuild
	outcomeFail
)

// windowOutcomeAction is the deadline state machine, pure so the transitions
// are pinned by tests without clocks or goroutines. `elapsed` is measured from
// the arm time, which the rebuild resets — so both deadlines measure their own
// span. A window that has Added, or is already failed, or was never armed,
// decides nothing.
func windowOutcomeAction(
	elapsed time.Duration,
	deadline time.Duration,
	rebuildDeadline time.Duration,
	armed bool,
	added bool,
	rebuilt bool,
	failed bool,
) outcomeAction {
	if deadline <= 0 || !armed || added || failed {
		return outcomeNone
	}
	if !rebuilt {
		if deadline <= elapsed {
			return outcomeRebuild
		}
		return outcomeNone
	}
	if 0 < rebuildDeadline && rebuildDeadline <= elapsed {
		return outcomeFail
	}
	return outcomeNone
}

// outcomeWatchPollTimeout is how often one enabled pass looks: a fraction of
// the deadline so the transition lands on roughly its own timescale, floored
// against a busy loop and capped at 1s so the reason line tracks within a
// second (the sendStallPollTimeout convention).
func outcomeWatchPollTimeout(deadline time.Duration, resizeTimeout time.Duration) time.Duration {
	if deadline <= 0 {
		// disabled idles at the resize cadence rather than exiting, so
		// enabling at runtime from the developer menu is picked up without a
		// reconnect
		return resizeTimeout
	}
	return min(max(deadline/8, 100*time.Millisecond), time.Second)
}

// watchOutcome is the outcome deadline: zero Added WindowOutcomeDeadline after
// the window first tries to expand triggers one silent rebuild; zero Added
// WindowOutcomeRebuildDeadline after that latches the failed state. Not wired
// to `cancel` — like the heartbeat and the prober, a watchdog that exists to
// describe and rescue the window must never be able to tear down the tunnel.
// Only accepted candidates may defer either transition inside one finite
// phase envelope from the epoch arm time; repeated passes cannot slide it.
//
// The first installed provider disarms the watchdog for the window's life
// (`everAdded` is never cleared), so the watcher ends there instead of
// polling a window it can no longer act on. One timer is armed for the loop's
// life and re-armed for each poll.
func (self *multiClientWindow) watchOutcome() {
	var pollTimer *time.Timer
	defer func() {
		if pollTimer != nil {
			pollTimer.Stop()
		}
	}()
	for {
		deadline := self.reliabilitySettings().WindowOutcomeDeadline
		rebuildDeadline := self.reliabilitySettings().WindowOutcomeRebuildDeadline

		pollTimeout := outcomeWatchPollTimeout(deadline, self.settings.WindowResizeTimeout)
		if pollTimer == nil {
			pollTimer = time.NewTimer(pollTimeout)
		} else {
			pollTimer.Reset(pollTimeout)
		}
		select {
		case <-self.ctx.Done():
			return
		case <-pollTimer.C:
		}
		if self.outcomeDisarmed() {
			return
		}
		if deadline <= 0 {
			continue
		}

		var armTime time.Time
		var rebuilt bool
		var failed bool
		var added bool
		func() {
			self.outcomeLock.Lock()
			defer self.outcomeLock.Unlock()
			armTime = self.outcomeArmTime
			rebuilt = self.outcomeRebuilt
			failed = self.outcomeFailed
			added = self.everAdded
			deadline = self.outcomeEvaluationDeadlineWithLock(deadline)
			rebuildDeadline = self.outcomeEvaluationDeadlineWithLock(rebuildDeadline)
		}()

		if !armTime.IsZero() && !added {
			// keep the published reason fresh while the window is empty: the
			// transport-down detector and the horizon trim both move without a
			// failure event to trigger a push
			self.publishStallStatus()
		}

		elapsed := time.Since(armTime)
		switch windowOutcomeAction(elapsed, deadline, rebuildDeadline, !armTime.IsZero(), added, rebuilt, failed) {
		case outcomeRebuild:
			self.rebuildWindow(elapsed)
		case outcomeFail:
			self.failOutcome(elapsed)
		}
	}
}

// outcomeDisarmed reports that a provider was installed, which disarms the
// outcome watchdog for the window's life.
func (self *multiClientWindow) outcomeDisarmed() bool {
	self.outcomeLock.Lock()
	defer self.outcomeLock.Unlock()
	return self.everAdded
}

// rebuildWindow is the one automatic rescue: the programmatic form of the
// manual disconnect+reconnect that reliably un-stuck the field sessions —
// scoped to the window ONLY, never the tunnel. It cancels the evaluation
// epoch (failing every in-flight candidate fast, so fresh dials happen now),
// cancels any installed-but-dead clients, and kicks enumerate + resize for an
// immediate fresh pass. Silent from the UI's point of view: the status stays
// yellow, the dots reset, no failure is surfaced yet.
func (self *multiClientWindow) rebuildWindow(elapsed time.Duration) {
	reason := self.stallReason()
	configuredDeadline := self.reliabilitySettings().WindowOutcomeDeadline

	var cancelEpoch context.CancelFunc
	aborted := false
	func() {
		self.outcomeLock.Lock()
		defer self.outcomeLock.Unlock()
		// REVALIDATE under the lock: the watchdog read `added` in its own
		// critical section and decided out here, so a provider can land in
		// the gap. Cancelling the epoch then would kill the client that just
		// proved the window works — and, because that Add permanently disarms
		// the watchdog, a still-hostile network would be back to unbounded
		// yellow with the failed latch unreachable. The Add already stood the
		// watchdog down; this rescue has nothing left to rescue.
		if self.everAdded {
			aborted = true
			return
		}
		// A candidate can be accepted after the watchdog's snapshot. Recheck
		// its finite phase ownership before canceling the captured epoch.
		if deadline := self.outcomeEvaluationDeadlineWithLock(configuredDeadline); configuredDeadline < deadline && time.Since(self.outcomeArmTime) < deadline {
			aborted = true
			return
		}
		cancelEpoch = self.evalEpochCancel
		epochCtx, epochCancel := context.WithCancel(self.ctx)
		self.evalEpochCtx = epochCtx
		self.evalEpochCancel = epochCancel
		self.outcomeEvaluationOwner = nil
		self.outcomeRebuilt = true
		self.outcomeArmTime = time.Now()
	}()
	if aborted {
		return
	}
	loggerOrDefault(self.log).Infof("%s\n", relEvent(
		"window_rebuild",
		"window", self.windowName(),
		"reason", reason,
		"after", elapsed,
	))
	if cancelEpoch != nil {
		cancelEpoch()
	}
	// the rebuild is the programmatic form of a reconnect, and a reconnect
	// starts with no cool-off (ip_remote_multi_client_cooloff.go)
	self.clearCooloff("rebuild")

	// zero Added means no installed clients by construction; cancel any
	// straggler so the resize pass reaps it through the ordinary WindowStats
	// error branch rather than counting it toward the window size
	for _, client := range self.unorderedClients() {
		client.Cancel()
	}

	if self.generatorMonitor != nil {
		self.generatorMonitor.NotifyAll()
	}
	if self.resizeMonitor != nil {
		self.resizeMonitor.NotifyAll()
	}
}

// failOutcome latches the terminal failed state and publishes it with the
// reason. Terminal for the UI — the app renders a failure state with a Retry —
// while the machinery keeps running underneath: a provider that lands later
// clears the latch (noteClientAdded).
func (self *multiClientWindow) failOutcome(elapsed time.Duration) {
	reason := self.stallReason()
	configuredDeadline := self.reliabilitySettings().WindowOutcomeRebuildDeadline
	aborted := false
	func() {
		self.outcomeLock.Lock()
		defer self.outcomeLock.Unlock()
		// same revalidation as rebuildWindow: a provider that landed after
		// the watchdog's decision has already cleared/disarmed this latch,
		// and setting it now would declare failed a window that just
		// installed a provider — with nothing left to clear the lie, because
		// noteClientAdded (the only other clearer) already ran.
		if self.everAdded {
			aborted = true
			return
		}
		if deadline := self.outcomeEvaluationDeadlineWithLock(configuredDeadline); configuredDeadline < deadline && time.Since(self.outcomeArmTime) < deadline {
			aborted = true
			return
		}
		self.outcomeFailed = true
	}()
	if aborted {
		return
	}
	loggerOrDefault(self.log).Infof("%s\n", relEvent(
		"window_failed",
		"window", self.windowName(),
		"reason", reason,
		"after", elapsed,
	))
	if self.monitor != nil {
		// the latch is published with the reason the hold allows
		// (publishStallStatus), as every other publish is
		self.publishStallStatus()
	}
}
