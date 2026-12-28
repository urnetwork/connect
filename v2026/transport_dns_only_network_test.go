package connect

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The client on a network that passes only dns: udp 53 and 4053 reach the
// front, and tcp and udp 443 are dropped. Its platform transport must connect
// over the dns carrier and stay connected, and its api must answer over whodis.

const carrierTestLatency = 30 * time.Millisecond

// An Auto transport on a network that passes only dns connects once h1 has
// failed and stays connected, while direct H3 goes on trying the network for
// the day it works. Each of its tries ended the connection before: the
// transport first connected after direct H3's 30 s handshake bound and carried
// traffic for 19% of these 300 s.
func TestPlatformTransportStaysConnectedOnADnsOnlyNetwork(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		network.setShape(carrierTestOnlyPorts(carrierTestLatency, DefaultDnsPort, DefaultWhodisPort))
		certificate := newCarrierTestSpaceCertificate(t)
		front := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)

		const duration = 300 * time.Second
		transport.watch(duration)
		if len(transport.connectedTimes) != 1 || len(transport.disconnectedTimes) != 0 || front.connectCount() != 1 {
			t.Errorf("connected at %v and lost at %v, over %d connections", transport.connectedTimes, transport.disconnectedTimes, front.connectCount())
		}
		// h1's first dial fails at its request timeout, 15 s, and direct H3's
		// has been silent for longer than its stall by then
		if bound := strategy.settings.RequestTimeout + 2*time.Second; len(transport.connectedTimes) == 0 || bound < transport.connectedTimes[0] {
			t.Errorf("first connected at %v, want within %s", transport.connectedTimes, bound)
		}
		if share := float64(transport.connectedFor) / float64(duration); share < 0.94 {
			t.Errorf("connected %.0f%% of %s", 100*share, duration)
		}
		// direct H3 goes on trying, each time for its stall, on a backoff that
		// reaches a minute: about ten dials of up to ten datagrams each
		if sent := network.sentCount(443); sent < 3 || 300 < sent {
			t.Errorf("direct H3 sent the network %d datagrams in %s", sent, duration)
		}
		if isBackendDegraded() {
			t.Error("the retries of the carriers this network drops read as a degraded backend")
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		front.close()
		if stats := settings.PlatformTransportBudget.Stats(); stats.UsedByteCount != 0 {
			t.Errorf("the closed transport kept %d bytes", stats.UsedByteCount)
		}
	})
}

// The same network, where the dns carrier is the last to run as h1 fails: the
// direct H3 dial that it ends does not take its place again, and the transport
// connects a handshake later. The ended dial was made again at once, and the
// dns carrier waited out a second stall, 2 s, for it.
func TestPlatformTransportDnsCarrierFollowsTheDialItEnds(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		network.setShape(carrierTestOnlyPorts(carrierTestLatency, DefaultDnsPort, DefaultWhodisPort))
		certificate := newCarrierTestSpaceCertificate(t)
		front := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{
			configure: func(settings *ClientStrategySettings) {
				// h1's own retry holds up no other dial
				settings.MinNextConnectDelay = 0
				settings.MaxNextConnectDelay = 0
			},
		})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		// one dns carrier, so that it is the one that ends the dial
		settings.ModePreferences = map[TransportMode]int{TransportModeH1: 1, TransportModeH3: 2, TransportModeH3Dns: 3}
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		func() {
			gate := transport.transport.h3Gate
			gate.mutex.Lock()
			defer gate.mutex.Unlock()
			gate.waitingForTest = func(mode TransportMode) {
				if mode == TransportModeH3Dns {
					// the clock moves once every other goroutine waits
					time.Sleep(time.Nanosecond)
				}
			}
		}()

		transport.watch(60 * time.Second)
		if len(transport.connectedTimes) != 1 || len(transport.disconnectedTimes) != 0 || front.connectCount() != 1 {
			t.Errorf("connected at %v and lost at %v, over %d connections", transport.connectedTimes, transport.disconnectedTimes, front.connectCount())
		}
		if bound := strategy.settings.RequestTimeout + settings.H3DnsRaceStallTimeout; len(transport.connectedTimes) == 0 || bound <= transport.connectedTimes[0] {
			t.Errorf("first connected at %v, want before %s", transport.connectedTimes, bound)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		front.close()
	})
}

