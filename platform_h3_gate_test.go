package connect

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// The bound on one step of the gate tests; never waited out on success.
const platformH3GateTestTimeout = 5 * time.Second

// A gate of the default mode preferences, and each mode whose waiter has
// seen the gate's state and waits for its next change.
func newPlatformH3GateTest() (*platformH3Gate, chan TransportMode) {
	transport := testingPlatformTransportModes()
	transport.settings = testingDefaultPlatformTransportSettings()
	transport.modePreferences = normalizeTransportModePreferences(nil)
	gate := newPlatformH3Gate(transport)
	waiting := make(chan TransportMode, 16)
	func() {
		gate.mutex.Lock()
		defer gate.mutex.Unlock()
		gate.waitingForTest = func(mode TransportMode) { waiting <- mode }
	}()
	return gate, waiting
}

// One lease of the gate, as Acquire returns it.
type platformH3GateTestLease struct {
	ctx       context.Context
	connected func()
	release   func()
}

// Acquires the gate for the mode on another goroutine; the channel carries
// the lease once it is acquired.
func acquirePlatformH3GateTest(ctx context.Context, gate *platformH3Gate, mode TransportMode) chan *platformH3GateTestLease {
	acquired := make(chan *platformH3GateTestLease, 1)
	go func() {
		attemptCtx, connected, release, ok := gate.Acquire(ctx, mode)
		if ok {
			acquired <- &platformH3GateTestLease{ctx: attemptCtx, connected: connected, release: release}
		}
	}()
	return acquired
}

// The lease of an acquire that must have one.
func waitPlatformH3GateLease(t *testing.T, acquired chan *platformH3GateTestLease, what string) *platformH3GateTestLease {
	t.Helper()
	select {
	case lease := <-acquired:
		return lease
	case <-time.After(platformH3GateTestTimeout):
		t.Fatalf("not acquired: %s", what)
		return nil
	}
}

// The lease of the mode, acquired from a gate that is free.
func acquireFreePlatformH3Gate(t *testing.T, gate *platformH3Gate, mode TransportMode) *platformH3GateTestLease {
	t.Helper()
	attemptCtx, connected, release, ok := gate.Acquire(t.Context(), mode)
	if !ok {
		t.Fatalf("%s did not acquire a free gate", mode)
	}
	return &platformH3GateTestLease{ctx: attemptCtx, connected: connected, release: release}
}

// What the budget of the gate's transport holds.
func platformH3GateTestUsedByteCount(gate *platformH3Gate) ByteCount {
	return gate.owner.settings.PlatformTransportBudget.Stats().UsedByteCount
}

func waitPlatformH3GateTest(t *testing.T, waiting chan TransportMode, mode TransportMode) {
	t.Helper()
	for {
		select {
		case waitingMode := <-waiting:
			if waitingMode == mode {
				return
			}
		case <-time.After(platformH3GateTestTimeout):
			t.Fatalf("no %s waiter came to wait", mode)
		}
	}
}

