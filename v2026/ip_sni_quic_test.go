package connect

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Alert 225, owner decision 2026-12-18: an app that does its own DNS and then
// speaks QUIC left its destination address nameless, since the sni capture
// read only TCP/443, so a "*.<base>" local route (or any host rule) missed it.
// These tests drive QUIC client Initials, protected as RFC 9001 and RFC 9369
// specify (checked against their Appendix A vectors), through the sniffer and
// through the real mux send path into a multi client.

// The client Initials of RFC 9001 Appendix A.2 and RFC 9369 Appendix A.2:
// destination connection id 8394c8f03e515708, packet number 2, a ClientHello
// for "example.com" in one CRYPTO frame, padded to a 1200-byte datagram. Both
// carry the same CRYPTO frame.

const quicTestRfc9001ClientInitialCryptoHex = "" +
	"060040f1010000ed0303ebf8fa56f12939b9584a3896472ec40bb863cfd3e868" +
	"04fe3a47f06a2b69484c00000413011302010000c000000010000e00000b6578" +
	"616d706c652e636f6dff01000100000a00080006001d00170018001000070005" +
	"04616c706e000500050100000000003300260024001d00209370b2c9caa47fba" +
	"baf4559fedba753de171fa71f50f1ce15d43e994ec74d748002b000302030400" +
	"0d0010000e0403050306030203080408050806002d00020101001c0002400100" +
	"3900320408ffffffffffffffff05048000ffff07048000ffff08011001048000" +
	"75300901100f088394c8f03e51570806048000ffff"

const quicTestRfc9001ClientInitialHex = "" +
	"c000000001088394c8f03e5157080000449e7b9aec34d1b1c98dd7689fb8ec11" +
	"d242b123dc9bd8bab936b47d92ec356c0bab7df5976d27cd449f63300099f399" +
	"1c260ec4c60d17b31f8429157bb35a1282a643a8d2262cad67500cadb8e7378c" +
	"8eb7539ec4d4905fed1bee1fc8aafba17c750e2c7ace01e6005f80fcb7df6212" +
	"30c83711b39343fa028cea7f7fb5ff89eac2308249a02252155e2347b63d58c5" +
	"457afd84d05dfffdb20392844ae812154682e9cf012f9021a6f0be17ddd0c208" +
	"4dce25ff9b06cde535d0f920a2db1bf362c23e596d11a4f5a6cf3948838a3aec" +
	"4e15daf8500a6ef69ec4e3feb6b1d98e610ac8b7ec3faf6ad760b7bad1db4ba3" +
	"485e8a94dc250ae3fdb41ed15fb6a8e5eba0fc3dd60bc8e30c5c4287e53805db" +
	"059ae0648db2f64264ed5e39be2e20d82df566da8dd5998ccabdae053060ae6c" +
	"7b4378e846d29f37ed7b4ea9ec5d82e7961b7f25a9323851f681d582363aa5f8" +
	"9937f5a67258bf63ad6f1a0b1d96dbd4faddfcefc5266ba6611722395c906556" +
	"be52afe3f565636ad1b17d508b73d8743eeb524be22b3dcbc2c7468d54119c74" +
	"68449a13d8e3b95811a198f3491de3e7fe942b330407abf82a4ed7c1b311663a" +
	"c69890f4157015853d91e923037c227a33cdd5ec281ca3f79c44546b9d90ca00" +
	"f064c99e3dd97911d39fe9c5d0b23a229a234cb36186c4819e8b9c5927726632" +
	"291d6a418211cc2962e20fe47feb3edf330f2c603a9d48c0fcb5699dbfe58964" +
	"25c5bac4aee82e57a85aaf4e2513e4f05796b07ba2ee47d80506f8d2c25e50fd" +
	"14de71e6c418559302f939b0e1abd576f279c4b2e0feb85c1f28ff18f58891ff" +
	"ef132eef2fa09346aee33c28eb130ff28f5b766953334113211996d20011a198" +
	"e3fc433f9f2541010ae17c1bf202580f6047472fb36857fe843b19f5984009dd" +
	"c324044e847a4f4a0ab34f719595de37252d6235365e9b84392b061085349d73" +
	"203a4a13e96f5432ec0fd4a1ee65accdd5e3904df54c1da510b0ff20dcc0c77f" +
	"cb2c0e0eb605cb0504db87632cf3d8b4dae6e705769d1de354270123cb11450e" +
	"fc60ac47683d7b8d0f811365565fd98c4c8eb936bcab8d069fc33bd801b03ade" +
	"a2e1fbc5aa463d08ca19896d2bf59a071b851e6c239052172f296bfb5e724047" +
	"90a2181014f3b94a4e97d117b438130368cc39dbb2d198065ae3986547926cd2" +
	"162f40a29f0c3c8745c0f50fba3852e566d44575c29d39a03f0cda721984b6f4" +
	"40591f355e12d439ff150aab7613499dbd49adabc8676eef023b15b65bfc5ca0" +
	"6948109f23f350db82123535eb8a7433bdabcb909271a6ecbcb58b936a88cd4e" +
	"8f2e6ff5800175f113253d8fa9ca8885c2f552e657dc603f252e1a8e308f76f0" +
	"be79e2fb8f5d5fbbe2e30ecadd220723c8c0aea8078cdfcb3868263ff8f09400" +
	"54da48781893a7e49ad5aff4af300cd804a6b6279ab3ff3afb64491c85194aab" +
	"760d58a606654f9f4400e8b38591356fbf6425aca26dc85244259ff2b19c41b9" +
	"f96f3ca9ec1dde434da7d2d392b905ddf3d1f9af93d1af5950bd493f5aa731b4" +
	"056df31bd267b6b90a079831aaf579be0a39013137aac6d404f518cfd4684064" +
	"7e78bfe706ca4cf5e9c5453e9f7cfd2b8b4c8d169a44e55c88d4a9a7f9474241" +
	"e221af44860018ab0856972e194cd934"

