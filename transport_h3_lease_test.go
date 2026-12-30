package connect

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go"
	"github.com/urnetwork/quic-go/http3"
	"github.com/urnetwork/quic-go/testutils/simnet"

	"github.com/urnetwork/connect/protocol"
)

type leaseTestTransportContextKey struct{}

// A phone of 32 MiB on a network that blocks tcp and lets h3 through, with an
// extender over QUIC that does not answer, all on loopback. Each of 5 Auto
// transports connects over h3 before its first h1 dial fails. Then every h1 dial
// fails for want of its extender carrier's memory, and every h1 claim is given
// back: two dial with the memory that is free, and three find none, neither for
// h1 with a carrier nor for h1 alone. One transport that dials closes, and the
// three have their turn. No lease is revoked, and each transport still has its
// first h3 connection.
//
// The first h1 claim that found no memory used to revoke the leases of two
// transports that h3 connected.
//
// The order is the test's, by channels alone: the direct dials wait for the h3
// connections, no dial times out, and the retry timers of the h1 claims fire
// when the test lets them. A runner reads its timer only once its claim has
// asked in vain.
func TestAutoTransportsKeepH3WhileH1DialsAnExtenderThatDoesNotAnswer(t *testing.T) {
	const count = 5
	const never = time.Hour
	platform := newTestingH3Platform(t, 4)
	extender, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { extender.Close() })

	target := mib(32)
	settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(target)
	ApplyMobilePlatformTransportMemoryPolicy(settings, target)
	settings.PlatformTransportBudget = NewMobilePlatformTransportBudgetForMemoryTarget(target)
	// beside five h3 leases and two dials of the extender there is no room for a
	// third h1 claim
	other := settings.PlatformTransportBudget.register(platformTransportBudgetExtender, kib(128), false)
	if !other.TryAcquire() {
		t.Fatal("the budget is not free")
	}
	t.Cleanup(other.Release)
	settings.EnableH1Plus = false
	settings.Log = NewNoopLogger()
	settings.ModePreferences = map[TransportMode]int{TransportModeH1: 1, TransportModeH3: 2}
	settings.H3Port = platform.port
	settings.FramerSettings = platform.framerSets
	settings.QuicTlsConfig = &tls.Config{InsecureSkipVerify: true, NextProtos: []string{platform.nextProto}}
	settings.ReconnectTimeout = 100 * time.Millisecond
	// the platform is silent after the login, which would end every h3 connection
	settings.ReadTimeout = never
	// no dial of the extender ends either, and the transport that is next for its
	// memory waits for that twice as long as this
	settings.WsHandshakeTimeout = 500 * time.Millisecond
	// each h3 has its lease from the start, before any h1 dial fails
	settings.HoldAutoH3LeaseWhileStoodDown = true
	connections := observeTestingTransportConnections(settings)

	h3Connected := make(chan struct{})
	// a direct h1 dial of a transport failed
	dialed := make(chan int)
	// an h1 dial of a transport has its extender carrier's memory
	extenderDialed := make(chan int)
	// the h1 claim of a transport was given back
	givenBack := make(chan int)
	// lets the retry timers fire
	retries := make(chan struct{})
	// the h1 claim of a transport asked in vain, and its timer fired
	waited := make(chan int)
	send := func(ctx context.Context, events chan int, i int) {
		select {
		case <-ctx.Done():
		case events <- i:
		}
	}
	strategySettings := DefaultClientStrategySettings()
	strategySettings.EnableNormal = true
	strategySettings.EnableResilient = false
	strategySettings.ExtenderConfigs = []*ExtenderConfig{{
		Profile: ExtenderProfile{ConnectMode: ExtenderConnectModeQuic, Port: extender.LocalAddr().(*net.UDPAddr).Port},
		Ip:      netip.MustParseAddr("127.0.0.1"),
	}}
	strategySettings.ConnectSettings.RequestTimeout = never
	strategySettings.ConnectSettings.ConnectTimeout = never
	strategySettings.ConnectSettings.TlsTimeout = never
	strategySettings.ConnectSettings.HandshakeTimeout = never
	strategySettings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-h3Connected:
			}
			send(ctx, dialed, ctx.Value(leaseTestTransportContextKey{}).(int))
			return nil, errors.New("tcp is blocked on this network")
		},
		PacketConnFactory: func(ctx context.Context) (net.PacketConn, error) {
			if h1ExtenderDialFrom(ctx) != nil {
				select {
				case <-h3Connected:
				default:
					// a dial that got its carrier's memory before every h3 had
					// its lease gives it back
					return nil, errors.New("the extender is not up yet")
				}
				send(ctx, extenderDialed, ctx.Value(leaseTestTransportContextKey{}).(int))
			}
			return net.ListenPacket("udp4", "127.0.0.1:0")
		},
	}
	strategy := NewClientStrategy(t.Context(), strategySettings)
	t.Cleanup(strategy.Close)

	transports := [count]*PlatformTransport{}
	leases := [count]<-chan struct{}{}
	created := make(chan struct{})
	for i := range count {
		transportSettings := *settings
		transportSettings.pacingAfterForTest = func(delay time.Duration) <-chan time.Time {
			<-created
			if transports[i].h1BudgetReservation.IsAcquired() {
				return time.After(delay)
			}
			retry := make(chan time.Time)
			go func() {
				send(t.Context(), givenBack, i)
				select {
				case <-t.Context().Done():
					return
				case <-retries:
				}
				select {
				case <-t.Context().Done():
				case retry <- time.Now():
					send(t.Context(), waited, i)
				}
			}()
			return retry
		}
		transport := NewPlatformTransportWithTargetMode(
			context.WithValue(t.Context(), leaseTestTransportContextKey{}, i),
			strategy,
			NewRouteManager(t.Context(), strconv.Itoa(i)),
			"wss://127.0.0.1:"+strconv.Itoa(platform.port),
			&ClientAuth{ByJwt: "testing", InstanceId: NewId(), AppVersion: "testing"},
			TransportModeAuto,
			&transportSettings,
		)
		t.Cleanup(transport.Close)
		transports[i] = transport
		leases[i] = transport.h3BudgetReservation.PreemptNotify()
	}
	close(created)
	dialCounts, givenBackCounts, waitCounts := [count]int{}, [count]int{}, [count]int{}
	checkLeases := func() {
		t.Helper()
		for i, revoked := range leases {
			select {
			case <-revoked:
				t.Fatalf("the h3 lease of transport %d, which h3 connects, was revoked for h1 dials that connect nothing; the transports dialed h1 %v times and waited %v times", i, dialCounts, waitCounts)
			default:
			}
		}
	}
	timeout := time.After(120 * time.Second)
	for range count {
		select {
		case <-platform.remotes:
		case <-timeout:
			t.Fatalf("not every h3 connected: %+v", settings.PlatformTransportBudget.Stats())
		}
	}
	if counts, ok := waitTestingTransportConnections(connections, 120*time.Second, func(counts testingTransportConnectionCounts) bool {
		return counts.connected == count
	}); !ok {
		t.Fatalf("not every h3 is up: %+v", counts)
	}
	checkLeases()
	close(h3Connected)

	// Reads the events until done holds, and after each that every lease is kept.
	next := func(what string, done func() bool, dialingExtender func(i int)) {
		t.Helper()
		for !done() {
			select {
			case i := <-dialed:
				dialCounts[i] += 1
			case i := <-givenBack:
				givenBackCounts[i] += 1
			case i := <-waited:
				waitCounts[i] += 1
			case i := <-extenderDialed:
				dialingExtender(i)
			case <-timeout:
				t.Fatalf("%s: the transports dialed h1 %v times and waited %v times: %+v", what, dialCounts, waitCounts, settings.PlatformTransportBudget.Stats())
			}
			checkLeases()
		}
	}
	dialing := []int{}
	addDialing := func(i int) {
		dialing = append(dialing, i)
	}
	every := func(counts *[count]int, least int, except ...int) func() bool {
		return func() bool {
			for i, count := range counts {
				if count < least && !slices.Contains(except, i) {
					return false
				}
			}
			return true
		}
	}
	next("every h1 claim is given back", every(&givenBackCounts, 1), addDialing)
	next("two transports dial the extender", func() bool {
		return 2 <= len(dialing)
	}, addDialing)
	close(retries)
	next("the other h1 claims ask in vain", every(&waitCounts, 1, dialing...), addDialing)

	// the owner closes it, and the claims that wait have their turn
	closed := dialing[0]
	leases[closed] = nil
	transports[closed].Close()
	next("the other transports dial h1 again", every(&dialCounts, 2, closed), addDialing)

	if counts := connections.Value(); counts.connected != count || 1 < counts.disconnected {
		t.Fatalf("a transport lost its h3 connection: %+v", counts)
	}
	for i, transport := range transports {
		if mode, _ := transport.activeMode(); i != closed && mode != TransportModeH3 {
			t.Fatalf("transport %d is on %q, want h3", i, mode)
		}
	}
	if stats := settings.PlatformTransportBudget.Stats(); stats.PreemptedH3Count != 0 || stats.TotalByteCount < stats.UsedByteCount+stats.CarrierRoomByteCount {
		t.Fatalf("%+v", stats)
	}
}