// A better family never ends a lower family's connection for a dial, which may
// fail: it dials beside the connection, on a claim of its own, as often as it
// retries, and the connection stays through every failure. Once it connects,
// the connection ends, and the better family has the gate, without the claim,
// once the lower one has released it. The gate ended the connection before
// each retry's dial, so one whose dial always fails, as direct H3's does on a
// network that passes only dns, ended a connection that worked.
func TestPlatformH3GateKeepsAConnectionThroughABetterFamilysDials(t *testing.T) {
	gate, waiting := newPlatformH3GateTest()
	dns := acquireFreePlatformH3Gate(t, gate, TransportModeH3Dns)
	dns.connected()
	for range 3 {
		direct := waitPlatformH3GateLease(t, acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3), "direct H3 beside the connected dns carrier")
		if dns.ctx.Err() != nil {
			t.Fatal("a better family's dial ended the dns carrier's connection")
		}
		if used, want := platformH3GateTestUsedByteCount(gate), gate.owner.settings.h3DialTransientByteCount(); used != want {
			t.Fatalf("the dial beside the gate claims %d bytes, want %d", used, want)
		}
		// blackholed: the dial fails
		direct.release()
		if used := platformH3GateTestUsedByteCount(gate); used != 0 {
			t.Fatalf("the failed dial kept %d bytes", used)
		}
	}
	if dns.ctx.Err() != nil {
		t.Fatal("a failed dial of a better family ended the dns carrier's connection")
	}

	direct := waitPlatformH3GateLease(t, acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3), "direct H3 beside the connected dns carrier")
	taken := make(chan struct{})
	go func() {
		defer close(taken)
		direct.connected()
	}()
	select {
	case <-dns.ctx.Done():
	case <-time.After(platformH3GateTestTimeout):
		t.Fatal("the connected better family did not supersede the dns carrier")
	}
	if errors.Is(context.Cause(dns.ctx), errQuicDialStalled) {
		t.Fatal("the superseded dns carrier reads as a stalled dial")
	}
	select {
	case <-taken:
		t.Fatal("direct H3 took the gate before the dns carrier released its socket")
	default:
	}
	dns.release()
	select {
	case <-taken:
	case <-time.After(platformH3GateTestTimeout):
		t.Fatal("direct H3 did not take the gate over")
	}
	if direct.ctx.Err() != nil || platformH3GateTestUsedByteCount(gate) != 0 {
		t.Fatalf("direct H3 has the gate with err=%v and a claim of %d bytes", direct.ctx.Err(), platformH3GateTestUsedByteCount(gate))
	}
	// it has the gate: the dns carrier waits for it
	dnsWaitCtx, dnsWaitCancel := context.WithCancel(t.Context())
	defer dnsWaitCancel()
	dnsAcquired := acquirePlatformH3GateTest(dnsWaitCtx, gate, TransportModeH3Dns)
	waitPlatformH3GateTest(t, waiting, TransportModeH3Dns)
	direct.release()
	waitPlatformH3GateLease(t, dnsAcquired, "the dns carrier after direct H3").release()
}

// A dial beside the gate's connection holds a nested graph of its own and
// gives up once it has been silent for the stall timeout, where a dial that
// has the gate keeps the transport's graph and its handshake bound.
func TestPlatformH3GateBoundsADialBesideAConnection(t *testing.T) {
	gate, _ := newPlatformH3GateTest()
	const nestedByteCount = ByteCount(4096)
	gate.owner.h3NestedBudget = NewPlatformTransportBudget(nestedByteCount, 0)
	nestedBudget := func(ctx context.Context) *PlatformTransportBudget {
		budget, _ := ctx.Value(platformTransportNestedBudgetContextKey{}).(*PlatformTransportBudget)
		return budget
	}
	dns := acquireFreePlatformH3Gate(t, gate, TransportModeH3Dns)
	if timeout := gate.owner.h3DialBesideTimeout(dns.ctx); timeout != 0 || nestedBudget(dns.ctx) != nil {
		t.Fatalf("a dial that has the gate is bounded by %s, nested budget %v", timeout, nestedBudget(dns.ctx))
	}
	dns.connected()
	direct := waitPlatformH3GateLease(t, acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3), "direct H3 beside the connected dns carrier")
	settings := gate.owner.settings
	if timeout := gate.owner.h3DialBesideTimeout(direct.ctx); timeout != settings.H3DnsRaceStallTimeout {
		t.Fatalf("a dial beside a connection is bounded by %s, want %s", timeout, settings.H3DnsRaceStallTimeout)
	}
	budget := nestedBudget(direct.ctx)
	if budget == nil || budget == gate.owner.h3NestedBudget || budget.Stats().TotalByteCount != nestedByteCount {
		t.Fatalf("a dial beside a connection has the nested budget %v", budget)
	}
	if used, want := platformH3GateTestUsedByteCount(gate), settings.h3DialTransientByteCount()+nestedByteCount; used != want {
		t.Fatalf("a dial beside a connection claims %d bytes, want %d", used, want)
	}
	direct.release()
	dns.release()
}

