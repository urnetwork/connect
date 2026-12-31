// A call at an exit beside large downloads of the same device: what the other side
// says waits for a turn behind each of them at most.
package connect

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const (
	callTestPort             = 42000
	callTestServerPort       = 43000
	callTestPayloadByteCount = 100
)

// A connection of datagrams at an exit, those that its server sent, those that the
// exit read, and the packets it made of them.
type callTestFlow struct {
	*UdpSequence
	sent, read  uint32
	packetCount int
}

// One packet of a datagram, and its place in it.
type callTestPacket struct {
	number uint32
	offset int
}

// An exit's datagram sender and a call at it, on the carrier and the send sequence of
// the downloads.
type callBesideDownloadsFixture struct {
	*connectionTurnsFixture
	provider *RemoteUserNatProvider
	call     *callTestFlow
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
	self.provider = provider
	self.call = self.newFlow(callTestPort)
	return self
}

func (self *callBesideDownloadsFixture) newFlow(port int) *callTestFlow {
	self.t.Helper()
	settings := DefaultUdpBufferSettings()
	settings.Log = NewNoopLogger()
	flow := NewUdpSequence(self.provider.ctx, nil, SourceId(self.receiver.ClientId()), protocol.ProvideMode_Network, 4,
		net.IPv4(192, 0, 2, 1).To4(), uint16(port), net.IPv4(203, 0, 113, 7).To4(), callTestServerPort, settings)
	if flow == nil {
		self.t.Fatalf("the flow of port %d was not admitted", port)
	}
	flow.sharedSocketLifecycle = true
	flow.prepareReturnReadCallback = self.provider.datagramSender.prepareUdp
	self.t.Cleanup(flow.Close)
	return &callTestFlow{UdpSequence: flow}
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

// The flow's server sends packets, which wait in the flow's socket. The flow's reader
// takes each as soon as it may.
func (self *callBesideDownloadsFixture) sends(flow *callTestFlow, packetCount int) {
	self.t.Helper()
	self.sendsDatagrams(flow, slices.Repeat([]int{callTestPayloadByteCount}, packetCount)...)
}

func (self *callBesideDownloadsFixture) sendsDatagrams(flow *callTestFlow, payloadByteCounts ...int) {
	self.t.Helper()
	first := flow.sent
	flow.sent += uint32(len(payloadByteCounts))
	go func() {
		for index, payloadByteCount := range payloadByteCounts {
			// each fragment of it ends with its number
			payload := binary.BigEndian.AppendUint32(nil, first+uint32(index))
			payload = bytes.Repeat(payload, payloadByteCount/len(payload))
			lease, err := flow.awaitReturnCredit(len(payload))
			if err != nil {
				return
			}
			packets, err := flow.DataPackets(payload, len(payload), flow.udpBufferSettings.Mtu)
			if err != nil {
				lease.abort()
				self.t.Error(err)
				return
			}
			flow.read += 1
			flow.packetCount += len(packets)
			lease.commit(packets)
		}
	}()
	synctest.Wait()
}

// Takes one message off the wire, hands it to the receiver, and returns the call's
// packets in it. The other flows send no fragments.
func (self *callBesideDownloadsFixture) receiveCall() (packets []callTestPacket) {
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
		packet := message.(*protocol.IpPacketFromProvider).GetIpPacket().GetPacketBytes()
		if ipProtocolNumber(packet[9]) != ipProtocolNumberUdp {
			continue
		}
		offset := 8 * int(binary.BigEndian.Uint16(packet[6:8])&0x1fff)
		if offset != 0 || binary.BigEndian.Uint16(packet[22:24]) == callTestPort {
			packets = append(packets, callTestPacket{number: binary.BigEndian.Uint32(packet[len(packet)-4:]), offset: offset})
		}
	}
	self.forward(wire, self.receiverIn)
	return packets
}

