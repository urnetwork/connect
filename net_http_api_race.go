package connect

// net_http_api_race.go -- the bounds of an api request's race of its routes
// (parallelEvalWithRouteHedge, owner 2026-12-17: every scratch allocation
// bounded and counted, sized from the memory budget the same way on every
// platform).
//
// On a network where no route has delivered, a request raced
// ParallelBlockSize (4) of the strategy's routes at once: the normal route,
// the resilient ones and alt h3. A short api answer was no evidence (a path
// must deliver 64 KiB, net_strategy_score.go), so every request of a tunnel
// start raced four of them, and a GET with no answer after its head start,
// or on a pooled route gone silent, added copies beside. Each attempt held at
// the platform keeps its request, its HTTP/2 stream and the goroutines that
// run it, none of it charged: 32 lookups on a cold network were 128
// attempts at the platform, 3.1 to 3.3 MB and 293 goroutines on the iOS
// settings (TestMemoryBoundScratchControlPeerKeyLookupColdNetworkCopies), and
// as many again once the first answers were back.
//
// An api race (a GET's, or a POST's hello race) now has three bounds, which
// hold the same lookups to 40 attempts, 1.5 to 1.8 MB and 117 goroutines,
// and one attempt a lookup once routes answered:
//   - places: a request is out on at most ApiRaceRouteMaxCount routes at
//     once, within ParallelBlockSize (two at the iOS 32 MiB, four at 64 MiB
//     and above);
//   - copies: every attempt of a request beyond its first holds one of the
//     strategy's copy slots (ApiRaceCopyMaxCount: eight at 32 MiB, sixteen at
//     64 MiB and above) while it runs, a silent-route copy and a last resort
//     included. An attempt that would be a copy and finds no slot is not
//     started, and its request waits on its own attempt and for a slot, so N
//     api requests are out on at most N + ApiRaceCopyMaxCount routes and run
//     no goroutine for an attempt they have not started;
//   - stall replacement: an attempt that has not written its request after
//     ApiRaceStallTimeout gives its place to the next route. One that is not
//     its request's oldest is canceled for it; the oldest is kept, so a slow
//     link keeps one attempt to its end, but in a GET's race it is canceled
//     to move to a route that has answered on the network meanwhile.
//
// And for a GET a route that answered becomes the route its race tries
// first: a complete api answer marks its route answered on the network
// (networkStrategyScores.answerTimes), which makes the route warm for a GET's
// race (ClientStrategy.dialerWarm) without crediting its score. So a network
// stops racing every route for every GET after its first answers, as it did
// only once a carrier had delivered 64 KiB. A failure of the route there, or
// a GET head start it misses while another route answers, ends the mark. A
// GET's race also launches a route that answered since it began before the
// others it has left. No other race reads the mark: a POST proves its route
// with a hello of its own until the route delivers, as before, since the
// hello's proof of the socket and the network is what keeps a POST from
// borrowing another origin's socket or a previous network's reachability
// (net_http_find_providers.go), and a carrier needs a route that delivers.
//
// What a black-holed route costs. A request whose race holds a route that
// drops its dials reaches the next route at once while it has a free place
// and a slot, as before; in a burst that took every slot it reaches it when a
// slot frees, as the requests that hold them get their answers, and a GET at
// the latest ApiRaceStallTimeout (1 s) after its attempt began, when it moves
// to a route that answered. That is the bound a GET on a remembered route already
// has for a route that went dark (GetPreferredRouteHedgeDelay). A race of two
// places whose routes both drop their dials reaches a third after the stall
// timeout, where a block of four raced it at once.
//
// A carrier dial (webSocketOnly) keeps the plain block: the dial ledger
// charges its attempts (net_http_dial_attempt_memory.go), and the h1 spare
// paces them (net_http_dial_spare.go). A strategy without a copy bound
// (ApiRaceCopyMaxCount non-positive, or a bare test strategy) keeps the
// places and no other rule.

import (
	"context"
	"net/http/httptrace"
	"sync/atomic"
	"time"
)

// A strategy's copy slots: a slot is held by sending into the channel and
// given back by receiving from it. Nil, for no bound, when count is not
// positive.
func newApiRaceCopySlots(count int) chan struct{} {
	if count <= 0 {
		return nil
	}
	return make(chan struct{}, count)
}

// One call's race bounds. The call's goroutine owns every field but
// heldCopyCount and its attempts' atomics, which the attempts' goroutines
// write as they end.
type apiRaceBounds struct {
	// the most attempts of the request out at once
	routeMaxCount int
	// the strategy's copy slots, nil for none
	copySlots chan struct{}
	// zero for no stall replacement
	stallTimeout time.Duration
	// the copy slots the call's regular attempts hold. An attempt gives its
	// slot back as it ends, before its result reaches the call, so a launch
	// decided on that result counts it gone.
	heldCopyCount atomic.Int32
	// the call's regular attempts, in launch order, while stall replacement
	// tracks them
	attempts []*apiRaceAttempt
}

// One regular attempt of a race.
type apiRaceAttempt struct {
	startTime time.Time
	cancel    context.CancelFunc
	// it holds a copy slot
	copy bool
	// written: the attempt wrote its request, so its route connected. ended:
	// its goroutine is done with it.
	written atomic.Bool
	ended   atomic.Bool
	// canceled for its place (call goroutine only)
	replaced bool
	// when the attempt, its request's oldest, is looked at again for a move
	// to a route that answered (call goroutine only)
	checkTime time.Time
}

