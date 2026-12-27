package connect

// The QUIC Initial keys and packet opening of ip_sni_quic.go against two vetted
// implementations: the Initials quic-go's own client sends, and a plain
// composition of golang.org/x/crypto/hkdf and crypto/cipher that protects and
// opens Initials as RFC 9001 5 and RFC 9369 3 say, with quic-go's quicvarint
// for the lengths. The reserved bits of an opened packet are left out on both
// sides: an endpoint refuses a packet that sets them, the sniffer only reads
// its hello.

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"golang.org/x/crypto/cryptobyte"
	"golang.org/x/crypto/hkdf"

	"github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/quicvarint"
)

// One QUIC version's Initial constants, as remembered, checked against quic-go:
// its client's Initials open with them.
type vettedQuicVersion struct {
	version  uint32
	typeBits byte
	saltHex  string
	keyLabel string
	ivLabel  string
	hpLabel  string
	// the client_initial_secret of connection id 8394c8f03e515708, from
	// quic-go's initial_aead_test.go
	rfcClientSecretHex string
}

var vettedQuicVersions = []*vettedQuicVersion{
	{
		version:            0x00000001,
		typeBits:           0b00,
		saltHex:            "38762cf7f55934b34d179ae6a4c80cadccbb7f0a",
		keyLabel:           "quic key",
		ivLabel:            "quic iv",
		hpLabel:            "quic hp",
		rfcClientSecretHex: "c00cf151ca5be075ed0ebfb5c80323c42d6b7db67881289af4008f1f6c357aea",
	},
	{
		version:            0x6b3343cf,
		typeBits:           0b01,
		saltHex:            "0dede3def700a6db819381be6e269dcbf9bd2ed9",
		keyLabel:           "quicv2 key",
		ivLabel:            "quicv2 iv",
		hpLabel:            "quicv2 hp",
		rfcClientSecretHex: "14ec9d6eb9fd7af83bf5a668bc17a7e283766aade7ecd0891f70f9ff7f4bf47b",
	},
}

// HKDF-Expand-Label of RFC 8446 7.1 with an empty context.
func vettedQuicExpandLabel(secret []byte, label string, byteCount int) ([]byte, error) {
	var info cryptobyte.Builder
	info.AddUint16(uint16(byteCount))
	info.AddUint8LengthPrefixed(func(b *cryptobyte.Builder) {
		b.AddBytes([]byte("tls13 " + label))
	})
	info.AddUint8LengthPrefixed(func(b *cryptobyte.Builder) {})
	infoBytes, err := info.Bytes()
	if err != nil {
		return nil, err
	}
	expanded := make([]byte, byteCount)
	_, err = io.ReadFull(hkdf.Expand(sha256.New, secret, infoBytes), expanded)
	return expanded, err
}

type vettedQuicKeys struct {
	clientSecret []byte
	key          []byte
	iv           []byte
	hp           []byte
}

func (self *vettedQuicVersion) clientKeys(t testing.TB, dcid []byte) *vettedQuicKeys {
	t.Helper()
	expand := func(secret []byte, label string, byteCount int) []byte {
		expanded, err := vettedQuicExpandLabel(secret, label, byteCount)
		if err != nil {
			t.Fatal(err)
		}
		return expanded
	}
	initialSecret := hkdf.Extract(sha256.New, dcid, vettedHex(t, self.saltHex))
	clientSecret := expand(initialSecret, "client in", 32)
	return &vettedQuicKeys{
		clientSecret: clientSecret,
		key:          expand(clientSecret, self.keyLabel, 16),
		iv:           expand(clientSecret, self.ivLabel, 12),
		hp:           expand(clientSecret, self.hpLabel, 16),
	}
}

