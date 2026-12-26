package connect

// cellular_link_model_test.go -- a deterministic model of a slow cellular
// access link, the device's link under the cellular suite (cellular_test.go)
// and any in-process test that judges a client timeout, fallback or stall rule
// against a real slow cell connection. Time is synctest's, and every loss,
// jitter and wake-up is drawn from a fixed seed.
//
// The profiles are the cellular-1210 link emulation's, set from the field
// reports and the code review of 2026-12-10:
//
//   - poor LTE: a 300 ms round trip ± 100 ms, 3% random loss, 2 Mbit/s down
//     and 0.5 Mbit/s up, MTU 1380, a 500 ms radio queue;
//   - very poor: 800 ms ± 300 ms, about 8% bursty loss (a Gilbert-Elliott
//     chain), 0.5 Mbit/s each way, MTU 1280, a 2 s radio queue.
//
// A test adds the conditions of its case to a profile or to the link: a
// two-way blackout (a fade, every route still registered), a no-route outage
// (a handover's re-dial, which ends every connection on the link), a silent
// NAT rebind (every connection made before it black-holed, new ones fine), a
// radio that sleeps after 5 s idle and wakes in 1-2 s, udp blocked or
// throttled, and tcp blocked.
//
// The model. Each direction is one FIFO radio queue: a packet waits for the
// packets before it at the direction's rate, then crosses in half the round
// trip plus a jitter of up to half the round trip's, which never reorders
// packets. A packet that would wait longer than the radio's queue for the
// packets ahead of it is dropped. A sleeping radio holds the packets sent while
// it wakes, and the one that woke it keeps it awake for its idle time.
// Loss is per packet: independent, or by the state of a two-state chain that
// steps every 20 ms. The chain runs along a train, the run of packets one
// sender puts on the air back to back (cellularTrain): it starts in its
// long-run state and steps every 20 ms of the train's air time, so a burst
// takes the packets of a train together, and trains meet bursts of their own.
// A sender is a stream, a udp flow, a control message or a dial's handshake.
// Three carriers ride the link:
//
//   - a tcp stream (cellularLink.relayStream, cellularLink.dialStream): its
//     bytes cross in segments of the MTU, a lost segment is sent again after
//     the retransmission timeout, doubling per attempt, and the bytes arrive
//     in order, so a loss holds everything behind it. The stream sends all it
//     is given at once, so a transfer larger than the radio's queue overflows
//     it and collapses into timeouts, which no real sender does: such a
//     transfer needs the profile's congestionWindow;
//   - the frames a window client exchanges with the platform over its h1
//     transport, which is such a stream (cellularFrameLink);
//   - udp datagrams, h3's, which a loss drops (cellularLink.datagramShape).
//
// Determinism. A seed means the same losses for the same packets in every
// run. A packet's loss and jitter, and the wake-up it starts, are drawn by
// what the packet is and its attempt, and its burst state by its train, named
// by the train's first packet, and its place in it; never by the link's
// clock, by the queue it waits in, by the order the bubble's goroutines run
// in, or by another sender's traffic:
//
//   - a window client's frame is named by what it carries, its messages'
//     types and its ip packets' flows, flags and payloads, without the ids and
//     counters a run mints, and by how many frames that carried the same
//     crossed its stream before it (cellularLink.relayFrames);
//   - a chunk of a byte stream by its order among the stream's writes
//     (cellularLink.pumpStream);
//   - a control message by the name its caller gives it, a dial's SYN and
//     SYN-ACK by the dial's stream, and a datagram by its flow and its order
//     on the flow;
//   - an attempt by how many times tcp sent the segment before;
//   - the packets a stream sends at one instant by an order of their own
//     (relayStream).
//
// The scheduling still decides which packets a run sends, and when: a run
// whose client sends other frames meets other draws for them, a packet that
// leaves in a train with other frames than in another run meets another burst
// there, and the queue's drops and a packet's arrival follow the traffic
// around it. A burst needs the packets it takes together to share a draw, so
// this is the least a packet's company can count. What a test sets on the
// link, a fade, an outage or a rebind, acts on whatever is on the air at that
// instant. Every id and address is synthetic.

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net"
	"slices"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/quic-go/v2026/testutils/simnet"
)

// One direction of the device's link.
type cellularDirection int

const (
	// from the device
	cellularUp cellularDirection = iota
	// to the device
	cellularDown
)

func (self cellularDirection) String() string {
	if self == cellularUp {
		return "up"
	}
	return "down"
}

// A two-state burst loss chain (Gilbert-Elliott), stepped once per slot.
type cellularBurstLoss struct {
	slot      time.Duration
	goodToBad float64
	badToGood float64
	goodLoss  float64
	badLoss   float64
}

// The long-run share of packets lost.
func (self *cellularBurstLoss) meanLoss() float64 {
	bad := self.goodToBad / (self.goodToBad + self.badToGood)
	return (1-bad)*self.goodLoss + bad*self.badLoss
}

// What udp meets beyond the radio.
type cellularUdpPolicy int

const (
	cellularUdpPass cellularUdpPolicy = iota
	// a carrier that drops every datagram: quic never completes
	cellularUdpBlocked
	// a carrier that polices udp to a trickle (udpThrottleBitsPerSecond)
	cellularUdpThrottled
)

// What tcp meets beyond the radio.
type cellularTcpPolicy int

const (
	cellularTcpPass cellularTcpPolicy = iota
	// a carrier that drops every segment: no tcp dial completes
	cellularTcpBlocked
)

