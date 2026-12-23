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
//     share refuses waits for the strategy's overflow turn (owner 2026-12-16):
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
// The read of a request an exit's setup covers (net_http_api_memory.go), an
// operation that holds admitted room for its life, never waits in line: a
// wait in line could wait for room its own setup holds. It reserves as a
// growth is reserved, what the share grants at once, and past that after the
// strategy's overflow turn, and its buffer grows from the first. Every other
// request holds no admitted room (its own memory is counted, not reserved),
// and its read is what follows.
//
// The read of a small answer, a contract's or a client's, does not wait: it is
// counted (SmallApiAnswerByteCount, net_http_answer_places.go).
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
// share. A dial that waits in turn (net_http_dial_attempt_memory.go) holds
// back the first reservations that come after it; it needs only what the
// reads within the share and the other dials free, never those behind it, and
// its wait ends with its handshake's deadline. The reservation is released
// when the read returns: the ledger bounds the reads in flight, and a caller
// decodes the bytes and drops them.
//
// Reads that share an HTTP/2 or HTTP/3 connection also share its receive
// window, and a read that stops mid body keeps up to its stream's window of
// it unread. With the iOS windows (448 KiB a connection, 224 KiB a stream)
// three streams stopped mid body starved a fourth on the same connection
// until its request ended (measured 2026-12-16). So while the share is set,
// each stream window of the strategy's API transports is at most the
// connection's over the share's reads that can stop mid body and one more
// (responseBodyWaitingReadCount, owner 2026-12-16): on iOS 448 KiB over 8
// and 1, 49.8 KiB, and for alt HTTP/3 quic-go's stream windows, the max it
// grows them to included, against its initial connection window. The
// stopped streams then leave the turn's holder a stream's window, and it
// reads on. A change of the share rebuilds the transports. Reads waiting for
// their first reservation stop their streams too. Their number was not limited:
// 24 answers of 200 KiB asked for at once filled the connection's window, and
// all of them, with every other answer on the connection, ended at their
// request's timeout (measured 2026-12-22). So the requests whose answers may
// be large go at most that many at a time (net_http_answer_places.go).
//
// The bound costs a large answer throughput on a long path, as a stream
// moves about a window a round trip: a 2-MiB answer over HTTP/2 with the iOS
// windows took 4.25 s at a 100-ms round trip and 12.65 s at 300 ms, close to
// RequestTimeout (15 s), against 1.01 s and 3.01 s at 224 KiB (measured
// 2026-12-16). An answer that fits one window, as most do, is not slowed.
//
// The turn is the strategy's, not its owner's (apiLedger): a new ledger
// (SetResponseBodyBudget) brings a new share, to which the bytes of the reads in
// flight go (net_http_api_ledger_handover.go), and the read that holds the turn
// keeps it. With a turn a share, each owner that left with a stalled answer
// past the share left up to a body cap beside the next one's. The next owner's
// answers that grow past their room can wait for a stalled one of an earlier
// owner, until its request ends. An owner that leaves with no next one
// leaves the strategy a share as large, so all of this holds between owners
// too. Only a strategy that never had an owner's ledger reads without one.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"sync/atomic"

	quic "github.com/urnetwork/quic-go/v2026"
)

