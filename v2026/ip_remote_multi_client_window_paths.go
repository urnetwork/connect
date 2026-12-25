package connect

// What a window channel's stats window holds by key: its paths
// (multiClientChannel ip4WindowPaths, ip6WindowPaths), one entry a path
// whatever its sends, and its receive-ack destinations
// (receiveAckDestinations), one entry a destination with its evidence. A path
// is in the window while the bucket it was last sent in is
// (multiClientChannel.eventBuckets): the buckets it was sent in before are
// older, so they leave the window first. The entries are kept in the order of
// their last bucket, oldest first, so coalescing the buckets expires the
// paths of the buckets it removed from the front, never scanning the rest,
// and a send moves its path to the back at most once a bucket. The channel's
// stateLock guards it; the zero value is empty and ready.

type multiClientWindowEntry[P comparable, V any] struct {
	path  P
	value V
	// the serial (multiClientChannel.eventBucketSerial) of the bucket the
	// path was last sent in
	lastBucketSerial uint64
	older            *multiClientWindowEntry[P, V]
	newer            *multiClientWindowEntry[P, V]
}

// The paths alone, and the entry of one.
type (
	multiClientWindowPaths[P comparable] = multiClientWindowEntries[P, struct{}]
	multiClientWindowPath[P comparable]  = multiClientWindowEntry[P, struct{}]
)

type multiClientWindowEntries[P comparable, V any] struct {
	paths  map[P]*multiClientWindowEntry[P, V]
	oldest *multiClientWindowEntry[P, V]
	newest *multiClientWindowEntry[P, V]
}

func (self *multiClientWindowEntries[P, V]) len() int {
	return len(self.paths)
}

// Notes a send on path in the bucket of bucketSerial, the channel's newest. A
// path the window does not hold yet is added only when admit. Returns whether
// the path was added, and whether the window holds it.
func (self *multiClientWindowEntries[P, V]) add(path P, bucketSerial uint64, admit bool) (added bool, held bool) {
	entry, added := self.addEntry(path, bucketSerial, admit)
	return added, entry != nil
}

// As add, returning the path's entry, nil when the window does not hold it.
func (self *multiClientWindowEntries[P, V]) addEntry(path P, bucketSerial uint64, admit bool) (entry *multiClientWindowEntry[P, V], added bool) {
	if entry, ok := self.paths[path]; ok {
		if entry.lastBucketSerial < bucketSerial {
			entry.lastBucketSerial = bucketSerial
			if entry != self.newest {
				self.unlink(entry)
				self.link(entry)
			}
		}
		return entry, false
	}
	if !admit {
		return nil, false
	}
	if self.paths == nil {
		self.paths = map[P]*multiClientWindowEntry[P, V]{}
	}
	entry = &multiClientWindowEntry[P, V]{
		path:             path,
		lastBucketSerial: bucketSerial,
	}
	self.paths[path] = entry
	self.link(entry)
	return entry, true
}

// Removes the newest path, one add just added: an add the caller could not
// fund.
func (self *multiClientWindowEntries[P, V]) removeNewest() {
	entry := self.newest
	if entry == nil {
		return
	}
	self.unlink(entry)
	delete(self.paths, entry.path)
	if len(self.paths) == 0 {
		self.paths = nil
	}
}

// Removes and returns the oldest path when the bucket it was last sent in is
// older than oldestBucketSerial, the oldest bucket the window still holds.
func (self *multiClientWindowEntries[P, V]) expireOldest(oldestBucketSerial uint64) (*multiClientWindowEntry[P, V], bool) {
	entry := self.oldest
	if entry == nil || oldestBucketSerial <= entry.lastBucketSerial {
		return nil, false
	}
	self.unlink(entry)
	delete(self.paths, entry.path)
	if len(self.paths) == 0 {
		// a map keeps its largest size: let a burst's go with it
		self.paths = nil
	}
	return entry, true
}

func (self *multiClientWindowEntries[P, V]) link(entry *multiClientWindowEntry[P, V]) {
	entry.older = self.newest
	entry.newer = nil
	if self.newest != nil {
		self.newest.newer = entry
	} else {
		self.oldest = entry
	}
	self.newest = entry
}

func (self *multiClientWindowEntries[P, V]) unlink(entry *multiClientWindowEntry[P, V]) {
	if entry.older != nil {
		entry.older.newer = entry.newer
	} else {
		self.oldest = entry.newer
	}
	if entry.newer != nil {
		entry.newer.older = entry.older
	} else {
		self.newest = entry.older
	}
	entry.older = nil
	entry.newer = nil
}
