// The congestion control that a tun's connections use.
package connect

import (
	"testing"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// The congestion control of a new connection of the stack.
func connectionCongestionControl(t *testing.T, s *stack.Stack) string {
	t.Helper()
	var waiterQueue waiter.Queue
	endpoint, tcpipErr := s.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &waiterQueue)
	if tcpipErr != nil {
		t.Fatalf("create endpoint: %s", tcpipErr)
	}
	defer endpoint.Close()
	var congestionControl tcpip.CongestionControlOption
	if tcpipErr := endpoint.GetSockOpt(&congestionControl); tcpipErr != nil {
		t.Fatalf("read congestion control: %s", tcpipErr)
	}
	return string(congestionControl)
}

// Without a name the connections keep the stack's own default, with one they
// use it, and a name that the stack does not know is an error.
func TestTunTcpCongestionControl(t *testing.T) {
	defaultStack := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol},
	})
	defer defaultStack.Close()
	stackDefault := connectionCongestionControl(t, defaultStack)
	if stackDefault == "cubic" {
		t.Fatal("the stack's default is cubic, so cubic does not show that a name is used")
	}

	for _, c := range []struct {
		congestionControl string
		want              string
	}{
		{congestionControl: "", want: stackDefault},
		{congestionControl: "cubic", want: "cubic"},
	} {
		settings := DefaultTunSettings()
		settings.TcpCongestionControl = c.congestionControl
		tun, err := CreateTun(t.Context(), settings)
		if err != nil {
			t.Fatalf("create a tun with congestion control %q: %s", c.congestionControl, err)
		}
		if got := connectionCongestionControl(t, tun.stack); got != c.want {
			t.Errorf("congestion control %q: a connection uses %q, want %q", c.congestionControl, got, c.want)
		}
		tun.Close()
	}

	settings := DefaultTunSettings()
	settings.TcpCongestionControl = "unknown"
	if tun, err := CreateTun(t.Context(), settings); err == nil {
		tun.Close()
		t.Error("a tun was created with an unknown congestion control")
	}
}
