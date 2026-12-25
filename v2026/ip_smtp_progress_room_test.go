package connect

// A provider's smtp guard charges each mail flow's prefix (natSmtpFlowBytes,
// 160 KiB) to its nat's ledger for as long as the flow lives, idle up to
// smtpFlowIdleTimeout, and its owner's connection times for the window. Those
// are lifetime claims, and they leave the ledger the room its flows' lifetime
// claims leave for the flows to move data (natFlowProgressByteCount), as a
// flow's own claim does (reserveNatFlowMemory). A guard that took that room
// could keep every flow of the nat from getting a byte back for as long as
// the mail flow lived.

import (
	"bytes"
	"context"
	"net"
	"testing"
	"testing/synctest"
)

// A mail connection opens on a provider whose nat ledger has room for its
// prefix and owner record but not for them and the progress room beside
// them; a flow of the nat then gets its upstream's response.
func TestNatProviderSmtpFlowLeavesTheProgressRoom(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		budget := NewTransferMemoryBudget(mib(2))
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
		smtpSettings := DefaultSmtpGuardSettings()
		provider := newNatProviderMemory(t, newNatProviderMemoryClient(t), source.nat, func(settings *RemoteUserNatProviderSettings) {
			settings.SecurityPolicyGenerator = DisableSecurityPolicyWithStats
			settings.SmtpGuardSettings = smtpSettings
		})
		// the scripted source is the flows' receiver
		provider.localUserNatUnsub()
		settings := source.nat.settings.TcpBufferSettings
		answered := source.open(net.IPv4(203, 0, 113, 2), 40002)
		synctest.Wait()

		// other owners leave the ledger room for the mail flow's prefix and
		// owner record and less than a returned packet's charge beside them
		ownerConnectionsByteCount := smtpOwnerConnectionsByteCount(smtpSettings.MaxOwnerConnectionCount)
		smtpByteCount := natSmtpFlowBytes + ownerConnectionsByteCount
		free := smtpByteCount + natTcpReturnPacketChargeByteCount(settings) - 1
		other, ok := reserveNatMemory(budget, budget.Available()-free)
		if !ok {
			t.Fatal("the other owners were refused")
		}
		defer other.release()

		owner := NewId()
		verdict := provider.smtpIngressGuard.inspectForOwner(owner, smtpTestSyn(41000, smtpStartTlsPort, 100), nil)
		defer provider.smtpIngressGuard.retireOwner(owner)
		progressByteCount := natFlowProgressByteCount(settings.Mtu)
		if available := budget.Available(); available < progressByteCount {
			t.Errorf("the smtp guard's claims (verdict %d) leave %d bytes of the ledger free, short of the flows' progress room of %d",
				verdict, available, progressByteCount)
		}

		response := testingEgressPayload(7, 16*1024)
		go func() {
			answered.origin.Write(response)
		}()
		synctest.Wait()
		if received := source.receivedBytes(answered); !bytes.Equal(received, response) {
			t.Fatalf("beside a mail connection a flow received %d of its %d-byte response, with %d bytes of the ledger free",
				len(received), len(response), budget.Available())
		}
	})
}
