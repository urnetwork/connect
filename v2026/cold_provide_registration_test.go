package connect

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

func TestColdProvideRegistrationUsesSoleDirectRoute(t *testing.T) {
	testColdControlRegistration(t, protocol.MessageType_TransferProvide, false)
}

func TestColdProvideRegistrationDoesNotFollowRedirect(t *testing.T) {
	testColdControlRegistration(t, protocol.MessageType_TransferProvide, true)
}

func TestColdClientKeyRegistrationUsesSoleDirectRoute(t *testing.T) {
	testColdControlRegistration(t, protocol.MessageType_TransferClientKey, false)
}

func TestColdClientKeyRegistrationDoesNotFollowRedirect(t *testing.T) {
	testColdControlRegistration(t, protocol.MessageType_TransferClientKey, true)
}

func testColdControlRegistration(t *testing.T, messageType protocol.MessageType, redirect bool) {
	t.Helper()
	credential := rand.Text()
	helloEntered := make(chan struct{}, 1)
	var posts, redirects atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+credential {
			http.Error(w, "unexpected credential", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hello":
			select {
			case helloEntered <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		case r.Method == http.MethodPost && r.URL.Path == "/connect/control":
			var args ConnectControlArgs
			if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
				http.Error(w, "invalid control request", http.StatusBadRequest)
				return
			}
			payload, err := base64.StdEncoding.DecodeString(args.Pack)
			pack := &protocol.Pack{}
			if err != nil || proto.Unmarshal(payload, pack) != nil || len(pack.Frames) != 1 ||
				pack.Frames[0].GetMessageType() != messageType {
				http.Error(w, "unexpected control frame", http.StatusBadRequest)
				return
			}
			if posts.Add(1) != 1 {
				http.Error(w, "duplicate registration", http.StatusConflict)
				return
			}
			if redirect {
				http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
				return
			}
			_ = json.NewEncoder(w).Encode(ConnectControlResult{})
		case r.URL.Path == "/redirected":
			redirects.Add(1)
			_ = json.NewEncoder(w).Encode(ConnectControlResult{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	strategy, dialer := newDeliveryTestStrategy(t, nil)
	control := NewApiOutOfBandControl(t.Context(), strategy, credential, server.URL)
	defer control.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done := make(chan error, 1)
	control.SendControlWithCtx(ctx, []*protocol.Frame{
		{MessageType: messageType},
	}, func(_ []*protocol.Frame, err error) { done <- err })

	select {
	case <-helloEntered:
		cancel()
		<-done
		if posts.Load() != 0 {
			t.Fatal("held hello did not precede the registration")
		}
		t.Fatalf("COLD_REGISTRATION_HELLO_BLOCKS_SOLE_ROUTE: %s", messageType)
	case err := <-done:
		if (err != nil) != redirect || posts.Load() != 1 || redirects.Load() != 0 || strategy.dialerDelivered(dialer) {
			t.Fatalf("unexpected registration result: err=%v posts=%d redirects=%d", err, posts.Load(), redirects.Load())
		}
	case <-ctx.Done():
		<-done
		t.Fatal("registration reached neither handler")
	}
}
