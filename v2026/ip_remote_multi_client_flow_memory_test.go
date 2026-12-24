package connect

// The remote route's flow state counted in the flows' ledger
// (ip_remote_multi_client_flow_memory.go): a generation while the flow table
// holds it, a race and its exits while it runs, a SYN retry while the flow
// keeps it, a probe while it runs, and a stats path or receive-ack destination
// while the stats window holds it, each given back once on every path that
// ends it, and never refused for the ledger. The root cause, flow state no
// ledger counted, is the sdk's
// TestMemoryBoundIosNewFlowsBeforeTheWindowConnectsStayInTheLedgers and
// TestMemoryBoundIosHeldFlowsReleasedWhenTheWindowConnectsStayInTheLedgers.

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A fixture multi client with a flow table capped at maxFlowCount and a flows'
// ledger of ledgerByteCount.
func flowMemoryTestParent(ctx context.Context, maxFlowCount int, ledgerByteCount ByteCount) (*RemoteUserNatMultiClient, *TransferMemoryBudget) {
	parent := flowTableCapTestParent(ctx, maxFlowCount)
	budget := NewTransferMemoryBudget(ledgerByteCount)
	parent.settings.FlowMemoryBudget = budget
	return parent, budget
}

// Each generation is counted while the flow table holds it: one the cap
// retires gives its count back for the new one, one the reaper retires gives
// it back, and the multi client's close gives back the rest. A count is never
// an admission: the ledger admits nothing for it.
func TestMultiClientFlowMemoryCountsEachGenerationWhileTheTableHoldsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const generationCount = 4
		parent, budget := flowMemoryTestParent(t.Context(), generationCount, 1024*1024)
		// what the multi client's close reads beside the flow table
		parent.cancel = func() {}
		parent.config.Store(&multiClientConfig{})
		parent.blockActionCache = newBlockActionCache(time.Minute, 16)
		parent.blockActionIgnoreCache = newBlockActionIgnoreCache(time.Minute, 16)
		charge := parent.settings.FlowGenerationByteCount
		port := 43000
		open := func() *multiClientChannelUpdate {
			time.Sleep(time.Second)
			update, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolUdp, port), flowPin{})
			port += 1
			if update == nil {
				t.Fatalf("flow %d was refused", port-1)
			}
			return update
		}
		first := open()
		for range generationCount - 1 {
			open()
		}
		if counted := budget.CountedByteCount(); counted != generationCount*charge || budget.UsedByteCount() != 0 {
			t.Fatalf("%d generations count %d bytes and admit %d, want %d counted and none admitted",
				generationCount, counted, budget.UsedByteCount(), generationCount*charge)
		}
		open()
		if held, count := flowTableCapTestHeld(parent, first); held || count != generationCount {
			t.Fatalf("the cap kept the least recently active generation (held %t, %d generations)", held, count)
		}
		if counted := budget.CountedByteCount(); counted != generationCount*charge {
			t.Fatalf("a generation retired at the cap for a new one left %d bytes counted, want %d", counted, generationCount*charge)
		}
		if first.flowMemoryByteCount.Load() != 0 {
			t.Fatal("the retired generation still holds its count")
		}
		flowTableCapTestTeardownCount(parent)

		time.Sleep(parent.settings.SequenceIdleTimeout + time.Second)
		retired, _, _ := parent.detachIdleFlows(time.Now())
		parent.finishRetiredFlows(retired)
		if len(retired) != generationCount || budget.CountedByteCount() != 0 {
			t.Fatalf("the reaper retired %d idle generations and left %d bytes counted", len(retired), budget.CountedByteCount())
		}
		flowTableCapTestTeardownCount(parent)

		open()
		open()
		parent.Close()
		if counted := budget.CountedByteCount(); counted != 0 {
			t.Fatalf("the multi client's close left %d bytes counted", counted)
		}
	})
}

