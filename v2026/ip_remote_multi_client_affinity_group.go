package connect

import (
	"iter"
	"slices"
	"time"
)

// The most entries an affinity group keeps in its list. A map's first entry
// allocates a table of eight slots, so a list of eight is never larger.
const affinityGroupListEntryCount = 8

// The affinity index: each affinity group's entries, by the group's key. An
// entry is a flow tuple in the group with the time it was written
// (joinAffinityIp4WithLock).
//
// Guarded by the multi-client's stateLock.
type affinityIndex[P comparable] map[P]*affinityGroup[P]

// One group of the index. Most groups are a destination or a name that one or a
// few flows reached, and a map with a join log beside it
// (ip_remote_multi_client_affinity_join_log.go) took 832 bytes for the first
// Ip4Path entry. A group keeps up to affinityGroupListEntryCount entries in a
// list, the first in the group's own allocation, 96 bytes in all, and reads
// them all at each use. One entry more moves them to the map and the log, for
// good: the group keeps both when it shrinks. A donor scan reads the same
// members of either (affinityDonorMembers).
//
// An empty group leaves the index, and a nil group has no entries. A group is
// not copied: its list starts in its own array.
type affinityGroup[P comparable] struct {
	// one entry a tuple, in no order; nil once paths holds them
	list  []affinityGroupEntry[P]
	first [1]affinityGroupEntry[P]

	paths   map[P]time.Time
	joinLog *affinityJoinLog[P]
}

type affinityGroupEntry[P comparable] struct {
	path     P
	joinTime monotonicTime
}

// An index built whole (the rebuild) of every group's entries.
func affinityIndexOf[P comparable](groupPaths map[P]map[P]time.Time) affinityIndex[P] {
	index := make(affinityIndex[P], len(groupPaths))
	for group, paths := range groupPaths {
		if affinityGroupListEntryCount < len(paths) {
			index[group] = &affinityGroup[P]{paths: paths, joinLog: newAffinityJoinLogOf(paths)}
			continue
		}
		entries := newAffinityGroup[P]()
		for path, joinTime := range paths {
			entries.list = append(entries.list, affinityGroupEntry[P]{path: path, joinTime: monotonicTimeOf(joinTime)})
		}
		index[group] = entries
	}
	return index
}

func newAffinityGroup[P comparable]() *affinityGroup[P] {
	group := &affinityGroup[P]{}
	group.list = group.first[:0]
	return group
}

func (self *affinityGroup[P]) size() int {
	if self == nil {
		return 0
	}
	return len(self.list) + len(self.paths)
}

// The index of path's entry in the list, -1 for none.
func (self *affinityGroup[P]) listIndex(path P) int {
	return slices.IndexFunc(self.list, func(entry affinityGroupEntry[P]) bool {
		return entry.path == path
	})
}

// The time path's entry was written, and whether the group has one.
func (self *affinityGroup[P]) joinTime(path P) (time.Time, bool) {
	if self == nil {
		return time.Time{}, false
	}
	if i := self.listIndex(path); 0 <= i {
		return self.list[i].joinTime.time(), true
	}
	joinTime, ok := self.paths[path]
	return joinTime, ok
}

func (self *affinityGroup[P]) has(path P) bool {
	_, ok := self.joinTime(path)
	return ok
}

// Every entry, with its join time, in no order.
func (self *affinityGroup[P]) entries() iter.Seq2[P, time.Time] {
	return func(yield func(P, time.Time) bool) {
		if self == nil {
			return
		}
		for _, entry := range self.list {
			if !yield(entry.path, entry.joinTime.time()) {
				return
			}
		}
		for path, joinTime := range self.paths {
			if !yield(path, joinTime) {
				return
			}
		}
	}
}

// The records of the group's join log; a list's entry is its own record.
func (self *affinityGroup[P]) recordCount() int {
	if self == nil {
		return 0
	}
	return len(self.list) + self.joinLog.recordCount()
}

// Writes path's entry in group, which it adds to the index if new. maxTime is
// AffinityMaxTime, for the join log.
func (self affinityIndex[P]) join(group P, path P, joinTime time.Time, maxTime time.Duration) {
	entries := self[group]
	if entries == nil {
		entries = newAffinityGroup[P]()
		self[group] = entries
	}
	if entries.paths == nil {
		if i := entries.listIndex(path); 0 <= i {
			entries.list[i].joinTime = monotonicTimeOf(joinTime)
			return
		}
		if len(entries.list) < affinityGroupListEntryCount {
			entries.list = append(entries.list, affinityGroupEntry[P]{path: path, joinTime: monotonicTimeOf(joinTime)})
			if 1 < len(entries.list) {
				// the list has grown out of the group's own array
				entries.first = [1]affinityGroupEntry[P]{}
			}
			return
		}
		paths := make(map[P]time.Time, len(entries.list)+1)
		for _, entry := range entries.list {
			paths[entry.path] = entry.joinTime.time()
		}
		*entries = affinityGroup[P]{paths: paths, joinLog: newAffinityJoinLogOf(paths)}
	}
	_, joined := entries.paths[path]
	entries.paths[path] = joinTime
	entries.joinLog.record(path, joinTime, !joined, maxTime)
}

// Removes path's entry from group, and the group once it is empty.
func (self affinityIndex[P]) leave(group P, path P) {
	entries := self[group]
	if entries == nil {
		return
	}
	if i := entries.listIndex(path); 0 <= i {
		entries.list = slices.Delete(entries.list, i, i+1)
	} else if _, joined := entries.paths[path]; joined {
		delete(entries.paths, path)
		entries.joinLog.entryCount -= 1
	}
	if entries.size() == 0 {
		delete(self, group)
	}
}
