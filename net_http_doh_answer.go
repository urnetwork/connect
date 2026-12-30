package connect

// net_http_doh_answer.go — what counts as a DoH server's answer.
//
// Now and then a server sends a body with the HTTP status of an answer that is none:
// a page, a cut message, or an answer to another question. Taken for one, it ended
// the lookup though another server had the answer, and the name did not open. So
// every body is looked at once, before anything reads it
// (dohClient.queryWireRawDetailedWithRoute). One that is no answer is that server's
// failure, as another HTTP status is, and the lookup goes on with the others.

import (
	"encoding/binary"
	"fmt"

	"golang.org/x/net/dns/dnsmessage"
)

// A DoH server's response of HTTP 200 whose body is no answer.
type dohNoAnswerError struct {
	logUrl string
}

func (self *dohNoAnswerError) Error() string {
	return fmt.Sprintf("request %s: the response is no answer to the question", self.logUrl)
}

// Whether response is a DNS message that answers query, a wire of dohQueryWire: a
// response with the query's one question, the name in any ASCII case (DNS 0x20), and
// with all the records it says it has. Any response code is an answer here, for the
// readers to judge; one that says neither what the name has nor that it does not exist
// may leave the question out, as some servers do with an error.
//
// The id is not looked at: over HTTPS the request already ties the two together.
// Whoever hands a raw answer on gives it the id of its own query (DnsResponseForQuery).
//
// Records of any type and in any section are the readers' to judge, too, and so are
// bytes past the message's end. The records are not asked for in a message that its
// server cut to a size (TC), which says itself that there is more, or in one as long
// as this client reads a body (readMaxByteCount, its ResponseMaxByteCount). Both
// messages are read in place.
func dohResponseAnswers(response []byte, query []byte, readMaxByteCount ByteCount) bool {
	var p dnsmessage.Parser
	header, err := p.Start(response)
	if err != nil || !header.Response || header.OpCode != 0 {
		return false
	}
	switch binary.BigEndian.Uint16(response[4:6]) {
	case 1:
		if !dnsSameFirstQuestion(response, query) {
			return false
		}
	case 0:
		if header.RCode == dnsmessage.RCodeSuccess || header.RCode == dnsmessage.RCodeNameError {
			return false
		}
	default:
		return false
	}
	if header.Truncated || readMaxByteCount <= ByteCount(len(response)) {
		return true
	}
	return p.SkipAllQuestions() == nil && p.SkipAllAnswers() == nil &&
		p.SkipAllAuthorities() == nil && p.SkipAllAdditionals() == nil
}

// Whether response's first question is query's: the name's labels in any ASCII case,
// and the same type and class. query is a whole message with an uncompressed question,
// and a compressed one in response is not the same, as in DnsResponseForQuery.
func dnsSameFirstQuestion(response []byte, query []byte) bool {
	nameEnd := 12
	for query[nameEnd] != 0 {
		nameEnd += 1 + int(query[nameEnd])
	}
	// the root's zero, and the type and class
	nameEnd += 1
	questionEnd := nameEnd + 4
	if len(response) < questionEnd {
		return false
	}
	// a label's length is below 'A'
	lower := func(b byte) byte {
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		return b
	}
	for i := 12; i < nameEnd; i += 1 {
		if lower(response[i]) != lower(query[i]) {
			return false
		}
	}
	return string(response[nameEnd:questionEnd]) == string(query[nameEnd:questionEnd])
}
