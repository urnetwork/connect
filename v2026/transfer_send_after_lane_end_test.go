// A message sent just as its lane gave up waiting for a contract got an error at
// once, or asked for its contract off schedule, and a contract that had arrived for
// it could be closed unused: the lane told its senders before it was closed, or
// before the contract queue, which the next lane shares, was cleared. A lane now
// closes and clears first, and then tells its senders, of a failure or a delivery.
package connect

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Everything a message's sender was told, with the times.
type laneEndSender struct {
	start time.Time

	stateLock sync.Mutex
	times     []time.Duration
	errs      []error
}

func (self *laneEndSender) told(err error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.times = append(self.times, time.Since(self.start))
	self.errs = append(self.errs, err)
}

// Fails unless the sender was told of a failure at exactly these times.
func (self *laneEndSender) requireFailures(t *testing.T, name string, want ...time.Duration) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !slices.Equal(self.times, want) {
		t.Fatalf("%s was told at %v (%v), want %v", name, self.times, self.errs, want)
	}
	for _, err := range self.errs {
		if err == nil {
			t.Fatalf("%s was told of a delivery without a contract", name)
		}
	}
}

// Queues one message for `destinationId`. `told` runs on the lane's goroutine.
func sendLaneEndMessage(t *testing.T, client *Client, destinationId Id, told func(error)) {
	t.Helper()
	frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "lane end"})
	if !client.SendWithTimeout(frame, destinationId, told, -1) {
		MessagePoolReturn(frame.MessageBytes)
		t.Error("the send must enqueue")
	}
}

// Requests at 0, 1, 3, 7, 12, 17, 22 and 27 s of a message's 30 s for a contract.
func laneEndTestSettings() *ClientSettings {
	settings := contractRetryTestSettings()
	settings.SendBufferSettings.PrewarmOpeningContract = false
	settings.SendBufferSettings.CreateContractRetryJitter = 0
	return settings
}

// The request times of messages that begin their waits at `begins`, each over by
// `end`.
func laneEndRequestTimes(end time.Duration, begins ...time.Duration) []time.Duration {
	times := []time.Duration{}
	for i, begin := range begins {
		until := end
		if i+1 < len(begins) {
			until = begins[i+1]
		}
		for _, offset := range []time.Duration{0, 1, 3, 7, 12, 17, 22, 27} {
			if at := begin + offset*time.Second; at < until {
				times = append(times, at)
			}
		}
	}
	return times
}

// A sender that sends again as it is told of the failure gets the whole wait of a
// new message.
func TestMessageSentAsItsLaneGivesUpGetsItsOwnWait(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		oob := &contractRetryOob{clientId: NewId(), answer: func(int) contractRetryAnswer { return contractRetryRefuse }}
		client := newContractRetryTestClient(t, oob, laneEndTestSettings())
		destinationId := NewId()
		first, second := &laneEndSender{start: start}, &laneEndSender{start: start}
		secondTold := make(chan struct{}, 2)
		sendLaneEndMessage(t, client, destinationId, func(err error) {
			first.told(err)
			sendLaneEndMessage(t, client, destinationId, func(err error) {
				second.told(err)
				secondTold <- struct{}{}
			})
		})
		<-secondTold
		synctest.Wait()
		first.requireFailures(t, "the first message", 30*time.Second)
		second.requireFailures(t, "the message sent as the lane gave up", 60*time.Second)
		requireContractRetryOffsets(t, "both messages", oob.requestOffsets(destinationId, start),
			laneEndRequestTimes(60*time.Second, 0, 30*time.Second))
	})
}

// While a sender is still being told, the destination takes new messages: they
// open the next lane, which does not wait for that sender.
func TestMessageSentWhileItsLaneTellsASenderGetsItsOwnWait(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		oob := &contractRetryOob{clientId: NewId(), answer: func(int) contractRetryAnswer { return contractRetryRefuse }}
		client := newContractRetryTestClient(t, oob, laneEndTestSettings())
		destinationId := NewId()
		first, second := &laneEndSender{start: start}, &laneEndSender{start: start}
		telling, release := make(chan struct{}), make(chan struct{})
		secondTold := make(chan struct{}, 2)
		sendLaneEndMessage(t, client, destinationId, func(err error) {
			first.told(err)
			close(telling)
			<-release
		})
		<-telling
		sendLaneEndMessage(t, client, destinationId, func(err error) {
			second.told(err)
			secondTold <- struct{}{}
		})
		synctest.Wait()
		requireContractRetryOffsets(t, "the message sent while the first sender is told", oob.requestOffsets(destinationId, start),
			laneEndRequestTimes(31*time.Second, 0, 30*time.Second))
		close(release)
		<-secondTold
		synctest.Wait()
		first.requireFailures(t, "the first message", 30*time.Second)
		second.requireFailures(t, "the message sent while the first sender is told", 60*time.Second)
	})
}

