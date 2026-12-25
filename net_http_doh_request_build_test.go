package connect

// A DoH request's build and its response read (dohClient.
// queryWireRawDetailedWithRoute): the query's wire packed in place, its url
// in one allocation, one http request on its traced context, the client's
// header, and the body read into a buffer of its declared size. Each was
// scratch of every request on the tunnel's dns path, about 2 KB of it, which
// memory_bound_ios_dns_path_test.go's churn tests found (owner 2026-12-17:
// every per-operation scratch allocation is bounded and counted).

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"golang.org/x/net/dns/dnsmessage"
)

// The scratch a request built and read before: Message.Pack's 512-byte
// buffer and compression map, the url's encoding and formatting, a second
// copy of the request (Request.WithContext), a header of its own
// (Header.Set), and io.ReadAll's 512-byte first buffer and its limit's
// reader. Measured by name under the request, so a request that calls one of
// them again is seen.
var dohRequestScratchFunctions = map[string]bool{
	"golang.org/x/net/dns/dnsmessage.(*Message).Pack":       true,
	"golang.org/x/net/dns/dnsmessage.(*Message).AppendPack": true,
	"encoding/base64.(*Encoding).EncodeToString":            true,
	"fmt.Sprintf":                               true,
	"net/http.(*Request).WithContext":           true,
	"net/http.Header.Set":                       true,
	"net/textproto.MIMEHeader.Set":              true,
	"io.ReadAll":                                true,
	"io.LimitReader":                            true,
	"github.com/urnetwork/connect.dohQueryName": true,
}

// The scratch function above an allocation of a request, nearest first, or
// "request" for the request's other allocations, or "other".
func dohRequestScratchSiteOf(frames []runtime.Frame) string {
	request := false
	for _, frame := range frames {
		if frame.Function == "github.com/urnetwork/connect.(*dohClient).queryWireRawDetailedWithRoute" {
			request = true
			break
		}
	}
	if !request {
		return "other"
	}
	for _, frame := range frames {
		if dohRequestScratchFunctions[frame.Function] {
			return "request scratch: " + frame.Function
		}
	}
	return "request"
}

// A lookup's and a forward's requests allocate none of the scratch a request
// built and read before (dohRequestScratchFunctions). For 64 names, each
// looked up (A) and forwarded (HTTPS) on a warm cache of two synthetic
// operators on both families, answered by the synthetic transport with a
// declared length: the bytes allocated under those functions, below the
// request, from the memory profile, must be zero. Before, each request
// allocated about 2 KB of them: Pack 792 (its buffer 512, its compression
// map 256 and a name key), ReadAll 512, WithContext 320, Header.Set 368, the
// url's encoding and format 116. Runs in a process of its own
// (allocationsInFreshProcess), so no request another test left running
// allocates in the window.
func TestDohRequestAllocatesNoBuildScratch(t *testing.T) {
	if allocationsInFreshProcess(t) {
		return
	}
	const nameCount = 64
	cache := NewDohCache(dohServerListsTestSettings(func() bool { return false }))
	defer cache.Close()
	answers := newMemoryBoundIosDnsPathAnswers(t, []string{"warm", "churn"}, nameCount)
	var requestLock sync.Mutex
	requestCount := 0
	cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		requestLock.Lock()
		requestCount += 1
		requestLock.Unlock()
		return answers.roundTrip(request)
	})
	ask := func(prefix string) int {
		answered := 0
		for index := range nameCount {
			domain := fmt.Sprintf("%s-%03d.example", prefix, index)
			if 0 < len(cache.Query(t.Context(), "A", domain)) {
				answered += 1
			}
			if _, usable := cache.Forward(t.Context(), dnsTypeHttps, domain); usable {
				answered += 1
			}
		}
		return answered
	}
	if answered := ask("warm"); answered != 2*nameCount {
		t.Fatalf("warm-up: %d of %d queries answered", answered, 2*nameCount)
	}
	requestLock.Lock()
	requestsBefore := requestCount
	requestLock.Unlock()
	var answered int
	var sites []memoryBoundIosDnsPathSite
	withMemoryBoundIosDnsPathProfile(func() {
		before := readMemoryBoundIosDnsPathProfile(dohRequestScratchSiteOf)
		answered = ask("churn")
		sites = memoryBoundIosDnsPathSitesSince(readMemoryBoundIosDnsPathProfile(dohRequestScratchSiteOf), before, false)
	})
	if answered != 2*nameCount {
		t.Fatalf("%d of %d queries answered", answered, 2*nameCount)
	}
	requestLock.Lock()
	requests := int64(max(1, requestCount-requestsBefore))
	requestLock.Unlock()
	scratchByteCount := int64(0)
	for _, site := range sites {
		if site.site == "other" {
			continue
		}
		t.Logf("%s: %d bytes, %d objects, %d a request", site.site, site.allocByteCount, site.allocObjectCount, site.allocByteCount/requests)
		if strings.HasPrefix(site.site, "request scratch: ") {
			scratchByteCount += site.allocByteCount
		}
	}
	t.Logf("queries=%d requests=%d build scratch=%d (%d a request)", answered, requests, scratchByteCount, scratchByteCount/requests)
	if scratchByteCount != 0 {
		t.Errorf("%d requests allocated %d bytes of build and read scratch, %d a request, want none",
			requests, scratchByteCount, scratchByteCount/requests)
	}
}

