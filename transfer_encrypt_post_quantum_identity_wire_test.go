// Post-quantum peer identity over real TLS between two production clients
// (PQ-IDENTITY.md): the request rides the handshake, the proof rides the
// identity proof, a stripped proof fails closed, and a rekey proves again.
package connect

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"slices"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// The ClientKeySeed newTlsWirePair gives a side.
func tlsWirePairSeed(side int) []byte {
	return bytes.Repeat([]byte{byte(31 + side)}, ed25519.SeedSize)
}

// The platform's listing of a pair side: its Ed25519 key with the hash of the
// post-quantum key derived from the same seed.
func tlsWirePostQuantumListing(t *testing.T, side int) *PeerClientKeyListing {
	t.Helper()
	privateKey, err := protocol.NewClientPostQuantumPrivateKey(postQuantumIdentityTestKind, tlsWirePairSeed(side))
	if err != nil {
		t.Fatal(err)
	}
	hash, err := protocol.ClientPostQuantumKeyHash(postQuantumIdentityTestKind, privateKey.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return &PeerClientKeyListing{
		PublicKey: ed25519.NewKeyFromSeed(tlsWirePairSeed(side)).Public().(ed25519.PublicKey),
		PostQuantumKey: &PeerClientPostQuantumKeyListing{
			Kind:     postQuantumIdentityTestKind,
			KindName: "ml-dsa-87",
			Hash:     hash,
		},
	}
}

// Both pair sides read the other's listing, with its post-quantum hash.
func tlsWirePostQuantumListings(t *testing.T, ids [2]Id) func(int, *ClientSettings) {
	return func(side int, settings *ClientSettings) {
		listing := tlsWirePostQuantumListing(t, 1-side)
		settings.EncryptionSettings.NewPeerClientKeyListingFetcher = func(peer Id) func(context.Context) (*PeerClientKeyListing, error) {
			return func(context.Context) (*PeerClientKeyListing, error) {
				if peer != ids[1-side] {
					return nil, context.Canceled
				}
				return listing, nil
			}
		}
	}
}

// Every clear EncryptedControl in a wire message.
func tlsWireControls(wire []byte) []*protocol.EncryptedControl {
	pack, _ := tlsWireContents(wire)
	var controls []*protocol.EncryptedControl
	for _, f := range pack.GetFrames() {
		if f.MessageType == protocol.MessageType_TransferEncryptedControl {
			ec := &protocol.EncryptedControl{}
			if err := proto.Unmarshal(f.MessageBytes, ec); err != nil {
				panic(err)
			}
			controls = append(controls, ec)
		}
	}
	return controls
}

// The wire message with every post-quantum proof removed, as an attacker on the
// path would send it. Everything else is re-encoded as it was.
func tlsWireWithoutPostQuantumProof(t *testing.T, wire []byte) []byte {
	t.Helper()
	strip := func(pack *protocol.Pack) {
		for _, f := range pack.Frames {
			if f.MessageType != protocol.MessageType_TransferEncryptedControl {
				continue
			}
			ec := &protocol.EncryptedControl{}
			if err := proto.Unmarshal(f.MessageBytes, ec); err != nil {
				t.Fatal(err)
			}
			ec.PostQuantumIdentityProof = nil
			messageBytes, err := proto.Marshal(ec)
			if err != nil {
				t.Fatal(err)
			}
			f.MessageBytes = messageBytes
		}
	}
	var envelope protocol.TransferFrame
	if err := proto.Unmarshal(wire, &envelope); err != nil {
		t.Fatal(err)
	}
	if f := envelope.GetFrame(); f != nil && f.MessageType == protocol.MessageType_TransferPack {
		pack := &protocol.Pack{}
		if err := proto.Unmarshal(f.MessageBytes, pack); err != nil {
			t.Fatal(err)
		}
		strip(pack)
		packBytes, err := proto.Marshal(pack)
		if err != nil {
			t.Fatal(err)
		}
		f.MessageBytes = packBytes
	} else if pack := envelope.GetPack(); pack != nil {
		strip(pack)
	}
	out, err := proto.Marshal(&envelope)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The identity of side's established epoch toward its peer, in role.
func tlsWireVerifiedIdentity(p *tlsWirePair, side int, role sequenceTlsRole) (*PeerIdentity, Id) {
	session := p.clients[side].EncryptionSessionManager().Lookup(p.ids[1-side], role, false)
	if session == nil {
		return nil, Id{}
	}
	identity, ok := session.verifiedPeerIdentityDetail()
	if !ok {
		return nil, Id{}
	}
	session.stateLock.Lock()
	defer session.stateLock.Unlock()
	return identity, session.establishedEpoch.epochId
}

// Two Required clients whose platform lists both post-quantum keys seal
// hybrid in both directions. Every control either sends asks for the peer's
// proof, handshake bytes included, and each identity proof carries one.
func TestRequiredSessionHybridIdentityOverTheWire(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		ids := [2]Id{NewId(), NewId()}
		p := newTlsWirePair(t, ids, [2]OutOfBandControl{}, tlsWirePostQuantumListings(t, ids))
		defer p.close()
		var unasked [2]int
		var handshakes, postQuantumProofs [2]int
		p.setWirePolicy(func(side int, wire []byte) bool {
			for _, ec := range tlsWireControls(wire) {
				if !ec.PostQuantumIdentityRequested {
					unasked[side] += 1
				}
				switch ec.ControlType {
				case protocol.EncryptedControlType_EncryptedControlHandshake:
					handshakes[side] += 1
				case protocol.EncryptedControlType_EncryptedControlIdentityProof:
					if ec.PostQuantumIdentityProof != nil {
						postQuantumProofs[side] += 1
					}
				}
			}
			return true
		})
		receipt := p.send("hybrid")
		if err := p.waitResult("application receipt", receipt); err != nil || !slices.Equal(p.deliveries(1), []string{"hybrid"}) {
			t.Fatalf("ack=%v deliveries=%v", err, p.deliveries(1))
		}
		p.await("both sides sealed hybrid", func() bool {
			sender, _ := tlsWireVerifiedIdentity(p, 0, sequenceTlsRoleClient)
			responder, _ := tlsWireVerifiedIdentity(p, 1, sequenceTlsRoleServer)
			return sender != nil && responder != nil
		})
		sender, _ := tlsWireVerifiedIdentity(p, 0, sequenceTlsRoleClient)
		responder, _ := tlsWireVerifiedIdentity(p, 1, sequenceTlsRoleServer)
		for side, identity := range []*PeerIdentity{sender, responder} {
			listed := tlsWirePostQuantumListing(t, 1-side).PostQuantumKey.Hash
			if identity.IdentityMode != PeerIdentityModeHybrid || !bytes.Equal(identity.PostQuantumKeyHash, listed[:]) {
				t.Fatalf("side %d sealed %s with hash %x", side, identity.IdentityMode, identity.PostQuantumKeyHash)
			}
		}
		p.wireLock.Lock()
		defer p.wireLock.Unlock()
		for side := range 2 {
			if unasked[side] != 0 || handshakes[side] == 0 || postQuantumProofs[side] == 0 {
				t.Fatalf("side %d: %d controls without the request, %d handshake controls, %d post-quantum proofs", side, unasked[side], handshakes[side], postQuantumProofs[side])
			}
		}
	})
}

