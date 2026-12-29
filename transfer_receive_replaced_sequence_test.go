package connect

// A newer sequence replaces the older one on its lane. The older one ends
// completely first, and the receive loop waits for neither: the newer one's
// first messages are kept until then.

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
	"google.golang.org/protobuf/proto"
)

// A receiver whose application holds its worker in the callback of "held"
// messages until release.
type replacedSequenceHarness struct {
	*closeSequencesHarness
	release  func()
	received []string
}

func newReplacedSequenceHarness(t *testing.T, configure ...func(*ClientSettings)) *replacedSequenceHarness {
	held := make(chan struct{})
	self := &replacedSequenceHarness{release: sync.OnceFunc(func() { close(held) })}
	self.closeSequencesHarness = newCloseSequencesHarness(t, configure...)
	// before the client is joined
	t.Cleanup(self.release)
	self.client.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			var message protocol.SimpleMessage
			if frame.MessageType != protocol.MessageType_TestSimpleMessage || proto.Unmarshal(frame.MessageBytes, &message) != nil {
				continue
			}
			self.stateLock.Lock()
			self.received = append(self.received, message.Content)
			self.stateLock.Unlock()
			if message.Content == "held" {
				<-held
			}
		}
	})
	return self
}

// Delivers one message as the shared receive loop does, which never waits.
func (self *replacedSequenceHarness) arrive(sender *closeSequencesSender, contractFrame *protocol.Frame, content string) ByteCount {
	self.t.Helper()
	receivePack := self.nextPack(sender, contractFrame, content)
	byteCount := receivePack.MessageByteCount
	start := time.Now()
	if success, err := self.client.receiveBuffer.Pack(receivePack, 0); err != nil || !success {
		self.t.Fatalf("%q was not taken: %t, %v", content, success, err)
	}
	if waited := time.Since(start); waited != 0 {
		self.t.Fatalf("the receive loop waited %s for %q", waited, content)
	}
	return byteCount
}

// As arrive, on another of the sender's lanes.
func (self *replacedSequenceHarness) arriveOnLane(lane uint32, sender *closeSequencesSender, contractFrame *protocol.Frame, content string) {
	self.t.Helper()
	receivePack := self.nextPack(sender, contractFrame, content)
	receivePack.Pack.LogicalLane = lane
	if success, err := self.client.receiveBuffer.Pack(receivePack, 0); err != nil || !success {
		self.t.Fatalf("%q was not taken: %t, %v", content, success, err)
	}
}

func (self *replacedSequenceHarness) nextPack(sender *closeSequencesSender, contractFrame *protocol.Frame, content string) *ReceivePack {
	frames := []*protocol.Frame{closeSequencesMessageFrame(content)}
	sequenceNumber := sender.sequenceNumber
	sender.sequenceNumber += 1
	return &ReceivePack{
		Source:     SourceId(sender.sourceId),
		SequenceId: sender.sequenceId,
		Pack: &protocol.Pack{
			MessageId:      NewId().Bytes(),
			SequenceId:     sender.sequenceId.Bytes(),
			SequenceNumber: sequenceNumber,
			Head:           sequenceNumber == 0,
			Frames:         frames,
			ContractFrame:  contractFrame,
		},
		ReceiveCallback:    self.client.receiveCallback,
		MessageByteCount:   MessageByteCount(frames),
		TransferFrameBytes: MessagePoolGet(1500),
		Unwrapped:          true,
		EncryptionRole:     sequenceTlsRoleServer,
	}
}

// A source opens a sequence on each of its first lanes, which the application
// holds, and then the next one there with as many messages as are kept.
func (self *replacedSequenceHarness) reopen(sourceId Id, lanes uint32) {
	self.t.Helper()
	for lane := range lanes {
		old := &closeSequencesSender{sourceId: sourceId, sequenceId: NewId()}
		_, contractFrame := self.newReceiveContract(sourceId)
		self.arriveOnLane(lane, old, contractFrame, "held")
		synctest.Wait()
		next := old.reopened()
		_, nextContractFrame := self.newReceiveContract(sourceId)
		self.arriveOnLane(lane, next, nextContractFrame, "new")
		for range self.client.settings.ReceiveBufferSettings.SuccessorPackMaxCount - 1 {
			self.arriveOnLane(lane, next, nil, "new")
		}
	}
}

// The source's next sequence.
func (self *closeSequencesSender) reopened() *closeSequencesSender {
	return &closeSequencesSender{sourceId: self.sourceId, sequenceId: NewId()}
}

