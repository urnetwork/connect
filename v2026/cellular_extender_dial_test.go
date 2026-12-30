package connect

// cellular_extender_dial_test.go -- how long one try of an h1 dial through an
// extender may take on a slow link, a part of the cellular suite
// (cellular_test.go). Such a try needs four round trips over the extender's QUIC
// connection: that connection's handshake, the extender's answer, the platform's
// tls and the upgrade. Its time follows the round trip that the QUIC handshake
// measured, as over tcp (http_upgrade_deadline.go).
//
// The line delivers every datagram after half a round trip, except those the case
// names, so nothing here is drawn at random. Its clock is synctest's. No tcp
// crosses it, and the phone's transports know only their extender.

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"
	"github.com/urnetwork/quic-go/v2026/testutils/simnet"
)

type extenderDialLineOptions struct {
	roundTrip      time.Duration
	connectMode    ExtenderConnectMode
	transportCount int
	// whether the line loses a datagram of the extender's to the try, sent now;
	// nil for none
	loses func(try *extenderDialTry, now time.Time) bool
	// the extender refuses every request with 429 and a Retry-After of this;
	// zero for an extender that relays
	retryAfter time.Duration
}

// One try of a dial through the extender, from its socket's opening to its close.
// Zero times are for not yet.
type extenderDialTry struct {
	startTime time.Time
	endTime   time.Time
	// when the extender first sent something to it
	answerTime time.Time
	// when the platform read the upgrade that came through the extender
	upgradeTime time.Time
}

// The phone's tries over the line. Safe for concurrent use.
type extenderDialLine struct {
	options extenderDialLineOptions

	stateLock sync.Mutex
	// in their order
	tries []*extenderDialTry
	// by the port of the phone's socket
	portTries map[int]*extenderDialTry
	// when a transport connected, in order
	connectTimes []time.Time
}

