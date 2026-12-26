// A connection that is moved to another exit leaves that exit when it refuses
// the connection: over a real multi client and in-process providers
// (newReraceHarness) in a synctest bubble.
package connect

import (
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// How many exits a moved connection asks before it ends.
const movedRefusalTestExitCount = 3

// One QUIC connection over several exits, each of which answers it until it is
// told to refuse.
type movedRefusalTest struct {
	*reraceHarness
	flow  *IpPath
	exits *movedRefusalTestExits
	// what the clients of every exit hold for their packets
	root *TransferMemoryBudget
	// the packets the test counts from (mark)
	markTime time.Time
}

// How each exit answers. Safe for concurrent use.
type movedRefusalTestExits struct {
	stateLock sync.Mutex
	refusing  map[string]bool
	silent    bool
	// this many exits more refuse from the first packet they get
	refuseNextCount int
	asked           map[string]bool
}

func (self *movedRefusalTestExits) answer(name string) reraceAnswer {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.asked[name] {
		self.asked[name] = true
		if 0 < self.refuseNextCount {
			self.refuseNextCount -= 1
			self.refusing[name] = true
		}
	}
	switch {
	case self.refusing[name]:
		return reraceSignal
	case self.silent:
		return reraceSilent
	default:
		return reraceAccept
	}
}

// From now on every exit that does not refuse keeps silent, or answers.
func (self *movedRefusalTestExits) setSilent(silent bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.silent = silent
}

// From now on the named exits refuse, and the others answer.
func (self *movedRefusalTestExits) refuse(names ...string) {
	self.refuseNext(0)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, name := range names {
		self.refusing[name] = true
	}
}

// From now on the next count exits that are asked refuse, and the others answer.
func (self *movedRefusalTestExits) refuseNext(count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refuseNextCount = count
	clear(self.refusing)
	clear(self.asked)
}

func newMovedRefusalTest(t *testing.T, version int, exitCount int, configure func(*MultiClientSettings)) *movedRefusalTest {
	t.Helper()
	f := &movedRefusalTest{
		flow:  reraceUdpFlow(version, 0, 40001),
		exits: &movedRefusalTestExits{refusing: map[string]bool{}, asked: map[string]bool{}},
		root:  NewTransferMemoryBudget(mib(32)),
	}
	// runs after the harness has closed every client
	t.Cleanup(func() {
		if held := f.root.HeldByteCount(); held != 0 {
			t.Errorf("the clients still hold %d bytes once they have closed", held)
		}
	})
	specs := []reraceExitSpec{}
	for _, name := range []string{"a", "b", "c", "d", "e"}[:exitCount] {
		specs = append(specs, reraceExitSpec{
			name:   name,
			answer: func(*IpPath) reraceAnswer { return f.exits.answer(name) },
			clientSettings: func(settings *ClientSettings) {
				settings.SendBufferSettings.ResendQueueBudget = NewTransferMemoryBudgetWithParent(mib(4), f.root)
			},
		})
	}
	f.reraceHarness = newReraceHarness(t, specs, configure)
	return f
}

// Runs one test in its bubble, with every packet's memory accounted for.
func runMovedRefusalTest(t *testing.T, test func(t *testing.T)) {
	t.Helper()
	assertMessagePoolOwnership(t)
	synctest.Test(t, test)
}

// Sends one packet of the connection.
func (self *movedRefusalTest) sendDatagram() bool {
	return self.send(ipOosUdpPacket(self.flow, []byte("datagram")))
}

// The exit that carries the connection, empty for none.
func (self *movedRefusalTest) carrier() string {
	return self.carrierOf(self.flow)
}

func (self *movedRefusalTest) carrierOf(flow *IpPath) string {
	client := self.boundTo(flow)
	if client == nil {
		return ""
	}
	for _, exit := range self.generator.exitList() {
		if exit.destination == client.Destination() {
			return exit.name
		}
	}
	return ""
}

// From here on no packet of a connection that waits for its new exit is kept, since
// the kept packets are at their limit.
func (self *movedRefusalTest) keepNoPackets() {
	self.multiClient.movedPacketsByteCount.Add(int64(movedPacketsMaxByteCount))
}

// Counts packets from here on.
func (self *movedRefusalTest) mark() {
	self.settle()
	// a packet of this instant is before the mark
	time.Sleep(time.Millisecond)
	self.markTime = time.Now()
}

// How many packets of the connection each exit has received since the mark.
func (self *movedRefusalTest) askedCounts() map[string]int {
	return self.askedCountsOf(self.flow)
}

func (self *movedRefusalTest) askedCountsOf(flow *IpPath) map[string]int {
	counts := map[string]int{}
	for _, exit := range self.generator.exitList() {
		for _, packet := range exit.received(flow) {
			if !packet.at.Before(self.markTime) {
				counts[exit.name] += 1
			}
		}
	}
	return counts
}

// How many answers and how many errors the app has received since the mark.
func (self *movedRefusalTest) appCounts() (answerCount int, errorCount int) {
	since := func(packets []reraceAppPacket) (count int) {
		for _, packet := range packets {
			if !packet.at.Before(self.markTime) {
				count += 1
			}
		}
		return count
	}
	errorCount = since(self.errorsDelivered(self.flow))
	return since(self.delivered(self.flow)) - errorCount, errorCount
}

// Opens the connection, and returns the exit that answered it.
func (self *movedRefusalTest) open() string {
	self.t.Helper()
	for range 10 {
		self.sendDatagram()
		if name := self.carrier(); name != "" && 0 < len(self.delivered(self.flow)) {
			return name
		}
		self.sleep(time.Second)
	}
	self.t.Fatal("premise: no exit carries the connection")
	return ""
}

// The connection's exit goes away, and the connection is moved to another one,
// which is returned.
func (self *movedRefusalTest) loseExit() string {
	self.t.Helper()
	first := self.removeExitOf(self.flow)
	if client := self.boundTo(self.flow); client == nil || client == first {
		self.t.Fatal("premise: the connection was not moved")
	}
	return self.carrier()
}

// Removes the exit that has the connection, as its window does once the exit's
// client has ended.
func (self *movedRefusalTest) removeExitOf(flow *IpPath) *multiClientChannel {
	self.t.Helper()
	client := self.boundTo(flow)
	if client == nil {
		self.t.Fatal("premise: no exit has the connection")
	}
	client.Cancel()
	self.multiClient.removeClient(client)
	self.settle()
	return client
}

// Moves the connection off its exit, which lives on and takes no new one, and
// returns the exit that has it then.
func (self *movedRefusalTest) leaveExit(cause string) string {
	self.t.Helper()
	former := self.boundTo(self.flow)
	former.setWarning(true, warnDraining)
	if rebound, _, _ := self.multiClient.migrateClientFlows(former, cause); rebound == 0 || self.boundTo(self.flow) == former {
		self.t.Fatalf("premise: the %s moved %d connections, want this one", cause, rebound)
	}
	return self.carrier()
}

// Moves the connection from its exit to one of the named ones, which are offered in
// this order, and returns the exit that has it then.
func (self *movedRefusalTest) moveAmong(names ...string) string {
	self.t.Helper()
	update, former := self.update(self.flow), self.boundTo(self.flow)
	candidates := []*multiClientChannel{}
	for _, name := range names {
		candidates = append(candidates, self.channel(name))
	}
	func() {
		self.multiClient.stateLock.Lock()
		defer self.multiClient.stateLock.Unlock()
		self.multiClient.rebindFlowsWithLock(former, []*multiClientChannelUpdate{update}, candidates)
		delete(self.multiClient.clientUpdates[former], update)
	}()
	if client := self.boundTo(self.flow); client == nil || client == former {
		self.t.Fatalf("premise: the connection is with %q, want one of %v", self.carrier(), names)
	}
	return self.carrier()
}

// The channels that count the connection as theirs.
func (self *movedRefusalTest) owners() []*multiClientChannel {
	update := self.update(self.flow)
	self.multiClient.stateLock.Lock()
	defer self.multiClient.stateLock.Unlock()
	owners := []*multiClientChannel{}
	for client, updates := range self.multiClient.clientUpdates {
		if updates[update] {
			owners = append(owners, client)
		}
	}
	return owners
}

// An exit goes away and its QUIC connection is moved to a second one, which
// refuses it. The packet that it refused reaches the third exit, or the app's next one
// if none could be kept, and the app hears nothing of the refusal.
func TestMovedConnectionLeavesTheExitThatRefusesIt(t *testing.T) {
	for _, version := range []int{4, 6} {
		for _, keeps := range []bool{true, false} {
			t.Run(map[int]string{4: "ipv4", 6: "ipv6"}[version]+map[bool]string{true: "/keeps its packet", false: "/keeps none"}[keeps], func(t *testing.T) {
				runMovedRefusalTest(t, func(t *testing.T) {
					f := newMovedRefusalTest(t, version, 3, nil)
					f.open()
					f.exits.refuseNext(1)
					second := f.loseExit()
					// the answer to the refused packet comes from the third exit
					wantAnswerCount := 2
					if !keeps {
						f.keepNoPackets()
						wantAnswerCount = 1
					}
					f.mark()

					f.sendDatagram()
					if counts := f.askedCounts(); counts[second] != 1 {
						t.Fatalf("premise: the exits were asked %v times, want %s once", counts, second)
					}
					third := f.carrier()
					if third == "" || third == second {
						t.Errorf("after %s refused the connection it is with %q, want another exit", second, third)
					}
					f.sleep(time.Second)
					f.sendDatagram()
					if counts := f.askedCounts(); counts[second] != 1 {
						t.Errorf("%s refused the connection and was asked %d times, want once", second, counts[second])
					}
					if answerCount, errorCount := f.appCounts(); answerCount != wantAnswerCount || errorCount != 0 {
						t.Errorf("the app received %d answers and %d errors, want %d and none", answerCount, errorCount, wantAnswerCount)
					}
					// one connection, counted by the exit that has it alone, and
					// recovered once
					if owners := f.owners(); len(owners) != 1 || owners[0] != f.boundTo(f.flow) || owners[0].flowCount() != 1 {
						t.Errorf("%d exits count the connection, want the one that has it, once", len(owners))
					}
					if metrics := f.metrics(); metrics.FlowsRebound != 1 || metrics.RebindsAccepted != 1 || metrics.FlowsReraced != 1 || metrics.FlowsLostToExit != 0 {
						t.Errorf("rebound %d, accepted %d, reraced %d, lost %d, want one connection recovered once after one refusal",
							metrics.FlowsRebound, metrics.RebindsAccepted, metrics.FlowsReraced, metrics.FlowsLostToExit)
					}
					// the refusal is no strike: the exit may carry everything else
					if count := f.channel(second).dialFailureCount(); count != 0 {
						t.Errorf("%s has %d strikes for a connection it was handed, want none", second, count)
					}
					if clients := []*multiClientChannel{f.channel(second)}; !f.multiClient.destinationServiceFailurePresent(clients, f.flow) {
						t.Errorf("the refusal of %s is not remembered for the destination", second)
					}
				})
			})
		}
	}
}

// Every exit refuses the moved connection. It asks three exits, each once, and
// then ends: the app hears once that the destination is unreachable, and no
// exit counts the connection any more. The next packet from the same port is a
// new connection, which an exit that accepts it carries. One packet of the app is
// enough for that, or one for each exit if none could be kept.
func TestMovedConnectionEndsAfterThreeRefusals(t *testing.T) {
	for _, packetCount := range []int{1, movedRefusalTestExitCount} {
		t.Run(map[bool]string{true: "keeps its packet", false: "keeps none"}[packetCount == 1], func(t *testing.T) {
			testMovedConnectionEndsAfterThreeRefusals(t, packetCount)
		})
	}
}

func testMovedConnectionEndsAfterThreeRefusals(t *testing.T, packetCount int) {
	t.Helper()
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 5, nil)
		f.open()
		f.exits.refuseNext(5)
		f.loseExit()
		moved := f.update(f.flow)
		f.waitForExits(5)
		if packetCount != 1 {
			f.keepNoPackets()
		}
		f.mark()

		for range packetCount {
			f.sendDatagram()
			f.sleep(time.Second)
		}
		counts := f.askedCounts()
		if len(counts) != movedRefusalTestExitCount {
			t.Errorf("the exits were asked %v times, want %d of them once", counts, movedRefusalTestExitCount)
		}
		for name, count := range counts {
			if count != 1 {
				t.Errorf("%s was asked %d times for one move, want once", name, count)
			}
		}
		if answerCount, errorCount := f.appCounts(); answerCount != 0 || errorCount != 1 {
			t.Errorf("the app received %d answers and %d errors, want one error", answerCount, errorCount)
		}
		if f.update(f.flow) == moved || !moved.IsDone() {
			t.Error("the connection that ended is still in the table")
		}
		if owners := f.owners(); len(owners) != 0 {
			t.Errorf("%d exits count the connection that ended", len(owners))
		}
		if metrics := f.metrics(); metrics.FlowsRebound != 1 || metrics.RebindsAccepted != 0 || metrics.FlowsLostToExit != 0 {
			t.Errorf("rebound %d, accepted %d, lost %d, want one connection moved and none recovered", metrics.FlowsRebound, metrics.RebindsAccepted, metrics.FlowsLostToExit)
		}

		f.exits.refuse()
		f.mark()
		f.sendDatagram()
		f.sleep(time.Second)
		if answerCount, errorCount := f.appCounts(); answerCount != 1 || errorCount != 0 {
			t.Errorf("the app received %d answers and %d errors for its next packet, want its answer", answerCount, errorCount)
		}
	})
}

