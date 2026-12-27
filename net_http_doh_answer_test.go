package connect

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The address the working server of these tests has for each name.
var testingDohAnswerAddr = netip.MustParseAddr("198.51.100.25")

// A body a DoH server sends with HTTP 200, made of its right answer to query.
type testingDohBody struct {
	name string
	make func(t *testing.T, query []byte, right []byte) []byte
}

// Bodies that are no answer to the query.
func testingDohNoAnswers() []testingDohBody {
	// a whole answer, with an address, to query's question with one part changed
	other := func(change func(question *dnsmessage.Question)) func(t *testing.T, query []byte, right []byte) []byte {
		return func(t *testing.T, query []byte, right []byte) []byte {
			var message dnsmessage.Message
			if err := message.Unpack(query); err != nil {
				t.Fatal(err)
			}
			change(&message.Questions[0])
			otherQuery, err := message.Pack()
			if err != nil {
				t.Fatal(err)
			}
			return testingDohPolicyWire(t, otherQuery, testingDohNoError(-1, netip.MustParseAddr("203.0.113.66")))
		}
	}
	text := func(body string) func(t *testing.T, query []byte, right []byte) []byte {
		return func(t *testing.T, query []byte, right []byte) []byte {
			return []byte(body)
		}
	}
	return []testingDohBody{
		{name: "text", make: text("not a dns message at all")},
		{name: "another text", make: text("This network asks you to sign in first")},
		{name: "a page", make: text("<!DOCTYPE html><html><body>Sign in</body></html>")},
		{name: "nothing", make: text("")},
		{name: "a header", make: func(t *testing.T, query []byte, right []byte) []byte {
			return right[:12]
		}},
		{name: "the query", make: func(t *testing.T, query []byte, right []byte) []byte {
			return query
		}},
		{name: "a cut answer", make: func(t *testing.T, query []byte, right []byte) []byte {
			return right[:len(right)-1]
		}},
		{name: "another name", make: other(func(question *dnsmessage.Question) {
			question.Name = dnsmessage.MustNewName("other.example.")
		})},
		{name: "a name of the same length", make: other(func(question *dnsmessage.Question) {
			question.Name.Data[0] ^= 1
		})},
		{name: "another type", make: other(func(question *dnsmessage.Question) {
			question.Type = dnsmessage.TypeMX
		})},
		{name: "another class", make: other(func(question *dnsmessage.Question) {
			question.Class = dnsmessage.ClassCHAOS
		})},
		{name: "another operation", make: func(t *testing.T, query []byte, right []byte) []byte {
			body := bytes.Clone(right)
			body[2] |= byte(4 << 3)
			return body
		}},
		{name: "two questions", make: func(t *testing.T, query []byte, right []byte) []byte {
			var message dnsmessage.Message
			if err := message.Unpack(right); err != nil {
				t.Fatal(err)
			}
			message.Questions = append(message.Questions, message.Questions[0])
			body, err := message.Pack()
			if err != nil {
				t.Fatal(err)
			}
			return body
		}},
		{name: "no question", make: func(t *testing.T, query []byte, right []byte) []byte {
			return testingDohWithoutQuestion(right)
		}},
	}
}

// response less its one question, which no record of it may point into.
func testingDohWithoutQuestion(response []byte) []byte {
	questionEnd := 12
	for response[questionEnd] != 0 {
		questionEnd += 1 + int(response[questionEnd])
	}
	questionEnd += 5
	body := append(bytes.Clone(response[:12]), response[questionEnd:]...)
	binary.BigEndian.PutUint16(body[4:6], 0)
	return body
}

// response marked as truncated.
func testingDohTruncated(response []byte) []byte {
	body := bytes.Clone(response)
	body[2] |= 0x02
	return body
}

// Two DoH servers that are asked together: the first sends what body makes, and
// the second its right answer once release is closed.
func testingDohAnswerCache(t *testing.T, body testingDohBody, release <-chan struct{}) *DohCache {
	t.Helper()
	cache := testingDohPolicyCache(t, nil, []string{testCustomDohA, testCustomDohB}, nil)
	cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		query := testingDohRequestQuery(t, request)
		response := testingDohPolicyWire(t, query, testingDohNoError(-1, testingDohAnswerAddr))
		if strings.Contains(testCustomDohA, request.URL.Hostname()) {
			response = body.make(t, query, response)
		} else {
			select {
			case <-release:
			case <-request.Context().Done():
				return nil, request.Context().Err()
			}
		}
		return testingDohBodyResponse(request, response), nil
	})
	return cache
}

