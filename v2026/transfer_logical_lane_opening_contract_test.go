// A client's data lanes to one destination open behind the pair's opening
// contract (SendBuffer.logicalLaneOpeningHolds). These tests run a real sender
// and receiver in a synctest bubble with contracts required from time zero,
// signed by an in-memory control service that counts every contract request,
// over a delayed in-memory link, or the cellular suite's model of a slow cell
// link, that can drop chosen Packs.
package connect

import (
	"context"
	"fmt"
	"math"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

// One-way delay of the lane contract link: a 60 ms round trip.
const laneContractOneWay = 30 * time.Millisecond

// Answer delay of the lane contract control service.
const laneContractControlDelay = 50 * time.Millisecond

// One contract request as the lane contract control service saw it.
type laneContractRequest struct {
	destinationId     Id
	companion         bool
	transferByteCount uint64
}

// Counts each contract request, then grants it after the control delay,
// signed for the receiver. Takes the frames, like every OutOfBandControl.
type laneContractOob struct {
	ctx      context.Context
	granting *grantingClientOob
	// how long the answer to a request takes: whether it asks for an opening
	// contract, and how many of its kind there were, itself included; negative
	// is never, nil the control delay
	answerDelay func(opening bool, count int) time.Duration
	// the size of an opening contract
	openingByteCount ByteCount

	stateLock sync.Mutex
	requests  []laneContractRequest
}

func (self *laneContractOob) SendControl(frames []*protocol.Frame, callback func([]*protocol.Frame, error)) {
	delay := laneContractControlDelay
	for _, frame := range frames {
		message, err := FromFrame(frame)
		if err != nil {
			continue
		}
		if create, ok := message.(*protocol.CreateContract); ok {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.requests = append(self.requests, laneContractRequest{
					destinationId:     RequireIdFromBytes(create.DestinationId),
					companion:         create.Companion,
					transferByteCount: create.TransferByteCount,
				})
			}()
			if self.answerDelay != nil {
				destinationId := RequireIdFromBytes(create.DestinationId)
				openingCount := self.openingRequestCount(destinationId, self.openingByteCount)
				if create.TransferByteCount == uint64(self.openingByteCount) {
					delay = self.answerDelay(true, openingCount)
				} else {
					delay = self.answerDelay(false, self.requestCount(destinationId)-openingCount)
				}
			}
		}
	}
	go func() {
		if delay < 0 {
			<-self.ctx.Done()
		}
		select {
		case <-self.ctx.Done():
			for _, frame := range frames {
				MessagePoolReturn(frame.MessageBytes)
			}
			if callback != nil {
				callback(nil, self.ctx.Err())
			}
			return
		case <-time.After(delay):
		}
		self.granting.SendControl(frames, callback)
	}()
}

// How many requests for `destinationId` asked for an opening contract: a
// regular contract at the first size of the ramp.
func (self *laneContractOob) openingRequestCount(destinationId Id, openingByteCount ByteCount) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for _, request := range self.requests {
		if request.destinationId == destinationId && !request.companion &&
			request.transferByteCount == uint64(openingByteCount) {
			count += 1
		}
	}
	return count
}

func (self *laneContractOob) requestCount(destinationId Id) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for _, request := range self.requests {
		if request.destinationId == destinationId {
			count += 1
		}
	}
	return count
}

// A five-tuple flow from documentation addresses.
func laneContractFlowKey(sourcePort int) sendSchedulingKey {
	return ipSendSchedulingKey(&IpPath{
		Version:         4,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.IPv4(192, 0, 2, 17),
		SourcePort:      sourcePort,
		DestinationIp:   net.IPv4(198, 51, 100, 23),
		DestinationPort: 443,
	})
}

// The first flow key, from `fromPort`, that hashes to `lane` of eight.
func laneContractFlowKeyForLane(t *testing.T, lane uint32, fromPort int) sendSchedulingKey {
	t.Helper()
	for port := fromPort; port < 65000; port++ {
		key := laneContractFlowKey(port)
		if key.logicalLaneForCount(maxLogicalDataLaneCount) == lane {
			return key
		}
	}
	t.Fatalf("no flow key for lane %d", lane)
	return sendSchedulingKey{}
}

type laneContractReceived struct {
	content string
	lane    uint32
}

type laneContractAck struct {
	content string
	err     error
}

