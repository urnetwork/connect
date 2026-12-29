package connect

// transfer_route_carrier_receive.go -- what a client's carrier reads, as
// evidence that the device's own link delivers.
//
// A window client's exit timers take their short bounds only while the
// device's link delivers (transfer_link_evidence.go). The tunnel's return
// traffic shows that only while some exit sends to the device: with one exit,
// as a Fixed IP window has, or on an idle tunnel, a provider that is gone left
// nothing to read, and it kept its exit for the full bound. The platform
// transport's readers record every read here, the platform's heartbeats
// included (they follow the transport's pings, every 5 s), so a carrier that
// reads shows the link delivers whatever the exits send.
//
// A carrier's reads form runs: a gap longer than carrierReceiveRunBreak ends
// one, and the next read starts another. A carrier that came up again starts
// over (CarrierUpSince).
//
// A carrier that read before and then reads nothing for longer than the break
// is silent: a fade, or a carrier NAT rebind the device never reports, has
// black-holed it while it stays registered. The exit timers hold while it is
// silent and count from the end of the silence, and the multi client re-dials
// it (MultiClientSettings.CarrierSilenceTimeout), so the dead connection is
// replaced before any exit is judged on it.
//
// How long a carrier has read nothing counts the host's sleep (hostElapsed): a
// connection the host slept on may be gone, so it is silent at the wake until it
// reads again. It does not follow the wall clock back: a carrier that died
// before the clock was set back goes silent on time. The times returned for the
// exit timers to count from are time.Now readings as those timers' own are, so
// they compare in the order they were taken, and no sleep counts against an
// exit.

import (
	"runtime"
	"time"
)

// Records that a carrier read something from the platform. Called by the
// platform transport's readers on every read; the stamp is rewritten at most
// once per uplinkStampCoarseness. Safe on a nil route manager and from any
// goroutine.
func (self *RouteManager) noteCarrierReceive() {
	if self == nil {
		return
	}
	self.noteCarrierReceiveAt(time.Now())
}

func (self *RouteManager) noteCarrierReceiveAt(now time.Time) {
	receivedAt := self.carrierReceivedTime.Load()
	if !receivedAt.IsZero() && receivedAt.elapsed(now) < uplinkStampCoarseness {
		return
	}
	if !receivedAt.IsZero() {
		if sleep := receivedAt.slept(now); carrierMinSleep <= sleep {
			self.carrierReadAfterSleep.Store(&carrierReadAfterSleep{sleep: sleep, readTime: now})
		}
	}
	if receivedAt.IsZero() || self.carrierReceiveRunBreak < receivedAt.elapsed(now) {
		self.carrierReceivingSinceTime.Store(now)
	}
	self.carrierReceivedTime.Store(now)
}

// The shortest sleep of the host that counts between two of a carrier's reads.
// Awake, the wall clock and the monotonic one part by a second or so (hostSlept).
const carrierMinSleep = 2 * time.Second

// A carrier's first read after a sleep of the host. What it read may have waited
// in the system since before the sleep, so it does not show that the carrier
// lives.
type carrierReadAfterSleep struct {
	// how long the host slept since the read before
	sleep    time.Duration
	readTime time.Time
}

// How long the host slept at now since the carrier last read something, or
// before a first read after a sleep that is less than awakeTimeout old. Zero for
// no such sleep, and while no carrier has read anything. Lock-free.
func (self *RouteManager) carrierSlept(now time.Time, awakeTimeout time.Duration) time.Duration {
	if self == nil {
		return 0
	}
	receivedAt := self.carrierReceivedTime.Load()
	if receivedAt.IsZero() {
		return 0
	}
	if sleep := receivedAt.slept(now); carrierMinSleep <= sleep {
		return sleep
	}
	read := self.carrierReadAfterSleep.Load()
	if read == nil || awakeTimeout <= now.Sub(read.readTime) {
		return 0
	}
	return read.sleep
}

// How long the host slept at now since the carrier last showed that it lives: since
// it read something or the newest one came up, or right before its only read since
// then. What it read first after a sleep may have waited in the system all along, so it
// shows nothing once carrierReadOnTimeout passed without another read. Zero for no such
// sleep, for a carrier that read on after it, when a new one came up after it, also
// beside the old one, and while none is up or none has read anything. Lock-free.
func (self *RouteManager) carrierSleptUnheard(now time.Time) time.Duration {
	if self == nil {
		return 0
	}
	heardAt := self.carrierReceivedTime.Load()
	if self.carrierUpSinceTime.Load().IsZero() || heardAt.IsZero() {
		return 0
	}
	registeredAt := self.carrierRegisteredTime.Load()
	if heardAt.time().Before(registeredAt.time()) {
		heardAt = registeredAt
	}
	if sleep := heardAt.slept(now); carrierMinSleep <= sleep {
		return sleep
	}
	if registeredAt.slept(now) < carrierMinSleep {
		// nothing waited for a carrier that came up after the sleep
		return 0
	}
	read := self.carrierReadAfterSleep.Load()
	if read == nil || hostTimeOf(read.readTime) != heardAt || now.Sub(read.readTime) < carrierReadOnTimeout {
		return 0
	}
	return read.sleep
}

