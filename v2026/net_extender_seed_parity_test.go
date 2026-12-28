package connect

// Every check of a seed bundle (net_extender_seed.go, net_extender_seed_store.go)
// against a reader of the same bundle written here from the rules of
// EXTENDER-UPDATE2.md 2.2 and 2.3, on crypto/ed25519, crypto/sha256, protobuf-go
// and net/netip. Random bundles the reference signs, whole, at the edge of a
// rule or past it, must end in the same refusal, or be read to the same
// records; a publisher must refuse the shapes a reader would, and sign what the
// reference signs; and the accepted state must move as a floor of sequences
// moves.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026/protocol"
)

const (
	vettedSeedDomain       = "ur-extender-seed-v1"
	vettedRecordDomain     = "ur-extender-record-v1"
	vettedRevocationDomain = "ur-extender-revocation-v1"
)

// The addresses a public seed may not list: unspecified, loopback, link-local,
// private, multicast and the broadcast address.
var vettedSeedRefusedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/32"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("ff00::/8"),
}

// What the reference reads from a bundle it takes.
type vettedSeedBundle struct {
	signer      ed25519.PublicKey
	body        *protocol.ExtenderSeedBody
	recordKeys  [][]byte
	revoked     []bool
	revokedKeys [][]byte
}

func vettedSeedHost(networkHost string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(networkHost), "."))
}

// The root key a signature over the domain and the bytes verifies under.
func vettedSeedSigner(rootPublicKeys []ed25519.PublicKey, domain string, body []byte, signature []byte) ed25519.PublicKey {
	for _, rootPublicKey := range rootPublicKeys {
		if ed25519.Verify(rootPublicKey, slices.Concat([]byte(domain), body), signature) {
			return rootPublicKey
		}
	}
	return nil
}

// Judges a bundle's own fields, its counts first among the things it carries.
func vettedSeedHeaderCode(body *protocol.ExtenderSeedBody) string {
	const day = 24 * 60 * 60 * 1000
	const maxUnixMilli = 1 << 52
	switch {
	case len(body.ProtoReflect().GetUnknown()) != 0, body.FormatVersion != 1, vettedSeedHost(body.NetworkHost) == "", body.Sequence == 0:
		return "malformed"
	case 8 < len(body.Records), 32 < len(body.Revocations):
		return "too_many"
	case body.IssuedAtUnixMilli == 0, body.ExpiresAtUnixMilli <= body.IssuedAtUnixMilli,
		maxUnixMilli < body.IssuedAtUnixMilli, maxUnixMilli < body.ExpiresAtUnixMilli,
		30*day < body.ExpiresAtUnixMilli-body.IssuedAtUnixMilli:
		return "malformed"
	}
	return ""
}

// Judges what a bundle carries: each revocation, then each record. With no root
// keys their signatures are not judged, as a publisher cannot always.
func vettedSeedContentsCode(body *protocol.ExtenderSeedBody, rootPublicKeys []ed25519.PublicKey) (string, *vettedSeedBundle) {
	bundle := &vettedSeedBundle{body: body}
	networkHost := vettedSeedHost(body.NetworkHost)
	revocationTimes := map[string]uint64{}
	for _, revocationBytes := range body.Revocations {
		if 1024 < len(revocationBytes) {
			return "too_large", nil
		}
		revocation, revocationBody := &protocol.ExtenderRevocation{}, &protocol.ExtenderRevocationBody{}
		if proto.Unmarshal(revocationBytes, revocation) != nil ||
			rootPublicKeys != nil && vettedSeedSigner(rootPublicKeys, vettedRevocationDomain, revocation.Body, revocation.RootSignature) == nil ||
			proto.Unmarshal(revocation.Body, revocationBody) != nil ||
			vettedSeedHost(revocationBody.NetworkHost) != networkHost || len(revocationBody.PublicKey) != 32 {
			return "revocation_invalid", nil
		}
		if _, ok := revocationTimes[string(revocationBody.PublicKey)]; ok {
			return "revocation_invalid", nil
		}
		revocationTimes[string(revocationBody.PublicKey)] = revocationBody.IssueTimeMs
		bundle.revokedKeys = append(bundle.revokedKeys, revocationBody.PublicKey)
	}
	seenKeys := map[string]bool{}
	seenIps := map[netip.Addr]bool{}
	for _, recordBytes := range body.Records {
		if 8*1024 < len(recordBytes) {
			return "too_large", nil
		}
		record, recordBody := &protocol.ExtenderRecord{}, &protocol.ExtenderRecordBody{}
		if proto.Unmarshal(recordBytes, record) != nil ||
			rootPublicKeys != nil && vettedSeedSigner(rootPublicKeys, vettedRecordDomain, record.Body, record.RootSignature) == nil ||
			proto.Unmarshal(record.Body, recordBody) != nil ||
			vettedSeedHost(recordBody.NetworkHost) != networkHost || len(recordBody.PublicKey) != 32 {
			return "record_invalid", nil
		}
		if recordBody.DirectoryTier != 0 || recordBody.CanaryChannel != "" {
			return "gated_record", nil
		}
		if seenKeys[string(recordBody.PublicKey)] || len(recordBody.Addresses) == 0 {
			return "record_invalid", nil
		}
		seenKeys[string(recordBody.PublicKey)] = true
		for _, address := range recordBody.Addresses {
			if len(seenIps) == 32 {
				return "too_many", nil
			}
			ip, err := netip.ParseAddr(address.Ip)
			if err != nil {
				return "record_invalid", nil
			}
			ip = ip.Unmap()
			if seenIps[ip] || slices.ContainsFunc(vettedSeedRefusedPrefixes, func(prefix netip.Prefix) bool {
				return prefix.Contains(ip)
			}) {
				return "record_invalid", nil
			}
			seenIps[ip] = true
		}
		// issued by the bundle's issue, and outliving the bundle
		if recordBody.IssueTimeMs == 0 || body.IssuedAtUnixMilli < recordBody.IssueTimeMs ||
			recordBody.ExpireTimeMs <= recordBody.IssueTimeMs || recordBody.ExpireTimeMs < body.ExpiresAtUnixMilli {
			return "record_invalid", nil
		}
		revocationTime, revoked := revocationTimes[string(recordBody.PublicKey)]
		bundle.recordKeys = append(bundle.recordKeys, recordBody.PublicKey)
		bundle.revoked = append(bundle.revoked, revoked && recordBody.IssueTimeMs <= revocationTime)
	}
	return "", bundle
}

