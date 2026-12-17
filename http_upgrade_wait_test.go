package connect

// http_upgrade_wait_test.go -- the bounds of a client's h1+ upgrade
// (H1UpgradeSettings). The defaults are the capability probe the upgrade has
// always had, pinned term by term in virtual time; a test that needs the
// platform's answer to the upgrade on a loaded machine takes no probe
// (testingH1UpgradeWithoutProbe, testingWithoutH1UpgradeProbe).

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

// The h1+ upgrade of a test that needs an h1+ connection on a loaded machine:
// no capability probe, so the dial waits out a platform slow to answer the
// upgrade instead of falling back to WebSocket, which would leave the test's
// platform an h1+ socket the client no longer reads.
func testingH1UpgradeWithoutProbe() *H1UpgradeSettings {
	return &H1UpgradeSettings{
		Timeout: 0,
	}
}

// ctx for the h1+ dials of a test that needs the platform's own answer to the
// upgrade on a loaded machine, an h1+ connection or a refusal: no capability
// probe (testingH1UpgradeWithoutProbe).
func testingWithoutH1UpgradeProbe(ctx context.Context) context.Context {
	return withH1UpgradeSettings(ctx, testingH1UpgradeWithoutProbe())
}

// The defaults are the probe's five seconds, a new instance on every call. The
// platform transport's defaults carry their own instance, and a dial whose
// context carries no settings takes the defaults.
func TestDefaultH1UpgradeSettingsAreTheProbe(t *testing.T) {
	settings := DefaultH1UpgradeSettings()
	if settings.Timeout != 5*time.Second {
		t.Fatalf("default h1+ upgrade timeout = %s, want 5s", settings.Timeout)
	}
	if DefaultH1UpgradeSettings() == settings {
		t.Fatal("the h1+ upgrade defaults returned a shared instance")
	}
	transportSettings := DefaultPlatformTransportSettings()
	if transportSettings.H1Upgrade == nil || *transportSettings.H1Upgrade != *settings {
		t.Fatalf("platform transport h1+ upgrade = %+v, want %+v", transportSettings.H1Upgrade, settings)
	}
	if DefaultPlatformTransportSettings().H1Upgrade == transportSettings.H1Upgrade {
		t.Fatal("the platform transport defaults share their h1+ upgrade settings")
	}
	for _, ctx := range []context.Context{
		context.Background(),
		withH1UpgradeSettings(context.Background(), nil),
	} {
		if got := h1UpgradeSettingsFromContext(ctx); *got != *settings {
			t.Fatalf("a dial whose context carries no h1+ upgrade settings takes %+v, want %+v", got, settings)
		}
	}
}

// With the defaults, carried in the dial's context or not, the upgrade is the
// capability probe it has always been: its tcp and tls take at most five
// seconds and the handshake timeout, and its wait for the answer at most half
// the handshake timeout and half the time left to the caller's deadline. A
// platform that never answers is given up on exactly then, and the dial falls
// back to WebSocket. Each case pins a term; virtual time, so exactly.
func TestH1UpgradeDefaultsAreTodaysProbe(t *testing.T) {
	for _, item := range []struct {
		handshakeTimeout time.Duration
		// the caller's deadline, zero for none
		deadline time.Duration
		// the budget the upgrade's tcp and tls dial gets
		attemptTimeout time.Duration
		// from the dial until the fallback
		wait time.Duration
	}{
		// half the handshake timeout: 2.5 s with the strategy's defaults
		{handshakeTimeout: 5 * time.Second, attemptTimeout: 5 * time.Second, wait: 2500 * time.Millisecond},
		{handshakeTimeout: 3 * time.Second, attemptTimeout: 3 * time.Second, wait: 1500 * time.Millisecond},
		// five seconds
		{handshakeTimeout: 30 * time.Second, attemptTimeout: 5 * time.Second, wait: 5 * time.Second},
		{handshakeTimeout: 0, attemptTimeout: 5 * time.Second, wait: 5 * time.Second},
		// half the time left to the caller's deadline
		{handshakeTimeout: 30 * time.Second, deadline: 4 * time.Second, attemptTimeout: 4 * time.Second, wait: 2 * time.Second},
	} {
		for _, settings := range []*H1UpgradeSettings{
			nil,
			DefaultH1UpgradeSettings(),
			DefaultPlatformTransportSettings().H1Upgrade,
		} {
			synctest.Test(t, func(t *testing.T) {
				resetH1UpgradeTestState(t)
				peer := newH1DeadlinePeer(t, 0, http.StatusSwitchingProtocols)
				peer.customBlackhole = true
				ctx := t.Context()
				if 0 < item.deadline {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, item.deadline)
					defer cancel()
				}
				ctx = withH1UpgradeSettings(ctx, settings)
				start := time.Now()
				conn, err := DialH1Messages(ctx, h1DeadlineAddress, nil, peer.wsDialer(item.handshakeTimeout), H1FramerXlProtocol, 65535, true, nil)
				if err != nil {
					t.Fatalf("%+v, settings %+v: dial: %v", item, settings, err)
				}
				defer conn.Close()
				attempts := peer.snapshot()
				if len(attempts) != 2 || attempts[0].upgrade != H1FramerXlProtocol || attempts[1].upgrade != "websocket" {
					t.Fatalf("%+v, settings %+v: attempts %+v, want h1+ then WebSocket", item, settings, attempts)
				}
				if attempts[0].budget != item.attemptTimeout {
					t.Fatalf("%+v, settings %+v: h1+ attempt budget = %s, want %s", item, settings, attempts[0].budget, item.attemptTimeout)
				}
				if wait := attempts[1].started.Sub(start); wait != item.wait {
					t.Fatalf("%+v, settings %+v: fell back after %s, want %s", item, settings, wait, item.wait)
				}
			})
		}
	}
}