// Takes messages until all packets of the call have come, checks that they kept their
// order, and returns how many messages came before the last one with any.
func (self *callBesideDownloadsFixture) messagesBeforeCall(mostMessages int) int {
	self.t.Helper()
	came, last := 0, callTestPacket{offset: -1}
	for messages := range mostMessages {
		self.awaitMessage()
		for _, packet := range self.receiveCall() {
			next := packet.number == last.number && last.offset < packet.offset ||
				packet.number == last.number+1 && packet.offset == 0
			if !next {
				self.t.Fatalf("packet %v of the call came after packet %v", packet, last)
			}
			came, last = came+1, packet
		}
		synctest.Wait()
		if last.number+1 == self.call.sent && came == self.call.packetCount {
			return messages
		}
	}
	self.t.Fatalf("%d packets of the call left within %d messages; the exit read %d of %d datagrams in %d packets",
		came, mostMessages, self.call.read, self.call.sent, self.call.packetCount)
	return 0
}

// Acknowledges what has come when nothing else is on the line.
func (self *callBesideDownloadsFixture) awaitMessage() {
	self.t.Helper()
	if synctest.Wait(); len(self.senderOut) == 0 {
		self.acknowledge()
		// a packet that was refused is offered again after a while
		for range 100 {
			if synctest.Wait(); len(self.senderOut) != 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		self.t.Fatal("nothing more leaves")
	}
}

// Downloads that have their next packet ready as soon as one is taken, until the
// test's end. Returns how many of them wait for a place then.
func (self *callBesideDownloadsFixture) downloadsThatWait(downloadCount int) int {
	self.t.Helper()
	ctx, cancel := context.WithCancel(self.ctx)
	self.t.Cleanup(cancel)
	for download := range downloadCount {
		go func() {
			for sequence := uint32(0); ; sequence += 1000 {
				path := self.path(41000 + download)
				frame, err := ipPacketFromProviderFrame(MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagAck, sequence, make([]byte, 1000))), 2)
				if err != nil {
					self.t.Error(err)
					return
				}
				if admitted, _ := self.sender.SendWithTimeoutDetailed(frame, self.receiver.ClientId(), nil, time.Hour, Ctx(ctx), scheduleIpFlow(path)); !admitted {
					MessagePoolReturn(frame.MessageBytes)
					return
				}
			}
		}()
		synctest.Wait()
	}
	admission := self.sequence().packAdmission
	if admission.count != admission.capacity || len(admission.waiters) == 0 {
		self.t.Fatalf("premise: %d of %d places taken, %d wait", admission.count, admission.capacity, len(admission.waiters))
	}
	return len(admission.waiters)
}

// Root cause: an exit read the next packet of a call only when the one before had
// left. So each of the call's turns had one, however many its server had sent
// meanwhile, and beside large downloads they came later and later.
func TestCallKeepsItsPlaceBesideDownloads(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const downloadCount, groupCount, packetCount = 4, 8, 8
		f := newCallBesideDownloadsFixture(t, nil)
		f.loop.stop(t, func() bool { return true }, func() {
			f.offerGroup(41000, packetCount)
		}, func() {
			f.fillLine()
			for index := 1; index < groupCount*downloadCount; index += 1 {
				f.offerGroup(41000+index%downloadCount, packetCount)
			}
			f.sends(f.call, packetCount)
		})
		f.emptyLine()
		// one message of each download
		if before := f.messagesBeforeCall(1000); downloadCount < before {
			t.Errorf("the last of %d packets of the call left after %d messages, want at most %d",
				packetCount, before, downloadCount)
		}
	})
}

// A packet that finds room on the line waits all the same while an earlier one of the
// call is in the send queue.
func TestCallKeepsItsOrderWhenTheLineHasRoomAgain(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newCallBesideDownloadsFixture(t, nil)
		f.loop.stop(t, func() bool { return true }, func() {
			f.offerGroup(41000, 8)
		}, func() {
			f.fillLine()
			f.sends(f.call, 2)
			if f.call.read != 2 {
				t.Errorf("premise: %d of the call's first 2 packets wait in the send queue", f.call.read)
			}
			f.emptyLine()
			f.sends(f.call, 2)
		})
		f.messagesBeforeCall(100)
	})
}

