package connect

import (
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	// "fmt"
	mathrand "math/rand/v2"
	"slices"

	// "golang.org/x/net/idna"
	"golang.org/x/net/dns/dnsmessage"
)

// The dns carrier's wire codec. A request is one standard query (opcode 0,
// no flags) with a single TXT question whose labels are the base32hex of
// the 18-byte pt header followed by packet bytes, under one of the carrier
// tlds, plus an edns0 opt record in the additional section. A response is an
// authoritative answer that repeats the question of the request it is paired
// with and copies its recursion desired bit (RFC 1035 section 4.1.1), and
// whose TXT records carry the base64 of the pt header and packet bytes, under
// a name that encodes the request header it is paired with, plus an opt
// record when the paired request carried one (RFC 6891 section 7). A response
// no request is left for asks for the name its records are under.
//
// Until 2026-10 a request set the aa bit and carried a second "pump"
// question that only repeated the header, which RFC 9619 makes malformed
// (qdcount > 1) and which a dpi box can match on. The carrier has no version
// on the wire, so compatibility holds by construction instead: the old
// decoder never read the header flags or the additional section and
// discarded the pump question, so the new request decodes on it unchanged;
// and decodeDnsRequest keeps discarding a header-only question after the
// data question, so the old request decodes here. The opt record doubles as
// the capability signal: a request that carries one is answered with one.
// Until 2026-12-29 a response repeated no question and had a ttl of 0. Every
// client skips the question section and never read the ttl, so a response
// decodes on each of them as before. Since then a client also reads an answer
// under the question's own name, whatever that name encodes. A server writes
// it only where the name is a header's too, which every client reads: the
// clients from before refuse any other.

// the edns0 udp payload size a request advertises and a response repeats.
// 1232 is the fragmentation-safe size the dns community settled on (dns flag
// day 2020) and the default of other dns carriers.
const dnsEdnsUdpPayloadByteCount = 1232

// the ttl of an answer's records, in seconds. No client reads it and no
// resolver is on the path to cache one, so it is part of the format alone.
const dnsCarrierAnswerTtl = 60

// The number of one query, random as a resolver's is. A client pairs its
// packets by the pt header, never by the number.
func newDnsQueryId() uint16 {
	return uint16(mathrand.Uint32())
}

// Where a message's header has its recursion desired bit (RFC 1035 section
// 4.1.1). No carrier client sets it.
const dnsHeaderFlagsIndex = 2
const dnsHeaderRecursionDesired = 0x01

// returns the number of passes of encode needed for the packet and tld
func encodeDnsRequestCount(packet []byte, tld []byte) int {

	m := dnsCarrierFragmentBudget - 18 - len(tld)

	c := len(packet) / m
	if len(packet)%m != 0 {
		c += 1
	}

	return c
}

// The scratch each codec call encodes or decodes in, which the caller owns
// and passes in (the carrier's loops keep one pooled buffer each): a wire
// message, or the decoded fragments of one, fits in it, and a response is
// encoded at fixed offsets in it. A codec uses no more of the buffer than
// this, so a pooled buffer's longer capacity is never written.
const dnsCarrierCodecByteCount = 1024

// The codec's window of the caller's scratch, or an error when it is shorter
// than dnsCarrierCodecByteCount. The window's capacity ends with it, so an
// append past it reallocates instead of writing the rest of the buffer.
func dnsCarrierCodecBuffer(buf []byte) ([]byte, error) {
	if len(buf) < dnsCarrierCodecByteCount {
		return nil, errors.New("DNS carrier codec buffer too short")
	}
	return buf[:dnsCarrierCodecByteCount:dnsCarrierCodecByteCount], nil
}

// returns number of bytes read from packet, output buffer, error.
// out is a slice of buf, valid until the caller reuses buf.
func encodeDnsRequest(id uint16, header [18]byte, packet []byte, buf []byte, tld []byte) (n int, out []byte, err error) {
	enc := base32.HexEncoding.WithPadding(base32.NoPadding)

	buf, err = dnsCarrierCodecBuffer(buf)
	if err != nil {
		return
	}

	// a plain query: opcode 0 and no flags. aa is a response bit and rd stays
	// clear so the exchange reads as an iterative query to an authoritative
	// server, which is what the unchanged response (aa set, rd clear) answers.
	b := dnsmessage.NewBuilder(buf[:0], dnsmessage.Header{
		ID:     id,
		OpCode: 0,
	})
	b.EnableCompression()
	err = b.StartQuestions()
	if err != nil {
		return
	}
	name := dnsmessage.Name{}

	nameBuf := name.Data[:0]

	m := min(len(packet), dnsCarrierFragmentBudget-len(header)-len(tld))

	copy(buf[len(buf)-30:], header[:])
	j := min(30-len(header), m)
	copy(buf[len(buf)-30+len(header):], packet[0:j])
	nameBuf = enc.AppendEncode(nameBuf, buf[len(buf)-30:len(buf)-30+len(header)+j])
	nameBuf = append(nameBuf, []byte(".")...)

	for n = j; n < m; n = j {
		j = min(n+30, m)
		nameBuf = enc.AppendEncode(nameBuf, packet[n:j])
		nameBuf = append(nameBuf, []byte(".")...)
	}

	nameBuf = append(nameBuf, tld...)
	name.Length = uint8(len(nameBuf))

	// the one question carries the header in its first label, which is all
	// the decoder pairs a response with. a pump request is this with no
	// packet bytes.
	err = b.Question(dnsmessage.Question{
		Name:  name,
		Type:  dnsmessage.TypeTXT,
		Class: dnsmessage.ClassINET,
	})
	if err != nil {
		return
	}

	err = b.StartAdditionals()
	if err != nil {
		return
	}
	err = b.OPTResource(dnsEdnsResourceHeader(), dnsmessage.OPTResource{})
	if err != nil {
		return
	}

	out, err = b.Finish()
	return
}

