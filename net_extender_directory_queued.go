package connect

// What the directory's subscribers have queued, counted (owner 2026-12-19:
// count all, limit the big).
//
// Every subscriber is given the same message (publishWithLock) and takes its
// queue in order, so a queue holds the messages published last, and the
// deepest one holds every message that is in any. However many subscribers
// there are, and however slow, together they hold at most
// ExtenderDirectorySubscribeBufferCount messages. So the directory counts
// those, each once: a ledger of each stream's own would count one message as
// often as it is queued, up to the feed server's 256 subscribers.
//
// A queued message is often the directory's own too, and is then counted with
// its identity (extenderDirectoryRecord.byteCount). It is the queues' alone
// once the directory has replaced it, let it go, or encoded it for the store,
// which holds an equal message in its place (storeBytesWithLock): with a store
// that is one save after the apply. A directory that serves no proofs holds a
// copy without the proof, which shares the other fields
// (ExtenderRecordWithoutPostQuantumProof). What the directory holds of each is
// looked at again wherever what it holds is settled (settleHeldWithLock).
//
// A consumer takes a message without telling the directory, so the count is
// read off the queues' own depths, with no lock. It is counted and never
// refused: the queue's length bounds it.
//
// Not counted: the message a stream has taken and is writing, which is the
// extender server's as the stream's connection is.

import (
	"crypto/ed25519"
	"encoding/hex"
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/urnetwork/connect/protocol"
)

// The live subscriptions with what was published to them, replaced whole when
// a subscription comes or goes.
type extenderDirectorySubscribers struct {
	subscriptions []*extenderDirectorySubscription
	published     *extenderPublishedMessages
}

// The messages published last, as many as a queue holds. Each is here as its
// size and not itself, so a message lives no longer than the queues it is in.
type extenderPublishedMessages struct {
	// under the directory's state lock
	messages []extenderPublishedMessage

	// what each message takes beyond what the directory holds of it, as last
	// settled, and the messages ever published, which any goroutine may read
	byteCounts []atomic.Int64
	count      atomic.Int64
}

// The published messages for queues of bufferCount each (the directory's
// SubscribeBufferCount), at least one.
func newExtenderPublishedMessages(bufferCount int) *extenderPublishedMessages {
	bufferCount = max(1, bufferCount)
	return &extenderPublishedMessages{
		messages:   make([]extenderPublishedMessage, bufferCount),
		byteCounts: make([]atomic.Int64, bufferCount),
	}
}

// What the messages' notes take.
func (self *extenderPublishedMessages) byteCount() ByteCount {
	return heapSlotByteCount[extenderPublishedMessages]() +
		HeapObjectByteCount(cap(self.messages)*int(unsafe.Sizeof(extenderPublishedMessage{}))) +
		HeapObjectByteCount(cap(self.byteCounts)*int(unsafe.Sizeof(atomic.Int64{})))
}

// One published record or revocation.
type extenderPublishedMessage struct {
	// a key of another size is found for none, and its message counted whole
	publicKey  [ed25519.PublicKeySize]byte
	revocation bool
	// where the signed message and its body are, to tell whether the directory
	// holds the same ones. They keep nothing alive; while the message is in a
	// queue nothing else can be there, and they are read only then
	messageAddress uintptr
	bodyAddress    uintptr

	// the gossip message around the signed one
	envelopeByteCount ByteCount
	// the signed message's structure and its proof
	messageByteCount ByteCount
	// its body, root signature and root key id
	fieldsByteCount ByteCount
}

func newExtenderPublishedMessage(publicKey []byte, message *protocol.ExtenderGossipMessage) extenderPublishedMessage {
	published := extenderPublishedMessage{
		envelopeByteCount: heapSlotByteCount[protocol.ExtenderGossipMessage](),
	}
	copy(published.publicKey[:], publicKey)
	var signed extenderSignedMessage
	unknownByteCount := 0
	if revocation := message.GetRevocation(); revocation != nil {
		signed = revocation
		unknownByteCount = len(revocation.ProtoReflect().GetUnknown())
		published.revocation = true
		published.messageAddress = uintptr(unsafe.Pointer(revocation))
		published.envelopeByteCount += heapSlotByteCount[protocol.ExtenderGossipMessage_Revocation]()
		published.messageByteCount = heapSlotByteCount[protocol.ExtenderRevocation]()
	} else {
		record := message.GetRecord()
		signed = record
		unknownByteCount = len(record.ProtoReflect().GetUnknown())
		published.messageAddress = uintptr(unsafe.Pointer(record))
		published.envelopeByteCount += heapSlotByteCount[protocol.ExtenderGossipMessage_Record]()
		published.messageByteCount = heapSlotByteCount[protocol.ExtenderRecord]()
	}
	published.bodyAddress = uintptr(unsafe.Pointer(unsafe.SliceData(signed.GetBody())))
	published.messageByteCount += heapBlockByteCount(cap(signed.GetPostQuantumProof())) + heapBlockByteCount(unknownByteCount)
	published.fieldsByteCount = heapBlockByteCount(cap(signed.GetBody())) +
		heapBlockByteCount(cap(signed.GetRootSignature())) +
		heapBlockByteCount(cap(signed.GetRootKeyId()))
	return published
}

// Whether anything is subscribed, which is what a message is built for.
func (self *ExtenderDirectory) subscribed() bool {
	return self.subscribers.Load() != nil
}

