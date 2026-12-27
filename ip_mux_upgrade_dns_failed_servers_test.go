package connect

// A name that some of the DNS servers cannot answer while the others can. The
// servers are the product's default ones, so that the rules for built-in
// servers apply; the transport under them is synthetic and answers in virtual
// time, so every time is exact.

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const dnsFailedName = "page-000.example"

// What a synthetic server sends for a name in place of its answer: a DNS
// message, bytes that are none, an HTTP status, or nothing at all.
type dnsFailedResponse struct {
	answer     testingDohPolicyAnswer
	garbage    bool
	httpStatus int
	silent     bool
}

func dnsFailedRcode(rcode dnsmessage.RCode) dnsFailedResponse {
	return dnsFailedResponse{answer: testingDohPolicyAnswer{rcode: rcode, ede: -1}}
}

// A mux over dohUrls, of which the first two win every draw: they gave all the
// answers before, as the favourites of a page have. The others are drawn in
// their order.
func newDnsFailedServersMux(t *testing.T, dohUrls []string) *dnsFailoverMux {
	t.Helper()
	servers := newDnsFailoverServers(t)
	dohUrlsIpv4, dohUrlsIpv6 := []string{}, []string{}
	for _, dohUrl := range dohUrls {
		if dnsFailoverHostIs6(dnsFailoverHost(t, dohUrl)) {
			dohUrlsIpv6 = append(dohUrlsIpv6, dohUrl)
		} else {
			dohUrlsIpv4 = append(dohUrlsIpv4, dohUrl)
		}
	}
	harness := newDnsFailoverMux(t, servers, dohUrlsIpv4, dohUrlsIpv6, nil)
	servers.answer("warm-000.example", dnsFailoverAnswer{addrs: []netip.Addr{netip.MustParseAddr("203.0.113.10")}, ttl: 300})
	servers.answer("warm-001.example", dnsFailoverAnswer{addrs: []netip.Addr{netip.MustParseAddr("203.0.113.11")}, ttl: 300})
	for i, id := range []uint16{0x2001, 0x2002} {
		order := slices.Clone(dohUrls)
		order[0], order[i] = order[i], order[0]
		harness.order(order...)
		harness.send([]string{"warm-000.example", "warm-001.example"}[i], dnsmessage.TypeA, id)
		synctest.Wait()
		if _, ok := harness.reply(id); !ok {
			t.Fatal("a healthy server did not answer")
		}
	}
	harness.order(dohUrls...)
	return harness
}

// The default servers of one ip family.
func dnsFailedServersDefaults() []string {
	return DefaultDnsResolverSettings().RemoteDohUrlsIpv4
}

// The servers at dohUrls respond to every question for name with response.
func (self *dnsFailoverMux) fail(name string, response dnsFailedResponse, dohUrls ...string) {
	hosts := []string{}
	for _, dohUrl := range dohUrls {
		hosts = append(hosts, dnsFailoverHost(self.t, dohUrl))
	}
	httpClient := self.cache.remoteClient.httpClient
	transport := httpClient.Transport
	httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		// the servers record every request
		answered, err := transport.RoundTrip(request)
		query := testingDohRequestQuery(self.t, request)
		var message dnsmessage.Message
		if err := message.Unpack(query); err != nil {
			return nil, err
		}
		if err != nil || message.Questions[0].Name.String() != name+"." || !slices.Contains(hosts, request.URL.Hostname()) {
			return answered, err
		}
		if response.silent {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}
		recorder := httptest.NewRecorder()
		recorder.Header().Set("Content-Type", "application/dns-message")
		switch {
		case response.httpStatus != 0:
			recorder.WriteHeader(response.httpStatus)
		case response.garbage:
			recorder.Write([]byte("no dns message"))
		default:
			recorder.Write(testingDohPolicyWire(self.t, query, response.answer))
		}
		failed := recorder.Result()
		failed.Request = request
		return failed, nil
	})
}