// SetResponseBodyBudget gives the strategy its owner's ledger for the API
// response bodies it reads (net_http_body_ledger.go) and the rest of its API
// work (net_http_api_memory.go). They are held in a share of it
// (ClientStrategySettings.ResponseBodyLedgerFraction), made now from the
// ledger's total. Nil takes the current owner's away
// (ReleaseResponseBodyBudget). The last owner to set it wins; an owner that
// leaves gives its ledger back with ReleaseResponseBodyBudget. The bytes of the
// work in flight go to the new ledger (net_http_api_ledger_handover.go). The
// share bounds the stream receive windows of the strategy's API transports
// (responseBodyWaitingReadCount), so a change that moves them drops the
// dialers' pooled clients, which rebuild with the new windows.
func (self *ClientStrategy) SetResponseBodyBudget(budget *TransferMemoryBudget) {
	if budget == nil {
		self.ReleaseResponseBodyBudget(self.ResponseBodyBudget())
		return
	}
	fraction := self.settings.ResponseBodyLedgerFraction
	if fraction <= 0 {
		fraction = DefaultClientStrategySettings().ResponseBodyLedgerFraction
	}
	share := budget
	if fraction < 1 {
		// its reads take the API requests' turns over a memory backstop's
		// line, not the turn of the ledger's dials (transport_dial_memory.go)
		share = newTransferMemoryBudgetTurnShareWithParent(ByteCount(float64(budget.TotalByteCount())*fraction), budget)
	}
	// without a limit the slots still tell whether a request is the only one
	// in flight, which over a memory backstop's line goes alone
	requestMaxCount := ByteCount(math.MaxInt64)
	if count := self.settings.apiRequestMaxCount(budget.TotalByteCount()); 0 < count {
		requestMaxCount = ByteCount(count)
	}
	next := newResponseBodyLedgerShare(budget, share, requestMaxCount)
	previous, _ := self.responseBodyBudget.handOver(next, responseBodyWaitingReadCount(self.settings, next), nil)
	self.resetHttpClientsForResponseBodyShare(previous, next)
}

// ReleaseResponseBodyBudget removes budget from the strategy, if it is still
// the strategy's ledger. The API requests in flight go on, and what they hold
// leaves budget for the process's unowned ledger, until the strategy's next
// owner takes it over (UnownedApiMemoryByteCount,
// net_http_api_ledger_handover.go). The answers stay within a share as large
// as the one they had of budget.
func (self *ClientStrategy) ReleaseResponseBodyBudget(budget *TransferMemoryBudget) {
	current := self.responseBodyBudget.Load()
	if !current.owned() || current.owner != budget {
		return
	}
	next := newUnownedResponseBodyLedgerShare(current.share.TotalByteCount())
	if previous, ok := self.responseBodyBudget.handOver(next, responseBodyWaitingReadCount(self.settings, next), budget); ok {
		self.resetHttpClientsForResponseBodyShare(previous, next)
	}
}

// The stream receive windows of the strategy's API transports follow its
// body share (responseBodyWaitingReadCount), and a transport takes its
// windows when it is built, so a change of the share that changes them drops
// every dialer's pooled client, as a network change does: requests in flight
// finish on their own connections, and the clients rebuild on next use with
// the new windows. So does an owner that leaves with no next one, though its
// windows stay, since the connections it leaves idle are memory too, and one
// that comes after such a time: answers from then that wait for room can have
// filled a connection's receive window, and its own would not arrive on it.
func (self *ClientStrategy) resetHttpClientsForResponseBodyShare(previous *responseBodyLedgerShare, next *responseBodyLedgerShare) {
	if previous.owned() && next.owned() && responseBodyWaitingReadCount(self.settings, previous) == responseBodyWaitingReadCount(self.settings, next) {
		return
	}
	dialers := func() []*clientDialer {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		return slices.Collect(maps.Keys(self.dialers))
	}()
	for _, dialer := range dialers {
		dialer.Close()
	}
}

// io.ReadAll's first buffer, the least a read of unknown length reserves
const responseBodyFirstBufferByteCount = 512

// The receive windows of the HTTP/2 and HTTP/3 libraries when the strategy
// sets none: facts of net/http (transportDefaultConnFlow,
// transportDefaultStreamFlow, and the initial window every connection has
// beside its buffer) and of quic-go (DefaultInitialMaxStreamData,
// DefaultMaxReceiveStreamFlowControlWindow, DefaultInitialMaxData).
const (
	http2DefaultConnectionReceiveBufferByteCount       = 1024 * 1024 * 1024
	http2DefaultStreamReceiveBufferByteCount           = 4 * 1024 * 1024
	http2InitialWindowByteCount                        = 65535
	quicDefaultInitialStreamReceiveWindowByteCount     = 512 * 1024
	quicDefaultMaxStreamReceiveWindowByteCount         = 6 * 1024 * 1024
	quicDefaultInitialConnectionReceiveWindowByteCount = 768 * 1024
)

