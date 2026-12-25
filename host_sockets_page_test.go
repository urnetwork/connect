//go:build js && sidecar_page

package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// In ur.io's page each path that begins with a socket of its own says so at once, and closes what it was given.
func TestPageDialsNoSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	near, far := net.Pipe()
	defer far.Close()
	settings := DefaultClientStrategySettings()
	for _, dial := range []struct {
		name string
		run  func() error
	}{
		{name: "the Chrome hello", run: func() error {
			_, err := (&clientTlsHandshaker{chrome: true}).handshake(ctx, near, &tls.Config{ServerName: "page.example"})
			return err
		}},
		{name: "an extender", run: func() error {
			_, _, err := dialExtenderStream(ctx, &settings.ConnectSettings, &ExtenderConfig{}, &ExtenderDial{}, &tls.Config{})
			return err
		}},
		{name: "vless", run: func() error {
			_, err := newVlessDialContext(&settings.ConnectSettings, &VlessConfig{})(ctx, "tcp", "192.0.2.1:443")
			return err
		}},
		{name: "http/3", run: func() error {
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://page.example/", nil)
			if err != nil {
				return err
			}
			_, err = newAltHttpClient(nil, settings, false).Do(request)
			return err
		}},
	} {
		if err := dial.run(); !errors.Is(err, errHostOpensNoSockets) {
			t.Errorf("%s: %v", dial.name, err)
		}
	}
	if _, err := far.Write([]byte{0}); err == nil {
		t.Error("the connection of the hello that wasn't sent is still open")
	}
}

// The local nat of a page takes no packet and ends with its context.
func TestPageLocalNatTakesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	nat := NewLocalUserNat(ctx, "page", DefaultLocalUserNatSettings())
	if nat.SendPacket(TransferPath{}, protocol.ProvideMode_Public, []byte{0x45}, 0) {
		t.Error("a packet was taken")
	}
	closeCtx, closeCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer closeCancel()
	if err := nat.CloseAndWait(closeCtx); err != nil {
		t.Error(err)
	}
}
