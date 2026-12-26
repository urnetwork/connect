//go:build !js

package connect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

// A fixed diagnostic while retaining typed HTTP status, cancellation, and
// caller admission errors for inspection without rendering their contents.
type httpPostOnceError struct {
	cause error
}

// Safe to include in logs.
func (self *httpPostOnceError) Error() string {
	return "one-shot HTTP POST failed"
}

// Keep the cause opaque in Go-syntax formatting too.
func (self *httpPostOnceError) GoString() string {
	return self.Error()
}

// Preserves the original error's type.
func (self *httpPostOnceError) Unwrap() error {
	return self.cause
}

// A transport without a connection-bound send cannot carry this operation.
var errHttpPostOnceTransport = errors.New("the HTTP transport does not support one-shot sends")

// Network and provider errors can contain the request or reply. Only retain
// their stable classification.
var errHttpPostOnceTransfer = errors.New("the HTTP transfer failed")
var errHttpPostOnceIncomplete = errors.New("the HTTP response was incomplete")

// Retains recognized lifetime errors without attaching provider text.
func httpPostOnceCause(err error, fallback error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return fallback
	}
}

// The longest code of a refusal that is kept.
const httpPostOnceCodeMaxByteCount = 64

// What a refusal's status keeps of its body: {"code": ...} alone, where the
// body is an object whose code is a word of a to z, 0 to 9 and _, nil for
// every other body. A caller tells one refusal from another by it, such as a
// sign-in that is too old from a role that may not. No other text is kept,
// which can repeat the request or its bearer.
func httpPostOnceRefusalCode(body []byte) []byte {
	refusal := struct {
		Code string `json:"code"`
	}{}
	if json.Unmarshal(body, &refusal) != nil || refusal.Code == "" || httpPostOnceCodeMaxByteCount < len(refusal.Code) {
		return nil
	}
	for _, c := range []byte(refusal.Code) {
		if c != '_' && (c < 'a' || 'z' < c) && (c < '0' || '9' < c) {
			return nil
		}
	}
	kept, err := json.Marshal(refusal)
	if err != nil {
		return nil
	}
	return kept
}

// Uses the strategy's dialers to establish a route, then admits and sends one
// authenticated POST. The admission runs without strategy locks just before
// the send. A refusal or failure after admission is terminal for the call.
// Discovery uses only an unauthenticated hello. The mutation follows no
// redirect, and a failed or missing response never triggers another send.
func HttpPostOnceWithStrategyRaw(
	ctx context.Context,
	clientStrategy *ClientStrategy,
	requestUrl string,
	requestBody []byte,
	byJwt string,
	admit func(context.Context) error,
) ([]byte, error) {
	if ctx == nil || clientStrategy == nil || admit == nil ||
		byJwt == "" || strings.ContainsAny(byJwt, " \t") || !httpguts.ValidHeaderFieldValue(byJwt) {
		return nil, &httpPostOnceError{}
	}
	ctx = WithHttpRedirectsDisabled(ctx)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, requestUrl, nil)
	if err != nil || request.URL.Hostname() == "" || request.URL.User != nil || request.URL.Opaque != "" ||
		request.URL.Fragment != "" || request.URL.Scheme != "https" && request.URL.Scheme != "http" {
		return nil, &httpPostOnceError{}
	}
	hello, err := HelloRequestFromUrl(ctx, requestUrl, "")
	if err != nil {
		return nil, &httpPostOnceError{}
	}
	for _, prepared := range []*http.Request{request, hello} {
		prepared.Header.Set("Content-Type", "text/json")
		clientStrategy.applyExtraHeaders(prepared.Header)
		for _, header := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Idempotency-Key", "X-Idempotency-Key"} {
			prepared.Header.Del(header)
		}
	}
	request.Header.Set("Authorization", "Bearer "+byJwt)
	setClientInfoHeader(ctx, request.Header)

	// The serial evaluator makes one data attempt at a time. Discovery workers
	// never use this timer or the admission callback.
	var dialTimer *time.Timer
	attemptContext := func(ctx context.Context, remainingAttemptCount int) (context.Context, context.CancelFunc) {
		attemptCtx, timer, cancel := httpAttemptContextWithDialBudget(ctx, remainingAttemptCount)
		dialTimer = timer
		return attemptCtx, cancel
	}
	admitAttempt := func(ctx context.Context) error {
		if dialTimer != nil {
			dialTimer.Stop()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := clientStrategy.ctx.Err(); err != nil {
			return err
		}
		return admit(ctx)
	}
	result := clientStrategy.serialEvalWithAttemptContext(
		ctx,
		func(ctx context.Context, dialer *clientDialer) *evalResult {
			return clientStrategy.httpPostOnceAttempt(request.Clone(ctx), requestBody, dialer, admitAttempt)
		},
		func(ctx context.Context, dialer *clientDialer) *evalResult {
			return clientStrategy.httpPostOnceHello(hello.Clone(ctx), dialer)
		},
		attemptContext,
		clientStrategy.settings.RequestTimeout,
		nil,
		// a mutation goes out once: never a hedged copy on another route
		false,
	)
	if result == nil {
		cause := ctx.Err()
		if cause == nil {
			cause = clientStrategy.ctx.Err()
		}
		if cause == nil {
			cause = context.DeadlineExceeded
		}
		return nil, &httpPostOnceError{cause: cause}
	}
	if result.err != nil {
		return nil, result.err
	}
	return result.bodyBytes, nil
}

