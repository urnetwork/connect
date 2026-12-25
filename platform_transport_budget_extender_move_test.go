package connect

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// The memory of a phone of 32 MiB whose 12 transports have an extender each. The
// first of them are connected through theirs, the next ones without, and the
// others wait for the memory of an extender's carrier. What is left over is less
// than an h1 claim.
type moveTestBudget struct {
	budget *PlatformTransportBudget
	// connected through an extender, without one, and not connected
	extended, direct, waiting []*leaseTestTransport
}

func newMoveTestBudget(t *testing.T, extendedCount int, directCount int, waitingCount int) *moveTestBudget {
	t.Helper()
	budget := NewPlatformTransportBudget(
		ByteCount(extendedCount)*leaseTestPlace+ByteCount(directCount+1)*carrierRoomTestH1ByteCount-1, 0)
	transports := newLeaseTestTransports(t, budget, extendedCount+directCount+waitingCount)
	for _, transport := range transports {
		transport.claim.noteDial(true)
		transport.refuseWithoutMemory(t)
	}
	self := &moveTestBudget{
		budget:   budget,
		extended: transports[:extendedCount],
		direct:   transports[extendedCount : extendedCount+directCount],
		waiting:  transports[extendedCount+directCount:],
	}
	for _, transport := range self.extended {
		if !transport.ask() {
			t.Fatalf("%s got no place: %+v", transport.name, budget.Stats())
		}
		transport.connect(t)
	}
	for _, transport := range self.direct {
		transport.claim.dropCarrierRoom()
		if !transport.ask() {
			t.Fatalf("%s got no h1: %+v", transport.name, budget.Stats())
		}
		transport.claim.setConnected(false)
	}
	self.ask()
	return self
}

// Every transport that waits asks. The ones that are admitted connect without an
// extender.
func (self *moveTestBudget) ask() {
	waiting := []*leaseTestTransport{}
	for _, transport := range self.waiting {
		if transport.ask() {
			transport.claim.setConnected(false)
			self.direct = append(self.direct, transport)
		} else {
			waiting = append(waiting, transport)
		}
	}
	self.waiting = waiting
}

// The transports that an extender carries and that leave it now.
func (self *moveTestBudget) startMoves() (moving []*leaseTestTransport) {
	for _, transport := range self.extended {
		if transport.claim.startMove() {
			moving = append(moving, transport)
		}
	}
	return
}

// Memory that others gave back, or took.
func (self *moveTestBudget) addMemory(byteCount ByteCount) {
	self.budget.root.mutex.Lock()
	defer self.budget.root.mutex.Unlock()
	self.budget.totalByteCount += byteCount
}

// The transport has its h3 lease from before the h1 claims waited.
func (self *leaseTestTransport) takeLease() {
	self.lease.budget.root.mutex.Lock()
	defer self.lease.budget.root.mutex.Unlock()
	for lease := self.lease; lease != nil; lease = lease.parent {
		lease.acquireLocked(false)
	}
}

// The carrier of a transport that moves ends, and it is not connected.
func (self *leaseTestTransport) leaveExtender() {
	self.carrier.Release()
	self.claim.setDisconnected()
}

// Four transports are connected through their extenders, two without, and six
// wait. Once a direct connection has proven tcp, those that wait ask for h1
// alone, and the transports with an extender leave it, one after another, until
// all 12 are connected. The six used to wait for as long as the extenders'
// connections lived.
func TestTransportsLeaveTheirExtendersForThoseThatWait(t *testing.T) {
	self := newMoveTestBudget(t, 4, 2, 6)
	if moving := self.startMoves(); 0 < len(moving) || len(self.waiting) != 6 {
		t.Fatalf("%d transports left their extenders before tcp was proven, and %d wait", len(moving), len(self.waiting))
	}
	self.direct[0].claim.proveDirect()
	for range 4 {
		self.ask()
		if len(self.waiting) == 0 {
			break
		}
		moving := self.startMoves()
		if len(moving) != 1 {
			t.Fatalf("%d transports left their extenders at once, want 1, for %d that wait: %+v", len(moving), len(self.waiting), self.budget.Stats())
		}
		moving[0].leaveExtender()
		waitingCount := len(self.waiting)
		if self.ask(); len(self.waiting) != waitingCount {
			t.Fatal("the room of a transport that moves was given away before it was connected")
		}
		if moved, direct := moving[0].claim.startDirectDial(); !moved || !direct {
			t.Fatal("the dial of a move does not leave the extenders out")
		}
		moving[0].claim.setConnected(false)
		if self.ask(); 0 < len(self.startMoves()) {
			t.Fatal("a transport left its extender before the direct connection of the one before it had proven tcp")
		}
		moving[0].claim.proveDirect()
	}
	self.ask()
	if 0 < len(self.waiting) {
		t.Fatalf("%d of 12 transports wait still: %+v", len(self.waiting), self.budget.Stats())
	}
	if stats := self.budget.Stats(); stats.TotalByteCount < stats.UsedByteCount+stats.CarrierRoomByteCount {
		t.Fatalf("overdrawn: %+v", stats)
	}
}

// A transport that an extender carries stays with it unless its memory connects
// another: while tcp is not proven, when nobody waits, when the one that waits
// has h3, when it has the memory already or would not have it after the move,
// when an extender is all the transport may use, and when the connection that
// proved tcp is over, which also leaves it the only connected one.
func TestATransportStaysWithItsExtenderUnlessItsMemoryConnectsAnother(t *testing.T) {
	for _, stays := range []struct {
		why    string
		change func(self *moveTestBudget)
		// the same with the reason gone
		undo func(self *moveTestBudget)
	}{
		{
			why:    "tcp is not proven",
			change: func(self *moveTestBudget) { self.direct[0].claim.endDirectProof() },
		},
		{
			why: "the connection that proved tcp is over",
			change: func(self *moveTestBudget) {
				self.direct[0].claim.proveDirect()
				self.direct[0].claim.endDirectProof()
				self.direct[0].claim.setDisconnected()
			},
		},
		{
			why: "nobody waits",
			change: func(self *moveTestBudget) {
				self.direct[0].claim.proveDirect()
				self.waiting[0].claim.stopWaiting()
			},
			undo: func(self *moveTestBudget) { self.waiting[0].ask() },
		},
		{
			why: "h3 carries the one that waits",
			change: func(self *moveTestBudget) {
				self.direct[0].claim.proveDirect()
				self.budget.root.mutex.Lock()
				defer self.budget.root.mutex.Unlock()
				lease := self.waiting[0].lease
				lease.acquired, lease.connectedModeCount = true, 1
			},
			undo: func(self *moveTestBudget) {
				self.budget.root.mutex.Lock()
				defer self.budget.root.mutex.Unlock()
				lease := self.waiting[0].lease
				lease.acquired, lease.connectedModeCount = false, 0
			},
		},
		{
			why: "the one that waits has the memory",
			change: func(self *moveTestBudget) {
				self.direct[0].claim.proveDirect()
				self.budget.root.mutex.Lock()
				defer self.budget.root.mutex.Unlock()
				self.budget.totalByteCount += 1
			},
			undo: func(self *moveTestBudget) {
				self.budget.root.mutex.Lock()
				defer self.budget.root.mutex.Unlock()
				self.budget.totalByteCount -= 1
			},
		},
		{
			why: "it is a carrier slot that the one that waits lacks",
			change: func(self *moveTestBudget) {
				self.direct[0].claim.proveDirect()
				self.budget.root.mutex.Lock()
				defer self.budget.root.mutex.Unlock()
				self.budget.maxTransportCount = self.budget.usedTransportCount
			},
			undo: func(self *moveTestBudget) {
				self.budget.root.mutex.Lock()
				defer self.budget.root.mutex.Unlock()
				self.budget.maxTransportCount = 0
			},
		},
		{
			why: "an extender is all it may use",
			change: func(self *moveTestBudget) {
				self.direct[0].claim.proveDirect()
				self.extended[0].claim.noteDial(false)
			},
			undo: func(self *moveTestBudget) { self.extended[0].claim.noteDial(true) },
		},
		{
			why: "a move failed on this network",
			change: func(self *moveTestBudget) {
				self.direct[0].claim.proveDirect()
				self.extended[0].claim.stopMoves(time.Minute, 10*time.Minute)
			},
		},
	} {
		self := newMoveTestBudget(t, 1, 1, 1)
		stays.change(self)
		if moving := self.startMoves(); 0 < len(moving) {
			t.Errorf("%s, and the transport left its extender", stays.why)
		}
		if stays.undo == nil {
			continue
		}
		stays.undo(self)
		if moving := self.startMoves(); len(moving) != 1 {
			t.Errorf("no longer so: %s. The transport stayed with its extender: %+v", stays.why, self.budget.Stats())
		}
	}
}

