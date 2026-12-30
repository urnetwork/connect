package connect

// A carrier claims the platform transport budget only while it would dial on
// it (owner 2026-12-17): a transport constructed disabled, the provider
// group's standby, claims its h1 budget once it is first released; an Auto
// transport holds its optional h3 lease only while one of its h3 modes would
// dial; and an owner can withhold capacity it has decided not to spend.

import (
	"context"
	"net"
	"testing"
	"time"
)

// Waits until the budget's stats satisfy done, on the budget's own change
// notification, failing after a generous bound.
func waitPlatformTransportBudget(
	t *testing.T,
	budget *PlatformTransportBudget,
	what string,
	done func(stats PlatformTransportBudgetStats) bool,
) PlatformTransportBudgetStats {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		notify := budget.CapacityNotify()
		stats := budget.Stats()
		if done(stats) {
			return stats
		}
		select {
		case <-notify:
		case <-timeout:
			t.Fatalf("%s: budget stats %+v", what, stats)
		}
	}
}

func receiveCarrierClaimSignal(t *testing.T, signal chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

// Withheld capacity is kept from admission and revokes nothing: a live claim
// larger than what is left stays, a claim beside it waits, and giving the
// capacity back admits that claim. A slot cap withholds slots as the bytes
// withhold bytes, and an optional h3 lease is refused into withheld bytes too.
func TestPlatformTransportBudgetWithheldCapacity(t *testing.T) {
	budget := NewPlatformTransportBudget(10, 4)
	first := budget.register(platformTransportBudgetH1, 4, true)
	if !first.Acquire(t.Context()) {
		t.Fatal("first claim was not admitted")
	}

	budget.SetWithheld(4, 0)
	stats := budget.Stats()
	if stats.UsedByteCount != 4 || stats.UsedTransportCount != 1 ||
		stats.WithheldByteCount != 4 || stats.WithheldTransportCount != 0 || stats.TotalByteCount != 10 {
		t.Fatalf("withholding changed the live claims or the configured limits: %+v", stats)
	}
	second := budget.register(platformTransportBudgetH1, 4, true)
	if second.TryAcquire() {
		t.Fatal("a claim was admitted into withheld bytes")
	}
	lease := budget.registerWithPriority(platformTransportBudgetH3Auto, 3, false, PlatformTransportBudgetPriorityBackground)
	if lease.TryAcquire() {
		t.Fatal("an optional h3 lease was admitted into withheld bytes")
	}
	lease.Release()

	acquired := make(chan bool, 1)
	go func() {
		acquired <- second.Acquire(t.Context())
	}()
	budget.SetWithheld(0, 0)
	select {
	case ok := <-acquired:
		if !ok {
			t.Fatal("the waiting claim closed instead of acquiring")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("giving the withheld bytes back did not admit the waiting claim")
	}

	budget.SetWithheld(0, 2)
	third := budget.register(platformTransportBudgetH1, 1, true)
	if third.TryAcquire() {
		t.Fatal("a claim was admitted into a withheld slot")
	}
	budget.SetWithheld(0, 1)
	if !third.TryAcquire() {
		t.Fatal("a claim was refused a slot that is no longer withheld")
	}

	first.Release()
	second.Release()
	third.Release()
	budget.SetWithheld(0, 0)
	stats = budget.Stats()
	if stats.UsedByteCount != 0 || stats.UsedTransportCount != 0 || stats.PendingH1Count != 0 ||
		stats.WithheldByteCount != 0 || stats.ReservedByteCount != stats.ReleasedByteCount {
		t.Fatalf("withholding leaked budget: %+v", stats)
	}
}

// A transport constructed disabled, as the provider group's standby is while
// a pinned transport carries the provider, registers its h1 claim but leaves
// it unacquired until its owner first enables it: no bytes and no carrier
// slot while it never dials, and no wait for budget reported meanwhile. Once
// released it keeps the claim, parked or not. Before, run acquired the claim
// as the transport started.
func TestDisabledPlatformTransportClaimsItsH1OnlyOnceReleased(t *testing.T) {
	budget := NewPlatformTransportBudget(64*1024*1024, 4)
	settings := testingDefaultPlatformTransportSettings()
	settings.PlatformTransportBudget = budget
	settings.StartDisabled = true
	parked := make(chan struct{}, 8)
	settings.firstReleaseWaitForTest = func() {
		select {
		case parked <- struct{}{}:
		default:
		}
	}
	transport := NewPlatformTransportWithTargetMode(
		t.Context(),
		NewClientStrategyWithDefaults(t.Context()),
		NewRouteManager(t.Context(), "disabled-h1-claim"),
		"wss://127.0.0.1:1",
		&ClientAuth{InstanceId: NewId()},
		TransportModeH1,
		settings,
	)
	t.Cleanup(transport.Close)

	receiveCarrierClaimSignal(t, parked, "the disabled transport's wait for its first release")
	stats := budget.Stats()
	if stats.UsedTransportCount != 0 || stats.UsedByteCount != 0 || stats.PendingH1Count != 1 {
		t.Fatalf("a disabled transport claimed the budget before it was released: %+v", stats)
	}
	if transport.IsWaitingForBudget() {
		t.Fatal("a disabled transport reported a wait for budget it does not contend for")
	}

	transport.SetEnabled(true)
	claimed := waitPlatformTransportBudget(t, budget, "the released transport's h1 claim",
		func(stats PlatformTransportBudgetStats) bool {
			return stats.UsedTransportCount == 1 && stats.PendingH1Count == 0
		})
	transport.SetEnabled(false)
	if stats := budget.Stats(); stats.UsedTransportCount != 1 || stats.UsedByteCount != claimed.UsedByteCount {
		t.Fatalf("a parked transport gave up the claim it keeps for its lifetime: %+v", stats)
	}

	transport.Close()
	select {
	case <-transport.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the transport did not stop")
	}
	if stats := budget.Stats(); stats.UsedTransportCount != 0 || stats.PendingH1Count != 0 ||
		stats.ReservedByteCount != stats.ReleasedByteCount {
		t.Fatalf("the transport leaked its claim: %+v", stats)
	}
}

// With AcquireH1ClaimWhileDisabled a disabled transport claims its h1 budget
// as it starts, as every transport did before 2026-12-17.
func TestDisabledPlatformTransportAcquiresItsH1WhenConfigured(t *testing.T) {
	budget := NewPlatformTransportBudget(64*1024*1024, 4)
	settings := testingDefaultPlatformTransportSettings()
	settings.PlatformTransportBudget = budget
	settings.StartDisabled = true
	settings.AcquireH1ClaimWhileDisabled = true
	settings.firstReleaseWaitForTest = func() {
		t.Error("a transport configured to claim while disabled waited for its first release")
	}
	transport := NewPlatformTransportWithTargetMode(
		t.Context(),
		NewClientStrategyWithDefaults(t.Context()),
		NewRouteManager(t.Context(), "disabled-h1-claim-configured"),
		"wss://127.0.0.1:1",
		&ClientAuth{InstanceId: NewId()},
		TransportModeH1,
		settings,
	)
	t.Cleanup(transport.Close)
	waitPlatformTransportBudget(t, budget, "the disabled transport's h1 claim at start",
		func(stats PlatformTransportBudgetStats) bool {
			return stats.UsedTransportCount == 1 && stats.PendingH1Count == 0
		})
	if transport.Enabled() {
		t.Fatal("the transport was enabled")
	}
}

// An Auto transport whose h1 ranks above h3 holds its optional h3 lease only
// while an h3 mode would dial or still carries: it acquires the lease while
// nothing better is active, keeps it behind h1 while its superseded h3
// connection drains, stops its h3 runners and yields the lease once that
// connection has closed, and acquires it again when h1 is lost. Before, the
// lease stayed with the transport for its lifetime while its runners stood
// down behind h1 (a provider's v6 carrier held the device's one Auto-h3 lease
// that way).
func TestAutoPlatformTransportHoldsItsH3LeaseOnlyWhileAModeWouldDial(t *testing.T) {
	budget := NewPlatformTransportBudget(256*1024*1024, 0)
	settings := testingDefaultPlatformTransportSettings()
	settings.PlatformTransportBudget = budget
	settings.PlatformTransportBudgetPriority = PlatformTransportBudgetPriorityBackground
	settings.ModePreferences = map[TransportMode]int{TransportModeH1: 1, TransportModeH3: 2}
	started := make(chan struct{}, 8)
	stopped := make(chan struct{}, 8)
	var transport *PlatformTransport
	constructed := make(chan struct{})
	// the runner connects as it starts, and its connection closes with it
	settings.runH3ModeForTest = func(ctx context.Context, mode TransportMode, _ time.Duration) {
		if mode != TransportModeH3 {
			t.Errorf("unexpected h3 mode %s", mode)
			return
		}
		<-constructed
		transport.setModeAvailable(TransportModeH3, true)
		started <- struct{}{}
		<-ctx.Done()
		transport.setModeAvailable(TransportModeH3, false)
		stopped <- struct{}{}
	}
	transport = NewPlatformTransportWithTargetMode(
		t.Context(),
		NewClientStrategyWithDefaults(t.Context()),
		NewRouteManager(t.Context(), "auto-h3-lease-stand-down"),
		"https://127.0.0.1:1",
		&ClientAuth{InstanceId: NewId()},
		TransportModeAuto,
		settings,
	)
	close(constructed)
	t.Cleanup(transport.Close)
	leaseByteCount := transport.h3BudgetReservation.byteCount
	// h1 has its claim once it is connected, and its dial does not connect here
	const h1ByteCount = ByteCount(0)
	waitActiveMode := func(want TransportMode) {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			mode, notify := transport.activeMode()
			if mode == want {
				return
			}
			select {
			case <-notify:
			case <-timeout:
				t.Fatalf("the active mode is %s, want %s", mode, want)
			}
		}
	}

	// nothing is active yet, so h3 dials: the runner starts on the lease
	receiveCarrierClaimSignal(t, started, "the h3 runner's start on its lease")
	waitActiveMode(TransportModeH3)
	if stats := budget.Stats(); stats.UsedByteCount != h1ByteCount+leaseByteCount {
		t.Fatalf("used %d with h3 carrying, want the h1 claim %d and the lease %d", stats.UsedByteCount, h1ByteCount, leaseByteCount)
	}

	// h1 connected and ranks above h3: every h3 mode stands down, and the
	// superseded h3 connection drains on the lease
	transport.setModeAvailable(TransportModeH1, true)
	waitActiveMode(TransportModeH1)
	if stats := budget.Stats(); stats.UsedByteCount != h1ByteCount+leaseByteCount {
		t.Fatalf("used %d while the superseded h3 connection drains, want the lease kept: %d", stats.UsedByteCount, h1ByteCount+leaseByteCount)
	}
	select {
	case <-stopped:
		t.Fatal("the h3 runner stopped while its connection drained")
	default:
	}

	// the drain ends the h3 connection: nothing dials or carries on the lease
	transport.setModeAvailable(TransportModeH3, false)
	receiveCarrierClaimSignal(t, stopped, "the h3 runner's stop behind h1")
	waitPlatformTransportBudget(t, budget, "the yield of the lease behind h1",
		func(stats PlatformTransportBudgetStats) bool {
			return stats.UsedByteCount == h1ByteCount
		})

	// h1 lost: h3 would dial again
	transport.setModeAvailable(TransportModeH1, false)
	receiveCarrierClaimSignal(t, started, "the h3 runner's restart once h1 was lost")
	if stats := budget.Stats(); stats.UsedByteCount != h1ByteCount+leaseByteCount {
		t.Fatalf("used %d with h3 dialing again, want %d", stats.UsedByteCount, h1ByteCount+leaseByteCount)
	}
}

// With HoldAutoH3LeaseWhileStoodDown an Auto transport keeps its lease and
// its parked runners behind a better active mode, as before 2026-12-17.
func TestAutoPlatformTransportHoldsItsH3LeaseWhenConfigured(t *testing.T) {
	budget := NewPlatformTransportBudget(256*1024*1024, 0)
	settings := testingDefaultPlatformTransportSettings()
	settings.PlatformTransportBudget = budget
	settings.PlatformTransportBudgetPriority = PlatformTransportBudgetPriorityBackground
	settings.ModePreferences = map[TransportMode]int{TransportModeH1: 1, TransportModeH3: 2}
	settings.HoldAutoH3LeaseWhileStoodDown = true
	started := make(chan struct{}, 8)
	stopped := make(chan struct{}, 8)
	settings.runH3ModeForTest = func(ctx context.Context, _ TransportMode, _ time.Duration) {
		started <- struct{}{}
		<-ctx.Done()
		stopped <- struct{}{}
	}
	transport := NewPlatformTransportWithTargetMode(
		t.Context(),
		NewClientStrategyWithDefaults(t.Context()),
		NewRouteManager(t.Context(), "auto-h3-lease-held"),
		"https://127.0.0.1:1",
		&ClientAuth{InstanceId: NewId()},
		TransportModeAuto,
		settings,
	)
	t.Cleanup(transport.Close)
	leaseByteCount := transport.h3BudgetReservation.byteCount
	// h1 has its claim once it is connected, and its dial does not connect here
	const h1ByteCount = ByteCount(0)
	receiveCarrierClaimSignal(t, started, "the h3 runner's start on its lease")

	transport.setModeAvailable(TransportModeH1, true)
	for {
		mode, notify := transport.activeMode()
		if mode == TransportModeH1 {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Second):
			t.Fatal("h1 was not elected")
		}
	}
	if stats := budget.Stats(); stats.UsedByteCount != h1ByteCount+leaseByteCount {
		t.Fatalf("used %d behind h1, want the lease kept: %d", stats.UsedByteCount, h1ByteCount+leaseByteCount)
	}
	select {
	case <-stopped:
		t.Fatal("the h3 runner stopped behind h1 while the lease is held")
	default:
	}
}

