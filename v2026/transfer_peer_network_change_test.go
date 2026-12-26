package connect

// transfer_peer_network_change_test.go -- the scoreboard's side of a
// destination's network change notice (transfer_peer_network_change.go). The
// end to end case is TestCellularHandoverRecoversAProviderPackTheOutageLost.

import (
	"testing"
	"time"
)

// One later delivery proves a Pack lost when the Pack was first written
// before the destination's network change notice, and only then: a Pack
// written after the notice, or with no notice at all, keeps the three later
// deliveries of the reordering allowance, and a zero threshold setting turns
// the rule off. The proven Pack is the gap recovery's, written at once and
// once.
func TestPeerNetworkChangeProvesAnEarlierPackLostByOneLaterDelivery(t *testing.T) {
	sendTime := time.Unix(1_700_000_000, 0)
	currentTime := sendTime.Add(3 * time.Second)
	cases := []struct {
		name   string
		notice bool
		// when the notice arrived, from the Packs' first write
		noticeOffset time.Duration
		// the PeerNetworkChangeGapThreshold setting
		threshold int
		recovered bool
	}{
		{name: "notice after the hole was written", notice: true, noticeOffset: time.Second, threshold: 1, recovered: true},
		{name: "notice before the hole was written", notice: true, noticeOffset: -time.Second, threshold: 1, recovered: false},
		{name: "no notice", notice: false, threshold: 1, recovered: false},
		{name: "notice, rule off", notice: true, noticeOffset: time.Second, threshold: 0, recovered: false},
	}
	for _, c := range cases {
		sequence, items := newSelectiveAckRecoveryTestSequence(3, sendTime)
		sequence.sendBufferSettings.PeerNetworkChangeGapThreshold = c.threshold
		if c.notice {
			sequence.notePeerNetworkChange(sendTime.Add(c.noticeOffset))
		}
		// the one Pack the destination answered after the hole
		items[1].selectiveAcked = true
		originalResendTime := items[0].resendTime

		sequence.scheduleSelectiveAckRecovery(currentTime)

		hole := items[0]
		if c.recovered {
			if hole.resendTime != currentTime || hole.recoveryKind != sendRecoverySelectiveGap || !hole.selectiveGapRecovered {
				t.Errorf("%s: the hole waits until %s as %d, want the gap recovery's write at %s", c.name, hole.resendTime, hole.recoveryKind, currentTime)
			}
			// once: a later snapshot with the same evidence writes nothing more
			sequence.resendQueue.RemoveByMessageId(hole.messageId)
			hole.recoveryKind = sendRecoveryNone
			hole.resendTime = currentTime.Add(2 * time.Second)
			sequence.resendQueue.Add(hole)
			sequence.scheduleSelectiveAckRecovery(currentTime.Add(time.Second))
			if hole.resendTime != currentTime.Add(2*time.Second) || hole.recoveryKind != sendRecoveryNone {
				t.Errorf("%s: the same evidence recovered the hole twice", c.name)
			}
		} else if hole.resendTime != originalResendTime || hole.recoveryKind != sendRecoveryNone || hole.selectiveGapRecovered {
			t.Errorf("%s: one later delivery recovered the hole", c.name)
		}
		// the Pack after the answered one is not a hole yet
		if items[2].recoveryKind != sendRecoveryNone {
			t.Errorf("%s: the Pack written after the answered one was recovered", c.name)
		}
	}
}
