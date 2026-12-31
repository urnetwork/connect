package connect

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The store's format (E1). A save assembles the envelope from cached
// encodings rather than with json.Marshal, and the envelope is held to be the
// json.Marshal of the same state byte for byte, so a store this build writes
// loads on every build before it and a store any of them wrote loads here.

// The envelope json.Marshal makes of the state the directory holds, built as
// every build before the cached encodings built it: the reference a save is
// held to.
func testExtenderDirectoryJsonEnvelope(t *testing.T, directory *ExtenderDirectory) []byte {
	t.Helper()
	now := directory.settings.Now()

	directory.stateLock.Lock()
	defer directory.stateLock.Unlock()

	state := &extenderDirectoryStoreState{
		Version:   ExtenderDirectoryStoreVersion,
		Records:   []*extenderDirectoryStoreRecord{},
		Addresses: []*extenderDirectoryStoreAddress{},
	}
	for keyHex, keyRecord := range directory.keyHexRecords {
		storeRecord := &extenderDirectoryStoreRecord{
			PublicKey: keyHex,
		}
		if keyRecord.record != nil {
			recordBytes, err := proto.Marshal(keyRecord.record)
			if err != nil {
				t.Fatal(err)
			}
			storeRecord.Record = recordBytes
			if keyRecord.seed {
				storeRecord.RecordSource = ExtenderSourceSeed
			}
			storeRecord.RecordPostQuantum = keyRecord.recordPostQuantumOutcome
		}
		if keyRecord.revocation != nil {
			revocationBytes, err := proto.Marshal(keyRecord.revocation)
			if err != nil {
				t.Fatal(err)
			}
			storeRecord.Revocation = revocationBytes
			storeRecord.RevocationPostQuantum = keyRecord.revocationPostQuantumOutcome
		}
		state.Records = append(state.Records, storeRecord)
	}
	slices.SortFunc(state.Records, func(a *extenderDirectoryStoreRecord, b *extenderDirectoryStoreRecord) int {
		return strings.Compare(a.PublicKey, b.PublicKey)
	})
	for _, address := range directory.ipAddresses {
		state.Addresses = append(state.Addresses, &extenderDirectoryStoreAddress{
			Ip:                      address.ip.String(),
			Source:                  address.source,
			PublicKey:               address.publicKeyHex,
			AddTimeMs:               extenderTimeMs(address.addTime),
			SuccessCount:            address.successCount,
			FailureCount:            address.failureCount,
			LastSuccessTimeMs:       extenderTimeMs(address.lastSuccessTime),
			LastFailureTimeMs:       extenderTimeMs(address.lastFailureTime),
			FirstFailureTimeMs:      extenderTimeMs(address.firstFailureTime),
			ConsecutiveFailureCount: address.consecutiveFailureCount,
			HoldUntilTimeMs:         extenderTimeMs(address.holdUntilTime),
			LastUseTimeMs:           extenderTimeMs(address.lastUseTime),
		})
	}
	slices.SortFunc(state.Addresses, func(a *extenderDirectoryStoreAddress, b *extenderDirectoryStoreAddress) int {
		return strings.Compare(a.Ip, b.Ip)
	})
	if directory.countryHint != "" && directory.countryHintWithinMaxAge(directory.countryHintTime, now) {
		countryHintBytes, err := json.Marshal(&extenderDirectoryStoreCountryHint{
			Version:     extenderDirectoryStoreCountryHintVersion,
			CountryCode: directory.countryHint,
			TimeMs:      extenderTimeMs(directory.countryHintTime),
		})
		if err != nil {
			t.Fatal(err)
		}
		state.CountryHint = countryHintBytes
	}
	if directory.platformCoordinates != nil {
		platformHintBytes, err := json.Marshal(&extenderDirectoryStorePlatformHint{
			Version:     extenderDirectoryStorePlatformHintVersion,
			Coordinates: directory.platformCoordinates,
		})
		if err != nil {
			t.Fatal(err)
		}
		state.PlatformHint = platformHintBytes
	}
	stateBytes, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return stateBytes
}

