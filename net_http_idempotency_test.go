package connect

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/url"
	"testing"
)

// An answer of the server at requestUrl over a tls chain that verified, with
// the header value, or without the header for "".
func idempotentApiServerTestAnswer(requestUrl string, value string) *http.Response {
	parsedUrl, err := url.Parse(requestUrl)
	if err != nil {
		panic(err)
	}
	response := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		TLS:        &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{}}},
		Request:    &http.Request{Method: http.MethodGet, URL: parsedUrl},
	}
	if value != "" {
		response.Header.Set("X-UR-Idempotency", value)
	}
	return response
}

// A server is known to run each key once from its last verified answer that
// says so until one that does not, and never from another server's answer.
func TestIdempotentApiServersKeepWhatEachServerLastSaid(t *testing.T) {
	unverified := func(response *http.Response) *http.Response {
		response.TLS = &tls.ConnectionState{}
		return response
	}
	plain := func(response *http.Response) *http.Response {
		response.TLS = nil
		return response
	}
	const api = "https://api.example/network/auth-client"
	for _, c := range []struct {
		name    string
		answers []*http.Response
		stated  bool
	}{
		{name: "no answer yet"},
		{name: "said so", answers: []*http.Response{idempotentApiServerTestAnswer("https://api.example/hello", "1")}, stated: true},
		{name: "said so in another case of the name", answers: []*http.Response{idempotentApiServerTestAnswer("https://API.Example/hello", "1")}, stated: true},
		{name: "says nothing", answers: []*http.Response{idempotentApiServerTestAnswer("https://api.example/hello", "")}},
		{name: "says another value", answers: []*http.Response{idempotentApiServerTestAnswer("https://api.example/hello", "0")}},
		{name: "stopped saying so", answers: []*http.Response{
			idempotentApiServerTestAnswer("https://api.example/hello", "1"),
			idempotentApiServerTestAnswer("https://api.example/hello", ""),
		}},
		{name: "says so again", answers: []*http.Response{
			idempotentApiServerTestAnswer("https://api.example/hello", "1"),
			idempotentApiServerTestAnswer("https://api.example/hello", ""),
			idempotentApiServerTestAnswer("https://api.example/hello", "1"),
		}, stated: true},
		{name: "another host said so", answers: []*http.Response{idempotentApiServerTestAnswer("https://other.example/hello", "1")}},
		{name: "another port said so", answers: []*http.Response{idempotentApiServerTestAnswer("https://api.example:8443/hello", "1")}},
		{name: "another host says nothing", answers: []*http.Response{
			idempotentApiServerTestAnswer("https://api.example/hello", "1"),
			idempotentApiServerTestAnswer("https://other.example/hello", ""),
		}, stated: true},
		{name: "a chain that did not verify", answers: []*http.Response{unverified(idempotentApiServerTestAnswer("https://api.example/hello", "1"))}},
		{name: "a chain that did not verify says nothing", answers: []*http.Response{
			idempotentApiServerTestAnswer("https://api.example/hello", "1"),
			unverified(idempotentApiServerTestAnswer("https://api.example/hello", "")),
		}, stated: true},
		{name: "no tls", answers: []*http.Response{plain(idempotentApiServerTestAnswer("http://api.example/hello", "1"))}},
		{name: "no answer at all", answers: []*http.Response{nil, {}}},
	} {
		servers := &idempotentApiServers{}
		for _, answer := range c.answers {
			servers.observe(answer)
		}
		request, err := http.NewRequest(http.MethodPost, api, nil)
		if err != nil {
			t.Fatal(err)
		}
		if stated := servers.stated(request); stated != c.stated {
			t.Errorf("%s: stated=%t, want %t", c.name, stated, c.stated)
		}
	}
	if (&idempotentApiServers{}).stated(&http.Request{Method: http.MethodPost}) {
		t.Error("a request without a url has a server that said so")
	}
}

// A failed attempt says nothing of its server.
func TestIdempotentApiServerFailedAttemptSaysNothing(t *testing.T) {
	strategy := newGetHedgeTestStrategy(t.Context(), silentRouteTestSettings())
	strategy.observeIdempotentApiServer(idempotentApiServerTestAnswer("https://api.example/hello", "1"), nil)
	strategy.observeIdempotentApiServer(nil, http.ErrHandlerTimeout)
	request, err := http.NewRequest(http.MethodPost, "https://api.example/subscription/redeem-balance-code", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strategy.idempotentApiServers.stated(request) {
		t.Error("a failed attempt ended what the server said")
	}
}
