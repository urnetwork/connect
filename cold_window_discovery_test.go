package connect

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestColdWindowDiscoveryUsesSoleDirectRoute(t *testing.T) {
	credential := rand.Text()
	providerId := NewId()
	helloEntered := make(chan struct{}, 1)
	var posts atomic.Int64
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
		case r.Method == http.MethodPost && r.URL.Path == "/network/find-providers2":
			var args FindProviders2Args
			if err := json.NewDecoder(r.Body).Decode(&args); err != nil || args.RankMode != "quality" || args.Count != 4 {
				http.Error(w, "invalid provider lookup", http.StatusBadRequest)
				return
			}
			if posts.Add(1) != 1 {
				http.Error(w, "duplicate provider lookup", http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(FindProviders2Result{Providers: []*FindProvidersProvider{{ClientId: providerId}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	strategy, dialer := newDeliveryTestStrategy(t, nil)
	api := NewBringYourApi(t.Context(), strategy, server.URL)
	defer api.Close()
	api.SetByJwt(credential)
	generator := &ApiMultiClientGenerator{ctx: t.Context(), clientStrategy: strategy, api: api}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		result, err := generator.findProviders2(context.WithValue(ctx, windowDiscoveryHttpKey{}, true), &FindProviders2Args{RankMode: "quality", Count: 4})
		if err == nil && (len(result.Providers) != 1 || result.Providers[0].ClientId != providerId) {
			err = fmt.Errorf("unexpected provider lookup result")
		}
		done <- err
	}()

	select {
	case <-helloEntered:
		cancel()
		<-done
		if posts.Load() != 0 {
			t.Fatal("held hello did not precede the lookup")
		}
		t.Fatal("COLD_WINDOW_DISCOVERY_HELLO_BLOCKS_SOLE_ROUTE")
	case err := <-done:
		if err != nil || posts.Load() != 1 || strategy.dialerDelivered(dialer) {
			t.Fatalf("sole-route lookup failed: err=%v posts=%d", err, posts.Load())
		}
	case <-ctx.Done():
		<-done
		t.Fatal("lookup reached neither handler")
	}
}
