package connect

// ech_test.go — the ECH config wire form (ech.go), the store's sources and
// persisted state, and the quic dials' ECH (net_ech.go), the last against a
// local quic server that holds the edge's keys.

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/quic-go/v2026"
)

// The configs of generated keys, the edge's keys, are of the hybrid kem
// MLKEM768-X25519 (0x647a) with its 1,216 byte encapsulation key, whatever
// their id and public name, and Go's client can use each.
func TestEchGeneratedConfigsUseTheHybridKem(t *testing.T) {
	for _, c := range []struct {
		configId   uint8
		publicName string
	}{
		{configId: 0, publicName: "public.ech-test.example"},
		{configId: 7, publicName: "cdn.ech-test.example"},
		{configId: 255, publicName: "a.b.ech-test.example"},
	} {
		config, privateKey, err := GenerateEchKey(c.configId, c.publicName, 32)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := ParseEchConfig(config)
		if err != nil {
			t.Fatal(err)
		}
		if parsed.KemId != testEchKemMlkem768X25519 || len(parsed.PublicKey) != testEchMlkem768X25519PublicKeyByteCount {
			t.Fatalf("config %d: kem %#04x with a %d byte public key, want MLKEM768-X25519 (%#04x) with %d bytes", c.configId, parsed.KemId, len(parsed.PublicKey), testEchKemMlkem768X25519, testEchMlkem768X25519PublicKeyByteCount)
		}
		if err := parsed.Usable(); err != nil {
			t.Fatalf("config %d: %s", c.configId, err)
		}
		if err := EchKeyMatchesConfig(parsed, privateKey); err != nil {
			t.Fatalf("config %d: %s", c.configId, err)
		}
		configList, err := MarshalEchConfigList([][]byte{config})
		if err != nil {
			t.Fatal(err)
		}
		if configs, err := ParseEchConfigList(configList); err != nil || len(configs) != 1 || configs[0].KemId != testEchKemMlkem768X25519 {
			t.Fatalf("config %d: the list parsed to %+v, %v", c.configId, configs, err)
		}
	}
}

// GenerateEchKeyWithKem makes keys of the hybrid kem, GenerateEchKey's, and
// of X25519, the way back, each usable by a Go client and matching its
// private key. Every other kem is refused: the edge's keys are one of the
// two.
func TestEchGenerateKeyWithKemKeepsX25519ForTheWayBack(t *testing.T) {
	if EchKemMlkem768X25519 != testEchKemMlkem768X25519 {
		t.Fatalf("EchKemMlkem768X25519 = %#04x, want %#04x", EchKemMlkem768X25519, testEchKemMlkem768X25519)
	}
	for _, c := range []struct {
		kemId              uint16
		publicKeyByteCount int
	}{
		{kemId: EchKemMlkem768X25519, publicKeyByteCount: testEchMlkem768X25519PublicKeyByteCount},
		{kemId: EchKemX25519HkdfSha256, publicKeyByteCount: 32},
	} {
		config, privateKey, err := GenerateEchKeyWithKem(c.kemId, 9, "public.ech-test.example", 32)
		if err != nil {
			t.Fatalf("kem %#04x: %s", c.kemId, err)
		}
		parsed, err := ParseEchConfig(config)
		if err != nil {
			t.Fatal(err)
		}
		if parsed.KemId != c.kemId || len(parsed.PublicKey) != c.publicKeyByteCount || parsed.ConfigId != 9 {
			t.Fatalf("kem %#04x: config %d of kem %#04x with a %d byte public key", c.kemId, parsed.ConfigId, parsed.KemId, len(parsed.PublicKey))
		}
		if err := parsed.Usable(); err != nil {
			t.Fatalf("kem %#04x: %s", c.kemId, err)
		}
		if err := EchKeyMatchesConfig(parsed, privateKey); err != nil {
			t.Fatalf("kem %#04x: %s", c.kemId, err)
		}
	}
	for _, kemId := range []uint16{0x0010, 0x0011, 0x0012, 0x0021, 0x0041, 0x0042, 0x0050, 0x0051} {
		if _, _, err := GenerateEchKeyWithKem(kemId, 9, "public.ech-test.example", 32); err == nil {
			t.Fatalf("kem %#04x made an edge key", kemId)
		}
	}
}

