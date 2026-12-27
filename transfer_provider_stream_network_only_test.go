package connect

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/protocol"
)

// A P2P stream shows each end's address to the other, so a client that serves
// guests as well as its own network opens one with a peer of its network alone
// (`ClientSettings.ProviderStreamNetworkOnly`).
func TestProviderStreamNetworkOnlyRefusesAGuest(t *testing.T) {
	for _, networkOnly := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		settings := DefaultClientSettings()
		settings.ProviderStreamPolicy = true
		settings.ProviderStreamNetworkOnly = networkOnly
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		client.ContractManager().SetProvideModesWithReturnTraffic(
			map[protocol.ProvideMode]bool{
				protocol.ProvideMode_Network:          true,
				protocol.ProvideMode_FriendsAndFamily: true,
			},
		)

		guestId, peerId := NewId(), NewId()
		client.streamManager.NetworkPeerWindowClientAuthenticated(peerId)
		AssertEqual(t, !networkOnly, client.streamManager.allowStreamOpen(&guestId, nil))
		AssertEqual(t, !networkOnly, client.streamManager.allowStreamOpen(nil, &guestId))
		AssertEqual(t, true, client.streamManager.allowStreamOpen(&peerId, nil))

		client.Close()
		cancel()
	}
}
