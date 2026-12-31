// What a node passes on (node_relay.go).

package gossip

import (
	"context"
	"encoding/binary"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"

	ma "github.com/multiformats/go-multiaddr"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
)

// A clock that a test moves by hand while the node reads it.
type testRelayClock struct {
	unixNano atomic.Int64
}

func newTestRelayClock(now time.Time) *testRelayClock {
	clock := &testRelayClock{}
	clock.unixNano.Store(now.UnixNano())
	return clock
}

func (self *testRelayClock) now() time.Time {
	return time.Unix(0, self.unixNano.Load())
}

func (self *testRelayClock) advance(duration time.Duration) {
	self.unixNano.Add(int64(duration))
}

// One message of the topic as `publisher` signs and numbers it.
func newTestTopicMessage(
	t *testing.T,
	publisher *testKey,
	sequenceNumber uint64,
	message *protocol.ExtenderGossipMessage,
) *pubsubpb.Message {
	t.Helper()
	data, err := proto.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	peerId, err := PeerIdForExtenderPublicKey(publisher.publicKey)
	if err != nil {
		t.Fatal(err)
	}
	topicName := Topic(testNetworkHost)
	topicMessage := &pubsubpb.Message{
		From:  []byte(peerId),
		Data:  data,
		Seqno: binary.BigEndian.AppendUint64(nil, sequenceNumber),
		Topic: &topicName,
	}
	messageBytes, err := proto.Marshal(topicMessage)
	if err != nil {
		t.Fatal(err)
	}
	privateKey, err := privateKeyForSeed(publisher.seed)
	if err != nil {
		t.Fatal(err)
	}
	if topicMessage.Signature, err = privateKey.Sign(append([]byte(pubsub.SignPrefix), messageBytes...)); err != nil {
		t.Fatal(err)
	}
	return topicMessage
}

func newTestRecordMessage(record *protocol.ExtenderRecord) *protocol.ExtenderGossipMessage {
	return &protocol.ExtenderGossipMessage{
		Message: &protocol.ExtenderGossipMessage_Record{Record: record},
	}
}

// The validator as gossipsub calls it, which is once for a message it does not
// remember. A record is relayed while it is new and once, whoever publishes it
// again and whenever it comes back, and a revocation the same.
func TestGossipNodeRelaysASignedMessageOnceWhileItIsNew(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rootKey := newTestKey(t)
	first, second := newTestKey(t), newTestKey(t)
	// longer than gossipsub remembers a message
	const returnTimeout = 150 * time.Second

	revocation := func(t *testing.T, issueTime time.Time) *protocol.ExtenderGossipMessage {
		revocation, err := connect.SignExtenderRevocation(rootKey.privateKey, &protocol.ExtenderRevocationBody{
			PublicKey:   newTestKey(t).publicKey,
			IssueTimeMs: uint64(issueTime.UnixMilli()),
			NetworkHost: testNetworkHost,
		})
		if err != nil {
			t.Fatal(err)
		}
		return &protocol.ExtenderGossipMessage{
			Message: &protocol.ExtenderGossipMessage_Revocation{Revocation: revocation},
		}
	}
	record := func(t *testing.T, issueTime time.Time) *protocol.ExtenderGossipMessage {
		return newTestRecordMessage(signTestRecord(t, rootKey, newTestKey(t), "192.0.2.1", 443, issueTime))
	}

	cases := []struct {
		name    string
		message func(t *testing.T, issueTime time.Time) *protocol.ExtenderGossipMessage
		// the age of the message by the node's clock when it first arrives
		age    time.Duration
		expect pubsub.ValidationResult
	}{
		{name: "a new record", message: record, age: time.Second, expect: pubsub.ValidationAccept},
		{name: "a new revocation", message: revocation, age: time.Second, expect: pubsub.ValidationAccept},
		{name: "a record at the age", message: record, age: 10 * time.Minute, expect: pubsub.ValidationAccept},
		{name: "a record over the age", message: record, age: 10*time.Minute + time.Second, expect: pubsub.ValidationIgnore},
		{name: "a revocation over the age", message: revocation, age: 10*time.Minute + time.Second, expect: pubsub.ValidationIgnore},
		// the node's clock is two hours behind, so nothing is ever old to it
		{name: "a record of the future", message: record, age: -2 * time.Hour, expect: pubsub.ValidationAccept},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clock := newTestRelayClock(time.UnixMilli(time.Now().UnixMilli()))
			node := newTestDialerNode(t, ctx, "relay", func(settings *NodeSettings) {
				settings.Directory = newTestDirectory(t, rootKey)
				settings.PeerTarget = 0
				settings.Now = clock.now
			})
			message := c.message(t, clock.now().Add(-c.age))
			judge := func(publisher *testKey, sequenceNumber uint64) pubsub.ValidationResult {
				return node.validateRelay(ctx, "", &pubsub.Message{
					Message: newTestTopicMessage(t, publisher, sequenceNumber, message),
				})
			}
			if result := judge(first, 1); result != c.expect {
				t.Fatalf("the first copy is %v, expected %v", result, c.expect)
			}
			if result := judge(second, 1); result != pubsub.ValidationIgnore {
				t.Errorf("a copy of another publisher is %v, expected ignore", result)
			}
			for i := range 3 {
				clock.advance(returnTimeout)
				if result := judge(first, 1); result != pubsub.ValidationIgnore {
					t.Errorf("the message is %v when it comes back for the %d. time, expected ignore", result, i+1)
				}
			}
		})
	}
}

