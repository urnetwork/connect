// The feed as an open channel of the tiered directory (EXTENDER.md Q1, Q2):
// the sample and the stream are bound to the client's vantage, and the gated
// tier is never served. The clock is pinned on every directory here, so the
// epoch never turns under a test.

package gossip

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
)

// A directory whose clock never moves.
func newTestPinnedDirectory(t *testing.T, rootKey *testKey) *connect.ExtenderDirectory {
	t.Helper()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	settings := connect.DefaultExtenderDirectorySettings()
	settings.NetworkHosts = []string{testNetworkHost}
	settings.Now = func() time.Time {
		return now
	}
	ctx, cancel := context.WithCancel(context.Background())
	directory := connect.NewExtenderDirectory(ctx, settings)
	directory.SetRootKeys(connect.NewExtenderRootKeySet(rootKey.publicKey))
	t.Cleanup(func() {
		directory.Close()
		cancel()
	})
	return directory
}

// A pipe end that reports a remote address, which is what the feed server
// takes the client's vantage from.
type testAddrConn struct {
	net.Conn
	remoteAddr net.Addr
}

func (self *testAddrConn) RemoteAddr() net.Addr {
	return self.remoteAddr
}

// One served stream from a client at `remote`, with the request sent.
func newTestFeedClientAt(
	t *testing.T,
	feed *FeedServer,
	remote string,
	request *protocol.ExtenderFeedRequest,
) *testFeedClient {
	t.Helper()
	remoteAddr, err := net.ResolveTCPAddr("tcp", remote)
	if err != nil {
		t.Fatal(err)
	}
	clientConn, serverConn := net.Pipe()
	client := &testFeedClient{
		conn: clientConn,
		done: make(chan struct{}),
	}
	go func() {
		defer close(client.done)
		defer serverConn.Close()
		feed.Serve(&testAddrConn{Conn: serverConn, remoteAddr: remoteAddr})
	}()
	t.Cleanup(func() {
		clientConn.Close()
		<-client.done
	})
	if err := connect.WriteExtenderFeedRequest(client.conn, request); err != nil {
		t.Fatal(err)
	}
	return client
}

// The key of each record frame, hex, in order.
func frameKeyHexes(t *testing.T, directory *connect.ExtenderDirectory, frames []*protocol.ExtenderFeedFrame) []string {
	t.Helper()
	keyHexes := []string{}
	for _, frame := range frames {
		if frame.GetRecord() == nil {
			continue
		}
		body, err := directory.RootKeys().VerifyRecord(frame.GetRecord())
		if err != nil {
			t.Fatal(err)
		}
		keyHexes = append(keyHexes, hex.EncodeToString(body.PublicKey))
	}
	return keyHexes
}

// Applies `count` open records and returns their keys, hex and sorted.
func applyTestOpenFeedRecords(t *testing.T, directory *connect.ExtenderDirectory, rootKey *testKey, count int, octet int) []string {
	t.Helper()
	keyHexes := []string{}
	for i := range count {
		extenderKey := newTestKey(t)
		applyTestFeedRecord(t, directory, rootKey, extenderKey, fmt.Sprintf("198.51.%d.%d", octet, 1+i))
		keyHexes = append(keyHexes, hex.EncodeToString(extenderKey.publicKey))
	}
	slices.Sort(keyHexes)
	return keyHexes
}

