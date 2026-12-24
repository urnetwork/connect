package connect

import (
	"math/rand"
	"slices"
	"strconv"
	"testing"
)

const (
	leaseTestH3ByteCount = ByteCount(900)
	leaseTestPlace       = carrierRoomTestH1ByteCount + carrierRoomTestCarrierByteCount
	// The proportions of a phone of 32 MiB: 5 transports hold h1 and h3 at once,
	// with less than one extender carrier left, and 4 hold h1 and a carrier.
	leaseTestBudgetByteCount = ByteCount(7900)
)

// An Auto transport's memory as the budget sees it: its h1 claim and the carrier
// of its extender, and its h3 lease. The transport registers both and is held,
// so the state transitions of its runners are the test's, in the order it calls
// them.
type leaseTestTransport struct {
	*carrierRoomTestTransport
	transport *PlatformTransport
	lease     *platformTransportBudgetReservation
	// how often its h1 was admitted and dialed
	turnCount int
}

func newLeaseTestTransports(t *testing.T, budget *PlatformTransportBudget, count int) (transports []*leaseTestTransport) {
	t.Helper()
	settings := testingDefaultPlatformTransportSettings()
	settings.Log = NewNoopLogger()
	settings.StartDisabled = true
	settings.ModePreferences = map[TransportMode]int{TransportModeH1: 1, TransportModeH3: 2}
	settings.h1RetainedByteAccounting = false
	settings.H1BudgetByteCount = carrierRoomTestH1ByteCount
	settings.H3BudgetByteCount = leaseTestH3ByteCount
	settings.PlatformTransportBudget = budget
	strategy := NewClientStrategyWithDefaults(t.Context())
	t.Cleanup(strategy.Close)
	for i := range count {
		name := "transport " + strconv.Itoa(i)
		transport := NewPlatformTransportWithTargetMode(t.Context(), strategy, NewRouteManager(t.Context(), name), "ws://192.0.2.1:1",
			&ClientAuth{ByJwt: "testing", InstanceId: NewId()}, TransportModeAuto, settings)
		t.Cleanup(transport.Close)
		claim, lease := transport.h1BudgetReservation, transport.h3BudgetReservation
		if claim.byteCount != carrierRoomTestH1ByteCount || lease.byteCount != leaseTestH3ByteCount {
			t.Fatalf("a transport claims %d for h1 and %d for h3", claim.byteCount, lease.byteCount)
		}
		transports = append(transports, &leaseTestTransport{
			carrierRoomTestTransport: &carrierRoomTestTransport{name: name, claim: claim},
			transport:                transport,
			lease:                    lease,
		})
	}
	return
}

// One pass of the h3 runner at admission.
func (self *leaseTestTransport) askLease() bool {
	acquired, _, _ := self.lease.TryAcquireOrPreempt(false)
	return acquired
}

func (self *leaseTestTransport) setH3Connected(connected bool) {
	self.transport.setModeAvailable(TransportModeH3, connected)
}

func (self *leaseTestTransport) isH3Connected() bool {
	availableModes, _ := self.transport.modesAvailable()
	return availableModes[TransportModeH3]
}

// The h1 dial connected, through an extender or not, and the h3 of the
// transport gives its lease back.
func (self *leaseTestTransport) connectH1(extender bool) {
	self.claim.setConnected(extender)
	self.loseH3()
}

// The h3 of the transport ends, and its lease comes back.
func (self *leaseTestTransport) loseH3() {
	if self.lease.IsAcquired() {
		if self.isH3Connected() {
			self.setH3Connected(false)
		}
		self.lease.Yield()
	}
}

// The h1 dial found no memory for the extender's carrier: the claim is given
// back, and waits for both from the next ask.
func (self *leaseTestTransport) giveBack(t *testing.T) {
	t.Helper()
	if !self.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, false) {
		t.Fatalf("%s did not give its h1 claim back", self.name)
	}
}

// The h1 dial with the carrier's room failed: it goes behind the others.
func (self *leaseTestTransport) failDial(t *testing.T) {
	t.Helper()
	if !self.claim.giveBackForCarrier(carrierRoomTestCarrierByteCount, true) {
		t.Fatalf("%s did not give its place up", self.name)
	}
}

