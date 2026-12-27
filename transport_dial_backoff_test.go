package connect

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A family-agnostic transport backs off exponentially after consecutive
// failed dials instead of retrying at the shared staircase's ~1s pace for the
// whole of a platform outage (https://github.com/urnetwork/connect/issues/175).
// noteDialFailure also feeds the package-level degraded state, so these reset
// it and must not run in parallel.

func newDialBackoffTestTransport(base time.Duration, max time.Duration) *PlatformTransport {
	return &PlatformTransport{
		log:            NewNoopLogger(),
		pinnedBackoff:  newPinnedDialBackoff(base, max),
		failBackoff:    newDialFailureBackoff(base, max),
		h3FailBackoffs: newH3FailBackoffs(base, max),
	}
}

func requireDelayRange(t *testing.T, backoff *pinnedDialBackoff, low time.Duration, high time.Duration) {
	t.Helper()
	for i := 0; i < 64; i += 1 {
		d := backoff.delay()
		if d < low || high <= d {
			t.Fatalf("delay = %s, want in [%s, %s)", d, low, high)
		}
	}
}

// The first failure is free; from the second, the wait doubles from the base
// to the cap, jittered in [d/2, d).
func TestDialFailureBackoffSchedule(t *testing.T) {
	const base = 5 * time.Second
	const max = 60 * time.Second
	backoff := newDialFailureBackoff(base, max)

	if d := backoff.delay(); d != 0 {
		t.Fatalf("delay before any failure = %s, want 0", d)
	}
	backoff.fail()
	if d := backoff.delay(); d != 0 {
		t.Fatalf("delay after the first failure = %s, want 0 (the ordinary reconnect timing)", d)
	}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second}
	for _, d := range want {
		backoff.fail()
		requireDelayRange(t, backoff, d/2, d)
	}
	for i := 0; i < 100; i += 1 {
		backoff.fail()
	}
	requireDelayRange(t, backoff, max/2, max)

	backoff.reset()
	if d := backoff.delay(); d != 0 {
		t.Fatalf("delay after reset = %s, want 0", d)
	}
}

// The pinned backoff keeps its original schedule: no grace.
func TestPinnedDialBackoffScheduleUnchanged(t *testing.T) {
	backoff := newPinnedDialBackoff(time.Second, 4*time.Second)
	backoff.fail()
	requireDelayRange(t, backoff, 500*time.Millisecond, time.Second)
	backoff.fail()
	requireDelayRange(t, backoff, time.Second, 2*time.Second)
}

func TestDialRetryAfterBacksOffOnConsecutiveFailures(t *testing.T) {
	resetBackendDegraded()
	defer resetBackendDegraded()

	transport := newDialBackoffTestTransport(time.Hour, 4*time.Hour)
	// an expired reconnect timer: the old loop retried at once
	expired := NewReconnect(0)

	fired := func() bool {
		select {
		case <-transport.dialRetryAfter(TransportModeH1, expired, nil):
			return true
		case <-time.After(50 * time.Millisecond):
			return false
		}
	}

	if !fired() {
		t.Fatal("with no failures the retry must keep the reconnect timing")
	}
	transport.noteDialFailure(TransportModeH1, context.DeadlineExceeded)
	if !fired() {
		t.Fatal("the first failure must keep the reconnect timing")
	}
	transport.noteDialFailure(TransportModeH1, context.DeadlineExceeded)
	if fired() {
		t.Fatal("a second consecutive failure retried on the expired reconnect timer instead of backing off")
	}

	// a successful dial resets the backoff
	transport.noteDialSuccess()
	if !fired() {
		t.Fatal("a successful dial did not reset the backoff")
	}

	// a network change resets the backoff
	transport.noteDialFailure(TransportModeH1, context.DeadlineExceeded)
	transport.noteDialFailure(TransportModeH1, context.DeadlineExceeded)
	if fired() {
		t.Fatal("precondition: backing off")
	}
	transport.noteKick()
	if !fired() {
		t.Fatal("a network change did not reset the backoff")
	}
}

