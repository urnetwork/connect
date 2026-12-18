package connect

// The remote route's flow state charged to the flows' ledger
// (ip_remote_multi_client_flow_memory.go): a generation while the flow table
// holds it, a race and its exits while it runs, a SYN retry while the flow
// keeps it, a probe while it runs, and a stats path or receive-ack destination
// while the stats window holds it, each released once on every path that ends
// it, and refused for its sender to retry when the ledger cannot fund it. The
// root cause, flow state no ledger counted, is the sdk's
// TestMemoryBoundIosNewFlowsBeforeTheWindowConnectsStayInTheLedgers and
// TestMemoryBoundIosHeldFlowsReleasedWhenTheWindowConnectsStayInTheLedgers.

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A fixture multi client whose flows' ledger funds generationCount
// generations and the race and first exit of one new flow, less than a
// generation, and leaves no fraction to races, so the flow table's cap is
// generationCount and a new flow below it finds its race's room.
func flowMemoryTestParent(ctx context.Context, generationCount int) (*RemoteUserNatMultiClient, *TransferMemoryBudget) {
	parent := flowTableCapTestParent(ctx, 0)
	budget := NewTransferMemoryBudget(ByteCount(generationCount)*parent.settings.FlowGenerationByteCount +
		parent.settings.FlowRaceByteCount + parent.settings.FlowRaceExitByteCount)
	parent.settings.FlowMemoryBudget = budget
	parent.settings.FlowRaceLedgerFraction = 0
	return parent, budget
}

// Each generation holds its charge while the flow table holds it: one the cap
// retires releases it for the new one, one the reaper retires releases it,
// and the multi client's close releases the rest.
func TestMultiClientFlowMemoryChargesEachGenerationWhileTheTableHoldsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const generationCount = 4
		parent, budget := flowMemoryTestParent(t.Context(), generationCount)
		// what the multi client's close reads beside the flow table
		parent.cancel = func() {}
		parent.config.Store(&multiClientConfig{})
		parent.blockActionCache = newBlockActionCache(time.Minute, 16)
		parent.blockActionIgnoreCache = newBlockActionIgnoreCache(time.Minute, 16)
		charge := parent.settings.FlowGenerationByteCount
		if got := parent.maxFlowCount(); got != generationCount {
			t.Fatalf("the flow table's cap is %d, want the %d generations the ledger funds", got, generationCount)
		}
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
		if used := budget.UsedByteCount(); used != generationCount*charge {
			t.Fatalf("%d generations hold %d bytes, want %d", generationCount, used, generationCount*charge)
		}
		open()
		if held, count := flowTableCapTestHeld(parent, first); held || count != generationCount {
			t.Fatalf("the cap kept the least recently active generation (held %t, %d generations)", held, count)
		}
		if used := budget.UsedByteCount(); used != generationCount*charge {
			t.Fatalf("a generation retired at the cap for a new one left %d bytes held, want %d", used, generationCount*charge)
		}
		if first.flowMemoryByteCount.Load() != 0 {
			t.Fatal("the retired generation still holds its charge")
		}
		flowTableCapTestTeardownCount(parent)

		time.Sleep(parent.settings.SequenceIdleTimeout + time.Second)
		retired, _, _ := parent.detachIdleFlows(time.Now())
		parent.finishRetiredFlows(retired)
		if len(retired) != generationCount || budget.UsedByteCount() != 0 {
			t.Fatalf("the reaper retired %d idle generations and left %d bytes held", len(retired), budget.UsedByteCount())
		}
		flowTableCapTestTeardownCount(parent)

		open()
		open()
		parent.Close()
		if used := budget.UsedByteCount(); used != 0 {
			t.Fatalf("the multi client's close left %d bytes held", used)
		}
	})
}

