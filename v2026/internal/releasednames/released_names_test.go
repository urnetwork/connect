// A program that uses names of earlier releases that no longer do anything.
// It builds as long as the names stay as they were. They go with the next
// module path, and this program with them.
package releasednames

import (
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

func use(...any) {}

func TestDeprecatedNamesStillBuild(t *testing.T) {
	// a setting that a program raises has no effect and does no harm
	client := connect.DefaultClientSettings()
	client.SendPeerAudits = true
	contracts := client.ContractManagerSettings
	contracts.ProvidePingTimeout = time.Second
	contracts.LegacyCreateContract = true
	contracts.TrackUsedContracts = true
	receive := client.ReceiveBufferSettings
	receive.H1SequenceBufferAdaptiveMaxSize = 1
	receive.H1SequenceBufferAdaptiveStepSize = 1
	receive.H1SequenceBufferAdaptiveSaturationThreshold = 1
	receive.H1SequenceBufferAdaptiveSaturationWindow = time.Second
	receive.H1SequenceBufferAdaptiveMaxByteCount = connect.ByteCount(1)
	receive.H1SequenceBufferAdaptiveStepByteCount = connect.ByteCount(1)
	receive.MaxPeerAuditDuration = time.Second
	send := client.SendBufferSettings
	send.WindowLatencyBudget = time.Second
	send.ResendQueueBudgetFraction = 0.5
	send.UnreliableFloorSingleFlight = true
	send.DeferredItemIsLateForTheScoreboard = true
	send.ReliableTimerUsesDeviation = true
	send.ReliableAdmissionBoundedByDelivery = true
	send.ReliableLaneProvenRecovery = true
	if byteCount := send.ResendQueueBudgetByteCount(1024, true); byteCount != 1024 {
		t.Errorf("a resend budget of 1024 became %d", byteCount)
	}

	connect.DefaultMultiClientSettings().UdpCollapsePrevention = true
	connect.DefaultRemoteUserNatProviderSettings().IngressDispatchTimeout = time.Second
	tcp := connect.DefaultTcpBufferSettings()
	tcp.ProviderKeepAliveConfig = &net.KeepAliveConfig{Enable: true}
	tcp.QuickackEverySegments = 1
	tcp.StartQuickackByteCount = connect.ByteCount(1)
	tcp.RecoveryQuickackByteBound = connect.ByteCount(1)
	tcp.QuickackImmediateSegmentCount = 1
	tcp.QuiescenceBound = time.Second
	webRtc := connect.DefaultWebRtcSettings()
	webRtc.FastPathNoProgressTimeout = time.Second
	webRtc.SctpMinCwnd = uint32(1)
	webRtc.SctpFastRtxWnd = uint32(1)
	use(connect.EgressRealismStats{}.KeepAliveApplyErrorCount)

	audit := connect.NewPeerAudit(time.Now())
	use(audit.Abuse, audit.BadContractCount, audit.DiscardedByteCount, audit.DiscardedCount,
		audit.BadMessageByteCount, audit.BadMessageCount, audit.SendByteCount, audit.SendCount,
		audit.ResendByteCount, audit.ResendCount)
	sequenceAudit := connect.NewSequencePeerAudit(nil, connect.TransferPath{}, time.Second)
	sequenceAudit.SetStreamId(connect.NewId())
	sequenceAudit.Update(func(*connect.PeerAudit) {
		t.Error("an audit was collected")
	})
	sequenceAudit.Complete()

	key := connect.ContractKey{CompanionContract: true}
	if legacy := key.Legacy(); legacy != (connect.ContractKey{}) {
		t.Errorf("the key with its destination only is %v", legacy)
	}
}

// Never called: the methods need a running client.
func _(client *connect.Client, rttWindow *connect.RttWindow) {
	client.ReportAbuse(connect.TransferPath{})
	var _ time.Duration = rttWindow.DeviationRtt()
	var _ []connect.Id = client.ContractManager().Flush(true)
	var _ []connect.Id = client.ContractManager().FlushContractQueue(connect.ContractKey{}, true)
}
