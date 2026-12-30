// What a node passes on (EXTENDER.md D1, D6).
//
// gossipsub remembers the id of a message for two minutes, and one that arrives
// after that, over a slow link or through a host that slept, is new to it: it is
// validated, delivered and relayed again.
//
// The operator signs a record and publishes it seconds later, and a mesh carries
// it in seconds. So a node relays a record or a revocation once
// (`relayMemory`), and none that was signed longer ago than
// `NodeSettings.MaxRelayAge`. The age is enough where the clocks are right, and the
// memory where one is not.
//
// What a node does not relay, it still learns from: the first copy of an old
// message is applied to the directory, which judges it as any other.
//
// The memory holds a bounded count of 8 byte hashes. Only a message whose root
// signature verified is entered, so a peer cannot fill it with messages of its
// own, and past the bound the oldest goes first.

package gossip

import (
	"context"
	"hash/maphash"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	pubsub "github.com/libp2p/go-libp2p-pubsub"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
)

// Remembers keys for a while, a bounded count of them. Safe for concurrent use.
type relayMemory struct {
	timeout  time.Duration
	maxCount int
	seed     maphash.Seed
	// what the add times count from
	startTime time.Time

	stateLock sync.Mutex
	hashes    map[uint64]struct{}
	// in the order they were added, from `head`
	entries []relayMemoryEntry
	head    int
}

type relayMemoryEntry struct {
	hash uint64
	// since the memory's startTime
	addTime time.Duration
}

func newRelayMemory(timeout time.Duration, maxCount int, now time.Time) *relayMemory {
	return &relayMemory{
		timeout:   timeout,
		maxCount:  maxCount,
		seed:      maphash.MakeSeed(),
		startTime: now,
		hashes:    map[uint64]struct{}{},
	}
}

// Whether `key` was added within the timeout and is still held.
func (self *relayMemory) contains(key []byte, now time.Time) bool {
	hash := maphash.Bytes(self.seed, key)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.expireWithLock(now)
	_, ok := self.hashes[hash]
	return ok
}

// Adds `key`, and reports whether it was not held before. A key that is held
// keeps the time it was first added at.
func (self *relayMemory) add(key []byte, now time.Time) bool {
	hash := maphash.Bytes(self.seed, key)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.expireWithLock(now)
	if _, ok := self.hashes[hash]; ok {
		return false
	}
	for self.maxCount <= len(self.hashes) {
		self.removeOldestWithLock()
	}
	self.hashes[hash] = struct{}{}
	self.entries = append(self.entries, relayMemoryEntry{hash: hash, addTime: now.Sub(self.startTime)})
	return true
}

func (self *relayMemory) expireWithLock(now time.Time) {
	expireTime := now.Sub(self.startTime) - self.timeout
	for self.head < len(self.entries) && self.entries[self.head].addTime <= expireTime {
		self.removeOldestWithLock()
	}
}

func (self *relayMemory) removeOldestWithLock() {
	delete(self.hashes, self.entries[self.head].hash)
	self.head += 1
	// the room of the removed entries is used again once it is half of the list,
	// so a removal moves one entry on average
	if len(self.entries) <= 2*self.head {
		self.entries = self.entries[:copy(self.entries, self.entries[self.head:])]
		self.head = 0
	}
}

// The topic's validator: what `validate` accepts is relayed once, while it is
// new. The first copy of a message that is too old to relay is applied to the
// directory here, since gossipsub delivers only what it relays.
//
// Every id judged here is remembered too, and an announcement of it is not
// answered with a request (`Node.inspectRpc`): that copy would be judged as this
// one was.
func (self *Node) validateRelay(ctx context.Context, from peer.ID, message *pubsub.Message) pubsub.ValidationResult {
	result := self.validate(ctx, from, message)
	if result != pubsub.ValidationAccept || from == self.host.ID() {
		// what this node publishes itself goes out whatever its age, so a queue
		// that had to wait drains
		return result
	}
	gossipMessage := &protocol.ExtenderGossipMessage{}
	if err := proto.Unmarshal(message.GetData(), gossipMessage); err != nil {
		return pubsub.ValidationReject
	}
	relays := self.relays(pubsub.DefaultMsgIdFn(message.Message), gossipMessage)
	if hook := self.settings.relayJudgedHook; hook != nil {
		hook(message, relays)
	}
	if !relays {
		return pubsub.ValidationIgnore
	}
	return pubsub.ValidationAccept
}

func (self *Node) relays(messageId string, message *protocol.ExtenderGossipMessage) bool {
	now := self.settings.Now()
	self.relayedMessageIds.add([]byte(messageId), now)
	// the signed body is the same in every copy, whoever published it and
	// however often
	signedBody, issueTime, err := gossipMessageBody(message)
	if err != nil || !self.relayedBodies.add(signedBody, now) {
		return false
	}
	if now.Sub(issueTime) <= self.settings.MaxRelayAge {
		return true
	}
	if _, err := self.settings.Directory.ApplySource(message, connect.ExtenderSourceGossip); err != nil {
		self.log.Infof("[gossip]apply err = %s\n", err)
	}
	return false
}

// What the root key signed in a record or a revocation, and when.
func gossipMessageBody(message *protocol.ExtenderGossipMessage) ([]byte, time.Time, error) {
	if record := message.GetRecord(); record != nil {
		body := &protocol.ExtenderRecordBody{}
		if err := proto.Unmarshal(record.GetBody(), body); err != nil {
			return nil, time.Time{}, err
		}
		return record.GetBody(), time.UnixMilli(int64(body.IssueTimeMs)), nil
	}
	body := &protocol.ExtenderRevocationBody{}
	if err := proto.Unmarshal(message.GetRevocation().GetBody(), body); err != nil {
		return nil, time.Time{}, err
	}
	return message.GetRevocation().GetBody(), time.UnixMilli(int64(body.IssueTimeMs)), nil
}
