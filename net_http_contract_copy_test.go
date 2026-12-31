package connect

// A contract request whose answer is lost gets its contract through a copy on
// another route (net_http_contract_copy.go), through the client's own way of
// asking, SendControl, on the bubble's virtual clock. The routes and their
// pooled sockets are those of net_http_silent_route_hedge_test.go. The platform
// of these tests knows a request by its id, as the api servers do, and has said
// that it runs each key once unless the test says otherwise.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// How long a request waits at the platform for an earlier copy of its id.
const contractCopyTestPendingTimeout = 2 * time.Second

type contractCopyTestContract struct {
	contractBytes []byte
	created       chan struct{}
}

type contractCopyTestPlatform struct {
	stateLock          sync.Mutex
	requestIdContracts map[string]*contractCopyTestContract
	createCount        int
	postCount          int
}

func newContractCopyTestPlatform() *contractCopyTestPlatform {
	return &contractCopyTestPlatform{requestIdContracts: map[string]*contractCopyTestContract{}}
}

func (self *contractCopyTestPlatform) counts() (createCount int, postCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.createCount, self.postCount
}

// Receives one contract request. The first one with an id creates the contract,
// which takes createTime, and each later one is answered with the same contract,
// or with neither a contract nor an error when that is not created in time. A
// request without an id creates one of its own.
func (self *contractCopyTestPlatform) post(request *http.Request, createTime time.Duration) (*http.Response, error) {
	bodyBytes, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	args := &ConnectControlArgs{}
	if err := json.Unmarshal(bodyBytes, args); err != nil {
		return nil, err
	}
	packBytes, err := base64.StdEncoding.DecodeString(args.Pack)
	if err != nil {
		return nil, err
	}
	pack := &protocol.Pack{}
	if err := ProtoUnmarshal(packBytes, pack); err != nil {
		return nil, err
	}
	createContract := &protocol.CreateContract{}
	if err := ProtoUnmarshal(pack.Frames[0].MessageBytes, createContract); err != nil {
		return nil, err
	}
	requestId := string(createContract.RequestId)
	contract, first := func() (*contractCopyTestContract, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.postCount += 1
		if contract, ok := self.requestIdContracts[requestId]; ok && requestId != "" {
			return contract, false
		}
		self.createCount += 1
		contract := &contractCopyTestContract{
			contractBytes: []byte(fmt.Sprintf("contract %d", self.createCount)),
			created:       make(chan struct{}),
		}
		self.requestIdContracts[requestId] = contract
		return contract, true
	}()
	var pending <-chan time.Time
	if first {
		// the contract is created also when its requester is gone
		time.AfterFunc(createTime, func() { close(contract.created) })
	} else {
		pending = time.After(contractCopyTestPendingTimeout)
	}
	result := &protocol.CreateContractResult{}
	select {
	case <-contract.created:
		result.Contract = &protocol.Contract{StoredContractBytes: contract.contractBytes}
	case <-pending:
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
	resultPackBytes, err := ProtoMarshal(&protocol.Pack{Frames: []*protocol.Frame{
		RequireToFrameWithDefaultProtocolVersion(result),
	}})
	if err != nil {
		return nil, err
	}
	responseBytes, err := json.Marshal(map[string]string{"pack": base64.StdEncoding.EncodeToString(resultPackBytes)})
	if err != nil {
		return nil, err
	}
	return silentRouteTestResponse(request, http.StatusOK, string(responseBytes)), nil
}

// A route that answers a hello after helloTime, and a contract request as post
// does.
func addContractCopyTestRoute(
	strategy *ClientStrategy,
	delivered bool,
	priority int,
	helloTime time.Duration,
	post func(request *http.Request) (*http.Response, error),
) *clientDialer {
	return addGetHedgeTestRoute(strategy, delivered, priority, func(request *http.Request) (*http.Response, error) {
		getHedgeTestWritten(request)
		if request.Method == http.MethodGet {
			return silentRouteTestAnswerAfter(request, helloTime, "{}")
		}
		return post(request)
	})
}

// Asks for one contract as a contract manager does, and waits for the outcome.
func contractCopyTestSend(
	t *testing.T,
	ctx context.Context,
	strategy *ClientStrategy,
	identified bool,
) (contractBytes string, elapsed time.Duration, err error) {
	t.Helper()
	control := NewApiOutOfBandControl(ctx, strategy, "synthetic", "https://api.example")
	createContract := &protocol.CreateContract{
		DestinationId:     NewId().Bytes(),
		TransferByteCount: uint64(mib(1)),
	}
	if identified {
		createContract.RequestId = NewId().Bytes()
	}
	type outcome struct {
		contractBytes string
		err           error
	}
	outcomes := make(chan outcome, 1)
	startTime := time.Now()
	control.SendControl(
		[]*protocol.Frame{RequireToFrameWithDefaultProtocolVersion(createContract)},
		func(resultFrames []*protocol.Frame, err error) {
			result := &protocol.CreateContractResult{}
			if err == nil && len(resultFrames) == 1 {
				err = ProtoUnmarshal(resultFrames[0].MessageBytes, result)
			}
			outcomes <- outcome{contractBytes: string(result.GetContract().GetStoredContractBytes()), err: err}
		},
	)
	end := <-outcomes
	return end.contractBytes, time.Since(startTime), end.err
}

// A contract request whose answer is lost is answered through one copy on the
// next route after the head start, with the contract that the platform created
// for the first one: on a network where no route has delivered yet, where a
// hello has just proven the route, and on a delivered route whose socket has
// just received. Before, it waited for the whole RequestTimeout on that route.
func TestContractRequestWhoseAnswerIsLostIsCopied(t *testing.T) {
	helloTime := 100 * time.Millisecond
	for _, c := range []struct {
		name      string
		delivered bool
		wantTime  time.Duration
	}{
		{name: "after a hello", delivered: false, wantTime: helloTime + silentRouteTestHeadStart},
		{name: "on a delivered route", delivered: true, wantTime: silentRouteTestHeadStart},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
				platform := newContractCopyTestPlatform()
				preferred := addContractCopyTestRoute(strategy, c.delivered, 0, helloTime, func(request *http.Request) (*http.Response, error) {
					if _, err := platform.post(request, 0); err != nil {
						return nil, err
					}
					return silentRouteTestLost(request)
				})
				addContractCopyTestRoute(strategy, false, 1, 10*helloTime, func(request *http.Request) (*http.Response, error) {
					return platform.post(request, 0)
				})
				silentRouteTestSocket(preferred)

				contractBytes, elapsed, err := contractCopyTestSend(t, ctx, strategy, true)
				createCount, postCount := platform.counts()
				if err != nil || contractBytes != "contract 1" || elapsed != c.wantTime || createCount != 1 || postCount != 2 {
					t.Fatalf("contract=%q after %s, err=%v, created %d, requests %d; want the first contract after %s from two requests",
						contractBytes, elapsed, err, createCount, postCount, c.wantTime)
				}
			})
		})
	}
}

