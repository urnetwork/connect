// Whose ledger counts a strategy's API work in flight as its ledger's owner
// leaves (net_http_api_ledger_handover.go).
package connect

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A request in flight as its ledger's owner leaves goes on to its answer, and
// what it holds leaves that ledger at once: it is the process's until the
// strategy's next owner takes it over, and the next owner's until the request
// ends. The same when the next owner comes before the first leaves.
//
// Root cause: a request's memory stayed in the ledger it was taken in. A
// request on a dark route held its 64 KiB, and its connection's handshake's 176
// KiB, in a closed device's ledger until its timeout, and the device opened
// after it counted nothing of them.
func TestApiRequestInFlightLeavesALedgerWhoseOwnerLeft(t *testing.T) {
	for _, nextFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			route := newApiMemoryTestRoute()
			strategy, first := newApiMemoryTestStrategy(t, route.answer)
			byteCount := strategy.settings.ApiRequestMemoryByteCount
			firstShare := strategy.responseBodyBudget.Load()
			unownedByteCount := UnownedApiMemoryByteCount()
			second := NewTransferMemoryBudget(1024 * 1024)

			done := make(chan error, 1)
			go func() {
				_, err := HttpGetWithStrategyRaw(t.Context(), strategy, "https://api.example/synthetic", "")
				done <- err
			}()
			synctest.Wait()
			if held := first.HeldByteCount(); held != byteCount || route.reachedCount() != 1 {
				t.Fatalf("the ledger holds %d for the request in flight, want %d", held, byteCount)
			}

			if !nextFirst {
				strategy.ReleaseResponseBodyBudget(first)
				if held := first.HeldByteCount(); held != 0 {
					t.Errorf("LEFT_LEDGER_HELD: the ledger whose owner left holds %d of the request in flight", held)
				}
				if unowned := UnownedApiMemoryByteCount() - unownedByteCount; unowned != byteCount {
					t.Errorf("between owners the process counts %d of the request in flight, want %d", unowned, byteCount)
				}
			}
			strategy.SetResponseBodyBudget(second)
			strategy.ReleaseResponseBodyBudget(first)
			if held := first.HeldByteCount(); held != 0 {
				t.Errorf("LEFT_LEDGER_HELD: the ledger whose owner left holds %d of the request in flight", held)
			}
			if held := second.HeldByteCount(); held != byteCount {
				t.Errorf("the next owner's ledger holds %d of the request in flight, want %d", held, byteCount)
			}
			if unowned := UnownedApiMemoryByteCount() - unownedByteCount; unowned != 0 {
				t.Errorf("with an owner the process still counts %d of the request in flight", unowned)
			}

			route.open()
			if err := <-done; err != nil {
				t.Errorf("the request did not outlive its ledger's owner: %v", err)
			}
			synctest.Wait()
			if held := first.HeldByteCount() + second.HeldByteCount(); held != 0 {
				t.Errorf("after the request the ledgers hold %d", held)
			}
			if used := firstShare.requestSlots.UsedByteCount(); used != 0 {
				t.Errorf("after the request %d slots are taken", used)
			}
		})
	}
}

