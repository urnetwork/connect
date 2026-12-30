package connect

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Alert 225: a typed wildcard local route ("*.<base>") must take a subdomain
// whose name the client learns after its first packets were already decided.
// These tests drive the real packet entry (SendPacket) with the real mux
// reverse index as the server name lookup, so a name recorded the way a DNS
// answer or a TLS SNI records it reaches the cached decision through the
// learned notification.

// newLearnedNameTestMultiClient is a multi client whose security policy
// allows everything, so the route override alone decides local or remote.
// No provider is available, so remote traffic goes nowhere, and a local
// dial is refused in the process.
func newLearnedNameTestMultiClient(ctx context.Context) *RemoteUserNatMultiClient {
	securityPolicy := &testingFixedSecurityPolicy{
		stats:  DefaultSecurityPolicyStatsCollector(),
		result: SecurityPolicyResultAllow,
	}
	settings := DefaultMultiClientSettings()
	settings.EventEpoch = 20 * time.Millisecond
	settings.SecurityPolicyGenerator = func(ctx context.Context, stats *SecurityPolicyStatsCollector) SecurityPolicy {
		return securityPolicy
	}
	localDialContextSettings, _ := testRefusingLocalDialContextSettings()
	settings.LocalDialContextSettings = localDialContextSettings
	return NewRemoteUserNatMultiClient(
		ctx,
		&testingEmptyMultiClientGenerator{},
		func(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
		},
		protocol.ProvideMode_Network,
		settings,
	)
}

func newLearnedNameTestMux(t *testing.T, ctx context.Context) *UpgradeMux {
	rec := &ipMuxRecorder{}
	mux, err := NewUpgradeMux(ctx, TransferPath{}, protocol.ProvideMode_Network, 0, rec.receive, DefaultUpgradeMuxSettings(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return mux
}

// A destination first seen with no name cannot match a host rule, and that
// decision is cached. The name learned next for the same address must move
// the destination's following packets to the local route.
func TestBlockActionWildcardLocalRouteTakesNameLearnedAfterDecision(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	multiClient := newLearnedNameTestMultiClient(ctx)
	defer multiClient.Close()
	mux := newLearnedNameTestMux(t, ctx)
	defer mux.Close()
	multiClient.SetServerNameLookup(mux)

	multiClient.SetBlockActionOverrides([]*BlockActionOverride{{
		OverrideId:    NewId(),
		Hosts:         []string{"*.split.example"},
		RouteOverride: &RouteOverride{Local: true},
	}})

	source := SourceId(NewId())
	destination := netip.MustParseAddr("203.0.113.10")
	packet := testingUdpPacket(4, testBlockActionSourceIp(4), destination.String(), 443, []byte("hello"))

	multiClient.SendPacket(source, protocol.ProvideMode_Network, packet, 0)
	AssertEqual(t, int64(0), multiClient.PacketStats().LocalEgressPacketCount)

	mux.reverse.record([]netip.Addr{destination}, "v5-rotating.split.example")

	multiClient.SendPacket(source, protocol.ProvideMode_Network, packet, 0)
	AssertEqual(t, int64(1), multiClient.PacketStats().LocalEgressPacketCount)
}

// The same for a destination in a cluster whose sibling already routes
// locally by its own name: the local route does not extend to the unnamed
// destination, and the destination's own name, learned later, does.
func TestBlockActionWildcardLocalRouteTakesClusterMemberNameLearnedLater(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	multiClient := newLearnedNameTestMultiClient(ctx)
	defer multiClient.Close()
	mux := newLearnedNameTestMux(t, ctx)
	defer mux.Close()
	multiClient.SetServerNameLookup(mux)

	multiClient.SetBlockActionOverrides([]*BlockActionOverride{{
		OverrideId:    NewId(),
		Hosts:         []string{"*.split.example", "*.other-split.example"},
		RouteOverride: &RouteOverride{Local: true},
	}})

	sibling := netip.MustParseAddr("203.0.113.11")
	destination := netip.MustParseAddr("203.0.113.12")
	members := []netip.Addr{sibling, destination}
	AssertEqual(t, multiClient.ipAssoc != nil, true)
	multiClient.ipAssoc.clusters.Store(&ipAssocClusters{
		version: multiClient.ipAssoc.clusters.Load().version + 1,
		members: map[netip.Addr][]netip.Addr{sibling: members, destination: members},
	})
	mux.reverse.record([]netip.Addr{sibling}, "p9-sign.other-split.example")

	source := SourceId(NewId())
	siblingPacket := testingUdpPacket(4, testBlockActionSourceIp(4), sibling.String(), 443, []byte("hello"))
	destinationPacket := testingUdpPacket(4, testBlockActionSourceIp(4), destination.String(), 443, []byte("hello"))

	multiClient.SendPacket(source, protocol.ProvideMode_Network, siblingPacket, 0)
	AssertEqual(t, int64(1), multiClient.PacketStats().LocalEgressPacketCount)
	multiClient.SendPacket(source, protocol.ProvideMode_Network, destinationPacket, 0)
	AssertEqual(t, int64(1), multiClient.PacketStats().LocalEgressPacketCount)

	mux.reverse.record([]netip.Addr{destination}, "v5-rotating.split.example")

	multiClient.SendPacket(source, protocol.ProvideMode_Network, destinationPacket, 0)
	AssertEqual(t, int64(2), multiClient.PacketStats().LocalEgressPacketCount)
}
