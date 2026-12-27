// This file pins what becomes of a return that is still on its way into its
// send sequence while its TCP connection ends, and what a measurement learns.
package connect

import (
	"io"
	"maps"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Holds chosen returns of one flow between the provider's last look at the
// flow and the send sequence, and records what the provider's observers learn.
type tcpReturnHoldFixture struct {
	*tcpHalfCloseFixture

	// What was queued for the source, by the test's goroutine only.
	packets map[RemoteUserNatProviderReturnTcp]int

	mutex sync.Mutex
	// By the number of the return, from 1 at the first after the handshake.
	// Nil until the handshake is over.
	holds       map[int]chan struct{}
	returnCount int
	started     map[uint64]RemoteUserNatProviderReturnSendObservation
	completed   []tcpReturnCompletion
	closed      []RemoteUserNatProviderReturnFlowKey
}

type tcpReturnCompletion struct {
	tcp      RemoteUserNatProviderReturnTcp
	retained bool
	sent     bool
	// Whether the flow had been reported closed in both directions, under the
	// key of this return.
	closed bool
}

// The flow is open and `holds` stand in the way of its next returns.
func newTcpReturnHoldFixture(t *testing.T, ackCompressTimeout time.Duration, holds ...int) *tcpReturnHoldFixture {
	t.Helper()
	self := &tcpReturnHoldFixture{
		packets: map[RemoteUserNatProviderReturnTcp]int{},
		started: map[uint64]RemoteUserNatProviderReturnSendObservation{},
	}
	stop := make(chan struct{})
	base := newTcpHalfCloseFixtureWithOptions(t, tcpProviderRetirementOptions{
		socketPair: func() (net.Conn, net.Conn) { return newHalfClosePipe() },
		configureNat: func(settings *LocalUserNatSettings) {
			settings.TcpBufferSettings.AckCompressTimeout = ackCompressTimeout
			settings.TcpBufferSettings.FlowClosedObserver = func(flowKey RemoteUserNatProviderReturnFlowKey) {
				self.mutex.Lock()
				defer self.mutex.Unlock()
				self.closed = append(self.closed, flowKey)
			}
		},
		configureProvider: func(settings *RemoteUserNatProviderSettings) {
			settings.ReturnSendObserver = self.observeReturn
		},
		configureClient: func(settings *ClientSettings) {
			// The send sequence that follows a closed one keeps its queue.
			settings.SendBufferSettings.beforeRunSendSequenceForTest = func(id sendSequenceId) {
				if id.Destination != ControlId {
					<-stop
				}
			}
			settings.SendBufferSettings.SendPackLifecycleObserver = self.observePack
		},
	})
	// Registered last, so that it runs before the client's close waits. A test
	// that stops early leaves its holds.
	t.Cleanup(func() {
		close(stop)
		self.mutex.Lock()
		defer self.mutex.Unlock()
		for _, hold := range self.holds {
			close(hold)
		}
		self.holds = nil
	})
	self.mutex.Lock()
	defer self.mutex.Unlock()
	self.tcpHalfCloseFixture = base
	self.completed = nil
	self.holds = map[int]chan struct{}{}
	for _, hold := range holds {
		self.holds[hold] = make(chan struct{})
	}
	return self
}

func (self *tcpReturnHoldFixture) observePack(observation SendPackLifecycleObservation) {
	if observation.Phase != SendPackLifecyclePhaseStarted ||
		observation.MessageType != protocol.MessageType_IpIpPacketFromProvider {
		return
	}
	var hold chan struct{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.holds != nil {
			self.returnCount += 1
			hold = self.holds[self.returnCount]
		}
	}()
	if hold != nil {
		<-hold
	}
}

func (self *tcpReturnHoldFixture) observeReturn(observation RemoteUserNatProviderReturnSendObservation) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if observation.Phase == RemoteUserNatProviderReturnSendPhaseStarted {
		self.started[observation.Token] = observation
		return
	}
	self.completed = append(self.completed, tcpReturnCompletion{
		tcp:      self.started[observation.Token].Tcp,
		retained: self.started[observation.Token].Retained,
		sent:     observation.Sent,
		closed:   observation.FlowKey.Valid && slices.Contains(self.closed, observation.FlowKey),
	})
}

// Whether the numbered return stands before the send sequence, or is past it.
func (self *tcpReturnHoldFixture) arrived(number int) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return number <= self.returnCount
}

// Closes the send sequence that the held returns are about to enter.
func (self *tcpReturnHoldFixture) closeSendSequence() {
	self.base.t.Helper()
	idleCondition := self.base.transfer.idleCondition
	if !idleCondition.Close(idleCondition.Checkpoint()) {
		self.base.t.Fatal("the send sequence did not close")
	}
}

func (self *tcpReturnHoldFixture) release(number int) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	close(self.holds[number])
	delete(self.holds, number)
}

