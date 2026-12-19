package connect

// A raced packet group is sent to every racer at once, and the sending
// goroutine waits for them all. It sends to the last racer itself, so a group
// starts one goroutine fewer than it has racers, and a race bounded to one
// racer starts none.

import (
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The goroutines a raced group's fan-out started.
func raceFanOutGoroutines() int {
	return idleBubbleGoroutinesMatching(func(waitFrame string, stack string) bool {
		return strings.Contains(stack, "created by github.com/urnetwork/connect.(*RemoteUserNatMultiClient).sendParsedPacketGroupAttempt")
	})
}

// Four candidates race a cold-start SYN, every one of them at once or one of
// them alone (MultiRaceClientCount 1). While every racer's send waits, all of
// them are in flight together, on one goroutine fewer than there are racers.
// One bubble runs every case, so a failing case does not skip the next.
func TestMultiClientRaceSendsTheLastRacerOnTheSendingGoroutine(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	cases := []struct {
		raceClientCount int
		wantRacers      int
	}{
		{raceClientCount: 0, wantRacers: 4},
		{raceClientCount: 1, wantRacers: 1},
	}
	synctest.Test(t, func(t *testing.T) {
		for _, c := range cases {
			parent, update, closeParent := groupTestParent(t, DisableSecurityPolicy())
			parent.settings.MultiRaceClientCount = c.raceClientCount
			parent.backendDegradedForTest = func() bool { return false }

			tcpPath := udpTestPath(4)
			tcpPath.Protocol = IpProtocolTcp
			packet := MessagePoolCopy(ipOosTcpPacketSequence(tcpPath, tcpFlagSyn, 1000, nil))
			group := requireGroupTestPacketGroup(t, packet)
			parent.ip4PathUpdates = map[Ip4Path]*multiClientChannelUpdate{
				tcpPath.ToIp4Path(): update,
			}

			// each send waits until every racer's send has begun
			release := make(chan struct{})
			var inFlight atomic.Int32
			candidates := make([]*multiClientChannel, 4)
			for i := range candidates {
				client := groupTestStalledChannel(parent.settings.ProtocolVersion)
				client.ctx = parent.ctx
				client.settings = parent.settings
				client.sendGroupForTest = func(group *parsedPacketGroup, timeout time.Duration, ack bool) (bool, error) {
					inFlight.Add(1)
					<-release
					for packetIndex := range group.packets {
						MessagePoolReturn(group.packets[packetIndex].packet)
					}
					return true, nil
				}
				candidates[i] = client
			}
			parent.groupRaceCandidatesForTest = func(group *parsedPacketGroup) []*multiClientChannel {
				return candidates
			}

			result := make(chan bool, 1)
			go func() {
				result <- parent.sendPacketGroup(SourceId(NewId()), protocol.ProvideMode_Network, group, time.Second)
			}()
			synctest.Wait()
			if count := inFlight.Load(); count != int32(c.wantRacers) {
				t.Errorf("race count %d: %d sends in flight, want all %d racers at once", c.raceClientCount, count, c.wantRacers)
			}
			if count := raceFanOutGoroutines(); count != c.wantRacers-1 {
				t.Errorf("race count %d: %d fan-out goroutines for %d racers, want %d\n%v", c.raceClientCount, count, c.wantRacers, c.wantRacers-1, idleBubbleGoroutineWaitFrames())
			}
			close(release)
			if !<-result {
				t.Errorf("race count %d: the raced group was not sent", c.raceClientCount)
			}
			synctest.Wait()
			if count := raceFanOutGoroutines(); count != 0 {
				t.Errorf("race count %d: %d fan-out goroutines after the sends, want none", c.raceClientCount, count)
			}
			closeParent()
		}
	})
}