// A move goes to an exit that is known to refuse the destination only when there is
// no other.
func TestMovedConnectionPrefersAnExitNotKnownToRefuse(t *testing.T) {
	for _, c := range []struct {
		name string
		// whether the connection moves with its site or alone
		grouped bool
	}{
		{name: "with its site", grouped: true},
		{name: "alone"},
	} {
		t.Run(c.name, func(t *testing.T) {
			runMovedRefusalTest(t, func(t *testing.T) {
				f := newMovedRefusalTest(t, 4, 3, nil)
				first := f.open()
				others := slices.DeleteFunc([]string{"a", "b", "c"}, func(name string) bool { return name == first })
				update := f.update(f.flow)
				func() {
					f.multiClient.stateLock.Lock()
					defer f.multiClient.stateLock.Unlock()
					if len(update.affinityIp4Paths) == 0 {
						t.Fatal("premise: the connection is of no site")
					}
					if !c.grouped {
						update.affinityIp4Paths = nil
					}
					f.multiClient.recordDestinationServiceFailureWithLock(f.channel(others[0]), f.flow)
				}()
				if second := f.moveAmong(others[0], others[1]); second != others[1] {
					t.Errorf("the connection moved to %s, which is known to refuse it, and not to %s", second, others[1])
				}
				f.moveAmong(first)
				if second := f.moveAmong(others[0]); second != others[0] {
					t.Errorf("the connection moved to %s, want the only other exit", second)
				}
			})
		})
	}
}

