// An exit with a memory budget has a fixed number of places for clients. These
// tests hold them all with admitted operations, so each order is forced.
package connect

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Takes every place of the provider, each for a client of its own. The
// returned function ends the client at index; the test's end ends the others,
// before the provider's close waits for them.
func takeEverySourcePlace(t *testing.T, provider *RemoteUserNatProvider) (sourceIds []Id, end func(index int)) {
	t.Helper()
	var ends []func()
	for range natProviderSourceLimit {
		sourceId := NewId()
		lifecycle := provider.acquireSourceLifecycle(sourceId)
		if lifecycle == nil {
			t.Fatalf("client %d of those the exit has places for finds none", len(sourceIds)+1)
		}
		end := sync.OnceFunc(func() { provider.releaseSourceLifecycle(sourceId, lifecycle) })
		t.Cleanup(end)
		sourceIds, ends = append(sourceIds, sourceId), append(ends, end)
	}
	return sourceIds, func(index int) { ends[index]() }
}

func newSourcePlaceProvider(t *testing.T, budget *TransferMemoryBudget) (provider *RemoteUserNatProvider, replaced *atomic.Int32) {
	t.Helper()
	replaced = &atomic.Int32{}
	provider = newNatProviderMemory(t, newNatProviderMemoryClient(t), newNatProviderMemoryNat(t, budget),
		func(settings *RemoteUserNatProviderSettings) {
			settings.SourceLifecycleSaturated = func() { replaced.Add(1) }
		})
	return provider, replaced
}

// A client more than there are places finds none. When the others are done, the
// exit takes clients again, and nobody was told to replace it.
func TestProviderGoesOnTakingClientsAfterABusyMoment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(2))
		provider, replaced := newSourcePlaceProvider(t, budget)
		used := budget.UsedByteCount()
		for round := range 3 {
			sourceIds, end := takeEverySourcePlace(t, provider)
			if provider.acquireSourceLifecycle(NewId()) != nil {
				t.Fatal("premise: a client more than there are places finds one")
			}
			for index := range sourceIds {
				end(index)
			}
			synctest.Wait()
			if count := replaced.Load(); count != 0 {
				t.Fatalf("round %d: the exit is to be replaced though none of its clients is blocked", round)
			}
		}
		sourceId := NewId()
		lifecycle := provider.acquireSourceLifecycle(sourceId)
		if lifecycle == nil {
			t.Fatal("every client is done, and the exit takes no other")
		}
		provider.releaseSourceLifecycle(sourceId, lifecycle)
		if budget.UsedByteCount() != used {
			t.Errorf("the busy moment changed what the exit holds: %d, before %d", budget.UsedByteCount(), used)
		}
	})
}

// A verdict that comes while other clients have every place still blocks its
// client for good, and does not end the exit for the others.
func TestProviderRemembersABlockedClientInABusyMoment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider, replaced := newSourcePlaceProvider(t, NewTransferMemoryBudget(mib(2)))
		sourceIds, end := takeEverySourcePlace(t, provider)
		blockedId := NewId()
		provider.contractStatus(providerSourceReliabilityStatus(blockedId))
		synctest.Wait()
		if replaced.Load() != 0 {
			t.Error("one blocked client replaces the exit of all the others")
		}
		for index := range sourceIds {
			end(index)
		}
		if provider.acquireSourceLifecycle(blockedId) != nil {
			t.Error("the verdict was lost: the blocked client is taken again")
		}
		sourceId := NewId()
		lifecycle := provider.acquireSourceLifecycle(sourceId)
		if lifecycle == nil {
			t.Fatal("the exit takes no other client after the verdict")
		}
		provider.releaseSourceLifecycle(sourceId, lifecycle)
	})
}

