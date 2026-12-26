// Ready offers under a root cut: a sender that does not wait, as the apps'
// packet readers do not. Real clients on controlled routes in virtual time; no
// time passes in these tests, so nothing is delivered by a retransmission.
package connect

import (
	"bytes"
	"context"
	"encoding/pem"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Opens lane zero of every exit and cuts the root to what is then held for
// good: the standing owners' bytes and the envelopes of the lanes zero.
func (self *laneShareFixture) cutUnseen() (limit ByteCount) {
	self.t.Helper()
	for exit := range self.exits {
		self.request(exit, 0)
	}
	self.carry()
	self.requireDelivered(len(self.exits))
	limit = self.root.UsedByteCount()
	self.root.SetTotalByteCount(limit)
	return limit
}

// One more offer of each exit shows its sequence the cut: a sequence with
// nothing to do learns of it only with its next message.
func (self *laneShareFixture) cutToWhatStays() (limit ByteCount) {
	self.t.Helper()
	limit = self.cutUnseen()
	for exit := range self.exits {
		if !self.offer(exit, 0, 120, 1, func(error) {}) {
			self.t.Fatalf("exit %d refused the first offer after the cut", exit)
		}
	}
	self.carry()
	self.requireDelivered(2 * len(self.exits))
	if used := self.root.UsedByteCount(); used != limit {
		self.t.Fatalf("%d are held at rest, want %d", used, limit)
	}
	return limit
}

// Offers one message of count packets of a flow of its own, and does not wait.
func (self *laneShareFixture) offer(exit int, flow int, payloadByteCount int, count int, acknowledged func(error), opts ...any) bool {
	path := self.path(41000 + flow)
	packets := make([][]byte, count)
	for i := range packets {
		packets[i] = ipOosTcpPacketSequence(path, tcpFlagAck, uint32(1+payloadByteCount*i), bytes.Repeat([]byte{0x5b}, payloadByteCount))
	}
	return self.send(exit, packets, acknowledged, 0, append(opts, scheduleIpFlow(path))...)
}

// Runs letIn at each offer that the exit lets in, before its packet is queued.
func (self *laneShareFixture) whenLetIn(exit int, letIn func()) *SendSequence {
	_, laneZero := self.open(exit)
	laneZero.nextMessageOfferForTest = func(taken bool) {
		if taken {
			letIn()
		}
	}
	return laneZero
}

// Nothing that a ready offer let in is held any more.
func (self *laneShareFixture) requireNoShare() {
	self.t.Helper()
	self.root.admissionLock.Lock()
	defer self.root.admissionLock.Unlock()
	if turns := &self.root.nextMessages; turns.passedByteCount != 0 || turns.countedByteCount != 0 || len(turns.waiting) != 0 {
		self.t.Fatalf("large messages keep a share of %d, small and queued ones %d, and %d wait",
			turns.passedByteCount, turns.countedByteCount, len(turns.waiting))
	}
}

// The apps' sequences queue what a sender that does not wait offers, so none is
// refused because Run is in a pass, and an upload's packets share a message.
func readyOfferSettings(packetCount int) func(phone bool, settings *ClientSettings) {
	return func(phone bool, settings *ClientSettings) {
		send := settings.SendBufferSettings
		send.SequenceBufferSize = 32
		send.ChunkSettings.SharedMaxFrames = packetCount
		send.ChunkSettings.SharedMaxMessageByteCount = ByteCount(packetCount) * DefaultMtu
	}
}

// The owners that stay hold a cut root full, and one sequence has nothing in
// flight. It refused every ready offer from then on, for as long as they kept
// it: only a sender that waited could pass the cut. The apps' packets never
// wait, so an app's packet was lost until its own timeout, and the next one
// too. One offer now passes at a time, and its acknowledgement lets the next.
func TestReadyOfferPassesARootCutWithNothingInFlight(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 1, mib(4), kib(400))
		limit := self.cutToWhatStays()
		var acknowledgedCount atomic.Int64
		offer := func(flow int) bool {
			accepted := self.offer(0, flow, 120, 1, func(err error) {
				if err == nil {
					acknowledgedCount.Add(1)
				}
			})
			synctest.Wait()
			return accepted
		}
		for i := range 10 {
			if !offer(i) {
				t.Fatalf("with nothing in flight the sequence refused offer %d under the cut", i)
			}
			if used := self.root.UsedByteCount(); used <= limit || limit+nextMessageSmallByteCount < used {
				t.Fatalf("offer %d holds %d beside %d", i, used-limit, limit)
			}
			held := self.root.UsedByteCount()
			if offer(100+i) || self.root.UsedByteCount() != held {
				t.Fatalf("a second offer passed the cut beside offer %d", i)
			}
			self.carry()
			if count := acknowledgedCount.Load(); count != int64(i+1) {
				t.Fatalf("%d of %d offers were acknowledged", count, i+1)
			}
			if used := self.root.UsedByteCount(); used != limit {
				t.Fatalf("%d are held after everything was acknowledged, want %d", used, limit)
			}
		}
		self.requireDelivered(2 + 10)
	})
}

