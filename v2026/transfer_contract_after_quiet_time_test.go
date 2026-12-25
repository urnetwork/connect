package connect

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// One message as the sender wrote it, by its first copy.
type quietTimeWrite struct {
	head         bool
	fullContract bool
	contractId   bool
}

// The first copies of the test's messages written since the last take, without what the
// sender writes to the platform.
type quietTimeWrites struct {
	stateLock sync.Mutex
	numbers   map[uint64]quietTimeWrite
	// loses the next copy
	loseNext bool
}

func (self *quietTimeWrites) write(pack *protocol.Pack) (lost bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(pack.Frames) == 0 || pack.Frames[0].MessageType != protocol.MessageType_TestSimpleMessage {
		return false
	}
	if _, ok := self.numbers[pack.SequenceNumber]; !ok {
		if self.numbers == nil {
			self.numbers = map[uint64]quietTimeWrite{}
		}
		self.numbers[pack.SequenceNumber] = quietTimeWrite{
			head:         pack.Head,
			fullContract: pack.ContractFrame != nil,
			contractId:   len(pack.ContractId) != 0,
		}
	}
	lost, self.loseNext = self.loseNext, false
	return lost
}

// In the order of the messages.
func (self *quietTimeWrites) take() []quietTimeWrite {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	numbers := []uint64{}
	for number := range self.numbers {
		numbers = append(numbers, number)
	}
	slices.Sort(numbers)
	writes := []quietTimeWrite{}
	for _, number := range numbers {
		writes = append(writes, self.numbers[number])
	}
	self.numbers = nil
	return writes
}

func (self *quietTimeWrites) lose() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.loseNext = true
}

// A pair whose sender has one lane, and has just used its contract.
func newQuietTimePair(t *testing.T, writes *quietTimeWrites, senderSettings func(*ClientSettings)) (*laneContractPair, sendSchedulingKey) {
	t.Helper()
	pair := newLaneContractPair(t, laneContractPairSettings{
		drop: writes.write,
		senderSettings: func(settings *ClientSettings) {
			settings.SendBufferSettings.LogicalDataLaneCount = 0
			if senderSettings != nil {
				senderSettings(settings)
			}
		},
	})
	key := laneContractFlowKeyForLane(t, 1, 40000)
	for index := range 3 {
		pair.send(fmt.Sprintf("before %d", index), key)
		pair.waitForAcks(1, 10*time.Second)
	}
	return pair, key
}

func quietTimeReceiveSequences(pair *laneContractPair) []*ReceiveSequence {
	pair.receiver.receiveBuffer.mutex.Lock()
	defer pair.receiver.receiveBuffer.mutex.Unlock()
	sequences := []*ReceiveSequence{}
	for _, sequence := range pair.receiver.receiveBuffer.receiveSequences {
		sequences = append(sequences, sequence)
	}
	return sequences
}

// The first request after a longer quiet time named its contract by the id alone.
// The other side no longer had that contract and asked for it, so the request and all
// behind it came a round trip later.
func TestRequestAfterAQuietTimeArrivesAtOnce(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, c := range []struct {
		quiet time.Duration
		// the request's first copy is lost
		lost bool
	}{
		{quiet: 119*time.Second + 990*time.Millisecond},
		{quiet: 125 * time.Second},
		{quiet: 290 * time.Second},
		// its repeat comes when the other side has forgotten the contract
		{quiet: 119 * time.Second, lost: true},
	} {
		t.Run(fmt.Sprintf("%s lost=%t", c.quiet, c.lost), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				writes := &quietTimeWrites{}
				pair, key := newQuietTimePair(t, writes, nil)
				defer pair.close()
				time.Sleep(c.quiet)
				synctest.Wait()
				writes.take()
				pair.receivedLanes()

				if c.lost {
					writes.lose()
				}
				start := time.Now()
				pair.send("request 0", key)
				synctest.Wait()
				pair.send("request 1", key)
				for index := range 2 {
					received := <-pair.received
					if want := fmt.Sprintf("request %d", index); received.content != want {
						t.Fatalf("received %q, want %q", received.content, want)
					}
					if took := time.Since(start); !c.lost && took != laneContractOneWay {
						t.Errorf("%q took %s, want the %s of the way", received.content, took, laneContractOneWay)
					}
				}
				pair.waitForAcks(2, 10*time.Second)
				if count := pair.receiver.missingContractRequestCount.Load(); count != 0 {
					t.Errorf("the other side asked for the contract %d times", count)
				}
				want := []quietTimeWrite{{head: true, fullContract: true}, {}}
				if got := writes.take(); !slices.Equal(got, want) {
					t.Errorf("the requests were written as %+v, want %+v", got, want)
				}
			})
		})
	}
}

