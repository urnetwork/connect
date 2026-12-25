package connect

import (
	"crypto/ed25519"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
)

// A post-quantum proof is one ML-DSA-87 signature.
const testQueuedProofByteCount = 4627

// The wire bytes of count signed records with proofs, each newer than the one
// before, taking the keys in turn.
func testQueuedRecordBytes(t *testing.T, rootPrivateKey ed25519.PrivateKey, clock *testClock, publicKeys []ed25519.PublicKey, count int) [][]byte {
	t.Helper()
	messageBytes := [][]byte{}
	for i := range count {
		keyIndex := i % len(publicKeys)
		record := signTestRecord(t, rootPrivateKey, publicKeys[keyIndex],
			clock.Now().Add(time.Duration(i)*time.Millisecond), clock.Now().Add(24*time.Hour),
			testExtenderAddress(fmt.Sprintf("2001:db8::%x", keyIndex+1)))
		record.PostQuantumProof = make([]byte, testQueuedProofByteCount)
		b, err := proto.Marshal(&protocol.ExtenderGossipMessage{
			Message: &protocol.ExtenderGossipMessage_Record{Record: record},
		})
		if err != nil {
			t.Fatal(err)
		}
		messageBytes = append(messageBytes, b)
	}
	return messageBytes
}

// Decodes and applies each message as the mesh does.
func applyTestQueued(t *testing.T, directory *ExtenderDirectory, messageBytes [][]byte) {
	t.Helper()
	for _, b := range messageBytes {
		message := &protocol.ExtenderGossipMessage{}
		if err := proto.Unmarshal(b, message); err != nil {
			t.Fatal(err)
		}
		if changed, err := directory.ApplySource(message, ExtenderSourceGossip); err != nil || !changed {
			t.Fatalf("applied %t, %v", changed, err)
		}
	}
}

func drainTestQueue(messages <-chan *protocol.ExtenderGossipMessage) {
	for 0 < len(messages) {
		<-messages
	}
}

// The directory's count covers what its subscribers keep alive, within an
// eighth over: a full queue of messages the directory has since replaced, in
// one queue, 16 and 256 that nobody reads, and a full queue of messages the
// directory holds too. The queues hold the same messages, so 256 of them keep
// what one does beside their own channels, and once they are read the count
// falls with no event of the directory's. Root cause: nothing counted a queued
// message, and the directory's own count left it out by name.
func TestExtenderDirectoryHeldByteCountCoversWhatSubscribersQueue(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	measure := func(name string, subscriberCount int, keyCount int) {
		check := func(state string, keptByteCount ByteCount, mostKeptByteCount ByteCount, heldByteCount ByteCount) {
			t.Helper()
			t.Logf("%s, %s: kept %d bytes, counted %d (%+.1f%%)", name, state, keptByteCount, heldByteCount,
				100*float64(heldByteCount-keptByteCount)/float64(keptByteCount))
			if heldByteCount+testHeldForeignByteCount < keptByteCount {
				t.Errorf("%s, %s: %d bytes are counted of the %d kept", name, state, heldByteCount, keptByteCount)
			}
			if 9*mostKeptByteCount < 8*heldByteCount {
				t.Errorf("%s, %s: %d bytes are counted, more than an eighth over the %d kept", name, state, heldByteCount, mostKeptByteCount)
			}
		}
		var queuedHeldByteCount, readHeldByteCount, endedHeldByteCount ByteCount
		run := func(read bool) ByteCount {
			clock := newTestClock()
			directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
				settings.KeepPostQuantumProofs = true
				settings.MaxActiveRecordCount = 0
			})
			defer directory.Close()
			publicKeys := []ed25519.PublicKey{}
			for range keyCount {
				publicKeys = append(publicKeys, newTestExtenderKey(t))
			}
			messageBytes := testQueuedRecordBytes(t, rootPrivateKey, clock, publicKeys, DefaultExtenderDirectorySettings().SubscribeBufferCount)
			queues := make([]<-chan *protocol.ExtenderGossipMessage, subscriberCount)
			unsubscribes := make([]func(), subscriberCount)
			emptyByteCount := directory.HeldByteCount()

			before := scratchDeviceSettledHeap()
			for i := range subscriberCount {
				queues[i], unsubscribes[i] = directory.Subscribe()
			}
			applyTestQueued(t, directory, messageBytes)
			for _, queue := range queues {
				if len(queue) != DefaultExtenderDirectorySettings().SubscribeBufferCount {
					t.Fatalf("a queue holds %d messages", len(queue))
				}
			}
			queuedHeldByteCount = directory.HeldByteCount() - emptyByteCount
			if read {
				for _, queue := range queues {
					drainTestQueue(queue)
				}
				readHeldByteCount = directory.HeldByteCount() - emptyByteCount
			}
			after := scratchDeviceSettledHeap()
			runtime.KeepAlive(messageBytes)
			runtime.KeepAlive(queues)
			for _, unsubscribe := range unsubscribes {
				unsubscribe()
			}
			endedHeldByteCount = directory.HeldByteCount() - emptyByteCount
			return ByteCount(after.liveByteCount) - ByteCount(before.liveByteCount)
		}
		keptByteCount, mostKeptByteCount := testSettledByteCounts(func() ByteCount {
			return run(false)
		})
		check("queued", keptByteCount, mostKeptByteCount, queuedHeldByteCount)
		keptByteCount, mostKeptByteCount = testSettledByteCounts(func() ByteCount {
			return run(true)
		})
		check("read", keptByteCount, mostKeptByteCount, readHeldByteCount)
		if readHeldByteCount <= endedHeldByteCount {
			t.Errorf("%s: %d bytes are counted with the subscriptions and %d once they end", name, readHeldByteCount, endedHeldByteCount)
		}
	}
	measure("1 subscriber, messages replaced since", 1, 1)
	measure("16 subscribers, messages replaced since", 16, 1)
	measure("256 subscribers, messages replaced since", 256, 1)
	measure("1 subscriber, messages the directory holds", 1, DefaultExtenderDirectorySettings().SubscribeBufferCount)
}

