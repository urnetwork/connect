// What the exit's silence toward a destination is (receiveAckSilence), and that
// the no-receive-ack verdict's own condition only ever withholds it.
package connect

import (
	"math/rand"
	"testing"
	"testing/synctest"
	"time"
)

// A segment of a flow to its own destination that asks for an answer.
func receiveAckQuestionPath(index int) *IpPath {
	path := statsWindowTestPath(index)
	path.Ack, path.TcpPayloadByteCount = true, 64
	return path
}

// Offers one packet to the channel, admitted and not yet written.
func receiveAckTestOffer(channel *multiClientChannel, path *IpPath) *receiveAckOffer {
	offered := &receiveAckOffer{}
	channel.addSend(64, path, offered)
	channel.admitReceiveAckOffer(offered)
	return offered
}

// A destination is silent from the write of its first question since the exit
// last delivered, for as long as the window holds a send to it.
func TestReceiveAckSilenceRunsFromTheFirstUnansweredQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		channel := groupTestStalledChannel(1)
		bucket := channel.settings.StatsWindowBucketDuration + time.Millisecond
		requireSilent := func(what string, since ...time.Time) {
			t.Helper()
			now := time.Now()
			for i := range since {
				age := now.Sub(since[i])
				if got := channel.receiveAckSilentDestinationCount(now, age+time.Millisecond); got != i {
					t.Fatalf("%s: %d destinations silent since before destination %d, want %d", what, got, i, i)
				}
				if got := channel.receiveAckSilentDestinationCount(now.Add(3*time.Millisecond), age); got != i+1 {
					t.Fatalf("%s: %d destinations silent since destination %d, want %d", what, got, i, i+1)
				}
			}
			if got := channel.receiveAckSilentDestinationCount(now.Add(3*time.Millisecond), 0); got != len(since) {
				t.Fatalf("%s: %d destinations silent, want %d", what, got, len(since))
			}
		}

		requireSilent("nothing sent")
		refused := receiveAckTestOffer(channel, receiveAckQuestionPath(0))
		time.Sleep(bucket)
		written := receiveAckTestOffer(channel, receiveAckQuestionPath(0))
		requireSilent("two questions in the send queue")
		channel.finishReceiveAckOffer(refused, false, errSendPackExpiredUnwritten)
		requireSilent("the first was never written")
		time.Sleep(3 * bucket)
		written.observeCarrierWrite(TransportTypeH1)
		firstTime := time.Now()
		requireSilent("the second was, and is not acknowledged", firstTime)
		time.Sleep(bucket)
		channel.finishReceiveAckOffer(written, false, nil)
		requireSilent("the second is acknowledged", firstTime)
		time.Sleep(bucket)
		channel.finishReceiveAckOffer(receiveAckTestOffer(channel, receiveAckQuestionPath(1)), false, nil)
		secondTime := time.Now()
		requireSilent("a second destination", firstTime, secondTime)

		// both stay in the window by their newest sends alone
		for range int(2 * channel.settings.StatsWindowDuration / bucket) {
			time.Sleep(bucket)
			for i := range 2 {
				channel.finishReceiveAckOffer(receiveAckTestOffer(channel, receiveAckQuestionPath(i)), false, nil)
			}
		}
		requireSilent("asked for two windows", firstTime, secondTime)

		// a question the exit answers before it acknowledges it
		answered := receiveAckTestOffer(channel, receiveAckQuestionPath(2))
		time.Sleep(time.Millisecond)
		channel.addReceiveAck(64)
		requireSilent("the exit delivered")
		time.Sleep(time.Millisecond)
		channel.finishReceiveAckOffer(answered, false, nil)
		requireSilent("the answered question is acknowledged")
		time.Sleep(bucket)
		channel.finishReceiveAckOffer(receiveAckTestOffer(channel, receiveAckQuestionPath(1)), false, nil)
		requireSilent("one destination asked since", time.Now())

		time.Sleep(channel.settings.StatsWindowDuration + bucket)
		if _, err := channel.WindowStats(); err != nil {
			t.Fatal(err)
		}
		requireSilent("the window has passed")
	})
}

