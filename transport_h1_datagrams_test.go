package connect

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func h1DatagramTestMessage(number int, byteCount int) []byte {
	message := MessagePoolGet(byteCount)
	clear(message)
	binary.BigEndian.PutUint64(message, uint64(number))
	return message
}

// Offers a datagram that goes first, as a lane does.
func h1DatagramTestWrite(ctx context.Context, selector *MultiRouteSelector, message []byte, timeout time.Duration) (bool, error) {
	success, _, err := selector.writeDetailedWithRoutePolicyGeneration(ctx, message, timeout, TransportTypeUnknown, false, 0, false, nil, streamForwardingWrite{inner: message, goesFirst: true})
	return success, err
}

// While a phone's connection stands still, acknowledgements, a call's packets and the
// data of uploads wait for it. The packets take none of the acknowledgements' places,
// though they came first. When the connection goes on, the acknowledgements leave first,
// then the call's packets in their order, then the uploads.
func TestH1ConnectionSendsAcknowledgementsThenCallsThenUploads(t *testing.T) {
	for name, framed := range map[string]bool{"framed": true, "websocket": false} {
		t.Run(name, func(t *testing.T) {
			resetH1UpgradeTestState(t)
			MessagePoolReturn(MessagePoolGet(1))
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				const ackPlaceCount = 8
				fixture := newH1LivenessFixtureWithBackpressure(t, true, time.Minute, func(settings *PlatformTransportSettings) {
					ApplyMobilePlatformTransportMemoryPolicy(settings, mib(32))
					settings.EnableH1Plus = framed
					settings.TransportBufferSize = 32
					settings.H1AckPriorityBufferSize = ackPlaceCount
				})
				stopH1BackpressurePeerReads(t, fixture)
				selector := fixture.writer.(*MultiRouteSelector)
				owner := fixture.transport.h1RetainedBudget
				number := 0
				next := func(byteCount int) []byte {
					number += 1
					return h1DatagramTestMessage(number, byteCount)
				}
				offer := func(message []byte, accepted bool) bool {
					if !accepted {
						MessagePoolReturn(message)
					}
					return accepted
				}
				want := []uint64{}
				// the writer holds the first message
				fixture.sendMessage(t, next(4*1200))
				synctest.Wait()
				want = append(want, 1)
				uploads := []uint64{}
				for range 4 {
					fixture.sendMessage(t, next(1200))
					uploads = append(uploads, uint64(number))
				}
				calls := []uint64{}
				// as many as their bytes there allow, of the size of a packet's buffer
				callCount := int(owner.datagrams.byteLimit / (packetPoolSize + MessagePoolMetaByteCount))
				for range callCount + 1 {
					message := next(1000)
					success, err := h1DatagramTestWrite(context.Background(), selector, message, 0)
					if err != nil {
						t.Fatal(err)
					}
					if offer(message, success) {
						calls = append(calls, uint64(number))
					}
				}
				if len(calls) != callCount {
					t.Errorf("%d packets of a call wait at the connection, want %d", len(calls), callCount)
				}
				for index := range ackPlaceCount {
					message := next(1200)
					success, _ := selector.tryWriteH1AckPriorityWithCarrierPreference(message, TransportTypeH1)
					if !offer(message, success) {
						t.Fatalf("acknowledgement %d of %d found no place beside a call's packets", index+1, ackPlaceCount)
					}
					want = append(want, uint64(number))
				}
				settings := fixture.transport.settings
				sendLane := settings.newH1SendLane()
				if held, limit := sendLane.byteLimit+settings.largestMessageByteCount()+h1RetainedTestByteCount(&owner.priority)+h1RetainedTestByteCount(&owner.datagrams),
					settings.h1RetainedQueueByteCount(settings.TransportBufferSize)+owner.priority.byteLimit; limit < held {
					t.Errorf("a connection may hold %d bytes of ordinary messages, acknowledgements and datagrams, more than the %d that it has for them", held, limit)
				}
				want = append(append(want, calls...), uploads...)

				close(fixture.peerReadResume)
				synctest.Wait()
				fixture.stateLock.Lock()
				got := []uint64{}
				for _, message := range fixture.payloadMessages[1:] {
					got = append(got, binary.BigEndian.Uint64(message))
				}
				fixture.stateLock.Unlock()
				if !slices.Equal(got, want) {
					t.Errorf("the connection sent %v, want %v", got, want)
				}
				if err := fixture.transport.CloseAndWait(context.Background()); err != nil {
					t.Fatal(err)
				}
				for _, lane := range []*platformH1RetainedLane{&owner.priority, &owner.datagrams} {
					if used := h1RetainedTestByteCount(lane); used != 0 {
						t.Errorf("a closed connection still holds %d bytes", used)
					}
				}
			})
		})
	}
}

