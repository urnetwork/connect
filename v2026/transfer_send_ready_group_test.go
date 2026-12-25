// The apps' tcp packets under a root cut: tracked groups of the multi client,
// offered without waiting (transfer_send_ready_offer_test.go has the fixture).
package connect

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Offers one group of count packets of a tcp flow of its own, as the multi
// client's window client of the exit does. An accepted group is not proof that
// its packets are sent: they may still be dropped in the queue.
func (self *laneShareFixture) offerGroup(exit int, flow int, payloadByteCount int, count int, timeout time.Duration) bool {
	return self.offerGroupOf(nil, exit, flow, payloadByteCount, count, timeout)
}

// With tunnel, the group is one of its own connections, as a DNS question is.
func (self *laneShareFixture) offerGroupOf(tunnel *RemoteUserNatMultiClient, exit int, flow int, payloadByteCount int, count int, timeout time.Duration) bool {
	path := self.path(41000 + flow)
	channel := newPacketTransferTestChannel()
	channel.ctx, channel.client = context.Background(), self.exits[exit].receiver
	channel.args = &multiClientChannelArgs{Destination: RequireMultiHopId(self.exits[exit].sender.ClientId())}
	update := newMultiClientChannelUpdate(context.Background(), path)
	update.client.Store(channel)
	self.t.Cleanup(func() { update.Close() })
	group := &parsedPacketGroup{ipPath: path}
	if tunnel != nil {
		update.sequenceParent = tunnel
		group.marks |= groupMarkTunnel
	}
	for i := range count {
		packet := MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagAck, uint32(1+payloadByteCount*i), bytes.Repeat([]byte{0x5c}, payloadByteCount)))
		packetPath, payload, err := ParseIpPathWithPayload(packet)
		if err != nil {
			self.t.Errorf("parse a packet of the test: %v", err)
			return false
		}
		group.packets = append(group.packets, parsedPacket{packet: packet, ipPath: packetPath, payload: payload})
		group.byteCount += ByteCount(len(packet))
	}
	group.prepareCollapseAdmission(update)
	accepted, err := channel.SendGroupDetailedWithAck(group, timeout, true)
	if err != nil {
		self.t.Errorf("a group of %d packets ended with %v", count, err)
	}
	if !accepted {
		for i := range group.packets {
			MessagePoolReturn(group.packets[i].packet)
		}
	}
	return accepted
}

// The packets that reach the exits from now on.
func (self *laneShareFixture) countArrivals() *atomic.Int64 {
	arrived := &atomic.Int64{}
	for _, exit := range self.exits {
		exit.sender.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
			for _, frame := range frames {
				if frame.MessageType == protocol.MessageType_IpIpPacketToProvider {
					arrived.Add(1)
				}
			}
		})
	}
	return arrived
}

// The owners that stay hold a cut root full, and one sequence has nothing in
// flight. It took an app's tcp packets and then dropped each group that found no
// room, before the step that lets a next message pass the cut: a page's request
// was lost until the app sent it again, and that one too. The group now passes as
// the sequence's next message, a small one and an upload's, and its
// acknowledgement lets the next.
func TestPacketGroupPassesARootCutWithNothingInFlight(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const packetCount = 8
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(packetCount))
		limit := self.cutToWhatStays()
		arrived := self.countArrivals()
		want := int64(0)
		for i := range 10 {
			payloadByteCount, count := 120, 1
			if i%2 == 1 {
				payloadByteCount, count = 1240, packetCount
			}
			if !self.offerGroup(0, i, payloadByteCount, count, 0) {
				t.Fatalf("with nothing in flight the sequence refused group %d under the cut", i)
			}
			synctest.Wait()
			held := self.root.UsedByteCount()
			if held <= limit {
				t.Fatalf("group %d was taken and dropped", i)
			}
			if self.offerGroup(0, 100+i, 120, 1, 0) || self.root.UsedByteCount() != held {
				t.Fatalf("a second group passed the cut beside group %d", i)
			}
			self.carry()
			want += int64(count)
			if got := arrived.Load(); got != want {
				t.Fatalf("%d of %d packets arrived", got, want)
			}
			if used := self.root.UsedByteCount(); used != limit {
				t.Fatalf("%d are held after everything was acknowledged, want %d", used, limit)
			}
		}
		self.requireNoShare()
	})
}