// Root cause: a call's packet that found no place in the send queue was offered again
// after a while, and did not wait in line as the downloads' data does. So beside
// downloads whose data always waited, each place that came free was theirs. And with
// a place for each packet the call waited in line again for every one of them.
func TestCallGetsAPlaceBesideDownloadsThatWaitForOne(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const placeCount, downloadCount, packetCount = 4, 10, 8
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.SequenceBufferSize = placeCount
		})
		f.fillLine()
		f.downloadsThatWait(downloadCount)
		f.sends(f.call, packetCount)

		f.emptyLine()
		// the first two places that come free, and what already waits then
		if before := f.messagesBeforeCall(1000); 2+placeCount < before {
			t.Errorf("the last of %d packets of the call left after %d messages, want at most %d", packetCount, before, 2+placeCount)
		}
	})
}

// Root cause: a message that is about to be written was refused as a whole when one of
// the connections in it had just ended. The exit offered the call's packets in it
// again, behind the later ones that already waited.
func TestCallKeepsItsOrderWhenAnotherConnectionEnds(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		beforeWrite := func() {}
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.beforeGroupRetainForTest = func() { beforeWrite() }
		})
		other, ended := f.newFlow(42001), f.newFlow(42002)
		f.loop.stop(t, func() bool { return true }, func() {
			f.offerGroup(41000, 8)
		}, func() {
			f.fillLine()
			f.sends(other, 1)
			f.sends(ended, 1)
			// more than the message has room for
			f.sendsDatagrams(f.call, slices.Repeat([]int{1000}, 8)...)
			if other.read+ended.read+f.call.read != 10 {
				t.Errorf("premise: %d packets wait in the send queue, want 10", other.read+ended.read+f.call.read)
			}
			messages := 0
			beforeWrite = func() {
				// the first is the download's
				if messages += 1; messages == 2 {
					ended.Close()
					// the exit notices it
					time.Sleep(20 * time.Millisecond)
				}
			}
		})
		f.emptyLine()
		f.messagesBeforeCall(100)
	})
}

// A call that ends while it waits for a place in the send queue leaves the place that
// comes free to the downloads.
func TestCallThatEndsWhileItWaitsLeavesItsPlace(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.SequenceBufferSize = 1
		})
		f.fillLine()
		waiting := f.downloadsThatWait(2)
		f.sends(f.call, 1)
		if waiters := len(f.sequence().packAdmission.waiters); waiters != waiting+1 {
			t.Fatalf("premise: %d wait for a place, want %d", waiters, waiting+1)
		}
		f.call.Close()
		time.Sleep(20 * time.Millisecond)
		f.emptyLine()
		for range 10 {
			f.awaitMessage()
			f.receiveCall()
		}
	})
}

// A call's packet that finds room on the line while it waits for a place in the send
// queue leaves the place to the downloads too.
func TestCallThatFindsRoomOnTheLineLeavesItsPlace(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.SequenceBufferSize = 1
		})
		f.loop.stop(t, func() bool { return true }, func() {
			f.offerGroup(41000, 1)
		}, func() {
			f.fillLine()
			waiting := f.downloadsThatWait(2)
			f.sends(f.call, 1)
			if waiters := len(f.sequence().packAdmission.waiters); waiters != waiting+1 {
				t.Errorf("premise: %d wait for a place, want %d", waiters, waiting+1)
			}
			f.emptyLine()
			time.Sleep(20 * time.Millisecond)
			if len(f.senderOut) != 1 {
				t.Errorf("premise: %d messages on the line, want the call's packet", len(f.senderOut))
			}
		})
		for range 10 {
			f.awaitMessage()
			f.receiveCall()
		}
	})
}

