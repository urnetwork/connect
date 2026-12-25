package yamux

// URnetwork addition (URNETWORK.md): a memory manager that refuses an
// incoming stream's span or initial window refuses only that stream.

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

var errTestMemoryRefused = errors.New("test memory refused")

// A memory manager whose spans reserve nothing while refuse is set, and that
// counts the spans finished.
type refusingMemoryManager struct {
	refuse    *atomic.Bool
	doneCount *atomic.Int64
}

func (self refusingMemoryManager) ReserveMemory(size int, prio uint8) error {
	if self.refuse.Load() {
		return errTestMemoryRefused
	}
	return nil
}

func (self refusingMemoryManager) ReleaseMemory(size int) {}

func (self refusingMemoryManager) Done() {
	self.doneCount.Add(1)
}

// A client and a server session over a loopback tcp connection; the server's
// streams take their spans from newServerMemoryManager.
func testRefusalSessionPair(t *testing.T, newServerMemoryManager func() (MemoryManager, error)) (*Session, *Session) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	acceptedConns := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			close(acceptedConns)
			return
		}
		acceptedConns <- conn
	}()
	clientConn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	serverConn, ok := <-acceptedConns
	if !ok {
		t.Fatal("accept failed")
	}

	config := DefaultConfig()
	config.LogOutput = io.Discard
	client, err := Client(clientConn, config, nil)
	if err != nil {
		t.Fatal(err)
	}
	server, err := Server(serverConn, config, newServerMemoryManager)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	return client, server
}

// Accepts one stream on server. The bound only turns a missing stream into a
// failure instead of the package timeout.
func acceptRefusalTestStream(t *testing.T, client *Session, server *Session, phase string) *Stream {
	t.Helper()
	type acceptResult struct {
		stream *Stream
		err    error
	}
	acceptResults := make(chan acceptResult, 1)
	go func() {
		stream, err := server.AcceptStream()
		acceptResults <- acceptResult{stream: stream, err: err}
	}()
	select {
	case result := <-acceptResults:
		if result.err != nil {
			t.Fatalf("%s: accept: %v", phase, result.err)
		}
		return result.stream
	case <-time.After(10 * time.Second):
		client.Close()
		server.Close()
		t.Fatalf("%s: no stream accepted within 10 seconds", phase)
		return nil
	}
}

// A refused stream is reset on its own. The session and the stream already
// open on it carry on, and a later stream is accepted once memory is free.
func testRefusedStreamLeavesTheSession(t *testing.T, newServerMemoryManager func() (MemoryManager, error), refuse *atomic.Bool) {
	client, server := testRefusalSessionPair(t, newServerMemoryManager)

	healthy, err := client.OpenStream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := healthy.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	accepted := acceptRefusalTestStream(t, client, server, "first stream")
	b := make([]byte, 1)
	if _, err := io.ReadFull(accepted, b); err != nil {
		t.Fatal(err)
	}

	refuse.Store(true)
	refused, err := client.OpenStream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	refused.Write([]byte("b"))
	refused.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := refused.Read(b); !errors.Is(err, ErrStreamReset) {
		t.Fatalf("refused stream read = %v, want ErrStreamReset", err)
	}

	if client.IsClosed() || server.IsClosed() {
		t.Fatalf("session closed after refusing one stream (client %t, server %t)", client.IsClosed(), server.IsClosed())
	}
	if _, err := accepted.Write([]byte("c")); err != nil {
		t.Fatalf("write on the stream open before the refusal: %v", err)
	}
	healthy.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(healthy, b); err != nil || b[0] != 'c' {
		t.Fatalf("read on the stream open before the refusal = %q, %v", b, err)
	}

	refuse.Store(false)
	later, err := client.OpenStream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := later.Write([]byte("d")); err != nil {
		t.Fatal(err)
	}
	laterAccepted := acceptRefusalTestStream(t, client, server, "stream after memory is free again")
	if _, err := io.ReadFull(laterAccepted, b); err != nil || b[0] != 'd' {
		t.Fatalf("read on the later stream = %q, %v", b, err)
	}
}

// The initial window reservation refused.
func TestIncomingStreamReserveRefusedResetsOnlyThatStream(t *testing.T) {
	refuse := &atomic.Bool{}
	doneCount := &atomic.Int64{}
	testRefusedStreamLeavesTheSession(t, func() (MemoryManager, error) {
		return refusingMemoryManager{refuse: refuse, doneCount: doneCount}, nil
	}, refuse)
}

// The span itself refused.
func TestIncomingStreamSpanRefusedResetsOnlyThatStream(t *testing.T) {
	refuse := &atomic.Bool{}
	doneCount := &atomic.Int64{}
	testRefusedStreamLeavesTheSession(t, func() (MemoryManager, error) {
		if refuse.Load() {
			return nil, errTestMemoryRefused
		}
		return refusingMemoryManager{refuse: refuse, doneCount: doneCount}, nil
	}, refuse)
}