// Runs a phone of 32 MiB, whose transports all dial h1, for the duration.
func runExtenderDialLine(t *testing.T, options extenderDialLineOptions, duration time.Duration, test func(t *testing.T, line *extenderDialLine)) {
	t.Helper()
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		line := &extenderDialLine{
			options:   options,
			portTries: map[int]*extenderDialTry{},
		}
		network := newCarrierTestNetwork(options.roundTrip / 2)
		network.setShape(line.shape)
		certificate := newCarrierTestSpaceCertificate(t)
		serverTlsConfig := &tls.Config{Certificates: []tls.Certificate{certificate.certificate}}
		h1Front := &carrierTestH1Front{}

		extenderPort := 443
		if options.connectMode == ExtenderConnectModeDns {
			extenderPort = 4053
		}
		extenderSocket := network.listen(&net.UDPAddr{IP: leaseTestExtenderIp, Port: extenderPort})
		served := net.PacketConn(extenderSocket)
		closeServed := func() {}
		if options.connectMode == ExtenderConnectModeDns {
			// as the extender's dns carrier (extender/extender.go)
			translationSettings := DefaultPacketTranslationSettings()
			translationSettings.Log = NewNoopLogger()
			translationSettings.DnsTlds = [][]byte{[]byte(DefaultExtenderDnsTld)}
			translation, err := NewPacketTranslation(ctx, PacketTranslationModeDecode53, extenderSocket, translationSettings)
			if err != nil {
				t.Fatal(err)
			}
			served = translation
			closeServed = func() { translation.Close() }
		}
		extender := &http3.Server{
			TLSConfig: http3.ConfigureTLSConfig(serverTlsConfig),
			// as the extender's carrier listener
			QUICConfig: &quic.Config{
				MaxIdleTimeout:    30 * time.Second,
				InitialPacketSize: H3InitialPacketByteCount,
			},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if 0 < options.retryAfter {
					w.Header().Set("Retry-After", strconv.Itoa(int(options.retryAfter/time.Second)))
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				try := line.tryOf(r.RemoteAddr)
				relayLeaseTestCarrier(w, r, func() net.Conn {
					client, peer := net.Pipe()
					h1Front.workers.Add(1)
					go func() {
						defer h1Front.workers.Done()
						h1Front.serve(&extenderDialPlatformConn{
							Conn:      tls.Server(peer, serverTlsConfig),
							onRequest: func() { line.noteUpgrade(try) },
						})
					}()
					return client
				})
			}),
		}
		workers := sync.WaitGroup{}
		workers.Add(1)
		go func() {
			defer workers.Done()
			extender.Serve(served)
		}()

		strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{
			configure: func(settings *ClientStrategySettings) {
				settings.EnableNormal = false
				settings.EnableResilient = false
				settings.ConnectSettings.TlsConfig = &tls.Config{InsecureSkipVerify: true}
				settings.ExtenderConfigs = []*ExtenderConfig{{
					Profile: ExtenderProfile{ConnectMode: options.connectMode, Port: extenderPort},
					Ip:      netip.MustParseAddr(leaseTestExtenderIp.String()),
				}}
				settings.ConnectSettings.DialContextSettings.PacketConnFactory = func(ctx context.Context) (net.PacketConn, error) {
					socket := network.dial().(*carrierTestSocket)
					if h1ExtenderDialFrom(ctx) != nil {
						line.start(socket)
					}
					return socket, nil
				}
			},
		})

		target := mib(32)
		settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(target)
		ApplyMobilePlatformTransportMemoryPolicy(settings, target)
		settings.PlatformTransportBudget = NewMobilePlatformTransportBudgetForMemoryTarget(target)
		// a phone's ledger of dials is a thirty-second of its target (the sdk's
		// connectLedgerTargetFraction)
		settings.DialMemoryBudget = NewTransferMemoryBudget(target / 32)
		settings.Log = NewNoopLogger()
		settings.EnableH1Plus = false
		settings.SendRouteObserver = func(_ Transport, _ Route, connected bool) {
			if connected {
				line.noteConnect()
			}
		}
		transports := []*PlatformTransport{}
		for i := range options.transportCount {
			transportSettings := *settings
			transports = append(transports, NewPlatformTransportWithTargetMode(
				ctx,
				strategy,
				NewRouteManagerWithLogger(ctx, strconv.Itoa(i), NewNoopLogger()),
				"wss://"+carrierTestConnectHost,
				&ClientAuth{ByJwt: "synthetic", InstanceId: NewId(), AppVersion: "test"},
				TransportModeH1,
				&transportSettings,
			))
		}
		// also when the test fails
		defer func() {
			for _, transport := range transports {
				transport.Close()
			}
			carrierTestCancelAndWait(cancel)
			extender.Close()
			closeServed()
			extenderSocket.Close()
			workers.Wait()
			h1Front.close()
		}()

		time.Sleep(duration)
		synctest.Wait()
		test(t, line)
	})
}

// The platform's side of one connection that the extender relays: it reports the
// first of the request before the platform sees it, so before anything of the
// answer is on the line.
type extenderDialPlatformConn struct {
	net.Conn
	once      sync.Once
	onRequest func()
}

func (self *extenderDialPlatformConn) Read(b []byte) (int, error) {
	n, err := self.Conn.Read(b)
	if 0 < n {
		self.once.Do(self.onRequest)
	}
	return n, err
}

// Only what goes between the phone and its extender crosses the line.
func (self *extenderDialLine) shape(packet *simnet.Packet) []time.Duration {
	from, _ := packet.From.(*net.UDPAddr)
	to, _ := packet.To.(*net.UDPAddr)
	if from == nil || to == nil {
		return nil
	}
	delivered := []time.Duration{self.options.roundTrip / 2}
	if to.IP.Equal(leaseTestExtenderIp) {
		return delivered
	}
	if !from.IP.Equal(leaseTestExtenderIp) {
		return nil
	}
	now := time.Now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	try := self.portTries[to.Port]
	if try == nil {
		return nil
	}
	if try.answerTime.IsZero() {
		try.answerTime = now
	}
	if self.options.loses != nil && self.options.loses(try, now) {
		return nil
	}
	return delivered
}