// h3 carries one transport that waits for h1, and another has no connection. The
// room for a change from h3 to h1 stays free for the first, so the memory of an
// extender's carrier admits only that one. The transport with the extender leaves
// it all the same: the other comes next, with the memory of the first one's h3.
// It used to stay, and the other had no connection.
func TestATransportLeavesItsExtenderForTheRoomToChangeOver(t *testing.T) {
	self := newMoveTestBudget(t, 1, 1, 2)
	carried, waiting := self.waiting[0], self.waiting[1]
	// with the lease, the memory of a carrier is one h1 claim's and not two
	self.addMemory(leaseTestH3ByteCount - 400)
	carried.takeLease()
	carried.setH3Connected(true)
	self.direct[0].claim.proveDirect()
	if self.ask(); len(self.waiting) != 2 {
		t.Fatalf("there is memory: %+v", self.budget.Stats())
	}
	moving := self.startMoves()
	if len(moving) != 1 {
		t.Fatalf("%d transports left their extenders, want 1: %+v", len(moving), self.budget.Stats())
	}
	moving[0].leaveExtender()
	moving[0].claim.setConnected(false)
	if waiting.ask() || !carried.ask() {
		t.Fatalf("the transport that h3 carries does not change over first: %+v", self.budget.Stats())
	}
	carried.connectH1(false)
	if !waiting.ask() {
		t.Fatalf("the transport without a connection got no h1: %+v", self.budget.Stats())
	}
}

// tcp was proven, a transport left its extender, and two others wait for h1
// alone. Then a direct connection is lost soon. The memory of the extender stays
// free from then on for the one that had left it, while its own direct connection
// lives still, when that is lost, and until it asks. The two others wait for
// their extenders' carriers again, except for one that had waited for its carrier
// for its time and dials without it anyway.
func TestAfterAMoveThatDidNotHoldTheExtendersMemoryIsKept(t *testing.T) {
	self := newMoveTestBudget(t, 1, 1, 2)
	moved, first, second := self.extended[0], self.waiting[0], self.waiting[1]
	second.claim.dropCarrierRoom()
	self.direct[0].claim.proveDirect()
	if moving := self.startMoves(); len(moving) != 1 {
		t.Fatalf("%d transports left their extenders, want 1: %+v", len(moving), self.budget.Stats())
	}
	moved.leaveExtender()
	moved.claim.setConnected(false)
	checkKept := func(what string) {
		t.Helper()
		if first.ask() || second.ask() || self.direct[0].askLease() {
			t.Fatalf("%s, and another claim got the memory of its extender: %+v", what, self.budget.Stats())
		}
	}
	self.direct[0].claim.stopMoves(time.Minute, 10*time.Minute)
	checkKept("the transport that had moved is connected")
	moved.claim.setDisconnected()
	checkKept("the transport that had moved lost its connection")
	if !moved.claim.giveBackForCarrier(moved.claim.lastCarrierByteCount(), false) {
		t.Fatal("the transport that had moved did not give its h1 claim back")
	}
	checkKept("the transport that had moved has not asked")
	if !moved.ask() {
		t.Fatalf("the transport that had moved has no memory for its extender: %+v", self.budget.Stats())
	}
	moved.connect(t)
	if first.ask() || second.ask() {
		t.Fatalf("there is memory: %+v", self.budget.Stats())
	}
	self.addMemory(carrierRoomTestH1ByteCount)
	if first.ask() {
		t.Fatal("a transport waits for h1 alone after the moves were stopped")
	}
	first.claim.stopWaiting()
	if !second.ask() {
		t.Fatalf("a transport that dials without its extender waits for the carrier: %+v", self.budget.Stats())
	}
}

// Extenders carry two transports, and what is left is less than an h1 claim, so
// no transport dials without one. A transport that waits for h1 alone probes tcp
// then, one at a time and after a pause, and no other does: not one that waits for
// its extender's carrier still, not while a transport dials h1, and not when no
// transport can leave its extender, as the only connected one never does. A probe
// that has proven tcp makes one transport leave its extender, and proves nothing
// once it is over.
func TestATransportThatWaitsProbesTcpWhenNoneHasTheMemoryToDial(t *testing.T) {
	self := newMoveTestBudget(t, 2, 0, 2)
	extended, waiting := self.extended[0], self.waiting[0]
	startProbe := func(transport *leaseTestTransport) *platformTransportBudgetProbe {
		probe, _ := transport.claim.startProbe(0, 0)
		return probe
	}
	if startProbe(waiting) != nil {
		t.Fatal("a transport that waits for its extender's carrier probes tcp")
	}
	for _, transport := range self.waiting {
		transport.claim.dropCarrierRoom()
	}
	if self.ask(); len(self.waiting) != 2 {
		t.Fatalf("there is memory: %+v", self.budget.Stats())
	}

	extended.claim.setDisconnected()
	if startProbe(waiting) != nil {
		t.Fatal("a transport probes tcp while another dials h1")
	}
	extended.claim.noteDial(false)
	if startProbe(waiting) != nil {
		t.Fatal("a transport probes tcp for the only connected one to leave its extender")
	}
	extended.claim.noteDial(true)
	extended.claim.setConnected(true)

	probe := startProbe(waiting)
	if probe == nil {
		t.Fatalf("no transport probes tcp: %+v", self.budget.Stats())
	}
	if startProbe(self.waiting[1]) != nil {
		t.Fatal("two transports probe tcp")
	}
	if moving := self.startMoves(); 0 < len(moving) {
		t.Fatal("a transport left its extender before the probe had proven tcp")
	}
	self.budget.proveByProbe(probe)
	moving := self.startMoves()
	if len(moving) != 1 {
		t.Fatalf("%d transports left their extenders, want 1: %+v", len(moving), self.budget.Stats())
	}
	moving[0].claim.endMove()
	self.budget.endProbe(probe)
	self.budget.proveByProbe(probe)
	if moving := self.startMoves(); 0 < len(moving) {
		t.Fatal("a transport left its extender after the probe was over")
	}

	// what becomes of a probe does not start the pauses over
	for i, wantDelay := range []time.Duration{time.Hour, 2 * time.Hour, 3 * time.Hour, 3 * time.Hour} {
		probe, delay := waiting.claim.startProbe(time.Hour, 3*time.Hour)
		if probe == nil {
			t.Fatalf("no probe %d for %s: %+v", i, delay, self.budget.Stats())
		}
		self.budget.proveByProbe(probe)
		self.budget.endProbe(probe)
		if probe, delay := waiting.claim.startProbe(time.Hour, 3*time.Hour); probe != nil || delay <= wantDelay-time.Minute || wantDelay < delay {
			t.Fatalf("the probe after probe %d is due in %s, want %s", i, delay, wantDelay)
		}
		self.budget.root.mutex.Lock()
		self.budget.probeTime = time.Now()
		self.budget.root.mutex.Unlock()
	}
	waiting.claim.startOnNewNetwork()
	probe = startProbe(waiting)
	if probe == nil {
		t.Fatal("no probe at once on the next network")
	}

	// a connection that is lost before it proved anything shows nothing
	self.budget.loseProbe(probe, time.Minute, 10*time.Minute)
	self.budget.endProbe(probe)
	if probe = startProbe(waiting); probe == nil {
		t.Fatal("no probe after one that had proven nothing")
	}
	self.budget.proveByProbe(probe)
	self.budget.loseProbe(probe, time.Minute, 10*time.Minute)
	if moving := self.startMoves(); 0 < len(moving) {
		t.Fatal("a transport left its extender after the connection that had proven tcp was lost")
	}
	self.budget.endProbe(probe)
	if startProbe(waiting) != nil {
		t.Fatal("a transport probes tcp after a connection that had proven it was lost on the network")
	}
}

