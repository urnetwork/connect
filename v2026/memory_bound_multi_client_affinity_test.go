// Memory bound of the remote multi client's affinity index
// (ip_remote_multi_client.go affinityIp4Paths and affinityIp6Paths, with their
// stale marks and join records). A flow generation writes one entry, its tuple,
// in each affinity group it joins (sendUpdate, joinRenewedAffinityWithLock),
// and the shared reaper removes the entries when it retires the generation
// (detachFlowWithLock). A generation can be replaced at its tuple before the
// reaper takes it: a packet of the tuple after the generation is done (a
// completed or reset connection) starts the next generation in sendUpdate, and
// a SYN that renews an aged binding replaces it in an affinity transition. The
// replacement rewrites only the groups it joins itself. When it joins other
// groups, as it does once the destination address's server names change in
// between (a name the upgrade mux learned from DNS or a TLS ClientHello), the
// old generation's entries in the groups it alone joined stay marked stale.
// The reaper used to leave every entry of a replaced generation to its
// replacement, so those stayed in the index, with their groups and join records,
// after both generations were gone, and every donor scan of such a group read
// them in full; only Close and the index rebuild, which only turning hard
// affinity off or on (AffinityMaxTime) makes, removed them. The reaper now
// removes a replaced generation's still-stale entries when it retires it.
package connect

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A real multi client over one test provider, the tuple of one app connection
// replaced 32 times, each replacement joining another site's group, as the
// destination address's names change. Done generations are replaced as a reset
// connection's next SYN replaces them, and live ones as a SYN renews a binding
// aged past AffinityMaxTime. The reaper is held before its wait, so each
// replacement lands before the reaper takes the generation it replaces, and is
// given one pass after it. After each pass the affinity index must hold entries
// only for live generations, in the groups they joined, so its size follows
// the live generations and not the number of replacements.
func TestMemoryBoundMultiClientAffinityEntriesFollowTheirGenerations(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	const replacementCount = 32
	checkpoints := map[int]bool{8: true, replacementCount: true}
	// The index against the live generations: its entries and stale marks,
	// its groups and join records, the groups the live generations joined, and
	// the entries that name no live generation in its own group.
	type indexCount struct {
		entries, staleMarks, groups, records      int
		liveGenerations, liveMemberships, orphans int
	}
	// reported after every case has run: a failure inside a bubble ends the
	// test
	overBound := []string{}
	for _, version := range []int{4, 6} {
		for _, renew := range []bool{false, true} {
			replacement := "a reset connection's next SYN"
			if renew {
				replacement = "a SYN renewing an aged binding"
			}
			synctest.Test(t, func(t *testing.T) {
				harness := newReraceHarness(t, []reraceExitSpec{{name: "a", tier: 0}}, nil)
				multiClient := harness.multiClient

				// the reaper is held before each of its waits until the test
				// gives it a pass
				synctest.Wait()
				reaperTurns := make(chan struct{})
				multiClient.beforeFlowReaperWaitForTest = func(time.Duration, bool) {
					select {
					case <-reaperTurns:
					case <-multiClient.ctx.Done():
					}
				}
				multiClient.notifyFlowReaper()
				synctest.Wait()
				// one reaper pass: a scan, a re-scan after anything it retired,
				// then held again
				reap := func() {
					multiClient.notifyFlowReaper()
					reaperTurns <- struct{}{}
					synctest.Wait()
				}

				// the generation at path, whether it is live, and whether its
				// tuple has an entry in the group of site
				generation := func(path *IpPath, site string) (*multiClientChannelUpdate, bool, bool) {
					multiClient.stateLock.Lock()
					defer multiClient.stateLock.Unlock()
					group := &IpPath{ServerName: affinityNameForServerName(site)}
					switch version {
					case 4:
						update := multiClient.ip4PathUpdates[path.ToIp4Path()]
						joined := multiClient.affinityIp4Paths[group.ToIp4Path()].has(path.ToIp4Path())
						return update, update != nil && multiClient.flowUpdates[update], joined
					default:
						update := multiClient.ip6PathUpdates[path.ToIp6Path()]
						joined := multiClient.affinityIp6Paths[group.ToIp6Path()].has(path.ToIp6Path())
						return update, update != nil && multiClient.flowUpdates[update], joined
					}
				}

				count := func() indexCount {
					multiClient.stateLock.Lock()
					defer multiClient.stateLock.Unlock()
					var c indexCount
					for update := range multiClient.flowUpdates {
						if update == nil || update.IsDone() || update.ipPath == nil || update.ipPath.Version != version {
							continue
						}
						c.liveGenerations += 1
						switch version {
						case 4:
							c.liveMemberships += len(update.affinityIp4Paths)
						default:
							c.liveMemberships += len(update.affinityIp6Paths)
						}
					}
					live := func(update *multiClientChannelUpdate) bool {
						return update != nil && !update.IsDone() && multiClient.flowUpdates[update]
					}
					switch version {
					case 4:
						c.groups = len(multiClient.affinityIp4Paths)
						for group, entries := range multiClient.affinityIp4Paths {
							c.records += entries.recordCount()
							for path := range entries.entries() {
								c.entries += 1
								if update := multiClient.ip4PathUpdates[path]; !live(update) || !update.affinityIp4Paths.has(group) {
									c.orphans += 1
								}
							}
						}
						for _, stalePaths := range multiClient.staleAffinityIp4Paths {
							c.staleMarks += len(stalePaths)
						}
					default:
						c.groups = len(multiClient.affinityIp6Paths)
						for group, entries := range multiClient.affinityIp6Paths {
							c.records += entries.recordCount()
							for path := range entries.entries() {
								c.entries += 1
								if update := multiClient.ip6PathUpdates[path]; !live(update) || !update.affinityIp6Paths.has(group) {
									c.orphans += 1
								}
							}
						}
						for _, stalePaths := range multiClient.staleAffinityIp6Paths {
							c.staleMarks += len(stalePaths)
						}
					}
					return c
				}

				// the SYN-ACKs the app has received for the tuple
				synAcks := func(path *IpPath) int {
					count := 0
					for _, packet := range harness.delivered(path) {
						if parsed, err := ParseIpPath(packet.packet); err == nil && parsed.Protocol == IpProtocolTcp && parsed.Syn && parsed.Ack {
							count += 1
						}
					}
					return count
				}

				path := reraceFlow(version, 0, 41000)
				var previous *multiClientChannelUpdate
				previousSite := ""
				for round := 0; round <= replacementCount; round += 1 {
					if previous != nil {
						if renew {
							// the binding ages past AffinityMaxTime, so the
							// tuple's next SYN renews it
							harness.sleep(multiClient.reliabilitySettings().AffinityMaxTime + time.Second)
						} else {
							// the app resets the connection, which completes
							// its generation
							if !harness.send(reraceTcpPacket(path, tcpFlagRst|tcpFlagAck, path.SequenceNumber+1, reraceServerIsn+1, nil)) {
								t.Fatalf("v%d %s: round %d: the reset was not sent", version, replacement, round)
							}
							if !previous.IsDone() {
								t.Fatalf("v%d %s: round %d: the reset did not complete the generation", version, replacement, round)
							}
						}
					}
					// the destination address now names another site
					site := fmt.Sprintf("affinity-site-%d.example", round)
					multiClient.SetServerNameLookup(stubServerNameLookup{names: []string{site}})
					// a new connection at the same tuple, with its own ISN
					path.SequenceNumber = uint32(100000 + 1000*round)
					synAckCount := synAcks(path)
					if !harness.syn(path) {
						t.Fatalf("v%d %s: round %d: the SYN was not sent", version, replacement, round)
					}
					if synAcks(path) != synAckCount+1 {
						t.Fatalf("v%d %s: round %d: the SYN was not answered", version, replacement, round)
					}
					current, currentLive, joined := generation(path, site)
					if current == nil || current == previous || !currentLive || !joined || current.client.Load() == nil {
						t.Fatalf("v%d %s: round %d: the SYN did not start a bound generation in its site's group", version, replacement, round)
					}
					if previous != nil {
						if !previous.IsDone() {
							t.Fatalf("v%d %s: round %d: the replaced generation is not done", version, replacement, round)
						}
						if _, _, previousJoined := generation(path, previousSite); !previousJoined {
							t.Fatalf("v%d %s: round %d: the replaced generation's entry left before the reaper took it", version, replacement, round)
						}
					}
					reap()
					multiClient.stateLock.Lock()
					previousHeld := previous != nil && multiClient.flowUpdates[previous]
					multiClient.stateLock.Unlock()
					if previousHeld {
						t.Fatalf("v%d %s: round %d: the reaper did not take the replaced generation", version, replacement, round)
					}
					previous, previousSite = current, site

					if !checkpoints[round] {
						continue
					}
					c := count()
					t.Logf("v%d %s: after %d replacements the index holds %d entries (%d stale) in %d groups with %d join records, for %d live generations in %d groups; %d entries name no live generation of their group",
						version, replacement, round, c.entries, c.staleMarks, c.groups, c.records, c.liveGenerations, c.liveMemberships, c.orphans)
					if c.liveGenerations != 1 {
						t.Fatalf("v%d %s: after %d replacements %d live generations, want the tuple's one", version, replacement, round, c.liveGenerations)
					}
					if 0 < c.orphans || c.liveMemberships < c.entries || c.entries < c.staleMarks || c.liveMemberships < c.groups || c.entries != c.records {
						overBound = append(overBound, fmt.Sprintf("v%d %s: after %d replacements the index holds %d entries (%d stale) in %d groups for %d live generations in %d groups: %d name no live generation of their group",
							version, replacement, round, c.entries, c.staleMarks, c.groups, c.liveGenerations, c.liveMemberships, c.orphans))
					}
				}
			})
		}
	}
	if 0 < len(overBound) {
		t.Fatalf("the affinity index outgrows its live generations:\n%s", strings.Join(overBound, "\n"))
	}
}
