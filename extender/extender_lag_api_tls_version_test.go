package extender

// The measurement api takes TLS 1.3 only (extender_lag_api.go): a client that
// speaks nothing newer than TLS 1.2 is refused with a protocol_version alert,
// on the real accept path, while the server's probe, which offers TLS 1.3,
// still gets its answer.

import (
	"crypto/tls"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A TLS 1.2 client of the measurement name is refused for its version; the
// probe still reads the session route's 400. Before the change the TLS 1.2
// client was served.
func TestLagApiTakesTls13Only(t *testing.T) {
	fixture := newLagApiFixture(t, nil)
	fixture.server.measurementZone = "extender.example"
	address := fixture.serveExtender(nil)

	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", address, &tls.Config{
		ServerName: testLagName,
		RootCAs:    fixture.rootCas,
		NextProtos: []string{"http/1.1"},
		MaxVersion: tls.VersionTLS12,
	})
	if err == nil {
		version := conn.ConnectionState().Version
		conn.Close()
		t.Fatalf("a TLS 1.2 client negotiated %#x", version)
	}
	if !strings.Contains(err.Error(), "protocol version") {
		t.Fatalf("a TLS 1.2 client was refused with %v, want a protocol_version alert", err)
	}

	answer, err := testLagProbe(fixture, address, testLagName, testLagOrigin)
	if err != nil {
		t.Fatal(err)
	}
	if answer.status != http.StatusBadRequest {
		t.Fatalf("the probe read %d, want 400", answer.status)
	}
}
