package connect

// ech.go — the wire form of tls encrypted client hello (ECH) configs
// (RFC 9849 §4), as the platform's edge publishes them and its clients use
// them (ECH.md).
//
// An ECHConfig names the public (outer) server name a censor sees, the hpke
// key the client encrypts its real ClientHello to, and the cipher suites it
// may use. An ECHConfigList is the two-byte length and the configs, as DNS
// HTTPS records (the `ech` SvcParam), Go's
// `tls.Config.EncryptedClientHelloConfigList` and the edge's retry configs
// carry it. Go's `tls.EncryptedClientHelloKey.Config` is one marshalled
// ECHConfig, version and length included, and must match the bytes clients
// encrypt to exactly, since both sides bind the hpke context to them.
//
// What a client may use here is what Go's crypto/tls client may use
// (crypto/tls ech.go pickECHConfig): a config of version 0xfe0d whose kem,
// kdf and aead Go implements, whose public name is a dotted dns name, and
// that has no mandatory extension. `ParseEchConfigList` keeps the configs
// that pass and refuses a list without one, so a list the store holds never
// fails a dial before its ClientHello is written.
//
// The edge's keys use the hybrid kem MLKEM768-X25519 (0x647a, X-Wing) with
// HKDF-SHA256 and AES-128-GCM or ChaCha20-Poly1305 (`GenerateEchKey`; owner,
// 2026-12-09): a recorded hello keeps its inner name hidden unless both
// ML-KEM-768 and X25519 are broken, where with X25519 alone the recording
// opens once X25519 falls. Go's crypto/tls client and server implement it
// since Go 1.26, so every app with the ECH client uses it. A client that
// doesn't, which as of 2026-12 includes the common browsers, finds no config
// it can use in the list and connects without ECH, as it would to an edge
// without keys. `GenerateEchKeyWithKem` still makes X25519 keys, the way
// back.

import (
	"crypto/hpke"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/crypto/cryptobyte"
)

// Protocol values of RFC 9849 and RFC 9180.
const (
	// the ECHConfig version of RFC 9849
	EchConfigVersion uint16 = 0xfe0d

	EchKemX25519HkdfSha256 uint16 = 0x0020
	// ML-KEM-768 and X25519 together (X-Wing): an encapsulation key of 1,216
	// bytes and an encapsulation of 1,120, where X25519's are 32 each
	EchKemMlkem768X25519    uint16 = 0x647a
	EchKdfHkdfSha256        uint16 = 0x0001
	EchAeadAes128Gcm        uint16 = 0x0001
	EchAeadChaCha20Poly1305 uint16 = 0x0003

	// the export-only aead, which cannot seal a ClientHello
	echAeadExportOnly uint16 = 0xffff

	// the largest ECHConfigList a store or a header holds. An X25519 config
	// is under a hundred bytes; a hybrid one is about 1.2 KiB, so a list
	// holds a rotation's few.
	EchConfigListMaxByteCount = 8 * 1024
)

// The kems, kdfs and aeads Go's crypto/tls client and server implement
// (crypto/tls common.go EncryptedClientHelloKey).
var (
	echSupportedKemIds  = []uint16{0x0010, 0x0011, 0x0012, 0x0020, 0x0041, 0x0042, 0x0050, 0x0051, 0x647a}
	echSupportedKdfIds  = []uint16{0x0001, 0x0002, 0x0003}
	echSupportedAeadIds = []uint16{0x0001, 0x0002, 0x0003}
)

// The kems an edge key may have: the hybrid, which the edge's keys use, and
// X25519, the way back (GenerateEchKeyWithKem).
var echKeyKemIds = []uint16{EchKemMlkem768X25519, EchKemX25519HkdfSha256}

// One hpke kdf and aead pair of a config.
type EchCipherSuite struct {
	KdfId  uint16
	AeadId uint16
}

// One extension of a config.
type EchConfigExtension struct {
	Type uint16
	Data []byte
}

// One parsed ECHConfig of version 0xfe0d.
type EchConfig struct {
	ConfigId          uint8
	KemId             uint16
	PublicKey         []byte
	CipherSuites      []EchCipherSuite
	MaximumNameLength uint8
	PublicName        string
	Extensions        []EchConfigExtension
	// the marshalled config, version and length included
	Raw []byte
}

