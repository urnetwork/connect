// The open send sequences of a device's window clients share one transfer root
// (transfer_send_lane_share.go): together they leave half of it to messages,
// and idle data lanes close when the root is cut below that.
//
// Real signed clients: one phone client for each exit, all under one root. The
// test carries the frames, and what is sent stays unacknowledged until it does.
// Virtual time passes only where a test says so.
package connect

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const (
	laneShareEnvelopeByteCount = ByteCount(50 * 1024)
	laneShareLaneCount         = 8
)

type laneShareFixture struct {
	t    *testing.T
	root *TransferMemoryBudget
	// what the phone's messages in flight retain
	resend *TransferMemoryBudget
	// the phone's side of an exit is its receiver
	exits []*windowRoundFixture
	// a source port of a flow that each data lane carries
	ports map[uint32]int
	// the answers the phone delivered, and those whose exit has its
	// acknowledgement; every lane counts on a loop of its own
	deliveredCount    atomic.Int64
	acknowledgedCount atomic.Int64
	// the full packets each exit received on each lane
	uploadedCount [][laneShareLaneCount + 1]atomic.Int64
}

// Each exit answers a request with one full packet on the request's lane.
// standingByteCount of the root belongs to owners that keep it, as a device's
// key pins and nat flows do.
func newLaneShareFixture(t *testing.T, exitCount int, rootByteCount ByteCount, standingByteCount ByteCount,
	configure ...func(phone bool, settings *ClientSettings)) *laneShareFixture {
	t.Helper()
	self := &laneShareFixture{t: t, root: NewTransferMemoryBudget(rootByteCount), ports: map[uint32]int{},
		uploadedCount: make([][laneShareLaneCount + 1]atomic.Int64, exitCount)}
	client := NewTransferMemoryBudgetWithParent(rootByteCount, self.root)
	child := func(byteCount ByteCount) *TransferMemoryBudget {
		return NewTransferMemoryBudgetWithParent(byteCount, client)
	}
	resend, rx, head, pack, standing := child(rootByteCount*3/7), child(rootByteCount), child(rootByteCount*2/7), child(rootByteCount*2/7), child(rootByteCount)
	self.resend = resend
	if !standing.TryReserve(standingByteCount) {
		t.Fatal("the root refused the standing owners")
	}
	for port := 40000; len(self.ports) < laneShareLaneCount; port++ {
		self.ports[ipSendSchedulingKey(self.path(port)).logicalLaneForCount(laneShareLaneCount)] = port
	}
	layout := consumerPaidPackByteLayout{label: "lane-share", leafBytes: rootByteCount, rootBytes: rootByteCount,
		countLimit: 256, byteLimit: mib(1)}
	for index := range exitCount {
		exit, _, _, _ := newConsumerPaidPackByteFixture(t, layout, rx, head, pack, nil, func(phone bool, settings *ClientSettings) {
			send := settings.SendBufferSettings
			send.LogicalLaneOpenByteCount = 0
			if phone {
				send.ResendQueueBudget = resend
				send.ResendQueueRetainedByteAccounting = true
				send.LogicalDataLaneCount = laneShareLaneCount
				send.SequenceMemoryByteCount = laneShareEnvelopeByteCount
				receive := settings.ReceiveBufferSettings
				receive.H1PackHandoffTimeout, receive.ReliablePackHandoffTimeout = 0, 0
			}
			for _, change := range configure {
				change(phone, settings)
			}
		})
		self.exits = append(self.exits, exit)
		exit.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
			for _, frame := range frames {
				if frame.MessageType == protocol.MessageType_IpIpPacketFromProvider {
					self.deliveredCount.Add(1)
				}
			}
		})
		exit.sender.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, peer Peer) {
			lane := peer.TransferKey.LogicalLane
			for _, frame := range frames {
				if frame.MessageType != protocol.MessageType_IpIpPacketToProvider {
					continue
				}
				if 1000 < len(frame.MessageBytes) {
					self.uploadedCount[index][lane].Add(1)
				} else {
					go self.answer(exit, lane)
				}
			}
		})
	}
	return self
}

func (self *laneShareFixture) path(port int) *IpPath {
	path := *reliableDeliveryTestPath(4)
	path.SourcePort = port
	return &path
}