// Every kind of API work's bytes follow the strategy's ledger: a request's with
// its copy, a discovery's, an exit's setup's that ends with a request in
// flight, a connection's handshake's, an answer's mid read, and small work's
// counted beside them (CountApiMemory). Each gives back in the ledger they
// moved to exactly what it holds, and its slot or room where it took it. A
// reservation the next ledger has no room for is counted there, so nothing
// waits and nothing goes uncounted.
func TestApiMemoryFollowsTheStrategysLedger(t *testing.T) {
	const kib = 1024
	for _, c := range []struct {
		name string
		// starts the work, returns what it holds and its end
		start func(t *testing.T, strategy *ClientStrategy) (heldByteCount ByteCount, end func())
	}{
		{name: "request with a copy", start: func(t *testing.T, strategy *ClientStrategy) (ByteCount, func()) {
			ctx, endRequest, err := strategy.beginApiRequest(t.Context(), smallAnswerTestTarget, 0)
			if err != nil {
				t.Fatal(err)
			}
			memory := apiRequestMemoryFrom(ctx)
			releaseOwn, _ := memory.acquireAttempt(ctx)
			releaseCopy, _ := memory.acquireAttempt(ctx)
			return strategy.settings.ApiRequestMemoryByteCount + strategy.settings.ApiRequestCopyMemoryByteCount, func() {
				releaseCopy()
				endRequest()
				releaseOwn()
			}
		}},
		{name: "discovery", start: func(t *testing.T, strategy *ClientStrategy) (ByteCount, func()) {
			_, _, end, err := strategy.beginApiOperation(t.Context(), 96*kib, apiOperationRequest)
			if err != nil {
				t.Fatal(err)
			}
			return 96 * kib, end
		}},
		{name: "exit setup that ended with a request in flight", start: func(t *testing.T, strategy *ClientStrategy) (ByteCount, func()) {
			ctx, _, end, err := strategy.beginApiOperation(t.Context(), 300*kib, apiOperationAdmitted)
			if err != nil {
				t.Fatal(err)
			}
			_, endRequest, err := strategy.beginApiRequest(ctx, smallAnswerTestTarget, 0)
			if err != nil {
				t.Fatal(err)
			}
			end()
			return strategy.settings.ApiRequestMemoryByteCount, endRequest
		}},
		{name: "handshake", start: func(t *testing.T, strategy *ClientStrategy) (ByteCount, func()) {
			byteCount := strategy.settings.ApiTlsHandshakeMemoryByteCount
			release, err := strategy.responseBodyBudget.reserveHandshake(t.Context(), byteCount, make(chan struct{}, 1))
			if err != nil {
				t.Fatal(err)
			}
			return byteCount, release
		}},
		{name: "answer mid read", start: func(t *testing.T, strategy *ClientStrategy) (ByteCount, func()) {
			reader, writer := io.Pipe()
			done := make(chan error, 1)
			go func() {
				read, err := readHttpResponseBodyReserved(&http.Response{ContentLength: 200 * kib, Body: reader}, 0, strategy.responseBodyLedger())
				if err == nil && len(read) != 200*kib {
					t.Errorf("read %d bytes, want %d", len(read), 200*kib)
				}
				done <- err
			}()
			writer.Write(bytes.Repeat([]byte{0x2a}, 100*kib))
			return 200 * kib, func() {
				writer.Write(bytes.Repeat([]byte{0x2a}, 100*kib))
				writer.Close()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
		}},
		{name: "small work beside the requests", start: func(t *testing.T, strategy *ClientStrategy) (ByteCount, func()) {
			return 10 * kib, strategy.CountApiMemory(10 * kib)
		}},
	} {
		// a next ledger with room for it all, and one with room for nothing
		for _, nextByteCount := range []ByteCount{1024 * kib, 1} {
			synctest.Test(t, func(t *testing.T) {
				strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {})
				firstShare := strategy.responseBodyBudget.Load()
				unownedByteCount := UnownedApiMemoryByteCount()
				heldByteCount, end := c.start(t, strategy)
				synctest.Wait()
				if held := first.HeldByteCount(); held != heldByteCount {
					t.Fatalf("%s: the ledger holds %d, want %d", c.name, held, heldByteCount)
				}
				strategy.ReleaseResponseBodyBudget(first)
				if held := first.HeldByteCount(); held != 0 {
					t.Errorf("LEFT_LEDGER_HELD: %s: the ledger whose owner left holds %d", c.name, held)
				}
				if unowned := UnownedApiMemoryByteCount() - unownedByteCount; unowned != heldByteCount {
					t.Errorf("%s: between owners the process counts %d, want %d", c.name, unowned, heldByteCount)
				}
				second := NewTransferMemoryBudget(nextByteCount)
				strategy.SetResponseBodyBudget(second)
				if held := second.HeldByteCount(); held != heldByteCount {
					t.Errorf("%s: the next ledger of %d holds %d, want %d", c.name, nextByteCount, held, heldByteCount)
				}
				if used := second.UsedByteCount(); nextByteCount < used {
					t.Errorf("%s: the next ledger admits %d of its %d", c.name, used, nextByteCount)
				}
				end()
				synctest.Wait()
				for name, held := range map[string]ByteCount{
					"first ledger":   first.HeldByteCount(),
					"next ledger":    second.HeldByteCount(),
					"process":        UnownedApiMemoryByteCount() - unownedByteCount,
					"first's slots":  firstShare.requestSlots.UsedByteCount(),
					"first's setups": firstShare.setupRoom.UsedByteCount(),
				} {
					if held != 0 {
						t.Errorf("%s: after the work the %s holds %d", c.name, name, held)
					}
				}
			})
		}
	}
}

