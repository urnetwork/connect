// Send sequence admission (SendBuffer.openSendSequence): each counted
// sequence is charged an envelope (SendBufferSettings.SequenceMemoryByteCount)
// to the client's transfer node, the parent of its resend leaf, within the
// client's share (SequenceMemoryMaxFraction) and count (MaxSequenceCount). A
// sender whose new sequence cannot be paid for is held within its timeout and
// context while the least recently active idle sequence is asked to retire;
// sends to existing destinations never wait on admission.
//
// Real clients run inside a synctest bubble on one in-memory route the test
// drains (memoryBoundSendFixture). Orderings are forced by synctest barriers,
// synctest time and the budget itself, never by host timing.
package connect

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A memory-bound send fixture whose sequences are charged: a root and a
// client node of nodeByteCount over a resend leaf with exact retained
// accounting. configure runs before the budget is attached. Every budget
// balances to zero once the client has closed.
type sequenceAdmissionFixture struct {
	*memoryBoundSendFixture
	node *TransferMemoryBudget
}

func newSequenceAdmissionFixture(
	t *testing.T,
	nodeByteCount ByteCount,
	configure func(*SendBufferSettings),
) *sequenceAdmissionFixture {
	t.Helper()
	root := NewTransferMemoryBudget(nodeByteCount)
	node := NewTransferMemoryBudgetWithParent(nodeByteCount, root)
	resend := NewTransferMemoryBudgetWithParent(nodeByteCount, node)
	// Registered first, so it runs after the fixture has closed the client.
	t.Cleanup(func() {
		for _, budget := range []*TransferMemoryBudget{resend, node, root} {
			assertRetainedBudgetBalance(t, budget)
		}
	})
	fixture := newMemoryBoundSendFixture(t, func(settings *ClientSettings) {
		send := settings.SendBufferSettings
		if configure != nil {
			configure(send)
		}
		send.ResendQueueBudget = resend
		send.ResendQueueRetainedByteAccounting = true
	})
	return &sequenceAdmissionFixture{memoryBoundSendFixture: fixture, node: node}
}

// Sends one message, acknowledged unless opts say otherwise, and returns the
// result with its admission boundary. The frame's buffer is returned unless
// the send took it.
func (self *sequenceAdmissionFixture) send(
	destination Id,
	timeout time.Duration,
	opts ...any,
) (bool, error, sendAdmissionBoundary) {
	frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "sequence admission"})
	success, err, boundary := self.client.sendWithTimeoutAdmissionDetailed(
		frame, destination, MultiHopId{}, func(error) {}, timeout, opts...,
	)
	if !success || err != nil {
		MessagePoolReturn(frame.MessageBytes)
	}
	return success, err, boundary
}

// Sends one message and fails the test unless it was admitted.
func (self *sequenceAdmissionFixture) requireSend(destination Id, opts ...any) {
	self.t.Helper()
	if success, err, boundary := self.send(destination, time.Second, opts...); !success || err != nil {
		self.t.Fatalf("send to %s was not admitted: %t %v %s", destination, success, err, boundary)
	}
}

func (self *sequenceAdmissionFixture) newDestination() Id {
	destination := NewId()
	self.client.ContractManager().AddNoContractPeer(destination)
	return destination
}

// The live sequence to destination, or nil.
func (self *sequenceAdmissionFixture) sequence(destination Id) *SendSequence {
	buffer := self.client.sendBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	for sequence := range buffer.activeSendSequences {
		if sequence.destination == destination && sequence.ctx.Err() == nil {
			return sequence
		}
	}
	return nil
}

func (self *sequenceAdmissionFixture) admission() (int, ByteCount) {
	buffer := self.client.sendBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.sequenceAdmissionCount, buffer.sequenceAdmissionByteCount
}

// Drains the route and returns how many messages had been written to it.
func (self *sequenceAdmissionFixture) drainCount() int {
	count := 0
	for len(self.out) != 0 {
		MessagePoolReturn(<-self.out)
		count += 1
	}
	return count
}

// One send started on its own goroutine; result is read only after it closes.
type sequenceAdmissionSend struct {
	done     chan struct{}
	cancel   context.CancelFunc
	success  bool
	err      error
	boundary sendAdmissionBoundary
}