// Marshals the config's fields, version and length included. Raw is not
// read.
func (self *EchConfig) Marshal() ([]byte, error) {
	if len(self.PublicName) == 0 || 255 < len(self.PublicName) {
		return nil, fmt.Errorf("ech config: public name of %d bytes", len(self.PublicName))
	}
	var b cryptobyte.Builder
	b.AddUint16(EchConfigVersion)
	b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
		b.AddUint8(self.ConfigId)
		b.AddUint16(self.KemId)
		b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
			b.AddBytes(self.PublicKey)
		})
		b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
			for _, cipherSuite := range self.CipherSuites {
				b.AddUint16(cipherSuite.KdfId)
				b.AddUint16(cipherSuite.AeadId)
			}
		})
		b.AddUint8(self.MaximumNameLength)
		b.AddUint8LengthPrefixed(func(b *cryptobyte.Builder) {
			b.AddBytes([]byte(self.PublicName))
		})
		b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
			for _, extension := range self.Extensions {
				b.AddUint16(extension.Type)
				b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
					b.AddBytes(extension.Data)
				})
			}
		})
	})
	return b.Bytes()
}

// Whether Go's crypto/tls can use the config: its kem, a kdf and aead pair,
// its public key for the kem, a valid public name, and no mandatory
// extension (crypto/tls ech.go pickECHConfig). The error says what fails.
func (self *EchConfig) Usable() error {
	if !EchPublicNameValid(self.PublicName) {
		return fmt.Errorf("ech config %d: public name %q is not a dotted dns name", self.ConfigId, self.PublicName)
	}
	for _, extension := range self.Extensions {
		// the high bit marks a mandatory extension, which no client here knows
		if extension.Type&0x8000 != 0 {
			return fmt.Errorf("ech config %d: mandatory extension %#04x", self.ConfigId, extension.Type)
		}
	}
	if !slices.Contains(echSupportedKemIds, self.KemId) {
		return fmt.Errorf("ech config %d: kem %#04x is not supported", self.ConfigId, self.KemId)
	}
	kem, err := hpke.NewKEM(self.KemId)
	if err != nil {
		return fmt.Errorf("ech config %d: kem %#04x: %w", self.ConfigId, self.KemId, err)
	}
	if _, err := kem.NewPublicKey(self.PublicKey); err != nil {
		return fmt.Errorf("ech config %d: public key: %w", self.ConfigId, err)
	}
	if !slices.ContainsFunc(self.CipherSuites, func(cipherSuite EchCipherSuite) bool {
		return slices.Contains(echSupportedKdfIds, cipherSuite.KdfId) &&
			cipherSuite.AeadId != echAeadExportOnly &&
			slices.Contains(echSupportedAeadIds, cipherSuite.AeadId)
	}) {
		return fmt.Errorf("ech config %d: no supported cipher suite", self.ConfigId)
	}
	return nil
}

// Whether name can be a config's public name: a dotted dns name of letters,
// digits and inner hyphens, as Go's client requires (crypto/tls ech.go
// validDNSName).
func EchPublicNameValid(name string) bool {
	if len(name) == 0 || 253 < len(name) {
		return false
	}
	labels := strings.Split(name, ".")
	if len(labels) <= 1 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || 63 < len(label) {
			return false
		}
		for i, r := range label {
			if r == '-' && (i == 0 || i == len(label)-1) {
				return false
			}
			if (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && r != '-' {
				return false
			}
		}
	}
	return true
}

// Parses one marshalled ECHConfig, version and length included, with nothing
// after it. A config of another version is an error here: a key's config
// must be one this side can serve.
func ParseEchConfig(configBytes []byte) (*EchConfig, error) {
	s := cryptobyte.String(configBytes)
	config, version, err := readEchConfig(&s)
	if err != nil {
		return nil, err
	}
	if !s.Empty() {
		return nil, errors.New("ech config: trailing bytes")
	}
	if version != EchConfigVersion {
		return nil, fmt.Errorf("ech config: version %#04x", version)
	}
	return config, nil
}

