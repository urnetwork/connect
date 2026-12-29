package connect

import (
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A leaves for good while B still waits. B, which is there, keeps its
// connections.
//
// Here A holds all the room, B waits, and A answers one last time before it
// leaves for good. B has then been without an answer for longer than A.
//
// Before the fix the wait at the provider counted as B's silence, so B reached the
// bound first: the provider released B, which was there, for A, which was gone.
func TestProviderReleasesADepartedSourceWhileAnotherHasNothingInFlight(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		f, a, b, bFlow := newStarvedSourceFixture(t)
		time.Sleep(starvedContendedTimeout + 3*time.Second)
		synctest.Wait()
		if released := f.released(); !slices.Equal(released, []Id{a.id}) {
			t.Fatalf("released A, which left: %t; released B, which waits: %t; B received %d bytes",
				slices.Contains(released, a.id), slices.Contains(released, b.id), b.receivedByteCount(bFlow))
		}
		if _, held := f.holdings(a); held != 0 {
			t.Fatalf("the source that left still holds %d bytes", held)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if received := b.receivedByteCount(bFlow); received != starvedDownloadByteCount {
			t.Fatalf("B received %d of %d bytes", received, starvedDownloadByteCount)
		}
	})
}

// The same, and a third client asks for something later. B, which had been
// released before the fix, keeps its connections, and both get everything.
func TestProviderKeepsASourceThatHasNothingInFlight(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		f, _, b, bFlow := newStarvedSourceFixture(t)
		time.Sleep(2 * starvedContendedTimeout)
		c := f.addSource(contendedRouteDeliver)
		cFlow := c.open(40003, 8003, starvedDownloadByteCount)
		synctest.Wait()
		cFlow.start()
		time.Sleep(8 * time.Second)
		synctest.Wait()
		if slices.Contains(f.released(), b.id) {
			t.Fatal("a source was released to which nothing had been written")
		}
		for _, received := range []int{b.receivedByteCount(bFlow), c.receivedByteCount(cFlow)} {
			if received != starvedDownloadByteCount {
				t.Fatalf("B and C received %d and %d bytes, want %d each",
					b.receivedByteCount(bFlow), c.receivedByteCount(cFlow), starvedDownloadByteCount)
			}
		}
	})
}

const starvedContendedTimeout = 10 * time.Second
const starvedDownloadByteCount = 128 * 1024

// Up to the moment A is gone.
func newStarvedSourceFixture(t *testing.T) (f *contendedProviderFixture, a *contendedSource, b *contendedSource, bFlow *contendedFlow) {
	t.Helper()
	assertMessagePoolOwnership(t)
	f = newContendedProviderFixture(t, kib(256), func(settings *RemoteUserNatProviderSettings) {
		settings.ReturnSendContendedAbandonTimeout = starvedContendedTimeout
	}, func(settings *ClientSettings, _ *LocalUserNatSettings) {
		settings.SendBufferSettings.ResendQueueRetainedByteAccounting = true
	})
	a = f.addSource(contendedRouteDeliver)
	flows := []*contendedFlow{}
	for i := range 4 {
		flows = append(flows, a.open(uint16(41001+i), 8101+i, 4*1024*1024))
	}
	synctest.Wait()
	a.route.Store(contendedRouteHold)
	for _, flow := range flows {
		flow.start()
	}
	synctest.Wait()
	// others are ahead of B when A answers for the last time
	f.budget.TryReserve(f.budget.Available())
	for range 16 {
		f.budget.tryReserveOrQueue(kib(4))
	}

	b = f.addSource(contendedRouteDeliver)
	bFlow = b.open(40002, 8002, starvedDownloadByteCount)
	synctest.Wait()
	outstanding := func() bool {
		f.provider.stateLock.Lock()
		defer f.provider.stateLock.Unlock()
		evidence := f.provider.sourceAckEvidences[b.id]
		return evidence != nil && 0 < evidence.outstanding.Load()
	}
	// B's sequence begins only when it has the first packet, so that one is always
	// taken in. The other way round it would still wait outside.
	inside := make(chan struct{})
	begin := sync.OnceFunc(func() { close(inside) })
	t.Cleanup(begin)
	f.client.sendBuffer.beforeRunSendSequenceForTest = func(id sendSequenceId) {
		if id.Destination == b.id {
			<-inside
		}
	}
	bFlow.start()
	waitInBubble(t, "B's first packet is not taken in", outstanding)
	begin()
	time.Sleep(time.Second)
	synctest.Wait()
	starved := func() bool {
		return outstanding() && f.laneItemCount(b) == 0 && b.receivedByteCount(bFlow) == 0
	}
	if !starved() {
		t.Fatalf("premise: B has %d messages in flight and received %d bytes, want returns that only wait", f.laneItemCount(b), b.receivedByteCount(bFlow))
	}
	time.Sleep(time.Second)
	if !a.deliverOneHeld() {
		t.Fatal("premise: nothing is on its way to A")
	}
	synctest.Wait()
	if !starved() {
		t.Fatalf("premise: B has %d messages in flight and received %d bytes after A's last answer", f.laneItemCount(b), b.receivedByteCount(bFlow))
	}
	a.route.Store(contendedRouteDrop)
	waitInBubble(t, "nothing more is written to A", func() bool {
		return 0 < f.client.sendBuffer.unansweredDurations()[a.id]
	})
	return
}

// Lets the bubble's time pass until reached, for at most half a minute.
func waitInBubble(t *testing.T, otherwise string, reached func() bool) {
	t.Helper()
	for range 3000 {
		synctest.Wait()
		if reached() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("premise: %s", otherwise)
}