// The connections of one site move together, and stay together when the exit
// refuses them one after the other.
func TestMovedConnectionsOfASiteStayTogether(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 5, nil)
		first := f.open()
		// a site shares its exit once the exit is found healthy, seconds after its
		// first packets
		for range 5 {
			f.sleep(time.Second)
			f.sendDatagram()
		}
		if carrier := f.carrier(); carrier != first {
			t.Fatalf("premise: the connection went from %s to %q", first, carrier)
		}
		flows := []*IpPath{f.flow}
		for port := 40002; port < 40006; port += 1 {
			flow := reraceUdpFlow(4, 0, port)
			f.send(ipOosUdpPacket(flow, []byte("datagram")))
			if f.carrierOf(flow) != first {
				t.Fatalf("premise: the site's connections are with %s and %q", first, f.carrierOf(flow))
			}
			flows = append(flows, flow)
		}
		f.exits.refuseNext(1)
		second := f.loseExit()
		for _, flow := range flows {
			if f.carrierOf(flow) != second {
				t.Fatalf("premise: the site moved to %s and %q", second, f.carrierOf(flow))
			}
		}
		for _, flow := range flows {
			f.send(ipOosUdpPacket(flow, []byte("datagram")))
		}
		third := f.carrier()
		if third == "" || third == second {
			t.Fatalf("after %s refused the connection it is with %q, want another exit", second, third)
		}
		for _, flow := range flows {
			if carrier := f.carrierOf(flow); carrier != third {
				t.Errorf("the site's connections are with %s and %q, want one exit", third, carrier)
			}
		}
	})
}

