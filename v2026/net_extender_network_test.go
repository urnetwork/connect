package connect

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Network client tests (EXTENDER.md E3). Every seam the loop touches is
// injected: the clock, the resolver, the hello and the dial, so nothing here
// reaches the network. The end-to-end sample against a real extender lives in
// `extender/extender_feed_client_test.go`.

// The operator gossip identity hello serves in these tests (C6).
const testExtenderGossipPeerId = "12D3KooWtestoperatorpeerid"

// A client strategy whose every carrier dial fails at once, so a sample
// attempt costs nothing.
func newTestDeadDialStrategy(t *testing.T, ctx context.Context) *ClientStrategy {
	t.Helper()
	settings := DefaultClientStrategySettings()
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			return nil, fmt.Errorf("no route in this test")
		},
		PacketConnFactory: func(ctx context.Context) (net.PacketConn, error) {
			return nil, fmt.Errorf("no packet endpoint in this test")
		},
	}
	clientStrategy := NewClientStrategy(ctx, settings)
	t.Cleanup(clientStrategy.Close)
	return clientStrategy
}

// One network client over a directory with the fake clock.
func newTestExtenderNetworkClient(
	t *testing.T,
	clock *testClock,
	configure func(settings *ExtenderNetworkClientSettings),
) (*ExtenderNetworkClient, *ExtenderDirectory, ed25519.PrivateKey) {
	t.Helper()
	return newTestExtenderNetworkClientWithDirectory(t, clock, nil, configure)
}

// The same with the directory policy configurable, for a test that needs the
// failure evidence of every pass rather than one hold.
func newTestExtenderNetworkClientWithDirectory(
	t *testing.T,
	clock *testClock,
	configureDirectory func(settings *ExtenderDirectorySettings),
	configure func(settings *ExtenderNetworkClientSettings),
) (*ExtenderNetworkClient, *ExtenderDirectory, ed25519.PrivateKey) {
	t.Helper()
	rootSeed, err := NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	rootPrivateKey, err := ExtenderPrivateKeyFromSeed(rootSeed)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	directorySettings := DefaultExtenderDirectorySettings()
	directorySettings.Now = clock.Now
	directorySettings.NetworkHosts = []string{testExtenderNetworkHost}
	if configureDirectory != nil {
		configureDirectory(directorySettings)
	}
	directory := NewExtenderDirectory(ctx, directorySettings)

	settings := DefaultExtenderNetworkClientSettings()
	settings.Now = clock.Now
	settings.ExtenderDnsName = "extender.space.example"
	settings.MinBackoff = time.Millisecond
	settings.MaxBackoff = 10 * time.Millisecond
	settings.DialTimeout = 2 * time.Second
	settings.HelloTimeout = 2 * time.Second
	settings.IpVersionSupported = func(ipVersion int) bool { return true }
	// no probe pass unless a test asks for one: against the dead dial
	// strategy every probe would fail and hold the addresses these tests
	// assert on
	settings.ProbeWindowCount = 0
	settings.Hello = func(ctx context.Context) (*ExtenderHelloResult, error) {
		return nil, nil
	}
	// no txt answers unless a test supplies them, so no test resolves for
	// real; the real path is DoH and then the system resolver
	settings.ResolveDnsTxt = func(ctx context.Context, name string) ([]string, error) {
		return nil, nil
	}
	if configure != nil {
		configure(settings)
	}
	clientStrategy := newTestDeadDialStrategy(t, ctx)
	networkClient := NewExtenderNetworkClient(ctx, clientStrategy, directory, settings)
	t.Cleanup(func() {
		networkClient.Close()
		directory.Close()
		cancel()
	})
	return networkClient, directory, rootPrivateKey
}