// The signed messages a format directory was given, by hex key.
type testFormatMessages struct {
	keyHexRecords     map[string]*protocol.ExtenderRecord
	keyHexRevocations map[string]*protocol.ExtenderRevocation
}

// A directory holding one of every kind of entry the store keeps -- a record
// with two addresses and a post-quantum proof, which an extender's directory
// keeps (KeepPostQuantumProofs), each message with the outcome of its PQ-on
// check, a seed record, a revoked
// record, a revocation with no record, a dns address, a manual one, local
// evidence, the operator's country and its platform -- closed, so its last
// save is in `store`. It has no root keys: a directory that loads its store
// keeps every record without them.
func newTestFormatDirectory(
	t *testing.T,
	clock *testClock,
	store ExtenderDirectoryStore,
) (*ExtenderDirectory, *testFormatMessages) {
	t.Helper()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.Store = store
		settings.KeepPostQuantumProofs = true
	})
	// a PQ-on check in log mode, which applies each message whatever its
	// outcome: malformed for the made-up proofs, unavailable for none
	directory.SetPostQuantumPolicy(newPlatformAuthTestPolicy(t, platformAuthTestKey(t, 0x01), nil))
	messages := &testFormatMessages{
		keyHexRecords:     map[string]*protocol.ExtenderRecord{},
		keyHexRevocations: map[string]*protocol.ExtenderRevocation{},
	}
	applyRecord := func(source string, proof []byte, addresses ...*protocol.ExtenderAddress) ed25519.PublicKey {
		publicKey := newTestExtenderKey(t)
		record := signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(24*time.Hour), addresses...)
		record.PostQuantumProof = proof
		if _, err := directory.ApplyRecord(record, source); err != nil {
			t.Fatal(err)
		}
		messages.keyHexRecords[hex.EncodeToString(publicKey)] = record
		return publicKey
	}
	applyRevocation := func(publicKey ed25519.PublicKey) {
		revocation := signTestRevocation(t, rootPrivateKey, publicKey, clock.Now())
		revocation.PostQuantumProof = bytes.Repeat([]byte{0x5A}, 96)
		if _, err := directory.ApplyRevocation(revocation); err != nil {
			t.Fatal(err)
		}
		messages.keyHexRevocations[hex.EncodeToString(publicKey)] = revocation
	}

	feedIp := netip.MustParseAddr("192.0.2.30")
	manualIp := netip.MustParseAddr("192.0.2.34")
	applyRecord(
		ExtenderSourceFeed,
		bytes.Repeat([]byte{0xC3}, 4700),
		testExtenderAddress(feedIp.String()),
		testExtenderAddress("2001:db8::30"),
	)
	applyRecord(ExtenderSourceSeed, nil, testExtenderAddress("192.0.2.31"))
	clock.advance(time.Second)
	applyRevocation(applyRecord(ExtenderSourceGossip, nil, testExtenderAddress("192.0.2.32")))
	applyRevocation(newTestExtenderKey(t))
	directory.AddBootstrap(netip.MustParseAddr("192.0.2.33"), ExtenderSourceDns)
	directory.AddManual(manualIp)
	clock.advance(time.Second)
	directory.RecordSuccess(feedIp, ExtenderConnectModeTcpTls)
	directory.RecordFailure(manualIp, ExtenderConnectModeQuic)
	directory.SetInUse(feedIp, 1)
	directory.SetLocationHint("de", testPathPoint(52.5, 13.4), testPathPoint(37.5, -122))
	directory.endSaveLoop()
	// the root keys go, so a directory that loads the store is judged alike
	func() {
		directory.stateLock.Lock()
		defer directory.stateLock.Unlock()
		directory.rootKeySet = NewExtenderRootKeySet()
	}()
	return directory, messages
}

