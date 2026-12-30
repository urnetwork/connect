package connect

// The stream forwarding enrollment, its application trailer and its readiness
// control (transfer_stream_forwarding_enrollment.go,
// transfer_stream_forwarding_application.go,
// transport_p2p_forward_readiness.go) against a peer composed here from
// golang.org/x/crypto (curve25519, hkdf) and crypto/sha256, crypto/hmac,
// crypto/cipher. That peer answers this package's offers and makes offers it
// answers, and both must hold the same keys.

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"slices"
	"testing"
	"time"

	"golang.org/x/crypto/curve25519"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

func newVettedForwardingGrant(parityRand *vettedParityRand) streamForwardingGrant {
	return streamForwardingGrant{
		path: TransferPath{
			SourceId:      parityRand.id(),
			DestinationId: parityRand.id(),
			StreamId:      parityRand.id(),
		},
		contractId:               parityRand.id(),
		sequenceId:               parityRand.id(),
		introductionId:           parityRand.id(),
		contractDigest:           parityRand.array32(),
		expirationTimeUnixMillis: time.Now().Add(time.Hour).UnixMilli(),
		reciprocal:               parityRand.IntN(2) == 0,
	}
}

// The transcript of a grant and the two public keys. A reciprocal grant has its
// version byte after the label.
func vettedForwardingTranscript(grant streamForwardingGrant, originPublicKey []byte, destinationPublicKey []byte) [32]byte {
	version := []byte{}
	if grant.reciprocal {
		version = []byte{2}
	}
	return sha256.Sum256(slices.Concat(
		[]byte("urnetwork-stream-forwarding-enrollment-v1"),
		version,
		grant.path.SourceId[:],
		grant.path.DestinationId[:],
		grant.path.StreamId[:],
		grant.contractId[:],
		grant.sequenceId[:],
		grant.introductionId[:],
		grant.contractDigest[:],
		originPublicKey,
		destinationPublicKey,
	))
}

func vettedForwardingKeys(t testing.TB, grant streamForwardingGrant, sharedSecret []byte, originPublicKey []byte, destinationPublicKey []byte) streamForwardingKeys {
	t.Helper()
	transcript := vettedForwardingTranscript(grant, originPublicKey, destinationPublicKey)
	material := vettedHkdfSha256(t, sharedSecret, transcript[:], "urnetwork-stream-forwarding-keys-v1", 128)
	return streamForwardingKeys{
		transcript:         transcript,
		forwardReadiness:   [32]byte(material[0:32]),
		reverseReadiness:   [32]byte(material[32:64]),
		forwardApplication: [32]byte(material[64:96]),
		reverseApplication: [32]byte(material[96:128]),
	}
}