// An exit that has answered the moved connection keeps it: a refusal that
// arrives later is of an attempt that is over.
func TestMovedConnectionStaysWithTheExitThatAnswered(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 3, nil)
		f.open()
		second := f.loseExit()
		f.mark()
		f.sendDatagram()
		if answerCount, _ := f.appCounts(); answerCount != 1 {
			t.Fatalf("premise: the app received %d answers from the second exit, want one", answerCount)
		}
		client := f.boundTo(f.flow)
		f.inject(second, reraceProviderSignal(t, f.flow))
		if f.boundTo(f.flow) != client {
			t.Errorf("a late refusal moved the connection from %s to %q", second, f.carrier())
		}
		if _, errorCount := f.appCounts(); errorCount != 0 {
			t.Errorf("the app received %d errors, want none", errorCount)
		}
	})
}

// A benched exit lives on, and its packets still reach the connection it gave
// away. They are no answer of the exit that has it now.
func TestMovedConnectionHeedsARefusalAfterItsFormerExitsPackets(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 3, nil)
		first := f.open()
		f.exits.refuseNext(1)
		second := f.leaveExit("bench")
		f.inject(first, ipOosUdpPacket(f.flow.Reverse(), []byte("late")))
		f.mark()
		f.sendDatagram()
		if counts := f.askedCounts(); counts[second] != 1 {
			t.Fatalf("premise: the exits were asked %v times, want %s once", counts, second)
		}
		if third := f.carrier(); third == "" || third == second {
			t.Errorf("after %s refused the connection it is with %q, want another exit", second, third)
		}
	})
}

