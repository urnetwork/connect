package connect

// The dns path from the tun to an answer at the iOS packet tunnel's 32/32
// settings, measured against what the device's dns ledger charges for it
// (owner 2026-12-17: "If there are flows that are outside of the memory
// budget, we need deterministic root cause tests"; the budget can't work if
// it doesn't count the real memory usage).
//
// The device stamps its dns share on the mux (sdk DeviceLocal,
// DnsUpgradeSettings.MemoryTarget). The path charges it for what a query
// holds while it waits: its flight, with the pipeline and fan-out goroutines
// and the state under it (dnsFlightReserveByteCount), from before the flight
// starts; each DoH request between its admission and its release
// (dohQueryReserveByteCount, dohClient.admitRequest), at most
// MaxConcurrentHttpRequests (12) at a time; and each connection the http
// client dials, from before the dial until it closes
// (dohConnReserveByteCount). A plain dns lookup is charged 4 KiB. What a
// query allocates and drops on its way is charged nowhere.
//
// Each test builds the mux as NewUpgradeMux wires it (dnsFailoverMux, the
// network stack aside: memory_bound_ios_dns_path_tun_test.go measures the
// gVisor stack), with connect's defaults under the packet tunnel's process
// memory budget, as the iOS device's mux takes them, and the device's dns
// share as its MemoryTarget. Two synthetic operators stand in for the
// default resolver list, each with a v4 and a v6 server, as the defaults
// pair them. Everything runs in a synctest bubble, so the state measured is
// exactly the one the barriers hold.

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"runtime/metrics"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The dns share of the iOS packet tunnel's device ledger at 32/32: a tenth of
// the 32-MiB target less its part of the 14-MiB runtime reserve (sdk
// deviceMemoryShares, applyIosDeviceLocalSettings), 1.33 MiB.
const memoryBoundIosDnsPathShareByteCount ByteCount = 1398101

// What held queries may retain past the ledger's charge, in all, whatever
// their count: the measurement's own noise. Two readings with nothing between
// them differed by at most 5.7 KiB over twenty runs
// (TestMemoryBoundIosDnsHeldQueriesFitTheDnsLedger's control round), and four
// goroutines' first stacks (2 KiB each) are 8 KiB. Under the owner's direction (2026-12-17:
// every flow and query reserves its measured scratch and its goroutine stack
// from the ledger before it starts) nothing a query holds is left to an
// allowance that scales with the queries.
const memoryBoundIosDnsPathAllowanceByteCount = 32 * 1024

// The unit the runtime takes and gives back goroutine stacks in, and the
// stacks metric counts them in: a span of 32 KiB (runtime _StackCacheSize),
// shared by the stacks of one size. A 2-KiB stack in a span of its own reads
// as 32 KiB.
const memoryBoundIosDnsPathStackSegmentByteCount = 32 * 1024

// One reading of the process's memory after two collections: the live heap,
// the stack spans in use, and the heap allocated since the process started.
type memoryBoundIosDnsPathSample struct {
	heapLiveByteCount int64
	stackByteCount    int64
	allocByteCount    int64
	allocObjectCount  int64
}

func readMemoryBoundIosDnsPathSample() memoryBoundIosDnsPathSample {
	runtime.GC()
	runtime.GC()
	samples := []metrics.Sample{
		{Name: "/gc/heap/live:bytes"},
		{Name: "/memory/classes/heap/stacks:bytes"},
		{Name: "/gc/heap/allocs:bytes"},
		{Name: "/gc/heap/allocs:objects"},
	}
	metrics.Read(samples)
	return memoryBoundIosDnsPathSample{
		heapLiveByteCount: int64(samples[0].Value.Uint64()),
		stackByteCount:    int64(samples[1].Value.Uint64()),
		allocByteCount:    int64(samples[2].Value.Uint64()),
		allocObjectCount:  int64(samples[3].Value.Uint64()),
	}
}

// Collects until the process's stack spans stop changing, for a reading that
// a round starts from. Each collection shrinks an idle goroutine's stack by
// half at most, into a span that may have to be added, so the stacks that the
// round's own setup and profile readings grew (the test's above all) would
// otherwise still move between two readings with nothing between them, by a
// 32-KiB span in about one run in twenty. The reading that ends a round is
// not settled: what the round holds is measured after two collections.
func settleMemoryBoundIosDnsPathStacks() {
	const settledReadingCount = 4
	const maxReadingCount = 32
	stackByteCount := int64(-1)
	equalReadingCount := 0
	for range maxReadingCount {
		n := readMemoryBoundIosDnsPathSample().stackByteCount
		if n == stackByteCount {
			equalReadingCount += 1
		} else {
			stackByteCount = n
			equalReadingCount = 0
		}
		if settledReadingCount <= equalReadingCount {
			return
		}
	}
}

