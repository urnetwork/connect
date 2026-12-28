// Forward sequence admission (ForwardBuffer.openForwardSequence): a client
// keeps at most ForwardBufferSettings.MaxSequenceCount live forward sequences.
// A forwarder whose frame needs a new sequence at the cap is held within its
// timeout and context while the least recently active idle forward sequence is
// asked to retire, and is refused like a full channel past it. A busy sequence
// is never retired, and frames for a destination that has a sequence never
// wait on admission.
//
// Real clients forward as the platform resident does (its entry point and
// 4096-slot channels) inside a synctest bubble. Orderings are forced by
// synctest barriers, synctest time and a route nobody reads, never by host
// timing.
package connect

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A resident-like forwarder with MaxSequenceCount set. Frames to the busy
// destinations go to a route with busyRouteSlots slots that nobody reads, so
// once it is full their sequence stays in its write for its WriteTimeout (an
// hour here): busy, with a frame being written. Every other destination's
// frames reach the route the test drains.
type forwardAdmissionFixture struct {
	*memoryBoundSendFixture
	ledger    *TransferMemoryOwnerLedger
	sourceId  Id
	busyRoute Route
}

func newForwardAdmissionFixture(
	t *testing.T,
	maxSequenceCount int,
	busyRouteSlots int,
	busy ...Id,
) *forwardAdmissionFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ledger := &TransferMemoryOwnerLedger{}
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
	memoryBoundResidentForwardSettings(settings, ledger)
	if 0 <= maxSequenceCount {
		settings.ForwardBufferSettings.MaxSequenceCount = maxSequenceCount
	}
	settings.ForwardBufferSettings.WriteTimeout = time.Hour
	fixture := &forwardAdmissionFixture{
		memoryBoundSendFixture: &memoryBoundSendFixture{
			t:      t,
			ctx:    ctx,
			client: NewClient(ctx, NewId(), NewNoContractClientOob(), settings),
			out:    make(Route, 1024),
		},
		ledger:    ledger,
		sourceId:  NewId(),
		busyRoute: make(Route, busyRouteSlots),
	}
	busyPaths := []TransferPath{}
	for _, destination := range busy {
		busyPaths = append(busyPaths, DestinationId(destination))
	}
	routeManager := fixture.client.RouteManager()
	routeManager.UpdateTransport(NewSendClientTransportWithComplement(true, busyPaths...), []Route{fixture.out})
	if 0 < len(busyPaths) {
		routeManager.UpdateTransport(NewSendClientTransport(busyPaths...), []Route{fixture.busyRoute})
	}
	t.Cleanup(func() {
		cancel()
		if err := fixture.client.CloseAndWait(context.Background()); err != nil {
			t.Errorf("close forwarder: %v", err)
		}
		fixture.drain()
		for len(fixture.busyRoute) != 0 {
			MessagePoolReturn(<-fixture.busyRoute)
		}
	})
	synctest.Wait()
	return fixture
}