// Below the cap, a ledger with no room left never refuses a new flow and
// never retires a flow for it, a live connection or one cheap to lose: a
// flow's state is small work, counted past the ledger's total (owner
// 2026-12-19: count all, limit the big). The strict charging refused the new
// flow, its packet dropped, or retired a held flow for it.
func TestMultiClientFlowMemoryNeverRefusesANewFlowForTheLedger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := flowTableCapTestParent(t.Context(), 4096)
		charge := parent.settings.FlowGenerationByteCount
		budget := NewTransferMemoryBudget(4 * charge)
		parent.settings.FlowMemoryBudget = budget
		livePath := flowReaperTestPath(4, IpProtocolTcp, 44000)
		live, _, _ := parent.sendUpdate(livePath, flowPin{})
		if live == nil {
			t.Fatal("the first flow was refused")
		}
		// the connection's answer, then the device's acknowledgement
		live.receivedInbound.Store(true)
		time.Sleep(time.Second)
		parent.sendUpdate(livePath, flowPin{})
		unanswered, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolUdp, 44001), flowPin{})
		if unanswered == nil {
			t.Fatal("the second flow was refused")
		}
		// large work holds all the ledger admits
		fill := budget.Available()
		if !budget.TryReserve(fill) || budget.Available() != 0 {
			t.Fatal("reserve the ledger")
		}
		const newCount = 8
		for index := range newCount {
			time.Sleep(time.Second)
			if update, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolUdp, 44002+index), flowPin{}); update == nil {
				t.Fatalf("new flow %d was refused with the ledger full", index)
			}
		}
		for _, update := range []*multiClientChannelUpdate{live, unanswered} {
			if held, _ := flowTableCapTestHeld(parent, update); !held || update.IsDone() {
				t.Fatal("a held flow was retired for a new one with the ledger full")
			}
		}
		if _, count := flowTableCapTestHeld(parent, live); count != 2+newCount {
			t.Fatalf("the table holds %d generations, want %d", count, 2+newCount)
		}
		if counted := budget.CountedByteCount(); counted != (2+newCount)*charge {
			t.Fatalf("the ledger counts %d bytes, want the %d generations' %d", counted, 2+newCount, (2+newCount)*charge)
		}
		budget.Release(fill)
	})
}

// The cap is a plain count, whatever the flows' ledger: MaxFlowCount lowered
// to the tunnel nat's cap. The strict charging capped the table at the
// generations the ledger funded, 128 on the iOS extension's flows' ledger.
func TestMultiClientFlowTableCapIsAPlainCount(t *testing.T) {
	cases := []struct {
		ledgerByteCount ByteCount
		maxFlowCount    int
		natMaxFlowCount int
		want            int
	}{
		{ledgerByteCount: 0, maxFlowCount: 16 * 1024, natMaxFlowCount: 4 * 1024, want: 4 * 1024},
		// the iOS extension's flows' ledger, a sixty-fourth of its 32 MiB
		{ledgerByteCount: 512 * 1024, maxFlowCount: 16 * 1024, natMaxFlowCount: 4 * 1024, want: 4 * 1024},
		{ledgerByteCount: 512 * 1024, maxFlowCount: 16 * 1024, natMaxFlowCount: 1169, want: 1169},
		{ledgerByteCount: 512 * 1024, maxFlowCount: 100, natMaxFlowCount: 4 * 1024, want: 100},
		{ledgerByteCount: 512 * 1024, maxFlowCount: 0, natMaxFlowCount: 200, want: 200},
		{ledgerByteCount: 512 * 1024, maxFlowCount: 0, natMaxFlowCount: 0, want: 0},
		{ledgerByteCount: 1, maxFlowCount: 16 * 1024, natMaxFlowCount: 0, want: 16 * 1024},
	}
	for _, c := range cases {
		settings := DefaultMultiClientSettings()
		settings.MaxFlowCount = c.maxFlowCount
		if 0 < c.ledgerByteCount {
			settings.FlowMemoryBudget = NewTransferMemoryBudget(c.ledgerByteCount)
		}
		if 0 < c.natMaxFlowCount {
			settings.TunnelNat = NewTunnelNatWithMaxFlowCount(c.natMaxFlowCount)
		}
		multiClient := &RemoteUserNatMultiClient{settings: settings}
		if got := multiClient.FlowTableCap(); got != c.want {
			t.Errorf("a %d-byte ledger, MaxFlowCount %d, a tunnel nat capped at %d: the cap is %d, want %d",
				c.ledgerByteCount, c.maxFlowCount, c.natMaxFlowCount, got, c.want)
		}
	}
}