// The bound of ready offers, with the apps' tcp groups.
func TestPacketGroupsStayWithinTheBoundUnderARootCut(t *testing.T) {
	requireReadyOffersWithinTheBound(t, true)
}

// Large packet groups come first and smaller ones after them, one sequence after
// another. What a large group holds until its acknowledgement was not in its share
// after the write, so the shares stayed within the allowance, and what was held did
// not.
func TestLargePacketGroupsStayWithinTheBoundUnderARootCut(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, largeCount := range []int{16, 32} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			const exitCount = 40
			self := newLaneShareFixture(t, exitCount, mib(16), mib(1), readyOfferSettings(16))
			self.cutToWhatStays()
			rest := self.root.HeldByteCount()
			large, refused := false, false
			for exit := range exitCount {
				letIn := false
				for _, packetCount := range []int{largeCount, 12, 8, 3, 1} {
					payloadByteCount := 1240
					if packetCount == 1 {
						payloadByteCount = 120
					}
					letIn = self.offerGroup(exit, exit, payloadByteCount, packetCount, 0)
					synctest.Wait()
					if letIn {
						large = large || packetCount == largeCount
						break
					}
				}
				refused = refused || !letIn
			}
			if !large || !refused {
				t.Fatal("premise: a large group is let in, and at the end not even a small one")
			}
			if held := self.root.HeldByteCount() - rest; nextMessageAllowanceByteCount < held {
				t.Errorf("groups of up to %d packets hold %d past the cut, want at most %d", largeCount, held, nextMessageAllowanceByteCount)
			}
			self.carry()
			if held := self.root.HeldByteCount(); held != rest {
				t.Errorf("%d are still held past the limit after everything was acknowledged", held-rest)
			}
			self.requireNoShare()
		})
	}
}

// The root is cut while forty sequences have nothing to do, so none of them
// knows, and each takes a group in: no offer had to ask for a share. Together
// they would hold several times the allowance. Each group now takes its share
// before it is written, for the message and for its place in the queue, and
// those that find none are dropped at once, as all were before.
func TestPacketGroupsQueuedBeforeTheCutIsSeenShareTheBound(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const exitCount, packetCount = 40, 8
		var write atomic.Pointer[chan struct{}]
		self := newLaneShareFixture(t, exitCount, mib(16), mib(1), readyOfferSettings(packetCount), func(phone bool, settings *ClientSettings) {
			if phone {
				settings.SendBufferSettings.beforeGroupRetainForTest = func() {
					if hold := write.Load(); hold != nil {
						<-*hold
					}
				}
			}
		})
		limit := self.cutUnseen()
		rest := self.root.HeldByteCount()
		arrived := self.countArrivals()
		hold := make(chan struct{})
		write.Store(&hold)
		for exit := range exitCount {
			if !self.offerGroup(exit, 0, 1240, packetCount, 0) {
				t.Fatalf("premise: exit %d saw the cut before its first group", exit)
			}
		}
		synctest.Wait()
		held := self.root.HeldByteCount() - rest
		write.Store(nil)
		close(hold)
		self.carry()
		t.Logf("[ready-offer] first groups after the cut: %d of %d packets arrived, held %d past the cut", arrived.Load(), exitCount*packetCount, held)
		if nextMessageAllowanceByteCount < held {
			t.Errorf("the groups hold %d past the cut, want at most %d", held, nextMessageAllowanceByteCount)
		}
		if got := arrived.Load(); got < 2*packetCount || got%packetCount != 0 {
			t.Errorf("%d packets arrived, want those of several whole groups", got)
		}
		if used := self.root.UsedByteCount(); used != limit {
			t.Errorf("%d are held after everything was acknowledged, want %d", used, limit)
		}
		self.requireNoShare()
	})
}

