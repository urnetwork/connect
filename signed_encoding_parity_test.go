package connect

// The encodings this package signs, hashes or authenticates (verify_wire.go,
// extender_record.go, net_extender_seed.go, lag_ticket.go, ip_blocker_update.go,
// log_id_scrub.go, net_extender.go, net_extender_directory_partition.go) against the same bytes built here from
// their documented layouts and signed or hashed with crypto/ed25519,
// crypto/sha256 and crypto/hmac. Ed25519 signatures are deterministic, so each
// must be equal, and a signature made here must verify there.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

func (self *vettedParityRand) ed25519Key() (ed25519.PrivateKey, ed25519.PublicKey) {
	privateKey := ed25519.NewKeyFromSeed(self.bytes(32))
	return privateKey, privateKey.Public().(ed25519.PublicKey)
}

// Calls verify with the signature and with each change of it, the message and
// the key, and fails where crypto/ed25519 over the same bytes decides
// otherwise.
func assertVettedEd25519Verdicts(
	t testing.TB,
	parityRand *vettedParityRand,
	publicKey ed25519.PublicKey,
	message []byte,
	signature []byte,
	verify func(publicKey ed25519.PublicKey, message []byte, signature []byte) bool,
) {
	t.Helper()
	_, otherPublicKey := parityRand.ed25519Key()
	for changeIndex, c := range []struct {
		publicKey ed25519.PublicKey
		message   []byte
		signature []byte
	}{
		{publicKey: publicKey, message: message, signature: signature},
		{publicKey: publicKey, message: parityRand.flipBit(message), signature: signature},
		{publicKey: publicKey, message: message[:len(message)-1], signature: signature},
		{publicKey: publicKey, message: append(slices.Clone(message), 0), signature: signature},
		{publicKey: publicKey, message: message, signature: parityRand.flipBit(signature)},
		{publicKey: publicKey, message: message, signature: make([]byte, 64)},
		{publicKey: otherPublicKey, message: message, signature: signature},
	} {
		want := ed25519.Verify(c.publicKey, c.message, c.signature)
		if want != (changeIndex == 0) {
			t.Fatalf("crypto/ed25519 verifies change %d: %t", changeIndex, want)
		}
		if got := verify(c.publicKey, c.message, c.signature); got != want {
			t.Fatalf("change %d of key %x message %x signature %x: verifies %t, crypto/ed25519 says %t", changeIndex, c.publicKey, c.message, c.signature, got, want)
		}
	}
	for _, byteCount := range []int{0, 63, 65} {
		if verify(publicKey, message, make([]byte, byteCount)) {
			t.Fatalf("a %d-byte signature verifies", byteCount)
		}
	}
}

