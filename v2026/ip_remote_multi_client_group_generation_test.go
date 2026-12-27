// Source-generation close controls use real public admission, source workers,
// wire decoding and peer acknowledgements. No test fabricates materialization.
package connect

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A SYN already in the channel can precede its producer's admission observer.
// Closing the earlier RST must wait for this exact source-owned transition.
func TestTcpGroupRecoveryResetSynPostEnqueueObserverGap(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		var claim *parsedPacketGroup
		syn := groupDispositionControlPacket(900, 800, 64, tcpFlagSyn)
		var offers atomic.Int64
		var releaseOnce sync.Once
		unpark := func() { releaseOnce.Do(func() { close(release) }) }
		budget := NewTransferMemoryBudget(kib(64))
		f := newGroupDispositionQueueFixture(t, budget, func(settings *ClientSettings) {
			settings.SendBufferSettings.afterGroupDispositionForTest = func(_ *SendSequence, disposition sendGroupDisposition, frames []*protocol.Frame) {
				for _, frame := range frames {
					packet, err := ipPacketToProviderBytes(frame)
					if err == nil && bytes.Equal(packet, syn) {
						claim, _ = disposition.target.(*parsedPacketGroup)
					}
				}
			}
			settings.SendBufferSettings.beforeGroupAdmissionForTest = func() {
				if offers.Add(1) == 2 {
					close(entered)
					<-release
				}
			}
		})
		t.Cleanup(unpark)
		f.update.updateSequence(groupRecoveryParsed(t, groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)))
		rst := groupDispositionControlPacket(101, 700, 64, tcpFlagRst|tcpFlagAck)
		if f.offer(rst) != 1 {
			t.Fatal("reset admission refused")
		}
		result := make(chan int, 1)
		go func() { result <- f.offer(syn) }()
		f.requireParked()
		select {
		case <-entered:
		default:
			t.Fatal("SYN producer did not pause after irreversible enqueue")
		}
		if f.update.sequenceSynOffers != 1 || f.update.sequenceClaims == nil || f.update.sequenceClaims.collapseNext != nil {
			t.Fatal("post-enqueue gap registered packet ownership instead of only a scalar offer")
		}
		f.unpark()
		f.acknowledgeAll(rst, syn)
		if f.update.IsDone() || f.update.synGenerationNumber != 900 || f.update.sourceRstSequence() != 800 ||
			f.update.sequenceSynOffers != 1 || f.terminal.Load() != 2 || budget.UsedByteCount() != 0 ||
			claim == nil || claim.collapseOwner == nil ||
			claim.collapseOwner.budget != nil || claim.collapseOwner.budgetBytes <= 0 ||
			claim.completionFlags.Load()&groupCompletionTerminal == 0 ||
			claim.completionFlags.Load()&groupCompletionReturned != 0 {
			t.Fatal("earlier reset canceled the queued SYN or released its held public-return lifetime")
		}
		if f.offer(syn) != 0 {
			t.Fatal("source-owned SYN did not gate its identical retransmission while its producer was paused")
		}
		unpark()
		if <-result != 1 {
			t.Fatal("queued SYN lost its successful public result")
		}
		if f.update.sequenceSynOffers != 0 || f.update.sequenceClaims != nil || budget.UsedByteCount() != 0 {
			t.Fatal("finished SYN offer retained its scalar, range charge or descriptor link")
		}
	})
}

// A failed offer cannot hold a reset open or install a new generation. The
// one-slot real channel makes the refusal independent of scheduling luck.
func TestTcpGroupRecoveryRefusedSynDoesNotHoldResetClose(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(kib(64))
		f := newGroupDispositionQueueFixture(t, budget, func(settings *ClientSettings) {
			settings.SendBufferSettings.SequenceBufferSize = 1
		})
		f.update.updateSequence(groupRecoveryParsed(t, groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)))
		rst := groupDispositionControlPacket(101, 700, 64, tcpFlagRst|tcpFlagAck)
		syn := groupDispositionControlPacket(900, 800, 64, tcpFlagSyn)
		if f.offer(rst) != 1 {
			t.Fatal("reset did not fill the actual one-slot queue")
		}
		f.requireParked()
		if f.offer(syn) != 0 {
			t.Fatal("new SYN bypassed the occupied source queue")
		}
		if f.update.sequenceSynOffers != 0 || f.update.synAdmissions != nil || f.update.synGenerationNumber != 100 ||
			f.update.sourceRstSequence() != 700 || f.update.sequenceClaims == nil || f.update.sequenceClaims.collapseNext != nil ||
			budget.UsedByteCount() != 0 {
			t.Fatal("refused new SYN changed generation, successful control or pending ownership")
		}
		f.unpark()
		f.acknowledgeAll(rst)
		if !f.update.IsDone() || f.update.sequenceClaims != nil || f.update.sequenceSynOffers != 0 || budget.UsedByteCount() != 0 {
			t.Fatal("refused SYN left the genuine source reset or its owners pending")
		}
	})
}

// Refusing a new cohort leaves it eligible for an actual later retry. Only
// successful source admission may replace the old identical-SYN gate.
func TestTcpGroupRecoveryRefusedSynRetriesAsNewCohort(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(kib(64))
		f := newGroupDispositionQueueFixture(t, budget, func(settings *ClientSettings) {
			settings.SendBufferSettings.SequenceBufferSize = 1
		})
		old := groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)
		f.update.updateSequence(groupRecoveryParsed(t, old))
		ack := groupDispositionControlPacket(101, 500, 64, tcpFlagAck)
		syn := groupDispositionControlPacket(900, 800, 64, tcpFlagSyn)
		if f.offer(old) != 0 || f.offer(ack) != 1 {
			t.Fatal("old SYN gate or source queue setup failed")
		}
		f.requireParked()
		if f.offer(syn) != 0 || f.update.sequenceSynOffers != 0 || f.update.synGenerationNumber != 100 ||
			!f.update.canUpdateSequenceForClient(groupRecoveryParsed(t, syn), f.selected) {
			t.Fatal("refused SYN acquired new-generation proof or lost retry eligibility")
		}
		f.unpark()
		f.acknowledgeAll(ack)
		if f.offer(syn) != 1 {
			t.Fatal("same public provider refused the eligible new-SYN retry")
		}
		f.acknowledgeAll(syn)
		if f.update.synGenerationNumber != 900 || f.offer(syn) != 0 {
			t.Fatal("successful retry did not replace the old cohort's identical-SYN gate")
		}
		next := groupDispositionControlPacket(1000, 900, 64, tcpFlagSyn)
		if f.offer(next) != 1 {
			t.Fatal("different SYN inherited the previous cohort's gate")
		}
		f.acknowledgeAll(next)
		if f.update.synGenerationNumber != 1000 || f.offer(next) != 0 || f.update.sequenceSynOffers != 0 ||
			f.update.synAdmissions != nil || budget.UsedByteCount() != 0 {
			t.Fatal("new cohort failed to settle its own ownership and duplicate gate")
		}
	})
}

// A same-ISN control admitted amid an unresolved reset may fail open at the
// public gate, but it is still not a generation reset when source order arrives.
func TestTcpGroupRecoveryResetSameSynCannotReopen(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newGroupDispositionQueueFixture(t, nil, nil)
		old := groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)
		f.update.updateSequence(groupRecoveryParsed(t, old))
		if f.offer(old) != 0 {
			t.Fatal("established identical SYN was not gated")
		}
		rst := groupDispositionControlPacket(101, 700, 64, tcpFlagRst|tcpFlagAck)
		data := groupRecoveryPacket(101, 800, 64, tcpFlagAck, []byte{1})
		same := groupDispositionControlPacket(100, 800, 64, tcpFlagSyn)
		if f.offer(rst) != 1 || f.offer(data, same) != 2 {
			t.Fatal("reset and progressing same-SYN group did not both reach the source queue")
		}
		f.requireParked()
		f.unpark()
		f.acknowledgeAll(rst, data, same)
		if !f.update.IsDone() || f.update.synGenerationNumber != 100 || f.update.sequenceSynOffers != 0 ||
			f.update.sequenceClaims != nil || f.update.sourceRstSequence() != 800 {
			t.Fatal("same SYN reopened a reset cohort or retained its close barrier")
		}
	})
}

