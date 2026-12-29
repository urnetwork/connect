// The memory of API requests (net_http_api_memory.go; owner 2026-12-17,
// 2026-12-19).
package connect

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A strategy with one answering route, given a 1-MiB connect ledger, the iOS
// device's at its 32-MiB target, whose API share is half. answer runs for each
// request that reaches the route; it may block.
func newApiMemoryTestStrategy(t *testing.T, answer func(request *http.Request)) (*ClientStrategy, *TransferMemoryBudget) {
	t.Helper()
	strategy := newBodyLedgerTestStrategy(t.Context(), func(request *http.Request) *http.Response {
		answer(request)
		return &http.Response{
			StatusCode:    http.StatusOK,
			Status:        "200 OK",
			Header:        http.Header{},
			ContentLength: 2,
			Body:          io.NopCloser(bytes.NewBufferString("{}")),
		}
	})
	ledger := NewTransferMemoryBudget(1024 * 1024)
	strategy.SetResponseBodyBudget(ledger)
	return strategy, ledger
}

// The requests that have reached a test route and wait there until released.
type apiMemoryTestRoute struct {
	stateLock sync.Mutex
	reached   int
	release   chan struct{}
}

func newApiMemoryTestRoute() *apiMemoryTestRoute {
	return &apiMemoryTestRoute{release: make(chan struct{})}
}

func (self *apiMemoryTestRoute) answer(request *http.Request) {
	release := func() chan struct{} {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.reached += 1
		return self.release
	}()
	<-release
}

func (self *apiMemoryTestRoute) reachedCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.reached
}

// Answers the requests waiting at the route, and every later one at once.
func (self *apiMemoryTestRoute) open() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	close(self.release)
}

// Answers the requests waiting at the route; later ones wait again.
func (self *apiMemoryTestRoute) answerWaiting() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	close(self.release)
	self.release = make(chan struct{})
}

// A request counts its measured cost (ApiRequestMemoryByteCount) in the API
// share from before it starts until its answer is decoded, admitting nothing,
// and the requests in flight are bounded by their concurrency limit, 32 at
// the iOS 1-MiB connect ledger: a request past it waits for a slot in order
// holding nothing, then goes on as an earlier one ends. The strict charging
// admitted each request's 64 KiB against the 512-KiB share, 8 at once. Before
// the charge a request held nothing but its answer's body while it was read,
// and every request went to the platform at once.
func TestApiRequestCountsItsMemoryAndWaitsForASlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := newApiMemoryTestRoute()
		strategy, ledger := newApiMemoryTestStrategy(t, route.answer)
		byteCount := strategy.settings.ApiRequestMemoryByteCount
		slotCount := strategy.settings.apiRequestMaxCount(ledger.TotalByteCount())
		if slotCount != 32 {
			t.Fatalf("the 1-MiB ledger lets %d requests run at once, want 32", slotCount)
		}

		requestCount := slotCount + 2
		var wait sync.WaitGroup
		var failed atomic.Int64
		for range requestCount {
			wait.Add(1)
			go func() {
				defer wait.Done()
				var result map[string]any
				if _, err := HttpGetWithStrategy(t.Context(), strategy, "https://api.example/key/synthetic", "", &result, NewNoopApiCallback[*map[string]any]()); err != nil {
					failed.Add(1)
				}
			}()
		}
		synctest.Wait()
		if got := route.reachedCount(); got != slotCount {
			t.Fatalf("%d requests reached the platform at once, want the %d the limit lets run", got, slotCount)
		}
		if counted, used := ledger.CountedByteCount(), ledger.UsedByteCount(); counted != ByteCount(slotCount)*byteCount || used != 0 {
			t.Fatalf("the ledger counts %d and admits %d for %d requests in flight, want %d each counted", counted, used, slotCount, byteCount)
		}

		route.answerWaiting()
		synctest.Wait()
		if got := route.reachedCount(); got != requestCount {
			t.Fatalf("%d requests reached the platform once the first were answered, want all %d", got, requestCount)
		}
		if got := ledger.CountedByteCount(); got != 2*byteCount {
			t.Fatalf("the ledger counts %d for the 2 requests in flight, want %d", got, 2*byteCount)
		}
		route.open()
		wait.Wait()
		if 0 < failed.Load() {
			t.Fatalf("%d requests failed", failed.Load())
		}
		if got := ledger.HeldByteCount(); got != 0 {
			t.Fatalf("after the requests the ledger holds %d", got)
		}
	})
}

