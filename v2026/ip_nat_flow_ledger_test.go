package connect

import (
	"context"
	"net"
	"testing"
	"testing/synctest"
)

// Connections with a ledger of their own open while downloads hold the nat's
// ledger for data, take nothing of it, and stop at their own ledger's end. Both
// stay within the limit of the root they share.
func TestConnectionsWithTheirOwnLedgerOpenBesideDownloads(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const placeCount = 10
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		root := NewTransferMemoryBudget(mib(4))
		data := NewTransferMemoryBudgetWithParent(mib(1), root)
		flows := NewTransferMemoryBudgetWithParent(0, root)
		dialCount := 0
		settings := DefaultLocalUserNatSettings()
		settings.Log = NewNoopLogger()
		settings.MemoryBudget, settings.FlowMemoryBudget = data, flows
		settings.TcpBufferSettings.DialContextSettings = &DialContextSettings{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				dialCount += 1
				local, origin := net.Pipe()
				context.AfterFunc(ctx, func() { origin.Close() })
				return local, nil
			},
		}
		nat, err := TryNewLocalUserNat(ctx, "flow-ledger", settings)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			cancel()
			if err := nat.CloseAndWait(context.Background()); err != nil {
				t.Error(err)
			}
			if held := root.UsedByteCount(); held != 0 {
				t.Errorf("the closed nat and its connections hold %d bytes", held)
			}
		}()
		tcp := nat.settings.TcpBufferSettings
		flows.SetTotalByteCount(placeCount*natTcpFlowMemoryByteCount(tcp) + tcp.flowRoom().ledgerByteCount())
		download := data.Available() - NatFixedClaimProgressByteCount()
		if !data.TryReserve(download) {
			t.Fatal("the download holds the ledger")
		}
		defer data.Release(download)
		held := data.UsedByteCount()
		for index := range 2 * placeCount {
			path := &IpPath{
				Version: 4, Protocol: IpProtocolTcp,
				SourceIp: net.IPv4(10, 0, 0, 1).To4(), SourcePort: 40001 + index,
				DestinationIp: net.IPv4(203, 0, 113, 1).To4(), DestinationPort: 443,
			}
			packet := MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagSyn, 100, nil))
			if !nat.SendPacket(SourceId(NewId()), 0, packet, 0) {
				MessagePoolReturn(packet)
				t.Fatalf("connect %d was not taken", index+1)
			}
			synctest.Wait()
			if want := min(index+1, placeCount); dialCount != want {
				t.Fatalf("%d connections open after %d connects, want %d", dialCount, index+1, want)
			}
			if data.UsedByteCount() != held {
				t.Fatalf("connect %d left the data's ledger at %d bytes, want %d", index+1, data.UsedByteCount(), held)
			}
		}
		if used := flows.UsedByteCount(); used != placeCount*natTcpFlowMemoryByteCount(tcp) || root.UsedByteCount() != used+held {
			t.Fatalf("the connections hold %d bytes and the root %d", used, root.UsedByteCount())
		}
	})
}
