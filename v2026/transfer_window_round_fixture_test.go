// Controlled wire rounds exercise real client workers without using host speed
// to choose a receive ordering or a sampled send-window regime.
package connect

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The fixture owns captured wire shares until forward transfers them to a
// client. Decoded messages are ordinary copies and remain readable afterwards.
type windowRoundFrame struct {
	bytes []byte
	pack  *protocol.Pack
	ack   *protocol.Ack
}

// Used only inside a synctest bubble. Quiescence barriers join each transition;
// the fixed routes and captured shares are drained after both clients stop.
type windowRoundFixture struct {
	t              *testing.T
	ctx            context.Context
	cancel         context.CancelFunc
	sender         *Client
	receiver       *Client
	sendTransport  Transport
	senderOut      Route
	senderIn       Route
	receiverOut    Route
	receiverIn     Route
	heldFrames     []*windowRoundFrame
	workerDones    []<-chan struct{}
	nextNumber     uint64
	deliveredCount int
	ackedCount     int
	frameFactory   func(int) *protocol.Frame
	// What each receiving sequence named last as held, and the answers without a promise that
	// forward took off the wire, unless the test wants to see every answer.
	newestHeld  map[uint32]*readHeldMessages
	promiseless []*protocol.Ack
	everyAnswer bool
	// The numbers of each sending sequence that went to the receiver.
	forwarded map[string]sequenceRanges
}

// Configures every policy before workers start. Background key publication is
// parked so only the test's application sequence can consume its wire rounds.
func newWindowRoundFixture(
	t *testing.T,
	configureSend func(*SendBufferSettings),
	configureReceive func(*ReceiveBufferSettings),
	sendCarrier ...TransportType,
) *windowRoundFixture {
	t.Helper()
	return newWindowRoundFixtureWithIds(t, Id{}, Id{}, configureSend, configureReceive, sendCarrier...)
}

func newWindowRoundFixtureWithIds(
	t *testing.T,
	senderId Id,
	receiverId Id,
	configureSend func(*SendBufferSettings),
	configureReceive func(*ReceiveBufferSettings),
	sendCarrier ...TransportType,
) *windowRoundFixture {
	t.Helper()
	// Preserve the ordinary allocation order when the caller uses new IDs.
	clientId := func(id Id) func() Id {
		return func() Id {
			if id == (Id{}) {
				return NewId()
			}
			return id
		}
	}
	return newWindowRoundFixtureWithIdFuncs(t, clientId(senderId), clientId(receiverId), configureSend, configureReceive, sendCarrier...)
}

// The platform sends to a new client. Its ControlId is the zero ID, for which
// newWindowRoundFixtureWithIds takes a new one.
func newWindowRoundFixtureFromPlatform(t *testing.T, configureReceive func(*ReceiveBufferSettings)) *windowRoundFixture {
	t.Helper()
	return newWindowRoundFixtureWithIdFuncs(t, func() Id { return ControlId }, NewId, nil, configureReceive)
}

func newWindowRoundFixtureWithIdFuncs(
	t *testing.T,
	senderId func() Id,
	receiverId func() Id,
	configureSend func(*SendBufferSettings),
	configureReceive func(*ReceiveBufferSettings),
	sendCarrier ...TransportType,
) *windowRoundFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	newSettings := func() *ClientSettings {
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		settings.SendBufferSettings.WindowSizing = WindowSizingConstant
		settings.SendBufferSettings.ApplyWindowSizing()
		settings.SendBufferSettings.SequenceBufferSize = 0
		settings.ReceiveBufferSettings.WindowSizing = WindowSizingConstant
		settings.ReceiveBufferSettings.ApplyWindowSizing()
		settings.ReceiveBufferSettings.ReceiveQueueBudget = nil
		settings.ReceiveBufferSettings.AckCompressTimeout = 0
		return settings
	}
	senderSettings := newSettings()
	receiverSettings := newSettings()
	senderSettings.SendBufferSettings.SuppressGroupedAck = senderIsOlder(t)
	if configureSend != nil {
		configureSend(senderSettings.SendBufferSettings)
	}
	if configureReceive != nil {
		configureReceive(receiverSettings.ReceiveBufferSettings)
	}
	fixture := &windowRoundFixture{
		t:           t,
		ctx:         ctx,
		cancel:      cancel,
		sender:      NewClient(ctx, senderId(), NewNoContractClientOob(), senderSettings),
		receiver:    NewClient(ctx, receiverId(), NewNoContractClientOob(), receiverSettings),
		senderOut:   make(Route, 128),
		senderIn:    make(Route, 128),
		receiverOut: make(Route, 128),
		receiverIn:  make(Route, 128),
	}
	fixture.sender.ContractManager().AddNoContractPeer(fixture.receiver.ClientId())
	fixture.receiver.ContractManager().AddNoContractPeer(fixture.sender.ClientId())
	sendTransport := NewSendGatewayTransport()
	if len(sendCarrier) != 0 {
		sendTransport = NewSendGatewayTransportWithType(sendCarrier[0])
	}
	fixture.sendTransport = sendTransport
	fixture.sender.RouteManager().UpdateTransport(sendTransport, []Route{fixture.senderOut})
	fixture.sender.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{fixture.senderIn})
	fixture.receiver.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{fixture.receiverOut})
	fixture.receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{fixture.receiverIn})
	fixture.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		fixture.deliveredCount += len(frames)
	})
	t.Cleanup(func() {
		cancel()
		for _, done := range fixture.workerDones {
			<-done
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		for _, client := range []*Client{fixture.sender, fixture.receiver} {
			if err := client.CloseAndWait(closeCtx); err != nil {
				t.Errorf("close controlled window client: %v", err)
			}
		}
		for _, frame := range fixture.heldFrames {
			if frame.bytes != nil {
				MessagePoolReturn(frame.bytes)
				frame.bytes = nil
			}
		}
		for _, route := range []Route{fixture.senderOut, fixture.senderIn, fixture.receiverOut, fixture.receiverIn} {
			for len(route) != 0 {
				MessagePoolReturn(<-route)
			}
		}
	})
	return fixture
}