// A probe has proven tcp, and the memory of an extender's carrier would connect
// another transport. The one with the extender is the only connected one, and
// stays. Once h3 connects one of the two others, it leaves.
func TestTheOnlyConnectedTransportNeverLeavesItsExtender(t *testing.T) {
	self := newMoveTestBudget(t, 1, 0, 2)
	probe := &platformTransportBudgetProbe{}
	self.budget.root.mutex.Lock()
	self.budget.probe = probe
	self.budget.root.mutex.Unlock()
	self.budget.proveByProbe(probe)
	if self.ask(); len(self.waiting) != 2 {
		t.Fatalf("there is memory: %+v", self.budget.Stats())
	}
	if moving := self.startMoves(); 0 < len(moving) {
		t.Fatal("the only connected transport left its extender")
	}
	self.addMemory(leaseTestH3ByteCount)
	carried := self.waiting[0]
	carried.takeLease()
	carried.setH3Connected(true)
	if moving := self.startMoves(); len(moving) != 1 {
		t.Fatalf("%d transports left their extenders beside one that h3 connects, want 1: %+v", len(moving), self.budget.Stats())
	}
}

// tcp is proven, and a transport may leave its extender. Then a direct connection is
// lost soon, and none may until the stop ends, after 1 minute. The next stop lasts 2
// minutes, then 4 and 8, and no stop longer than 10. Connections that are lost
// during a stop do not make it longer. The stop is over at once when a direct
// connection has lasted, or the network changes, and the next one lasts 1 minute again.
// The redial of a single transport leaves the stop as it is: it used to end it, and the
// others left their extenders. A stop used to last until the network changed. When the
// transports are closed no timer is left.
func TestAStopOfTheMovesEndsAndTheNextOneIsLonger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		self := newMoveTestBudget(t, 2, 1, 2)
		direct := self.direct[0].claim
		stop := func() { direct.stopMoves(time.Minute, 10*time.Minute) }
		// how long until a transport may leave its extender
		stopDuration := func() time.Duration {
			startTime := time.Now()
			for ; time.Since(startTime) < time.Hour; time.Sleep(time.Second) {
				synctest.Wait()
				if self.extended[0].claim.startMove() {
					self.extended[0].claim.endMove()
					break
				}
			}
			return time.Since(startTime)
		}
		direct.proveDirect()
		if duration := stopDuration(); 0 < duration {
			t.Fatalf("tcp is proven, and a transport may leave its extender after %s", duration)
		}
		for i, want := range []time.Duration{1, 2, 4, 8, 10, 10} {
			want *= time.Minute
			stop()
			time.Sleep(want / 2)
			stop()
			if duration := want/2 + stopDuration(); duration != want {
				t.Errorf("stop %d lasts %s, want %s", i, duration, want)
			}
		}

		stop()
		direct.noteDirectLasted()
		if duration := stopDuration(); 0 < duration {
			t.Errorf("a direct connection has lasted, and the stop still lasts %s", duration)
		}
		for _, want := range []time.Duration{time.Minute, 2 * time.Minute} {
			stop()
			if duration := stopDuration(); duration != want {
				t.Errorf("a stop after a direct connection had lasted takes %s, want %s", duration, want)
			}
		}

		stop()
		self.waiting[0].claim.startAnew()
		if duration := stopDuration(); duration != 4*time.Minute {
			t.Errorf("a transport redials during a stop, which lasts %s, want 4m", duration)
		}
		stop()
		notify := self.budget.CapacityNotify()
		direct.startOnNewNetwork()
		select {
		case <-notify:
		default:
			t.Error("the network changes, and those that wait do not learn that the stop is over")
		}
		// it is connected on the new one, and shows that tcp works there
		direct.setConnected(false)
		direct.proveDirect()
		if duration := stopDuration(); 0 < duration {
			t.Errorf("the network changed, and the stop still lasts %s", duration)
		}
		stop()
		if duration := stopDuration(); duration != time.Minute {
			t.Errorf("the first stop on a new network takes %s, want 1m", duration)
		}

		stop()
		for _, transport := range slices.Concat(self.extended, self.direct, self.waiting) {
			transport.lease.Release()
			transport.claim.Release()
			if transport.carrier != nil {
				transport.carrier.Release()
			}
		}
		if self.budget.moveStopTimer != nil {
			t.Error("the transports are closed, and the stop's timer runs")
		}
	})
}

// A direct connection was lost soon, and the stop of the moves is over. One transport
// leaves its extender. The next one follows only when a direct connection has
// lasted: otherwise a network that cuts them all after a while would end one more
// extender's connection every few seconds until the first cut.
func TestAfterAStopOneTransportLeavesItsExtenderUntilADirectConnectionLasts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		self := newMoveTestBudget(t, 3, 1, 3)
		self.direct[0].claim.proveDirect()
		self.direct[0].claim.stopMoves(time.Minute, 10*time.Minute)
		time.Sleep(time.Minute)
		synctest.Wait()
		moving := self.startMoves()
		if len(moving) != 1 {
			t.Fatalf("%d transports leave their extenders after the stop, want 1", len(moving))
		}
		moving[0].leaveExtender()
		moving[0].claim.setConnected(false)
		moving[0].claim.proveDirect()
		self.ask()
		self.extended = slices.DeleteFunc(self.extended, func(transport *leaseTestTransport) bool { return transport == moving[0] })
		if moving := self.startMoves(); len(self.waiting) == 0 || 0 < len(moving) {
			t.Fatalf("%d transports wait, and %d leave their extenders beside one whose direct connection has not lasted", len(self.waiting), len(moving))
		}
		moving[0].claim.noteDirectLasted()
		if moving := self.startMoves(); len(moving) != 1 {
			t.Fatalf("a direct connection has lasted, and %d transports leave their extenders, want 1", len(moving))
		}
	})
}