// A cellular access link's shape. Each value is a test's literal.
type cellularLinkProfile struct {
	name string
	// the round trip, and how far it strays either way: half of the stray in
	// each direction
	rtt       time.Duration
	rttJitter time.Duration
	// the radio's rates; a packet waits for the ones before it at its
	// direction's rate
	downBitsPerSecond int64
	upBitsPerSecond   int64
	mtu               int
	// independent per packet; burst, when set, decides instead
	loss  float64
	burst *cellularBurstLoss
	// the radio's buffer, as a wait: a packet that would wait longer for the
	// packets ahead of it is dropped; a wake-up's wait does not count
	queue time.Duration
	// the radio sleeps after this long with no packet either way, and the
	// next packet waits wakeMin..wakeMax for it to wake; zero never sleeps
	wakeIdle time.Duration
	wakeMin  time.Duration
	wakeMax  time.Duration
	udp      cellularUdpPolicy
	// the policer's rate for cellularUdpThrottled
	udpThrottleBitsPerSecond int64
	tcp                      cellularTcpPolicy
	// tcp streams have a congestion window (relayStream), so a transfer larger
	// than the radio's queue does not overflow it; without one a stream sends
	// all it is given at once
	congestionWindow bool
}

// Poor LTE (cellular-1210 repro.md §3, profile a).
func cellularPoorLte() cellularLinkProfile {
	return cellularLinkProfile{
		name:              "poor lte",
		rtt:               300 * time.Millisecond,
		rttJitter:         100 * time.Millisecond,
		downBitsPerSecond: 2 * 1000 * 1000,
		upBitsPerSecond:   500 * 1000,
		mtu:               1380,
		loss:              0.03,
		queue:             500 * time.Millisecond,
	}
}

// Very poor, a phone on one bar (repro.md §3, profile b): the chain is bad
// for a mean 80 ms at a time and loses 65% then, 1% otherwise, about 8% in
// all.
func cellularVeryPoor() cellularLinkProfile {
	return cellularLinkProfile{
		name:              "very poor",
		rtt:               800 * time.Millisecond,
		rttJitter:         300 * time.Millisecond,
		downBitsPerSecond: 500 * 1000,
		upBitsPerSecond:   500 * 1000,
		mtu:               1280,
		burst: &cellularBurstLoss{
			slot:      20 * time.Millisecond,
			goodToBad: 0.03,
			badToGood: 0.25,
			goodLoss:  0.01,
			badLoss:   0.65,
		},
		queue: 2 * time.Second,
	}
}

// The two profiles every cellular case runs on.
func cellularProfiles() []cellularLinkProfile {
	return []cellularLinkProfile{cellularPoorLte(), cellularVeryPoor()}
}

// The profile with a radio that sleeps after 5 s idle and takes 1-2 s to
// wake, as an LTE or 5G radio drops to idle when its inactivity timer runs
// out.
func (self cellularLinkProfile) withRadioWake() cellularLinkProfile {
	self.name += ", radio sleeps"
	self.wakeIdle = 5 * time.Second
	self.wakeMin = time.Second
	self.wakeMax = 2 * time.Second
	return self
}

// The profile on a carrier that drops or polices udp.
func (self cellularLinkProfile) withUdp(policy cellularUdpPolicy) cellularLinkProfile {
	self.udp = policy
	switch policy {
	case cellularUdpBlocked:
		self.name += ", udp blocked"
	case cellularUdpThrottled:
		self.name += ", udp throttled"
		self.udpThrottleBitsPerSecond = 16 * 1000
	}
	return self
}

// The profile on a carrier that drops tcp.
func (self cellularLinkProfile) withTcp(policy cellularTcpPolicy) cellularLinkProfile {
	self.tcp = policy
	if policy == cellularTcpBlocked {
		self.name += ", tcp blocked"
	}
	return self
}

// The profile with its round trip, jitter, rates, MTU and queue, and no random
// loss: only a condition the test sets, such as an outage, loses a packet.
func (self cellularLinkProfile) withoutRandomLoss() cellularLinkProfile {
	self.name += ", no random loss"
	self.loss = 0
	self.burst = nil
	return self
}

// The tcp retransmission timeout at the profile's round trip: the smoothed
// round trip plus four times its variation, at least Linux's 200 ms.
func (self cellularLinkProfile) retransmitTimeout() time.Duration {
	return max(200*time.Millisecond, self.rtt+4*(self.rttJitter/2))
}

// The rate of a direction, in bits per second.
func (self cellularLinkProfile) rate(direction cellularDirection) int64 {
	if direction == cellularUp {
		return self.upBitsPerSecond
	}
	return self.downBitsPerSecond
}

// Header bytes of each tcp segment and each udp datagram on the air.
const (
	cellularTcpHeaderByteCount = 40
	cellularUdpHeaderByteCount = 28
)

// The longest a retransmission timeout grows to.
const cellularMaxRetransmitTimeout = 60 * time.Second

// Linux's initial retransmission timeout, which a lost SYN waits.
const cellularSynRetransmitTimeout = time.Second

// A uniform draw in [0, 1), fixed by the seed and the key. A keyed hash
// rather than a seeded generator's sequence, so the bubble's scheduling never
// changes a draw (the file comment); deterministic on purpose, which is why a
// test owns it.
func cellularDraw(seed uint64, key ...uint64) float64 {
	h := cellularMix(seed)
	for _, k := range key {
		h = cellularMix(h ^ cellularMix(k))
	}
	return math.Ldexp(float64(h>>11), -53)
}

