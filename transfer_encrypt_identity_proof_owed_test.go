package connect

// The peer opens nothing sealed under an epoch before it has verified this
// side's identity proof for it. A second send sequence to the peer starts a
// newer epoch, and a proof whose worker had not sent it by then was dropped,
// first send and resends alike. What the established epoch had sealed, and the
// newer ClientHello in order behind it, then waited. An epoch now seals only
// once its proof is on the send path (`sealingEpochWithLock`).

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// A newer epoch starts while the established one's proof is late: nothing goes
// out sealed under the established one before the send path has its proof, and
// every message arrives, for the main and the companion session, first handshake and renewal,
// with the proof's resends and without. The transfer lifetimes are 15 minutes,
// so a message the peer could not open would not arrive.
func TestNothingIsSealedAheadOfALateIdentityProof(t *testing.T) {
	for _, companion := range []bool{false, true} {
		for _, renewal := range []bool{false, true} {
			for _, resend := range []bool{false, true} {
				t.Run(fmt.Sprintf("companion=%t/renewal=%t/resend=%t", companion, renewal, resend), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						testIdentityProofAfterNewerEpoch(t, companion, renewal, resend)
					})
				})
			}
		}
	}
}

func testIdentityProofAfterNewerEpoch(t *testing.T, companion bool, renewal bool, resend bool) {
	const lifetime = 15 * time.Minute
	p := newTlsWirePair(t, [2]Id{NewId(), NewId()}, [2]OutOfBandControl{}, func(_ int, s *ClientSettings) {
		s.EncryptionSettings.TlsTimeout = 60 * time.Second
		s.EncryptionSettings.IdleTimeout = lifetime
		s.EncryptionSettings.EncryptionControlUseCompanion = companion
		s.SendBufferSettings.AckTimeout = lifetime
		s.ReceiveBufferSettings.GapTimeout = lifetime
		if resend {
			s.EncryptionSettings.IdentityProofResendInterval = 2 * time.Second
		}
	})
	defer p.close()
	sender := p.clients[0]
	opts := []any{}
	if companion {
		opts = append(opts, CompanionContract())
	}
	session := sender.EncryptionSessionManager().Acquire(p.ids[1], sequenceTlsRoleClient, companion)
	defer session.Release()

	// the epochs by wire id, and the one whose first proof is late
	var stateLock sync.Mutex
	epochs := map[Id]*tlsHandshakeEpoch{}
	var late *tlsHandshakeEpoch
	hold := false
	proceed := make(chan struct{})
	releaseProof := sync.OnceFunc(func() { close(proceed) })
	defer releaseProof()
	// The newer handshake begins once "second" is sent: on the wire under the
	// prior epoch in a renewal, waiting for a cipher in a first handshake.
	begin := make(chan struct{})
	releaseNewer := sync.OnceFunc(func() { close(begin) })
	defer releaseNewer()
	session.beforeEncryptedControlForTest = func(e *tlsHandshakeEpoch, ec *protocol.EncryptedControl) {
		wait := func() <-chan struct{} {
			stateLock.Lock()
			defer stateLock.Unlock()
			epochs[e.epochId] = e
			if late != nil && e != late {
				return begin
			}
			if !hold || ec.ControlType != protocol.EncryptedControlType_EncryptedControlIdentityProof {
				return nil
			}
			hold = false
			late = e
			return proceed
		}()
		if wait != nil {
			<-wait
		}
	}
	lateProofCount := 0
	// whether record is sealed under e, and whether the send path has yet to
	// take e's proof
	opensUnder := func(e *tlsHandshakeEpoch, record []byte) (opens bool, awaiting bool) {
		cipher, awaiting := func() (*sequenceCipher, bool) {
			session.stateLock.Lock()
			defer session.stateLock.Unlock()
			return e.derivedTlsCipher, e.awaitingProofHandOff
		}()
		if cipher == nil {
			return false, awaiting
		}
		plaintext, err := cipher.Open(record)
		if err != nil {
			return false, awaiting
		}
		MessagePoolReturn(plaintext)
		return true, awaiting
	}
	// the records side 0 has sealed, those of them that went out under the late
	// epoch before the send path had its proof, and where the newer ClientHello
	// stands in its sequence
	sealedCount, aheadCount := 0, 0
	newerHellos := []uint64{}
	p.setWirePolicy(func(side int, wire []byte) bool {
		pack, record := tlsWireContents(wire)
		if side == 0 && 0 < len(record) {
			sealedCount += 1
		}
		if labels := tlsWireApplicationLabels(t, pack.GetFrames()); 0 < len(labels) {
			t.Errorf("Required mode sent %q in the clear", labels)
		}
		stateLock.Lock()
		defer stateLock.Unlock()
		if side == 0 && 0 < len(record) && late != nil && lateProofCount == 0 {
			if opens, awaiting := opensUnder(late, record); opens && awaiting {
				aheadCount += 1
			}
		}
		if hello := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlHandshake); side == 0 && hello != nil &&
			late != nil && isClientHelloRecord(hello.Payload) && epochs[RequireIdFromBytes(hello.EpochId)] != late {
			newerHellos = append(newerHellos, pack.GetSequenceNumber())
		}
		proof := tlsWireControl(wire, protocol.EncryptedControlType_EncryptedControlIdentityProof)
		if side != 0 || proof == nil {
			return true
		}
		e := epochs[RequireIdFromBytes(proof.EpochId)]
		if e == nil || !ed25519.Verify(sender.ClientKeyManager().PublicKey(), e.tlsExporter, proof.Payload) {
			t.Error("a proof does not sign the exporter of the epoch it names")
		} else if e == late {
			lateProofCount += 1
		}
		return true
	})

	if renewal {
		if err := p.waitResult("delivery before the renewal", p.send("before", opts...)); err != nil {
			t.Fatal(err)
		}
	}
	func() {
		stateLock.Lock()
		defer stateLock.Unlock()
		hold = true
	}()
	if renewal {
		// as a new send sequence of the class restarts it
		session.restartHandshake()
		synctest.Wait()
	}
	sealed := p.send("sealed", opts...)
	synctest.Wait()
	func() {
		stateLock.Lock()
		defer stateLock.Unlock()
		if late == nil || late.epochId != sessionEstablishedEpochId(session) {
			t.Fatal("the epoch whose proof is late is not the established one")
		}
	}()
	wireCounts := func() (int, []uint64) {
		p.wireLock.Lock()
		defer p.wireLock.Unlock()
		return sealedCount, slices.Clone(newerHellos)
	}
	before, _ := wireCounts()
	// a second send sequence to the peer starts the newer epoch
	second := p.send("second", append(slices.Clone(opts), ForceStream())...)
	synctest.Wait()
	if session.epochIdOf(session.currentEpoch()) == late.epochId {
		t.Fatal("no newer epoch started")
	}
	// a renewal goes on under its prior epoch, and a first handshake has none
	if after, hellos := wireCounts(); (before < after) != renewal || len(hellos) != 0 {
		t.Fatalf("%d records sealed and %d newer ClientHellos before the newer handshake begins", after-before, len(hellos))
	}
	releaseNewer()
	synctest.Wait()
	if _, hellos := wireCounts(); len(hellos) == 0 || renewal && slices.Contains(hellos, 0) {
		t.Fatalf("the newer ClientHello stands at %v in its sequence, want behind what the prior epoch sealed", hellos)
	}
	if !resend {
		releaseProof()
	}

	for what, receipt := range map[string]<-chan error{"sealed": sealed, "second": second} {
		if err := p.waitResult("the receipt of "+what, receipt); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	want := []string{"sealed", "second"}
	if renewal {
		want = append(want, "before")
	}
	got := p.deliveries(1)
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("deliveries %q, want %q", got, want)
	}
	p.wireLock.Lock()
	ahead := aheadCount
	p.wireLock.Unlock()
	if ahead != 0 {
		t.Fatalf("%d records went out under the late epoch before the send path had its proof", ahead)
	}
	// both sides end on the newer epoch
	time.Sleep(time.Second)
	synctest.Wait()
	receiver := p.clients[1].EncryptionSessionManager().Lookup(p.ids[0], sequenceTlsRoleServer, companion)
	if id := sessionEstablishedEpochId(session); id == late.epochId || receiver == nil || sessionEstablishedEpochId(receiver) != id {
		t.Fatal("the peers did not establish the newer epoch")
	}
}

