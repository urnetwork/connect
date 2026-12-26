package connect

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// A receive buffer for a peer that must seal, and the handshake controls that its sequences read.
type passedControlsFixture struct {
	*replacementFixture
	sequenceId Id
	readLock   sync.Mutex
	read       []Id
}

func newPassedControlsFixture(t *testing.T, mutate ...func(*ClientSettings)) *passedControlsFixture {
	t.Helper()
	self := &passedControlsFixture{sequenceId: NewId()}
	self.replacementFixture = newReplacementFixture(t, append([]func(*ClientSettings){func(s *ClientSettings) {
		s.EncryptionSettings.Mode = EncryptionModeRequired
		s.EncryptionSettings.unknownWrapNackHandledForTest = func(_ Id, _ sequenceTlsRole, epochId Id) {
			self.readLock.Lock()
			defer self.readLock.Unlock()
			self.read = append(self.read, epochId)
		}
	}}, mutate...)...)
	return self
}

// The control that the Pack of messageId carries names that id, by which the fixture knows it again.
func (self *passedControlsFixture) control(messageId Id) *protocol.Frame {
	self.t.Helper()
	controlBytes, err := ProtoMarshal(&protocol.EncryptedControl{
		ControlType: protocol.EncryptedControlType_EncryptedControlUnknownWrapNack,
		SessionRole: protocol.SequenceRole_SequenceRoleClient,
		EpochId:     messageId.Bytes(),
	})
	if err != nil {
		self.t.Fatal(err)
	}
	return &protocol.Frame{MessageType: protocol.MessageType_TransferEncryptedControl, MessageBytes: controlBytes}
}

// Offers a Pack in plaintext and fails unless the controls of want, by their Packs' ids, are what is read for it. No message
// is ever delivered for one.
func (self *passedControlsFixture) requireRead(what string, messageId Id, number uint64, head bool, frames []*protocol.Frame, want ...Id) {
	self.t.Helper()
	self.requirePack(what, &protocol.Pack{
		MessageId:      messageId.Bytes(),
		SequenceId:     self.sequenceId.Bytes(),
		SequenceNumber: number,
		Head:           head,
		Frames:         frames,
	}, want...)
}

// As requireRead, for a Pack as it stands.
func (self *passedControlsFixture) requirePack(what string, pack *protocol.Pack, want ...Id) {
	self.t.Helper()
	self.handOff(pack, 1, what)
	synctest.Wait()
	self.readLock.Lock()
	got := self.read
	self.read = nil
	self.readLock.Unlock()
	if !slices.Equal(got, want) {
		self.t.Fatalf("for %s the controls %v were read, want %v", what, got, want)
	}
	if delivered := self.takeDelivered(); len(delivered) != 0 {
		self.t.Fatalf("%s delivered %q", what, delivered)
	}
}

// Offers the sender's Pack number with a control, the same Pack each time as a resend is.
func (self *passedControlsFixture) requireControl(what string, number uint64, head bool, read bool) {
	self.t.Helper()
	messageId, want := offeredMessageId(self.sequenceId, number), []Id{}
	if read {
		want = append(want, messageId)
	}
	self.requireRead(fmt.Sprintf("%s, Pack %d,", what, number), messageId, number, head, []*protocol.Frame{self.control(messageId)}, want...)
}

// A Pack in plaintext takes the worker far ahead. The handshake controls under the numbers before it are read when they come,
// in any order and each once, and so is one under the very number that the Pack had.
func TestReceiveSequenceReadsControlsUnderPassedNumbers(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newPassedControlsFixture(t)
		f.requireControl("the first", 0, true, true)
		f.requireControl("one that waits for those before it", 3, false, false)
		f.requireRead("the Pack far ahead", NewId(), 100, true, nil, offeredMessageId(f.sequenceId, 3))
		for _, number := range []uint64{2, 1, 100} {
			f.requireControl("one that was passed", number, false, true)
		}
		f.requireControl("the next in order", 101, true, true)
		for _, number := range []uint64{0, 1, 2, 3, 100, 101} {
			f.requireControl("a copy", number, number == 0, false)
		}
		f.requireRead("a message in plaintext", NewId(), 4, false, []*protocol.Frame{{
			MessageType:  protocol.MessageType_IpIpPacketToProvider,
			MessageBytes: MessagePoolCopy([]byte("message")),
		}})
		f.requireControl("one after that message", 4, false, true)
	})
}