const quicTestRfc9369ClientInitialHex = "" +
	"d76b3343cf088394c8f03e5157080000449ea0c95e82ffe67b6abcdb4298b485" +
	"dd04de806071bf03dceebfa162e75d6c96058bdbfb127cdfcbf903388e99ad04" +
	"9f9a3dd4425ae4d0992cfff18ecf0fdb5a842d09747052f17ac2053d21f57c5d" +
	"250f2c4f0e0202b70785b7946e992e58a59ac52dea6774d4f03b55545243cf1a" +
	"12834e3f249a78d395e0d18f4d766004f1a2674802a747eaa901c3f10cda5500" +
	"cb9122faa9f1df66c392079a1b40f0de1c6054196a11cbea40afb6ef5253cd68" +
	"18f6625efce3b6def6ba7e4b37a40f7732e093daa7d52190935b8da58976ff33" +
	"12ae50b187c1433c0f028edcc4c2838b6a9bfc226ca4b4530e7a4ccee1bfa2a3" +
	"d396ae5a3fb512384b2fdd851f784a65e03f2c4fbe11a53c7777c023462239dd" +
	"6f7521a3f6c7d5dd3ec9b3f233773d4b46d23cc375eb198c63301c21801f6520" +
	"bcfb7966fc49b393f0061d974a2706df8c4a9449f11d7f3d2dcbb90c6b877045" +
	"636e7c0c0fe4eb0f697545460c806910d2c355f1d253bc9d2452aaa549e27a1f" +
	"ac7cf4ed77f322e8fa894b6a83810a34b361901751a6f5eb65a0326e07de7c12" +
	"16ccce2d0193f958bb3850a833f7ae432b65bc5a53975c155aa4bcb4f7b2c4e5" +
	"4df16efaf6ddea94e2c50b4cd1dfe06017e0e9d02900cffe1935e0491d77ffb4" +
	"fdf85290fdd893d577b1131a610ef6a5c32b2ee0293617a37cbb08b847741c3b" +
	"8017c25ca9052ca1079d8b78aebd47876d330a30f6a8c6d61dd1ab5589329de7" +
	"14d19d61370f8149748c72f132f0fc99f34d766c6938597040d8f9e2bb522ff9" +
	"9c63a344d6a2ae8aa8e51b7b90a4a806105fcbca31506c446151adfeceb51b91" +
	"abfe43960977c87471cf9ad4074d30e10d6a7f03c63bd5d4317f68ff325ba3bd" +
	"80bf4dc8b52a0ba031758022eb025cdd770b44d6d6cf0670f4e990b22347a7db" +
	"848265e3e5eb72dfe8299ad7481a408322cac55786e52f633b2fb6b614eaed18" +
	"d703dd84045a274ae8bfa73379661388d6991fe39b0d93debb41700b41f90a15" +
	"c4d526250235ddcd6776fc77bc97e7a417ebcb31600d01e57f32162a8560cacc" +
	"7e27a096d37a1a86952ec71bd89a3e9a30a2a26162984d7740f81193e8238e61" +
	"f6b5b984d4d3dfa033c1bb7e4f0037febf406d91c0dccf32acf423cfa1e70710" +
	"10d3f270121b493ce85054ef58bada42310138fe081adb04e2bd901f2f13458b" +
	"3d6758158197107c14ebb193230cd1157380aa79cae1374a7c1e5bbcb80ee23e" +
	"06ebfde206bfb0fcbc0edc4ebec309661bdd908d532eb0c6adc38b7ca7331dce" +
	"8dfce39ab71e7c32d318d136b6100671a1ae6a6600e3899f31f0eed19e3417d1" +
	"34b90c9058f8632c798d4490da4987307cba922d61c39805d072b589bd52fdf1" +
	"e86215c2d54e6670e07383a27bbffb5addf47d66aa85a0c6f9f32e59d85a44dd" +
	"5d3b22dc2be80919b490437ae4f36a0ae55edf1d0b5cb4e9a3ecabee93dfc6e3" +
	"8d209d0fa6536d27a5d6fbb17641cde27525d61093f1b28072d111b2b4ae5f89" +
	"d5974ee12e5cf7d5da4d6a31123041f33e61407e76cffcdcfd7e19ba58cf4b53" +
	"6f4c4938ae79324dc402894b44faf8afbab35282ab659d13c93f70412e85cb19" +
	"9a37ddec600545473cfb5a05e08d0b209973b2172b4d21fb69745a262ccde96b" +
	"a18b2faa745b6fe189cf772a9f84cbfc"

// the RFC vectors' destination connection id
var quicTestRfcDcid = []byte{0x83, 0x94, 0xc8, 0xf0, 0x3e, 0x51, 0x57, 0x08}

// a synthetic client-chosen destination connection id
var quicTestDcid = []byte{0x51, 0x55, 0x49, 0x43, 0x53, 0x4e, 0x49, 0x01}

func quicTestHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Appends a QUIC variable-length integer in its shortest form.
func quicTestAppendVarint(b []byte, value uint64) []byte {
	switch {
	case value < 1<<6:
		return append(b, byte(value))
	case value < 1<<14:
		return append(b, 0x40|byte(value>>8), byte(value))
	case value < 1<<30:
		return append(b, 0x80|byte(value>>24), byte(value>>16), byte(value>>8), byte(value))
	default:
		return append(b, 0xc0|byte(value>>56), byte(value>>48), byte(value>>40), byte(value>>32),
			byte(value>>24), byte(value>>16), byte(value>>8), byte(value))
	}
}

func quicTestCryptoFrame(offset int, data []byte) []byte {
	frame := []byte{quicFrameTypeCrypto}
	frame = quicTestAppendVarint(frame, uint64(offset))
	frame = quicTestAppendVarint(frame, uint64(len(data)))
	return append(frame, data...)
}

// The ClientHello as QUIC's CRYPTO frames carry it: the handshake message with
// no record layer.
func quicTestClientHello(sni string) []byte {
	return buildClientHello(sni)[5:]
}

// A ClientHello of about the size of a post-quantum one (1.7 KiB), which spans
// two Initials: server_name first, then a padding extension.
func quicTestLargeClientHello(sni string) []byte {
	padding := make([]byte, 1600)
	paddingExtension := []byte{0x00, 0x15, byte(len(padding) >> 8), byte(len(padding))}
	paddingExtension = append(paddingExtension, padding...)
	return buildClientHelloWithExtraExtensions(sni, paddingExtension)[5:]
}