func (self *replacedSequenceHarness) requireReceived(want ...string) {
	self.t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !slices.Equal(self.received, want) {
		self.t.Fatalf("received %q, want %q", self.received, want)
	}
}

func (self *replacedSequenceHarness) keptPackCount() int {
	count, _ := keptSuccessorPacks(self.client.receiveBuffer, Id{})
	return count
}

// What a buffer keeps of one source, or of all for the zero id.
func keptSuccessorPacks(buffer *ReceiveBuffer, sourceId Id) (count int, byteCount ByteCount) {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	for headKey, successor := range buffer.receiveSuccessors {
		if sourceId == (Id{}) || headKey.Source.SourceId == sourceId {
			for _, kept := range successor.packs {
				count += 1
				byteCount += kept.byteCount
			}
		}
	}
	return count, byteCount
}

// The first messages of the newer sequence arrive without a resend, after the
// older one delivered its message and reported its contract, and each contract
// is charged once for what it carried.
func TestReplacedReceiveSequenceHandsOverTheFirstMessages(t *testing.T) {
	for _, sameContract := range []bool{true, false} {
		t.Run(fmt.Sprintf("same contract=%t", sameContract), func(t *testing.T) {
			MessagePoolReturn(MessagePoolGet(1))
			synctest.Test(t, func(t *testing.T) {
				h := newReplacedSequenceHarness(t)
				old := h.newSender()
				oldContractId, contractFrame := h.newReceiveContract(old.sourceId)
				oldByteCount := h.arrive(old, contractFrame, "held")
				synctest.Wait()

				next := old.reopened()
				nextContractId, nextContractFrame := oldContractId, proto.Clone(contractFrame).(*protocol.Frame)
				if !sameContract {
					nextContractId, nextContractFrame = h.newReceiveContract(old.sourceId)
				}
				nextByteCount := h.arrive(next, nextContractFrame, "new 0")
				nextByteCount += h.arrive(next, nil, "new 1")
				// the loop goes on with every other source
				other := h.newSender()
				_, otherContractFrame := h.newReceiveContract(other.sourceId)
				h.arrive(other, otherContractFrame, "other")
				synctest.Wait()
				h.requireReceived("held", "other")
				h.requireReports(oldContractId)

				h.release()
				synctest.Wait()
				h.requireReceived("held", "other", "new 0", "new 1")
				h.requireReports(oldContractId, closeSequencesReport{acked: uint64(oldByteCount), checkpoint: true})

				nextByteCount += h.arrive(next, nil, "new 2")
				h.closeSequences([]Id{nextContractId}, nil)
				synctest.Wait()
				h.requireReceived("held", "other", "new 0", "new 1", "new 2")
				final := closeSequencesReport{acked: uint64(nextByteCount)}
				if sameContract {
					h.requireReports(oldContractId, closeSequencesReport{acked: uint64(oldByteCount), checkpoint: true}, final)
				} else {
					h.requireReports(nextContractId, final)
				}
			})
		})
	}
}

// What is kept is only the newest sequence's, and a few of its messages.
func TestReplacedReceiveSequenceKeepsAFewMessagesOfTheNewest(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		h := newReplacedSequenceHarness(t)
		old := h.newSender()
		_, contractFrame := h.newReceiveContract(old.sourceId)
		h.arrive(old, contractFrame, "held")
		synctest.Wait()

		between, newest := old.reopened(), old.reopened()
		_, betweenContractFrame := h.newReceiveContract(old.sourceId)
		h.arrive(between, betweenContractFrame, "between 0")
		if h.keptPackCount() != 1 {
			t.Fatalf("%d messages kept, want 1", h.keptPackCount())
		}
		_, newestContractFrame := h.newReceiveContract(old.sourceId)
		h.arrive(newest, newestContractFrame, "newest 0")
		h.arrive(between, nil, "between 1")
		for i := range 8 {
			h.arrive(newest, nil, fmt.Sprintf("newest %d", 1+i))
		}
		if h.keptPackCount() != 4 {
			t.Fatalf("%d messages kept, want 4", h.keptPackCount())
		}
		h.release()
		synctest.Wait()
		h.requireReceived("held", "newest 0", "newest 1", "newest 2", "newest 3")
	})
}