// Judges one serialized envelope, as it would reach a reader.
func vettedSeedCode(envelopeBytes []byte, rootPublicKeys []ed25519.PublicKey, networkHosts []string, now time.Time) (string, *vettedSeedBundle) {
	if 64*1024 < len(envelopeBytes) {
		return "too_large", nil
	}
	envelope := &protocol.ExtenderSeedEnvelope{}
	if len(envelopeBytes) == 0 || proto.Unmarshal(envelopeBytes, envelope) != nil ||
		len(envelope.ProtoReflect().GetUnknown()) != 0 || len(envelope.Body) == 0 ||
		len(envelope.KeyId) != 0 && len(envelope.KeyId) != 8 {
		return "malformed", nil
	}
	if len(envelope.Signature) != 64 {
		return "signature", nil
	}
	if len(rootPublicKeys) == 0 {
		return "no_root_keys", nil
	}
	signer := vettedSeedSigner(rootPublicKeys, vettedSeedDomain, envelope.Body, envelope.Signature)
	if signer == nil {
		return "signature", nil
	}
	body := &protocol.ExtenderSeedBody{}
	if proto.Unmarshal(envelope.Body, body) != nil {
		return "malformed", nil
	}
	if code := vettedSeedHeaderCode(body); code != "" {
		return code, nil
	}
	if !slices.ContainsFunc(networkHosts, func(networkHost string) bool {
		return vettedSeedHost(networkHost) == vettedSeedHost(body.NetworkHost)
	}) {
		return "foreign_network", nil
	}
	// five minutes of clock skew either way; the tests' clocks are whole
	// milliseconds
	const skewMs = 5 * 60 * 1000
	if now.UnixMilli()+skewMs < int64(body.IssuedAtUnixMilli) {
		return "not_yet_valid", nil
	}
	if int64(body.ExpiresAtUnixMilli)+skewMs < now.UnixMilli() {
		return "expired", nil
	}
	code, bundle := vettedSeedContentsCode(body, rootPublicKeys)
	if code != "" {
		return code, nil
	}
	bundle.signer = signer
	return "", bundle
}

// A bundle being made: its parts are changed before each is signed.
type vettedSeedDraft struct {
	parityRand *vettedParityRand
	rootKey    ed25519.PrivateKey
	now        time.Time
	ipCount    byte
	body       *protocol.ExtenderSeedBody
	records    []*vettedSeedPart[*protocol.ExtenderRecordBody]
	revokes    []*vettedSeedPart[*protocol.ExtenderRevocationBody]
	// changes the body's bytes before they are signed, and the envelope after
	editBodyBytes func(bodyBytes []byte) []byte
	editEnvelope  func(envelope *protocol.ExtenderSeedEnvelope)
}

// A record or a revocation being made, the key and domain it is signed with,
// and a change of its bytes after that.
type vettedSeedPart[T proto.Message] struct {
	body   T
	signer ed25519.PrivateKey
	domain string
	edit   func(partBytes []byte) []byte
}

func vettedProtoBytes(t testing.TB, message proto.Message) []byte {
	t.Helper()
	messageBytes, err := proto.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	return messageBytes
}

func newVettedSeedDraft(parityRand *vettedParityRand, rootKey ed25519.PrivateKey, now time.Time) *vettedSeedDraft {
	nowMs := uint64(now.UnixMilli())
	draft := &vettedSeedDraft{
		parityRand: parityRand,
		rootKey:    rootKey,
		now:        now,
		body: &protocol.ExtenderSeedBody{
			FormatVersion:      1,
			NetworkHost:        "space.parity.example",
			Sequence:           1 + parityRand.Uint64N(1<<40),
			IssuedAtUnixMilli:  nowMs - parityRand.Uint64N(1<<30),
			ExpiresAtUnixMilli: nowMs + 1 + parityRand.Uint64N(1<<30),
		},
	}
	for range parityRand.IntN(5) {
		draft.addRecord(1 + parityRand.IntN(3))
	}
	for range parityRand.IntN(4) {
		draft.addRevocation(parityRand.bytes(32), nowMs-parityRand.Uint64N(1<<30))
	}
	for _, record := range draft.records {
		if parityRand.IntN(3) == 0 {
			// at the record's issue time it revokes, a millisecond before not
			draft.addRevocation(record.body.PublicKey, record.body.IssueTimeMs-parityRand.Uint64N(2))
		}
	}
	return draft
}

// A documentation address no other of the draft has.
func (self *vettedSeedDraft) publicIp() string {
	self.ipCount += 1
	if self.parityRand.IntN(2) == 0 {
		return netip.AddrFrom4([4]byte{203, 0, 113, self.ipCount}).String()
	}
	return netip.AddrFrom16([16]byte(slices.Concat([]byte{0x20, 0x01, 0x0d, 0xb8}, self.parityRand.bytes(11), []byte{self.ipCount}))).String()
}