// The network opens udp 443: the transport moves from the dns carrier to
// direct H3, whose dial beside it is what ends it, and leaves the dns carrier
// alone from then on.
func TestPlatformTransportLeavesTheDnsCarrierWhenH3Works(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		network.setShape(carrierTestOnlyPorts(carrierTestLatency, DefaultDnsPort))
		certificate := newCarrierTestSpaceCertificate(t)
		whodisFront := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		h3Front := newCarrierTestFront(t, network, 443, certificate, carrierTestFrontOptions{})
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		transport.watch(60 * time.Second)
		if len(transport.connectedTimes) != 1 || len(transport.disconnectedTimes) != 0 || whodisFront.connectCount() != 1 {
			t.Errorf("before: connected at %v, lost at %v, over %d connections", transport.connectedTimes, transport.disconnectedTimes, whodisFront.connectCount())
		}

		network.setShape(carrierTestOnlyPorts(carrierTestLatency, DefaultDnsPort, 443))
		// direct H3's next try is within the reconnect backoff's cap
		transport.watch(settings.ReconnectMaxTimeout + 10*time.Second)
		if h3Front.connectCount() != 1 || whodisFront.connectCount() != 1 {
			t.Errorf("after: %d direct connections and %d whodis", h3Front.connectCount(), whodisFront.connectCount())
		}
		if mode, _ := transport.transport.activeMode(); mode != TransportModeH3 {
			t.Errorf("after: the active mode is %s", mode)
		}
		// the dns carrier ends only once direct H3 has connected, so the
		// transport is without a route for its teardown alone
		if bound := 500 * time.Millisecond; bound < transport.gap() {
			t.Errorf("after: connected at %v, lost at %v", transport.connectedTimes, transport.disconnectedTimes)
		}
		dnsCount := network.sentCount(DefaultDnsPort)
		transport.watch(60 * time.Second)
		if sent := network.sentCount(DefaultDnsPort) - dnsCount; sent != 0 {
			t.Errorf("the superseded dns carrier sent %d more datagrams", sent)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		h3Front.close()
		whodisFront.close()
		if stats := settings.PlatformTransportBudget.Stats(); stats.UsedByteCount != 0 {
			t.Errorf("the closed transport kept %d bytes", stats.UsedByteCount)
		}
	})
}

// The network opens tcp: the transport moves from the dns carrier to h1 at
// h1's next try, and leaves the dns carrier and direct H3 alone from then on.
func TestPlatformTransportLeavesTheDnsCarrierWhenH1Works(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		network.setShape(carrierTestOnlyPorts(carrierTestLatency, DefaultDnsPort))
		certificate := newCarrierTestSpaceCertificate(t)
		whodisFront := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		transport.watch(60 * time.Second)
		if len(transport.connectedTimes) != 1 || len(transport.disconnectedTimes) != 0 || whodisFront.connectCount() != 1 {
			t.Errorf("before: connected at %v, lost at %v, over %d connections", transport.connectedTimes, transport.disconnectedTimes, whodisFront.connectCount())
		}

		h1Front := &carrierTestH1Front{}
		network.setTcpFront(h1Front)
		// h1's next try is within the rest of a dial that began blackholed and
		// the reconnect backoff's cap
		transport.watch(strategy.settings.RequestTimeout + settings.ReconnectMaxTimeout + 10*time.Second)
		if h1Front.connectCount() == 0 || whodisFront.connectCount() != 1 || len(transport.disconnectedTimes) != 0 {
			t.Errorf("after: %d h1 connections and %d whodis, lost at %v", h1Front.connectCount(), whodisFront.connectCount(), transport.disconnectedTimes)
		}
		if mode, _ := transport.transport.activeMode(); mode != TransportModeH1 {
			t.Errorf("after: the active mode is %s", mode)
		}
		// a superseded dns carrier drains as any other carrier does
		transport.watch(settings.InactiveDrainMaxTimeout + 10*time.Second)
		sentCount := network.sentCount(DefaultDnsPort) + network.sentCount(443)
		transport.watch(60 * time.Second)
		if sent := network.sentCount(DefaultDnsPort) + network.sentCount(443) - sentCount; sent != 0 {
			t.Errorf("the superseded carriers sent %d more datagrams", sent)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		h1Front.close()
		whodisFront.close()
		if stats := settings.PlatformTransportBudget.Stats(); stats.UsedByteCount != 0 {
			t.Errorf("the closed transport kept %d bytes", stats.UsedByteCount)
		}
	})
}

