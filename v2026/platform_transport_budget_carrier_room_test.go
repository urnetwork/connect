package connect

import (
	"context"
	"math/rand"
	"slices"
	"strconv"
	"testing"
	"time"
)

const (
	carrierRoomTestH1ByteCount      = ByteCount(600)
	carrierRoomTestCarrierByteCount = ByteCount(1000)
)

// An h1 transport's memory as the budget sees it: its h1 claim, and the claim of
// the extender carrier it dials.
type carrierRoomTestTransport struct {
	name    string
	claim   *platformTransportBudgetReservation
	carrier *platformTransportBudgetReservation
	// of its extender's carrier, zero for carrierRoomTestCarrierByteCount
	carrierByteCount ByteCount
}

func (self *carrierRoomTestTransport) extenderCarrierByteCount() ByteCount {
	if 0 < self.carrierByteCount {
		return self.carrierByteCount
	}
	return carrierRoomTestCarrierByteCount
}

func newCarrierRoomTestTransport(budget *PlatformTransportBudget, name string, priority int) *carrierRoomTestTransport {
	return &carrierRoomTestTransport{
		name:  name,
		claim: budget.registerWithPriority(platformTransportBudgetH1, carrierRoomTestH1ByteCount, true, priority),
	}
}

// One pass at admission.
func (self *carrierRoomTestTransport) ask() bool {
	acquired, _, _ := self.claim.TryAcquireOrPreempt(false)
	if acquired {
		self.startDialing()
	}
	return acquired
}

// Its runner dials once it has the claim.
func (self *carrierRoomTestTransport) startDialing() {
	self.claim.budget.root.mutex.Lock()
	defer self.claim.budget.root.mutex.Unlock()
	self.claim.setDialingLocked(true)
}

// Dials an extender: whether its carrier got its memory.
func (self *carrierRoomTestTransport) dial() bool {
	carrier := self.claim.budget.registerExtenderCarrier(self.extenderCarrierByteCount(), false, self.claim)
	if !carrier.TryAcquire() {
		carrier.Release()
		return false
	}
	self.carrier = carrier
	return true
}

func (self *carrierRoomTestTransport) connect(t *testing.T) {
	t.Helper()
	if !self.dial() {
		t.Fatalf("%s holds its carrier's room, and its carrier was refused: %+v", self.name, self.claim.budget.Stats())
	}
	self.claim.setConnected(true)
}

// Transports that hold h1 alone, and are refused their carrier, give the claim
// back and wait for both.
func (self *carrierRoomTestTransport) refuse(t *testing.T) {
	t.Helper()
	if !self.ask() {
		t.Fatalf("%s got no h1", self.name)
	}
	if self.dial() {
		t.Fatalf("%s got a carrier", self.name)
	}
	if !self.claim.giveBackForCarrier(self.extenderCarrierByteCount(), false) {
		t.Fatalf("%s did not give its claim back", self.name)
	}
}

// Passes of every transport, in the order given, until none is admitted. The
// names of those admitted, in order.
func carrierRoomTestPasses(transports []*carrierRoomTestTransport) (admitted []string) {
	for {
		progress := false
		for _, transport := range transports {
			if !transport.claim.IsAcquired() && transport.ask() {
				admitted = append(admitted, transport.name)
				progress = true
			}
		}
		if !progress {
			return
		}
	}
}

