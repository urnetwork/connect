package connect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/quic-go/v2026/testutils/simnet"
)

// A phone's Auto transport on a link of a 1.5 s round trip (cellular-1210
// §2.5): its h3 carriers wait on h1's progress (transport_h1_dial_progress.go)
// instead of starting 2 s into every h1 dial. Each test runs the production
// dialers over the in-memory network of the dns carrier tests
// (dns_carrier_network_test.go), on a synctest clock. Here the network's tcp
// takes a round trip to connect and half of one each way, and its udp half of
// one each way. Nothing opens a socket.

// A phone's round trip on a poor cellular link.
const slowLinkRoundTrip = 1500 * time.Millisecond

// A tcp dial of the h1 front over a link of the round trip: the connect takes
// a round trip, each direction delivers what was written half a round trip
// later, in order, and the front's first answer a further round trip later, as
// a tls handshake's own round trip delays an upgrade's answer. A nil front
// blackholes every dial.
func slowLinkDialTcp(h1Front *carrierTestH1Front, roundTrip time.Duration) DialContextFunction {
	return func(ctx context.Context, _ string, _ string) (net.Conn, error) {
		if h1Front == nil {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(roundTrip):
		}
		frontConn := h1Front.dial()
		clientConn, linkConn := net.Pipe()
		go slowLinkCopy(linkConn, frontConn, roundTrip/2, 0)
		go slowLinkCopy(frontConn, linkConn, roundTrip/2, roundTrip)
		return clientConn, nil
	}
}

// Copies what src reads to dst, delay after each read, and the first read a
// further firstDelay later, in order. Closes dst once src ends, and src once
// dst refuses a write.
func slowLinkCopy(src net.Conn, dst net.Conn, delay time.Duration, firstDelay time.Duration) {
	type slowLinkChunk struct {
		data        []byte
		deliverTime time.Time
	}
	chunks := make(chan slowLinkChunk, 1024)
	go func() {
		defer close(chunks)
		extraDelay := firstDelay
		for {
			buffer := make([]byte, 16*1024)
			n, err := src.Read(buffer)
			if 0 < n {
				chunks <- slowLinkChunk{data: buffer[:n], deliverTime: time.Now().Add(delay + extraDelay)}
				extraDelay = 0
			}
			if err != nil {
				return
			}
		}
	}()
	defer dst.Close()
	for chunk := range chunks {
		time.Sleep(time.Until(chunk.deliverTime))
		if _, err := dst.Write(chunk.data); err != nil {
			src.Close()
			for range chunks {
			}
			return
		}
	}
}

// How a slow link differs from one that passes everything.
type slowLinkOptions struct {
	// the link drops every datagram
	udpBlocked bool
	// the link blackholes every tcp dial
	tcpBlocked bool
	// the transport's Auto modes; nil for production's
	modePreferences map[TransportMode]int
	// a lost connection's re-dial spread, which the transport draws at its
	// longest; zero for none
	reconnectJitter time.Duration
	// the link's round trip; zero for slowLinkRoundTrip
	roundTrip time.Duration
	// the latest a slow link's round trips extend h1's dial deadline to, from
	// its start (H1DialMaxTimeout); zero for production's
	h1DialMaxTimeout time.Duration
}

// A phone on a slow link: h1's front behind the link's tcp, direct H3 on 443
// and the dns carriers' whodis on 53 behind its udp, and the phone's window
// transport.
type slowLinkPath struct {
	network     *carrierTestNetwork
	h1Front     *carrierTestH1Front
	h3Front     *carrierTestFront
	whodisFront *carrierTestFront
	settings    *PlatformTransportSettings
	transport   *carrierTestTransport
	startTime   time.Time

	stateLock sync.Mutex
	// when the first datagram to each port of the fronts was sent, from the
	// start, delivered or not
	firstSentTimes map[int]time.Duration
}

