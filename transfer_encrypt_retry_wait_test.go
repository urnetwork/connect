// After an outage two peers reach each other within seconds, on the default times and a virtual clock: no wait of a
// minute that an unanswered attempt started outlives the sign that ends it.
package connect

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// What a device may take to reach a peer once both are back.
const retryWaitReachBound = 5 * time.Second

// A pair on the default TLS times, whose side 1 is out of reach from the start. The answered ClientHello is the last one
// that side 0 wrote for its first attempt: the exchange still holds it when side 1 comes back.
func newAwayWirePair(t *testing.T) (*tlsWirePair, *[]byte) {
	defaults := DefaultClientSettings().EncryptionSettings
	pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
		settings.EncryptionSettings.TlsTimeout = defaults.TlsTimeout
		settings.EncryptionSettings.IdentityProofResendInterval = defaults.IdentityProofResendInterval
	})
	held := new([]byte)
	pair.setWirePolicy(func(side int, wire []byte) bool {
		hello := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake)
		if side == 0 && hello != nil && isClientHelloRecord(hello.Payload) {
			*held = slices.Clone(wire)
		}
		return false
	})
	return pair, held
}

func (self *tlsWirePair) awaitWithin(what string, bound time.Duration, ready func() bool) {
	self.t.Helper()
	start := time.Now()
	self.await(what, ready)
	if took := time.Since(start); bound < took {
		self.t.Fatalf("%s took %s, at most %s", what, took, bound)
	}
}

// Takes side's carriers from it, as a loss of its line does, until the returned function gives them back.
func (self *tlsWirePair) dropCarrier(side int) func() {
	routeManager := self.clients[side].RouteManager()
	carriers := map[Transport][]Route{}
	for _, state := range []*MatchState{routeManager.writerMatchState, routeManager.readerMatchState} {
		maps.Copy(carriers, state.transportRoutes)
	}
	for transport := range carriers {
		routeManager.RemoveTransport(transport)
	}
	return func() {
		for transport, routes := range carriers {
			routeManager.UpdateTransport(transport, routes)
		}
	}
}

// Side 0 gave its attempt up while side 1 was away. Side 1 comes back, answers the ClientHello that waited for it, and that
// answer starts the next attempt at once.
func TestLateAnswerOfAReturnedPeerStartsTheNextAttempt(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair, held := newAwayWirePair(t)
		defer pair.close()
		pair.send("after the outage")
		time.Sleep(DefaultClientSettings().EncryptionSettings.TlsTimeout + 10*time.Second)
		synctest.Wait()
		pair.setWirePolicy(nil)
		if *held == nil {
			t.Fatal("side 0 wrote no ClientHello")
		}
		pair.in[1] <- MessagePoolCopy(*held)
		pair.awaitWithin("the message to the returned peer", retryWaitReachBound, func() bool {
			return slices.Equal(pair.deliveries(1), []string{"after the outage"})
		})
	})
}

// As above, but side 0 has nothing to send any more. Its next attempt still takes the place of the one that side 1 answered
// too late, which would otherwise stay open there for TlsTimeout and end as a failure.
func TestLateAnswerLeavesNoHandshakeOpen(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair, held := newAwayWirePair(t)
		defer pair.close()
		frame := requiredGateFrame(t, "given up")
		if ok, _ := pair.clients[0].SendWithTimeoutDetailed(frame, pair.ids[1], func(error) {}, 10*time.Second); ok {
			t.Fatal("a message to a peer that is away was taken")
		}
		MessagePoolReturn(frame.MessageBytes)
		time.Sleep(DefaultClientSettings().EncryptionSettings.TlsTimeout)
		synctest.Wait()
		pair.setWirePolicy(nil)
		pair.in[1] <- MessagePoolCopy(*held)
		pair.awaitWithin("the session of the returned peer", retryWaitReachBound, func() bool {
			session := pair.clients[1].EncryptionSessionManager().Lookup(pair.ids[0], sequenceTlsRoleServer, false)
			if session == nil {
				return false
			}
			session.stateLock.Lock()
			defer session.stateLock.Unlock()
			return session.establishedEpoch != nil && session.establishedEpoch == session.epoch
		})
	})
}

// As above, but nothing waited for side 1, and a word of it had ended a wait before it went away once more. It speaks first,
// and its own verified session ends side 0's wait.
func TestSessionOfAReturnedPeerStartsTheNextAttempt(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair, _ := newAwayWirePair(t)
		defer pair.close()
		pair.send("after the outage")
		time.Sleep(DefaultClientSettings().EncryptionSettings.TlsTimeout + 10*time.Second)
		synctest.Wait()
		pair.setWirePolicy(nil)
		session := pair.clients[0].EncryptionSessionManager().Lookup(pair.ids[1], sequenceTlsRoleClient, false)
		session.stateLock.Lock()
		session.wordEndedRetryWait = true
		session.stateLock.Unlock()
		frame := requiredGateFrame(t, "I am back")
		go func() {
			if ok, err := pair.clients[1].SendWithTimeoutDetailed(frame, pair.ids[0], func(error) {}, -1); !ok || err != nil {
				MessagePoolReturn(frame.MessageBytes)
				t.Errorf("the returned peer's send was refused: %v", err)
			}
		}()
		pair.awaitWithin("the messages both ways", retryWaitReachBound, func() bool {
			return slices.Equal(pair.deliveries(0), []string{"I am back"}) &&
				slices.Equal(pair.deliveries(1), []string{"after the outage"})
		})
	})
}

