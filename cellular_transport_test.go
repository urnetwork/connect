package connect

// cellular_transport_test.go -- the platform transport's dial over a cellular
// link, a part of the cellular suite (cellular_test.go): how long a device on
// the poor LTE and the very poor profiles takes to connect, with udp passing
// and with udp blocked, and how it waits out a refused dial. The front is the
// carrier test network's (dns_carrier_network_test.go): h1 over the link's tcp
// (cellularLink.dialStream), a WebSocket without tls, and h3 over its udp
// (cellularLink.datagramShape).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A platform front a device reaches over a cellular link: its tcp dials cross
// the link to an h1 front, which refuses as many upgrades as it is set to
// with 429 and a Retry-After, and its udp crosses the link to an h3 front on
// 443. Safe for concurrent use.
type cellularFront struct {
	link        *cellularLink
	network     *carrierTestNetwork
	certificate *carrierTestCertificate
	h1Front     *carrierTestH1Front
	h3Front     *carrierTestFront

	stateLock sync.Mutex
	// when each tcp dial began
	dialStarts []time.Time
	// until when every upgrade is refused
	refusedUntil time.Time
	// the upgrade requests so far
	upgrades []cellularUpgrade
}

// One upgrade request the front read.
type cellularUpgrade struct {
	arrivedAt time.Time
	refused   bool
}

// A front on a link of the profile and seed. Call inside the bubble; the
// link's connections end with ctx.
func newCellularFront(t *testing.T, ctx context.Context, profile cellularLinkProfile, seed uint64) *cellularFront {
	t.Helper()
	link := newCellularLink(ctx, profile, seed)
	network := newCarrierTestNetwork(profile.rtt / 2)
	network.setShape(link.datagramShape())
	certificate := newCarrierTestSpaceCertificate(t)
	return &cellularFront{
		link:        link,
		network:     network,
		certificate: certificate,
		h1Front:     &carrierTestH1Front{},
		h3Front:     newCarrierTestFront(t, network, 443, certificate, carrierTestFrontOptions{}),
	}
}

// Refuses every upgrade until the instant, as the platform's admission limit
// refuses a carrier NAT's shared address until its window ends: 429 with a
// Retry-After of the whole seconds left (server connect/transport_h1.go).
func (self *cellularFront) refuseUntil(until time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refusedUntil = until
}

// The upgrade requests the front read so far.
func (self *cellularFront) upgradeRequests() []cellularUpgrade {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]cellularUpgrade{}, self.upgrades...)
}

// A device's tcp dial to the front, over the link. Each dial is a stream of
// its own, named by its order.
func (self *cellularFront) dialTcp(ctx context.Context, _ string, _ string) (net.Conn, error) {
	index := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.dialStarts = append(self.dialStarts, time.Now())
		return len(self.dialStarts) - 1
	}()
	return self.link.dialStream(ctx, fmt.Sprintf("h1/%d", index), self.serve)
}

// When each tcp dial so far began.
func (self *cellularFront) dials() []time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]time.Time{}, self.dialStarts...)
}

// Serves one accepted connection: refuses its upgrade, or hands it to the h1
// front with the request already read.
func (self *cellularFront) serve(rawConn net.Conn) {
	conn := tls.Server(rawConn, &tls.Config{Certificates: []tls.Certificate{self.certificate.certificate}})
	head := &bytes.Buffer{}
	if _, err := http.ReadRequest(bufio.NewReader(io.TeeReader(conn, head))); err != nil {
		conn.Close()
		return
	}
	retryAfter := func() time.Duration {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		retryAfter := time.Until(self.refusedUntil)
		self.upgrades = append(self.upgrades, cellularUpgrade{arrivedAt: time.Now(), refused: 0 < retryAfter})
		return retryAfter
	}()
	if 0 < retryAfter {
		seconds := (retryAfter + time.Second - 1) / time.Second
		fmt.Fprintf(conn, "HTTP/1.1 429 Too Many Requests\r\nRetry-After: %d\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", seconds)
		conn.Close()
		return
	}
	self.h1Front.serve(&cellularReplayConn{Conn: conn, reader: io.MultiReader(head, conn)})
}

// A connection whose reads begin with what was already read from it.
type cellularReplayConn struct {
	net.Conn
	reader io.Reader
}

func (self *cellularReplayConn) Read(b []byte) (int, error) {
	return self.reader.Read(b)
}

