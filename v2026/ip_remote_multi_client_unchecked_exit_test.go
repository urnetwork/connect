// Which exits a DNS connection of the tunnel is offered while nobody has checked
// them all, and what that leaves alone (ip_remote_multi_client_unchecked_exit.go).
// Real races over provider clients in virtual time.
package connect

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A device whose exits nobody checks by itself. The exit "a" has passed its
// check.
type uncheckedExitTest struct {
	*reraceHarness
	// what every exit returns waits here while the test holds it
	hold *reraceProviderHold
}

func newUncheckedExitTest(t *testing.T, specs ...reraceExitSpec) *uncheckedExitTest {
	t.Helper()
	hold := newReraceProviderHold()
	for i := range specs {
		specs[i].providerHold = hold
	}
	device := newReraceHarness(t, specs, func(settings *MultiClientSettings) {
		settings.ProviderProbe = true
		settings.ProberJoinDelay = 24 * time.Hour
		settings.WindowSizes[WindowTypeQuality] = WindowSizeSettings{
			WindowSizeMin: len(specs), WindowSizeMax: len(specs), WindowSizeHardMax: len(specs),
		}
	})
	device.waitForExits(len(specs))
	device.multiClient.recordProbePass(device.exit("a").destination)
	return &uncheckedExitTest{reraceHarness: device, hold: hold}
}

func uncheckedExitTestSpecs(names ...string) []reraceExitSpec {
	specs := []reraceExitSpec{}
	for _, name := range names {
		specs = append(specs, reraceExitSpec{name: name})
	}
	return specs
}

func uncheckedExitTestSilent(*IpPath) reraceAnswer { return reraceSilent }

// Sends the SYN of a DNS connection of the tunnel, and reports whether it is
// connected at once.
func (self *reraceHarness) openDns(path *IpPath) bool {
	self.multiClient.sendPacketWithPolicy(self.source, protocol.ProvideMode_Network,
		reraceTcpPacket(path, tcpFlagSyn, path.SequenceNumber, 0, nil), reraceSendTimeout, true, groupMarkTunnel)
	self.settle()
	_, ok := self.synAck(path)
	return ok
}

// Opens a connection and returns the names of the exits it was offered to,
// sorted. No answer arrives before all have been offered it: one would end the
// race.
func (self *uncheckedExitTest) offer(open func(path *IpPath) bool, path *IpPath) []string {
	self.hold.set(true)
	open(path)
	names := []string{}
	for _, exit := range self.generator.exitList() {
		if 0 < len(exit.syns(path)) {
			names = append(names, exit.name)
		}
	}
	slices.Sort(names)
	self.hold.set(false)
	self.settle()
	return names
}

func (self *uncheckedExitTest) wantOffer(open func(path *IpPath) bool, path *IpPath, names ...string) {
	self.t.Helper()
	if offered := self.offer(open, path); !slices.Equal(offered, names) {
		self.t.Errorf("the connection was offered to %v, want %v", offered, names)
	}
}

func uncheckedExitTestCase(t *testing.T, name string, run func(t *testing.T)) {
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, run)
	})
}

// A DNS connection that opens beside a proven exit is offered the others too.
// An app's connection to the same server is not.
func TestADnsConnectionIsOfferedTheUncheckedExits(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		uncheckedExitTestCase(t, fmt.Sprintf("ipv%d", version), func(t *testing.T) {
			names := []string{"a", "b", "c", "d", "e", "f"}
			device := newUncheckedExitTest(t, uncheckedExitTestSpecs(names...)...)
			for index := range 2 {
				device.wantOffer(device.openDns, reraceFlow(version, 0, 43000+index), names...)
				device.wantOffer(device.syn, reraceFlow(version, 0, 44000+index), "a")
			}
		})
	}
}

