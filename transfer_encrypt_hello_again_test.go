package connect

import (
	"context"
	"encoding/hex"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A handshake outlives the send sequence that its ClientHello, or the answer to it, went on (tlsHandshakeEpoch.flightSentAgain).

// A peer is away until the sequence with the ClientHello has ended. The attempt is still open then, and the peer answers it as
// it comes back.
func TestClientHelloGoesAgainWhenItsSequenceEnds(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.SendBufferSettings.AckTimeout = 10 * time.Second
		})
		defer pair.close()
		hellos := map[Id][]Id{}
		away := true
		pair.setWirePolicy(func(side int, wire []byte) bool {
			hello := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake)
			if side == 0 && hello != nil && isClientHelloRecord(hello.Payload) {
				pack, _ := tlsWireContents(wire)
				attemptId, sequenceId := RequireIdFromBytes(hello.EpochId), RequireIdFromBytes(pack.SequenceId)
				if !slices.Contains(hellos[attemptId], sequenceId) {
					hellos[attemptId] = append(hellos[attemptId], sequenceId)
				}
			}
			return !away
		})
		pair.send("while the peer is away")
		time.Sleep(12 * time.Second)
		synctest.Wait()
		pair.wireLock.Lock()
		away = false
		pair.wireLock.Unlock()
		pair.awaitWithin("the message to the returned peer", retryWaitReachBound, func() bool {
			return slices.Equal(pair.deliveries(1), []string{"while the peer is away"})
		})
		pair.wireLock.Lock()
		defer pair.wireLock.Unlock()
		if len(hellos) != 1 {
			t.Fatalf("the client began %d attempts", len(hellos))
		}
		for attemptId, sequenceIds := range hellos {
			if len(sequenceIds) != 2 {
				t.Fatalf("the ClientHello of %s went on the sequences %v", attemptId, sequenceIds)
			}
		}
	})
}

// As above for the answer: nothing that the peer writes arrives until the sequence with its answer has ended. The attempt is
// still open then, and comes about with the answer on the next one.
func TestAnswerToAClientHelloGoesAgainWhenItsSequenceEnds(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.SendBufferSettings.AckTimeout = 10 * time.Second
		})
		defer pair.close()
		answers := map[Id][]Id{}
		silent := true
		pair.setWirePolicy(func(side int, wire []byte) bool {
			answer := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake)
			if side == 1 && answer != nil && isServerHelloRecord(answer.Payload) {
				pack, _ := tlsWireContents(wire)
				attemptId, sequenceId := RequireIdFromBytes(answer.EpochId), RequireIdFromBytes(pack.SequenceId)
				if !slices.Contains(answers[attemptId], sequenceId) {
					answers[attemptId] = append(answers[attemptId], sequenceId)
				}
			}
			return side == 0 || !silent
		})
		pair.send("while the peer is not heard")
		time.Sleep(12 * time.Second)
		synctest.Wait()
		pair.wireLock.Lock()
		silent = false
		pair.wireLock.Unlock()
		pair.awaitWithin("the message to the peer", retryWaitReachBound, func() bool {
			return slices.Equal(pair.deliveries(1), []string{"while the peer is not heard"})
		})
		pair.wireLock.Lock()
		defer pair.wireLock.Unlock()
		if len(answers) != 1 {
			t.Fatalf("the peer answered %d attempts", len(answers))
		}
		for attemptId, sequenceIds := range answers {
			if len(sequenceIds) != 2 {
				t.Fatalf("the answer to %s went on the sequences %v", attemptId, sequenceIds)
			}
		}
	})
}

// A HelloRetryRequest, which has the random value of RFC 8446, is no whole answer, and neither is what is cut short.
func TestWholeAnswerRecordIsNoHelloRetryRequest(t *testing.T) {
	retryRandom, err := hex.DecodeString("cf21ad74e59a6111be1d8c021e65b891c2a211167abb8c5e079e09e2c8a8339c")
	if err != nil {
		t.Fatal(err)
	}
	record := func(messageType byte, random []byte) []byte {
		return append([]byte{22, 3, 3, 0, 40, messageType, 0, 0, 36, 3, 3}, random...)
	}
	otherRandom := slices.Clone(retryRandom)
	otherRandom[31] ^= 1
	for _, c := range []struct {
		record []byte
		whole  bool
	}{
		{record(2, otherRandom), true},
		{record(2, retryRandom), false},
		{record(1, otherRandom), false},
		{record(2, otherRandom[:31]), false},
		{nil, false},
	} {
		if whole := isWholeAnswerRecord(c.record); whole != c.whole {
			t.Fatalf("%x is a whole answer: %t", c.record, whole)
		}
	}
}

// A client restarted. What it wrote in plaintext before its peer had to seal was lost and may not go again, and the
// ClientHello of its next attempt is behind it. The client reaches its peer once that sequence has ended.
func TestClientHelloBehindWhatMayNoLongerGoReachesThePeer(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		const ackTimeout = 30 * time.Second
		pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
			settings.EncryptionSettings.StickyRequired = true
			settings.EncryptionSettings.TlsTimeout = 20 * time.Second
			settings.SendBufferSettings.AckTimeout = ackTimeout
		})
		defer pair.close()
		sealed := func(side int, role sequenceTlsRole) func() bool {
			return func() bool {
				session := pair.clients[side].EncryptionSessionManager().Lookup(pair.ids[1-side], role, false)
				return session != nil && session.Cipher() != nil
			}
		}
		pair.send("before the restart")
		pair.await("the first session", sealed(1, sequenceTlsRoleServer))
		pair.await("the first message", func() bool { return slices.Contains(pair.deliveries(1), "before the restart") })
		if err := pair.clients[0].CloseAndWait(context.Background()); err != nil {
			t.Fatal(err)
		}
		// nothing that the client writes for its own messages arrives
		lost := true
		pair.setWirePolicy(func(side int, wire []byte) bool {
			envelope := &protocol.TransferFrame{}
			if err := ProtoUnmarshal(wire, envelope); err != nil {
				t.Error(err)
			}
			pack, _ := tlsWireContents(wire)
			role, named := sequenceTlsRoleFromProtobuf(envelope.GetSessionRole())
			return !lost || side != 0 || pack == nil || named && role != sequenceTlsRoleClient
		})
		pair.start(0)
		started := time.Now()
		pair.send("lost in plaintext")
		time.Sleep(21 * time.Second)
		synctest.Wait()
		pair.sendFrom(1, "from the peer")
		pair.await("the peer's own session", sealed(0, sequenceTlsRoleServer))
		if sealed(0, sequenceTlsRoleClient)() || !sealed(1, sequenceTlsRoleServer)() {
			t.Fatal("the client has a session of its own, or the peer lost that of the process before")
		}
		pair.wireLock.Lock()
		lost = false
		pair.wireLock.Unlock()
		pair.send("after the peer sealed")
		time.Sleep(time.Until(started.Add(ackTimeout)))
		pair.awaitWithin("the message to the peer", retryWaitReachBound, func() bool {
			return slices.Contains(pair.deliveries(1), "after the peer sealed")
		})
	})
}