// The message of an answer to a DoH request, without records.
func testingDohEmptyAnswer(request *http.Request) ([]byte, error) {
	query, err := base64.RawURLEncoding.DecodeString(request.URL.Query().Get("dns"))
	if err != nil {
		return nil, err
	}
	var message dnsmessage.Message
	if err := message.Unpack(query); err != nil {
		return nil, err
	}
	message.Response = true
	return message.Pack()
}

func testingDohBodyResponse(request *http.Request, body []byte) *http.Response {
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"application/dns-message"}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       request,
	}
}

// transport, whose answers' bodies are what body makes of the query and the right one.
func testingDohBodyTransport(t *testing.T, transport http.RoundTripper, body func(query []byte, right []byte) []byte) http.RoundTripper {
	return dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		response, err := transport.RoundTrip(request)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		right, err := io.ReadAll(response.Body)
		if err != nil {
			return nil, err
		}
		return testingDohBodyResponse(request, body(testingDohRequestQuery(t, request), right)), nil
	})
}

// A page's HTTPS question gets the answer of the server that has one, also when
// another server was first with a body that is none.
func TestDohForwardWaitsForAnAnswerToTheQuestion(t *testing.T) {
	forward := func(t *testing.T, body testingDohBody) {
		release := make(chan struct{})
		cache := testingDohAnswerCache(t, body, release)
		defer cache.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type forwarded struct {
			response []byte
			ok       bool
		}
		done := make(chan forwarded, 1)
		go func() {
			response, ok := cache.Forward(ctx, dnsTypeHttps, "page.example")
			done <- forwarded{response: response, ok: ok}
		}()
		// the first server's body is judged, and the second still holds its answer
		synctest.Wait()
		select {
		case early := <-done:
			t.Errorf("%s: the lookup ended (%t) with %q", body.name, early.ok, early.response)
			return
		default:
		}
		close(release)
		result := <-done
		var message dnsmessage.Message
		if err := message.Unpack(result.response); !result.ok || err != nil {
			t.Errorf("%s: forwarded %t, %v", body.name, result.ok, err)
			return
		}
		if question := message.Questions[0]; question.Name.String() != "page.example." || question.Type != dnsTypeHttps {
			t.Errorf("%s: the answer is to %v", body.name, question)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		for _, body := range testingDohNoAnswers() {
			forward(t, body)
		}
	})
}

// A name's addresses are those of the server that has them, also when another
// server was first with a body that is no answer.
func TestDohLookupWaitsForAnAnswerToTheQuestion(t *testing.T) {
	lookup := func(t *testing.T, body testingDohBody) {
		release := make(chan struct{})
		cache := testingDohAnswerCache(t, body, release)
		defer cache.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan []netip.Addr, 1)
		go func() {
			addrs, _ := cache.QueryResult(ctx, "A", "page.example")
			done <- addrs
		}()
		synctest.Wait()
		close(release)
		if addrs := <-done; len(addrs) != 1 || addrs[0] != testingDohAnswerAddr {
			t.Errorf("%s: the name has %v, want %v", body.name, addrs, testingDohAnswerAddr)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		for _, body := range testingDohNoAnswers() {
			lookup(t, body)
		}
	})
}