// A queued message counts once: with the directory's own while the directory
// holds it, whole once the directory has encoded it for the store, replaced it
// or let it go, once however many queues hold it, and no longer once the last
// of them is read. A directory that serves no proofs holds a copy without the
// proof, and the queue then counts the proof.
func TestExtenderDirectoryCountsAQueuedMessageOnce(t *testing.T) {
	for _, keepProofs := range []bool{true, false} {
		t.Run(fmt.Sprintf("proofs kept %t", keepProofs), func(t *testing.T) {
			const recordCount = 8
			clock := newTestClock()
			publicKeys := []ed25519.PublicKey{}
			for range recordCount {
				publicKeys = append(publicKeys, newTestExtenderKey(t))
			}
			configure := func(settings *ExtenderDirectorySettings) {
				settings.KeepPostQuantumProofs = keepProofs
				settings.Store = newTestExtenderDirectoryStore()
				// the saves below are this test's alone
				settings.SaveTimeout = time.Hour
				settings.CounterSaveTimeout = time.Hour
			}
			directory, rootPrivateKey := newTestExtenderDirectory(t, clock, configure)
			// the same messages into a directory nothing is subscribed to
			alone, _ := newTestExtenderDirectory(t, clock, configure)
			alone.SetRootKeys(directory.RootKeys())
			apply := func(messageBytes [][]byte) {
				t.Helper()
				applyTestQueued(t, directory, messageBytes)
				applyTestQueued(t, alone, messageBytes)
			}
			first, unsubscribeFirst := directory.Subscribe()
			defer unsubscribeFirst()
			subscribedByteCount := directory.HeldByteCount() - alone.HeldByteCount()
			// what the queues add beside their own channels
			queued := func() ByteCount {
				return directory.HeldByteCount() - alone.HeldByteCount() - subscribedByteCount
			}
			check := func(state string, want ByteCount) {
				t.Helper()
				if got := queued(); got != want {
					t.Errorf("%s: the queues count %d bytes, expected %d", state, got, want)
				}
			}

			messageBytes := testQueuedRecordBytes(t, rootPrivateKey, clock, publicKeys, recordCount)
			message := &protocol.ExtenderGossipMessage{}
			if err := proto.Unmarshal(messageBytes[0], message); err != nil {
				t.Fatal(err)
			}
			record := message.GetRecord()
			envelopeByteCount := heapSlotByteCount[protocol.ExtenderGossipMessage]() +
				heapSlotByteCount[protocol.ExtenderGossipMessage_Record]()
			proofByteCount := heapSlotByteCount[protocol.ExtenderRecord]() + heapBlockByteCount(cap(record.PostQuantumProof))
			wholeByteCount := envelopeByteCount + proofByteCount + heapBlockByteCount(cap(record.Body)) +
				heapBlockByteCount(cap(record.RootSignature)) + heapBlockByteCount(cap(record.RootKeyId))
			sharedByteCount := envelopeByteCount
			if !keepProofs {
				sharedByteCount += proofByteCount
			}

			apply(messageBytes)
			check("applied", recordCount*sharedByteCount)

			// a newer record of one key leaves the queue the older one alone
			clock.advance(time.Minute)
			apply(testQueuedRecordBytes(t, rootPrivateKey, clock, publicKeys[:1], 1))
			check("one replaced", recordCount*sharedByteCount+wholeByteCount)

			// the save holds an equal message in each one's place
			for _, saved := range []*ExtenderDirectory{directory, alone} {
				saved.save()
			}
			check("saved", (recordCount+1)*wholeByteCount)

			// a second queue of the same messages adds none
			second, unsubscribeSecond := directory.Subscribe()
			defer unsubscribeSecond()
			subscribedByteCount += queued() - (recordCount+1)*wholeByteCount
			clock.advance(time.Minute)
			apply(testQueuedRecordBytes(t, rootPrivateKey, clock, publicKeys[:1], 1))
			want := (recordCount+1)*wholeByteCount + sharedByteCount
			check("in two queues", want)
			drainTestQueue(second)
			check("read from one", want)
			for range recordCount {
				<-first
			}
			check("read but two", wholeByteCount+sharedByteCount)

			for _, reset := range []*ExtenderDirectory{directory, alone} {
				reset.Reset(directory.RootKeys())
			}
			check("let go", 2*wholeByteCount)
			drainTestQueue(first)
			check("read", 0)
		})
	}
}

