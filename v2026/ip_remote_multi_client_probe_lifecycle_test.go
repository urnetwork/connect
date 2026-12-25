package connect

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The marker occupies existing padding. The optional diagnostic cannot grow
// any original Pack, retained ACK record, event-ring entry, or option record.
func TestProviderProbeLifecycleMarkerHasNoLayoutOrAllocationCost(t *testing.T) {
	for _, record := range []struct {
		typeOf reflect.Type
		field  string
	}{
		{reflect.TypeFor[SendPack](), "lifecycleHealthProbe"},
		{reflect.TypeFor[sendPackLifecycleRecord](), "healthProbe"},
		{reflect.TypeFor[SendPackLifecycleObservation](), "HealthProbe"},
		{reflect.TypeFor[resolvedSendOptions](), "healthProbe"},
	} {
		fields := make([]reflect.StructField, 0, record.typeOf.NumField()-1)
		for i := range record.typeOf.NumField() {
			field := record.typeOf.Field(i)
			if field.Name != record.field {
				fields = append(fields, reflect.StructField{Name: fmt.Sprintf("Field%d", i), Type: field.Type})
			}
		}
		previousSize := reflect.StructOf(fields).Size()
		if size := record.typeOf.Size(); size != previousSize {
			t.Errorf("%s marker grew size from %d to %d", record.typeOf, previousSize, size)
		} else {
			t.Logf("%s bytes=%d unchanged", record.typeOf, size)
		}
	}
	client := &Client{ctx: context.Background(), settings: DefaultClientSettings()}
	if count := testing.AllocsPerRun(100, func() {
		opts := [2]any{sendPackHealthProbeOption{}, ForceStream()}
		resolved := client.resolveSendOptions(opts[:])
		if !resolved.healthProbe {
			panic("lost marker")
		}
	}); count != 0 {
		t.Fatalf("probe options allocated %g times", count)
	}
}

// The real health-probe sender uses the same IP message type as application
// traffic. Its original one-second queue deadline must retain that producer
// identity through all three lifecycle phases, including a pre-wire expiry.
// An ordinary packet on the same sequence must never inherit the marker.
func TestProviderProbeLifecycleKeepsExactProducerThroughQueueExpiry(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		destination := NewId()
		startSequence := make(chan struct{})
		observer, events := sendPackLifecycleTestObserver(destination)
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		settings.SendBufferSettings.SendPackLifecycleObserver = observer
		settings.SendBufferSettings.beforeRunSendSequenceForTest = func(id sendSequenceId) {
			if id.Destination == destination {
				select {
				case <-startSequence:
				case <-ctx.Done():
				}
			}
		}
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		route := make(Route, 4)
		defer func() {
			cancel()
			if err := client.CloseAndWait(context.Background()); err != nil {
				t.Errorf("client cleanup: %v", err)
			}
			drainFlightGateRoute(route)
		}()
		client.ContractManager().AddNoContractPeer(destination)
		client.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(destination)), []Route{route})
		channel := newPacketTransferTestChannel()
		channel.client = client
		channel.args = &multiClientChannelArgs{Destination: RequireMultiHopId(destination)}
		path := icmpTcpTestPath(4)
		probePacket := probeSynPacket(path, 17)
		if !channel.sendProbe(&parsedPacket{packet: probePacket, ipPath: path}, probeSendTimeout) {
			MessagePoolReturn(probePacket)
			t.Fatal("probe was not admitted")
		}
		synctest.Wait()
		time.Sleep(2 * probeSendTimeout)
		close(startSequence)
		synctest.Wait()
		if len(route) != 0 || client.ReceiveStats().SendPackDeadlineDropCount != 1 {
			t.Fatal("probe did not expire before its first wire write")
		}
		if len(events) != 3 {
			t.Fatalf("probe lifecycle phases=%d, want 3", len(events))
		}
		var token uint64
		for _, phase := range []SendPackLifecyclePhase{
			SendPackLifecyclePhaseStarted, SendPackLifecyclePhaseFirstRouteWrite, SendPackLifecyclePhaseTerminal,
		} {
			event := <-events
			if token == 0 {
				token = event.Token
			}
			if event.Phase != phase || event.Token != token || !event.HealthProbe ||
				!event.AckRequired || event.MessageType != protocol.MessageType_IpIpPacketToProvider {
				t.Fatalf("probe lost exact producer identity: %+v", event)
			}
			if phase != SendPackLifecyclePhaseStarted && !errors.Is(event.Err, errSendPackExpiredUnwritten) {
				t.Fatalf("probe expiry changed: %v", event.Err)
			}
		}
		if _, err := channel.WindowStats(); err != nil {
			t.Fatalf("probe failure changed provider judgment: %v", err)
		}

		packet := MessagePoolGet(1000)
		clear(packet)
		if !channel.SendWithAck(&parsedPacket{packet: packet, ipPath: path}, time.Second, true) {
			MessagePoolReturn(packet)
			t.Fatal("application send refused after probe expiry")
		}
		synctest.Wait()
		if len(route) != 1 {
			t.Fatalf("application writes=%d, want 1", len(route))
		}
		wire := <-route
		pack := decodeSendPackLifecycleWirePack(t, wire)
		MessagePoolReturn(wire)
		if pack.Nack || pack.SequenceNumber != 0 {
			t.Fatal("probe expiry changed reliable application sequencing")
		}
		acknowledgeSendPackLifecycleWirePack(t, client, destination, pack)
		synctest.Wait()
		if len(events) != 3 {
			t.Fatalf("application lifecycle phases=%d, want 3", len(events))
		}
		for range 3 {
			event := <-events
			if event.HealthProbe || event.Token == token || event.Err != nil {
				t.Fatalf("application inherited probe identity/failure: %+v", event)
			}
		}
	})
}

