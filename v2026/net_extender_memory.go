package connect

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
)

// Extender carriers may run below either H1 or H3. Carry the actual owner's
// policy through the dial context, including strategy races, instead of
// creating another budget that cannot see the already-admitted inner graph.
type extenderTransportSettingsContextKey struct{}

var errExtenderMemoryBudget = errors.New("extender carrier memory budget is full")

// Whether an extender dial failed because this host's memory budget refused
// the carrier's claim. That is a local
// condition, which says nothing about the extender being dialed: a caller
// that holds or demotes an extender for a failed dial leaves it alone (E1,
// A11).
func IsExtenderMemoryBudgetError(err error) bool {
	return errors.Is(err, errExtenderMemoryBudget)
}

// A TCP extender adds one TLS/socket graph beneath the destination's existing
// TLS carrier. Charge another H1-sized claim to that owner as well; the inner
// H1 claim alone describes only the direct path.
func acquireExtenderTcpMemory(ctx context.Context) (*platformTransportBudgetReservation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	settings, owned := ctx.Value(extenderTransportSettingsContextKey{}).(*PlatformTransportSettings)
	if !owned || settings == nil {
		if MemoryBudget() <= 0 {
			return nil, nil
		}
		settings = DefaultPlatformTransportSettings()
		owned = false
	}
	transport := &PlatformTransport{settings: settings}
	budget := settings.PlatformTransportBudget
	if budget == nil {
		budget = DefaultPlatformTransportBudget()
	}
	if nested, _ := ctx.Value(platformTransportNestedBudgetContextKey{}).(*PlatformTransportBudget); nested != nil {
		budget = nested
	}
	byteCount := transport.h1BaseBudgetByteCount()
	if !owned {
		// A standalone HTTPS API call also owns the inner TLS graph. Device
		// callers already acquired that graph against their child budget.
		byteCount += transport.h1BaseBudgetByteCount()
	}
	return (extenderQuicMemoryPolicy{budget: budget, byteCount: byteCount, usesSlot: !owned}).acquire(ctx)
}

type extenderBudgetConn struct {
	net.Conn
	reservation *platformTransportBudgetReservation
	closeOnce   sync.Once
	closeErr    error
}

type extenderBudgetPacketConn struct {
	net.PacketConn
	reservation *platformTransportBudgetReservation
	closeOnce   sync.Once
	closeErr    error
}

func (self *extenderBudgetPacketConn) Close() error {
	self.closeOnce.Do(func() {
		self.closeErr = self.PacketConn.Close()
		self.reservation.Release()
	})
	return self.closeErr
}

func (self *extenderBudgetPacketConn) SetReadBuffer(n int) error {
	if conn, ok := self.PacketConn.(interface{ SetReadBuffer(int) error }); ok {
		return conn.SetReadBuffer(n)
	}
	return nil
}

func (self *extenderBudgetPacketConn) SetWriteBuffer(n int) error {
	if conn, ok := self.PacketConn.(interface{ SetWriteBuffer(int) error }); ok {
		return conn.SetWriteBuffer(n)
	}
	return nil
}

func (self *extenderBudgetConn) Close() error {
	self.closeOnce.Do(func() {
		self.closeErr = self.Conn.Close()
		self.reservation.Release()
	})
	return self.closeErr
}

type extenderQuicMemoryPolicy struct {
	// where the carrier's claim is made: the caller's budget, or the nested
	// budget of an h3 transport, whose own claim covers the carrier
	budget *PlatformTransportBudget
	// the caller's budget, which a closed carrier is charged to (closing); nil
	// is budget
	ownerBudget          *PlatformTransportBudget
	byteCount            ByteCount
	usesSlot             bool
	readBufferByteCount  ByteCount
	writeBufferByteCount ByteCount
	quicConfig           *quic.Config
	unbudgeted           bool
}

// The handshake bound of one QUIC dial of an extender's carrier.
func (self *ConnectSettings) extenderQuicHandshakeTimeout() time.Duration {
	return self.ConnectTimeout + self.TlsTimeout + self.HandshakeTimeout
}

