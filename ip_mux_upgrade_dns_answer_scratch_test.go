package connect

// The answers the mux builds and forwards (buildDnsResponse,
// DnsResponseWithoutOpt) and the names it maps (Punycode): an address answer
// in a buffer of its size, a forwarded response that has no OPT record left as
// it is without unpacking it, one that has one repacked into a buffer of its
// size, and one idna profile. Each was scratch of every question on the
// tunnel's dns path, about 1 KB of it, which memory_bound_ios_dns_path_test.go's
// churn tests found (owner 2026-12-17: every per-operation scratch allocation
// is bounded and counted).

import (
	"bytes"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// A forwarded response of question: an HTTPS record with an ipv4hint, as a CDN
// origin answers, with an OPT record when opt.
func dnsAnswerScratchHttpsResponse(t *testing.T, question dnsmessage.Question, opt bool) []byte {
	t.Helper()
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{Response: true, RecursionAvailable: true})
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := b.Question(question); err != nil {
		t.Fatal(err)
	}
	if err := b.StartAnswers(); err != nil {
		t.Fatal(err)
	}
	var r dnsmessage.HTTPSResource
	r.Priority = 1
	r.Target = dnsmessage.MustNewName(".")
	hint := netip.MustParseAddr("203.0.113.7").As4()
	r.SetParam(dnsmessage.SVCParamIPv4Hint, hint[:])
	if err := b.HTTPSResource(dnsmessage.ResourceHeader{Name: question.Name, Class: dnsmessage.ClassINET, TTL: 300}, r); err != nil {
		t.Fatal(err)
	}
	if opt {
		if err := b.StartAdditionals(); err != nil {
			t.Fatal(err)
		}
		var optHeader dnsmessage.ResourceHeader
		if err := optHeader.SetEDNS0(dohEdnsUdpPayloadSize, dnsmessage.RCodeSuccess, false); err != nil {
			t.Fatal(err)
		}
		if err := b.OPTResource(optHeader, dnsmessage.OPTResource{}); err != nil {
			t.Fatal(err)
		}
	}
	response, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// An address answer is built in a buffer of its own size, for A and AAAA
// questions and up to four addresses, and so is a status response; a
// forwarded response with no OPT record is returned as it is with no
// allocation, and one with an OPT record is repacked into a buffer no larger
// than the response; a name is mapped with no allocation. Before, an
// answer's and a status response's buffers were dnsmessage's 512 bytes, a
// response with no OPT record was unpacked whole to find it had none, a
// repack's buffer was 512 bytes, and every name built its idna profile
// (three allocations).
func TestDnsAnswersAreBuiltInTheirSize(t *testing.T) {
	for _, name := range []string{"a.example.", "churn-000.example.", "sub-domain-with-a-long-name.of-a-long-zone-name.example."} {
		for _, qType := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
			question := dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: qType, Class: dnsmessage.ClassINET}
			for addrCount := range 5 {
				addrs := []netip.Addr{}
				for i := range addrCount {
					if qType == dnsmessage.TypeA {
						addrs = append(addrs, netip.AddrFrom4([4]byte{203, 0, 113, byte(i + 1)}))
					} else {
						addrs = append(addrs, netip.MustParseAddr(fmt.Sprintf("2001:db8::%d", i+1)))
					}
				}
				response, err := buildDnsResponse(7, question, addrs, 60)
				if err != nil {
					t.Fatal(err)
				}
				if cap(response) != len(response) {
					t.Errorf("%s %s %d addresses: an answer of %d bytes in a buffer of %d", name, qType, addrCount, len(response), cap(response))
				}
			}
		}
	}

	question := dnsmessage.Question{Name: dnsmessage.MustNewName("churn-000.example."), Type: dnsTypeHttps, Class: dnsmessage.ClassINET}
	for _, status := range []struct {
		rcode     dnsmessage.RCode
		truncated bool
	}{{rcode: dnsmessage.RCodeServerFailure}, {rcode: dnsmessage.RCodeSuccess, truncated: true}} {
		response, err := buildDnsStatusResponse(7, question, status.rcode, status.truncated)
		if err != nil {
			t.Fatal(err)
		}
		if cap(response) != len(response) {
			t.Errorf("a status response (%s, truncated %t) of %d bytes in a buffer of %d", status.rcode, status.truncated, len(response), cap(response))
		}
	}
	withoutOpt := dnsAnswerScratchHttpsResponse(t, question, false)
	if allocs := testing.AllocsPerRun(100, func() {
		if got := DnsResponseWithoutOpt(withoutOpt); !bytes.Equal(got, withoutOpt) {
			t.Fatalf("a response with no OPT record changed")
		}
	}); allocs != 0 {
		t.Errorf("a response with no OPT record allocated %.0f times, want none", allocs)
	}
	withOpt := dnsAnswerScratchHttpsResponse(t, question, true)
	if repacked := DnsResponseWithoutOpt(withOpt); len(withOpt) < cap(repacked) {
		t.Errorf("a response of %d bytes repacked into a buffer of %d", len(withOpt), cap(repacked))
	}

	if allocs := testing.AllocsPerRun(100, func() {
		if _, err := Punycode("churn-000.example"); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Errorf("a name mapped with %.0f allocations, want none", allocs)
	}
}