func (self *laneShareFixture) answer(exit *windowRoundFixture, lane uint32) {
	packet := ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck, 1, bytes.Repeat([]byte{0x58}, 1240))
	frame := &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketFromProvider, Raw: true, MessageBytes: MessagePoolCopy(packet)}
	if !exit.sender.SendMultiWithTimeout([]*protocol.Frame{frame}, exit.receiver.ClientId(), func(err error) {
		if err == nil {
			self.acknowledgedCount.Add(1)
		}
	}, time.Second, TransferKey{LogicalLane: lane}) {
		MessagePoolReturn(frame.MessageBytes)
	}
}

// Sends one small packet of the flow of a data lane, or of no flow for lane
// zero. The phone never waits for it.
func (self *laneShareFixture) request(exit int, lane uint32) {
	self.t.Helper()
	start := time.Now()
	if !self.sendRequest(exit, lane, time.Second) {
		self.t.Fatalf("exit %d refused a request on lane %d", exit, lane)
	}
	if waited := time.Since(start); waited != 0 {
		self.t.Fatalf("a request on lane %d waited %v", lane, waited)
	}
	synctest.Wait()
}

func (self *laneShareFixture) sendRequest(exit int, lane uint32, timeout time.Duration) bool {
	path := self.path(1)
	opts := []any{}
	if lane != 0 {
		path = self.path(self.ports[lane])
		opts = append(opts, scheduleIpFlow(path))
	}
	packet := ipOosTcpPacketSequence(path, tcpFlagAck, 1, bytes.Repeat([]byte{0x59}, 120))
	return self.send(exit, [][]byte{packet}, func(error) {}, timeout, opts...)
}

// Sends count full packets of a lane's flow at once, and blocks until the
// phone's client takes them.
func (self *laneShareFixture) upload(exit int, lane uint32, count int, acknowledged func(error)) bool {
	path := self.path(self.ports[lane])
	packets := make([][]byte, count)
	for i := range packets {
		packets[i] = ipOosTcpPacketSequence(path, tcpFlagAck, uint32(1+1240*i), bytes.Repeat([]byte{0x5a}, 1240))
	}
	return self.send(exit, packets, acknowledged, time.Minute, scheduleIpFlow(path))
}

func (self *laneShareFixture) send(exit int, packets [][]byte, acknowledged func(error), timeout time.Duration, opts ...any) bool {
	frames := make([]*protocol.Frame, len(packets))
	for i, packet := range packets {
		frames[i] = &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketToProvider, Raw: true, MessageBytes: MessagePoolCopy(packet)}
	}
	phone := self.exits[exit].receiver
	if phone.SendMultiWithTimeout(frames, self.exits[exit].sender.ClientId(), acknowledged, timeout, opts...) {
		return true
	}
	for _, frame := range frames {
		MessagePoolReturn(frame.MessageBytes)
	}
	return false
}

// Carries every frame both ways until neither side writes more. No time passes.
func (self *laneShareFixture) carry() {
	for self.carryOnce() {
	}
}

// Carries what each side has written by now, and reports whether that was
// anything.
func (self *laneShareFixture) carryOnce() (moved bool) {
	synctest.Wait()
	for _, exit := range self.exits {
		for _, way := range [][2]Route{{exit.receiverOut, exit.senderIn}, {exit.senderOut, exit.receiverIn}} {
			for len(way[0]) != 0 {
				way[1] <- <-way[0]
				moved = true
			}
		}
	}
	synctest.Wait()
	return moved
}

// The open data lanes of one exit's phone client, and whether its lane zero is
// open.
func (self *laneShareFixture) open(exit int) (lanes map[uint32]*SendSequence, laneZero *SendSequence) {
	buffer := self.exits[exit].receiver.sendBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	lanes = map[uint32]*SendSequence{}
	for id, sequence := range buffer.sendSequences {
		if id.Destination != self.exits[exit].sender.ClientId() {
			continue
		}
		if id.LogicalLane == 0 {
			laneZero = sequence
		} else {
			lanes[id.LogicalLane] = sequence
		}
	}
	return lanes, laneZero
}

