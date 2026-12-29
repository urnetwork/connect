package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A page goes on soon after somebody else has left in the middle of a download.
func TestAPageGoesOnAfterSomebodyElseHasLeft(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const pageByteCount = 32 * 1024
		f := newContendedProviderFixture(t, mib(64), nil, func(settings *ClientSettings, _ *LocalUserNatSettings) {
			settings.SendBufferSettings.LogicalDataLaneCount = 0
			settings.SendBufferSettings.MaxSequenceCount = 1
		})
		gone := f.addSource(contendedRouteDeliver)
		file := gone.open(40001, 8001, 1024*1024)
		synctest.Wait()
		gone.route.Store(contendedRouteDrop)
		file.start()
		synctest.Wait()
		if openCount, byteCount := f.holdings(gone); openCount != 1 || byteCount == 0 {
			t.Fatalf("premise: the download has %d connections and %d bytes under way", openCount, byteCount)
		}

		other := f.addSource(contendedRouteDeliver)
		page := other.open(40002, 8002, pageByteCount)
		page.start()
		time.Sleep(9 * time.Second)
		synctest.Wait()
		if released := f.released(); len(released) != 0 {
			t.Fatalf("the download ended too early: %v", released)
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if received := other.receivedByteCount(page); received != pageByteCount {
			t.Fatalf("the page got %d of %d bytes", received, pageByteCount)
		}
		if released := f.released(); !slices.Equal(released, []Id{gone.id}) {
			t.Fatalf("ended %v, want the download alone", released)
		}
	})
}

// A page goes on soon after several others have left in the middle of a download.
func TestAPageGoesOnAfterSeveralOthersHaveLeft(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const roomByteCount = 512 * 1024
		const pageByteCount = 32 * 1024
		const connectionCount = 3
		budget := NewTransferMemoryBudgetWithParent(roomByteCount, NewTransferMemoryBudget(2*roomByteCount))
		f := newContendedProviderFixture(t, roomByteCount, nil, func(settings *ClientSettings, natSettings *LocalUserNatSettings) {
			settings.SendBufferSettings.LogicalDataLaneCount = 0
			settings.SendBufferSettings.MaxSequenceCount = connectionCount
			settings.SendBufferSettings.ResendQueueBudget = budget
			settings.SendBufferSettings.ResendQueueRetainedByteAccounting = true
			natSettings.MemoryBudget = NewTransferMemoryBudget(mib(2))
		})
		f.budget = budget
		f.originPause = 10 * time.Millisecond

		first := []Id{}
		for i := range connectionCount {
			gone := f.addSource(contendedRouteDeliver)
			page := gone.open(uint16(40001+i), 8001+i, 1024)
			synctest.Wait()
			gone.route.Store(contendedRouteDrop)
			page.start()
			synctest.Wait()
			if openCount, _ := f.holdings(gone); openCount != 1 {
				t.Fatalf("premise: page %d has %d connections", i+1, openCount)
			}
			first = append(first, gone.id)
		}
		last := []*contendedSource{}
		for i := range 2 {
			gone := f.addSource(contendedRouteDrop)
			gone.open(uint16(40101+i), 8101+i, 16*1024*1024).start()
			last = append(last, gone)
		}
		other := f.addSource(contendedRouteDeliver)
		page := other.open(40201, 8201, pageByteCount)
		time.Sleep(12 * time.Second)
		synctest.Wait()
		for i, gone := range last {
			if openCount, byteCount := f.holdings(gone); openCount != 1 || byteCount < roomByteCount/8 {
				t.Fatalf("premise: file %d has %d connections and %d bytes under way", i+1, openCount, byteCount)
			}
		}
		if f.provider.tcpReturnMemory == nil || f.provider.tcpReturnMemory.Available() != 0 {
			t.Fatal("premise: nothing is under way before the page")
		}

		page.start()
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if received := other.receivedByteCount(page); received != pageByteCount {
			t.Fatalf("the page got %d of %d bytes", received, pageByteCount)
		}
		released := f.released()
		if slices.Contains(released, other.id) {
			t.Fatal("the page ended with the downloads")
		}
		for i, id := range first {
			if !slices.Contains(released, id) {
				t.Fatalf("page %d of somebody who left goes on", i+1)
			}
		}
	})
}

// Somebody is without a connection for a while in the middle of a download, and
// somebody else opens a page. The page comes, and the download goes on afterwards.
func TestADownloadGoesOnAfterAWhileWithoutAConnection(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const pageByteCount = 32 * 1024
		const fileByteCount = 256 * 1024
		f := newContendedProviderFixture(t, mib(64), nil, func(settings *ClientSettings, _ *LocalUserNatSettings) {
			settings.SendBufferSettings.LogicalDataLaneCount = 0
			settings.SendBufferSettings.MaxSequenceCount = 2
		})
		idle := f.addSource(contendedRouteDeliver)
		idlePage := idle.open(40001, 8001, pageByteCount)
		idlePage.start()
		traveller := f.addSource(contendedRouteDeliver)
		file := traveller.open(40002, 8002, fileByteCount)
		time.Sleep(time.Second)
		synctest.Wait()
		if received := idle.receivedByteCount(idlePage); received != pageByteCount {
			t.Fatalf("premise: the client that does nothing received %d of %d bytes", received, pageByteCount)
		}

		traveller.route.Store(contendedRouteDrop)
		file.start()
		time.Sleep(20 * time.Second)
		synctest.Wait()
		other := f.addSource(contendedRouteDeliver)
		page := other.open(40003, 8003, pageByteCount)
		page.start()
		time.Sleep(time.Second)
		synctest.Wait()
		if received := other.receivedByteCount(page); received != pageByteCount {
			t.Fatalf("the page got %d of %d bytes", received, pageByteCount)
		}
		traveller.route.Store(contendedRouteDeliver)
		time.Sleep(time.Minute)
		synctest.Wait()
		if received := traveller.receivedByteCount(file); received != fileByteCount || len(f.released()) != 0 {
			t.Fatalf("the download got %d of %d bytes, ended: %v", received, fileByteCount, f.released())
		}
	})
}