// The unchecked exits answer nobody, also where they would be preferred beside
// the proven one: a better rank, the user's own network and fast, or not on the
// site's reputation list. The proven one still gets the DNS connection, at once.
func TestAProvenExitStaysOnOfferBesideUncheckedOnes(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, name := range []string{"better rank", "same rank", "worse rank", "own network", "listed"} {
		uncheckedExitTestCase(t, name, func(t *testing.T) {
			silent := reraceExitSpec{name: "silent", tier: 1, answer: uncheckedExitTestSilent}
			want := []string{"a", "silent"}
			switch name {
			case "better rank":
				silent.tier = 0
			case "worse rank":
				silent.tier, want = 2, want[:1]
			}
			device := newUncheckedExitTest(t, reraceExitSpec{name: "a", tier: 1}, silent)
			dns := reraceFlow(4, 0, 43000)
			switch name {
			case "own network":
				args := device.channel("silent").args
				args.NetworkOnly, args.EstimatedBytesPerSecond = true, fastSameNetworkBytesPerSecond
			case "listed":
				device.multiClient.SetServerNameLookup(&testingServerNameLookup{serverNames: map[string][]string{
					dns.DestinationIp.String(): {"dns.example"},
				}})
				device.channel("a").args.ReputationFailures = []string{"dns.example"}
			}
			device.wantOffer(device.openDns, dns, want...)
			if device.boundTo(dns) != device.channel("a") {
				t.Error("the DNS connection is not on the proven exit at once")
			}
		})
	}
}

// What speaks against an exit beside its missing check keeps it out: a check it
// did not pass, the destination on its reputation list, or older rules while
// those are avoided. So do a proven exit of the user's own network that is fast,
// which is preferred, and carrying less than the proven exit: the site of an answer
// would leave it for its other flows.
func TestADnsConnectionIsNotOfferedAnExitThatIsKeptOut(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, name := range []string{"failed its check", "listed", "older rules", "own network", "no ipv6", "no udp"} {
		uncheckedExitTestCase(t, name, func(t *testing.T) {
			tier := 2
			if name == "own network" {
				tier = 0
			}
			device := newUncheckedExitTest(t,
				reraceExitSpec{name: "a", tier: tier}, reraceExitSpec{name: "b", tier: tier}, reraceExitSpec{name: "out", tier: tier})
			dns := reraceFlow(4, 0, 43000)
			out := device.channel("out")
			switch name {
			case "failed its check":
				device.multiClient.recordProbeFail(out.Destination())
			case "listed":
				device.multiClient.SetServerNameLookup(&testingServerNameLookup{serverNames: map[string][]string{
					dns.DestinationIp.String(): {"dns.example"},
				}})
				out.args.ReputationFailures = []string{"dns.example"}
			case "older rules":
				report := func(name string, generation uint64, blocked uint64, sequence uint64) {
					receiveProviderDiagnostics(t, device.channel(name), &protocol.IpProviderDiagnostics{
						SecurityPolicyGeneration: proto.Uint64(generation),
						BlockIngressPacketCount:  blocked,
						Sequence:                 1_000_000 + sequence,
					})
				}
				report("a", SecurityPolicyRulesGeneration, 0, 1)
				report("b", SecurityPolicyRulesGeneration, 0, 1)
				report("out", SecurityPolicyRulesGeneration-1, 0, 1)
				report("out", SecurityPolicyRulesGeneration-1, 3, 2)
				if !device.multiClient.providerPolicyPreference.active() {
					t.Fatal("older rules are not avoided")
				}
			case "own network":
				for _, name := range []string{"a", "b"} {
					args := device.channel(name).args
					args.NetworkOnly, args.EstimatedBytesPerSecond = true, fastSameNetworkBytesPerSecond
				}
			case "no ipv6":
				out.args.IpFamily = IpFamilyV4Only
			case "no udp":
				out.args.Capabilities = ProviderCapabilities{
					Ip: ProviderIpCapabilityDualstack, Protocol: ProviderProtocolCapabilityTcp,
				}
			}
			device.wantOffer(device.openDns, dns, "a", "b")
		})
	}
}