// Asks for dnsFailedName, whose first two servers respond with response, and
// again every 5s for 40s while it has no answer, as an app does. The answer has
// to come at the first retry, 1s after the question
// (DnsUpgradeSettings.RetryBackoffs), and the question asked again after that
// costs no request.
func testDnsNameOfTwoFailingServers(t *testing.T, name string, response dnsFailedResponse) {
	t.Helper()
	dnsFailoverSynctest(t, func(t *testing.T) {
		dohUrls := dnsFailedServersDefaults()
		harness := newDnsFailedServersMux(t, dohUrls)
		defer harness.close()
		answer := netip.MustParseAddr("203.0.113.20")
		harness.servers.answer(dnsFailedName, dnsFailoverAnswer{addrs: []netip.Addr{answer}, ttl: 300})
		harness.fail(dnsFailedName, response, dohUrls[:2]...)

		startTime := time.Now()
		var answerTime time.Duration
		answered := false
		for i := uint16(0); i < 8 && !answered; i += 1 {
			harness.send(dnsFailedName, dnsmessage.TypeA, 0x2010+i)
			time.Sleep(5 * time.Second)
			synctest.Wait()
			answerTime, answered = harness.answeredAfter(0x2010+i, startTime)
		}
		asked := harness.servers.requestsFor(dnsFailedName)
		if !answered {
			t.Fatalf("%s: no answer though the name was asked for 8 times in 40s; asked %s", name, dnsFailoverAsked(asked, startTime))
		}
		if answerTime != time.Second {
			t.Errorf("%s: answered after %v, want 1s; asked %s", name, answerTime, dnsFailoverAsked(asked, startTime))
		}
		reply, _ := harness.reply(0x2010)
		if parsed := dnsFailoverParse(t, reply.payload); !slices.Equal(parsed.addrs, []netip.Addr{answer}) {
			t.Errorf("%s: answered %v, want %v", name, parsed.addrs, answer)
		}

		againTime := time.Now()
		harness.send(dnsFailedName, dnsmessage.TypeA, 0x2030)
		synctest.Wait()
		if elapsed, ok := harness.answeredAfter(0x2030, againTime); !ok || elapsed != 0 {
			t.Errorf("%s: asked again: answered %v after %v, want at once", name, ok, elapsed)
		}
		if again := harness.servers.requestsFor(dnsFailedName); len(again) != len(asked) {
			t.Errorf("%s: asked again: %d more requests, want none", name, len(again)-len(asked))
		}
	})
}

// Root cause: a server's error left its place in the draw alone, and the draw
// goes by the answers a server gave to other names, so all three tries of a
// question went to the same two servers. A name that those two could not
// answer was never answered, however often it was asked for, while three others
// had the answer. Pinned for each kind of error: the second try, 1s after the
// question, asks other servers and is answered.
func TestDnsNameThatTwoServersAnswerWithAnErrorIsAnsweredByAnother(t *testing.T) {
	for _, c := range []struct {
		name     string
		response dnsFailedResponse
	}{
		{name: "server failure", response: dnsFailedRcode(dnsmessage.RCodeServerFailure)},
		{name: "refused", response: dnsFailedRcode(dnsmessage.RCodeRefused)},
		{name: "not implemented", response: dnsFailedRcode(dnsmessage.RCodeNotImplemented)},
		{name: "format error", response: dnsFailedRcode(dnsmessage.RCodeFormatError)},
		{name: "no dns message", response: dnsFailedResponse{garbage: true}},
		{name: "http status 502", response: dnsFailedResponse{httpStatus: http.StatusBadGateway}},
	} {
		testDnsNameOfTwoFailingServers(t, c.name, c.response)
	}
}

// The root cause of the test above, for an answer that the guard of the
// built-in servers rejects (dohGuardedResult): a block, and an address that is
// none.
func TestDnsNameThatTwoServersFilterIsAnsweredByAnother(t *testing.T) {
	for _, c := range []struct {
		name     string
		response dnsFailedResponse
	}{
		{name: "blocked", response: dnsFailedResponse{answer: testingDohNxdomain(15)}},
		{name: "unspecified address", response: dnsFailedResponse{answer: testingDohNoError(-1, netip.IPv4Unspecified())}},
	} {
		testDnsNameOfTwoFailingServers(t, c.name, c.response)
	}
}

