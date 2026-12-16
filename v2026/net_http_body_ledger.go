package connect

// The memory of API response bodies being read (owner 2026-12-15).
//
// A strategy reads each API answer whole before its caller decodes it, up to
// MaxHttpResponseBodyBytes (2 MiB). In a start or reconnect storm many answers
// are read at once (key histories, identities, contracts, locations), and that
// memory sat outside every ledger. An owner can give the strategy its ledger
// (ClientStrategy.SetResponseBodyBudget). The strategy's reads hold their
// bodies in a share of it (ClientStrategySettings.ResponseBodyLedgerFraction,
// half), a child of the ledger, so together they never take more than the
// share and the ledger's other holders, such as the owner's carrier dials,
// always keep the rest. Each read holds its body's memory in the share while
// it reads:
//
//   - With a Content-Length, the read reserves exactly that, bounded by the
//     body cap and by the whole share, before it reads a byte, and reads into
//     a buffer of exactly that size, then to the body's end.
//   - Without one, it reserves ClientStrategySettings.ResponseBodyReserveByteCount
//     (64 KiB) the same way and reads as io.ReadAll does, from a small buffer
//     that grows, so a small answer allocates little. Capacity past the
//     reservation is reserved as it grows, only when the share grants it
//     without waiting, so never past the share. A growth the share refuses is
//     read anyway.
//
// Capacity a read holds past its reservation (a refused growth, or a
// Content-Length larger than the whole share) is counted
// (ResponseBodyOverflowByteCount).
//
// The only wait is the first reservation, in arrival order, before the read
// starts, when the read holds nothing: a reader never waits while it holds
// part of the ledger, so many reads at once cannot deadlock, and a dial
// waiting on the ledger waits only for the reads within the share. The wait ends
// with the request's context. The reservation is released when the read
// returns: the ledger bounds the reads in flight, and a caller decodes the
// bytes and drops them.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sync/atomic"
)

// SetResponseBodyBudget gives the strategy its owner's ledger for the API
// response bodies it reads (net_http_body_ledger.go). The reads hold their
// bodies in a share of it (ClientStrategySettings.ResponseBodyLedgerFraction),
// made now from the ledger's total. Nil removes it: reads then hold nothing,
// as before. The last owner to set it wins; an owner that leaves gives its
// ledger back with ReleaseResponseBodyBudget.
func (self *ClientStrategy) SetResponseBodyBudget(budget *TransferMemoryBudget) {
	if budget == nil {
		self.responseBodyBudget.Store(nil)
		return
	}
	fraction := self.settings.ResponseBodyLedgerFraction
	if fraction <= 0 {
		fraction = DefaultClientStrategySettings().ResponseBodyLedgerFraction
	}
	share := budget
	if fraction < 1 {
		share = NewTransferMemoryBudgetWithParent(ByteCount(float64(budget.TotalByteCount())*fraction), budget)
	}
	self.responseBodyBudget.Store(&responseBodyLedgerShare{
		owner: budget,
		share: share,
	})
}

// ReleaseResponseBodyBudget removes budget from the strategy, if it is still
// the strategy's ledger.
func (self *ClientStrategy) ReleaseResponseBodyBudget(budget *TransferMemoryBudget) {
	for {
		current := self.responseBodyBudget.Load()
		if current == nil || current.owner != budget {
			return
		}
		if self.responseBodyBudget.CompareAndSwap(current, nil) {
			return
		}
	}
}

// ResponseBodyBudget is the strategy's ledger for the API response bodies it
// reads, the owner's, nil without one.
func (self *ClientStrategy) ResponseBodyBudget() *TransferMemoryBudget {
	if current := self.responseBodyBudget.Load(); current != nil {
		return current.owner
	}
	return nil
}

// The owner's ledger, and the share of it the strategy's reads hold together:
// a child of the ledger, or the ledger itself when the share is all of it.
type responseBodyLedgerShare struct {
	owner *TransferMemoryBudget
	share *TransferMemoryBudget
}

// ResponseBodyOverflowByteCount is the body capacity the strategy's reads have
// held past their reservations: growth the share refused, and the part of a
// Content-Length larger than the whole share. Cumulative.
func (self *ClientStrategy) ResponseBodyOverflowByteCount() ByteCount {
	return ByteCount(self.responseBodyOverflowByteCount.Load())
}

// The share of the owner's ledger a read reserves from, with the strategy's
// estimate and overflow counter; nil without a ledger.
func (self *ClientStrategy) responseBodyLedger() *responseBodyLedger {
	current := self.responseBodyBudget.Load()
	if current == nil {
		return nil
	}
	return &responseBodyLedger{
		budget:            current.share,
		estimateByteCount: self.settings.ResponseBodyReserveByteCount,
		overflowByteCount: &self.responseBodyOverflowByteCount,
	}
}

