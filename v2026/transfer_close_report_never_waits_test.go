// A close never waits for its report (owner 2026-12-21, "Never wait"). While
// the reports' share of the client's close report ledger is full, every path
// that closes a contract, mid-run or at a sequence's end, makes its report,
// which is counted past the share, and goes on at once; the reports still go
// out, in the order made, when the platform acknowledges. The platform's
// acknowledgements are held at a real control receiver, so the share stays full
// until a test releases them.
package connect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
	"google.golang.org/protobuf/proto"
)

type closeReportShareHarness struct {
	*closeSequencesHarness
	// exact budgets of the sequences' retained Packs
	sendBudget    *TransferMemoryBudget
	receiveBudget *TransferMemoryBudget
	// lets the platform acknowledge, which drains the ledger
	releaseAcknowledgements func()
}

// A client whose close report ledger has room for one report in the reports'
// share.
func newCloseReportShareHarness(t *testing.T, configure ...func(*ClientSettings)) *closeReportShareHarness {
	t.Helper()
	root := NewTransferMemoryBudget(mib(64))
	self := &closeReportShareHarness{
		sendBudget:    NewTransferMemoryBudgetWithParent(mib(16), root),
		receiveBudget: NewTransferMemoryBudgetWithParent(mib(16), root),
	}
	self.closeSequencesHarness = newCloseSequencesHarness(t, append([]func(*ClientSettings){func(settings *ClientSettings) {
		settings.ContractManagerSettings.CloseReportSyncMaxCount = 1
		settings.ContractManagerSettings.CloseReportByteCount = 256
		settings.ContractManagerSettings.CloseReportQueueByteCount = 256
		settings.SendBufferSettings.ResendQueueBudget = self.sendBudget
		settings.SendBufferSettings.ResendQueueRetainedByteAccounting = true
		settings.SendBufferSettings.SequenceMemoryByteCount = 0
		settings.ReceiveBufferSettings.ReceiveQueueBudget = self.receiveBudget
		settings.ReceiveBufferSettings.ReceiveQueueRetainedByteAccounting = true
	}}, configure...)...)
	self.releaseAcknowledgements = self.holdControlAcknowledgements()
	return self
}

// Closes one unrelated contract, whose report the platform does not
// acknowledge, so the reports' share is full.
func (self *closeReportShareHarness) fillCloseReportShare() Id {
	self.t.Helper()
	contractId := NewId()
	self.client.ContractManager().CloseContract(contractId, 11, 3)
	synctest.Wait()
	return contractId
}

func (self *closeReportShareHarness) requireLedgerDrained() {
	self.t.Helper()
	if _, held := self.client.ContractManager().closeReportLedgerByteCounts(); held != 0 {
		self.t.Fatalf("the close report ledger holds %d bytes after every report was acknowledged", held)
	}
}

// Sends one message, and returns where its completion arrives.
func (self *closeReportShareHarness) sendWithResult(destinationId Id, content string) <-chan error {
	self.t.Helper()
	result := make(chan error, 1)
	frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: content})
	if !self.client.SendWithTimeout(frame, destinationId, func(err error) { result <- err }, time.Second) {
		MessagePoolReturn(frame.MessageBytes)
		self.t.Fatal("send was not admitted")
	}
	return result
}

func (self *closeReportShareHarness) sendSequence(destinationId Id) *SendSequence {
	self.t.Helper()
	sequence := self.client.sendBuffer.lookupSendSequence(sendSequenceId{Destination: destinationId}, nil)
	if sequence == nil {
		self.t.Fatal("the fixture has no send sequence")
	}
	return sequence
}

// A send sequence to a new destination on the harness client that does not
// run, so a test calls its loop's steps itself, with the contract it sends on.
func (self *closeReportShareHarness) newIdleSendSequence() (*SendSequence, *sequenceContract) {
	self.t.Helper()
	ctx, cancel := context.WithCancel(self.t.Context())
	self.t.Cleanup(cancel)
	sequence := NewSendSequence(
		ctx,
		self.client,
		nil,
		NewId(),
		MultiHopId{},
		false,
		false,
		false,
		sequenceTlsRoleClient,
		false,
		DefaultSendBufferSettings(),
	)
	self.t.Cleanup(sequence.cancel)
	current := self.newIdleSendContract(sequence)
	sequence.sendContract = current
	sequence.sendContractAcked = true
	return sequence, current
}

