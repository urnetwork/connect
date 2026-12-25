// The tunnel's DNS connections over real provider clients in virtual time:
// which exits they take (ip_remote_multi_client_dns_connections.go).
package connect

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026/protocol"
)

// How long after one exit the next one answers a DNS connection.
const dnsConnectionTestAnswerTime = 20 * time.Millisecond

// How long a name may take when only one of the two DNS connections answers.
const dnsConnectionTestNameTimeout = 500 * time.Millisecond

// A device that opens the tunnel's DNS connections as the mux does.
type dnsConnectionTest struct {
	*siteOrderTest
	names []string
}

func newDnsConnectionTest(
	t *testing.T,
	version int,
	configure func(*MultiClientSettings),
	names ...string,
) *dnsConnectionTest {
	t.Helper()
	return &dnsConnectionTest{siteOrderTest: newSiteOrderTestWith(t, version, configure, names...), names: names}
}

func (self *dnsConnectionTest) path(server int, sourcePort int) *IpPath {
	return reraceFlow(self.version, siteOrderTestDns+server, sourcePort)
}

// The exits in order answer from now on, one after the other
// (dnsConnectionTestAnswerTime), and the others do not.
func (self *dnsConnectionTest) answerInOrder(order ...string) {
	for i := range order {
		if 0 < i {
			self.sleep(dnsConnectionTestAnswerTime)
		}
		self.queueAt(slices.DeleteFunc(slices.Clone(self.names), func(name string) bool {
			return slices.Contains(order[:i+1], name)
		})...)
		self.settle()
	}
}

// Hands over the SYN of a connection to a DNS server as the mux does. No exit
// answers before answerInOrder.
func (self *dnsConnectionTest) dnsSyn(path *IpPath) {
	self.t.Helper()
	self.queueAt(self.names...)
	syn := reraceTcpPacket(path, tcpFlagSyn, path.SequenceNumber, 0, nil)
	if !self.multiClient.sendPacketWithPolicy(self.source, protocol.ProvideMode_Network, syn, reraceSendTimeout, true, groupMarkTunnel) {
		self.t.Fatal("the DNS connection was refused")
	}
	self.settle()
}

// Opens a connection to a DNS server with one SYN, which the exits in order
// answer. Returns the exit it is on and how long it took.
func (self *dnsConnectionTest) connectDns(path *IpPath, order ...string) (exit string, elapsed time.Duration) {
	self.t.Helper()
	start := time.Now()
	self.dnsSyn(path)
	self.answerInOrder(order...)
	if !self.waitForSynAck(path, start.Add(time.Second)) {
		self.t.Fatal("the DNS connection did not open on its first SYN")
	}
	synAck, _ := self.synAck(path)
	self.queueAt()
	self.settle()
	for _, name := range self.names {
		if synCount := len(self.exit(name).syns(path)); 1 < synCount {
			self.t.Errorf("exit %s was asked %d times for one DNS connection", name, synCount)
		}
	}
	return self.exitOf(path), synAck.at.Sub(start)
}

// The connection carries questions for five seconds, after which its exit is
// judged healthy, so that other connections of an affinity group may follow it.
func (self *dnsConnectionTest) use(path *IpPath) {
	self.t.Helper()
	for index := range 50 {
		self.send(reraceSegment(path, uint32(index*8), []byte("question")))
		self.sleep(100 * time.Millisecond)
	}
	if !self.channel(self.exitOf(path)).positiveAffinityHealth() {
		self.t.Fatal("premise: the exit is not judged healthy")
	}
}

// The addresses of the paths share an affinity group from now on, until the next
// look at the traffic takes it back.
func (self *dnsConnectionTest) shareGroup(paths ...*IpPath) {
	members := []netip.Addr{}
	for _, path := range paths {
		addr, _ := netip.AddrFromSlice(path.DestinationIp)
		members = append(members, addr.Unmap())
	}
	clusters := map[netip.Addr][]netip.Addr{}
	for _, member := range members {
		clusters[member] = members
	}
	self.multiClient.ipAssoc.clusters.Store(&ipAssocClusters{
		version: self.multiClient.ipAssoc.clusters.Load().version + 1,
		members: clusters,
	})
}

// Opens an app's connection, which the exits in order answer.
func (self *dnsConnectionTest) openApp(path *IpPath, order ...string) {
	self.t.Helper()
	self.queueAt(self.names...)
	self.syn(path)
	self.settle()
	self.answerInOrder(order...)
	self.queueAt()
	self.settle()
}

