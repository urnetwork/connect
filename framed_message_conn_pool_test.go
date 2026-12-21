package connect

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"
)

// A raw stream that notes, for each write, whether the bytes it is handed are
// a pooled root still taken (MessagePoolCheck) and keeps the last one, and
// copies them out.
type framedPoolScratchProbe struct {
	*h1UpgradeScriptConn
	takenRootWrites int
	otherWrites     int
	lastWrite       []byte
}

func (c *framedPoolScratchProbe) Write(p []byte) (int, error) {
	if pooled, _ := MessagePoolCheck(p); pooled {
		c.takenRootWrites++
	} else {
		c.otherWrites++
	}
	c.lastWrite = p
	return c.h1UpgradeScriptConn.Write(p)
}

// The messages of a framed wire, as framedMessageTestWire writes them, with
// headerByteCount bytes of delay header after each compact prefix.
func framedPoolTestMessages(t *testing.T, protocol string, headerByteCount int, wire []byte) [][]byte {
	t.Helper()
	var messages [][]byte
	reader := bytes.NewReader(wire)
	for reader.Len() != 0 {
		var prefix [4]byte
		if _, err := io.ReadFull(reader, prefix[:]); err != nil {
			t.Fatal(err)
		}
		length := int(binary.BigEndian.Uint32(prefix[:]))
		if protocol == H1FramerProtocol {
			length = int(binary.BigEndian.Uint16(prefix[:2]))
		}
		frame := make([]byte, length)
		if _, err := io.ReadFull(reader, frame); err != nil {
			t.Fatal(err)
		}
		messages = append(messages, frame[headerByteCount:])
	}
	return messages
}

func framedPoolTestBatch(count int, byteCount int, label byte) [][]byte {
	messages := make([][]byte, count)
	for i := range messages {
		messages[i] = bytes.Repeat([]byte{label + byte(i)}, byteCount)
	}
	return messages
}

// A flush that fits the largest pool class is encoded into a pooled root taken
// for that one write: the raw write is handed a root that is still taken, the
// root is back on its free list when WriteMessages returns, and the writer
// keeps no scratch of its own. A flush above the largest class (no class holds
// 16 KiB) makes the writer's 16 KiB scratch, and from then on every flush uses
// it, so the writer never holds a pooled root beside it. Each protocol, and
// the compact one with the delay header, writes the same bytes as before.
func TestFramedMessageConnFlushInTheLargestPoolClassUsesAPooledRoot(t *testing.T) {
	assertMessagePoolOwnership(t)
	for _, c := range []struct {
		protocol string
		delay    bool
	}{
		{protocol: H1FramerProtocol},
		{protocol: H1FramerProtocol, delay: true},
		{protocol: H1FramerXlProtocol},
	} {
		probe := &framedPoolScratchProbe{h1UpgradeScriptConn: newH1UpgradeScriptConn(nil)}
		conn, err := NewFramedMessageConn(probe, c.protocol, 4096, nil)
		if err != nil {
			t.Fatal(err)
		}
		headerByteCount := 0
		if c.delay {
			if _, ok := conn.enableTransportDelay(newTransportDelay(nil, NewId(), TransportTypeH1, nil)); !ok {
				t.Fatal("the delay header was not enabled")
			}
			headerByteCount = transportDelayHeaderByteCount
		}

		// 3 messages and an empty one: one flush of about 3.6 KiB
		small := append(framedPoolTestBatch(3, 1200, 0x10), nil)
		if err := conn.WriteMessages(small); err != nil {
			t.Fatal(err)
		}
		if probe.writeCalls != 1 || probe.takenRootWrites != 1 || probe.otherWrites != 0 || conn.storage != nil {
			t.Fatalf("%s delay=%t: a small flush wrote %d times (%d from a taken pooled root), scratch %d bytes", c.protocol, c.delay, probe.writeCalls, probe.takenRootWrites, len(conn.storage))
		}
		if pooled, _ := MessagePoolCheck(probe.lastWrite); pooled {
			t.Fatalf("%s delay=%t: the flush's pooled root is still taken after WriteMessages returned", c.protocol, c.delay)
		}

		// 12 messages: one flush of about 14.5 KiB, above the largest class
		large := framedPoolTestBatch(12, 1200, 0x40)
		if err := conn.WriteMessages(large); err != nil {
			t.Fatal(err)
		}
		if probe.writeCalls != 2 || probe.otherWrites != 1 || len(conn.storage) != webSocketWriteBatchMaxByteCount || cap(conn.storage) != webSocketWriteBatchMaxByteCount {
			t.Fatalf("%s delay=%t: a large flush wrote %d times (%d not from a pooled root), scratch %d/%d bytes", c.protocol, c.delay, probe.writeCalls, probe.otherWrites, len(conn.storage), cap(conn.storage))
		}

		// with its own scratch the writer takes no pooled root
		if err := conn.WriteMessages(small); err != nil {
			t.Fatal(err)
		}
		if probe.writeCalls != 3 || probe.takenRootWrites != 1 || probe.otherWrites != 2 {
			t.Fatalf("%s delay=%t: a small flush after the scratch took a pooled root (%d of %d writes)", c.protocol, c.delay, probe.takenRootWrites, probe.writeCalls)
		}

		want := append(append(append([][]byte{}, small...), large...), small...)
		got := framedPoolTestMessages(t, c.protocol, headerByteCount, probe.output.Bytes())
		if len(got) != len(want) {
			t.Fatalf("%s delay=%t: %d messages on the wire, want %d", c.protocol, c.delay, len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Fatalf("%s delay=%t: message %d changed on the wire", c.protocol, c.delay, i)
			}
		}
	}
}