// A request after a short quiet time names its contract by the id, which keeps its
// packet small. So does the next one after a quiet time that brought the contract in full.
func TestRequestAfterAShortQuietTimeStaysSmall(t *testing.T) {
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		writes := &quietTimeWrites{}
		pair, key := newQuietTimePair(t, writes, nil)
		defer pair.close()
		for index, c := range []struct {
			quiet time.Duration
			want  quietTimeWrite
		}{
			{quiet: time.Second, want: quietTimeWrite{head: true, contractId: true}},
			{quiet: time.Minute, want: quietTimeWrite{head: true, contractId: true}},
			{quiet: 125 * time.Second, want: quietTimeWrite{head: true, fullContract: true}},
			{quiet: time.Minute, want: quietTimeWrite{head: true, contractId: true}},
		} {
			time.Sleep(c.quiet)
			synctest.Wait()
			writes.take()
			pair.send(fmt.Sprintf("request %d", index), key)
			pair.waitForAcks(1, 10*time.Second)
			if got := writes.take(); !slices.Equal(got, []quietTimeWrite{c.want}) {
				t.Errorf("request %d after %s was written as %+v, want %+v", index, c.quiet, got, c.want)
			}
		}
		if count := pair.receiver.missingContractRequestCount.Load(); count != 0 {
			t.Errorf("the other side asked for the contract %d times", count)
		}
	})
}

// The other side may still have the contract when it gets it whole again. It goes on
// with the one it has: ten such requests use up as much of it as ten that named it by
// the id, and no new one is asked for.
func TestContractThatIsStillThereIsNotUsedUpTwice(t *testing.T) {
	GetMessagePoolAggregateStats()
	usedByteCounts := []ByteCount{}
	for _, c := range []struct {
		quiet time.Duration
		want  quietTimeWrite
	}{
		{quiet: 60 * time.Second, want: quietTimeWrite{head: true, contractId: true}},
		{quiet: 100 * time.Second, want: quietTimeWrite{head: true, fullContract: true}},
	} {
		synctest.Test(t, func(t *testing.T) {
			writes := &quietTimeWrites{}
			pair, key := newQuietTimePair(t, writes, nil)
			defer pair.close()
			synctest.Wait()
			writes.take()
			pair.receivedLanes()
			sequences := quietTimeReceiveSequences(pair)
			if len(sequences) != 1 {
				t.Fatalf("%d receive sequences, want 1", len(sequences))
			}
			sequence, contract := sequences[0], sequences[0].receiveContract
			used := func() ByteCount { return contract.ackedByteCount + contract.unackedByteCount }
			usedBefore := used()
			contractRequestCount := pair.oob.requestCount(pair.receiver.ClientId())

			for index := range 10 {
				time.Sleep(c.quiet)
				synctest.Wait()
				start := time.Now()
				pair.send(fmt.Sprintf("request %d", index), key)
				received := <-pair.received
				if took := time.Since(start); took != laneContractOneWay {
					t.Errorf("%q took %s after %s, want the %s of the way", received.content, took, c.quiet, laneContractOneWay)
				}
				pair.waitForAcks(1, 10*time.Second)
				synctest.Wait()
				if got := writes.take(); !slices.Equal(got, []quietTimeWrite{c.want}) {
					t.Errorf("%q after %s was written as %+v, want %+v", received.content, c.quiet, got, c.want)
				}
			}

			sequences = quietTimeReceiveSequences(pair)
			if len(sequences) != 1 || sequences[0] != sequence || sequence.receiveContract != contract || len(sequence.openReceiveContracts) != 1 {
				t.Errorf("after pauses of %s the other side does not go on with the contract it had", c.quiet)
			}
			if count := pair.oob.requestCount(pair.receiver.ClientId()) - contractRequestCount; count != 0 {
				t.Errorf("after pauses of %s %d new contracts were asked for", c.quiet, count)
			}
			usedByteCounts = append(usedByteCounts, used()-usedBefore)
		})
	}
	if len(usedByteCounts) == 2 && (usedByteCounts[0] <= 0 || usedByteCounts[0] != usedByteCounts[1]) {
		t.Errorf("ten requests used up %d bytes named by the id and %d with the whole contract", usedByteCounts[0], usedByteCounts[1])
	}
}

