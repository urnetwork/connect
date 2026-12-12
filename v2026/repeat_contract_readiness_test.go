package connect

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

// A healthy sole HTTP/1 route already carried the exact signed control
// endpoint. Holding a second hello exposes the extra dependency.
func TestRepeatContractControlUsesVerifiedOrigin(t *testing.T) {
	testRepeatContractControl(t, false)
}

func TestRepeatContractControlKeepsDifferentCredentialsIndependent(t *testing.T) {
	testRepeatContractControl(t, true)
}

func testRepeatContractControl(t *testing.T, interleave bool) {
	t.Helper()
	credential := rand.Text()
	otherCredential := rand.Text()
	var seededCount int64 = 1
	if interleave {
		seededCount++
	}
	responsePack, err := proto.Marshal(&protocol.Pack{Frames: []*protocol.Frame{
		{MessageType: protocol.MessageType_TransferCreateContractResult},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var acceptedSockets, hellos, posts atomic.Int64
	repeatHello := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization := r.Header.Get("Authorization")
		if authorization != "Bearer "+credential && (!interleave || authorization != "Bearer "+otherCredential) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hello":
			if hellos.Add(1) == seededCount+1 {
				close(repeatHello)
				<-r.Context().Done()
				return
			}
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodPost && r.URL.Path == "/connect/control":
			posts.Add(1)
			_ = json.NewEncoder(w).Encode(ConnectControlResult{Pack: base64.StdEncoding.EncodeToString(responsePack)})
		default:
			http.NotFound(w, r)
		}
	}))
	server.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		acceptedSockets.Add(1)
		return ctx
	}
	server.Start()
	defer server.Close()
	strategy, direct := newDeliveryTestStrategy(t, nil)
	control := NewApiOutOfBandControl(t.Context(), strategy, credential, server.URL)
	defer control.Close()
	call := func(ctx context.Context, control *ApiOutOfBandControl) error {
		done := make(chan error, 1)
		control.SendControlWithCtx(ctx, []*protocol.Frame{
			{MessageType: protocol.MessageType_TransferCreateContract},
		}, func(_ []*protocol.Frame, err error) { done <- err })
		return <-done
	}
	if err := call(t.Context(), control); err != nil {
		t.Fatal(err)
	}
	if hellos.Load() != 1 || posts.Load() != 1 || acceptedSockets.Load() != 1 || strategy.dialerDelivered(direct) {
		t.Fatalf("initial request violated premises: hellos=%d posts=%d sockets=%d verified=%t",
			hellos.Load(), posts.Load(), acceptedSockets.Load(), strategy.dialerDelivered(direct))
	}

	if interleave {
		otherControl := NewApiOutOfBandControl(t.Context(), strategy, otherCredential, server.URL)
		defer otherControl.Close()
		if err := call(t.Context(), otherControl); err != nil {
			t.Fatal(err)
		}
		if hellos.Load() != seededCount || posts.Load() != seededCount || acceptedSockets.Load() != 1 {
			t.Fatalf("second credential borrowed the first hint: hellos=%d posts=%d sockets=%d",
				hellos.Load(), posts.Load(), acceptedSockets.Load())
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- call(ctx, control) }()
	select {
	case <-repeatHello:
		cancel()
		<-done
		if posts.Load() != seededCount || acceptedSockets.Load() != 1 {
			t.Fatalf("held hello did not precede the second post on the original socket: posts=%d sockets=%d",
				posts.Load(), acceptedSockets.Load())
		}
		t.Fatal("REPEAT_CONTRACT_HELLO_BLOCKS_POST: a verified origin still waits for another hello")
	case err := <-done:
		if err != nil || posts.Load() != seededCount+1 || hellos.Load() != seededCount || acceptedSockets.Load() != 1 ||
			strategy.dialerDelivered(direct) {
			t.Fatalf("repeat request failed: err=%v hellos=%d posts=%d sockets=%d verified=%t",
				err, hellos.Load(), posts.Load(), acceptedSockets.Load(), strategy.dialerDelivered(direct))
		}
	case <-ctx.Done():
		<-done
		t.Fatal("repeat request reached neither control handler")
	}
}

