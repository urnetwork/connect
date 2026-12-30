package connect

import (
	"testing"
	"time"
)

// The refusals of a move are counted beside the answer, and never read as one.
func TestFlowAnswerKeepsItsRefusalsApart(t *testing.T) {
	for _, c := range []struct {
		name          string
		steps         func(answer *flowAnswer)
		answered      bool
		byCurrentExit bool
		refusalCount  int
	}{
		{name: "new", steps: func(answer *flowAnswer) {}},
		{name: "answered", steps: func(answer *flowAnswer) { answer.markCurrentExit() }, answered: true, byCurrentExit: true},
		{name: "moved", steps: func(answer *flowAnswer) { answer.Store(true); answer.move() }, answered: true},
		{name: "moved before an answer", steps: func(answer *flowAnswer) { answer.move() }},
		{name: "refused twice before an answer", steps: func(answer *flowAnswer) { answer.addRefusal(); answer.addRefusal() }, refusalCount: 2},
		{name: "refused twice after a move", steps: func(answer *flowAnswer) {
			answer.Store(true)
			for range 2 {
				answer.move()
				answer.addRefusal()
			}
		}, answered: true, refusalCount: 2},
		{name: "answered after two refusals", steps: func(answer *flowAnswer) {
			answer.Store(true)
			answer.move()
			answer.addRefusal()
			answer.addRefusal()
			answer.markCurrentExit()
		}, answered: true, byCurrentExit: true},
		{name: "a new move", steps: func(answer *flowAnswer) {
			answer.Store(true)
			answer.move()
			answer.addRefusal()
			answer.forgetRefusals()
		}, answered: true},
		{name: "a new connection", steps: func(answer *flowAnswer) {
			answer.Store(true)
			answer.move()
			answer.addRefusal()
			answer.Store(false)
		}},
	} {
		answer := &flowAnswer{}
		c.steps(answer)
		if answer.Load() != c.answered || answer.byCurrentExit() != c.byCurrentExit || answer.refusalCount() != c.refusalCount {
			t.Errorf("%s: answered %v, by the exit that has it %v, refused %d times, want %v, %v, %d",
				c.name, answer.Load(), answer.byCurrentExit(), answer.refusalCount(), c.answered, c.byCurrentExit, c.refusalCount)
		}
		if first := answer.markCurrentExit(); first == c.byCurrentExit {
			t.Errorf("%s: the next answer is the exit's first: %v", c.name, first)
		}
	}
}

// A group moves to an exit that is not known to refuse one of its destinations if
// there is one, else to the one whose refusal is the oldest.
func TestRebindSortsTheExitsThatRefuseADestinationLast(t *testing.T) {
	parent := &RemoteUserNatMultiClient{destinationServiceFailures: map[destinationServiceFailureKey]destinationServiceFailure{}}
	now := time.Now()
	recent, old, expired, unknown := &multiClientChannel{}, &multiClientChannel{}, &multiClientChannel{}, &multiClientChannel{}
	updates := []*multiClientChannelUpdate{}
	for index := range 2 {
		updates = append(updates, &multiClientChannelUpdate{ipPath: reraceUdpFlow(4, index, 40001)})
	}
	for client, ago := range map[*multiClientChannel]time.Duration{
		recent: time.Minute, old: 2 * time.Minute, expired: destinationServiceFailureTtl,
	} {
		// of the second destination
		key, _ := destinationServiceFailureKeyFor(updates[1].ipPath, client)
		parent.destinationServiceFailures[key] = destinationServiceFailure{time: now.Add(-ago), count: 1}
	}
	candidates := []*multiClientChannel{recent, old, expired, unknown}
	parent.sortRebindCandidatesWithLock(candidates, updates, now)
	for index, want := range []*multiClientChannel{expired, unknown, old, recent} {
		if candidates[index] != want {
			t.Errorf("the exit at place %d is not the expected one", index)
		}
	}
}