// A directory that loads `stateBytes` and nothing else, with no root keys, so
// it keeps every record it loads, and that keeps post-quantum proofs, so it
// keeps every message whole.
func newTestLoadedDirectory(t *testing.T, clock *testClock, stateBytes []byte) (*ExtenderDirectory, *testExtenderDirectoryStore) {
	t.Helper()
	store := newTestExtenderDirectoryStore()
	store.stateBytes = stateBytes
	settings := DefaultExtenderDirectorySettings()
	settings.Now = clock.Now
	settings.NetworkHosts = []string{testExtenderNetworkHost}
	settings.Store = store
	settings.KeepPostQuantumProofs = true
	ctx, cancel := context.WithCancel(context.Background())
	directory := NewExtenderDirectory(ctx, settings)
	t.Cleanup(func() {
		directory.Close()
		cancel()
	})
	return directory, store
}

// The fields of the envelope and of a stored identity are the ones the save
// writes by hand (extenderDirectoryStoreDocument.emit); a field added to
// either is added there too, and here.
func TestExtenderDirectoryStoreEnvelopeFieldsAreTheOnesSaveWrites(t *testing.T) {
	cases := []struct {
		storeType  reflect.Type
		expectTags []string
	}{
		{
			storeType:  reflect.TypeFor[extenderDirectoryStoreState](),
			expectTags: []string{"version", "records", "addresses", "country_hint,omitempty", "platform_hint,omitempty"},
		},
		{
			storeType:  reflect.TypeFor[extenderDirectoryStoreRecord](),
			expectTags: []string{"public_key", "record,omitempty", "revocation,omitempty", "record_source,omitempty", "record_post_quantum,omitempty", "revocation_post_quantum,omitempty"},
		},
	}
	for _, c := range cases {
		tags := []string{}
		for i := range c.storeType.NumField() {
			tags = append(tags, c.storeType.Field(i).Tag.Get("json"))
		}
		if !slices.Equal(tags, c.expectTags) {
			t.Errorf("%s fields = %q, expected %q", c.storeType.Name(), tags, c.expectTags)
		}
	}
}