func (self *laneShareFixture) openCount() int {
	count := 0
	for exit := range self.exits {
		lanes, laneZero := self.open(exit)
		count += len(lanes)
		if laneZero != nil {
			count++
		}
	}
	return count
}

// Every answer the phone acknowledged was delivered, once.
func (self *laneShareFixture) requireDelivered(want int) {
	self.t.Helper()
	delivered, acknowledged := self.deliveredCount.Load(), self.acknowledgedCount.Load()
	if delivered != int64(want) || acknowledged != int64(want) {
		self.t.Fatalf("delivered %d answers and acknowledged %d, want %d; %d sequences hold %d of %d", delivered, acknowledged, want,
			self.openCount(), self.root.UsedByteCount(), self.root.TotalByteCount())
	}
}

// Three exits ask for nine sequences each on a root that has room for
// twenty-four beside its standing owners, and nothing is acknowledged
// meanwhile, so no lane goes idle. Bounded for each client alone, at half the
// root, they filled it: the next request found no room for its bytes, and its
// answer none on arrival. Together they now hold at most half of what the
// standing owners leave, twelve, and the flows of the other lanes ride lane
// zero at once.
func TestDataLanesOfAllClientsLeaveRoomForMessages(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 3, kib(400)+24*laneShareEnvelopeByteCount, kib(400))
		sent := 0
		for lane := range uint32(laneShareLaneCount + 1) {
			for exit := range self.exits {
				self.request(exit, lane)
				sent++
				if lane == 0 {
					// the contract of the exit
					self.carry()
				}
				if count := self.openCount(); 12 < count {
					t.Fatalf("%d sequences are open after %d requests, and half of the room is twelve", count, sent)
				}
			}
		}
		if count := self.openCount(); count != 12 {
			t.Fatalf("%d sequences are open, want the twelve that fit", count)
		}
		self.carry()
		self.requireDelivered(sent)
	})
}

// Opens lanes 1 to laneCount of every exit, one a second, in the order lane by
// lane and exit by exit. Their lanes zero are older than all of them.
func (self *laneShareFixture) openLanes(laneCount int) {
	self.t.Helper()
	for lane := range uint32(laneCount + 1) {
		for exit := range self.exits {
			self.request(exit, lane)
			self.carry()
			time.Sleep(time.Second)
		}
	}
	if count, want := self.openCount(), len(self.exits)*(laneCount+1); count != want {
		self.t.Fatalf("premise: %d sequences are open, want %d", count, want)
	}
}

// Fifteen idle sequences of three exits are open when the root is cut below
// what they and the standing owners hold. Nothing gave a byte back before an
// idle timeout, up to two minutes, and the root stayed full. The nine lanes
// used longest ago now close at once, whichever exit they belong to; the three
// used last and every lane zero, though older than all of them, stay.
func TestIdleDataLanesCloseWhenTheRootIsCut(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 3, mib(4), kib(400))
		self.openLanes(4)
		// half of what the cut leaves is six sequences
		self.root.SetTotalByteCount(kib(400) + 12*laneShareEnvelopeByteCount)
		self.carry()
		for exit := range self.exits {
			lanes, laneZero := self.open(exit)
			if laneZero == nil || laneZero.ctx.Err() != nil {
				t.Errorf("lane zero of exit %d closed", exit)
			}
			if len(lanes) != 1 || lanes[4] == nil {
				t.Errorf("exit %d keeps %d lanes, want lane 4 alone", exit, len(lanes))
			}
		}
		if used, want := self.root.UsedByteCount(), kib(400)+6*laneShareEnvelopeByteCount; used != want {
			t.Errorf("the root holds %d, want %d", used, want)
		}
	})
}

// Every lane of three exits has an unacknowledged request when the root is cut.
// None closes: its request would be lost. As the exits acknowledge them the
// lanes go idle, and close then until the rest fit.
func TestBusyDataLanesCloseAsTheyGoIdleAfterARootCut(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 3, mib(4), kib(400))
		self.openLanes(4)
		for lane := uint32(1); lane <= 4; lane++ {
			for exit := range self.exits {
				self.request(exit, lane)
			}
		}
		self.root.SetTotalByteCount(kib(400) + 12*laneShareEnvelopeByteCount)
		synctest.Wait()
		if count := self.openCount(); count != 15 {
			t.Fatalf("%d of 15 sequences are open, and all of them have a request in flight", count)
		}
		self.carry()
		if count := self.openCount(); count != 6 {
			t.Fatalf("%d sequences are open after their requests were acknowledged, want six", count)
		}
		for exit := range self.exits {
			if _, laneZero := self.open(exit); laneZero == nil || laneZero.ctx.Err() != nil {
				t.Fatalf("lane zero of exit %d closed", exit)
			}
		}
	})
}

