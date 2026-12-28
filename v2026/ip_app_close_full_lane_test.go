// An app's close at a lane whose places are taken and that writes nothing: it
// leaves with the lane's next write, behind its connection's own data, bounded and
// counted. The lane is a real send sequence, held before its first pass
// (tunnelFullLane).
package connect

import (
	"bytes"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The server has acknowledged what the app sent up to sequence.
func (self *tunnelFullLane) acknowledged(sequence uint32) {
	self.update.observeTcpControl(tcpControlObservation{valid: true, ack: true, ackSequenceNumber: sequence}, true)
}

// Takes the lane's two places for controls with an app's acknowledgements, sent
// after its data up to sequence.
func (self *tunnelFullLane) fillControls(sequence uint32) [][]byte {
	self.t.Helper()
	acknowledgements := [][]byte{}
	for index := range 2 {
		acknowledgements = append(acknowledgements, groupRecoveryPacket(sequence, uint32(501+index), 64, tcpFlagAck, nil))
		if self.offer(acknowledgements[index]) != 1 {
			self.t.Fatalf("premise: the app's acknowledgement %d found no place", index)
		}
	}
	self.requireParked()
	if self.offer(groupRecoveryPacket(sequence, 503, 64, tcpFlagAck, nil)) != 0 {
		self.t.Fatal("premise: a third acknowledgement of the app found a place")
	}
	return acknowledgements
}

// Confirms one write at a time, which lets the lane send the next, until the
// packets have left in this order.
func (self *tunnelFullLane) leaveInOrder(packets ...[]byte) {
	self.t.Helper()
	for len(packets) != 0 {
		synctest.Wait()
		if len(self.route) == 0 {
			self.t.Fatalf("%d packets have not left", len(packets))
		}
		wire := <-self.route
		pack := decodeSendPackLifecycleWirePack(self.t, wire)
		MessagePoolReturn(wire)
		for _, frame := range pack.Frames {
			if len(packets) == 0 || !bytes.Equal(frame.MessageBytes, packets[0]) {
				self.t.Fatalf("another packet left, with %d to come", len(packets))
			}
			packets = packets[1:]
		}
		if !self.client.sendBuffer.Ack(self.peer, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId}, 0) {
			self.t.Fatal("the lane refused the peer's confirmation")
		}
	}
	synctest.Wait()
	if len(self.route) != 0 {
		self.t.Fatal("a packet left that nobody sent")
	}
}

// Returns the packets that leave, in their order, and confirms each message that waits
// for it.
func (self *tunnelFullLane) takeWritten() [][]byte {
	self.t.Helper()
	packets := [][]byte{}
	for synctest.Wait(); len(self.route) != 0; synctest.Wait() {
		wire := <-self.route
		pack := decodeSendPackLifecycleWirePack(self.t, wire)
		for _, frame := range pack.Frames {
			packets = append(packets, bytes.Clone(frame.MessageBytes))
		}
		confirmed := pack.Nack || self.client.sendBuffer.Ack(self.peer, &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId}, 0)
		MessagePoolReturn(wire)
		if !confirmed {
			self.t.Fatal("the lane refused the peer's confirmation")
		}
	}
	return packets
}

// The close of an app's connection at a full lane leaves with the lane's next
// write, behind the data that waits there. Refused, it left when the app's tcp
// sent it again, and the connection stayed half open until then.
func TestAppsCloseLeavesAFullLaneWithItsNextWrite(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.acknowledged(1000)
		data := groupRecoveryPacket(1000, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000))
		if lane.offer(data) != 1 {
			t.Fatal("premise: the app's data found no place")
		}
		acknowledgements := lane.fillControls(2000)
		closing := groupRecoveryPacket(2000, 502, 64, tcpFlagAck|tcpFlagFin, nil)
		if lane.offer(closing) != 1 {
			t.Fatal("the full lane refused the app's close")
		}
		lane.unpark()
		lane.acknowledgeAll(data, acknowledgements[0], acknowledgements[1], closing)
	})
}

