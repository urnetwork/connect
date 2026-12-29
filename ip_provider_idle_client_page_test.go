package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// A client has loaded two pages and does nothing now. Others open pages one after
// the other, and each page comes at once.
func TestPagesComeAtOnceBesideAClientThatDoesNothing(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const pageByteCount = 32 * 1024
		f := newContendedProviderFixture(t, kib(256), nil, func(settings *ClientSettings, _ *LocalUserNatSettings) {
			settings.SendBufferSettings.LogicalDataLaneCount = 1
			settings.SendBufferSettings.MaxSequenceCount = 2
		})
		idle := f.addSource(contendedRouteDeliver)
		for i := range 2 {
			page := idle.open(uint16(40001+i), 8001+i, pageByteCount)
			page.start()
			time.Sleep(time.Second)
			synctest.Wait()
			if received := idle.receivedByteCount(page); received != pageByteCount {
				t.Fatalf("premise: the client received %d of %d bytes", received, pageByteCount)
			}
		}
		if openCount, _ := f.holdings(idle); openCount != 2 {
			t.Fatalf("premise: the idle client has %d connections, want 2", openCount)
		}

		for i := range 2 {
			source := f.addSource(contendedRouteDeliver)
			page := source.open(40010, 8010+i, pageByteCount/4)
			page.start()
			time.Sleep(time.Second)
			synctest.Wait()
			if received := source.receivedByteCount(page); received != pageByteCount/4 {
				t.Fatalf("page %d received %d of %d bytes", i+1, received, pageByteCount/4)
			}
			// it goes on loading, so its connection stays
			source.route.Store(contendedRouteDrop)
			next := source.open(40011, 8020+i, pageByteCount/4)
			next.start()
			synctest.Wait()
		}
	})
}
