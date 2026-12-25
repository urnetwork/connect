// What the owners of a strategy's ledger may expect of each other across a
// handover (net_http_api_ledger_handover.go): one's requests go on, counted,
// under its own limit, and the next one's begin as if there were none, but for
// the places of the requests with large answers, which are the strategy's.
package connect

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"path"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The body of an answer, which reports what the ledgers hold at each read.
type apiHandoverTestBody struct {
	data        *bytes.Reader
	held        func() ByteCount
	minimumHeld ByteCount
	readCount   int
}

func (self *apiHandoverTestBody) Read(p []byte) (int, error) {
	if held := self.held(); self.readCount == 0 || held < self.minimumHeld {
		self.minimumHeld = held
	}
	self.readCount += 1
	return self.data.Read(p[:min(len(p), 16*1024)])
}

func (self *apiHandoverTestBody) Close() error {
	return nil
}

// An answer whose ledger's owner leaves between its headers and its read is
// held whole while it is read, by the process or by the next owner: a request
// that waits in line for its answer's room, and one an exit's setup covers,
// which does not.
//
// Root cause: the read bounded its reservation by the total of the share its
// answer came in, and a handover had made that 0. It reserved nothing, and
// with a Content-Length it allocated the whole answer, up to 2 MiB, and never
// reserved again.
func TestApiAnswerReadAfterItsOwnerLeftIsHeld(t *testing.T) {
	const kib = 1024
	payload := bytes.Repeat([]byte{0x2a}, 400*kib)
	for _, covered := range []bool{false, true} {
		for _, nextByteCount := range []ByteCount{0, 1024 * kib} {
			name := fmt.Sprintf("covered by a setup %t, next owner's ledger %d", covered, nextByteCount)
			strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {})
			unownedByteCount := UnownedApiMemoryByteCount()
			ctx := t.Context()
			end := func() {}
			setupByteCount := ByteCount(0)
			if covered {
				setupByteCount = 64 * kib
				var err error
				ctx, _, end, err = strategy.beginApiOperation(ctx, setupByteCount, apiOperationAdmitted)
				if err != nil {
					t.Fatal(err)
				}
			}
			second := NewTransferMemoryBudget(nextByteCount)
			held := func() ByteCount {
				return first.HeldByteCount() + second.HeldByteCount() + UnownedApiMemoryByteCount() - unownedByteCount
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example/synthetic", nil)
			if err != nil {
				t.Fatal(err)
			}
			body := &apiHandoverTestBody{data: bytes.NewReader(payload), held: held}
			// the headers came
			ledger := strategy.responseBodyLedger()
			strategy.ReleaseResponseBodyBudget(first)
			if 0 < nextByteCount {
				strategy.SetResponseBodyBudget(second)
			}
			read, err := readHttpResponseBodyReserved(&http.Response{
				ContentLength: int64(len(payload)),
				Body:          body,
				Request:       request,
			}, 0, ledger)
			if err != nil || !bytes.Equal(read, payload) {
				t.Errorf("%s: read %d bytes: %v", name, len(read), err)
			}
			if want := setupByteCount + ByteCount(len(payload)); body.minimumHeld < want {
				t.Errorf("ANSWER_NOT_HELD: %s: while the answer was read the ledgers held %d, want %d", name, body.minimumHeld, want)
			}
			end()
			if got := held(); got != 0 {
				t.Errorf("%s: after the read the ledgers hold %d", name, got)
			}
		}
	}
}