// An answer that waits for its room as its ledger's owner leaves waits on in
// the next owner's, behind the read that moved there, and holds nothing in the
// one that left. One whose wait ends with its request holds nothing.
func TestApiAnswerWaitGoesOnInTheNextLedger(t *testing.T) {
	const kib = 1024
	synctest.Test(t, func(t *testing.T) {
		strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {})
		ledger := &strategy.responseBodyBudget
		shareByteCount := ledger.Load().share.TotalByteCount()
		if !ledger.tryReserve(shareByteCount) {
			t.Fatal("the share has no room for the test's read")
		}
		reserved := make(chan ByteCount, 1)
		wait := func(ctx context.Context, byteCount ByteCount) {
			go func() {
				reservedByteCount, ok := ledger.reserveInOrder(ctx, byteCount)
				if !ok {
					reservedByteCount = -1
				}
				reserved <- reservedByteCount
			}()
			synctest.Wait()
		}
		wait(t.Context(), 100*kib)
		second := NewTransferMemoryBudget(1024 * kib)
		strategy.SetResponseBodyBudget(second)
		synctest.Wait()
		if len(reserved) != 0 {
			t.Error("the answer passed the read that moved to the next ledger ahead of it")
		}
		if first.HeldByteCount() != 0 || second.HeldByteCount() != shareByteCount {
			t.Errorf("the ledger whose owner left holds %d and the next %d, want 0 and the read's %d", first.HeldByteCount(), second.HeldByteCount(), shareByteCount)
		}
		ledger.release(shareByteCount)
		if got := <-reserved; got != 100*kib {
			t.Errorf("in the next ledger the answer's wait reserved %d, want %d", got, 100*kib)
		}
		ctx, cancel := context.WithCancel(t.Context())
		wait(ctx, shareByteCount)
		cancel()
		if got := <-reserved; got != -1 {
			t.Errorf("a wait whose request ended reserved %d", got)
		}
		ledger.release(100 * kib)
		if held := first.HeldByteCount() + second.HeldByteCount(); held != 0 {
			t.Errorf("after the answers the ledgers hold %d", held)
		}
	})
}

// An answer whose room is granted just as its ledger's owner leaves gives it
// back there and reserves in the next ledger.
func TestApiAnswerGrantedAsItsOwnerLeavesReservesInTheNextLedger(t *testing.T) {
	const kib = 1024
	strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {})
	ledger := &strategy.responseBodyBudget
	left := ledger.Load()
	// what a wait's grant reserves before the wait runs
	if !left.share.TryReserve(100 * kib) {
		t.Fatal("the share has no room")
	}
	second := NewTransferMemoryBudget(1024 * kib)
	strategy.SetResponseBodyBudget(second)
	if ledger.takeGranted(left, 100*kib) {
		t.Error("the answer took its room in a ledger whose owner left")
	}
	if held := first.HeldByteCount() + second.HeldByteCount(); held != 0 {
		t.Errorf("the ledgers hold %d of the grant given back", held)
	}
}

// The next share reserves what it has room for of what large work holds, and
// counts the rest, so the next owner's work has no fresh room beside it. What
// large work gives back comes off the counted rest first, so what is held past
// the share's admission goes as soon as anything ends.
func TestApiMemoryCarriedPastTheNextShareGoesFirst(t *testing.T) {
	const kib = 1024
	strategy, _ := newApiMemoryTestStrategy(t, func(request *http.Request) {})
	ledger := &strategy.responseBodyBudget
	if !ledger.tryReserve(300 * kib) {
		t.Fatal("the share has no room for the test's reads")
	}
	// a share of 256 KiB
	second := NewTransferMemoryBudget(512 * kib)
	strategy.SetResponseBodyBudget(second)
	check := func(what string, wantUsed ByteCount, wantCounted ByteCount) {
		t.Helper()
		share := ledger.Load().share
		if used, counted := share.UsedByteCount(), share.CountedByteCount(); used != wantUsed || counted != wantCounted {
			t.Errorf("%s: the share admits %d and counts %d, want %d and %d", what, used, counted, wantUsed, wantCounted)
		}
	}
	check("carried over", 256*kib, 44*kib)
	if ledger.tryReserve(1) {
		t.Error("the next owner's work has fresh room beside what was carried over")
	}
	strategy.ReleaseResponseBodyBudget(second)
	check("after the next owner left", 256*kib, 44*kib)
	third := NewTransferMemoryBudget(512 * kib)
	strategy.SetResponseBodyBudget(third)
	check("with an owner of the same size", 256*kib, 44*kib)
	if held := second.HeldByteCount(); held != 0 {
		t.Errorf("the ledger whose owner left holds %d", held)
	}
	ledger.release(100 * kib)
	check("after one of the reads", 200*kib, 0)
	if !ledger.tryReserve(56 * kib) {
		t.Error("the next owner's work has no room once none is carried")
	}
	check("beside the next owner's read", 256*kib, 0)
	// a share of 512 KiB
	fourth := NewTransferMemoryBudget(1024 * kib)
	strategy.SetResponseBodyBudget(fourth)
	check("with an owner of twice the size", 256*kib, 0)
	ledger.release(256 * kib)
	check("after them all", 0, 0)
}

