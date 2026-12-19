// The memory of API requests (net_http_api_memory.go; owner 2026-12-17).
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

// A request holds its measured cost (ApiRequestMemoryByteCount) in the API
// share from before it starts until its answer is decoded, and a request the
// share cannot fund waits for it in order holding nothing, then goes on as an
// earlier one ends. Before the charge a request held nothing but its answer's
// body while it was read, and every request went to the platform at once.
func TestApiRequestHoldsItsMemoryAndWaitsInOrderForTheShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := newApiMemoryTestRoute()
		strategy, ledger := newApiMemoryTestStrategy(t, route.answer)
		byteCount := strategy.settings.ApiRequestMemoryByteCount
		shareByteCount := ledger.TotalByteCount() / 2
		admittedCount := int(shareByteCount / byteCount)
		if admittedCount != 8 {
			t.Fatalf("the 512-KiB share admits %d requests of %d at once, want 8", admittedCount, byteCount)
		}

		requestCount := admittedCount + 2
		var wait sync.WaitGroup
		var failed atomic.Int64
		for range requestCount {
			wait.Add(1)
			go func() {
				defer wait.Done()
				var result map[string]any
				if _, err := HttpGetWithStrategy(t.Context(), strategy, "https://api.example/synthetic", "", &result, NewNoopApiCallback[*map[string]any]()); err != nil {
					failed.Add(1)
				}
			}()
		}
		synctest.Wait()
		if got := route.reachedCount(); got != admittedCount {
			t.Fatalf("%d requests reached the platform at once, want the %d the share funds", got, admittedCount)
		}
		if got := ledger.UsedByteCount(); got != ByteCount(admittedCount)*byteCount {
			t.Fatalf("the ledger holds %d for %d requests in flight, want %d each", got, admittedCount, byteCount)
		}

		route.answerWaiting()
		synctest.Wait()
		if got := route.reachedCount(); got != requestCount {
			t.Fatalf("%d requests reached the platform once the first were answered, want all %d", got, requestCount)
		}
		if got := ledger.UsedByteCount(); got != 2*byteCount {
			t.Fatalf("the ledger holds %d for the 2 requests in flight, want %d", got, 2*byteCount)
		}
		route.open()
		wait.Wait()
		if 0 < failed.Load() {
			t.Fatalf("%d requests failed", failed.Load())
		}
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the requests the ledger holds %d", got)
		}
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
		if got := ledger.UsedByteCount(); got != byteCount {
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
		if got := ledger.UsedByteCount(); got != 2*byteCount {
			t.Fatalf("under the line the ledger holds %d, want both requests' %d", got, 2*byteCount)
		}
		route.open()
		for _, done := range []chan error{firstDone, secondDone} {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the requests the ledger holds %d", got)
		}
	})
}