// What an earlier owner's requests on a dark route, a limit's worth of them, cost
// the next owner's first request, whether that owner left first or the next one
// took over from it. All of them are counted in the next one's ledger.
//
// One with a small answer always goes at once. One with a large answer takes a
// place (net_http_answer_places.go), and those are the strategy's, since the next
// owner's answers can come on the connections the earlier one's are stopped on:
// it goes at once while the dark requests leave one free, with 7 of the 8 taken,
// and when they hold every one, as soon as one of them ends. That is at the
// latest at its timeout, 15 s after it was asked for.
//
// Root cause: a request took its slot along to the next owner's limit, which
// it filled, so the next owner's requests waited for the dark ones' timeouts.
func TestApiRequestsOfAnOwnerThatLeftDoNotHoldBackTheNext(t *testing.T) {
	for _, test := range []struct {
		nextFirst bool
		// the places the requests on the dark route leave free
		freePlaceCount int
		// what the next owner's first request asks for
		path string
		// it goes when the dark requests end at their timeout, not at once
		waits bool
	}{
		{nextFirst: false, freePlaceCount: 1, path: "/synthetic"},
		{nextFirst: true, freePlaceCount: 1, path: "/synthetic"},
		{nextFirst: false, freePlaceCount: 0, path: "/key/synthetic"},
		{nextFirst: true, freePlaceCount: 0, path: "/key/synthetic"},
		{nextFirst: false, freePlaceCount: 0, path: "/synthetic", waits: true},
		{nextFirst: true, freePlaceCount: 0, path: "/synthetic", waits: true},
	} {
		synctest.Test(t, func(t *testing.T) {
			var darkCount atomic.Int64
			darkOpen := make(chan struct{})
			strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {
				if path.Base(request.URL.Path) == "dark" {
					darkCount.Add(1)
					select {
					case <-darkOpen:
					case <-request.Context().Done():
					}
				}
			})
			slotCount := strategy.settings.apiRequestMaxCount(first.TotalByteCount())
			placeCount := int(responseBodyWaitingReadCount(strategy.settings, strategy.responseBodyBudget.Load()))
			done := make(chan error, slotCount)
			for i := range slotCount {
				darkUrl := "https://api.example/key/dark"
				if i < placeCount-test.freePlaceCount {
					darkUrl = "https://api.example/dark"
				}
				go func() {
					_, err := HttpGetWithStrategyRaw(t.Context(), strategy, darkUrl, "")
					done <- err
				}()
			}
			synctest.Wait()
			if got := darkCount.Load(); got != int64(slotCount) {
				t.Fatalf("%d requests are on the dark route, want the limit's %d", got, slotCount)
			}
			// how long the dark requests are out before the next owner's asks
			const darkTime = 5 * time.Second
			time.Sleep(darkTime)
			if !test.nextFirst {
				strategy.ReleaseResponseBodyBudget(first)
			}
			second := NewTransferMemoryBudget(first.TotalByteCount())
			strategy.SetResponseBodyBudget(second)
			strategy.ReleaseResponseBodyBudget(first)
			if held, want := second.HeldByteCount(), ByteCount(slotCount)*strategy.settings.ApiRequestMemoryByteCount; first.HeldByteCount() != 0 || held != want {
				t.Errorf("the ledgers hold %d and %d of the requests on the dark route, want 0 and %d", first.HeldByteCount(), held, want)
			}

			maxWaitTime := time.Duration(0)
			if test.waits {
				maxWaitTime = strategy.settings.RequestTimeout - darkTime
			}
			startTime := time.Now()
			if _, err := HttpGetWithStrategyRaw(t.Context(), strategy, "https://api.example"+test.path, ""); err != nil {
				t.Errorf("the next owner's first request, %s, with %d places free: %v", test.path, test.freePlaceCount, err)
			}
			if waitTime := time.Since(startTime); maxWaitTime < waitTime {
				t.Errorf("NEXT_OWNER_HELD_BACK: the next owner's first request, %s, with %d places free, took %s beside an earlier owner's requests on a dark route, want at most %s", test.path, test.freePlaceCount, waitTime, maxWaitTime)
			}
			close(darkOpen)
			for range slotCount {
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
			synctest.Wait()
			if held := second.HeldByteCount(); held != 0 {
				t.Errorf("after the requests the ledger holds %d", held)
			}
		})
	}
}