// An offer is let in, and its sequence makes a pass before the packet is in the
// queue. The sequence saw an empty queue and let a second one in beside it. The
// second one is now refused, and the acknowledgement of the first opens the door
// again.
func TestReadyOfferClosesTheDoorUntilItIsQueued(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(1))
		self.cutToWhatStays()
		var acknowledged atomic.Int64
		count := func(err error) {
			if err == nil {
				acknowledged.Add(1)
			}
		}
		letIn, goOn := make(chan struct{}), make(chan struct{})
		var isLetIn atomic.Bool
		sequence := self.whenLetIn(0, func() {
			if isLetIn.CompareAndSwap(false, true) {
				close(letIn)
				<-goOn
			}
		})
		first := make(chan bool, 1)
		go func() { first <- self.offer(0, 0, 120, 1, count) }()
		select {
		case <-letIn:
		case accepted := <-first:
			t.Fatalf("premise: the first offer did not pass the cut, accepted=%t", accepted)
		}
		sequence.notifyRetainedAdmissionDemand()
		synctest.Wait()
		if self.offer(0, 1, 120, 1, count) {
			t.Error("a second offer was let in while the first was not queued yet")
		}
		close(goOn)
		if !<-first {
			t.Fatal("the offer that was let in was refused")
		}
		self.carry()
		if !self.offer(0, 2, 120, 1, count) {
			t.Fatal("the next offer was refused after the first was acknowledged")
		}
		self.carry()
		if got := acknowledged.Load(); !t.Failed() && got != 2 {
			t.Fatalf("%d of 2 messages were acknowledged", got)
		}
		self.requireNoShare()
	})
}

// Two offers find the door open. While the first one has its share but has not
// taken the door, the second one takes it. The first is refused and gives its
// share back; a refused packet is never seen again, so nothing else would.
func TestReadyOfferThatLosesTheDoorGivesItsShareBack(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(8))
		self.cutToWhatStays()
		_, sequence := self.open(0)
		first, second := true, false
		sequence.nextMessageOfferForTest = func(taken bool) {
			if first {
				first = false
				second = self.offer(0, 1, 120, 1, func(error) {})
			}
		}
		if self.offer(0, 0, 1240, 8, func(error) {}) {
			t.Error("two offers passed one door")
		}
		if first || !second {
			t.Fatal("premise: the second offer did not take the door first")
		}
		self.carry()
		self.requireNoShare()
	})
}

