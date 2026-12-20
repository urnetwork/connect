package connect

// ip_remote_multi_client_send_hole_test.go -- an exit that holds one of the
// device's send sequences behind a hole while it keeps acknowledging the rest
// (transfer_send_hole.go, ip_remote_multi_client_exit_stall.go).
//
// The shape of the Android phone storms of 2026-12-16/17 (MEMSTEADY, Pixel): a
// window client's timeout resends to one exit climbed for over a minute while
// that exit kept acknowledging other sends and kept sending to the device, and
// the window kept the exit in its offer. Here the device's frames to the exit
// lose one data Pack of one data lane and every retransmission of it: the exit
// holds and acknowledges that lane's later Packs, and it acknowledges another
// lane's traffic throughout, so every per-exit clock keeps restarting.
//
// The window tests run a real multi client over in-process providers (the
// rerace harness) in synctest time. Every id, address and credential is
// synthetic.

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The data lanes of the test window clients, as a phone's H1 window clients
// run them (sdk mobileH1LogicalDataLaneCount).
const sendHoleTestLaneCount = 8

// Gives a window client its data lanes.
func sendHoleTestLanes(settings *ClientSettings) {
	settings.SendBufferSettings.LogicalDataLaneCount = sendHoleTestLaneCount
}

// The data lane a flow's Packs ride once its exit advertises lanes.
func sendHoleTestLane(path *IpPath) uint32 {
	return ipSendSchedulingKey(path).logicalLaneForCount(sendHoleTestLaneCount)
}

// A flow to the same destination as path whose Packs ride another data lane.
func sendHoleOtherLaneFlow(t *testing.T, path *IpPath, firstSourcePort int) *IpPath {
	t.Helper()
	for sourcePort := firstSourcePort; sourcePort < firstSourcePort+64; sourcePort += 1 {
		other := exitStallFlow(1, sourcePort, path.DestinationPort)
		other.DestinationIp = path.DestinationIp
		if sendHoleTestLane(other) != sendHoleTestLane(path) {
			return other
		}
	}
	t.Fatal("no flow on another lane")
	return nil
}

// The identity of one device Pack that carries the target flow's data, false
// for anything else: acknowledgements, controls, and Packs of other flows.
func sendHolePackKey(frameBytes []byte, target *IpPath) (exitStallPackKey, bool) {
	var transfer protocol.TransferFrame
	if ProtoUnmarshal(frameBytes, &transfer) != nil {
		return exitStallPackKey{}, false
	}
	pack := transfer.Pack
	if pack == nil && transfer.Frame != nil && transfer.Frame.MessageType == protocol.MessageType_TransferPack {
		pack = &protocol.Pack{}
		if ProtoUnmarshal(transfer.Frame.MessageBytes, pack) != nil {
			return exitStallPackKey{}, false
		}
	}
	if pack == nil || pack.Nack {
		return exitStallPackKey{}, false
	}
	data := false
	for _, frame := range pack.Frames {
		if frame == nil || frame.MessageType != protocol.MessageType_IpIpPacketToProvider {
			continue
		}
		packet, err := ipPacketToProviderBytes(frame)
		if err != nil {
			continue
		}
		path, payload, err := ParseIpPathWithPayload(packet)
		if err == nil && reraceSameFlow(path, target) && 0 < len(payload) {
			data = true
		}
	}
	if !data {
		return exitStallPackKey{}, false
	}
	sequenceId, err := IdFromBytes(pack.SequenceId)
	if err != nil {
		return exitStallPackKey{}, false
	}
	return exitStallPackKey{
		sequenceId:     sequenceId,
		logicalLane:    pack.LogicalLane,
		sequenceNumber: pack.SequenceNumber,
	}, true
}