// The query wire is the one dnsmessage.Message.Pack packs, for every name a
// lookup can ask, and a name Pack refuses fails with Pack's error; the url is
// the one the format built.
func TestDohQueryWireIsMessagePack(t *testing.T) {
	label63 := strings.Repeat("a", 63)
	names := []string{
		"",
		"example",
		"churn-000.example",
		"xn--bcher-kva.example",
		"a.b.c.d.e.f.g.h.example",
		"sub-domain-with-a-long-name.of-a-long-zone-name.example",
		label63 + ".example",
		strings.Join([]string{label63, label63, label63, strings.Repeat("b", 61)}, "."),
		strings.Join([]string{label63, label63, label63, strings.Repeat("b", 62)}, "."),
		strings.Join([]string{label63, label63, label63, strings.Repeat("b", 63)}, "."),
		strings.Repeat("c", 300),
		// refused: a 64-byte label, an empty label, a leading dot
		strings.Repeat("a", 64) + ".example",
		"a..example",
		".example",
		"example.",
	}
	types := []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsmessage.TypeTXT, dnsTypeHttps, dnsmessage.TypeSVCB}
	for _, name := range names {
		for _, qType := range types {
			var want []byte
			wantErr := func() error {
				dnsName, err := dnsmessage.NewName(name + ".")
				if err != nil {
					return fmt.Errorf("build name: %w", err)
				}
				var optHeader dnsmessage.ResourceHeader
				if err := optHeader.SetEDNS0(dohEdnsUdpPayloadSize, dnsmessage.RCodeSuccess, false); err != nil {
					return fmt.Errorf("build opt: %w", err)
				}
				msg := dnsmessage.Message{
					Header:      dnsmessage.Header{RecursionDesired: true},
					Questions:   []dnsmessage.Question{{Name: dnsName, Type: qType, Class: dnsmessage.ClassINET}},
					Additionals: []dnsmessage.Resource{{Header: optHeader, Body: &dnsmessage.OPTResource{}}},
				}
				want, err = msg.Pack()
				if err != nil {
					return fmt.Errorf("pack query: %w", err)
				}
				return nil
			}()
			var got []byte
			gotErr := func() error {
				dnsName, err := dohQueryName(name)
				if err != nil {
					return fmt.Errorf("build name: %w", err)
				}
				got, err = dohQueryWire(dnsName, qType, dohEdnsUdpPayloadSize, false)
				return err
			}()
			if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
				t.Errorf("%q %s: error %v, want %v", name, qType, gotErr, wantErr)
				continue
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%q %s: wire %x, want %x", name, qType, got, want)
				continue
			}
			if want == nil {
				continue
			}
			for _, dohUrl := range []string{dnsFailoverServerA, dnsFailoverServerB6, "https://doh.example/dns-query/abc123"} {
				wantUrl := fmt.Sprintf("%s?dns=%s", dohUrl, base64.RawURLEncoding.EncodeToString(want))
				if gotUrl := dohQueryUrl(dohUrl, got); gotUrl != wantUrl {
					t.Errorf("%q %s: url %s, want %s", name, qType, gotUrl, wantUrl)
				}
			}
		}
	}
}

// A body that reads in steps and ends with an error after its bytes.
type dohResponseBodyTestReader struct {
	reader io.Reader
	err    error
}

func (self *dohResponseBodyTestReader) Read(p []byte) (int, error) {
	n, err := self.reader.Read(p)
	if err == io.EOF && self.err != nil {
		return n, self.err
	}
	return n, err
}

