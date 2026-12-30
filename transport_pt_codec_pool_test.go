package connect

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"unsafe"
)

// Whether inner lies in outer's backing array, between its start and its
// capacity.
func dnsCarrierTestWithin(inner []byte, outer []byte) bool {
	if len(inner) == 0 {
		return true
	}
	outerStart := uintptr(unsafe.Pointer(unsafe.SliceData(outer)))
	innerStart := uintptr(unsafe.Pointer(unsafe.SliceData(inner)))
	return outerStart <= innerStart && innerStart+uintptr(len(inner)) <= outerStart+uintptr(cap(outer))
}

// The codec encodes and decodes in the scratch its caller passes, a pooled
// root as the carrier's loops pass it: what it returns is a slice of that
// scratch, so a call needs no scratch of its own (before, the scratch was a
// 1 KiB array passed by value, which the returned slice moved to the heap on
// every call). It writes no byte of the root past its 1 KiB window, so the
// pool's tail of the root is never touched, and every packet size round trips.
func TestDnsCarrierCodecWorksInItsWindowOfTheCallersScratch(t *testing.T) {
	assertMessagePoolOwnership(t)
	encodeBuf := MessagePoolGet(dnsCarrierCodecByteCount)
	decodeBuf := MessagePoolGet(dnsCarrierCodecByteCount)
	const sentinel = 0x5a
	beyond := func(buf []byte) []byte {
		return buf[dnsCarrierCodecByteCount:cap(buf)]
	}
	for _, buf := range [][]byte{encodeBuf, decodeBuf} {
		if cap(buf) <= dnsCarrierCodecByteCount+MessagePoolMetaByteCount {
			t.Fatalf("a pooled scratch of capacity %d has no bytes past the window", cap(buf))
		}
		// up to the pool's metadata tail
		tail := beyond(buf)
		for i := range len(tail) - MessagePoolMetaByteCount {
			tail[i] = sentinel
		}
	}

	tld := []byte("pt.example.")
	tlds := [][]byte{[]byte("other.example."), tld}
	for size := range 1500 {
		packet := dnsCarrierTestPacket(size, byte(size))
		header := dnsCarrierTestHeader(0x61, uint8(encodeDnsRequestCount(packet, tld)), 0)
		var requestData []byte
		for rest := packet; ; {
			n, datagram, err := encodeDnsRequest(uint16(size), header, rest, encodeBuf, tld)
			if err != nil {
				t.Fatalf("%d bytes: encode request: %v", size, err)
			}
			if !dnsCarrierTestWithin(datagram, encodeBuf[:dnsCarrierCodecByteCount]) {
				t.Fatalf("%d bytes: the request is not in the caller's scratch", size)
			}
			_, decodedHeader, data, decodedTld, err, otherData, _, _ := decodeDnsRequest(datagram, decodeBuf, tlds)
			if err != nil || otherData || decodedHeader != header || !bytes.Equal(decodedTld, tld) {
				t.Fatalf("%d bytes: decode request: err %v other %t", size, err, otherData)
			}
			if !dnsCarrierTestWithin(data, decodeBuf[:dnsCarrierCodecByteCount]) {
				t.Fatalf("%d bytes: the request's data is not in the caller's scratch", size)
			}
			requestData = append(requestData, data...)
			if rest = rest[n:]; len(rest) == 0 {
				break
			}
		}
		if !bytes.Equal(requestData, packet) {
			t.Fatalf("%d bytes: the requests carried %d other bytes", size, len(requestData))
		}

		var responseData []byte
		for rest := packet; ; {
			n, datagram, err := encodeDnsResponse(uint16(size), nil, header, header, rest, encodeBuf, tld, size%2 == 0)
			if err != nil {
				t.Fatalf("%d bytes: encode response: %v", size, err)
			}
			if !dnsCarrierTestWithin(datagram, encodeBuf[:dnsCarrierCodecByteCount]) {
				t.Fatalf("%d bytes: the response is not in the caller's scratch", size)
			}
			_, pumpHeader, decodedHeader, data, err := decodeDnsResponse(datagram, decodeBuf, tlds)
			if err != nil || pumpHeader != header || decodedHeader != header {
				t.Fatalf("%d bytes: decode response: %v", size, err)
			}
			if !dnsCarrierTestWithin(data, decodeBuf[:dnsCarrierCodecByteCount]) {
				t.Fatalf("%d bytes: the response's data is not in the caller's scratch", size)
			}
			responseData = append(responseData, data...)
			if rest = rest[n:]; len(rest) == 0 {
				break
			}
		}
		if !bytes.Equal(responseData, packet) {
			t.Fatalf("%d bytes: the responses carried %d other bytes", size, len(responseData))
		}
	}

	for _, buf := range [][]byte{encodeBuf, decodeBuf} {
		tail := beyond(buf)
		if slices.ContainsFunc(tail[:len(tail)-MessagePoolMetaByteCount], func(b byte) bool { return b != sentinel }) {
			t.Fatal("the codec wrote past its window of the scratch")
		}
		if !MessagePoolReturn(buf) {
			t.Fatal("the scratch did not go back to its pool")
		}
	}
}

