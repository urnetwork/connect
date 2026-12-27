// Memory bounds of transfer send sequences: their per-sequence state (RTT
// window, receiver round trips, delivery ring, pacing, flight) and their
// count and goroutines (SendBuffer.createSendSequence, runSendSequence).
//
// Real clients run inside a synctest bubble on in-memory routes. Counts come
// from the client's own owner census and from a scan of the goroutines of the
// test's own bubble, read after a quiescence barrier, so a run never depends on
// host speed or on goroutines another test left behind.
package connect

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Counts the goroutines of the caller's synctest bubble whose stack contains
// any of frames. The caller first waits for quiescence. Goroutine headers name
// their bubble, so goroutines of other bubbles or of no bubble are excluded.
func memoryBoundBubbleGoroutineCount(t *testing.T, frames ...string) int {
	t.Helper()
	stacks := make([]byte, 1024*1024)
	for {
		n := runtime.Stack(stacks, true)
		if n < len(stacks) {
			stacks = stacks[:n]
			break
		}
		stacks = make([]byte, 2*len(stacks))
	}
	goroutines := strings.Split(string(stacks), "\n\n")
	// The first goroutine is the caller.
	header, _, _ := strings.Cut(goroutines[0], "\n")
	start := strings.Index(header, "synctest bubble ")
	if start < 0 {
		t.Fatalf("goroutine scan outside a synctest bubble: %s", header)
	}
	bubble := header[start:]
	bubble = bubble[:strings.IndexAny(bubble, "],")]
	count := 0
	for _, goroutine := range goroutines {
		header, stack, _ := strings.Cut(goroutine, "\n")
		if !strings.Contains(header, bubble+"]") && !strings.Contains(header, bubble+",") {
			continue
		}
		for _, frame := range frames {
			if strings.Contains(stack, frame) {
				count += 1
				break
			}
		}
	}
	return count
}

const memoryBoundSendSequenceFrame = "connect.(*SendBuffer).runSendSequence"

// One real Client that sends NoAck messages to synthetic destinations over a
// single in-memory route the test drains. NoAck traffic retains no resend
// item, so whatever stays live after a send is sequence state alone.
type memoryBoundSendFixture struct {
	t      *testing.T
	ctx    context.Context
	client *Client
	out    Route
}

func newMemoryBoundSendFixture(t *testing.T, configure func(*ClientSettings)) *memoryBoundSendFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
	if configure != nil {
		configure(settings)
	}
	fixture := &memoryBoundSendFixture{
		t:      t,
		ctx:    ctx,
		client: NewClient(ctx, NewId(), NewNoContractClientOob(), settings),
		out:    make(Route, 1024),
	}
	fixture.client.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{fixture.out})
	t.Cleanup(func() {
		cancel()
		if err := fixture.client.CloseAndWait(context.Background()); err != nil {
			t.Errorf("close sender: %v", err)
		}
		fixture.drain()
	})
	synctest.Wait()
	return fixture
}

// Sends one NoAck message to each of count new destinations and waits until
// every write has reached the route.
func (self *memoryBoundSendFixture) sendToNewDestinations(count int) {
	self.t.Helper()
	for range count {
		destination := NewId()
		self.client.ContractManager().AddNoContractPeer(destination)
		frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "memory bound"})
		if ok, err := self.client.SendWithTimeoutDetailed(frame, destination, func(error) {}, time.Second, NoAck()); !ok {
			MessagePoolReturn(frame.MessageBytes)
			self.t.Fatalf("send to a new destination was refused: %v", err)
		}
		synctest.Wait()
		self.drain()
	}
}

func (self *memoryBoundSendFixture) drain() {
	for len(self.out) != 0 {
		MessagePoolReturn(<-self.out)
	}
}

// Destinations the writer side of the route manager still tracks.
func (self *memoryBoundSendFixture) routeDestinationCount() int {
	manager := self.client.RouteManager()
	manager.mutex.Lock()
	defer manager.mutex.Unlock()
	return len(manager.writerMatchState.destinationMultiRouteSelectors)
}

