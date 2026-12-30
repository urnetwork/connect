//go:build !js

package connect

// Two peers without a direct path negotiate each setup over the platform route
// and lose it as the ready header stays out. They began the next one at once,
// four a minute for as long as the stream was open.

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// An association that never comes about: nothing is read or written until the
// deadline passes.
type noPathWebRtcConn struct {
	closeOnce sync.Once
	closed    chan struct{}
	deadline  chan struct{}
}

func newNoPathWebRtcConn(timeout time.Duration) *noPathWebRtcConn {
	conn := &noPathWebRtcConn{closed: make(chan struct{}), deadline: make(chan struct{})}
	timer := time.AfterFunc(timeout, func() { close(conn.deadline) })
	go func() {
		<-conn.closed
		timer.Stop()
	}()
	return conn
}

func (self *noPathWebRtcConn) wait() (int, error) {
	select {
	case <-self.closed:
		return 0, io.ErrClosedPipe
	case <-self.deadline:
		return 0, os.ErrDeadlineExceeded
	}
}

func (self *noPathWebRtcConn) Read([]byte) (int, error)  { return self.wait() }
func (self *noPathWebRtcConn) Write([]byte) (int, error) { return self.wait() }
func (self *noPathWebRtcConn) Close() error {
	self.closeOnce.Do(func() { close(self.closed) })
	return nil
}
func (self *noPathWebRtcConn) LocalAddr() net.Addr                    { return lifecycleTestAddr("local") }
func (self *noPathWebRtcConn) RemoteAddr() net.Addr                   { return lifecycleTestAddr("remote") }
func (self *noPathWebRtcConn) SetDeadline(time.Time) error            { return nil }
func (self *noPathWebRtcConn) SetReadDeadline(time.Time) error        { return nil }
func (self *noPathWebRtcConn) SetWriteDeadline(time.Time) error       { return nil }
func (self *noPathWebRtcConn) Connected() bool                        { return false }
func (self *noPathWebRtcConn) AddConnectedCallback(func(bool)) func() { return func() {} }
func (self *noPathWebRtcConn) ImmediateReconnect() <-chan struct{}    { return nil }

// One side of a pair whose setups all fail, and when each began.
type noPathTransport struct {
	manager   *WebRtcManager
	peerId    Id
	streamId  Id
	stateLock sync.Mutex
	setups    []time.Time
}

func (self *noPathTransport) setupTimes() []time.Time {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]time.Time{}, self.setups...)
}

// The peer's signals as they arrive over the platform route.
func (self *noPathTransport) receive(t *testing.T, kind protocol.SignalType) {
	t.Helper()
	err := self.manager.ReceiveExchangeSignals(SourceId(self.peerId), TransferKey{}, &protocol.ExchangeSignals{
		StreamId: self.streamId.Bytes(),
		Signals:  []*protocol.ExchangeSignal{{SignalType: kind}},
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Runs test on a transport of a peer it never reaches, on the bubble's clock.
func withNoPathTransport(t *testing.T, peerType PeerType, test func(t *testing.T, transport *noPathTransport)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), closeWaitClientSettings())
		settings := DefaultP2pTransportSettings()
		side := &noPathTransport{manager: lifecycleTestManager(ctx, t), peerId: NewId(), streamId: NewId()}
		side.manager.newP2pConnForTest = func(context.Context, TransferPath, bool) (WebRtcConn, error) {
			side.stateLock.Lock()
			defer side.stateLock.Unlock()
			side.setups = append(side.setups, time.Now())
			return newNoPathWebRtcConn(settings.ConnectTimeout), nil
		}
		transport := NewP2pTransport(
			ctx,
			client,
			side.manager,
			NewRouteManager(ctx, "no-path-send"),
			NewRouteManager(ctx, "no-path-receive"),
			side.peerId,
			side.streamId,
			peerType,
			settings,
		)
		test(t, side)
		cancel()
		joinCtx, joinCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer joinCancel()
		if err := transport.CloseAndWait(joinCtx); err != nil {
			t.Error(err)
		}
		if err := side.manager.closeAndWait(joinCtx); err != nil {
			t.Error(err)
		}
		if err := client.CloseAndWait(joinCtx); err != nil {
			t.Error(err)
		}
	})
}