// An announcement of a message the node judged is not answered, however long ago
// gossipsub forgot it, until the node's own memory ends.
func TestGossipNodeAsksForNoMessageItJudged(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rootKey, publisher := newTestKey(t), newTestKey(t)
	clock := newTestRelayClock(time.UnixMilli(time.Now().UnixMilli()))
	node := newTestDialerNode(t, ctx, "relay", func(settings *NodeSettings) {
		settings.Directory = newTestDirectory(t, rootKey)
		settings.PeerTarget = 0
		settings.Now = clock.now
	})
	judged := newTestTopicMessage(t, publisher, 1, newTestRecordMessage(
		signTestRecord(t, rootKey, newTestKey(t), "192.0.2.1", 443, clock.now().Add(-time.Hour))))
	node.validateRelay(ctx, "", &pubsub.Message{Message: judged})
	judgedId := pubsub.DefaultMsgIdFn(judged)
	otherId := pubsub.DefaultMsgIdFn(&pubsubpb.Message{From: judged.From, Seqno: make([]byte, 8)})

	announced := func() []string {
		topicName := Topic(testNetworkHost)
		rpc := &pubsub.RPC{}
		rpc.Control = &pubsubpb.ControlMessage{
			Ihave: []*pubsubpb.ControlIHave{{TopicID: &topicName, MessageIDs: []string{judgedId, otherId}}},
		}
		if err := node.inspectRpc("", rpc); err != nil {
			t.Fatal(err)
		}
		return rpc.GetControl().GetIhave()[0].GetMessageIDs()
	}
	clock.advance(59 * time.Minute)
	if messageIds := announced(); !slices.Equal(messageIds, []string{otherId}) {
		t.Errorf("gossipsub reads %d announced ids, expected the one the node did not judge", len(messageIds))
	}
	clock.advance(time.Minute)
	if messageIds := announced(); !slices.Equal(messageIds, []string{judgedId, otherId}) {
		t.Errorf("gossipsub reads %d announced ids an hour later, expected both", len(messageIds))
	}
}

// Two peers and the node between them, over loopback. The node has grafted the
// second, so what it relays goes there.
type testRelayMesh struct {
	node      *Node
	directory *connect.ExtenderDirectory
	clock     *testRelayClock
	// what the node decided about each message of the first peer
	judged chan bool
	source *testRawGossipPeer
	sink   *testRawGossipPeer
	// what the node sends the sink
	sinkRpcs <-chan *pubsubpb.RPC
	send     func(messages ...*pubsubpb.Message)
}

