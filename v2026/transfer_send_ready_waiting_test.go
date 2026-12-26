// Ready offers beside senders that wait under a root cut, and sequences that
// close while they hold a share or a turn.
package connect

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Sends an upload of packetCount full packets that waits for its turn.
func (self *laneShareFixture) waitingUpload(exit int, packetCount int, timeout time.Duration, acknowledged func(error)) {
	packets := make([][]byte, packetCount)
	for i := range packets {
		packets[i] = ipOosTcpPacketSequence(self.path(41000), tcpFlagAck, uint32(1+1240*i), make([]byte, 1240))
	}
	if !self.send(exit, packets, acknowledged, timeout, scheduleIpFlow(self.path(41000))) {
		self.t.Errorf("the upload of exit %d was refused", exit)
	}
}

func (self *laneShareFixture) waitingCount() int {
	self.root.admissionLock.Lock()
	defer self.root.admissionLock.Unlock()
	return len(self.root.nextMessages.waiting)
}

// Offers fill their allowance first, and then the apps' uploads wait for theirs.
// An upload heeds only other large messages, or offers that keep coming could
// keep it out. So each kind stays within its allowance, and both together within
// twice of it.
func TestWaitingUploadsHaveAnAllowanceOfTheirOwnBesideReadyOffers(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const exitCount, packetCount, uploadCount = 60, 8, 20
		self := newLaneShareFixture(t, exitCount, mib(20), mib(1), readyOfferSettings(packetCount))
		self.cutToWhatStays()
		rest := self.resend.UsedByteCount()
		// one small packet for each exit that has no upload
		letInCount := 0
		for exit := uploadCount; exit < exitCount; exit++ {
			if self.offer(exit, 0, 120, 1, func(error) {}) {
				letInCount++
			}
		}
		synctest.Wait()
		offers := self.resend.UsedByteCount() - rest
		if letInCount == exitCount-uploadCount {
			t.Fatalf("premise: all %d offers were let in", letInCount)
		}
		if nextMessageAllowanceByteCount < offers {
			t.Errorf("%d offers hold %d past the cut, want at most %d", letInCount, offers, nextMessageAllowanceByteCount)
		}
		var finished atomic.Int64
		var uploads sync.WaitGroup
		for exit := range uploadCount {
			uploads.Add(1)
			go func() {
				defer uploads.Done()
				self.waitingUpload(exit, packetCount, time.Minute, func(err error) {
					if err == nil {
						finished.Add(1)
					}
				})
			}()
		}
		synctest.Wait()
		both := self.resend.UsedByteCount() - rest
		t.Logf("[ready-offer] beside waiting uploads: offers=%d together=%d allowance=%d waiting=%d", offers, both, nextMessageAllowanceByteCount, self.waitingCount())
		if self.waitingCount() == 0 || both <= nextMessageAllowanceByteCount {
			t.Errorf("premise: %d uploads wait, and %d are in flight", self.waitingCount(), both)
		}
		if nextMessageAllowanceByteCount < both-offers {
			t.Errorf("uploads hold %d past the cut, want at most %d", both-offers, nextMessageAllowanceByteCount)
		}
		self.carry()
		uploads.Wait()
		self.carry()
		if got := finished.Load(); got != uploadCount {
			t.Errorf("%d of %d uploads finished", got, uploadCount)
		}
		self.requireNoShare()
	})
}

// A large offer ends before its message is reserved, as when its caller is
// cancelled. An upload that waited for its share gets the word at once, and not
// with the next change of the budget.
func TestEndOfALargeReadyOfferWakesAWaitingUpload(t *testing.T) {
	budget := NewTransferMemoryBudget(mib(4))
	budget.SetTotalByteCount(kib(1))
	var claim nextMessageClaim
	var upload nextMessageTurn
	if !budget.tryClaimNextMessage(kib(100), kib(50), &claim) || budget.tryReserveNextMessage(kib(200), &upload, nil) {
		t.Fatal("premise: the upload has to wait for the offer")
	}
	notify := budget.CapacityNotify()
	claim.release()
	select {
	case <-notify:
	default:
		t.Error("the end of the offer did not wake the upload")
	}
	if !budget.tryReserveNextMessage(kib(200), &upload, nil) {
		t.Fatal("the upload did not pass")
	}
}