// The network closes everything but dns under a transport on h1: it connects
// over the dns carrier once h1 has failed there.
func TestPlatformTransportTakesTheDnsCarrierWhenH1Ends(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		network.setShape(carrierTestOnlyPorts(carrierTestLatency, DefaultDnsPort))
		certificate := newCarrierTestSpaceCertificate(t)
		whodisFront := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		h1Front := &carrierTestH1Front{}
		network.setTcpFront(h1Front)
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		transport.watch(60 * time.Second)
		if len(transport.connectedTimes) != 1 || len(transport.disconnectedTimes) != 0 || whodisFront.connectCount() != 0 {
			t.Errorf("before: connected at %v, lost at %v, over %d whodis connections", transport.connectedTimes, transport.disconnectedTimes, whodisFront.connectCount())
		}

		network.setTcpFront(nil)
		h1Front.drop()
		transport.watch(120 * time.Second)
		// the two dns carriers start together, and a pump that got the gate
		// first makes way for h3dns once that has connected beside it
		if len(transport.disconnectedTimes) == 0 || whodisFront.connectCount() == 0 || 2 < whodisFront.connectCount() {
			t.Errorf("after: connected at %v, lost at %v, over %d whodis connections", transport.connectedTimes, transport.disconnectedTimes, whodisFront.connectCount())
		}
		// h1's dial of the closed network fails at its request timeout, after
		// the reconnect backoff's first wait
		if bound := settings.ReconnectTimeout + strategy.settings.RequestTimeout + 3*time.Second; bound < transport.gap() {
			t.Errorf("after: without a connection for %s, want at most %s", transport.gap(), bound)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		h1Front.close()
		whodisFront.close()
	})
}

// The network drops udp 443 under a transport on direct H3, whose tcp it
// already drops: the transport connects over the dns carrier once direct H3's
// connection has timed out and its redial has stalled.
func TestPlatformTransportTakesTheDnsCarrierWhenH3Ends(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		network.setShape(carrierTestOnlyPorts(carrierTestLatency, DefaultDnsPort, 443))
		certificate := newCarrierTestSpaceCertificate(t)
		whodisFront := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		h3Front := newCarrierTestFront(t, network, 443, certificate, carrierTestFrontOptions{})
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		transport.watch(60 * time.Second)
		if len(transport.connectedTimes) != 1 || len(transport.disconnectedTimes) != 0 || whodisFront.connectCount() != 0 {
			t.Errorf("before: connected at %v, lost at %v, over %d whodis connections", transport.connectedTimes, transport.disconnectedTimes, whodisFront.connectCount())
		}

		network.setShape(carrierTestOnlyPorts(carrierTestLatency, DefaultDnsPort))
		transport.watch(240 * time.Second)
		if len(transport.disconnectedTimes) == 0 || whodisFront.connectCount() == 0 || 2 < whodisFront.connectCount() {
			t.Errorf("after: connected at %v, lost at %v, over %d whodis connections", transport.connectedTimes, transport.disconnectedTimes, whodisFront.connectCount())
		} else if idle, bound := transport.disconnectedTimes[0]-60*time.Second, 5*settings.PingTimeout; bound < idle {
			// QUIC's idle timeout, four pings after its last packet
			t.Errorf("after: direct H3's connection ended %s after the change, want at most %s", idle, bound)
		}
		// h1 had failed before, so only direct H3's redial is in the way
		if bound := settings.H3DnsRaceStallTimeout + 2*time.Second; bound < transport.gap() {
			t.Errorf("after: without a connection for %s, want at most %s", transport.gap(), bound)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		h3Front.close()
		whodisFront.close()
	})
}

// A network where direct H3 works has no dns carrier: the transport connects
// over H3 at its own place in Auto's order, and sends nothing to the dns ports.
func TestPlatformTransportDialsNoDnsCarrierWhereH3Works(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		certificate := newCarrierTestSpaceCertificate(t)
		whodisFront := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		h3Front := newCarrierTestFront(t, network, 443, certificate, carrierTestFrontOptions{})
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		transport.watch(120 * time.Second)
		if len(transport.connectedTimes) != 1 || len(transport.disconnectedTimes) != 0 || h3Front.connectCount() != 1 {
			t.Errorf("connected at %v and lost at %v, over %d connections", transport.connectedTimes, transport.disconnectedTimes, h3Front.connectCount())
		}
		if bound := settings.ModeInitialDelay + time.Second; len(transport.connectedTimes) == 0 || bound < transport.connectedTimes[0] {
			t.Errorf("first connected at %v, want within %s", transport.connectedTimes, bound)
		}
		if sent := network.sentCount(DefaultDnsPort) + network.sentCount(DefaultWhodisPort); sent != 0 {
			t.Errorf("a network where H3 works was sent %d dns carrier datagrams", sent)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		h3Front.close()
		whodisFront.close()
	})
}

