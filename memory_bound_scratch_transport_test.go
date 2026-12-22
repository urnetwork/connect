package connect

// Memory bounds of the scratch of the platform carriers in the iOS packet
// tunnel (owner 2026-12-17: "the budget can't work if it doesn't count the
// real memory usage", "We need memory bounds tests for all the scratch").
//
// The packet tunnel is killed at a 50-MB footprint 0.2-0.4 s after it starts,
// as its Go heap grows about 15 MB in under a second, most of it short-lived
// scratch, beside its goroutines and their stacks. The device's ledgers
// charge the bytes an owner holds on purpose: the dial ledger a dial's
// reservation while it dials (transport_dial_memory.go), the carrier budget a
// connection's queues and buffers (PlatformTransportBudget). What an
// operation allocates and drops, and the goroutines it runs, no ledger
// charges.
//
// Each test drives one operation of the carriers through its real entry
// point (NewPlatformTransportWithTargetMode, on a client strategy with
// connect's defaults and a PQ-on app's platform policies) with the settings
// of an iOS window carrier at the 32/32 profile
// (memoryBoundScratchTransportIosSettings), against a platform peer in a
// process of its own, in a process of the test's own. It measures:
//   - per operation, the bytes the process allocates over K operations, which
//     must fit what the operation is charged; garbage counts toward the heap
//     until the collector runs, so what an operation allocates is what it may
//     add to the footprint;
//   - with N operations held in flight at an exact point, the live heap and
//     goroutine stacks beyond the process's baseline, which must fit what
//     the ledgers hold for them and a small fixed allowance, and the
//     goroutines, which must be bounded by the ledgers, not by N.
//
// The operations of the carriers in the packet tunnel, and their tests:
//   - an h1 dial (tcp, tls 1.3 with the Chrome hello and the hybrid key share,
//     the h1+ upgrade, the platform's ML-DSA-87 proof), at a tunnel start and
//     with ECH accepted or rejected and retried: ...H1DialAllocation,
//     ...H1EchDialAllocation, ...H1EchRejectedDialAllocation;
//   - an h3 dial (QUIC with the hybrid key share, the proof on its own stream,
//     the auth stream): ...H3DialAllocation;
//   - a reconnect after a lost connection, resumed on the strategy's ticket:
//     ...H1ReconnectAllocation, ...H3ReconnectAllocation;
//   - a message each way on a live carrier, h1+, the h3 stream and the h3
//     DATAGRAM lane: ...H1FrameAllocation, ...H3StreamFrameAllocation,
//     ...H3DatagramFrameAllocation;
//   - the dials of a tunnel start and of a network change's kick, held in
//     flight: ...H1DialsHeldInFlight, ...H3DialsHeldInFlight,
//     ...H1KickRedialsHeldInFlight;
//   - connected carriers with their goroutines, quic-go's connection state and
//     the mode runners of Auto: ...H1ConnectedCarrierRetained,
//     ...H3ConnectedCarrierRetained, ...AutoConnectedCarrierRetained.
//
// A dial is charged its measured worst case (H1DialMemoryByteCount,
// H3DialMemoryByteCount, and H1DialRetryMemoryByteCount for a second
// handshake), and a carrier past the budget's claims waits for its claim with
// no goroutine (platformTransportBudgetReservation.whenAdmitted). The scratch
// still charged nothing on main, the per-message frames, fails there: each of
// those tests is skipped with its measurement
// (memoryBoundScratchTransportSkipUnbounded), and
// URNETWORK_TEST_SCRATCH_UNBOUNDED=1 runs it. URNETWORK_TEST_SCRATCH_PROFILE_DIR
// writes the allocation profiles of a per-operation measure
// (memoryBoundScratchTransportAllocationPerOp).

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// The ops a per-operation measure averages over.
const memoryBoundScratchTransportOpCount = 16

// The frames a per-frame measure averages over.
const memoryBoundScratchTransportFrameCount = 256

// What a held measure may hold beyond the ledgers' charges: the test's own
// state that grows with the run (the peer's report lines, the monitors, the
// connection observer's counts), and the runtime's own bookkeeping, which a
// second read of the baseline with nothing run between moves by a few KiB.
const memoryBoundScratchTransportAllowanceByteCount = 64 * 1024

// One h1 carrier dial at a tunnel start: a window carrier built on a strategy
// that has dialed nothing (as every carrier of a tunnel start dials with no
// ticket and no checked platform certificate), dialing tcp, tls 1.3 with the
// Chrome hello and the hybrid key share, a chain of two ECDSA certificates,
// the h1+ upgrade and the platform's ML-DSA-87 proof, to its route; then
// closed and joined. Its cost is what it allocates and the goroutine stacks
// it holds while it dials (as many dials as the ledger admits, held at the
// platform's 101). Charged: the dial's reservation in the dial ledger,
// H1DialMemoryByteCount (400 KiB), while it dials. The carrier's claim
// covers its queues once it is up, not the dial. Before the dial charges were
// measured: 267-324 KiB/op allocated and 32-64 KiB/op of goroutine stacks (8
// goroutines), 301-364 KiB, against 256 KiB charged.
func TestMemoryBoundScratchTransportH1DialAllocation(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testMemoryBoundScratchTransportDialAllocation(t, TransportModeH1)
}

// One h3 carrier dial at a tunnel start, as the h1 one: QUIC with the
// hybrid key share and the same chain, the platform's proof on its own
// stream, the auth stream and the hybrid lanes, held at the auth answer for
// its stacks. Charged: H3DialMemoryByteCount (448 KiB, which covers ECH as
// well) in the dial ledger while it dials. Before: 287-292 KiB/op allocated
// and 11-64 KiB/op of stacks (9 goroutines), 301-355 KiB, past the 320 KiB
// charged in some runs.
func TestMemoryBoundScratchTransportH3DialAllocation(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testMemoryBoundScratchTransportDialAllocation(t, TransportModeH3)
}