// What a save writes, through Save or as a stream, is the json.Marshal of the
// same state byte for byte, and an earlier build's load -- encoding/json into
// the envelope, proto.Unmarshal of each message -- reads back every message.
func TestExtenderDirectoryStoreMatchesTheJsonEnvelope(t *testing.T) {
	store := newTestExtenderDirectoryStore()
	directory, messages := newTestFormatDirectory(t, newTestClock(), store)
	_, stateBytes := store.counts()
	assertTestSameBytes(t, "saved", stateBytes, testExtenderDirectoryJsonEnvelope(t, directory))

	streamStore := &testExtenderDirectoryStreamStore{capture: true}
	streamDirectory, _ := newTestFormatDirectory(t, newTestClock(), streamStore)
	if streamStore.streamCount == 0 || streamStore.saveCount != 0 {
		t.Fatalf("streams = %d and saves = %d, expected every save streamed", streamStore.streamCount, streamStore.saveCount)
	}
	assertTestSameBytes(t, "streamed", streamStore.stateBytes, testExtenderDirectoryJsonEnvelope(t, streamDirectory))

	// each outcome field is written, so the reference holds the save to it
	for _, field := range []string{`"record_post_quantum":"malformed"`, `"record_post_quantum":"unavailable"`, `"revocation_post_quantum":"malformed"`} {
		if !bytes.Contains(stateBytes, []byte(field)) {
			t.Fatalf("the envelope has no %s", field)
		}
	}

	state := &extenderDirectoryStoreState{}
	if err := json.Unmarshal(stateBytes, state); err != nil {
		t.Fatal(err)
	}
	if len(state.Records) != len(messages.keyHexRecords)+1 {
		t.Fatalf("stored identities = %d, expected %d", len(state.Records), len(messages.keyHexRecords)+1)
	}
	if len(state.Addresses) != 6 {
		t.Fatalf("stored addresses = %d, expected 6", len(state.Addresses))
	}
	for _, storeRecord := range state.Records {
		if record := messages.keyHexRecords[storeRecord.PublicKey]; record != nil {
			storedRecord := &protocol.ExtenderRecord{}
			if err := proto.Unmarshal(storeRecord.Record, storedRecord); err != nil || !proto.Equal(storedRecord, record) {
				t.Errorf("%s: the stored record is not the one applied (err = %v)", storeRecord.PublicKey, err)
			}
		} else if 0 < len(storeRecord.Record) {
			t.Errorf("%s: a record is stored for a key that had none", storeRecord.PublicKey)
		}
		if revocation := messages.keyHexRevocations[storeRecord.PublicKey]; revocation != nil {
			storedRevocation := &protocol.ExtenderRevocation{}
			if err := proto.Unmarshal(storeRecord.Revocation, storedRevocation); err != nil || !proto.Equal(storedRevocation, revocation) {
				t.Errorf("%s: the stored revocation is not the one applied (err = %v)", storeRecord.PublicKey, err)
			}
		} else if 0 < len(storeRecord.Revocation) {
			t.Errorf("%s: a revocation is stored for a key that had none", storeRecord.PublicKey)
		}
	}

	// the envelope in one buffer is allocated at its exact size, and the
	// stream of the same document is the same bytes
	document := &extenderDirectoryStoreDocument{
		countryHintBytes:  state.CountryHint,
		platformHintBytes: state.PlatformHint,
	}
	for _, storeRecord := range state.Records {
		document.records = append(document.records, *storeRecord)
	}
	addressesBytes, err := json.Marshal(state.Addresses)
	if err != nil {
		t.Fatal(err)
	}
	document.addressesBytes = addressesBytes
	documentBytes := document.bytes()
	if !bytes.Equal(documentBytes, stateBytes) || cap(documentBytes) != len(documentBytes) {
		t.Fatalf("the document is %d bytes in a buffer of %d, expected the %d bytes saved in a buffer their size", len(documentBytes), cap(documentBytes), len(stateBytes))
	}
	streamBuffer := &bytes.Buffer{}
	if err := document.writeTo(streamBuffer); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(streamBuffer.Bytes(), stateBytes) {
		t.Fatal("the document's stream is not the bytes saved")
	}
}

