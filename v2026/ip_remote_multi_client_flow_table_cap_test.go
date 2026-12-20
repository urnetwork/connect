package connect

// The multi client's flow table cap (ip_remote_multi_client_flow_table_cap.go):
// a new flow at MultiClientSettings.MaxFlowCount retires the cheapest held
// generation through the reaper's own release, ranked by its recent activity
// whatever its protocol, and a live TCP connection keeps delivering through a
// burst of new flows. The root cause, the table following the new flow rate behind the
// tunnel nat, is TestMemoryBoundMultiClientFlowTableFollowsTheTunnelNat.

import (
	"context"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// A fixture multi client capped at maxFlowCount, with room for the teardowns
// its retirements send their sources.
func flowTableCapTestParent(ctx context.Context, maxFlowCount int) *RemoteUserNatMultiClient {
	settings := DefaultMultiClientSettings()
	settings.DestinationAffinity = false
	settings.MaxFlowCount = maxFlowCount
	parent := flowReaperTestParent(ctx, settings)
	parent.removalReceiveQueue = make(chan receivePacket, 16)
	return parent
}

// The teardowns the parent's retirements sent their sources since the last
// call.
func flowTableCapTestTeardownCount(parent *RemoteUserNatMultiClient) int {
	count := 0
	for {
		select {
		case <-parent.removalReceiveQueue:
			count += 1
		default:
			return count
		}
	}
}

// Whether the parent holds update, and how many generations it holds.
func flowTableCapTestHeld(parent *RemoteUserNatMultiClient, update *multiClientChannelUpdate) (bool, int) {
	parent.stateLock.Lock()
	defer parent.stateLock.Unlock()
	return parent.flowUpdates[update], len(parent.flowUpdates)
}

// At the cap a new flow retires the cheapest held generation: a done one
// first, then the least recently active of the unanswered flows and the flows
// idle past MaxFlowCountLiveTimeout, and a live connection only when every
// generation held is one. Each live generation retired sends its source the
// teardown an idle one gets; a done one sends none.
func TestMultiClientFlowTableCapRetiresTheCheapestFlowFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const maxFlowCount = 4
		parent := flowTableCapTestParent(t.Context(), maxFlowCount)
		liveTimeout := parent.settings.MaxFlowCountLiveTimeout
		if liveTimeout != 300*time.Second {
			t.Fatalf("the live timeout is %s, want the provider's TCP reaper of 300 s", liveTimeout)
		}
		port := 41000
		// a second after the last packet, a new flow of protocol
		open := func(protocol IpProtocol) (*IpPath, *multiClientChannelUpdate) {
			time.Sleep(time.Second)
			path := flowReaperTestPath(4, protocol, port)
			port += 1
			update, _, _ := parent.sendUpdate(path, flowPin{})
			if update == nil {
				t.Fatalf("flow %d was not opened", path.SourcePort)
			}
			return path, update
		}
		// the connection's answer, then the device's acknowledgement
		answer := func(path *IpPath, update *multiClientChannelUpdate) {
			update.receivedInbound.Store(true)
			time.Sleep(time.Second)
			parent.sendUpdate(path, flowPin{})
		}
		openRetiring := func(protocol IpProtocol, want *multiClientChannelUpdate, why string) (*IpPath, *multiClientChannelUpdate) {
			t.Helper()
			live := !want.IsDone()
			path, update := open(protocol)
			held, count := flowTableCapTestHeld(parent, want)
			if held || !want.IsDone() {
				t.Fatalf("%s: not retired", why)
			}
			if count != maxFlowCount {
				t.Fatalf("%s: the table holds %d generations, want its cap %d", why, count, maxFlowCount)
			}
			teardownCount := flowTableCapTestTeardownCount(parent)
			if live && teardownCount != 1 || !live && teardownCount != 0 {
				t.Fatalf("%s: %d teardowns for a generation that was live %t", why, teardownCount, live)
			}
			return path, update
		}

		livePath, live := open(IpProtocolTcp)
		answer(livePath, live)
		liveTime := time.Now()
		_, u1 := open(IpProtocolUdp)
		_, u2 := open(IpProtocolUdp)
		_, syn := open(IpProtocolTcp)
		_, u3 := openRetiring(IpProtocolUdp, u1, "a live connection stays though it is the least recently active")
		_, u4 := openRetiring(IpProtocolUdp, u2, "the least recently active unanswered flow")
		_, u5 := openRetiring(IpProtocolUdp, syn, "an unanswered connection goes by age with the unanswered datagrams")

		time.Sleep(time.Until(liveTime.Add(liveTimeout - 2*time.Second)))
		_, u6 := openRetiring(IpProtocolUdp, u3, "a connection idle a second short of the live timeout stays live")
		_, u7 := openRetiring(IpProtocolUdp, live, "a connection idle past the live timeout goes by age")

		closedPath, closed := openRetiring(IpProtocolTcp, u4, "the least recently active unanswered flow")
		answer(closedPath, closed)
		// both FINs acknowledged: the reaper's to take
		parent.retireCompletedTcpFlow(closed)
		_, u8 := openRetiring(IpProtocolUdp, closed, "a completed connection goes first, though newer than every flow held")

		lives := []*multiClientChannelUpdate{}
		for i, want := range []*multiClientChannelUpdate{u5, u6, u7, u8} {
			path, update := openRetiring(IpProtocolTcp, want, fmt.Sprintf("live connection %d retires the least recently active unanswered flow", i))
			answer(path, update)
			lives = append(lives, update)
		}
		openRetiring(IpProtocolTcp, lives[0], "the least recently active live connection goes when every generation held is one")
		for _, update := range lives[1:] {
			if held, _ := flowTableCapTestHeld(parent, update); !held || update.IsDone() {
				t.Fatalf("a live connection newer than the one retired was retired")
			}
		}
		if count := parent.flowTableCapRetiredCount.Load(); count != 12 {
			t.Fatalf("the cap retired %d generations, want 12", count)
		}
	})
}