// The most answers of the strategy that can stop unread at once, while they
// wait for their first room or mid body for the overflow turn: the share over
// what a read of unknown length reserves, today 512 KiB over 64 KiB, 8, at
// least one. Zero without a share. It is how many reads the share can hold,
// and how many requests with a large answer are sent at once
// (net_http_answer_places.go).
//
// Reads that share an HTTP/2 or HTTP/3 connection share its receive window,
// and a stopped read's stream keeps up to its stream window of it unread. So
// each stream's window is at most the connection's over this count and one
// more (responseBodyStreamWindowByteCount): the stopped streams together
// leave the turn's holder at least a stream window of the connection, and it
// always reads on. Owner 2026-12-16.
func responseBodyWaitingReadCount(settings *ClientStrategySettings, share *responseBodyLedgerShare) int64 {
	if share == nil {
		return 0
	}
	maxBytes := settings.MaxHttpResponseBodyBytes
	if maxBytes <= 0 {
		maxBytes = DefaultClientStrategySettings().MaxHttpResponseBodyBytes
	}
	reserveByteCount := min(max(settings.ResponseBodyReserveByteCount, responseBodyFirstBufferByteCount), maxBytes)
	return max(1, share.share.TotalByteCount()/reserveByteCount)
}

// streamWindowByteCount bounded so that waitingReadCount stopped streams and
// one more fit connectionWindowByteCount; at least one byte.
func responseBodyStreamWindowByteCount(connectionWindowByteCount ByteCount, streamWindowByteCount ByteCount, waitingReadCount int64) ByteCount {
	return max(1, min(streamWindowByteCount, connectionWindowByteCount/(waitingReadCount+1)))
}

// The HTTP/2 stream receive window of the dialer's API transport while its
// strategy has a body share (responseBodyWaitingReadCount), and true; false
// without one, when the transport keeps its settings' window. The connection
// window is the settings' buffer, or net/http's when they set none; its
// initial 64 KiB beside the buffer is slack.
func (self *clientDialer) responseBodyHttp2StreamWindowByteCount() (ByteCount, bool) {
	if self.responseBodyShare == nil {
		return 0, false
	}
	share := self.responseBodyShare.Load()
	if share == nil {
		return 0, false
	}
	connectionWindowByteCount := ByteCount(self.settings.Http2MaxReceiveBufferPerConnection)
	if connectionWindowByteCount < http2InitialWindowByteCount || math.MaxInt32 < connectionWindowByteCount {
		connectionWindowByteCount = http2DefaultConnectionReceiveBufferByteCount
	}
	streamWindowByteCount := ByteCount(self.settings.Http2MaxReceiveBufferPerStream)
	if streamWindowByteCount < 1 || math.MaxInt32 < streamWindowByteCount {
		streamWindowByteCount = http2DefaultStreamReceiveBufferByteCount
	}
	return responseBodyStreamWindowByteCount(connectionWindowByteCount, streamWindowByteCount, responseBodyWaitingReadCount(self.settings, share)), true
}

// Bounds the stream receive windows of an alt HTTP/3 API transport while the
// strategy has a body share, as responseBodyHttp2StreamWindowByteCount does
// for HTTP/2. quic-go grows a stream's window as it is read, up to its max,
// and the connection's from its initial window, so the initial connection
// window is set and both the initial and the max stream windows are bounded
// by it.
func (self *ClientStrategy) boundResponseBodyQuicStreamWindows(config *quic.Config) {
	share := self.responseBodyBudget.Load()
	if share == nil {
		return
	}
	waitingReadCount := responseBodyWaitingReadCount(self.settings, share)
	config.InitialConnectionReceiveWindow = quicDefaultInitialConnectionReceiveWindowByteCount
	config.InitialStreamReceiveWindow = uint64(responseBodyStreamWindowByteCount(quicDefaultInitialConnectionReceiveWindowByteCount, quicDefaultInitialStreamReceiveWindowByteCount, waitingReadCount))
	config.MaxStreamReceiveWindow = uint64(responseBodyStreamWindowByteCount(quicDefaultInitialConnectionReceiveWindowByteCount, quicDefaultMaxStreamReceiveWindowByteCount, waitingReadCount))
}

