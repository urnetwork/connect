package connect

// A control sync's retries run on its generation's one worker (the per-event
// goroutine inventory of 2026-12-18: an in-band client key publication that
// the platform never acknowledges started a worker for every retry, one each
// AckTimeout, for as long as the publication failed).

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// An in-band client key publication to a platform that takes every frame and
// acknowledges none: the control sequence ends at each AckTimeout, and the
// publication's control sync sends the key again. Each attempt starts at its
// usual time, the first at once and each retry an AckTimeout after the one
// before, and at each one the control sync holds one worker, its generation's,
// which makes the attempt. The census is taken by the attempt itself, as it
// starts (the send's lifecycle observer runs on the sending goroutine), and
// counts the goroutines the control sync started, by their creator.
func TestControlSyncRetryRunsOnTheGenerationWorker(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := closeWaitClientSettings()
		ackTimeout := settings.SendBufferSettings.AckTimeout
		start := time.Now()
		var stateLock sync.Mutex
		attemptTimes := []time.Duration{}
		attemptWorkerCounts := []int{}
		settings.SendBufferSettings.SendPackLifecycleObserver = func(observation SendPackLifecycleObservation) {
			if observation.Phase != SendPackLifecyclePhaseStarted ||
				observation.DestinationId != ControlId ||
				observation.MessageType != protocol.MessageType_TransferClientKey {
				return
			}
			workerCount := idleBubbleGoroutinesMatching(func(_ string, stack string) bool {
				return strings.Contains(stack, "\ncreated by github.com/urnetwork/connect.(*ControlSync).startWorker ")
			})
			stateLock.Lock()
			defer stateLock.Unlock()
			attemptTimes = append(attemptTimes, time.Since(start))
			attemptWorkerCounts = append(attemptWorkerCounts, workerCount)
		}
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		toControl := make(chan []byte)
		client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{toControl})
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case frameBytes := <-toControl:
					MessagePoolReturn(frameBytes)
				}
			}
		}()

		retryCount := 3
		time.Sleep(time.Duration(retryCount)*ackTimeout + time.Second)
		synctest.Wait()
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			if len(attemptTimes) != 1+retryCount {
				t.Fatalf("%d attempts at %v, want %d: the first and one each AckTimeout", len(attemptTimes), attemptTimes, 1+retryCount)
			}
			for attempt, attemptTime := range attemptTimes {
				if want := time.Duration(attempt) * ackTimeout; attemptTime != want {
					t.Errorf("attempt %d at %s, want %s", attempt, attemptTime, want)
				}
				if count := attemptWorkerCounts[attempt]; count != 1 {
					t.Errorf("attempt %d made with %d control sync workers, want its generation's one", attempt, count)
				}
			}
		}()

		cancel()
		client.Cancel()
		if err := client.CloseAndWait(context.Background()); err != nil {
			t.Error(err)
		}
	})
}