// A lane that ends while its message waits for a contract leaves the next lane's
// first wait alone: the next lane's requests keep their schedule.
func TestMessageSentAsItsLaneEndsKeepsItsRequestSchedule(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		oob := &contractRetryOob{clientId: NewId(), answer: func(int) contractRetryAnswer { return contractRetryRefuse }}
		client := newContractRetryTestClient(t, oob, laneEndTestSettings())
		destinationId := NewId()
		first, second := &laneEndSender{start: start}, &laneEndSender{start: start}
		secondTold := make(chan struct{}, 2)
		sendLaneEndMessage(t, client, destinationId, func(err error) {
			first.told(err)
			sendLaneEndMessage(t, client, destinationId, func(err error) {
				second.told(err)
				secondTold <- struct{}{}
			})
			// until the next lane has asked and waits for its contract
			synctest.Wait()
		})
		// between the requests at 1 s and 3 s
		time.Sleep(2 * time.Second)
		client.sendBuffer.lookupSendSequence(sendSequenceId{Destination: destinationId}, nil).Cancel()
		<-secondTold
		synctest.Wait()
		first.requireFailures(t, "the first message", 2*time.Second)
		second.requireFailures(t, "the message sent as the lane ended", 32*time.Second)
		requireContractRetryOffsets(t, "both messages", oob.requestOffsets(destinationId, start),
			laneEndRequestTimes(32*time.Second, 0, 2*time.Second))
	})
}

// The running lane zero of a destination, and a data lane opened under the version
// that it advertised.
func openDataLane(t *testing.T, client *Client, destinationId Id) (laneZero *SendSequence, dataLane *SendSequence) {
	t.Helper()
	base := sendSequenceId{Destination: destinationId}
	laneZero = client.sendBuffer.lookupSendSequence(base, nil)
	client.sendBuffer.mutex.Lock()
	client.sendBuffer.logicalLaneVersions[base] = transferLogicalLaneVersion
	client.sendBuffer.mutex.Unlock()
	id := base
	id.LogicalLane = 1
	dataLane = client.sendBuffer.createSendSequence(id, &SendPack{
		TransferOptions: client.settings.DefaultTransferOpts,
		Destination:     destinationId,
		Ctx:             client.Ctx(),
	})
	if dataLane == nil || dataLane.logicalLaneBaseSequence != laneZero {
		t.Fatal("the lane beside lane zero did not open")
	}
	return laneZero, dataLane
}

// The lanes opened beside a lane zero end with it when it gives up, also when its
// sender sends again as it is told: the next lane zero did not open them, and they
// would stay open beside it, and cost their memory, until they are idle.
func TestLanesBesideTheLaneThatGivesUpEndWithIt(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		oob := &contractRetryOob{clientId: NewId(), answer: func(int) contractRetryAnswer { return contractRetryRefuse }}
		client := newContractRetryTestClient(t, oob, laneEndTestSettings())
		destinationId := NewId()
		first, second := &laneEndSender{start: start}, &laneEndSender{start: start}
		secondTold := make(chan struct{}, 2)
		sendLaneEndMessage(t, client, destinationId, func(err error) {
			first.told(err)
			sendLaneEndMessage(t, client, destinationId, func(err error) {
				second.told(err)
				secondTold <- struct{}{}
			})
		})
		synctest.Wait()
		laneZero, dataLane := openDataLane(t, client, destinationId)

		time.Sleep(30 * time.Second)
		synctest.Wait()
		first.requireFailures(t, "the first message", 30*time.Second)
		requireSequenceRunning(t, laneZero.done, false)
		select {
		case <-dataLane.done:
		default:
			t.Error("the lane beside it stayed open")
		}
		<-secondTold
	})
}

// Fails unless the lane ended and the contract of the next one is still queued,
// without a report that it closed.
func (self *closeReportShareHarness) requireNextLaneContract(sequence *SendSequence, contractKey ContractKey, contractId Id) {
	self.t.Helper()
	requireSequenceRunning(self.t, sequence.done, false)
	self.requireReports(contractId)
	if !self.client.ContractManager().hasQueuedContract(contractKey) {
		self.t.Fatal("the ended lane closed the contract queued for the next one")
	}
}