// h3 carries a transport, and an h1 claim that was given back waits for the
// bytes of its lease. It gets none while the connection is up, and none for the
// time in which h3 connects again. A connection that does not come back then
// leaves the lease to the h1 claim: it holds h1 up for a bounded time.
func TestAnH3ThatLostItsPathLeavesItsLeaseToAWaitingH1(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(mib(32))
		settings.ModePreferences = map[TransportMode]int{TransportModeH3: 1}
		settings.runH3ModeForTest = func(ctx context.Context, _ TransportMode, _ time.Duration) {
			<-ctx.Done()
		}
		leaseByteCount := settings.H3BudgetByteCount
		if leaseByteCount <= leaseTestPlace {
			t.Fatal("the h1 claim is no part of the lease")
		}
		budget := NewPlatformTransportBudget(leaseByteCount+leaseTestPlace-1, 0)
		settings.PlatformTransportBudget = budget
		strategy := NewClientStrategyWithDefaults(t.Context())
		defer strategy.Close()
		transport := NewPlatformTransportWithTargetMode(t.Context(), strategy, NewRouteManager(t.Context(), "lease"), "ws://192.0.2.1:1",
			&ClientAuth{ByJwt: "testing", InstanceId: NewId()}, TransportModeAuto, settings)
		defer transport.Close()
		synctest.Wait()
		if !transport.h3BudgetReservation.IsAcquired() {
			t.Fatalf("no h3 lease: %+v", budget.Stats())
		}

		h1 := newCarrierRoomTestTransport(budget, "h1", PlatformTransportBudgetPriorityForeground)
		other := budget.register(platformTransportBudgetExtender, leaseTestPlace-1-carrierRoomTestH1ByteCount, false)
		if !other.tryAcquire(false) {
			t.Fatal("the budget is not free")
		}
		h1.refuse(t)
		other.Release()
		transport.setModeAvailable(TransportModeH3, true)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		admitted := make(chan time.Time, 1)
		go func() {
			if h1.claim.Acquire(ctx) {
				admitted <- time.Now()
			}
		}()

		time.Sleep(time.Hour)
		synctest.Wait()
		if stats := budget.Stats(); stats.PreemptedH3Count != 0 {
			t.Fatal("the lease of a connected h3 was revoked")
		}
		// it breaks, and connects again
		transport.setModeAvailable(TransportModeH3, false)
		time.Sleep(5 * time.Second)
		transport.setModeAvailable(TransportModeH3, true)
		time.Sleep(time.Hour)
		synctest.Wait()
		if stats := budget.Stats(); stats.PreemptedH3Count != 0 {
			t.Fatal("the lease of an h3 that connected again was revoked")
		}

		lostTime := time.Now()
		transport.setModeAvailable(TransportModeH3, false)
		if waited := (<-admitted).Sub(lostTime); waited != 15*time.Second {
			t.Fatalf("h1 was admitted %s after h3 lost its path, want 15s", waited)
		}
	})
}