// A call's packet that waits for a place in the send queue when that queue ends goes
// with the next one.
func TestCallGoesOnWhenTheSendQueueEnds(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.SequenceBufferSize = 1
		})
		f.fillLine()
		f.offerGroup(41000, 1)
		f.sends(f.call, 3)
		if waiters := len(f.sequence().packAdmission.waiters); waiters != 1 || f.call.read != 1 {
			t.Fatalf("premise: %d wait for a place, and the exit read %d packets", waiters, f.call.read)
		}
		f.sequence().Cancel()
		time.Sleep(20 * time.Millisecond)
		if synctest.Wait(); f.call.read != 3 {
			t.Errorf("the exit read %d packets of the call into the next queue, want 3", f.call.read)
		}
		f.emptyLine()
		f.messagesBeforeCall(100)
	})
}

// A datagram in several packets keeps them together between the ones before and after.
func TestCallKeepsTheOrderOfDatagramsInSeveralPackets(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newCallBesideDownloadsFixture(t, nil)
		f.fillLine()
		f.sendsDatagrams(f.call, 200, 4000, 200, 200, 4000, 200, 200)
		f.emptyLine()
		f.messagesBeforeCall(100)
		if f.call.packetCount <= int(f.call.sent)+2 {
			t.Fatalf("premise: %d datagrams in %d packets", f.call.sent, f.call.packetCount)
		}
	})
}

// Root cause: what the exit read of many flows ahead of their turns took the memory
// that a download's next messages needed. The downloads stood still beside them.
func TestCallsLeaveMemoryToTheDownloads(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const flowCount, packetCount = 16, 8
		budget := NewTransferMemoryBudget(kib(512))
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.SequenceMemoryByteCount = 0
			s.ResendQueueRetainedByteAccounting = true
			s.ResendQueueBudget = budget
		})
		f.fillLine()
		flows := []*callTestFlow{}
		for index := range flowCount {
			flow := f.newFlow(42001 + index)
			f.sends(flow, 1)
			flows = append(flows, flow)
		}
		// what main read too
		first := budget.UsedByteCount()
		for _, flow := range flows {
			f.sends(flow, packetCount-1)
		}
		if ahead, most := budget.UsedByteCount()-first, budget.TotalByteCount()/4; most < ahead {
			t.Errorf("the flows' later packets hold %d bytes of the exit's memory, want at most %d", ahead, most)
		}
		f.emptyLine()
		for _, flow := range flows {
			for synctest.Wait(); flow.read < packetCount; synctest.Wait() {
				f.awaitMessage()
				f.receiveCall()
			}
		}
	})
}

// Of a call whose server sends a lot, the exit reads what one message carries. The rest
// waits in the call's socket.
func TestCallReadsAheadWhatAMessageCarries(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newCallBesideDownloadsFixture(t, nil)
		f.fillLine()
		f.sends(f.call, 20)
		if want := DefaultSendBufferChunkSettings().H1KnownMaxFrames; int(f.call.read) != want {
			t.Errorf("the exit read %d packets of the call, want %d", f.call.read, want)
		}
		f.emptyLine()
		f.messagesBeforeCall(100)
	})
}

// A call reads ahead again once its packets have left, also beside another connection
// that got no memory for that.
func TestCallReadsAheadAgainWhenItsPacketsHaveLeft(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const payloadByteCount, packetCount = 1000, 8
		// a quarter of it pays for a little more than the call's packets
		budget := NewTransferMemoryBudget(4 * 10 * providerDatagramPacketCredit(payloadByteCount+Ipv4HeaderSizeWithoutExtensions+UdpHeaderSize, false))
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.SequenceMemoryByteCount = 0
			s.ResendQueueRetainedByteAccounting = true
			s.ResendQueueBudget = budget
		})
		other := f.newFlow(42001)
		for round := range uint32(3) {
			f.fillLine()
			f.sendsDatagrams(f.call, slices.Repeat([]int{payloadByteCount}, packetCount)...)
			if want := (round + 1) * packetCount; f.call.read != want {
				t.Errorf("round %d: the exit read %d packets of the call, want %d", round, f.call.read, want)
			}
			f.sendsDatagrams(other, slices.Repeat([]int{payloadByteCount}, packetCount)...)
			if other.read == other.sent {
				t.Error("premise: there was memory for all packets of the other connection")
			}
			f.emptyLine()
			for synctest.Wait(); other.read < other.sent || 0 < f.sequence().packAdmission.count || 0 < len(f.senderOut); synctest.Wait() {
				f.awaitMessage()
				f.receiveCall()
			}
		}
	})
}