// One peer keeps at most its share, whatever its lanes, and leaves room for
// the others. The clients of one device together keep at most the budget they
// share. It is all given back.
func TestReplacedReceiveSequenceKeepsWithinItsShares(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		shared := DefaultReceiveBufferSettings().SuccessorBudget
		configure := func(settings *ClientSettings) {
			settings.ReceiveBufferSettings.SuccessorBudget = shared
		}
		first, second := newReplacedSequenceHarness(t, configure), newReplacedSequenceHarness(t, configure)
		settings := first.client.settings.ReceiveBufferSettings
		requireNearly := func(byteCount ByteCount, most ByteCount) {
			t.Helper()
			if most < byteCount || byteCount <= most-most/8 {
				t.Fatalf("%d bytes kept, want nearly %d", byteCount, most)
			}
		}

		busy, other := NewId(), NewId()
		first.reopen(busy, 1+maxLogicalDataLaneCount)
		_, busyByteCount := keptSuccessorPacks(first.client.receiveBuffer, busy)
		requireNearly(busyByteCount, settings.SuccessorPeerMaxByteCount)
		first.reopen(other, 1)
		if count, _ := keptSuccessorPacks(first.client.receiveBuffer, other); count != settings.SuccessorPackMaxCount {
			t.Fatalf("%d messages of the other peer kept, want %d", count, settings.SuccessorPackMaxCount)
		}

		for range 20 {
			first.reopen(NewId(), 1)
			second.reopen(NewId(), 1)
		}
		_, firstByteCount := keptSuccessorPacks(first.client.receiveBuffer, Id{})
		_, secondByteCount := keptSuccessorPacks(second.client.receiveBuffer, Id{})
		if firstByteCount == 0 || secondByteCount == 0 || shared.UsedByteCount() != firstByteCount+secondByteCount {
			t.Fatalf("%d and %d bytes kept, %d of the shared budget used", firstByteCount, secondByteCount, shared.UsedByteCount())
		}
		requireNearly(firstByteCount+secondByteCount, shared.TotalByteCount())

		first.release()
		second.release()
		synctest.Wait()
		for _, h := range []*replacedSequenceHarness{first, second} {
			buffer := h.client.receiveBuffer
			buffer.mutex.Lock()
			lanes, peers := len(buffer.receiveSuccessors), len(buffer.receiveSuccessorPeerByteCounts)
			buffer.mutex.Unlock()
			if lanes != 0 || peers != 0 || shared.UsedByteCount() != 0 {
				t.Fatalf("%d lanes, %d peers and %d bytes left", lanes, peers, shared.UsedByteCount())
			}
		}
	})
}

// While one client of a device keeps all the shared budget allows, another
// keeps nothing: its message is lost to the switch, sent again and delivered
// once, as without a budget.
func TestReplacedReceiveSequenceWithoutRoomInTheSharedBudget(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		shared := DefaultReceiveBufferSettings().SuccessorBudget
		configure := func(settings *ClientSettings) {
			settings.ReceiveBufferSettings.SuccessorBudget = shared
		}
		full := newReplacedSequenceHarness(t, configure)
		full.reopen(NewId(), 1)
		shared.SetTotalByteCount(shared.UsedByteCount())
		p := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
			settings.EncryptionSettings.Mode = EncryptionModeOff
			configure(settings)
		})
		defer p.close()
		release := p.holdReceiver()
		defer release()
		p.send("held")
		synctest.Wait()
		p.restartSender()
		used := shared.UsedByteCount()
		again := p.send("again")
		synctest.Wait()
		if count, _ := keptSuccessorPacks(p.clients[1].receiveBuffer, Id{}); count != 0 || shared.UsedByteCount() != used {
			t.Fatalf("%d messages kept and %d bytes used, want none and %d", count, shared.UsedByteCount(), used)
		}
		start := time.Now()
		release()
		if err := p.waitResult("the message sent again", again); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited == 0 {
			t.Fatal("the message arrived without a resend")
		}
		if labels := p.deliveries(1); !slices.Equal(labels, []string{"held", "again"}) {
			t.Fatalf("delivered %q", labels)
		}
	})
}

// A client that closes while it keeps messages gives its part of the shared
// budget to the other clients.
func TestReplacedReceiveSequenceGivesItsShareBackOnClose(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		shared := DefaultReceiveBufferSettings().SuccessorBudget
		configure := func(settings *ClientSettings) {
			settings.ReceiveBufferSettings.SuccessorBudget = shared
		}
		closed, other := newReplacedSequenceHarness(t, configure), newReplacedSequenceHarness(t, configure)
		closed.reopen(NewId(), 1)
		shared.SetTotalByteCount(shared.UsedByteCount())
		other.reopen(NewId(), 1)
		if count := other.keptPackCount(); count != 0 {
			t.Fatalf("%d messages kept with no room", count)
		}

		closed.client.Cancel()
		closed.release()
		if err := closed.client.CloseAndWait(t.Context()); err != nil {
			t.Fatal(err)
		}
		if used := shared.UsedByteCount(); used != 0 {
			t.Fatalf("the closed client still holds %d bytes", used)
		}
		other.reopen(NewId(), 1)
		if count, byteCount := keptSuccessorPacks(other.client.receiveBuffer, Id{}); count == 0 || shared.UsedByteCount() != byteCount {
			t.Fatalf("%d messages of %d bytes kept, %d of the shared budget used", count, byteCount, shared.UsedByteCount())
		}
	})
}