// Blocked clients take no place from the others, and a busy moment beside them
// is no reason to replace the exit. It is to be replaced, once and for good,
// when one more is blocked and nothing of the earlier ones is cleaned up yet.
func TestProviderIsReplacedAtMostOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider, replaced := newSourcePlaceProvider(t, NewTransferMemoryBudget(mib(2)))
		goOn := holdSourceCleanUp(t, provider)
		for range natProviderSourceLimit {
			provider.contractStatus(providerSourceReliabilityStatus(NewId()))
		}
		synctest.Wait()
		if replaced.Load() != 0 {
			t.Fatal("the exit is to be replaced too early")
		}
		sourceIds, end := takeEverySourcePlace(t, provider)
		if provider.acquireSourceLifecycle(NewId()) != nil {
			t.Fatal("premise: a client more than there are places finds one")
		}
		synctest.Wait()
		if replaced.Load() != 0 {
			t.Fatal("the exit is to be replaced for a busy moment")
		}
		// one more is blocked at work, and gives its place back after
		provider.contractStatus(providerSourceReliabilityStatus(sourceIds[0]))
		synctest.Wait()
		if count := replaced.Load(); count != 1 {
			t.Fatalf("the exit was to be replaced %d times, want once", count)
		}
		for index := range sourceIds {
			end(index)
		}
		for range 2 {
			if provider.acquireSourceLifecycle(NewId()) != nil {
				t.Fatal("an exit that is to be replaced takes another client")
			}
			provider.contractStatus(providerSourceReliabilityStatus(NewId()))
			// a clean-up that ends now is too late
			goOn()
			synctest.Wait()
		}
		if count := replaced.Load(); count != 1 {
			t.Errorf("the exit was to be replaced %d times, want once", count)
		}
		provider.stateLock.Lock()
		count := len(provider.sourceLifecycles)
		provider.stateLock.Unlock()
		if count != natProviderSourceLimit+1 || provider.ForgottenSourceCount() != 0 {
			t.Errorf("the exit keeps %d blocked clients and forgot %d, want %d and none",
				count, provider.ForgottenSourceCount(), natProviderSourceLimit+1)
		}
	})
}

// Starts one download packet each for the clients, in their order, and gives
// every one that is admitted to turns, where it stays until finish, which waits
// for all of them.
func startDownloadsInLine(t *testing.T, provider *RemoteUserNatProvider, sourceIds []Id) (turns <-chan Id, refused <-chan Id, finish func()) {
	t.Helper()
	admittedIds, refusedIds := make(chan Id, len(sourceIds)), make(chan Id, len(sourceIds))
	done := make(chan struct{})
	var workers sync.WaitGroup
	finish = sync.OnceFunc(func() {
		close(done)
		workers.Wait()
	})
	t.Cleanup(finish)
	for _, sourceId := range sourceIds {
		workers.Go(func() {
			packet := MessagePoolGet(1200)
			defer MessagePoolReturn(packet)
			memory, lifecycle, admitted := provider.startReturnMemoryOperationForSource(
				[][]byte{packet}, receiveRecoveryModeTcpSocket, sourceId, context.Background())
			if !admitted {
				refusedIds <- sourceId
				return
			}
			admittedIds <- sourceId
			<-done
			provider.releaseSourceLifecycle(sourceId, lifecycle)
			provider.finishMemoryOperation(&memory)
		})
		synctest.Wait()
	}
	return admittedIds, refusedIds, finish
}

// More clients download than there are places. Those in line hold none, so the
// exit takes other clients meanwhile, and each download gets its turn in order.
func TestEveryDownloadGetsItsTurnInABusyMoment(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		provider, replaced := newSourcePlaceProvider(t, NewTransferMemoryBudget(mib(2)))
		var sourceIds []Id
		for range natProviderSourceLimit + 8 {
			sourceIds = append(sourceIds, NewId())
		}
		turns, refused, finish := startDownloadsInLine(t, provider, sourceIds)
		if len(turns) != 2 {
			t.Errorf("premise: %d downloads have a workspace, want 2", len(turns))
		}
		sourceId := NewId()
		if lifecycle := provider.acquireSourceLifecycle(sourceId); lifecycle == nil {
			t.Error("downloads in line keep another client out")
		} else {
			provider.releaseSourceLifecycle(sourceId, lifecycle)
		}
		finish()
		synctest.Wait()
		if len(refused) != 0 || len(turns) != len(sourceIds) {
			t.Fatalf("%d of %d downloads had their turn, %d were refused", len(turns), len(sourceIds), len(refused))
		}
		if replaced.Load() != 0 {
			t.Error("the exit is to be replaced though none of its clients is blocked")
		}
	})
}

