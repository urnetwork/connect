// The memory of API response bodies being read (net_http_body_ledger.go; owner
// 2026-12-15).
package connect

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log"
	"math"
	"math/big"
	"net"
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
	maxCounted ByteCount
	started    bool
	// the read reached the body's end
	ended bool
}

func (self *bodyLedgerTestBody) Read(p []byte) (int, error) {
	self.maxUsed = max(self.maxUsed, self.budget.UsedByteCount())
	self.maxCounted = max(self.maxCounted, self.budget.CountedByteCount())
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

// One share's ledger, with its own overflow turn: the reads of one share use
// one ledger.
func bodyLedgerTestLedger(budget *TransferMemoryBudget, overflow *atomic.Int64) *responseBodyLedger {
	ledger := &apiLedger{}
	ledger.handOver(newResponseBodyLedgerShare(budget, budget, math.MaxInt64), 1, nil)
	return &responseBodyLedger{
		ledger:            ledger,
		estimateByteCount: DefaultClientStrategySettings().ResponseBodyReserveByteCount,
		overflowByteCount: overflow,
		overflowTurn:      make(chan struct{}, 1),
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
// nearly full the read, alone, takes the free overflow turn and finishes
// anyway, never blocking mid-read, and the capacity it held past its
// reservation is counted. Before the ledger the read held nothing and nothing
// was counted.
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
// order holding nothing, and every read finishes. A reader waits while it
// holds part of the ledger only for the overflow turn, which answers of one
// estimate never need, so the reads cannot deadlock, and the ledger never
// holds more than its total. Before the ledger all thirty-two read at once.
func TestManyResponseBodyReadsAtOnceNeitherDeadlockNorPassTheLedger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		const readCount = 32
		budget := NewTransferMemoryBudget(256 * kib)
		overflow := &atomic.Int64{}
		ledger := bodyLedgerTestLedger(budget, overflow)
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
				read, err := readHttpResponseBodyReserved(bodyLedgerTestResponse(body, contentLength), 2*1024*kib, ledger)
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
	if strategy.ResponseBodyBudget() != nil || strategy.responseBodyBudget.Load().owned() {
		t.Fatal("the owner left and its ledger stayed")
	}
}

// A strategy whose one route answers every request with answer(request). The
// route builds its client as the alt routes do, so a strategy that drops its
// pooled clients (SetResponseBodyBudget) builds it again.
func newBodyLedgerTestStrategy(ctx context.Context, answer func(request *http.Request) *http.Response) *ClientStrategy {
	settings := DefaultClientStrategySettings()
	settings.RequestTimeout = 15 * time.Second
	dialer := &clientDialer{
		description:     "answering",
		minimumWeight:   1,
		successCount:    1,
		lastSuccessTime: time.Now(),
		settings:        settings,
		httpClientFactory: func() *http.Client {
			return &http.Client{Transport: serialTestRoundTripper(func(request *http.Request) (*http.Response, error) {
				if request.Body != nil {
					io.Copy(io.Discard, request.Body)
					request.Body.Close()
				}
				response := answer(request)
				response.Request = request
				return response, nil
			})}
		},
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
// each holds exactly its Content-Length while it is read and gives it back,
// beside its request's memory, which the ledger counts
// (ApiRequestMemoryByteCount, net_http_api_memory.go). Without the owner's
// ledger the strategy reads as before, holding nothing. Before the ledger the
// strategy's reads held nothing.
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
		settings := strategy.settings
		for i, body := range answered() {
			if body.maxUsed != ByteCount(len(payload)) || body.maxCounted != settings.ApiRequestMemoryByteCount {
				t.Fatalf("answer %d held %d in the owner's ledger while it was read, with %d counted, want its Content-Length %d and its request's %d",
					i, body.maxUsed, body.maxCounted, len(payload), settings.ApiRequestMemoryByteCount)
			}
		}
		if got := budget.HeldByteCount(); got != 0 {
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
// carrier dials still reserve from the same ledger, as many h1 dials as the
// other half holds (one of 400 KiB), and a second answer waits for the share
// instead of taking the dials' half.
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
		// the dials the other half holds, beside the answer and the waiting one
		dialCount := (ledger.TotalByteCount() - 512*kib) / dialByteCount
		for i := ByteCount(1); i < dialCount; i++ {
			if !ledger.TryReserve(dialByteCount) {
				t.Fatalf("dial %d could not reserve its %d beside the answer and the waiting one", i+1, dialByteCount)
			}
		}
		ledger.Release(max(1, dialCount) * dialByteCount)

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

// A body of unknown length for the overflow turn's tests. It holds its read
// at its first read until start closes, and at its end, before the EOF, until
// end gives it a token or closes; a nil channel holds nothing. It records the
// capacity its reader holds at each read: the bytes delivered and the room it
// reads into (the rest of its buffer, or its one-byte lookahead).
type overflowTurnTestBody struct {
	data        *bytes.Reader
	start       <-chan struct{}
	end         <-chan struct{}
	started     *atomic.Int64
	ended       *atomic.Int64
	readStarted bool
	// the bytes delivered, all in the reader's buffer
	deliveredByteCount int64
	heldByteCount      atomic.Int64
}

func (self *overflowTurnTestBody) Read(p []byte) (int, error) {
	self.heldByteCount.Store(self.deliveredByteCount + int64(cap(p)))
	if !self.readStarted {
		self.readStarted = true
		self.started.Add(1)
		if self.start != nil {
			<-self.start
		}
	}
	if self.data.Len() == 0 {
		self.ended.Add(1)
		if self.end != nil {
			<-self.end
		}
		return 0, io.EOF
	}
	// small reads, as a socket gives them
	n, err := self.data.Read(p[:min(len(p), 16*1024)])
	self.deliveredByteCount += int64(n)
	return n, err
}

// The iOS composition (sdk applyIosDeviceLocalSettings and the device's
// SetResponseBodyBudget): a 1-MiB connect ledger given to a strategy with the
// default settings, whose reads share half of it, 64 KiB reserved up front
// for an answer with no Content-Length. Eight such answers of the body cap
// (2 MiB) fill the share at once; every growth past it is refused. One read
// at a time holds the overflow turn and reads on to its end; the other seven
// wait for it holding only their reservations. At every step at most one
// answer in flight holds more than its reservation, so the capacity the reads
// hold less what the ledger holds is at most one answer, and all eight finish.
// Before the turn all eight grew to the cap at once: 16 MiB held beside a
// ledger that showed 512 KiB.
func TestResponseBodiesOfUnknownLengthReadPastTheShareOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		const readCount = 8
		settings := DefaultClientStrategySettings()
		ledger := NewTransferMemoryBudget(1024 * kib)
		strategy := &ClientStrategy{settings: settings}
		strategy.SetResponseBodyBudget(ledger)
		maxBytes := settings.MaxHttpResponseBodyBytes
		estimate := settings.ResponseBodyReserveByteCount
		shareByteCount := ByteCount(float64(ledger.TotalByteCount()) * settings.ResponseBodyLedgerFraction)
		if shareByteCount != readCount*estimate {
			t.Fatalf("the share is %d, want the %d estimates of the iOS reads, %d", shareByteCount, readCount, readCount*estimate)
		}
		// the most one answer's buffer holds: the cap and the byte that
		// shows a body past it
		answerByteCount := maxBytes + 1
		payload := bytes.Repeat([]byte{0x7b}, int(maxBytes))

		start := make(chan struct{})
		end := make(chan struct{})
		started := &atomic.Int64{}
		ended := &atomic.Int64{}
		bodies := make([]*overflowTurnTestBody, readCount)
		reads := make([][]byte, readCount)
		errs := make([]error, readCount)
		returned := make([]atomic.Bool, readCount)
		var wait sync.WaitGroup
		var startOnce, endOnce sync.Once
		// a failed check still lets the reads finish, so the bubble ends
		defer func() {
			startOnce.Do(func() { close(start) })
			endOnce.Do(func() { close(end) })
			wait.Wait()
		}()
		for i := range readCount {
			bodies[i] = &overflowTurnTestBody{
				data:    bytes.NewReader(payload),
				start:   start,
				end:     end,
				started: started,
				ended:   ended,
			}
			wait.Add(1)
			go func() {
				defer wait.Done()
				reads[i], errs[i] = readHttpResponseBodyReserved(
					&http.Response{ContentLength: -1, Body: io.NopCloser(bodies[i])},
					maxBytes,
					strategy.responseBodyLedger(),
				)
				returned[i].Store(true)
			}()
		}
		synctest.Wait()
		if got := started.Load(); got != readCount {
			t.Fatalf("%d answers are being read at once, want %d", got, readCount)
		}
		if got := ledger.UsedByteCount(); got != shareByteCount {
			t.Fatalf("the ledger holds %d, want the share %d", got, shareByteCount)
		}

		// the reads in flight: at most one holds more than its estimate and
		// its one-byte lookahead, and together they hold at most one answer
		// past what the ledger holds
		check := func(step int) {
			heldByteCount := ByteCount(0)
			pastCount := 0
			for i, body := range bodies {
				if returned[i].Load() {
					continue
				}
				held := body.heldByteCount.Load()
				heldByteCount += held
				if estimate+1 < held {
					pastCount += 1
				}
			}
			usedByteCount := ledger.UsedByteCount()
			if 1 < pastCount || answerByteCount < heldByteCount-usedByteCount {
				t.Fatalf(
					"step %d: %d answers in flight hold more than their reservations, holding %d with the ledger at %d, %d past it; want at most one answer, %d",
					step, pastCount, heldByteCount, usedByteCount, heldByteCount-usedByteCount, answerByteCount,
				)
			}
			if got := ended.Load(); got != int64(step) {
				t.Fatalf("step %d: %d answers have been read to their end, want %d, one at a time", step, got, step)
			}
		}

		startOnce.Do(func() { close(start) })
		synctest.Wait()
		check(1)
		for step := 1; step <= readCount; step += 1 {
			// the turn's holder, at its end, returns and hands the turn on
			end <- struct{}{}
			synctest.Wait()
			if step < readCount {
				check(step + 1)
			}
		}
		wait.Wait()
		for i := range readCount {
			if errs[i] != nil || !bytes.Equal(reads[i], payload) {
				t.Fatalf("answer %d read %d bytes, %v; want the %d sent", i, len(reads[i]), errs[i], len(payload))
			}
		}
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the reads the ledger holds %d", got)
		}
		// each answer read past the whole share
		if got, least := strategy.ResponseBodyOverflowByteCount(), ByteCount(readCount)*(maxBytes-shareByteCount); got < least {
			t.Fatalf("the reads counted %d past their reservations, want at least %d", got, least)
		}
	})
}

// A read waiting for the overflow turn ends with its request: cancelled, it
// returns the context's error at once, with no time passing, and gives its
// reservation back, while the turn's holder reads on. The turn is free once
// the holder returns. Before the turn the read never waited.
func TestResponseBodyWaitingForTheOverflowTurnEndsWithItsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		settings := DefaultClientStrategySettings()
		ledger := NewTransferMemoryBudget(1024 * kib)
		strategy := &ClientStrategy{settings: settings}
		strategy.SetResponseBodyBudget(ledger)
		share := strategy.responseBodyBudget.Load().share
		maxBytes := settings.MaxHttpResponseBodyBytes
		estimate := settings.ResponseBodyReserveByteCount
		// other reads hold all of the share but two estimates
		otherByteCount := share.TotalByteCount() - 2*estimate
		if !share.TryReserve(otherByteCount) {
			t.Fatal("the other reads could not reserve")
		}
		payload := bytes.Repeat([]byte{0x5d}, int(maxBytes))

		holderStart := make(chan struct{})
		holderEnd := make(chan struct{})
		waiterStart := make(chan struct{})
		started := &atomic.Int64{}
		ended := &atomic.Int64{}
		holder := &overflowTurnTestBody{data: bytes.NewReader(payload), start: holderStart, end: holderEnd, started: started, ended: ended}
		waiter := &overflowTurnTestBody{data: bytes.NewReader(payload), start: waiterStart, started: started, ended: ended}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example/synthetic-answer", nil)
		if err != nil {
			t.Fatal(err)
		}

		var wait sync.WaitGroup
		var holderStartOnce, holderEndOnce, waiterStartOnce sync.Once
		defer func() {
			holderStartOnce.Do(func() { close(holderStart) })
			holderEndOnce.Do(func() { close(holderEnd) })
			waiterStartOnce.Do(func() { close(waiterStart) })
			wait.Wait()
		}()
		var holderRead, waiterRead []byte
		var holderErr, waiterErr error
		var holderReturned, waiterReturned atomic.Bool
		wait.Add(2)
		go func() {
			defer wait.Done()
			holderRead, holderErr = readHttpResponseBodyReserved(&http.Response{ContentLength: -1, Body: io.NopCloser(holder)}, maxBytes, strategy.responseBodyLedger())
			holderReturned.Store(true)
		}()
		go func() {
			defer wait.Done()
			waiterRead, waiterErr = readHttpResponseBodyReserved(&http.Response{ContentLength: -1, Body: io.NopCloser(waiter), Request: request}, maxBytes, strategy.responseBodyLedger())
			waiterReturned.Store(true)
		}()
		synctest.Wait()
		if got := share.UsedByteCount(); got != share.TotalByteCount() || started.Load() != 2 {
			t.Fatalf("%d answers started holding the share at %d, want 2 filling it, %d", started.Load(), got, share.TotalByteCount())
		}
		// the holder takes the turn and reads to its end
		holderStartOnce.Do(func() { close(holderStart) })
		synctest.Wait()
		if ended.Load() != 1 {
			t.Fatal("the first answer did not read on past the full share")
		}
		// the waiter reads its reservation, and its growth waits for the turn
		waiterStartOnce.Do(func() { close(waiterStart) })
		synctest.Wait()
		if waiterReturned.Load() {
			t.Fatalf("the second answer returned (%d bytes, %v) while the first held the turn, want it waiting", len(waiterRead), waiterErr)
		}
		if got := waiter.heldByteCount.Load(); estimate+1 < got {
			t.Fatalf("the waiting answer holds %d, want at most its reservation %d and its lookahead", got, estimate)
		}
		usedByteCount := share.UsedByteCount()

		cancelTime := time.Now()
		cancel()
		synctest.Wait()
		if !waiterReturned.Load() {
			t.Fatal("the waiting answer's request ended and it kept waiting")
		}
		if !errors.Is(waiterErr, context.Canceled) || waiterRead != nil {
			t.Fatalf("the waiting answer returned %d bytes, %v; want %v", len(waiterRead), waiterErr, context.Canceled)
		}
		if waited := time.Since(cancelTime); waited != 0 {
			t.Fatalf("the waiting answer returned %v after its request ended, want at once", waited)
		}
		if got := share.UsedByteCount(); got != usedByteCount-estimate {
			t.Fatalf("after the waiting answer returned the share holds %d, want %d, its reservation given back", got, usedByteCount-estimate)
		}
		if holderReturned.Load() {
			t.Fatal("the turn's holder returned before its end")
		}

		holderEndOnce.Do(func() { close(holderEnd) })
		wait.Wait()
		if holderErr != nil || !bytes.Equal(holderRead, payload) {
			t.Fatalf("the holder read %d bytes, %v; want the %d sent", len(holderRead), holderErr, len(payload))
		}
		share.Release(otherByteCount)
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the reads the ledger holds %d", got)
		}
		if got := len(strategy.responseBodyBudget.Load().overflowTurn); got != 0 {
			t.Fatal("the overflow turn is still held after its holder returned")
		}
	})
}

