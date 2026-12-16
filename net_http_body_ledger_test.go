// The memory of API response bodies being read (net_http_body_ledger.go; owner
// 2026-12-15).
package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

// A body that records what the ledger holds at each read, and that a test can
// hold at its first read until gate closes.
type bodyLedgerTestBody struct {
	data   *bytes.Reader
	budget *TransferMemoryBudget
	gate   <-chan struct{}
	// readers inside a held read, shared by the bodies of one test
	reading    *atomic.Int64
	maxReading *atomic.Int64
	maxUsed    ByteCount
	started    bool
	// the read reached the body's end
	ended bool
}

func (self *bodyLedgerTestBody) Read(p []byte) (int, error) {
	self.maxUsed = max(self.maxUsed, self.budget.UsedByteCount())
	if !self.started {
		self.started = true
		if self.gate != nil {
			reading := self.reading.Add(1)
			for {
				maxReading := self.maxReading.Load()
				if reading <= maxReading || self.maxReading.CompareAndSwap(maxReading, reading) {
					break
				}
			}
			<-self.gate
			self.reading.Add(-1)
		}
	}
	// small reads, as a socket gives them
	n, err := self.data.Read(p[:min(len(p), 16*1024)])
	if err == io.EOF {
		self.ended = true
	}
	return n, err
}

func bodyLedgerTestResponse(body *bodyLedgerTestBody, contentLength int64) *http.Response {
	return &http.Response{
		ContentLength: contentLength,
		Body:          io.NopCloser(body),
	}
}

func bodyLedgerTestLedger(budget *TransferMemoryBudget, overflow *atomic.Int64) *responseBodyLedger {
	return &responseBodyLedger{
		budget:            budget,
		estimateByteCount: DefaultClientStrategySettings().ResponseBodyReserveByteCount,
		overflowByteCount: overflow,
	}
}

// An API answer with a Content-Length holds exactly that in the owner's
// ledger while it is read, and gives it back when the read returns. Before
// the ledger the read held nothing: the bodies of a storm's answers were
// outside every ledger.
func TestResponseBodyWithAContentLengthReservesExactly(t *testing.T) {
	const kib = 1024
	budget := NewTransferMemoryBudget(1024 * kib)
	overflow := &atomic.Int64{}
	payload := bytes.Repeat([]byte{0x5a}, 300*kib)
	body := &bodyLedgerTestBody{data: bytes.NewReader(payload), budget: budget}

	read, err := readHttpResponseBodyReserved(bodyLedgerTestResponse(body, int64(len(payload))), 2*1024*kib, bodyLedgerTestLedger(budget, overflow))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read, payload) {
		t.Fatalf("read %d bytes, want the %d sent", len(read), len(payload))
	}
	if body.maxUsed != 300*kib {
		t.Fatalf("the read held %d in the ledger, want exactly its Content-Length %d", body.maxUsed, 300*kib)
	}
	if cap(read) != len(payload) {
		t.Fatalf("the read took a buffer of %d for a Content-Length of %d", cap(read), len(payload))
	}
	if !body.ended {
		t.Fatal("the read stopped at the Content-Length without reading the body's end")
	}
	if got := budget.UsedByteCount(); got != 0 || overflow.Load() != 0 {
		t.Fatalf("after the read the ledger holds %d with %d overflow, want 0 and 0", got, overflow.Load())
	}
}

// An answer whose Content-Length is larger than the whole ledger, within the
// body cap, takes the whole ledger, so it still reads, alone, and the part
// the ledger cannot hold is counted.
func TestResponseBodyLargerThanTheLedgerTakesTheWholeLedgerAndCountsTheRest(t *testing.T) {
	const kib = 1024
	budget := NewTransferMemoryBudget(256 * kib)
	overflow := &atomic.Int64{}
	payload := bytes.Repeat([]byte{0x7e}, 384*kib)
	body := &bodyLedgerTestBody{data: bytes.NewReader(payload), budget: budget}

	read, err := readHttpResponseBodyReserved(bodyLedgerTestResponse(body, int64(len(payload))), 2*1024*kib, bodyLedgerTestLedger(budget, overflow))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read, payload) {
		t.Fatalf("read %d bytes, want the %d sent", len(read), len(payload))
	}
	if body.maxUsed != 256*kib {
		t.Fatalf("the read held %d in the ledger, want the whole ledger %d", body.maxUsed, 256*kib)
	}
	if got := overflow.Load(); got != 128*kib {
		t.Fatalf("the read counted %d past the ledger, want %d", got, 128*kib)
	}
	if got := budget.UsedByteCount(); got != 0 {
		t.Fatalf("after the read the ledger holds %d", got)
	}
}

