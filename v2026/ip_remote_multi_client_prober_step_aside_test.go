// The prober's checks leave the line to a page that is opening, and are done in
// time all the same (ip_remote_multi_client_prober_step_aside.go). Real checks of
// real provider clients in virtual time.
package connect

import (
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"golang.org/x/net/dns/dnsmessage"
)

// How long an exit takes to answer a check's question, and how exactly the test
// reads the clock.
const (
	stepAsideTestRoundTrip = 100 * time.Millisecond
	stepAsideTestStep      = 10 * time.Millisecond
)

// A device that has just connected. Every exit answers each question of a check,
// but only the first one answers the device's DNS connection and its apps, so a
// sweep has all others to check: one more than are checked at once.
type stepAsideTest struct {
	*reraceHarness
	version   int
	dns       *IpPath
	openCount int
	// when an app last opened a connection or asked for a name
	openTime time.Time
}

func newStepAsideTest(t *testing.T, version int) *stepAsideTest {
	t.Helper()
	specs := []reraceExitSpec{}
	for index := range DefaultMultiClientSettings().ProberConcurrency + 2 {
		answer := reraceSilent
		if index == 0 {
			answer = reraceAccept
		}
		specs = append(specs, reraceExitSpec{
			name:           string(rune('a' + index)),
			answer:         reraceAlways(answer),
			family:         IpFamilyDualstack,
			checkRoundTrip: stepAsideTestRoundTrip,
			answerCheck: func(path *IpPath, payload []byte) []byte {
				if path.Protocol == IpProtocolTcp {
					if path.Syn {
						return reraceSynAck(path)
					}
					return nil
				}
				question := dnsmessage.Message{}
				if err := question.Unpack(payload); err != nil {
					t.Error(err)
					return nil
				}
				name := question.Questions[0].Name.String()
				address := dnsTestARecord(net.IPv4(198, 51, 100, 7))
				if question.Questions[0].Type == dnsmessage.TypeAAAA {
					address = dnsTestRecord{recordType: 28, recordClass: 1, rdata: net.ParseIP("2001:db8:1::7")}
				}
				return ipOosUdpPacket(path.Reverse(), dnsTestAnswer(t, question.ID, name[:len(name)-1], 0x8180,
					[]dnsTestRecord{address}))
			},
		})
	}
	self := &stepAsideTest{
		reraceHarness: newReraceHarness(t, specs, func(settings *MultiClientSettings) {
			settings.ProviderProbe = true
			settings.WindowSizes[WindowTypeQuality] = WindowSizeSettings{
				WindowSizeMin: len(specs), WindowSizeMax: len(specs), WindowSizeHardMax: len(specs),
			}
		}),
		version: version,
		dns:     reraceFlow(version, 0, 40000),
	}
	if !self.openDns(self.dns) {
		t.Fatal("no DNS connection")
	}
	return self
}

// An app opens a connection.
func (self *stepAsideTest) open() {
	self.openTime = time.Now()
	self.openCount += 1
	self.syn(reraceFlow(self.version, 1+self.openCount%100, 42000+self.openCount))
}

// The tunnel's DNS connection sends a packet of its own.
func (self *stepAsideTest) sendDns(packet []byte) {
	self.multiClient.sendPacketWithPolicy(self.source, protocol.ProvideMode_Network, packet, reraceSendTimeout, true, groupMarkTunnel)
	self.settle()
}

// An app asks for a name.
func (self *stepAsideTest) ask() {
	self.openTime = time.Now()
	self.openCount += 1
	self.sendDns(reraceSegment(self.dns, uint32(8*self.openCount), []byte("question")))
}

// Calls act every tenth of a second until the prober's sweep begins, and returns
// when that was.
func (self *stepAsideTest) untilTheSweep(act func()) time.Time {
	self.t.Helper()
	for range 100 {
		act()
		for range 10 {
			self.sleep(stepAsideTestStep)
			if 0 < len(self.log.linesWith("event=probe_sweep ")) {
				return time.Now()
			}
		}
	}
	self.t.Fatal("no sweep")
	return time.Time{}
}

// When the exits were sent the first question for a name of a check, and the first
// connection of one. Zero for none.
func (self *stepAsideTest) checks() (name time.Time, connection time.Time) {
	for _, exit := range self.generator.exitList() {
		func() {
			exit.mutex.Lock()
			defer exit.mutex.Unlock()
			for _, packet := range exit.packets {
				first := &connection
				if packet.path.Protocol == IpProtocolUdp {
					first = &name
				}
				if probeEgressPath(packet.path) && (first.IsZero() || packet.at.Before(*first)) {
					*first = packet.at
				}
			}
		}()
	}
	return
}

// Waits until the checks of this many exits have passed, calling act every tenth
// of a second, and returns when.
func (self *stepAsideTest) untilProven(exitCount int, act func()) time.Time {
	self.t.Helper()
	for range 100 {
		act()
		for range 10 {
			if len(self.log.linesWith("event=probe exit=")) == exitCount {
				if passed := len(self.log.linesWith("result=pass")); passed != exitCount {
					self.t.Fatalf("%d of %d checks passed", passed, exitCount)
				}
				return time.Now()
			}
			self.sleep(stepAsideTestStep)
		}
	}
	self.t.Fatalf("not every exit is checked: %v", self.log.linesWith("event=probe"))
	return time.Time{}
}