// Other messages may use the whole receive memory while some are kept, and
// with none free no more is kept of those that need room.
func TestReplacedReceiveSequenceTakesNoRoomFromOtherMessages(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(1))
		h := newReplacedSequenceHarness(t, func(settings *ClientSettings) {
			settings.ReceiveBufferSettings.PackQueueBudget = budget
		})
		old := h.newSender()
		_, contractFrame := h.newReceiveContract(old.sourceId)
		h.arrive(old, contractFrame, "held")
		synctest.Wait()
		next := old.reopened()
		_, nextContractFrame := h.newReceiveContract(old.sourceId)
		h.arrive(next, nextContractFrame, "new 0")

		_, keptByteCount := keptSuccessorPacks(h.client.receiveBuffer, old.sourceId)
		if counted := budget.CountedByteCount(); keptByteCount <= 0 || counted != keptByteCount {
			t.Fatalf("%d bytes counted for %d kept", counted, keptByteCount)
		}
		if !budget.TryReserve(budget.TotalByteCount()) {
			t.Fatal("a kept message took room from another")
		}
		h.arrive(next, nil, "new 1")
		if h.keptPackCount() != 1 {
			t.Fatalf("%d messages kept with no memory free, want 1", h.keptPackCount())
		}
		budget.Release(budget.TotalByteCount())

		h.release()
		synctest.Wait()
		h.requireReceived("held", "new 0")
		if counted, used := budget.CountedByteCount(), budget.UsedByteCount(); counted != 0 || used != 0 {
			t.Fatalf("%d bytes counted and %d used, want none", counted, used)
		}
	})
}

// As above for messages that come with their claim on the receive memory: they
// give it up while they are kept, and need it again to be delivered. A message
// that does not get it is sent again.
func TestReplacedReceiveSequenceClaimsItsMemoryAtTheHandover(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%t", full), func(t *testing.T) {
			ownedTestWireSynctest(t, func(t *testing.T) {
				before := MessagePoolOutstandingCount()
				budget := NewTransferMemoryBudget(mib(1))
				p := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
					settings.EncryptionSettings.Mode = EncryptionModeOff
					if side == 1 {
						settings.ReceiveBufferSettings.ReceiveQueueBudget = budget
						settings.ReceiveBufferSettings.ReceiveQueueRetainedByteAccounting = true
					}
				})
				release := p.holdReceiver()
				func() {
					defer p.close()
					defer release()
					p.send("held")
					synctest.Wait()
					p.restartSender()
					used := budget.UsedByteCount()
					again := p.send("again")
					synctest.Wait()
					count, keptByteCount := keptSuccessorPacks(p.clients[1].receiveBuffer, Id{})
					// besides the kept message, the one being read is counted
					counted := budget.CountedByteCount() - p.clients[1].receiveDecodeCountedByteCount
					if count != 1 || counted != keptByteCount || budget.UsedByteCount() != used {
						t.Fatalf("%d messages of %d bytes kept, %d counted, %d used, want 1 counted and %d used",
							count, keptByteCount, counted, budget.UsedByteCount(), used)
					}
					if full {
						budget.SetTotalByteCount(0)
					}
					start := time.Now()
					release()
					synctest.Wait()
					budget.SetTotalByteCount(mib(1))
					if err := p.waitResult("the kept message", again); err != nil {
						t.Fatal(err)
					}
					if resent := 0 < time.Since(start); resent != full {
						t.Fatalf("arrived after %s, full=%t", time.Since(start), full)
					}
					if labels := p.deliveries(1); !slices.Equal(labels, []string{"held", "again"}) {
						t.Fatalf("delivered %q", labels)
					}
				}()
				if counted, used := budget.CountedByteCount(), budget.UsedByteCount(); counted != 0 || used != 0 {
					t.Fatalf("%d bytes counted and %d used, want none", counted, used)
				}
				if after := MessagePoolOutstandingCount(); after != before {
					t.Fatalf("%d pooled messages out, want %d", after, before)
				}
			})
		})
	}
}

