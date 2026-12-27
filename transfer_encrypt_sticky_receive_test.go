package connect

// What a peer has in flight in plaintext when this side latches
// (`EncryptionSettings.StickyRequired`), and what becomes of it: the measurement
// that C16 waited for (sidecar's owner decision 224) and the gate that closes at
// the peer's first sealed frame (transfer_encrypt_sticky_receive.go).

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A wire of that length: each message leaves it delay after it entered, in order.
func stickyDelayLine(ctx context.Context, in chan []byte, delay time.Duration) chan []byte {
	if delay <= 0 {
		return in
	}
	type onItsWay struct {
		message []byte
		at      time.Time
	}
	line := make(chan onItsWay, 1<<16)
	out := make(chan []byte)
	go func() {
		defer close(line)
		for {
			select {
			case <-ctx.Done():
				return
			case message, ok := <-in:
				if !ok {
					return
				}
				line <- onItsWay{message: message, at: time.Now().Add(delay)}
			}
		}
	}()
	go func() {
		defer close(out)
		for next := range line {
			select {
			case <-ctx.Done():
				MessagePoolReturn(next.message)
				continue
			case <-time.After(time.Until(next.at)):
			}
			if !forwardOwnedTestWire(ctx, out, next.message) {
				continue
			}
		}
	}()
	return out
}

// What one run of a steady sender lost.
type stickyInFlight struct {
	sent     int
	arrived  int
	readable int
}

// a sends at a steady rate from its first frame on, Opportunistic, over a wire
// of delay each way, to b, which latches. Answers how many of a's frames b's
// application never got, of those that b acknowledged.
func stickyMeasureInFlight(t *testing.T, delay time.Duration, every time.Duration, unacknowledged bool, receiveTimeout time.Duration) stickyInFlight {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	rig := newStickyRig(t, ctx, stickyRigSettings{
		aMode:   EncryptionModeOpportunistic,
		bMode:   EncryptionModeOpportunistic,
		bSticky: true,
		delay:   delay,
		// the bubble's clock starts in 2000, before contracts were enabled
		mutateB: func(s *ClientSettings) {
			s.ContractManagerSettings.NetworkEventTimeEnableContracts = time.Unix(0, 0)
			s.EncryptionSettings.TlsTimeout = 60 * time.Second
			s.EncryptionSettings.StickyRequiredReceiveTimeout = receiveTimeout
		},
		mutateA: func(s *ClientSettings) {
			s.ContractManagerSettings.NetworkEventTimeEnableContracts = time.Unix(0, 0)
			s.SendBufferSettings.MinResendInterval = 4*delay + 500*time.Millisecond
		},
	})
	// counted as they come: the rig's own channels drop what nobody takes
	seals, arrived := atomic.Int32{}, atomic.Int32{}
	last := make(chan struct{})
	for _, client := range []*Client{rig.a, rig.b} {
		client.EncryptionSessionManager().AddEncryptionEventCallback(func(event *EncryptionEvent) {
			if event.Type == EncryptionEventSealed {
				seals.Add(1)
			}
		})
	}
	rig.b.AddReceiveCallback(func(source TransferPath, frames []*protocol.Frame, _ Peer) {
		for _, frame := range frames {
			message, err := FromFrame(frame)
			if err != nil {
				continue
			}
			if simple, ok := message.(*protocol.SimpleMessage); ok && simple.Content == "last" {
				close(last)
			} else if ok {
				arrived.Add(1)
			}
		}
	})
	result := stickyInFlight{}
	opts := []any{}
	if unacknowledged {
		opts = append(opts, NoAck())
	}
	// until both have sealed, and a few trips past it
	var end time.Time
	for end.IsZero() || time.Now().Before(end) {
		admitted, err := stickySend(t, rig.a, rig.bClientId, "frame", 30*time.Second, opts...)
		if !admitted {
			t.Fatalf("frame %d was refused after %d seals: %v", result.sent, seals.Load(), err)
		}
		result.sent += 1
		time.Sleep(every)
		if end.IsZero() && 2 <= seals.Load() {
			end = time.Now().Add(4*delay + 300*time.Millisecond)
		}
	}
	if admitted, err := stickySend(t, rig.a, rig.bClientId, "last", 30*time.Second); !admitted {
		t.Fatalf("the last send was refused: %v", err)
	}
	select {
	case <-last:
	case <-ctx.Done():
		t.Fatalf("the last frame never arrived, after %d of %d", arrived.Load(), result.sent)
	}
	// an unordered frame may come after the last one
	time.Sleep(4*delay + 100*time.Millisecond)
	result.arrived = int(arrived.Load())
	result.readable = rig.aWire.readable()
	return result
}

