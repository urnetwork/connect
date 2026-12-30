package connect

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// The platform's clock as this device measures it, and how far the device's
// own clock is off it (owner 2026-12-18: "Server-clock offset + tell the
// user").
//
// The platform signs each contract with an absolute deadline on its own clock
// (StoredContract.expiration_time_unix_milli, an hour after the contract's
// creation on the platform's database clock, server
// model/subscription_contract_expiration.go). Judged against the device's own
// clock, a device more than about an hour fast dropped every contract as
// expired the moment it arrived, and the user saw "Can't reach URnetwork": the
// contract waits timed out and the window rebuilds read platform-unreachable.
// Windows dual-boot and virtual machines that read the hardware clock as local
// time are the common cases (a Windows VM 8 hours fast failed this way). A
// device whose clock is slow kept using contracts past their deadline, which
// the platform and every provider on a correct clock refuse. Every signed
// deadline the device judges is judged here instead, on platform time: the
// device time plus the measured offset (Now, At, DeviceTime).
//
// Where the offset comes from. A sample is one answer of the platform to a
// request this device made itself, timed by the device between the request's
// send and the answer's receipt. The platform's time when it answered lies
// between the two, so a sample bounds the offset (platform minus device) to an
// interval as wide as the request's round trip:
//
//	[T - receive, T + resolution - send]
//
// Two answers carry T:
//   - each contract in a create-contract answer: its id is a ULID the platform
//     mints when it creates the contract (server.NewId, connect id.go), to the
//     millisecond (ContractManager.createContract);
//   - an out-of-band control answer's HTTP Date header, to the second
//     (BringYourApi.SetPlatformClock), so a provider, which takes contracts but
//     makes none until it has carried traffic, measures at its registration.
//
// Both ride inside the TLS session the device opened to the platform's own
// names, so nothing on the path can write them: a hostile network can only
// hold an answer back, and a held answer only widens its interval, never moves
// it off the true offset. A peer's contract is never a sample, though its
// bytes carry the platform's signature: a peer can present an old contract,
// and a contract's own time must not vouch for its own freshness. The
// platform-auth and signer certificate dates, the extender seed and record
// dates, and TLS certificate dates stay on the device clock: they are the
// checks that authenticate the platform these samples come from, and an
// offset measured over the channel they authenticate must not relax them
// (net_extender_seed.go: "nothing here ever relaxes a check because the clock
// looks wrong").
//
// The bounds (PlatformClockSettings):
//   - a sample whose request took longer than MaxRoundTrip is refused, so a
//     network that holds answers moves the estimate by at most half of it;
//   - the estimate is the intersection of the samples that agree. A sample
//     that disagrees with it moves it only when a second, later sample agrees
//     with the first (a clock step), so one forged timestamp never moves an
//     established estimate (but the first after a sleep, below);
//   - an offset beyond MaxOffset is measured and reported as skew, never
//     applied: judgment stays on the device clock;
//   - a sample beyond MaxMeasuredOffset is refused as no clock at all.
//
// With no sample yet, Now is the device time: the rule before any offset was
// measured, which is also what a device with a correct clock keeps (MinOffset).
// A create-contract answer is measured before its contracts are queued, so
// every contract the device took itself is judged with an offset.
//
// The offset is kept against the device's wall clock, which runs on through a
// sleep, and each read checks the wall clock against Go's monotonic clock
// since the estimate was last measured. A wall clock that went back further
// than the monotonic clock (a user who sets a fast clock right, an NTP step)
// moves the offset by exactly the step. One that went forward further is a
// sleep or a step forward, which the device cannot tell apart: the estimate is
// kept, and the next sample that disagrees replaces it without waiting for a
// second.
//
// Safe for concurrent use. A nil *PlatformClock is the device clock.
type PlatformClock struct {
	settings *PlatformClockSettings
	// the device's wall clock: time.Now outside tests
	deviceNow func() time.Time
	// the device's monotonic clock at a reading of deviceNow, since the clock
	// was made: the reading's own monotonic time outside tests, so a read
	// costs one time.Now. A test steps the wall clock alone by reading the
	// monotonic clock apart from it.
	monotonicOf func(deviceTime time.Time) time.Duration

	stateLock sync.Mutex
	state     platformClockState
	// what readers apply, published under stateLock and read without it
	view atomic.Pointer[platformClockView]

	skewListeners *CallbackList[func(PlatformClockSkew)]
}