// A platform transport of the device in the mode, whose strategy dials the
// front over the link.
func (self *cellularFront) newTransport(ctx context.Context, targetMode TransportMode) *carrierTestTransport {
	strategy := newCarrierTestStrategy(ctx, self.network, self.certificate.roots, carrierTestClientOptions{
		configure: func(settings *ClientStrategySettings) {
			settings.ConnectSettings.DialContextSettings.DialContext = self.dialTcp
		},
	})
	return &carrierTestTransport{
		startTime: time.Now(),
		transport: NewPlatformTransportWithTargetMode(
			ctx,
			strategy,
			NewRouteManagerWithLogger(ctx, "cellular test", NewNoopLogger()),
			"wss://"+carrierTestConnectHost,
			&ClientAuth{ByJwt: "synthetic", InstanceId: NewId(), AppVersion: "test"},
			targetMode,
			newCarrierTestTransportSettings(self.network, self.certificate.roots),
		),
	}
}

// Closes the transport, ends the link and the bubble's work under ctx, and
// closes the fronts.
func (self *cellularFront) close(t *testing.T, transport *carrierTestTransport, cancel context.CancelFunc) {
	t.Helper()
	transport.close(t)
	carrierTestCancelAndWait(cancel)
	self.h1Front.close()
	self.h3Front.close()
}

// When the transport first connected, watching it for up to the duration, and
// whether it did.
func cellularFirstConnect(transport *carrierTestTransport, duration time.Duration) (time.Duration, bool) {
	for end := time.Now().Add(duration); len(transport.connectedTimes) == 0 && time.Now().Before(end); {
		transport.watch(100 * time.Millisecond)
	}
	if len(transport.connectedTimes) == 0 {
		return 0, false
	}
	return transport.connectedTimes[0], true
}

// The seeds the budget cases run: enough draws of each link that their median
// is its typical case. Fixed, as cellularSeeds.
var cellularBudgetSeeds = []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

// A profile and the budgets of a measure on it: its median over
// cellularBudgetSeeds, and a limit on each seed.
type cellularBudget struct {
	profile cellularLinkProfile
	median  time.Duration
	limit   time.Duration
}

// The median of the measures, the upper one of an even count.
func cellularMedian(measures []time.Duration) time.Duration {
	if len(measures) == 0 {
		return 0
	}
	sorted := slices.Clone(measures)
	slices.Sort(sorted)
	return sorted[len(sorted)/2]
}

// The budgets of a platform transport's first connection over each link. The
// dial is the production one but for the name lookup, which is in memory: the
// strategy's parallel tcp dials, tls 1.3 with the Chrome hello, and the
// WebSocket upgrade, about three round trips. Measured on 2026-12-11 over
// 30 seeds of an Auto transport with udp passing: poor LTE median 1.03 s,
// at most 1.25 s; very poor median 2.84 s, at most 4.3 s, and 8.1 s once in
// another run. Each median budget is about 1.5 times its measure, and each
// limit is more than twice the worst seed.
func cellularTransportConnectBudgets() []cellularBudget {
	return []cellularBudget{
		{profile: cellularPoorLte(), median: 1500 * time.Millisecond, limit: 3 * time.Second},
		{profile: cellularVeryPoor(), median: 4500 * time.Millisecond, limit: 12 * time.Second},
	}
}

// Connects one transport of the mode over a link of the profile and seed,
// and returns when it first connected, from its start, and in which mode,
// watching it for the limit, and then for hold more, in which it must keep
// its connection. Fails the test when it does not connect.
func cellularTransportConnect(t *testing.T, profile cellularLinkProfile, seed uint64, mode TransportMode, limit time.Duration, hold time.Duration) (time.Duration, TransportMode) {
	t.Helper()
	var connectedAt time.Duration
	var activeMode TransportMode
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		front := newCellularFront(t, ctx, profile, seed)
		transport := front.newTransport(ctx, mode)
		var ok bool
		connectedAt, ok = cellularFirstConnect(transport, limit)
		if !ok {
			t.Errorf("%s, seed %d: %s transport not connected within %s", profile.name, seed, mode, limit)
		} else {
			activeMode, _ = transport.transport.activeMode()
			transport.watch(hold)
			if len(transport.disconnectedTimes) != 0 {
				t.Errorf("%s, seed %d: the %s transport connected at %s lost its connection at %v", profile.name, seed, mode, connectedAt, transport.disconnectedTimes)
			}
		}
		front.close(t, transport, cancel)
	})
	return connectedAt, activeMode
}

