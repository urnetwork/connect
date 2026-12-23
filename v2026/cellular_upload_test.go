package connect

// cellular_upload_test.go -- the return stream of an upload over a cellular
// link, a part of the cellular suite (cellular_test.go). The far server
// acknowledges an upload with pure TCP acknowledgements, and the provider sends
// them back for early delivery (ip_immediate_ack.go), so a lost one delays no
// other. The receiver keeps a receipt for each one it delivered past a hole.
// Neighbouring receipts merge into one range, so a plain upload costs one range
// for each hole; data between two acknowledgements, a reply of the server or
// another app's download, waits in order behind the hole and splits the ranges.
// The ranges are bounded (receiveImmediateRangeCapacity). When they are full an
// acknowledgement is received in order, and the stream still has to move.
//
// The carrier is h3's datagrams, which a loss drops. An h1 connection keeps its
// frames in order, so on one alone nothing passes a hole.

import (
	"context"
	"encoding/binary"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// An ordinary LTE link: round numbers for a phone with a good signal, and not a
// measurement. Its rate matters here more than its loss, as more
// acknowledgements pass a hole before the missing one is sent again.
func cellularOrdinaryLte() cellularLinkProfile {
	return cellularLinkProfile{
		name:              "ordinary lte",
		rtt:               60 * time.Millisecond,
		rttJitter:         30 * time.Millisecond,
		downBitsPerSecond: 40 * 1000 * 1000,
		upBitsPerSecond:   15 * 1000 * 1000,
		mtu:               1380,
		loss:              0.01,
		queue:             200 * time.Millisecond,
	}
}

// Carries each frame of from to to over the link in direction, as h3 does in
// datagrams: a frame larger than the MTU crosses in several, and is lost with
// any of them. The returned channel closes once ctx has ended the carrier.
func startCellularDatagrams(ctx context.Context, link *cellularLink, direction cellularDirection, from Route, to Route) <-chan struct{} {
	name := cellularLabelKey("upload datagrams " + direction.String())
	// one sender, whose datagrams go in the order it sends them; the lane's
	// first worker alone uses both
	train := &cellularTrain{}
	datagramCount := uint64(0)
	var workers sync.WaitGroup
	forwardFlightGateTestLane(ctx, &workers, from, flightGateTestLaneSettings{
		queueFrames: 4096,
		prepare: func(frame []byte) (bool, <-chan struct{}) {
			now := time.Now()
			arrival := now
			for sent := 0; sent < len(frame); {
				payload := min(len(frame)-sent, link.profile.mtu-cellularUdpHeaderByteCount)
				sent += payload
				byteCount := payload + cellularUdpHeaderByteCount
				datagramCount += 1
				packet := train.packet(link, direction, cellularMix(name^cellularMix(datagramCount)), byteCount, now)
				datagramArrival, lost := link.transmit(direction, byteCount, packet, now)
				if lost {
					return false, nil
				}
				arrival = datagramArrival
			}
			arrived := make(chan struct{})
			time.AfterFunc(arrival.Sub(now), func() { close(arrived) })
			return true, arrived
		},
		deliver: func(frame []byte, _ uint64) {
			select {
			case to <- frame:
			case <-ctx.Done():
				MessagePoolReturn(frame)
			}
		},
	})
	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
	}()
	return done
}

// The most receipt ranges in use in any one history of the client.
func cellularImmediateRangesInUse(client *Client) int {
	buffer := client.receiveBuffer
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	most := 0
	for _, history := range buffer.immediateHistories {
		func() {
			history.stateLock.Lock()
			defer history.stateLock.Unlock()
			inUse := 0
			for _, span := range history.ranges {
				if span != nil && (span.pending || span.secured) {
					inUse += 1
				}
			}
			most = max(most, inUse)
		}()
	}
	return most
}

// What an upload's return stream met.
type cellularUploadResult struct {
	acknowledgements int
	// the most receipt ranges in use at once
	mostRanges int
	// the acknowledgements that found no room for early delivery
	inOrder uint64
	// the receive sequences a missing Pack ended
	gapTimeouts uint64
	// how long the longest hole held the ordered stream
	longestHole time.Duration
	// from the send to the first arrival, of each acknowledgement that arrived
	took []time.Duration
	// the Packs of the return stream that did not arrive exactly once
	missing    int
	duplicated int
}

