package connect

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/protocol"
)

// An app uploads and downloads at once through a phone that shares its connection. The
// upload goes on: whatever arrives is taken when it does, also while much of the upload is
// still on its way, and none of it has to come again.
func TestUploadGoesOnBesideOnesOwnDownloadThroughAPhone(t *testing.T) {
	GetMessagePoolAggregateStats()
	assertMessagePoolOwnership(t)
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(mib(4))
		t.Cleanup(func() {
			assertRetainedBudgetBalance(t, budget)
		})
		fixture := newImmediateFullFixture(t, immediateFullExactBudget(budget), func(receive *ReceiveBufferSettings) {
			// as on a phone
			receive.SequenceBufferSize, receive.H1SequenceBufferSize = 21, 84
		})
		fixture.toProvider = true
		const uploadCount, answerCount, payloadByteCount = 48, 4, 1240
		// the fixture counts the upload's packets behind the answers to the download
		uploaded := uploadCount * answerCount
		fixture.frameFactory = func(byteCount int) *protocol.Frame {
			packet := MessagePoolCopy(ipOosTcpPacketSequence(reliableDeliveryTestPath(4), tcpFlagAck,
				uint32(immediateFullFirstTcpSequence+uploaded), make([]byte, byteCount)))
			uploaded++
			frame, err := ipPacketToProviderFrame(packet, DefaultProtocolVersion)
			if err != nil {
				t.Fatal(err)
			}
			return frame
		}

		uploads := []*windowRoundFrame{}
		for range uploadCount {
			uploads = append(uploads, fixture.write(payloadByteCount))
			for range answerCount {
				fixture.forward(fixture.control(), fixture.receiverIn)
				fixture.forwardAcks()
			}
		}
		// each arrives once: a copy that the sender makes is never carried
		for index, upload := range uploads {
			fixture.forward(upload, fixture.receiverIn)
			fixture.forwardAcks()
			next := upload.pack.SequenceNumber + 1 + answerCount
			if receiver := fixture.receiveSequence(); receiver.nextSequenceNumber != next {
				t.Fatalf("the upload did not go on after %d of %d packets: next is %d, want %d", index+1, uploadCount, receiver.nextSequenceNumber, next)
			}
		}
		fixture.assertAllOnce()
		for index := uploadCount * answerCount; index < uploaded; index++ {
			if fixture.deliveries[index] != 1 {
				t.Errorf("a packet of the upload was delivered %d times, want once", fixture.deliveries[index])
			}
		}
	})
}

// What a client took at an exit is counted, and given back: its messages when it has gone,
// and the record of what it was delivered when another client needs the place or the exit
// ends. A client that comes back counts once.
func TestExitGivesBackWhatItsClientsTook(t *testing.T) {
	GetMessagePoolAggregateStats()
	for _, clientsLeave := range []bool{true, false} {
		t.Run(map[bool]string{true: "after they have left", false: "while they are there"}[clientsLeave], func(t *testing.T) {
			assertMessagePoolOwnership(t)
			synctest.Test(t, func(t *testing.T) {
				budget := NewTransferMemoryBudget(mib(4))
				settings := DefaultClientSettings()
				immediateFullExactBudget(budget)(settings.ReceiveBufferSettings)
				settings.ReceiveBufferSettings.ImmediateHistoryMaxCount = 2
				settings.EncryptionSettings.Mode = EncryptionModeOff
				settings.Log = NewNoopLogger()
				fixture := newMemoryBoundIosImmediateFixture(t, settings)
				send := func(client Id, sequenceId Id, number uint64, early bool) {
					t.Helper()
					fixture.write(client, &protocol.Pack{
						MessageId:          immediateMessageId(client, sequenceId, number).Bytes(),
						SequenceId:         sequenceId.Bytes(),
						SequenceNumber:     number,
						Head:               number == 0,
						Frames:             []*protocol.Frame{fixture.frame},
						DeliverImmediately: early,
					})
				}
				leave := func() {
					time.Sleep(2*settings.ReceiveBufferSettings.IdleTimeout + time.Second)
					synctest.Wait()
					fixture.drain()
				}
				// what the exit counts for itself once somebody was there
				client := NewId()
				fixture.client.ContractManager().AddNoContractPeer(client)
				send(client, NewId(), 0, false)
				leave()
				before := budget.HeldByteCount()

				// a client that leaves while some of its messages are still on their way
				offer := func(client Id, messageCount int, recordCount int) {
					t.Helper()
					fixture.client.ContractManager().AddNoContractPeer(client)
					sequenceId := NewId()
					for index := range uint64(messageCount) {
						send(client, sequenceId, 2*index, index != 0 && index%2 == 0)
					}
					if budget.UsedByteCount() == 0 {
						t.Error("the messages that wait for an earlier one are not counted")
					}
					if !clientsLeave {
						return
					}
					leave()
					if used := budget.UsedByteCount(); used != 0 {
						t.Errorf("%d bytes are still used after the client has gone", used)
					}
					count, _, byteCount := fixture.immediateHistories()
					if counted := budget.HeldByteCount() - before; count != recordCount || byteCount == 0 || counted != ByteCount(byteCount) {
						t.Errorf("%d bytes are counted for %d clients, want %d for %d", counted, count, byteCount, recordCount)
					}
				}
				offer(client, 60, 1)
				offer(client, 100, 1)
				offer(NewId(), 10, 2)
				// takes the place of those that have gone
				offer(NewId(), 20, 1)

				if err := fixture.client.CloseAndWait(fixture.t.Context()); err != nil {
					t.Fatal(err)
				}
				counted, uncounted := budget.CountedCounts()
				if held := budget.HeldByteCount(); held != 0 || counted == 0 || counted != uncounted {
					t.Errorf("%d bytes are still held after the exit has ended: %d counted, %d given back", held, counted, uncounted)
				}
				assertRetainedBudgetBalance(t, budget)
			})
		})
	}
}