// A body that is no answer says nothing about the name, and none is kept: the next
// lookup, once the server answers, has the address.
func TestDohKeepsNoBodyThatIsNoAnswer(t *testing.T) {
	for _, body := range testingDohNoAnswers() {
		cache := testingDohPolicyCache(t, nil, []string{testCustomDohA}, nil)
		answers := false
		cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			query := testingDohRequestQuery(t, request)
			response := testingDohPolicyWire(t, query, testingDohNoError(-1, testingDohAnswerAddr))
			if !answers {
				response = body.make(t, query, response)
			}
			return testingDohBodyResponse(request, response), nil
		})
		if addrs, authoritative := cache.QueryResult(t.Context(), "A", "page.example"); authoritative || len(addrs) != 0 {
			t.Errorf("%s: the name has %v, authoritative %t", body.name, addrs, authoritative)
		}
		if testingDohCacheEntry(cache, "A", "page.example") != nil {
			t.Errorf("%s: something is kept of it", body.name)
		}
		if response, ok := cache.Forward(t.Context(), dnsTypeHttps, "page.example"); ok {
			t.Errorf("%s: forwarded %q", body.name, response)
		}
		answers = true
		if addrs, _ := cache.QueryResult(t.Context(), "A", "page.example"); len(addrs) != 1 || addrs[0] != testingDohAnswerAddr {
			t.Errorf("%s: afterwards the name has %v, want %v", body.name, addrs, testingDohAnswerAddr)
		}
	}
}

// An answer whose lifetime ran out while the host slept is still served when no server
// answers, for the bound of a stale one. A body that is no answer is not served in its
// place, fresh or stale, and does not replace it.
func TestDohServesTheLastAnswerBesideABodyThatIsNone(t *testing.T) {
	const ttl = 60 * time.Second
	keys := []DohKey{NewDohKey("A", "page.example"), NewDohKey(dnsTypeHttps.String(), "page.example")}
	for _, body := range testingDohNoAnswers() {
		cache := testingDohPolicyCache(t, nil, []string{testCustomDohA}, nil)
		answers := true
		cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			query := testingDohRequestQuery(t, request)
			var message dnsmessage.Message
			if err := message.Unpack(query); err != nil {
				t.Fatal(err)
			}
			response := dnsFailoverResponse(t, message.ID, message.Questions[0], dnsFailoverAnswer{
				addrs: []netip.Addr{testingDohAnswerAddr}, httpsHint: testingDohAnswerAddr, ttl: uint32(ttl / time.Second),
			})
			if !answers {
				response = body.make(t, query, response)
			}
			return testingDohBodyResponse(request, response), nil
		})
		// the kept answers, their lifetimes as they are once the host has slept for a time
		kept := func(sleep time.Duration) []*DohResult {
			hostClock := newTestHostClock(t)
			hostClock.awake(ttl)
			hostClock.sleep(-sleep)
			cache.stateLock.Lock()
			defer cache.stateLock.Unlock()
			results := []*DohResult{}
			for _, key := range keys {
				result := cache.queryResultExpiration[key]
				results = append(results, result)
				if result == nil || sleep == 0 {
					continue
				}
				result.Expiration = hostClock.Now()
				for addr := range result.AddrExpirations {
					result.AddrExpirations[addr] = hostClock.Now()
				}
			}
			return results
		}

		cache.QueryResult(t.Context(), "A", "page.example")
		answered := cache.forward(t.Context(), dnsTypeHttps, "page.example", false)
		if !answered.usable || answered.stale {
			t.Fatalf("%s: the right answer is not taken", body.name)
		}
		answers = false
		before := kept(2 * ttl)
		if result, _ := cache.queryResult(t.Context(), keys[0]); !result.stale || !slices.Equal(result.addrs, []netip.Addr{testingDohAnswerAddr}) {
			t.Errorf("%s: after a sleep the name has %v, stale %t, want the last answer, stale", body.name, result.addrs, result.stale)
		}
		if result := cache.forward(t.Context(), dnsTypeHttps, "page.example", false); !result.usable || !result.stale || !slices.Equal(parseHttpsHints(result.response), []netip.Addr{testingDohAnswerAddr}) {
			t.Errorf("%s: after a sleep forwarded %q, usable %t, stale %t, want the last answer, stale", body.name, result.response, result.usable, result.stale)
		}
		if after := kept(0); !slices.Equal(after, before) {
			t.Errorf("%s: the last answer is replaced", body.name)
		}

		kept(2*ttl + dohStaleServeBound)
		if result, _ := cache.queryResult(t.Context(), keys[0]); result.authoritative || len(result.addrs) != 0 {
			t.Errorf("%s: past the bound the name has %v, authoritative %t, stale %t", body.name, result.addrs, result.authoritative, result.stale)
		}
		if result := cache.forward(t.Context(), dnsTypeHttps, "page.example", false); result.usable {
			t.Errorf("%s: past the bound forwarded %q, stale %t", body.name, result.response, result.stale)
		}
	}
}