// A sequence lives only while its destination is active. However many
// destinations a client has talked to, once IdleTimeout passes with no traffic
// the client keeps no send sequence, pacing service, send-sequence goroutine or
// writer route selector for them: 16 destinations and 256 retire to the same
// zero. The census and the goroutine scan agree while the sequences are live.
func TestMemoryBoundTransferSendSequenceRetiresIdleDestinations(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, destinationCount := range []int{16, 256} {
		synctest.Test(t, func(t *testing.T) {
			var idleTimeout time.Duration
			fixture := newMemoryBoundSendFixture(t, func(settings *ClientSettings) {
				idleTimeout = settings.SendBufferSettings.IdleTimeout
			})
			baselineWorkers := fixture.client.MemoryOwnerCensus().SendWorkers
			baselineRoutes := fixture.routeDestinationCount()

			fixture.sendToNewDestinations(destinationCount)
			live := fixture.client.MemoryOwnerCensus()
			liveGoroutines := memoryBoundBubbleGoroutineCount(t, memoryBoundSendSequenceFrame)
			liveRoutes := fixture.routeDestinationCount()
			if liveRoutes-baselineRoutes != destinationCount {
				t.Fatalf("the route manager tracks %d writer destinations for %d active destinations", liveRoutes-baselineRoutes, destinationCount)
			}
			if live.SendWorkers-baselineWorkers != int64(destinationCount) {
				t.Fatalf("%d live send workers for %d active destinations", live.SendWorkers-baselineWorkers, destinationCount)
			}
			if int64(liveGoroutines) != live.SendWorkers {
				t.Fatalf("%d send-sequence goroutines for %d census workers", liveGoroutines, live.SendWorkers)
			}

			time.Sleep(idleTimeout + time.Second)
			synctest.Wait()
			retired := fixture.client.MemoryOwnerCensus()
			retiredGoroutines := memoryBoundBubbleGoroutineCount(t, memoryBoundSendSequenceFrame)
			retiredRoutes := fixture.routeDestinationCount()
			t.Logf("[memory-bound-send-idle] destinations=%d live_workers=%d live_goroutines=%d retired_workers=%d retired_indexed=%d retired_pacing=%d retired_goroutines=%d route_destinations=%d->%d->%d",
				destinationCount, live.SendWorkers, liveGoroutines, retired.SendWorkers, retired.SendIndexed,
				retired.PacingServices, retiredGoroutines, baselineRoutes, liveRoutes, retiredRoutes)
			if retired.SendWorkers != baselineWorkers || retired.SendIndexed > baselineWorkers || retired.PacingServices != 0 ||
				retired.KnownChannelSlotBytes != live.KnownChannelSlotBytes/max(1, live.SendWorkers)*baselineWorkers {
				t.Fatalf("idle destinations kept send state after IdleTimeout: %+v", retired)
			}
			if int64(retiredGoroutines) != baselineWorkers {
				t.Fatalf("%d send-sequence goroutines remain after IdleTimeout, want %d", retiredGoroutines, baselineWorkers)
			}
			if retiredRoutes != baselineRoutes {
				t.Fatalf("the route manager still tracks %d writer destinations after IdleTimeout, want %d", retiredRoutes, baselineRoutes)
			}
		})
	}
}