func TestStreamForwardingKeysMatchVettedX25519AndHkdf(t *testing.T) {
	parityRand := newVettedParityRand(t)
	lowOrderKeys := vettedX25519LowOrderKeys(t)
	derive := func(grant streamForwardingGrant, privateKeyBytes []byte, remotePublicKey []byte, originPublicKey []byte, destinationPublicKey []byte) (streamForwardingKeys, bool) {
		t.Helper()
		privateKey, err := ecdh.X25519().NewPrivateKey(privateKeyBytes)
		if err != nil {
			t.Fatal(err)
		}
		return grant.derive(privateKey, remotePublicKey, originPublicKey, destinationPublicKey)
	}
	publicKeyOf := func(privateKeyBytes []byte) []byte {
		t.Helper()
		publicKey, err := curve25519.X25519(privateKeyBytes, curve25519.Basepoint)
		if err != nil {
			t.Fatal(err)
		}
		return publicKey
	}
	for range 300 {
		grant := newVettedForwardingGrant(parityRand)
		originPrivateKey, destinationPrivateKey := parityRand.bytes(32), parityRand.bytes(32)
		originPublicKey, destinationPublicKey := publicKeyOf(originPrivateKey), publicKeyOf(destinationPrivateKey)
		sharedSecret, err := curve25519.X25519(originPrivateKey, destinationPublicKey)
		if err != nil {
			t.Fatal(err)
		}
		want := vettedForwardingKeys(t, grant, sharedSecret, originPublicKey, destinationPublicKey)
		originKeys, originOk := derive(grant, originPrivateKey, destinationPublicKey, originPublicKey, destinationPublicKey)
		destinationKeys, destinationOk := derive(grant, destinationPrivateKey, originPublicKey, originPublicKey, destinationPublicKey)
		if !originOk || !destinationOk || originKeys != want || destinationKeys != want {
			t.Fatalf("grant %+v: origin keys %x (%t), destination keys %x (%t), want %x", grant, originKeys, originOk, destinationKeys, destinationOk, want)
		}
		commitment := vettedForwardingTranscript(grant, originPublicKey, nil)
		if got := grant.offerCommitment(originPublicKey); !bytes.Equal(got[:], commitment[:16]) {
			t.Fatalf("grant %+v: commitment %x, want %x", grant, got, commitment[:16])
		}

		// a public key with a zero shared secret, or of another length, makes
		// no keys
		lowOrderKey := lowOrderKeys[parityRand.IntN(len(lowOrderKeys))]
		if _, ok := derive(grant, originPrivateKey, lowOrderKey, originPublicKey, lowOrderKey); ok {
			t.Fatalf("low order key %x makes keys", lowOrderKey)
		}
		shortKey := parityRand.bytes([]int{0, 31, 33, 64}[parityRand.IntN(4)])
		if _, ok := derive(grant, originPrivateKey, shortKey, originPublicKey, shortKey); ok {
			t.Fatalf("a %d-byte public key makes keys", len(shortKey))
		}
	}
	for _, lowOrderKey := range lowOrderKeys {
		if _, err := curve25519.X25519(parityRand.bytes(32), lowOrderKey); err == nil {
			t.Fatalf("the reference accepts low order key %x", lowOrderKey)
		}
	}

	// the key exchange of RFC 7748 6.1, from Go's crypto/ecdh test
	grant := newVettedForwardingGrant(parityRand)
	alicePublicKey := vettedHex(t, "8520f0098930a754748b7ddcb43ef75a0dbf3a0d26381af4eba4a98eaa9b4e6a")
	bobPublicKey := vettedHex(t, "de9edb7d7b7dc1b4d35b61c2ece435373f8343c85b78674dadfc7e146f882b4f")
	want := vettedForwardingKeys(t, grant, vettedHex(t, "4a5d9d5ba4ce2de1728e3bf480350f25e07e21c947d19e3376f09b3c1e161742"), alicePublicKey, bobPublicKey)
	if keys, ok := derive(grant, vettedHex(t, "77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a"), bobPublicKey, alicePublicKey, bobPublicKey); !ok || keys != want {
		t.Fatalf("the key exchange of RFC 7748 6.1: keys %x (%t), want %x", keys, ok, want)
	}
}

// A contract as a verified sequence holds it, with what an enrollment reads.
func newVettedForwardingContract(parityRand *vettedParityRand, now time.Time) *sequenceContract {
	expirationTimeUnixMilli := now.Add(time.Minute).UnixMilli()
	return &sequenceContract{
		contract: &protocol.Contract{
			StoredContractBytes: parityRand.bytes(1 + parityRand.IntN(300)),
			StoredContractHmac:  parityRand.bytes(32),
		},
		contractId:              parityRand.id(),
		verifiedReceiveProofSet: true,
		expirationTimeUnixMilli: &expirationTimeUnixMilli,
		path: TransferPath{
			SourceId:      parityRand.id(),
			DestinationId: parityRand.id(),
			StreamId:      parityRand.id(),
		},
	}
}

