package connect

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// One bounded nat with a loopback UDP server: whole and fragmented datagrams go
// through the nat to the server.
type natFragmentTestNat struct {
	nat       *LocalUserNat
	source    TransferPath
	path      *IpPath
	server    *net.UDPConn
	processed chan struct{}
}

func newNatFragmentTestNat(t *testing.T, ipVersion int, budget *TransferMemoryBudget) *natFragmentTestNat {
	t.Helper()
	server, err := net.ListenUDP(testUdpNetwork(ipVersion), testLoopbackUdpAddr(ipVersion))
	if err != nil {
		t.Fatal(err)
	}
	settings := DefaultProviderLocalUserNatSettingsWithMemoryTarget(mib(4))
	settings.Log = NewNoopLogger()
	settings.MemoryBudget = budget
	// a flow with its own reader makes its whole claim as it opens
	settings.UdpBufferSettings.SocketReadShardCount = 0
	settings.UdpBufferSettings.SharedSocketLifecycle = false
	nat, err := TryNewLocalUserNat(t.Context(), "fragments", settings)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	fixture := &natFragmentTestNat{
		nat: nat, source: SourceId(NewId()), path: udpTestPath(ipVersion), server: server, processed: make(chan struct{}, 256),
	}
	address := server.LocalAddr().(*net.UDPAddr)
	fixture.path.DestinationIp, fixture.path.DestinationPort = address.IP, address.Port
	nat.afterSendPacketForTest = func() { fixture.processed <- struct{}{} }
	t.Cleanup(func() {
		nat.CloseAndWait(context.Background())
		server.Close()
	})
	return fixture
}

// The datagram as one packet, or at a tunnel's mtu as its fragments.
func (self *natFragmentTestNat) packets(t *testing.T, payload []byte, mtu int) [][]byte {
	t.Helper()
	packet := MessagePoolCopy(ipOosUdpPacket(self.path, payload))
	if len(packet) <= mtu {
		return [][]byte{packet}
	}
	fragment := fragmentIpv4Packet
	if self.path.Version == 6 {
		fragment = fragmentIpv6Packet
	}
	fragments, err := fragment(packet, mtu)
	if err != nil {
		t.Fatal(err)
	}
	return fragments
}

// Sends each packet alone and waits until the nat is done with it.
func (self *natFragmentTestNat) send(t *testing.T, packets ...[]byte) {
	t.Helper()
	for i, packet := range packets {
		if !self.nat.SendPacket(self.source, protocol.ProvideMode_Network, packet, 0) {
			MessagePoolReturn(packet)
			t.Fatalf("IPv%d: the nat refused packet %d", self.path.Version, i)
		}
		<-self.processed
	}
}

func (self *natFragmentTestNat) requireReceived(t *testing.T, byteCount int) {
	t.Helper()
	buffer := make([]byte, 4096)
	self.server.SetReadDeadline(time.Now().Add(10 * time.Second))
	n, _, err := self.server.ReadFromUDP(buffer)
	if err != nil || n != byteCount {
		t.Fatalf("IPv%d: the server read %d bytes (%v), want the datagram's %d", self.path.Version, n, err, byteCount)
	}
}

// A device whose transfer root is cut to 3.6 MiB, with its two nats: a
// datagram larger than the tunnel's packets has gone through each, and both are
// quiet again. The data the device receives gets all of the root but the nats'
// 96 KiB each and their two open flows. Before, each nat kept 144 KiB more for
// fragments for its whole life, held or not, so 288 KiB of the root stood
// unused while received data was refused.
func TestNatsLeaveReceivedDataTheRoomTheirFragmentsDoNotHold(t *testing.T) {
	assertMessagePoolOwnership(t)
	const rootByteCount = ByteCount(3757397)
	// and a sent datagram whose charge its flow has yet to give back
	const natByteCount = ByteCount(96*1024 + 4*1024)
	const messageByteCount = ByteCount(1024)
	root := NewTransferMemoryBudget(rootByteCount)
	natBudget := NewTransferMemoryBudgetWithParent(mib(2), root)
	want := rootByteCount
	for _, ipVersion := range []int{4, 6} {
		fixture := newNatFragmentTestNat(t, ipVersion, natBudget)
		payload := make([]byte, 1400)
		fragments := fixture.packets(t, payload, DefaultTunnelMtu)
		if len(fragments) < 2 {
			t.Fatal("the datagram fits one packet")
		}
		fixture.send(t, fragments...)
		fixture.requireReceived(t, len(payload))
		want -= natByteCount + natUdpFallbackFlowMemoryByteCount(fixture.nat.settings.UdpBufferSettings)
	}
	received := NewTransferMemoryBudgetWithParent(rootByteCount, root)
	receivedByteCount := ByteCount(0)
	for received.TryReserve(messageByteCount) {
		receivedByteCount += messageByteCount
	}
	defer received.Release(receivedByteCount)
	if receivedByteCount < want-messageByteCount {
		t.Fatalf("received data gets %d bytes of the root's %d, want %d: the two quiet nats and their flows hold %d",
			receivedByteCount, rootByteCount, want, natBudget.UsedByteCount())
	}
}

// A large datagram arrives on a phone short of memory, as before.
func TestNatPassesALargeDatagramOnAPhoneShortOfMemory(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, ipVersion := range []int{4, 6} {
		root := NewTransferMemoryBudget(mib(4))
		natBudget := NewTransferMemoryBudgetWithParent(mib(2), root)
		fixture := newNatFragmentTestNat(t, ipVersion, natBudget)
		received := NewTransferMemoryBudgetWithParent(mib(4), root)
		leaveByteCount, filledByteCount, freeByteCount := ByteCount(0), ByteCount(0), ByteCount(0)
		full := false
		fixture.nat.beforeSendPacketForTest = func(*SendPacket) {
			if full {
				// the nat's queue has admitted the packet; received data takes
				// the rest
				filledByteCount = root.Available() - leaveByteCount
				if !received.TryReserve(filledByteCount) {
					panic("could not fill the root")
				}
				freeByteCount = root.Available()
			}
		}
		fixture.nat.afterSendPacketForTest = func() {
			if full {
				received.Release(filledByteCount)
			}
			fixture.processed <- struct{}{}
		}
		small, large := make([]byte, 100), make([]byte, 3300)
		fixture.send(t, fixture.packets(t, small, DefaultTunnelMtu)...)
		fixture.requireReceived(t, len(small))
		// the server may read a datagram before its flow has given back its
		// charge, and a flow with one on its way leaves room for an answer
		waitNatProviderMemoryUsed(t, natBudget, natMemoryFixedBytes+natUdpFallbackFlowMemoryByteCount(fixture.nat.settings.UdpBufferSettings))

		full = true
		fragments := fixture.packets(t, large, DefaultTunnelMtu)
		if len(fragments) != 3 {
			t.Fatalf("IPv%d: the datagram comes in %d fragments, want 3", ipVersion, len(fragments))
		}
		for i, fragment := range fragments {
			if i == len(fragments)-1 {
				leaveByteCount = natPacketMemoryByteCount(nil) + retainedMessageCapacity(ByteCount(len(large)+Ipv6HeaderSize+UdpHeaderSize))
			}
			fixture.send(t, fragment)
			if freeByteCount != leaveByteCount {
				t.Fatalf("IPv%d: %d bytes of the root were free at fragment %d, want %d", ipVersion, freeByteCount, i, leaveByteCount)
			}
		}
		fixture.requireReceived(t, len(large))
	}
}
