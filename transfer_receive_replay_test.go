package connect

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// Packs of sequences that have ended, which may come again late, in any order and more than once: a Pack is delivered
// once, and a client is heard again within a bounded time, whatever its clock did.

// An id as a process draws it whose clock reads ahead of this one's.
func newIdAhead(ahead time.Duration) Id {
	id := NewId()
	ms := uint64(0)
	for i := range 6 {
		ms = ms<<8 | uint64(id[i])
	}
	ms += uint64(int64(ahead / time.Millisecond))
	for i := range 6 {
		id[5-i] = byte(ms >> (8 * i))
	}
	return id
}

// Fails unless the buffer delivers payload for sequenceId's Pack number, sent as a head: a sender that had all before it
// acknowledged goes on so after a pause.
func (self *replacementFixture) requireGoesOn(what string, sequenceId Id, number uint64, payload string) {
	self.t.Helper()
	if got := self.sent(offeredMessageId(sequenceId, number), sequenceId, number, true, false, payload); !slices.Equal(got, []string{payload}) {
		self.t.Fatalf("%s delivered %q, want %q", what, got, payload)
	}
}

// A sequence ended by its idle timeout goes on where it was: what it delivered is acknowledged again and not delivered
// again, and its sender's next Pack is delivered.
func TestReceiveBufferDeliversNoPackOfAnEndedSequenceAgain(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		sequenceId := NewId()
		payload := func(number uint64) string { return fmt.Sprintf("pack-%d", number) }
		for number := range uint64(3) {
			f.requireOffered("the sequence", sequenceId, number, payload(number), payload(number))
		}
		for next := uint64(3); next < 6; next += 1 {
			time.Sleep(DefaultClientSettings().ReceiveBufferSettings.IdleTimeout + time.Second)
			synctest.Wait()
			if f.sequence(sequenceId) != nil {
				t.Fatal("a silent sequence did not end by its idle timeout")
			}
			f.takeAcks()
			for number := range next {
				f.requireOffered("a replay of the ended sequence", sequenceId, number, payload(number))
			}
			if acks := f.takeAcks(); len(acks) == 0 || acks[len(acks)-1].selective {
				t.Fatalf("a Pack whose acknowledgement was lost is not acknowledged again: %+v", acks)
			}
			f.requireGoesOn("the sender's next Pack", sequenceId, next, payload(next))
			f.requireOffered("a replay of the first Pack", sequenceId, 0, payload(0))
		}
	})
}

// A process on a clock ahead went silent, and its lane was empty when the client came back with older ids. One old Pack of
// that process reads newer than all the client sends now, and neither is delivered nor takes the lane from it.
func TestReceiveBufferKeepsTheLaneFromAReplayThatReadsNewer(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		restarted, ahead := NewId(), NewId()
		f.requireOffered("the process ahead", ahead, 0, "ahead-0", "ahead-0")
		time.Sleep(DefaultClientSettings().ReceiveBufferSettings.IdleTimeout + time.Second)
		synctest.Wait()
		f.requireOffered("the restarted client", restarted, 0, "restarted-0", "restarted-0")
		f.requireOffered("a replay of the process ahead", ahead, 0, "ahead-0")
		f.requireOffered("the restarted client's next Pack", restarted, 1, "restarted-1", "restarted-1")
	})
}

// A lane that can no longer tell the restarted client's ids from the dead process's, because that one opened more than it
// keeps or because the lane was forgotten, hears the client once the dead process's sequence has ended. Its immediate
// receipts, which outlive that sequence, do not keep the client out until its clock passes the dead process's.
func TestReceiveBufferHearsARestartedClientItsLaneCannotTell(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, forgotten := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := newReplacementFixture(t)
			buffer := f.client.receiveBuffer
			settings := DefaultClientSettings().ReceiveBufferSettings
			restarted, next := NewId(), NewId()
			var dead Id
			for range settings.SupersededSequenceCount + 2 {
				dead = NewId()
				f.requireOffered("the dead process", dead, 0, "dead", "dead")
			}
			headKey := receiveSequenceHeadKey{Source: f.source, EncryptionRole: sequenceTlsRoleServer}
			func() {
				buffer.mutex.Lock()
				defer buffer.mutex.Unlock()
				buffer.immediateHistories = map[receiveSequenceHeadKey]*receiveImmediateHistory{headKey: {sequenceId: dead, maxRanges: 1}}
				if forgotten {
					buffer.forgetLaneSequencesWithLock(headKey)
				}
			}()
			for range 3 {
				f.requireOffered("the restarted client before the dead sequence ended", restarted, 0, "restarted")
				time.Sleep(settings.SetBackSequenceTimeout)
			}
			time.Sleep(settings.IdleTimeout)
			synctest.Wait()

			f.requireOffered("the restarted client's first copy", restarted, 0, "restarted")
			time.Sleep(settings.SetBackSequenceTimeout)
			f.requireOffered("the same Pack again", restarted, 0, "restarted", "restarted")
			time.Sleep(settings.IdleTimeout + time.Second)
			synctest.Wait()
			f.requireReplayRefused("the dead process's sequence", dead, "dead")
			f.requireOffered("the restarted client's next sequence", next, 0, "next", "next")
		})
	}
}

