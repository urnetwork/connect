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
// measured worst case (H1DialMemoryByteCount, H3DialMemoryByteCount: what one
// handshake attempt allocates and the stacks of its goroutines, measured by
// memory_bound_scratch_transport_test.go) before it starts and gives it back
// when the dial ends, connected or not. Each further attempt the strategy
// makes of an h1 dial, beside the first, reserves the same while it dials,
// and an attempt's second tls handshake (a rejected ECH config) reserves
// H1DialRetryMemoryByteCount more before it starts
// (net_http_dial_attempt_memory.go). While the
// ledger is full a dial waits in order behind the ones before it: it is never
// refused or dropped, and its wait is outside its dial timeouts, so a wait is
// not a failure and starts no backoff. The ledger never holds more than its
// total; a dial larger than the whole ledger reserves the whole ledger, so
// it still runs alone.
//
// Dials over tcp and dials over udp wait in shares of their own
// (dialMemoryShares): memory that comes free goes to the longest waiting dial of
// the share that holds the least, and with a tie to the longest waiting of all.
// A network that carries only one of the two leaves every dial of the other to
// its timeout, and in one line those held the whole ledger while the dials that
// would have connected waited behind them. Nothing is set aside: a share that
// waits alone is given all that comes free. Only for a moment after a network change
// do the dials over udp leave room for the first one over tcp
// (leaveDialMemoryForH1Dials).
//
// The reservation is taken after the runner's pacing and, for the h3 family,
// after its gate (platform_h3_gate.go), right before the dial, and is held
// only through the dial. A holder waits on nothing but its own dial, which
// its timeouts bound, so the ledger cannot deadlock. A kick during the wait
// keeps the dial's place: the dial has not started, so it will be made on the
// new path anyway. A hold or the runner's end withdraws the wait.
//
// While the process is over the owner's measured memory backstop
// (PlatformTransportSettings.MemoryBackstop, memory_backstop.go) the dials go
// one at a time: a dial reserves only while the ledger holds no other dial,
// and otherwise waits for that or for a reading under the line. The API
// requests whose answers the ledger's share holds (net_http_body_ledger.go)
// take turns of their own over the line, and hold no dial back: the share
// leaves a dial room. A dial's further attempts and second handshakes wait
// the same way while another dial is in the ledger
// (net_http_dial_attempt_memory.go). The one that goes on is never held
// back, so a carrier can always come back.

import (
	"context"
)

// The shares of a dial ledger, by what the network has to carry for a dial to
// connect (newTransferMemoryBudgetEvenShareWithParent). An h1 dial takes its
// memory before the strategy picks its ways, and tcp to the platform is always
// among them beside those through extenders, so all of it is in the tcp share.
// The h3 family is in the udp share, its dns modes too: it goes through an
// extender only for a strategy that has no other way, and then the h1 dials go
// there as well.
type dialMemoryShares struct {
	tcp *TransferMemoryBudget
	udp *TransferMemoryBudget
}

// The share of this ledger that a dial of the mode reserves from.
func (self *TransferMemoryBudget) dialShare(mode TransportMode) *TransferMemoryBudget {
	shares := self.dialShares.Load()
	if shares == nil {
		self.dialShares.CompareAndSwap(nil, &dialMemoryShares{
			tcp: newTransferMemoryBudgetEvenShareWithParent(self),
			udp: newTransferMemoryBudgetEvenShareWithParent(self),
		})
		shares = self.dialShares.Load()
	}
	if isH3TransportMode(mode) {
		return shares.udp
	}
	return shares.tcp
}

// A network change ends the dials under way, and each transport dials again after a
// short random delay (ReconnectFastPathMaxDelay), while a dial that waited in line is
// given its memory at once. So h3 dials could take all of the ledger before the first
// h1 dial asked, and on a network that carries no h3 the h1 dials then waited until
// those had failed. For as long as that delay can last, the h3 dials have the memory
// of one and leave the rest to the first h1 dial. An h1 dial is never held back.
func (self *PlatformTransport) leaveDialMemoryForH1Dials() {
	if self.settings == nil || self.settings.DialMemoryBudget == nil || self.clientStrategy == nil || self.targetMode != TransportModeAuto {
		return
	}
	budget := self.settings.DialMemoryBudget
	budget.dialShare(TransportModeH3).leaveRoomFor(budget.dialShare(TransportModeH1), self.clientStrategy.settings.ReconnectFastPathMaxDelay)
}

// The bytes a dial of the mode reserves from the owner's dial ledger.
func (self *PlatformTransportSettings) dialMemoryByteCount(mode TransportMode) ByteCount {
	switch mode {
	case TransportModeH1:
		return self.H1DialMemoryByteCount
	default:
		return self.H3DialMemoryByteCount
	}
}

// The bytes an attempt of a dial of the mode reserves beyond its own before a
// second handshake. Only an h1 dial makes one: a QUIC dial whose ECH config
// is rejected fails, and the next dial offers the retry configs.
func (self *PlatformTransportSettings) dialRetryMemoryByteCount(mode TransportMode) ByteCount {
	switch mode {
	case TransportModeH1:
		return self.H1DialRetryMemoryByteCount
	default:
		return 0
	}
}

// Reserves the memory of one dial of the mode from its share of the owner's dial
// ledger, waiting in order while the ledger is full. ctx bounds the wait: the runner's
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
	budget = budget.dialShare(mode)
	retryByteCount := self.settings.dialRetryMemoryByteCount(mode)
	// over the backstop's line the device's dials go one at a time
	// (memory_backstop.go)
	for backstop := self.settings.MemoryBackstop; backstop != nil; {
		var heldChanged chan struct{}
		if self.held != nil {
			var held bool
			held, heldChanged = self.heldNotify()
			if held {
				return nil, dialWaitHeld
			}
		}
		reserved, ok, woken := backstop.waitTurn(ctx, budget, byteCount, heldChanged)
		if reserved {
			return self.newDialAttemptMemory(budget, byteCount, retryByteCount), dialWaitElapsed
		}
		if woken {
			// the hold changed: look at it again
			continue
		}
		if !ok {
			return nil, dialWaitClosed
		}
		break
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
	return self.newDialAttemptMemory(budget, byteCount, retryByteCount), dialWaitElapsed
}

// The attempt memory of a dial that reserves its own only with its first attempt that
// needs it, nil without a ledger.
func (self *PlatformTransport) lateDialAttemptMemory(mode TransportMode) *dialAttemptMemory {
	if self.settings == nil || self.settings.DialMemoryBudget == nil {
		return nil
	}
	budget := self.settings.DialMemoryBudget
	byteCount := min(self.settings.dialMemoryByteCount(mode), budget.TotalByteCount())
	if byteCount <= 0 {
		return nil
	}
	memory := newLateDialAttemptMemory(budget.dialShare(mode), byteCount, self.settings.dialRetryMemoryByteCount(mode))
	memory.backstop = self.settings.MemoryBackstop
	return memory
}

// The attempt memory of a dial that reserved byteCount, with the owner's
// backstop (PlatformTransportSettings.MemoryBackstop).
func (self *PlatformTransport) newDialAttemptMemory(budget *TransferMemoryBudget, byteCount ByteCount, retryByteCount ByteCount) *dialAttemptMemory {
	memory := newDialAttemptMemory(budget, byteCount, retryByteCount)
	memory.backstop = self.settings.MemoryBackstop
	return memory
}