func (self *sequenceAdmissionFixture) startSend(destination Id, timeout time.Duration, opts ...any) *sequenceAdmissionSend {
	send := &sequenceAdmissionSend{done: make(chan struct{})}
	go func() {
		defer close(send.done)
		send.success, send.err, send.boundary = self.send(destination, timeout, opts...)
	}()
	return send
}

func (self *sequenceAdmissionSend) returned() bool {
	select {
	case <-self.done:
		return true
	default:
		return false
	}
}

// The envelope is released at the end of the sequence's cleanup on every exit
// path: its idle timeout, an expired acknowledgement (the error exit), a
// destination cancel, a panic inside its loop, and the client's close, where
// it is back in the budget by the time the close has joined the sequence
// (SendBuffer.closeAndWait, as Client.CloseAndWait calls it). Each exit also
// frees the count slot, so admission holds exactly the live sequences.
func TestSendSequenceEnvelopeReleasedOnEveryExit(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		panicDestination := NewId()
		var idleTimeout, ackTimeout time.Duration
		fixture := newSequenceAdmissionFixture(t, mib(1), func(send *SendBufferSettings) {
			send.AckTimeout = 10 * time.Second
			send.afterIdleCloseForTest = func(id sendSequenceId, done bool) {
				if done && id.Destination == panicDestination {
					panic("synthetic send sequence panic after its idle close")
				}
			}
			idleTimeout, ackTimeout = send.IdleTimeout, send.AckTimeout
		})
		envelope := fixture.client.settings.SendBufferSettings.SequenceMemoryByteCount
		requireReleased := func(path string) {
			t.Helper()
			synctest.Wait()
			fixture.drain()
			count, byteCount := fixture.admission()
			if used := fixture.node.UsedByteCount(); used != 0 || count != 0 || byteCount != 0 {
				t.Fatalf("%s: the node still holds %d bytes, admission %d sequences %d bytes", path, used, count, byteCount)
			}
			if workers := fixture.client.MemoryOwnerCensus().SendWorkers; workers != 0 {
				t.Fatalf("%s: %d send workers remain", path, workers)
			}
		}
		requireCharged := func(path string) {
			t.Helper()
			synctest.Wait()
			fixture.drain()
			if used := fixture.node.UsedByteCount(); used < envelope {
				t.Fatalf("%s: a live sequence is charged %d bytes, want at least %d", path, used, envelope)
			}
			if count, byteCount := fixture.admission(); count != 1 || byteCount != envelope {
				t.Fatalf("%s: admission holds %d sequences and %d bytes for one live sequence", path, count, byteCount)
			}
		}

		fixture.requireSend(fixture.newDestination(), NoAck())
		requireCharged("idle timeout")
		time.Sleep(idleTimeout + time.Second)
		requireReleased("idle timeout")

		fixture.requireSend(fixture.newDestination())
		requireCharged("ack timeout")
		time.Sleep(ackTimeout + time.Second)
		requireReleased("ack timeout")

		canceled := fixture.newDestination()
		fixture.requireSend(canceled, NoAck())
		requireCharged("destination cancel")
		fixture.client.sendBuffer.cancelDestinationAndWait(canceled)
		requireReleased("destination cancel")

		fixture.client.ContractManager().AddNoContractPeer(panicDestination)
		fixture.requireSend(panicDestination, NoAck())
		requireCharged("panic")
		time.Sleep(idleTimeout + time.Second)
		requireReleased("panic")

		fixture.requireSend(fixture.newDestination(), NoAck())
		requireCharged("close")
		// the client's close joins its sequences here (Client.CloseAndWait)
		if err := fixture.client.sendBuffer.closeAndWait(context.Background()); err != nil {
			t.Fatalf("close: %v", err)
		}
		// no synctest.Wait: the join itself waited for the release
		count, byteCount := fixture.admission()
		if used := fixture.node.UsedByteCount(); used != 0 || count != 0 || byteCount != 0 {
			t.Fatalf("close: the join returned with the node holding %d bytes, admission %d sequences %d bytes", used, count, byteCount)
		}
	})
}