// Side 0 itself was away: its carrier comes up after its attempt had begun, which starts the next one while a message waits.
func TestReturnedCarrierStartsTheNextAttempt(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair, _ := newAwayWirePair(t)
		defer pair.close()
		routeManager := pair.clients[0].RouteManager()
		carrierBack := pair.dropCarrier(0)
		if routeManager.HasActiveTransport() {
			t.Fatal("side 0 still has a carrier")
		}
		pair.send("after the outage")
		time.Sleep(DefaultClientSettings().EncryptionSettings.TlsTimeout + 10*time.Second)
		synctest.Wait()
		pair.setWirePolicy(nil)
		carrierBack()
		pair.awaitWithin("the message of the returned device", retryWaitReachBound, func() bool {
			return slices.Equal(pair.deliveries(1), []string{"after the outage"})
		})
	})
}

// A peer that stays away is still tried no sooner than TlsInitialRetryInterval after a failure. One that speaks and never
// answers a handshake, though it acknowledges the ClientHello and speaks on, is tried once more, and then keeps the whole wait
// as well.
func TestSilentPeerKeepsTheInitialRetryWait(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair, _ := newAwayWirePair(t)
		defer pair.close()
		settings := DefaultClientSettings().EncryptionSettings
		pair.send("to nobody")
		time.Sleep(settings.TlsTimeout + time.Second)
		synctest.Wait()
		manager := pair.clients[0].EncryptionSessionManager()
		session := manager.Lookup(pair.ids[1], sequenceTlsRoleClient, false)
		for _, speaks := range []bool{false, true, true} {
			failed := session.currentEpoch()
			if !isClosed(failed.handshakeDone) {
				t.Fatal("the attempt has not run out")
			}
			time.Sleep(settings.TlsInitialRetryInterval / 2)
			if speaks {
				manager.notePeerWord(pair.ids[1])
			}
			synctest.Wait()
			session.stateLock.Lock()
			spokeBefore := session.initialHandshakeFailureCount == 2
			session.stateLock.Unlock()
			if tried := session.currentEpoch() != failed; tried != (speaks && !spokeBefore) {
				t.Fatalf("speaks %t, a word had ended a wait %t: tried again %t", speaks, spokeBefore, tried)
			}
			if speaks {
				session.currentEpoch().helloAcknowledged.Store(true)
				time.Sleep(settings.TlsTimeout * 3 / 4)
				manager.notePeerWord(pair.ids[1])
				time.Sleep(settings.TlsTimeout/4 + time.Second)
				synctest.Wait()
			}
		}
	})
}

// The peer is away again each time that its word has started an attempt. Neither what it still says as the attempt begins nor
// a later copy of that makes it a peer that speaks and never answers, and its next word ends the wait as the first did.
func TestPeerThatIsAwayAgainEndsTheRetryWaitEachTime(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair, _ := newAwayWirePair(t)
		defer pair.close()
		tlsTimeout := DefaultClientSettings().EncryptionSettings.TlsTimeout
		pair.send("to a peer that comes and goes")
		time.Sleep(tlsTimeout + time.Second)
		synctest.Wait()
		manager := pair.clients[0].EncryptionSessionManager()
		session := manager.Lookup(pair.ids[1], sequenceTlsRoleClient, false)
		for outage := range 3 {
			failed := session.currentEpoch()
			if !isClosed(failed.handshakeDone) {
				t.Fatal("the attempt has not run out")
			}
			manager.notePeerWord(pair.ids[1])
			synctest.Wait()
			if session.currentEpoch() == failed {
				t.Fatalf("back from outage %d, the peer was not tried", outage+1)
			}
			manager.notePeerWord(pair.ids[1])
			time.Sleep(tlsTimeout * 3 / 4)
			if outage == 1 {
				manager.notePeerWord(pair.ids[1])
			}
			time.Sleep(tlsTimeout/4 + time.Second)
			synctest.Wait()
		}
	})
}

// The peer is back late in an attempt, acknowledges the ClientHello and is gone again before its answer is through. The
// acknowledgement arrives in a word of the peer, which the receive loop notes before it reads what that word acknowledges. It
// does not make the peer one that speaks and never answers: its next word starts an attempt.
func TestPeerWhoseReceiptWasItsLastWordEndsTheRetryWait(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair, _ := newAwayWirePair(t)
		defer pair.close()
		tlsTimeout := DefaultClientSettings().EncryptionSettings.TlsTimeout
		pair.send("to a peer that was back for a moment")
		time.Sleep(tlsTimeout + time.Second)
		synctest.Wait()
		manager := pair.clients[0].EncryptionSessionManager()
		session := manager.Lookup(pair.ids[1], sequenceTlsRoleClient, false)
		for visit := range 3 {
			failed := session.currentEpoch()
			if !isClosed(failed.handshakeDone) {
				t.Fatal("the attempt has not run out")
			}
			manager.notePeerWord(pair.ids[1])
			synctest.Wait()
			if session.currentEpoch() == failed {
				t.Fatalf("after visit %d, the peer was not tried", visit)
			}
			time.Sleep(tlsTimeout * 3 / 4)
			if visit == 1 {
				// a word before the acknowledgement says as little
				manager.notePeerWord(pair.ids[1])
				time.Sleep(tlsTimeout / 8)
			}
			manager.notePeerWord(pair.ids[1])
			session.currentEpoch().helloAcknowledged.Store(true)
			time.Sleep(tlsTimeout/4 + time.Second)
			synctest.Wait()
		}
	})
}