// An error about the connection that is not the exit's refusal is no answer of the
// exit: its refusal still counts afterwards.
func TestMovedConnectionHeedsARefusalAfterAnotherError(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 3, nil)
		f.open()
		f.exits.refuseNext(1)
		second := f.loseExit()
		f.inject(second, reraceIcmpRetype(reraceProviderSignal(t, f.flow), 11, 0))
		if carrier := f.carrier(); carrier != second {
			t.Fatalf("premise: another error moved the connection from %s to %q", second, carrier)
		}
		f.sendDatagram()
		if third := f.carrier(); third == "" || third == second {
			t.Errorf("after %s refused the connection it is with %q, want another exit", second, third)
		}
	})
}

// A connection that is moved off an exit that lives on comes back to it only
// when no other exit is left.
func TestMovedConnectionReturnsToItsFormerExitLast(t *testing.T) {
	for _, c := range []struct {
		name         string
		refusalCount int
		returns      bool
	}{
		{name: "another exit is left", refusalCount: 1},
		{name: "no other exit is left", refusalCount: 2, returns: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			runMovedRefusalTest(t, func(t *testing.T) {
				f := newMovedRefusalTest(t, 4, 3, nil)
				first := f.open()
				others := slices.DeleteFunc([]string{"a", "b", "c"}, func(name string) bool { return name == first })
				former := f.boundTo(f.flow)
				second := f.leaveExit("drain")
				if c.refusalCount == 1 {
					f.exits.refuse(second)
				} else {
					f.exits.refuse(others...)
				}
				f.mark()
				for range c.refusalCount {
					f.sendDatagram()
				}
				if !c.returns && !former.isWarning() {
					t.Fatalf("premise: %s takes new connections again", first)
				}
				if carrier := f.carrier(); carrier == "" || carrier == second || (carrier == first) != c.returns {
					t.Errorf("after %d refusals the connection is with %q, and was with %s first", c.refusalCount, carrier, first)
				}
			})
		})
	}
}

