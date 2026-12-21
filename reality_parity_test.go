package connect

// The REALITY key schedule and session id seal (vless_reality.go,
// extender_reality.go, net_extender_camouflage.go) against a server composed
// here from golang.org/x/crypto (curve25519, hkdf, cryptobyte) and crypto/aes,
// crypto/cipher and crypto/hmac. Real client hellos are read off the wire,
// opened by that server, and answered by crypto/tls, which must complete the
// handshake the sealed hello starts.

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"math/big"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/cryptobyte"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/hkdf"
)

// The hkdf infos of the two constructions, as they are on the wire.
const (
	vettedVlessRealityInfo          = "REALITY"
	vettedExtenderRealityInfo       = "ur-extender-reality-v1"
	vettedExtenderRealityStaticInfo = "ur-extender-reality-x25519-v1"
)

// The encodings of x25519 public keys whose shared secret is zero under any
// private key, values as remembered, checked against crypto/ecdh, which refuses
// each; then the same with the top bit set, which x25519 ignores.
func vettedX25519LowOrderKeys(t testing.TB) [][]byte {
	t.Helper()
	publicKeys := [][]byte{}
	for _, s := range []string{
		"0000000000000000000000000000000000000000000000000000000000000000",
		"0100000000000000000000000000000000000000000000000000000000000000",
		"e0eb7a7c3b41b8ae1656e3faf19fc46ada098deb9c32b1fd866205165f49b800",
		"5f9c95bca3508c24b1d0b1559c83ef5b04445cc4581c8e86d8224eddd09f1157",
		"ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
		"edffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
		"eeffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
	} {
		publicKey := vettedHex(t, s)
		publicKeys = append(publicKeys, publicKey, vettedFlipBit(publicKey, 255))
	}
	return publicKeys
}

func vettedHkdfSha256(t testing.TB, secret []byte, salt []byte, info string, byteCount int) []byte {
	t.Helper()
	key := make([]byte, byteCount)
	if _, err := io.ReadFull(hkdf.New(sha256.New, secret, salt, []byte(info)), key); err != nil {
		t.Fatal(err)
	}
	return key
}

// The session id sealed to the hello random under a shared secret, over the
// hello with its session id zeroed.
func vettedRealityAead(t testing.TB, sharedSecret []byte, helloRandom []byte, info string) cipher.AEAD {
	t.Helper()
	block, err := aes.NewCipher(vettedHkdfSha256(t, sharedSecret, helloRandom[:20], info, 32))
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	return aead
}

// The session id follows the handshake header, the legacy version, the random
// and its own length.
func vettedRealityAad(helloRaw []byte) []byte {
	aad := slices.Clone(helloRaw)
	copy(aad[39:71], make([]byte, 32))
	return aad
}

// What a server holding the static private key reads from a hello. Nil when it
// does not open.
func vettedRealityOpen(t testing.TB, staticPrivateKey []byte, info string, helloRaw []byte, helloRandom []byte, sessionId []byte, ephemeral []byte) []byte {
	t.Helper()
	if len(helloRaw) < 71 || len(helloRandom) != 32 || len(sessionId) != 32 {
		return nil
	}
	sharedSecret, err := curve25519.X25519(staticPrivateKey, ephemeral)
	if err != nil {
		return nil
	}
	plaintext, err := vettedRealityAead(t, sharedSecret, helloRandom, info).Open(nil, helloRandom[20:], sessionId, vettedRealityAad(helloRaw))
	if err != nil {
		return nil
	}
	return plaintext
}

// The x25519 ephemeral of a key share: the share, or the 32 bytes after the
// 1184 of an ml-kem-768 encapsulation key.
func vettedRealityEphemeral(group uint16, share []byte) []byte {
	switch {
	case group == 29 && len(share) == 32:
		return share
	case group == 4588 && len(share) == 1184+32:
		return share[1184:]
	}
	return nil
}

// A ClientHello as RFC 8446 4.1.2 lays it out.
type vettedClientHello struct {
	raw       []byte
	random    []byte
	sessionId []byte
	// by named group
	groupKeyShares map[uint16][]byte
}

