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
	testPhoneServesEveryoneBesideUploads(t, 1, false, true)
}

func TestPhoneThatSharesItsConnectionServesEveryoneWhenAPacketIsLost(t *testing.T) {
	testPhoneServesEveryoneBesideUploads(t, 4, true, false)
}

func TestPhoneThatSharesItsConnectionServesEveryoneWhenAPacketIsLostWhileItIsBusy(t *testing.T) {
	testPhoneServesEveryoneBesideUploads(t, 1, true, true)
}

// A page beside connections that upload gets its answer at once: while a packet
// of each is lost, where lost, also when the phone gets more work, after it has
// come, and while the phone, where busy, cannot pass the uploads on yet. Every
// site then gets all it was sent.
func testPhoneServesEveryoneBesideUploads(t *testing.T, uploadCount int, lost bool, busy bool) {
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
		progress := natFlowProgressByteCount(fixture.exitNat.settings.TcpBufferSettings.Mtu)
		others := fixture.budget.Available() - progress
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
		first := 0
		if lost {
			first = 1
		}
		for index := first; index <= segmentCount; index++ {
			for upload := range uploads {
				send(upload, index)
			}
		}
		time.Sleep(time.Second)
		requirePage("beside the uploads")
		if lost {
			// work for which the phone has no room at all changes nothing
			free := fixture.budget.Available()
			if fixture.budget.TryReserve(fixture.budget.TotalByteCount()) {
				t.Fatal("the phone has room for more than it has")
			}
			synctest.Wait()
			if now := fixture.budget.Available(); now != free {
				t.Errorf("%d bytes free after work that has no room, %d before", now, free)
			}
			// and work that leaves room for one answer alone holds up none
			more := progress - 5500
			if !fixture.budget.TryReserve(more) {
				t.Fatalf("the phone has no room for more work, %d of %d bytes free", free, progress)
			}
			requirePage("beside more work")
			fixture.budget.Release(more)

			for upload := range uploads {
				send(upload, 0)
			}
			time.Sleep(time.Second)
			requirePage("after the lost packet had come")
		}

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

// Two clients download, and one of them uploads as well. After the app that does both
// was busy for a moment, all three go on each second.
func TestPhoneThatSharesItsConnectionServesEveryoneWhileTheyAreAllBusy(t *testing.T) {
	// start the message pool's worker outside the isolated clock
	GetMessagePoolAggregateStats()
	synctest.Test(t, func(t *testing.T) {
		assertMessagePoolOwnership(t)
		// as on a phone
		const bufferSize = 21
		fixture := newExitPageFixture(t, 250000, func(settings *ClientSettings) {
			settings.ReceiveBufferSettings.SequenceBufferSize = bufferSize
		})
		download, upload := fixture.open(40001), fixture.open(40002)
		otherDownload := fixture.openThroughAnotherClient(40003)
		defer fixture.leaveFree(kib(80))()
		fixture.keepSilent(download)
		fixture.download(download)
		time.Sleep(time.Second)
		synctest.Wait()
		fixture.download(otherDownload)

		site := &natGapUpstream{}
		go site.read(upload.origin)
		moved := func() [3]int {
			return [3]int{int(fixture.receivedByteCount(40001)), len(site.bytes()), int(fixture.receivedByteCount(40003))}
		}
		for second := range 20 {
			last, next := moved(), time.Now().Add(time.Second)
			fixture.upload(upload, site, 2*(bufferSize+receiveImmediateRangeCapacity))
			if second == 0 {
				fixture.acknowledge(download)
			}
			time.Sleep(time.Until(next))
			for i, now := range moved() {
				if now == last[i] {
					t.Errorf("%s stood still in second %d", []string{"the download", "the upload", "the other client's download"}[i], second+1)
				}
			}
		}
	})
}

// Beside a download that waits, what another client does goes on each second, a
// download and an upload.
func TestPhoneThatSharesItsConnectionServesTheOthersBesideAWaitingDownload(t *testing.T) {
	for _, what := range []string{"a download", "an upload"} {
		t.Run(what, func(t *testing.T) {
			// start the message pool's worker outside the isolated clock
			GetMessagePoolAggregateStats()
			synctest.Test(t, func(t *testing.T) {
				assertMessagePoolOwnership(t)
				const otherPort = 40002
				fixture := newExitPageFixture(t, 250000)
				waiting, other := fixture.open(40001), fixture.openThroughAnotherClient(otherPort)
				defer fixture.leaveFree(kib(80))()
				fixture.keepSilent(waiting)
				fixture.download(waiting)
				time.Sleep(time.Second)
				synctest.Wait()

				moved := func() int { return int(fixture.receivedByteCount(otherPort)) }
				site := &natGapUpstream{}
				if what == "a download" {
					fixture.download(other)
				} else {
					go site.read(other.origin)
					moved = func() int { return len(site.bytes()) }
				}
				for second := range 20 {
					last := moved()
					if what == "an upload" {
						fixture.upload(other, site, 1)
					}
					time.Sleep(time.Second)
					if moved() == last {
						t.Fatalf("%s stood still in second %d", what, second+1)
					}
				}
			})
		})
	}
}
