// Memory bounds of the IP security and blocker lists (ip_security_cfaa.go,
// ip_security_cfaa_block.go, ip_blocker.go, ip_blocker_block.go,
// ip_blocker_update.go). The generated lists are string constants in the
// binary's read-only data. A blocker and a security policy built for each of
// a device's owners read those constants in place, so their cost does not
// scale with the lists, and a blocker's network update replaces its one
// decoded copy instead of adding another.
package connect

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"unsafe"
	"weak"
)

// The heap bytes each of n constructions allocates on average, after a
// collection. Allocation volume, not live heap: a construction that copied a
// list would allocate at least the list's size.
func memoryBoundListAllocatedByteCount(n int, construct func(i int)) uint64 {
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range n {
		construct(i)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / uint64(n)
}

// Whether a table string is the generated constant itself, not a copy.
func memoryBoundListSameData(table string, generated string) bool {
	return len(table) == len(generated) && (len(table) == 0 || unsafe.StringData(table) == unsafe.StringData(generated))
}

// 64 blockers, one per owner, each read the generated tables in place: every
// table is the constant's own bytes. A blocker allocates a small constant,
// far under the tables' size (a documented margin of a sixteenth, where one
// copy of the host table alone is 16 times that).
func TestMemoryBoundBlockerEmbeddedTablesSharedByEveryOwner(t *testing.T) {
	const ownerCount = 64
	blockers := make([]Blocker, ownerCount)
	perOwnerByteCount := memoryBoundListAllocatedByteCount(ownerCount, func(i int) {
		blockers[i] = NewBlockerWithDefaults()
	})
	tableByteCount := len(blockerBlockedHostData) + len(blockerBlockedHostBuckets) + len(blockerBlockedPrefixData) + len(blockerBlockedPrefix6Data)
	for i, blocker := range blockers {
		tables := blocker.(*dataBlocker).tables.Load()
		if !memoryBoundListSameData(tables.hostData, blockerBlockedHostData) ||
			!memoryBoundListSameData(tables.hostBuckets, blockerBlockedHostBuckets) ||
			!memoryBoundListSameData(tables.prefixData, blockerBlockedPrefixData) ||
			!memoryBoundListSameData(tables.prefix6Data, blockerBlockedPrefix6Data) {
			t.Fatalf("blocker %d holds a copy of the generated tables", i)
		}
	}
	if uint64(tableByteCount/16) < perOwnerByteCount {
		t.Fatalf("a blocker allocates %d bytes, over a sixteenth of the %d bytes of tables", perOwnerByteCount, tableByteCount)
	}
	t.Logf("blocker tables: %d hosts (%d bytes), %d+%d ranges, %d bytes in all in read-only data; %d bytes allocated per owner",
		blockerBlockedHostCount, len(blockerBlockedHostData), blockerBlockedPrefixCount, blockerBlockedPrefix6Count, tableByteCount, perOwnerByteCount)
}

// Sixteen network updates of 2,000 names each, one after another: each swap
// leaves the data set before it unreachable, so the blocker holds one decoded
// update at a time, and disabling the blocker drops that one too.
func TestMemoryBoundBlockerUpdatesRetainOneDataSet(t *testing.T) {
	publicKey, privateKey := blockerUpdateTestKey(1)
	ranges := [][2]uint32{{blockerTestIp4("198.51.100.0"), blockerTestIp4("198.51.100.255")}}
	blocker := blockerUpdateTestBlocker(t, 100, []string{"base.example"}, ranges)
	var served []byte
	updater, _ := blockerUpdateTestUpdater(t, blocker, publicKey, blockerUpdateTestServe(&served))
	baseTables := blocker.tables.Load()

	collected := func(tables weak.Pointer[blockerTables]) bool {
		runtime.GC()
		runtime.GC()
		return tables.Value() == nil
	}
	var previous weak.Pointer[blockerTables]
	for update := range 16 {
		names := make([]string, 2000)
		for i := range names {
			names[i] = fmt.Sprintf("update%d-name%d.example", update, i)
		}
		file := blockerUpdateTestFile(t, privateKey, int64(200+update), names, ranges)
		if err := blockerUpdateTestServeAndCheck(updater, file); err != nil {
			t.Fatalf("update %d: %v", update, err)
		}
		if blocker.version() != int64(200+update) {
			t.Fatalf("update %d: the blocker holds version %d", update, blocker.version())
		}
		if update != 0 && !collected(previous) {
			t.Fatalf("update %d: the data set it replaced is still reachable", update)
		}
		previous = weak.Make(blocker.tables.Load())
	}
	updater.release()
	if blocker.tables.Load() != baseTables {
		t.Fatal("a disabled blocker does not hold its embedded data set")
	}
	if !collected(previous) {
		t.Fatal("a disabled blocker keeps its last update reachable")
	}
}

// 32 security policies, one per owner, each consult the generated CFAA
// ranges in place: a policy allocates far under the ranges' size (a
// documented margin of an eighth; one copy would be at least eight times
// that), and a lookup allocates nothing.
func TestMemoryBoundSecurityListsSharedByEveryOwner(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const ownerCount = 32
	policies := make([]SecurityPolicy, ownerCount)
	perOwnerByteCount := memoryBoundListAllocatedByteCount(ownerCount, func(i int) {
		policies[i] = DefaultSecurityPolicy(ctx)
	})
	tableByteCount := len(cfaaBlockedPrefixData) + len(cfaaBlockedPrefix6Data)
	if uint64(tableByteCount/8) < perOwnerByteCount {
		t.Fatalf("a security policy allocates %d bytes, over an eighth of the %d bytes of ranges", perOwnerByteCount, tableByteCount)
	}
	ip4 := uint32(198)<<24 | uint32(51)<<16 | uint32(100)<<8 | 7
	ip6 := [16]byte{0x20, 0x01, 0x0d, 0xb8, 15: 7}
	if allocations := testing.AllocsPerRun(1000, func() {
		blockerTestSink = cfaaBlockedIp4(ip4) != cfaaBlockedIp6(ip6)
	}); allocations != 0 {
		t.Fatalf("a range lookup allocated %v objects", allocations)
	}
	t.Logf("cfaa ranges: %d v4 (%d bytes) and %d v6 (%d bytes) in read-only data; %d bytes allocated per owner policy",
		cfaaBlockedPrefixCount, len(cfaaBlockedPrefixData), cfaaBlockedPrefix6Count, len(cfaaBlockedPrefix6Data), perOwnerByteCount)
}
