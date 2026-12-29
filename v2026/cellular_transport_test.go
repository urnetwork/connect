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
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/quic-go/v2026/testutils/simnet"
	"golang.org/x/net/dns/dnsmessage"
)

// A platform front a device reaches over a cellular link: its tcp dials cross
// the link to an h1 front, which refuses as many upgrades as it is set to
// with 429, with a Retry-After or without, unless a filter on the path cuts
// the connections first, and its udp crosses the link to an h3 front on 443.
// It notes when each refusal reached the device, and the device's first
// datagram to it. Safe for concurrent use.
type cellularFront struct {
	link        *cellularLink
	network     *carrierTestNetwork
	certificate *carrierTestCertificate
	h1Front     *carrierTestH1Front
	h3Front     *carrierTestFront
	// answers the client's DoH lookups in place of the in-memory one when
	// set, before the transport starts
	doh http.RoundTripper
	// adjusts the device's strategy settings after the front's own when set,
	// before the transport starts
	configureStrategy func(settings *ClientStrategySettings)

	stateLock sync.Mutex
	// when each tcp dial began
	dialStarts []time.Time
	// per tcp dial, by its order: when it connected, and when it ended, as it
	// failed or the device closed it; zero for not yet
	dialConnects []time.Time
	dialEnds     []time.Time
	// per tcp dial, by its order: the bytes the front wrote on it, how many
	// of them the device read, and how many the front had written once its
	// refusal was written, zero for none
	writtenByteCounts []int
	readByteCounts    []int
	refusalByteCounts []int
	// when the device read each refusal through, in order
	refusalArrivalTimes []time.Time
	// when the device sent its first datagram to the front, QUIC's first,
	// whichever carrier sent it; zero for none
	quicStartTime time.Time
	// until when every upgrade is refused, and whether the refusals leave out
	// their Retry-After
	refusedUntil      time.Time
	withoutRetryAfter bool
	// until when a filter on the path cuts every tcp connection to the front
	// at its tls hello
	cutUntil time.Time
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
	front := &cellularFront{
		link:        link,
		network:     network,
		certificate: newCarrierTestSpaceCertificate(t),
		h1Front:     &carrierTestH1Front{},
	}
	shape := link.datagramShape()
	network.setShape(func(packet *simnet.Packet) []time.Duration {
		front.noteDatagram(packet)
		return shape(packet)
	})
	front.h3Front = newCarrierTestFront(t, network, 443, front.certificate, carrierTestFrontOptions{})
	return front
}

// Notes the device's first datagram to the front, on any of its ports.
func (self *cellularFront) noteDatagram(packet *simnet.Packet) {
	if _, ok := carrierTestFrontAddr(packet.To); !ok {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.quicStartTime.IsZero() {
		self.quicStartTime = time.Now()
	}
}

// When the device sent its first datagram to the front, zero for none.
func (self *cellularFront) quicStart() time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.quicStartTime
}

// Refuses every upgrade until the instant, as the platform's admission limit
// refuses a carrier NAT's shared address until its window ends: 429 with a
// Retry-After of the whole seconds left (server connect/transport_h1.go).
func (self *cellularFront) refuseUntil(until time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refusedUntil = until
}

// Refuses every upgrade until the instant with a 429 that has no Retry-After,
// as a limit in front of the platform's may.
func (self *cellularFront) refuseWithoutRetryAfterUntil(until time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refusedUntil = until
	self.withoutRetryAfter = true
}

// Cuts every tcp connection to the front at its tls hello until the instant,
// as a filter on the carrier's path that blocks the platform's name in the
// hello does: the hello crosses, and the connection ends. No upgrade reaches
// the front, so h1 fails on the network, where a 429 is the platform's answer
// (transport_retry_after.go).
func (self *cellularFront) cutHelloUntil(until time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cutUntil = until
}

// The upgrade requests the front read so far.
func (self *cellularFront) upgradeRequests() []cellularUpgrade {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]cellularUpgrade{}, self.upgrades...)
}

// A device's tcp dial to the front, over the link. Each dial is a stream of
// its own, named by its order, whose bytes the front counts each way.
func (self *cellularFront) dialTcp(ctx context.Context, _ string, _ string) (net.Conn, error) {
	index := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.dialStarts = append(self.dialStarts, time.Now())
		self.dialConnects = append(self.dialConnects, time.Time{})
		self.dialEnds = append(self.dialEnds, time.Time{})
		self.writtenByteCounts = append(self.writtenByteCounts, 0)
		self.readByteCounts = append(self.readByteCounts, 0)
		self.refusalByteCounts = append(self.refusalByteCounts, 0)
		return len(self.dialStarts) - 1
	}()
	conn, err := self.link.dialStream(ctx, fmt.Sprintf("h1/%d", index), func(rawConn net.Conn) {
		self.serve(index, &cellularCountedConn{
			Conn: rawConn,
			written: func(byteCount int) {
				self.noteWritten(index, byteCount)
			},
		})
	})
	if err != nil {
		self.noteDialEnd(index)
		return nil, err
	}
	self.noteDialConnect(index)
	return &cellularCountedConn{
		Conn: conn,
		read: func(byteCount int) {
			self.noteRead(index, byteCount)
		},
		closed: func() {
			self.noteDialEnd(index)
		},
	}, nil
}