// Starts an OS thread for each P before a test's first reading. A fresh
// process starts its threads as work first wakes its Ps, each with its m on
// the heap (runtime.allocm) and its g0 and signal stacks among the stacks,
// so a round would read the runtime's start as its own. Each goroutine holds
// a thread until all are held, then lets it go idle for the rounds to find.
func startMemoryBoundIosDnsPathThreads() {
	threadCount := runtime.GOMAXPROCS(0)
	var held sync.WaitGroup
	var done sync.WaitGroup
	held.Add(threadCount)
	done.Add(threadCount)
	release := make(chan struct{})
	for range threadCount {
		go func() {
			defer done.Done()
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			held.Done()
			<-release
		}()
	}
	held.Wait()
	close(release)
	done.Wait()
}

func (self memoryBoundIosDnsPathSample) since(before memoryBoundIosDnsPathSample) memoryBoundIosDnsPathSample {
	return memoryBoundIosDnsPathSample{
		heapLiveByteCount: self.heapLiveByteCount - before.heapLiveByteCount,
		stackByteCount:    self.stackByteCount - before.stackByteCount,
		allocByteCount:    self.allocByteCount - before.allocByteCount,
		allocObjectCount:  self.allocObjectCount - before.allocObjectCount,
	}
}

func (self memoryBoundIosDnsPathSample) retainedByteCount() int64 {
	return self.heapLiveByteCount + self.stackByteCount
}

// What a bound judges of the sample: the live heap and the stacks, and in a
// -race build, as test.sh builds the suite, the live heap alone. The heap is
// the same in both builds. The stacks are not: the race detector's frames are
// larger and it doubles the runtime's stack guard (sys.StackGuardMultiplier),
// so the same goroutine parked at the same call holds twice the stack. At 300
// held questions the pipelines' and fan-outs' stacks are 16 KiB against 8 and
// the dials' 32 KiB against 16, 1.22 MB in all against 0.66 MB. No device
// runs that build, and the ledger doesn't charge for it.
func (self memoryBoundIosDnsPathSample) judgedByteCount() int64 {
	if raceEnabled {
		return self.heapLiveByteCount
	}
	return self.retainedByteCount()
}

// Why two readings with nothing between them differ by more than the reading's
// noise, or "". The heap is exact: a quarter of the allowance. The stacks are
// read in whole segments, and the runtime may take one or give one back for a
// stack of its own between any two readings, whatever the round holds: one
// segment is noise, two are not. Under -race the heap alone is judged
// (judgedByteCount).
func (self memoryBoundIosDnsPathSample) controlNoise() string {
	if heapByteCount := max(self.heapLiveByteCount, -self.heapLiveByteCount); memoryBoundIosDnsPathAllowanceByteCount/4 < heapByteCount {
		return fmt.Sprintf("heaps differ by %d bytes, past a quarter of the %d allowance", heapByteCount, memoryBoundIosDnsPathAllowanceByteCount)
	}
	if stackByteCount := max(self.stackByteCount, -self.stackByteCount); !raceEnabled && memoryBoundIosDnsPathStackSegmentByteCount < stackByteCount {
		return fmt.Sprintf("stacks differ by %d bytes, past one segment of %d", stackByteCount, memoryBoundIosDnsPathStackSegmentByteCount)
	}
	return ""
}

// How a bound's message names the stacks: judged, or not under -race.
func memoryBoundIosDnsPathStacksJudged() string {
	if raceEnabled {
		return ", not judged under -race"
	}
	return ""
}

// The sample with its stack bytes at least goroutineCount starting stacks
// (/gc/stack/starting-size:bytes): every goroutine holds one at least, and
// the stack spans' growth understates them when the new goroutines reuse the
// stacks of goroutines that have exited.
func (self memoryBoundIosDnsPathSample) withStackFloor(goroutineCount int) memoryBoundIosDnsPathSample {
	samples := []metrics.Sample{{Name: "/gc/stack/starting-size:bytes"}}
	metrics.Read(samples)
	self.stackByteCount = max(self.stackByteCount, int64(goroutineCount)*int64(samples[0].Value.Uint64()))
	return self
}

