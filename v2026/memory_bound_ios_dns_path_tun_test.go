package connect

// The upgrade mux's own gVisor stack at a tunnel start, at the iOS packet
// tunnel's 32/32 settings (memory_bound_ios_dns_path_test.go measures the
// rest of the dns path in a synctest bubble; gVisor's processors park outside
// what a bubble can see, so these rounds run on the real clock). The mux's
// tunnel DoH dials through the stack NewUpgradeMux builds (CreateTunWithResolver,
// upgradeMuxTunSettings) into a tunnel that carries nothing yet: the upstream
// takes every packet and answers none, so each dial waits for its SYN's
// answer, as on a phone whose window has no exit yet. A round's barrier is
// quiescence: every goroutine but the test's is parked, which it reaches once
// each admitted request has sent its SYN and every flight has parked.

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"

	"github.com/urnetwork/connect/v2026/protocol"
)

// Waits until every goroutine but the caller's is parked, twice in a row,
// yielding between looks. Fails the test when that takes more looks than a
// quiet process needs.
func waitMemoryBoundIosDnsPathQuiescent(t *testing.T) {
	t.Helper()
	stacks := make([]byte, 4*1024*1024)
	quiet := 0
	for range 100000 {
		runtime.Gosched()
		n := runtime.Stack(stacks, true)
		goroutines := strings.Split(string(stacks[:n]), "\n\n")
		busy := false
		for _, goroutine := range goroutines[1:] {
			header, _, _ := strings.Cut(goroutine, "\n")
			if strings.Contains(header, "[running") || strings.Contains(header, "[runnable") || strings.Contains(header, "[syscall") {
				busy = true
				break
			}
		}
		if busy {
			quiet = 0
			continue
		}
		quiet += 1
		if 2 <= quiet {
			return
		}
	}
	t.Fatal("the process never quiesced")
}

// The process's goroutines by the function that created them.
func memoryBoundIosDnsPathGoroutines() map[string]int {
	stacks := make([]byte, 4*1024*1024)
	for {
		n := runtime.Stack(stacks, true)
		if n < len(stacks) {
			stacks = stacks[:n]
			break
		}
		stacks = make([]byte, 2*len(stacks))
	}
	creators := map[string]int{}
	for _, goroutine := range strings.Split(string(stacks), "\n\n")[1:] {
		creator := "unknown"
		for _, line := range strings.Split(goroutine, "\n") {
			if after, ok := strings.CutPrefix(line, "created by "); ok {
				creator, _, _ = strings.Cut(after, " in goroutine")
			}
		}
		creators[strings.TrimPrefix(creator, "github.com/urnetwork/")] += 1
	}
	return creators
}

// gVisor's (any frame of gvisor.dev, named by its innermost gVisor function),
// else the nearest connect function (memoryBoundIosDnsPathSiteOf).
func memoryBoundIosDnsPathTunSiteOf(frames []runtime.Frame) string {
	for _, frame := range frames {
		if strings.HasPrefix(frame.Function, "gvisor.dev/gvisor/") {
			return "gvisor: " + strings.TrimPrefix(frame.Function, "gvisor.dev/gvisor/pkg/")
		}
	}
	return memoryBoundIosDnsPathSiteOf(frames)
}

// One round's measures.
type memoryBoundIosDnsTunRound struct {
	questionCount      int
	flightCount        int
	maxFlightCount     int
	maxHttpCount       int
	dialCount          int
	connectingCount    uint64
	ledgerByteCount    int64
	retained           memoryBoundIosDnsPathSample
	goroutineCount     int
	gvisorGoroutines   int
	creators           map[string]int
	sites              []memoryBoundIosDnsPathSite
	gvisorByteCount    int64
	tcpReceiveBuffer   tcpip.TCPReceiveBufferSizeRangeOption
	tcpSendBuffer      tcpip.TCPSendBufferSizeRangeOption
	idleGvisorRoutines int
}

