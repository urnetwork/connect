// The connections of one site stay on one exit while a download fills the exit of its
// DNS answer: four orders in which they open. Real races over provider clients in
// virtual time.
package connect

import (
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Each case is a test of its own: a failed bubble ends the test it runs in.
func runSiteOrderCase(t *testing.T, name string, run func(t *testing.T)) {
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, run)
	})
}

// The places of siteOrderTest's destinations (reraceFlow).
const (
	siteOrderTestDns      = 0
	siteOrderTestSite     = 10
	siteOrderTestDownload = 100
)

// A device whose DNS connection and downloads are on the exits a test chose.
type siteOrderTest struct {
	*reraceHarness
	version int
	// what each exit returns waits here while a test holds it
	holds map[string]*reraceProviderHold

	downloadCount int

	mutex sync.Mutex
	// decides which exits answer a connection attempt; nil lets all answer
	answers func(name string, path *IpPath) bool
}

func newSiteOrderTest(t *testing.T, version int, names ...string) *siteOrderTest {
	t.Helper()
	return newSiteOrderTestWith(t, version, nil, names...)
}

func newSiteOrderTestWith(
	t *testing.T,
	version int,
	configure func(*MultiClientSettings),
	names ...string,
) *siteOrderTest {
	t.Helper()
	self := &siteOrderTest{version: version, holds: map[string]*reraceProviderHold{}}
	specs := []reraceExitSpec{}
	for _, name := range names {
		self.holds[name] = newReraceProviderHold()
		specs = append(specs, reraceExitSpec{
			name: name,
			answer: func(path *IpPath) reraceAnswer {
				self.mutex.Lock()
				defer self.mutex.Unlock()
				if self.answers != nil && !self.answers(name, path) {
					return reraceSilent
				}
				return reraceAccept
			},
			respond:      siteOrderTestRespond,
			providerHold: self.holds[name],
		})
	}
	self.reraceHarness = newReraceHarness(t, specs, configure)
	serverNames := map[string][]string{}
	for site := range 20 {
		path := reraceFlow(version, siteOrderTestSite+site, 1)
		serverNames[path.DestinationIp.String()] = []string{siteOrderTestName(site)}
	}
	self.multiClient.SetServerNameLookup(&testingServerNameLookup{serverNames: serverNames})
	return self
}

// Each site has a base domain of its own.
func siteOrderTestName(site int) string {
	return fmt.Sprintf("www.site%d.example", site)
}

// Part index of a download: 36 KiB, asked for with a request of its own.
const (
	siteOrderTestPartPacketCount = 32
	siteOrderTestPacketByteCount = 1152
)

func siteOrderTestRequest(path *IpPath, index int) []byte {
	payload := fmt.Appendf(nil, "part %04d", index)
	return reraceTcpPacket(path, tcpFlagAck|tcpFlagPsh, path.SequenceNumber+1+uint32(index*len(payload)),
		reraceServerIsn+1+uint32(index*siteOrderTestPartPacketCount*siteOrderTestPacketByteCount), payload)
}

// The origin's answer to such a request, and none to anything else.
func siteOrderTestRespond(path *IpPath, payload []byte) [][]byte {
	index := 0
	if _, err := fmt.Sscanf(string(payload), "part %04d", &index); err != nil {
		return nil
	}
	packets := [][]byte{}
	for i := range siteOrderTestPartPacketCount {
		offset := (index*siteOrderTestPartPacketCount + i) * siteOrderTestPacketByteCount
		packets = append(packets, reraceTcpPacket(path.Reverse(), tcpFlagAck, reraceServerIsn+1+uint32(offset),
			path.SequenceNumber+uint32(len(payload)), make([]byte, siteOrderTestPacketByteCount)))
	}
	return packets
}

func (self *siteOrderTest) setAnswers(answers func(name string, path *IpPath) bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.answers = answers
}

// Opens a connection that only the named exit answers.
func (self *siteOrderTest) openOn(name string, path *IpPath) {
	self.t.Helper()
	self.setAnswers(func(exitName string, _ *IpPath) bool { return exitName == name })
	defer self.setAnswers(nil)
	if _, _, ok := self.connect(path); !ok || self.boundTo(path) != self.channel(name) {
		self.t.Fatalf("no connection on exit %s", name)
	}
}