// A sender and a receiver joined by a delayed link, with contracts required
// and data lanes enabled on both. Built and closed inside one bubble.
type laneContractPair struct {
	t        *testing.T
	ctx      context.Context
	cancel   context.CancelFunc
	oob      *laneContractOob
	sender   *Client
	receiver *Client
	links    sync.WaitGroup
	received chan laneContractReceived
	acks     chan laneContractAck
	// the sender's opening contract size
	openingByteCount ByteCount
}

type laneContractPairSettings struct {
	// called with each sender->receiver Pack; true drops it
	drop func(pack *protocol.Pack) bool
	// carries the frames both ways as an h1 stream over this link profile
	// (cellular_link_model_test.go), drawing from `seed`, instead of the fixed
	// delay; nil keeps the delay
	cellular *cellularLinkProfile
	seed     uint64
	// the sender's opening contract size; zero keeps the default
	openingByteCount ByteCount
	// the sender's settings, after the pair's own
	senderSettings func(settings *ClientSettings)
	// laneContractOob.answerDelay
	answerDelay func(opening bool, count int) time.Duration
}

func newLaneContractPair(t *testing.T, pairSettings laneContractPairSettings) *laneContractPair {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	newSettings := func() *ClientSettings {
		settings := DefaultClientSettingsWithBufferSize(64)
		settings.Log = NewNoopLogger()
		settings.ControlPingTimeout = 0
		settings.ContractManagerSettings = DefaultContractManagerSettingsNoNetworkEvents()
		settings.SendBufferSettings.LogicalDataLaneCount = maxLogicalDataLaneCount
		settings.SendBufferSettings.backendDegradedForTest = func() bool { return false }
		applyTestEncryptionSettings(settings, encryptionModeOff)
		return settings
	}
	senderSettings := newSettings()
	if 0 < pairSettings.openingByteCount {
		senderSettings.ContractManagerSettings.InitialContractTransferByteCount = pairSettings.openingByteCount
	}
	if pairSettings.senderSettings != nil {
		pairSettings.senderSettings(senderSettings)
	}

	senderId := NewId()
	receiverId := NewId()
	var receiver *Client
	oob := &laneContractOob{
		ctx: ctx,
		granting: &grantingClientOob{
			sourceId: senderId,
			settings: DefaultContractManagerSettingsNoNetworkEvents(),
			destSecretKey: func(destinationId Id) ([]byte, bool) {
				if destinationId != receiverId {
					return nil, false
				}
				return receiver.ContractManager().GetProvideSecretKey(protocol.ProvideMode_Network)
			},
		},
	}
	sender := NewClient(ctx, senderId, oob, senderSettings)
	receiver = NewClient(ctx, receiverId, NewNoContractClientOob(), newSettings())
	receiver.ContractManager().SetProvideModes(map[protocol.ProvideMode]bool{protocol.ProvideMode_Network: true})

	pair := &laneContractPair{
		t:                t,
		ctx:              ctx,
		cancel:           cancel,
		oob:              oob,
		sender:           sender,
		receiver:         receiver,
		received:         make(chan laneContractReceived, 1024),
		acks:             make(chan laneContractAck, 1024),
		openingByteCount: sender.ContractManager().contractByteCount(ContractKey{Destination: DestinationId(receiverId)}, 0, 0),
	}
	oob.openingByteCount, oob.answerDelay = pair.openingByteCount, pairSettings.answerDelay

	senderOut := make(chan []byte)
	receiverIn := make(chan []byte)
	receiverOut := make(chan []byte)
	senderIn := make(chan []byte)
	sender.RouteManager().UpdateTransport(NewSendGatewayTransportWithType(TransportTypeH1), []Route{senderOut})
	sender.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{senderIn})
	receiver.RouteManager().UpdateTransport(NewSendGatewayTransportWithType(TransportTypeH1), []Route{receiverOut})
	receiver.RouteManager().UpdateTransport(NewReceiveGatewayTransportWithType(TransportTypeH1), []Route{receiverIn})

	var link *cellularLink
	if pairSettings.cellular != nil {
		link = newCellularLink(ctx, *pairSettings.cellular, pairSettings.seed)
	}
	relay := func(up bool, in <-chan []byte, out chan<- []byte) {
		if link != nil {
			link.relayFrames(ctx, "lanes", up, in, out)
			return
		}
		runFreshRouteDelayLine(ctx, laneContractOneWay, in, out)
	}

	conditioned := make(chan []byte)
	pair.links.Add(4)
	go func() {
		defer pair.links.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case wire := <-senderOut:
				if pairSettings.drop != nil {
					var frame protocol.TransferFrame
					if err := proto.Unmarshal(wire, &frame); err == nil && frame.Pack != nil && pairSettings.drop(frame.Pack) {
						MessagePoolReturn(wire)
						continue
					}
				}
				select {
				case <-ctx.Done():
					MessagePoolReturn(wire)
					return
				case conditioned <- wire:
				}
			}
		}
	}()
	go func() {
		defer pair.links.Done()
		relay(true, conditioned, receiverIn)
	}()
	go func() {
		defer pair.links.Done()
		relay(false, receiverOut, senderIn)
	}()
	// the sender's own return path is unused; drain anything addressed back
	go func() {
		defer pair.links.Done()
		<-ctx.Done()
	}()

	receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, peer Peer) {
		for _, frame := range frames {
			message, err := FromFrame(frame)
			if err != nil {
				continue
			}
			simple, ok := message.(*protocol.SimpleMessage)
			if !ok {
				continue
			}
			select {
			case pair.received <- laneContractReceived{content: strings.TrimRight(simple.Content, "\x00"), lane: peer.TransferKey.LogicalLane}:
			default:
			}
		}
	})
	return pair
}