// A burst of questions at a tunnel start through the mux NewUpgradeMux builds,
// its gVisor stack included: the device's dns share as its MemoryTarget, the
// synthetic stand-ins for the default resolvers, and a tunnel that carries
// nothing yet. Rounds of no question (the control), 2 and 300 (A and HTTPS
// for 1 and 150 names), each on a mux of its own after one warm-up round that
// builds the process's lazy state: the flights are min(questions,
// MaxInflightQueries), and what the round retains past its quiet start, heap
// and goroutine stacks, must fit what the dns ledger charges and
// memoryBoundIosDnsPathAllowanceByteCount; under -race the heap alone is
// judged (judgedByteCount). What the gVisor stack holds is
// named apart: the in-use bytes allocated under a gVisor frame, its
// goroutines, its connecting endpoints, which the connections' charges cover
// (dohConnReserveByteCount), and the tcp buffer ranges the mux's settings give
// it: what an open connection buffers in them no ledger charges, and they do
// not scale with the memory budget (upgradeMuxTunSettings). Runs in a process
// of its own (allocationsInFreshProcess), so the live heap, the stacks and the
// memory profile a round reads are its own.
func TestMemoryBoundIosDnsHeldQueriesThroughTheTunStackFitTheDnsLedger(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	rounds := []memoryBoundIosDnsTunRound{}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		withMemoryBoundIosDnsPathProfile(func() {
			// the readings' own lazy state, and the threads the rounds wake
			readMemoryBoundIosDnsPathSample()
			startMemoryBoundIosDnsPathThreads()
			for roundIndex, questionCount := range []int{2, 0, 2, 300} {
				round := memoryBoundIosDnsTunRound{questionCount: questionCount}
				target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
				settings := DefaultUpgradeMuxSettings()
				settings.Dns.MemoryTarget = target
				settings.Dns.Resolver = &DnsResolverSettings{
					EnableRemoteDoh:       true,
					DnsUpgradeMaskAddress: DefaultDnsUpgradeMaskAddress,
					RemoteDohUrlsIpv4:     memoryBoundIosDnsPathServersIpv4,
					RemoteDohUrlsIpv6:     memoryBoundIosDnsPathServersIpv6,
				}
				settings.Dns.Fallback = nil
				ctx, cancel := context.WithCancel(context.Background())
				mux, err := NewUpgradeMux(ctx, TransferPath{}, protocol.ProvideMode_Network, 0, func(TransferPath, protocol.ProvideMode, *IpPath, []byte) {}, settings, NewNoopLogger())
				if err != nil {
					t.Fatal(err)
				}
				// a tunnel that carries nothing yet: every packet taken, none answered
				var synLock sync.Mutex
				syns := map[string]bool{}
				mux.SetUpstream(func(source TransferPath, provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool {
					ipPath, err := ParseIpPath(packet)
					if err != nil || ipPath.Protocol != IpProtocolTcp {
						return true
					}
					synLock.Lock()
					defer synLock.Unlock()
					syns[fmt.Sprintf("%s|%d|%s|%d", ipPath.SourceIp, ipPath.SourcePort, ipPath.DestinationIp, ipPath.DestinationPort)] = true
					return true
				})
				packets := memoryBoundIosDnsPathQueries(t, fmt.Sprintf("tun%d", roundIndex), questionCount, 1)
				stack := mux.mux.tun.stack
				// the servers in a fixed order, as dnsFailoverMux.order fixes it,
				// so a lookup launches the same fan-out on every run
				func() {
					cache, _ := mux.activeTunnelDohCache()
					draws := map[string]float64{}
					for i, dohUrl := range []string{dnsFailoverServerA, dnsFailoverServerA6, dnsFailoverServerB, dnsFailoverServerB6} {
						draws[dohUrl] = 0.9 - 0.1*float64(i)
					}
					stats := cache.remoteClient.stats
					stats.lock.Lock()
					defer stats.lock.Unlock()
					stats.draw = func(dohUrl string) float64 {
						return draws[dohUrl]
					}
				}()
				waitMemoryBoundIosDnsPathQuiescent(t)
				creatorsBefore := memoryBoundIosDnsPathGoroutines()
				for creator, n := range creatorsBefore {
					if strings.HasPrefix(creator, "gvisor.dev/") {
						round.idleGvisorRoutines += n
					}
				}
				profileBefore := readMemoryBoundIosDnsPathProfile(memoryBoundIosDnsPathTunSiteOf)
				settleMemoryBoundIosDnsPathStacks()
				before := readMemoryBoundIosDnsPathSample()
				for _, packet := range packets {
					if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, packet, 0) {
						t.Fatalf("a query was not claimed")
					}
				}
				waitMemoryBoundIosDnsPathQuiescent(t)
				round.retained = readMemoryBoundIosDnsPathSample().since(before)
				round.sites = memoryBoundIosDnsPathSitesSince(readMemoryBoundIosDnsPathProfile(memoryBoundIosDnsPathTunSiteOf), profileBefore, true)
				creatorsAfter := memoryBoundIosDnsPathGoroutines()
				round.creators = map[string]int{}
				for creator, n := range creatorsAfter {
					if d := n - creatorsBefore[creator]; d != 0 {
						round.creators[creator] = d
						round.goroutineCount += d
						if strings.HasPrefix(creator, "gvisor.dev/") {
							round.gvisorGoroutines += d
						}
					}
				}
				round.retained = round.retained.withStackFloor(round.goroutineCount)
				for _, site := range round.sites {
					if strings.HasPrefix(site.site, "gvisor: ") {
						round.gvisorByteCount += site.inUseByteCount
					}
				}
				round.ledgerByteCount = int64(target.Used())
				round.maxFlightCount = mux.settings.Load().Dns.MaxInflightQueries
				cache, _ := mux.activeTunnelDohCache()
				round.maxHttpCount = cap(cache.remoteClient.httpSem)
				round.flightCount = func() int {
					mux.inflightLock.Lock()
					defer mux.inflightLock.Unlock()
					return len(mux.inflight)
				}()
				round.dialCount = func() int {
					synLock.Lock()
					defer synLock.Unlock()
					return len(syns)
				}()
				round.connectingCount = stack.Stats().TCP.ActiveConnectionOpenings.Value()
				stack.TransportProtocolOption(tcp.ProtocolNumber, &round.tcpReceiveBuffer)
				stack.TransportProtocolOption(tcp.ProtocolNumber, &round.tcpSendBuffer)
				runtime.KeepAlive(packets)
				cancel()
				mux.Close()
				if err := mux.WaitForPump(context.Background()); err != nil {
					t.Fatal(err)
				}
				if 0 < roundIndex {
					rounds = append(rounds, round)
				}
			}
		})
	})
	for _, round := range rounds {
		t.Logf("[memory-bound-ios] tun dns questions=%d flights=%d/%d requests_reserved=%d/%d syns=%d tcp_openings=%d ledger=%d heap=%d stacks=%d retained=%d gvisor_heap=%d goroutines=%d gvisor_goroutines=%d (idle stack %d) tcp_rcv=%+v tcp_snd=%+v",
			round.questionCount, round.flightCount, round.maxFlightCount, round.ledgerByteCount/int64(dohQueryReserveByteCount), round.maxHttpCount,
			round.dialCount, round.connectingCount, round.ledgerByteCount, round.retained.heapLiveByteCount, round.retained.stackByteCount,
			round.retained.retainedByteCount(), round.gvisorByteCount, round.goroutineCount, round.gvisorGoroutines, round.idleGvisorRoutines,
			round.tcpReceiveBuffer, round.tcpSendBuffer)
		creators := []string{}
		for creator, n := range round.creators {
			creators = append(creators, fmt.Sprintf("%d %s", n, creator))
		}
		slices.Sort(creators)
		for _, creator := range creators {
			t.Logf("[memory-bound-ios]   goroutines %s", creator)
		}
		sites := slices.Clone(round.sites)
		sort.SliceStable(sites, func(i int, j int) bool { return sites[i].inUseByteCount > sites[j].inUseByteCount })
		for i, site := range sites {
			if 20 <= i {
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
			continue
		}
		// six a flight (memoryBoundIosDnsHeldRound's) and four a request
		// slot: the request, the http client's dial and the tun dial's two
		// race workers (raceTunDialContext, dialAddrsRaceWithResolution)
		if goroutineBound := 6*round.maxFlightCount + 4*round.maxHttpCount; goroutineBound < round.goroutineCount {
			t.Errorf("%d held questions hold %d goroutines through the tun stack, past the %d the flight and request caps allow",
				round.questionCount, round.goroutineCount, goroutineBound)
		}
		if bound := round.ledgerByteCount + memoryBoundIosDnsPathAllowanceByteCount; bound < round.retained.judgedByteCount() {
			t.Errorf("%d held questions (%d flights, %d dials) retain %d bytes through the tun stack (heap %d, of it gVisor %d; stacks %d%s), past the %d the dns ledger charges and the %d allowance",
				round.questionCount, round.flightCount, round.dialCount, round.retained.judgedByteCount(), round.retained.heapLiveByteCount,
				round.gvisorByteCount, round.retained.stackByteCount, memoryBoundIosDnsPathStacksJudged(), round.ledgerByteCount, memoryBoundIosDnsPathAllowanceByteCount)
		}
	}
}
