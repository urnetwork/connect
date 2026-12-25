// A site a user is already on keeps its exit when a later DNS answer for it
// comes through another one. Real placement in virtual time.
package connect

import (
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

// The addresses of siteExitTestParent, by their part in the test.
type siteExitTestAddrs struct {
	dns   netip.Addr
	site  netip.Addr
	asset netip.Addr
	other netip.Addr
}

func siteExitTestAddrsOf(version int) siteExitTestAddrs {
	if version == 6 {
		return siteExitTestAddrs{
			dns:   netip.MustParseAddr("2001:db8:53::1"),
			site:  netip.MustParseAddr("2001:db8:10::1"),
			asset: netip.MustParseAddr("2001:db8:20::1"),
			other: netip.MustParseAddr("2001:db8:30::1"),
		}
	}
	return siteExitTestAddrs{
		dns:   netip.MustParseAddr("192.0.2.53"),
		site:  netip.MustParseAddr("198.51.100.10"),
		asset: netip.MustParseAddr("203.0.113.20"),
		other: netip.MustParseAddr("203.0.113.130"),
	}
}

// www and cdn are one site, other.example is another.
func siteExitTestParent(t *testing.T, addrs siteExitTestAddrs) *RemoteUserNatMultiClient {
	t.Helper()
	parent := affinityTimeTestParent(t)
	parent.config.Store(&multiClientConfig{serverNameLookup: &testingServerNameLookup{serverNames: map[string][]string{
		addrs.site.String():  {"www.shop.example"},
		addrs.asset.String(): {"cdn.shop.example"},
		addrs.other.String(): {"www.other.example"},
	}}})
	return parent
}

// A proven, healthy exit for both ip versions.
func siteExitTestExit(parent *RemoteUserNatMultiClient) *multiClientChannel {
	return &multiClientChannel{
		ctx: parent.ctx, settings: parent.settings, healthy: true,
		args: &multiClientChannelArgs{DestinationStats: DestinationStats{IpFamily: IpFamilyDualstack}},
	}
}

func siteExitTestPath(addr netip.Addr, sourcePort int) *IpPath {
	path := &IpPath{
		Version: 4, Protocol: IpProtocolTcp, SourceIp: net.ParseIP("192.0.2.61"),
		DestinationIp: addr.AsSlice(), SourcePort: sourcePort, DestinationPort: 443,
		Syn: true, SequenceNumber: uint32(sourcePort),
	}
	if addr.Is6() {
		path.Version, path.SourceIp = 6, net.ParseIP("2001:db8:1::61")
	}
	return path
}

// Opens a connection to addr that a race puts on exit.
func siteExitTestRacedConnection(t *testing.T, parent *RemoteUserNatMultiClient, addr netip.Addr, sourcePort int, exit *multiClientChannel) *IpPath {
	t.Helper()
	path := siteExitTestPath(addr, sourcePort)
	update, _, client := parent.sendUpdate(path, flowPin{})
	if update == nil || client != nil {
		t.Fatalf("the connection to %s had an exit before its race", addr)
	}
	update.selectAffinityClient(exit)
	parent.bindClientFlow(update, exit)
	return path
}

func TestDnsAnswerThroughAnotherExitKeepsAKnownSiteOnItsExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []int{4, 6} {
			for _, byName := range []bool{false, true} {
				addrs := siteExitTestAddrsOf(version)
				parent := siteExitTestParent(t, addrs)
				siteExit, dnsExit := siteExitTestExit(parent), siteExitTestExit(parent)
				siteExitTestRacedConnection(t, parent, addrs.site, 44001, siteExit)
				dnsPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44002, dnsExit)

				time.Sleep(time.Second)
				if !parent.bindDnsResultToExit(dnsPath, "cdn.shop.example", []netip.Addr{addrs.asset}) {
					t.Fatal("the answer for the site's second name was not remembered")
				}
				if byName {
					// a later address of the name, which no answer named
					clear(parent.dnsAddressExitHints)
				}
				if _, _, client := parent.sendUpdate(siteExitTestPath(addrs.asset, 44003), flowPin{}); client != siteExit {
					t.Errorf("v%d byName=%v: a DNS answer moved the site to another exit (dns exit %v)", version, byName, client == dnsExit)
				}
			}
		}
	})
}