func (self *vettedSeedDraft) addRecord(addressCount int) *vettedSeedPart[*protocol.ExtenderRecordBody] {
	body := &protocol.ExtenderRecordBody{
		PublicKey:    self.parityRand.bytes(32),
		TcpPort:      443,
		NetworkHost:  []string{"space.parity.example", "SPACE.parity.Example."}[self.parityRand.IntN(2)],
		IssueTimeMs:  self.body.IssuedAtUnixMilli - self.parityRand.Uint64N(3),
		ExpireTimeMs: self.body.ExpiresAtUnixMilli + self.parityRand.Uint64N(3),
	}
	for range addressCount {
		body.Addresses = append(body.Addresses, &protocol.ExtenderAddress{Ip: self.publicIp()})
	}
	part := &vettedSeedPart[*protocol.ExtenderRecordBody]{body: body, signer: self.rootKey, domain: vettedRecordDomain}
	self.records = append(self.records, part)
	return part
}

func (self *vettedSeedDraft) addRevocation(publicKey []byte, issueTimeMs uint64) *vettedSeedPart[*protocol.ExtenderRevocationBody] {
	part := &vettedSeedPart[*protocol.ExtenderRevocationBody]{
		body:   &protocol.ExtenderRevocationBody{PublicKey: publicKey, IssueTimeMs: issueTimeMs, NetworkHost: "space.parity.example"},
		signer: self.rootKey,
		domain: vettedRevocationDomain,
	}
	self.revokes = append(self.revokes, part)
	return part
}

func vettedSeedPartBytes[T proto.Message](t testing.TB, part *vettedSeedPart[T], wrap func(body []byte, signature []byte, keyId []byte) proto.Message) []byte {
	t.Helper()
	body := vettedProtoBytes(t, part.body)
	keyHash := sha256.Sum256(part.signer[32:])
	partBytes := vettedProtoBytes(t, wrap(body, ed25519.Sign(part.signer, slices.Concat([]byte(part.domain), body)), keyHash[:8]))
	if part.edit != nil {
		partBytes = part.edit(partBytes)
	}
	return partBytes
}

// The body with its records and revocations signed, and the envelope over it.
func (self *vettedSeedDraft) sign(t testing.TB) *protocol.ExtenderSeedEnvelope {
	t.Helper()
	self.body.Records, self.body.Revocations = nil, nil
	for _, record := range self.records {
		self.body.Records = append(self.body.Records, vettedSeedPartBytes(t, record, func(body []byte, signature []byte, keyId []byte) proto.Message {
			return &protocol.ExtenderRecord{Body: body, RootSignature: signature, RootKeyId: keyId}
		}))
	}
	for _, revocation := range self.revokes {
		self.body.Revocations = append(self.body.Revocations, vettedSeedPartBytes(t, revocation, func(body []byte, signature []byte, keyId []byte) proto.Message {
			return &protocol.ExtenderRevocation{Body: body, RootSignature: signature, RootKeyId: keyId}
		}))
	}
	bodyBytes := vettedProtoBytes(t, self.body)
	if self.editBodyBytes != nil {
		bodyBytes = self.editBodyBytes(bodyBytes)
	}
	keyHash := sha256.Sum256(self.rootKey[32:])
	envelope := &protocol.ExtenderSeedEnvelope{
		Body:      bodyBytes,
		Signature: ed25519.Sign(self.rootKey, slices.Concat([]byte(vettedSeedDomain), bodyBytes)),
		KeyId:     keyHash[:8],
	}
	if self.editEnvelope != nil {
		self.editEnvelope(envelope)
	}
	return envelope
}

// One change of a draft, at the edge of a rule or past it, and the verdict the
// rule gives the bundle it makes.
type vettedSeedChange struct {
	description string
	// the reference must reach it too, "" for a bundle still taken
	code  string
	apply func(draft *vettedSeedDraft)
}