// The same for a reset. An app's tcp sends it once, so a refused one never came,
// and the server kept its end of the connection. It may pass data that no lane took,
// here the bytes 1000 to 2000, since it gives them up.
func TestAppsResetLeavesAFullLaneWithItsNextWrite(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.acknowledged(1000)
		acknowledgements := lane.fillControls(1000)
		reset := groupRecoveryPacket(2000, 502, 0, tcpFlagAck|tcpFlagRst, nil)
		if lane.offer(reset) != 1 {
			t.Fatal("the full lane refused the app's reset")
		}
		lane.unpark()
		lane.acknowledgeAll(acknowledgements[0], acknowledgements[1], reset)
	})
}

// A reset at an exit that does not carry the connection, as one that lost the race
// for it, keeps to the places: it is offered again by who sent it.
func TestAppsResetAtAnotherExitKeepsToThePlaces(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.acknowledged(1000)
		acknowledgements := lane.fillControls(1000)
		reset := groupRecoveryPacket(1000, 502, 0, tcpFlagAck|tcpFlagRst, nil)
		lane.update.client.Store(nil)
		if lane.update.sendAffinityControl(lane.selected, reset, 0) {
			t.Error("the full lane of another exit took the connection's reset")
		}
		lane.update.client.Store(lane.selected)
		if !lane.update.sendAffinityControl(lane.selected, reset, 0) {
			t.Error("the full lane of its own exit refused the connection's reset")
		}
		lane.unpark()
		lane.acknowledgeAll(acknowledgements[0], acknowledgements[1], reset)
	})
}

// A close does not pass data of its connection that the full lane refused: it is
// refused with it, and both leave in order when the app's tcp sends them again.
func TestAppsCloseDoesNotPassTheDataBeforeIt(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.acknowledged(1000)
		apps := lane.fill()
		// sent after the data that the lane has not taken
		acknowledgements := lane.fillControls(4000)
		// fill has the lane refuse the app's bytes 3000 to 4000
		last := groupRecoveryPacket(3000, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000))
		closing := groupRecoveryPacket(4000, 500, 64, tcpFlagAck|tcpFlagFin, nil)
		if lane.offer(closing) != 0 {
			t.Error("the full lane took the app's close without the data before it")
		}
		lane.unpark()
		lane.acknowledgeAll(apps[0], apps[1], acknowledgements[0], acknowledgements[1])
		if lane.offer(last) != 1 || lane.offer(closing) != 1 {
			t.Fatal("the lane refused the data and the close that the app sent again")
		}
		lane.acknowledgeAll(last, closing)
	})
}

// The same when a lane took later data and only a part before it is missing.
func TestAppsCloseDoesNotPassAGapInTheDataBeforeIt(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.acknowledged(1000)
		payload := bytes.Repeat([]byte{0x5a}, 1000)
		// the bytes 2000 to 3000 are missing
		data := [][]byte{groupRecoveryPacket(1000, 500, 64, tcpFlagAck, payload), groupRecoveryPacket(3000, 500, 64, tcpFlagAck, payload)}
		for index, packet := range data {
			if lane.offer(packet) != 1 {
				t.Fatalf("premise: the app's packet %d found no place", index)
			}
		}
		acknowledgements := lane.fillControls(4000)
		if lane.offer(groupRecoveryPacket(4000, 502, 64, tcpFlagAck|tcpFlagFin, nil)) != 0 {
			t.Error("the full lane took the app's close with a gap in the data before it")
		}
		lane.unpark()
		lane.acknowledgeAll(data[0], data[1], acknowledgements[0], acknowledgements[1])
	})
}

// The close of a connection whose data was all written, but not yet acknowledged
// by the server, waits beyond the places too: here at a lane that sleeps with two
// acknowledgements on their way and two more in its places.
func TestAppsCloseAfterItsWrittenDataLeavesAFullLane(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.acknowledged(1000)
		lane.unpark()
		sent := [][]byte{groupRecoveryPacket(1000, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000))}
		for index := range 4 {
			sent = append(sent, groupRecoveryPacket(2000, uint32(501+index), 64, tcpFlagAck, nil))
		}
		for index, packet := range sent {
			if lane.offer(packet) != 1 {
				t.Fatalf("premise: the app's packet %d found no place", index)
			}
			synctest.Wait()
		}
		if count := lane.sequence().protocolAdmission.count; len(lane.route) != 3 || count != 2 {
			t.Fatalf("premise: %d packets left and %d controls hold a place, want 3 and 2", len(lane.route), count)
		}
		closing := groupRecoveryPacket(2000, 504, 64, tcpFlagAck|tcpFlagFin, nil)
		if lane.offer(closing) != 1 {
			t.Fatal("the full lane refused the app's close")
		}
		lane.leaveInOrder(append(sent, closing)...)
	})
}