// A contract that arrives for the next lane while the last one gives up is not
// closed unused: it stays queued for the next lane.
func TestLaneThatGivesUpLeavesTheNextLanesContract(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t, func(settings *ClientSettings) {
			settings.SendBufferSettings.CreateContractTimeout = 30 * time.Second
		})
		// the platform acknowledges, so each report is made as its contract closes
		h.releaseAcknowledgements()
		destinationId := NewId()
		contractKey := ContractKey{Destination: DestinationId(destinationId)}
		nextContractIds := make(chan Id, 2)
		sendLaneEndMessage(t, h.client, destinationId, func(err error) {
			if err == nil {
				t.Error("a message without a contract was delivered")
			}
			// the contract that the next lane's request brings
			nextContractIds <- h.queueSendContract(contractKey)
		})
		synctest.Wait()
		sequence := h.sendSequence(destinationId)
		nextContractId := <-nextContractIds
		synctest.Wait()
		h.requireNextLaneContract(sequence, contractKey, nextContractId)
	})
}

// The same holds when a lane ends for another reason and tells the sender of a
// message that still waited in it, behind one that waits for its contract.
func TestLaneThatEndsWithAWaitingMessageLeavesTheNextLanesContract(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		destinationId := NewId()
		run := make(chan struct{})
		h := newCloseReportShareHarness(t, func(settings *ClientSettings) {
			// the lane starts once it holds both messages
			settings.SendBufferSettings.beforeRunSendSequenceForTest = func(id sendSequenceId) {
				if id.Destination == destinationId {
					<-run
				}
			}
		})
		h.releaseAcknowledgements()
		contractKey := ContractKey{Destination: DestinationId(destinationId)}
		firstTold := make(chan error, 2)
		nextContractIds := make(chan Id, 2)
		sendLaneEndMessage(t, h.client, destinationId, func(err error) { firstTold <- err })
		sendLaneEndMessage(t, h.client, destinationId, func(err error) {
			if err == nil {
				t.Error("a message that waited in an ended lane was delivered")
			}
			// the contract that the next lane's request brings
			nextContractIds <- h.queueSendContract(contractKey)
		})
		close(run)
		synctest.Wait()
		sequence := h.sendSequence(destinationId)
		if len(firstTold) != 0 || len(nextContractIds) != 0 {
			t.Fatal("the lane did not hold both messages")
		}

		sequence.Cancel()
		nextContractId := <-nextContractIds
		if err := <-firstTold; err == nil {
			t.Fatal("a message without a contract was delivered")
		}
		synctest.Wait()
		h.requireNextLaneContract(sequence, contractKey, nextContractId)
		if len(firstTold) != 0 || len(nextContractIds) != 0 {
			t.Fatal("a sender was told twice")
		}
	})
}

// The same holds for the sender of a delivered message: its acknowledgement came
// while the lane waited for the next message's contract, so the lane tells it of
// the delivery as it ends.
func TestLaneThatEndsWithADeliveryLeavesTheNextLanesContract(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t, func(settings *ClientSettings) {
			settings.SendBufferSettings.CreateContractTimeout = 30 * time.Second
		})
		h.releaseAcknowledgements()
		destinationId := NewId()
		contractKey := ContractKey{Destination: DestinationId(destinationId)}
		// room for the first message only
		h.queueSendContractWithByteCount(contractKey, kib(8))
		nextContractIds := make(chan Id, 2)
		sendLaneEndMessage(t, h.client, destinationId, func(err error) {
			if err != nil {
				t.Errorf("the acknowledged message failed: %v", err)
			}
			// the contract that the next lane's request brings
			nextContractIds <- h.queueSendContract(contractKey)
		})
		synctest.Wait()
		sequence := h.sendSequence(destinationId)
		if len(sequence.sendItems) == 0 {
			t.Fatal("the lane did not send the first message")
		}
		// the last item: the lane's opening contract may be one of its own before it
		item := sequence.sendItems[len(sequence.sendItems)-1]
		secondTold := h.sendWithResult(destinationId, strings.Repeat("x", int(kib(8))))
		synctest.Wait()
		ack := &protocol.Ack{MessageId: item.messageId.Bytes(), SequenceId: sequence.sequenceId.Bytes()}
		if ok, err := sequence.Ack(ack, 0); !ok || err != nil {
			t.Fatalf("the acknowledgement was not accepted: %t, %v", ok, err)
		}
		synctest.Wait()
		if len(secondTold) != 0 || len(nextContractIds) != 0 {
			t.Fatal("the lane does not wait for the second message's contract")
		}

		nextContractId := <-nextContractIds
		if err := <-secondTold; err == nil {
			t.Fatal("a message without a contract was delivered")
		}
		synctest.Wait()
		h.requireNextLaneContract(sequence, contractKey, nextContractId)
		if len(nextContractIds) != 0 {
			t.Fatal("a sender was told twice")
		}
	})
}
