package connect

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A client opens a page beside somebody else's download, and opens it again some
// minutes later. Then it comes at once.
func TestAPageComesWhenItIsOpenedAgainLater(t *testing.T) {
	for name, closed := range map[string]bool{"closed": true, "ended": false} {
		t.Run(name, func(t *testing.T) {
			testAPageComesWhenItIsOpenedAgainLater(t, closed)
		})
	}
}

func testAPageComesWhenItIsOpenedAgainLater(t *testing.T, closed bool) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const pageByteCount = 8 * 1024
		f, downloader, download := newPageBesideADownloadFixture(t)
		client := f.addSource(contendedRouteDeliver)
		page := client.open(40010, 8010, pageByteCount)
		page.start()
		downloader.goOnFor(5 * time.Second)
		if received := client.receivedByteCount(page); received != 0 {
			t.Fatalf("premise: the page received %d bytes beside the download", received)
		}
		if closed {
			client.send(contendedTcpPacket(page.path, tcpFlagRst, 1001, 0, false))
			synctest.Wait()
		} else {
			downloader.goOnFor(f.provider.settings.ReturnSendAbandonTimeout)
		}
		if ended := slices.Contains(f.released(), client.id); ended == closed {
			t.Fatalf("premise: the provider ended the page: %t, want %t", ended, !closed)
		}

		downloader.route.Store(contendedRouteDeliver)
		downloader.deliverHeld()
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if received := downloader.receivedByteCount(download); received != pageDownloadByteCount {
			t.Fatalf("premise: the download received %d of %d bytes", received, pageDownloadByteCount)
		}
		again := client.open(40011, 8011, pageByteCount)
		again.start()
		time.Sleep(time.Second)
		synctest.Wait()
		if received := client.receivedByteCount(again); received != pageByteCount {
			t.Fatalf("the page opened again received %d of %d bytes", received, pageByteCount)
		}
	})
}

// A client opens a page, and another one three minutes later, and a third. Each
// of them comes.
func TestPagesComeAfterAQuietTime(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const pageByteCount = 8 * 1024
		f := newContendedProviderFixture(t, kib(256), nil, func(settings *ClientSettings, _ *LocalUserNatSettings) {
			settings.SendBufferSettings.LogicalDataLaneCount = 0
		})
		// time passes in the bubble only when everything else has settled
		f.provider.afterReturnSendAttemptForTest = func(providerReturnSendResult) { time.Sleep(time.Second) }
		client := f.addSource(contendedRouteDeliver)
		for i := range 3 {
			page := client.open(uint16(40010+i), 8010+i, pageByteCount)
			page.start()
			time.Sleep(3 * time.Minute)
			synctest.Wait()
			if received := client.receivedByteCount(page); received != pageByteCount {
				t.Fatalf("page %d received %d of %d bytes", i+1, received, pageByteCount)
			}
		}
	})
}

// A client that has left is let go after ReturnSendAbandonTimeout, also when it
// never received anything, and nothing of it stays.
func TestAClientThatHasLeftBeforeItsPageIsLetGo(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		f, downloader, _ := newPageBesideADownloadFixture(t)
		client := f.addSource(contendedRouteDrop)
		for i := range 2 {
			client.open(uint16(40010+i), 8010+i, 8*1024).start()
		}
		bound := f.provider.settings.ReturnSendAbandonTimeout
		downloader.goOnFor(bound - 5*time.Second)
		if released := f.released(); 0 < len(released) {
			t.Fatalf("%d were let go before %s", len(released), bound)
		}
		downloader.goOnFor(10 * time.Second)
		if released := f.released(); !slices.Equal(released, []Id{client.id}) {
			t.Fatalf("%d were let go after %s, want the client that left alone", len(released), bound)
		}
		func() {
			f.provider.stateLock.Lock()
			defer f.provider.stateLock.Unlock()
			if f.provider.sourceLifecycles[client.id] != nil || 0 < len(f.provider.unreachableSourceReleases) {
				t.Fatal("the provider still keeps the client that left")
			}
		}()
		if count, held := f.holdings(client); count != 0 || held != 0 {
			t.Fatalf("the client that left still has %d connections and holds %d bytes", count, held)
		}
	})
}

// A client that is still there keeps its whole time.
func TestAClientKeepsItsWholeTime(t *testing.T) {
	start := time.Now()
	now := start
	evidence := &sourceAckEvidence{nowForTest: func() time.Time { return now }}
	waitsSinceNanos := evidence.nowNanos()
	silence := func(after time.Duration) time.Duration {
		now = start.Add(after)
		return evidence.silence(evidence.nowNanos(), waitsSinceNanos)
	}
	for _, step := range []struct {
		after time.Duration
		do    func()
		want  time.Duration
	}{
		{119 * time.Second, func() {}, 119 * time.Second},
		{119 * time.Second, func() { evidence.admitted(evidence.nowNanos()) }, 0},
		{120 * time.Second, func() { evidence.sendAckResult(0, errors.New("ended")) }, time.Second},
		{130 * time.Second, func() { evidence.admitted(evidence.nowNanos()) }, 0},
		{140 * time.Second, func() { evidence.sendAckResult(0, nil) }, 0},
		{200 * time.Second, func() {}, 60 * time.Second},
	} {
		now = start.Add(step.after)
		step.do()
		if got := silence(step.after); got != step.want {
			t.Fatalf("after %s the silence is %s, want %s", step.after, got, step.want)
		}
	}
}

const pageDownloadByteCount = 16 * 1024 * 1024

// A download is under way, and goes on while its source calls goOnFor.
func newPageBesideADownloadFixture(t *testing.T) (f *contendedProviderFixture, downloader *contendedSource, download *contendedFlow) {
	t.Helper()
	f = newContendedProviderFixture(t, kib(256), nil, func(settings *ClientSettings, _ *LocalUserNatSettings) {
		settings.SendBufferSettings.LogicalDataLaneCount = 0
		settings.SendBufferSettings.MaxSequenceCount = 1
	})
	downloader = f.addSource(contendedRouteHold)
	download = downloader.open(40001, 8001, pageDownloadByteCount)
	download.start()
	downloader.goOnFor(5 * time.Second)
	return f, downloader, download
}

// The source receives what its route holds every five seconds.
func (self *contendedSource) goOnFor(duration time.Duration) {
	self.fixture.t.Helper()
	for end := time.Now().Add(duration); time.Now().Before(end); {
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if self.deliverHeld() == 0 {
			self.fixture.t.Fatal("premise: nothing came for the source in five seconds")
		}
		synctest.Wait()
	}
}
