package connect

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// transport_dns_tld.go -- which tld a dns carrier encodes its queries under.
//
// The dns carriers are the platform's h3dns and h3dnspump, the api's alt
// whodis dialer and an extender's dns carrier. Each has its tlds in order: the
// one this build prefers, then the legacy tld, which every listener and every
// extender decodes. Two things leave the preferred one without an answer where
// the legacy tld gets one: a network that drops the queries that name it, and a
// listener from before it, such as an operator's that was not updated. Neither
// answers with a refusal, so a dial that hears nothing is all there is to see.
//
// So a client strategy remembers which tlds went unanswered on the current
// network. A dial takes the first tld that did not. One that went unanswered
// waits behind the others for ClientStrategySettings.DnsTldUnansweredTimeout,
// and when each of them went unanswered the dial takes the one whose turn was
// longest ago, so no tld is given up. An answer ends a tld's wait at once, and
// a network change ends every wait.
//
// A connection is unanswered when it sent and heard nothing for
// DnsTldSilenceTimeout before it closed. One that closed sooner, such as the
// loser of a race, says nothing, and neither does one beside which another
// connection under the same tld was answered.

// The dns packets' way to who decodes them, each remembered apart: what one
// drops, another may pass.
type dnsTldPath int

const (
	// from this network to the operator's listeners
	dnsTldPathListener dnsTldPath = iota
	// inside an extender's carrier, and from the extender to the listeners
	dnsTldPathRelayedListener
	// from this network to an extender's own dns carrier
	dnsTldPathExtender
)

// The tlds a client's dns carriers encode with, in order (dnsTldOrder):
// DefaultDnsTld, then the legacy tld.
func DefaultDnsTlds() [][]byte {
	return dnsTldsWithLegacy(DefaultDnsTld)
}

// The tld, then the legacy tld unless it is that.
func dnsTldsWithLegacy(tld string) [][]byte {
	tlds := [][]byte{[]byte(tld)}
	if tld != LegacyDnsTld {
		tlds = append(tlds, []byte(LegacyDnsTld))
	}
	return tlds
}

// What a client strategy remembers of its tlds on the current network. A nil
// order remembers nothing, and gives each dial its first tld. Safe for
// concurrent use.
type dnsTldOrder struct {
	// ClientStrategySettings.DnsTldSilenceTimeout and DnsTldUnansweredTimeout
	silenceTimeout    time.Duration
	unansweredTimeout time.Duration

	stateLock sync.Mutex
	// moves with each network change, so a connection of an earlier network
	// says nothing of this one
	networkGeneration uint64
	states            map[dnsTldKey]*dnsTldState
}

type dnsTldKey struct {
	path dnsTldPath
	tld  string
}

type dnsTldState struct {
	// the last answer, zero for none
	answerTime time.Time
	// since when the tld waits behind the others, zero for not
	unansweredTime time.Time
}

func newDnsTldOrder(settings *ClientStrategySettings) *dnsTldOrder {
	return &dnsTldOrder{
		silenceTimeout:    settings.DnsTldSilenceTimeout,
		unansweredTimeout: settings.DnsTldUnansweredTimeout,
		states:            map[dnsTldKey]*dnsTldState{},
	}
}

// The tld of one dial, and where its connections report what they heard.
type dnsTldDial struct {
	// nil for a dial with one tld, or outside a strategy: it reports nothing
	order             *dnsTldOrder
	key               dnsTldKey
	networkGeneration uint64
	tld               []byte
}

// Takes the tld of one dial from `tlds`, which are in order of preference;
// none are DefaultDnsTlds.
func (self *dnsTldOrder) next(path dnsTldPath, tlds [][]byte) *dnsTldDial {
	if len(tlds) == 0 {
		tlds = DefaultDnsTlds()
	}
	if self == nil || len(tlds) == 1 {
		return &dnsTldDial{tld: slices.Clone(tlds[0])}
	}
	now := time.Now()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	dial := func(tld []byte) *dnsTldDial {
		return &dnsTldDial{
			order:             self,
			key:               dnsTldKey{path: path, tld: string(tld)},
			networkGeneration: self.networkGeneration,
			tld:               slices.Clone(tld),
		}
	}
	var longestTld []byte
	var longestTime time.Time
	for _, tld := range tlds {
		state := self.states[dnsTldKey{path: path, tld: string(tld)}]
		if state == nil || state.unansweredTime.IsZero() || self.unansweredTimeout <= now.Sub(state.unansweredTime) {
			return dial(tld)
		}
		if longestTld == nil || state.unansweredTime.Before(longestTime) {
			longestTld = tld
			longestTime = state.unansweredTime
		}
	}
	return dial(longestTld)
}