var errLeaseTestRefused = errors.New("connection refused")

var (
	leaseTestExtenderIp       = net.ParseIP("198.51.100.30").To4()
	leaseTestSilentExtenderIp = net.ParseIP("198.51.100.31").To4()
)

// What the sdk sets for a phone of 32 MiB: its mobileH1AckPriorityBufferSize, scaled to the
// target. An H1 connection's claim depends on it. TestDeviceLocalH1RetainedGraphProfileComposition
// in the sdk fails when it changes there.
const phoneTestAckPriorityBufferSize = 10

// A phone of 32 MiB with Auto transports to one platform, on a simulated network
// and the synctest clock. h3 reaches the platform directly. A direct tcp dial
// hangs until tcpWorks. Each transport has one extender over QUIC, which relays
// to the platform once extenderWorks, or is silent for ever.
type leaseTestDevice struct {
	network    *carrierTestNetwork
	h1Front    *carrierTestH1Front
	h3Front    *carrierTestFront
	strategies []*ClientStrategy
	dialLedger *TransferMemoryBudget
	budget     *PlatformTransportBudget
	transports []*PlatformTransport
	// makes the next of the transports that the test makes itself
	addTransport func()

	tcpWorks      atomic.Bool
	extenderWorks atomic.Bool
	// tcp and the way to the extender fail at once, and not by silence
	refused atomic.Bool
	// h3 is dead: nothing arrives at the platform's quic port
	h3Blocked atomic.Bool
	// how long a direct tcp dial takes that works, and how long after it the
	// network cuts the connection, zero for never
	directDialNanos atomic.Int64
	directLifeNanos atomic.Int64
	// the direct h1 dials of a transport that leaves its extender find nothing
	movesFail atomic.Bool
	// the platform answers new direct h1 connections with 429 Too Many Requests, and
	// takes those through an extender
	directRateLimited atomic.Bool
	limitedFront      *carrierTestH1Front
	// new direct connections open, and h1 has no answer on them
	directUnanswered atomic.Bool
	unansweredFront  *carrierTestH1Front
	tcpDialCount     atomic.Int64
	// a connection that is made waits here for its routes, until what it sends
	// is closed
	holdsRoutes atomic.Bool
	routeHolds  chan chan struct{}
	// the sockets opened for the QUIC carriers of extenders that h1 dials
	extenderDialCount atomic.Int64

	stateLock sync.Mutex
	// per transport, its live connections, and how often its last one ended
	liveCounts []int
	lostCounts []int
	// how often a transport had two, and whether the claims were then more than
	// the budget
	overlapCount int
	overdrawn    []PlatformTransportBudgetStats

	// the leases revoked while the transports were created: the first h1 claim
	// of a new transport goes before every lease
	startPreemptedCount uint64
}

type leaseTestDeviceOptions struct {
	transportCount int
	// how many of them the test makes itself (leaseTestDevice.addTransport), the last ones
	laterCount int
	// how many of the transports have the extender that relays, the first ones
	relayedCount int
	// how many of the transports may use nothing but their extender, the first ones,
	// or the last ones
	extenderOnlyCount int
	extenderOnlyLast  bool
	// the transports have no h3
	h1Only bool
	// how many of the transports are held before they start, the last ones
	heldCount int
	// sets what works before the transports start
	start func(device *leaseTestDevice)
	// no transport has an extender
	noExtender bool
	// the extenders are reached over tcp and tls in place of quic
	tcpExtender bool
	// the extender that relays is not configured but in the strategy's directory, as one
	// that the app found, and the strategy has every direct dialer
	foundExtender bool
	// those of every second transport are, and the others over quic
	mixedExtenders bool
	// the claims of so many transports are withheld from the budget
	withheldCount int
	// PlatformTransportSettings.H1MoveTrialTimeout, zero for the default
	moveTrialTimeout time.Duration
	// the size of the dial ledger, zero for none
	dialLedgerByteCount ByteCount
	// leaseTestDevice.holdsRoutes is used
	holdsRoutes bool
	// PlatformTransportSettings.h1ClaimedForTest
	h1Claimed func()
	// PlatformTransportSettings.afterRoutesRemovedForTest
	routesRemoved func()
}