// An answer with a Content-Length never waits for the overflow turn: while a
// read of unknown length holds it, the answer reserves exactly its length,
// reads into a buffer of exactly that size and counts nothing, as it did
// before the turn.
func TestResponseBodyWithAContentLengthNeverWaitsForTheOverflowTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		settings := DefaultClientStrategySettings()
		ledger := NewTransferMemoryBudget(1024 * kib)
		strategy := &ClientStrategy{settings: settings}
		strategy.SetResponseBodyBudget(ledger)
		share := strategy.responseBodyBudget.Load().share
		maxBytes := settings.MaxHttpResponseBodyBytes
		estimate := settings.ResponseBodyReserveByteCount
		// other reads hold all of the share but one estimate
		otherByteCount := share.TotalByteCount() - estimate
		if !share.TryReserve(otherByteCount) {
			t.Fatal("the other reads could not reserve")
		}

		holderEnd := make(chan struct{})
		started := &atomic.Int64{}
		ended := &atomic.Int64{}
		holder := &overflowTurnTestBody{data: bytes.NewReader(bytes.Repeat([]byte{0x3e}, int(maxBytes))), end: holderEnd, started: started, ended: ended}
		var wait sync.WaitGroup
		var holderEndOnce sync.Once
		defer func() {
			holderEndOnce.Do(func() { close(holderEnd) })
			wait.Wait()
		}()
		var holderErr error
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, holderErr = readHttpResponseBodyReserved(&http.Response{ContentLength: -1, Body: io.NopCloser(holder)}, maxBytes, strategy.responseBodyLedger())
		}()
		synctest.Wait()
		// past the full share, so it holds the overflow turn
		if ended.Load() != 1 {
			t.Fatal("the answer of unknown length did not read past the full share to its end")
		}
		share.Release(otherByteCount)
		holderUsedByteCount := ledger.UsedByteCount()

		payload := bytes.Repeat([]byte{0x3f}, 256*kib)
		body := &bodyLedgerTestBody{data: bytes.NewReader(payload), budget: ledger}
		done := make(chan struct{})
		var read []byte
		var err error
		go func() {
			defer close(done)
			read, err = readHttpResponseBodyReserved(bodyLedgerTestResponse(body, int64(len(payload))), maxBytes, strategy.responseBodyLedger())
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("the answer with a Content-Length waited while the overflow turn was held")
		}
		if err != nil || !bytes.Equal(read, payload) {
			t.Fatalf("the answer read %d bytes, %v; want the %d sent", len(read), err, len(payload))
		}
		if body.maxUsed != holderUsedByteCount+ByteCount(len(payload)) || cap(read) != len(payload) {
			t.Fatalf("the answer held %d beside the holder's %d in a buffer of %d, want exactly its Content-Length %d", body.maxUsed-holderUsedByteCount, holderUsedByteCount, cap(read), len(payload))
		}
		if !body.ended {
			t.Fatal("the answer stopped at its Content-Length without reading the body's end")
		}
		if got := strategy.ResponseBodyOverflowByteCount(); got != 0 {
			t.Fatalf("the answer with a Content-Length counted %d past its reservation", got)
		}

		holderEndOnce.Do(func() { close(holderEnd) })
		wait.Wait()
		if holderErr != nil {
			t.Fatal(holderErr)
		}
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the reads the ledger holds %d", got)
		}
	})
}