// Begins the try that dials with the socket, which nothing uses yet, and ends it
// with the socket's close.
func (self *extenderDialLine) start(socket *carrierTestSocket) {
	try := &extenderDialTry{startTime: time.Now()}
	onClose := socket.onClose
	socket.onClose = func() {
		onClose()
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		try.endTime = time.Now()
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.tries = append(self.tries, try)
	self.portTries[socket.LocalAddr().(*net.UDPAddr).Port] = try
}

// The try whose socket has the address.
func (self *extenderDialLine) tryOf(addr string) *extenderDialTry {
	addrPort := netip.MustParseAddrPort(addr)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.portTries[int(addrPort.Port())]
}

func (self *extenderDialLine) noteUpgrade(try *extenderDialTry) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if try != nil {
		try.upgradeTime = time.Now()
	}
}

func (self *extenderDialLine) noteConnect() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.connectTimes = append(self.connectTimes, time.Now())
}

// The tries so far, and when transports connected, as copies.
func (self *extenderDialLine) snapshot() ([]extenderDialTry, []time.Time) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	tries := []extenderDialTry{}
	for _, try := range self.tries {
		tries = append(tries, *try)
	}
	return tries, slices.Clone(self.connectTimes)
}

// The most tries at the same time, and the longest of those that ended.
func extenderDialTryExtent(tries []extenderDialTry) (mostCount int, longest time.Duration) {
	for _, try := range tries {
		// the count is highest at the start of a try
		count := 0
		for _, other := range tries {
			if !try.startTime.Before(other.startTime) && (other.endTime.IsZero() || try.startTime.Before(other.endTime)) {
				count += 1
			}
		}
		mostCount = max(mostCount, count)
		if !try.endTime.IsZero() {
			longest = max(longest, try.endTime.Sub(try.startTime))
		}
	}
	return
}

// On a round trip of 1 s a try through an extender takes 4 s when nothing is
// lost. The line loses the datagrams that carry the platform's answer to the
// upgrade, and QUIC sends them again: the answer arrives after the 5 s that the
// strategy gives a handshake. The try ends with that answer, not before it, so the
// transport connects by its first one.
func TestCellularExtenderTryOutlastsALostAnswer(t *testing.T) {
	const roundTrip = time.Second
	for _, connectMode := range []ExtenderConnectMode{ExtenderConnectModeQuic, ExtenderConnectModeDns} {
		t.Run(string(connectMode), func(t *testing.T) {
			runExtenderDialLine(t, extenderDialLineOptions{
				roundTrip:      roundTrip,
				connectMode:    connectMode,
				transportCount: 1,
				loses: func(try *extenderDialTry, now time.Time) bool {
					return !try.upgradeTime.IsZero() && now.Sub(try.upgradeTime) < roundTrip/2
				},
			}, 14*time.Second, func(t *testing.T, line *extenderDialLine) {
				tries, connectTimes := line.snapshot()
				if len(tries) == 0 {
					t.Fatal("the transport did not dial its extender")
				}
				if len(tries) != 1 || !tries[0].endTime.IsZero() {
					_, longest := extenderDialTryExtent(tries)
					t.Errorf("the transport made %d tries, the longest that ended took %s, want one try that lasts", len(tries), longest)
				}
				if len(connectTimes) == 0 {
					t.Fatal("the transport did not connect")
				}
				timeout, bound := DefaultClientStrategySettings().HandshakeTimeout, 9*roundTrip
				if elapsed := connectTimes[0].Sub(tries[0].startTime); elapsed <= timeout || bound < elapsed {
					t.Errorf("connected %s after the start of the first try, want after more than %s and within %s", elapsed, timeout, bound)
				}
			})
		})
	}
}

