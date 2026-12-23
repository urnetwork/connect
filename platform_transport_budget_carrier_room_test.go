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
	return acquired
}

// Dials an extender: whether its carrier got its memory.
func (self *carrierRoomTestTransport) dial() bool {
	carrier := self.claim.budget.registerExtenderCarrier(carrierRoomTestCarrierByteCount, false, self.claim)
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
	if !self.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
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