// Below the cap, when the ledger cannot fund a new flow, the table retires a
// generation cheap to lose for it, the least recently active first: here a
// held UDP flow no exit answered, as a startup's dead QUIC Initials hold the
// share. The retired flow's charge funds the new one.
func TestMultiClientFlowMemoryRetiresACheapFlowWhenTheLedgerIsShort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, budget := flowMemoryTestParent(t.Context(), 8)
		charge := parent.settings.FlowGenerationByteCount
		held, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolUdp, 44000), flowPin{})
		if held == nil {
			t.Fatal("the first flow was refused")
		}
		// the rest of the ledger is races'
		raced := budget.TotalByteCount() - charge
		if !budget.TryReserve(raced) {
			t.Fatal("reserve the races' bytes")
		}
		time.Sleep(time.Second)
		update, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolUdp, 44001), flowPin{})
		if update == nil {
			t.Fatal("a new flow was refused while a flow cheap to lose held the ledger")
		}
		if heldNow, count := flowTableCapTestHeld(parent, held); heldNow || !held.IsDone() || count != 1 {
			t.Fatalf("the held flow cheap to lose was not retired (held %t, %d generations)", heldNow, count)
		}
		if used := budget.UsedByteCount(); used != raced+charge {
			t.Fatalf("the ledger holds %d, want the races' %d and the new generation's %d", used, raced, charge)
		}
		if refused := parent.FlowMemoryRefusedCount(); refused != 0 {
			t.Fatalf("%d refusals counted, want none", refused)
		}
		budget.Release(raced)
	})
}

// Below the cap, a new flow the ledger can fund keeps every other flow, also
// when no room is left beside it for its race: the races wait for their room,
// and retiring a flow for them would bring it back as a new one, each turn
// leaving the retired flow's other state outside the ledger.
func TestMultiClientFlowMemoryKeepsCheapFlowsWhenTheNewGenerationFits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, budget := flowMemoryTestParent(t.Context(), 8)
		charge := parent.settings.FlowGenerationByteCount
		if parent.settings.FlowRaceByteCount <= 0 && parent.settings.FlowRaceExitByteCount <= 0 {
			t.Fatal("the flows charge no race")
		}
		held, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolUdp, 44000), flowPin{})
		if held == nil {
			t.Fatal("the first flow was refused")
		}
		// the ledger keeps room for one more generation and nothing beside it
		raced := budget.TotalByteCount() - 2*charge
		if !budget.TryReserve(raced) {
			t.Fatal("reserve the races' bytes")
		}
		time.Sleep(time.Second)
		update, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolUdp, 44001), flowPin{})
		if update == nil {
			t.Fatal("a new flow the ledger funds was refused")
		}
		if heldNow, count := flowTableCapTestHeld(parent, held); !heldNow || held.IsDone() || count != 2 {
			t.Fatalf("a flow was retired for a new one the ledger funds (first held %t, %d generations)", heldNow, count)
		}
		if used := budget.UsedByteCount(); used != raced+2*charge {
			t.Fatalf("the ledger holds %d, want the races' %d and two generations' %d", used, raced, 2*charge)
		}
		budget.Release(raced)
	})
}

// Below the cap a new flow the ledger cannot fund is refused, its packet
// dropped for its sender to retry, rather than end a live TCP connection
// (answered, active within MaxFlowCountTcpLiveTimeout): the shortfall is
// races' and the like, which end on their own.
func TestMultiClientFlowMemoryRefusesANewFlowRatherThanEndALiveConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, budget := flowMemoryTestParent(t.Context(), 8)
		charge := parent.settings.FlowGenerationByteCount
		livePath := flowReaperTestPath(4, IpProtocolTcp, 44000)
		live, _, _ := parent.sendUpdate(livePath, flowPin{})
		if live == nil {
			t.Fatal("the first flow was refused")
		}
		// the connection's answer, then the device's acknowledgement
		live.receivedInbound.Store(true)
		time.Sleep(time.Second)
		parent.sendUpdate(livePath, flowPin{})
		raced := budget.TotalByteCount() - charge
		if !budget.TryReserve(raced) {
			t.Fatal("reserve the races' bytes")
		}
		time.Sleep(time.Second)
		if update, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolUdp, 44001), flowPin{}); update != nil {
			t.Fatal("a flow the ledger cannot fund was opened over a live connection")
		}
		if heldNow, count := flowTableCapTestHeld(parent, live); !heldNow || live.IsDone() || count != 1 {
			t.Fatalf("a live connection was retired for a new flow (held %t, %d generations)", heldNow, count)
		}
		if refused := parent.FlowMemoryRefusedCount(); refused != 1 {
			t.Fatalf("%d refusals counted, want 1", refused)
		}
		budget.Release(raced)
		if update, _, _ := parent.sendUpdate(flowReaperTestPath(4, IpProtocolUdp, 44001), flowPin{}); update == nil {
			t.Fatal("the sender's retry was refused after the races' bytes were released")
		}
	})
}

