package connect

// Stream sequences on the iOS policy. Every client of the device (each window
// client, the device client and its provider client) keeps a stream manager,
// and the platform opens a StreamSequence on it for each stream hop it lists in
// a StreamOpen: a stream the client is an endpoint of, or one it relays as an
// intermediary. The platform creates such a stream for any contract with
// force_stream, or that names intermediaries (any active client, without its
// consent; the payer pays escrow per hop), so a peer with balance can grow the
// count on any client whose id it knows. Each sequence runs its P2P transports,
// which wait at peer connection admission once the device's p2p budget and
// MaxPeerConnectionCount (14 on iOS) are taken; no ledger charges a sequence or
// a waiting transport. The tests refuse every peer connection (a zero p2p
// budget), so each stream is in the state the fifteenth one is in.
//
// Each round runs in its own synctest bubble and reads its measures at the
// bubble's quiescence: the counts the caps bound (the stream buffer's maps and
// the bubble's goroutines) and the bytes the process retains (the live heap
// after two collections plus the goroutine stacks). Rounds of hundreds of
// streams retain megabytes, so a collection's noise (kilobytes) is negligible
// beside them; the per-stream cost is taken only from such rounds.

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// The window client's sequence buffer size on the iOS policy (the sdk's
// SequenceBufferSize at the packet tunnel's 28-MiB target).
const memoryBoundIosStreamSequenceBufferSize = 18

// A round's bytes give a per-stream cost only when it holds at least this many
// streams: below it a collection's noise is a visible part of the measure.
const memoryBoundIosStreamMeasuredCountMin = 256

// StreamOpens offered between barriers, under maxPendingStreamOpenRequests so
// the open workers keep up and no open is refused as a full queue.
const memoryBoundIosStreamOpenBatchCount = 64

// The platform's answer to the stream manager's authorization clock request,
// at the bubble's time; every other control is refused.
type memoryBoundIosStreamClockOob struct{}

func (self *memoryBoundIosStreamClockOob) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
	var clock *protocol.StreamAuthorization
	if len(frames) == 1 {
		if message, err := FromFrame(frames[0]); err == nil {
			clock, _ = message.(*protocol.StreamAuthorization)
		}
	}
	for _, frame := range frames {
		MessagePoolReturn(frame.MessageBytes)
	}
	if clock == nil || len(clock.ClockId) == 0 {
		callback(nil, errors.New("not supported"))
		return
	}
	response := RequireToFrameWithDefaultProtocolVersion(&protocol.StreamAuthorization{
		ClockId:         clock.ClockId,
		ClockUnixMillis: time.Now().UnixMilli(),
	})
	callback([]*protocol.Frame{response}, nil)
	MessagePoolReturn(response.MessageBytes)
}

// A client with the window client's connect settings on the iOS policy (the
// sdk leaves the stream caps at connect's constants) and a zero p2p budget, so
// every peer connection is refused at admission. Closed when the bubble's test
// ends.
func newMemoryBoundIosStreamClient(t *testing.T) *Client {
	t.Helper()
	settings := DefaultClientSettingsWithBufferSizeAndMemoryTarget(
		memoryBoundIosStreamSequenceBufferSize,
		memoryBoundIosTargetByteCount,
	)
	settings.Log = NewNoopLogger()
	settings.WebRtcSettings.MemoryBudget = NewTransferMemoryBudget(0)
	ctx, cancel := context.WithCancel(context.Background())
	client := NewClient(ctx, NewId(), &memoryBoundIosStreamClockOob{}, settings)
	t.Cleanup(func() {
		cancel()
		if err := client.CloseAndWait(context.Background()); err != nil {
			t.Errorf("close client: %v", err)
		}
	})
	synctest.Wait()
	return client
}

// One StreamOpen as the platform sends it on the control lane: a leased grant
// of the stream's generation.
type memoryBoundIosStreamHop struct {
	streamId      Id
	generation    Id
	sourceId      *Id
	destinationId *Id
}

// Delivers the hops to the client's stream manager the way its control
// receive does, a barrier after each batch; returns at quiescence.
func memoryBoundIosStreamOffer(client *Client, hops []memoryBoundIosStreamHop) {
	for i, hop := range hops {
		open := &protocol.StreamOpen{
			StreamId:                        hop.streamId.Bytes(),
			AuthorizationGeneration:         hop.generation.Bytes(),
			AuthorizationLeaseMillis:        uint32(MaxStreamAuthorizationLease / time.Millisecond),
			AuthorizationDeadlineUnixMillis: time.Now().Add(MaxStreamAuthorizationLease).UnixMilli(),
		}
		if hop.sourceId != nil {
			open.SourceId = hop.sourceId.Bytes()
		}
		if hop.destinationId != nil {
			open.DestinationId = hop.destinationId.Bytes()
		}
		frame := RequireToFrameWithDefaultProtocolVersion(open)
		// the receive callback borrows the frame
		client.streamManager.Receive(SourceId(ControlId), []*protocol.Frame{frame}, Peer{})
		MessagePoolReturn(frame.MessageBytes)
		// the first open waits for the authorization clock; the rest follow it
		if i == 0 || (i+1)%memoryBoundIosStreamOpenBatchCount == 0 {
			synctest.Wait()
		}
	}
	synctest.Wait()
}