// A better family whose claim the budget refuses waits, and the connection it
// would dial beside stays: it dials once the budget has room, and has the gate
// itself when the connection ends first. A refused claim costs the waiter no
// wake and no bytes.
func TestPlatformH3GateWaitsForTheBudgetBesideAConnection(t *testing.T) {
	gate, waiting := newPlatformH3GateTest()
	claimByteCount := gate.owner.settings.h3DialTransientByteCount()
	budget := NewPlatformTransportBudget(claimByteCount, 0)
	gate.owner.settings.PlatformTransportBudget = budget
	held := budget.register(platformTransportBudgetExtender, 1, false)
	if !held.TryAcquire() {
		t.Fatal("the budget admitted nothing")
	}
	dns := acquireFreePlatformH3Gate(t, gate, TransportModeH3Dns)
	dns.connected()

	directAcquired := acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3)
	waitPlatformH3GateTest(t, waiting, TransportModeH3)
	select {
	case <-directAcquired:
		t.Fatal("direct H3 dialed beside the gate without a claim")
	default:
	}
	if dns.ctx.Err() != nil || budget.Stats().UsedByteCount != 1 {
		t.Fatalf("the waiting family ended the connection (%v) or claims %d bytes", dns.ctx.Err(), budget.Stats().UsedByteCount)
	}
	held.Release()
	direct := waitPlatformH3GateLease(t, directAcquired, "direct H3 once the budget had room")
	if dns.ctx.Err() != nil {
		t.Fatal("the admitted dial ended the connection")
	}
	direct.release()

	// refused again, and the connection ends on its own
	held = budget.register(platformTransportBudgetExtender, 1, false)
	if !held.TryAcquire() {
		t.Fatal("the failed dial kept its claim")
	}
	directAcquired = acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3)
	waitPlatformH3GateTest(t, waiting, TransportModeH3)
	dns.release()
	direct = waitPlatformH3GateLease(t, directAcquired, "direct H3 once the gate was free")
	if direct.ctx.Err() != nil || budget.Stats().UsedByteCount != 1 {
		t.Fatalf("the gate's own lease has err=%v and claims %d bytes", direct.ctx.Err(), budget.Stats().UsedByteCount-1)
	}
	direct.release()
	held.Release()
	if stats := budget.Stats(); stats.UsedByteCount != 0 {
		t.Fatalf("the gate kept %d bytes", stats.UsedByteCount)
	}
}

// Once a better mode carries the transport, a lower family's connection is left
// only to drain, and ends for a better family waiting, whose claim the budget
// refuses here, without reading as a stalled dial. Its dial does not end: it
// may still complete, and ends as a connection then. With no better family
// waiting the connection is left to its drain. A dns carrier that got the gate
// first as h1 ended, and connected after h1 was back, drained for two minutes
// beside it otherwise.
func TestPlatformH3GateEndsASupersededConnectionForABetterFamily(t *testing.T) {
	gate, waiting := newPlatformH3GateTest()
	gate.owner.settings.PlatformTransportBudget = NewPlatformTransportBudget(0, 0)
	dns := acquireFreePlatformH3Gate(t, gate, TransportModeH3Dns)
	dns.connected()
	directAcquired := acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3)
	waitPlatformH3GateTest(t, waiting, TransportModeH3)
	if dns.ctx.Err() != nil {
		t.Fatal("a waiting better family ended the connection that carries the transport")
	}
	gate.owner.setActiveMode(TransportModeH1)
	select {
	case <-dns.ctx.Done():
	case <-time.After(platformH3GateTestTimeout):
		t.Fatal("the superseded connection kept the gate from a better family")
	}
	if errors.Is(context.Cause(dns.ctx), errQuicDialStalled) {
		t.Fatal("the superseded connection reads as a stalled dial")
	}
	dns.release()
	waitPlatformH3GateLease(t, directAcquired, "direct H3 after the superseded connection").release()

	// superseded as it dials, it is ended once it has connected
	dns = acquireFreePlatformH3Gate(t, gate, TransportModeH3Dns)
	directAcquired = acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3)
	waitPlatformH3GateTest(t, waiting, TransportModeH3)
	if dns.ctx.Err() != nil {
		t.Fatal("a better mode ended a lower family's dial")
	}
	dns.connected()
	select {
	case <-dns.ctx.Done():
	case <-time.After(platformH3GateTestTimeout):
		t.Fatal("the connection that completed superseded kept the gate from a better family")
	}
	dns.release()
	waitPlatformH3GateLease(t, directAcquired, "direct H3 after the second connection").release()

	// nothing better waits: the connection is left to its drain
	dns = acquireFreePlatformH3Gate(t, gate, TransportModeH3Dns)
	dns.connected()
	pumpCtx, pumpCancel := context.WithCancel(t.Context())
	defer pumpCancel()
	acquirePlatformH3GateTest(pumpCtx, gate, TransportModeH3DnsPump)
	waitPlatformH3GateTest(t, waiting, TransportModeH3DnsPump)
	if dns.ctx.Err() != nil {
		t.Fatal("a superseded connection ended for a lower family")
	}
	dns.release()
}

