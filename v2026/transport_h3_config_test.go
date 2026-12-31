// This file pins H3's path-MTU discovery, conservative startup packet, and
// public DNS transport port.
package connect

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/quic-go/v2026"
)

// TestPlatformQuicConfigEnablesPathMtuDiscovery prevents a regression to a
// fixed packet-size ceiling after the underlay or selected endpoint changes.
// It also pins connection-level keepalive: the application writer can block
// behind the bounded DATAGRAM queue and cannot own hybrid liveness.
func TestPlatformQuicConfigEnablesPathMtuDiscovery(t *testing.T) {
	settings := testingDefaultPlatformTransportSettings()
	config := newPlatformQuicConfig(settings, 1)
	if config.DisablePathMTUDiscovery {
		t.Fatal("H3 path MTU discovery is disabled")
	}
	if config.InitialPacketSize != H3InitialPacketByteCount {
		t.Fatalf(
			"initial packet size=%d want=%d",
			config.InitialPacketSize,
			H3InitialPacketByteCount,
		)
	}
	const (
		minimumCellularPathMtu = 1280
		ipv4HeaderByteCount    = 20
		udpHeaderByteCount     = 8
	)
	if minimumCellularPathMtu <
		int(config.InitialPacketSize)+ipv4HeaderByteCount+udpHeaderByteCount {
		t.Fatalf(
			"initial QUIC packet fragments at the cellular path floor: UDP payload=%d IPv4 packet=%d path MTU=%d",
			config.InitialPacketSize,
			int(config.InitialPacketSize)+ipv4HeaderByteCount+udpHeaderByteCount,
			minimumCellularPathMtu,
		)
	}
	if !config.EnableDatagrams {
		t.Fatal("H3 DATAGRAM capability is not advertised by default")
	}
	if config.KeepAlivePeriod != settings.PingTimeout {
		t.Fatalf(
			"H3 keepalive period=%s want=%s",
			config.KeepAlivePeriod,
			settings.PingTimeout,
		)
	}
	if config.Tracer == nil {
		t.Fatal("default H3 PTO/no-response tracing is disabled")
	}
	settings.H3QuicPacketStats = nil
	if newPlatformQuicConfig(settings, 1).Tracer != nil {
		t.Fatal("explicitly disabled H3 packet tracing remained enabled")
	}
	settings.EnableH3Datagrams = false
	if newPlatformQuicConfig(settings, 1).EnableDatagrams {
		t.Fatal("H3 DATAGRAM rollout setting did not disable QUIC advertisement")
	}
}

// Every QUIC dial of the client starts at the platform's first size with path
// MTU discovery on: the platform transport's, which h3, h3dns and h3dnspump
// share, and an extender carrier's, owned or standalone. Its first datagram
// fits the least MTU of a cell path, 1280, over IPv4 and over IPv6; quic-go's
// own first size, 1280, is 1308 and 1328 bytes there. The fronts it reaches
// start at the same size (server newConnectQuicConfig, the extender's carrier
// listener, TestExtenderQuicHandshakeFitsTheSmallestMtu), and the cellular
// suite's front does too (TestCellularAutoConnectsOverH3WhenH1Fails).
func TestQuicDialConfigsFitTheLeastCellPathMtu(t *testing.T) {
	const (
		leastCellPathMtu    = 1280
		udpHeaderByteCount  = 8
		ipv4HeaderByteCount = 20
		ipv6HeaderByteCount = 40
	)
	settings := testingDefaultPlatformTransportSettings()
	connectSettings := DefaultConnectSettings()
	ownedCarrier := newExtenderQuicMemoryPolicy(
		(&PlatformTransport{settings: settings}).dialContext(context.Background()),
		connectSettings,
	)
	standaloneCarrier := newExtenderQuicMemoryPolicy(context.Background(), connectSettings)
	for _, c := range []struct {
		name   string
		config *quic.Config
	}{
		{name: "the platform transport", config: newPlatformQuicConfig(settings, 1)},
		{name: "a platform transport's extender carrier", config: ownedCarrier.quicConfig},
		{name: "a standalone extender carrier", config: standaloneCarrier.quicConfig},
	} {
		if c.config.InitialPacketSize != H3InitialPacketByteCount {
			t.Errorf("%s: a first size of %d, want %d", c.name, c.config.InitialPacketSize, H3InitialPacketByteCount)
		}
		if c.config.DisablePathMTUDiscovery {
			t.Errorf("%s: path MTU discovery is off", c.name)
		}
		for _, ipHeaderByteCount := range []int{ipv4HeaderByteCount, ipv6HeaderByteCount} {
			if onAir := int(c.config.InitialPacketSize) + udpHeaderByteCount + ipHeaderByteCount; leastCellPathMtu < onAir {
				t.Errorf("%s: a first datagram of %d bytes on the air, past the least cell path MTU of %d", c.name, onAir, leastCellPathMtu)
			}
		}
	}
}