// An offer is let in and then refused, because its sequence is in a pass and has
// no queue. The door opens again without any other event, and the share of the
// refused message is free.
func TestReadyOfferRefusedAfterItWasLetInOpensTheDoor(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		var hold atomic.Bool
		held, goOn := make(chan struct{}), make(chan struct{})
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(8), func(phone bool, settings *ClientSettings) {
			if phone {
				settings.SendBufferSettings.SequenceBufferSize = 0
				settings.SendBufferSettings.beforeResendCapacityWaitForTest = func(sendSequenceId) {
					if hold.CompareAndSwap(true, false) {
						held <- struct{}{}
						<-goOn
					}
				}
			}
		})
		self.cutToWhatStays()
		letInCount := 0
		sequence := self.whenLetIn(0, func() { letInCount++ })
		hold.Store(true)
		sequence.notifyRetainedAdmissionDemand()
		<-held
		if accepted := self.offer(0, 0, 1240, 8, func(error) {}); accepted || letInCount != 1 {
			t.Errorf("premise: let in %d offers, and accepted=%t", letInCount, accepted)
		}
		close(goOn)
		synctest.Wait()
		self.requireNoShare()
		var acknowledged atomic.Int64
		if !self.offer(0, 1, 1240, 8, func(err error) {
			if err == nil {
				acknowledged.Add(1)
			}
		}) {
			t.Fatal("the door stayed closed after an offer that was refused")
		}
		self.carry()
		if acknowledged.Load() != 1 {
			t.Fatal("the message was not acknowledged")
		}
		self.requireNoShare()
	})
}

// The caller of an offer is cancelled after it was let in and before its packet
// is queued. The door opens again and the share is free, whatever became of the
// packet.
func TestReadyOfferOfACancelledCallerOpensTheDoor(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(8))
		self.cutToWhatStays()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self.whenLetIn(0, cancel)
		for i := range 3 {
			if accepted := self.offer(0, i, 1240, 8, func(error) {}, Ctx(ctx)); accepted != (i == 0) {
				t.Errorf("offer %d of the cancelled caller: accepted=%t", i, accepted)
			}
			self.carry()
			self.requireNoShare()
		}
		var acknowledged atomic.Int64
		if !self.offer(0, 3, 1240, 8, func(err error) {
			if err == nil {
				acknowledged.Add(1)
			}
		}) {
			t.Fatal("the door stayed closed after the offer of a cancelled caller")
		}
		self.carry()
		if acknowledged.Load() != 1 {
			t.Fatal("the message was not acknowledged")
		}
		self.requireNoShare()
	})
}

// The client of an exit closes, as when the exit is removed: one after its offer
// was let in and before the packet is queued, one while the packet is queued,
// and one while the message is in flight. Each gives its share back, which the
// other exits' offers need.
func TestReadyOffersOfClosedClientsGiveTheirShareBack(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		var hold atomic.Bool
		held, goOn := make(chan struct{}), make(chan struct{})
		self := newLaneShareFixture(t, 4, mib(4), kib(400), readyOfferSettings(8), func(phone bool, settings *ClientSettings) {
			if phone {
				settings.SendBufferSettings.beforeResendCapacityWaitForTest = func(sendSequenceId) {
					if hold.CompareAndSwap(true, false) {
						held <- struct{}{}
						<-goOn
					}
				}
			}
		})
		self.cutToWhatStays()
		var closing sync.WaitGroup
		closeClient := func(exit int) {
			client := self.exits[exit].receiver
			client.Cancel()
			closing.Add(1)
			go func() {
				defer closing.Done()
				client.Close()
			}()
			synctest.Wait()
		}

		// The closed clients give their own memory back, so the root is cut again.
		letInCount := 0
		cutAgain := func(exit int, letIn func()) *SendSequence {
			self.root.SetTotalByteCount(self.root.UsedByteCount())
			sequence := self.whenLetIn(exit, func() {
				letInCount++
				letIn()
			})
			sequence.notifyRetainedAdmissionDemand()
			synctest.Wait()
			return sequence
		}
		offer := func(exit int) bool { return self.offer(exit, 0, 1240, 8, func(error) {}) }

		// Not queued yet. A closing sequence takes no more packets, and then waits
		// for the offers that are on their way into it.
		_, closed := self.open(0)
		cutAgain(0, func() {
			self.exits[0].receiver.Cancel()
			closed.packAdmission.close()
		})
		if offer(0) || letInCount != 1 {
			t.Errorf("premise: the closing sequence let in %d offers, want one that it does not queue", letInCount)
		}
		closeClient(0)
		self.requireNoShare()

		// queued, and its sequence is in a pass
		sequence := cutAgain(1, func() {})
		hold.Store(true)
		sequence.notifyRetainedAdmissionDemand()
		<-held
		if !offer(1) || letInCount != 2 {
			t.Errorf("premise: %d offers were let in, want the second queued", letInCount)
		}
		closeClient(1)
		close(goOn)
		synctest.Wait()
		self.requireNoShare()

		// in flight
		cutAgain(2, func() {})
		if !offer(2) || letInCount != 3 {
			t.Errorf("premise: %d offers were let in, want the third in flight", letInCount)
		}
		synctest.Wait()
		closeClient(2)
		closing.Wait()
		synctest.Wait()
		self.requireNoShare()

		cutAgain(3, func() {})
		if !offer(3) || letInCount != 4 {
			t.Fatalf("%d offers were let in, want the last exit's as well", letInCount)
		}
		self.carry()
		self.requireNoShare()
	})
}

