// A call through a phone that shares its connection, while somebody's upload waits
// there and takes the room for what arrives. A call sends each packet once, so one
// that finds no room is lost.
package connect

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const callBesideUploadLane = uint32(1)

// A phone with a nat of its own, one of its clients, and the partner of the client's
// call. The worker of the client's upload is parked, as beside a site that takes
// nothing.
type callBesideUploadFixture struct {
	*missingRoomFixture
	rx       *TransferMemoryBudget
	recovery *TransferMemoryBudget
	partner  chan uint32
	numbers  uint32
}

func newCallBesideUploadFixture(t *testing.T) *callBesideUploadFixture {
	t.Helper()
	root := NewTransferMemoryBudget(mib(4))
	self := &callBesideUploadFixture{
		rx:       NewTransferMemoryBudgetWithParent(mib(1), root),
		recovery: NewTransferMemoryBudgetWithParent(mib(1), root),
		partner:  make(chan uint32, 1024),
	}
	self.missingRoomFixture = &missingRoomFixture{
		root:   root,
		others: NewTransferMemoryBudgetWithParent(root.TotalByteCount(), root),
		opened: make(chan *TcpSequence, 1),
	}
	self.windowRoundFixture = newWindowRoundFixture(t, nil, func(settings *ReceiveBufferSettings) {
		settings.ReceiveQueueBudget, settings.ReceiveHeadRecoveryBudget = self.rx, self.recovery
		settings.ReceiveQueueRetainedByteAccounting = true
		settings.ReceiveQueueMinByteCount = 0
		settings.ReceiveQueueMaxByteCount = mib(1)
		settings.ReceiveHoldPolicy = ReceiveHoldCommittedPrefix
		settings.PackQueueBudget = nil
		settings.PackQueueRetainedByteAccounting = false
	})

	settings := DefaultLocalUserNatSettingsWithBufferSize(1)
	settings.Log = NewNoopLogger()
	// apart from the memory for what arrives, as on a phone
	settings.MemoryBudget = NewTransferMemoryBudget(root.TotalByteCount() / 2)
	settings.TcpBufferSettings.beforeSequenceRunWithStateForTest = func(sequence *TcpSequence) {
		self.opened <- sequence
		<-sequence.ctx.Done()
	}
	settings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, context.Canceled },
	}
	settings.UdpBufferSettings.SequenceBufferSize = 64
	settings.UdpBufferSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			local, remote := net.Pipe()
			go func() {
				buffer := make([]byte, 2048)
				for {
					n, err := remote.Read(buffer)
					if err != nil {
						return
					}
					if n == callTestPayloadByteCount {
						self.partner <- binary.BigEndian.Uint32(buffer)
					}
				}
			}()
			return local, nil
		},
	}
	self.nat = NewLocalUserNat(self.ctx, "a call beside an upload", settings)
	providerSettings := DefaultRemoteUserNatProviderSettings()
	providerSettings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
	provider := NewRemoteUserNatProvider(self.receiver, self.nat, providerSettings)
	t.Cleanup(func() {
		self.cancel()
		provider.Close()
		if err := self.nat.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
	self.connect(0)
	return self
}

// One message without a promise with packetCount of the client's datagrams, on the
// call's lane.
func (self *callBesideUploadFixture) datagrams(port int, packetCount int, payload []byte) *windowRoundFrame {
	self.t.Helper()
	frames := []*protocol.Frame{}
	for range packetCount {
		frame, err := ipPacketToProviderFrame(MessagePoolCopy(ipOosUdpPacket(&IpPath{Version: 4, Protocol: IpProtocolUdp,
			SourceIp: net.IPv4(192, 0, 2, 10).To4(), SourcePort: port,
			DestinationIp: net.IPv4(203, 0, 113, 7).To4(), DestinationPort: callTestServerPort}, payload)), DefaultProtocolVersion)
		if err != nil {
			self.t.Fatal(err)
		}
		frames = append(frames, frame)
	}
	if !self.sender.SendMultiWithTimeout(frames, self.receiver.ClientId(), nil, time.Second, NoAck(),
		TransferKey{LogicalLane: callBesideUploadLane}) {
		self.t.Fatal("the message was not sent")
	}
	for {
		frame := self.take(self.senderOut)
		if frame.pack != nil && frame.pack.Nack {
			return frame
		}
		self.forward(frame, self.receiverIn)
		self.answer()
	}
}

// The client's call sends one packet. Returns whether the partner got it.
func (self *callBesideUploadFixture) says() bool {
	self.t.Helper()
	self.numbers++
	payload := bytes.Repeat(binary.BigEndian.AppendUint32(nil, self.numbers), callTestPayloadByteCount/4)
	self.forward(self.datagrams(callTestPort, 1, payload), self.receiverIn)
	select {
	case number := <-self.partner:
		if number != self.numbers {
			self.t.Fatalf("the partner got packet %d after packet %d", number, self.numbers)
		}
		return true
	default:
		return false
	}
}

// Whether every one of packetCount packets of the call reaches the partner.
func (self *callBesideUploadFixture) requireCall(when string, packetCount int) {
	self.t.Helper()
	lostCount := 0
	for range packetCount {
		if !self.says() {
			lostCount++
		}
		time.Sleep(20 * time.Millisecond)
	}
	if lostCount != 0 {
		self.t.Fatalf("%s the call lost %d of %d packets", when, lostCount, packetCount)
	}
}

// Takes all the room that arriving messages have, as the waiting upload of another
// client does.
func (self *callBesideUploadFixture) fill() (giveBack func()) {
	self.t.Helper()
	free := self.rx.Available()
	if !self.rx.TryReserve(free) {
		self.t.Fatal("the room could not be taken")
	}
	return func() { self.rx.Release(free) }
}

// The phone needs this long to hand on one message of the call's lane.
func (self *callBesideUploadFixture) slow(each time.Duration) (stop func()) {
	return self.receiver.AddReceiveCallback(func(_ TransferPath, _ []*protocol.Frame, peer Peer) {
		if peer.TransferKey.LogicalLane != callBesideUploadLane {
			return
		}
		select {
		case <-time.After(each):
		case <-self.ctx.Done():
		}
	})
}

func TestACallGoesOnBesideAnUploadThatWaits(t *testing.T) {
	assertMessagePoolOwnership(t)

	t.Run("another client's upload", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newCallBesideUploadFixture(t)
			f.requireCall("before the upload", 10)
			giveBack := f.fill()
			f.requireCall("beside the upload", 100)
			giveBack()
			f.requireCall("after the upload", 10)
		})
	})

	t.Run("the caller's own upload", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newCallBesideUploadFixture(t)
			f.requireCall("before the upload", 10)
			// the connection takes the first packet, the others wait
			number := uint32(101)
			for range 8 {
				frames := []*protocol.Frame{}
				for range 4 {
					payload := bytes.Repeat([]byte{7}, 1240)
					frames = append(frames, f.packet(number, payload))
					number += uint32(len(payload))
				}
				f.forward(f.offered(frames...), f.receiverIn)
				f.answer()
			}
			if waiting := f.rx.UsedByteCount(); waiting < 7*4*1240 {
				t.Fatalf("premise: %d bytes of the upload wait", waiting)
			}
			defer f.fill()()
			f.requireCall("beside the upload", 100)
		})
	})
}

