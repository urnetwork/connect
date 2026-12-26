package connect

// The room a nat's connections leave its ledger for the data of all of them
// (natFlowDataRoomBytes), beside the progress room.

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
)

// A phone's apps open connections on the local route until its nat admits no
// more: those admitted leave each other room to download with. The nat ledger is
// the iOS device's at its 32-MiB target, with the device's two nats. Before, 13
// connections left 27,521 bytes of it, and those that downloaded at once moved
// next to nothing.
func TestNatConnectionsLeaveEachOtherRoomForData(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		budget := NewTransferMemoryBudget(1398101)
		idleSettings := DefaultLocalUserNatSettings()
		idleSettings.Log = NewNoopLogger()
		idleSettings.MemoryBudget = budget
		idle, err := TryNewLocalUserNat(ctx, "the device's other nat", idleSettings)
		if err != nil {
			t.Fatal(err)
		}
		source := newNatScriptedTcpSource(t, ctx, budget)
		defer func() {
			cancel()
			source.stateLock.Lock()
			for _, flow := range source.flows {
				flow.origin.Close()
			}
			source.stateLock.Unlock()
			source.nat.CloseAndWait(context.Background())
			idle.CloseAndWait(context.Background())
		}()

		openCount := 0
		for i := range 64 {
			if _, opened := source.tryOpen(net.IPv4(203, 0, 113, byte(1+i)), 40001+i); !opened {
				break
			}
			openCount += 1
		}
		room := kib(144) + natFlowProgressByteCount(source.nat.settings.TcpBufferSettings.Mtu)
		free := budget.Available()
		if free < room {
			t.Fatalf("%d connections leave %d bytes of the ledger for their data, want at least 144 KiB beside the progress room", openCount, free)
		}
		// and none is refused while the room is there
		if claim := natTcpFlowMemoryByteCount(source.nat.settings.TcpBufferSettings); claim+room <= free {
			t.Fatalf("a connection of %d bytes was refused with %d bytes free, %d more than the room of %d", claim, free, free-room, room)
		}
		if openCount < 13 {
			t.Fatalf("the nat admits %d connections, want at least the 13 it admitted before", openCount)
		}
	})
}

// A new connection leaves that room in the nat's own ledger alone: it opens
// while the device's other traffic holds all of the device root but what the
// connection needs to move data.
func TestNatConnectionOpensBesideAFullDeviceRoot(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		root := NewTransferMemoryBudget(mib(4))
		budget := NewTransferMemoryBudgetWithParent(mib(2), root)
		source := newNatScriptedTcpSource(t, ctx, budget)
		defer func() {
			cancel()
			source.stateLock.Lock()
			for _, flow := range source.flows {
				flow.origin.Close()
			}
			source.stateLock.Unlock()
			source.nat.CloseAndWait(context.Background())
		}()
		settings := source.nat.settings.TcpBufferSettings
		needed := natTcpFlowMemoryByteCount(settings) + natFlowProgressByteCount(settings.Mtu)
		others := root.Available() - needed
		if !root.TryReserve(others) {
			t.Fatal("the device's other traffic was refused")
		}
		defer root.Release(others)
		if _, opened := source.tryOpen(net.IPv4(203, 0, 113, 1), 40001); !opened {
			t.Fatalf("a connection that needs %d bytes was refused with %d of the root and %d of the nat's ledger free", needed, root.Available(), budget.Available())
		}
	})
}