// The extenders of four transports are reached over tcp, and their carriers are smaller
// than an h1 claim, one of them a little larger than the others. The memory of any one
// carrier does not admit the transport that waits, and that of two does. The transport
// with the largest leaves its extender first, and one more, and no third. When all
// carriers together are not enough, none leaves. None ever left, and the one that waited
// had no connection for as long as the extenders' lived. When the one with the largest may
// use extenders alone, the other three leave for it.
func TestSeveralTransportsLeaveSmallCarriersForOneThatWaits(t *testing.T) {
	const carrierByteCount = carrierRoomTestH1ByteCount/2 - 50
	for _, test := range []struct{ enough, largestStays bool }{{enough: true}, {enough: true, largestStays: true}, {}} {
		enough := test.enough
		// one carrier is 50 larger than the others
		extendedCount, freeByteCount := 4, ByteCount(50)
		if !enough {
			// 1 less than an h1 claim, with both carriers
			extendedCount, freeByteCount = 2, 49
		}
		budget := NewPlatformTransportBudget(
			ByteCount(extendedCount+1)*carrierRoomTestH1ByteCount+ByteCount(extendedCount)*carrierByteCount+50+freeByteCount, 0)
		transports := newLeaseTestTransports(t, budget, extendedCount+2)
		for i, transport := range transports {
			transport.carrierByteCount = carrierByteCount
			if i == 1 {
				transport.carrierByteCount += 50
			}
			transport.claim.noteDial(true)
			transport.refuseWithoutMemory(t)
		}
		self := &moveTestBudget{
			budget:   budget,
			extended: transports[:extendedCount],
			direct:   transports[extendedCount : extendedCount+1],
			waiting:  transports[extendedCount+1:],
		}
		for _, transport := range self.extended {
			if !transport.ask() {
				t.Fatalf("%s got no place: %+v", transport.name, budget.Stats())
			}
			transport.connect(t)
		}
		self.direct[0].claim.dropCarrierRoom()
		if !self.direct[0].ask() {
			t.Fatalf("no memory for h1: %+v", budget.Stats())
		}
		self.waiting[0].claim.dropCarrierRoom()
		if self.ask(); len(self.waiting) != 1 {
			t.Fatalf("memory for every transport: %+v", budget.Stats())
		}
		self.direct[0].claim.setConnected(false)
		self.direct[0].claim.proveDirect()
		transports[1].claim.setCanDialDirect(!test.largestStays)

		left := []string{}
		for range len(self.extended) {
			moving := self.startMoves()
			if len(moving) == 0 {
				break
			}
			if len(moving) != 1 {
				t.Fatalf("%d transports leave their extenders at once, want 1: %+v", len(moving), budget.Stats())
			}
			left = append(left, moving[0].name)
			moving[0].leaveExtender()
			moving[0].claim.setConnected(false)
			if 0 < len(self.startMoves()) {
				t.Fatal("a transport left its extender before the direct connection of the one before it had proven tcp")
			}
			moving[0].claim.proveDirect()
			self.ask()
		}
		leftCount := 2
		if test.largestStays {
			leftCount = 3
		}
		if enough && (len(left) != leftCount || slices.Contains(left[1:], transports[1].name) || (left[0] == transports[1].name) == test.largestStays || 0 < len(self.waiting)) {
			t.Errorf("%s stays %t, and %v left their extenders, and %d wait, want %d and none, and that one first unless it stays: %+v",
				transports[1].name, test.largestStays, left, len(self.waiting), leftCount, budget.Stats())
		}
		if !enough && 0 < len(left) {
			t.Errorf("%v left their extenders, and all of them together give no other one its memory: %+v", left, budget.Stats())
		}
	}
}

// Extenders carry six transports, and the direct dial of the last one failed. An h3 lease
// waits, and the carriers' memory would be enough for it too, which has its turn first.
// The last one looks for tcp all the same: once that is proven, its claim goes first.
// It never did as long as that lease waited, and when tcp worked again it stayed without
// a connection.
func TestATransportBehindAnH3LeaseLooksForTcp(t *testing.T) {
	const carrierByteCount = carrierRoomTestH1ByteCount/2 - 50
	budget := NewPlatformTransportBudget(7*carrierRoomTestH1ByteCount+6*carrierByteCount-1, 0)
	transports := newLeaseTestTransports(t, budget, 7)
	for _, transport := range transports {
		transport.carrierByteCount = carrierByteCount
		transport.claim.noteDial(true)
		transport.refuseWithoutMemory(t)
	}
	for _, transport := range transports[:6] {
		if !transport.ask() {
			t.Fatalf("%s got no place: %+v", transport.name, budget.Stats())
		}
		transport.connect(t)
	}
	waiting := transports[6]
	waiting.failTurn()
	waiting.claim.dropCarrierRoom()
	if waiting.ask() || waiting.askLease() {
		t.Fatalf("memory for every transport: %+v", budget.Stats())
	}
	if probe, delay := waiting.claim.startProbe(time.Second, time.Minute); probe == nil {
		t.Fatalf("the transport does not look for tcp, and asks again after %s: %+v", delay, budget.Stats())
	}
}

// A transport that waits looks for tcp so that others leave their extenders for it. When
// they may use extenders alone, it does not, also when it only waits for the turn of an
// h3 lease that is before it.
func TestATransportLooksForTcpOnlyWhenOthersCanLeaveTheirExtenders(t *testing.T) {
	const otherByteCount = 5 * carrierRoomTestH1ByteCount
	budget := NewPlatformTransportBudget(2*(carrierRoomTestH1ByteCount+carrierRoomTestCarrierByteCount)+otherByteCount, 0)
	transports := newLeaseTestTransports(t, budget, 3)
	for _, transport := range transports {
		transport.claim.noteDial(true)
		transport.refuseWithoutMemory(t)
	}
	for _, transport := range transports[:2] {
		if !transport.ask() {
			t.Fatalf("%s got no place: %+v", transport.name, budget.Stats())
		}
		transport.connect(t)
	}
	waiting := transports[2]
	waiting.failTurn()
	waiting.claim.dropCarrierRoom()
	filler := fillLeaseTestBudget(t, budget, otherByteCount)
	if waiting.ask() || waiting.askLease() {
		t.Fatalf("memory for every transport: %+v", budget.Stats())
	}
	filler.Release()
	for _, canLeave := range []bool{false, true} {
		for _, transport := range transports[:2] {
			transport.claim.setCanDialDirect(canLeave)
		}
		if probe, _ := waiting.claim.startProbe(time.Second, time.Minute); (probe != nil) != canLeave {
			t.Fatalf("others can leave their extenders %t, and the transport looks for tcp %t", canLeave, probe != nil)
		}
	}
}

// A transport has its h1 claim and dials, and that shows whether tcp works, so one that
// waits does not look for tcp itself. Then the first one is held by its owner and keeps
// its claim. It shows nothing any more, and the one that waits looks for tcp. It never
// did for as long as the other was held.
func TestATransportThatIsHeldDoesNotKeepOthersFromLookingForTcp(t *testing.T) {
	self := newMoveTestBudget(t, 2, 1, 1)
	holder, waiting := self.direct[0], self.waiting[0]
	holder.claim.setDisconnected()
	holder.claim.noteDial(true)
	waiting.claim.dropCarrierRoom()
	if waiting.ask() {
		t.Fatalf("memory for every transport: %+v", self.budget.Stats())
	}
	if probe, _ := waiting.claim.startProbe(time.Second, time.Minute); probe != nil {
		t.Fatal("a transport dials without an extender, and another one looks for tcp too")
	}
	notify := self.budget.CapacityNotify()
	holder.claim.park()
	if !isWoken(notify) {
		t.Error("the only transport that was dialing is held, and nobody is woken")
	}
	if probe, delay := waiting.claim.startProbe(time.Second, time.Minute); probe == nil {
		t.Fatalf("a transport is held, and the one that waits does not look for tcp, and asks again after %s: %+v", delay, self.budget.Stats())
	}
}