// Only a packet the destination owes an answer begins its silence, and of a
// group only once that packet itself is written.
func TestReceiveAckSilenceIsOfAQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := func(edit func(*IpPath)) *IpPath {
			path := receiveAckQuestionPath(0)
			edit(path)
			return path
		}
		silent := func(channel *multiClientChannel) bool {
			return channel.receiveAckSilentDestinationCount(time.Now().Add(time.Second), 0) == 1
		}
		data := path(func(*IpPath) {})
		ack := path(func(path *IpPath) { path.TcpPayloadByteCount = 0 })
		for _, test := range []struct {
			name string
			path *IpPath
			want bool
		}{
			{"data", data, true},
			{"connect", path(func(path *IpPath) { path.Ack, path.Syn, path.TcpPayloadByteCount = false, true, 0 }), true},
			{"datagram", reraceUdpFlow(4, 1, 45001), true},
			{"acknowledgement", ack, false},
			{"close", path(func(path *IpPath) { path.Fin, path.TcpPayloadByteCount = true, 0 }), false},
			{"reset", path(func(path *IpPath) { path.Rst, path.TcpPayloadByteCount = true, 0 }), false},
			{"ping", path(func(path *IpPath) { path.Protocol, path.Ack, path.TcpPayloadByteCount = IpProtocolIcmp, false, 0 }), false},
		} {
			channel := groupTestStalledChannel(1)
			channel.finishReceiveAckOffer(receiveAckTestOffer(channel, test.path), false, nil)
			if got := silent(channel); got != test.want {
				t.Errorf("%s: silent=%t, want %t", test.name, got, test.want)
			}
		}

		channel := groupTestStalledChannel(1)
		group := &parsedPacketGroup{ipPath: ack, packets: []parsedPacket{{ipPath: ack}, {ipPath: data}}}
		group.completionFlags.Or(groupCompletionAck)
		channel.addSendGroup(group)
		channel.admitReceiveAckOffer(&group.receiveAckOffer)
		group.sendGroupDisposition(0, 1, true)
		if silent(channel) {
			t.Error("the group's acknowledgement was written: silent, want its question still to write")
		}
		group.sendGroupDisposition(1, 2, true)
		if !silent(channel) {
			t.Error("the group's question was written: not silent")
		}
	})
}

// The no-receive-ack branch of blackholeReasonFromStats as it was before a
// destination's own time counted, with the branches around it. The product's
// may differ only by withholding no-receive-ack.
func windowBlackholeReason(
	now time.Time,
	windowStats *clientWindowStats,
	blackholeTimeout time.Duration,
	receiveTimeout time.Duration,
	connectTimeout time.Duration,
	gates blackholeGates,
) (reason blackholeReason, held blackholeReason) {
	verdict := func(firing blackholeReason, receiveBranch bool) (blackholeReason, blackholeReason) {
		if gates.transportDown || firing == blackholeNoSendAck && gates.unreliableSendTransport ||
			gates.uplinkStale && receiveBranch {
			return blackholeNone, firing
		}
		return firing, blackholeNone
	}
	receiveClockStart := func(clockStart time.Time) time.Time {
		return rebaseReceiveClock(clockStart, gates.receiveFreshSince)
	}
	if pendingSince := unacknowledgedSendSince(windowStats); !pendingSince.IsZero() {
		if pendingSince.Before(windowStats.receiveProgressTime) {
			pendingSince = windowStats.receiveProgressTime
		}
		if pendingSince.Before(gates.sendFreshSince) {
			pendingSince = gates.sendFreshSince
		}
		if 0 < blackholeTimeout && blackholeTimeout <= now.Sub(pendingSince) {
			return verdict(blackholeNoSendAck, false)
		}
	}
	if since := receiveAckOfferSince(windowStats); !since.IsZero() {
		receiveNackAge := now.Sub(receiveClockStart(since))
		if 0 < receiveTimeout && receiveTimeout <= receiveNackAge && windowStats.receiveAckCount <= 0 &&
			hasPeerSendAckInWindow(windowStats) &&
			(gates.minReceiveAckDestinations <= 1 ||
				gates.minReceiveAckDestinations <= windowStats.receiveAckDestinationCount) {
			return verdict(blackholeNoReceiveAck, true)
		}
	}
	if unansweredSince := unansweredConnectSince(windowStats); !unansweredSince.IsZero() {
		if connectTimeout <= now.Sub(rebaseReceiveClock(receiveClockStart(unansweredSince), gates.connectFreshSince)) &&
			windowStats.receiveSynCount <= 0 &&
			windowStats.receiveAckCount <= 0 &&
			(gates.minConnectDestinations <= 1 ||
				gates.minConnectDestinations <= windowStats.connectSynDestinationCount) {
			return verdict(blackholeNoReceiveSyn, true)
		}
	}
	return blackholeNone, blackholeNone
}

