package connect

import (
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A nack that the peer wrote before its part in the handshake of the established epoch says nothing of that epoch, whichever
// path took the handshake: the epoch stands, and nothing is owed for it. One from after that place, one that names the epoch
// and one whose place is not known are heard.
func TestNackFromBeforeTheHandshakeLeavesTheEpoch(t *testing.T) {
	sequenceId := NewId()
	for _, role := range []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer} {
		for _, early := range []bool{true, false} {
			for _, c := range []struct {
				name  string
				named bool
				place controlPlace
				heard bool
			}{
				{name: "one before", place: controlPlace{sequenceId: sequenceId, sequenceNumber: 4}},
				{name: "one after", place: controlPlace{sequenceId: sequenceId, sequenceNumber: 6}, heard: true},
				{name: "one before that names the epoch", named: true, place: controlPlace{sequenceId: sequenceId, sequenceNumber: 4}, heard: true},
				{name: "one of another sequence", place: controlPlace{sequenceId: NewId(), sequenceNumber: 4}, heard: true},
				{name: "one of no sequence", heard: true},
			} {
				sess, cleanup := newTestEncryptionSessionWithMode(t, role, EncryptionModeRequired)
				attemptId := NewId()
				handshake := handshakeCarrier{place: controlPlace{sequenceId: sequenceId, sequenceNumber: 5}}
				if role == sequenceTlsRoleClient {
					injectTestAttemptEpoch(sess, attemptId, nil, false, nil)
					flight := []byte{22, 3, 3, 0, 100, 2, 0, 0, 96, 1}
					if early {
						sess.optimisticallyDeliverServerFlightForEpoch(flight, attemptId, handshake.place)
					} else {
						sess.deliverHandshakeFromCarrier(flight, attemptId, handshake)
					}
				} else if early {
					sess.optimisticallyDeliverClientHelloForEpoch(testAttemptClientHello(1), attemptId, handshake.place)
				} else {
					sess.deliverHandshakeFromCarrier(testAttemptClientHello(1), attemptId, handshake)
				}
				e, currentId, _ := testCurrentAttempt(sess)
				if e == nil || currentId != attemptId {
					t.Fatalf("role %v, early %t: the session is not at the attempt", role, early)
				}
				sess.stateLock.Lock()
				sess.establishedEpoch = e
				sess.stateLock.Unlock()

				nack := &protocol.EncryptedControl{ControlType: protocol.EncryptedControlType_EncryptedControlUnknownWrapNack}
				if c.named {
					nack.EpochId = attemptId.Bytes()
				}
				sess.deliverEncryptedControl(nack, handshakeCarrier{place: c.place})
				if owed := sess.resealOwed.Load(); owed != c.heard {
					t.Errorf("role %v, early %t: for %s a reseal is owed=%t, want %t", role, early, c.name, owed, c.heard)
				}
				stands := role == sequenceTlsRoleServer || c.named || !c.heard
				if got := sessionEstablishedEpochId(sess) == attemptId; got != stands {
					t.Errorf("role %v, early %t: after %s the epoch stands=%t, want %t", role, early, c.name, got, stands)
				}
				cleanup()
			}
		}
	}
}

// A provider restarts, and says twice that it can not open what a client sealed for its former process. The second time is
// lost on the way, and the answer to the client's next handshake goes past it. When it comes at last, the epoch of that
// handshake stands, and messages go both ways under it.
func TestLateNackOfARestartedPeerLeavesTheNewEpoch(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.EncryptionSettings.KeepSendsOnPeerSessionLoss = true
		})
		defer pair.close()
		pair.requireReaches(0, "before")
		if err := pair.clients[1].CloseAndWait(t.Context()); err != nil {
			t.Fatal(err)
		}
		session := pair.clients[0].EncryptionSessionManager().Lookup(pair.ids[1], sequenceTlsRoleClient, false)
		before := sessionEstablishedEpochId(session)
		nacks := []uint64{}
		// the numbers of the nacks that the wire carries, none at first
		carried, late := func(uint64) bool { return false }, false
		pair.setWirePolicy(func(side int, wire []byte) bool {
			if side == 0 || tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlUnknownWrapNack) == nil {
				return true
			}
			pack, _ := tlsWireContents(wire)
			if !slices.Contains(nacks, pack.SequenceNumber) {
				nacks = append(nacks, pack.SequenceNumber)
			}
			if !carried(pack.SequenceNumber) {
				return false
			}
			late = late || pack.SequenceNumber != nacks[0]
			return true
		})
		pair.start(1)
		pair.send("across the restart")
		pair.await("two nacks", func() bool { return 2 <= len(nacks) })
		func() {
			pair.wireLock.Lock()
			defer pair.wireLock.Unlock()
			carried = func(number uint64) bool { return number == nacks[0] }
		}()
		pair.await("the next epoch", func() bool {
			now := sessionEstablishedEpochId(session)
			return now != before && now != (Id{})
		})
		renewed := sessionEstablishedEpochId(session)
		time.Sleep(2 * session.unknownWrapNackRestartCooldown())
		func() {
			pair.wireLock.Lock()
			defer pair.wireLock.Unlock()
			carried = func(uint64) bool { return true }
		}()
		time.Sleep(10 * time.Second)
		pair.await("the late nack and the message across the restart", func() bool {
			return late && slices.Contains(pair.deliveries(1), "across the restart")
		})
		if got := sessionEstablishedEpochId(session); got != renewed {
			t.Fatalf("the client seals under %s, want the epoch %s that its peer has", got, renewed)
		}
		pair.requireReaches(0, "after")
		pair.requireReaches(1, "back")
	})
}
