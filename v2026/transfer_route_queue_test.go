package connect

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// A route queue for selector tests: up to bound messages behind a head and a
// tail of one slot each, with every call counted. A send route is its tail, a
// receive route its head.
type testRouteQueue struct {
	head chan []byte
	tail chan []byte

	stateLock     sync.Mutex
	bound         int
	messages      [][]byte
	trySendCount  int
	sentCount     int
	receivedCount int
}

func newTestRouteQueue(bound int) *testRouteQueue {
	return &testRouteQueue{
		head:  make(chan []byte, 1),
		tail:  make(chan []byte, 1),
		bound: bound,
	}
}

func (self *testRouteQueue) TrySend(message []byte) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.trySendCount += 1
	if self.bound <= len(self.messages) {
		return false
	}
	self.messages = append(self.messages, message)
	return true
}

func (self *testRouteQueue) Sent() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.sentCount += 1
	select {
	case message := <-self.tail:
		self.messages = append(self.messages, message)
	default:
	}
}

func (self *testRouteQueue) Received() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.receivedCount += 1
	self.fillHeadWithLock()
}

// Moves the oldest message into an empty head.
func (self *testRouteQueue) fillHead() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.fillHeadWithLock()
}

func (self *testRouteQueue) fillHeadWithLock() {
	if len(self.messages) == 0 {
		return
	}
	select {
	case self.head <- self.messages[0]:
		self.messages = self.messages[1:]
	default:
	}
}

func (self *testRouteQueue) counts() (trySendCount int, sentCount int, receivedCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.trySendCount, self.sentCount, self.receivedCount
}

func (self *testRouteQueue) queued() [][]byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([][]byte{}, self.messages...)
}

// Waits until a write holds the selector's write mutex, which only the
// blocking path takes.
func waitForBlockedRouteWrite(t *testing.T, selector *MultiRouteSelector) {
	deadline := time.Now().Add(5 * time.Second)
	for selector.writeMutex.TryLock() {
		selector.writeMutex.Unlock()
		if deadline.Before(time.Now()) {
			t.Fatal("write did not enter the blocked selector path")
		}
		runtime.Gosched()
	}
}

// Waits until a read is parked in the selector's blocking select.
func waitForParkedRouteRead(t *testing.T) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		buf := make([]byte, 1024*1024)
		for {
			n := runtime.Stack(buf, true)
			if n < len(buf) {
				buf = buf[:n]
				break
			}
			buf = make([]byte, 2*len(buf))
		}
		for _, goroutine := range strings.Split(string(buf), "\n\n") {
			lines := strings.Split(goroutine, "\n")
			if !strings.Contains(lines[0], "[select") {
				continue
			}
			for _, line := range lines[1:] {
				if strings.HasPrefix(line, "github.com/urnetwork/connect/v2026.(*MultiRouteSelector).readWithCarrier") {
					return
				}
			}
		}
		if deadline.Before(time.Now()) {
			t.Fatal("read did not park in the blocking select")
		}
		runtime.Gosched()
	}
}

// A write to a queue route with room goes into the queue through TrySend and
// leaves the route channel, its tail, empty.
func TestMultiRouteWriterSendsThroughRouteQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	selector := NewMultiRouteSelector(ctx, "route-queue-send", nil, DestinationId(NewId()), false)
	defer selector.Close()
	queue := newTestRouteQueue(2)
	selector.updateTransportWithProperties(
		NewSendGatewayTransport(),
		[]Route{queue.tail},
		TransferCarrierProperties{RouteQueue: queue},
	)

	first := []byte("first")
	second := []byte("second")
	for _, message := range [][]byte{first, second} {
		if err := selector.Write(ctx, message, time.Second); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	queued := queue.queued()
	if len(queued) != 2 || &queued[0][0] != &first[0] || &queued[1][0] != &second[0] {
		t.Fatalf("queued %q, want first then second", queued)
	}
	if 0 < len(queue.tail) {
		t.Fatal("a write with room in the queue used the route channel")
	}
	trySendCount, sentCount, _ := queue.counts()
	if trySendCount != 2 || sentCount != 0 {
		t.Fatalf("trySend=%d sent=%d, want 2 and 0", trySendCount, sentCount)
	}
}

