package connect

// The sequence identity proof (transfer_encrypt.go, transfer_key.go,
// transfer_encrypt_post_quantum_identity.go) against a peer composed here from
// crypto/tls, crypto/ed25519 and crypto/mldsa. A proof is the peer's Ed25519
// signature over the exporter of this TLS connection, and for a listed peer its
// ML-DSA-87 signature over a statement that names the exporter too. What this
// package sends must be the signature the reference makes, and a session must
// show its cipher for exactly the proofs the reference verifies: none that is
// forged, another session's or epoch's, this side's own, or another key's.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/tls"
	"encoding/pem"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// The exporter labels of the wire protocol.
const (
	vettedSequenceKeyLabel   = "urnetwork-connect-aead"
	vettedSequenceProofLabel = "urnetwork-connect-identity-proof"
)

// The client key's signatures, and the checks of them, over any bytes and over
// a certificate chain, whose message is its pem blocks one after another.
func TestClientKeySignaturesMatchVettedEd25519(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for range 60 {
		privateKey, publicKey := parityRand.ed25519Key()
		keyManager := &ClientKeyManager{privateKey: privateKey, publicKey: publicKey}
		if !bytes.Equal(keyManager.PublicKey(), publicKey) {
			t.Fatalf("public key %x, want %x", keyManager.PublicKey(), publicKey)
		}
		message := parityRand.bytes(1 + parityRand.IntN(300))
		signature := keyManager.Sign(message)
		if want := ed25519.Sign(privateKey, message); !bytes.Equal(signature, want) {
			t.Fatalf("message %x signs to %x, want %x", message, signature, want)
		}
		assertVettedEd25519Verdicts(t, parityRand, publicKey, message, signature, func(publicKey ed25519.PublicKey, message []byte, signature []byte) bool {
			return VerifyClientKeySignature(publicKey, message, signature)
		})
		for _, byteCount := range []int{0, 31, 33} {
			if VerifyClientKeySignature(make([]byte, byteCount), message, signature) {
				t.Fatalf("a %d-byte key verifies", byteCount)
			}
		}

		chain := [][]byte{}
		for range 1 + parityRand.IntN(3) {
			chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: parityRand.bytes(1 + parityRand.IntN(400))}))
		}
		message = slices.Concat(chain...)
		signature = keyManager.SignCertChain(chain)
		if want := ed25519.Sign(privateKey, message); !bytes.Equal(signature, want) {
			t.Fatalf("chain %x signs to %x, want %x", message, signature, want)
		}
		assertVettedEd25519Verdicts(t, parityRand, publicKey, message, signature, func(publicKey ed25519.PublicKey, message []byte, signature []byte) bool {
			return VerifyCertChainSignature(publicKey, [][]byte{message}, signature)
		})
		if !VerifyCertChainSignature(publicKey, chain, signature) {
			t.Fatal("the reference's chain signature is refused")
		}
		swapped := append(slices.Clone(chain[1:]), chain[0])
		for description, changedChain := range map[string][][]byte{
			"a missing block":  chain[1:],
			"a repeated block": append(slices.Clone(chain), chain[0]),
			"swapped blocks":   swapped,
			"no chain":         nil,
		} {
			if want := ed25519.Verify(publicKey, slices.Concat(changedChain...), signature); VerifyCertChainSignature(publicKey, changedChain, signature) != want {
				t.Fatalf("%s: verifies %t, crypto/ed25519 says %t", description, !want, want)
			} else if want && 1 < len(chain) {
				t.Fatalf("%s: crypto/ed25519 verifies it", description)
			}
		}
	}
}