func (self *vettedQuicKeys) aead(t testing.TB) cipher.AEAD {
	t.Helper()
	block, err := aes.NewCipher(self.key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	return aead
}

// RFC 9001 5.4.1 and 5.4.3: the mask of a header protection sample.
func (self *vettedQuicKeys) mask(t testing.TB, sample []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(self.hp)
	if err != nil {
		t.Fatal(err)
	}
	mask := make([]byte, aes.BlockSize)
	block.Encrypt(mask, sample)
	return mask
}

// RFC 9001 5.3: the iv xor the packet number, right aligned.
func (self *vettedQuicKeys) nonce(packetNumber uint32) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint32(nonce[8:], packetNumber)
	for i := range nonce {
		nonce[i] ^= self.iv[i]
	}
	return nonce
}

// One client Initial (RFC 9000 17.2.2), with every length its header can give.
type vettedQuicInitial struct {
	version *vettedQuicVersion
	dcid    []byte
	scid    []byte
	token   []byte
	// the connection id the keys derive from
	keyDcid      []byte
	packetNumber uint32
	// 1 to 4
	packetNumberByteCount int
	// 1, 2, 4 or 8, the size of the two length varints
	tokenLengthByteCount int
	lengthByteCount      int
	payload              []byte
}

func (self *vettedQuicInitial) seal(t testing.TB) []byte {
	t.Helper()
	first := 0xc0 | self.version.typeBits<<4 | byte(self.packetNumberByteCount-1)
	packet := binary.BigEndian.AppendUint32([]byte{first}, self.version.version)
	packet = append(append(packet, byte(len(self.dcid))), self.dcid...)
	packet = append(append(packet, byte(len(self.scid))), self.scid...)
	packet = append(quicvarint.AppendWithLen(packet, uint64(len(self.token)), self.tokenLengthByteCount), self.token...)
	packet = quicvarint.AppendWithLen(packet, uint64(self.packetNumberByteCount+len(self.payload)+16), self.lengthByteCount)
	packetNumberOffset := len(packet)
	packetNumber := binary.BigEndian.AppendUint32(nil, self.packetNumber)
	packet = append(packet, packetNumber[4-self.packetNumberByteCount:]...)

	keys := self.version.clientKeys(t, self.keyDcid)
	packet = keys.aead(t).Seal(packet, keys.nonce(self.packetNumber), self.payload, packet)
	mask := keys.mask(t, packet[packetNumberOffset+4:packetNumberOffset+4+16])
	packet[0] ^= mask[0] & 0x0f
	for i := range self.packetNumberByteCount {
		packet[packetNumberOffset+i] ^= mask[1+i]
	}
	return packet
}

// What opening the Initial a datagram starts with gives.
type vettedQuicOpened struct {
	dcid []byte
	// where the packet ends in the datagram
	end    int
	frames []byte
}

