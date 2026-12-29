package connect

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Makes one h1 dial as the transport does: with memory as its attempt needs it, and when
// there was no room for that, once more with its memory first. handshake is the
// attempt's from its tcp connection on. Returns whether the dial was made twice.
func dialLateForTest(t *testing.T, transport *PlatformTransport, dialer *clientDialer, handshake func()) (again bool) {
	t.Helper()
	attempt := func(memory *dialAttemptMemory) *evalResult {
		defer memory.endDial()
		return memory.eval(t.Context(), dialer, func(ctx context.Context, dialer *clientDialer) *evalResult {
			if err := startDialHandshake(ctx); err != nil {
				return &evalResult{err: err}
			}
			handshake()
			return &evalResult{}
		})
	}
	memory := transport.lateDialAttemptMemory(TransportModeH1)
	result := attempt(memory)
	if !memory.isRefused() {
		if result.err != nil {
			t.Errorf("the dial fails: %s", result.err)
		}
		return false
	}
	if !errors.Is(result.err, errDialMemoryBudget) {
		t.Errorf("a dial without memory ends with %v", result.err)
	}
	memory, wait := transport.waitDialAttemptMemory(t.Context(), TransportModeH1)
	if wait != dialWaitElapsed {
		t.Errorf("the wait for memory ends with %v", wait)
		return true
	}
	if result := attempt(memory); result == nil || result.err != nil {
		t.Errorf("the dial that has its memory fails: %+v", result)
	}
	return true
}

// The h1 dials never hold more than the ledger has, whether their attempts take their
// memory before they start or at the tls handshake. Over the memory backstop's line they
// make one handshake at a time.
func TestH1HandshakesStayInTheDialLedger(t *testing.T) {
	for _, atHandshake := range []bool{false, true} {
		for _, over := range []bool{false, true} {
			for range 100 {
				synctest.Test(t, func(t *testing.T) {
					settings := &PlatformTransportSettings{DialMemoryBudget: NewTransferMemoryBudget(mib(1)), H1DialMemoryByteCount: kib(400)}
					want := int64(2)
					if over {
						backstopSettings := DefaultMemoryBackstopSettings()
						backstopSettings.LineByteCount = 1
						backstopSettings.Measure = func() ByteCount { return mib(100) }
						settings.MemoryBackstop = NewMemoryBackstop(backstopSettings)
						want = 1
					}
					transport := &PlatformTransport{settings: settings}
					dialer := &clientDialer{takesMemoryAtHandshake: atHandshake}
					var handshakeCount, mostHandshakeCount atomic.Int64
					var dials sync.WaitGroup
					for range 6 {
						dials.Go(func() {
							dialLateForTest(t, transport, dialer, func() {
								count := handshakeCount.Add(1)
								for most := mostHandshakeCount.Load(); most < count && !mostHandshakeCount.CompareAndSwap(most, count); {
									most = mostHandshakeCount.Load()
								}
								time.Sleep(time.Second)
								handshakeCount.Add(-1)
							})
						})
					}
					dials.Wait()
					if count := mostHandshakeCount.Load(); count != want {
						t.Fatalf("%d handshakes at once, want %d", count, want)
					}
					if byteCount := settings.DialMemoryBudget.UsedByteCount(); byteCount != 0 {
						t.Fatalf("the ledger holds %d after the dials", byteCount)
					}
				})
			}
		}
	}
}
