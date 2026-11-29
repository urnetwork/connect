package connect

import "testing"

func TestNativeRaceAheadOfGapWinnerAllowsConnectedResetProof(t *testing.T) {
	providerId := NewId()
	winner := &multiClientChannel{
		args: &multiClientChannelArgs{Destination: RequireMultiHopId(providerId)},
	}
	const isn = 55
	update := &multiClientChannelUpdate{
		dialFailedSynSeen: true,
		dialFailedSyn:     isn,
		race: &multiClientChannelUpdateRace{
			clientStates: map[*multiClientChannel]*multiClientChannelRaceClientState{
				winner: {collapseControl: tcpCandidateControlState{synSeen: true, synOrder: 1, synNumber: isn}},
			},
		},
	}
	answer := &receivePacket{
		Source:     TransferPath{SourceId: providerId},
		generation: update,
		tcpControl: tcpControlObservation{
			valid: true, syn: true, ack: true, aheadOfGap: true, ackSequenceNumber: isn + 1,
		},
	}
	if !update.noteNativeOpeningRaceWinnerWithLock(winner, []*receivePacket{answer}) {
		t.Fatal("the exact selected SYN-ACK could not request proof from a connected losing provider")
	}

	answer.Source.SourceId = NewId()
	if update.noteNativeOpeningRaceWinnerWithLock(winner, []*receivePacket{answer}) {
		t.Fatal("a different provider authorized a proof request")
	}
	answer.Source.SourceId = providerId
	answer.tcpControl.ackSequenceNumber++
	if update.noteNativeOpeningRaceWinnerWithLock(winner, []*receivePacket{answer}) {
		t.Fatal("a reply for another SYN authorized a proof request")
	}
}