type PlatformClockSettings struct {
	// The longest round trip of a request whose answer is a sample. 15s is the
	// client strategy's RequestTimeout, the whole budget of one request,
	// retries included: every answer in time is a sample, and a network that
	// holds answers moves the estimate by at most 7.5s, against the two
	// minutes (SendBufferSettings.ContractExpirationMargin) by which a sender
	// retires a contract ahead of its deadline.
	MaxRoundTrip time.Duration
	// Offsets smaller than this are not applied. A second: well inside any
	// deadline's margin, and a device whose clock is right judges exactly as
	// it always did, unmoved by a round trip's asymmetry.
	MinOffset time.Duration
	// The largest offset applied. 24 hours: a clock that reads the hardware
	// clock as local time is off by its time zone, at most 14 hours, and a
	// clock set a day wrong is off by 24. Farther than this, the clock is
	// reported as wrong and judgment stays on it; a forged timestamp moves
	// judgment by at most this much, and only until two honest samples agree.
	MaxOffset time.Duration
	// Samples farther than this are refused: a year. A device clock that far
	// off cannot check the platform's TLS certificates at all, so such a
	// sample is not the platform's answer to a device that can reach it.
	MaxMeasuredOffset time.Duration
	// The skew reported as a wrong clock (PlatformClockSkew.Wrong) once the
	// measured offset is certainly past it, beyond its uncertainty. 5 minutes:
	// the smallest allowance among the checks that stay on the device clock
	// (ExtenderSeedClockSkew; the platform-auth certificates allow 10 minutes
	// and are backdated an hour). Inside it nothing the device checks fails
	// for the clock; past it the extender path, and later the platform's
	// post-quantum checks, refuse, as other apps on the device may.
	SkewThreshold time.Duration
	// How far a sample may disagree with the estimate and still be the same
	// clock: the newer sample is taken without a second to confirm it. 2s
	// covers the platform's own hosts (the contract id, the database clock of
	// the deadline and the Date of the front come from three) and a few
	// seconds of a device clock's drift.
	Slack time.Duration
	// How fast an estimate loses precision with no sample, as a fraction of
	// the monotonic time since its last sample: 200 ppm, a free-running quartz
	// clock's drift with margin. A clock that is wrong is often not
	// synchronized at all.
	DriftRate float64
	// A difference between the wall clock and the monotonic clock since the
	// last sample larger than this is a step of the device clock. 10s is past
	// an NTP slew's few hundred ppm over the hours between samples.
	StepThreshold time.Duration
}

func DefaultPlatformClockSettings() *PlatformClockSettings {
	return &PlatformClockSettings{
		MaxRoundTrip:      15 * time.Second,
		MinOffset:         1 * time.Second,
		MaxOffset:         24 * time.Hour,
		MaxMeasuredOffset: 365 * 24 * time.Hour,
		SkewThreshold:     5 * time.Minute,
		Slack:             2 * time.Second,
		DriftRate:         200e-6,
		StepThreshold:     10 * time.Second,
	}
}

// How far the device clock is off the platform's, as last measured.
type PlatformClockSkew struct {
	// Whether any sample has been taken. False reads as a right clock.
	Known bool
	// The device clock minus the platform's: positive when the device clock
	// is ahead, negative when it is behind.
	DeviceAhead time.Duration
	// Half the width of the interval the offset is known to lie in.
	Uncertainty time.Duration
	// The device clock is off by more than SkewThreshold beyond the
	// uncertainty: the user should set it right.
	Wrong bool
	// The offset is applied to the deadlines the device judges: Known, and
	// DeviceAhead between MinOffset and MaxOffset.
	Applied bool
}