// A full budget holds a new destination's sender, and only it. The 256-KiB
// node pays for a 64-KiB receive backlog of another owner and for A's envelope
// and first message, so B's envelope waits in the budget's line, holding B's
// admission claim.
// Meanwhile A keeps sending: its messages are admitted and written at once,
// since a sequence that exists never waits on admission and the queued
// envelope does not block smaller reservations. C, which the claims leave no
// share for, is refused at its one-second timeout like a full queue (false,
// nil, sequence-capacity), and D's wait ends with its canceled context; neither
// leaves a claim behind. When the backlog drains, the budget grants B's
// envelope and B's send completes.
func TestSendSequenceAdmissionHoldsNewDestinationWhileExistingDestinationSends(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		fixture := newSequenceAdmissionFixture(t, kib(256), func(send *SendBufferSettings) {
			// the budget's bytes bind, not the client's share
			send.SequenceMemoryMaxFraction = 1
		})
		envelope := fixture.client.settings.SendBufferSettings.SequenceMemoryByteCount
		backlog := NewTransferMemoryBudgetWithParent(kib(256), fixture.node)
		if !backlog.TryReserve(kib(64)) {
			t.Fatal("the synthetic receive backlog did not fit the node")
		}

		a := fixture.newDestination()
		fixture.requireSend(a)
		synctest.Wait()
		if written := fixture.drainCount(); written != 1 {
			t.Fatalf("%d writes for A's first message", written)
		}

		b := fixture.startSend(fixture.newDestination(), time.Minute, NoAck())
		synctest.Wait()
		if b.returned() {
			t.Fatalf("B was not held for its envelope: %t %v %s", b.success, b.err, b.boundary)
		}
		if count, byteCount := fixture.admission(); count != 2 || byteCount != 2*envelope {
			t.Fatalf("admission holds %d sequences and %d bytes; want A's and B's claim", count, byteCount)
		}

		for index := range 4 {
			fixture.requireSend(a)
			synctest.Wait()
			if written := fixture.drainCount(); written != 1 {
				t.Fatalf("A's message %d made %d writes while B waited", index, written)
			}
		}
		if b.returned() {
			t.Fatal("B was admitted before its envelope was paid for")
		}

		start := time.Now()
		if success, err, boundary := fixture.send(fixture.newDestination(), time.Second, NoAck()); success || err != nil ||
			boundary != sendAdmissionSequence {
			t.Fatalf("C: %t %v %s, want a sequence-capacity refusal", success, err, boundary)
		}
		if waited := time.Since(start); waited != time.Second {
			t.Fatalf("C was refused after %s, want its one-second timeout", waited)
		}

		ctx, cancel := context.WithCancel(context.Background())
		d := fixture.startSend(fixture.newDestination(), -1, NoAck(), Ctx(ctx))
		synctest.Wait()
		if d.returned() {
			t.Fatal("D was not held")
		}
		cancel()
		synctest.Wait()
		if !d.returned() || d.success || d.err == nil {
			t.Fatalf("D's canceled wait returned %t: %t %v", d.returned(), d.success, d.err)
		}
		if count, byteCount := fixture.admission(); count != 2 || byteCount != 2*envelope {
			t.Fatalf("C and D left admission at %d sequences and %d bytes", count, byteCount)
		}
		if b.returned() {
			t.Fatal("B was admitted before its envelope was paid for")
		}

		backlog.Release(kib(64))
		synctest.Wait()
		if !b.returned() || !b.success || b.err != nil {
			t.Fatalf("B after the backlog drained: returned %t, %t %v %s", b.returned(), b.success, b.err, b.boundary)
		}
		if written := fixture.drainCount(); written != 1 {
			t.Fatalf("%d writes for B's message", written)
		}
		if workers := fixture.client.MemoryOwnerCensus().SendWorkers; workers != 2 {
			t.Fatalf("%d send workers for A and B", workers)
		}
	})
}

// Three senders need the same new sequence, and one gets the place for it. The
// others send on the sequence it opens, at once, although no second place is
// free and that sequence stays busy.
func TestSendSequenceAdmissionOneSequenceForTheSendersThatWaitForIt(t *testing.T) {
	eachSequenceAdmissionLimit(t, func(t *testing.T, _ *sequenceAdmissionFixture, sends []*sequenceAdmissionSend, open func()) {
		open()
		requireSentAtOnce(t, sends)
	})
}

