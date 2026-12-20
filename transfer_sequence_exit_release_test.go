// A sequence that ends while the client's close report ledger is full waits to
// report its contracts. Everything else it holds goes first: the shared
// budgets its Packs were charged to, the callers waiting on them, and its
// place at the contract queue. The platform's acknowledgements are held at a
// real control receiver, so the ledger stays full until a test releases them.
package connect

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

type sequenceExitReleaseHarness struct {
	*closeSequencesHarness
	// exact budgets of the sequences' retained Packs
	sendBudget    *TransferMemoryBudget
	receiveBudget *TransferMemoryBudget
	// lets the platform acknowledge, which drains the ledger
	releaseAcknowledgements func()
}

// A client whose close report ledger holds one report.
func newSequenceExitReleaseHarness(t *testing.T, configure ...func(*ClientSettings)) *sequenceExitReleaseHarness {
	t.Helper()
	root := NewTransferMemoryBudget(mib(64))
	self := &sequenceExitReleaseHarness{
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

// Closes one unrelated contract, whose report the platform does not answer, so
// every later close waits.
func (self *sequenceExitReleaseHarness) fillCloseReportLedger() Id {
	self.t.Helper()
	contractId := NewId()
	self.client.ContractManager().CloseContract(contractId, 11, 3)
	synctest.Wait()
	self.requireWaitingCloses(0)
	return contractId
}

func (self *sequenceExitReleaseHarness) requireWaitingCloses(count int) {
	self.t.Helper()
	manager := self.client.ContractManager()
	manager.mutex.Lock()
	waitingCount := len(manager.closeReportLedgerWaiters)
	manager.mutex.Unlock()
	if waitingCount != count {
		self.t.Fatalf("%d closes wait for the ledger, want %d", waitingCount, count)
	}
}

func (self *sequenceExitReleaseHarness) requireLedgerDrained() {
	self.t.Helper()
	if _, used := self.client.ContractManager().closeReportLedgerByteCounts(); used != 0 {
		self.t.Fatalf("the close report ledger holds %d bytes after every report was acknowledged", used)
	}
}

// Sends one message, and returns where its completion arrives.
func (self *sequenceExitReleaseHarness) sendWithResult(destinationId Id, content string) <-chan error {
	self.t.Helper()
	result := make(chan error, 1)
	frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: content})
	if !self.client.SendWithTimeout(frame, destinationId, func(err error) { result <- err }, time.Second) {
		MessagePoolReturn(frame.MessageBytes)
		self.t.Fatal("send was not admitted")
	}
	return result
}

func (self *sequenceExitReleaseHarness) sendSequence(destinationId Id) *SendSequence {
	self.t.Helper()
	sequence := self.client.sendBuffer.lookupSendSequence(sendSequenceId{Destination: destinationId}, nil)
	if sequence == nil {
		self.t.Fatal("the fixture has no send sequence")
	}
	return sequence
}

func requireSequenceRunning(t *testing.T, done <-chan struct{}, running bool) {
	t.Helper()
	select {
	case <-done:
		if running {
			t.Fatal("the sequence ended, want it waiting to report its contract")
		}
	default:
		if !running {
			t.Fatal("the sequence still runs after every report was acknowledged")
		}
	}
}

// A send sequence ends with unacknowledged Packs while the ledger is full. It
// fails the Packs and gives their bytes back before it waits to report its
// contract; the report then goes out with the counts it ended with.
func TestSendSequenceExitReleasesItsPacksBeforeItWaitsToReport(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newSequenceExitReleaseHarness(t)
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
		h.fillCloseReportLedger()

		sequence.Cancel()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, true)
		h.requireWaitingCloses(1)
		if used := h.sendBudget.UsedByteCount(); used != 0 {
			t.Fatalf("the ended sequence holds %d bytes of the resend budget while it waits to report its contract", used)
		}
		for i, result := range results {
			select {
			case err := <-result:
				if err == nil {
					t.Fatalf("Pack %d completed without an acknowledgement", i)
				}
			default:
				t.Fatalf("Pack %d's caller still waits while the ended sequence waits to report its contract", i)
			}
		}

		h.releaseAcknowledgements()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, false)
		reports := h.reportsFor(contractId)
		if len(reports) != 1 || reports[0].checkpoint || reports[0].acked != 0 || reports[0].unacked == 0 {
			t.Fatalf("send contract reports = %+v, want one final with the unacknowledged Packs", reports)
		}
		h.requireLedgerDrained()
	})
}