// A group is let in with its share, and small messages of senders that wait take
// all the rest before its sequence reserves it. How much of a group one message
// takes was settled only later: it reserved the least, gave the rest of its share
// back, and found no room when it needed the whole. It now reserves the whole
// message at once.
func TestPacketGroupKeepsItsShareUntilItIsWritten(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const packetCount = 8
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(packetCount))
		self.cutToWhatStays()
		arrived := self.countArrivals()
		others := make([]nextMessageTurn, 64)
		count := 0
		self.whenLetIn(0, func() {
			for full := false; !full && count < len(others); {
				if !self.root.tryReserveNextMessage(nextMessageSmallByteCount, &others[count], nil) {
					t.Error("premise: a small message did not pass")
					return
				}
				count++
				self.root.admissionLock.Lock()
				turns := &self.root.nextMessages
				full = nextMessageAllowanceByteCount <= turns.passedByteCount+turns.countedByteCount
				self.root.admissionLock.Unlock()
			}
		})
		if !self.offerGroup(0, 0, 1240, packetCount, 0) || count == 0 {
			t.Fatal("premise: the group was not let in past the cut")
		}
		self.carry()
		if got := arrived.Load(); got != packetCount {
			t.Errorf("%d of %d packets arrived", got, packetCount)
		}
		for i := range count {
			self.root.Release(nextMessageSmallByteCount)
			self.root.endNextMessage(&others[i])
		}
		self.requireNoShare()
	})
}

// Loses what each side has written by now: the exit has the message and the phone
// does not have its acknowledgement.
func (self *laneShareFixture) loseAcknowledgements() {
	synctest.Wait()
	for _, exit := range self.exits {
		for len(exit.receiverOut) != 0 {
			exit.senderIn <- <-exit.receiverOut
		}
		synctest.Wait()
		for len(exit.senderOut) != 0 {
			MessagePoolReturn(<-exit.senderOut)
		}
	}
	synctest.Wait()
}

// A packet group stays in memory until its message is acknowledged, and its part
// of the share ended when the message was written: other sequences took that part
// again, and together they held more than the allowance. Its share is now what it
// holds past the cut, for as long as it holds it: while its message is written
// again and again, and when only the first of its packets found room. Every end
// gives it back.
func TestPacketGroupKeepsItsShareUntilItIsAcknowledged(t *testing.T) {
	GetMessagePoolAggregateStats()
	most := DefaultSendBufferChunkSettings().H1KnownMaxFrames
	for _, ending := range []struct {
		name string
		run  func(self *laneShareFixture)
	}{
		{"it is acknowledged", func(self *laneShareFixture) { self.carry() }},
		{"it is not acknowledged in time", func(self *laneShareFixture) { time.Sleep(10 * time.Minute) }},
		{"its client closes", func(self *laneShareFixture) {
			self.exits[0].receiver.Cancel()
			self.exits[0].receiver.Close()
		}},
	} {
		for _, packetCount := range []int{1, most, most + 4} {
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(most))
				self.cutToWhatStays()
				_, laneZero := self.open(0)
				rest := self.root.HeldByteCount()
				if !self.offerGroup(0, 0, 1240, packetCount, 0) {
					t.Fatal("premise: the group was not let in past the cut")
				}
				synctest.Wait()
				first, _ := self.nextMessageShare()
				if held := self.root.HeldByteCount() - rest; held <= 0 || first != held {
					t.Errorf("%d packets hold %d past the cut and have a share of %d", packetCount, held, first)
				}
				for again := range uint64(3) {
					self.loseAcknowledgements()
					for wait := 0; laneZero.resendWriteCount.Load() <= again; wait++ {
						if wait == 60 {
							t.Fatal("premise: the message was not written again")
						}
						time.Sleep(time.Second)
						synctest.Wait()
					}
					// writing again can only free memory here
					share, _ := self.nextMessageShare()
					if held := self.root.HeldByteCount() - rest; held <= 0 || share < held || share != first {
						t.Errorf("%d packets that are written again hold %d past the cut and have a share of %d, after %d",
							packetCount, held, share, first)
					}
				}
				ending.run(self)
				synctest.Wait()
				if held := self.root.HeldByteCount(); rest < held {
					t.Errorf("%d packets still hold %d when %s", packetCount, held-rest, ending.name)
				}
				self.requireNoShare()
			})
		}
	}
}