// The live sequences and the open requests in flight.
func memoryBoundIosStreamCounts(client *Client) (liveCount int, managedCount int) {
	streamBuffer := client.streamManager.streamBuffer
	streamBuffer.managementStateLock.Lock()
	defer streamBuffer.managementStateLock.Unlock()
	streamBuffer.mutex.Lock()
	defer streamBuffer.mutex.Unlock()
	return len(streamBuffer.streamSequencesByStreamId), len(streamBuffer.managedOpenRequests)
}

// The goroutines of the caller's synctest bubble (a goroutine's header names
// its bubble), so goroutines outside the bubble never count.
func memoryBoundIosStreamBubbleGoroutineCount(t *testing.T) int {
	t.Helper()
	stacks := make([]byte, 1024*1024)
	for {
		n := runtime.Stack(stacks, true)
		if n < len(stacks) {
			stacks = stacks[:n]
			break
		}
		stacks = make([]byte, 2*len(stacks))
	}
	goroutines := strings.Split(string(stacks), "\n\n")
	// the first goroutine is the caller
	header, _, _ := strings.Cut(goroutines[0], "\n")
	start := strings.Index(header, "synctest bubble ")
	if start < 0 {
		t.Fatalf("goroutine scan outside a synctest bubble: %s", header)
	}
	bubble := header[start:]
	bubble = bubble[:strings.IndexAny(bubble, "],")]
	count := 0
	for _, goroutine := range goroutines {
		header, _, _ := strings.Cut(goroutine, "\n")
		if strings.Contains(header, bubble+"]") || strings.Contains(header, bubble+",") {
			count += 1
		}
	}
	return count
}

// One round's measures, taken in its bubble and judged outside it, so a round
// past the bound does not hide the rounds after it.
type memoryBoundIosStreamRound struct {
	kind           string
	inputCount     int
	limit          int
	count          int
	liveCount      int
	goroutineCount int
	retained       memoryBoundIosRetained
}

func (self memoryBoundIosStreamRound) perItemByteCount() int64 {
	return self.retained.byteCount() / int64(max(1, self.count))
}

// Judges the rounds: the count is exactly min(input, limit), nothing bounds it
// earlier, and both what the round retains and what the limit allows (the
// limit times one item's cost, from rounds large enough to measure it) fit the
// unledgered allowance.
func judgeMemoryBoundIosStreamRounds(t *testing.T, owner string, setting string, rounds []memoryBoundIosStreamRound) {
	t.Helper()
	for _, round := range rounds {
		t.Logf("[memory-bound-ios] %s %s input=%d limit=%d count=%d live=%d goroutines=%d heap=%d stack=%d retained=%d per_item=%d limit_bound=%d allowance=%d",
			owner, round.kind, round.inputCount, round.limit, round.count, round.liveCount, round.goroutineCount,
			round.retained.heapByteCount, round.retained.stackByteCount, round.retained.byteCount(),
			round.perItemByteCount(), int64(round.limit)*round.perItemByteCount(), memoryBoundIosUnledgeredByteCount)
	}
	for _, round := range rounds {
		if round.count != min(round.inputCount, round.limit) {
			t.Errorf("%d %s %s for %d stream opens under a cap of %d", round.count, round.kind, owner, round.inputCount, round.limit)
		}
		if memoryBoundIosUnledgeredByteCount < round.retained.byteCount() {
			t.Errorf("%d %s %s retain %d bytes, past the %d an unledgered count may hold on iOS",
				round.count, round.kind, owner, round.retained.byteCount(), memoryBoundIosUnledgeredByteCount)
		}
		if round.count < memoryBoundIosStreamMeasuredCountMin {
			continue
		}
		if bound := int64(round.limit) * round.perItemByteCount(); memoryBoundIosUnledgeredByteCount < bound {
			t.Errorf("%s %d allows %d bytes of %s %s (%d each), past the %d an unledgered count may hold on iOS",
				setting, round.limit, bound, round.kind, owner, round.perItemByteCount(), memoryBoundIosUnledgeredByteCount)
		}
	}
}

// Stream hops for count new streams: endpoint hops name only the source (a
// peer's stream that ends at this client, as a remote client's force_stream
// contract makes on a provider), intermediary hops name both ends (a stream
// this client relays).
func memoryBoundIosStreamNewHops(count int, intermediary bool) []memoryBoundIosStreamHop {
	hops := make([]memoryBoundIosStreamHop, count)
	for i := range hops {
		sourceId := NewId()
		hops[i] = memoryBoundIosStreamHop{
			streamId:   NewId(),
			generation: NewId(),
			sourceId:   &sourceId,
		}
		if intermediary {
			destinationId := NewId()
			hops[i].destinationId = &destinationId
		}
	}
	return hops
}