// Queues one message of `content` on the flow `key`.
func (self *laneContractPair) send(content string, key sendSchedulingKey) {
	self.t.Helper()
	frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: content})
	if !self.sender.SendWithTimeout(
		frame,
		self.receiver.ClientId(),
		func(err error) {
			select {
			case self.acks <- laneContractAck{content: content, err: err}:
			default:
			}
		},
		-1,
		sendSchedulingKeyOption{key: key},
	) {
		MessagePoolReturn(frame.MessageBytes)
		self.t.Fatalf("send %q was not admitted", content)
	}
}

// Waits for `count` acknowledgements, each without an error.
func (self *laneContractPair) waitForAcks(count int, timeout time.Duration) {
	self.t.Helper()
	deadline := time.After(timeout)
	for range count {
		select {
		case ack := <-self.acks:
			if ack.err != nil {
				self.t.Fatalf("ack %q = %v", ack.content, ack.err)
			}
		case <-deadline:
			self.t.Fatalf("timed out waiting for %d acks", count)
		}
	}
}

// The lane each received message arrived on, by content.
func (self *laneContractPair) receivedLanes() map[string]uint32 {
	lanes := map[string]uint32{}
	for {
		select {
		case received := <-self.received:
			lanes[received.content] = received.lane
		default:
			return lanes
		}
	}
}

func (self *laneContractPair) close() {
	self.cancel()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer closeCancel()
	if err := self.sender.CloseAndWait(closeCtx); err != nil {
		self.t.Errorf("close sender: %v", err)
	}
	if err := self.receiver.CloseAndWait(closeCtx); err != nil {
		self.t.Errorf("close receiver: %v", err)
	}
	self.links.Wait()
	// the bubble's remaining contract answers and delay lines finish here
	time.Sleep(time.Minute)
	synctest.Wait()
}