// The peer took the ClientHello and restarted before it answered. Its new process speaks first, and a session verifies it
// while the attempt is still open, which nobody answers any more. The next one does not wait for that one to run out.
func TestAttemptThatARestartedPeerTookIsFollowedAtOnce(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		defaults := DefaultClientSettings().EncryptionSettings
		pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.EncryptionSettings.TlsTimeout = defaults.TlsTimeout
			settings.EncryptionSettings.IdentityProofResendInterval = defaults.IdentityProofResendInterval
		})
		defer pair.close()
		taken := false
		pair.setWirePolicy(func(side int, wire []byte) bool {
			handshake := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake) != nil
			taken = taken || side == 0 && handshake
			return side == 0 || !handshake
		})
		pair.send("to the restarted peer")
		pair.await("the ClientHello", func() bool { return taken })
		// the peer has acknowledged it by then
		time.Sleep(time.Second)
		synctest.Wait()
		if err := pair.clients[1].CloseAndWait(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		pair.setWirePolicy(nil)
		pair.start(1)
		pair.requireReaches(1, "I am back")
		pair.awaitWithin("the message to the restarted peer", retryWaitReachBound, func() bool {
			return slices.Contains(pair.deliveries(1), "to the restarted peer")
		})
	})
}

// The peer asked for a session of its replies and ended before it had the answer. Its new process speaks, and never asks for that
// session again. The answer runs out on side 0, for which nothing has failed. A peer that does not come back is told as before.
func TestAnswerToAPeerThatRestartedIsNoFailure(t *testing.T) {
	for _, returns := range []bool{true, false} {
		t.Run(fmt.Sprintf("returns=%t", returns), func(t *testing.T) {
			ownedTestWireSynctest(t, func(t *testing.T) {
				defaults := DefaultClientSettings().EncryptionSettings
				pair := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
					settings.EncryptionSettings.TlsTimeout = defaults.TlsTimeout
					settings.EncryptionSettings.IdentityProofResendInterval = defaults.IdentityProofResendInterval
				})
				defer pair.close()
				failures := make(chan string, 16)
				defer pair.clients[0].EncryptionSessionManager().AddEncryptionEventCallback(func(event *EncryptionEvent) {
					if event.Type == EncryptionEventEstablishFailed {
						failures <- event.Reason
					}
				})()
				answered := false
				pair.setWirePolicy(func(side int, wire []byte) bool {
					handshake := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake)
					answered = answered || side == 0 && handshake != nil && isServerHelloRecord(handshake.Payload)
					return side == 1
				})
				pair.sendFrom(1, "a reply", CompanionContract())
				pair.await("the answer", func() bool { return answered })
				if err := pair.clients[1].CloseAndWait(t.Context()); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				pair.setWirePolicy(nil)
				want := []string{"tls handshake timeout after 1m0s"}
				if returns {
					pair.start(1)
					pair.requireReaches(1, "I am back")
					want = nil
				}
				time.Sleep(defaults.TlsTimeout + time.Second)
				synctest.Wait()
				reasons := []string(nil)
				for 0 < len(failures) {
					reasons = append(reasons, <-failures)
				}
				if !slices.Equal(reasons, want) {
					t.Fatalf("side 0 tells of failures %q, want %q", reasons, want)
				}
			})
		})
	}
}

// The peer answered the ClientHello and restarted before its identity proof was sent. Its new process speaks first. The message
// that waits for the attempt does not wait for all of TlsTimeout.
func TestAttemptThatARestartedPeerAnsweredIsFollowedAtOnce(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		defaults := DefaultClientSettings().EncryptionSettings
		pair := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.EncryptionSettings.TlsTimeout = defaults.TlsTimeout
			settings.EncryptionSettings.IdentityProofResendInterval = defaults.IdentityProofResendInterval
		})
		defer pair.close()
		proved := false
		pair.setWirePolicy(func(side int, wire []byte) bool {
			proof := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof) != nil
			proved = proved || side == 1 && proof
			return side == 0 || !proof
		})
		pair.send("to the restarted peer")
		pair.await("the proof", func() bool { return proved })
		if err := pair.clients[1].CloseAndWait(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		pair.setWirePolicy(nil)
		pair.start(1)
		pair.requireReaches(1, "I am back")
		pair.awaitWithin("the message to the restarted peer", retryWaitReachBound, func() bool {
			return slices.Contains(pair.deliveries(1), "to the restarted peer")
		})
	})
}

