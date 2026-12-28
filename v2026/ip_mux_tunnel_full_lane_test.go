// The tunnel's own packets at a lane whose places are taken and that
// writes nothing: its DNS questions leave with the lane's next write, in their
// order, bounded and counted. The lane is a real send sequence, held before its
// first pass, and the packets come through the upstream that the mux's pump
// calls.
package connect

import (
	"bytes"
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// A sequence with two places held before its first pass, and the mux in front.
type tunnelFullLane struct {
	*groupDispositionQueueFixture
	mux *UpgradeMux
	// the source port of the tunnel's DNS connection
	tunnelPort int
	// a data lane's own barrier, nil for the one queue that all flows share
	laneEntered chan struct{}
	laneRelease func()
}

// The one queue that all flows share, as in the automatic transport mode.
func newTunnelFullLane(t *testing.T, budget *TransferMemoryBudget) *tunnelFullLane {
	t.Helper()
	return newTunnelFullLaneWithCount(t, budget, 0)
}

// With laneCount data lanes, one of them carries both the app's flow and the
// tunnel's.
func newTunnelFullLaneWithCount(t *testing.T, budget *TransferMemoryBudget, laneCount int) *tunnelFullLane {
	t.Helper()
	return newTunnelFullLaneWithSettings(t, budget, laneCount, nil)
}

// configure changes what the test forces in the lane.
func newTunnelFullLaneWithSettings(t *testing.T, budget *TransferMemoryBudget, laneCount int, configure func(*SendBufferSettings)) *tunnelFullLane {
	t.Helper()
	lane := &tunnelFullLane{tunnelPort: 47100}
	released := make(chan struct{})
	lane.groupDispositionQueueFixture = newGroupDispositionQueueFixture(t, budget, func(settings *ClientSettings) {
		sendSettings := settings.SendBufferSettings
		sendSettings.SequenceBufferSize = 2
		if configure != nil {
			configure(sendSettings)
		}
		if laneCount == 0 {
			return
		}
		sendSettings.SequenceBufferSize = 2 * maxLogicalDataLaneCount
		sendSettings.LogicalDataLaneCount = laneCount
		sendSettings.LogicalLaneOpenByteCount = 0
		var enter, release sync.Once
		lane.laneEntered = make(chan struct{})
		lane.laneRelease = func() { release.Do(func() { close(released) }) }
		sendSettings.beforeRunSendSequenceForTest = func(id sendSequenceId) {
			if id.LogicalLane != 0 {
				enter.Do(func() { close(lane.laneEntered) })
				<-released
			}
		}
	})
	lane.selected.settings = lane.parent.settings
	if 0 < laneCount {
		t.Cleanup(lane.laneRelease)
		lane.openDataLanes(laneCount)
	}
	// the tunnel's connection and the app's are two flows on the one exit
	tunnelUpdate := newMultiClientChannelUpdate(lane.parent.ctx, nil)
	tunnelUpdate.client.Store(lane.selected)
	t.Cleanup(tunnelUpdate.Close)
	lane.parent.sendClientPathForTest = func(ipPath *IpPath, pin flowPin, callback func(*multiClientChannelUpdate, *multiClientChannel)) {
		update := lane.update
		if ipPath.SourcePort == lane.tunnelPort {
			update = tunnelUpdate
		}
		update.ipPath = ipPath
		callback(update, update.client.Load())
	}
	lane.mux = &UpgradeMux{mux: &IpMux{}}
	lane.mux.SetUpstreamBatchClient(lane.parent)
	return lane
}

// Has the peer advertise data lanes with its answer to a first packet, and
// gives the tunnel's connection a port whose lane is the app's.
func (self *tunnelFullLane) openDataLanes(laneCount int) {
	self.t.Helper()
	first := groupRecoveryPacket(100, 500, 64, tcpFlagAck, []byte{1})
	if self.offer(first) != 1 {
		self.t.Fatal("premise: the first packet found no place")
	}
	synctest.Wait()
	wire := <-self.route
	pack := decodeSendPackLifecycleWirePack(self.t, wire)
	accepted := self.client.sendBuffer.Ack(self.peer, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId,
		LogicalLaneVersion: transferLogicalLaneVersion}, 0)
	MessagePoolReturn(wire)
	if !accepted {
		self.t.Fatal("premise: the peer's acknowledgement was refused")
	}
	synctest.Wait()
	laneOf := func(packet []byte) uint32 {
		ipPath, err := ParseIpPath(packet)
		if err != nil {
			self.t.Fatal(err)
		}
		return ipSendSchedulingKey(ipPath).logicalLaneForCount(laneCount)
	}
	for laneOf(self.packet(1, tcpFlagAck, nil)) != laneOf(first) {
		self.tunnelPort += 1
	}
}