// Every identity proof this package puts on the wire, the first and its
// resends, is the Ed25519 signature over the exporter the other end derives,
// and names the session's role, companion and epoch.
func TestSentIdentityProofMatchesThePeersExporter(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for _, role := range []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer} {
		for _, companion := range []bool{false, true} {
			clientState, serverState := vettedTlsStates(t, tls.VersionTLS13)
			ownState, peerState := clientState, serverState
			wantRole := protocol.SequenceRole_SequenceRoleClient
			if role == sequenceTlsRoleServer {
				ownState, peerState = serverState, clientState
				wantRole = protocol.SequenceRole_SequenceRoleServer
			}
			record, exporter, err := deriveSequenceSecrets(ownState)
			if err != nil {
				t.Fatal(err)
			}
			peerExporter, err := peerState.ExportKeyingMaterial(vettedSequenceProofLabel, nil, 32)
			if err != nil {
				t.Fatal(err)
			}

			privateKey, publicKey := parityRand.ed25519Key()
			settings := DefaultEncryptionSettings()
			settings.IdentityProofResendInterval = time.Millisecond
			client := &Client{log: NewNoopLogger(), settings: DefaultClientSettings()}
			keyManager := &ClientKeyManager{privateKey: privateKey, publicKey: publicKey}
			manager := NewEncryptionSessionManager(t.Context(), client, keyManager, &EncryptionSettings{Mode: EncryptionModeOff})
			session := newPeerEncryptionSession(manager.ctx, manager, client, NewId(), role, settings, nil, companion)
			session.refs = 1
			epoch := newVettedIdentityEpoch(session, NewId(), exporter, record)

			// takes each control where it would be packed, and holds it there
			// until the epoch ends
			controls := make(chan []byte, 16)
			bufferCtx, bufferCancel := context.WithCancel(t.Context())
			buffer := &SendBuffer{ctx: bufferCtx, client: client, log: client.log}
			var sentCount atomic.Int64
			buffer.beforeEncryptedControlPackForTest = func(controlBytes []byte) {
				sentCount.Add(1)
				controls <- bytes.Clone(controlBytes)
				<-epoch.ctx.Done()
			}
			client.sendBuffer = buffer

			session.sendIdentityProofOnce(epoch)
			// a second call sends nothing: one proof, then only resends
			session.sendIdentityProofOnce(epoch)
			resendDone := make(chan struct{})
			go func() {
				defer close(resendDone)
				session.resendIdentityProofForEstablishment(epoch)
			}()
			for i := range 2 {
				var controlBytes []byte
				select {
				case controlBytes = <-controls:
				case <-time.After(30 * time.Second):
					t.Fatalf("role %s: identity proof %d was not sent", role, i)
				}
				control := &protocol.EncryptedControl{}
				if err := proto.Unmarshal(controlBytes, control); err != nil {
					t.Fatal(err)
				}
				want := &protocol.EncryptedControl{
					ControlType: protocol.EncryptedControlType_EncryptedControlIdentityProof,
					Payload:     ed25519.Sign(privateKey, peerExporter),
					SessionRole: wantRole,
					Companion:   companion,
					EpochId:     epoch.epochId[:],
				}
				// a session that asks for a post-quantum proof says so on
				// every control
				want.PostQuantumIdentityRequested = control.PostQuantumIdentityRequested
				if !proto.Equal(control, want) {
					t.Fatalf("role %s: sent %v, want %v", role, control, want)
				}
			}
			bufferCancel()
			epoch.cancel()
			<-resendDone
			session.close()
			session.workers.close()
			<-session.workers.Done()
			manager.Close()
			if sentCount.Load() != 2 {
				t.Fatalf("%d proofs were sent, want one and one resend", sentCount.Load())
			}
		}
	}
}

// An epoch whose TLS handshake has completed, as completeHandshake leaves it,
// and the current one of the session.
func newVettedIdentityEpoch(session *peerEncryptionSession, epochId Id, exporter []byte, record *sequenceCipher) *tlsHandshakeEpoch {
	ctx, cancel := context.WithCancel(session.ctx)
	epoch := &tlsHandshakeEpoch{
		ctx:               ctx,
		cancel:            cancel,
		epochId:           epochId,
		handshakeDone:     make(chan struct{}),
		establishmentDone: make(chan struct{}),
		tlsExporter:       exporter,
		derivedTlsCipher:  record,
		// a responder takes a proof only for an attempt whose ClientHello it answered
		clientHelloAnswered: session.role == sequenceTlsRoleServer,
	}
	session.stateLock.Lock()
	defer session.stateLock.Unlock()
	session.epoch = epoch
	return epoch
}

