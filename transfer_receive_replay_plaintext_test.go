package connect

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// Between two clients that require encryption, a Pack in plaintext says nothing of the sealed ones: not which numbers were
// delivered, not on which lane they come, and not whether their sequence was taken up again.

// A Pack was delivered ahead of its order, so the lane's receipts are kept for the worker that takes the sequence up again.
// The number of an empty Pack in plaintext is no receipt of a sealed one: what the sender goes on with, once the sequence
// ended for its silence, is delivered before it is acknowledged.
func TestReceiveBufferGoesOnFromNoNumberInPlaintext(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t, func(s *ClientSettings) {
			s.EncryptionSettings.Mode = EncryptionModeRequired
		})
		settings := f.client.receiveBuffer.receiveBufferSettings
		key, sequenceId := &sealedLanes{}, NewId()
		f.sealedUnder = key
		f.requireOffered("the sequence", sequenceId, 0, "sealed-0", "sealed-0")
		if got := f.offeredImmediately(sequenceId, 2, "sealed-2"); !slices.Equal(got, []string{"sealed-2"}) {
			t.Fatalf("a Pack ahead of its order delivered %q", got)
		}
		f.sealedUnder = nil
		f.sent(NewId(), sequenceId, 1000, true, false, "stray")
		time.Sleep(settings.GapTimeout + settings.IdleTimeout)
		synctest.Wait()
		if f.sequence(sequenceId) != nil {
			t.Fatal("the silent sequence did not end")
		}
		f.sealedUnder = key
		f.requireGoesOn("the sender's next Pack", sequenceId, 1, "sealed-1")
		if got := f.offeredImmediately(sequenceId, 2, "sealed-2"); len(got) != 0 {
			t.Fatalf("the Pack that was ahead of its order was delivered again: %q", got)
		}
		f.requireGoesOn("the Pack after both", sequenceId, 3, "sealed-3")
	})
}

// A client's sealed Packs name their lane themselves, whatever lane the first Pack of its handshake came on. Once their
// sequence has ended all of them come again, and nothing is delivered twice, whether the Pack on the other lane opened the
// sequence first or took it up again.
func TestReceiveBufferTakesSealedPacksOnTheirOwnLane(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, first := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			f := newReplacementFixture(t, func(s *ClientSettings) {
				s.EncryptionSettings.Mode = EncryptionModeRequired
			})
			session := newReplacementSession(f)
			key, sequenceId := session.renew().receivedLanes, NewId()
			ended := func() {
				time.Sleep(f.client.receiveBuffer.receiveBufferSettings.IdleTimeout + time.Second)
				synctest.Wait()
			}
			otherLane := func() {
				f.sealedUnder = nil
				f.handOff(&protocol.Pack{
					MessageId: NewId().Bytes(), SequenceId: sequenceId.Bytes(), Head: true, ForceStream: true,
				}, 1, "a stray Pack on another lane")
				synctest.Wait()
				f.sealedUnder = key
			}
			// a sender sends again until it is acknowledged
			delivered := func(number uint64, payload string) {
				for range 3 {
					if got := f.sent(offeredMessageId(sequenceId, number), sequenceId, number, true, false, payload); slices.Equal(got, []string{payload}) {
						return
					}
				}
				t.Fatalf("copy first %t: %q was not delivered", first, payload)
			}
			if first {
				otherLane()
			}
			f.sealedUnder = key
			delivered(1, "sealed-1")
			ended()
			if !first {
				otherLane()
			}
			for range 2 {
				f.requireOffered("a copy of a sealed Pack", sequenceId, 1, "sealed-1")
			}
			delivered(2, "sealed-2")
			ended()
			for number := range uint64(2) {
				f.requireOffered("a copy of a sealed Pack", sequenceId, number+1, fmt.Sprintf("sealed-%d", number+1))
			}
		})
	}
}

