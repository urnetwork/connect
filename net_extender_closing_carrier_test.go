package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	quic "github.com/urnetwork/quic-go"
	"github.com/urnetwork/quic-go/http3"
	"github.com/urnetwork/quic-go/testutils/simnet"

	"github.com/urnetwork/connect/protocol"
)

// An extender on an in-memory network, for the bubble of a synctest. It answers
// each request and reads the rest of the stream.
type closingCarrierTestNetwork struct {
	simnet.PerfectRouter
	// the path carries packets until it goes silent
	silent atomic.Bool
	conn   *closingCarrierTestConn
}

// The carrier's socket, which closes as the carrier goes.
type closingCarrierTestConn struct {
	*simnet.SimConn
	closed atomic.Bool
}

func (self *closingCarrierTestConn) Close() error {
	self.closed.Store(true)
	return self.SimConn.Close()
}

func (self *closingCarrierTestNetwork) SendPacket(p simnet.Packet) error {
	if self.silent.Load() {
		return nil
	}
	return self.PerfectRouter.SendPacket(p)
}

func closingCarrierTestCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	certPEM, keyPEM, err := selfSign([]string{"192.0.2.2"}, "closing-carrier", time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// Runs the extender. The caller defers stop, which lets a carrier that still
// closes go first.
func startClosingCarrierTestNetwork(t *testing.T, cert tls.Certificate) (network *closingCarrierTestNetwork, stop func()) {
	t.Helper()
	network = &closingCarrierTestNetwork{}
	links := &simnet.Simnet{Router: network}
	link := simnet.NodeBiDiLinkSettings{Latency: 10 * time.Millisecond}
	// the router's addresses are bytes, and the dial's have 4
	network.conn = &closingCarrierTestConn{SimConn: links.NewEndpoint(net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.0.2.1:9001")), link)}
	serverConn := links.NewEndpoint(net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.0.2.2:443")), link)
	if err := links.Start(); err != nil {
		t.Fatal(err)
	}
	listener, err := quic.Listen(serverConn, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{http3.NextProtoH3}}, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	server := &http3.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		frame, err := ExtenderResponseFrame(DefaultExtenderFormatSettings(), &protocol.ExtenderResponse{})
		if err != nil {
			t.Error(err)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write(frame)
		w.(http.Flusher).Flush()
		io.Copy(io.Discard, r.Body)
	})}
	served := make(chan struct{})
	go func() {
		defer close(served)
		server.ServeListener(listener)
	}()
	return network, func() {
		time.Sleep(extenderCarrierFinishTimeout + 2*extenderCarrierSendTimeout)
		listener.Close()
		server.Close()
		serverConn.Close()
		<-served
		links.Close()
	}
}

// Dials the one carrier of the network.
func (self *closingCarrierTestNetwork) dial(t *testing.T, ctx context.Context) net.Conn {
	t.Helper()
	connectSettings := DefaultConnectSettings()
	connectSettings.DialContextSettings = &DialContextSettings{
		PacketConnFactory: func(context.Context) (net.PacketConn, error) {
			return self.conn, nil
		},
	}
	config := &ExtenderConfig{Ip: netip.MustParseAddr("192.0.2.2")}
	config.Profile.ConnectMode = ExtenderConnectModeQuic
	config.Profile.Port = 443
	conn, _, err := dialExtenderQuic(ctx, connectSettings, config, &tls.Config{InsecureSkipVerify: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// The carrier of a closed connection lives on for up to 5 s, and keeps nothing of
// the client whose connection it carried: what its dial's context had, the
// transport's settings and the client's route manager, is collected while the
// carrier still closes on a path gone silent. On virtual time.
//
// Root cause: quic-go keeps the values of the dial's context for as long as the
// connection lives, and the connection's hook for refused packets had the
// client's send room.
func TestClosingCarrierKeepsNothingOfItsClient(t *testing.T) {
	cert := closingCarrierTestCertificate(t)
	// the process-wide message pool worker must not start inside the bubble
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		network, stop := startClosingCarrierTestNetwork(t, cert)
		defer stop()
		settings, routeManager := func() (weak.Pointer[PlatformTransportSettings], weak.Pointer[RouteManager]) {
			settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(mib(20))
			routeManager := &RouteManager{}
			ctx := withCarrierSendRoom(t.Context(), newCarrierSendRoom(routeManager))
			ctx, cancel := context.WithCancel((&PlatformTransport{settings: settings}).dialContext(ctx))
			defer cancel()
			conn := network.dial(t, ctx)
			network.silent.Store(true)
			conn.Close()
			return weak.Make(settings), weak.Make(routeManager)
		}()
		time.Sleep(extenderCarrierFinishTimeout - time.Second)
		synctest.Wait()
		runtime.GC()
		runtime.GC()
		if network.conn.closed.Load() {
			t.Fatal("the carrier went before its time, and the test shows nothing")
		}
		if settings.Value() != nil {
			t.Error("CLOSED_DEVICE_HELD: the closing carrier keeps the settings of the transport that dialed it")
		}
		if routeManager.Value() != nil {
			t.Error("CLOSED_CLIENT_HELD: the closing carrier keeps the route manager of the client it carried")
		}
	})
}

// A phone gives up a connection attempt over an extender, and can start the next one at
// once: a read of the attempt that comes just after its close ends at once, as the one
// that the close interrupts does. On virtual time.
//
// Root cause: a read after the close waited until the close was through.
func TestAnAttemptOverAnExtenderThatIsGivenUpEndsAtOnce(t *testing.T) {
	cert := closingCarrierTestCertificate(t)
	// the process-wide message pool worker must not start inside the bubble
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		network, stop := startClosingCarrierTestNetwork(t, cert)
		defer stop()
		conn := network.dial(t, t.Context()).(*streamConn)
		network.silent.Store(true)
		interrupted := make(chan error, 1)
		go func() {
			_, err := conn.Read(make([]byte, 1))
			interrupted <- err
		}()
		synctest.Wait()

		startTime := time.Now()
		conn.Close()
		if err := <-interrupted; !errors.Is(err, net.ErrClosed) {
			t.Errorf("the read that the close interrupted ended with %v, want a closed connection", err)
		}
		// the close goes on in the background
		synctest.Wait()
		if network.conn.closed.Load() {
			t.Fatal("the carrier went before its time, and the test shows nothing")
		}
		if !conn.readLock.TryLock() {
			t.Fatal("a read after the close waits until the close is through")
		}
		conn.readLock.Unlock()
		if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
			t.Errorf("the read after the close ended with %v, want a closed connection", err)
		}
		if duration := time.Since(startTime); duration != 0 {
			t.Errorf("the attempt ended %s after it was given up, want at once", duration)
		}
	})
}

// The hook that a carrier's QUIC connection calls for each packet the system had
// no room for reports to the send room until its release, and never after. A dial
// that is no platform carrier's has none.
func TestReleasedCarrierSendRoomHookReportsNothing(t *testing.T) {
	sendRoom := newCarrierSendRoom(&RouteManager{})
	hook, release := releasableCarrierSendRoomHook(withCarrierSendRoom(t.Context(), sendRoom))
	hook()
	if sendRoom.refusedTime.Load() == 0 {
		t.Error("the hook of an open carrier does not report a refused packet")
	}
	sendRoom.refusedTime.Store(0)
	release()
	hook()
	if sendRoom.refusedTime.Load() != 0 {
		t.Error("the hook of a closed carrier reports a refused packet")
	}
	hook, release = releasableCarrierSendRoomHook(t.Context())
	if hook != nil {
		t.Error("a dial with no send room has a hook")
	}
	release()
}
