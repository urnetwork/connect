package connect

// Which tld a dns carrier encodes with (transport_dns_tld.go): the order and
// what a strategy remembers of it, on the bubble's clock over fake sockets,
// and each carrier against a peer on loopback that reads the tld of the
// queries it gets and answers none, as a network that drops a tld or a
// listener that does not decode it.

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

var dnsTldTestTlds = [][]byte{[]byte("first.example."), []byte("second.example.")}

// A socket that reads `reads` packets and then fails.
type dnsTldTestPacketConn struct {
	net.PacketConn
	reads int
}

func (self *dnsTldTestPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	if self.reads == 0 {
		return 0, nil, net.ErrClosed
	}
	self.reads -= 1
	return 1, &net.UDPAddr{}, nil
}

func (self *dnsTldTestPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	return len(b), nil
}

func (self *dnsTldTestPacketConn) Close() error {
	return nil
}

func newDnsTldTestOrder() *dnsTldOrder {
	return newDnsTldOrder(DefaultClientStrategySettings())
}

// Runs one connection of the dial that sends one packet, reads `reads`, and
// closes after `duration`.
func dnsTldTestConnection(dial *dnsTldDial, reads int, duration time.Duration) {
	conn := dial.packetConn(&dnsTldTestPacketConn{reads: reads})
	_, _ = conn.WriteTo([]byte{1}, &net.UDPAddr{})
	for range reads {
		_, _, _ = conn.ReadFrom(make([]byte, 1))
	}
	time.Sleep(duration)
	conn.Close()
}

func requireDnsTld(t *testing.T, order *dnsTldOrder, path dnsTldPath, want string, when string) {
	t.Helper()
	if tld := string(order.next(path, dnsTldTestTlds).tld); tld != want {
		t.Fatalf("%s: the dial took %q, want %q", when, tld, want)
	}
}

// The first tld is taken until a connection under it hears nothing for the
// silence timeout; the second then goes first until the first one's wait is
// over.
func TestDnsTldThatWentUnansweredWaitsBehindTheOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := newDnsTldTestOrder()
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "at the start")
		dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 1, time.Minute)
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after an answered connection")
		dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 0, order.silenceTimeout-time.Nanosecond)
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after a connection that closed before the silence timeout")

		dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 0, order.silenceTimeout)
		requireDnsTld(t, order, dnsTldPathListener, "second.example.", "after an unanswered connection")
		requireDnsTld(t, order, dnsTldPathExtender, "first.example.", "on the way to an extender")
		requireDnsTld(t, order, dnsTldPathRelayedListener, "first.example.", "through an extender")
		dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 1, 0)
		time.Sleep(order.unansweredTimeout - time.Nanosecond)
		requireDnsTld(t, order, dnsTldPathListener, "second.example.", "before the wait is over")
		time.Sleep(time.Nanosecond)
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "once the wait is over")
	})
}

// When each tld went unanswered, dials take them in turns, so a network that
// lets a carrier through again is found under whichever tld it passes.
func TestDnsTldsThatAllWentUnansweredTakeTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := newDnsTldTestOrder()
		for _, want := range []string{"first.example.", "second.example.", "first.example.", "second.example."} {
			requireDnsTld(t, order, dnsTldPathListener, want, "in turn")
			dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 0, order.silenceTimeout)
		}
	})
}

// What an unanswered connection says is dropped when another under its tld was
// answered beside it, as the loser of a race of two ports, and an answer ends a
// wait at once.
func TestDnsTldAnswerOutweighsASilentConnectionBesideIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := newDnsTldTestOrder()
		dial := order.next(dnsTldPathListener, dnsTldTestTlds)
		silent := dial.packetConn(&dnsTldTestPacketConn{})
		_, _ = silent.WriteTo([]byte{1}, &net.UDPAddr{})
		time.Sleep(time.Second)
		dnsTldTestConnection(dial, 1, 0)
		time.Sleep(time.Minute)
		silent.Close()
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after a race with one answer")

		late := dial.packetConn(&dnsTldTestPacketConn{reads: 1})
		dnsTldTestConnection(dial, 0, order.silenceTimeout)
		requireDnsTld(t, order, dnsTldPathListener, "second.example.", "after an unanswered connection")
		_, _, _ = late.ReadFrom(make([]byte, 1))
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after an answer to a connection still open")
	})
}