// A contract request that waits for its slot runs on a goroutine of its own, and
// the ledger counts that goroutine's stack and what the request has built: each
// one that waits, and nothing more once it has given up or its request ran.
// Before, however many waited, the ledger showed only those that ran.
func TestApiCountsTheContractRequestsThatWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := newApiMemoryTestRoute()
		strategy := newBodyLedgerTestStrategy(t.Context(), func(request *http.Request) *http.Response {
			route.answer(request)
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				Header:        http.Header{},
				ContentLength: -1,
				Body:          io.NopCloser(bytes.NewBufferString(`{"pack":""}`)),
			}
		})
		ledger := NewTransferMemoryBudget(1024 * 1024)
		strategy.SetResponseBodyBudget(ledger)
		api := NewBringYourApi(t.Context(), strategy, "https://api.example")
		slotCount := strategy.settings.apiRequestMaxCount(ledger.TotalByteCount())
		runningByteCount := ByteCount(slotCount) * strategy.settings.ApiRequestMemoryByteCount
		waitingByteCount := strategy.settings.ApiRequestWaitingStackByteCount + strategy.settings.ApiRequestWaitingHeapByteCount
		if waitingByteCount <= 0 {
			t.Fatal("a request that waits counts nothing")
		}

		open := sync.OnceFunc(route.open)
		defer open()

		var answered, gaveUp atomic.Int64
		start := func(ctx context.Context, count int) {
			for range count {
				api.ConnectControlWithCtx(ctx, &ConnectControlArgs{}, NewApiCallback(func(_ *ConnectControlResult, err error) {
					if err == nil {
						answered.Add(1)
					} else if ctx.Err() != nil {
						gaveUp.Add(1)
					} else {
						t.Errorf("a request failed: %v", err)
					}
				}))
			}
			synctest.Wait()
		}
		check := func(when string, runningByteCount ByteCount, waitingCount int) {
			t.Helper()
			if got, want := ledger.CountedByteCount(), runningByteCount+ByteCount(waitingCount)*waitingByteCount; got != want {
				t.Fatalf("%s the ledger counts %d, want %d", when, got, want)
			}
		}

		start(t.Context(), slotCount)
		check("with every slot taken", runningByteCount, 0)
		start(t.Context(), 40)
		givingUpCtx, giveUp := context.WithCancel(t.Context())
		defer giveUp()
		start(givingUpCtx, 24)
		check("with 64 requests waiting", runningByteCount, 64)
		giveUp()
		synctest.Wait()
		if got := gaveUp.Load(); got != 24 {
			t.Fatalf("%d requests gave up, want 24", got)
		}
		check("after 24 gave up", runningByteCount, 40)
		route.answerWaiting()
		synctest.Wait()
		check("with the next in the slots", runningByteCount, 40-slotCount)
		open()
		synctest.Wait()
		if got := answered.Load(); got != int64(slotCount+40) {
			t.Fatalf("%d requests were answered, want %d", got, slotCount+40)
		}
		check("after the last", 0, 0)
	})
}

// While the strategy's memory backstop is over its line, API requests go one
// at a time: a second request waits, holding nothing, until the first ends,
// and then goes on. Under the line both run at once. Before the backstop
// reached the strategy's requests, every request ran at once over the line.
func TestApiRequestsGoOneAtATimeOverTheMemoryBackstopLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := newApiMemoryTestRoute()
		strategy, ledger := newApiMemoryTestStrategy(t, route.answer)
		var reading atomic.Int64
		backstopSettings := DefaultMemoryBackstopSettings()
		backstopSettings.LineByteCount = 25 * 1024 * 1024
		backstopSettings.Measure = func() ByteCount {
			return ByteCount(reading.Load())
		}
		backstop := NewMemoryBackstop(backstopSettings)
		strategy.SetMemoryBackstop(backstop)
		byteCount := strategy.settings.ApiRequestMemoryByteCount

		get := func(done chan<- error) {
			_, err := HttpGetWithStrategyRaw(t.Context(), strategy, "https://api.example/synthetic", "")
			done <- err
		}

		// over the line
		reading.Store(int64(backstopSettings.LineByteCount + 1))
		firstDone := make(chan error, 1)
		secondDone := make(chan error, 1)
		go get(firstDone)
		synctest.Wait()
		go get(secondDone)
		synctest.Wait()
		if got := route.reachedCount(); got != 1 {
			t.Fatalf("over the line %d requests reached the platform, want the first alone", got)
		}
		if got := ledger.HeldByteCount(); got != byteCount {
			t.Fatalf("over the line the ledger holds %d, want the first request's %d and nothing of the waiting one", got, byteCount)
		}
		route.answerWaiting()
		if err := <-firstDone; err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := route.reachedCount(); got != 2 {
			t.Fatalf("once the first ended %d requests reached the platform, want the second too", got)
		}
		route.answerWaiting()
		if err := <-secondDone; err != nil {
			t.Fatal(err)
		}
		if got := backstop.Stats().WaitedCount; got != 1 {
			t.Fatalf("%d requests waited for their turn, want the second", got)
		}

		// under the line, read once the last reading's interval passed
		reading.Store(int64(backstopSettings.LineByteCount))
		time.Sleep(backstopSettings.MeasureInterval)
		go get(firstDone)
		go get(secondDone)
		synctest.Wait()
		if got := route.reachedCount(); got != 4 {
			t.Fatalf("under the line %d requests reached the platform, want both at once", got-2)
		}
		if got := ledger.HeldByteCount(); got != 2*byteCount {
			t.Fatalf("under the line the ledger holds %d, want both requests' %d", got, 2*byteCount)
		}
		route.open()
		for _, done := range []chan error{firstDone, secondDone} {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if got := ledger.HeldByteCount(); got != 0 {
			t.Fatalf("after the requests the ledger holds %d", got)
		}
	})
}