// A lower family that loses its connection while a better one dials beside it
// has the gate back at once, without waiting for that dial; the better dial
// goes on, and supersedes the lower one's next dial once it connects.
func TestPlatformH3GateGivesALowerFamilyItsGateBackBesideADial(t *testing.T) {
	gate, _ := newPlatformH3GateTest()
	dns := acquireFreePlatformH3Gate(t, gate, TransportModeH3Dns)
	dns.connected()
	direct := waitPlatformH3GateLease(t, acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3), "direct H3 beside the connected dns carrier")
	// the dns carrier's connection dies, and it dials again
	dns.release()
	dnsAgain := waitPlatformH3GateLease(t, acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3Dns), "the dns carrier's next dial beside the better dial")
	if direct.ctx.Err() != nil || dnsAgain.ctx.Err() != nil {
		t.Fatalf("the dials ended: better %v, lower %v", direct.ctx.Err(), dnsAgain.ctx.Err())
	}
	taken := make(chan struct{})
	go func() {
		defer close(taken)
		direct.connected()
	}()
	select {
	case <-dnsAgain.ctx.Done():
	case <-time.After(platformH3GateTestTimeout):
		t.Fatal("the connected better family did not supersede the lower dial")
	}
	dnsAgain.release()
	select {
	case <-taken:
	case <-time.After(platformH3GateTestTimeout):
		t.Fatal("direct H3 did not take the gate over")
	}
	direct.release()
	if used := platformH3GateTestUsedByteCount(gate); used != 0 {
		t.Fatalf("the gate kept %d bytes", used)
	}

	// the better dial that connects to an empty gate has it at once
	dns = acquireFreePlatformH3Gate(t, gate, TransportModeH3Dns)
	dns.connected()
	direct = waitPlatformH3GateLease(t, acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3), "direct H3 beside the second connection")
	dns.release()
	direct.connected()
	if used := platformH3GateTestUsedByteCount(gate); used != 0 || direct.ctx.Err() != nil {
		t.Fatalf("the family that connected beside an empty gate claims %d bytes, err=%v", used, direct.ctx.Err())
	}
	direct.release()
}

// The end of a dial beside the gate, at any of its stages, returns its claim
// and leaves the connection beside it alone until it has connected.
func TestPlatformH3GateEndsADialBesideAtEveryStage(t *testing.T) {
	gate, waiting := newPlatformH3GateTest()
	dns := acquireFreePlatformH3Gate(t, gate, TransportModeH3Dns)
	dns.connected()

	// while it waits for its claim
	budget := NewPlatformTransportBudget(0, 0)
	ampleBudget := gate.owner.settings.PlatformTransportBudget
	gate.owner.settings.PlatformTransportBudget = budget
	waitCtx, waitCancel := context.WithCancel(t.Context())
	refused := make(chan bool, 1)
	go func() {
		_, _, _, ok := gate.Acquire(waitCtx, TransportModeH3)
		refused <- ok
	}()
	waitPlatformH3GateTest(t, waiting, TransportModeH3)
	waitCancel()
	if <-refused {
		t.Fatal("a canceled wait acquired the gate")
	}
	if stats := budget.Stats(); stats.UsedByteCount != 0 {
		t.Fatalf("the canceled wait kept %d bytes", stats.UsedByteCount)
	}
	gate.owner.settings.PlatformTransportBudget = ampleBudget

	// while it dials
	dialCtx, dialCancel := context.WithCancel(t.Context())
	direct := waitPlatformH3GateLease(t, acquirePlatformH3GateTest(dialCtx, gate, TransportModeH3), "direct H3 beside the connection")
	dialCancel()
	if direct.ctx.Err() == nil {
		t.Fatal("the owner's cancel did not reach the dial")
	}
	direct.release()
	direct.release()
	if used := platformH3GateTestUsedByteCount(gate); used != 0 || dns.ctx.Err() != nil {
		t.Fatalf("the canceled dial kept %d bytes or ended the connection (%v)", used, dns.ctx.Err())
	}

	// while it waits for the connection it supersedes to close
	connectedCtx, connectedCancel := context.WithCancel(t.Context())
	direct = waitPlatformH3GateLease(t, acquirePlatformH3GateTest(connectedCtx, gate, TransportModeH3), "direct H3 beside the connection")
	taken := make(chan struct{})
	go func() {
		defer close(taken)
		direct.connected()
	}()
	<-dns.ctx.Done()
	connectedCancel()
	select {
	case <-taken:
	case <-time.After(platformH3GateTestTimeout):
		t.Fatal("a canceled owner still waits for the gate")
	}
	direct.release()
	dns.release()
	if used := platformH3GateTestUsedByteCount(gate); used != 0 {
		t.Fatalf("the canceled owner kept %d bytes", used)
	}
	acquireFreePlatformH3Gate(t, gate, TransportModeH3Dns).release()
}