// The places go in one order, whichever transport asks first: one to each
// priority that has none, the window's before the device's own, and then to the
// window's transports by age.
func TestH1ClaimsThatWaitForACarrierAreAdmittedInOneOrder(t *testing.T) {
	const placeByteCount = carrierRoomTestH1ByteCount + carrierRoomTestCarrierByteCount
	for seed := range int64(20) {
		budget := NewPlatformTransportBudget(4*placeByteCount, 0)
		blocker := budget.register(platformTransportBudgetExtender, 4*placeByteCount-carrierRoomTestH1ByteCount, false)
		if !blocker.TryAcquire() {
			t.Fatal("no blocker")
		}
		transports := []*carrierRoomTestTransport{}
		for i := range 6 {
			transports = append(transports, newCarrierRoomTestTransport(budget, "window "+strconv.Itoa(i), PlatformTransportBudgetPriorityForeground))
		}
		for i := range 2 {
			transports = append(transports, newCarrierRoomTestTransport(budget, "own "+strconv.Itoa(i), PlatformTransportBudgetPriorityBackground))
		}
		for _, transport := range transports {
			transport.refuse(t)
		}
		asking := slices.Clone(transports)
		rand.New(rand.NewSource(seed)).Shuffle(len(asking), func(i int, j int) {
			asking[i], asking[j] = asking[j], asking[i]
		})
		if admitted := carrierRoomTestPasses(asking); len(admitted) != 0 {
			t.Fatalf("seed %d: %v were admitted into a full budget", seed, admitted)
		}
		blocker.Release()
		admitted := carrierRoomTestPasses(asking)
		if want := []string{"window 0", "own 0", "window 1", "window 2"}; !slices.Equal(admitted, want) {
			t.Fatalf("seed %d: admitted %v, want %v", seed, admitted, want)
		}
		if stats := budget.Stats(); stats.UsedByteCount != 4*carrierRoomTestH1ByteCount ||
			stats.CarrierRoomByteCount != 4*carrierRoomTestCarrierByteCount {
			t.Fatalf("seed %d: %+v", seed, stats)
		}
		for _, transport := range transports {
			if transport.claim.IsAcquired() {
				transport.connect(t)
			}
		}
		if stats := budget.Stats(); stats.UsedByteCount != stats.TotalByteCount || stats.CarrierRoomByteCount != 0 {
			t.Fatalf("seed %d: %+v", seed, stats)
		}
	}
}

// Tcp is blocked, and three transports take turns with the memory for one
// extender's carrier. One of them has bad luck at every turn: it has waited for long
// enough, and dials without its extender beside the one that has the memory, until
// just after that has ended. It keeps its place, and dials with the memory at one of
// the next turns. It used to go behind the others each time, and never dialed
// through its extender, which may be the only one that works.
func TestATransportThatDialedWithoutItsExtenderKeepsItsPlaceForIt(t *testing.T) {
	budget := NewPlatformTransportBudget(2*carrierRoomTestH1ByteCount+carrierRoomTestCarrierByteCount, 0)
	transports := []*carrierRoomTestTransport{}
	for _, name := range []string{"a", "b", "unlucky"} {
		transport := newCarrierRoomTestTransport(budget, name, 0)
		if !transport.ask() || !transport.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
			t.Fatalf("%s got no h1, or kept it: %+v", name, budget.Stats())
		}
		transports = append(transports, transport)
	}
	dialing, waiting, unlucky := transports[0], transports[1], transports[2]
	if !dialing.ask() || waiting.ask() || unlucky.ask() {
		t.Fatalf("not one transport has the memory for a carrier: %+v", budget.Stats())
	}

	for turn := range 20 {
		unlucky.claim.acceptDirect()
		if waiting.ask() || !unlucky.ask() || unlucky.claim.hasRoom() {
			t.Fatalf("turn %d: no dial without an extender beside the one with it: %+v", turn, budget.Stats())
		}
		// the dial with the memory fails, and then the one without
		if !dialing.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, true) || dialing.ask() || !waiting.ask() {
			t.Fatalf("turn %d: the next one has not the memory: %+v", turn, budget.Stats())
		}
		if !unlucky.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, true) || unlucky.ask() {
			t.Fatalf("turn %d: two have the memory: %+v", turn, budget.Stats())
		}
		dialing, waiting = waiting, dialing
		if unlucky.claim.isNextForRoom() {
			if !dialing.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, true) || waiting.ask() || !unlucky.ask() {
				t.Fatalf("turn %d: the next one has not the memory: %+v", turn, budget.Stats())
			}
			unlucky.connect(t)
			return
		}
	}
	t.Errorf("a transport had no dial through its extender in 20 turns: %+v", budget.Stats())
}

// The next transport for the memory of an extender's carrier waits for the dials
// that have it, over h1 or h3, as they end soon. It does not wait for a
// connection.
func TestTheNextForAnExtendersMemoryWaitsForDialsAlone(t *testing.T) {
	for _, connected := range []bool{false, true} {
		for _, overH3 := range []bool{false, true} {
			budget := NewPlatformTransportBudget(leaseTestPlace+carrierRoomTestH1ByteCount, 0)
			transports := newLeaseTestTransports(t, budget, 2)
			other, next := transports[0], transports[1]
			if !other.ask() || !next.ask() {
				t.Fatalf("a transport has no h1: %+v", budget.Stats())
			}
			if overH3 {
				other.claim.Release()
			}
			next.giveBack(t)
			// 1 B less than h1 and a carrier is free beside the other transport
			budget.SetWithheld(1, 0)
			if overH3 {
				budget.root.mutex.Lock()
				other.lease.acquireLocked(false)
				budget.root.mutex.Unlock()
				other.setH3Connected(connected)
			} else if connected {
				other.claim.setConnected(false)
			}
			if next.ask() {
				t.Fatalf("the next one has the memory: %+v", budget.Stats())
			}
			if waits := next.claim.isNextForRoom(); waits == connected {
				t.Errorf("another transport over h3: %t, connected: %t, and the next one waits for the memory: %t", overH3, connected, waits)
			}
		}
	}
}

