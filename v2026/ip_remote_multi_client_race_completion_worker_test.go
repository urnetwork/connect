package connect

// A flow racing exits completes its race when the response window ends, or
// at once when enough candidates answered (completeEarly). Each race was
// completed by a timer of its own, whose fire started a goroutine, so every
// raced flow started one. One loop decides every race on one timer instead
// (runRaceCompletions), and the removal receive worker delivers the replies a
// decision releases.

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A flow racing one candidate, whose reply the race buffered, so that the
// completion binds the flow to it and delivers the reply.
func startAnsweredRaceCompletionTestRace(parent *RemoteUserNatMultiClient, sourcePort int) (
	update *multiClientChannelUpdate,
	race *multiClientChannelUpdateRace,
	winner *multiClientChannel,
) {
	update, race = startRaceCompletionTestRace(parent.ctx, parent, sourcePort)
	winner = stallTestChannel()
	winner.ctx = parent.ctx
	update.stateLock.Lock()
	defer update.stateLock.Unlock()
	clear(race.clientStates)
	race.clientStates[winner] = &multiClientChannelRaceClientState{
		sendTime:    time.Now(),
		receiveTime: time.Now().Add(time.Millisecond),
		packets: []*receivePacket{{
			IpPath: update.ipPath, Packet: MessagePoolGet(64), Pooled: true, generation: update,
		}},
	}
	return update, race, winner
}

// Eight answered races, half completed early and half at the end of the
// window, with every completion held where it binds the flow to its winner:
// the completions start no goroutine, and every race still commits its
// candidate. Before, each completion held a goroutine of its own.
func TestRaceCompletionStartsNoGoroutine(t *testing.T) {
	// Keep the process-owned pool sampler outside the fake-time bubble.
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		parent := newRaceCustodyTestParent(t.Context(), nil)
		defer parent.Close()
		window := parent.settings.MultiRaceSetOnResponseTimeout

		release := make(chan struct{})
		var bindCount atomic.Int32
		parent.beforeServiceRefreshBindForTest = func(*multiClientChannelUpdate, *multiClientChannel) {
			bindCount.Add(1)
			<-release
		}

		raceCount := 8
		updates := []*multiClientChannelUpdate{}
		races := []*multiClientChannelUpdateRace{}
		winners := []*multiClientChannel{}
		for i := range raceCount {
			update, race, winner := startAnsweredRaceCompletionTestRace(parent, 40000+i)
			updates = append(updates, update)
			races = append(races, race)
			winners = append(winners, winner)
		}
		for i := range raceCount {
			parent.scheduleCompleteRace(updates[i].ipPath, races[i])
		}
		synctest.Wait()
		goroutineCount := func() int {
			return idleBubbleGoroutinesMatching(func(string, string) bool {
				return true
			})
		}
		baseCount := goroutineCount()

		for i := range raceCount / 2 {
			races[i].completeEarly()
		}
		synctest.Wait()
		earlyCount := goroutineCount() - baseCount
		time.Sleep(window)
		synctest.Wait()
		windowCount := goroutineCount() - baseCount
		if earlyCount != 0 || windowCount != 0 {
			t.Errorf("%d early race completions started %d goroutines, and %d at the end of the window %d more, want none",
				raceCount/2, earlyCount, raceCount/2, windowCount-earlyCount)
		}
		if bindCount.Load() == 0 {
			t.Error("no race completion ran")
		}

		close(release)
		synctest.Wait()
		for i := range raceCount {
			if updates[i].client.Load() != winners[i] {
				t.Errorf("race %d did not commit the candidate that answered", i)
			}
		}
		if count := bindCount.Load(); count != int32(raceCount) {
			t.Errorf("%d race completions bound their flows, want %d", count, raceCount)
		}
		if count := goroutineCount(); count != baseCount {
			t.Errorf("%d goroutines after every race completed, want the %d before", count, baseCount)
		}
	})
}

// The application blocks in the delivery of the first race's reply. Every
// other race is still decided at its own time, more of them than the removal
// receive queue holds, and once the application takes packets again it gets
// every reply. Races that completed on goroutines of their own did both.
func TestRaceCompletionDecidesWhileTheApplicationBlocks(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var deliveredCount atomic.Int32
		parent := newRaceCustodyTestParent(t.Context(), func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {
			<-release
			deliveredCount.Add(1)
		})
		defer parent.Close()
		window := parent.settings.MultiRaceSetOnResponseTimeout

		raceCount := parent.settings.RemovalReceiveQueueSize + 8
		updates := []*multiClientChannelUpdate{}
		winners := []*multiClientChannel{}
		for i := range raceCount {
			update, race, winner := startAnsweredRaceCompletionTestRace(parent, 40000+i)
			parent.scheduleCompleteRace(update.ipPath, race)
			if i == 0 {
				race.completeEarly()
				synctest.Wait()
			}
			updates = append(updates, update)
			winners = append(winners, winner)
		}
		decidedCount := func() (count int) {
			for i := range raceCount {
				if updates[i].client.Load() == winners[i] {
					count += 1
				}
			}
			return
		}

		time.Sleep(window - time.Nanosecond)
		synctest.Wait()
		if count := decidedCount(); count != 1 {
			t.Errorf("%d races decided before their windows ended, want the one that completed early", count)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if count := decidedCount(); count != raceCount {
			t.Errorf("%d races decided at the end of the window while the application blocked, want all %d", count, raceCount)
		}
		if count := deliveredCount.Load(); count != 0 {
			t.Errorf("%d replies delivered to a blocked application", count)
		}

		close(release)
		synctest.Wait()
		if count := deliveredCount.Load(); count != int32(raceCount) {
			t.Errorf("%d replies delivered, want all %d", count, raceCount)
		}
	})
}