// A generated key's config parses back to what it was built from, its
// private key matches it, and a list of it is usable by a Go client.
func TestEchGeneratedKeyRoundTrips(t *testing.T) {
	config, privateKey, err := GenerateEchKey(42, "Public.Ech-Test.example", 32)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseEchConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.ConfigId != 42 || parsed.KemId != testEchKemMlkem768X25519 || parsed.PublicName != "public.ech-test.example" ||
		parsed.MaximumNameLength != 32 || len(parsed.PublicKey) != testEchMlkem768X25519PublicKeyByteCount || !slices.Equal(parsed.Raw, config) {
		t.Fatalf("parsed config %+v", parsed)
	}
	wantCipherSuites := []EchCipherSuite{
		{KdfId: EchKdfHkdfSha256, AeadId: EchAeadAes128Gcm},
		{KdfId: EchKdfHkdfSha256, AeadId: EchAeadChaCha20Poly1305},
	}
	if !slices.Equal(parsed.CipherSuites, wantCipherSuites) {
		t.Fatalf("cipher suites %+v, want %+v", parsed.CipherSuites, wantCipherSuites)
	}
	if err := EchKeyMatchesConfig(parsed, privateKey); err != nil {
		t.Fatal(err)
	}
	_, otherPrivateKey, err := GenerateEchKey(43, "public.ech-test.example", 32)
	if err != nil {
		t.Fatal(err)
	}
	if err := EchKeyMatchesConfig(parsed, otherPrivateKey); err == nil {
		t.Fatal("another key's private key matched the config")
	}
	remarshaled, err := parsed.Marshal()
	if err != nil || !slices.Equal(remarshaled, config) {
		t.Fatalf("remarshaled %x, %v, want %x", remarshaled, err, config)
	}

	configList, err := MarshalEchConfigList([][]byte{config})
	if err != nil {
		t.Fatal(err)
	}
	configs, err := ParseEchConfigList(configList)
	if err != nil || len(configs) != 1 || configs[0].ConfigId != 42 {
		t.Fatalf("parsed list %+v, %v", configs, err)
	}
	decoded, err := DecodeEchConfigList(EncodeEchConfigList(configList))
	if err != nil || !slices.Equal(decoded, configList) {
		t.Fatalf("decoded %x, %v", decoded, err)
	}
	// Go's client takes the list: a handshake against nothing fails on the
	// connection, not on the list
	clientConfig := &tls.Config{ServerName: "api.ech-test.example", EncryptedClientHelloConfigList: configList, MinVersion: tls.VersionTLS13}
	clientConn, serverConn := net.Pipe()
	serverConn.Close()
	err = tls.Client(clientConn, clientConfig).Handshake()
	if err == nil || err.Error() == "tls: EncryptedClientHelloConfigList contains no valid configs" {
		t.Fatalf("handshake err = %v, want a connection error", err)
	}
}

// A list keeps the configs a Go client can use and skips the rest; a list
// with none, a malformed one and a bad public name are refused.
func TestEchConfigListKeepsOnlyUsableConfigs(t *testing.T) {
	usable, _, err := GenerateEchKey(1, "public.ech-test.example", 0)
	if err != nil {
		t.Fatal(err)
	}
	unsupportedKem := &EchConfig{
		ConfigId:     2,
		KemId:        0x7777,
		PublicKey:    make([]byte, 32),
		CipherSuites: []EchCipherSuite{{KdfId: EchKdfHkdfSha256, AeadId: EchAeadAes128Gcm}},
		PublicName:   "public.ech-test.example",
	}
	exportOnly := &EchConfig{
		ConfigId:     3,
		KemId:        EchKemX25519HkdfSha256,
		CipherSuites: []EchCipherSuite{{KdfId: EchKdfHkdfSha256, AeadId: 0xffff}},
		PublicName:   "public.ech-test.example",
	}
	mandatoryExtension := &EchConfig{
		ConfigId:     4,
		KemId:        EchKemX25519HkdfSha256,
		CipherSuites: []EchCipherSuite{{KdfId: EchKdfHkdfSha256, AeadId: EchAeadAes128Gcm}},
		PublicName:   "public.ech-test.example",
		Extensions:   []EchConfigExtension{{Type: 0x8001}},
	}
	parsedUsable, err := ParseEchConfig(usable)
	if err != nil {
		t.Fatal(err)
	}
	// the generated key's kem and public key, so each is unusable for its one
	// stated reason
	exportOnly.KemId, exportOnly.PublicKey = parsedUsable.KemId, parsedUsable.PublicKey
	mandatoryExtension.KemId, mandatoryExtension.PublicKey = parsedUsable.KemId, parsedUsable.PublicKey
	marshal := func(config *EchConfig) []byte {
		b, err := config.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	// another version, which a client skips
	otherVersion := []byte{0xfe, 0x0c, 0x00, 0x02, 0x01, 0x02}

	configList, err := MarshalEchConfigList([][]byte{otherVersion, marshal(unsupportedKem), marshal(exportOnly), marshal(mandatoryExtension), usable})
	if err != nil {
		t.Fatal(err)
	}
	configs, err := ParseEchConfigList(configList)
	if err != nil || len(configs) != 1 || configs[0].ConfigId != 1 {
		t.Fatalf("configs %+v, %v, want only the usable one", configs, err)
	}
	for _, c := range []struct {
		config *EchConfig
		reason string
	}{
		{config: exportOnly, reason: "no supported cipher suite"},
		{config: mandatoryExtension, reason: "mandatory extension"},
	} {
		if err := c.config.Usable(); err == nil || !strings.Contains(err.Error(), c.reason) {
			t.Fatalf("config %d: %v, want %q", c.config.ConfigId, err, c.reason)
		}
	}

	unusableList, err := MarshalEchConfigList([][]byte{marshal(unsupportedKem), marshal(mandatoryExtension)})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		description string
		configList  []byte
	}{
		{description: "no usable config", configList: unusableList},
		{description: "empty", configList: []byte{0, 0}},
		{description: "short", configList: []byte{0, 9, 0xfe}},
		{description: "trailing", configList: append(slices.Clone(configList), 0)},
	} {
		if _, err := ParseEchConfigList(c.configList); err == nil {
			t.Fatalf("%s: parsed", c.description)
		}
	}
	for _, name := range []string{"localhost", "-a.example", "a_b.example", "", "a..example"} {
		if _, _, err := GenerateEchKey(5, name, 0); err == nil {
			t.Fatalf("public name %q accepted", name)
		}
	}
}