// With no concurrency limit (ApiRequestConcurrencyLedgerMultiple
// non-positive) the requests run at once under the backstop's line, and over
// it still go one at a time, the one that goes racing its copies as it would
// under it. Before, a strategy with no limit had no slots to tell one
// request alone by: over the line every request ran at once, and each one's
// copies waited for its own attempt though no other request was in flight.
func TestApiRequestsWithoutALimitGoOneAtATimeOverTheMemoryBackstopLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := newApiMemoryTestRoute()
		strategy := newBodyLedgerTestStrategy(t.Context(), func(request *http.Request) *http.Response {
			route.answer(request)
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				Header:        http.Header{},
				ContentLength: 2,
				Body:          io.NopCloser(bytes.NewBufferString("{}")),
			}
		})
		strategy.settings.ApiRequestConcurrencyLedgerMultiple = 0
		ledger := NewTransferMemoryBudget(1024 * 1024)
		strategy.SetResponseBodyBudget(ledger)
		backstop, reading := newMemoryBackstopTest(1024, 0)
		strategy.SetMemoryBackstop(backstop)
		get := func(done chan<- error) {
			_, err := HttpGetWithStrategyRaw(t.Context(), strategy, "https://api.example/key/synthetic", "")
			done <- err
		}

		// over the line
		reading.byteCount.Store(1024 + 1)
		dones := []chan error{make(chan error, 1), make(chan error, 1)}
		for _, done := range dones {
			go get(done)
		}
		synctest.Wait()
		if got := route.reachedCount(); got != 1 {
			t.Fatalf("over the line %d requests reached the platform with no limit, want the first alone", got)
		}
		memory := strategy.responseBodyBudget.Load()
		if memory.requestSlots == nil || memory.requestSlots.UsedByteCount() != 1 {
			t.Fatal("the request in flight holds no slot to tell it is alone by")
		}
		route.answerWaiting()
		synctest.Wait()
		if got := route.reachedCount(); got != 2 {
			t.Fatalf("once the first ended %d requests reached the platform, want the second too", got)
		}
		route.answerWaiting()
		for _, done := range dones {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}

		// under the line: no limit
		reading.byteCount.Store(1024)
		requestCount := 2 * DefaultClientStrategySettings().apiRequestMaxCount(ledger.TotalByteCount())
		underDones := make([]chan error, requestCount)
		for i := range underDones {
			underDones[i] = make(chan error, 1)
			go get(underDones[i])
		}
		synctest.Wait()
		if got := route.reachedCount(); got != 2+requestCount {
			t.Fatalf("under the line %d of %d requests reached the platform, want all: there is no limit", got-2, requestCount)
		}
		route.open()
		for _, done := range underDones {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if got := ledger.HeldByteCount(); got != 0 {
			t.Fatalf("after the requests the ledger holds %d", got)
		}
	})
}

// An operation covers the requests made with it: they count nothing more and
// take no slot, so operations whose requests pass the limit all reach the
// platform and end. Its count goes back once it has ended and the last
// request it covers has ended. A request made after it ended counts its own
// and takes a slot.
func TestApiOperationCoversItsRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := newApiMemoryTestRoute()
		strategy, ledger := newApiMemoryTestStrategy(t, route.answer)
		share := strategy.responseBodyBudget.Load()
		slotCount := strategy.settings.apiRequestMaxCount(ledger.TotalByteCount())
		operationByteCount := ledger.TotalByteCount() / 8
		const operationCount = 4
		requestCount := slotCount/operationCount + 1

		type operation struct {
			memory *apiRequestMemory
			end    func()
			done   chan error
		}
		operations := []*operation{}
		for range operationCount {
			ctx, memory, end, err := strategy.beginApiOperation(t.Context(), operationByteCount, apiOperationCounted)
			if err != nil || memory == nil {
				t.Fatalf("the operation did not begin: %v", err)
			}
			op := &operation{memory: memory, end: end, done: make(chan error, requestCount)}
			operations = append(operations, op)
			for range requestCount {
				go func() {
					_, err := HttpPostWithStrategyRaw(ctx, strategy, "https://api.example/synthetic", []byte("{}"), "")
					op.done <- err
				}()
			}
		}
		synctest.Wait()
		if got := route.reachedCount(); got != operationCount*requestCount {
			t.Fatalf("%d of the operations' %d requests reached the platform, want all", got, operationCount*requestCount)
		}
		if got := ledger.CountedByteCount(); got != operationCount*operationByteCount {
			t.Fatalf("the ledger counts %d, want the operations' %d and nothing for their requests", got, operationCount*operationByteCount)
		}
		if got := share.requestSlots.UsedByteCount(); got != 0 {
			t.Fatalf("the operations' requests took %d slots", got)
		}

		// the owner ends first; the count stays for the requests
		operations[0].end()
		if got := ledger.CountedByteCount(); got != operationCount*operationByteCount {
			t.Fatalf("an ended operation with requests in flight gave back %d", operationCount*operationByteCount-got)
		}
		// a request made with it once it ended counts its own
		lateDone := make(chan error, 1)
		go func() {
			_, err := HttpPostWithStrategyRaw(withApiRequestMemory(t.Context(), operations[0].memory), strategy, "https://api.example/synthetic", []byte("{}"), "")
			lateDone <- err
		}()
		synctest.Wait()
		if got := share.requestSlots.UsedByteCount(); got != 1 {
			t.Fatalf("a request after its operation ended holds %d slots, want its own", got)
		}
		if got := ledger.CountedByteCount(); got != operationCount*operationByteCount+strategy.settings.ApiRequestMemoryByteCount {
			t.Fatalf("the ledger counts %d, want the operations' and the late request's", got)
		}

		route.open()
		for _, op := range operations {
			for range requestCount {
				if err := <-op.done; err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := <-lateDone; err != nil {
			t.Fatal(err)
		}
		// the first operation's count went back with its last request
		if got := ledger.CountedByteCount(); got != (operationCount-1)*operationByteCount {
			t.Fatalf("the ledger counts %d, want the %d running operations'", got, operationCount-1)
		}
		for _, op := range operations[1:] {
			op.end()
		}
		if got := ledger.HeldByteCount(); got != 0 || share.requestSlots.UsedByteCount() != 0 {
			t.Fatalf("after the operations the ledger holds %d and %d slots are taken", got, share.requestSlots.UsedByteCount())
		}
	})
}

