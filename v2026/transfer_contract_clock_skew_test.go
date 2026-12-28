// A device whose clock is hours off the platform's takes contracts and
// carries traffic: the signed deadlines are judged on the platform's clock as
// the device measures it (platform_clock.go), not on the device's own.
package connect

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

// The platform, on a clock `platformAhead` of the device's: it mints each
// contract id and deadline on that clock, as the server does (the id is
// server.NewId at creation, the deadline the database creation clock plus the
// lifetime). A device 8 hours fast is a platform 8 hours behind it.
type clockSkewAuthority struct {
	ctx      context.Context
	sourceId Id
	peer     func() *Client
	lifetime time.Duration

	platformAhead atomic.Int64
	// when set, the next contract id claims this platform time instead
	forgeNext atomic.Pointer[time.Time]

	stateLock sync.Mutex
	// the platform deadline of each granted contract, in grant order
	grants   []Id
	deadline map[Id]time.Time
}

func (self *clockSkewAuthority) platformNow() time.Time {
	return time.Now().Add(time.Duration(self.platformAhead.Load()))
}

func (self *clockSkewAuthority) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
	self.SendControlWithCtx(self.ctx, frames, callback)
}

func (self *clockSkewAuthority) SendControlWithCtx(ctx context.Context, frames []*protocol.Frame, callback OobResultFunction) {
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
		peer := self.peer()
		secret, ok := peer.ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network)
		if !ok {
			panic("clock skew receiver has no provide key")
		}
		platformNow := self.platformNow()
		idTime := platformNow
		if forged := self.forgeNext.Swap(nil); forged != nil {
			idTime = *forged
		}
		contractId := platformClockTestIdAt(idTime)
		deadline := platformNow.Add(self.lifetime)
		expirationTimeUnixMilli := deadline.UnixMilli()
		storedBytes, err := proto.Marshal(&protocol.StoredContract{
			ContractId:                 contractId.Bytes(),
			TransferByteCount:          request.TransferByteCount,
			SourceId:                   self.sourceId.Bytes(),
			DestinationId:              peer.ClientId().Bytes(),
			DestinationClientPublicKey: peer.ClientKeyManager().PublicKey(),
			ExpirationTimeUnixMilli:    &expirationTimeUnixMilli,
		})
		if err != nil {
			panic(err)
		}
		responseBytes, err := proto.Marshal(&protocol.CreateContractResult{Contract: &protocol.Contract{
			StoredContractBytes: storedBytes,
			StoredContractHmac:  SignStoredContract(peer.ContractManager().settings, secret, storedBytes),
			ProvideMode:         protocol.ProvideMode_Network,
		}})
		if err != nil {
			panic(err)
		}
		self.stateLock.Lock()
		self.grants = append(self.grants, contractId)
		self.deadline[contractId] = deadline
		self.stateLock.Unlock()
		responses = append(responses, &protocol.Frame{
			MessageType: protocol.MessageType_TransferCreateContractResult, MessageBytes: responseBytes,
		})
	}
	if callback != nil {
		callback(responses, nil)
	}
}

func (self *clockSkewAuthority) grantCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.grants)
}

// A sender and a receiver on one device clock, sharing its measure of the
// platform's clock as an app's clients do (sdk DeviceLocal), and a platform
// `platformAhead` of them. The wire runs in process.
type clockSkewFixture struct {
	t         *testing.T
	cancel    context.CancelFunc
	clock     *PlatformClock
	authority *clockSkewAuthority
	sender    *Client
	receiver  *Client
	routes    []Route
	pumps     sync.WaitGroup

	stateLock  sync.Mutex
	deliveries map[string]int
	closed     bool
}

