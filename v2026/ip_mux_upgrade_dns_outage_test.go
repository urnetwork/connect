package connect

// How soon names are answered once a tunnel that carried nothing for a while
// is back, and beside DoH servers that never answer. The mux and its DoH
// client are the product's, down to the dial of its tun (raceTunDialContext
// with upgradeMuxTunSettings); the network stack and the tunnel under that
// are a model in virtual time (dnsOutagePath), so every time is exact.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The longest a name may wait once the tunnel is back. Our own bound, not one
// of a system's resolver.
const dnsOutageAnswerBound = 10 * time.Second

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

func (self *dnsOutagePath) isAway() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.away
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

// Root cause: a connect that waits for the tunnel sends its syns ever further
// apart, and none for the last 15s of its 30, so a lookup found a tunnel that
// was back only up to 15s later. Pinned, for a tunnel that is away for every
// whole number of seconds up to 48: a name asked as it goes away is answered
// within dnsOutageAnswerBound of its return, over no more connects at once
// than the two servers a lookup asks.
func TestDnsNameIsAnsweredSoonAfterTheTunnelIsBack(t *testing.T) {
	// one bubble for every outage, so that each reports
	dnsFailoverSynctest(t, func(t *testing.T) {
		for awaySeconds := 1; awaySeconds <= 48; awaySeconds += 1 {
			func() {
				path := &dnsOutagePath{}
				harness := newDnsOutageMux(t, path, dnsFailoverServerA, dnsFailoverServerB, dnsFailoverServerC, dnsFailoverServerD)
				defer harness.close()
				harness.send("page-000.example", dnsmessage.TypeA, 0x0d01)
				synctest.Wait()
				if _, ok := harness.answeredAfter(0x0d01, time.Now()); !ok {
					t.Fatal("the tunnel did not answer before it went away")
				}
				// past the warm lease: the tunnel is cold
				time.Sleep(31 * time.Second)

				path.leave()
				synctest.Wait()
				path.takeDials()
				harness.send("page-001.example", dnsmessage.TypeA, 0x0d02)
				// back between two seconds, so no syn leaves at that instant
				away := time.Duration(awaySeconds)*time.Second + 10*time.Millisecond
				time.Sleep(away)
				path.comeBack()
				backTime := time.Now()
				time.Sleep(dnsOutageAnswerBound)
				synctest.Wait()
				if elapsed, ok := harness.answeredAfter(0x0d02, backTime); !ok {
					t.Errorf("away %v: no answer within %v of the tunnel's return", away, dnsOutageAnswerBound)
				} else if elapsed < 0 {
					t.Errorf("away %v: answered %v before the tunnel's return", away, -elapsed)
				}
				if _, mostDialing, _ := path.takeDials(); 2 < mostDialing {
					t.Errorf("away %v: %d connects at once, want at most the two servers of a lookup", away, mostDialing)
				}
			}()
		}
	})
}

// Guard: a cold tunnel may also be one that has become slow, whose connect
// outlasts every try that a fresh start would give it, so one of a name's
// connects is a single one. Pinned: the tunnel answered, had no question for
// 31s and is slow now, and a name comes when its connect and handshake are
// through, with two servers and with one.
func TestDnsNameIsAnsweredOverATunnelThatBecameVerySlow(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		for _, servers := range [][]string{{dnsFailoverServerA, dnsFailoverServerB}, {dnsFailoverServerA}} {
			for _, slow := range []struct {
				connectTime   time.Duration
				handshakeTime time.Duration
			}{
				{8500 * time.Millisecond, 0},
				{9 * time.Second, 7 * time.Second},
				{20 * time.Second, 0},
				{29 * time.Second, 0},
			} {
				func() {
					path := &dnsOutagePath{}
					harness := newDnsOutageMux(t, path, servers...)
					defer harness.close()
					harness.send("page-000.example", dnsmessage.TypeA, 0x0e01)
					synctest.Wait()
					if _, ok := harness.answeredAfter(0x0e01, time.Now()); !ok {
						t.Fatal("the tunnel did not answer before it became slow")
					}
					time.Sleep(31 * time.Second)

					path.leave()
					path.comeBack()
					path.slow(slow.connectTime, slow.handshakeTime)
					synctest.Wait()
					startTime := time.Now()
					harness.send("page-001.example", dnsmessage.TypeA, 0x0e02)
					time.Sleep(time.Minute)
					synctest.Wait()
					want := slow.connectTime + slow.handshakeTime
					if elapsed, ok := harness.answeredAfter(0x0e02, startTime); !ok || elapsed != want {
						t.Errorf("%d servers, a connect of %v and a handshake of %v: answered %v after %v, want after %v",
							len(servers), slow.connectTime, slow.handshakeTime, ok, elapsed, want)
					}
				}()
			}
		}
	})
}