// Reads one ClientHello from the records conn starts with. wire is every byte
// read, for a tls server to read again.
func readVettedClientHello(t testing.TB, conn net.Conn) (hello *vettedClientHello, wire []byte, err error) {
	t.Helper()
	handshake := []byte{}
	for len(handshake) < 4 || len(handshake) < 4+int(binary.BigEndian.Uint32(handshake)&0xffffff) {
		recordHeader := make([]byte, 5)
		if _, err := io.ReadFull(conn, recordHeader); err != nil {
			return nil, nil, err
		}
		if recordHeader[0] != 22 {
			return nil, nil, errors.New("not a handshake record")
		}
		fragment := make([]byte, binary.BigEndian.Uint16(recordHeader[3:]))
		if _, err := io.ReadFull(conn, fragment); err != nil {
			return nil, nil, err
		}
		wire = slices.Concat(wire, recordHeader, fragment)
		handshake = append(handshake, fragment...)
	}

	hello = &vettedClientHello{
		raw:            handshake,
		groupKeyShares: map[uint16][]byte{},
	}
	message := cryptobyte.String(handshake)
	var messageType uint8
	var legacyVersion uint16
	var body, sessionId, cipherSuites, compressions, extensions cryptobyte.String
	if !message.ReadUint8(&messageType) || messageType != 1 ||
		!message.ReadUint24LengthPrefixed(&body) || !message.Empty() ||
		!body.ReadUint16(&legacyVersion) || !body.ReadBytes(&hello.random, 32) ||
		!body.ReadUint8LengthPrefixed(&sessionId) ||
		!body.ReadUint16LengthPrefixed(&cipherSuites) ||
		!body.ReadUint8LengthPrefixed(&compressions) ||
		!body.ReadUint16LengthPrefixed(&extensions) || !body.Empty() {
		return nil, nil, errors.New("not a client hello")
	}
	hello.sessionId = sessionId
	for !extensions.Empty() {
		var extensionType uint16
		var extension cryptobyte.String
		if !extensions.ReadUint16(&extensionType) || !extensions.ReadUint16LengthPrefixed(&extension) {
			return nil, nil, errors.New("malformed extension")
		}
		if extensionType != 51 {
			continue
		}
		var keyShares cryptobyte.String
		if !extension.ReadUint16LengthPrefixed(&keyShares) {
			return nil, nil, errors.New("malformed key shares")
		}
		for !keyShares.Empty() {
			var group uint16
			var share cryptobyte.String
			if !keyShares.ReadUint16(&group) || !keyShares.ReadUint16LengthPrefixed(&share) {
				return nil, nil, errors.New("malformed key share")
			}
			hello.groupKeyShares[group] = share
		}
	}
	return hello, wire, nil
}

// The ephemeral a server takes from the hello: the x25519 share, else the
// hybrid's.
func (self *vettedClientHello) ephemeral() []byte {
	for _, group := range []uint16{29, 4588} {
		if ephemeral := vettedRealityEphemeral(group, self.groupKeyShares[group]); ephemeral != nil {
			return ephemeral
		}
	}
	return nil
}

// Both ends of a loopback tcp connection. An in-memory pipe has no buffer, so an
// alert sent against the rest of a flight would wait on it forever.
func newVettedConnPair(t testing.TB) (clientConn net.Conn, serverConn net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	clientConn, err = net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	serverConn, err = listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	return clientConn, serverConn
}

// A conn that first reads the bytes already taken from it.
type vettedReplayConn struct {
	net.Conn
	reader io.Reader
}

func (self *vettedReplayConn) Read(b []byte) (int, error) {
	return self.reader.Read(b)
}

// A leaf for serverName with a P-256 key, signed by issuerKey.
func newVettedRealityLeaf(t testing.TB, serverName string, issuerKey ed25519.PrivateKey) tls.Certificate {
	t.Helper()
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: serverName},
		DNSNames:     []string{serverName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	issuer := &x509.Certificate{
		Subject: pkix.Name{CommonName: "parity issuer"},
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, template, issuer, &leafKey.PublicKey, issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  leafKey,
	}
}