// splitmix64's finalizer.
func cellularMix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// A stable key for a label.
func cellularLabelKey(label string) uint64 {
	h := fnv.New64a()
	io.WriteString(h, label)
	return h.Sum64()
}

// What each draw decides, so two decisions about one packet never share one.
const (
	cellularDrawLoss uint64 = iota + 1
	cellularDrawJitter
	cellularDrawBurst
	cellularDrawWake
	cellularDrawBurstStart
	cellularDrawBurstPhase
)

// A packet on the air, as the link's draws know it (the file comment,
// Determinism).
type cellularAirPacket struct {
	// what the packet is, and its attempt: its loss and jitter draws, and the
	// wake-up it starts
	key uint64
	// the train it leaves in (cellularTrain), which names the train's burst
	// chain, and when its last bit leaves, in the train's air time
	train   uint64
	trainAt time.Duration
}

// A packet that leaves alone: a train of its own.
func cellularLonePacket(key uint64) cellularAirPacket {
	return cellularAirPacket{key: key, train: key}
}

// The key of one attempt to send one segment of one chunk of a stream, the
// chunk named on the stream by chunkKey.
func cellularSegmentKey(streamKey uint64, chunkKey uint64, segment int, attempt int) uint64 {
	return cellularMix(streamKey ^ cellularMix(chunkKey^cellularMix(uint64(segment)<<20|uint64(attempt))))
}

// One sender's trains: the runs of packets it puts on the air back to back,
// each packet sent before the sender's own earlier ones have left the air.
// The air is the sender's alone here, so another sender's traffic never moves
// a train. A train is named by its first packet, and a packet's place in it is
// the air time of the train's packets up to its own last bit. Not safe for
// concurrent use.
type cellularTrain struct {
	started bool
	key     uint64
	startAt time.Time
	// when the train's packets so far have left the air
	busyUntil time.Time
}

// The packet of key, byteCount bytes, that the sender puts on the air in
// direction at now: in the train while the sender's earlier packets are still
// on the air, or back to back with them, and first in a new train after a gap.
func (self *cellularTrain) packet(link *cellularLink, direction cellularDirection, key uint64, byteCount int, now time.Time) cellularAirPacket {
	if !self.started || now.After(self.busyUntil) {
		self.started = true
		self.key = key
		self.startAt = now
		self.busyUntil = now
	}
	self.busyUntil = self.busyUntil.Add(link.airTime(direction, byteCount))
	return cellularAirPacket{key: key, train: self.key, trainAt: self.busyUntil.Sub(self.startAt)}
}

// One device's access link: a profile, a seed, and the conditions a test
// sets on it. Safe for concurrent use.
type cellularLink struct {
	ctx     context.Context
	profile cellularLinkProfile
	seed    uint64
	// when the link was made, the zero of a test's own schedule on it
	origin time.Time

	stateLock sync.Mutex
	// per direction: when the radio's queue drains, and the last arrival, which
	// no later packet overtakes
	queueFreeAt [2]time.Time
	lastArrival [2]time.Time
	// the radio: when it last carried a packet either way, when a wake-up
	// that began ends, and how many began
	radioActiveAt time.Time
	radioAwakeAt  time.Time
	wakeCount     uint64
	// the content key of each pack the link carried, by its message id, which
	// names an ack by the pack it acknowledges (frameContentKey)
	packContentKeys map[string]uint64
	// a fade: every packet either way is lost, every route stays
	blackout bool
	// a handover's re-dial: every connection ended, and dials refused
	routesDown bool
	// silent NAT rebinds so far: a stream made before the last is black
	rebindCount int
	// per udp flow and direction, the datagrams so far, and their trains
	datagramCounts map[string]uint64
	datagramTrains map[string]*cellularTrain
	// the datagrams dropped as larger than the MTU, in order
	oversizeDatagrams []cellularOversizeDatagram
	// the udp policer's next free instant
	udpPolicerFreeAt time.Time
	// closed and replaced at every change of the conditions
	changed chan struct{}
	// open streams, which a route outage ends
	streams map[*cellularStreamConn]bool
}

// A datagram the link dropped as larger than its MTU.
type cellularOversizeDatagram struct {
	droppedAt time.Time
	direction cellularDirection
	// on the air, its udp and ip headers included
	byteCount int
}

// A link with the profile, drawing from seed. Call inside the bubble; its
// streams end with ctx.
func newCellularLink(ctx context.Context, profile cellularLinkProfile, seed uint64) *cellularLink {
	return &cellularLink{
		ctx:             ctx,
		profile:         profile,
		seed:            seed,
		origin:          time.Now(),
		packContentKeys: map[string]uint64{},
		datagramCounts:  map[string]uint64{},
		datagramTrains:  map[string]*cellularTrain{},
		changed:         make(chan struct{}),
		streams:         map[*cellularStreamConn]bool{},
	}
}

// Called with stateLock.
func (self *cellularLink) notifyWithLock() {
	close(self.changed)
	self.changed = make(chan struct{})
}

// The conditions a stream made at rebind count rebindCount meets now: black
// (nothing crosses), broken (its connection ended), and the channel that
// closes at the next change.
func (self *cellularLink) streamState(rebindCount int) (black bool, broken bool, changed <-chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.blackout || rebindCount < self.rebindCount, self.routesDown, self.changed
}

// Starts or ends a fade: every packet either way is lost while it lasts, and
// every connection and route stays.
func (self *cellularLink) setBlackout(blackout bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.blackout = blackout
	self.notifyWithLock()
}