func newTestRelayMesh(t *testing.T, ctx context.Context, rootKey *testKey, configure func(settings *NodeSettings)) *testRelayMesh {
	t.Helper()
	mesh := &testRelayMesh{
		directory: newTestDirectory(t, rootKey),
		clock:     newTestRelayClock(time.UnixMilli(time.Now().UnixMilli())),
		judged:    make(chan bool, 64),
		source:    newTestRawGossipPeer(t),
		sink:      newTestRawGossipPeer(t),
	}
	sourceRpcs := mesh.source.recordRpcs(t, ctx)
	mesh.sinkRpcs = mesh.sink.recordRpcs(t, ctx)
	mesh.node = newTestDialerNode(t, ctx, "relay", func(settings *NodeSettings) {
		settings.Directory = mesh.directory
		settings.PeerTarget = 0
		settings.OperatorAddrs = []ma.Multiaddr{mesh.source.p2pAddr(t), mesh.sink.p2pAddr(t)}
		settings.Now = mesh.clock.now
		settings.relayJudgedHook = func(_ *pubsub.Message, relays bool) {
			mesh.judged <- relays
		}
		if configure != nil {
			configure(settings)
		}
	})
	subscribed := func(rpc *pubsubpb.RPC) bool {
		return 0 < len(rpc.GetSubscriptions())
	}
	waitForTestRpc(t, sourceRpcs, "its subscription", subscribed)
	waitForTestRpc(t, mesh.sinkRpcs, "its subscription", subscribed)

	topicName := Topic(testNetworkHost)
	subscribe := true
	mesh.sink.writeRpcs(t, ctx, mesh.node.PeerId(), &pubsubpb.RPC{
		Subscriptions: []*pubsubpb.RPC_SubOpts{{Subscribe: &subscribe, Topicid: &topicName}},
	})
	waitForTestRpc(t, mesh.sinkRpcs, "a graft", func(rpc *pubsubpb.RPC) bool {
		return 0 < len(rpc.GetControl().GetGraft())
	})
	mesh.send = func(messages ...*pubsubpb.Message) {
		t.Helper()
		mesh.source.writeRpcs(t, ctx, mesh.node.PeerId(), &pubsubpb.RPC{Publish: messages})
	}
	return mesh
}

// The next message the sink is sent.
func (self *testRelayMesh) relayed(t *testing.T) *pubsubpb.Message {
	t.Helper()
	return waitForTestRpc(t, self.sinkRpcs, "a message", func(rpc *pubsubpb.RPC) bool {
		return 0 < len(rpc.GetPublish())
	}).GetPublish()[0]
}

func (self *testRelayMesh) nextJudgement(t *testing.T) bool {
	t.Helper()
	select {
	case relays := <-self.judged:
		return relays
	case <-time.After(2 * testMeshTimeout):
		t.Fatal("the node judged no message")
		return false
	}
}

// An old record is not passed on, and the node learns from it.
func TestGossipNodeLearnsFromAnOldRecordWithoutRelayingIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rootKey, publisher := newTestKey(t), newTestKey(t)
	mesh := newTestRelayMesh(t, ctx, rootKey, nil)
	oldIp, newIp := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	oldMessage := newTestTopicMessage(t, publisher, 1, newTestRecordMessage(
		signTestRecord(t, rootKey, newTestKey(t), oldIp.String(), 443, mesh.clock.now().Add(-11*time.Minute))))
	newMessage := newTestTopicMessage(t, publisher, 2, newTestRecordMessage(
		signTestRecord(t, rootKey, newTestKey(t), newIp.String(), 443, mesh.clock.now())))

	mesh.send(oldMessage)
	if mesh.nextJudgement(t) {
		t.Error("the node relays a record that was signed 11 minutes ago")
	}
	if snapshotState(mesh.directory.Snapshot(), oldIp) == "" {
		t.Error("the node learned nothing from the old record")
	}
	mesh.send(newMessage)
	if message := mesh.relayed(t); pubsub.DefaultMsgIdFn(message) != pubsub.DefaultMsgIdFn(newMessage) {
		t.Error("the peer was sent the old record before the new one")
	}
	waitForDirectory(t, mesh.directory, "the new record", func(snapshot *connect.ExtenderDirectorySnapshot) bool {
		return snapshotState(snapshot, newIp) != ""
	})
}

