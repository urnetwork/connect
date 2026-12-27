// The dials over tcp and those over udp that wait for the memory of dials
// (transport_dial_memory.go).
package connect

import (
	"context"
	"crypto/tls"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Whether a transport is connected within timeout, and after how long.
func (self *leaseTestDevice) firstConnectedWithin(timeout time.Duration) (time.Duration, bool) {
	startTime := time.Now()
	for time.Since(startTime) <= timeout {
		if connectedCount, _ := self.connections(); 0 < connectedCount {
			return time.Since(startTime), true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return time.Since(startTime), false
}

// A phone with six servers on a network that carries no h3. The network is silent for
// 50 s and every connection ends. Then tcp works again, and a transport is connected
// within the time of one h1 dial. Two h3 dials used to hold all the memory for dials,
// and then the next two, 30 s each, and the first h1 dial that could connect waited
// for 55 s behind them.
func TestTransportsConnectOverTcpSoonAfterASilenceWhereH3IsBlocked(t *testing.T) {
	options := leaseTestDeviceOptions{transportCount: 6, noExtender: true, dialLedgerByteCount: mib(1)}
	options.start = func(device *leaseTestDevice) {
		device.h3Blocked.Store(true)
		device.tcpWorks.Store(true)
	}
	runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
		time.Sleep(2 * time.Minute)
		if connectedCount, _ := device.connections(); connectedCount != options.transportCount {
			t.Fatalf("%d of %d transports are connected before the silence", connectedCount, options.transportCount)
		}
		device.tcpWorks.Store(false)
		device.h1Front.drop()
		time.Sleep(50 * time.Second)
		if connectedCount, _ := device.connections(); connectedCount != 0 {
			t.Fatalf("%d transports are connected in the silence", connectedCount)
		}
		device.tcpWorks.Store(true)
		dialTimeout := device.strategies[0].ConnectSettings().RequestTimeout
		if duration, ok := device.firstConnectedWithin(dialTimeout); !ok {
			t.Errorf("no transport is connected %s after the silence, want one within an h1 dial's %s", duration, dialTimeout)
		}
	})
}

// The same phone on a network that carries h3 and no tcp. Every connection ends, the
// network is silent for 5 s, and then h3 works again. A transport is connected within
// the time of one h1 dial. The h1 dials used to hold all the memory for dials in
// turn, 15 s each, and the first h3 dial began once all six had failed.
func TestTransportsConnectOverH3SoonAfterASilenceWhereTcpIsBlocked(t *testing.T) {
	options := leaseTestDeviceOptions{transportCount: 6, noExtender: true, dialLedgerByteCount: mib(1)}
	runLeaseTestDevice(t, options, func(t *testing.T, device *leaseTestDevice) {
		time.Sleep(3 * time.Minute)
		if connectedCount, _ := device.connections(); connectedCount == 0 {
			t.Fatal("no transport is connected over h3 before the silence")
		}
		device.h3Blocked.Store(true)
		device.h3Front.disconnect()
		time.Sleep(5 * time.Second)
		if connectedCount, _ := device.connections(); connectedCount != 0 {
			t.Fatalf("%d transports are connected in the silence", connectedCount)
		}
		device.h3Blocked.Store(false)
		dialTimeout := device.strategies[0].ConnectSettings().RequestTimeout
		if duration, ok := device.firstConnectedWithin(dialTimeout); !ok {
			t.Errorf("no transport is connected %s after the silence, want one within an h1 dial's %s", duration, dialTimeout)
		}
	})
}

// Dials of the synctest bubble that wait for the memory of one ledger.
type dialMemoryTestLine struct {
	t        *testing.T
	settings *PlatformTransportSettings
	// how long a dial may wait after a network change before it asks for memory
	strategySettings *ClientStrategySettings
	transports       []*PlatformTransport
	ends             map[string]func()

	stateLock sync.Mutex
	// the dials that were given their memory, in that order
	admitted []string
}

func newDialMemoryTestLine(t *testing.T, ledgerByteCount ByteCount) *dialMemoryTestLine {
	settings := DefaultPlatformTransportSettings()
	settings.DialMemoryBudget = NewTransferMemoryBudget(ledgerByteCount)
	return &dialMemoryTestLine{t: t, settings: settings, strategySettings: DefaultClientStrategySettings(), ends: map[string]func(){}}
}

// The dial joins behind those that wait, and has its memory from when it is given it
// until end, or until the test is over.
func (self *dialMemoryTestLine) join(name string, mode TransportMode) {
	transport, ended := dialMemoryTestTransport(self.settings), make(chan struct{})
	transport.targetMode, transport.kickMonitor = TransportModeAuto, NewMonitor()
	transport.clientStrategy = &ClientStrategy{settings: self.strategySettings}
	self.transports = append(self.transports, transport)
	self.ends[name] = func() { close(ended) }
	go func() {
		release, wait := transport.waitDialMemory(self.t.Context(), mode)
		if wait == dialWaitElapsed {
			self.admit(name)
			select {
			case <-ended:
			case <-self.t.Context().Done():
			}
		}
		release()
	}()
	synctest.Wait()
}

// The network changes for the transports of all these dials.
func (self *dialMemoryTestLine) changeNetwork() {
	for _, transport := range self.transports {
		transport.networkChanged()
	}
	synctest.Wait()
}

// The dial ends, and those that wait are given what it held.
func (self *dialMemoryTestLine) end(name string) {
	self.ends[name]()
	synctest.Wait()
}

// Notes that the dial was given its memory. The dials do so each on its own goroutine.
func (self *dialMemoryTestLine) admit(name string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.admitted = append(self.admitted, name)
}

// A copy of the dials that were given their memory so far.
func (self *dialMemoryTestLine) admittedNames() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.admitted)
}