// A worker that goes past a sealed Pack which waits for the one before it drops that Pack and does not acknowledge it: its
// sender has no receipt that reaches it, and this one would be the first.
func TestReceiveBufferAcknowledgesNoSealedPackThatPlaintextOvertook(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t, func(s *ClientSettings) {
			s.EncryptionSettings.Mode = EncryptionModeRequired
		})
		f.sealedUnder = &sealedLanes{}
		sequenceId := NewId()
		f.requireOffered("the sequence", sequenceId, 0, "sealed-0", "sealed-0")
		f.requireOffered("a Pack that waits for the one before it", sequenceId, 2, "sealed-2")
		f.takeAcks()
		// as the worker does with what waited, before the receipt of the Pack that went past it is out
		sequence := f.sequence(sequenceId)
		for number, want := range map[uint64]bool{0: true, 2: false} {
			messageId := offeredMessageId(sequenceId, number)
			sequence.sendDeliveredDuplicateAck(number, messageId, sequenceTag{}, false, TransportTypeH1)
			synctest.Wait()
			acks := f.takeAcks()
			got := slices.ContainsFunc(acks, func(ack replacementFixtureAck) bool { return ack.messageId == messageId && !ack.selective })
			if got != want {
				t.Fatalf("Pack %d is acknowledged %t, want %t: %+v", number, got, want, acks)
			}
		}
	})
}

// A client restarts, and the answers to its first handshake are lost. Once the sequence has ended for its silence the wire
// carries everything. The client's next handshake comes on the same sequence: it is read whatever numbers came in plaintext
// before it, and the message that waited for it arrives.
func TestHandshakeIsReadWhateverNumbersCameBefore(t *testing.T) {
	// how far each Pack in between is ahead of the first handshake Pack
	for _, ahead := range [][]uint64{{1000}, {1, 2, 3, 4}} {
		requireHandshakeBehindNumbersInPlaintext(t, ahead)
	}
}