// All the memory but an h1 claim's is held by a transport that does not dial, as
// while the network has no address of its family, or by the carrier of an API request
// to an extender. Nobody knows when it comes free, so the first of those that wait for
// an extender does not wait for it: one that can also connect without an extender
// dials so, and one that cannot keeps nobody else back. Both used to wait as for a
// dial that ends soon, the first of them for 30 s from dial to dial, the second for
// good. As soon as the memory comes free, or its transport dials, the first is
// next again.
func TestTheNextForAnExtendersMemoryWaitsForNothingThatLasts(t *testing.T) {
	for _, holder := range []string{"a transport that does not dial", "the carrier of a request"} {
		for _, mayDialDirect := range []bool{false, true} {
			budget := NewPlatformTransportBudget(leaseTestPlace+carrierRoomTestH1ByteCount, 0)
			parked := newCarrierRoomTestTransport(budget, "parked", 0)
			carrier := budget.registerExtenderCarrier(carrierRoomTestH1ByteCount, false, nil)
			first, direct := newCarrierRoomTestTransport(budget, "first", 0), newCarrierRoomTestTransport(budget, "direct", 0)
			for _, transport := range []*carrierRoomTestTransport{first, direct} {
				if !transport.ask() || !transport.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
					t.Fatalf("%s got no h1, or kept it: %+v", transport.name, budget.Stats())
				}
			}
			held, end := carrier, carrier.Release
			if holder == "a transport that does not dial" {
				held, end = parked.claim, parked.startDialing
			}
			if !held.TryAcquire() {
				t.Fatalf("no memory for %s: %+v", holder, budget.Stats())
			}
			if held == parked.claim {
				// as its runner does before it waits for the network
				held.park()
			}
			// 1 B less than h1 and a carrier is free beside it
			budget.SetWithheld(1, 0)
			direct.claim.dropCarrierRoom()
			if first.ask() {
				t.Fatalf("the first has the memory: %+v", budget.Stats())
			}
			if first.claim.isNextForRoom() {
				t.Errorf("the first waits for the memory of %s", holder)
			}
			want := []string{"direct"}
			if mayDialDirect {
				// there is memory for the h1 of both
				first.claim.acceptDirect()
				want = []string{"first", "direct"}
			}
			if admitted := carrierRoomTestPasses([]*carrierRoomTestTransport{first, direct}); !slices.Equal(admitted, want) {
				t.Errorf("admitted beside %s %v, want %v: %+v", holder, admitted, want, budget.Stats())
				continue
			}
			if mayDialDirect {
				continue
			}

			// that dial fails, and the memory comes free, or is about to
			if !direct.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, true) {
				t.Fatalf("the claim is not given back: %+v", budget.Stats())
			}
			end()
			first.ask()
			if !first.claim.IsAcquired() && !first.claim.isNextForRoom() {
				t.Errorf("the memory of %s comes free, and the first neither has it nor is next: %+v", holder, budget.Stats())
			}
		}
	}
}