// Fails when a lease was asked for its memory.
func checkLeasesKept(t *testing.T, transports []*leaseTestTransport, by string) {
	t.Helper()
	for _, transport := range transports {
		select {
		case <-transport.lease.PreemptNotify():
			t.Fatalf("%s revoked the h3 lease of %s", by, transport.name)
		default:
		}
	}
	if stats := transports[0].lease.budget.Stats(); stats.PreemptedH3Count != 0 {
		t.Fatalf("%s: %d h3 leases were revoked", by, stats.PreemptedH3Count)
	}
}

// Every transport holds h1 and an h3 lease, every h1 dial is refused its
// carrier, and every h1 claim is given back.
func newLeaseTestTransportsGivenBack(t *testing.T, budget *PlatformTransportBudget, count int, connected bool) []*leaseTestTransport {
	t.Helper()
	transports := newLeaseTestTransports(t, budget, count)
	for _, transport := range transports {
		if !transport.ask() {
			t.Fatalf("%s got no h1", transport.name)
		}
	}
	for _, transport := range transports {
		if !transport.askLease() {
			t.Fatalf("%s got no h3 lease", transport.name)
		}
		if connected {
			transport.setH3Connected(true)
		}
	}
	for _, transport := range transports {
		if transport.dial() {
			t.Fatalf("%s got the memory of a carrier", transport.name)
		}
	}
	for _, transport := range transports {
		transport.giveBack(t)
	}
	return transports
}

// The h1 claims of transports that h3 carries wait for an extender that does not
// answer, for as many turns as there are transports and as many again. They
// dial with the memory that is free, in turns, and no connected h3 is asked for
// its lease. The third claim to ask used to revoke two of them.
func TestH1ClaimsThatWaitForACarrierRevokeNoConnectedH3(t *testing.T) {
	transports := newLeaseTestTransportsGivenBack(t, NewPlatformTransportBudget(leaseTestBudgetByteCount, 0), 5, true)
	checkH1ClaimsTakeTurnsBesideLeases(t, transports)
}

// The same before h3 has connected: where tcp is refused, the h1 dials fail
// while the first handshake of h3 is still out. A lease that was revoked then
// never came to connect.
func TestH1ClaimsThatWaitForACarrierLeaveH3ItsFirstHandshake(t *testing.T) {
	transports := newLeaseTestTransportsGivenBack(t, NewPlatformTransportBudget(leaseTestBudgetByteCount, 0), 5, false)
	checkH1ClaimsTakeTurnsBesideLeases(t, transports)
}

func checkH1ClaimsTakeTurnsBesideLeases(t *testing.T, transports []*leaseTestTransport) {
	t.Helper()
	dialing := []*leaseTestTransport{}
	for range 2 * len(transports) {
		for _, transport := range transports {
			if transport.claim.IsAcquired() {
				continue
			}
			if transport.ask() {
				transport.turnCount += 1
				dialing = append(dialing, transport)
			}
			checkLeasesKept(t, transports, transport.name)
		}
		if len(dialing) == 0 {
			t.Fatalf("no h1 claim is admitted: %+v", transports[0].claim.budget.Stats())
		}
		dialing[0].failDial(t)
		dialing = dialing[1:]
	}
	for _, transport := range transports {
		if transport.turnCount < 2 {
			t.Fatalf("%s dialed h1 %d times", transport.name, transport.turnCount)
		}
	}
}

// A transport that waited for its carrier stops waiting after a while and asks
// for h1 alone, to dial without the extender. That revokes no connected h3
// either.
func TestAnH1ClaimThatAsksAgainWithoutACarrierRevokesNoConnectedH3(t *testing.T) {
	transports := newLeaseTestTransportsGivenBack(t, NewPlatformTransportBudget(leaseTestBudgetByteCount, 0), 5, true)
	// two dial with the memory that is free, which leaves less than h1
	for _, transport := range transports[:2] {
		if !transport.ask() {
			t.Fatalf("%s got no place", transport.name)
		}
	}
	for _, transport := range transports[2:] {
		transport.claim.dropCarrierRoom()
		if transport.ask() {
			t.Fatalf("%s got h1 from a full budget", transport.name)
		}
		checkLeasesKept(t, transports, transport.name)
	}
	// it is admitted once a dial ends
	transports[0].failDial(t)
	if !transports[2].ask() {
		t.Fatalf("%s got no h1: %+v", transports[2].name, transports[2].claim.budget.Stats())
	}
	checkLeasesKept(t, transports, transports[2].name)
}