// The DNS connection on the named exit, and then a download on each of
// downloads.
func (self *siteOrderTest) start(dnsExit string, downloads ...string) (dnsPath *IpPath) {
	self.t.Helper()
	dnsPath = reraceFlow(self.version, siteOrderTestDns, 40000)
	self.openOn(dnsExit, dnsPath)
	self.download(downloads...)
	return dnsPath
}

// Four seconds of a new download on each of the exits, 360 KiB a second.
func (self *siteOrderTest) download(names ...string) {
	self.t.Helper()
	paths := []*IpPath{}
	for _, name := range names {
		path := reraceFlow(self.version, siteOrderTestDownload+self.downloadCount, 41000+self.downloadCount)
		self.downloadCount += 1
		self.openOn(name, path)
		paths = append(paths, path)
	}
	for index := range 40 {
		for _, path := range paths {
			if !self.send(siteOrderTestRequest(path, index)) {
				self.t.Fatal("the download's request was refused")
			}
		}
		self.sleep(100 * time.Millisecond)
	}
}

// From now on what these exits return waits, and what the others return does
// not.
func (self *siteOrderTest) queueAt(names ...string) {
	for name, hold := range self.holds {
		hold.set(slices.Contains(names, name))
	}
}

// The name of the exit the connection is on.
func (self *siteOrderTest) exitOf(path *IpPath) string {
	self.t.Helper()
	client := self.boundTo(path)
	for _, exit := range self.generator.exitList() {
		if client != nil && exit.destination == client.Destination() {
			return exit.name
		}
	}
	return "none"
}

// Names the addresses of these places, for both ip versions.
func (self *siteOrderTest) nameSites(names map[int][]string) {
	serverNames := map[string][]string{}
	for site, siteNames := range names {
		for _, version := range []int{4, 6} {
			serverNames[reraceFlow(version, siteOrderTestSite+site, 1).DestinationIp.String()] = siteNames
		}
	}
	self.multiClient.SetServerNameLookup(&testingServerNameLookup{serverNames: serverNames})
}

// The DNS answer for name has just come, with both addresses of the place.
func (self *siteOrderTest) answerBoth(dnsPath *IpPath, name string, site int) {
	self.t.Helper()
	addrs := []netip.Addr{}
	for _, version := range []int{4, 6} {
		addr, _ := netip.AddrFromSlice(reraceFlow(version, siteOrderTestSite+site, 1).DestinationIp)
		addrs = append(addrs, addr)
	}
	if !self.multiClient.bindDnsResultToExit(dnsPath, name, addrs) {
		self.t.Fatal("the DNS answer was not remembered")
	}
}

// Sends the connection's SYN and returns the exit it is on then.
func (self *siteOrderTest) open(version int, site int, sourcePort int) string {
	self.t.Helper()
	path := reraceFlow(version, siteOrderTestSite+site, sourcePort)
	self.syn(path)
	return self.exitOf(path)
}

// A site has an IPv4 and an IPv6 address. One connection opens before the download
// and the other one during it, or one during it and the other one after it.
func TestTheAddressesOfASiteShareAnExitAroundADownload(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, versions := range [][2]int{{4, 6}, {6, 4}} {
		runSiteOrderCase(t, fmt.Sprintf("ipv%d before the download", versions[0]), func(t *testing.T) {
			device := newSiteOrderTest(t, 4, "download", "free")
			device.nameSites(map[int][]string{0: {siteOrderTestName(0)}})
			dnsPath := device.start("download", "download")
			device.sleep(4 * time.Second)
			device.answerBoth(dnsPath, siteOrderTestName(0), 0)
			first := device.open(versions[0], 0, 42000)
			device.download("download")
			device.queueAt("download")
			if next := device.open(versions[1], 0, 42001); first != "download" || next != first {
				t.Errorf("the site is on the exits %q and %q", first, next)
			}
		})
		runSiteOrderCase(t, fmt.Sprintf("ipv%d during the download", versions[0]), func(t *testing.T) {
			device := newSiteOrderTest(t, 4, "download", "free")
			device.nameSites(map[int][]string{0: {siteOrderTestName(0)}})
			dnsPath := device.start("download", "download")
			device.answerBoth(dnsPath, siteOrderTestName(0), 0)
			device.queueAt("download")
			first := device.open(versions[0], 0, 42000)
			device.queueAt()
			device.sleep(4 * time.Second)
			if next := device.open(versions[1], 0, 42001); first == "none" || next != first {
				t.Errorf("the site is on the exits %q and %q", first, next)
			}
		})
	}
}

