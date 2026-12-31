// A payer out of balance is answered InsufficientBalance on every contract it
// pays for until its balance changes. Each refused need of its clients still
// asked every 1 to 5 s for its 30 s budget, so a free provider farm of about
// 1,350 clients sent the api up to about 11,000 refused requests a minute on
// 2026-12-14. These tests pin the client's hold of the requests it pays for
// (transfer_contract_balance_hold.go).
package connect

import (
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The settings of an out-of-balance hold test: the fixed 1 to 5 s retry
// schedule in a 30 s budget, no prewarm, and steps of exactly 7/8 of each
// backoff step: 4.375, 8.75, 17.5, 35 and then 52.5 s.
func outOfBalanceHoldTestSettings() *ClientSettings {
	settings := contractRetryTestSettings()
	settings.SendBufferSettings.PrewarmOpeningContract = false
	settings.SendBufferSettings.CreateContractRetryJitter = 0
	settings.SendBufferSettings.backendDegradedForTest = func() bool { return false }
	settings.ContractManagerSettings.outOfBalanceRandomForTest = func(n int64) int64 { return n / 4 }
	return settings
}

// Every contract request's time as an offset from `start`, in arrival order.
func (self *contractRetryOob) allRequestOffsets(start time.Time) []time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	offsets := []time.Duration{}
	for _, request := range self.requests {
		offsets = append(offsets, request.time.Sub(start))
	}
	return offsets
}

// Answers the requests in flight for which `match` holds with `answer`, in
// arrival order. Returns how many it answered.
func (self *pendingContractOob) answerWhere(match func(Id) bool, answer protocol.ContractError) int {
	answered := func() []pendingContractRequest {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		answered := []pendingContractRequest{}
		kept := []pendingContractRequest{}
		for _, request := range self.pending {
			if match(request.destinationId) {
				answered = append(answered, request)
			} else {
				kept = append(kept, request)
			}
		}
		self.pending = kept
		return answered
	}()
	for _, request := range answered {
		contractError := answer
		frame, err := ToFrame(&protocol.CreateContractResult{Error: &contractError}, DefaultProtocolVersion)
		if err != nil {
			panic(err)
		}
		// the result frames are borrowed by the callback
		request.callback([]*protocol.Frame{frame}, nil)
		MessagePoolReturn(frame.MessageBytes)
	}
	return len(answered)
}

// Twenty needs of one client, each to its own destination, refused for their
// payer's balance through one 30 s budget. The first answer, at 0, holds 4.375
// s; at the 7 s retries one request goes as the probe, refused, and holds 8.75
// s; at the 17 s retries one more, refused, holds 17.5 s, past the budget. So
// the client asks 3 times. Before, every need asked on its own schedule at 0,
// 1, 3, 7, 12, 17, 22 and 27 s: 160 requests, each refused.
func TestOutOfBalanceHoldsTheRequestsAClientPaysFor(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		oob := &contractRetryOob{
			clientId: NewId(),
			answer:   func(int) contractRetryAnswer { return contractRetryInsufficientBalance },
		}
		client := newContractRetryTestClient(t, oob, outOfBalanceHoldTestSettings())

		ackErrs := []chan error{sendContractRetryMessage(t, client, NewId())}
		// the first answer is in before the other needs ask, all at 0
		synctest.Wait()
		for range 19 {
			ackErrs = append(ackErrs, sendContractRetryMessage(t, client, NewId()))
		}
		for _, ackErr := range ackErrs {
			if err := <-ackErr; err == nil {
				t.Fatal("a refused acquisition must fail the message")
			}
		}
		requireContractRetryOffsets(t, "the client's requests", oob.allRequestOffsets(start), []time.Duration{
			0,
			7 * time.Second,
			17 * time.Second,
		})
		stats := client.ContractManager().LocalStats()
		// every need's key is dropped in each of the three holds
		if stats.OutOfBalanceHoldCount != 3 || stats.OutOfBalanceDropCount != 60 {
			t.Fatalf("holds = %d, dropped keys = %d, want 3 and 60", stats.OutOfBalanceHoldCount, stats.OutOfBalanceDropCount)
		}
		if isBackendDegraded() {
			t.Fatal("an out-of-balance answer tripped the process-wide degraded-backend gate")
		}
	})
}