// An open send contract of the idle sequence, of 100000 bytes.
func (self *closeReportShareHarness) newIdleSendContract(sequence *SendSequence) *sequenceContract {
	contract := &sequenceContract{
		log:                        self.client.log,
		localId:                    NewId(),
		tag:                        "s",
		contractId:                 NewId(),
		transferByteCount:          ByteCount(100000),
		effectiveTransferByteCount: ByteCount(100000),
		path: TransferPath{
			SourceId:      self.client.ClientId(),
			DestinationId: sequence.destination,
		},
	}
	sequence.openSendContracts[contract.contractId] = contract
	return contract
}

func requireSequenceRunning(t *testing.T, done <-chan struct{}, running bool) {
	t.Helper()
	select {
	case <-done:
		if running {
			t.Fatal("the sequence ended")
		}
	default:
		if !running {
			t.Fatal("the sequence still runs, waiting to report a contract")
		}
	}
}

// Runs a step that closes a contract on a goroutine of its own, as the
// sequence's loop or a caller would, and fails when it has not returned once
// the bubble is idle: it waits for room for its report.
func requireClosesWithoutWaiting(t *testing.T, name string, step func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		step()
	}()
	synctest.Wait()
	select {
	case <-done:
	default:
		t.Fatalf("%s waits for room to report a contract", name)
	}
}

// A send sequence ends with unacknowledged Packs while the reports' share is
// full. It reports its contract, fails its Packs, gives their bytes back and
// ends, all at once; the report goes out when the platform acknowledges.
func TestSendSequenceEndsAtOnceWithTheCloseReportShareFull(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t)
		destinationId := NewId()
		contractId := h.queueSendContract(ContractKey{Destination: DestinationId(destinationId)})
		results := []<-chan error{}
		for range 4 {
			results = append(results, h.sendWithResult(destinationId, "unacknowledged"))
		}
		synctest.Wait()
		sequence := h.sendSequence(destinationId)
		if h.sendBudget.UsedByteCount() == 0 || sequence.openSendContracts[contractId] == nil {
			t.Fatal("the fixture retained no Pack under its contract")
		}
		h.fillCloseReportShare()

		sequence.Cancel()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, false)
		if used := h.sendBudget.UsedByteCount(); used != 0 {
			t.Fatalf("the ended sequence holds %d bytes of the resend budget", used)
		}
		for i, result := range results {
			select {
			case err := <-result:
				if err == nil {
					t.Fatalf("Pack %d completed without an acknowledgement", i)
				}
			default:
				t.Fatalf("Pack %d's caller still waits after its sequence ended", i)
			}
		}
		reports := h.reportsFor(contractId)
		if len(reports) != 1 || reports[0].checkpoint || reports[0].acked != 0 || reports[0].unacked == 0 {
			t.Fatalf("send contract reports = %+v, want one final with the unacknowledged Packs", reports)
		}

		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireLedgerDrained()
	})
}

// A receive sequence ends with a Pack held out of order while the reports'
// share is full. It checkpoints its contract, gives the held bytes back and
// ends, all at once.
func TestReceiveSequenceEndsAtOnceWithTheCloseReportShareFull(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t)
		sender := h.newSender()
		contractId, contractFrame := h.newReceiveContract(sender.sourceId)
		byteCount := h.deliver(sender, contractFrame, closeSequencesMessageFrame("first"))
		sender.sequenceNumber += 1
		h.deliver(sender, nil, closeSequencesMessageFrame("behind a gap"))
		synctest.Wait()
		sequence := h.receiveSequences(sender.sourceId)[0]
		if h.receiveBudget.UsedByteCount() == 0 {
			t.Fatal("the fixture held no Pack")
		}
		h.fillCloseReportShare()

		sequence.Cancel()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, false)
		if used := h.receiveBudget.UsedByteCount(); used != 0 {
			t.Fatalf("the ended sequence holds %d bytes of the receive budget", used)
		}
		h.requireReports(contractId, closeSequencesReport{acked: uint64(byteCount), checkpoint: true})

		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireLedgerDrained()
	})
}

