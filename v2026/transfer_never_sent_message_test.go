// A message that provably never left says so in its error, so its sender may
// send it again.
package connect

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

// neverSentFixture parks a sender's worker inside the preparation of message
// or group chunk number `at`, before that one has a message number, and ends
// the worker there.
type neverSentFixture struct {
	*groupDispositionQueueFixture
	source   *SendSequence
	prepared chan struct{}
	ended    chan struct{}
	endOnce  sync.Once
}

func newNeverSentFixture(t *testing.T, at int64) *neverSentFixture {
	t.Helper()
	self := &neverSentFixture{prepared: make(chan struct{}), ended: make(chan struct{})}
	var prepares atomic.Int64
	self.groupDispositionQueueFixture = newGroupDispositionQueueFixture(t, NewTransferMemoryBudget(kib(64)), func(settings *ClientSettings) {
		settings.SendBufferSettings.beforeGroupRetainForTest = func() {
			if prepares.Add(1) == at {
				close(self.prepared)
				<-self.ended
			}
		}
	})
	// a test that fails early leaves no worker parked for the fixture's join
	t.Cleanup(self.end)
	return self
}

func (self *neverSentFixture) end() {
	self.endOnce.Do(func() { close(self.ended) })
}

// prepareSource lets the worker take what the caller has queued, up to the
// parked preparation.
func (self *neverSentFixture) prepareSource() {
	self.t.Helper()
	self.requireParked()
	func() {
		self.client.sendBuffer.mutex.Lock()
		defer self.client.sendBuffer.mutex.Unlock()
		for id, sequence := range self.client.sendBuffer.sendSequences {
			if id.Destination == self.peer {
				self.source = sequence
			}
		}
	}()
	if self.source == nil {
		self.t.Fatal("the message has no send sequence")
	}
	self.unpark()
	synctest.Wait()
	select {
	case <-self.prepared:
	default:
		self.t.Fatal("the worker never prepared the message")
	}
}

// endSource ends the worker inside the parked preparation.
func (self *neverSentFixture) endSource() {
	self.t.Helper()
	self.source.Cancel()
	self.end()
	synctest.Wait()
}

// sendGroup sends two packets of 1000 bytes as one group, which is more than
// one chunk holds, ends the worker inside the parked preparation, and returns
// the group's result.
func (self *neverSentFixture) sendGroup() error {
	self.t.Helper()
	frames := make([]*protocol.Frame, 2)
	for i := range frames {
		packet := groupRecoveryPacket(uint32(100+1000*i), 700, 64, tcpFlagAck, bytes.Repeat([]byte("a"), 1000))
		frames[i] = &protocol.Frame{
			MessageType:  protocol.MessageType_IpIpPacketToProvider,
			MessageBytes: MessagePoolCopy(packet),
			Raw:          true,
		}
	}
	results := make(chan error, 1)
	accepted, err := self.client.sendGroupWithTimeoutDetailed(frames, self.peer, func(err error) { results <- err }, 0)
	if !accepted || err != nil {
		for _, frame := range frames {
			MessagePoolReturn(frame.MessageBytes)
		}
		self.t.Fatalf("the group was not queued: %v", err)
	}
	self.prepareSource()
	self.endSource()
	select {
	case err := <-results:
		return err
	default:
		self.t.Fatal("the group has no result")
		return nil
	}
}

func TestMessageThatNeverLeftSaysSo(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNeverSentFixture(t, 1)
		frame, err := ToFrame(&protocol.SimpleMessage{Content: "never sent"}, DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		results := make(chan error, 1)
		if !f.client.SendWithTimeout(frame, f.peer, func(err error) { results <- err }, 0) {
			MessagePoolReturn(frame.MessageBytes)
			t.Fatal("the message was not queued")
		}
		f.prepareSource()
		f.endSource()
		select {
		case err := <-results:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the message ended with %v", err)
			}
			if !sendPackFailedUnwritten(err) {
				t.Fatalf("%q does not say that the message never left", err)
			}
		default:
			t.Fatal("the message has no result")
		}
		if len(f.route) != 0 {
			t.Fatal("the message left")
		}
	})
}

// A group goes out in chunks. While none has, its one error says so too.
func TestGroupThatNeverLeftSaysSo(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNeverSentFixture(t, 1)
		err := f.sendGroup()
		if len(f.route) != 0 {
			t.Fatal("a part of the group left")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the group ended with %v", err)
		}
		if !sendPackFailedUnwritten(err) {
			t.Fatalf("%q does not say that the group never left", err)
		}
	})
}

// Once a chunk has left, the group's error does not claim otherwise.
func TestGroupThatPartlyLeftDoesNotSayItNeverDid(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newNeverSentFixture(t, 2)
		err := f.sendGroup()
		if len(f.route) != 1 {
			t.Fatalf("%d messages left, want the first chunk's", len(f.route))
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the group ended with %v", err)
		}
		if sendPackFailedUnwritten(err) {
			t.Fatalf("%q says that the group never left", err)
		}
	})
}