// Discovery spends no mutation admission and carries no account credentials.
func (self *ClientStrategy) httpPostOnceHello(hello *http.Request, dialer *clientDialer) *evalResult {
	client, pool := dialer.acquireHttpClient()
	if client == nil {
		return &evalResult{err: errClientDialerRetired}
	}
	owned := httpClientForRequest(client, hello)
	owned.Jar = nil
	info := self.dialerInfo(dialer)
	sendTime := extenderCamouflageLocalNow()
	response, err := owned.Do(hello)
	self.observeExtenderCamouflagePlatformTime(response, err, sendTime)
	self.observeEchConfigList(response, err)
	self.observeHttpResponse(hello.Context(), info, response, err)
	dialer.Update(hello.Context(), err)
	result := newEvalResultFromHttpResponse(response, err, self.settings.MaxHttpResponseBodyBytes)
	result.httpPool = pool
	if result.err != nil {
		result.err = httpPostOnceCause(result.err, errHttpPostOnceTransfer)
	}
	if read := result.materialize; read != nil {
		result.materialize = func() error {
			if err := read(); err != nil {
				return httpPostOnceCause(err, errHttpPostOnceIncomplete)
			}
			return nil
		}
	}
	return result
}

// Preparatory failures can try another route. Once the selected connection
// reaches admission, every verdict is terminal, even a response body error.
func (self *ClientStrategy) httpPostOnceAttempt(
	request *http.Request,
	requestBody []byte,
	dialer *clientDialer,
	admit func(context.Context) error,
) *evalResult {
	client, pool := dialer.acquireHttpClient()
	if client == nil {
		return &evalResult{err: errClientDialerRetired}
	}
	defer pool.release()
	ctx := request.Context()
	request.Body = io.NopCloser(bytes.NewReader(requestBody))
	request.ContentLength = int64(len(requestBody))
	defer request.Body.Close()

	result := &evalResult{}
	started := false
	guard := func(ctx context.Context) error {
		result.terminal = true
		if err := admit(ctx); err != nil {
			return err
		}
		started = true
		return nil
	}
	info := self.dialerInfo(dialer)
	var sendTime time.Time
	var response *http.Response
	var err error
	switch transport := client.Transport.(type) {
	case *http.Transport:
		if transport.Proxy != nil {
			return &evalResult{err: errHttpPostOnceTransport}
		}
		if 0 < transport.MaxConnsPerHost {
			// net/http counts only its pool's dials toward the cap, but takes
			// every connection off the count as it closes: a client connection
			// of a capped transport gives back a place that it never took, and
			// with no pooled connection open its close panics. So this one is
			// opened on a copy without the cap, over the same dials.
			transport = transport.Clone()
			transport.MaxConnsPerHost = 0
		}
		address := net.JoinHostPort(request.URL.Hostname(), request.URL.Port())
		connection, dialErr := transport.NewClientConn(ctx, request.URL.Scheme, address)
		if dialErr != nil {
			dialer.Update(ctx, dialErr)
			return &evalResult{err: httpPostOnceCause(dialErr, errHttpPostOnceTransfer)}
		}
		defer connection.Close()
		if err := connection.Reserve(); err != nil {
			return &evalResult{err: httpPostOnceCause(err, errHttpPostOnceTransfer)}
		}
		sendTime = extenderCamouflageLocalNow()
		if err = guard(ctx); err != nil {
			connection.Release()
		} else {
			response, err = connection.RoundTrip(request)
		}
	case *altQuicBoundedTransport:
		response, err = transport.roundTripWithAdmission(request, func(ctx context.Context) error {
			sendTime = extenderCamouflageLocalNow()
			return guard(ctx)
		})
	default:
		return &evalResult{err: errHttpPostOnceTransport}
	}
	if !result.terminal || started {
		dialer.Update(ctx, err)
	}
	if started {
		self.observeExtenderCamouflagePlatformTime(response, err, sendTime)
		self.observeEchConfigList(response, err)
		self.observeHttpResponse(ctx, info, response, err)
	}
	defer releaseHttpResponseBody(ctx, response)
	if err != nil {
		if !result.terminal || started {
			err = httpPostOnceCause(err, errHttpPostOnceTransfer)
		}
	} else {
		body, readErr := readHttpResponseBody(response, self.settings.MaxHttpResponseBodyBytes)
		if readErr != nil {
			err = httpPostOnceCause(readErr, errHttpPostOnceIncomplete)
		}
		if response != nil && response.StatusCode != http.StatusOK {
			status := &HttpStatusError{StatusCode: response.StatusCode, Status: http.StatusText(response.StatusCode)}
			if err == nil {
				status.Body = httpPostOnceRefusalCode(body)
				err = status
			} else {
				err = errors.Join(status, err)
			}
		} else if err == nil {
			result.bodyBytes = body
		}
	}
	if err != nil {
		result.err = &httpPostOnceError{cause: err}
	}
	return result
}
