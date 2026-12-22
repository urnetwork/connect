// Whose ledger counts a strategy's API work in flight as its ledger's owner
// leaves (net_http_api_ledger_handover.go).
package connect

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A request in flight as its ledger's owner leaves goes on to its answer, and
// what it holds leaves that ledger at once: it is the process's until the
// strategy's next owner takes it over, and the next owner's until the request
// ends. The same when the next owner comes before the first leaves.
//
// Root cause: each claim of a request kept the ledger it was made in. A
// request on a dark route held its 64 KiB, and its connection's handshake's 176
// KiB, in a closed device's ledger until its timeout, and the device opened
// after it counted nothing of them.
func TestApiRequestInFlightLeavesALedgerWhoseOwnerLeft(t *testing.T) {
	for _, nextFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			route := newApiMemoryTestRoute()
			strategy, first := newApiMemoryTestStrategy(t, route.answer)
			byteCount := strategy.settings.ApiRequestMemoryByteCount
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
			if used := strategy.responseBodyBudget.Load().requestSlots.UsedByteCount(); used != 0 {
				t.Errorf("after the request %d slots are taken", used)
			}
		})
	}
}

// Every kind of claim follows the strategy's ledger: a request with its copy
// and its slot, a discovery, an exit's setup that ends with a request in
// flight, a connection's handshake, an answer mid read, and small work counted
// beside them (CountApiMemory). Each gives back in the ledger it moved to
// exactly what it holds. A reservation the next ledger has no room for is
// counted there, so nothing waits and nothing goes uncounted.
func TestApiClaimsFollowTheStrategysLedger(t *testing.T) {
	const kib = 1024
	for _, c := range []struct {
		name string
		// starts the work, returns what it holds and its end
		start func(t *testing.T, strategy *ClientStrategy) (heldByteCount ByteCount, end func())
	}{
		{name: "request with a copy", start: func(t *testing.T, strategy *ClientStrategy) (ByteCount, func()) {
			ctx, endRequest, err := strategy.beginApiRequest(t.Context())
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
			_, endRequest, err := strategy.beginApiRequest(ctx)
			if err != nil {
				t.Fatal(err)
			}
			end()
			return strategy.settings.ApiRequestMemoryByteCount, endRequest
		}},
		{name: "handshake", start: func(t *testing.T, strategy *ClientStrategy) (ByteCount, func()) {
			byteCount := strategy.settings.ApiTlsHandshakeMemoryByteCount
			release, err := strategy.responseBodyBudget.Load().reserveHandshake(t.Context(), byteCount, make(chan struct{}, 1))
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
					"first ledger":    first.HeldByteCount(),
					"next ledger":     second.HeldByteCount(),
					"process":         UnownedApiMemoryByteCount() - unownedByteCount,
					"request slots":   strategy.responseBodyBudget.Load().requestSlots.UsedByteCount(),
					"claims recorded": ByteCount(len(strategy.responseBodyBudget.Load().claims)),
				} {
					if held != 0 {
						t.Errorf("%s: after the work the %s holds %d", c.name, name, held)
					}
				}
			})
		}
	}
}

