package connect

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRepeatReplacementIdentityMintUsesVerifiedOrigin(t *testing.T) {
	testRepeatReplacementIdentityMint(t, false)
}

func TestRepeatReplacementIdentityMintSurvivesContractReadinessChurn(t *testing.T) {
	testRepeatReplacementIdentityMint(t, true)
}

func testRepeatReplacementIdentityMint(t *testing.T, churn bool) {
	t.Helper()
	credential := rand.Text()
	sourceClientId := NewId()
	childIds := []Id{NewId(), NewId()}
	tokens := []string{generatorCredentialTestJwt(t, childIds[0]), generatorCredentialTestJwt(t, childIds[1])}
	var hellos, posts, acceptedSockets atomic.Int64
	repeatHello := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+credential {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hello":
			if hellos.Add(1) == 1 {
				close(repeatHello)
				<-r.Context().Done()
				return
			}
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodPost && r.URL.Path == "/network/auth-client":
			var args AuthNetworkClientArgs
			if err := json.NewDecoder(r.Body).Decode(&args); err != nil || args.SourceClientId == nil || *args.SourceClientId != sourceClientId {
				http.Error(w, "wrong mint request", http.StatusBadRequest)
				return
			}
			index := posts.Add(1) - 1
			if int64(len(tokens)) <= index {
				http.Error(w, "duplicate mint", http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(AuthNetworkClientResult{ByClientJwt: tokens[index]})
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
	api := NewBringYourApi(t.Context(), strategy, server.URL)
	api.SetByJwt(credential)
	generator := &ApiMultiClientGenerator{ctx: t.Context(), api: api, sourceClientId: &sourceClientId}
	first, err := generator.NewClientArgsContext(t.Context())
	if err != nil || first.ClientId != childIds[0] || hellos.Load() != 0 || posts.Load() != 1 ||
		acceptedSockets.Load() != 1 || strategy.dialerDelivered(direct) {
		t.Fatalf("initial mint failed: err=%v hellos=%d posts=%d sockets=%d", err, hellos.Load(), posts.Load(), acceptedSockets.Load())
	}

	if churn {
		// Fill the contract readiness budget without replacing the socket
		// that carried the validated first mint.
		pool := direct.httpPool
		pool.stateLock.Lock()
		for index := range maxVerifiedHttpAuthorityCount {
			operation := &verifiedHttpOperation{
				endpoint:       contractControlHttpEndpoint,
				origin:         server.URL,
				credentialHash: [32]byte{byte(index)},
			}
			evidence := pool.verifiedHttpEvidenceWithLock(operation, true)
			evidence.hint.deadline = time.Now().Add(time.Hour)
		}
		pool.stateLock.Unlock()
	}

	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	type mintResult struct {
		args *MultiClientGeneratorClientArgs
		err  error
	}
	done := make(chan mintResult, 1)
	go func() {
		args, err := generator.NewClientArgsContext(ctx)
		done <- mintResult{args: args, err: err}
	}()
	select {
	case <-repeatHello:
		cancel()
		<-done
		if posts.Load() != 1 || acceptedSockets.Load() != 1 {
			t.Fatalf("unexpected request before the held hello: posts=%d sockets=%d", posts.Load(), acceptedSockets.Load())
		}
		t.Fatal("REPEAT_MINT_HELLO_BLOCKS_POST: a live mint connection waited for another hello")
	case result := <-done:
		if result.err != nil || result.args.ClientId != childIds[1] || hellos.Load() != 0 || posts.Load() != 2 ||
			acceptedSockets.Load() != 1 || strategy.dialerDelivered(direct) {
			t.Fatalf("repeat mint failed: err=%v hellos=%d posts=%d sockets=%d", result.err, hellos.Load(), posts.Load(), acceptedSockets.Load())
		}
	case <-ctx.Done():
		<-done
		t.Fatal("repeat mint reached neither handler")
	}
}

func TestAuthNetworkClientSyncNilArgsReachOrdinaryHandler(t *testing.T) {
	var posts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hello":
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodPost && r.URL.Path == "/network/auth-client":
			var args *AuthNetworkClientArgs
			if err := json.NewDecoder(r.Body).Decode(&args); err != nil || args != nil {
				http.Error(w, "expected null args", http.StatusBadRequest)
				return
			}
			posts.Add(1)
			_ = json.NewEncoder(w).Encode(AuthNetworkClientResult{Error: &AuthNetworkClientError{Message: "args required"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	strategy, _ := newDeliveryTestStrategy(t, nil)
	api := NewBringYourApi(t.Context(), strategy, server.URL)
	result, err := api.AuthNetworkClientSyncWithCtx(t.Context(), nil)
	if err != nil || result == nil || result.Error == nil || result.Error.Message != "args required" || posts.Load() != 1 {
		t.Fatalf("unexpected ordinary handler result: result=%+v err=%v posts=%d", result, err, posts.Load())
	}
}

// With a sole direct route, the first mint can make its authenticated POST
// on a fresh socket without a serial route-selection request.
func TestColdReplacementIdentityMintUsesSoleDirectRoute(t *testing.T) {
	credential := rand.Text()
	parentId, childId := NewId(), NewId()
	childJwt := generatorCredentialTestJwt(t, childId)
	helloEntered := make(chan struct{}, 1)
	var posts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+credential {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hello":
			helloEntered <- struct{}{}
			<-r.Context().Done()
		case r.Method == http.MethodPost && r.URL.Path == "/network/auth-client":
			var args AuthNetworkClientArgs
			if err := json.NewDecoder(r.Body).Decode(&args); err != nil || args.SourceClientId == nil || *args.SourceClientId != parentId {
				http.Error(w, "wrong mint request", http.StatusBadRequest)
				return
			}
			if posts.Add(1) != 1 {
				http.Error(w, "duplicate mint", http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(AuthNetworkClientResult{ByClientJwt: childJwt})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	strategy, direct := newDeliveryTestStrategy(t, nil)
	api := NewBringYourApi(t.Context(), strategy, server.URL)
	api.SetByJwt(credential)
	generator := &ApiMultiClientGenerator{ctx: t.Context(), api: api, sourceClientId: &parentId}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		args, err := generator.NewClientArgsContext(ctx)
		if err == nil && args.ClientId != childId {
			err = fmt.Errorf("unexpected child identity")
		}
		done <- err
	}()
	select {
	case <-helloEntered:
		cancel()
		<-done
		if posts.Load() != 0 {
			t.Fatal("held hello did not precede the mint")
		}
		t.Fatal("COLD_MINT_HELLO_BLOCKS_SOLE_ROUTE")
	case err := <-done:
		if err != nil || posts.Load() != 1 || strategy.dialerDelivered(direct) {
			t.Fatalf("sole-route mint failed: err=%v posts=%d", err, posts.Load())
		}
	case <-ctx.Done():
		<-done
		t.Fatal("cold mint reached neither handler")
	}
}
