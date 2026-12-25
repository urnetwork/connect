package connect

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	mathrand "math/rand/v2"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/quic-go/v2026/testutils/simnet"
)

// The failures of a platform transport on the dns carrier alone, in its own
// modes, against an in-memory front (dns_carrier_network_test.go). What Auto
// does between the carriers is in transport_dns_only_network_test.go, and one
// dial's own failures in dns_carrier_failure_test.go.

// One transport and its fronts.
type carrierTestTransportPath struct {
	network   *carrierTestNetwork
	settings  *PlatformTransportSettings
	transport *carrierTestTransport
	front     *carrierTestFront
	// replaces the front
	newFront func() *carrierTestFront
}

// How a transport test differs from a transport of the space whose front
// serves whodis on 53 of its v4 address.
type carrierTestTransportOptions struct {
	certificate *carrierTestCertificate
	front       carrierTestFrontOptions
	client      carrierTestClientOptions
	// the network before the transport starts
	shape carrierTestShape
}

// Runs the test in a bubble of its own, in each dns mode, and checks that the
// transport closes holding nothing.
func runCarrierTestTransports(t *testing.T, options carrierTestTransportOptions, run func(t *testing.T, mode TransportMode, path *carrierTestTransportPath)) {
	t.Helper()
	for _, mode := range []TransportMode{TransportModeH3Dns, TransportModeH3DnsPump} {
		runCarrierTestTransport(t, mode, options, func(t *testing.T, path *carrierTestTransportPath) {
			run(t, mode, path)
		})
	}
}

func runCarrierTestTransport(t *testing.T, mode TransportMode, options carrierTestTransportOptions, run func(t *testing.T, path *carrierTestTransportPath)) {
	t.Helper()
	MessagePoolReturn(MessagePoolGet(1))
	certificate := newCarrierTestSpaceCertificate(t)
	if options.certificate == nil {
		options.certificate = certificate
	}
	options.front.whodis = true
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		path := &carrierTestTransportPath{network: newCarrierTestNetwork(carrierTestLatency)}
		path.newFront = func() *carrierTestFront {
			return newCarrierTestFront(t, path.network, DefaultDnsPort, options.certificate, options.front)
		}
		path.front = path.newFront()
		if options.shape != nil {
			path.network.setShape(options.shape)
		}
		strategy := newCarrierTestStrategy(ctx, path.network, certificate.roots, options.client)
		path.settings = newCarrierTestTransportSettings(path.network, certificate.roots)
		path.transport = newCarrierTestTransport(ctx, strategy, path.settings, mode)
		run(t, path)
		path.transport.close(t)
		carrierTestCancelAndWait(cancel)
		path.front.close()
		if opened, live := path.network.socketCounts(); live != 0 {
			t.Errorf("%s: the closed transport left %d of its %d sockets open", mode, live, opened)
		}
		if stats := path.settings.PlatformTransportBudget.Stats(); stats.UsedByteCount != 0 {
			t.Errorf("%s: the closed transport left %d bytes claimed", mode, stats.UsedByteCount)
		}
	})
}

// Fails the test unless the transport has the connections and losses of a
// transport that stayed connected.
func expectCarrierTestConnected(t *testing.T, what string, transport *carrierTestTransport, bound time.Duration) {
	t.Helper()
	if len(transport.connectedTimes) != 1 || len(transport.disconnectedTimes) != 0 || bound < transport.connectedTimes[0] {
		t.Errorf("%s: connected at %v and lost at %v, want one connection within %s", what, transport.connectedTimes, transport.disconnectedTimes, bound)
	}
}

// An idle connection stays up, on its own keepalives.
func TestPlatformDnsCarrierStaysUpIdle(t *testing.T) {
	runCarrierTestTransports(t, carrierTestTransportOptions{}, func(t *testing.T, mode TransportMode, path *carrierTestTransportPath) {
		path.transport.watch(600 * time.Second)
		expectCarrierTestConnected(t, string(mode), path.transport, time.Second)
	})
}