// A status response is the one a compressing builder of 512 bytes built: for
// SERVFAIL and a truncated answer, and names from one label to 254 bytes.
func TestDnsStatusResponseIsTheCompressingBuilders(t *testing.T) {
	label63 := strings.Repeat("a", 63)
	for _, name := range []string{"example.", "churn-000.example.", strings.Join([]string{label63, label63, label63, strings.Repeat("b", 61)}, ".") + "."} {
		for _, qType := range []dnsmessage.Type{dnsmessage.TypeA, dnsTypeHttps, dnsmessage.TypeTXT} {
			question := dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: qType, Class: dnsmessage.ClassINET}
			for _, truncated := range []bool{false, true} {
				for _, rcode := range []dnsmessage.RCode{dnsmessage.RCodeServerFailure, dnsmessage.RCodeSuccess} {
					builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
						ID:                 9,
						Response:           true,
						RecursionAvailable: true,
						Truncated:          truncated,
						RCode:              rcode,
					})
					builder.EnableCompression()
					builder.StartQuestions()
					builder.Question(question)
					want, err := builder.Finish()
					if err != nil {
						t.Fatal(err)
					}
					got, err := buildDnsStatusResponse(9, question, rcode, truncated)
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(got, want) {
						t.Errorf("%s %s %s truncated %t: %x, want %x", name, qType, rcode, truncated, got, want)
					}
				}
			}
		}
	}
}

// A response less its OPT record is the one Unpack and Pack made: for
// responses with and without one, with other additional records beside it,
// and for responses that do not walk or do not unpack, which are returned as
// they are.
func TestDnsResponseWithoutOptIsUnpackAndPack(t *testing.T) {
	// the response as it was made before: unpacked whole, repacked by Pack
	reference := func(response []byte) []byte {
		var message dnsmessage.Message
		if err := message.Unpack(response); err != nil {
			return response
		}
		additionals := make([]dnsmessage.Resource, 0, len(message.Additionals))
		for _, additional := range message.Additionals {
			if additional.Header.Type != dnsmessage.TypeOPT {
				additionals = append(additionals, additional)
			}
		}
		if len(additionals) == len(message.Additionals) {
			return response
		}
		message.Additionals = additionals
		packed, err := message.Pack()
		if err != nil {
			return response
		}
		return packed
	}
	question := dnsmessage.Question{Name: dnsmessage.MustNewName("churn-000.example."), Type: dnsTypeHttps, Class: dnsmessage.ClassINET}
	responses := [][]byte{
		dnsAnswerScratchHttpsResponse(t, question, false),
		dnsAnswerScratchHttpsResponse(t, question, true),
		{},
		{0, 1, 2},
	}
	// an A answer with a glue record and an OPT record beside it
	{
		b := dnsmessage.NewBuilder(nil, dnsmessage.Header{Response: true})
		b.EnableCompression()
		aQuestion := dnsmessage.Question{Name: dnsmessage.MustNewName("glue.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
		b.StartQuestions()
		b.Question(aQuestion)
		b.StartAnswers()
		b.AResource(dnsmessage.ResourceHeader{Name: aQuestion.Name, Class: dnsmessage.ClassINET, TTL: 60}, dnsmessage.AResource{A: [4]byte{203, 0, 113, 9}})
		b.StartAdditionals()
		b.AResource(dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("ns.glue.example."), Class: dnsmessage.ClassINET, TTL: 60}, dnsmessage.AResource{A: [4]byte{203, 0, 113, 10}})
		var optHeader dnsmessage.ResourceHeader
		optHeader.SetEDNS0(dohEdnsUdpPayloadSize, dnsmessage.RCodeSuccess, false)
		b.OPTResource(optHeader, dnsmessage.OPTResource{})
		response, err := b.Finish()
		if err != nil {
			t.Fatal(err)
		}
		responses = append(responses, response)
	}
	// every truncation of each, which walks or unpacks only so far
	whole := len(responses)
	for _, response := range responses[:whole] {
		for n := range len(response) {
			responses = append(responses, bytes.Clone(response[:n]))
		}
	}
	for i, response := range responses {
		want := reference(bytes.Clone(response))
		if got := DnsResponseWithoutOpt(bytes.Clone(response)); !bytes.Equal(got, want) {
			t.Errorf("response %d (%d bytes): %x, want %x", i, len(response), got, want)
		}
	}
	if found, ok := dnsResponseHasOpt(responses[1]); !ok || !found {
		t.Errorf("a response with an OPT record read as found=%t ok=%t", found, ok)
	}
	if found, ok := dnsResponseHasOpt(DnsResponseWithoutOpt(responses[1])); !ok || found {
		t.Errorf("a response less its OPT record read as found=%t ok=%t", found, ok)
	}
}