// Each end of an enrollment agrees with the reference peer at the other end.
func TestStreamForwardingEnrollmentMatchesVettedPeer(t *testing.T) {
	parityRand := newVettedParityRand(t)
	now := time.Now()
	for i := range 100 {
		contract := newVettedForwardingContract(parityRand, now)
		sequenceId, introductionId := parityRand.id(), parityRand.id()
		reciprocal := i%2 == 1
		version := byte(1)
		if reciprocal {
			version = 2
		}
		// what both ends know of the contract, read here
		grant := streamForwardingGrant{
			path:                     contract.path,
			contractId:               contract.contractId,
			sequenceId:               sequenceId,
			introductionId:           introductionId,
			contractDigest:           sha256.Sum256(contract.contract.StoredContractBytes),
			expirationTimeUnixMillis: *contract.expirationTimeUnixMilli,
			reciprocal:               reciprocal,
		}
		peerPrivateKey := parityRand.bytes(32)
		peerPublicKey, err := curve25519.X25519(peerPrivateKey, curve25519.Basepoint)
		if err != nil {
			t.Fatal(err)
		}

		// this package offers, the reference answers
		offer := newStreamForwardingOffer(contract, sequenceId, introductionId, now, reciprocal)
		if offer == nil || len(offer.wire) != 33 || offer.wire[0] != version {
			t.Fatal("no offer of the version asked for")
		}
		originPublicKey := slices.Clone(offer.wire[1:])
		sharedSecret, err := curve25519.X25519(peerPrivateKey, originPublicKey)
		if err != nil {
			t.Fatal(err)
		}
		want := vettedForwardingKeys(t, grant, sharedSecret, originPublicKey, peerPublicKey)
		commitment := vettedForwardingTranscript(grant, originPublicKey, nil)
		answer := slices.Concat([]byte{version}, commitment[:16], peerPublicKey)
		originOwner := newPlatformReceiveOwner(contract.path.SourceId, t.Context().Done(), nil, true)
		acceptAnswer := func(answer []byte) (keys streamForwardingKeys, ok bool) {
			ok = offer.acceptAnswer(contract.path.Reverse().LocalMask(), sequenceId, now, originOwner.provenance(platformReceiveH1), answer, func(published streamForwardingKeys) bool {
				keys = published
				return true
			})
			return
		}
		if keys, ok := acceptAnswer(answer); !ok || keys != want {
			t.Fatalf("the reference's answer gives keys %x (%t), want %x", keys, ok, want)
		}
		// the version and the commitment are checked, and every bit of the
		// public key but the one x25519 ignores changes the transcript
		changedAnswer := parityRand.flipBit(answer)
		if keys, ok := acceptAnswer(changedAnswer); ok && (keys == want || !bytes.Equal(changedAnswer[:17], answer[:17])) {
			t.Fatalf("a changed answer %x gives keys %x", changedAnswer, keys)
		}
		if _, ok := acceptAnswer(answer[:parityRand.IntN(len(answer))]); ok {
			t.Fatal("a truncated answer gives keys")
		}

		// the reference offers, this package answers
		destinationOwner := newPlatformReceiveOwner(contract.path.DestinationId, t.Context().Done(), nil, true)
		var published streamForwardingAnswer
		ok := acceptStreamForwardingOffer(contract, contract.path.LocalMask(), sequenceId, introductionId, now, destinationOwner.provenance(platformReceiveH1),
			append([]byte{version}, peerPublicKey...), func(answer streamForwardingAnswer) bool {
				published = answer
				return true
			})
		if !ok {
			t.Fatal("the reference's offer is refused")
		}
		commitment = vettedForwardingTranscript(grant, peerPublicKey, nil)
		destinationPublicKey := published.wire[17:]
		if len(published.wire) != 49 || published.wire[0] != version || !bytes.Equal(published.wire[1:17], commitment[:16]) {
			t.Fatalf("answer %x, want version %d and commitment %x", published.wire, version, commitment[:16])
		}
		sharedSecret, err = curve25519.X25519(peerPrivateKey, destinationPublicKey)
		if err != nil {
			t.Fatal(err)
		}
		if want := vettedForwardingKeys(t, grant, sharedSecret, peerPublicKey, destinationPublicKey); published.keys != want {
			t.Fatalf("the answer holds keys %x, want %x", published.keys, want)
		}
	}
}