func TestVerifyMessagesMatchVettedEncodings(t *testing.T) {
	parityRand := newVettedParityRand(t)
	trailByteCounts := []int{1, 2, 8, 16, 254, 255}
	for i := range 60 {
		privateKey, publicKey := parityRand.ed25519Key()
		nonce, trailId := parityRand.bytes(32), parityRand.id()
		serverKeyId, m := byte(parityRand.Uint32()), byte(parityRand.Uint32())
		trailCount := 1 + parityRand.IntN(16)
		if i < len(trailByteCounts) {
			trailCount = trailByteCounts[i]
		}
		trailClientIds := []Id{}
		trailBytes := []byte{}
		hops := []VerifyProofHop{}
		hopBytes := []byte{}
		for range trailCount {
			hop := VerifyProofHop{
				ClientId:     parityRand.id(),
				TimeMs:       parityRand.Uint64(),
				EgressIpHash: parityRand.array32(),
			}
			trailClientIds = append(trailClientIds, hop.ClientId)
			trailBytes = append(trailBytes, hop.ClientId[:]...)
			hops = append(hops, hop)
			hopBytes = slices.Concat(hopBytes, hop.ClientId[:], binary.BigEndian.AppendUint64(nil, hop.TimeMs), hop.EgressIpHash[:])
		}
		// the layouts of verify_wire.go's comments
		context := []byte("urnetwork/verify/v1")
		for _, c := range []struct {
			name  string
			build func() ([]byte, error)
			want  []byte
		}{
			{
				name: "seed",
				build: func() ([]byte, error) {
					return BuildVerifySeedMessage(publicKey, nonce, m)
				},
				want: slices.Concat(context, []byte{1}, publicKey, nonce, []byte{m}),
			},
			{
				name: "extend",
				build: func() ([]byte, error) {
					return BuildVerifyExtendMessage(trailId, nonce, publicKey, m, trailClientIds)
				},
				want: slices.Concat(context, []byte{2}, trailId[:], nonce, publicKey, []byte{m, byte(trailCount)}, trailBytes),
			},
			{
				name: "assign",
				build: func() ([]byte, error) {
					return BuildVerifyAssignMessage(serverKeyId, trailId, nonce, publicKey, m, trailClientIds)
				},
				want: slices.Concat(context, []byte{3, serverKeyId}, trailId[:], nonce, publicKey, []byte{m, byte(trailCount)}, trailBytes),
			},
			{
				name: "final",
				build: func() ([]byte, error) {
					return BuildVerifyFinalMessage(serverKeyId, trailId, nonce, publicKey, byte(trailCount), hops)
				},
				want: slices.Concat(context, []byte{4, serverKeyId}, trailId[:], nonce, publicKey, []byte{byte(trailCount)}, hopBytes),
			},
		} {
			message, err := c.build()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(message, c.want) {
				t.Fatalf("%s message %x, want %x", c.name, message, c.want)
			}
			signature := SignVerifyMessage(privateKey, message)
			if want := ed25519.Sign(privateKey, c.want); !bytes.Equal(signature, want) {
				t.Fatalf("%s signature %x, want %x", c.name, signature, want)
			}
			assertVettedEd25519Verdicts(t, parityRand, publicKey, message, signature, func(publicKey ed25519.PublicKey, message []byte, signature []byte) bool {
				return VerifyVerifyMessageSignature(publicKey, message, signature)
			})
			if digest := VerifyFinalDigest(message); digest != sha256.Sum256(c.want) {
				t.Fatalf("%s digest %x", c.name, digest)
			}
		}
	}
	for _, build := range []func() ([]byte, error){
		func() ([]byte, error) { return BuildVerifySeedMessage(make([]byte, 31), make([]byte, 32), 8) },
		func() ([]byte, error) { return BuildVerifySeedMessage(make([]byte, 32), make([]byte, 33), 8) },
		func() ([]byte, error) {
			return BuildVerifyExtendMessage(Id{}, make([]byte, 32), make([]byte, 32), 8, nil)
		},
		func() ([]byte, error) {
			return BuildVerifyExtendMessage(Id{}, make([]byte, 32), make([]byte, 32), 8, make([]Id, 256))
		},
		func() ([]byte, error) {
			return BuildVerifyAssignMessage(1, Id{}, make([]byte, 32), make([]byte, 32), 8, make([]Id, 256))
		},
		func() ([]byte, error) {
			return BuildVerifyFinalMessage(1, Id{}, make([]byte, 32), make([]byte, 32), 8, make([]VerifyProofHop, 7))
		},
		func() ([]byte, error) {
			return BuildVerifyFinalMessage(1, Id{}, make([]byte, 32), make([]byte, 32), 0, nil)
		},
	} {
		if message, err := build(); err == nil {
			t.Fatalf("parts of the wrong width encode to %x", message)
		}
	}

	// the first three tests of RFC 8032 7.1, values as remembered, checked
	// against crypto/ed25519
	for _, vector := range []struct {
		seed      string
		publicKey string
		message   string
		signature string
	}{
		{
			seed:      "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60",
			publicKey: "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a",
			signature: "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b",
		},
		{
			seed:      "4ccd089b28ff96da9db6c346ec114e0f5b8a319f35aba624da8cf6ed4fb8a6fb",
			publicKey: "3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c",
			message:   "72",
			signature: "92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00",
		},
		{
			seed:      "c5aa8df43f9f837bedb7442f31dcb7b166d38535076f094b85ce3a2e0b4458f7",
			publicKey: "fc51cd8e6218a1a38da47ed00230f0580816ed13ba3303ac5deb911548908025",
			message:   "af82",
			signature: "6291d657deec24024827e69c3abe01a30ce548a284743a445e3680d7db5ac3ac18ff9b538d16f290ae67f760984dc6594a7c15e9716ed28dc027beceea1ec40a",
		},
	} {
		publicKey, message, want := vettedHex(t, vector.publicKey), vettedHex(t, vector.message), vettedHex(t, vector.signature)
		if !bytes.Equal(ed25519.Sign(ed25519.NewKeyFromSeed(vettedHex(t, vector.seed)), message), want) || !ed25519.Verify(publicKey, message, want) {
			t.Fatalf("crypto/ed25519 does not make the signature over %q", vector.message)
		}
		signature := SignVerifyMessage(ed25519.NewKeyFromSeed(vettedHex(t, vector.seed)), message)
		if !bytes.Equal(signature, want) || !VerifyVerifyMessageSignature(publicKey, message, want) {
			t.Fatalf("the signature of RFC 8032 over %q is %x, want %x", vector.message, signature, want)
		}
	}
}

