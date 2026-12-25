package connect

import (
	"context"
	"github.com/urnetwork/connect/v2026/protocol"
	"testing"
	"time"
)

type noAckAllocationTransport struct {
	*sendClientTransport
	kind TransportType
}

func (t *noAckAllocationTransport) TransportType() TransportType { return t.kind }

func newNoAckAllocationSequence(b testing.TB, kind TransportType) (*SendSequence, Route) {
	b.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settings := DefaultClientSettings()
	settings.Log = NewNoopLogger()
	settings.EncryptionSettings.Mode = EncryptionModeOff
	settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
	client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
	peer := NewId()
	sequence := NewSendSequence(ctx, client, nil, peer, MultiHopId{}, false, false, false, sequenceTlsRoleClient, false, DefaultSendBufferSettings())
	sequence.sendBuffer = client.sendBuffer
	contract := &sequenceContract{log: settings.Log, contractId: NewId(), transferByteCount: 1 << 50, effectiveTransferByteCount: 1 << 50, path: TransferPath{SourceId: client.ClientId(), DestinationId: peer}}
	sequence.sendContract, sequence.sendContractAcked = contract, true
	sequence.openSendContracts[contract.contractId] = contract
	route := make(Route, 1)
	client.RouteManager().UpdateTransport(&noAckAllocationTransport{sendClientTransport: NewSendClientTransport(DestinationId(peer)), kind: kind}, []Route{route})
	sequence.openContractMultiRouteWriter()
	b.Cleanup(func() {
		sequence.cancel()
		sequence.closeContractMultiRouteWriter()
		cancel()
		join, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := client.CloseAndWait(join); err != nil {
			b.Error(err)
		}
		for len(route) > 0 {
			MessagePoolReturn(<-route)
		}
	})
	return sequence, route
}

func TestNoAckCallerFastPathKeepsModernAllocationBudget(t *testing.T) {
	for _, kind := range []TransportType{TransportTypeH1, TransportTypeH3, TransportTypeP2p} {
		t.Run(string(kind), func(t *testing.T) {
			sequence, route := newNoAckAllocationSequence(t, kind)
			sequence.sendBufferSettings.ProtocolVersion = 2
			frame := &protocol.Frame{MessageType: protocol.MessageType_TransferExchangeSignals}
			pack := &SendPack{TransferOptions: TransferOptions{Ack: false}, Frame: frame, Ctx: sequence.ctx, Destination: sequence.destination}
			allocations := testing.AllocsPerRun(1000, func() {
				frame.MessageBytes = MessagePoolGet(32)
				clear(frame.MessageBytes)
				snapshot := sequence.readNoAckFastPath(pack)
				if snapshot == nil || !sequence.writeNoAckFastPath(snapshot, pack) {
					MessagePoolReturn(frame.MessageBytes)
					t.Fatal("ready caller write refused")
				}
				MessagePoolReturn(<-route)
				sequence.applyNoAckFastPathAccounting()
			})
			// Baseline retains one 16-byte deferred accounting record. The
			// modern singleton frame array must not escape through the
			// shared serializer's separate legacy-protobuf branch.
			if allocations > 1 {
				t.Fatalf("modern caller allocated %g objects per write; want at most the existing one accounting record", allocations)
			}
		})
	}
}

