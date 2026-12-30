package connect

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// Between two clients that require encryption, the key that opened a sequence remembers it: what was delivered sealed stays
// delivered once, whatever comes on the wire again and whatever the lane still keeps.

// What came sealed on a sequence is delivered once, also where its lane was forgotten and its client's clock is ahead: the key
// that opened it went past it, whatever Pack in plaintext comes before.
func TestSealedSequenceOfAForgottenLaneIsDeliveredOnce(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, s *ClientSettings) {
			// the second message goes on a sequence of its own, under the key of the first
			s.SendBufferSettings.IdleTimeout = 100 * time.Millisecond
			s.EncryptionSettings.IdleTimeout = time.Hour
		})
		defer p.close()
		carried := p.keepCarried()
		p.requireReaches(0, "first")
		p.awaitSilence()
		first := carried()
		p.requireReaches(0, "second")
		p.awaitSilence()

		buffer := p.clients[1].receiveBuffer
		func() {
			buffer.mutex.Lock()
			defer buffer.mutex.Unlock()
			pastCount := 0
			for headKey, lane := range buffer.laneSequences {
				pastCount += len(lane.past)
				buffer.forgetLaneSequencesWithLock(headKey)
			}
			if pastCount == 0 {
				t.Fatal("the messages came on one sequence")
			}
			clear(buffer.immediateHistories)
			// what stays of a lane whose ids are ahead of this clock: the time it was forgotten, before them
			buffer.forgottenSequenceId = Id{}
		}()
		p.carryAgain(first)
		p.requireReaches(0, "after")
		if got := p.deliveries(1); !slices.Equal(got, []string{"first", "second", "after"}) {
			t.Fatalf("the listener was delivered %q", got)
		}
	})
}

// What a sender goes on with sealed is delivered whatever numbers came in plaintext before it, also once the sequence ended for
// its silence.
func TestSealedMessageIsDeliveredWhateverNumbersCameBefore(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		p := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, s *ClientSettings) {
			// the sender goes on with its sequence once the listener has ended it
			s.SendBufferSettings.IdleTimeout = time.Hour
		})
		defer p.close()
		sequenceId := Id{}
		p.setWirePolicy(func(side int, wire []byte) bool {
			if frame, _ := p.open(wire); side == 0 && 0 < len(tlsWireApplicationLabels(t, frame.GetPack().GetFrames())) {
				sequenceId = RequireIdFromBytes(frame.Pack.SequenceId)
			}
			return true
		})
		p.requireReaches(0, "first")
		p.setWirePolicy(nil)
		p.writePack(1, sequenceId, 1000, true)
		p.awaitSilence()

		p.requireTrueReceipt("second", p.sendFrom(0, "second"))
		if got := p.deliveries(1); !slices.Equal(got, []string{"first", "second"}) {
			t.Fatalf("the listener was delivered %q", got)
		}
	})
}

// Hands the buffer one Pack of sequenceId that is delivered ahead of its order, and answers what the lane delivered.
func (self *replacementFixture) offeredImmediately(sequenceId Id, number uint64, payload string) []string {
	self.t.Helper()
	self.handOff(&protocol.Pack{
		MessageId:          immediateMessageId(self.source.SourceId, sequenceId, number).Bytes(),
		SequenceId:         sequenceId.Bytes(),
		SequenceNumber:     number,
		DeliverImmediately: true,
		Frames: []*protocol.Frame{{
			MessageType:  protocol.MessageType_IpIpPacketToProvider,
			MessageBytes: MessagePoolCopy([]byte(payload)),
		}},
	}, ByteCount(len(payload)), "\""+payload+"\"")
	synctest.Wait()
	return self.takeDelivered()
}

// Forgets the fixture's lane, as a buffer does that keeps more of them than it may.
func (self *replacementFixture) forgetLane() {
	buffer := self.client.receiveBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	buffer.forgetLaneSequencesWithLock(receiveSequenceHeadKey{Source: self.source, EncryptionRole: sequenceTlsRoleServer})
}

// The receiving client's session with the fixture's source, whose keys the test sets.
type replacementSession struct {
	f       *replacementFixture
	session *peerEncryptionSession
	// every key it had, the one it seals under last; that one and the one before open
	keys []*sequenceCipher
}

func newReplacementSession(f *replacementFixture) *replacementSession {
	self := &replacementSession{f: f}
	self.session = f.client.EncryptionSessionManager().Acquire(f.source.SourceId, sequenceTlsRoleServer, false)
	if self.session == nil {
		f.t.Fatal("the receiving client has no session")
	}
	f.openAck = func(sealed []byte) (opened []byte, err error) {
		for _, key := range self.keys {
			if opened, err = key.Open(sealed); err == nil {
				return opened, nil
			}
		}
		return nil, err
	}
	return self
}