// Root cause: beside many uploads a download found no place for what it had to
// deliver, and offered it again only after a pause.
func TestDownloadGoesOnBesideManyUploads(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(2))
		provider, replaced := newSourcePlaceProvider(t, budget)
		used := budget.UsedByteCount()
		uploadIds, end := takeEverySourcePlace(t, provider)
		downloadIds := []Id{NewId(), NewId(), NewId(), NewId()}
		for packet := range 8 {
			turns, refused, finish := startDownloadsInLine(t, provider, downloadIds)
			finish()
			if len(refused) != 0 || len(turns) != len(downloadIds) {
				t.Fatalf("packet %d: %d of %d downloads went on, %d were refused", packet, len(turns), len(downloadIds), len(refused))
			}
		}
		if provider.acquireSourceLifecycle(downloadIds[0]) != nil {
			t.Error("premise: there is a free place")
		}
		if budget.UsedByteCount() != used {
			t.Errorf("the downloads changed what the exit sets aside: %d, before %d", budget.UsedByteCount(), used)
		}
		provider.stateLock.Lock()
		count := len(provider.sourceLifecycles)
		provider.stateLock.Unlock()
		if count != len(uploadIds) {
			t.Errorf("%d clients are there after the downloads, want the %d that upload", count, len(uploadIds))
		}
		if replaced.Load() != 0 {
			t.Error("the exit is to be replaced though none of its clients is blocked")
		}
		for index := range uploadIds {
			end(index)
		}
	})
}

// What a client sends waits for a place of its own, also while its download goes
// on, and then leaves to the downloads what they bring.
func TestUploadBesideItsOwnDownloadWaitsForAPlace(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		synctest.Test(t, func(t *testing.T) {
			f := newReliableTcpIngressFixtureWithPath(t, reliableDeliveryTestPath(version), NewTransferMemoryBudget(mib(2)))
			sequence := f.runningReceiveSequence()
			sourceIds, end := takeEverySourcePlace(t, f.provider)
			turns, refused, finish := startDownloadsInLine(t, f.provider, []Id{f.source.SourceId})
			if len(turns) != 1 || len(refused) != 0 {
				t.Fatalf("ipv%d the client's download found no place", version)
			}
			messageId := f.pack(sequence, 0, []byte("upload"))
			synctest.Wait()
			if present, head := reliableIngressCumulativeHead(sequence); present {
				t.Fatalf("ipv%d the upload passed on its download's place: head=%s", version, head.messageId)
			}
			if err := sequence.ctx.Err(); err != nil {
				t.Fatalf("ipv%d a busy moment ended the client's lane: %v", version, err)
			}
			if used := f.provider.ingressMemory.UsedByteCount(); used != 0 {
				t.Errorf("ipv%d the waiting upload holds %d bytes the others need", version, used)
			}

			end(0)
			synctest.Wait()
			(<-f.tcp.sendItems).release()
			synctest.Wait()
			select {
			case item := <-f.tcp.sendItems:
				item.release()
			default:
				t.Fatalf("ipv%d a place is free, and the upload still waits", version)
			}
			synctest.Wait()
			if present, head := reliableIngressCumulativeHead(sequence); !present || head.messageId != messageId {
				t.Errorf("ipv%d the upload was not acknowledged: present=%t", version, present)
			}
			// the client's own place now, so the next upload finds none, and
			// other downloads have what theirs brought
			if f.provider.acquireSourceLifecycle(NewId()) != nil {
				t.Errorf("ipv%d the client uploads without a place", version)
			}
			finish()
			turns, refused, finish = startDownloadsInLine(t, f.provider, []Id{NewId(), NewId()})
			if len(turns) != 2 || len(refused) != 0 {
				t.Errorf("ipv%d %d of 2 other downloads go on", version, len(turns))
			}
			finish()
			for index := range sourceIds[1:] {
				end(index + 1)
			}
		})
	}
}