func newVettedSeedChanges(otherRootKey ed25519.PrivateKey) []*vettedSeedChange {
	unknownField := protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1)
	const day = uint64(24 * 60 * 60 * 1000)
	const skew = 5 * time.Minute
	changes := []*vettedSeedChange{
		{description: "no change", apply: func(draft *vettedSeedDraft) {}},
	}
	add := func(description string, code string, apply func(draft *vettedSeedDraft)) {
		changes = append(changes, &vettedSeedChange{description: description, code: code, apply: apply})
	}
	addBody := func(description string, code string, edit func(body *protocol.ExtenderSeedBody, nowMs uint64)) {
		add(description, code, func(draft *vettedSeedDraft) {
			// nothing carried, so only the body's own rule can answer
			draft.records, draft.revokes = nil, nil
			edit(draft.body, uint64(draft.now.UnixMilli()))
		})
	}
	addBody("format version 0", "malformed", func(body *protocol.ExtenderSeedBody, _ uint64) { body.FormatVersion = 0 })
	addBody("format version 2", "malformed", func(body *protocol.ExtenderSeedBody, _ uint64) { body.FormatVersion = 2 })
	addBody("no network host", "malformed", func(body *protocol.ExtenderSeedBody, _ uint64) { body.NetworkHost = " . " })
	addBody("the host in another case", "", func(body *protocol.ExtenderSeedBody, _ uint64) { body.NetworkHost = "Space.Parity.EXAMPLE." })
	addBody("another host", "foreign_network", func(body *protocol.ExtenderSeedBody, _ uint64) { body.NetworkHost = "other.parity.example" })
	addBody("no sequence", "malformed", func(body *protocol.ExtenderSeedBody, _ uint64) { body.Sequence = 0 })
	addBody("no issue time", "malformed", func(body *protocol.ExtenderSeedBody, _ uint64) { body.IssuedAtUnixMilli = 0 })
	addBody("no expiry time", "malformed", func(body *protocol.ExtenderSeedBody, _ uint64) { body.ExpiresAtUnixMilli = 0 })
	addBody("an issue time out of range", "malformed", func(body *protocol.ExtenderSeedBody, _ uint64) {
		body.IssuedAtUnixMilli, body.ExpiresAtUnixMilli = 1<<52+1, 1<<52+2
	})
	addBody("an expiry time out of range", "malformed", func(body *protocol.ExtenderSeedBody, _ uint64) {
		body.IssuedAtUnixMilli, body.ExpiresAtUnixMilli = 1<<52, 1<<52+1
	})
	addBody("the largest times", "not_yet_valid", func(body *protocol.ExtenderSeedBody, _ uint64) {
		body.IssuedAtUnixMilli, body.ExpiresAtUnixMilli = 1<<52-1, 1<<52
	})
	addBody("expiry at issue", "malformed", func(body *protocol.ExtenderSeedBody, _ uint64) { body.ExpiresAtUnixMilli = body.IssuedAtUnixMilli })
	addBody("the longest validity", "", func(body *protocol.ExtenderSeedBody, nowMs uint64) {
		body.IssuedAtUnixMilli, body.ExpiresAtUnixMilli = nowMs-day, nowMs+29*day
	})
	addBody("a longer validity", "malformed", func(body *protocol.ExtenderSeedBody, nowMs uint64) {
		body.IssuedAtUnixMilli, body.ExpiresAtUnixMilli = nowMs-day, nowMs+29*day+1
	})
	addBody("issued at the skew ahead", "", func(body *protocol.ExtenderSeedBody, nowMs uint64) {
		body.IssuedAtUnixMilli, body.ExpiresAtUnixMilli = nowMs+uint64(skew.Milliseconds()), nowMs+day
	})
	addBody("issued past the skew ahead", "not_yet_valid", func(body *protocol.ExtenderSeedBody, nowMs uint64) {
		body.IssuedAtUnixMilli, body.ExpiresAtUnixMilli = nowMs+uint64(skew.Milliseconds())+1, nowMs+day
	})
	addBody("expired by the skew", "", func(body *protocol.ExtenderSeedBody, nowMs uint64) {
		body.IssuedAtUnixMilli, body.ExpiresAtUnixMilli = nowMs-day, nowMs-uint64(skew.Milliseconds())
	})
	addBody("expired past the skew", "expired", func(body *protocol.ExtenderSeedBody, nowMs uint64) {
		body.IssuedAtUnixMilli, body.ExpiresAtUnixMilli = nowMs-day, nowMs-uint64(skew.Milliseconds())-1
	})
	add("an unknown body field", "malformed", func(draft *vettedSeedDraft) {
		draft.editBodyBytes = func(bodyBytes []byte) []byte { return append(bodyBytes, unknownField...) }
	})
	add("a body that is no message", "malformed", func(draft *vettedSeedDraft) {
		draft.editBodyBytes = func(bodyBytes []byte) []byte { return []byte{0xff} }
	})

	addEnvelope := func(description string, code string, edit func(draft *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope)) {
		add(description, code, func(draft *vettedSeedDraft) {
			draft.editEnvelope = func(envelope *protocol.ExtenderSeedEnvelope) { edit(draft, envelope) }
		})
	}
	addEnvelope("no body", "malformed", func(_ *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) { envelope.Body = nil })
	addEnvelope("a changed body", "signature", func(draft *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) {
		envelope.Body = draft.parityRand.flipBit(envelope.Body)
	})
	addEnvelope("a changed signature", "signature", func(draft *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) {
		envelope.Signature = draft.parityRand.flipBit(envelope.Signature)
	})
	addEnvelope("no signature", "signature", func(_ *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) { envelope.Signature = nil })
	addEnvelope("a short signature", "signature", func(_ *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) {
		envelope.Signature = envelope.Signature[:63]
	})
	addEnvelope("a long signature", "signature", func(_ *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) {
		envelope.Signature = append(envelope.Signature, 0)
	})
	addEnvelope("another root's signature", "signature", func(_ *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) {
		envelope.Signature = ed25519.Sign(otherRootKey, slices.Concat([]byte(vettedSeedDomain), envelope.Body))
	})
	addEnvelope("a signature with no domain", "signature", func(draft *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) {
		envelope.Signature = ed25519.Sign(draft.rootKey, envelope.Body)
	})
	addEnvelope("a record's domain", "signature", func(draft *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) {
		envelope.Signature = ed25519.Sign(draft.rootKey, slices.Concat([]byte(vettedRecordDomain), envelope.Body))
	})
	// the key id is only a hint
	addEnvelope("no key id", "", func(_ *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) { envelope.KeyId = nil })
	addEnvelope("another key id", "", func(draft *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) {
		envelope.KeyId = draft.parityRand.bytes(8)
	})
	addEnvelope("a short key id", "malformed", func(_ *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) { envelope.KeyId = envelope.KeyId[:7] })
	addEnvelope("an unknown envelope field", "malformed", func(_ *vettedSeedDraft, envelope *protocol.ExtenderSeedEnvelope) {
		envelope.ProtoReflect().SetUnknown(unknownField)
	})

	addRecord := func(description string, code string, edit func(draft *vettedSeedDraft, record *vettedSeedPart[*protocol.ExtenderRecordBody])) {
		add(description, code, func(draft *vettedSeedDraft) { edit(draft, draft.addRecord(1)) })
	}
	addRecordBody := func(description string, code string, edit func(draft *vettedSeedDraft, body *protocol.ExtenderRecordBody)) {
		addRecord(description, code, func(draft *vettedSeedDraft, record *vettedSeedPart[*protocol.ExtenderRecordBody]) {
			edit(draft, record.body)
		})
	}
	add("the most records", "", func(draft *vettedSeedDraft) {
		for len(draft.records) < 8 {
			draft.addRecord(1)
		}
	})
	add("more records", "too_many", func(draft *vettedSeedDraft) {
		for len(draft.records) < 9 {
			draft.addRecord(1)
		}
	})
	add("the most addresses", "", func(draft *vettedSeedDraft) {
		draft.records, draft.revokes = nil, nil
		draft.addRecord(16)
		draft.addRecord(16)
	})
	add("more addresses", "too_many", func(draft *vettedSeedDraft) {
		draft.records, draft.revokes = nil, nil
		draft.addRecord(16)
		draft.addRecord(17)
	})
	addRecord("a changed record", "record_invalid", func(draft *vettedSeedDraft, record *vettedSeedPart[*protocol.ExtenderRecordBody]) {
		// the body is the record's first field: its tag, length and bytes
		record.edit = func(recordBytes []byte) []byte {
			changed := slices.Clone(recordBytes)
			changed[10+draft.parityRand.IntN(20)] ^= 1
			return changed
		}
	})
	addRecord("a record that is no message", "record_invalid", func(_ *vettedSeedDraft, record *vettedSeedPart[*protocol.ExtenderRecordBody]) {
		record.edit = func([]byte) []byte { return []byte{0xff} }
	})
	addRecord("an empty record", "record_invalid", func(_ *vettedSeedDraft, record *vettedSeedPart[*protocol.ExtenderRecordBody]) {
		record.edit = func([]byte) []byte { return nil }
	})
	padded := func(byteCount int) func(partBytes []byte) []byte {
		return func(partBytes []byte) []byte {
			// the post-quantum proof, which the root signature does not cover
			partBytes = protowire.AppendTag(partBytes, 4, protowire.BytesType)
			return protowire.AppendBytes(partBytes, make([]byte, byteCount-len(partBytes)-2))
		}
	}
	addRecord("the largest record", "", func(_ *vettedSeedDraft, record *vettedSeedPart[*protocol.ExtenderRecordBody]) {
		record.edit = padded(8 * 1024)
	})
	addRecord("a larger record", "too_large", func(_ *vettedSeedDraft, record *vettedSeedPart[*protocol.ExtenderRecordBody]) {
		record.edit = padded(8*1024 + 1)
	})
	addRecord("another root's record", "record_invalid", func(_ *vettedSeedDraft, record *vettedSeedPart[*protocol.ExtenderRecordBody]) {
		record.signer = otherRootKey
	})
	addRecord("a record in a revocation's domain", "record_invalid", func(_ *vettedSeedDraft, record *vettedSeedPart[*protocol.ExtenderRecordBody]) {
		record.domain = vettedRevocationDomain
	})
	addRecordBody("a record of another host", "record_invalid", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) { body.NetworkHost = "other.parity.example" })
	addRecordBody("a record of no host", "record_invalid", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) { body.NetworkHost = "" })
	addRecordBody("a record with a short key", "record_invalid", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) { body.PublicKey = body.PublicKey[:31] })
	addRecordBody("a gated record", "gated_record", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) { body.DirectoryTier = 1 })
	addRecordBody("a canary record", "gated_record", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) { body.CanaryChannel = "canary" })
	addRecordBody("a repeated key", "record_invalid", func(draft *vettedSeedDraft, body *protocol.ExtenderRecordBody) {
		draft.addRecord(1).body.PublicKey = body.PublicKey
		// with seven at most before it, the two fit the count
		draft.records = draft.records[max(0, len(draft.records)-8):]
	})
	addRecordBody("a record with no address", "record_invalid", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) { body.Addresses = nil })
	addRecordBody("a repeated address", "record_invalid", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) {
		body.Addresses = []*protocol.ExtenderAddress{{Ip: "198.51.100.7"}, {Ip: "::ffff:198.51.100.7"}}
	})
	for _, ip := range []string{"", "host.parity.example", "198.51.100.7:443", "198.51.100.256", "2001:db8::/32"} {
		addRecordBody(fmt.Sprintf("an address that is none, %q", ip), "record_invalid", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) {
			body.Addresses = []*protocol.ExtenderAddress{{Ip: ip}}
		})
	}
	for _, ip := range []string{
		"0.0.0.0", "127.0.0.1", "127.255.255.255", "169.254.1.1", "10.0.0.1", "10.255.255.255", "172.16.0.1", "172.31.255.255", "192.168.1.1",
		"224.0.0.1", "239.255.255.255", "255.255.255.255", "::", "::1", "fe80::1", "febf::1", "fc00::1", "fdff::1", "ff02::1", "::ffff:10.0.0.1",
	} {
		addRecordBody("the address "+ip, "record_invalid", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) {
			body.Addresses = []*protocol.ExtenderAddress{{Ip: ip}}
		})
	}
	for _, ip := range []string{"9.255.255.255", "11.0.0.0", "172.15.255.255", "172.32.0.0", "192.167.255.255", "192.169.0.0", "126.255.255.255", "128.0.0.0", "223.255.255.255", "fbff::1", "::ffff:198.51.100.9"} {
		addRecordBody("the address "+ip, "", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) {
			body.Addresses = []*protocol.ExtenderAddress{{Ip: ip}}
		})
	}
	addRecordBody("a record with no issue time", "record_invalid", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) { body.IssueTimeMs = 0 })
	addRecordBody("a record issued with the bundle", "", func(draft *vettedSeedDraft, body *protocol.ExtenderRecordBody) {
		body.IssueTimeMs = draft.body.IssuedAtUnixMilli
	})
	addRecordBody("a record issued after the bundle", "record_invalid", func(draft *vettedSeedDraft, body *protocol.ExtenderRecordBody) {
		body.IssueTimeMs = draft.body.IssuedAtUnixMilli + 1
	})
	addRecordBody("a record that expires with the bundle", "", func(draft *vettedSeedDraft, body *protocol.ExtenderRecordBody) {
		body.ExpireTimeMs = draft.body.ExpiresAtUnixMilli
	})
	addRecordBody("a record that expires before the bundle", "record_invalid", func(draft *vettedSeedDraft, body *protocol.ExtenderRecordBody) {
		body.ExpireTimeMs = draft.body.ExpiresAtUnixMilli - 1
	})
	addRecordBody("a record with no expiry", "record_invalid", func(_ *vettedSeedDraft, body *protocol.ExtenderRecordBody) { body.ExpireTimeMs = 0 })

	addRevocation := func(description string, code string, edit func(draft *vettedSeedDraft, revocation *vettedSeedPart[*protocol.ExtenderRevocationBody])) {
		add(description, code, func(draft *vettedSeedDraft) {
			edit(draft, draft.addRevocation(draft.parityRand.bytes(32), draft.body.IssuedAtUnixMilli))
		})
	}
	add("the most revocations", "", func(draft *vettedSeedDraft) {
		for len(draft.revokes) < 32 {
			draft.addRevocation(draft.parityRand.bytes(32), 1)
		}
	})
	add("more revocations", "too_many", func(draft *vettedSeedDraft) {
		for len(draft.revokes) < 33 {
			draft.addRevocation(draft.parityRand.bytes(32), 1)
		}
	})
	addRevocation("a changed revocation", "revocation_invalid", func(draft *vettedSeedDraft, revocation *vettedSeedPart[*protocol.ExtenderRevocationBody]) {
		revocation.edit = func(revocationBytes []byte) []byte {
			changed := slices.Clone(revocationBytes)
			changed[10+draft.parityRand.IntN(20)] ^= 1
			return changed
		}
	})
	addRevocation("a revocation that is no message", "revocation_invalid", func(_ *vettedSeedDraft, revocation *vettedSeedPart[*protocol.ExtenderRevocationBody]) {
		revocation.edit = func([]byte) []byte { return []byte{0xff} }
	})
	addRevocation("the largest revocation", "", func(_ *vettedSeedDraft, revocation *vettedSeedPart[*protocol.ExtenderRevocationBody]) {
		revocation.edit = padded(1024)
	})
	addRevocation("a larger revocation", "too_large", func(_ *vettedSeedDraft, revocation *vettedSeedPart[*protocol.ExtenderRevocationBody]) {
		revocation.edit = padded(1025)
	})
	addRevocation("another root's revocation", "revocation_invalid", func(_ *vettedSeedDraft, revocation *vettedSeedPart[*protocol.ExtenderRevocationBody]) {
		revocation.signer = otherRootKey
	})
	addRevocation("a revocation in a record's domain", "revocation_invalid", func(_ *vettedSeedDraft, revocation *vettedSeedPart[*protocol.ExtenderRevocationBody]) {
		revocation.domain = vettedRecordDomain
	})
	addRevocation("a revocation of another host", "revocation_invalid", func(_ *vettedSeedDraft, revocation *vettedSeedPart[*protocol.ExtenderRevocationBody]) {
		revocation.body.NetworkHost = "other.parity.example"
	})
	addRevocation("a revocation with a short key", "revocation_invalid", func(_ *vettedSeedDraft, revocation *vettedSeedPart[*protocol.ExtenderRevocationBody]) {
		revocation.body.PublicKey = revocation.body.PublicKey[:31]
	})
	addRevocation("a repeated revocation", "revocation_invalid", func(draft *vettedSeedDraft, revocation *vettedSeedPart[*protocol.ExtenderRevocationBody]) {
		draft.addRevocation(revocation.body.PublicKey, 1)
	})
	return changes
}

