package extender

// The extender's own checks and signatures against Go's crypto packages over
// bytes composed here: the private extender's header hmac (extender.go), the
// peppered hash of a source's subnet (extender_admission.go), the identity
// certificates (extender_cert.go), the co-signature of a latency claim
// (extender_probe.go) and the name of a measurement key (extender_lag_cert.go).

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"math"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
)

// A header is let in when its signature is hmac-sha256, under one of the
// extender's secrets, over the timestamp (8 bytes, big-endian) and the nonce.
// An extender with no secret lets every header in.
func TestExtenderSecretMatchesVettedHmac(t *testing.T) {
	parityRand := newVettedParityRand(t)
	sign := func(secret string, timestamp uint64, nonce []byte) []byte {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(binary.BigEndian.AppendUint64(nil, timestamp))
		mac.Write(nonce)
		return mac.Sum(nil)
	}
	allowedCount, refusedCount := 0, 0
	for range 1500 {
		secrets := []string{}
		for range parityRand.IntN(4) {
			// around sha-256's 64-byte block, past which a key is hashed first
			secrets = append(secrets, string(parityRand.bytes([]int{1, 16, 63, 64, 65, 200}[parityRand.IntN(6)])))
		}
		otherSecret := string(parityRand.bytes(16))
		server := &ExtenderServer{allowedSecrets: secrets}
		timestamp := []uint64{0, 1, math.MaxUint64, parityRand.Uint64()}[parityRand.IntN(4)]
		nonce := parityRand.bytes([]int{0, 1, 16, 100}[parityRand.IntN(4)])
		secret := otherSecret
		if 0 < len(secrets) {
			secret = secrets[parityRand.IntN(len(secrets))]
		}
		signature := sign(secret, timestamp, nonce)
		for _, header := range []*protocol.ExtenderHeader{
			{Timestamp: timestamp, Nonce: nonce, Signature: signature},
			{Timestamp: timestamp + 1, Nonce: nonce, Signature: signature},
			{Timestamp: timestamp, Nonce: append(slices.Clone(nonce), 0), Signature: signature},
			{Timestamp: timestamp, Nonce: nonce, Signature: parityRand.flipBit(signature)},
			{Timestamp: timestamp, Nonce: nonce, Signature: signature[:parityRand.IntN(32)]},
			{Timestamp: timestamp, Nonce: nonce, Signature: append(slices.Clone(signature), 0)},
			{Timestamp: timestamp, Nonce: nonce},
			{Timestamp: timestamp, Nonce: nonce, Signature: make([]byte, 32)},
			{Timestamp: timestamp, Nonce: nonce, Signature: sign(otherSecret, timestamp, nonce)},
			{Timestamp: timestamp, Nonce: nonce, Signature: sign("", timestamp, nonce)},
		} {
			want := len(secrets) == 0 || slices.ContainsFunc(secrets, func(secret string) bool {
				return bytes.Equal(sign(secret, header.Timestamp, header.Nonce), header.Signature)
			})
			if got := server.IsAllowedSecret(header); got != want {
				t.Fatalf("secrets %x header %v: allowed %t, want %t", secrets, header, got, want)
			}
			if want {
				allowedCount += 1
			} else {
				refusedCount += 1
			}
		}
	}
	if allowedCount < 1000 || refusedCount < 5000 {
		t.Fatalf("%d allowed and %d refused do not exercise both", allowedCount, refusedCount)
	}
}