func TestProviderTcpProbeUsesOneBoundedTransferGroup(t *testing.T) {
	testProviderTcpProbeGroup(t, false)
}

func TestProviderTcpProbeGroupExpiresBeforeWireWrite(t *testing.T) {
	testProviderTcpProbeGroup(t, true)
}

func testProviderTcpProbeGroup(t *testing.T, expire bool) {
	t.Helper()
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		parent, channel, _ := probeTestParent(t)
		parent.ctx = ctx
		channel.ctx = ctx
		channel.stalled.Store(false)
		destinationId := NewId()
		channel.args.Destination = RequireMultiHopId(destinationId)
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		if !expire {
			settings.SendBufferSettings.SendPackLifecycleObserver = func(event SendPackLifecycleObservation) {
				if event.HealthProbe && event.Phase == SendPackLifecyclePhaseStarted {
					// Drain each admission before the producer can submit the next.
					synctest.Wait()
				}
			}
		}
		startSequence := make(chan struct{})
		if expire {
			settings.SendBufferSettings.beforeRunSendSequenceForTest = func(id sendSequenceId) {
				if id.Destination == destinationId {
					select {
					case <-startSequence:
					case <-ctx.Done():
					}
				}
			}
		}
		channel.client = NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		route := make(Route, 8)
		defer func() {
			cancel()
			if err := channel.client.CloseAndWait(context.Background()); err != nil {
				t.Errorf("client cleanup: %v", err)
			}
			drainFlightGateRoute(route)
		}()
		channel.client.ContractManager().AddNoContractPeer(destinationId)
		channel.client.RouteManager().UpdateTransport(&probeTestH1DataTransport{dataGatewayTransport: newDataGatewayTransport()}, []Route{route})

		const targetCount = 3
		targets := probeTestTargets(targetCount)
		if expire {
			result := make(chan probeResult, 1)
			go func() {
				result <- parent.probeExit(channel, targets, 3*probeSendTimeout, 0)
			}()
			synctest.Wait()
			time.Sleep(2 * probeSendTimeout)
			close(startSequence)
			synctest.Wait()
			if len(route) != 0 || channel.client.ReceiveStats().SendPackDeadlineDropCount == 0 {
				t.Fatal("expired qualification probes reached the carrier or were not counted as dropped")
			}
			cancel()
			<-result
			return
		}
		result := parent.probeExit(channel, targets, time.Millisecond, 0)
		probePacks := 0
		seenProbePackets := map[string]struct{}{}
		for len(route) != 0 {
			frameBytes := <-route
			pack := decodeSendPackLifecycleWirePack(t, frameBytes)
			hasNewProbe := false
			for _, frame := range pack.GetFrames() {
				if frame.GetMessageType() != protocol.MessageType_IpIpPacketToProvider {
					continue
				}
				packetBytes := frame.GetMessageBytes()
				path, err := ParseIpPath(packetBytes)
				if err != nil {
					t.Fatalf("decode qualification TCP frame: %v", err)
				}
				if !path.Syn {
					continue
				}
				// Retransmissions preserve the encoded SYN. Count its first Pack.
				packet := string(packetBytes)
				if _, seen := seenProbePackets[packet]; !seen {
					seenProbePackets[packet] = struct{}{}
					hasNewProbe = true
				}
			}
			MessagePoolReturn(frameBytes)
			if hasNewProbe {
				probePacks++
			}
		}
		if probePacks != 1 || len(seenProbePackets) != targetCount {
			t.Fatalf("qualification sent %d Transfer Packs for %d distinct probes, want one Pack with %d probes", probePacks, len(seenProbePackets), targetCount)
		}

		cancel()
		if result.Sent != targetCount || result.Answered != 0 {
			t.Fatalf("probe result reported %d/%d, want 0/%d answered", result.Answered, result.Sent, targetCount)
		}
	})
}