// Extenders carry two transports, none is connected without one, and what is left is
// less than an h1 claim. A new transport begins to wait for its first claim. It has no
// runner yet that could look for tcp, so one of the two looks for it, and is woken for
// that. The two take turns, with the pauses of any other: a new transport does not make
// the phone look for tcp more often. Once tcp is proven one leaves its extender. When
// the new one no longer waits the search is over. It used to wait for as long as the
// two were connected.
func TestAnExtendersTransportLooksForTcpForANewOne(t *testing.T) {
	self := newMoveTestBudget(t, 2, 0, 0)
	first, second := self.extended[0].claim, self.extended[1].claim
	if probe, _ := first.startProbe(time.Hour, 3*time.Hour); probe != nil {
		t.Fatal("a transport looks for tcp, and nobody waits")
	}
	added := newLeaseTestTransports(t, self.budget, 1)[0]
	notify := self.budget.CapacityNotify()
	if added.ask() {
		t.Fatalf("memory for every transport: %+v", self.budget.Stats())
	}
	if !isWoken(notify) {
		t.Error("a new transport waits, and those that could look for tcp are not woken")
	}
	notify = self.budget.CapacityNotify()
	if added.ask() || isWoken(notify) {
		t.Errorf("a new transport that waits asks again, and has the memory or wakes the others: %+v", self.budget.Stats())
	}
	probe, _ := first.startProbe(time.Hour, 3*time.Hour)
	if probe == nil {
		t.Fatalf("a new transport waits, and none looks for tcp: %+v", self.budget.Stats())
	}
	if probe, _ := second.startProbe(time.Hour, 3*time.Hour); probe != nil {
		t.Fatal("two transports look for tcp")
	}
	self.budget.endProbe(probe)
	for _, claim := range []*platformTransportBudgetReservation{first, second} {
		if probe, delay := claim.startProbe(time.Hour, 3*time.Hour); probe != nil || delay <= time.Hour-time.Minute || time.Hour < delay {
			t.Fatalf("the next look for tcp is due in %s, want %s", delay, time.Hour)
		}
	}
	self.budget.root.mutex.Lock()
	self.budget.probeTime = time.Now()
	self.budget.root.mutex.Unlock()
	if probe, _ = second.startProbe(time.Hour, 3*time.Hour); probe == nil {
		t.Fatal("none looks for tcp after the pause")
	}
	self.budget.proveByProbe(probe)
	if over, _ := self.budget.isProbeOver(probe); over {
		t.Error("the search is over while the new transport waits")
	}
	if moving := self.startMoves(); len(moving) != 1 {
		t.Errorf("%d transports leave their extenders, want 1: %+v", len(moving), self.budget.Stats())
	} else {
		moving[0].claim.endMove()
	}
	added.claim.stopWaiting()
	if over, _ := self.budget.isProbeOver(probe); !over {
		t.Error("nobody waits, and the search goes on")
	}
	first.setDisconnected()
	first.noteDial(true)
	if over, _ := self.budget.isProbeOver(probe); over {
		t.Error("the search is over while a transport dials")
	}
	first.park()
	if over, _ := self.budget.isProbeOver(probe); !over {
		t.Error("the only transport that is not connected is held, and the search goes on")
	}
}

// The platform answered a direct dial that it had too many, and a new transport was given
// its first claim. Its runner is only starting and has not dialed. It will show whether the
// platform takes connections again, so nobody leaves an extender for the other one that
// waits. Once it is held it shows nothing, and one leaves.
func TestATransportWithItsFirstClaimShowsWhetherThePlatformTakesConnections(t *testing.T) {
	self := newMoveTestBudget(t, 2, 2, 1)
	waiting := self.waiting[0]
	waiting.claim.dropCarrierRoom()
	waiting.claim.stopWaiting()
	self.direct[0].claim.proveDirect()
	self.direct[1].claim.setDisconnected()
	self.direct[1].claim.Release()
	self.direct[0].claim.noteRateLimited()
	added := newLeaseTestTransports(t, self.budget, 1)[0]
	// as Acquire does, before there is a runner
	if acquired, _, _ := added.claim.TryAcquireOrPreempt(false); !acquired || waiting.ask() {
		t.Fatalf("memory for more or fewer than the new transport: %+v", self.budget.Stats())
	}
	if moving := self.startMoves(); 0 < len(moving) {
		t.Errorf("%d transports leave their extenders, and the new one is about to dial: %+v", len(moving), self.budget.Stats())
		moving[0].claim.endMove()
	}
	added.claim.park()
	if moving := self.startMoves(); len(moving) != 1 {
		t.Errorf("%d transports leave their extenders, want 1: %+v", len(moving), self.budget.Stats())
	}
}

// Whether the budget woke those that watch it since they took notify.
func isWoken(notify <-chan struct{}) bool {
	select {
	case <-notify:
		return true
	default:
		return false
	}
}

// An extender carries two transports, a third is connected without one and has proven
// tcp, and nobody waits, so none leaves its extender. Then a fourth begins to wait, in
// each of the ways to wait for a claim. The memory of one carrier is what it needs, and
// the two are woken to see that. They used to sleep until something else happened, and
// on a quiet phone the fourth had no connection for as long. A claim that waits already
// wakes nobody when it asks again.
func TestAClaimThatBeginsToWaitWakesThoseThatCanLeaveTheirExtenders(t *testing.T) {
	for _, waits := range []struct {
		what  string
		start func(ctx context.Context, late *leaseTestTransport)
	}{
		{what: "TryAcquireOrPreempt", start: func(_ context.Context, late *leaseTestTransport) { late.ask() }},
		{what: "Acquire", start: func(ctx context.Context, late *leaseTestTransport) { go late.claim.Acquire(ctx) }},
		{what: "whenAdmitted", start: func(ctx context.Context, late *leaseTestTransport) { late.claim.whenAdmitted(ctx, func() {}) }},
	} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer synctest.Wait()
			defer cancel()
			self := newMoveTestBudget(t, 2, 1, 1)
			late := self.waiting[0]
			late.claim.dropCarrierRoom()
			late.claim.stopWaiting()
			self.direct[0].claim.proveDirect()
			if moving := self.startMoves(); 0 < len(moving) {
				t.Fatalf("%s: %d transports leave their extenders, and nobody waits: %+v", waits.what, len(moving), self.budget.Stats())
			}
			notify := self.budget.CapacityNotify()
			waits.start(ctx, late)
			synctest.Wait()
			if late.claim.IsAcquired() {
				t.Fatalf("%s: memory for every transport: %+v", waits.what, self.budget.Stats())
			}
			if !isWoken(notify) {
				t.Errorf("%s: a transport begins to wait, and those that could leave their extenders for it are not woken", waits.what)
			}
			notify = self.budget.CapacityNotify()
			if late.ask() || isWoken(notify) {
				t.Errorf("%s: a transport that waits asks again, and has the memory or wakes the others: %+v", waits.what, self.budget.Stats())
			}
			if moving := self.startMoves(); len(moving) != 1 {
				t.Errorf("%s: %d transports leave their extenders, want 1: %+v", waits.what, len(moving), self.budget.Stats())
			}
		})
	}
}

// One of two transports leaves its extender for one that waits, and the other one stays
// for as long, since one leaves at a time. The dial of the first is called off, and the
// other one is woken and leaves.
func TestAMoveThatIsCalledOffWakesTheOthers(t *testing.T) {
	self := newMoveTestBudget(t, 2, 1, 1)
	self.direct[0].claim.proveDirect()
	self.ask()
	moving := self.startMoves()
	if len(moving) != 1 || 0 < len(self.startMoves()) {
		t.Fatalf("%d transports leave their extenders, want 1: %+v", len(moving), self.budget.Stats())
	}
	notify := self.budget.CapacityNotify()
	moving[0].claim.endMove()
	if !isWoken(notify) {
		t.Error("the only transport that was leaving its extender does not, and nobody is woken")
	}
	if moving := self.startMoves(); len(moving) != 1 {
		t.Errorf("%d transports leave their extenders, want 1: %+v", len(moving), self.budget.Stats())
	}
}

// The direct dial of a transport that left its extender fails, and it is back.
func (self *moveTestBudget) failMove(t *testing.T, rateLimited bool) {
	t.Helper()
	moving := self.startMoves()
	if len(moving) != 1 {
		t.Fatalf("%d transports leave their extenders, want 1: %+v", len(moving), self.budget.Stats())
	}
	moving[0].leaveExtender()
	moving[0].claim.noteDial(true)
	moving[0].claim.failMove(time.Minute, 10*time.Minute, rateLimited)
	moving[0].connect(t)
}

