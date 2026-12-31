package connect

// A platform h3 carrier with retained byte accounting (targets through
// 32 MiB: the phones, iOS 32/32 included) runs a send flight for its
// connection's whole life (installQuicSendFlightWithLimits), which releases
// the STREAM and DATAGRAM roots it retains by the acknowledgements, losses
// and probe timeouts it hears. It heard them from the connection's qlog
// events, which quic-go builds for every packet of a traced connection, about
// 3.2 KiB a stream message round trip on the iOS window carrier, and its
// trace kept the default packet stats recording the whole connection too.
// It hears them from quic-go's send flight hook now, which builds no event,
// so the carrier's connection is traced for its handshake only, as on every
// other platform (H3QuicPacketStats.HandshakeOnly).

import (
	"runtime"
	"strings"
	"testing"
)

// The bytes and objects the process has allocated whose stack passes the send
// flight hook, quic-go's or the flight's, by the memory profile as of its last
// collection.
func h3SendFlightHookAllocated(t *testing.T) (byteCount int64, objectCount int64) {
	t.Helper()
	runtime.GC()
	runtime.GC()
	n, _ := runtime.MemProfile(nil, true)
	records := make([]runtime.MemProfileRecord, n+1024)
	n, ok := runtime.MemProfile(records, true)
	if !ok {
		t.Fatalf("the memory profile outgrew %d records", len(records))
	}
	for _, record := range records[:n] {
		frames := runtime.CallersFrames(record.Stack())
		for {
			frame, more := frames.Next()
			if strings.HasPrefix(frame.Function, "github.com/urnetwork/quic-go/v2026.(*Conn).sendFlight") ||
				strings.Contains(frame.Function, "connect.(*quicSendFlightHook)") {
				byteCount += record.AllocBytes
				objectCount += record.AllocObjects
				break
			}
			if !more {
				break
			}
		}
	}
	return
}

// Measures the message round trips of a live iOS 32/32 window carrier
// (memoryBoundScratchTransportIosSettings, which has retained byte
// accounting) on the lane of the reliability, as
// measureH3QlogMessageAllocation measures them, with what of them the send
// flight hook allocated. Call in a fresh process.
func measureH3IosCarrierMessageAllocation(t *testing.T, payloadByteCount int, reliability CarrierReliability) (h3QlogMessageAllocation, int64, int64) {
	t.Helper()
	memoryBoundScratchTransportIosProcess(t)
	settings := memoryBoundScratchTransportIosSettings(t)
	var hookBeforeBytes, hookBeforeObjects, hookAfterBytes, hookAfterObjects int64
	measure := measureH3QlogMessageAllocationWithWindow(t, settings, payloadByteCount, reliability, func() {
		hookBeforeBytes, hookBeforeObjects = h3SendFlightHookAllocated(t)
	}, func() {
		hookAfterBytes, hookAfterObjects = h3SendFlightHookAllocated(t)
	})
	return measure, hookAfterBytes - hookBeforeBytes, hookAfterObjects - hookBeforeObjects
}

// A message each way on the iOS window carrier's stream lane: quic-go builds
// no qlog event for it, the send flight hook allocates nothing a message, and
// the default collector counts none of its packets.
func TestH3StreamMessageRoundTripAllocatesNoQlogEventsOnTheIosCarrier(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	measure, hookByteCount, hookObjectCount := measureH3IosCarrierMessageAllocation(t, 4096, CarrierReliabilityReliable)
	t.Logf("iOS 32/32 h3 stream message round trip: %.0f B and %.1f objects, %.0f B and %.1f objects of them qlog's; the hook %d B and %d objects over %d round trips; %d packets sent and %d received counted",
		measure.byteCount, measure.objectCount, measure.qlogByteCount, measure.qlogObjectCount, hookByteCount, hookObjectCount, h3QlogMessageCount, measure.sentPacketCount, measure.receivedPacketCount)
	assertH3QlogHandshakeRecorded(t, measure)
	if measure.qlogByteCount != 0 || measure.qlogObjectCount != 0 {
		t.Errorf("a stream message round trip on the iOS carrier allocates %.0f B (%.1f objects) of qlog events, want none", measure.qlogByteCount, measure.qlogObjectCount)
	}
	// the connection's scratch for the hook's calls may grow once more, to a
	// larger packet than any before; nothing is allocated a message
	if h3QlogMessageCount < hookByteCount {
		t.Errorf("the send flight hook allocated %d B (%d objects) over %d stream round trips, more than a byte a message", hookByteCount, hookObjectCount, h3QlogMessageCount)
	}
	if measure.sentPacketCount != 0 || measure.receivedPacketCount != 0 {
		t.Errorf("the default collector counted %d sent and %d received packets of the iOS carrier's established connection, want none", measure.sentPacketCount, measure.receivedPacketCount)
	}
}

// A message each way on the iOS window carrier's DATAGRAM lane: no qlog
// event and no hook allocation, as on the stream lane.
func TestH3DatagramMessageRoundTripAllocatesNoQlogEventsOnTheIosCarrier(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	measure, hookByteCount, hookObjectCount := measureH3IosCarrierMessageAllocation(t, 500, CarrierReliabilityUnreliable)
	t.Logf("iOS 32/32 h3 DATAGRAM message round trip: %.0f B and %.1f objects, %.0f B and %.1f objects of them qlog's; the hook %d B and %d objects over %d round trips; %d packets sent and %d received counted",
		measure.byteCount, measure.objectCount, measure.qlogByteCount, measure.qlogObjectCount, hookByteCount, hookObjectCount, h3QlogMessageCount, measure.sentPacketCount, measure.receivedPacketCount)
	assertH3QlogHandshakeRecorded(t, measure)
	if measure.qlogByteCount != 0 || measure.qlogObjectCount != 0 {
		t.Errorf("a DATAGRAM message round trip on the iOS carrier allocates %.0f B (%.1f objects) of qlog events, want none", measure.qlogByteCount, measure.qlogObjectCount)
	}
	// the connection's scratch for the hook's calls may grow once more, to a
	// larger packet than any before; nothing is allocated a message
	if h3QlogMessageCount < hookByteCount {
		t.Errorf("the send flight hook allocated %d B (%d objects) over %d DATAGRAM round trips, more than a byte a message", hookByteCount, hookObjectCount, h3QlogMessageCount)
	}
	if measure.sentPacketCount != 0 || measure.receivedPacketCount != 0 {
		t.Errorf("the default collector counted %d sent and %d received packets of the iOS carrier's established connection, want none", measure.sentPacketCount, measure.receivedPacketCount)
	}
}