// Notes that the tcp dial of the index connected.
func (self *cellularFront) noteDialConnect(index int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.dialConnects[index] = time.Now()
}

// Notes the first end of the tcp dial of the index: it failed, or the device
// closed its connection.
func (self *cellularFront) noteDialEnd(index int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.dialEnds[index].IsZero() {
		self.dialEnds[index] = time.Now()
	}
}

// When each tcp dial so far began.
func (self *cellularFront) dials() []time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]time.Time{}, self.dialStarts...)
}

// The tcp dials that began before the instant against the pacing of an h1
// dial's attempts (net_http_dial_spare.go), one line for each that broke it.
// Each attempt is one tcp dial here: the front has one address, and the
// transport's h1+, whose fallback dials again, is off. An attempt starts only
// when each other that dials on has stalled, for at least the least wait since
// its tcp began, or since it connected, and when at most one of them has a
// connection. What happens at one instant counts in the order that keeps the
// rule: a dial that ended has ended, and one that connected has not yet.
func (self *cellularFront) h1DialPacingErrors(until time.Time, spareMinTimeout time.Duration) []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	pacingErrors := []string{}
	for index, startTime := range self.dialStarts {
		if !startTime.Before(until) {
			break
		}
		connectedCount := 0
		for other := range index {
			if endTime := self.dialEnds[other]; !endTime.IsZero() && !startTime.Before(endTime) {
				continue
			}
			progressTime := self.dialStarts[other]
			if connectTime := self.dialConnects[other]; !connectTime.IsZero() && connectTime.Before(startTime) {
				progressTime = connectTime
				connectedCount += 1
			}
			if stall := startTime.Sub(progressTime); stall < spareMinTimeout {
				pacingErrors = append(pacingErrors, fmt.Sprintf("tcp dial %d began beside dial %d, %s after that one's last progress, want at least %s", index+1, other+1, stall, spareMinTimeout))
			}
		}
		if 1 < connectedCount {
			pacingErrors = append(pacingErrors, fmt.Sprintf("tcp dial %d began beside %d connections, want at most 1", index+1, connectedCount))
		}
	}
	return pacingErrors
}

// Notes bytes the front wrote on the tcp dial of the index.
func (self *cellularFront) noteWritten(index int, byteCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.writtenByteCounts[index] += byteCount
}

// Notes that the front wrote its refusal on the tcp dial of the index: the
// refusal ends with the bytes written so far.
func (self *cellularFront) noteRefusalWritten(index int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refusalByteCounts[index] = self.writtenByteCounts[index]
}

// Notes bytes the device read on the tcp dial of the index, and when that
// read takes it through the front's refusal: when the refusal reached it.
func (self *cellularFront) noteRead(index int, byteCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	readByteCount := self.readByteCounts[index] + byteCount
	refusalByteCount := self.refusalByteCounts[index]
	if 0 < refusalByteCount && self.readByteCounts[index] < refusalByteCount && refusalByteCount <= readByteCount {
		self.refusalArrivalTimes = append(self.refusalArrivalTimes, time.Now())
	}
	self.readByteCounts[index] = readByteCount
}

// When each refusal so far reached the device, in order.
func (self *cellularFront) refusalArrivals() []time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]time.Time{}, self.refusalArrivalTimes...)
}

// Serves one accepted connection, the tcp dial of the index: ends it at its
// tls hello while the filter cuts, refuses its upgrade, or hands it to the h1
// front with the request already read.
func (self *cellularFront) serve(index int, rawConn net.Conn) {
	cut := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return time.Now().Before(self.cutUntil)
	}()
	if cut {
		// the hello's first bytes reach the filter, which ends the connection
		rawConn.Read(make([]byte, 1))
		rawConn.Close()
		return
	}
	conn := tls.Server(rawConn, &tls.Config{Certificates: []tls.Certificate{self.certificate.certificate}})
	head := &bytes.Buffer{}
	if _, err := http.ReadRequest(bufio.NewReader(io.TeeReader(conn, head))); err != nil {
		conn.Close()
		return
	}
	retryAfter, withoutRetryAfter := func() (time.Duration, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		retryAfter := time.Until(self.refusedUntil)
		self.upgrades = append(self.upgrades, cellularUpgrade{arrivedAt: time.Now(), refused: 0 < retryAfter})
		return retryAfter, self.withoutRetryAfter
	}()
	if 0 < retryAfter && withoutRetryAfter {
		fmt.Fprintf(conn, "HTTP/1.1 429 Too Many Requests\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		self.noteRefusalWritten(index)
		conn.Close()
		return
	}
	if 0 < retryAfter {
		seconds := (retryAfter + time.Second - 1) / time.Second
		fmt.Fprintf(conn, "HTTP/1.1 429 Too Many Requests\r\nRetry-After: %d\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", seconds)
		self.noteRefusalWritten(index)
		conn.Close()
		return
	}
	self.h1Front.serve(&cellularReplayConn{Conn: conn, reader: io.MultiReader(head, conn)})
}