// Runs the test on such a phone.
func runLeaseTestDevice(t *testing.T, options leaseTestDeviceOptions, test func(t *testing.T, device *leaseTestDevice)) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		network := newCarrierTestNetwork(10 * time.Millisecond)
		certificate := newCarrierTestSpaceCertificate(t)
		device := &leaseTestDevice{
			network:         network,
			h1Front:         &carrierTestH1Front{},
			limitedFront:    &carrierTestH1Front{},
			unansweredFront: &carrierTestH1Front{},
			budget:          NewMobilePlatformTransportBudgetForMemoryTarget(mib(32)),
			liveCounts:      make([]int, options.transportCount),
			lostCounts:      make([]int, options.transportCount),
			routeHolds:      make(chan chan struct{}),
		}
		network.setShape(func(packet *simnet.Packet) []time.Duration {
			if to, ok := packet.To.(*net.UDPAddr); ok && to.IP.Equal(leaseTestExtenderIp) && !device.extenderWorks.Load() {
				return nil
			}
			if to, ok := carrierTestFrontAddr(packet.To); ok && to.Port == 443 && device.h3Blocked.Load() {
				return nil
			}
			return []time.Duration{network.latency}
		})
		h3Front := newCarrierTestFront(t, network, 443, certificate, carrierTestFrontOptions{})
		device.h3Front = h3Front
		dialFront := func(front *carrierTestH1Front) net.Conn {
			client, peer := net.Pipe()
			front.workers.Add(1)
			go func() {
				defer front.workers.Done()
				front.serve(tls.Server(peer, &tls.Config{Certificates: []tls.Certificate{certificate.certificate}}))
			}()
			return client
		}
		dialPlatform := func() net.Conn { return dialFront(device.h1Front) }
		device.limitedFront.rateLimited.Store(true)
		device.unansweredFront.unanswered.Store(true)
		extenderSocket := network.listen(&net.UDPAddr{IP: leaseTestExtenderIp, Port: 443})
		extender := &http3.Server{
			TLSConfig: http3.ConfigureTLSConfig(&tls.Config{Certificates: []tls.Certificate{certificate.certificate}}),
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				relayLeaseTestCarrier(w, r, dialPlatform)
			}),
		}
		workers := sync.WaitGroup{}
		workers.Add(1)
		go func() {
			defer workers.Done()
			extender.Serve(extenderSocket)
		}()

		var directory *ExtenderDirectory
		if options.foundExtender {
			directorySettings := DefaultExtenderDirectorySettings()
			directorySettings.Log = NewNoopLogger()
			directory = NewExtenderDirectory(ctx, directorySettings)
			defer directory.Close()
			directory.AddBootstrap(netip.MustParseAddr(leaseTestExtenderIp.String()), ExtenderSourceManual)
		}
		newStrategy := func(extenderIp net.IP, extenderOnly bool, tcpExtender bool) *ClientStrategy {
			return newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{
				configure: func(settings *ClientStrategySettings) {
					settings.EnableNormal = !extenderOnly
					settings.EnableResilient = false
					settings.ConnectSettings.TlsConfig = &tls.Config{InsecureSkipVerify: true}
					settings.ExtenderConfigs = []*ExtenderConfig{{
						Profile: ExtenderProfile{ConnectMode: ExtenderConnectModeQuic, Port: 443},
						Ip:      netip.MustParseAddr(extenderIp.String()),
					}}
					if tcpExtender {
						settings.ExtenderConfigs[0].Profile.ConnectMode = ExtenderConnectModeTcpTls
					}
					if options.noExtender || options.foundExtender {
						settings.ExtenderConfigs = nil
					}
					if options.foundExtender {
						settings.EnableResilient = true
						settings.ExtenderDirectory = directory
					}
					settings.ConnectSettings.DialContextSettings = &DialContextSettings{
						DialContext: func(ctx context.Context, _ string, address string) (net.Conn, error) {
							if tcpExtender && address == net.JoinHostPort(extenderIp.String(), "443") {
								device.extenderDialCount.Add(1)
								if device.refused.Load() {
									return nil, errLeaseTestRefused
								}
								if !extenderIp.Equal(leaseTestExtenderIp) || !device.extenderWorks.Load() {
									<-ctx.Done()
									return nil, ctx.Err()
								}
								return device.dialTcpExtender(certificate.certificate, dialPlatform), nil
							}
							device.tcpDialCount.Add(1)
							if !device.tcpWorks.Load() && device.refused.Load() {
								return nil, errLeaseTestRefused
							}
							if !device.tcpWorks.Load() || device.movesFail.Load() && isLeaseTestMove(ctx) {
								<-ctx.Done()
								return nil, ctx.Err()
							}
							if duration := time.Duration(device.directDialNanos.Load()); 0 < duration {
								select {
								case <-ctx.Done():
									return nil, ctx.Err()
								case <-time.After(duration):
								}
							}
							if device.directRateLimited.Load() {
								return dialFront(device.limitedFront), nil
							}
							if device.directUnanswered.Load() {
								return dialFront(device.unansweredFront), nil
							}
							conn := dialPlatform()
							if duration := time.Duration(device.directLifeNanos.Load()); 0 < duration {
								time.AfterFunc(duration, func() { conn.Close() })
							}
							return conn, nil
						},
						PacketConnFactory: func(ctx context.Context) (net.PacketConn, error) {
							if h1ExtenderDialFrom(ctx) != nil {
								device.extenderDialCount.Add(1)
								if device.refused.Load() {
									return nil, errLeaseTestRefused
								}
							}
							return network.dial(), nil
						},
					}
				},
			})
		}
		overTcp := options.tcpExtender
		relayed, silent := newStrategy(leaseTestExtenderIp, false, overTcp), newStrategy(leaseTestSilentExtenderIp, false, overTcp)
		relayedOnly, silentOnly := newStrategy(leaseTestExtenderIp, true, overTcp), newStrategy(leaseTestSilentExtenderIp, true, overTcp)
		relayedOverTcp := newStrategy(leaseTestExtenderIp, false, true)
		device.strategies = []*ClientStrategy{relayed, silent, relayedOnly, silentOnly, relayedOverTcp}

		target := mib(32)
		settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(target)
		ApplyMobilePlatformTransportMemoryPolicy(settings, target)
		settings.H1AckPriorityBufferSize = phoneTestAckPriorityBufferSize
		settings.PlatformTransportBudget = device.budget
		if 0 < options.dialLedgerByteCount {
			device.dialLedger = NewTransferMemoryBudget(options.dialLedgerByteCount)
			settings.DialMemoryBudget = device.dialLedger
		}
		device.budget.SetWithheld(ByteCount(options.withheldCount)*settings.H1MemoryReservationByteCount(), options.withheldCount)
		settings.Log = NewNoopLogger()
		settings.h1ClaimedForTest = options.h1Claimed
		if 0 < options.moveTrialTimeout {
			settings.H1MoveTrialTimeout = options.moveTrialTimeout
		}
		settings.afterRoutesRemovedForTest = options.routesRemoved
		settings.EnableH1Plus = false
		settings.ModePreferences = map[TransportMode]int{TransportModeH1: 1, TransportModeH3: 2}
		settings.QuicTlsConfig = &tls.Config{RootCAs: certificate.roots}
		settings.H3PacketConnFactory = func(context.Context) (net.PacketConn, error) { return network.dial(), nil }
		if options.start != nil {
			options.start(device)
		}
		device.addTransport = func() {
			i := len(device.transports)
			extenderOnly := i < options.extenderOnlyCount
			if options.extenderOnlyLast {
				extenderOnly = options.transportCount-options.extenderOnlyCount <= i
			}
			strategy := silent
			if relays := i < options.relayedCount; relays && extenderOnly {
				strategy = relayedOnly
			} else if relays && options.mixedExtenders && i%2 == 0 {
				strategy = relayedOverTcp
			} else if relays {
				strategy = relayed
			} else if extenderOnly {
				strategy = silentOnly
			}
			targetMode := TransportModeAuto
			if options.h1Only {
				targetMode = TransportModeH1
			}
			transportSettings := *settings
			transportSettings.SendRouteObserver = func(_ Transport, _ Route, connected bool) {
				device.noteConnection(i, connected)
			}
			transportSettings.StartDisabled = options.transportCount-options.heldCount <= i
			if options.holdsRoutes {
				transportSettings.TransportGenerator = func() (Transport, Transport) {
					device.holdRoutes(ctx)
					return NewSendGatewayTransport(), NewReceiveGatewayTransport()
				}
			}
			device.transports = append(device.transports, NewPlatformTransportWithTargetMode(
				ctx,
				strategy,
				NewRouteManagerWithLogger(ctx, strconv.Itoa(i), NewNoopLogger()),
				"wss://"+carrierTestConnectHost,
				&ClientAuth{ByJwt: "synthetic", InstanceId: NewId(), AppVersion: "test"},
				targetMode,
				&transportSettings,
			))
		}
		for range options.transportCount - options.laterCount {
			device.addTransport()
		}

		// also when the test fails
		defer func() {
			for _, transport := range device.transports {
				transport.Close()
			}
			carrierTestCancelAndWait(cancel)
			extender.Close()
			extenderSocket.Close()
			workers.Wait()
			device.h1Front.close()
			device.limitedFront.close()
			device.unansweredFront.close()
			h3Front.close()
		}()
		synctest.Wait()
		device.startPreemptedCount = device.budget.Stats().PreemptedH3Count

		test(t, device)
	})
}