// Protects frames as a client Initial of version to dcid, with a 4-byte packet
// number and PADDING frames to fill a 1200-byte datagram, as RFC 9001 5 (and RFC
// 9369 3) specify. The keys are those of keyDcid, which a client keeps after the
// server's Initial changes the dcid it sends to. Independent of the sniffer's
// opening of a packet; TestQuicTestInitialMatchesRfcClientInitials checks it
// against the RFC vectors.
func quicTestInitialWithKeys(t testing.TB, version uint32, dcid []byte, keyDcid []byte, packetNumber uint32, frames []byte) []byte {
	t.Helper()
	var initialVersion *quicInitialVersion
	for i := range quicInitialVersions {
		if quicInitialVersions[i].version == version {
			initialVersion = &quicInitialVersions[i]
		}
	}
	if initialVersion == nil {
		t.Fatalf("no quic version %x", version)
	}
	header := []byte{0xc0 | initialVersion.initialTypeBits<<4 | 0x03}
	header = append(header, byte(version>>24), byte(version>>16), byte(version>>8), byte(version))
	header = append(header, byte(len(dcid)))
	header = append(header, dcid...)
	// no source connection id, no token
	header = append(header, 0x00, 0x00)
	// the 2-byte length and the 4-byte packet number follow
	payloadLength := max(len(frames), quicMinClientInitialDatagramLength-(len(header)+2+4)-quicAeadTagLength)
	payload := make([]byte, payloadLength)
	copy(payload, frames)
	length := 4 + payloadLength + quicAeadTagLength
	if 1<<14 <= length {
		t.Fatalf("initial length %d needs a longer varint", length)
	}
	header = append(header, 0x40|byte(length>>8), byte(length))
	packetNumberOffset := len(header)
	header = append(header, byte(packetNumber>>24), byte(packetNumber>>16), byte(packetNumber>>8), byte(packetNumber))

	key, iv, hp, err := quicClientInitialSecrets(initialVersion, keyDcid)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := slices.Clone(iv)
	for i := range 4 {
		nonce[len(nonce)-1-i] ^= byte(packetNumber >> (8 * i))
	}
	packet := aead.Seal(slices.Clone(header), nonce, payload, header)
	headerProtection, err := aes.NewCipher(hp)
	if err != nil {
		t.Fatal(err)
	}
	var mask [aes.BlockSize]byte
	sampleOffset := packetNumberOffset + 4
	headerProtection.Encrypt(mask[:], packet[sampleOffset:sampleOffset+16])
	packet[0] ^= mask[0] & 0x0f
	for i := range 4 {
		packet[packetNumberOffset+i] ^= mask[1+i]
	}
	return packet
}

func quicTestInitial(t testing.TB, version uint32, dcid []byte, packetNumber uint32, frames []byte) []byte {
	t.Helper()
	return quicTestInitialWithKeys(t, version, dcid, dcid, packetNumber, frames)
}

// Wraps a datagram as an IPv4 or IPv6 UDP packet to port 443.
func quicTestUdpPacket(t testing.TB, srcIp string, dstIp string, srcPort int, datagram []byte) []byte {
	t.Helper()
	src := net.ParseIP(srcIp)
	dst := net.ParseIP(dstIp)
	udp := &layers.UDP{
		SrcPort: layers.UDPPort(srcPort),
		DstPort: 443,
	}
	var network gopacket.SerializableLayer
	if src.To4() != nil {
		ip := &layers.IPv4{
			Version:  4,
			TTL:      64,
			SrcIP:    src.To4(),
			DstIP:    dst.To4(),
			Protocol: layers.IPProtocolUDP,
		}
		udp.SetNetworkLayerForChecksum(ip)
		network = ip
	} else {
		ip := &layers.IPv6{
			Version:    6,
			HopLimit:   64,
			SrcIP:      src.To16(),
			DstIP:      dst.To16(),
			NextHeader: layers.IPProtocolUDP,
		}
		udp.SetNetworkLayerForChecksum(ip)
		network = ip
	}
	buffer := gopacket.NewSerializeBuffer()
	err := gopacket.SerializeLayers(
		buffer,
		gopacket.SerializeOptions{ComputeChecksums: true, FixLengths: true},
		network,
		udp,
		gopacket.Payload(datagram),
	)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Clone(buffer.Bytes())
}

// What a sniffer recorded.
type quicTestCapture struct {
	addrs []netip.Addr
	names []string
}

func newQuicTestSniffer(settings *SniSettings) (*sniSniffer, *quicTestCapture) {
	capture := &quicTestCapture{}
	sniffer := newSniSniffer(func() *SniSettings {
		return settings
	}, nil, func(dstAddr netip.Addr, serverName string) {
		capture.addrs = append(capture.addrs, dstAddr)
		capture.names = append(capture.names, serverName)
	})
	return sniffer, capture
}

// Observes a packet as the mux's send path does: peekClaim, then the sniffer for
// a QUIC Initial.
func quicTestObserve(sniffer *sniSniffer, packet []byte) peekResult {
	var segment tlsSegment
	result := peekClaim(packet, &segment)
	if result == peekQuic {
		sniffer.observeQuic(segment)
	}
	return result
}

// A segment for observeQuic directly, past peekClaim's checks.
func quicTestSegment(srcPort int, datagram []byte) tlsSegment {
	return tlsSegment{
		flow: sniFlowKey{
			srcAddr: netip.MustParseAddr("192.0.2.10"),
			srcPort: uint16(srcPort),
			dstAddr: netip.MustParseAddr("198.51.100.20"),
			dstPort: 443,
		},
		payload: datagram,
	}
}

func TestQuicClientInitialSecretsMatchRfc9001(t *testing.T) {
	key, iv, hp, err := quicClientInitialSecrets(quicInitialVersionOf(0xc0, quicVersion1), quicTestRfcDcid)
	if err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, "1f369613dd76d5467730efcbe3b1a22d", hex.EncodeToString(key))
	AssertEqual(t, "fa044b2f42a3fd3b46fb255c", hex.EncodeToString(iv))
	AssertEqual(t, "9f50449e04a0e810283a1e9933adedd2", hex.EncodeToString(hp))
}

func TestQuicClientInitialSecretsMatchRfc9369(t *testing.T) {
	key, iv, hp, err := quicClientInitialSecrets(quicInitialVersionOf(0xd0, quicVersion2), quicTestRfcDcid)
	if err != nil {
		t.Fatal(err)
	}
	AssertEqual(t, "8b1a0bc121284290a29e0971b5cd045d", hex.EncodeToString(key))
	AssertEqual(t, "91f73e2351d8fa91660e909f", hex.EncodeToString(iv))
	AssertEqual(t, "45b95e15235d6f45a6b19cbcb0294ba9", hex.EncodeToString(hp))
}