// A scratch shorter than the codec's window is refused, not indexed past.
func TestDnsCarrierCodecRefusesAShortScratch(t *testing.T) {
	short := make([]byte, dnsCarrierCodecByteCount-1, 2*dnsCarrierCodecByteCount)
	tld := []byte("pt.example.")
	header := dnsCarrierTestHeader(0x62, 1, 0)
	packet := dnsCarrierTestPacket(100, 0x63)
	if _, _, err := encodeDnsRequest(1, header, packet, short, tld); err == nil {
		t.Fatal("encode request took a short scratch")
	}
	if _, _, err := encodeDnsResponse(1, nil, header, header, packet, short, tld, true); err == nil {
		t.Fatal("encode response took a short scratch")
	}
	full := make([]byte, dnsCarrierCodecByteCount)
	_, request, err := encodeDnsRequest(1, header, packet, full, tld)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err, _, _, _ := decodeDnsRequest(request, short, [][]byte{tld}); err == nil {
		t.Fatal("decode request took a short scratch")
	}
	_, response, err := encodeDnsResponse(1, nil, header, header, packet, full, tld, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := decodeDnsResponse(response, short, [][]byte{tld}); err == nil {
		t.Fatal("decode response took a short scratch")
	}
}

// The carrier's loops keep one pooled scratch each, reused for every
// datagram: the server's read loop copies each packet out of its scratch
// before it decodes the next datagram into it, so a burst of packets, each
// split over several datagrams, arrives unchanged; the client's write loop
// writes each datagram before it encodes the next into its scratch. When the
// translations close, both loops' scratches are back in the pool.
func TestDnsCarrierLoopsReuseOneScratchAndReturnIt(t *testing.T) {
	assertMessagePoolOwnership(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tld := []byte("pt.example.")
	network := newMemoryPacketNetwork()
	server := newDnsCarrierTestServer(t, ctx, network, tld)
	defer server.translation.Close()
	clientConn := network.listen(dnsCarrierTestAddr("192.0.2.30", 40030))
	client, err := NewPacketTranslation(ctx, PacketTranslationModeDns, clientConn, dnsCarrierTestSettings(tld))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var packets [][]byte
	for i := range 8 {
		packet := dnsCarrierTestPacket(400+97*i, byte(0x70+i))
		packets = append(packets, packet)
		if n, err := client.WriteTo(packet, server.conn.addr); err != nil || n != len(packet) {
			t.Fatalf("client write %d = %d, %v", i, n, err)
		}
	}
	for i, packet := range packets {
		received, _ := readTranslatedPacket(t, "server", server.translation)
		if !bytes.Equal(received, packet) {
			t.Fatalf("packet %d: the server read %d bytes that differ from the %d sent", i, len(received), len(packet))
		}
	}
}

// One encode and decode of a request and of a response, at most one datagram
// each, in a caller's scratch: the allocations the carrier makes per
// datagram.
func BenchmarkDnsCarrierCodec(b *testing.B) {
	tld := []byte("pt.example.")
	tlds := [][]byte{tld}
	header := dnsCarrierTestHeader(0x64, 1, 0)
	packet := dnsCarrierTestPacket(100, 0x65)
	encodeBuf := MessagePoolGet(dnsCarrierCodecByteCount)
	defer MessagePoolReturn(encodeBuf)
	decodeBuf := MessagePoolGet(dnsCarrierCodecByteCount)
	defer MessagePoolReturn(decodeBuf)
	b.ReportAllocs()
	for b.Loop() {
		_, request, err := encodeDnsRequest(1, header, packet, encodeBuf, tld)
		if err != nil {
			b.Fatal(err)
		}
		if _, _, _, _, err, _, _, _ := decodeDnsRequest(request, decodeBuf, tlds); err != nil {
			b.Fatal(err)
		}
		_, response, err := encodeDnsResponse(1, nil, header, header, packet, encodeBuf, tld, true)
		if err != nil {
			b.Fatal(err)
		}
		if _, _, _, _, err := decodeDnsResponse(response, decodeBuf, tlds); err != nil {
			b.Fatal(err)
		}
	}
}