// A waiting h1 claim lacks what the lease of its own transport holds, and does
// not take it: the transport would give its connection for a dial. Neither for
// h1 with a carrier, nor for h1 alone, and also once another transport connects
// over h1. A held transport registers the claims, and the test acquires them as
// its runners do.
func TestAnH1ClaimRevokesNoConnectedH3OfItsOwnTransport(t *testing.T) {
	settings := testingDefaultPlatformTransportSettingsWithMemoryTarget(mib(32))
	settings.StartDisabled = true
	h1ByteCount, h3ByteCount := settings.H1MemoryReservationByteCount(), settings.H3BudgetByteCount
	const carrierByteCount = ByteCount(1 << 20)
	for _, withCarrier := range []bool{true, false} {
		// what its lease holds is what the claim lacks
		neededByteCount := h1ByteCount
		if withCarrier {
			neededByteCount += carrierByteCount
		}
		budget := NewPlatformTransportBudget(h1ByteCount+carrierByteCount+2*h3ByteCount, 0)
		settings.PlatformTransportBudget = budget
		strategy := NewClientStrategyWithDefaults(t.Context())
		defer strategy.Close()
		transport := NewPlatformTransportWithTargetMode(t.Context(), strategy, NewRouteManager(t.Context(), "own lease"), "ws://192.0.2.1:1",
			&ClientAuth{ByJwt: "testing", InstanceId: NewId()}, TransportModeAuto, settings)
		defer transport.Close()
		h1Claim, lease := transport.h1BudgetReservation, transport.h3BudgetReservation

		if acquired, _, _ := h1Claim.TryAcquireOrPreempt(false); !acquired {
			t.Fatalf("no h1: %+v", budget.Stats())
		}
		if acquired, _, _ := lease.TryAcquireOrPreempt(false); !acquired {
			t.Fatalf("no h3 lease: %+v", budget.Stats())
		}
		transport.setModeAvailable(TransportModeH3, true)
		if !h1Claim.giveBackForCarrier(carrierByteCount, false) {
			t.Fatal("the h1 claim was not given back")
		}
		if !withCarrier {
			h1Claim.dropCarrierRoom()
		}
		// another transport connects over h1, and leaves less than the claim needs
		stats := budget.Stats()
		other := budget.register(platformTransportBudgetH1, stats.TotalByteCount-stats.UsedByteCount-neededByteCount+1, false)
		defer other.Release()
		if !other.TryAcquire() {
			t.Fatalf("the budget is not free: %+v", budget.Stats())
		}
		other.setConnected(false)

		if acquired, preempting, _ := h1Claim.TryAcquireOrPreempt(false); acquired || preempting || budget.Stats().PreemptedH3Count != 0 {
			t.Fatalf("with a carrier %t: an h1 claim revoked the h3 lease of its own transport, which h3 connects", withCarrier)
		}
	}
}

// h1 carried every transport until tcp was blocked. The h1 claims hold the
// memory in turns, for an extender that does not answer, and every h3 waits for
// a lease. The h1 claims ask first each time memory comes free. Each h3 gets its
// lease within as many turns as there are claims, and h1 is dialed throughout.
// The next h1 claim used to take what the last one gave up, for ever.
func TestAWaitingH3GoesBeforeAnH1ClaimWhoseDialFailed(t *testing.T) {
	const count = 5
	budget := NewPlatformTransportBudget(leaseTestBudgetByteCount, 0)
	transports := newLeaseTestTransports(t, budget, count)
	for _, transport := range transports {
		transport.refuseWithoutMemory(t)
	}
	dialing := []*leaseTestTransport{}
	for range 2 * count {
		for _, transport := range transports {
			if !transport.claim.IsAcquired() && transport.ask() {
				transport.turnCount += 1
				dialing = append(dialing, transport)
			}
		}
		for _, transport := range transports {
			if !transport.lease.IsAcquired() && transport.askLease() {
				transport.setH3Connected(true)
			}
		}
		if len(dialing) == 0 {
			t.Fatalf("no h1 claim is admitted: %+v", budget.Stats())
		}
		dialing[0].failDial(t)
		dialing = dialing[1:]
	}
	for _, transport := range transports {
		if !transport.lease.IsAcquired() {
			t.Errorf("%s got no h3 lease in %d turns of h1", transport.name, 2*count)
		}
		if transport.turnCount == 0 {
			t.Errorf("%s never dialed h1", transport.name)
		}
	}
	checkLeasesKept(t, transports, "an h1 claim")
}

