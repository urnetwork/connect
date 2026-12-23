// The pump queue expires by a timer its consumer keeps pending, so a server
// translating a flood of dns requests does not move a timer for each of them:
// moving one makes the runtime walk a P's whole timer heap once the moved
// deadline arrives (server LBALTOPT2 §3.4).
package connect

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A server translation in a synctest bubble, its requests fed straight into
// the socket, and how often its pump consumer armed the expiry.
type pumpExpiryTestServer struct {
	conn        *memoryPacketConn
	translation *packetTranslation
	tld         []byte
	peer        *memoryPacketConn
	added       chan *pumpItem
	arms        chan int
	nextId      uint16
}

func newPumpExpiryTestServer(t *testing.T, ctx context.Context, stateTimeout time.Duration) *pumpExpiryTestServer {
	t.Helper()
	tld := []byte("pt.example.")
	network := newMemoryPacketNetwork()
	settings := dnsCarrierTestSettings(tld)
	settings.DnsStateTimeout = stateTimeout
	conn := network.listen(dnsCarrierTestAddr("192.0.2.1", 4053))
	translation, err := NewPacketTranslation(ctx, PacketTranslationModeDecode53RequireDnsPump, conn, settings)
	if err != nil {
		t.Fatal(err)
	}
	server := &pumpExpiryTestServer{
		conn:        conn,
		translation: translation,
		tld:         tld,
		peer:        network.listen(dnsCarrierTestAddr("192.0.2.10", 40000)),
		added:       make(chan *pumpItem, 4096),
		arms:        make(chan int, 4096),
	}
	// set before any datagram reaches the read loop, which orders the writes
	// before the pump consumer's reads of them
	translation.pumpExpiryArmsForTest = func(arms int) {
		server.arms <- arms
	}
	translation.pumpAddedForTest = func(item *pumpItem, limit bool) {
		if limit {
			t.Error("a test request hit the pump queue limit")
		}
		server.added <- item
	}
	return server
}

// Sends one header-only request and waits for the consumer to queue it. The
// arms counted before it are drained, and the last one is returned.
func (self *pumpExpiryTestServer) request(t *testing.T) (arms int) {
	t.Helper()
	self.nextId++
	buf := make([]byte, dnsCarrierCodecByteCount)
	_, datagram, err := encodeDnsRequest(self.nextId, dnsCarrierTestHeader(byte(self.nextId), 0, 0), nil, buf, self.tld)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.peer.WriteTo(datagram, self.conn.addr); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	select {
	case <-self.added:
	default:
		t.Fatal("a request did not reach the pump queue")
	}
	for {
		select {
		case arms = <-self.arms:
		default:
			return arms
		}
	}
}

// A request with a pending expiry does not move it: the consumer arms once and
// keeps it pending, where it stopped and reset the timer for every request.
func TestPacketTranslationPumpExpiryIsArmedOncePerPendingDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		server := newPumpExpiryTestServer(t, ctx, time.Minute)
		defer server.translation.Close()

		for i := range 200 {
			if arms := server.request(t); arms != 1 {
				t.Fatalf("the expiry was armed %d times after %d requests, want once", arms, i+1)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// A request whose expiry passed while requests came fires once, arms again for
// the next entry and leaves nothing behind. Expiry neither comes early nor late
// when no request comes.
func TestPacketTranslationPumpExpiryRunsOnTimeWithoutRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		const stateTimeout = 5 * time.Second
		server := newPumpExpiryTestServer(t, ctx, stateTimeout)
		defer server.translation.Close()
		queue := server.translation.dnsPumpQueue
		oldest := func() time.Duration {
			queueOldest, ok := queue.OldestUpdateTime()
			if !ok {
				return -1
			}
			return time.Since(queueOldest)
		}
		queuedCount := func() int {
			queue.stateLock.Lock()
			defer queue.stateLock.Unlock()
			return len(queue.orderedItems)
		}

		// three requests, a second apart
		start := time.Now()
		for range 3 {
			server.request(t)
			time.Sleep(time.Second)
		}
		if queued := queuedCount(); queued != 3 {
			t.Fatalf("queued %d items, want 3", queued)
		}

		// the third request left 3 s ago, the first expires 2 s from now
		time.Sleep(2*time.Second - time.Nanosecond)
		synctest.Wait()
		if queued := queuedCount(); queued != 3 {
			t.Fatalf("an item expired before its timeout, %d left at %s", queued, time.Since(start))
		}
		for i := range 3 {
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			if queued := queuedCount(); queued != 2-i {
				t.Fatalf("%d items left after the %d-th expiry at %s, want %d", queued, i+1, time.Since(start), 2-i)
			}
			if age := oldest(); age != -1 && stateTimeout <= age {
				t.Fatalf("an expired item aged %s stays queued", age)
			}
			time.Sleep(time.Second - time.Nanosecond)
			synctest.Wait()
		}
		if _, ok := queue.OldestUpdateTime(); ok {
			t.Fatal("the drained pump queue still has state")
		}

		// after a quiet spell the next request arms again
		server.request(t)
		time.Sleep(stateTimeout + time.Second)
		synctest.Wait()
		if queued := queuedCount(); queued != 0 {
			t.Fatalf("%d items outlived the timeout after a quiet spell", queued)
		}
	})
}