// An attacker on the path who strips the post-quantum proof from the
// responder's identity proof, as one that forges Ed25519 must, fails the
// sender's epoch closed: the platform lists the responder's post-quantum key,
// and the Required gate holds the application data.
func TestRequiredSessionStrippedPostQuantumProofFailsClosed(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		ids := [2]Id{NewId(), NewId()}
		p := newTlsWirePair(t, ids, [2]OutOfBandControl{}, tlsWirePostQuantumListings(t, ids))
		defer p.close()
		var held []byte
		p.setWirePolicy(func(side int, wire []byte) bool {
			if side != 1 {
				return true
			}
			for _, ec := range tlsWireControls(wire) {
				if ec.ControlType == protocol.EncryptedControlType_EncryptedControlIdentityProof && ec.PostQuantumIdentityProof != nil {
					if held == nil {
						held = bytes.Clone(wire)
					}
					return false
				}
			}
			return true
		})
		receipt := p.send("withheld")
		p.await("the responder's identity proof", func() bool { return held != nil })
		p.wireLock.Lock()
		stripped := tlsWireWithoutPostQuantumProof(t, held)
		p.wireLock.Unlock()
		if controls := tlsWireControls(stripped); len(controls) == 0 || controls[0].PostQuantumIdentityProof != nil || len(controls[0].Payload) != ed25519.SignatureSize {
			t.Fatal("the stripped proof is not an Ed25519-only proof")
		}
		p.in[0] <- MessagePoolCopy(stripped)
		sender := p.clients[0].EncryptionSessionManager().Lookup(ids[1], sequenceTlsRoleClient, false)
		p.await("the sender's epoch to fail", func() bool {
			sender.stateLock.Lock()
			defer sender.stateLock.Unlock()
			return sender.lastEstablishFailureReason != ""
		})
		sender.stateLock.Lock()
		reason := sender.lastEstablishFailureReason
		established := sender.establishedEpoch
		sender.stateLock.Unlock()
		AssertEqual(t, "post-quantum identity proof missing", reason)
		if established != nil || sender.Cipher() != nil {
			t.Fatal("the sender sealed without the post-quantum proof")
		}
		if delivered := p.deliveries(1); len(delivered) != 0 {
			t.Fatalf("application data reached the responder: %v", delivered)
		}
		AssertEqual(t, uint64(1), p.clients[0].EncryptionSessionManager().PeerIdentityModeStats().PostQuantumFailedCount)
		select {
		case err := <-receipt:
			t.Fatalf("the send completed: %v", err)
		default:
		}
	})
}