// The measurement (sidecar's owner decision 224): what a peer has in flight when
// this side latches is one trip of it, and a gate that closes at this side's seal
// loses it. The gate that waits for the peer's first sealed frame loses nothing.
func TestStickyRequiredTakesWhatWasInFlightAtTheSeal(t *testing.T) {
	const every = 2 * time.Millisecond
	for _, unacknowledged := range []bool{false, true} {
		for _, delay := range []time.Duration{10 * time.Millisecond, 50 * time.Millisecond, 150 * time.Millisecond} {
			name := fmt.Sprintf("delay=%s/unacknowledged=%t", delay, unacknowledged)
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					before := stickyMeasureInFlight(t, delay, every, unacknowledged, -1)
					after := stickyMeasureInFlight(t, delay, every, unacknowledged, 0)
					t.Logf("one way %s, a frame each %s: closed at this side's seal, %d of %d frames lost (%s of traffic); closed at the peer's first sealed frame, %d of %d",
						delay, every, before.sent-before.arrived, before.sent, time.Duration(before.sent-before.arrived)*every,
						after.sent-after.arrived, after.sent)
					if after.sent != after.arrived {
						t.Errorf("%d of %d frames were lost", after.sent-after.arrived, after.sent)
					}
					if before.sent == before.arrived {
						t.Error("the gate that closes at this side's seal lost nothing, so the wire measures nothing")
					}
					if after.readable == 0 || after.sent <= after.readable {
						t.Errorf("%d of %d frames crossed readable: the run has no plaintext before the seal and sealed frames after", after.readable, after.sent)
					}
				})
			})
		}
	}
}

// The gate closes: at the peer's first sealed frame in order, for a sequence that
// starts after it, at the bound for a peer that shows nothing, and once.
func TestStickyRequiredReceiveGateCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 60 * time.Second
		settings := &EncryptionSettings{Mode: EncryptionModeOpportunistic, StickyRequired: true, TlsTimeout: timeout}
		newSession := func() (*peerEncryptionSession, *stickyRequiredPeer) {
			sticky := &stickyRequiredPeer{}
			return &peerEncryptionSession{settings: settings, stickyRequired: sticky}, sticky
		}
		plain := func(ack bool) *receiveItem { return &receiveItem{unwrapped: true, ack: ack} }
		sealed := func(ack bool) *receiveItem { return &receiveItem{ack: ack} }

		session, sticky := newSession()
		sequence := &ReceiveSequence{session: session}
		if sequence.refusesPlaintextItem(plain(true)) {
			t.Error("refused before any seal")
		}
		sticky.seal()
		if sequence.refusesPlaintextItem(plain(true)) || sequence.refusesPlaintextItem(plain(false)) {
			t.Error("refused what was in flight at this side's seal")
		}
		if !session.RequireEncryption() {
			t.Error("this side still sends in plaintext after its seal")
		}
		// a sealed frame that asks for no acknowledgement has no place in the order
		sequence.refusesPlaintextItem(sealed(false))
		if !sequence.refusesPlaintextItem(plain(false)) || sequence.refusesPlaintextItem(plain(true)) {
			t.Error("an unordered sealed frame closes the gate for its kind alone")
		}
		sequence.refusesPlaintextItem(sealed(true))
		if !sequence.refusesPlaintextItem(plain(true)) {
			t.Error("taken after the peer's first sealed frame")
		}
		if !session.peerHasSealed() {
			t.Error("a sequence that starts now would take plaintext")
		}
		// another sequence, older than that frame, may have its own in flight, until the bound
		other := &ReceiveSequence{session: session}
		if other.refusesPlaintextItem(plain(true)) {
			t.Error("refused what another sequence had in flight")
		}
		time.Sleep(timeout)
		if !other.refusesPlaintextItem(plain(true)) {
			t.Error("taken past the bound")
		}

		// a peer that forces resets wins no second window
		session, sticky = newSession()
		sequence = &ReceiveSequence{session: session}
		sticky.seal()
		time.Sleep(timeout / 2)
		sticky.seal()
		time.Sleep(timeout / 2)
		if !sequence.refusesPlaintextItem(plain(true)) {
			t.Error("a second seal inside the latch began the bound again")
		}

		// Required takes none, ever
		required := &peerEncryptionSession{settings: &EncryptionSettings{Mode: EncryptionModeRequired}}
		if !(&ReceiveSequence{session: required}).refusesPlaintextItem(plain(true)) {
			t.Error("Required took plaintext")
		}
	})
}

