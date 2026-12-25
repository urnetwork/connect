package connect

import (
	"errors"
	"math/bits"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"
)

// A race's commit resets the flow at each losing exit, so that its provider
// closes the connection it dialed for the race. That offer never waits, since
// a race commits on the receive path or the race completion loop, and an exit
// with a full send queue refuses it: a sequence has at most its buffer size of
// pure ACKs unreceipted, so any exit that carries a download faster than that
// many ACKs a round trip is full nearly all the time. Its provider would then
// keep the connection, a socket and its goroutines, until its idle timeout.
//
// A refused reset is held here, and one worker, which runs only while a reset
// is held, offers it again until the exit takes it or nothing is left there to
// close (loserResetOver). Its offers wait their turn at the exit's queue for up
// to LoserResetOfferTimeout: a freed slot goes to the senders waiting for one,
// so an offer that does not wait can lose to them every time. A reset the exit
// took needs no more: it is reliable, so Transfer resends it until the provider
// acknowledges it or the exit ends.
//
// The offer waits after the worker looked, and the exit's queue holds the reset
// after that, so the flow can race onto the exit again, or a new flow take its
// 5-tuple there, ahead of the reset: written after that connect's SYN, the reset
// would close the live connection. The exit's send source therefore looks again
// when it is about to write the reset, and withdraws one that is over
// (loserReset.withdraw). A connect that starts later on the same send sequence is
// written later. One that starts later on another lane is not ordered with the
// reset, which a contract wait or a loss can still hold back behind it.

// Withdraws a taken reset before it is written.
var errLoserResetOver = errors.New("loser reset withdrawn before serialization")

// One losing exit's refused reset.
type loserReset struct {
	parent *RemoteUserNatMultiClient
	client *multiClientChannel
	ipPath *IpPath
	// weak: a flow that ends first is not kept for its losers
	update weak.Pointer[multiClientChannelUpdate]
	// the lost opening, which the provider's answer to the reset can retire
	// from the exit's connect evidence
	opening     *nativeRaceOpening
	refusedTime time.Time
	// the next held reset; a taken one links to none
	next *loserReset
	// counted in FlowMemoryBudget (release)
	counted atomic.Bool
}

// Ends the reset's charge, once: the worker gave it up, or the exit that took
// it is done with the group that carries it.
func (self *loserReset) release() {
	if self.counted.Swap(false) {
		self.parent.flowMemoryBudget().Uncount(loserResetByteCount())
	}
}

// What a held or taken reset keeps alive, in bytes: itself, its flow's path and
// weak handle, and the lost opening, with the winner's weak handle, and its
// connect offer.
func loserResetByteCount() ByteCount {
	round := func(size uintptr) ByteCount {
		return (ByteCount(size) + 63) / 64 * 64
	}
	return round(unsafe.Sizeof(loserReset{})) +
		round(unsafe.Sizeof(IpPath{})+2*net.IPv6len+2*unsafe.Sizeof(uintptr(0))) +
		round(unsafe.Sizeof(nativeRaceOpening{})+2*unsafe.Sizeof(uintptr(0))) +
		round(unsafe.Sizeof(connectSynOffer{}))
}

// LoserResetCounts are the resets of losing exits that their exit refused.
type LoserResetCounts struct {
	// refused when the race committed
	Refused uint64
	// of those, taken by the exit at a later offer
	Taken uint64
	// of those taken, withdrawn before they were written: the losing
	// connection was over by then
	Withdrawn uint64
	// of those, given up: the losing connection was over, or as many resets
	// as LoserResetRetryMaxCount were held
	Dropped uint64
	// of those, held now
	Held int
}

type loserResetList struct {
	first, last *loserReset
}

// Appends the resets of list, which the caller gives up.
func (self *loserResetList) append(list loserResetList) {
	if list.first == nil {
		return
	}
	if self.first == nil {
		self.first = list.first
	} else {
		self.last.next = list.first
	}
	self.last = list.last
}

func (self *loserResetList) add(reset *loserReset) {
	reset.next = nil
	self.append(loserResetList{first: reset, last: reset})
}