// Guard: the first connect's dial, through a tunnel that is still forming, is
// one try: a connect that takes 20s is waited for and used.
func TestDnsFirstConnectWaitsForItsOneConnect(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		path := &dnsOutagePath{connectTime: 20 * time.Second}
		harness := newDnsOutageMux(t, path, dnsFailoverServerA)
		defer harness.close()
		startTime := time.Now()
		harness.send("page-000.example", dnsmessage.TypeA, 0x0f01)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if elapsed, ok := harness.answeredAfter(0x0f01, startTime); !ok || elapsed != 20*time.Second {
			t.Fatalf("answered %v after %v, want after the 20s its connect takes", ok, elapsed)
		}
		if _, mostDialing, synCount := path.takeDials(); mostDialing != 1 || synCount != 1 {
			t.Fatalf("%d connects at once and %d syns, want one of each", mostDialing, synCount)
		}
	})
}

// Root cause: an HTTPS question whose connects had ended before the tunnel was
// back failed for good, where an address question is asked again 1 and 2s
// later, so after an outage of 30s or more it had no answer until the client
// asked again. Pinned, for a tunnel that is away for every whole number of
// seconds up to 48: a question of either type, asked once as it goes away, is
// answered at the same time after its return.
func TestDnsHttpsQuestionIsAnsweredAsSoonAsAnAddressAfterTheTunnelIsBack(t *testing.T) {
	// one bubble for every outage, so that each reports
	dnsFailoverSynctest(t, func(t *testing.T) {
		for awaySeconds := 1; awaySeconds <= 48; awaySeconds += 1 {
			// back between two seconds, so no syn leaves at that instant
			away := time.Duration(awaySeconds)*time.Second + 10*time.Millisecond
			answered := func(qType dnsmessage.Type) (time.Duration, bool) {
				path := &dnsOutagePath{}
				harness := newDnsOutageMux(t, path, dnsFailoverServerA, dnsFailoverServerB, dnsFailoverServerC, dnsFailoverServerD)
				defer harness.close()
				harness.send("page-000.example", dnsmessage.TypeA, 0x1001)
				synctest.Wait()
				if _, ok := harness.answeredAfter(0x1001, time.Now()); !ok {
					t.Fatal("the tunnel did not answer before it went away")
				}
				// past the warm lease: the tunnel is cold
				time.Sleep(31 * time.Second)

				path.leave()
				synctest.Wait()
				harness.send("page-001.example", qType, 0x1002)
				time.Sleep(away)
				path.comeBack()
				backTime := time.Now()
				time.Sleep(20 * time.Second)
				synctest.Wait()
				return harness.answeredAfter(0x1002, backTime)
			}
			addressElapsed, ok := answered(dnsmessage.TypeA)
			if !ok {
				t.Errorf("away %v: the address question has no answer within 20s of the tunnel's return", away)
			}
			if elapsed, ok := answered(dnsTypeHttps); !ok {
				t.Errorf("away %v: the HTTPS question has no answer within 20s of the tunnel's return, the address one after %v", away, addressElapsed)
			} else if elapsed != addressElapsed {
				t.Errorf("away %v: the HTTPS question answered %v after the tunnel's return, the address one after %v", away, elapsed, addressElapsed)
			}
		}
	})
}

// Guard: a server's failure is an answer to an HTTPS question and is passed on
// at once, not after the retries of a question that reached no server. Some
// domains' servers fail every HTTPS question, and a browser waits for that
// before it opens the page.
func TestDnsHttpsQuestionThatAServerFailsIsAnsweredAtOnce(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		servers.answer("page-000.example", dnsFailoverAnswer{rcode: dnsmessage.RCodeServerFailure})
		servers.answer("page-001.example", dnsFailoverAnswer{httpStatus: http.StatusNotImplemented})
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, nil)
		defer harness.close()
		startTime := time.Now()
		harness.send("page-000.example", dnsTypeHttps, 0x1101)
		harness.send("page-001.example", dnsTypeHttps, 0x1102)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		for _, id := range []uint16{0x1101, 0x1102} {
			reply, ok := harness.reply(id)
			if !ok {
				t.Errorf("question %#x: no answer, want the server's failure", id)
				continue
			}
			if rcode := dnsFailoverParse(t, reply.payload).rcode; rcode != dnsmessage.RCodeServerFailure || !reply.time.Equal(startTime) {
				t.Errorf("question %#x: %v after %v, want a server failure at once", id, rcode, reply.time.Sub(startTime))
			}
		}
	})
}