// A waiting better family never ends a lower family's dial: the DNS owner
// keeps its context through the handshake while direct H3 waits, which dials
// only once the DNS owner reports itself connected.
func TestPlatformH3GateKeepsALowerFamilyDial(t *testing.T) {
	gate, waiting := newPlatformH3GateTest()
	dnsCtx, dnsConnected, releaseDNS, ok := gate.Acquire(t.Context(), TransportModeH3Dns)
	if !ok {
		t.Fatal("DNS family did not acquire an empty gate")
	}
	directAcquired := acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3)
	// direct H3 has seen the DNS owner dialing and waits
	waitPlatformH3GateTest(t, waiting, TransportModeH3)
	if dnsCtx.Err() != nil {
		t.Fatal("a waiting better family ended the DNS carrier's dial")
	}
	select {
	case <-directAcquired:
		t.Fatal("direct H3 acquired the gate from a dialing DNS owner")
	default:
	}

	dnsConnected()
	direct := waitPlatformH3GateLease(t, directAcquired, "direct H3 beside the dns carrier once it connected")
	if dnsCtx.Err() != nil {
		t.Fatal("direct H3 ended the DNS carrier's connection for its dial")
	}
	direct.release()
	releaseDNS()
}

// A lower family's dial that fails hands the gate to the waiting better
// family without ever being ended by it, and a released owner's late
// `connected` does not expose the next owner's dial.
func TestPlatformH3GateHandsAFailedLowerDialOn(t *testing.T) {
	gate, waiting := newPlatformH3GateTest()
	dnsCtx, dnsConnected, releaseDNS, ok := gate.Acquire(t.Context(), TransportModeH3Dns)
	if !ok {
		t.Fatal("DNS family did not acquire an empty gate")
	}
	directAcquired := acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3)
	waitPlatformH3GateTest(t, waiting, TransportModeH3)
	if dnsCtx.Err() != nil {
		t.Fatal("the DNS dial was ended before it failed")
	}
	// the dial fails: the owner releases the gate without connecting
	releaseDNS()
	waitPlatformH3GateLease(t, directAcquired, "direct H3 after the failed DNS dial").release()

	pumpCtx, _, releasePump, ok := gate.Acquire(t.Context(), TransportModeH3DnsPump)
	if !ok {
		t.Fatal("the pump family did not acquire the free gate")
	}
	defer releasePump()
	// the released DNS owner's late report changes nothing: a better family
	// still waits on the pump's dial
	dnsConnected()
	dnsWaitCtx, dnsWaitCancel := context.WithCancel(t.Context())
	defer dnsWaitCancel()
	dnsAcquired := acquirePlatformH3GateTest(dnsWaitCtx, gate, TransportModeH3Dns)
	waitPlatformH3GateTest(t, waiting, TransportModeH3Dns)
	if pumpCtx.Err() != nil {
		t.Fatal("a stale connected report exposed the pump's dial")
	}
	select {
	case <-dnsAcquired:
		t.Fatal("the DNS family acquired the gate from a dialing pump owner")
	default:
	}
}