// The hole of the storms, in the device's direction: while armed, the first
// data Pack of the target flow the device sends is dropped, and so is every
// retransmission of it (retransmissions only, when once is set: one loss the
// next resend repairs), while every other frame passes in order. Disarmed,
// the next retransmission passes and fills the hole. Safe for concurrent use;
// one relay goroutine runs per source client.
type sendHoleRelay struct {
	once bool

	stateLock sync.Mutex
	target    *IpPath
	armed     bool
	key       exitStallPackKey
	keySet    bool
	dropCount int
	// closed when a transmission of the dropped Pack passes
	filled     chan struct{}
	filledOnce sync.Once
}

// An unarmed relay that passes every frame.
func newSendHoleRelay(once bool) *sendHoleRelay {
	return &sendHoleRelay{
		once:   once,
		filled: make(chan struct{}),
	}
}

// Drops the target flow's next data Pack, and its retransmissions.
func (self *sendHoleRelay) arm(target *IpPath) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.target = target
	self.armed = true
}

// Lets the dropped Pack's next retransmission through.
func (self *sendHoleRelay) disarm() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.armed = false
}

// How many transmissions of the chosen Pack were dropped.
func (self *sendHoleRelay) drops() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.dropCount
}

// Whether to drop one frame.
func (self *sendHoleRelay) drop(frameBytes []byte) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.target == nil {
		return false
	}
	key, ok := sendHolePackKey(frameBytes, self.target)
	if !ok {
		return false
	}
	if !self.keySet {
		if !self.armed {
			return false
		}
		self.key, self.keySet = key, true
		self.dropCount += 1
		return true
	}
	if key != self.key {
		return false
	}
	if self.armed && !self.once {
		self.dropCount += 1
		return true
	}
	self.filledOnce.Do(func() {
		close(self.filled)
	})
	return false
}

// Implements reraceProviderRelay over the device's frames to the provider:
// passes or drops each frame, in order.
func (self *sendHoleRelay) relay(ctx context.Context, source <-chan []byte, provider chan<- []byte) {
	for {
		select {
		case <-ctx.Done():
			return
		case frame := <-source:
			if self.drop(frame) {
				MessagePoolReturn(frame)
				continue
			}
			select {
			case provider <- frame:
			case <-ctx.Done():
				MessagePoolReturn(frame)
				return
			}
		}
	}
}

// Opens the hole on held (its first segment lost, two later ones held and
// acknowledged by the exit), then keeps live, a flow of the same exit on
// another lane, sending and acknowledged for 3.5 s, past SendStallTimeout.
func sendHoleRun(t *testing.T, harness *reraceHarness, relay *sendHoleRelay, held *IpPath, live *IpPath) {
	t.Helper()
	// both lanes carry data before the loss
	harness.send(reraceSegment(held, 0, []byte("warm")))
	harness.send(reraceSegment(live, 0, []byte("warm")))
	harness.sleep(500 * time.Millisecond)

	relay.arm(held)
	offset := uint32(len("warm"))
	for _, payload := range []string{"lost", "held-1", "held-2"} {
		harness.send(reraceSegment(held, offset, []byte(payload)))
		offset += uint32(len(payload))
	}
	if relay.drops() == 0 {
		t.Fatal("the held flow's data Pack was not dropped")
	}
	liveOffset := uint32(len("warm"))
	for range 7 {
		harness.send(reraceSegment(live, liveOffset, []byte("live")))
		liveOffset += uint32(len("live"))
		harness.sleep(500 * time.Millisecond)
	}
}