// An envelope json.Marshal made -- what every earlier build wrote -- loads
// whole, and a save of a change the store does not hold writes it back byte
// for byte.
func TestExtenderDirectoryLoadsTheJsonEnvelope(t *testing.T) {
	clock := newTestClock()
	directory, messages := newTestFormatDirectory(t, clock, newTestExtenderDirectoryStore())
	stateBytes := testExtenderDirectoryJsonEnvelope(t, directory)
	loaded, loadedStore := newTestLoadedDirectory(t, clock, stateBytes)

	func() {
		loaded.stateLock.Lock()
		defer loaded.stateLock.Unlock()
		directory.stateLock.Lock()
		defer directory.stateLock.Unlock()

		if len(loaded.keyHexRecords) != len(directory.keyHexRecords) {
			t.Fatalf("loaded identities = %d, expected %d", len(loaded.keyHexRecords), len(directory.keyHexRecords))
		}
		for keyHex, keyRecord := range directory.keyHexRecords {
			loadedKeyRecord := loaded.keyHexRecords[keyHex]
			switch {
			case loadedKeyRecord == nil:
				t.Fatalf("%s did not load", keyHex)
			case !proto.Equal(loadedKeyRecord.record, keyRecord.record):
				t.Errorf("%s: the loaded record is not the saved one", keyHex)
			case !proto.Equal(loadedKeyRecord.revocation, keyRecord.revocation):
				t.Errorf("%s: the loaded revocation is not the saved one", keyHex)
			case loadedKeyRecord.seed != keyRecord.seed:
				t.Errorf("%s: seed = %t, expected %t", keyHex, loadedKeyRecord.seed, keyRecord.seed)
			case loadedKeyRecord.recordPostQuantumOutcome != keyRecord.recordPostQuantumOutcome ||
				loadedKeyRecord.revocationPostQuantumOutcome != keyRecord.revocationPostQuantumOutcome:
				t.Errorf(
					"%s: post-quantum outcomes %q and %q, expected %q and %q",
					keyHex,
					loadedKeyRecord.recordPostQuantumOutcome,
					loadedKeyRecord.revocationPostQuantumOutcome,
					keyRecord.recordPostQuantumOutcome,
					keyRecord.revocationPostQuantumOutcome,
				)
			}
		}
		for keyHex, record := range messages.keyHexRecords {
			if !proto.Equal(loaded.keyHexRecords[keyHex].record, record) {
				t.Errorf("%s: the loaded record is not the one applied", keyHex)
			}
		}
		if len(loaded.ipAddresses) != len(directory.ipAddresses) {
			t.Fatalf("loaded addresses = %d, expected %d", len(loaded.ipAddresses), len(directory.ipAddresses))
		}
		for ip, address := range directory.ipAddresses {
			loadedAddress := loaded.ipAddresses[ip]
			if loadedAddress == nil {
				t.Fatalf("%s did not load", ip)
			}
			if loadedAddress.source != address.source ||
				loadedAddress.publicKeyHex != address.publicKeyHex ||
				loadedAddress.successCount != address.successCount ||
				loadedAddress.failureCount != address.failureCount ||
				!loadedAddress.lastUseTime.Equal(address.lastUseTime) ||
				!loadedAddress.holdUntilTime.Equal(address.holdUntilTime) {
				t.Errorf("%s: loaded %+v, expected %+v", ip, loadedAddress, address)
			}
		}
		if loaded.countryHint != directory.countryHint || !loaded.countryHintTime.Equal(directory.countryHintTime) {
			t.Errorf("loaded country %q at %s, expected %q at %s", loaded.countryHint, loaded.countryHintTime, directory.countryHint, directory.countryHintTime)
		}
		if loaded.platformCoordinates == nil || *loaded.platformCoordinates != *directory.platformCoordinates {
			t.Errorf("loaded platform %v, expected %v", loaded.platformCoordinates, directory.platformCoordinates)
		}
	}()

	// a latency sample is not stored, so the write it causes is the envelope
	// as it was loaded
	loaded.RecordLatency(netip.MustParseAddr("192.0.2.30"), 20*time.Millisecond, false)
	loaded.Close()
	saveCount, savedBytes := loadedStore.counts()
	if saveCount != 1 {
		t.Fatalf("saves = %d, expected 1", saveCount)
	}
	assertTestSameBytes(t, "saved after the load", savedBytes, stateBytes)
}

// Fails unless `got` is `expect`, naming where they part.
func assertTestSameBytes(t *testing.T, name string, got []byte, expect []byte) {
	t.Helper()
	if bytes.Equal(got, expect) {
		return
	}
	i := 0
	for i < len(got) && i < len(expect) && got[i] == expect[i] {
		i += 1
	}
	context := func(b []byte) string {
		return string(b[max(0, i-40):min(len(b), i+40)])
	}
	t.Fatalf(
		"%s is %d bytes and the json envelope %d, parting at byte %d:\n%s\nexpected\n%s",
		name,
		len(got),
		len(expect),
		i,
		context(got),
		context(expect),
	)
}

// Whether every byte of `field` lies inside `encoding`.
func testBytesWithin(field []byte, encoding []byte) bool {
	if len(field) == 0 {
		return true
	}
	start := uintptr(unsafe.Pointer(unsafe.SliceData(encoding)))
	fieldStart := uintptr(unsafe.Pointer(unsafe.SliceData(field)))
	return start <= fieldStart && fieldStart+uintptr(len(field)) <= start+uintptr(len(encoding))
}

