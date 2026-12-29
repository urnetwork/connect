package connect

// The memory of API requests (owner 2026-12-17: "the budget can't work if it
// doesn't count the real memory usage"; owner 2026-12-19: count all, limit
// the big).
//
// Of the control plane, the owner's ledger held only the API answers' bodies
// while they were read (net_http_body_ledger.go). Everything else a request
// allocates, and keeps while it waits on the platform, was held nowhere: the
// request and its JSON and protobuf encodings, the HTTP/2 stream and the TLS
// records around it, the decoded answer, its goroutines and their stacks, and
// a new connection's TLS handshake. On the iOS settings a request allocates
// 35 to 60 KB, and 32 held at the platform retain 1.0 to 1.5 MB
// (memory_bound_scratch_control_test.go); a tunnel start sends dozens at once.
//
// So while the strategy has its owner's ledger (SetResponseBodyBudget), its
// API work is counted in the ledger's API share, the share its answers' bodies
// are read into, and only its large work is admitted against it:
//   - A request (httpPostWithStrategyRaw, HttpGetWithStrategyRaw) is small
//     work: it counts ApiRequestMemoryByteCount in the share
//     (TransferMemoryBudget.Count) from before it builds anything until its
//     answer is decoded (HttpPostWithRawFunction, HttpGetWithRawFunction, an
//     apiRequestScope), or until the raw call returns for a caller that
//     decodes the bytes itself, and is never refused or held for the share.
//     What bounds the requests is a concurrency limit, a slot each request
//     takes after its rate limit's turn and before it builds anything,
//     waiting in arrival order within its context, holding at most its place
//     (the next item): the owner's ledger times
//     ApiRequestConcurrencyLedgerMultiple over ApiRequestMemoryByteCount, 32
//     requests at the iOS 1-MiB connect ledger.
//     A control request (BringYourApi.ConnectControlWithCtx, a contract's) runs
//     on a goroutine of its own, so from its start until it has its slot, or
//     gives up, it counts that goroutine's stack and what the request has built
//     by then (ApiRequestWaitingStackByteCount, ApiRequestWaitingHeapByteCount;
//     countWaitingApiRequest).
//     The retries of one call are one request at a time: between them the
//     call holds nothing (apiRequestScope.pause), neither its slot nor its
//     count, through the retry's pause and its turn after a refusal of its
//     credential.
//   - A request whose answer may be large takes one of the few places of such
//     requests before its slot, 8 at the iOS share, waiting for it within its
//     own timeout, so the answers that wait for room leave the connection they
//     share with the others some of its receive window
//     (net_http_answer_places.go).
//   - A copy of a request that runs at once on another route (a race on a
//     network where no route delivered yet, a silent route's copy, a last
//     resort, a round of hellos) is outside the limit: it counts
//     ApiRequestCopyMemoryByteCount while it runs and starts at once. The
//     strict charging made each copy reserve from the share beside its
//     request's 64 KiB, so 8 requests filled the iOS 512-KiB share, no copy
//     could start, and every request failed at its 15-s timeout when the
//     route it remembered went dark.
//   - An operation that makes requests and works on their answers covers
//     every request made with it, in its context or through its client's api
//     (BringYourApi.coverRequests): such a request and its copies count
//     nothing more and take no slot. A window's discovery counts its measured
//     cost and takes a slot of the requests' limit, as the request it is
//     does, so the limit bounds the discoveries in flight with the requests;
//     an exit's setup is large work, admitted against its own room, the
//     share's size, at ExitSetupMemoryByteCount each, waiting in arrival
//     order within its context (one setup at a time at the iOS 512-KiB
//     share), and counts the same in the share. The window admits a setup
//     before its setup deadline starts (ApiMultiClientGenerator
//     .admitClientSetup), so its turn in line never spends its deadline. The
//     operation's count goes back once it has ended and the last request it
//     covers has ended. A setup's room and count go back as it ends: the next
//     setup waits for that room, and a request the setup leaves in flight (the
//     window client's identity key, published beside the registrations the
//     setup waits for) is small work, which counts its own memory from then
//     until it ends and whose answer waits in line as any request's. It kept
//     the room until that request ended, so on a dark route the next setup
//     waited up to its request timeout.
//   - The answer's body is large work, admitted against the share as it is
//     read (net_http_body_ledger.go): a request that holds no admitted room
//     waits in line for its first reservation holding nothing of the share;
//     the request of an exit's setup, which holds its room while it runs,
//     never waits in line, so a setup never waits for room it holds.
//   - A new connection of the strategy's API clients holds
//     ApiTlsHandshakeMemoryByteCount while it dials: what the share grants at
//     once, or else it waits for its route's handshake turn and dials past
//     the share, one dial a route at a time, so a dead route's dial never
//     holds back another route's. The requests waiting for the connection
//     hold nothing of the share, so the dial never waits in line.
//
// While the strategy's memory backstop is over its line (SetMemoryBackstop,
// memory_backstop.go) the requests, the setups and the copies of a request go
// one at a time: a request takes its slot only while no other request holds
// one, a setup its room only while no other holds any, and a copy waits for
// its request's attempt in flight to end; each looks again at every reading
// of the backstop (MemoryBackstopSettings.WaitInterval), so work that waited
// out a moment over the line goes on as soon as a reading is under it.
//
// A request can outlive the owner whose ledger it began in, such as a device:
// the bytes it holds then go to the strategy's next ledger, and its slot stays
// (net_http_api_ledger_handover.go).
//
// No wait holds what another wait needs, and nothing needed to free a share
// waits on that share: a request waits for its place holding nothing, and for
// its slot holding at most its place, which no holder of a slot waits for; a
// copy never waits under the line; a setup waits for its room holding nothing,
// and its requests take no slot and never wait in line for their answers; a
// read or a dial past the share waits only for a turn whose holder waits on
// nothing in the ledger. So the ledger cannot deadlock.