// A send sequence flushes its contract queue at its end before its Packs'
// callbacks run. A send a callback makes goes to the sequence's replacement,
// whose contracts queue under the same key; a flush after the callbacks closed
// such a contract unused, with (0, 0), before the replacement could take it.
func TestSendSequenceExitLeavesTheContractsQueuedDuringItsCallbacks(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t)
		// the platform acknowledges, so the reports retire as made and only
		// the order of the exit's steps is under test
		h.releaseAcknowledgements()
		destinationId := NewId()
		contractKey := ContractKey{Destination: DestinationId(destinationId)}
		h.queueSendContract(contractKey)
		replacementContractIds := make(chan Id, 1)
		frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "unacknowledged"})
		callback := func(err error) {
			if err == nil {
				return
			}
			// the contract the replacement's request brings, as a
			// CreateContractResult queues it
			contractId := NewId()
			storedContractBytes, err := proto.Marshal(&protocol.StoredContract{
				ContractId:        contractId.Bytes(),
				TransferByteCount: uint64(mib(1)),
				SourceId:          h.client.ClientId().Bytes(),
				DestinationId:     destinationId.Bytes(),
			})
			if err == nil {
				err = h.client.ContractManager().addContract(contractKey, &protocol.Contract{
					StoredContractBytes: storedContractBytes,
					ProvideMode:         protocol.ProvideMode_Network,
				})
			}
			if err != nil {
				t.Error(err)
				return
			}
			replacementContractIds <- contractId
		}
		if !h.client.SendWithTimeout(frame, destinationId, callback, time.Second) {
			MessagePoolReturn(frame.MessageBytes)
			t.Fatal("send was not admitted")
		}
		synctest.Wait()
		sequence := h.sendSequence(destinationId)

		sequence.Cancel()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, false)
		var replacementContractId Id
		select {
		case replacementContractId = <-replacementContractIds:
		default:
			t.Fatal("the Pack's callback did not run at the sequence's end")
		}
		h.requireReports(replacementContractId)
		if !h.client.ContractManager().hasQueuedContract(contractKey) {
			t.Fatal("the ended sequence closed the contract queued for its replacement")
		}
	})
}

// A contract too small for a Pack and its opening reservation is closed
// unused mid-run. With the reports' share full the sequence closes it, takes
// the next queued contract, closes that one too, and goes on.
func TestSendSequenceClosesAContractTooSmallForItsPackWithoutWaiting(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t, func(settings *ClientSettings) {
			// a 1-MiB contract has room for its opening reservation and not for
			// a Pack beside it, so it closes unused, with no count
			settings.SendBufferSettings.MinMessageByteCount = kib(600)
			settings.SendBufferSettings.ContractFillFraction = 1
			settings.ContractManagerSettings.StandardContractTransferByteCount = mib(8)
		})
		destinationId := NewId()
		contractKey := ContractKey{Destination: DestinationId(destinationId)}
		h.fillCloseReportShare()
		contractIds := []Id{h.queueSendContract(contractKey), h.queueSendContract(contractKey)}
		result := h.sendWithResult(destinationId, "no room")
		synctest.Wait()
		for _, contractId := range contractIds {
			h.requireReports(contractId, closeSequencesReport{})
		}
		sequence := h.sendSequence(destinationId)
		select {
		case err := <-result:
			t.Fatalf("the Pack completed (%v) while its sequence waits for a contract", err)
		default:
		}

		sequence.Cancel()
		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireLedgerDrained()
	})
}

// A successor taken to announce ahead is closed unused when the current
// contract has no room for the announcement. With the reports' share full the
// announcement step closes it and returns.
func TestSendSequenceClosesAnAheadContractWithoutWaiting(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t)
		sequence, current := h.newIdleSendSequence()
		// no room for one more minimum message
		current.minUpdateByteCount = 64
		current.ackedByteCount = current.effectiveTransferByteCount
		aheadContractId := h.queueSendContract(sequence.contractMetadata().key)
		h.fillCloseReportShare()

		requireClosesWithoutWaiting(t, "the announcement", sequence.announceContractAhead)
		if sequence.aheadSendContract != nil {
			t.Fatal("the sequence announced a successor its contract has no room for")
		}
		h.requireReports(aheadContractId, closeSequencesReport{})

		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireLedgerDrained()
	})
}

