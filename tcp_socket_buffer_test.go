//go:build unix || windows

package connect

import (
	"context"
	"net"
	"syscall"
	"testing"
)

// A size the system refuses is left out: neither the dial's control nor a
// connected socket reports it, so it never ends a connection.
func TestARefusedTcpSocketBufferKeepsTheConnection(t *testing.T) {
	settings := TcpSocketBufferSettings{UnsentByteCount: 1, SendByteCount: 1, ReceiveByteCount: 1}
	ctx := withTcpSocketBuffer(t.Context(), settings)
	control := DefaultConnectSettings().NetDialer().ControlContext
	// each option call on this descriptor fails
	if err := control(ctx, "tcp4", "127.0.0.1:9", &providerEgressInvalidFdRawConn{}); err != nil {
		t.Fatalf("a refused size failed the dial: %v", err)
	}
	// a socket that is gone
	if err := control(ctx, "tcp4", "127.0.0.1:9", &testingClosedRawConn{}); err != nil {
		t.Fatalf("a socket without a descriptor failed the dial: %v", err)
	}
	conn, peerConn := net.Pipe()
	defer peerConn.Close()
	defer conn.Close()
	settings.Apply(conn)
	settings.Apply(nil)
}

type testingClosedRawConn struct{}

func (self *testingClosedRawConn) Control(func(uintptr)) error    { return syscall.EINVAL }
func (self *testingClosedRawConn) Read(func(uintptr) bool) error  { return syscall.EINVAL }
func (self *testingClosedRawConn) Write(func(uintptr) bool) error { return syscall.EINVAL }

// A dialer keeps the refusals of the controls it had, and leaves a datagram
// socket as it is.
func TestTcpSocketBufferKeepsTheDialersOwnControl(t *testing.T) {
	connectSettings := DefaultConnectSettings()
	refusal := syscall.EACCES
	connectSettings.DialControl = func(string, string, syscall.RawConn) error { return refusal }
	ctx := withTcpSocketBuffer(t.Context(), TcpSocketBufferSettings{UnsentByteCount: 1})
	raw := &testingCountingRawConn{}
	if err := connectSettings.NetDialer().ControlContext(ctx, "tcp4", "127.0.0.1:9", raw); err != refusal {
		t.Fatalf("control = %v, want the dialer's own refusal", err)
	}
	connectSettings.DialControl = nil
	if err := connectSettings.NetDialer().ControlContext(ctx, "udp4", "127.0.0.1:9", raw); err != nil {
		t.Fatal(err)
	}
	if raw.controls != 0 {
		t.Fatalf("a refused dial or a datagram socket was set %d times", raw.controls)
	}
	if err := connectSettings.NetDialer().ControlContext(ctx, "tcp4", "127.0.0.1:9", raw); err != nil {
		t.Fatal(err)
	}
	if raw.controls != 1 {
		t.Fatalf("a TCP socket was set %d times, want once", raw.controls)
	}
}

type testingCountingRawConn struct {
	providerEgressInvalidFdRawConn
	controls int
}

func (self *testingCountingRawConn) Control(fn func(uintptr)) error {
	self.controls += 1
	return self.providerEgressInvalidFdRawConn.Control(fn)
}

// The lookups a transport's dial waits for open sockets of their own, which do
// not take the transport's sizes.
func TestALookupOfATransportsDialKeepsTheSystemTcpSocketBuffers(t *testing.T) {
	lifecycle := newDohCacheLifecycle(0)
	defer lifecycle.shutdown()
	ctx := withTcpSocketBuffer(t.Context(), TcpSocketBufferSettings{UnsentByteCount: 1})
	seen := 0
	dial := func(ctx context.Context, network string, address string) (net.Conn, error) {
		seen += 1
		if settings := tcpSocketBufferFromContext(ctx); settings.enabled() {
			t.Errorf("a lookup's dial carries %+v", settings)
		}
		return nil, syscall.ECONNREFUSED
	}
	for _, lookupDial := range []DialContextFunction{lifecycle.connDialContext(dial), lifecycle.dialContext(dial)} {
		if _, err := lookupDial(ctx, "tcp", "127.0.0.1:443"); err != syscall.ECONNREFUSED {
			t.Fatalf("lookup dial = %v", err)
		}
	}
	if seen != 2 {
		t.Fatalf("%d lookup dials ran, want 2", seen)
	}
}
