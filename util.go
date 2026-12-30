package connect

import (
	"context"
	"os"
	"os/signal"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	// "fmt"
	// "runtime/debug"
	// "strings"
	// "encoding/json"
	// "reflect"
	mathrand "math/rand/v2"
)

type Monitor struct {
	mutex  sync.Mutex
	notify chan struct{}
}

// resetOrCreateTimer lazily creates a timer and otherwise reuses it. Go 1.23+
// guarantees Reset cannot expose a stale value from the previous setting, so
// callers only need to serialize access to the timer and Stop it when a
// non-timer select arm wins. A Reset is counted in the timer census under the
// generic site.
func resetOrCreateTimer(timer **time.Timer, timeout time.Duration) <-chan time.Time {
	return resetOrCreateCensusTimer(timer, timeout, TimerCensusSiteTimer)
}

// resetOrCreateTimer for a caller with a timer census site of its own. The
// census counts the Reset, which moves the timer if it is pending or still in
// its P's heap; the create is an insert and is not counted.
func resetOrCreateCensusTimer(timer **time.Timer, timeout time.Duration, site TimerCensusSite) <-chan time.Time {
	if *timer == nil {
		*timer = time.NewTimer(timeout)
	} else {
		(*timer).Reset(timeout)
		censusTimerReset(site, timeout)
	}
	return (*timer).C
}

func NewMonitor() *Monitor {
	return &Monitor{
		notify: make(chan struct{}),
	}
}

func (self *Monitor) NotifyChannel() chan struct{} {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.notify
}

func (self *Monitor) NotifyAll() chan struct{} {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	close(self.notify)
	self.notify = make(chan struct{})
	return self.notify
}

// MonitorValue pairs a value with its change notification so the two halves of
// the monitor contract cannot be separated. A bare `Monitor` leaves both halves
// to the caller — every mutation must remember to notify, and every consumer
// must subscribe immediately before its read — and both are silent when missed:
// forgetting to notify parks the waiter forever, subscribing across a blocking
// wait re-wakes it on state it already read. `MonitorValue` makes neither
// representable. The value can only be read together with a channel armed at the
// instant of the read (`Get`), and can only be written through `Set`/`Update`,
// which notify inside the same critical section.
//
// `Set` notifies only when the value actually changes. That is what lets a
// consumer that both reads and writes the value — an election loop that picks
// the mode it also watches — converge instead of waking itself forever.
//
// Methods are safe for concurrent use. `Update`'s function runs under the lock,
// so it must not call back into this value.
type MonitorValue[T comparable] struct {
	stateLock sync.Mutex
	value     T
	notify    chan struct{}
}

func NewMonitorValue[T comparable](value T) *MonitorValue[T] {
	return &MonitorValue[T]{
		value:  value,
		notify: make(chan struct{}),
	}
}

// Get returns the current value and a channel that closes on the next change.
// The pair is taken atomically, so no change can slip between the read and the
// subscribe. Act on the value, then wait on the channel — never wait in between.
func (self *MonitorValue[T]) Get() (T, chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.value, self.notify
}

// Value returns the current value without subscribing. Use it only where no wait
// follows; anything that waits for a change must use `Get`.
func (self *MonitorValue[T]) Value() T {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.value
}

// Set stores the value, notifying the waiters when it changed. It reports
// whether it changed.
func (self *MonitorValue[T]) Set(value T) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.setWithLock(value)
}

// Update applies f to the current value and stores the result, notifying the
// waiters when it changed. It reports whether it changed. f runs under the lock.
func (self *MonitorValue[T]) Update(f func(T) T) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.setWithLock(f(self.value))
}

func (self *MonitorValue[T]) setWithLock(value T) bool {
	if self.value == value {
		return false
	}
	self.value = value
	close(self.notify)
	self.notify = make(chan struct{})
	return true
}