// Root cause: until the other side has acknowledged the contract, a call's packets need
// memory when their message is written. The one that found none was refused, and the
// later ones went ahead of it.
func TestCallKeepsItsOrderWhenMemoryIsShort(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		var packets []*providerDatagramAck
		writes := 0
		// takes the memory of the first message away for a while
		beforeWrite := func() {
			if packets == nil {
				return
			}
			if writes += 1; writes != 1 {
				return
			}
			for _, packet := range packets {
				packet.credit.releaseUnused()
			}
			taken := budget.Available()
			if !budget.TryReserve(taken) {
				t.Error("premise: the memory was not taken")
			}
			time.AfterFunc(time.Second, func() { budget.Release(taken) })
		}
		// the first client is the sender
		var settings *ClientSettings
		f := newNoAckAdvanceFixture(t, func(s *ClientSettings) {
			if settings == nil {
				settings = s
				s.SendBufferSettings.SequenceMemoryByteCount = 0
				s.SendBufferSettings.ResendQueueRetainedByteAccounting = true
				s.SendBufferSettings.ResendQueueBudget = budget
				s.SendBufferSettings.beforeGroupRetainForTest = func() { beforeWrite() }
			}
		})
		defer f.close()
		// what the clients send of their own
		time.Sleep(time.Second)
		synctest.Wait()
		want := []string{"0", "1", "2"}
		for range want {
			credit, _ := prepareSendMemory(budget, providerDatagramPacketCredit(1000, false))
			wake := make(chan struct{}, 1)
			packets = append(packets, &providerDatagramAck{credit: credit, wake: wake,
				handoff: preparedSendHandoff{upstreamWake: wake}, place: sendPackPlace{wake: wake}})
		}
		for index, packet := range packets {
			frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: want[index]})
			if sent, err := f.sender.SendWithTimeoutDetailed(frame, f.receiver.ClientId(), nil, time.Second, NoAck(),
				sendSchedulingKeyOption{key: callTestFlowKey(callTestPort)}, sendAckTargetOption{target: packet}); !sent {
				MessagePoolReturn(frame.MessageBytes)
				t.Fatalf("premise: packet %d was not taken: %v", index, err)
			}
			packet.admitted()
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if writes < 2 {
			t.Error("premise: the first message found memory")
		}
		f.stateLock.Lock()
		defer f.stateLock.Unlock()
		if !slices.Equal(f.deliveryOrder, want) {
			t.Errorf("the packets %v came, want %v", f.deliveryOrder, want)
		}
	})
}

// A call that got no memory to read ahead keeps none from the others.
func TestCallThatGotNoMemoryHoldsNone(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(kib(512))
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) { s.ResendQueueBudget = budget })
		sender := f.provider.datagramSender
		if _, admitted := sender.takeAheadCredit(budget.TotalByteCount()); admitted {
			t.Fatal("premise: there was memory for it")
		}
		if held := sender.aheadByteCount.Load(); held != 0 {
			t.Errorf("%d bytes are held for a packet that was not read", held)
		}
	})
}

