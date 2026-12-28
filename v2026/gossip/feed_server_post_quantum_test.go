package gossip

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
)

// The operator's post-quantum proof of each record goes only to a client that
// asks for it (G8): a client with post quantum off gets the records as it
// always did, in the sample and in the stream, and they verify under the root
// keys; a client that asks gets the proof too. The directory keeps the proofs
// because the feed serves it: a directory no feed serves drops each one once
// its record is checked (connect.ExtenderDirectory.ServePostQuantumProofs).
func TestGossipFeedSendsPostQuantumProofsOnlyWhenAsked(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	rootKey := newTestKey(t)
	extenderKey := newTestKey(t)
	directory := newTestDirectory(t, rootKey)
	feed := NewFeedServer(ctx, directory, extenderKey.publicKey, DefaultFeedServerSettings())
	t.Cleanup(feed.Close)
	// the extender's own directory checks no proof, so any bytes stand for one
	proof := bytes.Repeat([]byte{0x7e}, 64)
	issueTime := time.Now()
	record := signTestRecord(t, rootKey, extenderKey, "192.0.2.71", 443, issueTime)
	record.PostQuantumProof = proof
	if _, err := directory.ApplyRecord(record, connect.ExtenderSourceGossip); err != nil {
		t.Fatal(err)
	}

	for _, postQuantum := range []bool{false, true} {
		client := newTestFeedRequestClient(t, feed, &protocol.ExtenderFeedRequest{
			SampleCount: 8,
			Subscribe:   true,
			PostQuantum: postQuantum,
		})
		frames := client.readSample(t)
		if len(frames) == 0 {
			t.Fatalf("post quantum %t: an empty sample", postQuantum)
		}
		check := func(sent *protocol.ExtenderRecord, what string) {
			if _, err := directory.RootKeys().VerifyRecord(sent); err != nil {
				t.Fatalf("post quantum %t: the %s record does not verify: %v", postQuantum, what, err)
			}
			if postQuantum != bytes.Equal(sent.PostQuantumProof, proof) || !postQuantum && len(sent.PostQuantumProof) != 0 {
				t.Fatalf("post quantum %t: the %s record carried proof %x", postQuantum, what, sent.PostQuantumProof)
			}
		}
		for _, frame := range frames {
			if frame.GetRecord() == nil {
				t.Fatalf("post quantum %t: the sample carried %v", postQuantum, frame)
			}
			check(frame.GetRecord(), "sampled")
		}

		streamedKey := newTestKey(t)
		streamedIp := "192.0.2.72"
		if postQuantum {
			streamedIp = "192.0.2.73"
		}
		streamed := signTestRecord(t, rootKey, streamedKey, streamedIp, 443, issueTime)
		streamed.PostQuantumProof = proof
		if _, err := directory.ApplyRecord(streamed, connect.ExtenderSourceGossip); err != nil {
			t.Fatal(err)
		}
		frame, err := connect.ReadExtenderFeedFrame(client.conn)
		if err != nil {
			t.Fatal(err)
		}
		if frame.GetRecord() == nil {
			t.Fatalf("post quantum %t: the stream carried %v", postQuantum, frame)
		}
		check(frame.GetRecord(), "streamed")
		// the directory still holds the proof for the clients that ask
		if record.PostQuantumProof == nil || streamed.PostQuantumProof == nil {
			t.Fatal("the feed stripped the directory's own record")
		}
		client.conn.Close()
	}
}
