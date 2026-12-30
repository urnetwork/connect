// An exit notes each client that is gone, so that what still comes in for it
// opens nothing new, and it has a fixed number of notes. These tests use them
// all, and each finishes or holds the clean-up of the gone clients itself.
package connect

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The platform's answers come after a round trip. A sequence asks for its first
// contract when it starts and again when it needs it; the second joins the first
// while that one is under way.
type contractRoundTripOob struct {
	*contractRetryOob
	roundTripTime time.Duration
}

func (self *contractRoundTripOob) SendControl(frames []*protocol.Frame, callback OobResultFunction) {
	go func() {
		time.Sleep(self.roundTripTime)
		self.contractRetryOob.SendControl(frames, callback)
	}()
}

// Tells the exit of count clients, one after the other, that they are gone, and
// lets it clean up each before the next.
func noteGoneClients(t *testing.T, provider *RemoteUserNatProvider, count int) (sourceIds []Id) {
	t.Helper()
	for range count {
		sourceId := NewId()
		provider.contractStatus(providerSourceReliabilityStatus(sourceId))
		synctest.Wait()
		sourceIds = append(sourceIds, sourceId)
	}
	return sourceIds
}

// Holds the clean-up of every gone client until goOn, or the exit's close.
func holdSourceCleanUp(t *testing.T, provider *RemoteUserNatProvider) (goOn func()) {
	t.Helper()
	held := make(chan struct{})
	provider.beforeSourceRetirementWaitForTest = func(Id) {
		select {
		case <-held:
		case <-provider.ctx.Done():
		}
	}
	return sync.OnceFunc(func() { close(held) })
}

func sourceIsRefused(provider *RemoteUserNatProvider, sourceId Id) bool {
	lifecycle := provider.acquireSourceLifecycle(sourceId)
	if lifecycle == nil {
		return true
	}
	provider.releaseSourceLifecycle(sourceId, lifecycle)
	return false
}

// The exit and its NAT hold what belongs to the notes of these clients, under
// the exit's one owner, and nothing of any other client.
func requireOnlyNotesOf(t *testing.T, provider *RemoteUserNatProvider, sourceIds []Id) {
	t.Helper()
	provider.stateLock.Lock()
	noteCount, entryCount, releaseCount := provider.terminalSourceCount, len(provider.sourceLifecycles), len(provider.unreachableSourceReleases)
	placeCount, broughtCount := provider.sourcePlaceCount, provider.returnPlaceCount
	provider.stateLock.Unlock()
	if placeCount != 0 || broughtCount != 0 {
		t.Errorf("%d places and %d that downloads brought are taken by nobody", placeCount, broughtCount)
	}
	if noteCount != len(sourceIds) || entryCount != len(sourceIds) || releaseCount != 0 {
		t.Errorf("the exit has %d notes, %d entries and %d releases, want %d notes and entries alone",
			noteCount, entryCount, releaseCount, len(sourceIds))
	}
	nat := provider.localUserNat
	nat.sourceRetirementLock.Lock()
	defer nat.sourceRetirementLock.Unlock()
	if len(nat.sourceRetirementOwnerIds) != 1 || len(nat.sourceRetirementSourceIds) != len(sourceIds) || len(nat.sourceRetirementDoneIds) > len(sourceIds) {
		t.Errorf("the NAT refuses %d clients for %d owners and waits for %d, want %d clients for one",
			len(nat.sourceRetirementSourceIds), len(nat.sourceRetirementOwnerIds), len(nat.sourceRetirementDoneIds), len(sourceIds))
	}
	for _, sourceId := range sourceIds {
		if len(nat.sourceRetirementSourceIds[sourceId]) != 1 {
			t.Errorf("a noted client has %d owners in the NAT, want one", len(nat.sourceRetirementSourceIds[sourceId]))
		}
	}
}

