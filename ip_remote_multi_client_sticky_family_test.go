package connect

// The user's Fixed IP against the family swap (ip_remote_multi_client_family.go).

import (
	"testing"
	"time"
)

// A Fixed IP window whose one exit cannot carry ipv6 keeps that exit when a
// dualstack provider becomes available.
//
// Since the FP2 ipv6 admission change (8f9959a7, 2026-11-12) a fixed profile's
// window carries an ipv6 shortfall of one, and the family swap traded the
// sticky window's working exit for a dualstack one: a desktop window
// drain-warned the exit with its flows on it, a phone's strict window removed
// it while idle. Either way the session's egress ipv4 changed with no loss
// (feedback.ur.io #58, Windows, Web mode with Fixed IP). The resize pass now
// neither probes for the candidate nor gives the exit up.
//
// Driven pass by pass through the live resize loop with the pass barrier: the
// first pass would ask the enumerator to probe for a v6-capable candidate, and
// the second, with that candidate minted and offered, would swap.
func TestStickyExitKeepsItsExitWhenDualstackAppears(t *testing.T) {
	cases := []struct {
		name       string
		windowType WindowType
		strict     bool
		flowCount  int
	}{
		// the report: a desktop app in Web mode, browsing on its exit
		{name: "desktop web fixed ip carrying flows", windowType: WindowTypeQuality, strict: false, flowCount: 3},
		// a phone's strict ceiling gives up only a flowless exit
		{name: "mobile streaming fixed ip idle", windowType: WindowTypeSpeed, strict: true, flowCount: 0},
	}
	for _, c := range cases {
		fixture := newMultiClientExpandLifecycleFixture(t)
		dualstackFixture := newMultiClientExpandLifecycleFixture(t)
		window := fixture.window
		first := <-window.clientChannelArgs
		second := <-dualstackFixture.window.clientChannelArgs
		first.IpFamily, second.IpFamily = IpFamilyV4Only, IpFamilyDualstack
		window.generator = newIpv6AdmissionGenerator(fixture, first, dualstackFixture, second)
		window.settings.StrictWindowSizeHardMax = c.strict
		// what the sdk installs for every app's Fixed IP: window min = max = 1,
		// which is FixedWindowSize 1, and no hard max
		size := WindowSizeSettings{WindowSizeMin: 1, WindowSizeMax: 1, FixedWindowSize: 1}
		window.windowType = c.windowType
		window.performanceProfile = &PerformanceProfile{WindowType: c.windowType, WindowSize: size}
		window.backendDegradedForTest = func() bool { return false }
		window.clientRemoveCallback = func(*multiClientChannel) {}
		// a swap that drain-warns a loaded exit asks for two candidates and
		// this fixture offers one: the pass ends its wait for the second soon
		window.settings.WindowExpandTimeout = 200 * time.Millisecond
		if !window.stickyExit() {
			t.Fatalf("%s: the fixture is not the Fixed IP profile", c.name)
		}

		// the session's exit: the v4-only provider, the only one the platform
		// had when the window formed
		window.clientChannelArgs <- first
		fixture.releasePing()
		if added := window.expand(size, 0, 0, 1, 1, 1, 0, windowExpandPassPlan{}); added != 1 {
			t.Fatalf("%s: forming the window admitted %d exits, want 1", c.name, added)
		}
		exits := window.unorderedClients()
		if len(exits) != 1 || exits[0].IpFamily() != IpFamilyV4Only {
			t.Fatalf("%s: the formed window holds %d exits, want its one v4-only exit", c.name, len(exits))
		}
		exit := exits[0]
		window.flowCountFunc = func(client *multiClientChannel) int {
			if client == exit {
				return c.flowCount
			}
			return 0
		}

		window.clientChannelArgs = make(chan *multiClientChannelArgs, 1)
		passDone, nextPass := make(chan struct{}, 1), make(chan struct{})
		window.afterResizePassForTest = func() {
			passDone <- struct{}{}
			select {
			case <-nextPass:
			case <-window.ctx.Done():
			}
		}
		resizeDone := make(chan struct{})
		go func() {
			defer close(resizeDone)
			window.resize()
		}()

		fixture.wait(t, "first resize pass", passDone)
		if window.takeIpv6ProbeRequest() {
			t.Errorf("%s: the window asked for a v6-capable candidate to take its working exit's slot", c.name)
		}

		// the candidate a probe finds, as the enumerator hands it over: minted,
		// offered, marked ready, and the resize pass woken
		window.clientChannelArgs <- second
		window.setIpv6CandidateReady(true)
		window.resizeMonitor.NotifyAll()
		fixture.send(t, "second resize pass", nextPass)
		fixture.wait(t, "second resize pass", passDone)

		if exit.IsDone() || exit.isWarning() || exit.isFamilySwapVictim() {
			t.Errorf("%s: the window gave up its Fixed IP exit (done %t, warning %s)", c.name, exit.IsDone(), exit.warningCause())
		}
		if clients := window.unorderedClients(); len(clients) != 1 || clients[0] != exit {
			t.Errorf("%s: the window holds %d exits, want only its Fixed IP exit", c.name, len(clients))
		}
		if offered := window.OrderedClients(); len(offered) != 1 || offered[0] != exit {
			t.Errorf("%s: new flows are offered %d exits, want only the Fixed IP exit", c.name, len(offered))
		}
		select {
		case <-window.clientChannelArgs:
		default:
			t.Errorf("%s: the window took the dualstack candidate in beside its Fixed IP exit", c.name)
		}

		fixture.cancelWindow()
		fixture.wait(t, "resize join", resizeDone)
	}
}