// The h1 claim is refused its carrier in a budget that another claim fills for
// the moment.
func (self *leaseTestTransport) refuseWithoutMemory(t *testing.T) {
	t.Helper()
	stats := self.claim.budget.Stats()
	defer fillLeaseTestBudget(t, self.claim.budget, stats.TotalByteCount-stats.UsedByteCount-carrierRoomTestH1ByteCount).Release()
	self.refuse(t)
}

// A claim of byteCount that leaves nothing to the h1 claims that wait.
func fillLeaseTestBudget(t *testing.T, budget *PlatformTransportBudget, byteCount ByteCount) *platformTransportBudgetReservation {
	t.Helper()
	filler := budget.register(platformTransportBudgetH3Explicit, byteCount, false)
	if !filler.TryAcquire() {
		t.Fatalf("the budget is not free: %+v", budget.Stats())
	}
	return filler
}

// h3 carries as many of 12 transports as have room, and tcp works again. A lease
// leaves the room of the h1 claim that dials next, and of one that dials h1 for
// a transport that h3 carries, so h1 connects one transport after another, and
// each gives a larger lease back. In as many turns as there are transports all
// are connected over h1. None that was connected loses its connection before h1
// has connected it, and the claims of both are never more than the budget.
func TestH1ConnectsWhileH3HoldsEveryOtherPlace(t *testing.T) {
	const count = 12
	budget := NewPlatformTransportBudget(leaseTestBudgetByteCount, 0)
	transports := newLeaseTestTransports(t, budget, count)
	for _, transport := range transports {
		transport.refuseWithoutMemory(t)
	}
	turns := newLeaseTestTurns(transports)
	for range 2 * count {
		turns.failNext(t)
		turns.askLeases()
	}
	turns.ask()
	if h3Count := turns.connectedCount(); h3Count != 6 {
		t.Fatalf("h3 carries %d transports, want 6: %+v", h3Count, budget.Stats())
	}
	checkLeasesKept(t, transports, "an h1 claim")

	// A claim that waited for a carrier goes on to wait for h1 alone, as its
	// runner does after its retry delay.
	for range count {
		for _, transport := range transports {
			if !transport.claim.IsAcquired() {
				transport.claim.dropCarrierRoom()
			}
		}
		connectedCount := turns.connectedCount()
		turns.ask()
		if len(turns.dialing) == 0 {
			break
		}
		turns.next().claim.setConnected(false)
		turns.check(t)
		turns.standDown()
		turns.askLeases()
		if turns.connectedCount() < connectedCount {
			t.Fatalf("%d transports are connected, and %d were: %+v", turns.connectedCount(), connectedCount, budget.Stats())
		}
	}
	for _, transport := range transports {
		if !transport.claim.connected {
			t.Errorf("%s did not connect over h1: %+v", transport.name, budget.Stats())
		}
	}
	checkLeasesKept(t, transports, "an h1 claim")
}

// Moves a phone of 12 transports, 6 of them on h3, to another network. The
// change ends every h3 connection at once and the wait of every h1 claim for a
// carrier's room, and each h1 claim asks for h1 alone while h3 connects again,
// those of the transports without h3 first.
func newLeaseTestTurnsAfterNetworkChange(t *testing.T, budget *PlatformTransportBudget) *leaseTestTurns {
	t.Helper()
	const count = 12
	transports := newLeaseTestTransports(t, budget, count)
	for _, transport := range transports {
		transport.refuseWithoutMemory(t)
	}
	turns := newLeaseTestTurns(transports)
	for range 2 * count {
		turns.failNext(t)
		turns.askLeases()
	}
	turns.ask()
	if h3Count := turns.connectedCount(); h3Count != 6 {
		t.Fatalf("h3 carries %d transports, want 6: %+v", h3Count, budget.Stats())
	}
	for _, transport := range transports {
		if transport.isH3Connected() {
			transport.setH3Connected(false)
		}
		transport.claim.dropCarrierRoom()
	}
	withoutH3 := []*leaseTestTransport{}
	withH3 := []*leaseTestTransport{}
	for _, transport := range transports {
		if transport.lease.IsAcquired() {
			withH3 = append(withH3, transport)
		} else {
			withoutH3 = append(withoutH3, transport)
		}
	}
	turns.transports = append(withoutH3, withH3...)
	return turns
}