// The worker remembers as many of the Packs that it read as its settings say. With none it reads no control late.
func TestReceiveSequenceRemembersReadControlsWithinItsBound(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, bound := range []int{0, 2} {
		synctest.Test(t, func(t *testing.T) {
			f := newPassedControlsFixture(t, func(s *ClientSettings) {
				s.ReceiveBufferSettings.ReadControlPackCount = bound
			})
			f.requireRead("the Pack far ahead", NewId(), 100, true, nil)
			for number := range uint64(3) {
				f.requireControl("one that was passed", number+1, false, 0 < bound)
			}
			if bound == 0 {
				return
			}
			f.requireControl("a copy of the last", 3, false, false)
			f.requireControl("a copy of the one before", 2, false, false)
			f.requireControl("a copy of the first", 1, false, true)
			if n := len(f.sequence(f.sequenceId).readControls().packs); n != bound {
				t.Fatalf("the sequence remembers %d Packs, for a bound of %d", n, bound)
			}
		})
	}
}

// The receipts written so far, and the numbers whose receipts they take back.
func (self *passedControlsFixture) takeReceipts() (count int, takenBack []uint64) {
	self.t.Helper()
	for {
		select {
		case wire := <-self.output:
			frame := &protocol.TransferFrame{}
			err := ProtoUnmarshal(wire, frame)
			MessagePoolReturn(wire)
			if err != nil {
				self.t.Fatalf("a written frame does not decode: %v", err)
			}
			if frame.Ack != nil {
				count += 1
				takenBack = append(takenBack, frame.Ack.EvictedSequenceNumbers...)
			}
		default:
			return
		}
	}
}

// The contract that a Pack names has no room for its controls when the worker is past its number. They stay unread and the
// sender hears that the Pack is still to come, also where it heard before that the Pack arrived. Its next copy is read once
// there is room.
func TestPassedControlsWaitForRoomInTheContract(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, held := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := newPassedControlsFixture(t)
			f.requireControl("the first", 0, true, true)
			sequence := f.sequence(f.sequenceId)
			ended := int64(0)
			contractId := NewId()
			sequence.openReceiveContracts[contractId] = &sequenceContract{
				log:                     NewNoopLogger(),
				contractId:              contractId,
				expirationTimeUnixMilli: &ended,
			}
			messageId := offeredMessageId(f.sequenceId, 3)
			offer := func(what string, want ...Id) {
				t.Helper()
				f.requirePack(what, &protocol.Pack{
					MessageId:      messageId.Bytes(),
					SequenceId:     f.sequenceId.Bytes(),
					SequenceNumber: 3,
					ContractId:     contractId.Bytes(),
					Frames:         []*protocol.Frame{f.control(messageId)},
				}, want...)
			}
			if held {
				f.takeReceipts()
				offer("a Pack that waits for those before it")
				if count, _ := f.takeReceipts(); count == 0 {
					t.Fatal("the held Pack has no receipt")
				}
			}
			f.requireRead("the Pack ahead", NewId(), 100, true, nil)
			count, takenBack := f.takeReceipts()
			if held && !slices.Equal(takenBack, []uint64{3}) {
				t.Fatalf("the receipts of %v were taken back, want that of the held Pack", takenBack)
			}
			if count == 0 || !held && len(takenBack) != 0 {
				t.Fatalf("%d receipts for the Pack ahead take back %v", count, takenBack)
			}
			offer("a copy without room")
			if count, takenBack := f.takeReceipts(); count != 0 {
				t.Fatalf("%d receipts for a Pack that was not read, taking back %v", count, takenBack)
			}
			// room again, here because the peer needs no contract that is not open
			delete(sequence.openReceiveContracts, contractId)
			offer("its next copy", messageId)
			if count, _ := f.takeReceipts(); count == 0 {
				t.Fatal("no receipt for the Pack that was read")
			}
			offer("a copy after that")
			if count, _ := f.takeReceipts(); count == 0 {
				t.Fatal("no receipt for a copy of the Pack that was read")
			}
		})
	}
}

