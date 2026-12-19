// Memory bounds of transfer forward sequences: one sequence and one goroutine
// per destination a client forwards to (ForwardBuffer.Pack,
// runForwardSequence), each kept for IdleTimeout after its last frame, and at
// most ForwardBufferSettings.MaxSequenceCount of them live.
//
// Reachability: a forward sequence opens only through Client.Forward,
// ForwardWithTimeout and ForwardWithTimeoutDetailed. No connect or sdk product
// code calls them; the sdk only copies and clamps ForwardBufferSettings, so no
// device, iOS extension or provider ever opens a forward sequence. The one
// production caller is the platform resident (server connect/resident.go,
// Resident.AddForward), which forwards what its exchange-forward queue
// delivers. Each such frame comes from the sending resident's forward for this
// resident's own client and carries no stream id (a client drops stream frames
// before its forward callback), so a resident keeps one forward sequence. Its
// client is DefaultClientSettingsWithBufferSize(4096), so that sequence's
// channel is 4096 slots, made in full.
//
// Real clients run inside a synctest bubble on one in-memory gateway route the
// test drains. Counts come from the client's transfer memory owner ledger, its
// forward buffer's maps and a scan of the goroutines of the test's own bubble,
// read after a quiescence barrier.
package connect

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

const memoryBoundForwardSequenceFrame = "connect.(*ForwardBuffer).runForwardSequence"

// The production forwarder's settings: a resident's client queue depth
// (ExchangeBufferSize, 4096) and a ledger that counts its forward workers.
func memoryBoundResidentForwardSettings(settings *ClientSettings, ledger *TransferMemoryOwnerLedger) {
	settings.ForwardBufferSettings = DefaultForwardBufferSettingsWithBufferSize(4096)
	settings.MemoryOwnerLedger = ledger
}

// Forwards one frame to each of count new destinations through the resident's
// entry point, which keys the sequence by the frame's destination, and waits
// until every accepted frame has reached the route. A refused frame stays the
// caller's and is returned here. Returns how many were accepted.
func (self *memoryBoundSendFixture) forwardToNewDestinations(count int, timeout time.Duration) int {
	self.t.Helper()
	sourceId := NewId()
	accepted := 0
	for range count {
		transferFrameBytes, err := ProtoMarshal(&protocol.TransferFrame{
			TransferPath: NewTransferPath(sourceId, NewId(), Id{}).ToProtobuf(),
			Ack:          &protocol.Ack{MessageId: NewId().Bytes(), SequenceId: NewId().Bytes()},
		})
		if err != nil {
			self.t.Fatal(err)
		}
		if ok, _ := self.client.ForwardWithTimeoutDetailed(transferFrameBytes, timeout); ok {
			accepted += 1
		} else {
			MessagePoolReturn(transferFrameBytes)
		}
		synctest.Wait()
		self.drain()
	}
	return accepted
}

type memoryBoundForwardCensus struct {
	indexed    int
	active     int
	goroutines int
	owners     TransferMemoryOwnerGroup
}

// Read at quiescence only: the ledger sample must be coherent.
func (self *memoryBoundSendFixture) forwardCensus(ledger *TransferMemoryOwnerLedger) memoryBoundForwardCensus {
	self.t.Helper()
	var census memoryBoundForwardCensus
	func() {
		buffer := self.client.forwardBuffer
		buffer.mutex.Lock()
		defer buffer.mutex.Unlock()
		census.indexed = len(buffer.forwardSequences)
		census.active = len(buffer.activeForwardSequences)
	}()
	census.goroutines = memoryBoundBubbleGoroutineCount(self.t, memoryBoundForwardSequenceFrame)
	snapshot := ledger.Snapshot()
	if !snapshot.Complete {
		self.t.Fatalf("forward owner sample overlapped a lifecycle update at quiescence: %+v", snapshot)
	}
	census.owners = snapshot.Forward
	return census
}