// A payer that stays out of balance for ten minutes, with a new need as soon as
// the last one gives up. After the first minute the client asks at most twice
// a minute. Before, the need asked 8 times every 30 s, 16 times a minute.
func TestOutOfBalanceHoldBacksOffToAboutOnceAMinute(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		oob := &contractRetryOob{
			clientId: NewId(),
			answer:   func(int) contractRetryAnswer { return contractRetryInsufficientBalance },
		}
		client := newContractRetryTestClient(t, oob, outOfBalanceHoldTestSettings())

		destinationId := NewId()
		for time.Since(start) < 10*time.Minute {
			if err := <-sendContractRetryMessage(t, client, destinationId); err == nil {
				t.Fatal("a refused acquisition must fail the message")
			}
		}
		offsets := oob.allRequestOffsets(start)
		for minute := 1; minute < 10; minute += 1 {
			count := 0
			for _, offset := range offsets {
				if time.Duration(minute)*time.Minute <= offset && offset < time.Duration(minute+1)*time.Minute {
					count += 1
				}
			}
			if 2 < count {
				t.Fatalf("%d requests in minute %d, want at most 2; requests at %v", count, minute, offsets)
			}
		}
	})
}

// The probe granted ends the hold: the next request the client pays for, to
// another destination, goes at once and is granted.
func TestOutOfBalanceHoldEndsWhenItsProbeIsGranted(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		oob := &contractRetryOob{
			clientId: NewId(),
			answer: func(index int) contractRetryAnswer {
				if index == 0 {
					return contractRetryInsufficientBalance
				}
				return contractRetryGrant
			},
		}
		client := newContractRetryTestClient(t, oob, outOfBalanceHoldTestSettings())

		refusedId := NewId()
		sendContractRetryMessage(t, client, refusedId)
		// past the 1 and 3 s retries, held, and the 7 s one, the probe
		time.Sleep(8 * time.Second)
		synctest.Wait()
		requireContractRetryOffsets(t, "refused need", oob.requestOffsets(refusedId, start), []time.Duration{0, 7 * time.Second})
		if client.ContractManager().outOfBalanceHeld(time.Now()) {
			t.Fatal("a granted probe must end the hold")
		}

		otherId := NewId()
		sendContractRetryMessage(t, client, otherId)
		synctest.Wait()
		requireContractRetryOffsets(t, "next need", oob.requestOffsets(otherId, start), []time.Duration{8 * time.Second})
		if stats := client.ContractManager().LocalStats(); stats.ContractOpenCount != 2 {
			t.Fatalf("open contracts = %d, want both needs granted", stats.ContractOpenCount)
		}
	})
}

// A probe whose answer says nothing of the balance ends the hold and keeps its
// streak. Refused at 0 (a 4.375 s step), the probe at 7 s is answered setup
// and the hold ends; the retry at 12 s asks, is refused, and starts the second
// step, 8.75 s, so the next probe is the 22 s retry. A streak started over
// would have held 4.375 s and probed at 17 s.
func TestOutOfBalanceProbeWithoutBalanceAnswerEndsTheHold(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		oob := &contractRetryOob{
			clientId: NewId(),
			answer: func(index int) contractRetryAnswer {
				if index == 1 {
					return contractRetryRefuse
				}
				return contractRetryInsufficientBalance
			},
		}
		client := newContractRetryTestClient(t, oob, outOfBalanceHoldTestSettings())

		destinationId := NewId()
		if err := <-sendContractRetryMessage(t, client, destinationId); err == nil {
			t.Fatal("a refused acquisition must fail the message")
		}
		requireContractRetryOffsets(t, "refused need", oob.requestOffsets(destinationId, start), []time.Duration{
			0,
			7 * time.Second,
			12 * time.Second,
			22 * time.Second,
		})
	})
}