// The bounds of a race on the strategy: an api race's, or a carrier dial's
// (webSocketOnly), which keeps ParallelBlockSize alone.
func newApiRaceBounds(strategy *ClientStrategy, webSocketOnly bool) *apiRaceBounds {
	bounds := &apiRaceBounds{
		routeMaxCount: strategy.settings.ParallelBlockSize,
	}
	if webSocketOnly {
		return bounds
	}
	if routeMaxCount := strategy.settings.ApiRaceRouteMaxCount; 0 < routeMaxCount {
		bounds.routeMaxCount = min(bounds.routeMaxCount, routeMaxCount)
	}
	bounds.copySlots = strategy.apiRaceCopySlots
	if bounds.copySlots != nil {
		bounds.stallTimeout = max(0, strategy.settings.ApiRaceStallTimeout)
	}
	return bounds
}

// Whether the copy and stall rules apply: an api race on a strategy with a
// copy bound.
func (self *apiRaceBounds) active() bool {
	return self.copySlots != nil
}

// Whether the next regular attempt would be a copy: one of the request's
// `out` regular attempts holds its own place. `out` may count attempts that
// ended but have not reached the call, which only makes a launch hold a slot
// it could have done without.
func (self *apiRaceBounds) needsCopy(out int) bool {
	return self.copySlots != nil && int32(out) > self.heldCopyCount.Load()
}

// Takes a copy slot if one is free now.
func (self *apiRaceBounds) tryCopySlot() bool {
	if self.copySlots == nil {
		return true
	}
	select {
	case self.copySlots <- struct{}{}:
		return true
	default:
		return false
	}
}

// Gives a copy slot back.
func (self *apiRaceBounds) releaseCopySlot() {
	if self.copySlots != nil {
		<-self.copySlots
	}
}

// The channel a select takes a copy slot on while `wanted`, nil otherwise.
func (self *apiRaceBounds) copySlotChannel(wanted bool) chan struct{} {
	if !wanted {
		return nil
	}
	return self.copySlots
}

// A regular attempt starting now in ctx, holding a copy slot already taken
// when withCopy, and the context it runs in: one it can be canceled in for
// its place, which learns when its request is written, while stall
// replacement applies.
func (self *apiRaceBounds) newAttempt(ctx context.Context, withCopy bool) (context.Context, *apiRaceAttempt) {
	attempt := &apiRaceAttempt{
		startTime: time.Now(),
		copy:      withCopy,
		cancel:    func() {},
	}
	if withCopy {
		self.heldCopyCount.Add(1)
	}
	if self.stallTimeout <= 0 {
		return ctx, attempt
	}
	attemptCtx, attemptCancel := context.WithCancel(ctx)
	attempt.cancel = attemptCancel
	attemptCtx = httptrace.WithClientTrace(attemptCtx, &httptrace.ClientTrace{
		WroteHeaders: func() { attempt.written.Store(true) },
	})
	self.attempts = append(self.attempts, attempt)
	return attemptCtx, attempt
}

// The attempt's goroutine is done with it: its copy slot goes back. Called
// once, before its result reaches the call.
func (self *apiRaceBounds) endAttempt(attempt *apiRaceAttempt) {
	attempt.ended.Store(true)
	if attempt.copy {
		self.heldCopyCount.Add(-1)
		self.releaseCopySlot()
	}
}

// Drops the attempts that ended, keeping the others in launch order.
func (self *apiRaceBounds) pruneAttempts() {
	live := self.attempts[:0]
	for _, attempt := range self.attempts {
		if !attempt.ended.Load() {
			live = append(live, attempt)
		}
	}
	clear(self.attempts[len(live):])
	self.attempts = live
}

// When an attempt's stall next comes due, zero for none: an attempt that has
// not written its request, at its start and the stall timeout, or for the
// request's oldest at its next look.
func (self *apiRaceBounds) attemptStallTime(attempt *apiRaceAttempt) time.Time {
	stallTime := attempt.startTime.Add(self.stallTimeout)
	if stallTime.Before(attempt.checkTime) {
		return attempt.checkTime
	}
	return stallTime
}

// The next time a stall comes due while `pendingCount` routes are left to
// launch, zero for none.
func (self *apiRaceBounds) nextStallTime(pendingCount int) time.Time {
	if self.stallTimeout <= 0 || pendingCount == 0 {
		return time.Time{}
	}
	self.pruneAttempts()
	var next time.Time
	for _, attempt := range self.attempts {
		if attempt.replaced || attempt.written.Load() {
			continue
		}
		next = earliestTime(next, self.attemptStallTime(attempt))
	}
	return next
}

// Cancels the attempts whose stall came due, for the next routes of the
// `pendingCount` left to take their places: every one that is not the
// request's oldest, and the oldest when the next route left answered on the
// network (`warmLeft`). An oldest attempt left alone is looked at again a
// stall timeout later. Returns how many it canceled.
func (self *apiRaceBounds) replaceStalled(pendingCount int, warmLeft func() bool) int {
	if self.stallTimeout <= 0 {
		return 0
	}
	self.pruneAttempts()
	now := time.Now()
	replacedCount := 0
	oldest := true
	for _, attempt := range self.attempts {
		if pendingCount <= replacedCount {
			break
		}
		if attempt.replaced {
			continue
		}
		wasOldest := oldest
		oldest = false
		if attempt.written.Load() || now.Before(self.attemptStallTime(attempt)) {
			continue
		}
		if wasOldest && !warmLeft() {
			// a slow link keeps its oldest attempt to its end
			attempt.checkTime = now.Add(self.stallTimeout)
			continue
		}
		attempt.replaced = true
		attempt.cancel()
		replacedCount += 1
	}
	return replacedCount
}

// Ends every attempt's context, once the call has its result and has joined
// them.
func (self *apiRaceBounds) cancelAll() {
	for _, attempt := range self.attempts {
		attempt.cancel()
	}
	self.attempts = nil
}