// A video call, three UDP flows answered and active every 100 ms, beside
// answered TCP connections that sit idle once their page loaded: at the cap a
// new connection retires the idle connection longest idle, and never a flow of
// the call while an idle connection is held. Before, every flow but TCP ranked
// with the unanswered ones, so the first new connection at the cap retired a
// flow of the call (owner 2026-12-19: rank by recent activity, not protocol).
func TestMultiClientFlowTableCapKeepsAnActiveCallOverIdleConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const maxFlowCount = 32
		parent := flowTableCapTestParent(t.Context(), maxFlowCount)
		port := 43000
		// a flow answered at its first packet, as a page's connection or a
		// call's media flow is
		open := func(protocol IpProtocol) *multiClientChannelUpdate {
			path := flowReaperTestPath(4, protocol, port)
			port += 1
			update, _, _ := parent.sendUpdate(path, flowPin{})
			if update == nil {
				t.Fatalf("flow %d was not opened", path.SourcePort)
			}
			update.receivedInbound.Store(true)
			parent.stateLock.Lock()
			parent.touchFlowUpdateWithLock(update, time.Now())
			parent.stateLock.Unlock()
			return update
		}
		call := []*multiClientChannelUpdate{}
		for range 3 {
			call = append(call, open(IpProtocolUdp))
		}
		// the call's packets, every 100 ms
		talk := func(d time.Duration) {
			for range d / (100 * time.Millisecond) {
				time.Sleep(100 * time.Millisecond)
				parent.stateLock.Lock()
				for _, update := range call {
					if update.IsDone() {
						parent.stateLock.Unlock()
						t.Fatalf("a flow of the call was retired")
					}
					parent.touchFlowUpdateWithLock(update, time.Now())
				}
				parent.stateLock.Unlock()
			}
		}
		// pages load and their connections sit idle; the table fills, and
		// each new connection then retires the one idle longest
		idles := []*multiClientChannelUpdate{}
		for range 4 * maxFlowCount {
			talk(time.Second)
			idles = append(idles, open(IpProtocolTcp))
			flowTableCapTestTeardownCount(parent)
		}
		// the oldest went first: every one retired is older than every one held
		held := 0
		for i, update := range idles {
			if update.IsDone() {
				if 0 < held {
					t.Fatalf("connection %d was retired while an older idle one is held", i)
				}
				continue
			}
			held += 1
		}
		if want := maxFlowCount - len(call); held != want {
			t.Fatalf("the table holds %d of the idle connections, want %d beside the call", held, want)
		}
		for _, update := range call {
			if update.IsDone() {
				t.Fatalf("a flow of the call was retired")
			}
		}
	})
}

