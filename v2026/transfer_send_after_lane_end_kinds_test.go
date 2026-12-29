// The rule of transfer_send_after_lane_end_test.go for the messages it does not
// send. A lane that gives up tells the sender of a message group, of a single
// message, and of a message that waits behind the one without a contract in
// three different places, and each has to come after the lane's end.
package connect

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026/protocol"
)

// A sender that sends again as it is told of the failure gets the whole wait of a
// new message and its request schedule, whatever kind of message failed.
func TestMessageSentAsItsLaneFailsAnyKindGetsItsOwnWait(t *testing.T) {
	send := func(t *testing.T, client *Client, destinationId Id, group bool, told func(error), opts ...any) {
		t.Helper()
		frame := RequireToFrameWithDefaultProtocolVersion(&protocol.SimpleMessage{Content: "lane end"})
		var success bool
		var err error
		if group {
			success, err = client.sendGroupWithTimeoutDetailed([]*protocol.Frame{frame}, destinationId, told, -1, opts...)
		} else {
			success, err = client.SendWithTimeoutDetailed(frame, destinationId, told, -1, opts...)
		}
		if !success || err != nil {
			MessagePoolReturn(frame.MessageBytes)
			t.Fatalf("the send must enqueue: %t, %v", success, err)
		}
	}
	tests := []struct {
		name string
		// queues what the lane holds; one message's sender is `told`
		queue func(t *testing.T, client *Client, destinationId Id, told func(error))
	}{
		{
			name: "without acknowledgement",
			queue: func(t *testing.T, client *Client, destinationId Id, told func(error)) {
				send(t, client, destinationId, false, told, NoAck())
			},
		},
		{
			name: "group",
			queue: func(t *testing.T, client *Client, destinationId Id, told func(error)) {
				send(t, client, destinationId, true, told)
			},
		},
		{
			name: "group without acknowledgement",
			queue: func(t *testing.T, client *Client, destinationId Id, told func(error)) {
				send(t, client, destinationId, true, told, NoAck())
			},
		},
		{
			name: "behind the message without a contract",
			queue: func(t *testing.T, client *Client, destinationId Id, told func(error)) {
				send(t, client, destinationId, false, func(error) {})
				send(t, client, destinationId, false, told)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			GetMessagePoolAggregateStats()
			resetBackendDegraded()
			defer resetBackendDegraded()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				oob := &contractRetryOob{clientId: NewId(), answer: func(int) contractRetryAnswer { return contractRetryRefuse }}
				settings := laneEndTestSettings()
				// the lane starts once it holds everything queued
				run := make(chan struct{})
				settings.SendBufferSettings.beforeRunSendSequenceForTest = func(sendSequenceId) { <-run }
				client := newContractRetryTestClient(t, oob, settings)
				destinationId := NewId()
				first, second := &laneEndSender{start: start}, &laneEndSender{start: start}
				secondTold := make(chan struct{}, 2)
				test.queue(t, client, destinationId, func(err error) {
					first.told(err)
					sendLaneEndMessage(t, client, destinationId, func(err error) {
						second.told(err)
						secondTold <- struct{}{}
					})
					// until the next lane, if there is one, waits for its contract
					synctest.Wait()
				})
				close(run)
				<-secondTold
				synctest.Wait()
				first.requireFailures(t, "the first message", 30*time.Second)
				second.requireFailures(t, "the message sent as the lane gave up", 60*time.Second)
				requireContractRetryOffsets(t, "both messages", oob.requestOffsets(destinationId, start),
					laneEndRequestTimes(60*time.Second, 0, 30*time.Second))
			})
		})
	}
}