// Parallel flows to one destination share its opening contract. With data
// lanes on, each flow hashed onto its own lane, each lane was its own send
// sequence, and each sequence requested its own opening contract the moment
// its first Pack arrived: a page's six connections to an exit opened six or
// seven 1 MiB contracts at the same instant, each carrying a SYN or a TLS
// hello (Main, 12-16: 36% of hosted window contracts opened inside 50 ms of
// a sibling to the same provider). The pair now holds one opening contract;
// its data lanes wait behind it.
func TestParallelFlowsHoldOneOpeningContractPerPair(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		pair := newLaneContractPair(t, laneContractPairSettings{})
		defer pair.close()
		receiverId := pair.receiver.ClientId()

		// lane zero opens the pair and learns that the receiver reads lanes
		pair.send("bootstrap", laneContractFlowKeyForLane(t, 1, 40000))
		pair.waitForAcks(1, 10*time.Second)
		if got := pair.oob.openingRequestCount(receiverId, pair.openingByteCount); got != 1 {
			t.Fatalf("bootstrap opening contract requests = %d, want 1", got)
		}

		// eight new flows at once, one hashed onto each data lane
		var wg sync.WaitGroup
		for lane := uint32(1); lane <= maxLogicalDataLaneCount; lane++ {
			key := laneContractFlowKeyForLane(t, lane, 41000+int(lane)*100)
			wg.Add(1)
			go func() {
				defer wg.Done()
				pair.send(fmt.Sprintf("flow %d", lane), key)
			}()
		}
		wg.Wait()
		pair.waitForAcks(maxLogicalDataLaneCount, 10*time.Second)
		time.Sleep(5 * time.Second)
		synctest.Wait()

		if got := pair.oob.openingRequestCount(receiverId, pair.openingByteCount); got != 1 {
			t.Fatalf("opening contract requests for one pair = %d, want 1 (requests %d)", got, pair.oob.requestCount(receiverId))
		}
		lanes := pair.receivedLanes()
		for lane := uint32(1); lane <= maxLogicalDataLaneCount; lane++ {
			content := fmt.Sprintf("flow %d", lane)
			if got, ok := lanes[content]; !ok || got != 0 {
				t.Fatalf("%q received=%t on lane %d, want lane zero behind the opening contract", content, ok, got)
			}
		}
	})
}

// Sends `count` messages of `size` bytes on each of `keys`, all at once, and
// returns the virtual time until every one is acknowledged.
func (self *laneContractPair) sendAll(name string, keys []sendSchedulingKey, count int, size int) time.Duration {
	self.t.Helper()
	start := time.Now()
	var wg sync.WaitGroup
	for i, key := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range count {
				content := fmt.Sprintf("%s %d %d ", name, i, j)
				if len(content) < size {
					content += string(make([]byte, size-len(content)))
				}
				self.send(content, key)
			}
		}()
	}
	wg.Wait()
	self.waitForAcks(len(keys)*count, 10*time.Minute)
	return time.Since(start)
}

// The lanes each of `contents` arrived on.
func requireLaneContractLanes(t *testing.T, lanes map[string]uint32, contents []string, laneZero bool) {
	t.Helper()
	for _, content := range contents {
		lane, ok := lanes[content]
		if !ok {
			t.Fatalf("%q was not received", content)
		}
		if laneZero != (lane == 0) {
			t.Fatalf("%q arrived on lane %d, want lane zero=%t", content, lane, laneZero)
		}
	}
}

// One new flow on each data lane, at once, from `fromPort`. Returns the
// contents sent.
func (self *laneContractPair) sendFlowPerLane(name string, fromPort int) []string {
	self.t.Helper()
	contents := []string{}
	var wg sync.WaitGroup
	for lane := uint32(1); lane <= maxLogicalDataLaneCount; lane++ {
		content := fmt.Sprintf("%s %d", name, lane)
		contents = append(contents, content)
		key := laneContractFlowKeyForLane(self.t, lane, fromPort+int(lane)*100)
		wg.Add(1)
		go func() {
			defer wg.Done()
			self.send(content, key)
		}()
	}
	wg.Wait()
	self.waitForAcks(len(contents), 10*time.Second)
	return contents
}

// A pair whose lane zero carries a transfer's worth opens its lanes: later
// flows take their own lanes, each with its own opening contract.
func TestLogicalLanesOpenOnceLaneZeroCarriesATransfer(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		pair := newLaneContractPair(t, laneContractPairSettings{})
		defer pair.close()
		receiverId := pair.receiver.ClientId()

		mark := DefaultSendBufferSettings().LogicalLaneOpenByteCount
		pair.send("bootstrap", laneContractFlowKeyForLane(t, 1, 40000))
		pair.waitForAcks(1, 10*time.Second)
		// one flow offers the mark on lane zero, which opens its own lane; once
		// that has its contract the flow's Packs take it
		transferCount := int(mark/(8*1024)) + 2
		transferKey := laneContractFlowKeyForLane(t, 2, 40000)
		pair.sendAll("transfer", []sendSchedulingKey{transferKey}, transferCount, 8*1024)
		pair.send("transferred", transferKey)
		pair.waitForAcks(1, 10*time.Second)
		lanes := pair.receivedLanes()
		requireLaneContractLanes(t, lanes, []string{"bootstrap", "transfer 0 0 ", fmt.Sprintf("transfer 0 %d ", transferCount-1)}, true)
		requireLaneContractLanes(t, lanes, []string{"transferred"}, false)
		if got := pair.oob.openingRequestCount(receiverId, pair.openingByteCount); got != 2 {
			t.Fatalf("opening contract requests once lane zero carried a transfer = %d, want 2", got)
		}

		pair.sendFlowPerLane("first", 42000)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		pair.receivedLanes()
		contents := pair.sendFlowPerLane("after", 42000)
		requireLaneContractLanes(t, pair.receivedLanes(), contents, false)
		if got := pair.oob.openingRequestCount(receiverId, pair.openingByteCount); got != 1+maxLogicalDataLaneCount {
			t.Fatalf("opening contract requests after the lanes open = %d, want %d", got, 1+maxLogicalDataLaneCount)
		}
	})
}