// However many datagrams there are, uploads that always have data waiting go on, with
// long messages and with short ones.
func TestUploadsGoOnBesideDatagramsOfAnH1Connection(t *testing.T) {
	for _, uploadByteCount := range []int{10 * 1024, 1200, 200} {
		const messageCount, datagramByteCount = 2000, 1000
		ordinary := make(chan []byte, 32)
		datagrams := newH1DatagramQueue(8, 32, nil)
		bytes := map[h1SendKind]int{}
		for range messageCount {
			for len(ordinary) < cap(ordinary) {
				ordinary <- make([]byte, uploadByteCount)
			}
			for len(datagrams.queue) < cap(datagrams.queue) {
				datagrams.queue <- make([]byte, datagramByteCount)
			}
			message, kind, open, ready := h1NextReady(nil, datagrams, ordinary, 0)
			if !open || !ready {
				t.Fatal("nothing was ready")
			}
			bytes[kind] += len(message)
			if datagramTurnShare*(bytes[h1SendOrdinary]+int(datagramTurnMaxByteCount)) < bytes[h1SendDatagram] {
				t.Fatalf("beside messages of %d bytes the datagrams had %d bytes and the uploads %d", uploadByteCount, bytes[h1SendDatagram], bytes[h1SendOrdinary])
			}
		}
		if bytes[h1SendDatagram] < datagramTurnShare*bytes[h1SendOrdinary]*9/10-datagramByteCount {
			t.Errorf("beside messages of %d bytes the datagrams had %d bytes and the uploads %d", uploadByteCount, bytes[h1SendDatagram], bytes[h1SendOrdinary])
		}
	}
}

// A lane that sends packets faster than the connection takes them waits for a place, so
// none passes another. A packet that waits when the connection is replaced goes to the
// next one, also when that has no such places.
func TestCallsPacketsWaitForTheirPlaceInOrder(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		selector := NewMultiRouteSelector(ctx, "", NewNoopLogger(), DestinationId(NewId()), false)
		defer selector.Close()
		defer cancel()
		type connection struct {
			transport Transport
			route     Route
			datagrams *h1DatagramQueue
			retained  platformH1RetainedLane
		}
		connect := func(ackPlaceCount int) *connection {
			connection := &connection{transport: NewSendGatewayTransportWithType(TransportTypeH1), route: make(Route, 32)}
			connection.retained.byteLimit = 4 * (packetPoolSize + MessagePoolMetaByteCount)
			connection.datagrams = newH1DatagramQueue(ackPlaceCount, 0, &connection.retained)
			selector.updateTransportWithProperties(connection.transport, []Route{connection.route}, TransferCarrierProperties{h1Datagrams: connection.datagrams})
			return connection
		}
		const count = 20
		first := connect(8)
		results := make(chan error, count)
		go func() {
			for number := range count {
				message := h1DatagramTestMessage(number, 1000)
				success, err := h1DatagramTestWrite(ctx, selector, message, -1)
				if !success {
					MessagePoolReturn(message)
					err = errors.Join(err, errors.New("not written"))
				}
				results <- err
			}
		}()
		arrived := 0
		take := func(queue <-chan []byte, retained *platformH1RetainedLane) {
			t.Helper()
			synctest.Wait()
			select {
			case message := <-queue:
				if number := int(binary.BigEndian.Uint64(message)); number != arrived {
					t.Fatalf("packet %d arrived after %d others", number, arrived)
				}
				arrived += 1
				returnLaneMessage(message, retained)
			default:
				t.Fatalf("no packet waits after %d arrived", arrived)
			}
		}
		for range 10 {
			take(first.datagrams.queue, &first.retained)
		}
		if len(first.route) != 0 {
			t.Errorf("%d packets that wait for their place went to the ordinary queue", len(first.route))
		}
		// what the places hold is lost with the connection
		replace := func(old *connection, ackPlaceCount int) *connection {
			synctest.Wait()
			selector.updateTransport(old.transport, nil)
			for len(old.datagrams.queue) != 0 {
				returnLaneMessage(<-old.datagrams.queue, &old.retained)
				arrived += 1
			}
			if used := h1RetainedTestByteCount(&old.retained); used != 0 {
				t.Errorf("a replaced connection still holds %d bytes", used)
			}
			return connect(ackPlaceCount)
		}
		second := replace(first, 8)
		for range 2 {
			take(second.datagrams.queue, &second.retained)
		}
		third := replace(second, 1)
		if third.datagrams != nil {
			t.Fatal("one place for acknowledgements left one for datagrams")
		}
		for arrived < count {
			take(third.route, nil)
		}
		for range count {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
	})
}

