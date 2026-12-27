package gossip

import (
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	multistream "github.com/multiformats/go-multistream"
)

// Once the node's all-peer memory budget is full, a peer's next stream is
// refused on its own: it is reset, and the peer's connection and the streams
// already open on it carry on. go-yamux v5.1.0 returned the refused window
// reservation from its receive loop instead, which closed the whole
// connection, so any peer could churn every other member's gossip links by
// filling the shared budget. The fix is the patched go-yamux in ../yamux
// (URNETWORK.md there).
func TestGossipNodeMemoryRefusalKeepsExistingStream(t *testing.T) {
	target := newTestGossipTarget(t, func(settings *NodeSettings) {
		settings.NegotiationTimeout = testHeldNegotiationTimeout
	})
	capableConn := target.dial(newTestKey(t))
	healthy, err := capableConn.OpenStream(target.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer healthy.Close()
	if err := healthy.SetDeadline(time.Now().Add(testMeshTimeout)); err != nil {
		t.Fatal(err)
	}
	err = multistream.SelectProtoOrFail(testUnservedProtocol, healthy)
	var unsupported multistream.ErrNotSupported[string]
	if !errors.As(err, &unsupported) {
		t.Fatalf("initial negotiation: %v", err)
	}

	// fill the all-peer budget, as other peers' window growth would
	manager := target.node.host.Network().ResourceManager()
	memoryByteCount := target.node.settings.ResourceLimits.MemoryByteCount
	err = manager.ViewSystem(func(scope network.ResourceScope) error {
		span, err := scope.BeginSpan()
		if err != nil {
			return err
		}
		t.Cleanup(span.Done)
		remainingByteCount := int(memoryByteCount - scope.Stat().Memory)
		if err := span.ReserveMemory(remainingByteCount, 255); err != nil {
			return err
		}
		if err := span.ReserveMemory(1, 255); err == nil {
			return errors.New("the memory limit did not refuse one more byte")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("fill the memory budget: %v", err)
	}

	refused, err := capableConn.OpenStream(target.ctx)
	if err == nil {
		defer refused.Close()
		if err := refused.SetDeadline(time.Now().Add(testMeshTimeout)); err != nil {
			t.Fatal(err)
		}
		err = multistream.SelectProtoOrFail(testUnservedProtocol, refused)
		if !errors.Is(err, network.ErrReset) {
			t.Fatalf("the refused stream was not reset: %v", err)
		}
	}
	if capableConn.IsClosed() {
		t.Fatal("the connection closed after one stream was refused")
	}

	// the stream open before the refusal still negotiates
	message := []byte(testUnservedProtocol + "\n")
	var prefix [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(prefix[:], uint64(len(message)))
	if _, err := healthy.Write(append(prefix[:n], message...)); err != nil {
		t.Fatalf("write on the stream open before the refusal: %v", err)
	}
	token, err := multistream.ReadNextToken[string](healthy)
	if err != nil || token != "na" {
		t.Fatalf("read on the stream open before the refusal = %q, %v", token, err)
	}

	if err := manager.ViewSystem(func(scope network.ResourceScope) error {
		if memoryByteCount < scope.Stat().Memory {
			return errors.New("the memory limit was exceeded")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