// A network change ends every wait, and a connection of the network before says
// nothing of the new one. A connection that sent nothing says nothing.
func TestDnsTldOrderStartsOverOnANetworkChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		order := newDnsTldTestOrder()
		dnsTldTestConnection(order.next(dnsTldPathListener, dnsTldTestTlds), 0, order.silenceTimeout)
		requireDnsTld(t, order, dnsTldPathListener, "second.example.", "after an unanswered connection")
		order.networkChanged()
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after a network change")

		dial := order.next(dnsTldPathListener, dnsTldTestTlds)
		conn := dial.packetConn(&dnsTldTestPacketConn{})
		_, _ = conn.WriteTo([]byte{1}, &net.UDPAddr{})
		time.Sleep(order.silenceTimeout)
		order.networkChanged()
		conn.Close()
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after the old network's connection closed")

		unused := order.next(dnsTldPathListener, dnsTldTestTlds).packetConn(&dnsTldTestPacketConn{})
		time.Sleep(order.silenceTimeout)
		unused.Close()
		requireDnsTld(t, order, dnsTldPathListener, "first.example.", "after a connection that sent nothing")
	})
}

// An attempt that a race ends for its silence counts: its connection is
// younger than the race's stall timeout by what the attempt took to open it.
func TestDnsTldSilenceIsShorterThanTheRacesStall(t *testing.T) {
	settings := DefaultClientStrategySettings()
	for name, stallTimeout := range map[string]time.Duration{
		"h3dns":    DefaultPlatformTransportSettings().H3DnsRaceStallTimeout,
		"whodis":   settings.AltWhodisRaceStallTimeout,
		"extender": settings.ExtenderDnsRaceStallTimeout,
	} {
		if stallTimeout-250*time.Millisecond < settings.DnsTldSilenceTimeout {
			t.Errorf("%s: an attempt ends after %s, and a silence counts after %s", name, stallTimeout, settings.DnsTldSilenceTimeout)
		}
	}
}

// One tld, and a dial outside a strategy, take the first and watch nothing.
func TestDnsTldWithoutAChoiceIsNotWatched(t *testing.T) {
	packetConn := &dnsTldTestPacketConn{}
	for name, dial := range map[string]*dnsTldDial{
		"one tld":            newDnsTldTestOrder().next(dnsTldPathListener, dnsTldTestTlds[:1]),
		"outside a strategy": (*dnsTldOrder)(nil).next(dnsTldPathListener, dnsTldTestTlds),
	} {
		if string(dial.tld) != "first.example." || dial.packetConn(packetConn) != net.PacketConn(packetConn) {
			t.Errorf("%s: the dial took %q, or wrapped its socket", name, dial.tld)
		}
		dial.answered()
		dial.unanswered(time.Now())
	}
	(*dnsTldOrder)(nil).networkChanged()
}

// The pump host goes with the tld: the legacy one with the legacy tld, and a
// host of the embedder's own with every tld.
func TestDnsPumpHostGoesWithTheTld(t *testing.T) {
	for _, c := range []struct {
		host string
		tld  string
		want string
	}{
		{host: DefaultDnsPumpHost, tld: DefaultDnsTld, want: DefaultDnsPumpHost},
		{host: DefaultDnsPumpHost, tld: LegacyDnsTld, want: LegacyDnsPumpHost},
		{host: "pump.example", tld: LegacyDnsTld, want: "pump.example"},
		{host: "pump.example", tld: DefaultDnsTld, want: "pump.example"},
	} {
		if host := dnsPumpHostForTld(c.host, []byte(c.tld)); host != c.want {
			t.Errorf("%s with %s: %q, want %q", c.host, c.tld, host, c.want)
		}
	}
}

// A peer on loopback that reads the tld of each query and answers none.
type dnsTldTestPeer struct {
	udpAddr *net.UDPAddr

	stateLock sync.Mutex
	tlds      map[string]bool
	// a query was read, and a marker of the test's (takeTld)
	received chan struct{}
	marked   chan struct{}
}

// What takeTld sends behind a closed dial's queries.
const dnsTldTestMarker = "marker"

func newDnsTldTestPeer(t *testing.T) *dnsTldTestPeer {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close()
	})
	peer := &dnsTldTestPeer{
		udpAddr:  conn.LocalAddr().(*net.UDPAddr),
		tlds:     map[string]bool{},
		received: make(chan struct{}, 1),
		marked:   make(chan struct{}, 1),
	}
	go func() {
		packet, decodeBuf := make([]byte, 4096), make([]byte, dnsCarrierCodecByteCount)
		for {
			n, _, err := conn.ReadFromUDP(packet)
			if err != nil {
				return
			}
			if string(packet[:n]) == dnsTldTestMarker {
				select {
				case peer.marked <- struct{}{}:
				default:
				}
				continue
			}
			_, _, _, tld, err, otherData, _, _ := decodeDnsRequest(packet[:n], decodeBuf, [][]byte{[]byte(WhodisDnsTld), []byte(LegacyDnsTld)})
			if err != nil || otherData {
				continue
			}
			peer.note(string(tld))
		}
	}()
	return peer
}