// A packet waits no longer than its lane lets it, and stays with the lane then.
func TestCallsPacketThatFindsNoPlaceInTimeStaysWithItsLane(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		selector := NewMultiRouteSelector(t.Context(), "", NewNoopLogger(), DestinationId(NewId()), false)
		defer selector.Close()
		datagrams := newH1DatagramQueue(2, 0, nil)
		transport := NewSendGatewayTransportWithType(TransportTypeH1)
		selector.updateTransportWithProperties(transport, []Route{make(Route, 32)}, TransferCarrierProperties{h1Datagrams: datagrams})
		if success, err := h1DatagramTestWrite(t.Context(), selector, h1DatagramTestMessage(0, 1000), 0); !success {
			t.Fatal("no place for the first packet", err)
		}
		message := h1DatagramTestMessage(1, 1000)
		defer MessagePoolReturn(message)
		for _, timeout := range []time.Duration{0, time.Second} {
			begin := time.Now()
			success, err := h1DatagramTestWrite(t.Context(), selector, message, timeout)
			if waited := time.Since(begin); success || err != nil || waited != timeout {
				t.Errorf("a packet with %v to wait waited %v: %t, %v", timeout, waited, success, err)
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		begin := time.Now()
		success, err := h1DatagramTestWrite(ctx, selector, message, -1)
		if waited := time.Since(begin); success || err == nil || waited != time.Second {
			t.Errorf("a packet whose lane ended after a second waited %v: %t, %v", waited, success, err)
		}

		// halfway the connection is replaced by one without such places, which takes nothing
		go func() {
			time.Sleep(500 * time.Millisecond)
			selector.updateTransport(transport, nil)
			selector.updateTransport(NewSendGatewayTransportWithType(TransportTypeH1), []Route{make(Route)})
		}()
		begin = time.Now()
		success, err = h1DatagramTestWrite(t.Context(), selector, message, time.Second)
		if waited := time.Since(begin); success || err != nil || waited != time.Second {
			t.Errorf("a packet with a second to wait waited %v over two connections: %t, %v", waited, success, err)
		}
		MessagePoolReturn(<-datagrams.queue)
	})
}

// Datagrams count for a while after the last one, whatever the phone sets its clock to.
func TestDatagramsCountTheSameWhenTheClockIsSet(t *testing.T) {
	for _, back := range []time.Duration{0, time.Hour, -time.Hour} {
		clock, datagrams := newTestHostClock(t), &h1DatagramQueue{}
		if datagrams.active(clock.Now()) {
			t.Error("datagrams count before the first one")
		}
		datagrams.notePlaced(clock.Now())
		clock.setBack(back)
		if clock.awake(h1DatagramActiveTime / 2); !datagrams.active(clock.Now()) {
			t.Errorf("set back by %v: a datagram of just now doesn't count", back)
		}
		if clock.awake(h1DatagramActiveTime / 2); datagrams.active(clock.Now()) {
			t.Errorf("set back by %v: an old datagram counts", back)
		}
	}
}