// A race is counted its own state and one exit a candidate while it runs,
// whatever the ledger holds: the race sends to every candidate, and its end
// gives back every byte. The strict charging sent to the candidates the
// ledger funded, and refused a race it could not fund at all.
func TestMultiClientFlowMemoryCountsARaceAndItsExitsWhileItRuns(t *testing.T) {
	for _, ledgerByteCount := range []ByteCount{1, 64 * 1024} {
		parent, update, closeParent := groupTestParent(t, DisableSecurityPolicy())
		raceCharge, exitCharge := parent.settings.FlowRaceByteCount, parent.settings.FlowRaceExitByteCount
		budget := NewTransferMemoryBudget(ledgerByteCount)
		parent.settings.FlowMemoryBudget = budget
		parent.settings.MultiRaceSetOnNoResponseTimeout = time.Hour
		// large work holds the whole ledger
		if !budget.TryReserve(ledgerByteCount) {
			t.Fatal("reserve the ledger")
		}

		tcpPath := udpTestPath(4)
		tcpPath.Protocol = IpProtocolTcp
		group := requireGroupTestPacketGroup(t, MessagePoolCopy(ipOosTcpPacketSequence(tcpPath, tcpFlagSyn, 1000, nil)))
		const candidateCount = 4
		sent := make(chan *multiClientChannel, candidateCount)
		countedByteCounts := make(chan ByteCount, candidateCount)
		candidates := make([]*multiClientChannel, candidateCount)
		for i := range candidates {
			client := groupTestStalledChannel(parent.settings.ProtocolVersion)
			client.ctx = parent.ctx
			client.settings = parent.settings
			client.sendGroupForTest = func(group *parsedPacketGroup, timeout time.Duration, ack bool) (bool, error) {
				countedByteCounts <- budget.CountedByteCount()
				sent <- client
				for packetIndex := range group.packets {
					MessagePoolReturn(group.packets[packetIndex].packet)
				}
				return true, nil
			}
			candidates[i] = client
		}
		parent.groupRaceCandidatesForTest = func(group *parsedPacketGroup) []*multiClientChannel {
			return candidates
		}

		parent.sendPacketGroup(SourceId(NewId()), protocol.ProvideMode_Network, group, 0)
		close(sent)
		close(countedByteCounts)
		sentTo := map[*multiClientChannel]bool{}
		for client := range sent {
			sentTo[client] = true
		}
		if len(sentTo) != candidateCount {
			t.Errorf("a full %d-byte ledger: the packet went to %d candidates, want all %d", ledgerByteCount, len(sentTo), candidateCount)
		}
		wantCounted := raceCharge + candidateCount*exitCharge
		for counted := range countedByteCounts {
			if counted != wantCounted {
				t.Errorf("a full %d-byte ledger: the running race counted %d bytes, want %d", ledgerByteCount, counted, wantCounted)
			}
		}
		update.Close()
		if counted := budget.CountedByteCount(); counted != 0 {
			t.Errorf("a full %d-byte ledger: the race's end left %d bytes counted", ledgerByteCount, counted)
		}
		budget.Release(ledgerByteCount)
		closeParent()
	}
}