// A phone that slept does not know it from its own clock, which stood still. In real
// time, since the bubble's clock has no monotonic part that a sleep could leave behind.
func TestRequestAfterASleepArrivesAtOnce(t *testing.T) {
	const sleep = 10 * time.Minute
	writes := &quietTimeWrites{}
	pair, key := newQuietTimePair(t, writes, func(settings *ClientSettings) {
		settings.SendBufferSettings.afterGroupDispositionForTest = func(sequence *SendSequence, _ sendGroupDisposition, _ []*protocol.Frame) {
			// The host sleeps after each message: the wall clock moves on and the
			// monotonic one stays, so from later on the reading's wall part is older.
			clock := &testHostClock{base: sequence.lastMessageTime}
			if slept, ok := clock.reading(0, -sleep); ok {
				sequence.lastMessageTime = slept
			}
		}
	})
	defer func() {
		pair.cancel()
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer closeCancel()
		for _, client := range []*Client{pair.sender, pair.receiver} {
			if err := client.CloseAndWait(closeCtx); err != nil {
				t.Error(err)
			}
		}
		pair.links.Wait()
	}()
	// The other side was awake meanwhile, and its sequence has ended.
	for _, sequence := range quietTimeReceiveSequences(pair) {
		sequence.Cancel()
		<-sequence.done
	}
	writes.take()

	pair.send("request", key)
	pair.waitForAcks(1, 30*time.Second)
	if count := pair.receiver.missingContractRequestCount.Load(); count != 0 {
		t.Errorf("the other side asked for the contract %d times", count)
	}
	want := []quietTimeWrite{{head: true, fullContract: true}}
	if got := writes.take(); !slices.Equal(got, want) {
		t.Errorf("the request was written as %+v, want %+v", got, want)
	}
}

// The wall clock is set, by hand or by the network. Set back, it hides no quiet time.
// Set forward, it reads as a sleep and costs one contract in full.
func TestQuietTimeWhenTheWallClockIsSet(t *testing.T) {
	sequence := &SendSequence{sendBufferSettings: DefaultSendBufferSettings()}
	for _, c := range []struct {
		name    string
		awake   time.Duration
		sleep   time.Duration
		setBack time.Duration
		holds   bool
	}{
		{name: "a short quiet time", awake: time.Minute, holds: true},
		{name: "a long quiet time", awake: 125 * time.Second},
		{name: "a short quiet time and a sleep", awake: time.Second, sleep: 5 * time.Minute},
		{name: "a short sleep", sleep: time.Minute, holds: true},
		{name: "set back in a short quiet time", awake: time.Minute, setBack: time.Hour, holds: true},
		{name: "set back in a long quiet time", awake: 125 * time.Second, setBack: time.Hour},
		{name: "set forward", awake: time.Second, setBack: -time.Hour},
	} {
		clock := newTestHostClock(t)
		sequence.lastMessageTime = clock.Now()
		clock.awake(c.awake)
		clock.sleep(c.sleep)
		clock.setBack(c.setBack)
		if holds := sequence.receiverHoldsContract(clock.Now()); holds != c.holds {
			t.Errorf("%s: the contract counts as held %t, want %t", c.name, holds, c.holds)
		}
	}
}