// The packets of a call have paid for the message that carries them. Beside a full
// exit each left in a message of its own, as if they had not.
func TestCallLeavesTogetherWhenMemoryIsShort(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		// less than one message carries
		const payloadByteCount, packetCount = 300, 8
		budget := NewTransferMemoryBudget(kib(512))
		f := newCallBesideDownloadsFixture(t, func(s *SendBufferSettings) {
			s.SequenceMemoryByteCount = 0
			s.ResendQueueRetainedByteAccounting = true
			s.ResendQueueBudget = budget
		})
		f.fillLine()
		taken := ByteCount(0)
		f.loop.stop(t, func() bool { return true }, func() {
			// this one is on its way already
			f.sends(f.newFlow(42001), 1)
		}, func() {
			f.sendsDatagrams(f.call, slices.Repeat([]int{payloadByteCount}, packetCount)...)
			if f.call.read != packetCount {
				t.Errorf("premise: the exit read %d packets of the call, want %d", f.call.read, packetCount)
			}
			f.emptyLine()
			if taken = budget.Available(); !budget.TryReserve(taken) {
				t.Error("premise: the memory was not taken")
			}
		})
		if packets := f.receiveCall(); len(packets) != 0 {
			t.Errorf("premise: %d packets of the call were on their way already", len(packets))
		}
		if packets := f.receiveCall(); len(packets) != packetCount {
			t.Errorf("the next message carries %d packets of the call, want all %d", len(packets), packetCount)
		}
		budget.Release(taken)
	})
}

func callTestFlowKey(port int) sendSchedulingKey {
	return ipSendSchedulingKey(&IpPath{Version: 4, Protocol: IpProtocolUdp,
		SourceIp: net.IPv4(192, 0, 2, 1).To4(), SourcePort: port,
		DestinationIp: net.IPv4(203, 0, 113, 7).To4(), DestinationPort: callTestServerPort})
}

// A call's packet that is offered to another send queue while it waits for a place in
// the first leaves its place there.
func TestCallThatGoesToAnotherSendQueueLeavesItsPlace(t *testing.T) {
	first, second := newSendPackAdmission(1), newSendPackAdmission(1)
	if acquired, _, _ := first.tryAcquire(sendSchedulingKey{}, false); !acquired {
		t.Fatal("premise: no place")
	}
	place := &sendPackPlace{wake: make(chan struct{}, 1)}
	if acquired, _ := first.tryAcquireInPlace(sendSchedulingKey{}, callTestFlowKey(callTestPort), place); acquired {
		t.Fatal("premise: the call found a place")
	}
	if acquired, _ := second.tryAcquireInPlace(sendSchedulingKey{}, callTestFlowKey(callTestPort), place); !acquired {
		t.Error("the call got no place in the other queue")
	}
	if len(first.waiters) != 0 {
		t.Error("the call still waits in the first queue")
	}
}

// Two packets of a call that both stand in line for a place share the first one, and
// the last to leave gives it back.
func TestCallThatWaitsTwiceForAPlaceTakesOne(t *testing.T) {
	for _, admissionKey := range []sendSchedulingKey{{}, callTestFlowKey(callTestPort)} {
		admission := newSendPackAdmission(2)
		for range 2 {
			if acquired, _, _ := admission.tryAcquire(sendSchedulingKey{}, false); !acquired {
				t.Fatal("premise: no place")
			}
		}
		places := []*sendPackPlace{{wake: make(chan struct{}, 1)}, {wake: make(chan struct{}, 1)}}
		for _, place := range places {
			if acquired, _ := admission.tryAcquireInPlace(admissionKey, callTestFlowKey(callTestPort), place); acquired {
				t.Fatal("premise: the call found a place")
			}
		}
		admission.release(sendSchedulingKey{})
		for index, place := range places {
			if acquired, _ := admission.tryAcquireInPlace(admissionKey, callTestFlowKey(callTestPort), place); !acquired {
				t.Errorf("packet %d of the call got no place", index)
			}
		}
		if len(admission.waiters) != 0 || admission.count != 2 {
			t.Errorf("%d still wait, and %d places are taken, want 0 and 2", len(admission.waiters), admission.count)
		}
		for index, want := range []int{2, 1} {
			if admission.releaseShared(callTestFlowKey(callTestPort)); admission.count != want {
				t.Errorf("%d places are taken after packet %d left, want %d", admission.count, index, want)
			}
		}
	}
}