// The other addresses of the operators that failed a name mostly fail it too:
// with the two servers of two operators each ahead in the draw, the second try
// asks the third operator.
func TestDnsNameThatTwoOperatorsFailIsAnsweredByTheThirdAtTheFirstRetry(t *testing.T) {
	dohUrlsByOperator := map[string][]string{}
	operators := []string{}
	for _, dohUrl := range dnsFailedServersDefaults() {
		operator, _ := DohTlsServerName(dnsFailoverHost(t, dohUrl))
		if dohUrlsByOperator[operator] == nil {
			operators = append(operators, operator)
		}
		dohUrlsByOperator[operator] = append(dohUrlsByOperator[operator], dohUrl)
	}
	// those with two addresses first
	slices.SortStableFunc(operators, func(a string, b string) int {
		return len(dohUrlsByOperator[b]) - len(dohUrlsByOperator[a])
	})
	if len(operators) != 3 || len(dohUrlsByOperator[operators[1]]) != 2 {
		t.Fatalf("the default servers no longer fit this test: %v", dohUrlsByOperator)
	}
	failing := []string{}
	for i := range 2 {
		for _, operator := range operators[:2] {
			failing = append(failing, dohUrlsByOperator[operator][i])
		}
	}
	dnsFailoverSynctest(t, func(t *testing.T) {
		harness := newDnsFailedServersMux(t, slices.Concat(failing, dohUrlsByOperator[operators[2]]))
		defer harness.close()
		harness.servers.answer(dnsFailedName, dnsFailoverAnswer{addrs: []netip.Addr{netip.MustParseAddr("203.0.113.20")}, ttl: 300})
		harness.fail(dnsFailedName, dnsFailedRcode(dnsmessage.RCodeServerFailure), failing...)
		startTime := time.Now()
		harness.send(dnsFailedName, dnsmessage.TypeA, 0x2010)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if elapsed, ok := harness.answeredAfter(0x2010, startTime); !ok || elapsed != time.Second {
			t.Errorf("answered %v after %v, want after 1s; asked %s", ok, elapsed, dnsFailoverAsked(harness.servers.requestsFor(dnsFailedName), startTime))
		}
	})
}

// Guard: a name whose first two servers send nothing at all is answered by
// others once the try ends at its 4s (DnsUpgradeSettings.WarmAttemptTimeout).
func TestDnsNameThatTwoServersLeaveUnansweredIsAnsweredByAnother(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		dohUrls := dnsFailedServersDefaults()
		harness := newDnsFailedServersMux(t, dohUrls)
		defer harness.close()
		harness.servers.answer(dnsFailedName, dnsFailoverAnswer{addrs: []netip.Addr{netip.MustParseAddr("203.0.113.20")}, ttl: 300})
		harness.fail(dnsFailedName, dnsFailedResponse{silent: true}, dohUrls[:2]...)
		startTime := time.Now()
		harness.send(dnsFailedName, dnsmessage.TypeA, 0x2010)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if elapsed, ok := harness.answeredAfter(0x2010, startTime); !ok || elapsed != 4*time.Second {
			t.Errorf("answered %v after %v, want after 4s; asked %s", ok, elapsed, dnsFailoverAsked(harness.servers.requestsFor(dnsFailedName), startTime))
		}
	})
}

// Root cause: a server's error said nothing of the tunnel it came over, so on a
// tunnel that had not answered, or not for a while, a name whose one server failed
// and whose other stayed silent waited for the silent one until its time was up,
// though others had the answer. Pinned for an address and an HTTPS question and for
// each kind of error: others are asked once the try ends at 4s from the error, as
// when the tunnel has just answered.
func TestDnsNameOnAColdTunnelGoesOnBesideASilentServer(t *testing.T) {
	ask := func(t *testing.T, name string, qType dnsmessage.Type, response dnsFailedResponse) {
		dohUrls := dnsFailedServersDefaults()
		harness := newDnsFailedServersMux(t, dohUrls)
		defer harness.close()
		addr := netip.MustParseAddr("203.0.113.20")
		harness.servers.answer(dnsFailedName, dnsFailoverAnswer{addrs: []netip.Addr{addr}, httpsHint: addr, ttl: 300})
		harness.fail(dnsFailedName, response, dohUrls[0])
		harness.fail(dnsFailedName, dnsFailedResponse{silent: true}, dohUrls[1])
		// the warm lease passes
		time.Sleep(31 * time.Second)
		if !harness.mux.tunnelDohCold() {
			t.Fatalf("%s: the tunnel is not cold", name)
		}
		startTime := time.Now()
		harness.send(dnsFailedName, qType, 0x2010)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if elapsed, ok := harness.answeredAfter(0x2010, startTime); !ok || elapsed != 4*time.Second {
			t.Errorf("%s, %v: answered %v after %v, want after 4s; asked %s", name, qType, ok, elapsed, dnsFailoverAsked(harness.servers.requestsFor(dnsFailedName), startTime))
		}
	}
	dnsFailoverSynctest(t, func(t *testing.T) {
		for _, qType := range []dnsmessage.Type{dnsmessage.TypeA, dnsTypeHttps} {
			ask(t, "a server failure", qType, dnsFailedRcode(dnsmessage.RCodeServerFailure))
			ask(t, "refused", qType, dnsFailedRcode(dnsmessage.RCodeRefused))
			ask(t, "an http error", qType, dnsFailedResponse{httpStatus: http.StatusInternalServerError})
		}
	})
}