// Serves one carrier's request of the extender, and relays the stream that
// follows it to the platform.
func relayLeaseTestCarrier(w http.ResponseWriter, r *http.Request, dialPlatform func() net.Conn) {
	headerBytes := make([]byte, r.ContentLength)
	if _, err := io.ReadFull(r.Body, headerBytes); err != nil {
		return
	}
	if err := ProtoUnmarshal(headerBytes, &protocol.ExtenderHeader{}); err != nil {
		return
	}
	frameBytes, err := ExtenderResponseFrame(DefaultExtenderFormatSettings(), &protocol.ExtenderResponse{})
	if err != nil {
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write(frameBytes)
	stream := w.(http3.HTTPStreamer).HTTPStream()
	platform := dialPlatform()
	defer platform.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(platform, stream)
		platform.Close()
	}()
	io.Copy(stream, platform)
	stream.CancelRead(quic.StreamErrorCode(http3.ErrCodeRequestCanceled))
	stream.Close()
	<-done
}

// A connection to the extender over tcp and tls, which relays what follows its request
// to the platform.
func (self *leaseTestDevice) dialTcpExtender(certificate tls.Certificate, dialPlatform func() net.Conn) net.Conn {
	client, peer := net.Pipe()
	self.h1Front.workers.Add(1)
	go func() {
		defer self.h1Front.workers.Done()
		defer peer.Close()
		conn := tls.Server(peer, &tls.Config{Certificates: []tls.Certificate{certificate}})
		reader := bufio.NewReader(conn)
		request, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		headerBytes := make([]byte, request.ContentLength)
		if _, err := io.ReadFull(request.Body, headerBytes); err != nil {
			return
		}
		if err := ProtoUnmarshal(headerBytes, &protocol.ExtenderHeader{}); err != nil {
			return
		}
		frameBytes, err := ExtenderResponseFrame(DefaultExtenderFormatSettings(), &protocol.ExtenderResponse{})
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(frameBytes), frameBytes); err != nil {
			return
		}
		platform := dialPlatform()
		defer platform.Close()
		done := make(chan struct{})
		go func() {
			defer close(done)
			io.Copy(platform, reader)
			platform.Close()
		}()
		io.Copy(conn, platform)
		peer.Close()
		<-done
	}()
	return client
}