// The requests that wait for a slot as their ledger's owner leaves go on
// waiting, a limit's worth at a time and in the order they came, while the
// strategy has no owner and once it has the next. So do those with large
// answers, which wait for a place (net_http_answer_places.go).
//
// Root cause: the waits began again in the strategy's next share, all at once
// between owners, where there is no limit, and in the order the runtime woke
// them.
func TestApiRequestsWaitingAsTheirOwnerLeavesKeepTheirLimitAndOrder(t *testing.T) {
	for _, test := range []struct {
		hasNext bool
		large   bool
		// what the requests ask for, with their number
		path string
	}{
		{hasNext: false, path: "/key/%03d"},
		{hasNext: true, path: "/key/%03d"},
		{hasNext: false, large: true, path: "/%03d"},
		{hasNext: true, large: true, path: "/%03d"},
	} {
		hasNext := test.hasNext
		synctest.Test(t, func(t *testing.T) {
			route := newApiMemoryTestRoute()
			var arrivedLock sync.Mutex
			arrived := map[string]bool{}
			strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {
				func() {
					arrivedLock.Lock()
					defer arrivedLock.Unlock()
					arrived[path.Base(request.URL.Path)] = true
				}()
				route.answer(request)
			})
			limitCount := strategy.settings.apiRequestMaxCount(first.TotalByteCount())
			if test.large {
				limitCount = int(responseBodyWaitingReadCount(strategy.settings, strategy.responseBodyBudget.Load()))
			}
			requestCount := 100
			if requestCount <= 2*limitCount {
				t.Fatalf("the test's %d requests do not outnumber two limits of %d", requestCount, limitCount)
			}
			done := make(chan error, requestCount)
			for i := range requestCount {
				go func() {
					_, err := HttpGetWithStrategyRaw(t.Context(), strategy, "https://api.example"+fmt.Sprintf(test.path, i), "")
					done <- err
				}()
				// one after another, so the order they wait in is theirs
				synctest.Wait()
			}
			strategy.ReleaseResponseBodyBudget(first)
			second := NewTransferMemoryBudget(first.TotalByteCount())
			if hasNext {
				strategy.SetResponseBodyBudget(second)
			}
			synctest.Wait()
			for begun := limitCount; ; begun = min(begun+limitCount, requestCount) {
				got := func() []string {
					arrivedLock.Lock()
					defer arrivedLock.Unlock()
					return slices.Sorted(maps.Keys(arrived))
				}()
				if len(got) != begun {
					t.Errorf("OWNER_LEFT_LIMIT: next owner %t, large answers %t: %d requests have gone, want %d of the limit's %d at a time", hasNext, test.large, len(got), begun, limitCount)
					break
				}
				if last := fmt.Sprintf("%03d", begun-1); got[len(got)-1] != last {
					t.Errorf("OWNER_LEFT_ORDER: next owner %t, large answers %t: of the first %d requests to go the last to come was %s, want %s", hasNext, test.large, begun, got[len(got)-1], last)
				}
				if begun == requestCount {
					break
				}
				route.answerWaiting()
				synctest.Wait()
			}
			route.open()
			for range requestCount {
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
			if held := first.HeldByteCount() + second.HeldByteCount(); held != 0 {
				t.Errorf("after the requests the ledgers hold %d", held)
			}
		})
	}
}