func requireHandshakeBehindNumbersInPlaintext(t *testing.T, ahead []uint64) {
	t.Helper()
	ownedTestWireSynctest(t, func(t *testing.T) {
		pair := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, settings *ClientSettings) {
			settings.SendBufferSettings.IdleTimeout = 5 * time.Minute
		})
		defer pair.close()
		pair.send("before the restart")
		pair.await("the first message", func() bool { return len(pair.deliveries(1)) == 1 })
		if err := pair.clients[0].CloseAndWait(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		var hello []byte
		stray := false
		pair.setWirePolicy(func(side int, wire []byte) bool {
			if side == 0 {
				if hello == nil && tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake) != nil {
					hello = slices.Clone(wire)
				}
				return true
			}
			pack, sealed := tlsWireContents(wire)
			// the receipt of the ClientHello alone
			return !stray && pack == nil && sealed == nil
		})
		pair.start(0)
		pair.send("after the restart")
		pair.await("the ClientHello", func() bool { return hello != nil })
		time.Sleep(time.Second)
		synctest.Wait()
		pack, _ := tlsWireContents(hello)
		pair.wireLock.Lock()
		stray = true
		pair.wireLock.Unlock()
		for _, n := range ahead {
			wire, err := proto.Marshal(&protocol.TransferFrame{
				TransferPath: sendTransferPath(pair.ids[0], DestinationId(pair.ids[1])).ToProtobuf(),
				Pack:         &protocol.Pack{MessageId: NewId().Bytes(), SequenceId: pack.SequenceId, SequenceNumber: pack.SequenceNumber + n, Head: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			pair.in[1] <- MessagePoolCopy(wire)
		}
		buffer := pair.clients[1].receiveBuffer
		time.Sleep(buffer.receiveBufferSettings.IdleTimeout + time.Second)
		synctest.Wait()
		buffer.mutex.Lock()
		live := len(buffer.receiveSequences)
		buffer.mutex.Unlock()
		if live != 0 {
			t.Fatal("the silent sequence did not end")
		}
		pair.setWirePolicy(nil)
		settings := pair.clients[0].settings.EncryptionSettings
		time.Sleep(settings.TlsTimeout + settings.TlsInitialRetryInterval + settings.TlsInitialRetryStagger)
		synctest.Wait()
		if got := pair.deliveries(1); !slices.Equal(got, []string{"before the restart", "after the restart"}) {
			t.Fatalf("with Packs %v ahead the restarted client delivered %q", ahead, got)
		}
	})
}

// As the run under any order, for a session that must seal, with Packs in plaintext between the sealed ones: in any
// sequence or in none, under any number, as a head or not, on the client's lane or another. Some of the client's Packs are
// delivered ahead of their order. No sealed Pack is delivered twice, and none is acknowledged that was not delivered, but
// for one before the last that was delivered: the receipts are cumulative.
func TestReceiveBufferDeliversSealedPacksOnceBesidePlaintextOnes(t *testing.T) {
	assertMessagePoolOwnership(t)
	settings := DefaultClientSettings().ReceiveBufferSettings
	type sentPack struct {
		messageId  Id
		sequenceId Id
		number     uint64
		head       bool
		nack       bool
		// which process of the client sent it, and on which of all sequences
		process, sequence int
		// nil for one in plaintext
		key                *sequenceCipher
		deliverImmediately bool
		forceStream        bool
		payload            string
	}
	for seed := range uint64(300) {
		synctest.Test(t, func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 71))
			strays := seed%4 != 0
			f := newReplacementFixture(t, func(s *ClientSettings) {
				s.EncryptionSettings.Mode = EncryptionModeRequired
			})
			session := newReplacementSession(f)
			var clockAhead time.Duration
			var key *sequenceCipher
			var sequenceId Id
			forceStream := false
			process, sequenceCount, forgottenCount, number := 0, 0, 0, uint64(0)
			sent, sequenceIds := []sentPack{}, []Id{}
			sentByMessageId := map[Id]sentPack{}
			// the last sequence that the client opened on each of its lanes
			laneSequences := map[bool]int{}
			deliveredCounts := map[string]int{}
			trace := []string{}
			open := func() {
				sequenceId = newIdAhead(clockAhead)
				sequenceIds = append(sequenceIds, sequenceId)
				sequenceCount += 1
				number, forceStream = 0, random.IntN(4) == 0
				laneSequences[forceStream] = sequenceCount
				trace = append(trace, fmt.Sprintf("open %d ahead %s other lane %t", sequenceCount, clockAhead, forceStream))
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
				// Packs delivered ahead of their order leave a hole, and once that is older than the gap timeout, a worker
				// that takes the sequence up again can close before it has the Pack that opened it. That one is lost.
				lost := f.tryHandOff(&protocol.Pack{
					MessageId:          pack.messageId.Bytes(),
					SequenceId:         pack.sequenceId.Bytes(),
					SequenceNumber:     pack.number,
					Head:               pack.head,
					Nack:               pack.nack,
					ForceStream:        pack.forceStream,
					DeliverImmediately: pack.deliverImmediately,
					Frames: []*protocol.Frame{{
						MessageType:  protocol.MessageType_IpIpPacketToProvider,
						MessageBytes: MessagePoolCopy([]byte(pack.payload)),
					}},
				}, ByteCount(len(pack.payload)), "\""+pack.payload+"\"")
				synctest.Wait()
				got := f.takeDelivered()
				trace = append(trace, fmt.Sprintf("offer %s: %q", pack.payload, got))
				if lost != nil {
					trace = append(trace, "lost: "+lost.Error())
				}
				for _, payload := range got {
					deliveredCounts[payload] += 1
					if 1 < deliveredCounts[payload] {
						t.Fatalf("seed %d: %q was delivered twice: %q", seed, payload, trace)
					}
				}
				for _, ack := range f.takeAcks() {
					acked, ok := sentByMessageId[ack.messageId]
					if !ok || ack.selective || ack.contractMissing {
						continue
					}
					last := uint64(0)
					for _, other := range sent {
						if other.sequenceId == acked.sequenceId && other.key != nil && 0 < deliveredCounts[other.payload] {
							last = max(last, other.number)
						}
					}
					for _, other := range sent {
						if other.sequenceId == acked.sequenceId && other.number <= acked.number && other.key != nil && deliveredCounts[other.payload] == 0 &&
							(!strays || last < other.number) {
							t.Fatalf("seed %d: %q was acknowledged by %q and not delivered: %q", seed, other.payload, acked.payload, trace)
						}
					}
				}
				return 0 < len(got)
			}
			next := func() sentPack {
				payload := fmt.Sprintf("sequence %d pack %d", sequenceCount, number)
				pack := sentPack{messageId: offeredMessageId(sequenceId, number), sequenceId: sequenceId, number: number, head: true, process: process, sequence: sequenceCount, key: key, forceStream: forceStream, payload: payload}
				if number == 0 {
					pack.key = nil
				} else if random.IntN(4) == 0 {
					pack.deliverImmediately = true
					pack.messageId = immediateMessageId(f.source.SourceId, sequenceId, number)
				}
				for _, before := range sent {
					// a head where everything before it was delivered, so acknowledged
					if before.sequenceId == sequenceId && before.key != nil && deliveredCounts[before.payload] == 0 {
						pack.head = false
					}
				}
				number += 1
				sent = append(sent, pack)
				sentByMessageId[pack.messageId] = pack
				return pack
			}
			offerStray := func() {
				stray := sentPack{messageId: NewId(), sequenceId: sequenceIds[random.IntN(len(sequenceIds))], head: random.IntN(2) == 0, nack: random.IntN(8) == 0, forceStream: random.IntN(4) == 0}
				if random.IntN(8) == 0 {
					// a sequence that no client opened
					stray.sequenceId = newIdAhead(time.Duration(random.IntN(5)-2) * time.Hour)
				}
				stray.number = uint64(random.IntN(6))
				if random.IntN(3) == 0 {
					stray.number = number + uint64(random.IntN(100))
				}
				stray.payload = fmt.Sprintf("stray pack %d of %s head %t nack %t other lane %t", stray.number, stray.sequenceId, stray.head, stray.nack, stray.forceStream)
				offer(stray)
			}
			key = session.renew()
			open()
			for range 250 {
				switch action := random.IntN(28); {
				case action < 1:
					// the client restarts, its clock put ahead, back or right
					clockAhead = time.Duration(random.IntN(9)-4) * time.Hour
					key = session.renew()
					process += 1
					open()
				case action < 3:
					open()
				case action < 4:
					key = session.renew()
				case action < 5:
					f.forgetLane()
					forgottenCount = sequenceCount
					trace = append(trace, "forget")
				case action < 14:
					if pack := next(); random.IntN(4) != 0 {
						offer(pack)
					}
				case action < 20 && 0 < len(sent):
					// a late copy, or one that its sender sends again, sealed under the key it has now
					pack := sent[random.IntN(len(sent))]
					if pack.key != nil && pack.process == process && pack.sequence == laneSequences[pack.forceStream] && random.IntN(2) == 0 &&
						(forgottenCount < pack.sequence || slices.Contains(session.keys[max(0, len(session.keys)-2):], pack.key)) {
						// a sender closes a sequence before it opens the next of the lane. The lane or one of the two keys
						// that open anything knows this one; past both, nothing does
						pack.key = key
					}
					offer(pack)
				case action < 24:
					if strays {
						offerStray()
					}
				default:
					wait := []time.Duration{50 * time.Millisecond, settings.SetBackSequenceTimeout, 10 * time.Second, settings.IdleTimeout + time.Second}[random.IntN(4)]
					time.Sleep(wait)
					synctest.Wait()
					trace = append(trace, "wait "+wait.String())
				}
			}
			if strays {
				return
			}
			clockAhead, key = 0, session.renew()
			process += 1
			open()
			opening, sealed := next(), next()
			opening.head, sealed.head = true, false
			// the lane may not tell the client's ids from the ones before, and then waits for its head's end
			for _, wait := range []time.Duration{0, settings.SetBackSequenceTimeout, settings.GapTimeout + settings.IdleTimeout, settings.SetBackSequenceTimeout} {
				time.Sleep(wait)
				synctest.Wait()
				offer(opening)
				if f.sequence(sequenceId) != nil {
					break
				}
			}
			if !offer(sealed) {
				t.Fatalf("seed %d: the live process was not heard: %q", seed, trace)
			}
		})
	}
}