// A window channel's stats window counts each path it holds and each
// receive-ack destination of its buckets until they leave the window, past
// the ledger's total too: a path is never left unkeyed for the ledger. The
// channel's end gives back the rest, and the window counts nothing new after
// it.
func TestMultiClientFlowMemoryCountsStatsPathsUntilTheyLeaveTheWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channel := groupTestStalledChannel(1)
		settings := channel.settings
		pathCharge, useCharge := settings.FlowWindowPathByteCount, settings.FlowReceiveAckDestinationByteCount
		budget := NewTransferMemoryBudget(2 * (pathCharge + useCharge))
		settings.FlowMemoryBudget = budget
		send := func(port int) {
			path := flowReaperTestPath(4, IpProtocolUdp, port)
			path.DestinationIp = net.IPv4(203, 0, 113, byte(port%256)).To4()
			channel.addSend(64, path, &receiveAckOffer{})
		}
		heldPaths := func() int {
			channel.stateLock.Lock()
			defer channel.stateLock.Unlock()
			return channel.ip4WindowPaths.len()
		}
		send(45000)
		send(45001)
		send(45002)
		if counted := budget.CountedByteCount(); counted != 3*(pathCharge+useCharge) || heldPaths() != 3 {
			t.Fatalf("three paths past a ledger of two: %d bytes counted for %d paths, want %d for 3", counted, heldPaths(), 3*(pathCharge+useCharge))
		}
		if channel.packetStats.untrackedPathSendCount != 0 {
			t.Fatalf("%d sends were left unkeyed", channel.packetStats.untrackedPathSendCount)
		}

		// past the window, the first buckets and their paths leave it
		time.Sleep(settings.StatsWindowDuration + 2*settings.StatsWindowBucketDuration)
		send(45003)
		if counted := budget.CountedByteCount(); counted != pathCharge+useCharge || heldPaths() != 1 {
			t.Fatalf("after the window: %d bytes counted for %d paths, want %d for 1", counted, heldPaths(), pathCharge+useCharge)
		}

		channel.endWindowStatsMemory()
		if counted := budget.CountedByteCount(); counted != 0 {
			t.Fatalf("the channel's end left %d bytes counted", counted)
		}
		send(45004)
		if counted := budget.CountedByteCount(); counted != 0 {
			t.Fatalf("an ended channel counted %d bytes", counted)
		}
		time.Sleep(settings.StatsWindowDuration + 2*settings.StatsWindowBucketDuration)
		send(45005)
		if counted := budget.CountedByteCount(); counted != 0 {
			t.Fatalf("expiry after the channel's end gave back twice: %d counted", counted)
		}
	})
}

// A probe is counted with its questions until it closes, and asked whatever
// the ledger holds.
func TestMultiClientFlowMemoryCountsAProbeUntilItCloses(t *testing.T) {
	parent, client, _ := probeTestParent(t)
	names := []string{"first.example", "second.example", "third.example"}
	charge := parent.settings.FlowProbeByteCount + ByteCount(len(names))*parent.settings.FlowProbeQuestionByteCount
	budget := NewTransferMemoryBudget(charge)
	parent.settings.FlowMemoryBudget = budget
	first, ok := parent.registerProbeFlow(client, probeResolverTarget(net.ParseIP("192.0.2.53"), names[0]), names...)
	if !ok {
		t.Fatal("the first probe was not asked")
	}
	second, ok := parent.registerProbeFlow(client, probeResolverTarget(net.ParseIP("192.0.2.54"), names[0]), names...)
	if !ok {
		t.Fatal("a probe past the ledger's total was not asked")
	}
	if counted := budget.CountedByteCount(); counted != 2*charge {
		t.Fatalf("two probes count %d bytes, want %d", counted, 2*charge)
	}
	parent.unregisterProbeFlows([]*probeFlow{first, second})
	if counted := budget.CountedByteCount(); counted != 0 {
		t.Fatalf("the probes' close left %d bytes counted", counted)
	}
}

// A pure TCP control the flow keeps (its SYN retry, its readiness) is counted
// in the flows' ledger at its backing-class size until its credit is
// released, whatever the ledger holds.
func TestMultiClientFlowMemoryCountsASynRetryUntilItsCreditIsReleased(t *testing.T) {
	parent, budget := flowMemoryTestParent(context.Background(), 4096, 1024)
	source := &SendSequence{ctx: context.Background(), resendQueue: retainedControlTestSendQueue()}
	first, ok := parent.reserveFlowControlMemory(source, 1000)
	if !ok {
		t.Fatal("the first SYN retry was not kept")
	}
	second, ok := parent.reserveFlowControlMemory(source, 1000)
	if !ok {
		t.Fatal("a SYN retry past the ledger's total was not kept")
	}
	if counted := budget.CountedByteCount(); counted != 2000 || budget.UsedByteCount() != 0 {
		t.Fatalf("two SYN retries count %d bytes and admit %d, want 2000 counted", counted, budget.UsedByteCount())
	}
	first.Release()
	first.Release()
	second.Release()
	if counted := budget.CountedByteCount(); counted != 0 {
		t.Fatalf("the released retries left %d bytes counted", counted)
	}
}