// The flush's pooled root is used only until WriteMessages returns: while
// another owner takes the same classes' roots, overwrites them and returns
// them as fast as it can, every message reaches the wire unchanged. A use of
// the root after its return would show here as a changed message, and under
// -race as a race with the other owner's writes.
func TestFramedMessageConnPooledRootIsNotUsedAfterItsReturn(t *testing.T) {
	assertMessagePoolOwnership(t)
	const flushCount = 2000
	probe := &framedPoolScratchProbe{h1UpgradeScriptConn: newH1UpgradeScriptConn(nil)}
	conn, err := NewFramedMessageConn(probe, H1FramerProtocol, 4096, nil)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var scribble sync.WaitGroup
	scribble.Add(1)
	go func() {
		defer scribble.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			// the classes of the flushes below: 2, 4 and 8 KiB
			for _, n := range []int{1500, 3000, 6000} {
				root := MessagePoolGet(n)
				for i := range root {
					root[i] = 0xee
				}
				MessagePoolReturn(root)
			}
		}
	}()

	var want [][]byte
	for i := range flushCount {
		batch := framedPoolTestBatch(1+i%4, 300+i%1400, byte(i))
		if err := conn.WriteMessages(batch); err != nil {
			t.Fatal(err)
		}
		want = append(want, batch...)
	}
	close(done)
	scribble.Wait()

	if conn.storage != nil || probe.takenRootWrites != flushCount {
		t.Fatalf("%d of %d flushes wrote from a taken pooled root; scratch %d bytes", probe.takenRootWrites, flushCount, len(conn.storage))
	}
	got := framedPoolTestMessages(t, H1FramerProtocol, 0, probe.output.Bytes())
	if len(got) != len(want) {
		t.Fatalf("%d messages on the wire, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("message %d changed on the wire", i)
		}
	}
}

// A raw stream that discards what it is handed, allocating nothing.
type framedPoolDiscardConn struct {
	net.Conn
}

func (self *framedPoolDiscardConn) Write(p []byte) (int, error) {
	return len(p), nil
}

// A new connection's first small flush allocates nothing: its scratch is a
// pooled root. Before, the first write of every connection allocated the
// writer's 16 KiB scratch, kept for the connection's life (about 7.9 GB a
// connect process over its life, measured 2026-12-21). Runs in a process of
// its own (allocationsInFreshProcess).
func TestFramedMessageConnFirstSmallFlushAllocatesNothing(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const runCount = 100
	batch := framedPoolTestBatch(3, 1200, 0x20)
	conns := make([]*FramedMessageConn, runCount+1)
	for i := range conns {
		conn, err := NewFramedMessageConn(&framedPoolDiscardConn{}, H1FramerProtocol, 4096, nil)
		if err != nil {
			t.Fatal(err)
		}
		conns[i] = conn
	}
	// one free root of the flush's class on every shard
	var roots [][]byte
	for range 2 * messagePoolShardCount {
		roots = append(roots, MessagePoolGet(4096))
	}
	for _, root := range roots {
		MessagePoolReturn(root)
	}

	next := 0
	allocs := testing.AllocsPerRun(runCount, func() {
		conn := conns[next]
		next++
		if err := conn.WriteMessages(batch); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("a new connection's first small flush allocates %v times", allocs)
	}
	for _, conn := range conns {
		if conn.storage != nil {
			t.Fatal("a small flush made the writer's own scratch")
		}
	}
}

// A new connection and its first small flush, the cost the connect server pays
// for each H1 client connection.
func BenchmarkFramedMessageConnFirstSmallFlush(b *testing.B) {
	batch := framedPoolTestBatch(3, 1200, 0x30)
	b.ReportAllocs()
	for b.Loop() {
		conn, err := NewFramedMessageConn(&framedPoolDiscardConn{}, H1FramerProtocol, 4096, nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := conn.WriteMessages(batch); err != nil {
			b.Fatal(err)
		}
	}
}
