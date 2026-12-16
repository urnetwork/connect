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
//     (64 KiB, at least its first buffer) the same way and reads as io.ReadAll
//     does, from a small buffer that grows by append's steps, so a small
//     answer allocates little. Each growth is reserved before the buffer
//     grows, only when the share grants it without waiting. A growth the
//     share refuses waits for the share's overflow turn (owner 2026-12-16):
//     one read at a time may hold capacity past what the share grants. The
//     turn's holder reads on to the body's end or the body cap, reserving
//     what the share grants as it grows, and gives the turn back when the
//     read returns. A read waiting for the turn holds only its reservation,
//     the buffer it has, and the wait ends with the request's context.
//
// So the reads in flight hold at most the share and one answer past it, the
// body cap: on iOS 512 KiB and 2 MiB. Before the turn every read of unknown
// length could grow to the cap past the share at once: eight reads of 64 KiB
// reservations held 16 MiB beside a ledger that showed 512 KiB.
//
// Capacity a read holds past its reservation (the turn holder's growth the
// share refused, or a Content-Length larger than the whole share) is counted
// (ResponseBodyOverflowByteCount). A Content-Length larger than the share
// reserves all of it, so no other read holds any of the share meanwhile, and
// every read of unknown length holds part of it: such a read never runs
// beside the turn's holder.
//
// A read waits in two places, both in arrival order and both ended by the
// request's context: for its first reservation, before it reads, holding
// nothing; and for the overflow turn, mid read, holding its reservation. The
// turn's holder waits for neither: it reserves only what the share grants at
// once and otherwise reads on, so it waits on nothing but its body, and when
// it returns it releases its reservation and then the turn. Every wait ends
// at it: a read waiting for its first reservation waits for the reads in the
// share, which read on or wait for the turn, and a read waiting for the turn
// waits for its holder. So many reads at once cannot deadlock in the ledger,
// and a dial waiting on the ledger waits only for the reads within the
// share. Reads that share an HTTP/2 or HTTP/3 connection also share its
// receive window, which a waiting read's unread stream holds: there a
// holder starved of it stalls until its request ends (RequestTimeout), as a
// read in the share always could while others waited for their first
// reservation. With the iOS windows (448 KiB a connection, 224 KiB a
// stream) three streams stopped mid-body stalled a fourth on the same
// connection (measured 2026-12-16). The reservation is released when the
// read returns: the ledger bounds the reads in flight, and a caller decodes
// the bytes and drops them.
//
// The turn belongs to the share: a new ledger (SetResponseBodyBudget) brings
// a new share and its own turn, and reads still in flight on the old share
// keep the old turn.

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
		owner:        budget,
		share:        share,
		overflowTurn: make(chan struct{}, 1),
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
	// the share's overflow turn: holds one token while a read of unknown
	// length holds capacity past what the share grants
	overflowTurn chan struct{}
}

// ResponseBodyOverflowByteCount is the body capacity the strategy's reads have
// held past their reservations: the overflow turn holders' growth the share
// refused, and the part of a Content-Length larger than the whole share.
// Cumulative.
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
		overflowTurn:      current.overflowTurn,
	}
}

// One read's view of the strategy's body ledger.
type responseBodyLedger struct {
	budget            *TransferMemoryBudget
	estimateByteCount ByteCount
	overflowByteCount *atomic.Int64
	// the share's overflow turn, a channel of one token; never nil with a
	// budget
	overflowTurn chan struct{}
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
	readLimit := maxBytes
	if readLimit < math.MaxInt64 {
		readLimit += 1
	}
	known := 0 <= response.ContentLength
	// io.ReadAll's first buffer, so a small answer allocates little
	firstByteCount := min(512, readLimit)
	reserveByteCount := max(ledger.estimateByteCount, firstByteCount)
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
	holdsOverflowTurn := false
	defer func() {
		ledger.budget.Release(reservedByteCount)
		// after the reservation, so the next holder finds it free
		if holdsOverflowTurn {
			<-ledger.overflowTurn
		}
	}()
	// Reserves byteCount of capacity for a read of unknown length before its
	// buffer grows to it: what the share grants at once, and past that the
	// share's overflow turn, waited for in arrival order while the read holds
	// only its reservation. The turn's holder grows past what the share
	// grants. An error only when the request ended during the wait.
	reserveCapacity := func(byteCount ByteCount) error {
		growth := byteCount - reservedByteCount
		if growth <= 0 {
			return nil
		}
		if ledger.budget.TryReserve(growth) {
			reservedByteCount += growth
			return nil
		}
		if holdsOverflowTurn {
			return nil
		}
		select {
		case ledger.overflowTurn <- struct{}{}:
		default:
			select {
			case ledger.overflowTurn <- struct{}{}:
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
		holdsOverflowTurn = true
		// the share may have room again after the wait
		if ledger.budget.TryReserve(growth) {
			reservedByteCount += growth
		}
		return nil
	}
	var body []byte
	if known {
		// exactly the declared length
		body = make([]byte, 0, response.ContentLength)
	} else {
		if err := reserveCapacity(firstByteCount); err != nil {
			return nil, err
		}
		body = make([]byte, 0, firstByteCount)
	}
	// Read to the body's end, as io.ReadAll does, so the transport can reuse
	// the connection or end the stream cleanly. A full buffer reads one byte
	// before it grows, so an answer read to its Content-Length, or one that
	// fills the buffer exactly, takes no more. Without a Content-Length the
	// growth is reserved before the buffer grows (reserveCapacity); with one,
	// a body longer than its length grows as before, reserved only when the
	// ledger grants it without waiting.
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
			if 0 < n && known {
				// grows as append grows it
				body = append(body, next[0])
				if growth := ByteCount(cap(body)) - reservedByteCount; 0 < growth && ledger.budget.TryReserve(growth) {
					reservedByteCount += growth
				}
			} else if 0 < n {
				// append's step past 256 bytes, without its size class
				// rounding, stopping once at the reservation, so a body that
				// fits it takes no more; never past the read limit
				c := ByteCount(cap(body))
				grownByteCount := c + (c+3*256)/4
				if c < reservedByteCount && reservedByteCount < grownByteCount {
					grownByteCount = reservedByteCount
				}
				grownByteCount = min(grownByteCount, readLimit)
				if reserveErr := reserveCapacity(grownByteCount); reserveErr != nil {
					return nil, reserveErr
				}
				grown := make([]byte, len(body), grownByteCount)
				copy(grown, body)
				body = append(grown, next[0])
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