// One end of a device's tcp connection to the front, which reports the bytes
// written on it and read from it, and each close, each to its function, nil
// for none.
type cellularCountedConn struct {
	net.Conn
	written func(byteCount int)
	read    func(byteCount int)
	closed  func()
}

func (self *cellularCountedConn) Close() error {
	err := self.Conn.Close()
	if self.closed != nil {
		self.closed()
	}
	return err
}

func (self *cellularCountedConn) Write(b []byte) (int, error) {
	n, err := self.Conn.Write(b)
	if self.written != nil && 0 < n {
		self.written(n)
	}
	return n, err
}

func (self *cellularCountedConn) Read(b []byte) (int, error) {
	n, err := self.Conn.Read(b)
	if self.read != nil && 0 < n {
		self.read(n)
	}
	return n, err
}

// Answers the device's DoH lookups over the link from a cold cache
// (cellularColdDoh), before the transport starts.
func (self *cellularFront) withColdDoh() {
	self.doh = &cellularColdDoh{
		link:         self.link,
		lookupCounts: map[dnsmessage.Type]int{},
	}
}

// Turns the device's post quantum setting on and names a bootstrap DoH server
// for the platform's names, as a user on a network that blocks the default
// servers does (ControlDohSettings), before the transport starts. The named
// server, the user's, is asked whatever its key exchange, on the client the
// cold resolver answers (withColdDoh); the defaults are held to the hybrid,
// and their dials go to the carrier network, which has no DoH server and
// holds each until its request ends. The policy holds no host of the front,
// so the platform's own dials are as before.
func (self *cellularFront) withPostQuantumAndANamedDohServer() {
	self.configureStrategy = func(settings *ClientStrategySettings) {
		policy := NewKeyExchangePolicy([]string{"held.platform.example"}, DefaultKeyExchangeSettings())
		policy.SetPostQuantumRequired(true)
		settings.KeyExchangePolicy = policy
		dohSettings := ControlDohSettings([]string{"https://192.0.2.53/dns-query"}, nil)
		dohSettings.Log = settings.DohSettings.Log
		dohSettings.DialContextSettings = settings.DohSettings.DialContextSettings
		settings.DohSettings = dohSettings
	}
}

// A DoH resolver the device reaches over the link with a cold cache, as at an
// app's first start on a network: a lookup opens a connection to its server
// before its query, so it crosses the link three times, for tcp, for tls and
// for the query, until a connection is open, and once one is, the lookups
// that follow cross once, on it. Its answer is the front's address. A
// lookup's draws are named by its type and its order among the lookups of
// that type, not by its server, which the client draws at random, so a seed's
// lookups cross alike in every run. Safe for concurrent use.
type cellularColdDoh struct {
	link *cellularLink

	stateLock sync.Mutex
	// the lookups so far, by type
	lookupCounts map[dnsmessage.Type]int
	// a lookup opened a connection
	connected bool
}

// The crossings of a lookup, as the bytes up and the bytes down: tcp's
// handshake and tls's, with the server's certificates, which only a lookup
// with no open connection crosses, and the query and its answer.
var cellularColdDohCrossings = [][2]int{{60, 60}, {1400, 4000}, {300, 300}}

