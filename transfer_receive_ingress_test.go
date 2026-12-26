// A lane that holds many messages finds one among them by its number, and decides what
// it decided when it looked at all of them.
package connect

import (
	"math/rand"
	"slices"
	"testing"
)

const receiveIngressTestByteCount = ByteCount(3072)

// A lane without a worker or a carrier. The test takes and returns its messages.
type receiveIngressFixture struct {
	t        *testing.T
	root     *TransferMemoryBudget
	receive  *TransferMemoryBudget
	buffer   *ReceiveBuffer
	sequence *ReceiveSequence
}

func newReceiveIngressFixture(t *testing.T) *receiveIngressFixture {
	t.Helper()
	root := NewTransferMemoryBudget(mib(256))
	receive := NewTransferMemoryBudgetWithParent(mib(256), root)
	settings := DefaultReceiveBufferSettings()
	settings.ReceiveQueueBudget = receive
	queue := newReceiveQueue(receive, 0)
	queue.lifetimeBudget = true
	return &receiveIngressFixture{
		t: t, root: root, receive: receive,
		buffer:   &ReceiveBuffer{receiveBufferSettings: settings},
		sequence: &ReceiveSequence{ctx: t.Context(), receiveBufferSettings: settings, receiveQueue: queue},
	}
}

func (self *receiveIngressFixture) take(number uint64) *decodedPackOwner {
	self.t.Helper()
	owner := self.buffer.takeReceiveMemoryOwner(self.sequence, NewId(), number, receiveIngressTestByteCount, false)
	if owner == nil {
		self.t.Fatalf("premise: message %d was refused", number)
	}
	return owner
}

// A lane holds a thousand messages. The next one arrives and the first one goes while
// the others can't be looked at and lead to no other: all but those that share a place
// in the table with one of the two.
func TestReceiveArrivalAndReturnDoNotGoThroughAllHeldMessages(t *testing.T) {
	f := newReceiveIngressFixture(t)
	// number 0 is missing
	owners, nexts := []*decodedPackOwner{}, []*ReceivePack{}
	for number := range uint64(1000) {
		owners = append(owners, f.take(1+number))
	}
	for _, owner := range owners {
		pack := &owner.receivePack
		nexts = append(nexts, pack.ingressListNext)
		if 1 < owner.receiveItem.sequenceNumber%256 {
			pack.decodedOwner, pack.ingressListNext = nil, nil
		}
	}
	func() {
		defer func() {
			if reason := recover(); reason != nil {
				t.Fatalf("the lane went through all messages that it holds: %v", reason)
			}
		}()
		owners = append(owners, f.take(0))
		owners[0].releaseReceiveMemory()
	}()
	for index, next := range nexts {
		if owner := owners[index]; owner.receivePack.decodedOwner == nil {
			owner.receivePack.decodedOwner, owner.receivePack.ingressListNext = owner, next
		}
	}
	for _, owner := range owners[1:] {
		owner.releaseReceiveMemory()
	}
	if used := f.root.UsedByteCount(); used != 0 {
		t.Fatalf("%d bytes used without a message", used)
	}
}