// Captures one already-published frame after all workers reach a wait boundary.
func (self *windowRoundFixture) take(route Route) *windowRoundFrame {
	self.t.Helper()
	synctest.Wait()
	select {
	case frameBytes := <-route:
		frame := self.decode(frameBytes)
		self.heldFrames = append(self.heldFrames, frame)
		if frame.pack == nil && frame.ack == nil {
			self.t.Fatalf("controlled wire frame contains neither Pack nor Ack")
		}
		self.seeHeld(frame.ack)
		return frame
	default:
		self.t.Fatal("controlled transition published no wire frame")
		return nil
	}
}

func (self *windowRoundFixture) decode(frameBytes []byte) *windowRoundFrame {
	self.t.Helper()
	frame := &windowRoundFrame{bytes: frameBytes}
	var transferFrame protocol.TransferFrame
	if err := ProtoUnmarshal(frameBytes, &transferFrame); err != nil {
		self.t.Fatalf("decode controlled wire frame: %v", err)
	}
	frame.pack = transferFrame.Pack
	frame.ack = transferFrame.Ack
	if legacy := transferFrame.Frame; legacy != nil {
		switch legacy.MessageType {
		case protocol.MessageType_TransferPack:
			frame.pack = &protocol.Pack{}
			if err := ProtoUnmarshal(legacy.MessageBytes, frame.pack); err != nil {
				self.t.Fatalf("decode controlled legacy Pack: %v", err)
			}
		case protocol.MessageType_TransferAck:
			frame.ack = &protocol.Ack{}
			if err := ProtoUnmarshal(legacy.MessageBytes, frame.ack); err != nil {
				self.t.Fatalf("decode controlled legacy Ack: %v", err)
			}
		}
	}
	return frame
}

// Transfers an owned wire share, then waits until the client has processed it.
func (self *windowRoundFixture) forward(frame *windowRoundFrame, route Route) {
	self.t.Helper()
	if frame.bytes == nil {
		self.t.Fatal("controlled wire share was already transferred")
	}
	if frame.pack != nil && route == self.receiverIn {
		self.noteForwarded(frame.pack)
	}
	route <- frame.bytes
	frame.bytes = nil
	synctest.Wait()
	if frame.pack != nil {
		self.takePromiseless(frame.pack)
	}
}

// A receiver that names all that it holds also answers a message that it keeps without a
// promise, or refuses. Takes that one answer off the wire if it promises nothing: it has no
// tag and no notice, is not that message's, and names what the last one named. All else
// stays, a second one too, for a test that wants the wire silent. So does a full connection,
// where another answer may wait for the place of the first that is taken. A test that needs
// this calls wantNoPromise, or TestReceiverKeepsItsRulesForAnOlderSender names it.
func (self *windowRoundFixture) takePromiseless(pack *protocol.Pack) {
	self.t.Helper()
	if self.everyAnswer || senderIsOlder(self.t) || len(self.receiverOut) == cap(self.receiverOut) {
		return
	}
	taken := false
	for range len(self.receiverOut) {
		answer := self.decode(<-self.receiverOut)
		if !taken && self.promisesNothing(answer.ack, pack) {
			taken = true
			self.promiseless = append(self.promiseless, answer.ack)
			MessagePoolReturn(answer.bytes)
		} else {
			self.receiverOut <- answer.bytes
		}
		self.seeHeld(answer.ack)
	}
}