func (self *cellularColdDoh) RoundTrip(request *http.Request) (*http.Response, error) {
	ctx := request.Context()
	wire, err := base64.RawURLEncoding.DecodeString(request.URL.Query().Get("dns"))
	if err != nil {
		return nil, err
	}
	var parser dnsmessage.Parser
	if _, err := parser.Start(wire); err != nil {
		return nil, err
	}
	question, err := parser.Question()
	if err != nil {
		return nil, err
	}
	var index int
	crossings := cellularColdDohCrossings
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.lookupCounts[question.Type] += 1
		index = self.lookupCounts[question.Type]
		if self.connected {
			crossings = crossings[len(crossings)-1:]
		}
	}()
	for crossing, byteCounts := range crossings {
		key := cellularLabelKey(fmt.Sprintf("doh/%s/%d/%d", question.Type, index, crossing))
		if !self.link.cross(ctx, key, cellularUp, byteCounts[0]) || !self.link.cross(ctx, cellularMix(key), cellularDown, byteCounts[1]) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, errors.New("synthetic doh route down")
		}
		if crossing == len(crossings)-2 {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.connected = true
			}()
		}
	}
	recorder := httptest.NewRecorder()
	writeDohWire(recorder, request, []netip.Addr{netip.MustParseAddr(carrierTestFrontIp.String())}, 60, false)
	response := recorder.Result()
	response.Request = request
	return response, nil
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
// front over the link, taking its dialers in the seed's order.
func (self *cellularFront) newTransport(ctx context.Context, targetMode TransportMode) *carrierTestTransport {
	strategy := newCarrierTestStrategy(ctx, self.network, self.certificate.roots, carrierTestClientOptions{
		dohRoundTripper: self.doh,
		configure: func(settings *ClientStrategySettings) {
			settings.ConnectSettings.DialContextSettings.DialContext = self.dialTcp
			if self.configureStrategy != nil {
				self.configureStrategy(settings)
			}
		},
	})
	strategy.dialerShuffleRandom = &cellularDialerOrder{
		random: mathrand.New(mathrand.NewPCG(self.link.seed, cellularLabelKey("dialer order"))),
	}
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

// The draws of a strategy's dialer order on a seed's link: alike in every run,
// so a seed's dials take the dialers in one order, which decides more of a
// dial that makes one attempt at a time (net_http_dial_spare.go). Safe for
// concurrent use.
type cellularDialerOrder struct {
	stateLock sync.Mutex
	random    *mathrand.Rand
}

func (self *cellularDialerOrder) Float32() float32 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.random.Float32()
}

func (self *cellularDialerOrder) IntN(n int) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.random.IntN(n)
}

func (self *cellularDialerOrder) Shuffle(n int, swap func(i int, j int)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.random.Shuffle(n, swap)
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

// The budgets of a platform transport's first connection over each link with
// udp blocked and a cold DoH cache (cellularColdDoh), as at an app's first
// start on a network: the lookup's three round trips come ahead of the dial's
// three. Measured on 2026-12-11 over cellularBudgetSeeds: poor LTE median
// 2.1 s, at most 3.6 s; very poor median 6.8 s, at most 11.3 s. Each median
// budget is about 1.4 times its measure, and each limit is more than 1.6 times
// the worst seed.
func cellularColdLookupConnectBudgets() []cellularBudget {
	return []cellularBudget{
		{profile: cellularPoorLte(), median: 3 * time.Second, limit: 6 * time.Second},
		{profile: cellularVeryPoor(), median: 9500 * time.Millisecond, limit: 20 * time.Second},
	}
}

// A device on each link starts its platform transport, Auto as the apps run
// it, with udp blocked and a cold DoH cache: the lookup of the platform's name
// crosses the link three times before h1's tcp, tls and upgrade cross it three
// more. On the very poor link the strategy's fixed 5 s handshake timeout
// ended the attempts whose lookup had taken half of it with their tls about
// done, and only a later attempt, with the name cached, connected: a median of
// 5.2 to 6.3 s after h1's first tcp dial. The lookup takes none of the
// handshake's time now, and the handshake takes the round trips its tcp
// measured (http_upgrade_deadline.go), so the attempt that dials first
// connects: the median seed within five of the link's round trips and its
// jitter of h1's first tcp dial, for the three of tcp, tls and the upgrade and
// a lost segment's retransmission. The connections are within the link's
// budgets, as the median of the seeds and on each seed.
func TestCellularColdLookupH1ConnectsWithinBudget(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	resetBackendDegraded()
	defer resetBackendDegraded()
	for _, budget := range cellularColdLookupConnectBudgets() {
		profile := budget.profile.withUdp(cellularUdpBlocked)
		connects := []time.Duration{}
		sinceTcps := []time.Duration{}
		for _, seed := range cellularBudgetSeeds {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				front := newCellularFront(t, ctx, profile, seed)
				front.withColdDoh()
				transport := front.newTransport(ctx, TransportModeAuto)
				connectedAt, ok := cellularFirstConnect(transport, budget.limit)
				if !ok {
					t.Errorf("%s, seed %d: not connected within %s", profile.name, seed, budget.limit)
				} else if dials := front.dials(); len(dials) == 0 {
					t.Errorf("%s, seed %d: connected at %s with no tcp dial", profile.name, seed, connectedAt)
				} else {
					connects = append(connects, connectedAt)
					sinceTcps = append(sinceTcps, transport.startTime.Add(connectedAt).Sub(dials[0]))
				}
				front.close(t, transport, cancel)
			})
		}
		median := cellularMedian(connects)
		if budget.median < median {
			t.Errorf("%s: connected in a median %s, budget %s: %v", profile.name, median, budget.median, connects)
		}
		sinceTcp := cellularMedian(sinceTcps)
		if bound := 5*profile.rtt + profile.rttJitter; bound < sinceTcp {
			t.Errorf("%s: connected a median %s after h1's first tcp dial, want within %s: %v", profile.name, sinceTcp.Round(10*time.Millisecond), bound, sinceTcps)
		}
		t.Logf("%s: connected in a median %s, at most %s, a median %s after the first tcp dial", profile.name, median, slices.Max(connects), sinceTcp.Round(10*time.Millisecond))
	}
}