// The application trailer: a prefix, the frame class, the counter and the frame
// length, then the AES-256-GCM tag of an empty plaintext with all before it as
// additional data.
func vettedForwardingSeal(t testing.TB, key [32]byte, class byte, counter uint64, frame []byte) []byte {
	t.Helper()
	wire := slices.Concat(frame, []byte{0, 'u', 'r', 'a', 'p', 'p', 1, class})
	wire = binary.BigEndian.AppendUint64(wire, counter)
	wire = binary.BigEndian.AppendUint32(wire, uint32(len(frame)))
	nonce := binary.BigEndian.AppendUint64(make([]byte, 4), counter)
	return append(wire, vettedAes256Gcm(t, key[:]).Seal(nil, nonce, nil, wire)...)
}

func TestStreamForwardingApplicationMatchesVettedGcm(t *testing.T) {
	parityRand := newVettedParityRand(t)
	const wireLimit = 64 * 1024
	// the classes on the wire
	const packClass, ackClass = 1, 2
	for range 12 {
		grant := newVettedForwardingGrant(parityRand)
		grant.reciprocal = false
		keys := streamForwardingKeys{
			transcript:         parityRand.array32(),
			forwardReadiness:   parityRand.array32(),
			reverseReadiness:   parityRand.array32(),
			forwardApplication: parityRand.array32(),
			reverseApplication: parityRand.array32(),
		}
		ctx, cancel := context.WithCancel(t.Context())
		origin, originOk := newStreamForwardingAssociation(ctx, grant, keys, false, newP2pStreamReadiness(ctx))
		destination, destinationOk := newStreamForwardingAssociation(ctx, grant, keys, true, newP2pStreamReadiness(ctx))
		if !originOk || !destinationOk {
			t.Fatal("a grant makes no association")
		}
		sourcePath := TransferPath{SourceId: grant.path.SourceId, DestinationId: grant.path.DestinationId}
		newFrame := func(class byte) []byte {
			message := &protocol.TransferFrame{}
			if class == packClass {
				message.TransferPath = sourcePath.ToProtobuf()
				message.Pack = &protocol.Pack{
					MessageId:  parityRand.bytes(16),
					SequenceId: grant.sequenceId[:],
					Frames: []*protocol.Frame{{
						MessageType:  protocol.MessageType_IpIpPacketToProvider,
						MessageBytes: parityRand.bytes(parityRand.IntN(1500)),
						Raw:          true,
					}},
				}
			} else {
				message.TransferPath = sourcePath.Reverse().ToProtobuf()
				message.Ack = &protocol.Ack{
					MessageId:  parityRand.bytes(16),
					SequenceId: grant.sequenceId[:],
				}
			}
			frame, err := proto.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			return frame
		}
		for _, direction := range []struct {
			class    byte
			key      [32]byte
			sender   *streamForwardingAssociation
			receiver *streamForwardingAssociation
		}{
			{class: packClass, key: keys.forwardApplication, sender: origin, receiver: destination},
			{class: ackClass, key: keys.reverseApplication, sender: destination, receiver: origin},
		} {
			for _, sendCounter := range []uint64{0, 1, math.MaxUint32, parityRand.Uint64N(1 << 62), math.MaxUint64 - 1, math.MaxUint64} {
				direction.sender.send.sendCounter = sendCounter
				frame := newFrame(direction.class)
				wire, ok := direction.sender.seal(frame, wireLimit)
				if ok != (sendCounter != math.MaxUint64) {
					t.Fatalf("after counter %d: sealed %t", sendCounter, ok)
				}
				if !ok {
					continue
				}
				if want := vettedForwardingSeal(t, direction.key, direction.class, sendCounter+1, frame); !bytes.Equal(wire, want) {
					t.Fatalf("key %x counter %d: sealed %x, want %x", direction.key, sendCounter+1, wire, want)
				}
				MessagePoolReturn(wire)
			}

			// the reference's frames, out of order, repeated and changed
			model := &vettedReplayModel{accepted: map[uint64]bool{}}
			highCounter := uint64(1)
			acceptCount, refuseCount := 0, 0
			for range 400 {
				highCounter += parityRand.Uint64N(4)
				counter := highCounter - min(parityRand.Uint64N([]uint64{1, 8, 1100}[parityRand.IntN(3)]), highCounter)
				frame := newFrame(direction.class)
				wire := vettedForwardingSeal(t, direction.key, direction.class, counter, frame)
				want := model.canAccept(counter)
				switch parityRand.IntN(10) {
				case 0:
					wire = parityRand.flipBit(wire)
					want = false
				case 1:
					wire = wire[:parityRand.IntN(len(wire))]
					want = false
				case 2:
					// the other direction's key
					otherKey := keys.reverseApplication
					if direction.class == ackClass {
						otherKey = keys.forwardApplication
					}
					wire = vettedForwardingSeal(t, otherKey, direction.class, counter, frame)
					want = false
				case 3:
					// an authentic trailer that names another class
					wire = vettedForwardingSeal(t, direction.key, direction.class^3, counter, frame)
					want = false
				case 4:
					binary.BigEndian.PutUint64(wire[len(frame)+8:], math.MaxUint64)
					want = false
				}
				before := direction.receiver.receive.replayWindow
				opened, class, ok := direction.receiver.open(wire, wireLimit)
				if ok != want || ok && (!bytes.Equal(opened, frame) || class != direction.class) {
					t.Fatalf("key %x wire %x: opened %t (class %d) to %x, want %t", direction.key, wire, ok, class, opened, want)
				}
				if ok {
					acceptCount += 1
					model.accept(counter)
				} else {
					refuseCount += 1
					if direction.receiver.receive.replayWindow != before {
						t.Fatal("a refused frame moved the replay window")
					}
				}
			}
			if acceptCount < 50 || refuseCount < 50 {
				t.Fatalf("%d accepted and %d refused do not exercise both", acceptCount, refuseCount)
			}
		}
		cancel()
	}
}

