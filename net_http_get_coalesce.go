package connect

// net_http_get_coalesce.go -- identical GETs in flight share one request.
//
// A tunnel start asks the platform the same questions many times at once: the
// peer sessions of each window client look up the same exits' identity keys
// (/key/<id>, for the cross-check and again for the post-quantum listing) and
// key histories (/key/<id>/history), and each lookup was a request of its
// own, with its own race of routes, its own answer buffer and its own
// goroutines. A data GET of the api (HttpGetWithStrategy, whose answer is the
// same for every caller with the same credential) now joins an identical one
// in flight on the same strategy: the same url, the same credential, the same
// client info header and the same redirect policy. The first caller runs the
// request, on its own goroutine and in its own context, and the others wait
// for it: every waiter returns its answer, the same bytes, which are shared
// and read only (every caller decodes them into its own result), and an error
// the request ends with is every waiter's error.
//
// A GET that proves something about the route it takes is never shared: a
// /hello is a reachability proof of its own socket, and the extender hint a
// probe of the direct path, so another caller's answer cannot stand in for
// it. Those go through HttpGetWithStrategyRaw, which sends every GET on its
// own, and a /hello is refused here whatever entry point it comes by.
//
// A waiter whose context ends stops waiting and returns its context's error;
// the request goes on for the others. The runner's context still ends the
// request, as it did before: a waiter that is still live takes that end for no
// answer, and sends the request again, the first of them as the new runner. A
// GET whose context observes its own attempts (httpAttemptCauseObserverKey)
// runs alone, since another caller's request would not report to it.

import (
	"context"
	"net/url"
	"path"
	"sync"
)

// What makes two GETs identical.
type httpGetCoalesceKey struct {
	requestUrl        string
	byJwt             string
	clientInfo        string
	redirectsDisabled bool
}

// One GET in flight and, once done is closed, its outcome. The fields are
// written before done is closed and read only after.
type httpGetCall struct {
	done      chan struct{}
	bodyBytes []byte
	err       error
	// the request ended with its runner's context, or its runner's panic,
	// not with an answer
	runnerEnded bool
}

// The GETs in flight of one strategy. Safe for concurrent use.
type httpGetCoalescer struct {
	stateLock sync.Mutex
	calls     map[httpGetCoalesceKey]*httpGetCall
}

func newHttpGetCoalescer() *httpGetCoalescer {
	return &httpGetCoalescer{
		calls: map[httpGetCoalesceKey]*httpGetCall{},
	}
}

// The key of a GET of requestUrl with byJwt in ctx, and false for a GET that
// runs alone: one whose context observes its attempts, and a /hello.
func newHttpGetCoalesceKey(ctx context.Context, requestUrl string, byJwt string) (httpGetCoalesceKey, bool) {
	if ctx.Value(httpAttemptCauseObserverKey{}) != nil {
		return httpGetCoalesceKey{}, false
	}
	if parsedUrl, err := url.Parse(requestUrl); err != nil || path.Base(parsedUrl.Path) == "hello" {
		return httpGetCoalesceKey{}, false
	}
	redirectsDisabled, _ := ctx.Value(httpRedirectsDisabledKey{}).(bool)
	return httpGetCoalesceKey{
		requestUrl:        requestUrl,
		byJwt:             byJwt,
		clientInfo:        ClientInfoFromContext(ctx).Json(),
		redirectsDisabled: redirectsDisabled,
	}, true
}

// A data GET through the strategy's coalescer (HttpGetWithStrategy).
func httpGetDataWithStrategyRaw(
	ctx context.Context,
	clientStrategy *ClientStrategy,
	requestUrl string,
	byJwt string,
) ([]byte, error) {
	get := func(ctx context.Context) ([]byte, error) {
		return HttpGetWithStrategyRaw(ctx, clientStrategy, requestUrl, byJwt)
	}
	key, ok := newHttpGetCoalesceKey(ctx, requestUrl, byJwt)
	if !ok || clientStrategy == nil {
		return get(ctx)
	}
	return clientStrategy.getCoalescer.do(ctx, key, get)
}

// Runs get in ctx for the key, or waits for the identical GET in flight and
// returns its outcome. A nil coalescer runs get.
func (self *httpGetCoalescer) do(
	ctx context.Context,
	key httpGetCoalesceKey,
	get func(context.Context) ([]byte, error),
) ([]byte, error) {
	if self == nil {
		return get(ctx)
	}
	for {
		call, runner := func() (*httpGetCall, bool) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if call, ok := self.calls[key]; ok {
				return call, false
			}
			call := &httpGetCall{done: make(chan struct{})}
			self.calls[key] = call
			return call, true
		}()
		if runner {
			return self.run(ctx, key, call, get)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-call.done:
		}
		if !call.runnerEnded {
			return call.bodyBytes, call.err
		}
		// the runner's end ended the request: this waiter sends it again
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

// Runs the call's request as its runner and gives its outcome to the waiters.
func (self *httpGetCoalescer) run(
	ctx context.Context,
	key httpGetCoalesceKey,
	call *httpGetCall,
	get func(context.Context) ([]byte, error),
) ([]byte, error) {
	answered := false
	defer func() {
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.calls[key] == call {
				delete(self.calls, key)
			}
		}()
		if !answered {
			// a panic: the waiters send the request again
			call.runnerEnded = true
		}
		close(call.done)
	}()
	bodyBytes, err := get(ctx)
	call.bodyBytes, call.err = bodyBytes, err
	call.runnerEnded = err != nil && ctx.Err() != nil
	answered = true
	return bodyBytes, err
}
