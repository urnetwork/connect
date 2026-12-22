package connect

// What a closed owner leaves in the runtime's timer heap reaches nothing of it.
// The runtime can keep a stopped timer for the whole of the time it was armed
// for (releasableTimer), so each test holds the closed owner's timer itself,
// and the owner must go nevertheless. Root cause: each timer's function had
// the owner, as its receiver or in its closure.

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"weak"
)

// Whether the owner is collected while its timer is held. The workers of a
// closed owner can take a moment to return, so it asks for up to 10 s.
func collectedBesideTimer[T any](owner weak.Pointer[T], held *time.Timer) bool {
	defer runtime.KeepAlive(held)
	for endTime := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		runtime.GC()
		if owner.Value() == nil {
			return true
		}
		if endTime.Before(time.Now()) {
			return false
		}
	}
}

// A closed client's stream authorization timer, armed for the end of a lease,
// holds neither its stream manager nor the client.
func TestClosedClientGoesBesideItsStreamAuthorizationTimer(t *testing.T) {
	client, expiryTimer := func() (weak.Pointer[Client], *time.Timer) {
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.ControlPingTimeout = 0
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		state := client.streamManager.authorization
		func() {
			state.Lock()
			defer state.Unlock()
			startTime := time.Now()
			state.clockLocal, state.clockServer = startTime, startTime.UnixMilli()
		}()
		if _, admitted := authorizeStreamAuthorizationExpiryTestLease(t, client.streamManager, MaxStreamAuthorizationLease); !admitted {
			t.Fatal("the lease was not admitted")
		}
		if err := client.CloseAndWait(context.Background()); err != nil {
			t.Fatal(err)
		}
		return weak.Make(client), state.expiryTimer.timer
	}()
	if !collectedBesideTimer(client, expiryTimer) {
		t.Fatal("CLOSED_CLIENT_HELD: the timer for the end of a stream's lease keeps the closed client live")
	}
}

// The age-out timer of an identity that was parked when its generator closed
// does not hold the generator.
func TestClosedGeneratorGoesBesideItsParkedIdentityTimer(t *testing.T) {
	// the process-wide message pool worker must not start inside the bubble
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		generator, ageOutTimer := func() (weak.Pointer[ApiMultiClientGenerator], *time.Timer) {
			fixture := newDiscoveryIdentityReuseFixture(t, t.Context(), nil)
			fixture.failDiscoveryArgsAttempt(t, false)
			parked := fixture.generator.identityState.discoveryParked
			if len(parked) != 1 {
				t.Fatalf("the generator parked %d identities, want 1", len(parked))
			}
			ageOutTimer := parked[0].ageOut.timer
			if err := fixture.generator.CloseAndWait(t.Context()); err != nil {
				t.Fatal(err)
			}
			return weak.Make(fixture.generator), ageOutTimer
		}()
		if !collectedBesideTimer(generator, ageOutTimer) {
			t.Fatal("CLOSED_GENERATOR_HELD: a parked identity's timer keeps the closed generator live")
		}
	})
}

// The timer of a socket's room limit, set as a datagram found no room, does not
// hold the carrier that closed since.
func TestClosedCarrierGoesBesideItsDatagramRoomTimer(t *testing.T) {
	carrier, roomTimer := func() (weak.Pointer[datagramRoomTestSocket], *time.Timer) {
		carrier := &datagramRoomTestSocket{full: true}
		carrier.room = NewDatagramRoomLimit(carrier.write, func(error) { carrier.setFull(false) })
		carrier.send(t, "refused")
		roomTimer := carrier.room.refusal.timer.timer
		carrier.room.Close()
		return weak.Make(carrier), roomTimer
	}()
	if !collectedBesideTimer(carrier, roomTimer) {
		t.Fatal("CLOSED_CARRIER_HELD: the timer of its datagram room keeps the closed carrier live")
	}
}

// The watchdog of a peer connection's teardown does not hold the peer.
func TestClosedPeerConnGoesBesideItsTeardownWatchdog(t *testing.T) {
	peer, watchdogTimer := func() (weak.Pointer[peerConn], *time.Timer) {
		peer := &peerConn{log: NewNoopLogger(), key: peerConnKey{PeerId: NewId(), StreamId: NewId()}}
		var stage atomic.Int32
		watchdog := peer.startSlowTeardownWatchdog(&stage)
		watchdog.StopAndWait()
		return weak.Make(peer), watchdog.timer
	}()
	if !collectedBesideTimer(peer, watchdogTimer) {
		t.Fatal("CLOSED_PEER_HELD: the teardown's watchdog keeps the closed peer live")
	}
}
