// A node asks its peers for no message that its own identity published
// (node_gater.go).
//
// The replicas of the operator share one mesh identity. What one of them
// publishes reaches the peers of the others through the mesh, and those peers
// announce it to the replica they hold. That replica cannot take it, since
// gossipsub drops a relayed message of the node's own identity without marking
// it as seen, so without a rule of its own the replica would ask for the message
// at every announcement and drop every answer.

package gossip

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"

	ma "github.com/multiformats/go-multiaddr"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
)

// Hands out every frame the node sends the peer, in place of draining them.
// Called before the node dials the peer.
func (self *testRawGossipPeer) recordRpcs(t *testing.T, ctx context.Context) <-chan *pubsubpb.RPC {
	t.Helper()
	rpcs := make(chan *pubsubpb.RPC, 64)
	for _, protocolId := range pubsub.GossipSubDefaultProtocols {
		self.host.SetStreamHandler(protocolId, func(stream network.Stream) {
			defer stream.Reset()
			reader := bufio.NewReader(stream)
			for {
				byteCount, err := binary.ReadUvarint(reader)
				if err != nil {
					return
				}
				frame := make([]byte, byteCount)
				if _, err := io.ReadFull(reader, frame); err != nil {
					return
				}
				rpc := &pubsubpb.RPC{}
				if err := proto.Unmarshal(frame, rpc); err != nil {
					t.Errorf("the node sent a malformed frame: %v", err)
					return
				}
				select {
				case rpcs <- rpc:
				case <-ctx.Done():
					return
				}
			}
		})
	}
	return rpcs
}

// The next frame of the node that has what the test waits for.
func waitForTestRpc(
	t *testing.T,
	rpcs <-chan *pubsubpb.RPC,
	what string,
	condition func(rpc *pubsubpb.RPC) bool,
) *pubsubpb.RPC {
	t.Helper()
	timeout := time.After(testMeshTimeout)
	for {
		select {
		case rpc := <-rpcs:
			if condition(rpc) {
				return rpc
			}
		case <-timeout:
			t.Fatalf("the node did not send %s", what)
			return nil
		}
	}
}

// One replica of the operator: a node of the identity `key` with one peer, which
// records what the replica sends it. Both are in the topic when this returns.
type testReplica struct {
	node      *Node
	directory *connect.ExtenderDirectory
	peer      *testRawGossipPeer
	rpcs      <-chan *pubsubpb.RPC
}

func newTestReplica(t *testing.T, ctx context.Context, rootKey *testKey, key *testKey) *testReplica {
	t.Helper()
	rawPeer := newTestRawGossipPeer(t)
	rpcs := rawPeer.recordRpcs(t, ctx)
	directory := newTestDirectory(t, rootKey)
	node := newTestDialerNode(t, ctx, "replica", func(settings *NodeSettings) {
		settings.Directory = directory
		settings.IdentityKeySeed = key.seed
		// its one peer stays its one peer, whatever its directory takes
		settings.PeerTarget = 0
		settings.OperatorAddrs = []ma.Multiaddr{rawPeer.p2pAddr(t)}
	})
	// pubsub has a stream to the peer once its subscription arrives there
	waitForTestRpc(t, rpcs, "its subscription", func(rpc *pubsubpb.RPC) bool {
		return 0 < len(rpc.GetSubscriptions())
	})
	return &testReplica{
		node:      node,
		directory: directory,
		peer:      rawPeer,
		rpcs:      rpcs,
	}
}

// Publishes a record from the replica and returns the message as its peer
// receives it.
func (self *testReplica) publish(
	t *testing.T,
	ctx context.Context,
	record *protocol.ExtenderRecord,
) *pubsubpb.Message {
	t.Helper()
	topicName := Topic(testNetworkHost)
	subscribe := true
	self.peer.writeRpcs(t, ctx, self.node.PeerId(), &pubsubpb.RPC{
		Subscriptions: []*pubsubpb.RPC_SubOpts{{Subscribe: &subscribe, Topicid: &topicName}},
	})
	waitForNodeStatus(t, self.node, "its peer in the topic", func(status NodeStatus) bool {
		return 1 <= status.MeshPeerCount
	})
	if err := self.node.Publish(ctx, &protocol.ExtenderGossipMessage{
		Message: &protocol.ExtenderGossipMessage_Record{Record: record},
	}); err != nil {
		t.Fatal(err)
	}
	rpc := waitForTestRpc(t, self.rpcs, "the message", func(rpc *pubsubpb.RPC) bool {
		return 0 < len(rpc.GetPublish())
	})
	return rpc.GetPublish()[0]
}