// A packet of the tunnel's DNS connection.
func (self *tunnelFullLane) packet(sequence uint32, flags byte, payload []byte) []byte {
	path := &IpPath{Version: 4, Protocol: IpProtocolTcp,
		SourceIp: net.IPv4(169, 254, 0, 10), DestinationIp: net.IPv4(9, 9, 9, 10),
		SourcePort: self.tunnelPort, DestinationPort: 443}
	return ipOosTcpPacketSequence(path, flags, sequence, payload)
}

func (self *tunnelFullLane) requireParked() {
	self.t.Helper()
	if self.laneEntered == nil {
		self.groupDispositionQueueFixture.requireParked()
		return
	}
	synctest.Wait()
	select {
	case <-self.laneEntered:
	default:
		self.t.Fatal("no data lane reached its barrier")
	}
	if len(self.route) != 0 {
		self.t.Fatal("a packet went around the held lane")
	}
}

func (self *tunnelFullLane) unpark() {
	if self.laneEntered == nil {
		self.groupDispositionQueueFixture.unpark()
		return
	}
	self.laneRelease()
}

// Offers a packet as the mux's pump does.
func (self *tunnelFullLane) pump(template []byte) bool {
	self.t.Helper()
	packet := MessagePoolCopy(template)
	self.witnesses = append(self.witnesses, MessagePoolShareReadOnly(packet))
	if self.mux.mux.getPumpUpstream()(self.source, protocol.ProvideMode_Network, packet, 0) {
		return true
	}
	MessagePoolReturn(packet)
	return false
}

// Takes the lane's two places for data with an app's packets.
func (self *tunnelFullLane) fill() [][]byte {
	self.t.Helper()
	payload := bytes.Repeat([]byte{0x5a}, 1000)
	apps := [][]byte{}
	for index := range 2 {
		apps = append(apps, groupRecoveryPacket(uint32(1000+1000*index), 500, 64, tcpFlagAck, payload))
		if self.offer(apps[index]) != 1 {
			self.t.Fatalf("premise: the app's packet %d found no place", index)
		}
	}
	self.requireParked()
	if self.offer(groupRecoveryPacket(3000, 500, 64, tcpFlagAck, payload)) != 0 {
		self.t.Fatal("premise: a third packet of the app found a place")
	}
	return apps
}

// What the sequences keep until they close for the index of their resend queues
// and of the Packs that wait.
func (self *tunnelFullLane) indexByteCount() ByteCount {
	return sendIndexByteCount(self.client)
}

func sendIndexByteCount(client *Client) ByteCount {
	client.sendBuffer.mutex.Lock()
	defer client.sendBuffer.mutex.Unlock()
	byteCount := ByteCount(0)
	for _, sequence := range client.sendBuffer.sendSequences {
		byteCount += sequence.resendQueue.indexByteCount + sequence.packScheduler.indexByteCount
	}
	return byteCount
}

// The one queue that all flows share.
func (self *tunnelFullLane) sequence() *SendSequence {
	self.t.Helper()
	self.client.sendBuffer.mutex.Lock()
	defer self.client.sendBuffer.mutex.Unlock()
	for id, sequence := range self.client.sendBuffer.sendSequences {
		if id.Destination == self.peer {
			return sequence
		}
	}
	self.t.Fatal("premise: no sequence to the peer")
	return nil
}

