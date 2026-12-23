package connect

// One client's sends share a bounded pool of envelopes (Client.takeSendPack),
// so an envelope returned twice, or touched after its return, mixes one send
// with another. transfer_send_pack_envelope_test.go pins each return with one
// send at a time; here many goroutines send at once, through every kind of
// send and every way one ends, and each send checks that what happened to it
// was its own. Run it with -race: an envelope touched after its return is a
// data race with the send that took it next.
//
// The senders share no state of the test, neither a lock nor a counter: one
// would order them, and hide a race between them. Time is the synctest
// bubble's, so a timeout passes only once nothing can run, whatever the load.

import (
	"context"
	"encoding/binary"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

const (
	sendPackReuseKindSingle = iota
	sendPackReuseKindBatch
	sendPackReuseKindGroup
	sendPackReuseKindRaw
	sendPackReuseKindCount
)

const (
	sendPackReuseWaitNone = iota
	sendPackReuseWaitTimeout
	// the context is canceled before the send
	sendPackReuseWaitCanceled
	// the context expires during the send, or is canceled once it returns,
	// while an accepted Pack may still wait for its sequence
	sendPackReuseWaitExpiring
	sendPackReuseWaitUnbounded
	sendPackReuseWaitCount
)

const (
	// twice the pool, so envelopes are both reused and dropped
	sendPackReuseSenderCount = 2 * rawSendPackPoolCapacity
	sendPackReusePeerCount   = 2
	// every kind, with and without an acknowledgement, with every wait, to
	// every peer and to the client itself
	sendPackReuseCaseCount = sendPackReuseKindCount * 2 * sendPackReuseWaitCount * (sendPackReusePeerCount + 1)
	// the first sender's attempts between closes of the running sequences,
	// and before the close of the client
	sendPackReuseFlushAttemptCount = 45
	sendPackReuseCloseAttemptCount = 2 * sendPackReuseCaseCount
	// each sender's attempts on the closed client: one of each kind, with and
	// without an acknowledgement
	sendPackReuseClosedAttemptCount = sendPackReuseKindCount * 2
	// the link stops for longer than a send waits
	sendPackReuseTimeout         = time.Millisecond
	sendPackReuseLinkStopTime    = 5 * time.Millisecond
	sendPackReuseLinkStopCadence = 24
)

// A message's length and content follow from its id, so a receiver can tell a
// whole message from one that shares bytes with another.
func newSendPackReuseMessage(messageId uint64) []byte {
	messageBytes := MessagePoolGet(sendPackReuseMessageByteCount(messageId))
	// not an ip version, so no policy reads the message as a packet
	messageBytes[0] = 0
	binary.BigEndian.PutUint64(messageBytes[1:9], messageId)
	for i := 9; i < len(messageBytes); i += 1 {
		messageBytes[i] = sendPackReuseMessageByte(messageId, i)
	}
	return messageBytes
}

func sendPackReuseMessageByteCount(messageId uint64) int {
	return 16 + int(messageId%1201)
}

func sendPackReuseMessageByte(messageId uint64, i int) byte {
	return byte(messageId%251) + byte(7*i)
}

func parseSendPackReuseMessage(messageBytes []byte) (messageId uint64, ok bool) {
	if len(messageBytes) < 9 || messageBytes[0] != 0 {
		return 0, false
	}
	messageId = binary.BigEndian.Uint64(messageBytes[1:9])
	if len(messageBytes) != sendPackReuseMessageByteCount(messageId) {
		return messageId, false
	}
	for i := 9; i < len(messageBytes); i += 1 {
		if messageBytes[i] != sendPackReuseMessageByte(messageId, i) {
			return messageId, false
		}
	}
	return messageId, true
}

// One send and what became of it. Its sender owns it, and its acknowledgement
// comes from any goroutine.
type sendPackReuseSend struct {
	kind int
	ack  bool
	// the index of the client it is for, the peers' first and then its own
	destinationIndex int
	messageIds       []uint64
	// second owners of the messages of some sends, which show at the end that
	// the client gave up its own
	witnesses   [][]byte
	accepted    bool
	afterClose  bool
	resultCount atomic.Int64
	// results without an error
	successCount atomic.Int64
	// a raw send's result with the value of another
	otherValueCount atomic.Int64
}

func (self *sendPackReuseSend) ackValue() ByteCount {
	return ByteCount(self.messageIds[0])
}

func (self *sendPackReuseSend) ackResult(err error) {
	if err == nil {
		self.successCount.Add(1)
	}
	self.resultCount.Add(1)
}

func (self *sendPackReuseSend) sendAckResult(value ByteCount, err error) {
	if value != self.ackValue() {
		self.otherValueCount.Add(1)
	}
	self.ackResult(err)
}

// What one client received. Safe for concurrent use.
type sendPackReuseReceiver struct {
	stateLock       sync.Mutex
	messageIdCounts map[uint64]int
	alteredCount    int
}

func (self *sendPackReuseReceiver) receive(_ TransferPath, frames []*protocol.Frame, _ Peer) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, frame := range frames {
		if frame.MessageType != protocol.MessageType_IpIpPacketToProvider {
			continue
		}
		messageId, ok := parseSendPackReuseMessage(frame.MessageBytes)
		if ok {
			self.messageIdCounts[messageId] += 1
		} else {
			self.alteredCount += 1
		}
	}
}

