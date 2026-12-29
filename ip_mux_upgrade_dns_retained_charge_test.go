package connect

// The order in which what the mux retains gives way to its dns work in flight
// (MemoryTarget.AddReclaimer), in a synctest bubble with synthetic servers.

import (
	"fmt"
	"net/netip"
	"testing"
	"testing/synctest"

	"golang.org/x/net/dns/dnsmessage"
)

// All the mux's retained state past what it keeps in any case gives way to a
// question whose count passes the target, not the cached answers alone: names and unfinished ClientHellos that
// fill what the target leaves them go as needed, the names last, and the
// question is answered.
func TestDnsFlightTakesTheRoomOfTheMuxsRetainedState(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
		target := NewMemoryTarget(mib(1))
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA}, nil, func(settings *UpgradeMuxSettings) {
			settings.Dns.MemoryTarget = target
		})
		defer harness.close()
		answer := netip.MustParseAddr("203.0.113.62")
		servers.answer("needed.example", dnsFailoverAnswer{addrs: []netip.Addr{answer}, ttl: 300})

		// the names are past what the index keeps in any case
		harness.mux.reverse.keptByteCount = 0
		const nameCount = 256
		for index := range nameCount {
			harness.mux.reverse.record([]netip.Addr{memoryBoundDnsDocumentationAddr(index)}, fmt.Sprintf("name-%04d.example", index))
		}
		harness.mux.sni.observe(tls443Packet(t, "192.0.2.10", "198.51.100.20", 40000, sniTargetTestHello("split.example")[:1000]))
		partialCount := func() int {
			harness.mux.sni.lock.Lock()
			defer harness.mux.sni.lock.Unlock()
			return len(harness.mux.sni.partials)
		}
		if harness.mux.reverse.count() != nameCount || partialCount() != 1 {
			t.Fatalf("%d names and %d split ClientHellos held, want %d and 1", harness.mux.reverse.count(), partialCount(), nameCount)
		}

		// another holder leaves a byte
		filledByteCount := target.Available() - 1
		if !target.TryReserve(filledByteCount) {
			t.Fatal("the target did not take the fill")
		}
		// room for the question's DoH request (the synthetic servers dial no
		// connection), so that the question passes the target by a byte less
		// than its flight's count, less than the names hold
		requestByteCount := ByteCount(dohQueryReserveByteCount)
		target.Release(requestByteCount)
		filledByteCount -= requestByteCount

		harness.send("needed.example", dnsmessage.TypeA, 0x0611)
		synctest.Wait()
		if _, ok := harness.reply(0x0611); !ok {
			t.Fatal("a question was not answered with names and split ClientHellos holding the room its count took")
		}
		if partialCount() != 0 {
			t.Error("a split ClientHello outlasted names that gave way")
		}
		if n := harness.mux.reverse.count(); n <= 1 || nameCount <= n {
			t.Errorf("%d of %d names are left, want only as many gone as the question lacked", n, nameCount)
		}
		target.Release(filledByteCount)
	})
}
