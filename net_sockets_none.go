package connect

import (
	"errors"
	"net/http"
)

// What a dial answers in a program that opens no socket (hostOpensSockets).
var errHostOpensNoSockets = errors.New("this program opens no sockets")

// The transport of an http client that would dial in such a program.
type hostWithoutSocketsTransport struct{}

func (self hostWithoutSocketsTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		request.Body.Close()
	}
	return nil, errHostOpensNoSockets
}