// The tlds start over: what went unanswered was the old network's.
func (self *dnsTldOrder) networkChanged() {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.networkGeneration += 1
	clear(self.states)
}

// The state of the dial's tld on the network it was dialed on, nil once the
// network changed. Called with the order's lock.
func (self *dnsTldDial) stateWithLock() *dnsTldState {
	if self.networkGeneration != self.order.networkGeneration {
		return nil
	}
	state := self.order.states[self.key]
	if state == nil {
		state = &dnsTldState{}
		self.order.states[self.key] = state
	}
	return state
}

// A connection of the dial heard its peer.
func (self *dnsTldDial) answered() {
	if self.order == nil {
		return
	}
	self.order.stateLock.Lock()
	defer self.order.stateLock.Unlock()
	if state := self.stateWithLock(); state != nil {
		state.answerTime = time.Now()
		state.unansweredTime = time.Time{}
	}
}

// Nothing answered the dial's tld since startTime, unless another connection
// under it was answered since then.
func (self *dnsTldDial) unanswered(startTime time.Time) {
	if self.order == nil {
		return
	}
	self.order.stateLock.Lock()
	defer self.order.stateLock.Unlock()
	if state := self.stateWithLock(); state != nil && state.answerTime.Before(startTime) {
		state.unansweredTime = time.Now()
	}
}

// The wrapper of one dial's sockets, which reports to the order what each
// connection hears.
func (self *dnsTldDial) wrap(wrap h3PacketConnWrapper) h3PacketConnWrapper {
	return func(ctx context.Context, packetConn net.PacketConn) (net.PacketConn, error) {
		wrapped, err := wrap(ctx, packetConn)
		if err != nil {
			return nil, err
		}
		return self.packetConn(wrapped), nil
	}
}

// The translated socket of one connection of the dial, which reports to the
// order what it hears, or packetConn itself when there is nothing to report.
func (self *dnsTldDial) packetConn(packetConn net.PacketConn) net.PacketConn {
	if self.order == nil {
		return packetConn
	}
	return &dnsTldConn{PacketConn: packetConn, dial: self, startTime: time.Now()}
}

// Reports to a dial's order whether its peer answered: the first packet QUIC
// reads, and a close with none. The buffer setters pass through, so QUIC sizes
// the socket under the translation as it does unwrapped.
type dnsTldConn struct {
	net.PacketConn
	dial      *dnsTldDial
	startTime time.Time
	sent      atomic.Bool
	heard     atomic.Bool
	closeOnce sync.Once
}

func (self *dnsTldConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, addr, err := self.PacketConn.ReadFrom(b)
	if err == nil && !self.heard.Load() && self.heard.CompareAndSwap(false, true) {
		self.dial.answered()
	}
	return n, addr, err
}

func (self *dnsTldConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	n, err := self.PacketConn.WriteTo(b, addr)
	if err == nil && !self.sent.Load() {
		self.sent.Store(true)
	}
	return n, err
}

func (self *dnsTldConn) Close() error {
	err := self.PacketConn.Close()
	self.closeOnce.Do(func() {
		if self.sent.Load() && !self.heard.Load() && self.dial.order.silenceTimeout <= time.Since(self.startTime) {
			self.dial.unanswered(self.startTime)
		}
	})
	return err
}

func (self *dnsTldConn) SetReadBuffer(byteCount int) error {
	conn, ok := self.PacketConn.(interface{ SetReadBuffer(int) error })
	if !ok {
		return errors.New("the packet conn has no receive buffer to size")
	}
	return conn.SetReadBuffer(byteCount)
}

func (self *dnsTldConn) SetWriteBuffer(byteCount int) error {
	conn, ok := self.PacketConn.(interface{ SetWriteBuffer(int) error })
	if !ok {
		return errors.New("the packet conn has no send buffer to size")
	}
	return conn.SetWriteBuffer(byteCount)
}

// The order the strategy's dns carriers take their tlds from.
func (self *ClientStrategy) dnsTlds() *dnsTldOrder {
	if self == nil || self.settings == nil {
		return nil
	}
	return self.settings.ConnectSettings.dnsTldOrder
}

// The pump host that goes with a tld. The two well-known names of the pump
// host go with the two well-known tlds, so a network that keeps one name from
// answering is asked for the other with the other tld. A host of the
// embedder's own goes with every tld.
func dnsPumpHostForTld(host string, tld []byte) string {
	if host == DefaultDnsPumpHost && string(tld) == LegacyDnsTld {
		return LegacyDnsPumpHost
	}
	return host
}
