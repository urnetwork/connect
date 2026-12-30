package connect

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The companion: a slow live client holds the budget while another client is
// refused, and acknowledges one item per quarter of the contended timeout. It
// is never released however long the contention lasts: any acknowledgement
// restarts its clock, including a chunk of a return group that is not done
// yet, which is all a client gets acknowledged when the budget sends its
// groups out one chunk per round trip.
func TestProviderReturnContendedSlowSourceThatAcknowledgesIsNotReleased(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const contendedTimeout = 10 * time.Second
		const stepCount = 16
		f := newContendedProviderFixture(t, kib(256), func(settings *RemoteUserNatProviderSettings) {
			settings.ReturnSendContendedAbandonTimeout = contendedTimeout
		})

		slow := f.addSource(contendedRouteDeliver)
		slowFlow := slow.open(40001, 8001, 4*1024*1024)
		synctest.Wait()
		slow.route.Store(contendedRouteHold)
		slowFlow.start()
		synctest.Wait()
		_, slowHeld := f.holdings(slow)
		if f.budget.Available() >= kib(24) || slowHeld < f.budget.TotalByteCount()-kib(24) {
			t.Fatalf("premise: the slow source holds %d of the %d budget, %d available",
				slowHeld, f.budget.TotalByteCount(), f.budget.Available())
		}

		b := f.addSource(contendedRouteDeliver)
		bFlow := b.open(40002, 8002, 4*1024*1024)
		synctest.Wait()
		b.route.Store(contendedRouteHold)
		bFlow.start()
		synctest.Wait()
		if f.laneItemCount(b) != 1 || f.capacityWaits(b) == 0 {
			t.Fatalf("premise: B's lane holds %d items and waited for capacity %d times, want one item and a wait",
				f.laneItemCount(b), f.capacityWaits(b))
		}

		refusals := f.client.SendRecoveryStats().ResendBudgetRefusalCount
		slowReceived := slow.receivedByteCount(slowFlow)
		for step := 1; step <= stepCount; step++ {
			time.Sleep(contendedTimeout / 4)
			// what was sent again in the meantime brings nothing new
			for before := slow.receivedByteCount(slowFlow); slow.receivedByteCount(slowFlow) == before; synctest.Wait() {
				if !slow.deliverOneHeld() {
					t.Fatalf("step %d: the slow source had nothing to acknowledge", step)
				}
			}
			b.deliverHeld()
			synctest.Wait()
			if released := f.released(); len(released) != 0 {
				t.Fatalf("step %d, %s of contention: a source that acknowledges every %s was released: %v",
					step, time.Duration(step)*contendedTimeout/4, contendedTimeout/4, released)
			}
		}
		if f.client.SendRecoveryStats().ResendBudgetRefusalCount < refusals+stepCount {
			t.Fatalf("B's lane was refused %d times in %d steps; the contention the row needs did not last",
				f.client.SendRecoveryStats().ResendBudgetRefusalCount-refusals, stepCount)
		}
		_, slowHeld = f.holdings(slow)
		if slow.receivedByteCount(slowFlow) <= slowReceived || slowHeld < f.budget.TotalByteCount()/2 {
			t.Fatalf("the slow source received %d more bytes and holds %d of the budget; it should progress slowly and keep holding it",
				slow.receivedByteCount(slowFlow)-slowReceived, slowHeld)
		}
	})
}

// The release below Transfer, with the client's contention state set
// directly: what counts as contention, and a silent source with no live
// generation. The source's one return was admitted and its producer returned,
// so nothing of it is parked and its gate was reclaimed; its acknowledgement
// has been silent three contended timeouts. Nothing contending, and only the
// silent source itself held by the budget, release nothing:
// ReturnSendAbandonTimeout governs then. A held destination that is not silent
// releases it at once, and the provider makes it a generation to retire.
func TestProviderReturnContendedReleaseNeedsALiveContender(t *testing.T) {
	runInSilentSourceBubble(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const contendedTimeout = 10 * time.Second
		provider, localUserNat, client := newProviderSourceLifecycleTestFixture(t, func(settings *RemoteUserNatProviderSettings) {
			settings.WriteTimeout = 0
			settings.ReturnSendRetryTimeout = time.Millisecond
			settings.ReturnSendAbandonTimeout = time.Hour
			settings.ReturnSendContendedAbandonTimeout = contendedTimeout
		})
		provider.returnSendNowForTest = silentSourceEvidenceNow
		provider.backendDegradedForTest = func() bool { return false }
		provider.hasActiveTransportForTest = func() bool { return true }
		var releaseLock sync.Mutex
		var releasedIds []Id
		released := func() []Id {
			releaseLock.Lock()
			defer releaseLock.Unlock()
			return append([]Id(nil), releasedIds...)
		}
		provider.afterUnreachableSourceReleaseForTest = func(sourceId Id) {
			releaseLock.Lock()
			defer releaseLock.Unlock()
			releasedIds = append(releasedIds, sourceId)
		}

		silentId := NewId()
		sequence := installAdmittingProviderReturnSequence(t, provider, client, silentId)
		nat := observeUnreachableSourceNat(t, localUserNat, silentId)
		admitted := startUnreachableProviderReturn(t, provider, silentId)
		synctest.Wait()
		provider.stateLock.Lock()
		evidence := provider.sourceAckEvidences[silentId]
		_, live := provider.sourceLifecycles[silentId]
		provider.stateLock.Unlock()
		if !closedProviderTestChannel(admitted) || live || evidence == nil || evidence.outstanding.Load() != 1 {
			t.Fatal("premise: the source's one return was admitted, its producer returned and its gate was reclaimed")
		}
		// it was written, and nothing came back
		sequence.unansweredTime.Store(int64(monotonicTimeOf(time.Now())))
		time.Sleep(3 * contendedTimeout)
		t.Cleanup(func() {
			client.resendBudgetBoundChanged(silentId, false)
		})

		// nothing contends, then only the silent source is held
		synctest.Wait()
		client.resendBudgetBoundChanged(silentId, true)
		synctest.Wait()
		if 0 < len(released()) || closedProviderTestChannel(nat.retired) {
			t.Fatal("a silent source was released while the budget held no one else")
		}

		liveId := NewId()
		client.resendBudgetBoundChanged(liveId, true)
		t.Cleanup(func() {
			client.resendBudgetBoundChanged(liveId, false)
		})
		synctest.Wait()
		if !closedProviderTestChannel(nat.retired) {
			t.Fatal("the budget refused a live client and the silent source's flows were not retired")
		}
		nat.finishFlow()
		synctest.Wait()
		if ids := released(); len(ids) != 1 || ids[0] != silentId {
			t.Fatalf("released %v, want the silent source", ids)
		}
		sourceLifecycle := provider.acquireSourceLifecycle(silentId)
		if sourceLifecycle == nil || sourceLifecycle.terminal {
			t.Fatal("the released source was not readmitted")
		}
		provider.releaseSourceLifecycle(silentId, sourceLifecycle)
	})
}
