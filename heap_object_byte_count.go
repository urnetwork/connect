package connect

// The bytes the Go heap gives an object, for owners that count what they hold
// (the extender directory here, and the sdk's device memory). An object takes
// a slot of its size class, not its length: a 70-byte string takes 80, a
// 200-byte one 208. Past the largest class an object takes whole pages.

// The size classes of the Go heap (internal/runtime/gc.SizeClassToSize, the
// same since go1.12), in bytes. A fact of the runtime, not a tunable;
// TestHeapObjectByteCountIsWhatTheHeapGives holds it to what the heap does.
var heapSizeClassByteCounts = [...]int{
	8, 16, 24, 32, 48, 64, 80, 96, 112, 128, 144, 160, 176, 192, 208, 224, 240, 256,
	288, 320, 352, 384, 416, 448, 480, 512, 576, 640, 704, 768, 896, 1024, 1152, 1280,
	1408, 1536, 1792, 2048, 2304, 2688, 3072, 3200, 3456, 4096, 4864, 5376, 6144, 6528,
	6784, 6912, 8192, 9472, 9728, 10240, 10880, 12288, 13568, 14336, 16384, 18432,
	19072, 20480, 21760, 24576, 27264, 28672, 32768,
}

// The heap's page, which an object past the largest size class takes whole.
const heapPageByteCount = 8 * 1024

// The class of each size, by the size in steps of 8 bytes up to 1024 and of 128
// bytes past it: every class past 1024 is a multiple of 128 bytes. A waiting
// packet asks for several sizes (SendPack.countQueued).
var heapSmallSizeByteCounts, heapLargeSizeByteCounts = func() (small [1024/8 + 1]uint16, large [32*1024/128 + 1]uint16) {
	class := 0
	fill := func(byteCounts []uint16, step int) {
		for index := range byteCounts {
			for heapSizeClassByteCounts[class] < index*step {
				class += 1
			}
			byteCounts[index] = uint16(heapSizeClassByteCounts[class])
		}
	}
	fill(small[:], 8)
	class = 0
	fill(large[:], 128)
	return
}()

// HeapObjectByteCount is the bytes the heap gives an object of byteCount bytes;
// 0 for none. It allocates nothing.
func HeapObjectByteCount(byteCount int) ByteCount {
	switch {
	case byteCount <= 0:
		return 0
	case byteCount <= 1024:
		return ByteCount(heapSmallSizeByteCounts[(byteCount+7)/8])
	case byteCount <= 32*1024:
		return ByteCount(heapLargeSizeByteCounts[(byteCount+127)/128])
	default:
		return ByteCount((byteCount + heapPageByteCount - 1) / heapPageByteCount * heapPageByteCount)
	}
}
