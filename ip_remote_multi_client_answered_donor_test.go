package connect

import (
	"testing"
	"time"
)

// A new connection joins the exit of one of its site's that its exit has answered
// before that of one that still waits. A moved connection waits for its new exit.
func TestANewConnectionJoinsAnAnsweredOneOfItsSite(t *testing.T) {
	const (
		waits = iota
		answered
		moved
	)
	for _, version := range []int{4, 6} {
		for _, c := range []struct {
			name         string
			older, newer int
			joinsOlder   bool
		}{
			{name: "the newer one waits", older: answered, newer: waits, joinsOlder: true},
			{name: "the newer one was moved", older: answered, newer: moved, joinsOlder: true},
			{name: "both are answered", older: answered, newer: answered},
			{name: "the older one waits", older: waits, newer: answered},
			// the first connections of a page, opened together, stay together
			{name: "both wait", older: waits, newer: waits},
		} {
			for _, scored := range []bool{false, true} {
				parent := bindFlowTestParent()
				parent.settings.ScoredAffinityDonor = scored
				parent.ip4PathUpdates = map[Ip4Path]*multiClientChannelUpdate{}
				parent.ip6PathUpdates = map[Ip6Path]*multiClientChannelUpdate{}
				exits := []*multiClientChannel{bindFlowTestChannel(parent), bindFlowTestChannel(parent)}
				for _, exit := range exits {
					exit.args = &multiClientChannelArgs{DestinationStats: DestinationStats{IpFamily: IpFamilyDualstack}}
				}
				group4, group6 := map[Ip4Path]time.Time{}, map[Ip6Path]time.Time{}
				start := time.Now().Add(-2 * time.Second)
				for index, state := range []int{c.older, c.newer} {
					path := reraceUdpFlow(version, 0, 44001+index)
					update := newMultiClientChannelUpdate(t.Context(), path)
					defer update.Close()
					update.selectAffinityClient(exits[index])
					update.receivedInbound.Store(state != waits)
					if state == moved {
						// from an exit that had answered it
						update.selectAffinityClient(exits[index])
					}
					joinTime := start.Add(time.Duration(index) * time.Second)
					if version == 4 {
						parent.ip4PathUpdates[path.ToIp4Path()] = update
						group4[path.ToIp4Path()] = joinTime
					} else {
						parent.ip6PathUpdates[path.ToIp6Path()] = update
						group6[path.ToIp6Path()] = joinTime
					}
				}
				want := exits[1]
				if c.joinsOlder {
					want = exits[0]
				}
				update := newMultiClientChannelUpdate(t.Context(), reraceUdpFlow(version, 0, 44003))
				defer update.Close()
				func() {
					parent.stateLock.Lock()
					defer parent.stateLock.Unlock()
					if version == 4 {
						parent.inheritAffinityClient4WithLock(update, affinityGroupTestOf(group4))
					} else {
						parent.inheritAffinityClient6WithLock(update, affinityGroupTestOf(group6))
					}
				}()
				if client := update.client.Load(); client != want {
					t.Errorf("v%d, %s, scored %v: the site's next connection is on the wrong exit (the older one's %v, the newer one's %v)",
						version, c.name, scored, client == exits[0], client == exits[1])
				}
			}
		}
	}
}