// An exit's setup is large work, admitted against its room, the share's size,
// and waits for it in arrival order within its context holding nothing; it
// counts the same in the share. The answers of the requests it covers never
// wait in line for the share, also with the share full: they read past it.
func TestApiExitSetupsWaitForTheirRoomInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategy, ledger := newApiMemoryTestStrategy(t, func(request *http.Request) {})
		share := strategy.responseBodyBudget.Load()
		setupByteCount := share.share.TotalByteCount() / 2

		ends := make(chan func(), 3)
		begin := func() {
			_, _, end, err := strategy.beginApiOperation(t.Context(), setupByteCount, apiOperationAdmitted)
			if err != nil {
				t.Error(err)
				return
			}
			ends <- end
		}
		go begin()
		go begin()
		synctest.Wait()
		go begin()
		synctest.Wait()
		if len(ends) != 2 {
			t.Fatalf("%d setups began, want the 2 their room holds", len(ends))
		}
		if got := ledger.CountedByteCount(); got != 2*setupByteCount || ledger.UsedByteCount() != 0 {
			t.Fatalf("the ledger counts %d and admits %d, want the 2 setups' %d counted and nothing waiting", got, ledger.UsedByteCount(), 2*setupByteCount)
		}
		(<-ends)()
		synctest.Wait()
		if len(ends) != 2 {
			t.Fatal("the waiting setup did not begin once a setup ended")
		}
		(<-ends)()

		// the setup's request reads its answer past a full share
		ctx, _, end, err := strategy.beginApiOperation(t.Context(), setupByteCount, apiOperationAdmitted)
		if err != nil {
			t.Fatal(err)
		}
		fill := share.share.TotalByteCount()
		if !share.share.TryReserve(fill) {
			t.Fatal("the share did not take the fill")
		}
		payload := bytes.Repeat([]byte{0x33}, 16*1024)
		body := &bodyLedgerTestBody{data: bytes.NewReader(payload), budget: ledger}
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example/synthetic", nil)
		response := bodyLedgerTestResponse(body, int64(len(payload)))
		response.Request = request
		read, err := readHttpResponseBodyReserved(response, strategy.settings.MaxHttpResponseBodyBytes, strategy.responseBodyLedger())
		if err != nil || !bytes.Equal(read, payload) {
			t.Fatalf("the setup's answer read %d bytes, %v", len(read), err)
		}
		share.share.Release(fill)
		end()
		(<-ends)()
		if got := ledger.HeldByteCount(); got != 0 || share.setupRoom.UsedByteCount() != 0 {
			t.Fatalf("after the setups the ledger holds %d and their room %d", got, share.setupRoom.UsedByteCount())
		}
	})
}

