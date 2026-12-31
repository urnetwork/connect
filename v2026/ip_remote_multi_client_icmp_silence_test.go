package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// Pings that nothing answers say nothing about their exit: many hosts answer
// none. An exit that carries only those, to several hosts and for longer than
// any silence is kept, is neither convicted nor unhealthy. The same silence
// toward datagrams convicts it, and beside one of those the pings excuse
// nothing.
func TestUnansweredPingsDoNotCountAgainstTheirExit(t *testing.T) {
	// the shared pools start their workers outside the bubble
	MessagePoolReturn(MessagePoolGet(1))
	for _, test := range []struct {
		name      string
		protocols []IpProtocol
		grouped   bool
		removed   bool
	}{
		{name: "pings", protocols: []IpProtocol{IpProtocolIcmp, IpProtocolIcmp, IpProtocolIcmp}},
		{name: "grouped pings", protocols: []IpProtocol{IpProtocolIcmp, IpProtocolIcmp, IpProtocolIcmp}, grouped: true},
		{name: "datagrams", protocols: []IpProtocol{IpProtocolUdp, IpProtocolUdp, IpProtocolUdp}, removed: true},
		{name: "grouped datagrams", protocols: []IpProtocol{IpProtocolUdp, IpProtocolUdp, IpProtocolUdp}, grouped: true, removed: true},
		{name: "pings beside datagrams", protocols: []IpProtocol{IpProtocolIcmp, IpProtocolUdp, IpProtocolUdp}, removed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				channel, _, _, closeChannel := newParkingHealthTestChannel(ctx, cancel)
				defer closeChannel()
				done, _ := startParkingHealthLoop(channel)
				channel.sendTransferForTest = func(ackCallback AckFunction) (bool, error) {
					ackCallback(nil)
					return true, nil
				}
				removed := func() bool {
					select {
					case <-done:
						return true
					default:
						return false
					}
				}
				for range 2 * channel.settings.StatsWindowKeepUnhealthyDuration / time.Second {
					if removed() {
						break
					}
					for i, protocol := range test.protocols {
						path := reraceUdpFlow(4, i, 45001+i)
						path.Protocol = protocol
						packet := parsedPacket{packet: make([]byte, 64), ipPath: path}
						var admitted bool
						var err error
						if test.grouped {
							admitted, err = channel.SendGroupDetailedWithAck(
								&parsedPacketGroup{ipPath: path, packets: []parsedPacket{packet}, byteCount: 64}, 0, true)
						} else {
							admitted, err = channel.SendDetailedWithAck(&packet, 0, true)
						}
						if !admitted || err != nil {
							t.Fatalf("send: admitted=%t err=%v", admitted, err)
						}
					}
					time.Sleep(time.Second)
					synctest.Wait()
				}
				if removed() != test.removed {
					t.Fatalf("removed=%t, want %t: %v", !test.removed, test.removed, healthParkTestEndErr(channel))
				}
				if test.removed {
					return
				}
				stats, err := channel.WindowStats()
				if err != nil {
					t.Fatal(err)
				}
				if stats.sendAckByteCount == 0 || stats.receiveAckByteCount != 0 || stats.windowDuration <= 0 {
					t.Fatalf("the window holds %d bytes sent and %d received over %s, want pings and no answer",
						stats.sendAckByteCount, stats.receiveAckByteCount, stats.windowDuration)
				}
				if !stats.healthy || 0 < stats.unhealthyDuration {
					t.Errorf("unanswered pings left the exit unhealthy for %s", stats.unhealthyDuration)
				}

				// one datagram without an answer weighs as it did
				path := reraceUdpFlow(4, 0, 46000)
				if admitted, err := channel.SendDetailedWithAck(&parsedPacket{packet: make([]byte, 64), ipPath: path}, 0, true); !admitted || err != nil {
					t.Fatalf("send: admitted=%t err=%v", admitted, err)
				}
				if stats, err := channel.WindowStats(); err != nil || stats.healthy {
					t.Errorf("a datagram beside the pings went unanswered: healthy=%t err=%v", stats.healthy, err)
				}
			})
		})
	}
}