// the opt record both ends emit: root name, the advertised udp payload size,
// extended rcode 0, version 0, do clear.
func dnsEdnsResourceHeader() dnsmessage.ResourceHeader {
	var h dnsmessage.ResourceHeader
	h.SetEDNS0(dnsEdnsUdpPayloadByteCount, dnsmessage.RCodeSuccess, false)
	return h
}

// The encoder emits one question (two on legacy clients) and at most two
// carrier answers. Leave room for resolver-added answer records. Check the
// section counts before the DNS parser can allocate expanded records.
const dnsCarrierFragmentBudget = 157
const dnsCarrierMaxQuestions = 2
const dnsCarrierMaxAnswers = 16

func dnsCarrierSectionCountsValid(packet []byte) bool {
	return len(packet) >= 12 && binary.BigEndian.Uint16(packet[4:6]) <= dnsCarrierMaxQuestions &&
		binary.BigEndian.Uint16(packet[6:8]) <= dnsCarrierMaxAnswers
}

// Validate each fragment against the remaining destination before asking
// an encoding to write it. On error no partially decoded record is exposed.
func decodeDnsCarrierFragment(dst, src []byte, decodedLen func(int) int, decode func([]byte, []byte) (int, error)) (int, error) {
	if decodedLen(len(src)) > len(dst) {
		return 0, errors.New("DNS fragment exceeds decode buffer")
	}
	return decode(dst, src)
}

// A well-formed request with a TXT question under a carrier tld whose name
// encodes no complete pt header. It is an ordinary query for that name, which
// no carrier client sends.
var errDnsRequestNotCarrier = errors.New("DNS request name encodes no carrier header")

// errDnsRequestNotCarrier is the error of a request that is an ordinary query
// under a carrier tld; any other error is of a malformed one.
// edns reports whether the request carried an opt record, which marks a
// client that expects one in the paired response. A request from before
// the single-question shape carries none.
// question is the request's first question, the data question of a request
// from before that shape, for the response to repeat.
// out is a slice of buf, valid until the caller reuses buf; tld is one of tlds.
func decodeDnsRequest(packet []byte, buf []byte, tlds [][]byte) (id uint16, header [18]byte, out []byte, tld []byte, err error, otherData bool, edns bool, question *dnsmessage.Question) {
	enc := base32.HexEncoding.WithPadding(base32.NoPadding)

	buf, err = dnsCarrierCodecBuffer(buf)
	if err != nil {
		return
	}

	if !dnsCarrierSectionCountsValid(packet) {
		err = errors.New("invalid DNS request section counts")
		return
	}
	p := &dnsmessage.Parser{}
	var h dnsmessage.Header
	h, err = p.Start(packet)
	if err != nil {
		return
	}
	if h.Response {
		err = errors.New("DNS message is not a question")
		return
	}
	id = h.ID

	n := 0

	var qs []dnsmessage.Question
	qs, err = p.AllQuestions()
	if err != nil {
		return
	}
	for _, q := range qs {
		switch q.Type {
		case dnsmessage.TypeTXT:
			tld = func() []byte {
				for _, tld := range tlds {
					if len(tld) < int(q.Name.Length) &&
						slices.Equal(tld, q.Name.Data[int(q.Name.Length)-len(tld):int(q.Name.Length)]) &&
						q.Name.Data[int(q.Name.Length)-len(tld)-1] == '.' {
						return tld
					}
				}
				return nil
			}()
			if tld == nil {
				// a TXT question outside every encoding tld is a forwarder
				// query, not a translation query (A6). Without this it fell
				// through as an empty translation packet and was dropped, so
				// the forwarder never saw it.
				otherData = true
				continue
			}

			var j int
			for i := 0; i < int(q.Name.Length)-len(tld); i = j + 1 {
				for j = i; j < int(q.Name.Length)-len(tld); j += 1 {
					if q.Name.Data[j] == '.' {
						break
					}
				}

				var m int
				m, err = decodeDnsCarrierFragment(buf[n:], q.Name.Data[i:j], enc.DecodedLen, enc.Decode)
				if err != nil {
					err = errDnsRequestNotCarrier
					return
				}
				if 0 < n && i == 0 && m <= 18 {
					// a header-only question after the data question is the
					// pump question of a request from before the
					// single-question shape; it repeats the header already
					// read, so ignore it. keep this while such clients exist.
					break
				}
				n += m
			}
		default:
			otherData = true
		}

	}

	if !otherData {
		edns, err = dnsAdditionalsHaveEdns(p)
		if err != nil {
			return
		}
	}

	if !otherData {
		if n < len(header) {
			err = errDnsRequestNotCarrier
			return
		}
		header = [18]byte(buf[:len(header)])
		out = buf[len(header):n]
		question = &qs[0]
	}

	return
}