// An answer with no Content-Length reserves the 64-KiB estimate and grows
// past it only as the ledger grants without waiting. When the ledger is
// nearly full the read finishes anyway, never blocking mid-read, and the
// capacity it held past its reservation is counted. Before the ledger the
// read held nothing and nothing was counted.
func TestResponseBodyOfUnknownLengthGrowsWithoutBlockingAndCountsOverflow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		budget := NewTransferMemoryBudget(128 * kib)
		// another owner holds a quarter of the ledger
		if !budget.TryReserve(32 * kib) {
			t.Fatal("the other owner could not reserve")
		}
		overflow := &atomic.Int64{}
		payload := bytes.Repeat([]byte{0xa5}, 512*kib)
		body := &bodyLedgerTestBody{data: bytes.NewReader(payload), budget: budget}

		done := make(chan struct{})
		var read []byte
		var err error
		go func() {
			defer close(done)
			read, err = readHttpResponseBodyReserved(bodyLedgerTestResponse(body, -1), 2*1024*kib, bodyLedgerTestLedger(budget, overflow))
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("a read whose growth the ledger refused blocked")
		}
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(read, payload) {
			t.Fatalf("read %d bytes, want the %d sent", len(read), len(payload))
		}
		if body.maxUsed < 64*kib || budget.TotalByteCount() < body.maxUsed {
			t.Fatalf("the read held %d in the ledger, want at least the 64-KiB estimate within the total %d", body.maxUsed, budget.TotalByteCount())
		}
		if overflow.Load() <= 0 {
			t.Fatal("the capacity held past the ledger was not counted")
		}
		if got := budget.UsedByteCount(); got != 32*kib {
			t.Fatalf("after the read the ledger holds %d, want the other owner's %d", got, 32*kib)
		}
	})
}

// Thirty-two answers read at once, half with a Content-Length and half
// without, against a ledger of four estimates: four read, the rest wait in
// order holding nothing, and every read finishes. A reader never waits while
// it holds part of the ledger, so the reads cannot deadlock, and the ledger
// never holds more than its total. Before the ledger all thirty-two read at
// once.
func TestManyResponseBodyReadsAtOnceNeitherDeadlockNorPassTheLedger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		const readCount = 32
		budget := NewTransferMemoryBudget(256 * kib)
		overflow := &atomic.Int64{}
		gate := make(chan struct{})
		reading := &atomic.Int64{}
		maxReading := &atomic.Int64{}
		payload := bytes.Repeat([]byte{0x3c}, 64*kib)

		var wait sync.WaitGroup
		var failures atomic.Int64
		bodies := make([]*bodyLedgerTestBody, readCount)
		for i := 0; i < readCount; i += 1 {
			body := &bodyLedgerTestBody{
				data:       bytes.NewReader(payload),
				budget:     budget,
				gate:       gate,
				reading:    reading,
				maxReading: maxReading,
			}
			bodies[i] = body
			contentLength := int64(-1)
			if i%2 == 0 {
				contentLength = int64(len(payload))
			}
			wait.Add(1)
			go func() {
				defer wait.Done()
				read, err := readHttpResponseBodyReserved(bodyLedgerTestResponse(body, contentLength), 2*1024*kib, bodyLedgerTestLedger(budget, overflow))
				if err != nil || !bytes.Equal(read, payload) {
					failures.Add(1)
				}
			}()
		}
		synctest.Wait()
		if got := reading.Load(); got != 4 {
			t.Errorf("%d answers were being read at once against a ledger of four, want 4", got)
		}
		if got := budget.UsedByteCount(); budget.TotalByteCount() < got {
			t.Errorf("the ledger holds %d past its total %d", got, budget.TotalByteCount())
		}
		close(gate)
		wait.Wait()
		if failures.Load() != 0 {
			t.Fatalf("%d of %d reads failed", failures.Load(), readCount)
		}
		for i, body := range bodies {
			if budget.TotalByteCount() < body.maxUsed {
				t.Fatalf("read %d saw the ledger hold %d past its total %d", i, body.maxUsed, budget.TotalByteCount())
			}
		}
		if got := maxReading.Load(); got != 4 {
			t.Fatalf("at most %d answers were read at once, want 4", got)
		}
		if got := budget.UsedByteCount(); got != 0 {
			t.Fatalf("the ledger holds %d after every read", got)
		}
	})
}

