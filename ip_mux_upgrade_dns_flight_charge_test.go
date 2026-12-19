package connect

// The charge of the mux's DNS flights against the owner's dns memory target
// (DnsUpgradeSettings.FlightMemoryByteCount): reserved when a flight is
// created, with the room it leaves for the requests, and released once when
// it retires, whichever path retires it: an answer, a resolution that fails,
// the mux's close, or a raw forward's completion beside a direct retirement.
// A question whose flight the target cannot fund is dropped as at the
// in-flight cap. The mux is the failover tests' (newDnsFailoverMux), in a
// synctest bubble, so every reading is taken with every worker parked.

import (
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/protocol"
)

// A client query of the question, as the mux claims it, for attachDnsResponder.
func dnsFlightChargeResponder(name string, qType dnsmessage.Type, id uint16) dnsResponder {
	path := &IpPath{
		Version:         4,
		Protocol:        IpProtocolUdp,
		SourceIp:        net.ParseIP(dnsFailoverClientIp),
		SourcePort:      30000 + int(id),
		DestinationIp:   net.ParseIP(dnsFailoverStandInIp),
		DestinationPort: 53,
	}
	return dnsResponder{
		id:          id,
		question:    dnsmessage.Question{Name: dnsmessage.MustNewName(name + "."), Type: qType, Class: dnsmessage.ClassINET},
		source:      TransferPath{},
		provideMode: protocol.ProvideMode_Network,
		reverse:     path.Reverse(),
	}
}

// An address question's flight is charged its heap and its two goroutines, a
// forwarded type's its heap and its four, from creation to retirement, beside
// the requests under them; an answer, a failed resolution and the mux's close
// each give every byte back. The answers the cache keeps are charged to the
// same target while it keeps them (DohCache.storeLocked), so what is left is
// exactly theirs, and nothing once the cache drops them.
func TestDnsFlightChargeIsHeldUntilTheFlightRetires(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverStalledExit)
		servers.stall(dnsFailoverStalledExit)
		target := NewMemoryTarget(4 * 1024 * 1024)
		const resolveTimeout = 10 * time.Second
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, func(settings *UpgradeMuxSettings) {
			settings.Dns.MemoryTarget = target
			settings.Dns.ResolveTimeout = resolveTimeout
		})
		defer harness.close()
		mux := harness.mux
		dns := mux.settings.Load().Dns
		addressCharge := dns.FlightMemoryByteCount + 2*dns.FlightGoroutineMemoryByteCount
		forwardCharge := dns.FlightMemoryByteCount + 4*dns.FlightGoroutineMemoryByteCount
		requestCharge := dohRequestReserveByteCount(harness.cache.settings)
		answer := dnsFailoverAnswer{addrs: []netip.Addr{netip.MustParseAddr("203.0.113.9")}, httpsHint: netip.MustParseAddr("203.0.113.9"), ttl: 300}
		id := uint16(0)
		// one address and one forwarded question held on the stalled exit,
		// each with its one request
		hold := func(label string) {
			t.Helper()
			for _, qType := range []dnsmessage.Type{dnsmessage.TypeA, dnsTypeHttps} {
				id += 1
				name := label + ".example"
				servers.answer(name, answer)
				harness.send(name, qType, id)
			}
			synctest.Wait()
			flightCharges := map[bool]ByteCount{}
			func() {
				mux.inflightLock.Lock()
				defer mux.inflightLock.Unlock()
				for _, fl := range mux.inflight {
					flightCharges[fl.plan.forward] = fl.reservedByteCount
				}
			}()
			if flightCharges[false] != addressCharge || flightCharges[true] != forwardCharge {
				t.Fatalf("%s: flights charged %d (address) and %d (forwarded), expected %d and %d", label, flightCharges[false], flightCharges[true], addressCharge, forwardCharge)
			}
			_, cachedByteCount := dohCacheTargetTestCached(harness.cache)
			if used, expected := target.Used(), addressCharge+forwardCharge+2*requestCharge+cachedByteCount; used != expected {
				t.Fatalf("%s: %d bytes of the dns target used, expected the flights' %d and %d, two requests' %d and the cached answers' %d", label, used, addressCharge, forwardCharge, requestCharge, cachedByteCount)
			}
		}
		drained := func(label string, expectedCachedCount int) {
			t.Helper()
			flightCount := func() int {
				mux.inflightLock.Lock()
				defer mux.inflightLock.Unlock()
				return len(mux.inflight)
			}()
			cachedCount, cachedByteCount := dohCacheTargetTestCached(harness.cache)
			if used := target.Used(); flightCount != 0 || cachedCount != expectedCachedCount || used != cachedByteCount {
				t.Fatalf("%s: %d flights and %d bytes of the dns target left, expected none beside the %d cached answers' %d (%d answers)", label, flightCount, used, expectedCachedCount, cachedByteCount, cachedCount)
			}
		}

		hold("answered")
		servers.restore(dnsFailoverStalledExit)
		synctest.Wait()
		if _, ok := harness.reply(id); !ok {
			t.Fatal("the held questions were not answered when the exit was restored")
		}
		// the address answer and the forwarded one
		drained("answered", 2)

		servers.stall(dnsFailoverStalledExit)
		hold("failed")
		// past the resolve budget, which ends every attempt and retry
		time.Sleep(resolveTimeout + time.Second)
		synctest.Wait()
		drained("failed", 2)

		hold("closed")
		mux.cancel()
		synctest.Wait()
		drained("closed", 2)

		harness.cache.ShedMemory()
		drained("shed", 0)
	})
}