// A path that loses datagrams, at random or in bursts, carries the connection
// once it is up: the dial takes the retransmissions it needs.
func TestPlatformDnsCarrierStaysUpOverALossyPath(t *testing.T) {
	for _, c := range []struct {
		what  string
		shape func() carrierTestShape
		bound time.Duration
	}{
		{what: "1%", shape: func() carrierTestShape { return carrierTestLoss(10) }, bound: 10 * time.Second},
		{what: "5%", shape: func() carrierTestShape { return carrierTestLoss(50) }, bound: 60 * time.Second},
		{what: "10%", shape: func() carrierTestShape { return carrierTestLoss(100) }, bound: 120 * time.Second},
		{
			what: "a second of each ten",
			shape: func() carrierTestShape {
				startTime := time.Now()
				return func(*simnet.Packet) []time.Duration {
					if time.Since(startTime)%(10*time.Second) < time.Second {
						return nil
					}
					return []time.Duration{carrierTestLatency}
				}
			},
			bound: 10 * time.Second,
		},
	} {
		for _, mode := range []TransportMode{TransportModeH3Dns, TransportModeH3DnsPump} {
			runCarrierTestTransport(t, mode, carrierTestTransportOptions{}, func(t *testing.T, path *carrierTestTransportPath) {
				path.network.setShape(c.shape())
				path.transport.watch(300 * time.Second)
				expectCarrierTestConnected(t, fmt.Sprintf("%s lost, %s", c.what, mode), path.transport, c.bound)
			})
		}
	}
}

// A shape that loses each datagram with the chance, in thousandths. Each flow
// draws its losses from a stream of its own, in the order of its datagrams.
// Goroutines that send at one synthetic instant come in an order that differs
// from run to run, so with one stream for the whole network the losses of a
// dial changed with that order, and at 10% a rare run connected after the
// test's bound.
//
// A flow is a direction, the front's address, and how many sockets sent to
// that address before: the client's port only tells which racing dial opened
// its socket first.
func carrierTestLoss(permille int) carrierTestShape {
	type flow struct {
		toFront bool
		front   string
		index   int
	}
	// the client sockets seen by each address of the front, in order. The
	// network calls a shape under its lock
	clientIndexes := map[string]map[string]int{}
	randoms := map[flow]*mathrand.Rand{}
	return func(packet *simnet.Packet) []time.Duration {
		front, client := packet.From, packet.To
		_, toFront := carrierTestFrontAddr(packet.To)
		if toFront {
			front, client = packet.To, packet.From
		}
		indexes := clientIndexes[front.String()]
		if indexes == nil {
			indexes = map[string]int{}
			clientIndexes[front.String()] = indexes
		}
		index, ok := indexes[client.String()]
		if !ok {
			index = len(indexes)
			indexes[client.String()] = index
		}
		key := flow{toFront: toFront, front: front.String(), index: index}
		random := randoms[key]
		if random == nil {
			hash := fnv.New64a()
			fmt.Fprintf(hash, "%t %s %d", key.toFront, key.front, key.index)
			random = mathrand.New(mathrand.NewPCG(hash.Sum64(), uint64(permille)))
			randoms[key] = random
		}
		if random.IntN(1000) < permille {
			return nil
		}
		return []time.Duration{carrierTestLatency}
	}
}

// A path that is down for less than the idle timeout costs the connection
// nothing. One down for longer ends it at the idle timeout, and a dial is back
// soon after the path is, without waiting out its handshake bound: it used to
// spend the bound on the port it tried last, up to two minutes past the path's
// return on a network that passes the other one.
func TestPlatformDnsCarrierIsBackSoonAfterItsPath(t *testing.T) {
	for _, downFor := range []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, 90 * time.Second, 300 * time.Second} {
		runCarrierTestTransports(t, carrierTestTransportOptions{}, func(t *testing.T, mode TransportMode, path *carrierTestTransportPath) {
			what := fmt.Sprintf("%s down for %s", mode, downFor)
			path.transport.watch(30 * time.Second)
			path.network.setShape(carrierTestBlackhole)
			path.transport.watch(downFor)
			path.network.setShape(nil)
			path.transport.watch(150 * time.Second)
			if downFor < 4*path.settings.PingTimeout {
				expectCarrierTestConnected(t, what, path.transport, time.Second)
				return
			}
			if len(path.transport.disconnectedTimes) != 1 || len(path.transport.connectedTimes) != 2 {
				t.Errorf("%s: connected at %v and lost at %v", what, path.transport.connectedTimes, path.transport.disconnectedTimes)
				return
			}
			// QUIC's idle timeout, and the ping that starts it
			if lostAfter := path.transport.disconnectedTimes[0] - 30*time.Second; 5*path.settings.PingTimeout < lostAfter {
				t.Errorf("%s: noticed after %s", what, lostAfter)
			}
			if backAfter := path.transport.connectedTimes[1] - 30*time.Second - downFor; path.settings.ReconnectMaxTimeout+10*time.Second < backAfter {
				t.Errorf("%s: back %s after the path", what, backAfter)
			}
		})
	}
}