// A record whose signed body carries the gated tier as a reader that
// predates the field would receive it: the legacy body bytes with field 13
// appended, signed over exactly those bytes.
func signTestGatedRecord(t *testing.T, rootKey *testKey, extenderKey *testKey, ip string) *protocol.ExtenderRecord {
	t.Helper()
	bodyBytes, err := proto.Marshal(&protocol.ExtenderRecordBody{
		PublicKey: extenderKey.publicKey,
		Addresses: []*protocol.ExtenderAddress{
			{Ip: ip, IpVersion: 4, Carriers: []string{connect.ExtenderCarrierTcp}},
		},
		TcpPort:      8443,
		CountryCode:  "us",
		IssueTimeMs:  uint64(time.Now().UnixMilli()),
		ExpireTimeMs: uint64(time.Now().Add(14 * 24 * time.Hour).UnixMilli()),
		NetworkHost:  testNetworkHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes = protowire.AppendTag(bodyBytes, 13, protowire.VarintType)
	bodyBytes = protowire.AppendVarint(bodyBytes, 1)
	signingBytes := append([]byte(connect.ExtenderRecordSignatureDomain), bodyBytes...)
	return &protocol.ExtenderRecord{
		Body:          bodyBytes,
		RootSignature: ed25519.Sign(rootKey.privateKey, signingBytes),
		RootKeyId:     connect.ExtenderKeyId(rootKey.publicKey),
	}
}

// Root cause: one observer enumerates the fleet because the feed serves the
// whole set at random. The sample is bound to the client's vantage: polling
// forever from one prefix sees one partition of the open tier, and two
// addresses of the prefix are one vantage (Q2).
func TestGossipFeedSampleIsBoundToTheClientVantage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	rootKey := newTestKey(t)
	directory := newTestPinnedDirectory(t, rootKey)
	keyHexes := applyTestOpenFeedRecords(t, directory, rootKey, 64, 100)

	settings := DefaultFeedServerSettings()
	settings.KeepaliveTimeout = time.Minute
	feed := NewFeedServer(ctx, directory, nil, settings)
	t.Cleanup(feed.Close)

	poll := func(remote string) []string {
		client := newTestFeedClientAt(t, feed, remote, &protocol.ExtenderFeedRequest{
			SampleCount: 8,
			Subscribe:   false,
		})
		return frameKeyHexes(t, directory, client.readSample(t))
	}
	seen := map[string]bool{}
	first := poll("203.0.113.7:40000")
	if len(first) == 0 {
		t.Fatal("the sample is empty")
	}
	for i := range 48 {
		sample := poll(fmt.Sprintf("203.0.113.%d:%d", 7+i, 40000+i))
		for _, keyHex := range sample {
			seen[keyHex] = true
		}
	}
	// sixty-four records make eight partitions of about eight; a vantage
	// that saw more than half the fleet was not bound to one
	if 32 < len(seen) {
		t.Fatalf("forty-eight polls from one /24 saw %d of %d records", len(seen), len(keyHexes))
	}
	// two polls from one prefix in one epoch are one sample
	if again := poll("203.0.113.200:40001"); !slices.Equal(again, first) {
		t.Fatalf("a second address of the prefix was sampled %v, expected %v", again, first)
	}
}

// An extender with a feed, whose open tier grows while the feed streams. The
// secret and the keys are fixed, so the partitions are the same on every run. For
// synctest: its clock stands while a test only waits.
type feedVantageFixture struct {
	directory *connect.ExtenderDirectory
	rootKey   *testKey
	feed      *FeedServer
	// the open records in the order they were applied
	keys []*testKey
}

var feedVantageTestSecret = bytes.Repeat([]byte{0x5a}, 32)

func newFeedVantageFixture(t *testing.T) *feedVantageFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rootKey := newTestKey(t)
	settings := connect.DefaultExtenderDirectorySettings()
	settings.NetworkHosts = []string{testNetworkHost}
	settings.PartitionSecret = feedVantageTestSecret
	directory := connect.NewExtenderDirectory(ctx, settings)
	t.Cleanup(directory.Close)
	directory.SetRootKeys(connect.NewExtenderRootKeySet(rootKey.publicKey))
	feedSettings := DefaultFeedServerSettings()
	feedSettings.KeepaliveTimeout = time.Minute
	feed := NewFeedServer(ctx, directory, nil, feedSettings)
	t.Cleanup(feed.Close)
	self := &feedVantageFixture{directory: directory, rootKey: rootKey, feed: feed}
	for range 32 {
		self.apply(t)
	}
	return self
}

// Applies the next open record and waits until every subscriber is done with it.
func (self *feedVantageFixture) apply(t *testing.T) {
	t.Helper()
	index := len(self.keys)
	seed := sha256.Sum256(fmt.Appendf(nil, "feed record %d", index))
	privateKey, err := connect.ExtenderPrivateKeyFromSeed(seed[:])
	if err != nil {
		t.Fatal(err)
	}
	key := &testKey{seed: seed[:], privateKey: privateKey, publicKey: privateKey.Public().(ed25519.PublicKey)}
	applyTestFeedRecord(t, self.directory, self.rootKey, key, fmt.Sprintf("198.51.100.%d", 1+index))
	self.keys = append(self.keys, key)
	synctest.Wait()
}

// The records of the vantage's partition now, and how many partitions there are.
func (self *feedVantageFixture) partition(vantage []byte) (keyHexes []string, partitionCount int) {
	openKeyHexes := []string{}
	for _, key := range self.keys {
		openKeyHexes = append(openKeyHexes, hex.EncodeToString(key.publicKey))
	}
	keyHexes, _, partitionCount = connect.ExtenderPartitionMembers(feedVantageTestSecret, connect.ExtenderChannelFeed, vantage, openKeyHexes)
	return keyHexes, partitionCount
}

type feedVantageSubscriber struct {
	*testFeedClient
	vantage []byte
	// what it was streamed, by the reader until synctest.Wait
	frames []*protocol.ExtenderFeedFrame
}