// Goes on to a new key, as a renewed session or one with a restarted process does.
func (self *replacementSession) renew() *sequenceCipher {
	self.f.t.Helper()
	key := make([]byte, 32)
	id := NewId()
	copy(key, id[:])
	cipher, err := newSequenceRecordCipher(key)
	if err != nil {
		self.f.t.Fatal(err)
	}
	self.keys = append(self.keys, cipher)
	cipher.receivedLanes.keyOrder = uint64(len(self.keys))
	self.session.stateLock.Lock()
	defer self.session.stateLock.Unlock()
	self.session.priorEstablishedEpoch = self.session.establishedEpoch
	self.session.establishedEpoch = &tlsHandshakeEpoch{derivedTlsCipher: cipher}
	return cipher
}

// What a sequence delivered ahead of its order only the lane's receipts know, and they go with the next sequence that needs
// them. The sequence is then not taken up again, also where its lane was forgotten and only its key remembers it.
func TestReceiveBufferDeliversNothingAgainThatCameAheadOfItsOrder(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		settings := f.client.receiveBuffer.receiveBufferSettings
		dead, live := &sealedLanes{}, &sealedLanes{}
		ahead, restarted := newIdAhead(time.Hour), NewId()
		requireImmediately := func(what string, sequenceId Id, payload string, want ...string) {
			if got := f.offeredImmediately(sequenceId, 2, payload); !slices.Equal(got, want) {
				t.Fatalf("%s ahead of its order delivered %q, want %q", what, got, want)
			}
		}
		ended := func() {
			time.Sleep(settings.GapTimeout + settings.IdleTimeout)
			synctest.Wait()
			f.forgetLane()
		}
		f.sealedUnder = dead
		f.requireOffered("the process ahead", ahead, 0, "ahead-0", "ahead-0")
		requireImmediately("its third Pack", ahead, "ahead-2", "ahead-2")
		ended()

		f.sealedUnder = live
		f.requireOffered("the restarted client", restarted, 0, "restarted-0")
		time.Sleep(settings.SetBackSequenceTimeout)
		f.requireOffered("the restarted client's second copy", restarted, 0, "restarted-0", "restarted-0")
		requireImmediately("its third Pack", restarted, "restarted-2", "restarted-2")
		ended()

		f.sealedUnder = dead
		f.requireOffered("a replay of the process ahead", ahead, 0, "ahead-0")
		requireImmediately("a replay of its third Pack", ahead, "ahead-2")
	})
}

// What the dead process sent, datagrams and acknowledged Packs, comes again while the client restarted on an older clock asks
// for its lane. None of it says that the dead process lives, so the client is heard. A live head keeps its lane by anything
// new it says.
func TestReceiveBufferHearsARestartedClientThroughRepeatedPacks(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, nack := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := newReplacementFixture(t)
			timeout := f.client.receiveBuffer.receiveBufferSettings.SetBackSequenceTimeout
			restarted, dead := NewId(), NewId()
			f.requireOffered("the dead process", dead, 0, "dead-0", "dead-0")
			f.requireOffered("the dead process", dead, 1, "dead-1", "dead-1")
			messageIds := []Id{offeredMessageId(dead, 1), offeredMessageId(dead, 1)}
			if nack {
				messageIds = []Id{NewId(), NewId()}
				for _, messageId := range messageIds {
					f.resent(messageId, dead, 0, true, "datagram")
				}
			}
			heard := false
			for range 6 {
				if heard = slices.Contains(f.offered(restarted, 0, "restarted"), "restarted"); heard {
					break
				}
				for _, messageId := range messageIds {
					time.Sleep(timeout)
					if nack {
						f.resent(messageId, dead, 0, true, "datagram")
					} else {
						f.resent(messageId, dead, 1, false, "dead-1")
					}
				}
			}
			if !heard {
				t.Fatalf("the restarted client was not heard through Packs of the dead process, datagrams %t", nack)
			}
		})
		synctest.Test(t, func(t *testing.T) {
			f := newReplacementFixture(t)
			timeout := f.client.receiveBuffer.receiveBufferSettings.SetBackSequenceTimeout
			older, head := NewId(), NewId()
			f.requireOffered("the head", head, 0, "head", "head")
			for number := range uint64(6) {
				f.requireOffered("the older sequence", older, 0, "older")
				time.Sleep(timeout)
				f.resent(NewId(), head, number+1, nack, "head")
			}
			f.requireOffered("the older sequence's last copy", older, 0, "older")
		})
	}
}

