package connect

// How a DoH request is sent (sendDohRequest, on the transport directly when
// http.Client.Do would add nothing) and admitted
// (dohCacheLifecycle.requestContext, with no second linked context inside an
// admitted operation). memory_bound_ios_dns_path_test.go bounds what a query
// allocates on the way; these keep what the shorter way must not lose.

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A response with status, location and body for request.
func newTestDohSendResponse(request *http.Request, status int, location string, body string) *http.Response {
	response := &http.Response{
		StatusCode:    status,
		Proto:         "HTTP/2.0",
		ProtoMajor:    2,
		Header:        http.Header{},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       request,
	}
	if location != "" {
		response.Header.Set("Location", location)
	}
	return response
}

// A redirect of a DoH path is followed, for each status http.Client.Do
// follows, and a redirect status with no location is the answer, as Do has it.
func TestDohRequestFollowsARedirect(t *testing.T) {
	for _, status := range []int{
		http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
	} {
		httpClient := &http.Client{
			Timeout: time.Minute,
			Transport: dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
				if request.URL.Path == "/old" {
					return newTestDohSendResponse(request, status, "https://doh.example/new", ""), nil
				}
				return newTestDohSendResponse(request, http.StatusOK, "", request.URL.Path+" "+request.Header.Get("Accept")), nil
			}),
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, "GET", "https://doh.example/old", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header = newDohRequestHeader()
		response, err := sendDohRequest(httpClient, request)
		if err != nil {
			t.Fatalf("status %d: %v", status, err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK || string(body) != "/new application/dns-message" {
			t.Errorf("status %d: answered %d %q (%v), want the new path's answer", status, response.StatusCode, body, err)
		}
	}

	httpClient := &http.Client{
		Transport: dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return newTestDohSendResponse(request, http.StatusFound, "", ""), nil
		}),
	}
	request, err := http.NewRequestWithContext(t.Context(), "GET", "https://doh.example/old", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := sendDohRequest(httpClient, request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusFound {
		t.Errorf("a redirect status with no location answered %d", response.StatusCode)
	}
}

// A url that names a user still carries its authorization, which only
// http.Client.Do writes.
func TestDohRequestKeepsTheUrlsAuthorization(t *testing.T) {
	username, password := "", ""
	httpClient := &http.Client{
		Transport: dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			username, password, _ = request.BasicAuth()
			return newTestDohSendResponse(request, http.StatusOK, "", ""), nil
		}),
	}
	request, err := http.NewRequestWithContext(t.Context(), "GET", "https://user:secret@doh.example/dns-query", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := sendDohRequest(httpClient, request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if username != "user" || password != "secret" {
		t.Errorf("the request authorized %q:%q", username, password)
	}
}

// The client's timeout still ends a request whose context has no deadline, or
// a later one.
func TestDohRequestKeepsTheClientTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		httpClient := &http.Client{
			Timeout: 5 * time.Second,
			Transport: dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
				select {
				case <-request.Context().Done():
					return nil, request.Context().Err()
				case <-request.Cancel:
					return nil, context.DeadlineExceeded
				}
			}),
		}
		laterCtx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		for _, ctx := range []context.Context{t.Context(), laterCtx} {
			request, err := http.NewRequestWithContext(ctx, "GET", "https://doh.example/dns-query", nil)
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if response, err := sendDohRequest(httpClient, request); err == nil {
				response.Body.Close()
				t.Fatal("a request no server answered was answered")
			}
			if elapsed := time.Since(start); elapsed != httpClient.Timeout {
				t.Errorf("the request ended after %v, want the client's %v", elapsed, httpClient.Timeout)
			}
		}
	})
}

// A request inside an admitted operation takes the operation's context, which
// a network change and the operation's end cancel, and shutdown waits for it
// even when it outlives the operation. A request with no admission, or one of
// another cache, is admitted on its own.
func TestDohRequestIsAdmittedWithItsOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lifecycle := newDohCacheLifecycle(0)
		other := newDohCacheLifecycle(0)

		operationCtx, operationDone, ok := lifecycle.context(t.Context())
		if !ok {
			t.Fatal("the operation was not admitted")
		}
		fanOutCtx, fanOutCancel := context.WithTimeout(operationCtx, time.Hour)
		defer fanOutCancel()
		requestCtx, requestDone, ok := lifecycle.requestContext(fanOutCtx)
		if !ok {
			t.Fatal("the request was not admitted")
		}
		if requestCtx != fanOutCtx {
			t.Error("a request inside an admitted operation took a second linked context")
		}

		// not the other cache's operation
		otherCtx, otherDone, ok := other.requestContext(fanOutCtx)
		if !ok {
			t.Fatal("the other cache's request was not admitted")
		}
		if otherCtx == fanOutCtx {
			t.Error("a request took another cache's admission for its own")
		}
		other.networkChanged(errDohNetworkChanged)
		if context.Cause(otherCtx) != errDohNetworkChanged || requestCtx.Err() != nil {
			t.Errorf("the other cache's network change left its request %v and this one %v", context.Cause(otherCtx), requestCtx.Err())
		}
		otherDone()
		other.shutdown()

		lifecycle.networkChanged(errDohNetworkChanged)
		if cause := context.Cause(requestCtx); cause != errDohNetworkChanged {
			t.Errorf("the network change left the request with cause %v", cause)
		}
		operationDone()

		shutdownDone := make(chan struct{})
		go func() {
			defer close(shutdownDone)
			lifecycle.shutdown()
		}()
		synctest.Wait()
		select {
		case <-shutdownDone:
			t.Fatal("shutdown did not wait for the request that outlived its operation")
		default:
		}
		if _, _, ok := lifecycle.requestContext(fanOutCtx); ok {
			t.Error("a request was admitted after shutdown began")
		}
		requestDone()
		<-shutdownDone
	})
}