// Cancel the source at the second actual receive, before the reset's physical
// write, or while the received SYN waits for its turn and the physical reset has
// a real applied peer ACK. The optional producer pause covers
// callback-before-return.
func testTcpGroupRecoveryResetSynCancellation(t *testing.T, producerPaused, synWaits bool) {
	t.Helper()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		first, releaseFirst := make(chan struct{}), make(chan struct{})
		producerEntered, releaseProducer := make(chan struct{}), make(chan struct{})
		terminal := make(chan struct{}, 2)
		var firstOnce, producerOnce, firstWriteOnce sync.Once
		unparkFirst := func() { firstOnce.Do(func() { close(releaseFirst) }) }
		unparkProducer := func() { producerOnce.Do(func() { close(releaseProducer) }) }
		var offers, receives, appliedAcks atomic.Int64
		var canceled atomic.Pointer[SendSequence]
		budget := NewTransferMemoryBudget(kib(64))
		f := newGroupDispositionQueueFixture(t, budget, func(settings *ClientSettings) {
			observer := settings.SendBufferSettings.SendPackLifecycleObserver
			settings.SendBufferSettings.SendPackLifecycleObserver = func(event SendPackLifecycleObservation) {
				observer(event)
				if event.Phase == SendPackLifecyclePhaseTerminal && event.Err != nil {
					select {
					case terminal <- struct{}{}:
					default:
					}
				}
			}
			settings.SendBufferSettings.beforeGroupAdmissionForTest = func() {
				if offers.Add(1) == 2 && producerPaused {
					close(producerEntered)
					<-releaseProducer
				}
			}
			// Client-wide: another sequence's first item, such as the key
			// publication released at teardown, must not close it again.
			settings.SendBufferSettings.afterInitialWriteQueuedForTest = func(_ sendSequenceId, sequence uint64) {
				if sequence == 0 {
					firstWriteOnce.Do(func() {
						close(first)
						<-releaseFirst
					})
				}
			}
			settings.SendBufferSettings.afterAckSendItemForTest = func(_ sendSequenceId, sequence uint64) {
				if sequence == 0 {
					appliedAcks.Add(1)
				}
			}
			settings.SendBufferSettings.beforeGroupDequeueForTest = func(source *SendSequence) {
				if receives.Add(1) == 2 {
					if appliedAcks.Load() != 0 {
						t.Error("second receive did not precede the first physical reset's ACK")
					}
					canceled.Store(source)
					if !synWaits {
						source.Cancel()
					}
				}
			}
			settings.SendBufferSettings.afterApplyAckSnapshotForTest = func(sendSequenceId) {
				if source := canceled.Load(); synWaits && source != nil && appliedAcks.Load() == 1 {
					source.Cancel()
				}
			}
		})
		t.Cleanup(unparkFirst)
		t.Cleanup(unparkProducer)
		f.update.updateSequence(groupRecoveryParsed(t, groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)))
		rst := groupDispositionControlPacket(101, 700, 64, tcpFlagRst|tcpFlagAck)
		syn := groupDispositionControlPacket(900, 800, 64, tcpFlagSyn)
		if f.offer(rst) != 1 {
			t.Fatal("reset admission refused")
		}
		result := make(chan int, 1)
		go func() { result <- f.offer(syn) }()
		f.requireParked()
		if producerPaused {
			select {
			case <-producerEntered:
			default:
				t.Fatal("producer did not reach the actual post-enqueue gap")
			}
		} else if <-result != 1 {
			t.Fatal("second successful public admission refused")
		}
		f.unpark()
		canceledCount := 2
		if synWaits {
			canceledCount = 1
			synctest.Wait()
			select {
			case <-first:
			default:
				t.Fatal("source did not reach the reset's first physical write")
			}
			if !producerPaused && f.update.sourceRstSequence() != 800 {
				t.Fatal("older reset replay overwrote the later successful admission before serialization")
			}
			f.acknowledgeAll(rst)
			unparkFirst()
		}
		// These actual terminals follow the typed target callback. Do not wait
		// for source Close while the deliberately paused producer holds Pack.
		for range canceledCount {
			<-terminal
		}
		// Only a SYN that a live source received opens its generation.
		wantGeneration := uint32(100)
		if synWaits {
			wantGeneration = 900
		}
		if f.update.sourceRstSequence() != 800 || f.update.synGenerationNumber != wantGeneration ||
			f.update.sequenceClaims != nil || f.terminal.Load() != 2 || len(f.route) != 0 {
			t.Fatalf("canceled receive reset the cohort, lost accepted ACK, or forwarded the raw SYN: ack %d, generation %d, claims %v, %d terminal, %d written",
				f.update.sourceRstSequence(), f.update.synGenerationNumber, f.update.sequenceClaims != nil, f.terminal.Load(), len(f.route))
		}
		if producerPaused {
			if f.update.IsDone() || f.update.sequenceSynOffers != 1 {
				t.Fatal("source teardown passed the unfinished public SYN offer")
			}
			unparkProducer()
			if <-result != 1 {
				t.Fatal("canceled retained source rewrote the already-successful channel handoff")
			}
		}
		synctest.Wait()
		if !synWaits {
			select {
			case <-first:
				t.Fatal("canceled source wrote the reset")
			default:
			}
		}
		// The earlier reset closes its own cohort, not the one that a received
		// SYN opened. The application's next try of that SYN is taken.
		if f.update.IsDone() == synWaits || f.update.sourceRstSequence() != 800 || f.update.sequenceSynOffers != 0 ||
			f.update.synAdmissions != nil || budget.HeldByteCount() != 0 {
			t.Fatalf("completed cancellation retained its close barrier or lost the latest accepted ACK: done %v, ack %d, %d offers, admissions %v, %d bytes",
				f.update.IsDone(), f.update.sourceRstSequence(), f.update.sequenceSynOffers, f.update.synAdmissions != nil, budget.HeldByteCount())
		}
		if admission := canceled.Load().packAdmission; admission.count != 0 || admission.beyondCount != 0 {
			t.Fatalf("canceled groups kept %d places and %d beyond them", admission.count, admission.beyondCount)
		}
		if synWaits && !f.update.canUpdateSequence(groupRecoveryParsed(t, syn)) {
			t.Fatal("the SYN that was never written gates its own retransmission")
		}
	})
}

// Successful public return precedes cancellation, but not SYN serialization.
func TestTcpGroupRecoveryResetSynCancellationKeepsAcceptedAck(t *testing.T) {
	testTcpGroupRecoveryResetSynCancellation(t, false, false)
}

// The source reconciles admission even when cancellation beats its producer.
func TestTcpGroupRecoveryResetSynCanceledObserverGap(t *testing.T) {
	testTcpGroupRecoveryResetSynCancellation(t, true, false)
}

// A SYN that waits for its turn behind the reset is released and reported too.
func TestTcpGroupRecoveryResetWaitingSynCancellationKeepsAcceptedAck(t *testing.T) {
	testTcpGroupRecoveryResetSynCancellation(t, false, true)
}

func TestTcpGroupRecoveryResetWaitingSynCanceledObserverGap(t *testing.T) {
	testTcpGroupRecoveryResetSynCancellation(t, true, true)
}

// An older canceled receive can also beat its paused producer while a later
// accepted ACK is already known. Disposal must not replace that later state.
func TestTcpGroupRecoveryCanceledOlderObserverKeepsFollowingAck(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		terminal := make(chan struct{}, 1)
		var releaseOnce sync.Once
		unpark := func() { releaseOnce.Do(func() { close(release) }) }
		var offers atomic.Int64
		budget := NewTransferMemoryBudget(kib(64))
		f := newGroupDispositionQueueFixture(t, budget, func(settings *ClientSettings) {
			observer := settings.SendBufferSettings.SendPackLifecycleObserver
			settings.SendBufferSettings.SendPackLifecycleObserver = func(event SendPackLifecycleObservation) {
				observer(event)
				if event.Phase == SendPackLifecyclePhaseTerminal && event.Err != nil {
					select {
					case terminal <- struct{}{}:
					default:
					}
				}
			}
			settings.SendBufferSettings.beforeGroupAdmissionForTest = func() {
				if offers.Add(1) == 1 {
					close(entered)
					<-release
				}
			}
			settings.SendBufferSettings.beforeGroupDequeueForTest = func(source *SendSequence) { source.Cancel() }
		})
		t.Cleanup(unpark)
		f.update.updateSequence(groupRecoveryParsed(t, groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)))
		rst := groupDispositionControlPacket(101, 700, 64, tcpFlagRst|tcpFlagAck)
		ack := groupDispositionControlPacket(101, 800, 64, tcpFlagAck)
		result := make(chan int, 1)
		go func() { result <- f.offer(rst) }()
		f.requireParked()
		select {
		case <-entered:
		default:
			t.Fatal("older producer did not pause after irreversible enqueue")
		}
		if f.offer(ack) != 1 || f.update.sourceRstSequence() != 800 {
			t.Fatal("following ACK was not successfully accepted before cancellation")
		}
		f.unpark()
		<-terminal
		if f.update.sourceRstSequence() != 800 || f.update.synGenerationNumber != 100 ||
			f.update.sequenceControlOrder != 0 || f.update.IsDone() || len(f.route) != 0 {
			t.Fatal("canceled older receive replayed its reset or overwrote the following accepted ACK")
		}
		unpark()
		if <-result != 1 {
			t.Fatal("canceled source changed the earlier successful channel handoff")
		}
		synctest.Wait()
		if f.update.sourceRstSequence() != 800 || f.update.sequenceClaims != nil ||
			f.update.sequenceSynOffers != 0 || f.terminal.Load() != 2 || budget.UsedByteCount() != 0 {
			t.Fatal("canceled source failed to release both claims while preserving accepted state")
		}
	})
}