// A contract request without an id creates a contract each time it arrives, and
// so may one with an id at a server that does not say it runs each key once.
// Neither is copied.
func TestContractRequestThatCouldCreateTwiceIsNotCopied(t *testing.T) {
	for _, c := range []struct {
		name         string
		identified   bool
		runsKeysOnce bool
	}{
		{name: "without an id", identified: false, runsKeysOnce: true},
		{name: "to a server that says nothing", identified: true, runsKeysOnce: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				settings := silentRouteTestSettings()
				strategy := newSilentRouteTestStrategy(ctx, settings, c.runsKeysOnce)
				platform := newContractCopyTestPlatform()
				preferred := addContractCopyTestRoute(strategy, true, 0, 0, func(request *http.Request) (*http.Response, error) {
					if _, err := platform.post(request, 0); err != nil {
						return nil, err
					}
					return silentRouteTestLost(request)
				})
				addContractCopyTestRoute(strategy, true, 1, 0, func(request *http.Request) (*http.Response, error) {
					return platform.post(request, 0)
				})
				silentRouteTestSocket(preferred)

				_, elapsed, err := contractCopyTestSend(t, ctx, strategy, c.identified)
				createCount, postCount := platform.counts()
				if err == nil || elapsed != settings.RequestTimeout || createCount != 1 || postCount != 1 {
					t.Fatalf("after %s err=%v, created %d, requests %d; want one request that waits out its deadline",
						elapsed, err, createCount, postCount)
				}
			})
		})
	}
}