// The overflow turn cannot deadlock with the share. Eight answers of unknown
// length fill the share and a ninth waits for its first reservation, holding
// nothing. The turn's holder reads on while every growth is refused, the
// seven others wait for the turn holding the rest of the share, and each
// read that returns gives its reservation to the ninth or to the next holder,
// and the turn to the next waiter, until all nine finish. A deadlock would
// end the bubble with every read blocked.
func TestResponseBodyOverflowTurnNeverDeadlocksWithTheShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		const readCount = 9
		settings := DefaultClientStrategySettings()
		ledger := NewTransferMemoryBudget(1024 * kib)
		strategy := &ClientStrategy{settings: settings}
		strategy.SetResponseBodyBudget(ledger)
		maxBytes := settings.MaxHttpResponseBodyBytes
		payload := bytes.Repeat([]byte{0x6c}, int(maxBytes))

		start := make(chan struct{})
		started := &atomic.Int64{}
		ended := &atomic.Int64{}
		reads := make([][]byte, readCount)
		errs := make([]error, readCount)
		var wait sync.WaitGroup
		var startOnce sync.Once
		defer func() {
			startOnce.Do(func() { close(start) })
			wait.Wait()
		}()
		for i := range readCount {
			body := &overflowTurnTestBody{data: bytes.NewReader(payload), start: start, started: started, ended: ended}
			wait.Add(1)
			go func() {
				defer wait.Done()
				reads[i], errs[i] = readHttpResponseBodyReserved(&http.Response{ContentLength: -1, Body: io.NopCloser(body)}, maxBytes, strategy.responseBodyLedger())
			}()
		}
		synctest.Wait()
		if got := started.Load(); got != readCount-1 {
			t.Fatalf("%d answers are being read, want %d filling the share while the last waits", got, readCount-1)
		}
		startOnce.Do(func() { close(start) })
		wait.Wait()
		for i := range readCount {
			if errs[i] != nil || !bytes.Equal(reads[i], payload) {
				t.Fatalf("answer %d read %d bytes, %v; want the %d sent", i, len(reads[i]), errs[i], len(payload))
			}
		}
		if got := ledger.UsedByteCount(); got != 0 {
			t.Fatalf("after the reads the ledger holds %d", got)
		}
	})
}