// The allocations of one call site: the nearest connect function above the
// allocation, or the fixture.
type memoryBoundIosDnsPathSite struct {
	site             string
	allocByteCount   int64
	allocObjectCount int64
	inUseByteCount   int64
}

// Names the owner of one allocation from its stack, leaf first.
type memoryBoundIosDnsPathClassifier func(frames []runtime.Frame) string

// The nearest function of this module above the allocation: a test file's is
// the fixture, as is anything the http client does only because the
// fixture's transport is not its own (setRequestCancel's timer goroutine).
func memoryBoundIosDnsPathSiteOf(frames []runtime.Frame) string {
	for _, frame := range frames {
		// the fixture's client, reading the answers it is delivered
		if strings.HasSuffix(frame.Function, "(*dnsFailoverMux).receive") {
			return "fixture: dnsFailoverMux.receive"
		}
	}
	for _, frame := range frames {
		if frame.Function == "net/http.setRequestCancel" {
			return "fixture: net/http.setRequestCancel"
		}
		if strings.HasPrefix(frame.Function, "github.com/urnetwork/") {
			function := strings.TrimPrefix(frame.Function, "github.com/urnetwork/")
			if strings.HasSuffix(frame.File, "_test.go") {
				return "fixture: " + function
			}
			return function
		}
	}
	return "other"
}

// The memory profile by owner (runtime.MemProfile, which reports as of the
// last completed collection). Only exact while runtime.MemProfileRate is 1.
func readMemoryBoundIosDnsPathProfile(classify memoryBoundIosDnsPathClassifier) map[string]memoryBoundIosDnsPathSite {
	runtime.GC()
	runtime.GC()
	n, _ := runtime.MemProfile(nil, true)
	records := make([]runtime.MemProfileRecord, n+1024)
	n, ok := runtime.MemProfile(records, true)
	if !ok {
		n = len(records)
	}
	sites := map[string]memoryBoundIosDnsPathSite{}
	frameList := []runtime.Frame{}
	for _, record := range records[:n] {
		frameList = frameList[:0]
		frames := runtime.CallersFrames(record.Stack())
		for {
			frame, more := frames.Next()
			frameList = append(frameList, frame)
			if !more {
				break
			}
		}
		site := classify(frameList)
		s := sites[site]
		s.site = site
		s.allocByteCount += record.AllocBytes
		s.allocObjectCount += record.AllocObjects
		s.inUseByteCount += record.InUseBytes()
		sites[site] = s
	}
	return sites
}

// The sites' growth from before to after, the largest first by bytes.
func memoryBoundIosDnsPathSitesSince(after map[string]memoryBoundIosDnsPathSite, before map[string]memoryBoundIosDnsPathSite, inUse bool) []memoryBoundIosDnsPathSite {
	sites := []memoryBoundIosDnsPathSite{}
	for site, a := range after {
		b := before[site]
		d := memoryBoundIosDnsPathSite{
			site:             site,
			allocByteCount:   a.allocByteCount - b.allocByteCount,
			allocObjectCount: a.allocObjectCount - b.allocObjectCount,
			inUseByteCount:   a.inUseByteCount - b.inUseByteCount,
		}
		if d.allocByteCount != 0 || d.inUseByteCount != 0 {
			sites = append(sites, d)
		}
	}
	sort.Slice(sites, func(i int, j int) bool {
		if inUse {
			return sites[i].inUseByteCount > sites[j].inUseByteCount
		}
		return sites[i].allocByteCount > sites[j].allocByteCount
	})
	return sites
}

// Runs f with every allocation in the memory profile, under the lock the
// package's other profile readers take, and restores the rate after. A
// sampling interval drawn at the previous rate is spent first, so the window
// f measures is exact.
func withMemoryBoundIosDnsPathProfile(f func()) {
	timerAllocationProfileLock.Lock()
	defer timerAllocationProfileLock.Unlock()
	previousRate := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	defer func() {
		runtime.MemProfileRate = previousRate
	}()
	var wg sync.WaitGroup
	for range 4 * runtime.GOMAXPROCS(0) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			garbage := [][]byte{}
			for range 2 * 1024 {
				garbage = append(garbage, make([]byte, 1024))
			}
			runtime.KeepAlive(garbage)
		}()
	}
	wg.Wait()
	f()
}