// A write to full queue routes waits on their channels, as on full channels,
// and the route that takes it is told with Sent before the write returns: with
// one route the static select, with three the reflect select.
func TestMultiRouteWriterBlockedRouteQueueWriteCallsSent(t *testing.T) {
	for _, routeCount := range []int{1, 3} {
		ctx, cancel := context.WithCancel(context.Background())
		selector := NewMultiRouteSelector(ctx, "route-queue-blocked-send", nil, DestinationId(NewId()), false)
		queues := []*testRouteQueue{}
		for range routeCount {
			// a full queue whose tail holds one more message
			queue := newTestRouteQueue(1)
			queue.messages = append(queue.messages, []byte("queued"))
			queue.tail <- []byte("tail")
			queues = append(queues, queue)
			selector.updateTransportWithProperties(
				NewSendGatewayTransport(),
				[]Route{queue.tail},
				TransferCarrierProperties{RouteQueue: queue},
			)
		}

		message := []byte("blocked")
		writeErr := make(chan error, 1)
		go func() {
			writeErr <- selector.Write(ctx, message, 5*time.Second)
		}()
		waitForBlockedRouteWrite(t, selector)
		// the last queue admits its tail, as a queue that had room would
		taken := queues[routeCount-1]
		if got := <-taken.tail; string(got) != "tail" {
			t.Fatalf("routes=%d: tail held %q", routeCount, got)
		}
		if err := <-writeErr; err != nil {
			t.Fatalf("routes=%d: write: %v", routeCount, err)
		}
		for i, queue := range queues {
			trySendCount, sentCount, _ := queue.counts()
			wantSentCount := 0
			if queue == taken {
				wantSentCount = 1
			}
			if trySendCount != 2 || sentCount != wantSentCount {
				t.Fatalf("routes=%d queue %d: trySend=%d sent=%d, want 2 and %d", routeCount, i, trySendCount, sentCount, wantSentCount)
			}
		}
		// Sent moved the write's message from the tail into the queue
		queued := taken.queued()
		if len(queued) != 2 || &queued[1][0] != &message[0] || 0 < len(taken.tail) {
			t.Fatalf("routes=%d: queued %q, tail %d", routeCount, queued, len(taken.tail))
		}
		selector.Close()
		cancel()
	}
}

// Every read from a queue route is followed by Received, which refills the
// head: the non-blocking pass, the static select (one route) and the reflect
// select (three routes).
func TestMultiRouteReaderRouteQueueCallsReceived(t *testing.T) {
	for _, routeCount := range []int{1, 3} {
		ctx, cancel := context.WithCancel(context.Background())
		selector := NewMultiRouteSelector(ctx, "route-queue-receive", nil, DestinationId(NewId()), false)
		queues := []*testRouteQueue{}
		for range routeCount {
			queue := newTestRouteQueue(4)
			queues = append(queues, queue)
			selector.updateTransportWithProperties(
				NewReceiveGatewayTransport(),
				[]Route{queue.head},
				TransferCarrierProperties{RouteQueue: queue},
			)
		}
		queue := queues[0]

		// ready messages: the non-blocking pass, each read refilling the head
		messages := [][]byte{[]byte("a"), []byte("b"), []byte("c")}
		queue.messages = append(queue.messages, messages...)
		queue.fillHead()
		for i, message := range messages {
			got, err := selector.Read(ctx, time.Second)
			if err != nil {
				t.Fatalf("routes=%d read %d: %v", routeCount, i, err)
			}
			if &got[0] != &message[0] {
				t.Fatalf("routes=%d read %d: %q, want %q", routeCount, i, got, message)
			}
		}
		if _, _, receivedCount := queue.counts(); receivedCount != len(messages) {
			t.Fatalf("routes=%d: received=%d, want %d", routeCount, receivedCount, len(messages))
		}

		// a waiting read: the blocking select
		late := []byte("late")
		readResult := make(chan []byte, 1)
		go func() {
			got, err := selector.Read(ctx, 5*time.Second)
			if err != nil {
				t.Errorf("routes=%d late read: %v", routeCount, err)
			}
			readResult <- got
		}()
		waitForParkedRouteRead(t)
		queue.head <- late
		if got := <-readResult; len(got) == 0 || &got[0] != &late[0] {
			t.Fatalf("routes=%d: late read %q", routeCount, got)
		}
		if _, _, receivedCount := queue.counts(); receivedCount != len(messages)+1 {
			t.Fatalf("routes=%d: received=%d, want %d", routeCount, receivedCount, len(messages)+1)
		}
		selector.Close()
		cancel()
	}
}

// A queue backs exactly one route.
func TestRouteManagerRefusesRouteQueueWithManyRoutes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	routeManager := NewRouteManager(ctx, "route-queue-many-routes")
	queue := newTestRouteQueue(1)
	panicked := func() (panicked bool) {
		defer func() {
			panicked = recover() != nil
		}()
		routeManager.UpdateTransportWithProperties(
			NewSendGatewayTransport(),
			[]Route{queue.tail, make(Route, 1)},
			TransferCarrierProperties{RouteQueue: queue},
		)
		return false
	}()
	if !panicked {
		t.Fatal("a route queue was published with two routes")
	}
}