// The answer comes shortly before side 0 looks for it, and the peer's identity proof a while after that. The attempt is not given
// up in between: the proof has as long as the answer had.
func TestProofSoonAfterASlowAnswerKeepsTheAttempt(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		defaults := DefaultClientSettings().EncryptionSettings
		pair := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.EncryptionSettings.TlsTimeout = defaults.TlsTimeout
		})
		defer pair.close()
		delay := defaults.TlsTimeout/16 - time.Second
		pair.setWirePolicy(func(side int, wire []byte) bool {
			handshake := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake)
			proof := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof)
			if side == 0 || (handshake == nil || handshake.SessionRole != protocol.SequenceRole_SequenceRoleServer) &&
				(proof == nil || proof.SessionRole != protocol.SequenceRole_SequenceRoleServer) {
				return true
			}
			late := MessagePoolCopy(wire)
			go func() {
				select {
				case <-time.After(delay):
				case <-pair.ctx.Done():
				}
				forwardOwnedTestWire(pair.ctx, pair.in[0], late)
			}()
			return false
		})
		pair.send("to the slow peer")
		synctest.Wait()
		pair.requireReaches(1, "I am here")
		session := pair.clients[0].EncryptionSessionManager().Lookup(pair.ids[1], sequenceTlsRoleClient, false)
		attempt := session.currentEpoch()
		time.Sleep(3 * delay)
		synctest.Wait()
		if session.currentEpoch() != attempt || !slices.Contains(pair.deliveries(1), "to the slow peer") {
			t.Fatal("the attempt was given up while the peer's proof was on its way")
		}
	})
}

// A peer that another session verified and that is slow with its answer still gets the attempt for a while. Its answer comes
// before that is over, and side 0 does not begin another attempt.
func TestSlowAnswerOfAVerifiedPeerKeepsTheAttempt(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		defaults := DefaultClientSettings().EncryptionSettings
		pair := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.EncryptionSettings.TlsTimeout = defaults.TlsTimeout
			settings.EncryptionSettings.IdentityProofResendInterval = defaults.IdentityProofResendInterval
		})
		defer pair.close()
		attemptIds := map[string]bool{}
		answers := func(accept bool) func(side int, wire []byte) bool {
			return func(side int, wire []byte) bool {
				handshake := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake)
				if handshake == nil {
					return true
				}
				if side == 0 && isClientHelloRecord(handshake.Payload) {
					attemptIds[string(handshake.EpochId)] = true
				}
				return accept || side == 0 || !isServerHelloRecord(handshake.Payload)
			}
		}
		pair.setWirePolicy(answers(false))
		pair.send("to the slow peer")
		pair.requireReaches(1, "I am here")
		time.Sleep(defaults.TlsTimeout / 32)
		synctest.Wait()
		pair.setWirePolicy(answers(true))
		pair.awaitWithin("the message to the slow peer", retryWaitReachBound, func() bool {
			return slices.Contains(pair.deliveries(1), "to the slow peer")
		})
		if len(attemptIds) != 1 {
			t.Fatalf("side 0 began %d attempts, want the one", len(attemptIds))
		}
	})
}

// A peer takes ten seconds for each answer, and a session of its own verifies every three. Each attempt that was given up makes
// the next one wait longer, so one lasts until its answer. Where no answer ever comes, or no proof, that is told as a failure.
func TestPeerThatVerifiesAgainAndAgainIsNotGivenUpEachTime(t *testing.T) {
	for _, c := range []struct {
		answers bool
		proves  bool
		// of TlsTimeout, for all attempts up to the one that has all of it. The answer and the proof each have a wait
		halves time.Duration
	}{{answers: true, proves: true, halves: 5}, {answers: false, halves: 5}, {answers: true, proves: false, halves: 7}} {
		t.Run(fmt.Sprintf("answers=%t/proves=%t", c.answers, c.proves), func(t *testing.T) {
			ownedTestWireSynctest(t, func(t *testing.T) {
				defaults := DefaultClientSettings().EncryptionSettings
				pair := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
					settings.EncryptionSettings.TlsTimeout = defaults.TlsTimeout
					settings.EncryptionSettings.IdentityProofResendInterval = defaults.IdentityProofResendInterval
				})
				defer pair.close()
				var failureCount atomic.Int64
				defer pair.clients[0].EncryptionSessionManager().AddEncryptionEventCallback(func(event *EncryptionEvent) {
					if event.Type == EncryptionEventEstablishFailed {
						failureCount.Add(1)
					}
				})()
				pair.setWirePolicy(func(side int, wire []byte) bool {
					proof := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof)
					if side == 1 && !c.proves && proof != nil && proof.SessionRole == protocol.SequenceRole_SequenceRoleServer {
						return false
					}
					handshake := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake)
					if side == 0 || handshake == nil || !isServerHelloRecord(handshake.Payload) {
						return true
					}
					if c.answers {
						late := MessagePoolCopy(wire)
						go func() {
							select {
							case <-time.After(10 * time.Second):
							case <-pair.ctx.Done():
							}
							forwardOwnedTestWire(pair.ctx, pair.in[0], late)
						}()
					}
					return false
				})
				pair.send("to the slow peer")
				pair.requireReaches(1, "I am here")
				verifying := pair.clients[1].EncryptionSessionManager().Lookup(pair.ids[0], sequenceTlsRoleClient, false)
				reached := false
				for start := time.Now(); !reached && failureCount.Load() == 0 && time.Since(start) < c.halves*defaults.TlsTimeout/2; {
					verifying.restartHandshake()
					time.Sleep(3 * time.Second)
					synctest.Wait()
					reached = slices.Contains(pair.deliveries(1), "to the slow peer")
				}
				if failed := failureCount.Load() != 0; reached != c.proves || failed == c.proves {
					t.Fatalf("the message arrived: %t, a failure was told: %t", reached, failed)
				}
			})
		})
	}
}

