package connect

// The parts of the copy of a contract request (net_http_contract_copy.go): which
// requests may be copied, which answers leave the answer to the other attempt,
// how long a route is given to answer, and how few copies a slow platform gets.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// Only a contract request that carries its request id is known to the platform.
func TestIdentifiedCreateContract(t *testing.T) {
	for _, c := range []struct {
		name       string
		frame      *protocol.Frame
		identified bool
	}{
		{
			name: "contract request with an id",
			frame: RequireToFrameWithDefaultProtocolVersion(&protocol.CreateContract{
				DestinationId: NewId().Bytes(), RequestId: NewId().Bytes(),
			}),
			identified: true,
		},
		{
			name:  "contract request without an id",
			frame: RequireToFrameWithDefaultProtocolVersion(&protocol.CreateContract{DestinationId: NewId().Bytes()}),
		},
		{
			name:  "another control message",
			frame: RequireToFrameWithDefaultProtocolVersion(&protocol.CloseContract{ContractId: NewId().Bytes()}),
		},
	} {
		if identified := isIdentifiedCreateContract(c.frame); identified != c.identified {
			t.Errorf("%s: identified=%t, want %t", c.name, identified, c.identified)
		}
	}
}

// An answer leaves the request to its other attempt when it says that the
// contract is still being created, or refuses the copy for its rate. A contract,
// an error and a pack that cannot be read are answers.
func TestControlAnswerPending(t *testing.T) {
	packed := func(result *protocol.CreateContractResult) []byte {
		packBytes, err := ProtoMarshal(&protocol.Pack{Frames: []*protocol.Frame{
			RequireToFrameWithDefaultProtocolVersion(result),
		}})
		if err != nil {
			t.Fatal(err)
		}
		bodyBytes, err := json.Marshal(map[string]string{"pack": base64.StdEncoding.EncodeToString(packBytes)})
		if err != nil {
			t.Fatal(err)
		}
		return bodyBytes
	}
	contractError := protocol.ContractError_NoPermission
	for _, c := range []struct {
		name       string
		statusCode int
		bodyBytes  []byte
		err        error
		pending    bool
	}{
		{name: "still creating", statusCode: http.StatusOK, bodyBytes: packed(&protocol.CreateContractResult{}), pending: true},
		{name: "refused for its rate", statusCode: http.StatusTooManyRequests, bodyBytes: []byte("{}"), pending: true},
		{name: "a contract", statusCode: http.StatusOK, bodyBytes: packed(&protocol.CreateContractResult{Contract: &protocol.Contract{}})},
		{name: "a contract error", statusCode: http.StatusOK, bodyBytes: packed(&protocol.CreateContractResult{Error: &contractError})},
		{name: "a rejected request", statusCode: http.StatusOK, bodyBytes: []byte(`{"pack":"","error":{"message":"synthetic"}}`)},
		{name: "a body that cannot be read", statusCode: http.StatusOK, bodyBytes: []byte("synthetic")},
		{name: "a failure of the platform", statusCode: http.StatusInternalServerError, bodyBytes: []byte("{}")},
		{name: "no answer", statusCode: http.StatusOK, err: errors.New("synthetic")},
	} {
		result := &evalResult{err: c.err}
		result.response = &http.Response{StatusCode: c.statusCode}
		result.bodyBytes = c.bodyBytes
		if pending := controlAnswerPending(result); pending != c.pending {
			t.Errorf("%s: pending=%t, want %t", c.name, pending, c.pending)
		}
	}
}

// A route's copy waits twice its longest recent answer, and never less than the
// least delay. One slow answer counts at once, quick ones take it back slowly,
// and a network change forgets it.
func TestControlCopyDelayFollowsTheRoute(t *testing.T) {
	dialer := &clientDialer{}
	minDelay := time.Second
	if delay := dialer.controlCopyDelay(minDelay); delay != minDelay {
		t.Fatalf("no answer yet: delay %s, want %s", delay, minDelay)
	}
	dialer.noteAnswerTime(100 * time.Millisecond)
	if delay := dialer.controlCopyDelay(minDelay); delay != minDelay {
		t.Fatalf("quick answer: delay %s, want %s", delay, minDelay)
	}
	dialer.noteAnswerTime(2 * time.Second)
	if delay := dialer.controlCopyDelay(minDelay); delay != 4*time.Second {
		t.Fatalf("slow answer: delay %s, want 4s", delay)
	}
	dialer.noteAnswerTime(0)
	if delay := dialer.controlCopyDelay(minDelay); delay != 3*time.Second {
		t.Fatalf("one quick answer after it: delay %s, want 3s", delay)
	}
	dialer.Close()
	if delay := dialer.controlCopyDelay(minDelay); delay != minDelay {
		t.Fatalf("after a network change: delay %s, want %s", delay, minDelay)
	}
}

// A platform that is slow for everyone gets one copy a holdoff from a client,
// not one for every contract request.
func TestSlowPlatformGetsFewContractCopies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := silentRouteTestSettings()
		strategy := newSilentRouteTestStrategy(ctx, settings, true)
		platform := newContractCopyTestPlatform()
		createTime := 3 * silentRouteTestHeadStart / 2
		answer := func(request *http.Request) (*http.Response, error) {
			return platform.post(request, createTime)
		}
		preferred := addContractCopyTestRoute(strategy, true, 0, 0, answer)
		addContractCopyTestRoute(strategy, true, 1, 0, func(request *http.Request) (*http.Response, error) {
			response, err := answer(request)
			if err != nil {
				return nil, err
			}
			// a longer way than the preferred route's
			select {
			case <-time.After(silentRouteTestRefusal):
				return response, nil
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
		})
		silentRouteTestSocket(preferred)

		// within one holdoff of the first copy's loss, and with no answer time
		// noted, so that the holdoff alone keeps the copies back
		requestCount := int(settings.SilentRouteCopyHoldoff / createTime)
		for i := range requestCount {
			preferred.answerDuration = 0
			if contractBytes, elapsed, err := contractCopyTestSend(t, ctx, strategy, true); err != nil || elapsed != createTime {
				t.Fatalf("request %d: contract=%q after %s, err=%v", i, contractBytes, elapsed, err)
			}
		}
		if createCount, postCount := platform.counts(); createCount != requestCount || postCount != requestCount+1 {
			t.Fatalf("created %d, requests %d; want %d and one copy", createCount, postCount, requestCount)
		}
	})
}