// The body read is io.ReadAll(io.LimitReader(body, maxDohResponseBytes))'s,
// whatever the response declares: its length, none, less or more than the
// body holds, or past the limit; whether the body reads at once, a byte at a
// time or in halves; and with the error a body ends on. A body of its
// declared length within the limit is read into a buffer of that length and
// the byte the read that finds the end needs.
func TestDohResponseBodyReadsAsReadAll(t *testing.T) {
	errBody := errors.New("synthetic body error")
	for _, length := range []int{0, 1, 61, 511, 512, 513, 1500, maxDohResponseBytes - 1, maxDohResponseBytes, maxDohResponseBytes + 1, 40000} {
		body := make([]byte, length)
		for i := range body {
			body[i] = byte(i * 7)
		}
		for _, declared := range []int64{int64(length), -1, int64(length) / 2, int64(length) + 100, maxDohResponseBytes + 1} {
			for _, step := range []string{"whole", "one byte", "half"} {
				for _, bodyErr := range []error{nil, errBody} {
					reader := func() io.Reader {
						var r io.Reader = bytes.NewReader(body)
						switch step {
						case "one byte":
							r = iotest.OneByteReader(r)
						case "half":
							r = iotest.HalfReader(r)
						}
						return &dohResponseBodyTestReader{reader: r, err: bodyErr}
					}
					want, wantErr := io.ReadAll(io.LimitReader(reader(), maxDohResponseBytes))
					got, gotErr := readDohResponseBody(reader(), declared, maxDohResponseBytes)
					if !bytes.Equal(got, want) || !errors.Is(gotErr, wantErr) || (gotErr == nil) != (wantErr == nil) {
						t.Errorf("length %d declared %d %s err %v: read %d bytes (%v), want %d (%v)",
							length, declared, step, bodyErr, len(got), gotErr, len(want), wantErr)
					}
					if int64(length) == declared && declared < maxDohResponseBytes && cap(got) != length+1 {
						t.Errorf("length %d declared %d %s err %v: a buffer of %d bytes, want %d",
							length, declared, step, bodyErr, cap(got), length+1)
					}
				}
			}
		}
	}
}

// Every request of a client carries Accept: application/dns-message, in the
// header the client was built with, which no request writes; two caches'
// clients each have their own (CODESTYLE, the DoH owner boundary).
func TestDohRequestHeaderIsTheClientsOwn(t *testing.T) {
	const nameCount = 4
	answers := newMemoryBoundIosDnsPathAnswers(t, []string{"first", "second"}, nameCount)
	newCache := func() (*DohCache, *[]http.Header, *sync.Mutex) {
		cache := NewDohCache(dohServerListsTestSettings(func() bool { return false }))
		var headersLock sync.Mutex
		headers := []http.Header{}
		cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
			headersLock.Lock()
			headers = append(headers, request.Header)
			headersLock.Unlock()
			return answers.roundTrip(request)
		})
		return cache, &headers, &headersLock
	}
	first, firstHeaders, firstLock := newCache()
	defer first.Close()
	second, secondHeaders, secondLock := newCache()
	defer second.Close()
	for _, c := range []struct {
		cache  *DohCache
		prefix string
	}{{cache: first, prefix: "first"}, {cache: second, prefix: "second"}} {
		for index := range nameCount {
			domain := fmt.Sprintf("%s-%03d.example", c.prefix, index)
			if len(c.cache.Query(t.Context(), "A", domain)) == 0 {
				t.Fatalf("%s: no answer", domain)
			}
			if _, usable := c.cache.Forward(t.Context(), dnsTypeHttps, domain); !usable {
				t.Fatalf("%s: no usable HTTPS answer", domain)
			}
		}
	}
	check := func(cache *DohCache, headers *[]http.Header, headersLock *sync.Mutex) {
		t.Helper()
		headersLock.Lock()
		defer headersLock.Unlock()
		if len(*headers) == 0 {
			t.Fatalf("no request")
		}
		own := cache.remoteClient.header
		if own == nil {
			t.Fatalf("a cache's client has no header of its own")
		}
		for _, header := range *headers {
			if len(header) != 1 || header.Get("Accept") != "application/dns-message" || len(header["Accept"]) != 1 {
				t.Errorf("a request's header %v, want Accept: application/dns-message alone", header)
			}
		}
		if len(own) != 1 || len(own["Accept"]) != 1 || own["Accept"][0] != "application/dns-message" {
			t.Errorf("the client's header %v after its requests, want Accept: application/dns-message alone", own)
		}
	}
	check(first, firstHeaders, firstLock)
	check(second, secondHeaders, secondLock)
	firstHeader := first.remoteClient.header
	secondHeader := second.remoteClient.header
	firstHeader["X-Synthetic-Owner-Check"] = []string{"first"}
	if _, ok := secondHeader["X-Synthetic-Owner-Check"]; ok {
		t.Errorf("two caches' clients share one header")
	}
	delete(firstHeader, "X-Synthetic-Owner-Check")
}