// Reads one ECHConfig. A config of another version is skipped whole and
// returned nil with its version.
func readEchConfig(s *cryptobyte.String) (*EchConfig, uint16, error) {
	start := []byte(*s)
	var version uint16
	var contents cryptobyte.String
	if !s.ReadUint16(&version) || !s.ReadUint16LengthPrefixed(&contents) {
		return nil, 0, errors.New("ech config: malformed")
	}
	raw := start[:len(start)-len(*s)]
	if version != EchConfigVersion {
		return nil, version, nil
	}
	config := &EchConfig{
		Raw: slices.Clone(raw),
	}
	var publicKey, cipherSuites, publicName, extensions cryptobyte.String
	if !contents.ReadUint8(&config.ConfigId) ||
		!contents.ReadUint16(&config.KemId) ||
		!contents.ReadUint16LengthPrefixed(&publicKey) || publicKey.Empty() ||
		!contents.ReadUint16LengthPrefixed(&cipherSuites) || cipherSuites.Empty() ||
		!contents.ReadUint8(&config.MaximumNameLength) ||
		!contents.ReadUint8LengthPrefixed(&publicName) || publicName.Empty() ||
		!contents.ReadUint16LengthPrefixed(&extensions) ||
		!contents.Empty() {
		return nil, version, errors.New("ech config: malformed contents")
	}
	config.PublicKey = slices.Clone([]byte(publicKey))
	for !cipherSuites.Empty() {
		var cipherSuite EchCipherSuite
		if !cipherSuites.ReadUint16(&cipherSuite.KdfId) || !cipherSuites.ReadUint16(&cipherSuite.AeadId) {
			return nil, version, errors.New("ech config: malformed cipher suites")
		}
		config.CipherSuites = append(config.CipherSuites, cipherSuite)
	}
	config.PublicName = string(publicName)
	for !extensions.Empty() {
		var extension EchConfigExtension
		var data cryptobyte.String
		if !extensions.ReadUint16(&extension.Type) || !extensions.ReadUint16LengthPrefixed(&data) {
			return nil, version, errors.New("ech config: malformed extensions")
		}
		extension.Data = slices.Clone([]byte(data))
		config.Extensions = append(config.Extensions, extension)
	}
	return config, version, nil
}

// Parses an ECHConfigList and returns its configs a Go client can use, in
// list order. Configs of other versions are skipped, as clients skip them.
// A malformed list, one over EchConfigListMaxByteCount, and one with no
// usable config are errors.
func ParseEchConfigList(configList []byte) ([]*EchConfig, error) {
	if EchConfigListMaxByteCount < len(configList) {
		return nil, fmt.Errorf("ech config list: %d bytes, over %d", len(configList), EchConfigListMaxByteCount)
	}
	s := cryptobyte.String(configList)
	var configsBytes cryptobyte.String
	if !s.ReadUint16LengthPrefixed(&configsBytes) || !s.Empty() {
		return nil, errors.New("ech config list: malformed")
	}
	if configsBytes.Empty() {
		return nil, errors.New("ech config list: empty")
	}
	configs := []*EchConfig{}
	var reasons []string
	for !configsBytes.Empty() {
		config, version, err := readEchConfig(&configsBytes)
		if err != nil {
			return nil, err
		}
		if config == nil {
			reasons = append(reasons, fmt.Sprintf("version %#04x", version))
			continue
		}
		if err := config.Usable(); err != nil {
			reasons = append(reasons, err.Error())
			continue
		}
		configs = append(configs, config)
	}
	if len(configs) == 0 {
		return nil, fmt.Errorf("ech config list: no usable config (%s)", strings.Join(reasons, "; "))
	}
	return configs, nil
}

// The ECHConfigList of marshalled configs, in order.
func MarshalEchConfigList(configs [][]byte) ([]byte, error) {
	var b cryptobyte.Builder
	b.AddUint16LengthPrefixed(func(b *cryptobyte.Builder) {
		for _, config := range configs {
			b.AddBytes(config)
		}
	})
	configList, err := b.Bytes()
	if err != nil {
		return nil, err
	}
	if EchConfigListMaxByteCount < len(configList) {
		return nil, fmt.Errorf("ech config list: %d bytes, over %d", len(configList), EchConfigListMaxByteCount)
	}
	return configList, nil
}