// Subscribes from this address and reads the sample, which is empty.
func (self *feedVantageFixture) subscribe(t *testing.T, remote string) *feedVantageSubscriber {
	t.Helper()
	client := newTestFeedClientAt(t, self.feed, remote, &protocol.ExtenderFeedRequest{
		SampleCount: 0,
		Subscribe:   true,
	})
	client.readEndOfSample(t)
	return &feedVantageSubscriber{
		testFeedClient: client,
		vantage:        connect.ExtenderVantageKey(netip.MustParseAddrPort(remote).Addr()),
	}
}

// Reads all it was streamed so far, and from now on at once.
func (self *feedVantageSubscriber) startReading(t *testing.T) {
	t.Helper()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			frame, err := connect.ReadExtenderFeedFrame(self.conn)
			if err != nil {
				return
			}
			self.frames = append(self.frames, frame)
		}
	}()
	t.Cleanup(func() {
		self.conn.Close()
		<-readDone
	})
	synctest.Wait()
}

// The stream is bound the same way: a subscriber is sent the open records of
// its partition as they are applied, and no other (Q2). A revocation is
// streamed whatever the partition. A stream decides about a record when it
// comes to it, and the records here make the partitions twice as many, so each
// is applied only once every stream is done with the one before.
func TestGossipFeedStreamIsBoundToTheClientVantage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newFeedVantageFixture(t)
		// two subscribers of one prefix, and one of another
		subscribers := []*feedVantageSubscriber{}
		for _, remote := range []string{"203.0.113.7:40000", "203.0.113.200:40001", "198.51.100.7:40000"} {
			subscriber := fixture.subscribe(t, remote)
			subscriber.startReading(t)
			subscribers = append(subscribers, subscriber)
		}

		expectedKeyHexes := make([][]string, len(subscribers))
		for range 64 {
			fixture.apply(t)
			keyHex := hex.EncodeToString(fixture.keys[len(fixture.keys)-1].publicKey)
			for i, subscriber := range subscribers {
				if members, _ := fixture.partition(subscriber.vantage); slices.Contains(members, keyHex) {
					expectedKeyHexes[i] = append(expectedKeyHexes[i], keyHex)
				}
			}
		}
		revocation, err := connect.SignExtenderRevocation(fixture.rootKey.privateKey, &protocol.ExtenderRevocationBody{
			PublicKey:   fixture.keys[0].publicKey,
			IssueTimeMs: uint64(time.Now().Add(time.Second).UnixMilli()),
			NetworkHost: testNetworkHost,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.directory.ApplyRevocationSource(revocation, connect.ExtenderSourceGossip); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		if len(expectedKeyHexes[0]) == 0 || slices.Equal(expectedKeyHexes[0], expectedKeyHexes[2]) {
			t.Fatal("premise: the two prefixes have the same partition, or the first an empty one")
		}
		for i, subscriber := range subscribers {
			streamed := frameKeyHexes(t, fixture.directory, subscriber.frames)
			if !slices.Equal(streamed, expectedKeyHexes[i]) {
				t.Errorf("subscriber %d was streamed %d records, expected the %d of its prefix's partition", i, len(streamed), len(expectedKeyHexes[i]))
			}
			if last := len(subscriber.frames) - 1; last < 0 || subscriber.frames[last].GetRevocation() == nil {
				t.Errorf("subscriber %d was not streamed the revocation", i)
			}
		}
	})
}

// A subscriber that reads late is asked about most records only once there are
// more partitions, which are parts of the ones before. While the prefix's
// partition isn't empty, it may be streamed fewer than a prompt one, and none
// that the prompt one wasn't. An empty one hands it the next partition's, as it
// would hand a poll at that moment.
func TestGossipFeedLateSubscriberLearnsNoMoreThanItsSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newFeedVantageFixture(t)
		prompt := fixture.subscribe(t, "203.0.113.7:40000")
		prompt.startReading(t)
		late := fixture.subscribe(t, "203.0.113.200:40001")
		_, partitionCount := fixture.partition(prompt.vantage)
		for range 64 {
			fixture.apply(t)
		}
		if _, count := fixture.partition(prompt.vantage); count != 2*partitionCount {
			t.Fatalf("premise: there are %d partitions after %d, want twice as many", count, partitionCount)
		}
		late.startReading(t)

		promptKeyHexes := frameKeyHexes(t, fixture.directory, prompt.frames)
		lateKeyHexes := frameKeyHexes(t, fixture.directory, late.frames)
		if len(lateKeyHexes) == 0 || len(promptKeyHexes) <= len(lateKeyHexes) {
			t.Fatalf("premise: the late subscriber was streamed %d records, want fewer than the prompt one's %d", len(lateKeyHexes), len(promptKeyHexes))
		}
		for _, keyHex := range lateKeyHexes {
			if !slices.Contains(promptKeyHexes, keyHex) {
				t.Error("the late subscriber was streamed a record that its sibling wasn't")
			}
		}
	})
}

