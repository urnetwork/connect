package connect

import (
	"fmt"
	"net/http"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A page's questions: A, AAAA and HTTPS for each of its names, asked at once as a
// browser does, and never again.
type dnsPageQuestion struct {
	name  string
	qType dnsmessage.Type
	id    uint16
}

func dnsPageQuestions(servers *dnsFailoverServers, nameCount int) []dnsPageQuestion {
	questions := []dnsPageQuestion{}
	for nameIndex := range nameCount {
		name := fmt.Sprintf("page-%03d.example", nameIndex)
		servers.answer(name, dnsFailoverAnswer{
			addrs: []netip.Addr{
				netip.AddrFrom4([4]byte{203, 0, 113, byte(nameIndex)}),
				netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 15: byte(nameIndex)}),
			},
			httpsHint: netip.AddrFrom4([4]byte{203, 0, 113, byte(nameIndex)}),
			ttl:       300,
		})
		for _, qType := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsTypeHttps} {
			questions = append(questions, dnsPageQuestion{name: name, qType: qType, id: uint16(1 + len(questions))})
		}
	}
	return questions
}

func dnsQuestionCounts(mux *UpgradeMux) (inflightCount int, waitingCount int, chargeByteCount ByteCount) {
	mux.inflightLock.Lock()
	defer mux.inflightLock.Unlock()
	return len(mux.inflight), len(mux.waitingQuestions), mux.inflightChargeByteCount
}

// Root cause: a question past MaxInflightQueries was dropped unanswered, and its name
// waited for the client's retry, a second and more, on a tunnel that answered every
// request in 200 ms. The low tier has 32 pipelines and a page of 40 names asks 120
// questions at once, so a phone's page waited for its names through several retries.
// Pinned, on the packet tunnel's budget and on connect's defaults: every question is
// answered from its first query, within the time the request slots need for them, and
// no more pipelines than MaxInflightQueries ever run.
func TestDnsPageQuestionsPastThePipelinesAreAnsweredWithoutARetry(t *testing.T) {
	const nameCount = 40
	const roundTripTime = 200 * time.Millisecond
	page := func(t *testing.T) {
		dnsFailoverSynctest(t, func(t *testing.T) {
			servers := newDnsFailoverServers(t)
			servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
			servers.ride(dnsFailoverServerB, dnsFailoverHealthyExit)
			harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, nil)
			defer harness.close()
			harness.warm(9000)
			harness.cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
				select {
				case <-time.After(roundTripTime):
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
				return servers.roundTrip(request)
			})
			mux := harness.mux
			dns := mux.settings.Load().Dns
			questions := dnsPageQuestions(servers, nameCount)
			if len(questions) <= dns.MaxInflightQueries {
				t.Fatalf("%d questions fit in %d pipelines", len(questions), dns.MaxInflightQueries)
			}

			startTime := time.Now()
			for _, question := range questions {
				harness.send(question.name, question.qType, question.id)
			}
			// one request a slot and round trip, the hedges' slots left out
			slotCount := cap(harness.cache.remoteClient.primarySem)
			bound := roundTripTime * time.Duration((len(questions)+slotCount-1)/slotCount)
			for time.Since(startTime) < bound {
				time.Sleep(roundTripTime / 2)
				synctest.Wait()
				if inflightCount, _, _ := dnsQuestionCounts(mux); dns.MaxInflightQueries < inflightCount {
					t.Fatalf("%d pipelines, want at most %d", inflightCount, dns.MaxInflightQueries)
				}
			}
			unansweredCount := 0
			for _, question := range questions {
				reply, ok := harness.reply(question.id)
				if !ok {
					unansweredCount += 1
					continue
				}
				if parsed := dnsFailoverParse(t, reply.payload); parsed.rcode != dnsmessage.RCodeSuccess || parsed.count != 1 {
					t.Errorf("%s %v answered %v with %d records", question.name, question.qType, parsed.rcode, parsed.count)
				}
			}
			if 0 < unansweredCount {
				t.Errorf("%d of a page's %d questions had no answer after %v without a retry (%d pipelines)",
					unansweredCount, len(questions), bound, dns.MaxInflightQueries)
			}
			if inflightCount, waitingCount, chargeByteCount := dnsQuestionCounts(mux); inflightCount != 0 || waitingCount != 0 || chargeByteCount != 0 {
				t.Errorf("%d pipelines, %d waiting questions and %d bytes counted after the page", inflightCount, waitingCount, chargeByteCount)
			}
		})
	}
	t.Run("packet_tunnel", func(t *testing.T) {
		withMemoryBoundIosProcessMemoryBudget(t, func() { page(t) })
	})
	t.Run("default", page)
}