func TestExtenderSeedVerdictsMatchTheRules(t *testing.T) {
	parityRand := newVettedParityRand(t)
	_, otherPublicKey := parityRand.ed25519Key()
	networkHosts := []string{"migration.parity.example", "space.parity.example"}
	codeCounts := map[string]int{}
	for range 6 {
		rootKey, rootPublicKey := parityRand.ed25519Key()
		unknownRootKey, _ := parityRand.ed25519Key()
		rootPublicKeys := []ed25519.PublicKey{otherPublicKey, rootPublicKey}
		changes := newVettedSeedChanges(unknownRootKey)
		for changeIndex, change := range changes {
			now := time.UnixMilli(1_790_000_000_000 + parityRand.Int64N(1<<40))
			draft := newVettedSeedDraft(parityRand, rootKey, now)
			change.apply(draft)
			description := change.description
			wantCode := change.code
			// a second change as well, where two rules may answer and the
			// first in order does
			second := parityRand.IntN(3) == 0
			if second {
				other := changes[parityRand.IntN(len(changes))]
				other.apply(draft)
				description += " and " + other.description
			}
			envelope := draft.sign(t)
			envelopeBytes := vettedProtoBytes(t, envelope)

			code, want := vettedSeedCode(envelopeBytes, rootPublicKeys, networkHosts, now)
			if !second && code != wantCode {
				t.Fatalf("%s: the reference gives %q, want %q", description, code, wantCode)
			}
			codeCounts[code] += 1
			rootKeys := NewExtenderRootKeySet(rootPublicKeys...)
			judge := func(envelopeBytes []byte, rootKeys *ExtenderRootKeySet) (*ExtenderSeedBundle, string) {
				t.Helper()
				parsed, err := ParseExtenderSeedEnvelope(envelopeBytes)
				if err == nil {
					var bundle *ExtenderSeedBundle
					if bundle, err = VerifyExtenderSeed(parsed, rootKeys, networkHosts, now); err == nil {
						return bundle, ""
					}
				}
				if ExtenderSeedErrorCode(err) == "" {
					t.Fatalf("%s: refused with no code: %v", description, err)
				}
				return nil, ExtenderSeedErrorCode(err)
			}
			bundle, gotCode := judge(envelopeBytes, rootKeys)
			if gotCode != code {
				t.Fatalf("change %d, %s: refused as %q, the rules say %q\nenvelope %x\nat %d under %x", changeIndex, description, gotCode, code, envelopeBytes, now.UnixMilli(), rootPublicKeys)
			}
			for description, judged := range map[string]struct {
				rootPublicKeys []ed25519.PublicKey
				envelopeBytes  []byte
			}{
				"no root keys":       {envelopeBytes: envelopeBytes},
				"another root":       {rootPublicKeys: []ed25519.PublicKey{otherPublicKey}, envelopeBytes: envelopeBytes},
				"a truncated bundle": {rootPublicKeys: rootPublicKeys, envelopeBytes: envelopeBytes[:parityRand.IntN(len(envelopeBytes))]},
				"a changed bit":      {rootPublicKeys: rootPublicKeys, envelopeBytes: parityRand.flipBit(envelopeBytes)},
			} {
				wantCode, _ := vettedSeedCode(judged.envelopeBytes, judged.rootPublicKeys, networkHosts, now)
				if _, gotCode := judge(judged.envelopeBytes, NewExtenderRootKeySet(judged.rootPublicKeys...)); gotCode != wantCode {
					t.Fatalf("%s, with %s: refused as %q, the rules say %q\nenvelope %x", change.description, description, gotCode, wantCode, judged.envelopeBytes)
				}
			}

			// the publisher refuses the same shapes, judging no signature of
			// what it carries
			if draft.editBodyBytes == nil && draft.editEnvelope == nil {
				structuralCode := vettedSeedHeaderCode(draft.body)
				if structuralCode == "" {
					structuralCode, _ = vettedSeedContentsCode(draft.body, nil)
				}
				if draft.body.FormatVersion != 0 {
					signed, err := SignExtenderSeed(rootKey, draft.body)
					if ExtenderSeedErrorCode(err) != structuralCode || (err == nil) != (structuralCode == "") {
						t.Fatalf("%s: a publisher gives %v, the rules say %q", description, err, structuralCode)
					}
					if err == nil {
						keyHash := sha256.Sum256(rootPublicKey)
						signedBody := &protocol.ExtenderSeedBody{}
						if proto.Unmarshal(signed.Body, signedBody) != nil || !proto.Equal(signedBody, draft.body) ||
							!bytes.Equal(signed.KeyId, keyHash[:8]) ||
							!bytes.Equal(signed.Signature, ed25519.Sign(rootKey, slices.Concat([]byte(vettedSeedDomain), signed.Body))) {
							t.Fatalf("%s: a publisher signs %v", description, signed)
						}
					}
				}
			}
			if code != "" {
				continue
			}

			digest := sha256.Sum256(envelope.Body)
			if !bundle.SignerPublicKey.Equal(want.signer) || !bytes.Equal(bundle.BodyDigest, digest[:]) || !proto.Equal(bundle.Body, want.body) ||
				bundle.NetworkHost != vettedSeedHost(want.body.NetworkHost) || bundle.Sequence != want.body.Sequence ||
				bundle.IssueTime.UnixMilli() != int64(want.body.IssuedAtUnixMilli) || bundle.ExpireTime.UnixMilli() != int64(want.body.ExpiresAtUnixMilli) ||
				len(bundle.Records) != len(want.recordKeys) || len(bundle.Revocations) != len(want.revokedKeys) {
				t.Fatalf("%s: read as %+v", description, bundle)
			}
			unrevokedCount := 0
			for i, record := range bundle.Records {
				if !bytes.Equal(record.Body.PublicKey, want.recordKeys[i]) || record.Revoked != want.revoked[i] {
					t.Fatalf("%s: record %d of key %x is revoked %t, want key %x revoked %t", description, i, record.Body.PublicKey, record.Revoked, want.recordKeys[i], want.revoked[i])
				}
				if !record.Revoked {
					unrevokedCount += 1
				}
			}
			if len(bundle.UnrevokedRecords()) != unrevokedCount {
				t.Fatalf("%s: %d unrevoked records, want %d", description, len(bundle.UnrevokedRecords()), unrevokedCount)
			}

			// the text form is the prefix and the envelope in base64url
			text, err := EncodeExtenderSeedText(envelope)
			if err != nil {
				t.Fatal(err)
			}
			encoded, ok := strings.CutPrefix(text, "ur-seed:1:")
			decoded, err := base64.RawURLEncoding.DecodeString(encoded)
			readBack := &protocol.ExtenderSeedEnvelope{}
			if !ok || err != nil || proto.Unmarshal(decoded, readBack) != nil || !proto.Equal(readBack, envelope) {
				t.Fatalf("%s: text %q", description, text)
			}
			for _, artifact := range []string{"\n " + text + "\t\n", string(envelopeBytes)} {
				if parsed, err := ParseExtenderSeedArtifact([]byte(artifact)); err != nil || !proto.Equal(parsed, envelope) {
					t.Fatalf("%s: an artifact reads as %v, %v", description, parsed, err)
				}
			}
			for description, refused := range map[string]string{
				"a later version":    "ur-seed:2:" + encoded,
				"the unsigned share": "ur-ext:1:" + encoded,
				"no prefix":          encoded,
				"a standard base64":  "ur-seed:1:" + base64.StdEncoding.EncodeToString(append([]byte{0xfb, 0xff}, envelopeBytes...)),
				"a longer text":      "ur-seed:1:" + strings.Repeat("A", base64.RawURLEncoding.EncodedLen(64*1024)+1),
			} {
				if _, err := DecodeExtenderSeedText(refused); err == nil {
					t.Fatalf("%s decodes", description)
				}
			}
		}
	}
	// over the byte cap, before anything in it is read
	large := bytes.Repeat([]byte{0xff}, 64*1024+1)
	if _, err := ParseExtenderSeedEnvelope(large); ExtenderSeedErrorCode(err) != "too_large" {
		t.Fatalf("an envelope over the cap: %v", err)
	}
	if _, err := VerifyExtenderSeed(&protocol.ExtenderSeedEnvelope{Body: large}, NewExtenderRootKeySet(otherPublicKey), networkHosts, time.Now()); ExtenderSeedErrorCode(err) != "too_large" {
		t.Fatalf("a body over the cap: %v", err)
	}
	for _, code := range []string{"", "malformed", "too_large", "too_many", "signature", "foreign_network", "record_invalid", "gated_record", "revocation_invalid", "not_yet_valid", "expired"} {
		if codeCounts[code] == 0 {
			t.Errorf("no bundle ends in %q", code)
		}
	}
}

