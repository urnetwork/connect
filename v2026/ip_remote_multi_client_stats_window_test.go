package connect

// A window channel's stats window counted in the flows' ledger: one record a
// destination whatever number of buckets it sends in, the same evidence as a
// record a bucket gave, and room given back to a connection that needs it.

import (
	"errors"
	"math/rand/v2"
	"net"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

// The flows' ledger of the iOS packet tunnel: a sixty-fourth of its 32 MiB
// (sdk flowMemoryTargetFraction).
const statsWindowTestIosFlowsLedgerByteCount = ByteCount(512 * 1024)

// A connection to its own documentation address.
func statsWindowTestPath(index int) *IpPath {
	path := flowReaperTestPath(4, IpProtocolTcp, 20000+index)
	path.DestinationIp = net.IPv4(198, 51, byte(100+index/250), byte(index%250+1)).To4()
	return path
}

// An answered, live connection on path, or false when it is refused.
func statsWindowTestOpen(parent *RemoteUserNatMultiClient, path *IpPath) (*multiClientChannelUpdate, bool) {
	update, _, _ := parent.sendUpdate(path, flowPin{})
	if update == nil {
		return nil, false
	}
	update.receivedInbound.Store(true)
	return update, true
}

// 70 connections, each to its own destination and each sending once a second
// for a minute, and one new connection a second: none is refused, and the
// ledger counts one path and one destination for each busy destination. The stats window holds one path and one
// receive-ack destination for each busy destination from the first second to
// the last. It held a destination use in each of its 31 one-second buckets,
// 256 bytes of the ledger each, so the ledger was full in 18 seconds with 60
// such destinations, in 25 with 50, and new connections were refused.
func TestMultiClientBusyDestinationsNeverRefuseAConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const busyCount = 70
		parent := flowTableCapTestParent(t.Context(), 4096)
		channel := groupTestStalledChannel(1)
		budget := NewTransferMemoryBudget(statsWindowTestIosFlowsLedgerByteCount)
		parent.settings.FlowMemoryBudget = budget
		channel.settings.FlowMemoryBudget = budget
		updates := []*multiClientChannelUpdate{}
		paths := []*IpPath{}
		for index := range busyCount {
			path := statsWindowTestPath(index)
			update, ok := statsWindowTestOpen(parent, path)
			if !ok {
				t.Fatalf("connection %d of %d was refused", index, busyCount)
			}
			updates = append(updates, update)
			paths = append(paths, path)
		}
		generationByteCount := budget.CountedByteCount()
		perDestinationByteCount := channel.settings.FlowWindowPathByteCount + channel.settings.FlowReceiveAckDestinationByteCount
		refusedCount := 0
		for second := range 60 {
			for index, path := range paths {
				offer := &receiveAckOffer{}
				channel.addSend(64, path, offer)
				channel.admitReceiveAckOffer(offer)
				channel.finishReceiveAckOffer(offer, false, nil)
				parent.stateLock.Lock()
				parent.touchFlowUpdateWithLock(updates[index], time.Now())
				parent.stateLock.Unlock()
			}
			if update, ok := statsWindowTestOpen(parent, statsWindowTestPath(busyCount+second)); ok {
				// the new connection ends at once
				parent.stateLock.Lock()
				flow := parent.detachFlowWithLock(update)
				parent.stateLock.Unlock()
				parent.finishRetiredFlows([]retiredMultiClientFlow{flow})
			} else {
				refusedCount += 1
			}
			if want := generationByteCount + busyCount*perDestinationByteCount; budget.CountedByteCount() != want {
				t.Fatalf("second %d: the ledger counts %d bytes, want the %d connections' %d and one path and destination each, %d",
					second, budget.CountedByteCount(), busyCount, generationByteCount, want)
			}
			time.Sleep(time.Second + time.Millisecond)
		}
		if refusedCount != 0 {
			t.Errorf("%d of 60 new connections were refused beside %d busy destinations", refusedCount, busyCount)
		}
		for index, update := range updates {
			if update.IsDone() {
				t.Fatalf("live connection %d was ended", index)
			}
		}
		stats, err := channel.WindowStats()
		if err != nil {
			t.Fatal(err)
		}
		if stats.receiveAckDestinationCount != busyCount || stats.netSourceCount != busyCount {
			t.Errorf("the window counts %d receive-ack destinations and %d paths, want %d", stats.receiveAckDestinationCount, stats.netSourceCount, busyCount)
		}
		channel.endWindowStatsMemory()
		if counted := budget.CountedByteCount(); counted != generationByteCount {
			t.Errorf("the channel's end left %d bytes counted beside the connections' %d", counted-generationByteCount, generationByteCount)
		}
	})
}