import (
	"context"
	"net"
	"net/url"
	"sync"
	"time"
)

type apiRequestMemoryKey struct{}

type apiRequestScopeKey struct{}

type apiRequestWaitingKey struct{}

// What an API operation holds beside its count in the API share
// (beginApiOperation).
type apiOperationHold int

const (
	// its count alone: work on the way to a request that makes none while it
	// holds it (a post-quantum key's derivation)
	apiOperationCounted apiOperationHold = iota
	// a place among the large answers and a slot of the requests' concurrency
	// limit, as a request takes them: an operation that is a request and the
	// work on its answer (a window's discovery), which the limits bound as they
	// bound the requests
	apiOperationRequest
	// its room, admitted: large work (an exit's setup)
	apiOperationAdmitted
)

// One API request's or operation's memory in the strategy's API share (see
// the file header): its own count, or an exit setup's room, and its request's
// concurrency slot, which its attempts hold in turn; its copies count beyond
// it. Safe for concurrent use.
type apiRequestMemory struct {
	// the strategy's, where the own count and the copies' are
	ledger *apiLedger
	// the share the request began in, which has its slot or its setup's room
	share *responseBodyLedgerShare
	// the own count
	byteCount ByteCount
	// an exit setup's room, reserved in share.setupRoom (0 for none)
	roomByteCount ByteCount
	// the request's concurrency slot in share.requestSlots, held until the
	// own count goes back
	slot bool
	// the request's place among those whose answers may be large
	// (net_http_answer_places.go), in ledger.answerPlaces, held as long
	answerPlace bool
	// what each copy of a request counts
	copyByteCount ByteCount
	// an operation covers the requests made with it and their copies
	operation bool
	backstop  *MemoryBackstop
	// Nil outside package tests. Called each time a copy waits over the
	// backstop's line, right before it waits.
	copyWaitForTest func()

	stateLock sync.Mutex
	// an attempt of the request holds the own count
	ownHeld bool
	// closed and replaced when the own count becomes free
	ownFree chan struct{}
	// requests in flight with it in their context beside its owner's, and
	// what they would count in all on their own
	leaseCount     int
	leaseByteCount ByteCount
	// how long the place was waited for, until a request made with it in its
	// context returned (unpaidWaitTime)
	answerPlaceWaitTime time.Duration
	// the owner ended: once no attempt holds the own count and no covered
	// request is in flight, it goes back to the share
	ended    bool
	released bool
	// an exit's setup that ended with requests in flight gave back its room
	// and its count at its end, and each of those requests counts its own
	// memory until it ends
	split bool
}

