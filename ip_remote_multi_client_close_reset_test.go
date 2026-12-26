package connect

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A multi client with no providers that holds two tcp flows and a udp flow the
// source has open, and the packets it delivers to the source.
func newCloseResetTestClient(t *testing.T) (multi *RemoteUserNatMultiClient, acks map[string]uint32, delivered *[][]byte) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultMultiClientSettings()
	settings.LocalDialContextSettings, _ = testRefusingLocalDialContextSettings()
	delivered = &[][]byte{}
	multi = NewRemoteUserNatMultiClient(ctx, &testingEmptyMultiClientGenerator{}, func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		*delivered = append(*delivered, append([]byte(nil), packet...))
	}, protocol.ProvideMode_Network, settings)
	t.Cleanup(func() {
		cancel()
		join, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := multi.CloseAndWait(join); err != nil {
			t.Errorf("the closed client did not finish: %v", err)
		}
	})

	acks = map[string]uint32{}
	paths := []*IpPath{
		{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IP{198, 51, 100, 1}, SourcePort: 41001, DestinationIp: net.IP{192, 0, 2, 10}, DestinationPort: 7000},
		{Version: 6, Protocol: IpProtocolTcp, SourceIp: net.ParseIP("2001:db8::1"), SourcePort: 41002, DestinationIp: net.ParseIP("2001:db8:1::10"), DestinationPort: 7000},
		{Version: 4, Protocol: IpProtocolUdp, SourceIp: net.IP{198, 51, 100, 1}, SourcePort: 41003, DestinationIp: net.IP{192, 0, 2, 10}, DestinationPort: 53},
	}
	for i, path := range paths {
		update, _, _ := multi.sendUpdate(path, flowPin{})
		if update == nil {
			t.Fatalf("flow %d was not admitted", i)
		}
		if path.Protocol != IpProtocolTcp {
			continue
		}
		ack := uint32(7000 + i)
		segment := *path
		segment.SequenceNumber, segment.AckSequenceNumber = 1000, ack
		update.resetSequence(&parsedPacket{ipPath: &segment})
		acks[path.Reverse().DestinationIp.String()] = ack
	}
	return multi, acks, delivered
}

// Closing with a reset tells the source of each open tcp flow, at the exact
// sequence it expects next, and closes the client; closing again tells it
// nothing more.
func TestMultiClientCloseWithTcpResetResetsEachOpenTcpFlow(t *testing.T) {
	multi, acks, delivered := newCloseResetTestClient(t)

	multi.CloseWithTcpReset()

	AssertEqual(t, len(*delivered), len(acks))
	for _, packet := range *delivered {
		path, err := ParseIpPath(packet)
		if err != nil {
			t.Fatalf("the source was handed a packet that does not parse: %v", err)
		}
		if path.Protocol != IpProtocolTcp || !path.Rst || path.SourcePort != 7000 {
			t.Errorf("the source was handed %s port %d rst=%v, want a tcp reset from port 7000", path.SourceIp, path.SourcePort, path.Rst)
		}
		ack, ok := acks[path.DestinationIp.String()]
		if !ok || path.SequenceNumber != ack {
			t.Errorf("the reset to %s carries sequence %d, want %d", path.DestinationIp, path.SequenceNumber, ack)
		}
		delete(acks, path.DestinationIp.String())
	}
	if multi.ctx.Err() == nil {
		t.Error("the client stayed open")
	}

	multi.CloseWithTcpReset()
	multi.Close()
	AssertEqual(t, len(*delivered), 2)
}

// A flow that another teardown marked as reset, whose reset never reached the
// source, is still told: the exit's removal leaves the reset to a worker that
// finds no callback once the close took it, and a full queue drops it.
func TestMultiClientCloseWithTcpResetTellsAFlowWhoseResetWasLost(t *testing.T) {
	multi, acks, delivered := newCloseResetTestClient(t)
	func() {
		multi.stateLock.Lock()
		defer multi.stateLock.Unlock()
		for _, update := range multi.ip4PathUpdates {
			update.sourceReset.Store(true)
		}
	}()

	multi.CloseWithTcpReset()

	AssertEqual(t, len(*delivered), 2)
	for _, packet := range *delivered {
		path, err := ParseIpPath(packet)
		if err != nil || !path.Rst || path.SequenceNumber != acks[path.DestinationIp.String()] {
			t.Errorf("the source was handed %+v, %v, want its flow's reset", path, err)
		}
	}
}

// A quarantine takes its tcp flows out of the path maps and leaves their resets
// to the removal worker. One still queued when the close comes, here behind a
// delivery the source holds up, goes out with the close.
func TestMultiClientCloseWithTcpResetDeliversAQuarantinesQueuedReset(t *testing.T) {
	multi, acks, _ := newCloseResetTestClient(t)
	heldPath := &IpPath{Version: 4, Protocol: IpProtocolTcp, SourceIp: net.IP{198, 51, 100, 1}, SourcePort: 41009, DestinationIp: net.IP{192, 0, 2, 10}, DestinationPort: 7000}
	heldPacket, ok := ipOosRstSequence(heldPath.Reverse(), 1)
	if !ok {
		t.Fatal("no packet to hold the worker with")
	}
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	var deliveredLock sync.Mutex
	delivered := map[string]uint32{}
	multi.SetReceivePacketCallback(func(_ TransferPath, _ protocol.ProvideMode, _ *IpPath, packet []byte) {
		path, err := ParseIpPath(packet)
		if err != nil {
			t.Errorf("the source was handed a packet that does not parse: %v", err)
			return
		}
		if path.DestinationPort == heldPath.SourcePort {
			close(entered)
			<-release
			return
		}
		deliveredLock.Lock()
		defer deliveredLock.Unlock()
		if !path.Rst {
			t.Errorf("the source was handed a packet to %s that is no reset", path.DestinationIp)
		}
		delivered[path.DestinationIp.String()] = path.SequenceNumber
	})
	multi.enqueueRemovalReceive(&receivePacket{ProvideMode: protocol.ProvideMode_Network, IpPath: heldPath, Packet: heldPacket})
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the removal worker took no packet")
	}

	retired := []retiredMultiClientFlow{}
	func() {
		multi.stateLock.Lock()
		defer multi.stateLock.Unlock()
		for path, update := range multi.ip4PathUpdates {
			if update.ipPath.Protocol != IpProtocolTcp {
				continue
			}
			multi.deleteIp4PathUpdateWithLock(path)
			delete(multi.flowUpdates, update)
			update.sourceReset.Store(true)
			update.cancel()
			retired = append(retired, retiredMultiClientFlow{update: update, shouldSignal: true})
		}
	}()
	AssertEqual(t, len(retired), 1)
	multi.finishQuarantinedTcpFlows(retired)

	multi.CloseWithTcpReset()

	deliveredLock.Lock()
	defer deliveredLock.Unlock()
	AssertEqual(t, delivered, acks)
}

// A plain close stays silent: another client may be carrying the flows on.
func TestMultiClientCloseDeliversNoReset(t *testing.T) {
	multi, _, delivered := newCloseResetTestClient(t)
	multi.Close()
	AssertEqual(t, len(*delivered), 0)
}
