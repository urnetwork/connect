// Every way in which a next message past a root cut ends gives its share back.
package connect

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Sends a large message in one frame, which is what the time of a sender ends.
func (self *laneShareFixture) sendLarge(ended func(error), timeout time.Duration, opts ...any) bool {
	path := self.path(41000)
	frame := &protocol.Frame{MessageType: protocol.MessageType_IpIpPacketToProvider, Raw: true,
		MessageBytes: MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagAck, 1, make([]byte, 9000)))}
	if self.exits[0].receiver.SendWithTimeout(frame, self.exits[0].sender.ClientId(), ended, timeout, append(opts, scheduleIpFlow(path))...) {
		return true
	}
	MessagePoolReturn(frame.MessageBytes)
	return false
}

// What next messages hold of the allowance, and how many wait in line.
func (self *laneShareFixture) nextMessageShare() (share ByteCount, waitingCount int) {
	self.root.admissionLock.Lock()
	defer self.root.admissionLock.Unlock()
	turns := &self.root.nextMessages
	return turns.passedByteCount + turns.countedByteCount, len(turns.waiting)
}

// A message of another client takes the line's allowance until free.
func (self *laneShareFixture) holdLine() (free func()) {
	self.t.Helper()
	var ahead nextMessageTurn
	if !self.root.tryReserveNextMessage(kib(250), &ahead, nil) {
		self.t.Fatal("premise: the message ahead did not pass")
	}
	return func() {
		self.root.Release(kib(250))
		self.root.endNextMessage(&ahead)
	}
}

// Nothing passes the cut until free: other owners hold as much as the root's
// nominal total by themselves, so nothing this client gives back meanwhile makes
// room.
func (self *laneShareFixture) fillRoot() (free func()) {
	self.root.admissionLock.Lock()
	defer self.root.admissionLock.Unlock()
	self.root.usedByteCount.Add(mib(4))
	return func() { self.root.Release(mib(4)) }
}