// An extender connects one transport, and there is no memory for a second one beside
// it. The first of those that wait for an extender keeps nobody back: a transport that
// can connect without one dials at once. It used to wait behind the first, for as
// long as the connection stood. As soon as that ends, or the budget has more memory,
// the first one has the memory, and not the next, whichever asks before.
func TestATransportThatCanHaveNoMemoryHoldsNobodyUp(t *testing.T) {
	const placeByteCount = carrierRoomTestH1ByteCount + carrierRoomTestCarrierByteCount
	for _, grows := range []bool{false, true} {
		budget := NewPlatformTransportBudget(2*placeByteCount, 0)
		transports := []*carrierRoomTestTransport{}
		for _, name := range []string{"connected", "first", "second", "direct"} {
			transport := newCarrierRoomTestTransport(budget, name, 0)
			if !transport.ask() || !transport.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
				t.Fatalf("%s got no h1, or kept it: %+v", name, budget.Stats())
			}
			transports = append(transports, transport)
		}
		connected, first, second, direct := transports[0], transports[1], transports[2], transports[3]
		if !connected.ask() {
			t.Fatalf("no memory for a carrier: %+v", budget.Stats())
		}
		connected.connect(t)
		budget.SetWithheld(1, 0)
		direct.claim.dropCarrierRoom()
		waiting := []*carrierRoomTestTransport{second, first, direct}
		if admitted := carrierRoomTestPasses(waiting); !slices.Equal(admitted, []string{"direct"}) {
			t.Fatalf("admitted beside the connection %v, want the one that needs no extender: %+v", admitted, budget.Stats())
		}
		// its dial fails
		if !direct.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, true) {
			t.Fatalf("the claim is not given back: %+v", budget.Stats())
		}
		if grows {
			budget.SetWithheld(0, 0)
		} else {
			connected.carrier.Release()
			connected.claim.Release()
		}
		if admitted := carrierRoomTestPasses(waiting); !slices.Equal(admitted, []string{"first"}) {
			t.Fatalf("the budget grows: %t, admitted then %v, want the first: %+v", grows, admitted, budget.Stats())
		}
		first.connect(t)
	}
}

// An extender connects one transport and h3 another, and there is no memory for a
// second extender beside them, with what the budget keeps for the change of the
// second to h1. There is for another h3 and an h1 alone, and h3 has it, though the
// transport that waits for h1 alone had an extender's carrier the last time. h3 used
// to leave the memory for that carrier free, for as long as both connections stood.
func TestH3DoesNotWaitForATransportThatCanHaveNoMemory(t *testing.T) {
	budget := NewPlatformTransportBudget(leaseTestPlace+2*leaseTestH3ByteCount+2*carrierRoomTestH1ByteCount, 0)
	transports := newLeaseTestTransports(t, budget, 4)
	for _, transport := range transports {
		transport.refuseWithoutMemory(t)
	}
	extended, carried, other, direct := transports[0], transports[1], transports[2], transports[3]
	if !extended.ask() {
		t.Fatalf("no memory for a carrier: %+v", budget.Stats())
	}
	extended.connect(t)
	if !carried.askLease() {
		t.Fatalf("no memory for h3: %+v", budget.Stats())
	}
	carried.setH3Connected(true)
	// the others have dialed, and wait for their extenders again
	for _, transport := range transports[2:] {
		transport.claim.dropCarrierRoom()
		if !transport.ask() {
			t.Fatalf("%s has no memory for a dial without an extender: %+v", transport.name, budget.Stats())
		}
		transport.failDial(t)
		if transport.ask() {
			t.Fatalf("%s has the memory for an extender: %+v", transport.name, budget.Stats())
		}
	}
	direct.claim.acceptDirect()
	if direct.claim.hasRoom() || direct.claim.isNextForRoom() {
		t.Fatalf("there is memory for a second extender: %+v", budget.Stats())
	}
	if !other.askLease() {
		t.Fatalf("h3 waits for a transport that can have no memory: %+v", budget.Stats())
	}
	other.setH3Connected(true)
	if !direct.ask() {
		t.Fatalf("no memory for h1 alone beside h3: %+v", budget.Stats())
	}
	checkLeasesKept(t, transports, "the h1 claims that wait")
}