// A client whose download stopped is released. Until that ends it keeps what its
// return brought, so there are never more clients than the exit has room for.
func TestReleasedDownloadKeepsWhatItBroughtUntilItEnded(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		provider, _ := newSourcePlaceProvider(t, NewTransferMemoryBudget(mib(2)))
		uploadIds, end := takeEverySourcePlace(t, provider)
		downloadIds := []Id{NewId(), NewId()}
		turns, _, finish := startDownloadsInLine(t, provider, downloadIds)
		if len(turns) != len(downloadIds) {
			t.Fatalf("premise: %d of %d downloads go on", len(turns), len(downloadIds))
		}
		for _, sourceId := range downloadIds {
			provider.stateLock.Lock()
			lifecycle := provider.sourceLifecycles[sourceId]
			provider.stateLock.Unlock()
			provider.releaseUnreachableSource(sourceId, lifecycle)
		}
		// their returns are in hand yet, so the release waits for them
		synctest.Wait()
		if provider.acquireReturnSourceLifecycle(NewId()) != nil {
			t.Error("a client more than the exit has room for finds a place")
		}
		if provider.acquireSourceLifecycle(downloadIds[0]) != nil {
			t.Error("a client that is being released goes on")
		}
		finish()
		synctest.Wait()
		turns, refused, finish := startDownloadsInLine(t, provider, []Id{downloadIds[0], NewId()})
		if len(turns) != 2 || len(refused) != 0 {
			t.Errorf("after the release %d of 2 downloads go on", len(turns))
		}
		finish()
		for index := range uploadIds {
			end(index)
		}
	})
}

// A client is blocked while its download stands in line. When its turn comes it
// is refused, and the next one in line has the turn.
func TestDownloadOfABlockedClientPassesItsTurnOn(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		provider, _ := newSourcePlaceProvider(t, NewTransferMemoryBudget(mib(2)))
		sourceIds := []Id{NewId(), NewId(), NewId(), NewId()}
		turns, refused, finish := startDownloadsInLine(t, provider, sourceIds)
		if len(turns) != 2 {
			t.Fatalf("premise: %d downloads have a workspace, want 2", len(turns))
		}
		provider.contractStatus(providerSourceReliabilityStatus(sourceIds[2]))
		finish()
		if len(refused) != 1 || <-refused != sourceIds[2] {
			t.Error("the blocked client's download is not the one refused")
		}
		if len(turns) != 3 {
			t.Errorf("%d downloads had their turn, want the 3 others", len(turns))
		}
		if used := provider.tcpReturnMemory.UsedByteCount(); used != 0 {
			t.Errorf("a workspace is still held: %d", used)
		}
		// the blocked client's entry alone is left
		provider.stateLock.Lock()
		count := len(provider.sourceLifecycles)
		provider.stateLock.Unlock()
		if count != 1 {
			t.Errorf("%d clients are still there, want the blocked one", count)
		}
	})
}

// A client that is blocked while the exit still ends its connections keeps its
// place until that is done, and then a waiting client is woken for it.
func TestPlaceOfABlockedClientIsFreeOnceItsConnectionsEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider, replaced := newSourcePlaceProvider(t, NewTransferMemoryBudget(mib(2)))
		sourceIds, end := takeEverySourcePlace(t, provider)
		provider.stateLock.Lock()
		lifecycle := provider.sourceLifecycles[sourceIds[0]]
		provider.stateLock.Unlock()
		// it ends once this client's operation, held here, is done
		provider.releaseUnreachableSource(sourceIds[0], lifecycle)
		provider.contractStatus(providerSourceReliabilityStatus(sourceIds[0]))
		synctest.Wait()
		woken := provider.localUserNat.providerReturnCapacity.subscribe()
		sourceId := NewId()
		if provider.acquireSourceLifecycle(sourceId) != nil {
			t.Fatal("a place is given away while its client's connections are ending")
		}
		end(0)
		synctest.Wait()
		select {
		case <-woken:
		default:
			t.Error("the place is free, and nobody is woken")
		}
		next := provider.acquireSourceLifecycle(sourceId)
		if next == nil {
			t.Fatal("the connections of the blocked client ended, and its place isn't free")
		}
		if provider.acquireSourceLifecycle(sourceIds[0]) != nil {
			t.Error("the blocked client is taken again")
		}
		provider.releaseSourceLifecycle(sourceId, next)
		for index := range sourceIds[1:] {
			end(index + 1)
		}
		if replaced.Load() != 0 {
			t.Error("the exit is to be replaced for one blocked client")
		}
	})
}