// The strategy reads with its owner's ledger only once one is set, and an
// owner that leaves takes only its own.
func TestClientStrategyResponseBodyBudgetFollowsItsOwner(t *testing.T) {
	strategy := &ClientStrategy{settings: DefaultClientStrategySettings()}
	if strategy.responseBodyLedger() != nil {
		t.Fatal("a strategy with no owner ledger reads with one")
	}
	first := NewTransferMemoryBudget(1024)
	second := NewTransferMemoryBudget(1024)
	strategy.SetResponseBodyBudget(first)
	strategy.SetResponseBodyBudget(second)
	strategy.ReleaseResponseBodyBudget(first)
	if strategy.ResponseBodyBudget() != second || strategy.responseBodyLedger() == nil {
		t.Fatal("an earlier owner leaving removed the current owner's ledger")
	}
	strategy.ReleaseResponseBodyBudget(second)
	if strategy.responseBodyLedger() != nil {
		t.Fatal("the owner left and its ledger stayed")
	}
}

// A strategy whose one route answers every request with answer(request).
func newBodyLedgerTestStrategy(ctx context.Context, answer func(request *http.Request) *http.Response) *ClientStrategy {
	settings := DefaultClientStrategySettings()
	settings.RequestTimeout = 15 * time.Second
	dialer := &clientDialer{
		description:     "answering",
		minimumWeight:   1,
		successCount:    1,
		lastSuccessTime: time.Now(),
		settings:        settings,
		httpClient: &http.Client{Transport: serialTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			if request.Body != nil {
				io.Copy(io.Discard, request.Body)
				request.Body.Close()
			}
			response := answer(request)
			response.Request = request
			return response, nil
		})},
	}
	return &ClientStrategy{
		ctx:               ctx,
		log:               NewNoopLogger(),
		settings:          settings,
		dialers:           map[*clientDialer]bool{dialer: true},
		extenderIpSecrets: map[netip.Addr]string{},
	}
}

// The strategy's own requests, a GET (HttpParallel) and a POST
// (httpSerial, after its hello), read their answers into the owner's ledger:
// each holds exactly its Content-Length while it is read and gives it back.
// Without the owner's ledger the strategy reads as before, holding nothing.
// Before the ledger the strategy's reads held nothing.
func TestClientStrategyReadsItsAnswersIntoItsOwnersLedger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		budget := NewTransferMemoryBudget(1024 * kib)
		payload := bytes.Repeat([]byte{0x42}, 200*kib)
		var bodiesLock sync.Mutex
		var bodies []*bodyLedgerTestBody
		answered := func() []*bodyLedgerTestBody {
			bodiesLock.Lock()
			defer bodiesLock.Unlock()
			return append([]*bodyLedgerTestBody{}, bodies...)
		}
		strategy := newBodyLedgerTestStrategy(ctx, func(request *http.Request) *http.Response {
			if request.URL.Path == "/hello" {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Status:        "200 OK",
					Header:        http.Header{},
					ContentLength: 2,
					Body:          io.NopCloser(bytes.NewBufferString("ok")),
				}
			}
			body := &bodyLedgerTestBody{data: bytes.NewReader(payload), budget: budget}
			bodiesLock.Lock()
			bodies = append(bodies, body)
			bodiesLock.Unlock()
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				Header:        http.Header{},
				ContentLength: int64(len(payload)),
				Body:          io.NopCloser(body),
			}
		})
		strategy.SetResponseBodyBudget(budget)

		read, err := HttpGetWithStrategyRaw(ctx, strategy, "https://api.example/synthetic-get", "")
		if err != nil || !bytes.Equal(read, payload) {
			t.Fatalf("the GET read %d bytes, %v; want the %d sent", len(read), err, len(payload))
		}
		read, err = HttpPostWithStrategyRaw(ctx, strategy, "https://api.example/synthetic-post", []byte(`{"synthetic":true}`), "")
		if err != nil || !bytes.Equal(read, payload) {
			t.Fatalf("the POST read %d bytes, %v; want the %d sent", len(read), err, len(payload))
		}
		if len(answered()) != 2 {
			t.Fatalf("the far side answered %d requests, want the GET and the POST", len(answered()))
		}
		for i, body := range answered() {
			if body.maxUsed != ByteCount(len(payload)) {
				t.Fatalf("answer %d held %d in the owner's ledger while it was read, want its Content-Length %d", i, body.maxUsed, len(payload))
			}
		}
		if got := budget.UsedByteCount(); got != 0 {
			t.Fatalf("after the reads the ledger holds %d", got)
		}

		strategy.ReleaseResponseBodyBudget(budget)
		read, err = HttpGetWithStrategyRaw(ctx, strategy, "https://api.example/synthetic-get", "")
		if err != nil || !bytes.Equal(read, payload) {
			t.Fatalf("the GET without a ledger read %d bytes, %v", len(read), err)
		}
		if bodies := answered(); len(bodies) != 3 || bodies[2].maxUsed != 0 {
			t.Fatal("the strategy read into a ledger its owner took back")
		}
	})
}