// How often each packet is queued for the source, on the first send sequence
// and on the one that followed it, once nothing moves any more.
func (self *tcpReturnHoldFixture) queued() map[RemoteUserNatProviderReturnTcp]int {
	self.base.t.Helper()
	synctest.Wait()
	packets := self.base.takeControls()
	sendBuffer := self.base.client.sendBuffer
	sendBuffer.mutex.Lock()
	next := sendBuffer.sendSequences[sendSequenceId{Destination: self.base.source.SourceId, EncryptionRole: sequenceTlsRoleClient}]
	sendBuffer.mutex.Unlock()
	if next != nil && next != self.base.transfer {
		packets = append(packets, self.base.takeControlsFrom(next)...)
	}
	for _, packet := range packets {
		self.packets[RemoteUserNatProviderReturnTcp{
			Syn: packet.syn, Ack: packet.ack, Fin: packet.fin, Rst: packet.rst,
			AckSequenceNumber: packet.ackNumber, PayloadByteCount: packet.payloadByteCount,
		}] += 1
	}
	return self.packets
}

// The returns that were not queued.
func (self *tcpReturnHoldFixture) refused() []tcpReturnCompletion {
	synctest.Wait()
	self.mutex.Lock()
	defer self.mutex.Unlock()
	var refused []tcpReturnCompletion
	for _, completion := range self.completed {
		if !completion.sent {
			refused = append(refused, completion)
		}
	}
	return refused
}

// How often each packet is reported as queued.
func (self *tcpReturnHoldFixture) reportedQueued() map[RemoteUserNatProviderReturnTcp]int {
	synctest.Wait()
	self.mutex.Lock()
	defer self.mutex.Unlock()
	reported := map[RemoteUserNatProviderReturnTcp]int{}
	for _, completion := range self.completed {
		if completion.sent {
			reported[completion.tcp] += 1
		}
	}
	return reported
}

// Whether the connection is reported closed in both directions.
func (self *tcpReturnHoldFixture) reportedClosed() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return len(self.closed) != 0
}

const tcpReturnHoldRequested = tcpHalfCloseSyn + 1 + uint32(len("request"))

// The returns of a connection that carries one request and one answer, and
// that the site closes first, in the order of their numbers.
var tcpReturnHoldReturns = []struct {
	name string
	tcp  RemoteUserNatProviderReturnTcp
}{
	{"acknowledgement of the request", RemoteUserNatProviderReturnTcp{Ack: true, AckSequenceNumber: tcpReturnHoldRequested}},
	{"answer", RemoteUserNatProviderReturnTcp{Ack: true, AckSequenceNumber: tcpReturnHoldRequested, PayloadByteCount: len("answer")}},
	{"FIN of the site", RemoteUserNatProviderReturnTcp{Ack: true, Fin: true, AckSequenceNumber: tcpReturnHoldRequested}},
	{"acknowledgement of the source's FIN", RemoteUserNatProviderReturnTcp{Ack: true, AckSequenceNumber: tcpReturnHoldRequested + 1}},
}

// Each of them queued once.
func tcpReturnHoldAllQueued() map[RemoteUserNatProviderReturnTcp]int {
	queued := map[RemoteUserNatProviderReturnTcp]int{}
	for _, packet := range tcpReturnHoldReturns {
		queued[packet.tcp] = 1
	}
	return queued
}

// The source sends the request, in these segments, reads the answer and the
// site's FIN, and closes. `afterStep` runs whenever nothing moves any more.
func (self *tcpReturnHoldFixture) requestAndClose(afterStep func(), segments ...string) {
	self.base.t.Helper()
	go io.ReadFull(self.upstream, make([]byte, len("request")))
	sequenceNumber := tcpHalfCloseSyn + 1
	for _, segment := range segments {
		self.send(tcpFlagAck, sequenceNumber, []byte(segment))
		sequenceNumber += uint32(len(segment))
		self.queued()
		afterStep()
	}
	go func() {
		self.upstream.Write([]byte("answer"))
		self.upstream.(*halfClosePipeConn).CloseWrite()
	}()
	self.queued()
	afterStep()
	self.send(tcpFlagFin|tcpFlagAck, tcpReturnHoldRequested, nil)
	self.queued()
	afterStep()
}