// A lane that closed for a root cut is not opened again while its peer still
// keeps the old one: an older peer drops the first message of a sequence that
// follows one too soon, and the phone sends it again after two seconds. Its
// flow rides lane zero, without a wait, until the lane's idle timeout is over.
func TestDataLaneClosedByARootCutStaysClosedWhileItsPeerKeepsIt(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		idleTimeout := time.Duration(0)
		self := newLaneShareFixture(t, 1, mib(4), kib(400), func(phone bool, settings *ClientSettings) {
			if phone {
				idleTimeout = settings.SendBufferSettings.DataLaneIdleTimeout
			} else {
				settings.ReceiveBufferSettings.SuccessorPackMaxCount = 0
			}
		})
		self.openLanes(1)
		self.root.SetTotalByteCount(kib(400))
		self.carry()
		if count := self.openCount(); count != 1 {
			t.Fatalf("premise: %d sequences are open after the cut", count)
		}
		self.root.SetTotalByteCount(mib(4))
		self.request(0, 1)
		self.carry()
		self.requireDelivered(3)
		if count := self.openCount(); count != 1 {
			t.Fatalf("the lane opened again beside the one its peer keeps: %d sequences", count)
		}
		time.Sleep(idleTimeout)
		self.request(0, 1)
		self.carry()
		self.requireDelivered(4)
		if lanes, _ := self.open(0); lanes[1] == nil {
			t.Fatal("the lane did not open again after its idle timeout")
		}
	})
}

// Every lane has a request in flight and another one behind it when the root is
// cut. The one behind it had no room, so its lane never went idle and never
// closed, and the lanes kept the root full: no request was sent again. With
// nothing in flight a lane now sends its next message past the cut, goes idle
// with its acknowledgement, and closes.
func TestDataLanesSendTheirNextMessageAfterARootCut(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 3, mib(4), kib(400))
		self.openLanes(4)
		for lane := uint32(1); lane <= 4; lane++ {
			for exit := range self.exits {
				self.request(exit, lane)
			}
		}
		// half of what the cut leaves is six sequences, fifteen are open
		self.root.SetTotalByteCount(kib(400) + 12*laneShareEnvelopeByteCount)
		var waiting sync.WaitGroup
		for lane := uint32(1); lane <= 4; lane++ {
			for exit := range self.exits {
				waiting.Add(1)
				go func() {
					defer waiting.Done()
					if !self.sendRequest(exit, lane, time.Minute) {
						t.Errorf("exit %d refused the second request on lane %d", exit, lane)
					}
				}()
			}
		}
		defer waiting.Wait()
		synctest.Wait()
		if count := self.openCount(); count != 15 {
			t.Fatalf("premise: %d sequences are open, want 15", count)
		}
		self.carry()
		self.requireDelivered(15 + 24)
		if count := self.openCount(); count != 6 {
			t.Fatalf("%d sequences are open after their requests were answered, want six", count)
		}
		if used, want := self.root.UsedByteCount(), kib(400)+6*laneShareEnvelopeByteCount; used != want {
			t.Fatalf("the root holds %d, want %d", used, want)
		}
	})
}