// Nothing of the extender arrives. A try without a connection has the 5 s of
// every handshake, and the next one starts after it, alone. The strategy draws the
// pause between them, and it can last until the end of the dial's 15 s: the line is
// read well after that.
func TestCellularSilentExtenderTryEndsAtTheHandshakeTimeout(t *testing.T) {
	for _, connectMode := range []ExtenderConnectMode{ExtenderConnectModeQuic, ExtenderConnectModeDns} {
		t.Run(string(connectMode), func(t *testing.T) {
			runExtenderDialLine(t, extenderDialLineOptions{
				roundTrip:      time.Second,
				connectMode:    connectMode,
				transportCount: 1,
				loses:          func(*extenderDialTry, time.Time) bool { return true },
			}, 29*time.Second, func(t *testing.T, line *extenderDialLine) {
				tries, _ := line.snapshot()
				if len(tries) < 2 {
					t.Fatalf("the transport made %d tries, want a second one", len(tries))
				}
				mostCount, longest := extenderDialTryExtent(tries)
				if timeout := DefaultClientStrategySettings().HandshakeTimeout; longest < timeout || timeout+timeout/50 < longest {
					t.Errorf("the longest try took %s, want %s", longest, timeout)
				}
				if mostCount != 1 {
					t.Errorf("%d tries at once, want 1", mostCount)
				}
			})
		})
	}
}

// The extender refuses the request with a Retry-After of a minute, which the
// client spreads by half. The try ends with that answer, two round trips after its
// start, and none follows for as long as the extender asked at least.
func TestCellularRefusingExtenderIsNotTriedAgainSooner(t *testing.T) {
	const roundTrip = time.Second
	runExtenderDialLine(t, extenderDialLineOptions{
		roundTrip:      roundTrip,
		connectMode:    ExtenderConnectModeQuic,
		transportCount: 1,
		retryAfter:     time.Minute,
	}, 29*time.Second, func(t *testing.T, line *extenderDialLine) {
		tries, _ := line.snapshot()
		if len(tries) != 1 {
			t.Fatalf("the transport made %d tries, want 1", len(tries))
		}
		if _, longest := extenderDialTryExtent(tries); longest < 2*roundTrip || 2*roundTrip+roundTrip/4 < longest {
			t.Errorf("the refused try took %s, want about %s", longest, 2*roundTrip)
		}
	})
}

// The extender's QUIC connection is up, and then nothing more of it arrives. Such
// a try has eight round trips from the connection on, at most 15 s in all and
// never less than the 5 s of every handshake, and holds its memory for as long.
// On an iPhone, with nine transports that all need the extender, two such tries
// run at once at most, however long they last: each holds H1DialMemoryByteCount of
// the 1 MiB for dials (transport_dial_memory.go).
func TestCellularStalledExtenderTriesAreBoundedOnAPhone(t *testing.T) {
	cases := []struct {
		roundTrip time.Duration
		want      time.Duration
	}{
		{roundTrip: 100 * time.Millisecond, want: 5 * time.Second},
		{roundTrip: time.Second, want: 9 * time.Second},
		{roundTrip: 2 * time.Second, want: 15 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.roundTrip.String(), func(t *testing.T) {
			runExtenderDialLine(t, extenderDialLineOptions{
				roundTrip:      c.roundTrip,
				connectMode:    ExtenderConnectModeQuic,
				transportCount: 9,
				loses: func(try *extenderDialTry, now time.Time) bool {
					// what the extender sends at once in answer to the hello
					// completes the handshake
					return c.roundTrip/4 < now.Sub(try.answerTime)
				},
			}, time.Minute, func(t *testing.T, line *extenderDialLine) {
				tries, connectTimes := line.snapshot()
				if len(connectTimes) != 0 {
					t.Fatalf("%d transports connected through an extender that stalls", len(connectTimes))
				}
				mostCount, longest := extenderDialTryExtent(tries)
				if mostCount != 2 {
					t.Errorf("%d of %d tries at once, want 2", mostCount, len(tries))
				}
				if longest < c.want || c.want+c.want/50 < longest {
					t.Errorf("the longest try took %s, want %s", longest, c.want)
				}
			})
		})
	}
}