// TestCellularColdLookupH1ConnectsWithinBudget with the device's post quantum
// setting on and a bootstrap DoH server the user named whose key exchange is
// plain, as a user on a network that blocks the default servers has
// (withPostQuantumAndANamedDohServer): the named server answers the cold
// lookup of the platform's name, and the device connects within the same
// budgets. Before the user's resolvers were exempt from the hold (owner,
// 2026-12-15), the named server's request went out on the held client, whose
// dials found no DoH server, so no lookup was answered and no attempt
// connected.
func TestCellularColdLookupH1ConnectsWithinBudgetWithPostQuantumOn(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	resetBackendDegraded()
	defer resetBackendDegraded()
	for _, budget := range cellularColdLookupConnectBudgets() {
		profile := budget.profile.withUdp(cellularUdpBlocked)
		connects := []time.Duration{}
		for _, seed := range cellularBudgetSeeds {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				front := newCellularFront(t, ctx, profile, seed)
				front.withColdDoh()
				front.withPostQuantumAndANamedDohServer()
				transport := front.newTransport(ctx, TransportModeAuto)
				connectedAt, ok := cellularFirstConnect(transport, budget.limit)
				if !ok {
					t.Errorf("%s, seed %d: not connected within %s", profile.name, seed, budget.limit)
				} else {
					connects = append(connects, connectedAt)
				}
				front.close(t, transport, cancel)
			})
		}
		if len(connects) == 0 {
			continue
		}
		median := cellularMedian(connects)
		if budget.median < median {
			t.Errorf("%s: connected in a median %s, budget %s: %v", profile.name, median, budget.median, connects)
		}
		t.Logf("%s: connected in a median %s, at most %s", profile.name, median, slices.Max(connects))
	}
}

// A link whose round trip is a steady 2 s without loss, as a congested
// carrier's or a geostationary satellite's.
func cellularTwoSecondRoundTrip() cellularLinkProfile {
	profile := cellularPoorLte()
	profile.name = "2 s round trip"
	profile.rtt = 2 * time.Second
	profile.rttJitter = 0
	profile.loss = 0
	profile.queue = 4 * time.Second
	return profile
}

// Over a 2 s round trip h1's tcp, tls and upgrade take 6 s, past the
// strategy's fixed 5 s handshake timeout, which ended every attempt with the
// upgrade's answer on its way: h1 never connected, and only QUIC could. With
// udp blocked, h1 connects now on its first dial, its handshake's deadline
// eight of its tcp's round trips past the connect, and keeps its connection.
func TestCellularH1ConnectsOverATwoSecondRoundTrip(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	resetBackendDegraded()
	defer resetBackendDegraded()
	profile := cellularTwoSecondRoundTrip().withUdp(cellularUdpBlocked)
	// the three round trips, and one more for the jitter of the radio's rate
	limit := 4 * profile.rtt
	for _, seed := range cellularSeeds {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			front := newCellularFront(t, ctx, profile, seed)
			transport := front.newTransport(ctx, TransportModeAuto)
			connectedAt, ok := cellularFirstConnect(transport, 30*time.Second)
			switch {
			case !ok:
				t.Errorf("%s, seed %d: not connected within %s", profile.name, seed, 30*time.Second)
			case limit < connectedAt:
				t.Errorf("%s, seed %d: connected at %s, want within %s", profile.name, seed, connectedAt, limit)
			default:
				if dial := transport.transport.h1Progress.Value().generation; dial != 1 {
					t.Errorf("%s, seed %d: connected at %s on h1's dial %d, want its first", profile.name, seed, connectedAt, dial)
				}
				transport.watch(time.Minute)
				if len(transport.disconnectedTimes) != 0 {
					t.Errorf("%s, seed %d: the transport connected at %s lost its connection at %v", profile.name, seed, connectedAt, transport.disconnectedTimes)
				}
			}
			front.close(t, transport, cancel)
		})
	}
}