// On a link whose answers take two seconds the copy waits for twice that: an
// answer that comes gets no copy beside it, and one that is lost gets its copy
// after four seconds.
func TestContractRequestOnASlowLinkIsCopiedLater(t *testing.T) {
	roundTripTime := 2 * time.Second
	for _, c := range []struct {
		name          string
		lost          bool
		wantTime      time.Duration
		wantPostCount int
	}{
		{name: "answered", lost: false, wantTime: 2 * roundTripTime, wantPostCount: 1},
		// the hello, the head start, and the copy's own way there and back
		{name: "lost", lost: true, wantTime: 4 * roundTripTime, wantPostCount: 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
				platform := newContractCopyTestPlatform()
				answer := func(request *http.Request) (*http.Response, error) {
					time.Sleep(roundTripTime / 2)
					response, err := platform.post(request, 0)
					time.Sleep(roundTripTime / 2)
					return response, err
				}
				preferred := addContractCopyTestRoute(strategy, false, 0, roundTripTime, func(request *http.Request) (*http.Response, error) {
					response, err := answer(request)
					if c.lost {
						return silentRouteTestLost(request)
					}
					return response, err
				})
				addContractCopyTestRoute(strategy, false, 1, 2*roundTripTime, answer)
				silentRouteTestSocket(preferred)

				contractBytes, elapsed, err := contractCopyTestSend(t, ctx, strategy, true)
				createCount, postCount := platform.counts()
				if err != nil || contractBytes != "contract 1" || elapsed != c.wantTime || createCount != 1 || postCount != c.wantPostCount {
					t.Fatalf("contract=%q after %s, err=%v, created %d, requests %d; want the first contract after %s from %d requests",
						contractBytes, elapsed, err, createCount, postCount, c.wantTime, c.wantPostCount)
				}
			})
		})
	}
}

// While the platform still creates the contract for the first request, its
// answer to the copy carries none, and a copy can be refused for its rate. The
// request waits for the first one's answer, and no other copy goes out.
func TestContractRequestWaitsForItsFirstCopysAnswer(t *testing.T) {
	createTime := 5 * time.Second
	for _, c := range []struct {
		name          string
		refused       bool
		wantPostCount int
	}{
		{name: "still creating", refused: false, wantPostCount: 2},
		{name: "refused for its rate", refused: true, wantPostCount: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
				platform := newContractCopyTestPlatform()
				preferred := addContractCopyTestRoute(strategy, true, 0, 0, func(request *http.Request) (*http.Response, error) {
					return platform.post(request, createTime)
				})
				copyCalls := newSilentRouteTestCalls(nil, nil)
				for route := 1; route <= 2; route += 1 {
					addContractCopyTestRoute(strategy, true, route, 0, copyCalls.roundTrip(func(request *http.Request) (*http.Response, error) {
						if c.refused {
							return silentRouteTestResponse(request, http.StatusTooManyRequests, "{}"), nil
						}
						return platform.post(request, 0)
					}))
				}
				silentRouteTestSocket(preferred)

				contractBytes, elapsed, err := contractCopyTestSend(t, ctx, strategy, true)
				createCount, postCount := platform.counts()
				if err != nil || contractBytes != "contract 1" || elapsed != createTime || createCount != 1 ||
					postCount != c.wantPostCount || copyCalls.calls.Load() != 1 {
					t.Fatalf("contract=%q after %s, err=%v, created %d, requests %d, copies %d; want the first contract after %s and one copy",
						contractBytes, elapsed, err, createCount, postCount, copyCalls.calls.Load(), createTime)
				}
			})
		})
	}
}

// A socket that goes on receiving shows that its route works, but the answer to
// this request may be lost all the same: the copy then goes out after three
// head starts.
func TestContractRequestOnALiveSocketIsCopiedAfterThreeHeadStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		strategy := newSilentRouteTestStrategy(ctx, silentRouteTestSettings(), true)
		platform := newContractCopyTestPlatform()
		var socket *clientHttpPoolConn
		preferred := addContractCopyTestRoute(strategy, true, 0, 0, func(request *http.Request) (*http.Response, error) {
			if trace := httptrace.ContextClientTrace(request.Context()); trace != nil && trace.GotConn != nil {
				trace.GotConn(httptrace.GotConnInfo{Conn: socket})
			}
			if _, err := platform.post(request, 0); err != nil {
				return nil, err
			}
			time.Sleep(silentRouteTestHeadStart / 2)
			// another request's answer
			stampSilentRouteTestSocket(socket)
			return silentRouteTestLost(request)
		})
		addContractCopyTestRoute(strategy, true, 1, 0, func(request *http.Request) (*http.Response, error) {
			return platform.post(request, 0)
		})
		socket = silentRouteTestSocket(preferred)

		contractBytes, elapsed, err := contractCopyTestSend(t, ctx, strategy, true)
		createCount, postCount := platform.counts()
		if err != nil || contractBytes != "contract 1" || elapsed != 3*silentRouteTestHeadStart || createCount != 1 || postCount != 2 {
			t.Fatalf("contract=%q after %s, err=%v, created %d, requests %d; want the first contract after %s from two requests",
				contractBytes, elapsed, err, createCount, postCount, 3*silentRouteTestHeadStart)
		}
	})
}
