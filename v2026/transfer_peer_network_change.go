// A destination's network change notice as loss evidence for the Packs a send
// sequence wrote toward it before the change.
//
// A device hands over: its old network's connections end with what is on
// them, and its carriers re-dial on the new network. Its own sequences see the
// change (carrier change recovery), but a peer sending to it does not: the
// peer's carriers are fine, and the Packs it wrote toward the device during
// the outage are lost beyond them. Once the device is back, the gap recovery
// needs three later deliveries to prove such a Pack lost
// (SendBufferSettings.SelectiveAckGapThreshold), the reordering allowance of a
// path that still carries it. With fewer, as when the device's next request
// is answered with one or two Packs, the lost Pack waited for a resend timer
// that backed off through the outage: up to the 8 s resend interval after
// the device was back, more than a handover's recovery budget allows on a
// poor LTE link (TestCellularHandoverRecoversAProviderPackTheOutageLost).
//
// The device's network quality notification (transfer_network_quality.go) is
// the change's notice, and it reaches the peer once the device is back. A Pack
// first written before the notice arrived went toward the device's old path,
// which the handover took down with what was on it. It is not late behind a
// Pack the device has since acknowledged; it is lost, and one later delivery
// proves it (SendBufferSettings.PeerNetworkChangeGapThreshold). A notice does
// not tell a handover from a change of signal, so the rule takes each one as
// a change; a Pack it misjudges costs the one write the gap recovery gives
// any proven hole.
//
// The notice changes only what proves a Pack lost. Recovery is still the gap
// recovery's, one immediate write per item inside its burst bound: a notice
// alone writes nothing, only a Pack that a later delivery left unacknowledged
// is written again, and a deep window recovers at the pace the gap recovery
// already sets.
package connect

import "time"

// Records the destination's network change notice that arrived at `at`. The
// latest notice wins.
func (self *SendSequence) notePeerNetworkChange(at time.Time) {
	atNanos := at.UnixNano()
	for {
		current := self.peerNetworkChangeNanos.Load()
		if atNanos <= current || self.peerNetworkChangeNanos.CompareAndSwap(current, atNanos) {
			return
		}
	}
}

// The later selective acknowledgements that prove item lost: `threshold`, or
// PeerNetworkChangeGapThreshold when item was first written before the
// destination's latest network change notice. Called by the send worker.
func (self *SendSequence) selectiveAckGapThresholdFor(item *sendItem, threshold int) int {
	peerThreshold := self.sendBufferSettings.PeerNetworkChangeGapThreshold
	if peerThreshold <= 0 || threshold <= peerThreshold {
		return threshold
	}
	noticeNanos := self.peerNetworkChangeNanos.Load()
	if noticeNanos == 0 || noticeNanos <= item.sendTime.UnixNano() {
		return threshold
	}
	return peerThreshold
}