// A client that waits for `StickyRequiredWhile` sends and takes plaintext as one
// without the latch, and holds each peer that sealed from the moment it turns on.
func TestStickyRequiredWaitsForWhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		on := &atomic.Bool{}
		settings := &EncryptionSettings{Mode: EncryptionModeOpportunistic, StickyRequired: true, ExposeVerifiedPeerClientKey: true, StickyRequiredWhile: on, TlsTimeout: time.Minute}
		sticky := &stickyRequiredPeer{while: on}
		session := &peerEncryptionSession{settings: settings, stickyRequired: sticky}
		sequence := &ReceiveSequence{session: session}
		sticky.seal()
		sequence.refusesPlaintextItem(&receiveItem{ack: true})
		plain := &receiveItem{unwrapped: true, ack: true}
		if session.RequireEncryption() || sequence.refusesPlaintextItem(plain) || settings.verifiedHost() {
			t.Error("the latch acts before it is wanted")
		}
		on.Store(true)
		if !session.RequireEncryption() || !sequence.refusesPlaintextItem(plain) || !settings.verifiedHost() {
			t.Error("a peer that sealed before is not held")
		}
		on.Store(false)
		if session.RequireEncryption() || sequence.refusesPlaintextItem(plain) {
			t.Error("the latch acts when it is wanted no more")
		}
	})
}

// What the gate costs a sequence that receives sealed frames, and one of a peer
// that never seals: both are every packet of a provider.
func BenchmarkStickyRequiredReceiveGate(b *testing.B) {
	for _, c := range []struct {
		name   string
		sticky bool
		while  *atomic.Bool
		item   *receiveItem
	}{
		{name: "off", item: &receiveItem{unwrapped: true, ack: true}},
		{name: "waiting", sticky: true, while: &atomic.Bool{}, item: &receiveItem{unwrapped: true, ack: true}},
		{name: "plaintext", sticky: true, item: &receiveItem{unwrapped: true, ack: true}},
		{name: "sealed", sticky: true, item: &receiveItem{ack: true}},
	} {
		b.Run(c.name, func(b *testing.B) {
			session := &peerEncryptionSession{settings: &EncryptionSettings{Mode: EncryptionModeOpportunistic, StickyRequired: c.sticky, StickyRequiredWhile: c.while}}
			if c.sticky {
				session.stickyRequired = &stickyRequiredPeer{while: c.while}
			}
			sequence := &ReceiveSequence{session: session}
			b.ReportAllocs()
			for b.Loop() {
				if sequence.refusesPlaintextItem(c.item) {
					b.Fatal("refused")
				}
			}
		})
	}
}