// The floor a network space's accepted bundles make: a higher sequence moves
// it, the same body again changes nothing, another body at it conflicts, and a
// lower one is a rollback, also below the configured minimum. A floor whose
// signer is no longer a root key is void, whether or not the change of keys is
// revalidated.
func TestExtenderSeedAcceptorMatchesAFloorModel(t *testing.T) {
	parityRand := newVettedParityRand(t)
	now := time.UnixMilli(1_790_000_000_000)
	type floor struct {
		sequence uint64
		digest   [32]byte
		signer   int
	}
	outcomeCounts := map[string]int{}
	for range 20 {
		minSequence := parityRand.Uint64N(3)
		store := NewExtenderSeedMemoryStore()
		newAcceptor := func() *ExtenderSeedAcceptor {
			return NewExtenderSeedAcceptor(store, &ExtenderSeedAcceptorSettings{
				Now:         func() time.Time { return now },
				MinSequence: minSequence,
			})
		}
		acceptor := newAcceptor()
		rootKeys := []ed25519.PrivateKey{}
		rootPublicKeys := []ed25519.PublicKey{}
		for range 3 {
			rootKey, rootPublicKey := parityRand.ed25519Key()
			rootKeys = append(rootKeys, rootKey)
			rootPublicKeys = append(rootPublicKeys, rootPublicKey)
		}
		networkHosts := []string{"one.parity.example", "two.parity.example"}
		floors := map[string]*floor{}
		// the root keys in force; the first stays
		trusted := []int{0, 1, 2}
		keySet := NewExtenderRootKeySet(rootPublicKeys...)
		for step := range 60 {
			if parityRand.IntN(10) == 0 {
				trusted = []int{0}
				trustedPublicKeys := []ed25519.PublicKey{rootPublicKeys[0]}
				for _, i := range []int{1, 2} {
					if parityRand.IntN(2) == 0 {
						trusted = append(trusted, i)
						trustedPublicKeys = append(trustedPublicKeys, rootPublicKeys[i])
					}
				}
				keySet = NewExtenderRootKeySet(trustedPublicKeys...)
				droppedCount := 0
				for networkHost, held := range floors {
					if !slices.Contains(trusted, held.signer) {
						delete(floors, networkHost)
						droppedCount += 1
					}
				}
				// with no revalidation, every other operation must read a void
				// floor as gone
				if parityRand.IntN(2) == 0 {
					if got, err := acceptor.Revalidate(keySet); err != nil || got != droppedCount {
						t.Fatalf("step %d: %d floors dropped (%v), want %d", step, got, err, droppedCount)
					}
				}
			}
			if parityRand.IntN(10) == 0 {
				// a restart reads the state back
				acceptor = newAcceptor()
			}
			signer := trusted[parityRand.IntN(len(trusted))]
			networkHost := networkHosts[parityRand.IntN(len(networkHosts))]
			body := &protocol.ExtenderSeedBody{
				FormatVersion:      1,
				NetworkHost:        networkHost,
				Sequence:           1 + parityRand.Uint64N(6),
				IssuedAtUnixMilli:  uint64(now.UnixMilli()) - parityRand.Uint64N(2),
				ExpiresAtUnixMilli: uint64(now.UnixMilli()) + 1,
			}
			bodyBytes := vettedProtoBytes(t, body)
			envelope := &protocol.ExtenderSeedEnvelope{
				Body:      bodyBytes,
				Signature: ed25519.Sign(rootKeys[signer], slices.Concat([]byte(vettedSeedDomain), bodyBytes)),
			}
			bundle, err := VerifyExtenderSeed(envelope, keySet, networkHosts, now)
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(bodyBytes)
			held := floors[networkHost]
			want := "accepted"
			switch {
			case body.Sequence < minSequence, held != nil && body.Sequence < held.sequence:
				want = "rollback"
			case held != nil && body.Sequence == held.sequence && digest == held.digest:
				want = "identical"
			case held != nil && body.Sequence == held.sequence:
				want = "conflict"
			default:
				floors[networkHost] = &floor{sequence: body.Sequence, digest: digest, signer: signer}
			}
			outcome, err := acceptor.Accept(bundle, keySet)
			if err != nil {
				outcome = ExtenderSeedErrorCode(err)
			}
			if outcome != want {
				t.Fatalf("step %d: sequence %d on %+v: %q, want %q", step, body.Sequence, held, outcome, want)
			}
			outcomeCounts[outcome] += 1
			for _, networkHost := range networkHosts {
				sequence, err := acceptor.Sequence(networkHost, keySet)
				stored, storedErr := acceptor.Stored(networkHost, keySet, networkHosts, now)
				held := floors[networkHost]
				if err != nil || storedErr != nil || held == nil && (sequence != 0 || stored != nil) ||
					held != nil && (sequence != held.sequence || stored == nil || !bytes.Equal(stored.BodyDigest, held.digest[:])) {
					t.Fatalf("step %d: %s holds sequence %d (%v, %v), want %+v", step, networkHost, sequence, err, storedErr, held)
				}
			}

			// a bundle that does not carry what it claims moves nothing
			forged := *bundle
			forged.Sequence = 1 << 40
			if _, err := acceptor.Accept(&forged, keySet); ExtenderSeedErrorCode(err) != "malformed" {
				t.Fatalf("step %d: a bundle of another sequence than its body: %v", step, err)
			}
			forged = *bundle
			forged.Envelope = &protocol.ExtenderSeedEnvelope{Body: bodyBytes, Signature: parityRand.flipBit(envelope.Signature)}
			if _, err := acceptor.Accept(&forged, keySet); ExtenderSeedErrorCode(err) != "signature" {
				t.Fatalf("step %d: a bundle with a changed signature: %v", step, err)
			}
		}
	}
	for _, outcome := range []string{"accepted", "identical", "conflict", "rollback"} {
		if outcomeCounts[outcome] < 10 {
			t.Errorf("%d bundles end in %q", outcomeCounts[outcome], outcome)
		}
	}
}
