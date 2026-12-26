// A platform that lost its evidence of a pair's open contract drops the pair's
// messages without a word until a new contract is created. RenewContract brings
// them through again on the live sequence, before its AckTimeout would.
package connect

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// Grants as idleContractTestOob does, and counts what was asked: a grant is the
// evidence the platform's packet path reads.
type renewContractTestOob struct {
	grants      *idleContractTestOob
	createCount atomic.Int32
	evidence    *atomic.Bool
}

func (self *renewContractTestOob) SendControl(frames []*protocol.Frame, callback func([]*protocol.Frame, error)) {
	for _, frame := range frames {
		if frame.MessageType == protocol.MessageType_TransferCreateContract {
			self.createCount.Add(1)
			self.evidence.Store(true)
		}
	}
	self.grants.SendControl(frames, callback)
}

// Two clients of one network, the platform's packet path between them, and what that path knows of their contracts.
type renewContractTestPair struct {
	sender, receiver *Client
	senderOob        *renewContractTestOob
	// the platform shows an open contract of the pair: a message passes, and is dropped otherwise
	evidence     *atomic.Bool
	droppedCount *atomic.Int32
	// the receiver is off: nothing reaches it, whatever the evidence
	off *atomic.Bool
}

// Sends one message, whose answer the channel takes.
func (self *renewContractTestPair) send(t *testing.T, content string) chan error {
	t.Helper()
	ack := make(chan error, 1)
	frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: content})
	if !self.sender.SendWithTimeout(frame, self.receiver.ClientId(), func(err error) { ack <- err }, 5*time.Second) {
		MessagePoolReturn(frame.MessageBytes)
		t.Fatal("the message was not admitted")
	}
	return ack
}

func runRenewContractTest(t *testing.T, run func(t *testing.T, pair *renewContractTestPair)) {
	t.Helper()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		settings := func() *ClientSettings {
			value := DefaultClientSettingsWithBufferSize(64)
			value.Log = NewNoopLogger()
			value.EncryptionSettings.Mode = EncryptionModeOff
			// synctest starts before the production activation dates
			value.ContractManagerSettings.NetworkEventTimeEnableContracts = time.Unix(1, 0)
			value.ContractManagerSettings.NetworkEventTimeChangeHmac = time.Unix(1, 0)
			value.ContractManagerSettings.LegacyCreateContract = false
			value.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
			return value
		}
		var evidence atomic.Bool
		senderId, receiverId := NewId(), NewId()
		var sender, receiver *Client
		senderOob := &renewContractTestOob{
			grants:   &idleContractTestOob{sourceId: senderId, peer: func() *Client { return receiver }},
			evidence: &evidence,
		}
		receiverOob := &renewContractTestOob{
			grants:   &idleContractTestOob{sourceId: receiverId, peer: func() *Client { return sender }},
			evidence: &evidence,
		}
		sender = NewClient(ctx, senderId, senderOob, settings())
		receiver = NewClient(ctx, receiverId, receiverOob, settings())

		// the platform's packet path, one relay a direction: a message passes
		// while the pair's evidence stands, and is dropped otherwise
		sent, received := [2]chan []byte{}, [2]chan []byte{}
		var droppedCount atomic.Int32
		var off atomic.Bool
		relaysDone := make(chan struct{}, len(sent))
		for direction := range sent {
			sent[direction], received[direction] = make(chan []byte, 64), make(chan []byte, 64)
			go func() {
				defer func() { relaysDone <- struct{}{} }()
				for {
					select {
					case <-ctx.Done():
						return
					case wire := <-sent[direction]:
						if !evidence.Load() || off.Load() {
							droppedCount.Add(1)
							MessagePoolReturn(wire)
							continue
						}
						select {
						case received[direction] <- wire:
						case <-ctx.Done():
							MessagePoolReturn(wire)
							return
						}
					}
				}
			}()
		}
		defer func() {
			cancel()
			for range sent {
				<-relaysDone
			}
			owner, release := context.WithTimeout(context.Background(), 5*time.Second)
			defer release()
			for _, client := range []*Client{sender, receiver} {
				if err := client.CloseAndWait(owner); err != nil {
					t.Error(err)
				}
			}
			for _, route := range append(sent[:], received[:]...) {
				for len(route) != 0 {
					MessagePoolReturn(<-route)
				}
			}
		}()
		sender.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{sent[0]})
		receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{received[0]})
		receiver.RouteManager().UpdateTransport(newDataGatewayTransport(), []Route{sent[1]})
		sender.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{received[1]})
		for _, client := range []*Client{sender, receiver} {
			client.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})
		}

		run(t, &renewContractTestPair{
			sender: sender, receiver: receiver, senderOob: senderOob,
			evidence: &evidence, droppedCount: &droppedCount, off: &off,
		})
	})
}