// memoryShedders are callbacks that drop recoverable caches (resolver caches, pooled
// connections, affinity maps) so a memory-constrained host can shed before it approaches
// its process memory limit.
var memoryShedders = NewCallbackList[func()]()

// AddMemoryShedder registers a callback invoked by ShedMemory. It returns an unregister
// closure; an owner must unregister its shedder when it closes.
func AddMemoryShedder(shed func()) func() {
	callbackId := memoryShedders.Add(shed)
	return func() {
		memoryShedders.Remove(callbackId)
	}
}

// ShedMemory invokes the registered shedders. The host calls this on its memory pressure
// signal (e.g. the iOS network extension pressure warning) to drop recoverable caches.
func ShedMemory() {
	for _, shed := range memoryShedders.Get() {
		HandleError(shed)
	}
}

// quietMemoryShedders are callbacks that drop the state no memory budget counts and
// live traffic rebuilds (the address association table). ShedMemory's own list drops
// them too.
var quietMemoryShedders = NewCallbackList[func()]()

// AddQuietMemoryShedder registers a callback invoked by ShedQuietMemory. It returns an
// unregister closure; an owner must unregister its shedder when it closes.
func AddQuietMemoryShedder(shed func()) func() {
	callbackId := quietMemoryShedders.Add(shed)
	return func() {
		quietMemoryShedders.Remove(callbackId)
	}
}

// ShedQuietMemory invokes the quiet shedders. The host calls this at a pause in the
// traffic, without memory pressure: the resolver's answers and the pooled connections,
// which the next page needs and a budget counts, stay (ShedMemory drops those too).
func ShedQuietMemory() {
	for _, shed := range quietMemoryShedders.Get() {
		HandleError(shed)
	}
}

// networkChangeListeners are callbacks fired when the host reports a network path change
// (wifi<->cell, interface change). Components that hold long-lived connections over the
// OLD path subscribe to fail over immediately — a platform transport closes its live
// connection and re-dials — instead of discovering the dead socket via ping timeouts
// seconds later.
var networkChangeListeners = NewCallbackList[func()]()

// networkQualityChangeListeners receive app-reported radio or path-quality
// changes that do not require rebuilding a working transport. Callbacks must
// only enqueue their work: the host may call this from an OS listener thread.
var networkQualityChangeListeners = NewCallbackList[func()]()

// networkPathGeneration counts hard network changes (NetworkChanged). A quality
// remeasurement coalesces notifications inside its quiet interval
// (SendBufferSettings.WindowQualityRemeasureInterval), which is right for a stream of signal hints on one path; a notification from
// a newer path generation starts a new measurement regardless, because the path
// the previous one measured is gone. The process has one host network, so the
// count is process-wide; each coalescing owner records the newest it accepted.
var networkPathGeneration atomic.Uint64

// AddNetworkChangeListener registers a callback invoked by NetworkChanged. It returns an
// unregister closure; an owner must unregister when it closes.
func AddNetworkChangeListener(listener func()) func() {
	callbackId := networkChangeListeners.Add(listener)
	return func() {
		networkChangeListeners.Remove(callbackId)
	}
}

// AddNetworkQualityChangeListener registers a callback invoked by
// NetworkQualityChanged. It returns an unregister closure; an owner must
// unregister when it closes.
func AddNetworkQualityChangeListener(listener func()) func() {
	callbackId := networkQualityChangeListeners.Add(listener)
	return func() {
		networkQualityChangeListeners.Remove(callbackId)
	}
}

// NetworkQualityChanged reports a change in cell signal bars, cellular type,
// or Wi-Fi signal quality. It requests bounded estimator remeasurement without
// reconnecting transports or resetting connection liveness.
func NetworkQualityChanged() {
	for _, listener := range networkQualityChangeListeners.Get() {
		HandleError(listener)
	}
}

