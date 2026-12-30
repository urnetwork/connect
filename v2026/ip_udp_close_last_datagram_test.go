package connect

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A flow's socket whose reads return when the test hands them a datagram. Its
// close does not end a read: a read can have its datagram before the socket
// closes and return only after.
type lastDatagramConn struct {
	datagrams chan []byte
}

func (self *lastDatagramConn) Read(buffer []byte) (int, error) {
	return copy(buffer, <-self.datagrams), nil
}

func (self *lastDatagramConn) Write(payload []byte) (int, error) { return len(payload), nil }
func (self *lastDatagramConn) Close() error                      { return nil }
func (self *lastDatagramConn) LocalAddr() net.Addr               { return &net.UDPAddr{} }
func (self *lastDatagramConn) RemoteAddr() net.Addr              { return &net.UDPAddr{} }
func (self *lastDatagramConn) SetDeadline(time.Time) error       { return nil }
func (self *lastDatagramConn) SetReadDeadline(time.Time) error   { return nil }
func (self *lastDatagramConn) SetWriteDeadline(time.Time) error  { return nil }

// A nat with a ledger and flowCount open udp flows, each with a reader of its
// own that waits in its first read. Its packets are small, so that a datagram
// of the size a read takes is several of them.
func newLastDatagramTestNat(t *testing.T, flowCount int, receive func()) (*LocalUserNat, *TransferMemoryBudget, []*lastDatagramConn) {
	t.Helper()
	opened := make(chan *lastDatagramConn, flowCount)
	budget := NewTransferMemoryBudget(mib(16))
	settings := DefaultLocalUserNatSettings()
	settings.Log = NewNoopLogger()
	settings.MemoryBudget = budget
	settings.UdpBufferSettings.Mtu = ipv4MinimumPathMtu
	settings.UdpBufferSettings.DialContextSettings = &DialContextSettings{DialContext: func(context.Context, string, string) (net.Conn, error) {
		socket := &lastDatagramConn{datagrams: make(chan []byte)}
		opened <- socket
		return socket, nil
	}}
	nat := NewLocalUserNat(context.Background(), "last datagrams", settings)
	nat.AddReceivePacketCallback(func(TransferPath, protocol.ProvideMode, *IpPath, []byte) { receive() })
	source := SourceId(NewId())
	sockets := []*lastDatagramConn{}
	for flow := range flowCount {
		packet := MessagePoolCopy(ipOosUdpPacket(&IpPath{
			Version:         4,
			Protocol:        IpProtocolUdp,
			SourceIp:        net.IPv4(192, 0, 2, 10).To4(),
			SourcePort:      10000 + flow,
			DestinationIp:   net.IPv4(203, 0, 113, 1).To4(),
			DestinationPort: 443,
		}, []byte("open")))
		if !nat.SendPacket(source, protocol.ProvideMode_Network, packet, time.Second) {
			MessagePoolReturn(packet)
			t.Fatalf("the nat refused flow %d's datagram", flow)
		}
		sockets = append(sockets, <-opened)
	}
	return nat, budget, sockets
}

func requireLastDatagramTestNatGaveAllBack(t *testing.T, budget *TransferMemoryBudget) {
	t.Helper()
	if stats := budget.Stats(); stats.UsedByteCount != 0 || stats.ReservedByteCount != stats.ReleasedByteCount {
		t.Errorf("the closed nat's claims did not balance: %+v", stats)
	}
}

// A nat finishes closing, with every packet released once and its whole claim
// given back, also when its flows read a last datagram as it closes. The
// workers that deliver the flows' packets empty their queues and end with the
// nat. A read that returns after that can still queue its packets, and its flow
// waits for them.
//
// The reads return once the workers have ended. Queueing a packet then has the
// free place in the queue and the ended flow and nat to choose from, and takes
// any of them, so each of the flows reads a datagram of several packets: that
// none of all of them is queued does not happen.
func TestLocalUserNatFinishesClosingAfterItsFlowsLastDatagrams(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		received := make(chan struct{})
		nat, budget, sockets := newLastDatagramTestNat(t, 16, func() { received <- struct{}{} })
		// each flow has a datagram delivered, so every worker runs, and waits
		// in its next read
		for _, socket := range sockets {
			socket.datagrams <- []byte("first")
			<-received
		}
		synctest.Wait()

		nat.Close()
		// the workers have ended
		synctest.Wait()
		last := make([]byte, nat.settings.UdpBufferSettings.ReadBufferByteCount)
		for _, socket := range sockets {
			socket.datagrams <- last
		}

		// the bubble's clock: it passes only once nothing can go on
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := nat.CloseAndWait(ctx); err != nil {
			t.Fatalf("the nat did not finish closing: %v", err)
		}
		requireLastDatagramTestNatGaveAllBack(t, budget)
	})
}

// A receiver that has not returned holds its packet, and the worker that called
// it, so the nat's close waits for it. The other workers have ended, and the
// packets the flows queue after that can no longer be delivered. Once the
// receiver returns, the close finishes, and each packet was released once.
func TestLocalUserNatClosingBesideABlockedReceiverReleasesEachPacketOnce(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		var receivedCount atomic.Int64
		release := make(chan struct{})
		nat, budget, sockets := newLastDatagramTestNat(t, 16, func() {
			if receivedCount.Add(1) == 1 {
				<-release
			}
		})
		for _, socket := range sockets {
			socket.datagrams <- []byte("first")
			synctest.Wait()
		}
		// the first flow's worker is held, with the packets of its other flows
		// behind it, and the others delivered theirs
		if received := receivedCount.Load(); received <= 1 || int64(len(sockets)) <= received {
			t.Fatalf("the receiver was called for %d of %d flows", received, len(sockets))
		}

		nat.Close()
		synctest.Wait()
		last := make([]byte, nat.settings.UdpBufferSettings.ReadBufferByteCount)
		for _, socket := range sockets {
			socket.datagrams <- last
		}

		blockedCtx, blockedCancel := context.WithTimeout(context.Background(), time.Minute)
		defer blockedCancel()
		if err := nat.CloseAndWait(blockedCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the close beside a receiver that holds a packet returned %v", err)
		}
		if stats := budget.Stats(); stats.UsedByteCount <= 0 {
			t.Errorf("the nat gave all its claims back beside a receiver that holds a packet: %+v", stats)
		}

		close(release)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := nat.CloseAndWait(ctx); err != nil {
			t.Fatalf("the nat did not finish closing after its receiver returned: %v", err)
		}
		requireLastDatagramTestNatGaveAllBack(t, budget)
	})
}
