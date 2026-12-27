// Receive-ACK health corroboration follows accepted application packet offers
// through their original stats buckets.
package connect

import (
	"math"
	"slices"
	"sync/atomic"
	"time"
	"unsafe"
)

// Matches the destination projection of the raw IPv4 and IPv6 path maps. The
// stats window holds it twice a record, so it is packed.
type receiveAckDestination struct {
	ip       [16]byte
	port     uint16
	version  uint8
	protocol IpProtocol
}

// The key is independent of the source address and any borrowed packet bytes.
func receiveAckDestinationOf(path *IpPath) receiveAckDestination {
	destination := receiveAckDestination{port: uint16(path.DestinationPort), version: uint8(path.Version), protocol: path.Protocol}
	if path.Version == 4 {
		copy(destination.ip[:], path.DestinationIp.To4())
	} else {
		copy(destination.ip[:], path.DestinationIp.To16())
	}
	return destination
}

// The receive-ACK evidence of one distinct destination of the stats window: one
// record whatever number of buckets its offers were made in, so a destination
// that sends in every bucket of the window keeps one, not one a bucket. Its
// evidence is that of its buckets: an offer made in a bucket is evidence, from
// its admission and unless it retracts, until that bucket leaves the window.
// A bucket with an offer that kept its evidence outlasts every older one, so
// the newest such bucket stands for them all; only newer buckets' unresolved
// offers are counted apart. An offer may keep the record alive after it left
// the window, but no map and no other record. Channel stateLock guards all
// but the atomics, which the sources publish.
type receiveAckDestinationUse struct {
	// the newest bucket in which one of its offers started the receive clock
	securedBucketSerial atomic.Uint64
	// the newest bucket with an offer whose evidence stays, 0 for none
	retainedBucketSerial uint64
	// the newer buckets with admitted offers still unresolved, oldest first
	pendingBuckets []receiveAckPendingBucket
	// the exit's newest silence that left the destination without an answer
	// (receiveAckSilence)
	silence atomic.Uint64
	// the record left the window: its offers are evidence no more
	retired bool
}

// The admitted, unresolved offers of one destination in one bucket.
type receiveAckPendingBucket struct {
	bucketSerial uint64
	offerCount   int
}

// Bytes of a receiveAckPendingBucket, and the buckets a record's first slice
// holds, which its charge counts
// (MultiClientSettings.FlowReceiveAckDestinationByteCount).
const (
	receiveAckPendingBucketByteCount = ByteCount(unsafe.Sizeof(receiveAckPendingBucket{}))
	receiveAckPendingBucketMinCount  = 2
)

// Whether the destination has evidence in a bucket the window still holds.
func (self *receiveAckDestinationUse) evident(oldestBucketSerial uint64) bool {
	if oldestBucketSerial <= self.retainedBucketSerial {
		return true
	}
	n := len(self.pendingBuckets)
	return 0 < n && oldestBucketSerial <= self.pendingBuckets[n-1].bucketSerial
}

// An offer made in the bucket keeps its evidence for as long as the bucket is
// in the window, which settles every older bucket's offers.
func (self *receiveAckDestinationUse) retain(bucketSerial uint64) {
	self.retainedBucketSerial = max(self.retainedBucketSerial, bucketSerial)
	self.dropPendingThrough(self.retainedBucketSerial)
}

// Forgets the unresolved offers of the bucket and of every older one.
func (self *receiveAckDestinationUse) dropPendingThrough(bucketSerial uint64) {
	i := 0
	for i < len(self.pendingBuckets) && self.pendingBuckets[i].bucketSerial <= bucketSerial {
		i += 1
	}
	self.pendingBuckets = slices.Delete(self.pendingBuckets, 0, i)
}

// Resolves one of the bucket's offers as never written.
func (self *receiveAckDestinationUse) retract(bucketSerial uint64) {
	for i := range self.pendingBuckets {
		if pending := &self.pendingBuckets[i]; pending.bucketSerial == bucketSerial {
			if pending.offerCount -= 1; pending.offerCount <= 0 {
				self.pendingBuckets = slices.Delete(self.pendingBuckets, i, i+1)
			}
			return
		}
	}
}