// A platform transport's h1 dial makes one attempt at a time
// (net_http_dial_spare.go). The strategy raced four of its five dialers at
// once for each dial: on each link four tcp dials and up to four upgrades,
// against the platform's admission limit of a carrier NAT's shared address,
// and four times the dial's bytes on the uplink. With udp blocked, so h1
// carries the device, the median seed now connects on one tcp dial, within the
// link's limit, and no attempt of any seed's dial starts beside one that has
// not stalled, nor beside two with a connection. How many attempts a dial
// makes in all has no such bound: each that ends is replaced, and one whose
// tcp stalls gives its place to the next and may still connect, so a seed that
// loses several handshakes sends the front more than two upgrades.
func TestCellularH1DialMakesOneAttemptAndAtMostASpare(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	resetBackendDegraded()
	defer resetBackendDegraded()
	for _, budget := range cellularTransportConnectBudgets() {
		profile := budget.profile.withUdp(cellularUdpBlocked)
		tcpDialCounts := []time.Duration{}
		for _, seed := range cellularBudgetSeeds {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				front := newCellularFront(t, ctx, profile, seed)
				transport := front.newTransport(ctx, TransportModeAuto)
				connectedAt, ok := cellularFirstConnect(transport, budget.limit)
				if !ok {
					t.Errorf("%s, seed %d: not connected within %s", profile.name, seed, budget.limit)
				} else {
					connectTime := transport.startTime.Add(connectedAt)
					tcpDialCount := 0
					for _, dialStart := range front.dials() {
						if dialStart.Before(connectTime) {
							tcpDialCount += 1
						}
					}
					for _, pacingError := range front.h1DialPacingErrors(connectTime, transport.transport.settings.H1DialSpareMinTimeout) {
						t.Errorf("%s, seed %d: the dial that connected at %s: %s", profile.name, seed, connectedAt, pacingError)
					}
					// a count, as the median's measure
					tcpDialCounts = append(tcpDialCounts, time.Duration(tcpDialCount))
				}
				front.close(t, transport, cancel)
			})
		}
		if count := cellularMedian(tcpDialCounts); count != 1 {
			t.Errorf("%s: the median seed made %d tcp dials to connect, want 1: %v", profile.name, count, tcpDialCounts)
		}
	}
}

// h1's progress on a transport from an instant on
// (transport_h1_dial_progress.go).
type cellularH1Progress struct {
	time     time.Time
	progress h1DialProgress
}

// Records h1's progress on the transport each time it changes, until ctx
// ends, and returns what it recorded so far, in order. Call inside the
// bubble.
func cellularWatchH1Progress(ctx context.Context, transport *PlatformTransport) func() []cellularH1Progress {
	var stateLock sync.Mutex
	progresses := []cellularH1Progress{}
	go func() {
		for {
			progress, notify := transport.h1Progress.Get()
			func() {
				stateLock.Lock()
				defer stateLock.Unlock()
				progresses = append(progresses, cellularH1Progress{time: time.Now(), progress: progress})
			}()
			select {
			case <-ctx.Done():
				return
			case <-notify:
			}
		}
	}()
	return func() []cellularH1Progress {
		stateLock.Lock()
		defer stateLock.Unlock()
		return slices.Clone(progresses)
	}
}

// The first instant before windowEnd at which an h1 dial stalled before its
// refusal came back, zero for none: at which the h3 carriers' wait on the dial
// in flight ended (h1StallTime), before h1's progress next changed and before
// the dial's first refusal reached the device, the first to reach it after the
// dial began. A refusal ends its dial, and the next dial begins at that
// instant at the earliest. A dial that goes on past its refusal, as one that
// raced the refused upgrade round after round did, stalls only before it.
func cellularH1StallBeforeRefusal(transport *PlatformTransport, progresses []cellularH1Progress, refusalArrivals []time.Time, windowEnd time.Time) time.Time {
	for i, progress := range progresses {
		if !progress.progress.dialing {
			continue
		}
		stallTime, ok := transport.h1StallTime(progress.progress, progress.time)
		if !ok {
			continue
		}
		// a wait that reads a stall already past ends at once
		stallTime = laterTime(stallTime, progress.time)
		if !stallTime.Before(windowEnd) || i+1 < len(progresses) && !stallTime.Before(progresses[i+1].time) {
			continue
		}
		refusalIndex := slices.IndexFunc(refusalArrivals, func(arrivalTime time.Time) bool {
			return arrivalTime.After(progress.progress.dialTime)
		})
		if 0 <= refusalIndex && !stallTime.Before(refusalArrivals[refusalIndex]) {
			continue
		}
		return stallTime
	}
	return time.Time{}
}

// The seeds the refused cases run: enough draws of each link that h1's dial
// stalls before its refusal on some of them, on poor LTE too. In 43 runs on
// 2026-12-12 it stalled so on 0 to 4 of a poor LTE case's seeds, 39 in most
// runs and 3, 6, 12, 15, 21, 23, 41 or 60 in some, and on 15 to 37 of a very
// poor case's. Which seeds varies from run to run: the dialer that dials
// first may split its tls hello at random points (net_resilient.go), so the
// segments a seed's dial sends, and the losses they draw, differ.
var cellularRefusedSeeds = func() []uint64 {
	seeds := []uint64{}
	for seed := uint64(1); seed <= 64; seed += 1 {
		seeds = append(seeds, seed)
	}
	return seeds
}()