// DNS questions of the tunnel at a full lane, one in a packet or ten, leave with
// the lane's next write. Refused, they left when their tcp sent them again, a
// third of a second later, and the names behind them on the connection waited
// with them.
func TestTunnelDnsQuestionLeavesAFullLaneWithItsNextWrite(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		newTunnelFullLaneWithCount(t, nil, maxLogicalDataLaneCount).checkQuestionLeaves()
	})
}

// The same at the one queue of a client without data lanes.
func TestTunnelDnsQuestionLeavesAFullSharedQueueWithItsNextWrite(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		newTunnelFullLane(t, nil).checkQuestionLeaves()
	})
}

func (self *tunnelFullLane) checkQuestionLeaves() {
	self.t.Helper()
	apps := self.fill()
	question := self.packet(7000, tcpFlagAck, bytes.Repeat([]byte{0x11}, 108))
	// a page's questions gather in one packet while their tcp waits
	questions := self.packet(7108, tcpFlagAck, bytes.Repeat([]byte{0x11}, 10*108))
	if !self.pump(question) {
		self.t.Error("the full lane refused the tunnel's DNS question")
	}
	if !self.pump(questions) {
		self.t.Error("the full lane refused ten DNS questions in one packet")
	}
	if self.t.Failed() {
		self.t.FailNow()
	}
	self.unpark()
	self.acknowledgeConnections(apps, [][]byte{question, questions})
}

// A bare acknowledgement of the tunnel keeps to the places, which a row of them
// would hold for a round trip each. The next one covers a refused one.
func TestTunnelAcknowledgementsKeepToTheLanesPlaces(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		acknowledgements := [][]byte{lane.packet(7000, tcpFlagAck, nil), lane.packet(7001, tcpFlagAck, nil)}
		for index, acknowledgement := range acknowledgements {
			if !lane.pump(acknowledgement) {
				t.Fatalf("premise: the tunnel's acknowledgement %d found no place", index)
			}
		}
		lane.requireParked()
		if lane.pump(lane.packet(7002, tcpFlagAck, nil)) {
			t.Error("a third acknowledgement of the tunnel entered beyond the two places")
		}
		lane.unpark()
		lane.acknowledgeAll(acknowledgements...)
	})
}

// The tunnel's packets leave in the order they came, also one that finds a
// place while an earlier one waits beyond the places. They and the app's take
// turns.
func TestTunnelPacketsKeepTheirOrderAtAFullLane(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		apps := lane.fill()
		sent := apps
		for index, packet := range [][]byte{
			lane.packet(7000, tcpFlagAck, bytes.Repeat([]byte{0x11}, 108)),
			// its class has both places free
			lane.packet(7108, tcpFlagAck, nil),
			lane.packet(7108, tcpFlagAck, bytes.Repeat([]byte{0x12}, 108)),
			lane.packet(7216, tcpFlagAck|tcpFlagFin, nil),
		} {
			if !lane.pump(packet) {
				t.Fatalf("the full lane refused the tunnel's packet %d", index)
			}
			sent = append(sent, packet)
		}
		lane.unpark()
		lane.acknowledgeConnections(lane.packetsByConnection(sent)...)
	})
}

