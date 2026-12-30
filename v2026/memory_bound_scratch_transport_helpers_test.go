package connect

// Helpers of the transport scratch memory bounds
// (memory_bound_scratch_transport_test.go): the iOS 32/32 carrier settings,
// a platform peer in a process of its own, and the process measures.
//
// The peer runs in a separate process of this test binary
// (TestMemoryBoundScratchTransportPeer), so what it allocates for its tls,
// QUIC, upgrade and echo is never counted as the client's. It serves the h1
// carrier (tls 1.3, then the h1+ framed upgrade or a WebSocket) and the h3
// carrier (QUIC with the hybrid auth and both lanes), echoes every message,
// and on a command holds the upgrades and auth answers it receives, so a test
// can hold dials in flight at an exact point, the 101 or the auth answer not
// yet sent. It reports its counts on its stdout as they change; the client
// reads them into a monitor, so a test waits on the peer's state, never on
// time.
//
// The measuring test runs in a fresh process of its own
// (allocationsInFreshProcess), so the process's allocation and stack counts
// are the client's alone.

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The peer process's directory: its certificate chain and key.
const memoryBoundScratchTransportPeerDirEnv = "URNETWORK_TEST_SCRATCH_TRANSPORT_PEER_DIR"

// Whether the peer issues tls session tickets ("1") or not.
const memoryBoundScratchTransportPeerTicketsEnv = "URNETWORK_TEST_SCRATCH_TRANSPORT_PEER_TICKETS"

// The directory memoryBoundScratchTransportAllocationPerOp writes its
// allocation profiles to, when set.
const memoryBoundScratchTransportProfileDirEnv = "URNETWORK_TEST_SCRATCH_PROFILE_DIR"

// Runs the tests skipped as unbounded on main ("1"), for the fix that bounds
// them.
const memoryBoundScratchTransportUnboundedEnv = "URNETWORK_TEST_SCRATCH_UNBOUNDED"

// The QUIC application protocol the h3 carrier and the peer agree on.
const memoryBoundScratchTransportAlpn = "scratch-transport"

// The packet tunnel's target and Go soft limit, 32/32 (sdk
// iosPacketTunnelMemoryTargetByteCount, applyIosDeviceLocalSettings).
const memoryBoundScratchTransportIosTargetByteCount = 32 * 1024 * 1024

// The iOS dial ledger, the connect ledger of the device's split: a
// thirty-second of the 32-MiB target (sdk deviceLocalTransferMemory.dialBudget).
const memoryBoundScratchTransportIosDialLedgerByteCount = 1024 * 1024

// The h1 ack lane of an iOS window carrier (sdk mobileH1AckPriorityBufferSize
// scaled to the 32-MiB target, mobileTargetScaledCount).
const memoryBoundScratchTransportIosH1AckPriorityBufferSize = 10

// Skips a test that fails on main because the scratch it measures is charged
// to no ledger, with the measurement that showed it, unless
// URNETWORK_TEST_SCRATCH_UNBOUNDED=1 runs it for the fix that bounds it.
func memoryBoundScratchTransportSkipUnbounded(t *testing.T, reason string) {
	t.Helper()
	if os.Getenv(memoryBoundScratchTransportUnboundedEnv) == "1" {
		return
	}
	t.Skip(reason)
}

// The process the packet tunnel runs the device in, as sdk.SetMemoryLimit
// sets it on iOS: connect's sizing target and the Go soft limit, both 32 MiB.
// Restored at cleanup.
func memoryBoundScratchTransportIosProcess(t *testing.T) {
	t.Helper()
	previousTarget := MemoryBudget()
	previousSoftLimit := debug.SetMemoryLimit(memoryBoundScratchTransportIosTargetByteCount)
	SetMemoryBudget(memoryBoundScratchTransportIosTargetByteCount)
	t.Cleanup(func() {
		SetMemoryBudget(previousTarget)
		debug.SetMemoryLimit(previousSoftLimit)
	})
}

// The settings of one iOS window carrier, as the sdk builds them
// (newDeviceLocalPlatformTransportSettingsForProfile at the 32-MiB target with
// the low-memory profile, then windowPlatformTransportSettings): the mobile
// carrier policy, the h1 ack lane, the device's carrier budget (8 MiB) and
// its dial ledger (1 MiB). Every carrier a test builds from one call shares
// that budget and ledger, as a device's carriers do. The re-dial spread is
// off, as in the other transport tests (testingDefaultPlatformTransportSettings),
// so a dropped connection re-dials when the test expects it.
func memoryBoundScratchTransportIosSettings(t *testing.T) *PlatformTransportSettings {
	t.Helper()
	settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(memoryBoundScratchTransportIosTargetByteCount)
	ApplyMobilePlatformTransportMemoryPolicy(settings, memoryBoundScratchTransportIosTargetByteCount)
	settings.H1AckPriorityBufferSize = memoryBoundScratchTransportIosH1AckPriorityBufferSize
	settings.PlatformTransportBudget = NewMobilePlatformTransportBudgetForMemoryTarget(memoryBoundScratchTransportIosTargetByteCount)
	settings.DialMemoryBudget = NewTransferMemoryBudget(memoryBoundScratchTransportIosDialLedgerByteCount)
	settings.Log = NewNoopLogger()
	// the iOS profile the sdk's constructors build
	// (sdk TestMemoryBoundScratchTransportIosCarrierProfileIsTheMeasuredOne)
	stats := settings.PlatformTransportBudget.Stats()
	if stats.TotalByteCount != mib(8) || settings.H1BudgetByteCount != kib(256) ||
		settings.H1MemoryReservationByteCount() != ByteCount(631828+testPhoneSmallSendPlaceCount*4108) ||
		settings.H3BudgetByteCount != testPhoneH3ClaimByteCount || settings.H1DialMemoryByteCount != kib(400) ||
		settings.H1DialRetryMemoryByteCount != kib(224) || settings.H3DialMemoryByteCount != kib(448) ||
		settings.DialMemoryBudget.TotalByteCount() != mib(1) ||
		!settings.h1RetainedByteAccounting || !settings.h3RetainedByteAccounting {
		t.Fatalf("the iOS carrier profile drifted: budget=%+v h1=%d h3=%d h1 dial=%d h1 retry=%d h3 dial=%d dial ledger=%d",
			stats, settings.H1BudgetByteCount, settings.H3BudgetByteCount, settings.H1DialMemoryByteCount,
			settings.H1DialRetryMemoryByteCount, settings.H3DialMemoryByteCount, settings.DialMemoryBudget.TotalByteCount())
	}
	return settings
}