// A generation an affinity transition reserves stays at the cap, as the
// reaper keeps it, until its transition ends.
func TestMultiClientFlowTableCapKeepsAGenerationAnAffinityTransitionReserves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := flowTableCapTestParent(t.Context(), 2)
		port := 42000
		open := func() *multiClientChannelUpdate {
			time.Sleep(time.Second)
			update, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolUdp, port), flowPin{})
			port += 1
			if update == nil {
				t.Fatalf("flow %d was not opened", port-1)
			}
			return update
		}
		reserved := open()
		other := open()
		func() {
			parent.stateLock.Lock()
			defer parent.stateLock.Unlock()
			parent.affinityTransitions = map[*multiClientChannelUpdate]*multiClientAffinityTransition{
				reserved: {parent: parent, previous: reserved, deadline: time.Now().Add(time.Minute)},
			}
		}()
		open()
		if held, _ := flowTableCapTestHeld(parent, reserved); !held || reserved.IsDone() {
			t.Fatalf("the reserved generation was retired")
		}
		if held, _ := flowTableCapTestHeld(parent, other); held {
			t.Fatalf("the least recently active generation not reserved stayed")
		}

		func() {
			parent.stateLock.Lock()
			defer parent.stateLock.Unlock()
			delete(parent.affinityTransitions, reserved)
		}()
		open()
		if held, count := flowTableCapTestHeld(parent, reserved); held || count != 2 {
			t.Fatalf("the generation whose reservation ended stayed (held %t, %d generations)", held, count)
		}
	})
}

// The cap is MaxFlowCount, lowered to the tunnel nat's cap when one is set;
// non-positive takes the tunnel nat's cap, or none without one.
func TestMultiClientMaxFlowCountIsTheLowerOfItsOwnAndTheTunnelNats(t *testing.T) {
	if DefaultMultiClientSettings().MaxFlowCount != TunnelNatMaxFlowCount {
		t.Fatalf("the default cap is %d, want the tunnel nat's default %d", DefaultMultiClientSettings().MaxFlowCount, TunnelNatMaxFlowCount)
	}
	cases := []struct {
		maxFlowCount    int
		natMaxFlowCount int
		want            int
	}{
		{maxFlowCount: 16 * 1024, natMaxFlowCount: 0, want: 16 * 1024},
		{maxFlowCount: 16 * 1024, natMaxFlowCount: 4 * 1024, want: 4 * 1024},
		{maxFlowCount: 2 * 1024, natMaxFlowCount: 4 * 1024, want: 2 * 1024},
		{maxFlowCount: 0, natMaxFlowCount: 4 * 1024, want: 4 * 1024},
		{maxFlowCount: -1, natMaxFlowCount: 0, want: 0},
	}
	for _, c := range cases {
		settings := DefaultMultiClientSettings()
		settings.MaxFlowCount = c.maxFlowCount
		if 0 < c.natMaxFlowCount {
			settings.TunnelNat = NewTunnelNatWithMaxFlowCount(c.natMaxFlowCount)
		}
		multiClient := &RemoteUserNatMultiClient{settings: settings}
		if got := multiClient.maxFlowCount(); got != c.want {
			t.Errorf("MaxFlowCount %d with a tunnel nat capped at %d: the cap is %d, want %d", c.maxFlowCount, c.natMaxFlowCount, got, c.want)
		}
	}
	if got := (&RemoteUserNatMultiClient{}).maxFlowCount(); got != 0 {
		t.Errorf("a multi client without settings has a cap of %d, want none", got)
	}
}

// An active TCP connection keeps its generation and keeps delivering while a
// real multi client takes four times its cap of new UDP flows, each answered,
// and its app gets no reset: the cap retires the least recently active flow,
// and the connection's exchanges between the new flows keep it more recently
// active than most of them, whatever its protocol.
func TestMultiClientFlowTableCapKeepsAnActiveTcpConnectionDelivering(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const maxFlowCount = 16
		harness := newReraceHarness(t, []reraceExitSpec{{name: "a", tier: 0}}, func(settings *MultiClientSettings) {
			settings.MaxFlowCount = maxFlowCount
		})
		path := reraceFlow(4, 0, 30000)
		if _, _, ok := harness.connect(path); !ok {
			t.Fatalf("the connection was not answered")
		}
		offset := uint32(0)
		exchange := func(why string) {
			t.Helper()
			before := len(harness.delivered(path))
			payload := []byte("request")
			if !harness.send(reraceSegment(path, offset, payload)) {
				t.Fatalf("%s: the segment was not sent", why)
			}
			offset += uint32(len(payload))
			if len(harness.delivered(path)) <= before {
				t.Fatalf("%s: the echo was not delivered", why)
			}
		}
		exchange("established")
		connection := harness.update(path)
		if connection == nil || !connection.receivedInbound.Load() {
			t.Fatalf("the connection has no answered generation")
		}
		// the first new flows are more recently active than the connection,
		// until its next exchange
		harness.sleep(time.Second)

		port := 40000
		for i := range 4 * maxFlowCount {
			if 0 < i && i%(maxFlowCount/2) == 0 {
				exchange(fmt.Sprintf("after %d new flows", i))
			}
			udp := reraceUdpFlow(4, 1, port)
			port += 1
			if !harness.send(ipOosUdpPacket(udp, []byte("ping"))) {
				t.Fatalf("udp flow %d was not sent", udp.SourcePort)
			}
			if _, flowCount := flowTableCapTestHeld(harness.multiClient, nil); maxFlowCount < flowCount {
				t.Fatalf("the multi client holds %d flows, over its cap %d", flowCount, maxFlowCount)
			}
		}
		if count := harness.multiClient.flowTableCapRetiredCount.Load(); count < 3*maxFlowCount {
			t.Fatalf("the cap retired %d generations, want at least %d", count, 3*maxFlowCount)
		}
		if update := harness.update(path); update != connection || connection.IsDone() {
			t.Fatalf("the active connection was retired")
		}
		exchange("after the burst")
		for _, packet := range harness.delivered(path) {
			if parsed, err := ParseIpPath(packet.packet); err == nil && parsed.Protocol == IpProtocolTcp && parsed.Rst {
				t.Fatalf("the app got a reset for its active connection at +%s", packet.at.Sub(harness.start))
			}
		}
	})
}

