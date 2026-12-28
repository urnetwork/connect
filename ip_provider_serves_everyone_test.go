package connect

// A phone that shares its connection keeps serving everyone: the other
// connections go on, and so does each that uploads.

import (
	"bytes"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

func TestPhoneThatSharesItsConnectionServesEveryoneWhileItIsBusy(t *testing.T) {
	testPhoneServesEveryoneBesideUploads(t, 1, true)
}

// A page beside connections that upload gets its answer at once, also while the
// phone, where busy, cannot pass the uploads on yet. Every site then gets all it
// was sent.
func testPhoneServesEveryoneBesideUploads(t *testing.T, uploadCount int, busy bool) {
	t.Helper()
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		fixture := newExitPageFixture(t, 250000)
		const segmentCount, segmentByteCount = 12, 1200
		const pagePort, uploadPort = 40001, 40002

		page := fixture.open(pagePort)
		go func() {
			for {
				if _, err := io.ReadFull(page.origin, make([]byte, 100)); err != nil {
					return
				}
				if _, err := page.origin.Write(make([]byte, 1000)); err != nil {
					return
				}
			}
		}()
		uploads, sites := []*natScriptedTcpFlow{}, []*natGapUpstream{}
		for i := range uploadCount {
			uploads, sites = append(uploads, fixture.open(uploadPort+i)), append(sites, &natGapUpstream{})
			if !busy {
				go sites[i].read(uploads[i].origin)
			}
		}
		synctest.Wait()
		// other work of the phone
		others := fixture.budget.Available() - natFlowProgressByteCount(fixture.exitNat.settings.TcpBufferSettings.Mtu)
		if !fixture.budget.TryReserve(others) {
			t.Fatal("the phone has no room for its other work")
		}
		defer fixture.budget.Release(others)

		segment := func(upload int, index int) []byte {
			return bytes.Repeat([]byte{byte(1 + 16*upload + index)}, segmentByteCount)
		}
		// the segments and, after the last, the end of the upload
		send := func(upload int, index int) {
			flow := uploads[upload]
			fixture.stateLock.Lock()
			ack := flow.receiveNext
			fixture.stateLock.Unlock()
			if index == segmentCount {
				fixture.send(flow.packet(tcpFlagAck|tcpFlagFin, 101+uint32(index*segmentByteCount), ack, nil))
			} else {
				fixture.send(flow.packet(tcpFlagAck, 101+uint32(index*segmentByteCount), ack, segment(upload, index)))
			}
		}
		asked := 0
		requirePage := func(when string) {
			t.Helper()
			fixture.stateLock.Lock()
			ack := page.receiveNext
			fixture.stateLock.Unlock()
			fixture.send(page.packet(tcpFlagAck, 101+uint32(100*asked), ack, make([]byte, 100)))
			asked++
			start := time.Now()
			for fixture.receivedByteCount(pagePort) < int64(1000*asked) {
				if time.Sleep(50 * time.Millisecond); 2*time.Second < time.Since(start) {
					t.Fatalf("%s the page beside the connections got no answer", when)
				}
			}
		}

		requirePage("before the uploads")
		for index := range segmentCount + 1 {
			for upload := range uploads {
				send(upload, index)
			}
		}
		time.Sleep(time.Second)
		requirePage("beside the uploads")

		if busy {
			for i, site := range sites {
				go site.read(uploads[i].origin)
			}
		}
		// the apps repeat what is not acknowledged
		for range segmentCount {
			time.Sleep(time.Second)
			for upload, site := range sites {
				if received := len(site.bytes()) / segmentByteCount; received < segmentCount {
					for index := received; index <= segmentCount; index++ {
						send(upload, index)
					}
				}
			}
		}
		time.Sleep(time.Second)
		for upload, site := range sites {
			want := []byte{}
			for index := range segmentCount {
				want = append(want, segment(upload, index)...)
			}
			if received := site.bytes(); !bytes.Equal(received, want) {
				t.Errorf("connection %d: its site got %d of %d bytes", upload, len(received), len(want))
			}
		}
		requirePage("at the end")
	})
}