// An offer's share is the most that its message can need, and most need less. An
// upload that waits in line and fits beside the smaller message gets the word
// when it is reserved, and not with the next change of the budget.
func TestReadyOfferThatNeedsLessThanItsShareWakesAWaitingUpload(t *testing.T) {
	for _, group := range []bool{false, true} {
		for _, byteCount := range []ByteCount{kib(8), kib(20)} {
			budget := NewTransferMemoryBudget(mib(4))
			budget.SetTotalByteCount(kib(1))
			var claim nextMessageClaim
			var inFlight, upload, offered nextMessageTurn
			if !budget.tryClaimNextMessage(kib(60), kib(10), &claim) || !budget.tryReserveNextMessage(kib(150), &inFlight, nil) ||
				budget.tryReserveNextMessage(kib(60), &upload, nil) {
				t.Fatal("premise: the upload has to wait for the offer's share")
			}
			notify := budget.CapacityNotify()
			passed := false
			if group {
				passed = budget.tryPassNextMessage(byteCount, kib(10), &offered, &claim)
			} else {
				passed = budget.tryReserveNextMessage(byteCount, &offered, &claim)
			}
			if !passed {
				t.Fatal("premise: the offer's message did not pass")
			}
			select {
			case <-notify:
			default:
				t.Errorf("an offer of a group=%t with a share of %d needs %d, and the upload was not woken", group, kib(60), byteCount)
			}
			if !budget.tryReserveNextMessage(kib(60), &upload, nil) {
				t.Error("the upload did not pass")
			}
		}
	}
}

// The root is full up to its nominal total. An offer that was let in would find
// no memory for its message, and be dropped although it was taken.
func TestReadyOfferIsRefusedWithoutRoomBelowTheNominalTotal(t *testing.T) {
	budget := NewTransferMemoryBudget(mib(1))
	if !budget.TryReserve(mib(1) - kib(4)) {
		t.Fatal("premise: the budget refused its owners")
	}
	budget.SetTotalByteCount(kib(1))
	var claim nextMessageClaim
	if budget.tryClaimNextMessage(kib(8), kib(1), &claim) {
		t.Fatal("an offer was let in without room for its message")
	}
	budget.Release(kib(4))
	if !budget.tryClaimNextMessage(kib(8), kib(1), &claim) {
		t.Fatal("the offer was refused with room for its message")
	}
}

// A sender waits for its turn, and an offer comes before the sequence lets it
// in. The offer is refused: it would go first each time, and offers can come all
// the time.
func TestReadyOfferDoesNotPassASenderThatWaits(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self, pass := newHeldPassFixture(t)
		var acknowledged atomic.Int64
		sent := make(chan struct{})
		release := pass(func() {
			go func() {
				defer close(sent)
				self.waitingUpload(0, 1, time.Minute, func(err error) {
					if err == nil {
						acknowledged.Add(1)
					}
				})
			}()
		})
		defer release()
		if self.offer(0, 1, 120, 1, func(error) {}) {
			t.Error("an offer passed a sender that waits")
		}
		release()
		self.carry()
		<-sent
		self.carry()
		if acknowledged.Load() != 1 {
			t.Error("the message of the sender that waited was not acknowledged")
		}
		self.requireNoShare()
	})
}

// A packet that was let in is in its sequence's channel, and the sequence starts
// its next pass before it takes it out. The packet still counts as queued, or a
// second one would come in for the room of one.
func TestReadyOfferIsRefusedWhileOneIsOnItsWayToTheQueue(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self, pass := newHeldPassFixture(t)
		_, sequence := self.open(0)
		release := pass(sequence.notifyRetainedAdmissionDemand)
		defer release()
		if !self.offer(0, 1, 120, 1, func(error) {}) {
			t.Fatal("premise: the first offer was refused")
		}
		// what the next pass publishes; the sequence itself is held
		sequence.publishNextMessageOffer(true)
		if self.offer(0, 2, 120, 1, func(error) {}) {
			t.Error("a second offer was let in while the first is on its way to the queue")
		}
		release()
		self.carry()
		self.requireNoShare()
	})
}