// The site is on its exit over one ip version, and the answer names an address
// of the other one. The site goes to its exit there too, unless that exit cannot
// carry it.
func TestDnsAnswerThroughAnotherExitKeepsASiteTogetherOverBothIpVersions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []int{4, 6} {
			for _, ipv4Only := range []bool{false, true} {
				if version == 6 && ipv4Only {
					continue
				}
				addrs, otherAddrs := siteExitTestAddrsOf(version), siteExitTestAddrsOf(10-version)
				parent := siteExitTestParent(t, addrs)
				serverNames := parent.config.Load().serverNameLookup.(*testingServerNameLookup).serverNames
				serverNames[otherAddrs.asset.String()] = []string{"cdn.shop.example"}
				siteExit, dnsExit := siteExitTestExit(parent), siteExitTestExit(parent)
				want := siteExit
				if ipv4Only {
					siteExit.args.DestinationStats.IpFamily = IpFamilyV4Only
					want = dnsExit
				}
				siteExitTestRacedConnection(t, parent, addrs.site, 44001, siteExit)
				dnsPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44002, dnsExit)

				time.Sleep(time.Second)
				if !parent.bindDnsResultToExit(dnsPath, "cdn.shop.example", []netip.Addr{addrs.asset, otherAddrs.asset}) {
					t.Fatal("the answer for the site's second name was not remembered")
				}
				if _, _, client := parent.sendUpdate(siteExitTestPath(otherAddrs.asset, 44003), flowPin{}); client != want {
					t.Errorf("site over v%d, ipv4Only=%v: over the other version it is on the answer's exit: %v", version, ipv4Only, client == dnsExit)
				}
			}
		}
	})
}

// Two sites share an address, and the last answer for it named the one that has
// no exit yet. The other one stays on its exit, there and at its own address.
func TestDnsAnswerForAnotherSiteOfAnAddressKeepsASiteOnItsExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []int{4, 6} {
			addrs := siteExitTestAddrsOf(version)
			parent := siteExitTestParent(t, addrs)
			serverNames := parent.config.Load().serverNameLookup.(*testingServerNameLookup).serverNames
			serverNames[addrs.other.String()] = []string{"www.other.example", "cdn.shop.example"}
			siteExit, dnsExit := siteExitTestExit(parent), siteExitTestExit(parent)
			siteExitTestRacedConnection(t, parent, addrs.site, 44001, siteExit)
			dnsPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44002, dnsExit)

			time.Sleep(time.Second)
			for _, name := range []string{"cdn.shop.example", "www.other.example"} {
				if !parent.bindDnsResultToExit(dnsPath, name, []netip.Addr{addrs.other}) {
					t.Fatalf("the answer for %s was not remembered", name)
				}
			}
			for i, addr := range []netip.Addr{addrs.other, addrs.asset, addrs.site} {
				time.Sleep(time.Second)
				if _, _, client := parent.sendUpdate(siteExitTestPath(addr, 44003+i), flowPin{}); client != siteExit {
					t.Errorf("v%d: the site's connection %d left its exit (dns exit %v)", version, i, client == dnsExit)
				}
			}
		}
	})
}

