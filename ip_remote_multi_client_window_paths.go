package connect

// The paths a window channel's stats window holds (multiClientChannel
// ip4WindowPaths, ip6WindowPaths), one entry a path whatever its sends. A path
// is in the window while the bucket it was last sent in is
// (multiClientChannel.eventBuckets): the buckets it was sent in before are
// older, so they leave the window first. The entries are kept in the order of
// their last bucket, oldest first, so coalescing the buckets expires the
// paths of the buckets it removed from the front, never scanning the rest,
// and a send moves its path to the back at most once a bucket. The channel's
// stateLock guards it; the zero value is empty and ready.

type multiClientWindowPath[P comparable] struct {
	path P
	// the serial (multiClientChannel.eventBucketSerial) of the bucket the
	// path was last sent in
	lastBucketSerial uint64
	older            *multiClientWindowPath[P]
	newer            *multiClientWindowPath[P]
}

type multiClientWindowPaths[P comparable] struct {
	paths  map[P]*multiClientWindowPath[P]
	oldest *multiClientWindowPath[P]
	newest *multiClientWindowPath[P]
}

func (self *multiClientWindowPaths[P]) len() int {
	return len(self.paths)
}

// Notes a send on path in the bucket of bucketSerial, the channel's newest. A
// path the window does not hold yet is added only when admit. Returns whether
// the path was added, and whether the window holds it.
func (self *multiClientWindowPaths[P]) add(path P, bucketSerial uint64, admit bool) (added bool, held bool) {
	if entry, ok := self.paths[path]; ok {
		if entry.lastBucketSerial < bucketSerial {
			entry.lastBucketSerial = bucketSerial
			if entry != self.newest {
				self.unlink(entry)
				self.link(entry)
			}
		}
		return false, true
	}
	if !admit {
		return false, false
	}
	if self.paths == nil {
		self.paths = map[P]*multiClientWindowPath[P]{}
	}
	entry := &multiClientWindowPath[P]{
		path:             path,
		lastBucketSerial: bucketSerial,
	}
	self.paths[path] = entry
	self.link(entry)
	return true, true
}

// Removes the newest path, one add just added: an add the caller could not
// fund.
func (self *multiClientWindowPaths[P]) removeNewest() {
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
func (self *multiClientWindowPaths[P]) expireOldest(oldestBucketSerial uint64) (P, bool) {
	entry := self.oldest
	if entry == nil || oldestBucketSerial <= entry.lastBucketSerial {
		var zero P
		return zero, false
	}
	self.unlink(entry)
	delete(self.paths, entry.path)
	if len(self.paths) == 0 {
		// a map keeps its largest size: let a burst's go with it
		self.paths = nil
	}
	return entry.path, true
}

func (self *multiClientWindowPaths[P]) link(entry *multiClientWindowPath[P]) {
	entry.older = self.newest
	entry.newer = nil
	if self.newest != nil {
		self.newest.newer = entry
	} else {
		self.oldest = entry
	}
	self.newest = entry
}

func (self *multiClientWindowPaths[P]) unlink(entry *multiClientWindowPath[P]) {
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