// One exit's sequence, whose next pass after start waits before it looks at its
// memory, until release.
func newHeldPassFixture(t *testing.T) (self *laneShareFixture, pass func(start func()) (release func())) {
	var hold atomic.Bool
	held, goOn := make(chan struct{}), make(chan struct{})
	self = newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(8), func(phone bool, settings *ClientSettings) {
		if phone {
			settings.SendBufferSettings.beforeResendCapacityWaitForTest = func(sendSequenceId) {
				if hold.CompareAndSwap(true, false) {
					close(held)
					<-goOn
				}
			}
		}
	})
	self.cutToWhatStays()
	return self, func(start func()) func() {
		hold.Store(true)
		start()
		<-held
		return sync.OnceFunc(func() { close(goOn) })
	}
}

// An upload waits in line, and the time of its sender runs out. It gets its turn
// later, its memory is reserved, and then it is dropped. The room is free at
// once: the sequence had said it was taken, and with nothing on the way no other
// event would have opened it again.
func TestExpiredUploadThatGetsItsTurnOpensTheDoor(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(8))
		self.cutToWhatStays()
		var ahead nextMessageTurn
		if !self.root.tryReserveNextMessage(kib(250), &ahead, nil) {
			t.Fatal("premise: the message ahead did not pass")
		}
		var ended atomic.Int64
		// one message in one frame, which is what the time of a sender ends
		upload := &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketToProvider, Raw: true,
			MessageBytes: MessagePoolCopy(ipOosTcpPacketSequence(self.path(41000), tcpFlagAck, 1, make([]byte, 9000)))}
		if !self.exits[0].receiver.SendWithTimeout(upload, self.exits[0].sender.ClientId(), func(err error) {
			if err != nil {
				ended.Add(1)
			}
		}, time.Second, scheduleIpFlow(self.path(41000))) {
			t.Fatal("premise: the upload was refused")
		}
		synctest.Wait()
		if self.waitingCount() != 1 {
			t.Fatalf("premise: %d uploads wait in line", self.waitingCount())
		}
		time.Sleep(2 * time.Second)
		self.root.Release(kib(250))
		self.root.endNextMessage(&ahead)
		synctest.Wait()
		if ended.Load() != 1 {
			t.Fatal("premise: the upload was not dropped")
		}
		if !self.offer(0, 1, 120, 1, func(error) {}) {
			t.Error("the door stayed closed after the upload was dropped")
		}
		self.carry()
		self.requireNoShare()
	})
}

// An upload is on its way past a cut, and the next one waits for its memory. The
// time of its sender runs out. The acknowledgement of the first gives its bytes
// to the second, which is dropped. Nothing is on the way or queued then, and the
// share of the first is free at once, not at the sequence's next event.
func TestExpiredUploadThatTakesOverTheRoomGivesTheShareBack(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(8))
		limit := self.cutToWhatStays()
		// room for one upload and not for two, which others hold for now
		room := kib(60)
		self.root.SetTotalByteCount(limit + room)
		if !self.root.TryReserve(room) {
			t.Fatal("premise: the others found no room")
		}
		ended := map[error]int{}
		var stateLock sync.Mutex
		upload := func() {
			frame := &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketToProvider, Raw: true,
				MessageBytes: MessagePoolCopy(ipOosTcpPacketSequence(self.path(41000), tcpFlagAck, 1, make([]byte, 9000)))}
			if !self.exits[0].receiver.SendWithTimeout(frame, self.exits[0].sender.ClientId(), func(err error) {
				stateLock.Lock()
				defer stateLock.Unlock()
				ended[err]++
			}, time.Second, scheduleIpFlow(self.path(41000))) {
				t.Fatal("premise: an upload was refused")
			}
			synctest.Wait()
		}
		upload()
		self.root.admissionLock.Lock()
		passed := self.root.nextMessages.passedByteCount
		self.root.admissionLock.Unlock()
		if passed <= room/2 || room < passed {
			t.Fatalf("premise: the first upload passes with a share of %d, and there is room for one like it of %d", passed, room)
		}
		self.root.Release(room)
		upload()
		time.Sleep(2 * time.Second)
		stateLock.Lock()
		early := len(ended)
		stateLock.Unlock()
		if early != 0 {
			t.Fatal("premise: an upload ended before the acknowledgement")
		}
		self.carry()
		stateLock.Lock()
		if len(ended) != 2 || ended[nil] != 1 {
			t.Errorf("premise: the uploads ended with %v, want the first delivered and the second dropped", ended)
		}
		stateLock.Unlock()
		self.requireNoShare()
	})
}

