// Send sequences retire by class (SendBufferSettings.IdleTimeout), with the
// defaults every platform shares: a sequence to the platform after 30 s, a data
// lane of either role and a server-role lane zero after 120 s, and a
// client-role lane zero after 300 s (owner, 2026-12-17).
//
// Real clients run inside a synctest bubble on one in-memory route the test
// drains. Each sequence is idle from the instant of its one NoAck send, and
// fake time advances only when the test sleeps, so every retirement is checked
// at the instant before its timeout and at the timeout itself.
package connect

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// The ids of the client's live send sequences.
func liveSendSequenceIds(client *Client) map[sendSequenceId]bool {
	buffer := client.sendBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	ids := map[sendSequenceId]bool{}
	for id, sequence := range buffer.sendSequences {
		if buffer.activeSendSequences[sequence] {
			ids[id] = true
		}
	}
	return ids
}

// Each class is live at the instant before its idle timeout and gone at it,
// while every class with a longer timeout stays: the platform at 30 s, the
// data lanes and the server-role lane zero at 120 s, and the client-role lane
// zero at 300 s. Before the classes, every sequence stayed 300 s.
func TestSendSequenceIdleTimeoutPerClass(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		fixture := newMemoryBoundSendFixture(t, nil)
		baselineWorkers := fixture.client.MemoryOwnerCensus().SendWorkers
		peer := NewId()
		fixture.client.ContractManager().AddNoContractPeer(peer)
		server := protocol.SequenceRole_SequenceRoleServer
		classes := []struct {
			name        string
			id          sendSequenceId
			opts        []any
			idleTimeout time.Duration
		}{
			{
				name:        "platform",
				id:          sendSequenceId{Destination: ControlId},
				opts:        []any{NoBudget()},
				idleTimeout: 30 * time.Second,
			},
			{
				name:        "client data lane",
				id:          sendSequenceId{Destination: peer, LogicalLane: 2},
				opts:        []any{TransferKey{LogicalLane: 2}},
				idleTimeout: 120 * time.Second,
			},
			{
				name:        "server data lane",
				id:          sendSequenceId{Destination: peer, EncryptionRole: sequenceTlsRoleServer, LogicalLane: 3},
				opts:        []any{TransferKey{EncryptionRole: server, LogicalLane: 3}},
				idleTimeout: 120 * time.Second,
			},
			{
				name:        "server lane zero",
				id:          sendSequenceId{Destination: peer, EncryptionRole: sequenceTlsRoleServer},
				opts:        []any{TransferKey{EncryptionRole: server}},
				idleTimeout: 120 * time.Second,
			},
			{
				name:        "client lane zero",
				id:          sendSequenceId{Destination: peer},
				idleTimeout: 300 * time.Second,
			},
		}

		start := time.Now()
		for _, c := range classes {
			frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: c.name})
			opts := append([]any{NoAck()}, c.opts...)
			if ok, err := fixture.client.SendWithTimeoutDetailed(frame, c.id.Destination, func(error) {}, time.Second, opts...); !ok {
				MessagePoolReturn(frame.MessageBytes)
				t.Fatalf("%s: the send was refused: %v", c.name, err)
			}
		}
		synctest.Wait()
		fixture.drain()

		// at the instant, the classes whose timeout has not been reached are
		// exactly the live sequences
		requireLive := func(at time.Duration) {
			t.Helper()
			live := liveSendSequenceIds(fixture.client)
			liveCount := 0
			for _, c := range classes {
				want := at < c.idleTimeout
				if want {
					liveCount += 1
				}
				if live[c.id] != want {
					t.Fatalf("%s (idle timeout %s) at %s: live %t, want %t", c.name, c.idleTimeout, at, live[c.id], want)
				}
			}
			if len(live) != liveCount {
				t.Fatalf("at %s: %d live sequences, want %d: %v", at, len(live), liveCount, live)
			}
			if workers := fixture.client.MemoryOwnerCensus().SendWorkers - baselineWorkers; workers != int64(liveCount) {
				t.Fatalf("at %s: %d send workers for %d live sequences", at, workers, liveCount)
			}
		}
		requireLive(0)
		for _, idleTimeout := range []time.Duration{30 * time.Second, 120 * time.Second, 300 * time.Second} {
			time.Sleep(time.Until(start.Add(idleTimeout - time.Millisecond)))
			synctest.Wait()
			requireLive(idleTimeout - time.Millisecond)
			time.Sleep(time.Millisecond)
			synctest.Wait()
			requireLive(idleTimeout)
		}
	})
}

