package connect

// The envelopes of a client's own sends (Client.takeSendPack): each goes back
// to the client's bounded pool once its Pack is done, and what an admitted
// Pack holds while it waits for its sequence is counted in the sequence's
// ledger (SendPack.countQueued).

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A client whose Packs to one destination ride a route of capacity routeCount,
// counting in budget.
func newSendPackEnvelopeClient(t *testing.T, routeCount int, budget *TransferMemoryBudget) (*Client, Id, Route) {
	t.Helper()
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	// its Pack to the control id would ride the same route
	settings.SkipClientKeyPublication = true
	settings.SendBufferSettings.ResendQueueBudget = budget
	client := NewClient(t.Context(), NewId(), NewNoContractClientOob(), settings)
	destinationId := NewId()
	client.ContractManager().AddNoContractPeer(destinationId)
	route := make(Route, routeCount)
	client.RouteManager().UpdateTransport(
		NewSendClientTransport(DestinationId(destinationId)),
		[]Route{route},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := client.CloseAndWait(ctx); err != nil {
			t.Error(err)
		}
		for 0 < len(route) {
			MessagePoolReturn(<-route)
		}
	})
	return client, destinationId, route
}

func newSendPackEnvelopeFrame() *protocol.Frame {
	return &protocol.Frame{
		MessageType:  protocol.MessageType_IpIpPacketToProvider,
		MessageBytes: MessagePoolCopy([]byte("envelope")),
		Raw:          true,
	}
}

// Root cause: a frame's send and a group's allocated a new 704-byte SendPack
// for every Pack; only the raw frame's took its envelope from the client's
// pool. Pinned: each of the client's sends returns its envelope to the pool,
// and the next takes that one.
func TestClientSendsReturnTheirEnvelopes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, destinationId, route := newSendPackEnvelopeClient(t, 8, nil)
		sends := []struct {
			name string
			send func(frame *protocol.Frame) bool
		}{
			{"frame", func(frame *protocol.Frame) bool {
				return client.SendWithTimeout(frame, destinationId, nil, 0, NoAck())
			}},
			{"batch", func(frame *protocol.Frame) bool {
				return client.SendMultiWithTimeout([]*protocol.Frame{frame}, destinationId, nil, 0, NoAck())
			}},
			{"group", func(frame *protocol.Frame) bool {
				success, err := client.sendGroupWithTimeoutDetailed([]*protocol.Frame{frame}, destinationId, nil, 0, NoAck())
				return success && err == nil
			}},
		}
		var envelope *SendPack
		for _, send := range sends {
			if !send.send(newSendPackEnvelopeFrame()) {
				t.Fatalf("%s: the send was refused", send.name)
			}
			synctest.Wait()
			select {
			case wire := <-route:
				MessagePoolReturn(wire)
			default:
				t.Fatalf("%s: nothing was written", send.name)
			}
			select {
			case returned := <-client.rawSendPacks:
				if envelope != nil && returned != envelope {
					t.Errorf("%s: the send took a new envelope", send.name)
				}
				envelope = returned
				client.rawSendPacks <- returned
			default:
				t.Fatalf("%s: the send returned no envelope", send.name)
			}
		}
	})
}

// A refused send leaves its frame with its caller and returns its envelope.
func TestClientRefusedSendReturnsItsEnvelope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, destinationId, _ := newSendPackEnvelopeClient(t, 1, nil)
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		frame := newSendPackEnvelopeFrame()
		defer MessagePoolReturn(frame.MessageBytes)
		for range 3 {
			if client.SendWithTimeout(frame, destinationId, nil, 0, Ctx(canceledCtx)) {
				t.Fatal("a canceled send was admitted")
			}
			if client.SendMultiWithTimeout([]*protocol.Frame{frame}, destinationId, nil, 0, Ctx(canceledCtx)) {
				t.Fatal("a canceled batch was admitted")
			}
			if success, _ := client.sendGroupWithTimeoutDetailed([]*protocol.Frame{frame}, destinationId, nil, 0, Ctx(canceledCtx)); success {
				t.Fatal("a canceled group was admitted")
			}
		}
		if envelopeCount := len(client.rawSendPacks); envelopeCount != 1 {
			t.Fatalf("%d envelopes in the pool, want the one the sends shared", envelopeCount)
		}
		if string(frame.MessageBytes) != "envelope" {
			t.Fatal("a refused send took its frame")
		}
	})
}

// Root cause: a sequence whose route is stalled holds its whole admission of
// Packs, and nothing of a no-acknowledgement one was counted: 21 of them held
// 57 KiB of pool roots and envelopes against a charge of 0. Pinned: each
// admitted Pack counts its envelope and its frames with their pool roots, as the
// heap sizes them, the admissions' own ledger bytes do not move, and all of it
// is given back once the route takes the Packs. The sequence keeps only the
// index of what waited.
func TestQueuedSendPacksCountInTheSequenceLedger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(8))
		client, destinationId, route := newSendPackEnvelopeClient(t, 1, budget)
		// the sequence is up and its route is full
		if !client.SendWithTimeout(newSendPackEnvelopeFrame(), destinationId, nil, 0, NoAck()) {
			t.Fatal("the first send was refused")
		}
		synctest.Wait()
		if countedByteCount := budget.CountedByteCount() - sendIndexByteCount(client); countedByteCount != 0 {
			t.Fatalf("a written Pack still counts %d bytes", countedByteCount)
		}
		usedByteCount := budget.UsedByteCount()

		queuedCount := 0
		want := ByteCount(0)
		for range 4096 {
			frame := newSendPackEnvelopeFrame()
			if !client.SendWithTimeout(frame, destinationId, nil, 0, NoAck()) {
				MessagePoolReturn(frame.MessageBytes)
				break
			}
			queuedCount += 1
			want += HeapObjectByteCount(int(unsafe.Sizeof(SendPack{}))) + HeapObjectByteCount(int(unsafe.Sizeof(protocol.Frame{}))) +
				HeapObjectByteCount(int(MessagePoolRootByteCount(frame.MessageBytes))+MessagePoolMetaByteCount)
			synctest.Wait()
		}
		if queuedCount < 2 {
			t.Fatalf("%d Packs queued behind the stalled route", queuedCount)
		}
		if countedByteCount := budget.CountedByteCount() - sendIndexByteCount(client); countedByteCount != want {
			t.Errorf("%d queued Packs count %d bytes, want %d", queuedCount, countedByteCount, want)
		}
		if held := budget.UsedByteCount(); held != usedByteCount {
			t.Errorf("the queued Packs moved the admitted bytes from %d to %d", usedByteCount, held)
		}

		// queued Packs can share a wire
		for 0 < len(route) {
			MessagePoolReturn(<-route)
			synctest.Wait()
		}
		if countedByteCount := budget.CountedByteCount() - sendIndexByteCount(client); countedByteCount != 0 {
			t.Errorf("the written Packs still count %d bytes", countedByteCount)
		}
	})
}