// The platform's host in these tests: the peer, named by its address.
const memoryBoundScratchTransportPlatformHost = "127.0.0.1"

// The platform's host by name, for the dials that offer ECH (a name an ECH
// hello can carry), and the public name of the peer's ECH config. Visibly
// synthetic; the strategy's dial maps the name to the peer.
const (
	memoryBoundScratchTransportEchHost       = "connect.platform.example"
	memoryBoundScratchTransportEchPublicName = "ech-public.platform.example"
)

// A client strategy for the peer with connect's defaults (the Chrome hello,
// the normal and resilient dialers, the parallel block), trusting the peer's
// root, with the policies a PQ-on app's space gives the platform's host
// (sdk newNetworkSpaceWithConnectSettingsAndApiAlt, DefaultPostQuantumEncryption):
// the hybrid key exchange required, and the platform's ML-DSA-87 proof asked
// for and checked on every dial, in log mode. The platform url names the peer
// by its address, so no lookup is made.
//
// Returns the count of platform checks the strategy finished, by their note:
// over QUIC the check runs beside the auth, so a test that closes a carrier
// right after it connected waits for the count, or the close cuts the check
// short and the op leaves it out.
func memoryBoundScratchTransportStrategy(t *testing.T, ctx context.Context, peer *memoryBoundScratchTransportPeer) (*ClientStrategy, *MonitorValue[int]) {
	t.Helper()
	return memoryBoundScratchTransportStrategyWithEch(t, ctx, peer, nil)
}

// memoryBoundScratchTransportStrategy for the platform's host by name
// (memoryBoundScratchTransportEchHost), whose dials offer ECH with the config
// list the strategy's ECH store holds, as the store of a space holds the
// edge's (sdk newSpaceEchConfigStore): the peer's own, which it accepts, or a
// stale one, which it rejects with its own as the retry configs. The
// strategy's stream dial maps the name to the peer.
func memoryBoundScratchTransportEchStrategy(t *testing.T, ctx context.Context, peer *memoryBoundScratchTransportPeer, stale bool) (*ClientStrategy, *MonitorValue[int]) {
	t.Helper()
	configList := peer.echConfigList
	if stale {
		configList = peer.staleEchConfigList
	}
	return memoryBoundScratchTransportStrategyWithEch(t, ctx, peer, configList)
}

// The strategy of memoryBoundScratchTransportStrategy, by name with ECH
// offering echConfigList when it is set.
func memoryBoundScratchTransportStrategyWithEch(t *testing.T, ctx context.Context, peer *memoryBoundScratchTransportPeer, echConfigList []byte) (*ClientStrategy, *MonitorValue[int]) {
	t.Helper()
	host := memoryBoundScratchTransportPlatformHost
	if echConfigList != nil {
		host = memoryBoundScratchTransportEchHost
	}
	settings := DefaultClientStrategySettings()
	settings.Log = NewNoopLogger()
	settings.ConnectSettings.Log = NewNoopLogger()
	tlsConfig := settings.TlsConfig.Clone()
	tlsConfig.RootCAs = peer.rootPool
	settings.TlsConfig = tlsConfig
	settings.KeyExchangePolicy = NewKeyExchangePolicy([]string{host}, DefaultKeyExchangeSettings())
	settings.KeyExchangePolicy.SetPostQuantumRequired(true)
	settings.PlatformAuthPolicy = newMemoryBoundScratchTransportPlatformAuthPolicy(t, host)
	if echConfigList != nil {
		store := NewEchConfigStore(ctx, []string{host}, DefaultEchSettings())
		if _, err := store.SetConfigList(echConfigList, EchConfigSourceBundle); err != nil {
			t.Fatal(err)
		}
		settings.EchConfigStore = store
		peerAddr := fmt.Sprintf("127.0.0.1:%d", peer.tcpPort)
		settings.ConnectSettings.DialContextSettings = &DialContextSettings{
			DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
				if address != fmt.Sprintf("%s:%d", host, peer.tcpPort) {
					return nil, fmt.Errorf("the platform is at %s, not %s", host, address)
				}
				return (&net.Dialer{}).DialContext(ctx, "tcp", peerAddr)
			},
		}
	}
	checks := NewMonitorValue(0)
	settings.PlatformAuthPolicy.noteObserverForTest = func(string, string) {
		checks.Update(func(count int) int { return count + 1 })
	}
	return NewClientStrategy(ctx, settings), checks
}