// The peer verified in another session during an attempt, so whoever sends begins the next one as soon as that has failed. The
// failure is told all the same, also where the next attempt has begun by then.
func TestFailureThatTheNextAttemptFollowsAtOnceIsTold(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.EncryptionSettings.TlsTimeout = DefaultClientSettings().EncryptionSettings.TlsTimeout
		})
		defer pair.close()
		var failureCount atomic.Int64
		defer pair.clients[0].EncryptionSessionManager().AddEncryptionEventCallback(func(event *EncryptionEvent) {
			if event.Type == EncryptionEventEstablishFailed {
				failureCount.Add(1)
			}
		})()
		pair.setWirePolicy(func(side int, wire []byte) bool {
			handshake := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake)
			return side == 0 || handshake == nil || !isServerHelloRecord(handshake.Payload)
		})
		session := pair.clients[0].EncryptionSessionManager().AcquireForSend(pair.ids[1], sequenceTlsRoleClient, false, false, false)
		defer session.Release()
		// the attempt has begun, so that the peer verifies during it
		synctest.Wait()
		pair.requireReaches(1, "I am here")
		attempt := session.currentEpoch()
		// no sender waits here, so the next attempt begins at this point of the failed one's end and nowhere else
		followed := false
		cancel := attempt.cancel
		attempt.cancel = func() {
			cancel()
			if !followed {
				followed = true
				session.restartHandshake()
			}
		}
		session.completeHandshake(attempt, session.handshakeTimeoutError(attempt))
		if session.currentEpoch() == attempt {
			t.Fatal("no attempt followed the failed one")
		}
		if count := failureCount.Load(); count != 1 {
			t.Fatalf("the failure was told %d times, want once", count)
		}
	})
}

// The answer arrives as side 0 is about to give the attempt up, at TlsTimeout or, where the peer verified elsewhere, before it,
// and the peer's proof never does. The attempt ends with TlsTimeout as any other, and the next one brings the message.
func TestAnswerAsItsAttemptIsGivenUpKeepsTheAttemptBounded(t *testing.T) {
	for _, verified := range []bool{true, false} {
		t.Run(fmt.Sprintf("verified=%t", verified), func(t *testing.T) {
			ownedTestWireSynctest(t, func(t *testing.T) {
				defaults := DefaultClientSettings().EncryptionSettings
				var pair *tlsWirePair
				held, answered := make(chan []byte, 1), make(chan struct{})
				answer := sync.OnceFunc(func() {
					attempt := pair.clients[0].EncryptionSessionManager().Lookup(pair.ids[1], sequenceTlsRoleClient, false).currentEpoch()
					pair.setWirePolicy(func(side int, wire []byte) bool {
						return side == 0 || tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof) == nil
					})
					forwardOwnedTestWire(pair.ctx, pair.in[0], <-held)
					<-attempt.handshakeDone
					close(answered)
				})
				pair = newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
					settings.EncryptionSettings.TlsTimeout = defaults.TlsTimeout
					settings.EncryptionSettings.IdentityProofResendInterval = defaults.IdentityProofResendInterval
					if side == 0 {
						settings.EncryptionSettings.beforeGivingUpForTest = func(Id, sequenceTlsRole) { answer() }
					}
				})
				defer pair.close()
				pair.setWirePolicy(func(side int, wire []byte) bool {
					handshake := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake)
					if side == 0 || handshake == nil || !isServerHelloRecord(handshake.Payload) {
						return true
					}
					if len(held) == 0 {
						held <- MessagePoolCopy(wire)
					}
					return false
				})
				pair.send("to the peer that answered late")
				if verified {
					pair.requireReaches(1, "I am here")
				}
				<-answered
				// the peer sends its proof again for TlsTimeout, and not after it
				time.Sleep(defaults.TlsTimeout + 10*time.Second)
				pair.setWirePolicy(nil)
				// an attempt that began meanwhile lacked its proof too, and the one after it waits its time
				for start := time.Now(); time.Since(start) < 2*defaults.TlsInitialRetryMaxInterval && !slices.Contains(pair.deliveries(1), "to the peer that answered late"); {
					time.Sleep(time.Second)
					synctest.Wait()
				}
				if !slices.Contains(pair.deliveries(1), "to the peer that answered late") {
					t.Fatal("the message to the peer never arrived")
				}
			})
		})
	}
}

