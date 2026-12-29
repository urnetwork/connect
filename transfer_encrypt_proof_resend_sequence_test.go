package connect

// An identity proof belongs to a handshake its session already has. When its
// send sequence has closed, the resend opens another without a new handshake.

import (
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A pair with the timers and buffers of a client's defaults.
func proofResendPair(t *testing.T, configure func(side int, s *ClientSettings)) *tlsWirePair {
	return newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(side int, s *ClientSettings) {
		d := DefaultClientSettings()
		s.EncryptionSettings.IdentityProofResendInterval = d.EncryptionSettings.IdentityProofResendInterval
		s.EncryptionSettings.TlsTimeout = d.EncryptionSettings.TlsTimeout
		s.EncryptionSettings.IdleTimeout = d.EncryptionSettings.IdleTimeout
		s.SendBufferSettings = d.SendBufferSettings
		s.ReceiveBufferSettings = d.ReceiveBufferSettings
		configure(side, s)
	})
}

// When side 0 started each of its handshakes, one for each epoch and session.
// accept is the rest of the wire policy.
func (self *tlsWirePair) handshakeStarts(accept func(side int, wire []byte) bool) func() []time.Duration {
	start := time.Now()
	epochs := map[string]bool{}
	starts := []time.Duration{}
	self.setWirePolicy(func(side int, wire []byte) bool {
		if side == 0 {
			if ec := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake); ec != nil && isClientHelloRecord(ec.Payload) {
				if key := fmt.Sprintf("%x %t", ec.EpochId, ec.Companion); !epochs[key] {
					epochs[key] = true
					starts = append(starts, time.Since(start))
				}
			}
		}
		return accept == nil || accept(side, wire)
	})
	return func() []time.Duration {
		self.wireLock.Lock()
		defer self.wireLock.Unlock()
		return slices.Clone(starts)
	}
}

// One handshake for each session, whatever closes the sequence between two
// proof resends.
func TestProofResendOpensItsSequenceWithoutANewHandshake(t *testing.T) {
	for _, c := range []struct {
		name string
		// one message in each: false the main session, true the companion
		companions []bool
		configure  func(s *ClientSettings)
	}{
		{"idle main sequence", []bool{false}, func(s *ClientSettings) {
			s.SendBufferSettings.IdleTimeout = 5 * time.Second
		}},
		{"idle companion sequence", []bool{true}, func(s *ClientSettings) {
			s.SendBufferSettings.IdleTimeout = 5 * time.Second
		}},
		{"two sessions with one sequence place", []bool{false, true}, func(s *ClientSettings) {
			s.SendBufferSettings.MaxSequenceCount = 1
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := proofResendPair(t, func(side int, s *ClientSettings) {
					if side == 0 {
						c.configure(s)
					}
					s.EncryptionSettings.resendsProvenIdentityForTest = true
				})
				defer p.close()
				handshakes := p.handshakeStarts(nil)
				for i, companion := range c.companions {
					opts := []any{}
					if companion {
						opts = append(opts, CompanionContract())
					}
					if err := p.waitResult("a session's first message", p.send(fmt.Sprint(i), opts...)); err != nil {
						t.Fatal(err)
					}
				}
				// past every resend
				time.Sleep(3 * time.Minute)
				synctest.Wait()
				if starts := handshakes(); len(starts) != len(c.companions) {
					t.Fatalf("%d handshakes, want %d, one for each session: %v", len(starts), len(c.companions), starts[:min(8, len(starts))])
				}
			})
		})
	}
}

// A peer that seals has verified the proof, and is not sent it again. Every
// session sent it four times more within half a minute, about 7.5 KB each with
// the post-quantum part, and two devices hold four sessions: of the traffic
// between two devices that had only said hello, two thirds were such proofs.
func TestProofIsNotSentAgainToAPeerThatSeals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := proofResendPair(t, func(int, *ClientSettings) {})
		defer p.close()
		// the packs each session of a side sent a proof in, by epoch
		proofs := map[string]map[string]bool{}
		p.setWirePolicy(func(side int, wire []byte) bool {
			if ec := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof); ec != nil {
				key := fmt.Sprintf("side %d %s companion=%t %x", side, ec.SessionRole, ec.Companion, ec.EpochId)
				if proofs[key] == nil {
					proofs[key] = map[string]bool{}
				}
				pack, _ := tlsWireContents(wire)
				proofs[key][string(pack.MessageId)] = true
			}
			return true
		})
		for side := range 2 {
			if err := p.waitResult("a message", p.sendFrom(side, fmt.Sprintf("from %d", side))); err != nil {
				t.Fatal(err)
			}
		}
		// past every resend
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		p.wireLock.Lock()
		defer p.wireLock.Unlock()
		if len(proofs) < 2 {
			t.Fatalf("%d sessions sent a proof, want one of each side at least", len(proofs))
		}
		for key, packs := range proofs {
			if len(packs) != 1 {
				t.Errorf("%s: the proof was sent %d times, want once", key, len(packs))
			}
		}
	})
}

