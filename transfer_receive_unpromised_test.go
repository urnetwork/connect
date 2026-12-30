package connect

import (
	"context"
	"testing"
)

// All clients of a device have the same room for messages without a promise, however
// many clients there are. The rest of the recovery budget stays for next messages.
func TestClientsShareTheRoomForMessagesWithoutAPromise(t *testing.T) {
	provider := NewTransferMemoryBudget(mib(4))
	first := DefaultReceiveBufferSettings()
	first.ReceiveQueueBudget = NewTransferMemoryBudgetWithParent(mib(1), provider)
	first.ReceiveHeadRecoveryBudget = NewTransferMemoryBudgetWithParent(mib(1), provider)
	second := *first
	clients := []*ReceiveBuffer{}
	for _, settings := range []*ReceiveBufferSettings{first, &second} {
		client := &Client{ctx: context.Background(), clientId: NewId(), log: NewNoopLogger()}
		clients = append(clients, NewReceiveBuffer(client.ctx, client, settings))
	}

	message := receiveMemoryPackScan{messageId: NewId(), nack: true, retainedByteCount: kib(8)}
	owners := []*decodedPackOwner{}
	for refused := 0; refused < len(clients); {
		refused = 0
		for _, client := range clients {
			if owner := client.takeUnpromisedReceiveOwner(message); owner != nil {
				owners = append(owners, owner)
			} else {
				refused++
			}
		}
	}
	if held := first.ReceiveHeadRecoveryBudget.UsedByteCount(); held != first.ReceiveHeadRunMaxByteCount/2 {
		t.Errorf("messages without a promise hold %d bytes, not %d", held, first.ReceiveHeadRunMaxByteCount/2)
	}
	for _, owner := range owners {
		owner.releaseReceiveMemory()
	}
	if held := provider.UsedByteCount(); held != 0 {
		t.Errorf("%d bytes were not given back", held)
	}
}
