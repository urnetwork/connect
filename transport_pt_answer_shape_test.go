package connect

import (
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The shape of a dns carrier's answers, read at the socket the server
// translation writes: one question, which is the one the peer asked, and an
// ordinary ttl. The clients that read them are deployed for years, so the
// frozen readers below stand in for the first release and for the last one
// before answers repeated their question, and the frozen writer for a server
// of that last one. Do not edit them when the live codec changes: they must
// stay what shipped.

// The reader of the first release (connect 6d731616, 2025-05-25).
func firstDecodeDnsResponse(packet []byte, buf [1024]byte, tlds [][]byte) (id uint16, pumpHeader [18]byte, header [18]byte, out []byte, err error) {
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	rEnc := base64.StdEncoding.WithPadding(base64.NoPadding)

	p := &dnsmessage.Parser{}
	var h dnsmessage.Header
	h, err = p.Start(packet)
	if err != nil {
		// fmt.Printf("ERROR 0\n")
		return
	}
	id = h.ID

	p.SkipAllQuestions()

	var as []dnsmessage.Resource
	as, err = p.AllAnswers()
	if err != nil {
		// fmt.Printf("ERROR 1\n")
		return
	}

	out = buf[:]
	n := 0

	for _, a := range as {

		tld := func() []byte {
			for _, tld := range tlds {
				if len(tld) < int(a.Header.Name.Length) &&
					slices.Equal(tld, a.Header.Name.Data[int(a.Header.Name.Length)-len(tld):int(a.Header.Name.Length)]) &&
					a.Header.Name.Data[int(a.Header.Name.Length)-len(tld)-1] == '.' {
					return tld
				}
			}
			return nil
		}()
		if tld == nil {
			continue
		}

		var j int
		for j = 0; j < int(a.Header.Name.Length)-len(tld); j += 1 {
			if a.Header.Name.Data[j] == '.' {
				break
			}
		}

		_, err = enc.Decode(pumpHeader[0:], a.Header.Name.Data[0:j])
		if err != nil {
			return
		}

		switch a.Header.Type {
		case dnsmessage.TypeTXT:
			r := a.Body.(*dnsmessage.TXTResource)

			for _, txt := range r.TXT {
				var m int
				m, err = rEnc.Decode(out[n:], []byte(txt))
				if err != nil {
					// fmt.Printf("ERROR 3\n")
					return
				}
				n += m
			}
			// else ignore
		}

	}

	header = [18]byte(out[0:18])
	out = out[18:n]

	return
}

// The reader of the last releases before answers repeated their question
// (connect 30d387ac, 2026-12-29).
func headerNameDecodeDnsResponse(packet []byte, buf []byte, tlds [][]byte) (id uint16, pumpHeader [18]byte, header [18]byte, out []byte, err error) {
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	rEnc := base64.StdEncoding.WithPadding(base64.NoPadding)

	buf, err = dnsCarrierCodecBuffer(buf)
	if err != nil {
		return
	}

	if !dnsCarrierSectionCountsValid(packet) {
		err = errors.New("invalid DNS response section counts")
		return
	}
	p := &dnsmessage.Parser{}
	var h dnsmessage.Header
	h, err = p.Start(packet)
	if err != nil {
		// fmt.Printf("ERROR 0\n")
		return
	}
	id = h.ID

	if err = p.SkipAllQuestions(); err != nil {
		return
	}

	var as []dnsmessage.Resource
	as, err = p.AllAnswers()
	if err != nil {
		// fmt.Printf("ERROR 1\n")
		return
	}

	n := 0

	for _, a := range as {

		tld := func() []byte {
			for _, tld := range tlds {
				if len(tld) < int(a.Header.Name.Length) &&
					slices.Equal(tld, a.Header.Name.Data[int(a.Header.Name.Length)-len(tld):int(a.Header.Name.Length)]) &&
					a.Header.Name.Data[int(a.Header.Name.Length)-len(tld)-1] == '.' {
					return tld
				}
			}
			return nil
		}()
		if tld == nil || a.Header.Type != dnsmessage.TypeTXT {
			continue
		}

		var j int
		for j = 0; j < int(a.Header.Name.Length)-len(tld); j += 1 {
			if a.Header.Name.Data[j] == '.' {
				break
			}
		}

		if j != enc.EncodedLen(len(pumpHeader)) {
			err = errors.New("invalid DNS response pump header length")
			return
		}
		_, err = enc.Decode(pumpHeader[:], a.Header.Name.Data[:j])
		if err != nil {
			return
		}

		for _, txt := range a.Body.(*dnsmessage.TXTResource).TXT {
			m, decodeErr := decodeDnsCarrierFragment(buf[n:], []byte(txt), rEnc.DecodedLen, rEnc.Decode)
			if decodeErr != nil {
				err = decodeErr
				return
			}
			n += m
		}

	}

	if n < len(header) {
		err = errors.New("incomplete DNS response carrier header")
		return
	}
	header = [18]byte(buf[:len(header)])
	out = buf[len(header):n]

	return
}

// The writer of the last releases before answers repeated their question
// (connect 30d387ac, 2026-12-29).
func bareEncodeDnsResponse(id uint16, pumpHeader [18]byte, header [18]byte, packet []byte, buf []byte, tld []byte, edns bool) (n int, out []byte, err error) {
	enc := base32.StdEncoding.WithPadding(base64.NoPadding)
	rEnc := base64.StdEncoding.WithPadding(base64.NoPadding)

	buf, err = dnsCarrierCodecBuffer(buf)
	if err != nil {
		return
	}

	b := dnsmessage.NewBuilder(buf[:0], dnsmessage.Header{
		ID:            id,
		Response:      true,
		Authoritative: true,
		RCode:         dnsmessage.RCodeSuccess,
	})
	b.EnableCompression()
	err = b.StartAnswers()
	if err != nil {
		return
	}

	name := dnsmessage.Name{}
	nameBuf := name.Data[:0]
	nameBuf = enc.AppendEncode(nameBuf, pumpHeader[:])
	nameBuf = append(nameBuf, []byte(".")...)
	nameBuf = append(nameBuf, tld...)
	name.Length = uint8(len(nameBuf))

	n = min(len(packet), 191-len(header)-len(tld))

	t := buf[512:512]
	t = rEnc.AppendEncode(t, header[:])
	t = rEnc.AppendEncode(t, packet[:n])

	err = b.TXTResource(
		dnsmessage.ResourceHeader{
			Name:  name,
			Type:  dnsmessage.TypeTXT,
			Class: dnsmessage.ClassINET,
			TTL:   0,
		},
		dnsmessage.TXTResource{
			TXT: []string{string(t)},
		},
	)
	if err != nil {
		return
	}

	if n < len(packet) {
		m := min(len(packet)-n, 160)

		t = buf[768:768]
		t = rEnc.AppendEncode(t, packet[n:n+m])

		err = b.TXTResource(
			dnsmessage.ResourceHeader{
				Name:  name,
				Type:  dnsmessage.TypeTXT,
				Class: dnsmessage.ClassINET,
				TTL:   0,
			},
			dnsmessage.TXTResource{
				TXT: []string{string(t)},
			},
		)
		if err != nil {
			return
		}

		n += m
	}

	if edns {
		err = b.StartAdditionals()
		if err != nil {
			return
		}
		err = b.OPTResource(dnsEdnsResourceHeader(), dnsmessage.OPTResource{})
		if err != nil {
			return
		}
	}

	out, err = b.Finish()
	return
}

// What one datagram of the carrier's server says beside its data.
type dnsAnswerShape struct {
	id        uint16
	questions []dnsmessage.Question
	answers   []dnsmessage.Resource
}

func readDnsAnswerShape(t *testing.T, label string, msg []byte) dnsAnswerShape {
	t.Helper()
	var parser dnsmessage.Parser
	header, err := parser.Start(msg)
	if err != nil {
		t.Fatalf("%s: parse: %v", label, err)
	}
	questions, err := parser.AllQuestions()
	if err != nil {
		t.Fatalf("%s: questions: %v", label, err)
	}
	answers, err := parser.AllAnswers()
	if err != nil {
		t.Fatalf("%s: answers: %v", label, err)
	}
	if !header.Response || !header.Authoritative || header.RCode != dnsmessage.RCodeSuccess {
		t.Errorf("%s: header %v, expected an authoritative answer", label, header)
	}
	if int(binary.BigEndian.Uint16(msg[4:6])) != len(questions) {
		t.Errorf("%s: qdcount %d with %d questions", label, binary.BigEndian.Uint16(msg[4:6]), len(questions))
	}
	return dnsAnswerShape{id: header.ID, questions: questions, answers: answers}
}

// Fails unless the datagram has one question, `asked`, and each of its
// records a ttl above zero.
func requireDnsAnswerRepeats(t *testing.T, label string, msg []byte, asked dnsmessage.Question) dnsAnswerShape {
	t.Helper()
	shape := readDnsAnswerShape(t, label, msg)
	if len(shape.questions) != 1 {
		t.Fatalf("%s: %d questions, expected the one asked", label, len(shape.questions))
	}
	if shape.questions[0] != asked {
		t.Errorf("%s: repeats %s, expected %s", label, shape.questions[0].Name, asked.Name)
	}
	if len(shape.answers) == 0 {
		t.Errorf("%s: no answers", label)
	}
	for i, answer := range shape.answers {
		if answer.Header.TTL == 0 {
			t.Errorf("%s: answer %d has a ttl of 0", label, i)
		}
	}
	if dnsEdnsUdpPayloadByteCount < len(msg) {
		t.Errorf("%s: %d bytes, over the %d the request allows", label, len(msg), dnsEdnsUdpPayloadByteCount)
	}
	return shape
}

// Fails unless each frozen reader and the live one read `data` out of the
// datagram.
func requireDnsAnswerReads(t *testing.T, label string, msg []byte, tld []byte, header [18]byte, data []byte) {
	t.Helper()
	tlds := [][]byte{tld}
	for _, reader := range []struct {
		name string
		read func() (header [18]byte, out []byte, err error)
	}{
		{name: "first release", read: func() (header [18]byte, out []byte, err error) {
			_, _, header, out, err = firstDecodeDnsResponse(msg, [1024]byte{}, tlds)
			return
		}},
		{name: "last release", read: func() (header [18]byte, out []byte, err error) {
			_, _, header, out, err = headerNameDecodeDnsResponse(msg, make([]byte, dnsCarrierCodecByteCount), tlds)
			return
		}},
		{name: "this build", read: func() (header [18]byte, out []byte, err error) {
			_, _, header, out, err = decodeDnsResponse(msg, make([]byte, dnsCarrierCodecByteCount), tlds)
			return
		}},
	} {
		readHeader, out, err := reader.read()
		if err != nil || readHeader != header || !slices.Equal(out, data) {
			t.Errorf("%s: %s reads %d of %d bytes, header %x of %x: %v", label, reader.name, len(out), len(data), readHeader, header, err)
		}
	}
}

// Fails unless the datagram asks for the name each of its records is under.
func requireDnsAnswerAsksForItsName(t *testing.T, label string, msg []byte) {
	t.Helper()
	shape := readDnsAnswerShape(t, label, msg)
	if len(shape.answers) == 0 {
		t.Fatalf("%s: no answers", label)
	}
	name := shape.answers[0].Header.Name
	requireDnsAnswerRepeats(t, label, msg, dnsmessage.Question{Name: name, Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassINET})
	for i, answer := range shape.answers {
		if answer.Header.Name != name {
			t.Errorf("%s: record %d is under %s, expected %s", label, i, answer.Header.Name, name)
		}
	}
}

// The answers of a server repeat the question of the request each is paired
// with, under its number. The ones no request is left for, and the ones to a
// peer that asked nothing in the state timeout, ask for the name their records
// are under. A request of the two question shape has its data question
// repeated. Every client reads all of them.
func TestDnsAnswersRepeatTheirQuestion(t *testing.T) {
	const fragmentCount = 3
	for _, edns := range []bool{true, false} {
		server := newDnsEdnsTestServer(t, 0)
		peer := server.peer(t, 40000)
		capacity := 191 - 18 + 160 - len(server.tld)
		response := dnsCarrierTestPacket((fragmentCount-1)*capacity+1, 0x2d)

		encode := encodeDnsRequest
		if !edns {
			encode = legacyEncodeDnsRequest
		}
		// two requests with data, the second answered first
		asked := []dnsmessage.Question{}
		for i := range 2 {
			_, datagram, err := encode(
				uint16(0x5100+i),
				dnsCarrierTestHeader(byte(0x61+i), 1, 0),
				dnsCarrierTestPacket(100, byte(i)),
				make([]byte, dnsCarrierCodecByteCount),
				server.tld,
			)
			if err != nil {
				t.Fatal(err)
			}
			asked = append(asked, parseDnsQueryFacts(t, "request", datagram).firstQuestion)
			if _, err := peer.WriteTo(datagram, server.conn.addr); err != nil {
				t.Fatal(err)
			}
			select {
			case <-server.pumpAdded:
			case <-time.After(dnsCarrierTestWait):
				t.Fatal("the request did not reach the pump queue")
			}
		}

		respond := func(label string) [][]byte {
			t.Helper()
			if _, err := server.translation.WriteTo(response, peer.addr); err != nil {
				t.Fatal(err)
			}
			datagrams := [][]byte{}
			header := server.translation.newHeaderWithContentAddress(response)
			header[16] = fragmentCount
			for i := range fragmentCount {
				datagram := server.conn.nextWrite(t, label)
				datagrams = append(datagrams, datagram)
				header[17] = uint8(i)
				requireDnsAnswerReads(t, label, datagram, server.tld, header, response[i*capacity:min((i+1)*capacity, len(response))])
			}
			return datagrams
		}

		paired := respond("paired")
		// the latest request, then the one before it
		for i, request := range []int{1, 0} {
			shape := requireDnsAnswerRepeats(t, "paired", paired[i], asked[request])
			if shape.id != uint16(0x5100+request) {
				t.Errorf("edns %t: fragment %d has number %#x, expected its request's", edns, i, shape.id)
			}
		}
		requireDnsAnswerAsksForItsName(t, "beside the paired ones", paired[2])
		for _, datagram := range respond("no request left") {
			requireDnsAnswerAsksForItsName(t, "no request left", datagram)
		}
		// past the state timeout the server has no request of the peer's
		server.translation.dnsPumpQueue.RemoveOlder(time.Now())
		for _, datagram := range respond("nothing asked") {
			requireDnsAnswerAsksForItsName(t, "nothing asked", datagram)
		}
	}
}

// The longest request and the fullest answer still fit the codec's scratch and
// the payload the request allows, under a short tld and the longest one.
func TestDnsAnswerWithTheLongestQuestionFits(t *testing.T) {
	longTld := []byte{}
	for len(longTld)+2 < dnsCarrierFragmentBudget-18 {
		longTld = append(longTld, "a."...)
	}
	for _, tld := range [][]byte{[]byte("a.example."), longTld} {
		packet := dnsCarrierTestPacket(1000, 0x19)
		pumpHeader, header := dnsCarrierTestHeader(0x21, 1, 0), dnsCarrierTestHeader(0x22, 1, 0)
		_, request, err := encodeDnsRequest(3, pumpHeader, packet, make([]byte, dnsCarrierCodecByteCount), tld)
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, _, err, otherData, _, question := decodeDnsRequest(request, make([]byte, dnsCarrierCodecByteCount), [][]byte{tld})
		if err != nil || otherData {
			t.Fatalf("request: err %v other %t", err, otherData)
		}
		buf := make([]byte, dnsCarrierCodecByteCount)
		n, answer, err := encodeDnsResponse(3, question, pumpHeader, header, packet, buf, tld, true)
		if err != nil {
			t.Fatal(err)
		}
		if &answer[0] != &buf[0] {
			t.Errorf("tld of %d bytes: the answer outgrew its scratch", len(tld))
		}
		if n != 191-18+160-len(tld) {
			t.Errorf("tld of %d bytes: the answer carries %d bytes", len(tld), n)
		}
		requireDnsAnswerRepeats(t, "longest", answer, *question)
		requireDnsAnswerReads(t, "longest", answer, tld, header, packet[:n])
	}
}

// An answer of a server from before answers repeated their question reads as
// before.
func TestDnsAnswersOfEarlierServersRead(t *testing.T) {
	tld := []byte("pt.example.")
	packet := dnsCarrierTestPacket(300, 0x35)
	header := dnsCarrierTestHeader(0x36, 1, 0)
	for _, edns := range []bool{true, false} {
		n, answer, err := bareEncodeDnsResponse(5, dnsCarrierTestHeader(0x37, 1, 0), header, packet, make([]byte, dnsCarrierCodecByteCount), tld, edns)
		if err != nil || n != len(packet) {
			t.Fatalf("n %d err %v", n, err)
		}
		if shape := readDnsAnswerShape(t, "earlier server", answer); len(shape.questions) != 0 {
			t.Fatalf("the frozen writer repeats %d questions", len(shape.questions))
		}
		requireDnsAnswerReads(t, "earlier server", answer, tld, header, packet)
	}
}

// An answer copies the recursion desired bit of the request it is paired with,
// and has none when that request has none or no request is left for it. Every
// client reads it either way.
func TestDnsAnswerCopiesTheRecursionDesiredBit(t *testing.T) {
	server := newDnsEdnsTestServer(t, 0)
	peer := server.peer(t, 40000)
	capacity := 191 - 18 + 160 - len(server.tld)
	response := dnsCarrierTestPacket(capacity+1, 0x2e)
	for i, recursionDesired := range []bool{true, false} {
		_, datagram, err := encodeDnsRequest(uint16(0x5200+i), dnsCarrierTestHeader(byte(0x71+i), 0, 0), nil, make([]byte, dnsCarrierCodecByteCount), server.tld)
		if err != nil {
			t.Fatal(err)
		}
		if recursionDesired {
			// the low bit of the header's third byte
			datagram[2] |= 0x01
		}
		if _, err := peer.WriteTo(datagram, server.conn.addr); err != nil {
			t.Fatal(err)
		}
		select {
		case <-server.pumpAdded:
		case <-time.After(dnsCarrierTestWait):
			t.Fatal("the request did not reach the pump queue")
		}
		if _, err := server.translation.WriteTo(response, peer.addr); err != nil {
			t.Fatal(err)
		}
		header := server.translation.newHeaderWithContentAddress(response)
		header[16] = 2
		// the paired fragment, then one no request is left for
		for j, expected := range []bool{recursionDesired, false} {
			datagram := server.conn.nextWrite(t, "answer")
			var parser dnsmessage.Parser
			answerHeader, err := parser.Start(datagram)
			if err != nil {
				t.Fatal(err)
			}
			if answerHeader.RecursionDesired != expected || answerHeader.RecursionAvailable {
				t.Errorf("request %d, fragment %d: header %v, expected recursion desired %t", i, j, answerHeader, expected)
			}
			header[17] = uint8(j)
			requireDnsAnswerReads(t, "answer", datagram, server.tld, header, response[j*capacity:min((j+1)*capacity, len(response))])
		}
	}
}

// An answer no request is left for is 6 bytes longer than one without a
// question: its records point at the name it asks for.
func TestDnsAnswerWithoutARequestStaysShort(t *testing.T) {
	const questionByteCount = 6
	pumpHeader, header := dnsCarrierTestHeader(0x38, 1, 0), dnsCarrierTestHeader(0x39, 1, 0)
	for _, tld := range [][]byte{[]byte("a.example."), []byte("pt.carrier.example.")} {
		for _, size := range []int{1, 100, 191 - 18 + 160 - len(tld)} {
			packet := dnsCarrierTestPacket(size, 0x3a)
			_, bare, err := bareEncodeDnsResponse(6, pumpHeader, header, packet, make([]byte, dnsCarrierCodecByteCount), tld, true)
			if err != nil {
				t.Fatal(err)
			}
			n, answer, err := encodeDnsResponse(6, nil, pumpHeader, header, packet, make([]byte, dnsCarrierCodecByteCount), tld, true)
			if err != nil || n != size {
				t.Fatalf("n %d err %v", n, err)
			}
			if len(answer) != len(bare)+questionByteCount {
				t.Errorf("tld %s: %d bytes of data in an answer of %d bytes, %d without a question", tld, size, len(answer), len(bare))
			}
			requireDnsAnswerAsksForItsName(t, "answer", answer)
			requireDnsAnswerReads(t, "answer", answer, tld, header, packet)
		}
	}
}

// Asking costs the write loop no allocation, whether the answer repeats a long
// question or asks for its own name.
func TestDnsAnswerQuestionAllocatesNothing(t *testing.T) {
	tld := []byte("pt.example.")
	packet := dnsCarrierTestPacket(300, 0x31)
	header := dnsCarrierTestHeader(0x32, 1, 0)
	buf := make([]byte, dnsCarrierCodecByteCount)
	_, request, err := encodeDnsRequest(1, header, packet, make([]byte, dnsCarrierCodecByteCount), tld)
	if err != nil {
		t.Fatal(err)
	}
	question := parseDnsQueryFacts(t, "request", request).firstQuestion
	bareAllocs := testing.AllocsPerRun(100, func() {
		if _, _, err := bareEncodeDnsResponse(1, header, header, packet, buf, tld, true); err != nil {
			t.Fatal(err)
		}
	})
	for _, asked := range []*dnsmessage.Question{&question, nil} {
		allocs := testing.AllocsPerRun(100, func() {
			if _, _, err := encodeDnsResponse(1, asked, header, header, packet, buf, tld, true); err != nil {
				t.Fatal(err)
			}
		})
		if bareAllocs < allocs {
			t.Errorf("own name %t: %.0f allocations an answer, %.0f without a question", asked == nil, allocs, bareAllocs)
		}
	}
}

// The numbers of a client's queries follow no order: a connection does not
// start at zero, and a query's is not one more than the last one's, among the
// queries of a packet and among the ones the pump mode sends on its timer.
// Each row reads 8 queries of 4 connections, so random numbers fail it less
// than once in 2^64 runs.
func TestDnsQueryNumbersAreRandom(t *testing.T) {
	const connectionCount, queryCount = 4, 8
	tld := []byte("pt.example.")
	for _, c := range []struct {
		mode PacketTranslationMode
		// read the queries after the packet's, which the timer sends
		timer bool
	}{
		{mode: PacketTranslationModeDns},
		{mode: PacketTranslationModeDnsPump},
		{mode: PacketTranslationModeDnsPump, timer: true},
	} {
		zeroCount, nextCount := 0, 0
		for i := range connectionCount {
			network := newMemoryPacketNetwork()
			conn := network.listen(dnsCarrierTestAddr("192.0.2.10", 40000+i))
			client, err := NewPacketTranslation(t.Context(), c.mode, conn, dnsCarrierTestSettings(tld))
			if err != nil {
				t.Fatal(err)
			}
			packet := dnsCarrierTestPacket(queryCount*(dnsCarrierFragmentBudget-18-len(tld)), 0x47)
			if _, err := client.WriteTo(packet, dnsCarrierTestAddr("192.0.2.1", 4053)); err != nil {
				t.Fatal(err)
			}
			if c.timer {
				for range queryCount {
					conn.nextWrite(t, "packet query")
				}
			}
			last := uint16(0)
			for j := range queryCount {
				id := parseDnsQueryFacts(t, "query", conn.nextWrite(t, "query")).id
				if j == 0 && id == 0 {
					zeroCount += 1
				}
				if 0 < j && id == last+1 {
					nextCount += 1
				}
				last = id
			}
			client.Close()
		}
		if zeroCount == connectionCount || nextCount == connectionCount*(queryCount-1) {
			t.Errorf("%s, timer %t: %d of %d connections start at 0, %d of %d queries follow the last", c.mode, c.timer, zeroCount, connectionCount, nextCount, connectionCount*(queryCount-1))
		}
	}
}

// An answer to a peer that asked nothing has a random number too.
func TestDnsAnswerNumbersWithoutARequestAreRandom(t *testing.T) {
	const answerCount = 5
	server := newDnsEdnsTestServer(t, 0)
	peer := server.peer(t, 40000)
	nextCount := 0
	last := uint16(0)
	for i := range answerCount {
		if _, err := server.translation.WriteTo([]byte{1}, peer.addr); err != nil {
			t.Fatal(err)
		}
		id := readDnsAnswerShape(t, "answer", server.conn.nextWrite(t, "answer")).id
		if 0 < i && id == last+1 {
			nextCount += 1
		}
		last = id
	}
	if nextCount == answerCount-1 {
		t.Errorf("%d answers in a row are numbered in order", answerCount)
	}
}

// A response whose answers are under the question's own name reads, for the
// question of a request with data and of a header-only one. The readers of the
// releases before refuse the first, so no server may write it to them. An
// answer under any other name is still refused.
func TestDnsAnswerUnderTheQuestionsNameReads(t *testing.T) {
	tld := []byte("pt.example.")
	tlds := [][]byte{tld}
	pumpHeader, header := dnsCarrierTestHeader(0x51, 1, 0), dnsCarrierTestHeader(0x52, 1, 0)
	packet := dnsCarrierTestPacket(300, 0x53)
	for _, requestPacket := range [][]byte{dnsCarrierTestPacket(100, 0x54), nil} {
		_, request, err := encodeDnsRequest(9, pumpHeader, requestPacket, make([]byte, dnsCarrierCodecByteCount), tld)
		if err != nil {
			t.Fatal(err)
		}
		question := parseDnsQueryFacts(t, "request", request).firstQuestion
		_, answer, err := encodeDnsResponse(9, &question, pumpHeader, header, packet, make([]byte, dnsCarrierCodecByteCount), tld, true)
		if err != nil {
			t.Fatal(err)
		}
		// the same response with its answers under `name`
		under := func(name dnsmessage.Name) []byte {
			var msg dnsmessage.Message
			if err := msg.Unpack(answer); err != nil {
				t.Fatal(err)
			}
			for i := range msg.Answers {
				msg.Answers[i].Header.Name = name
			}
			renamed, err := msg.Pack()
			if err != nil {
				t.Fatal(err)
			}
			return renamed
		}

		id, _, readHeader, out, err := decodeDnsResponse(under(question.Name), make([]byte, dnsCarrierCodecByteCount), tlds)
		if err != nil || id != 9 || readHeader != header || !slices.Equal(out, packet) {
			t.Errorf("request of %d bytes: number %d, header %x, %d bytes, err %v", len(requestPacket), id, readHeader, len(out), err)
		}
		if 0 < len(requestPacket) {
			if _, _, _, _, err := headerNameDecodeDnsResponse(under(question.Name), make([]byte, dnsCarrierCodecByteCount), tlds); err == nil {
				t.Error("the frozen reader is not the one that refuses such an answer")
			}
		}
		if _, _, _, _, err := decodeDnsResponse(under(dnsmessage.MustNewName("other.pt.example.")), make([]byte, dnsCarrierCodecByteCount), tlds); err == nil {
			t.Errorf("request of %d bytes: an answer under another name is read", len(requestPacket))
		}
	}
}

// Reading the question costs the read loop no allocation.
func TestDnsAnswerQuestionReadsWithoutAllocation(t *testing.T) {
	tld := []byte("pt.example.")
	tlds := [][]byte{tld}
	header := dnsCarrierTestHeader(0x55, 1, 0)
	packet := dnsCarrierTestPacket(300, 0x56)
	_, request, err := encodeDnsRequest(1, header, packet, make([]byte, dnsCarrierCodecByteCount), tld)
	if err != nil {
		t.Fatal(err)
	}
	question := parseDnsQueryFacts(t, "request", request).firstQuestion
	_, answer, err := encodeDnsResponse(1, &question, header, header, packet, make([]byte, dnsCarrierCodecByteCount), tld, true)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, dnsCarrierCodecByteCount)
	allocs := testing.AllocsPerRun(100, func() {
		if _, _, _, _, err := decodeDnsResponse(answer, buf, tlds); err != nil {
			t.Fatal(err)
		}
	})
	earlierAllocs := testing.AllocsPerRun(100, func() {
		if _, _, _, _, err := headerNameDecodeDnsResponse(answer, buf, tlds); err != nil {
			t.Fatal(err)
		}
	})
	if earlierAllocs < allocs {
		t.Errorf("%.0f allocations an answer read, %.0f before", allocs, earlierAllocs)
	}
}