// An acknowledgement batch that retires a contract the sequence moved past
// closes it mid-run. With the reports' share full the batch closes it and
// acknowledges the items after it.
func TestSendSequenceRetiresAContractInAnAcknowledgementBatchWithoutWaiting(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t)
		sequence, current := h.newIdleSendSequence()
		previous := h.newIdleSendContract(sequence)
		if !previous.update(100) || !current.update(50) {
			t.Fatal("the fixture's contracts refused their debits")
		}
		h.fillCloseReportShare()

		requireClosesWithoutWaiting(t, "the acknowledgement batch", func() {
			sequence.ackItem(newContractSendItem(&previous.contractId, 1, 100))
			sequence.ackItem(newContractSendItem(&current.contractId, 2, 50))
		})
		if current.ackedByteCount != 50 {
			t.Fatalf("the item after the retirement acknowledged %d bytes, want 50", current.ackedByteCount)
		}
		if sequence.openSendContracts[previous.contractId] != nil {
			t.Fatal("the retired contract is still open")
		}
		h.requireReports(previous.contractId, closeSequencesReport{acked: 100})

		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireLedgerDrained()
	})
}

// A retired contract a no-acknowledgement writer still held closes when the
// writer's lease ends, on the sequence's accounting step. With the reports'
// share full the step closes it and returns.
func TestSendSequenceClosesANoAckRetiredContractWithoutWaiting(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t)
		sequence, _ := h.newIdleSendSequence()
		previous := h.newIdleSendContract(sequence)
		if !previous.acquireNoAckWriter() {
			t.Fatal("the fixture's contract admitted no writer")
		}
		sequence.retireSendContract(previous)
		if sequence.pendingNoAckContractCloses[previous.contractId] != previous {
			t.Fatal("the retirement did not wait for the writer's lease")
		}
		h.fillCloseReportShare()
		// the write failed: its lease ends with no accounting record
		previous.releaseNoAckWriter()

		requireClosesWithoutWaiting(t, "the accounting step", sequence.applyNoAckFastPathAccounting)
		if sequence.openSendContracts[previous.contractId] != nil || len(sequence.pendingNoAckContractCloses) != 0 {
			t.Fatal("the retired contract is still open")
		}
		h.requireReports(previous.contractId, closeSequencesReport{})

		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireLedgerDrained()
	})
}

// A receive sequence keeps MaxOpenReceiveContract contracts open and closes
// the oldest when a sender moves to a new one. With the reports' share full it
// closes it and delivers the message the new contract came with.
func TestReceiveSequenceTrimsAContractWithoutWaiting(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t, func(settings *ClientSettings) {
			settings.ReceiveBufferSettings.MaxOpenReceiveContract = 1
		})
		sender := h.newSender()
		previousContractId, previousFrame := h.newReceiveContract(sender.sourceId)
		previousByteCount := h.deliver(sender, previousFrame, closeSequencesMessageFrame("previous"))
		synctest.Wait()
		h.fillCloseReportShare()
		_, contractFrame := h.newReceiveContract(sender.sourceId)
		h.deliver(sender, contractFrame, closeSequencesMessageFrame("current"))
		synctest.Wait()
		if delivered := h.delivered("current"); delivered != 1 {
			t.Fatalf("the message on the new contract was delivered %d times, want once", delivered)
		}
		h.requireReports(previousContractId, closeSequencesReport{acked: uint64(previousByteCount)})

		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireLedgerDrained()
	})
}

// The platform's close request for a contract a receive sequence moved past
// closes it mid-run. With the reports' share full the sequence closes it and
// delivers what comes next.
func TestReceiveSequenceAppliesACloseRequestWithoutWaiting(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t)
		sender := h.newSender()
		previousContractId, previousFrame := h.newReceiveContract(sender.sourceId)
		previousByteCount := h.deliver(sender, previousFrame, closeSequencesMessageFrame("previous"))
		_, contractFrame := h.newReceiveContract(sender.sourceId)
		h.deliver(sender, contractFrame, closeSequencesMessageFrame("current"))
		synctest.Wait()
		h.fillCloseReportShare()
		h.closeSequences([]Id{previousContractId}, nil)
		synctest.Wait()
		h.requireReports(previousContractId, closeSequencesReport{acked: uint64(previousByteCount)})
		h.deliver(sender, nil, closeSequencesMessageFrame("after"))
		synctest.Wait()
		if delivered := h.delivered("after"); delivered != 1 {
			t.Fatalf("the message after the close request was delivered %d times, want once", delivered)
		}

		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireLedgerDrained()
	})
}