// Waits until the strategy finished want platform checks.
func memoryBoundScratchTransportWaitChecks(t *testing.T, phase string, checks *MonitorValue[int], want int) {
	t.Helper()
	deadline := time.After(60 * time.Second)
	for {
		count, notify := checks.Get()
		if want <= count {
			return
		}
		select {
		case <-notify:
		case <-deadline:
			t.Fatalf("%s: %d platform checks, want %d", phase, count, want)
		}
	}
}

// A PQ-on platform auth policy pinning the root of the peer's platform key
// (platformAuthTestKey 0x01), for the platform's host, at the platform auth
// tests' clock.
func newMemoryBoundScratchTransportPlatformAuthPolicy(t *testing.T, host string) *PlatformAuthPolicy {
	t.Helper()
	root := platformAuthTestKey(t, 0x01)
	roots, err := protocol.NewPlatformRoots(protocol.PlatformRootKey{
		Kind:      protocol.PlatformKeyKindMlDsa87,
		PublicKey: root.PublicKey().Bytes(),
	})
	if err != nil {
		t.Fatal(err)
	}
	policy := NewPlatformAuthPolicy(roots, nil, []string{host}, "2026.12.9-1120000000", DefaultPlatformAuthSettings())
	policy.setNowForTest(func() time.Time { return platformAuthTestNow })
	policy.SetPostQuantum(true)
	return policy
}

// A carrier to the peer in the mode, on the strategy, its receive route in
// routes. It takes a copy of settings, as the window generator gives each
// window's carrier (ApiMultiClientGenerator.createPlatformTransport), so the
// copies share the budget, the ledger and the hooks.
func newMemoryBoundScratchTransport(
	ctx context.Context,
	peer *memoryBoundScratchTransportPeer,
	strategy *ClientStrategy,
	routes *RouteManager,
	mode TransportMode,
	settings *PlatformTransportSettings,
) *PlatformTransport {
	copied := *settings
	platformUrl := peer.h1Url
	if mode != TransportModeH1 {
		if mode != TransportModeAuto {
			platformUrl = "https://" + memoryBoundScratchTransportPlatformHost
		}
		copied.H3Port = peer.h3Port
		quicTlsConfig := settings.QuicTlsConfig.Clone()
		quicTlsConfig.RootCAs = peer.rootPool
		quicTlsConfig.NextProtos = []string{memoryBoundScratchTransportAlpn}
		copied.QuicTlsConfig = quicTlsConfig
	}
	return NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		routes,
		platformUrl,
		&ClientAuth{
			ByJwt:      "synthetic-scratch-transport",
			InstanceId: NewId(),
			AppVersion: "test",
		},
		mode,
		&copied,
	)
}

// An h1 carrier to the peer by the platform's name
// (memoryBoundScratchTransportEchHost), on a strategy of
// memoryBoundScratchTransportEchStrategy, with a copy of settings.
func newMemoryBoundScratchTransportByName(
	ctx context.Context,
	peer *memoryBoundScratchTransportPeer,
	strategy *ClientStrategy,
	routes *RouteManager,
	settings *PlatformTransportSettings,
) *PlatformTransport {
	copied := *settings
	return NewPlatformTransportWithTargetMode(
		ctx,
		strategy,
		routes,
		fmt.Sprintf("wss://%s:%d", memoryBoundScratchTransportEchHost, peer.tcpPort),
		&ClientAuth{
			ByJwt:      "synthetic-scratch-transport",
			InstanceId: NewId(),
			AppVersion: "test",
		},
		TransportModeH1,
		&copied,
	)
}

// Ends every wait of the carriers' pre-dial pacing at once, so their dials
// start together, as the dials of a kick do (KickReconnectLimit). The pacing
// only spreads the dials in time; the ledgers bound them either way.
func memoryBoundScratchTransportImmediatePacing(settings *PlatformTransportSettings) {
	settings.pacingAfterForTest = func(time.Duration) <-chan time.Time {
		elapsed := make(chan time.Time, 1)
		elapsed <- time.Time{}
		return elapsed
	}
}

// Makes every h1 dial one attempt, for the tests that measure what one
// allocates against what one is charged. A dial whose tls and upgrade take
// over H1DialSpareMinTimeout, one second, as they can under -race on a busy
// host, starts a spare beside it (net_http_dial_spare.go), which reserves its
// own charge and makes a handshake of its own. The minute is the tests' wait
// for a connection.
func memoryBoundScratchTransportOneAttempt(settings *PlatformTransportSettings) {
	settings.H1DialSpareMinTimeout = time.Minute
}

// Counts the carriers that start waiting for the dial ledger.
func memoryBoundScratchTransportCountDialWaits(settings *PlatformTransportSettings) *MonitorValue[int] {
	waits := NewMonitorValue(0)
	settings.dialMemoryWaitForTest = func() {
		waits.Update(func(count int) int { return count + 1 })
	}
	return waits
}