// The memory in ctx, nil for none.
func apiRequestMemoryFrom(ctx context.Context) *apiRequestMemory {
	memory, _ := ctx.Value(apiRequestMemoryKey{}).(*apiRequestMemory)
	return memory
}

// ctx with memory, which the strategy's requests and their attempts made in it
// hold their memory in.
func withApiRequestMemory(ctx context.Context, memory *apiRequestMemory) context.Context {
	if memory == nil {
		return ctx
	}
	return context.WithValue(ctx, apiRequestMemoryKey{}, memory)
}

// The strategy's API share, nil when it never had an owner's ledger or with
// ApiRequestMemoryByteCount off.
func (self *ClientStrategy) apiMemoryShare() *responseBodyLedgerShare {
	if self == nil || self.settings == nil || self.settings.ApiRequestMemoryByteCount <= 0 {
		return nil
	}
	return self.responseBodyBudget.Load()
}

// Reserves byteCount of room, a request's slot or a setup's room: over the
// backstop's line only while room holds nothing else (waitTurn), and
// otherwise in arrival order (reserveApiRoomInOrder). False when ctx ended
// first, with nothing reserved.
func (self *ClientStrategy) reserveApiRoom(ctx context.Context, room *TransferMemoryBudget, byteCount ByteCount) bool {
	if backstop := self.MemoryBackstop(); backstop != nil {
		reserved, ok, _ := backstop.waitTurn(ctx, room, byteCount, nil)
		if reserved {
			return true
		}
		if !ok {
			return false
		}
	}
	return self.reserveApiRoomInOrder(ctx, room, byteCount)
}

// Reserves byteCount of room in arrival order, holding nothing while it waits.
// False when ctx ended first, with nothing reserved.
func (self *ClientStrategy) reserveApiRoomInOrder(ctx context.Context, room *TransferMemoryBudget, byteCount ByteCount) bool {
	reserved, waiter := room.tryReserveOrQueue(byteCount)
	if reserved {
		return true
	}
	if waiter == nil {
		return false
	}
	if self.settings.apiMemoryWaitForTest != nil {
		self.settings.apiMemoryWaitForTest()
	}
	select {
	case <-waiter.ready:
		return true
	case <-ctx.Done():
		waiter.abandon()
		return false
	}
}

// One request's or operation's memory in the share: byteCount counted, after
// the place of a request whose answer may be large, waited for within the
// request's timeout (answerPlaceTimeout, 0 for no place), the request's slot
// (slot) and the setup's room (roomByteCount), each waited for within ctx. The
// place first: a request waits for it holding nothing, and nothing that holds a
// slot waits for a place. Nil, with nothing held, without a share; the error is
// ctx's when it ended first (takeAnswerPlace for the place's timeout).
func (self *ClientStrategy) newApiRequestMemory(
	ctx context.Context,
	share *responseBodyLedgerShare,
	byteCount ByteCount,
	operation bool,
	answerPlaceTimeout time.Duration,
	slot bool,
	roomByteCount ByteCount,
) (*apiRequestMemory, error) {
	if share == nil {
		return nil, nil
	}
	answerPlace := 0 < answerPlaceTimeout
	var answerPlaceWaitTime time.Duration
	if answerPlace {
		var err error
		answerPlaceWaitTime, err = self.takeAnswerPlace(ctx, answerPlaceTimeout)
		if err != nil {
			return nil, err
		}
	}
	releaseAnswerPlace := func() {
		if answerPlace {
			self.responseBodyBudget.releaseAnswerPlace()
		}
	}
	if slot && !self.reserveApiRoom(ctx, share.requestSlots, 1) {
		releaseAnswerPlace()
		return nil, context.Cause(ctx)
	}
	roomByteCount = min(max(0, roomByteCount), max(0, share.setupRoom.TotalByteCount()))
	if 0 < roomByteCount && !self.reserveApiRoom(ctx, share.setupRoom, roomByteCount) {
		if slot {
			share.requestSlots.Release(1)
		}
		releaseAnswerPlace()
		return nil, context.Cause(ctx)
	}
	byteCount = max(0, byteCount)
	self.responseBodyBudget.count(byteCount)
	return &apiRequestMemory{
		ledger:              &self.responseBodyBudget,
		share:               share,
		byteCount:           byteCount,
		roomByteCount:       roomByteCount,
		slot:                slot,
		answerPlace:         answerPlace,
		copyByteCount:       max(0, self.settings.ApiRequestCopyMemoryByteCount),
		operation:           operation,
		backstop:            self.MemoryBackstop(),
		copyWaitForTest:     self.settings.apiMemoryWaitForTest,
		ownFree:             make(chan struct{}),
		answerPlaceWaitTime: answerPlaceWaitTime,
	}, nil
}