// The worker's contract has ended, and the late Pack brings the one it was sent under, as a Pack that is sent again does. Its
// controls are read under that one, which does not become the worker's. One that does not verify leaves the Pack to its next
// copy, and the worker as it is.
func TestPassedControlsCountAgainstTheContractTheyBring(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newPassedControlsFixture(t)
		manager := f.client.ContractManager()
		manager.applyProvideModes(map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})
		secret, ok := manager.GetProvideSecretKey(protocol.ProvideMode_Network)
		if !ok {
			t.Fatal("the client provides no key")
		}
		f.requireControl("the first", 0, true, true)
		f.requireRead("the Pack ahead", NewId(), 100, true, nil)
		sequence := f.sequence(f.sequenceId)
		ended := int64(0)
		current := &sequenceContract{log: NewNoopLogger(), contractId: NewId(), expirationTimeUnixMilli: &ended}
		sequence.openReceiveContracts[current.contractId], sequence.receiveContract = current, current
		defer func() {
			delete(sequence.openReceiveContracts, current.contractId)
			sequence.receiveContract = nil
		}()

		contractId, messageId := NewId(), offeredMessageId(f.sequenceId, 3)
		stored, err := proto.Marshal(&protocol.StoredContract{
			ContractId:        contractId.Bytes(),
			SourceId:          f.source.SourceId.Bytes(),
			DestinationId:     f.client.ClientId().Bytes(),
			TransferByteCount: 1024 * 1024,
		})
		if err != nil {
			t.Fatal(err)
		}
		offer := func(what string, storedHmac []byte, want ...Id) {
			t.Helper()
			contractFrame, err := ToFrame(&protocol.Contract{
				StoredContractBytes: stored,
				StoredContractHmac:  storedHmac,
				ProvideMode:         protocol.ProvideMode_Network,
			}, DefaultProtocolVersion)
			if err != nil {
				t.Fatal(err)
			}
			f.requirePack(what, &protocol.Pack{
				MessageId:      messageId.Bytes(),
				SequenceId:     f.sequenceId.Bytes(),
				SequenceNumber: 3,
				Head:           true,
				ContractFrame:  contractFrame,
				Frames:         []*protocol.Frame{f.control(messageId)},
			}, want...)
		}
		f.takeReceipts()
		storedHmac := SignStoredContract(manager.settings, secret, stored)
		other := slices.Clone(storedHmac)
		other[0] ^= 1
		offer("a copy whose contract does not verify", other)
		if count, _ := f.takeReceipts(); count != 0 {
			t.Fatalf("%d receipts for a Pack that was not read", count)
		}
		if f.sequence(f.sequenceId) != sequence || sequence.ctx.Err() != nil || len(sequence.openReceiveContracts) != 1 {
			t.Fatal("a contract that does not verify changed the worker")
		}
		offer("its next copy", storedHmac, messageId)
		if count, _ := f.takeReceipts(); count == 0 {
			t.Fatal("no receipt for the Pack that was read")
		}
		if sequence.receiveContract != current {
			t.Fatal("the late Pack's contract became the worker's")
		}
		if contract := sequence.openReceiveContracts[contractId]; contract == nil || contract.ackedByteCount == 0 || contract.unackedByteCount != 0 {
			t.Fatalf("the late Pack is not counted against its contract: %+v", contract)
		}
		offer("a copy after that", storedHmac)
		if count, _ := f.takeReceipts(); count == 0 {
			t.Fatal("no receipt for a copy of the Pack that was read")
		}
	})
}

// A peer has to seal from a handshake on that the worker read in its order. A copy of a Pack from before that is not read again,
// and one that the worker went past before is read when it comes.
func TestControlsReadBeforeThePeerMustSealAreReadOnce(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newPassedControlsFixture(t, func(s *ClientSettings) {
			s.EncryptionSettings.Mode = EncryptionModeOpportunistic
			s.EncryptionSettings.StickyRequired = true
		})
		f.requireControl("the first", 0, true, true)
		f.requireControl("the next", 1, true, true)
		f.requireRead("the Pack ahead", NewId(), 4, true, nil)
		session := f.sequence(f.sequenceId).session
		if session.RequireEncryption() {
			t.Fatal("the peer must seal before any handshake")
		}
		session.stickyRequired.seal()
		if !session.RequireEncryption() {
			t.Fatal("the peer need not seal after its handshake")
		}
		for _, number := range []uint64{0, 1} {
			f.requireControl("a copy", number, true, false)
		}
		f.requireControl("one that was passed", 2, false, true)
		f.requireControl("a copy of that one", 2, false, false)
	})
}