func (self *dialMemoryTestLine) wantAdmitted(what string, names ...string) {
	self.t.Helper()
	if admitted := self.admittedNames(); !slices.Equal(admitted, names) {
		self.t.Fatalf("%s: the dials with memory were %v, want %v", what, admitted, names)
	}
}

// Memory for two dials, which two h1 dials hold. What comes free goes to the longest
// waiting dial of the kind that holds the least, so each kind has one dial while both
// wait. It used to go to the longest waiting dial whatever held the rest. A kind that
// waits alone is given all of it.
func TestFreedDialMemoryGoesToTheKindThatHoldsTheLeast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := newDialMemoryTestLine(t, mib(1))
		for _, name := range []string{"h1 a", "h1 b", "h1 c", "h1 d"} {
			line.join(name, TransportModeH1)
		}
		line.join("h3 a", TransportModeH3)
		line.join("h3dns", TransportModeH3Dns)
		line.join("h1 e", TransportModeH1)
		admitted := []string{"h1 a", "h1 b"}
		line.wantAdmitted("two h1 dials came first", admitted...)
		for _, step := range []struct {
			what  string
			ended string
			next  string
		}{
			{what: "an h1 dial holds the rest and h3 dials wait", ended: "h1 a", next: "h3 a"},
			{what: "an h3 dial holds the rest and h1 dials wait", ended: "h1 b", next: "h1 c"},
			{what: "an h1 dial holds the rest and an h3dns dial waits", ended: "h3 a", next: "h3dns"},
			{what: "an h3dns dial holds the rest and h1 dials wait", ended: "h1 c", next: "h1 d"},
			{what: "only an h1 dial waits, and another holds the rest", ended: "h3dns", next: "h1 e"},
		} {
			line.end(step.ended)
			admitted = append(admitted, step.next)
			line.wantAdmitted(step.what, admitted...)
		}
		line.end("h1 d")
		line.end("h1 e")
		if usedByteCount := line.settings.DialMemoryBudget.UsedByteCount(); usedByteCount != 0 {
			t.Errorf("the ledger holds %d after every dial", usedByteCount)
		}
	})
}

// Memory for one dial: when it ends no kind holds any, and the longest waiting dial of
// all goes next.
func TestDialsOfBothKindsGoInOrderWhereNeitherHoldsMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := newDialMemoryTestLine(t, kib(500))
		names := []string{"h1 a", "h1 b", "h3 a", "h3 b", "h1 c"}
		for _, name := range names {
			mode := TransportModeH1
			if name[:2] == "h3" {
				mode = TransportModeH3
			}
			line.join(name, mode)
		}
		for i, name := range names {
			line.wantAdmitted("one dial at a time", names[:i+1]...)
			line.end(name)
		}
	})
}