// Opens with the keys of keyDcid, or of the packet's own destination id when
// nil. Nil for anything that is not such a packet.
func vettedQuicOpen(t testing.TB, datagram []byte, keyDcid []byte) *vettedQuicOpened {
	t.Helper()
	rest := cryptobyte.String(datagram)
	var first uint8
	var versionNumber uint32
	var dcid, scid cryptobyte.String
	if !rest.ReadUint8(&first) || !rest.ReadUint32(&versionNumber) ||
		!rest.ReadUint8LengthPrefixed(&dcid) || !rest.ReadUint8LengthPrefixed(&scid) ||
		20 < len(dcid) || 20 < len(scid) {
		return nil
	}
	versionIndex := slices.IndexFunc(vettedQuicVersions, func(version *vettedQuicVersion) bool {
		return version.version == versionNumber
	})
	if versionIndex < 0 || first>>4 != 0b1100|vettedQuicVersions[versionIndex].typeBits {
		return nil
	}
	readLength := func() (int, bool) {
		length, n, err := quicvarint.Parse(rest)
		if err != nil || !rest.Skip(n) || uint64(len(rest)) < length {
			return 0, false
		}
		return int(length), true
	}
	tokenByteCount, ok := readLength()
	if !ok || !rest.Skip(tokenByteCount) {
		return nil
	}
	length, ok := readLength()
	if !ok || length < 4+16 {
		return nil
	}
	packetNumberOffset := len(datagram) - len(rest)
	packet := slices.Clone(datagram[:packetNumberOffset+length])

	if keyDcid == nil {
		keyDcid = dcid
	}
	keys := vettedQuicVersions[versionIndex].clientKeys(t, keyDcid)
	mask := keys.mask(t, packet[packetNumberOffset+4:packetNumberOffset+4+16])
	packet[0] ^= mask[0] & 0x0f
	packetNumberByteCount := int(packet[0]&0x03) + 1
	var packetNumber uint32
	for i := range packetNumberByteCount {
		packet[packetNumberOffset+i] ^= mask[1+i]
		packetNumber = packetNumber<<8 | uint32(packet[packetNumberOffset+i])
	}
	headerByteCount := packetNumberOffset + packetNumberByteCount
	frames, err := keys.aead(t).Open(nil, keys.nonce(packetNumber), packet[headerByteCount:], packet[:headerByteCount])
	if err != nil {
		return nil
	}
	return &vettedQuicOpened{
		dcid:   dcid,
		end:    len(packet),
		frames: frames,
	}
}

// The same, as the sniffer opens one.
func openQuicInitialForParity(t testing.TB, datagram []byte, keyDcid []byte) *vettedQuicOpened {
	t.Helper()
	before := slices.Clone(datagram)
	header, ok := parseQuicInitialHeader(datagram)
	if !ok {
		return nil
	}
	if keyDcid == nil {
		keyDcid = header.dcid
	}
	keys, err := newQuicClientInitialKeys(header.version, keyDcid)
	if err != nil {
		t.Fatal(err)
	}
	frames, ok := openQuicInitial(keys, datagram, header, make([]byte, header.end))
	if !bytes.Equal(before, datagram) {
		t.Fatal("opening an initial wrote the datagram")
	}
	if !ok {
		return nil
	}
	return &vettedQuicOpened{
		dcid:   header.dcid,
		end:    header.end,
		frames: frames,
	}
}

func assertQuicOpenedParity(t testing.TB, description string, datagram []byte, keyDcid []byte) *vettedQuicOpened {
	t.Helper()
	got := openQuicInitialForParity(t, datagram, keyDcid)
	want := vettedQuicOpen(t, datagram, keyDcid)
	if (got == nil) != (want == nil) {
		t.Fatalf("%s: opened %t, the reference %t\ndatagram %x\nkey dcid %x", description, got != nil, want != nil, datagram, keyDcid)
	}
	if got != nil && (!bytes.Equal(got.dcid, want.dcid) || got.end != want.end || !bytes.Equal(got.frames, want.frames)) {
		t.Fatalf("%s: opened to %x (end %d), the reference to %x (end %d)\ndatagram %x", description, got.frames, got.end, want.frames, want.end, datagram)
	}
	return got
}