// Fourteen exits get an offer of eight full packets each. None of the packets is
// queued before every offer is let in or refused, and no message is written
// before every sequence has reserved its own. Each offer found the allowance
// free, so all were let in, and those without a turn waited in the queues beside
// the ones that had it. What is let in now takes its share at once, for the
// message and for its place in the queue, and the rest is refused. The next
// round lets in as many.
func TestLargeReadyOffersTakeTheirShareWhenTheyAreLetIn(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const exitCount, packetCount = 14, 8
		var write atomic.Pointer[chan struct{}]
		self := newLaneShareFixture(t, exitCount, mib(8), mib(1), readyOfferSettings(packetCount), func(phone bool, settings *ClientSettings) {
			if phone {
				settings.SendBufferSettings.beforeGroupRetainForTest = func() {
					if hold := write.Load(); hold != nil {
						<-*hold
					}
				}
			}
		})
		self.cutToWhatStays()
		rest := self.root.HeldByteCount()
		var letInCounts [2]int64
		for round := range letInCounts {
			hold := make(chan struct{})
			write.Store(&hold)
			var decided, offers sync.WaitGroup
			var letIn, acknowledged atomic.Int64
			decided.Add(exitCount)
			for exit := range exitCount {
				self.whenLetIn(exit, func() {
					letIn.Add(1)
					decided.Done()
					decided.Wait()
				})
				offers.Add(1)
				go func() {
					defer offers.Done()
					if !self.offer(exit, 0, 1240, packetCount, func(err error) {
						if err == nil {
							acknowledged.Add(1)
						}
					}) {
						decided.Done()
					}
				}()
			}
			offers.Wait()
			synctest.Wait()
			held := self.root.HeldByteCount() - rest
			t.Logf("[ready-offer] round %d let in %d of %d large offers, which hold %d past the cut", round, letIn.Load(), exitCount, held)
			if nextMessageAllowanceByteCount < held {
				t.Errorf("%d large offers hold %d past the cut, want at most %d", letIn.Load(), held, nextMessageAllowanceByteCount)
			}
			write.Store(nil)
			close(hold)
			self.carry()
			if acknowledged.Load() != letIn.Load() {
				t.Fatalf("%d of %d messages were acknowledged", acknowledged.Load(), letIn.Load())
			}
			self.requireNoShare()
			letInCounts[round] = letIn.Load()
		}
		if letInCounts[0] < 2 || letInCounts[0] != letInCounts[1] {
			t.Fatalf("the rounds let in %v offers", letInCounts)
		}
	})
}

// A large message waits in line for its turn. A large offer that would fit
// beside those in flight is refused: it came later. Once nobody waits it is let
// in.
func TestLargeReadyOfferIsNotLetInAheadOfThoseThatWait(t *testing.T) {
	budget := NewTransferMemoryBudget(mib(4))
	budget.SetTotalByteCount(kib(1))
	var inFlight, waiting nextMessageTurn
	var claim nextMessageClaim
	if !budget.tryReserveNextMessage(kib(200), &inFlight, nil) || budget.tryReserveNextMessage(kib(100), &waiting, nil) {
		t.Fatal("premise: the second large message has to wait for the first")
	}
	if budget.tryClaimNextMessage(kib(20), kib(10), &claim) {
		t.Fatal("a large offer was let in ahead of a message that waits")
	}
	budget.Release(kib(200))
	budget.endNextMessage(&inFlight)
	if !budget.tryReserveNextMessage(kib(100), &waiting, nil) {
		t.Fatal("the message that waited did not pass")
	}
	if !budget.tryClaimNextMessage(kib(20), kib(10), &claim) {
		t.Fatal("the offer was refused with nobody in line")
	}
}

