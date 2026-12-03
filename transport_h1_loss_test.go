package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// The hold of the dns carriers while h1 dials again a connection it lost
// (PlatformTransport.holdAfterH1Loss), by itself on a synctest clock. The
// carriers on a network are in transport_dns_only_network_test.go.

// A transport that is held by its owner, so that only the test moves it.
func newH1LossTestTransport(
	t *testing.T,
	ctx context.Context,
	targetMode TransportMode,
) *carrierTestTransport {
	t.Helper()
	network := newCarrierTestNetwork(carrierTestLatency)
	certificate := newCarrierTestSpaceCertificate(t)
	strategy := newCarrierTestStrategy(ctx, network, certificate.roots, carrierTestClientOptions{})
	settings := newCarrierTestTransportSettings(network, certificate.roots)
	settings.ReconnectJitter = DefaultPlatformTransportSettings().ReconnectJitter
	settings.StartDisabled = true
	return newCarrierTestTransport(ctx, strategy, settings, targetMode)
}

// How long the hold parks the mode, and whether it ended with the context.
func (self *carrierTestTransport) holdAfterH1Loss(ctx context.Context, mode TransportMode) (time.Duration, bool) {
	startTime := time.Now()
	held := self.transport.holdAfterH1Loss(ctx, mode)
	return time.Since(startTime), !held
}

// A lost h1 connection parks each dns carrier of an Auto transport for its mode
// delay from h1's dial, and for the longest spread and that delay while h1 has
// not dialed. It parks no direct carrier.
func TestHoldAfterH1LossParksTheDnsCarriers(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		auto := newH1LossTestTransport(t, ctx, TransportModeAuto)
		settings := auto.transport.settings
		lost := func(mode TransportMode) time.Duration {
			t.Helper()
			auto.transport.noteH1Loss(0)
			hold, ended := auto.holdAfterH1Loss(ctx, mode)
			if ended {
				t.Fatal("the hold ended with the context")
			}
			return hold
		}

		if hold, _ := auto.holdAfterH1Loss(ctx, TransportModeH3Dns); hold != 0 {
			t.Errorf("a transport that never lost h1 held h3dns for %s", hold)
		}
		if hold := lost(TransportModeH3Dns); hold != settings.ReconnectJitter+2*settings.ModeInitialDelay {
			t.Errorf("h3dns held for %s with no dial of h1", hold)
		}
		if hold := lost(TransportModeH3DnsPump); hold != settings.ReconnectJitter+3*settings.ModeInitialDelay {
			t.Errorf("h3dnspump held for %s with no dial of h1", hold)
		}
		if hold := lost(TransportModeH3); hold != 0 {
			t.Errorf("direct h3, which covers the gap, held for %s", hold)
		}
		if hold := lost(TransportModeH1); hold != 0 {
			t.Errorf("h1 held for %s for itself", hold)
		}
		time.AfterFunc(time.Second, auto.transport.noteH1Dial)
		if hold := lost(TransportModeH3Dns); hold != time.Second+2*settings.ModeInitialDelay {
			t.Errorf("h3dns held for %s with h1's dial after a second", hold)
		}
		// the next loss waits for the next dial, whatever the last one's was
		if hold := lost(TransportModeH3Dns); hold != settings.ReconnectJitter+2*settings.ModeInitialDelay {
			t.Errorf("h3dns held for %s after an earlier loss's dial", hold)
		}

		explicit := newH1LossTestTransport(t, ctx, TransportModeH3Dns)
		explicit.transport.noteH1Loss(0)
		if hold, _ := explicit.holdAfterH1Loss(ctx, TransportModeH3Dns); hold != 0 {
			t.Errorf("an explicit dns carrier held for %s", hold)
		}
		auto.close(t)
		explicit.close(t)
		carrierTestCancelAndWait(cancel)
	})
}

// The hold ends once h1 has failed on this network, once a better mode carries
// the transport, at a network change, which has its own, and with the context.
func TestHoldAfterH1LossEndsEarly(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		auto := newH1LossTestTransport(t, ctx, TransportModeAuto)
		settings := auto.transport.settings

		auto.transport.noteH1Loss(0)
		time.AfterFunc(2*time.Second, func() { auto.transport.setH1DialFailed(true) })
		if hold, _ := auto.holdAfterH1Loss(ctx, TransportModeH3Dns); hold != 2*time.Second {
			t.Errorf("h3dns held for %s past an h1 that failed", hold)
		}
		auto.transport.setH1DialFailed(false)

		auto.transport.noteH1Loss(0)
		time.AfterFunc(3*time.Second, func() { auto.transport.setActiveMode(TransportModeH3) })
		if hold, _ := auto.holdAfterH1Loss(ctx, TransportModeH3Dns); hold != 3*time.Second {
			t.Errorf("h3dns held for %s past a better mode", hold)
		}
		auto.transport.setActiveMode(TransportModeNone)

		auto.transport.noteH1Loss(0)
		time.AfterFunc(2*time.Second, auto.transport.Kick)
		if hold, _ := auto.holdAfterH1Loss(ctx, TransportModeH3Dns); hold != 2*time.Second {
			t.Errorf("h3dns held for %s past a network change", hold)
		}
		kickTime := time.Now()
		if !auto.transport.holdAfterKick(ctx, TransportModeH3Dns) || time.Since(kickTime) != 2*settings.ModeInitialDelay {
			t.Errorf("h3dns held for %s after the network change", time.Since(kickTime))
		}

		auto.transport.noteH1Loss(0)
		holdCtx, holdCancel := context.WithCancel(ctx)
		time.AfterFunc(time.Second, holdCancel)
		if hold, ended := auto.holdAfterH1Loss(holdCtx, TransportModeH3Dns); hold != time.Second || !ended {
			t.Errorf("h3dns held for %s past its context, ended %t", hold, ended)
		}
		auto.close(t)
		carrierTestCancelAndWait(cancel)
	})
}

// Only the loss of a connection whose peer was heard until about its end parks
// the dns carriers: a path that went silent may carry no h1.
func TestHoldAfterH1LossOnlyOfAPeerThatWasHeard(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		auto := newH1LossTestTransport(t, ctx, TransportModeAuto)
		settings := auto.transport.settings
		auto.transport.noteH1Loss(settings.WriteTimeout)
		if hold, _ := auto.holdAfterH1Loss(ctx, TransportModeH3Dns); hold != 0 {
			t.Errorf("h3dns held for %s after a silent path", hold)
		}
		auto.transport.noteH1Loss(settings.WriteTimeout - time.Millisecond)
		if hold, _ := auto.holdAfterH1Loss(ctx, TransportModeH3Dns); hold == 0 {
			t.Error("h3dns was not held after a loss of a path that works")
		}
		// a server's pings keep a path heard: two of them fit in the bound
		if settings.WriteTimeout < 2*settings.PingTimeout {
			t.Errorf("the bound %s is under two pings of %s", settings.WriteTimeout, settings.PingTimeout)
		}
		auto.close(t)
		carrierTestCancelAndWait(cancel)
	})
}