// An address in use is resolved again before its lifetime ends. A body that is no
// answer then changes nothing: the address serves until its end, and none of the body
// after it.
func TestDohKeepsTheAddressInUseBesideABodyThatIsNone(t *testing.T) {
	refresh := func(t *testing.T, body testingDohBody) {
		resolver := newDohRefreshTestResolver(t, 0.25)
		defer resolver.cache.Close()
		answers := true
		resolver.cache.remoteClient.httpClient.Transport = testingDohBodyTransport(t, resolver.cache.remoteClient.httpClient.Transport, func(query []byte, right []byte) []byte {
			if answers {
				return right
			}
			return body.make(t, query, right)
		})
		startTime := time.Now()
		resolver.check(t, body.name+": first", 1, dohRefreshTestDelay)
		answers = false
		time.Sleep(time.Until(startTime.Add(240 * time.Second)))
		resolver.check(t, body.name+": in the last quarter", 1, 0)
		time.Sleep(time.Second)
		synctest.Wait()
		earlyCount := resolver.requestCount.Load()
		if earlyCount < 2 {
			t.Fatalf("%s: no resolution ahead of the end (%d requests)", body.name, earlyCount)
		}
		time.Sleep(time.Until(startTime.Add(299 * time.Second)))
		resolver.check(t, body.name+": just before the end", 1, 0)
		answers = true
		time.Sleep(time.Until(startTime.Add(301 * time.Second)))
		resolver.check(t, body.name+": after the end", byte(earlyCount+1), dohRefreshTestDelay)
	}
	synctest.Test(t, func(t *testing.T) {
		for _, body := range testingDohNoAnswers() {
			refresh(t, body)
		}
	})
}

// A server that sends its requests on to a page has not answered: the page says
// nothing about the name, and nothing is kept of it.
func TestDohRedirectToAPageIsNoAnswer(t *testing.T) {
	cache := testingDohPolicyCache(t, nil, []string{testCustomDohA, testCustomDohB}, nil)
	var pageReads atomic.Int32
	cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Hostname() == "portal.example" {
			response := testingDohBodyResponse(request, []byte("This network asks you to sign in first"))
			response.Header.Set("Content-Type", "text/html")
			pageReads.Add(1)
			return response, nil
		}
		if strings.Contains(testCustomDohA, request.URL.Hostname()) {
			response := testingDohBodyResponse(request, nil)
			response.StatusCode = http.StatusFound
			response.Header.Set("Location", "https://portal.example/sign-in")
			return response, nil
		}
		return nil, errors.New("connection refused")
	})
	addrs, authoritative := cache.QueryResult(t.Context(), "A", "page.example")
	if authoritative || len(addrs) != 0 {
		t.Errorf("the name has %v, authoritative %t", addrs, authoritative)
	}
	if testingDohCacheEntry(cache, "A", "page.example") != nil {
		t.Error("something is kept of the page")
	}
	if pageReads.Load() == 0 {
		t.Error("the redirect was not followed")
	}
}