// One more client is gone than there are notes. The oldest note is given up for
// it, and another client's packet is delivered as if nothing had happened.
func TestOneMoreGoneClientEndsNobodysConnections(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, version := range []int{4, 6} {
		synctest.Test(t, func(t *testing.T) {
			f := newReliableTcpIngressFixtureWithPath(t, reliableDeliveryTestPath(version), NewTransferMemoryBudget(mib(2)))
			var replaced atomic.Int32
			f.provider.settings.SourceLifecycleSaturated = func() { replaced.Add(1) }
			sequence := f.runningReceiveSequence()
			goneIds := noteGoneClients(t, f.provider, natProviderSourceLimit+1)
			if replaced.Load() != 0 {
				t.Fatalf("ipv%d one more gone client replaces the exit of all the others", version)
			}

			payload := []byte("segment of a client that stays")
			messageId := f.pack(sequence, 0, payload)
			synctest.Wait()
			if err := sequence.ctx.Err(); err != nil {
				t.Fatalf("ipv%d the gone clients ended another client's lane: %v", version, err)
			}
			(<-f.tcp.sendItems).release()
			synctest.Wait()
			select {
			case item := <-f.tcp.sendItems:
				if item.tcp.seq != 101 || !bytes.Equal(item.tcp.payload, payload) {
					t.Errorf("ipv%d the segment changed: seq=%d payload=%q", version, item.tcp.seq, item.tcp.payload)
				}
				item.release()
			default:
				t.Errorf("ipv%d the other client's segment isn't delivered", version)
			}
			synctest.Wait()
			if present, head := reliableIngressCumulativeHead(sequence); !present || head.messageId != messageId {
				t.Errorf("ipv%d the segment was not acknowledged: present=%t head=%s want=%s", version, present, head.messageId, messageId)
			}

			if sourceIsRefused(f.provider, goneIds[0]) {
				t.Errorf("ipv%d the client whose note was given up is still refused", version)
			}
			for index, sourceId := range goneIds[1:] {
				if !sourceIsRefused(f.provider, sourceId) {
					t.Errorf("ipv%d the exit forgot client %d, which wasn't the oldest", version, index+2)
				}
			}
			requireOnlyNotesOf(t, f.provider, goneIds[1:])
			if count := f.provider.ForgottenSourceCount(); count != 1 {
				t.Errorf("ipv%d %d clients are counted as forgotten, want one", version, count)
			}
		})
	}
}

// The verdict for a client that was just forgotten isn't lost: it is noted as if
// it was new, and the oldest note is given up for it.
func TestForgottenClientIsNotedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider, replaced := newSourcePlaceProvider(t, NewTransferMemoryBudget(mib(2)))
		goneIds := noteGoneClients(t, provider, natProviderSourceLimit+1)
		// it was taken again, and is at work when the verdict comes
		lifecycle := provider.acquireSourceLifecycle(goneIds[0])
		if lifecycle == nil {
			t.Fatal("premise: the oldest client wasn't forgotten")
		}
		provider.contractStatus(providerSourceReliabilityStatus(goneIds[0]))
		if lifecycle.ctx.Err() == nil || !sourceIsRefused(provider, goneIds[0]) {
			t.Error("the verdict for a forgotten client is lost")
		}
		provider.releaseSourceLifecycle(goneIds[0], lifecycle)
		synctest.Wait()
		if sourceIsRefused(provider, goneIds[1]) {
			t.Error("the oldest note wasn't given up for it")
		}
		requireOnlyNotesOf(t, provider, append(goneIds[2:], goneIds[0]))
		if replaced.Load() != 0 {
			t.Error("the exit is to be replaced though its gone clients are cleaned up")
		}
	})
}

// Uploads have every place, and a download brought its own when its client is
// gone. What it brought is free for other downloads again, the client is refused,
// and once its note is given up its download goes on as before.
func TestGoneClientsDownloadLeavesWhatItBrought(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		provider, replaced := newSourcePlaceProvider(t, NewTransferMemoryBudget(mib(2)))
		uploadIds, end := takeEverySourcePlace(t, provider)
		downloadId := NewId()
		turns, _, finish := startDownloadsInLine(t, provider, []Id{downloadId})
		if len(turns) != 1 {
			t.Fatal("premise: the download doesn't go on beside the uploads")
		}
		provider.contractStatus(providerSourceReliabilityStatus(downloadId))
		finish()
		synctest.Wait()
		requireDownloads := func(sourceIds []Id, wantRefusedCount int) {
			t.Helper()
			turns, refused, finish := startDownloadsInLine(t, provider, sourceIds)
			finish()
			if len(refused) != wantRefusedCount || len(turns) != len(sourceIds)-wantRefusedCount {
				t.Errorf("of %d downloads %d go on and %d are refused, want %d refused", len(sourceIds), len(turns), len(refused), wantRefusedCount)
			}
		}
		requireDownloads([]Id{downloadId, NewId(), NewId()}, 1)

		goneIds := noteGoneClients(t, provider, natProviderSourceLimit)
		requireDownloads([]Id{downloadId, NewId()}, 0)
		if replaced.Load() != 0 {
			t.Error("the exit is to be replaced though its gone clients are cleaned up")
		}
		for index := range uploadIds {
			end(index)
		}
		requireOnlyNotesOf(t, provider, goneIds)
	})
}