// A dns carrier's dial that keeps hearing from alt keeps the gate from a
// waiting better family however long it takes; once it has heard nothing for
// the stall timeout, the better family ends it, at that instant.
func TestPlatformH3GateEndsAStalledLowerFamilyDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate, waiting := newPlatformH3GateTest()
		stallTimeout := gate.owner.settings.H3DnsRaceStallTimeout
		dnsCtx, _, releaseDNS, ok := gate.Acquire(t.Context(), TransportModeH3Dns)
		if !ok {
			t.Fatal("DNS family did not acquire an empty gate")
		}
		clock := quicDialReceiveClockFromContext(dnsCtx)
		if clock == nil {
			t.Fatal("the dns carrier's lease carries no receive clock")
		}
		clock.launch()
		directAcquired := acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3)
		waitPlatformH3GateTest(t, waiting, TransportModeH3)

		// alt answers every second for ten seconds, five stall timeouts
		for range 10 {
			time.Sleep(stallTimeout / 2)
			clock.received()
		}
		synctest.Wait()
		if dnsCtx.Err() != nil {
			t.Fatal("a better family ended a dial that was hearing from alt")
		}
		lastHeard := time.Now()

		// then nothing more: the dial is ended once it has stalled
		<-dnsCtx.Done()
		if stalledFor := time.Since(lastHeard); stalledFor != stallTimeout {
			t.Fatalf("the stalled dial was ended %s after alt last answered, want %s", stalledFor, stallTimeout)
		}
		if !errors.Is(context.Cause(dnsCtx), errQuicDialStalled) {
			t.Fatalf("the stalled dial ended with %v", context.Cause(dnsCtx))
		}
		releaseDNS()
		waitPlatformH3GateLease(t, directAcquired, "direct H3 after the stalled dial released the gate").release()
	})
}

// A dial that has launched nothing hears nothing, so the name lookup before it
// is no silence: it keeps the gate from a better family however long it takes,
// and stalls only its stall timeout after its last candidate's launch.
func TestPlatformH3GateTimesADialsSilenceFromItsLastLaunch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate, waiting := newPlatformH3GateTest()
		stallTimeout := gate.owner.settings.H3DnsRaceStallTimeout
		dns := acquireFreePlatformH3Gate(t, gate, TransportModeH3Dns)
		clock := quicDialReceiveClockFromContext(dns.ctx)
		directAcquired := acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3)
		waitPlatformH3GateTest(t, waiting, TransportModeH3)
		time.Sleep(10 * stallTimeout)
		synctest.Wait()
		if dns.ctx.Err() != nil {
			t.Fatal("a dial that had launched nothing was ended for its silence")
		}
		// two candidates, the second short of the first one's stall
		clock.launch()
		time.Sleep(stallTimeout - time.Millisecond)
		clock.launch()
		lastLaunch := time.Now()
		<-dns.ctx.Done()
		if silentFor := time.Since(lastLaunch); silentFor != stallTimeout {
			t.Fatalf("the dial was ended %s after its last launch, want %s", silentFor, stallTimeout)
		}
		dns.release()
		waitPlatformH3GateLease(t, directAcquired, "direct H3 after the silent dial").release()
	})
}