// A packet of a client without a place waits, unacknowledged, and goes on when
// one is free. Its lane, which every connection of the client shares, lives on.
func TestPacketWaitsForAPlaceInABusyMoment(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		synctest.Test(t, func(t *testing.T) {
			budget := NewTransferMemoryBudget(mib(2))
			f := newReliableTcpIngressFixtureWithPath(t, reliableDeliveryTestPath(version), budget)
			sequence := f.runningReceiveSequence()
			sourceIds, end := takeEverySourcePlace(t, f.provider)
			payload := []byte("segment without a place")
			messageId := f.pack(sequence, 0, payload)
			synctest.Wait()
			if err := sequence.ctx.Err(); err != nil {
				t.Fatalf("ipv%d a busy moment ended the client's lane: %v", version, err)
			}
			if present, head := reliableIngressCumulativeHead(sequence); present {
				t.Fatalf("ipv%d the waiting segment was acknowledged: head=%s", version, head.messageId)
			}
			if used := f.provider.ingressMemory.UsedByteCount(); used != 0 {
				t.Errorf("ipv%d the waiting segment holds %d bytes the others need", version, used)
			}

			end(0)
			synctest.Wait()
			(<-f.tcp.sendItems).release()
			synctest.Wait()
			select {
			case item := <-f.tcp.sendItems:
				if item.tcp.seq != 101 || !bytes.Equal(item.tcp.payload, payload) {
					t.Errorf("ipv%d the segment changed: seq=%d payload=%q", version, item.tcp.seq, item.tcp.payload)
				}
				item.release()
			default:
				t.Errorf("ipv%d a place is free, and the segment still waits", version)
			}
			synctest.Wait()
			if present, head := reliableIngressCumulativeHead(sequence); !present || head.messageId != messageId {
				t.Errorf("ipv%d the segment was not acknowledged: present=%t head=%s want=%s", version, present, head.messageId, messageId)
			}
			for index := range sourceIds[1:] {
				end(index + 1)
			}
		})
	}
}

// The same for an acknowledgement, which needs no memory to be read.
func TestAcknowledgementWaitsForAPlaceInABusyMoment(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		synctest.Test(t, func(t *testing.T) {
			f := newReliableTcpIngressFixtureWithPath(t, icmpTcpTestPath(version), NewTransferMemoryBudget(mib(2)))
			f.establishForControl()
			sequence := f.runningReceiveSequence()
			window := func() uint32 {
				f.tcp.mutex.Lock()
				defer f.tcp.mutex.Unlock()
				return uint32(f.tcp.receiveWindowSize)
			}
			sourceIds, end := takeEverySourcePlace(t, f.provider)
			f.pack(sequence, 0, nil)
			synctest.Wait()
			if err := sequence.ctx.Err(); err != nil {
				t.Fatalf("ipv%d a busy moment ended the client's lane: %v", version, err)
			}
			if window() != 0 {
				t.Fatalf("ipv%d premise: the acknowledgement passed without a place", version)
			}
			end(0)
			synctest.Wait()
			if window() != 4096 {
				t.Errorf("ipv%d a place is free, and the acknowledgement still waits: window=%d", version, window())
			}
			for index := range sourceIds[1:] {
				end(index + 1)
			}
		})
	}
}

// Packets don't wait for a place in an exit that is to be replaced: their lanes
// end as before.
func TestPacketStopsWaitingOnceTheExitIsReplaced(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		f := newReliableTcpIngressFixtureWithPath(t, reliableDeliveryTestPath(4), NewTransferMemoryBudget(mib(2)))
		sequence := f.runningReceiveSequence()
		sourceIds, end := takeEverySourcePlace(t, f.provider)
		f.pack(sequence, 0, []byte("segment without a place"))
		synctest.Wait()
		if err := sequence.ctx.Err(); err != nil {
			t.Fatalf("a busy moment ended the client's lane: %v", err)
		}
		defer holdSourceCleanUp(t, f.provider)()
		for range natProviderSourceLimit + 1 {
			f.provider.contractStatus(providerSourceReliabilityStatus(NewId()))
		}
		synctest.Wait()
		if sequence.ctx.Err() == nil {
			t.Error("the packet still waits for a place in an exit that takes no one any more")
		}
		for index := range sourceIds {
			end(index)
		}
	})
}