// Two transports are connected without an extender. By the proof of the first one a
// transport leaves its extender for one that waits, and its dial fails. The two
// connections live on, and say nothing about tcp now, also the second one, which is up for
// long enough only then. When the stop of the moves is over nobody leaves an extender. One
// that has an extender looks for tcp. That search is not over because of the old
// connections, and does not go on because of them when nobody waits any more. By what it
// finds the next one leaves. When the platform had answered the
// dial that it takes no more connections, the old proofs still count, and the next one
// leaves by them.
func TestAMoveThatFailsEndsWhatOlderConnectionsProved(t *testing.T) {
	for _, rateLimited := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			self := newMoveTestBudget(t, 3, 2, 1)
			self.direct[0].claim.proveDirect()
			self.failMove(t, rateLimited)
			self.direct[1].claim.proveDirect()
			if moving := self.startMoves(); 0 < len(moving) {
				t.Fatalf("limit %t: a transport leaves its extender right after a move had failed", rateLimited)
			}
			time.Sleep(time.Minute + time.Second)
			synctest.Wait()
			moving := self.startMoves()
			if rateLimited {
				if len(moving) != 1 {
					t.Errorf("tcp works, and %d transports leave their extenders, want 1: %+v", len(moving), self.budget.Stats())
				}
				return
			}
			if 0 < len(moving) {
				t.Errorf("a transport leaves its extender by a proof from before the last dial: %+v", self.budget.Stats())
				moving[0].claim.endMove()
			}
			probe, delay := self.extended[0].claim.startProbe(time.Second, time.Minute)
			if probe == nil {
				t.Fatalf("nobody looks for tcp, and asks again after %s: %+v", delay, self.budget.Stats())
			}
			if over, _ := self.budget.isProbeOver(probe); over {
				t.Error("the search for tcp is over because of the old connections")
			}
			self.waiting[0].claim.stopWaiting()
			if over, _ := self.budget.isProbeOver(probe); !over {
				t.Error("nobody waits, and the search goes on because of the old connections")
			}
			self.ask()
			self.budget.proveByProbe(probe)
			if moving := self.startMoves(); len(moving) != 1 {
				t.Errorf("tcp is proven again, and %d transports leave their extenders, want 1: %+v", len(moving), self.budget.Stats())
			}
		})
	}
}

// A direct connection is older than the dial of a move that failed. That it lasts does
// not end the stop of the moves, in which the budget keeps the memory for the transport
// that moved to return to its extender. That a newer one lasts does.
func TestAnOldDirectConnectionThatLastsDoesNotEndTheStop(t *testing.T) {
	self := newMoveTestBudget(t, 3, 2, 1)
	self.direct[0].claim.proveDirect()
	self.failMove(t, false)
	self.direct[0].claim.noteDirectLasted()
	if !self.direct[0].claim.areMovesStopped() {
		t.Error("the stop is over because a connection from before it lasts")
	}
	self.direct[1].claim.setDisconnected()
	self.direct[1].claim.noteDial(true)
	self.direct[1].claim.setConnected(false)
	self.direct[1].claim.proveDirect()
	self.direct[1].claim.noteDirectLasted()
	if self.direct[1].claim.areMovesStopped() {
		t.Error("a direct connection from after the stop lasts, and the stop goes on")
	}
}

// Nobody waits when the stop of the moves after a failed one is over. A transport that had
// a connection before begins to wait later. The ones with an extender are woken, to look
// for tcp for it.
func TestATransportThatWaitsAfterAFailedMoveWakesTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		self := newMoveTestBudget(t, 3, 2, 1)
		waiting := self.waiting[0]
		self.direct[0].claim.proveDirect()
		self.failMove(t, false)
		waiting.claim.stopWaiting()
		time.Sleep(time.Minute + time.Second)
		synctest.Wait()
		if probe, _ := self.extended[0].claim.startProbe(time.Second, time.Minute); probe != nil {
			t.Fatal("a transport looks for tcp, and nobody waits")
		}
		notify := self.budget.CapacityNotify()
		if waiting.ask() {
			t.Fatalf("memory for every transport: %+v", self.budget.Stats())
		}
		if !isWoken(notify) {
			t.Error("a transport waits, and those that could look for tcp are not woken")
		}
		if probe, delay := self.extended[0].claim.startProbe(time.Second, time.Minute); probe == nil {
			t.Errorf("nobody looks for tcp, and asks again after %s: %+v", delay, self.budget.Stats())
		}
	})
}

// Moves that failed go on once the network changed and tcp is proven on the new
// one, and not before it is.
func TestMovesOffAnExtenderGoOnAfterANetworkChange(t *testing.T) {
	self := newMoveTestBudget(t, 2, 1, 2)
	self.direct[0].claim.proveDirect()
	moving := self.startMoves()
	if len(moving) != 1 {
		t.Fatalf("%d transports left their extenders, want 1", len(moving))
	}
	moving[0].leaveExtender()
	moving[0].claim.stopMoves(time.Minute, 10*time.Minute)
	moving[0].connect(t)
	self.direct[0].claim.proveDirect()
	if moving := self.startMoves(); 0 < len(moving) {
		t.Fatal("a transport left its extender after a move had failed")
	}

	for _, transport := range append(append([]*leaseTestTransport{}, self.extended...), self.direct...) {
		transport.claim.startOnNewNetwork()
	}
	if moving := self.startMoves(); 0 < len(moving) {
		t.Fatal("a transport left its extender for what tcp was on the network before")
	}
	self.direct[0].claim.setConnected(false)
	self.direct[0].claim.proveDirect()
	if moving := self.startMoves(); len(moving) != 1 {
		t.Fatalf("%d transports left their extenders on the new network, want 1: %+v", len(moving), self.budget.Stats())
	}
}

// Two transports have left their extenders, one after the other, and both lost their
// direct connections soon. Each asks for the memory to return after closeCount of the
// others have closed, and returned is how many have it.
func newMoveTestReturns(t *testing.T) (self *moveTestBudget, moved []*leaseTestTransport, returned func(closeCount int) (count int)) {
	t.Helper()
	self = newMoveTestBudget(t, 2, 1, 4)
	self.direct[0].claim.proveDirect()
	for range 2 {
		moving := self.startMoves()
		if len(moving) != 1 {
			t.Fatalf("%d transports leave their extenders, want 1: %+v", len(moving), self.budget.Stats())
		}
		moving[0].leaveExtender()
		moving[0].claim.setConnected(false)
		moving[0].claim.proveDirect()
		moved = append(moved, moving[0])
		self.ask()
	}
	if len(self.waiting) != 0 {
		t.Fatalf("no memory for the one that waited: %+v", self.budget.Stats())
	}
	moved[0].claim.stopMoves(time.Minute, 10*time.Minute)
	for _, transport := range moved {
		transport.claim.setDisconnected()
		if !transport.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
			t.Fatalf("%s keeps its claim: %+v", transport.name, self.budget.Stats())
		}
	}
	returned = func(closeCount int) (count int) {
		for range closeCount {
			self.direct[0].claim.Release()
			self.direct = self.direct[1:]
		}
		for range 2 {
			for _, transport := range moved {
				if !transport.claim.IsAcquired() {
					transport.ask()
				}
			}
		}
		for _, transport := range moved {
			if transport.claim.IsAcquired() {
				count += 1
			}
		}
		return
	}
	return
}

// There is memory for one of two transports to return to its extender, and it does.
// The other one follows once there is memory for it too. The budget keeps memory for
// both, and each used to leave the other's free, so that none returned.
func TestTransportsThatReturnToTheirExtendersDoNotWaitForEachOther(t *testing.T) {
	self, moved, returned := newMoveTestReturns(t)
	if count := returned(1); count != 1 {
		t.Fatalf("%d transports return to their extenders, want 1: %+v", count, self.budget.Stats())
	}
	if count := returned(3); count != 2 {
		t.Fatalf("%d transports have returned to their extenders, want both: %+v", count, self.budget.Stats())
	}
	for _, transport := range moved {
		transport.connect(t)
	}
}