// The edge's list outranks a bundled one: a bundle fills an empty store, the
// edge's list replaces it, a later bundle does not replace the edge's list
// or its word that it has none, and a restored state keeps its source.
func TestEchStoreSourcePrecedence(t *testing.T) {
	bundleList := testEchConfigList(t, newTestEchKey(t, 1))
	edgeList := testEchConfigList(t, newTestEchKey(t, 2))
	store := NewEchConfigStore(t.Context(), []string{"API.Ech-Test.example."}, DefaultEchSettings())
	if !store.EdgeHost("api.ech-test.example") || store.EdgeHost("other.ech-test.example") {
		t.Fatal("edge names are not normalized")
	}
	changes := 0
	store.AddChangeListener(func() { changes += 1 })

	if changed, err := store.SetConfigList(bundleList, EchConfigSourceBundle); !changed || err != nil {
		t.Fatalf("bundle into an empty store: %t %v", changed, err)
	}
	if changed, err := store.SetConfigList(edgeList, EchConfigSourceEdge); !changed || err != nil {
		t.Fatalf("edge over the bundle: %t %v", changed, err)
	}
	if changed, _ := store.SetConfigList(bundleList, EchConfigSourceBundle); changed {
		t.Fatal("a bundle replaced the edge's list")
	}
	if changed, _ := store.SetConfigList(edgeList, EchConfigSourceEdge); changed {
		t.Fatal("the same list counted as a change")
	}
	if _, err := store.SetConfigList([]byte{0, 0}, EchConfigSourceEdge); err == nil {
		t.Fatal("an unusable list was taken")
	}
	if changes != 2 {
		t.Fatalf("%d change callbacks, want 2", changes)
	}
	state := store.State()
	if !slices.Equal(state.ConfigList, edgeList) || state.Source != EchConfigSourceEdge || state.UpdateTime.IsZero() {
		t.Fatalf("state %+v", state)
	}

	// the edge's word that it has none outranks a bundle too
	store.noteNoEch()
	if changed, _ := store.SetConfigList(bundleList, EchConfigSourceBundle); changed {
		t.Fatal("a bundle replaced the edge's word that it has no ech")
	}
	if plan, ok := store.plan("api.ech-test.example"); ok {
		t.Fatalf("a store without a list planned %+v", plan)
	}

	restored := NewEchConfigStore(t.Context(), []string{"api.ech-test.example"}, DefaultEchSettings())
	restored.RestoreState(state)
	if got := restored.State(); !slices.Equal(got.ConfigList, edgeList) || got.Source != EchConfigSourceEdge || !got.UpdateTime.Equal(state.UpdateTime) {
		t.Fatalf("restored %+v, want %+v", got, state)
	}
	if changed, _ := restored.SetConfigList(bundleList, EchConfigSourceBundle); changed {
		t.Fatal("a bundle replaced a restored edge list")
	}
	unusable := NewEchConfigStore(t.Context(), []string{"api.ech-test.example"}, DefaultEchSettings())
	unusable.RestoreState(EchConfigState{ConfigList: []byte{1, 2, 3}, Source: EchConfigSourceEdge})
	if got := unusable.State(); len(got.ConfigList) != 0 || got.Source != "" {
		t.Fatalf("an unusable stored list restored as %+v", got)
	}
}