// An owner that replaces another whose ledger is as large takes over with the
// API's pooled connections kept: the receive windows they were made with are
// the ones its share gives. One of another size, whose windows differ, drops
// them. So does an owner that leaves with no next one, whose idle connections
// are memory, and the one that comes after it, though the windows are the same:
// what the strategy asked for in between can have blocked them
// (TestNextOwnerReadsItsAnswerBesideAnswersStuckBetweenOwners).
//
// Root cause: the windows were compared after the handover had made the
// replaced share's total 0, so every handover dropped the connections.
func TestApiConnectionsStayOnlyAsAnOwnerReplacesOneOfTheSameSize(t *testing.T) {
	const kib = 1024
	strategy := newBodyLedgerTestStrategy(t.Context(), func(request *http.Request) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil))}
	})
	dialer := slices.Collect(maps.Keys(strategy.dialers))[0]
	strategy.SetResponseBodyBudget(NewTransferMemoryBudget(1024 * kib))
	pooled := dialer.HttpClient()
	strategy.SetResponseBodyBudget(NewTransferMemoryBudget(1024 * kib))
	if dialer.HttpClient() != pooled {
		t.Error("API_CONNECTIONS_DROPPED: an owner that replaced one with a ledger of the same size dropped the pooled client")
	}
	strategy.ReleaseResponseBodyBudget(strategy.ResponseBodyBudget())
	if dialer.HttpClient() == pooled {
		t.Error("an owner that left with no next one left the pooled client")
	}
	pooled = dialer.HttpClient()
	strategy.SetResponseBodyBudget(NewTransferMemoryBudget(1024 * kib))
	if dialer.HttpClient() == pooled {
		t.Error("API_CONNECTIONS_INHERITED: an owner that came after none kept the client pooled in between")
	}
	pooled = dialer.HttpClient()
	strategy.SetResponseBodyBudget(NewTransferMemoryBudget(256 * kib))
	if dialer.HttpClient() == pooled {
		t.Error("an owner whose share gives other windows kept the pooled client")
	}
}

// A small answer of the next owner is read at once though answers asked for
// between the owners are stuck: 24 of 200 KiB wait for their first room, and
// what each was sent unread fills the receive window of the HTTP/2 connection
// they came on.
//
// Root cause: the next owner, with the same windows, kept the clients pooled
// between the owners, so its answers came on the connection whose window the
// stuck ones had filled, and none arrived until those ended.
func TestNextOwnerReadsItsAnswerBesideAnswersStuckBetweenOwners(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const kib = 1024
		const stuckCount = 24
		stuckAnswer := bytes.Repeat([]byte{0x53}, 200*kib)
		smallAnswer := bytes.Repeat([]byte{0x54}, 2*kib)
		certificate, rootCas := bodyLedgerTestCertificate(t)
		listener := newBodyLedgerTestPipeListener()
		httpServer := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				answer := smallAnswer
				if r.URL.Path == "/stuck" {
					answer = stuckAnswer
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(answer)))
				w.Write(answer)
			}),
			TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate}},
			ErrorLog:  log.New(io.Discard, "", 0),
		}
		served := make(chan struct{})
		go func() {
			defer close(served)
			httpServer.ServeTLS(listener, "", "")
		}()

		settings := DefaultClientStrategySettings()
		settings.Log = NewNoopLogger()
		settings.ConnectSettings.Log = settings.Log
		// the iOS windows (DefaultClientStrategySettings at its memory target)
		settings.Http2MaxReceiveBufferPerConnection = 448 * kib
		settings.Http2MaxReceiveBufferPerStream = 224 * kib
		strategy := &ClientStrategy{settings: settings}
		var dialCount atomic.Int64
		dialer := &clientDialer{
			description:   "answering",
			minimumWeight: 1,
			settings:      settings,
			dialTlsContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
				conn, err := listener.dial(ctx)
				if err != nil {
					return nil, err
				}
				owned, err := ownClientHttpPoolConn(ctx, conn)
				if err != nil {
					return nil, err
				}
				tlsConn := tls.Client(owned, &tls.Config{RootCAs: rootCas, ServerName: "api.example", NextProtos: []string{"h2"}})
				if err := tlsConn.HandshakeContext(ctx); err != nil {
					tlsConn.Close()
					return nil, err
				}
				dialCount.Add(1)
				return tlsConn, nil
			},
			responseBodyShare: &strategy.responseBodyBudget,
		}
		strategy.dialers = map[*clientDialer]bool{dialer: true}
		read := func(ctx context.Context, path string) ([]byte, error) {
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example"+path, nil)
			if err != nil {
				return nil, err
			}
			response, err := dialer.HttpClient().Do(request)
			if err != nil {
				return nil, err
			}
			defer response.Body.Close()
			return readHttpResponseBodyReserved(response, 0, strategy.responseBodyLedger())
		}

		first := NewTransferMemoryBudget(1024 * kib)
		strategy.SetResponseBodyBudget(first)
		strategy.ReleaseResponseBodyBudget(first)
		// one connection for all of them
		if _, err := read(t.Context(), "/small"); err != nil {
			t.Fatal(err)
		}
		// other reads leave the share room for a small answer and no more
		ledger := &strategy.responseBodyBudget
		otherByteCount := ledger.Load().share.TotalByteCount() - 64*kib
		if !ledger.tryReserve(otherByteCount) {
			t.Fatal("the other reads could not reserve")
		}
		stuckCtx, cancelStuck := context.WithCancel(t.Context())
		var stuck sync.WaitGroup
		for range stuckCount {
			stuck.Add(1)
			go func() {
				defer stuck.Done()
				if body, err := read(stuckCtx, "/stuck"); !errors.Is(err, context.Canceled) {
					t.Errorf("an answer without room read %d bytes: %v", len(body), err)
				}
			}()
		}
		synctest.Wait()
		if got := dialCount.Load(); got != 1 {
			t.Fatalf("the answers between the owners came over %d connections, want one", got)
		}

		second := NewTransferMemoryBudget(1024 * kib)
		strategy.SetResponseBodyBudget(second)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		body, err := read(ctx, "/small")
		cancel()
		if err != nil || !bytes.Equal(body, smallAnswer) {
			t.Errorf("NEXT_OWNER_STUCK: the next owner's answer read %d bytes of %d in a second: %v", len(body), len(smallAnswer), err)
		}

		cancelStuck()
		stuck.Wait()
		ledger.release(otherByteCount)
		if held := first.HeldByteCount() + second.HeldByteCount(); held != 0 {
			t.Errorf("after the answers the ledgers hold %d", held)
		}
		dialer.retire()
		httpServer.Close()
		<-served
	})
}