// One of two transports has the memory to return to its extender, and the other one
// waits for its own. The first one's extender connects it: its carrier is part of that
// memory. The carrier used to leave the other's memory free, so the dial was refused
// the memory that its transport had, and the transport lost its way back.
func TestTheCarrierOfATransportThatReturnsDoesNotWaitForAnotherThatDoes(t *testing.T) {
	self, moved, returned := newMoveTestReturns(t)
	if count := returned(1); count != 1 {
		t.Fatalf("%d transports return to their extenders, want 1: %+v", count, self.budget.Stats())
	}
	for _, transport := range moved {
		if transport.claim.IsAcquired() {
			transport.connect(t)
		}
	}
	if count := returned(3); count != 2 {
		t.Fatalf("%d transports have returned to their extenders, want both: %+v", count, self.budget.Stats())
	}
}

// A transport that is to return to its extender closes. The budget keeps no memory
// for it any more, and another transport has it.
func TestATransportThatClosesGivesBackTheMemoryForItsWayBack(t *testing.T) {
	self := newMoveTestBudget(t, 1, 1, 1)
	moved := self.extended[0]
	self.direct[0].claim.proveDirect()
	if moving := self.startMoves(); len(moving) != 1 {
		t.Fatalf("%d transports leave their extenders, want 1: %+v", len(moving), self.budget.Stats())
	}
	moved.leaveExtender()
	moved.claim.setConnected(false)
	moved.claim.setDisconnected()
	moved.claim.stopMoves(time.Minute, 10*time.Minute)
	if !moved.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
		t.Fatalf("the transport that is to return keeps its claim: %+v", self.budget.Stats())
	}
	waiting := self.waiting[0]
	if waiting.ask() {
		t.Fatalf("another transport has the memory: %+v", self.budget.Stats())
	}
	moved.claim.Release()
	if !waiting.ask() {
		t.Fatalf("the memory of a closed transport is still kept: %+v", self.budget.Stats())
	}
	waiting.connect(t)
}

// A transport has left its extender, and the direct connection is lost soon. The
// budget keeps the memory for its way back. Another transport waits for the same
// memory, and is before it in the queue. The one that the memory is kept for has it
// first. With the other one before it, neither was admitted.
func TestTheWayBackToAnExtenderGoesBeforeTheQueue(t *testing.T) {
	self := newMoveTestBudget(t, 1, 1, 1)
	moved, waiting := self.extended[0], self.waiting[0]
	// it dials without its extender while the other one dials with one
	moved.claim.setDisconnected()
	waiting.claim.dropCarrierRoom()
	self.addMemory(carrierRoomTestH1ByteCount)
	if !waiting.ask() {
		t.Fatalf("no h1: %+v", self.budget.Stats())
	}
	waiting.failDial(t)
	self.addMemory(-carrierRoomTestH1ByteCount)
	moved.claim.setConnected(true)
	// it is before the one that moves in the queue
	moved.claim.roomSequence = waiting.claim.roomSequence + 1
	if waiting.ask() {
		t.Fatalf("there is memory: %+v", self.budget.Stats())
	}

	self.direct[0].claim.proveDirect()
	if moving := self.startMoves(); len(moving) != 1 {
		t.Fatalf("%d transports left their extenders, want 1: %+v", len(moving), self.budget.Stats())
	}
	moved.leaveExtender()
	moved.claim.setConnected(false)
	moved.claim.setDisconnected()
	moved.claim.stopMoves(time.Minute, 10*time.Minute)
	if !moved.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
		t.Fatalf("the transport that is to return keeps its claim: %+v", self.budget.Stats())
	}
	// both wait, and then both ask again
	for range 2 {
		for _, transport := range []*leaseTestTransport{waiting, moved} {
			if !transport.claim.IsAcquired() {
				transport.ask()
			}
		}
	}
	if waiting.claim.IsAcquired() || !moved.claim.IsAcquired() {
		t.Fatalf("the transport that is to return has its memory: %t, and the other one: %t: %+v", moved.claim.IsAcquired(), waiting.claim.IsAcquired(), self.budget.Stats())
	}
	moved.connect(t)
}

// A transport waits for h1 alone behind the lease of another, as its last dial
// failed. That other one is connected over h1 and does not use the lease, so the
// memory of an extender's carrier does connect the first one, and the transport
// with the extender leaves it.
func TestATransportLeavesItsExtenderThoughALeaseOfAConnectedOneWaits(t *testing.T) {
	self := newMoveTestBudget(t, 1, 1, 1)
	waiting := self.waiting[0]
	self.addMemory(leaseTestPlace)
	if !waiting.ask() {
		t.Fatalf("no h1: %+v", self.budget.Stats())
	}
	waiting.failDial(t)
	self.addMemory(-leaseTestPlace)
	waiting.claim.dropCarrierRoom()
	self.direct[0].claim.proveDirect()
	waiting.claim.noteDial(true)
	waiting.failTurn()
	if waiting.ask() || self.direct[0].askLease() {
		t.Fatalf("there is memory: %+v", self.budget.Stats())
	}
	if moving := self.startMoves(); len(moving) != 1 {
		t.Fatalf("%d transports left their extenders, want 1: %+v", len(moving), self.budget.Stats())
	}
}

// Every transport found its memory at its first dial, one of them that for its
// extender too, and there is none for the last. The proof that tcp works wakes the
// one with the extender, which leaves it for the last. It used to learn of the proof
// only if a transport had been refused the memory for an extender before.
func TestAProofWakesATransportThatFoundItsExtendersMemoryAtOnce(t *testing.T) {
	budget := NewPlatformTransportBudget(leaseTestPlace+2*carrierRoomTestH1ByteCount-1, 0)
	extended := newCarrierRoomTestTransport(budget, "extended", 0)
	extended.claim.noteDial(true)
	if !extended.ask() {
		t.Fatalf("no h1: %+v", budget.Stats())
	}
	extended.connect(t)
	direct := newCarrierRoomTestTransport(budget, "direct", 0)
	direct.claim.noteDial(true)
	if !direct.ask() {
		t.Fatalf("no h1: %+v", budget.Stats())
	}
	direct.claim.setConnected(false)
	last := newCarrierRoomTestTransport(budget, "last", 0)
	if last.ask() {
		t.Fatalf("there is memory for all: %+v", budget.Stats())
	}

	notify := budget.CapacityNotify()
	if extended.claim.startMove() {
		t.Fatal("the transport leaves its extender before tcp is proven")
	}
	direct.claim.proveDirect()
	select {
	case <-notify:
	default:
		t.Error("the proof does not wake the transport with the extender")
	}
	if !extended.claim.startMove() {
		t.Errorf("the transport stays with its extender: %+v", budget.Stats())
	}
}

