package connect

// The multi client's internal local user nat: the local route, for what a
// route-local rule matches, for a safety drop the local security bypass sends
// out locally, and for SMTP. Its profile comes from the client's owner
// (MultiClientSettings.LocalUserNatSettings) or, without one, from
// DefaultLocalUserNatSettings. An owner's ledger (LocalUserNatSettings.MemoryBudget)
// is charged the nat's fixed claim, each of its flows and each queued packet,
// and refuses them when full: a refused packet or flow drops and never moves
// to a provider.

import (
	"context"
	"sync"
	"sync/atomic"
)

// Resolves the local nat's settings for a client. The owner's settings are
// copied, never written. Every profile gets the client's own rules: no
// per-source cap, since every local flow is this client's and a per-source cap
// would only lower the global one; the client's log when the settings have
// none; the client's local dial seam when set; a tcp window that fits the
// flow's queue, since the client's apps are on this host; and no egress when
// the client has no local route.
func multiClientLocalUserNatSettings(settings *MultiClientSettings, log Logger) *LocalUserNatSettings {
	localUserNatSettings := DefaultLocalUserNatSettings()
	if owner := settings.LocalUserNatSettings; owner != nil {
		copied := *owner
		// connect's buffers where the owner leaves one unset
		udpBufferSettings, tcpBufferSettings := *localUserNatSettings.UdpBufferSettings, *localUserNatSettings.TcpBufferSettings
		if owner.UdpBufferSettings != nil {
			udpBufferSettings = *owner.UdpBufferSettings
		}
		if owner.TcpBufferSettings != nil {
			tcpBufferSettings = *owner.TcpBufferSettings
		}
		copied.UdpBufferSettings, copied.TcpBufferSettings = &udpBufferSettings, &tcpBufferSettings
		localUserNatSettings = &copied
	}
	localUserNatSettings.UdpBufferSettings.UserLimit = 0
	localUserNatSettings.TcpBufferSettings.UserLimit = 0
	localUserNatSettings.TcpBufferSettings.WindowFitsQueue = true
	if localUserNatSettings.Log == nil {
		localUserNatSettings.Log = log
	}
	if settings.LocalDialContextSettings != nil {
		localUserNatSettings.UdpBufferSettings.DialContextSettings = settings.LocalDialContextSettings
		localUserNatSettings.TcpBufferSettings.DialContextSettings = settings.LocalDialContextSettings
	}
	// a client with no local route has a local nat with no egress, so no
	// path that reaches the nat sends from this host
	localUserNatSettings.NoEgress = localUserNatSettings.NoEgress || settings.NeverRouteLocally
	return localUserNatSettings
}

// The local user nat, or nil while its ledger refuses it. Safe for concurrent
// use.
func (self *RemoteUserNatMultiClient) localNat() *LocalUserNat {
	if self.localUserNat != nil {
		return self.localUserNat
	}
	return self.localUserNatAdmission.admit()
}

// The local nat for a local send of packetCount packets, or nil while its
// ledger refuses it, counting those packets as the local route's drops.
func (self *RemoteUserNatMultiClient) localNatForSend(packetCount int) *LocalUserNat {
	localUserNat := self.localNat()
	if localUserNat == nil {
		self.localNatUnadmittedDropPacketCount.Add(uint64(packetCount))
	}
	return localUserNat
}

// The multi client's local nat, the local route (LocalNatStats).
type MultiClientLocalNatStats struct {
	// false while the ledger refuses the nat, which it may do at construction
	// until a later local send admits it
	Admitted bool
	// packets the local route dropped while the nat was not admitted
	UnadmittedDropPacketCount uint64
	// the nat's flows, peaks, refusals and evictions, zero while it is not
	// admitted, and its ledger's use, which is read even then
	LocalUserNatFlowStats
}

// The local route's nat: whether it is admitted, its drops while it was not,
// its flows and its ledger's use. Never admits the nat. Safe for concurrent
// use.
func (self *RemoteUserNatMultiClient) LocalNatStats() MultiClientLocalNatStats {
	stats := MultiClientLocalNatStats{
		UnadmittedDropPacketCount: self.localNatUnadmittedDropPacketCount.Load(),
	}
	localUserNat := self.localUserNat
	if localUserNat == nil && self.localUserNatAdmission != nil {
		localUserNat = self.localUserNatAdmission.nat.Load()
	}
	if localUserNat != nil {
		stats.Admitted = true
		stats.LocalUserNatFlowStats = localUserNat.FlowStats()
	} else if self.localUserNatAdmission != nil {
		if budget := self.localUserNatAdmission.settings.MemoryBudget; budget != nil {
			stats.LedgerUsedByteCount = budget.UsedByteCount()
			stats.LedgerTotalByteCount = budget.TotalByteCount()
		}
	}
	return stats
}

// The local nat of a client whose ledger refused it at construction. A local
// send admits it once the ledger has released capacity since the last refusal,
// so a client built while its ledger was full gets its local route when the
// ledger has room, and a refused send costs a lock and a channel check. A
// refused attempt creates nothing (TryNewLocalUserNat). Safe for concurrent
// use.
type multiClientLocalNatAdmission struct {
	ctx           context.Context
	settings      *LocalUserNatSettings
	receivePacket ReceivePacketFunction
	log           Logger

	// the admitted nat, read unlocked on the send paths
	nat atomic.Pointer[LocalUserNat]

	// orders admission and close, so a nat is never admitted after close. Held
	// across the admission, which calls only the ledger and the new nat.
	admissionLock sync.Mutex
	closed        bool
	// closed when the ledger may have room again; taken before each attempt
	capacity <-chan struct{}
	unsub    func()
}

// capacity is the ledger's notify taken before the refused attempt.
func newMultiClientLocalNatAdmission(
	ctx context.Context,
	settings *LocalUserNatSettings,
	capacity <-chan struct{},
	receivePacket ReceivePacketFunction,
	log Logger,
) *multiClientLocalNatAdmission {
	return &multiClientLocalNatAdmission{
		ctx:           ctx,
		settings:      settings,
		receivePacket: receivePacket,
		log:           log,
		capacity:      capacity,
	}
}

// The admitted nat, or an attempt to admit it when the ledger has released
// capacity since the last refusal. nil while refused, after close, and on a
// nil receiver.
func (self *multiClientLocalNatAdmission) admit() *LocalUserNat {
	if self == nil {
		return nil
	}
	if nat := self.nat.Load(); nat != nil {
		return nat
	}
	self.admissionLock.Lock()
	defer self.admissionLock.Unlock()
	if nat := self.nat.Load(); nat != nil || self.closed {
		return nat
	}
	select {
	case <-self.capacity:
	default:
		return nil
	}
	self.capacity = self.settings.MemoryBudget.CapacityNotify()
	nat, err := TryNewLocalUserNat(self.ctx, "multi local", self.settings)
	if err != nil {
		return nil
	}
	self.unsub = nat.AddReceivePacketCallback(self.receivePacket)
	self.nat.Store(nat)
	self.log.Infof("[multi]local nat admitted by its ledger; the local route is up\n")
	return nat
}

// Closes the admitted nat, if any, and admits none after. Safe on a nil
// receiver.
func (self *multiClientLocalNatAdmission) close() {
	if self == nil {
		return
	}
	nat, unsub := func() (*LocalUserNat, func()) {
		self.admissionLock.Lock()
		defer self.admissionLock.Unlock()
		self.closed = true
		return self.nat.Load(), self.unsub
	}()
	if nat != nil {
		nat.Close()
		unsub()
	}
}