func TestQuicInitialSecretsMatchVettedHkdf(t *testing.T) {
	parityRand := newVettedParityRand(t)
	rfcDcid := vettedHex(t, "8394c8f03e515708")
	for _, version := range vettedQuicVersions {
		if rfcKeys := version.clientKeys(t, rfcDcid); !bytes.Equal(rfcKeys.clientSecret, vettedHex(t, version.rfcClientSecretHex)) {
			t.Fatalf("version %x: the reference derives client secret %x for the rfc's connection id", version.version, rfcKeys.clientSecret)
		}
		initialVersion := quicInitialVersionOf(0xc0|version.typeBits<<4, version.version)
		if initialVersion == nil {
			t.Fatalf("version %x is unknown", version.version)
		}
		dcids := [][]byte{rfcDcid}
		for byteCount := range 21 {
			dcids = append(dcids, make([]byte, byteCount), bytes.Repeat([]byte{0xff}, byteCount))
			for range 20 {
				dcids = append(dcids, parityRand.bytes(byteCount))
			}
		}
		for _, dcid := range dcids {
			key, iv, hp, err := quicClientInitialSecrets(initialVersion, dcid)
			if err != nil {
				t.Fatal(err)
			}
			want := version.clientKeys(t, dcid)
			if !bytes.Equal(key, want.key) || !bytes.Equal(iv, want.iv) || !bytes.Equal(hp, want.hp) {
				t.Fatalf("version %x, connection id %x: key %x iv %x hp %x, want %x %x %x",
					version.version, dcid, key, iv, hp, want.key, want.iv, want.hp)
			}
		}
	}
	// the label expansion at every length hkdf-sha256 can give, and past it
	for _, byteCount := range []int{0, 1, 12, 16, 31, 32, 33, 64, 255, 256, 255 * 32, 255*32 + 1} {
		secret := parityRand.bytes(32)
		label := string(parityRand.bytes(parityRand.IntN(20)))
		got, err := quicHkdfExpandLabel(secret, label, byteCount)
		want, wantErr := vettedQuicExpandLabel(secret, label, byteCount)
		if (err == nil) != (wantErr == nil) || err == nil && !bytes.Equal(got, want) {
			t.Fatalf("expanding %x with label %x to %d bytes: %x, %v; want %x, %v", secret, label, byteCount, got, err, want, wantErr)
		}
	}
}

func TestQuicVarintMatchesQuicGo(t *testing.T) {
	parityRand := newVettedParityRand(t)
	encodings := [][]byte{nil, {}}
	for first := range 256 {
		encodings = append(encodings, []byte{byte(first)})
	}
	for _, value := range []uint64{0, 1, 63, 64, 16383, 16384, 1<<30 - 1, 1 << 30, 1<<62 - 1} {
		encodings = append(encodings, quicvarint.Append(nil, value))
		encodings = append(encodings, quicvarint.AppendWithLen(nil, value, 8))
	}
	for range 4000 {
		encodings = append(encodings, parityRand.bytes(parityRand.IntN(12)))
	}
	for _, encoding := range encodings {
		value, n, ok := quicVarint(encoding)
		wantValue, wantN, err := quicvarint.Parse(encoding)
		if ok != (err == nil) || ok && (value != wantValue || n != wantN) {
			t.Fatalf("varint %x reads %d (%d bytes, %t), quic-go reads %d (%d bytes, %v)", encoding, value, n, ok, wantValue, wantN, err)
		}
	}
}

