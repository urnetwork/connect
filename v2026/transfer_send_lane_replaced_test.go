package connect

import (
	"testing"
	"testing/synctest"
	"time"
)

// The lanes opened beside a lane zero end with it when a sender finds it ended and
// replaces it before it has closed. The next lane zero did not open them, and they
// would stay open beside it, and cost their memory, until they are idle.
func TestLanesBesideAReplacedLaneEndWithIt(t *testing.T) {
	GetMessagePoolAggregateStats()
	resetBackendDegraded()
	defer resetBackendDegraded()
	synctest.Test(t, func(t *testing.T) {
		oob := &contractRetryOob{clientId: NewId(), answer: func(int) contractRetryAnswer { return contractRetryRefuse }}
		client := newContractRetryTestClient(t, oob, laneEndTestSettings())
		destinationId := NewId()
		sender := &laneEndSender{start: time.Now()}
		sendLaneEndMessage(t, client, destinationId, sender.told)
		synctest.Wait()
		laneZero, dataLane := openDataLane(t, client, destinationId)

		// what a sender does whose message the lane refused as ended
		id := sendSequenceId{Destination: destinationId}
		if sequence := client.sendBuffer.lookupSendSequence(id, laneZero); sequence != nil {
			t.Fatal("the ended lane is still there")
		}
		sendLaneEndMessage(t, client, destinationId, sender.told)
		synctest.Wait()
		requireSequenceRunning(t, laneZero.done, false)
		if next := client.sendBuffer.lookupSendSequence(id, nil); next == nil || next == laneZero {
			t.Fatal("no lane took the place of the ended one")
		}
		select {
		case <-dataLane.done:
		default:
			t.Error("the lane beside it stayed open")
		}
	})
}
