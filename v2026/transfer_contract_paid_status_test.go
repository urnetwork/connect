package connect

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Contracts once carried the payer's priority, for the old idea that paid
// traffic earned the provider more and should be prioritized, which no longer
// holds. An older platform still seals it into the contracts it issues, as
// StoredContract field 6. A provider asks the platform for the companion
// contracts that carry its return traffic, and it must treat a paid and a free
// payer's contract alike in its contract layer and its transfer layer.

// The StoredContract field number that carried the payer's priority.
const retiredStoredContractPriorityFieldNumber = protowire.Number(6)

// A companion contract result as an older platform issued it to this client
// (ControlId), its stored contract carrying the payer's priority on the wire.
func paidStatusCompanionFrame(t *testing.T, destination Id, priority uint64) *protocol.Frame {
	t.Helper()
	storedBytes, err := ProtoMarshal(&protocol.StoredContract{
		ContractId:        NewId().Bytes(),
		SourceId:          ControlId.Bytes(),
		DestinationId:     destination.Bytes(),
		TransferByteCount: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	withPriority := protowire.AppendTag(slices.Clone(storedBytes), retiredStoredContractPriorityFieldNumber, protowire.VarintType)
	withPriority = protowire.AppendVarint(withPriority, priority)
	MessagePoolReturn(storedBytes)
	frame, err := ToFrame(&protocol.CreateContractResult{Contract: &protocol.Contract{
		StoredContractBytes: withPriority,
		ProvideMode:         protocol.ProvideMode_Stream,
	}}, DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

// What the provider's send sequence carries a contract with, apart from the
// contract's own identity.
type paidStatusSequenceView struct {
	transferByteCount          ByteCount
	effectiveTransferByteCount ByteCount
	provideMode                protocol.ProvideMode
	minUpdateByteCount         ByteCount
}

// A paid (priority 100) and a free (priority 0) payer's companion contracts go
// through the provider's real result handling and into its transfer layer.
// The provider reports the same status for both, queues both, and its send
// sequence carries both the same way.
func TestProviderTreatsPaidAndFreeContractsAlike(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		client := NewClient(t.Context(), ControlId, NewNoContractClientOob(), closeWaitClientSettings())
		defer func() {
			if err := client.CloseAndWait(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		manager := client.ContractManager()

		statuses := map[uint64]ContractStatus{}
		views := map[uint64]paidStatusSequenceView{}
		for _, priority := range []uint64{100, 0} {
			destination := NewId()
			key := ContractKey{Destination: DestinationId(destination), CompanionContract: true}
			frame := paidStatusCompanionFrame(t, destination, priority)
			var status *ContractStatus
			remove := manager.addContractStatusDispatchCallback(func(contractStatus *ContractStatus) {
				if contractStatus.Key == key {
					status = contractStatus
				}
			})
			err := manager.HandleControlFrame(key, frame)
			remove()
			MessagePoolReturn(frame.MessageBytes)
			if err != nil || status == nil || status.Error != nil {
				t.Fatalf("priority %d: the companion contract was not accepted: %v", priority, err)
			}
			// the status apart from the route it was asked for
			reported := *status
			reported.Key = ContractKey{}
			statuses[priority] = reported

			contract := manager.TakeContract(t.Context(), key, 0)
			if contract == nil {
				t.Fatalf("priority %d: the companion contract was not queued", priority)
			}
			sequenceContract, err := newSequenceContract(client.log, "paid-status", contract, 0, 1.0)
			if err != nil {
				t.Fatalf("priority %d: the transfer layer refused the contract: %v", priority, err)
			}
			views[priority] = paidStatusSequenceView{
				transferByteCount:          sequenceContract.transferByteCount,
				effectiveTransferByteCount: sequenceContract.effectiveTransferByteCount,
				provideMode:                sequenceContract.provideMode,
				minUpdateByteCount:         sequenceContract.minUpdateByteCount,
			}
		}
		if !reflect.DeepEqual(statuses[100], statuses[0]) {
			t.Errorf("a paid payer's contract reports %+v and a free payer's %+v", statuses[100], statuses[0])
		}
		if views[100] != views[0] {
			t.Errorf("the send sequence carries a paid payer's contract as %+v and a free payer's as %+v", views[100], views[0])
		}
	})
}