// An error shortens the try of its own question alone: servers that are only slow
// keep their time for the others. A name whose two servers are silent goes on 4s
// after the tunnel's first answer, not 4s after another name's error.
func TestDnsServerErrorLeavesTheTimeOfOtherNames(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		const otherName = "page-001.example"
		dohUrls := dnsFailedServersDefaults()
		harness := newDnsFailedServersMux(t, dohUrls)
		defer harness.close()
		for _, name := range []string{dnsFailedName, otherName} {
			harness.servers.answer(name, dnsFailoverAnswer{addrs: []netip.Addr{netip.MustParseAddr("203.0.113.20")}, ttl: 300})
		}
		harness.fail(dnsFailedName, dnsFailedRcode(dnsmessage.RCodeServerFailure), dohUrls[0])
		harness.fail(dnsFailedName, dnsFailedResponse{silent: true}, dohUrls[1])
		harness.fail(otherName, dnsFailedResponse{silent: true}, dohUrls[:2]...)
		// the warm lease passes
		time.Sleep(31 * time.Second)
		startTime := time.Now()
		harness.send(otherName, dnsmessage.TypeA, 0x2011)
		harness.send(dnsFailedName, dnsmessage.TypeA, 0x2010)
		time.Sleep(12 * time.Second)
		synctest.Wait()
		for _, c := range []struct {
			name string
			id   uint16
			want time.Duration
		}{
			{name: dnsFailedName, id: 0x2010, want: 4 * time.Second},
			{name: otherName, id: 0x2011, want: 8 * time.Second},
		} {
			if elapsed, ok := harness.answeredAfter(c.id, startTime); !ok || elapsed != c.want {
				t.Errorf("%s: answered %v after %v, want after %v; asked %s", c.name, ok, elapsed, c.want, dnsFailoverAsked(harness.servers.requestsFor(c.name), startTime))
			}
		}
	})
}

// An HTTPS question is asked again when a server stays silent. The server that
// failed it at the first try is not asked again while others are left, though
// it is the only one of its ip family.
func TestDnsHttpsQuestionAskedAgainLeavesOutTheServerThatFailedIt(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		dohUrls := dnsFailedServersOwnList()
		harness := newDnsFailedServersMux(t, dohUrls)
		defer harness.close()
		harness.servers.answer(dnsFailedName, dnsFailoverAnswer{httpsHint: netip.MustParseAddr("203.0.113.20"), ttl: 300})
		harness.fail(dnsFailedName, dnsFailedRcode(dnsmessage.RCodeServerFailure), dohUrls[1])
		harness.fail(dnsFailedName, dnsFailedResponse{silent: true}, dohUrls[0])
		startTime := time.Now()
		harness.send(dnsFailedName, dnsTypeHttps, 0x2010)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		asked := harness.servers.requestsFor(dnsFailedName)
		if elapsed, ok := harness.answeredAfter(0x2010, startTime); !ok || elapsed != 4*time.Second {
			t.Errorf("answered %v after %v, want after 4s; asked %s", ok, elapsed, dnsFailoverAsked(asked, startTime))
		}
		failedCount := 0
		for _, request := range asked {
			if request.host == dnsFailoverHost(t, dohUrls[1]) {
				failedCount += 1
			}
		}
		if failedCount != 1 {
			t.Errorf("the server that failed the question was asked %d times, want once; asked %s", failedCount, dnsFailoverAsked(asked, startTime))
		}
	})
}

// Guard: a name that every server fails costs two requests a try and three
// tries, the last 3s after the question, which then ends.
func TestDnsNameThatEveryServerFailsEndsAfterThreeTriesOfTwoServers(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		dohUrls := dnsFailedServersDefaults()
		harness := newDnsFailedServersMux(t, dohUrls)
		defer harness.close()
		harness.fail(dnsFailedName, dnsFailedRcode(dnsmessage.RCodeServerFailure), dohUrls...)
		startTime := time.Now()
		harness.send(dnsFailedName, dnsmessage.TypeA, 0x2010)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		inflightCount := func() int {
			harness.mux.inflightLock.Lock()
			defer harness.mux.inflightLock.Unlock()
			return len(harness.mux.inflight)
		}()
		if inflightCount != 0 {
			t.Errorf("%d questions are open 3s after the question, want none", inflightCount)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		askTimes := []time.Duration{}
		for _, request := range harness.servers.requestsFor(dnsFailedName) {
			askTimes = append(askTimes, request.startTime.Sub(startTime))
		}
		if want := []time.Duration{0, 0, time.Second, time.Second, 3 * time.Second, 3 * time.Second}; !slices.Equal(askTimes, want) {
			t.Errorf("requests at %v, want %v", askTimes, want)
		}
		if _, ok := harness.reply(0x2010); ok {
			t.Error("a question that every server failed was answered")
		}
	})
}

