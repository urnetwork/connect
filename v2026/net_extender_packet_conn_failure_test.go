//go:build darwin || linux

// The udp dials of a process that can open no socket, with the kernel's own
// refusal: a process at its descriptor limit is refused every socket, with no
// network and no address involved. The limit is the process's, so each test runs
// its body in a child process of its own. The build tag leaves out the systems
// whose rlimit fields are another type.

package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

// Set in the child process, which runs the test's body.
const testNoDescriptorChildEnv = "URNETWORK_TEST_NO_DESCRIPTOR_CHILD"

// Runs `run` in a child process that can open no descriptor. A child that
// fails or panics fails the test with the child's output.
func testWithNoDescriptorFree(t *testing.T, run func(t *testing.T)) {
	t.Helper()
	if os.Getenv(testNoDescriptorChildEnv) == "" {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		child.Env = append(os.Environ(), testNoDescriptorChildEnv+"=1")
		output, err := child.CombinedOutput()
		if err != nil {
			t.Fatalf("the child process failed: %v\n%s", err, output)
		}
		if !strings.Contains(string(output), "--- PASS: "+t.Name()) {
			t.Fatalf("the child process did not run the test\n%s", output)
		}
		return
	}

	// the first socket opens the runtime's poller and asks the host for its
	// families, which need descriptors of their own
	packetConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	packetConn.Close()

	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	noneFree := limit
	noneFree.Cur = 0
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &noneFree); err != nil {
		t.Fatal(err)
	}
	defer syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit)
	run(t)
}

// A refused socket is a nil connection beside the error. The callers own every
// non-nil connection, also one beside an error, and close it.
func TestExtenderPacketConnOpenFailureHasNoConn(t *testing.T) {
	testWithNoDescriptorFree(t, func(t *testing.T) {
		for _, ip := range []string{"192.0.2.1", "2001:db8::1"} {
			packetConn, err := openExtenderPacketConn(
				context.Background(),
				DefaultConnectSettings(),
				&net.UDPAddr{IP: net.ParseIP(ip), Port: 443},
			)
			if err == nil {
				packetConn.Close()
				t.Fatalf("%s: a socket was opened with no descriptor free", ip)
			}
			// a host without IPv6 refuses its socket for the family
			if ip == "192.0.2.1" && !errors.Is(err, syscall.EMFILE) {
				t.Errorf("%s: the socket failed with %v, expected the descriptor limit", ip, err)
			}
			if packetConn != nil {
				t.Errorf("%s: the refused socket came back as a non-nil %T beside its error", ip, packetConn)
			}
		}
	})
}

// An api request over alt whose socket is refused fails with that error.
func TestAltQuicRequestReportsUdpOpenFailure(t *testing.T) {
	testWithNoDescriptorFree(t, func(t *testing.T) {
		for _, whodis := range []bool{false, true} {
			settings := DefaultClientStrategySettings()
			settings.Log = NewNoopLogger()
			settings.EnableNormal = false
			settings.EnableResilient = false
			settings.InternalDohDomains = nil
			settings.AltUrl = "https://192.0.2.1"
			strategy := NewClientStrategy(t.Context(), settings)
			client := newAltHttpClient(strategy, settings, whodis)
			response, err := client.Get("https://api.example/hello")
			if err == nil {
				response.Body.Close()
				t.Errorf("whodis=%t: a request was answered with no descriptor free", whodis)
			} else if !errors.Is(err, syscall.EMFILE) {
				t.Errorf("whodis=%t: the request failed with %v, expected the descriptor limit", whodis, err)
			}
			client.Transport.(*altQuicBoundedTransport).Close()
			strategy.Close()
		}
	})
}

// An extender dial over a udp carrier whose socket is refused fails with that
// error, and gives its memory claim back.
func TestExtenderQuicDialReportsUdpOpenFailure(t *testing.T) {
	testWithNoDescriptorFree(t, func(t *testing.T) {
		for _, connectMode := range []ExtenderConnectMode{ExtenderConnectModeQuic, ExtenderConnectModeDns} {
			settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(mib(24))
			ctx := (&PlatformTransport{settings: settings}).dialContext(context.Background())
			conn, _, err := dialExtenderQuic(ctx, DefaultConnectSettings(), &ExtenderConfig{
				Profile: ExtenderProfile{ConnectMode: connectMode, Port: 443},
				Ip:      netip.MustParseAddr("192.0.2.1"),
			}, &tls.Config{}, nil, nil)
			if conn != nil {
				t.Errorf("%s: a carrier was dialed with no descriptor free", connectMode)
			}
			if !errors.Is(err, syscall.EMFILE) {
				t.Errorf("%s: the dial failed with %v, expected the descriptor limit", connectMode, err)
			}
			if usedByteCount := settings.PlatformTransportBudget.Stats().UsedByteCount; usedByteCount != 0 {
				t.Errorf("%s: the failed dial retained %d bytes", connectMode, usedByteCount)
			}
		}
	})
}