// Starts or ends a handover's re-dial: the link is black, every connection on
// it ends, and a dial is refused for want of a route until it ends.
func (self *cellularLink) setRoutesDown(down bool) {
	streams := func() []*cellularStreamConn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.routesDown = down
		self.blackout = down
		self.notifyWithLock()
		if !down {
			return nil
		}
		streams := []*cellularStreamConn{}
		for stream := range self.streams {
			streams = append(streams, stream)
		}
		return streams
	}()
	for _, stream := range streams {
		stream.Close()
	}
}

// A silent NAT rebind: every stream made before now is black from now on, as
// its packets reach a mapping the carrier dropped, and nothing tells the
// device. Streams made after it cross.
func (self *cellularLink) rebind() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.rebindCount += 1
	self.notifyWithLock()
}

// The rebind count new streams start at.
func (self *cellularLink) currentRebindCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.rebindCount
}

// The loss of the packet: the profile's, or its burst chain's where the
// packet leaves its train. The chain of a train starts in its long-run state
// at a phase of its first slot, both drawn by the train, and steps once a slot
// of the train's air time, so its states keep the chain's statistics and are
// fixed by the train alone.
func (self *cellularLink) loss(packet cellularAirPacket) float64 {
	burst := self.profile.burst
	if burst == nil {
		return self.profile.loss
	}
	phase := time.Duration(cellularDraw(self.seed, cellularDrawBurstPhase, packet.train) * float64(burst.slot))
	slot := max(0, int((phase+packet.trainAt)/burst.slot))
	bad := cellularDraw(self.seed, cellularDrawBurstStart, packet.train) < burst.goodToBad/(burst.goodToBad+burst.badToGood)
	for n := 1; n <= slot; n += 1 {
		draw := cellularDraw(self.seed, cellularDrawBurst, packet.train, uint64(n))
		if bad {
			bad = burst.badToGood <= draw
		} else {
			bad = draw < burst.goodToBad
		}
	}
	if bad {
		return burst.badLoss
	}
	return burst.goodLoss
}

// The air time of byteCount bytes in direction.
func (self *cellularLink) airTime(direction cellularDirection, byteCount int) time.Duration {
	return time.Duration(int64(byteCount) * 8 * int64(time.Second) / self.profile.rate(direction))
}

// Puts one packet of byteCount bytes on the air in direction at now: when its
// last bit reaches the far end, and whether it was lost there. A packet the
// radio's queue cannot hold is lost at once.
func (self *cellularLink) transmit(direction cellularDirection, byteCount int, packet cellularAirPacket, now time.Time) (time.Time, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	profile := &self.profile
	// when the radio can carry the packet: now, or once it woke
	ready := now
	if 0 < profile.wakeIdle {
		// a radio idle for its inactivity timer sleeps, and its next packet
		// waits for it to wake, for as long as that packet draws
		if !now.Before(self.radioAwakeAt) && profile.wakeIdle <= now.Sub(self.radioActiveAt) {
			span := float64(profile.wakeMax - profile.wakeMin)
			wake := profile.wakeMin + time.Duration(span*cellularDraw(self.seed, cellularDrawWake, packet.key))
			self.wakeCount += 1
			self.radioAwakeAt = now.Add(wake)
		}
		if ready.Before(self.radioAwakeAt) {
			ready = self.radioAwakeAt
		}
	}
	start := ready
	if start.Before(self.queueFreeAt[direction]) {
		start = self.queueFreeAt[direction]
	}
	// a packet is dropped when the packets ahead of it would hold it longer
	// than the queue; a wake-up's wait fills no queue, as the modem holds the
	// packet through the radio's connection setup
	if 0 < profile.queue && profile.queue < start.Sub(ready) {
		return now, true
	}
	end := start.Add(self.airTime(direction, byteCount))
	self.queueFreeAt[direction] = end
	lost := cellularDraw(self.seed, cellularDrawLoss, packet.key) < self.loss(packet)
	stray := time.Duration((2*cellularDraw(self.seed, cellularDrawJitter, packet.key) - 1) * float64(profile.rttJitter/2))
	arrival := end.Add(profile.rtt/2 + stray)
	if arrival.Before(self.lastArrival[direction]) {
		arrival = self.lastArrival[direction]
	}
	if !lost {
		self.lastArrival[direction] = arrival
	}
	if self.radioActiveAt.Before(arrival) {
		self.radioActiveAt = arrival
	}
	return arrival, lost
}