// A large offer is let in, and others fill the allowance and wait in line before
// its sequence reserves the message. It had its turn, so it passes ahead of
// them.
func TestLargeReadyOfferKeepsItsTurn(t *testing.T) {
	budget := NewTransferMemoryBudget(mib(4))
	budget.SetTotalByteCount(kib(1))
	var inFlight, waiting, offered nextMessageTurn
	var claim nextMessageClaim
	if !budget.tryClaimNextMessage(kib(60), kib(40), &claim) {
		t.Fatal("premise: the offer was refused")
	}
	if !budget.tryReserveNextMessage(kib(150), &inFlight, nil) || budget.tryReserveNextMessage(kib(50), &waiting, nil) {
		t.Fatal("premise: the second message has to wait beside the offer's share")
	}
	if !budget.tryReserveNextMessage(kib(60), &offered, &claim) {
		t.Fatal("the offer's message lost its turn to one that came later")
	}
}

// A contract as the platform signs it, with the certificate of the exit.
func certifiedContractForTest(t *testing.T) *protocol.Contract {
	certificate, err := generateSequenceTlsCertificate()
	if err != nil {
		t.Fatal(err)
	}
	chain := [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]})}
	expiration := time.Now().UnixMilli()
	stored, err := proto.Marshal(&protocol.StoredContract{ContractId: NewId().Bytes(), TransferByteCount: uint64(mib(1024)),
		SourceId: NewId().Bytes(), DestinationId: NewId().Bytes(), ExpirationTimeUnixMilli: &expiration, ProvideTlsCertificate: chain,
		DestinationClientPublicKey: make([]byte, 32), DestinationClientKeySignedTlsCertificate: make([]byte, 64)})
	if err != nil {
		t.Fatal(err)
	}
	return &protocol.Contract{StoredContractBytes: stored, StoredContractHmac: make([]byte, 32), ProvideMode: protocol.ProvideMode_Public,
		ProvideTlsCertificate: chain, DestinationClientPublicKey: make([]byte, 32), DestinationClientKeySignedTlsCertificate: make([]byte, 64)}
}

// The contract of a sequence can change after an offer was let in, so the offer
// counts one even when its sequence has none prepared: its share is never less
// than with a contract that carries a certificate, whatever the size of the
// packet.
func TestReadyOfferCountsAContractThatComesLater(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(1))
		self.cutToWhatStays()
		var share ByteCount
		sequence := self.whenLetIn(0, func() {
			self.root.admissionLock.Lock()
			defer self.root.admissionLock.Unlock()
			share = self.root.nextMessages.countedByteCount
		})
		offer := func(payloadByteCount int) ByteCount {
			share = 0
			if !self.offer(0, 0, payloadByteCount, 1, func(error) {}) || share == 0 {
				t.Fatalf("premise: the offer of %d bytes was not let in past the cut, share %d", payloadByteCount, share)
			}
			self.carry()
			return share
		}
		contractByteCount := int64(proto.Size(certifiedContractForTest(t)))
		if int64(nextMessageContractByteCount) < contractByteCount {
			t.Fatalf("a contract with a certificate has %d bytes, and an offer counts %d", contractByteCount, nextMessageContractByteCount)
		}
		more := false
		for payloadByteCount := 40; payloadByteCount <= 1240; payloadByteCount += 40 {
			sequence.preparedContractByteCount.Store(contractByteCount)
			known := offer(payloadByteCount)
			sequence.preparedContractByteCount.Store(0)
			if later := offer(payloadByteCount); later < known {
				t.Fatalf("an offer of %d bytes counts %d before its contract, and %d with it", payloadByteCount, later, known)
			}
			more = more || nextMessageSmallByteCount/2 < known
		}
		if !more {
			t.Fatal("premise: no packet needs a larger buffer with the contract")
		}
	})
}