// The goroutines of the caller's bubble by the function that created them.
func memoryBoundIosDnsPathBubbleGoroutines(t *testing.T) map[string]int {
	t.Helper()
	stacks := make([]byte, 1024*1024)
	for {
		n := runtime.Stack(stacks, true)
		if n < len(stacks) {
			stacks = stacks[:n]
			break
		}
		stacks = make([]byte, 2*len(stacks))
	}
	goroutines := strings.Split(string(stacks), "\n\n")
	header, _, _ := strings.Cut(goroutines[0], "\n")
	start := strings.Index(header, "synctest bubble ")
	if start < 0 {
		t.Fatalf("goroutine scan outside a synctest bubble: %s", header)
	}
	bubble := header[start:]
	bubble = bubble[:strings.IndexAny(bubble, "],")]
	creators := map[string]int{}
	for _, goroutine := range goroutines[1:] {
		lines := strings.Split(goroutine, "\n")
		if !strings.Contains(lines[0], bubble+"]") && !strings.Contains(lines[0], bubble+",") {
			continue
		}
		creator := "unknown"
		for _, line := range lines {
			if after, ok := strings.CutPrefix(line, "created by "); ok {
				creator, _, _ = strings.Cut(after, " in goroutine")
			}
		}
		creators[strings.TrimPrefix(creator, "github.com/urnetwork/")] += 1
	}
	return creators
}

func memoryBoundIosDnsPathGoroutineCount(creators map[string]int) int {
	count := 0
	for _, n := range creators {
		count += n
	}
	return count
}

// The goroutines that are the fixture's own: the http client's timer
// goroutine for a transport it does not know (setRequestCancel; the device's
// transport is its own and starts none), and the synthetic servers'.
func memoryBoundIosDnsPathFixtureGoroutineCount(creators map[string]int) int {
	count := 0
	for creator, n := range creators {
		if strings.HasPrefix(creator, "net/http.setRequestCancel") {
			count += n
		}
	}
	return count
}

// The mux settings of the iOS packet tunnel's device for the synthetic
// servers: connect's defaults under the packet tunnel's process memory
// budget (call inside withMemoryBoundIosProcessMemoryBudget), the device's
// dns share as the MemoryTarget, and no host fallback, as the device's
// default preset has none.
func memoryBoundIosDnsPathConfigure(target *MemoryTarget) func(settings *UpgradeMuxSettings) {
	return func(settings *UpgradeMuxSettings) {
		settings.Dns.MemoryTarget = target
	}
}

// The synthetic stand-ins for the default resolver list: two operators, each
// a v4 and a v6 server, which the n-th-with-n-th rule pairs as the defaults
// pair theirs.
var memoryBoundIosDnsPathServersIpv4 = []string{dnsFailoverServerA, dnsFailoverServerB}
var memoryBoundIosDnsPathServersIpv6 = []string{dnsFailoverServerA6, dnsFailoverServerB6}

// The client queries of a burst of names, A and HTTPS for each, as a browser
// asks them, built before anything is measured. The ids start at firstId.
func memoryBoundIosDnsPathQueries(t *testing.T, prefix string, questionCount int, firstId int) [][]byte {
	t.Helper()
	packets := make([][]byte, 0, questionCount)
	for index := range questionCount {
		id := uint16(firstId + index)
		name := fmt.Sprintf("%s-%03d.example.", prefix, index/2)
		qType := []dnsmessage.Type{dnsmessage.TypeA, dnsTypeHttps}[index%2]
		query := testingDnsClientQuery(t, name, qType, id, false)
		packets = append(packets, ipOosPacket(&IpPath{
			Version:         4,
			Protocol:        IpProtocolUdp,
			SourceIp:        net.ParseIP(dnsFailoverClientIp),
			SourcePort:      20000 + int(id)%40000,
			DestinationIp:   net.ParseIP(dnsFailoverStandInIp),
			DestinationPort: 53,
		}, query))
	}
	return packets
}

// One held round's measures.
type memoryBoundIosDnsHeldRound struct {
	questionCount     int
	flightCount       int
	maxFlightCount    int
	maxHttpCount      int
	dialCount         int
	ledgerByteCount   int64
	retained          memoryBoundIosDnsPathSample
	goroutineCount    int
	fixtureGoroutines int
	creators          map[string]int
	sites             []memoryBoundIosDnsPathSite
	// the questions past the flight cap, dropped at attach, and what they
	// allocated
	droppedCount     int
	droppedAllocated memoryBoundIosDnsPathSample
}