// An operation covers the requests made with it: they reserve nothing more,
// so operations that fill the share all reach the platform and end, where
// requests that each waited for room the operations hold would wait for
// themselves. Its reservation goes back once it has ended and the last
// request it covers has ended. A request made after it ended reserves its
// own.
func TestApiOperationCoversItsRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := newApiMemoryTestRoute()
		strategy, ledger := newApiMemoryTestStrategy(t, route.answer)
		shareByteCount := ledger.TotalByteCount() / 2
		operationByteCount := shareByteCount / 4

		type operation struct {
			memory *apiRequestMemory
			end    func()
			done   chan error
		}
		operations := []*operation{}
		for range 4 {
			ctx, memory, end, err := strategy.beginApiOperation(t.Context(), operationByteCount)
			if err != nil || memory == nil {
				t.Fatalf("the operation did not begin: %v", err)
			}
			op := &operation{memory: memory, end: end, done: make(chan error, 2)}
			operations = append(operations, op)
			for range 2 {
				go func() {
					_, err := HttpPostWithStrategyRaw(ctx, strategy, "https://api.example/synthetic", []byte("{}"), "")
					op.done <- err
				}()
			}
		}
		synctest.Wait()
		if got := route.reachedCount(); got != 8 {
			t.Fatalf("%d of the operations' 8 requests reached the platform, want all", got)
		}
		if got := ledger.UsedByteCount(); got != shareByteCount {
			t.Fatalf("the ledger holds %d, want the operations' %d and nothing for their requests", got, shareByteCount)
		}

		// the owner ends first; the reservation stays for the requests
		operations[0].end()
		if got := ledger.UsedByteCount(); got != shareByteCount {
			t.Fatalf("an ended operation with requests in flight gave back %d", shareByteCount-got)
		}
		// a request made with it once it ended reserves its own, and waits
		// for the full share
		lateDone := make(chan error, 1)
		go func() {
			_, err := HttpPostWithStrategyRaw(withApiRequestMemory(t.Context(), operations[0].memory), strategy, "https://api.example/synthetic", []byte("{}"), "")
			lateDone <- err
		}()
		synctest.Wait()
		if got := route.reachedCount(); got != 8 {
			t.Fatalf("a request after its operation ended reached the platform without room in the share")
		}

		route.answerWaiting()
		for _, op := range operations {
			for range 2 {
				if err := <-op.done; err != nil {
					t.Fatal(err)
				}
			}
		}
		synctest.Wait()
		// the first operation's reservation went back with its last request,
		// and the late request took room of its own
		if got := route.reachedCount(); got != 9 {
			t.Fatalf("the late request did not reach the platform once the ended operation gave its room back")
		}
		if got := ledger.UsedByteCount(); got != 3*operationByteCount+strategy.settings.ApiRequestMemoryByteCount {
			t.Fatalf("the ledger holds %d, want the 3 running operations' and the late request's", got)
		}
		route.open()
		if err := <-lateDone; err != nil {
			t.Fatal(err)
		}
		for _, op := range operations[1:] {
			op.end()
		}
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the operations the ledger holds %d", got)
		}
	})
}

