package connect

// transport_send_room.go -- packets of a client's carriers that the system had
// no room for, as evidence that an unanswered send says nothing about its
// provider.
//
// macOS and iOS refuse a UDP write while the output queue of the interface is
// full (datagramWriteFoundNoRoom). quic-go takes the packet as lost and keeps
// the connection, up to its limit on a queue that stays full (sendNoRoomLimit).
// Before, the connection ended at the first refusal, and that also restarted
// the clocks that judge a provider: a client without a carrier is not judged,
// and one whose carrier came back is judged from then (CarrierUpSince). A
// connection that goes on moves none of them, while its sends, and so the
// provider's answers, are lost on the device. So each platform connection notes
// the last packet it was refused (carrierSendRoom), and the short clocks count
// from no earlier than the last moment the client's carriers had no room
// (RouteManager.carriersRefusedAt):
//
//   - the short bounds of the exit timers (Client.exitTimerDeadline);
//   - the short connect limit (multiClientChannel.connectComparativeTimeout);
//   - the time a window candidate's provider had to answer (candidateLinkLate).
//
// The full bounds do not move, so a provider that is gone leaves within them
// however often the system refuses a packet.
//
// A refusal counts only if every registered carrier has been refused, and then
// from the oldest of their last refusals. An h1 connection over tcp is never
// refused: while one is registered beside an h3 connection, as for 30 to 60 s
// after h3 connects (InactiveDrainTimeout), nothing moves, since the end of the
// h3 connection alone restarted no clock either. A peer-to-peer lane keeps no
// send room and counts as one that has room. A client with such a lane has only
// quic-go's limit: it ends the connection in time for an exit last heard up to
// 7 s before the first refusal, and an older one leaves at its short bound.

import (
	"context"
	"slices"
	"sync/atomic"
	"time"
)

// What one platform connection, and the dial that makes it, know about packets
// the system had no room for. The dial's context carries it to every QUIC
// connection of the dial, the platform's own or the one to an extender, which
// report to it (carrierSendRoomHook), and the connection registers it with its
// transports (TransferCarrierProperties.sendRoom). Safe for concurrent use.
type carrierSendRoom struct {
	routeManager *RouteManager
	// when the last packet was refused, a monotonicTime, zero for none. A
	// queue that stays full refuses packet after packet: a stamp must not
	// allocate, and the short clocks only count from it, awake time alone.
	refusedTime atomic.Int64
}

func newCarrierSendRoom(routeManager *RouteManager) *carrierSendRoom {
	return &carrierSendRoom{
		routeManager: routeManager,
	}
}

// Notes a refused packet. Runs on the goroutine that writes the connection's
// packets: it takes no lock.
func (self *carrierSendRoom) noteRefused() {
	self.noteRefusedAt(time.Now())
}

func (self *carrierSendRoom) noteRefusedAt(now time.Time) {
	self.refusedTime.Store(int64(monotonicTimeOf(now)))
	self.routeManager.noteCarrierRefusedAt(now)
}

type carrierSendRoomContextKey struct{}

func withCarrierSendRoom(ctx context.Context, sendRoom *carrierSendRoom) context.Context {
	return context.WithValue(ctx, carrierSendRoomContextKey{}, sendRoom)
}

// The quic.Config.SendNoRoomHook of a connection dialed with ctx, nil when the
// dial is not a platform carrier's.
func carrierSendRoomHook(ctx context.Context) func() {
	if sendRoom, _ := ctx.Value(carrierSendRoomContextKey{}).(*carrierSendRoom); sendRoom != nil {
		return sendRoom.noteRefused
	}
	return nil
}

// As carrierSendRoomHook, for a connection that lives on after the platform
// connection it carries has closed: the one to an extender
// (extenderCarrierFinishTimeout). release, called at that close, ends the reports
// and lets go of the send room, which reaches the client's route manager.
func releasableCarrierSendRoomHook(ctx context.Context) (hook func(), release func()) {
	sendRoom, _ := ctx.Value(carrierSendRoomContextKey{}).(*carrierSendRoom)
	if sendRoom == nil {
		return nil, func() {}
	}
	held := &atomic.Pointer[carrierSendRoom]{}
	held.Store(sendRoom)
	hook = func() {
		if sendRoom := held.Load(); sendRoom != nil {
			sendRoom.noteRefused()
		}
	}
	release = func() {
		held.Store(nil)
	}
	return hook, release
}

// Moves carriersRefusedAt on, if every registered carrier has been refused.
// Lock-free, and safe on a nil route manager.
func (self *RouteManager) noteCarrierRefusedAt(now time.Time) {
	if self == nil {
		return
	}
	sendRooms := self.carrierSendRooms.Load()
	if sendRooms == nil {
		return
	}
	refusedTime := int64(monotonicTimeOf(now))
	for _, sendRoom := range *sendRooms {
		sendRoomRefusedTime := sendRoom.refusedTime.Load()
		if sendRoomRefusedTime == 0 {
			// a carrier that has not been refused moves nothing
			return
		}
		refusedTime = min(refusedTime, sendRoomRefusedTime)
	}
	for {
		// a time before the process's epoch, a test clock's, is below zero
		lastTime := self.carriersRefusedTime.Load()
		if lastTime != 0 && refusedTime <= lastTime || self.carriersRefusedTime.CompareAndSwap(lastTime, refusedTime) {
			return
		}
	}
}

// The last moment this client's carriers had no room for a packet: the oldest of
// their last refusals. Zero if there was none. A carrier that joins later does
// not take it back. Lock-free, and safe on a nil route manager.
func (self *RouteManager) carriersRefusedAt() time.Time {
	if self == nil {
		return time.Time{}
	}
	return monotonicTime(self.carriersRefusedTime.Load()).time()
}

// The send rooms of the registered carriers, nil if there is none or one of them
// keeps none. Must be called with `mutex`.
func (self *RouteManager) carrierSendRoomsWithLock() *[]*carrierSendRoom {
	sendRooms := []*carrierSendRoom{}
	for _, matchState := range []*MatchState{self.writerMatchState, self.readerMatchState} {
		for transport := range matchState.transportRoutes {
			sendRoom := matchState.transportProperties[transport].sendRoom
			if sendRoom == nil {
				return nil
			}
			if !slices.Contains(sendRooms, sendRoom) {
				sendRooms = append(sendRooms, sendRoom)
			}
		}
	}
	if len(sendRooms) == 0 {
		return nil
	}
	return &sendRooms
}