// The platform's admission limit refuses every h1 upgrade from the device's
// carrier NAT address for its window's first 10 s, with 429, with a
// Retry-After and without, while udp passes. A 429 is the platform's answer,
// so no failure of h1 on the network (transport_retry_after.go): it ends h1's
// dial, and Auto's h3 carriers, which wait on h1's dials
// (transport_h1_dial_progress.go), wait on its next one, due when the
// refusal's wait ends, while the transport reads refused. Before, a refusal
// with Retry-After marked h1 failed, and one without was raced round after
// round, a stall to the carriers: on poor LTE QUIC connected beside the
// refused h1 on every seed, 2 to 3 s in, against the same address's limits,
// and the transport never read refused. Now no refusal marks h1 failed, and
// no refusal starts QUIC: within the window the device sends QUIC's first
// datagram only once a dial stalled before its refusal came back, where the
// carriers start beside it as they would unrefused, its tcp or its tls and
// upgrade not done within their budgets (h1StallTime), at least 2 s each;
// QUIC may then carry the transport. On poor LTE a dial stalls so when its
// tls loses a segment twice, 1.5 s of retransmissions, and on the very poor
// link more often (cellularRefusedSeeds). On a seed whose dials did not
// stall, no QUIC datagram is sent within the window, the transport reads
// refused while h1 waits out a refusal, and h1 connects once the window and
// its wait end.
func TestCellularRefusedH1DialStartsNoQuic(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	for _, budget := range cellularTransportConnectBudgets() {
		for _, withoutRetryAfter := range []bool{false, true} {
			stalledSeeds := []uint64{}
			for _, seed := range cellularRefusedSeeds {
				resetBackendDegraded()
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					front := newCellularFront(t, ctx, budget.profile, seed)
					windowEnd := time.Now().Add(10 * time.Second)
					if withoutRetryAfter {
						front.refuseWithoutRetryAfterUntil(windowEnd)
					} else {
						front.refuseUntil(windowEnd)
					}
					transport := front.newTransport(ctx, TransportModeAuto)
					progresses := cellularWatchH1Progress(ctx, transport.transport)
					name := fmt.Sprintf("%s, seed %d, Retry-After %t", budget.profile.name, seed, !withoutRetryAfter)
					refused := false
					failed := false
					pollStep := 100 * time.Millisecond
					for time.Now().Before(windowEnd) {
						transport.watch(pollStep)
						refused = refused || transport.transport.State() == PlatformTransportStateRefused
						progress, _ := transport.transport.h1Progress.Get()
						failed = failed || progress.failed
					}
					if failed {
						t.Errorf("%s: a refusal marked h1 failed", name)
					}
					h1Progresses := progresses()
					stallTime := cellularH1StallBeforeRefusal(transport.transport, h1Progresses, front.refusalArrivals(), windowEnd)
					stalled := !stallTime.IsZero()
					// h1 waited out a refusal within the window for two polls
					// of the state at least: the reconnect timer can leave a
					// refusal's wait shorter than a poll, as after a slow dial
					waited := slices.ContainsFunc(h1Progresses, func(progress cellularH1Progress) bool {
						return !progress.progress.dialing && 2*pollStep <= earlierTime(progress.progress.dueTime, windowEnd).Sub(progress.time)
					})
					if stalled {
						stalledSeeds = append(stalledSeeds, seed)
					}
					quicStartTime := front.quicStart()
					switch {
					case quicStartTime.IsZero() || !quicStartTime.Before(windowEnd):
					case !stalled:
						t.Errorf("%s: QUIC started at %s, with no h1 dial stalled before its refusal came back", name, quicStartTime.Sub(transport.startTime))
					case quicStartTime.Before(stallTime):
						t.Errorf("%s: QUIC started at %s, before h1's dial stalled at %s", name, quicStartTime.Sub(transport.startTime), stallTime.Sub(transport.startTime))
					}
					if !stalled && waited && !refused {
						t.Errorf("%s: never read refused within the window, while h1 waited out a refusal", name)
					}
					// the window, then the refusal's wait, or the backoff of
					// the refusals without one
					bound := 40*time.Second + budget.limit
					if connectedAt, ok := cellularFirstConnect(transport, bound); !ok {
						t.Errorf("%s: not connected within %s after the window", name, bound)
					} else if !stalled && connectedAt < 10*time.Second {
						t.Errorf("%s: connected at %s, within the window", name, connectedAt)
					}
					front.close(t, transport, cancel)
				})
			}
			t.Logf("%s, Retry-After %t: h1's dial stalled before its refusal on seeds %v", budget.profile.name, !withoutRetryAfter, stalledSeeds)
		}
	}
	resetBackendDegraded()
}

