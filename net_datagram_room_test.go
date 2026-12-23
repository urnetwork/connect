package connect

import (
	"net/netip"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A socket that refuses a datagram for want of room while it is full, and the
// limit on it.
type datagramRoomTestSocket struct {
	room *DatagramRoomLimit
	ends chan error

	stateLock sync.Mutex
	full      bool
	refusals  []error
	written   []string
}

func newDatagramRoomTestSocket(t *testing.T) *datagramRoomTestSocket {
	socket := &datagramRoomTestSocket{
		ends: make(chan error, 1),
		full: true,
	}
	socket.room = NewDatagramRoomLimit(socket.write, func(err error) { socket.ends <- err })
	t.Cleanup(socket.room.Close)
	return socket
}

func (self *datagramRoomTestSocket) write(datagram []byte, _ netip.AddrPort) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.written = append(self.written, string(datagram))
	if !self.full {
		return nil
	}
	err := natWriteRoomTestNoRoom()
	self.refusals = append(self.refusals, err)
	return err
}

func (self *datagramRoomTestSocket) setFull(full bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.full = full
}

// Writes a datagram as a carrier does, and reuses its buffer after.
func (self *datagramRoomTestSocket) send(t *testing.T, datagram string) {
	t.Helper()
	buffer := []byte(datagram)
	if err := self.write(buffer, netip.AddrPort{}); err == nil {
		self.room.Passed()
	} else if !self.room.Refused(err, buffer, netip.AddrPort{}) {
		t.Fatalf("%q ended the carrier: %v", datagram, err)
	}
	clear(buffer)
}

// The carrier must not have ended before the limit since started, and ends at it
// with want.
func (self *datagramRoomTestSocket) expectEnd(t *testing.T, started time.Time, want func() error) {
	t.Helper()
	time.Sleep(datagramRoomLimit - time.Millisecond - time.Since(started))
	synctest.Wait()
	if len(self.ends) != 0 {
		t.Fatalf("the carrier ended before the limit: %v", <-self.ends)
	}
	err := <-self.ends
	if elapsed := time.Since(started); elapsed != datagramRoomLimit {
		t.Fatalf("the carrier ended after %s, want %s", elapsed, datagramRoomLimit)
	}
	if err != want() {
		t.Fatalf("the carrier ended with %v, want the first refusal's error", err)
	}
}

func (self *datagramRoomTestSocket) expectWritten(t *testing.T, want ...string) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !slices.Equal(self.written, want) {
		t.Fatalf("written %q, want %q", self.written, want)
	}
}

// A socket that stays full ends its carrier at the limit, counted from the first
// refusal. The first datagram is tried once more, and nothing else.
func TestDatagramRoomLimitEndsAFullSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newDatagramRoomTestSocket(t)
		started := time.Now()
		socket.send(t, "first")
		time.Sleep(3 * time.Second)
		socket.send(t, "second")
		socket.expectEnd(t, started, func() error { return socket.refusals[0] })
		socket.expectWritten(t, "first", "second", "first")
	})
}

// A datagram that gets through just before the limit starts it anew.
func TestDatagramRoomLimitStartsAnew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newDatagramRoomTestSocket(t)
		socket.send(t, "first")
		time.Sleep(datagramRoomLimit - time.Millisecond)
		socket.setFull(false)
		socket.send(t, "through")
		socket.setFull(true)
		time.Sleep(5 * time.Second)
		started := time.Now()
		socket.send(t, "second")
		socket.expectEnd(t, started, func() error { return socket.refusals[1] })
		socket.expectWritten(t, "first", "through", "second", "second")
	})
}

// A refused datagram with nothing to send after it does not end the carrier once
// there is room, and a closed limit does nothing.
func TestDatagramRoomLimitOutlivesALoneRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newDatagramRoomTestSocket(t)
		socket.send(t, "first")
		socket.setFull(false)
		time.Sleep(10 * datagramRoomLimit)
		synctest.Wait()
		socket.expectWritten(t, "first", "first")

		socket.setFull(true)
		socket.send(t, "second")
		socket.room.Close()
		time.Sleep(10 * datagramRoomLimit)
		synctest.Wait()
		socket.expectWritten(t, "first", "first", "second")
		if len(socket.ends) != 0 {
			t.Fatalf("the carrier ended: %v", <-socket.ends)
		}
	})
}

// The refused datagram a limit keeps is counted in its owner's ledger, whatever
// the ledger holds, once for the run, until one gets through or the carrier
// closes: by itself, or at the limit.
func TestDatagramRoomLimitCountsTheDatagramItKeeps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		budget := NewTransferMemoryBudget(1)
		socket := newDatagramRoomTestSocket(t)
		socket.room.memoryBudget = budget
		requireCounted := func(when string, want ByteCount) {
			t.Helper()
			if counted := budget.CountedByteCount(); counted != want {
				t.Fatalf("REFUSED_DATAGRAM_NOT_COUNTED: %s the ledger counts %d bytes, want %d", when, counted, want)
			}
		}
		// a size class of its own, so its capacity is its length
		datagram := string(make([]byte, 1024))
		kept := datagramRefusalByteCount + 1024
		socket.send(t, datagram)
		requireCounted("after the first refusal", kept)
		socket.send(t, "second")
		requireCounted("after the second", kept)
		socket.setFull(false)
		socket.send(t, "through")
		requireCounted("after a datagram got through", 0)

		socket.setFull(true)
		socket.send(t, datagram)
		requireCounted("after a refusal again", kept)
		<-socket.ends
		requireCounted("at the limit", kept)
		socket.room.Close()
		requireCounted("after the carrier closed", 0)
		if socket.send(t, datagram); budget.CountedByteCount() != 0 {
			t.Fatalf("a closed limit counts %d bytes", budget.CountedByteCount())
		}
	})
}

// The count is no less than what the refusal allocates.
func TestDatagramRoomLimitCountCoversWhatItKeeps(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const roomCount = 512
	datagram := make([]byte, 1200)
	err := natWriteRoomTestNoRoom()
	budget := NewTransferMemoryBudget(1)
	rooms := make([]*DatagramRoomLimit, roomCount)
	for i := range rooms {
		rooms[i] = NewDatagramRoomLimit(func([]byte, netip.AddrPort) error { return nil }, func(error) {})
		rooms[i].memoryBudget = budget
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for _, room := range rooms {
		room.Refused(err, datagram, netip.AddrPort{})
	}
	runtime.ReadMemStats(&after)
	allocatedByteCount := ByteCount(after.TotalAlloc-before.TotalAlloc) / roomCount
	countedByteCount := budget.CountedByteCount() / roomCount
	t.Logf("a refused datagram of %d bytes allocates %d and counts %d", len(datagram), allocatedByteCount, countedByteCount)
	if allocatedByteCount < ByteCount(len(datagram)) || countedByteCount < allocatedByteCount {
		t.Errorf("REFUSED_DATAGRAM_PAST_ITS_COUNT: it allocates %d bytes and counts %d", allocatedByteCount, countedByteCount)
	}
	for _, room := range rooms {
		room.Close()
	}
	if counted := budget.CountedByteCount(); counted != 0 {
		t.Errorf("closed limits count %d bytes", counted)
	}
}
