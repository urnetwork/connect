// A data lane that retires at its class idle timeout and is used again later
// (SendBufferSettings.DataLaneIdleTimeout). A sender, a receiver with a
// provide key, and a platform stand-in (a client with ControlId, as the
// resident is) run inside a synctest bubble on routes the test owns. Contracts
// are granted by a synthetic authority signing with the receiver's key, and the
// sender's close reports reach the platform stand-in over its control
// sequence, as they reach the resident.
package connect

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

// Grants every contract the sender asks for, signed with the receiver's
// provide key as the platform signs it, and records the grants in order.
type sendIdleChurnAuthority struct {
	sourceId Id
	receiver func() *Client

	stateLock   sync.Mutex
	contractIds []Id
}

// Takes the request buffers; the responses are lent for the callback.
func (self *sendIdleChurnAuthority) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
	defer func() {
		for _, frame := range frames {
			MessagePoolReturn(frame.MessageBytes)
		}
	}()
	var responses []*protocol.Frame
	for _, frame := range frames {
		message, err := FromFrame(frame)
		if err != nil {
			panic(err)
		}
		request, ok := message.(*protocol.CreateContract)
		if !ok {
			continue
		}
		receiver := self.receiver()
		if RequireIdFromBytes(request.DestinationId) != receiver.ClientId() {
			panic("synthetic contract requested for another destination")
		}
		secret, ok := receiver.ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network)
		if !ok {
			panic("synthetic receiver has no provide key")
		}
		contractId := NewId()
		expirationTimeUnixMilli := time.Now().Add(time.Hour).UnixMilli()
		storedBytes, err := proto.Marshal(&protocol.StoredContract{
			ContractId:                 contractId.Bytes(),
			TransferByteCount:          request.TransferByteCount,
			SourceId:                   self.sourceId.Bytes(),
			DestinationId:              receiver.ClientId().Bytes(),
			DestinationClientPublicKey: receiver.ClientKeyManager().PublicKey(),
			ExpirationTimeUnixMilli:    &expirationTimeUnixMilli,
		})
		if err != nil {
			panic(err)
		}
		responseBytes, err := proto.Marshal(&protocol.CreateContractResult{Contract: &protocol.Contract{
			StoredContractBytes: storedBytes,
			StoredContractHmac:  SignStoredContract(receiver.ContractManager().settings, secret, storedBytes),
			ProvideMode:         protocol.ProvideMode_Network,
		}})
		if err != nil {
			panic(err)
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.contractIds = append(self.contractIds, contractId)
		}()
		responses = append(responses, &protocol.Frame{
			MessageType:  protocol.MessageType_TransferCreateContractResult,
			MessageBytes: responseBytes,
		})
	}
	if callback != nil {
		callback(responses, nil)
	}
}

func (self *sendIdleChurnAuthority) grants() []Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]Id{}, self.contractIds...)
}

type sendIdleChurnFixture struct {
	t         *testing.T
	sender    *Client
	receiver  *Client
	platform  *Client
	authority *sendIdleChurnAuthority

	stateLock sync.Mutex
	// test messages the sender wrote toward the receiver, and the receiver
	// delivered, by content
	contentWriteCounts    map[string]int
	contentDeliveryCounts map[string]int
	// the close reports the platform received from the sender, by contract
	contractIdReports map[Id][]*protocol.CloseContract
}