// What passes the places is of the tunnel, no connect, and bounded over
// the lanes together; an app's packet still waits for a place. All of it counts
// in the lane's ledger until it is written or the lane closes.
func TestTunnelPacketsAtAFullLaneAreBoundedAndCounted(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		lane := newTunnelFullLane(t, budget)
		apps := lane.fill()
		filledByteCount := budget.CountedByteCount()
		if lane.pump(lane.packet(7000, tcpFlagSyn, bytes.Repeat([]byte{0x11}, 1))) {
			t.Error("the full lane took a connect, which another exit could take")
		}
		sent := apps
		sequence := uint32(7000)
		for index := range tunnelPackMaxCount {
			question := lane.packet(sequence, tcpFlagAck, bytes.Repeat([]byte{0x11}, 108))
			sequence += 108
			if !lane.pump(question) {
				t.Fatalf("the full lane refused the tunnel's question %d of %d", index+1, tunnelPackMaxCount)
			}
			sent = append(sent, question)
		}
		if lane.pump(lane.packet(sequence, tcpFlagAck, bytes.Repeat([]byte{0x11}, 108))) {
			t.Error("the full lane took more of the tunnel's packets than the bound")
		}
		if lane.offer(groupRecoveryPacket(3000, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000))) != 0 {
			t.Error("the full lane took a third packet of the app")
		}
		if counted := budget.CountedByteCount() - filledByteCount; counted < tunnelPackMaxCount*148 {
			t.Errorf("%d waiting questions count %d bytes", tunnelPackMaxCount, counted)
		}
		lane.unpark()
		lane.acknowledgeConnections(lane.packetsByConnection(sent)...)
		if waiting := lane.parent.tunnelPackBound.count.Load(); waiting != 0 {
			t.Errorf("%d of the tunnel's packets still count as waiting", waiting)
		}
		// the lane keeps the index of its resend queue, which grew with them
		if counted, index := budget.CountedByteCount(), lane.indexByteCount(); counted != index {
			t.Errorf("the lane's ledger still counts %d bytes, want the %d of the resend queue's index", counted, index)
		}
	})
}

// A lane that closes gives up the tunnel's packets that wait in it.
func TestTunnelPacketsAtAFullLaneEndWithTheLane(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		lane := newTunnelFullLane(t, budget)
		lane.fill()
		for index := range 3 {
			if !lane.pump(lane.packet(uint32(7000+108*index), tcpFlagAck, bytes.Repeat([]byte{0x11}, 108))) {
				t.Fatalf("the full lane refused the tunnel's question %d", index+1)
			}
		}
		if err := lane.closeClient(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if waiting := lane.parent.tunnelPackBound.count.Load(); waiting != 0 {
			t.Errorf("%d of the tunnel's packets still count as waiting", waiting)
		}
		if used := budget.UsedByteCount() + budget.CountedByteCount(); used != 0 {
			t.Errorf("the closed lane's ledger still counts %d bytes", used)
		}
		if started, ended := lane.started.Load(), lane.terminal.Load(); started == 0 || started != ended {
			t.Errorf("%d of %d packets had their end reported", ended, started)
		}
	})
}

// A lane sleeps while it may send nothing of what holds its places: here an app's
// acknowledgement waits until earlier ones are confirmed, the end of its upload
// waits behind that, and its last data, sent again, behind the end. A question
// that comes meanwhile wakes the lane and leaves at once.
func TestTunnelPacketWakesTheLaneItEntersBeyondThePlaces(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		payload := bytes.Repeat([]byte{0x5a}, 1000)
		apps := [][]byte{
			groupRecoveryPacket(3000, 500, 64, tcpFlagAck, nil),
			groupRecoveryPacket(3000, 501, 64, tcpFlagAck, nil),
			groupRecoveryPacket(3000, 502, 64, tcpFlagAck, nil),
			groupRecoveryPacket(3000, 502, 64, tcpFlagAck|tcpFlagFin, nil),
			groupRecoveryPacket(1000, 502, 64, tcpFlagAck, payload),
			groupRecoveryPacket(2000, 502, 64, tcpFlagAck, payload),
		}
		lane.unpark()
		for index, packet := range apps {
			if lane.offer(packet) != 1 {
				t.Fatalf("premise: the app's packet %d found no place", index)
			}
			synctest.Wait()
		}
		sequence := lane.sequence()
		if count := sequence.packAdmission.count; len(lane.route) != 2 || count != 2 || len(sequence.packs) != 0 {
			t.Fatalf("premise: %d packets left, %d with data hold a place, %d of them not taken yet",
				len(lane.route), count, len(sequence.packs))
		}
		slept := time.Now()
		question := lane.packet(7000, tcpFlagAck, bytes.Repeat([]byte{0x11}, 108))
		if !lane.pump(question) {
			t.Fatal("the full lane refused the tunnel's question")
		}
		synctest.Wait()
		if len(lane.route) != 3 || !time.Now().Equal(slept) {
			t.Fatal("the sleeping lane left the tunnel's question waiting")
		}
		for index, want := range [][]byte{apps[0], apps[1], question} {
			wire := <-lane.route
			pack := decodeSendPackLifecycleWirePack(t, wire)
			if len(pack.Frames) != 1 || !bytes.Equal(pack.Frames[0].MessageBytes, want) {
				t.Errorf("packet %d on the wire is another one", index)
			}
			MessagePoolReturn(wire)
		}
	})
}