// A source's subnet is known by the first 16 bytes of hmac-sha256, under the
// process's pepper, over its family and its address with the host bits zeroed.
func TestExtenderSubnetHashMatchesVettedHmac(t *testing.T) {
	parityRand := newVettedParityRand(t)
	vettedHash := func(family byte, ip net.IP, prefixBitCount int) extenderSubnetHash {
		mac := hmac.New(sha256.New, extenderAdmissionPepper)
		mac.Write([]byte{family})
		mac.Write(ip.Mask(net.CIDRMask(prefixBitCount, 8*len(ip))))
		return extenderSubnetHash(mac.Sum(nil)[:16])
	}
	if len(extenderAdmissionPepper) != 32 || bytes.Equal(extenderAdmissionPepper, make([]byte, 32)) {
		t.Fatal("the process has no pepper")
	}
	for range 4000 {
		ipv4PrefixBitCount, ipv6PrefixBitCount := parityRand.IntN(33), parityRand.IntN(129)
		family, ip, prefixBitCount := byte(4), net.IP(parityRand.bytes(4)), ipv4PrefixBitCount
		ipText := netip.AddrFrom4([4]byte(ip)).String()
		switch parityRand.IntN(3) {
		case 0:
			// the same address mapped into ipv6 is the ipv4 one
			ipText = "::ffff:" + ipText
		case 1:
			family, ip, prefixBitCount = 6, append(net.IP{0x20, 0x01}, parityRand.bytes(14)...), ipv6PrefixBitCount
			ipText = netip.AddrFrom16([16]byte(ip)).String()
			if parityRand.IntN(4) == 0 {
				ipText += "%eth0"
			}
		}
		want := vettedHash(family, ip, prefixBitCount)
		for _, address := range []string{ipText, net.JoinHostPort(ipText, strconv.Itoa(parityRand.IntN(65536)))} {
			if got, ok := extenderPrefixHashOf(address, ipv4PrefixBitCount, ipv6PrefixBitCount); !ok || got != want {
				t.Fatalf("%s at /%d: hash %x (%t), want %x", address, prefixBitCount, got, ok, want)
			}
		}
	}
	for _, address := range []string{"", "pipe", "host.example:443", "192.0.2.256:1", "192.0.2.1:1:1", "@"} {
		if hash, ok := extenderPrefixHashOf(address, 29, 56); ok {
			t.Fatalf("%q has subnet hash %x", address, hash)
		}
	}
}

// A leaf is signed by the identity key: crypto/ed25519 verifies it over the
// to-be-signed bytes, crypto/x509 under the identity authority for its name
// alone, and a crypto/tls client that trusts the authority completes a
// handshake with it.
func TestExtenderCertificatesMatchVettedX509(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for range 12 {
		seed := parityRand.bytes(32)
		identityKey := ed25519.NewKeyFromSeed(seed)
		identityPublicKey := identityKey.Public().(ed25519.PublicKey)
		otherPublicKey := ed25519.NewKeyFromSeed(parityRand.bytes(32)).Public().(ed25519.PublicKey)
		certificates, err := newExtenderCertificates(seed, DefaultExtenderSettings())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(certificates.PublicKey(), identityPublicKey) {
			t.Fatalf("seed %x: public key %x, want %x", seed, certificates.PublicKey(), identityPublicKey)
		}
		name := hex.EncodeToString(parityRand.bytes(4)) + ".parity.example"
		for _, serverName := range []string{name, "198.51.100.7", "2001:db8::7", ""} {
			certificate, err := certificates.GetCertificate(&tls.ClientHelloInfo{ServerName: serverName})
			if err != nil {
				t.Fatal(err)
			}
			if len(certificate.Certificate) != 2 {
				t.Fatalf("%q: a chain of %d", serverName, len(certificate.Certificate))
			}
			leaf, err := x509.ParseCertificate(certificate.Certificate[0])
			if err != nil {
				t.Fatal(err)
			}
			authority, err := x509.ParseCertificate(certificate.Certificate[1])
			if err != nil {
				t.Fatal(err)
			}
			for description, signed := range map[string]*x509.Certificate{"leaf": leaf, "authority": authority} {
				if signed.SignatureAlgorithm != x509.PureEd25519 || !ed25519.Verify(identityPublicKey, signed.RawTBSCertificate, signed.Signature) {
					t.Fatalf("%q: the %s is not signed by the identity key", serverName, description)
				}
				if ed25519.Verify(otherPublicKey, signed.RawTBSCertificate, signed.Signature) ||
					ed25519.Verify(identityPublicKey, parityRand.flipBit(signed.RawTBSCertificate), signed.Signature) {
					t.Fatalf("%q: the %s verifies under another key or changed", serverName, description)
				}
			}
			if err := authority.CheckSignatureFrom(authority); err != nil {
				t.Fatal(err)
			}
			roots := x509.NewCertPool()
			roots.AddCert(authority)
			verify := func(serverName string, roots *x509.CertPool) error {
				_, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: serverName})
				return err
			}
			if err := verify(serverName, roots); err != nil {
				t.Fatalf("%q: crypto/x509 refuses the leaf: %v", serverName, err)
			}
			if verify("other.parity.example", roots) == nil || verify(serverName, x509.NewCertPool()) == nil {
				t.Fatalf("%q: crypto/x509 takes the leaf for another name or root", serverName)
			}
		}

		clientConn, serverConn := net.Pipe()
		deadline := time.Now().Add(30 * time.Second)
		clientConn.SetDeadline(deadline)
		serverConn.SetDeadline(deadline)
		roots := x509.NewCertPool()
		authority, err := x509.ParseCertificate(certificates.caCertificate)
		if err != nil {
			t.Fatal(err)
		}
		roots.AddCert(authority)
		serverDone := make(chan error, 1)
		go func() {
			serverDone <- tls.Server(serverConn, &tls.Config{GetCertificate: certificates.GetCertificate, SessionTicketsDisabled: true}).Handshake()
		}()
		clientErr := tls.Client(clientConn, &tls.Config{RootCAs: roots, ServerName: name}).Handshake()
		serverErr := <-serverDone
		clientConn.Close()
		serverConn.Close()
		if clientErr != nil || serverErr != nil {
			t.Fatalf("crypto/tls: client %v, server %v", clientErr, serverErr)
		}

		challenge := parityRand.bytes(32)
		if got, want := certificates.SignChallenge(challenge), ed25519.Sign(identityKey, slices.Concat([]byte("ur-extender-challenge-v1"), challenge)); !bytes.Equal(got, want) {
			t.Fatalf("challenge %x signs to %x, want %x", challenge, got, want)
		}
		if signature := certificates.SignChallenge(nil); signature != nil {
			t.Fatalf("an empty challenge signs to %x", signature)
		}
	}
	for _, byteCount := range []int{1, 31, 33, 64} {
		if _, err := newExtenderCertificates(make([]byte, byteCount), DefaultExtenderSettings()); err == nil {
			t.Fatalf("a %d-byte seed is an identity", byteCount)
		}
	}
}