// A client's live send sequences are charged to its transfer budget and
// bounded by it. A client opens one sequence and one goroutine per active
// destination (and lane) and keeps it for IdleTimeout; each now holds an
// envelope (SendBufferSettings.SequenceMemoryByteCount) on the parent of its
// resend leaf, and a new destination the budget cannot pay for retires an
// idle sequence first. The bound this asserts is the one the receive side
// already has (ReceiveBufferSettings.MaxPeerSequenceCount) expressed in bytes:
// the live sequences' own known state must fit the client's transfer budget,
// and that budget must be charged for it. Before, 256 destinations held 256
// sequences and goroutines with every budget the client owns at zero.
func TestMemoryBoundTransferSendSequenceCountChargesClientBudget(t *testing.T) {
	assertMessagePoolOwnership(t)
	const destinationCount = 256
	synctest.Test(t, func(t *testing.T) {
		root := NewTransferMemoryBudget(kib(256))
		client := NewTransferMemoryBudgetWithParent(kib(256), root)
		resend := NewTransferMemoryBudgetWithParent(kib(128), client)
		rx := NewTransferMemoryBudgetWithParent(kib(128), client)
		fixture := newMemoryBoundSendFixture(t, func(settings *ClientSettings) {
			settings.SendBufferSettings.ResendQueueBudget = resend
			settings.SendBufferSettings.ResendQueueRetainedByteAccounting = true
			settings.ReceiveBufferSettings.ReceiveQueueBudget = rx
			settings.ReceiveBufferSettings.ReceiveQueueRetainedByteAccounting = true
		})
		fixture.sendToNewDestinations(destinationCount)
		census := fixture.client.MemoryOwnerCensus()
		goroutines := memoryBoundBubbleGoroutineCount(t, memoryBoundSendSequenceFrame)
		knownBytes := census.KnownSequenceStructBytes + census.KnownPacingStructBytes + census.KnownChannelSlotBytes
		perSequence := knownBytes / max(1, census.SendWorkers)
		maxSequences := int64(root.TotalByteCount()) / max(1, perSequence)
		t.Logf("[memory-bound-send-count] destinations=%d workers=%d goroutines=%d known_bytes=%d per_sequence=%d root=%d root_used=%d max_sequences=%d",
			destinationCount, census.SendWorkers, goroutines, knownBytes, perSequence, root.TotalByteCount(), root.UsedByteCount(), maxSequences)
		if maxSequences < census.SendWorkers {
			t.Errorf("%d live send sequences (%d known bytes each, plus a goroutine stack each) exceed the %d the client's %d-byte transfer budget can hold",
				census.SendWorkers, perSequence, maxSequences, root.TotalByteCount())
		}
		if used := root.UsedByteCount(); int64(used) < knownBytes {
			t.Errorf("the client's transfer budget is charged %d bytes for %d bytes of live send-sequence state", used, knownBytes)
		}
	})
}