// Clients of exits close while their large messages are in flight, as when the
// exits are removed, and what ends a message there takes a while. Until then it
// still holds memory. Its share was free before that: as many offers of other
// exits came in beside it, and together they held more than the allowance.
func TestClosingClientsKeepTheirShareUntilTheirMemoryIsFree(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const exitCount, packetCount = 28, 8
		self := newLaneShareFixture(t, exitCount, mib(12), mib(1), readyOfferSettings(packetCount))
		self.cutToWhatStays()
		// below everything that is held, also when the closed clients are gone
		self.root.SetTotalByteCount(kib(1))
		rest := self.resend.UsedByteCount()
		goOn := make(chan struct{})
		release := sync.OnceFunc(func() { close(goOn) })
		defer release()
		offer := func(exit int, ended func(error)) bool {
			accepted := self.offer(exit, 0, 1240, packetCount, ended)
			synctest.Wait()
			return accepted
		}
		closingCount := 0
		for closingCount < exitCount/2 && offer(closingCount, func(error) { <-goOn }) {
			closingCount++
		}
		if closingCount < 2 || closingCount == exitCount/2 {
			t.Fatalf("premise: %d large offers fill the allowance", closingCount)
		}
		var closing sync.WaitGroup
		for exit := range closingCount {
			client := self.exits[exit].receiver
			client.Cancel()
			closing.Add(1)
			go func() {
				defer closing.Done()
				client.Close()
			}()
		}
		synctest.Wait()
		letInCount := 0
		for exit := closingCount; exit < exitCount; exit++ {
			if offer(exit, func(error) {}) {
				letInCount++
			}
		}
		held := self.resend.UsedByteCount() - rest
		t.Logf("[ready-offer] beside %d closing clients: let in=%d held=%d allowance=%d", closingCount, letInCount, held, nextMessageAllowanceByteCount)
		if nextMessageAllowanceByteCount < held {
			t.Errorf("%d more offers were let in beside those of %d closing clients, and all hold %d past the cut, want at most %d", letInCount, closingCount, held, nextMessageAllowanceByteCount)
		}
		release()
		closing.Wait()
		self.carry()
		for exit := closingCount; exit < exitCount; exit++ {
			_, sequence := self.open(exit)
			sequence.notifyRetainedAdmissionDemand()
		}
		synctest.Wait()
		if !offer(exitCount-1, func(error) {}) {
			t.Error("the share of the closed clients is still taken")
		}
		self.carry()
		self.requireNoShare()
	})
}

// The first upload in line belongs to a client that closes, and what ends it
// there takes a while. The upload behind it does not wait for that.
func TestClosingClientLeavesTheLineAtOnce(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		self := newLaneShareFixture(t, 2, mib(4), kib(400), readyOfferSettings(8))
		self.cutToWhatStays()
		self.root.SetTotalByteCount(kib(1))
		var ahead nextMessageTurn
		if !self.root.tryReserveNextMessage(kib(250), &ahead, nil) {
			t.Fatal("premise: the message ahead did not pass")
		}
		goOn := make(chan struct{})
		release := sync.OnceFunc(func() { close(goOn) })
		defer release()
		var acknowledged atomic.Int64
		for exit, ended := range []func(error){
			func(error) { <-goOn },
			func(err error) {
				if err == nil {
					acknowledged.Add(1)
				}
			},
		} {
			self.waitingUpload(exit, 8, time.Minute, ended)
			synctest.Wait()
			if self.waitingCount() != exit+1 {
				t.Fatalf("premise: %d uploads wait in line, want %d", self.waitingCount(), exit+1)
			}
		}
		client := self.exits[0].receiver
		client.Cancel()
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			client.Close()
		}()
		synctest.Wait()
		self.root.Release(kib(250))
		self.root.endNextMessage(&ahead)
		self.carry()
		if acknowledged.Load() != 1 {
			t.Error("the upload behind a closing client still waits for its turn")
		}
		release()
		<-closed
		self.carry()
		self.requireNoShare()
	})
}