// Without the probe a platform slow to answer is waited out: the upgrade
// takes the answer however long it comes, within the caller's deadline, and
// the dial never falls back for it. The same answer is given up on with the
// defaults, after their wait.
func TestH1UpgradeWithoutProbeWaitsOutASlowAnswer(t *testing.T) {
	const answerDelay = 20 * time.Second
	for _, item := range []struct {
		settings *H1UpgradeSettings
		// from the dial until the answer the dial selects
		elapsed   time.Duration
		upgrades  []string
		webSocket bool
	}{
		{settings: testingH1UpgradeWithoutProbe(), elapsed: answerDelay, upgrades: []string{H1FramerXlProtocol}},
		{settings: &H1UpgradeSettings{Timeout: -time.Second}, elapsed: answerDelay, upgrades: []string{H1FramerXlProtocol}},
		// the defaults' wait, then a WebSocket answered as slowly
		{settings: DefaultH1UpgradeSettings(), elapsed: 5*time.Second + answerDelay, upgrades: []string{H1FramerXlProtocol, "websocket"}, webSocket: true},
	} {
		synctest.Test(t, func(t *testing.T) {
			resetH1UpgradeTestState(t)
			peer := newH1DeadlinePeer(t, 0, http.StatusSwitchingProtocols)
			peer.responseDelay = answerDelay
			ctx := withH1UpgradeSettings(t.Context(), item.settings)
			stats := &H1PlusStats{}
			start := time.Now()
			conn, err := DialH1Messages(ctx, h1DeadlineAddress, nil, peer.wsDialer(time.Minute), H1FramerXlProtocol, 65535, true, stats)
			if err != nil {
				t.Fatalf("settings %+v: dial: %v", item.settings, err)
			}
			defer conn.Close()
			if elapsed := time.Since(start); elapsed != item.elapsed {
				t.Fatalf("settings %+v: dial took %s, want %s", item.settings, elapsed, item.elapsed)
			}
			attempts := peer.snapshot()
			upgrades := []string{}
			for _, attempt := range attempts {
				upgrades = append(upgrades, attempt.upgrade)
			}
			if len(upgrades) != len(item.upgrades) {
				t.Fatalf("settings %+v: upgrades %q, want %q", item.settings, upgrades, item.upgrades)
			}
			for i := range upgrades {
				if upgrades[i] != item.upgrades[i] {
					t.Fatalf("settings %+v: upgrades %q, want %q", item.settings, upgrades, item.upgrades)
				}
			}
			_, webSocket := conn.(*websocket.Conn)
			if webSocket != item.webSocket {
				t.Fatalf("settings %+v: selected %T, want WebSocket %t", item.settings, conn, item.webSocket)
			}
			snapshot := stats.Snapshot()
			if item.webSocket {
				if snapshot.Accepted != 0 || snapshot.Fallbacks != 1 || snapshot.WebSocketSelected != 1 {
					t.Fatalf("settings %+v: stats %+v, want one fallback to WebSocket", item.settings, snapshot)
				}
			} else if snapshot.Accepted != 1 || snapshot.Fallbacks != 0 || snapshot.WebSocketSelected != 0 {
				t.Fatalf("settings %+v: stats %+v, want one h1+ selection", item.settings, snapshot)
			}
		})
	}
}