// Random arrivals, returns, deliveries and loans, with copies, on a lane that holds up
// to six hundred messages. Every decision is that of the plain list of all messages,
// newest first.
func TestReceiveIngressDecidesAsTheListOfAllMessages(t *testing.T) {
	type owned struct {
		pack   *ReceivePack
		number uint64
		loan   ByteCount
	}
	most, yes := 0, map[string]int{}
	for seed := range int64(3) {
		random := rand.New(rand.NewSource(seed))
		f := newReceiveIngressFixture(t)
		sequence, promise := f.sequence, &f.sequence.holdPromise
		// newest first
		all := []*owned{}
		end := uint64(0)
		// The owner's own checks, as the lane made them for each of the list.
		pays := func(message *owned) bool {
			return message.pack.receivePublishedReliable && message.pack.receiveConsumerData && message.loan == 0
		}
		prefix := func(number uint64) bool {
			floor := promise.ingressFloor
			if number <= floor || 64 < number-floor {
				return false
			}
			present := map[uint64]bool{}
			tooOld := false
			for index, message := range all {
				tooOld = tooOld || index == 256
				if pays(message) && floor <= message.number && message.number < number {
					present[message.number] = true
				}
				if uint64(len(present)) == number-floor {
					if tooOld {
						// not among the newest 256
						yes["paid too early for"]++
					}
					return !tooOld
				}
			}
			return false
		}
		agree := func(what string, number uint64, got bool, want bool) {
			t.Helper()
			if got != want {
				t.Fatalf("seed %d, %d messages held, delivery at %d: %s message %d is %t, want %t", seed, len(all), promise.ingressFloor, what, number, got, want)
			}
			if want {
				yes[what]++
			}
		}
		for step := range 12000 {
			// it fills and empties again
			grows := step/1500%2 == 0
			f.root.admissionLock.Lock()
			floor := promise.ingressFloor
			number := floor + uint64(random.Intn(80))
			if random.Intn(3) == 0 {
				number = uint64(random.Int63n(int64(end) + 3))
			}
			has := slices.ContainsFunc(all, func(message *owned) bool { return message.number == number })
			agree("a copy of", number, sequence.receiveIngressDuplicateWithLock(NewId(), number), has)
			agree("another copy of", number, sequence.hasCopyWithLock(number, nil), has)
			agree("any but", number, sequence.hasReceiveIngress(), len(all) != 0)
			withNumber := []*ReceivePack{}
			for _, message := range all {
				if message.number == number {
					withNumber = append(withNumber, message.pack)
				}
			}
			if !slices.Equal(slices.Collect(sequence.receiveIngressWithNumberWithLock(number)), withNumber) {
				t.Fatalf("seed %d: another list of the messages with number %d", seed, number)
			}
			if len(all) != 0 && random.Intn(20) == 0 {
				id := all[random.Intn(len(all))].pack.decodedOwner.receiveItem.messageId
				agree("an id of", end+100, sequence.receiveIngressDuplicateWithLock(id, end+100), true)
			}
			beyond := slices.ContainsFunc(all, func(message *owned) bool { return number < message.number })
			if promise.set {
				beyond = beyond || number < promise.boundary
			}
			agree("held beyond", number, sequence.receiveHoldsBeyondWithLock(number), beyond)
			for _, number := range []uint64{number, floor + 1 + uint64(random.Intn(8))} {
				agree("paid below", number, sequence.receiveConsumerRecoveryPrefixWithLock(number, f.receive), prefix(number))
			}
			if sequence.receiveIngress.count != len(all) {
				t.Fatalf("seed %d: %d messages held, want %d", seed, sequence.receiveIngress.count, len(all))
			}
			f.root.admissionLock.Unlock()
			most = max(most, len(all))

			switch {
			case random.Intn(12) == 0:
				// delivery goes on, and the promise ends at another message
				f.root.admissionLock.Lock()
				boundary := promise.boundary
				promise.ingressFloor += uint64(random.Intn(12))
				if random.Intn(40) == 0 {
					promise.ingressFloor += 400
				}
				lowered := false
				if random.Intn(3) == 0 {
					promise.set = random.Intn(4) != 0
					promise.boundary = 0
					if promise.set {
						promise.boundary = promise.ingressFloor + uint64(random.Intn(200))
					}
					lowered = promise.boundary < boundary
				}
				sequence.endReceiveIngressLoansWithLock(lowered)
				loans := ByteCount(0)
				for _, message := range all {
					if message.number < promise.ingressFloor || lowered && promise.boundary <= message.number {
						message.loan = 0
					}
					if message.pack.ingressLoanByteCount != message.loan {
						t.Fatalf("seed %d: message %d has a loan of %d, want %d", seed, message.number, message.pack.ingressLoanByteCount, message.loan)
					}
					loans += message.loan
				}
				if promise.ingressLoanByteCount != loans {
					t.Fatalf("seed %d: loans of %d, want %d", seed, promise.ingressLoanByteCount, loans)
				}
				f.root.admissionLock.Unlock()
			case len(all) != 0 && (!grows && random.Intn(5) != 0 || random.Intn(5) == 0):
				index := random.Intn(len(all))
				if random.Intn(2) == 0 {
					index = len(all) - 1
				}
				all[index].pack.decodedOwner.releaseReceiveMemory()
				all = slices.Delete(all, index, index+1)
			case len(all) < 600:
				number := max(end, promise.ingressFloor) + uint64(random.Intn(3))
				if random.Intn(2) == 0 {
					number = promise.ingressFloor + uint64(random.Intn(24))
				}
				pack := &f.take(number).receivePack
				end = max(end, number+1)
				f.root.admissionLock.Lock()
				pack.receivePublishedReliable, pack.receiveConsumerData = random.Intn(20) != 0, random.Intn(20) != 0
				if pack.ingressLoanByteCount == 0 && promise.set && promise.ingressFloor <= number && number < promise.boundary && random.Intn(3) == 0 {
					pack.ingressLoanByteCount = 1024
					promise.ingressLoanByteCount += 1024
				}
				all = slices.Insert(all, 0, &owned{pack: pack, number: number, loan: pack.ingressLoanByteCount})
				f.root.admissionLock.Unlock()
			}
		}
		sequence.releaseHoldPromise()
		for _, message := range all {
			message.pack.decodedOwner.releaseReceiveMemory()
		}
		if used, counted := f.root.UsedByteCount(), f.root.CountedByteCount(); used != 0 || counted != 0 {
			t.Fatalf("%d bytes used and %d counted at the end", used, counted)
		}
	}
	for _, what := range []string{"a copy of", "an id of", "held beyond", "paid below", "paid too early for"} {
		if most <= 256 || yes[what] < 100 {
			t.Fatalf("premise: at most %d messages held, decisions %v", most, yes)
		}
	}
	t.Logf("at most %d messages held, decisions %v", most, yes)
}

