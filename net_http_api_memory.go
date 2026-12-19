package connect

// The memory of API requests (owner 2026-12-17: "the budget can't work if it
// doesn't count the real memory usage"; direction "both": every operation
// charged its measured cost inside the device's ledgers, and a measured
// backstop behind the charges).
//
// Of the control plane, the owner's ledger charged only the API answers'
// bodies while they were read (net_http_body_ledger.go). Everything else a
// request allocates, and keeps while it waits on the platform, was charged
// nothing: the request and its JSON and protobuf encodings, the HTTP/2
// stream and the TLS records around it, the decoded answer, its goroutines
// and their stacks, and a new connection's TLS handshake. On the iOS
// settings a request allocates 35 to 60 KB, and 32 held at the platform
// retain 1.0 to 1.5 MB (memory_bound_scratch_control_test.go); a tunnel
// start sends dozens at once.
//
// So while the strategy has its owner's ledger (SetResponseBodyBudget), every
// request holds its measured cost in the ledger's API share, the share its
// answer's body is read into:
//   - A request (httpPostWithStrategyRaw, HttpGetWithStrategyRaw) reserves
//     ApiRequestMemoryByteCount before it builds anything, after its rate
//     limit's turn, waiting in arrival order within its context while the
//     share is full, holding nothing. It holds the reservation until its
//     answer is decoded (HttpPostWithRawFunction, HttpGetWithRawFunction, an
//     apiRequestScope), or until the raw call returns for a caller that
//     decodes the bytes itself, and gives it back on every path, before the
//     caller's callback runs. The retries of one call are one request.
//   - The reservation is the request's first attempt's. A copy that runs at
//     once on another route (a race on a network where no route delivered
//     yet, a silent route's copy, a last resort, a round of hellos) reserves
//     ApiRequestCopyMemoryByteCount while it runs, waiting in order while the
//     share is full and holding nothing, and takes the request's own
//     reservation instead as soon as the attempt holding it ends
//     (apiRequestMemory.acquireAttempt).
//   - The answer's read takes the first ApiRequestAnswerByteCount of its body
//     from the request's reservation. Past it, it reserves what the share
//     grants at once and otherwise waits for the share's overflow turn, one
//     read at a time past the share, as a read past its estimate always has
//     (net_http_body_ledger.go). It never waits in line while its request
//     holds memory.
//   - A new connection of the strategy's API clients holds
//     ApiTlsHandshakeMemoryByteCount while it dials: what the share grants at
//     once, or else it waits for its route's handshake turn and dials past
//     the share, one dial a route at a time, so a dead route's dial never
//     holds back another route's. The requests waiting for the connection
//     hold their reservations, so the dial never waits in line.
//   - An operation that makes requests and works on their answers (a
//     window's discovery and an exit's setup in the multi-client generator)
//     reserves its own measured cost the same way, and covers every request
//     made with it, in its context or through its client's api
//     (BringYourApi.coverRequests): such a request and its copies reserve
//     nothing more. The operation's reservation goes back once it has ended
//     and the last request it covers has ended.
//
// While the strategy's memory backstop is over its line (SetMemoryBackstop,
// memory_backstop.go) the requests and operations go one at a time: each
// reserves only while the owner's ledger holds nothing (waitTurn), or once a
// reading is under the line. A copy over the line waits for its request's own
// reservation.
//
// No wait holds memory that another wait needs: a request or an operation
// waits for its reservation holding nothing; a copy waits holding nothing,
// while the attempt holding its request's own reservation runs on its own; a
// read or a dial past the share waits only for a turn whose holder waits on
// nothing in the ledger. Requests an operation covers reserve nothing, so an
// operation never waits for room it holds. So the ledger cannot deadlock.
// The share bounds the requests, copies and operations together, and at most
// one answer, and one handshake a route, past it are read and dialed at a
// time.

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type apiRequestMemoryKey struct{}

type apiRequestScopeKey struct{}