// A front that drains is replaced at the transport's reconnect, and one that
// goes down without a word at its idle timeout.
func TestPlatformDnsCarrierOutlivesItsFront(t *testing.T) {
	for _, drains := range []bool{true, false} {
		runCarrierTestTransports(t, carrierTestTransportOptions{}, func(t *testing.T, mode TransportMode, path *carrierTestTransportPath) {
			what := fmt.Sprintf("%s drains=%t", mode, drains)
			path.transport.watch(30 * time.Second)
			bound := path.settings.ReconnectTimeout + 2*time.Second
			if drains {
				path.front.close()
			} else {
				path.front.kill()
				bound += 5 * path.settings.PingTimeout
			}
			path.front = path.newFront()
			path.transport.watch(120 * time.Second)
			if len(path.transport.connectedTimes) != 2 || len(path.transport.disconnectedTimes) != 1 ||
				30*time.Second+bound < path.transport.connectedTimes[1] {
				t.Errorf("%s: connected at %v and lost at %v, want the next within %s", what, path.transport.connectedTimes, path.transport.disconnectedTimes, bound)
			}
		})
	}
}

// A client whose address changes under its connection, as behind a NAT that
// forgot it, keeps the connection: the front answers the new address.
func TestPlatformDnsCarrierKeepsItsConnectionThroughANatRebinding(t *testing.T) {
	runCarrierTestTransports(t, carrierTestTransportOptions{}, func(t *testing.T, mode TransportMode, path *carrierTestTransportPath) {
		path.transport.watch(30 * time.Second)
		outside := map[netip.AddrPort]*net.UDPAddr{}
		inside := map[netip.AddrPort]*net.UDPAddr{}
		path.network.setShape(func(packet *simnet.Packet) []time.Duration {
			if from, ok := packet.From.(*net.UDPAddr); ok && from.IP.Equal(carrierTestClientIp) {
				mapped, ok := outside[from.AddrPort()]
				if !ok {
					mapped = &net.UDPAddr{IP: from.IP, Port: from.Port + 10000}
					outside[from.AddrPort()] = mapped
					inside[mapped.AddrPort()] = from
				}
				packet.From = mapped
			} else if original, ok := inside[packet.To.(*net.UDPAddr).AddrPort()]; ok {
				packet.To = original
			} else {
				// the address the NAT forgot
				return nil
			}
			return []time.Duration{carrierTestLatency}
		})
		path.transport.watch(120 * time.Second)
		expectCarrierTestConnected(t, string(mode), path.transport, time.Second)
	})
}

// A network change replaces the connection at once, and a dial on the path that
// went away, however far it has got.
func TestPlatformDnsCarrierDialsAgainOnANetworkChange(t *testing.T) {
	runCarrierTestTransports(t, carrierTestTransportOptions{}, func(t *testing.T, mode TransportMode, path *carrierTestTransportPath) {
		path.transport.watch(30 * time.Second)
		NetworkChanged()
		path.transport.watch(30 * time.Second)
		if len(path.transport.connectedTimes) != 2 || len(path.transport.disconnectedTimes) != 1 || 2*time.Second < path.transport.gap() {
			t.Errorf("%s: connected at %v and lost at %v", mode, path.transport.connectedTimes, path.transport.disconnectedTimes)
		}
	})
	runCarrierTestTransports(t, carrierTestTransportOptions{shape: carrierTestBlackhole}, func(t *testing.T, mode TransportMode, path *carrierTestTransportPath) {
		path.transport.watch(5 * time.Second)
		path.network.setShape(nil)
		NetworkChanged()
		path.transport.watch(30 * time.Second)
		expectCarrierTestConnected(t, fmt.Sprintf("%s dialing", mode), path.transport, 7*time.Second)
	})
}