// A protocol message counts its memory itself. Kept for the newer sequence, it is
// not counted a second time.
func TestReplacedReceiveSequenceCountsAKeptProtocolMessageOnce(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(1))
		p := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
			settings.EncryptionSettings.Mode = EncryptionModeOff
			if side == 1 {
				settings.ReceiveBufferSettings.ReceiveQueueBudget = budget
				settings.ReceiveBufferSettings.ReceiveQueueRetainedByteAccounting = true
			}
		})
		release := p.holdReceiver()
		func() {
			defer p.close()
			defer release()
			p.send("held")
			synctest.Wait()
			p.restartSender()
			counted := func() ByteCount {
				return budget.CountedByteCount() - p.clients[1].receiveDecodeCountedByteCount
			}
			before := counted()
			report, err := ProtoMarshal(&protocol.QueuedOpeningOwned{SequenceId: NewId().Bytes(), OpeningOrdinal: 7, GenerationId: NewId().Bytes()})
			if err != nil {
				t.Fatal(err)
			}
			acknowledged := make(chan error, 1)
			if !p.clients[0].SendWithTimeout(&protocol.Frame{MessageType: protocol.MessageType_TransferQueuedOpeningOwned, MessageBytes: report},
				p.ids[1], func(err error) { acknowledged <- err; p.signal() }, -1) {
				t.Fatal("the report was refused")
			}
			synctest.Wait()
			ownByteCounts := func() (byteCounts []ByteCount) {
				buffer := p.clients[1].receiveBuffer
				buffer.mutex.Lock()
				defer buffer.mutex.Unlock()
				for _, successor := range buffer.receiveSuccessors {
					for _, kept := range successor.packs {
						byteCounts = append(byteCounts, ByteCount(kept.receivePack.decodedOwner.countedByteCount))
					}
				}
				return byteCounts
			}()
			if len(ownByteCounts) != 1 || ownByteCounts[0] <= 0 || counted()-before != ownByteCounts[0] {
				t.Fatalf("kept messages that count %v bytes themselves count %d in all, want one, counted once", ownByteCounts, counted()-before)
			}
			release()
			if err := p.waitResult("the kept report", acknowledged); err != nil {
				t.Fatal(err)
			}
		}()
		if counted, used := budget.CountedByteCount(), budget.UsedByteCount(); counted != 0 || used != 0 {
			t.Fatalf("%d bytes counted and %d used, want none", counted, used)
		}
	})
}