// The bootstrap adds the resolver's answers as unverified dns addresses, and
// the hello answer becomes the trust anchor (E3, B4).
func TestExtenderNetworkClientBootstrapsAndAppliesHelloRootKeys(t *testing.T) {
	clock := newTestClock()
	rootSeed, err := NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	rootPrivateKey, err := ExtenderPrivateKeyFromSeed(rootSeed)
	if err != nil {
		t.Fatal(err)
	}
	rootPublicKey := rootPrivateKey.Public().(ed25519.PublicKey)

	resolved := make(chan string, 16)
	networkClient, directory, _ := newTestExtenderNetworkClient(t, clock, func(settings *ExtenderNetworkClientSettings) {
		settings.ResolveDns = func(ctx context.Context, name string) ([]netip.Addr, error) {
			select {
			case resolved <- name:
			default:
			}
			return []netip.Addr{
				netip.MustParseAddr("192.0.2.200"),
				netip.MustParseAddr("2001:db8::200"),
			}, nil
		}
		settings.Hello = func(ctx context.Context) (*ExtenderHelloResult, error) {
			return &ExtenderHelloResult{
				RootPublicKeyHexes: []string{ExtenderKeySeedHex(rootPublicKey)},
				GossipPeerId:       testExtenderGossipPeerId,
			}, nil
		}
	})

	select {
	case name := <-resolved:
		if name != "extender.space.example" {
			t.Fatalf("resolved %q, expected the configured name", name)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the bootstrap never resolved")
	}

	waitForDirectoryAddresses(t, directory, map[string]string{
		"192.0.2.200":   ExtenderSourceDns,
		"2001:db8::200": ExtenderSourceDns,
	})
	entry := testDirectoryEntry(t, directory, netip.MustParseAddr("192.0.2.200"))
	if entry.Source != ExtenderSourceDns {
		t.Fatalf("source = %s, expected dns", entry.Source)
	}
	if entry.State != ExtenderStateUnverified && entry.State != ExtenderStateHold && entry.State != ExtenderStateWarning {
		t.Fatalf("state = %s, expected an unverified bootstrap address", entry.State)
	}

	// the same answer carries the operator's gossip identity, which the member
	// role's node dials (C6, D3). Hello runs beside the pass, and the status
	// names the identity once the keys that came with it are in force, so it
	// is the barrier for them too.
	waitForExtenderNetworkStatus(
		t,
		networkClient,
		"the operator gossip peer id",
		func(status ExtenderNetworkClientStatus) bool {
			return status.GossipPeerId == testExtenderGossipPeerId
		},
	)

	// the hello keys are the anchor now, so a record signed by them applies
	record := signTestRecord(
		t,
		rootPrivateKey,
		newTestExtenderKey(t),
		clock.Now(),
		clock.Now().Add(14*24*time.Hour),
		testExtenderAddress("192.0.2.201"),
	)
	if _, err := directory.ApplyRecord(record, ExtenderSourceFeed); err != nil {
		t.Fatalf("the hello root keys were never applied: %v", err)
	}
}

// The first attempt is marked complete even when nothing answers, so the
// startup gate never waits on an attempt that has already failed (E3, E4).
func TestExtenderNetworkClientMarksTheFirstAttemptDone(t *testing.T) {
	clock := newTestClock()
	networkClient, directory, _ := newTestExtenderNetworkClient(t, clock, func(settings *ExtenderNetworkClientSettings) {
		settings.ResolveDns = func(ctx context.Context, name string) ([]netip.Addr, error) {
			return nil, fmt.Errorf("no answer in this test")
		}
	})

	state, update := directory.InitialSampleMonitor().Get()
	for state != ExtenderInitialSampleDone {
		select {
		case <-update:
		case <-time.After(10 * time.Second):
			t.Fatal("the first attempt never completed")
		}
		state, update = directory.InitialSampleMonitor().Get()
	}
	// the directory releases the gate first and the status follows it
	// (markInitialAttemptDone), so the status is waited for, not read at once
	status := waitForExtenderNetworkStatus(
		t,
		networkClient,
		"the completed first attempt",
		func(status ExtenderNetworkClientStatus) bool {
			return status.InitialAttemptDone
		},
	)
	if status.LastError == "" {
		t.Fatal("the status carries no error for a failed first attempt")
	}
}

// A directory below the low-water mark re-bootstraps on the next pass, and one
// above it does not (E3).
func TestExtenderNetworkClientRebootstrapsBelowTheLowWaterMark(t *testing.T) {
	clock := newTestClock()
	resolved := make(chan struct{}, 64)
	_, _, _ = newTestExtenderNetworkClient(t, clock, func(settings *ExtenderNetworkClientSettings) {
		settings.LowWaterCount = 4
		settings.ResolveDns = func(ctx context.Context, name string) ([]netip.Addr, error) {
			select {
			case resolved <- struct{}{}:
			default:
			}
			// one address, which is below the low-water mark of four
			return []netip.Addr{netip.MustParseAddr("192.0.2.210")}, nil
		}
	})
	for i := range 3 {
		select {
		case <-resolved:
		case <-time.After(10 * time.Second):
			t.Fatalf("the bootstrap did not repeat below the low-water mark (pass %d)", i)
		}
	}
}

// Above the low-water mark the bootstrap does not repeat until the
// re-bootstrap period, however many passes the loop makes (E3).
//
// The pass barrier is the directory's change counter: this fixture never holds
// a failed address, so every pass dials every candidate again and records the
// failures, and waiting for that counter proves the passes ran without timing
// deciding it. The synchronous TXT step counts bootstrap passes; address DNS
// may still be pending after those feed passes complete.
func TestExtenderNetworkClientDoesNotRebootstrapAboveTheLowWaterMark(t *testing.T) {
	clock := newTestClock()
	var bootstrapCount atomic.Int64
	var helloCount atomic.Int64
	// the addresses count only once verified, which is what the txt answer
	// does: it carries the operator-signed record that names them
	rootPrivateKey, rootPublicKey := newTestRootKeyPair(t)
	txt := testExtenderDnsRecordTxt(t, rootPrivateKey, clock, "192.0.2.220", "192.0.2.221", "192.0.2.222")
	releaseDns := make(chan struct{})
	defer close(releaseDns)
	_, directory, _ := newTestExtenderNetworkClientWithDirectory(
		t,
		clock,
		func(settings *ExtenderDirectorySettings) {
			// a failure never holds, so the next pass dials the same addresses
			settings.HoldTimeout = 0
			settings.MaxHoldTimeout = 0
		},
		func(settings *ExtenderNetworkClientSettings) {
			settings.LowWaterCount = 2
			settings.ResolveDns = func(ctx context.Context, name string) ([]netip.Addr, error) {
				return []netip.Addr{
					netip.MustParseAddr("192.0.2.220"),
					netip.MustParseAddr("192.0.2.221"),
					netip.MustParseAddr("192.0.2.222"),
				}, nil
			}
			settings.ResolveDnsTxt = func(ctx context.Context, name string) ([]string, error) {
				bootstrapCount.Add(1)
				return []string{txt}, nil
			}
			settings.Hello = func(ctx context.Context) (*ExtenderHelloResult, error) {
				helloCount.Add(1)
				return &ExtenderHelloResult{
					RootPublicKeyHexes: []string{ExtenderKeySeedHex(rootPublicKey)},
				}, nil
			}
			// Signed TXT candidates let feed passes finish with address DNS pending.
			// Hold the original callback until after the bootstrap count assertion.
			resolveDns := settings.ResolveDns
			settings.ResolveDns = func(ctx context.Context, name string) ([]netip.Addr, error) {
				select {
				case <-releaseDns:
					return resolveDns(ctx, name)
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		},
	)

	// the bootstrap addresses are the first changes; then every pass records
	// one failure per candidate and carrier, so this is several whole passes
	waitForDirectoryChanges(t, directory, 48)

	if count := bootstrapCount.Load(); count != 1 {
		t.Fatalf("the bootstrap ran %d times, expected once above the low-water mark", count)
	}
	if count := helloCount.Load(); count != 1 {
		t.Fatalf("hello ran %d times, expected once before its period", count)
	}
}

// Waits until the directory's change counter has advanced by count. Every
// recorded dial outcome bumps it, so it is a pass barrier that needs no sleep.
func waitForDirectoryChanges(t *testing.T, directory *ExtenderDirectory, count uint64) {
	t.Helper()
	start, _ := directory.ChangeMonitor().Get()
	timeout := time.After(30 * time.Second)
	for {
		version, change := directory.ChangeMonitor().Get()
		if count <= version-start {
			return
		}
		select {
		case <-change:
		case <-timeout:
			t.Fatalf(
				"the directory changed %d times, expected %d", version-start, count)
		}
	}
}

// The carriers of a candidate are tried tcp, then quic, then dns (E3).
func TestExtenderNetworkClientCarrierOrder(t *testing.T) {
	cases := []struct {
		carriers []string
		expect   []string
	}{
		{
			carriers: []string{ExtenderCarrierDns, ExtenderCarrierQuic, ExtenderCarrierTcp},
			expect:   []string{ExtenderCarrierTcp, ExtenderCarrierQuic, ExtenderCarrierDns},
		},
		{
			carriers: []string{ExtenderCarrierDns},
			expect:   []string{ExtenderCarrierDns},
		},
		{
			carriers: []string{"other", ExtenderCarrierQuic},
			expect:   []string{ExtenderCarrierQuic},
		},
	}
	for _, c := range cases {
		ordered := orderedExtenderCarriers(c.carriers)
		if len(ordered) != len(c.expect) {
			t.Fatalf("order = %v, expected %v", ordered, c.expect)
		}
		for i := range ordered {
			if ordered[i] != c.expect[i] {
				t.Fatalf("order = %v, expected %v", ordered, c.expect)
			}
		}
	}
}

// A strategy whose carrier dial never completes, so a feed attempt stays in
// flight for as long as the test needs it.
func newTestBlockingDialStrategy(t *testing.T, ctx context.Context) *ClientStrategy {
	t.Helper()
	settings := DefaultClientStrategySettings()
	settings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(dialCtx context.Context, network string, addr string) (net.Conn, error) {
			<-dialCtx.Done()
			return nil, dialCtx.Err()
		},
		PacketConnFactory: func(dialCtx context.Context) (net.PacketConn, error) {
			<-dialCtx.Done()
			return nil, dialCtx.Err()
		},
	}
	clientStrategy := NewClientStrategy(ctx, settings)
	t.Cleanup(clientStrategy.Close)
	return clientStrategy
}

// Waits for a network client status, driven by the status monitor.
func waitForExtenderNetworkStatus(
	t *testing.T,
	networkClient *ExtenderNetworkClient,
	what string,
	reached func(status ExtenderNetworkClientStatus) bool,
) ExtenderNetworkClientStatus {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		status, change := networkClient.StatusMonitor().Get()
		if reached(status) {
			return status
		}
		select {
		case <-change:
		case <-timeout:
			t.Fatalf("the network client never reached %s, status = %+v", what, networkClient.Status())
		}
	}
}

// Manual hosts are added as manual addresses -- ip literals as they stand,
// names through the resolver seam -- they union with the dns bootstrap, they
// are re-resolved on the rebootstrap tick and not before it, and a
// reconfiguration re-resolves at once (K6).
func TestExtenderNetworkClientManualHostsResolveAndUnion(t *testing.T) {
	clock := newTestClock()
	manualResolved := make(chan string, 64)
	dnsResolved := make(chan struct{}, 64)
	networkClient, directory, _ := newTestExtenderNetworkClient(t, clock, func(settings *ExtenderNetworkClientSettings) {
		// low water is never satisfied here, so the dns bootstrap repeats on
		// every pass: the manual hosts must not follow it
		settings.LowWaterCount = 8
		settings.ManualHosts = []string{"192.0.2.60", " manual.space.example ", ""}
		settings.ResolveDns = func(ctx context.Context, name string) ([]netip.Addr, error) {
			switch name {
			case "extender.space.example":
				select {
				case dnsResolved <- struct{}{}:
				default:
				}
				return []netip.Addr{netip.MustParseAddr("192.0.2.61")}, nil
			case "manual.space.example":
				select {
				case manualResolved <- name:
				default:
				}
				return []netip.Addr{netip.MustParseAddr("192.0.2.62")}, nil
			case "other.space.example":
				select {
				case manualResolved <- name:
				default:
				}
				return []netip.Addr{netip.MustParseAddr("192.0.2.63")}, nil
			default:
				return nil, fmt.Errorf("unexpected name %q", name)
			}
		}
	})

	select {
	case name := <-manualResolved:
		if name != "manual.space.example" {
			t.Fatalf("resolved %q, expected the manual host", name)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the manual host was never resolved")
	}
	waitForDirectoryAddresses(t, directory, map[string]string{
		"192.0.2.60": ExtenderSourceManual,
		"192.0.2.61": ExtenderSourceDns,
		"192.0.2.62": ExtenderSourceManual,
	})

	// the dns bootstrap keeps running below the low-water mark, and the manual
	// hosts are not re-resolved with it
	for range 3 {
		select {
		case <-dnsResolved:
		case <-time.After(10 * time.Second):
			t.Fatal("the dns bootstrap did not repeat below the low-water mark")
		}
	}
	select {
	case name := <-manualResolved:
		t.Fatalf("the manual host %q was re-resolved before its period", name)
	default:
	}

	// the rebootstrap period is due: the manual hosts resolve again
	clock.advance(7 * time.Hour)
	select {
	case name := <-manualResolved:
		if name != "manual.space.example" {
			t.Fatalf("re-resolved %q, expected the manual host", name)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the manual host was not re-resolved on the tick")
	}

	// a reconfiguration re-resolves at once, without waiting for the period
	networkClient.SetManualHosts([]string{"other.space.example"})
	for {
		select {
		case name := <-manualResolved:
			if name == "other.space.example" {
				waitForDirectoryAddresses(t, directory, map[string]string{
					"192.0.2.63": ExtenderSourceManual,
					// the addresses of the previous list stay: a manual
					// address is only taken away by a rebuild
					"192.0.2.62": ExtenderSourceManual,
				})
				return
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the reconfigured manual host was not resolved")
		}
	}
}

// Waits for the directory to hold each address with its source.
func waitForDirectoryAddresses(
	t *testing.T,
	directory *ExtenderDirectory,
	ipSources map[string]string,
) {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		_, change := directory.ChangeMonitor().Get()
		snapshot := directory.Snapshot()
		missing := ""
		for ip, source := range ipSources {
			found := false
			for _, entry := range snapshot.Entries {
				if entry.Ip.String() == ip && entry.Source == source {
					found = true
					break
				}
			}
			if !found {
				missing = fmt.Sprintf("%s (%s)", ip, source)
				break
			}
		}
		if missing == "" {
			return
		}
		select {
		case <-change:
		case <-timeout:
			t.Fatalf("the directory never held %s, entries = %+v", missing, directory.Snapshot().Entries)
		}
	}
}

// A feed dial in flight is the connecting state, and the derived gossip state
// for the feed role says so (K4).
func TestExtenderNetworkClientReportsConnectingWhileDialing(t *testing.T) {
	clock := newTestClock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	directorySettings := DefaultExtenderDirectorySettings()
	directorySettings.Now = clock.Now
	directorySettings.NetworkHosts = []string{testExtenderNetworkHost}
	directory := NewExtenderDirectory(ctx, directorySettings)
	t.Cleanup(directory.Close)

	settings := DefaultExtenderNetworkClientSettings()
	settings.Now = clock.Now
	settings.ExtenderDnsName = "extender.space.example"
	settings.MinBackoff = time.Millisecond
	settings.MaxBackoff = 10 * time.Millisecond
	settings.DialTimeout = 30 * time.Second
	settings.HelloTimeout = 30 * time.Second
	settings.IpVersionSupported = func(ipVersion int) bool { return true }
	settings.Hello = func(ctx context.Context) (*ExtenderHelloResult, error) {
		return nil, nil
	}
	settings.ResolveDns = func(ctx context.Context, name string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("192.0.2.70")}, nil
	}
	// nothing is dialed without a record, so the txt answer vouches for the
	// address; the keys are set before the loop starts, so nothing races
	rootPrivateKey, rootPublicKey := newTestRootKeyPair(t)
	directory.SetRootKeys(NewExtenderRootKeySet(rootPublicKey))
	txt := testExtenderDnsRecordTxt(t, rootPrivateKey, clock, "192.0.2.70")
	settings.ResolveDnsTxt = func(ctx context.Context, name string) ([]string, error) {
		return []string{txt}, nil
	}
	networkClient := NewExtenderNetworkClient(
		ctx,
		newTestBlockingDialStrategy(t, ctx),
		directory,
		settings,
	)
	t.Cleanup(networkClient.Close)

	status := waitForExtenderNetworkStatus(t, networkClient, "the connecting state", func(status ExtenderNetworkClientStatus) bool {
		return status.Connecting
	})
	if status.FeedConnected {
		t.Fatal("the feed reported connected while its dial was in flight")
	}
	if state := ExtenderGossipStateForFeed(status); state != ExtenderGossipStateConnecting {
		t.Fatalf("gossip state = %q, want %q", state, ExtenderGossipStateConnecting)
	}
}

// The derived state of both roles (K4, K5).
func TestExtenderGossipStateForBothRoles(t *testing.T) {
	feedCases := []struct {
		status ExtenderNetworkClientStatus
		expect string
	}{
		{
			status: ExtenderNetworkClientStatus{FeedConnected: true},
			expect: ExtenderGossipStateConnected,
		},
		{
			// a connected stream is connected whatever else is being dialed
			status: ExtenderNetworkClientStatus{FeedConnected: true, Connecting: true},
			expect: ExtenderGossipStateConnected,
		},
		{
			status: ExtenderNetworkClientStatus{Connecting: true},
			expect: ExtenderGossipStateConnecting,
		},
		{
			status: ExtenderNetworkClientStatus{LastError: "no extender candidate"},
			expect: ExtenderGossipStateDisconnected,
		},
	}
	for _, c := range feedCases {
		if state := ExtenderGossipStateForFeed(c.status); state != c.expect {
			t.Errorf("feed state of %+v = %q, want %q", c.status, state, c.expect)
		}
	}

	memberCases := []struct {
		meshPeerCount int
		connecting    bool
		expect        string
	}{
		{meshPeerCount: 1, expect: ExtenderGossipStateConnected},
		{meshPeerCount: 2, connecting: true, expect: ExtenderGossipStateConnected},
		{connecting: true, expect: ExtenderGossipStateConnecting},
		{expect: ExtenderGossipStateDisconnected},
	}
	for _, c := range memberCases {
		if state := ExtenderGossipStateForMember(c.meshPeerCount, c.connecting); state != c.expect {
			t.Errorf(
				"member state of mesh=%d connecting=%v = %q, want %q",
				c.meshPeerCount,
				c.connecting,
				state,
				c.expect,
			)
		}
	}
}

// newTestRootKeyPair is a fresh operator root key for a test that signs.
func newTestRootKeyPair(t *testing.T) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	rootSeed, err := NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	rootPrivateKey, err := ExtenderPrivateKeyFromSeed(rootSeed)
	if err != nil {
		t.Fatal(err)
	}
	return rootPrivateKey, rootPrivateKey.Public().(ed25519.PublicKey)
}

// testExtenderDnsRecordTxt is one TXT value of the extender dns name: a
// record signed by rootPrivateKey, for a fresh extender key, naming ips (C5).
func testExtenderDnsRecordTxt(
	t *testing.T,
	rootPrivateKey ed25519.PrivateKey,
	clock *testClock,
	ips ...string,
) string {
	t.Helper()
	addresses := []*protocol.ExtenderAddress{}
	for _, ip := range ips {
		addresses = append(addresses, testExtenderAddress(ip))
	}
	record := signTestRecord(
		t,
		rootPrivateKey,
		newTestExtenderKey(t),
		clock.Now(),
		clock.Now().Add(14*24*time.Hour),
		addresses...,
	)
	txt, err := EncodeExtenderDnsRecord(&protocol.ExtenderGossipMessage{
		Message: &protocol.ExtenderGossipMessage_Record{Record: record},
	})
	if err != nil {
		t.Fatal(err)
	}
	return txt
}

// The bootstrap applies the signed records in the TXT answers before it adds
// the address answers (E3, C5): an address a record names lands verified,
// with source dns; one no record names lands unverified and is not dialed;
// and a TXT value that is not a record, or a record the root keys do not
// vouch for, is dropped without touching anything.
func TestExtenderNetworkClientBootstrapAppliesSignedTxtRecords(t *testing.T) {
	clock := newTestClock()
	rootPrivateKey, rootPublicKey := newTestRootKeyPair(t)
	otherRootPrivateKey, _ := newTestRootKeyPair(t)

	signedTxt := testExtenderDnsRecordTxt(t, rootPrivateKey, clock, "192.0.2.230", "2001:db8::230")
	// signed by a root the client does not trust: a poisoned resolver's best
	// attempt, and exactly what must not land
	forgedTxt := testExtenderDnsRecordTxt(t, otherRootPrivateKey, clock, "192.0.2.232")

	txtResolved := make(chan string, 16)
	_, directory, _ := newTestExtenderNetworkClientWithDirectory(
		t,
		clock,
		func(settings *ExtenderDirectorySettings) {
			// the loop dials every candidate and fails here; with no hold the
			// candidate list stays what verification made it
			settings.HoldTimeout = 0
			settings.MaxHoldTimeout = 0
		},
		func(settings *ExtenderNetworkClientSettings) {
			settings.ResolveDns = func(ctx context.Context, name string) ([]netip.Addr, error) {
				return []netip.Addr{
					netip.MustParseAddr("192.0.2.230"),
					netip.MustParseAddr("192.0.2.231"),
					netip.MustParseAddr("192.0.2.232"),
				}, nil
			}
			settings.ResolveDnsTxt = func(ctx context.Context, name string) ([]string, error) {
				select {
				case txtResolved <- name:
				default:
				}
				return []string{signedTxt, "not a record at all", "bm90IGEgbWVzc2FnZQ==", forgedTxt}, nil
			}
			settings.Hello = func(ctx context.Context) (*ExtenderHelloResult, error) {
				return &ExtenderHelloResult{
					RootPublicKeyHexes: []string{ExtenderKeySeedHex(rootPublicKey)},
				}, nil
			}
		},
	)

	select {
	case name := <-txtResolved:
		if name != "extender.space.example" {
			t.Fatalf("resolved txt of %q, expected the configured name", name)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the bootstrap never resolved txt")
	}

	waitForDirectoryAddresses(t, directory, map[string]string{
		"192.0.2.230":   ExtenderSourceDns,
		"2001:db8::230": ExtenderSourceDns,
		"192.0.2.231":   ExtenderSourceDns,
		"192.0.2.232":   ExtenderSourceDns,
	})

	// the record's addresses carry its key: verified on arrival, from dns
	for _, ip := range []string{"192.0.2.230", "2001:db8::230"} {
		entry := testDirectoryEntry(t, directory, netip.MustParseAddr(ip))
		if len(entry.PublicKey) == 0 {
			t.Fatalf("%s carries no key, expected the txt record to verify it", ip)
		}
		if entry.Source != ExtenderSourceDns {
			t.Fatalf("%s source = %s, expected dns", ip, entry.Source)
		}
	}
	// the bare address answer is known and not dialable
	for _, ip := range []string{"192.0.2.231", "192.0.2.232"} {
		entry := testDirectoryEntry(t, directory, netip.MustParseAddr(ip))
		if len(entry.PublicKey) != 0 {
			t.Fatalf("%s carries a key, expected no record to have named it", ip)
		}
		if directory.AddressUsable(netip.MustParseAddr(ip)) {
			t.Fatalf("%s is usable without a record", ip)
		}
	}
	// only the verified addresses are drawn, in both families
	for _, ipVersion := range []int{4, 6} {
		candidates := directory.Candidates(ipVersion, 8)
		if len(candidates) != 1 || len(candidates[0].PublicKey) == 0 {
			t.Fatalf("v%d candidates = %v, expected the one verified address", ipVersion, candidates)
		}
	}
}

// The TXT bootstrap queries the DoH settings the strategy has in force
// (P216). The defaults are black-holed, and a user's bootstrap DoH server is
// set on the running strategy: that server is the one the bootstrap asks, and
// the signed record it serves lands verified. Nothing falls through to a
// system resolver here, which this test has none of.
func TestExtenderNetworkClientTxtBootstrapUsesTheStrategyDohSettings(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		// the loop dials the candidate and fails here; with no hold it stays
		settings.HoldTimeout = 0
		settings.MaxHoldTimeout = 0
	})
	signedTxt := testExtenderDnsRecordTxt(t, rootPrivateKey, clock, "192.0.2.241")
	// a character string is at most 255 bytes, so the record is published
	// split, as the operator publishes it
	signedTxtStrings := []string{}
	for remaining := signedTxt; remaining != ""; {
		n := min(255, len(remaining))
		signedTxtStrings = append(signedTxtStrings, remaining[:n])
		remaining = remaining[n:]
	}

	txtNames := make(chan string, 16)
	dohUrl, tlsConfig, address := newControlDohTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if err == nil {
			var p dnsmessage.Parser
			if _, err := p.Start(raw); err == nil {
				if q, err := p.Question(); err == nil && q.Type == dnsmessage.TypeTXT {
					select {
					case txtNames <- q.Name.String():
					default:
					}
				}
			}
		}
		writeDohTxtWire(w, r, [][]string{signedTxtStrings}, 60)
	}))
	dialer := &controlDohTestDialer{allowedAddresses: []string{address}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategySettings := DefaultClientStrategySettings()
	strategySettings.DohSettings = controlDohTestDefaultSettings(dialer)
	strategySettings.ConnectSettings.Resolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return nil, fmt.Errorf("no system resolver in this test")
		},
	}
	strategySettings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			return nil, fmt.Errorf("no route in this test")
		},
		PacketConnFactory: func(ctx context.Context) (net.PacketConn, error) {
			return nil, fmt.Errorf("no packet endpoint in this test")
		},
	}
	clientStrategy := NewClientStrategy(ctx, strategySettings)
	t.Cleanup(clientStrategy.Close)
	clientStrategy.SetInternalDohSettings(controlDohTestSettings(dohUrl, tlsConfig, dialer))

	settings := DefaultExtenderNetworkClientSettings()
	settings.Now = clock.Now
	settings.ExtenderDnsName = "extender.space.example"
	settings.MinBackoff = time.Millisecond
	settings.MaxBackoff = 10 * time.Millisecond
	settings.DialTimeout = 2 * time.Second
	settings.HelloTimeout = 2 * time.Second
	settings.IpVersionSupported = func(ipVersion int) bool { return true }
	settings.ProbeWindowCount = 0
	settings.Hello = func(ctx context.Context) (*ExtenderHelloResult, error) {
		return nil, nil
	}
	settings.ResolveDns = func(ctx context.Context, name string) ([]netip.Addr, error) {
		return nil, nil
	}
	// ResolveDnsTxt is left nil: the default resolution is what is tested
	networkClient := NewExtenderNetworkClient(ctx, clientStrategy, directory, settings)
	t.Cleanup(networkClient.Close)

	select {
	case name := <-txtNames:
		if name != "extender.space.example." {
			t.Fatalf("the named server was asked for the txt of %q", name)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the bootstrap never asked the named DoH server")
	}
	waitForDirectoryAddresses(t, directory, map[string]string{
		"192.0.2.241": ExtenderSourceDns,
	})
	if entry := testDirectoryEntry(t, directory, netip.MustParseAddr("192.0.2.241")); len(entry.PublicKey) == 0 {
		t.Fatal("the record's address carries no key, expected the txt record to verify it")
	}
}