// One client whose clock is years ahead is forgotten among many. The others' lanes still tell what they never heard.
func TestReceiveBufferForgetsAClockAheadForItsOwnLaneOnly(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		settings := f.client.receiveBuffer.receiveBufferSettings
		settings.SupersededSequenceLaneCount = 1
		other := f.source
		f.source = SourceId(NewId())
		f.client.ContractManager().AddNoContractPeer(f.source.SourceId)
		f.requireOffered("the client ahead", newIdAhead(10*365*24*time.Hour), 0, "ahead", "ahead")

		f.source = other
		f.requireOffered("another client", newIdAhead(time.Hour), 0, "dead", "dead")
		restarted := NewId()
		f.requireOffered("the other client restarted", restarted, 0, "restarted")
		time.Sleep(settings.SetBackSequenceTimeout)
		f.requireOffered("the same Pack again", restarted, 0, "restarted", "restarted")
	})
}

// One key is of one process, whose ids only go up. So for as long as the key opens anything, no sequence that it opened
// before the lane's latest delivers again, however many came after it, whether the lane is empty or was forgotten; and one
// whose Packs all come late does not take the lane from the live one. A restarted client's comes under another key.
func TestReceiveBufferTakesNothingItsKeyWentPast(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		f.sealedUnder = &sealedLanes{}
		buffer := f.client.receiveBuffer
		settings := buffer.receiveBufferSettings
		restarted, late := NewId(), NewId()
		sequenceIds := []Id{}
		for i := range settings.SupersededSequenceCount + 4 {
			sequenceIds = append(sequenceIds, NewId())
			f.requireOffered("a sequence", sequenceIds[i], 0, "past", "past")
		}
		live := sequenceIds[len(sequenceIds)-1]
		f.requireReplayRefused("a sequence that comes late as a whole", late, "late")
		f.requireOffered("the live sequence's next Pack", live, 1, "live", "live")

		for range 2 {
			time.Sleep(settings.IdleTimeout + time.Second)
			synctest.Wait()
			for _, sequenceId := range sequenceIds {
				f.requireOffered("a replay on an empty lane", sequenceId, 0, "past")
			}
			f.requireReplayRefused("a sequence that comes late as a whole", late, "late")
			func() {
				buffer.mutex.Lock()
				defer buffer.mutex.Unlock()
				buffer.forgetLaneSequencesWithLock(receiveSequenceHeadKey{Source: f.source, EncryptionRole: sequenceTlsRoleServer})
			}()
		}
		f.requireGoesOn("the live sequence after its lane was forgotten", live, 2, "live")

		f.sealedUnder = &sealedLanes{}
		f.requireOffered("the restarted client", restarted, 0, "restarted")
		time.Sleep(settings.IdleTimeout + settings.SetBackSequenceTimeout)
		synctest.Wait()
		f.requireOffered("the restarted client again", restarted, 0, "restarted", "restarted")
	})
}

// Two send sequences of one process share a lane where an old peer's Packs do not tell them apart, and take turns on it.
// Each goes on where it was once the other's has ended, though the key they share opened the later one since.
func TestReceiveBufferLetsTwoSequencesOfOneKeyTakeTurns(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReplacementFixture(t)
		f.sealedUnder = &sealedLanes{}
		sequenceIds := []Id{NewId(), NewId()}
		for number := range uint64(4) {
			for i, sequenceId := range sequenceIds {
				payload := fmt.Sprintf("sequence %d pack %d", i, number)
				f.requireGoesOn("the sequence whose turn it is", sequenceId, number, payload)
				ended := func() {
					time.Sleep(DefaultClientSettings().ReceiveBufferSettings.IdleTimeout + time.Second)
					synctest.Wait()
				}
				ended()
				f.requireOffered("a replay of it", sequenceId, number, payload)
				ended()
			}
		}
	})
}

// A key remembers no more lanes than its bound, and the lanes past it are as without it.
func TestSealedLanesStayWithinTheirBound(t *testing.T) {
	sealed := &sealedLanes{}
	earlier, later := &laneSequence{sequenceId: NewId()}, &laneSequence{sequenceId: NewId()}
	for lane := range uint32(5) {
		sealed.note(receiveSequenceHeadKey{LogicalLane: lane}, later, 3)
		sealed.note(receiveSequenceHeadKey{LogicalLane: lane}, earlier, 3)
	}
	for lane := range uint32(5) {
		key := receiveSequenceHeadKey{LogicalLane: lane}
		if got, want := sealed.wentPast(key, earlier.sequenceId), lane < 3; got != want || sealed.wentPast(key, later.sequenceId) {
			t.Errorf("lane %d: the key went past its earlier sequence: %t, want %t", lane, got, want)
		}
	}
	if len(sealed.latest) != 3 {
		t.Errorf("the key remembers %d lanes", len(sealed.latest))
	}
}