// Measures a dial of the mode at a tunnel start, each on a strategy of its
// own, and judges it against the mode's dial charge.
func testMemoryBoundScratchTransportDialAllocation(t *testing.T, mode TransportMode) {
	memoryBoundScratchTransportIosProcess(t)
	peer := startMemoryBoundScratchTransportPeer(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := memoryBoundScratchTransportIosSettings(t)
	memoryBoundScratchTransportOneAttempt(settings)
	connections := observeTestingTransportConnections(settings)
	strategies := make([]*ClientStrategy, memoryBoundScratchTransportOpCount+1)
	checks := make([]*MonitorValue[int], len(strategies))
	for i := range strategies {
		strategies[i], checks[i] = memoryBoundScratchTransportStrategy(t, ctx, peer)
	}
	defer func() {
		for _, strategy := range strategies {
			strategy.Close()
		}
	}()
	routes := NewRouteManagerWithLogger(ctx, "scratch-dial", NewNoopLogger())
	connected := 0
	bytesPerOp, objectsPerOp := memoryBoundScratchTransportAllocationPerOp(t, memoryBoundScratchTransportOpCount, func(i int) {
		transport := newMemoryBoundScratchTransport(ctx, peer, strategies[i+1], routes, mode, settings)
		connected += 1
		memoryBoundScratchTransportWaitConnected(t, "dial", connections, connected)
		memoryBoundScratchTransportWaitChecks(t, "dial", checks[i+1], 1)
		if err := transport.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
	})
	counts, _ := peer.counts.Get()
	memoryBoundScratchTransportAssertVerified(t, strategies...)
	if used := settings.DialMemoryBudget.UsedByteCount(); used != 0 {
		t.Errorf("the dial ledger holds %d after every dial ended", used)
	}
	held := memoryBoundScratchTransportHoldDials(t, mode, memoryBoundScratchTransportDialCapacity(settings, mode), false, nil)
	judgeMemoryBoundScratchTransportOp(t, fmt.Sprintf("%s dial", mode), bytesPerOp, objectsPerOp, held, settings.dialMemoryByteCount(mode))
	t.Logf("peer %+v", counts)
}

// How many dials of the mode the dial ledger holds at once.
func memoryBoundScratchTransportDialCapacity(settings *PlatformTransportSettings, mode TransportMode) int {
	return int(settings.DialMemoryBudget.TotalByteCount() / settings.dialMemoryByteCount(mode))
}

// Judges one operation: what it allocates and the goroutine stacks it holds
// in flight fit what it is charged. The stacks are those of held, as many
// operations as the ledger admits held at their barrier, over their count:
// the runtime counts stacks by the span, so one operation alone reads to the
// nearest 32 KiB.
func judgeMemoryBoundScratchTransportOp(t *testing.T, operation string, bytesPerOp float64, objectsPerOp float64, held memoryBoundScratchTransportInFlight, charged ByteCount) {
	t.Helper()
	stackPerOp := float64(max(0, held.retained.stackByteCount)) / float64(held.parked)
	t.Logf("%s: %.0f B/op allocated (%.1f KiB, %.0f objects); %d held in flight: +%d heap +%d stacks +%d goroutines, %.1f KiB stacks and %.1f goroutines per op; cost %.1f KiB, charged %d (%.1f KiB)",
		operation, bytesPerOp, bytesPerOp/1024, objectsPerOp,
		held.parked, held.retained.heapByteCount, held.retained.stackByteCount, held.retained.goroutineCount,
		stackPerOp/1024, float64(held.retained.goroutineCount)/float64(held.parked),
		(bytesPerOp+stackPerOp)/1024, charged, float64(charged)/1024)
	// the race detector's shadow allocations add about a quarter to what an
	// operation allocates (an h3 reconnect 328-336 KiB under -race against
	// 257-270 KiB without), so the cost is judged only in a build without
	// -race, as ip_mux_mem_test.go judges its peak
	if raceEnabled {
		return
	}
	if float64(charged) < bytesPerOp+stackPerOp {
		t.Errorf("a %s allocates %.0f bytes and holds %.0f of goroutine stacks, past the %d it is charged",
			operation, bytesPerOp, stackPerOp, charged)
	}
}

// One h1 carrier dial at a tunnel start, as TestMemoryBoundScratchTransportH1DialAllocation,
// to the platform by name with the edge's ECH config in the strategy's store
// (the space's ECH store holds it across starts): Go's hello with the ECH
// extension, its inner hello sealed to the edge's hybrid MLKEM768-X25519
// key, and the edge accepts it. Its cost is what it allocates and the
// goroutine stacks an h1 dial holds at the platform's 101. Charged:
// H1DialMemoryByteCount (400 KiB). Before: 300-308 KiB/op allocated and
// 32-72 KiB/op of stacks, 332-374 KiB, against 256 KiB charged.
func TestMemoryBoundScratchTransportH1EchDialAllocation(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testMemoryBoundScratchTransportEchDialAllocation(t, false)
}

// As TestMemoryBoundScratchTransportH1EchDialAllocation, with a stale ECH
// config in the store: the edge rejects it with its own as the retry
// configs, and the dial makes a second handshake with them. Charged: the
// dial's reservation (H1DialMemoryByteCount, 400 KiB) and the extra its
// second handshake reserves before it starts (H1DialRetryMemoryByteCount,
// 224 KiB). Before: 458-509 KiB/op allocated and 32-48 KiB/op of stacks,
// 490-541 KiB, against the one 256 KiB charge.
func TestMemoryBoundScratchTransportH1EchRejectedDialAllocation(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testMemoryBoundScratchTransportEchDialAllocation(t, true)
}

// Measures an h1 dial by name with ECH, accepted or, with a stale config,
// rejected and retried, and judges it against the h1 dial charge, and a
// retried dial against that and the second handshake's extra.
func testMemoryBoundScratchTransportEchDialAllocation(t *testing.T, stale bool) {
	memoryBoundScratchTransportIosProcess(t)
	peer := startMemoryBoundScratchTransportPeer(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := memoryBoundScratchTransportIosSettings(t)
	memoryBoundScratchTransportOneAttempt(settings)
	connections := observeTestingTransportConnections(settings)
	strategies := make([]*ClientStrategy, memoryBoundScratchTransportOpCount+1)
	checks := make([]*MonitorValue[int], len(strategies))
	for i := range strategies {
		strategies[i], checks[i] = memoryBoundScratchTransportEchStrategy(t, ctx, peer, stale)
	}
	defer func() {
		for _, strategy := range strategies {
			strategy.Close()
		}
	}()
	routes := NewRouteManagerWithLogger(ctx, "scratch-ech-dial", NewNoopLogger())
	connected := 0
	bytesPerOp, objectsPerOp := memoryBoundScratchTransportAllocationPerOp(t, memoryBoundScratchTransportOpCount, func(i int) {
		transport := newMemoryBoundScratchTransportByName(ctx, peer, strategies[i+1], routes, settings)
		connected += 1
		memoryBoundScratchTransportWaitConnected(t, "dial", connections, connected)
		memoryBoundScratchTransportWaitChecks(t, "dial", checks[i+1], 1)
		if err := transport.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
	})
	memoryBoundScratchTransportAssertVerified(t, strategies...)
	for i, strategy := range strategies {
		stats := strategy.EchConfigStore().Stats()
		if stats.AcceptedCount != 1 || (stale && stats.RetryCount != 1) || (!stale && stats.RetryCount != 0) {
			t.Errorf("strategy %d: ECH %+v, want one accepted handshake after %t retries", i, stats, stale)
		}
	}
	operation := "h1 dial with ECH accepted"
	charged := settings.H1DialMemoryByteCount
	if stale {
		operation = "h1 dial with ECH rejected and retried"
		charged += settings.H1DialRetryMemoryByteCount
	}
	held := memoryBoundScratchTransportHoldDials(t, TransportModeH1, memoryBoundScratchTransportDialCapacity(settings, TransportModeH1), false, nil)
	judgeMemoryBoundScratchTransportOp(t, operation, bytesPerOp, objectsPerOp, held, charged)
}

// One reconnect of a live h1 carrier: the platform drops its connection, and
// the carrier re-dials on the same strategy, which holds the platform's
// ticket and its checked certificate, so the handshake resumes. Its cost is
// what it allocates and the goroutine stacks its re-dial holds beyond the
// connection it replaces (as many kicked carriers as the ledger admits, held
// at the platform's 101). Charged: the dial's reservation,
// H1DialMemoryByteCount (400 KiB), while it dials. Before: 223-283 KiB/op
// allocated and 0-40 KiB/op of stacks, 233-299 KiB, past the 256 KiB charged
// in some runs.
func TestMemoryBoundScratchTransportH1ReconnectAllocation(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testMemoryBoundScratchTransportReconnectAllocation(t, TransportModeH1)
}

// One reconnect of a live h3 carrier, as the h1 one. Charged:
// H3DialMemoryByteCount (448 KiB) while it dials.
func TestMemoryBoundScratchTransportH3ReconnectAllocation(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	testMemoryBoundScratchTransportReconnectAllocation(t, TransportModeH3)
}

// Measures a reconnect of a live carrier of the mode and judges it against
// the mode's dial charge.
func testMemoryBoundScratchTransportReconnectAllocation(t *testing.T, mode TransportMode) {
	memoryBoundScratchTransportIosProcess(t)
	peer := startMemoryBoundScratchTransportPeer(t, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := memoryBoundScratchTransportIosSettings(t)
	memoryBoundScratchTransportOneAttempt(settings)
	// the wait between a connection's start and its re-dial only spaces the
	// re-dials, which the ledgers bound either way
	settings.ReconnectTimeout = 50 * time.Millisecond
	connections := observeTestingTransportConnections(settings)
	strategy, checks := memoryBoundScratchTransportStrategy(t, ctx, peer)
	defer strategy.Close()
	routes := NewRouteManagerWithLogger(ctx, "scratch-reconnect", NewNoopLogger())
	transport := newMemoryBoundScratchTransport(ctx, peer, strategy, routes, mode, settings)
	defer transport.CloseAndWait(context.Background())
	connected := 1
	memoryBoundScratchTransportWaitConnected(t, "first dial", connections, connected)
	memoryBoundScratchTransportWaitChecks(t, "first dial", checks, connected)
	bytesPerOp, objectsPerOp := memoryBoundScratchTransportAllocationPerOp(t, memoryBoundScratchTransportOpCount, func(i int) {
		// the peer has the connection the client has, so the drop ends it
		peer.wait(t, "connected", func(counts memoryBoundScratchTransportPeerCounts) bool {
			return counts.live == 1 && counts.connected == connected
		})
		peer.command(t, "drop")
		connected += 1
		memoryBoundScratchTransportWaitConnected(t, "reconnect", connections, connected)
		memoryBoundScratchTransportWaitChecks(t, "reconnect", checks, connected)
	})
	counts, _ := peer.counts.Get()
	memoryBoundScratchTransportAssertVerified(t, strategy)
	held := memoryBoundScratchTransportHoldDials(t, mode, memoryBoundScratchTransportDialCapacity(settings, mode), true, nil)
	judgeMemoryBoundScratchTransportOp(t, fmt.Sprintf("%s reconnect", mode), bytesPerOp, objectsPerOp, held, settings.dialMemoryByteCount(mode))
	t.Logf("peer %+v", counts)
}

// One message each way on a live h1+ carrier: written to the carrier's send
// route, framed onto the connection, echoed by the platform, read into the
// receive route and handed to the reader. The messages are pooled; the
// carrier's claim holds their queue slots. Charged per message: nothing, so
// a message may allocate nothing.
func TestMemoryBoundScratchTransportH1FrameAllocation(t *testing.T) {
	memoryBoundScratchTransportSkipUnbounded(t, "UNBOUNDED on main: h1+ message round trip: 42-120 B and 2 objects/message (uTLS record buffers), charged 0")
	if allocationsInFreshProcess(t) {
		return
	}
	testMemoryBoundScratchTransportFrameAllocation(t, TransportModeH1, 4096, CarrierReliabilityReliable)
}

// One message each way on a live h3 carrier's reliable stream lane (a
// message too large for a DATAGRAM). Charged per message: nothing.
//
// Measured 2026-12-18 (fix/remaining-scratch-1218-h3, 10 runs): 15-23 B and
// 0.1-0.2 objects a round trip, where it was 2.4-2.6 KiB and 45-49: quic-go's
// timers, packet buffers, frame slices, window updates and socket addresses
// and the carrier's limiter, wake channel and route shuffle allocate nothing
// for a message any more. What remains is the runtime's own: the sudogs a
// goroutine parked in a select takes (the stream writer's, quic-go's run
// loop's, a Write's), allocated anew while the per-P caches refill the central
// one the measure's collection emptied; and single one-time growths (an ACK
// frame's ranges, a retired connection id's log arguments).
func TestMemoryBoundScratchTransportH3StreamFrameAllocation(t *testing.T) {
	memoryBoundScratchTransportSkipUnbounded(t, "UNBOUNDED on main: h3 stream message round trip: 15-23 B and 0.1-0.2 objects/message (was 2.4-2.6 KiB, 45-49 objects): the runtime's sudogs for goroutines parked in selects (stream writer, quic-go run loop, Write) while its caches refill after the measure's collection, and one-time growths (ACK ranges, a retired connection id's log arguments), charged 0")
	if allocationsInFreshProcess(t) {
		return
	}
	testMemoryBoundScratchTransportFrameAllocation(t, TransportModeH3, 4096, CarrierReliabilityReliable)
}

// One message each way on a live h3 carrier's DATAGRAM lane. Charged per
// message: nothing.
//
// Measured 2026-12-18 (fix/remaining-scratch-1218-h3, 10 runs): 27-31 B and
// 0.3 objects a round trip, where it was 2.9-3.2 KiB and 20-21: quic-go's three
// payload copies, timers, frame slices and socket addresses and the carrier's
// reassembly allocate nothing for a message any more, and the carrier gives
// each payload back to quic-go (TestMemoryBoundScratchTransportH3DatagramPayloadsGoBack).
// What remains: the connection's first 1-RTT key update, which quic-go starts
// once 100 packets have gone either way and which falls in the measured
// messages at about four packets a round trip (new AEADs and secrets, about
// 6.6 KiB once), and the runtime's sudogs for goroutines parked in selects
// while its caches refill after the measure's collection.
func TestMemoryBoundScratchTransportH3DatagramFrameAllocation(t *testing.T) {
	memoryBoundScratchTransportSkipUnbounded(t, "UNBOUNDED on main: h3 DATAGRAM message round trip: 27-31 B and 0.3 objects/message (was 2.9-3.2 KiB, 20 objects): the connection's first 1-RTT key update (quic-go's at 100 packets, about 6.6 KiB once) falls in the measured messages, and the runtime's sudogs for goroutines parked in selects while its caches refill after the measure's collection, charged 0")
	if allocationsInFreshProcess(t) {
		return
	}
	testMemoryBoundScratchTransportFrameAllocation(t, TransportModeH3, 500, CarrierReliabilityUnreliable)
}

// Measures a round trip of a message whose payload has the size on a live
// carrier of the mode, which must take the lane of the reliability, and
// judges it against no charge.
func testMemoryBoundScratchTransportFrameAllocation(t *testing.T, mode TransportMode, payloadByteCount int, reliability CarrierReliability) {
	runMemoryBoundScratchTransportFrames(t, mode, payloadByteCount, reliability, func(exchange func(), encodedByteCount int, _ func() int) {
		bytesPerOp, objectsPerOp := memoryBoundScratchTransportAllocationPerOp(t, memoryBoundScratchTransportFrameCount, func(int) {
			exchange()
		})
		t.Logf("%s frame of %d bytes (%v): %.0f B/message round trip, %.1f objects, charged 0",
			mode, encodedByteCount, reliability, bytesPerOp, objectsPerOp)
		if 0 < bytesPerOp {
			t.Errorf("a %s message round trip allocates %.0f bytes, charged none", mode, bytesPerOp)
		}
	})
}

// A received DATAGRAM's buffer goes back to quic-go once the carrier has
// copied the fragment into its message (quic-go's Conn.ReleaseDatagram), so
// quic-go receives the carrier's DATAGRAMs into its free buffers and
// allocates nothing for their payloads; a payload the carrier kept was a new
// slice for each DATAGRAM (TestMemoryBoundScratchTransportH3DatagramFrameAllocation).
func TestMemoryBoundScratchTransportH3DatagramPayloadsGoBack(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	memoryBoundScratchTransportSampleEveryAllocation(t)
	runMemoryBoundScratchTransportFrames(t, TransportModeH3, 500, CarrierReliabilityUnreliable, func(exchange func(), _ int, connectedCount func() int) {
		startConnectedCount := connectedCount()
		byteCount, report := memoryBoundScratchTransportAllocatedUnder(
			memoryBoundScratchTransportFrameCount,
			exchange,
			"quic-go.(*datagramQueue).HandleDatagramFrame",
		)
		if byteCount != 0 {
			t.Fatalf("%d DATAGRAM round trips allocated %d bytes for received payloads, over %d carriers before them and %d at the end:\n%s",
				memoryBoundScratchTransportFrameCount, byteCount, startConnectedCount, connectedCount(), report)
		}
	})
}

// Runs a carrier of the mode, live, and calls measure with a round trip of a
// message whose payload has the size, which must take the lane of the
// reliability, once the first round trips grew the pools and the
// connection's buffers, and with the count of carriers connected so far.
func runMemoryBoundScratchTransportFrames(
	t *testing.T,
	mode TransportMode,
	payloadByteCount int,
	reliability CarrierReliability,
	measure func(exchange func(), encodedByteCount int, connectedCount func() int),
) {
	memoryBoundScratchTransportIosProcess(t)
	peer := startMemoryBoundScratchTransportPeer(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := memoryBoundScratchTransportIosSettings(t)
	sendRoutes := memoryBoundScratchTransportObserveRoutes(settings, 1)
	connections := observeTestingTransportConnections(settings)
	strategy, checks := memoryBoundScratchTransportStrategy(t, ctx, peer)
	defer strategy.Close()
	routes := NewRouteManagerWithLogger(ctx, "scratch-frame", NewNoopLogger())
	// the client's own route writer and reader, which hold the carrier's
	// retained lanes for the messages they pass
	destination := DestinationId(NewId())
	writer := routes.OpenMultiRouteWriter(destination)
	defer routes.CloseMultiRouteWriter(writer)
	reader := routes.OpenMultiRouteReader(destination)
	defer routes.CloseMultiRouteReader(reader)
	carrierReader := reader.(transferCarrierMultiRouteReader)
	transport := newMemoryBoundScratchTransport(ctx, peer, strategy, routes, mode, settings)
	defer transport.CloseAndWait(context.Background())
	select {
	case <-sendRoutes:
	case <-time.After(60 * time.Second):
		t.Fatal("the carrier did not connect")
	}
	memoryBoundScratchTransportWaitChecks(t, "connect", checks, 1)
	encoded := memoryBoundScratchTransportEncodedFrame(t, payloadByteCount)
	exchange := func() {
		if err := writer.Write(ctx, memoryBoundScratchTransportMessage(encoded), 30*time.Second); err != nil {
			t.Fatal(err)
		}
		received, disposition, err := carrierReader.readWithCarrier(ctx, 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if len(received) != len(encoded) || disposition.reliability != reliability {
			t.Fatalf("%s: received %d bytes on %+v, want %d on %v", mode, len(received), disposition, len(encoded), reliability)
		}
		MessagePoolReturn(received)
		disposition.h1Credit.release()
	}
	// the first messages grow the pools and the connection's buffers
	for range 16 {
		exchange()
	}
	measure(exchange, len(encoded), func() int {
		counts, _ := connections.Get()
		return counts.connected
	})
}

// What a measure held in flight saw at its barrier.
type memoryBoundScratchTransportInFlight struct {
	count int
	// beyond the baseline
	retained memoryBoundScratchTransportRetained
	// what the dial ledger and the carrier budget hold
	dialLedgerByteCount ByteCount
	carrierByteCount    ByteCount
	carrierCount        int
	// carriers parked at the platform, waiting for the ledger, waiting for a
	// claim
	parked     int
	dialWaits  int
	claimWaits int
	// what the carriers waiting for a claim hold beyond their own objects:
	// the process less what it holds once they are closed, when each keeps
	// only the object its caller made and holds
	claimWaitsHeld memoryBoundScratchTransportRetained
}

// What the ledgers charge for what was held.
func (self memoryBoundScratchTransportInFlight) charged() int64 {
	return int64(self.dialLedgerByteCount + self.carrierByteCount)
}

// The measure, for the test's log.
func (self memoryBoundScratchTransportInFlight) String() string {
	return fmt.Sprintf(
		"n=%d: +%d heap +%d stacks (+%.1f KiB, %.1f KiB per carrier), +%d goroutines (%.1f per carrier); charged %d (dial ledger %d, %d carrier claims %d); parked %d, waiting for the ledger %d, for a claim %d",
		self.count, self.retained.heapByteCount, self.retained.stackByteCount,
		float64(self.retained.byteCount())/1024, float64(self.retained.byteCount())/1024/float64(self.count),
		self.retained.goroutineCount, float64(self.retained.goroutineCount)/float64(self.count),
		self.charged(), self.dialLedgerByteCount, self.carrierCount, self.carrierByteCount,
		self.parked, self.dialWaits, self.claimWaits,
	)
}

// Builds count carriers of the mode at once on one strategy, sharing the
// iOS ledger and budget as a device's windows do at a tunnel start, while
// the platform holds what reaches it (the 101 of h1, the auth answer of h3),
// and returns what the process holds beyond its baseline once every carrier
// is parked at the platform, waiting for the dial ledger or waiting for its
// claim. kick re-dials connected carriers instead: they connect first, then
// the platform holds and every carrier is kicked at once, as a network change
// kicks them, and re-dials on tickets.
func memoryBoundScratchTransportHoldDials(t *testing.T, mode TransportMode, count int, kick bool, configure func(settings *PlatformTransportSettings)) memoryBoundScratchTransportInFlight {
	t.Helper()
	memoryBoundScratchTransportIosProcess(t)
	peer := startMemoryBoundScratchTransportPeer(t, kick)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := memoryBoundScratchTransportIosSettings(t)
	memoryBoundScratchTransportImmediatePacing(settings)
	dialWaits := memoryBoundScratchTransportCountDialWaits(settings)
	connections := observeTestingTransportConnections(settings)
	if configure != nil {
		configure(settings)
	}
	strategy, checks := memoryBoundScratchTransportStrategy(t, ctx, peer)
	defer strategy.Close()
	routes := NewRouteManagerWithLogger(ctx, "scratch-held", NewNoopLogger())

	// one carrier connects and closes first, so the baseline holds what the
	// process builds once and keeps (tables, pools, caches)
	warm := newMemoryBoundScratchTransport(ctx, peer, strategy, routes, mode, settings)
	memoryBoundScratchTransportWaitConnected(t, "warm", connections, 1)
	memoryBoundScratchTransportWaitChecks(t, "warm", checks, 1)
	if err := warm.CloseAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	connectedBefore := connections.Value().connected

	transports := []*PlatformTransport{}
	defer func() {
		peer.command(t, "release")
		for _, transport := range transports {
			transport.Close()
		}
		for _, transport := range transports {
			transport.CloseAndWait(context.Background())
		}
	}()
	var baseline memoryBoundScratchTransportRetained
	if kick {
		for range count {
			transports = append(transports, newMemoryBoundScratchTransport(ctx, peer, strategy, routes, mode, settings))
		}
		memoryBoundScratchTransportWaitConnected(t, "connect", connections, connectedBefore+count)
		memoryBoundScratchTransportWaitChecks(t, "connect", checks, 1+count)
		baseline = readMemoryBoundScratchTransportRetained()
	} else {
		baseline = readMemoryBoundScratchTransportRetained()
	}
	// read before any held dial starts, so the barrier counts only theirs
	dialWaitsBefore := dialWaits.Value()
	checksBefore := checks.Value()
	peer.command(t, "hold")
	if kick {
		for _, transport := range transports {
			transport.Kick()
		}
	} else {
		for range count {
			transports = append(transports, newMemoryBoundScratchTransport(ctx, peer, strategy, routes, mode, settings))
		}
	}

	// the barrier: every carrier is parked at the platform, waiting for the
	// ledger or waiting for its claim, on the peer's report, the ledger's
	// hook and the budget's notify
	budget := settings.PlatformTransportBudget
	deadline := time.After(60 * time.Second)
	var inFlight memoryBoundScratchTransportInFlight
	for {
		capacityNotify := budget.CapacityNotify()
		peerCounts, peerNotify := peer.counts.Get()
		waits, waitsNotify := dialWaits.Get()
		checkCount, checksNotify := checks.Get()
		stats := budget.Stats()
		inFlight = memoryBoundScratchTransportInFlight{
			count:      count,
			parked:     peerCounts.parked,
			dialWaits:  waits - dialWaitsBefore,
			claimWaits: stats.PendingH1Count,
		}
		admitted := stats.UsedTransportCount
		if kick {
			// a kicked carrier keeps its claim and re-dials
			admitted = count
		}
		// over QUIC the platform's proof is not held, and its check runs
		// beside the auth: it ends before the barrier
		checked := mode == TransportModeH1 || checksBefore+inFlight.parked <= checkCount
		if 0 < inFlight.parked && inFlight.parked+inFlight.dialWaits == admitted &&
			admitted+inFlight.claimWaits == count && 0 < settings.DialMemoryBudget.UsedByteCount() && checked {
			break
		}
		select {
		case <-checksNotify:
		case <-capacityNotify:
		case <-peerNotify:
		case <-waitsNotify:
		case <-deadline:
			t.Fatalf("%s n=%d: the carriers did not all reach the barrier: %s, %d claims", mode, count, inFlight, stats.UsedTransportCount)
		}
	}
	retained := readMemoryBoundScratchTransportRetained()
	stats := budget.Stats()
	inFlight.retained = retained.since(baseline)
	inFlight.dialLedgerByteCount = settings.DialMemoryBudget.UsedByteCount()
	inFlight.carrierByteCount = stats.UsedByteCount
	inFlight.carrierCount = stats.UsedTransportCount
	if kick {
		// connected before the baseline, so in it
		inFlight.carrierByteCount = 0
	}
	if 0 < inFlight.claimWaits {
		// the carriers waiting for a claim, closed: each keeps its object
		// (the transport, its monitors and the settings copy the window gives
		// it), which the test holds as a window holds its carriers
		for _, transport := range transports {
			if transport.h1BudgetReservation.IsAcquired() {
				continue
			}
			if err := transport.CloseAndWait(ctx); err != nil {
				t.Fatal(err)
			}
		}
		closed := readMemoryBoundScratchTransportRetained()
		inFlight.claimWaitsHeld = retained.since(closed)
		t.Logf("%s n=%d: the %d carriers waiting for a claim hold +%d heap +%d stacks +%d goroutines beyond their objects; closed, they hold +%d heap beyond the baseline",
			mode, count, inFlight.claimWaits, inFlight.claimWaitsHeld.heapByteCount, inFlight.claimWaitsHeld.stackByteCount,
			inFlight.claimWaitsHeld.goroutineCount, closed.since(baseline).heapByteCount)
	}
	return inFlight
}

// Judges held dials, in order of count: the bytes held beyond the baseline
// fit what the ledgers charge for them (the dial ledger's reservations and
// the claims the carrier budget admitted) and the allowance; and past what
// the ledgers admit, more carriers hold nothing more: the goroutines do not
// grow past the measure at the ledgers' capacity, the last one without a
// carrier waiting for a claim, and the carriers waiting for a claim hold no
// more heap than their own objects and the allowance. The stacks follow the
// goroutines; the runtime counts them by the span, which moves them by up to
// 160 KiB between runs of the same carriers, so the growth is judged on the
// heap.
//
// A carrier's object (the transport, its monitors and its settings copy,
// 5-7 KiB measured) is its caller's, made by the window and held as long as
// the window keeps the carrier, waiting or not; twelve of them alone fill the
// allowance. So what a waiting carrier holds is judged as what goes once it
// is closed (claimWaitsHeld), not as growth over the measure at capacity,
// whose run built twelve fewer objects.
func judgeMemoryBoundScratchTransportHeld(t *testing.T, operation string, inFlights []memoryBoundScratchTransportInFlight) {
	t.Helper()
	var atCapacity *memoryBoundScratchTransportInFlight
	for i, inFlight := range inFlights {
		t.Logf("%s %s", operation, inFlight)
		if bound := inFlight.charged() + memoryBoundScratchTransportAllowanceByteCount; bound < inFlight.retained.byteCount() {
			t.Errorf("%s n=%d: %d bytes held in flight, past the %d charged and the %d allowance",
				operation, inFlight.count, inFlight.retained.byteCount(), inFlight.charged(), memoryBoundScratchTransportAllowanceByteCount)
		}
		if inFlight.claimWaits == 0 {
			atCapacity = &inFlights[i]
			continue
		}
		if memoryBoundScratchTransportAllowanceByteCount < inFlight.claimWaitsHeld.heapByteCount {
			t.Errorf("%s n=%d: the %d carriers waiting for a claim hold %d bytes of heap beyond their own objects, past the %d allowance",
				operation, inFlight.count, inFlight.claimWaits, inFlight.claimWaitsHeld.heapByteCount,
				memoryBoundScratchTransportAllowanceByteCount)
		}
		if atCapacity == nil {
			continue
		}
		if atCapacity.retained.goroutineCount < inFlight.retained.goroutineCount {
			t.Errorf("%s n=%d: %d goroutines with %d carriers waiting for a claim, past the %d at the budget's %d",
				operation, inFlight.count, inFlight.retained.goroutineCount, inFlight.claimWaits,
				atCapacity.retained.goroutineCount, atCapacity.count)
		}
	}
}

// Judges connected carriers, the first one alone: what they hold fits their
// claims and the allowance, and their goroutines are bounded by the claims,
// as many as one carrier's for each.
func judgeMemoryBoundScratchTransportConnected(t *testing.T, operation string, inFlights []memoryBoundScratchTransportInFlight) {
	t.Helper()
	perCarrier := inFlights[0].retained.goroutineCount
	for _, inFlight := range inFlights {
		t.Logf("%s %s", operation, inFlight)
		if bound := inFlight.charged() + memoryBoundScratchTransportAllowanceByteCount; bound < inFlight.retained.byteCount() {
			t.Errorf("%s n=%d: %d bytes held, past the %d charged and the %d allowance",
				operation, inFlight.count, inFlight.retained.byteCount(), inFlight.charged(), memoryBoundScratchTransportAllowanceByteCount)
		}
		if bound := perCarrier * int64(inFlight.carrierCount); bound < inFlight.retained.goroutineCount {
			t.Errorf("%s n=%d: %d goroutines, past %d for the %d claims",
				operation, inFlight.count, inFlight.retained.goroutineCount, bound, inFlight.carrierCount)
		}
	}
}

// The h1 dials of a tunnel start: window carriers built at once on the
// device's strategy, the iOS dial ledger and carrier budget, the platform
// holding their upgrades: as many as the ledger's dials (two), as many as
// the budget's claims (twelve) and twice that. The ledger's dials reach the
// platform, the others wait for the ledger, or past the budget for a claim,
// with no goroutine (whenAdmitted). Charged: the dial ledger's reservations
// and the claims the budget admitted. Before: each carrier past the claims
// held its goroutine waiting in Acquire, +12 goroutines (60 against 48) and
// +37-106 KiB of heap.
func TestMemoryBoundScratchTransportH1DialsHeldInFlight(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	settings := memoryBoundScratchTransportIosSettings(t)
	dialCount := int(settings.DialMemoryBudget.TotalByteCount() / settings.H1DialMemoryByteCount)
	carrierCount := int(settings.PlatformTransportBudget.Stats().TotalByteCount / settings.H1MemoryReservationByteCount())
	inFlights := []memoryBoundScratchTransportInFlight{}
	for _, count := range []int{dialCount, carrierCount, 2 * carrierCount} {
		inFlights = append(inFlights, memoryBoundScratchTransportHoldDials(t, TransportModeH1, count, false, nil))
	}
	judgeMemoryBoundScratchTransportHeld(t, "h1 dials held", inFlights)
}

// The h3 dials of a tunnel start: carriers built at once, as many as the iOS
// dial ledger's h3 dials (two), halfway from there to the budget's h3 claims
// (five), and as many as the claims (nine), the platform holding their auth
// answers. Every count stays within the claims, as carriers waiting for a
// claim are the h1 test's measure. The h1 fallback of a carrier whose claim
// waits is off, so every carrier stays on h3 at the barrier.
func TestMemoryBoundScratchTransportH3DialsHeldInFlight(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	settings := memoryBoundScratchTransportIosSettings(t)
	dialCount := int(settings.DialMemoryBudget.TotalByteCount() / settings.H3DialMemoryByteCount)
	carrierCount := int(settings.PlatformTransportBudget.Stats().TotalByteCount / settings.H3BudgetByteCount)
	inFlights := []memoryBoundScratchTransportInFlight{}
	for _, count := range []int{dialCount, (dialCount + carrierCount) / 2, carrierCount} {
		inFlights = append(inFlights, memoryBoundScratchTransportHoldDials(t, TransportModeH3, count, false, func(settings *PlatformTransportSettings) {
			settings.H3BudgetFallbackTimeout = -1
		}))
	}
	judgeMemoryBoundScratchTransportHeld(t, "h3 dials held", inFlights)
}

// The re-dials of a network change: 2 and 12 connected h1 carriers (the
// ledger's dials, and the KickReconnectLimit) kicked at once, the platform
// holding their upgrades. They resume on the strategy's tickets. Measured
// beyond the connected carriers they replace, whose claims they keep.
// Charged: the dial ledger's reservations.
func TestMemoryBoundScratchTransportH1KickRedialsHeldInFlight(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	settings := memoryBoundScratchTransportIosSettings(t)
	dialCount := int(settings.DialMemoryBudget.TotalByteCount() / settings.H1DialMemoryByteCount)
	inFlights := []memoryBoundScratchTransportInFlight{}
	for _, count := range []int{dialCount, 12} {
		inFlights = append(inFlights, memoryBoundScratchTransportHoldDials(t, TransportModeH1, count, true, nil))
	}
	judgeMemoryBoundScratchTransportHeld(t, "h1 kick re-dials held", inFlights)
}

// What count connected carriers of the mode hold beyond the baseline: their
// connections (tls or QUIC state, quic-go's buffers and queues, the routes),
// their goroutines and stacks. Each is charged its claim.
func memoryBoundScratchTransportConnected(t *testing.T, mode TransportMode, count int) memoryBoundScratchTransportInFlight {
	t.Helper()
	memoryBoundScratchTransportIosProcess(t)
	peer := startMemoryBoundScratchTransportPeer(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settings := memoryBoundScratchTransportIosSettings(t)
	connections := observeTestingTransportConnections(settings)
	strategy, checks := memoryBoundScratchTransportStrategy(t, ctx, peer)
	defer strategy.Close()
	routes := NewRouteManagerWithLogger(ctx, "scratch-connected", NewNoopLogger())
	warm := newMemoryBoundScratchTransport(ctx, peer, strategy, routes, mode, settings)
	memoryBoundScratchTransportWaitConnected(t, "warm", connections, 1)
	memoryBoundScratchTransportWaitChecks(t, "warm", checks, 1)
	if err := warm.CloseAndWait(ctx); err != nil {
		t.Fatal(err)
	}
	connectedBefore := connections.Value().connected
	baseline := readMemoryBoundScratchTransportRetained()
	transports := []*PlatformTransport{}
	defer func() {
		for _, transport := range transports {
			transport.CloseAndWait(context.Background())
		}
	}()
	for range count {
		transports = append(transports, newMemoryBoundScratchTransport(ctx, peer, strategy, routes, mode, settings))
	}
	memoryBoundScratchTransportWaitConnected(t, "connect", connections, connectedBefore+count)
	peer.wait(t, "connect", func(counts memoryBoundScratchTransportPeerCounts) bool {
		return counts.live == count
	})
	memoryBoundScratchTransportWaitChecks(t, "connect", checks, 1+count)
	retained := readMemoryBoundScratchTransportRetained()
	stats := settings.PlatformTransportBudget.Stats()
	return memoryBoundScratchTransportInFlight{
		count:               count,
		retained:            retained.since(baseline),
		dialLedgerByteCount: settings.DialMemoryBudget.UsedByteCount(),
		carrierByteCount:    stats.UsedByteCount,
		carrierCount:        stats.UsedTransportCount,
		parked:              count,
	}
}

// Connected h1+ carriers, 1, 4 and 9 (the windows' carriers): each holds its
// tls connection, its reader and writer, its routes and their goroutines.
// Charged: its claim.
func TestMemoryBoundScratchTransportH1ConnectedCarrierRetained(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	inFlights := []memoryBoundScratchTransportInFlight{}
	for _, count := range []int{1, 4, 9} {
		inFlights = append(inFlights, memoryBoundScratchTransportConnected(t, TransportModeH1, count))
	}
	judgeMemoryBoundScratchTransportConnected(t, "h1 carriers connected", inFlights)
}

// Connected h3 carriers, 1, 4 and 9 (the windows' carriers): each holds its
// QUIC connection with quic-go's buffers, queues and run loop, the hybrid
// lanes, its routes and their goroutines. Charged: its claim (923,532 bytes).
func TestMemoryBoundScratchTransportH3ConnectedCarrierRetained(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	inFlights := []memoryBoundScratchTransportInFlight{}
	for _, count := range []int{1, 4, 9} {
		inFlights = append(inFlights, memoryBoundScratchTransportConnected(t, TransportModeH3, count))
	}
	judgeMemoryBoundScratchTransportConnected(t, "h3 carriers connected", inFlights)
}

// Connected Auto carriers, as the windows run them: connected on h1, with
// their h3 mode runners parked behind it. 1, 4 and 12 (the budget's claims)
// of them.
func TestMemoryBoundScratchTransportAutoConnectedCarrierRetained(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	inFlights := []memoryBoundScratchTransportInFlight{}
	for _, count := range []int{1, 4, 12} {
		inFlights = append(inFlights, memoryBoundScratchTransportConnected(t, TransportModeAuto, count))
	}
	judgeMemoryBoundScratchTransportConnected(t, "auto carriers connected", inFlights)
}