// The sequence the others wait for does not open, because its sender gave up,
// or ends as it opens. They get the place themselves.
func TestSendSequenceAdmissionPassesOnThePlaceOfASequenceThatEndsAtOnce(t *testing.T) {
	eachSequenceAdmissionLimit(t, func(t *testing.T, _ *sequenceAdmissionFixture, sends []*sequenceAdmissionSend, open func()) {
		sends[0].cancel()
		synctest.Wait()
		open()
		requireSentAtOnce(t, sends[1:])
		if !sends[0].returned() || sends[0].success || sends[0].err == nil {
			t.Fatalf("the sender that gave up: returned %t, %t %v", sends[0].returned(), sends[0].success, sends[0].err)
		}
	})
	eachSequenceAdmissionLimit(t, func(t *testing.T, fixture *sequenceAdmissionFixture, sends []*sequenceAdmissionSend, open func()) {
		var once sync.Once
		fixture.client.sendBuffer.beforeRunSendSequenceForTest = func(id sendSequenceId) {
			once.Do(func() { fixture.sequence(id.Destination).Cancel() })
		}
		open()
		requireSentAtOnce(t, sends)
	})
}

// What is kept for a waiting sender goes when it stops waiting, and a send that
// does not wait leaves nothing: a client at its limit that sees many
// destinations holds an entry only for those it waits for.
func TestSendSequenceAdmissionForgetsSendersThatLeave(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		fixture := newSequenceAdmissionFixture(t, mib(1), func(send *SendBufferSettings) {
			send.MaxSequenceCount = 1
			send.AckTimeout = time.Hour
		})
		requireWaitedFor := func(phase string, want int) {
			t.Helper()
			synctest.Wait()
			buffer := fixture.client.sendBuffer
			buffer.mutex.Lock()
			defer buffer.mutex.Unlock()
			if count := len(buffer.sequenceOpenedNotify); count != want {
				t.Fatalf("%s: %d sequences are waited for, want %d", phase, count, want)
			}
		}
		busy := fixture.newDestination()
		fixture.requireSend(busy)

		for range 100 {
			if success, err, boundary := fixture.send(fixture.newDestination(), 0, NoAck()); success || err != nil ||
				boundary != sendAdmissionSequence {
				t.Fatalf("a send that does not wait: %t %v %s", success, err, boundary)
			}
		}
		requireWaitedFor("sends that do not wait", 0)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		shared := fixture.newDestination()
		stays := fixture.startSend(shared, -1, NoAck())
		leaves := []*sequenceAdmissionSend{fixture.startSend(shared, -1, NoAck(), Ctx(ctx))}
		for range 10 {
			leaves = append(leaves,
				fixture.startSend(fixture.newDestination(), -1, NoAck(), Ctx(ctx)),
				fixture.startSend(fixture.newDestination(), time.Second, NoAck()),
			)
		}
		requireWaitedFor("all waiting", 21)
		cancel()
		requireWaitedFor("contexts ended", 11)
		time.Sleep(time.Second)
		requireWaitedFor("timeouts passed", 1)
		for i, send := range leaves {
			if !send.returned() || send.success {
				t.Fatalf("send %d that gave up: returned %t, %t %v", i, send.returned(), send.success, send.err)
			}
		}

		// the place is free: the one that stayed is still told
		fixture.client.sendBuffer.cancelDestinationAndWait(busy)
		requireSentAtOnce(t, []*sequenceAdmissionSend{stays})
		requireWaitedFor("sent", 0)
		fixture.drain()
	})
}

// Sent with no test time passing.
func requireSentAtOnce(t *testing.T, sends []*sequenceAdmissionSend) {
	t.Helper()
	synctest.Wait()
	for i, send := range sends {
		if !send.returned() || !send.success || send.err != nil {
			t.Fatalf("send %d of %d: returned %t, %t %v %s", i, len(sends), send.returned(), send.success, send.err, send.boundary)
		}
	}
}