// Carries in's chunks to out over the link in direction as a tcp stream
// does (the file comment): the segments of each chunk, the chunk's bytes and
// overhead cut at the MTU, cross the radio; a lost segment is sent again after
// the retransmission timeout, doubling per attempt; and chunks are delivered in
// order, each once all its segments arrived. While the stream is black every
// attempt is lost, and a segment still on the air when it turns black is lost
// with it. Once the stream is broken every chunk on it, and every chunk that
// enters it, is released. name gives each chunk that enters its key on the
// stream, what the chunk is (the file comment, Determinism), and is called in
// the order the chunks enter.
//
// With the profile's congestionWindow a chunk enters only while the bytes that
// entered and are not acknowledged, half a round trip after their delivery, are
// fewer than the window. The window starts at ten segments, also after an idle
// retransmission timeout, grows by each acknowledged byte, and ends at what the
// path and half of the radio's queue hold. Segments leave at the radio's rate,
// and one lost for the first time is sent again after a round trip, when the
// acknowledgements of those behind it tell. A loss does not shrink the window.
//
// The stream is one sender (cellularTrain). What it sends at an instant goes
// on the air a nanosecond later, once the bubble has run everything else of
// that instant, so every chunk that entered at the instant is in; its packets
// take their places in the stream's train in an order of their own, older
// chunks first and then by key, not in the order the bubble's goroutines
// happened to run. Owns each chunk until out takes it. Returns at ctx's end,
// or once in is closed and every chunk was delivered.
func (self *cellularLink) relayStream(
	ctx context.Context,
	stream string,
	direction cellularDirection,
	rebindCount int,
	overhead int,
	name func(bytes []byte) uint64,
	in <-chan []byte,
	out chan<- []byte,
	release func([]byte),
) {
	type segment struct {
		byteCount  int
		attempt    int
		nextAt     time.Time
		sentAt     time.Time
		arrived    bool
		arrivalAt  time.Time
		retransmit time.Duration
	}
	type chunk struct {
		bytes     []byte
		key       uint64
		enteredAt time.Time
		segments  []*segment
	}
	// one attempt at one segment, in a pass that puts it on the air
	type attempt struct {
		chunk   *chunk
		index   int
		segment *segment
		packet  cellularAirPacket
	}
	streamKey := cellularLabelKey(stream + "/" + direction.String())
	mss := self.profile.mtu - cellularTcpHeaderByteCount
	retransmitTimeout := self.profile.retransmitTimeout()
	train := &cellularTrain{}
	const initialWindowSegmentCount = 10
	initialWindow := initialWindowSegmentCount * self.profile.mtu
	maxWindow := max(initialWindow, int(self.profile.rate(direction)/8*(self.profile.rtt+self.profile.queue/2).Microseconds()/1000/1000))
	window := initialWindow
	unacknowledged := 0
	// the delivered chunks whose acknowledgements are on their way, in order
	type acknowledgement struct {
		at        time.Time
		byteCount int
	}
	var acknowledgements []acknowledgement
	// when the last chunk entered, and when its last segment has left
	enteredLastAt := time.Now()
	pacedUntil := enteredLastAt
	var inflight []*chunk
	releaseAll := func() {
		for _, c := range inflight {
			release(c.bytes)
		}
		inflight = nil
	}
	defer releaseAll()
	wasBlack := false
	inOpen := true
	for {
		black, broken, changed := self.streamState(rebindCount)
		if broken {
			releaseAll()
			window = initialWindow
			unacknowledged = 0
			acknowledgements = nil
		}
		now := time.Now()
		if black && !wasBlack {
			// what was still on the air is lost with the link
			for _, c := range inflight {
				for _, s := range c.segments {
					if s.arrived && now.Before(s.arrivalAt) {
						s.arrived = false
						s.nextAt = s.sentAt.Add(s.retransmit)
						s.retransmit = min(2*s.retransmit, cellularMaxRetransmitTimeout)
						s.attempt += 1
					}
				}
			}
		}
		wasBlack = black
		// every attempt due before now, lost while black
		attempts := []*attempt{}
		for _, c := range inflight {
			for i, s := range c.segments {
				if !s.arrived && now.After(s.nextAt) {
					attempts = append(attempts, &attempt{chunk: c, index: i, segment: s})
				}
			}
		}
		if !black {
			order := slices.Clone(attempts)
			slices.SortStableFunc(order, func(a *attempt, b *attempt) int {
				if c := a.chunk.enteredAt.Compare(b.chunk.enteredAt); c != 0 {
					return c
				}
				return cmp.Compare(a.chunk.key, b.chunk.key)
			})
			for _, a := range order {
				a.packet = train.packet(self, direction, cellularSegmentKey(streamKey, a.chunk.key, a.index, a.segment.attempt), a.segment.byteCount, now)
			}
		}
		// on the air in the stream's order
		for _, a := range attempts {
			s := a.segment
			lost := true
			s.sentAt = now
			if !black {
				s.arrivalAt, lost = self.transmit(direction, s.byteCount, a.packet, now)
			}
			if lost {
				// the sender learns of the loss one timeout after it sent
				if self.profile.congestionWindow && s.attempt == 0 {
					s.nextAt = now.Add(self.profile.rtt + self.profile.rttJitter/2)
				} else {
					s.nextAt = now.Add(s.retransmit)
					s.retransmit = min(2*s.retransmit, cellularMaxRetransmitTimeout)
				}
				s.attempt += 1
			} else {
				s.arrived = true
			}
		}
		if !inOpen && len(inflight) == 0 {
			return
		}
		var next []byte
		// out owns next once it took it
		var deliveredByteCount int
		var send chan<- []byte
		var wake time.Time
		if 0 < len(inflight) {
			head := inflight[0]
			deliverAt := time.Time{}
			complete := true
			for _, s := range head.segments {
				if !s.arrived {
					complete = false
				} else if deliverAt.Before(s.arrivalAt) {
					deliverAt = s.arrivalAt
				}
			}
			if complete {
				if now.Before(deliverAt) {
					wake = deliverAt
				} else {
					next, send = head.bytes, out
					deliveredByteCount = len(head.bytes)
				}
			}
		}
		for _, c := range inflight {
			for _, s := range c.segments {
				// on the air a nanosecond after it is due
				if dueAt := s.nextAt.Add(time.Nanosecond); !s.arrived && (wake.IsZero() || dueAt.Before(wake)) {
					wake = dueAt
				}
			}
		}
		for 0 < len(acknowledgements) && !now.Before(acknowledgements[0].at) {
			unacknowledged -= acknowledgements[0].byteCount
			window = min(window+acknowledgements[0].byteCount, maxWindow)
			acknowledgements = acknowledgements[1:]
		}
		if 0 < len(acknowledgements) && (wake.IsZero() || acknowledgements[0].at.Before(wake)) {
			wake = acknowledgements[0].at
		}
		var due <-chan time.Time
		if !wake.IsZero() {
			due = time.After(wake.Sub(now))
		}
		var receive <-chan []byte
		if inOpen && (!self.profile.congestionWindow || unacknowledged < window) {
			receive = in
		}
		select {
		case <-ctx.Done():
			return
		case bytes, ok := <-receive:
			if !ok {
				inOpen = false
				continue
			}
			if broken {
				release(bytes)
				continue
			}
			// the loop's now is from before its wait
			enteredAt := time.Now()
			c := &chunk{bytes: bytes, key: name(bytes), enteredAt: enteredAt}
			if self.profile.congestionWindow {
				if unacknowledged == 0 && retransmitTimeout <= enteredAt.Sub(enteredLastAt) {
					window = initialWindow
				}
				unacknowledged += len(bytes)
				enteredLastAt = enteredAt
			}
			remaining := len(bytes) + overhead
			for 0 < remaining {
				payload := min(remaining, mss)
				remaining -= payload
				s := &segment{
					byteCount:  payload + cellularTcpHeaderByteCount,
					nextAt:     enteredAt,
					retransmit: retransmitTimeout,
				}
				if self.profile.congestionWindow {
					if s.nextAt.Before(pacedUntil) {
						s.nextAt = pacedUntil
					}
					pacedUntil = s.nextAt.Add(self.airTime(direction, s.byteCount))
				}
				c.segments = append(c.segments, s)
			}
			inflight = append(inflight, c)
		case send <- next:
			if self.profile.congestionWindow {
				acknowledgements = append(acknowledgements, acknowledgement{at: time.Now().Add(self.profile.rtt / 2), byteCount: deliveredByteCount})
			}
			inflight = inflight[1:]
		case <-due:
		case <-changed:
		}
	}
}