// After a save each record and revocation the directory holds is equal to the
// one applied and is a view of its cached encoding, its byte fields inside
// the encoding and capped at their own length, so the directory holds those
// bytes once; a directory that loads the store holds views of the bytes it
// decoded in the same way.
func TestExtenderDirectorySavedRecordsAliasTheirEncoding(t *testing.T) {
	clock := newTestClock()
	store := newTestExtenderDirectoryStore()
	directory, messages := newTestFormatDirectory(t, clock, store)
	_, stateBytes := store.counts()
	loaded, _ := newTestLoadedDirectory(t, clock, stateBytes)
	for _, d := range []*ExtenderDirectory{directory, loaded} {
		func() {
			d.stateLock.Lock()
			defer d.stateLock.Unlock()

			for keyHex, keyRecord := range d.keyHexRecords {
				if record := messages.keyHexRecords[keyHex]; record != nil {
					if keyRecord.storeRecord != keyRecord.record || !proto.Equal(keyRecord.record, record) {
						t.Fatalf("%s: the record is not the cached one, equal to the one applied", keyHex)
					}
					for _, field := range [][]byte{
						keyRecord.record.Body,
						keyRecord.record.RootSignature,
						keyRecord.record.RootKeyId,
						keyRecord.record.PostQuantumProof,
					} {
						if !testBytesWithin(field, keyRecord.storeRecordBytes) || cap(field) != len(field) {
							t.Fatalf("%s: a record field is not a capped view of its encoding", keyHex)
						}
					}
				}
				if revocation := messages.keyHexRevocations[keyHex]; revocation != nil {
					if keyRecord.storeRevocation != keyRecord.revocation || !proto.Equal(keyRecord.revocation, revocation) {
						t.Fatalf("%s: the revocation is not the cached one, equal to the one applied", keyHex)
					}
					for _, field := range [][]byte{
						keyRecord.revocation.Body,
						keyRecord.revocation.RootSignature,
						keyRecord.revocation.RootKeyId,
						keyRecord.revocation.PostQuantumProof,
					} {
						if !testBytesWithin(field, keyRecord.storeRevocationBytes) || cap(field) != len(field) {
							t.Fatalf("%s: a revocation field is not a capped view of its encoding", keyHex)
						}
					}
				}
			}
		}()
	}
}