// A burst of questions at a tunnel start: the tunnel carries nothing yet, so
// every DoH dial waits in its tls handshake (the server's end of each
// connection never reads), with the device's own http transport, its dial
// and its tls client in place. Rounds of no question (the control), 2 (one
// name, A and HTTPS) and 300 (150 names), held at that barrier: the flights
// are min(questions, MaxInflightQueries), and what the round retains, the
// live heap and the goroutine stacks it gained, must fit what the dns ledger
// charges (MemoryTarget.Used) and memoryBoundIosDnsPathAllowanceByteCount;
// under -race the heap alone is judged (judgedByteCount).
// Its goroutines must be bounded by the budget's counts, not by the
// questions: at most six a flight (a raw forward's outer, tunnel, fallback,
// stale and waiter workers and its fan-out's launcher) and two a request slot
// (the request and the http client's dial).
//
// The control round measures the reading's noise, the heap's and the stacks'
// apart (controlNoise). Per-site retention, from the memory profile, names
// what holds the bytes.
//
// Runs in a process of its own with one processor (allocationsInFreshProcess).
// The runtime has a collection worker for each processor, whose stack moves
// between 2 and 4 KiB from one collection to the next, and a cache of free
// stacks for each. With 3 to 12 processors the control's readings came out a
// segment apart in 12 of 480 runs, for 2 KiB of a worker's stack or less, and
// the 10 goroutines of 2 held questions, 112 KiB of stacks each time, read as
// anything from 3 to 7 segments, past the bound in 4.
func TestMemoryBoundIosDnsHeldQueriesFitTheDnsLedger(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	rounds := []memoryBoundIosDnsHeldRound{}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		withMemoryBoundIosDnsPathProfile(func() {
			// the readings' own lazy state, and the threads the rounds wake
			readMemoryBoundIosDnsPathSample()
			startMemoryBoundIosDnsPathThreads()
			// the first round builds the process's lazy tls state, a first
			// handshake's alone, and is not judged
			for roundIndex, questionCount := range []int{2, 0, 2, 300} {
				round := memoryBoundIosDnsHeldRound{questionCount: questionCount}
				target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
				dnsFailoverSynctest(t, func(t *testing.T) {
					servers := newDnsFailoverServers(t)
					harness := newDnsFailoverMux(t, servers, memoryBoundIosDnsPathServersIpv4, memoryBoundIosDnsPathServersIpv6, memoryBoundIosDnsPathConfigure(target))
					harness.order(dnsFailoverServerA, dnsFailoverServerA6, dnsFailoverServerB, dnsFailoverServerB6)
					// the device's transport, dialing into a tunnel that
					// carries nothing yet: the server's end never reads
					var pipeLock sync.Mutex
					serverConns := []net.Conn{}
					harness.cache.remoteClient.httpClient = httpClientWithDialer(
						harness.cache.settings,
						harness.cache.lifecycle.connDialContext(func(ctx context.Context, network string, address string) (net.Conn, error) {
							client, server := net.Pipe()
							pipeLock.Lock()
							defer pipeLock.Unlock()
							serverConns = append(serverConns, server)
							return client, nil
						}),
						&dohTlsNameCounts{},
						nil,
					)
					defer func() {
						pipeLock.Lock()
						defer pipeLock.Unlock()
						for _, conn := range serverConns {
							conn.Close()
						}
					}()
					defer harness.close()
					mux := harness.mux
					packets := memoryBoundIosDnsPathQueries(t, "held", questionCount, 1)
					synctest.Wait()
					creatorsBefore := memoryBoundIosDnsPathBubbleGoroutines(t)
					profileBefore := readMemoryBoundIosDnsPathProfile(memoryBoundIosDnsPathSiteOf)
					settleMemoryBoundIosDnsPathStacks()
					before := readMemoryBoundIosDnsPathSample()
					send := func(packets [][]byte) {
						for _, packet := range packets {
							if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, packet, 0) {
								t.Fatalf("a query was not claimed")
							}
						}
						synctest.Wait()
					}
					// the questions the flights admit, then those past the cap
					admittedCount := min(len(packets), mux.settings.Load().Dns.MaxInflightQueries)
					send(packets[:admittedCount])
					if admittedCount < len(packets) {
						droppedBefore := readMemoryBoundIosDnsPathSample()
						send(packets[admittedCount:])
						round.droppedCount = len(packets) - admittedCount
						round.droppedAllocated = readMemoryBoundIosDnsPathSample().since(droppedBefore)
					}
					round.retained = readMemoryBoundIosDnsPathSample().since(before)
					round.sites = memoryBoundIosDnsPathSitesSince(readMemoryBoundIosDnsPathProfile(memoryBoundIosDnsPathSiteOf), profileBefore, true)
					creatorsAfter := memoryBoundIosDnsPathBubbleGoroutines(t)
					round.creators = map[string]int{}
					for creator, n := range creatorsAfter {
						if d := n - creatorsBefore[creator]; d != 0 {
							round.creators[creator] = d
						}
					}
					round.goroutineCount = memoryBoundIosDnsPathGoroutineCount(round.creators)
					round.fixtureGoroutines = memoryBoundIosDnsPathFixtureGoroutineCount(round.creators)
					if 0 < questionCount {
						// the control's difference is judged as read
						round.retained = round.retained.withStackFloor(round.goroutineCount - round.fixtureGoroutines)
					}
					round.ledgerByteCount = int64(target.Used())
					round.maxFlightCount = mux.settings.Load().Dns.MaxInflightQueries
					round.maxHttpCount = cap(harness.cache.remoteClient.httpSem)
					round.flightCount = func() int {
						mux.inflightLock.Lock()
						defer mux.inflightLock.Unlock()
						return len(mux.inflight)
					}()
					round.dialCount = func() int {
						pipeLock.Lock()
						defer pipeLock.Unlock()
						return len(serverConns)
					}()
					runtime.KeepAlive(packets)
				})
				if 0 < roundIndex {
					rounds = append(rounds, round)
				}
			}
		})
	})
	for _, round := range rounds {
		if 0 < round.droppedCount {
			t.Logf("[memory-bound-ios] held dns questions=%d dropped=%d allocated=%d per_dropped=%d objects_per_dropped=%d",
				round.questionCount, round.droppedCount, round.droppedAllocated.allocByteCount,
				round.droppedAllocated.allocByteCount/int64(round.droppedCount), round.droppedAllocated.allocObjectCount/int64(round.droppedCount))
		}
		t.Logf("[memory-bound-ios] held dns questions=%d flights=%d/%d requests_reserved=%d/%d dials=%d ledger=%d heap=%d stacks=%d retained=%d goroutines=%d (fixture %d)",
			round.questionCount, round.flightCount, round.maxFlightCount, round.ledgerByteCount/int64(dohQueryReserveByteCount), round.maxHttpCount,
			round.dialCount, round.ledgerByteCount, round.retained.heapLiveByteCount, round.retained.stackByteCount,
			round.retained.retainedByteCount(), round.goroutineCount, round.fixtureGoroutines)
		if 0 < round.flightCount {
			t.Logf("[memory-bound-ios] held dns questions=%d per flight: retained=%d ledger=%d",
				round.questionCount, round.retained.retainedByteCount()/int64(round.flightCount), round.ledgerByteCount/int64(round.flightCount))
		}
		creators := []string{}
		for creator, n := range round.creators {
			creators = append(creators, fmt.Sprintf("%d %s", n, creator))
		}
		slices.Sort(creators)
		for _, creator := range creators {
			t.Logf("[memory-bound-ios]   goroutines %s", creator)
		}
		for i, site := range round.sites {
			if 16 <= i {
				break
			}
			t.Logf("[memory-bound-ios]   in use %8d %s", site.inUseByteCount, site.site)
		}
	}
	for _, round := range rounds {
		if round.flightCount != min(round.questionCount, round.maxFlightCount) {
			t.Errorf("%d flights for %d questions under a cap of %d", round.flightCount, round.questionCount, round.maxFlightCount)
		}
		if round.questionCount == 0 {
			if noise := round.retained.controlNoise(); noise != "" {
				t.Errorf("the control round's %s", noise)
			}
			continue
		}
		if bound := round.ledgerByteCount + memoryBoundIosDnsPathAllowanceByteCount; bound < round.retained.judgedByteCount() {
			t.Errorf("%d held questions (%d flights) retain %d bytes (heap %d, stacks %d%s), past the %d the dns ledger charges and the %d allowance",
				round.questionCount, round.flightCount, round.retained.judgedByteCount(), round.retained.heapLiveByteCount,
				round.retained.stackByteCount, memoryBoundIosDnsPathStacksJudged(), round.ledgerByteCount, memoryBoundIosDnsPathAllowanceByteCount)
		}
		goroutineBound := 6*round.maxFlightCount + 2*round.maxHttpCount
		if goroutineBound < round.goroutineCount-round.fixtureGoroutines {
			t.Errorf("%d held questions hold %d goroutines, past the %d the flight and request caps allow",
				round.questionCount, round.goroutineCount-round.fixtureGoroutines, goroutineBound)
		}
	}
}