// Carries one message of byteCount bytes across the link in direction, as a
// tcp connection that is already open sends it: its segments go at once, and
// each lost one again after the retransmission timeout, doubling per attempt.
// Returns once the whole message arrived, or false at ctx's end or once the
// link's routes go down, which ends the connection. key names the message,
// and so its draws; the segments of each attempt are a train of their own.
func (self *cellularLink) cross(ctx context.Context, key uint64, direction cellularDirection, byteCount int) bool {
	mss := self.profile.mtu - cellularTcpHeaderByteCount
	pending := []int{}
	for segment := 0; segment*mss < byteCount; segment += 1 {
		pending = append(pending, segment)
	}
	retransmitTimeout := self.profile.retransmitTimeout()
	arrival := time.Now()
	for attempt := 0; 0 < len(pending); attempt += 1 {
		black, broken, _ := self.streamState(self.currentRebindCount())
		if broken {
			return false
		}
		sentAt := time.Now()
		lost := []int{}
		train := &cellularTrain{}
		for _, segment := range pending {
			if black {
				lost = append(lost, segment)
				continue
			}
			segmentByteCount := min(mss, byteCount-segment*mss) + cellularTcpHeaderByteCount
			packet := train.packet(self, direction, cellularSegmentKey(key, 0, segment, attempt), segmentByteCount, sentAt)
			segmentArrival, segmentLost := self.transmit(direction, segmentByteCount, packet, sentAt)
			if segmentLost {
				lost = append(lost, segment)
			} else if arrival.Before(segmentArrival) {
				arrival = segmentArrival
			}
		}
		pending = lost
		if 0 < len(pending) {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(retransmitTimeout):
			}
			retransmitTimeout = min(2*retransmitTimeout, cellularMaxRetransmitTimeout)
		}
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Until(arrival)):
		return true
	}
}

// The bytes of a control request on the device's api connection, and of its
// answer: a contract request or its grant, with the http and tls around it.
const (
	cellularControlRequestByteCount = 600
	cellularControlAnswerByteCount  = 900
)

// One control round trip over an open api connection on the link: the
// request crosses up and its answer down (cross). index counts stream's
// requests, and names their draws.
func (self *cellularLink) controlRoundTrip(ctx context.Context, stream string, index uint64) bool {
	key := cellularMix(cellularLabelKey(stream) ^ cellularMix(index))
	return self.cross(ctx, key, cellularUp, cellularControlRequestByteCount) &&
		self.cross(ctx, cellularMix(key), cellularDown, cellularControlAnswerByteCount)
}

// One end of a tcp connection over the link: a pipe end whose peer is the
// link's relay. Closing either end, or a route outage, ends the connection.
type cellularStreamConn struct {
	net.Conn
	link      *cellularLink
	closeOnce sync.Once
	// the relay's ends of both pipes
	ends []net.Conn
}

func (self *cellularStreamConn) Close() error {
	self.closeOnce.Do(func() {
		self.link.stateLock.Lock()
		delete(self.link.streams, self)
		self.link.stateLock.Unlock()
		for _, end := range self.ends {
			end.Close()
		}
	})
	return self.Conn.Close()
}