// A network where h1 works has no H3 at all: the transport connects over h1
// and sends nothing to any udp port.
func TestPlatformTransportDialsNoH3WhereH1Works(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		certificate := newCarrierTestSpaceCertificate(t)
		whodisFront := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		h3Front := newCarrierTestFront(t, network, 443, certificate, carrierTestFrontOptions{})
		h1Front := &carrierTestH1Front{}
		network.setTcpFront(h1Front)
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		transport.watch(120 * time.Second)
		if len(transport.connectedTimes) != 1 || len(transport.disconnectedTimes) != 0 || time.Second < transport.connectedTimes[0] {
			t.Errorf("connected at %v and lost at %v", transport.connectedTimes, transport.disconnectedTimes)
		}
		if sent := network.sentCount(DefaultDnsPort) + network.sentCount(DefaultWhodisPort) + network.sentCount(443); sent != 0 {
			t.Errorf("a network where h1 works was sent %d datagrams", sent)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		h1Front.close()
		h3Front.close()
		whodisFront.close()
	})
}

// A network where everything works, whose front drains h1: the transport is
// back on h1 at once, and a dns carrier that got the gate first as h1 ended is
// not left to drain beside it. Until h1 is back the lower modes may dial.
func TestPlatformTransportLeavesNoDnsCarrierBesideAReconnectedH1(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		certificate := newCarrierTestSpaceCertificate(t)
		whodisFront := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		h3Front := newCarrierTestFront(t, network, 443, certificate, carrierTestFrontOptions{})
		h1Front := &carrierTestH1Front{}
		network.setTcpFront(h1Front)
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		transport.watch(60 * time.Second)
		h1Front.drop()
		transport.watch(300 * time.Second)
		if mode, _ := transport.transport.activeMode(); mode != TransportModeH1 || 2 < len(transport.connectedTimes) {
			t.Errorf("the active mode is %s, connected at %v and lost at %v", mode, transport.connectedTimes, transport.disconnectedTimes)
		}
		// at most one handshake of one dns carrier: one left to drain polls
		// for thousands
		if sent := network.sentCount(DefaultDnsPort) + network.sentCount(DefaultWhodisPort); 400 < sent {
			t.Errorf("the dns carriers sent %d datagrams where h1 works", sent)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		h1Front.close()
		h3Front.close()
		whodisFront.close()
	})
}

// A front that refuses direct H3, as one past its rate limit does.
func carrierTestRefuseH3() error {
	return errors.New("synthetic refusal")
}

// A network where h1 works and the front refuses direct H3. The front ends h1,
// and h1 dials again at the very end of its re-dial spread, 5 s in production:
// it is the carrier again, and the dns carriers, which connect within a second
// or so, were never dialed. They beat the spread before, and were then left
// beside h1 with half of the client's messages (the next test).
func TestPlatformTransportDialsNoDnsCarrierWhileH1Redials(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		certificate := newCarrierTestSpaceCertificate(t)
		whodisFront := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		h3Front := newCarrierTestFront(t, network, 443, certificate, carrierTestFrontOptions{admit: carrierTestRefuseH3})
		h1Front := &carrierTestH1Front{}
		network.setTcpFront(h1Front)
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		settings.ReconnectJitter = DefaultPlatformTransportSettings().ReconnectJitter
		settings.reconnectJitterForTest = func(maxJitter time.Duration) time.Duration { return maxJitter }
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		transport.watch(60 * time.Second)
		if mode, _ := transport.transport.activeMode(); mode != TransportModeH1 {
			t.Fatalf("before: the active mode is %s", mode)
		}

		h1Front.drop()
		transport.watch(60 * time.Second)
		if mode, _ := transport.transport.activeMode(); mode != TransportModeH1 || len(transport.connectedTimes) != 2 {
			t.Errorf("after: the active mode is %s, connected at %v and lost at %v", mode, transport.connectedTimes, transport.disconnectedTimes)
		}
		if bound := settings.ReconnectJitter + time.Second; bound < transport.gap() {
			t.Errorf("after: without a connection for %s, want at most %s", transport.gap(), bound)
		}
		if sent := network.sentCount(DefaultDnsPort) + network.sentCount(DefaultWhodisPort); sent != 0 {
			t.Errorf("a network where h1 works was sent %d dns carrier datagrams", sent)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		h1Front.close()
		h3Front.close()
		whodisFront.close()
	})
}

