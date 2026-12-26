package connect

// The encrypted records of transfer_encrypt_record.go against crypto/cipher's
// AES-256-GCM composed here from the wire format, with keys crypto/tls exports
// at the other end of the handshake.

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

func vettedAes256Gcm(t testing.TB, key []byte) cipher.AEAD {
	t.Helper()
	if len(key) != 32 {
		t.Fatalf("an aes-256 key of %d bytes", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	return aead
}

// The AES-256-GCM test cases 13 to 16 of the GCM specification, values as
// remembered, checked against crypto/cipher.
var vettedAes256GcmVectors = []struct {
	key            string
	nonce          string
	plaintext      string
	additionalData string
	sealed         string
}{
	{
		key:    "0000000000000000000000000000000000000000000000000000000000000000",
		nonce:  "000000000000000000000000",
		sealed: "530f8afbc74536b9a963b4f1c4cb738b",
	},
	{
		key:       "0000000000000000000000000000000000000000000000000000000000000000",
		nonce:     "000000000000000000000000",
		plaintext: "00000000000000000000000000000000",
		sealed:    "cea7403d4d606b6e074ec5d3baf39d18d0d1c8a799996bf0265b98b5d48ab919",
	},
	{
		key:   "feffe9928665731c6d6a8f9467308308feffe9928665731c6d6a8f9467308308",
		nonce: "cafebabefacedbaddecaf888",
		plaintext: "d9313225f88406e5a55909c5aff5269a86a7a9531534f7da2e4c303d8a318a72" +
			"1c3c0c95956809532fcf0e2449a6b525b16aedf5aa0de657ba637b391aafd255",
		sealed: "522dc1f099567d07f47f37a32a84427d643a8cdcbfe5c0c97598a2bd2555d1aa" +
			"8cb08e48590dbb3da7b08b1056828838c5f61e6393ba7a0abcc9f662898015ad" +
			"b094dac5d93471bdec1a502270e3cc6c",
	},
	{
		key:   "feffe9928665731c6d6a8f9467308308feffe9928665731c6d6a8f9467308308",
		nonce: "cafebabefacedbaddecaf888",
		plaintext: "d9313225f88406e5a55909c5aff5269a86a7a9531534f7da2e4c303d8a318a72" +
			"1c3c0c95956809532fcf0e2449a6b525b16aedf5aa0de657ba637b39",
		additionalData: "feedfacedeadbeeffeedfacedeadbeefabaddad2",
		sealed: "522dc1f099567d07f47f37a32a84427d643a8cdcbfe5c0c97598a2bd2555d1aa" +
			"8cb08e48590dbb3da7b08b1056828838c5f61e6393ba7a0abcc9f662" +
			"76fc6ece0f4e1768cddf8853bb2d551b",
	},
}

func TestSequenceRecordMatchesVettedGcm(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for _, vector := range vettedAes256GcmVectors {
		if vector.additionalData != "" {
			continue
		}
		record, err := newSequenceRecordCipher(vettedHex(t, vector.key))
		if err != nil {
			t.Fatal(err)
		}
		want := vettedHex(t, vector.nonce+vector.sealed)
		if sealed := record.sealRecord(vettedHex(t, vector.nonce), vettedHex(t, vector.plaintext)); !bytes.Equal(sealed, want) {
			t.Fatalf("the record of the published vector is %x, want %x", sealed, want)
		}
	}

	byteCounts := []int{0, 1, 15, 16, 17, 1500, 2048, 65536}
	nonces := map[[12]byte]bool{}
	for i := range 800 {
		key := parityRand.bytes(32)
		record, err := newSequenceRecordCipher(key)
		if err != nil {
			t.Fatal(err)
		}
		aead := vettedAes256Gcm(t, key)
		byteCount := parityRand.IntN(3000)
		if i < 4*len(byteCounts) {
			byteCount = byteCounts[i%len(byteCounts)]
		}
		plaintext := parityRand.bytes(byteCount)

		// sealed here, opened by the reference
		wire, err := record.Seal(plaintext)
		if err != nil {
			t.Fatal(err)
		}
		if len(wire) != 12+len(plaintext)+16 {
			t.Fatalf("a record of %d bytes for %d", len(wire), len(plaintext))
		}
		opened, err := aead.Open(nil, wire[:12], wire[12:], nil)
		if err != nil || !bytes.Equal(opened, plaintext) {
			t.Fatalf("key %x: the reference does not open record %x: %v", key, wire, err)
		}
		if nonces[[12]byte(wire)] {
			t.Fatalf("nonce %x repeats", wire[:12])
		}
		nonces[[12]byte(wire)] = true

		// sealed by the reference, opened here, then changed in one way
		nonce := parityRand.bytes(12)
		wire = aead.Seal(slices.Clone(nonce), nonce, plaintext, nil)
		changedWires := [][]byte{
			wire,
			parityRand.flipBit(wire),
			wire[:parityRand.IntN(len(wire))],
			wire[:parityRand.IntN(min(len(wire), 30))],
			append(slices.Clone(wire), 0),
			wire[1:],
			nil,
		}
		for changeIndex, changedWire := range changedWires {
			var want []byte
			wantErr := errors.New("shorter than a nonce and a tag")
			if 12+16 <= len(changedWire) {
				want, wantErr = aead.Open(nil, changedWire[:12], changedWire[12:], nil)
			}
			if (wantErr == nil) != (changeIndex == 0) {
				t.Fatalf("the reference's verdict on change %d is %v", changeIndex, wantErr)
			}
			opened, err := record.Open(changedWire)
			if (err == nil) != (wantErr == nil) || !bytes.Equal(opened, want) {
				t.Fatalf("key %x record %x: opened to %x, %v; the reference to %x, %v", key, changedWire, opened, err, want, wantErr)
			}
			if err == nil {
				MessagePoolReturn(opened)
			}
		}
	}
	for byteCount := range 70 {
		if _, err := newSequenceRecordCipher(make([]byte, byteCount)); (err == nil) != (byteCount == 32) {
			t.Fatalf("a %d-byte key: %v", byteCount, err)
		}
	}
}

// An outer frame is the protobuf message protobuf-go reads, around a record the
// reference opens.
func TestSequenceOuterFrameMatchesVettedGcm(t *testing.T) {
	parityRand := newVettedParityRand(t)
	for range 400 {
		key := parityRand.bytes(32)
		record, err := newSequenceRecordCipher(key)
		if err != nil {
			t.Fatal(err)
		}
		path := TransferPath{SourceId: parityRand.id(), DestinationId: parityRand.id()}
		if parityRand.IntN(2) == 0 {
			path.StreamId = parityRand.id()
		}
		sessionRole := protocol.SequenceRole(parityRand.IntN(3))
		sessionCompanion := parityRand.IntN(2) == 0
		plaintext := parityRand.bytes(parityRand.IntN(3000))
		wire, err := record.SealOuterFrame(path, plaintext, sessionRole, sessionCompanion)
		if err != nil {
			t.Fatal(err)
		}
		frame := &protocol.TransferFrame{}
		if err := proto.Unmarshal(wire, frame); err != nil {
			t.Fatal(err)
		}
		wantFrame := &protocol.TransferFrame{
			TransferPath:           path.ToProtobuf(),
			EncryptedTransferFrame: frame.EncryptedTransferFrame,
			SessionCompanion:       &sessionCompanion,
		}
		if sessionRole != protocol.SequenceRole_SequenceRoleUnknown {
			wantFrame.SessionRole = &sessionRole
		}
		if !proto.Equal(frame, wantFrame) {
			t.Fatalf("outer frame %v, want %v", frame, wantFrame)
		}
		sealed := frame.EncryptedTransferFrame
		opened, err := vettedAes256Gcm(t, key).Open(nil, sealed[:12], sealed[12:], nil)
		if err != nil || !bytes.Equal(opened, plaintext) {
			t.Fatalf("key %x: the reference does not open the outer frame's record %x: %v", key, sealed, err)
		}
		MessagePoolReturn(wire)
	}
}

// The states of both ends of one completed crypto/tls handshake, at most of
// version.
func vettedTlsStates(t testing.TB, version uint16) (clientState tls.ConnectionState, serverState tls.ConnectionState) {
	t.Helper()
	certificatePublicKey, certificateKey, err := ed25519.GenerateKey(cryptorand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		DNSNames:     []string{"exporter.parity.example"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, template, template, certificatePublicKey, certificateKey)
	if err != nil {
		t.Fatal(err)
	}
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	client := tls.Client(clientConn, &tls.Config{
		MaxVersion:         version,
		InsecureSkipVerify: true,
	})
	server := tls.Server(serverConn, &tls.Config{
		Certificates:           []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: certificateKey}},
		SessionTicketsDisabled: true,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- server.HandshakeContext(ctx)
	}()
	clientErr := client.HandshakeContext(ctx)
	serverErr := <-serverDone
	if clientErr != nil || serverErr != nil {
		t.Fatal(clientErr, serverErr)
	}
	return client.ConnectionState(), server.ConnectionState()
}

// The record key and identity proof are the exporters crypto/tls gives the
// other end under the two labels of the wire protocol.
func TestSequenceSecretsMatchThePeersExporters(t *testing.T) {
	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		clientState, serverState := vettedTlsStates(t, version)
		if serverState.Version != version {
			t.Fatalf("version %x, want %x", serverState.Version, version)
		}
		record, proof, err := deriveSequenceSecrets(clientState)
		if err != nil {
			t.Fatal(err)
		}
		wantKey, err := serverState.ExportKeyingMaterial(vettedSequenceKeyLabel, nil, 32)
		if err != nil {
			t.Fatal(err)
		}
		wantProof, err := serverState.ExportKeyingMaterial(vettedSequenceProofLabel, nil, 32)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(proof, wantProof) {
			t.Fatalf("version %x: identity proof %x, the peer exports %x", version, proof, wantProof)
		}
		wire, err := record.Seal([]byte("exported"))
		if err != nil {
			t.Fatal(err)
		}
		if opened, err := vettedAes256Gcm(t, wantKey).Open(nil, wire[:12], wire[12:], nil); err != nil || string(opened) != "exported" {
			t.Fatalf("version %x: the peer's exported key does not open the record: %v", version, err)
		}
	}
}