// An interval of the offset, platform minus device, as of a device wall time
// and the monotonic time read with it.
type platformClockInterval struct {
	lo     time.Duration
	hi     time.Duration
	anchor platformClockAnchor
}

// A reading of both device clocks at once.
type platformClockAnchor struct {
	wall      time.Time
	monotonic time.Duration
}

// The wall clock's move from `self` to `other` beyond the monotonic clock's:
// negative when the wall clock went back. Zero unless `other` is later on the
// monotonic clock: a step is judged going forward only.
func (self platformClockAnchor) jump(other platformClockAnchor) time.Duration {
	monotonic := other.monotonic - self.monotonic
	if monotonic <= 0 {
		return 0
	}
	return other.wall.Sub(self.wall) - monotonic
}

func (self platformClockInterval) overlaps(other platformClockInterval, slack time.Duration) bool {
	return self.lo-slack <= other.hi && other.lo <= self.hi+slack
}

func (self platformClockInterval) mid() time.Duration {
	return self.lo + (self.hi-self.lo)/2
}

type platformClockState struct {
	known   bool
	current platformClockInterval
	// a sample that disagreed with current, waiting for a second to agree
	pending *platformClockInterval
	// the wall clock went forward past the monotonic clock since current was
	// measured: a sleep or a step; the next disagreeing sample replaces current
	unsure bool
}

type platformClockView struct {
	known   bool
	applied time.Duration
	// the reads check steps against it
	anchor platformClockAnchor
	skew   PlatformClockSkew
}

func NewPlatformClock(settings *PlatformClockSettings) *PlatformClock {
	monotonicBase := time.Now()
	return newPlatformClock(settings, time.Now, func(deviceTime time.Time) time.Duration {
		// a time with no monotonic reading reads its wall time, which never
		// counts as a step
		return deviceTime.Sub(monotonicBase)
	})
}

// A clock on a test's device wall clock, whose monotonic clock runs apart.
func newPlatformClockWithDeviceNow(settings *PlatformClockSettings, deviceNow func() time.Time) *PlatformClock {
	monotonicBase := time.Now()
	return newPlatformClock(settings, deviceNow, func(time.Time) time.Duration {
		return time.Since(monotonicBase)
	})
}

func newPlatformClock(
	settings *PlatformClockSettings,
	deviceNow func() time.Time,
	monotonicOf func(deviceTime time.Time) time.Duration,
) *PlatformClock {
	if settings == nil {
		settings = DefaultPlatformClockSettings()
	}
	clock := &PlatformClock{
		settings:      settings,
		deviceNow:     deviceNow,
		monotonicOf:   monotonicOf,
		skewListeners: NewCallbackList[func(PlatformClockSkew)](),
	}
	clock.view.Store(&platformClockView{})
	return clock
}

// Both device clocks at a reading of the wall clock.
func (self *PlatformClock) anchorAt(deviceTime time.Time) platformClockAnchor {
	return platformClockAnchor{
		wall:      deviceTime.Round(0),
		monotonic: self.monotonicOf(deviceTime),
	}
}

// The platform's time now. The device's time while nothing is known.
func (self *PlatformClock) Now() time.Time {
	if self == nil {
		return time.Now()
	}
	return self.At(self.deviceNow())
}

// The platform's time at the device time `deviceTime`, as the offset now
// stands.
func (self *PlatformClock) At(deviceTime time.Time) time.Time {
	if self == nil {
		return deviceTime
	}
	return deviceTime.Add(self.appliedOffsetAt(deviceTime))
}

// The device time at which the platform's clock reads `platformTime`: the
// local time to wait for, or compare with time.Now, for a deadline the
// platform set. Zero stays zero.
func (self *PlatformClock) DeviceTime(platformTime time.Time) time.Time {
	if self == nil || platformTime.IsZero() {
		return platformTime
	}
	return platformTime.Add(-self.appliedOffsetAt(self.deviceNow()))
}

// Whether a signed deadline in Unix milliseconds has passed, on platform time.
// Equality has passed, as the contract deadline's own rule.
func (self *PlatformClock) deadlinePassed(deadlineUnixMilli int64) bool {
	return deadlineUnixMilli <= self.Now().UnixMilli()
}