// A forward sequence lives only while its destination is active. However many
// destinations a client has forwarded to, once IdleTimeout passes with no frame
// it keeps no forward sequence, goroutine or writer route selector for them:
// 16 destinations and 256 retire to the same zero. Below MaxSequenceCount
// (4096 at the defaults), a forwarder holds one sequence for each destination
// it forwarded to within the last IdleTimeout. The ledger, the buffer's maps
// and the goroutine scan agree while the sequences are live.
func TestMemoryBoundTransferForwardSequenceRetiresIdleDestinations(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, destinationCount := range []int{16, 256} {
		synctest.Test(t, func(t *testing.T) {
			ledger := &TransferMemoryOwnerLedger{}
			var idleTimeout time.Duration
			fixture := newMemoryBoundSendFixture(t, func(settings *ClientSettings) {
				memoryBoundResidentForwardSettings(settings, ledger)
				idleTimeout = settings.ForwardBufferSettings.IdleTimeout
			})
			baselineRoutes := fixture.routeDestinationCount()

			if accepted := fixture.forwardToNewDestinations(destinationCount, time.Second); accepted != destinationCount {
				t.Fatalf("%d of %d forwarded frames accepted", accepted, destinationCount)
			}
			live := fixture.forwardCensus(ledger)
			liveRoutes := fixture.routeDestinationCount()
			if live.indexed != destinationCount || live.active != destinationCount ||
				live.owners.Workers != int64(destinationCount) || live.goroutines != destinationCount {
				t.Fatalf("%d forwarded destinations: %+v", destinationCount, live)
			}
			if liveRoutes-baselineRoutes != destinationCount {
				t.Fatalf("the route manager tracks %d writer destinations for %d forwarded destinations", liveRoutes-baselineRoutes, destinationCount)
			}

			time.Sleep(idleTimeout + time.Second)
			synctest.Wait()
			retired := fixture.forwardCensus(ledger)
			retiredRoutes := fixture.routeDestinationCount()
			t.Logf("[memory-bound-forward-idle] destinations=%d live=%+v retired=%+v route_destinations=%d->%d->%d",
				destinationCount, live, retired, baselineRoutes, liveRoutes, retiredRoutes)
			if retired.indexed != 0 || retired.active != 0 || retired.goroutines != 0 ||
				retired.owners.Workers != 0 || retired.owners.KnownChannelSlotBytes != 0 ||
				retired.owners.FinishedTotal != uint64(destinationCount) {
				t.Fatalf("idle destinations kept forward state after IdleTimeout: %+v", retired)
			}
			if retiredRoutes != baselineRoutes {
				t.Fatalf("the route manager still tracks %d writer destinations after IdleTimeout, want %d", retiredRoutes, baselineRoutes)
			}
		})
	}
}

// MaxSequenceCount bounds the forward sequences a client keeps live, however
// many destinations it forwards to: 256 new destinations, each forwarded one
// frame through the resident's entry point and channel depth, leave at most
// the cap's sequences, goroutines and ledger workers, so at most the cap times
// one sequence's known bytes (its struct and 4096 channel slots, about 32 KiB)
// and a goroutine stack each. Forward sequences are charged to no budget (the
// owner chose the count cap over an envelope, 2026-12-17), so the bound is in
// sequences. A forwarder held or refused for a new destination is within the
// bound; the first destination must be accepted, and every sequence that made
// room has finished.
func TestMemoryBoundTransferForwardSequenceCountCapped(t *testing.T) {
	assertMessagePoolOwnership(t)
	const destinationCount = 256
	const maxSequenceCount = 8
	synctest.Test(t, func(t *testing.T) {
		ledger := &TransferMemoryOwnerLedger{}
		fixture := newMemoryBoundSendFixture(t, func(settings *ClientSettings) {
			memoryBoundResidentForwardSettings(settings, ledger)
			settings.ForwardBufferSettings.MaxSequenceCount = maxSequenceCount
		})
		accepted := fixture.forwardToNewDestinations(destinationCount, time.Second)
		census := fixture.forwardCensus(ledger)
		knownBytes := census.owners.KnownSequenceStructBytes + census.owners.KnownChannelSlotBytes
		perSequence := knownBytes / max(1, census.owners.Workers)
		t.Logf("[memory-bound-forward-count] destinations=%d max_sequences=%d accepted=%d workers=%d indexed=%d active=%d goroutines=%d finished=%d known_bytes=%d per_sequence=%d",
			destinationCount, maxSequenceCount, accepted, census.owners.Workers, census.indexed, census.active,
			census.goroutines, census.owners.FinishedTotal, knownBytes, perSequence)
		if accepted == 0 {
			t.Fatal("the first forwarded destination was refused")
		}
		if maxSequenceCount < census.owners.Workers || maxSequenceCount < census.active ||
			maxSequenceCount < census.indexed || maxSequenceCount < census.goroutines {
			t.Errorf("%d forwarded destinations keep %d live forward sequences (%d indexed, %d active, %d goroutines, %d known bytes each), more than the cap of %d",
				destinationCount, census.owners.Workers, census.indexed, census.active, census.goroutines, perSequence, maxSequenceCount)
		}
		if int64(census.goroutines) != census.owners.Workers || int64(census.active) != census.owners.Workers {
			t.Errorf("%d forward-sequence goroutines and %d active sequences for %d ledger workers",
				census.goroutines, census.active, census.owners.Workers)
		}
		if census.owners.FinishedTotal != uint64(int64(accepted)-census.owners.Workers) {
			t.Errorf("%d forward sequences finished, want the %d that made room", census.owners.FinishedTotal,
				int64(accepted)-census.owners.Workers)
		}
	})
}