// A mode backs off after its own failed dials and not after those of another mode. A
// connection of any mode and a network change end the backoff of every mode.
func TestEachModeBacksOffAfterItsOwnFailedDials(t *testing.T) {
	resetBackendDegraded()
	defer resetBackendDegraded()

	modes := []TransportMode{TransportModeH1, TransportModeH3, TransportModeH3Dns, TransportModeH3DnsPump}
	transport := newDialBackoffTestTransport(time.Hour, 4*time.Hour)
	expired := NewReconnect(0)
	wantBackoff := func(what string, backsOff func(mode TransportMode) bool) {
		t.Helper()
		for _, mode := range modes {
			if delay := transport.dialRetryDelay(mode, expired, nil); (0 < delay) != backsOff(mode) {
				t.Errorf("%s: %s waits %s", what, mode, delay)
			}
		}
	}
	for _, failed := range modes {
		for range 3 {
			transport.noteDialFailure(failed, context.DeadlineExceeded)
		}
		wantBackoff("after three failed dials of "+string(failed), func(mode TransportMode) bool { return mode == failed })
		transport.noteDialSuccess()
	}
	never := func(TransportMode) bool { return false }
	for _, end := range []struct {
		what string
		note func()
	}{{what: "a connection", note: transport.noteDialSuccess}, {what: "a network change", note: transport.noteKick}} {
		for _, mode := range modes {
			for range 3 {
				transport.noteDialFailure(mode, context.DeadlineExceeded)
			}
		}
		end.note()
		wantBackoff("after "+end.what, never)
	}
}

// A pinned transport paces itself before the dial (nextDialTime); its failure
// path keeps the reconnect timer and its failures do not touch failBackoff.
func TestDialRetryAfterPinnedKeepsReconnectTimer(t *testing.T) {
	resetBackendDegraded()
	defer resetBackendDegraded()

	transport := newDialBackoffTestTransport(time.Hour, 4*time.Hour)
	transport.ipFamily = 4
	transport.noteDialFailure(TransportModeH1, context.DeadlineExceeded)
	transport.noteDialFailure(TransportModeH1, context.DeadlineExceeded)
	transport.noteDialFailure(TransportModeH1, context.DeadlineExceeded)
	select {
	case <-transport.dialRetryAfter(TransportModeH1, NewReconnect(0), nil):
	case <-time.After(time.Second):
		t.Fatal("pinned transport did not keep the reconnect timer")
	}
	if d := transport.failBackoff.delay(); d != 0 {
		t.Fatalf("pinned failures fed the family-agnostic backoff: delay = %s", d)
	}
}

// The constructor wires the backoff with the settings cap, and a non-positive
// cap resolves to one minute.
func TestPlatformTransportFailBackoffSettings(t *testing.T) {
	AssertEqual(t, DefaultPlatformTransportSettings().ReconnectMaxTimeout, 60*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, c := range []struct {
		max  time.Duration
		want time.Duration
	}{
		{0, 60 * time.Second},
		{-time.Second, 60 * time.Second},
		{7 * time.Second, 7 * time.Second},
	} {
		settings := testingDefaultPlatformTransportSettings()
		settings.ReconnectMaxTimeout = c.max
		settings.StartDisabled = true
		transport := NewPlatformTransportWithTargetMode(
			ctx,
			NewClientStrategyWithDefaults(ctx),
			NewRouteManager(ctx, "test"),
			"wss://127.0.0.1:1",
			&ClientAuth{ByJwt: "testing", InstanceId: NewId(), AppVersion: "testing"},
			TransportModeH1,
			settings,
		)
		if transport.failBackoff == nil {
			t.Fatal("transport has no failure backoff")
		}
		AssertEqual(t, transport.failBackoff.base, settings.ReconnectTimeout)
		AssertEqual(t, transport.failBackoff.max, c.want)
		AssertEqual(t, transport.failBackoff.grace, 1)
		transport.Close()
	}
}

// Both mode runners must wait on dialRetryAfter after a failed dial, with the
// dial's error, so a refusal's wait holds the retry. h1 takes the wait's delay
// itself (dialRetryDelay, which dialRetryAfter waits out), as it notes when it
// is due to dial again after a 429 (noteH1DialDue), and waits it out alike.
func TestDialRetryAfterSourceAnchor(t *testing.T) {
	source, err := readSource("transport.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, signature := range []string{
		"func (self *PlatformTransport) runH1(",
		"func (self *PlatformTransport) runH3(",
	} {
		body, ok := functionBody(source, signature)
		if !ok {
			t.Fatalf("could not find %s", signature)
		}
		// the wait also ends on a kick, a hold, or the first packet of an app
		// after a sleep (waitDialRetry)
		waitsRetryAfter := strings.Contains(body, "self.waitDialRetry(ctx, self.dialRetryAfter(ptMode, reconnect, err), refused || platformRateLimited(err), kickGeneration)")
		waitsRetryDelay := strings.Contains(body, "retryDelay := self.dialRetryDelay(TransportModeH1, reconnect, err)") &&
			strings.Contains(body, "self.waitDialRetry(ctx, afterDelay(retryDelay), refused, kickGeneration)")
		if !waitsRetryAfter && !waitsRetryDelay {
			t.Errorf("%s does not back off after a failed dial", signature)
		}
	}
}