// Waits until the count of connections the observer saw reaches want.
func memoryBoundScratchTransportWaitConnected(t *testing.T, phase string, connections *MonitorValue[testingTransportConnectionCounts], want int) {
	t.Helper()
	if counts, ok := waitTestingTransportConnections(connections, 60*time.Second, func(counts testingTransportConnectionCounts) bool {
		return want <= counts.connected
	}); !ok {
		t.Fatalf("%s: %d connections, want %d", phase, counts.connected, want)
	}
}

// Every dial on the strategies checked the platform's proof and found it
// good: the measured dials include the platform check.
func memoryBoundScratchTransportAssertVerified(t *testing.T, strategies ...*ClientStrategy) {
	t.Helper()
	for i, strategy := range strategies {
		outcomes := platformAuthTestOutcomes(strategy.PlatformAuthPolicy())
		if outcomes[PlatformAuthOutcomeVerified] == 0 || len(outcomes) != 1 {
			t.Errorf("strategy %d: platform auth outcomes %v, want only verified", i, outcomes)
		}
	}
}

// The send route of each connection the carriers make, in order, by their
// observer, for up to capacity connections.
func memoryBoundScratchTransportObserveRoutes(settings *PlatformTransportSettings, capacity int) <-chan Route {
	routes := make(chan Route, capacity)
	observer := settings.SendRouteObserver
	settings.SendRouteObserver = func(transport Transport, route Route, connected bool) {
		if observer != nil {
			observer(transport, route, connected)
		}
		if connected {
			select {
			case routes <- route:
			default:
			}
		}
	}
	return routes
}

// What the peer has done so far.
type memoryBoundScratchTransportPeerCounts struct {
	// tls hellos it read, on tcp and QUIC
	hellos int
	// upgrades and auth answers it holds now
	parked int
	// connections upgraded or answered and not closed yet
	live int
	// connections upgraded or answered so far
	connected int
	// 1 while it holds
	holding int
}

// The peer process, seen from the test.
type memoryBoundScratchTransportPeer struct {
	h1Url    string
	tcpPort  int
	h3Port   int
	rootPool *x509.CertPool
	// the peer's ECH config list, and a stale one it has no key for
	echConfigList      []byte
	staleEchConfigList []byte
	counts             *MonitorValue[memoryBoundScratchTransportPeerCounts]
	stdin              io.WriteCloser
}

// Starts the peer process, with session tickets or without. Without them,
// every dial is a full handshake, as every dial of a tunnel start is.
func startMemoryBoundScratchTransportPeer(t *testing.T, tickets bool) *memoryBoundScratchTransportPeer {
	t.Helper()
	dir := t.TempDir()
	rootPool := memoryBoundScratchTransportWriteChain(t, dir)
	echConfigList := memoryBoundScratchTransportWriteEchKey(t, dir, 1, true)
	staleEchConfigList := memoryBoundScratchTransportWriteEchKey(t, dir, 2, false)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	command := exec.CommandContext(ctx, executable,
		"-test.run=^TestMemoryBoundScratchTransportPeer$",
		"-test.v",
		"-test.count=1",
		"-test.timeout=30m",
	)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, allocationCountRootEnv+"=") &&
			!strings.HasPrefix(entry, allocationCountForeignEnv+"=") {
			command.Env = append(command.Env, entry)
		}
	}
	ticketsValue := "0"
	if tickets {
		ticketsValue = "1"
	}
	command.Env = append(command.Env,
		memoryBoundScratchTransportPeerDirEnv+"="+dir,
		memoryBoundScratchTransportPeerTicketsEnv+"="+ticketsValue,
	)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	peer := &memoryBoundScratchTransportPeer{
		rootPool:           rootPool,
		echConfigList:      echConfigList,
		staleEchConfigList: staleEchConfigList,
		counts:             NewMonitorValue(memoryBoundScratchTransportPeerCounts{}),
		stdin:              stdin,
	}
	ports := make(chan [2]int, 1)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) == 0 {
				continue
			}
			switch fields[0] {
			case "SCRATCH_PEER_PORTS":
				if len(fields) == 3 {
					tcpPort, _ := strconv.Atoi(fields[1])
					udpPort, _ := strconv.Atoi(fields[2])
					ports <- [2]int{tcpPort, udpPort}
				}
			case "SCRATCH_PEER":
				counts := memoryBoundScratchTransportPeerCounts{}
				for _, field := range fields[1:] {
					name, value, _ := strings.Cut(field, "=")
					n, _ := strconv.Atoi(value)
					switch name {
					case "hellos":
						counts.hellos = n
					case "parked":
						counts.parked = n
					case "live":
						counts.live = n
					case "connected":
						counts.connected = n
					case "holding":
						counts.holding = n
					}
				}
				peer.counts.Set(counts)
			}
		}
	}()
	t.Cleanup(func() {
		stdin.Close()
		done := make(chan struct{})
		go func() {
			command.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cancel()
			<-done
		}
		cancel()
		<-readDone
	})
	select {
	case p := <-ports:
		peer.h1Url = fmt.Sprintf("wss://127.0.0.1:%d", p[0])
		peer.tcpPort = p[0]
		peer.h3Port = p[1]
	case <-time.After(30 * time.Second):
		t.Fatal("the peer process gave no ports")
	}
	return peer
}