// The transport is on the dns carrier, and h1 opens. Messages go on being
// written, at random to either carrier, so the dns carrier is never quiet: it
// ends at the drain's bound, as direct H3 does, rather than at four of them.
func TestPlatformTransportEndsASupersededDnsCarrierAtTheDrainsBound(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		network.setShape(carrierTestOnlyPorts(carrierTestLatency, DefaultDnsPort))
		certificate := newCarrierTestSpaceCertificate(t)
		whodisFront := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		transport.watch(60 * time.Second)
		if mode, _ := transport.transport.activeMode(); mode != TransportModeH3Dns {
			t.Fatalf("before: the active mode is %s", mode)
		}

		h1Front := &carrierTestH1Front{}
		network.setTcpFront(h1Front)
		// h1's next try is within the rest of a dial that began blackholed and
		// the reconnect backoff's cap
		h1Deadline := time.Now().Add(strategy.settings.RequestTimeout + settings.ReconnectMaxTimeout + 10*time.Second)
		for mode, _ := transport.transport.activeMode(); mode != TransportModeH1; mode, _ = transport.transport.activeMode() {
			if h1Deadline.Before(time.Now()) {
				t.Fatal("h1 did not take over from the dns carrier")
			}
			time.Sleep(10 * time.Millisecond)
		}
		supersededTime := time.Now()
		writer := transport.transport.routeManager.OpenMultiRouteWriter(DestinationId(NewId())).(*MultiRouteSelector)
		transportTypeCounts := map[TransportType]int{}
		drainTime := time.Duration(0)
		for time.Since(supersededTime) < 4*settings.InactiveDrainMaxTimeout+10*time.Second {
			if available, _ := transport.transport.modesAvailable(); available[TransportModeH3Dns] {
				drainTime = time.Since(supersededTime)
			}
			message := MessagePoolGet(1200)
			success, transportType, err := writer.WriteDetailedWithTransport(ctx, message, time.Second)
			if success && err == nil {
				transportTypeCounts[transportType] += 1
			} else {
				MessagePoolReturn(message)
			}
			time.Sleep(200 * time.Millisecond)
		}
		if transportTypeCounts[TransportTypeH3Dns] == 0 {
			t.Fatal("the dns carrier was quiet, so the drain's bound is not under test")
		}
		if bound := settings.InactiveDrainMaxTimeout + time.Second; bound < drainTime {
			t.Errorf("the dns carrier was left beside h1 for %s, want at most %s: %v", drainTime, bound, transportTypeCounts)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		h1Front.close()
		whodisFront.close()
	})
}

// The network ends h1 and then refuses tcp, and the front refuses direct H3:
// the dns carrier has its head start behind h1's re-dial, as at startup, rather
// than behind the longest spread h1 could have drawn.
func TestPlatformTransportTakesTheDnsCarrierBehindARefusedH1Redial(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		certificate := newCarrierTestSpaceCertificate(t)
		whodisFront := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		h3Front := newCarrierTestFront(t, network, 443, certificate, carrierTestFrontOptions{admit: carrierTestRefuseH3})
		h1Front := &carrierTestH1Front{}
		network.setTcpFront(h1Front)
		var refuseTcp atomic.Bool
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{
			configure: func(settings *ClientStrategySettings) {
				settings.ConnectSettings.DialContextSettings.DialContext = func(ctx context.Context, networkName string, addr string) (net.Conn, error) {
					if refuseTcp.Load() {
						return nil, errors.New("synthetic refusal")
					}
					return network.dialTcp(ctx, networkName, addr)
				}
			},
		})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		settings.ReconnectJitter = DefaultPlatformTransportSettings().ReconnectJitter
		const spread = time.Second
		settings.reconnectJitterForTest = func(time.Duration) time.Duration { return spread }
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		transport.watch(58 * time.Second)

		refuseTcp.Store(true)
		h1Front.drop()
		transport.watch(60 * time.Second)
		if mode, _ := transport.transport.activeMode(); mode != TransportModeH3Dns {
			t.Errorf("after: the active mode is %s, connected at %v and lost at %v", mode, transport.connectedTimes, transport.disconnectedTimes)
		}
		headStart := spread + transport.transport.modeInitialDelay(TransportModeH3Dns)
		if settings.ReconnectJitter <= spread+3*time.Second {
			t.Fatal("the spread is the longest one, so h1's re-dial is not under test")
		}
		// the fast path's jitter, the dns carriers' pacing and a handshake
		if len(transport.disconnectedTimes) == 0 || len(transport.connectedTimes) < 2 ||
			headStart+3*time.Second < transport.connectedTimes[1]-transport.disconnectedTimes[0] {
			t.Errorf("after: connected at %v and lost at %v, want back within %s", transport.connectedTimes, transport.disconnectedTimes, headStart+3*time.Second)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		h1Front.close()
		h3Front.close()
		whodisFront.close()
	})
}