// Root cause: operator hosts are in the open channels. A gated record the
// directory holds -- here one that leaked in over the mesh -- is served by
// neither the sample nor the stream (Q1).
func TestGossipFeedNeverServesAGatedRecord(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	rootKey := newTestKey(t)
	directory := newTestPinnedDirectory(t, rootKey)
	gatedKey := newTestKey(t)
	gatedKeyHex := hex.EncodeToString(gatedKey.publicKey)
	if _, err := directory.ApplyRecord(signTestGatedRecord(t, rootKey, gatedKey, "192.0.2.77"), connect.ExtenderSourceGossip); err != nil {
		t.Fatal(err)
	}
	// one open record beside it, so an empty sample is not a passing sample
	openKey := newTestKey(t)
	applyTestFeedRecord(t, directory, rootKey, openKey, "198.51.100.1")

	settings := DefaultFeedServerSettings()
	settings.KeepaliveTimeout = time.Minute
	feed := NewFeedServer(ctx, directory, gatedKey.publicKey, settings)
	t.Cleanup(feed.Close)

	// the sample, from many vantages, with the gated key as the server's own
	for i := range 16 {
		client := newTestFeedClientAt(t, feed, fmt.Sprintf("203.0.%d.7:40000", i), &protocol.ExtenderFeedRequest{
			SampleCount: 8,
			Subscribe:   false,
		})
		keyHexes := frameKeyHexes(t, directory, client.readSample(t))
		if slices.Contains(keyHexes, gatedKeyHex) {
			t.Fatalf("vantage %d was sampled the gated record", i)
		}
		if !slices.Contains(keyHexes, hex.EncodeToString(openKey.publicKey)) {
			t.Fatalf("vantage %d was not sampled the open record", i)
		}
	}

	// the stream: a newer gated record of the same key, then a revocation of
	// the open one, which every subscriber is sent; the first frame must be
	// the revocation, never the gated record
	client := newTestFeedClientAt(t, feed, "203.0.113.7:40000", &protocol.ExtenderFeedRequest{
		SampleCount: 0,
		Subscribe:   true,
	})
	client.readEndOfSample(t)
	if _, err := directory.ApplyRecord(signTestGatedRecord(t, rootKey, gatedKey, "192.0.2.78"), connect.ExtenderSourceGossip); err != nil {
		t.Fatal(err)
	}
	revocation, err := connect.SignExtenderRevocation(rootKey.privateKey, &protocol.ExtenderRevocationBody{
		PublicKey:   openKey.publicKey,
		IssueTimeMs: uint64(time.Now().Add(time.Second).UnixMilli()),
		NetworkHost: testNetworkHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := directory.ApplyRevocationSource(revocation, connect.ExtenderSourceGossip); err != nil {
		t.Fatal(err)
	}
	frame, err := connect.ReadExtenderFeedFrame(client.conn)
	if err != nil {
		t.Fatal(err)
	}
	if frame.GetRevocation() == nil {
		t.Fatalf("the stream carried %v before the revocation, expected the gated record to be withheld", frame)
	}
}

// Root cause: a gated record that reaches the mesh is relayed to every
// member. The validator does not accept one, so the node relays nothing of
// the gated tier, and accepts the same record signed open (Q1).
func TestGossipValidatorIgnoresAGatedRecord(t *testing.T) {
	rootKey := newTestKey(t)
	extenderKey := newTestKey(t)
	directory := newTestDirectory(t, rootKey)
	node := &Node{
		settings: &NodeSettings{
			NetworkHost: testNetworkHost,
			Directory:   directory,
		},
	}
	validate := func(record *protocol.ExtenderRecord) pubsub.ValidationResult {
		return testValidate(t, node, &protocol.ExtenderGossipMessage{
			Message: &protocol.ExtenderGossipMessage_Record{Record: record},
		})
	}
	if result := validate(signTestRecord(t, rootKey, extenderKey, "198.51.100.1", 8443, time.Now())); result != pubsub.ValidationAccept {
		t.Fatalf("an open record was %v, expected accept", result)
	}
	if result := validate(signTestGatedRecord(t, rootKey, extenderKey, "198.51.100.1")); result == pubsub.ValidationAccept {
		t.Fatal("a gated record was accepted for relay")
	}
}