// What the stats window holds gives way to a connection. Six exits' windows,
// each with the paths of many connections that raced there and ended, count
// past the ledger's total; a hundred new live connections are then opened,
// each with a race of one exit, and the ledger holds no more than its total
// after each: the windows forget their least recent paths and destinations,
// and each keeps its newest FlowWindowStatsKeepCount.
func TestMultiClientStatsWindowGivesWayToAConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := flowTableCapTestParent(t.Context(), 4096)
		budget := NewTransferMemoryBudget(statsWindowTestIosFlowsLedgerByteCount)
		parent.settings.FlowMemoryBudget = budget
		const pathCount = 200
		channels := []*multiClientChannel{}
		for range 6 {
			channel := groupTestStalledChannel(1)
			channel.settings.FlowMemoryBudget = budget
			channels = append(channels, channel)
		}
		for index := range pathCount {
			// an older half and a newer one, in buckets of their own
			if index == pathCount/2 {
				time.Sleep(2 * time.Second)
			}
			for _, channel := range channels {
				offer := &receiveAckOffer{}
				channel.addSend(64, statsWindowTestPath(index), offer)
				channel.admitReceiveAckOffer(offer)
			}
		}
		perDestinationByteCount := parent.settings.FlowWindowPathByteCount + parent.settings.FlowReceiveAckDestinationByteCount
		if budget.CountedByteCount() < budget.TotalByteCount()+perDestinationByteCount {
			t.Fatalf("the stats count %d bytes of a %d-byte ledger, want them past it", budget.CountedByteCount(), budget.TotalByteCount())
		}

		updates := []*multiClientChannelUpdate{}
		const connectionCount = 100
		for index := range connectionCount {
			update, ok := statsWindowTestOpen(parent, statsWindowTestPath(pathCount+index))
			if !ok {
				t.Fatalf("connection %d of %d was refused with stats in the ledger", index, connectionCount)
			}
			update.stateLock.Lock()
			parent.startRaceWithLock(update)
			parent.fundRaceExitWithLock(update.race)
			update.clearRaceWithLock()
			update.stateLock.Unlock()
			updates = append(updates, update)
			if budget.TotalByteCount() < budget.HeldByteCount() {
				t.Fatalf("connection %d: the ledger holds %d of %d bytes", index, budget.HeldByteCount(), budget.TotalByteCount())
			}
		}
		for index, update := range updates {
			if update.IsDone() {
				t.Errorf("live connection %d was ended", index)
			}
		}
		keepCount := parent.settings.FlowWindowStatsKeepCount
		for index, channel := range channels {
			channel.stateLock.Lock()
			heldPathCount, heldDestinationCount := channel.ip4WindowPaths.len(), channel.receiveAckDestinations.len()
			sourceCount := len(channel.ip4DestinationSourceCount)
			oldestSerial := channel.ip4WindowPaths.oldest.lastBucketSerial
			newestSerial := channel.eventBucketSerial
			channel.stateLock.Unlock()
			if heldPathCount < keepCount || heldDestinationCount < keepCount || pathCount <= heldPathCount || sourceCount != heldPathCount {
				t.Errorf("exit %d's window holds %d paths, %d sources and %d destinations, want at least the newest %d and fewer than %d",
					index, heldPathCount, sourceCount, heldDestinationCount, keepCount, pathCount)
			}
			if 0 < index && oldestSerial != newestSerial && heldPathCount <= pathCount/2 {
				t.Errorf("exit %d's window kept a path of an older bucket beside %d newer ones", index, heldPathCount)
			}
			stats, err := channel.WindowStats()
			if err != nil {
				t.Fatal(err)
			}
			if stats.receiveAckDestinationCount != heldDestinationCount {
				t.Errorf("exit %d's window counts %d destinations of the %d it holds", index, stats.receiveAckDestinationCount, heldDestinationCount)
			}
			channel.endWindowStatsMemory()
		}
		if counted, want := budget.CountedByteCount(), ByteCount(len(updates))*parent.settings.FlowGenerationByteCount; counted != want {
			t.Errorf("%d bytes counted once the windows ended, want the connections' %d", counted, want)
		}
	})
}