func TestExtenderSignaturesMatchVettedEncodings(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for range 50 {
		seed := parityRand.bytes(32)
		wantPrivateKey := ed25519.NewKeyFromSeed(seed)
		privateKey, err := ExtenderPrivateKeyFromSeed(seed)
		if err != nil {
			t.Fatal(err)
		}
		publicKey, err := ExtenderPublicKeyFromSeed(seed)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(privateKey, wantPrivateKey) || !bytes.Equal(publicKey, wantPrivateKey[32:]) {
			t.Fatalf("seed %x: key %x, want %x", seed, privateKey, wantPrivateKey)
		}
		keyHash := sha256.Sum256(publicKey)
		keyId := keyHash[:8]
		if got := ExtenderKeyId(publicKey); !bytes.Equal(got, keyId) {
			t.Fatalf("key %x: id %x, want %x", publicKey, got, keyId)
		}
		_, otherPublicKey := parityRand.ed25519Key()

		// each body is signed as serialized, under its own domain
		extenderPrivateKey, extenderPublicKey := parityRand.ed25519Key()
		now := time.UnixMilli(1_790_000_000_000)
		recordBody := &protocol.ExtenderRecordBody{
			PublicKey:        extenderPublicKey,
			TcpPort:          443,
			UdpPort:          parityRand.Uint32N(65536),
			DnsTld:           "tld.parity.example",
			IssueTimeMs:      parityRand.Uint64(),
			ExpireTimeMs:     parityRand.Uint64(),
			NetworkHost:      "space.parity.example",
			RealityPublicKey: parityRand.bytes(32),
		}
		record, err := SignExtenderRecord(privateKey, recordBody)
		if err != nil {
			t.Fatal(err)
		}
		revocationBody := &protocol.ExtenderRevocationBody{
			PublicKey:   extenderPublicKey,
			IssueTimeMs: parityRand.Uint64(),
			NetworkHost: "space.parity.example",
		}
		revocation, err := SignExtenderRevocation(privateKey, revocationBody)
		if err != nil {
			t.Fatal(err)
		}
		ticketBody := &protocol.LagTicketBody{
			TicketId:          parityRand.bytes(16),
			ClientId:          parityRand.bytes(16),
			ExtenderPublicKey: extenderPublicKey,
			NetworkHost:       "space.parity.example",
			ExpireTimeMs:      uint64(now.UnixMilli()) + 1,
			MaxDownloadBytes:  parityRand.Uint64(),
		}
		ticket, err := SignLagTicket(ticketBody, privateKey)
		if err != nil {
			t.Fatal(err)
		}
		reportBody := &protocol.LagReportBody{
			TicketId:          ticketBody.TicketId,
			ExtenderPublicKey: extenderPublicKey,
			PingMicros:        []uint32{parityRand.Uint32(), 0, parityRand.Uint32()},
		}
		report, err := SignLagReport(reportBody, extenderPrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		challenge := parityRand.bytes(32)

		rootKeys := func(publicKey ed25519.PublicKey) *ExtenderRootKeySet {
			return NewExtenderRootKeySet(publicKey)
		}
		for _, c := range []struct {
			domain    string
			publicKey ed25519.PublicKey
			signer    ed25519.PrivateKey
			body      []byte
			signature []byte
			keyId     []byte
			// the message the body must decode to; nil for a challenge
			message proto.Message
			decoded proto.Message
			verify  func(publicKey ed25519.PublicKey, body []byte, signature []byte) bool
		}{
			{
				domain: "ur-extender-record-v1", publicKey: publicKey, signer: wantPrivateKey,
				body: record.Body, signature: record.RootSignature, keyId: record.RootKeyId,
				message: recordBody, decoded: &protocol.ExtenderRecordBody{},
				verify: func(publicKey ed25519.PublicKey, body []byte, signature []byte) bool {
					_, err := rootKeys(publicKey).Verify(ExtenderRecordSignatureDomain, body, signature, keyId)
					return err == nil
				},
			},
			{
				domain: "ur-extender-revocation-v1", publicKey: publicKey, signer: wantPrivateKey,
				body: revocation.Body, signature: revocation.RootSignature, keyId: revocation.RootKeyId,
				message: revocationBody, decoded: &protocol.ExtenderRevocationBody{},
				verify: func(publicKey ed25519.PublicKey, body []byte, signature []byte) bool {
					// the key id is only a hint
					_, err := rootKeys(publicKey).Verify(ExtenderRevocationSignatureDomain, body, signature, parityRand.bytes(8))
					return err == nil
				},
			},
			{
				domain: "ur-lag-ticket-v1", publicKey: publicKey, signer: wantPrivateKey,
				body: ticket.Body, signature: ticket.RootSignature, keyId: ticket.RootKeyId,
				message: ticketBody, decoded: &protocol.LagTicketBody{},
				verify: func(publicKey ed25519.PublicKey, body []byte, signature []byte) bool {
					_, err := rootKeys(publicKey).Verify(LagTicketSignatureDomain, body, signature, nil)
					return err == nil
				},
			},
			{
				domain: "ur-lag-report-v1", publicKey: extenderPublicKey, signer: extenderPrivateKey,
				body: report.Body, signature: report.Signature,
				message: reportBody, decoded: &protocol.LagReportBody{},
				verify: func(publicKey ed25519.PublicKey, body []byte, signature []byte) bool {
					// a verified body must also name the key
					named := &protocol.LagReportBody{}
					_, err := VerifyLagReport(&protocol.LagReport{Body: body, Signature: signature}, publicKey)
					return err == nil && proto.Unmarshal(body, named) == nil && bytes.Equal(named.ExtenderPublicKey, publicKey)
				},
			},
			{
				domain: "ur-extender-challenge-v1", publicKey: publicKey, signer: wantPrivateKey,
				body: challenge, signature: SignExtenderChallenge(privateKey, challenge),
				verify: VerifyExtenderChallenge,
			},
			{
				// a seed bundle's envelope, its body opaque here
				domain: "ur-extender-seed-v1", publicKey: publicKey, signer: wantPrivateKey,
				body: challenge, signature: ed25519.Sign(wantPrivateKey, slices.Concat([]byte("ur-extender-seed-v1"), challenge)),
				verify: func(publicKey ed25519.PublicKey, body []byte, signature []byte) bool {
					_, err := rootKeys(publicKey).Verify(ExtenderSeedSignatureDomain, body, signature, keyId)
					return err == nil
				},
			},
		} {
			if c.message != nil {
				if err := proto.Unmarshal(c.body, c.decoded); err != nil || !proto.Equal(c.message, c.decoded) {
					t.Fatalf("%s: the signed body %x is not the message (%v)", c.domain, c.body, err)
				}
			}
			if c.keyId != nil && !bytes.Equal(c.keyId, keyId) {
				t.Fatalf("%s: key id %x, want %x", c.domain, c.keyId, keyId)
			}
			message := slices.Concat([]byte(c.domain), c.body)
			if want := ed25519.Sign(c.signer, message); !bytes.Equal(c.signature, want) {
				t.Fatalf("%s: body %x signs to %x, want %x", c.domain, c.body, c.signature, want)
			}
			if !c.verify(c.publicKey, c.body, ed25519.Sign(c.signer, message)) {
				t.Fatalf("%s: the reference's signature is refused", c.domain)
			}
			for description, verified := range map[string]bool{
				"a changed body":         c.verify(c.publicKey, parityRand.flipBit(c.body), c.signature),
				"a truncated body":       c.verify(c.publicKey, c.body[:len(c.body)-1], c.signature),
				"a changed signature":    c.verify(c.publicKey, c.body, parityRand.flipBit(c.signature)),
				"a short signature":      c.verify(c.publicKey, c.body, c.signature[:63]),
				"no signature":           c.verify(c.publicKey, c.body, nil),
				"another key":            c.verify(otherPublicKey, c.body, c.signature),
				"no domain":              c.verify(c.publicKey, c.body, ed25519.Sign(c.signer, c.body)),
				"another kind's message": c.verify(c.publicKey, c.body, ed25519.Sign(c.signer, slices.Concat([]byte("ur-parity-v1"), c.body))),
			} {
				if verified {
					t.Fatalf("%s: %s verifies", c.domain, description)
				}
			}
		}

		// the whole verifiers take what the reference signs
		if _, err := rootKeys(publicKey).VerifyRecord(record); err != nil {
			t.Fatal(err)
		}
		if _, err := rootKeys(publicKey).VerifyRevocation(revocation); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyLagTicket(ticket, []ed25519.PublicKey{otherPublicKey, publicKey}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := VerifyLagTicket(ticket, []ed25519.PublicKey{publicKey}, now.Add(time.Millisecond)); err == nil {
			t.Fatal("an expired ticket verifies")
		}
		ticketBytes, err := proto.Marshal(ticket)
		if err != nil {
			t.Fatal(err)
		}
		if text, err := EncodeLagTicket(ticket); err != nil || text != base64.RawURLEncoding.EncodeToString(ticketBytes) {
			t.Fatalf("ticket text %q, %v", text, err)
		}
	}
}

// A blocker update is its tables behind a fixed header (ip_blocker_update.go),
// then crypto/ed25519's signature of every byte before it.
func TestBlockerUpdateSignatureMatchesVettedEncoding(t *testing.T) {
	parityRand := newVettedParityRand(t)
	const maxByteCount = 64 * 1024
	for range 200 {
		privateKey, publicKey := parityRand.ed25519Key()
		_, otherPublicKey := parityRand.ed25519Key()
		version := 1 + parityRand.Int64N(1<<40)
		pepper, hostTail := parityRand.bytes(32), parityRand.bytes(5)
		// one host in the last bucket, one v4 and one v6 range
		hostBuckets := slices.Concat(make([]byte, 256*4), []byte{0, 0, 0, 1})
		prefix := []byte{192, 0, 2, 0, 192, 0, 2, 255}
		prefix6 := slices.Concat([]byte{0x20, 0x01, 0x0d, 0xb8}, make([]byte, 12), []byte{0x20, 0x01, 0x0d, 0xb8}, bytes.Repeat([]byte{0xff}, 12))
		want := slices.Concat([]byte("URBLKUP1"), binary.BigEndian.AppendUint64(nil, uint64(version)), pepper,
			[]byte{0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1}, hostBuckets, hostTail, prefix, prefix6)
		payload, err := EncodeBlockerUpdatePayload(&BlockerUpdateTables{
			Version:     version,
			Pepper:      string(pepper),
			HostBuckets: string(hostBuckets),
			HostData:    string(hostTail),
			PrefixData:  string(prefix),
			Prefix6Data: string(prefix6),
		})
		if err != nil || !bytes.Equal(payload, want) {
			t.Fatalf("payload %x (%v), want %x", payload, err, want)
		}
		signed, err := SignBlockerUpdate(payload, privateKey)
		want = slices.Concat(want, ed25519.Sign(privateKey, want))
		if err != nil || !bytes.Equal(signed, want) {
			t.Fatalf("signed update %x (%v), want %x", signed, err, want)
		}
		parses := func(data []byte, publicKeys ...ed25519.PublicKey) bool {
			update, err := ParseBlockerUpdate(slices.Clone(data), publicKeys, maxByteCount)
			return err == nil && update.Version() == version
		}
		if !parses(want, otherPublicKey, publicKey) {
			t.Fatal("the reference's signed update is refused")
		}
		if parses(parityRand.flipBit(want), publicKey) || parses(want[:parityRand.IntN(len(want))], publicKey) || parses(append(slices.Clone(want), 0), publicKey) ||
			parses(want, otherPublicKey) || parses(want) || parses(slices.Concat(want[:len(want)-64], make([]byte, 64)), publicKey) {
			t.Fatal("a changed update, or one of another key, is taken")
		}
	}
}

// The private extender's header is authenticated by hmac-sha256 under its
// secret over the timestamp (8 bytes, big-endian) and the nonce.
func TestExtenderHeaderHmacMatchesVettedHmac(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for range 100 {
		secret := hex.EncodeToString(parityRand.bytes(1 + parityRand.IntN(100)))
		headerBytes, err := extenderRequestHeaderBytes(DefaultExtenderFormatSettings(), &ExtenderConfig{Secret: secret}, &ExtenderDial{
			DestinationHost: "destination.parity.example",
			DestinationPort: 443,
		})
		if err != nil {
			t.Fatal(err)
		}
		header := &protocol.ExtenderHeader{}
		if err := proto.Unmarshal(headerBytes, header); err != nil {
			t.Fatal(err)
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(binary.BigEndian.AppendUint64(nil, header.Timestamp))
		mac.Write(header.Nonce)
		if want := mac.Sum(nil); len(header.Nonce) != 16 || !bytes.Equal(header.Signature, want) {
			t.Fatalf("secret %q nonce %x timestamp %d: signature %x, want %x", secret, header.Nonce, header.Timestamp, header.Signature, want)
		}
	}
}

// A record's partition is the first 8 bytes of hmac-sha256 over the length
// prefixed domain, channel, "record" and lower case key, modulo the count.
func TestExtenderPartitionMatchesVettedHmac(t *testing.T) {
	parityRand := newVettedParityRand(t)
	lengthPrefixed := func(parts ...string) []byte {
		b := []byte{}
		for _, part := range parts {
			b = append(binary.BigEndian.AppendUint32(b, uint32(len(part))), part...)
		}
		return b
	}
	for range 2000 {
		secret := parityRand.bytes(parityRand.IntN(100))
		channel := hex.EncodeToString(parityRand.bytes(parityRand.IntN(8)))
		keyHex := hex.EncodeToString(parityRand.bytes(32))
		mac := hmac.New(sha256.New, secret)
		mac.Write(lengthPrefixed("ur-extender-partition-v1", channel, "record", keyHex))
		sum := mac.Sum(nil)
		if got := extenderPartitionSum(secret, channel, []byte("record"), []byte(keyHex)); !bytes.Equal(got, sum) {
			t.Fatalf("secret %x channel %q key %s: sum %x, want %x", secret, channel, keyHex, got, sum)
		}
		for _, partitionCount := range []int{0, 1, 2, 3, 64, 1 + parityRand.IntN(100_000), math.MaxInt} {
			want := 0
			if 1 < partitionCount {
				want = int(binary.BigEndian.Uint64(sum) % uint64(partitionCount))
			}
			if got := ExtenderRecordPartition(secret, channel, strings.ToUpper(keyHex), partitionCount); got != want {
				t.Fatalf("secret %x channel %q key %s: partition %d of %d, want %d", secret, channel, keyHex, got, partitionCount, want)
			}
		}
	}
}

// A log token is "h:" and the first 6 bytes of hmac-sha256, under the period's
// key, over the kind, a zero byte and the value. The period's key is
// hmac-sha256, under the deployment key, over the label, a zero byte, the period
// length in nanoseconds and the period's index from the Unix epoch.
func TestLogIdTokenMatchesVettedHmac(t *testing.T) {
	parityRand := newVettedParityRand(t)
	vettedToken := func(key []byte, rotationPeriod time.Duration, kind string, value []byte, now time.Time) string {
		index := int64(0)
		if 0 < rotationPeriod {
			index = now.UnixNano() / int64(rotationPeriod)
			if now.UnixNano() < index*int64(rotationPeriod) {
				index -= 1
			}
		}
		periodMac := hmac.New(sha256.New, key)
		periodMac.Write([]byte("urnetwork log id hash v1\x00"))
		periodMac.Write(binary.BigEndian.AppendUint64(nil, uint64(rotationPeriod)))
		periodMac.Write(binary.BigEndian.AppendUint64(nil, uint64(index)))
		mac := hmac.New(sha256.New, periodMac.Sum(nil))
		mac.Write([]byte(kind + "\x00"))
		mac.Write(value)
		return "h:" + hex.EncodeToString(mac.Sum(nil)[:6])
	}
	for range 100 {
		key := parityRand.bytes([]int{1, 16, 32, 63, 64, 65, 200}[parityRand.IntN(7)])
		rotationPeriod := []time.Duration{0, -time.Hour, 1, time.Second, 24 * time.Hour, 7 * 24 * time.Hour}[parityRand.IntN(6)]
		hasher := NewLogIdHasher(&LogIdHashSettings{
			Key:            key,
			RotationPeriod: rotationPeriod,
		})
		base := time.Unix(parityRand.Int64N(4_000_000_000)-1_000_000_000, parityRand.Int64N(1e9))
		for range 40 {
			// one hasher over many times, so the remembered period key is
			// replaced and reused
			now := base
			if 0 < rotationPeriod {
				start := hasher.PeriodStart(base)
				edges := []time.Time{base, start, start.Add(-1), start.Add(rotationPeriod - 1), start.Add(rotationPeriod), time.Unix(0, 0), time.Unix(0, -1)}
				now = edges[parityRand.IntN(len(edges))]
			}
			id := parityRand.id()
			if got, want := hasher.HashId(id, now), vettedToken(key, rotationPeriod, "id", id[:], now); got != want {
				t.Fatalf("key %x period %s at %d: id %x hashes to %s, want %s", key, rotationPeriod, now.UnixNano(), id, got, want)
			}
			email := "Owner." + hex.EncodeToString(parityRand.bytes(4)) + "@Parity.EXAMPLE"
			want := vettedToken(key, rotationPeriod, "email", []byte(strings.ToLower(email)), now)
			if got := hasher.HashEmail(" "+email+" ", now); got != want {
				t.Fatalf("key %x: email %s hashes to %s, want %s", key, email, got, want)
			}
			if got := string(hasher.Scrub([]byte("to "+email+" id "+id.String()), now)); got != "to "+want+" id "+vettedToken(key, rotationPeriod, "id", id[:], now) {
				t.Fatalf("key %x: a line scrubs to %q", key, got)
			}
			value := parityRand.bytes(parityRand.IntN(200))
			for _, kind := range []LogIdKind{LogIdKindPhone, LogIdKindWallet, LogIdKindChain, LogIdKindPayment, LogIdKindCode, LogIdKindToken} {
				if got, want := string(hasher.Token(kind, value, now)), vettedToken(key, rotationPeriod, string(kind), value, now); got != want {
					t.Fatalf("key %x: %s %x hashes to %s, want %s", key, kind, value, got, want)
				}
			}
		}
	}
}