func newSlowLinkPath(t *testing.T, ctx context.Context, options slowLinkOptions) *slowLinkPath {
	t.Helper()
	path := &slowLinkPath{
		startTime:      time.Now(),
		firstSentTimes: map[int]time.Duration{},
	}
	roundTrip := options.roundTrip
	if roundTrip <= 0 {
		roundTrip = slowLinkRoundTrip
	}
	path.network = newCarrierTestNetwork(roundTrip / 2)
	path.network.setShape(func(packet *simnet.Packet) []time.Duration {
		if frontAddr, ok := carrierTestFrontAddr(packet.To); ok {
			path.noteSent(frontAddr.Port)
		}
		if options.udpBlocked {
			return nil
		}
		return []time.Duration{roundTrip / 2}
	})
	certificate := newCarrierTestSpaceCertificate(t)
	path.whodisFront = newCarrierTestFront(t, path.network, DefaultDnsPort, certificate, carrierTestFrontOptions{whodis: true})
	path.h3Front = newCarrierTestFront(t, path.network, 443, certificate, carrierTestFrontOptions{})
	if !options.tcpBlocked {
		path.h1Front = &carrierTestH1Front{}
	}
	strategy := newCarrierTestStrategy(ctx, path.network, certificate.roots, carrierTestClientOptions{
		configure: func(settings *ClientStrategySettings) {
			settings.ConnectSettings.DialContextSettings.DialContext = slowLinkDialTcp(path.h1Front, roundTrip)
		},
	})
	path.settings = newSlowLinkPhoneSettings(path.network, certificate.roots)
	path.settings.ModePreferences = options.modePreferences
	if 0 < options.h1DialMaxTimeout {
		path.settings.H1DialMaxTimeout = options.h1DialMaxTimeout
	}
	if 0 < options.reconnectJitter {
		path.settings.ReconnectJitter = options.reconnectJitter
		path.settings.reconnectJitterForTest = func(maxJitter time.Duration) time.Duration { return maxJitter }
	}
	path.transport = newCarrierTestTransport(ctx, strategy, path.settings, TransportModeAuto)
	return path
}

// The settings of a phone's window transport on the network: production's,
// with the phone's memory policy at a 64 MiB target as the sdk applies it,
// and the network's endpoints.
func newSlowLinkPhoneSettings(network *carrierTestNetwork, roots *x509.CertPool) *PlatformTransportSettings {
	settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(mib(64))
	ApplyMobilePlatformTransportMemoryPolicy(settings, mib(64))
	settings.Log = NewNoopLogger()
	settings.AltUrl = "https://" + carrierTestAltHost
	settings.DnsPumpHost = ""
	// the front speaks WebSocket alone
	settings.EnableH1Plus = false
	settings.QuicTlsConfig = &tls.Config{RootCAs: roots}
	settings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) { return network.dial(), nil }
	return settings
}

func (self *slowLinkPath) noteSent(port int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if _, ok := self.firstSentTimes[port]; !ok {
		self.firstSentTimes[port] = time.Since(self.startTime)
	}
}

// When the first datagram to the port was sent, from the start, and whether
// one was.
func (self *slowLinkPath) firstSentTime(port int) (time.Duration, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	sentTime, ok := self.firstSentTimes[port]
	return sentTime, ok
}

// The datagrams sent to every QUIC port of the fronts so far: direct H3's, and
// the dns carriers'.
func (self *slowLinkPath) quicSentCount() int {
	return self.network.sentCount(443) + self.network.sentCount(DefaultDnsPort) + self.network.sentCount(DefaultWhodisPort)
}

// The modes other than h1 that carry the transport now.
func (self *slowLinkPath) lowerCarriers() []TransportMode {
	available, _ := self.transport.transport.modesAvailable()
	modes := []TransportMode{}
	for mode, ok := range available {
		if ok && mode != TransportModeH1 {
			modes = append(modes, mode)
		}
	}
	return modes
}

