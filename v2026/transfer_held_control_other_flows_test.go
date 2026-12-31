// A connection whose control packets wait holds up its own packets only.
package connect

import (
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// One carrier without flow isolation whose allowance for immediate controls is
// used up: every receipt of the acknowledgements sent so far is withheld.
type heldControlFixture struct {
	*windowRoundFixture
	toProvider bool
	receipts   []*windowRoundFrame
	started    time.Time
	// the send loop's next turn stops here, after what it has received
	parkNext atomic.Bool
	release  chan struct{}
}

func newHeldControlFixture(t *testing.T, toProvider bool) *heldControlFixture {
	t.Helper()
	limit := DefaultClientSettings().SendBufferSettings.SequenceBufferSize
	self := &heldControlFixture{toProvider: toProvider, release: make(chan struct{})}
	self.windowRoundFixture = newWindowRoundFixture(t, func(s *SendBufferSettings) {
		s.SequenceBufferSize = limit
		s.afterApplyAckSnapshotForTest = func(sendSequenceId) {
			if self.parkNext.CompareAndSwap(true, false) {
				select {
				case <-self.release:
				case <-self.ctx.Done():
				}
			}
		}
	}, nil, TransportTypeH1)
	self.offer(41000, tcpFlagAck, 1001, "warm")
	self.forward(self.take(self.senderOut), self.receiverIn)
	self.acknowledge()
	for range limit {
		self.offer(41000, tcpFlagAck, 1005, "")
		wire := self.take(self.senderOut)
		self.forward(wire, self.receiverIn)
		self.receipts = append(self.receipts, takePureAckCustodyReceipts(t, self.windowRoundFixture, wire)...)
	}
	if sequence := self.sequence(); sequence.immediateSendCount != limit || sequence.flowIsolation.Load() {
		t.Fatalf("premise: %d of %d immediate controls are unconfirmed, flow isolation %t",
			sequence.immediateSendCount, limit, sequence.flowIsolation.Load())
	}
	self.started = time.Now()
	return self
}

// Offers one packet of the connection with this source port, with the options
// its producer gives it.
func (self *heldControlFixture) offer(port int, flags byte, sequenceNumber uint32, payload string) {
	self.t.Helper()
	path := &IpPath{Version: 4, Protocol: IpProtocolTcp,
		SourceIp: net.IPv4(192, 0, 2, 10).To4(), SourcePort: port,
		DestinationIp: net.IPv4(198, 51, 100, 10).To4(), DestinationPort: 443}
	packet := MessagePoolCopy(ipOosTcpPacketSequence(path, flags, sequenceNumber, []byte(payload)))
	newFrame := ipPacketFromProviderFrame
	if self.toProvider {
		newFrame = ipPacketToProviderFrame
	}
	frame, err := newFrame(packet, 2)
	if err != nil {
		MessagePoolReturn(packet)
		self.t.Fatal(err)
	}
	options := multiClientProtocolTransferOpts([]any{scheduleIpFlow(path)}, []*protocol.Frame{frame})
	admitted, err := self.sender.SendWithTimeoutDetailed(frame, self.receiver.ClientId(), nil, time.Second, options...)
	if !admitted || err != nil {
		MessagePoolReturn(packet)
		self.t.Fatalf("a packet of port %d was not admitted: %v", port, err)
	}
	synctest.Wait()
}

// The packets on the wire, in order, as their source port and flags; no time
// has passed for them.
func (self *heldControlFixture) left() (packets [][2]int) {
	self.t.Helper()
	synctest.Wait()
	for len(self.senderOut) != 0 {
		wire := self.take(self.senderOut)
		if wire.pack == nil {
			self.t.Fatal("the sender wrote something else than a Pack")
		}
		for _, frame := range wire.pack.Frames {
			message, err := FromFrame(frame)
			if err != nil {
				self.t.Fatal(err)
			}
			var packet []byte
			switch ip := message.(type) {
			case *protocol.IpPacketFromProvider:
				packet = ip.GetIpPacket().GetPacketBytes()
			case *protocol.IpPacketToProvider:
				packet = ip.GetIpPacket().GetPacketBytes()
			}
			path, err := ParseIpPath(packet)
			if err != nil {
				self.t.Fatal(err)
			}
			packets = append(packets, [2]int{path.SourcePort, int(packet[33])})
		}
		self.forward(wire, self.receiverIn)
	}
	if !time.Now().Equal(self.started) {
		self.t.Fatal("time has passed")
	}
	return packets
}

func (self *heldControlFixture) requireLeft(what string, want ...[2]int) {
	self.t.Helper()
	got := self.left()
	if len(got) != len(want) {
		self.t.Fatalf("%s: on the wire (port, flags) %v, want %v", what, got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			self.t.Fatalf("%s: on the wire (port, flags) %v, want %v", what, got, want)
		}
	}
}

// Confirms one of the acknowledgements, which gives its room to the next.
func (self *heldControlFixture) confirmOne() {
	self.forward(self.receipts[0], self.senderIn)
	self.receipts = self.receipts[1:]
}

// Root cause: a page's file is complete, its connection acknowledges the last
// data and closes. With the allowance for acknowledgements used up, that
// acknowledgement waits, the close waits behind it, and the requests of every
// other connection waited behind the close for a round trip.
func TestRequestDoesNotWaitForAnotherConnectionsClose(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newHeldControlFixture(t, true)
		f.offer(41001, tcpFlagAck, 2000, "")
		f.offer(41001, tcpFlagFin|tcpFlagAck, 2000, "")
		f.requireLeft("the acknowledgement and the close behind it")
		f.offer(41002, tcpFlagAck, 3000, "request")
		f.requireLeft("a request of another connection", [2]int{41002, int(tcpFlagAck)})
		f.confirmOne()
		f.requireLeft("the first connection after a confirmation",
			[2]int{41001, int(tcpFlagAck)}, [2]int{41001, int(tcpFlagFin | tcpFlagAck)})
	})
}

