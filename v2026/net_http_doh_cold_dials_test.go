package connect

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The two dials that a lookup starts together are of the two kinds, whichever
// kind the last dial was: one is a single connect with the dialer's own
// timeout, the other starts afresh at the end of each try. Dials that wait
// alone take turns, the single connect first.
func TestDohColdDialsOfALookupAreOfBothKinds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const dialTimeout = 30 * time.Second
		tries := []time.Duration{8 * time.Second, 8 * time.Second, 14 * time.Second}
		for earlierDialCount := range 3 {
			startTime := time.Now()
			var stateLock sync.Mutex
			connects := map[string][]time.Duration{}
			dial := dohRetriedDialContext(func() []time.Duration { return tries }, func(ctx context.Context, network string, address string) (net.Conn, error) {
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					connects[address] = append(connects[address], time.Since(startTime))
				}()
				dialCtx, dialCancel := context.WithTimeout(ctx, dialTimeout)
				defer dialCancel()
				<-dialCtx.Done()
				return nil, dialCtx.Err()
			})
			single := func() []time.Duration {
				return []time.Duration{time.Since(startTime)}
			}
			afresh := func() []time.Duration {
				now := time.Since(startTime)
				return []time.Duration{now, now + 8*time.Second, now + 16*time.Second}
			}
			want := map[string][]time.Duration{}
			for index := range earlierDialCount {
				address := fmt.Sprintf("alone-%d", index)
				want[address] = single()
				if index%2 == 1 {
					want[address] = afresh()
				}
				if _, err := dial(t.Context(), "tcp", address); err == nil {
					t.Fatal("a dial of a path that is away connected")
				}
			}
			// the last one alone was of the one kind or of the other
			first, second := "first", "second"
			if earlierDialCount%2 == 1 {
				first, second = second, first
			}
			want[first], want[second] = single(), afresh()
			var dials sync.WaitGroup
			for _, address := range []string{"first", "second"} {
				dials.Go(func() {
					_, _ = dial(t.Context(), "tcp", address)
				})
				synctest.Wait()
			}
			dials.Wait()
			if !maps.EqualFunc(connects, want, slices.Equal) {
				t.Errorf("after %d dials alone the connects started at %v, want %v", earlierDialCount, connects, want)
			}
		}
	})
}
