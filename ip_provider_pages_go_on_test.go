package connect

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Pages go on after somebody has left, however long the provider has served
// clients.
func TestPagesGoOnHoweverLongAProviderHasServed(t *testing.T) {
	const recordCount = 2
	const earlierCount = 64
	for _, served := range []string{"before the page is sent", "after the page is sent"} {
		t.Run(served, func(t *testing.T) {
			runInSilentSourceBubble(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				const contendedTimeout = 10 * time.Second
				provider, localUserNat, client := newProviderSourceLifecycleTestFixture(t, func(settings *RemoteUserNatProviderSettings) {
					settings.WriteTimeout = 0
					settings.MaxSourceCount = recordCount
					settings.ReturnSendRetryTimeout = time.Millisecond
					settings.ReturnSendAbandonTimeout = time.Hour
					settings.ReturnSendContendedAbandonTimeout = contendedTimeout
				})
				provider.returnSendNowForTest = silentSourceEvidenceNow
				provider.backendDegradedForTest = func() bool { return false }
				provider.hasActiveTransportForTest = func() bool { return true }
				var releaseLock sync.Mutex
				var releasedIds []Id
				provider.afterUnreachableSourceReleaseForTest = func(sourceId Id) {
					releaseLock.Lock()
					defer releaseLock.Unlock()
					releasedIds = append(releasedIds, sourceId)
				}
				serve := func() {
					for range earlierCount {
						otherId := NewId()
						sourceLifecycle := provider.acquireSourceLifecycle(otherId)
						if sourceLifecycle == nil {
							t.Fatal("premise: a client was not served")
						}
						provider.releaseSourceLifecycle(otherId, sourceLifecycle)
					}
				}

				clientId := NewId()
				sequence := installAdmittingProviderReturnSequence(t, provider, client, clientId)
				nat := observeUnreachableSourceNat(t, localUserNat, clientId)
				opening := provider.acquireSourceLifecycle(clientId)
				if served == "before the page is sent" {
					serve()
				}
				admitted := startUnreachableProviderReturn(t, provider, clientId)
				synctest.Wait()
				provider.releaseSourceLifecycle(clientId, opening)
				if !closedProviderTestChannel(admitted) {
					t.Fatal("premise: the page was not sent")
				}
				if served == "after the page is sent" {
					serve()
				}
				provider.stateLock.Lock()
				keptCount := len(provider.sourceAckEvidences)
				provider.stateLock.Unlock()
				if recordCount < keptCount {
					t.Fatalf("%d records are kept, want at most %d", keptCount, recordCount)
				}

				// it was written, and nothing came back; another client waits
				sequence.unansweredTime.Store(int64(monotonicTimeOf(time.Now())))
				waitingId := NewId()
				client.resendBudgetBoundChanged(waitingId, true)
				t.Cleanup(func() {
					client.resendBudgetBoundChanged(waitingId, false)
				})
				time.Sleep(contendedTimeout - time.Second)
				synctest.Wait()
				if closedProviderTestChannel(nat.retired) {
					t.Fatal("the page ended too early")
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if !closedProviderTestChannel(nat.retired) {
					t.Fatal("the other client still waits")
				}
				nat.finishFlow()
				synctest.Wait()
				releaseLock.Lock()
				defer releaseLock.Unlock()
				if len(releasedIds) != 1 || releasedIds[0] != clientId {
					t.Fatalf("ended the pages of %v, want one client", releasedIds)
				}
			})
		})
	}
}