// Carries the client's wires to one peer, and stops for a while after every
// few of them, so that the sends behind it queue, fill their admission and
// time out. Stops at hold until resume.
func runSendPackReuseLink(ctx context.Context, from Route, to Route, hold <-chan struct{}, resume <-chan struct{}) {
	for wireCount := 1; ; wireCount += 1 {
		select {
		case <-ctx.Done():
			return
		case <-hold:
			hold = nil
			select {
			case <-ctx.Done():
				return
			case <-resume:
			}
		case wire := <-from:
			select {
			case <-ctx.Done():
				MessagePoolReturn(wire)
				return
			case to <- wire:
			}
			if wireCount%sendPackReuseLinkStopCadence == 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(sendPackReuseLinkStopTime):
				}
			}
		}
	}
}

// Sends one case and checks a refused one: its frames are as they were, and
// its messages have no other owner.
func sendPackReuseCase(t *testing.T, client *Client, destinationIds []Id, caseIndex int, nextMessageId func() uint64) *sendPackReuseSend {
	send := &sendPackReuseSend{
		kind:             caseIndex % sendPackReuseKindCount,
		ack:              caseIndex/sendPackReuseKindCount%2 == 0,
		destinationIndex: caseIndex / (sendPackReuseKindCount * 2 * sendPackReuseWaitCount) % len(destinationIds),
	}
	frameCount := 1
	switch send.kind {
	case sendPackReuseKindBatch:
		frameCount = 2 + caseIndex%3
	case sendPackReuseKindGroup:
		// up to more than one wire holds
		frameCount = 1 + caseIndex%(sendPackH1GroupMaxFrames+4)
	}
	frames := make([]*protocol.Frame, frameCount)
	messages := make([][]byte, frameCount)
	for i := range frames {
		messageId := nextMessageId()
		send.messageIds = append(send.messageIds, messageId)
		messages[i] = newSendPackReuseMessage(messageId)
		frames[i] = &protocol.Frame{
			MessageType:  protocol.MessageType_IpIpPacketToProvider,
			MessageBytes: messages[i],
			Raw:          true,
		}
		// the others' roots go back to the pool and are reused at once
		if caseIndex%4 == caseIndex/sendPackReuseCaseCount%4 {
			send.witnesses = append(send.witnesses, MessagePoolShareReadOnly(messages[i]))
		}
	}
	sentFrames := slices.Clone(frames)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timeout := time.Duration(-1)
	switch caseIndex / (sendPackReuseKindCount * 2) % sendPackReuseWaitCount {
	case sendPackReuseWaitNone:
		timeout = 0
	case sendPackReuseWaitTimeout:
		timeout = sendPackReuseTimeout
	case sendPackReuseWaitCanceled:
		cancel()
	case sendPackReuseWaitExpiring:
		expiringCtx, expiringCancel := context.WithTimeout(ctx, sendPackReuseTimeout)
		defer expiringCancel()
		ctx = expiringCtx
	}
	opts := []any{Ctx(ctx)}
	if !send.ack {
		opts = append(opts, NoAck())
	}
	send.afterClose = client.ctx.Err() != nil

	destinationId := destinationIds[send.destinationIndex]
	switch send.kind {
	case sendPackReuseKindSingle:
		send.accepted = client.SendWithTimeout(frames[0], destinationId, send.ackResult, timeout, opts...)
	case sendPackReuseKindBatch:
		send.accepted = client.SendMultiWithTimeout(frames, destinationId, send.ackResult, timeout, opts...)
	case sendPackReuseKindGroup:
		send.accepted, _ = client.sendGroupWithTimeoutDetailed(frames, destinationId, send.ackResult, timeout, opts...)
	case sendPackReuseKindRaw:
		send.accepted, _ = client.sendRawToWithTimeoutDetailed(
			frames[0].MessageType, messages[0], destinationId, MultiHopId{}, send, send.ackValue(), timeout, opts...,
		)
	}
	if send.accepted {
		return send
	}

	for i, sentFrame := range sentFrames {
		messageId, ok := parseSendPackReuseMessage(messages[i])
		if frames[i] != sentFrame ||
			sentFrame.MessageType != protocol.MessageType_IpIpPacketToProvider || !sentFrame.Raw ||
			unsafe.SliceData(sentFrame.MessageBytes) != unsafe.SliceData(messages[i]) ||
			len(sentFrame.MessageBytes) != len(messages[i]) ||
			!ok || messageId != send.messageIds[i] {
			t.Errorf("a refused send of kind %d changed frame %d of %d", send.kind, i, frameCount)
		}
	}
	for _, witness := range send.witnesses {
		MessagePoolReturn(witness)
	}
	send.witnesses = nil
	for i, message := range messages {
		if !MessagePoolReturn(message) {
			t.Errorf("a refused send of kind %d kept message %d of %d", send.kind, i, frameCount)
		}
	}
	return send
}

