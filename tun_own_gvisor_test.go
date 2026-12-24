package connect

import (
	"context"
	"io"
	"net"
	"reflect"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
)

// Our own builds run the tun on our gvisor (../gvisor), which can do two things
// the public one cannot: pace a connection's new writes, and limit one
// connection's retry wait. connect works without either, since a module that
// requires a published connect gets the public gvisor. So when a gvisor update or
// a lost replace line takes one away, everything still builds and connects, only
// slower. These tests are what notices.

// Dials a listener on the same tun, with the mark of a framed carrier's dial or
// without, and passes one byte each way, so that the round trip is measured.
func dialOwnGvisorTun(t *testing.T, framed bool) (*Tun, *TunTcpConn) {
	t.Helper()
	settings := DefaultTunSettings()
	settings.DialRace = 1
	tun, err := CreateTun(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tun.Close() })
	listener, err := tun.ListenTCP(&net.TCPAddr{IP: tunTestLocalAddress(t, tun, 4).AsSlice()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.Copy(conn, conn)
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	address := listener.Addr().String()
	if framed {
		ctx = context.WithValue(ctx, h1FramedTcpDialKey{}, address)
	}
	conn, err := tun.DialContext(ctx, "tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	return tun, conn.(*TunTcpConn)
}

// A framed carrier's connection paces its new writes, and no other does. The
// pacer is read from the endpoint itself, since a call that does nothing would
// look the same from outside.
func TestFramedTunDialIsPaced(t *testing.T) {
	for _, framed := range []bool{true, false} {
		_, conn := dialOwnGvisorTun(t, framed)
		if _, ok := conn.endpoint.(carrierPacingEndpoint); !ok {
			t.Fatalf("the gvisor of this build (%T) cannot pace a connection: is the replace line for ../gvisor in go.mod, and does it still have EnableCarrierPacing?", conn.endpoint)
		}
		pacer := reflect.ValueOf(conn.endpoint).Elem().FieldByName("newDataPacer")
		if !pacer.IsValid() {
			t.Fatal("our gvisor keeps the pacer elsewhere now: read it from there")
		}
		if paced := !pacer.IsNil(); paced != framed {
			t.Errorf("framed %t: paced %t", framed, paced)
		}
	}
}

// While a connection exchanges the HTTP upgrade its retry wait is limited, and
// afterwards it has the stack's own limit again.
func TestH1UpgradeLimitsTheTunRetryWait(t *testing.T) {
	tun, conn := dialOwnGvisorTun(t, true)
	maxRto := func() time.Duration {
		var option tcpip.TCPMaxRTOOption
		if tcpipErr := conn.endpoint.GetSockOpt(&option); tcpipErr != nil {
			t.Fatalf("the gvisor of this build has no retry limit of one connection: %s", tcpipErr)
		}
		return time.Duration(option)
	}
	stackMaxRto := tun.settings.TcpMaxRto
	if got := maxRto(); got != stackMaxRto {
		t.Fatalf("the connection starts with a limit of %s, want the stack's %s", got, stackMaxRto)
	}
	restore := limitH1UpgradeBackoff(conn)
	if got := maxRto(); got <= 0 || stackMaxRto <= got {
		t.Errorf("during the upgrade the limit is %s, want less than the stack's %s", got, stackMaxRto)
	}
	restore()
	if got := maxRto(); got != stackMaxRto {
		t.Errorf("after the upgrade the limit is %s, want the stack's %s", got, stackMaxRto)
	}
}