// A span whose initial window is refused is finished exactly once: an
// unfinished span keeps its reference on the scope it came from.
func TestIncomingStreamReserveRefusedFinishesItsSpan(t *testing.T) {
	refuse := &atomic.Bool{}
	doneCount := &atomic.Int64{}
	client, server := testRefusalSessionPair(t, func() (MemoryManager, error) {
		return refusingMemoryManager{refuse: refuse, doneCount: doneCount}, nil
	})
	healthy, err := client.OpenStream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := healthy.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	accepted := acceptRefusalTestStream(t, client, server, "first stream")

	refuse.Store(true)
	before := doneCount.Load()
	if err := server.incomingStream(accepted.id + 2); err != nil {
		t.Fatalf("refused new id returned %v, want nil", err)
	}
	if finished := doneCount.Load() - before; finished != 1 {
		t.Fatalf("refused stream finished %d spans, want 1", finished)
	}
}

// A SYN that reuses the id of a registered stream is a protocol error. When
// memory is also refused, the refusal must not reset that id, which would
// reach the existing stream: the cause is returned, which ends the session as
// before the patch. A refused SYN with a new id is only reset.
func TestIncomingStreamRefusedDuplicateIdReturnsTheCause(t *testing.T) {
	refuse := &atomic.Bool{}
	doneCount := &atomic.Int64{}
	client, server := testRefusalSessionPair(t, func() (MemoryManager, error) {
		return refusingMemoryManager{refuse: refuse, doneCount: doneCount}, nil
	})
	healthy, err := client.OpenStream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := healthy.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	accepted := acceptRefusalTestStream(t, client, server, "first stream")

	refuse.Store(true)
	if err := server.incomingStream(accepted.id); !errors.Is(err, errTestMemoryRefused) {
		t.Fatalf("refused duplicate id returned %v, want the refusal cause", err)
	}
	if err := server.incomingStream(accepted.id + 2); err != nil {
		t.Fatalf("refused new id returned %v, want nil", err)
	}
}

// A client session whose own memory manager refuses its outbound streams.
func testOutboundRefusalSession(t *testing.T, newClientMemoryManager func() (MemoryManager, error), acceptBacklog int) *Session {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	config := DefaultConfig()
	config.LogOutput = io.Discard
	config.AcceptBacklog = acceptBacklog
	client, err := Client(clientConn, config, newClientMemoryManager)
	if err != nil {
		t.Fatal(err)
	}
	server, err := Server(serverConn, config, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	return client
}

// An outbound open whose initial window is refused gives back its inflight
// SYN slot and finishes its span. v5.1.0 kept both, so after AcceptBacklog
// refusals every later open of the session blocked.
func TestOpenStreamReserveRefusedGivesBackItsSlotAndSpan(t *testing.T) {
	refuse := &atomic.Bool{}
	refuse.Store(true)
	doneCount := &atomic.Int64{}
	acceptBacklog := 4
	client := testOutboundRefusalSession(t, func() (MemoryManager, error) {
		return refusingMemoryManager{refuse: refuse, doneCount: doneCount}, nil
	}, acceptBacklog)
	for i := 0; i < 2*acceptBacklog; i += 1 {
		if _, err := client.OpenStream(context.Background()); !errors.Is(err, errTestMemoryRefused) {
			t.Fatalf("open %d = %v, want the refusal", i, err)
		}
		if heldCount := len(client.synCh); heldCount != 0 {
			t.Fatalf("after refused open %d the session holds %d inflight SYN slots, want 0", i, heldCount)
		}
	}
	if finished := doneCount.Load(); finished != int64(2*acceptBacklog) {
		t.Fatalf("refused opens finished %d spans, want %d", finished, 2*acceptBacklog)
	}
}

// An outbound open whose span is refused gives back its inflight SYN slot.
func TestOpenStreamSpanRefusedGivesBackItsSlot(t *testing.T) {
	acceptBacklog := 4
	client := testOutboundRefusalSession(t, func() (MemoryManager, error) {
		return nil, errTestMemoryRefused
	}, acceptBacklog)
	for i := 0; i < 2*acceptBacklog; i += 1 {
		if _, err := client.OpenStream(context.Background()); !errors.Is(err, errTestMemoryRefused) {
			t.Fatalf("open %d = %v, want the refusal", i, err)
		}
		if heldCount := len(client.synCh); heldCount != 0 {
			t.Fatalf("after refused open %d the session holds %d inflight SYN slots, want 0", i, heldCount)
		}
	}
}