// A rekey proves the post-quantum identity again: the new epoch seals hybrid
// on a proof of its own, signed for its own epoch.
func TestRequiredSessionRekeyProvesPostQuantumIdentityAgain(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		ids := [2]Id{NewId(), NewId()}
		p := newTlsWirePair(t, ids, [2]OutOfBandControl{}, tlsWirePostQuantumListings(t, ids))
		defer p.close()
		proofs := map[Id][]byte{}
		p.setWirePolicy(func(side int, wire []byte) bool {
			if side != 1 {
				return true
			}
			for _, ec := range tlsWireControls(wire) {
				if ec.ControlType == protocol.EncryptedControlType_EncryptedControlIdentityProof && ec.PostQuantumIdentityProof != nil && 0 < len(ec.EpochId) {
					proofs[RequireIdFromBytes(ec.EpochId)] = bytes.Clone(ec.PostQuantumIdentityProof.Signature)
				}
			}
			return true
		})
		receipt := p.send("first")
		if err := p.waitResult("first receipt", receipt); err != nil {
			t.Fatal(err)
		}
		var firstEpochId Id
		p.await("the first epoch sealed hybrid", func() bool {
			identity, epochId := tlsWireVerifiedIdentity(p, 0, sequenceTlsRoleClient)
			firstEpochId = epochId
			return identity != nil && identity.IdentityMode == PeerIdentityModeHybrid
		})
		sender := p.clients[0].EncryptionSessionManager().Lookup(ids[1], sequenceTlsRoleClient, false)
		sender.restartHandshake()
		var rekeyEpochId Id
		p.await("the rekey sealed hybrid", func() bool {
			identity, epochId := tlsWireVerifiedIdentity(p, 0, sequenceTlsRoleClient)
			rekeyEpochId = epochId
			return identity != nil && identity.IdentityMode == PeerIdentityModeHybrid && epochId != firstEpochId
		})
		receipt = p.send("after rekey")
		if err := p.waitResult("rekeyed receipt", receipt); err != nil || !slices.Equal(p.deliveries(1), []string{"first", "after rekey"}) {
			t.Fatalf("ack=%v deliveries=%v", err, p.deliveries(1))
		}
		p.wireLock.Lock()
		defer p.wireLock.Unlock()
		first, rekey := proofs[firstEpochId], proofs[rekeyEpochId]
		if first == nil || rekey == nil || bytes.Equal(first, rekey) {
			t.Fatalf("post-quantum proofs: first epoch %t, rekey %t", first != nil, rekey != nil)
		}
		AssertEqual(t, uint64(2), p.clients[0].EncryptionSessionManager().PeerIdentityModeStats().HybridCount)
	})
}

