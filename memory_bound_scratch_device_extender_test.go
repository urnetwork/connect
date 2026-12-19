package connect

// The extender bootstrap of an iOS packet tunnel's space: each TXT value of
// the extender dns name is decoded (DecodeExtenderDnsRecord), verified under
// the root keys and applied to the space's directory (ApplySource), which
// keeps the records and their addresses up to counts the process memory
// budget sets (MaxActiveRecordCount 64 and MaxAddressCount 256 at the
// packet tunnel's 32 MiB, 512 and 2048 at the 64-MiB reference). The gossip
// node and the feed apply their records through the same call. Nothing
// charges a record's decoding or what the directory keeps of it; the
// directory reports an estimate of what it keeps (HeldByteCountEstimate).

import (
	"fmt"
	"runtime"
	"testing"
)

// Signed TXT records, eight times the directory's active record cap at the
// packet tunnel's budget, each naming one address, decoded and applied as the
// bootstrap does: the bytes a record allocates and what the directory keeps of
// the records are at most what they are charged, which is nothing.
func TestMemoryBoundScratchDeviceExtenderTxtRecordApply(t *testing.T) {
	scratchDeviceSkipUnbounded(t, "an extender TXT record decoded and applied to the directory, 10 runs: allocates 2.3 KiB; "+
		"at the 32-MiB budget the directory keeps 64 of 512 records (MaxActiveRecordCount, from the budget), 0.12 to 0.13 MiB, "+
		"where a fixed cap of 512 kept 0.86 MiB; charged 0")
	if allocationsInFreshProcess(t) {
		return
	}
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		clock := newTestClock()
		directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
		maxCount := directory.MaxActiveRecordCount()
		count := 8 * maxCount
		txts := []string{}
		for i := range count {
			txts = append(txts, testExtenderDnsRecordTxt(t, rootPrivateKey, clock, fmt.Sprintf("2001:db8::%x", i+1)))
		}
		before := scratchDeviceSettledHeap()
		for _, txt := range txts {
			message, err := DecodeExtenderDnsRecord(txt)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := directory.ApplySource(message, ExtenderSourceDns); err != nil {
				t.Fatal(err)
			}
		}
		after := scratchDeviceSettledHeap()
		runtime.KeepAlive(txts)
		allocByteCount := int64(after.allocByteCount-before.allocByteCount) / int64(count)
		keptByteCount := int64(after.liveByteCount) - int64(before.liveByteCount)
		t.Logf("a TXT record: allocated %d bytes in %d objects; %d records keep %d active (cap %d), %d bytes, estimated %d",
			allocByteCount, int64(after.allocObjectCount-before.allocObjectCount)/int64(count), count,
			directory.ActiveRecordCount(), maxCount, keptByteCount, directory.HeldByteCountEstimate())
		const chargedByteCount = 0
		if chargedByteCount < allocByteCount {
			t.Errorf("a TXT record allocates %d bytes, charged %d", allocByteCount, chargedByteCount)
		}
		if chargedByteCount < keptByteCount {
			t.Errorf("the directory keeps %d bytes of records, charged %d", keptByteCount, chargedByteCount)
		}
	})
}