func TestRealityKeyScheduleMatchesVettedHkdf(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for range 300 {
		sharedSecret := parityRand.bytes(32)
		for _, randomByteCount := range []int{0, 19, 20, 31, 32, 32, 32, 33} {
			helloRandom := parityRand.bytes(randomByteCount)
			vlessAuthKey, vlessErr := vlessRealityAuthKey(sharedSecret, helloRandom)
			extenderAuthKey, extenderErr := extenderRealityAuthKey(sharedSecret, helloRandom)
			if randomByteCount != 32 {
				if vlessErr == nil || extenderErr == nil {
					t.Fatalf("a %d-byte hello random derives an auth key", randomByteCount)
				}
				continue
			}
			if vlessErr != nil || extenderErr != nil {
				t.Fatal(vlessErr, extenderErr)
			}
			if want := vettedHkdfSha256(t, sharedSecret, helloRandom[:20], vettedVlessRealityInfo, 32); !bytes.Equal(vlessAuthKey, want) {
				t.Fatalf("secret %x random %x: vless auth key %x, want %x", sharedSecret, helloRandom, vlessAuthKey, want)
			}
			if want := vettedHkdfSha256(t, sharedSecret, helloRandom[:20], vettedExtenderRealityInfo, 32); !bytes.Equal(extenderAuthKey, want) {
				t.Fatalf("secret %x random %x: extender auth key %x, want %x", sharedSecret, helloRandom, extenderAuthKey, want)
			}
		}
	}
	for _, seed := range [][]byte{
		nil, make([]byte, 32), bytes.Repeat([]byte{0xff}, 32),
		parityRand.bytes(1), parityRand.bytes(31), parityRand.bytes(32), parityRand.bytes(32), parityRand.bytes(64), parityRand.bytes(200),
	} {
		wantPrivateKey := vettedHkdfSha256(t, seed, nil, vettedExtenderRealityStaticInfo, 32)
		wantPublicKey, err := curve25519.X25519(wantPrivateKey, curve25519.Basepoint)
		if err != nil {
			t.Fatal(err)
		}
		privateKey, err := ExtenderRealityStaticPrivateKey(seed)
		if err != nil {
			t.Fatal(err)
		}
		publicKey, err := ExtenderRealityStaticPublicKey(seed)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(privateKey.Bytes(), wantPrivateKey) || !bytes.Equal(publicKey, wantPublicKey) {
			t.Fatalf("seed %x: static key %x (public %x), want %x (%x)", seed, privateKey.Bytes(), publicKey, wantPrivateKey, wantPublicKey)
		}
		parsed, err := ParseExtenderRealityPublicKeyHex(hex.EncodeToString(wantPublicKey))
		if err != nil || !bytes.Equal(parsed, wantPublicKey) {
			t.Fatalf("static public key %x parses to %x, %v", wantPublicKey, parsed, err)
		}
	}
}