type probeTestH1DataTransport struct {
	*dataGatewayTransport
}

func (self *probeTestH1DataTransport) TransportType() TransportType { return TransportTypeH1 }

// A receive dispatch can answer multiple probes. Each reset retains its exact
// tuple and sequence, and the provider-bound resets share one admission.
func TestProviderProbeCourtesyResetsShareReceiveBatch(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		parent, channel, forwarded := probeTestParent(t)
		parent.ctx, channel.ctx = ctx, ctx
		channel.stalled.Store(false)
		destinationId := NewId()
		channel.args.Destination = RequireMultiHopId(destinationId)
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		admissions := 0
		settings.SendBufferSettings.SendPackLifecycleObserver = func(event SendPackLifecycleObservation) {
			if event.HealthProbe && event.Phase == SendPackLifecyclePhaseStarted {
				admissions++
			}
		}
		channel.client = NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		route := make(Route, 8)
		defer func() {
			cancel()
			if err := channel.client.CloseAndWait(context.Background()); err != nil {
				t.Errorf("client cleanup: %v", err)
			}
			drainFlightGateRoute(route)
		}()
		channel.client.ContractManager().AddNoContractPeer(destinationId)
		channel.client.RouteManager().UpdateTransport(&probeTestH1DataTransport{dataGatewayTransport: newDataGatewayTransport()}, []Route{route})
		parent.SetReceivePacketsCallback(func(TransferPath, protocol.ProvideMode, *IpPath, [][]byte) {
			t.Error("probe reply reached application batch")
		})

		const targetCount = 3
		probes := make([]*probeFlow, 0, targetCount)
		paths := make([]*IpPath, 0, targetCount)
		packets := make([][]byte, 0, targetCount)
		resetSequences := map[int]uint32{}
		for _, target := range probeTestTargets(targetCount) {
			probe, ok := parent.registerProbeFlow(channel, target)
			if !ok {
				t.Fatal("could not register probe")
			}
			probes = append(probes, probe)
			probe.sent.Store(true)
			path, packet := probeTestSynAck(t, probe.ipPath, probe.synSequence)
			paths, packets = append(paths, path), append(packets, packet)
			resetSequences[probe.ipPath.SourcePort] = probe.synSequence + 1
		}
		defer parent.unregisterProbeFlows(probes)
		parent.clientReceivePackets(channel, SourceId(destinationId), protocol.ProvideMode_Public, TransportTypeH1, paths, packets)
		synctest.Wait()
		if len(*forwarded) != 0 {
			t.Fatal("probe reply reached application")
		}
		for _, probe := range probes {
			if !probe.answered.Load() {
				t.Fatal("probe reply did not complete")
			}
		}
		if admissions != 1 {
			t.Fatalf("courtesy resets used %d admissions for %d replies, want one", admissions, targetCount)
		}
		for len(route) != 0 {
			wire := <-route
			pack := decodeSendPackLifecycleWirePack(t, wire)
			for _, frame := range pack.Frames {
				if frame.GetMessageType() != protocol.MessageType_IpIpPacketToProvider {
					continue
				}
				path, err := ParseIpPath(frame.GetMessageBytes())
				if err != nil {
					t.Fatal(err)
				}
				sequence, ok := resetSequences[path.SourcePort]
				if !ok || !path.Rst || path.Syn || path.SequenceNumber != sequence {
					t.Fatal("wrong or duplicate courtesy reset")
				}
				delete(resetSequences, path.SourcePort)
			}
			MessagePoolReturn(wire)
		}
		if len(resetSequences) != 0 {
			t.Fatalf("missing %d courtesy resets", len(resetSequences))
		}
	})
}