// The answer of a request that holds memory takes its first
// ApiRequestAnswerByteCount from the request's reservation and reserves only
// the rest, and its read never waits in line: with the share full of
// requests whose answers are read at once, every read goes on, past the share
// one at a time. Before the charge a read waited in line for its whole body,
// which a full share of requests waiting on their reads would never give.
func TestApiRequestAnswerTakesItsPartOfTheRequestAndNeverWaitsInLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		ledger := NewTransferMemoryBudget(1024 * kib)
		strategy := &ClientStrategy{settings: DefaultClientStrategySettings()}
		strategy.SetResponseBodyBudget(ledger)
		settings := strategy.settings
		answerByteCount := settings.ApiRequestAnswerByteCount
		share := strategy.responseBodyBudget.Load()

		// a small answer: nothing past the request's own
		ctx, end, err := strategy.beginApiRequest(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		small := bytes.Repeat([]byte{0x31}, int(answerByteCount))
		body := &bodyLedgerTestBody{data: bytes.NewReader(small), budget: ledger}
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example/synthetic", nil)
		response := bodyLedgerTestResponse(body, int64(len(small)))
		response.Request = request
		read, err := readHttpResponseBodyReserved(response, settings.MaxHttpResponseBodyBytes, strategy.responseBodyLedger())
		if err != nil || !bytes.Equal(read, small) {
			t.Fatalf("the answer read %d bytes, %v", len(read), err)
		}
		if body.maxUsed != settings.ApiRequestMemoryByteCount {
			t.Fatalf("an answer of %d held %d in the ledger with its request, want the request's %d alone", len(small), body.maxUsed, settings.ApiRequestMemoryByteCount)
		}
		end()

		// the share full of requests, each reading a larger answer at once
		requestCount := int(share.share.TotalByteCount() / settings.ApiRequestMemoryByteCount)
		payload := bytes.Repeat([]byte{0x32}, 32*kib)
		gate := make(chan struct{})
		var wait sync.WaitGroup
		errs := make([]error, requestCount)
		// every request holds its memory before any answer is read, and the
		// requests end once every read returned, so the share stays full
		ctxs := make([]context.Context, requestCount)
		ends := make([]func(), requestCount)
		for i := range requestCount {
			ctx, end, err := strategy.beginApiRequest(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			ctxs[i], ends[i] = ctx, end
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
		if got := ledger.UsedByteCount(); got != share.share.TotalByteCount() {
			t.Fatalf("the ledger holds %d, want the full share %d", got, share.share.TotalByteCount())
		}
		if len(share.share.admissionRoot().reserveWaiters) != 0 {
			t.Fatal("a read of a request that holds memory waits in line")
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
		if got := strategy.ResponseBodyOverflowByteCount(); got != ByteCount(requestCount)*(ByteCount(len(payload))-answerByteCount) {
			t.Fatalf("the reads counted %d past the share, want each answer past its request's part, %d", got, ByteCount(requestCount)*(ByteCount(len(payload))-answerByteCount))
		}
		if got := ledger.UsedByteCount(); got != 0 {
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
		if got := ledger.UsedByteCount(); got != settings.ApiRequestMemoryByteCount+settings.ApiTlsHandshakeMemoryByteCount {
			t.Fatalf("while its connection dials the ledger holds %d, want the request's %d and the handshake's %d", got, settings.ApiRequestMemoryByteCount, settings.ApiTlsHandshakeMemoryByteCount)
		}
		close(gate)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the request the ledger holds %d", got)
		}

		// the share too full for the handshake
		strategy.networkChanged()
		synctest.Wait()
		fill := share.share.TotalByteCount() - settings.ApiRequestMemoryByteCount - settings.ApiTlsHandshakeMemoryByteCount/2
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
		if got := ledger.UsedByteCount(); got != fill+settings.ApiRequestMemoryByteCount {
			t.Fatalf("the ledger holds %d, want the fill and the request, the handshake past it", got)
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
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the request the ledger holds %d", got)
		}
	})
}

// A copy of a request that runs beside its first attempt holds a copy's
// memory of its own (ApiRequestCopyMemoryByteCount) while it runs, and takes the request's own reservation
// instead once the attempt holding it ends, giving up its place in line.
func TestApiRequestCopyHoldsItsOwnMemoryOrTakesTheRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ledger := NewTransferMemoryBudget(1024 * 1024)
		strategy := &ClientStrategy{settings: DefaultClientStrategySettings()}
		strategy.SetResponseBodyBudget(ledger)
		byteCount := strategy.settings.ApiRequestMemoryByteCount
		copyByteCount := strategy.settings.ApiRequestCopyMemoryByteCount
		share := strategy.responseBodyBudget.Load()

		ctx, end, err := strategy.beginApiRequest(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		memory := apiRequestMemoryFrom(ctx)
		releaseFirst, ok := memory.acquireAttempt(ctx)
		if !ok || ledger.UsedByteCount() != byteCount {
			t.Fatalf("the first attempt took more than the request's own: the ledger holds %d", ledger.UsedByteCount())
		}
		releaseCopy, ok := memory.acquireAttempt(ctx)
		if !ok || ledger.UsedByteCount() != byteCount+copyByteCount {
			t.Fatalf("a copy beside the first attempt holds %d, want a copy's %d of its own", ledger.UsedByteCount()-byteCount, copyByteCount)
		}
		releaseCopy()

		// the share full: a copy waits in line, then takes the own
		// reservation when the first attempt ends
		fill := share.share.TotalByteCount() - byteCount
		if !share.share.TryReserve(fill) {
			t.Fatal("the share did not take the fill")
		}
		copyTaken := make(chan func(), 1)
		go func() {
			release, ok := memory.acquireAttempt(ctx)
			if !ok {
				t.Error("the copy did not take memory")
			}
			copyTaken <- release
		}()
		synctest.Wait()
		if len(share.share.admissionRoot().reserveWaiters) != 1 {
			t.Fatal("the copy does not wait in line")
		}
		releaseFirst()
		releaseCopy = <-copyTaken
		synctest.Wait()
		if len(share.share.admissionRoot().reserveWaiters) != 0 {
			t.Fatal("the copy kept its place in line after it took the own reservation")
		}
		if got := ledger.UsedByteCount(); got != fill+byteCount {
			t.Fatalf("the ledger holds %d, want the fill and the request's own", got)
		}
		share.share.Release(fill)
		releaseCopy()
		end()
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the request the ledger holds %d", got)
		}
	})
}

// A copy of a request that found the backstop over its line looks again at
// each of the backstop's readings, and starts as soon as one is under the
// line, while the request's first attempt still holds the request's own
// memory: the copy of a request whose route went dark is what answers it.
// Before the fix the copy waited for the first attempt to end alone, and an
// attempt on a dark route ends at the request's timeout, so a request that
// started its copy during one reading over the line failed at its timeout.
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

		// the request's timeout
		timeout := 15 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		ctx, end, err := strategy.beginApiRequest(ctx)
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