// The forms in which a server answers a question, all of them answers.
func TestDohTakesTheAnswersServersSend(t *testing.T) {
	// right, unpacked, changed and packed again
	repack := func(change func(message *dnsmessage.Message)) func(t *testing.T, query []byte, right []byte) []byte {
		return func(t *testing.T, query []byte, right []byte) []byte {
			var message dnsmessage.Message
			if err := message.Unpack(right); err != nil {
				t.Fatal(err)
			}
			change(&message)
			body, err := message.Pack()
			if err != nil {
				t.Fatal(err)
			}
			return body
		}
	}
	record := func(name string, body dnsmessage.ResourceBody) dnsmessage.Resource {
		return dnsmessage.Resource{
			Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name), Class: dnsmessage.ClassINET, TTL: 60},
			Body:   body,
		}
	}
	ns := record("example.", &dnsmessage.NSResource{NS: dnsmessage.MustNewName("ns.example.")})
	glue := record("ns.example.", &dnsmessage.AResource{A: [4]byte{192, 0, 2, 53}})
	bodies := []testingDohBody{
		{name: "another id", make: repack(func(message *dnsmessage.Message) {
			message.ID ^= 0x5a5a
		})},
		{name: "the name in capitals", make: repack(func(message *dnsmessage.Message) {
			message.Questions[0].Name = dnsmessage.MustNewName("PaGe.ExAmPlE.")
		})},
		{name: "an alias", make: repack(func(message *dnsmessage.Message) {
			alias := record("page.example.", &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName("host.example.")})
			message.Answers[0].Header.Name = dnsmessage.MustNewName("host.example.")
			message.Answers = append([]dnsmessage.Resource{alias}, message.Answers...)
		})},
		{name: "a signature", make: repack(func(message *dnsmessage.Message) {
			message.Answers = append(message.Answers, record("page.example.", &dnsmessage.UnknownResource{
				Type: dnsmessage.Type(46), Data: bytes.Repeat([]byte{7}, 90),
			}))
		})},
		{name: "more records", make: repack(func(message *dnsmessage.Message) {
			message.Authorities = append(message.Authorities, ns)
			message.Additionals = append(message.Additionals, glue)
		})},
		{name: "no extended dns", make: repack(func(message *dnsmessage.Message) {
			message.Additionals = nil
		})},
		{name: "padding", make: repack(func(message *dnsmessage.Message) {
			var header dnsmessage.ResourceHeader
			if err := header.SetEDNS0(1232, dnsmessage.RCodeSuccess, false); err != nil {
				t.Fatal(err)
			}
			message.Additionals = []dnsmessage.Resource{{Header: header, Body: &dnsmessage.OPTResource{
				Options: []dnsmessage.Option{{Code: 12, Data: make([]byte, 300)}},
			}}}
		})},
		{name: "bytes past the end", make: func(t *testing.T, query []byte, right []byte) []byte {
			return append(bytes.Clone(right), 0, 0, 0, 0)
		}},
		{name: "more than is read of a body", make: repack(func(message *dnsmessage.Message) {
			for range maxDohResponseBytes/1000 + 1 {
				message.Answers = append(message.Answers, record("page.example.", &dnsmessage.UnknownResource{
					Type: dnsmessage.Type(46), Data: bytes.Repeat([]byte{7}, 1000),
				}))
			}
		})},
		{name: "truncated within the last record", make: func(t *testing.T, query []byte, right []byte) []byte {
			var message dnsmessage.Message
			if err := message.Unpack(right); err != nil {
				t.Fatal(err)
			}
			message.Truncated = true
			message.Answers = append(message.Answers, message.Answers[0])
			message.Additionals = nil
			body, err := message.Pack()
			if err != nil {
				t.Fatal(err)
			}
			return body[:len(body)-3]
		}},
	}
	for _, body := range bodies {
		cache := testingDohPolicyCache(t, nil, []string{testCustomDohA}, nil)
		cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			query := testingDohRequestQuery(t, request)
			response := testingDohPolicyWire(t, query, testingDohNoError(-1, testingDohAnswerAddr))
			return testingDohBodyResponse(request, body.make(t, query, response)), nil
		})
		if addrs, _ := cache.QueryResult(t.Context(), "A", "page.example"); len(addrs) != 1 || addrs[0] != testingDohAnswerAddr {
			t.Errorf("%s: the name has %v, want %v", body.name, addrs, testingDohAnswerAddr)
		}
		if _, ok := cache.Forward(t.Context(), dnsmessage.TypeA, "page.example"); !ok {
			t.Errorf("%s: not forwarded", body.name)
		}
	}
}

