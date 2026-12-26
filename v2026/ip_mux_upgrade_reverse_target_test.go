package connect

// The reverse index's charges to the owner's dns memory target
// (reverseIndex.chargeLocked): they follow the records through every way in
// and out, the least recently active records give way to in-flight work, and
// names are not thrown away for a charge that cannot be taken.
// TestMemoryBoundIosDnsReverseIndexFitsTheDnsLedger measures the estimate
// against the heap, through the mux.

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
)

// Fails unless the target charges exactly the estimates of the records the
// index holds, which must number count.
func assertReverseIndexCharge(t *testing.T, step string, ri *reverseIndex, target *MemoryTarget, count int) {
	t.Helper()
	ri.lock.Lock()
	defer ri.lock.Unlock()
	byteCount := ByteCount(0)
	for _, e := range ri.entries {
		byteCount += reverseEntryByteCount(e.serverNames)
	}
	if len(ri.entries) != count || ri.chargeByteCount != byteCount || target.Used() != byteCount {
		t.Fatalf("%s: %d records (want %d) of %d estimated bytes, the index counts %d, the target charges %d",
			step, len(ri.entries), count, byteCount, ri.chargeByteCount, target.Used())
	}
}

// Gives the record of each address an activity time in the order of addrs, the
// first the oldest.
func setReverseIndexActivityOrder(ri *reverseIndex, addrs []netip.Addr) {
	ri.lock.Lock()
	defer ri.lock.Unlock()
	now := time.Now().UnixNano()
	for i, addr := range addrs {
		e := ri.entries[addr]
		e.lastActivityNanos = now - int64(len(addrs)-i)*int64(time.Minute)
		ri.entries[addr] = e
	}
}

func TestReverseIndexChargeFollowsItsRecords(t *testing.T) {
	target := NewMemoryTarget(mib(1))
	ri := newReverseIndex(func() int { return 8 }, target)
	assertReverseIndexCharge(t, "empty", ri, target, 0)

	addrs := []netip.Addr{}
	for i := range 8 {
		addrs = append(addrs, testDocAddr(6, i+1))
	}
	// one answer names every address
	ri.record(addrs, "shared.example")
	assertReverseIndexCharge(t, "record", ri, target, 8)
	ri.record(addrs, "shared.example")
	assertReverseIndexCharge(t, "record again", ri, target, 8)
	// long names fill the first address, then short ones take their places
	for i := range maxServerNamesPerIp {
		ri.record(addrs[:1], fmt.Sprintf("%d%s.example", i, strings.Repeat("a", 60)))
	}
	assertReverseIndexCharge(t, "long names", ri, target, 8)
	for i := range maxServerNamesPerIp {
		ri.record(addrs[:1], fmt.Sprintf("%d.example", i))
	}
	assertReverseIndexCharge(t, "short names", ri, target, 8)
	// at the count cap one record makes room for the next
	ri.record([]netip.Addr{testDocAddr(6, 100)}, "past-the-cap.example")
	assertReverseIndexCharge(t, "count cap", ri, target, 8)

	// an adopt from an index that still runs charges the copies to the
	// adopter, and one that replaces a record moves its charge
	nextTarget := NewMemoryTarget(mib(1))
	next := newReverseIndex(func() int { return 8 }, nextTarget)
	next.record(addrs[:2], "older-and-longer-than-the-adopted.example")
	setReverseIndexActivityOrder(next, addrs[:2])
	next.adoptFrom(ri)
	assertReverseIndexCharge(t, "adopter", next, nextTarget, 8)
	assertReverseIndexCharge(t, "adopted", ri, target, 8)

	ri.shed()
	assertReverseIndexCharge(t, "shed", ri, target, ri.count())

	// closed: the records stay for an adopt, uncharged, and none is added
	heldCount := ri.count()
	ri.close()
	ri.record([]netip.Addr{testDocAddr(6, 101)}, "late.example")
	next.record([]netip.Addr{testDocAddr(6, 102)}, "not-held-by-the-closed.example")
	ri.adoptFrom(next)
	ri.close()
	ri.reclaim(mib(1))
	AssertEqual(t, heldCount, ri.count())
	AssertEqual(t, ByteCount(0), target.Used())

	setReverseIndexActivityOrder(next, slices.Collect(maps.Keys(next.entries)))
	next.evictIdle(time.Minute)
	assertReverseIndexCharge(t, "idle", next, nextTarget, 0)
}