// A sealed head says that its sender has nothing left to send before it. No control under a number below is read after it.
func TestSealedHeadEndsPassedControls(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newPassedControlsFixture(t)
		f.requireRead("the Pack far ahead", NewId(), 100, true, nil)
		f.requireControl("one that was passed", 1, false, true)
		f.sealedUnder = &sealedLanes{}
		if got := f.sent(NewId(), f.sequenceId, 101, true, false, "sealed"); !slices.Equal(got, []string{"sealed"}) {
			t.Fatalf("the sealed head delivered %q", got)
		}
		f.sealedUnder = nil
		f.requireControl("a copy", 1, false, false)
		f.requireControl("one below the sealed head", 2, false, false)
		f.requireControl("the next in order", 102, true, true)
	})
}

// A ClientHello that was read out of its order opens no attempt older than one that is under way or came about. It opens one
// after an attempt that failed, a newer one, and that of a client which restarted with its clock put back.
func TestPassedClientHelloLeavesALaterAttempt(t *testing.T) {
	lane := receiveSequenceHeadKey{EncryptionRole: sequenceTlsRoleServer}
	for _, c := range []struct {
		name         string
		completed    bool
		handshakeErr error
		newer        bool
		openOrder    uint64
		opens        bool
	}{
		{name: "under way", openOrder: 1},
		{name: "came about", completed: true, openOrder: 1},
		{name: "failed", completed: true, handshakeErr: errors.New("failed"), openOrder: 1, opens: true},
		{name: "under way, a newer one", newer: true, openOrder: 1, opens: true},
		{name: "came about, a newer one", completed: true, newer: true, openOrder: 1, opens: true},
		{name: "under way, a restarted client", openOrder: 2, opens: true},
		{name: "came about, a restarted client", completed: true, openOrder: 2, opens: true},
	} {
		sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
		olderId, currentId, newerId := NewId(), NewId(), NewId()
		e := injectTestAttemptEpoch(sess, currentId, testAttemptClientHello(1), c.completed, c.handshakeErr)
		sess.stateLock.Lock()
		e.helloCarrier = handshakeCarrier{lane: lane, openOrder: 1}
		sess.stateLock.Unlock()
		offeredId := olderId
		if c.newer {
			offeredId = newerId
		}
		sess.deliverHandshakeFromCarrier(testAttemptClientHello(2), offeredId, handshakeCarrier{lane: lane, openOrder: c.openOrder, passed: true})
		want := currentId
		if c.opens {
			want = offeredId
		}
		if _, gotId, _ := testCurrentAttempt(sess); gotId != want {
			t.Errorf("%s: the session is at %s, want %s", c.name, gotId, want)
		}
		cleanup()
	}
}