// An app gets every answer under the id of its own query, whichever id the server's
// answer has: over UDP and TCP, for an address and an HTTPS question, also one that is
// answered from the cache.
func TestDnsAnswerHasTheIdOfTheAppsQuery(t *testing.T) {
	mux, rec := newTestingDnsOptMux(t)
	httpClient := mux.mux.Tun().DohCache().remoteClient.httpClient
	httpClient.Transport = testingDohBodyTransport(t, httpClient.Transport, func(query []byte, right []byte) []byte {
		binary.BigEndian.PutUint16(right[0:2], 0x5a5a)
		return right
	})
	id := uint16(0x7100)
	for _, qType := range []dnsmessage.Type{dnsmessage.TypeA, dnsTypeHttps} {
		for _, asked := range []string{"asked", "asked again"} {
			for _, name := range []string{"udp.example.", "tcp.example."} {
				id += 1
				query := testingDnsClientQuery(t, name, qType, id, false)
				var reply []byte
				if name == "udp.example." {
					reply = testingDnsUdpExchange(t, mux, rec, query)
				} else {
					reply = mux.resolveDnsTcpQuery(query)
				}
				var message dnsmessage.Message
				if err := message.Unpack(reply); err != nil {
					t.Fatalf("%s %v, %s: %v", name, qType, asked, err)
				}
				if message.ID != id || message.RCode != dnsmessage.RCodeSuccess || len(message.Answers) != 1 {
					t.Errorf("%s %v, %s: id %#x, %v with %d answers, want id %#x and the answer", name, qType, asked, message.ID, message.RCode, len(message.Answers), id)
				}
			}
		}
	}
}

// Answers that are truncated before the first record of the asked type.
func testingDohTruncatedAnswers() []testingDohBody {
	alias := func(t *testing.T, query []byte, right []byte) []byte {
		var message dnsmessage.Message
		if err := message.Unpack(right); err != nil {
			t.Fatal(err)
		}
		message.Answers = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: message.Questions[0].Name, Class: dnsmessage.ClassINET, TTL: 60},
			Body:   &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName("host.example.")},
		}}
		body, err := message.Pack()
		if err != nil {
			t.Fatal(err)
		}
		return testingDohTruncated(body)
	}
	return []testingDohBody{
		{name: "no record", make: func(t *testing.T, query []byte, right []byte) []byte {
			return testingDohTruncated(testingDohPolicyWire(t, query, testingDohNoError(-1)))
		}},
		{name: "an alias alone", make: alias},
		{name: "a record that is not there", make: func(t *testing.T, query []byte, right []byte) []byte {
			body := testingDohTruncated(testingDohPolicyWire(t, query, testingDohNoError(-1)))
			binary.BigEndian.PutUint16(body[6:8], 1)
			return body
		}},
		{name: "a record cut short", make: func(t *testing.T, query []byte, right []byte) []byte {
			return testingDohTruncated(right[:len(right)-2])
		}},
	}
}

// A truncated answer without a record of the asked type does not say that the name has
// none: the lookup has failed at that server, and nothing is kept. The next lookup, once
// the server sends the record, has it.
func TestDohLookupTakesNoTruncatedAnswerForNone(t *testing.T) {
	for _, body := range testingDohTruncatedAnswers() {
		for _, recordType := range []string{"A", "AAAA"} {
			addr := map[string]netip.Addr{"A": testingDohAnswerAddr, "AAAA": netip.MustParseAddr("2001:db8::25")}[recordType]
			truncates := true
			cache := testingDohPolicyCache(t, nil, []string{testCustomDohA}, nil)
			cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
				query := testingDohRequestQuery(t, request)
				response := testingDohPolicyWire(t, query, testingDohNoError(-1, addr))
				if truncates {
					response = body.make(t, query, response)
				}
				return testingDohBodyResponse(request, response), nil
			})
			if addrs, authoritative := cache.QueryResult(t.Context(), recordType, "page.example"); authoritative || len(addrs) != 0 {
				t.Errorf("%s, %s: the name has %v, authoritative %t", body.name, recordType, addrs, authoritative)
			}
			if testingDohCacheEntry(cache, recordType, "page.example") != nil {
				t.Errorf("%s, %s: something is kept of it", body.name, recordType)
			}
			truncates = false
			if addrs, _ := cache.QueryResult(t.Context(), recordType, "page.example"); len(addrs) != 1 || addrs[0] != addr {
				t.Errorf("%s, %s: afterwards the name has %v, want %v", body.name, recordType, addrs, addr)
			}
		}
	}
}