// The share is given back at once, not at the sequence's next event: none may
// come before its idle timeout, and offers of other connections are refused
// until then. One ending has a test of its own, with the order it needs
// (TestExpiredUploadThatTakesOverTheRoomGivesTheShareBack), and so have the
// offers whose caller or client goes away while they are let in.
func TestEveryEndOfANextMessageGivesItsShareBack(t *testing.T) {
	GetMessagePoolAggregateStats()
	ignore := func(error) {}
	// sends a message that waits in line, ends it, and lets the line go on
	inLine := func(self *laneShareFixture, end func(), opts ...any) bool {
		free := self.holdLine()
		sent := self.sendLarge(ignore, time.Second, opts...)
		synctest.Wait()
		_, waitingCount := self.nextMessageShare()
		end()
		free()
		return sent && waitingCount == 1
	}
	// a sender that waits outside the queue, where nothing is reserved for it
	outside := func(self *laneShareFixture, end func(), opts ...any) bool {
		free := self.fillRoot()
		var sent atomic.Bool
		done := make(chan struct{})
		go func() {
			defer close(done)
			sent.Store(self.sendLarge(ignore, time.Second, opts...))
		}()
		synctest.Wait()
		waits := false
		select {
		case <-done:
		default:
			waits = true
		}
		end()
		<-done
		free()
		return waits && !sent.Load()
	}
	onItsWay := func(self *laneShareFixture, end func(), opts ...any) bool {
		sent := self.sendLarge(ignore, time.Second, opts...)
		synctest.Wait()
		share, _ := self.nextMessageShare()
		end()
		return sent && 0 < share
	}
	closeClient := func(self *laneShareFixture) func() {
		return func() {
			self.exits[0].receiver.Cancel()
			self.exits[0].receiver.Close()
		}
	}
	for _, ending := range []struct {
		name string
		// ends a message, and reports whether it got that far
		run func(self *laneShareFixture, noContract *atomic.Bool) bool
	}{
		{"it is acknowledged", func(self *laneShareFixture, _ *atomic.Bool) bool {
			return onItsWay(self, self.carry)
		}},
		{"it is acknowledged, and another one of its sequence waits", func(self *laneShareFixture, _ *atomic.Bool) bool {
			second := make(chan bool, 1)
			first := onItsWay(self, func() {
				go func() { second <- self.sendLarge(ignore, time.Second) }()
				self.carry()
			})
			return first && <-second
		}},
		{"its sender is canceled while it is on its way", func(self *laneShareFixture, _ *atomic.Bool) bool {
			ctx, cancel := context.WithCancel(context.Background())
			return onItsWay(self, func() { cancel(); self.carry() }, Ctx(ctx))
		}},
		{"it is not acknowledged in time", func(self *laneShareFixture, _ *atomic.Bool) bool {
			return onItsWay(self, func() { time.Sleep(10 * time.Minute) })
		}},
		{"its client closes while it is on its way", func(self *laneShareFixture, _ *atomic.Bool) bool {
			return onItsWay(self, closeClient(self))
		}},
		{"its time runs out in line", func(self *laneShareFixture, _ *atomic.Bool) bool {
			return inLine(self, func() { time.Sleep(2 * time.Second) })
		}},
		{"its sender is canceled in line", func(self *laneShareFixture, _ *atomic.Bool) bool {
			ctx, cancel := context.WithCancel(context.Background())
			waited := inLine(self, func() { cancel(); synctest.Wait() }, Ctx(ctx))
			// it was taken, so it is still sent in its turn
			self.carry()
			return waited
		}},
		{"its client closes in line", func(self *laneShareFixture, _ *atomic.Bool) bool {
			return inLine(self, closeClient(self))
		}},
		{"the limit rises while it waits in line", func(self *laneShareFixture, _ *atomic.Bool) bool {
			return inLine(self, func() { self.root.SetTotalByteCount(mib(4)); self.carry() })
		}},
		{"its time runs out outside the queue", func(self *laneShareFixture, _ *atomic.Bool) bool {
			return outside(self, func() { time.Sleep(2 * time.Second) })
		}},
		{"its sender is canceled outside the queue", func(self *laneShareFixture, _ *atomic.Bool) bool {
			ctx, cancel := context.WithCancel(context.Background())
			return outside(self, cancel, Ctx(ctx))
		}},
		{"its sender is canceled when its room is reserved", func(self *laneShareFixture, _ *atomic.Bool) bool {
			ctx, cancel := context.WithCancel(context.Background())
			_, laneZero := self.open(0)
			reserved := false
			laneZero.afterRetainedAdmissionDemandForTest = func() {
				laneZero.afterRetainedAdmissionDemandForTest = nil
				synctest.Wait()
				share, _ := self.nextMessageShare()
				reserved = 0 < share
				cancel()
			}
			self.sendLarge(ignore, time.Second, Ctx(ctx))
			self.carry()
			return reserved
		}},
		{"its client closes outside the queue", func(self *laneShareFixture, _ *atomic.Bool) bool {
			return outside(self, closeClient(self))
		}},
		{"it gets no contract", func(self *laneShareFixture, noContract *atomic.Bool) bool {
			noContract.Store(true)
			failed := make(chan error, 1)
			sent := self.sendLarge(func(err error) { failed <- err }, time.Second)
			synctest.Wait()
			return sent && len(failed) == 1 && <-failed != nil
		}},
		{"an offer beside it is refused", func(self *laneShareFixture, _ *atomic.Bool) bool {
			first, second := self.offer(0, 0, 1240, 8, ignore), self.offer(0, 1, 1240, 8, ignore)
			self.carry()
			return first && !second
		}},
		{"a packet group is acknowledged", func(self *laneShareFixture, _ *atomic.Bool) bool {
			sent := self.offerGroup(0, 0, 1240, 8, 0)
			synctest.Wait()
			share, _ := self.nextMessageShare()
			self.carry()
			return sent && 0 < share
		}},
		{"a packet group is dropped in the queue", func(self *laneShareFixture, _ *atomic.Bool) bool {
			// its sequence has seen room, and not the cut that follows
			limit := self.root.TotalByteCount()
			self.root.SetTotalByteCount(mib(4))
			self.offer(0, 1, 120, 1, ignore)
			self.carry()
			self.root.SetTotalByteCount(limit)
			arrived := self.countArrivals()
			free := self.holdLine()
			sent := self.offerGroup(0, 0, 1240, 8, 0)
			synctest.Wait()
			self.carry()
			free()
			return sent && arrived.Load() == 0
		}},
	} {
		synctest.Test(t, func(t *testing.T) {
			assertMessagePoolOwnership(t)
			var noContract atomic.Bool
			self := newLaneShareFixture(t, 1, mib(4), kib(400), readyOfferSettings(8), func(phone bool, settings *ClientSettings) {
				if phone {
					settings.SendBufferSettings.forceContractFailureForTest = func(sendSequenceId) bool { return noContract.Load() }
				}
			})
			self.cutToWhatStays()
			if !ending.run(self, &noContract) {
				t.Errorf("premise: %s: it did not come that far", ending.name)
			}
			synctest.Wait()
			if share, waitingCount := self.nextMessageShare(); share != 0 || waitingCount != 0 {
				t.Errorf("%s: a share of %d stays, and %d wait in line", ending.name, share, waitingCount)
			}
			self.carry()
		})
	}
}
