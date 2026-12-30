package connect

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"sync"
	"time"
)

type replacementH1PreparationKey struct{}
type replacementH1SocketKey struct{}

// A preparation owns a single TLS connection and never sends an HTTP
// request. The normal H1 attempt still owns the platform upgrade.
type replacementH1Preparation struct {
	strategy          *ClientStrategy
	dialer            *clientDialer
	address           string
	networkGeneration uint64
	dialerGeneration  uint64
	pathGeneration    uint64

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	stateLock   sync.Mutex
	transferred bool
	conn        net.Conn
	budget      *PlatformTransportBudget
	byteCount   ByteCount
	reservation *platformTransportBudgetReservation
	// the tls dial's memory in the owner's dial ledger
	// (transport_dial_memory.go), given back when the dial ends; nil without
	// a ledger
	releaseDialMemory func()
}

func (self *ClientStrategy) prepareReplacementH1(ctx context.Context, endpoint string, transportSettings *PlatformTransportSettings) *replacementH1Preparation {
	if ctx.Err() != nil || transportSettings == nil || transportSettings.StartDisabled {
		return nil
	}
	target, err := url.Parse(endpoint)
	if err != nil || target.Scheme != "wss" || target.User != nil || target.Opaque != "" || target.Fragment != "" {
		return nil
	}
	ip, err := netip.ParseAddr(target.Hostname())
	if err != nil || ip.Zone() != "" {
		return nil
	}
	port := target.Port()
	if port == "" {
		port = "443"
	}
	address := net.JoinHostPort(target.Hostname(), port)
	self.mutex.Lock()
	settings := self.settings
	// the one dialer prepared is direct, which always use extenders rules out
	if self.closed || self.AlwaysUseExtenders() || len(self.dialers) != 1 || len(self.extenderIpSecrets) != 0 ||
		!settings.EnableNormal || settings.EnableResilient || settings.ExtenderDirectory != nil ||
		settings.AltUrl != "" || settings.ConnectSettings.ProxySettings != nil ||
		len(settings.ExtenderConfigs) != 0 || len(settings.VlessConfigs) != 0 ||
		settings.HandshakeTimeout <= 0 {
		self.mutex.Unlock()
		return nil
	}
	var direct *clientDialer
	for dialer := range self.dialers {
		direct = dialer
	}
	if direct.description != "normal" || direct.dialContext != nil || direct.dialTlsContext == nil {
		self.mutex.Unlock()
		return nil
	}
	// the prepared socket is the transport's own (PlatformTransport.dialContext)
	dialCtx, cancel := context.WithTimeout(withTcpSocketBuffer(ctx, transportSettings.TcpSocketBuffer), settings.HandshakeTimeout)
	preparation := &replacementH1Preparation{
		strategy: self, dialer: direct, address: address,
		networkGeneration: self.findProvidersNetworkGeneration,
		dialerGeneration:  self.dialerGeneration,
		pathGeneration:    networkPathGeneration.Load(),
		ctx:               dialCtx, cancel: cancel, done: make(chan struct{}),
	}
	self.mutex.Unlock()
	preparation.budget = transportSettings.PlatformTransportBudget
	preparation.byteCount = transportSettings.H1MemoryReservationByteCount()
	if budget := preparation.budget; budget != nil {
		preparation.reservation = budget.registerWithPriority(platformTransportBudgetH1, preparation.byteCount, true, transportSettings.PlatformTransportBudgetPriority)
		if !preparation.reservation.tryAcquire(true) {
			preparation.reservation.Release()
			cancel()
			return nil
		}
	}
	// the preparation's tls dial is a dial's handshake: it holds a dial's
	// memory in the owner's dial ledger while it dials. A preparation the
	// ledger cannot hold now, or over the owner's memory backstop's line one
	// beside another dial (transport_dial_memory.go), is not made; the
	// replacement dials in its turn
	if dialBudget := transportSettings.DialMemoryBudget; dialBudget != nil {
		dialByteCount := min(transportSettings.dialMemoryByteCount(TransportModeH1), dialBudget.TotalByteCount())
		if 0 < dialByteCount {
			dialBudget = dialBudget.dialShare(TransportModeH1)
			tryReserve := dialBudget.tryReserveBehindTurn
			if transportSettings.MemoryBackstop.Over() {
				tryReserve = dialBudget.tryReserveAlone
			}
			if !tryReserve(dialByteCount) {
				preparation.reservation.Release()
				cancel()
				return nil
			}
			var releaseOnce sync.Once
			preparation.releaseDialMemory = func() {
				releaseOnce.Do(func() {
					dialBudget.Release(dialByteCount)
				})
			}
		}
	}
	stopNetworkChange := AddNetworkChangeListener(cancel)
	context.AfterFunc(dialCtx, func() {
		stopNetworkChange()
		preparation.release()
	})
	go preparation.run()
	return preparation
}

