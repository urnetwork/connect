package connect

// Unheld drops in the multi client's packet stats, and the setting of the
// tunnel nat's log line of them (see ip_remote_multi_client_tunnel_nat_drop_test.go
// for the line with the default settings, and the fixtures). The tests read
// the packet stats' counts through tunnelNatDropTestStatsCounts
// (ip_remote_multi_client_tunnel_nat_drop_counts_test.go).

import (
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Packets from sources no tun maps, sent through a real multi client and its
// tunnel nat: singly, three IPv4 segments, one IPv6 and a packet of neither
// family; as a batch, one group of three segments of one IPv6 flow; and the two
// fragments of an IPv4 datagram, each dropped as it reaches the fragment gate.
// The multi client's packet stats count every packet by its family, as the nat
// does, and the event epoch reports them to a listener, which is how the
// device's stats reach apps (sdk PacketStats). A connection from the mapped tun
// is carried and counts nothing. Before, no stat showed the drops.
func TestTunnelNatUnheldSourceDropsShowInPacketStats(t *testing.T) {
	// the pool's stats worker starts outside the bubble
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		nat := NewTunnelNat()
		harness, held := tunnelNatDropTestHarness(t, nat)
		var reportedLock sync.Mutex
		var reported *PacketStats
		unsubscribe := harness.multiClient.AddPacketStatsCallback(func(stats *PacketStats) {
			reportedLock.Lock()
			defer reportedLock.Unlock()
			reported = stats
		})
		defer unsubscribe()
		counts := func(stats *PacketStats) [3]int64 {
			if stats == nil {
				return [3]int64{-1, -1, -1}
			}
			return tunnelNatDropTestStatsCounts(stats)
		}

		if _, _, ok := harness.connect(held); !ok {
			t.Fatal("the mapped tun's connection did not open")
		}
		if got := counts(harness.multiClient.PacketStats()); got != [3]int64{} {
			t.Fatalf("the mapped tun's connection counted unheld drops %v", got)
		}

		singles := [][]byte{
			tunnelNatDropTestSegment(tunnelNatDropTestUnheldIpv4, 41000, []byte("a")),
			tunnelNatDropTestSegment(tunnelNatDropTestUnheldIpv4, 41001, []byte("b")),
			tunnelNatDropTestSegment(tunnelNatDropTestUnheldIpv4, 41002, []byte("c")),
			tunnelNatDropTestSegment(tunnelNatDropTestUnheldIpv6, 41000, []byte("d")),
			tunnelNatDropTestOther(),
		}
		for i, packet := range singles {
			if harness.send(packet) {
				t.Fatalf("unheld packet %d was sent", i)
			}
		}
		group := [][]byte{
			tunnelNatDropTestSegment(tunnelNatDropTestUnheldIpv6, 41001, []byte("e")),
			tunnelNatDropTestSegment(tunnelNatDropTestUnheldIpv6, 41001, []byte("f")),
			tunnelNatDropTestSegment(tunnelNatDropTestUnheldIpv6, 41001, []byte("g")),
		}
		if sent := harness.multiClient.SendPacketBatch(harness.source, protocol.ProvideMode_Network, group, reraceSendTimeout); sent != 0 {
			t.Fatalf("%d packets of the unheld group were sent", sent)
		}
		harness.settle()
		datagram := tunnelNatDropTestSegment(tunnelNatDropTestUnheldIpv4, 41003, make([]byte, 1400))
		first, later := tunnelNatTestFragments(t, datagram, 1024, 0x5151)
		for i, fragment := range [][]byte{first, later} {
			if harness.send(fragment) {
				t.Fatalf("unheld fragment %d was sent", i)
			}
		}

		want := [3]int64{5, 4, 1}
		if got := counts(harness.multiClient.PacketStats()); got != want {
			t.Fatalf("the packet stats count unheld drops %v (ipv4, ipv6, other), want %v", got, want)
		}
		ipv4, ipv6, other := nat.UnheldSourceDropCounts()
		if got := [3]int64{int64(ipv4), int64(ipv6), int64(other)}; got != want {
			t.Fatalf("the nat counts unheld drops %v (ipv4, ipv6, other), want %v", got, want)
		}
		// a change is reported within one epoch of it
		harness.sleep(2 * harness.multiClient.settings.EventEpoch)
		reportedLock.Lock()
		got := counts(reported)
		reportedLock.Unlock()
		if got != want {
			t.Fatalf("the packet stats listener was told of unheld drops %v (ipv4, ipv6, other), want %v", got, want)
		}
	})
}

// Settings for the log line: a shorter interval holds as the default does, and
// one that is not positive turns the line off while the nat still counts every
// drop.
func TestTunnelNatUnheldSourceDropLogFollowsItsSetting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, interval := range []time.Duration{10 * time.Second, 0, -time.Second} {
			log := &tunnelNatDropTestLogger{}
			settings := DefaultTunnelNatSettings()
			settings.UnheldSourceDropLogInterval = interval
			settings.Log = log
			nat := NewTunnelNatWithSettings(settings)
			drop := func() {
				t.Helper()
				if nat.Egress(tunnelNatDropTestSegment(tunnelNatDropTestUnheldIpv4, 41000, nil)) {
					t.Fatalf("interval %s: an unheld packet left", interval)
				}
			}

			drop()
			drop()
			time.Sleep(10 * time.Second)
			drop()
			var want []tunnelNatDropTestReport
			if 0 < interval {
				want = []tunnelNatDropTestReport{
					{family: "4", since: 1, total: 1},
					{family: "4", since: 2, total: 3},
				}
			}
			if got := tunnelNatDropTestReports(t, log, tunnelNatDropTestUnheldIpv4); !slices.Equal(got, want) {
				t.Errorf("interval %s: the nat logged %+v, want %+v", interval, got, want)
			}
			if ipv4, _, _ := nat.UnheldSourceDropCounts(); ipv4 != 3 {
				t.Errorf("interval %s: the nat counted %d unheld drops, want 3", interval, ipv4)
			}
		}
	})
}