// Requests in flight together and refused together are one answer: the client
// holds one step. Two needs ask at 0 before either is answered; refused
// together they hold 4.375 s, and the 7 s retries send one probe. Counted as two
// answers, the hold would have stepped to 8.75 s and nothing would go at 7 s.
func TestOutOfBalanceRefusalsTogetherHoldOneStep(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		oob := &pendingContractOob{}
		client := newContractTestClientWithOob(t, NewId(), oob, outOfBalanceHoldTestSettings())

		firstId, secondId := NewId(), NewId()
		sendContractRetryMessage(t, client, firstId)
		sendContractRetryMessage(t, client, secondId)
		synctest.Wait()
		if count := oob.answerWhere(func(Id) bool { return true }, protocol.ContractError_InsufficientBalance); count != 2 {
			t.Fatalf("%d requests in flight at 0, want 2", count)
		}
		time.Sleep(7*time.Second + time.Second/2)
		synctest.Wait()
		offsets := append(oob.requestOffsets(firstId, start), oob.requestOffsets(secondId, start)...)
		slices.Sort(offsets)
		requireContractRetryOffsets(t, "both needs", offsets, []time.Duration{0, 0, 7 * time.Second})
		oob.answerWhere(func(Id) bool { return true }, protocol.ContractError_InsufficientBalance)
		if stats := client.ContractManager().LocalStats(); stats.OutOfBalanceHoldCount != 2 {
			t.Fatalf("holds = %d, want 2", stats.OutOfBalanceHoldCount)
		}
	})
}

// Only an out-of-balance answer to a request the client pays for holds. A
// setup refusal, and an out-of-balance answer to a companion request, which
// another network can pay for, leave each need on its own schedule.
func TestOutOfBalanceHoldIgnoresAnswersThatSayNothingOfTheClientsPayer(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	schedule := []time.Duration{
		0,
		1 * time.Second,
		3 * time.Second,
		7 * time.Second,
		12 * time.Second,
		17 * time.Second,
		22 * time.Second,
		27 * time.Second,
	}
	cases := []struct {
		name      string
		answer    contractRetryAnswer
		companion bool
	}{
		{name: "setup refusal", answer: contractRetryRefuse},
		{name: "reliability refusal", answer: contractRetryReliability},
		{name: "companion out of balance", answer: contractRetryInsufficientBalance, companion: true},
	}
	for _, c := range cases {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			oob := &contractRetryOob{
				clientId: NewId(),
				answer:   func(int) contractRetryAnswer { return c.answer },
			}
			client := newContractRetryTestClient(t, oob, outOfBalanceHoldTestSettings())

			destinationId := NewId()
			var ackErr chan error
			if c.companion {
				ackErr = sendCompanionRefusalMessage(t, client, destinationId)
			} else {
				ackErr = sendContractRetryMessage(t, client, destinationId)
			}
			if err := <-ackErr; err == nil {
				t.Fatalf("%s: a refused acquisition must fail the message", c.name)
			}
			requireContractRetryOffsets(t, c.name, oob.requestOffsets(destinationId, start), schedule)
			if stats := client.ContractManager().LocalStats(); stats.OutOfBalanceHoldCount != 0 {
				t.Errorf("%s: holds = %d, want 0", c.name, stats.OutOfBalanceHoldCount)
			}
		})
	}
}

// A hold drops only the requests the client pays for: its companion requests
// go on their own schedule while it runs.
func TestOutOfBalanceHoldLeavesCompanionRequests(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		paidId := NewId()
		companionId := NewId()
		oob := &contractRetryOob{
			clientId: NewId(),
			answer:   func(int) contractRetryAnswer { return contractRetryInsufficientBalance },
		}
		client := newContractRetryTestClient(t, oob, outOfBalanceHoldTestSettings())

		sendContractRetryMessage(t, client, paidId)
		synctest.Wait()
		if !client.ContractManager().outOfBalanceHeld(time.Now()) {
			t.Fatal("an out-of-balance answer to a request the client pays for must hold")
		}
		sendCompanionRefusalMessage(t, client, companionId)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		_, regularCount := oob.requestCounts(paidId)
		companionCount, _ := oob.requestCounts(companionId)
		if regularCount != 1 || companionCount != 3 {
			t.Fatalf("requests in the hold: paid %d, companion %d, want 1 and 3 (companion at %v)",
				regularCount, companionCount, fmt.Sprint(oob.requestOffsets(companionId, start)))
		}
	})
}
