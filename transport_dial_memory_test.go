// The memory of carrier dials in flight (transport_dial_memory.go; owner
// 2026-12-15).
package connect

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

// A transport with only what waitDialMemory reads.
func dialMemoryTestTransport(settings *PlatformTransportSettings) *PlatformTransport {
	return &PlatformTransport{
		settings: settings,
		held:     NewMonitorValue(false),
	}
}

// Twelve dials at once, as a kick of every carrier, against a ledger of four:
// four reserve and dial, eight wait, in the order they came, and each dial
// that ends lets exactly the next one in. The ledger never holds more than
// its total, and every dial runs in the end: none is refused or dropped.
// Before the ledger all twelve dialed at once.
func TestDialMemoryLedgerHoldsDialsPastItsTotalInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const dialCount = 12
		const ledgerDialCount = 4
		settings := DefaultPlatformTransportSettings()
		budget := NewTransferMemoryBudget(ledgerDialCount * settings.H1DialMemoryByteCount)
		settings.DialMemoryBudget = budget
		var stateLock sync.Mutex
		waitingCount := 0
		settings.dialMemoryWaitForTest = func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			waitingCount += 1
		}

		dialingCount := 0
		maxDialingCount := 0
		maxUsedByteCount := ByteCount(0)
		order := []int{}
		ends := make([]chan struct{}, dialCount)
		endOnces := make([]sync.Once, dialCount)
		endDial := func(i int) {
			endOnces[i].Do(func() { close(ends[i]) })
		}
		dialsDone := sync.WaitGroup{}
		// a failed assertion still ends every dial, so the bubble can finish
		t.Cleanup(func() {
			for i := range ends {
				endDial(i)
			}
		})
		for i := 0; i < dialCount; i += 1 {
			ends[i] = make(chan struct{})
			transport := dialMemoryTestTransport(settings)
			dialsDone.Add(1)
			go func() {
				defer dialsDone.Done()
				release, wait := transport.waitDialMemory(context.Background(), TransportModeH1)
				if wait != dialWaitElapsed {
					t.Errorf("dial %d: the wait ended %d, want it to dial", i, wait)
					return
				}
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					dialingCount += 1
					maxDialingCount = max(maxDialingCount, dialingCount)
					maxUsedByteCount = max(maxUsedByteCount, budget.UsedByteCount())
					order = append(order, i)
				}()
				// the dial, until the test ends it
				<-ends[i]
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					dialingCount -= 1
				}()
				release()
				release()
			}()
			// the dials arrive one after another, so their order is known
			synctest.Wait()
		}

		snapshot := func() (int, int, []int) {
			stateLock.Lock()
			defer stateLock.Unlock()
			return dialingCount, waitingCount, append([]int{}, order...)
		}
		dialing, waiting, admitted := snapshot()
		if dialing != ledgerDialCount || waiting != dialCount-ledgerDialCount {
			t.Fatalf("%d dials at once against a ledger of %d: %d dialing and %d waiting, want %d and %d",
				dialCount, ledgerDialCount, dialing, waiting, ledgerDialCount, dialCount-ledgerDialCount)
		}
		if got, want := budget.UsedByteCount(), budget.TotalByteCount(); got != want {
			t.Fatalf("the ledger holds %d, want its whole total %d", got, want)
		}

		for next := 0; next < dialCount; next += 1 {
			endDial(admitted[next])
			synctest.Wait()
			dialing, _, admitted = snapshot()
			if want := min(ledgerDialCount, dialCount-next-1); dialing != want {
				t.Fatalf("after %d dials ended, %d are dialing, want %d", next+1, dialing, want)
			}
		}
		dialsDone.Wait()
		for i, dial := range admitted {
			if dial != i {
				t.Fatalf("the dials ran in the order %v, want the order they came", admitted)
			}
		}
		if len(admitted) != dialCount {
			t.Fatalf("%d of %d dials ran", len(admitted), dialCount)
		}
		if maxDialingCount != ledgerDialCount || budget.TotalByteCount() < maxUsedByteCount {
			t.Fatalf("at most %d dials ran at once holding %d, want %d within the total %d",
				maxDialingCount, maxUsedByteCount, ledgerDialCount, budget.TotalByteCount())
		}
		if used := budget.UsedByteCount(); used != 0 {
			t.Fatalf("the ledger holds %d after every dial ended", used)
		}
	})
}

