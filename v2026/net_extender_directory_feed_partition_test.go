package connect

import (
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"maps"
	mathrand "math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Counts the times the directory reads its whole open tier.
func countTestOpenTierReads(directory *ExtenderDirectory) (readCount func() int) {
	count := 0
	directory.stateLock.Lock()
	defer directory.stateLock.Unlock()
	directory.openTierReadHook = func() {
		count += 1
	}
	return func() int {
		directory.stateLock.Lock()
		defer directory.stateLock.Unlock()
		return count
	}
}

// Root cause: a feed with 64 subscribers applied six records a second. Each
// subscriber asked whether each applied record is in its partition, and each
// answer read the whole open tier under the directory's lock and hashed every
// record in it. The tier is read once for all of them, and an applied record
// moves only itself: a record that is new, replaces another, turns gated or is
// revoked costs no read of the tier, however many ask.
func TestExtenderDirectoryOpenPartitionReadsTheTierOnce(t *testing.T) {
	const subscriberCount = 64
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.PartitionSecret = testPartitionSecret
	})
	publicKeys := []ed25519.PublicKey{}
	apply := func(i int, directoryTier int) {
		t.Helper()
		for len(publicKeys) <= i {
			publicKeys = append(publicKeys, newTestExtenderKey(t))
		}
		record := signTestTierRecord(
			t,
			rootPrivateKey,
			publicKeys[i],
			clock.Now(),
			directoryTier,
			fmt.Sprintf("198.51.100.%d", 1+i),
		)
		if changed, err := directory.ApplyRecord(record, ExtenderSourceGossip); err != nil || !changed {
			t.Fatalf("record %d was not applied: changed=%t err=%v", i, changed, err)
		}
	}
	readCount := countTestOpenTierReads(directory)
	// every subscriber asks about one record; the reads of the tier it took
	ask := func(i int) (askReadCount int, holdCount int) {
		beforeReadCount := readCount()
		for j := range subscriberCount {
			if directory.OpenPartitionContains([]byte(fmt.Sprintf("vantage-%d", j)), publicKeys[i]) {
				holdCount += 1
			}
		}
		return readCount() - beforeReadCount, holdCount
	}

	// 72 to 120 open records make 16 partitions throughout
	for i := range 72 {
		apply(i, ExtenderDirectoryTierOpen)
	}
	if askReadCount, _ := ask(0); askReadCount != 1 {
		t.Errorf("the first record took %d reads of the tier for %d subscribers, expected 1", askReadCount, subscriberCount)
	}

	appliedCount := 0
	appliedReadCount := 0
	streamedCount := 0
	applied := func(i int) {
		askReadCount, holdCount := ask(i)
		appliedCount += 1
		appliedReadCount += askReadCount
		streamedCount += holdCount
	}
	for i := 72; i < 120; i += 1 {
		apply(i, ExtenderDirectoryTierOpen)
		applied(i)
	}
	clock.advance(time.Minute)
	for i := range 16 {
		apply(i, ExtenderDirectoryTierOpen)
		applied(i)
	}
	if streamedCount == 0 {
		t.Error("no subscriber was streamed a record")
	}
	for i := 16; i < 32; i += 1 {
		apply(i, ExtenderDirectoryTierGated)
		applied(i)
	}
	for i := 32; i < 48; i += 1 {
		revocation := signTestRevocation(t, rootPrivateKey, publicKeys[i], clock.Now())
		if changed, err := directory.ApplyRevocationSource(revocation, ExtenderSourceGossip); err != nil || !changed {
			t.Fatalf("revocation %d was not applied: changed=%t err=%v", i, changed, err)
		}
		applied(i)
	}
	if appliedReadCount != 0 {
		t.Errorf(
			"%d applied messages took %d reads of the tier for %d subscribers, expected none",
			appliedCount,
			appliedReadCount,
			subscriberCount,
		)
	}

	// 88 open records make 16 partitions and 63 make 8: the tier is dealt
	// again, with one read for all
	for i := 48; i < 73; i += 1 {
		apply(i, ExtenderDirectoryTierGated)
	}
	if askReadCount, _ := ask(0); askReadCount != 1 {
		t.Errorf("another partition count took %d reads of the tier for %d subscribers, expected 1", askReadCount, subscriberCount)
	}
	// and so is an expiry
	clock.advance(48 * time.Hour)
	if askReadCount, holdCount := ask(0); askReadCount != 1 || holdCount != 0 {
		t.Errorf(
			"an expiry took %d reads of the tier for %d subscribers and left %d the record, expected 1 and none",
			askReadCount,
			subscriberCount,
			holdCount,
		)
	}
}