// Waits on the clock's 10 ms until h1 carries a connection that the front
// upgraded after its first connectCount, at most bound. Returns how long it
// took, and whether it did.
func (self *slowLinkPath) waitH1Back(connectCount int, bound time.Duration) (time.Duration, bool) {
	startTime := time.Now()
	for time.Since(startTime) <= bound {
		if mode, _ := self.transport.transport.activeMode(); mode == TransportModeH1 && connectCount < self.h1Front.connectCount() {
			return time.Since(startTime), true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return time.Since(startTime), false
}

// Closes the transport and the fronts and joins what they own.
func (self *slowLinkPath) close(t *testing.T, cancel context.CancelFunc) {
	t.Helper()
	self.transport.close(t)
	carrierTestCancelAndWait(cancel)
	if self.h1Front != nil {
		self.h1Front.close()
	}
	self.h3Front.close()
	self.whodisFront.close()
	if stats := self.settings.PlatformTransportBudget.Stats(); stats.UsedByteCount != 0 {
		t.Errorf("the closed transport kept %d bytes", stats.UsedByteCount)
	}
}

// The first h1 dial of a phone at a 1.5 s round trip connects in three round
// trips, its tcp and its upgrade behind tls's round trip, inside its budget. No
// QUIC carrier dials beside it, then or after. Before, direct H3 started 2 s
// in, while h1's tls ran, and the dns carriers 4 s in.
func TestSlowLinkPhoneDialsNoQuicBesideAFirstH1Dial(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		path := newSlowLinkPath(t, ctx, slowLinkOptions{})
		path.transport.watch(30 * time.Second)
		connectTimes := path.transport.connectedTimes
		if len(connectTimes) != 1 || len(path.transport.disconnectedTimes) != 0 ||
			connectTimes[0] < 3*slowLinkRoundTrip || 3*slowLinkRoundTrip+time.Second < connectTimes[0] {
			t.Errorf("connected at %v and lost at %v, want once at three round trips", connectTimes, path.transport.disconnectedTimes)
		}
		if sent := path.quicSentCount(); sent != 0 {
			t.Errorf("QUIC was sent %d datagrams beside an h1 dial inside its budget", sent)
		}
		if mode, _ := path.transport.transport.activeMode(); mode != TransportModeH1 {
			t.Errorf("the active mode is %s", mode)
		}
		path.close(t, cancel)
	})
}

// The front ends h1's connection with no network change, as a server that
// restarts or drains does, and h1 dials again at the end of its longest re-dial
// spread. No QUIC carrier dials meanwhile, and none is left beside h1 once it
// is back. Before, direct H3 dialed at once while h1 waited out its spread,
// carried the gap, and then drained beside h1 for 30 to 60 s.
func TestSlowLinkPhoneLeavesNoQuicCarrierBesideAReturnedH1(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reconnectJitter := DefaultPlatformTransportSettings().ReconnectJitter
		path := newSlowLinkPath(t, ctx, slowLinkOptions{reconnectJitter: reconnectJitter})
		path.transport.watch(30 * time.Second)
		if mode, _ := path.transport.transport.activeMode(); mode != TransportModeH1 {
			t.Fatalf("before: the active mode is %s", mode)
		}

		sentCount := path.quicSentCount()
		connectCount := path.h1Front.connectCount()
		path.h1Front.drop()
		backTimeout, back := path.waitH1Back(connectCount, reconnectJitter+3*slowLinkRoundTrip+2*time.Second)
		if !back {
			t.Fatalf("h1 was not back %s after the front ended it", backTimeout)
		}
		time.Sleep(time.Second)
		if modes := path.lowerCarriers(); len(modes) != 0 {
			t.Errorf("%v still carried 1 s after h1 was back, %s after the front ended h1", modes, backTimeout)
		}
		if sent := path.quicSentCount() - sentCount; sent != 0 {
			t.Errorf("QUIC was sent %d datagrams while h1 dialed again", sent)
		}
		path.close(t, cancel)
	})
}

// A network change on the slow link: h1 dials the new path at once and
// connects in three round trips, and no QUIC carrier dials beside it. Before,
// direct H3 started 2 s after the change, while h1's tls ran.
func TestSlowLinkPhoneDialsNoQuicBesideH1AfterANetworkChange(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		path := newSlowLinkPath(t, ctx, slowLinkOptions{})
		path.transport.watch(30 * time.Second)
		if mode, _ := path.transport.transport.activeMode(); mode != TransportModeH1 {
			t.Fatalf("before: the active mode is %s", mode)
		}

		sentCount := path.quicSentCount()
		connectCount := path.h1Front.connectCount()
		path.transport.transport.Kick()
		backTimeout, back := path.waitH1Back(connectCount, 3*slowLinkRoundTrip+2*time.Second)
		if !back {
			t.Fatalf("h1 was not back %s after the network change", backTimeout)
		}
		path.transport.watch(30 * time.Second)
		if sent := path.quicSentCount() - sentCount; sent != 0 {
			t.Errorf("QUIC was sent %d datagrams while h1 dialed the new path", sent)
		}
		if modes := path.lowerCarriers(); len(modes) != 0 {
			t.Errorf("%v carried beside h1 after the network change", modes)
		}
		path.close(t, cancel)
	})
}