// A transport has waited for long enough to dial without its extender too, and there
// is no memory for that beside the dial of another. It is still in the queue behind
// a second one, and has the memory for its extender after that one's turn. It used to
// wait for a dial without one alone, and never came to its extender while the others
// took turns.
func TestATransportThatAlsoDialsWithoutItsExtenderStaysInTheQueue(t *testing.T) {
	budget := NewPlatformTransportBudget(carrierRoomTestH1ByteCount+carrierRoomTestCarrierByteCount, 0)
	transports := []*carrierRoomTestTransport{}
	for _, name := range []string{"first", "second", "last"} {
		transport := newCarrierRoomTestTransport(budget, name, 0)
		if !transport.ask() || !transport.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
			t.Fatalf("%s got no h1, or kept it: %+v", name, budget.Stats())
		}
		transports = append(transports, transport)
	}
	first, second, last := transports[0], transports[1], transports[2]
	if !first.ask() || second.ask() || last.ask() {
		t.Fatalf("not one transport has the memory for a carrier: %+v", budget.Stats())
	}
	last.claim.acceptDirect()
	if last.ask() || last.claim.hasRoom() {
		t.Fatalf("the last one is before the second: %+v", budget.Stats())
	}
	first.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, true)
	if admitted := carrierRoomTestPasses([]*carrierRoomTestTransport{last, first, second}); !slices.Equal(admitted, []string{"second"}) {
		t.Fatalf("admitted after the first %v: %+v", admitted, budget.Stats())
	}
	second.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, true)
	if admitted := carrierRoomTestPasses([]*carrierRoomTestTransport{second, first, last}); !slices.Equal(admitted, []string{"last"}) || !last.claim.hasRoom() {
		t.Fatalf("admitted after the second %v, the last one with the memory for its extender: %t: %+v", admitted, last.claim.hasRoom(), budget.Stats())
	}
	last.connect(t)
}

// The next transport for the memory of an extender's carrier waits for the dial
// that has it. Until that ends, the others dial without their extenders in the
// memory that is free beside it, and then the next one has the memory before any of
// them. It used to keep all of them back, and none could find out whether tcp works.
// When the budget has the memory for both, the next one does not wait.
func TestTheNextForAnExtendersMemoryKeepsNobodyBack(t *testing.T) {
	const placeByteCount = carrierRoomTestH1ByteCount + carrierRoomTestCarrierByteCount
	for _, freeByteCount := range []ByteCount{carrierRoomTestH1ByteCount, placeByteCount} {
		budget := NewPlatformTransportBudget(placeByteCount+freeByteCount, 0)
		transports := []*carrierRoomTestTransport{}
		for _, name := range []string{"next", "dialing", "direct 0", "direct 1"} {
			transport := newCarrierRoomTestTransport(budget, name, 0)
			if !transport.ask() || !transport.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
				t.Fatalf("%s got no h1, or kept it: %+v", name, budget.Stats())
			}
			transports = append(transports, transport)
		}
		next, dialing := transports[0], transports[1]
		if !dialing.ask() {
			t.Fatalf("no memory for a carrier: %+v", budget.Stats())
		}
		for _, transport := range transports[2:] {
			transport.claim.dropCarrierRoom()
		}

		want := []string{"direct 0"}
		if freeByteCount == placeByteCount {
			want = []string{"next"}
		}
		if admitted := carrierRoomTestPasses(transports); !slices.Equal(admitted, want) {
			t.Fatalf("admitted beside the dial of another transport %v, want %v: %+v", admitted, want, budget.Stats())
		}
		if next.claim.IsAcquired() {
			continue
		}
		dialing.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, true)
		if admitted := carrierRoomTestPasses([]*carrierRoomTestTransport{transports[3], dialing, next}); !slices.Equal(admitted, []string{"next"}) {
			t.Fatalf("admitted after that dial %v, want the next: %+v", admitted, budget.Stats())
		}
		next.connect(t)
	}
}

// A waiter for h1 and a carrier is not passed by smaller claims that come later,
// though they would fit, for as long as they keep coming.
func TestAWaiterForACarrierIsNotPassedBySmallerClaims(t *testing.T) {
	budget := NewPlatformTransportBudget(3*carrierRoomTestH1ByteCount+carrierRoomTestCarrierByteCount, 0)
	first := newCarrierRoomTestTransport(budget, "first", PlatformTransportBudgetPriorityForeground)
	blockers := []*platformTransportBudgetReservation{}
	for range 2 {
		blocker := budget.register(platformTransportBudgetExtender, carrierRoomTestH1ByteCount+carrierRoomTestCarrierByteCount/2, false)
		blockers = append(blockers, blocker)
	}
	waiter := newCarrierRoomTestTransport(budget, "waiter", PlatformTransportBudgetPriorityForeground)
	if !first.ask() || !waiter.ask() {
		t.Fatal("no h1")
	}
	for _, blocker := range blockers[:1] {
		if !blocker.TryAcquire() {
			t.Fatal("no blocker")
		}
	}
	if waiter.dial() || !waiter.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
		t.Fatal("the carrier was not refused")
	}
	if waiter.ask() {
		t.Fatal("the waiter fits")
	}
	for i := range 100 {
		small := newCarrierRoomTestTransport(budget, "small "+strconv.Itoa(i), PlatformTransportBudgetPriorityForeground)
		if required := budget.Stats().UsedByteCount + carrierRoomTestH1ByteCount; budget.Stats().TotalByteCount < required {
			t.Fatal("a small claim does not fit by itself")
		}
		if small.ask() {
			t.Fatalf("%s passed the waiter", small.name)
		}
		defer small.claim.Release()
	}
	first.claim.Release()
	if !waiter.ask() {
		t.Fatalf("the waiter was not admitted: %+v", budget.Stats())
	}
	waiter.connect(t)
}