// An affinity group follows its exit whatever speed the few bytes of the
// questions suggest.
func followAnyExit(settings *MultiClientSettings) {
	settings.PerformanceAwareAffinity = false
}

func (self *dnsConnectionTest) wantDnsOn(want string, wantElapsed time.Duration, path *IpPath, order ...string) {
	self.t.Helper()
	if exit, elapsed := self.connectDns(path, order...); exit != want || elapsed != wantElapsed {
		self.t.Errorf("v%d: the DNS connection opened on exit %q after %s, want exit %q after %s",
			self.version, exit, elapsed, want, wantElapsed)
	}
}

func runDnsConnectionCases(t *testing.T, run func(t *testing.T, version int)) {
	t.Helper()
	assertMessagePoolOwnership(t)
	orderedMessagePools()
	for _, version := range []int{4, 6} {
		runSiteOrderCase(t, fmt.Sprintf("ipv%d", version), func(t *testing.T) { run(t, version) })
	}
}

// Root cause: both DNS connections of the tunnel opened on the exit that
// answered first, so the answers to both waited behind the downloads that
// filled it, and a new page waited for its name.
func TestANameIsAnsweredAtOnceWhileDownloadsFillTheExitOfOneDnsConnection(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, nil, "near", "far")
		servers := newDnsFailoverServers(t)
		dohUrls := []string{dnsFailoverServerA, dnsFailoverServerB}
		for server, dohUrl := range dohUrls {
			exit, _ := device.connectDns(device.path(server, 40000+server), "near", "far")
			servers.ride(dohUrl, exit)
		}
		resolver := newDnsFailoverMux(t, servers, dohUrls, nil, nil)
		defer resolver.close()
		resolver.order(dohUrls...)
		resolver.warm(1)

		device.download("near", "near", "near", "near")
		device.queueAt("near")
		servers.stall("near")
		servers.answer("page.example", dnsFailoverAnswer{addrs: []netip.Addr{netip.MustParseAddr("203.0.113.40")}, ttl: 300})
		start := time.Now()
		resolver.send("page.example", dnsmessage.TypeA, 2)
		time.Sleep(dnsConnectionTestNameTimeout)
		synctest.Wait()
		if _, ok := resolver.reply(2); !ok {
			t.Errorf("no answer within %s; asked %s", dnsConnectionTestNameTimeout,
				dnsFailoverAsked(servers.requestsFor("page.example"), start))
		}
	})
}

func TestTwoDnsConnectionsThatOpenTogetherTakeTwoExits(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, nil, "near", "far")
		first, second := device.path(0, 40000), device.path(1, 40001)
		device.dnsSyn(first)
		device.dnsSyn(second)
		device.answerInOrder("near", "far")
		device.sleep(dnsConnectionTestAnswerTime)
		if exits := []string{device.exitOf(first), device.exitOf(second)}; !slices.Contains(exits, "near") || !slices.Contains(exits, "far") {
			t.Errorf("the DNS connections opened on exits %q", exits)
		}
	})
}

// Past others that answer first and carry one.
func TestADnsConnectionWaitsForAnExitWithoutOne(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, nil, "near", "second", "far")
		device.wantDnsOn("near", 0, device.path(0, 40000), "near", "second", "far")
		device.wantDnsOn("second", dnsConnectionTestAnswerTime, device.path(1, 40001), "near", "second", "far")
		device.wantDnsOn("far", 2*dnsConnectionTestAnswerTime, device.path(2, 40002), "near", "second", "far")
	})
}

func TestADnsConnectionWaitsBrieflyForAnExitThatIsSilent(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, nil, "near", "silent")
		device.wantDnsOn("near", 0, device.path(0, 40000), "near")
		device.wantDnsOn("near", device.multiClient.settings.DnsExitWaitTimeout, device.path(1, 40001), "near")
	})
}

// The exit that answered ends while the connection waits for another one. The
// connection opens on the one that answers later, and not on the one that is gone.
func TestADnsConnectionDoesNotOpenOnAnExitThatEndedWhileItWaited(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, nil, "near", "far")
		device.wantDnsOn("near", 0, device.path(0, 40000), "near", "far")
		path := device.path(1, 40001)
		device.dnsSyn(path)
		device.answerInOrder("near")
		device.sleep(device.multiClient.settings.DnsExitWaitTimeout / 2)
		device.channel("near").Cancel()
		device.sleep(device.multiClient.settings.DnsExitWaitTimeout)
		if _, ok := device.synAck(path); ok {
			t.Errorf("v%d: the DNS connection opened on an exit that is gone", version)
		}
		device.queueAt()
		device.settle()
		if exit := device.exitOf(path); exit != "far" {
			t.Errorf("v%d: the DNS connection is on exit %q", version, exit)
		}
	})
}