func TestRealitySealMatchesVettedGcm(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for i := range 600 {
		helloRaw := parityRand.bytes(71 + parityRand.IntN(1800))
		copy(helloRaw[39:71], make([]byte, 32))
		helloRandom := parityRand.bytes(32)
		sharedSecret := parityRand.bytes(32)
		sealTime := time.Unix(int64(parityRand.Uint32()), parityRand.Int64N(1e9))
		shortId := parityRand.bytes(8)
		plaintext, clientVersion := extenderRealitySessionIdPlaintext(shortId, sealTime), []byte{2, 0, 0}
		info := vettedExtenderRealityInfo
		if i%2 == 0 {
			// a vless short id can be shorter, and is padded with zeros
			shortId = shortId[:parityRand.IntN(9)]
			plaintext, clientVersion = vlessRealitySessionIdPlaintext(shortId, sealTime), vlessRealityClientVersion[:]
			info = vettedVlessRealityInfo
		}
		wantPlaintext := slices.Concat(clientVersion, []byte{0}, binary.BigEndian.AppendUint32(nil, uint32(sealTime.Unix())), shortId, make([]byte, 8-len(shortId)))
		if !bytes.Equal(plaintext[:], wantPlaintext) {
			t.Fatalf("session id plaintext %x, want %x", plaintext, wantPlaintext)
		}

		authKey := vettedHkdfSha256(t, sharedSecret, helloRandom[:20], info, 32)
		wantSessionId := vettedRealityAead(t, sharedSecret, helloRandom, info).Seal(nil, helloRandom[20:], wantPlaintext, helloRaw)
		wantHello := slices.Concat(helloRaw[:39], wantSessionId, helloRaw[71:])
		sessionId, err := vlessRealitySealSessionId(authKey, helloRaw, helloRandom, plaintext)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(sessionId, wantSessionId) || !bytes.Equal(helloRaw, wantHello) {
			t.Fatalf("auth key %x random %x: sealed %x, want %x", authKey, helloRandom, sessionId, wantSessionId)
		}
	}
	for _, byteCount := range []int{0, 1, 38, 39, 70} {
		if _, err := vlessRealitySealSessionId(make([]byte, 32), make([]byte, byteCount), make([]byte, 32), [16]byte{}); err == nil {
			t.Fatalf("a %d-byte hello was sealed", byteCount)
		}
	}
	for _, byteCount := range []int{0, 31, 33} {
		if _, err := vlessRealitySealSessionId(make([]byte, byteCount), make([]byte, 71), make([]byte, 32), [16]byte{}); err == nil {
			t.Fatalf("a %d-byte auth key sealed", byteCount)
		}
	}
}