// Random Initials the reference protects open to their frames, and each with one
// random change opens, or is refused, as the reference decides.
func TestQuicInitialOpenMatchesVettedAead(t *testing.T) {
	parityRand := newVettedParityRand(t)
	lengthByteCounts := func(value int) int {
		byteCounts := []int{1, 2, 4, 8}
		minIndex := slices.Index(byteCounts, quicvarint.Len(uint64(value)))
		return byteCounts[minIndex+parityRand.IntN(len(byteCounts)-minIndex)]
	}
	packetNumbers := []uint32{0, 1, 0xff, 0x100, 0xffff, 0x10000, 0xffffff, 0x1000000, 0xffffffff}
	openCount, refuseCount := 0, 0
	for range 1500 {
		initial := &vettedQuicInitial{
			version:               vettedQuicVersions[parityRand.IntN(len(vettedQuicVersions))],
			dcid:                  parityRand.bytes(parityRand.IntN(21)),
			scid:                  parityRand.bytes(parityRand.IntN(21)),
			packetNumber:          packetNumbers[parityRand.IntN(len(packetNumbers))],
			packetNumberByteCount: 1 + parityRand.IntN(4),
		}
		if parityRand.IntN(2) == 0 {
			initial.packetNumber = parityRand.Uint32()
		}
		// only the bytes sent are the packet number the keys saw
		initial.packetNumber &= uint32(1<<(8*initial.packetNumberByteCount) - 1)
		if parityRand.IntN(3) == 0 {
			initial.token = parityRand.bytes(parityRand.IntN(300))
		}
		// the sample needs 4 bytes of packet number and payload before it
		minPayloadByteCount := 4 - initial.packetNumberByteCount
		initial.payload = parityRand.bytes(minPayloadByteCount)
		if parityRand.IntN(8) != 0 {
			initial.payload = parityRand.bytes(minPayloadByteCount + parityRand.IntN(1300))
		}
		initial.tokenLengthByteCount = lengthByteCounts(len(initial.token))
		initial.lengthByteCount = lengthByteCounts(initial.packetNumberByteCount + len(initial.payload) + 16)
		initial.keyDcid = initial.dcid
		var keyDcid []byte
		if parityRand.IntN(4) == 0 {
			keyDcid = parityRand.bytes(8)
			initial.keyDcid = keyDcid
		}
		packet := initial.seal(t)
		// what follows in the datagram is another packet's
		datagram := slices.Concat(packet, parityRand.bytes(parityRand.IntN(3)*20))
		opened := assertQuicOpenedParity(t, "a protected initial", datagram, keyDcid)
		if opened == nil || opened.end != len(packet) || !bytes.Equal(opened.frames, initial.payload) {
			t.Fatalf("an initial did not open to its frames: %x", datagram)
		}
		openCount += 1

		changed := slices.Clone(datagram)
		var description string
		switch parityRand.IntN(8) {
		case 0:
			description = "a changed bit"
			changed = parityRand.flipBit(changed)
		case 1:
			description = "a truncated datagram"
			changed = changed[:parityRand.IntN(len(packet))]
		case 2:
			description = "another first byte"
			changed[0] = byte(parityRand.Uint32())
		case 3:
			description = "another version"
			versionNumbers := []uint32{0, 1, 2, 0x6b3343cf, 0xff00001d, 0x1a2a3a4a, parityRand.Uint32()}
			binary.BigEndian.PutUint32(changed[1:5], versionNumbers[parityRand.IntN(len(versionNumbers))])
		case 4:
			description = "another connection id length"
			changed[5] = byte(parityRand.IntN(256))
		case 5:
			description = "keys of another connection id"
			keyDcid = parityRand.bytes(1 + parityRand.IntN(20))
		case 6:
			description = "another length"
			lengthOffset := len(packet) - 16 - len(initial.payload) - initial.packetNumberByteCount - initial.lengthByteCount
			length := initial.packetNumberByteCount + len(initial.payload) + 16 + parityRand.IntN(41) - 20
			copy(changed[lengthOffset:], quicvarint.AppendWithLen(nil, uint64(max(0, length))%(1<<(8*initial.lengthByteCount-2)), initial.lengthByteCount))
		case 7:
			description = "random bytes"
			changed = append(changed[:5], parityRand.bytes(parityRand.IntN(200))...)
		}
		if assertQuicOpenedParity(t, description, changed, keyDcid) == nil {
			refuseCount += 1
		} else {
			openCount += 1
		}
	}
	if openCount < 1500 || refuseCount < 1000 {
		t.Fatalf("%d opened and %d refused do not exercise both", openCount, refuseCount)
	}
	for byteCount := range 64 {
		assertQuicOpenedParity(t, "zeros", make([]byte, byteCount), nil)
		assertQuicOpenedParity(t, "ones", bytes.Repeat([]byte{0xff}, byteCount), nil)
	}
}

// The CRYPTO stream of a client's Initials: RFC 9000 19's frames, read with
// quic-go's quicvarint.
type vettedQuicCryptoStream struct {
	data     []byte
	received []bool
}