// A client sends many datagrams, faster than the phone hands them on, while all the
// room is taken. The upload's next message, lost before, still finds room.
func TestManyDatagramsLeaveRoomForTheNextMessageOfAnUpload(t *testing.T) {
	assertMessagePoolOwnership(t)

	for _, test := range []struct {
		name string
		// so many of the next message find room when the datagrams begin, zero for as
		// many as there is memory for
		roomFor ByteCount
	}{{"with much room", 0}, {"with little room", 3}} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCallBesideUploadFixture(t)
				f.requireCall("before the upload", 1)
				defer f.slow(time.Hour)()
				f.lose(4)
				f.forward(f.behind, f.receiverIn)
				f.answer()
				defer f.fill()()
				most := f.receiver.settings.ReceiveBufferSettings.ReceiveHeadRunMaxByteCount
				if test.roomFor != 0 {
					most = test.roomFor * f.frontRoom
					f.leave(most)
				}
				room := ByteCount(0)
				for range 100 {
					frame := f.datagrams(callTestPort+1, 8, make([]byte, 1200))
					room = f.scanned(frame).retainedByteCount
					f.forward(frame, f.receiverIn)
				}
				if held := f.recovery.UsedByteCount(); held+room <= most/2 || most < held {
					t.Fatalf("premise: the datagrams hold %d of %d bytes", held, most)
				}
				f.again(f.front)
				if !f.arrived() {
					t.Errorf("the upload's next message found no room, the datagrams hold %d of %d bytes and leave %d",
						f.recovery.UsedByteCount(), most, f.root.Available())
				}
			})
		})
	}
}
