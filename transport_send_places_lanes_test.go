// How the lanes of one client share a connection (sendPlaces).
package connect

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// What the lanes below send in one message: an upload several packets, another one packet
// by packet, and an app that downloads its acknowledgements.
const (
	sendPlacesTestUpload = 11400
	sendPlacesTestPacket = 1240
	sendPlacesTestAcks   = 560
)

// What each lane had of the line.
type sendPlacesTestLane struct {
	share float64
	// the longest time that it sent nothing
	longest time.Duration
}

// The lanes of one client on one connection of 1 Mbit/s, for a minute. Each always has
// another message of its size, and its peer confirms each one 50ms after the line has
// carried it. The writer takes what is ready up to its batch. With unsent it waits until
// its socket holds less than that (TcpSocketRoom), and has written the batch at once.
// Without, a write lasts as long as the line needs, as on a socket that is full, or a quic
// stream.
func runSendPlacesTestLanes(t *testing.T, settings *ClientSettings, smallCount int, transportType TransportType, unsent int64, byteCounts ...int) []sendPlacesTestLane {
	lanes := make([]sendPlacesTestLane, len(byteCounts))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		settings.EncryptionSettings.Mode = EncryptionModeOff
		settings.ControlPingTimeout = 0
		settings.Log = NewNoopLogger()
		settings.beforeClientKeyPublishForTest = func() { <-ctx.Done() }
		settings.ContractManagerSettings = DefaultContractManagerSettingsNoNetworkEvents()
		client := NewClient(ctx, NewId(), NewNoContractClientOob(), settings)
		places := newSendPlaces(smallCount)
		route := places.newQueue()
		client.RouteManager().UpdateTransportWithProperties(NewSendGatewayTransportWithType(transportType), []Route{route}, TransferCarrierProperties{sendPlaces: places})

		peers, last := make([]Id, len(lanes)), make([]time.Time, len(lanes))
		for index := range peers {
			peers[index], last[index] = NewId(), time.Now()
			client.ContractManager().AddNoContractPeer(peers[index])
		}
		var stateLock sync.Mutex
		sent, total, counts := make([]int, len(lanes)), 0, true
		note := func(index int) {
			lanes[index].longest = max(lanes[index].longest, time.Since(last[index]))
			last[index] = time.Now()
		}
		carry := func(message []byte) {
			time.Sleep(time.Duration(len(message)) * 8 * time.Microsecond)
			transferFrame := &protocol.TransferFrame{}
			if err := ProtoUnmarshal(message, transferFrame); err != nil {
				t.Error(err)
				return
			}
			destination, _ := IdFromBytes(transferFrame.TransferPath.DestinationId)
			index := slices.Index(peers, destination)
			if index < 0 {
				return
			}
			pack := decodeSendPackLifecycleWirePack(t, message)
			stateLock.Lock()
			defer stateLock.Unlock()
			if counts {
				sent[index] += len(message)
				total += len(message)
				note(index)
			}
			ack := &protocol.Ack{MessageId: pack.MessageId, SequenceId: pack.SequenceId}
			time.AfterFunc(50*time.Millisecond, func() { client.sendBuffer.Ack(destination, ack, 0) })
		}

		lineCtx, endLine := context.WithCancel(context.Background())
		var line, senders sync.WaitGroup
		socket, carried := make(chan []byte, 1024), make(chan struct{}, 1)
		var unsentByteCount atomic.Int64
		line.Go(func() {
			for message := range socket {
				carry(message)
				unsentByteCount.Add(-int64(len(message)))
				MessagePoolReturn(message)
				select {
				case carried <- struct{}{}:
				default:
				}
			}
		})
		line.Go(func() {
			defer close(socket)
			for {
				if 0 < unsent && unsent <= unsentByteCount.Load() {
					// the system tells of the room at half of it
					for unsent/2 < unsentByteCount.Load() {
						<-carried
					}
				}
				var batch [][]byte
				select {
				case message := <-route:
					batch = append(batch, message)
				case <-lineCtx.Done():
					return
				}
				for byteCount, more := len(batch[0]), true; more && platformWebSocketWriteBatchCanDrain(len(batch), byteCount); {
					select {
					case message := <-route:
						batch, byteCount = append(batch, message), byteCount+len(message)
					default:
						more = false
					}
				}
				for _, message := range batch {
					if 0 < unsent {
						unsentByteCount.Add(int64(len(message)))
						socket <- MessagePoolCopy(message)
					} else {
						carry(message)
					}
				}
				for _, message := range batch {
					returnLaneMessage(message, places)
				}
			}
		})
		for index, peer := range peers {
			for range 12 {
				senders.Go(func() {
					for ctx.Err() == nil {
						frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: strings.Repeat("x", byteCounts[index])})
						if !client.SendWithTimeout(frame, peer, func(error) {}, time.Second) {
							MessagePoolReturn(frame.MessageBytes)
						}
					}
				})
			}
		}
		time.Sleep(time.Minute)
		func() {
			stateLock.Lock()
			defer stateLock.Unlock()
			counts = false
			for index := range lanes {
				lanes[index].share = float64(sent[index]) / float64(max(1, total))
				note(index)
			}
		}()
		cancel()
		client.CloseAndWait(context.Background())
		senders.Wait()
		time.Sleep(time.Second)
		endLine()
		line.Wait()
		for 0 < len(route) {
			takeTestSendMessage(t, route, places)
		}
		places.requireFree(t)
	})
	return lanes
}