func newExtenderQuicMemoryPolicy(ctx context.Context, connectSettings *ConnectSettings) extenderQuicMemoryPolicy {
	settings, owned := ctx.Value(extenderTransportSettingsContextKey{}).(*PlatformTransportSettings)
	if !owned || settings == nil {
		settings = DefaultPlatformTransportSettings()
		owned = false
	}
	transport := &PlatformTransport{settings: settings}
	config := newPlatformQuicConfig(settings, 1)
	config.HandshakeIdleTimeout = connectSettings.extenderQuicHandshakeTimeout()
	// QUIC notices a dead extender MaxIdleTimeout after the first
	// ack-eliciting packet that follows the extender's last packet. A QUIC
	// PING one ping timeout after that last packet bounds the wait at one ping
	// timeout and the idle timeout, 25 s by default. A platform transport's
	// own ping over this carrier does not bound it as tightly: it is due at
	// the first wakeup instant a ping timeout after the transport's last
	// write, up to two ping timeouts after it. So every carrier keeps this
	// keepalive, owned or standalone, whatever the platform config's.
	config.KeepAlivePeriod = settings.PingTimeout
	// the offer is the dial's, not the platform transport's that sized the
	// windows: an extender carrier crosses the filter in the clear (A13)
	config.Versions = connectSettings.QuicVersionPolicy.Versions()
	// The outer carrier keeps quic-go's own queue lengths, which its
	// control and send envelopes below charge, whatever the inner carrier's.
	config.MaxUnprocessedPackets = 0
	config.MaxDatagramSendQueueLen = 0
	config.MaxDatagramReceiveQueueLen = 0
	// The outer carrier is one HTTP/3 request stream, never a QUIC DATAGRAM
	// lane. Keep its flow-control limits explicit even when the inner lane is H1.
	config.EnableDatagrams = false
	// An extender is one ordered request stream, not a second platform
	// transport. Copying the inner carrier's M/8 window consumes the entire
	// M/4 aggregate twice before socket/translation costs. Bound this outer
	// graph independently, for every target (including an unscaled server).
	config.InitialStreamReceiveWindow = min(config.InitialStreamReceiveWindow, uint64(kib(128)))
	config.MaxStreamReceiveWindow = min(config.MaxStreamReceiveWindow, uint64(kib(256)))
	config.InitialConnectionReceiveWindow = min(config.InitialConnectionReceiveWindow, uint64(kib(256)))
	config.MaxConnectionReceiveWindow = min(config.MaxConnectionReceiveWindow, uint64(kib(512)))
	budget := settings.PlatformTransportBudget
	if budget == nil {
		budget = DefaultPlatformTransportBudget()
	}
	ownerBudget := budget
	if nested, _ := ctx.Value(platformTransportNestedBudgetContextKey{}).(*PlatformTransportBudget); nested != nil {
		budget = nested
	}
	readBufferByteCount := min(transport.h3SocketReadBufferByteCount(), kib(64))
	writeBufferByteCount := min(transport.h3SocketWriteBufferByteCount(), kib(64))
	// Flow-control capacity, an explicit QUIC/TLS packet/stream bookkeeping
	// envelope, and both raw socket capacities are additive—not interchangeable.
	byteCount := ByteCount(config.MaxConnectionReceiveWindow) + kib(512) + extenderQuicSendMemoryByteCount +
		readBufferByteCount + writeBufferByteCount
	if !owned {
		byteCount += transport.h1BaseBudgetByteCount()
	}
	return extenderQuicMemoryPolicy{
		budget:      budget,
		ownerBudget: ownerBudget,
		byteCount:   byteCount,
		// A platform caller already counts its physical carrier slot. A
		// standalone API/feed/probe dial must also acquire its own slot.
		usesSlot:             !owned,
		readBufferByteCount:  readBufferByteCount,
		writeBufferByteCount: writeBufferByteCount,
		quicConfig:           config,
		// Untagged API/feed/probe dials have independent lifecycle owners;
		// MemoryBudget sizes those owners but is not a shared admission root.
		// Explicit caller/nested ownership above remains authoritative. Keep
		// the historical unbudgeted behavior only for an unscaled, unowned dial.
		unbudgeted: !owned && MemoryBudget() <= 0,
	}
}

// DNS wrapping adds its own retained combine budget and fixed packet queues.
// Size it from the same owner's socket policy, then include those bytes in the
// outer claim before admission. These endpoints carry QUIC packets (currently
// <=1452 bytes), so no 64-KiB reconstructed payload may hide behind a queue slot.
func (self *extenderQuicMemoryPolicy) packetTranslationSettings() *PacketTranslationSettings {
	settings, byteCount := boundedQuicPacketTranslationSettings()
	self.byteCount += byteCount
	return settings
}

func boundedQuicPacketTranslationSettings() (*PacketTranslationSettings, ByteCount) {
	settings := DefaultPacketTranslationSettings()
	settings.SequenceBufferSize = min(settings.SequenceBufferSize, 4)
	settings.DnsMaxCombinedPacketByteCount = extenderDatagramMaxSize
	settings.DnsMaxCombineBytesPerAddress = kib(64)
	settings.DnsMaxCombineBytes = kib(64)
	// Four payload queues (in/out/forward/readPipeline), with one producer-held
	// packet each. A 4-KiB charge includes packet roots, wrappers and slice/map
	// overhead; the combine budget separately charges retained fragment roots.
	queueByteCount := ByteCount(4*(settings.SequenceBufferSize+1)) * kib(4)
	return settings, settings.DnsMaxCombineBytes + queueByteCount
}

