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
//   - places: a request is out on at most ApiRaceRouteMaxCount (4) routes at
//     once, within ParallelBlockSize, whatever the memory budget: fewer make
//     a request on a censored network slower than the race without bounds
//     (see the setting);
//   - copies: every attempt of a request beyond its first holds one of the
//     strategy's copy slots (ApiRaceCopyMaxCount: eight at 32 MiB, sixteen at
//     64 MiB and above) while it runs, a silent-route copy and a last resort
//     included. An attempt that would be a copy and finds no slot is not
//     started, and its request waits on its own attempt and for a slot, so N
//     api requests are out on at most N + ApiRaceCopyMaxCount routes and run
//     no goroutine for an attempt they have not started;
//   - stall replacement: an attempt that has not written its request gives
//     its place to a route that waits for one, so a race whose places all
//     hold routes that drop its dials still reaches past them
//     (stalledAttempt). Only the
//     request's newest attempt gives its place after ApiRaceStallTimeout, for
//     an untried route; the others keep theirs, so a link whose handshakes
//     take longer than that keeps as many attempts to their end as places but
//     one. A route whose attempt gave its place waits again, behind the
//     untried ones, and no attempt gives way to it before a full turn
//     (ApiRaceTurnTimeout), so each route gets a whole slow handshake within
//     the request's time. A request's only attempt gives its place after the
//     stall in a GET's race alone, to a route that has answered on the
//     network meanwhile.
//
// One attempt gives way at a time, and the route it gives way to takes over
// its place and its copy slot: the next one is looked for once the canceled
// attempt's outcome has reached the call. So one route waiting costs one
// attempt, never every attempt that has stalled.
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
// has for a route that went dark (GetPreferredRouteHedgeDelay). A race
// whose places all hold routes that drop their dials reaches the next route
// after the stall timeout, where the block waited for one of them to end. On a
// slow link, whose handshakes take longer than the stall, the route whose
// attempt gave way has another turn after the first full one
// (TestApiRaceHandshakeSweep holds the failures and the median time of a cold
// GET against the race without bounds).
//
// A carrier dial (webSocketOnly) keeps the plain block: the dial ledger
// charges its attempts (net_http_dial_attempt_memory.go), and the h1 spare
// paces them (net_http_dial_spare.go). A strategy without a copy bound
// (ApiRaceCopyMaxCount non-positive, or a bare test strategy) keeps the
// places and no other rule.