// The attempt after the one whose epoch serves has failed. A ClientHello that was read out of its order opens none that came
// before the one that serves, nor that one again. It opens a later one, and that of a client which restarted with its clock
// put back.
func TestPassedClientHelloLeavesTheAttemptThatServes(t *testing.T) {
	lane := receiveSequenceHeadKey{EncryptionRole: sequenceTlsRoleServer}
	for _, c := range []struct {
		name string
		// the attempt's place among one before that serves, the one that serves, one between and the one that failed
		offered   int
		openOrder uint64
		inOrder   bool
		opens     bool
	}{
		{name: "one before", offered: 0, openOrder: 1},
		{name: "the one that serves", offered: 1, openOrder: 1},
		{name: "the one that serves, on a later sequence", offered: 1, openOrder: 2},
		{name: "one between", offered: 2, openOrder: 1, opens: true},
		{name: "one before, a restarted client", offered: 0, openOrder: 2, opens: true},
		{name: "one before, in its order", offered: 0, openOrder: 1, inOrder: true, opens: true},
	} {
		sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
		ids := []Id{NewId(), NewId(), NewId(), NewId()}
		serves := injectTestAttemptEpoch(sess, ids[1], testAttemptClientHello(1), true, nil)
		sess.stateLock.Lock()
		serves.helloCarrier = handshakeCarrier{lane: lane, openOrder: 1}
		// so that the next one leaves it running
		sess.establishedEpoch, sess.epoch = serves, nil
		sess.stateLock.Unlock()
		failed := injectTestAttemptEpoch(sess, ids[3], testAttemptClientHello(3), true, errors.New("failed"))
		sess.stateLock.Lock()
		failed.helloCarrier = handshakeCarrier{lane: lane, openOrder: 1}
		sess.stateLock.Unlock()
		sess.deliverHandshakeFromCarrier(testAttemptClientHello(2), ids[c.offered], handshakeCarrier{lane: lane, openOrder: c.openOrder, passed: !c.inOrder})
		want := ids[3]
		if c.opens {
			want = ids[c.offered]
		}
		if _, gotId, _ := testCurrentAttempt(sess); gotId != want {
			t.Errorf("%s: the session is at %s, want %s", c.name, gotId, want)
		}
		if serves.ctx.Err() != nil {
			t.Errorf("%s: the epoch that serves was ended", c.name)
		}
		cleanup()
		serves.cancel()
	}
}

// A client restarts, and the answers to its first handshake are lost. Then the wire carries everything, and the workers are
// still there. The next handshake is read and answered whatever numbers a worker went past before it, the peer's or the
// client's own: the message that waited for it ends, and the one after it arrives.
func TestRestartedClientIsHeardUnderPassedNumbers(t *testing.T) {
	for _, c := range []struct {
		name string
		// the side whose worker goes ahead
		side int
		// how far each Pack is ahead of the first handshake Pack
		ahead []uint64
	}{
		{"the peer's worker, far ahead", 1, []uint64{1000}},
		{"the peer's worker, by the next numbers", 1, []uint64{1, 2, 3, 4}},
		{"the client's worker, far ahead", 0, []uint64{1000}},
		{"the client's worker, by the next numbers", 0, []uint64{1, 2, 3, 4}},
	} {
		ownedTestWireSynctest(t, func(t *testing.T) {
			pair := newSealedReceiptsPair(t, [2]bool{true, true}, func(_ int, s *ClientSettings) {
				s.EncryptionSettings.TlsInitialRetryInterval = time.Second
				s.EncryptionSettings.TlsInitialRetryStagger = 0
			})
			defer pair.close()
			pair.requireReaches(0, "before the restart")
			if err := pair.clients[0].CloseAndWait(t.Context()); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			// the first handshake Pack of each side since
			handshakes := [2][]byte{}
			ahead := false
			pair.setWirePolicy(func(side int, wire []byte) bool {
				if handshakes[side] == nil && tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake) != nil {
					handshakes[side] = slices.Clone(wire)
				}
				pack, sealed := tlsWireContents(wire)
				// of the peer's only the receipts, up to the Packs in between
				return side == 0 || !ahead && pack == nil && sealed == nil
			})
			pair.start(0)
			waiting := pair.sendFrom(0, "after the restart")
			pair.await("the handshake and its answer", func() bool { return handshakes[0] != nil && handshakes[1] != nil })
			pair.wireLock.Lock()
			ahead = true
			first, _ := tlsWireContents(handshakes[1-c.side])
			// one of the same session that belongs to no attempt
			control := tlsWireControl(handshakes[1-c.side], protocol.EncryptedControlType_EncryptedControlHandshake)
			pair.wireLock.Unlock()
			control.EpochId, control.Payload = NewId().Bytes(), testAttemptSecondFlight()
			controlBytes, err := proto.Marshal(control)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range c.ahead {
				pair.write(c.side, &protocol.TransferFrame{
					TransferPath: sendTransferPath(pair.ids[1-c.side], DestinationId(pair.ids[c.side])).ToProtobuf(),
					Pack: &protocol.Pack{
						MessageId: NewId().Bytes(), SequenceId: first.SequenceId, SequenceNumber: first.SequenceNumber + n, Head: true,
						Frames: []*protocol.Frame{{MessageType: protocol.MessageType_TransferEncryptedControl, MessageBytes: controlBytes}},
					},
				})
			}
			time.Sleep(pair.clients[0].settings.EncryptionSettings.TlsTimeout)
			requireNoResult(t, "the message that waits for the handshake", waiting)
			pair.setWirePolicy(nil)
			select {
			case err = <-waiting:
			case <-time.After(15 * time.Second):
				t.Fatalf("%s: the next handshake was not answered", c.name)
			}
			synctest.Wait()
			if delivered := slices.Contains(pair.deliveries(1), "after the restart"); delivered != (err == nil) {
				t.Fatalf("%s: the message that waited was delivered %t and ended with %v", c.name, delivered, err)
			}
			pair.requireReaches(0, "the next message")
		})
	}
}

