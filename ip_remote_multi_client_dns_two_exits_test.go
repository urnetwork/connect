// The tunnel's two DNS connections may be on two exits. A site still stays on one,
// as if both were on the first exit that answered. Real races over provider clients
// in virtual time (fixture: ip_remote_multi_client_site_orders_test.go).
package connect

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

// A device that has just connected. No exit has been checked, and none will be.
type dnsTwoExitsTest struct {
	*siteOrderTest
	first, second *IpPath
}

// The exit "a" answers the first DNS connection, and the exits "a" and "b" the second
// one, "b" sooner. The second one has to be on secondExit then. later lets both carry
// questions for five more seconds, after which their exits are judged healthy.
func newDnsTwoExitsTest(
	t *testing.T,
	version int,
	later bool,
	secondExit string,
	prepare func(device *siteOrderTest),
) *dnsTwoExitsTest {
	t.Helper()
	names := []string{"a", "b", "c"}
	device := newSiteOrderTestWith(t, version, func(settings *MultiClientSettings) {
		settings.ProviderProbe = true
		settings.ProberJoinDelay = 24 * time.Hour
	}, names...)
	device.waitForExits(len(names))
	synctest.Wait()
	if prepare != nil {
		prepare(device)
	}
	device.nameSites(dnsTwoExitsTestNames())
	self := &dnsTwoExitsTest{
		siteOrderTest: device,
		first:         reraceFlow(version, siteOrderTestDns, 40000),
		second:        reraceFlow(version, siteOrderTestDns+1, 40001),
	}
	device.setAnswers(func(name string, _ *IpPath) bool { return name == "a" })
	device.openDns(self.first)
	device.setAnswers(func(name string, _ *IpPath) bool { return name != "c" })
	device.queueAt("a")
	device.openDns(self.second)
	device.queueAt()
	device.settle()
	device.setAnswers(nil)
	if later {
		for index := range 50 {
			for _, path := range []*IpPath{self.first, self.second} {
				device.send(reraceSegment(path, uint32(index*8), []byte("question")))
			}
			device.sleep(100 * time.Millisecond)
		}
	}
	if first, second := device.exitOf(self.first), device.exitOf(self.second); first != "a" || second != secondExit {
		t.Fatalf("the DNS connections are on %q and %q", first, second)
	}
	return self
}

func dnsTwoExitsTestNames() map[int][]string {
	names := map[int][]string{}
	for site := range 3 {
		names[site] = []string{siteOrderTestName(site)}
	}
	return names
}

// Lets what the exit "b" returned arrive, then what "a" returned, and wants all
// connections on one exit.
func (self *dnsTwoExitsTest) wantOneExit(paths ...*IpPath) {
	self.t.Helper()
	self.queueAt("a")
	self.settle()
	self.queueAt()
	self.sleep(5 * time.Second)
	exits := []string{}
	for _, path := range paths {
		exits = append(exits, self.exitOf(path))
	}
	for _, exit := range exits {
		if exit == "none" || exit != exits[0] {
			self.t.Errorf("the site is on the exits %q", exits)
			return
		}
	}
}

func runDnsTwoExitsCases(t *testing.T, run func(t *testing.T, version int, later bool)) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		for _, later := range []bool{false, true} {
			runSiteOrderCase(t, fmt.Sprintf("ipv%d later %v", version, later), func(t *testing.T) { run(t, version, later) })
		}
	}
}