// The receive clock of one raw event bucket: when the first of its offers that
// was admitted with irreversible source evidence was made. The origin is
// immutable, and the sources and admissions publish the least offset
// atomically. An offer keeps it alive after expiry, but not the bucket.
type receiveAckClock struct {
	startTime time.Time
	// the bucket's serial, here and not in each offer: an offer is part of the
	// parsedPacketGroup of every send
	bucketSerial       uint64
	firstSecuredOffset atomic.Uint64
}

// One original offer can complete before its admission call returns. The
// immutable destination record, bucket and clock are set before handoff, and
// stateLock orders the public return and completion. An offset starts at one
// so zero needs no observation. Disposition bits join source events with the
// public return.
type receiveAckOffer struct {
	use         *receiveAckDestinationUse
	clock       *receiveAckClock
	clockOffset uint64
	// what its write publishes for the destination, as if written when the
	// clock started; zero when it asks nothing new
	silence     receiveAckSilence
	disposition atomic.Uint32
	admitted    bool
	finished    bool
	unwritten   bool
}

const (
	receiveAckSourceDispatched uint32 = 1 << iota
	receiveAckClockAdmitted
	receiveAckClockSecured
	// a packet that asks (receiveAckAsks) was written
	receiveAckQuestionWritten
)

// The exit's silence toward one destination, in one word for the sources to
// publish: the serial of the exit's silence (receiveAckSilenceSerial) over how
// long before 2^32 ms into it the destination's first question was written. So
// the greater word is the later silence, or the earlier question of one.
type receiveAckSilence uint64

func newReceiveAckSilence(serial uint64, offset time.Duration) receiveAckSilence {
	return receiveAckSilence(serial<<32 | math.MaxUint32).after(offset)
}

// The same silence with its question written later by duration, rounded up.
func (self receiveAckSilence) after(duration time.Duration) receiveAckSilence {
	return self - min(receiveAckSilence(duration/time.Millisecond+1), self&math.MaxUint32)
}

func (self receiveAckSilence) serial() uint64 {
	return uint64(self >> 32)
}

// When the question was written, from the start of the exit's silence.
func (self receiveAckSilence) offset() time.Duration {
	return time.Duration(math.MaxUint32-uint32(self)) * time.Millisecond
}

// Whether the packet asks its destination for an answer. An empty TCP segment
// does not: the app sends one for each answer it gets, and the provider itself
// answers a keepalive, an older one not at all
// (ip_remote_multi_client_keepalive_answer.go). Neither does a ping, though it
// may get one: many hosts drop pings, and so does a provider without icmp. So a
// silent exit that is sent only those is not convicted no-receive-ack.
func receiveAckAsks(path *IpPath) bool {
	switch path.Protocol {
	case IpProtocolTcp:
		return path.Syn || 0 < path.TcpPayloadByteCount
	case IpProtocolIcmp:
		return false
	default:
		return true
	}
}

func publishGreatest(greatest *atomic.Uint64, value uint64) {
	for current := greatest.Load(); current < value; current = greatest.Load() {
		if greatest.CompareAndSwap(current, value) {
			return
		}
	}
}

// Only an admitted original with irreversible source evidence can start a
// mixed bucket's receive clock. Source callbacks may precede public return.
// The atomic minimum retains one offset per bucket and no packet or bucket.
func (self *receiveAckOffer) observeDisposition(flags uint32) {
	if self.clockOffset == 0 && self.silence == 0 {
		if flags&receiveAckSourceDispatched != 0 {
			self.disposition.Store(receiveAckSourceDispatched)
		}
		return
	}
	if self.disposition.Load()&flags == flags {
		return
	}
	previous := self.disposition.Or(flags)
	completes := func(ready uint32) bool {
		return previous&ready != ready && (previous|flags)&ready == ready
	}
	if self.silence != 0 && completes(receiveAckClockAdmitted|receiveAckQuestionWritten) {
		publishGreatest(&self.use.silence, uint64(self.silence.after(time.Since(self.clock.startTime))))
	}
	if self.clockOffset == 0 || !completes(receiveAckClockAdmitted|receiveAckClockSecured) {
		return
	}
	earliest := &self.clock.firstSecuredOffset
	for current := earliest.Load(); current == 0 || self.clockOffset < current; current = earliest.Load() {
		if earliest.CompareAndSwap(current, self.clockOffset) {
			break
		}
	}
	// after the clock: a later offer that sees its destination secured in the
	// bucket needs no clock of its own
	publishGreatest(&self.use.securedBucketSerial, self.clock.bucketSerial)
}