// A lane that is asked to close for a waiting sender stays open for a question
// that came after its last look at the queue. The question is put back once the
// lane sleeps, which leaves what such a late arrival leaves.
func TestIdleLaneKeepsOpenForATunnelPacketBeyondThePlaces(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLaneWithSettings(t, nil, 0, func(settings *SendBufferSettings) {
			settings.MaxSequenceCount = 2
		})
		apps := lane.fill()
		question := lane.packet(7000, tcpFlagAck, bytes.Repeat([]byte{0x11}, 108))
		if !lane.pump(question) {
			t.Fatal("the full lane refused the tunnel's question")
		}
		sequence := lane.sequence()
		late := sequence.tunnelPacks.take()
		if len(late) != 1 {
			t.Fatalf("premise: %d packets wait beside the channel", len(late))
		}
		lane.unpark()
		lane.acknowledgeAll(apps...)
		if sequence.reclaimableSince() == 0 {
			t.Fatal("premise: the lane is not idle")
		}
		sequence.tunnelPacks.push(late[0])
		sequence.idleReclaim <- struct{}{}
		lane.acknowledgeAll(question)
	})
}

// The fast way writes ahead of the queue, so it is closed while a question waits
// beyond the places, also once the places are free, and opens when it has left.
func TestTunnelPacketBeyondThePlacesHoldsBackTheFastWay(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		written := atomic.Int32{}
		released := make(chan struct{})
		release := sync.OnceFunc(func() { close(released) })
		defer release()
		lane := newTunnelFullLaneWithSettings(t, nil, 0, func(settings *SendBufferSettings) {
			settings.forceContractFailureForTest = func(sendSequenceId) bool {
				// the second question's turn, after the first and the app's two
				// packets
				if written.Add(1) == 4 {
					<-released
				}
				return false
			}
		})
		apps := lane.fill()
		// they don't fit in one turn together
		questions := [][]byte{
			lane.packet(7000, tcpFlagAck, bytes.Repeat([]byte{0x11}, 700)),
			lane.packet(7700, tcpFlagAck, bytes.Repeat([]byte{0x11}, 700)),
		}
		for index, question := range questions {
			if !lane.pump(question) {
				t.Fatalf("the full lane refused the tunnel's question %d", index)
			}
		}
		lane.unpark()
		synctest.Wait()
		admission := lane.sequence().packAdmission
		if len(lane.route) != 3 || admission.count != 0 {
			t.Fatalf("premise: %d packets left and %d hold a place", len(lane.route), admission.count)
		}
		passed := admission.tryAcquireEmpty(sendSchedulingKey{})
		release()
		if passed {
			t.Fatal("the fast way was open while the tunnel's question waited")
		}
		lane.acknowledgeConnections(apps, questions)
		if !admission.tryAcquireEmpty(sendSchedulingKey{}) {
			t.Fatal("the fast way stays closed after the tunnel's question has left")
		}
		admission.release(sendSchedulingKey{})
	})
}