func (self *vettedQuicCryptoStream) add(t testing.TB, frames []byte) {
	t.Helper()
	for 0 < len(frames) {
		frameType := frames[0]
		frames = frames[1:]
		readVarint := func() int {
			value, n, err := quicvarint.Parse(frames)
			if err != nil {
				t.Fatal(err)
			}
			frames = frames[n:]
			return int(value)
		}
		switch frameType {
		case 0x00, 0x01:
			// PADDING and PING
		case 0x06:
			offset := readVarint()
			byteCount := readVarint()
			if missing := offset + byteCount - len(self.data); 0 < missing {
				self.data = append(self.data, make([]byte, missing)...)
				self.received = append(self.received, make([]bool, missing)...)
			}
			for i, b := range frames[:byteCount] {
				self.data[offset+i] = b
				self.received[offset+i] = true
			}
			frames = frames[byteCount:]
		default:
			t.Fatalf("quic-go's client sent frame type %x in its first flight", frameType)
		}
	}
}

// The ClientHello once every byte of it is there.
func (self *vettedQuicCryptoStream) clientHello() []byte {
	if len(self.data) < 4 {
		return nil
	}
	byteCount := 4 + int(binary.BigEndian.Uint32(self.data)&0xffffff)
	if len(self.data) < byteCount || slices.Contains(self.received[:byteCount], false) {
		return nil
	}
	return self.data[:byteCount]
}

// The server name crypto/tls reads from a ClientHello.
func vettedClientHelloServerName(t testing.TB, hello []byte) string {
	t.Helper()
	var serverName string
	read := false
	errRead := errors.New("the hello was read")
	conn := tls.QUICServer(&tls.QUICConfig{
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			GetConfigForClient: func(info *tls.ClientHelloInfo) (*tls.Config, error) {
				serverName = info.ServerName
				read = true
				return nil, errRead
			},
		},
	})
	defer conn.Close()
	conn.SetTransportParameters([]byte{})
	if err := conn.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := conn.HandleData(tls.QUICEncryptionLevelInitial, hello); !read {
		t.Fatalf("crypto/tls does not read the hello: %v", err)
	}
	return serverName
}