func newClockSkewFixture(t *testing.T, platformAhead time.Duration) *clockSkewFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	f := &clockSkewFixture{
		t: t, cancel: cancel, clock: NewPlatformClock(nil), deliveries: map[string]int{},
	}
	settings := func() *ClientSettings {
		value := DefaultClientSettingsWithBufferSize(64)
		value.Log = NewNoopLogger()
		value.ControlPingTimeout = 0
		value.EncryptionSettings.Mode = EncryptionModeOff
		value.ContractManagerSettings.NetworkEventTimeEnableContracts = time.Unix(1, 0)
		value.ContractManagerSettings.NetworkEventTimeChangeHmac = time.Unix(1, 0)
		value.ContractManagerSettings.LegacyCreateContract = false
		value.ContractManagerSettings.ContractQueueExpireTimeout = time.Hour
		value.SendBufferSettings.ContractAheadScale = 0
		value.SendBufferSettings.ContractPrefetchLeadTime = 0
		value.SendBufferSettings.AckTailProbeLimit = 0
		value.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		value.PlatformClock = f.clock
		return value
	}
	senderId, receiverId := NewId(), NewId()
	f.authority = &clockSkewAuthority{
		ctx: ctx, sourceId: senderId, peer: func() *Client { return f.receiver },
		// short, so a test crosses several; the sender's retire margin is a
		// quarter of it
		lifetime: 4 * time.Minute, deadline: map[Id]time.Time{},
	}
	f.authority.platformAhead.Store(int64(platformAhead))
	f.sender = NewClient(ctx, senderId, f.authority, settings())
	f.receiver = NewClient(ctx, receiverId, f.authority, settings())
	for _, client := range []*Client{f.sender, f.receiver} {
		client.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})
	}
	forward, forwardDelivered := make(Route, 64), make(Route, 64)
	reverse, reverseDelivered := make(Route, 64), make(Route, 64)
	f.routes = []Route{forward, forwardDelivered, reverse, reverseDelivered}
	pump := func(input, output Route) {
		defer f.pumps.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case wire := <-input:
				select {
				case output <- wire:
				case <-ctx.Done():
					MessagePoolReturn(wire)
					return
				}
			}
		}
	}
	f.pumps.Add(2)
	go pump(forward, forwardDelivered)
	go pump(reverse, reverseDelivered)
	f.sender.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(receiverId)), []Route{forward})
	f.receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{forwardDelivered})
	f.receiver.RouteManager().UpdateTransport(NewSendClientTransport(DestinationId(senderId)), []Route{reverse})
	f.sender.RouteManager().UpdateTransport(NewReceiveGatewayTransport(), []Route{reverseDelivered})
	f.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			if frame.MessageType != protocol.MessageType_TestSimpleMessage {
				continue
			}
			var message protocol.SimpleMessage
			if err := proto.Unmarshal(frame.MessageBytes, &message); err != nil {
				panic(err)
			}
			f.stateLock.Lock()
			f.deliveries[message.Content]++
			f.stateLock.Unlock()
		}
	})
	return f
}

func (self *clockSkewFixture) close() {
	if self.closed {
		return
	}
	self.closed = true
	self.cancel()
	self.pumps.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, client := range []*Client{self.sender, self.receiver} {
		if err := client.CloseAndWait(ctx); err != nil {
			self.t.Error(err)
		}
	}
	for _, route := range self.routes {
		for len(route) != 0 {
			MessagePoolReturn(<-route)
		}
	}
}

// Sends `content` and waits for its acknowledgement: the device connected.
func (self *clockSkewFixture) send(content string) {
	self.t.Helper()
	ack := make(chan error, 1)
	frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: content})
	if !self.sender.SendWithTimeout(frame, self.receiver.ClientId(), func(err error) { ack <- err }, 5*time.Second) {
		MessagePoolReturn(frame.MessageBytes)
		self.t.Fatalf("%s was not admitted", content)
	}
	select {
	case err := <-ack:
		if err != nil {
			self.t.Fatalf("%s was not delivered: %s (contracts granted %d)", content, err, self.authority.grantCount())
		}
	case <-time.After(30 * time.Second):
		self.t.Fatalf("%s was never acknowledged", content)
	}
	synctest.Wait()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.deliveries[content] != 1 {
		self.t.Fatalf("%s delivered %d times", content, self.deliveries[content])
	}
}

// The contract the sender is sending on.
func (self *clockSkewFixture) sendContractId() Id {
	self.t.Helper()
	sender := self.sender.sendBuffer.lookupSendSequence(sendSequenceId{Destination: self.receiver.ClientId()}, nil)
	if sender == nil || sender.sendContract == nil {
		self.t.Fatal("the sender has no contract")
	}
	return sender.sendContract.contractId
}

// Sends a message every `interval` for `duration`, each acknowledged, and
// checks that none rode a contract at or past the platform's deadline for it:
// the platform and a provider on a right clock refuse such a message. Returns
// how many contracts carried them.
func (self *clockSkewFixture) sendThroughDeadlines(prefix string, duration time.Duration, interval time.Duration) int {
	self.t.Helper()
	contracts := map[Id]bool{}
	for i := 0; time.Duration(i)*interval <= duration; i += 1 {
		if 0 < i {
			time.Sleep(interval)
			synctest.Wait()
		}
		platformSendTime := self.authority.platformNow()
		self.send(fmt.Sprintf("%s-%d", prefix, i))
		contractId := self.sendContractId()
		contracts[contractId] = true
		self.authority.stateLock.Lock()
		deadline := self.authority.deadline[contractId]
		self.authority.stateLock.Unlock()
		if !platformSendTime.Before(deadline) {
			self.t.Fatalf("%s-%d rode contract %s %s past its platform deadline", prefix, i, contractId, platformSendTime.Sub(deadline))
		}
	}
	return len(contracts)
}

