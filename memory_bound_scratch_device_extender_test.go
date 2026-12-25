package connect

// The extender bootstrap of an iOS packet tunnel's space: each TXT value of
// the extender dns name is decoded (DecodeExtenderDnsRecord), verified under
// the root keys and applied to the space's directory (ApplySource), which
// keeps the records and their addresses up to counts the process memory
// budget sets (MaxActiveRecordCount 64 and MaxAddressCount 256 at the
// packet tunnel's 32 MiB, 512 and 2048 at the 64-MiB reference). The gossip
// node and the feed apply their records through the same call. The directory
// counts a record while it is applied and what it keeps of it
// (HeldByteCount), and each device on the space reports the count.

import (
	"fmt"
	"runtime"
	"testing"
)

// Signed TXT records, eight times the directory's active record cap at the
// packet tunnel's budget, each naming one address, decoded and applied as the
// bootstrap does: the bytes a record allocates and what the directory keeps of
// the records are at most what the directory counts for them.
func TestMemoryBoundScratchDeviceExtenderTxtRecordApply(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		var allocByteCount, applyingByteCount, heldByteCount ByteCount
		var allocObjectCount, count, maxCount, activeCount int
		keptByteCount, _ := testSettledByteCounts(func() ByteCount {
			clock := newTestClock()
			directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
			maxCount = directory.MaxActiveRecordCount()
			count = 8 * maxCount
			txts := []string{}
			for i := range count {
				txts = append(txts, testExtenderDnsRecordTxt(t, rootPrivateKey, clock, fmt.Sprintf("2001:db8::%x", i+1)))
			}
			// what one record is counted at while it is applied, before the
			// directory counts what it keeps of it
			directory.applyVerifiedHook = func() {
				applyingByteCount = directory.held.applyingByteCount.Load()
			}
			emptyByteCount := directory.HeldByteCount()
			before := scratchDeviceSettledHeap()
			applyTestTxts(t, directory, txts)
			after := scratchDeviceSettledHeap()
			runtime.KeepAlive(txts)
			allocByteCount = max(allocByteCount, ByteCount(after.allocByteCount-before.allocByteCount)/ByteCount(count))
			allocObjectCount = int(after.allocObjectCount-before.allocObjectCount) / count
			heldByteCount = directory.HeldByteCount() - emptyByteCount
			activeCount = directory.ActiveRecordCount()
			return ByteCount(after.liveByteCount) - ByteCount(before.liveByteCount)
		})
		recordByteCount := applyingByteCount + heldByteCount/ByteCount(activeCount)
		t.Logf("a TXT record: allocated %d bytes in %d objects, counted %d, %d of them while it is applied; "+
			"%d records keep %d active (cap %d), %d bytes, counted %d",
			allocByteCount, allocObjectCount, recordByteCount, applyingByteCount,
			count, activeCount, maxCount, keptByteCount, heldByteCount)
		if recordByteCount < allocByteCount {
			t.Errorf("a TXT record allocates %d bytes, counted %d", allocByteCount, recordByteCount)
		}
		if heldByteCount < keptByteCount {
			t.Errorf("the directory keeps %d bytes of records, counted %d", keptByteCount, heldByteCount)
		}
	})
}