// The readiness control: a fixed header, then hmac-sha256 over a label, the
// enrollment transcript and the header.
func TestP2pForwardReadinessMatchesVettedHmac(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for range 500 {
		keys := &p2pStreamReadinessKeys{
			transcript: parityRand.array32(),
			sendKey:    parityRand.array32(),
			receiveKey: parityRand.array32(),
		}
		messageType := byte(1 + parityRand.IntN(2))
		streamId, nonce := parityRand.id(), parityRand.id()
		seal := func(key [32]byte, transcript [32]byte) []byte {
			header := slices.Concat([]byte{0, 'u', 'r', 's', 't', 'r', 2, messageType}, streamId[:], nonce[:])
			mac := hmac.New(sha256.New, key[:])
			mac.Write([]byte("urnetwork-forward-readiness-v2"))
			mac.Write(transcript[:])
			mac.Write(header)
			return mac.Sum(header)
		}
		message := encodeP2pReadinessProbe(keys, messageType, streamId, nonce)
		if want := seal(keys.sendKey, keys.transcript); !bytes.Equal(message, want) {
			t.Fatalf("keys %+v: control %x, want %x", *keys, message, want)
		}
		if keys.verifies(message) {
			t.Fatal("a control verifies at its own sender")
		}
		MessagePoolReturn(message)

		peerMessage := seal(keys.receiveKey, keys.transcript)
		if !keys.verifies(peerMessage) {
			t.Fatalf("keys %+v: the reference's control %x is refused", *keys, peerMessage)
		}
		if recognized, decodedType, decodedStreamId, decodedNonce := decodeP2pStreamProbe(peerMessage); !recognized || decodedType != messageType || decodedStreamId != streamId || decodedNonce != nonce {
			t.Fatalf("the reference's control decodes to %t %d %s %s", recognized, decodedType, decodedStreamId, decodedNonce)
		}
		for description, changed := range map[string][]byte{
			"a changed bit":      parityRand.flipBit(peerMessage),
			"another transcript": seal(keys.receiveKey, parityRand.array32()),
			"a truncated tag":    peerMessage[:len(peerMessage)-1-parityRand.IntN(32)],
			"a longer tag":       append(slices.Clone(peerMessage), 0),
			"nothing":            nil,
		} {
			if keys.verifies(changed) {
				t.Fatalf("%s verifies", description)
			}
		}
	}
}