// The latest measurement.
func (self *PlatformClock) Skew() PlatformClockSkew {
	if self == nil {
		return PlatformClockSkew{}
	}
	self.appliedOffsetAt(self.deviceNow())
	return self.view.Load().skew
}

// Calls `listener` after each change of the skew: Known, Wrong or Applied, or
// DeviceAhead by a second or more. Calls run on their own goroutine; read the
// latest with Skew. Returns the removal.
func (self *PlatformClock) AddSkewListener(listener func(PlatformClockSkew)) func() {
	if self == nil {
		return func() {}
	}
	callbackId := self.skewListeners.Add(listener)
	return func() {
		self.skewListeners.Remove(callbackId)
	}
}

// Records an answer of the platform to this device's own request: the
// platform's clock read `platformTime`, to within `resolution`, at some moment
// between `sendTime` and `receiveTime` of the device clock (each a time.Now,
// with its monotonic reading, `receiveTime` just now). Returns whether it was
// taken as a sample; see the bounds above.
func (self *PlatformClock) Observe(platformTime time.Time, resolution time.Duration, sendTime time.Time, receiveTime time.Time) bool {
	if self == nil || platformTime.IsZero() {
		return false
	}
	roundTrip := receiveTime.Sub(sendTime)
	if roundTrip < 0 || self.settings.MaxRoundTrip < roundTrip {
		return false
	}
	// a step of the device clock inside the round trip leaves the two ends on
	// different clocks
	if self.settings.Slack < absDuration(receiveTime.Round(0).Sub(sendTime.Round(0))-roundTrip) {
		return false
	}
	anchor := self.anchorAt(receiveTime)
	sample := platformClockInterval{
		lo:     platformTime.Round(0).Sub(receiveTime.Round(0)),
		hi:     platformTime.Round(0).Add(max(0, resolution)).Sub(sendTime.Round(0)),
		anchor: anchor,
	}
	if self.settings.MaxMeasuredOffset < absDuration(sample.mid()) {
		return false
	}

	self.stateLock.Lock()
	previous := self.view.Load().skew
	state := &self.state
	if state.known {
		self.advanceWithLock(anchor)
	}
	switch {
	case !state.known:
		state.known = true
		state.current = sample
		state.pending = nil
		state.unsure = false
	case state.current.overlaps(sample, 0):
		state.current = platformClockInterval{
			lo:     max(state.current.lo, sample.lo),
			hi:     min(state.current.hi, sample.hi),
			anchor: anchor,
		}
		state.pending = nil
		state.unsure = false
	case state.current.overlaps(sample, self.settings.Slack):
		// the same clock, a little apart: the newer sample
		state.current = sample
		state.pending = nil
		state.unsure = false
	case state.unsure:
		state.current = sample
		state.pending = nil
		state.unsure = false
	case state.pending != nil && state.pending.overlaps(sample, self.settings.Slack):
		// a second sample agrees with the first that disagreed: a step
		pending := *state.pending
		if pending.overlaps(sample, 0) {
			state.current = platformClockInterval{
				lo:     max(pending.lo, sample.lo),
				hi:     min(pending.hi, sample.hi),
				anchor: anchor,
			}
		} else {
			state.current = sample
		}
		state.pending = nil
	default:
		state.pending = &sample
	}
	self.publishWithLock()
	next := self.view.Load().skew
	self.stateLock.Unlock()

	self.notifySkew(previous, next)
	return true
}

// Records an HTTP answer of the platform: its Date header, to the second.
func (self *PlatformClock) observeHttpDate(header http.Header, sendTime time.Time, receiveTime time.Time) bool {
	if self == nil || header == nil {
		return false
	}
	date := header.Get("Date")
	if date == "" {
		return false
	}
	platformTime, err := http.ParseTime(date)
	if err != nil {
		return false
	}
	return self.Observe(platformTime, time.Second, sendTime, receiveTime)
}