// An affinity transition's renewal is counted a generation before it is
// built, whatever the ledger holds, and a renewal never admitted gives it
// back when the transition finishes.
func TestMultiClientFlowMemoryCountsARenewalUntilItsTransitionEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, budget := flowMemoryTestParent(t.Context(), 4096, DefaultMultiClientSettings().FlowGenerationByteCount)
		charge := parent.settings.FlowGenerationByteCount
		path := flowReaperTestPath(4, IpProtocolTcp, 46000)
		incumbent, _, _ := parent.sendUpdate(path, flowPin{})
		if incumbent == nil {
			t.Fatal("the incumbent was refused")
		}
		// large work holds the whole ledger
		if !budget.TryReserve(budget.TotalByteCount()) {
			t.Fatal("reserve the ledger")
		}
		transition := parent.reserveAffinityTransition(incumbent, path, flowPin{}, time.Now().Add(time.Minute))
		if transition == nil {
			t.Fatal("a renewal was not reserved with the ledger full")
		}
		if counted := budget.CountedByteCount(); counted != 2*charge {
			t.Fatalf("the incumbent and its renewal count %d bytes, want %d", counted, 2*charge)
		}
		transition.finish()
		if counted := budget.CountedByteCount(); counted != charge || incumbent.IsDone() {
			t.Fatalf("a renewal never admitted left %d bytes counted (incumbent done %t), want %d", counted, incumbent.IsDone(), charge)
		}
		budget.Release(budget.TotalByteCount())
	})
}

// A generation counts one FlowAffinityGroupByteCount for each affinity group
// it joins past its first, a new flow's and a renewal's alike, and gives it
// back with the generation. Root cause: the groups a flow joins, one a base
// domain its address has, were counted as one.
func TestMultiClientFlowMemoryCountsEachAffinityGroupPastTheFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, budget := flowMemoryTestParent(t.Context(), 4096, 1024*1024)
		parent.settings.DestinationAffinity = true
		charge := parent.settings.FlowGenerationByteCount
		groupCharge := parent.settings.FlowAffinityGroupByteCount
		for i, names := range [][]string{
			{},
			{"www.one.com", "api.one.com"},
			{"www.one.com", "www.two.com", "cdn.two.com", "www.three.com"},
		} {
			groupCount := []ByteCount{1, 1, 3}[i]
			want := charge + (groupCount-1)*groupCharge
			parent.config.Store(&multiClientConfig{serverNameLookup: stubServerNameLookup{names: names}})
			for _, version := range []int{4, 6} {
				path := flowReaperTestPath(version, IpProtocolTcp, 46300+i)
				flow, _, _ := parent.sendUpdate(path, flowPin{})
				if flow == nil {
					t.Fatalf("ip%d, names %q: the flow was refused", version, names)
				}
				if counted := budget.CountedByteCount(); counted != want {
					t.Errorf("ip%d, names %q: the flow counts %d bytes, want %d for its %d groups", version, names, counted, want, groupCount)
				}
				transition := parent.reserveAffinityTransition(flow, path, flowPin{}, time.Now().Add(time.Minute))
				if transition == nil {
					t.Fatalf("ip%d, names %q: no renewal was reserved", version, names)
				}
				transition.admit()
				if counted := budget.CountedByteCount(); counted != 2*want {
					t.Errorf("ip%d, names %q: the flow and its admitted renewal count %d bytes, want %d", version, names, counted, 2*want)
				}
				transition.finish()
				if counted := budget.CountedByteCount(); counted != want {
					t.Errorf("ip%d, names %q: the renewal alone counts %d bytes, want %d", version, names, counted, want)
				}
				transition.next.Close()
				if counted := budget.CountedByteCount(); counted != 0 {
					t.Errorf("ip%d, names %q: the closed flows left %d bytes counted", version, names, counted)
				}
			}
		}
		// a generation that gave its count back counts no group after it
		flow, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolTcp, 46310), flowPin{})
		flow.Close()
		parent.countFlowGroupsWithLock(flow, 4)
		if counted := budget.CountedByteCount(); counted != 0 {
			t.Errorf("a closed flow's groups count %d bytes", counted)
		}
	})
}