// Every StreamOpen the platform lists becomes a live StreamSequence with its P2P
// transports and goroutines (two for an endpoint, five for an intermediary),
// up to the constant maxLiveStreamSequences (1024), which the sdk's iOS policy
// cannot change. Waiting at peer connection admission, the sequences are
// charged to no ledger. Rounds of 16, 512 and 1100 opens hold exactly
// min(opens, 1024) sequences; what they retain must fit
// memoryBoundIosUnledgeredByteCount, as must the cap times one sequence.
func TestMemoryBoundIosStreamLiveSequencesFitTheUnledgeredAllowance(t *testing.T) {
	t.Skip("UNBOUNDED on main: maxLiveStreamSequences is a constant 1024 that the iOS policy cannot scale " +
		"and no ledger charges a stream sequence waiting at peer connection admission")
	GetMessagePoolAggregateStats()
	rounds := []memoryBoundIosStreamRound{}
	for _, intermediary := range []bool{false, true} {
		for _, openCount := range []int{16, 512, 1100} {
			synctest.Test(t, func(t *testing.T) {
				client := newMemoryBoundIosStreamClient(t)
				hops := memoryBoundIosStreamNewHops(openCount, intermediary)
				goroutineCount := memoryBoundIosStreamBubbleGoroutineCount(t)
				before := readMemoryBoundIosRetained()
				memoryBoundIosStreamOffer(client, hops)
				after := readMemoryBoundIosRetained()
				liveCount, _ := memoryBoundIosStreamCounts(client)
				kind := "endpoint"
				if intermediary {
					kind = "intermediary"
				}
				rounds = append(rounds, memoryBoundIosStreamRound{
					kind:           kind,
					inputCount:     openCount,
					limit:          maxLiveStreamSequences,
					count:          liveCount,
					liveCount:      liveCount,
					goroutineCount: memoryBoundIosStreamBubbleGoroutineCount(t) - goroutineCount,
					retained:       after.since(before),
				})
			})
		}
	}
	judgeMemoryBoundIosStreamRounds(t, "stream sequences", "maxLiveStreamSequences", rounds)
}

// A StreamOpen that replaces a live stream id's sequence (new endpoints for the
// same grant) takes the sequence out of the live index and joins its teardown
// on an open worker before it publishes the replacement. While those joins are
// held (beforeRetiredStreamJoinForTest, as a transport teardown that does not
// return holds them), every request keeps its open worker and the retired
// sequence it is joining, which no longer counts toward maxLiveStreamSequences.
// Only the constant maxManagedStreamOpenRequests (1024) bounds them: rounds of
// 16, 512 and 1100 replacing opens (past the live cap, the rest open new
// stream ids) hold exactly min(opens, 1024) requests; what they retain, the
// retired sequences included, must fit memoryBoundIosUnledgeredByteCount, as
// must the cap times one request.
func TestMemoryBoundIosStreamHeldReplacementsFitTheUnledgeredAllowance(t *testing.T) {
	t.Skip("UNBOUNDED on main: maxManagedStreamOpenRequests is a constant 1024 that the iOS policy cannot scale " +
		"and a held replacement keeps its open worker and the retired sequence outside the live cap")
	GetMessagePoolAggregateStats()
	rounds := []memoryBoundIosStreamRound{}
	for _, openCount := range []int{16, 512, 1100} {
		synctest.Test(t, func(t *testing.T) {
			client := newMemoryBoundIosStreamClient(t)
			streamBuffer := client.streamManager.streamBuffer
			hops := memoryBoundIosStreamNewHops(min(openCount, maxLiveStreamSequences), false)
			goroutineCount := memoryBoundIosStreamBubbleGoroutineCount(t)
			before := readMemoryBoundIosRetained()
			memoryBoundIosStreamOffer(client, hops)

			release := make(chan struct{})
			streamBuffer.beforeRetiredStreamJoinForTest = func(*StreamSequence) {
				<-release
			}
			// runs before the client's close, which joins the open workers
			t.Cleanup(func() {
				close(release)
			})
			replacements := make([]memoryBoundIosStreamHop, 0, openCount)
			for _, hop := range hops {
				sourceId := NewId()
				replacements = append(replacements, memoryBoundIosStreamHop{
					streamId:   hop.streamId,
					generation: hop.generation,
					sourceId:   &sourceId,
				})
			}
			replacements = append(replacements, memoryBoundIosStreamNewHops(openCount-len(hops), false)...)
			memoryBoundIosStreamOffer(client, replacements)
			after := readMemoryBoundIosRetained()
			liveCount, managedCount := memoryBoundIosStreamCounts(client)
			rounds = append(rounds, memoryBoundIosStreamRound{
				kind:           "held replacement",
				inputCount:     openCount,
				limit:          maxManagedStreamOpenRequests,
				count:          managedCount,
				liveCount:      liveCount,
				goroutineCount: memoryBoundIosStreamBubbleGoroutineCount(t) - goroutineCount,
				retained:       after.since(before),
			})
		})
	}
	judgeMemoryBoundIosStreamRounds(t, "open requests", "maxManagedStreamOpenRequests", rounds)
}
