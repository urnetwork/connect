package connect

// A DoH fan-out's bookkeeping (dohClient.queryResultPass and forwardRawPass):
// the servers it launched and those that answered, the order it launches
// them in, and the results it merges. Each kept scratch of every lookup and
// forward on the tunnel's dns path, about 1 KB of it, which
// memory_bound_ios_dns_path_test.go's churn tests found (owner 2026-12-17:
// every per-operation scratch allocation is bounded and counted).

import (
	"fmt"
	"math"
	mathrand "math/rand/v2"
	"net/http"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// The site of an allocation of a fan-out's bookkeeping, or "other": the
// stall list's launch and answer records, the order's sort, the merge of a
// lookup's results, and the empty result a request built before its answer.
func dohFanOutScratchSiteOf(frames []runtime.Frame) string {
	for i, frame := range frames {
		function, ok := strings.CutPrefix(frame.Function, "github.com/urnetwork/connect.")
		if !ok {
			switch frame.Function {
			case "sort.Slice":
				return "fan-out scratch: sort.Slice"
			case "maps.Copy[...]":
				if i+1 < len(frames) && frames[i+1].Function == "github.com/urnetwork/connect.(*dohClient).queryResultPass" {
					return "fan-out scratch: maps.Copy in queryResultPass"
				}
			}
			continue
		}
		switch function {
		case "(*dohFanOutStalls).launched", "(*dohFanOutStalls).completed":
			return "fan-out scratch: " + function
		case "newDohQueryResult":
			if i+1 < len(frames) && frames[i+1].Function == "github.com/urnetwork/connect.(*dohClient).queryWireDetailed" {
				return "fan-out scratch: newDohQueryResult in queryWireDetailed"
			}
		}
	}
	return "other"
}

// A lookup's and a forward's fan-out allocate none of the bookkeeping they
// kept before (dohFanOutScratchSiteOf). For 64 names, each looked up (A) and
// forwarded (HTTPS) on a warm cache of two synthetic operators on both
// families, answered by the synthetic transport: the bytes allocated under
// those sites, from the memory profile, must be zero. Before, a fan-out
// recorded its launched and answered servers in two maps (two map groups,
// 416 bytes), sorted its order with sort.Slice (its reflection swapper, 80
// bytes), copied a lookup's first answer into a map of its own (a 288-byte
// group), and each request built an empty result it dropped for its answer's
// (112 bytes). Runs in a process of its own (allocationsInFreshProcess).
func TestDohFanOutKeepsNoScratchBookkeeping(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const nameCount = 64
	cache := NewDohCache(dohServerListsTestSettings(func() bool { return false }))
	defer cache.Close()
	answers := newMemoryBoundIosDnsPathAnswers(t, []string{"warm", "churn"}, nameCount)
	cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		return answers.roundTrip(request)
	})
	ask := func(prefix string) int {
		answered := 0
		for index := range nameCount {
			domain := fmt.Sprintf("%s-%03d.example", prefix, index)
			if 0 < len(cache.Query(t.Context(), "A", domain)) {
				answered += 1
			}
			if _, usable := cache.Forward(t.Context(), dnsTypeHttps, domain); usable {
				answered += 1
			}
		}
		return answered
	}
	if answered := ask("warm"); answered != 2*nameCount {
		t.Fatalf("warm-up: %d of %d queries answered", answered, 2*nameCount)
	}
	var answered int
	var sites []memoryBoundIosDnsPathSite
	withMemoryBoundIosDnsPathProfile(func() {
		before := readMemoryBoundIosDnsPathProfile(dohFanOutScratchSiteOf)
		answered = ask("churn")
		sites = memoryBoundIosDnsPathSitesSince(readMemoryBoundIosDnsPathProfile(dohFanOutScratchSiteOf), before, false)
	})
	if answered != 2*nameCount {
		t.Fatalf("%d of %d queries answered", answered, 2*nameCount)
	}
	scratchByteCount := int64(0)
	for _, site := range sites {
		if !strings.HasPrefix(site.site, "fan-out scratch: ") {
			continue
		}
		scratchByteCount += site.allocByteCount
		t.Logf("%s: %d bytes, %d objects, %d a query", site.site, site.allocByteCount, site.allocObjectCount, site.allocByteCount/int64(answered))
	}
	t.Logf("queries=%d fan-out scratch=%d (%d a query)", answered, scratchByteCount, scratchByteCount/int64(answered))
	if scratchByteCount != 0 {
		t.Errorf("%d queries allocated %d bytes of fan-out bookkeeping, %d a query, want none",
			answered, scratchByteCount, scratchByteCount/int64(answered))
	}
}

// The launch order is the one sort.Slice sorted: for lists of every size a
// fan-out takes and past the stack's buffer, with stalled servers and with
// draws that tie, the order is the reference's, element for element.
func TestServerStatsOrderIsSortSlices(t *testing.T) {
	// the order as it was sorted before: sort.Slice over the same weights
	reference := func(stats *serverStats, urls []string, now time.Time) []string {
		type weighted struct {
			url     string
			key     float64
			stalled bool
		}
		ordered := append([]string{}, urls...)
		ws := make([]weighted, len(ordered))
		stats.lock.Lock()
		for i, url := range ordered {
			weight := dohServerWeightFloor + stats.scoreLocked(url, now)
			u := stats.draw(url)
			if u <= 0 {
				u = math.SmallestNonzeroFloat64
			}
			ws[i] = weighted{url: url, key: math.Pow(u, 1/weight), stalled: stats.stalledLocked(url, now)}
		}
		stats.lock.Unlock()
		sort.Slice(ws, func(i, j int) bool {
			if ws[i].stalled != ws[j].stalled {
				return !ws[i].stalled
			}
			return ws[i].key > ws[j].key
		})
		for i := range ws {
			ordered[i] = ws[i].url
		}
		return ordered
	}
	// deterministic draws for the comparison, so both sorts see the same keys
	random := mathrand.New(mathrand.NewPCG(1, 2))
	now := time.Now()
	for _, n := range []int{2, 3, 4, 8, 12, 13, 16, 17, 40} {
		for round := range 20 {
			urls := make([]string, n)
			for i := range urls {
				urls[i] = fmt.Sprintf("https://doh-%02d.example/dns-query", i)
			}
			stats := newServerStats(DefaultDohSettings())
			draws := map[string]float64{}
			for _, url := range urls {
				// a few distinct draws, so keys tie
				draws[url] = float64(1+random.IntN(3)) / 4
				switch random.IntN(4) {
				case 0:
					stats.record(url, true)
				case 1:
					stats.record(url, false)
				case 2:
					stats.recordStall(url)
				}
			}
			stats.draw = func(url string) float64 {
				return draws[url]
			}
			want := reference(stats, urls, now)
			if got := stats.orderAt(urls, now); !slices.Equal(got, want) {
				t.Errorf("%d servers, round %d: order %v, want %v", n, round, got, want)
			}
		}
	}
}
