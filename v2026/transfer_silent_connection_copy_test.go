// A sender with two connections of the same kind, one of which stops carrying
// anything without being closed, as when a phone changes its network. What was
// under way on it is written again after a while. A real sender and receiver in
// simulated time; the test carries every frame of both connections.
package connect

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

type twoConnectionFixture struct {
	*fifoRepairRoundFixture
	second Route
	// the messages written since the last look, on the silent connection and on
	// the other one
	silent, carried []uint64
	// the next frame of the message keep doesn't get lost, but stays in kept
	keep uint64
	kept *windowRoundFrame
}

func newTwoConnectionFixture(t *testing.T) *twoConnectionFixture {
	t.Helper()
	return &twoConnectionFixture{fifoRepairRoundFixture: newFifoRepairRoundFixture(t), second: make(Route, 128)}
}

// The second connection joins the first.
func (self *twoConnectionFixture) join() Transport {
	self.t.Helper()
	transport := newPrivateH1PeerGateway(self.receiver.ClientId(), TransportTypeH1)
	self.sender.RouteManager().UpdateTransportWithProperties(transport, []Route{self.second}, TransferCarrierProperties{MaxMessageByteCount: int(kib(16))})
	return transport
}

// Lets the time pass. The first connection loses all that it takes, the second
// brings it at once, and so do the answers.
func (self *twoConnectionFixture) pass(duration time.Duration) {
	self.t.Helper()
	self.silent, self.carried = nil, nil
	for end := time.Now().Add(duration); ; time.Sleep(5 * time.Millisecond) {
		synctest.Wait()
		for len(self.senderOut) != 0 {
			frame := self.take(self.senderOut)
			if frame.pack != nil && len(frame.pack.Frames) != 0 {
				self.silent = append(self.silent, frame.pack.SequenceNumber)
			}
			if frame.pack != nil && self.keep != 0 && frame.pack.SequenceNumber == self.keep {
				self.keep, self.kept = 0, frame
			} else {
				self.drop(frame)
			}
			synctest.Wait()
		}
		for len(self.second) != 0 {
			frame := self.take(self.second)
			if frame.pack != nil && len(frame.pack.Frames) != 0 {
				self.carried = append(self.carried, frame.pack.SequenceNumber)
			}
			self.forward(frame, self.receiverIn)
		}
		self.carryAnswers(nil)
		if !time.Now().Before(end) {
			return
		}
	}
}

func (self *twoConnectionFixture) end(transport Transport) {
	self.t.Helper()
	self.sender.RouteManager().RemoveTransport(transport)
	self.pass(0)
}

// Lets the time pass until each of the messages has been written again twice, so
// at least once by its timer, on the only connection there is.
func (self *twoConnectionFixture) passCopies(numbers []uint64) {
	self.t.Helper()
	copies := map[uint64]int{}
	for begun := time.Now(); time.Since(begun) < 30*time.Second; {
		self.pass(50 * time.Millisecond)
		for _, number := range self.silent {
			copies[number]++
		}
		if !slices.ContainsFunc(numbers, func(number uint64) bool { return copies[number] < 2 }) {
			return
		}
	}
	self.t.Fatalf("premise: the messages from %d were written again %v times before the second connection joined", numbers[0], copies)
}

// The connection answers until it goes silent: the first message arrives, and its
// answer comes when the others have been written. All of those are lost, and
// their copies too, until the second connection joins. The next copy of each goes
// out on the one that carries.
func TestCopyLeavesTheConnectionThatIsSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const count = 24
		fixture := newTwoConnectionFixture(t)
		fixture.flight(1+count, func(index int) bool { return index != 0 })
		lost := fixture.numbers(1, count)
		fixture.passCopies(lost)
		if fixture.ackedCount != 3+1 {
			t.Fatalf("premise: %d messages are acknowledged, not the first alone", fixture.ackedCount-3)
		}
		transport := fixture.join()
		fixture.pass(20 * time.Second)
		if len(fixture.silent) != 0 {
			t.Errorf("the messages %v were written again on the silent connection (the first lost one is %d)", fixture.silent, lost[0])
		}
		if slices.Sort(fixture.carried); !slices.Equal(fixture.carried, lost) {
			t.Errorf("the other connection took the messages %v; want each of the %d from %d once", fixture.carried, count, lost[0])
		}
		fixture.requireComplete(1 + count)
		fixture.end(transport)
	})
}

// The first connection brings one of the copies and answers it, after all the
// messages were written on it for the last time. So it isn't silent, and gets a
// part of the next copies as before.
func TestCopyMayTakeAConnectionThatAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const count = 24
		fixture := newTwoConnectionFixture(t)
		fixture.flight(count+1, func(int) bool { return true })
		fixture.keep = fixture.first + count
		fixture.passCopies(fixture.numbers(0, count+1))
		transport := fixture.join()
		fixture.forward(fixture.kept, fixture.receiverIn)
		time.Sleep(fifoRepairRoundTrip / 2)
		fixture.pass(20 * time.Second)
		if len(fixture.silent) == 0 {
			t.Errorf("all the next copies left the connection that had answered (the other one took the messages %v)", fixture.carried)
		}
		fixture.requireComplete(count + 1)
		fixture.end(transport)
	})
}

// The silent connection changes places with the last one of its kind. Where the
// other kinds stand in the order stays as it is, and so does the order that was
// given, which other writers may be reading.
func TestSilentConnectionGoesBehindItsOwnKind(t *testing.T) {
	first, second, third, other := make(Route), make(Route), make(Route), make(Route)
	names := map[Route]string{first: "1", second: "2", third: "3", other: "o"}
	snapshot := &routeSnapshot{routeTransportTypes: map[Route]TransportType{
		first: TransportTypeH1, second: TransportTypeH1, third: TransportTypeH1, other: TransportTypeH3,
	}}
	name := func(routes []Route) string {
		text := ""
		for _, route := range routes {
			text += names[route]
		}
		return text
	}
	for _, row := range []struct {
		routes []Route
		silent Route
		want   string
	}{
		{[]Route{first}, first, "1"},
		{[]Route{first, second}, first, "21"},
		{[]Route{second, first}, first, "21"},
		{[]Route{first, second, third}, first, "321"},
		{[]Route{first, second, third}, second, "132"},
		{[]Route{first, other}, first, "1o"},
		{[]Route{other, first}, other, "o1"},
		{[]Route{first, other, second}, first, "2o1"},
		{[]Route{first, second, other}, first, "21o"},
		{[]Route{other, first, second}, first, "o21"},
		{[]Route{second, other}, first, "2o"},
	} {
		given := name(row.routes)
		if got := name(snapshot.silentRouteBehindItsKind(row.routes, row.silent)); got != row.want {
			t.Errorf("%s with %s silent: %s; want %s", given, names[row.silent], got, row.want)
		}
		if after := name(row.routes); after != given {
			t.Errorf("%s with %s silent: the order that was given became %s", given, names[row.silent], after)
		}
	}
}