// tcp works on the network the phone moved to, and so does h3. The h1 claims ask
// before h3 has connected anything again. The room to take over stays free, so
// all 12 transports come to h1, in as many turns as there are transports. The
// claims of transports without h3 used to take that room in the moment in which
// h3 connected none, and then no transport came off h3.
func TestTheRoomToTakeOverStaysFreeWhileH3ConnectsAgain(t *testing.T) {
	budget := NewPlatformTransportBudget(leaseTestBudgetByteCount, 0)
	turns := newLeaseTestTurnsAfterNetworkChange(t, budget)
	turns.ask()
	for _, transport := range turns.transports {
		if transport.lease.IsAcquired() {
			transport.setH3Connected(true)
		}
	}
	for range turns.transports {
		if len(turns.dialing) == 0 {
			break
		}
		turns.next().claim.setConnected(false)
		turns.check(t)
		turns.standDown()
		turns.ask()
		turns.askLeases()
	}
	for _, transport := range turns.transports {
		if !transport.claim.connected {
			t.Errorf("%s did not connect over h1: %+v", transport.name, budget.Stats())
		}
	}
	checkLeasesKept(t, turns.transports, "an h1 claim")
}

// h3 does not come back on the network the phone moved to. Each lease keeps the
// room to take over for its turn, and no longer: once the turns are over, every
// h1 claim that fits is admitted, whichever transport it is of.
func TestTheRoomToTakeOverEndsWithTheTurnOfAnH3ThatIsLost(t *testing.T) {
	budget := NewPlatformTransportBudget(leaseTestBudgetByteCount, 0)
	turns := newLeaseTestTurnsAfterNetworkChange(t, budget)
	for _, transport := range turns.transports {
		if transport.lease.IsAcquired() {
			turn, running := transport.lease.currentLeaseTurn()
			if !running {
				t.Fatalf("%s has no turn to connect h3 again", transport.name)
			}
			transport.lease.endLeaseTurn(turn)
		}
	}
	for range turns.transports {
		turns.ask()
		// a revoked h3 gives its lease back
		for _, transport := range turns.transports {
			select {
			case <-transport.lease.PreemptNotify():
				transport.lease.Yield()
			default:
			}
		}
	}
	if len(turns.dialing) != len(turns.transports) {
		t.Errorf("%d of %d transports dial h1: %+v", len(turns.dialing), len(turns.transports), budget.Stats())
	}
	turns.check(t)
}

// Every h3 of 12 transports asks for a lease before any has connected. The
// leases leave the room of the h1 dial that is next, and of one that a transport
// makes beside its h3, whichever of them connects.
func TestH3LeasesThatHaveNotConnectedLeaveTheRoomToReturnToH1(t *testing.T) {
	const count = 12
	budget := NewPlatformTransportBudget(leaseTestBudgetByteCount, 0)
	transports := newLeaseTestTransports(t, budget, count)
	for _, transport := range transports {
		transport.refuseWithoutMemory(t)
	}
	turns := newLeaseTestTurns(transports)
	leaseCount := 0
	for range count {
		turns.failNext(t)
		for _, transport := range transports {
			if !transport.lease.IsAcquired() && transport.askLease() {
				leaseCount += 1
			}
		}
	}
	turns.ask()
	if leaseCount != 6 || len(turns.dialing) != 1 {
		t.Fatalf("%d leases beside %d h1 dials, want 6 beside 1: %+v", leaseCount, len(turns.dialing), budget.Stats())
	}
	if stats := budget.Stats(); stats.TotalByteCount < stats.UsedByteCount+stats.CarrierRoomByteCount+carrierRoomTestH1ByteCount {
		t.Fatalf("no room for h1 beside h3: %+v", stats)
	}
}