// A listener whose connections are the far ends of pipes, so a TLS HTTP/2
// server runs inside a test bubble.
type bodyLedgerTestPipeListener struct {
	conns     chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func newBodyLedgerTestPipeListener() *bodyLedgerTestPipeListener {
	return &bodyLedgerTestPipeListener{
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (self *bodyLedgerTestPipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-self.conns:
		return conn, nil
	case <-self.closed:
		return nil, net.ErrClosed
	}
}

func (self *bodyLedgerTestPipeListener) Close() error {
	self.closeOnce.Do(func() {
		close(self.closed)
	})
	return nil
}

func (self *bodyLedgerTestPipeListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "body-ledger-test", Net: "pipe"}
}

// The near end of a new pipe whose far end the listener accepts.
func (self *bodyLedgerTestPipeListener) dial(ctx context.Context) (net.Conn, error) {
	conn, peer := net.Pipe()
	select {
	case self.conns <- peer:
		return conn, nil
	case <-self.closed:
	case <-ctx.Done():
	}
	conn.Close()
	peer.Close()
	return nil, net.ErrClosed
}

// A self-signed certificate for api.example, and a pool that trusts it.
func bodyLedgerTestCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "api.example"},
		DNSNames:              []string{"api.example"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	rootCas := x509.NewCertPool()
	rootCas.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, rootCas
}

