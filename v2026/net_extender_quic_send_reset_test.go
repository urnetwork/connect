package connect

import (
	"context"
	"errors"
	"testing"

	quic "github.com/urnetwork/quic-go/v2026"
)

type flightResetTestStream struct {
	flightTestStream
	id quic.StreamID
}

func (s *flightResetTestStream) StreamID() quic.StreamID { return s.id }

func flightStop(flight *quicSendFlight, stream quic.StreamID) {
	flight.received(&quic.SendFlightPacket{
		Frames: []quic.SendFlightFrame{{Type: quic.SendFlightStopSendingFrame, StreamID: stream}},
	})
}

func flightReset(flight *quicSendFlight, packet int64, stream quic.StreamID, extra ...quic.SendFlightFrame) {
	flight.sent(&quic.SendFlightPacket{
		PacketNumber: packet,
		Frames:       append([]quic.SendFlightFrame{{Type: quic.SendFlightResetStreamFrame, StreamID: stream}}, extra...),
	})
}

func assertFlightFinished(t *testing.T, flight *quicSendFlight, stream quic.StreamID, want bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := flight.waitFinished(ctx, stream)
	if want && err != nil || !want && !errors.Is(err, context.Canceled) {
		t.Fatalf("stream %d finished=%v: %v, ownership=%+v", stream, want, err, flight.snapshot())
	}
}

func TestQuicSendFlightResetRetainsPacketRootsUntilAckOrLoss(t *testing.T) {
	for _, release := range []string{"ack", "loss"} {
		t.Run(release, func(t *testing.T) {
			flight := newQuicSendFlight()
			flight.newWriter(&flightResetTestStream{flightTestStream: flightTestStream{ctx: t.Context()}, id: 0})
			flight.newWriter(&flightResetTestStream{flightTestStream: flightTestStream{ctx: t.Context()}, id: 4})
			flightSent(flight, 10, flightStream(0, 0, 10, false))
			flightSent(flight, 11, flightStream(0, 10, 20, false))
			flightSent(flight, 12, flightStream(4, 0, 30, true))
			flight.lost(11)
			flightStop(flight, 0)
			if got := flight.snapshot(); got.Frames != 2 || got.Bytes != 40 || got.Failed {
				t.Fatalf("STOP must release only the queued, abandoned root: %+v", got)
			}
			flightReset(flight, 13, 0)
			flightAck(flight, 13, 13)
			assertFlightFinished(t, flight, 0, false)
			if got := flight.snapshot(); got.Frames != 2 || got.Bytes != 40 {
				t.Fatalf("RESET ACK released packet-owned STREAM roots: %+v", got)
			}
			if release == "ack" {
				flightAck(flight, 10, 10)
			} else {
				flight.lost(10)
			}
			flightAck(flight, 11, 11) // a stale ACK owns no queued or sibling root
			if got := flight.snapshot(); got.Frames != 1 || got.Bytes != 30 {
				t.Fatalf("abandoned packet retirement changed a sibling owner: %+v", got)
			}
			flightAck(flight, 12, 12)
			assertFlightFinished(t, flight, 0, true)
		})
	}
}

func TestQuicSendFlightResetLossRetransmissionAndLateAck(t *testing.T) {
	for _, loss := range []string{"explicit", "silent-pto"} {
		t.Run(loss, func(t *testing.T) {
			flight := newQuicSendFlight()
			flight.newWriter(&flightResetTestStream{flightTestStream: flightTestStream{ctx: t.Context()}, id: 0})
			flight.newWriter(&flightResetTestStream{flightTestStream: flightTestStream{ctx: t.Context()}, id: 4})
			flightStop(flight, 0)
			flightReset(flight, 20, 0, flightStream(4, 0, 30, true))
			if loss == "explicit" {
				flight.lost(20)
			}
			flightReset(flight, 21, 0)
			flightAck(flight, 20, 20)
			assertFlightFinished(t, flight, 0, false)
			if got := flight.snapshot(); got.Frames != 1 || got.Bytes != 30 {
				t.Fatalf("late RESET packet ACK released its retransmission sibling: %+v", got)
			}
			flightSent(flight, 22, flightStream(4, 0, 30, true))
			flightAck(flight, 22, 22)
			assertFlightFinished(t, flight, 0, false) // the current reset is still unacknowledged
			flightAck(flight, 21, 21)
			assertFlightFinished(t, flight, 0, true)
		})
	}
}

func TestQuicSendFlightResetReusesWriterSlots(t *testing.T) {
	flight := newQuicSendFlight()
	for generation := range 1024 {
		stream := quic.StreamID(generation * 4)
		packet := int64(generation * 2)
		writer := flight.newWriter(&flightResetTestStream{flightTestStream: flightTestStream{ctx: t.Context()}, id: stream})
		flightSent(flight, packet, flightStream(stream, 0, 1, false))
		flightStop(flight, stream)
		flightReset(flight, packet+1, stream)
		if packet > 0 {
			flightAck(flight, packet-2, packet-1)
		}
		assertFlightFinished(t, flight, stream, false)
		flightAck(flight, packet, packet+1)
		assertFlightFinished(t, flight, stream, true)
		flight.retireWriter(writer)
		if got := flight.snapshot(); got.Frames != 0 || got.PendingFrames != 0 || got.Failed || got.Closed {
			t.Fatalf("reset generation %d leaked fixed ownership: %+v", generation, got)
		}
	}
}

func TestQuicSendFlightResetKeepsPendingReservationsStreamLocal(t *testing.T) {
	flight := newQuicSendFlight()
	first := flight.newWriter(&flightResetTestStream{flightTestStream: flightTestStream{ctx: t.Context()}, id: 0})
	second := flight.newWriter(&flightResetTestStream{flightTestStream: flightTestStream{ctx: t.Context()}, id: 4})
	// Two native WriteWithLimit reservations, not yet packetized.
	first.pending, second.pending, flight.pending = 1, 1, 2
	flightStop(flight, 0)
	if first.pending != 0 || second.pending != 1 || flight.pending != 1 {
		t.Fatal("STOP refunded another stream's pending reservation")
	}
	flightSent(flight, 1, flightStream(4, 0, 1, true))
	flightAck(flight, 1, 1)
	assertFlightFinished(t, flight, 0, false) // another stream's FIN is not ours
	flightReset(flight, 2, 0)
	flightAck(flight, 2, 2)
	assertFlightFinished(t, flight, 0, true)
}

func TestQuicSendFlightLateStopAfterFinAckNeedsNoReset(t *testing.T) {
	flight := newQuicSendFlight()
	flight.newWriter(&flightResetTestStream{flightTestStream: flightTestStream{ctx: t.Context()}, id: 0})
	flightSent(flight, 1, flightStream(0, 0, 1, true))
	flightAck(flight, 1, 1)
	assertFlightFinished(t, flight, 0, true)
	flightStop(flight, 0) // quic-go already deleted the completed send stream
	assertFlightFinished(t, flight, 0, true)
}