// The tests' Initial builder protects the RFCs' client Initials exactly as the
// RFCs do, so the Initials it builds for the other tests are real ones.
func TestQuicTestInitialMatchesRfcClientInitials(t *testing.T) {
	crypto := quicTestHex(t, quicTestRfc9001ClientInitialCryptoHex)
	if got, want := quicTestInitial(t, quicVersion1, quicTestRfcDcid, 2, crypto), quicTestHex(t, quicTestRfc9001ClientInitialHex); !bytes.Equal(got, want) {
		t.Fatalf("version 1 initial differs from RFC 9001 A.2:\n got %x\nwant %x", got, want)
	}
	if got, want := quicTestInitial(t, quicVersion2, quicTestRfcDcid, 2, crypto), quicTestHex(t, quicTestRfc9369ClientInitialHex); !bytes.Equal(got, want) {
		t.Fatalf("version 2 initial differs from RFC 9369 A.2:\n got %x\nwant %x", got, want)
	}
}

// RFC 9001 A.2's client Initial names its destination "example.com", and the
// sniffer leaves the packet as it was.
func TestSniSnifferQuicV1ClientInitialFromRfc9001(t *testing.T) {
	sniffer, capture := newQuicTestSniffer(DefaultSniSettings())
	packet := quicTestUdpPacket(t, "192.0.2.10", "198.51.100.20", 40000, quicTestHex(t, quicTestRfc9001ClientInitialHex))
	before := slices.Clone(packet)
	AssertEqual(t, peekQuic, quicTestObserve(sniffer, packet))
	AssertEqual(t, []string{"example.com"}, capture.names)
	AssertEqual(t, []netip.Addr{netip.MustParseAddr("198.51.100.20")}, capture.addrs)
	if !bytes.Equal(before, packet) {
		t.Fatal("the sniffer wrote the packet")
	}
}

func TestSniSnifferQuicV2ClientInitialFromRfc9369(t *testing.T) {
	sniffer, capture := newQuicTestSniffer(DefaultSniSettings())
	packet := quicTestUdpPacket(t, "2001:db8::10", "2001:db8::20", 40000, quicTestHex(t, quicTestRfc9369ClientInitialHex))
	before := slices.Clone(packet)
	AssertEqual(t, peekQuic, quicTestObserve(sniffer, packet))
	AssertEqual(t, []string{"example.com"}, capture.names)
	AssertEqual(t, []netip.Addr{netip.MustParseAddr("2001:db8::20")}, capture.addrs)
	if !bytes.Equal(before, packet) {
		t.Fatal("the sniffer wrote the packet")
	}
}

// A multi client with a "*.split.example" local route, fed by the mux's send
// path and reading the mux's reverse index, as a device wires them (sdk
// DeviceLocal: SetUpstreamBatchClient, SetServerNameLookup).
func newQuicTestLocalRoute(t *testing.T, ctx context.Context) (*UpgradeMux, *RemoteUserNatMultiClient) {
	multiClient := newLearnedNameTestMultiClient(ctx)
	mux := newLearnedNameTestMux(t, ctx)
	mux.SetUpstreamBatchClient(multiClient)
	multiClient.SetServerNameLookup(mux)
	multiClient.SetBlockActionOverrides([]*BlockActionOverride{{
		OverrideId:    NewId(),
		Hosts:         []string{"*.split.example"},
		RouteOverride: &RouteOverride{Local: true},
	}})
	return mux, multiClient
}

// The root cause of alert 225: an app that resolved the name itself opens QUIC
// to the address, and the version 1 Initial's server name must take the
// "*.<base>" local route. Before the fix the sni capture read only TCP/443, the
// address had no name, and the packet went remote.
func TestUpgradeMuxQuicV1InitialTakesWildcardLocalRoute(t *testing.T) {
	for _, ipVersion := range []int{4, 6} {
		func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			mux, multiClient := newQuicTestLocalRoute(t, ctx)
			defer multiClient.Close()
			defer mux.Close()

			destination := "203.0.113.10"
			if ipVersion == 6 {
				destination = "2001:db8::10"
			}
			initial := quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, quicTestClientHello("media.split.example")))
			mux.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, quicTestUdpPacket(t, testBlockActionSourceIp(ipVersion), destination, 40000, initial), 0)

			if !slices.Contains(mux.ServerNames(destination), "media.split.example") {
				t.Fatalf("ipv%d: ServerNames(%s) = %v, want media.split.example", ipVersion, destination, mux.ServerNames(destination))
			}
			AssertEqual(t, int64(1), multiClient.PacketStats().LocalEgressPacketCount)
		}()
	}
}

func TestUpgradeMuxQuicV2InitialTakesWildcardLocalRoute(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mux, multiClient := newQuicTestLocalRoute(t, ctx)
	defer multiClient.Close()
	defer mux.Close()

	initial := quicTestInitial(t, quicVersion2, quicTestDcid, 0, quicTestCryptoFrame(0, quicTestClientHello("media.split.example")))
	mux.SendPacket(SourceId(NewId()), protocol.ProvideMode_Network, quicTestUdpPacket(t, testBlockActionSourceIp(4), "203.0.113.10", 40000, initial), 0)

	AssertEqual(t, int64(1), multiClient.PacketStats().LocalEgressPacketCount)
}

// The batch send path (exact-flow groups, onSendGroup) names the destination
// the same way.
func TestUpgradeMuxQuicInitialBatchTakesWildcardLocalRoute(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mux, multiClient := newQuicTestLocalRoute(t, ctx)
	defer multiClient.Close()
	defer mux.Close()

	initial := quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, quicTestClientHello("media.split.example")))
	packets := [][]byte{quicTestUdpPacket(t, testBlockActionSourceIp(4), "203.0.113.10", 40000, initial)}
	mux.SendPacketBatch(SourceId(NewId()), protocol.ProvideMode_Network, packets, 0)

	if !slices.Contains(mux.ServerNames("203.0.113.10"), "media.split.example") {
		t.Fatalf("ServerNames = %v, want media.split.example", mux.ServerNames("203.0.113.10"))
	}
	AssertEqual(t, int64(1), multiClient.PacketStats().LocalEgressPacketCount)
}

