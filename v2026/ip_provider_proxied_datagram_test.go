// Datagrams at an exit that uses a proxy, whose connections aren't sockets of the system:
// what the other side of a call says comes back beside downloads.
package connect

import (
	"bytes"
	"encoding/binary"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A proxy's packet endpoint, as the owner of an exit supplies it.
type proxiedTestEndpoint struct {
	net.PacketConn
	remote    *net.UDPAddr
	datagrams chan []byte
	closed    chan struct{}
	closeOnce sync.Once
}

func (self *proxiedTestEndpoint) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case datagram := <-self.datagrams:
		return copy(b, datagram), self.remote, nil
	case <-self.closed:
		return 0, nil, net.ErrClosed
	}
}

func (self *proxiedTestEndpoint) WriteTo(b []byte, _ net.Addr) (int, error) {
	return len(b), nil
}

func (self *proxiedTestEndpoint) Close() error {
	self.closeOnce.Do(func() { close(self.closed) })
	return nil
}

func (self *proxiedTestEndpoint) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 2), Port: 5000}
}

func (self *proxiedTestEndpoint) SetDeadline(time.Time) error      { return nil }
func (self *proxiedTestEndpoint) SetReadDeadline(time.Time) error  { return nil }
func (self *proxiedTestEndpoint) SetWriteDeadline(time.Time) error { return nil }

// Opens a connection of datagrams through a proxy, whose reader waits then.
func (self *callBesideDownloadsFixture) newProxiedFlow(port int) (*callTestFlow, *proxiedTestEndpoint) {
	self.t.Helper()
	flow := self.newFlow(port)
	flow.sharedSocketLifecycle = false
	flow.providerReturnCapacity = &self.provider.localUserNat.providerReturnCapacity
	remote := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: callTestServerPort}
	endpoint := &proxiedTestEndpoint{remote: remote, datagrams: make(chan []byte, 8), closed: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		flow.runSocket(newConnectedPacketConn(endpoint, remote))
	}()
	self.t.Cleanup(func() {
		flow.Close()
		<-done
	})
	synctest.Wait()
	return flow, endpoint
}

// Root cause: an exit that uses a proxy took room for an answer before one had come.
func TestExitThatUsesAProxyTakesRoomForAnAnswerWhenItComes(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(1))
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.ResendQueueBudget = budget
		})
		synctest.Wait()
		before := budget.UsedByteCount()
		var endpoint *proxiedTestEndpoint
		f.call, endpoint = f.newProxiedFlow(callTestPort)
		if used := budget.UsedByteCount(); used != before {
			t.Errorf("the open connection holds %d bytes before anything has come", used-before)
		}
		endpoint.datagrams <- make([]byte, callTestPayloadByteCount)
		if packets := f.receiveCall(); len(packets) != 1 {
			t.Errorf("%d packets of the answer came, want 1", len(packets))
		}
	})
}

// Root cause: an exit that uses a proxy asked for room before it knew how much an answer
// needs. So beside downloads the answers of a call waited though there was room for them.
func TestCallThroughAProxyComesBackBesideDownloads(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const packetCount = 4
		budget := NewTransferMemoryBudget(mib(1))
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.ResendQueueBudget = budget
		})
		synctest.Wait()
		// the downloads leave room for one packet of the call
		room := providerUdpReadCredit(f.call.UdpSequence, callTestPayloadByteCount, false)
		downloads := budget.TotalByteCount() - budget.UsedByteCount() - room
		if !budget.TryReserve(downloads) {
			t.Fatal("premise: the downloads' part doesn't fit")
		}
		defer func() { budget.Release(downloads) }()

		var endpoint *proxiedTestEndpoint
		f.call, endpoint = f.newProxiedFlow(callTestPort)
		answers := func(numbers ...uint32) {
			for _, number := range numbers {
				payload := binary.BigEndian.AppendUint32(nil, number)
				endpoint.datagrams <- bytes.Repeat(payload, callTestPayloadByteCount/len(payload))
			}
			synctest.Wait()
		}
		come := func(numbers ...uint32) {
			t.Helper()
			for _, number := range numbers {
				f.awaitMessage()
				if packets := f.receiveCall(); len(packets) != 1 || packets[0].number != number {
					t.Fatalf("packets %v of the call came, want packet %d", packets, number)
				}
			}
		}
		answers(0)
		come(0)

		// With no room at all the exit reads one more, and the others wait where they
		// came in, as on a socket of the system.
		rest := budget.TotalByteCount() - budget.UsedByteCount()
		if !budget.TryReserve(rest) {
			t.Fatal("premise: the rest isn't free")
		}
		downloads += rest
		answers(1, 2, 3)
		if unread := len(endpoint.datagrams); unread != packetCount-2 || len(f.senderOut) != 0 {
			t.Errorf("%d answers are unread and %d messages left without room, want %d and none", unread, len(f.senderOut), packetCount-2)
		}
		budget.Release(rest)
		downloads -= rest
		come(1, 2, 3)
	})
}

// An answer that waits for room goes with its connection: nothing of it is sent, and the
// room that comes free later stays free for others.
func TestCallThroughAProxyEndsWhileItsAnswerWaitsForRoom(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(1))
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.ResendQueueBudget = budget
		})
		synctest.Wait()
		before := budget.UsedByteCount()
		flow, endpoint := f.newProxiedFlow(callTestPort)
		flow.receiveCallback = func(TransferPath, TransferKey, protocol.ProvideMode, receiveRecoveryMode, *IpPath, []byte) {
			t.Error("the answer went on without room")
		}
		downloads := budget.TotalByteCount() - before
		if !budget.TryReserve(downloads) {
			t.Fatal("premise: the downloads don't fill the memory")
		}
		endpoint.datagrams <- make([]byte, callTestPayloadByteCount)
		synctest.Wait()
		if len(endpoint.datagrams) != 0 || flow.returnReadCredit.Load() == nil {
			t.Error("premise: the answer doesn't wait for room")
		}
		flow.Close()
		synctest.Wait()
		// set once the connection's reader has ended
		if !flow.memoryClosed.Load() {
			t.Error("the wait went on after the connection had ended")
		}
		budget.Release(downloads)
		synctest.Wait()
		if used := budget.UsedByteCount(); used != before || len(f.senderOut) != 0 {
			t.Errorf("%d bytes are held and %d messages left after the connection had ended, want none", used-before, len(f.senderOut))
		}
	})
}