// No request's count makes an answer's read wait: with every slot taken by
// requests that count four times the share, their answers are admitted
// against the share as they are read, in order, and all are read.
func TestApiRequestCountsNeverHoldBackTheirAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		ledger := NewTransferMemoryBudget(1024 * kib)
		strategy := &ClientStrategy{settings: DefaultClientStrategySettings()}
		strategy.SetResponseBodyBudget(ledger)
		settings := strategy.settings
		share := strategy.responseBodyBudget.Load()
		requestCount := settings.apiRequestMaxCount(ledger.TotalByteCount())
		payload := bytes.Repeat([]byte{0x32}, 32*kib)
		gate := make(chan struct{})
		var wait sync.WaitGroup
		errs := make([]error, requestCount)
		ctxs := make([]context.Context, requestCount)
		ends := make([]func(), requestCount)
		for i := range requestCount {
			ctx, end, err := strategy.beginApiRequest(t.Context(), smallAnswerTestTarget, 0)
			if err != nil {
				t.Fatal(err)
			}
			ctxs[i], ends[i] = ctx, end
		}
		if counted := share.share.CountedByteCount(); counted < 4*share.share.TotalByteCount() {
			t.Fatalf("the requests count %d of a %d-byte share, want 4 times it", counted, share.share.TotalByteCount())
		}
		for i, ctx := range ctxs {
			wait.Add(1)
			go func() {
				defer wait.Done()
				body := &bodyLedgerTestBody{data: bytes.NewReader(payload), budget: ledger, gate: gate, reading: &atomic.Int64{}, maxReading: &atomic.Int64{}}
				request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example/synthetic", nil)
				response := bodyLedgerTestResponse(body, int64(len(payload)))
				response.Request = request
				_, errs[i] = readHttpResponseBodyReserved(response, settings.MaxHttpResponseBodyBytes, strategy.responseBodyLedger())
			}()
		}
		synctest.Wait()
		if got, want := ledger.UsedByteCount(), share.share.TotalByteCount(); got != want {
			t.Fatalf("the ledger admits %d for the reads, want the full share %d", got, want)
		}
		close(gate)
		wait.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("answer %d: %v", i, err)
			}
		}
		for _, end := range ends {
			end()
		}
		if got := ledger.HeldByteCount(); got != 0 {
			t.Fatalf("after the reads the ledger holds %d", got)
		}
	})
}

// A new connection of the strategy's API client holds its handshake
// (ApiTlsHandshakeMemoryByteCount) in the API share while it dials, beside
// the request waiting for it, and gives it back when the dial ends. With the
// share too full for it, it dials past the share holding its route's
// handshake turn, never waiting in line behind the requests that wait for it.
// Before the charge a dial held nothing.
func TestApiConnectionHoldsItsHandshakeWhileItDials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const serverName = "api.example"
		server := newMemoryBoundHttp2Server(t, serverName)
		strategy, dialer := newRetirementTestStrategy(t)
		dialer.httpDialTlsContext = server.dialTlsContext
		ledger := NewTransferMemoryBudget(1024 * 1024)
		strategy.SetResponseBodyBudget(ledger)
		settings := strategy.settings
		share := strategy.responseBodyBudget.Load()

		gate := make(chan struct{})
		server.setGate(gate)
		get := func() error {
			read, err := HttpGetWithStrategyRaw(t.Context(), strategy, "https://"+serverName+"/", "")
			if err == nil && string(read) != "ok" {
				t.Errorf("the answer read %q", read)
			}
			return err
		}
		done := make(chan error, 1)
		go func() {
			done <- get()
		}()
		synctest.Wait()
		if used, counted := ledger.UsedByteCount(), ledger.CountedByteCount(); used != settings.ApiTlsHandshakeMemoryByteCount || counted != settings.ApiRequestMemoryByteCount {
			t.Fatalf("while its connection dials the ledger admits %d and counts %d, want the handshake's %d and the request's %d", used, counted, settings.ApiTlsHandshakeMemoryByteCount, settings.ApiRequestMemoryByteCount)
		}
		close(gate)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := ledger.HeldByteCount(); got != 0 {
			t.Fatalf("after the request the ledger holds %d", got)
		}

		// the share too full for the handshake
		strategy.networkChanged()
		synctest.Wait()
		fill := share.share.TotalByteCount() - settings.ApiTlsHandshakeMemoryByteCount/2
		if !share.share.TryReserve(fill) {
			t.Fatal("the share did not take the fill")
		}
		gate = make(chan struct{})
		server.setGate(gate)
		go func() {
			done <- get()
		}()
		synctest.Wait()
		if handshaking, _ := server.counts(); handshaking != 1 {
			t.Fatalf("%d dials in their handshakes, want the one past the share", handshaking)
		}
		if len(dialer.apiHandshakeTurn) != 1 {
			t.Fatal("the dial past the share does not hold its route's handshake turn")
		}
		if got := ledger.UsedByteCount(); got != fill {
			t.Fatalf("the ledger admits %d, want the fill, the handshake past it", got)
		}
		close(gate)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(dialer.apiHandshakeTurn) != 0 {
			t.Fatal("the handshake turn stayed held after its dial")
		}
		share.share.Release(fill)
		if got := ledger.HeldByteCount(); got != 0 {
			t.Fatalf("after the request the ledger holds %d", got)
		}
	})
}