// Pumps one direction of a stream connection: reads what from's writer wrote,
// carries it over the link (relayStream) and writes it to to's reader. Ends
// the connection when either side ends. A chunk, one of the writer's writes,
// is named by the stream and its order among the writes: its bytes are tls's,
// random in every run, and so is the size of a client's hello, which moves
// every offset after it.
func (self *cellularLink) pumpStream(stream string, direction cellularDirection, rebindCount int, from net.Conn, to net.Conn, conn *cellularStreamConn) {
	in := make(chan []byte)
	out := make(chan []byte)
	go func() {
		defer close(in)
		for {
			buffer := make([]byte, 16*1024)
			n, err := from.Read(buffer)
			if 0 < n {
				select {
				case in <- buffer[:n]:
				case <-self.ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer conn.Close()
		for bytes := range out {
			if _, err := to.Write(bytes); err != nil {
				return
			}
		}
	}()
	go func() {
		defer close(out)
		writeCount := uint64(0)
		name := func([]byte) uint64 {
			writeCount += 1
			return writeCount - 1
		}
		self.relayStream(self.ctx, stream, direction, rebindCount, 0, name, in, out, func([]byte) {})
	}()
}

// A tcp dial over the link: the SYN and its SYN-ACK cross first, each sent
// again after Linux's 1 s initial timeout, doubling, when lost; a dial during
// a route outage is refused at once, as the host has no route, and a carrier
// that blocks tcp drops every SYN past the radio. serve gets the far end, as a
// front's accepted connection. stream names the connection's draws.
func (self *cellularLink) dialStream(ctx context.Context, stream string, serve func(net.Conn)) (net.Conn, error) {
	handshakeKey := cellularLabelKey(stream + "/handshake")
	rebindCount := self.currentRebindCount()
	retransmitTimeout := cellularSynRetransmitTimeout
	for attempt := 0; ; attempt += 1 {
		black, broken, _ := self.streamState(rebindCount)
		if broken {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ENETUNREACH}
		}
		sentAt := time.Now()
		if !black {
			synArrival, lost := self.transmit(cellularUp, 60, cellularLonePacket(cellularSegmentKey(handshakeKey, 0, 0, attempt)), sentAt)
			if !lost && self.profile.tcp != cellularTcpBlocked {
				// the SYN-ACK leaves as the SYN arrives
				if wait := time.Until(synArrival); 0 < wait {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(wait):
					}
				}
				synAckArrival, lost := self.transmit(cellularDown, 60, cellularLonePacket(cellularSegmentKey(handshakeKey, 1, 0, attempt)), time.Now())
				if !lost {
					if wait := time.Until(synAckArrival); 0 < wait {
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(wait):
						}
					}
					break
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Until(sentAt.Add(retransmitTimeout))):
		}
		retransmitTimeout = min(2*retransmitTimeout, cellularMaxRetransmitTimeout)
	}
	clientEnd, clientRelay := net.Pipe()
	serverRelay, serverEnd := net.Pipe()
	conn := &cellularStreamConn{Conn: clientEnd, link: self, ends: []net.Conn{clientRelay, serverRelay, serverEnd}}
	routesDown := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if !self.routesDown {
			self.streams[conn] = true
		}
		return self.routesDown
	}()
	if routesDown {
		conn.Close()
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ENETUNREACH}
	}
	self.pumpStream(stream, cellularUp, rebindCount, clientRelay, serverRelay, conn)
	self.pumpStream(stream, cellularDown, rebindCount, serverRelay, clientRelay, conn)
	go serve(serverEnd)
	return conn, nil
}

// A shape of the carrier test network (dns_carrier_network_test.go) that
// sends its udp over the link: each datagram crosses the radio from the
// client's side to the front's or back, and a lost datagram, one larger than
// the MTU, one the radio's queue cannot hold or one the carrier's udp policy
// refuses is dropped. The front's addresses are carrierTestFrontAddr's. The
// link keeps the oversize drops (oversizeDatagramsBefore).
func (self *cellularLink) datagramShape() carrierTestShape {
	return func(packet *simnet.Packet) []time.Duration {
		direction := cellularUp
		if _, ok := carrierTestFrontAddr(packet.From); ok {
			direction = cellularDown
		}
		byteCount := len(packet.Data) + cellularUdpHeaderByteCount
		now := time.Now()
		if self.profile.mtu < byteCount {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.oversizeDatagrams = append(self.oversizeDatagrams, cellularOversizeDatagram{
				droppedAt: now,
				direction: direction,
				byteCount: byteCount,
			})
			return nil
		}
		flow := packet.From.String() + ">" + packet.To.String()
		airPacket, black, policed := func() (cellularAirPacket, bool, bool) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			index := self.datagramCounts[flow]
			self.datagramCounts[flow] = index + 1
			policed := false
			if self.profile.udp == cellularUdpThrottled {
				// a policer that passes a datagram only while the trickle is free
				if now.Before(self.udpPolicerFreeAt) {
					policed = true
				} else {
					self.udpPolicerFreeAt = now.Add(time.Duration(int64(byteCount) * 8 * int64(time.Second) / self.profile.udpThrottleBitsPerSecond))
				}
			}
			if self.blackout || self.routesDown {
				return cellularAirPacket{}, true, policed
			}
			// the flow is one sender (cellularTrain), whose datagrams go in the
			// order it sends them
			train := self.datagramTrains[flow]
			if train == nil {
				train = &cellularTrain{}
				self.datagramTrains[flow] = train
			}
			return train.packet(self, direction, cellularMix(cellularLabelKey(flow)^cellularMix(index)), byteCount, now), false, policed
		}()
		if black {
			return nil
		}
		arrival, lost := self.transmit(direction, byteCount, airPacket, now)
		// the carrier's policy acts past the radio: a refused datagram still
		// took its time on the air
		if lost || policed || self.profile.udp == cellularUdpBlocked {
			return nil
		}
		return []time.Duration{arrival.Sub(now)}
	}
}

