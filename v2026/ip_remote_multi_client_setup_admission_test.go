package connect

// A window's exit setups wait their turn for memory before their deadline
// starts.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

var errSetupAdmissionTestDone = errors.New("setup done")

// Sets up as the API generator does, its memory admitted against the API
// share's setup room (beginClientSetup), and holds each admitted setup for
// setupTime, as a slow link's dial and registrations do.
type setupAdmissionTestGenerator struct {
	*ApiMultiClientGenerator
	setupTime time.Duration

	stateLock    sync.Mutex
	running      int
	runningMax   int
	admittedTime []time.Duration
	start        time.Time
}

func (self *setupAdmissionTestGenerator) NewClientContext(
	_ context.Context,
	callCtx context.Context,
	_ *MultiClientGeneratorClientArgs,
	_ *ClientSettings,
) (*Client, error) {
	_, end, err := self.beginClientSetup(callCtx)
	if err != nil {
		return nil, err
	}
	defer end()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.running += 1
		self.runningMax = max(self.runningMax, self.running)
		self.admittedTime = append(self.admittedTime, time.Since(self.start))
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.running -= 1
	}()
	select {
	case <-time.After(self.setupTime):
		return nil, errSetupAdmissionTestDone
	case <-callCtx.Done():
		return nil, context.Cause(callCtx)
	}
}

// On the iOS 32-MiB profile the API share, 512 KiB of the 1-MiB connect
// ledger, admits one 320-KiB exit setup at a time. Six setups start at once,
// as a window's expansion starts them, and each admitted setup takes 8 s: all
// six finish, one at a time, the sixth 48 s after the start, and none fails
// on its 30-s setup deadline, which starts once the setup is admitted. A
// setup still waiting its turn ends when its client's context ends, holding
// nothing. Before, the deadline started before the setup waited its turn, so
// the fourth, fifth and sixth failed on their deadlines at 30 s, two of them
// without ever being admitted.
func TestMultiClientExitSetupDeadlineStartsOnceAdmitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const setupCount = 6
		const setupTime = 8 * time.Second
		const setupTimeout = 30 * time.Second
		strategy := &ClientStrategy{settings: DefaultClientStrategySettings()}
		// the iOS packet tunnel's connect ledger at its 32-MiB target
		strategy.SetResponseBodyBudget(NewTransferMemoryBudget(1024 * 1024))
		share := strategy.responseBodyBudget.Load()
		generatorSettings := DefaultApiMultiClientGeneratorSettings()
		if room, setup := share.setupRoom.TotalByteCount(), generatorSettings.ExitSetupMemoryByteCount; room/setup != 1 {
			t.Fatalf("the setup room of %d bytes holds %d setups of %d, want 1", room, room/setup, setup)
		}
		generator := &setupAdmissionTestGenerator{
			ApiMultiClientGenerator: &ApiMultiClientGenerator{clientStrategy: strategy, settings: generatorSettings},
			setupTime:               setupTime,
			start:                   time.Now(),
		}

		type result struct {
			err     error
			elapsed time.Duration
		}
		results := make(chan result, setupCount)
		for range setupCount {
			go func() {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				_, err := newMultiClientChannelClient(ctx, cancel, &MultiClientGeneratorClientArgs{}, generator, DefaultClientSettings(), setupTimeout)
				results <- result{err: err, elapsed: time.Since(generator.start)}
			}()
		}
		synctest.Wait()

		// a setup whose client's context ends while it waits its turn
		waitingCtx, waitingCancel := context.WithCancel(t.Context())
		waitingDone := make(chan error, 1)
		go func() {
			_, err := newMultiClientChannelClient(waitingCtx, waitingCancel, &MultiClientGeneratorClientArgs{}, generator, DefaultClientSettings(), setupTimeout)
			waitingDone <- err
		}()
		synctest.Wait()
		waitingCancel()
		synctest.Wait()
		select {
		case err := <-waitingDone:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("a waiting setup whose context ended returned %v, want its context's end", err)
			}
		default:
			t.Error("a waiting setup whose context ended still waits")
		}

		last := time.Duration(0)
		for range setupCount {
			r := <-results
			var setupErr *multiClientSetupError
			if errors.As(r.err, &setupErr) {
				t.Fatalf("EXIT_SETUP_FAILED_ON_ITS_DEADLINE_IN_LINE: a setup failed on its setup deadline at %s, admitted at %v: %v", r.elapsed, generator.admittedTime, r.err)
			}
			if !errors.Is(r.err, errSetupAdmissionTestDone) {
				t.Fatalf("a setup ended at %s with %v, want it done", r.elapsed, r.err)
			}
			last = max(last, r.elapsed)
		}
		if last != setupCount*setupTime {
			t.Fatalf("the sixth setup finished at %s, want %s", last, setupCount*setupTime)
		}
		if generator.runningMax != 1 {
			t.Fatalf("%d setups ran at once, want 1", generator.runningMax)
		}
		if used := share.setupRoom.UsedByteCount(); used != 0 {
			t.Fatalf("the setup room holds %d bytes after the setups, want 0", used)
		}
	})
}