func (self *windowRoundFixture) promisesNothing(ack *protocol.Ack, pack *protocol.Pack) bool {
	return ack != nil && ack.Held != nil && ack.Held.Arrival != nil && *ack.Held.Arrival == pack.SequenceNumber &&
		slices.Equal(ack.SequenceId, pack.SequenceId) && !ack.Selective && ack.MissingContractId == nil &&
		ack.Tag == nil && len(ack.EvictedSequenceNumbers) == 0 && !slices.Equal(ack.MessageId, pack.MessageId) && self.namesTheSame(ack)
}

func (self *windowRoundFixture) namesTheSame(ack *protocol.Ack) bool {
	held := heldMessagesOf(self.t, ack)
	var before sequenceRanges
	if newest := self.newestHeld[held.receiver]; newest != nil {
		before = newest.ranges
	}
	return len(held.ranges.without(before)) == 0 && (held.more || len(before.without(held.ranges)) == 0)
}

// A message goes to the receiver. A test that writes one past forward calls it too.
func (self *windowRoundFixture) noteForwarded(pack *protocol.Pack) {
	if self.forwarded == nil {
		self.forwarded = map[string]sequenceRanges{}
	}
	id := string(pack.SequenceId)
	self.forwarded[id] = self.forwarded[id].add(pack.SequenceNumber)
}

func (self *windowRoundFixture) seeHeld(ack *protocol.Ack) {
	if ack == nil || ack.Held == nil {
		return
	}
	held := heldMessagesOf(self.t, ack)
	if never := held.ranges.without(self.forwarded[string(ack.SequenceId)]); len(never) != 0 {
		self.t.Errorf("%v never went to the receiver, and are named as held: %+v", never, ack)
	}
	if newest := self.newestHeld[held.receiver]; newest == nil || newest.order < held.order {
		if self.newestHeld == nil {
			self.newestHeld = map[uint32]*readHeldMessages{}
		}
		self.newestHeld[held.receiver] = held
	}
}

// Captures the requested Pack, retaining any earlier recovery writes. Holding
// every copy of a gap prevents another recovery path from choosing its release.
func (self *windowRoundFixture) takePack(number uint64) *windowRoundFrame {
	self.t.Helper()
	for range cap(self.senderOut) {
		frame := self.take(self.senderOut)
		if frame.pack == nil || number < frame.pack.SequenceNumber {
			self.t.Fatalf("wanted Pack %d, got %+v", number, frame.pack)
		}
		if frame.pack.SequenceNumber == number {
			return frame
		}
	}
	self.t.Fatalf("Pack %d was hidden behind a full route of recovery writes", number)
	return nil
}

// One completed initial write per call prevents coalescing from changing the
// chosen sequence positions. Successful Send takes the application buffer.
func (self *windowRoundFixture) write(payloadByteCount int) *windowRoundFrame {
	self.t.Helper()
	if admitted, err := self.send(payloadByteCount); !admitted {
		self.t.Fatalf("controlled Pack %d was not admitted: %v", self.nextNumber, err)
	}
	pack := self.takePack(self.nextNumber)
	self.nextNumber += 1
	return pack
}

// Sends one application message and keeps caller ownership on refusal. The
// acknowledgement callback is counted only after successful terminal delivery.
func (self *windowRoundFixture) send(payloadByteCount int) (bool, error) {
	var frame *protocol.Frame
	if self.frameFactory != nil {
		frame = self.frameFactory(payloadByteCount)
	} else {
		frame = RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{
			Content: string(make([]byte, payloadByteCount)),
		})
	}
	admitted, err := self.sender.SendWithTimeoutDetailed(frame, self.receiver.ClientId(), func(err error) {
		if err == nil {
			self.ackedCount += 1
		}
	}, time.Second)
	if !admitted {
		MessagePoolReturn(frame.MessageBytes)
	}
	return admitted, err
}

// Drops exactly this captured physical write. Its decoded identity remains
// available to prove that a later actual resend repairs the intended gap.
func (self *windowRoundFixture) drop(frame *windowRoundFrame) {
	self.t.Helper()
	if frame.bytes == nil {
		self.t.Fatal("controlled drop no longer owns its frame")
	}
	MessagePoolReturn(frame.bytes)
	frame.bytes = nil
}

