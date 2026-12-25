package connect

// transport_h1_direct_probe.go -- a direct connection that carries nothing and
// shows whether tcp works, for a device whose h1 claims leave no memory to dial
// without an extender.
//
// A device learns that tcp works from a direct h1 connection of its own
// (platform_transport_budget_extender_move.go). When extenders carry as many
// transports as have room for it and what is left is less than an h1 claim, no
// transport dials without one. After tcp came back on the network, those that
// waited then had no connection until the network changed.
//
// So one that waits opens a tls connection to the platform, sends nothing on it,
// and holds it while it waits (startProbe has the conditions). For a transport that
// waits for its first claim, one that an extender carries does. It proves tcp
// exactly as an h1 connection does: once it has been up for
// H1DirectProofTimeout, and while it lives. A device makes one probe at a time.
// The next one follows after a retry delay that doubles up to
// H1CarrierRetryMaxDelay whatever became of the last, and at once when the network
// changes. One that has proven tcp goes on when its transport no longer waits,
// until a transport's own connection has proven the same. When the network ends it
// before that, and soon, tcp does not hold (loseProbe).
//
// Nobody waits for a probe's memory. Its dial takes as much of the dial ledger as
// any h1 dial, but only while no one waits there, and it ends as soon as other
// work needs the ledger's memory (tryReserveSpare). The connection it holds is
// small work, which the ledger counts and no admission reads.

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"time"
)

// A running probe, of the runner that waits for its h1 claim, or that an extender
// carries. A nil one is no probe.
type h1DirectProbe struct {
	budget *PlatformTransportBudget
	proof  *platformTransportBudgetProbe
	cancel context.CancelFunc
	done   chan struct{}
}

// Closes when the probe is over; nil without one.
func (self *h1DirectProbe) over() <-chan struct{} {
	if self == nil {
		return nil
	}
	return self.done
}

func (self *h1DirectProbe) end() {
	if self != nil {
		self.cancel()
		<-self.done
	}
}

// The runner has its h1 claim, and dials, or its connection is over. A probe that is
// still to prove tcp is of no more use than that dial, or another one's.
func (self *h1DirectProbe) leave() {
	if self != nil && !self.budget.isProbeProven(self.proof) {
		self.end()
	}
}

// Ends the probe when nothing depends on it any more.
func (self *h1DirectProbe) watch(ctx context.Context) {
	for {
		over, notify := self.budget.isProbeOver(self.proof)
		if over {
			self.cancel()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-notify:
		}
	}
}

func (self *PlatformTransport) startH1DirectProbe(ctx context.Context, claim *platformTransportBudgetReservation, proof *platformTransportBudgetProbe) *h1DirectProbe {
	ctx, cancel := context.WithCancel(ctx)
	probe := &h1DirectProbe{budget: claim.budget, proof: proof, cancel: cancel, done: make(chan struct{})}
	go HandleError(func() { probe.watch(ctx) })
	go HandleError(func() {
		defer close(probe.done)
		defer cancel()
		defer claim.budget.endProbe(proof)
		self.runH1DirectProbe(ctx, claim, proof)
	})
	return probe
}

// Dials and holds the probe's connection until that or ctx ends.
func (self *PlatformTransport) runH1DirectProbe(ctx context.Context, claim *platformTransportBudgetReservation, proof *platformTransportBudgetProbe) {
	conn, err := self.dialH1DirectProbe(ctx, claim)
	if err != nil {
		return
	}
	defer conn.Close()
	connectTime := time.Now()
	stopClose := context.AfterFunc(ctx, func() { conn.Close() })
	defer stopClose()
	if budget, byteCount := self.settings.DialMemoryBudget, self.settings.H1DirectProbeMemoryByteCount; budget != nil && 0 < byteCount {
		budget.Count(byteCount)
		defer budget.Uncount(byteCount)
	}
	timer := time.AfterFunc(self.settings.H1DirectProofTimeout, func() { claim.budget.proveByProbe(proof) })
	defer timer.Stop()
	// the platform has nothing to answer, so this returns when it or the
	// network ends the connection
	for buffer := make([]byte, 1); err == nil; {
		_, err = conn.Read(buffer)
	}
	// the platform may end a connection on which nothing is asked, and a hold
	// says nothing about the network
	if ctx.Err() == nil && !errors.Is(err, io.EOF) && !self.h1DialParked() && time.Since(connectTime) < self.settings.H1MoveTrialTimeout {
		claim.budget.loseProbe(proof, self.settings.H1MoveStopTimeout, self.settings.H1MoveStopMaxTimeout)
	}
}

var errH1DirectProbeMemory = errors.New("the dial ledger has no memory to spare for a probe")

// The probe's dial, in memory of the dial ledger that no other work needs.
func (self *PlatformTransport) dialH1DirectProbe(ctx context.Context, claim *platformTransportBudgetReservation) (net.Conn, error) {
	dialCtx, cancel := context.WithCancel(self.dialContext(ctx))
	defer cancel()
	if budget := self.settings.DialMemoryBudget; budget != nil {
		byteCount := min(self.settings.dialMemoryByteCount(TransportModeH1), budget.TotalByteCount())
		if self.settings.MemoryBackstop.Over() {
			// the dials go one at a time
			return nil, errH1DirectProbeMemory
		}
		refused, reserved := budget.tryReserveSpare(byteCount)
		if !reserved {
			return nil, errH1DirectProbeMemory
		}
		memory := self.newDialAttemptMemory(budget, byteCount, self.settings.dialRetryMemoryByteCount(TransportModeH1))
		memory.spare = true
		defer memory.endDial()
		dialCtx = withDialAttemptMemory(dialCtx, memory)
		done := dialCtx.Done()
		go HandleError(func() {
			select {
			case <-refused:
				cancel()
			case <-done:
			}
		})
	}
	dialCtx = withH1ExtenderDial(dialCtx, &h1ExtenderDial{claim: claim, directOnly: true})
	return self.clientStrategy.dialDirectProbe(dialCtx, self.platformUrl)
}

// Opens a tls connection to the host of a websocket address, with the dialers
// that an h1 dial of ctx takes, and sends nothing on it. What becomes of it says
// nothing about the dialers.
func (self *ClientStrategy) dialDirectProbe(ctx context.Context, address string) (net.Conn, error) {
	platformUrl, err := url.Parse(address)
	if err != nil {
		return nil, err
	}
	port := platformUrl.Port()
	if port == "" {
		port = "443"
	}
	hostPort := net.JoinHostPort(platformUrl.Hostname(), port)
	causes := newHttpRequestCauses(ctx)
	result := self.parallelEval(ctx, true, func(handleCtx context.Context, dialer *clientDialer) *evalResult {
		if h1ExtenderDialFrom(handleCtx).leavesOut(dialer) || dialer.dialTlsContext == nil {
			return causes.track(&evalResult{err: errH1DialRouteLeftOut})
		}
		conn, err := dialer.dialTlsContext(handleCtx, "tcp", hostPort)
		return causes.track(&evalResult{probeConn: conn, err: err})
	})
	if result == nil {
		return nil, causes.exhausted(ctx, self.ctx)
	}
	return result.probeConn, result.err
}
