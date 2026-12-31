package connect

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

// Cluster membership is only timing, so a bypass of a busy host must not carry
// the unrelated hosts active beside it out of the tunnel.
func TestBlockActionLocalRouteStaysWithDestination(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	multiClient, _, _ := newBlockActionTestMultiClient(ctx)
	defer multiClient.Close()

	bypassed := netip.MustParseAddr("198.18.0.1")
	neighbor := netip.MustParseAddr("198.18.0.2")
	AssertEqual(t, multiClient.ipAssoc != nil, true)
	members := []netip.Addr{bypassed, neighbor}
	multiClient.ipAssoc.clusters.Store(&ipAssocClusters{
		version: multiClient.ipAssoc.clusters.Load().version + 1,
		members: map[netip.Addr][]netip.Addr{bypassed: members, neighbor: members},
	})

	decide := func(addr netip.Addr) *blockActionDecision {
		return multiClient.blockActionDecision(
			multiClient.blockActionState.Load(),
			nil,
			false,
			&IpPath{Version: 4, Protocol: IpProtocolUdp, DestinationIp: addr.AsSlice(), DestinationPort: 443},
		)
	}

	local := &RouteOverride{Local: true}
	block := &BlockOverride{Block: true}

	for _, host := range []string{"198.18.0.1", "198.18.0.0/31"} {
		multiClient.SetBlockActionOverrides([]*BlockActionOverride{{OverrideId: NewId(), Hosts: []string{host}, RouteOverride: local}})
		AssertEqual(t, decide(bypassed).match.routeOverride, local)
		AssertEqual(t, decide(neighbor).match == nil, true)
	}

	// a block still extends, also when it shares an override with a local route
	multiClient.SetBlockActionOverrides([]*BlockActionOverride{{OverrideId: NewId(), Hosts: []string{"198.18.0.1"}, BlockOverride: block}})
	AssertEqual(t, decide(neighbor).match.blockOverride, block)
	multiClient.SetBlockActionOverrides([]*BlockActionOverride{{OverrideId: NewId(), Hosts: []string{"198.18.0.1"}, BlockOverride: block, RouteOverride: local}})
	neighborMatch := decide(neighbor).match
	AssertEqual(t, neighborMatch.blockOverride, block)
	AssertEqual(t, neighborMatch.routeOverride == nil, true)

	// a provider route still extends
	pin := &RouteOverride{Pin: true}
	multiClient.SetBlockActionOverrides([]*BlockActionOverride{{OverrideId: NewId(), Hosts: []string{"198.18.0.1"}, RouteOverride: pin}})
	AssertEqual(t, decide(neighbor).match.routeOverride, pin)
}

// The same for the allow a bypass rule carries (the sdk's NewRouteLocallyOverride),
// and for a plain allow. The only route of a flow the port and address rules
// refuse is the local one, so an allow applies to such a flow only at the
// destination it matches, with the bypass on or off. A program's own protocol, a
// flow the rules let through, and the neighbor's own rule decide as always.
func TestBlockActionAllowOfRefusedFlowStaysWithDestination(t *testing.T) {
	bypassed := netip.MustParseAddr("203.0.113.30")
	neighbor := netip.MustParseAddr("203.0.113.31")
	members := []netip.Addr{bypassed, neighbor}
	rules := map[string]*BlockActionOverride{
		"bypass": {BlockOverride: &BlockOverride{Block: false}, RouteOverride: &RouteOverride{Local: true}},
		"allow":  {BlockOverride: &BlockOverride{Block: false}},
	}
	sourcePort := 20000
	for name, rule := range rules {
		for _, bypass := range []bool{true, false} {
			client := newLocalRouteTestClient(t, bypass, func(settings *MultiClientSettings) {
				settings.IpAssocSettings = DefaultIpAssocSettings()
			})
			multi := client.multi
			actions := make(chan []*BlockAction, 64)
			unsub := multi.AddBlockActionCallback(func(blockActions []*BlockAction) {
				actions <- blockActions
			})
			t.Cleanup(unsub)
			setRules := func(hosts ...netip.Addr) {
				overrides := []*BlockActionOverride{}
				for _, host := range hosts {
					override := *rule
					override.OverrideId = NewId()
					override.Hosts = []string{host.String()}
					overrides = append(overrides, &override)
				}
				multi.SetBlockActionOverrides(overrides)
			}
			send := func(what string, addr netip.Addr, ipProtocol IpProtocol, port int, wantLocal int64, wantBlock int64) {
				t.Helper()
				// published again for each packet: the association's own work may
				// replace it
				multi.ipAssoc.clusters.Store(&ipAssocClusters{
					version: multi.ipAssoc.clusters.Load().version + 1,
					members: map[netip.Addr][]netip.Addr{bypassed: members, neighbor: members},
				})
				for _, batch := range []bool{false, true} {
					sourcePort += 1
					localCount, blockCount := client.send(localRouteTestPacket(ipProtocol, addr.AsSlice(), port, sourcePort), batch)
					if localCount != wantLocal || blockCount != wantBlock {
						t.Fatalf("%s rule, bypass %t, batch %t, %s: local %d block %d, want local %d block %d", name, bypass, batch, what, localCount, blockCount, wantLocal, wantBlock)
					}
				}
			}

			setRules(bypassed)
			send("the host's own refused flow", bypassed, IpProtocolTcp, 81, 1, 0)
			send("the neighbor's refused tcp flow", neighbor, IpProtocolTcp, 81, 0, 1)
			send("the neighbor's refused udp flow", neighbor, IpProtocolUdp, 80, 0, 1)
			send("the neighbor's ssh", neighbor, IpProtocolTcp, 22, 1, 0)
			send("the neighbor's web flow", neighbor, IpProtocolUdp, 443, 0, 0)

			// the blocked flow is reported by its safety rule, not by the host's rule
			deadline := time.After(5 * time.Second)
			for reported := false; !reported; {
				select {
				case blockActions := <-actions:
					for _, action := range blockActions {
						if !action.Block {
							continue
						}
						reported = true
						if action.Local || action.Reason != BlockActionReasonSecurityPort || action.BlockOverrideId != nil {
							t.Fatalf("%s rule, bypass %t: the blocked flow is reported local %t, reason %q, rule %v", name, bypass, action.Local, action.Reason, action.BlockOverrideId)
						}
					}
				case <-deadline:
					t.Fatalf("%s rule, bypass %t: no blocked action was reported", name, bypass)
				}
			}

			setRules(neighbor)
			send("the neighbor's refused flow under its own rule", neighbor, IpProtocolTcp, 81, 1, 0)

			// both have a rule, in either order: each decides its own destination
			for _, hosts := range [][]netip.Addr{{bypassed, neighbor}, {neighbor, bypassed}} {
				setRules(hosts...)
				send("the host's refused flow beside the neighbor's rule", bypassed, IpProtocolTcp, 81, 1, 0)
				send("the neighbor's refused flow beside the host's rule", neighbor, IpProtocolTcp, 81, 1, 0)
				send("the neighbor's refused udp flow beside the host's rule", neighbor, IpProtocolUdp, 80, 1, 0)
			}
		}
	}
}