// Every generation the cap retires leaves every index: flowUpdates and its
// activity order, the tuple's route, its client's entry and its affinity
// entries, and is closed, its race and pooled buffers released (the pool's
// reconciliation at cleanup). A real multi client with destination affinity
// takes five times its cap of answered connections, unanswered connections
// and UDP flows.
func TestMultiClientFlowTableCapRetirementLeavesNoIndexEntry(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const maxFlowCount = 8
		unansweredIp := reraceFlow(4, 1, 0).DestinationIp
		harness := newReraceHarness(t, []reraceExitSpec{{
			name: "a",
			tier: 0,
			answer: func(path *IpPath) reraceAnswer {
				if path.Protocol == IpProtocolTcp && path.DestinationIp.Equal(unansweredIp) {
					return reraceSilent
				}
				return reraceAccept
			},
		}}, func(settings *MultiClientSettings) {
			settings.MaxFlowCount = maxFlowCount
		})
		multiClient := harness.multiClient
		if !multiClient.settings.DestinationAffinity {
			t.Fatalf("destination affinity is off, so no affinity entry is written")
		}

		generations := []*multiClientChannelUpdate{}
		port := 30000
		for i := range 5 * maxFlowCount {
			var packet []byte
			var path *IpPath
			switch i % 3 {
			case 0:
				path = reraceFlow(4, 0, port)
				packet = reraceTcpPacket(path, tcpFlagSyn, path.SequenceNumber, 0, nil)
			case 1:
				path = reraceFlow(4, 1, port)
				packet = reraceTcpPacket(path, tcpFlagSyn, path.SequenceNumber, 0, nil)
			default:
				path = reraceUdpFlow(4, 2, port)
				packet = ipOosUdpPacket(path, []byte("ping"))
			}
			port += 1
			if !harness.send(packet) {
				t.Fatalf("flow %d was not sent", path.SourcePort)
			}
			if i%3 == 0 {
				// the device's acknowledgement of its answer
				if !harness.send(reraceSegment(path, 0, nil)) {
					t.Fatalf("flow %d was not acknowledged", path.SourcePort)
				}
			}
			update := harness.update(path)
			if update == nil {
				t.Fatalf("flow %d has no generation", path.SourcePort)
			}
			generations = append(generations, update)
		}

		affinityEntryCount := 0
		func() {
			multiClient.stateLock.Lock()
			defer multiClient.stateLock.Unlock()
			if maxFlowCount < len(multiClient.flowUpdates) {
				t.Errorf("the multi client holds %d flows, over its cap %d", len(multiClient.flowUpdates), maxFlowCount)
			}
			linkedCount := 0
			for class := range multiClient.flowOrders {
				order := &multiClient.flowOrders[class]
				var previous *multiClientChannelUpdate
				for update := order.head; update != nil; update = update.flowOrderNext {
					if update.flowOrder != order || update.flowOrderPrev != previous || !multiClient.flowUpdates[update] {
						t.Errorf("activity order %d links a generation the table does not hold, or out of place", class)
					}
					previous = update
					linkedCount += 1
				}
				if order.tail != previous {
					t.Errorf("activity order %d ends at another generation than its tail", class)
				}
			}
			if linkedCount != len(multiClient.flowUpdates) {
				t.Errorf("the activity orders link %d generations, the table holds %d", linkedCount, len(multiClient.flowUpdates))
			}
			for path, update := range multiClient.ip4PathUpdates {
				if !multiClient.flowUpdates[update] {
					t.Errorf("the route of %v names a generation the table does not hold", path)
				}
			}
			for _, updates := range multiClient.clientUpdates {
				for update := range updates {
					if !multiClient.flowUpdates[update] {
						t.Errorf("a client entry names a generation the table does not hold")
					}
				}
			}
			for group, paths := range multiClient.affinityIp4Paths {
				for path := range paths {
					affinityEntryCount += 1
					if update := multiClient.ip4PathUpdates[path]; update == nil || !multiClient.flowUpdates[update] || !update.affinityIp4Paths.has(group) {
						t.Errorf("an affinity entry of %v names a tuple with no held generation in its group", path)
					}
				}
				if joinLog := multiClient.affinityIp4JoinLogs[group]; joinLog == nil || joinLog.entryCount != len(paths) {
					t.Errorf("an affinity group's join log does not count its entries")
				}
			}
			for group, stalePaths := range multiClient.staleAffinityIp4Paths {
				for path := range stalePaths {
					if _, ok := multiClient.affinityIp4Paths[group][path]; !ok {
						t.Errorf("a stale affinity mark of %v outlived its entry", path)
					}
				}
			}
			for group := range multiClient.affinityIp4JoinLogs {
				if _, ok := multiClient.affinityIp4Paths[group]; !ok {
					t.Errorf("an affinity join log outlived its group")
				}
			}
		}()
		if affinityEntryCount == 0 {
			t.Fatalf("no affinity entry was written, so none was shown to leave")
		}

		retiredCount := 0
		for _, update := range generations {
			if held, _ := flowTableCapTestHeld(multiClient, update); held {
				continue
			}
			retiredCount += 1
			multiClient.stateLock.Lock()
			linked := update.flowOrder != nil || update.flowOrderPrev != nil || update.flowOrderNext != nil
			multiClient.stateLock.Unlock()
			update.stateLock.Lock()
			race := update.race
			update.stateLock.Unlock()
			if !update.IsDone() || update.client.Load() != nil || linked || race != nil {
				t.Errorf("a retired generation of %d is not closed (done %t, client %t, linked %t, race %t)",
					update.ipPath.SourcePort, update.IsDone(), update.client.Load() != nil, linked, race != nil)
			}
		}
		if retiredCount != len(generations)-maxFlowCount || multiClient.flowTableCapRetiredCount.Load() != uint64(retiredCount) {
			t.Fatalf("%d of %d generations retired, the cap counts %d, want %d", retiredCount, len(generations), multiClient.flowTableCapRetiredCount.Load(), len(generations)-maxFlowCount)
		}
	})
}