// A waiting dial withdraws, holding nothing, when its runner ends or its
// transport becomes held; a dial larger than the whole ledger takes the whole
// ledger and runs alone; and without a ledger a dial reserves nothing.
func TestDialMemoryLedgerWaitWithdrawsAndBoundsTheLargeDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultPlatformTransportSettings()
		budget := NewTransferMemoryBudget(settings.H1DialMemoryByteCount)
		settings.DialMemoryBudget = budget
		first := dialMemoryTestTransport(settings)
		releaseFirst, wait := first.waitDialMemory(context.Background(), TransportModeH1)
		if wait != dialWaitElapsed {
			t.Fatal("the first dial did not reserve")
		}

		ctx, cancel := context.WithCancel(context.Background())
		closedWait := make(chan dialWait, 1)
		go func() {
			_, wait := dialMemoryTestTransport(settings).waitDialMemory(ctx, TransportModeH1)
			closedWait <- wait
		}()
		heldTransport := dialMemoryTestTransport(settings)
		heldWait := make(chan dialWait, 1)
		go func() {
			_, wait := heldTransport.waitDialMemory(context.Background(), TransportModeH1)
			heldWait <- wait
		}()
		synctest.Wait()
		cancel()
		heldTransport.held.Set(true)
		synctest.Wait()
		if got := <-closedWait; got != dialWaitClosed {
			t.Fatalf("a waiting dial whose runner ended returned %d, want closed", got)
		}
		if got := <-heldWait; got != dialWaitHeld {
			t.Fatalf("a waiting dial whose transport became held returned %d, want held", got)
		}
		releaseFirst()
		if used := budget.UsedByteCount(); used != 0 {
			t.Fatalf("the withdrawn dials left %d reserved", used)
		}

		// an h3 dial is larger than this ledger: it takes all of it
		releaseLarge, wait := dialMemoryTestTransport(settings).waitDialMemory(context.Background(), TransportModeH3)
		if wait != dialWaitElapsed || budget.UsedByteCount() != budget.TotalByteCount() {
			t.Fatalf("a dial larger than the ledger reserved %d of %d (wait %d)", budget.UsedByteCount(), budget.TotalByteCount(), wait)
		}
		releaseLarge()

		unledgered := DefaultPlatformTransportSettings()
		release, wait := dialMemoryTestTransport(unledgered).waitDialMemory(context.Background(), TransportModeH1)
		if wait != dialWaitElapsed {
			t.Fatal("a dial without a ledger waited")
		}
		release()
	})
}

// A platform that parks each upgrade until the test releases it, counting
// the transports (by their instance header) whose dials are parked there.
type dialMemoryTestPlatform struct {
	url string

	stateLock sync.Mutex
	holding   bool
	release   chan struct{}
	parked    map[string]bool
	// how many transports have a dial parked at the platform
	parkedCount *MonitorValue[int]
}

func newDialMemoryTestPlatform(t *testing.T) *dialMemoryTestPlatform {
	t.Helper()
	platform := &dialMemoryTestPlatform{
		holding:     true,
		release:     make(chan struct{}),
		parked:      map[string]bool{},
		parkedCount: NewMonitorValue(0),
	}
	closing := make(chan struct{})
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := newTestingLoopbackHttpServer(t, 4, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release := func() chan struct{} {
			platform.stateLock.Lock()
			defer platform.stateLock.Unlock()
			if !platform.holding {
				return nil
			}
			platform.parked[r.Header.Get("X-UR-InstanceId")] = true
			platform.parkedCount.Set(len(platform.parked))
			return platform.release
		}()
		if release != nil {
			select {
			case <-release:
			case <-closing:
				return
			case <-r.Context().Done():
				return
			}
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		go func() {
			<-closing
			ws.Close()
		}()
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}), false)
	platform.url = "ws" + strings.TrimPrefix(server.URL, "http")
	t.Cleanup(func() {
		close(closing)
		server.Close()
	})
	return platform
}

// Lets the parked upgrades through, and holds the next ones when hold is set.
func (self *dialMemoryTestPlatform) releaseParked(hold bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	close(self.release)
	self.release = make(chan struct{})
	clear(self.parked)
	self.parkedCount.Set(0)
	self.holding = hold
}