// One record a destination gives the evidence one record a destination and
// bucket gave: the same destination count and receive clock after every step
// of random traffic, where offers are made across buckets, admitted late,
// resolved out of order, written, retracted or never resolved, and terminal
// resets share their buckets. The reference keeps the evidence by destination
// and bucket, as the rules state it.
func TestReceiveAckEvidenceMatchesOneRecordABucket(t *testing.T) {
	// a fixed seed, so a failure names its steps
	generator := rand.New(rand.NewPCG(0xeb1d, 0x1219))
	ambiguous := errors.New("the send's outcome is unknown")
	type key struct {
		destinationIndex int
		bucketSerial     uint64
	}
	type evidence struct {
		pendingCount int
		retained     bool
	}
	type reference struct {
		key       key
		offer     *receiveAckOffer
		offerTime time.Time
		admitted  bool
		finished  bool
		unwritten bool
		// the source dispatched it, and it may start the clock
		dispatched, secured bool
	}
	for round := range 40 {
		synctest.Test(t, func(t *testing.T) {
			channel := groupTestStalledChannel(1)
			evidences := map[key]*evidence{}
			clocks := map[uint64]time.Time{}
			resets := map[uint64]bool{}
			nackTimes := map[uint64]time.Time{}
			open := []*reference{}
			start := func(r *reference) {
				// an admitted offer with irreversible evidence dates its bucket
				if r.admitted && r.secured {
					if first, ok := clocks[r.key.bucketSerial]; !ok || r.offerTime.Before(first) {
						clocks[r.key.bucketSerial] = r.offerTime
					}
				}
			}
			oldest := func() uint64 {
				channel.stateLock.Lock()
				defer channel.stateLock.Unlock()
				return channel.oldestEventBucketSerialWithLock()
			}
			for step := range 400 {
				switch generator.IntN(8) {
				case 0, 1:
					time.Sleep(time.Duration(generator.IntN(1500)) * time.Millisecond)
				case 2, 3, 4:
					index := generator.IntN(5)
					path := statsWindowTestPath(index)
					reset := generator.IntN(6) == 0
					path.Rst = reset
					path.TcpPayloadByteCount = 0
					if !reset {
						path.TcpPayloadByteCount = 1
					}
					r := &reference{offer: &receiveAckOffer{}, offerTime: time.Now()}
					_, serial := channel.addSend(64, path, r.offer)
					r.key = key{destinationIndex: index, bucketSerial: serial}
					if _, ok := nackTimes[serial]; !ok {
						nackTimes[serial] = time.Now()
					}
					if reset {
						resets[serial] = true
					} else if r.offer.use != nil {
						open = append(open, r)
					} else if e := evidences[r.key]; e == nil || !e.retained {
						t.Fatalf("round %d step %d: an offer without evidence in its bucket was not kept", round, step)
					}
				default:
					if len(open) == 0 {
						break
					}
					i := generator.IntN(len(open))
					r := open[i]
					inWindow := oldest() <= r.key.bucketSerial
					e := evidences[r.key]
					if e == nil {
						e = &evidence{}
						evidences[r.key] = e
					}
					switch generator.IntN(3) {
					case 0:
						if !r.dispatched {
							r.offer.observeCarrierWrite(TransportTypeH1)
							r.dispatched = true
							r.secured = true
							start(r)
						}
					case 1:
						if r.admitted {
							break
						}
						channel.admitReceiveAckOffer(r.offer)
						if r.finished {
							open = append(open[:i:i], open[i+1:]...)
						}
						if !inWindow || r.unwritten {
							break
						}
						r.admitted = true
						start(r)
						if !e.retained {
							if r.finished {
								e.retained = true
							} else {
								e.pendingCount += 1
							}
						}
					case 2:
						if r.finished {
							break
						}
						err := []error{nil, errSendPackExpiredUnwritten, ambiguous}[generator.IntN(3)]
						channel.finishReceiveAckOffer(r.offer, false, err)
						if err == nil {
							r.secured = true
							start(r)
						}
						r.finished = true
						unwritten := !r.dispatched && err == errSendPackExpiredUnwritten
						if r.admitted {
							open = append(open[:i:i], open[i+1:]...)
							if inWindow && !e.retained {
								e.pendingCount -= 1
								if !unwritten {
									e.retained = true
								}
							}
						} else if inWindow && !e.retained {
							r.unwritten = unwritten
						}
					}
				}

				stats, err := channel.WindowStats()
				if err != nil {
					t.Fatal(err)
				}
				oldestSerial := oldest()
				destinations := map[int]bool{}
				for k, e := range evidences {
					if oldestSerial <= k.bucketSerial && (e.retained || 0 < e.pendingCount) {
						destinations[k.destinationIndex] = true
					}
				}
				if stats.receiveAckDestinationCount != len(destinations) {
					t.Fatalf("round %d step %d: %d destinations have evidence, by bucket %d", round, step, stats.receiveAckDestinationCount, len(destinations))
				}
				// the newest two buckets may be partial and are left out
				var clock time.Time
				channel.stateLock.Lock()
				newestSerial := channel.eventBucketSerial
				channel.stateLock.Unlock()
				for serial := oldestSerial; serial+2 <= newestSerial; serial += 1 {
					since, sent := nackTimes[serial]
					if !sent {
						continue
					}
					if resets[serial] {
						since = clocks[serial]
					}
					if !since.IsZero() {
						clock = since
						break
					}
				}
				if 0 < stats.bucketCount && !stats.firstReceiveAckOfferTime.Equal(clock) {
					t.Fatalf("round %d step %d: the receive clock starts at %v, by bucket %v", round, step, stats.firstReceiveAckOfferTime, clock)
				}
			}
		})
	}
}