// A target co-signs a claim it accepts: Ed25519 under its identity key over the
// co-signature domain, the claim as its pinger signed it, and that signature.
// The claim is the pinger's, by crypto/ed25519 over the layout of GEOMAP 2.2.
func TestExtenderProbeCosignatureMatchesVettedEd25519(t *testing.T) {
	parityRand := newVettedParityRand(t)
	const rtt = 40 * time.Millisecond
	for i := range 120 {
		seed := parityRand.bytes(32)
		identityKey := ed25519.NewKeyFromSeed(seed)
		identityPublicKey := []byte(identityKey[32:])
		pingerKey := ed25519.NewKeyFromSeed(parityRand.bytes(32))
		pingerPublicKey := []byte(pingerKey[32:])
		otherKey := ed25519.NewKeyFromSeed(parityRand.bytes(32))
		settings := DefaultExtenderSettings()
		settings.IdentityKeySeed = seed
		settings.ProbePeerVerifier = func(publicKey []byte) bool {
			return bytes.Equal(publicKey, pingerPublicKey) || bytes.Equal(publicKey, identityPublicKey)
		}
		certificates, err := newExtenderCertificates(seed, settings)
		if err != nil {
			t.Fatal(err)
		}
		server := &ExtenderServer{settings: settings, certificates: certificates}

		// the two kinds of pinger sign under domains of their own, a provider
		// its 16-byte client id and an extender its key
		isExtender := i%2 == 0
		clientId := parityRand.bytes(16)
		probe := &extenderProbe{nonce: parityRand.bytes(32)}
		signingBytes := func(attestation *protocol.ExtenderProbeAttestation) []byte {
			domain, identity := "ur-extender-probe-v1", attestation.ProbeClientId
			if isExtender {
				domain, identity = "ur-extender-peer-probe-v1", attestation.PingerExtenderPublicKey
			}
			return slices.Concat([]byte(domain), identity, attestation.ExtenderPublicKey, attestation.ProbeNonce,
				binary.BigEndian.AppendUint32(nil, attestation.RttMs), binary.BigEndian.AppendUint64(nil, attestation.TimestampMs))
		}
		newAttestation := func() *protocol.ExtenderProbeAttestation {
			attestation := &protocol.ExtenderProbeAttestation{
				ExtenderPublicKey: slices.Clone(identityPublicKey),
				ProbeNonce:        slices.Clone(probe.nonce),
				RttMs:             uint32(rtt.Milliseconds()) + parityRand.Uint32N(100),
				TimestampMs:       parityRand.Uint64(),
			}
			if isExtender {
				attestation.PingerExtenderPublicKey = slices.Clone(pingerPublicKey)
			} else {
				attestation.ProbeClientId = slices.Clone(clientId)
			}
			attestation.Signature = ed25519.Sign(pingerKey, signingBytes(attestation))
			return attestation
		}
		if isExtender {
			probe.pingerPublicKey = pingerPublicKey
		} else {
			probe.clientId = clientId
		}

		attestation := newAttestation()
		claim := signingBytes(attestation)
		if got, err := connect.ExtenderProbeAttestationSigningBytes(attestation); err != nil || !bytes.Equal(got, claim) {
			t.Fatalf("claim %v signs %x (%v), want %x", attestation, got, err, claim)
		}
		cosignBytes := slices.Concat([]byte("ur-extender-probe-cosign-v1"), claim, attestation.Signature)
		wantCosignature := ed25519.Sign(identityKey, cosignBytes)
		verdict := server.judgeProbeAttestation(probe, attestation, rtt)
		if !verdict.Accepted || verdict.Reason != 0 || !bytes.Equal(verdict.Cosignature, wantCosignature) {
			t.Fatalf("claim %v: verdict %v, want co-signature %x", attestation, verdict, wantCosignature)
		}
		if got := server.SignProbeCosign(cosignBytes); !bytes.Equal(got, wantCosignature) {
			t.Fatalf("%x co-signs to %x, want %x", cosignBytes, got, wantCosignature)
		}
		// the identity key signs nothing else through the co-signer
		for _, other := range [][]byte{nil, cosignBytes[1:], cosignBytes[:26], claim, slices.Concat([]byte("ur-extender-challenge-v1"), parityRand.bytes(32)), certificates.caCertificate} {
			if signature := server.SignProbeCosign(other); signature != nil {
				t.Fatalf("%x co-signs to %x", other, signature)
			}
		}

		// the pinger's check of the verdict, and of the claim by whoever holds
		// the pinger's key
		if !connect.VerifyExtenderProbeVerdict(identityPublicKey, attestation, &protocol.ExtenderProbeVerdict{Accepted: true, Cosignature: wantCosignature}) ||
			!connect.VerifyExtenderProbeAttestation(pingerPublicKey, attestation) {
			t.Fatal("the reference's claim or co-signature is refused")
		}
		changedClaim := newAttestation()
		changedClaim.RttMs, changedClaim.TimestampMs = attestation.RttMs+1, attestation.TimestampMs
		for description, accepted := range map[string]bool{
			"a changed co-signature": connect.VerifyExtenderProbeVerdict(identityPublicKey, attestation, &protocol.ExtenderProbeVerdict{Accepted: true, Cosignature: parityRand.flipBit(wantCosignature)}),
			"a refusal":              connect.VerifyExtenderProbeVerdict(identityPublicKey, attestation, &protocol.ExtenderProbeVerdict{Cosignature: wantCosignature}),
			"another claim":          connect.VerifyExtenderProbeVerdict(identityPublicKey, changedClaim, &protocol.ExtenderProbeVerdict{Accepted: true, Cosignature: wantCosignature}),
			"another target":         connect.VerifyExtenderProbeVerdict([]byte(otherKey[32:]), attestation, &protocol.ExtenderProbeVerdict{Accepted: true, Cosignature: wantCosignature}),
			"another co-signer":      connect.VerifyExtenderProbeVerdict(identityPublicKey, attestation, &protocol.ExtenderProbeVerdict{Accepted: true, Cosignature: ed25519.Sign(otherKey, cosignBytes)}),
			"no domain":              connect.VerifyExtenderProbeVerdict(identityPublicKey, attestation, &protocol.ExtenderProbeVerdict{Accepted: true, Cosignature: ed25519.Sign(identityKey, cosignBytes[27:])}),
			"another pinger":         connect.VerifyExtenderProbeAttestation([]byte(otherKey[32:]), attestation),
		} {
			if accepted {
				t.Fatalf("%s verifies", description)
			}
		}

		// what the gate refuses (GEOMAP 2.4), with 2.3's reasons
		for description, refusal := range map[string]struct {
			reason uint32
			edit   func(attestation *protocol.ExtenderProbeAttestation)
		}{
			"a changed nonce":  {reason: 2, edit: func(attestation *protocol.ExtenderProbeAttestation) { attestation.ProbeNonce[0] ^= 1 }},
			"another extender": {reason: 3, edit: func(attestation *protocol.ExtenderProbeAttestation) { attestation.ExtenderPublicKey[0] ^= 1 }},
			"another pinger": {reason: 4, edit: func(attestation *protocol.ExtenderProbeAttestation) {
				if isExtender {
					attestation.PingerExtenderPublicKey = otherKey[32:]
				} else {
					attestation.ProbeClientId[0] ^= 1
				}
			}},
			"both kinds of pinger": {reason: 4, edit: func(attestation *protocol.ExtenderProbeAttestation) {
				attestation.PingerExtenderPublicKey, attestation.ProbeClientId = pingerPublicKey, clientId
			}},
			"a short signature": {reason: 5, edit: func(attestation *protocol.ExtenderProbeAttestation) {
				attestation.Signature = attestation.Signature[:63]
			}},
			"a claim below the observed": {reason: 1, edit: func(attestation *protocol.ExtenderProbeAttestation) {
				attestation.RttMs = 0
				attestation.Signature = ed25519.Sign(pingerKey, signingBytes(attestation))
			}},
		} {
			changed := newAttestation()
			refusal.edit(changed)
			observed := rtt
			if refusal.reason == 1 {
				observed = settings.ProbeRttTolerance + time.Millisecond
			}
			if verdict := server.judgeProbeAttestation(probe, changed, observed); verdict.Accepted || verdict.Reason != refusal.reason || len(verdict.Cosignature) != 0 {
				t.Fatalf("%s: verdict %v, want reason %d", description, verdict, refusal.reason)
			}
		}
		if !isExtender {
			continue
		}
		// an extender's claim is also checked under its key: every one
		// crypto/ed25519 refuses is refused, whatever it lacks
		for description, edit := range map[string]func(attestation *protocol.ExtenderProbeAttestation){
			"a changed signature": func(attestation *protocol.ExtenderProbeAttestation) {
				attestation.Signature = parityRand.flipBit(attestation.Signature)
			},
			"a changed rtt":  func(attestation *protocol.ExtenderProbeAttestation) { attestation.RttMs += 1 },
			"a changed time": func(attestation *protocol.ExtenderProbeAttestation) { attestation.TimestampMs ^= 1 },
			"another signer": func(attestation *protocol.ExtenderProbeAttestation) {
				attestation.Signature = ed25519.Sign(otherKey, signingBytes(attestation))
			},
			"the provider's domain": func(attestation *protocol.ExtenderProbeAttestation) {
				attestation.Signature = ed25519.Sign(pingerKey, append([]byte("ur-extender-probe-v1"), signingBytes(attestation)[25:]...))
			},
		} {
			changed := newAttestation()
			edit(changed)
			if ed25519.Verify(pingerPublicKey, signingBytes(changed), changed.Signature) {
				t.Fatalf("%s: crypto/ed25519 verifies it", description)
			}
			if verdict := server.judgeProbeAttestation(probe, changed, rtt); verdict.Accepted || verdict.Reason != 5 || len(verdict.Cosignature) != 0 {
				t.Fatalf("%s: verdict %v, want a bad signature", description, verdict)
			}
		}
	}
}