// The datagrams the link dropped as larger than its MTU before the instant.
func (self *cellularLink) oversizeDatagramsBefore(before time.Time) []cellularOversizeDatagram {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	oversizeDatagrams := []cellularOversizeDatagram{}
	for _, oversizeDatagram := range self.oversizeDatagrams {
		if oversizeDatagram.droppedAt.Before(before) {
			oversizeDatagrams = append(oversizeDatagrams, oversizeDatagram)
		}
	}
	return oversizeDatagrams
}

// The device's link under a rerace harness's window clients
// (reraceGenerator.link), as a cellular link: every frame between a window
// client and its provider crosses it (reraceDeviceLink.frames) as a chunk of
// the client's h1 stream to the platform (cellularLink.relayStream), so a
// loss delays a frame and every
// frame behind it rather than dropping it, and a fade holds them until tcp's
// next retransmission after it. A route outage ends each client's
// connection: its frames on the link are lost, and its transports leave its
// route set until the outage ends (reraceDeviceLink's carriers). Safe for
// concurrent use.
type cellularFrameLink struct {
	*reraceDeviceLink
	model *cellularLink
}

func newCellularFrameLink(model *cellularLink) *cellularFrameLink {
	deviceLink := newReraceDeviceLink(0)
	deviceLink.frames = model.relayFrames
	return &cellularFrameLink{
		reraceDeviceLink: deviceLink,
		model:            model,
	}
}

// The bytes a frame adds on the stream beyond its own: the tls record and
// the WebSocket header around it.
const cellularFrameOverheadByteCount = 30

// Carries a window client's frames as its h1 stream to the platform, up
// toward the platform (relayStream). A frame is named by the stream, what it
// carries (frameContentKey), and how many frames that carried the same crossed
// the stream before it. Owns each frame until out takes it.
func (self *cellularLink) relayFrames(ctx context.Context, stream string, up bool, in <-chan []byte, out chan<- []byte) {
	direction := cellularDown
	if up {
		direction = cellularUp
	}
	contentCounts := map[uint64]uint64{}
	name := func(frame []byte) uint64 {
		contentKey := self.frameContentKey(frame)
		count := contentCounts[contentKey]
		contentCounts[contentKey] = count + 1
		return cellularMix(contentKey ^ cellularMix(count))
	}
	self.relayStream(ctx, stream, direction, self.currentRebindCount(), cellularFrameOverheadByteCount, name, in, out, func(frame []byte) {
		MessagePoolReturn(frame)
	})
}

// What a frame carries, as a key without the ids and counters a run mints at
// random, so a frame that carries the same in another run has the same key: a
// pack by its messages' types and its ip packets' flows, flags and payloads; an
// ack by the key of the pack it acknowledges, which the link keeps by the
// pack's message id; an encrypted frame, or one that does not parse, by its
// size.
func (self *cellularLink) frameContentKey(frame []byte) uint64 {
	transferFrame := &protocol.TransferFrame{}
	h := fnv.New64a()
	switch err := proto.Unmarshal(frame, transferFrame); {
	case err != nil:
		fmt.Fprintf(h, "raw/%d", len(frame))
	case 0 < len(transferFrame.EncryptedTransferFrame):
		fmt.Fprintf(h, "encrypted/%d", len(transferFrame.EncryptedTransferFrame))
	case transferFrame.Pack != nil:
		pack := transferFrame.Pack
		fmt.Fprintf(h, "pack/%t", pack.Nack)
		for _, message := range pack.Frames {
			fmt.Fprintf(h, "/%d", message.MessageType)
			var packet []byte
			switch message.MessageType {
			case protocol.MessageType_IpIpPacketToProvider:
				packet, _ = ipPacketToProviderBytes(message)
			case protocol.MessageType_IpIpPacketFromProvider:
				packet, _ = ipPacketFromProviderBytes(message)
			}
			if len(packet) == 0 {
				continue
			}
			// the sequence numbers, window and checksum a run's tcp picks stay out
			if path, payload, err := ParseIpPathWithPayload(packet); err == nil {
				fmt.Fprintf(h, "/%d/%d/%s:%d>%s:%d/%t%t%t%t/", path.Version, path.Protocol, path.SourceIp, path.SourcePort, path.DestinationIp, path.DestinationPort, path.Syn, path.Ack, path.Fin, path.Rst)
				h.Write(payload)
			} else {
				h.Write(packet)
			}
		}
		key := h.Sum64()
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.packContentKeys[string(pack.MessageId)] = key
		return key
	case transferFrame.Ack != nil:
		packKey := func() uint64 {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.packContentKeys[string(transferFrame.Ack.MessageId)]
		}()
		fmt.Fprintf(h, "ack/%t/%d", transferFrame.Ack.Selective, packKey)
	default:
		fmt.Fprintf(h, "frame/%d", len(frame))
	}
	return h.Sum64()
}

// A fade: every frame either way is held until it ends, as is a re-dial
// (reraceDeviceLink.redial); every route stays.
func (self *cellularFrameLink) setBlackout(blackout bool) {
	self.model.setBlackout(blackout)
	self.reraceDeviceLink.setBlackout(blackout)
}

// A handover's re-dial: every window client's frames on the link are lost and
// its transports leave its route set, until the outage ends.
func (self *cellularFrameLink) setRoutesDown(down bool) {
	self.model.setRoutesDown(down)
	self.reraceDeviceLink.setRoutesDown(down)
}