// Sends the peer a command: hold, release or drop. A hold or a release
// returns once the peer reports it in force.
func (self *memoryBoundScratchTransportPeer) command(t *testing.T, command string) {
	t.Helper()
	if _, err := io.WriteString(self.stdin, command+"\n"); err != nil {
		t.Fatal(err)
	}
	switch command {
	case "hold":
		self.wait(t, command, func(counts memoryBoundScratchTransportPeerCounts) bool { return counts.holding == 1 })
	case "release":
		self.wait(t, command, func(counts memoryBoundScratchTransportPeerCounts) bool { return counts.holding == 0 })
	}
}

// Waits until the peer's counts satisfy done, and returns them. The bound is
// a failure deadline only; the wait ends on the peer's own report.
func (self *memoryBoundScratchTransportPeer) wait(t *testing.T, phase string, done func(memoryBoundScratchTransportPeerCounts) bool) memoryBoundScratchTransportPeerCounts {
	t.Helper()
	deadline := time.After(60 * time.Second)
	for {
		counts, notify := self.counts.Get()
		if done(counts) {
			return counts
		}
		select {
		case <-notify:
		case <-deadline:
			t.Fatalf("%s: the peer reached %+v", phase, counts)
		}
	}
}

// Makes an ECH key of the edge's kem (GenerateEchKey) and returns its config
// list. The peer's own (serve) goes to dir for the peer; a stale one stays
// with the client alone, so the peer rejects it.
func memoryBoundScratchTransportWriteEchKey(t *testing.T, dir string, configId uint8, serve bool) []byte {
	t.Helper()
	config, privateKey, err := GenerateEchKey(configId, memoryBoundScratchTransportEchPublicName, 32)
	if err != nil {
		t.Fatal(err)
	}
	configList, err := MarshalEchConfigList([][]byte{config})
	if err != nil {
		t.Fatal(err)
	}
	if serve {
		if err := os.WriteFile(filepath.Join(dir, "ech.config"), config, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ech.key"), privateKey, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return configList
}

// Writes a root, an intermediate and a leaf for 127.0.0.1, all ECDSA P-256 as
// the platform's are, and returns the pool of the root. The peer serves the
// leaf with the intermediate, so the client verifies a chain of two, as it
// does the platform's.
func memoryBoundScratchTransportWriteChain(t *testing.T, dir string) *x509.CertPool {
	t.Helper()
	newKey := func() *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	notBefore := time.Now().Add(-time.Hour)
	notAfter := time.Now().Add(24 * time.Hour)
	rootKey := newKey()
	rootTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "scratch transport root"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	rootDer, err := x509.CreateCertificate(rand.Reader, rootTemplate, rootTemplate, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(rootDer)
	if err != nil {
		t.Fatal(err)
	}
	intermediateKey := newKey()
	intermediateTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "scratch transport intermediate"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	intermediateDer, err := x509.CreateCertificate(rand.Reader, intermediateTemplate, root, &intermediateKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	intermediate, err := x509.ParseCertificate(intermediateDer)
	if err != nil {
		t.Fatal(err)
	}
	leafKey := newKey()
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{memoryBoundScratchTransportEchHost, memoryBoundScratchTransportEchPublicName},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDer, err := x509.CreateCertificate(rand.Reader, leafTemplate, intermediate, &leafKey.PublicKey, intermediateKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyDer, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	chain := append(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDer}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: intermediateDer})...,
	)
	if err := os.WriteFile(filepath.Join(dir, "chain.pem"), chain, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: leafKeyDer}), 0o600); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	return pool
}

// The peer's state, guarded by stateLock.
type memoryBoundScratchTransportPeerState struct {
	stateLock sync.Mutex
	counts    memoryBoundScratchTransportPeerCounts
	holding   bool
	release   chan struct{}
	closers   map[int]func()
	nextId    int
	out       io.Writer
}

// Reports the counts on stdout. Call with the lock held.
func (self *memoryBoundScratchTransportPeerState) reportWithLock() {
	fmt.Fprintf(self.out, "SCRATCH_PEER hellos=%d parked=%d live=%d connected=%d holding=%d\n",
		self.counts.hellos, self.counts.parked, self.counts.live, self.counts.connected, self.counts.holding)
}

// Counts a tls hello the peer read, on tcp or QUIC.
func (self *memoryBoundScratchTransportPeerState) noteHello() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.counts.hellos += 1
	self.reportWithLock()
}

// Parks the caller while the peer holds, until a release or done.
func (self *memoryBoundScratchTransportPeerState) park(done <-chan struct{}) {
	release := func() chan struct{} {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if !self.holding {
			return nil
		}
		self.counts.parked += 1
		self.reportWithLock()
		return self.release
	}()
	if release == nil {
		return
	}
	select {
	case <-release:
	case <-done:
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.counts.parked -= 1
	self.reportWithLock()
}

// Registers a live connection and its close; returns its unregister.
func (self *memoryBoundScratchTransportPeerState) connected(close func()) func() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	id := self.nextId
	self.nextId += 1
	self.closers[id] = close
	self.counts.live += 1
	self.counts.connected += 1
	self.reportWithLock()
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if _, ok := self.closers[id]; !ok {
			return
		}
		delete(self.closers, id)
		self.counts.live -= 1
		self.reportWithLock()
	}
}

