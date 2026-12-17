package connect

// The memory of carrier dials in flight (owner 2026-12-15).
//
// A dial's client memory is outside every steady ledger: the carrier's claim
// (PlatformTransportBudget) covers the connection once it is up, not the TLS
// or QUIC handshake, the hybrid post-quantum key share, a rejected ECH
// config's second handshake, the upgrade, or the ML-DSA-87 platform-auth
// check on the way. One dial costs tens to hundreds of KiB; a network change
// kicks every carrier of a device at once (KickReconnectLimit 12), and a
// tunnel start dials every restored window. On the iOS packet tunnel that
// burst, on top of a heap at its soft limit, reached the 50-MiB kill.
//
// So an owner can give its transports one ledger of dials in flight
// (PlatformTransportSettings.DialMemoryBudget). Each dial reserves its
// measured worst case (H1DialMemoryByteCount, H3DialMemoryByteCount) before it
// starts and gives it back when the dial ends, connected or not. Each further
// attempt the strategy makes of an h1 dial, beside the first, reserves the
// same while it dials (net_http_dial_attempt_memory.go). While the
// ledger is full a dial waits in order behind the ones before it: it is never
// refused or dropped, and its wait is outside its dial timeouts, so a wait is
// not a failure and starts no backoff. The ledger never holds more than its
// total; a dial larger than the whole ledger reserves the whole ledger, so
// it still runs alone.
//
// The reservation is taken after the runner's pacing and, for the h3 family,
// after its gate (platform_h3_gate.go), right before the dial, and is held
// only through the dial. A holder waits on nothing but its own dial, which
// its timeouts bound, so the ledger cannot deadlock. A kick during the wait
// keeps the dial's place: the dial has not started, so it will be made on the
// new path anyway. A hold or the runner's end withdraws the wait.

import (
	"context"
)

// The bytes a dial of the mode reserves from the owner's dial ledger.
func (self *PlatformTransportSettings) dialMemoryByteCount(mode TransportMode) ByteCount {
	switch mode {
	case TransportModeH1:
		return self.H1DialMemoryByteCount
	default:
		return self.H3DialMemoryByteCount
	}
}

// Reserves the memory of one dial of the mode from the owner's dial ledger,
// waiting in order while it is full. ctx bounds the wait: the runner's
// context, or for the h3 family its gate lease's. Returns the release, which
// may be called more than once and must be called once the dial ends, and
// dialWaitElapsed when the dial may start; dialWaitHeld when the transport
// became held, or dialWaitClosed when ctx ended, before the reservation, with
// nothing reserved. Without a ledger the dial starts at once.
func (self *PlatformTransport) waitDialMemory(ctx context.Context, mode TransportMode) (release func(), wait dialWait) {
	memory, wait := self.waitDialAttemptMemory(ctx, mode)
	return memory.endDial, wait
}

// waitDialMemory, returning the dial's attempt memory, which owns the
// reservation: the dial's context carries it (withDialAttemptMemory), so each
// of the strategy's attempts of the dial holds its memory too
// (net_http_dial_attempt_memory.go). Its endDial is the release. Nil without a
// ledger.
func (self *PlatformTransport) waitDialAttemptMemory(ctx context.Context, mode TransportMode) (memory *dialAttemptMemory, wait dialWait) {
	if self.settings == nil || self.settings.DialMemoryBudget == nil {
		return nil, dialWaitElapsed
	}
	budget := self.settings.DialMemoryBudget
	byteCount := min(self.settings.dialMemoryByteCount(mode), budget.TotalByteCount())
	if byteCount <= 0 {
		return nil, dialWaitElapsed
	}
	reserved, waiter := budget.tryReserveOrQueue(byteCount)
	if !reserved {
		if waiter == nil {
			return nil, dialWaitElapsed
		}
		if self.settings.dialMemoryWaitForTest != nil {
			self.settings.dialMemoryWaitForTest()
		}
		for !reserved {
			var held bool
			var heldChanged chan struct{}
			if self.held != nil {
				held, heldChanged = self.heldNotify()
			}
			if held {
				waiter.abandon()
				return nil, dialWaitHeld
			}
			select {
			case <-ctx.Done():
				waiter.abandon()
				return nil, dialWaitClosed
			case <-heldChanged:
			case <-waiter.ready:
				reserved = true
			}
		}
	}
	return newDialAttemptMemory(budget, byteCount), dialWaitElapsed
}
