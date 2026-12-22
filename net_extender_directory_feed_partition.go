package connect

// The feed's partitions of the open tier (EXTENDER.md Q2), kept as the tier
// changes.
//
// The feed asks for every subscriber, and every record applied, whether the
// record is in the subscriber's partition. The answer needs how many records
// are open, which is the partition count, and which partitions have any. Both
// are kept here, and each open record its partition hash, so an apply, a
// revocation and an eviction move the one record they concern and a question
// reads no other, as the tier index does (net_extender_directory_tier.go).
//
// The whole tier is read again only at the first question, when the number of
// open records has moved the partition count, and when the clock has passed a
// record's expiry: once for all the subscribers. A directory that is never
// asked, as every client's, deals nothing.
//
// Everything here runs under the directory's state lock.

import (
	"encoding/hex"
	"time"
)

type extenderFeedPartitions struct {
	// the open records in each partition, nil until the first question
	openCounts []int
	openCount  int

	// when the partitions were dealt, and the times around it no record has
	// expired between: the last expiry before it and the first after it, zero
	// for none. The partitions are what a deal finds at any time after
	// expiredTime and not after expireTime
	dealTime    time.Time
	expiredTime time.Time
	expireTime  time.Time
}

// Whether a deal at `now` would find the same.
func (self *extenderFeedPartitions) current(now time.Time) bool {
	return self.openCounts != nil &&
		len(self.openCounts) == ExtenderPartitionCount(self.openCount) &&
		(self.expiredTime.IsZero() || self.expiredTime.Before(now)) &&
		(self.expireTime.IsZero() || !self.expireTime.Before(now))
}

// Moves the times around the deal to an expiry, and reports whether it is
// before the deal.
func (self *extenderFeedPartitions) noteExpireTime(expireTime time.Time) (expired bool) {
	if expireTime.Before(self.dealTime) {
		if self.expiredTime.Before(expireTime) {
			self.expiredTime = expireTime
		}
		return true
	}
	if self.expireTime.IsZero() || expireTime.Before(self.expireTime) {
		self.expireTime = expireTime
	}
	return false
}

// The partition of a vantage: the one its hash names, or the next around the
// ring that holds a record (ExtenderPartitionMembers).
func (self *extenderFeedPartitions) vantagePartition(vantageSum uint64) int {
	partition := extenderPartitionIndex(vantageSum, len(self.openCounts))
	for offset := range self.openCounts {
		candidate := (partition + offset) % len(self.openCounts)
		if 0 < self.openCounts[candidate] {
			return candidate
		}
	}
	return partition
}

// Whether the feed may stream the record of `publicKey` to a subscriber at
// `vantage` (Q2): it is in the open tier and in the vantage's feed partition,
// as SampleRecords would place it now. A record outside the partition is as
// unseen on the stream as it is in the sample, so a subscriber that stays
// connected through a whole drip rotation still learns its partition and no
// more. A key the directory does not hold, or holds revoked, expired or
// gated, is not streamed.
func (self *ExtenderDirectory) OpenPartitionContains(vantage []byte, publicKey []byte) bool {
	keyHex := hex.EncodeToString(publicKey)
	vantageSum := extenderVantagePartitionSum(self.partitionSecret, ExtenderChannelFeed, vantage)
	now := self.settings.Now()

	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	keyRecord := self.keyHexRecords[keyHex]
	if keyRecord == nil {
		return false
	}
	if !self.feedPartitions.current(now) {
		self.feedPartitionDealWithLock(now)
		self.settleHeldWithLock()
	}
	return keyRecord.feedOpen &&
		self.feedPartitionOfWithLock(keyRecord) == self.feedPartitions.vantagePartition(vantageSum)
}

// The partition of one open record.
func (self *ExtenderDirectory) feedPartitionOfWithLock(keyRecord *extenderDirectoryRecord) int {
	if keyRecord.feedPartitionSum == 0 {
		keyRecord.feedPartitionSum = extenderRecordPartitionSum(self.partitionSecret, ExtenderChannelFeed, keyRecord.keyHex)
	}
	return extenderPartitionIndex(keyRecord.feedPartitionSum, len(self.feedPartitions.openCounts))
}

// Reads the whole open tier and deals it.
func (self *ExtenderDirectory) feedPartitionDealWithLock(now time.Time) {
	if self.openTierReadHook != nil {
		self.openTierReadHook()
	}
	self.feedPartitions = extenderFeedPartitions{
		dealTime: now,
	}
	for _, keyRecord := range self.keyHexRecords {
		keyRecord.feedOpen = self.feedPartitionTakesWithLock(keyRecord)
		if keyRecord.feedOpen {
			self.feedPartitions.openCount += 1
		}
	}
	self.feedPartitions.openCounts = make([]int, ExtenderPartitionCount(self.feedPartitions.openCount))
	for _, keyRecord := range self.keyHexRecords {
		if keyRecord.feedOpen {
			self.feedPartitions.openCounts[self.feedPartitionOfWithLock(keyRecord)] += 1
		}
	}
}

// Whether one record is dealt: it is in the open tier and has not expired by
// the time of the deal.
func (self *ExtenderDirectory) feedPartitionTakesWithLock(keyRecord *extenderDirectoryRecord) bool {
	if !self.keyRecordOpenWithLock(keyRecord) {
		return false
	}
	expireTime, expires := self.recordExpireTime(keyRecord.recordBody.ExpireTimeMs)
	return !expires || !self.feedPartitions.noteExpireTime(expireTime)
}

// Deals one record again after its record or its revocation changed.
func (self *ExtenderDirectory) feedPartitionUpdateWithLock(keyRecord *extenderDirectoryRecord) {
	if self.feedPartitions.openCounts == nil {
		return
	}
	self.feedPartitionRemoveWithLock(keyRecord)
	if self.feedPartitionTakesWithLock(keyRecord) {
		keyRecord.feedOpen = true
		self.feedPartitions.openCount += 1
		self.feedPartitions.openCounts[self.feedPartitionOfWithLock(keyRecord)] += 1
	}
}

// Takes one record out of its partition.
func (self *ExtenderDirectory) feedPartitionRemoveWithLock(keyRecord *extenderDirectoryRecord) {
	if self.feedPartitions.openCounts == nil || !keyRecord.feedOpen {
		return
	}
	keyRecord.feedOpen = false
	self.feedPartitions.openCount -= 1
	self.feedPartitions.openCounts[self.feedPartitionOfWithLock(keyRecord)] -= 1
}
