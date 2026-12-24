package connect

// The mux's dns pipelines (UpgradeMux.startDnsPipeline and
// startRawForwardPipeline) build the state of the workers a question has:
// the tunnel worker always, the local fallback and the stale answer timer
// when they run. The context that ends those two workers at any answer and
// the channel the tunnel worker tells them it answered on were built for
// every question, which memory_bound_ios_dns_path_test.go's churn tests found
// (owner 2026-12-17: every per-operation scratch allocation is bounded and
// counted).

import (
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The pipelines whose scratch is measured, by function: the address
// pipeline, and the raw forward's coordinator.
var dnsPipelineFunctions = map[string]string{
	"github.com/urnetwork/connect/v2026.(*UpgradeMux).startDnsPipeline":              "startDnsPipeline",
	"github.com/urnetwork/connect/v2026.(*UpgradeMux).startRawForwardPipeline.func1": "startRawForwardPipeline",
}

// The site of an allocation of the state only a fallback or stale worker
// uses, or "other": the answered context (context.WithCancel, called by a
// pipeline whose question has a resolve timeout, so its own context is
// context.WithTimeout's), and a channel the address pipeline makes in its own
// frame (the tunnel's signal; its workers report through the flight, not a
// channel).
func dnsPipelineScratchSiteOf(frames []runtime.Frame) string {
	for i, frame := range frames {
		if strings.HasPrefix(frame.Function, "runtime.") {
			continue
		}
		if frame.Function == "github.com/urnetwork/connect/v2026.(*UpgradeMux).startDnsPipeline" && 0 < i && frames[i-1].Function == "runtime.makechan" {
			return "pipeline scratch: a channel in startDnsPipeline"
		}
		if frame.Function == "context.WithCancel" && i+1 < len(frames) {
			if pipeline, ok := dnsPipelineFunctions[frames[i+1].Function]; ok {
				return "pipeline scratch: an answered context in " + pipeline
			}
		}
		if !strings.HasPrefix(frame.Function, "context.") {
			return "other"
		}
	}
	return "other"
}

// Questions whose flights have the tunnel worker alone, as the iOS device's
// have (no host fallback, no stale answer), build none of the other workers'
// state: for 32 names asked A and HTTPS and answered, the bytes allocated for
// an answered context in either pipeline and for a channel in the address
// pipeline's own frame (dnsPipelineScratchSiteOf), from the memory profile,
// must be zero. Before, every question built an answered context, a context
// under its query's, and a channel for the tunnel worker to tell workers it
// did not have that it answered. Runs in a process of its own
// (allocationsInFreshProcess), in a synctest bubble.
func TestDnsPipelinesBuildNoStateForAbsentWorkers(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const nameCount = 32
	var answeredCount int
	var questionCount int
	var sites []memoryBoundIosDnsPathSite
	dnsFailoverSynctest(t, func(t *testing.T) {
		answers := newMemoryBoundIosDnsPathAnswers(t, []string{"warm", "churn"}, nameCount)
		servers := newDnsFailoverServers(t)
		harness := newDnsFailoverMux(t, servers, memoryBoundIosDnsPathServersIpv4, memoryBoundIosDnsPathServersIpv6, nil)
		harness.order(dnsFailoverServerA, dnsFailoverServerA6, dnsFailoverServerB, dnsFailoverServerB6)
		harness.cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return answers.roundTrip(request)
		})
		defer harness.close()
		mux := harness.mux
		if mux.fallbackDohCache.Load() != nil {
			t.Fatalf("the harness has a host fallback")
		}
		maxFlightCount := mux.settings.Load().Dns.MaxInflightQueries
		send := func(packets [][]byte) {
			for start := 0; start < len(packets); start += maxFlightCount {
				for _, packet := range packets[start:min(start+maxFlightCount, len(packets))] {
					if !mux.SendPacket(TransferPath{}, protocol.ProvideMode_Network, packet, 0) {
						t.Fatalf("a query was not claimed")
					}
				}
				synctest.Wait()
			}
		}
		replies := func() int {
			harness.stateLock.Lock()
			defer harness.stateLock.Unlock()
			return len(harness.replies)
		}
		send(memoryBoundIosDnsPathQueries(t, "warm", 2*nameCount, 1))
		packets := memoryBoundIosDnsPathQueries(t, "churn", 2*nameCount, 1+2*nameCount)
		repliesBefore := replies()
		withMemoryBoundIosDnsPathProfile(func() {
			before := readMemoryBoundIosDnsPathProfile(dnsPipelineScratchSiteOf)
			send(packets)
			sites = memoryBoundIosDnsPathSitesSince(readMemoryBoundIosDnsPathProfile(dnsPipelineScratchSiteOf), before, false)
		})
		questionCount = len(packets)
		answeredCount = replies() - repliesBefore
	})
	if answeredCount != questionCount {
		t.Fatalf("%d of %d questions answered", answeredCount, questionCount)
	}
	scratchByteCount := int64(0)
	for _, site := range sites {
		if !strings.HasPrefix(site.site, "pipeline scratch: ") {
			continue
		}
		scratchByteCount += site.allocByteCount
		t.Logf("%s: %d bytes, %d objects", site.site, site.allocByteCount, site.allocObjectCount)
	}
	t.Logf("questions=%d pipeline scratch=%d (%d a question)", questionCount, scratchByteCount, scratchByteCount/int64(questionCount))
	if scratchByteCount != 0 {
		t.Errorf("%d questions allocated %d bytes of state for workers they did not have, %d a question, want none",
			questionCount, scratchByteCount, scratchByteCount/int64(questionCount))
	}
}

// A forwarded question with the tunnel worker alone holds one goroutine of
// its pipeline's while it waits, not three. Root cause: every raw forward
// started a goroutine for its tunnel worker and another that only closed the
// results channel after it, so at the iOS packet tunnel's start a held HTTPS
// question kept two goroutines' stacks for nothing. Held at a stalled exit in
// a synctest bubble, the pipeline's goroutines are counted by the function
// that created them.
func TestDnsRawForwardWithTheTunnelWorkerAloneHoldsOneGoroutine(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverStalledExit)
		servers.stall(dnsFailoverStalledExit)
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, nil)
		defer harness.close()
		const questionCount = 4
		for index := range questionCount {
			harness.send(fmt.Sprintf("held-%d.example", index), dnsTypeHttps, uint16(0x0801+index))
		}
		synctest.Wait()
		pipelineGoroutineCount := 0
		for creator, n := range memoryBoundIosDnsPathBubbleGoroutines(t) {
			if strings.Contains(creator, "startRawForwardPipeline") {
				pipelineGoroutineCount += n
			}
		}
		if pipelineGoroutineCount != questionCount {
			t.Fatalf("DNS_RAW_FORWARD_EXTRA_GOROUTINES: %d held questions keep %d pipeline goroutines, want one each", questionCount, pipelineGoroutineCount)
		}
	})
}
