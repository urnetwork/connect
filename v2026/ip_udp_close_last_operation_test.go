package connect

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A nat has finished closing only once each of its flows has. A flow with an
// operation still going on holds the close, and the close finishes with it.
func TestLocalUserNatCloseWaitsForItsFlowsLastOperation(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(16))
		socket := &lastDatagramConn{datagrams: make(chan []byte)}
		flows := make(chan *UdpSequence, 1)
		settings := DefaultLocalUserNatSettings()
		settings.Log = NewNoopLogger()
		settings.MemoryBudget = budget
		settings.UdpBufferSettings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return socket, nil
		}}
		settings.UdpBufferSettings.beforeSequenceSendForTest = func(flow *UdpSequence) { flows <- flow }
		nat := NewLocalUserNat(context.Background(), "last operation", settings)
		packet := MessagePoolCopy(ipOosUdpPacket(&IpPath{
			Version:         4,
			Protocol:        IpProtocolUdp,
			SourceIp:        net.IPv4(192, 0, 2, 10).To4(),
			SourcePort:      10000,
			DestinationIp:   net.IPv4(203, 0, 113, 1).To4(),
			DestinationPort: 443,
		}, []byte("open")))
		if !nat.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, packet, time.Second) {
			MessagePoolReturn(packet)
			t.Fatal("the nat refused the flow's datagram")
		}
		flow := <-flows
		if !flow.startRetirementOperation() {
			t.Fatal("the open flow took no operation")
		}

		nat.Close()
		// the flow's reader ends
		close(socket.datagrams)
		heldCtx, heldCancel := context.WithTimeout(context.Background(), time.Minute)
		defer heldCancel()
		if err := nat.CloseAndWait(heldCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the close beside a flow's operation returned %v", err)
		}

		flow.finishRetirementOperation()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := nat.CloseAndWait(ctx); err != nil {
			t.Fatalf("the nat did not finish closing after its flow's last operation: %v", err)
		}
		requireLastDatagramTestNatGaveAllBack(t, budget)
	})
}