// The aliasing decode reads an ExtenderRecord and an ExtenderRevocation as
// proto.Unmarshal does -- a field given twice takes its last value, an empty
// one is nil -- and gives up on anything else, which the store's load then
// decodes with proto.Unmarshal.
func TestExtenderSignedMessageFieldsDecodeAsProtoDoes(t *testing.T) {
	field := func(b []byte, number protowire.Number, value []byte) []byte {
		b = protowire.AppendTag(b, number, protowire.BytesType)
		return protowire.AppendBytes(b, value)
	}
	whole := []byte{}
	whole = field(whole, 1, []byte("body"))
	whole = field(whole, 2, bytes.Repeat([]byte{0x01}, 64))
	whole = field(whole, 3, []byte{0x02, 0x03})
	whole = field(whole, 4, bytes.Repeat([]byte{0x04}, 4700))
	repeated := field(field([]byte{}, 1, []byte("first")), 1, []byte("last"))
	empty := field(field([]byte{}, 2, []byte("signature")), 1, []byte{})
	unknown := field(slices.Clone(whole), 5, []byte("a newer field"))
	varint := protowire.AppendVarint(protowire.AppendTag([]byte{}, 1, protowire.VarintType), 7)
	truncated := whole[:len(whole)-1]

	cases := []struct {
		name          string
		messageBytes  []byte
		expectAliased bool
		// whether proto.Unmarshal reads it
		expectDecoded bool
	}{
		{name: "whole", messageBytes: whole, expectAliased: true, expectDecoded: true},
		{name: "none", messageBytes: []byte{}, expectAliased: true, expectDecoded: true},
		{name: "repeated", messageBytes: repeated, expectAliased: true, expectDecoded: true},
		{name: "empty", messageBytes: empty, expectAliased: true, expectDecoded: true},
		{name: "unknown", messageBytes: unknown, expectAliased: false, expectDecoded: true},
		// proto.Unmarshal keeps a field of the wrong wire type as an unknown one
		{name: "varint", messageBytes: varint, expectAliased: false, expectDecoded: true},
		{name: "truncated", messageBytes: truncated, expectAliased: false, expectDecoded: false},
	}
	for _, c := range cases {
		expectRecord := &protocol.ExtenderRecord{}
		recordErr := proto.Unmarshal(c.messageBytes, expectRecord)
		expectRevocation := &protocol.ExtenderRevocation{}
		revocationErr := proto.Unmarshal(c.messageBytes, expectRevocation)
		if (recordErr == nil) != c.expectDecoded || (revocationErr == nil) != c.expectDecoded {
			t.Fatalf("%s: proto.Unmarshal errs = %v and %v", c.name, recordErr, revocationErr)
		}

		record, recordAliased := extenderRecordAliasing(c.messageBytes)
		revocation, revocationAliased := extenderRevocationAliasing(c.messageBytes)
		if recordAliased != c.expectAliased || revocationAliased != c.expectAliased {
			t.Fatalf("%s: aliased = %t and %t, expected %t", c.name, recordAliased, revocationAliased, c.expectAliased)
		}
		if c.expectAliased {
			if !proto.Equal(record, expectRecord) || !proto.Equal(revocation, expectRevocation) {
				t.Errorf("%s: the aliased messages are not proto.Unmarshal's", c.name)
			}
			for i, pair := range [][2][]byte{
				{record.Body, expectRecord.Body},
				{record.RootSignature, expectRecord.RootSignature},
				{record.RootKeyId, expectRecord.RootKeyId},
				{record.PostQuantumProof, expectRecord.PostQuantumProof},
			} {
				if (pair[0] == nil) != (pair[1] == nil) || !testBytesWithin(pair[0], c.messageBytes) {
					t.Errorf("%s: field %d is not proto.Unmarshal's, as a view of the encoding", c.name, i+1)
				}
			}
		}

		// what the load decodes, aliased or not
		storeRecord := extenderRecordFromStoreBytes(c.messageBytes)
		storeRevocation := extenderRevocationFromStoreBytes(c.messageBytes)
		if c.expectDecoded {
			if !proto.Equal(storeRecord, expectRecord) || !proto.Equal(storeRevocation, expectRevocation) {
				t.Errorf("%s: the load decodes other messages than proto.Unmarshal", c.name)
			}
		} else if storeRecord != nil || storeRevocation != nil {
			t.Errorf("%s: the load decodes what proto.Unmarshal refuses", c.name)
		}
	}
}

// The aliasing decode names the fields of ExtenderRecord and ExtenderRevocation
// by number (extenderSignedMessageFields): both carry exactly these four
// singular byte fields. A field added to either is added there too, or every
// message that carries it is held twice, beside its encoding.
func TestExtenderSignedMessagesCarryTheFourAliasedFields(t *testing.T) {
	expectNames := []protoreflect.Name{"Body", "RootSignature", "RootKeyId", "PostQuantumProof"}
	for _, message := range []proto.Message{&protocol.ExtenderRecord{}, &protocol.ExtenderRevocation{}} {
		descriptor := message.ProtoReflect().Descriptor()
		fields := descriptor.Fields()
		if fields.Len() != len(expectNames) {
			t.Fatalf("%s has %d fields, expected %d", descriptor.Name(), fields.Len(), len(expectNames))
		}
		for i, expectName := range expectNames {
			field := fields.ByNumber(protowire.Number(i + 1))
			if field == nil || field.Name() != expectName || field.Kind() != protoreflect.BytesKind ||
				field.Cardinality() == protoreflect.Repeated || field.ContainingOneof() != nil {
				t.Errorf("%s field %d is %v, expected the singular bytes %s", descriptor.Name(), i+1, field, expectName)
			}
		}
	}
}