// NetworkChanged invokes the registered network-change listeners. The host calls this on
// its OS path-update signal (NWPathMonitor / ConnectivityManager); it is cheap and safe to
// call on every update — listeners only tear down state bound to a possibly-dead path.
func NetworkChanged() {
	// A hard path switch also invalidates quality measurements. Keep this one
	// canonical call so DeviceLocal does not need to emit both notifications.
	// The new path generation lets it through the quiet interval a quality
	// hint just started (see networkPathGeneration).
	networkPathGeneration.Add(1)
	NetworkQualityChanged()
	// before the kicks: their re-dials start a fresh backend failure streak,
	// and resolve through the new network's servers
	noteBackendNetworkChanged()
	forgetEgressDnsServers()
	for _, listener := range networkChangeListeners.Get() {
		HandleError(listener)
	}
}

// makes a copy of the list on update
type CallbackList[T any] struct {
	mutex sync.Mutex
	// `callbacks` and `callbackIds` are parallel arrays.
	// `callbackIds` is kept sorted ascending because `Add` always appends
	// `nextCallbackId` which is monotonically increasing. `Remove` relies on
	// this invariant to use `slices.BinarySearch`.
	callbacks      []T
	callbackIds    []int
	nextCallbackId int
}

// coalescingCallbackWorker isolates a state-change observer from its producer.
// At most one callback is in flight and one additional wake is pending. It is
// intentionally not wrapped around Client receive/forward callbacks: those
// borrow their arguments and run inline, so each callback must finish promptly
// or make its own bounded zero-timeout handoff. Sender callbacks may retain
// sender-side backpressure.
type coalescingCallbackWorker struct {
	ctx      context.Context
	cancel   context.CancelFunc
	callback func()
	notify   chan struct{}
	done     chan struct{}
}

func newCoalescingCallbackWorker(ctx context.Context, callback func()) *coalescingCallbackWorker {
	workerCtx, cancel := context.WithCancel(ctx)
	worker := &coalescingCallbackWorker{
		ctx:      workerCtx,
		cancel:   cancel,
		callback: callback,
		notify:   make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	go HandleError(func() {
		defer close(worker.done)
		worker.run()
	}, cancel)
	return worker
}

func (self *coalescingCallbackWorker) run() {
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-self.notify:
		}
		if self.ctx.Err() != nil {
			return
		}
		HandleError(self.callback)
	}
}

func (self *coalescingCallbackWorker) Dispatch() {
	select {
	case <-self.ctx.Done():
	case self.notify <- struct{}{}:
	default:
	}
}

func (self *coalescingCallbackWorker) Close() {
	self.cancel()
}

// Wait blocks until the worker has returned. Close intentionally remains
// non-blocking because a callback owner may remove itself from inside its
// callback; lifecycle owners that must prove resource teardown can Close then
// Wait from outside the callback.
func (self *coalescingCallbackWorker) Wait() {
	<-self.done
}

func NewCallbackList[T any]() *CallbackList[T] {
	return &CallbackList[T]{
		callbacks:      []T{},
		callbackIds:    []int{},
		nextCallbackId: 0,
	}
}

func (self *CallbackList[T]) Get() []T {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.callbacks
}

func (self *CallbackList[T]) Add(callback T) int {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	callbackId := self.nextCallbackId
	self.nextCallbackId += 1

	nextCallbacks := slices.Clone(self.callbacks)
	nextCallbacks = append(nextCallbacks, callback)
	self.callbacks = nextCallbacks

	nextCallbackIds := slices.Clone(self.callbackIds)
	nextCallbackIds = append(nextCallbackIds, callbackId)
	self.callbackIds = nextCallbackIds

	return callbackId
}

func (self *CallbackList[T]) Remove(callbackId int) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	i, found := slices.BinarySearch(self.callbackIds, callbackId)
	if !found {
		// not present
		return
	}

	nextCallbacks := slices.Clone(self.callbacks)
	nextCallbacks = slices.Delete(nextCallbacks, i, i+1)
	self.callbacks = nextCallbacks

	nextCallbackIds := slices.Clone(self.callbackIds)
	nextCallbackIds = slices.Delete(nextCallbackIds, i, i+1)
	self.callbackIds = nextCallbackIds
}

