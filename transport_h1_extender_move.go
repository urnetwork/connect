package connect

// transport_h1_extender_move.go -- an h1 transport's move from its extender to a
// direct connection, for the memory of another transport
// (platform_transport_budget_extender_move.go).

import (
	"context"
	"errors"
	"time"
)

// The outcome of a route that an h1 dial left out. It says nothing about the
// route.
var errH1DialRouteLeftOut = errors.New("the h1 dial leaves this route out")

// Whether the dial takes some of the strategy's routes only. It ends with the
// round that tried those.
func (self *h1ExtenderDial) isPartial() bool {
	return self != nil && (self.directOnly || self.extenderOnly)
}

func (self *h1ExtenderDial) leavesOut(dialer *clientDialer) bool {
	return self.isPartial() && dialer.IsExtender() != self.extenderOnly
}

// What the transport's next dial knows of its extenders. A move leaves them out,
// and so does the first dial by a proof. A transport whose direct connection was
// lost soon leaves the other routes out once, or the race of a dial could give
// it the next such connection. So does one whose direct dial the platform answered
// with too many: that answer to one route ends the race of all.
func (self *PlatformTransport) startH1ExtenderDial(wait *h1CarrierWait) *h1ExtenderDial {
	dial := &h1ExtenderDial{claim: wait.claim}
	wait.moving, dial.directOnly = wait.claim.startDirectDial()
	wait.returns = wait.returns && (wait.claim.areMovesStopped() || wait.claim.isRateLimited())
	if wait.returns && !dial.directOnly && !wait.direct && self.clientStrategy != nil && self.clientStrategy.dialsWithExtender() {
		wait.returns = false
		dial.extenderOnly = true
	}
	return dial
}

// Whether a websocket dial of this transport can connect without an extender.
func (self *PlatformTransport) dialsWithoutExtender() bool {
	return self.clientStrategy != nil && self.clientStrategy.dialsWithoutExtender()
}

// Starts what a new h1 connection proves: one without an extender proves tcp once
// it has been up for H1DirectProofTimeout, and has lasted after H1MoveTrialTimeout.
// The end is called when the connection is over.
func (self *PlatformTransport) startH1DirectProof(wait *h1CarrierWait, extender bool) (end func()) {
	claim := wait.claim
	if claim == nil || extender || self.settings.H1DirectProofTimeout <= 0 {
		return func() {}
	}
	proof := time.AfterFunc(self.settings.H1DirectProofTimeout, claim.proveDirect)
	trial := time.AfterFunc(max(0, self.settings.H1MoveTrialTimeout), claim.noteDirectLasted)
	return func() {
		proof.Stop()
		trial.Stop()
		claim.endDirectProof()
	}
}

// The watch of one connection through an extender: whether to end it for a direct
// dial.
type h1ExtenderWatch struct {
	transport *PlatformTransport
	wait      *h1CarrierWait
	// the last probe that the transport made for another one that waits
	probe *h1DirectProbe
}

// When the watch of a connection asks again whether to end it.
type connectionLeaveWait struct {
	// the budget, or the user's settings of the extenders, changed
	capacity, extenders <-chan struct{}
	// the next look for tcp is due
	due <-chan time.Time
}

// Whether to end the connection now, and when to ask again. ctx is the runner's. The
// transport looks for tcp here when another one waits for it that cannot (startProbe).
func (self *h1ExtenderWatch) leaves(ctx context.Context) (leaves bool, wait connectionLeaveWait) {
	transport, claim := self.transport, self.wait.claim
	// before the settings and the claims are read
	wait.extenders = transport.clientStrategy.extenderSettingsNotify()
	wait.capacity = claim.budget.CapacityNotify()
	claim.setCanDialDirect(transport.dialsWithoutExtender())
	if !claim.startMove() {
		if 0 < transport.settings.H1DirectProofTimeout {
			proof, delay := claim.startProbe(transport.settings.ReconnectTimeout, transport.settings.H1CarrierRetryMaxDelay)
			if proof != nil {
				// the budget has let go of the last one
				self.probe.end()
				self.probe = transport.startH1DirectProbe(ctx, claim, proof)
			} else if 0 < delay {
				wait.due = time.After(delay)
			}
		}
		return false, wait
	}
	if !transport.dialsWithoutExtender() {
		// extenders alone since the dial
		claim.endMove()
		return false, wait
	}
	self.wait.moving = true
	return true, wait
}

// The connection is over. A probe that has proven tcp goes on, for the transports
// that leave their extenders by it.
func (self *h1ExtenderWatch) end() {
	self.probe.leave()
}

// The dial of a move failed. Returns whether the runner goes back to its
// extender at once, in the room it kept. It does after a delay when the platform
// takes no more dials for now (rateLimited). That stops the moves too: the platform
// may answer each direct dial so and take those through an extender, and the transports
// would leave their extenders for nothing one after the other, without end.
func (self *PlatformTransport) failH1Move(wait *h1CarrierWait, canceled bool, rateLimited bool) bool {
	if !wait.moving {
		return false
	}
	wait.moving = false
	if canceled {
		wait.claim.endMove()
		return false
	}
	self.log.Infof("[t]no direct connection in place of the extender's: back to the extender\n")
	wait.claim.failMove(self.settings.H1MoveStopTimeout, self.settings.H1MoveStopMaxTimeout, rateLimited)
	wait.returns = true
	return !rateLimited
}

// A direct connection ended after duration. One that had proven tcp and is lost
// within H1MoveTrialTimeout stops the moves, and so does one that a move made.
// The transport that had moved waits for its extender again, and for
// H1MoveTrialTimeout for nothing else. The budget keeps the memory for it
// (returnRoomLocked), and the direct connections that have some of it do not last
// longer on such a network: a transport whose own is lost as soon leaves its
// memory while that one needs it, and dials its extender next. So does one that
// h3 carries, for those that wait. Every other keeps its memory and dials again at
// once: a direct connection that does not last may be all that the network and the
// extender let it have.
func (self *PlatformTransport) endH1DirectConnection(wait *h1CarrierWait, duration time.Duration, lost bool) {
	moved := wait.moved
	wait.moved = false
	if wait.claim == nil {
		return
	}
	if !lost || self.settings.H1MoveTrialTimeout <= duration {
		wait.claim.endMoveTrial()
		return
	}
	if moved || 0 < self.settings.H1DirectProofTimeout && self.settings.H1DirectProofTimeout <= duration {
		self.log.Infof("[t]a direct connection lasted %s: no transport leaves its extender for now\n", duration)
		wait.claim.stopMoves(self.settings.H1MoveStopTimeout, self.settings.H1MoveStopMaxTimeout)
	}
	if !wait.claim.areMovesStopped() {
		return
	}
	if !moved && !wait.claim.leavesMemory() {
		return
	}
	wait.returns = true
	if moved {
		wait.returnEndTime = time.Now().Add(self.settings.H1MoveTrialTimeout)
	}
	if moved || wait.claim.othersWait() {
		self.giveBackH1Claim(wait, wait.claim.lastCarrierByteCount(), !moved)
	}
}