// The deployed pairing: a post-quantum client (Required) and a provider that
// seals Opportunistic. The provider never asks and never checks a post-quantum
// proof, but answers the client's request with its own, and the client seals
// hybrid. The provider seals classically, as before.
func TestRequiredClientSealsHybridWithAnOpportunisticProvider(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		ids := [2]Id{NewId(), NewId()}
		listings := tlsWirePostQuantumListings(t, ids)
		p := newTlsWirePair(t, ids, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
			listings(side, settings)
			if side == 1 {
				settings.EncryptionSettings.Mode = EncryptionModeOpportunistic
			}
		})
		defer p.close()
		var providerAsked bool
		var providerProofs int
		p.setWirePolicy(func(side int, wire []byte) bool {
			if side != 1 {
				return true
			}
			for _, ec := range tlsWireControls(wire) {
				providerAsked = providerAsked || ec.PostQuantumIdentityRequested
				if ec.ControlType == protocol.EncryptedControlType_EncryptedControlIdentityProof && ec.PostQuantumIdentityProof != nil {
					providerProofs += 1
				}
			}
			return true
		})
		receipt := p.send("to the provider")
		if err := p.waitResult("application receipt", receipt); err != nil || !slices.Equal(p.deliveries(1), []string{"to the provider"}) {
			t.Fatalf("ack=%v deliveries=%v", err, p.deliveries(1))
		}
		p.await("both sides sealed", func() bool {
			client, _ := tlsWireVerifiedIdentity(p, 0, sequenceTlsRoleClient)
			provider, _ := tlsWireVerifiedIdentity(p, 1, sequenceTlsRoleServer)
			return client != nil && provider != nil
		})
		client, _ := tlsWireVerifiedIdentity(p, 0, sequenceTlsRoleClient)
		provider, _ := tlsWireVerifiedIdentity(p, 1, sequenceTlsRoleServer)
		AssertEqual(t, client.IdentityMode, PeerIdentityModeHybrid)
		AssertEqual(t, provider.IdentityMode, PeerIdentityModeClassical)
		p.wireLock.Lock()
		defer p.wireLock.Unlock()
		if providerAsked || providerProofs == 0 {
			t.Fatalf("the provider asked=%t, sent %d post-quantum proofs", providerAsked, providerProofs)
		}
	})
}

// A client writes to a peer that has yet to publish its key, so the listing it
// reads as it begins its handshake names none. The peer publishes, and its own
// session with the client is verified first. The client's session goes on as
// the peer's proof arrives, and does not wait for another attempt.
func TestRequiredSessionBegunBeforeThePeerPublishedItsKey(t *testing.T) {
	ownedTestWireSynctest(t, func(t *testing.T) {
		ids := [2]Id{NewId(), NewId()}
		var published atomic.Bool
		listings := tlsWirePostQuantumListings(t, ids)
		p := newKeptBacklogWirePair(t, ids, [2]OutOfBandControl{}, func(side int, settings *ClientSettings) {
			listings(side, settings)
			if side != 0 {
				return
			}
			newFetcher := settings.EncryptionSettings.NewPeerClientKeyListingFetcher
			settings.EncryptionSettings.NewPeerClientKeyListingFetcher = func(peer Id) func(context.Context) (*PeerClientKeyListing, error) {
				fetcher := newFetcher(peer)
				return func(ctx context.Context) (*PeerClientKeyListing, error) {
					if !published.Load() {
						return &PeerClientKeyListing{}, nil
					}
					return fetcher(ctx)
				}
			}
		})
		defer p.close()
		// The client's handshake waits, as it does for its first contract with the
		// peer. The peer's proof in it waits until the client's own has gone, for
		// the client looks for one that came before that once more by itself.
		helloWaits, helloWaited, proofWaits, proofWaited := true, false, true, false
		p.setWirePolicy(func(side int, wire []byte) bool {
			for _, ec := range tlsWireControls(wire) {
				if helloWaits && side == 0 && ec.SessionRole == protocol.SequenceRole_SequenceRoleClient {
					helloWaited = true
					return false
				}
				if proofWaits && side == 1 && ec.SessionRole == protocol.SequenceRole_SequenceRoleServer &&
					ec.ControlType == protocol.EncryptedControlType_EncryptedControlIdentityProof {
					proofWaited = true
					return false
				}
			}
			return true
		})
		release := func(waits *bool) {
			p.wireLock.Lock()
			defer p.wireLock.Unlock()
			*waits = false
		}
		p.send("from the client")
		p.await("the client's handshake", func() bool { return helloWaited })

		published.Store(true)
		p.sendFrom(1, "from the peer")
		p.await("the peer's own session", func() bool {
			peer, _ := tlsWireVerifiedIdentity(p, 0, sequenceTlsRoleServer)
			return peer != nil && slices.Equal(p.deliveries(0), []string{"from the peer"})
		})
		if peer, _ := tlsWireVerifiedIdentity(p, 0, sequenceTlsRoleClient); peer != nil {
			t.Fatal("the client's session was verified before its handshake went")
		}

		release(&helloWaits)
		p.await("the peer's proof in the client's handshake", func() bool { return proofWaited })
		release(&proofWaits)
		p.await("the client's message", func() bool { return slices.Equal(p.deliveries(1), []string{"from the client"}) })
		peer, _ := tlsWireVerifiedIdentity(p, 0, sequenceTlsRoleClient)
		if peer == nil || peer.IdentityMode != PeerIdentityModeHybrid {
			t.Fatalf("the client's session reads its peer as %+v", peer)
		}
	})
}