// However many transports wait, with whatever sizes and priorities, whichever
// asks and whichever goes away first: while none holds memory one of them is
// admitted, so none holds another up.
func TestWaitersForCarriersDoNotHoldEachOtherUp(t *testing.T) {
	for seed := range int64(200) {
		random := rand.New(rand.NewSource(seed))
		budget := NewPlatformTransportBudget(ByteCount(2500+random.Intn(3000)), 1+random.Intn(6))
		waiting := []*platformTransportBudgetReservation{}
		for range 2 + random.Intn(12) {
			claim := budget.registerWithPriority(platformTransportBudgetH1, ByteCount(200+random.Intn(600)), true, random.Intn(3))
			waiting = append(waiting, claim)
			// each is refused its carrier, or waits for h1 alone
			if carrierByteCount := ByteCount(random.Intn(1500)); 0 < random.Intn(4) && claim.TryAcquire() {
				if !claim.giveBackForCarrier(carrierByteCount+1, random.Intn(2) == 0) {
					t.Fatalf("seed %d: not given back", seed)
				}
			}
		}
		held := []*platformTransportBudgetReservation{}
		for pass := 0; 0 < len(waiting); pass += 1 {
			if 1000 < pass {
				t.Fatalf("seed %d: %d claims wait forever: %+v", seed, len(waiting), budget.Stats())
			}
			random.Shuffle(len(waiting), func(i int, j int) {
				waiting[i], waiting[j] = waiting[j], waiting[i]
			})
			progress := false
			waiting = slices.DeleteFunc(waiting, func(claim *platformTransportBudgetReservation) bool {
				acquired, _, _ := claim.TryAcquireOrPreempt(false)
				if acquired {
					held = append(held, claim)
					progress = true
				}
				return acquired
			})
			if stats := budget.Stats(); stats.TotalByteCount < stats.UsedByteCount+stats.CarrierRoomByteCount {
				t.Fatalf("seed %d: overdrawn: %+v", seed, stats)
			}
			if !progress {
				if len(held) == 0 {
					t.Fatalf("seed %d: the budget is empty, and none of %d claims is admitted", seed, len(waiting))
				}
				i := random.Intn(len(held))
				held[i].Release()
				held = slices.Delete(held, i, i+1)
			}
		}
	}
}

// A connection that breaks leaves its carrier's room to its own redial. The
// transport that waits gets it neither when the carrier is released, nor when it
// closes and only delivers what was written before.
func TestABrokenConnectionKeepsTheRoomOfItsCarrier(t *testing.T) {
	const placeByteCount = carrierRoomTestH1ByteCount + carrierRoomTestCarrierByteCount
	for _, closing := range []bool{false, true} {
		// one place, h1 of another transport, and less than a second carrier
		budget := NewPlatformTransportBudget(placeByteCount+carrierRoomTestCarrierByteCount-1, 0)
		connected := newCarrierRoomTestTransport(budget, "connected", PlatformTransportBudgetPriorityForeground)
		waiter := newCarrierRoomTestTransport(budget, "waiter", PlatformTransportBudgetPriorityForeground)
		if !connected.ask() || !connected.dial() {
			t.Fatal("not connected")
		}
		connected.claim.setConnected(true)
		waiter.refuse(t)
		if waiter.ask() {
			t.Fatal("two fit")
		}

		broken := connected.carrier
		if closing {
			// ends at the first refusal, and is released a moment later
			broken.setClosing(func() {
				time.AfterFunc(time.Millisecond, broken.Release)
			})
		} else {
			broken.Release()
		}
		if !connected.claim.setDisconnected() {
			t.Fatal("no connection was over")
		}
		if waiter.ask() {
			t.Fatalf("closing=%v: the waiter took the broken connection's place", closing)
		}
		redial := budget.registerExtenderCarrier(carrierRoomTestCarrierByteCount, false, connected.claim)
		if !redial.tryAcquireAfterClosing(context.Background()) {
			t.Fatalf("closing=%v: the redial was refused: %+v", closing, budget.Stats())
		}
		if stats := budget.Stats(); stats.UsedByteCount != placeByteCount || stats.CarrierRoomByteCount != 0 {
			t.Fatalf("closing=%v: %+v", closing, stats)
		}
		// a transport that is to dial no extender gives the room up
		redial.Release()
		connected.claim.dropCarrierRoom()
		if !waiter.ask() {
			t.Fatalf("closing=%v: the waiter was not admitted: %+v", closing, budget.Stats())
		}
	}
}