// In-flight work that lacks the room takes it from the names: the least
// recently active go, as many as the bytes asked need and no more.
func TestReverseIndexReclaimLetsTheLeastRecentlyActiveGo(t *testing.T) {
	target := NewMemoryTarget(mib(1))
	ri := newReverseIndex(func() int { return defaultReverseMaxEntries }, target)
	// every record is past what the index keeps in any case
	ri.keptByteCount = 0
	addrs := []netip.Addr{}
	// within one eviction sample, so the order is exact
	for i := range reverseEvictSampleSize {
		addrs = append(addrs, testDocAddr(6, i+1))
		ri.record(addrs[i:], fmt.Sprintf("n%02d.example", i))
	}
	setReverseIndexActivityOrder(ri, addrs)
	recordByteCount := reverseEntryByteCount([]string{"n00.example"})
	assertReverseIndexCharge(t, "recorded", ri, target, len(addrs))

	ri.reclaim(0)
	assertReverseIndexCharge(t, "nothing asked", ri, target, len(addrs))

	// one byte past three records takes a fourth
	ri.reclaim(3*recordByteCount + 1)
	assertReverseIndexCharge(t, "reclaimed", ri, target, len(addrs)-4)
	for i, addr := range addrs {
		if kept := 0 < len(ri.serverNames(addr.String())); kept != (4 <= i) {
			t.Errorf("record %d of %d, oldest first: kept=%t after four were reclaimed", i, len(addrs), kept)
		}
	}

	ri.reclaim(mib(1))
	assertReverseIndexCharge(t, "all reclaimed", ri, target, 0)
}

// Requests in flight may take the headroom the names leave and more. A name
// learned then finds no room even with every other record gone, so they stay,
// and the index takes names again once the requests end.
func TestReverseIndexKeepsItsNamesWhileRequestsFillTheTarget(t *testing.T) {
	const capacity = ByteCount(256 * 1024)
	target := NewMemoryTarget(capacity)
	ri := newReverseIndex(func() int { return defaultReverseMaxEntries }, target)
	// every record is past what the index keeps in any case
	ri.keptByteCount = 0
	for i := range 16 {
		ri.record([]netip.Addr{testDocAddr(6, i+1)}, fmt.Sprintf("n%02d.example", i))
	}
	assertReverseIndexCharge(t, "recorded", ri, target, 16)

	requestByteCount := target.Available()
	if !target.TryReserve(requestByteCount) {
		t.Fatal("the requests take the rest of the target")
	}
	learned := 0
	defer ri.addLearnedCallback(func([]netip.Addr) { learned += 1 })()
	late := testDocAddr(6, 100)
	ri.record([]netip.Addr{late}, "late.example")
	ri.record([]netip.Addr{testDocAddr(6, 1)}, "second.example")
	AssertEqual(t, 16, ri.count())
	AssertEqual(t, 0, learned)
	AssertEqual(t, 0, len(ri.serverNames(late.String())))
	AssertEqual(t, []string{"n00.example"}, ri.serverNames(testDocAddr(6, 1).String()))

	target.Release(requestByteCount)
	ri.record([]netip.Addr{late}, "late.example")
	AssertEqual(t, 1, learned)
	assertReverseIndexCharge(t, "after the requests", ri, target, 17)
}

// Root cause: every name made room for the questions in flight, so a page's
// questions left the addresses of the pages before it without their names. A
// target that holds more than its capacity leaves the index an eighth of it: its
// most recently active records stay, a new one takes the place of the least
// recently active, and all are counted. Records past the eighth, taken while the
// target had room, give way.
func TestReverseIndexKeepsItsRecentNamesInAFullDnsTarget(t *testing.T) {
	target := NewMemoryTarget(256 * 1024)
	const keptByteCount = ByteCount(32 * 1024)
	ri := newReverseIndex(func() int { return defaultReverseMaxEntries }, target)
	// as the mux adds it
	defer target.AddReclaimer(ri.reclaim)()
	addr := func(index int) netip.Addr {
		return netip.AddrFrom4([4]byte{198, 18, byte(index >> 8), byte(index)})
	}
	recordByteCount := reverseEntryByteCount([]string{"name-000.example"})
	keptCount := int(keptByteCount / recordByteCount)
	count := 2 * keptCount
	addrs := []netip.Addr{}
	for index := range count {
		addrs = append(addrs, addr(index))
		ri.record(addrs[index:], fmt.Sprintf("name-%03d.example", index))
	}
	assertReverseIndexCharge(t, "with room", ri, target, count)
	setReverseIndexActivityOrder(ri, addrs)

	// more than the capacity in flight
	inFlightByteCount := 2 * target.Capacity()
	target.Charge(inFlightByteCount)
	defer target.Release(inFlightByteCount)
	if n := ri.count(); n != keptCount {
		t.Errorf("%d names are left beside a burst in flight, want %d", n, keptCount)
	}
	for index := count; index < count+8; index += 1 {
		name := fmt.Sprintf("name-%03d.example", index)
		ri.record([]netip.Addr{addr(index)}, name)
		if names := ri.serverNames(addr(index).String()); !slices.Equal(names, []string{name}) {
			t.Errorf("a name learned beside a burst in flight was not kept: %v", names)
		}
	}
	if n := ri.count(); n != keptCount {
		t.Errorf("%d names are kept beside a burst in flight, want %d", n, keptCount)
	}
	ri.lock.Lock()
	defer ri.lock.Unlock()
	if used := target.Used(); used != inFlightByteCount+ri.chargeByteCount || keptByteCount < ri.chargeByteCount {
		t.Errorf("the target counts %d bytes, want %d in flight and the names' %d, at most %d", used, inFlightByteCount, ri.chargeByteCount, keptByteCount)
	}
}
