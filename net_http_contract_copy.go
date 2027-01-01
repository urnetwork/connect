package connect

// net_http_contract_copy.go -- the copy of a contract request over another
// route.
//
// A sequence sends nothing until it has its contract, and the request for it
// is one POST, which goes to one route. When that route lost the request or
// its answer, the POST waited there for the whole RequestTimeout, 15 s, and
// only then was the contract asked for again. The silent-route hedge
// (net_http_silent_route.go) left it alone twice over: a POST without an
// idempotency key is never copied, and a socket that has just received, as at
// the start of a device, where a hello goes before the POST, is trusted.
//
// But the platform knows a contract request by its id
// (CreateContract.request_id): however many copies arrive, it creates at most
// one contract and answers each copy with that one. A server of another operator
// or of an older release may not, and would create a contract for each copy; the
// ids came before the servers' statement that they run each idempotency key once,
// so a server that states it (idempotentApiServers) knows the ids too. To such a
// server a contract request that carries its id is safe to send again. It runs
// under the hedge, and is watched on every route, one whose socket has just
// received or is still being dialed included. As for any request, a copy goes
// out on one other route at a time, within the strategy's copy slots, and not
// during the holdoff that follows a copy which lost (SilentRouteCopyHoldoff), so
// a platform that is slow for everyone gets few of them.
//
// The head start is SilentRouteHedgeDelay, and on a slow link longer: twice the
// longest time the route lately took to answer (noteAnswerTime). A copy sent
// before the first request can have been answered gains nothing, since the
// platform lets it wait for the first. The copy goes out at the head start when
// the socket has received nothing since it was given the request, and otherwise
// after three head starts: other answers may arrive on a socket on which this
// one is lost.
//
// Two answers are none while another attempt is out (controlAnswerPending). A
// contract result with neither a contract nor an error says that the platform
// is still creating the contract for the other attempt. A 429 refuses one copy,
// and would hold every contract request of the client although the other attempt
// may be answered. No other copy goes out after either, so if the first answer is
// lost as well, the request waits for its RequestTimeout.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// Marks the context of a control POST that the platform applies once however
// often it arrives.
type identifiedControlPostKey struct{}

func withIdentifiedControlPost(ctx context.Context) context.Context {
	return context.WithValue(ctx, identifiedControlPostKey{}, true)
}

func isIdentifiedControlPost(ctx context.Context) bool {
	identified, _ := ctx.Value(identifiedControlPostKey{}).(bool)
	return identified
}

// Whether the frame is a contract request that carries its request id.
func isIdentifiedCreateContract(frame *protocol.Frame) bool {
	if frame.GetMessageType() != protocol.MessageType_TransferCreateContract || frame.GetRaw() {
		return false
	}
	createContract := &protocol.CreateContract{}
	return ProtoUnmarshal(frame.MessageBytes, createContract) == nil && 0 < len(createContract.RequestId)
}

// Whether a selected answer to one attempt of an identified contract request
// leaves the answer to the request's other attempt.
func controlAnswerPending(result *evalResult) bool {
	if result.err != nil || result.response == nil {
		return false
	}
	switch result.response.StatusCode {
	case http.StatusTooManyRequests:
		return true
	case http.StatusOK:
	default:
		return false
	}
	controlResult := &ConnectControlResult{}
	if json.Unmarshal(result.bodyBytes, controlResult) != nil || controlResult.Error != nil {
		return false
	}
	packBytes, err := DecodeBase64(base64.StdEncoding, controlResult.Pack)
	if err != nil {
		return false
	}
	defer MessagePoolReturn(packBytes)
	pack := &protocol.Pack{}
	return ProtoUnmarshal(packBytes, pack) == nil && !createContractResultAnswered(pack.Frames)
}

// Times one attempt of an identified control POST, or of its hello, from when
// its request was written. Safe for the transport to report a write while the
// attempt ends.
type controlAnswerTimer struct {
	// a monotonicTime, zero until the request was written
	writeTime atomic.Int64
}

func (self *controlAnswerTimer) trace(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				self.writeTime.Store(int64(monotonicTimeOf(time.Now())))
			}
		},
	})
}

// Notes on the route that its answer has come now. Nothing for a request whose
// write the transport did not report.
func (self *controlAnswerTimer) answered(dialer *clientDialer) {
	if writeTime := monotonicTime(self.writeTime.Load()); writeTime != 0 {
		dialer.noteAnswerTime(max(0, time.Since(writeTime.time())))
	}
}

// Notes how long the route took to answer. A longer time counts at once, and a
// shorter one takes a quarter of the way down, so one quick answer does not hide
// a slow link.
func (self *clientDialer) noteAnswerTime(answerDuration time.Duration) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.answerDuration <= answerDuration {
		self.answerDuration = answerDuration
	} else {
		self.answerDuration -= (self.answerDuration - answerDuration) / 4
	}
}

// How long an identified control POST on the route goes without an answer
// before its copy.
func (self *clientDialer) controlCopyDelay(minDelay time.Duration) time.Duration {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return max(minDelay, 2*self.answerDuration)
}