// A quic dial's config offers the list where the store plans ECH and leaves
// the caller's config alone; its outcome keeps a rejection's retry configs
// and the edge's word that it has none, and counts nothing else.
func TestEchQuicTlsConfigOffersTheListAndKeepsRetryConfigs(t *testing.T) {
	firstList := testEchConfigList(t, newTestEchKey(t, 1))
	retryList := testEchConfigList(t, newTestEchKey(t, 2))
	store := newTestEchStore(t, firstList)

	var nilStore *EchConfigStore
	base := &tls.Config{ServerName: testTlsHelloServerName}
	if config, observe := nilStore.quicTlsConfig(base); config != base {
		t.Fatal("a nil store changed the config")
	} else {
		observe(errors.New("any"))
	}
	other := &tls.Config{ServerName: "api.other.example"}
	if config, _ := store.quicTlsConfig(other); config != other || config.EncryptedClientHelloConfigList != nil {
		t.Fatal("a name that is not an edge name was offered ech")
	}

	config, observe := store.quicTlsConfig(base)
	if config == base || !slices.Equal(config.EncryptedClientHelloConfigList, firstList) || config.MinVersion != tls.VersionTLS13 {
		t.Fatalf("config offers %x from tls %x", config.EncryptedClientHelloConfigList, config.MinVersion)
	}
	if base.EncryptedClientHelloConfigList != nil || base.MinVersion != 0 {
		t.Fatal("the caller's config was changed")
	}
	// a failed quic dial says nothing about ech
	observe(errors.New("udp filtered"))
	if stats := store.Stats(); stats.FailureCount != 0 {
		t.Fatalf("a quic failure counted: %+v", stats)
	}
	observe(&tls.ECHRejectionError{RetryConfigList: retryList})
	if state := store.State(); !slices.Equal(state.ConfigList, retryList) {
		t.Fatalf("retry configs not kept: %x", state.ConfigList)
	}
	_, observe = store.quicTlsConfig(base)
	observe(&tls.ECHRejectionError{})
	if state := store.State(); len(state.ConfigList) != 0 || state.Source != EchConfigSourceEdge {
		t.Fatalf("the edge's word that it has none not kept: %+v", state)
	}
	if config, _ := store.quicTlsConfig(base); config != base {
		t.Fatal("a cleared store offered ech")
	}
}

// A quic dial to an edge that holds the key, of the hybrid kem as the edge's
// keys are, handshakes with ECH accepted through the store's config, and
// presents the public name outside. The hybrid's hello spans more initial
// packets than an X25519 one.
func TestEchQuicHandshakeAccepted(t *testing.T) {
	key := newTestEchKey(t, 3)
	assertTestEchHybridKey(t, key)
	rootCertPool, certificates := newTestEchCertificates(t, testTlsHelloServerName, testEchPublicName)
	serverNames := make(chan string, 4)
	serverTlsConfig := &tls.Config{
		NextProtos:               []string{"ech-test"},
		EncryptedClientHelloKeys: []tls.EncryptedClientHelloKey{key.serverKey(true)},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			serverNames <- hello.ServerName
			return nil, nil
		},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			certificate := certificates[hello.ServerName]
			return &certificate, nil
		},
	}
	listener, err := quic.ListenAddr("127.0.0.1:0", serverTlsConfig, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept(context.Background())
			if err != nil {
				return
			}
			defer conn.CloseWithError(0, "")
		}
	}()

	store := newTestEchStore(t, testEchConfigList(t, key))
	config, observe := store.quicTlsConfig(&tls.Config{
		ServerName: testTlsHelloServerName,
		RootCAs:    rootCertPool,
		NextProtos: []string{"ech-test"},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := dialLoopbackQuic(ctx, listener.Addr().String(), config, nil)
	observe(err)
	if err != nil {
		t.Fatalf("quic dial: %s", err)
	}
	defer conn.CloseWithError(0, "")
	if !conn.ConnectionState().TLS.ECHAccepted {
		t.Fatal("the quic handshake did not use ech")
	}
	if serverName := <-serverNames; serverName != testTlsHelloServerName {
		t.Fatalf("the edge saw %q inside, want the edge name", serverName)
	}
	if stats := store.Stats(); stats.AcceptedCount != 1 {
		t.Fatalf("stats %+v, want one acceptance", stats)
	}

	// a stale config is rejected with the edge's current one, which the
	// next dial offers
	stale := newTestEchStore(t, testEchConfigList(t, newTestEchKey(t, 4)))
	config, observe = stale.quicTlsConfig(&tls.Config{
		ServerName: testTlsHelloServerName,
		RootCAs:    rootCertPool,
		NextProtos: []string{"ech-test"},
	})
	_, err = dialLoopbackQuic(ctx, listener.Addr().String(), config, nil)
	observe(err)
	var rejection *tls.ECHRejectionError
	if !errors.As(err, &rejection) {
		t.Fatalf("stale dial err = %v, want an ech rejection through quic", err)
	}
	if state := stale.State(); !slices.Equal(state.ConfigList, testEchConfigList(t, key)) {
		t.Fatalf("the edge's retry configs were not kept: %x", state.ConfigList)
	}
}