// A device 8 hours fast: every contract's deadline is hours in its past. It
// takes the contract, the receiver admits it, the message arrives, and as
// each contract nears the platform's deadline it takes the next. Before, the
// queue dropped every contract as expired and the contract wait timed out
// (the user's "Can't reach URnetwork").
func TestClockSkewFastDeviceGetsContractsAndConnects(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newClockSkewFixture(t, -8*time.Hour)
		defer f.close()
		f.send("fast-opening")
		if n := f.sendThroughDeadlines("fast", 2*f.authority.lifetime, 10*time.Second); n < 3 {
			t.Fatalf("two contract lifetimes were carried by %d contracts", n)
		}
		skew := f.clock.Skew()
		if !skew.Wrong || !skew.Applied || time.Second < absDuration(skew.DeviceAhead-8*time.Hour) {
			t.Fatalf("the device's 8 hours ahead were not measured: %+v", skew)
		}
	})
}

// A device 8 hours slow: every contract's deadline looks 8 hours further
// away than it is. It takes the contract and the message arrives, and it
// retires each contract ahead of the platform's deadline
// (SendBufferSettings.ContractExpirationMargin), which the platform and every
// provider on a right clock enforce. Before, it kept sending on the first
// contract for 8 more hours.
func TestClockSkewSlowDeviceGetsContractsAndConnects(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newClockSkewFixture(t, 8*time.Hour)
		defer f.close()
		f.send("slow-opening")
		if n := f.sendThroughDeadlines("slow", 2*f.authority.lifetime, 10*time.Second); n < 3 {
			t.Fatalf("two contract lifetimes were carried by %d contracts", n)
		}
		skew := f.clock.Skew()
		if !skew.Wrong || !skew.Applied || time.Second < absDuration(skew.DeviceAhead+8*time.Hour) {
			t.Fatalf("the device's 8 hours behind were not measured: %+v", skew)
		}
	})
}

// One forged contract id, claiming a platform time 6 hours off the measured
// one, moves neither the measure nor the contracts' judgment: the device keeps
// taking contracts and connecting. And an id beyond MaxOffset is never
// applied at all.
func TestClockSkewForgedTimestampIsBounded(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newClockSkewFixture(t, -8*time.Hour)
		defer f.close()
		f.send("forged-opening")
		measured := f.clock.Skew()
		// the next contracts the platform mints, one claiming a forged time
		forged := f.authority.platformNow().Add(6 * time.Hour)
		f.authority.forgeNext.Store(&forged)
		if n := f.sendThroughDeadlines("forged", f.authority.lifetime, 10*time.Second); n < 2 {
			t.Fatalf("a contract lifetime was carried by %d contracts", n)
		}
		if f.authority.forgeNext.Load() != nil {
			t.Fatal("the forged contract was never minted")
		}
		after := f.clock.Skew()
		if time.Second < absDuration(after.DeviceAhead-measured.DeviceAhead) {
			t.Fatalf("one forged timestamp moved the measure from %s to %s", measured.DeviceAhead, after.DeviceAhead)
		}
		if d := absDuration(f.clock.Now().Sub(f.authority.platformNow())); time.Second < d {
			t.Fatalf("one forged timestamp moved judgment by %s", d)
		}
	})

	// a first answer forged 3 days off: reported, never applied
	synctest.Test(t, func(t *testing.T) {
		clock := NewPlatformClock(nil)
		sendTime := time.Now()
		clock.Observe(time.Now().Add(72*time.Hour), time.Millisecond, sendTime, time.Now())
		if skew := clock.Skew(); skew.Applied {
			t.Fatalf("an offset beyond MaxOffset was applied: %+v", skew)
		}
		deadline := time.Now().Add(-time.Second).UnixMilli()
		contract := &sequenceContract{expirationTimeUnixMilli: &deadline, platformClock: clock}
		if !contract.expired() {
			t.Fatal("a forged timestamp 3 days ahead revived a contract past its deadline")
		}
	})
}

// A provider on a fast device judges the contracts it is handed on the clock
// it measured from its own control answers (BringYourApi.SetPlatformClock),
// not on a contract's own time. Before, it refused every one.
func TestClockSkewReceiverJudgesOnPlatformTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		platformNow := time.Now().Add(-8 * time.Hour)
		deadline := platformNow.Add(30 * time.Minute).UnixMilli()
		contract := &sequenceContract{expirationTimeUnixMilli: &deadline}
		if !contract.expired() {
			t.Fatal("with no clock, the device clock judges")
		}
		contract.platformClock = NewPlatformClock(nil)
		if !contract.expired() {
			t.Fatal("an unmeasured clock is the device clock")
		}
		sendTime := time.Now()
		contract.platformClock.Observe(platformNow, time.Second, sendTime, time.Now())
		if contract.expired() {
			t.Fatal("a contract 30 minutes inside its platform deadline was refused")
		}
		time.Sleep(31 * time.Minute)
		if !contract.expired() {
			t.Fatal("a contract past its platform deadline was admitted")
		}
	})
}