// Established drain policies receive both groups before disposing either.
// A cold destination first receives ordinarily, then opens its isolating writer.
// Its canceled preparation disposes that group before the next cleanup drain.
func testTcpGroupRecoveryCanceledDrain(t *testing.T, flowIsolation, coldStart bool) {
	t.Helper()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		var receives, retains atomic.Int64
		var observeColdBoundary atomic.Bool
		var terminalErrs []error
		var first, second *parsedPacketGroup
		var source *SendSequence
		budget := NewTransferMemoryBudget(kib(64))
		f := newGroupDispositionQueueFixture(t, budget, func(settings *ClientSettings) {
			settings.SendBufferSettings.beforeGroupDequeueForTest = func(source *SendSequence) {
				switch receives.Add(1) {
				case 1:
					if source.ctx.Err() != nil || source.flowIsolation.Load() != (flowIsolation && !coldStart) {
						t.Error("first receive did not use the required live source and initial carrier policy")
					}
					// Cancellation is reentrant at the actual receive, before the
					// typed target can replay any source-generation controls.
					source.Cancel()
				case 2:
					flags := first.completionFlags.Load()
					// A cold source reads its queue before its first preparation
					// opens the writer that knows the carrier.
					if source.ctx.Err() == nil || source.flowIsolation.Load() != (flowIsolation && !coldStart) ||
						flags&groupCompletionReceived == 0 || flags&(groupCompletionDequeued|groupCompletionSourceControls) != 0 {
						t.Error("second receive lost cancellation or replayed earlier source controls")
					}
					if flags&(groupCompletionDisposed|groupCompletionTerminal) != 0 || flags&groupCompletionLinked == 0 {
						t.Error("drain did not retain the earlier cleanup-received group without control replay")
					}
					if coldStart && (retains.Load() != 0 || len(terminalErrs) != 0 ||
						second.completionFlags.Load()&groupCompletionReceived != 0) {
						t.Error("cold cleanup prepared or reported a group before both were received")
					}
				default:
					t.Error("unexpected extra source receive")
				}
			}
			if coldStart {
				observeColdBoundary.Store(true)
				observer := settings.SendBufferSettings.SendPackLifecycleObserver
				settings.SendBufferSettings.SendPackLifecycleObserver = func(event SendPackLifecycleObservation) {
					observer(event)
					if observeColdBoundary.Load() && event.Phase == SendPackLifecyclePhaseTerminal {
						terminalErrs = append(terminalErrs, event.Err)
					}
				}
				settings.SendBufferSettings.beforeGroupRetainForTest = func() {
					if !observeColdBoundary.Load() {
						return
					}
					attempt := retains.Add(1)
					if attempt != 1 && attempt != 2 {
						t.Error("cold cleanup prepared more than its two admitted groups")
						return
					}
					group := first
					if attempt == 2 {
						group = second
					}
					if receives.Load() != 2 || source.ctx.Err() != context.Canceled || !source.flowIsolation.Load() ||
						source.contractMultiRouteWriter == nil || source.currentPreparedHandoff != nil ||
						group.completionFlags.Load()&groupCompletionReceived == 0 ||
						group.completionFlags.Load()&(groupCompletionDisposed|groupCompletionDequeued|groupCompletionSourceControls) != 0 ||
						len(terminalErrs) != int(attempt)-1 {
						t.Error("cold cleanup did not reach its exact canceled preparation boundary")
					}
					if attempt == 1 && second.completionFlags.Load()&(groupCompletionDisposed|groupCompletionTerminal) != 0 {
						t.Error("cold cleanup gave up the queued tail before its predecessor")
					}
				}
			}
		})
		if flowIsolation {
			f.client.RouteManager().UpdateTransportWithProperties(f.transport, []Route{f.route}, TransferCarrierProperties{
				Unreliable: true, UnreliableFlowIsolation: true,
			})
		}
		first = groupRecoveryCallerGroup(t, f, groupDispositionControlPacket(100, 700, 64, tcpFlagRst|tcpFlagAck))
		second = groupRecoveryCallerGroup(t, f, groupDispositionControlPacket(100, 800, 64, tcpFlagAck))
		for _, group := range []*parsedPacketGroup{first, second} {
			if !f.selected.SendGroupWithAck(group, 0, true) {
				MessagePoolReturn(group.packets[0].packet)
				t.Fatal("control did not reach the actual source queue")
			}
		}
		f.requireParked()
		source = first.collapseSource
		if source == nil || source != second.collapseSource || f.update.sourceRstSequence() != 800 {
			t.Fatal("source and latest accepted ACK setup failed")
		}
		if source.contractMultiRouteWriter != nil || source.transferFlightPolicy().flowIsolation || receives.Load() != 0 {
			t.Fatal("source was not cold and unreceived at the owned pre-Run barrier")
		}
		if flowIsolation && !coldStart {
			// Both public offers returned and Run is parked: its writer state
			// has one fixture owner until unpark. Normal Run cleanup closes it.
			if source.openContractMultiRouteWriter() == nil || !source.transferFlightPolicy().flowIsolation {
				t.Fatal("real destination selector did not establish the flow-isolating drain policy")
			}
		}
		if !flowIsolation {
			source.preparedHandoffWake <- struct{}{}
		}
		f.unpark()
		synctest.Wait()
		select {
		case <-source.done:
		default:
			t.Fatal("canceled source worker did not join")
		}
		wantReceives := int64(2)
		if coldStart {
			if retains.Load() != 2 {
				t.Fatalf("cold cancellation reached materialization %d times, want 2", retains.Load())
			}
			if len(terminalErrs) != 2 || !errors.Is(terminalErrs[0], context.Canceled) || !errors.Is(terminalErrs[1], context.Canceled) {
				t.Fatalf("cold preparations did not report exactly two cancellation failures: %v", terminalErrs)
			}
			if stats := budget.Stats(); stats.UsedByteCount != 0 || stats.ReservedByteCount != stats.ReleasedByteCount {
				t.Fatalf("cold canceled source did not reconcile its exact memory budget: %+v", stats)
			}
		}
		if receives.Load() != wantReceives || source.flowIsolation.Load() != flowIsolation {
			t.Fatalf("actual carrier branch received %d groups with isolation=%v, want %d with isolation=%v",
				receives.Load(), source.flowIsolation.Load(), wantReceives, flowIsolation)
		}
		if f.update.sourceRstSequence() != 800 || f.update.IsDone() || f.update.sequenceControlOrder != 0 ||
			f.update.sequenceClaims != nil || f.terminal.Load() != 2 || budget.UsedByteCount() != 0 || len(f.route) != 0 {
			t.Fatal("cleanup-received predecessor overwrote the later ACK or replayed canceled controls")
		}
		for index, group := range []*parsedPacketGroup{first, second} {
			flags := group.completionFlags.Load()
			if flags&groupCompletionReceived == 0 ||
				flags&(groupCompletionDequeued|groupCompletionSourceControls) != 0 || group.collapseSource != nil {
				t.Fatalf("canceled group %d lost exact cleanup custody or acquired source controls: flags=%x", index, flags)
			}
			if coldStart && (flags&groupCompletionDisposed == 0 || flags&groupCompletionTerminal == 0 ||
				flags&groupCompletionLinked != 0 || group.affinitySourceState&affinitySourceMaterialized != 0 ||
				group.affinitySourceState&affinitySourceFailed == 0) {
				t.Fatalf("cold canceled group %d lost raw disposal or acquired materialization: flags=%x", index, flags)
			}
		}
		if source.contractMultiRouteWriter != nil {
			t.Fatal("canceled source retained its destination selector")
		}
		if coldStart {
			if f.client.initialSendWriteCount.Load() != 0 {
				t.Fatal("canceled cleanup constructed a physical write")
			}
			// The materialization observation belongs only to the joined source.
			// Its healthy sibling uses the normal production retention path.
			observeColdBoundary.Store(false)
			affinitySourceCancellationHealthySibling(t, f)
		}
	})
}

// Ordinary carriers drain raw ownership on the prepared-cancellation wake.
func TestTcpGroupRecoveryCanceledOrdinaryDrainKeepsLatestAck(t *testing.T) {
	testTcpGroupRecoveryCanceledDrain(t, false, false)
}

// An established H3 selector drains the same fixed ingress owner set.
func TestTcpGroupRecoveryCanceledFlowIsolatingDrainKeepsLatestAck(t *testing.T) {
	testTcpGroupRecoveryCanceledDrain(t, true, false)
}

// A cold selector's canceled preparation still permits its next cleanup drain.
// Both rejected groups preserve the latest accepted ACK and live siblings.
func TestTcpGroupRecoveryCanceledColdFlowIsolatingStartupKeepsLatestAck(t *testing.T) {
	testTcpGroupRecoveryCanceledDrain(t, true, true)
}