func TestDnsConnectionsOpenAsBeforeWhereOneExitIsOffered(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, nil, "only")
		for server := range 3 {
			path := device.path(server, 40000+server)
			device.wantDnsOn("only", 0, path, "only")
			if synCount := len(device.exit("only").syns(path)); synCount != 1 {
				t.Errorf("DNS connection %d took %d SYNs", server, synCount)
			}
		}
	})
}

// The connection that opens in place of one whose exit ended takes another exit
// than the one that stayed, and shares that one when no other answers.
func TestADnsConnectionWhoseExitEndsOpensApartAgain(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, nil, "near", "far", "spare")
		device.wantDnsOn("near", 0, device.path(0, 40000), "near", "far", "spare")
		device.wantDnsOn("far", dnsConnectionTestAnswerTime, device.path(1, 40001), "near", "far", "spare")
		device.channel("far").Cancel()
		device.settle()
		device.wantDnsOn("spare", dnsConnectionTestAnswerTime, device.path(1, 40002), "near", "spare")
		device.channel("spare").Cancel()
		device.settle()
		if exit, elapsed := device.connectDns(device.path(1, 40003), "near"); exit != "near" || device.multiClient.settings.DnsExitWaitTimeout < elapsed {
			t.Errorf("v%d: the DNS connection opened on exit %q after %s", version, exit, elapsed)
		}
	})
}

// A connection in place of an older one to the same server is not kept from the
// exit of that one.
func TestADnsConnectionMayTakeTheExitOfTheOneItReplaces(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, nil, "near", "far")
		device.wantDnsOn("near", 0, device.path(0, 40000), "near", "far")
		device.wantDnsOn("near", 0, device.path(0, 40001), "near", "far")
		device.wantDnsOn("far", dnsConnectionTestAnswerTime, device.path(1, 40002), "near", "far")
		device.wantDnsOn("near", 0, device.path(0, 40003), "near", "far")
	})
}

// Root cause: the addresses of DNS servers in use at the same time come to share
// an affinity group, whose exit the next connection took without a race.
func TestDnsServersInUseTogetherStillTakeTwoExits(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, followAnyExit, "near", "far")
		first, second := device.path(0, 40000), device.path(1, 40001)
		device.wantDnsOn("near", 0, first, "near", "far")
		device.use(first)
		device.shareGroup(first, second)
		device.wantDnsOn("far", dnsConnectionTestAnswerTime, second, "near", "far")
	})
}

// Root cause: a DNS connection that follows no affinity group did not join its
// groups either. The first connection of a site that shares one, whose name nobody
// knows, found no exit to follow there and took the first to answer, and its next
// connection another one.
func TestASiteThatSharesAGroupWithADnsServerStaysTogether(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, followAnyExit, "near", "far")
		device.nameSites(nil)
		first, second := device.path(0, 40000), device.path(1, 40001)
		device.wantDnsOn("near", 0, first, "near", "far")
		device.wantDnsOn("far", dnsConnectionTestAnswerTime, second, "near", "far")
		device.use(first)
		one, next := reraceFlow(version, siteOrderTestSite, 42000), reraceFlow(version, siteOrderTestSite+1, 42001)
		device.shareGroup(first, second, one, next)
		device.openApp(one, "far", "near")
		device.openApp(next, "near", "far")
		if device.exitOf(one) == "none" || device.exitOf(one) != device.exitOf(next) {
			t.Errorf("v%d: the site is on the exits %q and %q", version, device.exitOf(one), device.exitOf(next))
		}
	})
}

// The site has a connection on one DNS connection's exit when the other DNS
// connection opens again, and is the newest of the group. The site stays where its
// own connection is.
func TestASiteDoesNotFollowADnsConnectionThatOpensAgain(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, followAnyExit, "near", "far")
		device.nameSites(nil)
		first, second := device.path(0, 40000), device.path(1, 40001)
		one, next := reraceFlow(version, siteOrderTestSite, 42000), reraceFlow(version, siteOrderTestSite+1, 42001)
		// what opens after this joins the group
		share := func() { device.shareGroup(first, second, one, next) }
		share()
		device.wantDnsOn("near", 0, first, "near", "far")
		share()
		device.wantDnsOn("far", dnsConnectionTestAnswerTime, second, "near", "far")
		device.use(second)
		share()
		device.openApp(one, "near", "far")
		if exit := device.exitOf(one); exit != "far" {
			t.Fatalf("premise: the site is on exit %q", exit)
		}
		device.use(first)
		share()
		device.wantDnsOn("near", 0, device.path(0, 40002), "near", "far")
		share()
		device.openApp(next, "near", "far")
		if exit := device.exitOf(next); exit != "far" {
			t.Errorf("v%d: the site's next connection is on exit %q", version, exit)
		}
	})
}