func newSendIdleChurnFixture(t *testing.T, configureSender func(*ClientSettings)) *sendIdleChurnFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	newSettings := func() *ClientSettings {
		settings := DefaultClientSettings()
		settings.Log = NewNoopLogger()
		settings.ControlPingTimeout = 0
		settings.EncryptionSettings.Mode = EncryptionModeOff
		// fake time starts in 2000; contracts are required from every peer now
		settings.ContractManagerSettings.NetworkEventTimeEnableContracts = time.Unix(1, 0)
		settings.ContractManagerSettings.NetworkEventTimeChangeHmac = time.Unix(1, 0)
		settings.ContractManagerSettings.LegacyCreateContract = false
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		return settings
	}
	senderSettings := newSettings()
	if configureSender != nil {
		configureSender(senderSettings)
	}
	f := &sendIdleChurnFixture{
		t:                     t,
		contentWriteCounts:    map[string]int{},
		contentDeliveryCounts: map[string]int{},
		contractIdReports:     map[Id][]*protocol.CloseContract{},
	}
	senderId, receiverId := NewId(), NewId()
	f.authority = &sendIdleChurnAuthority{sourceId: senderId, receiver: func() *Client { return f.receiver }}
	f.sender = NewClient(ctx, senderId, f.authority, senderSettings)
	f.receiver = NewClient(ctx, receiverId, NewNoContractClientOob(), newSettings())
	f.platform = NewClient(ctx, ControlId, NewNoContractClientOob(), newSettings())
	f.receiver.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})
	f.platform.ContractManager().AddNoContractPeer(senderId)
	f.platform.ContractManager().AddNoContractPeer(receiverId)

	senderOut, receiverIn := make(Route, 64), make(Route, 64)
	senderControl, receiverControl := make(Route, 64), make(Route, 64)
	receiverAcks, platformAcksToSender, platformAcksToReceiver := make(Route, 64), make(Route, 64), make(Route, 64)
	routes := []Route{senderOut, receiverIn, senderControl, receiverControl, receiverAcks, platformAcksToSender, platformAcksToReceiver}
	f.sender.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(receiverId)), []Route{senderOut})
	f.sender.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(ControlId)), []Route{senderControl})
	f.sender.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{receiverAcks})
	f.sender.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{platformAcksToSender})
	f.receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{receiverIn})
	f.receiver.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(senderId)), []Route{receiverAcks})
	f.receiver.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(ControlId)), []Route{receiverControl})
	f.receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{platformAcksToReceiver})
	f.platform.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{senderControl})
	f.platform.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{receiverControl})
	f.platform.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(senderId)), []Route{platformAcksToSender})
	f.platform.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(receiverId)), []Route{platformAcksToReceiver})

	// the sender's data reaches the receiver through a relay that counts each
	// write of a test message, a resend included
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		for {
			select {
			case <-ctx.Done():
				return
			case wire := <-senderOut:
				if pack := deadlineTimerTestDataPack(wire); pack != nil {
					for _, frame := range pack.Frames {
						if frame.MessageType != protocol.MessageType_TestSimpleMessage {
							continue
						}
						var message protocol.SimpleMessage
						if err := proto.Unmarshal(frame.MessageBytes, &message); err != nil {
							panic(err)
						}
						func() {
							f.stateLock.Lock()
							defer f.stateLock.Unlock()
							f.contentWriteCounts[message.Content] += 1
						}()
					}
				}
				select {
				case receiverIn <- wire:
				case <-ctx.Done():
					MessagePoolReturn(wire)
					return
				}
			}
		}
	}()

	f.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			if frame.MessageType != protocol.MessageType_TestSimpleMessage {
				continue
			}
			var message protocol.SimpleMessage
			if err := proto.Unmarshal(frame.MessageBytes, &message); err != nil {
				panic(err)
			}
			func() {
				f.stateLock.Lock()
				defer f.stateLock.Unlock()
				f.contentDeliveryCounts[message.Content] += 1
			}()
		}
	})
	f.platform.AddReceiveCallback(func(source TransferPath, frames []*protocol.Frame, _ Peer) {
		if source.SourceId != senderId {
			return
		}
		for _, frame := range frames {
			message, err := FromFrame(frame)
			if err != nil {
				continue
			}
			if report, ok := message.(*protocol.CloseContract); ok {
				func() {
					f.stateLock.Lock()
					defer f.stateLock.Unlock()
					contractId := RequireIdFromBytes(report.ContractId)
					f.contractIdReports[contractId] = append(f.contractIdReports[contractId], proto.Clone(report).(*protocol.CloseContract))
				}()
			}
		}
	})

	t.Cleanup(func() {
		cancel()
		<-relayDone
		for _, client := range []*Client{f.sender, f.receiver, f.platform} {
			if err := client.CloseAndWait(context.Background()); err != nil {
				t.Errorf("close: %v", err)
			}
		}
		for _, route := range routes {
			drainFlightGateRoute(route)
		}
	})
	synctest.Wait()
	return f
}