// What the resend is for: the peer missed the first proof, and the sequence
// that carried it has closed. The resend opens another, as soon as it has a
// place, and the peer verifies the handshake it already has.
func TestMissedProofArrivesOnANewSequence(t *testing.T) {
	for _, taken := range []bool{false, true} {
		t.Run(fmt.Sprintf("place taken=%t", taken), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := proofResendPair(t, func(side int, s *ClientSettings) {
					// the first sequence ends between the resends at 2 and 6 s
					s.SendBufferSettings.AckTimeout = 4500 * time.Millisecond
					if side == 0 && taken {
						s.SendBufferSettings.MaxSequenceCount = 1
					}
				})
				defer p.close()
				// each session's first sequence loses its proof, however often it
				// is sent
				firstSequences := map[bool]string{}
				handshakes := p.handshakeStarts(func(side int, wire []byte) bool {
					ec := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof)
					if side != 0 || ec == nil {
						return true
					}
					pack, _ := tlsWireContents(wire)
					if firstSequences[ec.GetCompanion()] == "" {
						firstSequences[ec.GetCompanion()] = string(pack.SequenceId)
					}
					return firstSequences[ec.GetCompanion()] != string(pack.SequenceId)
				})
				start := time.Now()
				if err := p.waitResult("the message behind the lost proof", p.send("first")); err == nil {
					t.Fatal("the peer opened a message before it had the proof")
				}
				want := 1
				if taken {
					// holds the only place until its own sequence closes, at 9 s
					want = 2
					if err := p.waitResult("the companion message", p.send("companion", CompanionContract())); err == nil {
						t.Fatal("the peer opened a companion message before it had the proof")
					}
				} else {
					// the resend at 6 s
					time.Sleep(6*time.Second - time.Since(start))
				}
				time.Sleep(100 * time.Millisecond)
				synctest.Wait()
				opening := p.clients[1].EncryptionSessionManager().Lookup(p.ids[0], sequenceTlsRoleServer, false)
				if opening == nil || sessionEstablishedEpochId(opening) == (Id{}) {
					t.Fatal("the resent proof did not reach the peer")
				}
				if err := p.waitResult("the message after the resent proof", p.send("second")); err != nil {
					t.Fatal(err)
				}
				if starts := handshakes(); len(starts) != want {
					t.Fatalf("%d handshakes, want %d, the one whose proof was resent among them: %v", len(starts), want, starts)
				}
			})
		})
	}
}

// A session without a handshake still starts one, also when a proof opens its
// sequence: the resend of a session that ends meanwhile takes a new session.
// What follows on that sequence is sealed on the wire.
func TestProofOnANewSessionStartsItsHandshake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var p *tlsWirePair
		var ended atomic.Bool
		start := time.Now()
		p = proofResendPair(t, func(side int, s *ClientSettings) {
			s.EncryptionSettings.Mode = EncryptionModeOpportunistic
			s.EncryptionSettings.resendsProvenIdentityForTest = true
			if side != 0 {
				return
			}
			s.SendBufferSettings.IdleTimeout = 5 * time.Second
			s.ReceiveBufferSettings.IdleTimeout = 5 * time.Second
			s.SendBufferSettings.beforeCreateSendSequenceForTest = func(id sendSequenceId) {
				if time.Since(start) < 10*time.Second || ended.Load() || id.Destination != p.ids[1] {
					return
				}
				m := p.clients[0].EncryptionSessionManager()
				m.stateLock.Lock()
				defer m.stateLock.Unlock()
				ended.Store(m.retireIdleSessionWithLock())
			}
		})
		defer p.close()
		var clear []string
		handshakes := p.handshakeStarts(func(side int, wire []byte) bool {
			if side == 0 {
				pack, _ := tlsWireContents(wire)
				clear = append(clear, tlsWireApplicationLabels(t, pack.GetFrames())...)
				return true
			}
			// the peer's own resends would hold the session that is to end
			return ended.Load() || time.Since(start) < 10*time.Second ||
				tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof) == nil
		})
		if err := p.waitResult("the first message", p.send("first")); err != nil {
			t.Fatal(err)
		}
		// the resend at 14 s, and the new session's handshake: its first
		// message comes again after 2 s, once the peer has closed the older
		// sequence
		time.Sleep(17500 * time.Millisecond)
		synctest.Wait()
		if !ended.Load() {
			t.Fatal("no resend opened a sequence as its session ended")
		}
		if err := p.waitResult("the message on the resend's sequence", p.send("second")); err != nil {
			t.Fatal(err)
		}
		if starts := handshakes(); len(starts) != 2 {
			t.Fatalf("%d handshakes, want one for each session: %v", len(starts), starts)
		}
		p.wireLock.Lock()
		defer p.wireLock.Unlock()
		if slices.Contains(clear, "second") {
			t.Fatalf("application data in the clear on the wire: %q", clear)
		}
	})
}
