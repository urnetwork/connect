package connect

// How soon names are answered once a tunnel that carried nothing for a while
// is back, and beside DoH servers that never answer. The mux and its DoH
// client are the product's, down to the dial of its tun (raceTunDialContext
// with upgradeMuxTunSettings); the network stack and the tunnel under that
// are a model in virtual time (dnsOutagePath), so every time is exact.

import (
	"context"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The tunnel as the connects of the tun's stack meet it. A connect sends its
// syn at once and then 1, 3, 7, 15 and 31s after, as the stack does (gVisor
// doubles its first timeout of 1s, and no setting of the tun caps it): a syn
// sent while the tunnel is away, or to a dead server, is lost, and the first
// that is not is answered after connectTime. The server then takes
// handshakeTime to answer the hello, and answers requests at once. Safe for
// concurrent use.
type dnsOutagePath struct {
	stateLock     sync.Mutex
	away          bool
	deadHosts     map[string]bool
	connectTime   time.Duration
	handshakeTime time.Duration
	servers       []net.Conn
	// the context of every connect, and the most that waited at once
	// (waitingWithLock)
	dials       map[context.Context]bool
	mostDialing int
	synCount    int
}

// The tun's dial (Tun.DialContext), over the model of its stack.
func (self *dnsOutagePath) dialContext(ctx context.Context, network string, address string, serve func(net.Conn)) (net.Conn, error) {
	tunSettings := upgradeMuxTunSettings(nil, NewNoopLogger())
	return raceTunDialContext(ctx, context.Background(), network, address,
		tunSettings.DialRace, tunSettings.DialRaceTimeout, tunSettings.DialTimeout,
		func(ctx context.Context, network string, address string) (net.Conn, error) {
			return self.connect(ctx, address, serve)
		})
}

func (self *dnsOutagePath) connect(ctx context.Context, address string, serve func(net.Conn)) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.dials == nil {
			self.dials = map[context.Context]bool{}
		}
		self.dials[ctx] = true
		self.mostDialing = max(self.mostDialing, self.waitingWithLock())
	}()
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.dials, ctx)
	}()
	// sends one syn, and reports whether it arrives and how long its answer
	// takes
	syn := func() (time.Duration, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.synCount += 1
		return self.connectTime, !self.away && !self.deadHosts[host]
	}
	wait := func(timeout time.Duration) error {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for synTimeout := time.Second; ; synTimeout *= 2 {
		connectTime, arrives := syn()
		if arrives {
			if err := wait(connectTime); err != nil {
				return nil, err
			}
			break
		}
		if err := wait(synTimeout); err != nil {
			return nil, err
		}
	}
	client, server := net.Pipe()
	handshakeTime := func() time.Duration {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.servers = append(self.servers, server)
		return self.handshakeTime
	}()
	go func() {
		// the hello waits in the pipe until the server reads it
		time.Sleep(handshakeTime)
		serve(server)
	}()
	return client, nil
}

// The connects that wait now. One that its dial has ended counts no more: the
// dial returns without waiting for it to close its socket, so for that instant
// the next connect is there beside it. The caller holds stateLock.
func (self *dnsOutagePath) waitingWithLock() int {
	waiting := 0
	for ctx := range self.dials {
		if ctx.Err() == nil {
			waiting += 1
		}
	}
	return waiting
}

// Takes the tunnel away, with the connections it carried.
func (self *dnsOutagePath) leave() {
	servers := func() []net.Conn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.away = true
		servers := self.servers
		self.servers = nil
		return servers
	}()
	for _, server := range servers {
		server.Close()
	}
}

func (self *dnsOutagePath) comeBack() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.away = false
}

// The tunnel is slow from now on.
func (self *dnsOutagePath) slow(connectTime time.Duration, handshakeTime time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.connectTime = connectTime
	self.handshakeTime = handshakeTime
}

