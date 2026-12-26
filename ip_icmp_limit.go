package connect

// ip_icmp_limit.go -- the limit on what one source may ping (see ICMP.md).
//
// An echo costs its sender one small packet and needs no listener at its
// target, so the limit counts what tells a walk over an address range from a
// person's pings: the number of different targets. A source starts with
// TargetBurst of them and gains one every TargetInterval. A target it pinged
// before is free while it is remembered, so a monitor that repeats up to
// TargetMemoryCount hosts never runs out. Over more hosts than that in turn,
// each is forgotten by the time it comes round and counts as new again. All of
// a source's echoes together are held to a rate as well, which a flood reaches
// and a ping command does not.
//
// Only targets on the public internet count (isPublicUnicast). A private
// address answers only through the user's own device, and how the user looks
// at their own network is theirs to choose.
//
// The limit stands at both ends. A nat holds each source client to it
// (LocalUserNat), and the client holds itself to it before it chooses a
// provider (RemoteUserNatMultiClient). An echo over the limit is dropped, as a
// network may drop any echo.

import (
	"net"
	"net/netip"
	"sync"
	"time"
)

type IcmpEchoLimitSettings struct {
	// how many new targets a source may ping at once
	TargetBurst int
	// the time after which it may ping one more
	TargetInterval time.Duration
	// the targets remembered for each source, the ones pinged longest ago
	// forgotten first. A forgotten target counts as new.
	TargetMemoryCount int
	// how many echoes a source may send at once, to all targets
	EchoBurst int
	// the time after which it may send one more
	EchoInterval time.Duration
	// the sources remembered at once, the ones quiet longest forgotten first.
	// One forgotten early starts over.
	SourceMemoryCount int
}

// DefaultIcmpEchoLimitSettings allows 64 new targets at once and 20 more each
// minute, and 100 echoes at once and 50 more each second.
func DefaultIcmpEchoLimitSettings() *IcmpEchoLimitSettings {
	return defaultIcmpEchoLimitSettingsWithMemoryTarget(MemoryBudget())
}

// No ledger charges what the limit remembers, so both counts bound it: with
// every source at all its targets, about 200 KiB at the low-memory tier and
// 800 KiB at 64 MiB and above.
func defaultIcmpEchoLimitSettingsWithMemoryTarget(memoryTargetByteCount ByteCount) *IcmpEchoLimitSettings {
	return &IcmpEchoLimitSettings{
		TargetBurst:       64,
		TargetInterval:    3 * time.Second,
		TargetMemoryCount: 128,
		EchoBurst:         100,
		EchoInterval:      20 * time.Millisecond,
		SourceMemoryCount: memoryTargetLowTierCount(memoryTargetByteCount, 256, 64),
	}
}

// A burst at once, then one each interval. The zero value has its whole burst.
type icmpEchoAllowance struct {
	// what was taken is paid back at this time, on the limiter's clock
	paidTime time.Duration
}

func (self *icmpEchoAllowance) ready(now time.Duration, burst int, interval time.Duration) bool {
	return self.paidTime-now <= time.Duration(burst-1)*interval
}

// Takes count, which may be more than is left: the source then waits longer.
func (self *icmpEchoAllowance) take(now time.Duration, count int, interval time.Duration) {
	self.paidTime = max(self.paidTime, now) + time.Duration(count)*interval
}

type icmpEchoTarget struct {
	addr     [16]byte
	lastTime time.Duration
}

type icmpEchoSource struct {
	newTargets icmpEchoAllowance
	echoes     icmpEchoAllowance
	targets    []icmpEchoTarget
	lastTime   time.Duration
}

// icmpEchoLimiter holds each source to the settings. A nil limiter allows
// everything. Safe for concurrent use.
type icmpEchoLimiter struct {
	settings  *IcmpEchoLimitSettings
	startTime time.Time

	stateLock     sync.Mutex
	sources       map[Id]*icmpEchoSource
	nextSweepTime time.Duration
}

// Nil settings limit nothing.
func newIcmpEchoLimiter(settings *IcmpEchoLimitSettings) *icmpEchoLimiter {
	if settings == nil {
		return nil
	}
	return &icmpEchoLimiter{
		settings:  settings,
		startTime: time.Now(),
		sources:   map[Id]*icmpEchoSource{},
	}
}

// Whether sourceId may send echoCount echoes to destinationIp now. If so they
// count, and so does the target when it is new. A refusal counts nothing.
func (self *icmpEchoLimiter) allow(sourceId Id, destinationIp net.IP, echoCount int) bool {
	if self == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(destinationIp)
	if !ok || !isPublicUnicastAddr(addr) {
		return true
	}
	target := addr.As16()

	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	now := time.Since(self.startTime)
	source := self.sourceWithLock(sourceId, now)
	if !source.echoes.ready(now, self.settings.EchoBurst, self.settings.EchoInterval) {
		return false
	}
	targetIndex := -1
	for i := range source.targets {
		if source.targets[i].addr == target {
			targetIndex = i
			break
		}
	}
	if targetIndex < 0 {
		if !source.newTargets.ready(now, self.settings.TargetBurst, self.settings.TargetInterval) {
			return false
		}
		source.newTargets.take(now, 1, self.settings.TargetInterval)
		targetIndex = source.addTarget(target, self.settings.TargetMemoryCount)
	}
	source.targets[targetIndex].lastTime = now
	source.echoes.take(now, echoCount, self.settings.EchoInterval)
	return true
}

// Remembers a new target in place of the one pinged longest ago once
// memoryCount are held. Returns its index.
func (self *icmpEchoSource) addTarget(target [16]byte, memoryCount int) int {
	if len(self.targets) < memoryCount || len(self.targets) == 0 {
		self.targets = append(self.targets, icmpEchoTarget{addr: target})
		return len(self.targets) - 1
	}
	oldestIndex := 0
	for i := range self.targets {
		if self.targets[i].lastTime < self.targets[oldestIndex].lastTime {
			oldestIndex = i
		}
	}
	self.targets[oldestIndex] = icmpEchoTarget{addr: target}
	return oldestIndex
}

// The source's state, made on its first echo. Must be called with stateLock.
func (self *icmpEchoLimiter) sourceWithLock(sourceId Id, now time.Duration) *icmpEchoSource {
	// a source quiet for this long has its whole burst back
	refillTimeout := time.Duration(self.settings.TargetBurst) * self.settings.TargetInterval
	if self.nextSweepTime <= now {
		self.nextSweepTime = now + refillTimeout
		for id, source := range self.sources {
			if source.lastTime+refillTimeout <= now {
				delete(self.sources, id)
			}
		}
	}
	source, ok := self.sources[sourceId]
	if !ok {
		if self.settings.SourceMemoryCount <= len(self.sources) {
			self.removeOldestSourceWithLock()
		}
		source = &icmpEchoSource{}
		self.sources[sourceId] = source
	}
	source.lastTime = now
	return source
}

// Must be called with stateLock.
func (self *icmpEchoLimiter) removeOldestSourceWithLock() {
	var oldestId Id
	var oldest *icmpEchoSource
	for id, source := range self.sources {
		if oldest == nil || source.lastTime < oldest.lastTime {
			oldestId = id
			oldest = source
		}
	}
	if oldest != nil {
		delete(self.sources, oldestId)
	}
}