// An app that gets a truncated answer asks again over TCP. The answer is passed on to
// it, and not kept: the second question is asked at a server again.
func TestDohForwardKeepsNoTruncatedAnswer(t *testing.T) {
	for _, body := range testingDohTruncatedAnswers() {
		truncates := true
		cache := testingDohPolicyCache(t, nil, []string{testCustomDohA}, nil)
		cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			query := testingDohRequestQuery(t, request)
			var message dnsmessage.Message
			if err := message.Unpack(query); err != nil {
				t.Fatal(err)
			}
			response := dnsFailoverResponse(t, message.ID, message.Questions[0], dnsFailoverAnswer{httpsHint: testingDohAnswerAddr, ttl: 300})
			if truncates {
				response = body.make(t, query, response)
			}
			return testingDohBodyResponse(request, response), nil
		})
		var parser dnsmessage.Parser
		response, ok := cache.Forward(t.Context(), dnsTypeHttps, "page.example")
		if header, err := parser.Start(response); !ok || err != nil || !header.Truncated {
			t.Errorf("%s: forwarded %t, truncated %t, %v", body.name, ok, header.Truncated, err)
		}
		truncates = false
		response, ok = cache.Forward(t.Context(), dnsTypeHttps, "page.example")
		if hints := parseHttpsHints(response); !ok || !slices.Equal(hints, []netip.Addr{testingDohAnswerAddr}) {
			t.Errorf("%s: asked again: forwarded %t with %v, want %v", body.name, ok, hints, testingDohAnswerAddr)
		}
	}
}

// A server that has no address for a name, or no such name, answers with the zone's
// record beside the question, and that is what the name's lookup says. That there is no
// such name needs no record, so a truncated answer says it too.
func TestDohTakesAnAnswerWithoutRecords(t *testing.T) {
	for _, c := range []struct {
		rcode     dnsmessage.RCode
		truncated bool
	}{
		{rcode: dnsmessage.RCodeSuccess},
		{rcode: dnsmessage.RCodeNameError},
		{rcode: dnsmessage.RCodeNameError, truncated: true},
	} {
		cache := testingDohPolicyCache(t, nil, []string{testCustomDohA}, nil)
		cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			var message dnsmessage.Message
			if err := message.Unpack(testingDohRequestQuery(t, request)); err != nil {
				t.Fatal(err)
			}
			message.Response = true
			message.RCode = c.rcode
			message.Truncated = c.truncated
			message.Authorities = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("example."), Class: dnsmessage.ClassINET, TTL: 60},
				Body: &dnsmessage.SOAResource{
					NS: dnsmessage.MustNewName("ns.example."), MBox: dnsmessage.MustNewName("admin.example."), MinTTL: 60,
				},
			}}
			body, err := message.Pack()
			if err != nil {
				t.Fatal(err)
			}
			return testingDohBodyResponse(request, body), nil
		})
		if addrs, authoritative := cache.QueryResult(t.Context(), "A", "page.example"); !authoritative || len(addrs) != 0 {
			t.Errorf("%v, truncated %t: the name has %v, authoritative %t", c.rcode, c.truncated, addrs, authoritative)
		}
		if _, ok := cache.Forward(t.Context(), dnsTypeHttps, "page.example"); !ok {
			t.Errorf("%v, truncated %t: not forwarded", c.rcode, c.truncated)
		}
	}
}

// An error is a server's answer with or without the question: the server is reached,
// which a lookup's caller tells from a path on which nothing answers.
func TestDohTakesAnErrorWithoutItsQuestion(t *testing.T) {
	for _, rcode := range []dnsmessage.RCode{
		dnsmessage.RCodeFormatError, dnsmessage.RCodeServerFailure, dnsmessage.RCodeNotImplemented, dnsmessage.RCodeRefused,
	} {
		for _, question := range []bool{true, false} {
			cache := testingDohPolicyCache(t, nil, []string{testCustomDohA}, nil)
			cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
				body := testingDohPolicyWire(t, testingDohRequestQuery(t, request), testingDohPolicyAnswer{rcode: rcode, ede: -1})
				if !question {
					body = testingDohWithoutQuestion(body)
				}
				return testingDohBodyResponse(request, body), nil
			})
			body, err := cache.remoteClient.queryWireRawDetailed(t.Context(), testCustomDohA, dnsmessage.TypeA, "page.example")
			if err != nil || len(body) < 12 || dnsmessage.RCode(body[3]&0x0f) != rcode {
				t.Errorf("%v with its question %t: %v", rcode, question, err)
			}
		}
	}
}