// The next one for an extender's memory also dials without its extender, and has to
// wait: another transport dials with the memory for both. Then tcp is proven. It has
// the memory for h1 alone at once, and does not wait for its extender's any more.
func TestAProofEndsTheWaitOfTheNextForAnExtendersMemory(t *testing.T) {
	budget := NewPlatformTransportBudget(leaseTestPlace+2*carrierRoomTestH1ByteCount, 0)
	direct := newCarrierRoomTestTransport(budget, "direct", 0)
	dialing := newCarrierRoomTestTransport(budget, "dialing", 0)
	next := newCarrierRoomTestTransport(budget, "next", 0)
	for _, transport := range []*carrierRoomTestTransport{direct, dialing, next} {
		transport.claim.noteDial(true)
		if !transport.ask() {
			t.Fatalf("%s got no h1: %+v", transport.name, budget.Stats())
		}
	}
	direct.claim.setConnected(false)
	for _, transport := range []*carrierRoomTestTransport{dialing, next} {
		if !transport.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
			t.Fatalf("%s did not give its h1 claim back", transport.name)
		}
	}
	if !dialing.ask() || next.ask() {
		t.Fatalf("not one transport has the memory for a carrier: %+v", budget.Stats())
	}
	next.claim.acceptDirect()
	if next.ask() || !next.claim.isNextForRoom() {
		t.Fatalf("the next one does not wait for its extender's memory: %+v", budget.Stats())
	}

	direct.claim.proveDirect()
	if !next.ask() || next.claim.hasRoom() {
		t.Fatalf("no memory for h1 alone once tcp is proven: %+v", budget.Stats())
	}
	if _, goesDirect := next.claim.startDirectDial(); !goesDirect {
		t.Error("the dial does not leave the extenders out")
	}
}

// tcp is proven, and a transport waits for h1 alone when the delay after which it
// also dials without its extender is over. Then the direct connection is lost soon,
// and the transport waits for its extender again, but not for that alone: it still
// takes the memory for h1. It used to wait for both until its extender's turn, and
// did not dial for as long as others had that memory.
func TestATransportStillDialsDirectlyWhenAProofEnds(t *testing.T) {
	self := newMoveTestBudget(t, 1, 1, 1)
	waiting := self.waiting[0]
	self.direct[0].claim.proveDirect()
	if waiting.ask() || !waiting.claim.goesDirect() {
		t.Fatalf("tcp is proven, and the transport does not wait for h1 alone: %+v", self.budget.Stats())
	}
	waiting.claim.acceptDirect()
	self.direct[0].claim.stopMoves(time.Minute, 10*time.Minute)
	if waiting.claim.goesDirect() {
		t.Fatal("the proof still counts")
	}
	self.addMemory(1)
	if !waiting.ask() {
		t.Errorf("there is memory for h1 alone, and the transport does not have it: %+v", self.budget.Stats())
	}
}

// A proof makes a transport that waits for its extender's carrier dial without it,
// once. When that dial fails while the proof stands, the transport waits for the
// carrier again, and the next proof is worth another dial.
func TestAProofIsWorthOneDialOfATransportThatWaits(t *testing.T) {
	self := newMoveTestBudget(t, 1, 1, 1)
	waiting := self.waiting[0]
	waitsForCarrier := func() bool {
		self.budget.root.mutex.Lock()
		defer self.budget.root.mutex.Unlock()
		return waiting.claim.carrierByteCount == carrierRoomTestCarrierByteCount
	}
	if !waitsForCarrier() {
		t.Fatal("the transport does not wait for its extender's carrier")
	}
	for range 2 {
		self.direct[0].claim.proveDirect()
		if waitsForCarrier() {
			t.Fatal("tcp is proven, and the transport waits for its extender's carrier")
		}
		self.addMemory(carrierRoomTestH1ByteCount)
		if !waiting.ask() {
			t.Fatalf("no h1: %+v", self.budget.Stats())
		}
		waiting.claim.noteDial(true)
		if _, direct := waiting.claim.startDirectDial(); !direct {
			t.Fatal("the dial by a proof does not leave the extenders out")
		}
		waiting.failDial(t)
		self.addMemory(-carrierRoomTestH1ByteCount)
		if waiting.ask() || !waitsForCarrier() {
			t.Fatal("the transport does not wait for its extender's carrier after the dial")
		}
		if _, direct := waiting.claim.startDirectDial(); direct {
			t.Fatal("a proof is worth a second dial")
		}
	}
}

// The last dial of the claim that waits failed.
func (self *leaseTestTransport) failTurn() {
	self.claim.budget.root.mutex.Lock()
	defer self.claim.budget.root.mutex.Unlock()
	self.claim.turnOver = true
}

// tcp works, and the lease of another transport holds the memory of an h1 claim
// that waits. Once tcp is proven the claim gets it when the lease connects
// nobody: h3 has not connected, and the claim used to wait for the end of the
// lease's turn, or the lease's transport is connected directly, and h3 used to
// drain beside it for up to a minute. When h3 carries the transport that waits
// too, the direct connection has to prove tcp itself first. A lease that h3
// connected, or connects again, stays.
func TestAProofGoesBeforeALeaseThatConnectsNobody(t *testing.T) {
	// h3 carries the transport or not, with a lease that costs no memory
	setCarried := func(waiting *leaseTestTransport, carried bool) {
		waiting.claim.budget.root.mutex.Lock()
		defer waiting.claim.budget.root.mutex.Unlock()
		waiting.lease.acquired, waiting.lease.connectedModeCount = carried, 0
		if carried {
			waiting.lease.connectedModeCount = 1
		}
	}
	for _, leaseCase := range []struct {
		state   string
		change  func(leased *leaseTestTransport)
		overH1  bool
		carried bool
		revoked bool
	}{
		{state: "h3 has not connected", change: func(leased *leaseTestTransport) {}, revoked: true},
		{state: "h3 is connected", change: func(leased *leaseTestTransport) { leased.setH3Connected(true) }},
		{state: "h3 connects again", change: func(leased *leaseTestTransport) {
			leased.setH3Connected(true)
			leased.setH3Connected(false)
		}},
		{state: "h3 is connected, and h1 through an extender", overH1: true, change: func(leased *leaseTestTransport) {
			leased.setH3Connected(true)
			leased.claim.setConnected(true)
		}},
		{state: "h3 is connected, and h1 since a moment", overH1: true, change: func(leased *leaseTestTransport) {
			leased.setH3Connected(true)
			leased.claim.setConnected(false)
		}, revoked: true},
		{state: "h3 is connected, and h1 since a moment, and h3 carries the one that waits", overH1: true, carried: true, change: func(leased *leaseTestTransport) {
			leased.setH3Connected(true)
			leased.claim.setConnected(false)
		}},
		{state: "h3 is connected, and h1 proves tcp", overH1: true, carried: true, change: func(leased *leaseTestTransport) {
			leased.setH3Connected(true)
			leased.claim.setConnected(false)
			leased.claim.proveDirect()
		}, revoked: true},
	} {
		h1Count := ByteCount(2)
		if leaseCase.overH1 {
			h1Count += 1
		}
		budget := NewPlatformTransportBudget(h1Count*carrierRoomTestH1ByteCount+leaseTestH3ByteCount-1, 0)
		transports := newLeaseTestTransports(t, budget, 3)
		for _, transport := range transports {
			transport.claim.noteDial(true)
			transport.refuseWithoutMemory(t)
		}
		proving, waiting, leased := transports[0], transports[1], transports[2]
		holding := []*leaseTestTransport{proving}
		if leaseCase.overH1 {
			holding = append(holding, leased)
		}
		for _, transport := range holding {
			transport.claim.dropCarrierRoom()
			if !transport.ask() {
				t.Fatalf("%s: no h1: %+v", leaseCase.state, budget.Stats())
			}
		}
		proving.claim.setConnected(false)
		if !leased.askLease() {
			t.Fatalf("%s: no h3 lease: %+v", leaseCase.state, budget.Stats())
		}
		leaseCase.change(leased)
		if leaseCase.carried {
			setCarried(waiting, true)
		}
		proving.claim.proveDirect()
		if waiting.ask() {
			t.Fatalf("%s: h1 has room beside the lease: %+v", leaseCase.state, budget.Stats())
		}
		want := map[bool]uint64{true: 1}[leaseCase.revoked]
		if revokedCount := budget.Stats().PreemptedH3Count; uint64(revokedCount) != want {
			t.Errorf("%s: %d leases were revoked for h1, want %d", leaseCase.state, revokedCount, want)
		}
		if leaseCase.carried {
			setCarried(waiting, false)
		}
	}
}
