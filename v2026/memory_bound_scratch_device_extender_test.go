package connect

// The extender bootstrap of an iOS packet tunnel's space: each TXT value of
// the extender dns name is decoded (DecodeExtenderDnsRecord), verified under
// the root keys and applied to the space's directory (ApplySource), which
// keeps the records and their addresses up to fixed counts
// (MaxActiveRecordCount 512, MaxAddressCount 2048) on every platform. The
// gossip node and the feed apply their records through the same call.
// Nothing charges a record's decoding or what the directory keeps of it.

import (
	"fmt"
	"testing"
)

// 512 signed TXT records, the directory's active record cap, each naming one
// address, decoded and applied as the bootstrap does, after 64 to warm the
// directory: the bytes a record allocates and what the directory keeps of
// the records are at most what they are charged, which is nothing.
func TestMemoryBoundScratchDeviceExtenderTxtRecordApply(t *testing.T) {
	scratchDeviceSkipUnbounded(t, "an extender TXT record decoded and applied to the directory, 10 runs: allocates 2.5 KiB, keeps "+
		"1.4 KiB; 0.69 MiB at the directory's 512-record cap (fixed, not from the budget); charged 0")
	if allocationsInFreshProcess(t) {
		return
	}
	clock := newTestClock()
	directory, rootPrivateKey := newTestExtenderDirectory(t, clock, nil)
	const warmCount = 64
	maxCount := DefaultExtenderDirectorySettings().MaxActiveRecordCount
	txts := []string{}
	for i := range maxCount {
		ip := fmt.Sprintf("198.51.%d.%d", 100+i/250, 1+i%250)
		txts = append(txts, testExtenderDnsRecordTxt(t, rootPrivateKey, clock, ip))
	}
	apply := func(txt string) {
		message, err := DecodeExtenderDnsRecord(txt)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := directory.ApplySource(message, ExtenderSourceDns); err != nil {
			t.Fatal(err)
		}
	}
	for _, txt := range txts[:warmCount] {
		apply(txt)
	}
	before := scratchDeviceSettledHeap()
	for _, txt := range txts[warmCount:] {
		apply(txt)
	}
	after := scratchDeviceSettledHeap()
	count := int64(maxCount - warmCount)
	allocByteCount := int64(after.allocByteCount-before.allocByteCount) / count
	keptByteCount := (int64(after.liveByteCount) - int64(before.liveByteCount)) / count
	t.Logf("a TXT record: allocated %d bytes in %d objects, kept %d; %d records keep about %d",
		allocByteCount, int64(after.allocObjectCount-before.allocObjectCount)/count, keptByteCount,
		maxCount, int64(maxCount)*keptByteCount)
	const chargedByteCount = 0
	if chargedByteCount < allocByteCount {
		t.Errorf("a TXT record allocates %d bytes, charged %d", allocByteCount, chargedByteCount)
	}
	if chargedByteCount < int64(maxCount)*keptByteCount {
		t.Errorf("the directory may keep %d bytes of records, charged %d", int64(maxCount)*keptByteCount, chargedByteCount)
	}
}