// The first message of a sequence under a cut root: it has no route writer yet,
// so its carrier is not known. The group's message takes as much of it as the
// carrier allows, and not the least of any.
func TestPacketGroupPassesARootCutAsTheFirstMessage(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(1))
		arrived := self.countArrivals()
		self.root.SetTotalByteCount(self.root.UsedByteCount())
		packetCount := DefaultSendBufferChunkSettings().H1KnownMaxFrames
		if !self.offerGroup(0, 0, 1240, packetCount, 0) {
			t.Fatal("the first group was refused")
		}
		self.carry()
		if got := arrived.Load(); got != int64(packetCount) {
			t.Fatalf("%d of %d packets arrived", got, packetCount)
		}
		self.requireNoShare()
	})
}

// Only a cut of the root is passed, or of a part of it that has owners of its
// own: it takes room from all of them at once. The limit of a single owner, such
// as the client's own for what it has in flight, holds for a next message too:
// none passes it with nothing in flight, not a ready offer, not a packet group
// and not a message that waits. With room below that limit all three pass the
// cut of the root.
func TestNextMessagesStayWithinTheirOwnersLimitUnderARootCut(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 3, mib(4), kib(400), readyOfferSettings(1))
		self.cutToWhatStays()
		arrived := self.countArrivals()
		total, limit := self.resend.TotalByteCount(), self.resend.UsedByteCount()
		self.resend.SetTotalByteCount(limit)
		waited := make(chan bool, 1)
		send := func() {
			self.offer(0, 1, 120, 1, func(error) {})
			self.offerGroup(1, 1, 120, 1, 0)
			synctest.Wait()
		}
		send()
		go func() { waited <- self.sendRequest(2, 0, time.Minute) }()
		self.carry()
		if used, count := self.resend.UsedByteCount(), arrived.Load(); used != limit || count != 0 {
			t.Fatalf("next messages hold %d of their owner's limit of %d, and %d arrived", used, limit, count)
		}
		self.resend.SetTotalByteCount(total)
		synctest.Wait()
		self.carry()
		send()
		self.carry()
		if !<-waited {
			t.Fatal("the message that waited was refused")
		}
		// the first offer and group may have waited in the queue as well
		if count := arrived.Load(); count < 3 {
			t.Fatalf("%d messages passed the root's cut below their owner's limit, want all three", count)
		}
		if used := self.resend.UsedByteCount(); used != limit {
			t.Fatalf("%d are held after everything was acknowledged, want %d", used, limit)
		}
		self.requireNoShare()
	})
}

// While a group that passed the cut is being written, its sequence takes no
// other one in: that one would find no room and be dropped, though its sender was
// told it was taken.
func TestPacketGroupIsRefusedBesideOneThatPassesTheCut(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		var beside atomic.Pointer[func()]
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(1), func(phone bool, settings *ClientSettings) {
			if phone {
				settings.SendBufferSettings.beforeGroupRetainForTest = func() {
					if offer := beside.Swap(nil); offer != nil {
						(*offer)()
					}
				}
			}
		})
		self.cutToWhatStays()
		arrived := self.countArrivals()
		written, taken := false, false
		offer := func() {
			written = true
			taken = self.offerGroup(0, 1, 120, 1, 0)
		}
		beside.Store(&offer)
		if !self.offerGroup(0, 0, 120, 1, 0) {
			t.Fatal("premise: the first group was refused")
		}
		self.carry()
		if !written || arrived.Load() != 1 {
			t.Fatalf("premise: the first group was not written, %d packets arrived", arrived.Load())
		}
		if taken {
			t.Fatal("a second group was taken beside the first and dropped")
		}
		self.requireNoShare()
	})
}