// The path under h1 goes silent, as one that a filter froze does, and the
// front refuses direct H3: the dns carriers do not wait for h1, which may
// connect and freeze again.
func TestPlatformTransportTakesTheDnsCarrierAtOnceAfterASilentH1(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		certificate := newCarrierTestSpaceCertificate(t)
		whodisFront := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		h3Front := newCarrierTestFront(t, network, 443, certificate, carrierTestFrontOptions{admit: carrierTestRefuseH3})
		h1Front := &carrierTestH1Front{silent: true}
		network.setTcpFront(h1Front)
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		settings := newCarrierTestTransportSettings(network, certificate.roots)
		settings.ReconnectJitter = DefaultPlatformTransportSettings().ReconnectJitter
		settings.reconnectJitterForTest = func(maxJitter time.Duration) time.Duration { return maxJitter }
		transport := newCarrierTestTransport(ctx, strategy, settings, TransportModeAuto)
		transport.watch(settings.ReadTimeout + 4*time.Second)
		if whodisFront.connectCount() == 0 || len(transport.connectedTimes) < 2 {
			t.Errorf("connected at %v and lost at %v, over %d whodis connections", transport.connectedTimes, transport.disconnectedTimes, whodisFront.connectCount())
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		h1Front.close()
		h3Front.close()
		whodisFront.close()
	})
}

// The first api request of a client on a network where only whodis works and
// its names resolve: it answers at the late start and one whodis handshake.
// The DoH request of another dialer's lookup read as that dialer connected, so
// whodis was never started, and the request failed at its deadline.
func TestAltWhodisAnswersTheFirstRequestWhereOnlyItWorks(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		network.setShape(carrierTestOnlyPorts(carrierTestLatency, DefaultDnsPort))
		certificate := newCarrierTestSpaceCertificate(t)
		front := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
		for i, bound := range []time.Duration{
			strategy.settings.AltWhodisLateStart + 2*time.Second,
			// over the connection the first one opened
			time.Second,
		} {
			start := time.Now()
			body, err := HttpGetWithStrategyRaw(ctx, strategy, "https://"+carrierTestApiHost+"/hello", "")
			if took := time.Since(start); err != nil || string(body) != testAltBodyText || bound < took {
				t.Errorf("request %d: body %q after %s, want within %s: %v", i, body, took, bound, err)
			}
		}
		if front.apiRequestCount() != 2 {
			t.Errorf("the front answered %d requests", front.apiRequestCount())
		}
		carrierTestCancelAndWait(cancel)
		front.close()
	})
}

// The same network with DoH blackholed too: the names resolve over plain dns
// within the request's deadline, and the first request answers over whodis.
func TestAltWhodisAnswersTheFirstRequestWhereDohIsBlackholed(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		network := newCarrierTestNetwork(carrierTestLatency)
		network.setShape(carrierTestOnlyPorts(carrierTestLatency, DefaultDnsPort))
		certificate := newCarrierTestSpaceCertificate(t)
		front := newCarrierTestFront(t, network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{
			doh:        &carrierTestDoh{blackhole: true},
			plainAddrs: []net.IP{carrierTestFrontIp},
		})
		start := time.Now()
		body, err := HttpGetWithStrategyRaw(ctx, strategy, "https://"+carrierTestApiHost+"/hello", "")
		if took := time.Since(start); err != nil || string(body) != testAltBodyText || strategy.settings.RequestTimeout < took {
			t.Errorf("body %q after %s: %v", body, took, err)
		}
		carrierTestCancelAndWait(cancel)
		front.close()
	})
}