// Calls test for a phone and a computer, with one processor and with four, on an H1
// connection that waits for room in its socket, on one whose system does not tell of it,
// and on H3.
func forEachSendPlacesTestConnection(t *testing.T, test func(t *testing.T, leastShare float64, run func(byteCounts ...int) []sendPlacesTestLane)) {
	// the pool and its counters are not of virtual time
	GetMessagePoolAggregateStats()
	unsent := int64(DefaultPlatformTransportSettings().TcpSocketBuffer.UnsentByteCount)
	for _, connection := range []struct {
		name          string
		transportType TransportType
		unsent        int64
	}{
		{name: "h1", transportType: TransportTypeH1, unsent: unsent},
		{name: "h1 that does not wait for room", transportType: TransportTypeH1},
		{name: "h3", transportType: TransportTypeH3},
	} {
		for _, device := range []struct {
			name       string
			settings   func() *ClientSettings
			smallCount int
			// what an upload has of the line beside small messages
			leastShare float64
		}{
			{name: "phone", smallCount: testPhoneSmallSendPlaceCount, leastShare: 0.3, settings: func() *ClientSettings { return DefaultClientSettingsWithBufferSizeAndMemoryTarget(16, mib(32)) }},
			{name: "computer", smallCount: DefaultPlatformTransportSettings().smallSendPlaceCount(), leastShare: 0.15, settings: DefaultClientSettings},
		} {
			for _, procs := range []int{1, 4} {
				t.Run(fmt.Sprintf("%s/%s/%d", connection.name, device.name, procs), func(t *testing.T) {
					defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
					test(t, device.leastShare, func(byteCounts ...int) []sendPlacesTestLane {
						return runSendPlacesTestLanes(t, device.settings(), device.smallCount, connection.transportType, connection.unsent, byteCounts...)
					})
				})
			}
		}
	}
}

// An upload keeps going beside a lane that always has a small message ready. An even share
// would be half of the line. Before the places, on H1 it had 72 to 78 % on a computer, and
// 0 to 52 % on a phone, where it stood still for up to a minute; on H3 it had 88 to 91 %.
func TestPlatformUploadKeepsItsShareOfTheLineBesideSmallMessages(t *testing.T) {
	forEachSendPlacesTestConnection(t, func(t *testing.T, leastShare float64, run func(byteCounts ...int) []sendPlacesTestLane) {
		for _, small := range []int{sendPlacesTestPacket, sendPlacesTestAcks} {
			lanes := run(sendPlacesTestUpload, small)
			if lanes[0].share < leastShare {
				t.Errorf("beside messages of %d bytes the upload had %.1f%% of the line and stood still for %v, want %.0f%% at least", small, 100*lanes[0].share, lanes[0].longest, 100*leastShare)
			}
			t.Logf("beside messages of %d bytes: %.3v", small, lanes)
		}
	})
}

// Four uploads, each on a lane of its own, share the line.
func TestPlatformUploadsOnTheirOwnLanesShareTheLine(t *testing.T) {
	forEachSendPlacesTestConnection(t, func(t *testing.T, _ float64, run func(byteCounts ...int) []sendPlacesTestLane) {
		lanes := run(sendPlacesTestUpload, sendPlacesTestUpload, sendPlacesTestUpload, sendPlacesTestUpload)
		for index, lane := range lanes {
			if lane.share < 1.0/8 {
				t.Errorf("upload %d had %.1f%% of the line and stood still for %v, want an eighth at least", index, 100*lane.share, lane.longest)
			}
		}
		t.Logf("%.3v", lanes)
	})
}