// One API request's or operation's memory in the strategy's API share (see
// the file header): its own reservation, which a request's attempts take in
// turn, and the share its copies reserve beyond it from. Safe for concurrent
// use.
type apiRequestMemory struct {
	share *responseBodyLedgerShare
	// the own reservation
	byteCount ByteCount
	// what each copy of a request reserves
	copyByteCount ByteCount
	// an operation covers the requests made with it and their copies; a
	// request covers its first attempt and its answer's first
	// answerByteCount
	operation       bool
	answerByteCount ByteCount
	// a read holds the answer's part of the own reservation
	answerHeld atomic.Bool
	backstop   *MemoryBackstop
	// Nil outside package tests. Called each time a copy waits for the
	// share, right before it waits.
	copyWaitForTest func()

	stateLock sync.Mutex
	// an attempt of the request holds the own reservation
	ownHeld bool
	// closed and replaced when the own reservation becomes free
	ownFree chan struct{}
	// requests in flight with it in their context beside its owner's
	leaseCount int
	// the owner ended: once no attempt holds the own reservation and no
	// covered request is in flight, it goes back to the share
	ended    bool
	released bool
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

// The strategy's API share, nil without its owner's ledger or with
// ApiRequestMemoryByteCount off.
func (self *ClientStrategy) apiMemoryShare() *responseBodyLedgerShare {
	if self == nil || self.settings == nil || self.settings.ApiRequestMemoryByteCount <= 0 {
		return nil
	}
	return self.responseBodyBudget.Load()
}

// Reserves byteCount in the share, at most the whole share: over the
// backstop's line once the owner's ledger holds nothing (waitTurn), and
// otherwise in arrival order, holding nothing while it waits. False when ctx
// ended first, with nothing reserved.
func (self *ClientStrategy) reserveApiMemory(ctx context.Context, share *responseBodyLedgerShare, byteCount ByteCount) bool {
	if backstop := self.MemoryBackstop(); backstop != nil {
		reserved, ok, _ := backstop.waitTurn(ctx, share.share, byteCount, nil)
		if reserved {
			return true
		}
		if !ok {
			return false
		}
	}
	reserved, waiter := share.share.tryReserveOrQueue(byteCount)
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

// Reserves byteCount of the share for one request or operation, waiting
// within ctx (reserveApiMemory). Nil, with nothing reserved, without a share;
// the error is ctx's when it ended first.
func (self *ClientStrategy) newApiRequestMemory(
	ctx context.Context,
	share *responseBodyLedgerShare,
	byteCount ByteCount,
	operation bool,
) (*apiRequestMemory, error) {
	if share == nil {
		return nil, nil
	}
	byteCount = min(max(0, byteCount), max(0, share.share.TotalByteCount()))
	if !self.reserveApiMemory(ctx, share, byteCount) {
		return nil, context.Cause(ctx)
	}
	memory := &apiRequestMemory{
		share:           share,
		byteCount:       byteCount,
		copyByteCount:   min(max(0, self.settings.ApiRequestCopyMemoryByteCount), max(0, share.share.TotalByteCount())),
		operation:       operation,
		backstop:        self.MemoryBackstop(),
		copyWaitForTest: self.settings.apiMemoryWaitForTest,
		ownFree:         make(chan struct{}),
	}
	if !operation {
		memory.answerByteCount = min(max(0, self.settings.ApiRequestAnswerByteCount), byteCount)
	}
	return memory, nil
}

// Begins one API request of the strategy (httpPostWithStrategyRaw,
// HttpGetWithStrategyRaw): its memory in the API share, the operation's that
// covers it, the memory its call already holds (apiRequestScope), or a new
// reservation of ApiRequestMemoryByteCount. Returns ctx with the memory,
// where the request's attempts and its answer's read find it, and the end,
// which the caller calls once the request returns, on every path. An error,
// with nothing reserved, when ctx ended first.
func (self *ClientStrategy) beginApiRequest(ctx context.Context) (context.Context, func(), error) {
	share := self.apiMemoryShare()
	if share == nil {
		return ctx, func() {}, nil
	}
	// a request made with an operation's memory, or within another
	// request's, is covered by it
	if memory := apiRequestMemoryFrom(ctx); memory != nil && memory.share == share && memory.lease() {
		return ctx, memory.endLease, nil
	}
	scope, _ := ctx.Value(apiRequestScopeKey{}).(*apiRequestScope)
	if memory := scope.held(share); memory != nil && memory.lease() {
		return withApiRequestMemory(ctx, memory), memory.endLease, nil
	}
	memory, err := self.newApiRequestMemory(ctx, share, self.settings.ApiRequestMemoryByteCount, false)
	if err != nil {
		return ctx, nil, err
	}
	if scope.hold(memory) {
		// the call ends it once the answer is decoded
		return withApiRequestMemory(ctx, memory), func() {}, nil
	}
	return withApiRequestMemory(ctx, memory), memory.end, nil
}

// Begins one API operation that makes requests and works on their answers (a
// window's discovery, an exit's setup): byteCount of the API share reserved
// within ctx (reserveApiMemory). Returns ctx with the operation's memory,
// which covers every request made in it, the memory itself, nil without a
// share or for a non-positive byteCount, when the operation's requests are
// charged as any request, and the end, which the caller calls once the
// operation ends, on every path. An error, with nothing reserved, when ctx
// ended first.
func (self *ClientStrategy) beginApiOperation(ctx context.Context, byteCount ByteCount) (context.Context, *apiRequestMemory, func(), error) {
	if byteCount <= 0 {
		return ctx, nil, func() {}, nil
	}
	memory, err := self.newApiRequestMemory(ctx, self.apiMemoryShare(), byteCount, true)
	if err != nil {
		return ctx, nil, nil, err
	}
	if memory == nil {
		return ctx, nil, func() {}, nil
	}
	return withApiRequestMemory(ctx, memory), memory, memory.end, nil
}

// One more request in flight with the memory, which keeps its reservation
// until endLease. False once its owner ended: the request reserves its own.
func (self *apiRequestMemory) lease() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.ended {
		return false
	}
	self.leaseCount += 1
	return true
}

func (self *apiRequestMemory) endLease() {
	self.stateLock.Lock()
	self.leaseCount -= 1
	release := self.releasableWithLock()
	self.stateLock.Unlock()
	if release {
		self.share.share.Release(self.byteCount)
	}
}

// The owner ended. The own reservation goes back once no attempt holds it
// and no covered request is in flight. May be called more than once.
func (self *apiRequestMemory) end() {
	self.stateLock.Lock()
	self.ended = true
	release := self.releasableWithLock()
	self.stateLock.Unlock()
	if release {
		self.share.share.Release(self.byteCount)
	}
}

// Marks the own reservation released when nothing holds it any more, and
// reports whether the caller releases it now.
func (self *apiRequestMemory) releasableWithLock() bool {
	if self.released || !self.ended || self.ownHeld || 0 < self.leaseCount {
		return false
	}
	self.released = true
	return true
}

// Takes one attempt's memory of the request: its own reservation when no
// other attempt holds it; otherwise a copy's, reserved in order from the share
// holding nothing, or the own reservation as soon as the attempt holding it
// ends, whichever comes first. Over the backstop's line a copy waits for the
// own reservation, looking again at the backstop at every
// MemoryBackstopSettings.WaitInterval, and goes on as soon as a reading is
// under the line: the attempt holding the own reservation may be on a route
// gone dark, which ends only at the request's timeout. An operation's
// attempts, and a nil memory's, are covered.
// Returns the release, which the attempt calls when it returns and which may
// be called more than once; false when ctx ended first, with nothing taken.
func (self *apiRequestMemory) acquireAttempt(ctx context.Context) (release func(), ok bool) {
	if self == nil || self.operation {
		return func() {}, true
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
		if self.copyByteCount <= 0 || self.backstop.Over() {
			if ended {
				// the own reservation is the last attempt's now
				return func() {}, true
			}
			// over the line, the next reading under it lets the copy go
			var lookAgain <-chan time.Time
			if 0 < self.copyByteCount {
				lookAgain = time.After(self.backstop.waitInterval())
			}
			select {
			case <-ownFree:
				continue
			case <-lookAgain:
				continue
			case <-ctx.Done():
				return nil, false
			}
		}
		reserved, waiter := self.share.share.tryReserveOrQueue(self.copyByteCount)
		if !reserved && waiter != nil {
			if self.copyWaitForTest != nil {
				self.copyWaitForTest()
			}
			select {
			case <-waiter.ready:
				reserved = true
			case <-ownFree:
				waiter.abandon()
				continue
			case <-ctx.Done():
				waiter.abandon()
				return nil, false
			}
		}
		if !reserved {
			// a share that admits no reservation covers the copy
			return func() {}, true
		}
		var releaseOnce sync.Once
		return func() {
			releaseOnce.Do(func() {
				self.share.share.Release(self.copyByteCount)
			})
		}, true
	}
}

// Gives the own reservation back to the request's next attempt, or to the
// share once the request ended.
func (self *apiRequestMemory) releaseOwn() {
	self.stateLock.Lock()
	self.ownHeld = false
	release := self.releasableWithLock()
	close(self.ownFree)
	self.ownFree = make(chan struct{})
	self.stateLock.Unlock()
	if release {
		self.share.share.Release(self.byteCount)
	}
}

// The part of the answer the own reservation covers, which one read at a time
// takes (readHttpResponseBodyReserved); 0 for an operation's, a nil memory's,
// or while another read holds it. A read gives a non-zero part back with
// returnAnswer.
func (self *apiRequestMemory) takeAnswer() ByteCount {
	if self == nil || self.answerByteCount <= 0 || !self.answerHeld.CompareAndSwap(false, true) {
		return 0
	}
	return self.answerByteCount
}

func (self *apiRequestMemory) returnAnswer() {
	self.answerHeld.Store(false)
}

// One API call through its decode (HttpPostWithRawFunction,
// HttpGetWithRawFunction): the memory of the first request the call makes
// through a strategy, which the call holds until its answer is decoded, and
// which its later requests, the retries of an idempotent operation, take
// again. Safe for concurrent use; a nil scope holds nothing.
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

// The memory the call holds in share, nil for none.
func (self *apiRequestScope) held(share *responseBodyLedgerShare) *apiRequestMemory {
	if self == nil {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.memory == nil || self.memory.share != share {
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
func (self *responseBodyLedgerShare) reserveHandshake(ctx context.Context, byteCount ByteCount, turn chan struct{}) (func(), error) {
	byteCount = min(max(0, byteCount), max(0, self.share.TotalByteCount()))
	if self.share.TryReserve(byteCount) {
		return func() {
			self.share.Release(byteCount)
		}, nil
	}
	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	// the share may have room again after the wait
	reservedByteCount := ByteCount(0)
	if self.share.TryReserve(byteCount) {
		reservedByteCount = byteCount
	}
	return func() {
		self.share.Release(reservedByteCount)
		// after the reservation, so the next holder finds it free
		<-turn
	}, nil
}

// dial, holding a new connection's handshake memory in the API share while it
// dials (ApiTlsHandshakeMemoryByteCount, see the file header). The share is
// read at each dial; without one the dial holds nothing. Called with the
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
		share := self.responseBodyShare.Load()
		if share == nil || self.settings.ApiRequestMemoryByteCount <= 0 {
			return dial(ctx, network, address)
		}
		release, err := share.reserveHandshake(ctx, self.settings.ApiTlsHandshakeMemoryByteCount, turn)
		if err != nil {
			return nil, err
		}
		defer release()
		return dial(ctx, network, address)
	}
}
