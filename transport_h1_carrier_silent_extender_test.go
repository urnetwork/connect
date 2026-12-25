package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	quic "github.com/urnetwork/quic-go"
	"github.com/urnetwork/quic-go/http3"

	"github.com/urnetwork/connect/protocol"
)

// Auto transports, h1 first and h3 where h1 does not connect, on a network that
// blocks tcp to the platform and lets h3 through, with one extender over quic.
// The budget is that of a device's memory target, and is too small for every
// transport to hold an h1 claim, an h3 claim and an extender carrier at once.
//
// Two things have to hold with one build:
//   - an extender that never answers costs no transport its h3 connection;
//   - an extender that works connects as many transports as h1 claims with their
//     carriers fit in the budget.
//
// It runs against real sockets and timers, one minute for all cases in parallel,
// and logs the connected transports of each second. The least means are half a
// transport under the measured ones, since a slow host connects later.
func TestAutoTransportsOverH3BesideAnExtenderThatIsSilentOrWorks(t *testing.T) {
	for _, c := range []struct {
		target ByteCount
		count  int
		works  bool
		// the least mean of connected transports from second 10 on; 0 only logs
		leastMean float64
		// no h3 lease may be revoked: every transport's h1 and h3 claims fit
		keepsLeases bool
	}{
		{target: mib(32), count: 5, leastMean: 4.5, keepsLeases: true},
		{target: mib(32), count: 8, leastMean: 2.5},
		{target: mib(32), count: 12},
		{target: mib(64), count: 16, leastMean: 1.5},
		{target: mib(32), count: 8, works: true, leastMean: 3.5},
		{target: mib(32), count: 12, works: true, leastMean: 3.5},
		{target: mib(64), count: 20, works: true, leastMean: 5.5},
	} {
		extender := "silent"
		if c.works {
			extender = "works"
		}
		t.Run(fmt.Sprintf("%dMiB/%d/%s", c.target/mib(1), c.count, extender), func(t *testing.T) {
			t.Parallel()
			fixture := newSilentExtenderFixture(t, c.target, c.works)
			transports := fixture.newAutoTransports(t, c.count)

			const seconds = 50
			const settleSeconds = 10
			samples := []string{}
			sum := 0
			for i := range seconds {
				time.Sleep(time.Second)
				connected := 0
				for _, transport := range transports {
					if transport.IsConnected() {
						connected += 1
					}
				}
				samples = append(samples, strconv.Itoa(connected))
				if settleSeconds <= i {
					sum += connected
				}
			}
			mean := float64(sum) / float64(seconds-settleSeconds)
			stats := fixture.settings.PlatformTransportBudget.Stats()
			t.Logf(
				"mean %.1f of %d connected, %d h3 leases revoked, %d of %d bytes used; each second: %s",
				mean, c.count, stats.PreemptedH3Count, stats.UsedByteCount, stats.TotalByteCount, strings.Join(samples, " "),
			)
			if mean < c.leastMean {
				t.Errorf("mean %.1f of %d transports connected, want at least %.1f", mean, c.count, c.leastMean)
			}
			if c.keepsLeases && stats.PreemptedH3Count != 0 {
				t.Errorf("%d h3 leases were revoked, want none", stats.PreemptedH3Count)
			}
		})
	}
}

type silentExtenderFixture struct {
	settings    *PlatformTransportSettings
	strategy    *ClientStrategy
	platformUrl string
}

func newSilentExtenderFixture(t *testing.T, target ByteCount, works bool) *silentExtenderFixture {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	h1Platform := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(func() {
		h1Platform.CloseClientConnections()
		h1Platform.Close()
	})
	h1PlatformAddr := h1Platform.Listener.Addr().String()
	h3Platform := newTestingH3Platform(t, 4)
	go func() {
		for {
			select {
			case <-h3Platform.remotes:
			case <-t.Context().Done():
				return
			}
		}
	}()

	// the silent extender is a socket that nothing reads
	packetConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { packetConn.Close() })
	if works {
		extender := &http3.Server{
			TLSConfig: http3.ConfigureTLSConfig(&tls.Config{Certificates: []tls.Certificate{closingCarrierTestCertificate(t)}}),
			Handler:   http.HandlerFunc(silentExtenderTestRelay),
		}
		go extender.Serve(packetConn)
		t.Cleanup(func() { extender.Close() })
	}

	settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(target)
	ApplyMobilePlatformTransportMemoryPolicy(settings, target)
	settings.PlatformTransportBudget = NewMobilePlatformTransportBudgetForMemoryTarget(target)
	settings.EnableH1Plus = false
	settings.Log = NewNoopLogger()
	settings.ModePreferences = map[TransportMode]int{TransportModeH1: 1, TransportModeH3: 2}
	settings.H3Port = h3Platform.port
	settings.FramerSettings = h3Platform.framerSets
	settings.QuicTlsConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{h3Platform.nextProto}}

	strategySettings := DefaultClientStrategySettings()
	strategySettings.EnableNormal = true
	strategySettings.EnableResilient = false
	strategySettings.ExtenderConfigs = []*ExtenderConfig{{
		Profile: ExtenderProfile{ConnectMode: ExtenderConnectModeQuic, Port: packetConn.LocalAddr().(*net.UDPAddr).Port},
		Ip:      netip.MustParseAddr("127.0.0.1"),
	}}
	strategySettings.ConnectSettings.TlsConfig = &tls.Config{InsecureSkipVerify: true}
	strategySettings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			if addr == h1PlatformAddr {
				return nil, errors.New("tcp to the platform is blocked on this network")
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	strategy := NewClientStrategy(t.Context(), strategySettings)
	t.Cleanup(strategy.Close)
	return &silentExtenderFixture{
		settings:    settings,
		strategy:    strategy,
		platformUrl: "wss://" + h1PlatformAddr,
	}
}

func (self *silentExtenderFixture) newAutoTransports(t *testing.T, count int) (transports []*PlatformTransport) {
	t.Helper()
	for i := range count {
		transport := NewPlatformTransportWithTargetMode(
			t.Context(),
			self.strategy,
			NewRouteManager(t.Context(), strconv.Itoa(i)),
			self.platformUrl,
			&ClientAuth{ByJwt: "testing", InstanceId: NewId(), AppVersion: "testing"},
			TransportModeAuto,
			self.settings,
		)
		t.Cleanup(transport.Close)
		transports = append(transports, transport)
	}
	return
}

// Serves one carrier's request, and relays the stream that follows it to the
// destination its header names.
func silentExtenderTestRelay(w http.ResponseWriter, r *http.Request) {
	headerBytes := make([]byte, r.ContentLength)
	if _, err := io.ReadFull(r.Body, headerBytes); err != nil {
		return
	}
	header := &protocol.ExtenderHeader{}
	if err := ProtoUnmarshal(headerBytes, header); err != nil {
		return
	}
	destination, err := net.DialTimeout("tcp", net.JoinHostPort(header.DestinationHost, strconv.Itoa(int(header.DestinationPort))), 5*time.Second)
	if err != nil {
		return
	}
	defer destination.Close()
	frameBytes, err := ExtenderResponseFrame(DefaultExtenderFormatSettings(), &protocol.ExtenderResponse{})
	if err != nil {
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write(frameBytes)
	stream := w.(http3.HTTPStreamer).HTTPStream()
	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(destination, stream)
		destination.Close()
	}()
	io.Copy(stream, destination)
	stream.CancelRead(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
	stream.Close()
	<-done
}