// The provider group's standby, held while its pinned transports dial,
// claims nothing; and when its provider stops providing, the group of one
// carrier that replaces it makes before it breaks even on a full budget: the
// standby it replaces never claimed, so the new carrier takes its turn
// beside a pinned carrier it retires, a handoff bounded by one h1 claim.
func TestFamilyPlatformTransportGroupStandbyClaimsNothingWhileHeld(t *testing.T) {
	ctx := t.Context()
	// the pins dial and wait, so neither connects nor fails: the standby
	// stays held for the group's hour
	strategySettings := DefaultClientStrategySettings()
	strategySettings.ConnectSettings.DialContextSettings = &DialContextSettings{
		DialContext: func(ctx context.Context, network string, addr string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	strategy := NewClientStrategy(ctx, strategySettings)
	t.Cleanup(strategy.Close)

	settings := testingDefaultPlatformTransportSettings()
	h1ByteCount := settings.H1MemoryReservationByteCount()
	budget := NewPlatformTransportBudget(3*h1ByteCount, 3)
	settings.PlatformTransportBudget = budget
	parked := make(chan struct{}, 8)
	settings.firstReleaseWaitForTest = func() {
		select {
		case parked <- struct{}{}:
		default:
		}
	}
	routeManager := NewRouteManager(ctx, "standby-claim")
	auth := &ClientAuth{InstanceId: NewId()}
	group := NewFamilyPlatformTransportGroup(
		ctx,
		strategySettings,
		strategy,
		routeManager,
		"wss://127.0.0.1:1",
		"wss://127.0.0.1:1",
		"wss://[::1]:1",
		auth,
		TransportModeH1,
		settings,
		&FamilyPlatformTransportGroupSettings{StandbyDelay: time.Hour},
	)
	t.Cleanup(group.Close)
	receiveCarrierClaimSignal(t, parked, "the held standby's wait for its first release")
	waitPlatformTransportBudget(t, budget, "the pinned transports' claims",
		func(stats PlatformTransportBudgetStats) bool {
			return stats.UsedTransportCount == 2
		})
	if stats := budget.Stats(); stats.PendingH1Count != 1 || stats.UsedByteCount != 2*h1ByteCount {
		t.Fatalf("the held standby claimed the budget: %+v", stats)
	}
	if group.StandbyTransport().Enabled() {
		t.Fatal("the standby was released while its pins dial")
	}

	// another owner fills what is left
	filler := budget.register(platformTransportBudgetH1, h1ByteCount, true)
	if !filler.TryAcquire() {
		t.Fatal("the budget had no room beside the pins")
	}
	t.Cleanup(filler.Release)

	single := NewFamilyPlatformTransportGroup(
		ctx,
		strategySettings,
		strategy,
		routeManager,
		"wss://127.0.0.1:1",
		"",
		"",
		auth,
		TransportModeH1,
		settings,
		nil,
	)
	t.Cleanup(single.Close)
	if !single.CanMakeBeforeBreakFrom(group) {
		t.Fatal("one carrier could not make before it breaks the group it replaces")
	}
	waitPlatformTransportBudget(t, budget, "the one carrier's claim on the handoff",
		func(stats PlatformTransportBudgetStats) bool {
			return stats.UsedTransportCount == 4 && stats.ActiveHandoffCount == 1
		})

	group.Close()
	select {
	case <-group.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the replaced group did not stop")
	}
	if stats := budget.Stats(); stats.UsedTransportCount != 2 || stats.ActiveHandoffCount != 0 || stats.PendingH1Count != 0 {
		t.Fatalf("after the group closed, want the filler and the one carrier: %+v", stats)
	}
}