// Uploads over the link for the duration, and waits up to settle for the end of
// the return stream. The server acknowledges every second segment, as TCP does,
// and with replyByteCount sends that much data of its own after each
// acknowledgement. Call inside the bubble.
func cellularUpload(t *testing.T, link *cellularLink, replyByteCount int, duration time.Duration, settle time.Duration) cellularUploadResult {
	t.Helper()
	// the provider sends the return stream to the phone
	fixture := newWindowRoundFixture(t, func(send *SendBufferSettings) {
		send.SequenceBufferSize = 256
		// a provider's return stream keeps what a socket gave it this long
		send.AckTimeout = send.RetainedAckTimeout
	}, func(receive *ReceiveBufferSettings) {
		receive.AckCompressTimeout = defaultAckCompressTimeout
		// the app's
		receive.GapTimeout = linkOutageTestGapTimeout
		receive.WarmGapTimeout = linkOutageTestWarmGapTimeout
	}, TransportTypeH3)

	// arrivals of each Pack, by its place in the return stream
	var stateLock sync.Mutex
	arrivals := []int{}
	type packTimes struct {
		sent, arrived   time.Time
		acknowledgement bool
	}
	times := []packTimes{}
	fixture.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
		stateLock.Lock()
		defer stateLock.Unlock()
		for _, frame := range frames {
			if frame.MessageType == protocol.MessageType_IpIpPacketFromProvider {
				index := binary.BigEndian.Uint32(protocolClassTcpPacket(frame.MessageBytes)[4:8])
				if arrivals[index] == 0 {
					times[index].arrived = time.Now()
				}
				arrivals[index] += 1
			}
		}
	})
	fixture.workerDones = append(fixture.workerDones,
		startCellularDatagrams(fixture.ctx, link, cellularDown, fixture.senderOut, fixture.receiverIn),
		startCellularDatagrams(fixture.ctx, link, cellularUp, fixture.receiverOut, fixture.senderIn),
	)
	path := reliableDeliveryTestPath(4)
	send := func(payload []byte, opts ...any) {
		index := func() int {
			stateLock.Lock()
			defer stateLock.Unlock()
			arrivals = append(arrivals, 0)
			times = append(times, packTimes{sent: time.Now(), acknowledgement: len(payload) == 0})
			return len(arrivals) - 1
		}()
		packet := MessagePoolCopy(ipOosTcpPacketSequence(path, tcpFlagAck, uint32(index), payload))
		frame, err := ipPacketFromProviderFrame(packet, 2)
		if err != nil {
			t.Fatal(err)
		}
		if accepted, err := fixture.sender.SendWithTimeoutDetailed(frame, fixture.receiver.ClientId(), nil, time.Minute, opts...); !accepted || err != nil {
			MessagePoolReturn(packet)
			t.Fatalf("Pack %d of the return stream was not accepted: %v", index, err)
		}
	}
	result := cellularUploadResult{}
	sample := func() {
		result.mostRanges = max(result.mostRanges, cellularImmediateRangesInUse(fixture.receiver))
		if since := fixture.receiver.oldestReceiveGap(); !since.IsZero() {
			result.longestHole = max(result.longestHole, time.Since(since))
		}
	}

	// two segments of the upload, and a fifth of the uplink left for the
	// phone's own Transfer acknowledgements
	interval := 2 * link.airTime(cellularUp, link.profile.mtu) * 5 / 4
	segmentKey := cellularLabelKey("upload segments")
	reply := make([]byte, replyByteCount)
	for startTime := time.Now(); time.Since(startTime) < duration; {
		for segment := range 2 {
			// the segment takes its time on the uplink; what becomes of it is
			// the upload's own matter, and the server acknowledges either way
			key := cellularMix(segmentKey ^ cellularMix(uint64(2*result.acknowledgements+segment)))
			link.transmit(cellularUp, link.profile.mtu, cellularLonePacket(key), time.Now())
		}
		send(nil, NoBudget(), DeliverImmediately())
		result.acknowledgements += 1
		if 0 < replyByteCount {
			send(reply)
		}
		time.Sleep(interval)
		sample()
	}
	arrived := func() bool {
		stateLock.Lock()
		defer stateLock.Unlock()
		return !slices.Contains(arrivals, 0)
	}
	for endTime := time.Now(); !arrived() && time.Since(endTime) < settle; {
		time.Sleep(100 * time.Millisecond)
		sample()
	}
	synctest.Wait()

	stats := fixture.receiver.ReceiveStats()
	result.inOrder = stats.ReceiveImmediateInOrderCount
	result.gapTimeouts = stats.ReceiveGapTimeoutCount
	stateLock.Lock()
	defer stateLock.Unlock()
	for index, count := range arrivals {
		if count == 0 {
			result.missing += 1
			continue
		}
		if 1 < count {
			result.duplicated += 1
		}
		if times[index].acknowledgement {
			result.took = append(result.took, times[index].arrived.Sub(times[index].sent))
		}
	}
	return result
}

// The return stream of an upload moves past every loss, with replies between
// its acknowledgements and without: everything arrives once, and no missing
// Pack lasts until the receiver gives up on the stream.
//
// The wait for the last arrivals is the receiver's whole gap timeout, 60 s. On
// the very poor link without replies nothing but the sender's timed resends
// repairs a loss, and an acknowledgement lost several times in a row is slow:
// over 10,000 draws of the link the slowest of a run took 16 s at the median,
// 31 s at the 99th percentile and 45 s at most. It was the same before a full
// early delivery was received in order. The acknowledgements behind a missing
// one pass it, so the upload itself does not wait.
func TestCellularUploadReturnMovesPastEveryLoss(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	for _, profile := range append(cellularProfiles(), cellularOrdinaryLte()) {
		for _, replyByteCount := range []int{0, 100} {
			for _, seed := range cellularSeeds {
				synctest.Test(t, func(t *testing.T) {
					assertMessagePoolOwnership(t)
					link := newCellularLink(t.Context(), profile, seed)
					result := cellularUpload(t, link, replyByteCount, 30*time.Second, linkOutageTestGapTimeout)
					if result.gapTimeouts != 0 || result.missing != 0 || result.duplicated != 0 {
						t.Errorf("%s, replies of %d bytes, seed %d: %d streams ended at a hole, %d Packs did not arrive and %d arrived again", profile.name, replyByteCount, seed, result.gapTimeouts, result.missing, result.duplicated)
					}
					t.Logf("%s, replies of %d bytes, seed %d: %d acknowledgements, at most %d of %d ranges in use, %d received in order, the longest hole %s, the slowest took %s", profile.name, replyByteCount, seed, result.acknowledgements, result.mostRanges, receiveImmediateRangeCapacity, result.inOrder, result.longestHole, slices.Max(result.took))
				})
			}
		}
	}
}