// Root cause: the tunnel's resolver had 12 request slots, two of them the hedges', and
// the low tier held 160 questions, so a page that asks for 64 of its 250 names at a time
// had 32 questions dropped, each to its client's retry, and the rest answered at ten a
// round trip. Pinned, on the dns shares of the packet tunnel and of a phone with twice
// its memory: a page of 250 names is answered from its first queries, and within the
// round trips that 22 questions each need.
func TestDnsPageOfManyNamesIsAnsweredWithoutARetry(t *testing.T) {
	const nameCount = 250
	const openNameCount = 64
	const slotCount = 22
	const roundTripTime = 100 * time.Millisecond
	page := func(tier string, dnsShareByteCount ByteCount) {
		dnsFailoverSynctest(t, func(t *testing.T) {
			servers := newDnsFailoverServers(t)
			servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
			servers.ride(dnsFailoverServerB, dnsFailoverHealthyExit)
			harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, func(settings *UpgradeMuxSettings) {
				settings.Dns.MemoryTarget = NewMemoryTarget(dnsShareByteCount)
			})
			defer harness.close()
			harness.warm(9000)
			harness.cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
				select {
				case <-time.After(roundTripTime):
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
				return servers.roundTrip(request)
			})
			questions := dnsPageQuestions(servers, nameCount)
			questionsPerName := len(questions) / nameCount

			// a name asks its questions once, and the next name takes its place
			// when all of them are answered
			startTime := time.Now()
			bound := roundTripTime * time.Duration((len(questions)+slotCount-1)/slotCount+questionsPerName)
			openNames := map[int]bool{}
			nextNameIndex := 0
			answeredNameCount := 0
			for answeredNameCount < nameCount && time.Since(startTime) < bound {
				for len(openNames) < openNameCount && nextNameIndex < nameCount {
					for _, question := range questions[questionsPerName*nextNameIndex : questionsPerName*(nextNameIndex+1)] {
						harness.send(question.name, question.qType, question.id)
					}
					openNames[nextNameIndex] = true
					nextNameIndex += 1
				}
				time.Sleep(roundTripTime / 10)
				synctest.Wait()
				for nameIndex := range openNames {
					answered := true
					for _, question := range questions[questionsPerName*nameIndex : questionsPerName*(nameIndex+1)] {
						if _, ok := harness.reply(question.id); !ok {
							answered = false
						}
					}
					if answered {
						delete(openNames, nameIndex)
						answeredNameCount += 1
					}
				}
			}
			if answeredNameCount < nameCount {
				t.Errorf("%s: %d of a page's %d names were answered in %v without a retry", tier, answeredNameCount, nameCount, bound)
			}
			if inflightCount, waitingCount, chargeByteCount := dnsQuestionCounts(harness.mux); inflightCount != 0 || waitingCount != 0 || chargeByteCount != 0 {
				t.Errorf("%s: %d pipelines, %d waiting questions and %d bytes counted after the page", tier, inflightCount, waitingCount, chargeByteCount)
			}
		})
	}
	withMemoryBoundIosProcessMemoryBudget(t, func() { page("the packet tunnel", 1536*1024) })
	page("a phone of 64 MiB", 3*1024*1024)
}

// Runs f with a mux on the settings of a phone with 32 MiB: connect's defaults under the
// packet tunnel's budget, and the dns share its device passes on (sdk
// TestMemoryBoundIosDeviceDnsSettingsAreTheDnsPathTestsSettings holds the device to
// both). Nothing here sets a limit of its own. Its servers answer each request after
// roundTripTime.
func withDnsPhoneMux(t *testing.T, roundTripTime time.Duration, f func(servers *dnsFailoverServers, harness *dnsFailoverMux)) {
	t.Helper()
	withMemoryBoundIosProcessMemoryBudget(t, func() {
		dnsFailoverSynctest(t, func(t *testing.T) {
			servers := newDnsFailoverServers(t)
			servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
			servers.ride(dnsFailoverServerB, dnsFailoverHealthyExit)
			harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, func(settings *UpgradeMuxSettings) {
				settings.Dns.MemoryTarget = NewMemoryTarget(memoryBoundIosDnsPathShareByteCount)
			})
			defer harness.close()
			harness.warm(9000)
			harness.cache.remoteClient.httpClient.Transport = dohRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
				select {
				case <-time.After(roundTripTime):
				case <-request.Context().Done():
					return nil, request.Context().Err()
				}
				return servers.roundTrip(request)
			})
			f(servers, harness)
		})
	})
}