// reports whether the message's additional section holds an opt record. The
// parser must be positioned after the question section; the answer and
// authority sections are skipped, which a request leaves empty.
func dnsAdditionalsHaveEdns(p *dnsmessage.Parser) (edns bool, err error) {
	err = p.SkipAllAnswers()
	if err != nil {
		return
	}
	err = p.SkipAllAuthorities()
	if err != nil {
		return
	}
	for {
		var rh dnsmessage.ResourceHeader
		rh, err = p.AdditionalHeader()
		if err == dnsmessage.ErrSectionDone {
			err = nil
			return
		}
		if err != nil {
			return
		}
		if rh.Type == dnsmessage.TypeOPT {
			edns = true
		}
		err = p.SkipAdditional()
		if err != nil {
			return
		}
	}
}

// returns the number of passes of encode needed for the packet and tld
func encodeDnsResponseCount(packet []byte, tld []byte) int {

	m := 191 - 18 + 160 - len(tld)

	c := len(packet) / m
	if len(packet)%m != 0 {
		c += 1
	}

	return c
}

// https://www.iana.org/assignments/dns-parameters/dns-parameters.xhtml#dns-parameters-5

// returns number of bytes read from packet, output buffer, error.
// edns adds the opt record a request that carried one must be answered with;
// a client from before the single-question shape sent none and gets none.
// question is the paired request's. With nil, for a response no request is
// left for, the response asks for the name its records are under, which they
// point at.
// out is a slice of buf, valid until the caller reuses buf.
func encodeDnsResponse(id uint16, question *dnsmessage.Question, pumpHeader [18]byte, header [18]byte, packet []byte, buf []byte, tld []byte, edns bool) (n int, out []byte, err error) {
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
	err = b.StartQuestions()
	if err != nil {
		return
	}

	name := dnsmessage.Name{}
	nameBuf := name.Data[:0]
	nameBuf = enc.AppendEncode(nameBuf, pumpHeader[:])
	nameBuf = append(nameBuf, []byte(".")...)
	nameBuf = append(nameBuf, tld...)
	name.Length = uint8(len(nameBuf))

	if question != nil {
		err = b.Question(*question)
		// after the question, which keeps its long name out of the compression
		// table: the table would copy it for a few bytes less on the wire
		b.EnableCompression()
	} else {
		b.EnableCompression()
		err = b.Question(dnsmessage.Question{
			Name:  name,
			Type:  dnsmessage.TypeTXT,
			Class: dnsmessage.ClassINET,
		})
	}
	if err != nil {
		return
	}
	err = b.StartAnswers()
	if err != nil {
		return
	}

	n = min(len(packet), 191-len(header)-len(tld))

	// the text of each record is encoded past the end of the message so far,
	// which is at most 271 bytes after the question and 699 after the first
	// record
	t := buf[512:512]
	t = rEnc.AppendEncode(t, header[:])
	t = rEnc.AppendEncode(t, packet[:n])

	err = b.TXTResource(
		dnsmessage.ResourceHeader{
			Name:  name,
			Type:  dnsmessage.TypeTXT,
			Class: dnsmessage.ClassINET,
			TTL:   dnsCarrierAnswerTtl,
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
				TTL:   dnsCarrierAnswerTtl,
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
	// fmt.Printf("F (%d) %d = %s\n", n, len(out), string(out))
	return
}

// An answer under a name whose first label is not a header's.
var errDnsResponseHeaderLength = errors.New("invalid DNS response pump header length")

// The client decoder reads the answers, so a response with or without the
// opt record decodes the same; a server from before the single-question
// shape answers without one. An answer is under the name of a header, which
// pumpHeader is, or under the name of the question the response repeats. When
// that is no header's name, as a request's with data, pumpHeader says nothing.
// out is a slice of buf, valid until the caller reuses buf.
func decodeDnsResponse(packet []byte, buf []byte, tlds [][]byte) (id uint16, pumpHeader [18]byte, header [18]byte, out []byte, err error) {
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

	// a server from before responses repeated their question sends none
	question, questionErr := p.Question()
	if questionErr != nil && questionErr != dnsmessage.ErrSectionDone {
		err = questionErr
		return
	}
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

		if j == enc.EncodedLen(len(pumpHeader)) {
			_, err = enc.Decode(pumpHeader[:], a.Header.Name.Data[:j])
		} else {
			err = errDnsResponseHeaderLength
		}
		if err != nil {
			if questionErr != nil || a.Header.Name != question.Name {
				return
			}
			// under the question's own name, which needs no header in it
			pumpHeader = [18]byte{}
			err = nil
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