// The operator names a measurement key by the sha-256 of its
// SubjectPublicKeyInfo: for P-256, a fixed header, as remembered, checked against
// crypto/x509, and the point. The keys are the base point, its negation and
// random ones.
func TestExtenderMeasurementKeyNameMatchesVettedSpki(t *testing.T) {
	parityRand := newVettedParityRand(t)
	header, err := hex.DecodeString("3059301306072a8648ce3d020106082a8648ce3d030107034200")
	if err != nil {
		t.Fatal(err)
	}
	groupOrder := elliptic.P256().Params().N
	scalars := [][]byte{
		new(big.Int).SetInt64(1).FillBytes(make([]byte, 32)),
		new(big.Int).Sub(groupOrder, big.NewInt(1)).FillBytes(make([]byte, 32)),
	}
	for range 20 {
		scalars = append(scalars, parityRand.bytes(32))
	}
	for _, scalar := range scalars {
		// a scalar of the group order or more is refused, and is left out
		privateKey, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), scalar)
		if err != nil {
			if new(big.Int).SetBytes(scalar).Cmp(groupOrder) < 0 {
				t.Fatalf("crypto/ecdsa refuses scalar %x: %v", scalar, err)
			}
			continue
		}
		point, err := privateKey.PublicKey.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		publicKeyDer, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
		if err != nil || !bytes.Equal(publicKeyDer, slices.Concat(header, point)) {
			t.Fatalf("crypto/x509 encodes key %x as %x (%v)", point, publicKeyDer, err)
		}
		sum := sha256.Sum256(slices.Concat(header, point))
		if name, err := extenderMeasurementKeySha256(&privateKey.PublicKey); err != nil || name != hex.EncodeToString(sum[:]) {
			t.Fatalf("key %x is named %s (%v), want %x", point, name, err, sum)
		}
	}
}