// Returns a recovery copy retained while later original Packs were selected.
// The original must have been dropped, so it cannot satisfy this recovery.
func (self *windowRoundFixture) recovery(frame *windowRoundFrame) *windowRoundFrame {
	self.t.Helper()
	if frame.bytes != nil {
		self.t.Fatal("the original Pack must be dropped before selecting its recovery")
	}
	var recovered *windowRoundFrame
	for _, held := range self.heldFrames {
		if held.bytes != nil && held.pack != nil && held.pack.SequenceNumber == frame.pack.SequenceNumber {
			recovered = held
			break
		}
	}
	if recovered == nil {
		recovered = self.takePack(frame.pack.SequenceNumber)
	}
	if !bytes.Equal(recovered.pack.SequenceId, frame.pack.SequenceId) ||
		!bytes.Equal(recovered.pack.MessageId, frame.pack.MessageId) {
		self.t.Fatal("recovery changed the dropped Pack's sequence or message identity")
	}
	return recovered
}

// Applies all acknowledgements from a completed receive transition. Tentative
// admissions and refusals are allowed to publish none.
func (self *windowRoundFixture) acknowledge() {
	self.t.Helper()
	synctest.Wait()
	for len(self.receiverOut) != 0 {
		self.forward(self.take(self.receiverOut), self.senderIn)
	}
}

// Releases subsequent traffic onto FIFO lanes with concurrent propagation and
// the caller's normal Ack compression. Quiescence orders the setting change
// before any new receive work; cleanup joins both bounded forwarding workers.
func (self *windowRoundFixture) startWire(ackDelay time.Duration, ackCompressTimeout time.Duration) {
	synctest.Wait()
	self.receiver.settings.ReceiveBufferSettings.AckCompressTimeout = ackCompressTimeout
	self.workerDones = append(self.workerDones,
		startLaneAckTestPump(self.ctx, self.senderOut, self.receiverIn, 0),
		startLaneAckTestPump(self.ctx, self.receiverOut, self.senderIn, ackDelay),
	)
}

// Offers a bounded remaining workload. It retains the original one-second
// admission deadline; shutdown joins the producer before closing the clients.
func (self *windowRoundFixture) offer(messageCount int, payloadByteCount int) {
	done := make(chan struct{})
	self.workerDones = append(self.workerDones, done)
	go func() {
		defer close(done)
		for index := range messageCount {
			if admitted, err := self.send(payloadByteCount); !admitted {
				if self.ctx.Err() == nil {
					self.t.Errorf("remaining message %d of %d was not admitted: %v", index, messageCount, err)
				}
				return
			}
		}
	}()
}

// Captures every owned ACK wire share in publication order. Feedback such
// as eviction withdrawals is not implied by a later cumulative or selective ACK.
func (self *windowRoundFixture) takeAcknowledgements() []*windowRoundFrame {
	self.t.Helper()
	acks := []*windowRoundFrame{self.take(self.receiverOut)}
	for len(self.receiverOut) != 0 {
		acks = append(acks, self.take(self.receiverOut))
	}
	for _, ack := range acks {
		if ack.ack == nil {
			self.t.Fatal("receiver published a Pack in place of its acknowledgement")
		}
	}
	return acks
}

// Delivers one Pack and captures the latest cumulative or selective Ack. This
// projection is only suitable when earlier feedback has no independent meaning.
func (self *windowRoundFixture) receive(frame *windowRoundFrame) *windowRoundFrame {
	self.t.Helper()
	self.forward(frame, self.receiverIn)
	acks := self.takeAcknowledgements()
	return acks[len(acks)-1]
}

// Looks up the only application sender after its initial wire write. Mutable
// sequence fields may be read only after a synctest quiescence barrier.
func (self *windowRoundFixture) sequence() *SendSequence {
	self.t.Helper()
	synctest.Wait()
	self.sender.sendBuffer.mutex.Lock()
	defer self.sender.sendBuffer.mutex.Unlock()
	for _, sequence := range self.sender.sendBuffer.sendSequencesBySequenceId {
		if sequence.destination == self.receiver.ClientId() {
			return sequence
		}
	}
	self.t.Fatal("controlled sender has no application sequence")
	return nil
}

// Reads the receiver corresponding to the controlled sender after its workers
// quiesce. Callers may then inspect the actual held set without polling it.
func (self *windowRoundFixture) receiveSequence() *ReceiveSequence {
	self.t.Helper()
	synctest.Wait()
	self.receiver.receiveBuffer.mutex.Lock()
	defer self.receiver.receiveBuffer.mutex.Unlock()
	for _, sequence := range self.receiver.receiveBuffer.receiveSequences {
		if sequence.source.SourceId == self.sender.ClientId() {
			return sequence
		}
	}
	self.t.Fatal("controlled receiver has no application sequence")
	return nil
}
