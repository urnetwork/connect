// The time of a tunnel dial's second attempt.
package connect

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The second attempt starts SecondConnectWait after the first attempt's first
// tcp packet, so a slow name lookup, whose answer both attempts share, sends no
// two connects at once. DialRaceTimeout still bounds it from the dial's start,
// alone when the setting is off, and an answered dial has no second attempt.
// The caller's observer sees every event.
func TestTunSecondConnectCountsFromTheFirstPacket(t *testing.T) {
	const second = time.Second
	const wait = 500 * time.Millisecond
	for _, test := range []struct {
		name       string
		secondWait time.Duration
		lookup     time.Duration
		connect    time.Duration
		attempts   []time.Duration
		connected  time.Duration
	}{
		{name: "fast lookup", secondWait: wait, connect: 5 * second, attempts: []time.Duration{0, wait}, connected: 5 * second},
		{name: "slow lookup", secondWait: wait, lookup: 1200 * time.Millisecond, connect: 5 * second, attempts: []time.Duration{0, 1700 * time.Millisecond}, connected: 6200 * time.Millisecond},
		{name: "lookup near the stagger", secondWait: wait, lookup: 1800 * time.Millisecond, connect: 5 * second, attempts: []time.Duration{0, 2 * second}, connected: 6800 * time.Millisecond},
		{name: "lookup past the stagger", secondWait: wait, lookup: 3 * second, connect: 5 * second, attempts: []time.Duration{0, 2 * second}, connected: 8 * second},
		{name: "answered in time", secondWait: wait, lookup: 1200 * time.Millisecond, connect: 300 * time.Millisecond, attempts: []time.Duration{0}, connected: 1500 * time.Millisecond},
		{name: "off", connect: 5 * second, attempts: []time.Duration{0, 2 * second}, connected: 5 * second},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stateLock sync.Mutex
				attempts := []time.Duration{}
				observedCount := 0
				start := time.Now()
				ctx := WithTunDialObserver(t.Context(), func(event TunDialEvent) {
					stateLock.Lock()
					defer stateLock.Unlock()
					observedCount += 1
				})
				conn, err := raceTunDialContext(ctx, t.Context(), "tcp", "site.example:443",
					2, 2*second, test.secondWait, 30*second,
					func(ctx context.Context, network string, address string) (net.Conn, error) {
						func() {
							stateLock.Lock()
							defer stateLock.Unlock()
							attempts = append(attempts, time.Since(start))
						}()
						if remaining := test.lookup - time.Since(start); 0 < remaining {
							time.Sleep(remaining)
						}
						tunDialObserver(ctx)(TunDialTcpStarted)
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(test.connect):
							return &trackedTunDialConn{}, nil
						}
					})
				connected := time.Since(start)
				synctest.Wait()
				if err != nil || conn == nil || connected != test.connected {
					t.Fatalf("the dial ended after %s with %v, want a connection after %s", connected, err, test.connected)
				}
				conn.Close()
				if !slices.Equal(attempts, test.attempts) {
					t.Fatalf("attempts started at %v, want %v", attempts, test.attempts)
				}
				if observedCount != len(test.attempts) {
					t.Fatalf("the caller's observer saw %d first packets of %d attempts", observedCount, len(test.attempts))
				}
			})
		})
	}
}