// Root cause: the preference also applied where the user fixed the number of
// exits to one. While the window still held two, a DNS connection took the other
// one. With two exits fixed, the DNS connections take both.
func TestADnsConnectionStaysOnTheOneExitThatTheUserFixed(t *testing.T) {
	for _, exitCount := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d fixed", exitCount), func(t *testing.T) {
			runDnsConnectionCases(t, func(t *testing.T, version int) {
				device := newDnsConnectionTest(t, version, followAnyExit, "near", "far")
				first, app := device.path(0, 40000), reraceFlow(version, siteOrderTestSite, 42000)
				device.wantDnsOn("near", 0, first, "near", "far")
				device.use(first)
				device.multiClient.config.Store(&multiClientConfig{performanceProfile: &PerformanceProfile{
					WindowType: WindowTypeQuality,
					WindowSize: WindowSizeSettings{
						WindowSizeMin: exitCount, WindowSizeMax: exitCount, WindowSizeHardMax: exitCount, FixedWindowSize: exitCount,
					},
				}})
				device.openApp(app, "near", "far")
				if exit := device.exitOf(app); exit != "near" {
					t.Fatalf("premise: the app's connection is on exit %q", exit)
				}
				if exitCount == 1 {
					device.wantDnsOn("near", dnsConnectionTestAnswerTime, device.path(1, 40001), "far", "near")
				} else {
					device.wantDnsOn("far", dnsConnectionTestAnswerTime, device.path(1, 40001), "near", "far")
				}
			})
		})
	}
}

// A connection that opens again from the same port, after its exit became
// unhealthy, keeps the preference.
func TestADnsConnectionFromTheSamePortStillPrefersAnotherExit(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, nil, "near", "far", "spare")
		device.wantDnsOn("near", 0, device.path(0, 40000), "near", "far", "spare")
		path := device.path(1, 40001)
		device.wantDnsOn("far", dnsConnectionTestAnswerTime, path, "near", "far", "spare")
		device.channel("far").setWarning(true, warnUnhealthy)
		path.SequenceNumber += 100000
		device.dnsSyn(path)
		device.answerInOrder("near", "spare")
		device.queueAt()
		device.settle()
		if exit := device.exitOf(path); exit != "spare" {
			t.Errorf("v%d: the DNS connection opened again on exit %q", version, exit)
		}
	})
}

// Only DNS connections are kept apart: an app's connection takes the first exit
// to answer, whatever that carries.
func TestAnAppConnectionTakesTheFirstExitWhateverDnsItCarries(t *testing.T) {
	runDnsConnectionCases(t, func(t *testing.T, version int) {
		device := newDnsConnectionTest(t, version, nil, "near", "far")
		device.wantDnsOn("near", 0, device.path(0, 40000), "near", "far")
		device.queueAt("far")
		path := reraceFlow(version, siteOrderTestSite, 42000)
		if synCount, elapsed, ok := device.connect(path); !ok || device.exitOf(path) != "near" || synCount != 1 || elapsed != 0 {
			t.Errorf("v%d: connected %v on exit %q after %s with %d SYNs", version, ok, device.exitOf(path), elapsed, synCount)
		}
		device.queueAt()
	})
}

// An exit without a DNS connection that carries less than the one with it, no
// IPv6 or no UDP, is no better place: the sites whose names it answers would
// leave it for the rest.
func TestADnsConnectionIsNotMovedToAnExitThatCarriesLess(t *testing.T) {
	for _, missing := range []string{"ipv6", "udp"} {
		t.Run("no "+missing, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			orderedMessagePools()
			runSiteOrderCase(t, "ipv4", func(t *testing.T) {
				device := newDnsConnectionTest(t, 4, nil, "near", "less")
				stats := &device.channel("less").args.DestinationStats
				if missing == "ipv6" {
					stats.IpFamily = IpFamilyV4Only
				} else {
					stats.Capabilities = ProviderCapabilities{
						Ip: ProviderIpCapabilityDualstack, Protocol: ProviderProtocolCapabilityTcp,
					}
				}
				device.wantDnsOn("near", 0, device.path(0, 40000), "near", "less")
				device.wantDnsOn("near", 0, device.path(1, 40001), "near", "less")
			})
		})
	}
}