// A close that waits is not put off: once its acknowledgement may leave, the
// close leaves right behind it, ahead of a request that is ready by then.
func TestCloseLeavesRightBehindItsAcknowledgement(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newHeldControlFixture(t, true)
		f.offer(41001, tcpFlagAck, 2000, "")
		f.offer(41001, tcpFlagFin|tcpFlagAck, 2000, "")
		f.requireLeft("the acknowledgement and the close behind it")
		f.parkNext.Store(true)
		f.confirmOne()
		if f.parkNext.Load() {
			t.Fatal("the send loop did not stop after the confirmation")
		}
		f.offer(41002, tcpFlagAck, 3000, "request")
		close(f.release)
		f.requireLeft("after the confirmation", [2]int{41001, int(tcpFlagAck)},
			[2]int{41001, int(tcpFlagFin | tcpFlagAck)}, [2]int{41002, int(tcpFlagAck)})
	})
}

// Root cause: an exit answers more connects at once than its allowance has
// room for. The answer that waited held up the downloads of every other
// connection for a round trip.
func TestDownloadDoesNotWaitForTheAnswerToAnotherConnect(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newHeldControlFixture(t, false)
		f.offer(41001, tcpFlagSyn|tcpFlagAck, 2000, "")
		f.requireLeft("the answer to a connect")
		f.offer(41002, tcpFlagAck, 3000, "download")
		f.requireLeft("a download of another connection", [2]int{41002, int(tcpFlagAck)})
		f.confirmOne()
		f.requireLeft("the answer after a confirmation", [2]int{41001, int(tcpFlagSyn | tcpFlagAck)})
	})
}

// What follows a waiting answer in its own connection stays behind it, and
// holds up no other connection either.
func TestDataStaysBehindItsOwnConnectionsAnswer(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newHeldControlFixture(t, false)
		f.offer(41001, tcpFlagSyn|tcpFlagAck, 2000, "")
		f.offer(41001, tcpFlagAck, 2001, "first")
		f.offer(41001, tcpFlagAck|tcpFlagPsh, 2006, "second")
		f.requireLeft("data behind its own connection's answer")
		f.offer(41002, tcpFlagAck, 3000, "download")
		f.requireLeft("a download of another connection", [2]int{41002, int(tcpFlagAck)})
		f.confirmOne()
		f.requireLeft("the first connection after a confirmation", [2]int{41001, int(tcpFlagSyn | tcpFlagAck)},
			[2]int{41001, int(tcpFlagAck)}, [2]int{41001, int(tcpFlagAck | tcpFlagPsh)})
	})
}

// A connect from an app needs no allowance: it leaves at once, and the data of
// another connection behind it does too.
func TestConnectAndRequestLeaveWhileAcknowledgementsWait(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newHeldControlFixture(t, true)
		f.offer(41000, tcpFlagAck, 1005, "")
		f.requireLeft("the acknowledgement without room")
		f.offer(41001, tcpFlagSyn, 2000, "")
		f.offer(41002, tcpFlagAck, 3000, "request")
		f.requireLeft("a connect and a request", [2]int{41001, int(tcpFlagSyn)}, [2]int{41002, int(tcpFlagAck)})
	})
}