// Forty exits, eight flows on each, and all of them offer at once while the
// owners that stay hold a cut root full: single small packets, uploads of three,
// eight and twelve full packets, and all sizes at once. Twelve is the most that
// fits the largest message of an H1 carrier. At most one message of
// each exit is let in, and all of them together, in the queues and in flight,
// stay within the allowance; the rest is refused at once. That holds as well
// when the exits offer one after another, each after the last message was
// written. All that was let in is delivered and gives its bytes back.
func TestReadyOffersStayWithinTheBoundUnderARootCut(t *testing.T) {
	requireReadyOffersWithinTheBound(t, false)
}

func requireReadyOffersWithinTheBound(t *testing.T, groups bool) {
	t.Helper()
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const exitCount, flowCount = 40, 8
		self := newLaneShareFixture(t, exitCount, mib(16), mib(1), readyOfferSettings(16))
		limit := self.cutToWhatStays()
		rest := self.root.HeldByteCount()
		arrived := self.countArrivals()
		type size struct{ payloadByteCount, count int }
		round := func(together bool, sizes ...size) {
			t.Helper()
			var letIn [exitCount]atomic.Int64
			var acknowledged, peak, packets atomic.Int64
			before := arrived.Load()
			measure := func() {
				held := int64(self.root.HeldByteCount() - rest)
				for {
					most := peak.Load()
					if held <= most || peak.CompareAndSwap(most, held) {
						return
					}
				}
			}
			var offers sync.WaitGroup
			for exit := range exitCount {
				self.whenLetIn(exit, measure)
				for flow := range flowCount {
					offers.Add(1)
					go func() {
						defer offers.Done()
						size := sizes[(exit+flow)%len(sizes)]
						if groups {
							if self.offerGroup(exit, flow, size.payloadByteCount, size.count, 0) {
								letIn[exit].Add(1)
								// One message takes eight of them on this carrier. The rest
								// find no room beside it, as before.
								packets.Add(int64(min(size.count, DefaultSendBufferChunkSettings().H1KnownMaxFrames)))
								acknowledged.Add(1)
							}
						} else if self.offer(exit, flow, size.payloadByteCount, size.count, func(err error) {
							if err == nil {
								acknowledged.Add(1)
							} else {
								t.Errorf("a message of %d packets of %d bytes ended with %v", size.count, size.payloadByteCount, err)
							}
						}) {
							letIn[exit].Add(1)
							packets.Add(int64(size.count))
						}
						measure()
					}()
				}
				if !together {
					synctest.Wait()
				}
			}
			offers.Wait()
			synctest.Wait()
			// nothing is acknowledged yet
			measure()
			total := int64(0)
			for exit := range exitCount {
				if 1 < letIn[exit].Load() {
					t.Errorf("exit %d let in %d offers", exit, letIn[exit].Load())
				}
				total += letIn[exit].Load()
			}
			t.Logf("[ready-offer] groups=%t together=%t sizes=%v offered=%d let in=%d peak=%d allowance=%d", groups, together, sizes, exitCount*flowCount, total, peak.Load(), nextMessageAllowanceByteCount)
			if total == 0 || int64(nextMessageAllowanceByteCount) < peak.Load() {
				t.Errorf("%d offers hold %d past the cut, want at most %d", total, peak.Load(), nextMessageAllowanceByteCount)
			}
			self.carry()
			if acknowledged.Load() != total || self.root.UsedByteCount() != limit || self.root.HeldByteCount() != rest {
				t.Fatalf("%d of %d were acknowledged, and %d are held past the limit", acknowledged.Load(), total, self.root.HeldByteCount()-rest)
			}
			if got := arrived.Load() - before; got != packets.Load() {
				t.Errorf("%d of %d packets arrived", got, packets.Load())
			}
			self.requireNoShare()
		}
		small, three, eight, twelve := size{120, 1}, size{1240, 3}, size{1240, 8}, size{1240, 12}
		for _, together := range []bool{true, false} {
			round(together, small)
			round(together, three)
			round(together, eight)
			round(together, twelve)
			round(together, small, three, eight, twelve)
		}
	})
}