// The site's connections are closed when its name is answered again, through
// another exit. The first answer's exit stays the site's, also for an address that
// was not in the first answer.
func TestALaterDnsAnswerKeepsASiteOnTheExitOfItsFirstAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []int{4, 6} {
			for _, sameName := range []bool{false, true} {
				addrs := siteExitTestAddrsOf(version)
				parent := siteExitTestParent(t, addrs)
				firstExit, dnsExit := siteExitTestExit(parent), siteExitTestExit(parent)
				firstPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44001, firstExit)
				otherDns := addrs.dns.Next()
				dnsPath := siteExitTestRacedConnection(t, parent, otherDns, 44002, dnsExit)

				name := "www.other.example"
				if sameName {
					name = "www.shop.example"
					serverNames := parent.config.Load().serverNameLookup.(*testingServerNameLookup).serverNames
					serverNames[addrs.other.String()] = []string{name}
				}
				for _, answer := range []struct {
					path  *IpPath
					name  string
					addrs []netip.Addr
				}{
					{firstPath, "www.shop.example", []netip.Addr{addrs.site}},
					{dnsPath, name, []netip.Addr{addrs.site, addrs.other}},
				} {
					if !parent.bindDnsResultToExit(answer.path, answer.name, answer.addrs) {
						t.Fatal("the answer was not remembered")
					}
					time.Sleep(time.Second)
				}
				for i, addr := range []netip.Addr{addrs.site, addrs.other} {
					if _, _, client := parent.sendUpdate(siteExitTestPath(addr, 44003+i), flowPin{}); client != firstExit {
						t.Errorf("v%d sameName=%v: the site's connection %d left its exit (dns exit %v)", version, sameName, i, client == dnsExit)
					}
				}
			}
		}
	})
}

// The site's connection opened to an address without a name. The name is answered
// afterwards, through another exit.
func TestDnsAnswerKeepsASiteOpenedBeforeItsNameOnItsExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []int{4, 6} {
			addrs := siteExitTestAddrsOf(version)
			parent := siteExitTestParent(t, addrs)
			serverNames := parent.config.Load().serverNameLookup.(*testingServerNameLookup).serverNames
			delete(serverNames, addrs.site.String())
			siteExit, dnsExit := siteExitTestExit(parent), siteExitTestExit(parent)
			siteExitTestRacedConnection(t, parent, addrs.site, 44001, siteExit)
			dnsPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44002, dnsExit)
			serverNames[addrs.site.String()] = []string{"www.shop.example"}

			time.Sleep(time.Second)
			if !parent.bindDnsResultToExit(dnsPath, "www.shop.example", []netip.Addr{addrs.site, addrs.asset}) {
				t.Fatal("the answer for the site was not remembered")
			}
			for i, addr := range []netip.Addr{addrs.site, addrs.asset} {
				if _, _, client := parent.sendUpdate(siteExitTestPath(addr, 44003+i), flowPin{}); client != siteExit {
					t.Errorf("v%d: the site's connection %d left its exit (dns exit %v)", version, i, client == dnsExit)
				}
			}
		}
	})
}

// Opens a connection to addr that is on exit and has its answer.
func siteExitTestAnsweredConnection(t *testing.T, parent *RemoteUserNatMultiClient, addr netip.Addr, sourcePort int, exit *multiClientChannel) *IpPath {
	t.Helper()
	path := siteExitTestRacedConnection(t, parent, addr, sourcePort, exit)
	update := parent.ip4PathUpdates[path.ToIp4Path()]
	if path.Version == 6 {
		update = parent.ip6PathUpdates[path.ToIp6Path()]
	}
	update.receivedInbound.Store(true)
	return path
}