// A consumed hint owns one submission even if a response is redirected or
// cannot be decoded. The next request must establish readiness again.
func TestRepeatContractControlDoesNotReplayAnUnsuccessfulSubmission(t *testing.T) {
	for _, responseKind := range []string{"redirect", "invalid-result"} {
		t.Run(responseKind, func(t *testing.T) {
			responsePack, err := proto.Marshal(&protocol.Pack{Frames: []*protocol.Frame{
				{MessageType: protocol.MessageType_TransferCreateContractResult},
			}})
			if err != nil {
				t.Fatal(err)
			}

			var hellos, posts, redirects atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/hello":
					hellos.Add(1)
					_, _ = w.Write([]byte("{}"))
				case "/connect/control":
					if posts.Add(1) == 2 {
						if responseKind == "redirect" {
							http.Redirect(w, r, "/redirect-target", http.StatusTemporaryRedirect)
						} else {
							_, _ = w.Write([]byte("{"))
						}
						return
					}
					_ = json.NewEncoder(w).Encode(ConnectControlResult{Pack: base64.StdEncoding.EncodeToString(responsePack)})
				case "/redirect-target":
					redirects.Add(1)
					http.Error(w, "unexpected redirect", http.StatusBadRequest)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			strategy, _ := newDeliveryTestStrategy(t, nil)
			control := NewApiOutOfBandControl(t.Context(), strategy, rand.Text(), server.URL)
			defer control.Close()
			call := func() error {
				done := make(chan error, 1)
				control.SendControlWithCtx(t.Context(), []*protocol.Frame{
					{MessageType: protocol.MessageType_TransferCreateContract},
				}, func(_ []*protocol.Frame, err error) { done <- err })
				return <-done
			}
			if err := call(); err != nil {
				t.Fatal(err)
			}
			if err := call(); err == nil || posts.Load() != 2 || hellos.Load() != 1 || redirects.Load() != 0 {
				t.Fatalf("failed submission replayed or left the verified route: err=%v posts=%d hellos=%d redirects=%d",
					err, posts.Load(), hellos.Load(), redirects.Load())
			}
			if err := call(); err != nil || posts.Load() != 3 || hellos.Load() != 2 || redirects.Load() != 0 {
				t.Fatalf("failed submission left a live hint: err=%v posts=%d hellos=%d redirects=%d",
					err, posts.Load(), hellos.Load(), redirects.Load())
			}
		})
	}
}

// A closed proven socket withdraws evidence even while its pool lives.
func TestRepeatContractControlRefreshesAfterVerifiedSocketCloses(t *testing.T) {
	responsePack, err := proto.Marshal(&protocol.Pack{Frames: []*protocol.Frame{
		{MessageType: protocol.MessageType_TransferCreateContractResult},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var hellos, posts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hello":
			hellos.Add(1)
			_, _ = w.Write([]byte("{}"))
		case "/connect/control":
			posts.Add(1)
			_ = json.NewEncoder(w).Encode(ConnectControlResult{Pack: base64.StdEncoding.EncodeToString(responsePack)})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	strategy, direct := newDeliveryTestStrategy(t, nil)
	control := NewApiOutOfBandControl(t.Context(), strategy, rand.Text(), server.URL)
	defer control.Close()
	call := func() error {
		done := make(chan error, 1)
		control.SendControlWithCtx(t.Context(), []*protocol.Frame{
			{MessageType: protocol.MessageType_TransferCreateContract},
		}, func(_ []*protocol.Frame, err error) { done <- err })
		return <-done
	}
	if err := call(); err != nil {
		t.Fatal(err)
	}
	direct.mutex.Lock()
	pool := direct.httpPool
	direct.mutex.Unlock()
	if pool == nil {
		t.Fatal("successful request did not retain an HTTP pool")
	}
	pool.stateLock.Lock()
	var connection *clientHttpPoolConn
	for candidate := range pool.conns {
		connection = candidate
		break
	}
	connectionCount := len(pool.conns)
	pool.stateLock.Unlock()
	if connectionCount != 1 {
		t.Fatalf("expected one verified socket, got %d", connectionCount)
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	if err := call(); err != nil || posts.Load() != 2 || hellos.Load() != 2 {
		t.Fatalf("closed socket bypassed readiness: err=%v posts=%d hellos=%d", err, posts.Load(), hellos.Load())
	}
}