// The platform refuses every h1 upgrade for 30 s with 429 and no Retry-After,
// as a limit in front of it may, and the transport, h1 alone, dials into the
// refusals again and again. Each is the platform's answer, so the backend is
// reachable: none counts toward the degraded gate, where
// backendDegradedFailThreshold failures in a row read as the backend's outage
// and hold every contract request and the window's growth, and the transport
// reads refused while it waits each out by its backoff. Each refusal ends its
// dial, so the platform hears an upgrade a dial: 3 to 5 within the window. Before,
// each dial counted toward the gate, never read refused, and raced its routes
// round after round into the refusals: 17 to 24 upgrades within the window.
func TestCellularRepeatedH1RefusalsAreNoBackendFailure(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	for _, budget := range cellularTransportConnectBudgets() {
		for _, seed := range cellularSeeds {
			resetBackendDegraded()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				front := newCellularFront(t, ctx, budget.profile, seed)
				windowEnd := time.Now().Add(30 * time.Second)
				front.refuseWithoutRetryAfterUntil(windowEnd)
				transport := front.newTransport(ctx, TransportModeH1)
				refused := false
				maxFails := int64(0)
				for time.Now().Before(windowEnd) {
					transport.watch(100 * time.Millisecond)
					refused = refused || transport.transport.State() == PlatformTransportStateRefused
					maxFails = max(maxFails, int64(consecutiveBackendFails.Load()))
				}
				refusalCount := 0
				for _, upgrade := range front.upgradeRequests() {
					if upgrade.refused {
						refusalCount += 1
					}
				}
				if refusalCount < backendDegradedFailThreshold {
					t.Fatalf("%s, seed %d: %d refusals within the window, want at least %d", budget.profile.name, seed, refusalCount, backendDegradedFailThreshold)
				}
				if 8 < refusalCount {
					t.Errorf("%s, seed %d: the platform refused %d upgrades within the window, want one a dial, its backoff apart", budget.profile.name, seed, refusalCount)
				}
				if maxFails != 0 || isBackendDegraded() {
					t.Errorf("%s, seed %d: the refusals counted %d backend failures, degraded %t", budget.profile.name, seed, maxFails, isBackendDegraded())
				}
				if !refused {
					t.Errorf("%s, seed %d: never read refused within the window", budget.profile.name, seed)
				}
				// the backoff after the window's refusals
				bound := 60*time.Second + budget.limit
				if _, ok := cellularFirstConnect(transport, bound); !ok {
					t.Errorf("%s, seed %d: not connected within %s after the window", budget.profile.name, seed, bound)
				}
				front.close(t, transport, cancel)
			})
		}
	}
	resetBackendDegraded()
}

// When each ping sent at the given times reaches the far end of the profile's
// link, both from the start of the run.
func cellularPingArrivals(t *testing.T, profile cellularLinkProfile, seed uint64, pingTimes []time.Duration) []time.Duration {
	t.Helper()
	link := newCellularLink(t.Context(), profile, seed)
	start := time.Now()
	arrivals := make([]time.Duration, 0, len(pingTimes))
	for i, pingTime := range pingTimes {
		packet := cellularLonePacket(cellularMix(uint64(i) + 1))
		arrival, lost := link.transmit(cellularUp, cellularTcpHeaderByteCount+16, packet, start.Add(pingTime))
		if lost {
			t.Fatalf("%s, seed %d: ping %d was lost, want a link without loss", profile.name, seed, i)
		}
		arrivals = append(arrivals, arrival.Sub(start))
	}
	return arrivals
}

// A phone that naps in a slow cell. Its pings lie further apart than the radio
// stays awake, so each waits for a wake-up of its own beside the link's delay,
// and still reaches the platform within the read limit of the one before. The
// time between two pings, HostSleepPingTimeout and the nap that crosses it, is
// the client's, and this is what it leaves for the link: at least as much again
// as the slowest wake-up and crossing take. Without the notices the same naps
// leave the platform waiting past its limit. The links lose nothing here: a ping
// that is lost is not covered, since tcp's own timer, which sends it again,
// stands still too while the phone sleeps.
func TestCellularNapsKeepWithinTheReadLimit(t *testing.T) {
	const probeCount = 120
	end := probeCount * (napTestAwake + napTestAsleep)
	settings := DefaultPlatformTransportSettings()
	for _, base := range cellularProfiles() {
		profile := base.withRadioWake().withoutRandomLoss()
		slowest := profile.wakeMax + (profile.rtt+profile.rttJitter)/2
		for _, seed := range cellularSeeds {
			longestUnnoticed := time.Duration(0)
			for phase := time.Duration(0); phase < settings.PingTimeout; phase += time.Second {
				pingTimes, _ := runNappingPingPacer(t, phase, true, napTestAsleep, probeCount)
				if longest := longestPingGap(cellularPingArrivals(t, profile, seed, pingTimes), end); napTestPlatformReadTimeout <= longest+slowest {
					t.Errorf("%s, seed %d, phase %s: %s between two pings at the platform, want its %s limit with %s to spare", profile.name, seed, phase, longest, napTestPlatformReadTimeout, slowest)
				}
				pingTimes, _ = runNappingPingPacer(t, phase, false, napTestAsleep, probeCount)
				longestUnnoticed = max(longestUnnoticed, longestPingGap(cellularPingArrivals(t, profile, seed, pingTimes), end))
			}
			if longestUnnoticed < napTestPlatformReadTimeout {
				t.Errorf("%s, seed %d: without the notices the longest wait was %s: these naps do not show the fault", profile.name, seed, longestUnnoticed)
			}
		}
	}
}