// With eight or more exits a race waits for a second answer. As many unchecked
// exits as that takes are not added.
func TestManySilentUncheckedExitsDelayNoDnsConnection(t *testing.T) {
	assertMessagePoolOwnership(t)
	uncheckedExitTestCase(t, "ten exits", func(t *testing.T) {
		specs := uncheckedExitTestSpecs("a")
		for index := range 9 {
			specs = append(specs, reraceExitSpec{name: fmt.Sprintf("silent%d", index), answer: uncheckedExitTestSilent})
		}
		device := newUncheckedExitTest(t, specs...)
		dns := reraceFlow(4, 0, 43000)
		if offered := device.offer(device.openDns, dns); len(offered) != 7 {
			t.Errorf("the connection was offered to %d exits, want 7", len(offered))
		}
		if device.boundTo(dns) != device.channel("a") {
			t.Error("the DNS connection waits")
		}
	})
}

// A user who fixed the number of exits is offered no others.
func TestAFixedNumberOfExitsGetsNoUncheckedOnes(t *testing.T) {
	assertMessagePoolOwnership(t)
	uncheckedExitTestCase(t, "one exit", func(t *testing.T) {
		device := newUncheckedExitTest(t, uncheckedExitTestSpecs("a", "b", "c")...)
		device.multiClient.config.Store(&multiClientConfig{performanceProfile: &PerformanceProfile{
			WindowType: WindowTypeQuality,
			WindowSize: WindowSizeSettings{WindowSizeMin: 1, WindowSizeMax: 1, WindowSizeHardMax: 1, FixedWindowSize: 1},
		}})
		device.wantOffer(device.openDns, reraceFlow(4, 0, 43000), "a")
	})
}

// A device with a DNS connection on the unchecked exit "b". Site 1 has a name.
func newDnsOnUncheckedExitTest(t *testing.T, version int) (device *uncheckedExitTest, dns *IpPath) {
	t.Helper()
	device = newUncheckedExitTest(t,
		reraceExitSpec{name: "a", answer: func(path *IpPath) reraceAnswer {
			if path.SourcePort == 43000 {
				return reraceSilent
			}
			return reraceAccept
		}},
		reraceExitSpec{name: "b", answer: func(path *IpPath) reraceAnswer {
			if path.DestinationIp.Equal(reraceFlow(4, 9, 1).DestinationIp) {
				return reraceSilent
			}
			return reraceAccept
		}},
		reraceExitSpec{name: "c", answer: uncheckedExitTestSilent},
	)
	device.multiClient.SetServerNameLookup(&testingServerNameLookup{serverNames: map[string][]string{
		reraceFlow(version, 1, 1).DestinationIp.String(): {"www.shop.example"},
	}})
	dns = reraceFlow(version, 0, 43000)
	if !device.openDns(dns) || device.boundTo(dns) != device.channel("b") {
		t.Fatal("the DNS connection is not on the exit b")
	}
	return device, dns
}

func (self *uncheckedExitTest) answerSite(dns *IpPath) {
	self.t.Helper()
	addr, _ := netip.AddrFromSlice(reraceFlow(dns.Version, 1, 1).DestinationIp)
	if !self.multiClient.bindDnsResultToExit(dns, "www.shop.example", []netip.Addr{addr}) {
		self.t.Fatal("the site's DNS answer was not remembered")
	}
}

