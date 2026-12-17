package connect

// Retention of removed window channels by the multi client's DNS exit hints
// (ip_remote_multi_client_dns_affinity.go). A hint names the channel that
// carried a DoH answer, by name and by each answered address, for up to
// dnsExitHintTtl. removeClient releases a departing channel from the other
// tables that name channels (demotion streaks, destination service failures,
// every flow's dial-failed list), so a removed channel's graph, its closed
// client and its stats buckets, stays reachable from nowhere else. The hints
// drop a channel only when it is benched, when a later flow looks up the same
// name or address, or past the ttl when a new name finds the table full.

import (
	"context"
	"net/netip"
	"strconv"
	"testing"
	"time"
)

// Rounds of 1, 16 and 256 removed channels, each named by one name hint and
// one address hint, the way bindDnsResultToExit records a DoH answer. After
// removeClient no hint may name a removed channel.
func TestMemoryBoundIosDnsExitHintsReleaseRemovedChannels(t *testing.T) {
	t.Skip("UNBOUNDED on main: removeClient leaves a removed window channel in dnsExitHints and dnsAddressExitHints, " +
		"so each hint keeps a removed channel and its closed client reachable for up to an hour")
	type round struct {
		channelCount     int
		nameHintCount    int
		addressHintCount int
	}
	rounds := []round{}
	for _, channelCount := range []int{1, 16, 256} {
		parent, _, _, _ := rebindTestParent(t, false, nil)
		parent.dnsExitHints = map[string]dnsExitHint{}
		parent.dnsAddressExitHints = map[netip.Addr]dnsExitHint{}
		removed := map[*multiClientChannel]bool{}
		now := time.Now()
		for i := range channelCount {
			doneCtx, cancel := context.WithCancel(context.Background())
			cancel()
			channel := &multiClientChannel{ctx: doneCtx, settings: parent.settings}
			name := "site" + strconv.Itoa(i) + ".example"
			hint := dnsExitHint{client: channel, affinityName: name, createTime: now}
			parent.dnsExitHints[name] = hint
			parent.dnsAddressExitHints[netip.AddrFrom4([4]byte{203, 0, 113, byte(i)})] = hint
			removed[channel] = true
		}
		for channel := range removed {
			parent.removeClient(channel)
		}
		r := round{channelCount: channelCount}
		for _, hint := range parent.dnsExitHints {
			if removed[hint.client] {
				r.nameHintCount += 1
			}
		}
		for _, hint := range parent.dnsAddressExitHints {
			if removed[hint.client] {
				r.addressHintCount += 1
			}
		}
		rounds = append(rounds, r)
	}
	for _, r := range rounds {
		t.Logf("[memory-bound-ios] dns exit hints removed_channels=%d name_hints_naming_removed=%d address_hints_naming_removed=%d",
			r.channelCount, r.nameHintCount, r.addressHintCount)
	}
	for _, r := range rounds {
		if r.nameHintCount != 0 || r.addressHintCount != 0 {
			t.Errorf("%d removed channels: %d name hints and %d address hints still name a removed channel after removeClient",
				r.channelCount, r.nameHintCount, r.addressHintCount)
		}
	}
}
