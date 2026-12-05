package connect

// transport_h3_path_hold.go — holds a QUIC carrier mode off a network that ends
// its connections right after their handshake.
//
// Some networks let a QUIC handshake through and then drop the flow. The
// connection dies silent: QUIC's idle timeout of its last packet ends it, so
// on the platform it lasts the keepalive plus the idle timeout, 25 s by
// default. Re-dialing the mode at once repeats that every half minute, and
// for the last 20 s of each round the connection carries nothing while it
// holds the transport from the modes that work. A connection with traffic
// ends sooner, at its write deadline, and the platform, which hears no close
// over the silent path, still holds it when the re-dial arrives.
//
// The transports of one client strategy share what they learn of the current
// network, so the identities of a window, which come and go, learn it once.
// After EarlyDeathCount early deaths in a row of one mode, the mode dials
// nothing for HoldTimeout while the other offered modes carry the transport.
// When the hold ends the mode dials once more: an early death again holds it
// twice as long, up to HoldMaxTimeout, and a connection that outlives the
// early window ends the holds. A network change forgets all of it, so a mode
// is held only on the network that showed the deaths. Only an Auto transport
// that offers another mode is held; one set to a single mode runs it.

import (
	"context"
	"sync"
	"time"
)

// H3PathHoldSettings tunes the hold of a QUIC carrier mode on a network that
// ends its connections right after their handshake.
type H3PathHoldSettings struct {
	// A connection whose path went silent within this long of its being
	// established died early. Silence ends a connection at most an idle
	// timeout after its last packet, so a death by silence within the idle
	// timeout plus this is early. The deaths this is for went silent about
	// one keepalive (5 s) after the handshake. Non-positive disables the hold.
	EarlySilenceTimeout time.Duration
	// Early deaths in a row of one mode that hold it. After a hold, the next
	// early death holds it again. One death can be a path change the host did
	// not report; two in a row are the network. Non-positive counts as one.
	EarlyDeathCount int
	// The first hold of a mode. Each hold after it is twice the one before, up
	// to HoldMaxTimeout, so a network that recovers has the mode back within a
	// hold, and one that does not costs one early death per hold.
	// Non-positive disables the hold.
	HoldTimeout time.Duration
	// The longest hold. Below HoldTimeout, every hold is HoldTimeout.
	HoldMaxTimeout time.Duration
}

func DefaultH3PathHoldSettings() *H3PathHoldSettings {
	return &H3PathHoldSettings{
		EarlySilenceTimeout: 10 * time.Second,
		EarlyDeathCount:     2,
		HoldTimeout:         2 * time.Minute,
		HoldMaxTimeout:      30 * time.Minute,
	}
}

func (self *H3PathHoldSettings) enabled() bool {
	return 0 < self.EarlySilenceTimeout && 0 < self.HoldTimeout
}

// What a network showed of one carrier: the mode, and the ip family its
// transport is pinned to, 0 for none.
type h3PathHoldKey struct {
	mode     TransportMode
	ipFamily int
}

type h3PathHoldState struct {
	// early deaths in a row since the last hold or healthy connection
	earlyDeathCount int
	// holds in a row since the last healthy connection
	holdCount int
	// the mode dials again from here; zero for no hold
	holdEndTime time.Time
}

// How a carrier connection ended, as its transport saw it.
type h3ConnectionEnd struct {
	// from its being established to its end
	lifetime time.Duration
	// the QUIC idle timeout of the connection
	idleTimeout time.Duration
	// its path went silent: QUIC's idle timeout or an i/o deadline ended it
	silent bool
	// a network change or a hold of the transport closed it
	closedLocally bool
}

// What the transports of one client strategy learned of the current network's
// QUIC carriers. A nil hold holds nothing. Safe for concurrent use.
type h3PathHold struct {
	settings H3PathHoldSettings
	// changes whenever a hold ends before its time, at a network change or a
	// healthy connection; a transport that waits out a hold reads it. Changed
	// under stateLock, with the state that ends the hold.
	holdChange *MonitorValue[uint64]

	stateLock sync.Mutex
	// counts network changes: a connection's end counts only on the network it
	// was dialed on
	networkGeneration uint64
	keyStates         map[h3PathHoldKey]*h3PathHoldState
}

func newH3PathHold(settings H3PathHoldSettings) *h3PathHold {
	return &h3PathHold{
		settings:   settings,
		holdChange: NewMonitorValue[uint64](0),
		keyStates:  map[h3PathHoldKey]*h3PathHoldState{},
	}
}