// QUIC sends a keepalive PING once the peer has been quiet for its keepalive
// period, which quic-go caps at half the idle timeout, and closes the
// connection one idle timeout after the first ack-eliciting packet the peer
// leaves unanswered. At PingTimeout a dead peer is found within PingTimeout
// plus the idle timeout of its last packet, 25s with the defaults; the
// application ping cannot keep that bound by itself
// (TestH3DeadPeerFoundWithinPingTimeoutPlusIdleTimeout).
func TestPlatformQuicConfigKeepAliveIsPingTimeout(t *testing.T) {
	defaultPingTimeout := DefaultPlatformTransportSettings().PingTimeout
	for _, pingTimeout := range []time.Duration{defaultPingTimeout, 250 * time.Millisecond, 30 * time.Second} {
		settings := testingDefaultPlatformTransportSettings()
		settings.PingTimeout = pingTimeout
		config := newPlatformQuicConfig(settings, 1)
		if config.KeepAlivePeriod != pingTimeout || config.MaxIdleTimeout != 4*pingTimeout {
			t.Fatalf("ping timeout %s: QUIC keepalive=%s idle timeout=%s, want %s and %s",
				pingTimeout, config.KeepAlivePeriod, config.MaxIdleTimeout, pingTimeout, 4*pingTimeout)
		}
		if config.MaxIdleTimeout/2 < config.KeepAlivePeriod {
			t.Fatalf("ping timeout %s: quic-go caps the %s keepalive at half the %s idle timeout",
				pingTimeout, config.KeepAlivePeriod, config.MaxIdleTimeout)
		}
	}
	config := newPlatformQuicConfig(testingDefaultPlatformTransportSettings(), 1)
	if detection := config.KeepAlivePeriod + config.MaxIdleTimeout; 25*time.Second < detection {
		t.Fatalf("default dead-peer detection can take %s, want at most 25s", detection)
	}
}

// TestPlatformQuicConfigDefaultsZeroReceiveWindows preserves compatibility
// with callers that construct partial PlatformTransportSettings literals.
func TestPlatformQuicConfigDefaultsZeroReceiveWindows(t *testing.T) {
	settings := testingDefaultPlatformTransportSettings()
	settings.H3InitialStreamReceiveWindowByteCount = 0
	settings.H3MaxStreamReceiveWindowByteCount = 0
	settings.H3InitialConnectionReceiveWindowByteCount = 0
	settings.H3MaxConnectionReceiveWindowByteCount = 0
	config := newPlatformQuicConfig(settings, 1)

	if config.InitialStreamReceiveWindow != uint64(kib(256)) ||
		config.MaxStreamReceiveWindow != uint64(defaultH3MaxStreamReceiveWindowByteCount()) ||
		config.InitialConnectionReceiveWindow != uint64(kib(512)) ||
		config.MaxConnectionReceiveWindow != uint64(defaultH3MaxConnectionReceiveWindowByteCount()) {
		t.Fatalf(
			"zero-value H3 receive windows resolved to stream=%d/%d connection=%d/%d",
			config.InitialStreamReceiveWindow,
			config.MaxStreamReceiveWindow,
			config.InitialConnectionReceiveWindow,
			config.MaxConnectionReceiveWindow,
		)
	}
}

// TestPlatformQuicConfigUsesDeviceMemoryTargetReceiveWindows proves the
// per-device target reaches quic-go instead of being replaced by process
// defaults at carrier construction.
func TestPlatformQuicConfigUsesDeviceMemoryTargetReceiveWindows(t *testing.T) {
	settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(24 * 1024 * 1024)
	config := newPlatformQuicConfig(settings, 1)
	if config.InitialStreamReceiveWindow != uint64(settings.H3InitialStreamReceiveWindowByteCount) ||
		config.MaxStreamReceiveWindow != uint64(settings.H3MaxStreamReceiveWindowByteCount) ||
		config.InitialConnectionReceiveWindow != uint64(settings.H3InitialConnectionReceiveWindowByteCount) ||
		config.MaxConnectionReceiveWindow != uint64(settings.H3MaxConnectionReceiveWindowByteCount) {
		t.Fatalf(
			"device-target H3 receive windows = stream=%d/%d connection=%d/%d, want settings %+v",
			config.InitialStreamReceiveWindow,
			config.MaxStreamReceiveWindow,
			config.InitialConnectionReceiveWindow,
			config.MaxConnectionReceiveWindow,
			settings,
		)
	}
}

// The private edge/server listener is UDP/4053 (with 8053 retained only during
// migration), but client traffic must still reach public DNS and rely on DNAT.
func TestPlatformDnsTransportUsesPublicPort(t *testing.T) {
	settings := testingDefaultPlatformTransportSettings()
	if settings.DnsPort != 53 {
		t.Fatalf("DNS-encoded QUIC destination port=%d want=53", settings.DnsPort)
	}
}

func TestPlatformDnsPumpUsesStableWhoDisHost(t *testing.T) {
	settings := testingDefaultPlatformTransportSettings()
	if settings.DnsPumpHost != DefaultDnsPumpHost {
		t.Fatalf("DNS pump host=%q want %q", settings.DnsPumpHost, DefaultDnsPumpHost)
	}
	// both live pump hosts, the legacy one while builds before the whodis
	// domain dial it (DefaultDnsPumpHost is pinned in TestDnsTldDefaults)
	if LegacyDnsPumpHost != "whodis.bringyour.com" || WhodisDnsPumpHost != "whodis.ww.dev" {
		t.Fatalf("pump hosts=%q and %q", LegacyDnsPumpHost, WhodisDnsPumpHost)
	}
	for _, host := range []string{LegacyDnsPumpHost, WhodisDnsPumpHost, "WHODIS.WW.DEV.", DefaultDnsPumpHost} {
		if !publicDnsPumpHost(host) {
			t.Errorf("%q is not a public pump host", host)
		}
	}
	if publicDnsPumpHost("pump.example") {
		t.Error("a synthetic pump host is a public one")
	}
}