// A connected transport keeps the room of the carrier it connected with alone:
// none when it connected without an extender, and not that of a dial that lost.
func TestAConnectionKeepsTheRoomOfItsOwnCarrierAlone(t *testing.T) {
	budget := NewPlatformTransportBudget(10*carrierRoomTestCarrierByteCount, 0)
	for _, extender := range []bool{false, true} {
		transport := newCarrierRoomTestTransport(budget, "transport", PlatformTransportBudgetPriorityForeground)
		if !transport.ask() || !transport.dial() {
			t.Fatal("no carrier")
		}
		lost := budget.registerExtenderCarrier(carrierRoomTestCarrierByteCount+100, false, transport.claim)
		if !lost.TryAcquire() {
			t.Fatal("no second carrier")
		}
		transport.claim.setConnected(extender)
		lost.Release()
		if !extender {
			transport.carrier.Release()
		}
		if room := budget.Stats().CarrierRoomByteCount; room != 0 {
			t.Fatalf("extender=%v: %d bytes of room while connected", extender, room)
		}
		want := ByteCount(0)
		if extender {
			want = carrierRoomTestCarrierByteCount
			transport.carrier.Release()
		}
		transport.claim.setDisconnected()
		if room := budget.Stats().CarrierRoomByteCount; room != want {
			t.Fatalf("extender=%v: %d bytes of room after the connection, want %d", extender, room, want)
		}
		transport.claim.Release()
		if stats := budget.Stats(); stats.CarrierRoomByteCount != 0 || stats.UsedByteCount != 0 {
			t.Fatalf("extender=%v: a released transport holds %+v", extender, stats)
		}
	}
}

// A budget of transports none of which ever met an extender's carrier. That one of
// them connects, over h1 or h3, proves tcp or loses its connection admits no claim
// that waits, and wakes none. Each used to wake every claim, and each claim looked
// at every other: with the 64 tunnels of a prober in one budget a change took
// three times as long as before h1 claims were given back. Once a claim was given
// back for a carrier, the others are woken.
func TestAConnectionWakesNoClaimInABudgetWithoutCarriers(t *testing.T) {
	budget := NewPlatformTransportBudget(4*(leaseTestPlace+leaseTestH3ByteCount), 0)
	transports := newLeaseTestTransports(t, budget, 3)
	connecting, carried, waiting := transports[0], transports[1], transports[2]
	if !connecting.ask() || !carried.askLease() {
		t.Fatalf("no memory: %+v", budget.Stats())
	}
	check := func(wakes bool) {
		t.Helper()
		for _, change := range []struct {
			what string
			do   func()
		}{
			{"h1 connects", func() { connecting.claim.setConnected(false) }},
			{"h1 proves tcp", func() { connecting.claim.proveDirect() }},
			{"h1 breaks", func() { connecting.claim.setDisconnected() }},
			{"h3 connects", func() { carried.lease.setModeConnected(true) }},
			{"h3 breaks", func() { carried.lease.setModeConnected(false) }},
			{"the turn of h3 ends", func() {
				turn, _ := carried.lease.currentLeaseTurn()
				carried.lease.endLeaseTurn(turn)
			}},
		} {
			notify := budget.CapacityNotify()
			change.do()
			woken := false
			select {
			case <-notify:
				woken = true
			default:
			}
			if woken != wakes {
				t.Errorf("%s: the claims that wait are woken: %t, want %t", change.what, woken, wakes)
			}
		}
	}
	check(false)
	if !waiting.ask() {
		t.Fatalf("no h1: %+v", budget.Stats())
	}
	waiting.giveBack(t)
	check(true)

	waiting.claim.Release()
	check(false)
}