// Synthetic DoH answers for the churn rounds, built before they are
// measured, so the transport's own cost is a lookup: every name answers A
// with one address and HTTPS with one ipv4hint, as a CDN origin does.
type memoryBoundIosDnsPathAnswers struct {
	t             *testing.T
	responseByKey map[dnsmessage.Question][]byte
	header        http.Header
}

func newMemoryBoundIosDnsPathAnswers(t *testing.T, prefixes []string, nameCount int) *memoryBoundIosDnsPathAnswers {
	t.Helper()
	answers := &memoryBoundIosDnsPathAnswers{
		t:             t,
		responseByKey: map[dnsmessage.Question][]byte{},
		header:        http.Header{"Content-Type": []string{"application/dns-message"}},
	}
	for _, prefix := range prefixes {
		for index := range nameCount {
			name := dnsmessage.MustNewName(fmt.Sprintf("%s-%03d.example.", prefix, index))
			answer := dnsFailoverAnswer{
				addrs:     []netip.Addr{netip.AddrFrom4([4]byte{203, 0, 113, byte(index)})},
				httpsHint: netip.AddrFrom4([4]byte{203, 0, 113, byte(index)}),
				ttl:       300,
			}
			for _, qType := range []dnsmessage.Type{dnsmessage.TypeA, dnsTypeHttps} {
				question := dnsmessage.Question{Name: name, Type: qType, Class: dnsmessage.ClassINET}
				answers.responseByKey[question] = dnsFailoverResponse(t, 0, question, answer)
			}
		}
	}
	return answers
}