// ResponseBodyBudget is the strategy's ledger for the API response bodies it
// reads, the owner's, nil without one.
func (self *ClientStrategy) ResponseBodyBudget() *TransferMemoryBudget {
	if current := self.responseBodyBudget.Load(); current != nil {
		return current.owner
	}
	return nil
}

// The owner's ledger, and the share of it the strategy's API work holds
// together: a child of the ledger, or the ledger itself when the share is all
// of it. Between owners it has no owner, and its share is one of the process's
// unowned ledger (net_http_api_ledger_handover.go).
type responseBodyLedgerShare struct {
	owner *TransferMemoryBudget
	share *TransferMemoryBudget
	// The API requests' concurrency slots, one a request, as many as the
	// limit (ApiRequestConcurrencyLedgerMultiple), or unlimited without one
	// (net_http_api_memory.go), and the room of the exits' setups, the
	// share's size: admission alone, apart from the ledger, whose share
	// counts their memory.
	requestSlots *TransferMemoryBudget
	setupRoom    *TransferMemoryBudget
	// closed once another share has replaced this one on its strategy
	left chan struct{}
}

func newResponseBodyLedgerShare(owner *TransferMemoryBudget, share *TransferMemoryBudget, requestMaxCount ByteCount) *responseBodyLedgerShare {
	return &responseBodyLedgerShare{
		owner:        owner,
		share:        share,
		requestSlots: NewTransferMemoryBudget(requestMaxCount),
		setupRoom:    NewTransferMemoryBudget(share.TotalByteCount()),
		left:         make(chan struct{}),
	}
}

// Whether the share is of an owner's ledger; false for none, and between owners.
func (self *responseBodyLedgerShare) owned() bool {
	return self != nil && self.owner != nil
}

// ResponseBodyOverflowByteCount is the body capacity the strategy's reads have
// held past their reservations: the overflow turn holders' growth the share
// refused, and the part of a Content-Length larger than the whole share.
// Cumulative.
func (self *ClientStrategy) ResponseBodyOverflowByteCount() ByteCount {
	return ByteCount(self.responseBodyOverflowByteCount.Load())
}

// The ledger a read reserves from, with the strategy's estimate, overflow
// counter and overflow turn; nil for a strategy that never had an
// owner's ledger.
func (self *ClientStrategy) responseBodyLedger() *responseBodyLedger {
	if self.responseBodyBudget.Load() == nil {
		return nil
	}
	return &responseBodyLedger{
		ledger:            &self.responseBodyBudget,
		estimateByteCount: self.settings.ResponseBodyReserveByteCount,
		overflowByteCount: &self.responseBodyOverflowByteCount,
		overflowTurn:      self.responseBodyBudget.overflowTurn,
		settings:          self.settings,
	}
}