// The TXT value is the base64 of the gossip message, nothing more: what the
// operator publishes decodes to what it signed, and anything else is refused
// before it reaches the directory.
func TestExtenderDnsRecordRoundTrip(t *testing.T) {
	clock := newTestClock()
	rootPrivateKey, rootPublicKey := newTestRootKeyPair(t)
	txt := testExtenderDnsRecordTxt(t, rootPrivateKey, clock, "192.0.2.240")

	message, err := DecodeExtenderDnsRecord("  " + txt + "\n")
	if err != nil {
		t.Fatal(err)
	}
	body, err := NewExtenderRootKeySet(rootPublicKey).VerifyRecord(message.GetRecord())
	if err != nil {
		t.Fatalf("the decoded record does not verify: %v", err)
	}
	if len(body.Addresses) != 1 || body.Addresses[0].Ip != "192.0.2.240" {
		t.Fatalf("addresses = %v, expected the signed address", body.Addresses)
	}

	for _, txt := range []string{"", "   ", "not base64!", "bm90IGEgbWVzc2FnZQ=="} {
		if _, err := DecodeExtenderDnsRecord(txt); err == nil {
			t.Errorf("%q decoded, expected an error", txt)
		}
	}
	// an empty message is well-formed base64 of nothing and must still be an
	// error rather than a message with no record
	if _, err := DecodeExtenderDnsRecord(base64.StdEncoding.EncodeToString(nil)); err == nil {
		t.Error("an empty value decoded, expected an error")
	}
}