// How many owners come and go in TestApiMemoryWhileTheOwnersComeAndGo.
const apiMemoryTestOwnerCount = 2000

// Work that starts, waits, grows and ends while the owners come and go leaves
// nothing behind in any ledger, slot or total, and none of it waits for good.
func TestApiMemoryWhileTheOwnersComeAndGo(t *testing.T) {
	const kib = 1024
	strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {})
	unownedByteCount := UnownedApiMemoryByteCount()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	ledger := &strategy.responseBodyBudget
	handshakeTurn := make(chan struct{}, 1)
	stop := make(chan struct{})
	var workCount atomic.Int64
	var workers sync.WaitGroup
	for i := range 40 {
		// half of them take places too, as many as the current share has
		target := smallAnswerTestTarget
		if i%2 == 0 {
			target = nil
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				requestCtx, end, err := strategy.beginApiRequest(ctx, target, 0)
				if err != nil {
					t.Error(err)
					return
				}
				release, _ := apiRequestMemoryFrom(requestCtx).acquireAttempt(requestCtx)
				releaseCopy, _ := apiRequestMemoryFrom(requestCtx).acquireAttempt(requestCtx)
				// an answer's read, which waits in line, and grows
				readByteCount, ok := ledger.reserveInOrder(ctx, ByteCount(1+rand.IntN(400*kib)))
				if !ok {
					t.Error("a read's wait ended without its room")
				}
				if growth := ByteCount(rand.IntN(200 * kib)); ledger.tryReserve(growth) {
					readByteCount += growth
				}
				releaseHandshake, err := ledger.reserveHandshake(ctx, ByteCount(rand.IntN(300*kib)), handshakeTurn)
				if err != nil {
					t.Error(err)
					return
				}
				releaseHandshake()
				ledger.release(readByteCount)
				releaseCopy()
				end()
				release()
				workCount.Add(1)
			}
		}()
	}
	ledgers := []*TransferMemoryBudget{first}
	shares := []*responseBodyLedgerShare{ledger.Load()}
	for i := range apiMemoryTestOwnerCount {
		// some work ends under each owner
		for workCount.Load() < int64(8*i) && ctx.Err() == nil {
			runtime.Gosched()
		}
		// larger and smaller than the one before, so some of it is carried
		next := NewTransferMemoryBudget(ByteCount(1+rand.IntN(1024)) * kib)
		if i%2 == 0 {
			strategy.ReleaseResponseBodyBudget(ledgers[i])
		}
		strategy.SetResponseBodyBudget(next)
		ledgers = append(ledgers, next)
		shares = append(shares, ledger.Load())
	}
	close(stop)
	workers.Wait()
	for i, ledger := range ledgers {
		if held := ledger.HeldByteCount(); held != 0 {
			t.Errorf("after the work ledger %d of %d holds %d", i, len(ledgers), held)
		}
	}
	if unowned := UnownedApiMemoryByteCount() - unownedByteCount; unowned != 0 {
		t.Errorf("after the work the process counts %d", unowned)
	}
	for i, share := range shares {
		if used := share.requestSlots.UsedByteCount(); used != 0 {
			t.Errorf("after the work %d slots of owner %d are taken", used, i)
		}
	}
	if used := ledger.answerPlaces.UsedByteCount(); used != 0 {
		t.Errorf("after the work %d places are taken", used)
	}
	if used := len(ledger.overflowTurn); used != 0 {
		t.Error("after the work the overflow turn is taken")
	}
	if ledger.countedByteCount != 0 || ledger.reservedByteCount != 0 || ledger.carriedByteCount != 0 {
		t.Errorf("after the work the totals are %d counted, %d reserved and %d carried", ledger.countedByteCount, ledger.reservedByteCount, ledger.carriedByteCount)
	}
}