func vettedIdentityOutcome(session *peerEncryptionSession, epoch *tlsHandshakeEpoch) (verified bool, failed bool) {
	session.stateLock.Lock()
	defer session.stateLock.Unlock()
	return epoch.peerIdentityVerified, epoch.identityFailed
}

// A session shows its cipher for exactly the first proof crypto/ed25519
// verifies over its own exporter under the peer's key, whatever came first: the
// proof, the key or the end of the handshake. Any other first proof ends the
// epoch, which no later proof revives, and a rekey answers only for its own
// exporter, leaving the epoch before it serving.
func TestPeerIdentityProofVerdictsMatchVettedEd25519(t *testing.T) {
	parityRand := newVettedParityRand(t)
	ownPrivateKey, ownPublicKey := parityRand.ed25519Key()
	clientSettings := DefaultClientSettings()
	clientSettings.Log = NewNoopLogger()
	clientSettings.EncryptionSettings.Mode = EncryptionModeOpportunistic
	client := NewClient(t.Context(), NewId(), NewNoContractClientOob(), clientSettings)
	defer client.Cancel()
	keyManager := &ClientKeyManager{privateKey: ownPrivateKey, publicKey: ownPublicKey}
	manager := NewEncryptionSessionManager(t.Context(), client, keyManager, clientSettings.EncryptionSettings)

	// the identity point, under which R = B and S = 1 verifies over any
	// message without a private key
	weakPublicKey := append([]byte{1}, make([]byte, 31)...)
	weakSignature := slices.Concat([]byte{0x58}, bytes.Repeat([]byte{0x66}, 31), []byte{1}, make([]byte, 31))

	type proofCase struct {
		description string
		// the key the contract gave for the peer, and the first proof
		peerPublicKey []byte
		payload       []byte
	}
	verifiedCount, failedCount := 0, 0
	for i := range 240 {
		role := []sequenceTlsRole{sequenceTlsRoleClient, sequenceTlsRoleServer}[i%2]
		session := newPeerEncryptionSession(manager.ctx, manager, client, NewId(), role, clientSettings.EncryptionSettings, nil, false)
		session.retain()
		peerPrivateKey, peerPublicKey := parityRand.ed25519Key()
		otherPrivateKey, otherPublicKey := parityRand.ed25519Key()
		exporter, otherExporter := parityRand.bytes(32), parityRand.bytes(32)
		record, err := newSequenceRecordCipher(parityRand.bytes(32))
		if err != nil {
			t.Fatal(err)
		}
		genuine := ed25519.Sign(peerPrivateKey, exporter)
		cases := []proofCase{
			{description: "the peer's proof", peerPublicKey: peerPublicKey, payload: genuine},
			{description: "random bytes", peerPublicKey: peerPublicKey, payload: parityRand.bytes(64)},
			{description: "a changed proof", peerPublicKey: peerPublicKey, payload: parityRand.flipBit(genuine)},
			{description: "another key's proof", peerPublicKey: peerPublicKey, payload: ed25519.Sign(otherPrivateKey, exporter)},
			{description: "the proof for another key", peerPublicKey: otherPublicKey, payload: genuine},
			{description: "another session's proof", peerPublicKey: peerPublicKey, payload: ed25519.Sign(peerPrivateKey, otherExporter)},
			{description: "this side's own proof", peerPublicKey: peerPublicKey, payload: keyManager.Sign(exporter)},
			{description: "a truncated exporter", peerPublicKey: peerPublicKey, payload: ed25519.Sign(peerPrivateKey, exporter[:31])},
			{description: "R and S swapped", peerPublicKey: peerPublicKey, payload: slices.Concat(genuine[32:], genuine[:32])},
			{description: "a key of small order", peerPublicKey: weakPublicKey, payload: weakSignature},
			{description: "a short proof", peerPublicKey: peerPublicKey, payload: genuine[:63]},
			{description: "a long proof", peerPublicKey: peerPublicKey, payload: append(slices.Clone(genuine), 0)},
		}
		c := cases[i/2%len(cases)]
		want := len(c.payload) == ed25519.SignatureSize && ed25519.Verify(c.peerPublicKey, exporter, c.payload) &&
			!bytes.Equal(c.peerPublicKey, weakPublicKey)
		if want != (i/2%len(cases) == 0) {
			t.Fatalf("%s: the reference verifies %t", c.description, want)
		}

		epoch := newVettedIdentityEpoch(session, NewId(), exporter, record)
		deliver := func(payload []byte, epochId Id) {
			session.DeliverEncryptedControl(&protocol.EncryptedControl{
				ControlType: protocol.EncryptedControlType_EncryptedControlIdentityProof,
				Payload:     payload,
				EpochId:     epochId[:],
			})
		}
		// a proof that names another epoch is not this one's, whatever it signs
		deliver(genuine, NewId())
		if verified, failed := vettedIdentityOutcome(session, epoch); verified || failed {
			t.Fatal("a proof of another epoch decided this one")
		}
		switch parityRand.IntN(3) {
		case 0:
			session.SetPeerClientPublicKey(c.peerPublicKey)
			deliver(c.payload, epoch.epochId)
		case 1:
			deliver(c.payload, epoch.epochId)
			session.SetPeerClientPublicKey(c.peerPublicKey)
		case 2:
			// before the handshake ends
			func() {
				session.stateLock.Lock()
				defer session.stateLock.Unlock()
				epoch.tlsExporter = nil
			}()
			deliver(c.payload, epoch.epochId)
			session.SetPeerClientPublicKey(c.peerPublicKey)
			if session.Cipher() != nil {
				t.Fatal("a session shows a cipher before its exporter")
			}
			func() {
				session.stateLock.Lock()
				defer session.stateLock.Unlock()
				epoch.tlsExporter = exporter
			}()
			session.maybeVerifyPendingPeerIdentityProof(epoch)
		}
		assertOutcome := func(when string) {
			t.Helper()
			verified, failed := vettedIdentityOutcome(session, epoch)
			if verified != want || failed == want {
				t.Fatalf("%s, %s: verified %t failed %t, the reference verifies %t\nkey %x exporter %x proof %x", c.description, when, verified, failed, want, c.peerPublicKey, exporter, c.payload)
			}
			if cipher := session.Cipher(); (cipher != nil) != want || want && cipher != record {
				t.Fatalf("%s, %s: shows a cipher %t, the reference verifies %t", c.description, when, cipher != nil, want)
			}
		}
		assertOutcome("first")
		// the first decision stands against a proof of either kind
		deliver(genuine, epoch.epochId)
		deliver(parityRand.bytes(64), epoch.epochId)
		session.SetPeerClientPublicKey(peerPublicKey)
		assertOutcome("after more proofs")
		if !want {
			failedCount += 1
			session.close()
			continue
		}
		verifiedCount += 1

		// a rekey with the first epoch's proof replayed, then with its own
		rekeyExporter := parityRand.bytes(32)
		rekeyRecord, err := newSequenceRecordCipher(parityRand.bytes(32))
		if err != nil {
			t.Fatal(err)
		}
		replayed := newVettedIdentityEpoch(session, NewId(), rekeyExporter, rekeyRecord)
		deliver(genuine, replayed.epochId)
		if verified, failed := vettedIdentityOutcome(session, replayed); verified || !failed || session.Cipher() != record {
			t.Fatalf("a replayed proof on a rekey: verified %t failed %t", verified, failed)
		}
		rekeyed := newVettedIdentityEpoch(session, NewId(), rekeyExporter, rekeyRecord)
		deliver(ed25519.Sign(peerPrivateKey, rekeyExporter), rekeyed.epochId)
		if verified, failed := vettedIdentityOutcome(session, rekeyed); !verified || failed {
			t.Fatalf("a rekey's own proof: verified %t failed %t", verified, failed)
		}
		if session.role == sequenceTlsRoleServer {
			// a responder seals under its prior epoch until the peer is seen
			// sealing under the rekey (sealingEpochWithLock)
			if session.Cipher() != record {
				t.Fatal("a responder sealed under a rekey before the peer did")
			}
			session.observePeerSealed(rekeyRecord)
		}
		if session.Cipher() != rekeyRecord {
			t.Fatal("a verified rekey does not seal")
		}
		session.close()
	}
	if verifiedCount != 20 || failedCount != 220 {
		t.Fatalf("%d verified and %d failed", verifiedCount, failedCount)
	}
}