// How soon a carrier that lives and is used reads again after its first read.
const carrierReadOnTimeout = 500 * time.Millisecond

// One wait for an app to send something, shared by everything that waits.
type appSendWait struct {
	notify chan struct{}
	// how long the host slept since an app last sent something, for who was notified
	sleep time.Duration
}

// Records that an app sends something for the carrier, at most once per
// uplinkStampCoarseness. The first time after a sleep of the host ends the waits for
// it. Without a lock and without an allocation. Of two packets that apps send at the
// same moment the later one's time stands, for which one of them may wait for the few
// steps of the other's store.
func (self *RouteManager) noteAppSend(now time.Time) {
	if self == nil {
		return
	}
	sentAt := self.appSentTime.Load()
	awake := self.appSentTime.awake(now)
	if awake && sentAt.elapsed(now) < uplinkStampCoarseness {
		return
	}
	for {
		if self.appSendStoreForTest != nil {
			self.appSendStoreForTest(now)
		}
		if self.appSentTime.storeLatest(now) {
			break
		}
		runtime.Gosched()
	}
	if awake {
		return
	}
	if wait := self.appSendWait.Swap(nil); wait != nil {
		wait.sleep = sentAt.slept(now)
		close(wait.notify)
	}
}

// Notifies of the first thing that an app sends for the carrier after a sleep of the
// host: once for each sleep, so that who ends a wait with it does so once. Take it
// before appSentAwake, so that nothing is missed between the two.
func (self *RouteManager) awaitAppSend() *appSendWait {
	if self == nil {
		return &appSendWait{}
	}
	for {
		wait := self.appSendWait.Load()
		if wait == nil {
			wait = &appSendWait{notify: make(chan struct{})}
			if !self.appSendWait.CompareAndSwap(nil, wait) {
				continue
			}
		}
		return wait
	}
}

// Whether an app has sent something for the carrier since the host last slept.
func (self *RouteManager) appSentAwake(now time.Time) bool {
	return self.appSentTime.awake(now)
}

// The carrier's reads at now: whether it reads within carrierReceiveRunBreak,
// and since when its run of reads has lasted. Reads before the carrier last
// came up (CarrierUpSince) belong to a carrier that is gone. Not receiving
// while no carrier is up, no carrier has read since it came up, or the route
// manager keeps no runs. Lock-free.
func (self *RouteManager) carrierReceiving(now time.Time) (receiving bool, receivingSince time.Time) {
	if self == nil || self.carrierReceiveRunBreak <= 0 {
		return false, time.Time{}
	}
	carrierUpSince := self.CarrierUpSince()
	receivedAt := self.carrierReceivedTime.Load()
	if carrierUpSince.IsZero() || receivedAt.IsZero() {
		return false, time.Time{}
	}
	if receivedAt.time().Before(carrierUpSince) || self.carrierReceiveRunBreak < receivedAt.elapsed(now) {
		return false, time.Time{}
	}
	receivingSince = self.carrierReceivingSinceTime.Load().time()
	if receivingSince.Before(carrierUpSince) {
		receivingSince = carrierUpSince
	}
	return true, receivingSince
}

// Whether the carrier has gone silent at now: it has read from the platform
// before, and nothing, not even a heartbeat, for longer than
// carrierReceiveRunBreak since its last read or since it came up, whichever is
// later. silentSince is that later time, the carrier's last sign of life. A
// carrier that never read, as one whose transport records no reads, is never
// silent: it gives no evidence either way. Lock-free.
func (self *RouteManager) carrierSilent(now time.Time) (silent bool, silentSince hostTime) {
	if self == nil || self.carrierReceiveRunBreak <= 0 {
		return false, hostTime{}
	}
	carrierUpSince := self.carrierUpSinceTime.Load()
	silentSince = self.carrierReceivedTime.Load()
	if carrierUpSince.IsZero() || silentSince.IsZero() {
		return false, hostTime{}
	}
	if silentSince.time().Before(carrierUpSince.time()) {
		silentSince = carrierUpSince
	}
	if silentSince.elapsed(now) <= self.carrierReceiveRunBreak {
		return false, hostTime{}
	}
	return true, silentSince
}
