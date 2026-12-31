package connect

import (
	"context"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The apps' packets and their uploads take all their slots while the lane's loop stands
// in a write. A connect or an acknowledgement that has a slot is taken all the same,
// without a wait: refused, it would have to be sent again.
func TestConnectsAreTakenByALaneThatUploadsFill(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	harness := newNoAckFastPathHarness(t, ctx, 4)
	sequence := harness.sequence
	defer func() {
		for _, pack := range sequence.tunnelPacks.take() {
			pack.returnFrames()
		}
	}()
	// how many of more than the lane takes
	taken := func(options TransferOptions) (count int) {
		for range 2 * cap(sequence.packs) {
			frame := noAckFastPathTestFrame(t)
			if ok, err := sequence.Pack(&SendPack{TransferOptions: options, Frame: frame, Ctx: ctx}, 0); err != nil {
				t.Fatal(err)
			} else if ok {
				count += 1
			} else {
				MessagePoolReturn(frame.MessageBytes)
			}
		}
		return
	}

	if count := taken(TransferOptions{Ack: true}); count != sequence.packAdmission.capacity {
		t.Fatalf("premise: the lane took %d packets of the apps, want %d", count, sequence.packAdmission.capacity)
	}
	uploadKey := sendSchedulingKey{upload: true}
	for {
		// a slot for an upload that waits in line
		if acquired, _, _ := sequence.packAdmission.tryAcquire(uploadKey, false); !acquired {
			break
		}
		sequence.handOffFromUploadLine(&SendPack{
			TransferOptions: TransferOptions{Ack: true},
			Frame:           noAckFastPathTestFrame(t),
			Ctx:             ctx,
			admission:       sequence.packAdmission,
			admissionKey:    uploadKey,
		})
	}
	if len(sequence.packs) != cap(sequence.packs) {
		t.Fatalf("premise: %d packs wait in the channel, which has room for %d", len(sequence.packs), cap(sequence.packs))
	}

	if count := taken(TransferOptions{Ack: true, NoBudget: true, DeliverImmediately: true}); count != sequence.protocolAdmission.capacity {
		t.Errorf("the lane took %d connects, want one for each of their %d slots", count, sequence.protocolAdmission.capacity)
	}
}

// What an app's connection sends in the tests of its order.
type fullChannelTestKind int

const (
	fullChannelTestConnect fullChannelTestKind = iota
	// an upload's data that has its slot as it comes
	fullChannelTestData
	// an upload's data that waits in line for a slot
	fullChannelTestLine
	fullChannelTestClose
)

// A lane with a phone's two slots of each kind, whose loop the test is.
type fullChannelTestLane struct {
	ctx      context.Context
	sequence *SendSequence
	line     uploadLineBound
}

func newFullChannelTestLane(t *testing.T, ctx context.Context) *fullChannelTestLane {
	t.Helper()
	sequence := newNoAckFastPathHarness(t, ctx, 4).sequence
	sequence.packs = make(chan *SendPack, 4)
	sequence.packAdmission.capacity, sequence.protocolAdmission.capacity = 2, 2
	return &fullChannelTestLane{ctx: ctx, sequence: sequence}
}

func fullChannelTestPath(port int) *IpPath {
	return &IpPath{
		Version: 4, Protocol: IpProtocolTcp,
		SourceIp: net.IPv4(192, 0, 2, 91), SourcePort: port,
		DestinationIp: net.IPv4(198, 51, 100, 92), DestinationPort: 443,
	}
}

func (self *fullChannelTestLane) newPack(path *IpPath, kind fullChannelTestKind) *SendPack {
	flags, payload := tcpFlagAck, make([]byte, 100)
	switch kind {
	case fullChannelTestConnect:
		flags, payload = tcpFlagSyn, nil
	case fullChannelTestClose:
		flags, payload = tcpFlagFin|tcpFlagAck, nil
	}
	return &SendPack{
		TransferOptions: TransferOptions{Ack: true, NoBudget: payload == nil},
		Frame: &protocol.Frame{
			MessageType:  protocol.MessageType_IpIpPacketToProvider,
			MessageBytes: MessagePoolCopy(downloadStartTestPacket(path, 1000, 1, 0xffff, flags, 0, payload)),
			Raw:          true,
		},
		Ctx:           self.ctx,
		schedulingKey: ipSendSchedulingKey(path),
	}
}

// Offers a Pack as the device does, and waits up to timeout for its slot. One in line
// waits there.
func (self *fullChannelTestLane) offer(pack *SendPack, kind fullChannelTestKind, timeout time.Duration) bool {
	if kind != fullChannelTestLine {
		ok, err := self.sequence.Pack(pack, timeout)
		return ok && err == nil
	}
	self.sequence.packMutex.RLock()
	defer self.sequence.packMutex.RUnlock()
	admission, key := self.sequence.packAdmission, pack.schedulingKey
	key.upload = true
	if !self.line.take(1, 1, 1<<40) || !admission.enterBeyond() {
		return false
	}
	pack.admission, pack.admissionKey = admission, key
	pack.uploadLineBound, pack.uploadLinePacketCount, pack.uploadLineMessageByteCount = &self.line, 1, 1
	waits, closed := self.sequence.waitInUploadLine(pack)
	return waits && !closed
}

// Writes a Pack, which frees its slot.
func (self *fullChannelTestLane) write(pack *SendPack) {
	pack.releaseAdmission()
	pack.returnFrames()
}

// A connect that finds the channel full waits beside it. What its connection sends next
// stays behind it, also when the channel has room again by then.
func TestDataStaysBehindAConnectThatFoundTheLaneFull(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, kind := range []fullChannelTestKind{fullChannelTestData, fullChannelTestLine, fullChannelTestClose, fullChannelTestConnect} {
		lane := newFullChannelTestLane(t, ctx)
		sequence := lane.sequence
		for i, other := range []fullChannelTestKind{fullChannelTestData, fullChannelTestLine, fullChannelTestData, fullChannelTestLine} {
			if !lane.offer(lane.newPack(fullChannelTestPath(100+i), other), other, 0) {
				t.Fatalf("premise: the lane refused data %d", i)
			}
		}
		connect := lane.newPack(fullChannelTestPath(7), fullChannelTestConnect)
		if !lane.offer(connect, fullChannelTestConnect, 0) {
			t.Fatal("the lane refused the connect")
		}
		if len(sequence.packs) != 4 || sequence.tunnelPacks.Len() != 1 {
			t.Fatalf("premise: %d packs wait in the channel and %d beside it, want 4 and the connect", len(sequence.packs), sequence.tunnelPacks.Len())
		}
		// the loop reads the channel alone while it fills a message
		for range 4 {
			lane.write(<-sequence.packs)
		}
		next := lane.newPack(fullChannelTestPath(7), kind)
		if !lane.offer(next, kind, 0) {
			t.Fatalf("the lane refused kind %d after the connect", kind)
		}
		packs, _ := sequence.tunnelPacks.takeAfter(sequence.packs, nil)
		if len(packs) != 2 || packs[0] != connect || packs[1] != next {
			t.Errorf("kind %d left before the connect of its connection", kind)
		}
		for _, pack := range packs {
			lane.write(pack)
		}
	}
}

// Many connections send at once, and the loop reads the channel alone or with what waits
// beside it. Whatever finds the channel full, each connection's packets leave in order.
func TestConnectionsKeepTheirOrderAtAFullLane(t *testing.T) {
	const connectionCount, packCount = 12, 150
	besideCount := 0
	// a fixed seed for each round: the connections send the same in each run, and only
	// how their packets mix differs
	for seed := range uint64(40) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		lane := newFullChannelTestLane(t, ctx)
		sequence := lane.sequence
		type place struct{ connection, index int }
		var stateLock sync.Mutex
		places := map[*SendPack]place{}
		var remaining atomic.Int64
		remaining.Store(connectionCount * packCount)
		var senders sync.WaitGroup
		for connection := range connectionCount {
			senders.Go(func() {
				random, path := rand.New(rand.NewPCG(seed, uint64(connection))), fullChannelTestPath(1000+connection)
				for index := range packCount {
					kind := []fullChannelTestKind{
						fullChannelTestConnect, fullChannelTestData, fullChannelTestData,
						fullChannelTestLine, fullChannelTestLine, fullChannelTestLine, fullChannelTestClose,
					}[random.IntN(7)]
					if kind == fullChannelTestData && sequence.packAdmission.packWaits(ipSendSchedulingKey(path)) {
						// the device lets no data pass what waits in line
						kind = fullChannelTestLine
					}
					pack := lane.newPack(path, kind)
					func() {
						stateLock.Lock()
						defer stateLock.Unlock()
						places[pack] = place{connection, index}
					}()
					if !lane.offer(pack, kind, -1) {
						if ctx.Err() == nil {
							t.Errorf("seed %d: the lane refused a pack that may wait", seed)
						}
						return
					}
				}
			})
		}

		random := rand.New(rand.NewPCG(seed, connectionCount))
		nextIndexes, taken := [connectionCount]int{}, []*SendPack{}
		take := func(pack *SendPack) {
			stateLock.Lock()
			defer stateLock.Unlock()
			at := places[pack]
			if at.index != nextIndexes[at.connection] {
				t.Errorf("seed %d: packet %d of connection %d left as its number %d", seed, at.index, at.connection, nextIndexes[at.connection])
			}
			nextIndexes[at.connection] += 1
			taken = append(taken, pack)
			remaining.Add(-1)
		}
		for 0 < remaining.Load() && ctx.Err() == nil && !t.Failed() {
			if random.IntN(3) == 0 {
				if 0 < sequence.tunnelPacks.Len() {
					besideCount += 1
					packs, _ := sequence.tunnelPacks.takeAfter(sequence.packs, nil)
					for _, pack := range packs {
						take(pack)
					}
				}
			} else {
				select {
				case pack := <-sequence.packs:
					take(pack)
				default:
				}
			}
			for 0 < len(taken) && random.IntN(3) != 0 {
				lane.write(taken[0])
				taken = taken[1:]
			}
		}
		for _, pack := range taken {
			lane.write(pack)
		}
		late := ctx.Err() != nil
		cancel()
		senders.Wait()
		if late {
			t.Errorf("seed %d: %d packets never left", seed, remaining.Load())
		}
		if t.Failed() {
			return
		}
	}
	if besideCount == 0 {
		t.Fatal("premise: nothing waited beside the channel")
	}
}