// Side 0's clock was an hour ahead when its carrier came up, and was put right before its attempt. The carrier never went,
// so a peer that stays away is tried no sooner than TlsInitialRetryInterval after the failure, whatever the clock says.
func TestClockPutBackKeepsTheInitialRetryWait(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair, _ := newAwayWirePair(t)
		defer pair.close()
		settings := DefaultClientSettings().EncryptionSettings
		pair.clients[0].RouteManager().carrierUpSinceTime.Store(time.Now().Add(time.Hour))
		pair.send("to nobody")
		time.Sleep(settings.TlsTimeout + time.Second)
		synctest.Wait()
		session := pair.clients[0].EncryptionSessionManager().Lookup(pair.ids[1], sequenceTlsRoleClient, false)
		// an attempt that is still open is already the next one, which began as the first failed
		failed := session.currentEpoch()
		if !isClosed(failed.handshakeDone) {
			t.Fatal("the peer was tried again at once")
		}
		time.Sleep(settings.TlsInitialRetryInterval / 2)
		synctest.Wait()
		if session.currentEpoch() != failed {
			t.Fatal("the peer was tried again before the wait was over")
		}
	})
}

// Side 1 answers side 0's attempt, which then fails for side 1's identity. That side 0's line drops every few seconds says
// nothing against the answer: the peer is not asked again each time the line is back.
func TestReturnedCarrierKeepsTheWaitAfterAnAnswer(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		defaults := DefaultClientSettings().EncryptionSettings
		pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
			settings.EncryptionSettings.TlsTimeout = defaults.TlsTimeout
			if side == 0 {
				settings.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(Id) func(context.Context) ([]byte, error) {
					return func(context.Context) ([]byte, error) { return make([]byte, ed25519.PublicKeySize), nil }
				}
			}
		})
		defer pair.close()
		pair.send("to a peer that is another")
		failures := func() int {
			session := pair.clients[0].EncryptionSessionManager().Lookup(pair.ids[1], sequenceTlsRoleClient, false)
			if session == nil {
				return 0
			}
			session.stateLock.Lock()
			defer session.stateLock.Unlock()
			return session.initialHandshakeFailureCount
		}
		pair.awaitWithin("the refusal", retryWaitReachBound, func() bool { return failures() == 1 })
		for range 6 {
			carrierBack := pair.dropCarrier(0)
			time.Sleep(2 * time.Second)
			carrierBack()
			time.Sleep(3 * time.Second)
			synctest.Wait()
		}
		if got := failures(); got != 1 {
			t.Fatalf("the peer was asked %d times within half a minute, want once", got)
		}
	})
}

// The client's proofs go out in Packs of their own, so that a line can lose one alone. The send worker writes in one Pack what
// is ready at once, which the end of the TLS handshake and the proof after it can be.
func sendProofsAlone(settings *ClientSettings) {
	settings.SendBufferSettings.beforeEncryptedControlPackForTest = func(message []byte) {
		var control protocol.EncryptedControl
		if err := proto.Unmarshal(message, &control); err != nil {
			panic(err)
		}
		if control.ControlType == protocol.EncryptedControlType_EncryptedControlIdentityProof {
			// on the virtual clock this ends once the worker has written what came before
			time.Sleep(time.Millisecond)
		}
	}
}

// The line fails as a client has verified its peer's proof of a renewal, before its own proof reaches the peer, and stays
// away for longer than the sequence of the proof lives. The peer never has the renewal, and nacks what the client seals under
// it with the epoch before. The client goes back to that one, and its messages arrive once the line is good again. In either
// mode the two end on one key and both are heard.
func TestClientGoesBackToTheEpochOfAPeerThatNeverTookTheRenewal(t *testing.T) {
	for _, mode := range []EncryptionMode{EncryptionModeRequired, EncryptionModeOpportunistic} {
		ownedTestWireSynctest(t, func(t *testing.T) {
			pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
				settings.EncryptionSettings.Mode = mode
				sendProofsAlone(settings)
			})
			defer pair.close()
			pair.send("before")
			// an Opportunistic client sends its first message before it holds a key
			pair.await("the first message and the first key", func() bool { return len(pair.deliveries(1)) == 1 && pair.sharesKey(0) })
			session := pair.clients[0].EncryptionSessionManager().Lookup(pair.ids[1], sequenceTlsRoleClient, false)
			before := sessionEstablishedEpochId(session)
			pair.setWirePolicy(func(side int, wire []byte) bool {
				return side == 1 || tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof) == nil
			})
			session.restartHandshake()
			pair.await("the renewal", func() bool { return sessionEstablishedEpochId(session) != before })
			pair.setWirePolicy(func(int, []byte) bool { return false })
			lost := pair.send("while the line is away")
			time.Sleep(pair.clients[0].settings.SendBufferSettings.AckTimeout + time.Second)
			synctest.Wait()
			if err := pair.waitResult("the message of the outage", lost); err == nil {
				t.Fatal("a message was acknowledged on a line that carried nothing")
			}
			pair.setWirePolicy(nil)
			pair.send("after the outage")
			pair.awaitWithin("the message after the outage", 10*time.Second, func() bool {
				return slices.Contains(pair.deliveries(1), "after the outage")
			})
			// and the renewal that was lost is made good
			pair.awaitWithin("the next renewal", 10*time.Second, func() bool {
				return sessionEstablishedEpochId(session) != before && pair.sharesKey(0)
			})
			pair.requireReaches(1, "back")
		})
	}
}

