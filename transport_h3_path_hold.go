package connect

// transport_h3_path_hold.go — holds a QUIC carrier mode off a network that ends
// its connections right after their handshake, while another mode carries.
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
// After EarlyDeathCount early deaths in a row of one mode, the mode is held
// for HoldTimeout. A held mode dials nothing while another mode carries on the
// same ip family: a connection of it that has been up for
// CarrierProvenTimeout, past any early death, or one that ended within
// CarrierRecentTimeout with its peer still heard. While no other mode carries,
// the held mode dials as it would without the hold, so on a network where it
// is the only mode that gives any service it keeps giving it. When the hold
// ends the mode dials once more: an early death again holds it twice as long,
// up to HoldMaxTimeout, and a connection that outlives the early window ends
// the holds. A network change forgets all of it. Only an Auto transport that
// offers another mode is held; one set to a single mode runs it.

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
	// How long another mode's connection must have been up to show that the
	// mode carries: past any early death of a filtering network, which ends a
	// QUIC connection by its idle timeout plus EarlySilenceTimeout (30 s) and
	// an h1 one by its read timeout (30 s). A younger connection, which such a
	// network may still end, shows nothing. Non-positive counts a connection
	// as soon as it is up.
	CarrierProvenTimeout time.Duration
	// How long another mode's connection that ended with its peer still heard
	// keeps showing that the mode carries, so a mode a better one replaced, or
	// one between connections, still counts. Non-positive counts only
	// connections that are up.
	CarrierRecentTimeout time.Duration
}