// What a busy destination's path and its receive-ack record really retain fit
// their charges: destinations that send in every bucket of the window, their
// offers resolved, and those of a silent exit, whose offers never are and
// whose records count every bucket. Measured as the live heap of a window with
// offers beside one of the same sends without, and of that one beside an empty
// window of as many buckets, at counts that just fill the windows' maps and at
// one that has just doubled them, when an entry costs the most. Runs in a
// process of its own (allocationsInFreshProcess), so the live heap is the
// windows' alone: in the suite's, what other tests' goroutines held between
// its readings counted as the windows'.
func TestMemoryBoundStatsWindowOfBusyDestinationsFitsItsCharge(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	GetMessagePoolAggregateStats()
	type offers int
	const (
		offersNone offers = iota
		offersResolved
		offersSilent
	)
	// the live heap and the charge of a window whose destinationCount
	// destinations send in every bucket
	measure := func(destinationCount int, offered offers) (retained int64, charged int64) {
		synctest.Test(t, func(t *testing.T) {
			paths := []*IpPath{}
			for index := range destinationCount {
				paths = append(paths, statsWindowTestPath(index))
			}
			budget := NewTransferMemoryBudget(mib(64))
			before := readMemoryBoundIosRetained()
			channel := groupTestStalledChannel(1)
			channel.settings.FlowMemoryBudget = budget
			for range int(channel.settings.StatsWindowDuration/channel.settings.StatsWindowBucketDuration) + 1 {
				func() {
					channel.stateLock.Lock()
					defer channel.stateLock.Unlock()
					channel.eventBucket()
				}()
				for _, path := range paths {
					if offered == offersNone {
						channel.addSend(64, path)
						continue
					}
					offer := receiveAckOffer{}
					channel.addSend(64, path, &offer)
					channel.admitReceiveAckOffer(&offer)
					if offered == offersResolved {
						channel.finishReceiveAckOffer(&offer, false, nil)
					}
				}
				time.Sleep(channel.settings.StatsWindowBucketDuration + time.Millisecond)
			}
			synctest.Wait()
			retained = readMemoryBoundIosRetained().since(before).heapByteCount
			charged = int64(budget.CountedByteCount())
			runtime.KeepAlive(paths)
			runtime.KeepAlive(channel)
			channel.endWindowStatsMemory()
			if counted := budget.CountedByteCount(); counted != 0 {
				t.Errorf("the channel's end left %d bytes counted", counted)
			}
		})
		return
	}
	for _, destinationCount := range []int{112, 224, 448, 512} {
		n := int64(destinationCount)
		emptyRetained, _ := measure(0, offersNone)
		pathRetained, pathCharged := measure(destinationCount, offersNone)
		for _, offered := range []offers{offersResolved, offersSilent} {
			retained, charged := measure(destinationCount, offered)
			t.Logf("%d destinations, silent %t: a path retains %d bytes, charged %d; a receive-ack record %d, charged %d",
				destinationCount, offered == offersSilent, (pathRetained-emptyRetained)/n, pathCharged/n, (retained-pathRetained)/n, (charged-pathCharged)/n)
			if charged-pathCharged < retained-pathRetained {
				t.Errorf("%d destinations, silent %t: their receive-ack records retain %d bytes, past the %d they are charged",
					destinationCount, offered == offersSilent, retained-pathRetained, charged-pathCharged)
			}
		}
		if pathCharged < pathRetained-emptyRetained {
			t.Errorf("%d paths retain %d bytes, past the %d they are charged", destinationCount, pathRetained-emptyRetained, pathCharged)
		}
	}
}