// Runs run with three sends to one new destination, all held: the first has
// the place, or the first turn for its memory, and its sequence opens with
// open. The others have looked and found neither a sequence nor a place.
func eachSequenceAdmissionLimit(
	t *testing.T,
	run func(t *testing.T, fixture *sequenceAdmissionFixture, sends []*sequenceAdmissionSend, open func()),
) {
	assertMessagePoolOwnership(t)
	start := func(t *testing.T, fixture *sequenceAdmissionFixture, destination Id, open func()) {
		fixture.client.ContractManager().AddNoContractPeer(destination)
		sends := []*sequenceAdmissionSend{}
		for range 3 {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			send := fixture.startSend(destination, -1, Ctx(ctx))
			send.cancel = cancel
			sends = append(sends, send)
			synctest.Wait()
		}
		for i, send := range sends {
			if send.returned() {
				t.Fatalf("send %d was not held: %t %v %s", i, send.success, send.err, send.boundary)
			}
		}
		run(t, fixture, sends, open)
		fixture.drain()
	}
	t.Run("a place", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			destination, claimed := NewId(), make(chan struct{})
			fixture := newSequenceAdmissionFixture(t, mib(1), func(send *SendBufferSettings) {
				send.MaxSequenceCount = 1
				// after the place is taken, before its sequence can be found
				send.beforeCreateSendSequenceForTest = func(id sendSequenceId) {
					if id.Destination == destination {
						<-claimed
					}
				}
			})
			fixture.requireSend(fixture.newDestination(), NoAck())
			synctest.Wait()
			start(t, fixture, destination, sync.OnceFunc(func() { close(claimed) }))
		})
	})
	t.Run("memory", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fixture := newSequenceAdmissionFixture(t, kib(256), func(send *SendBufferSettings) {
				// the budget's bytes bind, not the client's share
				send.SequenceMemoryMaxFraction = 1
			})
			backlog := NewTransferMemoryBudgetWithParent(kib(256), fixture.node)
			if !backlog.TryReserve(kib(64)) {
				t.Fatal("the synthetic receive backlog did not fit the node")
			}
			fixture.requireSend(fixture.newDestination())
			synctest.Wait()
			start(t, fixture, NewId(), func() { backlog.Release(kib(64)) })
		})
	})
}

// A client's first sequence never waits for the budget, so its one
// destination (a window client's provider) opens while other owners fill the
// budget: with the node full, A is admitted at once and unpaid, and B, a
// second destination, is held and refused while A has an unacknowledged
// message. When a waiting claim becomes the client's only one, because the
// idle sequence it asked to retire did, it is admitted the same way: E takes
// the place of the idle D. Once the budget can pay, a further sequence is
// charged as usual.
//
// The sequence does not wait; a message that is to be acknowledged needs
// memory of its own and does. A's is queued before A reads that there is none,
// or it would be refused at its timeout with A open.
func TestSendSequenceAdmissionFirstSequenceNeverWaitsForTheBudget(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		queued := make(chan struct{})
		run := sync.OnceFunc(func() { close(queued) })
		// before the fixture's cleanup, which joins the sequences
		defer run()
		fixture := newSequenceAdmissionFixture(t, kib(256), func(send *SendBufferSettings) {
			send.SequenceMemoryMaxFraction = 1
			send.AckTimeout = time.Hour
			send.beforeRunSendSequenceForTest = func(sendSequenceId) { <-queued }
		})
		envelope := fixture.client.settings.SendBufferSettings.SequenceMemoryByteCount
		backlog := NewTransferMemoryBudgetWithParent(kib(256), fixture.node)
		if !backlog.TryReserve(kib(256)) {
			t.Fatal("the synthetic backlog did not fill the node")
		}
		requireAdmission := func(phase string, count int, byteCount ByteCount) {
			t.Helper()
			if gotCount, gotByteCount := fixture.admission(); gotCount != count || gotByteCount != byteCount {
				t.Fatalf("%s: admission holds %d sequences and %d bytes, want %d and %d", phase, gotCount, gotByteCount, count, byteCount)
			}
		}

		start := time.Now()
		a := fixture.newDestination()
		fixture.requireSend(a)
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("the first sequence waited %s for the budget", waited)
		}
		run()
		synctest.Wait()
		requireAdmission("first", 1, 0)
		if success, err, boundary := fixture.send(fixture.newDestination(), time.Second, NoAck()); success || err != nil ||
			boundary != sendAdmissionSequence {
			t.Fatalf("a second destination with the node full: %t %v %s", success, err, boundary)
		}
		requireAdmission("second refused", 1, 0)

		fixture.client.sendBuffer.cancelDestinationAndWait(a)
		synctest.Wait()
		fixture.drain()
		d := fixture.newDestination()
		fixture.requireSend(d, NoAck())
		synctest.Wait()
		start = time.Now()
		e := fixture.newDestination()
		fixture.requireSend(e, NoAck())
		synctest.Wait()
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("E waited %s to take the idle first sequence's place", waited)
		}
		if fixture.sequence(d) != nil || fixture.sequence(e) == nil {
			t.Fatal("E did not take the idle first sequence's place")
		}
		requireAdmission("swap", 1, 0)

		backlog.Release(kib(256))
		fixture.requireSend(fixture.newDestination(), NoAck())
		requireAdmission("paid", 2, envelope)
		if used := fixture.node.UsedByteCount(); used < envelope {
			t.Fatalf("the node is charged %d bytes for a paid sequence", used)
		}
	})
}