// Two replicas run under one identity. A peer of the second announces a message
// that the first published, beside one of another publisher. The second replica
// asks for the other publisher's message alone, and it is the only one of the
// two that it takes when the peer sends both.
func TestGossipReplicaAsksForNoMessageOfItsOwnIdentity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	rootKey := newTestKey(t)
	replicaKey := newTestKey(t)
	siblingIp, otherIp := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	now := time.Now()

	first := newTestReplica(t, ctx, rootKey, replicaKey)
	siblingMessage := first.publish(t, ctx, signTestRecord(t, rootKey, newTestKey(t), siblingIp.String(), 443, now))
	other := newTestReplica(t, ctx, rootKey, newTestKey(t))
	otherMessage := other.publish(t, ctx, signTestRecord(t, rootKey, newTestKey(t), otherIp.String(), 443, now))

	second := newTestReplica(t, ctx, rootKey, replicaKey)
	if first.node.PeerId() != second.node.PeerId() {
		t.Fatal("the replicas have two identities")
	}
	siblingMessageId := pubsub.DefaultMsgIdFn(siblingMessage)
	otherMessageId := pubsub.DefaultMsgIdFn(otherMessage)
	topicName := Topic(testNetworkHost)
	second.peer.writeRpcs(t, ctx, second.node.PeerId(), &pubsubpb.RPC{
		Control: &pubsubpb.ControlMessage{
			Ihave: []*pubsubpb.ControlIHave{{
				TopicID:    &topicName,
				MessageIDs: []string{siblingMessageId, otherMessageId},
			}},
		},
	}, &pubsubpb.RPC{
		Publish: []*pubsubpb.Message{siblingMessage, otherMessage},
	})

	asked := []string{}
	for _, iwant := range waitForTestRpc(t, second.rpcs, "what it asks for", func(rpc *pubsubpb.RPC) bool {
		return 0 < len(rpc.GetControl().GetIwant())
	}).GetControl().GetIwant() {
		asked = append(asked, iwant.GetMessageIDs()...)
	}
	if slices.Contains(asked, siblingMessageId) {
		t.Error("the replica asks for a message of its own identity, which it drops")
	}
	if !slices.Contains(asked, otherMessageId) {
		t.Error("the replica does not ask for another publisher's message")
	}

	waitForDirectory(t, second.directory, "the other publisher's record", func(snapshot *connect.ExtenderDirectorySnapshot) bool {
		return snapshotState(snapshot, otherIp) != ""
	})
	if snapshotState(second.directory.Snapshot(), siblingIp) != "" {
		t.Error("the replica takes a relayed message of its own identity")
	}
}

// The ids that go are those of the identity's own messages, whatever their
// sequence number, and every other id stays in its order.
func TestDropOwnMessageIds(t *testing.T) {
	newPeerId := func() peer.ID {
		peerId, err := PeerIdForExtenderPublicKey(newTestKey(t).publicKey)
		if err != nil {
			t.Fatal(err)
		}
		return peerId
	}
	messageId := func(peerId peer.ID, sequenceNumber uint64) string {
		return pubsub.DefaultMsgIdFn(&pubsubpb.Message{
			From:  []byte(peerId),
			Seqno: binary.BigEndian.AppendUint64(nil, sequenceNumber),
		})
	}
	own, other := newPeerId(), newPeerId()
	cases := []struct {
		name       string
		messageIds []string
		expect     []string
	}{
		{name: "none", messageIds: nil, expect: nil},
		{
			name:       "only own",
			messageIds: []string{messageId(own, 0), messageId(own, 1<<63)},
			expect:     nil,
		},
		{
			name:       "mixed",
			messageIds: []string{messageId(other, 2), messageId(own, 1), messageId(other, 1), "", "a"},
			expect:     []string{messageId(other, 2), messageId(other, 1), "", "a"},
		},
		{
			name:       "own identity in the sequence number's place",
			messageIds: []string{string(other) + string(own)},
			expect:     []string{string(other) + string(own)},
		},
	}
	for _, c := range cases {
		if messageIds := dropOwnMessageIds(own, slices.Clone(c.messageIds)); !slices.Equal(messageIds, c.expect) {
			t.Errorf("%s: %q, expected %q", c.name, messageIds, c.expect)
		}
	}
}