func (self *dnsTldTestPeer) note(tld string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.tlds[tld] = true
	select {
	case self.received <- struct{}{}:
	default:
	}
}

// Waits for a query.
func (self *dnsTldTestPeer) awaitQuery(t *testing.T) {
	t.Helper()
	select {
	case <-self.received:
	case <-time.After(10 * time.Second):
		t.Fatal("no query arrived")
	}
}

// The one tld of the queries of a dial whose socket closed. The queries still
// on their way are read first: a marker the peer reads arrived behind them.
func (self *dnsTldTestPeer) takeTld(t *testing.T) string {
	t.Helper()
	conn, err := net.DialUDP("udp4", nil, self.udpAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case <-self.marked:
	default:
	}
	for deadline := time.Now().Add(10 * time.Second); ; {
		if _, err := conn.Write([]byte(dnsTldTestMarker)); err != nil {
			t.Fatal(err)
		}
		marked := false
		select {
		case <-self.marked:
			marked = true
		case <-time.After(100 * time.Millisecond):
		}
		if marked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the peer did not read the marker")
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	select {
	case <-self.received:
	default:
	}
	if len(self.tlds) != 1 {
		t.Fatalf("one dial sent queries under %v", self.tlds)
	}
	for tld := range self.tlds {
		clear(self.tlds)
		return tld
	}
	return ""
}

// The two well-known tlds, and a silence short enough for a test's dials.
func newDnsTldTestStrategy(t *testing.T) *ClientStrategy {
	t.Helper()
	settings := DefaultClientStrategySettings()
	settings.DnsTlds = [][]byte{[]byte(WhodisDnsTld), []byte(LegacyDnsTld)}
	settings.DnsTldSilenceTimeout = 50 * time.Millisecond
	strategy := NewClientStrategy(t.Context(), settings)
	t.Cleanup(strategy.Close)
	return strategy
}

// The platform's dns carriers and their relayed forms encode under the tld the
// strategy's order gives: ww.dev. first, and the legacy tld once ww.dev. went
// unanswered, until the network changes.
func TestPlatformDnsCarriersFallBackToTheLegacyTld(t *testing.T) {
	for _, ptMode := range []TransportMode{TransportModeH3Dns, TransportModeH3DnsPump} {
		peer := newDnsTldTestPeer(t)
		strategy := newDnsTldTestStrategy(t)
		settings := testingDefaultPlatformTransportSettings()
		settings.DnsTlds = [][]byte{[]byte(WhodisDnsTld), []byte(LegacyDnsTld)}
		settings.DnsPumpHost = "pump.example"
		settings.DnsPort = peer.udpAddr.Port
		transport := &PlatformTransport{settings: settings, clientStrategy: strategy, log: NewNoopLogger()}
		dial := func() string {
			candidates, wrap, err := transport.h3DialCandidatesWithResolver(t.Context(), ptMode, "platform.example",
				func(context.Context, string, int) ([]*net.UDPAddr, error) {
					return []*net.UDPAddr{peer.udpAddr}, nil
				})
			if err != nil || len(candidates) != 1 {
				t.Fatalf("%s: candidates %v, %v", ptMode, candidates, err)
			}
			socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			conn, err := wrap(t.Context(), socket)
			if err != nil {
				socket.Close()
				t.Fatal(err)
			}
			if _, err := conn.WriteTo(dnsCarrierTestPacket(100, 0x21), peer.udpAddr); err != nil {
				t.Fatal(err)
			}
			peer.awaitQuery(t)
			time.Sleep(strategy.settings.DnsTldSilenceTimeout)
			conn.Close()
			return peer.takeTld(t)
		}
		if tld := dial(); tld != WhodisDnsTld {
			t.Errorf("%s: the first dial encoded under %q", ptMode, tld)
		}
		if tld := dial(); tld != LegacyDnsTld {
			t.Errorf("%s: the dial after an unanswered one encoded under %q", ptMode, tld)
		}
		strategy.networkChanged()
		if tld := dial(); tld != WhodisDnsTld {
			t.Errorf("%s: the first dial of a new network encoded under %q", ptMode, tld)
		}
	}
}

// A pump host without an address counts as the tld's silence, so the next dial
// takes the other tld, and with it the legacy pump host. A lookup the caller
// ended says nothing.
func TestPumpHostWithoutAnAddressGivesTheNextDialTheLegacyTld(t *testing.T) {
	strategy := newDnsTldTestStrategy(t)
	settings := testingDefaultPlatformTransportSettings()
	settings.DnsTlds = [][]byte{[]byte(WhodisDnsTld), []byte(LegacyDnsTld)}
	settings.DnsPumpHost = "pump.example"
	transport := &PlatformTransport{settings: settings, clientStrategy: strategy, log: NewNoopLogger()}
	lookUp := func(ctx context.Context) {
		if _, _, err := transport.h3DialCandidatesWithResolver(ctx, TransportModeH3DnsPump, "platform.example",
			func(context.Context, string, int) ([]*net.UDPAddr, error) {
				return nil, errors.New("synthetic: no such host")
			}); err == nil {
			t.Fatal("a pump host without an address gave candidates")
		}
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	lookUp(ended)
	if tld := string(transport.nextDnsTld(dnsTldPathListener).tld); tld != WhodisDnsTld {
		t.Errorf("after a lookup the caller ended the dial takes %q", tld)
	}
	lookUp(t.Context())
	if tld := string(transport.nextDnsTld(dnsTldPathListener).tld); tld != LegacyDnsTld {
		t.Errorf("after a lookup without an address the dial takes %q", tld)
	}
}

// An extender's dns carrier encodes under the tld its record names, then under
// the legacy tld, which every extender decodes. A record that names the legacy
// tld, as an extender from before ww.dev. does, never sees another, and a dial
// outside a strategy, such as a probe of one extender, takes the record's.
func TestExtenderDnsCarrierFallsBackToTheLegacyTld(t *testing.T) {
	peer := newDnsTldTestPeer(t)
	strategy := newDnsTldTestStrategy(t)
	dial := func(connectSettings *ConnectSettings, recordTld string) string {
		ctx, cancel := context.WithTimeout(t.Context(), 4*strategy.settings.DnsTldSilenceTimeout)
		defer cancel()
		conn, _, err := dialExtenderQuic(ctx, connectSettings, &ExtenderConfig{
			Profile: ExtenderProfile{ConnectMode: ExtenderConnectModeDns, Port: peer.udpAddr.Port, DnsTld: recordTld},
			Ip:      netip.MustParseAddr("127.0.0.1"),
		}, &tls.Config{InsecureSkipVerify: true}, nil, nil)
		if err == nil {
			conn.Close()
			t.Fatal("a peer that answers nothing was dialed")
		}
		return peer.takeTld(t)
	}
	connectSettings := &strategy.settings.ConnectSettings
	if tld := dial(connectSettings, WhodisDnsTld); tld != WhodisDnsTld {
		t.Errorf("the first dial encoded under %q, want the record's tld", tld)
	}
	if tld := dial(connectSettings, WhodisDnsTld); tld != LegacyDnsTld {
		t.Errorf("the dial after an unanswered one encoded under %q, want the legacy tld", tld)
	}
	for range 2 {
		if tld := dial(connectSettings, LegacyDnsTld); tld != LegacyDnsTld {
			t.Errorf("a dial of an extender with the legacy tld encoded under %q", tld)
		}
		if tld := dial(connectSettings, ""); tld != DefaultExtenderDnsTld {
			t.Errorf("a dial of an extender without a tld encoded under %q", tld)
		}
	}
	probeSettings := DefaultConnectSettings()
	for range 2 {
		if tld := dial(probeSettings, WhodisDnsTld); tld != WhodisDnsTld {
			t.Errorf("a dial outside a strategy encoded under %q, want the record's tld", tld)
		}
	}
}

// The api's whodis dialer reaches a listener that does not decode the first
// tld under the next one: the first request ends unanswered, the second is
// answered.
func TestAltWhodisDialerReachesAListenerFromBeforeTheTld(t *testing.T) {
	altServer := newTestAltServer(t, true)
	clientStrategy := newTestAltStrategyWithSettings(t, altServer, func(settings *ClientStrategySettings) {
		settings.DnsTlds = [][]byte{[]byte(WhodisDnsTld), []byte(testAltDnsTld)}
		settings.DnsTldSilenceTimeout = 50 * time.Millisecond
	})
	dialer := testAltDialer(t, clientStrategy, "alt whodis")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+testAltApiHost+"/hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	if response, err := dialer.HttpClient().Do(request); err == nil {
		response.Body.Close()
		t.Fatal("the listener answered under a tld it does not decode")
	}
	// the ended dial's socket closes behind the request
	for deadline := time.Now().Add(10 * time.Second); ; {
		if string(clientStrategy.dnsTlds().next(dnsTldPathListener, clientStrategy.settings.DnsTlds).tld) == testAltDnsTld {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the unanswered dial left the first tld first")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if body := testAltGet(t, dialer); body != testAltBodyText {
		t.Fatalf("body = %q", body)
	}
	testAltAssertClientHello(t, altServer)
}