func (self *leaseTestDevice) holdRoutes(ctx context.Context) {
	if !self.holdsRoutes.Load() {
		return
	}
	hold := make(chan struct{})
	select {
	case self.routeHolds <- hold:
	case <-ctx.Done():
		return
	}
	select {
	case <-hold:
	case <-ctx.Done():
	}
}

func (self *leaseTestDevice) noteConnection(i int, connected bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !connected {
		self.liveCounts[i] -= 1
		if self.liveCounts[i] == 0 {
			self.lostCounts[i] += 1
		}
		return
	}
	self.liveCounts[i] += 1
	if self.liveCounts[i] < 2 {
		return
	}
	// h1 has connected, and h3 still has its lease
	self.overlapCount += 1
	if stats := self.budget.Stats(); stats.TotalByteCount < stats.UsedByteCount+stats.CarrierRoomByteCount {
		self.overdrawn = append(self.overdrawn, stats)
	}
}

// The phone is on another network, as NetworkChanged tells its strategies and
// then its transports.
func (self *leaseTestDevice) changeNetwork() {
	for _, strategy := range self.strategies {
		strategy.networkChanged()
	}
	for _, transport := range self.transports {
		transport.networkChanged()
	}
}

// How many transports are connected, and per transport how often it lost its
// last connection.
func (self *leaseTestDevice) connections() (connectedCount int, lostCounts []int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, liveCount := range self.liveCounts {
		if 0 < liveCount {
			connectedCount += 1
		}
	}
	return connectedCount, slices.Clone(self.lostCounts)
}

func (self *leaseTestDevice) h1Count() (count int) {
	for _, transport := range self.transports {
		if mode, _ := transport.activeMode(); mode == TransportModeH1 {
			count += 1
		}
	}
	return
}

// Waits until done holds, for up to the duration on the test's clock.
func (self *leaseTestDevice) wait(t *testing.T, what string, duration time.Duration, done func() bool) {
	t.Helper()
	for endTime := time.Now().Add(duration); !done(); time.Sleep(10 * time.Millisecond) {
		if !time.Now().Before(endTime) {
			connectedCount, lostCounts := self.connections()
			t.Fatalf("%s: not in %s. %d connected, %d over h1, lost %v: %+v", what, duration, connectedCount, self.h1Count(), lostCounts, self.budget.Stats())
		}
	}
}

// Fails when a transport other than except lost its connection, or a lease was
// asked for its memory.
func (self *leaseTestDevice) checkKept(t *testing.T, except ...int) {
	t.Helper()
	self.checkConnectionsKept(t, except...)
	if stats := self.budget.Stats(); stats.PreemptedH3Count != self.startPreemptedCount {
		t.Errorf("h1 claims revoked %d h3 leases: %+v", stats.PreemptedH3Count-self.startPreemptedCount, stats)
	}
}

// Fails when a transport other than except lost its connection, or the claims
// were more than the budget.
func (self *leaseTestDevice) checkConnectionsKept(t *testing.T, except ...int) {
	t.Helper()
	_, lostCounts := self.connections()
	for i, lostCount := range lostCounts {
		if 0 < lostCount && !slices.Contains(except, i) {
			t.Errorf("transport %d lost its connection %d times", i, lostCount)
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if 0 < len(self.overdrawn) {
		t.Errorf("the claims of h1 and h3 were more than the budget: %+v", self.overdrawn)
	}
}

// h3 carries 5 transports, tcp is blocked, and the extender of one works while
// that of the others is silent. That one connects over h1, and the others go on
// dialing h1 for ten minutes. None loses its connection for it.
func TestAutoTransportsKeepH3WhenOneExtenderWorksAndAnotherIsSilent(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 5, relayedCount: 1}, func(t *testing.T, device *leaseTestDevice) {
		device.wait(t, "every h3 connects", time.Minute, func() bool {
			connectedCount, _ := device.connections()
			return connectedCount == 5
		})
		time.Sleep(time.Minute)
		device.checkKept(t)
		device.extenderWorks.Store(true)
		device.wait(t, "h1 connects through the extender that works", 10*time.Minute, func() bool {
			return device.h1Count() == 1
		})
		dialCount := device.extenderDialCount.Load()
		time.Sleep(10 * time.Minute)
		if device.extenderDialCount.Load() == dialCount {
			t.Error("no other transport dialed its extender")
		}
		if connectedCount, _ := device.connections(); connectedCount != 5 || device.h1Count() != 1 {
			t.Errorf("%d of 5 transports are connected, %d over h1", connectedCount, device.h1Count())
		}
		device.checkKept(t)
	})
}