// A dial that hears nothing at all gives the gate to a lower family waiting
// once h1 has failed, its stall timeout after its launch: a network that
// blackholes direct H3 does not hold the dns carriers off for its handshake
// bound. While h1 has not failed, as when it is reconnecting, the lower family
// waits, and so does it for a dial that has heard its peer.
func TestPlatformH3GateEndsABlackholedDialForALowerFamily(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate, waiting := newPlatformH3GateTest()
		gate.owner.h3Gate = gate
		gate.owner.kickMonitor = NewMonitor()
		stallTimeout := gate.owner.settings.H3DnsRaceStallTimeout
		direct := acquireFreePlatformH3Gate(t, gate, TransportModeH3)
		quicDialReceiveClockFromContext(direct.ctx).launch()
		dnsAcquired := acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3Dns)
		waitPlatformH3GateTest(t, waiting, TransportModeH3Dns)
		time.Sleep(10 * stallTimeout)
		synctest.Wait()
		if direct.ctx.Err() != nil {
			t.Fatal("a lower family ended the better dial before h1 had failed")
		}
		// h1 fails, and the dial has been silent for longer than it may
		gate.owner.setH1DialFailed(true)
		synctest.Wait()
		if !errors.Is(context.Cause(direct.ctx), errQuicDialStalled) {
			t.Fatalf("the blackholed dial still has the gate, cause=%v", context.Cause(direct.ctx))
		}
		select {
		case <-dnsAcquired:
			t.Fatal("the dns carrier acquired the gate before the dial released its socket")
		default:
		}
		direct.release()
		dns := waitPlatformH3GateLease(t, dnsAcquired, "the dns carrier after the blackholed dial")
		dns.release()

		// with h1 failed, at the stall timeout exactly
		direct = acquireFreePlatformH3Gate(t, gate, TransportModeH3)
		dnsAcquired = acquirePlatformH3GateTest(t.Context(), gate, TransportModeH3Dns)
		time.Sleep(time.Second)
		quicDialReceiveClockFromContext(direct.ctx).launch()
		launchTime := time.Now()
		<-direct.ctx.Done()
		if silentFor := time.Since(launchTime); silentFor != stallTimeout {
			t.Fatalf("the blackholed dial was ended %s after its launch, want %s", silentFor, stallTimeout)
		}
		direct.release()
		waitPlatformH3GateLease(t, dnsAcquired, "the dns carrier at the stall timeout").release()

		// one packet of its peer, and it keeps the gate
		direct = acquireFreePlatformH3Gate(t, gate, TransportModeH3)
		clock := quicDialReceiveClockFromContext(direct.ctx)
		clock.launch()
		clock.received()
		dnsWaitCtx, dnsWaitCancel := context.WithCancel(t.Context())
		dnsAcquired = acquirePlatformH3GateTest(dnsWaitCtx, gate, TransportModeH3Dns)
		time.Sleep(10 * stallTimeout)
		synctest.Wait()
		if direct.ctx.Err() != nil {
			t.Fatal("a lower family ended a better dial that heard its peer")
		}
		dnsWaitCancel()
		direct.release()

		// a network change: h1 has not failed on the new path
		gate.owner.Kick()
		if gate.owner.h1Failed() {
			t.Fatal("h1 failed on a path it has not dialed")
		}
	})
}

// A transport with no h1 has none to wait for, and one whose packet stats are
// off cannot be heard on direct H3, whose dial then keeps its own bound.
func TestPlatformH3GateStallsOnlyWhatItCanHear(t *testing.T) {
	gate, _ := newPlatformH3GateTest()
	if gate.owner.h1Failed() {
		t.Fatal("h1 reads as failed before it dialed")
	}
	delete(gate.owner.modePreferences, TransportModeH1)
	if !gate.owner.h1Failed() {
		t.Fatal("a transport without h1 waits for it")
	}
	settings := gate.owner.settings
	for _, c := range []struct {
		mode  TransportMode
		stats *H3QuicPacketStats
		want  time.Duration
	}{
		{mode: TransportModeH3, stats: &H3QuicPacketStats{}, want: settings.H3DnsRaceStallTimeout},
		{mode: TransportModeH3, want: 0},
		{mode: TransportModeH3Dns, want: settings.H3DnsRaceStallTimeout},
		{mode: TransportModeH3DnsPump, want: settings.H3DnsRaceStallTimeout},
	} {
		settings.H3QuicPacketStats = c.stats
		if got := gate.owner.h3DialStallTimeout(c.mode); got != c.want {
			t.Errorf("%s with stats %t stalls after %s, want %s", c.mode, c.stats != nil, got, c.want)
		}
	}
}

func TestPlatformH3GateAllowsOnlyOneFamily(t *testing.T) {
	transport := testingPlatformTransportModes()
	transport.settings = testingDefaultPlatformTransportSettings()
	transport.modePreferences = normalizeTransportModePreferences(map[TransportMode]int{
		TransportModeH3Dns:     2,
		TransportModeH3DnsPump: 2,
	})
	gate := newPlatformH3Gate(transport)

	_, dnsConnected, releaseDNS, ok := gate.Acquire(t.Context(), TransportModeH3Dns)
	if !ok {
		t.Fatal("first H3 family did not acquire")
	}
	dnsConnected()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pumpAcquired := make(chan bool, 1)
	go func() {
		_, _, release, acquired := gate.Acquire(ctx, TransportModeH3DnsPump)
		if acquired {
			release()
		}
		pumpAcquired <- acquired
	}()
	select {
	case <-pumpAcquired:
		t.Fatal("equal-priority H3 family overlapped the active carrier")
	case <-time.After(25 * time.Millisecond):
	}
	releaseDNS()
	select {
	case acquired := <-pumpAcquired:
		if !acquired {
			t.Fatal("waiting H3 family did not acquire after release")
		}
	case <-time.After(time.Second):
		t.Fatal("waiting H3 family was not woken")
	}
}
