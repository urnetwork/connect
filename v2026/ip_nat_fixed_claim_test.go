package connect

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

// A nat ledger's fixed claims, a nat's, a provider's (alone and with its
// first stats registration) and a provider's stats registration, leave the
// ledger's flows their progress room (reserveNatFixedMemory). With a byte
// less free than the claim and the room, each is refused and changes
// nothing, so the room stays for the flows; with the claim and the room free,
// each is admitted and leaves exactly the room. Before, each took a plain
// reserve and was admitted with the room a byte short, so a nat, provider or
// registration created under memory pressure took the last of the room the
// ledger's flows need to move data. The room is exported
// (NatFixedClaimProgressByteCount) for hosts that size a ledger for them.
func TestNatFixedClaimsLeaveTheFlowsProgressRoom(t *testing.T) {
	room := natFlowProgressByteCount(DefaultTunnelMtu)
	providerByteCount := natProviderMemoryByteCount(natProviderSourceCount(DefaultRemoteUserNatProviderSettings()))
	t.Logf("the progress room is %d bytes", room)
	// the room hosts add when they size a ledger for these claims
	if exported := NatFixedClaimProgressByteCount(); exported != room {
		t.Fatalf("NatFixedClaimProgressByteCount reads %d, want the room the claims leave, %d", exported, room)
	}
	type claim struct {
		name      string
		byteCount ByteCount
		// what the claim needs on its ledger first
		providerNat bool
		provider    bool
		try         func(t *testing.T, client *Client, budget *TransferMemoryBudget, nat *LocalUserNat, provider *RemoteUserNatProvider) (func(), error)
	}
	claims := []claim{
		{
			name:      "nat",
			byteCount: natMemoryFixedBytes,
			try: func(t *testing.T, _ *Client, budget *TransferMemoryBudget, _ *LocalUserNat, _ *RemoteUserNatProvider) (func(), error) {
				settings := DefaultLocalUserNatSettings()
				settings.MemoryBudget, settings.Log = budget, NewNoopLogger()
				nat, err := TryNewLocalUserNat(t.Context(), "fixed-claim", settings)
				if err != nil {
					return nil, err
				}
				return func() { nat.CloseAndWait(context.Background()) }, nil
			},
		},
		{
			name:        "provider",
			byteCount:   providerByteCount,
			providerNat: true,
			try: func(t *testing.T, client *Client, _ *TransferMemoryBudget, nat *LocalUserNat, _ *RemoteUserNatProvider) (func(), error) {
				provider, err := TryNewRemoteUserNatProvider(client, nat, DefaultRemoteUserNatProviderSettings())
				if err != nil {
					return nil, err
				}
				return provider.Close, nil
			},
		},
		{
			name:        "provider with its stats registration",
			byteCount:   providerByteCount + kib(1),
			providerNat: true,
			try: func(t *testing.T, client *Client, _ *TransferMemoryBudget, nat *LocalUserNat, _ *RemoteUserNatProvider) (func(), error) {
				provider, unsubscribe, err := TryNewRemoteUserNatProviderWithPacketStats(client, nat, DefaultRemoteUserNatProviderSettings(),
					func(*RemoteUserNatProvider, *PacketStats) {})
				if err != nil {
					return nil, err
				}
				return func() { unsubscribe(); provider.Close() }, nil
			},
		},
		{
			name:        "stats registration",
			byteCount:   kib(1),
			providerNat: true,
			provider:    true,
			try: func(t *testing.T, _ *Client, _ *TransferMemoryBudget, _ *LocalUserNat, provider *RemoteUserNatProvider) (func(), error) {
				return provider.TryAddPacketStatsCallback(func(*PacketStats) {})
			},
		},
	}
	for _, c := range claims {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				budget := NewTransferMemoryBudget(mib(4))
				client := newNatProviderMemoryClient(t)
				var nat *LocalUserNat
				if c.providerNat {
					nat = newNatProviderMemoryNat(t, budget)
				}
				var provider *RemoteUserNatProvider
				if c.provider {
					provider = newNatProviderMemory(t, client, nat, nil)
				}
				synctest.Wait()

				// the ledger's other owners leave a byte less than the claim and
				// the room
				fill := budget.Available() - (c.byteCount + room - 1)
				if !budget.TryReserve(fill) {
					t.Fatalf("%s: could not fill the ledger", c.name)
				}
				defer func() { budget.Release(fill) }()
				release, err := c.try(t, client, budget, nat, provider)
				if err == nil {
					release()
					t.Errorf("%s: a %d-byte claim was admitted with %d bytes free, taking the flows' %d-byte progress room",
						c.name, c.byteCount, c.byteCount+room-1, room)
				} else if !errors.Is(err, ErrNatMemoryBudget) {
					t.Fatalf("%s: refused with %v, want ErrNatMemoryBudget", c.name, err)
				}
				synctest.Wait()
				if free := budget.Available(); free != c.byteCount+room-1 {
					t.Errorf("%s: %d bytes free after the refusal, want the %d before it", c.name, free, c.byteCount+room-1)
				}

				// with the claim and the room free, the claim is admitted and
				// leaves the room
				fill -= 1
				budget.Release(1)
				release, err = c.try(t, client, budget, nat, provider)
				if err != nil {
					t.Fatalf("%s: refused with the claim and the room free: %v", c.name, err)
				}
				synctest.Wait()
				if free := budget.Available(); free != room {
					t.Errorf("%s: %d bytes free with the claim admitted, want the room's %d", c.name, free, room)
				}
				release()
			})
		})
	}
}