// this coordinates and idle shutdown when the shutdown and adding to the work channel are on separate goroutines
type IdleCondition struct {
	mutex           *sync.Mutex
	condition       *sync.Cond
	modId           uint64
	updateOpenCount int
	closed          bool
}

func NewIdleCondition() *IdleCondition {
	mutex := &sync.Mutex{}
	condition := sync.NewCond(mutex)
	return &IdleCondition{
		mutex:           mutex,
		condition:       condition,
		modId:           0,
		updateOpenCount: 0,
		closed:          false,
	}
}

func (self *IdleCondition) Checkpoint() uint64 {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.modId
}

func (self *IdleCondition) Close(checkpointId uint64) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.modId != checkpointId {
		return false
	}
	if 0 < self.updateOpenCount {
		return false
	}
	self.closed = true
	return true
}

func (self *IdleCondition) WaitForClose() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for 0 < self.updateOpenCount {
		self.condition.Wait()
	}
	self.closed = true
	return true
}

func (self *IdleCondition) UpdateOpen() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.closed {
		return false
	}
	self.modId += 1
	self.updateOpenCount += 1
	return true
}

// Whether an update is open, so that no checkpoint closes the condition now.
func (self *IdleCondition) HasOpenUpdate() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return 0 < self.updateOpenCount
}

func (self *IdleCondition) UpdateClose() {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.updateOpenCount <= 0 {
		panic("IdleCondition.UpdateClose underflow: called more times than UpdateOpen")
	}
	self.updateOpenCount -= 1
	self.condition.Signal()
}

func MinTime(a time.Time, bs ...time.Time) time.Time {
	min := a
	for _, b := range bs {
		if b.Before(min) {
			min = b
		}
	}
	return min
}

type Event struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func NewEvent() *Event {
	return NewEventWithContext(context.Background())
}

func NewEventWithContext(ctx context.Context) *Event {
	cancelCtx, cancel := context.WithCancel(ctx)
	return &Event{
		ctx:    cancelCtx,
		cancel: cancel,
	}
}

func (self *Event) Ctx() context.Context {
	return self.ctx
}

func (self *Event) Set() {
	self.cancel()
}

func (self *Event) IsSet() bool {
	select {
	case <-self.ctx.Done():
		return true
	default:
		return false
	}
}

func (self *Event) WaitForSet(timeout time.Duration) bool {
	select {
	case <-self.ctx.Done():
		return true
	case <-time.After(timeout):
		return false
	}
}

// SetOnSignals registers the Event to be Set when any of signalValues is
// received. The returned cleanup function unregisters the handler.
//
// Side effect: if the spawned watcher goroutine panics, it will call Set()
// as part of its panic recovery. Callers should be aware that any
// unexpected failure in the signal-watcher will fire the Event, since the
// safest assumption on panic is that we should treat the program as
// shutting down.
func (self *Event) SetOnSignals(signalValues ...syscall.Signal) func() {
	stopSignal := make(chan os.Signal, len(signalValues))
	for _, signalValue := range signalValues {
		signal.Notify(stopSignal, signalValue)
	}
	go HandleError(func() {
		for {
			select {
			case _, ok := <-stopSignal:
				if !ok {
					return
				}
				self.Set()
			}
		}
	}, func() {
		signal.Stop(stopSignal)
		close(stopSignal)
		self.Set()
	})
	return func() {
		signal.Stop(stopSignal)
		close(stopSignal)
	}
}

// weightedRandomSource is the subset of a random generator used by the
// weighted ordering routines. The public entry points use the concurrency-safe
// math/rand/v2 package functions; tests can supply an isolated seeded generator.
type weightedRandomSource interface {
	Float32() float32
	IntN(n int) int
	Shuffle(n int, swap func(i int, j int))
}