func (self extenderQuicMemoryPolicy) acquire(ctx context.Context) (*platformTransportBudgetReservation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if self.unbudgeted {
		return nil, nil
	}
	// an h1 transport's dial has its carrier's room, or learns of the refusal
	// (transport_h1_carrier_claim.go)
	dial := h1ExtenderDialFrom(ctx)
	reservation := self.budget.registerExtenderCarrier(self.byteCount, self.usesSlot, dial.h1Claim())
	if !reservation.tryAcquireAfterClosing(ctx) {
		reservation.Release()
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(errExtenderMemoryBudget, err)
		}
		dial.noteRefused(self.byteCount)
		return nil, errExtenderMemoryBudget
	}
	return reservation, nil
}

// closing marks the claim of a carrier that has been closed and lives on to
// deliver what was written before (setClosing), and returns the claim the
// carrier holds from then on.
//
// An h3 transport's own claim covers the carrier under it only until the
// transport ends, which does not wait for the carrier. So a nested carrier gets
// a claim of its own on the caller's budget, and leaves the nested one to the
// transport's next dial. With no room for it, charged is false and finish has
// been called: the caller must release the carrier before it returns, while the
// transport's claim still covers it.
func (self extenderQuicMemoryPolicy) closing(
	reservation *platformTransportBudgetReservation,
	finish context.CancelFunc,
) (claim *platformTransportBudgetReservation, charged bool) {
	if reservation == nil {
		return nil, true
	}
	if self.ownerBudget == nil || self.ownerBudget == self.budget {
		reservation.setClosing(finish)
		return reservation, true
	}
	claim = self.ownerBudget.register(platformTransportBudgetExtender, self.byteCount, false)
	// before the admission, so that no other claim is refused beside it
	claim.setClosing(finish)
	if !claim.TryAcquire() {
		claim.Release()
		finish()
		return reservation, false
	}
	reservation.Release()
	return claim, true
}

// Acquires the claim once the budget admits it, within the timeout, for a dial
// that nothing else of its request can stand in for. Fails with the budget's
// refusal, and the context's cause when that ended the wait. A non-positive
// timeout is acquire.
func (self extenderQuicMemoryPolicy) acquireWithin(ctx context.Context, timeout time.Duration) (*platformTransportBudgetReservation, error) {
	if self.unbudgeted || timeout <= 0 {
		return self.acquire(ctx)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, timeout)
	defer waitCancel()
	// one registration for the whole wait, since a registration wakes every
	// waiter of the budget
	reservation := self.budget.register(platformTransportBudgetExtender, self.byteCount, self.usesSlot)
	for {
		// before the admission, so that capacity freed after it wakes this
		capacity := self.budget.CapacityNotify()
		if waitCtx.Err() == nil && reservation.TryAcquire() {
			return reservation, nil
		}
		select {
		case <-waitCtx.Done():
			reservation.Release()
			if err := ctx.Err(); err != nil {
				return nil, errors.Join(errExtenderMemoryBudget, err)
			}
			return nil, errExtenderMemoryBudget
		case <-capacity:
		}
	}
}

// HTTP/3 prepares its own config for alt API dials. Preserve its protocol and
// timeout options, but never allow zero-valued dependency defaults or a larger
// caller window to exceed the working set the dial actually reserved.
func (self extenderQuicMemoryPolicy) boundReceiveConfig(config *quic.Config) {
	capWindow := func(value, limit uint64) uint64 {
		if value == 0 {
			return limit
		}
		return min(value, limit)
	}
	config.InitialStreamReceiveWindow = capWindow(config.InitialStreamReceiveWindow, self.quicConfig.InitialStreamReceiveWindow)
	config.MaxStreamReceiveWindow = capWindow(config.MaxStreamReceiveWindow, self.quicConfig.MaxStreamReceiveWindow)
	config.InitialConnectionReceiveWindow = capWindow(config.InitialConnectionReceiveWindow, self.quicConfig.InitialConnectionReceiveWindow)
	config.MaxConnectionReceiveWindow = capWindow(config.MaxConnectionReceiveWindow, self.quicConfig.MaxConnectionReceiveWindow)
	if config.MaxIncomingStreams == 0 || self.quicConfig.MaxIncomingStreams < config.MaxIncomingStreams {
		config.MaxIncomingStreams = self.quicConfig.MaxIncomingStreams
	}
	if config.MaxIncomingUniStreams == 0 || self.quicConfig.MaxIncomingUniStreams < config.MaxIncomingUniStreams {
		config.MaxIncomingUniStreams = self.quicConfig.MaxIncomingUniStreams
	}
}