// A record or revocation replaced or dropped is encoded again by the next
// save, so what a save writes is always what the directory holds: a newer
// record, its source, a revocation, a newer one, and a record dropped while
// its revocation stays.
func TestExtenderDirectorySaveEncodesAReplacedMessageAgain(t *testing.T) {
	clock := newTestClock()
	store := newTestExtenderDirectoryStore()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.Store = store
		settings.MaxExpiredRecordCount = 0
	})
	// the saves below are this test's alone
	directory.endSaveLoop()
	publicKey := newTestExtenderKey(t)
	keyHex := hex.EncodeToString(publicKey)
	ip := testExtenderAddress("192.0.2.40")
	stored := func(when string) *extenderDirectoryStoreRecord {
		t.Helper()
		directory.save()
		_, stateBytes := store.counts()
		state := &extenderDirectoryStoreState{}
		if err := json.Unmarshal(stateBytes, state); err != nil {
			t.Fatal(err)
		}
		for _, storeRecord := range state.Records {
			if storeRecord.PublicKey == keyHex {
				return storeRecord
			}
		}
		t.Fatalf("%s: the key is not stored", when)
		return nil
	}
	assertStored := func(when string, storeRecord *extenderDirectoryStoreRecord, record *protocol.ExtenderRecord, recordSource string, revocation *protocol.ExtenderRevocation) {
		t.Helper()
		storedRecord := &protocol.ExtenderRecord{}
		if err := proto.Unmarshal(storeRecord.Record, storedRecord); err != nil {
			t.Fatal(err)
		}
		if (record == nil) != (len(storeRecord.Record) == 0) || (record != nil && !proto.Equal(storedRecord, record)) {
			t.Fatalf("%s: the stored record is not the one held", when)
		}
		if storeRecord.RecordSource != recordSource {
			t.Fatalf("%s: record source = %q, expected %q", when, storeRecord.RecordSource, recordSource)
		}
		storedRevocation := &protocol.ExtenderRevocation{}
		if err := proto.Unmarshal(storeRecord.Revocation, storedRevocation); err != nil {
			t.Fatal(err)
		}
		if (revocation == nil) != (len(storeRecord.Revocation) == 0) || (revocation != nil && !proto.Equal(storedRevocation, revocation)) {
			t.Fatalf("%s: the stored revocation is not the one held", when)
		}
	}

	// a revocation older than every record, so the records are not revoked
	firstRevocation := signTestRevocation(t, rootPrivateKey, publicKey, clock.Now())
	if _, err := directory.ApplyRevocation(firstRevocation); err != nil {
		t.Fatal(err)
	}
	assertStored("a revocation", stored("a revocation"), nil, "", firstRevocation)

	clock.advance(time.Minute)
	seedRecord := signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(time.Hour), ip)
	if _, err := directory.ApplyRecord(seedRecord, ExtenderSourceSeed); err != nil {
		t.Fatal(err)
	}
	assertStored("a seed record", stored("a seed record"), seedRecord, ExtenderSourceSeed, firstRevocation)

	clock.advance(time.Minute)
	feedRecord := signTestRecord(t, rootPrivateKey, publicKey, clock.Now(), clock.Now().Add(time.Hour), ip)
	if _, err := directory.ApplyRecord(feedRecord, ExtenderSourceFeed); err != nil {
		t.Fatal(err)
	}
	assertStored("a newer record", stored("a newer record"), feedRecord, "", firstRevocation)

	// a newer revocation still older than the record
	secondRevocation := signTestRevocation(t, rootPrivateKey, publicKey, clock.Now().Add(-time.Second))
	if _, err := directory.ApplyRevocation(secondRevocation); err != nil {
		t.Fatal(err)
	}
	assertStored("a newer revocation", stored("a newer revocation"), feedRecord, "", secondRevocation)

	// the record expires and none is retained: it goes, the revocation stays
	clock.advance(2 * time.Hour)
	if !directory.Expire(clock.Now()) {
		t.Fatal("expire changed nothing")
	}
	assertStored("an expired record", stored("an expired record"), nil, "", secondRevocation)
}