// Root cause: while a page's questions were out, a further question was dropped
// unanswered, and the page a user opened next started only once its name was asked
// again, a second and more later. Pinned, on the phone's own settings: a page asks for
// its names, and the next page's own name is asked at a few moments after it, before
// the first answer and after it. That name, and every question of the page before it,
// is answered from its first query, sooner than a client asks again.
func TestDnsNextPagesNameIsAnsweredWithoutARetryWhileAPagesNamesAreAsked(t *testing.T) {
	const roundTripTime = 150 * time.Millisecond
	const askAgainTime = time.Second
	const nextId = uint16(8000)
	for _, nameCount := range []int{16, 20, 32} {
		for _, nextDelay := range []time.Duration{10 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond} {
			withDnsPhoneMux(t, roundTripTime, func(servers *dnsFailoverServers, harness *dnsFailoverMux) {
				servers.answer("next-page.example", dnsFailoverAnswer{
					addrs: []netip.Addr{netip.MustParseAddr("203.0.113.200")},
					ttl:   300,
				})
				questions := dnsPageQuestions(servers, nameCount)
				pageTime := time.Now()
				for _, question := range questions {
					harness.send(question.name, question.qType, question.id)
				}
				time.Sleep(nextDelay)
				nextTime := time.Now()
				harness.send("next-page.example", dnsmessage.TypeA, nextId)
				time.Sleep(askAgainTime)
				synctest.Wait()

				if elapsed, ok := harness.answeredAfter(nextId, nextTime); !ok || askAgainTime <= elapsed {
					t.Errorf("%v after a page's %d questions the next page's name was not answered within %v (answered %t, after %v)",
						nextDelay, len(questions), askAgainTime, ok, elapsed)
				}
				lateCount := 0
				for _, question := range questions {
					if elapsed, ok := harness.answeredAfter(question.id, pageTime); !ok || askAgainTime <= elapsed {
						lateCount += 1
					}
				}
				if 0 < lateCount {
					t.Errorf("%d of a page's %d questions were not answered within %v, the next page's name asked %v after them",
						lateCount, len(questions), askAgainTime, nextDelay)
				}
			})
		}
	}
}

// An ordinary page's names are all there before a client would ask again: a page of 20
// names asks three questions for each at once, on the phone's own settings, and no name
// waits a second or more for the last of its answers.
func TestDnsNamesOfAnOrdinaryPageAreAnsweredWithinASecond(t *testing.T) {
	const nameCount = 20
	const askAgainTime = time.Second
	withDnsPhoneMux(t, 150*time.Millisecond, func(servers *dnsFailoverServers, harness *dnsFailoverMux) {
		questions := dnsPageQuestions(servers, nameCount)
		startTime := time.Now()
		for _, question := range questions {
			harness.send(question.name, question.qType, question.id)
		}
		time.Sleep(askAgainTime)
		synctest.Wait()
		lateNames := map[string]bool{}
		for _, question := range questions {
			if elapsed, ok := harness.answeredAfter(question.id, startTime); !ok || askAgainTime <= elapsed {
				lateNames[question.name] = true
			}
		}
		if 0 < len(lateNames) {
			t.Errorf("%d of a page's %d names were not answered within %v", len(lateNames), nameCount, askAgainTime)
		}
	})
}

// The questions that wait are bounded and counted: each holds a responder's charge for
// every query that asked it and no pipeline, a retransmit attaches nothing, a question
// past MaxWaitingQueries is dropped, and once the path answers every question that
// waited is answered, the oldest first, and nothing stays counted.
func TestDnsWaitingQuestionsAreBoundedAndCounted(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		const maxInflight = 2
		const maxWaiting = 4
		target := NewMemoryTarget(1024 * 1024)
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
		servers.ride(dnsFailoverServerB, dnsFailoverHealthyExit)
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, func(settings *UpgradeMuxSettings) {
			settings.Dns.MemoryTarget = target
			settings.Dns.MaxInflightQueries = maxInflight
			settings.Dns.MaxWaitingQueries = maxWaiting
		})
		defer harness.close()
		mux := harness.mux
		servers.stall(dnsFailoverHealthyExit)
		questions := dnsPageQuestions(servers, 3)
		if len(questions) != maxInflight+maxWaiting+3 {
			t.Fatalf("%d questions", len(questions))
		}
		for range 2 {
			// the second round is every client's retransmit
			for _, question := range questions {
				harness.send(question.name, question.qType, question.id)
			}
		}
		// a second client asks the newest question that waits
		joined := questions[maxInflight+maxWaiting-1]
		joinedId := uint16(500)
		harness.send(joined.name, joined.qType, joinedId)
		synctest.Wait()
		inflightCount, waitingCount, chargeByteCount := dnsQuestionCounts(mux)
		if inflightCount != maxInflight || waitingCount != maxWaiting {
			t.Fatalf("%d pipelines and %d waiting questions, want %d and %d", inflightCount, waitingCount, maxInflight, maxWaiting)
		}
		if want := maxInflight*dnsFlightReserveByteCount + (maxWaiting+1)*dnsResponderReserveByteCount; chargeByteCount != want {
			t.Errorf("%d bytes counted, want %d", chargeByteCount, want)
		}

		servers.restore(dnsFailoverHealthyExit)
		synctest.Wait()
		for i, question := range questions {
			if _, ok := harness.reply(question.id); ok != (i < maxInflight+maxWaiting) {
				t.Errorf("question %d of %d answered %t", i, maxInflight+maxWaiting, ok)
			}
		}
		if _, ok := harness.reply(joinedId); !ok {
			t.Error("a second query of a question that waited was not answered")
		}
		inflightCount, waitingCount, chargeByteCount = dnsQuestionCounts(mux)
		if inflightCount != 0 || waitingCount != 0 || chargeByteCount != 0 {
			t.Errorf("%d pipelines, %d waiting questions and %d bytes counted after every answer", inflightCount, waitingCount, chargeByteCount)
		}
	})
}