// A single packet is an ordinary reliable Pack on the same source as the
// groups. Its prepared reservation refused by cancellation disposes only that
// Pack: the worker finishes its iteration as after a canceled group, and the
// next flow-isolating drain cleanup-receives the group queued behind it.
func TestTcpGroupRecoveryCanceledReliablePackStillDrainsQueuedGroup(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		var prepares, receives atomic.Int64
		prepared, queued := make(chan struct{}), make(chan struct{})
		budget := NewTransferMemoryBudget(kib(64))
		f := newGroupDispositionQueueFixture(t, budget, func(settings *ClientSettings) {
			settings.SendBufferSettings.beforeGroupRetainForTest = func() {
				if prepares.Add(1) == 1 {
					close(prepared)
					<-queued
				}
			}
			settings.SendBufferSettings.beforeGroupDequeueForTest = func(source *SendSequence) {
				if receives.Add(1) != 1 || source.ctx.Err() == nil {
					t.Error("the queued group was not received once, after the cancellation")
				}
			}
		})
		f.client.RouteManager().UpdateTransportWithProperties(f.transport, []Route{f.route}, TransferCarrierProperties{
			Unreliable: true, UnreliableFlowIsolation: true,
		})
		frame, err := ToFrame(&protocol.SimpleMessage{Content: "reliable"}, DefaultProtocolVersion)
		if err != nil {
			t.Fatal(err)
		}
		packResults := make(chan error, 1)
		if !f.client.SendWithTimeout(frame, f.peer, func(err error) { packResults <- err }, 0) {
			MessagePoolReturn(frame.MessageBytes)
			t.Fatal("the reliable Pack did not reach the source queue")
		}
		f.requireParked()
		var source *SendSequence
		func() {
			f.client.sendBuffer.mutex.Lock()
			defer f.client.sendBuffer.mutex.Unlock()
			for id, sequence := range f.client.sendBuffer.sendSequences {
				if id.Destination == f.peer {
					source = sequence
				}
			}
		}()
		// Run is parked: its writer state has one fixture owner until unpark.
		// Normal Run cleanup closes it.
		if source == nil || source.openContractMultiRouteWriter() == nil || !source.transferFlightPolicy().flowIsolation {
			t.Fatal("the source has no flow-isolating destination selector")
		}
		f.unpark()
		synctest.Wait()
		select {
		case <-prepared:
		default:
			t.Fatal("the reliable Pack never reached its prepared reservation")
		}
		group := groupRecoveryCallerGroup(t, f, groupDispositionControlPacket(100, 800, 64, tcpFlagAck))
		if !f.selected.SendGroupWithAck(group, 0, true) {
			MessagePoolReturn(group.packets[0].packet)
			t.Fatal("the group did not reach the source queue behind the Pack")
		}
		source.Cancel()
		close(queued)
		synctest.Wait()
		select {
		case err := <-packResults:
			if err == nil {
				t.Fatal("the canceled reliable Pack reported success")
			}
		default:
			t.Fatal("the canceled reliable Pack has no result")
		}
		if receives.Load() != 1 {
			t.Fatal("the canceled worker returned before its next drain received the queued group")
		}
		if flags := group.completionFlags.Load(); flags&groupCompletionReceived == 0 ||
			flags&(groupCompletionDequeued|groupCompletionSourceControls) != 0 || group.collapseSource != nil {
			t.Fatal("cleanup receive acquired a live control ordinal or retained its source worker")
		}
		select {
		case <-source.done:
		default:
			t.Fatal("canceled source worker did not join")
		}
		if source.contractMultiRouteWriter != nil || budget.UsedByteCount() != 0 || len(f.route) != 0 {
			t.Fatal("canceled source retained its selector, a reservation or a physical Pack")
		}
	})
}

// Two real race candidates may replay the same source cohorts at different
// times. The newest open cohort cannot be canceled by an older candidate RST.
func testTcpGroupRecoverySeparateRaceReset(t *testing.T, sameSyn, refuseOtherSyn bool) {
	t.Helper()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		// A data/SYN burst is two public source groups. Fund all four
		// candidate receipts; local retention refusal has its own 64-KiB root.
		firstBudget, secondBudget := NewTransferMemoryBudget(kib(128)), NewTransferMemoryBudget(kib(128))
		f := newGroupDispositionQueueFixture(t, firstBudget, nil)
		other := newGroupDispositionQueueFixture(t, secondBudget, func(settings *ClientSettings) {
			if refuseOtherSyn {
				settings.SendBufferSettings.SequenceBufferSize = 2
			}
		})
		f.update.updateSequence(groupRecoveryParsed(t, groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)))
		f.update.client.Store(nil)
		f.parent.settings.MultiRaceSetOnResponseTimeout = time.Hour
		f.parent.groupRaceCandidatesForTest = func(*parsedPacketGroup) []*multiClientChannel {
			return []*multiClientChannel{f.selected, other.selected}
		}
		syn := groupDispositionControlPacket(900, 500, 64, tcpFlagSyn)
		rst := groupDispositionControlPacket(901, 700, 64, tcpFlagRst|tcpFlagAck)
		next := groupDispositionControlPacket(1000, 800, 64, tcpFlagSyn)
		if f.offer(syn) != 1 || f.offer(rst) != 1 {
			t.Fatal("candidate SYN/reset did not reach both pre-Run sources")
		}
		firstTemplates := [][]byte{syn, rst}
		otherTemplates := [][]byte{syn, rst}
		if sameSyn {
			data := groupRecoveryPacket(901, 800, 64, tcpFlagAck, []byte{1})
			if f.offer(data, syn) != 2 {
				t.Fatal("progressing candidate same-SYN group refused")
			}
			firstTemplates = append(firstTemplates, data, syn)
			otherTemplates = append(otherTemplates, data, syn)
		} else {
			if f.offer(next) != 1 {
				t.Fatal("separate candidate new-SYN admission refused")
			}
			firstTemplates = append(firstTemplates, next)
			if !refuseOtherSyn {
				otherTemplates = append(otherTemplates, next)
			}
		}
		f.requireParked()
		other.requireParked()
		f.unpark()
		f.acknowledgeAll(firstTemplates...)
		if f.update.IsDone() {
			t.Fatal("first source retired the unresolved candidate controls")
		}
		other.unpark()
		other.acknowledgeAll(otherTemplates...)
		if sameSyn {
			if !f.update.IsDone() || f.update.race != nil || f.update.synGenerationNumber != 100 {
				t.Fatal("identical candidate SYN reopened the reset cohort")
			}
		} else {
			if f.update.IsDone() || f.update.race == nil {
				t.Fatal("older candidate reset orphaned the separately accepted newer cohort")
			}
			f.update.stateLock.Lock()
			f.update.commitRaceClientWithLock(f.selected)
			f.update.stateLock.Unlock()
			f.update.releaseCollapseClaims()
			if f.update.IsDone() || f.update.synGenerationNumber != 1000 || f.offer(next) != 0 {
				t.Fatal("winning candidate failed to retain its source-ordered new cohort")
			}
		}
		if f.update.sequenceSynOffers != 0 || f.update.sequenceClaims != nil ||
			firstBudget.UsedByteCount() != 0 || secondBudget.UsedByteCount() != 0 {
			t.Fatal("candidate close/promotion retained source metadata or charged ownership")
		}
	})
}

// Separate new-SYN groups supersede the prior RST on each real race source.
func TestTcpGroupRecoverySeparateRaceResetThenNewSynKeepsCohort(t *testing.T) {
	testTcpGroupRecoverySeparateRaceReset(t, false, false)
}

// Identical SYNs in progressing groups do not count as fresh source cohorts.
func TestTcpGroupRecoverySeparateRaceResetSameSynCloses(t *testing.T) {
	testTcpGroupRecoverySeparateRaceReset(t, true, false)
}

// One candidate's failed new-SYN admission cannot let its late old RST erase
// the different candidate that actually accepted and retained the new cohort.
func TestTcpGroupRecoveryLateCandidateResetCannotCloseNewSynWinner(t *testing.T) {
	testTcpGroupRecoverySeparateRaceReset(t, false, true)
}