// Cached answers never cost a lookup its room. At the iOS packet tunnel's dns
// share, 32 names are asked at once for A and HTTPS on a stalled exit, with
// the cache empty and with it full: a question is dropped only when the
// lookups in progress alone leave no room for it, however much is cached. The
// oldest answers give way, and the target is never exceeded. Once the exit
// answers, every held question is answered. The answers were charged to the
// target and kept their room, so with 1,024 of them the target held 10 such
// questions where it held 18, and 6 with the cache at its byte bound, and the
// rest were dropped for their clients to retry.
func TestDnsLookupsTakeTheirRoomFromTheCachedAnswers(t *testing.T) {
	const nameCount = 32
	// nothing cached, as many ordinary answers as the cache keeps, and larger
	// ones up to its byte bound
	for _, cached := range []struct{ count, responseByteCount int }{
		{count: 0},
		{count: 2048, responseByteCount: 128},
		{count: 2048, responseByteCount: 400},
	} {
		dnsFailoverSynctest(t, func(t *testing.T) {
			servers := newDnsFailoverServers(t)
			servers.ride(dnsFailoverServerA, dnsFailoverStalledExit)
			servers.ride(dnsFailoverServerB, dnsFailoverStalledExit)
			servers.stall(dnsFailoverStalledExit)
			target := NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
			harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, memoryBoundIosDnsPathConfigure(target))
			defer harness.close()
			mux, cache := harness.mux, harness.cache
			cachedName := func(index int) string {
				return fmt.Sprintf("cached-%04d.example", index)
			}
			for index := range cached.count {
				// a millisecond apart: time stands still in the bubble, and the
				// oldest answer goes first
				time.Sleep(time.Millisecond)
				func() {
					cache.stateLock.Lock()
					defer cache.stateLock.Unlock()
					now := time.Now()
					cache.storeLocked(NewDohKey("HTTPS", cachedName(index)), &DohResult{
						Time:       now,
						Expiration: now.Add(time.Hour),
						Response:   make([]byte, cached.responseByteCount),
					}, now)
				}()
			}
			storedCount, storedByteCount := dohCacheTargetTestCached(cache)
			if storedCount < min(cached.count, 900) || target.Used() != storedByteCount {
				t.Fatalf("%d of %d answers cached in %d bytes, %d used", storedCount, cached.count, storedByteCount, target.Used())
			}

			id := uint16(0)
			for index := range nameCount {
				name := fmt.Sprintf("asked-%02d.example", index)
				addr := memoryBoundDnsDocumentationAddr(index)
				servers.answer(name, dnsFailoverAnswer{addrs: []netip.Addr{addr}, httpsHint: addr, ttl: 300})
				for _, qType := range []dnsmessage.Type{dnsmessage.TypeA, dnsTypeHttps} {
					id += 1
					harness.send(name, qType, id)
				}
				synctest.Wait()
			}
			heldKeys := func() []DohKey {
				mux.inflightLock.Lock()
				defer mux.inflightLock.Unlock()
				return slices.Collect(maps.Keys(mux.inflight))
			}()
			keptCount, keptByteCount := dohCacheTargetTestCached(cache)
			lookupByteCount := target.Used() - keptByteCount
			t.Logf("%d answers of %d bytes cached: %d questions and %d requests held in %d bytes, %d answers of %d bytes kept, of a %d-byte target",
				storedCount, storedByteCount, len(heldKeys), len(cache.remoteClient.httpSem), lookupByteCount, keptCount, keptByteCount, target.Capacity())
			if target.Capacity() < target.Used() {
				t.Errorf("%d bytes of the %d-byte target are used", target.Used(), target.Capacity())
			}
			lastKey := NewDohKey("A", fmt.Sprintf("asked-%02d.example", nameCount-1))
			if slices.Contains(heldKeys, lastKey) {
				t.Fatalf("all %d names are held: the target was never full", nameCount)
			}
			plan := mux.newDnsFlightPlan(lastKey, dnsmessage.TypeA)
			if need := plan.byteCount + plan.headroomByteCount; need <= target.Capacity()-lookupByteCount {
				t.Errorf("with %d answers cached, a question that needs %d bytes was dropped while the lookups in progress left %d: cached answers kept its room",
					storedCount, need, target.Capacity()-lookupByteCount)
			}
			// the answers kept are the newest
			for index := cached.count - keptCount; index < cached.count; index += 1 {
				if testingDohCacheEntry(cache, "HTTPS", cachedName(index)) == nil {
					t.Errorf("answer %d of %d gave way before an older one", index, cached.count)
					break
				}
			}

			servers.restore(dnsFailoverStalledExit)
			synctest.Wait()
			answeredCount := 0
			for queryId := uint16(1); queryId <= id; queryId += 1 {
				if _, ok := harness.reply(queryId); ok {
					answeredCount += 1
				}
			}
			if answeredCount < len(heldKeys) {
				t.Errorf("%d of the %d held questions were answered once the exit was", answeredCount, len(heldKeys))
			}
		})
	}
}