// A copy of a request that runs beside its first attempt counts a copy's
// memory of its own (ApiRequestCopyMemoryByteCount) while it runs and starts
// at once, also with the share full: it is outside the request's slot and
// admits nothing. Once the attempt holding the request's own count ends, the
// next attempt takes it. The strict charging made a copy reserve from the
// share, and a full share kept it from starting.
func TestApiRequestCopyCountsItsOwnMemoryAndStartsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ledger := NewTransferMemoryBudget(1024 * 1024)
		strategy := &ClientStrategy{settings: DefaultClientStrategySettings()}
		strategy.SetResponseBodyBudget(ledger)
		byteCount := strategy.settings.ApiRequestMemoryByteCount
		copyByteCount := strategy.settings.ApiRequestCopyMemoryByteCount
		share := strategy.responseBodyBudget.Load()

		ctx, end, err := strategy.beginApiRequest(t.Context(), smallAnswerTestTarget, 0)
		if err != nil {
			t.Fatal(err)
		}
		memory := apiRequestMemoryFrom(ctx)
		releaseFirst, ok := memory.acquireAttempt(ctx)
		if !ok || ledger.CountedByteCount() != byteCount {
			t.Fatalf("the first attempt took more than the request's own: the ledger counts %d", ledger.CountedByteCount())
		}
		fill := share.share.TotalByteCount()
		if !share.share.TryReserve(fill) {
			t.Fatal("the share did not take the fill")
		}
		releaseCopy, ok := memory.acquireAttempt(ctx)
		if !ok || ledger.CountedByteCount() != byteCount+copyByteCount {
			t.Fatalf("a copy beside the first attempt counts %d, want a copy's %d of its own", ledger.CountedByteCount()-byteCount, copyByteCount)
		}
		releaseCopy()
		releaseCopy()
		releaseFirst()
		releaseNext, ok := memory.acquireAttempt(ctx)
		if !ok || ledger.CountedByteCount() != byteCount {
			t.Fatalf("the attempt after the first counts %d, want the request's own alone", ledger.CountedByteCount()-byteCount)
		}
		releaseNext()
		share.share.Release(fill)
		end()
		if got := ledger.HeldByteCount(); got != 0 {
			t.Fatalf("after the request the ledger holds %d", got)
		}
	})
}

// A copy of a request that found the backstop over its line, with another
// request in flight, looks again at each of the backstop's readings, and
// starts as soon as one is under the line, while the request's first attempt
// still holds the request's own memory: the copy of a request whose route
// went dark is what answers it. Before the fix the copy waited for the first
// attempt to end alone, and an attempt on a dark route ends at the request's
// timeout, so a request that started its copy during one reading over the
// line failed at its timeout.
func TestApiRequestCopyStartsOnceTheBackstopReadsUnderItsLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ledger := NewTransferMemoryBudget(1024 * 1024)
		strategy := &ClientStrategy{settings: DefaultClientStrategySettings()}
		strategy.SetResponseBodyBudget(ledger)
		var reading atomic.Int64
		backstopSettings := DefaultMemoryBackstopSettings()
		backstopSettings.LineByteCount = 25 * 1024 * 1024
		backstopSettings.Measure = func() ByteCount {
			return ByteCount(reading.Load())
		}
		backstop := NewMemoryBackstop(backstopSettings)
		strategy.SetMemoryBackstop(backstop)

		// another request in flight
		_, endOther, err := strategy.beginApiRequest(t.Context(), smallAnswerTestTarget, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer endOther()
		// the request's timeout
		timeout := 15 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		ctx, end, err := strategy.beginApiRequest(ctx, smallAnswerTestTarget, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer end()
		memory := apiRequestMemoryFrom(ctx)
		// the first attempt, on the route that went dark, holds the request's
		// own memory until the timeout
		releaseFirst, ok := memory.acquireAttempt(ctx)
		if !ok {
			t.Fatal("the first attempt took no memory")
		}
		defer releaseFirst()

		// one reading over the line as the copy starts, then the process is
		// under it
		reading.Store(int64(backstopSettings.LineByteCount + 1))
		time.Sleep(backstopSettings.MeasureInterval)
		if !backstop.Over() {
			t.Fatal("the backstop does not read over its line")
		}
		started := make(chan time.Duration, 1)
		go func() {
			release, ok := memory.acquireAttempt(ctx)
			if !ok {
				started <- -1
				return
			}
			started <- 0
			release()
		}()
		synctest.Wait()
		select {
		case <-started:
			t.Fatal("the copy started with the backstop over its line")
		default:
		}
		reading.Store(int64(backstopSettings.LineByteCount / 2))
		start := time.Now()
		elapsed := <-started
		if 0 <= elapsed {
			elapsed = time.Since(start)
		}
		if elapsed < 0 {
			t.Fatalf("API_COPY_WAITS_OUT_ITS_REQUEST: the copy never looked at the backstop again and failed at the request's %s timeout", timeout)
		}
		if limit := backstopSettings.WaitInterval + backstopSettings.MeasureInterval; limit < elapsed {
			t.Fatalf("the copy started %s after the reading fell under the line, want within one wait and one reading, %s", elapsed, limit)
		}
	})
}