func (self *forwardAdmissionFixture) frame(destination Id) []byte {
	self.t.Helper()
	transferFrameBytes, err := ProtoMarshal(&protocol.TransferFrame{
		TransferPath: NewTransferPath(self.sourceId, destination, Id{}).ToProtobuf(),
		Ack:          &protocol.Ack{MessageId: NewId().Bytes(), SequenceId: NewId().Bytes()},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	return transferFrameBytes
}

// Forwards one frame to destination through the resident's entry point. A
// refused frame must be unchanged, the caller's, and is returned here.
func (self *forwardAdmissionFixture) forward(destination Id, timeout time.Duration, opts ...any) (bool, error) {
	self.t.Helper()
	transferFrameBytes := self.frame(destination)
	original := bytes.Clone(transferFrameBytes)
	success, err := self.client.ForwardWithTimeoutDetailed(transferFrameBytes, timeout, opts...)
	if !success {
		if !bytes.Equal(original, transferFrameBytes) {
			self.t.Error("a refused frame changed")
		}
		MessagePoolReturn(transferFrameBytes)
	}
	return success, err
}

// Forwards one frame and fails the test unless it was accepted without
// waiting: a destination that has a sequence, or a free slot or an idle
// sequence to reclaim, admits it in no time.
func (self *forwardAdmissionFixture) requireForward(destination Id) {
	self.t.Helper()
	start := time.Now()
	if success, err := self.forward(destination, time.Second); !success || err != nil {
		self.t.Fatalf("forward to %s was refused: %t %v", destination, success, err)
	}
	if waited := time.Since(start); waited != 0 {
		self.t.Fatalf("forward to %s waited %s", destination, waited)
	}
	synctest.Wait()
	self.drain()
}

// The live forward sequence to destination, or nil.
func (self *forwardAdmissionFixture) sequence(destination Id) *ForwardSequence {
	buffer := self.client.forwardBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	forwardSequence := buffer.forwardSequences[DestinationId(destination)]
	if forwardSequence == nil || forwardSequence.ctx.Err() != nil {
		return nil
	}
	return forwardSequence
}

func (self *forwardAdmissionFixture) activeCount() int {
	buffer := self.client.forwardBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return len(buffer.activeForwardSequences)
}

func (self *forwardAdmissionFixture) finished() uint64 {
	return self.ledger.Snapshot().Forward.FinishedTotal
}

// requireLive fails the test unless exactly the live destinations have a
// sequence, among live and retired.
func (self *forwardAdmissionFixture) requireLive(live []Id, retired []Id) {
	self.t.Helper()
	for _, destination := range live {
		if self.sequence(destination) == nil {
			self.t.Fatalf("the sequence to %s was retired", destination)
		}
	}
	for _, destination := range retired {
		if self.sequence(destination) != nil {
			self.t.Fatalf("the sequence to %s is still live", destination)
		}
	}
	if active := self.activeCount(); active != len(live) {
		self.t.Fatalf("%d live forward sequences, want %d", active, len(live))
	}
}

// A new destination at the cap retires the least recently active idle forward
// sequence. A busy sequence (here, a frame stuck in its write) is never asked,
// though it was idle the longest before that frame. A chosen sequence that is
// not idle when it reads the request (a Pack held open on it) declines, and is
// not asked again until it has been active again; the waiter asks the next
// one. With no idle sequence left the forwarder is refused at its timeout.
func TestForwardSequenceAdmissionReclaimsLeastRecentlyActiveIdleSequence(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		busy := NewId()
		// its first frame fills the route; its second is stuck in the write
		fixture := newForwardAdmissionFixture(t, 3, 1, busy)

		fixture.requireForward(busy)
		time.Sleep(10 * time.Second)
		idle1 := NewId()
		fixture.requireForward(idle1)
		time.Sleep(10 * time.Second)
		idle2 := NewId()
		fixture.requireForward(idle2)
		time.Sleep(5 * time.Second)
		fixture.requireForward(busy)
		if fixture.sequence(busy).reclaimIdleSince.Load() != 0 {
			t.Fatal("the sequence writing a frame is offered as idle")
		}
		time.Sleep(5 * time.Second)

		finished := fixture.finished()
		new1 := NewId()
		fixture.requireForward(new1)
		fixture.requireLive([]Id{busy, idle2, new1}, []Id{idle1})
		if got := fixture.finished() - finished; got != 1 {
			t.Fatalf("%d forward sequences retired for one new destination", got)
		}

		// Hold idle2, now the least recently active idle sequence, as an open
		// Pack would: it declines, and new1 makes room instead.
		time.Sleep(10 * time.Second)
		held2 := fixture.sequence(idle2)
		if !held2.idleCondition.UpdateOpen() {
			t.Fatal("idle2 already retired")
		}
		new2 := NewId()
		fixture.requireForward(new2)
		fixture.requireLive([]Id{busy, idle2, new2}, []Id{idle1, new1})
		if held2.reclaimDeclinedModId.Load() == 0 {
			t.Fatal("idle2 did not record its decline")
		}

		// Hold new2 too: no idle sequence is left to reclaim, so a forwarder
		// is held for its timeout and refused like a full channel, and a zero
		// timeout is refused at once.
		time.Sleep(10 * time.Second)
		held3 := fixture.sequence(new2)
		if !held3.idleCondition.UpdateOpen() {
			t.Fatal("new2 already retired")
		}
		finished = fixture.finished()
		start := time.Now()
		if success, err := fixture.forward(NewId(), 5*time.Second); success || err != nil {
			t.Fatalf("a forwarder with no idle sequence to reclaim: %t %v", success, err)
		}
		if waited := time.Since(start); waited != 5*time.Second {
			t.Fatalf("refused after %s, want its five-second timeout", waited)
		}
		start = time.Now()
		if success, err := fixture.forward(NewId(), 0); success || err != nil {
			t.Fatalf("a zero-timeout forwarder at the cap: %t %v", success, err)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("a zero-timeout forwarder waited %s", waited)
		}
		synctest.Wait()
		fixture.requireLive([]Id{busy, idle2, new2}, nil)
		if fixture.finished() != finished {
			t.Fatal("a sequence that declined was retired")
		}
		held2.idleCondition.UpdateClose()
		held3.idleCondition.UpdateClose()

		// Activity makes a declined sequence a candidate again: new2 forwards
		// before idle2, so it is the least recently active.
		fixture.requireForward(new2)
		time.Sleep(time.Second)
		fixture.requireForward(idle2)
		time.Sleep(10 * time.Second)
		last := NewId()
		fixture.requireForward(last)
		fixture.requireLive([]Id{busy, idle2, last}, []Id{new2})
	})
}