// weightedGlobalRandomSource adapts the top-level math/rand/v2 generator without
// changing the public routines' random-stream or concurrency semantics.
type weightedGlobalRandomSource struct{}

func (weightedGlobalRandomSource) Float32() float32 {
	return mathrand.Float32()
}

func (weightedGlobalRandomSource) IntN(n int) int {
	return mathrand.IntN(n)
}

func (weightedGlobalRandomSource) Shuffle(n int, swap func(i int, j int)) {
	mathrand.Shuffle(n, swap)
}

// Shuffles values with random: the global source through math/rand/v2's
// Shuffle directly, the call the source makes, where the swap closure stays on
// the stack, and any other source through its own Shuffle. A closure passed
// through a type parameter's method escapes, so a weighted shuffle allocated
// one each call.
func weightedRandomShuffle[T any, R weightedRandomSource](values []T, random R) {
	if _, ok := any(random).(weightedGlobalRandomSource); ok {
		mathrand.Shuffle(len(values), func(i int, j int) {
			values[i], values[j] = values[j], values[i]
		})
		return
	}
	random.Shuffle(len(values), func(i int, j int) {
		values[i], values[j] = values[j], values[i]
	})
}

func WeightedShuffle[T comparable](values []T, weights map[T]float32) {
	WeightedShuffleWithEntropy[T](values, weights, float32(0))
}

func WeightedShuffleWithEntropy[T comparable](values []T, weights map[T]float32, entropy float32) {
	weightedShuffleWithEntropy(values, weights, entropy, weightedGlobalRandomSource{})
}

// weightedShuffleWithEntropy contains the implementation behind
// WeightedShuffleWithEntropy with an injectable random source.
func weightedShuffleWithEntropy[T comparable, R weightedRandomSource](values []T, weights map[T]float32, entropy float32, random R) {
	n := len(values)

	weightedRandomShuffle(values, random)

	netRemaining := float32(0)
	for j := 0; j < n; j += 1 {
		netRemaining += weights[values[j]]
	}

	for i := 0; i < n-1; i += 1 {
		j := func() int {
			r := random.Float32()
			rnet := r * netRemaining
			net := entropy * netRemaining
			for j := i; j < n; j += 1 {
				w := weights[values[j]]
				net += w
				if rnet < net {
					netRemaining -= w
					return j
				}
			}
			// zero weights, use the last value
			return n - 1
		}()
		values[i], values[j] = values[j], values[i]
	}
}

func WeightedShuffleFunc[T any](values []T, weight func(T) float32) {
	WeightedShuffleFuncWithEntropy[T](values, weight, float32(0))
}

func WeightedShuffleFuncWithEntropy[T any](values []T, weight func(T) float32, entropy float32) {
	weightedShuffleFuncWithEntropy(values, weight, entropy, weightedGlobalRandomSource{})
}

// weightedShuffleFuncWithEntropy contains the implementation behind
// WeightedShuffleFuncWithEntropy with an injectable random source.
func weightedShuffleFuncWithEntropy[T any, R weightedRandomSource](values []T, weight func(T) float32, entropy float32, random R) {
	n := len(values)

	weightedRandomShuffle(values, random)

	netRemaining := float32(0)
	for j := 0; j < n; j += 1 {
		netRemaining += weight(values[j])
	}

	for i := 0; i < n-1; i += 1 {
		j := func() int {
			r := random.Float32()
			rnet := r * netRemaining
			net := entropy * netRemaining
			for j := i; j < n; j += 1 {
				w := weight(values[j])
				net += w
				if rnet < net {
					netRemaining -= w
					return j
				}
			}
			// zero weights, use the last value
			return n - 1
		}()
		values[i], values[j] = values[j], values[i]
	}
}

func WeightedSelectFunc[T any](values []T, n int, weight func(T) float32) {
	WeightedSelectFuncWithEntropy[T](values, n, weight, float32(0))
}