// One acknowledgement and the fake time it reached the sender.
type sendIdleChurnAck struct {
	err error
	at  time.Time
}

// Sends one acknowledged test message on the sender's data lane 2 and returns
// its acknowledgement.
func (self *sendIdleChurnFixture) sendOnDataLane(content string) <-chan sendIdleChurnAck {
	self.t.Helper()
	acked := make(chan sendIdleChurnAck, 1)
	frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: content})
	if !self.sender.SendWithTimeout(frame, self.receiver.ClientId(), func(err error) {
		acked <- sendIdleChurnAck{err: err, at: time.Now()}
	}, time.Second, TransferKey{LogicalLane: 2}) {
		MessagePoolReturn(frame.MessageBytes)
		self.t.Fatalf("%s was not admitted", content)
	}
	return acked
}

// Waits in fake time for the acknowledgement, which the receiver may hold for
// its compression interval, and returns when it reached the sender.
func (self *sendIdleChurnFixture) requireAcked(acked <-chan sendIdleChurnAck, content string, within time.Duration) time.Time {
	self.t.Helper()
	deadline := time.Now().Add(within)
	for {
		synctest.Wait()
		select {
		case ack := <-acked:
			if ack.err != nil {
				self.t.Fatalf("%s was not acknowledged: %v", content, ack.err)
			}
			return ack.at
		default:
		}
		if !time.Now().Before(deadline) {
			self.t.Fatalf("%s has no acknowledgement within %s", content, within)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (self *sendIdleChurnFixture) counts(content string) (writes int, deliveries int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.contentWriteCounts[content], self.contentDeliveryCounts[content]
}

func (self *sendIdleChurnFixture) contractReports(contractId Id) []*protocol.CloseContract {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]*protocol.CloseContract{}, self.contractIdReports[contractId]...)
}

// Whether the receiver has a live receive sequence from the sender on lane 2.
func (self *sendIdleChurnFixture) receiverLaneLive() bool {
	buffer := self.receiver.receiveBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	for id := range buffer.receiveSequences {
		if id.Source.SourceId == self.sender.ClientId() && id.LogicalLane == 2 {
			return true
		}
	}
	return false
}

// A data lane idle past its timeout retires, closing its contract with one
// final, and the lane's next message opens a new sequence that is delivered at
// once, written once: the default data-lane idle timeout is not below the
// receiver's receive idle timeout (both 120 s), so the receiver's sequence,
// idle since before the lane's last acknowledgement, has ended first. The
// second case breaks that bound (a 30 s data lane): the receiver's old sequence
// still holds the lane, its shared receive drops the new sequence's first
// Packs (ReceiveBuffer.Pack), and the message waits for a resend, no sooner
// than the cold floor (MinResendInterval, 2 s). Either way each contract the
// retired sequence held gets exactly one final at the platform.
func TestSendSequenceDataLaneResumesWithoutResend(t *testing.T) {
	assertMessagePoolOwnership(t)
	cases := []struct {
		name string
		// zero keeps the default
		dataLaneIdleTimeout time.Duration
		idleTimeout         time.Duration
		resent              bool
	}{
		{name: "default", idleTimeout: 120 * time.Second, resent: false},
		{name: "below the receive idle", dataLaneIdleTimeout: 30 * time.Second, idleTimeout: 30 * time.Second, resent: true},
	}
	for _, c := range cases {
		synctest.Test(t, func(t *testing.T) {
			var minResendInterval time.Duration
			f := newSendIdleChurnFixture(t, func(settings *ClientSettings) {
				if 0 < c.dataLaneIdleTimeout {
					settings.SendBufferSettings.DataLaneIdleTimeout = c.dataLaneIdleTimeout
				}
				minResendInterval = settings.SendBufferSettings.MinResendInterval
			})
			if idleTimeout := f.sender.settings.SendBufferSettings.sequenceIdleTimeout(f.receiver.ClientId(), sequenceTlsRoleClient, 2); idleTimeout != c.idleTimeout {
				t.Fatalf("%s: the data lane's idle timeout is %s, want %s", c.name, idleTimeout, c.idleTimeout)
			}
			laneId := sendSequenceId{Destination: f.receiver.ClientId(), LogicalLane: 2}

			// the lane is idle from its last acknowledgement
			idleStart := f.requireAcked(f.sendOnDataLane("first"), "first", time.Second)
			if writes, deliveries := f.counts("first"); writes != 1 || deliveries != 1 {
				t.Fatalf("%s: first written %d times and delivered %d times", c.name, writes, deliveries)
			}

			// the instant before the timeout the lane is live, and at it the
			// lane has retired and closed what it held, once
			time.Sleep(time.Until(idleStart.Add(c.idleTimeout - time.Millisecond)))
			synctest.Wait()
			if !liveSendSequenceIds(f.sender)[laneId] {
				t.Fatalf("%s: the lane retired before its idle timeout", c.name)
			}
			held := f.authority.grants()
			if len(held) == 0 {
				t.Fatalf("%s: the lane was granted no contract", c.name)
			}
			for _, contractId := range held {
				if reports := f.contractReports(contractId); len(reports) != 0 {
					t.Fatalf("%s: contract %s was reported before the lane retired: %v", c.name, contractId, reports)
				}
			}
			time.Sleep(time.Millisecond)
			synctest.Wait()
			if liveSendSequenceIds(f.sender)[laneId] {
				t.Fatalf("%s: the lane is live at its idle timeout", c.name)
			}
			requireOneFinal := func(at string) {
				t.Helper()
				for _, contractId := range held {
					reports := f.contractReports(contractId)
					if len(reports) != 1 || reports[0].Checkpoint {
						t.Fatalf("%s %s: contract %s has reports %v, want one final", c.name, at, contractId, reports)
					}
				}
			}
			requireOneFinal("at retirement")
			if f.receiverLaneLive() != c.resent {
				t.Fatalf("%s: the receiver's lane is live %t when the sender's retires", c.name, f.receiverLaneLive())
			}

			dropsBefore := f.receiver.receivePackHandoffDropCount.Load()
			resumed := time.Now()
			acked := f.sendOnDataLane("resume")
			synctest.Wait()
			if !liveSendSequenceIds(f.sender)[laneId] {
				t.Fatalf("%s: the resumed lane has no sequence", c.name)
			}
			writes, deliveries := f.counts("resume")
			drops := f.receiver.receivePackHandoffDropCount.Load() - dropsBefore
			if c.resent {
				if writes != 1 || deliveries != 0 || drops == 0 {
					t.Fatalf("%s: resume written %d times, delivered %d times and %d Packs dropped at once, want 1, 0 and some",
						c.name, writes, deliveries, drops)
				}
				time.Sleep(minResendInterval - time.Millisecond)
				synctest.Wait()
				if writes, deliveries := f.counts("resume"); writes != 1 || deliveries != 0 {
					t.Fatalf("%s: resume written %d times and delivered %d times before the resend floor, want 1 and 0", c.name, writes, deliveries)
				}
				f.requireAcked(acked, "resume", 30*time.Second)
				if _, deliveries := f.counts("resume"); deliveries != 1 {
					t.Fatalf("%s: resume delivered %d times", c.name, deliveries)
				}
			} else {
				if writes != 1 || deliveries != 1 || drops != 0 {
					t.Fatalf("%s: resume written %d times, delivered %d times and %d Packs dropped at once, want 1, 1 and 0",
						c.name, writes, deliveries, drops)
				}
				f.requireAcked(acked, "resume", time.Second)
				time.Sleep(time.Until(resumed.Add(minResendInterval + time.Second)))
				synctest.Wait()
				if writes, deliveries := f.counts("resume"); writes != 1 || deliveries != 1 {
					t.Fatalf("%s: resume written %d times and delivered %d times past the resend floor, want 1 and 1", c.name, writes, deliveries)
				}
			}
			requireOneFinal("after the resume")
			if grants := f.authority.grants(); len(grants) <= len(held) {
				t.Fatalf("%s: the resumed lane created no contract of its own (%d grants)", c.name, len(grants))
			}
		})
	}
}

// The class idle timeouts are the same at every memory target, the only thing
// the platforms' defaults differ by, and keep their bounds there: a data lane
// and a server-role lane zero never below the receive idle timeout their peer
// has, and no class past the client lane zero's, which the encryption session
// outlives. A class with no timeout of its own, or one past lane zero's, takes
// lane zero's.
func TestSendSequenceIdleTimeoutDefaults(t *testing.T) {
	unscaled := DefaultClientSettingsWithBufferSizeAndMemoryTarget(32, 0)
	for _, memoryTargetByteCount := range []ByteCount{0, mib(32), mib(256), gib(4)} {
		settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(32, memoryTargetByteCount)
		send, receive := settings.SendBufferSettings, settings.ReceiveBufferSettings
		if send.IdleTimeout != unscaled.SendBufferSettings.IdleTimeout ||
			send.ControlIdleTimeout != unscaled.SendBufferSettings.ControlIdleTimeout ||
			send.DataLaneIdleTimeout != unscaled.SendBufferSettings.DataLaneIdleTimeout ||
			send.ServerIdleTimeout != unscaled.SendBufferSettings.ServerIdleTimeout ||
			receive.IdleTimeout != unscaled.ReceiveBufferSettings.IdleTimeout {
			t.Fatalf("memory target %d changes the idle timeouts", memoryTargetByteCount)
		}
		if send.DataLaneIdleTimeout < receive.IdleTimeout || send.ServerIdleTimeout < receive.IdleTimeout {
			t.Fatalf("memory target %d: data lane %s and server %s idle timeouts below the receive idle timeout %s",
				memoryTargetByteCount, send.DataLaneIdleTimeout, send.ServerIdleTimeout, receive.IdleTimeout)
		}
		for _, classIdleTimeout := range []time.Duration{send.ControlIdleTimeout, send.DataLaneIdleTimeout, send.ServerIdleTimeout} {
			if classIdleTimeout <= 0 || send.IdleTimeout < classIdleTimeout {
				t.Fatalf("memory target %d: class idle timeout %s outside (0, %s]", memoryTargetByteCount, classIdleTimeout, send.IdleTimeout)
			}
		}
		if settings.EncryptionSettings.IdleTimeout < send.IdleTimeout {
			t.Fatalf("memory target %d: the encryption session idles %s, before a send sequence", memoryTargetByteCount, settings.EncryptionSettings.IdleTimeout)
		}
	}

	peer := NewId()
	send := DefaultSendBufferSettings()
	send.ControlIdleTimeout = 0
	send.DataLaneIdleTimeout = time.Hour
	cases := []struct {
		destination Id
		role        sequenceTlsRole
		logicalLane uint32
		want        time.Duration
	}{
		// no timeout of its own
		{destination: ControlId, role: sequenceTlsRoleClient, logicalLane: 0, want: send.IdleTimeout},
		// one past lane zero's
		{destination: peer, role: sequenceTlsRoleClient, logicalLane: 2, want: send.IdleTimeout},
		{destination: peer, role: sequenceTlsRoleServer, logicalLane: 2, want: send.IdleTimeout},
		{destination: peer, role: sequenceTlsRoleServer, logicalLane: 0, want: send.ServerIdleTimeout},
		{destination: peer, role: sequenceTlsRoleClient, logicalLane: 0, want: send.IdleTimeout},
	}
	for _, c := range cases {
		if idleTimeout := send.sequenceIdleTimeout(c.destination, c.role, c.logicalLane); idleTimeout != c.want {
			t.Errorf("%s role %s lane %d: idle timeout %s, want %s", c.destination, c.role, c.logicalLane, idleTimeout, c.want)
		}
	}
}