// A selected carrier accepted the original. A later missing peer ACK cannot
// retract that evidence or restart its clock.
func (self *receiveAckOffer) observeCarrierWrite(TransportType) {
	self.observeDisposition(receiveAckSourceDispatched | receiveAckClockSecured | receiveAckQuestionWritten)
}

// The provider consumes an empty reset as a terminal action on either a live
// or an absent TCP flow. Other TCP controls and payload keep their eligibility.
func terminalReceiveAckReset(path *IpPath) bool {
	return path.Protocol == IpProtocolTcp && path.Rst && !path.Syn && !path.Fin && path.TcpPayloadByteCount == 0
}

// A real nonempty window owns its receive clock. Bare classifier samples
// have no buckets and retain their historical clock.
func receiveAckOfferSince(stats *clientWindowStats) time.Time {
	if 0 < stats.bucketCount {
		return stats.firstReceiveAckOfferTime
	}
	return stats.firstSendNackTime
}

// Ordinary buckets keep the historical send clock. A bucket containing a
// terminal reset can start receive silence only with another eligible offer.
// An offer that started the clock was dispatched, so its evidence stays.
func (self *multiClientEventBucket) receiveAckOfferSinceWithLock() time.Time {
	if !self.terminalResetOffered {
		return self.sendNackTime
	}
	if clock := self.receiveAckClock; clock != nil {
		if offset := clock.firstSecuredOffset.Load(); offset != 0 {
			return clock.startTime.Add(time.Duration(offset - 1))
		}
	}
	return time.Time{}
}

// Called alongside offered-path accounting. A destination with irreversible
// evidence in this bucket needs no offer or additional admission lock.
//
// A destination new to the window is charged to the flows' ledger
// (MultiClientSettings.FlowReceiveAckDestinationByteCount) until the last
// bucket it sent in leaves; one the ledger refuses takes no offer, as one
// counted past the stats window's cap takes no path. The bucket is the
// channel's newest. asks is whether a packet of the offer asks for an answer.
func (self *multiClientEventBucket) prepareReceiveAckOfferWithLock(channel *multiClientChannel, path *IpPath, offer *receiveAckOffer, resetOnly bool, asks bool) {
	if resetOnly {
		self.terminalResetOffered = true
		return
	}
	if offer == nil {
		return
	}
	bucketSerial := channel.eventBucketSerial
	entry, added := channel.receiveAckDestinations.addEntry(receiveAckDestinationOf(path), bucketSerial, true)
	if added && !channel.reserveWindowStatsMemoryWithLock(channel.settings.FlowReceiveAckDestinationByteCount) {
		channel.receiveAckDestinations.removeNewest()
		return
	}
	use := &entry.value
	// The window convicts nothing while it holds a delivery, so a question in a
	// delivery's bucket can wait for the next: a flow that is being answered
	// takes no offer a packet.
	asks = asks && self.receiveAckCount <= 0 && (channel.receiveAckSilenceTime.IsZero() ||
		receiveAckSilence(use.silence.Load()).serial() != channel.receiveAckSilenceSerial)
	secured := bucketSerial <= use.securedBucketSerial.Load()
	if secured && bucketSerial <= use.retainedBucketSerial && !asks {
		return
	}
	if self.receiveAckClock == nil {
		self.receiveAckClock = &receiveAckClock{startTime: self.eventTime, bucketSerial: bucketSerial}
	}
	offer.use = use
	offer.clock = self.receiveAckClock
	if !secured {
		offer.clockOffset = uint64(self.eventTime.Sub(self.receiveAckClock.startTime)) + 1
	}
	if asks {
		if channel.receiveAckSilenceTime.IsZero() {
			channel.receiveAckSilenceSerial += 1
			channel.receiveAckSilenceTime = self.receiveAckClock.startTime
		}
		offer.silence = newReceiveAckSilence(channel.receiveAckSilenceSerial,
			self.receiveAckClock.startTime.Sub(channel.receiveAckSilenceTime))
	}
}