// Memory for two dials. In a silence two h1 dials hold it and two h3 dials wait. The
// network changes, which ends the h1 dials, and an h1 dial of another transport asks a
// moment later. It has its memory at once, since the h3 dials left it room. Both h3
// dials used to be given theirs before the h1 dial asked, and where the new network
// carried no h3, no transport was connected until they had failed.
func TestAnH1DialHasMemoryAtOnceAfterANetworkChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := newDialMemoryTestLine(t, mib(1))
		line.join("old h1 a", TransportModeH1)
		line.join("old h1 b", TransportModeH1)
		line.join("h3 a", TransportModeH3)
		line.join("h3 b", TransportModeH3)
		admitted := []string{"old h1 a", "old h1 b"}
		line.wantAdmitted("in the silence", admitted...)
		line.changeNetwork()
		line.end("old h1 a")
		line.end("old h1 b")
		admitted = append(admitted, "h3 a")
		line.wantAdmitted("the network changed", admitted...)
		time.Sleep(line.strategySettings.ReconnectFastPathMaxDelay / 2)
		line.join("h1", TransportModeH1)
		admitted = append(admitted, "h1")
		line.wantAdmitted("the h1 dial asked", admitted...)
	})
}

// The same change on a network that carries h3. The first h3 dial is connected and
// gives its memory back, and the next h3 dial has it at once: h3 dials that leave room
// keep their places in line, and h1 dials that ask meanwhile do not take all of it.
func TestH3DialsThatLeaveRoomGoOnOneAfterAnother(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := newDialMemoryTestLine(t, mib(1))
		line.join("h3 a", TransportModeH3)
		line.changeNetwork()
		line.join("h3 b", TransportModeH3)
		line.join("h3 c", TransportModeH3)
		line.join("h1 a", TransportModeH1)
		line.join("h1 b", TransportModeH1)
		admitted := []string{"h3 a", "h1 a"}
		line.wantAdmitted("the h1 dials asked", admitted...)
		for _, step := range []struct{ ended, next string }{{ended: "h3 a", next: "h3 b"}, {ended: "h3 b", next: "h3 c"}} {
			line.end(step.ended)
			admitted = append(admitted, step.next)
			line.wantAdmitted(step.ended+" is connected", admitted...)
		}
	})
}

// No h1 dial asks after a network change. The first h3 dial has its memory at once and
// the second once the h1 dials had their time, and from then on h3 dials have all that
// is free at once.
func TestH3DialsHaveAllTheMemoryWhenNoH1DialAsksAfterANetworkChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := newDialMemoryTestLine(t, mib(1))
		line.join("old h3", TransportModeH3)
		line.changeNetwork()
		line.end("old h3")
		line.join("h3 a", TransportModeH3)
		line.join("h3 b", TransportModeH3)
		line.wantAdmitted("right after the change", "old h3", "h3 a")
		time.Sleep(line.strategySettings.ReconnectFastPathMaxDelay)
		synctest.Wait()
		line.wantAdmitted("the h1 dials had their time", "old h3", "h3 a", "h3 b")
		line.end("h3 b")
		line.join("h3 c", TransportModeH3)
		line.wantAdmitted("later", "old h3", "h3 a", "h3 b", "h3 c")
	})
}

// Memory for four dials. The h3 dials leave room until the first h1 dial has its
// memory, and then they are given what is left at once.
func TestH3DialsLeaveRoomOnlyUntilAnH1DialHasMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := newDialMemoryTestLine(t, mib(2))
		line.join("h3 a", TransportModeH3)
		line.changeNetwork()
		line.join("h3 b", TransportModeH3)
		line.wantAdmitted("right after the change", "h3 a")
		line.join("h1", TransportModeH1)
		// the h1 dial's reservation gives the h3 dial that waits its memory in the same
		// step, and each notes it on its own goroutine, so their order says nothing
		admitted := slices.Sorted(slices.Values(line.admittedNames()))
		if want := []string{"h1", "h3 a", "h3 b"}; !slices.Equal(admitted, want) {
			t.Fatalf("the h1 dial asked: the dials with memory were %v, want %v", admitted, want)
		}
	})
}

