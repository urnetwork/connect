package connect

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
	"time"
)

func TestNativeHttpReusesConnectionsAcrossControlBursts(t *testing.T) {
	const burstSize = 4
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{}, burstSize)
	firstRelease, secondRelease := make(chan struct{}), make(chan struct{})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		entered <- struct{}{}
		release := firstRelease
		if request.URL.Path == "/second" {
			release = secondRelease
		}
		select {
		case <-release:
			writer.WriteHeader(http.StatusNoContent)
		case <-request.Context().Done():
		}
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	defer cancel()
	settings := DefaultClientStrategySettings()
	dialer := &clientDialer{settings: settings}
	client, pool := dialer.acquireHttpClient()
	defer dialer.Close()
	defer pool.release()
	var coldDials atomic.Int32

	runBurst := func(path string, release chan struct{}) {
		t.Helper()
		results := make(chan error, burstSize)
		for range burstSize {
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				trace := &httptrace.ClientTrace{GotConn: func(connection httptrace.GotConnInfo) {
					if !connection.Reused {
						coldDials.Add(1)
					}
				}}
				response, err := client.Do(request.WithContext(httptrace.WithClientTrace(ctx, trace)))
				if err == nil {
					err = response.Body.Close()
				}
				results <- err
			}()
		}
		for range burstSize {
			select {
			case <-entered:
			case err := <-results:
				t.Fatalf("request returned before the burst reached the server: %v", err)
			case <-ctx.Done():
				t.Fatal("control burst did not reach the server")
			}
		}
		close(release)
		for range burstSize {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
	}
	runBurst("/first", firstRelease)
	coldBefore := coldDials.Load()
	if coldBefore != burstSize {
		t.Fatalf("warm-up used %d new connections, want %d", coldBefore, burstSize)
	}
	runBurst("/second", secondRelease)
	if coldAfter := coldDials.Load(); coldAfter != coldBefore {
		t.Fatalf("WARM_CONTROL_BURST_REDIALED: used %d new connections", coldAfter-coldBefore)
	}
}