// A new edge key of the hybrid kem MLKEM768-X25519, the kem of the edge's
// keys, as GenerateEchKeyWithKem makes it.
func GenerateEchKey(configId uint8, publicName string, maximumNameLength uint8) (config []byte, privateKey []byte, err error) {
	return GenerateEchKeyWithKem(EchKemMlkem768X25519, configId, publicName, maximumNameLength)
}

// A new edge key of kemId, the hybrid or X25519 (echKeyKemIds): an hpke key
// pair and its marshalled config, with HKDF-SHA256 and AES-128-GCM, then
// ChaCha20-Poly1305. maximumNameLength pads every inner name to at least
// this many bytes, so the encrypted hello's length does not tell the
// platform's names apart (RFC 9849 §6.1.3); zero pads by Go's rounding
// alone. privateKey is the hpke private key in RFC 9180's serialization, as
// tls.EncryptedClientHelloKey.PrivateKey takes it: for the hybrid, its
// 32 byte seed.
func GenerateEchKeyWithKem(kemId uint16, configId uint8, publicName string, maximumNameLength uint8) (config []byte, privateKey []byte, err error) {
	if !slices.Contains(echKeyKemIds, kemId) {
		return nil, nil, fmt.Errorf("ech key: kem %#04x is not a kem of the edge's keys", kemId)
	}
	if !EchPublicNameValid(publicName) {
		return nil, nil, fmt.Errorf("ech key: public name %q is not a dotted dns name", publicName)
	}
	kem, err := hpke.NewKEM(kemId)
	if err != nil {
		return nil, nil, err
	}
	key, err := kem.GenerateKey()
	if err != nil {
		return nil, nil, err
	}
	privateKey, err = key.Bytes()
	if err != nil {
		return nil, nil, err
	}
	echConfig := &EchConfig{
		ConfigId:  configId,
		KemId:     kemId,
		PublicKey: key.PublicKey().Bytes(),
		CipherSuites: []EchCipherSuite{
			{KdfId: EchKdfHkdfSha256, AeadId: EchAeadAes128Gcm},
			{KdfId: EchKdfHkdfSha256, AeadId: EchAeadChaCha20Poly1305},
		},
		MaximumNameLength: maximumNameLength,
		PublicName:        strings.ToLower(publicName),
	}
	config, err = echConfig.Marshal()
	if err != nil {
		return nil, nil, err
	}
	return config, privateKey, nil
}

// A random config id, distinct from the ids already in use. An id only
// helps the edge pick a key (it tries every key regardless), so collisions
// are refused for clarity, not safety.
func NewEchConfigId(usedConfigIds []uint8) (uint8, error) {
	if 256 <= len(usedConfigIds) {
		return 0, errors.New("ech config id: every id is in use")
	}
	for {
		var b [1]byte
		if _, err := rand.Read(b[:]); err != nil {
			return 0, err
		}
		if !slices.Contains(usedConfigIds, b[0]) {
			return b[0], nil
		}
	}
}

// Whether privateKey is the private key of config's public key, for the
// config's kem.
func EchKeyMatchesConfig(config *EchConfig, privateKey []byte) error {
	kem, err := hpke.NewKEM(config.KemId)
	if err != nil {
		return fmt.Errorf("ech key %d: kem %#04x: %w", config.ConfigId, config.KemId, err)
	}
	key, err := kem.NewPrivateKey(privateKey)
	if err != nil {
		return fmt.Errorf("ech key %d: private key: %w", config.ConfigId, err)
	}
	if !slices.Equal(key.PublicKey().Bytes(), config.PublicKey) {
		return fmt.Errorf("ech key %d: the private key is not the config's", config.ConfigId)
	}
	return nil
}

// The standard base64 of a config list, as headers and DNS records carry it.
func EncodeEchConfigList(configList []byte) string {
	return base64.StdEncoding.EncodeToString(configList)
}

// A config list from its standard base64, parsed as ParseEchConfigList
// parses it.
func DecodeEchConfigList(encodedConfigList string) ([]byte, error) {
	configList, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encodedConfigList))
	if err != nil {
		return nil, errors.New("ech config list: not standard base64")
	}
	if _, err := ParseEchConfigList(configList); err != nil {
		return nil, err
	}
	return configList, nil
}
