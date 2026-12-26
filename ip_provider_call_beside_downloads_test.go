// A call at an exit beside large downloads of the same device: what the other side
// says waits for a turn behind each of them at most.
package connect

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

const (
	callTestPort             = 43000
	callTestPayloadByteCount = 100
)

// An exit's datagram sender and one flow of it, on the carrier and the send sequence
// of the downloads.
type callBesideDownloadsFixture struct {
	*connectionTurnsFixture
	flow *UdpSequence
	// the packets that the call's server sent, and those that the exit read
	sent, read uint32
}

func newCallBesideDownloadsFixture(t *testing.T, configure func(*SendBufferSettings)) *callBesideDownloadsFixture {
	t.Helper()
	self := &callBesideDownloadsFixture{connectionTurnsFixture: newConnectionTurnsFixture(t, configure)}
	ctx, cancel := context.WithCancel(self.ctx)
	settings := DefaultRemoteUserNatProviderSettings()
	settings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
	provider := &RemoteUserNatProvider{
		ctx: ctx, cancel: cancel, client: self.sender, settings: settings,
		memoryOperations:    newLifecycleAdmission(),
		localUserNat:        &LocalUserNat{ctx: ctx},
		securityPolicy:      DisableSecurityPolicyWithStats(ctx, DefaultSecurityPolicyStatsCollector()),
		packetStatsCounters: &packetStatsCounters{},
		sourceProvideMode:   map[Id]protocol.ProvideMode{},
	}
	provider.datagramSender = newProviderDatagramSender(provider)
	t.Cleanup(func() {
		cancel()
		<-provider.datagramSender.done
		provider.memoryOperations.close()
		<-provider.memoryOperations.Done()
	})
	udpSettings := DefaultUdpBufferSettings()
	udpSettings.Log = NewNoopLogger()
	self.flow = NewUdpSequence(ctx, nil, SourceId(self.receiver.ClientId()), protocol.ProvideMode_Network, 4,
		net.IPv4(192, 0, 2, 1).To4(), 42000, net.IPv4(203, 0, 113, 7).To4(), callTestPort, udpSettings)
	if self.flow == nil {
		t.Fatal("the call's flow was not admitted")
	}
	self.flow.sharedSocketLifecycle = true
	self.flow.prepareReturnReadCallback = provider.datagramSender.prepareUdp
	t.Cleanup(self.flow.Close)
	return self
}

// The line takes no more, as beside large downloads. A datagram that finds room there
// is written at once and never waits in the send queue.
func (self *callBesideDownloadsFixture) fillLine() {
	for range cap(self.senderOut) {
		self.senderOut <- MessagePoolGet(1)
	}
}

// The line carries what filled it, so that all that follows is the sender's.
func (self *callBesideDownloadsFixture) emptyLine() {
	for range cap(self.senderOut) {
		MessagePoolReturn(<-self.senderOut)
		time.Sleep(time.Millisecond)
	}
}

// The call's server sends packets, which wait in the flow's socket. The flow's reader
// takes each as soon as it may.
func (self *callBesideDownloadsFixture) callSends(packetCount int) {
	self.t.Helper()
	first := self.sent
	self.sent += uint32(packetCount)
	go func() {
		for number := first; number < first+uint32(packetCount); number += 1 {
			payload := make([]byte, callTestPayloadByteCount)
			binary.BigEndian.PutUint32(payload, number)
			lease, err := self.flow.awaitReturnRead(nil, payload)
			if err != nil {
				return
			}
			packets, err := self.flow.DataPackets(payload, len(payload), self.flow.udpBufferSettings.Mtu)
			if err != nil {
				lease.abort()
				self.t.Error(err)
				return
			}
			self.read += 1
			lease.commit(packets)
		}
	}()
	synctest.Wait()
}

// Takes one message off the wire, hands it to the receiver, and returns the numbers
// of the call's packets in it.
func (self *callBesideDownloadsFixture) receiveCall() (numbers []uint32) {
	self.t.Helper()
	wire := self.take(self.senderOut)
	if wire.pack == nil {
		self.t.Fatal("the sender wrote something else than a Pack")
	}
	for _, frame := range wire.pack.Frames {
		message, err := FromFrame(frame)
		if err != nil {
			self.t.Fatal(err)
		}
		path, payload, err := ParseIpPathWithPayload(message.(*protocol.IpPacketFromProvider).GetIpPacket().GetPacketBytes())
		if err != nil {
			self.t.Fatal(err)
		}
		if path.Protocol == IpProtocolUdp {
			numbers = append(numbers, binary.BigEndian.Uint32(payload))
		}
	}
	self.forward(wire, self.receiverIn)
	return numbers
}

// Root cause: a call's packet that found no place in the send queue was offered again
// after a while, and did not wait in line as the downloads' data does. So beside
// downloads whose data always waited, each place that came free was theirs.
func TestCallGetsAPlaceBesideDownloadsThatWaitForOne(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const placeCount, downloadCount = 4, 6
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.SequenceBufferSize = placeCount
		})
		f.fillLine()
		// each download has its next packet ready as soon as one is taken
		ctx, cancel := context.WithCancel(f.ctx)
		defer cancel()
		for download := range downloadCount {
			go func() {
				for sequence := uint32(0); ; sequence += 1000 {
					path := f.path(41000 + download)
					frame, err := ipPacketFromProviderFrame(MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagAck, sequence, make([]byte, 1000))), 2)
					if err != nil {
						t.Error(err)
						return
					}
					if admitted, _ := f.sender.SendWithTimeoutDetailed(frame, f.receiver.ClientId(), nil, time.Hour, Ctx(ctx), scheduleIpFlow(path)); !admitted {
						MessagePoolReturn(frame.MessageBytes)
						return
					}
				}
			}()
			synctest.Wait()
		}
		admission := f.sequence().packAdmission
		if admission.count != placeCount || len(admission.waiters) == 0 {
			t.Fatalf("premise: %d of %d places taken, %d wait", admission.count, placeCount, len(admission.waiters))
		}
		waiting := len(admission.waiters)
		f.callSends(1)

		f.emptyLine()
		messages := 0
		for ; len(f.receiveCall()) == 0; messages += 1 {
			if placeCount+waiting < messages {
				t.Errorf("the call's packet has not left after %d messages, want at most %d", messages, placeCount+waiting)
				break
			}
			time.Sleep(time.Millisecond)
		}
	})
}