// The post-quantum half of the decision, for each way a peer can be listed and
// each proof it can show, against crypto/mldsa over the statement of
// PQ-IDENTITY.md 3.3, under the table of its 3.4, and crypto/sha256 for the
// listed hash.
func TestPeerPostQuantumIdentityDecisionMatchesVettedMlDsa(t *testing.T) {
	parityRand := newVettedParityRand(t)
	const kind = protocol.ClientPostQuantumKeyKind_ClientPostQuantumKeyMlDsa87
	const proofTag = "urnetwork-sequence-post-quantum-identity-proof-v1"
	newKey := func() *mldsa.PrivateKey {
		privateKey, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), parityRand.bytes(32))
		if err != nil {
			t.Fatal(err)
		}
		return privateKey
	}
	statement := func(role byte, signerId Id, verifierId Id, epochId Id, exporter []byte) []byte {
		return slices.Concat([]byte(proofTag), []byte{0, 1, role}, signerId[:], verifierId[:], epochId[:], exporter)
	}
	sign := func(privateKey *mldsa.PrivateKey, statement []byte, context string) []byte {
		signature, err := privateKey.Sign(nil, statement, &mldsa.Options{Context: context})
		if err != nil {
			t.Fatal(err)
		}
		return signature
	}
	sealCount, refuseCount := 0, 0
	for range 12 {
		peerKey, otherKey := newKey(), newKey()
		peerId, ownId, epochId := parityRand.id(), parityRand.id(), parityRand.id()
		exporter := parityRand.bytes(32)
		role := byte(1 + parityRand.IntN(2))
		publicKey, otherPublicKey := peerKey.PublicKey().Bytes(), otherKey.PublicKey().Bytes()
		listedHash := sha256.Sum256(slices.Concat([]byte("urnetwork-client-post-quantum-key-hash-v1"), []byte{0, 1}, publicKey))
		own := statement(role, peerId, ownId, epochId, exporter)
		genuine := sign(peerKey, own, proofTag)
		for description, proof := range map[string]*protocol.PostQuantumIdentityProof{
			"the peer's proof":        {Kind: kind, PublicKey: publicKey, Signature: genuine},
			"no proof":                nil,
			"a changed proof":         {Kind: kind, PublicKey: publicKey, Signature: parityRand.flipBit(genuine)},
			"a short proof":           {Kind: kind, PublicKey: publicKey, Signature: genuine[:len(genuine)-1]},
			"another key":             {Kind: kind, PublicKey: otherPublicKey, Signature: sign(otherKey, own, proofTag)},
			"another key's signature": {Kind: kind, PublicKey: publicKey, Signature: sign(otherKey, own, proofTag)},
			"another kind":            {Kind: 2, PublicKey: publicKey, Signature: genuine},
			"the other role":          {Kind: kind, PublicKey: publicKey, Signature: sign(peerKey, statement(3-role, peerId, ownId, epochId, exporter), proofTag)},
			"the ids swapped":         {Kind: kind, PublicKey: publicKey, Signature: sign(peerKey, statement(role, ownId, peerId, epochId, exporter), proofTag)},
			"another epoch":           {Kind: kind, PublicKey: publicKey, Signature: sign(peerKey, statement(role, peerId, ownId, parityRand.id(), exporter), proofTag)},
			"another exporter":        {Kind: kind, PublicKey: publicKey, Signature: sign(peerKey, statement(role, peerId, ownId, epochId, parityRand.bytes(32)), proofTag)},
			"no context":              {Kind: kind, PublicKey: publicKey, Signature: sign(peerKey, own, "")},
		} {
			verifies := func() bool {
				if proof == nil || proof.Kind != kind || sha256.Sum256(slices.Concat([]byte("urnetwork-client-post-quantum-key-hash-v1"), []byte{0, 1}, proof.PublicKey)) != listedHash {
					return false
				}
				shownKey, err := mldsa.NewPublicKey(mldsa.MLDSA87(), proof.PublicKey)
				return err == nil && mldsa.Verify(shownKey, own, proof.Signature, &mldsa.Options{Context: proofTag}) == nil
			}()
			if verifies != (description == "the peer's proof") {
				t.Fatalf("%s: the reference verifies %t", description, verifies)
			}
			for _, strict := range []bool{false, true} {
				for listing, listed := range map[string]*PeerClientPostQuantumKeyListing{
					"listed":       {Kind: kind, KindName: "ml-dsa-87", Hash: listedHash},
					"unlisted":     nil,
					"unknown kind": {KindName: "a-later-kind", Hash: listedHash},
					"another hash": {Kind: kind, KindName: "ml-dsa-87", Hash: parityRand.array32()},
				} {
					// a listed peer must prove its key; an unlisted one seals
					// classically, unless strict
					wantMode := PeerIdentityModeNone
					switch listing {
					case "listed":
						if verifies {
							wantMode = PeerIdentityModeHybrid
						}
					case "unlisted":
						if !strict {
							wantMode = PeerIdentityModeClassical
						}
					}
					decision := decidePeerPostQuantumIdentity(listed, strict, proof, nil, protocol.SequenceRole(role), peerId, ownId, epochId, exporter)
					if decision.mode != wantMode || (decision.failure == "") != (wantMode != PeerIdentityModeNone) {
						t.Fatalf("%s, %s, strict %t: seals %q (%s), want %q", description, listing, strict, decision.mode, decision.failure, wantMode)
					}
					if wantMode == PeerIdentityModeNone {
						refuseCount += 1
						continue
					}
					sealCount += 1
					if wantMode != PeerIdentityModeHybrid {
						continue
					}
					// the key kept for later epochs answers only for a proof of
					// the epoch at hand
					rekeyEpochId, rekeyExporter := parityRand.id(), parityRand.bytes(32)
					if again := decidePeerPostQuantumIdentity(listed, strict, proof, decision.verifiedKey, protocol.SequenceRole(role), peerId, ownId, rekeyEpochId, rekeyExporter); again.failure == "" {
						t.Fatal("a replayed proof seals a rekey")
					}
					rekeyProof := &protocol.PostQuantumIdentityProof{Kind: kind, PublicKey: publicKey, Signature: sign(peerKey, statement(role, peerId, ownId, rekeyEpochId, rekeyExporter), proofTag)}
					if again := decidePeerPostQuantumIdentity(listed, strict, rekeyProof, decision.verifiedKey, protocol.SequenceRole(role), peerId, ownId, rekeyEpochId, rekeyExporter); again.mode != PeerIdentityModeHybrid {
						t.Fatalf("a rekey's own proof fails: %s", again.failure)
					}
				}
			}
		}
	}
	if sealCount == 0 || refuseCount == 0 {
		t.Fatalf("%d seals and %d refusals do not exercise both", sealCount, refuseCount)
	}
}