func TestNoAckCallerFastPathLegacySerializationStillOwnsItsFrames(t *testing.T) {
	for _, kind := range []TransportType{TransportTypeH1, TransportTypeH3, TransportTypeP2p} {
		t.Run(string(kind), func(t *testing.T) {
			sequence, route := newNoAckAllocationSequence(t, kind)
			sequence.sendBufferSettings.ProtocolVersion = 1
			frame := &protocol.Frame{MessageType: protocol.MessageType_TransferExchangeSignals, MessageBytes: MessagePoolGet(32)}
			for i := range frame.MessageBytes {
				frame.MessageBytes[i] = byte(i)
			}
			pack := &SendPack{TransferOptions: TransferOptions{Ack: false}, Frame: frame, Ctx: sequence.ctx, Destination: sequence.destination}
			snapshot := sequence.readNoAckFastPath(pack)
			if snapshot == nil || !sequence.writeNoAckFastPath(snapshot, pack) {
				MessagePoolReturn(frame.MessageBytes)
				t.Fatal("ready legacy caller write refused")
			}
			wire := <-route
			var outer protocol.TransferFrame
			if err := ProtoUnmarshal(wire, &outer); err != nil || outer.Frame == nil {
				t.Fatalf("legacy outer decode: %v", err)
			}
			var decoded protocol.Pack
			if err := ProtoUnmarshal(outer.Frame.MessageBytes, &decoded); err != nil {
				t.Fatalf("legacy pack decode: %v", err)
			}
			MessagePoolReturn(wire)
			if !decoded.GetNack() || len(decoded.Frames) != 1 || len(decoded.Frames[0].MessageBytes) != 32 {
				t.Fatal("legacy caller changed pack shape")
			}
			for i, value := range decoded.Frames[0].MessageBytes {
				if value != byte(i) {
					t.Fatalf("legacy frame byte %d = %d", i, value)
				}
			}
			sequence.applyNoAckFastPathAccounting()
			if sequence.sendContract.ackedByteCount != 32 {
				t.Fatalf("legacy write accounting = %d; want 32", sequence.sendContract.ackedByteCount)
			}
		})
	}
}

// Root cause: each fast-path write appended a record of its own for the
// sequence loop to apply, and no caller write wakes the loop, so the list grew
// by 16 bytes a write until something else did: 32 bytes a write allocated,
// with the list's copies. Pinned: writes against one snapshot share a record,
// which carries every write's bytes and writer lease, and the loop's pass
// leaves its list for the next writes.
func TestNoAckFastPathWritesShareOneAccountingRecord(t *testing.T) {
	const writeCount = 512
	const frameByteCount = 32
	sequence, route := newNoAckAllocationSequence(t, TransportTypeH1)
	sequence.sendBufferSettings.ProtocolVersion = 2
	contract := sequence.sendContract
	frame := &protocol.Frame{MessageType: protocol.MessageType_TransferExchangeSignals}
	pack := &SendPack{TransferOptions: TransferOptions{Ack: false}, Frame: frame, Ctx: sequence.ctx, Destination: sequence.destination}
	write := func() {
		frame.MessageBytes = MessagePoolGet(frameByteCount)
		clear(frame.MessageBytes)
		snapshot := sequence.readNoAckFastPath(pack)
		if snapshot == nil || !sequence.writeNoAckFastPath(snapshot, pack) {
			MessagePoolReturn(frame.MessageBytes)
			t.Fatal("ready caller write refused")
		}
		MessagePoolReturn(<-route)
	}
	for pass := range 2 {
		for range writeCount {
			write()
		}
		if recordCount := len(sequence.pendingNoAckFastPathAccounting); recordCount != 1 {
			t.Fatalf("pass %d: %d writes left %d accounting records, want 1", pass, writeCount, recordCount)
		}
		if state := contract.noAckWriterState.Load(); state != writeCount {
			t.Fatalf("pass %d: %d writer leases before the loop's pass, want %d", pass, state, writeCount)
		}
		sequence.applyNoAckFastPathAccounting()
		if want := ByteCount((pass + 1) * writeCount * frameByteCount); contract.ackedByteCount != want {
			t.Fatalf("pass %d: %d bytes charged, want %d", pass, contract.ackedByteCount, want)
		}
		if state := contract.noAckWriterState.Load(); state != 0 {
			t.Fatalf("pass %d: %d writer leases after the loop's pass, want none", pass, state)
		}
	}
	allocations := testing.AllocsPerRun(100, func() {
		write()
		sequence.applyNoAckFastPathAccounting()
	})
	if allocations != 0 {
		t.Fatalf("a write and the loop's pass allocated %g objects, want none", allocations)
	}
}