// A packet of a held flow moves its generation in its activity order with no
// allocation, sent or received.
func TestMultiClientFlowTableCapPacketAllocatesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	parent := flowTableCapTestParent(ctx, 4)
	paths := []*IpPath{
		flowReaperTestPath(4, IpProtocolUdp, 43000),
		flowReaperTestPath(4, IpProtocolTcp, 43001),
		flowReaperTestPath(4, IpProtocolUdp, 43002),
	}
	for _, path := range paths {
		if update, _, _ := parent.sendUpdate(path, flowPin{}); update == nil {
			t.Fatalf("flow %d was not opened", path.SourcePort)
		}
	}
	i := 0
	allocs := testing.AllocsPerRun(1000, func() {
		path := paths[i%len(paths)]
		i += 1
		parent.sendUpdate(path, flowPin{})
		parent.receiveUpdate(path)
	})
	if allocs != 0 {
		t.Fatalf("a packet of a held flow allocates %.1f times", allocs)
	}
}

// A new UDP flow at the cap, retiring the least recently active: its cost
// does not grow with the cap.
func BenchmarkMultiClientFlowTableCapNewFlowAtTheCap(b *testing.B) {
	for _, maxFlowCount := range []int{1024, 16 * 1024} {
		b.Run(fmt.Sprintf("cap=%d", maxFlowCount), func(b *testing.B) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			parent := flowTableCapTestParent(ctx, maxFlowCount)
			// teardowns are delivered inline without a queue; none is
			// subscribed
			parent.removalReceiveQueue = nil
			parent.log = NewNoopLogger()
			pathOf := func(i int) *IpPath {
				path := flowReaperTestPath(4, IpProtocolUdp, 1024+i%60000)
				path.DestinationIp = net.IPv4(198, 51, 100, byte(i/60000)).To4()
				return path
			}
			for i := range maxFlowCount {
				parent.sendUpdate(pathOf(i), flowPin{})
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				parent.sendUpdate(pathOf(maxFlowCount+i), flowPin{})
			}
		})
	}
}