// A candidate's final SYN is successfully dequeued but loses its first joint
// reservation. Its earlier retained RST cannot become the winner's final cohort.
func TestTcpGroupRecoveryUnwrittenNewSynPromotionKeepsSemanticTail(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		// the limit of the sequences' owner, which its next message doesn't pass either
		budget := NewTransferMemoryBudgetWithParent(kib(64), NewTransferMemoryBudget(kib(64)))
		var reservations atomic.Int64
		admitted := make(chan *parsedPacketGroup, 2)
		f := newGroupDispositionQueueFixture(t, budget, func(settings *ClientSettings) {
			settings.SendBufferSettings.beforeGroupRetainForTest = func() {
				if reservations.Add(1) == 2 {
					budget.SetTotalByteCount(0)
				}
			}
			settings.SendBufferSettings.afterGroupAdmissionForTest = func(target sendGroupAdmissionTarget) {
				select {
				case admitted <- target.(*parsedPacketGroup):
				default:
				}
			}
		})
		other := newGroupDispositionQueueFixture(t, NewTransferMemoryBudget(kib(64)), nil)
		f.update.updateSequence(groupRecoveryParsed(t, groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)))
		f.update.egressFinSeen, f.update.ingressFinSeen = true, true
		f.update.egressFinSequence, f.update.ingressFinSequence = 102, 600
		f.update.client.Store(nil)
		f.parent.settings.MultiRaceSetOnResponseTimeout = time.Hour
		f.parent.groupRaceCandidatesForTest = func(*parsedPacketGroup) []*multiClientChannel {
			return []*multiClientChannel{f.selected, other.selected}
		}
		rst := groupDispositionControlPacket(101, 700, 64, tcpFlagRst|tcpFlagAck)
		// Payload-bearing SYNs retain the same cohort semantics and require DATA bytes.
		syn := groupRecoveryPacket(1000, 800, 96, tcpFlagSyn, []byte{1})
		if f.offer(rst) != 1 || f.offer(syn) != 1 {
			t.Fatal("separate candidate reset/new-SYN admissions refused")
		}
		f.requireParked()
		other.requireParked()
		first, second := <-admitted, <-admitted
		source := first.collapseSource
		f.unpark()
		f.acknowledgeAll(rst)
		if reservations.Load() != 2 || f.terminal.Load() != 2 || second.collapseOwner != nil ||
			second.completionFlags.Load()&groupCompletionLinked != 0 || second.collapseSource != nil ||
			f.update.IsDone() || f.update.race == nil {
			t.Fatal("unwritten new-SYN admission lost its scalar semantics or retained an unfunded descriptor")
		}
		state := f.update.race.clientStates[f.selected]
		if state.collapseControl.synNumber != 1000 || state.collapseControl.closed || state.collapseControl.synOrder == 0 {
			t.Fatal("existing race owner did not retain the successfully dequeued new cohort")
		}
		f.update.stateLock.Lock()
		f.update.commitRaceClientWithLock(f.selected)
		f.update.stateLock.Unlock()
		f.update.releaseCollapseClaims()
		if f.update.IsDone() || f.update.synGenerationNumber != 1000 || f.update.sourceRstSequence() != 800 ||
			f.update.sequenceAdmissionWindow != 96 || f.update.egressFinSeen || f.update.ingressFinSeen ||
			f.update.sequenceCovered || f.update.sequenceSynSeen || f.update.sequenceClaims != nil ||
			budget.UsedByteCount() != 0 || state.collapseControl != (tcpCandidateControlState{}) ||
			!f.update.canUpdateSequenceForClient(groupRecoveryParsed(t, syn), f.selected) {
			t.Fatal("promotion replayed the old reset, fabricated SYN proof, or retained scalar race history")
		}
		budget.SetTotalByteCount(kib(64))
		synctest.Wait()
		if source.resendCapacityUnavailable.Load() || f.offer(syn) != 1 {
			t.Fatal("same public winner did not admit the unwritten SYN after capacity publication")
		}
		f.acknowledgeAll(syn)
		if f.offer(syn) != 0 || budget.UsedByteCount() != 0 || f.update.sequenceSynOffers != 0 {
			t.Fatal("actual retained retry did not install its own identical-SYN gate and release ownership")
		}
	})
}

// Unwritten controls keep their exact source/member order until promotion.
// A client SYN starts a separate public group; SYN/ACK stays in its raw group.
func testTcpGroupRecoveryUnwrittenMixedControls(t *testing.T, resetLast bool, synFlags byte) {
	t.Helper()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(1)
		f := newGroupDispositionQueueFixture(t, budget, nil)
		other := newGroupDispositionQueueFixture(t, nil, nil)
		f.update.updateSequence(groupRecoveryParsed(t, groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)))
		f.update.client.Store(nil)
		f.parent.settings.MultiRaceSetOnResponseTimeout = time.Hour
		f.parent.groupRaceCandidatesForTest = func(*parsedPacketGroup) []*multiClientChannel {
			return []*multiClientChannel{f.selected, other.selected}
		}
		// These payload-bearing controls exercise joint DATA retention refusal.
		// Pure controls have separate cancellation and full-DATA-budget tests.
		syn := groupRecoveryPacket(900, 800, 96, synFlags, []byte{1})
		rst := groupRecoveryPacket(901, 900, 128, tcpFlagRst|tcpFlagAck, []byte{2})
		packets := [][]byte{rst, syn}
		wantAck, wantWindow := uint32(800), uint16(96)
		if resetLast {
			packets = [][]byte{syn, rst}
			wantAck, wantWindow = 900, 128
		}
		if count, accepted := f.offerWithResults(packets...); count != 2 || !accepted[0] || !accepted[1] {
			t.Fatal("mixed control group did not reach public admission")
		}
		f.requireParked()
		other.requireParked()
		f.unpark()
		synctest.Wait()
		groups := int64(1)
		if !resetLast && synFlags&tcpFlagAck == 0 {
			groups = 2
		}
		if len(f.route) != 0 || f.started.Load() != groups || f.terminal.Load() != groups ||
			budget.UsedByteCount() != 0 || f.update.race == nil {
			t.Fatal("unfunded mixed group retained physical ownership or lost its race")
		}
		state := f.update.race.clientStates[f.selected]
		if (state.collapseControl.synOrder == state.collapseControl.rstOrder) != (groups == 1) ||
			groups == 2 && state.collapseControl.synOrder <= state.collapseControl.rstOrder ||
			state.collapseControl.closed != resetLast {
			t.Fatal("unwritten semantic state discarded exact source/member order")
		}
		f.update.stateLock.Lock()
		f.update.commitRaceClientWithLock(f.selected)
		f.update.stateLock.Unlock()
		f.update.releaseCollapseClaims()
		if f.update.IsDone() != resetLast || f.update.synGenerationNumber != 900 ||
			f.update.sourceRstSequence() != wantAck || f.update.sequenceAdmissionWindow != wantWindow ||
			f.update.sequenceCovered || f.update.sequenceSynSeen || f.update.sequenceClaims != nil ||
			state.collapseControl != (tcpCandidateControlState{}) || budget.UsedByteCount() != 0 {
			t.Fatal("unwritten mixed-control promotion guessed ordinal ties or fabricated retained proof")
		}
	})
}

// A final reset remains terminal even after a new SYN in the same raw group.
func TestTcpGroupRecoveryUnwrittenSynThenResetPromotesClosed(t *testing.T) {
	testTcpGroupRecoveryUnwrittenMixedControls(t, true, tcpFlagSyn)
}

// A final genuine new SYN supersedes the earlier reset in source order.
func TestTcpGroupRecoveryUnwrittenResetThenSynPromotesOpen(t *testing.T) {
	testTcpGroupRecoveryUnwrittenMixedControls(t, false, tcpFlagSyn)
}

// Equal group ordinals still preserve a final SYN/ACK's member-order reopen.
func TestTcpGroupRecoveryUnwrittenResetThenSynAckPromotesOpen(t *testing.T) {
	testTcpGroupRecoveryUnwrittenMixedControls(t, false, tcpFlagSyn|tcpFlagAck)
}

// A candidate which refused the RST can win while its later same-SYN group
// is still raw. Winner replay must preserve the other candidate's matching reset.
func TestTcpGroupRecoverySameCohortResetSurvivesWinnerPromotion(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		var receives atomic.Int64
		var releaseOnce sync.Once
		unpark := func() { releaseOnce.Do(func() { close(release) }) }
		firstBudget, secondBudget := NewTransferMemoryBudget(kib(128)), NewTransferMemoryBudget(kib(128))
		f := newGroupDispositionQueueFixture(t, firstBudget, nil)
		other := newGroupDispositionQueueFixture(t, secondBudget, func(settings *ClientSettings) {
			settings.SendBufferSettings.SequenceBufferSize = 1
			settings.SendBufferSettings.beforeGroupDequeueForTest = func(*SendSequence) {
				if receives.Add(1) == 3 {
					close(entered)
					<-release
				}
			}
			settings.SendBufferSettings.afterGroupAdmissionForTest = func(target sendGroupAdmissionTarget) {
				group := target.(*parsedPacketGroup)
				if len(group.packets) == 1 && len(group.packets[0].payload) == 1 {
					// Admission counts unwritten work, including dequeued data.
					// Quiesce its actual write/release before offering split SYN.
					synctest.Wait()
				}
			}
		})
		t.Cleanup(unpark)
		f.update.updateSequence(groupRecoveryParsed(t, groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)))
		f.update.client.Store(nil)
		f.parent.settings.MultiRaceSetOnResponseTimeout = time.Hour
		f.parent.groupRaceCandidatesForTest = func(*parsedPacketGroup) []*multiClientChannel {
			return []*multiClientChannel{f.selected, other.selected}
		}
		syn := groupDispositionControlPacket(900, 500, 64, tcpFlagSyn)
		rst := groupDispositionControlPacket(901, 700, 64, tcpFlagRst|tcpFlagAck)
		data := groupRecoveryPacket(901, 800, 64, tcpFlagAck, []byte{1})
		// The later same-ISN SYN carries one byte beyond the preceding data.
		// Its real progress requires admission without reopening the reset cohort.
		progressingSyn := groupRecoveryPacket(900, 500, 64, tcpFlagSyn, []byte{1, 2})
		if f.offer(syn) != 1 || f.offer(rst) != 1 {
			t.Fatal("initial race admission setup refused")
		}
		f.requireParked()
		other.requireParked()
		if other.started.Load() != 2 || other.terminal.Load() != 1 {
			t.Fatal("one-slot winner did not actually refuse its separate RST offer")
		}
		other.unpark()
		other.acknowledgeAll(syn)
		if count, accepted := f.offerWithResults(data, progressingSyn); count != 2 || !accepted[0] || !accepted[1] {
			t.Fatal("progressing same-SYN group did not reach both candidates")
		}
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Fatal("winner's same-SYN group did not pause at its real receive boundary")
		}
		pendingSyn := false
		for group := f.update.sequenceClaims; group != nil; group = group.collapseNext {
			flags := group.completionFlags.Load()
			if group.completionClient == other.selected && group.ipPath.Syn &&
				group.collapseOrder() == 0 && group.collapseSource != nil &&
				flags&(groupCompletionAdmitted|groupCompletionLinked) == groupCompletionAdmitted|groupCompletionLinked &&
				flags&(groupCompletionReceived|groupCompletionDequeued|groupCompletionDone|
					groupCompletionTerminal|groupCompletionAbandoned) == 0 {
				if len(group.packets) != 1 || group.packets[0].ipPath.SequenceNumber != 900 ||
					group.packets[0].ipPath.TcpPayloadByteCount != 2 || len(group.packets[0].payload) != 2 ||
					group.packets[0].payload[0] != 1 || group.packets[0].payload[1] != 2 {
					t.Fatal("winner's raw same-ISN SYN lost its exact uncovered payload suffix")
				}
				pendingSyn = true
			}
		}
		if !pendingSyn || other.started.Load() != 4 || other.terminal.Load() != 2 {
			t.Fatal("winner's split SYN lacked exact admitted raw custody after data write")
		}
		f.unpark()
		f.acknowledgeAll(syn, rst, data, progressingSyn)
		if f.update.IsDone() || !f.update.sequenceCloseReady.Load() {
			t.Fatal("same-cohort reset did not wait for the winner's pending raw control")
		}
		f.update.stateLock.Lock()
		f.update.commitRaceClientWithLock(other.selected)
		f.update.stateLock.Unlock()
		f.update.releaseCollapseClaims()
		if f.update.IsDone() || !f.update.sequenceCloseReady.Load() || f.update.synGenerationNumber != 900 {
			t.Fatal("winner's earlier open SYN erased the later matching-cohort reset")
		}
		unpark()
		other.acknowledgeAll(data, progressingSyn)
		if !f.update.IsDone() || f.update.race != nil || f.update.synGenerationNumber != 900 ||
			f.update.sequenceClaims != nil || f.update.sequenceSynOffers != 0 ||
			firstBudget.UsedByteCount() != 0 || secondBudget.UsedByteCount() != 0 {
			t.Fatal("same-SYN winner reopened the reset cohort or retained discarded race ownership")
		}
	})
}