// A ClientHello was answered ahead of its order, and the ones before it in its sequence come then. They open no older attempt
// than the one that came about, and that one not again, also where the sequence ended in between and was taken up again. A newer
// attempt opens, one after an attempt that failed, and one that stood further on or in another sequence.
func TestClientHelloLeavesTheAttemptOfOneFurtherOn(t *testing.T) {
	lane := receiveSequenceHeadKey{EncryptionRole: sequenceTlsRoleServer}
	sequenceId := NewId()
	answered := controlPlace{sequenceId: sequenceId, sequenceNumber: 2}
	for _, c := range []struct {
		name string
		// the attempt's place among one before, the one that was answered, and one after
		offered int
		place   controlPlace
		// the answered attempt's epoch serves, and one after it failed
		serves bool
		failed bool
		// a worker that this side opened later on the same lane brings it
		laterWorker bool
		opens       bool
	}{
		{name: "one before", place: controlPlace{sequenceId, 1}},
		{name: "one before, the sequence taken up again", place: controlPlace{sequenceId, 1}, laterWorker: true},
		{name: "one before, the sequence taken up again, as another one failed", place: controlPlace{sequenceId, 1}, serves: true, laterWorker: true},
		{name: "one of a sequence that followed on the lane", place: controlPlace{NewId(), 1}, laterWorker: true, opens: true},
		{name: "one before, as another one failed", place: controlPlace{sequenceId, 1}, serves: true},
		{name: "the answered one, as another one failed", offered: 1, place: answered, serves: true},
		{name: "a newer one", offered: 2, place: controlPlace{sequenceId, 1}, opens: true},
		{name: "one before, the answered one failed", place: controlPlace{sequenceId, 1}, failed: true, opens: true},
		{name: "one further on", place: controlPlace{sequenceId, 3}, opens: true},
		{name: "one of another sequence", place: controlPlace{NewId(), 1}, opens: true},
		{name: "one of no sequence", opens: true},
	} {
		sess, cleanup := newTestEncryptionSession(t, sequenceTlsRoleServer)
		ids := []Id{NewId(), NewId(), NewId()}
		var handshakeErr error
		if c.failed {
			handshakeErr = errors.New("failed")
		}
		e := injectTestAttemptEpoch(sess, ids[1], testAttemptClientHello(1), true, handshakeErr)
		want := ids[1]
		carrier := handshakeCarrier{place: c.place}
		sess.stateLock.Lock()
		e.peerPlace = answered
		if c.laterWorker {
			e.helloCarrier = handshakeCarrier{lane: lane, openOrder: 1, place: answered}
			carrier.lane, carrier.openOrder = lane, 2
		}
		if c.serves {
			// so that the next one leaves it running
			sess.establishedEpoch, sess.epoch = e, nil
		}
		sess.stateLock.Unlock()
		if c.serves {
			want = NewId()
			injectTestAttemptEpoch(sess, want, testAttemptClientHello(3), true, errors.New("failed"))
		}
		sess.deliverHandshakeFromCarrier(testAttemptClientHello(2), ids[c.offered], carrier)
		if c.opens {
			want = ids[c.offered]
		}
		if _, gotId, _ := testCurrentAttempt(sess); gotId != want {
			t.Errorf("%s: the session is at %s, want %s", c.name, gotId, want)
		}
		cleanup()
		e.cancel()
	}
}