// The refused resets, oldest first. Safe for concurrent use; its lock is held
// across no send, and only the worker's admission (hold) is taken under it.
type loserResets struct {
	stateLock sync.Mutex
	held      loserResetList
	counts    LoserResetCounts
	// the worker runs
	running bool
}

// Counts a refused reset and holds it, up to maxCount. start admits the worker
// when none runs, and the caller must then run it. held is false for a reset
// that is given up.
func (self *loserResets) hold(reset *loserReset, maxCount int, start func() bool) (held bool, started bool, counts LoserResetCounts) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.counts.Refused += 1
	if maxCount <= self.counts.Held || !self.running && !start() {
		self.counts.Dropped += 1
		return false, false, self.counts
	}
	started = !self.running
	self.running = true
	self.held.add(reset)
	self.counts.Held += 1
	return true, started, self.counts
}

// Takes every held reset for one pass of the worker. They stay counted as held
// until settle or putBack. With none, the worker has ended.
func (self *loserResets) take() *loserReset {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	first := self.held.first
	self.held = loserResetList{}
	self.running = first != nil
	return first
}

// Holds the taken resets again, ahead of those refused since.
func (self *loserResets) putBack(resets loserResetList) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	resets.append(self.held)
	self.held = resets
}

// Ends one held reset: its exit took it, or it is given up.
func (self *loserResets) settle(taken bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.counts.Held -= 1
	if taken {
		self.counts.Taken += 1
	} else {
		self.counts.Dropped += 1
	}
}

// Counts a taken reset that is withdrawn.
func (self *loserResets) withdraw() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.counts.Withdrawn += 1
}

// LoserResetCounts is the number of losing exits' resets refused so far.
func (self *RemoteUserNatMultiClient) LoserResetCounts() LoserResetCounts {
	self.loserResets.stateLock.Lock()
	defer self.loserResets.stateLock.Unlock()
	return self.loserResets.counts
}

// Resets the flow at each exit that lost its race, without waiting. Called
// with no lock held.
func (self *RemoteUserNatMultiClient) resetRaceLosers(update *multiClientChannelUpdate, losers []nativeAbandonedCandidate) {
	if len(losers) == 0 || update == nil {
		return
	}
	rstPacket, ok := ipOosRst(update.ipPath)
	if !ok {
		return
	}
	for _, loser := range losers {
		if !update.sendAffinityControl(loser.client, rstPacket, 0, loser.opening) {
			self.holdLoserReset(update, loser)
		}
	}
}

// Holds the reset that loser's exit refused, for the worker to offer again.
func (self *RemoteUserNatMultiClient) holdLoserReset(update *multiClientChannelUpdate, loser nativeAbandonedCandidate) {
	if loser.client == nil || loser.client.IsDone() || self.loserResetWorkers == nil {
		// no exit to reset, or a bare fixture
		return
	}
	reset := &loserReset{
		parent:      self,
		client:      loser.client,
		ipPath:      update.ipPath,
		update:      weak.Make(update),
		opening:     loser.opening,
		refusedTime: time.Now(),
	}
	self.flowMemoryBudget().countGivingWay(loserResetByteCount())
	reset.counted.Store(true)
	held, started, counts := self.loserResets.hold(reset, self.settings.LoserResetRetryMaxCount, self.loserResetWorkers.start)
	if !held {
		reset.release()
	}
	if started {
		go HandleError(self.runLoserResets)
	}
	// at powers of two, so a persistent refusal is visible without spam
	if bits.OnesCount64(counts.Refused) == 1 {
		self.log.Infof("%s\n", relEvent(
			"loser_reset_refused",
			"exit", loser.client.ClientId(),
			"refused", counts.Refused,
			"taken", counts.Taken,
			"dropped", counts.Dropped,
			"held", counts.Held,
		))
	}
}

// Offers the held resets until none is left. After a pass in which no exit
// took one it waits LoserResetRetryInterval.
func (self *RemoteUserNatMultiClient) runLoserResets() {
	defer self.loserResetWorkers.finish()
	for reset := self.loserResets.take(); reset != nil; reset = self.loserResets.take() {
		if !self.offerLoserResets(reset) {
			select {
			case <-self.ctx.Done():
			case <-time.After(self.settings.LoserResetRetryInterval):
			}
		}
	}
}