// With a ledger the cap is the generations it funds once the races' room is
// left, lowered by MaxFlowCount and the tunnel nat's cap; without one it is
// MaxFlowCount's.
func TestMultiClientFlowTableCapFollowsTheFlowLedger(t *testing.T) {
	generation := DefaultMultiClientSettings().FlowGenerationByteCount
	cases := []struct {
		ledgerByteCount ByteCount
		raceFraction    float64
		maxFlowCount    int
		natMaxFlowCount int
		want            int
	}{
		{ledgerByteCount: 0, raceFraction: 0.25, maxFlowCount: 16 * 1024, natMaxFlowCount: 4 * 1024, want: 4 * 1024},
		// the iOS extension's 1.5 MiB share: 1,179,648 bytes for generations
		{ledgerByteCount: 1536 * 1024, raceFraction: 0.25, maxFlowCount: 16 * 1024, natMaxFlowCount: 4 * 1024, want: 1179648 / int(generation)},
		{ledgerByteCount: 1536 * 1024, raceFraction: 0, maxFlowCount: 16 * 1024, natMaxFlowCount: 4 * 1024, want: 1536 * 1024 / int(generation)},
		{ledgerByteCount: 1536 * 1024, raceFraction: 0.25, maxFlowCount: 100, natMaxFlowCount: 4 * 1024, want: 100},
		{ledgerByteCount: 1536 * 1024, raceFraction: 0.25, maxFlowCount: 0, natMaxFlowCount: 200, want: 200},
		{ledgerByteCount: 1536 * 1024, raceFraction: 0.25, maxFlowCount: 0, natMaxFlowCount: 0, want: 1179648 / int(generation)},
		{ledgerByteCount: 1, raceFraction: 0.25, maxFlowCount: 0, natMaxFlowCount: 0, want: 1},
	}
	for _, c := range cases {
		settings := DefaultMultiClientSettings()
		settings.MaxFlowCount = c.maxFlowCount
		settings.FlowRaceLedgerFraction = c.raceFraction
		if 0 < c.ledgerByteCount {
			settings.FlowMemoryBudget = NewTransferMemoryBudget(c.ledgerByteCount)
		}
		if 0 < c.natMaxFlowCount {
			settings.TunnelNat = NewTunnelNatWithMaxFlowCount(c.natMaxFlowCount)
		}
		multiClient := &RemoteUserNatMultiClient{settings: settings}
		if got := multiClient.FlowTableCap(); got != c.want {
			t.Errorf("a %d-byte ledger leaving %.2f to races, MaxFlowCount %d, a tunnel nat capped at %d: the cap is %d, want %d",
				c.ledgerByteCount, c.raceFraction, c.maxFlowCount, c.natMaxFlowCount, got, c.want)
		}
	}
}