// One extender works and another is silent, and tcp is blocked. A transport
// connects over h1 through the one that works, and then the h1 claims that wait
// dial the silent one, as many turns as there are transports. That one
// connected says nothing for the others: no transport that h3 connects is asked
// for its lease, and as many stay connected as were.
func TestAnH1ConnectionCostsNoOtherTransportItsH3(t *testing.T) {
	for _, count := range []int{5, 8, 12} {
		budget := NewPlatformTransportBudget(leaseTestBudgetByteCount, 0)
		transports := []*leaseTestTransport{}
		if count == 5 {
			// h3 has connected each before its first h1 dial fails
			transports = newLeaseTestTransportsGivenBack(t, budget, count, true)
		} else {
			transports = newLeaseTestTransports(t, budget, count)
			for _, transport := range transports {
				transport.refuseWithoutMemory(t)
			}
		}
		turns := newLeaseTestTurns(transports)
		for range 2 * count {
			turns.failNext(t)
			turns.askLeases()
		}
		connectedCount := turns.connectedCount()

		turns.ask()
		connected := turns.next()
		connected.connect(t)
		turns.standDown()
		for range 2 * count {
			turns.ask()
			turns.askLeases()
			turns.check(t)
			checkLeasesKept(t, transports, "an h1 claim")
			if turns.connectedCount() < connectedCount {
				t.Fatalf("%d of %d transports are connected, and %d were before one connected over h1: %+v",
					turns.connectedCount(), count, connectedCount, budget.Stats())
			}
			if 0 < len(turns.dialing) {
				turns.next().failDial(t)
			}
		}
		if !connected.claim.connected {
			t.Fatal("the h1 connection ended")
		}
	}
}

// The h1 connection of one transport breaks and comes back, again and again. The
// h1 claims that wait ask after each, and a transport that h3 connects is never
// asked for its lease.
func TestAnH1ThatConnectsAndBreaksAgainCostsNoOtherTransportItsH3(t *testing.T) {
	const count = 5
	budget := NewPlatformTransportBudget(leaseTestBudgetByteCount, 0)
	transports := newLeaseTestTransportsGivenBack(t, budget, count, true)
	turns := newLeaseTestTurns(transports)
	turns.ask()
	breaking := turns.next()
	for range 10 {
		breaking.connect(t)
		breaking.loseH3()
		for range count {
			turns.ask()
			turns.askLeases()
			turns.check(t)
			checkLeasesKept(t, transports, "an h1 claim")
			if 0 < len(turns.dialing) {
				turns.next().failDial(t)
			}
		}
		// it keeps its carrier's room for the redial
		breaking.carrier.Release()
		breaking.claim.setDisconnected()
	}
	if connectedCount := turns.connectedCount(); connectedCount < count-1 {
		t.Fatalf("%d of the %d other transports are connected: %+v", connectedCount, count-1, budget.Stats())
	}
}

// The turns of h1 that a test gives to transports: those that dial, in the order
// they were admitted.
type leaseTestTurns struct {
	transports []*leaseTestTransport
	dialing    []*leaseTestTransport
}

func newLeaseTestTurns(transports []*leaseTestTransport) *leaseTestTurns {
	return &leaseTestTurns{transports: transports}
}

// Every h1 claim that waits asks.
func (self *leaseTestTurns) ask() {
	for _, transport := range self.transports {
		if !transport.claim.IsAcquired() && transport.ask() {
			transport.turnCount += 1
			self.dialing = append(self.dialing, transport)
		}
	}
}

// Every h3 without a lease asks, unless h1 carries the transport, and connects.
func (self *leaseTestTurns) askLeases() {
	for _, transport := range self.transports {
		if !transport.claim.connected && !transport.lease.IsAcquired() && transport.askLease() {
			transport.setH3Connected(true)
		}
	}
}

// The transport whose dial ends next.
func (self *leaseTestTurns) next() *leaseTestTransport {
	transport := self.dialing[0]
	self.dialing = self.dialing[1:]
	return transport
}

// Every h1 claim that waits asks, and the first dial fails.
func (self *leaseTestTurns) failNext(t *testing.T) {
	t.Helper()
	self.ask()
	if len(self.dialing) == 0 {
		t.Fatalf("no h1 claim is admitted: %+v", self.transports[0].claim.budget.Stats())
	}
	self.next().failDial(t)
}

// The h3 of every transport that h1 connects gives its lease back.
func (self *leaseTestTurns) standDown() {
	for _, transport := range self.transports {
		if transport.claim.connected {
			transport.loseH3()
		}
	}
}