// A Pack lane zero loses opens the lanes: the flows behind it waited for its
// resend, which is what lanes prevent.
func TestLogicalLanesOpenOnLaneZeroLossResend(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		var dropLock sync.Mutex
		dropped := false
		pair := newLaneContractPair(t, laneContractPairSettings{
			drop: func(pack *protocol.Pack) bool {
				for _, frame := range pack.Frames {
					if frame.MessageType != protocol.MessageType_TestSimpleMessage {
						continue
					}
					message, err := FromFrame(frame)
					if err != nil {
						continue
					}
					if message.(*protocol.SimpleMessage).Content != "lost" {
						continue
					}
					dropLock.Lock()
					defer dropLock.Unlock()
					if !dropped {
						dropped = true
						return true
					}
				}
				return false
			},
		})
		defer pair.close()

		pair.send("bootstrap", laneContractFlowKeyForLane(t, 1, 40000))
		pair.waitForAcks(1, 10*time.Second)
		pair.send("lost", laneContractFlowKeyForLane(t, 2, 40000))
		pair.waitForAcks(1, time.Minute)
		dropLock.Lock()
		wasDropped := dropped
		dropLock.Unlock()
		if !wasDropped {
			t.Fatal("the link never dropped the lane-zero Pack")
		}
		requireLaneContractLanes(t, pair.receivedLanes(), []string{"bootstrap", "lost"}, true)

		pair.sendFlowPerLane("first", 42000)
		time.Sleep(time.Second)
		pair.receivedLanes()
		contents := pair.sendFlowPerLane("after", 42000)
		requireLaneContractLanes(t, pair.receivedLanes(), contents, false)
	})
}

// The first Pack of a pair is written again, on a slow link or after a loss, before any
// other flow has come. None waited for it that a lane of its own would have spared the
// wait, so a page's flows still ride lane zero's opening contract.
func TestLogicalLanesStayClosedAfterTheFirstPackIsWrittenAgain(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		var dropped atomic.Bool
		pair := newLaneContractPair(t, laneContractPairSettings{
			drop: func(pack *protocol.Pack) bool {
				return slices.ContainsFunc(pack.Frames, func(frame *protocol.Frame) bool {
					return frame.MessageType == protocol.MessageType_TestSimpleMessage
				}) && !dropped.Swap(true)
			},
		})
		defer pair.close()

		pair.send("bootstrap", laneContractFlowKeyForLane(t, 1, 40000))
		pair.waitForAcks(1, time.Minute)
		if laneContractResendCount(pair.sender) == 0 {
			t.Fatal("premise: the first Pack was not written again")
		}
		requireLaneContractLanes(t, pair.receivedLanes(), []string{"bootstrap"}, true)

		contents := pair.sendFlowPerLane("page", 42000)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		requireLaneContractLanes(t, pair.receivedLanes(), contents, true)
		if got := pair.oob.openingRequestCount(pair.receiver.ClientId(), pair.openingByteCount); got != 1 {
			t.Fatalf("opening contract requests = %d, want 1", got)
		}
	})
}

// A pair that takes no contract has nothing to hold: its flows take their
// lanes as soon as the receiver's capability arrives, as before the hold.
func TestLogicalLanesOpenAtOnceWithoutContracts(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		pair := newLaneContractPair(t, laneContractPairSettings{})
		defer pair.close()
		pair.sender.ContractManager().AddNoContractPeer(pair.receiver.ClientId())
		pair.receiver.ContractManager().AddNoContractPeer(pair.sender.ClientId())

		pair.send("bootstrap", laneContractFlowKeyForLane(t, 1, 40000))
		pair.waitForAcks(1, 10*time.Second)
		contents := pair.sendFlowPerLane("flow", 41000)
		requireLaneContractLanes(t, pair.receivedLanes(), contents, false)
		if got := pair.oob.requestCount(pair.receiver.ClientId()); got != 0 {
			t.Fatalf("contract requests = %d, want none", got)
		}
	})
}

