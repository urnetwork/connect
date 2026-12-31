package connect

import (
	"context"
	"sync"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Window identity persistence (PROXYDRAIN1.md §3.5).
//
// The api generator mints an ephemeral platform client id (with a fresh
// instance id) for every window entry and removes it on teardown. A process
// restart therefore changes every window client id — and the egress
// provider's NAT flows are keyed by source client id, so every established
// inner flow orphans even though the NAT state itself survives (it evicts
// lazily: udp 60s idle, tcp 300s).
//
// A `MultiClientIdentityStore` closes that gap: the generator records each
// live (window client identity, destination) pair as it forms, and a
// restarted process restores the pairs — reusing the SAME client id,
// jwt, instance id and provide secret keys against the SAME destination, so
// the provider's flows resume instead of orphaning. A store that leaves out the
// keys (an app's file) restores the destinations alone: each gets a new client,
// and the one before it is retired. The store is provided by the embedding
// host (e.g. the proxy service persists per hosted device in redis with a
// short ttl); with no store set, behavior is exactly as before.

// WindowClientIdentity pairs a window client identity with the destination
// it serves.
type WindowClientIdentity struct {
	ClientId   Id
	ByJwt      string
	InstanceId Id
	// Destination is the provider destination this identity dials.
	Destination MultiHopId
	// Location is the destination provider's location as discovery last
	// answered it when the identity was recorded, so a restored identity's
	// provider shows where it is without discovery. nil when unknown: a fixed
	// destination, or an identity stored before locations were kept.
	Location *ProviderLocation
	// LocationMatch is the level discovery found the destination provider at,
	// so a restored identity outside the requested location is still known to
	// be (ip_remote_multi_client_strict_location.go). Exact in an identity
	// stored before levels were kept, and from a store that leaves it out.
	LocationMatch LocationMatch
	// ProvideSecretKeys are this client's own, by provide mode, so pages load
	// right away when it comes back. Kept beside ByJwt and treated like it.
	// Shared between copies of an identity and never changed. Empty in an
	// identity from a store that leaves them out, or stored before they were
	// kept.
	ProvideSecretKeys map[protocol.ProvideMode][]byte
}

// The keys of a new window client, one for each mode NewClientContext enables.
func newWindowProvideSecretKeys() map[protocol.ProvideMode][]byte {
	return map[protocol.ProvideMode][]byte{
		protocol.ProvideMode_Network: newProvideSecretKey(),
		protocol.ProvideMode_Stream:  newProvideSecretKey(),
	}
}

// MultiClientIdentityStore persists the live window identities across a
// process restart. Implementations must tolerate concurrent calls.
//
// Store semantics: called with the FULL live set on every change (small,
// bounded by the window size), replacing the previous snapshot. Load is
// read once, at the first window expansion after construction.
type MultiClientIdentityStore interface {
	StoreWindowClientIdentities(identities []*WindowClientIdentity)
	LoadWindowClientIdentities() []*WindowClientIdentity
}

// MultiClientIdentityStoreContext is the cancellation-aware load capability.
// Remote stores should implement it so abandoning optional restoration also
// terminates the underlying Redis/database request. The load must return once
// ctx is done: closing the window waits for it. Legacy stores remain supported
// and are isolated to one load worker per identity state.
type MultiClientIdentityStoreContext interface {
	LoadWindowClientIdentitiesContext(ctx context.Context) []*WindowClientIdentity
}

// MultiClientGeneratorWithDestination is an optional generator extension:
// mint client args bound to a destination, so a persisted identity for that
// destination can be reused. The window expand path prefers this over
// `NewClientArgs` when implemented.
type MultiClientGeneratorWithDestination interface {
	NewClientArgsForDestination(destination MultiHopId) (*MultiClientGeneratorClientArgs, error)
}

// MultiClientGeneratorWithDestinationContext is the maintenance-bounded form
// of MultiClientGeneratorWithDestination. Implementations must return when ctx
// is done. The API generator uses it so a stalled auth call cannot park the
// window's only candidate producer.
type MultiClientGeneratorWithDestinationContext interface {
	NewClientArgsForDestinationContext(ctx context.Context, destination MultiHopId) (*MultiClientGeneratorClientArgs, error)
}

// A normal quality+speed window retains at most 16 clients with the default
// hard maxima. Allow several generations of slack for an imperfect store
// snapshot, but never retain an unbounded remote result.
const maxRestoredWindowIdentityCount = 64

// windowIdentityState is the generator-side bookkeeping for identity
// persistence: restored identities pending reuse, and the live pairs backing
// the store snapshot. Safe for concurrent use.
//
// Store writes are ASYNC: a mutation assigns a monotonic generation and
// captures the snapshot under `mutex`, then hands it to a single writer
// goroutine that calls the (possibly slow — the proxy adapter's redis store
// retries up to ~60s) store OUTSIDE the mutex. `mutex` is therefore never
// held across a blocking call, so a store stall cannot wedge window
// expand/teardown (`Record`/`Remove`/`TakeRestored`). The writer always
// drains the NEWEST pending snapshot and skips any generation at or below
// the last written one, so a newer snapshot can never be overwritten by an
// older one (the ordering guarantee `TestWindowIdentityStoresCannotComplete-
// OutOfOrder` pins). Bounded: one goroutine, one pending snapshot slot, a
// 1-slot coalescing notify; the writer exits with ctx after a best-effort
// final drain.
type windowIdentityState struct {
	ctx   context.Context
	store MultiClientIdentityStore
	// storeDone closes after the single persistence writer's final drain. A
	// nil store has no writer and starts terminal.
	storeDone chan struct{}

	mutex sync.Mutex
	// Loading is one asynchronous single-flight operation. The store may be a
	// remote Redis adapter and can stall for minutes; it must never run under
	// mutex or on either window's sole enumeration goroutine. Callers wait with
	// their own deadline. The first deadline abandons continuity restoration
	// (the late result is discarded) so fresh provider discovery can proceed.
	loadStarted   bool
	loadFinished  bool
	loadAbandoned bool
	loadErr       error
	loadDone      chan struct{}
	loadCtx       context.Context
	cancelLoad    context.CancelFunc
	// restored identities pending reuse, by destination. A destination can
	// carry SEVERAL identities (the window may run more than one client to
	// the same destination, e.g. a racy initial double-expand), so each
	// take pops one. Consumed at most once: a failed reuse falls back to
	// minting, never to a second restore. Only one that is left behind for a
	// new client comes back when that client cannot be registered
	// (PutBackRestored).
	restored map[MultiHopId][]*WindowClientIdentity
	// the live pairs, by client id, mirrored to the store on every change
	live map[Id]*WindowClientIdentity
	// live identities a restart must not restore, by client id with the
	// generation judged: their exit was held, warned, gapped or in an ack
	// stall when last judged, or was removed with a verdict
	// (ip_remote_multi_client_exit_stall.go). The snapshot leaves them out;
	// each stays live, so the in-process reuse and retirement are unchanged.
	unrestorable map[Id]Id
	// torn-down identities of a fixed generator awaiting the next dial of
	// their destination, at most one per destination; each also stays in
	// live. See ip_remote_multi_client_identity_reuse.go.
	parked map[MultiHopId]*parkedWindowIdentity
	// torn-down identities of a discovery generator that no provider has
	// seen, oldest first, awaiting the next candidate of any destination;
	// each also stays in live. See ip_remote_multi_client_identity_reuse.go.
	discoveryParked []*parkedDiscoveryIdentity
	// set once by the owning generator's close; no identity parks after it
	parkingClosed bool

	// the monotonic snapshot generation, advanced under `mutex` per mutation
	generation uint64
	// the newest snapshot awaiting the writer (nil when none pending),
	// with its generation. an unwritten older pending snapshot is simply
	// replaced — only the newest state needs to persist.
	pendingGeneration uint64
	pendingSnapshot   []*WindowClientIdentity

	// writeNotify wakes the writer goroutine; capacity 1 coalesces bursts
	writeNotify chan struct{}
}

func newWindowIdentityState(ctx context.Context, store MultiClientIdentityStore) *windowIdentityState {
	loadCtx, cancelLoad := context.WithCancel(ctx)
	state := &windowIdentityState{
		ctx:         ctx,
		store:       store,
		storeDone:   make(chan struct{}),
		restored:    map[MultiHopId][]*WindowClientIdentity{},
		live:        map[Id]*WindowClientIdentity{},
		loadDone:    make(chan struct{}),
		loadCtx:     loadCtx,
		cancelLoad:  cancelLoad,
		writeNotify: make(chan struct{}, 1),
	}
	if store != nil {
		go HandleError(state.runStoreWriter)
		// Start the optional continuity read as soon as the store is attached.
		// In the common case it completes before the first enumeration, taking
		// the remote-store round trip off the formation critical path. The
		// external call still runs outside mutex in one failure-isolated worker.
		state.mutex.Lock()
		state.startLoadWithLock()
		state.mutex.Unlock()
	} else {
		close(state.storeDone)
	}
	return state
}

// CloseAndWait joins the persistence writer after its owning context has been
// canceled, and a context-aware load, which that cancellation ends: a load may
// write too (the sdk's store clears an earlier destination's snapshot there),
// and nothing may reach the store once its owner is closed. A legacy store's
// unbounded Load remains isolated to its documented single worker and cannot
// be joined by an interface that has no cancellation seam.
func (self *windowIdentityState) CloseAndWait(ctx context.Context) error {
	self.cancelLoad()
	select {
	case <-self.storeDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	if _, ok := self.store.(MultiClientIdentityStoreContext); !ok {
		return nil
	}
	select {
	case <-self.loadDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// hasStore reports whether an identity store is configured (the proxy case:
// identities must survive teardown for the replacement container).
func (self *windowIdentityState) hasStore() bool {
	return self.store != nil
}

// startLoadWithLock starts the one store load without holding mutex across the
// external call. The caller holds mutex.
func (self *windowIdentityState) startLoadWithLock() {
	if self.loadStarted {
		return
	}
	self.loadStarted = true
	if self.store == nil {
		self.loadFinished = true
		close(self.loadDone)
		return
	}
	go self.load()
}

func (self *windowIdentityState) load() {
	var identities []*WindowClientIdentity
	var loadErr error
	HandleError(func() {
		if store, ok := self.store.(MultiClientIdentityStoreContext); ok {
			identities = store.LoadWindowClientIdentitiesContext(self.loadCtx)
		} else {
			identities = self.store.LoadWindowClientIdentities()
		}
	}, func(err error) {
		loadErr = err
	})
	self.cancelLoad()

	self.mutex.Lock()
	defer self.mutex.Unlock()
	if !self.loadAbandoned && loadErr == nil {
		restoredCount := 0
		for _, identity := range identities {
			// a corrupt identity that names no destination has no provider to
			// dial, and a window would panic on it: dropped here, so nothing
			// lists or takes it, and the store loses it at its next write
			if identity == nil || identity.Destination.Len() == 0 {
				continue
			}
			if maxRestoredWindowIdentityCount <= restoredCount {
				break
			}
			self.restored[identity.Destination] = append(self.restored[identity.Destination], identity)
			restoredCount += 1
		}
	}
	self.loadErr = loadErr
	self.loadFinished = true
	close(self.loadDone)
}

func (self *windowIdentityState) waitForLoad(ctx context.Context) error {
	self.mutex.Lock()
	self.startLoadWithLock()
	if self.loadAbandoned {
		self.mutex.Unlock()
		return nil
	}
	if self.loadFinished {
		err := self.loadErr
		self.mutex.Unlock()
		return err
	}
	loadDone := self.loadDone
	self.mutex.Unlock()

	select {
	case <-loadDone:
		self.mutex.Lock()
		err := self.loadErr
		self.mutex.Unlock()
		return err
	case <-ctx.Done():
		self.mutex.Lock()
		// Resolve a completion/deadline race in favor of a completed load.
		if self.loadFinished {
			err := self.loadErr
			self.mutex.Unlock()
			return err
		}
		self.loadAbandoned = true
		self.mutex.Unlock()
		// A context-aware remote store exits its underlying request. A legacy
		// store may remain parked, but still owns only this one bounded worker.
		self.cancelLoad()
		return ctx.Err()
	}
}

// RestoredDestinations returns the destinations with an identity pending
// reuse, so the window expand can dial them first.
func (self *windowIdentityState) RestoredDestinations() []MultiHopId {
	destinations, _ := self.RestoredDestinationsContext(self.ctx)
	return destinations
}

func (self *windowIdentityState) RestoredDestinationsContext(ctx context.Context) ([]MultiHopId, error) {
	if err := self.waitForLoad(ctx); err != nil {
		return nil, err
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()

	destinations := make([]MultiHopId, 0, len(self.restored))
	for destination := range self.restored {
		destinations = append(destinations, destination)
	}
	return destinations, nil
}

// The saved location of a restored identity for the destination, nil when
// none pending reuse has one. It names only the places the platform knows: an
// earlier version saved the location as answered
// (provider_location_places.go).
func (self *windowIdentityState) RestoredLocation(destination MultiHopId) *ProviderLocation {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for _, identity := range self.restored[destination] {
		if identity != nil && identity.Location != nil {
			return identity.Location.withoutRepeatedPlaces()
		}
	}
	return nil
}

// The level a restored identity for the destination was found at, exact when
// none pending reuse was found outside the requested location.
func (self *windowIdentityState) RestoredLocationMatch(destination MultiHopId) LocationMatch {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	for _, identity := range self.restored[destination] {
		if identity != nil && identity.LocationMatch != LocationMatchExact {
			return identity.LocationMatch.Normalize()
		}
	}
	return LocationMatchExact
}

// TakeRestored consumes one restored identity for a destination, if any.
func (self *windowIdentityState) TakeRestored(destination MultiHopId) *WindowClientIdentity {
	identity, _ := self.TakeRestoredContext(self.ctx, destination)
	return identity
}

func (self *windowIdentityState) TakeRestoredContext(ctx context.Context, destination MultiHopId) (*WindowClientIdentity, error) {
	if err := self.waitForLoad(ctx); err != nil {
		return nil, err
	}
	self.mutex.Lock()
	defer self.mutex.Unlock()

	identities, ok := self.restored[destination]
	if !ok || len(identities) == 0 {
		return nil, nil
	}
	identity := identities[0]
	if len(identities) == 1 {
		delete(self.restored, destination)
	} else {
		self.restored[destination] = identities[1:]
	}
	return identity, nil
}

// PutBackRestored makes a taken identity pending again: its destination got no
// client. The store has it until the next client is recorded.
func (self *windowIdentityState) PutBackRestored(identity *WindowClientIdentity) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.restored[identity.Destination] = append(self.restored[identity.Destination], identity)
}

// ForgetRestored drops every identity still pending reuse for a destination
// this process must not dial through it: one the platform refused to confirm
// modern, or one with a hop the generator excludes. No later window expansion
// of this process offers the destination as restored or reuses one of its
// identities. An identity whose own generation is live leaves the live set
// too, and the store snapshot is rewritten. A pending identity is not in the
// live set, so the store loses it at its next write, as it loses every
// pending identity no window took. Returns the identities dropped.
func (self *windowIdentityState) ForgetRestored(destination MultiHopId) []*WindowClientIdentity {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	identities := self.restored[destination]
	delete(self.restored, destination)
	liveChanged := false
	for _, identity := range identities {
		if live, ok := self.live[identity.ClientId]; ok && live.InstanceId == identity.InstanceId {
			delete(self.live, identity.ClientId)
			delete(self.unrestorable, identity.ClientId)
			liveChanged = true
		}
	}
	if liveChanged {
		self.storeSnapshotWithLock()
	}
	return identities
}

// Record adds a live (identity, destination) pair and mirrors the snapshot
// to the store. A recorded generation is restorable until its window judges
// it otherwise (SetRestorable).
func (self *windowIdentityState) Record(identity *WindowClientIdentity) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.live[identity.ClientId] = identity
	delete(self.unrestorable, identity.ClientId)
	self.storeSnapshotWithLock()
}

// Keeps a live identity out of the store snapshot a restart restores, or puts
// it back, and rewrites the snapshot when that changes it: a window judged its
// exit held, warned, gapped or in an ack stall, or saw it recover
// (ip_remote_multi_client_exit_stall.go). instanceId is the generation judged;
// a removed or superseded generation changes nothing. Returns whether the
// snapshot changed.
func (self *windowIdentityState) SetRestorable(clientId Id, instanceId Id, restorable bool) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	identity, ok := self.live[clientId]
	if !ok || identity.InstanceId != instanceId {
		return false
	}
	unrestorableInstanceId, unrestorable := self.unrestorable[clientId]
	unrestorable = unrestorable && unrestorableInstanceId == instanceId
	if unrestorable != restorable {
		return false
	}
	if restorable {
		delete(self.unrestorable, clientId)
	} else {
		if self.unrestorable == nil {
			self.unrestorable = map[Id]Id{}
		}
		self.unrestorable[clientId] = instanceId
	}
	self.storeSnapshotWithLock()
	return true
}

// Remove drops the live pair for a client id and mirrors the snapshot to the
// store. It is the unconditional bookkeeping form used by tests/callers that
// do not hold a generation token; provider lifecycle teardown should use
// RemoveIfCurrent.
func (self *windowIdentityState) Remove(clientId Id) {
	self.RemoveIfCurrent(clientId, Id{})
}

// RemoveIfCurrent removes clientId only when instanceId still owns that slot.
// A channel can be replaced under the same client id while the retired
// channel's asynchronous cleanup is still pending. In that case the instance
// id is the generation token: returning false tells the caller it must not
// erase the replacement's persisted identity or remove the live server client.
//
// A zero instance id is the unconditional compatibility form. A missing entry
// returns true because there is no newer in-process generation to protect.
func (self *windowIdentityState) RemoveIfCurrent(clientId Id, instanceId Id) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	identity, ok := self.live[clientId]
	if !ok {
		return true
	}
	if instanceId != (Id{}) && identity.InstanceId != instanceId {
		return false
	}
	delete(self.live, clientId)
	delete(self.unrestorable, clientId)
	self.storeSnapshotWithLock()
	return true
}

// The live pairs a restart may restore: every live identity but those a
// window judged unrestorable (SetRestorable).
func (self *windowIdentityState) snapshotWithLock() []*WindowClientIdentity {
	identities := make([]*WindowClientIdentity, 0, len(self.live))
	for clientId, identity := range self.live {
		if instanceId, ok := self.unrestorable[clientId]; ok && instanceId == identity.InstanceId {
			continue
		}
		identities = append(identities, identity)
	}
	return identities
}

// storeSnapshotWithLock assigns the next generation, captures the snapshot,
// and wakes the async writer. It never blocks: the store call itself happens
// on the writer goroutine, outside mutex. The caller holds mutex.
func (self *windowIdentityState) storeSnapshotWithLock() {
	if self.store == nil {
		return
	}
	self.generation += 1
	self.pendingGeneration = self.generation
	self.pendingSnapshot = self.snapshotWithLock()
	select {
	case self.writeNotify <- struct{}{}:
	default:
		// a wake is already queued; the writer drains the newest pending
	}
}

// runStoreWriter is the single async store writer: it drains the newest
// pending snapshot and stores it outside `mutex`. It exits with ctx, after a
// best-effort final drain so a snapshot scheduled just before shutdown still
// reaches the store.
func (self *windowIdentityState) runStoreWriter() {
	defer close(self.storeDone)
	lastWrittenGeneration := uint64(0)
	for {
		select {
		case <-self.ctx.Done():
			self.drainPendingStores(&lastWrittenGeneration)
			return
		case <-self.writeNotify:
			self.drainPendingStores(&lastWrittenGeneration)
		}
	}
}

// drainPendingStores repeatedly takes the newest pending (generation,
// snapshot) under `mutex` and stores it outside the lock, until nothing is
// pending. A snapshot whose generation is <= the last successfully written
// generation is superseded and dropped, preserving the ordering guarantee: a
// newer Record/Remove can never be overwritten by an older one.
func (self *windowIdentityState) drainPendingStores(lastWrittenGeneration *uint64) {
	for {
		var generation uint64
		var snapshot []*WindowClientIdentity
		func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			if self.pendingSnapshot == nil {
				return
			}
			generation = self.pendingGeneration
			snapshot = self.pendingSnapshot
			self.pendingSnapshot = nil
		}()
		if snapshot == nil {
			return
		}
		if generation <= *lastWrittenGeneration {
			// superseded: a newer snapshot has already been written
			continue
		}
		// the store call runs outside the mutex — it may block/retry for a
		// long time, and mutations meanwhile coalesce into pendingSnapshot
		self.store.StoreWindowClientIdentities(snapshot)
		*lastWrittenGeneration = generation
	}
}