// A peer that starts again while its older sequence ends and no receive memory
// is free: its news and the close behind it are kept for that moment, delivered
// in order, and wait for no resend.
func TestReplacedReceiveSequenceKeepsProtocolMessagesWhenMemoryIsShort(t *testing.T) {
	restartWithNoMemoryFree(t, nil, func(p *tlsWirePair, release func()) {
		var kinds []protocol.MessageType
		p.clients[1].AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
			p.stateLock.Lock()
			defer p.stateLock.Unlock()
			for _, frame := range frames {
				kinds = append(kinds, frame.MessageType)
			}
		})
		news := p.sendProtocol(&protocol.NetworkPeersUpdate{Peers: []*protocol.NetworkPeer{{ClientId: NewId().Bytes()}}})
		closed := p.sendProtocol(&protocol.CloseSequences{PeerIds: [][]byte{NewId().Bytes()}})
		if count, _ := keptSuccessorPacks(p.clients[1].receiveBuffer, Id{}); count != 2 {
			t.Errorf("%d messages kept with no memory free, want 2", count)
		}
		release()
		// no time passes until then, so nothing is sent again
		synctest.Wait()
		p.stateLock.Lock()
		delivered := slices.Clone(kinds)
		p.stateLock.Unlock()
		want := []protocol.MessageType{protocol.MessageType_TransferNetworkPeersUpdate, protocol.MessageType_TransferCloseSequences}
		if !slices.Equal(delivered, want) {
			t.Errorf("delivered at once %v, want %v", delivered, want)
		}
		for _, acknowledged := range []<-chan error{news, closed} {
			if err := p.waitResult("a kept message", acknowledged); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// As above, a sequence still keeps at most SuccessorPackMaxCount messages.
func TestReplacedReceiveSequenceKeepsProtocolMessagesWithinItsCount(t *testing.T) {
	sent := DefaultReceiveBufferSettings().SuccessorPackMaxCount + 1
	sendNewsWithNoMemoryFree(t, sent, nil, func(settings *ReceiveBufferSettings, count int, byteCount ByteCount) {
		if count != settings.SuccessorPackMaxCount {
			t.Errorf("%d messages kept, want %d", count, settings.SuccessorPackMaxCount)
		}
	})
}

// As above, a peer still keeps at most SuccessorPeerMaxByteCount.
func TestReplacedReceiveSequenceKeepsProtocolMessagesWithinThePeersBytes(t *testing.T) {
	const sent = 20
	sendNewsWithNoMemoryFree(t, sent, func(settings *ReceiveBufferSettings) {
		settings.SuccessorPackMaxCount = sent
	}, func(settings *ReceiveBufferSettings, count int, byteCount ByteCount) {
		most := settings.SuccessorPeerMaxByteCount
		if count == 0 || most < byteCount || byteCount+byteCount/ByteCount(count) <= most {
			t.Errorf("%d messages of %d bytes kept, want as many as fit in %d", count, byteCount, most)
		}
	})
}

// Sends as many lists of peers with restartWithNoMemoryFree, all of one size,
// and hands requireKept what is kept of them. The others are dropped, sent again
// and arrive.
func sendNewsWithNoMemoryFree(t *testing.T, sent int, configure func(*ReceiveBufferSettings),
	requireKept func(settings *ReceiveBufferSettings, count int, byteCount ByteCount)) {
	t.Helper()
	restartWithNoMemoryFree(t, configure, func(p *tlsWirePair, release func()) {
		receiver := p.clients[1]
		dropped := receiver.ReceiveStats().PackHandoffDropCount
		news := &protocol.NetworkPeersUpdate{}
		for range 40 {
			news.Peers = append(news.Peers, &protocol.NetworkPeer{ClientId: NewId().Bytes()})
		}
		var acknowledged []<-chan error
		for range sent {
			acknowledged = append(acknowledged, p.sendProtocol(news))
		}
		count, byteCount := keptSuccessorPacks(receiver.receiveBuffer, Id{})
		requireKept(receiver.settings.ReceiveBufferSettings, count, byteCount)
		if dropped = receiver.ReceiveStats().PackHandoffDropCount - dropped; int(dropped) != sent-count {
			t.Errorf("%d messages dropped of %d with %d kept", dropped, sent, count)
		}
		release()
		for _, acknowledged := range acknowledged {
			if err := p.waitResult("the news", acknowledged); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// Side 1's application holds side 0's sequence when side 0 starts again, and
// side 1's receive memory is lowered to nothing. Everything counted and every
// pooled message is given back at the end.
func restartWithNoMemoryFree(t *testing.T, configure func(*ReceiveBufferSettings), run func(p *tlsWirePair, release func())) {
	t.Helper()
	ownedTestWireSynctest(t, func(t *testing.T) {
		before := MessagePoolOutstandingCount()
		budget := NewTransferMemoryBudget(mib(1))
		p := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
			settings.EncryptionSettings.Mode = EncryptionModeOff
			if side == 1 {
				settings.ReceiveBufferSettings.ReceiveQueueBudget = budget
				settings.ReceiveBufferSettings.ReceiveQueueRetainedByteAccounting = true
				if configure != nil {
					configure(settings.ReceiveBufferSettings)
				}
			}
		})
		release := p.holdReceiver()
		func() {
			defer p.close()
			defer release()
			p.send("held")
			synctest.Wait()
			p.restartSender()
			budget.SetTotalByteCount(0)
			run(p, release)
		}()
		if counted, used := budget.CountedByteCount(), budget.UsedByteCount(); counted != 0 || used != 0 {
			t.Fatalf("%d bytes counted and %d used, want none", counted, used)
		}
		if after := MessagePoolOutstandingCount(); after != before {
			t.Fatalf("%d pooled messages out, want %d", after, before)
		}
	})
}

// Side 0 sends one protocol message, which arrives before it returns.
func (self *tlsWirePair) sendProtocol(message proto.Message) (acknowledged <-chan error) {
	self.t.Helper()
	result := make(chan error, 1)
	if !self.clients[0].SendWithTimeout(RequireToFrameWithDefaultProtocolVersion(message), self.ids[1], func(err error) { result <- err; self.signal() }, -1) {
		self.t.Fatal("the message was refused")
	}
	synctest.Wait()
	return result
}

// The older sequence ends and nothing follows it: every message kept goes back
// to the pool, with what was counted for it.
func TestReplacedReceiveSequenceReturnsWhatItKept(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(h *replacedSequenceHarness, sourceId Id)
	}{
		{"the receiver closes", func(h *replacedSequenceHarness, _ Id) { h.client.Cancel() }},
		{"the source is released", func(h *replacedSequenceHarness, sourceId Id) {
			go h.client.receiveBuffer.endSourceAndWait(sourceId, true)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ownedTestWireSynctest(t, func(t *testing.T) {
				before := MessagePoolOutstandingCount()
				budget := NewTransferMemoryBudget(mib(1))
				h := newReplacedSequenceHarness(t, func(settings *ClientSettings) {
					settings.ReceiveBufferSettings.PackQueueBudget = budget
				})
				old := h.newSender()
				_, contractFrame := h.newReceiveContract(old.sourceId)
				h.arrive(old, contractFrame, "held")
				synctest.Wait()
				next := old.reopened()
				_, nextContractFrame := h.newReceiveContract(old.sourceId)
				h.arrive(next, nextContractFrame, "new 0")
				h.arrive(next, nil, "new 1")
				if h.keptPackCount() != 2 {
					t.Fatalf("%d messages kept, want 2", h.keptPackCount())
				}
				c.end(h, old.sourceId)
				synctest.Wait()
				h.release()
				synctest.Wait()
				h.requireReceived("held")
				if counted, used := budget.CountedByteCount(), budget.UsedByteCount(); h.keptPackCount() != 0 || counted != 0 || used != 0 {
					t.Fatalf("%d messages left, %d bytes counted and %d used", h.keptPackCount(), counted, used)
				}
				if err := h.client.CloseAndWait(t.Context()); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if after := MessagePoolOutstandingCount(); after != before {
					t.Fatalf("%d pooled messages out, want %d", after, before)
				}
			})
		})
	}
}

// Side 1's application holds its worker in the callback of "held" until the
// returned release.
func (self *tlsWirePair) holdReceiver() (release func()) {
	held := make(chan struct{})
	self.clients[1].AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		if slices.Contains(tlsWireApplicationLabels(self.t, frames), "held") {
			<-held
		}
	})
	return sync.OnceFunc(func() { close(held) })
}

// Side 0 starts again with its id.
func (self *tlsWirePair) restartSender() {
	self.t.Helper()
	if err := self.clients[0].CloseAndWait(context.Background()); err != nil {
		self.t.Fatal(err)
	}
	self.start(0)
}

// The largest message a sequence opens with: an identity proof with its
// post-quantum part, sent again after the sender gave its sequence up. It is
// kept with the sealed message behind it, and both are delivered and
// acknowledged after the older sequence ended, sent once. It does not show
// when the proof is first read: a proof for a session the receiver has is
// read as it arrives, before its turn.
func TestReplacedReceiveSequenceDeliversAKeptIdentityProof(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		before := MessagePoolOutstandingCount()
		ids := [2]Id{NewId(), NewId()}
		listings := tlsWirePostQuantumListings(t, ids)
		p := newTlsWirePair(t, ids, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
			listings(side, settings)
			d := DefaultClientSettings()
			settings.EncryptionSettings.IdentityProofResendInterval = d.EncryptionSettings.IdentityProofResendInterval
			// as to a peer that was not seen sealing yet
			settings.EncryptionSettings.resendsProvenIdentityForTest = true
			settings.SendBufferSettings, settings.ReceiveBufferSettings = d.SendBufferSettings, d.ReceiveBufferSettings
			// over before the proof is sent again after 6 s
			settings.SendBufferSettings.AckTimeout = 3 * time.Second
			settings.SendBufferSettings.IdleTimeout = time.Second
		})
		release := p.holdReceiver()
		func() {
			defer p.close()
			defer release()
			// sent again after 2 s when it arrives before its sender's proof
			start := time.Now()
			if err := p.waitResult("the first message", p.send("first")); err != nil {
				t.Fatal(err)
			}
			p.send("held")
			time.Sleep(time.Until(start.Add(5500 * time.Millisecond)))
			sends := map[string]int{}
			p.setWirePolicy(func(side int, wire []byte) bool {
				if pack, _ := tlsWireContents(wire); pack != nil {
					sends[string(pack.MessageId)] += 1
				}
				return true
			})
			time.Sleep(time.Second)
			again := p.send("again")
			synctest.Wait()

			buffer := p.clients[1].receiveBuffer
			proofByteCount := 0
			buffer.mutex.Lock()
			for _, successor := range buffer.receiveSuccessors {
				for _, kept := range successor.packs {
					for _, frame := range kept.receivePack.Pack.Frames {
						var control protocol.EncryptedControl
						if frame.MessageType == protocol.MessageType_TransferEncryptedControl &&
							proto.Unmarshal(frame.MessageBytes, &control) == nil && control.PostQuantumIdentityProof != nil {
							proofByteCount = len(frame.MessageBytes)
						}
					}
				}
			}
			buffer.mutex.Unlock()
			count, byteCount := keptSuccessorPacks(buffer, Id{})
			if count != 2 || proofByteCount < 7*1024 {
				t.Fatalf("%d messages of %d bytes kept, a proof of %d, want the post-quantum proof and the message behind it",
					count, byteCount, proofByteCount)
			}
			t.Logf("a proof of %d bytes: %d messages of %d bytes kept", proofByteCount, count, byteCount)

			release()
			// with no test time passing; its acknowledgement may take 10 ms more
			synctest.Wait()
			if labels := p.deliveries(1); !slices.Equal(labels, []string{"first", "held", "again"}) {
				t.Fatalf("delivered %q", labels)
			}
			if err := p.waitResult("the message behind the proof", again); err != nil {
				t.Fatal(err)
			}
			if labels := p.deliveries(1); !slices.Equal(labels, []string{"first", "held", "again"}) {
				t.Fatalf("delivered %q", labels)
			}
			if identity, _ := tlsWireVerifiedIdentity(p, 1, sequenceTlsRoleServer); identity == nil {
				t.Fatal("the sender's identity is not verified")
			}
			p.wireLock.Lock()
			defer p.wireLock.Unlock()
			for _, count := range sends {
				if count != 1 {
					t.Fatalf("a message was sent %d times, want once", count)
				}
			}
		}()
		if after := MessagePoolOutstandingCount(); after != before {
			t.Fatalf("%d pooled messages out, want %d", after, before)
		}
	})
}

