package connect

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"testing"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"
)

// A carrier's dial through an extender that took the request and never answers
// ends as its owner's context ends, and gives its claim on the owner's carrier
// budget back then, over tcp and over quic.
//
// Root cause: the exchange after the handshake waited on its connection's
// deadline alone. A device that closed while an extender was silent kept the
// carrier's claim, and what the dial held beneath it, for the rest of
// ConnectTimeout.
func TestExtenderDialToASilentExtenderEndsWithItsContext(t *testing.T) {
	certPEM, keyPEM, err := selfSign([]string{"127.0.0.1"}, "extender-cancel", time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	for _, connectMode := range []ExtenderConnectMode{ExtenderConnectModeTcpTls, ExtenderConnectModeQuic} {
		t.Run(string(connectMode), func(t *testing.T) {
			settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(mib(20))
			budget := settings.PlatformTransportBudget
			ctx, cancel := context.WithCancel((&PlatformTransport{settings: settings}).dialContext(t.Context()))
			defer cancel()
			connectSettings := DefaultConnectSettings()
			// longer than the test waits
			connectSettings.ConnectTimeout = time.Hour
			config := &ExtenderConfig{Ip: netip.MustParseAddr("127.0.0.1")}
			config.Profile.ConnectMode = connectMode

			// the extender read the request
			requested := make(chan struct{}, 1)
			stop := make(chan struct{})
			served := make(chan struct{})
			var dial func() (net.Conn, error)
			if connectMode == ExtenderConnectModeTcpTls {
				listener, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
				if err != nil {
					t.Fatal(err)
				}
				config.Profile.Port = listener.Addr().(*net.TCPAddr).Port
				go func() {
					defer close(served)
					peer, err := listener.Accept()
					if err != nil {
						return
					}
					defer peer.Close()
					request, err := http.ReadRequest(bufio.NewReader(peer))
					if err != nil {
						return
					}
					io.Copy(io.Discard, request.Body)
					requested <- struct{}{}
					<-stop
				}()
				defer listener.Close()
				dial = func() (net.Conn, error) {
					conn, _, err := dialExtenderTcp(ctx, connectSettings, config, &tls.Config{InsecureSkipVerify: true}, nil, nil)
					return conn, err
				}
			} else {
				listener, err := quic.ListenAddr("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{http3.NextProtoH3}}, &quic.Config{})
				if err != nil {
					t.Fatal(err)
				}
				config.Profile.Port = listener.Addr().(*net.UDPAddr).Port
				server := &http3.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requested <- struct{}{}
					<-stop
				})}
				go func() {
					defer close(served)
					server.ServeListener(listener)
				}()
				defer listener.Close()
				defer server.Close()
				dial = func() (net.Conn, error) {
					conn, _, err := dialExtenderQuic(ctx, connectSettings, config, &tls.Config{InsecureSkipVerify: true}, nil, nil)
					return conn, err
				}
			}
			defer close(stop)

			dialed := make(chan error, 1)
			go func() {
				conn, err := dial()
				if conn != nil {
					conn.Close()
				}
				dialed <- err
			}()
			select {
			case <-requested:
			case err := <-dialed:
				t.Fatalf("the dial ended before the extender read its request: %v", err)
			case <-time.After(30 * time.Second):
				t.Fatal("the extender read no request")
			}
			if used := budget.Stats().UsedByteCount; used <= 0 {
				t.Fatalf("the dial claims %d of its owner's budget", used)
			}

			cancel()
			select {
			case err := <-dialed:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("the canceled dial ended with %v, want its context's end", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("CANCELED_DIAL_HELD: 5 s after its context ended the dial still claims %d", budget.Stats().UsedByteCount)
			}
			if used := budget.Stats().UsedByteCount; used != 0 {
				t.Errorf("CANCELED_DIAL_HELD: the ended dial claims %d", used)
			}
		})
	}
}

// A phase without a deadline of its own leaves the connection's as the caller
// set it, also when its context ends.
//
// Root cause: the cancel's end of the phase cleared the deadline it had moved,
// though no phase deadline was set and the connection's was the caller's.
func TestConnPhaseWithoutADeadlineLeavesTheCallersAlone(t *testing.T) {
	setCount := 0
	setDeadline := func(deadline time.Time) error {
		setCount += 1
		if deadline.IsZero() {
			t.Error("CALLER_DEADLINE_CLEARED: the phase cleared a deadline it did not set")
		}
		return nil
	}
	if err := withConnPhaseDeadline(context.Background(), setDeadline, 0, func() error { return nil }); err != nil || setCount != 0 {
		t.Errorf("the phase set the deadline %d times: %v", setCount, err)
	}
	for _, phaseErr := range []error{io.ErrUnexpectedEOF, nil} {
		ctx, cancel := context.WithCancel(context.Background())
		interrupted := make(chan struct{})
		err := withConnPhaseDeadline(ctx, func(deadline time.Time) error {
			if !deadline.IsZero() {
				close(interrupted)
			}
			return setDeadline(deadline)
		}, 0, func() error {
			cancel()
			<-interrupted
			return phaseErr
		})
		if !errors.Is(err, context.Canceled) || phaseErr != nil && !errors.Is(err, phaseErr) {
			t.Errorf("the interrupted phase's error is %v, want its own, %v, and the cancel", err, phaseErr)
		}
	}
}