// A seeded walk of one exit over questions, connects, acknowledgements,
// answers, sends that are written late or never, flows that open and close, and
// gates. On every pass the window's verdict and what is held are the old
// rule's, a pass that convicts is one the old rule convicts, and no-receive-ack
// is withheld exactly while fewer destinations than the bar needs have been
// silent for the whole of it, by a model of each destination's questions.
func TestNoReceiveAckIsOnlyEverWithheld(t *testing.T) {
	const passCount = 4000
	counts := map[string]int{}
	for seed := range int64(16) {
		synctest.Test(t, func(t *testing.T) {
			random := rand.New(rand.NewSource(seed))
			channel := groupTestStalledChannel(1)
			bar := channel.settings.BlackholeReceiveTimeout
			type pendingSend struct {
				offer    *receiveAckOffer
				synOffer *connectSynOffer
				question int // the destination it asks, -1 for none
				silence  int // the exit's silence it was offered in
				written  bool
			}
			pending := []*pendingSend{}
			const destinationCount = 8
			// the model: when each destination's first question of the exit's
			// present silence was written
			silence, silentTimes := 0, map[int]time.Time{}
			write := func(send *pendingSend) {
				if send.written {
					return
				}
				send.written = true
				if send.offer.use == nil || send.offer.use.retired {
					// silent already, or the window forgot the destination
					return
				}
				if _, ok := silentTimes[send.question]; !ok && 0 <= send.question && send.silence == silence {
					silentTimes[send.question] = time.Now()
				}
			}
			var freshSince time.Time
			gated := false
			flowCount := 0
			stats := &clientWindowStats{}
			// the app asks more destinations or fewer, and long stretches with
			// no delivery follow others with many
			askedCount, deliveries := 1, 0.0
			for range passCount {
				if random.Intn(12) == 0 {
					askedCount = 1 + random.Intn(destinationCount)
				}
				if random.Intn(60) == 0 {
					deliveries = []float64{0.01, 0.03, 0.03, 0.05, 0.3}[random.Intn(5)]
				}
				for range random.Intn(4) {
					index := random.Intn(askedCount)
					path := receiveAckQuestionPath(index)
					send := &pendingSend{offer: &receiveAckOffer{}, question: index, silence: silence}
					switch random.Intn(6) {
					case 0:
						path.TcpPayloadByteCount, send.question = 0, -1
					case 1:
						path.Ack, path.Syn, path.TcpPayloadByteCount = false, true, 0
					}
					send.synOffer, _ = channel.addSend(64, path, send.offer)
					channel.resolveConnectSynAdmission(send.synOffer, true)
					channel.admitReceiveAckOffer(send.offer)
					if 0 < channel.eventBuckets[len(channel.eventBuckets)-1].receiveAckCount {
						// a question in a delivery's bucket begins no silence
						send.question = -1
					}
					pending = append(pending, send)
				}
				kept := pending[:0]
				for _, send := range pending {
					switch action := random.Intn(20); {
					case action < 4:
						send.offer.observeCarrierWrite(TransportTypeH1)
						write(send)
						kept = append(kept, send)
					case action < 14:
						channel.addSendAck(64)
						channel.finishReceiveAckOffer(send.offer, false, nil)
						channel.finishConnectSynOffer(send.synOffer, true)
						write(send)
					case action < 15 && !send.written:
						channel.addSendAbandoned(64, bucketSerialOf(send.offer))
						channel.finishReceiveAckOffer(send.offer, false, errSendPackExpiredUnwritten)
						channel.finishConnectSynOffer(send.synOffer, false)
					default:
						kept = append(kept, send)
					}
				}
				pending = kept
				if random.Float64() < deliveries {
					channel.addReceiveAck(64)
					silence, silentTimes = silence+1, map[int]time.Time{}
				}
				switch random.Intn(20) {
				case 0:
					flowCount = random.Intn(40)
				case 1:
					flowCount = 0
				}
				time.Sleep(time.Duration(200+random.Intn(1800)) * time.Millisecond)

				now := time.Now()
				if err := channel.windowStatsInto(true, stats); err != nil {
					t.Fatal(err)
				}
				for index := range silentTimes {
					if use := receiveAckTestUse(channel, receiveAckQuestionPath(index)); use == nil {
						delete(silentTimes, index)
					}
				}
				gates := blackholeGates{
					transportDown:           random.Intn(40) == 0,
					uplinkStale:             random.Intn(40) == 0,
					unreliableSendTransport: random.Intn(2) == 0,
					minReceiveAckDestinations: loadScaledMinDestinations(channel.settings.MinBlackholeDestinations,
						flowCount, channel.settings.BlackholeLoadCorroboration),
					minConnectDestinations: channel.settings.MinBlackholeDestinations,
				}
				// the clocks start over when a gate opens again
				if closed := gates.transportDown || gates.uplinkStale; gated != closed {
					gated = closed
					if !closed {
						freshSince = now
					}
				}
				gates.receiveFreshSince = freshSince
				gates.connectFreshSince = connectClockFreshSince(now, stats, gates.minConnectDestinations, freshSince)
				connectTimeout := time.Duration(1+2*random.Intn(2)) * 10 * time.Second
				wantReason, wantHeld := windowBlackholeReason(now, stats, 30*time.Second, bar, connectTimeout, gates)
				reason, windowReason, held := channel.blackholeReason(now, stats, 30*time.Second, bar, connectTimeout, gates)
				if windowReason != wantReason || held != wantHeld {
					t.Fatalf("seed %d at %v: the window convicts %q and holds %q, by the old rule %q and %q", seed, now, windowReason, held, wantReason, wantHeld)
				}
				counts["held"] += min(1, len(held))
				if wantReason != blackholeNoReceiveAck {
					if reason != wantReason {
						t.Fatalf("seed %d at %v: convicted %q, by the old rule %q", seed, now, reason, wantReason)
					}
					continue
				}
				// one millisecond is the silence's unit, rounded up twice
				least, most := 0, 0
				for index, since := range silentTimes {
					if !receiveAckTestUse(channel, receiveAckQuestionPath(index)).evident(channel.oldestEventBucketSerialWithLock()) {
						continue
					}
					if bar+2*time.Millisecond <= now.Sub(since) {
						least += 1
					}
					if bar <= now.Sub(since) {
						most += 1
					}
				}
				switch {
				case reason == blackholeNoReceiveAck:
					counts["convicted"] += 1
					if most < gates.minReceiveAckDestinations {
						t.Fatalf("seed %d at %v: convicted on %d destinations silent for the bar, want %d", seed, now, most, gates.minReceiveAckDestinations)
					}
				case reason == blackholeNone || reason == blackholeNoReceiveSyn:
					counts["withheld"] += 1
					counts["withheld, no-receive-syn"] += min(1, len(reason))
					if gates.minReceiveAckDestinations <= least {
						t.Fatalf("seed %d at %v: withheld with %d destinations silent for the bar, want %d", seed, now, least, gates.minReceiveAckDestinations)
					}
				default:
					t.Fatalf("seed %d at %v: convicted %q, by the old rule %q", seed, now, reason, wantReason)
				}
			}
		})
	}
	t.Logf("passes: %v", counts)
	for _, what := range []string{"held", "convicted", "withheld", "withheld, no-receive-syn"} {
		if counts[what] < 20 {
			t.Errorf("the walk has %d passes %s, too few to show anything", counts[what], what)
		}
	}
}

// The serial of the bucket the offer was taken in, zero for one that took none.
func bucketSerialOf(offer *receiveAckOffer) uint64 {
	if offer.clock == nil {
		return 0
	}
	return offer.clock.bucketSerial
}

// The window's record of the path's destination, nil for none.
func receiveAckTestUse(channel *multiClientChannel, path *IpPath) *receiveAckDestinationUse {
	if entry := channel.receiveAckDestinations.paths[receiveAckDestinationOf(path)]; entry != nil {
		return &entry.value
	}
	return nil
}