// A datagram for a client without a place stays in its socket and holds none of
// the credit the others need. When a place is free, its reader is woken.
func TestUdpReturnGoesOnOnceAPlaceIsFree(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		_, provider, sequence, root := newProviderDatagramReturnTest(t)
		provider.settings.MaxSourceCount = 1
		sequence.providerReturnCapacity = &provider.localUserNat.providerReturnCapacity
		credit := provider.datagramSender.readCreditBudget()
		used := root.UsedByteCount()

		// its credit comes while it stands in line for it
		fill := credit.Available()
		if !credit.TryReserve(fill) {
			t.Fatal("premise: the credit isn't free")
		}
		if lease, err := sequence.prepareReturnRead(1200); lease != nil || err == nil {
			t.Fatal("premise: a read without credit")
		}
		credit.Release(fill)
		if root.UsedByteCount() == used {
			t.Fatal("premise: the flow in line has no credit")
		}

		otherId := NewId()
		other := provider.acquireSourceLifecycle(otherId)
		if other == nil {
			t.Fatal("premise: the other client finds no place")
		}
		_, err := sequence.prepareReturnRead(1200)
		pause, paused := err.(*udpReturnReadPause)
		if !paused {
			t.Fatalf("premise: the flow has no place and isn't paused: %v", err)
		}
		if held := root.UsedByteCount() - used; held != 0 {
			t.Errorf("the paused flow holds %d bytes the others need", held)
		}
		// what giving the credit back woke is over
		synctest.Wait()
		_, err = sequence.prepareReturnRead(1200)
		if pause, paused = err.(*udpReturnReadPause); !paused {
			t.Fatalf("premise: the flow isn't paused: %v", err)
		}
		synctest.Wait()
		select {
		case <-pause.wakes[1]:
			t.Fatal("premise: the paused flow was woken without a place")
		default:
		}

		provider.releaseSourceLifecycle(otherId, other)
		select {
		case <-pause.wakes[1]:
		default:
			t.Fatal("a place is free, and nobody wakes the flow")
		}
		lease, err := sequence.prepareReturnRead(1200)
		if err != nil || lease == nil {
			t.Fatalf("a place is free, and the flow reads nothing: %v", err)
		}
		lease.abort()
	})
}

// While one exit replaces another, both read for the same flow. A flow that
// finds no place in one keeps the credit it stands in line for at the other.
func TestUdpReturnKeepsItsLineAtAnotherExit(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		_, provider, sequence, _ := newProviderDatagramReturnTest(t)
		provider.settings.MaxSourceCount = 1
		otherExitCredit := NewTransferMemoryBudget(kib(64))
		otherExitCredit.Reserve(kib(64))
		if credit, admitted := sequence.takeReturnReadCredit(otherExitCredit, kib(4)); credit != nil || admitted {
			t.Fatal("premise: the flow doesn't stand in line at the other exit")
		}
		waiter := sequence.returnReadCredit.Load()
		otherId := NewId()
		other := provider.acquireSourceLifecycle(otherId)
		if other == nil {
			t.Fatal("premise: the other client finds no place")
		}
		if lease, err := sequence.prepareReturnRead(1200); lease != nil || err == nil {
			t.Fatal("premise: a read without a place")
		}
		if waiter == nil || sequence.returnReadCredit.Load() != waiter {
			t.Error("a busy moment at one exit lost the flow's turn at the other")
		}
		provider.releaseSourceLifecycle(otherId, other)
		otherExitCredit.Release(kib(64))
		waiter.abandon()
		sequence.returnReadCredit.Store(nil)
		if used := otherExitCredit.UsedByteCount(); used != 0 {
			t.Errorf("the other exit's credit is out of balance: %d", used)
		}
	})
}