// A ClientHello that spans two Initials names the destination when the second
// arrives. The first passes through unheld and is decided without a name; the
// second is re-decided by the learned name, as for a TCP SNI
// (TestBlockActionWildcardLocalRouteTakesNameLearnedAfterDecision).
func TestUpgradeMuxQuicClientHelloAcrossTwoInitialsTakesLocalRoute(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mux, multiClient := newQuicTestLocalRoute(t, ctx)
	defer multiClient.Close()
	defer mux.Close()

	hello := quicTestLargeClientHello("media.split.example")
	cut := 1000
	first := quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, hello[:cut]))
	second := quicTestInitial(t, quicVersion1, quicTestDcid, 1, quicTestCryptoFrame(cut, hello[cut:]))
	source := SourceId(NewId())

	mux.SendPacket(source, protocol.ProvideMode_Network, quicTestUdpPacket(t, testBlockActionSourceIp(4), "203.0.113.10", 40000, first), 0)
	AssertEqual(t, 0, len(mux.ServerNames("203.0.113.10")))
	AssertEqual(t, int64(0), multiClient.PacketStats().LocalEgressPacketCount)

	mux.SendPacket(source, protocol.ProvideMode_Network, quicTestUdpPacket(t, testBlockActionSourceIp(4), "203.0.113.10", 40000, second), 0)
	AssertEqual(t, []string{"media.split.example"}, mux.ServerNames("203.0.113.10"))
	AssertEqual(t, int64(1), multiClient.PacketStats().LocalEgressPacketCount)
}

// A QUIC Initial is observed, never claimed: the mux passes it to its upstream
// unchanged.
func TestUpgradeMuxQuicInitialPassesThrough(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := &ipMuxRecorder{}
	mux, err := NewUpgradeMux(ctx, TransferPath{}, protocol.ProvideMode_Network, 0, rec.receive, DefaultUpgradeMuxSettings(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mux.Close()
	mux.SetUpstream(rec.upstream)

	packet := quicTestUdpPacket(t, "192.0.2.10", "198.51.100.20", 40000, quicTestHex(t, quicTestRfc9001ClientInitialHex))
	before := slices.Clone(packet)
	if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, packet, 0) {
		t.Fatal("the quic initial was not passed through")
	}
	AssertEqual(t, []string{"example.com"}, mux.ServerNames("198.51.100.20"))
	if sent, _ := rec.counts(); sent != 1 {
		t.Fatalf("sent = %d, want the initial passed to the upstream", sent)
	}
	if !bytes.Equal(before, rec.sent[0]) {
		t.Fatal("the upstream got a changed packet")
	}
}

// A client shuffles its ClientHello into several CRYPTO frames among PING,
// ACK and PADDING frames, with a piece repeated; the pieces reassemble.
func TestSniSnifferQuicClientHelloAcrossShuffledCryptoFrames(t *testing.T) {
	sniffer, capture := newQuicTestSniffer(DefaultSniSettings())
	hello := quicTestClientHello("Shuffled.Split.Example")
	frames := []byte{quicFrameTypePing}
	frames = append(frames, quicTestCryptoFrame(40, hello[40:])...)
	frames = append(frames, quicFrameTypePadding, quicFrameTypePadding, quicFrameTypePadding)
	frames = append(frames, quicTestCryptoFrame(0, hello[:15])...)
	// an ack of packet 0 with one more range and ecn counts
	frames = append(frames, quicFrameTypeAckEcn, 0x05, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00)
	frames = append(frames, quicTestCryptoFrame(10, hello[10:30])...)
	frames = append(frames, quicFrameTypePing)
	frames = append(frames, quicTestCryptoFrame(15, hello[15:40])...)

	packet := quicTestUdpPacket(t, "192.0.2.10", "198.51.100.20", 40000, quicTestInitial(t, quicVersion1, quicTestDcid, 0, frames))
	AssertEqual(t, peekQuic, quicTestObserve(sniffer, packet))
	AssertEqual(t, []string{"shuffled.split.example"}, capture.names)
}

// Two Initials coalesced into one datagram, the hello split between them.
func TestSniSnifferQuicClientHelloAcrossCoalescedInitials(t *testing.T) {
	sniffer, capture := newQuicTestSniffer(DefaultSniSettings())
	hello := quicTestLargeClientHello("coalesced.split.example")
	cut := 900
	datagram := quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, hello[:cut]))
	datagram = append(datagram, quicTestInitial(t, quicVersion1, quicTestDcid, 1, quicTestCryptoFrame(cut, hello[cut:]))...)

	sniffer.observeQuic(quicTestSegment(40000, datagram))
	AssertEqual(t, []string{"coalesced.split.example"}, capture.names)
}

// The second half of a hello is lost and resent after the server's Initial,
// to the server's connection id but with the keys of the client's first
// (RFC 9001 5.2); it completes the hello.
func TestSniSnifferQuicLaterInitialToServerChosenDcid(t *testing.T) {
	sniffer, capture := newQuicTestSniffer(DefaultSniSettings())
	hello := quicTestLargeClientHello("rebound.split.example")
	cut := 1000
	serverDcid := []byte{0x53, 0x45, 0x52, 0x56, 0x45, 0x52, 0x49, 0x44, 0x02}

	sniffer.observeQuic(quicTestSegment(40000, quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, hello[:cut]))))
	AssertEqual(t, 0, len(capture.names))
	sniffer.observeQuic(quicTestSegment(40000, quicTestInitialWithKeys(t, quicVersion1, serverDcid, quicTestDcid, 2, quicTestCryptoFrame(cut, hello[cut:]))))
	AssertEqual(t, []string{"rebound.split.example"}, capture.names)
}

// An ECH hello names only its outer server, so only that name's registrable
// domain is recorded, as for TCP.
func TestSniSnifferQuicEchRecordsRegistrableDomain(t *testing.T) {
	sniffer, capture := newQuicTestSniffer(DefaultSniSettings())
	hello := buildClientHelloWithEch("public.ech-front.example")[5:]
	sniffer.observeQuic(quicTestSegment(40000, quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, hello))))
	AssertEqual(t, []string{"ech-front.example"}, capture.names)
}