// Public success publishes the still-live offer. An inline unwritten terminal
// result cannot become evidence later, and this does not create a fresh bucket
// or extend raw event time.
func (self *multiClientChannel) admitReceiveAckOffer(offer *receiveAckOffer) {
	use := offer.use
	if use == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if offer.unwritten || !self.receiveAckOfferInWindowWithLock(offer) {
		return
	}
	offer.observeDisposition(receiveAckClockAdmitted)
	if offer.clock.bucketSerial <= use.retainedBucketSerial {
		return
	}
	if offer.finished {
		use.retain(offer.clock.bucketSerial)
	} else {
		offer.admitted = true
		self.addReceiveAckPendingWithLock(use, offer.clock.bucketSerial)
	}
}

// Terminal ambiguity keeps existing corroboration. Exact unwritten results
// retract only this original. A retained reliable prefix or a written NoAck
// prefix survives a joined result that only reports an unwritten suffix.
func (self *multiClientChannel) finishReceiveAckOffer(offer *receiveAckOffer, noAck bool, err error) {
	use := offer.use
	if use == nil {
		return
	}
	if err == nil {
		offer.observeDisposition(receiveAckClockSecured | receiveAckQuestionWritten)
	}
	unwritten := offer.disposition.Load()&receiveAckSourceDispatched == 0 && receiveAckTransferUnwritten(err, noAck)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.receiveAckOfferInWindowWithLock(offer) || offer.clock.bucketSerial <= use.retainedBucketSerial {
		return
	}
	if !offer.admitted {
		offer.finished, offer.unwritten = true, unwritten
		return
	}
	if unwritten {
		use.retract(offer.clock.bucketSerial)
	} else {
		use.retain(offer.clock.bucketSerial)
	}
}

// Whether the offer can still be evidence: the window holds its bucket and its
// destination's record.
func (self *multiClientChannel) receiveAckOfferInWindowWithLock(offer *receiveAckOffer) bool {
	return !offer.use.retired && self.oldestEventBucketSerialWithLock() <= offer.clock.bucketSerial
}

// Counts one more unresolved offer of the destination in the bucket. Buckets
// that left the window go first. A record with unresolved offers in many
// buckets, as every destination of a silent exit has, holds a longer slice,
// charged as it grows; when the ledger cannot fund it, the oldest bucket,
// whose evidence leaves the window first, makes the room.
func (self *multiClientChannel) addReceiveAckPendingWithLock(use *receiveAckDestinationUse, bucketSerial uint64) {
	if oldestBucketSerial := self.oldestEventBucketSerialWithLock(); 0 < oldestBucketSerial {
		use.dropPendingThrough(oldestBucketSerial - 1)
	}
	// an offer may be admitted after a newer bucket's
	i := len(use.pendingBuckets)
	for 0 < i && bucketSerial < use.pendingBuckets[i-1].bucketSerial {
		i -= 1
	}
	if 0 < i && use.pendingBuckets[i-1].bucketSerial == bucketSerial {
		use.pendingBuckets[i-1].offerCount += 1
		return
	}
	if n := cap(use.pendingBuckets); len(use.pendingBuckets) == n {
		grownCount := max(receiveAckPendingBucketMinCount, 2*n)
		if n == 0 || self.reserveWindowStatsMemoryWithLock(ByteCount(grownCount-n)*receiveAckPendingBucketByteCount) {
			grown := make([]receiveAckPendingBucket, n, grownCount)
			copy(grown, use.pendingBuckets)
			use.pendingBuckets = grown
		} else if i == 0 {
			// older than every bucket it would displace
			return
		} else {
			use.pendingBuckets = slices.Delete(use.pendingBuckets, 0, 1)
			i -= 1
		}
	}
	use.pendingBuckets = slices.Insert(use.pendingBuckets, i, receiveAckPendingBucket{
		bucketSerial: bucketSerial,
		offerCount:   1,
	})
}

// What a destination's record holds in the flows' ledger.
func (self *multiClientChannel) receiveAckDestinationByteCount(use *receiveAckDestinationUse) ByteCount {
	return self.settings.FlowReceiveAckDestinationByteCount +
		ByteCount(max(0, cap(use.pendingBuckets)-receiveAckPendingBucketMinCount))*receiveAckPendingBucketByteCount
}

// Ends the evidence of a record that left the window, and its charge.
func (self *multiClientChannel) retireReceiveAckDestinationWithLock(use *receiveAckDestinationUse) {
	use.retired = true
	self.releaseWindowStatsMemoryWithLock(self.receiveAckDestinationByteCount(use))
	use.pendingBuckets = nil
}