// Hellos the reference seals open here, and each with one change opens, or is
// refused, as the reference decides.
func TestExtenderRealityOpenMatchesVettedServer(t *testing.T) {
	parityRand := newVettedParityRand(t)
	lowOrderKeys := vettedX25519LowOrderKeys(t)
	type helloFields struct {
		staticPrivateKey []byte
		helloRaw         []byte
		helloRandom      []byte
		sessionId        []byte
		group            uint16
		share            []byte
	}
	assertParity := func(description string, fields *helloFields) []byte {
		t.Helper()
		staticPrivateKey, err := ecdh.X25519().NewPrivateKey(fields.staticPrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		helloRaw := slices.Clone(fields.helloRaw)
		plaintext, ok := ExtenderRealityOpenSessionId(staticPrivateKey, helloRaw, fields.helloRandom, fields.sessionId, fields.group, fields.share)
		if !bytes.Equal(helloRaw, fields.helloRaw) {
			t.Fatal("opening a hello wrote it")
		}
		var want []byte
		if ephemeral := vettedRealityEphemeral(fields.group, fields.share); ephemeral != nil {
			want = vettedRealityOpen(t, fields.staticPrivateKey, vettedExtenderRealityInfo, fields.helloRaw, fields.helloRandom, fields.sessionId, ephemeral)
		}
		if ok != (want != nil) || ok && !bytes.Equal(plaintext[:], want) {
			t.Fatalf("%s: opened %t to %x, the reference to %x\nfields %x", description, ok, plaintext, want, *fields)
		}
		return want
	}

	openCount, refuseCount := 0, 0
	for range 600 {
		clientPrivateKey := parityRand.bytes(32)
		fields := &helloFields{
			staticPrivateKey: parityRand.bytes(32),
			helloRaw:         parityRand.bytes(71 + parityRand.IntN(1800)),
			helloRandom:      parityRand.bytes(32),
			group:            29,
		}
		clientPublicKey, err := curve25519.X25519(clientPrivateKey, curve25519.Basepoint)
		if err != nil {
			t.Fatal(err)
		}
		staticPublicKey, err := curve25519.X25519(fields.staticPrivateKey, curve25519.Basepoint)
		if err != nil {
			t.Fatal(err)
		}
		sharedSecret, err := curve25519.X25519(clientPrivateKey, staticPublicKey)
		if err != nil {
			t.Fatal(err)
		}
		fields.share = clientPublicKey
		if parityRand.IntN(2) == 0 {
			fields.group = 4588
			fields.share = append(parityRand.bytes(1184), clientPublicKey...)
		}
		plaintext := parityRand.bytes(16)
		fields.sessionId = vettedRealityAead(t, sharedSecret, fields.helloRandom, vettedExtenderRealityInfo).
			Seal(nil, fields.helloRandom[20:], plaintext, vettedRealityAad(fields.helloRaw))
		if !bytes.Equal(assertParity("a sealed hello", fields), plaintext) {
			t.Fatal("the reference does not open its own seal")
		}
		openCount += 1

		var description string
		switch parityRand.IntN(12) {
		case 0:
			description = "a changed hello"
			fields.helloRaw = parityRand.flipBit(fields.helloRaw)
		case 1:
			description = "a changed random"
			fields.helloRandom = parityRand.flipBit(fields.helloRandom)
		case 2:
			description = "a changed session id"
			fields.sessionId = parityRand.flipBit(fields.sessionId)
		case 3:
			description = "a changed key share"
			fields.share = parityRand.flipBit(fields.share)
		case 4:
			// x25519 ignores the top bit of a public key, so this opens
			description = "the top bit of the ephemeral"
			fields.share = vettedFlipBit(fields.share, 8*len(fields.share)-1)
		case 5:
			description = "a low order ephemeral"
			lowOrderKey := lowOrderKeys[parityRand.IntN(len(lowOrderKeys))]
			fields.share = append(slices.Clone(fields.share[:len(fields.share)-32]), lowOrderKey...)
			// sealed to the zero secret, which the key agreement must refuse
			fields.sessionId = vettedRealityAead(t, make([]byte, 32), fields.helloRandom, vettedExtenderRealityInfo).
				Seal(nil, fields.helloRandom[20:], plaintext, vettedRealityAad(fields.helloRaw))
		case 6:
			description = "another static key"
			fields.staticPrivateKey = parityRand.bytes(32)
		case 7:
			description = "another group"
			fields.group = []uint16{0, 23, 24, 29, 30, 4587, 4588, 4589, 25497}[parityRand.IntN(9)]
		case 8:
			description = "a key share of another length"
			fields.share = parityRand.bytes([]int{0, 31, 33, 1183, 1184, 1215, 1217}[parityRand.IntN(7)])
		case 9:
			description = "a truncated hello"
			fields.helloRaw = fields.helloRaw[:parityRand.IntN(len(fields.helloRaw))]
		case 10:
			description = "a session id of another length"
			fields.sessionId = parityRand.bytes([]int{0, 15, 16, 31, 33}[parityRand.IntN(5)])
		case 11:
			description = "the vless construction's seal"
			fields.sessionId = vettedRealityAead(t, sharedSecret, fields.helloRandom, vettedVlessRealityInfo).
				Seal(nil, fields.helloRandom[20:], plaintext, vettedRealityAad(fields.helloRaw))
		}
		if assertParity(description, fields) == nil {
			refuseCount += 1
		} else {
			openCount += 1
		}
	}
	if openCount < 610 || refuseCount < 300 {
		t.Fatalf("%d opened and %d refused do not exercise both", openCount, refuseCount)
	}

	// the key exchange of RFC 7748 6.1: Alice's public key and the shared secret
	// from Go's crypto/ecdh test, Bob's private key as remembered, checked
	// against crypto/ecdh, under which they agree
	helloRaw, helloRandom, plaintext := parityRand.bytes(600), parityRand.bytes(32), parityRand.bytes(16)
	rfcPlaintext := assertParity("the key exchange of RFC 7748 6.1", &helloFields{
		staticPrivateKey: vettedHex(t, "5dab087e624a8a4b79e17f8b83800ee66f3bb1292618b6fd1c2f8b27ff88e0eb"),
		helloRaw:         helloRaw,
		helloRandom:      helloRandom,
		sessionId: vettedRealityAead(t, vettedHex(t, "4a5d9d5ba4ce2de1728e3bf480350f25e07e21c947d19e3376f09b3c1e161742"), helloRandom, vettedExtenderRealityInfo).
			Seal(nil, helloRandom[20:], plaintext, vettedRealityAad(helloRaw)),
		group: 29,
		share: vettedHex(t, "8520f0098930a754748b7ddcb43ef75a0dbf3a0d26381af4eba4a98eaa9b4e6a"),
	})
	if !bytes.Equal(rfcPlaintext, plaintext) {
		t.Fatal("the shared secret of RFC 7748 6.1 does not open")
	}
}

// The server's checks of an opened plaintext, against the fields read here, at
// every skew of the clock, 292 years and more either way included.
func TestExtenderRealitySessionIdChecksMatchTheFields(t *testing.T) {
	parityRand := newVettedParityRand(t)
	const window = 2 * time.Minute
	for range 4000 {
		plaintext := [16]byte(parityRand.bytes(16))
		if parityRand.IntN(4) != 0 {
			plaintext[0] = byte(1 + parityRand.IntN(3))
		}
		shortId := slices.Clone(plaintext[8:])
		switch parityRand.IntN(4) {
		case 0:
			shortId = parityRand.flipBit(shortId)
		case 1:
			shortId = shortId[:parityRand.IntN(8)]
		}
		// major version 2 of any minor and patch; the fourth byte is reserved
		wantAuthorized := plaintext[0] == 2 && bytes.Equal(shortId, plaintext[8:])
		if authorized := ExtenderRealitySessionIdAuthorized(plaintext, shortId); authorized != wantAuthorized {
			t.Fatalf("plaintext %x short id %x: authorized %t", plaintext, shortId, authorized)
		}
		sealedNanos := int64(binary.BigEndian.Uint32(plaintext[4:8])) * 1e9
		for _, skewNanos := range []int64{0, int64(window) - 1, int64(window), int64(window) + 1, parityRand.Int64N(int64(2 * window)), 1 << 60} {
			for _, sign := range []int64{-1, 1} {
				now := time.Unix(0, sealedNanos).Add(time.Duration(sign * skewNanos))
				if inWindow := ExtenderRealitySessionIdInWindow(plaintext, now, window); inWindow != (skewNanos <= int64(window)) {
					t.Fatalf("a skew of %s: in window %t", time.Duration(sign*skewNanos), inWindow)
				}
			}
		}
		// where a difference of times saturates at the least or the greatest
		// duration, and past it
		sealedTime := time.Unix(0, sealedNanos)
		for _, now := range []time.Time{{}, sealedTime.Add(math.MinInt64), sealedTime.Add(math.MinInt64).Add(-1), sealedTime.Add(math.MaxInt64), sealedTime.Add(math.MaxInt64).Add(1)} {
			if ExtenderRealitySessionIdInWindow(plaintext, now, window) {
				t.Fatalf("a clock at %s is in the window of %s", now, sealedTime)
			}
		}
	}
}

// The real client's hello opens at the reference server to the client's version,
// the time and the short id of the extender's key, and crypto/tls completes the
// handshake over it and carries data both ways.
func TestExtenderCamouflageHelloOpensAtVettedServer(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for range 4 {
		identitySeed := parityRand.bytes(32)
		identityKey := ed25519.NewKeyFromSeed(identitySeed)
		identityPublicKey := []byte(identityKey.Public().(ed25519.PublicKey))
		staticPrivateKey := vettedHkdfSha256(t, identitySeed, nil, vettedExtenderRealityStaticInfo, 32)
		staticPublicKey, err := curve25519.X25519(staticPrivateKey, curve25519.Basepoint)
		if err != nil {
			t.Fatal(err)
		}

		serverConfig := &tls.Config{
			Certificates: []tls.Certificate{newVettedRealityLeaf(t, "front.example", identityKey)},
			NextProtos:   []string{"http/1.1"},
		}
		clientConn, serverConn := newVettedConnPair(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		serverConn.SetDeadline(time.Now().Add(30 * time.Second))
		serverDone := make(chan error, 1)
		startTime := time.Now()
		go func() {
			defer serverConn.Close()
			serverDone <- func() error {
				hello, wire, err := readVettedClientHello(t, serverConn)
				if err != nil {
					return err
				}
				ephemeral := hello.ephemeral()
				if ephemeral == nil {
					return errors.New("the hello has no x25519 ephemeral")
				}
				plaintext := vettedRealityOpen(t, staticPrivateKey, vettedExtenderRealityInfo, hello.raw, hello.random, hello.sessionId, ephemeral)
				if plaintext == nil {
					return errors.New("the hello does not open")
				}
				keyHash := sha256.Sum256(identityPublicKey)
				if !bytes.Equal(plaintext[:4], []byte{2, 0, 0, 0}) || !bytes.Equal(plaintext[8:], keyHash[:8]) {
					return errors.New("the hello seals another version or short id")
				}
				sealTime := int64(binary.BigEndian.Uint32(plaintext[4:8]))
				if sealTime < startTime.Unix() || time.Now().Unix() < sealTime {
					return errors.New("the hello seals another time")
				}
				tlsConn := tls.Server(&vettedReplayConn{
					Conn:   serverConn,
					reader: io.MultiReader(bytes.NewReader(wire), serverConn),
				}, serverConfig)
				if err := tlsConn.Handshake(); err != nil {
					return err
				}
				echo := make([]byte, 5)
				if _, err := io.ReadFull(tlsConn, echo); err != nil {
					return err
				}
				_, err = tlsConn.Write(echo)
				return err
			}()
		}()
		conn, err := extenderCamouflageClientHandshake(ctx, clientConn, &ExtenderConfig{
			PublicKey:        identityPublicKey,
			RealityPublicKey: staticPublicKey,
		}, "front.example")
		if err == nil {
			_, err = conn.Write([]byte("hello"))
		}
		echo := make([]byte, 5)
		if err == nil {
			_, err = io.ReadFull(conn, echo)
		}
		serverErr := <-serverDone
		if conn != nil {
			conn.Close()
		}
		cancel()
		if err != nil || serverErr != nil || string(echo) != "hello" {
			t.Fatalf("client %v, server %v, echo %q", err, serverErr, echo)
		}
	}
}

// The vless client's hello, under every browser it imitates with an x25519
// share, opens at the reference server, and crypto/tls answers it as the real
// site would: the client reads the certificate from the encrypted handshake and
// refuses it, as it is neither trusted nor the proof of the key, with the same
// error the platform's verifier gives for that certificate.
func TestVlessRealityHelloOpensAtVettedServer(t *testing.T) {
	parityRand := newVettedParityRand(t)
	openedFingerprints := []string{}
	for _, fingerprint := range []string{"", "chrome", "firefox", "safari", "ios", "edge", "qq", "android", "360", "randomized", "random"} {
		staticPrivateKey := parityRand.bytes(32)
		staticPublicKey, err := curve25519.X25519(staticPrivateKey, curve25519.Basepoint)
		if err != nil {
			t.Fatal(err)
		}
		shortId := parityRand.bytes(parityRand.IntN(9))
		_, issuerKey, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		serverConfig := &tls.Config{
			Certificates: []tls.Certificate{newVettedRealityLeaf(t, "cover.example", issuerKey)},
		}
		clientConn, serverConn := newVettedConnPair(t)
		serverConn.SetDeadline(time.Now().Add(30 * time.Second))
		serverDone := make(chan error, 1)
		startTime := time.Now()
		go func() {
			defer serverConn.Close()
			serverDone <- func() error {
				hello, wire, err := readVettedClientHello(t, serverConn)
				if err != nil {
					return err
				}
				ephemeral := hello.ephemeral()
				if ephemeral == nil {
					return errors.New("the hello has no x25519 ephemeral")
				}
				plaintext := vettedRealityOpen(t, staticPrivateKey, vettedVlessRealityInfo, hello.raw, hello.random, hello.sessionId, ephemeral)
				if plaintext == nil {
					return errors.New("the hello does not open")
				}
				if !bytes.Equal(plaintext[:4], append(slices.Clone(vlessRealityClientVersion[:]), 0)) ||
					!bytes.Equal(plaintext[8:], append(slices.Clone(shortId), make([]byte, 8-len(shortId))...)) {
					return errors.New("the hello seals another version or short id")
				}
				sealTime := int64(binary.BigEndian.Uint32(plaintext[4:8]))
				if sealTime < startTime.Unix() || time.Now().Unix() < sealTime {
					return errors.New("the hello seals another time")
				}
				// answered on the group of a share it sent: uTLS cannot always
				// retry its randomized hello on another
				serverConfig.CurvePreferences = []tls.CurveID{tls.X25519}
				if hello.groupKeyShares[29] == nil {
					serverConfig.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
				}
				tls.Server(&vettedReplayConn{
					Conn:   serverConn,
					reader: io.MultiReader(bytes.NewReader(wire), serverConn),
				}, serverConfig).Handshake()
				return nil
			}()
		}()
		conn, err := vlessRealityClient(context.Background(), clientConn, &VlessConfig{
			Security:    VlessSecurityReality,
			ServerName:  "cover.example",
			Fingerprint: fingerprint,
			PublicKey:   staticPublicKey,
			ShortId:     shortId,
		}, 30*time.Second)
		if conn != nil {
			t.Fatalf("%q: the dial succeeds with no proof of the key", fingerprint)
		}
		serverErr := <-serverDone
		if strings.HasPrefix(err.Error(), "reality: fingerprint ") && errors.Is(serverErr, io.EOF) {
			// this browser's hello has no share to seal to, and none was sent
			t.Logf("%q: %v", fingerprint, err)
			continue
		}
		// the refusal is the leaf's own verification, run as the client runs
		// it: with no roots given, x509 hands it to the platform's verifier.
		// Only Go's own verifier types it as an x509.UnknownAuthorityError;
		// macOS reports the missing issuer as a plain error
		leaf, parseErr := x509.ParseCertificate(serverConfig.Certificates[0].Certificate[0])
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		_, verifyErr := leaf.Verify(x509.VerifyOptions{
			DNSName:       "cover.example",
			Intermediates: x509.NewCertPool(),
		})
		if serverErr != nil || verifyErr == nil || err.Error() != verifyErr.Error() {
			t.Fatalf("%q: client %v, server %v, the leaf's verification %v", fingerprint, err, serverErr, verifyErr)
		}
		openedFingerprints = append(openedFingerprints, fingerprint)
	}
	for _, fingerprint := range []string{"", "chrome", "firefox", "safari", "ios", "edge"} {
		if !slices.Contains(openedFingerprints, fingerprint) {
			t.Errorf("no hello of %q was sealed", fingerprint)
		}
	}
}

func TestVlessRealityLeafProofMatchesVettedHmac(t *testing.T) {
	parityRand := newVettedParityRand(t)
	proof := func(authKey []byte, publicKey []byte) []byte {
		mac := hmac.New(sha512.New, authKey)
		mac.Write(publicKey)
		return mac.Sum(nil)
	}
	for range 300 {
		authKey := parityRand.bytes(32)
		publicKey := parityRand.bytes(32)
		signature := proof(authKey, publicKey)
		leaf := func(publicKey any, signature []byte) *x509.Certificate {
			return &x509.Certificate{PublicKey: publicKey, Signature: signature}
		}
		if !vlessRealityLeafProvesKey(leaf(ed25519.PublicKey(publicKey), signature), authKey) {
			t.Fatalf("auth key %x: the reference's proof over %x is refused", authKey, publicKey)
		}
		for description, refused := range map[string]bool{
			"a changed proof":   vlessRealityLeafProvesKey(leaf(ed25519.PublicKey(publicKey), parityRand.flipBit(signature)), authKey),
			"a truncated proof": vlessRealityLeafProvesKey(leaf(ed25519.PublicKey(publicKey), signature[:parityRand.IntN(64)]), authKey),
			"a longer proof":    vlessRealityLeafProvesKey(leaf(ed25519.PublicKey(publicKey), append(slices.Clone(signature), 0)), authKey),
			"another key":       vlessRealityLeafProvesKey(leaf(ed25519.PublicKey(parityRand.flipBit(publicKey)), signature), authKey),
			"another auth key":  vlessRealityLeafProvesKey(leaf(ed25519.PublicKey(publicKey), signature), parityRand.flipBit(authKey)),
			"no auth key":       vlessRealityLeafProvesKey(leaf(ed25519.PublicKey(publicKey), proof(nil, publicKey)), nil),
			"another key type":  vlessRealityLeafProvesKey(leaf(publicKey, signature), authKey),
		} {
			if refused {
				t.Fatalf("%s proves the auth key", description)
			}
		}
	}
}