// A sequence's own state is fixed-size rings sized by settings: the RTT window
// and its minimums (RttWindowSize), the receiver round-trip ring (RttWindowSize)
// and the delivery checkpoint ring. Traffic over time only overwrites them.
// After 64 acknowledged messages and after 1024, spread over tens of seconds of
// synctest time, every ring has the same length, the resend queue and item
// slots are empty, and one goroutine serves the destination.
func TestMemoryBoundTransferSendSequenceStateWithTraffic(t *testing.T) {
	assertMessagePoolOwnership(t)
	// Storage only: live sample counts move with timing, their storage must not.
	type stateSizes struct {
		rttWindow, rttMinimums, receiverSamples, delivered           int
		resendQueue, sendItemSlots, contracts, goroutines, sequences int
	}
	sizes := map[int]stateSizes{}
	for _, messageCount := range []int{64, 1024} {
		synctest.Test(t, func(t *testing.T) {
			var settings *SendBufferSettings
			fixture := newWindowRoundFixture(t, func(send *SendBufferSettings) {
				// A delivery-sized window owns a pacing service and a delivery
				// ring; a fixed synthetic target keeps the host out of its share.
				send.WindowSizing = WindowSizingFromDelivery
				send.applyWindowSizingForMemoryTarget(mib(64))
				settings = send
			}, nil, TransportTypeH1)
			fixture.startWire(10*time.Millisecond, 0)
			for index := range messageCount {
				if admitted, err := fixture.send(256); !admitted {
					t.Fatalf("message %d was not admitted: %v", index, err)
				}
				time.Sleep(20 * time.Millisecond)
			}
			// ackedCount is written by the sender's ACK callbacks; read it only
			// at quiescence
			for range 100 {
				synctest.Wait()
				if fixture.ackedCount == messageCount {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			synctest.Wait()
			if fixture.ackedCount != messageCount {
				t.Fatalf("%d of %d messages acknowledged", fixture.ackedCount, messageCount)
			}
			sequence := fixture.sequence()
			var size stateSizes
			rttCount, receiverCount := 0, 0
			func() {
				sequence.rttWindow.stateLock.Lock()
				defer sequence.rttWindow.stateLock.Unlock()
				size.rttWindow = len(sequence.rttWindow.window)
				size.rttMinimums = len(sequence.rttWindow.minimums)
				rttCount = sequence.rttWindow.windowCount
			}()
			if service := sequence.windowPacer.service; service != nil {
				service.stateLock.Lock()
				size.receiverSamples = len(service.receiverRoundTrips.samples)
				receiverCount = service.receiverRoundTrips.count
				service.stateLock.Unlock()
			}
			func() {
				sequence.deliveredBytesMutex.Lock()
				defer sequence.deliveredBytesMutex.Unlock()
				size.delivered = len(sequence.deliveredBytes)
			}()
			size.resendQueue = sequence.resendQueue.Len()
			size.sendItemSlots = len(sequence.sendItems)
			size.contracts = len(sequence.openSendContracts)
			size.goroutines = memoryBoundBubbleGoroutineCount(t, memoryBoundSendSequenceFrame)
			size.sequences = int(fixture.sender.MemoryOwnerCensus().SendWorkers)
			sizes[messageCount] = size
			t.Logf("[memory-bound-send-state] messages=%d %+v rtt_samples=%d receiver_samples=%d rtt_window_size=%d",
				messageCount, size, rttCount, receiverCount, settings.RttWindowSize)

			if size.rttWindow != settings.RttWindowSize || size.rttMinimums != settings.RttWindowSize || settings.RttWindowSize < rttCount {
				t.Fatalf("RTT window outgrew RttWindowSize %d: %+v with %d samples", settings.RttWindowSize, size, rttCount)
			}
			if rttCount == 0 {
				t.Fatal("no RTT sample was taken: the traffic never exercised the window")
			}
			if settings.RttWindowSize < size.receiverSamples || settings.RttWindowSize < receiverCount {
				t.Fatalf("receiver round trips outgrew RttWindowSize %d: %+v with %d samples", settings.RttWindowSize, size, receiverCount)
			}
			if deliveredBytesRingSize < size.delivered {
				t.Fatalf("delivery ring outgrew its %d checkpoints: %+v", deliveredBytesRingSize, size)
			}
			if size.resendQueue != 0 || size.sendItemSlots != 0 {
				t.Fatalf("acknowledged traffic left resend state: %+v", size)
			}
			if size.goroutines != size.sequences {
				t.Fatalf("%d send-sequence goroutines for %d sequences", size.goroutines, size.sequences)
			}
		})
	}
	if sizes[64] != sizes[1024] {
		t.Fatalf("send-sequence state grew with traffic: %+v for 64 messages, %+v for 1024", sizes[64], sizes[1024])
	}
}

// A destination that never acknowledges keeps every group a client sends it
// (Client.sendGroupToTargetWithTimeoutDetailed builds a SendPack per group)
// until the sequence's resend queue and handoff channel are full; after that
// the client refuses at once. What it holds is fixed by the resend leaf and
// SequenceBufferSize: 64 offered groups and 1024 leave the same retained
// items, resend use and pool roots, under those settings.
func TestMemoryBoundTransferSendGroupsHeldByResendBudget(t *testing.T) {
	assertMessagePoolOwnership(t)
	const resendByteCount = 128 * 1024
	const sequenceBufferSize = 16
	const frameByteCount = 1024
	type held struct {
		accepted, queuedPacks, resendItems int
		resendUsed                         ByteCount
		newPoolBytes                       ByteCount
	}
	helds := map[int]held{}
	for _, offerCount := range []int{64, 1024} {
		synctest.Test(t, func(t *testing.T) {
			root := NewTransferMemoryBudget(mib(4))
			client := NewTransferMemoryBudgetWithParent(mib(4), root)
			resend := NewTransferMemoryBudgetWithParent(resendByteCount, client)
			// Registered first, so it runs after the fixture has closed the client.
			t.Cleanup(func() {
				for _, budget := range []*TransferMemoryBudget{resend, client, root} {
					assertRetainedBudgetBalance(t, budget)
				}
			})
			fixture := newMemoryBoundSendFixture(t, func(settings *ClientSettings) {
				send := settings.SendBufferSettings
				send.WindowSizing = WindowSizingConstant
				send.applyWindowSizingForMemoryTarget(mib(64))
				send.ResendQueueBudget = resend
				send.ResendQueueRetainedByteAccounting = true
				send.ResendQueueMaxByteCount = resendByteCount
				send.ResendQueueMinByteCount = 0
				send.SequenceBufferSize = sequenceBufferSize
			})
			destination := NewId()
			fixture.client.ContractManager().AddNoContractPeer(destination)
			beforeRoots, beforeBytes := messagePoolOutstandingSnapshot()
			var h held
			for range offerCount {
				frames := make([]*protocol.Frame, 4)
				for i := range frames {
					frames[i] = RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{
						Content: string(make([]byte, frameByteCount)),
					})
				}
				ok, _ := fixture.client.sendGroupWithTimeoutDetailed(frames, destination, func(error) {}, 0)
				if !ok {
					for _, frame := range frames {
						MessagePoolReturn(frame.MessageBytes)
					}
				} else {
					h.accepted++
				}
				synctest.Wait()
				// the destination never answers: what reached the wire is gone
				fixture.drain()
			}
			synctest.Wait()
			fixture.drain()
			afterRoots, afterBytes := messagePoolOutstandingSnapshot()
			census := fixture.client.MemoryOwnerCensus()
			h.queuedPacks = int(census.QueuedPacks)
			func() {
				fixture.client.sendBuffer.mutex.Lock()
				defer fixture.client.sendBuffer.mutex.Unlock()
				for sequence := range fixture.client.sendBuffer.activeSendSequences {
					if sequence.destination == destination {
						h.resendItems = sequence.resendQueue.Len()
					}
				}
			}()
			h.resendUsed = resend.UsedByteCount()
			h.newPoolBytes = afterBytes - beforeBytes
			helds[offerCount] = h
			t.Logf("[memory-bound-send-groups] offered=%d %+v new_pool_roots=%d root_used=%d",
				offerCount, h, int64(afterRoots)-int64(beforeRoots), root.UsedByteCount())

			if h.accepted == 0 || h.accepted == offerCount {
				t.Fatalf("%d of %d groups accepted: the offer never reached the bound", h.accepted, offerCount)
			}
			if sequenceBufferSize < h.queuedPacks {
				t.Fatalf("%d packs queued for the sequence, more than SequenceBufferSize %d", h.queuedPacks, sequenceBufferSize)
			}
			if resendByteCount < h.resendUsed {
				t.Fatalf("resend use %d is over its leaf %d", h.resendUsed, resendByteCount)
			}
			// every retained item carries at least one frame
			if maxItems := resendByteCount / frameByteCount; maxItems < h.resendItems {
				t.Fatalf("%d items retained for resend, more than the %d the resend leaf can pay for", h.resendItems, maxItems)
			}
			// Retained items' frames and wire copies are charged to the resend
			// leaf; queued packs hold at most SequenceBufferSize groups more.
			if maxBytes := ByteCount(resendByteCount + sequenceBufferSize*4*2*frameByteCount); maxBytes < h.newPoolBytes {
				t.Fatalf("the sender keeps %d new pool bytes, more than %d", h.newPoolBytes, maxBytes)
			}
		})
	}
	if helds[64].resendItems != helds[1024].resendItems || helds[64].queuedPacks != helds[1024].queuedPacks {
		t.Fatalf("groups held for a silent destination grew with the offer: %+v for 64, %+v for 1024", helds[64], helds[1024])
	}
}