// A subscriber cut off for falling a whole queue behind gives back what it had
// queued, and an ended one all it took.
func TestExtenderDirectoryCutOffSubscriberCountsNothing(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.KeepPostQuantumProofs = true
	})
	alone, _ := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.KeepPostQuantumProofs = true
	})
	alone.SetRootKeys(directory.RootKeys())
	publicKeys := []ed25519.PublicKey{newTestExtenderKey(t)}
	messages, unsubscribe := directory.Subscribe()
	messageBytes := testQueuedRecordBytes(t, rootPrivateKey, clock, publicKeys, DefaultExtenderDirectorySettings().SubscribeBufferCount+1)
	last := len(messageBytes) - 1
	applyTestQueued(t, directory, messageBytes[:last])
	applyTestQueued(t, alone, messageBytes[:last])
	if byteCount := directory.HeldByteCount() - alone.HeldByteCount(); byteCount < ByteCount(last-1)*testQueuedProofByteCount {
		t.Errorf("a full queue counts %d bytes", byteCount)
	}
	applyTestQueued(t, directory, messageBytes[last:])
	applyTestQueued(t, alone, messageBytes[last:])
	if _, ok := <-messages; ok {
		t.Fatal("the subscriber was not cut off")
	}
	if byteCount := directory.HeldByteCount() - alone.HeldByteCount(); byteCount != 0 {
		t.Errorf("the subscriber that was cut off counts %d bytes", byteCount)
	}
	unsubscribe()

	_, unsubscribe = directory.Subscribe()
	if directory.HeldByteCount() <= alone.HeldByteCount() {
		t.Error("a subscription counts nothing")
	}
	unsubscribe()
	unsubscribe()
	if byteCount := directory.HeldByteCount() - alone.HeldByteCount(); byteCount != 0 {
		t.Errorf("the ended subscription counts %d bytes", byteCount)
	}
}

// The count may be read while messages are applied and read and subscribers
// come and go, and comes back to the directory's own.
func TestExtenderDirectoryQueuedCountReadConcurrently(t *testing.T) {
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, func(settings *ExtenderDirectorySettings) {
		settings.KeepPostQuantumProofs = true
	})
	publicKeys := []ed25519.PublicKey{newTestExtenderKey(t), newTestExtenderKey(t)}
	const messageCount = 512
	messageBytes := testQueuedRecordBytes(t, rootPrivateKey, clock, publicKeys, messageCount)
	// a full queue of the largest message, over what an empty directory and
	// two records take
	maxByteCount := directory.HeldByteCount() + ByteCount(DefaultExtenderDirectorySettings().SubscribeBufferCount+4)*8*1024 + 16*1024

	done := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Add(1)
		go HandleError(func() {
			defer readers.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				messages, unsubscribe := directory.Subscribe()
				for range 8 {
					select {
					case <-messages:
					default:
					}
					if byteCount := directory.HeldByteCount(); byteCount <= 0 || maxByteCount < byteCount {
						t.Errorf("the directory counts %d bytes, at most %d", byteCount, maxByteCount)
					}
				}
				unsubscribe()
			}
		})
	}
	applyTestQueued(t, directory, messageBytes)
	close(done)
	readers.Wait()
	checkTestHeldByteCount(t, directory, "the subscribers gone")
	_, unsubscribe := directory.Subscribe()
	byteCount := directory.HeldByteCount()
	unsubscribe()
	if byteCount <= directory.HeldByteCount() {
		t.Errorf("a subscription counts nothing over %d bytes", directory.HeldByteCount())
	}
}