// Real senders that open another sequence while the receiver still has the
// older one: what it opens with, a message or a handshake, is sent once.
func TestReopenedSequenceArrivesWithoutAResend(t *testing.T) {
	for _, c := range []struct {
		name      string
		configure func(side int, settings *ClientSettings)
		// ends side 0's first sequence, which delivered "first"
		end func(p *tlsWirePair)
		// the message waits for a handshake where there is encryption
		handshake bool
	}{
		{"the sender gave up", func(side int, settings *ClientSettings) {
			settings.SendBufferSettings.AckTimeout = 4 * time.Second
		}, func(p *tlsWirePair) {
			p.setWirePolicy(func(side int, _ []byte) bool { return side != 0 })
			if err := p.waitResult("a message that is lost", p.send("lost")); err == nil {
				p.t.Fatal("a lost message was acknowledged")
			}
		}, false},
		{"the sender had no place left", func(side int, settings *ClientSettings) {
			if side == 0 {
				settings.SendBufferSettings.MaxSequenceCount = 1
			}
		}, func(p *tlsWirePair) {
			if err := p.waitResult("a message on another lane", p.send("other lane", CompanionContract())); err != nil {
				p.t.Fatal(err)
			}
		}, false},
		{"the sender started again with its id", func(int, *ClientSettings) {}, func(p *tlsWirePair) {
			p.restartSender()
		}, true},
	} {
		for _, mode := range []EncryptionMode{EncryptionModeOff, EncryptionModeRequired} {
			t.Run(fmt.Sprintf("%s, encryption %d", c.name, mode), func(t *testing.T) {
				ownedTestWireSynctest(t, func(t *testing.T) {
					p := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
						d := DefaultClientSettings()
						settings.EncryptionSettings.Mode = mode
						settings.EncryptionSettings.IdentityProofResendInterval = d.EncryptionSettings.IdentityProofResendInterval
						settings.SendBufferSettings, settings.ReceiveBufferSettings = d.SendBufferSettings, d.ReceiveBufferSettings
						c.configure(side, settings)
					})
					defer p.close()
					if err := p.waitResult("the first message", p.send("first")); err != nil {
						t.Fatal(err)
					}
					c.end(p)
					sends := map[string]int{}
					p.setWirePolicy(func(side int, wire []byte) bool {
						if pack, _ := tlsWireContents(wire); pack != nil {
							sends[string(pack.MessageId)] += 1
						}
						return true
					})
					start := time.Now()
					if err := p.waitResult("the first message of the next sequence", p.send("again")); err != nil {
						t.Fatal(err)
					}
					if waited := time.Since(start); (mode == EncryptionModeOff || !c.handshake) && time.Second <= waited {
						t.Errorf("arrived after %s, want no wait for a resend", waited)
					}
					p.wireLock.Lock()
					defer p.wireLock.Unlock()
					for _, count := range sends {
						if count != 1 {
							t.Fatalf("a message was sent %d times, want once", count)
						}
					}
					if count := len(slices.DeleteFunc(p.deliveries(1), func(label string) bool { return label != "again" })); count != 1 {
						t.Fatalf("delivered %d times, want once", count)
					}
				})
			})
		}
	}
}