// The distinct destinations with evidence in the window.
func (self *multiClientChannel) receiveAckDestinationCountWithLock() int {
	oldestBucketSerial := self.oldestEventBucketSerialWithLock()
	count := 0
	for entry := self.receiveAckDestinations.newest; entry != nil; entry = entry.older {
		if entry.value.evident(oldestBucketSerial) {
			count += 1
		}
	}
	return count
}

// How many of the window's destinations the exit has left without an answer for
// the whole of duration: a question to each was written that long ago
// (receiveAckAsks), and the exit has delivered nothing since.
func (self *multiClientChannel) receiveAckSilentDestinationCount(now time.Time, duration time.Duration) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.receiveAckSilenceTime.IsZero() {
		return 0
	}
	oldestBucketSerial := self.oldestEventBucketSerialWithLock()
	count := 0
	for entry := self.receiveAckDestinations.newest; entry != nil; entry = entry.older {
		silence := receiveAckSilence(entry.value.silence.Load())
		if silence.serial() == self.receiveAckSilenceSerial && entry.value.evident(oldestBucketSerial) &&
			duration <= now.Sub(self.receiveAckSilenceTime)-silence.offset() {
			count += 1
		}
	}
	return count
}

// Judges one pass. The stats window alone convicts no-receive-ack once its
// oldest unanswered send is as old as receiveTimeout and it holds sends to as
// many destinations as the bar needs, so a destination asked a moment ago can
// complete the bar on another's clock. The verdict is therefore withheld until
// that many of the window's destinations have each been silent for the whole of
// receiveTimeout.
//
// Withholding is all this adds. windowReason is the window's own verdict: the
// pass is evidence of shared fate by it, and a benched exit stays benched by
// it. So a pass that convicts, benches or stamps would have done so on the
// window alone, and one that is held there is held here. The other verdicts
// are untouched, and judge the exit by themselves while this one is withheld.
//
// The cost: an exit silent to everything is convicted one receiveTimeout after
// the last destination the bar needs was asked, and only if the window still
// holds the others. If each was asked once, far apart, and never again, this
// verdict does not remove it: the resize pass or another verdict has to.
func (self *multiClientChannel) blackholeReason(
	now time.Time,
	windowStats *clientWindowStats,
	blackholeTimeout time.Duration,
	receiveTimeout time.Duration,
	connectTimeout time.Duration,
	gates blackholeGates,
) (reason blackholeReason, windowReason blackholeReason, held blackholeReason) {
	windowReason, held = blackholeReasonFromStats(now, windowStats, blackholeTimeout, receiveTimeout, connectTimeout, gates)
	reason = windowReason
	if windowReason == blackholeNoReceiveAck && 1 < gates.minReceiveAckDestinations &&
		self.receiveAckSilentDestinationCount(now, receiveTimeout) < gates.minReceiveAckDestinations {
		gates.noReceiveAckWithheld = true
		reason, _ = blackholeReasonFromStats(now, windowStats, blackholeTimeout, receiveTimeout, connectTimeout, gates)
	}
	return
}

// Physical carrier acceptance precedes completion, including per-chunk
// writes. Multiplex the same existing callback to preserve attribution.
func (self *parsedPacketGroup) observeReceiveAckNoAckRouteWrite(transportType TransportType) {
	self.receiveAckOffer.observeCarrierWrite(transportType)
	if attribution := self.transportAttribution; attribution != nil {
		attribution.observe(transportType)
	}
}

// A generic admission or structural error may describe retained bytes. Every
// reported failure must carry exact local proof before retraction is allowed.
// A NoAck route timeout describes its terminal write with no accepting carrier.
func receiveAckTransferUnwritten(err error, noAck bool) bool {
	if err == errSendPackExpiredUnwritten || noAck && err == errTransferRouteWriteTimeout {
		return true
	}
	switch err := err.(type) {
	case *sendPackUnwrittenError, *sendGroupCapacityError:
		return true
	case interface{ Unwrap() []error }:
		causes := err.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !receiveAckTransferUnwritten(cause, noAck) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return receiveAckTransferUnwritten(err.Unwrap(), noAck)
	default:
		return false
	}
}