// Of two exits, one after the other on the same network stack, each takes care of its
// own packets of a connection that goes on.
func TestCallThatGoesToAnotherExitWaitsForNoPacketOfTheFirst(t *testing.T) {
	lease := &udpReturnReadLease{sequence: &UdpSequence{}}
	first, second := &providerDatagramSender{}, &providerDatagramSender{}
	owners := []*providerDatagramReturn{}
	for _, sender := range []*providerDatagramSender{first, second, second} {
		owner := &providerDatagramReturn{sender: sender, lease: lease}
		owner.followFlow()
		owners = append(owners, owner)
	}
	if owners[0].behind != nil || owners[1].ahead != nil {
		t.Error("a packet waits for one of the exit before")
	}
	if owners[1].behind != owners[2] || owners[2].ahead != owners[1] {
		t.Error("a packet does not wait for the one before it at the same exit")
	}
}

// Counts how often the exit looks whether the connection has ended.
type callTestContext struct {
	context.Context
	looks *atomic.Int64
}

func (self callTestContext) Err() error {
	self.looks.Add(1)
	return self.Context.Err()
}

// Root cause: for each packet that came in or left, the exit looked again at all those
// that waited in the send queue, of every connection. With many calls at an exit that
// took most of its processor time.
func TestCallsThatWaitTakeLittleOfTheProcessor(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newCallBesideDownloadsFixture(t, nil)
		f.fillLine()
		looks := &atomic.Int64{}
		const flowCount, packetCount = 20, 8
		for index := range flowCount {
			flow := f.newFlow(42001 + index)
			flow.ctx = callTestContext{Context: flow.ctx, looks: looks}
			f.sends(flow, packetCount)
			if flow.read != packetCount {
				t.Fatalf("premise: the exit read %d packets of a connection", flow.read)
			}
		}
		if looks.Load() == 0 {
			t.Fatal("premise: the exit looks at no connection")
		}
		looks.Store(0)
		if f.sends(f.call, 1); f.call.read != 1 {
			t.Fatal("premise: the call's packet was not read")
		}
		if count := looks.Load(); count != 0 {
			t.Errorf("the exit looked at the connections that wait %d times when a packet of another came", count)
		}
		// room for one message
		MessagePoolReturn(<-f.senderOut)
		synctest.Wait()
		if count := looks.Load(); count == 0 || flowCount*packetCount <= count {
			t.Errorf("the exit looked at the connections that wait %d times when a message left", count)
		}
	})
}

// A place that comes free goes to the sender that has waited for it longest and to
// the flow of datagrams that has, by turns.
func TestDownloadsAndCallsTakeTurnsForAPlace(t *testing.T) {
	admission := newSendPackAdmission(1)
	if acquired, _, _ := admission.tryAcquire(sendSchedulingKey{}, false); !acquired {
		t.Fatal("premise: no place")
	}
	const downloadCount, callCount = 3, 2
	var ready []<-chan struct{}
	for range downloadCount {
		_, _, waiter := admission.tryAcquire(sendSchedulingKey{}, true)
		ready = append(ready, waiter.ready)
	}
	for index := range callCount {
		place := &sendPackPlace{wake: make(chan struct{}, 1)}
		if acquired, _ := admission.tryAcquireInPlace(sendSchedulingKey{}, callTestFlowKey(callTestPort+index), place); acquired {
			t.Fatal("premise: a call found a place")
		}
		ready = append(ready, place.waiter.ready)
	}
	order := []int{}
	for range ready {
		admission.release(sendSchedulingKey{})
		for index, ended := range ready {
			select {
			case <-ended:
				if !slices.Contains(order, index) {
					order = append(order, index)
				}
			default:
			}
		}
	}
	if want := []int{0, downloadCount, 1, downloadCount + 1, 2}; !slices.Equal(order, want) {
		t.Errorf("the places went to %v, want %v", order, want)
	}
}