// The pause doubles from ReconnectTimeout to ReconnectMaxTimeout, each drawn
// from its upper half.
func TestP2pSetupPauseDoublesToItsMost(t *testing.T) {
	settings := DefaultP2pTransportSettings()
	for failureCount, want := range map[int]time.Duration{
		1:    5 * time.Second,
		2:    10 * time.Second,
		3:    20 * time.Second,
		7:    320 * time.Second,
		8:    10 * time.Minute,
		9:    10 * time.Minute,
		1000: 10 * time.Minute,
	} {
		for range 100 {
			if pause := p2pSetupPause(settings, failureCount); pause <= want/2-time.Second || want < pause {
				t.Fatalf("a pause of %s after %d failed setups, want the upper half of %s", pause, failureCount, want)
			}
		}
	}
	settings.ReconnectMaxTimeout = 0
	if pause := p2pSetupPause(settings, 9); 5*time.Second < pause {
		t.Fatalf("a pause of %s without a longest pause, want at most ReconnectTimeout", pause)
	}
}

// Both sides leave a peer they never reach longer and longer alone.
func TestP2pSetupThatKeepsFailingIsTriedLessOften(t *testing.T) {
	for _, peerType := range []PeerType{PeerTypeDestination, PeerTypeSource} {
		withNoPathTransport(t, peerType, func(t *testing.T, side *noPathTransport) {
			time.Sleep(5 * time.Minute)
			synctest.Wait()
			// each setup takes 15 s, and the pauses come to 75 s for the first
			// four at most and half of that at least
			if count := len(side.setupTimes()); count < 5 || 8 < count {
				t.Errorf("%s: %d setups in five minutes, want 5 to 8", peerType, count)
			}
			before := len(side.setupTimes())
			time.Sleep(time.Hour)
			synctest.Wait()
			if count := len(side.setupTimes()) - before; count < 5 || 13 < count {
				t.Errorf("%s: %d setups in the next hour, want 5 to 13", peerType, count)
			}
		})
	}
}

// A pause ends as the peer begins a setup, for both must be in one at once, and
// as the network changes, after which the pauses are short again.
func TestP2pSetupPauseEndsForThePeerAndForANewNetwork(t *testing.T) {
	withNoPathTransport(t, PeerTypeSource, func(t *testing.T, side *noPathTransport) {
		// into a pause of 5 to 10 minutes
		pausing := func() int {
			for {
				time.Sleep(time.Second)
				synctest.Wait()
				if setups := side.setupTimes(); 9 <= len(setups) && 20*time.Second < time.Since(setups[len(setups)-1]) {
					return len(setups)
				}
			}
		}
		count := pausing()
		side.receive(t, protocol.SignalType_IceCandidate)
		synctest.Wait()
		if got := len(side.setupTimes()); got != count {
			t.Fatalf("a late candidate began %d setups, want none", got-count)
		}
		for _, kind := range []protocol.SignalType{protocol.SignalType_SdpOffer, protocol.SignalType_WaitingForSdpOffer} {
			count = pausing()
			side.receive(t, kind)
			synctest.Wait()
			if got := len(side.setupTimes()); got != count+1 {
				t.Fatalf("%s of the peer's began %d setups, want one at once", kind, got-count)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			if got := len(side.setupTimes()); got != count+1 {
				t.Fatalf("%d setups within a minute of the one the peer called for, want none", got-count-1)
			}
		}
		count = pausing()
		side.manager.networkChanged()
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := len(side.setupTimes()); got < count+3 {
			t.Fatalf("%d setups in the first minute on another network, want three at least", got-count)
		}
	})
}
