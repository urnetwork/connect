// A stream whose early acknowledgements are full must still end. This is the
// whole deadlock, with both ends and their own recovery: one lost Pack, 32
// receipt ranges behind it, and only the resend of that Pack can free them.
package connect

import (
	"encoding/binary"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Reads the sequence number of a Pack that asks for immediate delivery.
func immediateStallPackNumber(t *testing.T, frameBytes []byte) (uint64, bool) {
	var transferFrame protocol.TransferFrame
	if err := ProtoUnmarshal(frameBytes, &transferFrame); err != nil {
		t.Errorf("decode a carried frame: %v", err)
		return 0, false
	}
	pack := transferFrame.Pack
	if legacy := transferFrame.Frame; pack == nil && legacy != nil && legacy.MessageType == protocol.MessageType_TransferPack {
		pack = &protocol.Pack{}
		if err := ProtoUnmarshal(legacy.MessageBytes, pack); err != nil {
			t.Errorf("decode a carried legacy Pack: %v", err)
			return 0, false
		}
	}
	if pack == nil || !pack.DeliverImmediately {
		return 0, false
	}
	return pack.SequenceNumber, true
}

// The stream of a two-way flow: data and pure acknowledgements by turns. The
// first acknowledgement is lost. Each later one is delivered ahead of it and,
// with data on both sides, takes a range of its own until all are taken. Then
// the lost one arrives, and has to be taken although no range is free.
func TestImmediateHistoryFullStreamEnds(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		const latency = 10 * time.Millisecond
		const firstTcpSequence = 700000
		fixture := newWindowRoundFixture(t, func(send *SendBufferSettings) {
			send.SequenceBufferSize = 256
			// a provider's return stream keeps what a socket gave it this long
			send.AckTimeout = send.RetainedAckTimeout
		}, func(receive *ReceiveBufferSettings) {
			receive.SequenceBufferSize = 256
		}, TransportTypeH1)

		var stateLock sync.Mutex
		deliveries := map[int]int{}
		fixture.receiver.AddReceiveCallback(func(_ TransferPath, frames []*protocol.Frame, _ Peer) {
			stateLock.Lock()
			defer stateLock.Unlock()
			for _, frame := range frames {
				if frame.MessageType == protocol.MessageType_IpIpPacketFromProvider {
					deliveries[int(binary.BigEndian.Uint32(protocolClassTcpPacket(frame.MessageBytes)[4:8]))-firstTcpSequence]++
				}
			}
		})

		var losing atomic.Bool
		losing.Store(true)
		// the first Pack for immediate delivery, once it was sent
		var missing atomic.Pointer[uint64]
		var lostCount, carriedCount atomic.Int64
		deliverTo := func(route Route) func([]byte, uint64) {
			return func(frameBytes []byte, _ uint64) {
				select {
				case route <- frameBytes:
				case <-fixture.ctx.Done():
					MessagePoolReturn(frameBytes)
				}
			}
		}
		var lanes sync.WaitGroup
		forwardFlightGateTestLane(fixture.ctx, &lanes, fixture.senderOut, flightGateTestLaneSettings{
			latency: latency,
			prepare: func(frameBytes []byte) (bool, <-chan struct{}) {
				number, immediate := immediateStallPackNumber(t, frameBytes)
				if !immediate {
					return true, nil
				}
				missing.CompareAndSwap(nil, &number)
				if number != *missing.Load() {
					return true, nil
				}
				if losing.Load() {
					lostCount.Add(1)
					return false, nil
				}
				carriedCount.Add(1)
				return true, nil
			},
			deliver: deliverTo(fixture.receiverIn),
		})
		forwardFlightGateTestLane(fixture.ctx, &lanes, fixture.receiverOut, flightGateTestLaneSettings{
			latency: latency,
			deliver: deliverTo(fixture.senderIn),
		})
		lanesDone := make(chan struct{})
		go func() {
			defer close(lanesDone)
			lanes.Wait()
		}()
		fixture.workerDones = append(fixture.workerDones, lanesDone)

		sentCount := 0
		send := func(payloadByteCount int, options ...any) {
			t.Helper()
			packet := MessagePoolCopy(ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck,
				uint32(firstTcpSequence+sentCount), make([]byte, payloadByteCount)))
			frame, err := ipPacketFromProviderFrame(packet, 2)
			if err != nil {
				MessagePoolReturn(packet)
				t.Fatal(err)
			}
			accepted, err := fixture.sender.SendWithTimeoutDetailed(frame, fixture.receiver.ClientId(), func(error) {}, time.Second, options...)
			if !accepted || err != nil {
				MessagePoolReturn(packet)
				t.Fatalf("Pack %d was not accepted: %v", sentCount, err)
			}
			sentCount++
			// there and back, so that every Pack is a write of its own
			time.Sleep(3 * latency)
			synctest.Wait()
		}
		deliveredCount := func() int {
			stateLock.Lock()
			defer stateLock.Unlock()
			return len(deliveries)
		}

		send(100)
		send(0, NoBudget(), DeliverImmediately())
		for range receiveImmediateRangeCapacity {
			send(100)
			send(0, NoBudget(), DeliverImmediately())
		}

		// the state under test: every range is taken, behind the one hole
		securedCount := 0
		func() {
			buffer := fixture.receiver.receiveBuffer
			buffer.mutex.Lock()
			defer buffer.mutex.Unlock()
			for _, history := range buffer.immediateHistories {
				history.stateLock.Lock()
				for _, span := range history.ranges {
					if span != nil && span.secured {
						securedCount++
					}
				}
				history.stateLock.Unlock()
			}
		}()
		if securedCount != receiveImmediateRangeCapacity || lostCount.Load() == 0 || carriedCount.Load() != 0 {
			t.Fatalf("%d of %d ranges are taken and the first acknowledgement was lost %d times and carried %d times",
				securedCount, receiveImmediateRangeCapacity, lostCount.Load(), carriedCount.Load())
		}
		// the first data Pack and every later acknowledgement
		if count := deliveredCount(); count != 1+receiveImmediateRangeCapacity {
			t.Fatalf("%d Packs were delivered ahead of the hole, want %d", count, 1+receiveImmediateRangeCapacity)
		}

		losing.Store(false)
		start := time.Now()
		limit := 3 * fixture.receiver.settings.ReceiveBufferSettings.GapTimeout
		for deliveredCount() != sentCount && time.Since(start) < limit {
			time.Sleep(latency)
			synctest.Wait()
		}
		elapsed := time.Since(start)
		if count := deliveredCount(); count != sentCount {
			t.Fatalf("the missing Pack arrived %d times in %s, and %d of %d Packs were delivered", carriedCount.Load(), elapsed, count, sentCount)
		}
		if count := carriedCount.Load(); count != 1 {
			t.Errorf("the missing Pack had to arrive %d times, want once", count)
		}
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			for index := range sentCount {
				if deliveries[index] != 1 {
					t.Errorf("Pack %d was delivered %d times, want once", index, deliveries[index])
				}
			}
		}()
	})
}