// When the phone's first h1 connect, with nothing else on the path, is the
// moment the transport first connected.
func slowLinkFirstConnectTime(t *testing.T, options slowLinkOptions) (time.Duration, int) {
	t.Helper()
	MessagePoolReturn(MessagePoolGet(1))
	var connectTime time.Duration
	var sentCount int
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		path := newSlowLinkPath(t, ctx, options)
		path.transport.watch(30 * time.Second)
		if len(path.transport.connectedTimes) != 1 {
			t.Fatalf("connected at %v and lost at %v", path.transport.connectedTimes, path.transport.disconnectedTimes)
		}
		if mode, _ := path.transport.transport.activeMode(); mode != TransportModeH1 {
			t.Errorf("the active mode is %s", mode)
		}
		connectTime = path.transport.connectedTimes[0]
		sentCount = path.quicSentCount()
		path.close(t, cancel)
	})
	return connectTime, sentCount
}

// Where the link drops every datagram, h1 connects as soon as a transport
// that offers h1 alone does, and no QUIC carrier spends a datagram on the
// link.
func TestSlowLinkPhoneConnectsH1WithNoDelayWhereUdpIsBlocked(t *testing.T) {
	aloneTime, _ := slowLinkFirstConnectTime(t, slowLinkOptions{
		modePreferences: map[TransportMode]int{TransportModeH1: 1},
	})
	blockedTime, sentCount := slowLinkFirstConnectTime(t, slowLinkOptions{udpBlocked: true})
	if blockedTime != aloneTime {
		t.Errorf("h1 connected at %s where udp is blocked, and at %s offered alone", blockedTime, aloneTime)
	}
	if sentCount != 0 {
		t.Errorf("QUIC was sent %d datagrams on a link that drops them beside a working h1", sentCount)
	}
}

// Where the link blackholes tcp, h1's dial reports no connection, and direct H3
// dials once h1's tcp has had its budget, the 2 s floor with no round trip
// measured yet, and its pacing; it carries the transport a QUIC handshake and
// an auth exchange later.
func TestSlowLinkPhoneStartsQuicWhereH1IsBlocked(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		path := newSlowLinkPath(t, ctx, slowLinkOptions{tcpBlocked: true})
		path.transport.watch(30 * time.Second)
		bound := path.settings.ModeInitialDelay + path.transport.transport.clientStrategy.settings.MaxNextConnectDelay
		if sentTime, ok := path.firstSentTime(443); !ok || bound < sentTime {
			t.Errorf("direct H3 first sent at %s (%t), want within %s", sentTime, ok, bound)
		}
		connectTimes := path.transport.connectedTimes
		if connectBound := bound + 2*slowLinkRoundTrip + time.Second; len(connectTimes) == 0 || connectBound < connectTimes[0] {
			t.Errorf("connected at %v, want first within %s", connectTimes, connectBound)
		}
		if mode, _ := path.transport.transport.activeMode(); mode != TransportModeH3 {
			t.Errorf("the active mode is %s", mode)
		}
		path.close(t, cancel)
	})
}

// An h1 dial whose tls and upgrade cannot end before its deadline does not
// hold the carriers. The deadline scales with the round trip its tcp measured,
// to at most H1DialMaxTimeout from its start (http_upgrade_deadline.go), so with
// production's 15 s only a round trip of seconds misses it
// (TestWaitH1DialProgressStartsTheCarriersAtAStall), and at 1.8 s h1 makes it.
// Here the round trips extend it no further than the strategy's 5 s handshake
// timeout, the deadline every dial had before: at a 1.8 s round trip h1's tcp
// connects inside its budget, but its tls and upgrade would end at 5.4 s, past
// that deadline, where it fails. Direct H3 dials once the tcp connected and its
// pacing allows, before that deadline, as it dialed 2 s in before, and carries
// the transport.
func TestSlowLinkPhoneStartsQuicWhereH1CannotMakeItsDeadline(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		const roundTrip = 1800 * time.Millisecond
		path := newSlowLinkPath(t, ctx, slowLinkOptions{
			roundTrip:        roundTrip,
			h1DialMaxTimeout: DefaultClientStrategySettings().HandshakeTimeout,
		})
		path.transport.watch(30 * time.Second)
		bound := roundTrip + path.transport.transport.clientStrategy.settings.MaxNextConnectDelay
		if sentTime, ok := path.firstSentTime(443); !ok || bound < sentTime {
			t.Errorf("direct H3 first sent at %s (%t), want within %s", sentTime, ok, bound)
		}
		connectTimes := path.transport.connectedTimes
		if connectBound := bound + 2*roundTrip + time.Second; len(connectTimes) == 0 || connectBound < connectTimes[0] {
			t.Errorf("connected at %v, want first within %s", connectTimes, connectBound)
		}
		path.close(t, cancel)
	})
}
