package connect

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Asks a page's names as a browser does, A, AAAA and HTTPS for each and
// openNameCount names at a time, and returns when all are answered. Each name
// has an address of its own under subnet. Returns the next free query id.
func askDnsPageNames(t *testing.T, servers *dnsFailoverServers, harness *dnsFailoverMux, prefix string, subnet byte, nameCount int, openNameCount int, id uint16) uint16 {
	t.Helper()
	const patience = 30 * time.Second
	openNames := map[int][]uint16{}
	nextNameIndex := 0
	startTime := time.Now()
	for nextNameIndex < nameCount || 0 < len(openNames) {
		if patience < time.Since(startTime) {
			t.Fatalf("%d of the %d names of %s had no answer after %v", nameCount-nextNameIndex+len(openNames), nameCount, prefix, patience)
		}
		for len(openNames) < openNameCount && nextNameIndex < nameCount {
			name := fmt.Sprintf("%s-%03d.example", prefix, nextNameIndex)
			servers.answer(name, dnsFailoverAnswer{
				addrs: []netip.Addr{
					netip.AddrFrom4([4]byte{198, 18, subnet, byte(nextNameIndex)}),
					netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 14: subnet, 15: byte(nextNameIndex)}),
				},
				httpsHint: netip.AddrFrom4([4]byte{198, 18, subnet, byte(nextNameIndex)}),
				ttl:       3000,
			})
			for _, qType := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsTypeHttps} {
				harness.send(name, qType, id)
				openNames[nextNameIndex] = append(openNames[nextNameIndex], id)
				id += 1
			}
			nextNameIndex += 1
		}
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		for nameIndex, questionIds := range openNames {
			answeredCount := 0
			for _, questionId := range questionIds {
				if _, ok := harness.reply(questionId); ok {
					answeredCount += 1
				}
			}
			if answeredCount == len(questionIds) {
				delete(openNames, nameIndex)
			}
		}
	}
	return id
}

// Root cause: every cached answer made room for the questions in flight. Each
// counts 16 KiB and more in the dns target, so the questions of a large page took
// most of it while they were out, and the answers of every page before it went,
// about half a KiB each. The next page asked for all of its names again, a round
// trip and more before it could connect. Pinned, on the packet tunnel's dns
// share: after a page of 200 names, 64 of them open at a time, the 40 names asked
// before it are answered from the cache, at once and without a request, and their
// addresses still have their names.
func TestDnsAnswersOfEarlierPagesOutliveALargePage(t *testing.T) {
	const earlierNameCount = 40
	const roundTripTime = 100 * time.Millisecond
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		dnsFailoverSynctest(t, func(t *testing.T) {
			servers := newDnsFailoverServers(t)
			servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
			servers.ride(dnsFailoverServerB, dnsFailoverHealthyExit)
			harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, func(settings *UpgradeMuxSettings) {
				settings.Dns.MemoryTarget = NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
				// every question of the large page is held, none is dropped
				settings.Dns.MaxWaitingQueries = 256
			})
			defer harness.close()
			harness.warm(9000)
			harness.cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
				select {
				case <-time.After(roundTripTime):
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
				return servers.roundTrip(request)
			})

			id := askDnsPageNames(t, servers, harness, "earlier", 1, earlierNameCount, 8, 1)
			id = askDnsPageNames(t, servers, harness, "large", 2, 200, 64, id)
			synctest.Wait()

			namelessCount := 0
			for nameIndex := range earlierNameCount {
				addr := netip.AddrFrom4([4]byte{198, 18, 1, byte(nameIndex)})
				if len(harness.mux.reverse.serverNames(addr.String())) == 0 {
					namelessCount += 1
				}
			}
			if namelessCount != 0 {
				t.Errorf("%d of the %d addresses named before the large page have no name after it", namelessCount, earlierNameCount)
			}
			requestCount := len(servers.recorded())
			startTime := time.Now()
			askDnsPageNames(t, servers, harness, "earlier", 1, earlierNameCount, earlierNameCount, id)
			if askedAgainCount := len(servers.recorded()) - requestCount; askedAgainCount != 0 {
				t.Errorf("%d requests were made for the %d names asked before the large page, want none", askedAgainCount, earlierNameCount)
			}
			if answerTime := time.Since(startTime); roundTripTime <= answerTime {
				t.Errorf("the names asked before the large page were answered after %v, want at once", answerTime)
			}
		})
	})
}