// A race is charged its own state and one exit a candidate while it runs:
// the ledger funds the best candidates it can, the race sends to those alone,
// and the race's end releases every byte. One the ledger cannot fund at all
// is refused, and its packet is not sent.
func TestMultiClientFlowMemoryChargesARaceAndItsExitsWhileItRuns(t *testing.T) {
	cases := []struct {
		fundedExitCount int
		wantSent        int
	}{
		{fundedExitCount: 4, wantSent: 4},
		{fundedExitCount: 2, wantSent: 2},
		{fundedExitCount: 0, wantSent: 0},
		{fundedExitCount: -1, wantSent: 0},
	}
	for _, c := range cases {
		parent, update, closeParent := groupTestParent(t, DisableSecurityPolicy())
		raceCharge, exitCharge := parent.settings.FlowRaceByteCount, parent.settings.FlowRaceExitByteCount
		// -1: not even the race's own charge
		ledgerByteCount := raceCharge + ByteCount(max(0, c.fundedExitCount))*exitCharge
		if c.fundedExitCount < 0 {
			ledgerByteCount = raceCharge - 1
		}
		budget := NewTransferMemoryBudget(ledgerByteCount)
		parent.settings.FlowMemoryBudget = budget
		parent.settings.MultiRaceSetOnNoResponseTimeout = time.Hour

		tcpPath := udpTestPath(4)
		tcpPath.Protocol = IpProtocolTcp
		group := requireGroupTestPacketGroup(t, MessagePoolCopy(ipOosTcpPacketSequence(tcpPath, tcpFlagSyn, 1000, nil)))
		const candidateCount = 4
		sent := make(chan *multiClientChannel, candidateCount)
		heldByteCounts := make(chan ByteCount, candidateCount)
		candidates := make([]*multiClientChannel, candidateCount)
		for i := range candidates {
			client := groupTestStalledChannel(parent.settings.ProtocolVersion)
			client.ctx = parent.ctx
			client.settings = parent.settings
			client.sendGroupForTest = func(group *parsedPacketGroup, timeout time.Duration, ack bool) (bool, error) {
				heldByteCounts <- budget.UsedByteCount()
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
		close(heldByteCounts)
		sentTo := map[*multiClientChannel]bool{}
		for client := range sent {
			sentTo[client] = true
		}
		if len(sentTo) != c.wantSent {
			t.Errorf("a ledger funding %d exits: the packet went to %d candidates, want %d", c.fundedExitCount, len(sentTo), c.wantSent)
		}
		for i, client := range candidates {
			if sentTo[client] && c.wantSent <= i {
				t.Errorf("a ledger funding %d exits: the packet went to candidate %d, past the best %d", c.fundedExitCount, i, c.wantSent)
			}
		}
		wantHeld := raceCharge + ByteCount(c.wantSent)*exitCharge
		for held := range heldByteCounts {
			if held != wantHeld {
				t.Errorf("a ledger funding %d exits: the running race held %d bytes, want %d", c.fundedExitCount, held, wantHeld)
			}
		}
		if c.wantSent == 0 && parent.FlowMemoryRefusedCount() == 0 {
			t.Errorf("a ledger funding %d exits: the refused race was not counted", c.fundedExitCount)
		}
		update.Close()
		if used := budget.UsedByteCount(); used != 0 {
			t.Errorf("a ledger funding %d exits: the race's end left %d bytes held", c.fundedExitCount, used)
		}
		closeParent()
	}
}

// A window channel's stats window charges each path it holds and each
// receive-ack destination of its buckets until they leave the window, and
// counts without keying a path the ledger cannot fund. The channel's end
// releases the rest, and the window holds nothing new after it.
func TestMultiClientFlowMemoryChargesStatsPathsUntilTheyLeaveTheWindow(t *testing.T) {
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
		if used := budget.UsedByteCount(); used != 2*(pathCharge+useCharge) || heldPaths() != 2 {
			t.Fatalf("two paths: %d bytes held for %d paths, want %d for 2", used, heldPaths(), 2*(pathCharge+useCharge))
		}
		send(45002)
		if used := budget.UsedByteCount(); used != 2*(pathCharge+useCharge) || heldPaths() != 2 {
			t.Fatalf("a path the ledger cannot fund: %d bytes held for %d paths", used, heldPaths())
		}
		if channel.packetStats.untrackedPathSendCount != 1 {
			t.Fatalf("the unfunded path's send was not counted (%d)", channel.packetStats.untrackedPathSendCount)
		}

		// past the window, the first buckets and their paths leave it
		time.Sleep(settings.StatsWindowDuration + 2*settings.StatsWindowBucketDuration)
		send(45003)
		if used := budget.UsedByteCount(); used != pathCharge+useCharge || heldPaths() != 1 {
			t.Fatalf("after the window: %d bytes held for %d paths, want %d for 1", used, heldPaths(), pathCharge+useCharge)
		}

		channel.endWindowStatsMemory()
		if used := budget.UsedByteCount(); used != 0 {
			t.Fatalf("the channel's end left %d bytes held", used)
		}
		send(45004)
		if used := budget.UsedByteCount(); used != 0 {
			t.Fatalf("an ended channel charged %d bytes", used)
		}
		time.Sleep(settings.StatsWindowDuration + 2*settings.StatsWindowBucketDuration)
		send(45005)
		if used := budget.UsedByteCount(); used != 0 || budget.Stats().ReleasedByteCount != budget.Stats().ReservedByteCount {
			t.Fatalf("expiry after the channel's end released twice: %d held, %+v", used, budget.Stats())
		}
	})
}