// One read's view of the strategy's body ledger.
type responseBodyLedger struct {
	budget            *TransferMemoryBudget
	estimateByteCount ByteCount
	overflowByteCount *atomic.Int64
}

// Reserves byteCount in budget, waiting in arrival order while it is full,
// holding nothing while it waits. False when ctx ended first.
func reserveTransferMemoryInOrder(ctx context.Context, budget *TransferMemoryBudget, byteCount ByteCount) bool {
	reserved, waiter := budget.tryReserveOrQueue(byteCount)
	if reserved {
		return true
	}
	if waiter == nil {
		return false
	}
	select {
	case <-waiter.ready:
		return true
	case <-ctx.Done():
		waiter.abandon()
		return false
	}
}

// readHttpResponseBody with the read's memory held in the ledger while it
// reads (see the file header). A nil ledger reads as readHttpResponseBody.
func readHttpResponseBodyReserved(response *http.Response, maxBytes int64, ledger *responseBodyLedger) ([]byte, error) {
	if ledger == nil || ledger.budget == nil {
		return readHttpResponseBody(response, maxBytes)
	}
	if response == nil || response.Body == nil {
		return nil, fmt.Errorf("http response has no body")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultClientStrategySettings().MaxHttpResponseBodyBytes
	}
	if maxBytes < response.ContentLength {
		return nil, fmt.Errorf(
			"%w: content length %d, limit %d",
			ErrHttpResponseBodyTooLarge,
			response.ContentLength,
			maxBytes,
		)
	}
	ctx := context.Background()
	if response.Request != nil {
		ctx = response.Request.Context()
	}
	known := 0 <= response.ContentLength
	reserveByteCount := max(0, ledger.estimateByteCount)
	if known {
		reserveByteCount = response.ContentLength
	}
	reserveByteCount = min(reserveByteCount, maxBytes, max(0, ledger.budget.TotalByteCount()))
	if !reserveTransferMemoryInOrder(ctx, ledger.budget, reserveByteCount) {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("http response body could not be reserved")
	}
	reservedByteCount := reserveByteCount
	defer func() {
		ledger.budget.Release(reservedByteCount)
	}()
	readLimit := maxBytes
	if readLimit < math.MaxInt64 {
		readLimit += 1
	}
	var body []byte
	if known {
		// exactly the declared length
		body = make([]byte, 0, response.ContentLength)
	} else {
		// io.ReadAll's first buffer, so a small answer allocates little
		body = make([]byte, 0, min(512, readLimit))
	}
	// Read to the body's end, as io.ReadAll does, so the transport can reuse
	// the connection or end the stream cleanly. A full buffer reads one byte
	// before it grows, so an answer read to its Content-Length, or one that
	// fills the buffer exactly, takes no more. A growth past the reservation
	// is reserved only when the ledger grants it without waiting.
	next := make([]byte, 1)
	for {
		if maxBytes < int64(len(body)) {
			return nil, fmt.Errorf("%w: limit %d", ErrHttpResponseBodyTooLarge, maxBytes)
		}
		var err error
		if len(body) < cap(body) {
			var n int
			n, err = response.Body.Read(body[len(body):min(int64(cap(body)), readLimit)])
			body = body[:len(body)+n]
		} else {
			var n int
			n, err = response.Body.Read(next)
			if 0 < n {
				// grows as append grows it
				body = append(body, next[0])
				if growth := ByteCount(cap(body)) - reservedByteCount; 0 < growth && ledger.budget.TryReserve(growth) {
					reservedByteCount += growth
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	if maxBytes < int64(len(body)) {
		return nil, fmt.Errorf("%w: limit %d", ErrHttpResponseBodyTooLarge, maxBytes)
	}
	// the capacity the read held past its reservation, which the ledger
	// refused or could not hold
	if overflow := ByteCount(cap(body)) - reservedByteCount; 0 < overflow {
		ledger.overflowByteCount.Add(int64(overflow))
	}
	return body, nil
}

// newEvalResultFromHttpResponse whose read holds its memory in the ledger.
func newEvalResultFromHttpResponseWithLedger(response *http.Response, err error, maxBodyBytes int64, ledger *responseBodyLedger) *evalResult {
	result := newEvalResultFromHttpResponse(response, err, maxBodyBytes)
	if result.materialize != nil && ledger != nil {
		result.materialize = func() error {
			bodyBytes, readErr := readHttpResponseBodyReserved(response, maxBodyBytes, ledger)
			if readErr == nil {
				result.bodyBytes = bodyBytes
			}
			return readErr
		}
	}
	return result
}
