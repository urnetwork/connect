package connect

import (
	"reflect"
	"testing"
)

// Settings that were removed together with the code they selected. A field that
// comes back with a merge of an older branch would compile, be set, and do
// nothing, so each one is checked by name.
func TestRemovedSettingsStayRemoved(t *testing.T) {
	for _, removed := range []struct {
		settings any
		names    []string
	}{
		// sent udp without a Transfer ack; UdpTransferNoAck decides that
		{settings: MultiClientSettings{}, names: []string{"UdpCollapsePrevention"}},
		// nothing read these
		{settings: RemoteUserNatProviderSettings{}, names: []string{"IngressDispatchTimeout"}},
		{settings: WebRtcSettings{}, names: []string{"FastPathNoProgressTimeout"}},
		// nothing set these: an SCTP window floor and burst cap, and a keepalive
		// for the provider's upstream sockets apart from the dial's
		{settings: WebRtcSettings{}, names: []string{"SctpMinCwnd", "SctpFastRtxWnd"}},
		{settings: TcpBufferSettings{}, names: []string{"ProviderKeepAliveConfig"}},
		// the loop that sent a provide ping, which nothing ever turned on
		{settings: ContractManagerSettings{}, names: []string{"ProvidePingTimeout"}},
		// contracts keyed by destination alone, and the list of used contract
		// ids sent with each request
		{settings: ContractManagerSettings{}, names: []string{"LegacyCreateContract", "TrackUsedContracts"}},
		// the audits of a peer, which the platform never read
		{settings: ClientSettings{}, names: []string{"SendPeerAudits"}},
		{settings: ReceiveBufferSettings{}, names: []string{"MaxPeerAuditDuration"}},
		// the growth of a full H1 queue
		{settings: ReceiveBufferSettings{}, names: []string{
			"H1SequenceBufferAdaptiveMaxSize",
			"H1SequenceBufferAdaptiveStepSize",
			"H1SequenceBufferAdaptiveSaturationThreshold",
			"H1SequenceBufferAdaptiveSaturationWindow",
			"H1SequenceBufferAdaptiveMaxByteCount",
			"H1SequenceBufferAdaptiveStepByteCount",
		}},
		// a faster acknowledgement of an upload that starts or recovers;
		// SteadyAckEverySegments acknowledges at every window
		{settings: TcpBufferSettings{}, names: []string{
			"QuickackEverySegments",
			"StartQuickackByteCount",
			"RecoveryQuickackByteBound",
			"QuickackImmediateSegmentCount",
			"QuiescenceBound",
		}},
		// a bound on the window from a path round trip kept by time
		{settings: SendBufferSettings{}, names: []string{"WindowLatencyBudget"}},
		// a fixed cut of a resend budget; the budget follows its owner's limit
		{settings: SendBufferSettings{}, names: []string{"ResendQueueBudgetFraction"}},
		// one message in flight on an unreliable carrier at its floor; only a
		// full flight sends what follows to the reliable one
		{settings: SendBufferSettings{}, names: []string{"UnreliableFloorSingleFlight"}},
		// kept the selective acknowledgements from recovering a message whose
		// own timer had been deferred
		{settings: SendBufferSettings{}, names: []string{"DeferredItemIsLateForTheScoreboard"}},
		// a retransmit timer of the mean round trip plus four deviations
		{settings: SendBufferSettings{}, names: []string{"ReliableTimerUsesDeviation"}},
		// a bound on what a reliable carrier may hold, from what it delivered
		{settings: SendBufferSettings{}, names: []string{"ReliableAdmissionBoundedByDelivery"}},
		// a recovery that read a reliable carrier's silence as one event
		{settings: SendBufferSettings{}, names: []string{"ReliableLaneProvenRecovery"}},
	} {
		settingsType := reflect.TypeOf(removed.settings)
		for _, name := range removed.names {
			if _, ok := settingsType.FieldByName(name); ok {
				t.Errorf("%s.%s is back, without the code that read it", settingsType.Name(), name)
			}
		}
	}
}