// A raw candidate's different SYN makes a return to the committed ISN a new
// cohort. Nil selection must not hide that pending source-owned transition.
func TestTcpGroupRecoveryPendingRaceSynAbaIsNotSameSyn(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		var receives atomic.Int64
		var releaseOnce sync.Once
		unpark := func() { releaseOnce.Do(func() { close(release) }) }
		firstBudget, secondBudget := NewTransferMemoryBudget(kib(128)), NewTransferMemoryBudget(kib(128))
		f := newGroupDispositionQueueFixture(t, firstBudget, func(settings *ClientSettings) {
			settings.SendBufferSettings.beforeGroupDequeueForTest = func(*SendSequence) {
				if receives.Add(1) == 2 {
					close(entered)
					<-release
				}
			}
		})
		other := newGroupDispositionQueueFixture(t, secondBudget, nil)
		t.Cleanup(unpark)
		syn := groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)
		middle := groupDispositionControlPacket(900, 700, 64, tcpFlagSyn)
		if count, accepted := f.offerWithResults(syn); count != 1 || !accepted[0] {
			t.Fatal("initial SYN did not reach public admission")
		}
		f.requireParked()
		f.unpark()
		f.acknowledgeAll(syn)
		if count, accepted := f.offerWithResults(syn); count != 0 || accepted[0] {
			t.Fatal("same-cohort SYN retransmission bypassed retained suppression")
		}
		f.update.client.Store(nil)
		f.parent.settings.MultiRaceSetOnResponseTimeout = time.Hour
		f.parent.groupRaceCandidatesForTest = func(*parsedPacketGroup) []*multiClientChannel {
			return []*multiClientChannel{f.selected, other.selected}
		}
		if count, accepted := f.offerWithResults(middle); count != 1 || !accepted[0] {
			t.Fatal("intervening candidate SYN did not reach public admission")
		}
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Fatal("intervening SYN did not reach its real pre-dequeue barrier")
		}
		if count, accepted := f.offerWithResults(syn); count != 1 || !accepted[0] {
			t.Fatal("pending different-SYN cohort was hidden by nil selection")
		}
		unpark()
		f.acknowledgeAll(middle, syn)
		other.requireParked()
		other.unpark()
		other.acknowledgeAll(middle, syn)
		f.update.stateLock.Lock()
		f.update.commitRaceClientWithLock(f.selected)
		f.update.stateLock.Unlock()
		f.update.releaseCollapseClaims()
		if f.update.IsDone() || f.update.synGenerationNumber != 100 || f.offer(syn) != 0 ||
			f.update.sequenceClaims != nil || f.update.sequenceSynOffers != 0 ||
			firstBudget.UsedByteCount() != 0 || secondBudget.UsedByteCount() != 0 ||
			f.started.Load() != f.terminal.Load() || other.started.Load() != other.terminal.Load() {
			t.Fatal("actual ABA winner lost its final gate or retained source ownership")
		}
	})
}

// A retained return to the old ISN is a real new cohort when an intervening
// admitted SYN was wholly unwritten. The split source boundary cuts old proof.
func TestTcpGroupRecoveryRetainedSynAfterUnwrittenAbaResetsCohort(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		failed, release := make(chan struct{}), make(chan struct{})
		var releaseOnce sync.Once
		unpark := func() { releaseOnce.Do(func() { close(release) }) }
		var reservations atomic.Int64
		var recording atomic.Bool
		sourceEntered, sourceRelease := make(chan struct{}), make(chan struct{})
		var sourceOnce, sourceReleaseOnce sync.Once
		unparkSource := func() { sourceReleaseOnce.Do(func() { close(sourceRelease) }) }
		budget := NewTransferMemoryBudget(kib(64))
		f := newGroupDispositionQueueFixture(t, budget, func(settings *ClientSettings) {
			settings.SendBufferSettings.beforeGroupDequeueForTest = func(*SendSequence) {
				if recording.Load() {
					sourceOnce.Do(func() { close(sourceEntered); <-sourceRelease })
				}
			}
			settings.SendBufferSettings.beforeGroupRetainForTest = func() {
				if recording.Load() && reservations.Add(1) == 2 {
					budget.SetTotalByteCount(0)
				}
			}
			observer := settings.SendBufferSettings.SendPackLifecycleObserver
			settings.SendBufferSettings.SendPackLifecycleObserver = func(event SendPackLifecycleObservation) {
				observer(event)
				if event.Phase == SendPackLifecyclePhaseTerminal && sendGroupCapacityFailure(event.Err) {
					close(failed)
					<-release
				}
			}
		})
		t.Cleanup(unpark)
		t.Cleanup(unparkSource)
		other := newGroupDispositionQueueFixture(t, nil, nil)
		// All source-ordered A/B/A offers use the DATA queue in this
		// retention test; pure-control queue/cancellation cases are separate.
		syn := groupRecoveryPacket(100, 500, 64, tcpFlagSyn, []byte{1})
		if f.offer(syn) != 1 {
			t.Fatal("opening SYN did not reach its real source")
		}
		f.requireParked()
		f.unpark()
		f.acknowledgeAll(syn)
		recording.Store(true)
		f.update.egressFinSeen, f.update.ingressFinSeen = true, true
		f.update.egressFinSequence, f.update.ingressFinSequence = 130, 600
		f.update.client.Store(nil)
		f.parent.settings.MultiRaceSetOnResponseTimeout = time.Hour
		f.parent.groupRaceCandidatesForTest = func(*parsedPacketGroup) []*multiClientChannel {
			return []*multiClientChannel{f.selected, other.selected}
		}
		old := groupRecoveryPacket(102, 500, 64, tcpFlagAck, make([]byte, 10))
		// The intervening SYN is refused at its actual DATA reservation.
		middle := groupRecoveryPacket(900, 700, 64, tcpFlagSyn, []byte{1})
		prefix := groupRecoveryPacket(102, 500, 64, tcpFlagAck, make([]byte, 20))
		if f.offer(old) != 1 {
			t.Fatal("old-cohort prefix did not reach public admission")
		}
		synctest.Wait()
		select {
		case <-sourceEntered:
		default:
			t.Fatal("old-cohort prefix did not reach its real pre-dequeue barrier")
		}
		if f.offer(middle) != 1 {
			t.Fatal("intervening SYN did not reach public admission")
		}
		if count, accepted := f.offerWithResults(prefix, syn); count != 2 || !accepted[0] || !accepted[1] {
			t.Fatal("candidate ABA groups did not all reach successful public admission")
		}
		f.requireParked()
		other.requireParked()
		unparkSource()
		synctest.Wait()
		select {
		case <-failed:
		default:
			t.Fatal("intervening SYN did not reach actual first-reservation refusal")
		}
		if reservations.Load() != 2 || len(f.route) != 1 {
			t.Fatal("reservation barrier did not isolate retained old data from wholly unwritten SYN")
		}
		budget.SetTotalByteCount(kib(64))
		unpark()
		f.acknowledgeAll(old, prefix, syn)
		if reservations.Load() != 4 || f.started.Load() != 5 || f.terminal.Load() != 5 || f.update.race == nil {
			t.Fatal("final retained A group did not follow the actual unfunded B")
		}
		f.update.stateLock.Lock()
		f.update.commitRaceClientWithLock(f.selected)
		f.update.stateLock.Unlock()
		f.update.releaseCollapseClaims()
		if f.update.IsDone() || f.update.synGenerationNumber != 100 || f.update.egressFinSeen || f.update.ingressFinSeen ||
			!f.update.canUpdateSequenceForClient(groupRecoveryParsed(t, prefix), f.selected) || f.offer(syn) != 0 ||
			f.update.sequenceClaims != nil || budget.UsedByteCount() != 0 {
			t.Fatal("retained final A was mistaken for identical old A after the unwritten B cohort")
		}
		if f.offer(prefix) != 1 {
			t.Fatal("pre-reset retained prefix falsely suppressed the actual new-cohort public offer")
		}
		f.acknowledgeAll(prefix)
		if f.offer(prefix) != 0 || budget.UsedByteCount() != 0 {
			t.Fatal("actual new-cohort data did not retain its own duplicate proof")
		}
	})
}

