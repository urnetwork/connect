// An optional in-process TCP service receives the principal on the
// connection's own sealed contract. It opens no system listener, makes
// no loopback dial and accepts no subsequent address lookup (QD-2018).

package connect

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A stable identity for one service binding across policy generations.
// A change is a withdrawal for all flows that used the previous binding.
type EgressTcpEndpoint struct {
	accept func(context.Context, BridgePrincipal) (net.Conn, error)
}

// Accept returns a connection for one verified principal or an error.
// There is no fallback dial. The hook retains the same endpoint until a
// different service is installed.
func NewEgressTcpEndpoint(accept func(context.Context, BridgePrincipal) (net.Conn, error)) *EgressTcpEndpoint {
	if accept == nil {
		return nil
	}
	return &EgressTcpEndpoint{accept: accept}
}

// C13 seals the subject's client id. The hook verified its association
// with the sidecar id on the same network, under a live delegation.
func egressLocalTcpAllowed(flow *EgressFlow, decision EgressDecision) bool {
	principal := flow.Principal
	return flow.Protocol == IpProtocolTcp && flow.ProvideMode == protocol.ProvideMode_Network &&
		flow.ContractClass == ContractClassData && flow.Sealed && flow.SourceSubjectSidecarHeld &&
		flow.SourceSubject != (Id{}) && flow.SourceNetwork != (Id{}) && principal != nil &&
		principal.Subject != (Id{}) && principal.Network == flow.SourceNetwork && principal.ShareId == (Id{}) &&
		time.Now().Before(principal.NotAfter) && flow.To.IsValid() && flow.To.Port() != 0 &&
		decision.Target == (netip.AddrPort{}) && decision.DeliverSource == (netip.Addr{}) &&
		decision.LocalTcp != nil && decision.LocalTcp.accept != nil
}

// Use the registered principal, by value. A delayed open after its
// expiry, a withdrawal, or a service returning no socket refuses the dial.
func (self *egressFlowState) openLocalTcp(ctx context.Context, reg *egressRegistration) (net.Conn, error) {
	refused := errors.New("in-process TCP service unavailable")
	if reg == nil || reg.decision.Verdict != EgressVerdictLocalTcp || reg.decision.LocalTcp == nil ||
		reg.decision.LocalTcp.accept == nil || reg.principal == nil || self.registration.Load() != reg ||
		self.closed.Load() || ctx.Err() != nil || !time.Now().Before(reg.principal.NotAfter) {
		return nil, refused
	}
	conn, err := reg.decision.LocalTcp.accept(ctx, *reg.principal)
	if err != nil || conn == nil || self.closed.Load() || ctx.Err() != nil || !time.Now().Before(reg.principal.NotAfter) {
		if conn != nil {
			conn.Close()
		}
		return nil, refused
	}
	return conn, nil
}
