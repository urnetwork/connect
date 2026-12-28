package connect

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// The response header in which an api server says that it runs a request once
// for each idempotency key, whatever number of copies arrive (the server's
// router/idempotency.go), and the value that says so.
const (
	UrIdempotencyHeader      = "X-UR-Idempotency"
	urIdempotencyHeaderValue = "1"
)

// Which api servers say in their answers that they run a request once for each
// idempotency key (UrIdempotencyHeader). The silent-route hedge copies a keyed
// POST only to a server that said so (net_http_silent_route.go). A server of
// another operator, or of an older release, that ignores the key says nothing,
// and gets no copy.
//
// The last answer stands: an answer without the header ends what an earlier
// one said, as when a server is rolled back or its records cannot be named.
// Each server speaks for itself alone, by scheme, host and port. Only an
// answer whose tls chain verified counts, so nobody on the path can have a
// request copied to a server that would run it twice.
//
// The zero value knows no server. Safe for concurrent use.
type idempotentApiServers struct {
	stateLock sync.Mutex
	origins   map[string]bool
}

// The server of a url, by scheme, host and port as the url names them.
func apiServerOrigin(requestUrl *url.URL) string {
	return strings.ToLower(requestUrl.Scheme + "://" + requestUrl.Host)
}

// Takes what one answer says of its server.
func (self *idempotentApiServers) observe(response *http.Response) {
	if response == nil || response.Request == nil || response.Request.URL == nil {
		return
	}
	if response.TLS == nil || len(response.TLS.VerifiedChains) == 0 {
		return
	}
	// the server that answered, after any redirect
	origin := apiServerOrigin(response.Request.URL)
	stated := response.Header.Get(UrIdempotencyHeader) == urIdempotencyHeaderValue
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !stated {
		delete(self.origins, origin)
		return
	}
	if self.origins == nil {
		self.origins = map[string]bool{}
	}
	self.origins[origin] = true
}

// Whether the last answer of the request's server said that it runs a request
// once for each idempotency key.
func (self *idempotentApiServers) stated(request *http.Request) bool {
	if request.URL == nil {
		return false
	}
	origin := apiServerOrigin(request.URL)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.origins[origin]
}

// Takes what one attempt's answer says of its server. A failed attempt says
// nothing.
func (self *ClientStrategy) observeIdempotentApiServer(response *http.Response, err error) {
	if err != nil {
		return
	}
	self.idempotentApiServers.observe(response)
}