// The site was answered over one exit. A connection to an address that the
// application had saved then opened on another one, without a name. The next ones
// follow it, by address or by name, as long as it is open. Those of a pinned site
// do so at any time.
func TestASiteFollowsItsOpenConnectionBeforeItsDnsAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []int{4, 6} {
			for _, pin := range []flowPin{{}, {site: true}} {
				addrs := siteExitTestAddrsOf(version)
				parent := siteExitTestParent(t, addrs)
				serverNames := parent.config.Load().serverNameLookup.(*testingServerNameLookup).serverNames
				delete(serverNames, addrs.site.String())
				siteExit, dnsExit, otherExit := siteExitTestExit(parent), siteExitTestExit(parent), siteExitTestExit(parent)
				dnsPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44001, dnsExit)
				if !parent.bindDnsResultToExit(dnsPath, "cdn.shop.example", []netip.Addr{addrs.asset}) {
					t.Fatal("the answer for the site was not remembered")
				}

				// the saved address is used together with another site's, whose newer
				// connection raced at the same time and is on a third exit
				otherAddr := addrs.dns.Next()
				together := []netip.Addr{otherAddr, addrs.site}
				parent.ipAssoc = &IpAssoc{}
				parent.ipAssoc.clusters.Store(&ipAssocClusters{members: map[netip.Addr][]netip.Addr{otherAddr: together, addrs.site: together}})
				racing := []*multiClientChannelUpdate{}
				for i, addr := range []netip.Addr{addrs.site, otherAddr} {
					time.Sleep(time.Second)
					update, _, client := parent.sendUpdate(siteExitTestPath(addr, 44002+i), flowPin{})
					if update == nil || client != nil {
						t.Fatalf("the connection to %s had an exit before its race", addr)
					}
					racing = append(racing, update)
				}
				for i, exit := range []*multiClientChannel{siteExit, otherExit} {
					racing[i].selectAffinityClient(exit)
					parent.bindClientFlow(racing[i], exit)
					racing[i].receivedInbound.Store(true)
				}

				serverNames[addrs.site.String()] = []string{"www.shop.example"}
				for i, addr := range []netip.Addr{addrs.site, addrs.asset} {
					time.Sleep(time.Second)
					if pin.site {
						// long after the connection opened too
						time.Sleep(2 * time.Minute)
					}
					if _, _, client := parent.sendUpdate(siteExitTestPath(addr, 44004+i), pin); client != siteExit {
						t.Errorf("v%d %+v: the site's connection %d left its exit (dns exit %v, the other site's %v)", version, pin, i, client == dnsExit, client == otherExit)
					}
				}
			}
		}
	})
}

// The exit of the site's answer does not reach it. One connection has moved on to
// an exit that does, and a newer one is still waiting. The next one joins the one
// that is answered.
func TestASiteFollowsItsAnsweredConnectionBeforeAWaitingOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []int{4, 6} {
			addrs := siteExitTestAddrsOf(version)
			parent := siteExitTestParent(t, addrs)
			reachingExit, dnsExit := siteExitTestExit(parent), siteExitTestExit(parent)
			dnsPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44001, dnsExit)
			siteExitTestAnsweredConnection(t, parent, addrs.site, 44002, reachingExit)
			time.Sleep(time.Second)
			parent.dnsExitHints = nil
			waiting := siteExitTestPath(addrs.site, 44003)
			update, _, _ := parent.sendUpdate(waiting, flowPin{})
			update.selectAffinityClient(dnsExit)
			parent.bindClientFlow(update, dnsExit)
			if !parent.bindDnsResultToExit(dnsPath, "cdn.shop.example", []netip.Addr{addrs.asset}) {
				t.Fatal("the answer for the site was not remembered")
			}
			if _, _, client := parent.sendUpdate(siteExitTestPath(addrs.asset, 44004), flowPin{}); client != reachingExit {
				t.Errorf("v%d: the site's next connection is on the waiting one's exit: %v", version, client == dnsExit)
			}
		}
	})
}