// Eight 2-MiB answers with no Content-Length over one HTTP/2 connection with
// the iOS windows (448 KiB a connection, 224 KiB a stream), read into the
// iOS body share (half of a 1-MiB ledger): one reads on with the overflow
// turn while seven stop mid body, their streams holding their windows
// unread. The api client the dialer builds bounds each stream's window by
// the share, 448 KiB over 9, so the stopped streams leave the holder its
// window: every answer is read whole with no time passing, well within the
// request's 5-s deadline and RequestTimeout. Before the bound the seven
// stopped streams held the whole connection window and the holder stalled
// until its request ended.
// The same once the ledger's owner left, when the reads still wait for their
// turn in a share of the same size.
func TestResponseBodiesWaitingForTheOverflowTurnLeaveItsHolderTheHttp2Window(t *testing.T) {
	check := func(t *testing.T, ownerLeft bool) {
		const kib = 1024
		const readCount = 8
		settings := DefaultClientStrategySettings()
		settings.Log = NewNoopLogger()
		settings.ConnectSettings.Log = settings.Log
		// the iOS windows (DefaultClientStrategySettings at its memory target)
		settings.Http2MaxReceiveBufferPerConnection = 448 * kib
		settings.Http2MaxReceiveBufferPerStream = 224 * kib
		maxBytes := settings.MaxHttpResponseBodyBytes
		payload := bytes.Repeat([]byte{0x4e}, int(maxBytes))

		certificate, rootCas := bodyLedgerTestCertificate(t)
		listener := newBodyLedgerTestPipeListener()
		var arrivedCount atomic.Int64
		release := make(chan struct{})
		var releaseOnce sync.Once
		httpServer := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/synthetic-warm" {
					w.Write([]byte("ok"))
					return
				}
				// every answer starts once all have been asked for, so they
				// are in flight together
				arrivedCount.Add(1)
				<-release
				// no Content-Length: written in pieces as the windows open
				flusher := w.(http.Flusher)
				for offset := 0; offset < len(payload); offset += 16 * kib {
					if _, err := w.Write(payload[offset : offset+16*kib]); err != nil {
						return
					}
					flusher.Flush()
				}
			}),
			TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate}},
			ErrorLog:  log.New(io.Discard, "", 0),
		}
		served := make(chan struct{})
		go func() {
			defer close(served)
			httpServer.ServeTLS(listener, "", "")
		}()

		strategy := &ClientStrategy{settings: settings}
		ledger := NewTransferMemoryBudget(1024 * kib)
		strategy.SetResponseBodyBudget(ledger)
		if ownerLeft {
			strategy.ReleaseResponseBodyBudget(ledger)
		}
		var dialCount atomic.Int64
		dialer := &clientDialer{
			description:   "answering",
			minimumWeight: 1,
			settings:      settings,
			dialTlsContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
				conn, err := listener.dial(ctx)
				if err != nil {
					return nil, err
				}
				owned, err := ownClientHttpPoolConn(ctx, conn)
				if err != nil {
					return nil, err
				}
				tlsConn := tls.Client(owned, &tls.Config{RootCAs: rootCas, ServerName: "api.example", NextProtos: []string{"h2"}})
				if err := tlsConn.HandshakeContext(ctx); err != nil {
					tlsConn.Close()
					return nil, err
				}
				dialCount.Add(1)
				return tlsConn, nil
			},
			responseBodyShare: &strategy.responseBodyBudget,
		}
		httpClient := dialer.HttpClient()
		var wait sync.WaitGroup
		defer func() {
			releaseOnce.Do(func() { close(release) })
			wait.Wait()
			dialer.retire()
			httpServer.Close()
			<-served
		}()

		warm, err := httpClient.Get("https://api.example/synthetic-warm")
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, warm.Body)
		warm.Body.Close()
		if warm.ProtoMajor != 2 {
			t.Fatalf("the api client spoke %s, want HTTP/2", warm.Proto)
		}

		// a request deadline well under RequestTimeout, which a holder
		// starved of the window reads until
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		startTime := time.Now()
		reads := make([][]byte, readCount)
		errs := make([]error, readCount)
		contentLengths := make([]int64, readCount)
		readDurations := make([]time.Duration, readCount)
		for i := range readCount {
			wait.Add(1)
			go func() {
				defer wait.Done()
				request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example/synthetic-answer", nil)
				if err != nil {
					errs[i] = err
					return
				}
				response, err := httpClient.Do(request)
				if err != nil {
					errs[i] = err
					return
				}
				defer response.Body.Close()
				contentLengths[i] = response.ContentLength
				reads[i], errs[i] = readHttpResponseBodyReserved(response, maxBytes, strategy.responseBodyLedger())
				readDurations[i] = time.Since(startTime)
			}()
		}
		synctest.Wait()
		if got := arrivedCount.Load(); got != readCount {
			t.Fatalf("%d of the %d requests reached the server", got, readCount)
		}
		releaseOnce.Do(func() { close(release) })
		wait.Wait()

		wholeCount := 0
		firstFailure := -1
		for i := range readCount {
			if errs[i] == nil && bytes.Equal(reads[i], payload) && readDurations[i] <= time.Second {
				wholeCount += 1
			} else if firstFailure < 0 {
				firstFailure = i
			}
		}
		if wholeCount != readCount {
			t.Fatalf(
				"%d of %d answers were read whole with no time passing; answer %d read %d bytes, %v, after %v: the turn's holder starved of the connection window until its request ended",
				wholeCount, readCount, firstFailure, len(reads[firstFailure]), errs[firstFailure], readDurations[firstFailure],
			)
		}
		for i := range readCount {
			if contentLengths[i] != -1 {
				t.Fatalf("answer %d came with a Content-Length of %d, want none", i, contentLengths[i])
			}
		}
		if got := dialCount.Load(); got != 1 {
			t.Fatalf("the answers came over %d connections, want one", got)
		}
		if got, want := httpClient.Transport.(*http.Transport).HTTP2.MaxReceiveBufferPerStream, 448*kib/(readCount+1); got != want {
			t.Fatalf("the api client opens a stream window of %d, want the connection's over the share's %d waiting reads and one more, %d", got, readCount, want)
		}
		if got := strategy.responseBodyBudget.Load().share.UsedByteCount(); got != 0 {
			t.Fatalf("after the reads the ledger holds %d", got)
		}
	}
	for _, ownerLeft := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			check(t, ownerLeft)
		})
	}
}