// A read into the ledger keeps the limits and results of a read without one
// (readHttpResponseBody): the body cap with and without a Content-Length, a
// known oversize refused before a byte is read, the largest signed cap, and a
// body that does not match its Content-Length read to its end, as io.ReadAll
// reads it. The ledger holds nothing afterwards.
func TestResponseBodyReadIntoALedgerKeepsTheBodyLimits(t *testing.T) {
	budget := NewTransferMemoryBudget(1024 * 1024)
	overflow := &atomic.Int64{}
	ledger := bodyLedgerTestLedger(budget, overflow)
	const limit = int64(32)
	exact := bytes.Repeat([]byte{0x42}, int(limit))

	for _, contentLength := range []int64{-1, limit} {
		read, err := readHttpResponseBodyReserved(&http.Response{Body: io.NopCloser(bytes.NewReader(exact)), ContentLength: contentLength}, limit, ledger)
		if err != nil || !bytes.Equal(read, exact) {
			t.Fatalf("content length %d: the body at the cap read %d bytes, %v", contentLength, len(read), err)
		}
	}
	for _, contentLength := range []int64{-1, 0, limit} {
		read, err := readHttpResponseBodyReserved(&http.Response{Body: io.NopCloser(bytes.NewReader(append(exact, 0x01))), ContentLength: contentLength}, limit, ledger)
		if !errors.Is(err, ErrHttpResponseBodyTooLarge) || read != nil {
			t.Fatalf("content length %d: a body past the cap read %d bytes, %v; want %v", contentLength, len(read), err, ErrHttpResponseBodyTooLarge)
		}
	}
	reader := &countingReader{Reader: bytes.NewReader([]byte("not read"))}
	if _, err := readHttpResponseBodyReserved(&http.Response{Body: io.NopCloser(reader), ContentLength: 1024}, limit, ledger); !errors.Is(err, ErrHttpResponseBodyTooLarge) || reader.readCount != 0 {
		t.Fatalf("a known oversize: %v after %d reads, want %v before any", err, reader.readCount, ErrHttpResponseBodyTooLarge)
	}
	expected := bytes.Repeat([]byte{0x41, 0x62, 0x03}, 17)
	for _, maxBytes := range []int64{math.MaxInt64 - 1, math.MaxInt64} {
		for _, contentLength := range []int64{-1, int64(len(expected))} {
			read, err := readHttpResponseBodyReserved(&http.Response{Body: io.NopCloser(iotest.OneByteReader(bytes.NewReader(expected))), ContentLength: contentLength}, maxBytes, ledger)
			if err != nil || !bytes.Equal(read, expected) {
				t.Fatalf("cap %d, content length %d: read %d bytes, %v", maxBytes, contentLength, len(read), err)
			}
		}
	}
	for _, contentLength := range []int64{0, 8, 2 * int64(len(expected))} {
		read, err := readHttpResponseBodyReserved(&http.Response{Body: io.NopCloser(bytes.NewReader(expected)), ContentLength: contentLength}, 1024, ledger)
		if err != nil || !bytes.Equal(read, expected) {
			t.Fatalf("a body of %d with a content length of %d read %d bytes, %v", len(expected), contentLength, len(read), err)
		}
	}
	if got := budget.UsedByteCount(); got != 0 {
		t.Fatalf("after the reads the ledger holds %d", got)
	}
}