// A question that has waited ResolveTimeout ends unanswered, as its pipeline would
// have, and takes no pipeline from the ones asked since: on a path that stays dead,
// the questions a client asks now start as soon as the first pipelines end.
func TestDnsWaitingQuestionEndsWithItsClientsPatience(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		const maxInflight = 2
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
		servers.ride(dnsFailoverServerB, dnsFailoverHealthyExit)
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, func(settings *UpgradeMuxSettings) {
			settings.Dns.MaxInflightQueries = maxInflight
		})
		defer harness.close()
		mux := harness.mux
		resolveTimeout := mux.settings.Load().Dns.ResolveTimeout
		servers.stall(dnsFailoverHealthyExit)
		questions := dnsPageQuestions(servers, 4)
		old := questions[:9]
		recent := questions[9:]
		for _, question := range old {
			harness.send(question.name, question.qType, question.id)
		}
		time.Sleep(resolveTimeout / 2)
		for _, question := range recent {
			harness.send(question.name, question.qType, question.id)
		}
		time.Sleep(resolveTimeout/2 + time.Millisecond)
		synctest.Wait()
		inflightCount, waitingCount, _ := dnsQuestionCounts(mux)
		if inflightCount != maxInflight || waitingCount != len(recent)-maxInflight {
			t.Fatalf("%d pipelines and %d waiting questions, want %d and %d: only the recent ones", inflightCount, waitingCount, maxInflight, len(recent)-maxInflight)
		}
		servers.restore(dnsFailoverHealthyExit)
		synctest.Wait()
		for _, question := range recent {
			if _, ok := harness.reply(question.id); !ok {
				t.Errorf("recent question %d was not answered", question.id)
			}
		}
		for _, question := range old {
			if _, ok := harness.reply(question.id); ok {
				t.Errorf("question %d was answered after its clients' patience", question.id)
			}
		}
	})
}

// A mux that closes ends the questions that wait with it: none starts a pipeline, and
// nothing stays counted in the dns memory target.
func TestDnsWaitingQuestionsEndWithTheMux(t *testing.T) {
	dnsFailoverSynctest(t, func(t *testing.T) {
		target := NewMemoryTarget(1024 * 1024)
		servers := newDnsFailoverServers(t)
		servers.ride(dnsFailoverServerA, dnsFailoverHealthyExit)
		servers.ride(dnsFailoverServerB, dnsFailoverHealthyExit)
		harness := newDnsFailoverMux(t, servers, []string{dnsFailoverServerA, dnsFailoverServerB}, nil, func(settings *UpgradeMuxSettings) {
			settings.Dns.MemoryTarget = target
			settings.Dns.MaxInflightQueries = 2
		})
		servers.stall(dnsFailoverHealthyExit)
		questions := dnsPageQuestions(servers, 4)
		for _, question := range questions {
			harness.send(question.name, question.qType, question.id)
		}
		synctest.Wait()
		requestCount := len(servers.recorded())
		harness.close()
		inflightCount, waitingCount, chargeByteCount := dnsQuestionCounts(harness.mux)
		if inflightCount != 0 || waitingCount != 0 || chargeByteCount != 0 {
			t.Errorf("%d pipelines, %d waiting questions and %d bytes counted after close", inflightCount, waitingCount, chargeByteCount)
		}
		if startedCount := len(servers.recorded()) - requestCount; startedCount != 0 {
			t.Errorf("%d requests started by a closed mux", startedCount)
		}
	})
}
