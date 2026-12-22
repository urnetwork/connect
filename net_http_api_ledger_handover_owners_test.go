// What the owners of a strategy's ledger may expect of each other across a
// handover (net_http_api_ledger_handover.go): one's requests go on, counted,
// under its own limit, and the next one's begin as if there were none.
package connect

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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

// The next owner's first request goes at once beside a limit's worth of an
// earlier owner's requests on a dark route, whether that owner left first or
// the next one took over from it. All of them are counted in its ledger.
//
// Root cause: a request took its slot along to the next owner's limit, which
// it filled, so the next owner's requests waited for the dark ones' timeouts.
func TestApiRequestsOfAnOwnerThatLeftDoNotHoldBackTheNext(t *testing.T) {
	for _, nextFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			dark := newApiMemoryTestRoute()
			strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {
				if request.URL.Path == "/dark" {
					dark.answer(request)
				}
			})
			slotCount := strategy.settings.apiRequestMaxCount(first.TotalByteCount())
			done := make(chan error, slotCount)
			for range slotCount {
				go func() {
					_, err := HttpGetWithStrategyRaw(t.Context(), strategy, "https://api.example/dark", "")
					done <- err
				}()
			}
			synctest.Wait()
			if got := dark.reachedCount(); got != slotCount {
				t.Fatalf("%d requests are on the dark route, want the limit's %d", got, slotCount)
			}
			if !nextFirst {
				strategy.ReleaseResponseBodyBudget(first)
			}
			second := NewTransferMemoryBudget(first.TotalByteCount())
			strategy.SetResponseBodyBudget(second)
			strategy.ReleaseResponseBodyBudget(first)
			if held, want := second.HeldByteCount(), ByteCount(slotCount)*strategy.settings.ApiRequestMemoryByteCount; first.HeldByteCount() != 0 || held != want {
				t.Errorf("the ledgers hold %d and %d of the requests on the dark route, want 0 and %d", first.HeldByteCount(), held, want)
			}

			answered := make(chan error, 1)
			go func() {
				_, err := HttpGetWithStrategyRaw(t.Context(), strategy, "https://api.example/synthetic", "")
				answered <- err
			}()
			synctest.Wait()
			select {
			case err := <-answered:
				if err != nil {
					t.Error(err)
				}
			default:
				t.Error("NEXT_OWNER_HELD_BACK: the next owner's first request waits for an earlier owner's requests on a dark route")
			}
			dark.open()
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
// strategy has no owner and once it has the next.
//
// Root cause: the waits began again in the strategy's next share, all at once
// between owners, where there is no limit, and in the order the runtime woke
// them.
func TestApiRequestsWaitingAsTheirOwnerLeavesKeepTheirLimitAndOrder(t *testing.T) {
	for _, hasNext := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			route := newApiMemoryTestRoute()
			var arrivedLock sync.Mutex
			arrived := map[string]bool{}
			strategy, first := newApiMemoryTestStrategy(t, func(request *http.Request) {
				func() {
					arrivedLock.Lock()
					defer arrivedLock.Unlock()
					arrived[strings.TrimPrefix(request.URL.Path, "/")] = true
				}()
				route.answer(request)
			})
			slotCount := strategy.settings.apiRequestMaxCount(first.TotalByteCount())
			requestCount := 100
			if requestCount <= 2*slotCount {
				t.Fatalf("the test's %d requests do not outnumber two limits of %d", requestCount, slotCount)
			}
			done := make(chan error, requestCount)
			for i := range requestCount {
				go func() {
					_, err := HttpGetWithStrategyRaw(t.Context(), strategy, fmt.Sprintf("https://api.example/%03d", i), "")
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
			for begun := slotCount; ; begun = min(begun+slotCount, requestCount) {
				got := func() []string {
					arrivedLock.Lock()
					defer arrivedLock.Unlock()
					return slices.Sorted(maps.Keys(arrived))
				}()
				if len(got) != begun {
					t.Errorf("OWNER_LEFT_LIMIT: next owner %t: %d requests have gone, want %d of the limit's %d at a time", hasNext, len(got), begun, slotCount)
					break
				}
				if last := fmt.Sprintf("%03d", begun-1); got[len(got)-1] != last {
					t.Errorf("OWNER_LEFT_ORDER: next owner %t: of the first %d requests to go the last to come was %s, want %s", hasNext, begun, got[len(got)-1], last)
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

// A next owner whose ledger is as large takes over with the API's pooled
// connections kept: the receive windows they were made with are the ones its
// share gives. The same for those made between it and the owner before. One of
// another size, whose windows differ, drops them, and so does an owner that
// leaves with no next one.
//
// Root cause: the windows were compared after the handover had made the
// replaced share's total 0, so every handover dropped the connections.
func TestNextOwnerOfTheSameSizeKeepsTheApiConnections(t *testing.T) {
	const kib = 1024
	strategy := newBodyLedgerTestStrategy(t.Context(), func(request *http.Request) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(nil))}
	})
	dialer := slices.Collect(maps.Keys(strategy.dialers))[0]
	strategy.SetResponseBodyBudget(NewTransferMemoryBudget(1024 * kib))
	pooled := dialer.HttpClient()
	strategy.SetResponseBodyBudget(NewTransferMemoryBudget(1024 * kib))
	if dialer.HttpClient() != pooled {
		t.Error("API_CONNECTIONS_DROPPED: a next owner with a ledger of the same size dropped the pooled client")
	}
	strategy.ReleaseResponseBodyBudget(strategy.ResponseBodyBudget())
	if dialer.HttpClient() == pooled {
		t.Error("an owner that left with no next one left the pooled client")
	}
	pooled = dialer.HttpClient()
	strategy.SetResponseBodyBudget(NewTransferMemoryBudget(1024 * kib))
	if dialer.HttpClient() != pooled {
		t.Error("API_CONNECTIONS_DROPPED: a next owner with a ledger of the size of the one that left dropped the client pooled between them")
	}
	strategy.SetResponseBodyBudget(NewTransferMemoryBudget(256 * kib))
	if dialer.HttpClient() == pooled {
		t.Error("a next owner whose share gives other windows kept the pooled client")
	}
}