import (
	"context"
	"net/http/httptrace"
	"slices"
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

// What a route has had of its round: the turn its last attempt got.
type apiRaceTurn int

const (
	// no attempt yet
	apiRaceTurnNone apiRaceTurn = iota
	// an attempt that gave its place before a full turn
	apiRaceTurnShort
	// an attempt that gave its place after a full turn (ApiRaceTurnTimeout)
	apiRaceTurnFull
)

// One route of a round, waiting for a place or out on one. Owned by the
// call's goroutine.
type apiRaceRoute struct {
	dialer *clientDialer
	turn   apiRaceTurn
	// it answered or delivered on the network, as last read for a GET's race
	warm bool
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
	// zero for no full turn
	turnTimeout time.Duration
	// the copy slots the call's regular attempts hold. An attempt gives its
	// slot back as it ends, before its result reaches the call, so a launch
	// decided on that result counts it gone.
	heldCopyCount atomic.Int32
	// the call's regular attempts, in launch order, while stall replacement
	// tracks them
	attempts []*apiRaceAttempt
	// the attempt canceled for its place whose outcome has not reached the
	// call, nil for none. Its place and its copy slot are the call's to give
	// to the next route, and no other attempt gives way before that.
	replacing *apiRaceAttempt
}

// What an attempt is, which decides whose its copy slot is when it ends: the
// attempt's goroutine moves it from out to ended, or the call to replaced,
// whichever comes first.
const (
	apiRaceAttemptOut int32 = iota
	apiRaceAttemptEnded
	apiRaceAttemptReplaced
)

// One regular attempt of a race.
type apiRaceAttempt struct {
	route     *apiRaceRoute
	startTime time.Time
	cancel    context.CancelFunc
	// it holds a copy slot
	copy bool
	// the attempt wrote its request, so its route connected
	written atomic.Bool
	// apiRaceAttemptOut, apiRaceAttemptEnded or apiRaceAttemptReplaced
	state atomic.Int32
}

// What an attempt sent the call: its result, nil for none.
type apiRaceOutcome struct {
	attempt *apiRaceAttempt
	result  *evalResult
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
		bounds.turnTimeout = max(0, strategy.settings.ApiRaceTurnTimeout)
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

// A regular attempt on the route starting now in ctx, holding a copy slot
// already taken when withCopy, and the context it runs in: one it can be
// canceled in for its place, which learns when its request is written, while
// stall replacement applies.
func (self *apiRaceBounds) newAttempt(ctx context.Context, route *apiRaceRoute, withCopy bool) (context.Context, *apiRaceAttempt) {
	attempt := &apiRaceAttempt{
		route:     route,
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

// The attempt's goroutine is done with it: its copy slot goes back, unless
// the call took the attempt's place for another route, which takes the slot
// over. Called once, before its result reaches the call.
func (self *apiRaceBounds) endAttempt(attempt *apiRaceAttempt) {
	if attempt.copy {
		self.heldCopyCount.Add(-1)
	}
	if attempt.state.CompareAndSwap(apiRaceAttemptOut, apiRaceAttemptEnded) && attempt.copy {
		self.releaseCopySlot()
	}
}

// Drops the attempts that ended, keeping the others in launch order.
func (self *apiRaceBounds) pruneAttempts() {
	live := self.attempts[:0]
	for _, attempt := range self.attempts {
		if attempt.state.Load() == apiRaceAttemptOut {
			live = append(live, attempt)
		}
	}
	clear(self.attempts[len(live):])
	self.attempts = live
}

// The attempt that gives its place to `next`, the first route waiting (nil
// for none), now, or nil and when to look again, zero for no need. Only an
// attempt that has not written its request gives way:
//   - the one longest out, once it has had a full turn, unless next has had
//     one as well;
//   - the newest, once it stalled, for an untried route or one that answered
//     on the network. The request's oldest attempt keeps its place from an
//     untried route that has not answered, and an attempt whose own route
//     answered (`warm`) from one that has been tried, so that two routes
//     that answered do not take turns.
func (self *apiRaceBounds) stalledAttempt(next *apiRaceRoute, getRace bool, warm func(*clientDialer) bool) (*apiRaceAttempt, time.Time) {
	if self.stallTimeout <= 0 || next == nil || self.replacing != nil {
		return nil, time.Time{}
	}
	self.pruneAttempts()
	now := time.Now()
	var lookTime time.Time
	oldestIndex := slices.IndexFunc(self.attempts, func(attempt *apiRaceAttempt) bool {
		return !attempt.written.Load()
	})
	if oldestIndex < 0 {
		return nil, time.Time{}
	}
	if 0 < self.turnTimeout && next.turn < apiRaceTurnFull {
		attempt := self.attempts[oldestIndex]
		turnTime := attempt.startTime.Add(self.turnTimeout)
		if !now.Before(turnTime) {
			return attempt, time.Time{}
		}
		lookTime = turnTime
	}
	for i := len(self.attempts) - 1; oldestIndex <= i; i -= 1 {
		attempt := self.attempts[i]
		if attempt.written.Load() {
			continue
		}
		if stallTime := attempt.startTime.Add(self.stallTimeout); now.Before(stallTime) {
			return nil, earliestTime(lookTime, stallTime)
		}
		gives := false
		switch next.turn {
		case apiRaceTurnNone:
			gives = 0 < i || next.warm
		case apiRaceTurnShort:
			gives = next.warm && !warm(attempt.route.dialer)
		}
		if gives {
			return attempt, time.Time{}
		}
		break
	}
	if getRace {
		// a route that waits may answer another request meanwhile
		lookTime = earliestTime(lookTime, now.Add(self.stallTimeout))
	}
	return nil, lookTime
}

// Cancels the attempt for its place. False when it ended first, and its
// outcome is on its way.
func (self *apiRaceBounds) replace(attempt *apiRaceAttempt) bool {
	if !attempt.state.CompareAndSwap(apiRaceAttemptOut, apiRaceAttemptReplaced) {
		return false
	}
	if 0 < self.turnTimeout && self.turnTimeout <= time.Since(attempt.startTime) {
		attempt.route.turn = apiRaceTurnFull
	} else {
		attempt.route.turn = apiRaceTurnShort
	}
	self.replacing = attempt
	attempt.cancel()
	return true
}

// The attempt's outcome reached the call. True when the attempt gave its
// place, which the next launch takes over with its copy slot.
func (self *apiRaceBounds) received(attempt *apiRaceAttempt) bool {
	if self.replacing != attempt {
		return false
	}
	self.replacing = nil
	return true
}

// Ends every attempt's context and gives back the copy slot of a place no
// route took over, once the call has its result and has joined its attempts.
func (self *apiRaceBounds) close() {
	for _, attempt := range self.attempts {
		attempt.cancel()
	}
	self.attempts = nil
	if self.replacing != nil {
		if self.replacing.copy {
			self.releaseCopySlot()
		}
		self.replacing = nil
	}
}