// Replaces the live subscriptions. The published messages go with the last.
func (self *ExtenderDirectory) setSubscriptionsWithLock(subscriptions []*extenderDirectorySubscription) {
	if len(subscriptions) == 0 {
		self.subscribers.Store(nil)
		return
	}
	next := &extenderDirectorySubscribers{
		// its own array, at its own size
		subscriptions: slices.Clone(subscriptions),
	}
	if subscribers := self.subscribers.Load(); subscribers != nil {
		next.published = subscribers.published
	} else {
		next.published = newExtenderPublishedMessages(self.settings.SubscribeBufferCount)
	}
	self.subscribers.Store(next)
}

func (self *ExtenderDirectory) addSubscriptionWithLock(subscription *extenderDirectorySubscription) {
	subscriptions := []*extenderDirectorySubscription{subscription}
	if subscribers := self.subscribers.Load(); subscribers != nil {
		subscriptions = append(subscriptions, subscribers.subscriptions...)
	}
	self.setSubscriptionsWithLock(subscriptions)
}

// Ends one subscription, whose consumer then reads its channel closed. Safe
// for one that has already ended.
func (self *ExtenderDirectory) removeSubscriptionWithLock(subscription *extenderDirectorySubscription) {
	if subscription.closed {
		return
	}
	subscription.closed = true
	close(subscription.messages)
	self.setSubscriptionsWithLock(slices.DeleteFunc(
		slices.Clone(self.subscribers.Load().subscriptions),
		func(other *extenderDirectorySubscription) bool {
			return other == subscription
		},
	))
}

// The depth of the deepest queue.
func (self *extenderDirectorySubscribers) depth() int {
	depth := 0
	for _, subscription := range self.subscriptions {
		depth = max(depth, len(subscription.messages))
	}
	return depth
}

// Notes a message before it is queued, whole: the settle that ends the event
// takes off what the directory holds of it.
func (self *extenderPublishedMessages) add(message extenderPublishedMessage) {
	count := self.count.Load()
	i := count % int64(len(self.messages))
	self.messages[i] = message
	self.byteCounts[i].Store(message.envelopeByteCount + message.messageByteCount + message.fieldsByteCount)
	self.count.Store(count + 1)
}

// What the queues hold beyond what the directory does. It takes no lock and
// allocates nothing.
func (self *ExtenderDirectory) queuedByteCount() ByteCount {
	subscribers := self.subscribers.Load()
	if subscribers == nil {
		return 0
	}
	// the depth first: every message it counts is published by then
	depth := int64(subscribers.depth())
	count := subscribers.published.count.Load()
	byteCount := ByteCount(0)
	for i := count - depth; i < count; i += 1 {
		byteCount += subscribers.published.byteCounts[i%int64(len(subscribers.published.byteCounts))].Load()
	}
	return byteCount
}

// Looks at what the directory holds of each queued message, after what it
// holds changed.
func (self *ExtenderDirectory) settleQueuedWithLock(subscribers *extenderDirectorySubscribers) {
	published := subscribers.published
	count := published.count.Load()
	for i := count - int64(subscribers.depth()); i < count; i += 1 {
		at := i % int64(len(published.messages))
		message := &published.messages[at]
		published.byteCounts[at].Store(self.queuedMessageByteCountWithLock(message))
	}
}

// What one queued message takes beyond what the directory holds of it.
func (self *ExtenderDirectory) queuedMessageByteCountWithLock(message *extenderPublishedMessage) ByteCount {
	var keyHex [2 * ed25519.PublicKeySize]byte
	hex.Encode(keyHex[:], message.publicKey[:])
	var messageAddress, bodyAddress uintptr
	if keyRecord := self.keyHexRecords[string(keyHex[:])]; keyRecord != nil {
		if message.revocation {
			messageAddress = uintptr(unsafe.Pointer(keyRecord.revocation))
			bodyAddress = uintptr(unsafe.Pointer(unsafe.SliceData(keyRecord.revocation.GetBody())))
		} else {
			messageAddress = uintptr(unsafe.Pointer(keyRecord.record))
			bodyAddress = uintptr(unsafe.Pointer(unsafe.SliceData(keyRecord.record.GetBody())))
		}
	}
	switch {
	case messageAddress == message.messageAddress:
		return message.envelopeByteCount
	case bodyAddress == message.bodyAddress:
		return message.envelopeByteCount + message.messageByteCount
	default:
		return message.envelopeByteCount + message.messageByteCount + message.fieldsByteCount
	}
}

// What the subscriptions take beside the messages queued.
func (self *extenderDirectorySubscribers) byteCount() ByteCount {
	const (
		pointerByteCount = int(unsafe.Sizeof(uintptr(0)))
		// a channel beside its slots, a fact of the runtime
		channelByteCount = 112
		// the unsubscribe its consumer holds: its code, the directory and the
		// subscription
		unsubscribeByteCount = 3 * pointerByteCount
	)
	byteCount := heapSlotByteCount[extenderDirectorySubscribers]() + self.published.byteCount() +
		HeapObjectByteCount(cap(self.subscriptions)*pointerByteCount)
	for _, subscription := range self.subscriptions {
		byteCount += heapSlotByteCount[extenderDirectorySubscription]() +
			channelByteCount + HeapObjectByteCount(cap(subscription.messages)*pointerByteCount) +
			HeapObjectByteCount(unsubscribeByteCount)
	}
	return byteCount
}