// Offers each reset from first on once, and holds the refused ones again.
// Whether any ended. An exit that refuses one is offered no other in the same
// pass, and the refused one goes behind the rest, so a full exit costs a pass
// one wait, and a flow whose lane stays full does not hold back the others.
func (self *RemoteUserNatMultiClient) offerLoserResets(first *loserReset) (progress bool) {
	var fullClientsArray [8]*multiClientChannel
	fullClients := fullClientsArray[:0]
	var waiting, refused loserResetList
	for reset := first; reset != nil; {
		next := reset.next
		// the exit that takes the reset keeps none of those behind it
		reset.next = nil
		if update, over := self.loserResetOver(reset, time.Now()); over {
			self.settleLoserReset(reset, false)
			progress = true
		} else if slices.Contains(fullClients, reset.client) {
			waiting.add(reset)
		} else if self.offerLoserReset(reset, update) {
			self.settleLoserReset(reset, true)
			progress = true
		} else {
			fullClients = append(fullClients, reset.client)
			refused.add(reset)
		}
		reset = next
	}
	waiting.append(refused)
	self.loserResets.putBack(waiting)
	return progress
}

// Whether nothing is left at the losing exit for the reset to close: the exit
// or the multi client ended, the provider's idle timeout has passed, or the
// exit carries the flow's 5-tuple again, whose connection there is the live
// one. A newer flow on the tuple can choose the exit at any moment, so it ends
// the reset too. update is the reset's flow, nil once it is gone.
func (self *RemoteUserNatMultiClient) loserResetOver(reset *loserReset, now time.Time) (update *multiClientChannelUpdate, over bool) {
	if self.ctx.Err() != nil || reset.client.IsDone() || self.settings.LoserResetRetryTimeout <= now.Sub(reset.refusedTime) {
		return nil, true
	}
	current := func() *multiClientChannelUpdate {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.affinityUpdateWithLock(reset.ipPath)
	}()
	if current == nil || current.IsDone() {
		return nil, false
	}
	if current != reset.update.Value() {
		return nil, true
	}
	current.stateLock.Lock()
	defer current.stateLock.Unlock()
	return current, current.client.Load() == reset.client ||
		current.race != nil && current.race.clientStates[reset.client] != nil
}

// Offers the reset through update, its flow as loserResetOver found it, as the
// race's commit did, and on its own with none. A flow that ended since refuses
// the offer, and the next look finds none.
func (self *RemoteUserNatMultiClient) offerLoserReset(reset *loserReset, update *multiClientChannelUpdate) bool {
	rstPacket, ok := ipOosRst(reset.ipPath)
	if !ok {
		return false
	}
	group := &parsedPacketGroup{loserReset: reset}
	if update != nil {
		group.nativeRaceReset = reset.opening
		return update.sendAffinityControlGroup(reset.client, group, rstPacket, self.settings.LoserResetOfferTimeout)
	}
	return reset.client.sendControlGroup(group, rstPacket, self.settings.LoserResetOfferTimeout)
}

// Whether the exit that took the reset must not write it: nothing is left there
// for it to close, or the 5-tuple's connection there is the live one. Called by
// the exit's send source, with no lock held, as it takes the reset from its
// queue: a connect it wrote before is already in the flow table, and one that is
// not there yet follows the reset on its sequence. Counts the reset it withdraws.
func (self *loserReset) withdraw() bool {
	if _, over := self.parent.loserResetOver(self, time.Now()); !over {
		return false
	}
	self.parent.loserResets.withdraw()
	return true
}

// Ends the worker's hold on the reset. One the exit took stays counted until
// its group ends (parsedPacketGroup.releaseLoserReset), which can be first.
func (self *RemoteUserNatMultiClient) settleLoserReset(reset *loserReset, taken bool) {
	self.loserResets.settle(taken)
	if !taken {
		reset.release()
	}
}

// The group is done with the reset it carries, and lets go of it.
func (self *parsedPacketGroup) releaseLoserReset() {
	if reset := self.loserReset; reset != nil {
		self.loserReset = nil
		reset.release()
	}
}