// A superseded epoch that never established owes no proof: nothing was sealed
// with it. Handshake bytes stay the newest epoch's alone.
func TestSupersededEpochSendsNoControl(t *testing.T) {
	session := &peerEncryptionSession{}
	epoch := func() *tlsHandshakeEpoch {
		ctx, cancel := context.WithCancel(t.Context())
		return &tlsHandshakeEpoch{ctx: ctx, cancel: cancel}
	}
	failed, established, newest := epoch(), epoch(), epoch()
	session.establishedEpoch, session.epoch = established, newest
	const handshake = protocol.EncryptedControlType_EncryptedControlHandshake
	const proof = protocol.EncryptedControlType_EncryptedControlIdentityProof
	for _, c := range []struct {
		name        string
		e           *tlsHandshakeEpoch
		controlType protocol.EncryptedControlType
		want        bool
	}{
		{"failed handshake", failed, handshake, false},
		{"failed proof", failed, proof, false},
		{"established handshake", established, handshake, false},
		{"established proof", established, proof, true},
		{"newest handshake", newest, handshake, true},
		{"newest proof", newest, proof, true},
	} {
		if got := session.sendsControl(c.e, c.controlType); got != c.want {
			t.Errorf("%s: sent=%t, want %t", c.name, got, c.want)
		}
	}
}
