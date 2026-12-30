package connect

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A pair whose second client learns the first one's key keyDelay after it asks, and what the wire carries from the first:
// the times of the copies of its messages, and how many proofs.
func unreadProbePair(t *testing.T, keyDelay time.Duration, probeInterval time.Duration) (p *tlsWirePair, copies func() []time.Duration, proofs func() int) {
	p = proofResendPair(t, func(side int, s *ClientSettings) {
		s.EncryptionSettings.UnreadProbeInterval = probeInterval
		if side == 0 {
			return
		}
		newFetcher := s.EncryptionSettings.NewPeerClientPublicKeyFetcher
		s.EncryptionSettings.NewPeerClientPublicKeyFetcher = func(peer Id) func(context.Context) ([]byte, error) {
			fetch := newFetcher(peer)
			return func(ctx context.Context) ([]byte, error) {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(keyDelay):
					return fetch(ctx)
				}
			}
		}
	})
	startTime := time.Now()
	times := []time.Duration{}
	proofIds := map[string]bool{}
	p.setWirePolicy(func(side int, wire []byte) bool {
		if side != 0 {
			return true
		}
		if tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof) != nil {
			pack, _ := tlsWireContents(wire)
			proofIds[string(pack.MessageId)] = true
		}
		frame, sealed := p.open(wire)
		if 0 < len(tlsWireApplicationLabels(t, frame.GetPack().GetFrames())) {
			if !sealed {
				t.Error("a message in plaintext")
			}
			times = append(times, time.Since(startTime))
		}
		return true
	})
	copies = func() []time.Duration {
		p.wireLock.Lock()
		defer p.wireLock.Unlock()
		return slices.Clone(times)
	}
	proofs = func() int {
		p.wireLock.Lock()
		defer p.wireLock.Unlock()
		return len(proofIds)
	}
	return p, copies, proofs
}

// The first message of a session reaches a peer that is still waiting for the key it judges the proof by. The peer drops it
// and says so, and has nothing of its own to seal. The message goes again soon after the peer has the key, and not at its own
// timer two seconds later, and the proof isn't sent a second time.
func TestFirstMessageGoesAgainSoonAfterThePeerHasTheKey(t *testing.T) {
	for _, c := range []struct {
		keyDelay time.Duration
		limit    time.Duration
	}{
		{50 * time.Millisecond, 150 * time.Millisecond},
		{250 * time.Millisecond, 350 * time.Millisecond},
		// the message's own timer, 300 ms by then, has taken over
		{600 * time.Millisecond, 950 * time.Millisecond},
	} {
		for _, probes := range []bool{true, false} {
			t.Run(fmt.Sprintf("key after %s probes=%t", c.keyDelay, probes), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					interval := time.Duration(0)
					if probes {
						interval = DefaultClientSettings().EncryptionSettings.UnreadProbeInterval
					}
					p, copies, proofs := unreadProbePair(t, c.keyDelay, interval)
					defer p.close()
					startTime := time.Now()
					if err := p.waitResult("the first message", p.send("first")); err != nil {
						t.Fatal(err)
					}
					elapsed := time.Since(startTime)
					if !probes {
						// what the probe is for
						if elapsed < time.Second {
							t.Fatalf("without the probe the message took %s: the peer did not drop it", elapsed)
						}
						return
					}
					if c.limit < elapsed {
						t.Errorf("the message took %s, want at most %s: copies at %v", elapsed, c.limit, copies())
					}
					// past every resend
					written := len(copies())
					time.Sleep(3 * time.Minute)
					synctest.Wait()
					if after := copies(); len(after) != written {
						t.Errorf("an acknowledged message went again: %v", after)
					}
					if n := proofs(); n != 1 {
						t.Errorf("the proof was sent %d times, want once", n)
					}
					if delivered := p.deliveries(1); !slices.Equal(delivered, []string{"first"}) {
						t.Errorf("delivered %q", delivered)
					}
				})
			})
		}
	}
}

// To a peer that never gets the key the message goes twice more soon, and then at its own timer, ever more seldom. The
// peer's later nacks begin no other round.
func TestUnreadProbesEndForAPeerThatNeverSeals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, copies, _ := unreadProbePair(t, time.Hour, DefaultClientSettings().EncryptionSettings.UnreadProbeInterval)
		defer p.close()
		p.send("first")
		time.Sleep(1900 * time.Millisecond)
		synctest.Wait()
		early := copies()
		if len(early) != 5 {
			t.Fatalf("%d copies in the first two seconds, want the first and four more: %v", len(early), early)
		}
		for i := 2; i < len(early); i += 1 {
			if early[i]-early[i-1] < early[i-1]-early[i-2] {
				t.Errorf("copies at %v, want no wait shorter than the one before", early)
			}
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if all := copies(); 5 < len(all)-len(early) {
			t.Errorf("%d more copies in ten seconds: %v", len(all)-len(early), all)
		}
	})
}