func DefaultH3PathHoldSettings() *H3PathHoldSettings {
	return &H3PathHoldSettings{
		EarlySilenceTimeout:  10 * time.Second,
		EarlyDeathCount:      2,
		HoldTimeout:          2 * time.Minute,
		HoldMaxTimeout:       30 * time.Minute,
		CarrierProvenTimeout: 45 * time.Second,
		CarrierRecentTimeout: 5 * time.Minute,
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
	// the hold lasts until here; zero for none
	holdEndTime time.Time
}

// A connection that is up, of any mode.
type h3PathCarrier struct {
	key    h3PathHoldKey
	upTime time.Time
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
// carriers. A nil hold holds nothing. Safe for concurrent use.
type h3PathHold struct {
	settings H3PathHoldSettings
	// changes whenever what decides a hold changes other than by time: a
	// network change, a healthy connection, a carrier that ends. A transport
	// that waits out a hold reads it. Changed under stateLock, with that state.
	holdChange *MonitorValue[uint64]
	// changes whenever a carrier comes up or ends, and on nothing else: what a
	// wait on the QUIC hold (quic_unanswered_hold.go) reads, which a network
	// change wakes through its transport's kick instead. Changed under
	// stateLock, with that state.
	carriersChange *MonitorValue[uint64]

	stateLock sync.Mutex
	// counts network changes: a connection counts only on the network it was
	// dialed on
	networkGeneration uint64
	keyStates         map[h3PathHoldKey]*h3PathHoldState
	// the connections up now, by the token their transports end them with
	liveCarriers     map[uint64]h3PathCarrier
	nextCarrierToken uint64
	// when a connection of the key last ended with its peer still heard
	carriedEndTimes map[h3PathHoldKey]time.Time
}

func newH3PathHold(settings H3PathHoldSettings) *h3PathHold {
	return &h3PathHold{
		settings:        settings,
		holdChange:      NewMonitorValue[uint64](0),
		carriersChange:  NewMonitorValue[uint64](0),
		keyStates:       map[h3PathHoldKey]*h3PathHoldState{},
		liveCarriers:    map[uint64]h3PathCarrier{},
		carriedEndTimes: map[h3PathHoldKey]time.Time{},
	}
}

// The network a dial starts on, for its connection to be counted on.
func (self *h3PathHold) generation() uint64 {
	if self == nil {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.networkGeneration
}

func (self *h3PathHold) notifyChangedWithLock() {
	self.holdChange.Update(func(change uint64) uint64 { return change + 1 })
}

func (self *h3PathHold) notifyCarriersChangedWithLock() {
	self.carriersChange.Update(func(change uint64) uint64 { return change + 1 })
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
	clear(self.liveCarriers)
	clear(self.carriedEndTimes)
	self.notifyChangedWithLock()
}

// A connection of the key is up from now, dialed on the network of generation.
// Returns the token to end it with, 0 for one that counts for nothing. It
// carries once it has been up for CarrierProvenTimeout, so a wait on the QUIC
// hold learns of it now and times its proof (carrierState).
func (self *h3PathHold) noteCarrierUp(key h3PathHoldKey, generation uint64, now time.Time) uint64 {
	if self == nil {
		return 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if generation != self.networkGeneration {
		return 0
	}
	self.nextCarrierToken += 1
	self.liveCarriers[self.nextCarrierToken] = h3PathCarrier{key: key, upTime: now}
	self.notifyCarriersChangedWithLock()
	return self.nextCarrierToken
}

// The connection of the token ended. One whose peer was still heard keeps
// showing that its mode carries for CarrierRecentTimeout.
func (self *h3PathHold) noteCarrierDown(token uint64, peerHeard bool, now time.Time) {
	if self == nil || token == 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	carrier, ok := self.liveCarriers[token]
	if !ok {
		// a connection of a network before this one
		return
	}
	delete(self.liveCarriers, token)
	if peerHeard {
		if endTime, ok := self.carriedEndTimes[carrier.key]; !ok || endTime.Before(now) {
			self.carriedEndTimes[carrier.key] = now
		}
	}
	self.notifyChangedWithLock()
	self.notifyCarriersChangedWithLock()
}

// Whether a mode other than the key's carries on its ip family at now, and
// when that ends unless a carrier comes up, zero for not by time alone.
func (self *h3PathHold) otherCarrierWithLock(key h3PathHoldKey, now time.Time) (carrying bool, carryingEndTime time.Time) {
	carrying, carryingEndTime, _ = self.carryingWithLock(func(carrierKey h3PathHoldKey) bool {
		return carrierKey.ipFamily == key.ipFamily && carrierKey.mode != key.mode
	}, now)
	return carrying, carryingEndTime
}

// Whether a connection whose key `counts` carries at now: one up for
// CarrierProvenTimeout, or one that ended with its peer still heard within
// CarrierRecentTimeout. Also returns when the carrying ends unless a carrier
// comes up, zero for not by time alone, and while none carries, when the
// first of them that is up but younger proves itself, zero for none.
func (self *h3PathHold) carryingWithLock(
	counts func(carrierKey h3PathHoldKey) bool,
	now time.Time,
) (carrying bool, carryingEndTime time.Time, provenTime time.Time) {
	for _, carrier := range self.liveCarriers {
		if !counts(carrier.key) {
			continue
		}
		carrierProvenTime := carrier.upTime.Add(self.settings.CarrierProvenTimeout)
		if !now.Before(carrierProvenTime) {
			return true, time.Time{}, time.Time{}
		}
		if provenTime.IsZero() || carrierProvenTime.Before(provenTime) {
			provenTime = carrierProvenTime
		}
	}
	for carrierKey, endTime := range self.carriedEndTimes {
		if !counts(carrierKey) {
			continue
		}
		if recentEndTime := endTime.Add(self.settings.CarrierRecentTimeout); now.Before(recentEndTime) {
			carrying = true
			if carryingEndTime.Before(recentEndTime) {
				carryingEndTime = recentEndTime
			}
		}
	}
	if carrying {
		return true, carryingEndTime, time.Time{}
	}
	return false, time.Time{}, provenTime
}

// Whether another carrier carries at now for the QUIC hold
// (quic_unanswered_hold.go), by the rule of a held mode: for a key, another
// mode on the key's ip family (otherCarrierWithLock); for nil, which the api's
// alt dialers ask with, any carrier of any mode and family. Also returns when
// that may change by time alone, zero for not by time: when the carrying ends
// unless a carrier comes up, or while none carries, when a carrier that is up
// proves itself. And a channel that closes when a carrier comes up or ends. A
// network change, which forgets every carrier, closes none: the wait it ends
// is woken by its transport's kick, which follows the strategy's change.
func (self *h3PathHold) carrierState(key *h3PathHoldKey, now time.Time) (carrying bool, changeTime time.Time, changed chan struct{}) {
	if self == nil {
		return false, time.Time{}, nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	_, changed = self.carriersChange.Get()
	carrying, carryingEndTime, provenTime := self.carryingWithLock(func(carrierKey h3PathHoldKey) bool {
		return key == nil || (carrierKey.ipFamily == key.ipFamily && carrierKey.mode != key.mode)
	}, now)
	if carrying {
		return true, carryingEndTime, changed
	}
	return false, provenTime, changed
}

// Until when the key's mode is held, zero when it may dial at now: it is held
// while its hold lasts and another mode carries. Also returns a channel that
// closes when what decides it changes other than by time.
func (self *h3PathHold) heldUntil(key h3PathHoldKey, now time.Time) (time.Time, chan struct{}) {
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
	carrying, carryingEndTime := self.otherCarrierWithLock(key, now)
	if !carrying {
		return time.Time{}, notify
	}
	if !carryingEndTime.IsZero() && carryingEndTime.Before(state.holdEndTime) {
		return carryingEndTime, notify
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
				self.notifyChangedWithLock()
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
		// a connection dialed in the hold, made while nothing else carried or
		// before it, which the hold already answers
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
// their handshake and another mode carries the transport. A network change,
// and the end of what carries, end the wait. Returns whether it waited, and
// false for ok when ctx ended.
func (self *PlatformTransport) waitH3PathHold(ctx context.Context, mode TransportMode) (waited bool, ok bool) {
	pathHold := self.h3PathHold()
	if pathHold == nil || !self.h3PathHoldApplies(mode) {
		return false, true
	}
	key := self.h3PathHoldKey(mode)
	for {
		heldUntil, notify := pathHold.heldUntil(key, time.Now())
		if heldUntil.IsZero() {
			return waited, true
		}
		waited = true
		select {
		case <-ctx.Done():
			return waited, false
		case <-notify:
		case <-time.After(time.Until(heldUntil)):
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
			"[t]%s connections on this network went silent right after their handshake; %s waits up to %s while another mode carries\n",
			mode,
			mode,
			hold,
		)
	}
}