func (self *replacementH1Preparation) current() bool {
	strategy := self.strategy
	strategy.mutex.Lock()
	defer strategy.mutex.Unlock()
	return !strategy.closed &&
		strategy.findProvidersNetworkGeneration == self.networkGeneration &&
		strategy.dialerGeneration == self.dialerGeneration &&
		networkPathGeneration.Load() == self.pathGeneration
}

func (self *replacementH1Preparation) run() {
	var prepared bool
	defer func() {
		// the dial ended: a prepared connection is the carrier claim's
		if self.releaseDialMemory != nil {
			self.releaseDialMemory()
		}
		close(self.done)
		if !prepared {
			self.cancel()
		}
	}()
	connectTime, release := self.strategy.NextConnectTime()
	if time.Now().Before(connectTime) || self.ctx.Err() != nil || !self.current() {
		release()
		return
	}
	dial := self.dialer.WsDialer(self.strategy.settings).NetDialTLSContext
	ctx := context.WithValue(self.ctx, h1FramedTcpDialKey{}, self.address)
	conn, err := dial(ctx, "tcp", self.address)
	if err != nil {
		return
	}
	self.stateLock.Lock()
	if self.ctx.Err() == nil {
		self.conn, conn = conn, nil
		prepared = true
	}
	self.stateLock.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func (self *replacementH1Preparation) release() {
	<-self.done
	self.stateLock.Lock()
	conn, reservation := self.conn, self.reservation
	self.conn, self.reservation = nil, nil
	self.stateLock.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	reservation.Release()
}

func (self *replacementH1Preparation) take(ctx context.Context, dialer *clientDialer, address string) (net.Conn, *platformTransportBudgetReservation) {
	if self == nil || dialer != self.dialer || address != self.address {
		return nil, nil
	}
	select {
	case <-ctx.Done():
		return nil, nil
	case <-self.ctx.Done():
		return nil, nil
	case <-self.done:
	}
	if ctx.Err() != nil || self.ctx.Err() != nil || !self.current() {
		return nil, nil
	}
	self.stateLock.Lock()
	conn, reservation := self.conn, self.reservation
	if conn != nil {
		self.conn, self.reservation = nil, nil
	}
	self.stateLock.Unlock()
	if conn == nil {
		return nil, nil
	}
	self.cancel()
	return conn, reservation
}

// transfer moves the existing H1 reservation to the transport without
// waiting for TLS. The H1 runner can wait for the socket while the setup
// owner separately registers its provide secret.
func (self *replacementH1Preparation) transfer(ctx context.Context, strategy *ClientStrategy, settings *PlatformTransportSettings) (*replacementH1Preparation, *platformTransportBudgetReservation) {
	if self == nil {
		return nil, nil
	}
	if self.strategy != strategy || self.budget != settings.PlatformTransportBudget ||
		self.byteCount != settings.H1MemoryReservationByteCount() || settings.StartDisabled ||
		ctx.Err() != nil || !self.current() {
		self.cancel()
		return nil, nil
	}
	self.stateLock.Lock()
	if self.transferred || self.ctx.Err() != nil {
		self.stateLock.Unlock()
		self.cancel()
		return nil, nil
	}
	reservation := self.reservation
	self.reservation = nil
	self.transferred = true
	self.stateLock.Unlock()
	return self, reservation
}

func (self *replacementH1Preparation) cancelIfUnowned() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.transferred {
		self.cancel()
	}
}

func (self *replacementH1Preparation) closeAndWait() {
	self.cancel()
	self.release()
}

// The dial attempt owns the socket after transport adoption. Its cleanup
// closes the socket only when the normal framed upgrade did not take it.
type replacementH1Socket struct {
	preparation *replacementH1Preparation
	transport   *PlatformTransport
	kick        uint64
	conn        net.Conn
}

func (self *replacementH1Socket) take(ctx context.Context, address string) (net.Conn, error) {
	if ctx.Err() != nil || self.transport.heldNow() || self.transport.preparedH1Invalidated.Load() || self.transport.kicked(self.kick) ||
		!self.preparation.current() || address != self.preparation.address || self.conn == nil {
		return nil, net.ErrClosed
	}
	conn := self.conn
	self.conn = nil
	return conn, nil
}

func (self *replacementH1Socket) close() {
	if self.conn != nil {
		_ = self.conn.Close()
		self.conn = nil
	}
}
