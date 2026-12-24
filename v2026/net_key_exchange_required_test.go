package connect

// The key exchange policy of a client whose post quantum setting is on
// (KeyExchangePolicy.SetPostQuantumRequired, owner 2026-12-09 D2): no plain key
// exchange with the platform after any time, on the policy's fake clock and on
// every dialer against a server that answers plain for two minutes; the
// fallback of a client with the setting off as before; and the setting read
// live, at the next dial.

import (
	"crypto/tls"
	"errors"
	"fmt"
	"testing"
	"time"
)

// With the setting on, plain answers are refused however long they last, and
// each refusal past PlainFallbackTimeout is counted as one the setting made.
// With it off, the fallback opens after the minute as before. A change of the
// setting holds from the next check.
func TestKeyExchangePolicyRequiredNeverFallsBack(t *testing.T) {
	policy, advance := newTestKeyExchangePolicy("api.platform.example")
	plain := func() error { return policy.Check("api.platform.example", tls.X25519) }
	policy.SetPostQuantumRequired(true)
	if !policy.PostQuantumRequired() {
		t.Fatal("the setting does not read back")
	}

	// two minutes of plain answers, a check every ten seconds, then an hour
	for elapsed := time.Duration(0); elapsed <= 2*time.Minute; elapsed += 10 * time.Second {
		if err := plain(); !errors.Is(err, ErrKeyExchangeNotPostQuantum) {
			t.Fatalf("allowed after %s of plain answers: %v", elapsed, err)
		}
		advance(10 * time.Second)
	}
	advance(time.Hour)
	if err := plain(); !errors.Is(err, ErrKeyExchangeNotPostQuantum) {
		t.Fatalf("allowed an hour on: %v", err)
	}
	// 14 checks, all refused: the 7 from the minute on and the one an hour on
	// only for the setting
	stats := policy.Stats()
	if stats.PlainAllowedCount != 0 || stats.PlainRefusedCount != 14 || stats.PlainRequiredRefusedCount != 8 {
		t.Fatalf("stats = %+v", stats)
	}
	// a hybrid answer passes, and a plain one after it is refused as before
	if err := policy.Check("api.platform.example", tls.X25519MLKEM768); err != nil {
		t.Fatal(err)
	}
	if err := plain(); err == nil {
		t.Fatal("allowed after a hybrid answer")
	}

	// off: the minute opens the fallback as it always did
	advance(time.Minute)
	policy.SetPostQuantumRequired(false)
	if err := plain(); err != nil {
		t.Fatalf("the setting off, a minute of plain answers is still refused: %v", err)
	}
	// on again: the next check is refused, whatever the fallback had opened
	policy.SetPostQuantumRequired(true)
	if err := plain(); !errors.Is(err, ErrKeyExchangeNotPostQuantum) {
		t.Fatalf("the setting on again, allowed: %v", err)
	}
	if stats := policy.Stats(); stats.PlainAllowedCount != 1 {
		t.Fatalf("stats = %+v", stats)
	}

	// another host is not the policy's, setting or not
	if err := policy.Check("other.example", tls.X25519); err != nil {
		t.Fatal(err)
	}
	var none *KeyExchangePolicy
	none.SetPostQuantumRequired(true)
	if none.PostQuantumRequired() || none.Check("api.platform.example", tls.X25519) != nil {
		t.Error("no policy holds a host")
	}
}

// Every normal and resilient dialer, for the websocket and the api, refuses a
// server that answers with X25519 for two minutes and on, while the setting is
// on, and no request reaches it. With the setting off the same dialers reach
// it once the minute has passed, and on again they refuse it at the next dial.
func TestDialersHoldAPostQuantumClientPastThePlainFallback(t *testing.T) {
	for _, dialerKind := range testTlsHelloDialers {
		plainServer := newTestPlainServer(t, tls.X25519)
		settings := plainServer.clientStrategySettings(t)
		policy, advance := newTestKeyExchangePolicy(testTlsHelloServerName)
		settings.KeyExchangePolicy = policy
		dialer := dialerKind.clientDialer(settings)
		paths := []struct {
			name string
			dial DialTlsContextFunction
		}{
			{name: "websocket", dial: dialer.dialTlsContext},
			{name: "api", dial: dialer.httpDialTlsContext},
		}
		dialAll := func(when string, wantRefused bool) {
			t.Helper()
			for _, path := range paths {
				name := fmt.Sprintf("%s %s, %s", dialerKind.description, path.name, when)
				conn, err := path.dial(t.Context(), "tcp", plainServer.authority())
				if wantRefused {
					if !errors.Is(err, ErrKeyExchangeNotPostQuantum) {
						t.Errorf("%s: err = %v, want the refusal", name, err)
					}
					if conn != nil {
						t.Errorf("%s: the refusal returned a connection", name)
						conn.Close()
					}
					continue
				}
				if err != nil {
					t.Errorf("%s: err = %v, want the fallback's connection", name, err)
					continue
				}
				if state := testTlsConnectionState(t, conn); state.CurveID != tls.X25519 {
					t.Errorf("%s: the state's group is %s, want X25519", name, state.CurveID)
				}
				conn.Close()
			}
		}

		policy.SetPostQuantumRequired(true)
		for elapsed := time.Duration(0); elapsed <= 2*time.Minute; elapsed += 30 * time.Second {
			dialAll(fmt.Sprintf("on, %s of plain answers", elapsed), true)
			advance(30 * time.Second)
		}
		if count := plainServer.requests(); count != 0 {
			t.Errorf("%s: %d requests reached the plain server", dialerKind.description, count)
		}
		if stats := policy.Stats(); stats.PlainAllowedCount != 0 || stats.PlainRequiredRefusedCount == 0 {
			t.Errorf("%s: stats = %+v", dialerKind.description, stats)
		}

		policy.SetPostQuantumRequired(false)
		dialAll("off, past the minute", false)
		policy.SetPostQuantumRequired(true)
		dialAll("on again", true)
	}
}