// One read's view of the strategy's body ledger.
type responseBodyLedger struct {
	ledger            *apiLedger
	estimateByteCount ByteCount
	overflowByteCount *atomic.Int64
	// the strategy's overflow turn, a channel of one token; never nil
	overflowTurn chan struct{}
	// which answers are small; nil for none
	settings *ClientStrategySettings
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
	if ledger == nil {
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
	firstByteCount := min(responseBodyFirstBufferByteCount, readLimit)
	reserveByteCount := max(ledger.estimateByteCount, firstByteCount)
	if known {
		reserveByteCount = response.ContentLength
	}
	reserveByteCount = min(reserveByteCount, maxBytes)
	// a small answer (smallApiAnswerByteCount) is counted up to smallByteCount
	// and does not wait for room; one whose declared length is past that waits
	// as the others do, and one that grows past it grows as they do
	smallByteCount := ByteCount(0)
	if ledger.settings != nil && response.Request != nil {
		smallByteCount = ledger.settings.smallApiAnswerByteCount(response.Request.URL)
		if known && smallByteCount < response.ContentLength {
			smallByteCount = 0
		}
	}
	// The read of a request an exit's setup covers (net_http_api_memory.go)
	// never waits in line: its setup holds admitted room meanwhile. It
	// reserves as a growth (reserveCapacity), and its buffer grows from the
	// first.
	memory := apiRequestMemoryFrom(ctx)
	if memory != nil && (memory.ledger != ledger.ledger || !memory.admitted()) {
		memory = nil
	}
	reservedByteCount := ByteCount(0)
	countedByteCount := ByteCount(0)
	if memory == nil && smallByteCount == 0 {
		var ok bool
		reservedByteCount, ok = ledger.ledger.reserveInOrder(ctx, reserveByteCount)
		if !ok {
			if err := context.Cause(ctx); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("http response body could not be reserved")
		}
	}
	// Reserves byteCount more when the share grants it at once.
	tryReserve := func(byteCount ByteCount) bool {
		if !ledger.ledger.tryReserve(byteCount) {
			return false
		}
		reservedByteCount += byteCount
		return true
	}
	holdsOverflowTurn := false
	defer func() {
		ledger.ledger.uncount(countedByteCount)
		ledger.ledger.release(reservedByteCount)
		// after the reservation, so the next holder finds it free
		if holdsOverflowTurn {
			<-ledger.overflowTurn
		}
	}()
	// Reserves byteCount of capacity for a read of unknown length before its
	// buffer grows to it: what the share grants at once, and past that the
	// strategy's overflow turn, waited for in arrival order while the read holds
	// only its reservation. The turn's holder grows past what the share
	// grants. A small answer's is counted, with no wait. An error only when the
	// request ended during the wait.
	reserveCapacity := func(byteCount ByteCount) error {
		growth := byteCount - reservedByteCount - countedByteCount
		if growth <= 0 {
			return nil
		}
		if byteCount <= smallByteCount {
			ledger.ledger.count(growth)
			countedByteCount += growth
			return nil
		}
		if tryReserve(growth) || holdsOverflowTurn {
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
		tryReserve(growth)
		return nil
	}
	if memory != nil && smallByteCount == 0 {
		if !known {
			reserveByteCount = firstByteCount
		}
		// what the share grants at once, as a read of a request that holds
		// no admitted room reserves up to the share's total; then the rest
		// past the overflow turn
		reservedByteCount, reserveByteCount = ledger.ledger.reserveAvailable(reserveByteCount)
		if err := reserveCapacity(reserveByteCount); err != nil {
			return nil, err
		}
	}
	var body []byte
	if known {
		// exactly the declared length
		if 0 < smallByteCount {
			if err := reserveCapacity(response.ContentLength); err != nil {
				return nil, err
			}
		}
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
				if growth := ByteCount(cap(body)) - reservedByteCount - countedByteCount; 0 < growth {
					tryReserve(growth)
				}
			} else if 0 < n {
				// append's step past 256 bytes, without its size class
				// rounding, stopping once at the reservation, so a body that
				// fits it takes no more; never past the read limit
				c := ByteCount(cap(body))
				grownByteCount := c + (c+3*256)/4
				if c < reservedByteCount && reservedByteCount < grownByteCount {
					grownByteCount = reservedByteCount
				} else if c < smallByteCount && smallByteCount < grownByteCount {
					grownByteCount = smallByteCount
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
	if overflow := ByteCount(cap(body)) - reservedByteCount - countedByteCount; 0 < overflow {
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
				result.bodyRead = true
			}
			return readErr
		}
	}
	return result
}

// SetMemoryBackstop gives the strategy its owner's measured memory backstop
// (memory_backstop.go): while the process is over its line, the API requests,
// the exits' setups and the copies of a request go one at a time
// (net_http_api_memory.go). Nil removes it.
func (self *ClientStrategy) SetMemoryBackstop(backstop *MemoryBackstop) {
	self.memoryBackstop.Store(backstop)
}

// ReleaseMemoryBackstop removes backstop when it is still the strategy's, as
// its owner closes.
func (self *ClientStrategy) ReleaseMemoryBackstop(backstop *MemoryBackstop) {
	self.memoryBackstop.CompareAndSwap(backstop, nil)
}

// MemoryBackstop is the strategy's measured memory backstop, nil without one.
func (self *ClientStrategy) MemoryBackstop() *MemoryBackstop {
	return self.memoryBackstop.Load()
}