// The same, and the h1 connection breaks each time it has been up for a minute,
// and comes back. Only the transport it is of loses a connection.
func TestAutoTransportsKeepH3WhileAnH1ConnectsAndBreaksAgain(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 5, relayedCount: 1}, func(t *testing.T, device *leaseTestDevice) {
		device.wait(t, "every h3 connects", time.Minute, func() bool {
			connectedCount, _ := device.connections()
			return connectedCount == 5
		})
		device.extenderWorks.Store(true)
		for i := range 10 {
			device.wait(t, "h1 connects through the extender that works", 10*time.Minute, func() bool {
				return device.h1Front.connectCount() == i+1 && device.h1Count() == 1
			})
			time.Sleep(time.Minute)
			device.checkKept(t, 0)
			device.h1Front.drop()
		}
	})
}

// h3 carries as many of 12 transports as have room beside the h1 dials, for five
// minutes in which tcp is blocked and the extender is silent. Then tcp works,
// and all 12 come to be connected over h1. A transport that h3 carried has both
// for a moment, within the budget, and never none.
func TestAutoTransportsGoOverToH1WithoutAGapOnceTcpWorks(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 12}, func(t *testing.T, device *leaseTestDevice) {
		time.Sleep(5 * time.Minute)
		connectedCount, _ := device.connections()
		if connectedCount < 6 {
			t.Errorf("h3 carries %d of 12 transports, want at least 6: %+v", connectedCount, device.budget.Stats())
		}
		device.checkKept(t)
		device.tcpWorks.Store(true)
		device.wait(t, "every transport connects over h1", 10*time.Minute, func() bool {
			return device.h1Count() == 12
		})
		// the lease of a transport that h1 connects may be revoked for the next
		// one, and nothing else may
		device.checkConnectionsKept(t)
		if device.overlapCount < connectedCount {
			t.Errorf("%d transports had h1 beside h3, want the %d that h3 carried", device.overlapCount, connectedCount)
		}
	})
}

// h3 carries transports, and tcp works again. Each comes over to h1, and there is
// a moment between its h1 connection and the routes of that. All that follows from
// the connection happens in this moment, and h3 still carries the transport. Others
// used to have the memory of its h3 as soon as the h1 connection was made, and the
// transport had no connection until the routes were there. A device without an
// extender does not do that either.
func TestH3CarriesATransportUntilItsH1ConnectionHasItsRoutes(t *testing.T) {
	for _, options := range []leaseTestDeviceOptions{
		{transportCount: 12, holdsRoutes: true},
		{transportCount: 8, noExtender: true, holdsRoutes: true},
	} {
		runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
			time.Sleep(5 * time.Minute)
			if connectedCount, _ := device.connections(); connectedCount == 0 {
				t.Errorf("h3 carries none of %d transports: %+v", options.transportCount, device.budget.Stats())
			}
			device.checkKept(t)
			device.holdsRoutes.Store(true)
			device.tcpWorks.Store(true)
			timeout := time.After(10 * time.Minute)
			for made := true; made || device.h1Count() < options.transportCount; {
				made = false
				select {
				case hold := <-device.routeHolds:
					synctest.Wait()
					close(hold)
					made = true
				case <-time.After(time.Minute):
				case <-timeout:
					t.Fatalf("%d of %d transports are connected over h1: %+v", device.h1Count(), options.transportCount, device.budget.Stats())
				}
			}
			device.checkConnectionsKept(t)
		})
	}
}