// A device on each link starts its platform transport, Auto as the apps run
// it, with udp passing: its first connection is within the link's budgets,
// as the median of the seeds and on each seed, and it keeps the connection
// through an idle minute, on the front's pings and its own.
func TestCellularPlatformTransportConnectsWithinBudget(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	resetBackendDegraded()
	defer resetBackendDegraded()
	for _, budget := range cellularTransportConnectBudgets() {
		connects := []time.Duration{}
		for _, seed := range cellularBudgetSeeds {
			connectedAt, _ := cellularTransportConnect(t, budget.profile, seed, TransportModeAuto, budget.limit, time.Minute)
			connects = append(connects, connectedAt)
		}
		median := cellularMedian(connects)
		if budget.median < median {
			t.Errorf("%s: connected in a median %s, budget %s: %v", budget.profile.name, median, budget.median, connects)
		}
		t.Logf("%s: connected in a median %s, at most %s", budget.profile.name, median, slices.Max(connects))
	}
}

// On a carrier that drops udp, QUIC never completes, and an Auto transport
// connects over h1 as soon as an h1 transport does on the same link: it
// dials h1 first, and waits for nothing of QUIC's. The median of the seeds'
// differences is within a round trip, which covers the radio time of the
// QUIC datagrams the carrier drops beyond it, and each connection is h1's
// and within the link's limit.
func TestCellularUdpBlockedH1ConnectsWithoutExtraDelay(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	resetBackendDegraded()
	defer resetBackendDegraded()
	for _, budget := range cellularTransportConnectBudgets() {
		profile := budget.profile.withUdp(cellularUdpBlocked)
		differences := []time.Duration{}
		for _, seed := range cellularBudgetSeeds {
			auto, autoMode := cellularTransportConnect(t, profile, seed, TransportModeAuto, budget.limit, 0)
			h1, _ := cellularTransportConnect(t, profile, seed, TransportModeH1, budget.limit, 0)
			if autoMode != TransportModeH1 {
				t.Errorf("%s, seed %d: the Auto transport connected over %s", profile.name, seed, autoMode)
			}
			differences = append(differences, auto-h1)
		}
		if difference := cellularMedian(differences); profile.rtt < difference {
			t.Errorf("%s: the Auto transport connected a median %s after the h1 one, want within %s: %v", profile.name, difference, profile.rtt, differences)
		}
	}
}

// The platform's admission limit refuses every upgrade from the device's
// carrier NAT address for its window's first 10 s, each with 429 and the
// whole seconds left as its Retry-After (server d90c3da68; the platform side
// of an app's start behind one shared address is the server's
// TestRouteHttpPostQuantumStartsOfFifteenPhonesBehindOneAddressAreNotRefused,
// fc3d38534). Udp is blocked, so h1 is the transport's only way. The refused
// dial is a wait, not a stall: the transport dials nothing more until the
// window ends, then connects within a round trip, the second a Retry-After
// rounds up to and the link's connect limit, and keeps the connection, and
// nothing counts the refusal as the platform failing.
func TestCellularRefusedDialWaitsItsRetryAfter(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	for _, budget := range cellularTransportConnectBudgets() {
		profile := budget.profile.withUdp(cellularUdpBlocked)
		for _, seed := range cellularSeeds {
			resetBackendDegraded()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				front := newCellularFront(t, ctx, profile, seed)
				windowEnd := time.Now().Add(10 * time.Second)
				front.refuseUntil(windowEnd)
				transport := front.newTransport(ctx, TransportModeAuto)
				bound := time.Until(windowEnd) + time.Second + profile.rtt + profile.rttJitter + budget.limit
				connectedAt, ok := cellularFirstConnect(transport, bound)
				if !ok {
					t.Errorf("%s, seed %d: not connected within %s of a refusal that asked for %s", profile.name, seed, bound, 10*time.Second)
				}
				transport.watch(time.Minute)
				if len(transport.disconnectedTimes) != 0 {
					t.Errorf("%s, seed %d: the transport connected at %s lost its connection at %v", profile.name, seed, connectedAt, transport.disconnectedTimes)
				}
				upgrades := front.upgradeRequests()
				if len(upgrades) == 0 || !upgrades[0].refused {
					t.Fatalf("%s, seed %d: the first upgrade was not refused: %v", profile.name, seed, upgrades)
				}
				// the refusal is back at the device within a round trip
				waitStart := upgrades[0].arrivedAt.Add(profile.rtt + profile.rttJitter)
				for _, dialStart := range front.dials() {
					if waitStart.Before(dialStart) && dialStart.Before(windowEnd) {
						t.Errorf("%s, seed %d: dialed again %s after the refusal, before its Retry-After ended", profile.name, seed, dialStart.Sub(upgrades[0].arrivedAt))
					}
				}
				if isBackendDegraded() {
					t.Errorf("%s, seed %d: the refusal read as a degraded platform", profile.name, seed)
				}
				front.close(t, transport, cancel)
			})
		}
	}
	resetBackendDegraded()
}