// A dns target that holds more than its capacity, as a burst of questions
// leaves it, neither takes a cache's newest answers nor keeps new ones out:
// they stay up to three eighths of the cache's byte cap, are counted in the
// target, and past that the oldest go first. Answers past those, taken while the
// target had room, give way to the work in flight.
func TestDohCacheKeepsItsNewestAnswersInAFullDnsTarget(t *testing.T) {
	const cacheMaxByteCount = ByteCount(64 * 1024)
	const keptByteCount = ByteCount(24 * 1024)
	synctest.Test(t, func(t *testing.T) {
		target := NewMemoryTarget(mib(1))
		addressCount := &atomic.Int32{}
		addressCount.Store(2)
		cache := newDohCacheTargetTestCache(t, target, addressCount, func(settings *DohSettings) {
			settings.CacheMaxEntries = 4096
			settings.CacheMaxByteCount = cacheMaxByteCount
		})
		defer cache.Close()
		nextNameIndex := 0
		resolve := func(count int) {
			for range count {
				// a millisecond apart: the oldest answer goes first
				time.Sleep(time.Millisecond)
				dohCacheTargetTestResolve(t, cache, fmt.Sprintf("kept-%04d.example", nextNameIndex))
				nextNameIndex += 1
			}
		}
		// the cache holds count answers, the newest, within the bytes given
		check := func(label string, minByteCount ByteCount, maxByteCount ByteCount, otherByteCount ByteCount) {
			t.Helper()
			synctest.Wait()
			answerCount, byteCount := dohCacheTargetTestCached(cache)
			if byteCount < minByteCount || maxByteCount < byteCount {
				t.Errorf("%s: %d answers of %d bytes are kept, want %d to %d bytes", label, answerCount, byteCount, minByteCount, maxByteCount)
			}
			if used := target.Used(); used != byteCount+otherByteCount {
				t.Errorf("%s: the target counts %d bytes, want the answers' %d and %d", label, used, byteCount, otherByteCount)
			}
			for index := nextNameIndex - answerCount; index < nextNameIndex; index += 1 {
				if testingDohCacheEntry(cache, "A", fmt.Sprintf("kept-%04d.example", index)) == nil {
					t.Errorf("%s: answer %d of %d is gone, one of the %d newest", label, index, nextNameIndex, answerCount)
				}
			}
		}
		// the slack of one answer, which leaves or fits whole
		const answerByteCount = ByteCount(1024)

		// a target with room: the whole byte cap fills
		resolve(300)
		check("with room", cacheMaxByteCount-answerByteCount, cacheMaxByteCount, 0)

		// more than the capacity in flight: the kept part stays
		inFlightByteCount := 2 * target.Capacity()
		target.Charge(inFlightByteCount)
		check("a burst in flight", keptByteCount-answerByteCount, keptByteCount, inFlightByteCount)

		// new answers take the place of the oldest
		resolve(20)
		check("new answers", keptByteCount-answerByteCount, keptByteCount, inFlightByteCount)

		// and an emptied cache keeps new ones again
		cache.ShedMemory()
		check("cleared", 0, 0, inFlightByteCount)
		resolve(20)
		if answerCount, _ := dohCacheTargetTestCached(cache); answerCount != 20 {
			t.Errorf("%d of 20 answers are kept beside a burst in flight", answerCount)
		}
		if _, authoritative := cache.QueryResult(context.Background(), "A", fmt.Sprintf("kept-%04d.example", nextNameIndex-20)); !authoritative {
			t.Error("a kept answer was not usable")
		}
		target.Release(inFlightByteCount)
	})
}