// A transport came over from h3 to h1 without an extender, and h3 is still there for
// a while when the h1 connection is lost. In the moment in which that one has no more
// routes and is not over yet, another transport asks for memory. It does not get that
// of h3, which carries the transport again. It used to, since the h1 connection still
// counted, and the transport lost both at once.
func TestH3CarriesATransportOnceItsH1ConnectionHasNoRoutes(t *testing.T) {
	var device *leaseTestDevice
	var asks atomic.Pointer[carrierRoomTestTransport]
	asked := false
	runLeaseTestDevice(t, leaseTestDeviceOptions{
		transportCount: 1,
		noExtender:     true,
		routesRemoved: func() {
			other := asks.Load()
			if other == nil || asked {
				return
			}
			asked = true
			lease := device.transports[0].h3BudgetReservation
			if availableModes, _ := device.transports[0].modesAvailable(); !lease.IsAcquired() || !availableModes[TransportModeH3] {
				t.Errorf("h3 is not there beside the h1 connection: %+v", device.budget.Stats())
			}
			if other.ask() {
				t.Errorf("there is memory for the other transport: %+v", device.budget.Stats())
			}
			select {
			case <-lease.PreemptNotify():
				t.Error("h3 is all that the transport has, and another one gets its memory")
			default:
			}
		},
	}, func(t *testing.T, phone *leaseTestDevice) {
		device = phone
		device.wait(t, "h3 carries the transport", time.Minute, func() bool {
			connectedCount, _ := device.connections()
			return connectedCount == 1
		})
		transport := device.transports[0]
		waiting := newCarrierRoomTestTransport(device.budget, "other", PlatformTransportBudgetPriorityForeground)
		if !waiting.ask() || !waiting.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
			t.Fatalf("the other transport has no h1, or keeps it: %+v", device.budget.Stats())
		}
		waiting.claim.noteDial(true)
		device.directLifeNanos.Store(int64(2 * transport.settings.H1DirectProofTimeout))
		device.tcpWorks.Store(true)
		device.wait(t, "h1 connects the transport", time.Minute, func() bool { return device.h1Count() == 1 })
		device.directLifeNanos.Store(0)
		time.Sleep(transport.settings.H1DirectProofTimeout + time.Second)
		// what the transport has is all of the budget
		stats := device.budget.Stats()
		device.budget.SetWithheld(stats.TotalByteCount-stats.UsedByteCount, 0)
		asks.Store(waiting)
		time.Sleep(transport.settings.H1DirectProofTimeout)
		synctest.Wait()
		if !asked {
			t.Error("the h1 connection was not lost")
		}
		waiting.claim.Release()
		device.checkConnectionsKept(t)
	})
}

// h3 carries as many of 12 transports as have room, and the phone moves to a
// network on which tcp works. The change ends every h3 connection, and h3 is back
// a moment later. Every transport waits for its h1 claim then, those without a
// connection before those that h3 carried: the budget admitted none for a while,
// and has its free memory again in that moment. All 12 come to be connected over
// h1, one after another. In the moment in which h3 connected none, the first h1
// claims used to take the room to change over too, and some of the 12 had no
// connection from then on.
func TestAutoTransportsGoOverToH1AfterANetworkChange(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 12}, func(t *testing.T, device *leaseTestDevice) {
		device.refused.Store(true)
		time.Sleep(5 * time.Minute)
		carriedCount, _ := device.connections()
		if carriedCount < 6 || carriedCount == 12 {
			t.Fatalf("h3 carries %d of 12 transports, want at least 6 and not all: %+v", carriedCount, device.budget.Stats())
		}
		// all but what the leases have
		stats := device.budget.Stats()
		device.budget.SetWithheld(stats.TotalByteCount-ByteCount(carriedCount)*device.transports[0].h3BudgetReservation.byteCount, 0)
		device.wait(t, "every h1 claim is given back", 5*time.Minute, func() bool {
			return !slices.ContainsFunc(device.transports, func(transport *PlatformTransport) bool {
				return transport.h1BudgetReservation.IsAcquired()
			})
		})

		device.h3Front.disconnect()
		device.wait(t, "every h3 connection ends", time.Second, func() bool {
			connectedCount, _ := device.connections()
			return connectedCount == 0
		})
		device.tcpWorks.Store(true)
		for _, transport := range device.transports {
			transport.networkChanged()
		}
		// each waits for h1 alone by then, and h3 is not back
		time.Sleep(10 * time.Millisecond)
		if connectedCount, _ := device.connections(); 0 < connectedCount {
			t.Fatalf("h3 is back for %d transports before the h1 claims are admitted", connectedCount)
		}
		func() {
			device.budget.root.mutex.Lock()
			defer device.budget.root.mutex.Unlock()
			for _, transport := range device.transports {
				if transport.h3BudgetReservation.acquired {
					device.budget.nextSequence += 1
					transport.h1BudgetReservation.sequence = device.budget.nextSequence
				}
			}
		}()
		device.budget.SetWithheld(0, 0)
		device.wait(t, "every transport connects over h1", 10*time.Minute, func() bool {
			return device.h1Count() == 12
		})
	})
}

// How often 5 transports that h3 carries dial h1 in an hour in which tcp is
// blocked. A dial takes up to 15 s, and with a claim that was never given back
// the next one follows after 5 s, which was 810 to 850 tcp dials here. The claims
// that were given back wait for longer after each dial, and dial in turns.
func TestBlockedTcpIsNotDialedMoreOftenBesideH3(t *testing.T) {
	runLeaseTestDevice(t, leaseTestDeviceOptions{transportCount: 5}, func(t *testing.T, device *leaseTestDevice) {
		time.Sleep(time.Hour)
		device.checkKept(t)
		if dialCount := device.tcpDialCount.Load(); dialCount == 0 || 810 < dialCount {
			t.Errorf("%d tcp dials and %d extender dials, want at most 810 of each", dialCount, device.extenderDialCount.Load())
		}
	})
}

// Whether the dial of ctx is the one of a transport that leaves its extender.
func isLeaseTestMove(ctx context.Context) bool {
	dial := h1ExtenderDialFrom(ctx)
	if dial == nil || dial.claim == nil {
		return false
	}
	dial.claim.budget.root.mutex.Lock()
	defer dial.claim.budget.root.mutex.Unlock()
	return dial.claim.move.trial || dial.claim.move.moving
}