func TestRenewContractBringsALivePairThroughLostEvidence(t *testing.T) {
	runRenewContractTest(t, func(t *testing.T, pair *renewContractTestPair) {
		sender, receiverId := pair.sender, pair.receiver.ClientId()
		if sender.RenewContract(receiverId) {
			t.Error("a contract was renewed for a peer this client never sent to")
		}
		if err := <-pair.send(t, "before"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		// the evidence is lost: the live sequence sends again and again, asks for
		// no contract, and nothing arrives
		pair.evidence.Store(false)
		createCount := pair.senderOob.createCount.Load()
		ack := pair.send(t, "after the loss")
		time.Sleep(25 * time.Second)
		synctest.Wait()
		select {
		case err := <-ack:
			t.Fatalf("a message without evidence was answered: %v", err)
		default:
		}
		if count := pair.droppedCount.Load(); count < 2 {
			t.Fatalf("the platform dropped %d messages, want the first and its resends", count)
		}
		if count := pair.senderOob.createCount.Load(); count != createCount {
			t.Fatalf("the live sequence asked for %d contracts by itself", count-createCount)
		}

		renewedTime := time.Now()
		if !sender.RenewContract(receiverId) {
			t.Fatal("no contract was asked for")
		}
		if err := <-ack; err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(renewedTime); DefaultSendBufferSettings().MaxResendInterval+time.Second < elapsed {
			t.Errorf("the message passed %v after the new contract, past one resend", elapsed)
		}
		if count := pair.senderOob.createCount.Load(); count != createCount+1 {
			t.Errorf("%d contracts were asked for, want 1", count-createCount)
		}
	})
}

// A peer that is off, not forgotten: each contract asked for meanwhile goes back unused when the sequence gives the peer
// up, so what it reserved of the payer's balance returns and nothing is charged, and no more can be asked for after.
func TestRenewContractTowardAPeerThatIsOffGivesTheContractsBack(t *testing.T) {
	runRenewContractTest(t, func(t *testing.T, pair *renewContractTestPair) {
		sender, receiverId := pair.sender, pair.receiver.ClientId()
		var stateLock sync.Mutex
		unusedCloseCount := 0
		sender.ContractManager().beforeOriginalCloseFrameForTest = func(report *protocol.CloseContract) {
			stateLock.Lock()
			defer stateLock.Unlock()
			if report.AckedByteCount == 0 && report.UnackedByteCount == 0 && !report.Checkpoint {
				unusedCloseCount += 1
			}
		}
		if err := <-pair.send(t, "before"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		pair.off.Store(true)
		createCount := pair.senderOob.createCount.Load()
		ack := pair.send(t, "to a peer that is off")
		// the two asks of a stream keepalive that hears nothing
		for range 2 {
			time.Sleep(10 * time.Second)
			if !sender.RenewContract(receiverId) {
				t.Fatal("no contract was asked for")
			}
		}
		if err := <-ack; err == nil {
			t.Fatal("a peer that is off answered")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if count := pair.senderOob.createCount.Load(); count != createCount+2 {
			t.Errorf("%d contracts were asked for, want 2", count-createCount)
		}
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			if unusedCloseCount != 2 {
				t.Errorf("%d contracts were given back unused, want 2", unusedCloseCount)
			}
		}()
		if sender.RenewContract(receiverId) {
			t.Error("a contract was asked for with nothing being sent to the peer")
		}
	})
}
