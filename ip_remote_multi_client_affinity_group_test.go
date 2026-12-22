// An affinity group of a few entries keeps them in a list and answers every read
// as the map and the join log of a larger group do.
package connect

import (
	"maps"
	"math/rand/v2"
	"testing"
	"testing/synctest"
	"time"
)

// A group of paths' entries that is not one of an index, for a scan that reads
// every member.
func affinityGroupTestOf[P comparable](paths map[P]time.Time) *affinityGroup[P] {
	return &affinityGroup[P]{paths: paths}
}

// The entries a donor scan reads, by the reference: each group's map of every
// entry, whatever its size. A member is read when the scan reads all, when it
// is younger than maxTime, or when it is stale.
func affinityGroupTestReference[P comparable](paths map[P]time.Time, stalePaths map[P]bool, readAll bool, now time.Time, maxTime time.Duration) map[P]time.Time {
	members := map[P]time.Time{}
	for path, joinTime := range paths {
		if readAll || now.Sub(joinTime) < maxTime || stalePaths[path] {
			members[path] = joinTime
		}
	}
	return members
}

// Random joins, joins again, leaves and stale marks of a dozen tuples in a few
// groups, over times that cross AffinityMaxTime and values of it: after each
// step the index holds the reference's groups and entries, and every scan reads
// the reference's members once each, with their join times. The groups fill
// past a list and empty again, over and over.
func TestAffinityGroupMatchesItsMapOfEntries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// deterministic so a failing sequence reproduces (CODESTYLE: tests may seed)
		rng := rand.New(rand.NewPCG(12, 22))
		maxTime := time.Minute
		index := affinityIndex[Ip4Path]{}
		reference := map[Ip4Path]map[Ip4Path]time.Time{}
		stale := map[Ip4Path]map[Ip4Path]bool{}
		groups := []Ip4Path{}
		for i := range 3 {
			groups = append(groups, affinityTimeTestPath(4, 100+i).ToIp4Path())
		}
		tuples := []Ip4Path{}
		for i := range affinityGroupListEntryCount + 4 {
			tuples = append(tuples, affinityTimeTestPath(4, 200+i).ToIp4Path())
		}
		listCount, mapCount, shrunkCount, goneListCount, goneMapCount := 0, 0, 0, 0, 0
		for step := range 20000 {
			group, tuple := groups[rng.IntN(len(groups))], tuples[rng.IntN(len(tuples))]
			// the groups fill for 200 steps, then empty for 200
			joinShare := 7
			if step/200%2 == 1 {
				joinShare = 1
			}
			switch action := rng.IntN(10); {
			case action < joinShare:
				index.join(group, tuple, time.Now(), maxTime)
				if reference[group] == nil {
					reference[group] = map[Ip4Path]time.Time{}
				}
				reference[group][tuple] = time.Now()
				delete(stale[group], tuple)
			case action < 8:
				inMap := index[group] != nil && index[group].paths != nil
				index.leave(group, tuple)
				if _, ok := reference[group][tuple]; ok {
					delete(reference[group], tuple)
					if len(reference[group]) == 0 {
						delete(reference, group)
						if inMap {
							goneMapCount += 1
						} else {
							goneListCount += 1
						}
					}
				}
				delete(stale[group], tuple)
			case action < 9:
				if _, ok := reference[group][tuple]; ok {
					if stale[group] == nil {
						stale[group] = map[Ip4Path]bool{}
					}
					stale[group][tuple] = true
				}
			default:
				time.Sleep(time.Duration(rng.IntN(40)) * time.Second)
				maxTime = time.Duration(1+rng.IntN(3)) * time.Minute
			}

			if len(index) != len(reference) {
				t.Fatalf("step %d: %d groups, want %d", step, len(index), len(reference))
			}
			for _, group := range groups {
				entries, paths := index[group], reference[group]
				if entries.size() != len(paths) {
					t.Fatalf("step %d: a group of %d entries, want %d", step, entries.size(), len(paths))
				}
				switch {
				case entries == nil:
				case entries.paths == nil:
					listCount += 1
				case len(entries.paths) <= affinityGroupListEntryCount:
					shrunkCount += 1
				default:
					mapCount += 1
				}
				for _, tuple := range tuples {
					joinTime, ok := entries.joinTime(tuple)
					wantJoinTime, wantOk := paths[tuple]
					if ok != wantOk || !joinTime.Equal(wantJoinTime) || entries.has(tuple) != wantOk {
						t.Fatalf("step %d: a tuple reads (%v, %t), want (%v, %t)", step, joinTime, ok, wantJoinTime, wantOk)
					}
				}
				listed := map[Ip4Path]time.Time{}
				for path, joinTime := range entries.entries() {
					listed[path] = joinTime
				}
				if !maps.EqualFunc(listed, paths, time.Time.Equal) {
					t.Fatalf("step %d: the entries listed are %v, want %v", step, listed, paths)
				}
				for _, readAll := range []bool{false, true} {
					want := affinityGroupTestReference(paths, stale[group], readAll, time.Now(), maxTime)
					readCount := 0
					for path, joinTime := range affinityDonorMembers(entries, stale[group], readAll, time.Now(), maxTime) {
						readCount += 1
						if wantJoinTime, ok := want[path]; !ok || !wantJoinTime.Equal(joinTime) {
							t.Fatalf("step %d: the scan (all=%t) read a member joined at %v, want (%v, %t)", step, readAll, joinTime, wantJoinTime, ok)
						}
					}
					if readCount != len(want) {
						t.Fatalf("step %d: the scan (all=%t) read %d members, want %d", step, readAll, readCount, len(want))
					}
				}
			}
		}
		if listCount == 0 || mapCount == 0 || shrunkCount == 0 || goneListCount == 0 || goneMapCount == 0 {
			t.Fatalf("the walk missed a shape: %d lists, %d maps, %d shrunk maps, %d lists gone, %d maps gone",
				listCount, mapCount, shrunkCount, goneListCount, goneMapCount)
		}
	})
}