// A lane that ends in the middle of a write gives up the questions that came
// during it: their places in the bound, their bytes and their packets.
func TestLaneThatEndsGivesUpTheTunnelPacketsBesideItsChannel(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		writing, released := make(chan struct{}), make(chan struct{})
		write := sync.OnceFunc(func() { close(writing) })
		release := sync.OnceFunc(func() { close(released) })
		defer release()
		budget := NewTransferMemoryBudget(mib(4))
		lane := newTunnelFullLaneWithSettings(t, budget, 0, func(settings *SendBufferSettings) {
			settings.forceContractFailureForTest = func(sendSequenceId) bool {
				// also the client's own messages as it closes
				write()
				<-released
				return true
			}
		})
		lane.fill()
		lane.unpark()
		<-writing
		sequence := lane.sequence()
		for index := range 3 {
			if !lane.pump(lane.packet(uint32(7000+108*index), tcpFlagAck, bytes.Repeat([]byte{0x11}, 108))) {
				t.Fatalf("the full lane refused the tunnel's question %d", index+1)
			}
		}
		if waiting := sequence.tunnelPacks.Len(); waiting != 3 {
			t.Fatalf("premise: %d questions wait beside the channel", waiting)
		}
		release()
		<-sequence.done
		synctest.Wait()
		if waiting := lane.parent.tunnelPackBound.count.Load(); waiting != 0 {
			t.Errorf("%d of the tunnel's packets still count as waiting", waiting)
		}
		if used := budget.UsedByteCount() + budget.CountedByteCount(); used != 0 {
			t.Errorf("the ended lane's ledger still counts %d bytes", used)
		}
		if started, ended := lane.started.Load(), lane.terminal.Load(); started == 0 || started != ended {
			t.Errorf("%d of %d packets had their end reported", ended, started)
		}
	})
}

// The packets that wait in the internal tun's queue count in the owner's DNS
// ledger until they are read, refused by a full queue, or dropped at the close.
func TestTunnelQueuedPacketsAreCounted(t *testing.T) {
	target := NewMemoryTarget(mib(1))
	settings := DefaultUpgradeMuxSettings()
	settings.Dns.MemoryTarget = target
	if upgradeMuxTunSettings(settings, NewNoopLogger()).PacketMemoryTarget != target {
		t.Fatal("the mux's tun counts its packets in no ledger")
	}
	endpoint := newTunLinkEndpoint(t.Context(), 3, 1280, "", 1)
	endpoint.queued.memoryTarget = target
	packet := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(make([]byte, 148))})
	defer packet.DecRef()
	packetByteCount := tunQueuedPacketByteCount(packet)
	if packetByteCount <= 148 {
		t.Fatalf("a packet of 148 bytes counts %d", packetByteCount)
	}
	used := func(when string, packetCount ByteCount) {
		t.Helper()
		if used := target.Used(); used != packetCount*packetByteCount {
			t.Errorf("%s: the ledger counts %d bytes, want %d packets of %d", when, used, packetCount, packetByteCount)
		}
	}
	for range 4 {
		var packets stack.PacketBufferList
		packets.PushBack(packet)
		if _, err := endpoint.WritePackets(packets); err != nil {
			t.Fatal(err)
		}
	}
	used("three queued and one dropped", 3)
	endpoint.Read().DecRef()
	used("one read", 2)
	endpoint.ReadContext(t.Context()).DecRef()
	used("two read", 1)
	endpoint.Close()
	used("closed", 0)
}

// The room beyond the places is for the DNS client's connections alone, the only
// ones that start on the mux's own stack. An app's HTTP passes the mux with its
// body as the app's own and waits for a place.
func TestTunnelRoomAtAFullLaneIsNotForAnAppsUpload(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		apps := lane.fill()
		upload := groupRecoveryPacket(3000, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000))
		for _, port := range []uint16{80, 443} {
			binary.BigEndian.PutUint16(upload[22:24], port)
			packet := MessagePoolCopy(upload)
			lane.witnesses = append(lane.witnesses, MessagePoolShareReadOnly(packet))
			if lane.mux.SendPacket(lane.source, protocol.ProvideMode_Network, packet, 0) {
				t.Errorf("the full lane took an app's upload to port %d", port)
				continue
			}
			MessagePoolReturn(packet)
		}
		if waiting := lane.parent.tunnelPackBound.count.Load(); waiting != 0 {
			t.Errorf("%d packets of an app wait beyond the places", waiting)
		}
		lane.unpark()
		lane.acknowledgeAll(apps...)
	})
}