// A send sequence canceled while it waits, mid-run, to report a contract it
// cannot use ends that wait: the callers of its Pack and of the one queued
// behind it hear at once, and the report still goes out when there is room.
func TestSendSequenceCanceledWhileItWaitsToReportReleasesItsPacks(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newSequenceExitReleaseHarness(t, func(settings *ClientSettings) {
			// a 1-MiB contract has room for its opening reservation and not for
			// a Pack beside it, so it closes unused, with no count
			settings.SendBufferSettings.MinMessageByteCount = kib(600)
			settings.SendBufferSettings.ContractFillFraction = 1
			settings.ContractManagerSettings.StandardContractTransferByteCount = mib(8)
		})
		destinationId := NewId()
		h.fillCloseReportLedger()
		contractId := h.queueSendContract(ContractKey{Destination: DestinationId(destinationId)})
		result := h.sendWithResult(destinationId, "no room")
		synctest.Wait()
		h.requireWaitingCloses(1)
		sequence := h.sendSequence(destinationId)
		queuedResult := h.sendWithResult(destinationId, "queued")
		if len(sequence.packs) != 1 {
			t.Fatalf("%d Packs are queued behind the waiting sequence, want 1", len(sequence.packs))
		}
		// keeps the exit waiting, as an open contract does
		h.queueSendContract(ContractKey{Destination: DestinationId(destinationId)})

		sequence.Cancel()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, true)
		for name, result := range map[string]<-chan error{"sending": result, "queued": queuedResult} {
			select {
			case err := <-result:
				if err == nil {
					t.Errorf("the %s Pack completed without a contract", name)
				}
			default:
				t.Errorf("the canceled sequence holds its %s Pack while it waits to report a contract", name)
			}
		}
		h.releaseAcknowledgements()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, false)
		h.requireReports(contractId, closeSequencesReport{})
		h.requireLedgerDrained()
	})
}

// The first Pack with an explicit route closes the contracts queued for the
// direct path, on its caller. When the sequence ends while that caller waits to
// report them, the caller is let go, and the sequence's exit, which needs the
// caller out of the sequence, releases what it holds.
func TestSendSequenceCanceledWhileACallerWaitsToReportLetsItGo(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newSequenceExitReleaseHarness(t)
		destinationId := NewId()
		contractKey := ContractKey{Destination: DestinationId(destinationId)}
		h.queueSendContract(contractKey)
		h.sendWithResult(destinationId, "direct")
		synctest.Wait()
		sequence := h.sendSequence(destinationId)
		successorContractId := h.queueSendContract(contractKey)
		h.fillCloseReportLedger()

		sent := make(chan bool, 1)
		go func() {
			frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "routed"})
			success := h.client.SendMultiHopWithTimeout(frame, RequireMultiHopId(NewId(), destinationId), nil, time.Second)
			if !success {
				MessagePoolReturn(frame.MessageBytes)
			}
			sent <- success
		}()
		synctest.Wait()
		h.requireWaitingCloses(1)

		sequence.Cancel()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, true)
		// its route write or a replacement sequence bounds the rest of the send
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case <-sent:
		default:
			t.Error("the caller still waits to report a contract for a sequence that ended")
		}
		if sequence.contractMultiRouteWriter != nil {
			t.Error("the ended sequence still holds its route writer")
		}
		h.releaseAcknowledgements()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, false)
		h.requireReports(successorContractId, closeSequencesReport{})
		h.requireLedgerDrained()
	})
}

// The contracts queued for a send sequence are flushed when it ends, before it
// waits to report: one that arrives during the wait is its replacement's.
func TestSendSequenceExitWaitingToReportLeavesItsReplacementsContracts(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newSequenceExitReleaseHarness(t)
		destinationId := NewId()
		contractKey := ContractKey{Destination: DestinationId(destinationId)}
		h.queueSendContract(contractKey)
		h.sendWithResult(destinationId, "unacknowledged")
		synctest.Wait()
		sequence := h.sendSequence(destinationId)
		h.fillCloseReportLedger()
		sequence.Cancel()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, true)

		replacementContractId := h.queueSendContract(contractKey)
		h.releaseAcknowledgements()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, false)
		h.requireReports(replacementContractId)
		if !h.client.ContractManager().hasQueuedContract(contractKey) {
			t.Fatal("the ended sequence closed the contract queued for its replacement")
		}
	})
}