// The writes a client made again: timeout resends and every recovery kind.
func laneContractResendCount(client *Client) uint64 {
	return client.timeoutResendWriteCount.Load() +
		client.selectiveGapWriteCount.Load() +
		client.carrierChangeWriteCount.Load() +
		client.ackTailProbeWriteCount.Load() +
		client.cumulativeProbeWriteCount.Load() +
		client.missingContractWriteCount.Load() +
		client.sendEvictionResendCount.Load()
}

// One arm of a hold comparison over its rounds: the virtual time until each
// round's workload was acknowledged, the most opening contract requests a
// round made, the most a round without a resend made and how many such rounds
// there were, the requests in all, and the sender's writes again and the Packs
// the link dropped on purpose, over all rounds.
type laneContractArm struct {
	samples       []time.Duration
	openings      int
	quietOpenings int
	quietRounds   int
	openingsTotal int
	resends       uint64
	drops         int64
}

func (self *laneContractArm) mean() time.Duration {
	var sum time.Duration
	for _, sample := range self.samples {
		sum += sample
	}
	return sum / time.Duration(len(self.samples))
}

func (self *laneContractArm) median() time.Duration {
	sorted := slices.Clone(self.samples)
	slices.Sort(sorted)
	return sorted[len(sorted)/2]
}

// The standard error of the mean, in nanoseconds.
func (self *laneContractArm) standardError() float64 {
	if len(self.samples) < 2 {
		return 0
	}
	mean := float64(self.mean())
	sum := 0.0
	for _, sample := range self.samples {
		sum += (float64(sample) - mean) * (float64(sample) - mean)
	}
	return math.Sqrt(sum / float64(len(self.samples)-1) / float64(len(self.samples)))
}

func (self *laneContractArm) String() string {
	return fmt.Sprintf(
		"mean %s ± %s, median %s over %d rounds (opening contracts: %d at most, %d at most in the %d rounds without a resend, %d in all; %d resends, %d dropped)",
		self.mean().Round(time.Millisecond), time.Duration(self.standardError()).Round(time.Millisecond),
		self.median().Round(time.Millisecond), len(self.samples), self.openings, self.quietOpenings, self.quietRounds,
		self.openingsTotal, self.resends, self.drops,
	)
}

// Whether the hold arm is slower than the no-hold arm by more than `margin`
// beyond the rounds' noise: its mean exceeds no hold's by more than `margin`
// and two standard errors of the difference. Completion times jump by
// resend intervals (RttMinResendInterval) in both arms, so one round says
// little; the means of many rounds do.
func laneContractHoldSlower(held *laneContractArm, open *laneContractArm, margin time.Duration) bool {
	difference := float64(held.mean() - open.mean())
	noise := 2 * math.Sqrt(held.standardError()*held.standardError()+open.standardError()*open.standardError())
	return float64(margin) < difference-noise
}

// The hold against no hold (LogicalLaneOpenByteCount 0, the behaviour before
// it) for one workload over `rounds` rounds, the arms alternating, each round
// of each arm in its own bubble on a pair built from `pairSettings` (a cellular
// link draws from the round's seed) and its drop factory `drop`, nil for none.
func laneContractHoldArms(
	t *testing.T,
	pairSettings laneContractPairSettings,
	drop func() func(pack *protocol.Pack) bool,
	rounds int,
	workload func(pair *laneContractPair) time.Duration,
) (held *laneContractArm, open *laneContractArm) {
	t.Helper()
	held = &laneContractArm{}
	open = &laneContractArm{}
	for round := range rounds {
		for _, arm := range []*laneContractArm{held, open} {
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				roundSettings := pairSettings
				roundSettings.seed = uint64(round) + 1
				var drops atomic.Int64
				if drop != nil {
					roundDrop := drop()
					roundSettings.drop = func(pack *protocol.Pack) bool {
						if roundDrop(pack) {
							drops.Add(1)
							return true
						}
						return false
					}
				}
				if arm == open {
					roundSettings.senderSettings = func(settings *ClientSettings) {
						settings.SendBufferSettings.LogicalLaneOpenByteCount = 0
					}
				}
				pair := newLaneContractPair(t, roundSettings)
				defer pair.close()
				pair.send("bootstrap", laneContractFlowKeyForLane(t, 1, 40000))
				pair.waitForAcks(1, time.Minute)
				resendsBefore := laneContractResendCount(pair.sender)
				arm.samples = append(arm.samples, workload(pair))
				openings := pair.oob.openingRequestCount(pair.receiver.ClientId(), pair.openingByteCount)
				arm.openings = max(arm.openings, openings)
				arm.openingsTotal += openings
				resends := laneContractResendCount(pair.sender) - resendsBefore
				arm.resends += resends
				if resends == 0 {
					arm.quietOpenings = max(arm.quietOpenings, openings)
					arm.quietRounds += 1
				}
				arm.drops += drops.Load()
			})
		}
	}
	return
}