// The datagrams quic-go's client sends a peer that never answers, until they
// hold its whole ClientHello, and that hello.
func vettedQuicGoFirstFlight(t testing.TB, version quic.Version, tlsConfig *tls.Config, connectionIdByteCount int) ([][]byte, []byte) {
	t.Helper()
	listen := func() *net.UDPConn {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	peer := listen()
	defer peer.Close()
	clientConn := listen()
	defer clientConn.Close()
	transport := &quic.Transport{
		Conn:               clientConn,
		ConnectionIDLength: connectionIdByteCount,
	}
	defer transport.Close()
	ctx, cancel := context.WithCancel(context.Background())
	dialDone := make(chan struct{})
	go func() {
		defer close(dialDone)
		transport.Dial(ctx, peer.LocalAddr(), tlsConfig, &quic.Config{
			Versions: []quic.Version{version},
		})
	}()
	defer func() {
		cancel()
		<-dialDone
	}()

	datagrams := [][]byte{}
	stream := &vettedQuicCryptoStream{}
	var firstDcid []byte
	peer.SetReadDeadline(time.Now().Add(30 * time.Second))
	buffer := make([]byte, 64*1024)
	for {
		n, _, err := peer.ReadFromUDP(buffer)
		if err != nil {
			t.Fatal(err)
		}
		datagram := slices.Clone(buffer[:n])
		datagrams = append(datagrams, datagram)
		opened := vettedQuicOpen(t, datagram, nil)
		if opened == nil {
			t.Fatalf("the reference does not open quic-go's initial %x", datagram)
		}
		if firstDcid == nil {
			firstDcid = opened.dcid
		} else if !bytes.Equal(firstDcid, opened.dcid) {
			t.Fatal("quic-go changed its connection id with no answer")
		}
		stream.add(t, opened.frames)
		if hello := stream.clientHello(); hello != nil {
			return datagrams, hello
		}
	}
}

// Every Initial of quic-go's client opens here to the frames the reference
// reads, and the sniffer names the flow as crypto/tls reads the hello.
func TestQuicGoClientInitialsOpen(t *testing.T) {
	parityRand := newVettedParityRand(t)
	severalDatagrams := false
	for i := range 24 {
		version := []quic.Version{quic.Version1, quic.Version2}[i%2]
		tlsConfig := &tls.Config{
			ServerName: fmt.Sprintf("h%x.quic.parity.example", parityRand.bytes(1+parityRand.IntN(20))),
			NextProtos: []string{"h3"},
		}
		wantName := tlsConfig.ServerName
		switch i / 2 % 3 {
		case 1:
			// one datagram without the post-quantum key share
			tlsConfig.CurvePreferences = []tls.CurveID{tls.X25519}
		case 2:
			// an address is not named in the hello
			if i < 12 {
				tlsConfig.ServerName = "192.0.2.7"
				wantName = ""
			}
		}
		datagrams, hello := vettedQuicGoFirstFlight(t, version, tlsConfig, 4+parityRand.IntN(17))
		severalDatagrams = severalDatagrams || 1 < len(datagrams)
		if name := vettedClientHelloServerName(t, hello); name != wantName {
			t.Fatalf("crypto/tls reads %q from quic-go's hello for %q", name, wantName)
		}

		names := []string{}
		sniffer := newSniSniffer(DefaultSniSettings, nil, func(_ netip.Addr, serverName string) {
			names = append(names, serverName)
		})
		for _, datagram := range datagrams {
			if opened := assertQuicOpenedParity(t, "quic-go's initial", datagram, nil); opened == nil {
				t.Fatalf("quic-go's initial does not open: %x", datagram)
			}
			sniffer.observeQuic(tlsSegment{
				flow: sniFlowKey{
					srcAddr: netip.MustParseAddr("192.0.2.10"),
					srcPort: 40000,
					dstAddr: netip.MustParseAddr("198.51.100.20"),
					dstPort: 443,
				},
				payload: datagram,
			})
		}
		wantNames := []string{}
		if wantName != "" {
			wantNames = append(wantNames, wantName)
		}
		if !slices.Equal(names, wantNames) {
			t.Fatalf("version %s: the sniffer records %q, want %q", version, names, wantNames)
		}
	}
	if !severalDatagrams {
		t.Fatal("no hello spanned two initials")
	}
}

// No bit of quic-go's Initial can change: the packet is refused under its own
// connection id, and under the flow's first one, which a client keeps.
func TestQuicGoClientInitialRefusesEveryChangedBit(t *testing.T) {
	for _, version := range []quic.Version{quic.Version1, quic.Version2} {
		datagrams, _ := vettedQuicGoFirstFlight(t, version, &tls.Config{
			ServerName:       "bits.quic.parity.example",
			NextProtos:       []string{"h3"},
			CurvePreferences: []tls.CurveID{tls.X25519},
		}, 8)
		datagram := datagrams[0]
		opened := assertQuicOpenedParity(t, "quic-go's initial", datagram, nil)
		if opened == nil || opened.end != len(datagram) {
			t.Fatal("quic-go's initial does not fill its datagram")
		}
		sniffer := newSniSniffer(DefaultSniSettings, nil, func(netip.Addr, string) {})
		for bitIndex := range 8 * len(datagram) {
			changed := vettedFlipBit(datagram, bitIndex)
			flow := &quicSniFlow{hasFirstDcid: true}
			flow.firstDcidLength = copy(flow.firstDcid[:], opened.dcid)
			if header, ok := parseQuicInitialHeader(changed); ok {
				if _, ok := sniffer.openQuicInitialLocked(flow, changed, header); ok {
					t.Fatalf("version %s: opens with bit %d changed: %x", version, bitIndex, changed)
				}
			}
		}
	}
}