// A receive sequence ends with a Pack held out of order while the ledger is
// full. It gives the held bytes back before it waits to report its contract.
func TestReceiveSequenceExitReleasesItsHoldBeforeItWaitsToReport(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newSequenceExitReleaseHarness(t)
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
		h.fillCloseReportLedger()

		sequence.Cancel()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, true)
		h.requireWaitingCloses(1)
		if used := h.receiveBudget.UsedByteCount(); used != 0 {
			t.Fatalf("the ended sequence holds %d bytes of the receive budget while it waits to report its contract", used)
		}

		h.releaseAcknowledgements()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, false)
		h.requireReports(contractId, closeSequencesReport{acked: uint64(byteCount), checkpoint: true})
		h.requireLedgerDrained()
	})
}

// A receive sequence canceled while it waits, mid-run, to report a contract it
// moved past ends that wait and gives its held bytes back.
func TestReceiveSequenceCanceledWhileItWaitsToReportReleasesItsHold(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newSequenceExitReleaseHarness(t)
		sender := h.newSender()
		previousContractId, previousFrame := h.newReceiveContract(sender.sourceId)
		previousByteCount := h.deliver(sender, previousFrame, closeSequencesMessageFrame("previous"))
		contractId, contractFrame := h.newReceiveContract(sender.sourceId)
		byteCount := h.deliver(sender, contractFrame, closeSequencesMessageFrame("current"))
		sender.sequenceNumber += 1
		h.deliver(sender, nil, closeSequencesMessageFrame("behind a gap"))
		synctest.Wait()
		sequence := h.receiveSequences(sender.sourceId)[0]
		h.fillCloseReportLedger()
		h.closeSequences([]Id{previousContractId}, nil)
		synctest.Wait()
		h.requireWaitingCloses(1)
		if h.receiveBudget.UsedByteCount() == 0 {
			t.Fatal("the fixture held no Pack")
		}
		h.deliver(sender, nil, closeSequencesMessageFrame("queued"))
		if sequence.packQueueByteCount.Load() == 0 {
			t.Fatal("the fixture left no Pack queued behind the waiting sequence")
		}

		sequence.Cancel()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, true)
		if queued := sequence.packQueueByteCount.Load(); queued != 0 {
			t.Errorf("the canceled sequence holds %d bytes of queued Packs while it waits to report a contract", queued)
		}
		if used := h.receiveBudget.UsedByteCount(); used != 0 {
			t.Fatalf("the canceled sequence holds %d bytes of the receive budget while it waits to report a contract", used)
		}
		h.releaseAcknowledgements()
		synctest.Wait()
		requireSequenceRunning(t, sequence.done, false)
		h.requireReports(previousContractId, closeSequencesReport{acked: uint64(previousByteCount)})
		h.requireReports(contractId, closeSequencesReport{acked: uint64(byteCount), checkpoint: true})
		h.requireLedgerDrained()
	})
}

// A take whose context ends while it waits to report an expired contract
// returns, and the report still goes out when there is room.
func TestTakeContractCanceledWhileItWaitsToReportReturns(t *testing.T) {
	MessagePoolReturn(MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		h := newSequenceExitReleaseHarness(t, func(settings *ClientSettings) {
			settings.ContractManagerSettings.ContractQueueExpireTimeout = time.Minute
			// the take expires the contract, not the manager's own pass
			settings.ContractManagerSettings.ContractQueueExpireInterval = 50 * time.Second
		})
		contractKey := ContractKey{Destination: DestinationId(NewId())}
		time.Sleep(45 * time.Second)
		contractId := h.queueSendContract(contractKey)
		h.fillCloseReportLedger()
		time.Sleep(time.Minute + time.Second)

		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		taken := make(chan *protocol.Contract, 1)
		go func() {
			taken <- h.client.ContractManager().TakeContract(ctx, contractKey, -1)
		}()
		synctest.Wait()
		h.requireWaitingCloses(1)
		cancel(errors.New("the taking sequence ended"))
		synctest.Wait()
		select {
		case contract := <-taken:
			if contract != nil {
				t.Fatal("a canceled take returned a contract")
			}
		default:
			t.Fatal("the canceled take still waits to report an expired contract")
		}
		h.releaseAcknowledgements()
		synctest.Wait()
		h.requireReports(contractId, closeSequencesReport{})
		h.requireLedgerDrained()
	})
}