// What waits in a ledger whose owner left waits on in the next one, behind
// the requests in flight that moved there with their slots: a request for its
// slot and an answer for its room. Between owners nothing waits.
func TestApiWaitsGoOnInTheNextLedger(t *testing.T) {
	const kib = 1024
	synctest.Test(t, func(t *testing.T) {
		route := newApiMemoryTestRoute()
		strategy, first := newApiMemoryTestStrategy(t, route.answer)
		slotCount := strategy.settings.apiRequestMaxCount(first.TotalByteCount())
		requestCount := slotCount + 3
		done := make(chan error, requestCount)
		for range requestCount {
			go func() {
				_, err := HttpGetWithStrategyRaw(t.Context(), strategy, "https://api.example/synthetic", "")
				done <- err
			}()
		}
		synctest.Wait()
		if got := route.reachedCount(); got != slotCount {
			t.Fatalf("%d requests reached the platform, want the limit's %d", got, slotCount)
		}
		// a smaller next ledger: its limit is taken by those in flight
		second := NewTransferMemoryBudget(512 * kib)
		strategy.SetResponseBodyBudget(second)
		synctest.Wait()
		if got := route.reachedCount(); got != slotCount {
			t.Errorf("as the next owner came %d requests reached the platform, want the %d in flight still", got, slotCount)
		}
		if held := first.HeldByteCount(); held != 0 {
			t.Errorf("LEFT_LEDGER_HELD: the ledger whose owner left holds %d", held)
		}
		strategy.ReleaseResponseBodyBudget(second)
		synctest.Wait()
		if got := route.reachedCount(); got != requestCount {
			t.Errorf("between owners %d requests reached the platform, want all %d", got, requestCount)
		}
		route.open()
		for range requestCount {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	})
	synctest.Test(t, func(t *testing.T) {
		strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {})
		share := strategy.responseBodyBudget.Load().share
		holder := strategy.responseBodyBudget.Load().newClaim()
		if !holder.tryReserve(share.TotalByteCount()) {
			t.Fatal("the share has no room for the test's read")
		}
		waiter := strategy.responseBodyBudget.Load().newClaim()
		reserved := make(chan bool, 1)
		go func() {
			reserved <- waiter.reserveInOrder(t.Context(), 100*kib)
		}()
		synctest.Wait()
		second := NewTransferMemoryBudget(1024 * kib)
		strategy.SetResponseBodyBudget(second)
		synctest.Wait()
		if len(reserved) != 0 {
			t.Error("the answer passed the read that moved to the next ledger ahead of it")
		}
		holder.releaseReserved()
		if !<-reserved {
			t.Error("the answer's wait did not go on in the next ledger")
		}
		if held := first.HeldByteCount(); held != 0 || second.HeldByteCount() != 100*kib {
			t.Errorf("the ledger whose owner left holds %d and the next %d, want 0 and %d", held, second.HeldByteCount(), 100*kib)
		}
		// a wait that ends with its request holds nothing
		ctx, cancel := context.WithCancel(t.Context())
		late := strategy.responseBodyBudget.Load().newClaim()
		go func() {
			reserved <- late.reserveInOrder(ctx, 512*kib)
		}()
		synctest.Wait()
		cancel()
		if <-reserved {
			t.Error("a wait whose request ended took its room")
		}
		waiter.releaseReserved()
		if held := second.HeldByteCount(); held != 0 {
			t.Errorf("after the answers the next ledger holds %d", held)
		}
	})
}

// Work that starts, grows and ends while the owners come and go leaves
// nothing behind in any ledger.
func TestApiClaimsWhileTheOwnersComeAndGo(t *testing.T) {
	const kib = 1024
	strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {})
	unownedByteCount := UnownedApiMemoryByteCount()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stop := make(chan struct{})
	var workers sync.WaitGroup
	for range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				requestCtx, end, err := strategy.beginApiRequest(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				release, _ := apiRequestMemoryFrom(requestCtx).acquireAttempt(requestCtx)
				releaseCopy, _ := apiRequestMemoryFrom(requestCtx).acquireAttempt(requestCtx)
				claim := strategy.responseBodyBudget.Load().newClaim()
				if !claim.reserveInOrder(ctx, ByteCount(1+rand.IntN(200*kib))) {
					t.Error("a read's wait ended without its room")
				}
				claim.tryReserve(ByteCount(rand.IntN(200 * kib)))
				claim.releaseReserved()
				releaseCopy()
				end()
				release()
			}
		}()
	}
	ledgers := []*TransferMemoryBudget{first}
	for i := range 2000 {
		next := NewTransferMemoryBudget(1024 * kib)
		if i%2 == 0 {
			strategy.ReleaseResponseBodyBudget(ledgers[i])
		}
		strategy.SetResponseBodyBudget(next)
		ledgers = append(ledgers, next)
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
	if used := strategy.responseBodyBudget.Load().requestSlots.UsedByteCount(); used != 0 {
		t.Errorf("after the work %d slots are taken", used)
	}
}