// A renewal whose source admits it after the multi client's close has begun
// (the close cancels before it takes the parent lock) is never published, so
// no flow table holds it, and its offer can finish before the close reads the
// transitions. The transition is then the new generation's last owner, and
// its finish closes it, giving back the generation, its race and the race's
// exit. Before, the finish closed only the incumbent and dropped the
// transition, and the count stayed for good in the flows' ledger, which a
// device shares across its multi clients.
func TestMultiClientFlowMemoryRenewalAdmittedAfterCloseBeganGivesBackItsCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		parent, budget := flowMemoryTestParent(ctx, 4096, 1024*1024)
		// what the multi client's close reads beside the flow table
		parent.cancel = cancel
		parent.config.Store(&multiClientConfig{})
		parent.blockActionCache = newBlockActionCache(time.Minute, 16)
		parent.blockActionIgnoreCache = newBlockActionIgnoreCache(time.Minute, 16)
		settings := parent.settings
		path := flowReaperTestPath(4, IpProtocolTcp, 46100)
		incumbent, _, _ := parent.sendUpdate(path, flowPin{})
		if incumbent == nil {
			t.Fatal("the incumbent was refused")
		}
		transition := parent.reserveAffinityTransition(incumbent, path, flowPin{}, time.Now().Add(time.Minute))
		if transition == nil {
			t.Fatal("no renewal was reserved")
		}
		// the renewal's race has started, with one exit
		func() {
			transition.next.stateLock.Lock()
			defer transition.next.stateLock.Unlock()
			parent.startRaceWithLock(transition.next)
			parent.fundRaceExitWithLock(transition.next.race)
		}()
		want := 2*settings.FlowGenerationByteCount + settings.FlowRaceByteCount + settings.FlowRaceExitByteCount
		if counted := budget.CountedByteCount(); counted != want {
			t.Fatalf("the incumbent and its racing renewal count %d bytes, want %d", counted, want)
		}

		// the close cancels; the renewal's source admits it and its offer
		// finishes before the close takes the parent lock
		cancel()
		transition.admit()
		transition.finish()
		parent.Close()
		synctest.Wait()
		if counted := budget.CountedByteCount(); counted != 0 {
			t.Fatalf("after the multi client's close the flows' ledger still counts %d bytes (a generation is %d, its race %d and an exit %d)",
				counted, settings.FlowGenerationByteCount, settings.FlowRaceByteCount, settings.FlowRaceExitByteCount)
		}
		if transition.next.flowMemoryByteCount.Load() != 0 || transition.next.race != nil {
			t.Fatal("the renewal still holds its generation or its race")
		}
	})
}

// A new flow whose send checks the multi client's context just before the
// close cancels it, and takes the parent lock just after the close cleared
// the flow table, is refused: the check that counts is made under the lock.
// Before, the generation joined the cleared table, where no close would end
// it, and its count stayed for good in the flows' ledger.
func TestMultiClientFlowMemoryNewFlowAfterCloseClearedTheTableIsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		parent, budget := flowMemoryTestParent(ctx, 4096, 1024*1024)
		// what the multi client's close reads beside the flow table
		parent.cancel = cancel
		parent.config.Store(&multiClientConfig{})
		parent.blockActionCache = newBlockActionCache(time.Minute, 16)
		parent.blockActionIgnoreCache = newBlockActionIgnoreCache(time.Minute, 16)
		// the close runs whole between the send's first check and its lock
		parent.beforeSendUpdateLockForTest = func() {
			parent.beforeSendUpdateLockForTest = nil
			parent.Close()
		}
		update, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolTcp, 46200), flowPin{})
		synctest.Wait()
		if update != nil {
			t.Error("a new flow joined the closed multi client's flow table")
		}
		_, flowCount := flowTableCapTestHeld(parent, update)
		if counted := budget.CountedByteCount(); counted != 0 || flowCount != 0 {
			t.Fatalf("after the multi client's close the flows' ledger counts %d bytes and the flow table holds %d generations (a generation is %d)",
				counted, flowCount, parent.settings.FlowGenerationByteCount)
		}
	})
}