// The time from a until b, and what it has to be, within the test's clock.
func (self *stepAsideTest) want(what string, from time.Time, to time.Time, want time.Duration) {
	self.t.Helper()
	if took := to.Sub(from); took < want-stepAsideTestStep || want+stepAsideTestStep < took {
		self.t.Errorf("%s after %v, want %v", what, took, want)
	}
}

// Two rounds of checks, each a round trip for the names and one for the
// connections: as long as the exits need when nothing holds the checks back.
const stepAsideTestSweepTime = 4 * stepAsideTestRoundTrip

// The exits that a sweep checks.
func (self *stepAsideTest) sweepCount() int {
	return len(self.generator.exitList()) - 1
}

// While an app opens a connection or asks for a name, no check starts. It does as
// soon as the app has been quiet for the time a page needs for its first byte.
func TestAnExitCheckWaitsForAnOpeningPage(t *testing.T) {
	assertMessagePoolOwnership(t)
	for name, act := range map[string]func(*stepAsideTest){
		"a connection": (*stepAsideTest).open,
		"a name":       (*stepAsideTest).ask,
	} {
		for _, version := range []int{4, 6} {
			runSiteOrderCase(t, fmt.Sprintf("%s over ipv%d", name, version), func(t *testing.T) {
				device := newStepAsideTest(t, version)
				quiet := device.multiClient.settings.ProberAppQuietTimeout
				device.untilTheSweep(func() { act(device) })
				provenTime := device.untilProven(device.sweepCount(), func() {})
				nameTime, _ := device.checks()
				device.want("the first check began", device.openTime, nameTime, quiet)
				device.want("every exit was proven", nameTime, provenTime, stepAsideTestSweepTime)
			})
		}
	}
}

// A page opens just after the checks have asked for their names. Their connections
// wait for it.
func TestAnExitCheckUnderWayWaitsForAnOpeningPage(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		device := newStepAsideTest(t, 4)
		device.untilTheSweep(func() {})
		device.sleep(stepAsideTestRoundTrip / 2)
		device.open()
		device.untilProven(device.sweepCount(), func() {})
		nameTime, connectionTime := device.checks()
		if !nameTime.Before(device.openTime) {
			t.Fatal("the checks had not begun when the page opened")
		}
		device.want("the first check's connection opened", device.openTime, connectionTime, device.multiClient.settings.ProberAppQuietTimeout)
	})
}

// Apps that never rest hold the checks back only so long, and every exit is proven
// that much later.
func TestAnExitCheckWaitsOnlySoLongForAppsThatNeverRest(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		device := newStepAsideTest(t, 4)
		most := device.multiClient.settings.ProberStepAsideTimeout
		sweepTime := device.untilTheSweep(device.open)
		provenTime := device.untilProven(device.sweepCount(), device.open)
		nameTime, _ := device.checks()
		device.want("the first check began", sweepTime, nameTime, most)
		device.want("every exit was proven", sweepTime, provenTime, most+stepAsideTestSweepTime)
	})
}

// On a device nobody uses, and beside a connection that only goes on, the checks
// begin with their sweep.
func TestAnExitCheckWaitsForNothingElse(t *testing.T) {
	assertMessagePoolOwnership(t)
	for name, act := range map[string]func(*stepAsideTest){
		"nobody uses the device": func(*stepAsideTest) {},
		"a connection goes on": func(device *stepAsideTest) {
			device.send(reraceSegment(reraceFlow(4, 2, 42001), 0, []byte("more")))
		},
		"the DNS connection acknowledges": func(device *stepAsideTest) {
			device.sendDns(reraceTcpPacket(device.dns, tcpFlagAck, device.dns.SequenceNumber+1, reraceServerIsn+1, nil))
		},
	} {
		runSiteOrderCase(t, name, func(t *testing.T) {
			device := newStepAsideTest(t, 4)
			device.open()
			device.sleep(time.Second)
			sweepTime := device.untilTheSweep(func() { act(device) })
			provenTime := device.untilProven(device.sweepCount(), func() { act(device) })
			nameTime, _ := device.checks()
			device.want("the first check began", sweepTime, nameTime, 0)
			device.want("every exit was proven", sweepTime, provenTime, stepAsideTestSweepTime)
		})
	}
}

// A person who asks for a check of all exits gets it at once while no sweep holds
// the turns, whatever an app opens.
func TestARequestedExitCheckWaitsForNoPage(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		device := newStepAsideTest(t, 4)
		device.open()
		device.multiClient.ProbeAllExits()
		askTime := time.Now()
		provenTime := device.untilProven(device.sweepCount()+1, device.open)
		nameTime, _ := device.checks()
		device.want("the first check began", askTime, nameTime, 0)
		device.want("every exit was proven", askTime, provenTime, stepAsideTestSweepTime)
	})
}
