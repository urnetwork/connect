package connect

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A streamed POST (httpPostStreamRaw: the sdk's log upload) sent for an
// operation carries the operation's idempotency key, as the strategy's POST
// does: every path a keyed request takes carries its key. Before, the stream
// sent none, and a route that deduplicates by key ran the operation's retry
// again.
func TestHttpPostStreamCarriesTheOperationsIdempotencyKey(t *testing.T) {
	keys := make(chan string, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys <- r.Header.Get(UrIdempotencyKeyHeader)
		w.Write([]byte("{}"))
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	settings := DefaultConnectSettings()
	settings.TlsConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	settings.DialContextSettings = &DialContextSettings{
		DialContext: (&net.Dialer{}).DialContext,
	}
	// the operation the app started; each of its requests streams the body
	operation := NewIdempotentOperation(DefaultIdempotentOperationSettings())
	post := operation.HttpPostRaw(func(ctx context.Context, requestUrl string, requestBodyBytes []byte, byJwt string) ([]byte, error) {
		return httpPostStreamRaw(ctx, settings, requestUrl, bytes.NewReader(requestBodyBytes), byJwt)
	})

	if _, err := post(t.Context(), server.URL+"/log/upload", []byte("synthetic log zip"), ""); err != nil {
		t.Fatal(err)
	}
	if sent := <-keys; sent != operation.Key() {
		t.Fatalf("the streamed POST of an operation carried key %q, want the operation's %q", sent, operation.Key())
	}
}