// A new destination that the client's share cannot pay for retires the least
// recently active idle sequence. A sequence with an unacknowledged message is
// never asked, however old. A chosen sequence that is not idle when it reads
// the request declines it and is not asked again until it has been active
// again; the waiting sender then has no candidate and is refused at its
// timeout rather than asking the same sequence over and over.
func TestSendSequenceAdmissionReclaimsLeastRecentlyActiveIdleSequence(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		// half of 512 KiB pays for two 96-KiB envelopes
		fixture := newSequenceAdmissionFixture(t, kib(512), func(send *SendBufferSettings) {
			send.AckTimeout = time.Hour
		})
		reclaims := func() uint64 {
			return GetSendSequenceExitCounts()["idle_reclaim"]
		}
		before := reclaims()

		busy := fixture.newDestination()
		fixture.requireSend(busy)
		time.Sleep(10 * time.Second)
		idle := fixture.newDestination()
		fixture.requireSend(idle, NoAck())
		time.Sleep(10 * time.Second)
		synctest.Wait()

		third := fixture.newDestination()
		fixture.requireSend(third, NoAck())
		synctest.Wait()
		if fixture.sequence(busy) == nil {
			t.Fatal("the sequence with an unacknowledged message was reclaimed")
		}
		if fixture.sequence(idle) != nil || fixture.sequence(third) == nil {
			t.Fatal("the idle sequence did not make room for the third destination")
		}
		if got := reclaims() - before; got != 1 {
			t.Fatalf("%d idle reclaims, want 1", got)
		}

		// Hold the third sequence's idle condition open, as an open Pack
		// would: it is still the least recently active idle sequence, so it is
		// asked, and it declines.
		time.Sleep(10 * time.Second)
		held := fixture.sequence(third)
		if !held.idleCondition.UpdateOpen() {
			t.Fatal("the third sequence already retired")
		}
		start := time.Now()
		if success, err, boundary := fixture.send(fixture.newDestination(), 5*time.Second, NoAck()); success || err != nil ||
			boundary != sendAdmissionSequence {
			t.Fatalf("a sender with no idle sequence to reclaim: %t %v %s", success, err, boundary)
		}
		if waited := time.Since(start); waited != 5*time.Second {
			t.Fatalf("refused after %s, want its five-second timeout", waited)
		}
		if fixture.sequence(third) == nil || reclaims()-before != 1 {
			t.Fatal("the sequence that declined was retired")
		}
		held.idleCondition.UpdateClose()

		// Activity makes it a candidate again.
		fixture.requireSend(third, NoAck())
		time.Sleep(10 * time.Second)
		synctest.Wait()
		last := fixture.newDestination()
		fixture.requireSend(last, NoAck())
		synctest.Wait()
		if fixture.sequence(third) != nil || fixture.sequence(last) == nil || fixture.sequence(busy) == nil {
			t.Fatal("the active-again sequence was not reclaimed for the last destination")
		}
		if got := reclaims() - before; got != 2 {
			t.Fatalf("%d idle reclaims, want 2", got)
		}
	})
}