// Two sites are open on an exit each when an address of both is answered for the
// first one. A connection to it goes to the first one's exit, though the other one
// has the newer connection.
func TestAnAddressOfTwoOpenSitesGoesToTheOneLastAnswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []int{4, 6} {
			addrs := siteExitTestAddrsOf(version)
			parent := siteExitTestParent(t, addrs)
			siteExit, otherExit := siteExitTestExit(parent), siteExitTestExit(parent)
			dnsPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44001, otherExit)
			siteExitTestAnsweredConnection(t, parent, addrs.site, 44002, siteExit)
			time.Sleep(time.Second)
			siteExitTestAnsweredConnection(t, parent, addrs.other, 44003, otherExit)
			serverNames := parent.config.Load().serverNameLookup.(*testingServerNameLookup).serverNames
			serverNames[addrs.asset.String()] = []string{"www.other.example", "cdn.shop.example"}
			if !parent.bindDnsResultToExit(dnsPath, "cdn.shop.example", []netip.Addr{addrs.asset}) {
				t.Fatal("the answer for the site was not remembered")
			}
			if _, _, client := parent.sendUpdate(siteExitTestPath(addrs.asset, 44004), flowPin{}); client != siteExit {
				t.Errorf("v%d: the site's connection is on the other site's exit: %v", version, client == otherExit)
			}
		}
	})
}

// An exit that no longer takes new connections keeps no site.
func TestALaterDnsAnswerPlacesASiteWhoseExitIsNoLongerUsable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for name, stop := range map[string]func(exit *multiClientChannel){
			"warned":    func(exit *multiClientChannel) { exit.warning = true },
			"benched":   func(exit *multiClientChannel) { exit.quarantined = true },
			"unhealthy": func(exit *multiClientChannel) { exit.healthy, exit.lastUnhealthyTime = false, time.Now() },
			"a minute":  func(exit *multiClientChannel) { time.Sleep(time.Minute) },
		} {
			addrs := siteExitTestAddrsOf(4)
			parent := siteExitTestParent(t, addrs)
			firstExit, dnsExit := siteExitTestExit(parent), siteExitTestExit(parent)
			firstPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44001, firstExit)
			parent.bindDnsResultToExit(firstPath, "www.shop.example", []netip.Addr{addrs.site})
			stop(firstExit)
			dnsPath := siteExitTestRacedConnection(t, parent, addrs.dns.Next(), 44002, dnsExit)
			parent.bindDnsResultToExit(dnsPath, "www.shop.example", []netip.Addr{addrs.site})
			if _, _, client := parent.sendUpdate(siteExitTestPath(addrs.site, 44003), flowPin{}); client != dnsExit {
				t.Errorf("%s: the site did not follow the later answer (first exit %v)", name, client == firstExit)
			}
		}
	})
}

// What is remembered for the sites counts in the flows' ledger, up to its bound,
// and is given back when the client closes.
func TestMemoryBoundDnsExitHintsAreCounted(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	dohPath := destinationServiceTestPath(4, "192.0.2.53", 443)
	newParent := func(budget *TransferMemoryBudget) *RemoteUserNatMultiClient {
		parent := dnsAffinityTestParent()
		parent.dnsExitHintMemory.budget = budget
		exit := &multiClientChannel{ctx: t.Context(), settings: parent.settings}
		t.Cleanup(bindDnsAffinityTestFlow(parent, exit, dohPath).Close)
		return parent
	}
	bind := func(parent *RemoteUserNatMultiClient, from int, to int) {
		for index := from; index < to; index += 1 {
			addr := netip.AddrFrom4([4]byte{10, byte(index >> 16), byte(index >> 8), byte(index)})
			if !parent.bindDnsResultToExit(dohPath, fmt.Sprintf("www.some-site-%05d.example", index), []netip.Addr{addr}) {
				t.Fatal("an answer was not remembered")
			}
		}
	}
	heap := func() ByteCount {
		var stats runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&stats)
		return ByteCount(stats.HeapAlloc)
	}
	// what the process makes once is not the hints'
	bind(newParent(nil), 0, 1)
	budget := NewTransferMemoryBudget(mib(8))
	parent := newParent(budget)
	type hold struct {
		siteCount     int
		held, counted ByteCount
	}
	// logged at the end: the log is on the heap too
	holds := make([]hold, 0, 16)
	start, last := heap(), 0
	// the last one is past the bound
	for _, count := range []int{1, 8, 60, 115, 500, 900, 1024, 2000, 3600, dnsExitHintMostCount, 2 * dnsExitHintMostCount} {
		bind(parent, last, count)
		last = count
		holds = append(holds, hold{count, heap() - start, budget.CountedByteCount()})
	}
	for _, hold := range holds {
		t.Logf("%d sites: %d B held, %d B counted", hold.siteCount, hold.held, hold.counted)
		if hold.counted < hold.held {
			t.Errorf("%d sites hold more than they count", hold.siteCount)
		}
	}
	if most, last := holds[len(holds)-2], holds[len(holds)-1]; last.counted != most.counted {
		t.Errorf("past the bound the count went from %d to %d B", most.counted, last.counted)
	}
	parent.stateLock.Lock()
	parent.dnsExitHintMemory.endWithLock()
	parent.stateLock.Unlock()
	if counted := budget.CountedByteCount(); counted != 0 {
		t.Errorf("%d B are still counted after the close", counted)
	}
	runtime.KeepAlive(parent)
}