// A flow's Initials are read up to QuicMaxPackets; a hello completed after that
// is not read, so a flow costs at most that many decryptions.
func TestSniSnifferQuicReadsAtMostMaxPacketsPerFlow(t *testing.T) {
	settings := DefaultSniSettings()
	settings.QuicMaxPackets = 2
	sniffer, capture := newQuicTestSniffer(settings)
	hello := quicTestClientHello("late.split.example")
	ping := []byte{quicFrameTypePing}

	sniffer.observeQuic(quicTestSegment(40000, quicTestInitial(t, quicVersion1, quicTestDcid, 0, ping)))
	sniffer.observeQuic(quicTestSegment(40000, quicTestInitial(t, quicVersion1, quicTestDcid, 1, ping)))
	sniffer.observeQuic(quicTestSegment(40000, quicTestInitial(t, quicVersion1, quicTestDcid, 2, quicTestCryptoFrame(0, hello))))
	AssertEqual(t, 0, len(capture.names))
	flow := sniffer.quicFlows[quicTestSegment(40000, nil).flow]
	AssertEqual(t, true, flow.done)
	AssertEqual(t, 2, flow.packetCount)

	// another flow's first Initial is read
	sniffer.observeQuic(quicTestSegment(40001, quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, hello))))
	AssertEqual(t, []string{"late.split.example"}, capture.names)
}

// Initials that are malformed, truncated, of another version or packet type,
// or that carry no usable ClientHello record no name, and nothing panics.
func TestSniSnifferQuicMalformedInitialsRecordNoName(t *testing.T) {
	hello := quicTestClientHello("malformed.split.example")
	rfcInitial := quicTestHex(t, quicTestRfc9001ClientInitialHex)
	withByte := func(datagram []byte, index int, value byte) []byte {
		datagram = slices.Clone(datagram)
		datagram[index] = value
		return datagram
	}
	noSniHello := quicTestClientHello("x.example")
	// the extensions block's length, cut to none
	noSniHello[len(noSniHello)-len("x.example")-11] = 0
	noSniHello[len(noSniHello)-len("x.example")-10] = 0
	overLongHello := slices.Clone(hello)
	overLongHello[1] = 0x01
	notClientHello := slices.Clone(hello)
	notClientHello[0] = 0x02
	cryptoPastPayload := quicTestCryptoFrame(0, hello)
	cryptoPastPayload[2] = 0x7f
	v2Initial := quicTestInitial(t, quicVersion2, quicTestDcid, 0, quicTestCryptoFrame(0, hello))

	cases := []struct {
		name     string
		datagram []byte
	}{
		{name: "empty", datagram: nil},
		{name: "short header", datagram: withByte(rfcInitial, 0, 0x41)},
		{name: "version negotiation", datagram: withByte(withByte(withByte(withByte(rfcInitial, 1, 0), 2, 0), 3, 0), 4, 0)},
		{name: "another version", datagram: withByte(rfcInitial, 4, 0x02)},
		{name: "version 1 0-rtt type", datagram: withByte(rfcInitial, 0, 0xd0)},
		{name: "version 2 handshake type", datagram: withByte(v2Initial, 0, v2Initial[0]|0x30)},
		{name: "dcid past 20 bytes", datagram: withByte(rfcInitial, 5, 21)},
		{name: "token past the datagram", datagram: withByte(withByte(rfcInitial, 15, 0x7f), 16, 0xff)},
		{name: "length past the datagram", datagram: withByte(rfcInitial, 16, 0x7f)},
		{name: "length shorter than a sample", datagram: withByte(withByte(rfcInitial, 16, 0x40), 17, 0x10)},
		{name: "ciphertext changed", datagram: withByte(rfcInitial, 600, rfcInitial[600]^0x01)},
		{name: "tag changed", datagram: withByte(rfcInitial, 1199, rfcInitial[1199]^0x80)},
		{name: "dcid changed", datagram: withByte(rfcInitial, 6, rfcInitial[6]^0x01)},
		{name: "unknown frame", datagram: quicTestInitial(t, quicVersion1, quicTestDcid, 0, append([]byte{0x08, 0x00}, quicTestCryptoFrame(0, hello)...))},
		{name: "ack range count past the frame", datagram: quicTestInitial(t, quicVersion1, quicTestDcid, 0, append([]byte{quicFrameTypeAck, 0x00, 0x00, 0xbf, 0xff, 0xff, 0xff, 0x00}, quicTestCryptoFrame(0, hello)...))},
		{name: "crypto past the payload", datagram: quicTestInitial(t, quicVersion1, quicTestDcid, 0, cryptoPastPayload)},
		{name: "crypto length past the frames", datagram: quicTestInitial(t, quicVersion1, quicTestDcid, 0, []byte{quicFrameTypeCrypto, 0x00, 0xbf, 0xff, 0xff, 0xff})},
		{name: "crypto past the bound", datagram: quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(64*1024, hello))},
		{name: "not a client hello", datagram: quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, notClientHello))},
		{name: "hello past the bound", datagram: quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, overLongHello))},
		{name: "hello without server name", datagram: quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, noSniHello))},
		{name: "hello with an invalid name", datagram: quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, quicTestClientHello("bad name!")))},
		{name: "hello missing its start", datagram: quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(1, hello[1:]))},
		{name: "connection close first", datagram: quicTestInitial(t, quicVersion1, quicTestDcid, 0, append([]byte{quicFrameTypeConnectionClose, 0x00, 0x00, 0x00}, quicTestCryptoFrame(0, hello)...))},
	}
	for _, c := range cases {
		sniffer, capture := newQuicTestSniffer(DefaultSniSettings())
		quicTestObserve(sniffer, quicTestUdpPacket(t, "192.0.2.10", "198.51.100.20", 40000, c.datagram))
		sniffer.observeQuic(quicTestSegment(40001, c.datagram))
		if 0 < len(capture.names) {
			t.Errorf("%s: recorded %v", c.name, capture.names)
		}
	}

	// every truncation of a well-formed Initial
	sniffer, capture := newQuicTestSniffer(DefaultSniSettings())
	for cut := range len(rfcInitial) {
		sniffer.observeQuic(quicTestSegment(cut, rfcInitial[:cut]))
	}
	if 0 < len(capture.names) {
		t.Fatalf("a truncated initial recorded %v", capture.names)
	}
}

