package connect

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A transport that waits out the platform's refusal reads refused, which its
// owner's connect window leaves out of the user's stalls
// (transport_refusal_hold.go); one on a silent link reads connecting.

// The transport is refused while at least one runner waits out a refusal and
// none tries to connect: a runner that waits on anything else, such as a hold
// of its path, does not keep it connecting. Each change notifies once.
func TestPlatformRunnerPhasesHoldTheTransportRefused(t *testing.T) {
	changeCount := 0
	phases := newPlatformRunnerPhases(func() { changeCount += 1 })
	h1 := phases.register()
	h3 := phases.register()
	expect := func(label string, refused bool, wantChangeCount int) {
		t.Helper()
		if phases.refusedNow() != refused || changeCount != wantChangeCount {
			t.Fatalf("%s: refused %t after %d changes, want %t after %d", label, phases.refusedNow(), changeCount, refused, wantChangeCount)
		}
	}
	expect("both idle", false, 0)
	h1.set(platformRunnerTrying)
	h3.set(platformRunnerTrying)
	expect("both trying", false, 0)
	h1.set(platformRunnerRefused)
	expect("h1 refused beside a trying h3", false, 0)
	h3.set(platformRunnerIdle)
	expect("h1 refused beside an idle h3", true, 1)
	h3.set(platformRunnerRefused)
	expect("both refused", true, 1)
	h3.set(platformRunnerTrying)
	expect("h3 tries again", false, 2)
	h3.close()
	expect("h3 ended", true, 3)
	h1.set(platformRunnerIdle)
	expect("h1 parked", false, 4)
	h1.close()
	expect("no runner", false, 4)

	// a fixture without the constructor tracks nothing
	var none *platformRunnerPhases
	none.register().set(platformRunnerRefused)
	if none.refusedNow() {
		t.Fatal("no runner phases read refused")
	}
}

// A front's h1 that answers each upgrade request with answer after delay, as
// a front at a limit refuses one, or that never answers a dial when silent.
type refusalTestH1Front struct {
	answer string
	delay  time.Duration
	silent bool

	dialCount atomic.Int64
	workers   sync.WaitGroup
}

func (self *refusalTestH1Front) dial(ctx context.Context, _ string, _ string) (net.Conn, error) {
	self.dialCount.Add(1)
	if self.silent {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	client, peer := net.Pipe()
	self.workers.Add(1)
	go func() {
		defer self.workers.Done()
		defer peer.Close()
		request, err := http.ReadRequest(bufio.NewReader(peer))
		if err != nil {
			return
		}
		request.Body.Close()
		time.Sleep(self.delay)
		peer.Write([]byte(self.answer))
	}()
	return client, nil
}

// The answer of a front at its limit that asks for retryAfter.
func refusalTestTooManyRequests(retryAfter time.Duration) string {
	return fmt.Sprintf("HTTP/1.1 429 Too Many Requests\r\nRetry-After: %d\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", int(retryAfter/time.Second))
}

// The answer of a front that refuses the dial's key exchange.
func refusalTestKeyExchangeRefused() string {
	return fmt.Sprintf("HTTP/1.1 426 Upgrade Required\r\n%s: %d\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", HeaderCloseCode, KeyExchangeCloseCode)
}

// An h1 transport whose dials reach front, on the in-memory network of the
// dns carrier tests (dns_carrier_network_test.go).
func newRefusalTestTransport(t *testing.T, ctx context.Context, front *refusalTestH1Front) *carrierTestTransport {
	t.Helper()
	network := newCarrierTestNetwork(carrierTestLatency)
	certificate := newCarrierTestSpaceCertificate(t)
	strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{
		configure: func(settings *ClientStrategySettings) {
			settings.ConnectSettings.DialContextSettings.DialContext = front.dial
		},
	})
	settings := newCarrierTestTransportSettings(network, certificate.roots)
	return newCarrierTestTransport(ctx, strategy, settings, TransportModeH1)
}

// The transport's state on the clock's 100 ms, from now for the duration: the
// states it read, in order, each with the time it was first read.
type refusalTestStateChange struct {
	at    time.Duration
	state string
}