// The same for data that still waits for a place when the close comes.
func TestAppsCloseDoesNotPassDataThatWaitsForAPlace(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.acknowledged(1000)
		apps := lane.fill()
		// sent after the data that the lane has not taken
		acknowledgements := lane.fillControls(4000)
		last := groupRecoveryPacket(3000, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000))
		taken := make(chan int, 1)
		go func() { taken <- lane.offerTimeout(-1, last) }()
		synctest.Wait()
		if len(taken) != 0 {
			t.Fatal("premise: the app's last data did not wait for a place")
		}
		closing := groupRecoveryPacket(4000, 500, 64, tcpFlagAck|tcpFlagFin, nil)
		if lane.offer(closing) != 0 {
			t.Error("the full lane took the app's close before the data that waits")
		}
		lane.unpark()
		synctest.Wait()
		if count := <-taken; count != 1 {
			t.Fatal("the data that waited found no place")
		}
		if lane.offer(closing) != 1 {
			t.Fatal("the lane refused the close that the app sent again")
		}
		lane.acknowledgeAll(apps[0], apps[1], acknowledgements[0], acknowledgements[1], last, closing)
	})
}

// The lane has read its places and is about to read what waits beside them, a question
// of the tunnel, when a place comes free. An app's data takes it, and the end of its
// connection finds none and waits beside the places. The end leaves behind the data all
// the same: both come only after the lane has read what waits, or it reads both.
func TestAppsCloseStaysBehindDataThatComesAsTheLaneReads(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		reads := func() {}
		lane := newTunnelFullLaneWithSettings(t, nil, 0, func(settings *SendBufferSettings) {
			settings.betweenTunnelPackReadsForTest = func(sendSequenceId) { reads() }
		})
		lane.acknowledged(1000)
		data := func(sequence uint32) []byte {
			return groupRecoveryPacket(sequence, 500, 64, tcpFlagAck, bytes.Repeat([]byte{0x5a}, 1000))
		}
		first, second := data(1000), data(2000)
		closing := groupRecoveryPacket(3000, 500, 64, tcpFlagAck|tcpFlagFin, nil)
		if lane.offer(first) != 1 {
			t.Fatal("premise: the app's first packet found no place")
		}
		others := lane.fillControls(2000)
		admission := lane.sequence().packAdmission
		if taken, _, _ := admission.tryAcquire(sendSchedulingKey{}, false); !taken {
			t.Fatal("premise: the lane has no second place")
		}
		question := lane.packet(7000, tcpFlagAck, bytes.Repeat([]byte{0x11}, 108))
		if !lane.pump(question) || lane.sequence().tunnelPacks.Len() != 1 {
			t.Fatal("premise: the question does not wait beside the places")
		}
		others = append(others, question)
		took := make(chan int, 2)
		offer := func() {
			took <- lane.offer(second)
			took <- lane.offer(closing)
		}
		reads = sync.OnceFunc(func() {
			admission.release(sendSchedulingKey{})
			if reading := &lane.sequence().tunnelPacks.stateLock; reading.TryLock() {
				// nothing keeps them out between the two reads
				reading.Unlock()
				offer()
			} else {
				go offer()
			}
		})
		lane.unpark()
		if data, end := <-took, <-took; data != 1 || end != 1 {
			t.Fatalf("premise: the lane took %d packets of data and %d ends, want one of each", data, end)
		}
		written := slices.DeleteFunc(lane.takeWritten(), func(packet []byte) bool {
			return slices.ContainsFunc(others, func(other []byte) bool { return bytes.Equal(packet, other) })
		})
		if !slices.EqualFunc(written, [][]byte{first, second, closing}, bytes.Equal) {
			t.Errorf("%d packets of the app left, want its data and then its end", len(written))
		}
	})
}

