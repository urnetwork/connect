// A window's mint is one operation (api_idempotency.go) on both of the
// generator's mint paths: the public api, and a hosted device's in-process
// authority (NetworkClientCredentials). Its key covers the operation's own
// retries of an outcome it cannot know, and the window's retry of a failed
// mint, on the window's timer, is a new operation with a new key. These run the
// window's own retry loop over the production generator, in virtual time.
// Every identity here is synthetic.
package connect

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"testing"
	"testing/synctest"
	"time"
)

// A key as an operation makes one: 128 random bits, written as a UUID.
var mintIdempotencyTestKeyPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// A window whose failed mint is retried 1.5 s later: the first error backoff
// (WindowEnumerateErrorTimeout, 3 s) at its lowest jitter.
func mintIdempotencyTestWindow(t *testing.T, generator MultiClientGenerator) *multiClientWindow {
	t.Helper()
	window := outcomeEnumeratorTestWindow(t.Context(), newRecordingLogger(), generator)
	window.settings.WindowEnumerateErrorTimeout = 3 * time.Second
	window.retryJitterForTest = func(time.Duration) time.Duration { return 0 }
	return window
}

// A hosted window mints through the in-process authority. Each mint gives the
// authority a key of its own, which it records the mint under, and the
// window's retry of a failed mint carries a new one. Before the generator
// keyed the hosted mint, the authority got no key and recorded nothing.
func TestWindowRetryOfAHostedMintIsANewOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api, strategy := authObservationTestApi(t.Context(), nil, true, serialTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			t.Error("a hosted mint contacted the public api")
			return nil, errors.New("unexpected public request")
		}))
		defer api.Close()
		source, child, provider := NewId(), NewId(), NewId()
		token := generatorCredentialTestJwt(t, child)
		keys := []string{}
		settings := DefaultApiMultiClientGeneratorSettings()
		settings.ClientCredentials = &generatorCredentialFixture{
			auth: func(ctx context.Context, args *AuthNetworkClientArgs) (*AuthNetworkClientResult, error) {
				key, _ := IdempotencyKeyFromContext(ctx)
				keys = append(keys, key)
				if len(keys) == 1 {
					return nil, errors.New("synthetic hosted mint failure")
				}
				return &AuthNetworkClientResult{ByClientJwt: token}, nil
			},
			remove: func(ctx context.Context, args *RemoveNetworkClientArgs) (*RemoveNetworkClientResult, error) {
				return &RemoveNetworkClientResult{}, nil
			},
		}
		generator := NewApiMultiClientGenerator(t.Context(), []*ProviderSpec{{ClientId: &provider}}, strategy, nil,
			"https://api.credentials.example", "synthetic-parent-token", "wss://platform.credentials.example",
			"synthetic probe", "synthetic", "test", &source, DefaultClientSettings, settings)
		defer generator.CloseAndWait(t.Context())
		window := mintIdempotencyTestWindow(t, generator)

		started := time.Now()
		args, err := window.fixedClientArgs(t.Context(), RequireMultiHopId(provider))
		if err != nil || args == nil || args.ClientId != child {
			t.Fatalf("the window's retry of the hosted mint did not mint: %v", err)
		}
		if elapsed := time.Since(started); elapsed != 1500*time.Millisecond {
			t.Fatalf("the retry came %s after the first mint, want the window's 1.5 s backoff", elapsed)
		}
		if len(keys) != 2 || !mintIdempotencyTestKeyPattern.MatchString(keys[0]) || !mintIdempotencyTestKeyPattern.MatchString(keys[1]) || keys[1] == keys[0] {
			t.Fatalf("keys %q: want a key for each mint, and a new one for the window's retry", keys)
		}
	})
}

// A window mints through the public api. A mint whose request met another copy
// in progress, an outcome it cannot know, is retried inside the call with its
// key; a mint the server failed (a 500, which the record does not keep) ends
// its call, and the window's retry of it is a new operation with a new key, as
// every timer-driven re-mint is.
func TestWindowRetryOfAnHttpMintIsANewOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		child, provider := NewId(), NewId()
		token := generatorCredentialTestJwt(t, child)
		keys := []string{}
		api, strategy := authObservationTestApi(t.Context(), nil, true, serialTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			if request.Method != http.MethodPost || request.URL.Path != "/network/auth-client" {
				return authObservationTestResponse(request, http.StatusNotFound, ""), nil
			}
			authObservationTestWrote(request)
			keys = append(keys, request.Header.Get(UrIdempotencyKeyHeader))
			switch len(keys) {
			case 1:
				return authObservationTestResponse(request, http.StatusConflict, `{"error":"synthetic","code":"idempotency_in_progress"}`), nil
			case 2:
				return authObservationTestResponse(request, http.StatusInternalServerError, "synthetic server failure"), nil
			}
			return authObservationTestResponse(request, http.StatusOK, `{"by_client_jwt":"`+token+`"}`), nil
		}))
		defer api.Close()
		generator := NewApiMultiClientGenerator(t.Context(), []*ProviderSpec{{ClientId: &provider}}, strategy, nil,
			"https://api.auth.example", "synthetic-parent-token", "wss://platform.auth.example",
			"synthetic probe", "synthetic", "test", nil, DefaultClientSettings, DefaultApiMultiClientGeneratorSettings())
		defer generator.CloseAndWait(t.Context())
		window := mintIdempotencyTestWindow(t, generator)

		started := time.Now()
		args, err := window.fixedClientArgs(t.Context(), RequireMultiHopId(provider))
		if err != nil || args == nil || args.ClientId != child {
			t.Fatalf("the window's retry of the mint did not mint: %v", err)
		}
		// the operation's retry after 1 s, then the window's after 1.5 s
		if elapsed := time.Since(started); elapsed != 2500*time.Millisecond {
			t.Fatalf("the mint took %s, want the operation's 1 s retry and the window's 1.5 s backoff", elapsed)
		}
		if len(keys) != 3 || !mintIdempotencyTestKeyPattern.MatchString(keys[0]) || keys[1] != keys[0] || !mintIdempotencyTestKeyPattern.MatchString(keys[2]) || keys[2] == keys[0] {
			t.Fatalf("keys %q: want the operation's retry to repeat its key, and the window's retry to carry a new one", keys)
		}
	})
}