func refusalTestWatchStates(transport *PlatformTransport, duration time.Duration) []refusalTestStateChange {
	startTime := time.Now()
	changes := []refusalTestStateChange{}
	for time.Since(startTime) <= duration {
		state := transport.State().String()
		if len(changes) == 0 || changes[len(changes)-1].state != state {
			changes = append(changes, refusalTestStateChange{at: time.Since(startTime), state: state})
		}
		time.Sleep(100 * time.Millisecond)
	}
	return changes
}

// A front at its limit answers each dial, a second after the request, with a
// 429 that asks for 20 s. The transport reads connecting while it dials and
// refused while it waits out each Retry-After, and dials again once it ends.
// Before, it read connecting for the whole 20 s, which the window read as the
// user's connect stall.
func TestPlatformTransportWaitingOutARetryAfterIsRefused(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		front := &refusalTestH1Front{answer: refusalTestTooManyRequests(20 * time.Second), delay: time.Second}
		transport := newRefusalTestTransport(t, ctx, front)
		changes := refusalTestWatchStates(transport.transport, 50*time.Second)
		// connecting through each dial, then refused through its wait
		if len(changes) < 4 || changes[0].state != "connecting" || changes[1].state != "refused" ||
			changes[2].state != "connecting" || changes[3].state != "refused" {
			t.Fatalf("the states were %+v, want connecting and refused in turn", changes)
		}
		if dialTime := changes[1].at; 2*time.Second < dialTime {
			t.Errorf("refused from %s, want after the first dial's second", dialTime)
		}
		if wait := changes[2].at - changes[1].at; wait < 19*time.Second || 21*time.Second < wait {
			t.Errorf("refused for %s, want the 20 s the front asked for", wait)
		}
		refusedCount := 0
		for _, change := range changes {
			if change.state == "refused" {
				refusedCount += 1
			}
		}
		if refusedCount < 2 || 3 < refusedCount {
			t.Errorf("refused %d times in 50 s, want once each 21 s: %+v", refusedCount, changes)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		front.workers.Wait()
	})
}

// A front that refuses the dial's key exchange: the transport waits out the
// 30 to 60 s the refusal holds the next dial for, and reads refused.
func TestPlatformTransportWaitingOutAKeyExchangeRefusalIsRefused(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		front := &refusalTestH1Front{answer: refusalTestKeyExchangeRefused(), delay: time.Second}
		transport := newRefusalTestTransport(t, ctx, front)
		changes := refusalTestWatchStates(transport.transport, 25*time.Second)
		if len(changes) != 2 || changes[0].state != "connecting" || changes[1].state != "refused" || 2*time.Second < changes[1].at {
			t.Fatalf("the states were %+v, want refused from the refusal for the rest", changes)
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		front.workers.Wait()
	})
}

// On a link that answers nothing the transport is trying the whole time: it
// reads connecting through its dials and its backoffs alike.
func TestPlatformTransportOnASilentLinkIsConnecting(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		front := &refusalTestH1Front{silent: true}
		transport := newRefusalTestTransport(t, ctx, front)
		changes := refusalTestWatchStates(transport.transport, 25*time.Second)
		if len(changes) != 1 || changes[0].state != "connecting" {
			t.Fatalf("the states were %+v, want connecting throughout", changes)
		}
		if front.dialCount.Load() < 2 {
			t.Errorf("the transport dialed %d times in 25 s", front.dialCount.Load())
		}
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		front.workers.Wait()
	})
}

// Each change of the refusal's wait notifies the connect watchers, so a window
// that reads the transport only on a change sees it start and end.
func TestPlatformTransportRefusalNotifiesTheConnectWatchers(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		front := &refusalTestH1Front{answer: refusalTestTooManyRequests(20 * time.Second), delay: time.Second}
		transport := newRefusalTestTransport(t, ctx, front)
		// what a window's watcher reads: the state at each notify
		states := []string{}
		for len(states) < 3 {
			notify := transport.transport.ConnectedNotify()
			state := transport.transport.State().String()
			if len(states) == 0 || states[len(states)-1] != state {
				states = append(states, state)
			}
			select {
			case <-notify:
			case <-time.After(time.Minute):
				t.Fatalf("no notify after the states %v", states)
			}
		}
		AssertEqual(t, states, []string{"connecting", "refused", "connecting"})
		transport.close(t)
		carrierTestCancelAndWait(cancel)
		front.workers.Wait()
	})
}