// A connection cannot end while the answer, the site's FIN or the
// acknowledgement of the source's FIN is still on its way into the send
// sequence, so none of them is refused there. Only what the exit's
// acknowledgement worker has built can outlive its connection: it is refused,
// and says nothing that the source has not been told.
func TestProviderReturnHeldAtConnectionEnd(t *testing.T) {
	assertMessagePoolOwnership(t)
	for index, held := range tcpReturnHoldReturns {
		synctest.Test(t, func(t *testing.T) {
			fixture := newTcpReturnHoldFixture(t, 0, index+1)
			fixture.requestAndClose(func() {}, "request")
			outlived := index == 0
			if ended := fixture.flow.ctx.Err() != nil; ended != outlived {
				t.Fatalf("%s held: connection ended=%t, want %t", held.name, ended, outlived)
			}
			if closed := fixture.reportedClosed(); closed != outlived {
				t.Errorf("%s held: reported closed=%t, want %t", held.name, closed, outlived)
			}
			fixture.release(index + 1)

			want := tcpReturnHoldAllQueued()
			var wantRefused []tcpReturnCompletion
			if outlived {
				delete(want, held.tcp)
				wantRefused = []tcpReturnCompletion{{tcp: held.tcp, retained: true, closed: true}}
			}
			if queued := fixture.queued(); !maps.Equal(queued, want) {
				t.Errorf("%s held: queued for the source=%+v, want %+v", held.name, queued, want)
			}
			if refused := fixture.refused(); !slices.Equal(refused, wantRefused) {
				t.Errorf("%s held: refused=%+v, want %+v", held.name, refused, wantRefused)
			}
			fixture.requireRetired(held.name + " released")
		})
	}
}

// A send sequence that closes while a return is on its way into it hands the
// return to the next one, whichever return it is.
func TestProviderReturnHeldAtSendSequenceClose(t *testing.T) {
	assertMessagePoolOwnership(t)
	for index, held := range tcpReturnHoldReturns {
		synctest.Test(t, func(t *testing.T) {
			fixture := newTcpReturnHoldFixture(t, 0, index+1)
			closed := false
			fixture.requestAndClose(func() {
				if !closed && fixture.arrived(index+1) {
					closed = true
					fixture.closeSendSequence()
					fixture.release(index + 1)
				}
			}, "request")
			want := tcpReturnHoldAllQueued()
			if queued := fixture.queued(); !closed || !maps.Equal(queued, want) {
				t.Errorf("%s held: send sequence closed=%t, queued for the source=%+v, want %+v", held.name, closed, queued, want)
			}
			if reported := fixture.reportedQueued(); !maps.Equal(reported, want) {
				t.Errorf("%s held: reported queued=%+v, want %+v", held.name, reported, want)
			}
			if refused := fixture.refused(); len(refused) != 0 {
				t.Errorf("%s held: refused=%+v", held.name, refused)
			}
			fixture.requireRetired(held.name + " released")
		})
	}
}

// The acknowledgement of the request's second segment waits for the compress
// time, and is built after the source's FIN. It then repeats the FIN's
// acknowledgement, and is refused once that one is queued and the connection
// has ended.
func TestProviderRepeatedAckHeldAtConnectionEnd(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		const compressTimeout = 50 * time.Millisecond
		// The first segment's acknowledgement, the answer and the site's FIN
		// come before them.
		const finAck, repeat = 4, 5
		fixture := newTcpReturnHoldFixture(t, compressTimeout, finAck, repeat)
		fixture.requestAndClose(func() {}, "req", "uest")
		time.Sleep(compressTimeout)
		synctest.Wait()
		if !fixture.arrived(repeat) || fixture.flow.ctx.Err() != nil {
			t.Fatalf("repeat built=%t, connection ended=%t, queued=%+v", fixture.arrived(repeat), fixture.flow.ctx.Err() != nil, fixture.queued())
		}
		fixture.release(finAck)
		repeated := tcpReturnHoldReturns[3].tcp
		if queued := fixture.queued(); queued[repeated] != 1 || fixture.flow.ctx.Err() == nil {
			t.Fatalf("connection ended=%t, queued=%+v", fixture.flow.ctx.Err() != nil, queued)
		}
		fixture.release(repeat)
		if refused := fixture.refused(); !slices.Equal(refused, []tcpReturnCompletion{{tcp: repeated, retained: true, closed: true}}) {
			t.Errorf("refused=%+v", refused)
		}
		if queued := fixture.queued(); queued[repeated] != 1 {
			t.Errorf("queued=%+v", queued)
		}
		fixture.requireRetired("after the release")
	})
}

// A connection that the source resets has not closed in both directions, and
// is not reported so.
func TestProviderReturnHeldAtConnectionReset(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		fixture := newTcpReturnHoldFixture(t, 0, 1)
		fixture.send(tcpFlagAck, tcpHalfCloseSyn+1, []byte("request"))
		go fixture.upstream.Read(make([]byte, len("request")))
		synctest.Wait()
		fixture.send(tcpFlagRst|tcpFlagAck, tcpReturnHoldRequested, nil)
		synctest.Wait()
		if fixture.flow.ctx.Err() == nil {
			t.Fatal("the connection outlived the source's reset")
		}
		fixture.release(1)
		if refused := fixture.refused(); !slices.Equal(refused, []tcpReturnCompletion{{tcp: tcpReturnHoldReturns[0].tcp, retained: true}}) {
			t.Errorf("refused=%+v", refused)
		}
		fixture.requireRetired("after the release")
	})
}