// The connects that wait now, the most that waited at once since the last
// call, and the syns sent since.
func (self *dnsOutagePath) takeDials() (dialing int, mostDialing int, synCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	dialing, mostDialing, synCount = self.waitingWithLock(), self.mostDialing, self.synCount
	self.mostDialing = dialing
	self.synCount = 0
	return dialing, mostDialing, synCount
}

// A mux whose tunnel DoH dials its servers over path (newDnsDialedMux).
func newDnsOutageMux(t *testing.T, path *dnsOutagePath, dohUrls ...string) *dnsFailoverMux {
	t.Helper()
	return newDnsDialedMux(t, dohUrls, path.dialContext)
}

// Root cause: a lookup that started before the tunnel's first answer had no
// cap, and none came to it once the tunnel answered others: beside two servers
// that never answer it kept its request slots for the dial's whole 30s, and
// its connects as long, though the other servers answered at once. Pinned: an
// address and an HTTPS question that asked the two dead servers are answered
// 4s after the tunnel's first answer, the cap of any lookup from then on
// (DnsUpgradeSettings.WarmAttemptTimeout), and the connects to the dead servers
// end 5s after it (DohDialTimeout).
func TestDnsNamesBesideDeadServersAreAnsweredSoonAfterTheTunnelAnswers(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		path := &dnsOutagePath{deadHosts: map[string]bool{
			dnsFailoverHost(t, dnsFailoverServerA): true,
			dnsFailoverHost(t, dnsFailoverServerB): true,
		}}
		harness := newDnsOutageMux(t, path, dnsFailoverServerA, dnsFailoverServerB, dnsFailoverServerC, dnsFailoverServerD)
		defer harness.close()

		harness.order(dnsFailoverServerA, dnsFailoverServerB, dnsFailoverServerC, dnsFailoverServerD)
		harness.send("page-000.example", dnsmessage.TypeA, 0x0c01)
		harness.send("page-000.example", dnsTypeHttps, 0x0c02)
		// both of their servers are asked
		time.Sleep(time.Second)
		synctest.Wait()
		if dialing, _, _ := path.takeDials(); dialing < 2 {
			t.Fatalf("%d connects wait for the two dead servers, want both", dialing)
		}

		harness.order(dnsFailoverServerC, dnsFailoverServerD, dnsFailoverServerA, dnsFailoverServerB)
		answerTime := time.Now()
		harness.send("page-001.example", dnsmessage.TypeA, 0x0c03)
		synctest.Wait()
		if elapsed, ok := harness.answeredAfter(0x0c03, answerTime); !ok || elapsed != 0 {
			t.Fatalf("a live server's answer: %v after %v, want one at once", ok, elapsed)
		}

		time.Sleep(4 * time.Second)
		synctest.Wait()
		for _, id := range []uint16{0x0c01, 0x0c02} {
			if elapsed, ok := harness.answeredAfter(id, answerTime); !ok || elapsed != 4*time.Second {
				t.Errorf("question %#x that asked two dead servers: answered %v, %v after the tunnel's first answer, want 4s", id, ok, elapsed)
			}
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if dialing, _, _ := path.takeDials(); dialing != 0 {
			t.Errorf("%d connects still wait for dead servers 5s after the tunnel's first answer, want none", dialing)
		}
	})
}

// An answer that arrives while a dial or a lookup is about to wait for one is
// not missed: the cap is read again after the wait is set up.
func TestDohPathCapSeesAnAnswerThatArrivesAsItStartsToWait(t *testing.T) {
	pathCap := time.Duration(0)
	timeout, proven := dohPathCap(
		func() time.Duration { return pathCap },
		func() context.Context {
			// the answer, before the caller has the context to wait on
			pathCap = 4 * time.Second
			return context.Background()
		},
	)
	if timeout != 4*time.Second || proven != nil {
		t.Fatalf("cap %v, waits %v, want the 4s that apply since the answer", timeout, proven != nil)
	}
}