// The QUIC flows held stay within MaxFlows, and what they hold within
// MaxBufferedByteCount, each counted by its buffer's capacity.
func TestSniSnifferQuicFlowsStayWithinBounds(t *testing.T) {
	settings := DefaultSniSettings()
	settings.MaxFlows = 8
	settings.MaxBufferedByteCount = kib(4)
	sniffer, capture := newQuicTestSniffer(settings)
	hello := quicTestLargeClientHello("bounded.split.example")
	for flowIndex := range 40 {
		// half a hello each: every flow waits for the rest
		sniffer.observeQuic(quicTestSegment(41000+flowIndex, quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, hello[:1000]))))

		heldByteCount := 0
		for _, flow := range sniffer.quicFlows {
			heldByteCount += cap(flow.buf)
		}
		if settings.MaxFlows < len(sniffer.quicFlows) {
			t.Fatalf("flow %d: %d flows held, past MaxFlows %d", flowIndex, len(sniffer.quicFlows), settings.MaxFlows)
		}
		if heldByteCount != sniffer.quicBufferedByteCount || int(settings.MaxBufferedByteCount) < heldByteCount {
			t.Fatalf("flow %d: %d bytes held, %d counted, bound %d", flowIndex, heldByteCount, sniffer.quicBufferedByteCount, settings.MaxBufferedByteCount)
		}
	}
	AssertEqual(t, 0, len(capture.names))

	sniffer.shed()
	AssertEqual(t, 0, len(sniffer.quicFlows))
	AssertEqual(t, 0, sniffer.quicBufferedByteCount)
}

// peekClaim hands a UDP/443 QUIC client Initial to the sniffer with its flow,
// and refuses every other UDP/443 datagram (the 1-RTT bulk) without filling
// the segment.
func TestPeekClaimQuicInitial(t *testing.T) {
	initial := quicTestHex(t, quicTestRfc9001ClientInitialHex)
	shortHeader := make([]byte, 1200)
	shortHeader[0] = 0x41
	for _, ipVersion := range []int{4, 6} {
		src, dst := "192.0.2.10", "198.51.100.20"
		if ipVersion == 6 {
			src, dst = "2001:db8::10", "2001:db8::20"
		}
		var segment tlsSegment
		AssertEqual(t, peekQuic, peekClaim(quicTestUdpPacket(t, src, dst, 40000, initial), &segment))
		AssertEqual(t, sniFlowKey{
			srcAddr: netip.MustParseAddr(src),
			srcPort: 40000,
			dstAddr: netip.MustParseAddr(dst),
			dstPort: 443,
		}, segment.flow)
		AssertEqual(t, initial, segment.payload)

		for _, datagram := range [][]byte{shortHeader, initial[:1199], nil} {
			var other tlsSegment
			AssertEqual(t, peekOther, peekClaim(quicTestUdpPacket(t, src, dst, 40000, datagram), &other))
			AssertEqual(t, tlsSegment{}, other)
		}
	}
	// udp to another port is not read
	var other tlsSegment
	AssertEqual(t, peekOther, peekClaim(testingUdp4Packet("192.0.2.10", "198.51.100.20", 4433, initial), &other))
}

// Any datagram: no panic, the flows within their bounds, and a recorded name a
// normalized host name.
func FuzzSniSnifferQuicDatagram(f *testing.F) {
	f.Add(quicTestHex(f, quicTestRfc9001ClientInitialHex))
	f.Add(quicTestHex(f, quicTestRfc9369ClientInitialHex))
	hello := quicTestLargeClientHello("fuzz.split.example")
	coalesced := quicTestInitial(f, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, hello[:900]))
	coalesced = append(coalesced, quicTestInitial(f, quicVersion1, quicTestDcid, 1, quicTestCryptoFrame(900, hello[900:]))...)
	f.Add(coalesced)
	f.Add(quicTestHex(f, quicTestRfc9001ClientInitialHex)[:600])
	f.Fuzz(func(t *testing.T, datagram []byte) {
		settings := DefaultSniSettings()
		settings.MaxFlows = 2
		sniffer, capture := newQuicTestSniffer(settings)
		for i := range 3 {
			sniffer.observeQuic(quicTestSegment(40000+i%2, datagram))
		}
		quicTestCheckSniffer(t, sniffer, settings, capture)
	})
}

// Any frames in a validly protected Initial, so the frame walk and the
// reassembly are reached.
func FuzzSniSnifferQuicInitialFrames(f *testing.F) {
	hello := quicTestClientHello("fuzz.split.example")
	f.Add(quicTestHex(f, quicTestRfc9001ClientInitialCryptoHex))
	f.Add(quicTestCryptoFrame(0, hello))
	shuffled := append(quicTestCryptoFrame(20, hello[20:]), quicFrameTypePing)
	shuffled = append(shuffled, quicTestCryptoFrame(0, hello[:25])...)
	f.Add(shuffled)
	f.Add([]byte{quicFrameTypeAckEcn, 0x05, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00})
	f.Fuzz(func(t *testing.T, frames []byte) {
		if 4*1024 < len(frames) {
			return
		}
		settings := DefaultSniSettings()
		sniffer, capture := newQuicTestSniffer(settings)
		sniffer.observeQuic(quicTestSegment(40000, quicTestInitial(t, quicVersion1, quicTestDcid, 0, frames)))
		sniffer.observeQuic(quicTestSegment(40000, quicTestInitial(t, quicVersion1, quicTestDcid, 1, frames)))
		quicTestCheckSniffer(t, sniffer, settings, capture)
	})
}

func quicTestCheckSniffer(t *testing.T, sniffer *sniSniffer, settings *SniSettings, capture *quicTestCapture) {
	heldByteCount := 0
	for _, flow := range sniffer.quicFlows {
		heldByteCount += cap(flow.buf)
		if int(settings.QuicMaxClientHelloByteCount) < len(flow.buf) || settings.QuicMaxPackets < flow.packetCount {
			t.Fatalf("a flow holds %d bytes after %d packets", len(flow.buf), flow.packetCount)
		}
	}
	if settings.MaxFlows < len(sniffer.quicFlows) || heldByteCount != sniffer.quicBufferedByteCount {
		t.Fatalf("%d flows hold %d bytes, %d counted", len(sniffer.quicFlows), heldByteCount, sniffer.quicBufferedByteCount)
	}
	for _, name := range capture.names {
		if normalized, ok := normalizeSni([]byte(name)); !ok || normalized != name || strings.ToLower(name) != name {
			t.Fatalf("recorded %q", name)
		}
	}
}