// Counts a request that is about to run on a goroutine of its own, until it has
// its slot (beginApiRequest), from where on its ApiRequestMemoryByteCount covers
// that goroutine. Returns ctx for the request, and the end, which the goroutine
// calls as it ends, for a request that gave up. Nothing for a strategy without a
// share, and for a request an operation covers.
func (self *ClientStrategy) countWaitingApiRequest(ctx context.Context) (context.Context, func()) {
	if self.apiMemoryShare() == nil || apiRequestMemoryFrom(ctx) != nil {
		return ctx, func() {}
	}
	byteCount := max(0, self.settings.ApiRequestWaitingStackByteCount) + max(0, self.settings.ApiRequestWaitingHeapByteCount)
	self.responseBodyBudget.count(byteCount)
	end := sync.OnceFunc(func() {
		self.responseBodyBudget.uncount(byteCount)
	})
	return context.WithValue(ctx, apiRequestWaitingKey{}, end), end
}

// Begins one API request of the strategy (httpPostWithStrategyRaw,
// HttpGetWithStrategyRaw) for target, whose own timeout is the strategy's
// RequestTimeout or the longer requestTimeout (httpSerial): its memory in the
// API share, the operation's that covers it, the memory its call already holds
// (apiRequestScope), or a new slot and count of ApiRequestMemoryByteCount,
// after a place when its answer may be large. Returns ctx with the memory and
// with what a wait for the place left of the timeout (withApiRequestWait),
// where the request's attempts and its answer's read find it, and the end,
// which the caller calls once the request returns, on every path. An error,
// with nothing held, when ctx ended first.
func (self *ClientStrategy) beginApiRequest(ctx context.Context, target *url.URL, requestTimeout time.Duration) (context.Context, func(), error) {
	share := self.apiMemoryShare()
	if share == nil {
		return ctx, func() {}, nil
	}
	ownTimeout := max(self.settings.RequestTimeout, requestTimeout)
	// a request made with an operation's memory, or within another
	// request's, is covered by it
	if memory := apiRequestMemoryFrom(ctx); memory != nil && memory.ledger == &self.responseBodyBudget {
		if endLease, ok := memory.lease(self.settings.ApiRequestMemoryByteCount); ok {
			return withApiRequestWait(ctx, ownTimeout, memory.unpaidWaitTime()), endLease, nil
		}
	}
	scope, _ := ctx.Value(apiRequestScopeKey{}).(*apiRequestScope)
	if memory := scope.held(&self.responseBodyBudget); memory != nil {
		if endLease, ok := memory.lease(self.settings.ApiRequestMemoryByteCount); ok {
			return withApiRequestMemory(ctx, memory), endLease, nil
		}
	}
	answerPlaceTimeout := time.Duration(0)
	if self.settings.smallApiAnswerByteCount(target) <= 0 {
		answerPlaceTimeout = ownTimeout
	}
	memory, err := self.newApiRequestMemory(ctx, share, self.settings.ApiRequestMemoryByteCount, false, answerPlaceTimeout, true, 0)
	if err != nil {
		return ctx, nil, err
	}
	if endWaiting, ok := ctx.Value(apiRequestWaitingKey{}).(func()); ok {
		endWaiting()
	}
	ctx = withApiRequestWait(ctx, ownTimeout, memory.answerPlaceWaitTime)
	if scope.hold(memory) {
		// the call ends it once the answer is decoded
		return withApiRequestMemory(ctx, memory), func() {}, nil
	}
	return withApiRequestMemory(ctx, memory), memory.end, nil
}