// A burst to many destinations, on client and server lanes and to the
// platform, falls to its client-role lane-zero sequences once the class
// timeouts have passed: at 120 s only those remain live, charged, and running a
// goroutine, and the rest have released their envelopes. They follow at 300 s.
// Before the classes, the whole burst stayed 300 s.
func TestSendSequenceIdleBurstFallsToLaneZero(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		fixture := newSequenceAdmissionFixture(t, mib(64), nil)
		envelope := fixture.client.settings.SendBufferSettings.SequenceMemoryByteCount
		server := protocol.SequenceRole_SequenceRoleServer
		laneOpts := [][]any{
			nil,
			{TransferKey{LogicalLane: 1}},
			{TransferKey{LogicalLane: 2}},
			{TransferKey{LogicalLane: 3}},
			{TransferKey{EncryptionRole: server}},
			{TransferKey{EncryptionRole: server, LogicalLane: 1}},
		}
		const destinationCount = 8

		start := time.Now()
		laneZeroIds := map[sendSequenceId]bool{}
		for range destinationCount {
			destination := fixture.newDestination()
			laneZeroIds[sendSequenceId{Destination: destination}] = true
			for _, opts := range laneOpts {
				fixture.requireSend(destination, append([]any{NoAck()}, opts...)...)
			}
		}
		fixture.requireSend(ControlId, NoAck(), NoBudget())
		synctest.Wait()
		fixture.drain()
		// every lane of every destination, and the platform, uncounted
		if live := liveSendSequenceIds(fixture.client); len(live) != destinationCount*len(laneOpts)+1 {
			t.Fatalf("%d live sequences after the burst, want %d", len(live), destinationCount*len(laneOpts)+1)
		}
		if count, byteCount := fixture.admission(); count != destinationCount*len(laneOpts) ||
			byteCount != ByteCount(destinationCount*len(laneOpts))*envelope {
			t.Fatalf("admission holds %d sequences and %d bytes after the burst", count, byteCount)
		}

		time.Sleep(time.Until(start.Add(120 * time.Second)))
		synctest.Wait()
		fixture.drain()
		live := liveSendSequenceIds(fixture.client)
		for id := range live {
			if !laneZeroIds[id] {
				t.Errorf("%+v is still live at 120 s", id)
			}
		}
		if len(live) != destinationCount {
			t.Fatalf("%d live sequences at 120 s, want the %d client lane zeros", len(live), destinationCount)
		}
		if count, byteCount := fixture.admission(); count != destinationCount || byteCount != ByteCount(destinationCount)*envelope {
			t.Fatalf("admission holds %d sequences and %d bytes at 120 s, want %d and %d", count, byteCount, destinationCount, ByteCount(destinationCount)*envelope)
		}
		if used := fixture.node.UsedByteCount(); used != ByteCount(destinationCount)*envelope {
			t.Fatalf("the node holds %d bytes at 120 s, want the %d lane zeros' envelopes, %d", used, destinationCount, ByteCount(destinationCount)*envelope)
		}
		if goroutines := memoryBoundBubbleGoroutineCount(t, memoryBoundSendSequenceFrame); goroutines != destinationCount {
			t.Fatalf("%d send-sequence goroutines at 120 s, want %d", goroutines, destinationCount)
		}

		time.Sleep(time.Until(start.Add(300 * time.Second)))
		synctest.Wait()
		if live := liveSendSequenceIds(fixture.client); len(live) != 0 {
			t.Fatalf("%d live sequences at 300 s: %v", len(live), live)
		}
		if count, byteCount := fixture.admission(); count != 0 || byteCount != 0 {
			t.Fatalf("admission holds %d sequences and %d bytes at 300 s", count, byteCount)
		}
		if used := fixture.node.UsedByteCount(); used != 0 {
			t.Fatalf("the node holds %d bytes at 300 s", used)
		}
	})
}