// Six carriers kicked at once share a ledger of two dials. Their re-dials do
// not all reach the platform: two do, the other four wait for the ledger, and
// once the platform answers, every carrier reconnects. Before the ledger the
// six re-dials were all in flight at once, each with its handshake, key share
// and platform check.
func TestKickBurstDialsWaitForTheDialLedger(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const transportCount = 6
	const ledgerDialCount = 2

	platform := newDialMemoryTestPlatform(t)
	waiting := NewMonitorValue(0)
	base := testingPlatformTransportSettings()
	budget := NewTransferMemoryBudget(ledgerDialCount * base.H1DialMemoryByteCount)
	transports := []*PlatformTransport{}
	connections := []*MonitorValue[testingTransportConnectionCounts]{}
	for i := 0; i < transportCount; i += 1 {
		settings := testingPlatformTransportSettings()
		settings.ReconnectTimeout = 60 * time.Second
		settings.DialMemoryBudget = budget
		settings.dialMemoryWaitForTest = func() {
			waiting.Update(func(count int) int { return count + 1 })
		}
		connections = append(connections, observeTestingTransportConnections(settings))
		transports = append(transports, testingPlatformTransport(t, ctx, platform.url, settings))
	}
	// every transport is either parked at the platform or waiting for the
	// ledger: the count that waited advances past a phase's start
	waitAccounted := func(phase string, waitingBefore int) (parked int, waited int) {
		t.Helper()
		deadline := time.After(15 * time.Second)
		for {
			parkedCount, parkedNotify := platform.parkedCount.Get()
			waitingCount, waitingNotify := waiting.Get()
			if transportCount <= parkedCount+waitingCount-waitingBefore {
				return parkedCount, waitingCount - waitingBefore
			}
			select {
			case <-parkedNotify:
			case <-waitingNotify:
			case <-deadline:
				t.Fatalf("%s: %d transports parked at the platform and %d waiting for the ledger, want all %d accounted for",
					phase, parkedCount, waitingCount-waitingBefore, transportCount)
			}
		}
	}
	connectAll := func(phase string, want int) {
		t.Helper()
		for i, connection := range connections {
			if counts, ok := waitTestingTransportConnections(connection, 15*time.Second, func(counts testingTransportConnectionCounts) bool {
				return want <= counts.connected
			}); !ok {
				t.Fatalf("%s: transport %d connected %d times, want %d", phase, i, counts.connected, want)
			}
		}
	}
	// lets parked dials through until every transport has a connection,
	// holding nothing more after
	drain := func(phase string, want int) {
		t.Helper()
		platform.releaseParked(false)
		connectAll(phase, want)
	}

	// the transports' first dials, a tunnel start
	parked, waited := waitAccounted("start", 0)
	if ledgerDialCount < parked || budget.TotalByteCount() < budget.UsedByteCount() {
		t.Fatalf("start: %d dials in flight holding %d past a ledger of %d dials (%d)",
			parked, budget.UsedByteCount(), ledgerDialCount, budget.TotalByteCount())
	}
	drain("start", 1)

	// a network change kicks every carrier at once
	func() {
		platform.stateLock.Lock()
		defer platform.stateLock.Unlock()
		platform.holding = true
	}()
	waitingBefore, _ := waiting.Get()
	for _, transport := range transports {
		transport.Kick()
	}
	parked, waited = waitAccounted("kick", waitingBefore)
	if ledgerDialCount < parked {
		t.Fatalf("kick: %d re-dials in flight at once past a ledger of %d", parked, ledgerDialCount)
	}
	if waited < transportCount-ledgerDialCount {
		t.Fatalf("kick: %d re-dials waited for the ledger, want at least %d", waited, transportCount-ledgerDialCount)
	}
	if budget.TotalByteCount() < budget.UsedByteCount() {
		t.Fatalf("kick: the ledger holds %d past its total %d", budget.UsedByteCount(), budget.TotalByteCount())
	}
	drain("kick", 2)
	if used := budget.UsedByteCount(); used != 0 {
		t.Fatalf("the ledger holds %d once every carrier reconnected", used)
	}
}
