package connect

import "sync/atomic"

// What every receive sequence of the process counts, for a service that hosts
// clients without their logs. Each client counts its own as well
// (Client.ReceiveStats).
var receiveSequenceGapTimeoutCount atomic.Uint64
var receiveSequenceImmediateInOrderCount atomic.Uint64

// ReceiveSequenceCounts are the process's totals since it started.
type ReceiveSequenceCounts struct {
	// receive sequences a hole older than its gap timeout ended
	GapTimeoutCount uint64
	// Packs sent for early delivery that found no room for it and were received
	// in order (ReceiveSequence.receiveImmediateInOrder)
	ImmediateInOrderCount uint64
}

func GetReceiveSequenceCounts() ReceiveSequenceCounts {
	return ReceiveSequenceCounts{
		GapTimeoutCount:       receiveSequenceGapTimeoutCount.Load(),
		ImmediateInOrderCount: receiveSequenceImmediateInOrderCount.Load(),
	}
}

func (self *Client) countReceiveGapTimeout() {
	self.receiveGapTimeoutCount.Add(1)
	receiveSequenceGapTimeoutCount.Add(1)
}

func (self *Client) countReceiveImmediateInOrder() {
	self.receiveImmediateInOrderCount.Add(1)
	receiveSequenceImmediateInOrderCount.Add(1)
}