// Guard: that a name does not exist is an answer, not a failure, and asks no
// further server.
func TestDnsNameThatDoesNotExistAsksNoFurtherServer(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		dohUrls := dnsFailedServersDefaults()
		harness := newDnsFailedServersMux(t, dohUrls)
		defer harness.close()
		harness.fail(dnsFailedName, dnsFailedRcode(dnsmessage.RCodeNameError), dohUrls...)
		startTime := time.Now()
		harness.send(dnsFailedName, dnsmessage.TypeA, 0x2010)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if reply, ok := harness.reply(0x2010); !ok || !reply.time.Equal(startTime) {
			t.Errorf("answered %v after %v, want at once", ok, reply.time.Sub(startTime))
		}
		hosts := []string{}
		for _, request := range harness.servers.requestsFor(dnsFailedName) {
			hosts = append(hosts, request.host)
		}
		slices.Sort(hosts)
		want := []string{dnsFailoverHost(t, dohUrls[0]), dnsFailoverHost(t, dohUrls[1])}
		slices.Sort(want)
		if !slices.Equal(hosts, want) {
			t.Errorf("asked %v, want the first two servers once each: %v", hosts, want)
		}
	})
}

// An own list of servers with one of the other ip family, in the order of the
// draw.
func dnsFailedServersOwnList() []string {
	return []string{
		"https://192.0.2.21/dns-query",
		"https://[2001:db8::21]/dns-query",
		"https://192.0.2.22/dns-query",
		"https://192.0.2.23/dns-query",
		"https://192.0.2.24/dns-query",
	}
}

// A name that only the last server of an own list can answer is answered by the
// question's last try, 3s after the question: until then no server is asked
// twice, the only one of its ip family included.
func TestDnsNameThatOneServerOfAnOwnListAnswersIsAnswered(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		dohUrls := dnsFailedServersOwnList()
		harness := newDnsFailedServersMux(t, dohUrls)
		defer harness.close()
		harness.servers.answer(dnsFailedName, dnsFailoverAnswer{addrs: []netip.Addr{netip.MustParseAddr("203.0.113.20")}, ttl: 300})
		harness.fail(dnsFailedName, dnsFailedRcode(dnsmessage.RCodeServerFailure), dohUrls[:4]...)
		startTime := time.Now()
		harness.send(dnsFailedName, dnsmessage.TypeA, 0x2010)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if elapsed, ok := harness.answeredAfter(0x2010, startTime); !ok || elapsed != 3*time.Second {
			t.Errorf("answered %v after %v, want after 3s; asked %s", ok, elapsed, dnsFailoverAsked(harness.servers.requestsFor(dnsFailedName), startTime))
		}
	})
}

// The servers each try asks when all of an own list fail a name: those not
// asked yet, and once a single one is left, beside it the server of the other
// ip family, though it failed the name before.
func TestDnsNameThatAnOwnListFailsAsksEachServerAndThenBothFamilies(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		dohUrls := dnsFailedServersOwnList()
		harness := newDnsFailedServersMux(t, dohUrls)
		defer harness.close()
		harness.fail(dnsFailedName, dnsFailedRcode(dnsmessage.RCodeServerFailure), dohUrls...)
		startTime := time.Now()
		harness.send(dnsFailedName, dnsmessage.TypeA, 0x2010)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		asked := map[time.Duration][]string{}
		for _, request := range harness.servers.requestsFor(dnsFailedName) {
			askTime := request.startTime.Sub(startTime)
			asked[askTime] = append(asked[askTime], request.host)
			slices.Sort(asked[askTime])
		}
		want := map[time.Duration][]string{
			0:               {"192.0.2.21", "2001:db8::21"},
			time.Second:     {"192.0.2.22", "192.0.2.23"},
			3 * time.Second: {"192.0.2.24", "2001:db8::21"},
		}
		if !maps.EqualFunc(asked, want, slices.Equal) {
			t.Errorf("asked %v, want %v", asked, want)
		}
	})
}