// Frames for a destination that has a sequence never wait on admission, even
// at the cap with every sequence busy. A new destination's forwarder held at
// the cap leaves with its frame when its own context ends, and is admitted at
// once when a slot frees.
func TestForwardSequenceAdmissionExistingDestinationNeverWaits(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		busy := NewId()
		// no route slot: its first frame is stuck in the write
		fixture := newForwardAdmissionFixture(t, 1, 0, busy)
		if success, err := fixture.forward(busy, 0); !success || err != nil {
			t.Fatalf("the first destination was refused: %t %v", success, err)
		}
		synctest.Wait()
		for range 16 {
			if success, err := fixture.forward(busy, 0); !success || err != nil {
				t.Fatalf("a frame for the busy destination at the cap: %t %v", success, err)
			}
		}

		// A waiter with no timeout leaves when its context is canceled.
		ctx, cancel := context.WithCancel(fixture.client.ctx)
		type result struct {
			success bool
			err     error
		}
		canceled := make(chan result, 1)
		go func() {
			success, err := fixture.forward(NewId(), -1, Ctx(ctx))
			canceled <- result{success, err}
		}()
		time.Sleep(time.Minute)
		synctest.Wait()
		select {
		case r := <-canceled:
			t.Fatalf("a waiter with no timeout returned at the cap: %+v", r)
		default:
		}
		cancel()
		if r := <-canceled; r.success || r.err == nil {
			t.Fatalf("a canceled waiter: %+v", r)
		}

		// A waiter with no timeout is admitted as soon as the busy sequence
		// leaves (here, its destination flushed).
		next := NewId()
		admitted := make(chan result, 1)
		go func() {
			success, err := fixture.forward(next, -1)
			admitted <- result{success, err}
		}()
		time.Sleep(time.Minute)
		synctest.Wait()
		start := time.Now()
		fixture.client.forwardBuffer.Flush()
		if r := <-admitted; !r.success || r.err != nil {
			t.Fatalf("a waiter after a slot freed: %+v", r)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("admitted %s after the slot freed", waited)
		}
		synctest.Wait()
		fixture.drain()
		fixture.requireLive([]Id{next}, []Id{busy})
	})
}

// The platform resident forwards to one destination, its own client. At the
// default cap and at a cap of one, every frame to that destination is accepted
// at once with a zero timeout, through one sequence; when that sequence has
// idled out, the next frame opens a new one at once.
func TestForwardSequenceAdmissionOneDestinationUnaffected(t *testing.T) {
	assertMessagePoolOwnership(t)
	if count := DefaultForwardBufferSettingsWithBufferSize(4096).MaxSequenceCount; count != 4096 {
		t.Fatalf("the default MaxSequenceCount is %d, want 4096", count)
	}
	for _, maxSequenceCount := range []int{-1, 1} {
		synctest.Test(t, func(t *testing.T) {
			// -1 keeps the default
			fixture := newForwardAdmissionFixture(t, maxSequenceCount, 0)
			destination := NewId()
			idleTimeout := fixture.client.settings.ForwardBufferSettings.IdleTimeout
			for round := range 2 {
				start := time.Now()
				for range 64 {
					if success, err := fixture.forward(destination, 0); !success || err != nil {
						t.Fatalf("cap %d round %d: a frame to the one destination: %t %v", maxSequenceCount, round, success, err)
					}
				}
				if waited := time.Since(start); waited != 0 {
					t.Fatalf("cap %d round %d: the frames waited %s", maxSequenceCount, round, waited)
				}
				synctest.Wait()
				if count := fixture.drainCount(); count != 64 {
					t.Fatalf("cap %d round %d: %d of 64 frames reached the route", maxSequenceCount, round, count)
				}
				fixture.requireLive([]Id{destination}, nil)
				time.Sleep(idleTimeout + time.Second)
				synctest.Wait()
				fixture.requireLive(nil, []Id{destination})
			}
			if finished := fixture.finished(); finished != 2 {
				t.Fatalf("cap %d: %d forward sequences finished, want 2", maxSequenceCount, finished)
			}
		})
	}
}

// Drains the route and returns how many frames had been written to it.
func (self *forwardAdmissionFixture) drainCount() int {
	count := 0
	for len(self.out) != 0 {
		MessagePoolReturn(<-self.out)
		count += 1
	}
	return count
}