// The records of an ended sequence come again under a key that still opens them. The listener delivers none of them,
// whether it knows the sequence by its lane or, with no lane kept, by the key alone.
func TestEndedSealedSequenceIsDeliveredOnce(t *testing.T) {
	for _, laneCount := range []int{DefaultReceiveBufferSettings().SupersededSequenceLaneCount, 0} {
		ownedTestWireSynctest(t, func(t *testing.T) {
			p := newKeptBacklogWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, s *ClientSettings) {
				// the sessions outlast the receive sequences
				s.SendBufferSettings.IdleTimeout = time.Hour
				s.ReceiveBufferSettings.SupersededSequenceLaneCount = laneCount
			})
			defer p.close()
			carried := p.keepCarried()
			p.requireReaches(0, "once")
			p.awaitSilence()
			p.carryAgain(carried())
			if got := p.deliveries(1); !slices.Equal(got, []string{"once"}) {
				t.Fatalf("with %d lanes kept, the listener was delivered %q", laneCount, got)
			}
			p.requireReaches(0, "after")
			if got := p.deliveries(1); !slices.Equal(got, []string{"once", "after"}) {
				t.Fatalf("with %d lanes kept, the listener was delivered %q", laneCount, got)
			}
		})
	}
}

// One client's processes, each on a clock of its own, open sequences on one lane, and their Packs are lost, late and
// repeated in any order and at any time. No Pack is delivered twice, and once that ends the live process's next
// sequence is heard by the second copy of its first Pack.
func TestReceiveBufferDeliversOnceUnderAnyOrderOfPacks(t *testing.T) {
	assertMessagePoolOwnership(t)
	settings := DefaultClientSettings().ReceiveBufferSettings
	type sentPack struct {
		sequenceId Id
		number     uint64
		head       bool
		payload    string
	}
	for seed := range uint64(60) {
		synctest.Test(t, func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 61))
			f := newReplacementFixture(t)
			var clockAhead time.Duration
			var sequenceId Id
			sequenceCount, number := 0, uint64(0)
			sent := []sentPack{}
			deliveredCounts := map[string]int{}
			trace := []string{}
			open := func() {
				sequenceId = newIdAhead(clockAhead)
				sequenceCount += 1
				number = 0
				trace = append(trace, fmt.Sprintf("open %d ahead %s", sequenceCount, clockAhead))
			}
			took := func(what string, got []string) bool {
				trace = append(trace, fmt.Sprintf("%s: %q", what, got))
				for _, payload := range got {
					deliveredCounts[payload] += 1
					if payload != "datagram" && 1 < deliveredCounts[payload] {
						t.Fatalf("seed %d: %q was delivered twice: %q", seed, payload, trace)
					}
				}
				return 0 < len(got)
			}
			offer := func(pack sentPack) bool {
				return took("offer "+pack.payload, f.sent(offeredMessageId(pack.sequenceId, pack.number), pack.sequenceId, pack.number, pack.head, false, pack.payload))
			}
			open()
			for range 200 {
				switch action := random.IntN(20); {
				case action < 1 && sequenceCount < settings.SupersededSequenceCount:
					// the client restarts, its clock put ahead, back or right
					clockAhead = time.Duration(random.IntN(9)-4) * time.Hour
					open()
				case action < 2 && sequenceCount < settings.SupersededSequenceCount:
					open()
				case action < 10:
					// a head where everything before it was delivered, so acknowledged
					head := number == 0 || 0 < deliveredCounts[fmt.Sprintf("sequence %d pack %d", sequenceCount, number-1)]
					pack := sentPack{sequenceId, number, head, fmt.Sprintf("sequence %d pack %d", sequenceCount, number)}
					number += 1
					sent = append(sent, pack)
					if random.IntN(4) != 0 {
						offer(pack)
					}
				case action < 16 && 0 < len(sent):
					offer(sent[random.IntN(len(sent))])
				case action < 17:
					took("datagram", f.resent(NewId(), sequenceId, 0, true, "datagram"))
				default:
					wait := []time.Duration{50 * time.Millisecond, settings.SetBackSequenceTimeout, 10 * time.Second, settings.IdleTimeout + time.Second}[random.IntN(4)]
					time.Sleep(wait)
					synctest.Wait()
					trace = append(trace, "wait "+wait.String())
				}
			}
			open()
			last := sentPack{sequenceId, 0, true, "the last sequence"}
			first := offer(last)
			time.Sleep(settings.SetBackSequenceTimeout)
			if !offer(last) && !first {
				t.Fatalf("seed %d: the live process's next sequence was not heard: %q", seed, trace)
			}
		})
	}
}