// Eighteen lanes have an upload to send, three messages of eight full packets
// each, when the root is cut to what its standing owners keep for good. One
// message of each lane at a time would hold as much as the cut took away. They
// take turns: what they hold in flight stays within the allowance, no lane
// sends its next message while another one waits for its first, and every lane
// finishes without a timer.
func TestLargeMessagesTakeTurnsUnderARootCut(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const laneCount, messageCount, packetCount = 6, 3, 8
		self := newLaneShareFixture(t, 3, mib(8), mib(1), func(phone bool, settings *ClientSettings) {
			settings.SendBufferSettings.ChunkSettings.SharedMaxFrames = packetCount
			settings.SendBufferSettings.ChunkSettings.SharedMaxMessageByteCount = packetCount * DefaultMtu
		})
		self.openLanes(laneCount)
		requestCount := int64(self.openCount())
		// a request in flight keeps each lane open over the cut
		for lane := uint32(1); lane <= laneCount; lane++ {
			for exit := range self.exits {
				self.request(exit, lane)
				requestCount++
			}
		}
		self.root.SetTotalByteCount(mib(1))
		var uploads sync.WaitGroup
		defer uploads.Wait()
		var acknowledgedCount atomic.Int64
		for lane := uint32(1); lane <= laneCount; lane++ {
			for exit := range self.exits {
				uploads.Add(1)
				go func() {
					defer uploads.Done()
					for range messageCount {
						if !self.upload(exit, lane, packetCount, func(err error) {
							if err == nil {
								acknowledgedCount.Add(1)
							}
						}) {
							t.Errorf("exit %d refused an upload on lane %d", exit, lane)
						}
					}
				}()
			}
		}
		start, peak := time.Now(), ByteCount(0)
		for self.carryOnce() {
			if self.acknowledgedCount.Load() == requestCount {
				peak = max(peak, self.resend.UsedByteCount())
			}
			least, most := int64(messageCount*packetCount), int64(0)
			for exit := range self.exits {
				for lane := 1; lane <= laneCount; lane++ {
					count := self.uploadedCount[exit][lane].Load()
					least, most = min(least, count), max(most, count)
				}
			}
			if packetCount < most-least {
				t.Fatalf("a lane has sent %d packets while another one has sent %d", most, least)
			}
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("the uploads took %v", waited)
		}
		if count, want := acknowledgedCount.Load(), int64(3*laneCount*messageCount); count != want {
			t.Fatalf("%d of %d messages were acknowledged", count, want)
		}
		if peak <= nextMessageAllowanceByteCount/2 || nextMessageAllowanceByteCount < peak {
			t.Fatalf("the uploads held up to %d in flight, want at most %d, and more than half of it", peak, nextMessageAllowanceByteCount)
		}
		if held := self.resend.UsedByteCount(); held != 0 {
			t.Fatalf("%d are held after everything was acknowledged", held)
		}
	})
}

// A phone's shape: seven exits, forty-four open sequences, all with a request
// in flight, and a root that the memory brake cuts below what they, the key
// pins and the nat hold. Every message to the phone was refused from then on,
// small ones too, until the exits were removed. The requests are now answered
// without a retransmission, the root falls below its limit, a page of 252
// requests is answered after it, and no exit is lost.
func TestExitsDeliverAfterTheRootIsCutBelowTheirOpenSequences(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		nominal := kib(7340)
		self := newLaneShareFixture(t, 7, nominal, kib(1505))
		self.openLanes(5)
		self.request(0, 6)
		self.request(1, 6)
		self.carry()
		sent := 7*6 + 2
		laneZeros := []*SendSequence{}
		for exit := range self.exits {
			lanes, laneZero := self.open(exit)
			laneZeros = append(laneZeros, laneZero)
			for lane := range lanes {
				self.request(exit, lane)
				sent++
			}
			self.request(exit, 0)
			sent++
		}
		if count := self.openCount(); count != 44 {
			t.Fatalf("premise: %d sequences are open, want 44", count)
		}
		self.root.SetTotalByteCount(nominal / 2)
		if used := self.root.UsedByteCount(); used <= nominal/2 {
			t.Fatalf("premise: the root holds %d, no more than its limit", used)
		}
		self.carry()
		self.requireDelivered(sent)
		if used := self.root.UsedByteCount(); nominal/2 < used {
			t.Fatalf("the root holds %d of %d after the requests were answered", used, nominal/2)
		}
		for index := range 252 {
			self.request(index%7, uint32(1+index/7%laneShareLaneCount))
			sent++
			if index%7 == 6 {
				self.carry()
			}
		}
		self.requireDelivered(sent)
		for exit := range self.exits {
			if _, laneZero := self.open(exit); laneZero != laneZeros[exit] || laneZero.ctx.Err() != nil {
				t.Fatalf("exit %d lost its lane zero", exit)
			}
		}
	})
}