// Runs a command of the test: hold, release or drop.
func (self *memoryBoundScratchTransportPeerState) command(command string) {
	var closes []func()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		switch command {
		case "hold":
			self.holding = true
			self.counts.holding = 1
			self.reportWithLock()
		case "release":
			self.holding = false
			self.counts.holding = 0
			close(self.release)
			self.release = make(chan struct{})
			self.reportWithLock()
		case "drop":
			for _, close := range self.closers {
				closes = append(closes, close)
			}
		}
	}()
	for _, close := range closes {
		close()
	}
}

// The peer process (see the file header). Skipped unless a test started it.
func TestMemoryBoundScratchTransportPeer(t *testing.T) {
	dir := os.Getenv(memoryBoundScratchTransportPeerDirEnv)
	if dir == "" {
		t.Skip("the peer process of the transport scratch bounds")
	}
	chainPem, err := os.ReadFile(filepath.Join(dir, "chain.pem"))
	if err != nil {
		t.Fatal(err)
	}
	keyPem, err := os.ReadFile(filepath.Join(dir, "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(chainPem, keyPem)
	if err != nil {
		t.Fatal(err)
	}
	// the platform's key, certified by the root the client pins
	front := newPlatformAuthTestFront(t, platformAuthTestKey(t, 0x01), platformAuthTestNow.Add(-time.Hour), platformAuthTestNow.Add(71*time.Hour))
	state := &memoryBoundScratchTransportPeerState{
		release: make(chan struct{}),
		closers: map[int]func(){},
		out:     os.Stdout,
	}
	echConfig, err := os.ReadFile(filepath.Join(dir, "ech.config"))
	if err != nil {
		t.Fatal(err)
	}
	echKey, err := os.ReadFile(filepath.Join(dir, "ech.key"))
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{certificate},
		// the edge's ECH key, and its config as the retry configs of a
		// rejection
		EncryptedClientHelloKeys: []tls.EncryptedClientHelloKey{{
			Config:      echConfig,
			PrivateKey:  echKey,
			SendAsRetry: true,
		}},
		MinVersion:             tls.VersionTLS12,
		SessionTicketsDisabled: os.Getenv(memoryBoundScratchTransportPeerTicketsEnv) != "1",
		GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
			state.noteHello()
			return nil, nil
		},
	}

	// h1: the h1+ framed upgrade, or a WebSocket, echoing every message
	echo := func(conn H1MessageConn) {
		for {
			messageType, message, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := conn.WriteMessage(messageType, message); err != nil {
				return
			}
		}
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			state.park(r.Context().Done())
			header := http.Header{}
			if asks, _ := ParsePlatformAuthRequestHeader(r.Header.Get(PlatformAuthRequestHeader)); asks {
				header.Set(PlatformAuthProofHeader, front.proofHeader(t, protocol.PlatformServiceConnect, r.TLS))
			}
			var conn H1MessageConn
			if IsFramedUpgrade(r, H1FramerProtocol) {
				upgraded, err := AcceptFramedUpgradeWithHeader(w, r, H1FramerProtocol, 0, header)
				if err != nil {
					return
				}
				framed, err := NewFramedMessageConn(upgraded, H1FramerProtocol, 16*1024, nil)
				if err != nil {
					upgraded.Close()
					return
				}
				conn = framed
			} else {
				ws, err := upgrader.Upgrade(w, r, header)
				if err != nil {
					return
				}
				conn = ws
			}
			unregister := state.connected(func() { conn.Close() })
			defer unregister()
			defer conn.Close()
			echo(conn)
		}),
		TLSConfig: tlsConfig.Clone(),
		// a dial the client abandons ends its handshake early
		ErrorLog: log.New(io.Discard, "", 0),
	}
	server.TLSConfig.NextProtos = []string{"http/1.1"}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.ServeTLS(listener, "", "")
	defer server.Close()

	// h3: QUIC with the hybrid auth, echoing the stream and the datagrams
	quicTlsConfig := tlsConfig.Clone()
	quicTlsConfig.NextProtos = []string{memoryBoundScratchTransportAlpn}
	quicListener, err := quic.ListenAddr("127.0.0.1:0", quicTlsConfig, &quic.Config{
		EnableDatagrams: true,
		MaxIdleTimeout:  30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer quicListener.Close()
	// the platform's proof, on a stream of its own beside the auth
	serveQuicPlatformAuth := func(conn *quic.Conn) {
		requestStream, err := conn.AcceptUniStream(conn.Context())
		if err != nil {
			return
		}
		encodedRequest, err := io.ReadAll(requestStream)
		if err != nil {
			return
		}
		if _, err := protocol.ParsePlatformAuthRequest(encodedRequest); err != nil {
			return
		}
		tlsState := conn.ConnectionState().TLS
		exporter, err := tlsState.ExportKeyingMaterial(protocol.PlatformAuthExporterLabel, nil, protocol.PlatformAuthExporterSize)
		if err != nil {
			return
		}
		answerStream, err := conn.OpenUniStream()
		if err != nil {
			return
		}
		answerStream.Write(protocol.EncodePlatformAuthResponse(protocol.PlatformAuthResponseStatusProof, front.encodedProof(t, protocol.PlatformServiceConnect, exporter)))
		answerStream.Close()
	}
	serveQuic := func(conn *quic.Conn) {
		ctx := conn.Context()
		go serveQuicPlatformAuth(conn)
		stream, err := conn.AcceptStream(ctx)
		if err != nil {
			conn.CloseWithError(0, "")
			return
		}
		framer := NewFramer(DefaultFramerSettings(16 * 1024))
		authBytes, err := framer.Read(stream)
		if err != nil {
			conn.CloseWithError(0, "")
			return
		}
		message, err := DecodeFrame(authBytes)
		MessagePoolReturn(authBytes)
		auth, ok := message.(*protocol.Auth)
		if err != nil || !ok {
			conn.CloseWithError(0, "")
			return
		}
		state.park(ctx.Done())
		connectionState := conn.ConnectionState()
		response, accepted := AcceptH3DatagramAuthOffer(auth, true, connectionState.SupportsDatagrams.Local, connectionState.SupportsDatagrams.Remote)
		if !accepted {
			conn.CloseWithError(0, "")
			return
		}
		responseBytes, err := EncodeFrame(response, DefaultProtocolVersion)
		if err != nil {
			conn.CloseWithError(0, "")
			return
		}
		err = framer.Write(stream, responseBytes)
		MessagePoolReturn(responseBytes)
		if err != nil {
			conn.CloseWithError(0, "")
			return
		}
		unregister := state.connected(func() { conn.CloseWithError(0, "dropped") })
		defer unregister()
		go func() {
			for {
				packet, err := conn.ReceiveDatagram(ctx)
				if err != nil {
					return
				}
				if err := conn.SendDatagram(packet); err != nil {
					return
				}
			}
		}()
		for {
			message, err := framer.Read(stream)
			if err != nil {
				conn.CloseWithError(0, "")
				return
			}
			err = framer.Write(stream, message)
			MessagePoolReturn(message)
			if err != nil {
				conn.CloseWithError(0, "")
				return
			}
		}
	}
	go func() {
		for {
			conn, err := quicListener.Accept(context.Background())
			if err != nil {
				return
			}
			go serveQuic(conn)
		}
	}()

	func() {
		state.stateLock.Lock()
		defer state.stateLock.Unlock()
		fmt.Fprintf(state.out, "SCRATCH_PEER_PORTS %d %d\n",
			listener.Addr().(*net.TCPAddr).Port, quicListener.Addr().(*net.UDPAddr).Port)
	}()
	// commands until the test closes stdin
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		state.command(strings.TrimSpace(scanner.Text()))
	}
	state.command("release")
	state.command("drop")
}