// A question whose flight the dns target cannot fund, with the room a flight
// leaves for the requests (DnsUpgradeSettings.FlightRequestHeadroomCount), is
// dropped as at the in-flight cap: no flight, nothing reserved. A flight's
// charge is released once however many paths retire it, and once it is
// released the next question is funded.
func TestDnsFlightUnfundedByTheDnsTargetIsDropped(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		target := NewMemoryTarget(0)
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, func(settings *UpgradeMuxSettings) {
			settings.Dns.MemoryTarget = target
		})
		defer harness.close()
		mux := harness.mux
		firstKey := NewDohKey(dnsTypeHttps.String(), "first.example")
		secondKey := NewDohKey(dnsTypeHttps.String(), "second.example")
		plan := mux.newDnsFlightPlan(firstKey, dnsTypeHttps)
		if plan.byteCount <= 0 || plan.headroomByteCount <= 0 {
			t.Fatalf("a forwarded flight's charge %d and room %d, expected both", plan.byteCount, plan.headroomByteCount)
		}
		// room for one flight beside the requests' room, not for two
		target.SetCapacity(2*plan.byteCount + plan.headroomByteCount - 1)

		first, _ := mux.attachDnsResponder(firstKey, dnsFlightChargeResponder("first.example", dnsTypeHttps, 1))
		if first == nil || target.Used() != plan.byteCount {
			t.Fatalf("the first flight %v reserved %d bytes, expected a flight and %d", first, target.Used(), plan.byteCount)
		}
		if second, _ := mux.attachDnsResponder(secondKey, dnsFlightChargeResponder("second.example", dnsTypeHttps, 2)); second != nil {
			t.Fatal("a flight the dns target cannot fund beside the requests' room was created")
		}
		if used := target.Used(); used != plan.byteCount {
			t.Fatalf("the dropped question left %d bytes reserved, expected the first flight's %d", used, plan.byteCount)
		}

		// the raw forward completes and retires it, and a later retirement
		// of the same flight releases nothing more: the marker stays reserved
		mux.fanOutRawForward(firstKey, first, "first.example", nil)
		if used := target.Used(); used != 0 {
			t.Fatalf("the retired flight left %d bytes reserved", used)
		}
		marker := plan.byteCount
		if !target.TryReserve(marker) {
			t.Fatal("the marker was not reserved")
		}
		mux.completeRawDnsFlight(firstKey, first, true)
		mux.retireDnsFlight(firstKey, first)
		if used := target.Used(); used != marker {
			t.Fatalf("retiring the flight again released its charge again: %d bytes used, expected the marker's %d", used, marker)
		}
		target.Release(marker)

		second, _ := mux.attachDnsResponder(secondKey, dnsFlightChargeResponder("second.example", dnsTypeHttps, 2))
		if second == nil || target.Used() != plan.byteCount {
			t.Fatalf("the next question %v reserved %d bytes once the first flight retired, expected a flight and %d", second, target.Used(), plan.byteCount)
		}
		mux.retireDnsFlight(secondKey, second)
	})
}