// Reads of the strategy's whose bodies stall, for the tests that open and close
// owners around them.
type stalledAnswersTest struct {
	strategy *ClientStrategy
	// closed, the stalled bodies end
	end   chan struct{}
	reads sync.WaitGroup
	// the bytes the stalled reads have in their buffers
	deliveredByteCount atomic.Int64
}

// A body that delivers byteCount and then waits for end.
type stalledAnswersTestBody struct {
	remainingByteCount int
	delivered          *atomic.Int64
	end                <-chan struct{}
}

func (self *stalledAnswersTestBody) Read(b []byte) (int, error) {
	if self.remainingByteCount == 0 {
		<-self.end
		return 0, io.EOF
	}
	n := min(len(b), self.remainingByteCount, 16*1024)
	self.remainingByteCount -= n
	self.delivered.Add(int64(n))
	return n, nil
}

// Begins a read of an answer of byteCount that stalls at its end until end, of a
// known length or not.
func (self *stalledAnswersTest) read(t *testing.T, byteCount int, known bool, delivered *atomic.Int64, end <-chan struct{}) {
	response := &http.Response{
		ContentLength: -1,
		Body:          io.NopCloser(&stalledAnswersTestBody{remainingByteCount: byteCount, delivered: delivered, end: end}),
	}
	if known {
		response.ContentLength = int64(byteCount)
	}
	ledger := self.strategy.responseBodyLedger()
	self.reads.Add(1)
	go func() {
		defer self.reads.Done()
		if body, err := readHttpResponseBodyReserved(response, 0, ledger); err != nil || len(body) != byteCount {
			t.Errorf("an answer read %d bytes of %d: %v", len(body), byteCount, err)
		}
	}()
	synctest.Wait()
}

