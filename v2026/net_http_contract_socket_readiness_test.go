package connect

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

func TestContractControlUsesTwoDistinctWarmSocketProofs(t *testing.T) {
	credential := rand.Text()
	response, err := proto.Marshal(&protocol.Pack{Frames: []*protocol.Frame{
		{MessageType: protocol.MessageType_TransferCreateContractResult},
	}})
	if err != nil {
		t.Fatal(err)
	}
	encodedResponse := base64.StdEncoding.EncodeToString(response)
	var warmingComplete atomic.Bool
	postSockets := make(chan string, 4)
	extraHello := make(chan struct{}, 1)
	releaseWarm := make(chan struct{})
	releaseRepeat := make(chan struct{})
	var releaseWarmOnce, releaseRepeatOnce sync.Once
	finishWarm := func() { releaseWarmOnce.Do(func() { close(releaseWarm) }) }
	finishRepeat := func() { releaseRepeatOnce.Do(func() { close(releaseRepeat) }) }
	var hellos, posts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+credential {
			http.Error(w, "unexpected credential", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hello":
			hellos.Add(1)
			if warmingComplete.Load() {
				select {
				case extraHello <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				return
			}
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodPost && r.URL.Path == "/connect/control":
			posts.Add(1)
			gate := releaseWarm
			if warmingComplete.Load() {
				gate = releaseRepeat
			}
			select {
			case postSockets <- r.RemoteAddr:
			case <-r.Context().Done():
				return
			}
			select {
			case <-gate:
				_ = json.NewEncoder(w).Encode(ConnectControlResult{Pack: encodedResponse})
			case <-r.Context().Done():
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer finishWarm()
	defer finishRepeat()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	strategy, direct := newDeliveryTestStrategy(t, nil)
	control := NewApiOutOfBandControl(ctx, strategy, credential, server.URL)
	defer control.Close()
	defer cancel()

	call := func() <-chan error {
		done := make(chan error, 1)
		control.SendControlWithCtx(ctx, []*protocol.Frame{
			{MessageType: protocol.MessageType_TransferCreateContract},
		}, func(_ []*protocol.Frame, err error) { done <- err })
		return done
	}
	awaitSocket := func() string {
		t.Helper()
		select {
		case socket := <-postSockets:
			return socket
		case <-ctx.Done():
			t.Fatal("one of the warmup requests never reached the POST handler")
			return ""
		}
	}
	wait := func(done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("contract request did not complete")
		}
	}
	// The second warm call starts once the first POST is held on its socket,
	// so no request of either call waits on a dial while the other frees a
	// socket. net/http hands such a request the freed socket and pools the
	// one it dialed; when that dial ends after the warm sockets went idle,
	// that socket, which no POST verified, is the most recently idle one and
	// the first a repeat POST takes.
	firstWarm := call()
	firstSocket := awaitSocket()
	secondWarm := call()
	secondSocket := awaitSocket()
	if firstSocket == secondSocket {
		t.Fatal("warm proofs must come from distinct sockets")
	}
	finishWarm()
	wait(firstWarm)
	wait(secondWarm)
	if hellos.Load() != 2 || posts.Load() != 2 || strategy.dialerDelivered(direct) {
		t.Fatalf("unexpected warmup hello=%d post=%d", hellos.Load(), posts.Load())
	}

	warmingComplete.Store(true)
	firstRepeat, secondRepeat := call(), call()
	repeatSocketKVs := map[string]bool{}
	for range 2 {
		select {
		case socket := <-postSockets:
			if repeatSocketKVs[socket] || socket != firstSocket && socket != secondSocket {
				t.Fatal("repeat did not reuse both independently verified sockets")
			}
			repeatSocketKVs[socket] = true
		case <-extraHello:
			t.Fatal("DISTINCT_WARM_SOCKET_PROOF_LOST: held readiness GET blocked a repeat POST")
		case <-ctx.Done():
			t.Fatal("repeat reached neither control handler")
		}
	}
	finishRepeat()
	wait(firstRepeat)
	wait(secondRepeat)
	if posts.Load() != 4 || hellos.Load() != 2 || strategy.dialerDelivered(direct) {
		t.Fatalf("unexpected terminal hello=%d post=%d", hellos.Load(), posts.Load())
	}
}