// Requests whose first attempts hold a route that went dark each start a copy
// on another route at once, also when their own memory fills the API share,
// and the copies answer them. Root cause: the strict charging reserved each
// request's 64 KiB from the API share before it started and each copy's 16
// KiB from the share beside it, so 8 requests filled the iOS share of 512
// KiB, no copy could start, and all 8 failed at their 15-s timeout, where
// main answers them on the other route (the charging review's dark-route
// scenario).
func TestApiRequestsOnADarkRouteStartTheirCopiesWithTheShareFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ledger := NewTransferMemoryBudget(1024 * 1024)
		strategy := &ClientStrategy{settings: DefaultClientStrategySettings()}
		strategy.SetResponseBodyBudget(ledger)
		share := strategy.responseBodyBudget.Load()
		requestCount := int(share.share.TotalByteCount() / strategy.settings.ApiRequestMemoryByteCount)
		timeout := 15 * time.Second

		var startedCount atomic.Int32
		var failedCount atomic.Int32
		dark := make(chan struct{})
		var requests sync.WaitGroup
		for range requestCount {
			requests.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), timeout)
				defer cancel()
				ctx, end, err := strategy.beginApiRequest(ctx, smallAnswerTestTarget, 0)
				if err != nil {
					failedCount.Add(1)
					return
				}
				defer end()
				memory := apiRequestMemoryFrom(ctx)
				// the first attempt, on the dark route, holds the request's
				// own memory until the timeout
				releaseFirst, ok := memory.acquireAttempt(ctx)
				if !ok {
					failedCount.Add(1)
					return
				}
				defer releaseFirst()
				// the route goes dark once every request is on it
				<-dark
				releaseCopy, ok := memory.acquireAttempt(ctx)
				if !ok {
					failedCount.Add(1)
					return
				}
				startedCount.Add(1)
				releaseCopy()
			})
		}
		synctest.Wait()
		close(dark)
		synctest.Wait()
		started := int(startedCount.Load())
		requests.Wait()
		if started != requestCount || failedCount.Load() != 0 {
			t.Fatalf("API_COPIES_STARVE_ON_A_FULL_SHARE: %d of %d requests on a dark route started their copy at once, and %d failed at their %s timeout",
				started, requestCount, failedCount.Load(), timeout)
		}
	})
}

// A window's discovery takes a slot of the requests' concurrency limit, as the
// request it is takes one: with every slot held by requests, a discovery
// waits for one holding nothing, and begins once a request gives its slot
// back. Root cause: a discovery was counted alone, outside the limit, so
// nothing bounded the discoveries in flight
// (TestMemoryBoundScratchControlDiscoveryInFlight).
func TestApiDiscoveryTakesASlotOfTheRequestsLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ledger := NewTransferMemoryBudget(1024 * 1024)
		strategy := &ClientStrategy{settings: DefaultClientStrategySettings()}
		strategy.SetResponseBodyBudget(ledger)
		slotCount := strategy.settings.apiRequestMaxCount(ledger.TotalByteCount())
		ends := []func(){}
		for range slotCount {
			_, end, err := strategy.beginApiRequest(t.Context(), smallAnswerTestTarget, 0)
			if err != nil {
				t.Fatal(err)
			}
			ends = append(ends, end)
		}
		discoveryByteCount := DefaultApiMultiClientGeneratorSettings().discoveryMemoryByteCount(16)
		begun := make(chan func(), 1)
		go func() {
			_, _, end, err := strategy.beginApiOperation(t.Context(), discoveryByteCount, apiOperationRequest)
			if err != nil {
				begun <- nil
				return
			}
			begun <- end
		}()
		synctest.Wait()
		select {
		case <-begun:
			t.Fatalf("API_DISCOVERY_OUTSIDE_THE_LIMIT: a discovery began with all %d slots of the requests' limit held", slotCount)
		default:
		}
		ends[0]()
		end := <-begun
		if end == nil {
			t.Fatal("the discovery did not begin once a slot was free")
		}
		end()
		for _, end := range ends[1:] {
			end()
		}
		if got := ledger.HeldByteCount(); got != 0 {
			t.Fatalf("after the requests and the discovery the ledger holds %d", got)
		}
	})
}

// Over the backstop's line the requests go one at a time, and the one in
// flight races its copies as it does under the line: a request whose first
// attempt went to the preferred route, which went dark, is answered by its
// copy on the other route as without a ledger, while the backstop reads over
// its line throughout. Before the fix its copy waited for the dark attempt to
// end, which it did at the request's timeout, so the request failed, and
// every request behind it waited for its slot (the charging review's race
// test with the backstop over its line).
func TestApiRequestAloneOverTheLineRacesItsCopies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		strategy := newGetHedgeTestStrategy(ctx, DefaultClientStrategySettings())
		// before the routes: setting the ledger drops the dialers' clients
		strategy.SetResponseBodyBudget(NewTransferMemoryBudget(1024 * 1024))
		backstopSettings := DefaultMemoryBackstopSettings()
		backstopSettings.LineByteCount = 1000
		backstopSettings.Measure = func() ByteCount {
			return 2000
		}
		backstop := NewMemoryBackstop(backstopSettings)
		strategy.SetMemoryBackstop(backstop)
		addGetHedgeTestRoute(strategy, true, 0, func(request *http.Request) (*http.Response, error) {
			<-request.Context().Done()
			return nil, request.Context().Err()
		})
		addGetHedgeTestRoute(strategy, false, 1, func(request *http.Request) (*http.Response, error) {
			getHedgeTestWritten(request)
			time.Sleep(100 * time.Millisecond)
			response := getHedgeTestResponse(request)
			response.ContentLength = 7
			return response, nil
		})
		start := time.Now()
		_, err := HttpGetWithStrategyRaw(ctx, strategy, "https://api.example/key/0", "")
		elapsed := time.Since(start)
		if !backstop.Over() {
			t.Fatal("the backstop does not read over its line")
		}
		if err != nil {
			t.Fatalf("API_REQUEST_OVER_THE_LINE_WAITS_ON_ITS_DARK_ATTEMPT: the request failed after %s: %v", elapsed, err)
		}
		// without a ledger it is answered at 1.1 s: the GET head start, then
		// the copy's answer
		if limit := 2 * time.Second; limit < elapsed {
			t.Fatalf("API_REQUEST_OVER_THE_LINE_WAITS_ON_ITS_DARK_ATTEMPT: the request was answered after %s, past %s", elapsed, limit)
		}
	})
}