// A client's note isn't given up before it is cleaned up, however old it is.
func TestNoteStaysUntilItsClientIsCleanedUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider, replaced := newSourcePlaceProvider(t, NewTransferMemoryBudget(mib(2)))
		workingId := NewId()
		lifecycle := provider.acquireSourceLifecycle(workingId)
		if lifecycle == nil {
			t.Fatal("premise: the exit takes no client")
		}
		end := sync.OnceFunc(func() { provider.releaseSourceLifecycle(workingId, lifecycle) })
		t.Cleanup(end)
		// the oldest verdict, and its client is at work until end
		provider.contractStatus(providerSourceReliabilityStatus(workingId))
		goneIds := noteGoneClients(t, provider, natProviderSourceLimit)
		if !sourceIsRefused(provider, workingId) {
			t.Error("the exit forgot a client it hasn't cleaned up")
		}
		if sourceIsRefused(provider, goneIds[0]) {
			t.Error("the oldest client that is cleaned up wasn't forgotten")
		}
		end()
		synctest.Wait()
		// now it is the last that was cleaned up
		goneIds = append(goneIds[1:], workingId)
		requireOnlyNotesOf(t, provider, goneIds)
		goneIds = append(goneIds, noteGoneClients(t, provider, len(goneIds)-1)...)
		if !sourceIsRefused(provider, workingId) {
			t.Error("the note was given up before older ones")
		}
		requireOnlyNotesOf(t, provider, goneIds[natProviderSourceLimit-1:])
		if replaced.Load() != 0 {
			t.Error("the exit is to be replaced though gone clients are cleaned up")
		}
	})
}

// More clients are gone than there are notes, and all of them go on sending.
// Each packet that is taken for a forgotten client leads to one question and one
// note, a client that keeps its connections isn't touched, and when the senders
// give up the questions end.
func TestGoneClientsThatGoOnSendingAskOnceForEachNote(t *testing.T) {
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		oob := &contractRoundTripOob{
			contractRetryOob: &contractRetryOob{clientId: NewId(), answer: func(int) contractRetryAnswer { return contractRetryReliability }},
			roundTripTime:    50 * time.Millisecond,
		}
		client := newContractTestClientWithOob(t, oob.clientId, oob, contractRetryTestSettings())
		var replaced atomic.Int32
		provider := newNatProviderMemory(t, client, newNatProviderMemoryNat(t, NewTransferMemoryBudget(mib(2))),
			func(settings *RemoteUserNatProviderSettings) {
				settings.SourceLifecycleSaturated = func() { replaced.Add(1) }
			})
		stayingId := NewId()
		staying := provider.acquireSourceLifecycle(stayingId)
		if staying == nil {
			t.Fatal("premise: the exit takes no client")
		}
		t.Cleanup(func() { provider.releaseSourceLifecycle(stayingId, staying) })

		var goneIds []Id
		for range natProviderSourceLimit + 8 {
			goneIds = append(goneIds, NewId())
		}
		questionCount := func() (count int) {
			for _, sourceId := range goneIds {
				companionCount, regularCount := oob.requestCounts(sourceId)
				count += companionCount + regularCount
			}
			return count
		}
		sentCount := 0
		for round := range 3 {
			for index, sourceId := range goneIds {
				<-startUnreachableProviderReturn(t, provider, sourceId)
				time.Sleep(4 * oob.roundTripTime)
				synctest.Wait()
				sentCount += 1
				if count := questionCount(); sentCount < count {
					t.Fatalf("round %d, client %d: %d questions for %d packets", round, index, count, sentCount)
				}
			}
		}
		// a noted client asks nothing
		asked := questionCount()
		<-startUnreachableProviderReturn(t, provider, goneIds[len(goneIds)-1])
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if count := questionCount(); count != asked {
			t.Errorf("the exit asks on after the senders gave up: %d questions, then %d", asked, count)
		}
		if asked < len(goneIds) {
			t.Fatalf("premise: %d questions for %d gone clients", asked, len(goneIds))
		}
		if want := natProviderSourceLimit + int(provider.ForgottenSourceCount()); asked != want {
			t.Errorf("%d questions for %d notes, want one for each", asked, want)
		}
		if staying.ctx.Err() != nil || replaced.Load() != 0 {
			t.Error("the gone clients ended the connections of one that stays")
		}
	})
}