// The cost of naming a new QUIC flow: its first Initial's keys derived, the
// packet decrypted and its ClientHello read (RFC 9001's client Initial), with
// the flow table full, as on a busy device.
func BenchmarkSniSnifferQuicNewFlow(b *testing.B) {
	sniffer := newSniSniffer(DefaultSniSettings, nil, func(netip.Addr, string) {})
	datagram := quicTestHex(b, quicTestRfc9001ClientInitialHex)
	b.ReportAllocs()
	flowIndex := 0
	for b.Loop() {
		sniffer.observeQuic(quicTestSegment(flowIndex%65536, datagram))
		flowIndex += 1
	}
}

// What a named flow's later Initial (an ack) costs: one lookup under the lock.
func BenchmarkSniSnifferQuicDoneFlowInitial(b *testing.B) {
	sniffer := newSniSniffer(DefaultSniSettings, nil, func(netip.Addr, string) {})
	datagram := quicTestHex(b, quicTestRfc9001ClientInitialHex)
	sniffer.observeQuic(quicTestSegment(40000, datagram))
	b.ReportAllocs()
	for b.Loop() {
		sniffer.observeQuic(quicTestSegment(40000, datagram))
	}
}

// What every other QUIC packet (1-RTT, short header) pays on the send path:
// peekClaim's refusal.
func BenchmarkPeekClaimQuicShortHeader(b *testing.B) {
	datagram := make([]byte, 1200)
	datagram[0] = 0x41
	packet := quicTestUdpPacket(b, "192.0.2.10", "198.51.100.20", 40000, datagram)
	b.ReportAllocs()
	for b.Loop() {
		var segment tlsSegment
		if peekClaim(packet, &segment) != peekOther {
			b.Fatal("a short header was not refused")
		}
	}
}

// The QUIC flows the sni capture reads (UpgradeMux.sni, ip_sni_quic.go) are at
// most SniSettings.MaxFlows, the buffers they hold together at most
// MaxBufferedByteCount, oldest given up first, and none is kept past
// FlowTimeout once another Initial arrives. Rounds of 16, MaxFlows and
// MaxFlows+32 flows, each QuicMaxPackets-1 Initials of a hello that declares
// the most a flow reads and never completes: the flows holding a buffer are as
// many as the byte budget admits at one flow's capacity, and what all the flows
// and the scratch buffer retain must fit memoryBoundIosUnledgeredByteCount.
func TestMemoryBoundIosQuicSniFlowsFitTheUnledgeredAllowance(t *testing.T) {
	// the iOS device's mux starts from connect's defaults
	settings := DefaultUpgradeMuxSettings().Sni
	hello := make([]byte, settings.QuicMaxClientHelloByteCount)
	helloBodyLength := len(hello) - 4
	hello[0] = tlsHandshakeClientHello
	hello[1] = byte(helloBodyLength >> 16)
	hello[2] = byte(helloBodyLength >> 8)
	hello[3] = byte(helloBodyLength)
	const chunkByteCount = 1100

	rounds := []memoryBoundIosSecurityDnsRound{}
	expiredHeldCounts := []int{}
	for _, flowCount := range []int{16, settings.MaxFlows, settings.MaxFlows + 32} {
		synctest.Test(t, func(t *testing.T) {
			sniffer, capture := newQuicTestSniffer(settings)
			for flowIndex := range flowCount {
				for packetNumber := range settings.QuicMaxPackets - 1 {
					offset := packetNumber * chunkByteCount
					frames := quicTestCryptoFrame(offset, hello[offset:offset+chunkByteCount])
					sniffer.observeQuic(quicTestSegment(40000+flowIndex, quicTestInitial(t, quicVersion1, quicTestDcid, uint32(packetNumber), frames)))
				}
			}
			AssertEqual(t, 0, len(capture.names))

			round := memoryBoundIosSecurityDnsRound{
				inputCount: flowCount,
			}
			flowCapacity := 0
			for _, flow := range sniffer.quicFlows {
				if 0 < cap(flow.buf) {
					round.ownerCount += 1
					flowCapacity = max(flowCapacity, cap(flow.buf))
				}
				round.retainedByteCount += int64(cap(flow.buf)) +
					int64(unsafe.Sizeof(quicSniFlow{})+unsafe.Sizeof(sniFlowKey{})+unsafe.Sizeof(uintptr(0)))
			}
			round.retainedByteCount += int64(cap(sniffer.quicScratch))
			// the flows MaxFlows and the byte budget admit, each holding what one
			// of these holds
			round.limit = settings.MaxFlows
			if 0 < settings.MaxBufferedByteCount && 0 < flowCapacity {
				round.limit = min(round.limit, int(settings.MaxBufferedByteCount)/flowCapacity)
			}
			rounds = append(rounds, round)

			// past the flow timeout, one new flow's first Initial
			time.Sleep(settings.FlowTimeout + time.Second)
			newFlowPort := 40000 + flowCount
			sniffer.observeQuic(quicTestSegment(newFlowPort, quicTestInitial(t, quicVersion1, quicTestDcid, 0, quicTestCryptoFrame(0, hello[:chunkByteCount]))))
			expiredHeldCount := 0
			for key := range sniffer.quicFlows {
				if int(key.srcPort) != newFlowPort {
					expiredHeldCount += 1
				}
			}
			expiredHeldCounts = append(expiredHeldCounts, expiredHeldCount)
		})
	}
	judgeMemoryBoundIosSecurityDnsRounds(t, "quic sni flows", "SniSettings.MaxFlows and MaxBufferedByteCount", rounds)
	for roundIndex, expiredHeldCount := range expiredHeldCounts {
		t.Logf("[memory-bound-ios] quic sni flows input=%d past_timeout_held=%d", rounds[roundIndex].inputCount, expiredHeldCount)
		if expiredHeldCount != 0 {
			t.Errorf("%d quic sni flows of %d are still held past SniSettings.FlowTimeout",
				expiredHeldCount, rounds[roundIndex].inputCount)
		}
	}
}
