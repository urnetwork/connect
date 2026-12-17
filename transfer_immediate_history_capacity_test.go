package connect

// At ReceiveBufferSettings.ImmediateHistoryMaxCount a new head's immediate
// receipt history takes the place of one whose head has run no sequence for
// the receive IdleTimeout, even one that secured receipts under no contract
// expiry; a history whose head still runs a sequence, or that has not been
// idle that long, keeps its place, and the new head's Packs then wait for
// their order instead of passing a gap.

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestImmediateHistoryLimitEvictsHistoriesIdlePastTheReceiveIdleTimeout(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		settings := DefaultClientSettingsWithBufferSize(memoryBoundIosImmediateWindowSequenceBufferSize)
		settings.ReceiveBufferSettings.ImmediateHistoryMaxCount = 2
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.Log = NewNoopLogger()
		idleTimeout := settings.ReceiveBufferSettings.IdleTimeout
		fixture := newMemoryBoundIosImmediateFixture(t, settings)
		historyPeers := func() map[Id]bool {
			buffer := fixture.client.receiveBuffer
			buffer.mutex.Lock()
			defer buffer.mutex.Unlock()
			peers := map[Id]bool{}
			for headKey := range buffer.immediateHistories {
				peers[headKey.Source.SourceId] = true
			}
			return peers
		}

		first, second, refused := NewId(), NewId(), NewId()
		fixture.offerImmediate([]Id{first, second, refused}, 1)
		if peers := historyPeers(); len(peers) != 2 || !peers[first] || !peers[second] {
			t.Fatalf("histories of %v at a limit of 2, want the first two peers' while their sequences run", peers)
		}

		// the sequences retire at their idle timeout and their histories start
		// their idle time
		time.Sleep(idleTimeout + time.Second)
		synctest.Wait()
		var exitTime time.Time
		func() {
			buffer := fixture.client.receiveBuffer
			buffer.mutex.Lock()
			defer buffer.mutex.Unlock()
			for headKey, history := range buffer.immediateHistories {
				if _, live := buffer.headReceiveSequenceIds[headKey]; live || history.sequenceExitTime.IsZero() {
					t.Fatalf("the history of %s has a live sequence or no exit time after its idle timeout", headKey.Source.SourceId)
				}
				if exitTime.Before(history.sequenceExitTime) {
					exitTime = history.sequenceExitTime
				}
			}
		}()

		time.Sleep(time.Until(exitTime.Add(idleTimeout - time.Second)))
		early := NewId()
		fixture.offerImmediate([]Id{early}, 1)
		if peers := historyPeers(); len(peers) != 2 || !peers[first] || !peers[second] || peers[early] {
			t.Fatalf("histories of %v, want the first two kept until their heads have been idle for the receive idle timeout", peers)
		}

		time.Sleep(2 * time.Second)
		late := NewId()
		fixture.offerImmediate([]Id{late}, 1)
		if peers := historyPeers(); len(peers) != 1 || !peers[late] {
			t.Fatalf("histories of %v, want the idle histories evicted for the new head's", peers)
		}
	})
}