// Many senders on one client until it closes. With closeWaiting the links stop
// first, and the client closes once every sender waits in a send; without it
// the client closes while they run.
func runConcurrentSendPackReuse(t *testing.T, closeWaiting bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		violationCount := MessagePoolViolationCount()
		budget := NewTransferMemoryBudget(mib(8))
		countedByteCount := budget.CountedByteCount()
		usedByteCount := budget.UsedByteCount()

		newClient := func(configure func(settings *ClientSettings)) (*Client, *sendPackReuseReceiver) {
			settings := DefaultClientSettings()
			settings.Log = NewNoopLogger()
			settings.EncryptionSettings.Mode = EncryptionModeOff
			settings.SkipClientKeyPublication = true
			if configure != nil {
				configure(settings)
			}
			client := NewClient(context.Background(), NewId(), NewNoContractClientOob(), settings)
			receiver := &sendPackReuseReceiver{messageIdCounts: map[uint64]int{}}
			client.AddReceiveCallback(receiver.receive)
			return client, receiver
		}
		closeClient := func(client *Client) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := client.CloseAndWait(ctx); err != nil {
				t.Error(err)
			}
		}

		client, clientReceiver := newClient(func(settings *ClientSettings) {
			// a full admission is ordinary at this depth
			settings.SendBufferSettings.SequenceBufferSize = 4
			settings.SendBufferSettings.ResendQueueBudget = budget
		})
		linkCtx, linkCancel := context.WithCancel(context.Background())
		defer linkCancel()
		hold := make(chan struct{})
		resume := make(chan struct{})
		toClient := make(Route, 64)
		client.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{toClient})
		routes := []Route{toClient}
		peers := []*Client{}
		destinationIds := []Id{}
		receivers := []*sendPackReuseReceiver{}
		var links sync.WaitGroup
		for range sendPackReusePeerCount {
			peer, receiver := newClient(nil)
			fromClient := make(Route, 4)
			toPeer := make(Route, 4)
			client.ContractManager().AddNoContractPeer(peer.ClientId())
			client.RouteManager().UpdateTransport(
				NewSendClientTransport(DestinationId(peer.ClientId())),
				[]Route{fromClient},
			)
			peer.ContractManager().AddNoContractPeer(client.ClientId())
			peer.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{toPeer})
			peer.RouteManager().UpdateTransport(NewSendGatewayTransport(), []Route{toClient})
			links.Go(func() {
				runSendPackReuseLink(linkCtx, fromClient, toPeer, hold, resume)
			})
			routes = append(routes, fromClient, toPeer)
			peers = append(peers, peer)
			destinationIds = append(destinationIds, peer.ClientId())
			receivers = append(receivers, receiver)
		}
		destinationIds = append(destinationIds, client.ClientId())
		receivers = append(receivers, clientReceiver)

		closeNow := make(chan struct{})
		senderSends := make([][]*sendPackReuseSend, sendPackReuseSenderCount)
		var senders sync.WaitGroup
		for senderIndex := range sendPackReuseSenderCount {
			senders.Go(func() {
				messageId := uint64(senderIndex) << 32
				nextMessageId := func() uint64 {
					messageId += 1
					return messageId
				}
				closedAttemptCount := 0
				for attempt := 0; closedAttemptCount < sendPackReuseClosedAttemptCount; attempt += 1 {
					if senderIndex == 0 {
						if attempt%sendPackReuseFlushAttemptCount == sendPackReuseFlushAttemptCount-1 {
							client.Flush()
						}
						if attempt == sendPackReuseCloseAttemptCount {
							close(closeNow)
						}
					}
					// the senders start apart in the cases
					caseIndex := attempt + senderIndex*(sendPackReuseCaseCount/sendPackReuseSenderCount)
					send := sendPackReuseCase(t, client, destinationIds, caseIndex, nextMessageId)
					if send.afterClose {
						closedAttemptCount += 1
					}
					senderSends[senderIndex] = append(senderSends[senderIndex], send)
				}
			})
		}

		<-closeNow
		if closeWaiting {
			close(hold)
			synctest.Wait()
		}
		closeClient(client)
		senders.Wait()
		close(resume)
		// past every stop of the links: what was written has arrived
		time.Sleep(time.Second)
		synctest.Wait()

		for receiverIndex, receiver := range receivers {
			if receiver.alteredCount != 0 {
				t.Errorf("client %d received %d messages no one sent", receiverIndex, receiver.alteredCount)
			}
		}
		var acceptedCounts [sendPackReuseKindCount][2]int
		refusedCount := 0
		refusedAfterCloseCount := 0
		acknowledgedCount := 0
		closedCount := 0
		for _, sends := range senderSends {
			for _, send := range sends {
				resultCount := send.resultCount.Load()
				acknowledged := send.ack && 0 < send.successCount.Load()
				for receiverIndex, receiver := range receivers {
					for _, messageId := range send.messageIds {
						receivedCount := receiver.messageIdCounts[messageId]
						delete(receiver.messageIdCounts, messageId)
						switch {
						case receivedCount != 0 && receiverIndex != send.destinationIndex:
							t.Errorf("message %x of a send of kind %d reached client %d, want %d",
								messageId, send.kind, receiverIndex, send.destinationIndex)
						case receivedCount != 0 && !send.accepted:
							t.Errorf("message %x of a refused send of kind %d was delivered", messageId, send.kind)
						case 1 < receivedCount:
							t.Errorf("message %x of a send of kind %d was delivered %d times",
								messageId, send.kind, receivedCount)
						case receivedCount == 0 && acknowledged && receiverIndex == send.destinationIndex:
							t.Errorf("message %x of a send of kind %d was acknowledged and not delivered",
								messageId, send.kind)
						}
					}
				}
				if send.otherValueCount.Load() != 0 {
					t.Error("a raw send was completed with the value of another")
				}
				for _, witness := range send.witnesses {
					if !MessagePoolReturn(witness) {
						t.Errorf("an accepted send of kind %d still holds its message", send.kind)
					}
				}
				if !send.accepted {
					if resultCount != 0 {
						t.Errorf("a refused send of kind %d was completed %d times", send.kind, resultCount)
					}
					if send.afterClose {
						refusedAfterCloseCount += 1
					} else {
						refusedCount += 1
					}
					continue
				}
				if resultCount != 1 {
					t.Errorf("a send of kind %d (acknowledged %t) was completed %d times, want once",
						send.kind, send.ack, resultCount)
				}
				ackIndex := 0
				if send.ack {
					ackIndex = 1
				}
				acceptedCounts[send.kind][ackIndex] += 1
				if acknowledged {
					acknowledgedCount += 1
				} else if send.ack {
					closedCount += 1
				}
			}
		}
		for receiverIndex, receiver := range receivers {
			if 0 < len(receiver.messageIdCounts) {
				t.Errorf("client %d received %d messages that no send holds", receiverIndex, len(receiver.messageIdCounts))
			}
		}

		envelopes := map[*SendPack]bool{}
		for 0 < len(client.rawSendPacks) {
			envelope := <-client.rawSendPacks
			if envelopes[envelope] {
				t.Error("an envelope is in the pool twice")
			}
			envelopes[envelope] = true
			if !reflect.ValueOf(envelope).Elem().IsZero() {
				t.Error("an envelope in the pool was written after its return")
			}
		}
		if endByteCount := budget.CountedByteCount(); endByteCount != countedByteCount {
			t.Errorf("the closed client counts %d bytes, want %d", endByteCount, countedByteCount)
		}
		if endByteCount := budget.UsedByteCount(); endByteCount != usedByteCount {
			t.Errorf("the closed client holds %d bytes, want %d", endByteCount, usedByteCount)
		}
		if endCount := MessagePoolViolationCount(); endCount != violationCount {
			t.Errorf("%d message pool violations", endCount-violationCount)
		}

		// the run did what it is for
		for kind, counts := range acceptedCounts {
			if counts[0] == 0 || counts[1] == 0 {
				t.Errorf("sends of kind %d accepted without and with an acknowledgement: %v", kind, counts)
			}
		}
		if refusedCount == 0 || refusedAfterCloseCount == 0 {
			t.Errorf("%d sends refused before the close and %d after it", refusedCount, refusedAfterCloseCount)
		}
		if acknowledgedCount == 0 || closedCount == 0 {
			t.Errorf("%d sends acknowledged and %d closed before their acknowledgement", acknowledgedCount, closedCount)
		}
		if len(envelopes) == 0 {
			t.Error("no envelope was returned")
		}
		if totalByteCount, _ := budget.CountedCounts(); totalByteCount == countedByteCount {
			t.Error("no queued Pack was counted")
		}
		writeCount := client.sendNoAckWriteCount.Load()
		fastPathWriteCount := client.sendNoAckFastPathWriteCount.Load()
		if fastPathWriteCount == 0 || writeCount == fastPathWriteCount {
			t.Errorf("%d of %d no-acknowledgement writes on the fast path, want some and not all",
				fastPathWriteCount, writeCount)
		}
		t.Logf("accepted by kind (without, with an acknowledgement) %v; refused %d, after the close %d; acknowledged %d, closed %d; no-acknowledgement writes %d, %d on the fast path",
			acceptedCounts, refusedCount, refusedAfterCloseCount, acknowledgedCount, closedCount, writeCount, fastPathWriteCount)

		for _, peer := range peers {
			closeClient(peer)
		}
		linkCancel()
		links.Wait()
		for _, route := range routes {
			for 0 < len(route) {
				MessagePoolReturn(<-route)
			}
		}
	})
}

// Concurrent sends of every kind each keep their own envelope, frames and
// completion, and the client closes while they run.
func TestConcurrentSendsKeepTheirOwnEnvelopes(t *testing.T) {
	runConcurrentSendPackReuse(t, false)
}

// The same with every sender waiting in a send when the client closes.
func TestConcurrentSendsKeepTheirOwnEnvelopesWhenClosedWaiting(t *testing.T) {
	runConcurrentSendPackReuse(t, true)
}