// A lane with few messages has no table. One that needs it has it counted, keeps it
// while it fills and empties, and gives it back when it has long done without it or
// ends.
func TestReceiveIngressTableIsCountedAndGivenBack(t *testing.T) {
	f := newReceiveIngressFixture(t)
	ingress, next := &f.sequence.receiveIngress, uint64(0)
	pass := func(count int) {
		t.Helper()
		owners := []*decodedPackOwner{}
		for range count {
			owners = append(owners, f.take(next))
			next++
		}
		for _, owner := range owners {
			owner.releaseReceiveMemory()
		}
	}
	require := func(has bool) {
		t.Helper()
		want := ByteCount(0)
		if has {
			want = 2048
		}
		if counted := f.root.CountedByteCount(); (ingress.table != nil) != has || counted != want {
			t.Fatalf("table there: %t, counted %d, want %t, %d", ingress.table != nil, counted, has, want)
		}
	}
	pass(32)
	require(false)
	pass(33)
	require(true)
	table := ingress.table
	for range 100 {
		pass(40)
		pass(900)
		pass(5)
	}
	if require(true); ingress.table != table {
		t.Fatal("the lane made another table while it still used one")
	}
	for range 1100 {
		pass(1)
	}
	require(false)
	pass(33)
	require(true)
	last := f.take(next)
	f.sequence.releaseHoldPromise()
	require(true)
	last.releaseReceiveMemory()
	require(false)

	other := newReceiveIngressFixture(t)
	f, ingress, next = other, &other.sequence.receiveIngress, 0
	pass(33)
	f.sequence.releaseHoldPromise()
	require(false)
}

// The boundary of a promise falls, or the promise ends, while messages that borrowed
// from it are on their way. Those past it give their loans back and the others keep
// theirs, with a few messages held and with many.
func TestReceiveLoansEndWithTheirPromise(t *testing.T) {
	for _, others := range []int{0, 100, 400} {
		f := newReceiveIngressFixture(t)
		sequence, promise := f.sequence, &f.sequence.holdPromise
		held := []*decodedPackOwner{}
		for index := range others {
			held = append(held, f.take(uint64(1000+index)))
		}
		const cost = receiveIngressTestByteCount
		sequence.settleHoldPromise(true, 300, 8*cost)
		// 276 is on the same list of the table as 20
		owners := []*decodedPackOwner{}
		for _, number := range []uint64{0, 20, 60, 276} {
			owners = append(owners, f.take(number))
		}
		require := func(what string, want ...ByteCount) {
			t.Helper()
			sum := ByteCount(0)
			for index, owner := range owners {
				if loan := owner.receivePack.ingressLoanByteCount; loan != want[index] {
					t.Fatalf("%d others, %s: message %d has a loan of %d, want %d", others, what, owner.receiveItem.sequenceNumber, loan, want[index])
				}
				sum += want[index]
			}
			if promise.ingressLoanByteCount != sum {
				t.Fatalf("%d others, %s: loans of %d in all, want %d", others, what, promise.ingressLoanByteCount, sum)
			}
		}
		require("lent", cost, cost, cost, cost)
		sequence.settleHoldPromise(true, 300, 8*cost)
		require("the same boundary", cost, cost, cost, cost)
		sequence.settleHoldPromise(true, 60, 8*cost)
		require("a lower boundary", cost, cost, 0, 0)
		sequence.nextSequenceNumber = 5
		sequence.publishReceiveMemoryFloor()
		require("delivery goes on", 0, cost, 0, 0)
		sequence.settleHoldPromise(false, 0, 0)
		require("no promise", 0, 0, 0, 0)
		for _, owner := range slices.Concat(owners, held) {
			owner.releaseReceiveMemory()
		}
		sequence.releaseHoldPromise()
		if used, counted := f.root.UsedByteCount(), f.root.CountedByteCount(); used != 0 || counted != 0 {
			t.Fatalf("%d others: %d bytes used and %d counted at the end", others, used, counted)
		}
	}
}