// Begins one API operation that makes requests and works on their answers (a
// window's discovery, an exit's setup): byteCount counted in the API share,
// and before it, within ctx, what hold says: for a discovery a place among the
// large answers, waited for as a request of the strategy's RequestTimeout waits,
// and a slot of the requests' concurrency limit, or for an exit's setup its
// room. Returns ctx with the operation's memory, which covers every request made
// in it, the memory itself, nil without a share or for a non-positive byteCount,
// when the operation's requests are counted as any request, and the end, which
// the caller calls once the operation ends, on every path. An error, with
// nothing held, when ctx ended first.
func (self *ClientStrategy) beginApiOperation(ctx context.Context, byteCount ByteCount, hold apiOperationHold) (context.Context, *apiRequestMemory, func(), error) {
	share := self.apiMemoryShare()
	if share == nil || byteCount <= 0 {
		return ctx, nil, func() {}, nil
	}
	roomByteCount := ByteCount(0)
	if hold == apiOperationAdmitted {
		roomByteCount = byteCount
	}
	answerPlaceTimeout := time.Duration(0)
	if hold == apiOperationRequest {
		answerPlaceTimeout = self.settings.RequestTimeout
	}
	memory, err := self.newApiRequestMemory(ctx, share, byteCount, true, answerPlaceTimeout, hold == apiOperationRequest, roomByteCount)
	if err != nil {
		return ctx, nil, nil, err
	}
	return withApiRequestMemory(ctx, memory), memory, memory.end, nil
}