// A new connect from the port of a reset connection stays behind the reset, also
// when it finds a place and the reset waits beyond the places: past it, the reset
// would end the new connection.
func TestAppsNextConnectStaysBehindTheResetBeforeIt(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		lane.acknowledged(1000)
		acknowledgements := lane.fillControls(1000)
		reset := groupRecoveryPacket(1000, 502, 0, tcpFlagAck|tcpFlagRst, nil)
		if lane.offer(reset) != 1 {
			t.Fatal("the full lane refused the app's reset")
		}
		// a connect with data takes a place for data, and both are free
		connect := groupRecoveryPacket(90000, 0, 64, tcpFlagSyn, []byte{1})
		if lane.offer(connect) != 1 {
			t.Fatal("premise: the connect found no place")
		}
		lane.unpark()
		lane.acknowledgeAll(acknowledgements[0], acknowledgements[1], reset, connect)
	})
}

// A close or a reset before the server's first acknowledgement is refused as before:
// what the server has is not known, and a connect that waits for its place is given
// up by the refused reset.
func TestAppsCloseBeforeTheServersFirstAnswerKeepsToThePlaces(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		lane := newTunnelFullLane(t, nil)
		// a sequence number that 0 is after, as tcp counts
		sequence := uint32(0x90000000)
		acknowledgements := lane.fillControls(sequence)
		if lane.offer(groupRecoveryPacket(sequence, 502, 64, tcpFlagAck|tcpFlagFin, nil)) != 0 {
			t.Error("the full lane took a close of a connection that the server has not answered")
		}
		if lane.offer(groupRecoveryPacket(sequence, 502, 0, tcpFlagAck|tcpFlagRst, nil)) != 0 {
			t.Error("the full lane took a reset of a connection that the server has not answered")
		}
		lane.unpark()
		lane.acknowledgeAll(acknowledgements...)
	})
}

// The closes that wait beyond the places are bounded, apart from the tunnel's
// packets, and count in the lane's ledger until they are written. One with data
// is an upload and keeps to the places, as does what closes nothing.
func TestAppsClosesAtAFullLaneAreBoundedAndCounted(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		lane := newTunnelFullLane(t, budget)
		lane.acknowledged(1000)
		sent := append(lane.fill(), lane.fillControls(3000)...)
		filledByteCount := budget.CountedByteCount()
		if lane.offer(groupRecoveryPacket(3000, 502, 64, tcpFlagAck|tcpFlagFin, []byte{1})) != 0 {
			t.Error("the full lane took a close with data")
		}
		if lane.offer(groupRecoveryPacket(3000, 502, 64, 0, nil)) != 0 {
			t.Error("the full lane took a packet that closes nothing")
		}
		for index := range tunnelPackMaxCount {
			closing := groupRecoveryPacket(3000, uint32(502+index), 64, tcpFlagAck|tcpFlagFin, nil)
			if lane.offer(closing) != 1 {
				t.Fatalf("the full lane refused close %d of %d", index+1, tunnelPackMaxCount)
			}
			sent = append(sent, closing)
		}
		if lane.offer(groupRecoveryPacket(3000, 502+tunnelPackMaxCount, 64, tcpFlagAck|tcpFlagFin, nil)) != 0 {
			t.Error("the full lane took more closes than the bound")
		}
		if counted := budget.CountedByteCount() - filledByteCount; counted < tunnelPackMaxCount*40 {
			t.Errorf("%d waiting closes count %d bytes", tunnelPackMaxCount, counted)
		}
		// the tunnel's packets have room of their own: its close is refused by
		// nothing the apps' closes hold
		tunnelClosing := lane.packet(7000, tcpFlagAck|tcpFlagFin, nil)
		if !lane.pump(tunnelClosing) {
			t.Error("the apps' closes took the room of the tunnel's packets")
		} else {
			sent = append(sent, tunnelClosing)
		}
		lane.unpark()
		lane.acknowledgeConnections(lane.packetsByConnection(sent)...)
		if closes, tunnel := lane.parent.closePackBound.count.Load(), lane.parent.tunnelPackBound.count.Load(); closes != 0 || tunnel != 0 {
			t.Errorf("%d closes and %d of the tunnel's packets still count as waiting", closes, tunnel)
		}
		// the lane keeps the index of its resend queue, which grew with them
		if counted, index := budget.CountedByteCount(), lane.indexByteCount(); counted != index {
			t.Errorf("the lane's ledger still counts %d bytes, want the %d of the resend queue's index", counted, index)
		}
	})
}