// Each api transport of a strategy follows its body share. Every dialer the
// strategy is built with reads the share. Without it a dialer's HTTP/2 client
// opens the settings' stream window; once an owner sets its ledger, the
// clients built before are dropped and the next opens the connection window
// over the share's waiting reads and one more (448 KiB over 9 on iOS). The
// alt HTTP/3 client bounds quic-go's initial and max stream windows by its
// initial connection window the same way (768 KiB over 9). The owner leaving
// drops the clients, and those built after it open the same windows, since the
// answers still wait in a share as large.
func TestClientStrategyApiTransportsBoundTheirStreamWindowsByTheBodyShare(t *testing.T) {
	const kib = 1024
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.ExtenderConfigs = nil
	settings.DnsTlds = nil
	settings.InternalDohDomains = nil
	settings.AltUrl = "https://alt.space.example"
	settings.Http2MaxReceiveBufferPerConnection = 448 * kib
	settings.Http2MaxReceiveBufferPerStream = 224 * kib
	strategy := NewClientStrategy(ctx, settings)
	defer strategy.Close()

	var normal, alt *clientDialer
	for dialer := range strategy.dialers {
		if dialer.responseBodyShare != &strategy.responseBodyBudget {
			t.Fatalf("the %s dialer does not read the strategy's body share", dialer.description)
		}
		switch dialer.description {
		case "normal":
			normal = dialer
		case "alt h3":
			alt = dialer
		}
	}
	if normal == nil || alt == nil {
		t.Fatal("the strategy has no normal or alt h3 dialer")
	}
	streamWindow := func() int {
		return normal.HttpClient().Transport.(*http.Transport).HTTP2.MaxReceiveBufferPerStream
	}
	unbounded := normal.HttpClient()
	if got := streamWindow(); got != 224*kib {
		t.Fatalf("without a body share the api client opens a stream window of %d, want the settings' %d", got, 224*kib)
	}

	ledger := NewTransferMemoryBudget(1024 * kib)
	strategy.SetResponseBodyBudget(ledger)
	if normal.HttpClient() == unbounded {
		t.Fatal("the api client built before the body share was kept")
	}
	if got, want := streamWindow(), 448*kib/9; got != want {
		t.Fatalf("with the iOS body share the api client opens a stream window of %d, want %d", got, want)
	}
	checkQuicWindows := func() {
		t.Helper()
		quicConfig := alt.HttpClient().Transport.(*altQuicBoundedTransport).transport.QUICConfig
		if quicConfig.InitialConnectionReceiveWindow != 768*kib || quicConfig.InitialStreamReceiveWindow != 768*kib/9 || quicConfig.MaxStreamReceiveWindow != 768*kib/9 {
			t.Fatalf(
				"the alt client opens a connection window of %d and stream windows of %d growing to %d, want %d and %d",
				quicConfig.InitialConnectionReceiveWindow, quicConfig.InitialStreamReceiveWindow, quicConfig.MaxStreamReceiveWindow, 768*kib, 768*kib/9,
			)
		}
	}
	checkQuicWindows()

	bounded := normal.HttpClient()
	strategy.ReleaseResponseBodyBudget(ledger)
	if normal.HttpClient() == bounded {
		t.Fatal("the owner left and its api client was kept")
	}
	if got, want := streamWindow(), 448*kib/9; got != want {
		t.Fatalf("after the owner left the api client opens a stream window of %d, want its share's %d", got, want)
	}
	checkQuicWindows()
}
