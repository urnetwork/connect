package connect

// transport_refusal_hold.go -- whether a transport waits out the platform's
// refusal of its dials rather than trying to connect. The owner's connect
// window leaves such a wait out of the user's stalls, as it does a wait for
// memory budget (sdk transport_connect.go).
//
// The platform refuses a dial it will not serve yet, and the runner waits:
//   - a 429, or a QUIC connection cap close, from the front's limits on the
//     device's address, and a refusal of the dial's key exchange, each of
//     which holds the runner's next dial, a 429 without Retry-After by the
//     runner's ordinary wait (transport_retry_after.go);
//   - a definitive refusal of the credential, which holds every dial of the
//     transport until a new credential or the hold's end
//     (transport_credential_refusal.go).
// The device is not trying to connect then, and the wait says nothing about
// its network, which reached the platform. The transport read connecting
// through each such wait, so a 20 s Retry-After read as a 20 s connect stall
// and raised "Poor signal" (cellular-1210 §2.7).
//
// Each mode runner reports its phase: trying while it paces, dials or waits
// out an ordinary backoff; refused while it waits out a refusal; idle while it
// waits on anything else, such as a better mode carrying the transport, h1's
// progress, a hold of its path, or the owner's hold. None of those is a dial.
// The transport is refused (PlatformTransportStateRefused) while at least one
// runner is refused and none is trying, and a change notifies the connect
// watchers (ConnectedNotify).

import (
	"sync"
)

// What a mode runner is doing about connecting.
type platformRunnerPhase int

const (
	// waits on something other than a dial
	platformRunnerIdle platformRunnerPhase = iota
	// paces, dials, or waits out an ordinary backoff
	platformRunnerTrying
	// waits out a refusal of the platform
	platformRunnerRefused
)

// The phases of a transport's mode runners, and whether they hold the
// transport refused.
type platformRunnerPhases struct {
	// called outside the lock when refused changes
	onChange func()

	stateLock sync.Mutex
	nextId    uint64
	phases    map[uint64]platformRunnerPhase
	refused   bool
}

func newPlatformRunnerPhases(onChange func()) *platformRunnerPhases {
	return &platformRunnerPhases{
		onChange: onChange,
		phases:   map[uint64]platformRunnerPhase{},
	}
}

// One mode runner's report, idle until it says otherwise. Nil-safe: a
// transport a fixture built without its constructor tracks no runner.
type platformRunner struct {
	phases *platformRunnerPhases
	id     uint64
}

// Registers a mode runner, which closes its report when it returns.
func (self *platformRunnerPhases) register() *platformRunner {
	if self == nil {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.nextId += 1
	self.phases[self.nextId] = platformRunnerIdle
	return &platformRunner{
		phases: self,
		id:     self.nextId,
	}
}

// Whether at least one runner waits out a refusal and none tries to connect.
func (self *platformRunnerPhases) refusedNow() bool {
	if self == nil {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.refused
}

// Sets the runner's phase, or with remove its end, and notifies a change of
// refused.
func (self *platformRunnerPhases) update(id uint64, phase platformRunnerPhase, remove bool) {
	changed := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if _, ok := self.phases[id]; !ok {
			return false
		}
		if remove {
			delete(self.phases, id)
		} else {
			self.phases[id] = phase
		}
		refusedCount := 0
		tryingCount := 0
		for _, runnerPhase := range self.phases {
			switch runnerPhase {
			case platformRunnerRefused:
				refusedCount += 1
			case platformRunnerTrying:
				tryingCount += 1
			}
		}
		refused := 0 < refusedCount && tryingCount == 0
		if refused == self.refused {
			return false
		}
		self.refused = refused
		return true
	}()
	if changed && self.onChange != nil {
		self.onChange()
	}
}

func (self *platformRunner) set(phase platformRunnerPhase) {
	if self != nil {
		self.phases.update(self.id, phase, false)
	}
}

// Ends the runner's report.
func (self *platformRunner) close() {
	if self != nil {
		self.phases.update(self.id, platformRunnerIdle, true)
	}
}