// The verdict comes while the exit already ends the client's connections, as it
// does for a client it can't reach. When that note is given up too, the NAT has
// nothing left of the client and takes it again, before the exit does.
func TestForgottenClientLeavesNothingInTheNat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider, replaced := newSourcePlaceProvider(t, NewTransferMemoryBudget(mib(2)))
		sourceId := NewId()
		nat := observeUnreachableSourceNat(t, provider.localUserNat, sourceId)
		var takenBeforeTheNat atomic.Bool
		t.Cleanup(provider.localUserNat.addSourceRetirementCallback(func(candidateId Id, retired bool) []<-chan struct{} {
			if candidateId == sourceId && !retired && !sourceIsRefused(provider, sourceId) {
				takenBeforeTheNat.Store(true)
			}
			return nil
		}))
		lifecycle := provider.acquireSourceLifecycle(sourceId)
		if lifecycle == nil {
			t.Fatal("premise: the exit takes no client")
		}
		provider.releaseUnreachableSource(sourceId, lifecycle)
		provider.releaseSourceLifecycle(sourceId, lifecycle)
		synctest.Wait()
		if !closedProviderTestChannel(nat.retired) {
			t.Fatal("premise: the exit isn't ending the client's connections")
		}
		provider.contractStatus(providerSourceReliabilityStatus(sourceId))
		synctest.Wait()
		nat.finishFlow()
		synctest.Wait()
		if closedProviderTestChannel(nat.readmitted) {
			t.Error("the NAT takes a client that is noted as gone")
		}
		requireOnlyNotesOf(t, provider, []Id{sourceId})

		goneIds := noteGoneClients(t, provider, natProviderSourceLimit)
		if !closedProviderTestChannel(nat.readmitted) {
			t.Error("the exit forgot the client, and the NAT still refuses it")
		}
		requireOnlyNotesOf(t, provider, goneIds)
		if takenBeforeTheNat.Load() {
			t.Error("the exit takes the client while the NAT still refuses it")
		}
		if sourceIsRefused(provider, sourceId) {
			t.Error("the exit still refuses the client it forgot")
		}
		if replaced.Load() != 0 {
			t.Error("the exit is to be replaced though its gone clients are cleaned up")
		}
	})
}

// An owner gives up one client and keeps its others, and a client that another
// owner refuses too stays refused.
func TestNatOwnerGivesUpOneSource(t *testing.T) {
	nat := newNatProviderMemoryNat(t, NewTransferMemoryBudget(mib(2)))
	var readmittedIds []Id
	unsubscribe := nat.addSourceRetirementCallback(func(sourceId Id, retired bool) []<-chan struct{} {
		if !retired {
			readmittedIds = append(readmittedIds, sourceId)
		}
		return nil
	})
	defer unsubscribe()
	ownId, sharedId, keptId := NewId(), NewId(), NewId()
	owner, otherOwner := nat.newSourceRetirementOwner(), nat.newSourceRetirementOwner()
	for _, sourceId := range []Id{ownId, sharedId, keptId} {
		nat.retireSourceForOwner(owner, sourceId)
	}
	nat.retireSourceForOwner(otherOwner, sharedId)

	for range 2 {
		nat.releaseSourceRetirement(owner, ownId)
		nat.releaseSourceRetirement(owner, sharedId)
		nat.releaseSourceRetirement(owner, NewId())
	}
	if len(readmittedIds) != 1 || readmittedIds[0] != ownId {
		t.Errorf("%d clients are taken again, want the owner's own one", len(readmittedIds))
	}
	nat.releaseSourceRetirementOwner(owner)
	if len(readmittedIds) != 2 || readmittedIds[1] != keptId {
		t.Errorf("%d clients are taken again at the owner's end, want the one it kept too", len(readmittedIds))
	}
	nat.releaseSourceRetirement(otherOwner, sharedId)
	if len(readmittedIds) != 3 || readmittedIds[2] != sharedId {
		t.Errorf("%d clients are taken again, want the shared one too", len(readmittedIds))
	}
	nat.releaseSourceRetirementOwner(otherOwner)
	if len(readmittedIds) != 3 || len(nat.sourceRetirementSourceIds) != 0 || len(nat.sourceRetirementOwnerIds) != 0 {
		t.Error("the NAT keeps something of clients and owners that are gone")
	}
}
