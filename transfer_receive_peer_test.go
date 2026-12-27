package connect

import (
	"testing"
	"time"
)

// A custom P2P lane that names its peer carries that peer's frames under
// P2pPeerSourceOnly and nobody else's; one that names none carries nothing.
func TestWithReceivePeerNamesACustomP2pLanesPeer(t *testing.T) {
	t.Parallel()
	peerId := NewId()
	for _, c := range []struct {
		name       string
		properties TransferCarrierProperties
		sourceId   Id
		delivered  bool
	}{
		{"the peer", TransferCarrierProperties{}.WithAuthenticatedSource(peerId).WithReceivePeer(peerId), peerId, true},
		{"another", TransferCarrierProperties{}.WithAuthenticatedSource(peerId).WithReceivePeer(peerId), NewId(), false},
		{"no peer named", TransferCarrierProperties{}.WithAuthenticatedSource(peerId), peerId, false},
	} {
		drops := make(chan struct{}, 8)
		fixture := newSourceRuleFixture(t, TransportTypeUnknown, requireP2pPeerSourceOnly, func(settings *ClientSettings) {
			settings.afterP2pSourceDropForTest = func() {
				drops <- struct{}{}
			}
		})
		fixture.client.ContractManager().AddNoContractPeer(c.sourceId)
		route := make(chan []byte)
		fixture.client.RouteManager().UpdateTransportWithProperties(
			NewReceiveGatewayTransportWithType(TransportTypeP2p),
			[]Route{route},
			c.properties,
		)
		route <- sourceRulePackBytes(t, fixture.client.ClientId(), newSourceRuleSequence(c.sourceId), sourceRuleSimpleFrame(c.name))
		if c.delivered {
			if delivery := fixture.requireDelivery(c.name); delivery.source.SourceId != peerId {
				t.Fatalf("%s: delivery %+v", c.name, delivery)
			}
			continue
		}
		select {
		case <-drops:
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the frame was not refused", c.name)
		}
	}
}