// MaxSequenceCount bounds a client with no budget hierarchy, which no
// envelope charges: 16 new destinations, each sent one message, leave at most
// the cap live, every send admitted. Sequences to the control destination are
// neither counted nor held: one opens at once while every counted slot is
// taken by a sequence that is not idle.
func TestSendSequenceAdmissionCountBoundsUnbudgetedClient(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const maxSequenceCount = 2
		fixture := &sequenceAdmissionFixture{
			memoryBoundSendFixture: newMemoryBoundSendFixture(t, func(settings *ClientSettings) {
				settings.SendBufferSettings.MaxSequenceCount = maxSequenceCount
				settings.SendBufferSettings.AckTimeout = time.Hour
			}),
		}
		if budget := fixture.client.settings.SendBufferSettings.ResendQueueBudget; budget != nil && budget.Parent() != nil {
			t.Fatal("the fixture's resend budget has a parent to charge")
		}
		baseline := fixture.client.MemoryOwnerCensus().SendWorkers
		fixture.sendToNewDestinations(16)
		if workers := fixture.client.MemoryOwnerCensus().SendWorkers - baseline; workers != maxSequenceCount {
			t.Fatalf("%d live sequences for 16 destinations, want the cap %d", workers, maxSequenceCount)
		}
		if count, byteCount := fixture.admission(); count != maxSequenceCount || byteCount != 0 {
			t.Fatalf("admission holds %d sequences and %d bytes", count, byteCount)
		}

		// both slots busy: nothing a new destination could reclaim
		for range maxSequenceCount {
			fixture.requireSend(fixture.newDestination())
		}
		synctest.Wait()
		fixture.drain()
		if success, err, boundary := fixture.send(fixture.newDestination(), 0, NoAck()); success || err != nil ||
			boundary != sendAdmissionSequence {
			t.Fatalf("a counted send with no slot: %t %v %s", success, err, boundary)
		}
		frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "control"})
		if !fixture.client.SendControlWithTimeout(frame, func(error) {}, 0) {
			MessagePoolReturn(frame.MessageBytes)
			t.Fatal("a control send waited for counted admission")
		}
		synctest.Wait()
		fixture.drain()
		if count, _ := fixture.admission(); count != maxSequenceCount {
			t.Fatalf("the control sequence was counted: %d", count)
		}
	})
}

// A data lane is an optimization of lane zero, so it never waits for
// admission: when its envelope cannot be paid for, its Pack is sent at once
// on the destination's lane-zero sequence, which already holds one.
func TestSendSequenceAdmissionDataLaneFallsBackToLaneZero(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		// one envelope fits the whole node
		fixture := newSequenceAdmissionFixture(t, kib(128), func(send *SendBufferSettings) {
			send.LogicalDataLaneCount = 8
		})
		destination := fixture.newDestination()
		fixture.requireSend(destination, NoAck())
		synctest.Wait()
		fixture.drain()
		laneZero := fixture.sequence(destination)
		if laneZero == nil {
			t.Fatal("no lane-zero sequence")
		}
		buffer := fixture.client.sendBuffer
		base := laneZero.id()
		func() {
			buffer.mutex.Lock()
			defer buffer.mutex.Unlock()
			buffer.logicalLaneVersions[base] = transferLogicalLaneVersion
			buffer.publishLogicalLaneVersionsWithLock()
		}()
		key := testLogicalLaneSchedulingKey(54321)
		if key.logicalLaneForCount(8) == 0 {
			t.Fatal("the synthetic flow hashes to lane zero")
		}

		frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "data lane"})
		start := time.Now()
		success, err := buffer.Pack(&SendPack{
			TransferOptions:     fixture.client.settings.DefaultTransferOpts,
			Frame:               frame,
			Destination:         destination,
			AckCallback:         func(error) {},
			MessageByteCount:    ByteCount(len(frame.MessageBytes)),
			Ctx:                 fixture.ctx,
			EncryptionRole:      base.EncryptionRole,
			EncryptionCompanion: base.EncryptionCompanion,
			schedulingKey:       key,
		}, time.Minute)
		if !success || err != nil {
			MessagePoolReturn(frame.MessageBytes)
			t.Fatalf("the data-lane Pack was not sent on lane zero: %t %v", success, err)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("the data-lane Pack waited %s for admission", waited)
		}
		synctest.Wait()
		if written := fixture.drainCount(); written != 1 {
			t.Fatalf("%d writes for the data-lane Pack", written)
		}
		buffer.mutex.Lock()
		sequenceCount := len(buffer.sendSequences)
		buffer.mutex.Unlock()
		if sequenceCount != 1 || fixture.sequence(destination) != laneZero {
			t.Fatalf("%d sequences after the refused data lane, want lane zero alone", sequenceCount)
		}
	})
}