// puts the result at the front of values
func WeightedSelectFuncWithEntropy[T any](values []T, n int, weight func(T) float32, entropy float32) {
	weightedSelectFuncWithEntropy(values, n, weight, entropy, weightedGlobalRandomSource{})
}

// weightedSelectFuncWithEntropy contains the implementation behind
// WeightedSelectFuncWithEntropy with an injectable random source.
//
// Each value's weight is read once, up front, into a slice that is swapped
// along with the values. The scan of each pick then reads that slice instead
// of calling weight again: callers' weight functions are map lookups, and the
// scan visits about half the remaining pool per pick, so the repeated calls
// were most of the selection's cost. The random calls and the sums are the
// same as reading weight at every step, so the picks are identical.
func weightedSelectFuncWithEntropy[T any, R weightedRandomSource](values []T, n int, weight func(T) float32, entropy float32, random R) {
	n = min(n, len(values))

	weights := make([]float32, len(values))
	netRemaining := float32(0)
	for j := 0; j < len(values); j += 1 {
		w := weight(values[j])
		weights[j] = w
		netRemaining += w
	}

	for i := 0; i < n; i += 1 {
		j := func() int {
			r := random.Float32()
			rnet := r * netRemaining
			net := entropy * netRemaining
			j := i + (random.IntN(len(values)-i) % (len(values) - i))
			for c := 0; c < len(values)-i; c += 1 {
				w := weights[j]
				net += w
				if rnet < net {
					netRemaining -= w
					return j
				}
				// shuffle iteration
				j = i + (random.IntN(len(values)-i) % (len(values) - i))
			}
			// zero weights, use the last value
			return j
		}()
		values[i], values[j] = values[j], values[i]
		weights[i], weights[j] = weights[j], weights[i]
	}
}

// uniformJitter is one draw uniform in [0, maxJitter), none when maxJitter is
// non-positive. A non-nil testDraw replaces the draw, and its result is held
// to the same range, so a test can pick any point of the window but never
// leave it.
func uniformJitter(maxJitter time.Duration, testDraw func(maxJitter time.Duration) time.Duration) time.Duration {
	if maxJitter <= 0 {
		return 0
	}
	if testDraw != nil {
		return max(0, min(maxJitter-1, testDraw(maxJitter)))
	}
	return time.Duration(mathrand.Int64N(int64(maxJitter)))
}

type Reconnect struct {
	startTime  time.Time
	minTimeout time.Duration
	randomized bool
}

// NewReconnect bounds the delay from the start of an attempt to its retry by
// minTimeout, with full jitter to spread simultaneous clients across that
// interval. Use NewPacedReconnect when minTimeout must be a strict rate floor.
func NewReconnect(minTimeout time.Duration) *Reconnect {
	return &Reconnect{
		startTime:  time.Now(),
		minTimeout: minTimeout,
		randomized: true,
	}
}

// NewPacedReconnect waits until at least minTimeout has elapsed since the
// attempt began. It is intended for local or attacker-driven retry loops where
// predictable work rate matters more than distributing a remote-client herd.
func NewPacedReconnect(minTimeout time.Duration) *Reconnect {
	return &Reconnect{
		startTime:  time.Now(),
		minTimeout: minTimeout,
		randomized: false,
	}
}

func (self *Reconnect) After() <-chan time.Time {
	return afterDelay(self.delay())
}

// The wait After draws: what is left of minTimeout since the attempt began,
// fully jittered when randomized, or zero once it has passed.
func (self *Reconnect) delay() time.Duration {
	timeout := self.minTimeout - time.Now().Sub(self.startTime)
	if timeout <= 0 {
		return 0
	}
	if self.randomized {
		timeout = time.Duration(mathrand.Int64N(int64(timeout)))
	}
	return timeout
}

// A channel that fires after delay: one already closed when delay is not
// positive, so a wait on it ends at once.
func afterDelay(delay time.Duration) <-chan time.Time {
	if delay <= 0 {
		c := make(chan time.Time)
		close(c)
		return c
	}
	return time.After(delay)
}