// A contract the platform grants after the send sequence that asked for it
// promoted or closed is closed unused by the request's callback. With the
// reports' share full the callback closes it and returns.
func TestContractResultForADrainedQueueClosesItWithoutWaiting(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t)
		manager := h.client.ContractManager()
		destinationId := NewId()
		contractKey := ContractKey{Destination: DestinationId(destinationId)}
		contractQueue := manager.openContractQueue(contractKey)
		defer manager.closeContractQueue(contractKey, contractQueue)
		// the sequence's end drains the generation the request was made from
		manager.FlushContractQueue(contractKey, false)
		h.fillCloseReportShare()
		contractId := NewId()
		storedContractBytes, err := proto.Marshal(&protocol.StoredContract{
			ContractId:        contractId.Bytes(),
			TransferByteCount: uint64(mib(1)),
			SourceId:          h.client.ClientId().Bytes(),
			DestinationId:     destinationId.Bytes(),
		})
		if err != nil {
			t.Fatal(err)
		}
		frame := RequireToFrameWithDefaultProtocolVersion(&protocol.CreateContractResult{
			Contract: &protocol.Contract{
				StoredContractBytes: storedContractBytes,
				ProvideMode:         protocol.ProvideMode_Network,
			},
		})

		requireClosesWithoutWaiting(t, "the request's callback", func() {
			if err := manager.handleControlFrameForQueue(contractKey, contractQueue, frame); err != nil {
				t.Error(err)
			}
		})
		h.requireReports(contractId, closeSequencesReport{})

		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireLedgerDrained()
	})
}

// The first Pack with an explicit route closes the contracts queued for the
// direct path, on its caller, under the sequence's Pack lock. With the
// reports' share full the caller closes them and its send goes on.
func TestSendSequenceRouteAdoptionClosesQueuedContractsWithoutWaiting(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t)
		destinationId := NewId()
		contractKey := ContractKey{Destination: DestinationId(destinationId)}
		h.queueSendContract(contractKey)
		h.sendWithResult(destinationId, "direct")
		synctest.Wait()
		sequence := h.sendSequence(destinationId)
		queuedContractId := h.queueSendContract(contractKey)
		h.fillCloseReportShare()

		requireClosesWithoutWaiting(t, "the routed send", func() {
			frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "routed"})
			if !h.client.SendMultiHopWithTimeout(frame, RequireMultiHopId(NewId(), destinationId), nil, 0) {
				MessagePoolReturn(frame.MessageBytes)
			}
		})
		h.requireReports(queuedContractId, closeSequencesReport{})

		sequence.Cancel()
		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireLedgerDrained()
	})
}

// A take closes the queued contracts that expired before it. With the
// reports' share full it closes them and returns.
func TestTakeContractClosesExpiredContractsWithoutWaiting(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newCloseReportShareHarness(t, func(settings *ClientSettings) {
			settings.ContractManagerSettings.ContractQueueExpireTimeout = time.Minute
			// the take expires the contract, not the manager's own pass
			settings.ContractManagerSettings.ContractQueueExpireInterval = 50 * time.Second
		})
		contractKey := ContractKey{Destination: DestinationId(NewId())}
		time.Sleep(45 * time.Second)
		contractId := h.queueSendContract(contractKey)
		h.fillCloseReportShare()
		time.Sleep(time.Minute + time.Second)

		requireClosesWithoutWaiting(t, "the take", func() {
			if contract := h.client.ContractManager().TakeContract(t.Context(), contractKey, 0); contract != nil {
				t.Error("the take returned an expired contract")
			}
		})
		h.requireReports(contractId, closeSequencesReport{})

		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireLedgerDrained()
	})
}