func (self *leaseTestTurns) connectedCount() (count int) {
	for _, transport := range self.transports {
		if transport.claim.connected || transport.isH3Connected() {
			count += 1
		}
	}
	return
}

// Fails when the claims are more than the budget.
func (self *leaseTestTurns) check(t *testing.T) {
	t.Helper()
	if stats := self.transports[0].claim.budget.Stats(); stats.TotalByteCount < stats.UsedByteCount+stats.CarrierRoomByteCount {
		t.Fatalf("overdrawn: %+v", stats)
	}
}

// In a budget of any size that has room for an h3 lease, h1 with a carrier, and
// h1, whichever asks, connects, fails or breaks next: the budget is never
// overdrawn, and no h1 claim that was given back revokes a connected lease. From
// any such state every h1 claim is admitted within as many turns as there are
// transports, while each h3 that finds a lease connects, and the transports that
// h3 carries go on to wait for h1 alone.
func TestH1ClaimsAndH3LeasesTakeTurns(t *testing.T) {
	for seed := range int64(200) {
		random := rand.New(rand.NewSource(seed))
		count := 1 + random.Intn(12)
		budget := NewPlatformTransportBudget(leaseTestH3ByteCount+leaseTestPlace+carrierRoomTestH1ByteCount+ByteCount(random.Intn(7000)), 0)
		transports := newLeaseTestTransports(t, budget, count)
		for _, transport := range transports {
			transport.refuseWithoutMemory(t)
		}
		check := func(by string) {
			for _, other := range transports {
				if !other.isH3Connected() {
					continue
				}
				select {
				case <-other.lease.PreemptNotify():
					t.Fatalf("seed %d: the h1 claim of %s revoked the lease of %s, which h3 connects", seed, by, other.name)
				default:
				}
			}
			if stats := budget.Stats(); stats.TotalByteCount < stats.UsedByteCount+stats.CarrierRoomByteCount {
				t.Fatalf("seed %d: overdrawn after %s: %+v", seed, by, stats)
			}
		}
		for range 200 * count {
			transport := transports[random.Intn(count)]
			switch h1, h3 := transport.claim.IsAcquired(), transport.lease.IsAcquired(); random.Intn(5) {
			case 0:
				if !h1 {
					if random.Intn(4) == 0 {
						// it stops waiting for a carrier
						transport.claim.dropCarrierRoom()
					}
					transport.ask()
				}
			case 1:
				if h1 {
					// a connection breaks first
					transport.claim.setDisconnected()
					transport.failDial(t)
				}
			case 2:
				if !h3 && transport.askLease() && random.Intn(2) == 0 {
					transport.setH3Connected(true)
				}
			case 3:
				if h3 && random.Intn(4) == 0 {
					transport.loseH3()
				}
			case 4:
				if h1 && random.Intn(4) == 0 {
					transport.connectH1(false)
				}
			}
			check(transport.name)
		}

		// every connection breaks, and every h1 claim waits
		for _, transport := range transports {
			transport.claim.setDisconnected()
			transport.loseH3()
		}
		asking := slices.Clone(transports)
		for range count {
			for _, transport := range asking {
				if transport.claim.IsAcquired() || transport.ask() {
					transport.turnCount += 1
				}
			}
			for _, transport := range asking {
				if !transport.lease.IsAcquired() && transport.askLease() {
					transport.setH3Connected(true)
				}
			}
			waiting, failed := []*leaseTestTransport{}, []*leaseTestTransport{}
			for _, transport := range asking {
				if transport.claim.IsAcquired() {
					transport.failDial(t)
					failed = append(failed, transport)
				} else {
					waiting = append(waiting, transport)
				}
				check(transport.name)
			}
			// the runner of a dial that failed waits before it asks for h1 alone
			asking = append(waiting, failed...)
			for _, transport := range asking {
				if transport.isH3Connected() {
					transport.claim.dropCarrierRoom()
				}
				if !transport.claim.IsAcquired() && transport.ask() {
					transport.turnCount += 1
				}
			}
		}
		for _, transport := range transports {
			if transport.turnCount == 0 {
				t.Fatalf("seed %d: %s of %d dialed h1 in none of %d turns: %+v", seed, transport.name, count, count, budget.Stats())
			}
		}
	}
}