// A front at its cap refuses each dial, which goes again on the transport's
// backoff, and connects once the front has room.
func TestPlatformDnsCarrierBacksOffFromAFullFront(t *testing.T) {
	var full atomic.Bool
	var refusedCount atomic.Int32
	runCarrierTestTransports(t, carrierTestTransportOptions{
		front: carrierTestFrontOptions{admit: func() error {
			if full.Load() {
				refusedCount.Add(1)
				return errors.New("synthetic cap")
			}
			return nil
		}},
		shape: func(*simnet.Packet) []time.Duration { return []time.Duration{carrierTestLatency} },
	}, func(t *testing.T, mode TransportMode, path *carrierTestTransportPath) {
		full.Store(true)
		refusedCount.Store(0)
		path.transport.watch(300 * time.Second)
		// 5 s doubling to a minute
		if refused := refusedCount.Load(); refused < 5 || 60 < refused || len(path.transport.connectedTimes) != 0 {
			t.Errorf("%s: a full front refused %d handshakes, connected at %v", mode, refused, path.transport.connectedTimes)
		}
		full.Store(false)
		path.transport.watch(path.settings.ReconnectMaxTimeout + 10*time.Second)
		if len(path.transport.connectedTimes) != 1 || len(path.transport.disconnectedTimes) != 0 {
			t.Errorf("%s: connected at %v once the front had room", mode, path.transport.connectedTimes)
		}
	})
}

// A front whose certificate is another's is never connected to, and dialed on
// the backoff.
func TestPlatformDnsCarrierRefusesACertificate(t *testing.T) {
	runCarrierTestTransports(t, carrierTestTransportOptions{
		certificate: newCarrierTestCertificate(t, "other.space.example"),
	}, func(t *testing.T, mode TransportMode, path *carrierTestTransportPath) {
		path.transport.watch(300 * time.Second)
		if len(path.transport.connectedTimes) != 0 || path.front.connectCount() != 0 {
			t.Errorf("%s: connected at %v", mode, path.transport.connectedTimes)
		}
		if opened, _ := path.network.socketCounts(); opened < 5 || 60 < opened {
			t.Errorf("%s: %d dials in 300 s", mode, opened)
		}
	})
}

// A blackholed path costs a bounded number of dials an hour, and each ends
// within about its handshake bound.
func TestPlatformDnsCarrierPacesItsDialsOfABlackholedPath(t *testing.T) {
	runCarrierTestTransports(t, carrierTestTransportOptions{shape: carrierTestBlackhole}, func(t *testing.T, mode TransportMode, path *carrierTestTransportPath) {
		path.transport.watch(time.Hour)
		if opened, _ := path.network.socketCounts(); opened < 20 || 400 < opened || len(path.transport.connectedTimes) != 0 {
			t.Errorf("%s: %d attempts in an hour, connected at %v", mode, opened, path.transport.connectedTimes)
		}
	})
}

// A transport closed at any point of its dial, its handshake, its auth or its
// connection ends promptly and holds nothing.
func TestPlatformDnsCarrierClosesAtEveryPoint(t *testing.T) {
	for closeAfter := time.Duration(0); closeAfter <= 600*time.Millisecond; closeAfter += 50 * time.Millisecond {
		runCarrierTestTransports(t, carrierTestTransportOptions{}, func(t *testing.T, mode TransportMode, path *carrierTestTransportPath) {
			time.Sleep(closeAfter)
			start := time.Now()
			path.transport.close(t)
			if took := time.Since(start); 2*time.Second < took {
				t.Errorf("%s: closed %s after its start, took %s", mode, closeAfter, took)
			}
		})
	}
	runCarrierTestTransports(t, carrierTestTransportOptions{shape: carrierTestBlackhole}, func(t *testing.T, mode TransportMode, path *carrierTestTransportPath) {
		time.Sleep(5 * time.Second)
		start := time.Now()
		path.transport.close(t)
		if took := time.Since(start); 2*time.Second < took {
			t.Errorf("%s: closed in a blackholed dial, took %s", mode, took)
		}
	})
}
