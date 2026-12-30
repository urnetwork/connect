// Counts how a process's devices start: how long a device's first TCP SYN waits
// for the first answer any of its flows has, how many devices close without one,
// the exits the silent exit hedge adds and whether an added exit gave the first
// answer (ip_remote_multi_client_silent_exit_hedge.go), and the window clients
// built. A host that runs many devices in one process (the proxy service) sets
// one instance on all the devices it compares as one group.
package connect

import (
	"sync/atomic"
	"time"
)

// The upper bounds of the answer times' buckets. A slower answer counts in the
// total alone.
var coldStartAnswerBounds = [...]time.Duration{
	250 * time.Millisecond,
	500 * time.Millisecond,
	time.Second,
	2 * time.Second,
	3 * time.Second,
	4 * time.Second,
	5 * time.Second,
	6 * time.Second,
	8 * time.Second,
	10 * time.Second,
	15 * time.Second,
	20 * time.Second,
	30 * time.Second,
}

type coldStartAnswerCounts struct {
	count atomic.Uint64
	nanos atomic.Int64
	// not cumulative: each answer counts in its own bucket
	buckets [len(coldStartAnswerBounds)]atomic.Uint64
}

func (self *coldStartAnswerCounts) add(elapsed time.Duration) {
	self.count.Add(1)
	self.nanos.Add(int64(elapsed))
	for i, bound := range coldStartAnswerBounds {
		if elapsed <= bound {
			self.buckets[i].Add(1)
			return
		}
	}
}

func (self *coldStartAnswerCounts) snapshot() ColdStartAnswers {
	answers := ColdStartAnswers{
		SumSeconds:       time.Duration(self.nanos.Load()).Seconds(),
		CumulativeCounts: map[float64]uint64{},
	}
	cumulativeCount := uint64(0)
	for i, bound := range coldStartAnswerBounds {
		cumulativeCount += self.buckets[i].Load()
		answers.CumulativeCounts[bound.Seconds()] = cumulativeCount
	}
	// read last, so it is never below a bucket's
	answers.Count = self.count.Load()
	return answers
}

// Nil counts nothing. Safe for concurrent use.
type ColdStartStats struct {
	devices       atomic.Uint64
	starts        atomic.Uint64
	unanswered    atomic.Uint64
	hedgeExits    atomic.Uint64
	hedgesRefused atomic.Uint64
	candidates    atomic.Uint64
	heldExits     atomic.Int64
	firstExit     coldStartAnswerCounts
	addedExit     coldStartAnswerCounts
}

func NewColdStartStats() *ColdStartStats {
	return &ColdStartStats{}
}

// The answer times of one kind of exit, as a histogram.
type ColdStartAnswers struct {
	Count      uint64
	SumSeconds float64
	// the answers within each bound, in seconds
	CumulativeCounts map[float64]uint64
}

type ColdStartCounts struct {
	// Devices opened; one that changes its location opens again.
	Devices uint64
	// Devices that sent a TCP SYN.
	Starts uint64
	// Started devices that closed with no answer to any flow.
	Unanswered uint64
	// Exits the silent exit hedges added.
	HedgeExits uint64
	// Hedges the budget refused, each time a window asked.
	HedgesRefused uint64
	// Window clients the devices began to build, admitted or not.
	Candidates uint64
	// Window clients the devices hold now.
	HeldExits int64
	// Started devices by the time from the first TCP SYN to the first answer,
	// given by an exit the hold or the full windows built.
	FirstExitAnswers ColdStartAnswers
	// The same, given by an exit a hedge added.
	AddedExitAnswers ColdStartAnswers
}

// The counts now. Each is read on its own, not as one instant. Nil-safe.
func (self *ColdStartStats) Counts() ColdStartCounts {
	if self == nil {
		return ColdStartCounts{}
	}
	return ColdStartCounts{
		Devices:          self.devices.Load(),
		Starts:           self.starts.Load(),
		Unanswered:       self.unanswered.Load(),
		HedgeExits:       self.hedgeExits.Load(),
		HedgesRefused:    self.hedgesRefused.Load(),
		Candidates:       self.candidates.Load(),
		HeldExits:        self.heldExits.Load(),
		FirstExitAnswers: self.firstExit.snapshot(),
		AddedExitAnswers: self.addedExit.snapshot(),
	}
}

func (self *ColdStartStats) addDevice() {
	if self != nil {
		self.devices.Add(1)
	}
}

func (self *ColdStartStats) addStart() {
	if self != nil {
		self.starts.Add(1)
	}
}

func (self *ColdStartStats) addAnswer(elapsed time.Duration, addedExit bool) {
	if self == nil {
		return
	}
	if addedExit {
		self.addedExit.add(elapsed)
	} else {
		self.firstExit.add(elapsed)
	}
}

func (self *ColdStartStats) addUnanswered() {
	if self != nil {
		self.unanswered.Add(1)
	}
}

func (self *ColdStartStats) addHedgeExit() {
	if self != nil {
		self.hedgeExits.Add(1)
	}
}

func (self *ColdStartStats) addHedgeRefused() {
	if self != nil {
		self.hedgesRefused.Add(1)
	}
}

// The window began to build a client; a device that keeps no record of its
// start, a fixed destination among them, counts none.
func (self *multiClientWindow) noteColdStartCandidate(fixedDestination bool) {
	if self.settings == nil || self.settings.ColdStartStats == nil || fixedDestination {
		return
	}
	self.settings.ColdStartStats.candidates.Add(1)
}

// Replaces what a window's last pass counted of its clients by what this one
// did, as WindowClientStats.moveClientLabels does. Nil-safe.
func (self *ColdStartStats) moveHeldExits(from windowClientLabelCounts, to windowClientLabelCounts) {
	if self == nil || from == to {
		return
	}
	delta := int64(0)
	for ip := range windowStatsIpCount {
		for protocol := range windowStatsProtocolCount {
			delta += to[ip][protocol] - from[ip][protocol]
		}
	}
	self.heldExits.Add(delta)
}