// What the process holds: the live heap after two collections, the goroutine
// stacks in use and the goroutines. Read in a process of the test's own, so
// only the client moves it.
type memoryBoundScratchTransportRetained struct {
	heapByteCount  int64
	stackByteCount int64
	goroutineCount int64
}

// Reads what the process holds now, after two collections.
func readMemoryBoundScratchTransportRetained() memoryBoundScratchTransportRetained {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return memoryBoundScratchTransportRetained{
		heapByteCount:  int64(stats.HeapAlloc),
		stackByteCount: int64(stats.StackInuse),
		goroutineCount: int64(runtime.NumGoroutine()),
	}
}

// What is held beyond before.
func (self memoryBoundScratchTransportRetained) since(before memoryBoundScratchTransportRetained) memoryBoundScratchTransportRetained {
	return memoryBoundScratchTransportRetained{
		heapByteCount:  self.heapByteCount - before.heapByteCount,
		stackByteCount: self.stackByteCount - before.stackByteCount,
		goroutineCount: self.goroutineCount - before.goroutineCount,
	}
}

// The heap and the stacks together.
func (self memoryBoundScratchTransportRetained) byteCount() int64 {
	return self.heapByteCount + self.stackByteCount
}

// The bytes and objects the process has allocated so far, every allocation
// counted (ReadMemStats stops the world, so the count is exact).
func memoryBoundScratchTransportAllocated() (byteCount uint64, objectCount uint64) {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.TotalAlloc, stats.Mallocs
}

// The bytes and objects one op allocates, over count ops, after one op to
// warm the process: its lazily built tables, pools and caches.
//
// With URNETWORK_TEST_SCRATCH_PROFILE_DIR set, it also writes the process's
// allocation profile, every allocation sampled, before and after the ops
// (<test>.before.pprof, <test>.after.pprof), outside the counted window, so
// `go tool pprof -sample_index=alloc_space -diff_base before after` lists the
// call sites of the ops' bytes.
func memoryBoundScratchTransportAllocationPerOp(t *testing.T, count int, op func(i int)) (bytesPerOp float64, objectsPerOp float64) {
	t.Helper()
	writeProfile := memoryBoundScratchTransportProfileWriter(t)
	op(-1)
	writeProfile("before")
	runtime.GC()
	beforeBytes, beforeObjects := memoryBoundScratchTransportAllocated()
	for i := range count {
		op(i)
	}
	afterBytes, afterObjects := memoryBoundScratchTransportAllocated()
	writeProfile("after")
	return float64(afterBytes-beforeBytes) / float64(count), float64(afterObjects-beforeObjects) / float64(count)
}