// Whether the memory holds admitted room in the share (an exit's setup, while
// it runs): the answers of the requests it covers never wait in line for the
// share (net_http_body_ledger.go), since they may wait for its own room.
func (self *apiRequestMemory) admitted() bool {
	if self == nil || self.roomByteCount <= 0 {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return !self.split
}

// One more request, or work on the way to one, in flight with the memory,
// which keeps its count until the returned end, called once. byteCount is
// what the request counts on its own: what it counts from a covering setup's
// end on, when the setup ends first. False once the owner ended: the request
// takes its own.
func (self *apiRequestMemory) lease(byteCount ByteCount) (endLease func(), ok bool) {
	byteCount = max(0, byteCount)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.ended {
		return nil, false
	}
	self.leaseCount += 1
	self.leaseByteCount += byteCount
	return func() {
		self.endLease(byteCount)
	}, true
}

// How long a request that the memory's operation covers waited for the
// operation's place, a part of the request's own timeout: those begun before the
// first of them returned waited, and a later one did not. A request made within
// another request has that one's end already.
func (self *apiRequestMemory) unpaidWaitTime() time.Duration {
	if !self.operation {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.answerPlaceWaitTime
}

func (self *apiRequestMemory) endLease(byteCount ByteCount) {
	self.stateLock.Lock()
	self.answerPlaceWaitTime = 0
	self.leaseCount -= 1
	self.leaseByteCount -= byteCount
	split := self.split
	release := self.releasableWithLock()
	self.stateLock.Unlock()
	if split {
		self.ledger.uncount(byteCount)
	}
	if release {
		self.release()
	}
}

// The owner ended. The own count goes back once no attempt holds it and no
// covered request is in flight. An exit's setup gives back its count and its
// room now, with requests in flight too, and each of those counts its own
// from here until its lease ends. May be called more than once.
func (self *apiRequestMemory) end() {
	self.stateLock.Lock()
	self.ended = true
	release := self.releasableWithLock()
	if !self.released && 0 < self.roomByteCount {
		// before the setup's count goes back, so the share never shows the
		// requests uncounted
		self.ledger.count(self.leaseByteCount)
		self.split = true
		self.released = true
		release = true
	}
	self.stateLock.Unlock()
	if release {
		self.release()
	}
}

// Marks the own count given back when nothing holds it any more, and reports
// whether the caller gives it back now.
func (self *apiRequestMemory) releasableWithLock() bool {
	if self.released || !self.ended || self.ownHeld || 0 < self.leaseCount {
		return false
	}
	self.released = true
	return true
}

// Gives back the own count, the setup's room, the request's slot and its place,
// once.
func (self *apiRequestMemory) release() {
	self.ledger.uncount(self.byteCount)
	if 0 < self.roomByteCount {
		self.share.setupRoom.Release(self.roomByteCount)
	}
	if self.slot {
		self.share.requestSlots.Release(1)
	}
	if self.answerPlace {
		self.ledger.releaseAnswerPlace()
	}
}

// Takes one attempt's memory of the request: its own count when no other
// attempt holds it; otherwise a copy's count, at once, or the own count as
// soon as the attempt holding it ends. Over the backstop's line a copy waits
// for the own count, looking again at the backstop at every
// MemoryBackstopSettings.WaitInterval, and goes on as soon as a reading is
// under the line or its request is the only one in flight (alone): over the
// line the requests go one at a time (reserveApiRoom), and the one that goes
// races its copies as it would under the line, so a request whose attempt
// went to a dark route is answered by its copy, not failed at its timeout
// with every other request waiting for its slot. An operation's attempts,
// and a nil memory's, are covered; an attempt of a request that an ended
// setup left in flight, which counts its own since, counts as a copy, at
// once.
// Returns the release, which the attempt calls when it returns and which may
// be called more than once; false when ctx ended first, with nothing taken.
func (self *apiRequestMemory) acquireAttempt(ctx context.Context) (release func(), ok bool) {
	if self == nil {
		return func() {}, true
	}
	if self.operation {
		split := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.split
		}()
		if !split || self.copyByteCount <= 0 {
			return func() {}, true
		}
		return self.countCopy(), true
	}
	for {
		var ownFree chan struct{}
		ended := false
		tookOwn := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if !self.ownHeld && !self.ended {
				self.ownHeld = true
				return true
			}
			ownFree = self.ownFree
			ended = self.ended
			return false
		}()
		if tookOwn {
			var releaseOnce sync.Once
			return func() {
				releaseOnce.Do(self.releaseOwn)
			}, true
		}
		if self.backstop.Over() && !self.alone() {
			if ended {
				// the own count is the last attempt's now
				return func() {}, true
			}
			if self.copyWaitForTest != nil {
				self.copyWaitForTest()
			}
			// a reading under the line lets the copy go: the backstop is
			// read again at each interval, not only when the own count frees
			select {
			case <-ownFree:
			case <-time.After(self.backstop.waitInterval()):
			case <-ctx.Done():
				return nil, false
			}
			continue
		}
		if self.copyByteCount <= 0 {
			return func() {}, true
		}
		return self.countCopy(), true
	}
}

// Counts one copy of a request while it runs; the release may be called more
// than once.
func (self *apiRequestMemory) countCopy() func() {
	self.ledger.count(self.copyByteCount)
	var releaseOnce sync.Once
	return func() {
		releaseOnce.Do(func() {
			self.ledger.uncount(self.copyByteCount)
		})
	}
}

// The request holds the only slot taken in its share: no other request is in
// flight. False for a request without a slot (a setup's).
func (self *apiRequestMemory) alone() bool {
	return self.slot && self.share.requestSlots.UsedByteCount() <= 1
}

// Gives the own count back to the request's next attempt, or to the share
// once the request ended.
func (self *apiRequestMemory) releaseOwn() {
	self.stateLock.Lock()
	self.ownHeld = false
	release := self.releasableWithLock()
	close(self.ownFree)
	self.ownFree = make(chan struct{})
	self.stateLock.Unlock()
	if release {
		self.release()
	}
}

