// Memory bounds of the gVisor-facing queues of a tun (tun.go): the outbound
// link queue the device reads its packets from, capped at
// TunSettings.ChannelSize with a bounded wait for netstack writers, and a UDP
// endpoint's receive queue, capped at TunSettings.UdpReceiveBufferByteCount.
// Neither may hold more as the packets offered to it grow, and no writer may
// stay parked on a full queue past its wait.
package connect

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

// Rounds of 4, 16 and 64 times the channel size of concurrent netstack writes
// into an outbound queue nobody reads. The queue holds exactly its channel
// size; every writer past it returns after the bounded wait with its packet
// dropped and counted, so neither queued packets nor parked writers grow with
// the writes.
func TestMemoryBoundTunOutboundQueueCappedByChannelSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		const channelSize = 8
		waitTimeout := DefaultTunSettings().OutboundQueueWaitTimeout
		endpoint := newTunLinkEndpoint(ctx, channelSize, DefaultMtu, "", waitTimeout)
		defer endpoint.Close()

		for _, scale := range []int{4, 16, 64} {
			writeCount := scale * channelSize
			dropCountBefore := endpoint.dropCount.Load()
			results := make(chan tunLinkWriteResult, writeCount)
			for i := range writeCount {
				go func() {
					packet := newTunLinkTestPacket(byte(i))
					defer packet.DecRef()
					results <- writeTunLinkPacket(endpoint, packet)
				}()
			}
			synctest.Wait()
			if queued := endpoint.NumQueued(); channelSize < queued {
				t.Fatalf("x%d: %d packets queued, over the channel size %d", scale, queued, channelSize)
			}
			// the parked writers reach their bounded wait
			time.Sleep(waitTimeout)
			synctest.Wait()
			writtenCount := 0
			for range writeCount {
				select {
				case result := <-results:
					if result.err != nil {
						t.Fatalf("x%d: a write failed: %v", scale, result.err)
					}
					writtenCount += result.n
				default:
					t.Fatalf("x%d: a writer is still parked past its wait of %v", scale, waitTimeout)
				}
			}
			dropCount := endpoint.dropCount.Load() - dropCountBefore
			if queued := endpoint.NumQueued(); writtenCount != channelSize || queued != channelSize || dropCount != uint64(writeCount-channelSize) {
				t.Fatalf("x%d: %d written, %d queued and %d dropped of %d, want %d written and queued and the rest dropped", scale, writtenCount, queued, dropCount, writeCount, channelSize)
			}
			for {
				packet := endpoint.Endpoint.Read()
				if packet == nil {
					break
				}
				packet.DecRef()
			}
		}
	})
}

// Rounds of 256, 1,024 and 4,096 datagrams of 1,000 bytes injected toward a
// UDP socket of the tun that never reads. gVisor queues a datagram only while
// the queue is under TunSettings.UdpReceiveBufferByteCount, so the queue holds
// at most that plus one datagram, and the rest are dropped and counted,
// whatever the round. Injection delivers UDP synchronously, so the counters
// are final when the writes return.
func TestMemoryBoundTunUdpReceiveQueueCappedByBuffer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	settings := DefaultTunSettingsWithBufferSize(64)
	settings.Log = NewNoopLogger()
	settings.UdpReceiveBufferByteCount = 64 * 1024
	tun, err := CreateTun(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	var local netip.Addr
	for _, address := range tun.LocalAddresses() {
		if address.Is4() {
			local = address
		}
	}
	if !local.IsValid() {
		t.Fatal("the tun has no IPv4 address")
	}
	const port = 5000
	conn, err := tun.ListenUDP(&net.UDPAddr{IP: net.IP(local.AsSlice()), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	payload := make([]byte, 1000)
	udpStats := tun.Stats().UDP
	readBuffer := make([]byte, 2048)
	for _, datagramCount := range []int{256, 1024, 4096} {
		receivedBefore, droppedBefore := udpStats.PacketsReceived.Value(), udpStats.ReceiveBufferErrors.Value()
		for i := range datagramCount {
			packet := ipOosUdpPacket(&IpPath{
				Version:         4,
				Protocol:        IpProtocolUdp,
				SourceIp:        net.IPv4(198, 51, 100, 1).To4(),
				SourcePort:      10000 + i%50000,
				DestinationIp:   net.IP(local.AsSlice()),
				DestinationPort: port,
			}, payload)
			if _, err := tun.Write(packet); err != nil {
				t.Fatal(err)
			}
		}
		received := int(udpStats.PacketsReceived.Value() - receivedBefore)
		dropped := int(udpStats.ReceiveBufferErrors.Value() - droppedBefore)
		queued := received - dropped
		if received != datagramCount {
			t.Fatalf("%d datagrams: the endpoint received %d", datagramCount, received)
		}
		if settings.UdpReceiveBufferByteCount+len(payload) < queued*len(payload) {
			t.Fatalf("%d datagrams: %d queued (%d bytes), over the receive buffer %d and one datagram", datagramCount, queued, queued*len(payload), settings.UdpReceiveBufferByteCount)
		}
		t.Logf("%d datagrams: %d queued (%d bytes), %d dropped", datagramCount, queued, queued*len(payload), dropped)

		// the queue held exactly what the counters say; a deadline only
		// guards against a hang
		conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		for i := range queued {
			if n, _, err := conn.ReadFrom(readBuffer); err != nil || n != len(payload) {
				t.Fatalf("%d datagrams: read %d of %d queued: %d, %v", datagramCount, i, queued, n, err)
			}
		}
	}
}
