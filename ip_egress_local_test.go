// In-memory checks for the sealed, same-network endpoint and its
// generation fence. These tests never open an operating-system socket.

package connect

import (
	"context"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A real provider lane resolves its own sealed connection to the exact
// verified sidecar, which is distinct from the contract's client id.
func TestEgressLocalTcpSealedLane(t *testing.T) {
	assertMessagePoolOwnership(t)
	peer := newEgressLanePeer()
	want := BridgePrincipal{Subject: NewId(), Network: peer.network, NotAfter: time.Now().Add(time.Minute)}
	got := make(chan BridgePrincipal, 1)
	client, server := net.Pipe()
	defer server.Close()
	defer client.Close()
	endpoint := NewEgressTcpEndpoint(func(_ context.Context, who BridgePrincipal) (net.Conn, error) {
		got <- who
		return client, nil
	})
	hook := newEgressTestHook()
	hook.setVerifier(func(TransferPath, Peer) *BridgePrincipal { return &want })
	hook.setResolver(func(*EgressFlow) EgressDecision {
		return EgressDecision{Verdict: EgressVerdictLocalTcp, LocalTcp: endpoint}
	})
	var dials atomic.Int32
	rig := newEgressLaneProvider(t, hook, nil, func(settings *LocalUserNatSettings) {
		settings.TcpBufferSettings.DialContextSettings.DialContext = func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return nil, net.ErrClosed
		}
	})
	source := SourceId(NewId())
	rig.receive(t, source, peer.peer(ContractClassData), egressLanePackets(4)[IpProtocolTcp])
	peer.checkFlow(t, hook.takeFlow(t), source, IpProtocolTcp)
	select {
	case who := <-got:
		if who != want || dials.Load() != 0 {
			t.Fatalf("flow=%+v dials=%d", who, dials.Load())
		}
	case <-time.After(egressTestTimeout):
		t.Fatalf("no in-process destination, dials=%d", dials.Load())
	}
}

// Neither an incomplete flow nor an endpoint combined with a dial target
// can select a local service.
func TestEgressLocalTcpRefusals(t *testing.T) {
	peer := newEgressLanePeer()
	identity := BridgePrincipal{Subject: NewId(), Network: peer.network, NotAfter: time.Now().Add(time.Minute)}
	flow := EgressFlow{
		Protocol: IpProtocolTcp, Sealed: true, Principal: &identity, ContractClass: ContractClassData,
		ProvideMode: protocol.ProvideMode_Network, SourceSubject: peer.subject, SourceSubjectSidecarHeld: true,
		SourceNetwork: peer.network, To: netip.MustParseAddrPort("100.80.1.2:22"),
	}
	binding := NewEgressTcpEndpoint(func(context.Context, BridgePrincipal) (net.Conn, error) { return nil, net.ErrClosed })
	decision := EgressDecision{Verdict: EgressVerdictLocalTcp, LocalTcp: binding}
	if addr, ok := egressDial(&flow, decision, 4); !ok || addr != flow.To {
		t.Fatal("valid decision refused")
	}
	for name, edit := range map[string]func(*EgressFlow, *EgressDecision){
		"unsealed":      func(f *EgressFlow, d *EgressDecision) { f.Sealed = false },
		"unbound":       func(f *EgressFlow, d *EgressDecision) { f.Principal = nil },
		"no subject":    func(f *EgressFlow, d *EgressDecision) { f.SourceSubject = Id{} },
		"not a sidecar": func(f *EgressFlow, d *EgressDecision) { f.SourceSubjectSidecarHeld = false },
		"share":         func(f *EgressFlow, d *EgressDecision) { f.Principal.ShareId = NewId() },
		"foreign":       func(f *EgressFlow, d *EgressDecision) { f.SourceNetwork = NewId() },
		"lapsed":        func(f *EgressFlow, d *EgressDecision) { f.Principal.NotAfter = time.Now() },
		"udp":           func(f *EgressFlow, d *EgressDecision) { f.Protocol = IpProtocolUdp },
		"service":       func(f *EgressFlow, d *EgressDecision) { f.ProvideMode = protocol.ProvideMode_Service },
		"no class":      func(f *EgressFlow, d *EgressDecision) { f.ContractClass = ContractClassUnset },
		"no handler":    func(f *EgressFlow, d *EgressDecision) { d.LocalTcp = nil },
		"empty handler": func(f *EgressFlow, d *EgressDecision) { d.LocalTcp = &EgressTcpEndpoint{} },
		"pass":          func(f *EgressFlow, d *EgressDecision) { d.Verdict = EgressVerdictPass },
		"map":           func(f *EgressFlow, d *EgressDecision) { d.Target = f.To },
		"deliver":       func(f *EgressFlow, d *EgressDecision) { d.DeliverSource = f.To.Addr() },
	} {
		candidate, changed, person := flow, decision, identity
		candidate.Principal = &person
		edit(&candidate, &changed)
		if _, ok := egressDial(&candidate, changed, 4); ok {
			t.Errorf("accepted %s", name)
		}
	}
}

// Revalidation cannot transfer an already registered flow to a different
// service, even if that service has the same destination address.
func TestEgressLocalTcpReplacement(t *testing.T) {
	sealed := newEgressLanePeer()
	peer := sealed.peer(ContractClassData)
	hook := newEgressTestHook()
	hook.setVerifier(func(TransferPath, Peer) *BridgePrincipal {
		return &BridgePrincipal{Subject: NewId(), Network: sealed.network, NotAfter: time.Now().Add(time.Minute)}
	})
	accept := func(context.Context, BridgePrincipal) (net.Conn, error) { return nil, nil }
	current := NewEgressTcpEndpoint(accept)
	hook.setResolver(func(*EgressFlow) EgressDecision {
		return EgressDecision{Verdict: EgressVerdictLocalTcp, LocalTcp: current, PolicyGeneration: hook.generation.Load()}
	})
	settings := DefaultLocalUserNatSettings()
	settings.EgressHook = hook
	state := &egressFlowState{nat: newLocalUserNatEgress(settings), source: newEgressSource(&peer)}
	state.nat.hook.Store(&egressHookBox{hook: hook})
	path := egressTestFlowPath(IpProtocolTcp, net.IPv4(100, 80, 1, 2), 22)
	source := SourceId(NewId())
	ctx := t.Context()
	if out, _ := state.resolve(ctx, source, TransferKey{}, peer.ProvideMode, path); out != egressOutcomeDial {
		t.Fatalf("flow was not registered: %v", out)
	}
	if conn, err := state.openLocalTcp(ctx, state.registration.Load()); conn != nil || err == nil {
		t.Fatal("accepted a missing socket")
	}
	hook.generation.Add(1)
	if !state.recheck(ctx, source, TransferKey{}, peer.ProvideMode, path) {
		t.Fatal("the same binding did not survive a generation change")
	}
	current = NewEgressTcpEndpoint(accept)
	hook.generation.Add(1)
	if state.recheck(ctx, source, TransferKey{}, peer.ProvideMode, path) {
		t.Fatal("moved a flow to the replacement")
	}
}