// A record that comes back after gossipsub has forgotten it is not relayed. Here
// gossipsub forgets at its next minute, and the node's clock is 150 seconds on
// when the record comes back.
func TestGossipNodeRelaysNothingThatComesBack(t *testing.T) {
	if testing.Short() {
		t.Skip("waits up to a minute for gossipsub to forget a message")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rootKey, publisher := newTestKey(t), newTestKey(t)
	mesh := newTestRelayMesh(t, ctx, rootKey, func(settings *NodeSettings) {
		settings.seenMessagesTimeout = time.Millisecond
	})
	message := newTestTopicMessage(t, publisher, 1, newTestRecordMessage(
		signTestRecord(t, rootKey, newTestKey(t), "192.0.2.1", 443, mesh.clock.now())))
	mesh.send(message)
	if !mesh.nextJudgement(t) {
		t.Fatal("the node does not relay a new record")
	}
	if pubsub.DefaultMsgIdFn(mesh.relayed(t)) != pubsub.DefaultMsgIdFn(message) {
		t.Fatal("the peer was sent another message")
	}

	mesh.clock.advance(150 * time.Second)
	// gossipsub drops each copy until it has forgotten the first
	judgedAgain := false
	for deadline := time.Now().Add(2 * testMeshTimeout); !judgedAgain; {
		if deadline.Before(time.Now()) {
			t.Fatal("gossipsub did not forget the message")
		}
		mesh.send(message)
		select {
		case relays := <-mesh.judged:
			judgedAgain = true
			if relays {
				t.Error("the node relays a record that came back")
			}
		case <-time.After(time.Second):
		}
	}
}

// What a node publishes itself goes out whatever its age, and a second time if it
// is asked to.
func TestGossipNodePublishesAnOldRecord(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rootKey := newTestKey(t)
	replica := newTestReplica(t, ctx, rootKey, newTestKey(t))
	record := signTestRecord(t, rootKey, newTestKey(t), "192.0.2.1", 443, time.Now().Add(-3*time.Hour))
	firstId := pubsub.DefaultMsgIdFn(replica.publish(t, ctx, record))
	if err := replica.node.Publish(ctx, newTestRecordMessage(record)); err != nil {
		t.Fatal(err)
	}
	waitForTestRpc(t, replica.rpcs, "the record a second time", func(rpc *pubsubpb.RPC) bool {
		return slices.ContainsFunc(rpc.GetPublish(), func(message *pubsubpb.Message) bool {
			return pubsub.DefaultMsgIdFn(message) != firstId
		})
	})
}

// The memory forgets by time, and the oldest first once it is full. A key that
// is added again keeps its time.
func TestRelayMemory(t *testing.T) {
	const timeout = time.Hour
	const maxCount = 100
	startTime := time.Unix(1_700_000_000, 0)
	key := func(i int) []byte {
		return binary.BigEndian.AppendUint64(nil, uint64(i))
	}

	memory := newRelayMemory(timeout, maxCount, startTime)
	if !memory.add(key(0), startTime) {
		t.Error("a new key was held")
	}
	if memory.add(key(0), startTime.Add(timeout-time.Second)) {
		t.Error("a held key was new")
	}
	if memory.contains(key(0), startTime.Add(timeout)) {
		t.Error("a key is held past the timeout of its first add")
	}

	memory = newRelayMemory(timeout, maxCount, startTime)
	for i := range 10 * maxCount {
		now := startTime.Add(time.Duration(i) * time.Second)
		if !memory.add(key(i), now) {
			t.Fatalf("key %d was held", i)
		}
		if heldCount := min(i+1, maxCount); len(memory.hashes) != heldCount || len(memory.entries)-memory.head != heldCount {
			t.Fatalf("after %d keys the memory holds %d and lists %d, expected %d",
				i+1, len(memory.hashes), len(memory.entries)-memory.head, heldCount)
		}
		if 2*maxCount+1 < len(memory.entries) {
			t.Fatalf("the list has %d entries for %d keys", len(memory.entries), maxCount)
		}
		if oldest := i + 1 - maxCount; 0 < oldest &&
			(memory.contains(key(oldest-1), now) || !memory.contains(key(oldest), now)) {
			t.Fatalf("after %d keys the oldest is not the one that went", i+1)
		}
	}
	if memory.contains(key(10*maxCount-1), startTime.Add(2*timeout)) || len(memory.hashes) != 0 || len(memory.entries) != 0 {
		t.Error("the memory holds keys past their timeout")
	}
}