// The DNS connection and the site its answer placed carry traffic over the
// unchecked exit. A connection that no answer placed is still offered the proven
// one alone. The first check ends that, also one it does not pass.
func TestTheExitOfADnsConnectionIsProvenByNothingBeforeItsFirstCheck(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		uncheckedExitTestCase(t, fmt.Sprintf("ipv%d", version), func(t *testing.T) {
			device, dns := newDnsOnUncheckedExitTest(t, version)
			device.answerSite(dns)
			site := reraceFlow(version, 1, 43001)
			device.syn(site)
			for index := range 10 {
				device.send(reraceSegment(dns, uint32(index*8), []byte("question")))
				device.send(reraceSegment(site, uint32(index*8), []byte("question")))
				device.sleep(500 * time.Millisecond)
			}
			b := device.channel("b")
			if device.boundTo(site) != b || device.multiClient.providerQualified(b.Destination()) {
				t.Fatal("the site is not on the exit b, or that is proven")
			}
			device.wantOffer(device.syn, reraceFlow(version, 2, 43002), "a")

			result := device.multiClient.probeExit(b,
				[]probeTarget{probeHostTarget("silent.example", reraceFlow(4, 9, 1).DestinationIp)}, time.Second, 0)
			if result.Sent == 0 || result.Passed {
				t.Fatalf("the check ended with %+v", result)
			}
			device.send(reraceSegment(dns, 80, []byte("question")))
			device.sleep(500 * time.Millisecond)
			if !device.multiClient.providerQualified(b.Destination()) {
				t.Error("after its first check the exit's traffic does not prove it")
			}
		})
	}
}

// The proven exit goes. The unchecked ones are then offered to every connection,
// and the one that answers is proven by that, as without the DNS connection.
func TestTheExitOfADnsConnectionIsProvenOnceEveryConnectionIsOfferedIt(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		uncheckedExitTestCase(t, fmt.Sprintf("ipv%d", version), func(t *testing.T) {
			device, _ := newDnsOnUncheckedExitTest(t, version)
			device.channel("a").Cancel()
			device.sleep(100 * time.Millisecond)
			device.wantOffer(device.syn, reraceFlow(version, 2, 43002), "b", "c")
			device.wantOffer(device.syn, reraceFlow(version, 3, 43003), "b")
		})
	}
}

// The site of a DNS answer opens on the exit of the answer in that exit's first
// second already, all its connections alike, unless the exit was judged unhealthy.
// One that still waits for its answer then is offered the proven exit too.
func TestADnsAnswerPlacesItsSiteOnAnExitWithoutAVerdict(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		for _, unhealthy := range []bool{false, true} {
			uncheckedExitTestCase(t, fmt.Sprintf("ipv%d unhealthy %v", version, unhealthy), func(t *testing.T) {
				device, dns := newDnsOnUncheckedExitTest(t, version)
				device.answerSite(dns)
				b, want := device.channel("b"), "b"
				if unhealthy {
					want = "a"
					waiting := reraceFlow(version, 1, 43010)
					device.hold.set(true)
					device.syn(waiting)
					b.stateLock.Lock()
					b.lastUnhealthyTime = time.Now()
					b.stateLock.Unlock()
					device.wantOffer(device.syn, waiting, "a", "b")
				}
				for index := range 3 {
					device.wantOffer(device.syn, reraceFlow(version, 1, 43001+index), want)
				}
			})
		}
	}
}

// The tunnel has a newer DNS connection to the address of an open site. The site's
// next connection stays on the site's exit.
func TestASiteDoesNotFollowADnsConnectionToItsAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []int{4, 6} {
			addrs := siteExitTestAddrsOf(version)
			parent := siteExitTestParent(t, addrs)
			siteExit, dnsExit := siteExitTestExit(parent), siteExitTestExit(parent)
			dnsPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44001, dnsExit)
			if !parent.bindDnsResultToExit(dnsPath, "www.shop.example", []netip.Addr{addrs.site}) {
				t.Fatal("the answer for the site was not remembered")
			}
			for i, exit := range []*multiClientChannel{siteExit, dnsExit} {
				time.Sleep(time.Second)
				update, _, _ := parent.sendUpdate(siteExitTestPath(addrs.site, 44002+i), flowPin{dnsConnection: exit == dnsExit})
				update.selectAffinityClient(exit)
				parent.bindClientFlow(update, exit)
				update.receivedInbound.Store(true)
			}
			time.Sleep(time.Second)
			if _, _, client := parent.sendUpdate(siteExitTestPath(addrs.site, 44004), flowPin{}); client != siteExit {
				t.Errorf("v%d: the site's connection is on the DNS connection's exit: %v", version, client == dnsExit)
			}
		}
	})
}