// The storms' failure. An exit acknowledged a data lane's later Packs and not
// the one before them, and kept acknowledging the device's other lane, so no
// per-exit clock held it: 3.5 s into the hole the window still offered it to
// new flows, of its own affinity group and of a new one, and each landed on an
// exit that had stopped delivering one of its sequences. Once the exit has
// acknowledged a sequence's later items and not its head for SendStallTimeout
// (3 s) and the tunnel receives, it takes no new flow; the filled hole puts it
// back.
func TestExitHoldingASendHoleTakesNoNewFlowsUntilTheHoleFills(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		relay := newSendHoleRelay(false)
		harness := newReraceHarness(t, []reraceExitSpec{
			{name: "frozen", tier: 0, sourceRelay: relay, clientSettings: sendHoleTestLanes},
			{name: "healthy", tier: 3, clientSettings: sendHoleTestLanes},
		}, exitStallWindowSettings(2, nil))
		t.Cleanup(relay.disarm)
		frozen := harness.channel("frozen")
		healthy := harness.channel("healthy")

		held := exitStallFlow(1, 46001, 443)
		live := sendHoleOtherLaneFlow(t, held, 46100)
		for _, path := range []*IpPath{held, live} {
			if _, _, ok := harness.connect(path); !ok || harness.boundTo(path) != frozen {
				t.Fatalf("the flow from port %d did not connect through the best-ranked exit", path.SourcePort)
			}
		}

		sendHoleRun(t, harness, relay, held, live)
		if harness.boundTo(live) != frozen {
			t.Fatal("the live flow left the frozen exit")
		}

		// a flow of the group the frozen exit carries, and one of a new group
		donated := exitStallFlow(1, 46201, 443)
		offered := exitStallFlow(3, 46202, 993)
		for _, path := range []*IpPath{donated, offered} {
			harness.syn(path)
			if got := harness.boundTo(path); got != healthy {
				t.Errorf("a new flow to port %d is bound to %s 3.5 s into the send hole, want the healthy exit", path.DestinationPort, exitStallName(harness, got))
			}
			if got := len(harness.exit("frozen").syns(path)); got != 0 {
				t.Errorf("the frozen exit took %d SYNs of a new flow to port %d", got, path.DestinationPort)
			}
		}

		// the lost Pack's next retransmission passes and fills the hole
		relay.disarm()
		select {
		case <-relay.filled:
		case <-time.After(30 * time.Second):
			t.Fatal("the device never retransmitted the lost Pack")
		}
		harness.settle()
		back := exitStallFlow(5, 46205, 995)
		if _, _, ok := harness.connect(back); !ok || harness.boundTo(back) != frozen {
			t.Errorf("a new flow after the hole filled is bound to %s, want the best-ranked exit again", exitStallName(harness, harness.boundTo(back)))
		}
	})
}

// The guard against churn: one lost Pack that the device's next resend
// repairs opens a hole for a resend interval, well inside the bar, and the
// exit keeps taking new flows as the best rank.
func TestExitWithARepairedSendLossKeepsTakingNewFlows(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		relay := newSendHoleRelay(true)
		harness := newReraceHarness(t, []reraceExitSpec{
			{name: "lossy", tier: 0, sourceRelay: relay, clientSettings: sendHoleTestLanes},
			{name: "other", tier: 3, clientSettings: sendHoleTestLanes},
		}, exitStallWindowSettings(2, nil))
		lossy := harness.channel("lossy")

		held := exitStallFlow(1, 47001, 443)
		live := sendHoleOtherLaneFlow(t, held, 47100)
		for _, path := range []*IpPath{held, live} {
			if _, _, ok := harness.connect(path); !ok || harness.boundTo(path) != lossy {
				t.Fatalf("the flow from port %d did not connect through the best-ranked exit", path.SourcePort)
			}
		}

		sendHoleRun(t, harness, relay, held, live)
		select {
		case <-relay.filled:
		default:
			t.Fatal("the device did not repair the lost Pack within 3.5 s")
		}

		for index, path := range []*IpPath{exitStallFlow(1, 47201, 443), exitStallFlow(3, 47202, 993)} {
			if _, _, ok := harness.connect(path); !ok || harness.boundTo(path) != lossy {
				t.Errorf("new flow %d after a repaired loss is bound to %s, want the best-ranked exit", index, exitStallName(harness, harness.boundTo(path)))
			}
		}
	})
}