// The socket that a transport prepares to replace its h1 connection is a dial over tcp:
// while it holds memory beside an h3 dial that ends, the next h3 dial goes before an h1
// dial that waits for longer.
func TestAPreparedReplacementHoldsDialMemoryOfTheTcpDials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		line := newDialMemoryTestLine(t, mib(1))
		line.settings.PlatformTransportBudget = NewPlatformTransportBudget(2*line.settings.H1MemoryReservationByteCount(), 2)
		strategy, _ := newDeliveryTestStrategy(t, &tls.Config{ServerName: "platform.example"})
		strategy.settings.ConnectSettings.DialContextSettings = &DialContextSettings{
			DialContext: func(ctx context.Context, _ string, _ string) (net.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		preparation := strategy.prepareReplacementH1(ctx, "wss://192.0.2.1", line.settings)
		if preparation == nil {
			t.Fatal("no replacement is prepared")
		}
		defer preparation.closeAndWait()
		synctest.Wait()
		if usedByteCount := line.settings.DialMemoryBudget.UsedByteCount(); usedByteCount != line.settings.H1DialMemoryByteCount {
			t.Fatalf("the prepared replacement holds %d, want %d", usedByteCount, line.settings.H1DialMemoryByteCount)
		}
		line.join("h3 a", TransportModeH3)
		line.join("h1 a", TransportModeH1)
		line.join("h3 b", TransportModeH3)
		line.end("h3 a")
		line.wantAdmitted("the prepared replacement holds the rest", "h3 a", "h3 b")
		line.end("h3 b")
		line.end("h1 a")
	})
}

// A waiter in turn is passed by none that came after it, also not by one of an even
// share that holds less than those before it.
func TestAnEvenShareDoesNotPassAWaiterInTurn(t *testing.T) {
	budget := NewTransferMemoryBudget(100)
	one, other := newTransferMemoryBudgetEvenShareWithParent(budget), newTransferMemoryBudgetEvenShareWithParent(budget)
	if !one.TryReserve(50) || !one.TryReserve(50) {
		t.Fatal("the budget has no room")
	}
	queue := func(reserved bool, waiter *transferMemoryReserveWaiter) *transferMemoryReserveWaiter {
		if reserved || waiter == nil {
			t.Fatal("a full budget reserves, or takes no waiter")
		}
		return waiter
	}
	before := queue(one.tryReserveOrQueue(50))
	inTurn := queue(budget.tryReserveOrQueueInTurn(100))
	after := queue(other.tryReserveOrQueue(50))
	isGranted := func(waiter *transferMemoryReserveWaiter) bool {
		select {
		case <-waiter.ready:
			return true
		default:
			return false
		}
	}
	for _, step := range []struct {
		what    string
		release func()
		granted [3]bool
	}{
		{what: "half is free", release: func() { one.Release(50) }, granted: [3]bool{true, false, false}},
		{what: "half is free again", release: func() { one.Release(50) }, granted: [3]bool{true, false, false}},
		{what: "all is free", release: func() { one.Release(50) }, granted: [3]bool{true, true, false}},
		{what: "all is free again", release: func() { budget.Release(100) }, granted: [3]bool{true, true, true}},
	} {
		step.release()
		if granted := [3]bool{isGranted(before), isGranted(inTurn), isGranted(after)}; granted != step.granted {
			t.Fatalf("%s: the one before the waiter in turn, that and the one after it are granted %v, want %v", step.what, granted, step.granted)
		}
	}
	other.Release(50)
	if usedByteCount := budget.UsedByteCount(); usedByteCount != 0 {
		t.Errorf("the budget holds %d in the end", usedByteCount)
	}
}

// A second handshake of an h1 dial that needs more than the whole ledger takes all of
// it and runs alone, as a dial that large does.
func TestASecondHandshakeLargerThanTheDialLedgerTakesAllOfIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ledgerByteCount := kib(500)
		line := newDialMemoryTestLine(t, ledgerByteCount)
		memory, wait := dialMemoryTestTransport(line.settings).waitDialAttemptMemory(t.Context(), TransportModeH1)
		if wait != dialWaitElapsed {
			t.Fatalf("the wait of the only dial ended %d", wait)
		}
		defer memory.endDial()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		attemptCtx, release, ok := memory.acquire(ctx)
		if !ok {
			t.Fatal("the dial's first attempt has no memory")
		}
		defer release()
		if !dialAttemptHoldFrom(attemptCtx).acquireRetry(attemptCtx) {
			t.Fatal("the second handshake waited until its time was over, alone in the ledger")
		}
		if usedByteCount := line.settings.DialMemoryBudget.UsedByteCount(); usedByteCount != ledgerByteCount {
			t.Errorf("the second handshake holds %d, want all %d", usedByteCount, ledgerByteCount)
		}
	})
}