// One client's processes seal under keys of their own, renew them while they run, and open every sequence with a Pack in
// plaintext, as a handshake is; each runs on a clock of its own; and the wire loses, holds and repeats their Packs in any
// order and at any time, while the listener forgets the lane now and then. No sealed Pack is delivered twice, none is
// acknowledged that was not delivered, and once the wire is quiet the live process is heard.
func TestReceiveBufferDeliversSealedPacksOnceUnderAnyOrder(t *testing.T) {
	assertMessagePoolOwnership(t)
	settings := DefaultClientSettings().ReceiveBufferSettings
	type sentPack struct {
		sequenceId Id
		number     uint64
		head       bool
		// nil for one in plaintext
		key     *sequenceCipher
		payload string
	}
	for seed := range uint64(80) {
		synctest.Test(t, func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 67))
			f := newReplacementFixture(t, func(s *ClientSettings) {
				s.EncryptionSettings.Mode = EncryptionModeOpportunistic
			})
			session := newReplacementSession(f)
			var clockAhead time.Duration
			var key *sequenceCipher
			var sequenceId Id
			sequenceCount, number := 0, uint64(0)
			sent := []sentPack{}
			sentByMessageId := map[Id]sentPack{}
			deliveredCounts := map[string]int{}
			trace := []string{}
			name := func(sequence int, number uint64) string { return fmt.Sprintf("sequence %d pack %d", sequence, number) }
			open := func() {
				sequenceId = newIdAhead(clockAhead)
				sequenceCount += 1
				number = 0
				trace = append(trace, fmt.Sprintf("open %d ahead %s", sequenceCount, clockAhead))
			}
			offer := func(pack sentPack) bool {
				f.sealedUnder = nil
				if pack.key != nil {
					if !slices.Contains(session.keys[max(0, len(session.keys)-2):], pack.key) {
						// nothing opens it any longer
						return false
					}
					f.sealedUnder = pack.key.receivedLanes
				}
				messageId := offeredMessageId(pack.sequenceId, pack.number)
				sentByMessageId[messageId] = pack
				got := f.sent(messageId, pack.sequenceId, pack.number, pack.head, false, pack.payload)
				trace = append(trace, fmt.Sprintf("offer %s: %q", pack.payload, got))
				for _, payload := range got {
					deliveredCounts[payload] += 1
				}
				for _, other := range sent {
					if other.key != nil && 1 < deliveredCounts[other.payload] {
						t.Fatalf("seed %d: %q was delivered twice: %q", seed, other.payload, trace)
					}
				}
				for _, ack := range f.takeAcks() {
					acked, ok := sentByMessageId[ack.messageId]
					if !ok || ack.selective || ack.contractMissing {
						continue
					}
					for _, other := range sent {
						if other.sequenceId == acked.sequenceId && other.number <= acked.number && deliveredCounts[other.payload] == 0 {
							t.Fatalf("seed %d: %q was acknowledged by %q and not delivered: %q", seed, other.payload, acked.payload, trace)
						}
					}
				}
				return 0 < len(got)
			}
			next := func() sentPack {
				// a head where everything before it was delivered, so acknowledged
				pack := sentPack{sequenceId, number, number == 0 || 0 < deliveredCounts[name(sequenceCount, number-1)], key, name(sequenceCount, number)}
				if number == 0 {
					pack.key = nil
				}
				number += 1
				sent = append(sent, pack)
				return pack
			}
			key = session.renew()
			open()
			for range 250 {
				switch action := random.IntN(24); {
				case action < 1:
					// the client restarts, its clock put ahead, back or right
					clockAhead = time.Duration(random.IntN(9)-4) * time.Hour
					key = session.renew()
					open()
				case action < 3:
					open()
				case action < 4:
					key = session.renew()
				case action < 5:
					f.forgetLane()
					trace = append(trace, "forget")
				case action < 14:
					if pack := next(); random.IntN(4) != 0 {
						offer(pack)
					}
				case action < 20 && 0 < len(sent):
					offer(sent[random.IntN(len(sent))])
				default:
					wait := []time.Duration{50 * time.Millisecond, settings.SetBackSequenceTimeout, 10 * time.Second, settings.IdleTimeout + time.Second}[random.IntN(4)]
					time.Sleep(wait)
					synctest.Wait()
					trace = append(trace, "wait "+wait.String())
				}
			}
			clockAhead, key = 0, session.renew()
			open()
			opening, sealed := next(), next()
			opening.head, sealed.head = true, false
			heard := offer(opening)
			// the lane may not tell the client's ids from the ones before, and then waits for its head's end
			for _, wait := range []time.Duration{settings.SetBackSequenceTimeout, settings.GapTimeout + settings.IdleTimeout, settings.SetBackSequenceTimeout} {
				if !heard {
					time.Sleep(wait)
					synctest.Wait()
					heard = offer(opening)
				}
			}
			if !heard || !offer(sealed) {
				t.Fatalf("seed %d: the live process was not heard: %q", seed, trace)
			}
		})
	}
}