// The network a dial starts on, for its end to be counted on.
func (self *h3PathHold) generation() uint64 {
	if self == nil {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.networkGeneration
}

// Forgets what the old network showed.
func (self *h3PathHold) networkChanged() {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.networkGeneration += 1
	clear(self.keyStates)
	self.holdChange.Update(func(change uint64) uint64 { return change + 1 })
}

// When the key's hold ends, zero when it holds nothing at now, and a channel
// that closes when a hold ends before its time.
func (self *h3PathHold) holdEnd(key h3PathHoldKey, now time.Time) (time.Time, chan struct{}) {
	if self == nil {
		return time.Time{}, nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	_, notify := self.holdChange.Get()
	state := self.keyStates[key]
	if state == nil || !now.Before(state.holdEndTime) {
		return time.Time{}, notify
	}
	return state.holdEndTime, notify
}

// Counts a connection's end. A connection that outlived the early window is
// healthy, however it ended, and ends the holds. One that died silent within
// it, which no network change or hold closed, died early. Any other end, such
// as a close of the platform or a better mode taking over, counts as neither.
// An end on an older network than the current one counts as nothing. Returns
// the hold the end started, zero for none.
func (self *h3PathHold) noteEnd(
	key h3PathHoldKey,
	generation uint64,
	end h3ConnectionEnd,
	now time.Time,
) time.Duration {
	if self == nil || !self.settings.enabled() {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if generation != self.networkGeneration {
		return 0
	}
	if end.idleTimeout+self.settings.EarlySilenceTimeout <= end.lifetime {
		if state := self.keyStates[key]; state != nil {
			delete(self.keyStates, key)
			if now.Before(state.holdEndTime) {
				self.holdChange.Update(func(change uint64) uint64 { return change + 1 })
			}
		}
		return 0
	}
	if !end.silent || end.closedLocally {
		return 0
	}
	state := self.keyStates[key]
	if state == nil {
		state = &h3PathHoldState{}
		self.keyStates[key] = state
	}
	if now.Before(state.holdEndTime) {
		// a connection made before the hold, which the hold already answers
		return 0
	}
	state.earlyDeathCount += 1
	earlyDeathCount := max(1, self.settings.EarlyDeathCount)
	if 0 < state.holdCount {
		earlyDeathCount = 1
	}
	if state.earlyDeathCount < earlyDeathCount {
		return 0
	}
	maxHold := max(self.settings.HoldTimeout, self.settings.HoldMaxTimeout)
	hold := self.settings.HoldTimeout
	for range state.holdCount {
		if maxHold/2 < hold {
			hold = maxHold
			break
		}
		hold *= 2
	}
	state.earlyDeathCount = 0
	state.holdCount += 1
	state.holdEndTime = now.Add(hold)
	return hold
}

// The path hold of the transport's strategy, nil for none.
func (self *PlatformTransport) h3PathHold() *h3PathHold {
	if self.clientStrategy == nil {
		return nil
	}
	return self.clientStrategy.h3PathHold
}

// Whether the network can hold the mode: a QUIC mode of an Auto transport that
// offers another mode, which carries the transport meanwhile. A transport set
// to one mode runs what its owner chose.
func (self *PlatformTransport) h3PathHoldApplies(mode TransportMode) bool {
	if self.targetMode != TransportModeAuto || !isH3TransportMode(mode) {
		return false
	}
	for _, otherMode := range self.orderedModes() {
		if otherMode != mode {
			return true
		}
	}
	return false
}

func (self *PlatformTransport) h3PathHoldKey(mode TransportMode) h3PathHoldKey {
	return h3PathHoldKey{mode: mode, ipFamily: self.ipFamily}
}

// Waits while the network holds the mode for connections that died right after
// their handshake, so the other modes carry the transport meanwhile. A network
// change ends the wait. Returns whether it waited, and false for ok when ctx
// ended.
func (self *PlatformTransport) waitH3PathHold(ctx context.Context, mode TransportMode) (waited bool, ok bool) {
	pathHold := self.h3PathHold()
	if pathHold == nil || !self.h3PathHoldApplies(mode) {
		return false, true
	}
	key := self.h3PathHoldKey(mode)
	for {
		holdEndTime, networkNotify := pathHold.holdEnd(key, time.Now())
		if holdEndTime.IsZero() {
			return waited, true
		}
		waited = true
		select {
		case <-ctx.Done():
			return waited, false
		case <-networkNotify:
		case <-time.After(time.Until(holdEndTime)):
		}
	}
}

// Counts how a connection of the mode ended toward the network's hold of the
// mode, from a dial made on the network of generation.
func (self *PlatformTransport) noteH3ConnectionEnd(mode TransportMode, generation uint64, end h3ConnectionEnd) {
	pathHold := self.h3PathHold()
	if pathHold == nil || !self.h3PathHoldApplies(mode) {
		return
	}
	if hold := pathHold.noteEnd(self.h3PathHoldKey(mode), generation, end, time.Now()); 0 < hold {
		self.log.Infof(
			"[t]%s connections on this network went silent right after their handshake; %s dials again in %s\n",
			mode,
			mode,
			hold,
		)
	}
}
