package connect

// How many large API answers a strategy asks for at once, so that those that
// wait for room cannot stop the others.
//
// The answers of an HTTP/2 or HTTP/3 connection share its receive window. An
// answer that waits, for its first room in the API share or mid body for the
// overflow turn (net_http_body_ledger.go), leaves its stream unread, and the
// platform goes on to send it a stream's window. With the iOS windows, 448 KiB
// and the initial 64 a connection and 49.8 KiB a stream, eleven such answers
// took the connection's whole window, and with nothing left of it no other
// answer arrived: not a small one, nor the rest of those that had room, whose
// reads were what the waiting ones waited for. All of them ended at the request
// timeout: 16 answers of 200 KiB asked for at once, and every contract asked for
// in those 15 s, or for as long as large answers went on being asked for once a
// second (measured 2026-12-22). The stream windows left room for the reads that
// stop mid body, 8, and those that waited for their first room were not limited.
//
// So a request whose answer may be large takes a place before it is sent, and
// keeps it until its memory goes back (apiRequestMemory). There are as many
// places as the stream windows leave room for, responseBodyWaitingReadCount: 8
// at the iOS share. A request has at most one attempt on a connection, so at
// most that many streams of a connection stop, each holding at most a stream's
// window, and at least one more stream's window is always free for the answers
// that are read. What an answer canceled unread holds goes back at its end
// (closeCanceledHttpResponseBody). An answer not asked for costs nothing, so
// what waits is the request: first come, first served, within its context,
// holding nothing. The wait is part of the request's own timeout, as the wait of
// its answer was, so its attempts have what is left of it; its copies start
// after it. The request's attempts, its copies on other routes included, are all
// under its one place.
//
// Two kinds of operation cover requests of their own (net_http_api_memory.go). A
// discovery has one place for its two, the providers it asks for and the
// restored ones it confirms, about 0.7 KB each: 8 discoveries of 20 and of the 64
// restored at most are under the connection's window. An exit's setup takes no
// place for its own: they are all /connect/control, and an answer that a setup
// covers never waits for room.
//
// The small answers, a contract's, a client's or a hello's
// (ClientStrategySettings.SmallApiAnswerByteCount), take no place and never
// wait: they are read as they come, counted. They were in the transport's
// memory already.
//
// The places are the strategy's, for its life: the answers of an owner that
// left can still wait on a connection the next owner's use. So the next owner's
// large requests can wait for an earlier owner's that are stuck on a dark route,
// at most until those end at their timeout.

import (
	"context"
	"net/url"
	"strings"
	"time"
)

// Takes a place for a request of requestTimeout, waiting for it within that and
// ctx, first come, first served, holding nothing. Returns how long it waited. An
// error, with no place taken, when either ended first: ctx's, or the one of a
// request that ended at its timeout. Only once the strategy had a share.
func (self *ClientStrategy) takeAnswerPlace(ctx context.Context, requestTimeout time.Duration) (waitTime time.Duration, err error) {
	startTime := time.Now()
	waitCtx, waitCancel := context.WithTimeout(ctx, requestTimeout)
	defer waitCancel()
	if self.reserveApiRoomInOrder(waitCtx, self.responseBodyBudget.answerPlaces, 1) {
		return time.Since(startTime), nil
	}
	if err := context.Cause(ctx); err != nil {
		return 0, err
	}
	return 0, &HttpRequestExhaustedError{causes: []error{context.DeadlineExceeded}}
}

func (self *apiLedger) releaseAnswerPlace() {
	self.answerPlaces.Release(1)
}

type apiRequestDeadlineKey struct{}

// ctx for a request of requestTimeout that waited waitTime of it for its place:
// the request ends as if its timeout had started with the wait. ctx as it is
// without a wait.
func withApiRequestWait(ctx context.Context, requestTimeout time.Duration, waitTime time.Duration) context.Context {
	if waitTime <= 0 {
		return ctx
	}
	return context.WithValue(ctx, apiRequestDeadlineKey{}, time.Now().Add(requestTimeout-waitTime))
}

// What an evaluation of ctx's request, or of a hello for it, has of timeout: no
// more than the request has left (withApiRequestWait).
func apiRequestTimeout(ctx context.Context, timeout time.Duration) time.Duration {
	if deadline, ok := ctx.Value(apiRequestDeadlineKey{}).(time.Time); ok {
		return max(0, min(timeout, time.Until(deadline)))
	}
	return timeout
}

// Which kinds of request have a small answer, decided here alone, by the path of
// target: what such an answer is counted up to and read without a wait
// (SmallApiAnswerByteCount), and 0 for one that may be large, whose request takes
// a place.
//
// A kind of request that is not listed takes a place, which is always safe and
// costs a wait when more than a few are asked for at once. List a new one only
// when its answer cannot pass SmallApiAnswerByteCount whatever the network, the
// client and the query are (one object of bounded fields, never a list, a
// history or a page), and it is asked for in bursts that must not wait: an
// answer listed here that is larger waits for room unread, with nothing limiting
// how many do.
func (self *ClientStrategySettings) smallApiAnswerByteCount(target *url.URL) ByteCount {
	if target == nil {
		return 0
	}
	small := false
	switch target.Path {
	case "/hello", "/connect/control", "/network/auth-client", "/network/remove-client":
		small = true
	default:
		// a client's current key; its history (/key/<client id>/history) can
		// be large
		clientId, ok := strings.CutPrefix(target.Path, "/key/")
		small = ok && !strings.Contains(clientId, "/")
	}
	if !small {
		return 0
	}
	return max(0, self.SmallApiAnswerByteCount)
}