func (self *memoryBoundIosDnsPathAnswers) roundTrip(request *http.Request) (*http.Response, error) {
	query := testingDohRequestQuery(self.t, request)
	var p dnsmessage.Parser
	if _, err := p.Start(query); err != nil {
		return nil, err
	}
	question, err := p.Question()
	if err != nil {
		return nil, err
	}
	response, ok := self.responseByKey[question]
	if !ok {
		return nil, fmt.Errorf("no answer for %s", question.Name)
	}
	return &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/2.0",
		ProtoMajor:    2,
		Header:        self.header,
		Body:          io.NopCloser(strings.NewReader(string(response))),
		ContentLength: int64(len(response)),
		Request:       request,
	}, nil
}

// One churn round's measures.
type memoryBoundIosDnsChurnRound struct {
	questionCount    int
	answeredCount    int
	requestCount     int
	dialCount        int
	allocated        memoryBoundIosDnsPathSample
	productByteCount int64
	fixtureByteCount int64
	sites            []memoryBoundIosDnsPathSite
}

// A page's burst of new names on a warm tunnel, each answered: what the mux,
// its resolver cache and the DoH client allocate a query, from the tun to the
// answer it delivers, beside the 16 KiB the dns ledger charges a DoH request
// for the lifetime of the request alone (dohQueryReserveByteCount). 300
// questions, A and HTTPS for 150 names, asked in rounds of the flight cap and
// answered before the next, after a warm-up round that leaves the mux warm
// and its lazy state built. The transport answers from prebuilt responses;
// its own allocations, and the http client's timer for a transport it does
// not know, are the fixture's, attributed by call site and set aside.
//
// A query must allocate at most memoryBoundIosDnsQueryAllocationByteCount:
// what it must allocate is its question, one DoH request (the query wire, its
// url and the http request), the response read, the answer it builds and the
// packet it delivers, a cache entry and a lookup record, about 4 KiB; the
// bound doubles that. The sites past it are named.
//
// It allocates 7.7-7.8 KB. It allocated 21.0-21.4 KB before the cache kept its
// server lists (dohServerLists), 16.9-17.0 KB before the request build,
// fan-out, pipeline and answer fixes, and 10.8-11.0 KB while each request was
// sent through http.Client.Do and admitted a second time inside its
// resolution, and each fan-out made a second context for its launches
// (sendDohRequest, dohCacheLifecycle.requestContext).
func TestMemoryBoundIosDnsQueryChurnFitsItsReservation(t *testing.T) {
	const nameCount = 150
	var round memoryBoundIosDnsChurnRound
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		withMemoryBoundIosDnsPathProfile(func() {
			readMemoryBoundIosDnsPathSample()
			target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
			dnsFailoverSynctest(t, func(t *testing.T) {
				answers := newMemoryBoundIosDnsPathAnswers(t, []string{"warm", "churn"}, nameCount)
				servers := newDnsFailoverServers(t)
				harness := newDnsFailoverMux(t, servers, memoryBoundIosDnsPathServersIpv4, memoryBoundIosDnsPathServersIpv6, memoryBoundIosDnsPathConfigure(target))
				harness.order(dnsFailoverServerA, dnsFailoverServerA6, dnsFailoverServerB, dnsFailoverServerB6)
				var requestCount int
				var requestLock sync.Mutex
				harness.cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
					requestLock.Lock()
					requestCount += 1
					requestLock.Unlock()
					return answers.roundTrip(request)
				})
				defer harness.close()
				mux := harness.mux
				// the device's lookup window takes every lookup (sdk
				// dnsLookupMuxChangedWithLock), so the mux records them
				removeLookupCallback := mux.AddDnsLookupCallback(func(lookups []*DnsLookup) {})
				defer removeLookupCallback()
				maxFlightCount := mux.settings.Load().Dns.MaxInflightQueries
				ask := func(packets [][]byte) {
					for start := 0; start < len(packets); start += maxFlightCount {
						for _, packet := range packets[start:min(start+maxFlightCount, len(packets))] {
							if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, packet, 0) {
								t.Fatalf("a query was not claimed")
							}
						}
						synctest.Wait()
					}
				}
				// the warm-up: the path proven, the lazy state built
				ask(memoryBoundIosDnsPathQueries(t, "warm", 2*nameCount, 1))
				packets := memoryBoundIosDnsPathQueries(t, "churn", 2*nameCount, 1+2*nameCount)
				repliesBefore := func() int {
					harness.stateLock.Lock()
					defer harness.stateLock.Unlock()
					return len(harness.replies)
				}()
				requestLock.Lock()
				requestsBefore := requestCount
				requestLock.Unlock()
				profileBefore := readMemoryBoundIosDnsPathProfile(memoryBoundIosDnsPathSiteOf)
				before := readMemoryBoundIosDnsPathSample()
				ask(packets)
				round.allocated = readMemoryBoundIosDnsPathSample().since(before)
				round.sites = memoryBoundIosDnsPathSitesSince(readMemoryBoundIosDnsPathProfile(memoryBoundIosDnsPathSiteOf), profileBefore, false)
				round.questionCount = len(packets)
				round.answeredCount = func() int {
					harness.stateLock.Lock()
					defer harness.stateLock.Unlock()
					return len(harness.replies) - repliesBefore
				}()
				requestLock.Lock()
				round.requestCount = requestCount - requestsBefore
				requestLock.Unlock()
				runtime.KeepAlive(packets)
			})
		})
	})
	for _, site := range round.sites {
		if strings.HasPrefix(site.site, "fixture: ") {
			round.fixtureByteCount += site.allocByteCount
		} else {
			round.productByteCount += site.allocByteCount
		}
	}
	perQuery := round.productByteCount / int64(max(1, round.answeredCount))
	t.Logf("[memory-bound-ios] dns churn questions=%d answered=%d doh_requests=%d allocated=%d (%d objects) fixture=%d path=%d per_query=%d reserved_per_request=%d bound=%d",
		round.questionCount, round.answeredCount, round.requestCount, round.allocated.allocByteCount, round.allocated.allocObjectCount,
		round.fixtureByteCount, round.productByteCount, perQuery, dohQueryReserveByteCount, memoryBoundIosDnsQueryAllocationByteCount)
	for i, site := range round.sites {
		if 24 <= i {
			break
		}
		t.Logf("[memory-bound-ios]   allocated %8d per_query %6d objects %6d %s", site.allocByteCount,
			site.allocByteCount/int64(max(1, round.answeredCount)), site.allocObjectCount, site.site)
	}
	if round.answeredCount != round.questionCount {
		t.Fatalf("%d of %d questions answered", round.answeredCount, round.questionCount)
	}
	if memoryBoundIosDnsQueryAllocationByteCount < perQuery {
		t.Errorf("an answered query allocates %d bytes on the dns path, past the %d it must allocate", perQuery, memoryBoundIosDnsQueryAllocationByteCount)
	}
}

// What one answered query must allocate on the dns path at most (see
// TestMemoryBoundIosDnsQueryChurnFitsItsReservation): twice the 4 KiB of its
// question, one DoH request, the response, the answer, the packet, a cache
// entry and a lookup record.
const memoryBoundIosDnsQueryAllocationByteCount = 8 * 1024
