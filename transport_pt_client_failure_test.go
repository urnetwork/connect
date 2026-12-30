package connect

import (
	"bytes"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// What the translation does with a datagram that is not a fragment it can use,
// at either end: the datagram is dropped, whatever sent it, and the next one is
// read (the server's own failures are in transport_pt_server_failure_test.go).

// A datagram of one fragment as the mode's peer sends it.
func dnsCarrierTestFragment(t *testing.T, mode PacketTranslationMode, header [18]byte, data []byte, tld []byte) []byte {
	t.Helper()
	buf := make([]byte, dnsCarrierCodecByteCount)
	var datagram []byte
	var err error
	if mode == PacketTranslationModeDecode53 {
		_, datagram, err = encodeDnsRequest(1, header, data, buf, tld)
	} else {
		_, datagram, err = encodeDnsResponse(1, nil, dnsCarrierTestHeader(0x77, 0, 0), header, data, buf, tld, true)
	}
	if err != nil {
		t.Fatal(err)
	}
	return datagram
}

// Sends the datagrams to the translation, and reads the packet that a genuine
// one after them carries.
func expectDnsCarrierReadsPast(t *testing.T, fixture *dnsCarrierFailingFixture, mode PacketTranslationMode, datagrams [][]byte) {
	t.Helper()
	const text = "the genuine one"
	for _, datagram := range append(datagrams, dnsCarrierTestFragment(t, mode, dnsCarrierTestHeader(0x21, 1, 0), []byte(text), fixture.tld)) {
		if _, err := fixture.peer.WriteTo(datagram, fixture.conn.addr); err != nil {
			t.Fatal(err)
		}
	}
	if err := fixture.translation.SetReadDeadline(time.Now().Add(dnsCarrierTestWait)); err != nil {
		t.Fatal(err)
	}
	var packetData [2048]byte
	n, _, err := fixture.translation.ReadFrom(packetData[:])
	if err != nil || string(packetData[:n]) != text {
		t.Fatalf("%s: read %q, %v", mode, packetData[:n], err)
	}
	fixture.expectAlive(t, string(mode))
}

// A fragment of more fragments than the translation combines, one past its own
// count, and one that would make its packet longer than any the translation
// carries are dropped, at either end, and a flood of them is on the record at a
// line a minute. Each was a line in the log, which anyone could write.
func TestPacketTranslationDropsFragmentsOverItsLimits(t *testing.T) {
	for _, mode := range []PacketTranslationMode{PacketTranslationModeDecode53, PacketTranslationModeDns} {
		log := &dnsCarrierLogLines{}
		fixture := newDnsCarrierFailingFixtureWithSettings(t, mode, nil, func(settings *PacketTranslationSettings) {
			settings.Log = log
			settings.DnsMaxCombinedPacketByteCount = 64
		})
		datagrams := [][]byte{}
		for i := range 64 {
			seed := byte(0x80 + i)
			datagrams = append(datagrams,
				dnsCarrierTestFragment(t, mode, dnsCarrierTestHeader(seed, uint8(fixture.translation.settings.DnsMaxCombineFragmentCount+1), 0), []byte("fragment"), fixture.tld),
				dnsCarrierTestFragment(t, mode, dnsCarrierTestHeader(seed, 2, 2), []byte("fragment"), fixture.tld),
				dnsCarrierTestFragment(t, mode, dnsCarrierTestHeader(seed, 255, 255), []byte("fragment"), fixture.tld),
				dnsCarrierTestFragment(t, mode, dnsCarrierTestHeader(seed, 2, 1), bytes.Repeat([]byte{1}, 65), fixture.tld),
			)
		}
		expectDnsCarrierReadsPast(t, fixture, mode, datagrams)
		if count := strings.Count(log.all(), "dropped a fragment"); count != 1 {
			t.Errorf("%s: %d lines of %d fragments, want one a minute:\n%s", mode, count, len(datagrams), log.all())
		}
	}
}

// Every prefix of a datagram and every alteration of one of its bytes is
// decoded or refused, at either end, with no more than the decoder's buffer.
func TestDnsCarrierDecodersTakeAnyDatagram(t *testing.T) {
	tld := []byte("pt.example.")
	check := func(datagram []byte) {
		buf := make([]byte, dnsCarrierCodecByteCount)
		if _, _, out, _, err, _, _, _ := decodeDnsRequest(datagram, buf, [][]byte{tld}); err == nil && len(buf)-18 < len(out) {
			t.Fatalf("a request decoded to %d bytes", len(out))
		}
		if _, _, _, out, err := decodeDnsResponse(datagram, buf, [][]byte{tld}); err == nil && len(buf)-18 < len(out) {
			t.Fatalf("a response decoded to %d bytes", len(out))
		}
	}
	for _, mode := range []PacketTranslationMode{PacketTranslationModeDecode53, PacketTranslationModeDns} {
		for _, size := range []int{0, 1, 12, 120, 300} {
			datagram := dnsCarrierTestFragment(t, mode, dnsCarrierTestHeader(0x31, 1, 0), bytes.Repeat([]byte{0xa5}, size), tld)
			for end := range len(datagram) + 1 {
				check(datagram[:end])
			}
			for i := range datagram {
				for _, value := range []byte{0x00, 0x3f, 0xc0, 0xff, ^datagram[i]} {
					altered := bytes.Clone(datagram)
					altered[i] = value
					check(altered)
				}
			}
		}
	}
}

// A datagram too long to read, which windows reports as a read error and anyone
// who knows its port can send, costs a client that datagram, as it does a server:
// it ended the client's carrier.
func TestPacketTranslationClientDropsADatagramTooLongToRead(t *testing.T) {
	tooLong := &net.OpError{Op: "read", Net: "udp", Err: os.NewSyscallError("wsarecvfrom", syscall.Errno(10040))}
	log := &dnsCarrierLogLines{}
	fixture := newDnsCarrierFailingFixtureWithSettings(t, PacketTranslationModeDns, func(conn *dnsCarrierFailingConn) {
		for range 1000 {
			conn.failReads(tooLong)
		}
	}, func(settings *PacketTranslationSettings) {
		settings.Log = log
	})
	expectDnsCarrierReadsPast(t, fixture, PacketTranslationModeDns, nil)
	if count := strings.Count(log.all(), "too long"); count != 1 {
		t.Errorf("%d lines of the long ones, want one a minute", count)
	}
}

// A client's datagram the system has no room for is lost, and its dial goes on
// with the next one. The writer gets the error: quic-go counts on it to tell a
// queue that was full for a moment from one that stays full. A part of a packet
// that is lost takes the rest of the packet with it, so each write is tried once.
func TestPacketTranslationClientOutlivesAFullQueue(t *testing.T) {
	fixture := newDnsCarrierFailingFixture(t, PacketTranslationModeDns, nil)
	const count = 8
	for range count {
		fixture.conn.failWrites(natWriteRoomTestNoRoom())
	}
	for i := range count {
		if _, err := fixture.translation.WriteTo([]byte{byte(i)}, fixture.peer.addr); !errors.Is(err, syscall.ENOBUFS) {
			t.Fatalf("write %d = %v, expected ENOBUFS", i, err)
		}
	}
	if attempts := fixture.conn.writeAttempts.Load(); attempts != count {
		t.Fatalf("write attempts = %d, want one for each datagram", attempts)
	}
	fixture.expectAlive(t, "after the full queue")
	if _, err := fixture.translation.WriteTo([]byte("the next one"), fixture.peer.addr); err != nil {
		t.Fatalf("next write = %v", err)
	}
	if attempts := fixture.conn.writeAttempts.Load(); attempts <= count {
		t.Fatal("the next datagram was not written")
	}
	fixture.expectAlive(t, "after the next write")
}