// One API call through its decode (HttpPostWithRawFunction,
// HttpGetWithRawFunction): the memory of the request the call makes through
// a strategy, which the call holds until its answer is decoded, and gives back
// before it waits to send the request again (pause), whose request then takes
// its own. Safe for concurrent use; a nil scope holds nothing.
type apiRequestScope struct {
	stateLock sync.Mutex
	memory    *apiRequestMemory
	ended     bool
}

// ctx with a scope of its own, and the scope, which the caller ends once the
// call's answer is decoded, before its callback runs.
func withApiRequestScope(ctx context.Context) (context.Context, *apiRequestScope) {
	scope := &apiRequestScope{}
	return context.WithValue(ctx, apiRequestScopeKey{}, scope), scope
}

// The memory the call holds in a strategy's ledger, nil for none.
func (self *apiRequestScope) held(ledger *apiLedger) *apiRequestMemory {
	if self == nil {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.memory == nil || self.memory.ledger != ledger {
		return nil
	}
	return self.memory
}

// Holds memory for the call when it holds none, until end. False when the
// call ended or already holds one: the caller ends memory itself.
func (self *apiRequestScope) hold(memory *apiRequestMemory) bool {
	if self == nil {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.ended || self.memory != nil {
		return false
	}
	self.memory = memory
	return true
}

// The call waits before its next request, a retry's pause or the turn after a
// refusal of its credential (HttpRateLimitSettings): the memory it holds goes,
// its slot too, so a pause holds nothing, and its next request takes a slot and
// counts again, held by the call until it decodes the answer. Nothing for a
// ctx without a scope.
func pauseApiRequestScope(ctx context.Context) {
	scope, _ := ctx.Value(apiRequestScopeKey{}).(*apiRequestScope)
	if scope != nil {
		scope.pause()
	}
}

func (self *apiRequestScope) pause() {
	memory := func() *apiRequestMemory {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		memory := self.memory
		self.memory = nil
		return memory
	}()
	if memory != nil {
		memory.end()
	}
}

// The call decoded its answer, or ended without one: the memory it held goes.
func (self *apiRequestScope) end() {
	memory := func() *apiRequestMemory {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.ended = true
		memory := self.memory
		self.memory = nil
		return memory
	}()
	if memory != nil {
		memory.end()
	}
}

// Reserves byteCount for a new connection's handshake: what the share grants
// at once, and otherwise turn, the handshake turn of the connection's route,
// waited for within ctx holding nothing of the share, after which the dial goes
// on past the share, one at a time on its route. Returns the release, which
// gives back the reservation and then the turn; an error when ctx ended first.
func (self *apiLedger) reserveHandshake(ctx context.Context, byteCount ByteCount, turn chan struct{}) (func(), error) {
	if reservedByteCount, ok := self.tryReserveWithinShare(byteCount); ok {
		return func() {
			self.release(reservedByteCount)
		}, nil
	}
	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	// the share may have room again after the wait
	reservedByteCount, _ := self.tryReserveWithinShare(byteCount)
	return func() {
		self.release(reservedByteCount)
		// after the reservation, so the next holder finds it free
		<-turn
	}, nil
}

// dial, holding a new connection's handshake memory in the API share while it
// dials (ApiTlsHandshakeMemoryByteCount, see the file header). The share is
// read at each dial; before the first the dial holds nothing. Called with the
// dialer's mutex held, as it builds its client.
func (self *clientDialer) apiTlsHandshakeDialWithLock(dial DialTlsContextFunction) DialTlsContextFunction {
	if dial == nil || self.responseBodyShare == nil || self.settings.ApiTlsHandshakeMemoryByteCount <= 0 {
		return dial
	}
	if self.apiHandshakeTurn == nil {
		self.apiHandshakeTurn = make(chan struct{}, 1)
	}
	turn := self.apiHandshakeTurn
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		if self.responseBodyShare.Load() == nil || self.settings.ApiRequestMemoryByteCount <= 0 {
			return dial(ctx, network, address)
		}
		release, err := self.responseBodyShare.reserveHandshake(ctx, self.settings.ApiTlsHandshakeMemoryByteCount, turn)
		if err != nil {
			return nil, err
		}
		defer release()
		return dial(ctx, network, address)
	}
}