// A clean broadband link, the control for the slow ones: a 60 ms round trip
// with little jitter, no loss, 20 Mbit/s up. Its stream has a congestion
// window, as the comparison's bulk is larger than the link's queue.
func laneContractBroadband() cellularLinkProfile {
	return cellularLinkProfile{
		name:              "broadband",
		rtt:               60 * time.Millisecond,
		rttJitter:         10 * time.Millisecond,
		downBitsPerSecond: 50 * 1000 * 1000,
		upBitsPerSecond:   20 * 1000 * 1000,
		mtu:               1500,
		queue:             500 * time.Millisecond,
		congestionWindow:  true,
	}
}

// Four flows of `count` messages of 8 KiB each, at once.
func laneContractBulk(t *testing.T, count int) func(pair *laneContractPair) time.Duration {
	return func(pair *laneContractPair) time.Duration {
		keys := []sendSchedulingKey{}
		for lane := uint32(1); lane <= 4; lane++ {
			keys = append(keys, laneContractFlowKeyForLane(t, lane, 50000))
		}
		return pair.sendAll("bulk", keys, count, 8*1024)
	}
}

// Eight flows, one per data lane, each a 1 KB request and two short follow-ups:
// a page's connections.
func laneContractLight(t *testing.T) func(pair *laneContractPair) time.Duration {
	return func(pair *laneContractPair) time.Duration {
		keys := []sendSchedulingKey{}
		for lane := uint32(1); lane <= maxLogicalDataLaneCount; lane++ {
			keys = append(keys, laneContractFlowKeyForLane(t, lane, 51000))
		}
		return pair.sendAll("light", keys, 3, 1024)
	}
}

// Drops every `period`th Pack of the sender's first transmissions of messages.
func laneContractPeriodicDrop(period int) func() func(pack *protocol.Pack) bool {
	return func() func(pack *protocol.Pack) bool {
		var dropLock sync.Mutex
		seen := map[string]bool{}
		count := 0
		return func(pack *protocol.Pack) bool {
			for _, frame := range pack.Frames {
				if frame.MessageType != protocol.MessageType_TestSimpleMessage {
					continue
				}
				message, err := FromFrame(frame)
				if err != nil {
					continue
				}
				content := message.(*protocol.SimpleMessage).Content
				dropLock.Lock()
				first := !seen[content]
				seen[content] = true
				drop := false
				if first {
					count += 1
					drop = count%period == 0
				}
				dropLock.Unlock()
				if drop {
					return true
				}
			}
			return false
		}
	}
}

// The links of the hold comparisons that are not cellular: a datagram
// carrier's fixed delay, clean and with Packs lost to the transfer, and a
// clean h1 stream.
func laneContractComparisonLinks(lossPeriod int) []struct {
	name         string
	pairSettings laneContractPairSettings
	drop         func() func(pack *protocol.Pack) bool
} {
	broadband := laneContractBroadband()
	return []struct {
		name         string
		pairSettings laneContractPairSettings
		drop         func() func(pack *protocol.Pack) bool
	}{
		{name: "datagram clean"},
		{name: fmt.Sprintf("datagram lossy 1 in %d", lossPeriod), drop: laneContractPeriodicDrop(lossPeriod)},
		{name: "h1 broadband", pairSettings: laneContractPairSettings{cellular: &broadband}},
	}
}