// A probe is charged with its questions until it closes, and one the ledger
// cannot fund is not asked.
func TestMultiClientFlowMemoryChargesAProbeUntilItCloses(t *testing.T) {
	parent, client, _ := probeTestParent(t)
	names := []string{"first.example", "second.example", "third.example"}
	charge := parent.settings.FlowProbeByteCount + ByteCount(len(names))*parent.settings.FlowProbeQuestionByteCount
	budget := NewTransferMemoryBudget(charge)
	parent.settings.FlowMemoryBudget = budget
	probe, ok := parent.registerProbeFlow(client, probeResolverTarget(net.ParseIP("192.0.2.53"), names[0]), names...)
	if !ok {
		t.Fatal("the ledger refused a probe it funds")
	}
	if used := budget.UsedByteCount(); used != charge {
		t.Fatalf("the probe holds %d bytes, want %d", used, charge)
	}
	if _, ok := parent.registerProbeFlow(client, probeResolverTarget(net.ParseIP("192.0.2.54"), names[0]), names...); ok {
		t.Fatal("a probe the ledger cannot fund was asked")
	}
	parent.unregisterProbeFlows([]*probeFlow{probe})
	if used := budget.UsedByteCount(); used != 0 {
		t.Fatalf("the probe's close left %d bytes held", used)
	}
}

// A pure TCP control the flow keeps (its SYN retry, its readiness) is charged
// to the flows' ledger at its backing-class size until its credit is
// released; the ledger's refusal keeps no retry.
func TestMultiClientFlowMemoryChargesASynRetryUntilItsCreditIsReleased(t *testing.T) {
	parent, budget := flowMemoryTestParent(context.Background(), 1)
	source := &SendSequence{ctx: context.Background(), resendQueue: retainedControlTestSendQueue()}
	required := budget.TotalByteCount() - 1
	credit, ok := parent.reserveFlowControlMemory(source, required)
	if !ok || budget.UsedByteCount() != required {
		t.Fatalf("the SYN retry holds %d bytes (kept %t), want %d", budget.UsedByteCount(), ok, required)
	}
	if _, ok := parent.reserveFlowControlMemory(source, 2); ok {
		t.Fatal("a SYN retry the ledger cannot fund was kept")
	}
	credit.Release()
	credit.Release()
	if used := budget.UsedByteCount(); used != 0 {
		t.Fatalf("the released retry left %d bytes held", used)
	}
}

// An affinity transition's renewal is charged a generation before it is
// built: a renewal never admitted releases it when the transition finishes,
// and one the ledger cannot fund is not reserved, its incumbent untouched.
func TestMultiClientFlowMemoryChargesARenewalUntilItsTransitionEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, budget := flowMemoryTestParent(t.Context(), 2)
		charge := parent.settings.FlowGenerationByteCount
		path := flowReaperTestPath(4, IpProtocolTcp, 46000)
		incumbent, _, _ := parent.sendUpdate(path, flowPin{})
		if incumbent == nil {
			t.Fatal("the incumbent was refused")
		}
		transition := parent.reserveAffinityTransition(incumbent, path, flowPin{}, time.Now().Add(time.Minute))
		if transition == nil {
			t.Fatal("the ledger refused a renewal it funds")
		}
		if used := budget.UsedByteCount(); used != 2*charge {
			t.Fatalf("the incumbent and its renewal hold %d bytes, want %d", used, 2*charge)
		}
		transition.finish()
		if used := budget.UsedByteCount(); used != charge || incumbent.IsDone() {
			t.Fatalf("a renewal never admitted left %d bytes held (incumbent done %t), want %d", used, incumbent.IsDone(), charge)
		}

		if !budget.TryReserve(charge) {
			t.Fatal("fill the ledger")
		}
		if parent.reserveAffinityTransition(incumbent, path, flowPin{}, time.Now().Add(time.Minute)) != nil {
			t.Fatal("a renewal the ledger cannot fund was reserved")
		}
		if !incumbent.acquireAffinityDelivery() {
			t.Fatal("the refused renewal closed the incumbent's delivery")
		}
		incumbent.releaseAffinityDelivery()
		budget.Release(charge)
	})
}