// The records the feed streams to a vantage, found as it was found when every
// question read the whole open tier, and the partition count.
func testOpenPartitionMembers(directory *ExtenderDirectory, now time.Time, vantage []byte) (members []string, partitionCount int) {
	directory.stateLock.Lock()
	defer directory.stateLock.Unlock()

	keyHexes := []string{}
	for keyHex, keyRecord := range directory.keyHexRecords {
		if keyRecord.record == nil || keyRecord.recordBody == nil {
			continue
		}
		if directory.keyRecordRevokedWithLock(keyRecord) || directory.keyRecordExpiredWithLock(keyRecord, now) {
			continue
		}
		if !ExtenderRecordOpen(keyRecord.recordBody) {
			continue
		}
		keyHexes = append(keyHexes, keyHex)
	}
	slices.Sort(keyHexes)
	members, _, partitionCount = ExtenderPartitionMembers(directory.partitionSecret, ExtenderChannelFeed, vantage, keyHexes)
	return members, partitionCount
}

// A subscriber is sent exactly the records it was when every question read the
// whole tier, whatever the directory goes through between the questions:
// records of every tier applied, renewed, retired and expiring, with the clock
// moving either way, revocations, evictions for room, records judged again
// under other root keys, resets and saves.
func TestExtenderDirectoryOpenPartitionIsWhatAReadOfTheTierDeals(t *testing.T) {
	const keyCount = 96
	const stepCount = 300

	vantages := [][]byte{nil}
	for i := range 4 {
		vantages = append(vantages, []byte(fmt.Sprintf("vantage-%d", i)))
	}
	streamedCount := 0
	withheldCount := 0
	questionCount := 0
	readCount := 0
	partitionCounts := map[int]bool{}

	for seed := range uint64(5) {
		rand := mathrand.New(mathrand.NewPCG(seed, 1222))
		clock := newTestClock()
		directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
			settings.PartitionSecret = testPartitionSecret
			settings.Random = rand.Float64
			settings.Store = newTestExtenderDirectoryStore()
			settings.MaxRevokedRecordCount = 8
			settings.SaveTimeout = time.Hour
		})
		_, otherRootPrivateKey, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		rootPublicKey := rootPrivateKey.Public().(ed25519.PublicKey)
		otherRootPublicKey := otherRootPrivateKey.Public().(ed25519.PublicKey)
		bothRootKeySet := NewExtenderRootKeySet(rootPublicKey, otherRootPublicKey)
		directory.SetRootKeys(bothRootKeySet)
		seedReadCount := countTestOpenTierReads(directory)

		// the keys are the seed's, which is what the partitions are dealt by
		publicKeys := []ed25519.PublicKey{}
		for range keyCount {
			keySeed := make([]byte, ed25519.SeedSize)
			for i := range keySeed {
				keySeed[i] = byte(rand.Uint32())
			}
			publicKeys = append(publicKeys, ed25519.NewKeyFromSeed(keySeed).Public().(ed25519.PublicKey))
		}
		rootKey := func() ed25519.PrivateKey {
			if rand.IntN(8) == 0 {
				return otherRootPrivateKey
			}
			return rootPrivateKey
		}
		applyRecord := func() string {
			i := rand.IntN(keyCount)
			body := &protocol.ExtenderRecordBody{
				PublicKey: publicKeys[i],
				Addresses: []*protocol.ExtenderAddress{
					testExtenderAddress(fmt.Sprintf("198.51.100.%d", 1+i)),
				},
				TcpPort:     443,
				IssueTimeMs: uint64(clock.Now().Add(time.Duration(rand.IntN(5)-1) * time.Second).UnixMilli()),
				NetworkHost: testExtenderNetworkHost,
			}
			switch rand.IntN(12) {
			case 0, 1:
				body.DirectoryTier = ExtenderDirectoryTierGated
			case 2:
				body.CanaryChannel = ExtenderChannelDns
			}
			switch rand.IntN(6) {
			case 0:
				// never expires
			case 1:
				// expires soon, and by the clock's moves before or after others
				body.ExpireTimeMs = uint64(clock.Now().Add(time.Duration(rand.IntN(120)-10) * time.Second).UnixMilli())
			default:
				body.ExpireTimeMs = uint64(clock.Now().Add(time.Duration(1+rand.IntN(600)) * time.Minute).UnixMilli())
			}
			record, err := SignExtenderRecord(rootKey(), body)
			if err != nil {
				t.Fatal(err)
			}
			// one the directory refuses changes nothing
			directory.ApplyRecord(record, ExtenderSourceGossip)
			return fmt.Sprintf("record %d", i)
		}
		step := func() string {
			switch n := rand.IntN(100); {
			case n < 68:
				return applyRecord()
			case n < 76:
				i := rand.IntN(keyCount)
				issueTime := clock.Now().Add(time.Duration(rand.IntN(5)-3) * time.Second)
				directory.ApplyRevocationSource(signTestRevocation(t, rootKey(), publicKeys[i], issueTime), ExtenderSourceGossip)
				return fmt.Sprintf("revocation %d", i)
			case n < 84:
				d := time.Duration(rand.IntN(12*60)-4*60) * time.Second
				clock.advance(d)
				return fmt.Sprintf("the clock moved %s", d)
			case n < 88:
				count := []int{0, 0, 24, 64}[rand.IntN(4)]
				directory.SetMaxActiveRecordCount(count)
				return fmt.Sprintf("a cap of %d", count)
			case n < 90:
				i := rand.IntN(keyCount)
				directory.KeepPublicKey(publicKeys[i])
				return fmt.Sprintf("key %d kept", i)
			case n < 92:
				directory.Expire(clock.Now())
				return "expired"
			case n < 94:
				directory.save()
				return "saved"
			case n < 96:
				directory.ForgetGatedRecords()
				return "gated records forgotten"
			case n < 98:
				directory.SetRootKeys(NewExtenderRootKeySet(rootPublicKey))
				directory.SetRootKeys(bothRootKeySet)
				return "a root key retired"
			case n < 99:
				return "nothing"
			default:
				directory.Reset(bothRootKeySet)
				return "reset"
			}
		}
		for range 2 * keyCount {
			applyRecord()
		}
		for i := range stepCount {
			name := fmt.Sprintf("seed %d step %d, %s", seed, i, step())
			// more than one change can come between two questions
			if rand.IntN(4) == 0 {
				continue
			}
			for _, vantage := range vantages {
				members, partitionCount := testOpenPartitionMembers(directory, clock.Now(), vantage)
				partitionCounts[partitionCount] = true
				for j, publicKey := range publicKeys {
					expected := slices.Contains(members, hex.EncodeToString(publicKey))
					questionCount += 1
					if streams := directory.OpenPartitionContains(vantage, publicKey); streams != expected {
						t.Fatalf(
							"%s: vantage %q is streamed record %d: %t, expected %t of %d partitions",
							name,
							vantage,
							j,
							streams,
							expected,
							partitionCount,
						)
					}
					if expected {
						streamedCount += 1
					} else {
						withheldCount += 1
					}
				}
			}
			checkTestHeldByteCount(t, directory, name)
		}
		readCount += seedReadCount()
	}

	t.Logf(
		"%d questions, %d streamed and %d withheld, over %v partitions, took %d reads of the tier",
		questionCount,
		streamedCount,
		withheldCount,
		slices.Sorted(maps.Keys(partitionCounts)),
		readCount,
	)
	if streamedCount == 0 || withheldCount == 0 || len(partitionCounts) < 4 {
		t.Errorf(
			"%d records were streamed and %d withheld over %d partition counts, which shows too little",
			streamedCount,
			withheldCount,
			len(partitionCounts),
		)
	}
}