// A sender waits behind a message in flight. Its acknowledgement lets the sender
// pass the cut before its group is in the queue, with the least that a message
// can hold. The sequence can take the group in before it sees that nobody waits
// any more, and still has that reservation: the group needs more, a large one and
// a small one, and what was reserved first is given back.
func TestWaitingPacketGroupGivesBackWhatItReservedFirst(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const packetCount = 8
		var waits atomic.Bool
		heldCount := 0
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(packetCount), func(phone bool, settings *ClientSettings) {
			if phone {
				// On the send loop, which owns its reservation. When the loop saw
				// first that nobody waits, it has made it again here.
				settings.SendBufferSettings.beforeGroupDequeueForTest = func(sequence *SendSequence) {
					if !waits.Swap(false) {
						return
					}
					if sequence.resendMemoryGrant == 0 {
						least := (&sendItem{}).retainedMemoryByteCount(sequence.retainedSendFrameByteCount(0, 0), 0, sequence.sendBufferSettings.ProtocolVersion < 2)
						if sequence.resendQueue.budget.tryReserveNextMessage(least, &sequence.nextMessageTurn, nil) {
							sequence.resendMemoryGrant = least
						}
					}
					if 0 < sequence.resendMemoryGrant {
						heldCount++
					}
				}
			}
		})
		limit := self.cutToWhatStays()
		arrived := self.countArrivals()
		want := int64(0)
		for i := range 4 {
			count := packetCount
			if i%2 == 1 {
				count = 1
			}
			if !self.offerGroup(0, 100+i, 120, 1, 0) {
				t.Fatalf("premise: small group %d was refused", i)
			}
			synctest.Wait()
			taken := make(chan bool, 1)
			waits.Store(true)
			go func() { taken <- self.offerGroup(0, i, 1240, count, time.Minute) }()
			synctest.Wait()
			if len(taken) != 0 {
				t.Fatalf("premise: group %d did not wait", i)
			}
			self.carry()
			if !<-taken {
				t.Fatalf("waiting group %d was refused", i)
			}
			self.carry()
			want += int64(1 + count)
			if got := arrived.Load(); got != want {
				t.Fatalf("%d of %d packets arrived", got, want)
			}
			if used := self.root.UsedByteCount(); used != limit {
				t.Fatalf("%d are held after everything was acknowledged, want %d", used, limit)
			}
			self.requireNoShare()
			if heldCount != i+1 {
				t.Fatalf("premise: the sequence held nothing when it took group %d in", i)
			}
		}
	})
}

// A message that cannot wait takes no turn from those that do. Once nobody
// waits it passes.
func TestLargePacketGroupDoesNotPassThoseThatWait(t *testing.T) {
	budget := NewTransferMemoryBudget(mib(4))
	budget.SetTotalByteCount(kib(1))
	var inFlight, waiting, group nextMessageTurn
	var claim nextMessageClaim
	if !budget.tryReserveNextMessage(kib(200), &inFlight, nil) || budget.tryReserveNextMessage(kib(100), &waiting, nil) {
		t.Fatal("premise: the second large message has to wait for the first")
	}
	if budget.tryPassNextMessage(kib(20), kib(10), &group, &claim) {
		t.Fatal("a large group passed ahead of a message that waits")
	}
	budget.Release(kib(200))
	budget.endNextMessage(&inFlight)
	if !budget.tryReserveNextMessage(kib(100), &waiting, nil) {
		t.Fatal("the message that waited did not pass")
	}
	if !budget.tryPassNextMessage(kib(20), kib(10), &group, &claim) {
		t.Fatal("the group was refused with nobody in line")
	}
}

// A group's offer is let in with a share, and others fill the allowance and wait
// in line before its sequence reserves the message. It has its share, so it
// passes, and everything stays counted once.
func TestLargePacketGroupPassesWithTheShareOfItsOffer(t *testing.T) {
	budget := NewTransferMemoryBudget(mib(4))
	budget.SetTotalByteCount(kib(1))
	var inFlight, waiting, group nextMessageTurn
	var claim nextMessageClaim
	if !budget.tryClaimNextMessage(kib(60), kib(40), &claim) {
		t.Fatal("premise: the offer was refused")
	}
	if !budget.tryReserveNextMessage(kib(150), &inFlight, nil) || budget.tryReserveNextMessage(kib(50), &waiting, nil) {
		t.Fatal("premise: the second message has to wait beside the offer's share")
	}
	if !budget.tryPassNextMessage(kib(50), kib(40), &group, &claim) {
		t.Fatal("the group lost its share to those that came later")
	}
	if turns := &budget.nextMessages; turns.passedByteCount != kib(150+50) || turns.countedByteCount != kib(40) {
		t.Fatalf("messages count %d and queued packets %d", turns.passedByteCount, turns.countedByteCount)
	}
}