// A mux with one pipeline and one DNS server, whose tunnel answered and then went
// away: from then on a connect fails after a second.
func newDnsOnePipelineOutage(t *testing.T) (*dnsFailoverMux, *dnsOutagePath) {
	t.Helper()
	path := &dnsOutagePath{}
	harness := newDnsDialedMux(t, []string{dnsFailoverServerA}, func(ctx context.Context, network string, address string, serve func(net.Conn)) (net.Conn, error) {
		if path.isAway() {
			time.Sleep(time.Second)
			return nil, errors.New("no route to the server")
		}
		return path.dialContext(ctx, network, address, serve)
	})
	harness.mux.settings.Load().Dns.MaxInflightQueries = 1
	harness.send("page-000.example", dnsmessage.TypeA, 0x1301)
	synctest.Wait()
	if _, ok := harness.answeredAfter(0x1301, time.Now()); !ok {
		t.Fatal("the tunnel did not answer before it went away")
	}
	path.leave()
	synctest.Wait()
	return harness, path
}

// Root cause: an HTTPS question that waited for its next try kept one of the few
// pipelines, and an address question that came meanwhile waited until the end of
// that pause and of the try. Pinned, with one pipeline: the address is answered
// at once. In the slowest of 100 traced pages the last address came 5s after the
// tunnel only because no pipeline or place to wait was free each time it was
// asked, not because it met a copy of itself that waited and shared its wait.
func TestDnsHttpsQuestionInItsPauseGivesItsPlaceToAnAddressAtOnce(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		harness, path := newDnsOnePipelineOutage(t)
		defer harness.close()
		harness.send("page-001.example", dnsTypeHttps, 0x1302)
		// its connect failed after 1s, and its next try is due after 2s
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		if _, ok := harness.reply(0x1302); ok {
			t.Fatal("premise: the HTTPS question does not wait for its next try")
		}
		path.comeBack()
		startTime := time.Now()
		harness.send("page-002.example", dnsmessage.TypeA, 0x1303)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if elapsed, ok := harness.answeredAfter(0x1303, startTime); !ok || elapsed != 0 {
			t.Errorf("the address: answered %v after %v, want at once", ok, elapsed)
		}
	})
}

// The same for an address that waits already when the HTTPS question's try fails:
// no pause begins.
func TestDnsHttpsQuestionDoesNotPauseWhileAnAddressWaits(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		harness, path := newDnsOnePipelineOutage(t)
		defer harness.close()
		startTime := time.Now()
		harness.send("page-001.example", dnsTypeHttps, 0x1302)
		harness.send("page-002.example", dnsmessage.TypeA, 0x1303)
		time.Sleep(500 * time.Millisecond)
		path.comeBack()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if elapsed, ok := harness.answeredAfter(0x1303, startTime); !ok || elapsed != time.Second {
			t.Errorf("the address: answered %v after %v, want after the 1s of the HTTPS question's connect", ok, elapsed)
		}
	})
}

// Only as many HTTPS questions give up their next try as other questions wait: of
// two in their pause one goes on, and is answered with its next try.
func TestDnsHttpsQuestionsInTheirPauseGiveNoMorePlacesThanAreAskedFor(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		harness, path := newDnsOnePipelineOutage(t)
		defer harness.close()
		harness.mux.settings.Load().Dns.MaxInflightQueries = 2
		startTime := time.Now()
		harness.send("page-001.example", dnsTypeHttps, 0x1302)
		harness.send("page-002.example", dnsTypeHttps, 0x1303)
		time.Sleep(1500 * time.Millisecond)
		path.comeBack()
		harness.send("page-003.example", dnsmessage.TypeA, 0x1304)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		answered := 0
		for _, id := range []uint16{0x1302, 0x1303} {
			if elapsed, ok := harness.answeredAfter(id, startTime); ok {
				answered += 1
				if elapsed != 2*time.Second {
					t.Errorf("HTTPS question %#x: answered after %v, want at its next try after 2s", id, elapsed)
				}
			}
		}
		if answered != 1 {
			t.Errorf("%d of the two HTTPS questions in their pause were answered, want the one whose place nobody needed", answered)
		}
	})
}