// No answer placed the site: its name was answered outside the tunnel, or the
// application still had its address. The exit "b" answers its first connection sooner
// than "a", and the second one not at all.
func TestASiteWithoutAnAnswerStaysOnOneExitBesideTwoDnsConnections(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		for _, gap := range []time.Duration{0, 300 * time.Millisecond, 1500 * time.Millisecond} {
			for _, named := range []bool{false, true} {
				runSiteOrderCase(t, fmt.Sprintf("ipv%d gap %v named %v", version, gap, named), func(t *testing.T) {
					device := newDnsTwoExitsTest(t, version, false, "b", nil)
					if !named {
						device.nameSites(nil)
					}
					paths := []*IpPath{
						reraceFlow(version, siteOrderTestSite, 42000), reraceFlow(version, siteOrderTestSite, 42001),
					}
					device.setAnswers(func(name string, path *IpPath) bool {
						return name == "a" || name == "b" && path.SourcePort == 42000
					})
					device.queueAt("a", "b", "c")
					device.syn(paths[0])
					if 0 < gap {
						device.queueAt("a")
						device.settle()
						device.queueAt()
						device.sleep(gap)
					}
					device.syn(paths[1])
					device.wantOneExit(paths...)
				})
			}
		}
	}
}

// The site's first connection opened before its name was known. The name is then
// answered over the second DNS connection.
func TestASiteOpenedBeforeItsNameKeepsItsExitWhenAnotherOneAnswers(t *testing.T) {
	runDnsTwoExitsCases(t, func(t *testing.T, version int, later bool) {
		device := newDnsTwoExitsTest(t, version, later, "b", nil)
		device.nameSites(nil)
		path := reraceFlow(version, siteOrderTestSite, 42000)
		device.openOn("a", path)
		device.nameSites(dnsTwoExitsTestNames())
		device.answerBoth(device.second, siteOrderTestName(0), 0)
		next := reraceFlow(version, siteOrderTestSite, 42001)
		device.syn(next)
		device.wantOneExit(path, next)
	})
}

// The site closes its connection after each page. Its name is answered over the first
// DNS connection, and before the next page over the second one.
func TestASiteThatClosesItsConnectionsKeepsTheExitOfItsFirstAnswer(t *testing.T) {
	runDnsTwoExitsCases(t, func(t *testing.T, version int, later bool) {
		device := newDnsTwoExitsTest(t, version, later, "b", nil)
		device.answerBoth(device.first, siteOrderTestName(0), 0)
		path := reraceFlow(version, siteOrderTestSite, 42000)
		device.connect(path)
		first := device.exitOf(path)
		device.send(reraceTcpPacket(path, tcpFlagRst|tcpFlagAck, path.SequenceNumber+1, reraceServerIsn+1, nil))
		device.sleep(200 * time.Millisecond)
		device.answerBoth(device.second, siteOrderTestName(0), 0)
		next := reraceFlow(version, siteOrderTestSite, 42001)
		device.connect(next)
		if exit := device.exitOf(next); first == "none" || exit != first {
			t.Errorf("the site was on %q and is on %q", first, exit)
		}
	})
}

// The other exits carry less than the first one: no IPv6, or no UDP. The site's name
// is answered over the second DNS connection.
func TestASiteIsNotSplitByAnExitThatCarriesOnlyPartOfIt(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, later := range []bool{false, true} {
		for _, missing := range []string{"ipv6", "udp"} {
			runSiteOrderCase(t, fmt.Sprintf("no %s later %v", missing, later), func(t *testing.T) {
				device := newDnsTwoExitsTest(t, 4, later, "a", func(device *siteOrderTest) {
					for _, name := range []string{"b", "c"} {
						stats := &device.channel(name).args.DestinationStats
						if missing == "ipv6" {
							stats.IpFamily = IpFamilyV4Only
						} else {
							stats.Capabilities = ProviderCapabilities{
								Ip: ProviderIpCapabilityDualstack, Protocol: ProviderProtocolCapabilityTcp,
							}
						}
					}
				})
				device.answerBoth(device.second, siteOrderTestName(0), 0)
				paths := []*IpPath{reraceFlow(4, siteOrderTestSite, 42000)}
				device.syn(paths[0])
				if missing == "ipv6" {
					paths = append(paths, reraceFlow(6, siteOrderTestSite, 42001))
					device.syn(paths[1])
				} else {
					paths = append(paths, reraceUdpFlow(4, siteOrderTestSite, 42001))
					device.send(ipOosUdpPacket(paths[1], make([]byte, 1200)))
				}
				device.wantOneExit(paths...)
			})
		}
	}
}