// An answer whose Content-Length is the whole 1-MiB connect ledger reserves
// only the strategy's share of it, half (ResponseBodyLedgerFraction, the iOS
// default), and the rest of its body is counted. While it is read the owner's
// carrier dials still reserve from the same ledger, two h1 dials of 256 KiB,
// and a second answer waits for the share instead of taking the dials' half.
// Before the share the answer took the whole ledger, and every dial waited
// for the read.
func TestResponseBodyLargerThanTheBodyShareLeavesTheDialsRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		if got := DefaultClientStrategySettings().ResponseBodyLedgerFraction; got != 0.5 {
			t.Fatalf("the default body share is %v, want half", got)
		}
		ledger := NewTransferMemoryBudget(1024 * kib)
		strategy := &ClientStrategy{settings: DefaultClientStrategySettings()}
		strategy.SetResponseBodyBudget(ledger)
		dialByteCount := DefaultPlatformTransportSettings().H1DialMemoryByteCount
		gate := make(chan struct{})
		reading := &atomic.Int64{}
		maxReading := &atomic.Int64{}
		payloads := [][]byte{
			bytes.Repeat([]byte{0x2d}, 1024*kib),
			bytes.Repeat([]byte{0x2e}, 300*kib),
		}
		bodies := make([]*bodyLedgerTestBody, len(payloads))
		reads := make([][]byte, len(payloads))
		errs := make([]error, len(payloads))
		var wait sync.WaitGroup
		var openGate sync.Once
		// a failed check still lets the reads finish, so the bubble ends
		defer func() {
			openGate.Do(func() { close(gate) })
			wait.Wait()
		}()
		read := func(i int) {
			bodies[i] = &bodyLedgerTestBody{
				data:       bytes.NewReader(payloads[i]),
				budget:     ledger,
				gate:       gate,
				reading:    reading,
				maxReading: maxReading,
			}
			wait.Add(1)
			go func() {
				defer wait.Done()
				reads[i], errs[i] = readHttpResponseBodyReserved(bodyLedgerTestResponse(bodies[i], int64(len(payloads[i]))), 2*1024*kib, strategy.responseBodyLedger())
			}()
		}

		read(0)
		synctest.Wait()
		if got := ledger.UsedByteCount(); got != 512*kib {
			t.Fatalf("the 1-MiB answer holds %d of the 1-MiB ledger while it is read, want its half %d", got, 512*kib)
		}
		if !ledger.TryReserve(dialByteCount) {
			t.Fatalf("a dial could not reserve its %d while the answer was read", dialByteCount)
		}
		read(1)
		synctest.Wait()
		if got := reading.Load(); got != 1 {
			t.Fatalf("%d answers are being read, want the first alone while the second waits for the share", got)
		}
		if !ledger.TryReserve(dialByteCount) {
			t.Fatalf("a second dial could not reserve its %d beside the answer and the waiting one", dialByteCount)
		}
		ledger.Release(2 * dialByteCount)

		openGate.Do(func() { close(gate) })
		wait.Wait()
		for i := range payloads {
			if errs[i] != nil || !bytes.Equal(reads[i], payloads[i]) {
				t.Fatalf("answer %d read %d bytes, %v; want the %d sent", i, len(reads[i]), errs[i], len(payloads[i]))
			}
		}
		if got := bodies[1].maxUsed; got != 300*kib {
			t.Fatalf("the second answer held %d while it was read, want its Content-Length %d", got, 300*kib)
		}
		if got := strategy.ResponseBodyOverflowByteCount(); got != 512*kib {
			t.Fatalf("the reads counted %d past the share, want the first answer's other half %d", got, 512*kib)
		}
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the reads the ledger holds %d", got)
		}
	})
}

// An answer with no Content-Length grows only within the strategy's share of
// the ledger, half, however much of the ledger is free; the rest is read and
// counted. Before the share it grew into the whole ledger.
func TestResponseBodyOfUnknownLengthGrowsOnlyWithinTheBodyShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		ledger := NewTransferMemoryBudget(1024 * kib)
		strategy := &ClientStrategy{settings: DefaultClientStrategySettings()}
		strategy.SetResponseBodyBudget(ledger)
		payload := bytes.Repeat([]byte{0x2f}, 1024*kib)
		body := &bodyLedgerTestBody{data: bytes.NewReader(payload), budget: ledger}

		done := make(chan struct{})
		var read []byte
		var err error
		go func() {
			defer close(done)
			read, err = readHttpResponseBodyReserved(bodyLedgerTestResponse(body, -1), 2*1024*kib, strategy.responseBodyLedger())
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("a read past the share blocked")
		}
		if err != nil || !bytes.Equal(read, payload) {
			t.Fatalf("the answer read %d bytes, %v; want the %d sent", len(read), err, len(payload))
		}
		if body.maxUsed < 64*kib || 512*kib < body.maxUsed {
			t.Fatalf("the answer held %d of the 1-MiB ledger while it was read, want from the 64-KiB estimate to the half %d", body.maxUsed, 512*kib)
		}
		if got := strategy.ResponseBodyOverflowByteCount(); got < ByteCount(len(payload))-512*kib {
			t.Fatalf("the read counted %d past the share, want at least %d", got, ByteCount(len(payload))-512*kib)
		}
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the read the ledger holds %d", got)
		}
	})
}