// As above in each mode that seals, with nothing sent in an outage that also outlives the sequences of both. Each side
// reaches the other once the line is good again, and the two come to one new key.
func TestRenewalLostInAnOutageIsMadeGoodInEachMode(t *testing.T) {
	for _, mode := range []EncryptionMode{EncryptionModeRequired, EncryptionModeOpportunistic} {
		ownedTestWireSynctest(t, func(t *testing.T) {
			pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
				settings.EncryptionSettings.Mode = mode
				sendProofsAlone(settings)
			})
			defer pair.close()
			// the epoch that both hold for what side 0 sends, zero while they hold different ones
			shared := func() Id {
				client := pair.clients[0].EncryptionSessionManager().Lookup(pair.ids[1], sequenceTlsRoleClient, false)
				server := pair.clients[1].EncryptionSessionManager().Lookup(pair.ids[0], sequenceTlsRoleServer, false)
				if client == nil || server == nil || sessionEstablishedEpochId(client) != sessionEstablishedEpochId(server) {
					return Id{}
				}
				return sessionEstablishedEpochId(client)
			}
			pair.requireReaches(0, "before")
			pair.await("the first key", func() bool { return shared() != (Id{}) })
			before := shared()
			session := pair.clients[0].EncryptionSessionManager().Lookup(pair.ids[1], sequenceTlsRoleClient, false)
			pair.setWirePolicy(func(side int, wire []byte) bool {
				return side == 1 || tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof) == nil
			})
			session.restartHandshake()
			pair.await("the renewal", func() bool { return sessionEstablishedEpochId(session) != before })
			if shared() != (Id{}) {
				t.Fatalf("mode %v: the peer took the renewal without the proof", mode)
			}
			pair.setWirePolicy(func(int, []byte) bool { return false })
			time.Sleep(3 * time.Minute)
			pair.setWirePolicy(nil)
			pair.requireReaches(0, "after the outage")
			pair.requireReaches(1, "the answer")
			pair.awaitWithin("one new key", 10*time.Second, func() bool {
				now := shared()
				return now != (Id{}) && now != before
			})
		})
	}
}

// The nack of a peer that has yet to take a renewal is held on its way for longer than the peer has for it, and the peer takes
// the renewal meanwhile. The client goes back to the epoch that the nack names, and still reads what the peer seals under the
// renewal, also while nothing answers the next one.
func TestClientThatWentBackReadsAPeerThatTookTheRenewal(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, nil)
		defer pair.close()
		pair.requireReaches(0, "before")
		session := pair.clients[0].EncryptionSessionManager().Lookup(pair.ids[1], sequenceTlsRoleClient, false)
		before := sessionEstablishedEpochId(session)
		pair.setWirePolicy(func(side int, _ []byte) bool {
			return side == 0 || sessionEstablishedEpochId(session) == before
		})
		session.restartHandshake()
		pair.await("the renewal", func() bool { return sessionEstablishedEpochId(session) != before })
		renewed := sessionEstablishedEpochId(session)
		pair.send("under the renewal")
		server := pair.clients[1].EncryptionSessionManager().Lookup(pair.ids[0], sequenceTlsRoleServer, false)
		pair.await("the renewal at the peer", func() bool {
			return len(pair.deliveries(1)) == 2 && sessionEstablishedEpochId(server) == renewed
		})
		time.Sleep(session.identityProofResendWindow())
		pair.sendFrom(1, "of the peer", TransferKey{EncryptionRole: sequenceTlsRoleServer.toProtobuf()})
		synctest.Wait()
		session.handleUnknownWrapNack(before)
		if got := sessionEstablishedEpochId(session); got != before {
			t.Fatalf("the client seals under %s, want the epoch %s that the nack names", got, before)
		}
		pair.setWirePolicy(func(side int, wire []byte) bool {
			return side == 0 || tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake) == nil
		})
		pair.await("the message of the peer", func() bool { return slices.Contains(pair.deliveries(0), "of the peer") })
		pair.requireReaches(0, "after")
	})
}

// A client that went back to the epoch before a renewal goes on to the renewal once its peer names that one. It changes once in
// a cooldown, whatever the nacks name meanwhile.
func TestClientThatWentBackGoesOnToTheEpochThatThePeerNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newResealTestSession()
		r.session.ctx = t.Context()
		r.session.role = sequenceTlsRoleClient
		before := r.establish()
		// the peer sealed under it before the renewal, so the client that is back has no other sign that the peer lost it
		r.session.observePeerSealed(before.derivedTlsCipher)
		time.Sleep(time.Second)
		renewed := r.establish()
		time.Sleep(r.session.identityProofResendWindow())
		for _, named := range []Id{before.epochId, renewed.epochId, before.epochId, renewed.epochId} {
			r.session.handleUnknownWrapNack(named)
			if got := sessionEstablishedEpochId(r.session); got != before.epochId {
				t.Fatalf("the client seals under %s within the cooldown, want %s", got, before.epochId)
			}
		}
		time.Sleep(r.session.unknownWrapNackRestartCooldown())
		r.session.handleUnknownWrapNack(renewed.epochId)
		if got := sessionEstablishedEpochId(r.session); got != renewed.epochId {
			t.Fatalf("the client seals under %s, want the epoch %s that the peer names", got, renewed.epochId)
		}
	})
}

