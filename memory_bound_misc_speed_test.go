// Memory bounds of the synthetic speed server's in-memory connection
// (ip_synthetic_speed.go). A flow to the benchmark range is served by a
// syntheticSpeedConn instead of an upstream socket, so its buffers are the
// whole cost of a speed test: the request bytes it accumulates until the
// header terminator, capped at 64 KiB, and nothing per byte served or sunk,
// since a download is copied out of the one shared pattern chunk and an
// upload is counted, not kept.
package connect

import (
	"bytes"
	"fmt"
	"testing"
)

// The request accumulation cap of syntheticSpeedConn.Write.
const memoryBoundSyntheticSpeedRequestByteCount = 64 * 1024

// A request that never ends its headers, written 1 KiB at a time as the TCP
// sequence hands over segments, up to 1 MiB: the conn keeps at most the cap
// plus one write before it answers 400, and nothing after.
func TestMemoryBoundSyntheticSpeedRequestBufferCapped(t *testing.T) {
	const writeByteCount = 1024
	conn := newSyntheticSpeedConn()
	defer conn.Close()
	chunk := bytes.Repeat([]byte("X"), writeByteCount)
	for i := range 1024 {
		if n, err := conn.Write(chunk); err != nil || n != writeByteCount {
			t.Fatalf("write %d: %d, %v", i, n, err)
		}
		conn.stateLock.Lock()
		requestLen, requestCap, head := len(conn.request), cap(conn.request), conn.head
		conn.stateLock.Unlock()
		if memoryBoundSyntheticSpeedRequestByteCount+writeByteCount < requestLen ||
			2*(memoryBoundSyntheticSpeedRequestByteCount+writeByteCount) < requestCap {
			t.Fatalf("write %d: %d request bytes in a buffer of %d, over the cap %d and one write", i, requestLen, requestCap, memoryBoundSyntheticSpeedRequestByteCount)
		}
		if memoryBoundSyntheticSpeedRequestByteCount < (i+1)*writeByteCount && (head == "" || requestCap != 0) {
			t.Fatalf("write %d: past the cap the conn holds %d request bytes and head %q, want a 400 and none", i, requestCap, head)
		}
	}
}

// A 10 GiB download read 64 KiB at a time, and a 1 GiB upload written 64 KiB
// at a time: once a response is staged, a read and a write allocate nothing,
// and the conn keeps no request bytes, so its memory does not follow the
// bytes moved.
func TestMemoryBoundSyntheticSpeedTransfersAllocateNothing(t *testing.T) {
	const transferChunkByteCount = 64 * 1024
	buffer := make([]byte, transferChunkByteCount)

	download := newSyntheticSpeedConn()
	defer download.Close()
	request := fmt.Sprintf("GET /download/%d HTTP/1.1\r\nHost: speed.example\r\n\r\n", int64(syntheticSpeedMaxByteCount))
	if _, err := download.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	// the response head
	if _, err := download.Read(buffer); err != nil {
		t.Fatal(err)
	}
	if allocations := testing.AllocsPerRun(1000, func() {
		if n, err := download.Read(buffer); err != nil || n != transferChunkByteCount {
			panic(fmt.Sprintf("download read %d, %v", n, err))
		}
	}); allocations != 0 {
		t.Fatalf("a download read allocated %v objects", allocations)
	}
	download.stateLock.Lock()
	downloadRequestCap, remaining := cap(download.request), download.remaining
	download.stateLock.Unlock()
	if downloadRequestCap != 0 || syntheticSpeedMaxByteCount-ByteCount(1001*transferChunkByteCount) != remaining {
		t.Fatalf("the download keeps %d request bytes and %d remaining, want none and %d", downloadRequestCap, remaining, syntheticSpeedMaxByteCount-ByteCount(1001*transferChunkByteCount))
	}

	upload := newSyntheticSpeedConn()
	defer upload.Close()
	const uploadByteCount = 1024 * 1024 * 1024
	if _, err := upload.Write([]byte(fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: speed.example\r\nContent-Length: %d\r\n\r\n", uploadByteCount))); err != nil {
		t.Fatal(err)
	}
	if allocations := testing.AllocsPerRun(1000, func() {
		if n, err := upload.Write(buffer); err != nil || n != transferChunkByteCount {
			panic(fmt.Sprintf("upload write %d, %v", n, err))
		}
	}); allocations != 0 {
		t.Fatalf("an upload write allocated %v objects", allocations)
	}
	upload.stateLock.Lock()
	uploadRequestCap, uploadRemaining := cap(upload.request), upload.uploadRemaining
	upload.stateLock.Unlock()
	if uploadRequestCap != 0 || ByteCount(uploadByteCount-1001*transferChunkByteCount) != uploadRemaining {
		t.Fatalf("the upload keeps %d request bytes and %d remaining, want none and %d", uploadRequestCap, uploadRemaining, uploadByteCount-1001*transferChunkByteCount)
	}
}