// Records the contracts of a create-contract answer: each contract id's time,
// to the millisecond. A result with no contract, or whose stored bytes do not
// decode, records nothing.
func (self *PlatformClock) observeContractIds(contractIds []Id, sendTime time.Time, receiveTime time.Time) {
	if self == nil {
		return
	}
	for _, contractId := range contractIds {
		self.Observe(contractId.Time(), time.Millisecond, sendTime, receiveTime)
	}
}

// The applied offset at device time `deviceTime`, after accounting for a step
// of the device clock between the estimate's measure and it. A time from
// before the measure, or with no monotonic reading, finds no step.
func (self *PlatformClock) appliedOffsetAt(deviceTime time.Time) time.Duration {
	view := self.view.Load()
	if !view.known {
		return 0
	}
	now := self.anchorAt(deviceTime)
	if self.settings.StepThreshold < absDuration(view.anchor.jump(now)) {
		self.stateLock.Lock()
		previous := self.view.Load().skew
		if self.state.known {
			self.advanceWithLock(now)
			self.publishWithLock()
		}
		view = self.view.Load()
		self.stateLock.Unlock()
		self.notifySkew(previous, view.skew)
	}
	return view.applied
}

// Moves the estimate (and a pending sample) to `now`: wider by the drift
// since it was measured, and by a step of the device clock.
func (self *PlatformClock) advanceWithLock(now platformClockAnchor) {
	state := &self.state
	advance := func(interval *platformClockInterval) bool {
		monotonic := now.monotonic - interval.anchor.monotonic
		if monotonic <= 0 {
			return true
		}
		jump := interval.anchor.jump(now)
		if self.settings.MaxMeasuredOffset < absDuration(jump) {
			// no clock at all: start over on the device clock
			return false
		}
		drift := time.Duration(float64(monotonic) * self.settings.DriftRate)
		interval.lo -= drift
		interval.hi += drift
		if jump < -self.settings.StepThreshold {
			// the wall clock went back: the offset grew by exactly that much
			interval.lo -= jump
			interval.hi -= jump
		} else if self.settings.StepThreshold < jump && interval == &state.current {
			state.unsure = true
		}
		interval.anchor = now
		return true
	}
	if !advance(&state.current) {
		*state = platformClockState{}
		return
	}
	if state.pending != nil && !advance(state.pending) {
		state.pending = nil
	}
}

func (self *PlatformClock) publishWithLock() {
	state := &self.state
	view := &platformClockView{}
	if state.known {
		offset := state.current.mid()
		uncertainty := (state.current.hi - state.current.lo) / 2
		applied := self.settings.MinOffset <= absDuration(offset) && absDuration(offset) <= self.settings.MaxOffset
		view.known = true
		view.anchor = state.current.anchor
		if applied {
			view.applied = offset
		}
		view.skew = PlatformClockSkew{
			Known:       true,
			DeviceAhead: -offset,
			Uncertainty: uncertainty,
			Wrong:       self.settings.SkewThreshold < absDuration(offset)-uncertainty,
			Applied:     applied,
		}
	}
	self.view.Store(view)
}

func (self *PlatformClock) notifySkew(previous PlatformClockSkew, next PlatformClockSkew) {
	if previous.Known == next.Known && previous.Wrong == next.Wrong && previous.Applied == next.Applied &&
		absDuration(previous.DeviceAhead-next.DeviceAhead) < time.Second {
		return
	}
	listeners := self.skewListeners.Get()
	if len(listeners) == 0 {
		return
	}
	go HandleError(func() {
		for _, listener := range listeners {
			HandleError(func() {
				listener(next)
			})
		}
	})
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// The clock an HTTP request's answer is a sample for, when the request is an
// answer of the platform to this device (BringYourApi.SetPlatformClock).
type platformClockContextKey struct{}

func withPlatformClock(ctx context.Context, clock *PlatformClock) context.Context {
	if clock == nil {
		return ctx
	}
	return context.WithValue(ctx, platformClockContextKey{}, clock)
}

func platformClockFromContext(ctx context.Context) *PlatformClock {
	clock, _ := ctx.Value(platformClockContextKey{}).(*PlatformClock)
	return clock
}