// One source accepted an old A/reset while the other accepted A/B/new A.
// Completed receipts stay charged until selection, including repeated cohorts.
func testTcpGroupRecoveryAmbiguousRaceAba(t *testing.T, repeat, closeAtEnd, capacityRefusal bool, beforePromotion ...bool) {
	t.Helper()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		var finalPhase atomic.Bool
		var finalReceives atomic.Int64
		releaseFinal := make(chan struct{})
		var finalOnce sync.Once
		unparkFinal := func() { finalOnce.Do(func() { close(releaseFinal) }) }
		holdFinal := func(*SendSequence) {
			if finalPhase.Load() {
				finalReceives.Add(1)
				<-releaseFinal
			}
		}
		// Ten candidate receipts survive the repeat arm's ACKs. Also fund
		// the final reset item; this control must not test local capacity.
		firstLimit := kib(256)
		firstBudget, secondBudget := NewTransferMemoryBudget(firstLimit), NewTransferMemoryBudget(kib(64))
		var admissions, reservations, capacityErrors, otherErrors atomic.Int64
		var refusedAtBytes ByteCount
		var firstGroups [4]*parsedPacketGroup
		f := newGroupDispositionQueueFixture(t, firstBudget, func(settings *ClientSettings) {
			settings.SendBufferSettings.beforeGroupDequeueForTest = holdFinal
			settings.SendBufferSettings.beforeGroupRetainForTest = func() {
				if capacityRefusal && reservations.Add(1) == 4 {
					refusedAtBytes = firstBudget.UsedByteCount()
					firstBudget.SetTotalByteCount(refusedAtBytes)
				}
			}
			settings.SendBufferSettings.afterGroupAdmissionForTest = func(target sendGroupAdmissionTarget) {
				if index := int(admissions.Add(1)) - 1; index < len(firstGroups) {
					firstGroups[index] = target.(*parsedPacketGroup)
				}
			}
			observer := settings.SendBufferSettings.SendPackLifecycleObserver
			settings.SendBufferSettings.SendPackLifecycleObserver = func(event SendPackLifecycleObservation) {
				observer(event)
				if event.Phase == SendPackLifecyclePhaseTerminal && event.Err != nil {
					if sendGroupCapacityFailure(event.Err) {
						capacityErrors.Add(1)
					} else {
						otherErrors.Add(1)
					}
				}
			}
		})
		other := newGroupDispositionQueueFixture(t, secondBudget, func(settings *ClientSettings) {
			settings.SendBufferSettings.SequenceBufferSize = 2
			settings.SendBufferSettings.beforeGroupDequeueForTest = holdFinal
		})
		t.Cleanup(unparkFinal)
		f.update.updateSequence(groupRecoveryParsed(t, groupDispositionControlPacket(100, 500, 64, tcpFlagSyn)))
		f.update.client.Store(nil)
		f.parent.settings.MultiRaceSetOnResponseTimeout = time.Hour
		f.parent.groupRaceCandidatesForTest = func(*parsedPacketGroup) []*multiClientChannel {
			return []*multiClientChannel{f.selected, other.selected}
		}
		syn := groupDispositionControlPacket(900, 500, 64, tcpFlagSyn)
		rst := groupDispositionControlPacket(901, 700, 64, tcpFlagRst|tcpFlagAck)
		middle := groupDispositionControlPacket(1000, 800, 64, tcpFlagSyn)
		if capacityRefusal {
			// Keep both candidates in the same DATA queue, then refuse only
			// the fourth actual reservation. Pure controls have no DATA charge.
			syn = groupRecoveryPacket(900, 500, 64, tcpFlagSyn, []byte{1})
			rst = groupRecoveryPacket(901, 700, 64, tcpFlagRst|tcpFlagAck, []byte{2})
			middle = groupRecoveryPacket(1000, 800, 64, tcpFlagSyn, []byte{3})
		}
		if f.offer(syn) != 1 || f.offer(rst) != 1 || f.offer(middle) != 1 || f.offer(syn) != 1 {
			t.Fatal("partial race ABA admissions refused")
		}
		f.requireParked()
		other.requireParked()
		if other.started.Load() != 4 || other.terminal.Load() != 2 {
			t.Fatal("old-A candidate did not actually refuse both later ABA offers")
		}
		if admissions.Load() != 4 || f.started.Load() != 4 || f.terminal.Load() != 0 ||
			firstBudget.UsedByteCount() != 0 || secondBudget.UsedByteCount() != 0 {
			t.Fatal("four successful raw admissions acquired prequeue charge or completed before source ownership")
		}
		source := firstGroups[0].collapseSource
		var prefixPeerAck time.Time
		f.unpark()
		if capacityRefusal {
			synctest.Wait()
			last := firstGroups[3]
			flags := last.completionFlags.Load()
			if reservations.Load() != 4 || refusedAtBytes <= 0 || firstBudget.Available() != 0 ||
				capacityErrors.Load() != 1 || otherErrors.Load() != 0 || f.terminal.Load() != 1 ||
				len(f.route) != 3 || last.collapseOwner != nil || last.collapseSource != nil ||
				flags&(groupCompletionDisposed|groupCompletionTerminal|groupCompletionReturned|groupCompletionDequeued) !=
					groupCompletionDisposed|groupCompletionTerminal|groupCompletionReturned|groupCompletionDequeued ||
				flags&groupCompletionLinked != 0 || f.update.IsDone() {
				t.Fatal("exact live DATA charge did not isolate the admitted fourth group at local retention")
			}
			f.acknowledgeAll(syn, rst, middle)
			if _, err := f.selected.WindowStats(); err != nil {
				t.Fatalf("local refusal poisoned the ACKed-prefix provider: %v", err)
			}
			f.selected.stateLock.Lock()
			nackCount, nackBytes := f.selected.packetStats.sendNackCount, f.selected.packetStats.sendNackByteCount
			ackCount, ackBytes := f.selected.packetStats.sendAckCount, f.selected.packetStats.sendAckByteCount
			pending, lastAck := f.selected.pendingSendTime, f.selected.lastSendAckTime
			f.selected.stateLock.Unlock()
			// The refusal completed before three independent successful ACKs.
			// Peer progress keeps its timestamp even when the channel is idle;
			// only the local-only completion path promises a zero clock.
			if nackCount != 0 || nackBytes != 0 || ackCount != 3 ||
				ackBytes != ByteCount(len(syn)+len(rst)+len(middle)) || lastAck.IsZero() ||
				!pending.Equal(lastAck) || f.selected.sendStalled(time.Nanosecond) {
				t.Fatalf("ACKed prefix/refusal accounting differs: outstanding=%d/%d acked=%d/%d pending=%v last_ack=%v",
					nackCount, nackBytes, ackCount, ackBytes, pending, lastAck)
			}
			prefixPeerAck = lastAck
			retainedBytes := ByteCount(0)
			for _, group := range firstGroups[:3] {
				if group.collapseOwner == nil || group.collapseOwner.materialized != 1 ||
					group.completionFlags.Load()&(groupCompletionTerminal|groupCompletionReturned|groupCompletionLinked) !=
						groupCompletionTerminal|groupCompletionReturned|groupCompletionLinked ||
					group.packets[0].packet != nil || group.packets[0].payload != nil || group.collapseSource != nil {
					t.Fatal("ACKed prefix lost its exact funded receipt or retained callback-owned roots")
				}
				if group.collapseOwner.budget != nil {
					retainedBytes += group.collapseOwner.budgetBytes
				}
			}
			state := f.update.race.clientStates[f.selected].collapseControl
			if firstBudget.UsedByteCount() != retainedBytes || state.synNumber != 900 ||
				state.synOrder != last.collapseOrder() || state.closed || f.update.synGenerationNumber != 100 ||
				!f.update.sequenceSynSeen || f.update.sequenceSynNumber != 100 {
				t.Fatal("unwritten final A lost semantic admission or acquired durable proof")
			}
			// One public group's observation scope is shared by its candidates.
			// Native return clears both optional arrays; the reservation still
			// conservatively includes their full possible capacity per receipt.
			scope := firstGroups[0].admissionObservations
			if scope == nil {
				t.Fatal("real lifecycle-observed candidate lost its shared scope")
			}
			scope.mutex.Lock()
			completed, pendingCapacity, noAckCapacity := scope.completed, cap(scope.pending), cap(scope.noAckPending)
			scope.mutex.Unlock()
			if !completed || pendingCapacity != 0 || noAckCapacity != 0 {
				t.Fatal("returned public offer retained pending observer arrays")
			}
			shared := false
			for group := f.update.sequenceClaims; group != nil; group = group.collapseNext {
				if group.completionClient == other.selected && group.admissionObservations == scope {
					shared = true
				}
			}
			if !shared {
				t.Fatal("candidate copies did not share the original public observation scope")
			}
			t.Logf("candidate promotion accounting: receipt_extra_bytes=%d acked_receipts=%d scope_fixed_type_bytes=%d pending_capacity=%d no_ack_capacity=%d conservative_array_bytes=%d shared_scope=%t",
				firstGroups[0].collapseOwner.budgetBytes, retainedBytes, unsafe.Sizeof(sendPackAdmissionObservations{}),
				pendingCapacity, noAckCapacity, sendPackAdmissionObservationCapacity*
					(unsafe.Sizeof(pendingSendPackAdmissionObservation{})+unsafe.Sizeof(pendingNoAckAdmissionObservation{})), shared)
		} else {
			f.acknowledgeAll(syn, rst, middle, syn)
		}
		if repeat {
			for range 3 {
				if f.offer(middle) != 1 || f.offer(syn) != 1 {
					t.Fatal("repeated source-local transitions refused on the live candidate")
				}
				f.acknowledgeAll(middle, syn)
			}
		}
		other.unpark()
		other.acknowledgeAll(syn, rst)
		if f.update.IsDone() || f.update.sequenceCloseReady.Load() || f.update.race == nil {
			t.Fatal("old-A reset falsely matched the different source's ABA cohort")
		}
		state := f.update.race.clientStates[f.selected]
		if len(beforePromotion) != 0 && beforePromotion[0] {
			if !capacityRefusal || state.collapseControl.synNumber != 900 || !state.collapseControl.ambiguousSyn {
				t.Fatal("pre-promotion ABA control did not retain its exact disposed final-A semantic tail")
			}
			firstBudget.SetTotalByteCount(kib(256))
			synctest.Wait()
			beforeAdmissions, beforeStarted := admissions.Load(), f.started.Load()
			accepted := f.offer(syn)
			synctest.Wait()
			t.Logf("CANDIDATE_ABA_PRE_PROMOTION_PROOF: aggregate=%d candidate_admissions=%d->%d candidate_started=%d->%d current_syn_order=%d old_A_order=%d", accepted, beforeAdmissions, admissions.Load(), beforeStarted, f.started.Load(), state.collapseControl.synOrder, firstGroups[0].collapseOrder())
			if accepted != 1 || admissions.Load() != beforeAdmissions+1 || f.started.Load() != beforeStarted+1 {
				t.Errorf("CANDIDATE_ABA_UNWRITTEN_RETRY_SUPPRESSED: aggregate=%d candidate_admissions=%d->%d candidate_started=%d->%d", accepted, beforeAdmissions, admissions.Load(), beforeStarted, f.started.Load())
				return
			}
			// Decode the candidate's actual reliable wire frame and apply its
			// real peer ACK before asserting current-cohort suppression.
			f.acknowledgeAll(syn)
			if f.update.client.Load() != nil || f.update.race == nil || f.terminal.Load() != beforeStarted+1 {
				t.Fatal("pre-promotion retry lost its unbound race or actual candidate peer ACK")
			}
			admittedCurrent := admissions.Load()
			f.offer(syn)
			synctest.Wait()
			if admissions.Load() != admittedCurrent || len(f.route) != 0 {
				t.Fatal("current retained final-A cohort did not suppress its next identical retry")
			}
			return
		}
		if closeAtEnd {
			finalPhase.Store(true)
			if f.offer(rst) != 1 {
				t.Fatal("real final reset did not reach the candidate sources")
			}
			synctest.Wait()
			if finalReceives.Load() != 2 {
				t.Fatal("both final reset offers did not reach their actual receive barriers")
			}
			unparkFinal()
			f.acknowledgeAll(rst)
			other.acknowledgeAll(rst)
			if !f.update.IsDone() || f.update.race != nil {
				t.Fatal("unknown cross-source lineage prevented all-candidate actual resets from closing")
			}
		} else {
			f.update.stateLock.Lock()
			f.update.commitRaceClientWithLock(f.selected)
			f.update.stateLock.Unlock()
			f.update.releaseCollapseClaims()
			if capacityRefusal {
				if f.update.IsDone() || f.update.synGenerationNumber != 900 || f.update.sourceRstSequence() != 500 ||
					f.update.sequenceCovered || f.update.sequenceSynSeen || firstBudget.UsedByteCount() != 0 ||
					!f.update.canUpdateSequenceForClient(groupRecoveryParsed(t, syn), f.selected) {
					t.Fatal("promotion manufactured final-A proof or lost the latest accepted control")
				}
				firstBudget.SetTotalByteCount(firstLimit)
				// Refund and gate publication are separate source-owned steps.
				// Quiesce the real worker before requiring a zero-timeout retry.
				synctest.Wait()
				if source == nil || source.ctx.Err() != nil || source.resendCapacityUnavailable.Load() ||
					source.preparedFlightUnavailable.Load() || f.update.sequenceSourceId != source.sequenceId ||
					f.update.client.Load() != f.selected {
					t.Fatal("promotion refund did not leave the same live source's admission gates open")
				}
				// Advance only the bubble clock to distinguish this new send
				// from the prior ACK. No asynchronous progress relies on a timer.
				time.Sleep(time.Nanosecond)
				admittedAt := time.Now()
				if f.selected.sendStalled(time.Nanosecond) {
					t.Fatal("aged peer-ACK timestamp classified an idle provider as stalled")
				}
				if f.offer(syn) != 1 {
					t.Fatal("actual public retry of the wholly unwritten final A was suppressed")
				}
				f.selected.stateLock.Lock()
				nackCount, nackBytes := f.selected.packetStats.sendNackCount, f.selected.packetStats.sendNackByteCount
				ackCount, ackBytes := f.selected.packetStats.sendAckCount, f.selected.packetStats.sendAckByteCount
				pending, lastAck := f.selected.pendingSendTime, f.selected.lastSendAckTime
				f.selected.stateLock.Unlock()
				if !admittedAt.After(prefixPeerAck) || nackCount != 1 || nackBytes != ByteCount(len(syn)) ||
					ackCount != 3 || ackBytes != ByteCount(len(syn)+len(rst)+len(middle)) ||
					!pending.Equal(admittedAt) || !lastAck.Equal(prefixPeerAck) {
					t.Fatal("new public admission failed to restart the idle clock or fabricated peer-ACK credit")
				}
				f.acknowledgeAll(syn)
			}
			if f.update.IsDone() || f.update.synGenerationNumber != 900 || f.offer(syn) != 0 {
				t.Fatal("selected ABA source lost its own exact new-SYN generation or durable gate")
			}
		}
		wantCapacityErrors := int64(0)
		if capacityRefusal {
			wantCapacityErrors = 1
		}
		if capacityErrors.Load() != wantCapacityErrors || otherErrors.Load() != 0 ||
			f.started.Load() != f.terminal.Load() {
			t.Fatal("funded ABA control hid an unexpected terminal failure or incomplete callback")
		}
		if f.update.sequenceClaims != nil || state.collapseControl != (tcpCandidateControlState{}) ||
			firstBudget.UsedByteCount() != 0 || secondBudget.UsedByteCount() != 0 {
			t.Fatal("race termination retained semantic state or charged candidate receipts")
		}
	})
}

// Matching an old ISN cannot establish lineage after an intervening generation.
func TestTcpGroupRecoveryAmbiguousRaceAbaFailsOpen(t *testing.T) {
	testTcpGroupRecoveryAmbiguousRaceAba(t, false, false, false)
}

// Unknown lineage remains unknown after any later return to the same ISN.
func TestTcpGroupRecoveryAmbiguousRaceAbaSaturates(t *testing.T) {
	testTcpGroupRecoveryAmbiguousRaceAba(t, true, false, false)
}

// Conservative cross-source ambiguity does not exempt actual terminal controls.
func TestTcpGroupRecoveryAmbiguousRaceAbaFinalResetsClose(t *testing.T) {
	testTcpGroupRecoveryAmbiguousRaceAba(t, true, true, false)
}

// A real full budget disposes the fourth raw group, not its semantic transition.
// Promotion must not synthesize retained proof; only the public retry supplies it.
func TestTcpGroupRecoveryAmbiguousRaceAbaCapacityKeepsSemanticTail(t *testing.T) {
	testTcpGroupRecoveryAmbiguousRaceAba(t, false, false, true)
}
