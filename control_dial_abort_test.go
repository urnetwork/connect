package connect

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// A dial this host aborted, alone, joined with another family's failure, or as
// winsock numbers it, is an abort; a refusal, a missing route, a timeout and a
// cancel are not.
func TestDialAbortedByHost(t *testing.T) {
	for _, c := range []struct {
		name    string
		err     error
		aborted bool
	}{
		{name: "connect", err: abortedConnectError("tcp4"), aborted: true},
		{name: "read", err: &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNABORTED)}, aborted: true},
		{name: "after the other family met no route", err: errors.Join(noRouteDialError("tcp6"), abortedConnectError("tcp4")), aborted: true},
		{name: "winsock", err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connectex", syscall.Errno(10053))}, aborted: true},
		{name: "refused", err: refusedDialError("tcp4"), aborted: false},
		{name: "no route", err: noRouteDialError("tcp4"), aborted: false},
		{name: "timed out", err: &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, aborted: false},
		{name: "canceled", err: context.Canceled, aborted: false},
		{name: "none", err: nil, aborted: false},
	} {
		if aborted := dialAbortedByHost(c.err); aborted != c.aborted {
			t.Errorf("%s: aborted = %t, want %t", c.name, aborted, c.aborted)
		}
	}
}

// A dial whose results are given in turn, recording when each attempt came.
type abortTestDial struct {
	results  []error
	attempts []time.Time
}

func (self *abortTestDial) dial(ctx context.Context, network string, addr string) (net.Conn, error) {
	self.attempts = append(self.attempts, time.Now())
	err := self.results[min(len(self.attempts), len(self.results))-1]
	if err != nil {
		return nil, err
	}
	client, server := net.Pipe()
	server.Close()
	return client, nil
}

func testingAbortRedialSettings(count int, timeout time.Duration) *ConnectSettings {
	settings := DefaultConnectSettings()
	settings.Log = &captureLogger{enabled: true}
	settings.AbortedDialRedialCount = count
	settings.AbortedDialRedialTimeout = timeout
	return settings
}

// An aborted dial is dialed again once, after the wait, and the redial's
// result is the dial's; a second abort in a row is the dial's answer.
func TestRedialAbortedControlDialDialsAgainOnceAfterTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := testingAbortRedialSettings(1, 2*time.Second)
		redialed := &abortTestDial{results: []error{abortedConnectError("tcp"), nil}}
		start := time.Now()
		conn, err := redialAbortedControlDial("api", settings, redialed.dial)(t.Context(), "tcp", "api.space.example:443")
		if err != nil {
			t.Fatalf("the redial failed: %v", err)
		}
		conn.Close()
		if len(redialed.attempts) != 2 || redialed.attempts[1].Sub(start) != 2*time.Second {
			t.Fatalf("attempts at %v, want the redial two seconds after the abort", redialed.attempts)
		}
		lines := captureLoggerLinesWith(settings.Log.(*captureLogger), "[net]api dial to api.space.example:443 aborted by this host")
		if len(lines) != 1 {
			t.Fatalf("abort lines = %q, want one", lines)
		}

		twice := &abortTestDial{results: []error{abortedConnectError("tcp"), abortedConnectError("tcp"), nil}}
		if _, err := redialAbortedControlDial("api", settings, twice.dial)(t.Context(), "tcp", "api.space.example:443"); !dialAbortedByHost(err) || len(twice.attempts) != 2 {
			t.Fatalf("two aborts in a row: %d attempts, %v; want two and the abort", len(twice.attempts), err)
		}
	})
}

// Any other failure returns at once, a count of none dials nothing again, a
// context that ends during the wait returns the abort, and no wait dials again
// at once.
func TestRedialAbortedControlDialLeavesOtherFailuresAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := testingAbortRedialSettings(1, 2*time.Second)
		for _, err := range []error{refusedDialError("tcp"), noRouteDialError("tcp"), context.DeadlineExceeded} {
			dial := &abortTestDial{results: []error{err, nil}}
			if _, dialErr := redialAbortedControlDial("api", settings, dial.dial)(t.Context(), "tcp", "api.space.example:443"); dialErr != err || len(dial.attempts) != 1 {
				t.Fatalf("%v: %d attempts, %v; want one and the failure", err, len(dial.attempts), dialErr)
			}
		}

		none := &abortTestDial{results: []error{abortedConnectError("tcp"), nil}}
		if _, err := redialAbortedControlDial("api", testingAbortRedialSettings(0, 2*time.Second), none.dial)(t.Context(), "tcp", "api.space.example:443"); !dialAbortedByHost(err) || len(none.attempts) != 1 {
			t.Fatalf("a count of none: %d attempts, %v", len(none.attempts), err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		ended := &abortTestDial{results: []error{abortedConnectError("tcp"), nil}}
		if _, err := redialAbortedControlDial("api", settings, ended.dial)(ctx, "tcp", "api.space.example:443"); !dialAbortedByHost(err) || len(ended.attempts) != 1 {
			t.Fatalf("a context that ends in the wait: %d attempts, %v", len(ended.attempts), err)
		}

		start := time.Now()
		atOnce := &abortTestDial{results: []error{abortedConnectError("tcp"), nil}}
		conn, err := redialAbortedControlDial("api", testingAbortRedialSettings(1, 0), atOnce.dial)(t.Context(), "tcp", "api.space.example:443")
		if err != nil || len(atOnce.attempts) != 2 || atOnce.attempts[1] != start {
			t.Fatalf("no wait: %d attempts, %v", len(atOnce.attempts), err)
		}
		conn.Close()
	})
}