// The bound follows the memory target. At the bound the oldest answer goes for a
// new one, but not that of a site with an open connection.
func TestTheOldestDnsAnswerOfASiteWithoutConnectionsGoesFirst(t *testing.T) {
	for memoryTarget, want := range map[ByteCount]int{
		0: 4096, mib(8): 256, mib(32): 1024, mib(64): 2048, mib(128): 4096, mib(512): 4096,
	} {
		if count := dnsExitHintCountForMemoryTarget(memoryTarget); count != want {
			t.Errorf("%d answers are remembered at %d B, want %d", count, memoryTarget, want)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []int{4, 6} {
			addrs := siteExitTestAddrsOf(version)
			parent := siteExitTestParent(t, addrs)
			parent.settings.DnsExitHintMaxCount = 3
			dnsPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44001, siteExitTestExit(parent))
			siteExitTestRacedConnection(t, parent, addrs.site, 44002, siteExitTestExit(parent))
			names := []string{"www.shop.example", "www.old.example", "www.other.example", "www.new.example"}
			nameAddrs := []netip.Addr{addrs.site, addrs.dns.Next(), addrs.other, addrs.other.Next()}
			for i, name := range names {
				if !parent.bindDnsResultToExit(dnsPath, name, []netip.Addr{nameAddrs[i]}) {
					t.Fatal("the answer was not remembered")
				}
				time.Sleep(time.Second)
			}
			for i, name := range names {
				_, foundName := parent.dnsExitHints[affinityNameForServerName(name)]
				_, foundAddr := parent.dnsAddressExitHints[nameAddrs[i]]
				if want := i != 1; foundName != want || foundAddr != want {
					t.Errorf("v%d: %s is remembered by name %v and by address %v", version, name, foundName, foundAddr)
				}
			}
		}
	})
}

// A site with no exit of its own yet still follows its answer.
func TestDnsAnswerPlacesASiteThatHasNoExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, version := range []int{4, 6} {
			addrs := siteExitTestAddrsOf(version)
			parent := siteExitTestParent(t, addrs)
			siteExit, dnsExit := siteExitTestExit(parent), siteExitTestExit(parent)
			siteExitTestRacedConnection(t, parent, addrs.site, 44001, siteExit)
			dnsPath := siteExitTestRacedConnection(t, parent, addrs.dns, 44002, dnsExit)
			if !parent.bindDnsResultToExit(dnsPath, "www.other.example", []netip.Addr{addrs.other}) {
				t.Fatal("the answer for the other site was not remembered")
			}
			if _, _, client := parent.sendUpdate(siteExitTestPath(addrs.other, 44003), flowPin{}); client != dnsExit {
				t.Errorf("v%d: the new site did not follow its DNS answer", version)
			}
		}
	})
}