// A moved connection that its new exit has not answered is still one that was
// answered: it is moved again when that exit goes away too, and an exit that
// keeps silent about it is not taken for one that failed a new connection.
func TestMovedConnectionStaysEstablishedBeforeItsNewExitAnswers(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 3, nil)
		f.open()
		f.exits.setSilent(true)
		f.loseExit()
		second := f.loseExit()
		update := f.update(f.flow)
		if update == nil || !update.receivedInbound.Load() {
			t.Fatal("the connection does not count as answered after two moves")
		}
		client := f.boundTo(f.flow)
		f.mark()
		for start := time.Now(); time.Since(start) < inferredDialFailureTimeout+2*time.Second; {
			f.sendDatagram()
			f.sleep(500 * time.Millisecond)
		}
		if f.boundTo(f.flow) != client || client.dialFailureCount() != 0 {
			t.Errorf("silence took the connection from %s to %q, with %d strikes", second, f.carrier(), client.dialFailureCount())
		}
		if _, errorCount := f.appCounts(); errorCount != 0 {
			t.Errorf("the app received %d errors, want none", errorCount)
		}
	})
}

// A connection whose placement is being renewed is left to that.
func TestMovedConnectionInTransitionIgnoresARefusal(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 3, nil)
		f.open()
		f.exits.refuseNext(1)
		second := f.loseExit()
		update := f.update(f.flow)
		setTransition := func(transition *multiClientAffinityTransition) {
			f.multiClient.stateLock.Lock()
			defer f.multiClient.stateLock.Unlock()
			if transition == nil {
				delete(f.multiClient.affinityTransitions, update)
				return
			}
			if f.multiClient.affinityTransitions == nil {
				f.multiClient.affinityTransitions = map[*multiClientChannelUpdate]*multiClientAffinityTransition{}
			}
			f.multiClient.affinityTransitions[update] = transition
		}
		setTransition(&multiClientAffinityTransition{parent: f.multiClient, previous: update})
		f.inject(second, reraceProviderSignal(t, f.flow))
		carrier := f.carrier()
		setTransition(nil)
		if carrier != second {
			t.Errorf("a refusal moved the connection from %s to %q during its renewal", second, carrier)
		}
	})
}

// A connection of an app that keeps one exit is not moved on after a refusal,
// which would take the whole app to another address: the app hears at once
// that the destination is unreachable.
func TestMovedConnectionOfAPinnedAppEndsWhenRefused(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 3, nil)
		f.open()
		update := f.update(f.flow)
		f.multiClient.stateLock.Lock()
		update.pinned, update.pinAppId = true, "app"
		f.multiClient.stateLock.Unlock()
		f.exits.refuseNext(1)
		second := f.loseExit()
		f.mark()
		f.sendDatagram()
		if counts := f.askedCounts(); len(counts) != 1 || counts[second] != 1 {
			t.Errorf("the exits were asked %v times, want %s once and no other", counts, second)
		}
		if answerCount, errorCount := f.appCounts(); answerCount != 0 || errorCount != 1 {
			t.Errorf("the app received %d answers and %d errors, want one error", answerCount, errorCount)
		}
		// an app that speaks nothing but QUIC is not stuck
		f.exits.refuse()
		f.mark()
		f.sendDatagram()
		f.sleep(time.Second)
		if answerCount, _ := f.appCounts(); answerCount != 1 {
			t.Errorf("the app received %d answers for its next packet, want one", answerCount)
		}
	})
}

// The connections of a site have been on its exit for minutes. One that was moved
// to another exit, which refuses it, joins them there.
func TestMovedConnectionJoinsItsSiteWhateverItsAge(t *testing.T) {
	runMovedRefusalTest(t, func(t *testing.T) {
		f := newMovedRefusalTest(t, 4, 5, nil)
		site := f.open()
		// past the age at which a new connection would join
		for range 12 {
			f.sleep(10 * time.Second)
			f.sendDatagram()
		}
		if carrier := f.carrier(); carrier != site {
			t.Fatalf("premise: the site went from %s to %q", site, carrier)
		}
		f.flow = reraceUdpFlow(4, 0, 40002)
		first := f.open()
		others := slices.DeleteFunc([]string{"a", "b", "c", "d", "e"}, func(name string) bool { return name == first || name == site })
		f.moveAmong(others[0])
		f.exits.refuse(others[0])
		f.sendDatagram()
		if carrier := f.carrier(); carrier != site {
			t.Errorf("the refused connection went to %q, and its site is on %s", carrier, site)
		}
	})
}