// A context that counts the reads of its client info. Building a request
// reads it for the request's header (setClientInfoHeader); nothing a request
// does before its build reads it.
type apiRequestBuildCountingContext struct {
	context.Context
	clientInfoReadCount atomic.Int64
}

func (self *apiRequestBuildCountingContext) Value(key any) any {
	if _, ok := key.(clientInfoContextKey); ok {
		self.clientInfoReadCount.Add(1)
	}
	return self.Context.Value(key)
}

// A request waiting for its slot of the API requests' limit holds nothing it
// built: a POST and a GET each take their slot and their memory first and are
// built after (their url, headers, hello and body), so while every slot is
// taken the waiting request has built none of it. The test takes every slot,
// and at the request's wait in line (apiMemoryWaitForTest) reads whether the
// request was built yet; once a slot frees, the request is built and
// answered. Root cause (e207c4d2): httpPostWithStrategyRaw and
// HttpGetWithStrategyRaw built the request, its headers and its hello, waited
// for the rate limit's turn, and only then for the slot, so every request
// waiting for the share held them (TestMemoryBoundScratchControlMintInFlight:
// 8 to 19 KB a waiting mint, which failed 16 of 30 runs).
func TestApiRequestWaitingForItsSlotHoldsNothingItBuilt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		strategy, ledger := newApiMemoryTestStrategy(t, func(request *http.Request) {})
		slotCount := strategy.settings.apiRequestMaxCount(ledger.TotalByteCount())
		ends := []func(){}
		for range slotCount {
			_, end, err := strategy.beginApiRequest(t.Context(), smallAnswerTestTarget, 0)
			if err != nil {
				t.Fatal(err)
			}
			ends = append(ends, end)
		}

		var stateLock sync.Mutex
		var current *apiRequestBuildCountingContext
		// the client info reads of the request at each of its waits
		readsAtWaits := []int64{}
		strategy.settings.apiMemoryWaitForTest = func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			readsAtWaits = append(readsAtWaits, current.clientInfoReadCount.Load())
		}

		calls := []struct {
			method string
			call   func(ctx context.Context) ([]byte, error)
		}{
			{http.MethodPost, func(ctx context.Context) ([]byte, error) {
				return HttpPostWithStrategyRaw(ctx, strategy, "https://api.example/synthetic", []byte(`{"synthetic":true}`), "")
			}},
			{http.MethodGet, func(ctx context.Context) ([]byte, error) {
				return HttpGetWithStrategyRaw(ctx, strategy, "https://api.example/synthetic", "")
			}},
		}
		for _, c := range calls {
			ctx := &apiRequestBuildCountingContext{Context: t.Context()}
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				current = ctx
				readsAtWaits = readsAtWaits[:0]
			}()
			done := make(chan error, 1)
			go func() {
				_, err := c.call(ctx)
				done <- err
			}()
			synctest.Wait()
			readsAtWait := func() []int64 {
				stateLock.Lock()
				defer stateLock.Unlock()
				return append([]int64(nil), readsAtWaits...)
			}()
			if len(readsAtWait) != 1 {
				t.Fatalf("%s: %d waits for a slot with all %d taken, want one", c.method, len(readsAtWait), slotCount)
			}
			if readsAtWait[0] != 0 {
				t.Errorf("API_REQUEST_BUILT_BEFORE_ITS_SLOT: %s: waiting for its slot, the request had read its client info %d times for its headers, want it built only once its slot is taken", c.method, readsAtWait[0])
			}

			// a slot frees: the request takes it, is built and is answered
			ends[0]()
			ends = ends[1:]
			if err := <-done; err != nil {
				t.Fatalf("%s: %v", c.method, err)
			}
			if ctx.clientInfoReadCount.Load() == 0 {
				t.Fatalf("%s: answered without reading its client info for its headers", c.method)
			}
			// the slot taken back, so the next request waits
			_, end, err := strategy.beginApiRequest(t.Context(), smallAnswerTestTarget, 0)
			if err != nil {
				t.Fatal(err)
			}
			ends = append(ends, end)
		}
		for _, end := range ends {
			end()
		}
		if got := ledger.HeldByteCount(); got != 0 {
			t.Fatalf("after the requests the ledger holds %d", got)
		}
	})
}