// Bulk flows finish as fast with the hold as without it, on a clean link and on
// a lossy one: lane zero carries the transfer's mark within the first round
// trips, or loses a Pack, and the lanes open.
func TestLogicalLaneOpeningHoldKeepsBulkThroughput(t *testing.T) {
	for _, c := range laneContractComparisonLinks(25) {
		// four flows of 512 KiB each
		held, open := laneContractHoldArms(t, c.pairSettings, c.drop, 24, laneContractBulk(t, 64))
		t.Logf("%s bulk 4x512KiB: hold %s; no hold %s", c.name, held, open)
		if c.drop != nil && (held.drops == 0 || open.drops == 0) {
			t.Errorf("%s bulk: the link dropped nothing (hold %d, no hold %d)", c.name, held.drops, open.drops)
		}
		if laneContractHoldSlower(held, open, open.mean()/20+2*laneContractOneWay) {
			t.Errorf("%s bulk: hold mean %s, more than 5%% over no hold %s beyond the noise", c.name, held.mean(), open.mean())
		}
	}
}

// A page's flows under the hold open one contract in every round in which lane
// zero wrote nothing again, and fewer in all than without the hold. A loss
// resend on lane zero opens the lanes (TestLogicalLanesOpenOnLaneZeroLossResend),
// which on a very poor link happens before some rounds' flows have all started.
func requireLaneContractLightOpenings(t *testing.T, name string, held *laneContractArm, open *laneContractArm) {
	t.Helper()
	if 0 < held.quietRounds && held.quietOpenings != 1 {
		t.Errorf("%s light: hold opened %d opening contracts in a round without a resend, want 1", name, held.quietOpenings)
	}
	if open.openingsTotal <= held.openingsTotal {
		t.Errorf("%s light: hold opened %d opening contracts in all, no hold %d", name, held.openingsTotal, open.openingsTotal)
	}
}

// Light parallel flows, a page's connections, finish as fast with the hold as
// without it and open one contract instead of one per lane.
func TestLogicalLaneOpeningHoldKeepsLightFlowLatency(t *testing.T) {
	for _, c := range laneContractComparisonLinks(10) {
		held, open := laneContractHoldArms(t, c.pairSettings, c.drop, 8, laneContractLight(t))
		t.Logf("%s light 8x3: hold %s; no hold %s", c.name, held, open)
		if c.drop != nil && (held.drops == 0 || open.drops == 0) {
			t.Errorf("%s light: the link dropped nothing (hold %d, no hold %d)", c.name, held.drops, open.drops)
		}
		if laneContractHoldSlower(held, open, open.mean()/20+2*laneContractOneWay) {
			t.Errorf("%s light: hold mean %s, more than 5%% over no hold %s beyond the noise", c.name, held.mean(), open.mean())
		}
		requireLaneContractLightOpenings(t, c.name, held, open)
	}
}

// The same comparison over the cellular suite's slow links (poor LTE and very
// poor, cellular_link_model_test.go), carried as a hosted device's h1 stream:
// the hold costs a page's flows and a transfer past the mark no time on a slow,
// lossy cell link, and the page still opens one contract. The transfer crosses
// the mark and is larger than what poor LTE's radio queue holds, so the stream
// has a congestion window (cellularLinkProfile).
func TestCellularLogicalLaneOpeningHoldKeepsThroughputAndLatency(t *testing.T) {
	for _, profile := range cellularProfiles() {
		profile.congestionWindow = true
		pairSettings := laneContractPairSettings{cellular: &profile}
		for _, c := range []struct {
			name     string
			workload func(pair *laneContractPair) time.Duration
			light    bool
		}{
			{name: "light 8x3", workload: laneContractLight(t), light: true},
			{name: "transfer 4x32KiB", workload: laneContractBulk(t, 4)},
		} {
			held, open := laneContractHoldArms(t, pairSettings, nil, 16, c.workload)
			t.Logf("%s %s: hold %s; no hold %s", profile.name, c.name, held, open)
			if laneContractHoldSlower(held, open, open.mean()/20+profile.rtt+profile.rttJitter) {
				t.Errorf("%s %s: hold mean %s, more than 5%% and a round trip over no hold %s beyond the noise", profile.name, c.name, held.mean(), open.mean())
			}
			if c.light {
				requireLaneContractLightOpenings(t, profile.name, held, open)
			}
		}
	}
}