// The consumer's timer work among a server's pending timers: "move" stops and
// resets the pending timer for every request, as the consumer did; "keep" is
// the pump queue's dnsExpiryTimer. Every request wants an expiry a little
// ahead, as a full queue's oldest entry does. The background timers are spread
// over every P's heap and scattered through memory, as a server's are, because
// a heap walk's cost is a cache miss per timer. The producer spins to pace the
// requests, and the process CPU per op includes that and the walks.
func BenchmarkPumpExpiryArmAmongManyTimers(b *testing.B) {
	const backgroundCount = 400_000
	const fillerByteCount = 512
	const requestGap = 125 * time.Microsecond
	const expiryAhead = 200 * time.Microsecond
	workers := runtime.GOMAXPROCS(0)
	background := make([][]*time.Timer, workers)
	filler := make([][][]byte, workers)
	var setup sync.WaitGroup
	for w := 0; w < workers; w += 1 {
		setup.Add(1)
		go func() {
			defer setup.Done()
			for i := 0; i < backgroundCount/workers; i += 1 {
				background[w] = append(background[w], time.AfterFunc(time.Hour+time.Duration(i)*time.Millisecond, func() {}))
				filler[w] = append(filler[w], make([]byte, fillerByteCount))
				if i%1024 == 0 {
					runtime.Gosched()
				}
			}
		}()
	}
	setup.Wait()
	defer func() {
		for _, timers := range background {
			for _, timer := range timers {
				timer.Stop()
			}
		}
		runtime.KeepAlive(filler)
	}()

	move := func(requests <-chan time.Time) {
		timer := time.NewTimer(time.Hour)
		timer.Stop()
		defer timer.Stop()
		var expiry <-chan time.Time
		for {
			select {
			case deadline, ok := <-requests:
				if !ok {
					return
				}
				if !timer.Stop() && expiry != nil {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(max(0, time.Until(deadline)))
				expiry = timer.C
			case <-expiry:
				expiry = nil
			}
		}
	}
	keep := func(requests <-chan time.Time) {
		timer := newDnsExpiryTimer()
		defer timer.stop()
		var expiry <-chan time.Time
		for {
			select {
			case deadline, ok := <-requests:
				if !ok {
					return
				}
				expiry = timer.armBy(deadline)
			case <-expiry:
				timer.fired()
				expiry = nil
			}
		}
	}
	for _, c := range []struct {
		name    string
		consume func(<-chan time.Time)
	}{{"move", move}, {"keep", keep}} {
		b.Run(c.name, func(b *testing.B) {
			requests := make(chan time.Time, 256)
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.consume(requests)
			}()
			startCpu := processCpu()
			b.ResetTimer()
			for i := 0; i < b.N; i += 1 {
				requests <- time.Now().Add(expiryAhead)
				for next := time.Now().Add(requestGap); time.Now().Before(next); {
				}
			}
			close(requests)
			<-done
			b.StopTimer()
			b.ReportMetric(float64(processCpu()-startCpu)/float64(b.N), "cpu-ns/op")
		})
	}
}