// Writes the process's allocation profile, every allocation sampled from here
// on, to <test>.<phase>.pprof in URNETWORK_TEST_SCRATCH_PROFILE_DIR, when set.
func memoryBoundScratchTransportProfileWriter(t *testing.T) func(phase string) {
	t.Helper()
	profileDir := os.Getenv(memoryBoundScratchTransportProfileDirEnv)
	if profileDir == "" {
		return func(string) {}
	}
	runtime.MemProfileRate = 1
	return func(phase string) {
		runtime.GC()
		file, err := os.Create(filepath.Join(profileDir, t.Name()+"."+phase+".pprof"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := pprof.Lookup("allocs").WriteTo(file, 0); err != nil {
			t.Fatal(err)
		}
	}
}

// Stocks the runtime with a sudog, what a goroutine parked on a channel holds,
// for every slot of its caches: each P keeps up to 128 free ones, and a
// collection drops the rest. As goroutines park on one P and wake on another
// the runtime allocates until the caches are full, over thousands of messages.
func memoryBoundScratchTransportStockSudogs() {
	cases := make([]reflect.SelectCase, 256*runtime.GOMAXPROCS(0))
	for i := range cases {
		cases[i] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(make(chan struct{}))}
	}
	cases[0].Chan = reflect.ValueOf(time.After(time.Millisecond))
	reflect.Select(cases)
}

// The bytes and objects one op allocates once the process has settled: the
// least a window of count ops allocates, of up to windowCount windows one after
// the other, stopping at the first that allocates nothing. It writes the
// profiles memoryBoundScratchTransportAllocationPerOp does.
//
// What an op allocates each time is in every window, down to one object in
// count ops. What is not in every window is not an op's: a first use (a pool the
// collection before the first window emptied, a type switch's cache, a thread),
// and what a connection does every few thousand packets or after a stall (a new
// connection id, a key update, a probe timeout's probe).
func memoryBoundScratchTransportSettledAllocationPerOp(t *testing.T, count int, windowCount int, op func()) (bytesPerOp float64, objectsPerOp float64) {
	t.Helper()
	writeProfile := memoryBoundScratchTransportProfileWriter(t)
	writeProfile("before")
	runtime.GC()
	memoryBoundScratchTransportStockSudogs()
	bytesPerOp = math.Inf(1)
	for i := range windowCount {
		beforeBytes, beforeObjects := memoryBoundScratchTransportAllocated()
		for range count {
			op()
		}
		afterBytes, afterObjects := memoryBoundScratchTransportAllocated()
		if b := float64(afterBytes-beforeBytes) / float64(count); b < bytesPerOp {
			bytesPerOp = b
			objectsPerOp = float64(afterObjects-beforeObjects) / float64(count)
		}
		if bytesPerOp == 0 {
			t.Logf("settled in window %d", i+1)
			break
		}
	}
	writeProfile("after")
	return
}

// A transfer frame for the route, a pooled copy of encoded.
func memoryBoundScratchTransportMessage(encoded []byte) []byte {
	message := MessagePoolGet(len(encoded))
	copy(message, encoded)
	return message
}

// An encoded transfer frame of a payload of the size.
func memoryBoundScratchTransportEncodedFrame(t *testing.T, payloadByteCount int) []byte {
	t.Helper()
	encoded, err := ProtoMarshal(&protocol.TransferFrame{
		TransferPath: &protocol.TransferPath{DestinationId: NewId().Bytes()},
		Pack: &protocol.Pack{MessageId: NewId().Bytes(), SequenceId: NewId().Bytes(), Frames: []*protocol.Frame{{
			MessageType: protocol.MessageType_TestSimpleMessage, MessageBytes: make([]byte, payloadByteCount),
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// Samples every allocation for the test, from its start. Restored at cleanup.
func memoryBoundScratchTransportSampleEveryAllocation(t *testing.T) {
	previous := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	t.Cleanup(func() {
		runtime.MemProfileRate = previous
	})
}

// The bytes allocated over count calls of op under any function whose name
// contains one of funcs, with every allocation sampled
// (memoryBoundScratchTransportSampleEveryAllocation), and the stacks for a
// failure's message. A collection before and after publishes the profile.
func memoryBoundScratchTransportAllocatedUnder(count int, op func(), funcs ...string) (int64, string) {
	read := func() map[[32]uintptr]runtime.MemProfileRecord {
		runtime.GC()
		n, _ := runtime.MemProfile(nil, true)
		var records []runtime.MemProfileRecord
		for {
			records = make([]runtime.MemProfileRecord, n+64)
			var ok bool
			if n, ok = runtime.MemProfile(records, true); ok {
				records = records[:n]
				break
			}
		}
		stacks := map[[32]uintptr]runtime.MemProfileRecord{}
		for _, record := range records {
			stacks[record.Stack0] = record
		}
		return stacks
	}
	before := read()
	for range count {
		op()
	}
	after := read()
	var byteCount int64
	var report []string
	for stack, record := range after {
		allocated := record.AllocBytes - before[stack].AllocBytes
		if allocated <= 0 {
			continue
		}
		frames := runtime.CallersFrames(record.Stack())
		var names []string
		matched := false
		for {
			frame, more := frames.Next()
			names = append(names, frame.Function)
			for _, f := range funcs {
				if strings.Contains(frame.Function, f) {
					matched = true
				}
			}
			if !more {
				break
			}
		}
		if matched {
			byteCount += allocated
			report = append(report, fmt.Sprintf("%d B: %s", allocated, strings.Join(names[:min(len(names), 8)], " < ")))
		}
	}
	return byteCount, strings.Join(report, "\n")
}