// A client gives a renewal up when the peer's proof for it was lost. A peer that has the renewal and no longer reads what the
// client seals names it: the client starts anew. While the renewal runs that peer is only ahead, and the client waits for it.
func TestClientStartsAnewForAPeerThatNamesARenewalItGaveUp(t *testing.T) {
	session, cleanup := newTestEncryptionSession(t, sequenceTlsRoleClient)
	defer cleanup()
	established := injectTestAttemptEpoch(session, NewId(), nil, true, nil)
	renewal := injectTestAttemptEpoch(session, NewId(), nil, true, nil)
	func() {
		session.stateLock.Lock()
		defer session.stateLock.Unlock()
		session.establishedEpoch = established
		established.establishedTime = time.Now()
		renewal.establishmentDone = make(chan struct{})
	}()
	// the peer sealed under it before the renewal
	session.peerSealsEstablished.Store(true)
	session.handleUnknownWrapNack(renewal.epochId)
	if got := sessionEstablishedEpochId(session); got != established.epochId {
		t.Fatalf("while the renewal runs the client seals under %s, want %s", got, established.epochId)
	}
	func() {
		session.stateLock.Lock()
		defer session.stateLock.Unlock()
		renewal.identityFailed = true
		close(renewal.establishmentDone)
	}()
	session.handleUnknownWrapNack(renewal.epochId)
	if got := sessionEstablishedEpochId(session); got != (Id{}) {
		t.Fatalf("the client still seals under %s, which its peer does not read", got)
	}
	if _, attemptId, _ := testCurrentAttempt(session); attemptId == renewal.epochId || attemptId == established.epochId {
		t.Fatal("the client began no attempt after the renewal that it gave up")
	}
}

// The same for a client that restarted: its peer holds an epoch of the process before, which the client does not have. The
// line fails before the peer has the proof of the new process. Messages arrive once the line is good again, when the
// sequence that is sealed under the new epoch has ended and a handshake leads the next one.
func TestRestartedClientReachesAPeerThatNeverTookItsEpoch(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			sendProofsAlone(settings)
		})
		defer pair.close()
		pair.send("before the restart")
		pair.await("the first message", func() bool { return len(pair.deliveries(1)) == 1 })
		if err := pair.clients[0].CloseAndWait(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		pair.setWirePolicy(func(side int, wire []byte) bool {
			return side == 1 || tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof) == nil
		})
		pair.start(0)
		pair.send("while the line is away")
		pair.await("the epoch of the new process", func() bool {
			session := pair.clients[0].EncryptionSessionManager().Lookup(pair.ids[1], sequenceTlsRoleClient, false)
			return session != nil && sessionEstablishedEpochId(session) != (Id{})
		})
		pair.setWirePolicy(func(int, []byte) bool { return false })
		settings := pair.clients[0].settings
		time.Sleep(settings.SendBufferSettings.AckTimeout + time.Second)
		synctest.Wait()
		pair.setWirePolicy(nil)
		start := time.Now()
		bound := settings.SendBufferSettings.AckTimeout + settings.EncryptionSettings.TlsTimeout +
			settings.EncryptionSettings.TlsInitialRetryInterval + settings.EncryptionSettings.TlsInitialRetryStagger
		for len(pair.deliveries(1)) == 1 {
			if bound < time.Since(start) {
				t.Fatalf("nothing arrived within %s of a good line", bound)
			}
			pair.send("after the outage")
			time.Sleep(5 * time.Second)
			synctest.Wait()
		}
	})
}

// A client went back from a renewal, and the next one establishes. Where the peer was seen sealing under the renewal that the
// client left, the client still opens what comes under it, and seals under it again once the peer names it for never having
// had the next one. Where the peer was not, both hold for the epoch that the client went back to.
func TestRenewalAfterAWayBackKeepsTheEpochThatThePeerSealsUnder(t *testing.T) {
	for _, taken := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			r := newResealTestSession()
			r.session.ctx = t.Context()
			r.session.role = sequenceTlsRoleClient
			held := r.establish()
			time.Sleep(time.Second)
			renewed := r.establish()
			time.Sleep(r.session.identityProofResendWindow())
			r.session.handleUnknownWrapNack(held.epochId)
			if got := sessionEstablishedEpochId(r.session); got != held.epochId {
				t.Fatalf("the client seals under %s, want the epoch %s that the nack names", got, held.epochId)
			}
			if taken {
				r.session.observePeerSealed(renewed.derivedTlsCipher)
				held = renewed
			}
			time.Sleep(time.Second)
			next := r.establish()
			ciphers, _ := r.session.decryptCiphers()
			if !slices.Equal(ciphers, []*sequenceCipher{next.derivedTlsCipher, held.derivedTlsCipher}) {
				t.Fatalf("taken %t: the client does not open the next epoch and the one the peer seals under alone", taken)
			}
			time.Sleep(r.session.identityProofResendWindow())
			r.session.handleUnknownWrapNack(held.epochId)
			if got := sessionEstablishedEpochId(r.session); got != held.epochId {
				t.Fatalf("taken %t: the client seals under %s, want the epoch %s that the peer names", taken, got, held.epochId)
			}
		})
	}
}