// The answers past the share are one at a time for the strategy, not for each of
// its owners: four owners come and go, and at each step an answer of unknown
// length finds the share full, grows past it to 1536 KiB and stalls. The first
// holds the overflow turn; the others wait for it with what the share gave them.
//
// Root cause: the turn was the share's, so each owner that left with a stalled
// answer past its share left its bytes beside the next one's.
func TestAnswersPastTheShareGoOneAtATimeAcrossOwners(t *testing.T) {
	const kib = 1024
	for _, betweenOwners := range []bool{false, true} {
		var deliveredByteCount int64
		synctest.Test(t, func(t *testing.T) {
			strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {})
			strategy.ReleaseResponseBodyBudget(first)
			answers := &stalledAnswersTest{strategy: strategy, end: make(chan struct{})}
			step := func() {
				// fills the share, so that the next answer grows past it, and ends
				available := strategy.responseBodyBudget.Load().share.Available()
				var filled atomic.Int64
				fillerEnd := make(chan struct{})
				if fillerByteCount := available - 64*kib; 0 < fillerByteCount {
					answers.read(t, int(fillerByteCount), true, &filled, fillerEnd)
				}
				answers.read(t, 1536*kib, false, &answers.deliveredByteCount, answers.end)
				close(fillerEnd)
				synctest.Wait()
			}
			for range 4 {
				budget := NewTransferMemoryBudget(1024 * kib)
				strategy.SetResponseBodyBudget(budget)
				synctest.Wait()
				step()
				strategy.ReleaseResponseBodyBudget(budget)
				synctest.Wait()
				if betweenOwners {
					step()
				}
			}
			deliveredByteCount = answers.deliveredByteCount.Load()
			close(answers.end)
			answers.reads.Wait()
			if held := UnownedApiMemoryByteCount(); held != 0 {
				t.Errorf("the unowned ledger holds %d after every answer", held)
			}
		})
		if most := int64(1536*kib + 512*kib); most < deliveredByteCount {
			t.Errorf("OVERFLOW_TURN: with answers between owners %t, the stalled answers hold %d KiB, want at most one past the share, %d KiB", betweenOwners, deliveredByteCount/kib, most/kib)
		}
	}
}

// What stalled answers hold does not add up as owners with ledgers of different
// sizes come and go: four more answers of 128 KiB are asked for at each step, and
// those past the larger share wait.
//
// Root cause: when a smaller share had no room for all that was reserved it
// reserved none of it and counted all, so it gave its whole size to new answers,
// and the larger one after it, too small for the sum, did the same.
func TestStalledAnswersDoNotAddUpAcrossOwnersOfDifferentSizes(t *testing.T) {
	const kib = 1024
	for _, betweenOwners := range []bool{false, true} {
		var deliveredByteCount int64
		synctest.Test(t, func(t *testing.T) {
			strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {})
			strategy.ReleaseResponseBodyBudget(first)
			answers := &stalledAnswersTest{strategy: strategy, end: make(chan struct{})}
			step := func() {
				for range 4 {
					answers.read(t, 128*kib, true, &answers.deliveredByteCount, answers.end)
				}
			}
			for i := range 8 {
				budget := NewTransferMemoryBudget([]ByteCount{1024 * kib, 512 * kib}[i%2])
				strategy.SetResponseBodyBudget(budget)
				synctest.Wait()
				step()
				strategy.ReleaseResponseBodyBudget(budget)
				synctest.Wait()
				if betweenOwners {
					step()
				}
			}
			deliveredByteCount = answers.deliveredByteCount.Load()
			close(answers.end)
			answers.reads.Wait()
			if held := UnownedApiMemoryByteCount(); held != 0 {
				t.Errorf("the unowned ledger holds %d after every answer", held)
			}
		})
		if most := int64(512 * kib); most < deliveredByteCount {
			t.Errorf("CARRIED_ROOM: with answers between owners %t, the stalled answers hold %d KiB after 8 owners, want at most the larger share, %d KiB", betweenOwners, deliveredByteCount/kib, most/kib)
		}
	}
}