// Two sites share one address, and the last answer for it named the other one. The
// site that is on the busy exit stays there, also when new sites have an exit already.
func TestASiteKeepsItsExitWhenAnotherSiteSharesItsAddress(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		for _, standIn := range []bool{false, true} {
			runSiteOrderCase(t, fmt.Sprintf("ipv%d new sites placed %v", version, standIn), func(t *testing.T) {
				device := newSiteOrderTest(t, version, "download", "free")
				device.nameSites(map[int][]string{0: {siteOrderTestName(0)}, 2: {siteOrderTestName(2)}})
				dnsPath := device.start("download", "download")
				device.sleep(4 * time.Second)
				device.answerBoth(dnsPath, siteOrderTestName(0), 0)
				first := device.open(version, 0, 42000)
				device.download("download")
				device.nameSites(map[int][]string{
					0: {siteOrderTestName(0), siteOrderTestName(1)}, 2: {siteOrderTestName(2)},
				})
				device.answerBoth(dnsPath, siteOrderTestName(1), 0)
				device.queueAt("download")
				if standIn {
					device.answerBoth(dnsPath, siteOrderTestName(2), 2)
					device.open(version, 2, 42001)
				}
				if next := device.open(version, 0, 42002); first != "download" || next != first {
					t.Errorf("the site is on the exits %q and %q", first, next)
				}
			})
		}
	}
}

// Six connections of a new site open before any exit has answered one. Each is
// answered by one free exit alone, not always the same.
func TestConnectionsOfASiteThatOpenAtOnceShareAnExit(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		runSiteOrderCase(t, fmt.Sprintf("ipv%d", version), func(t *testing.T) {
			names := []string{"free0", "free1", "download"}
			device := newSiteOrderTest(t, version, names...)
			device.nameSites(map[int][]string{0: {siteOrderTestName(0)}})
			dnsPath := device.start("download", "download")
			device.answerBoth(dnsPath, siteOrderTestName(0), 0)
			device.setAnswers(func(name string, path *IpPath) bool {
				return name == "download" || name == names[path.SourcePort%2]
			})
			device.queueAt(names...)
			for index := range 6 {
				device.open(version, 0, 42000+index)
			}
			device.queueAt("download")
			device.settle()
			exits := map[string]int{}
			for index := range 6 {
				exits[device.exitOf(reraceFlow(version, siteOrderTestSite, 42000+index))] += 1
			}
			if len(exits) != 1 || exits["none"] != 0 {
				t.Errorf("the site's connections by exit: %v", exits)
			}
		})
	}
}

// The site's first connection opened before its name was known. The next one goes to
// the same address, whose name is known by now.
func TestASiteKeepsItsExitWhenItsNameIsLearnedLater(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		runSiteOrderCase(t, fmt.Sprintf("ipv%d", version), func(t *testing.T) {
			device := newSiteOrderTest(t, version, "download", "free")
			device.nameSites(nil)
			dnsPath := device.start("download", "download")
			device.openOn("download", reraceFlow(version, siteOrderTestSite, 42000))
			device.nameSites(map[int][]string{0: {siteOrderTestName(0)}, 1: {siteOrderTestName(0)}})
			device.answerBoth(dnsPath, siteOrderTestName(0), 1)
			device.queueAt("download")
			if next := device.open(version, 0, 42001); next != "download" {
				t.Errorf("the site is on the exits \"download\" and %q", next)
			}
		})
	}
}
