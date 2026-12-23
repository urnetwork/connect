package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The requests whose answers may be large go as many at a time as the API share
// holds reads. One past them is sent as soon as a place comes back, in arrival
// order: as a request is canceled, answered or timed out. A canceled wait
// returns at once and takes no place, and a small request waits for none.
func TestRequestsForLargeAnswersTakeTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newCanceledBodyWindowTest(t)
		defer api.stop()
		places := api.strategy.responseBodyBudget.answerPlaces
		placeCount := int(places.TotalByteCount())
		if placeCount != 8 {
			t.Fatalf("%d places at the iOS share, want 8", placeCount)
		}
		type request struct {
			cancel   context.CancelFunc
			returned chan error
		}
		ask := func() *request {
			ctx, cancel := context.WithCancel(t.Context())
			r := &request{cancel: cancel, returned: make(chan error, 1)}
			go func() {
				_, err := api.get(ctx, "held&bytes=2048")
				r.returned <- err
			}()
			synctest.Wait()
			return r
		}
		requireSent := func(want int, when string) {
			t.Helper()
			synctest.Wait()
			if got := int(api.requestCount.Load()); got != want {
				t.Fatalf("%s the server has %d requests, want %d", when, got, want)
			}
		}
		requireReturned := func(r *request, wantOk bool, when string) {
			t.Helper()
			synctest.Wait()
			select {
			case err := <-r.returned:
				if (err == nil) != wantOk {
					t.Fatalf("%s the request returned %v", when, err)
				}
			default:
				t.Fatalf("%s the request did not return", when)
			}
		}
		var requests []*request
		for range placeCount + 3 {
			requests = append(requests, ask())
		}
		requireSent(placeCount, "with 3 more asked for")
		if _, err := api.getSmall(t.Context(), 4096); err != nil {
			t.Fatalf("a small request beside them: %v", err)
		}

		// a wait canceled
		requests[placeCount].cancel()
		requireReturned(requests[placeCount], false, "with its wait canceled")
		requireSent(placeCount, "with a wait canceled")
		// a request canceled
		requests[0].cancel()
		requireReturned(requests[0], false, "canceled")
		requireSent(placeCount, "with a request canceled")
		// one answered
		api.answerHeld <- struct{}{}
		requireSent(placeCount, "with a request answered")
		if got := places.UsedByteCount(); got != ByteCount(placeCount) {
			t.Fatalf("%d places are taken, want %d", got, placeCount)
		}

		// the rest time out, and give their places back to one asked for later
		time.Sleep(5 * time.Second)
		last := ask()
		requireSent(placeCount, "with one more asked for")
		time.Sleep(api.strategy.settings.RequestTimeout - 4*time.Second)
		requireSent(1, "once the others timed out")
		api.answerHeld <- struct{}{}
		requireReturned(last, true, "answered after the others timed out")
		if got := places.UsedByteCount(); got != 0 {
			t.Fatalf("%d places are taken once every request returned", got)
		}
	})
}

// The requests for large answers are sent in the order they were asked for,
// however many wait and whichever of those before them end first, so none waits
// behind a later one.
func TestRequestsForLargeAnswersAreFirstComeFirstServed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newCanceledBodyWindowTest(t)
		defer api.stop()
		const requestCount = 40
		wantIds := []string{}
		var requests sync.WaitGroup
		for i := range requestCount {
			id := strconv.Itoa(i)
			wantIds = append(wantIds, id)
			requests.Add(1)
			go func() {
				defer requests.Done()
				if _, err := api.get(t.Context(), "held&bytes=2048&id="+id); err != nil {
					t.Errorf("request %s: %v", id, err)
				}
			}()
			synctest.Wait()
		}
		for range requestCount {
			// one of those sent, whichever, is answered
			api.answerHeld <- struct{}{}
			synctest.Wait()
		}
		requests.Wait()
		if !slices.Equal(api.requestIds, wantIds) {
			t.Errorf("the requests were sent as %v", api.requestIds)
		}
	})
}

// The wait for a place is part of the request's own timeout: a request that
// waited has what is left of it, for its attempts, and one that waited all of it
// ends then, as a request that ended at its timeout. A POST with a longer timeout
// of its own has that.
func TestTheWaitForAnAnswerPlaceIsPartOfTheRequestsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newCanceledBodyWindowTest(t)
		defer api.stop()
		requestTimeout := api.strategy.settings.RequestTimeout
		ledger := &api.strategy.responseBodyBudget
		placeCount := int(ledger.answerPlaces.TotalByteCount())
		take := func() {
			for range placeCount {
				if _, err := api.strategy.takeAnswerPlace(t.Context(), requestTimeout); err != nil {
					t.Fatal(err)
				}
			}
		}
		giveBack := func() {
			for range placeCount {
				ledger.releaseAnswerPlace()
			}
		}
		for _, test := range []struct {
			name string
			ask  func() error
			// how long the places are taken, and when the request ends
			takenTime time.Duration
			endTime   time.Duration
			sent      bool
			// it is answered, and does not end at its timeout
			answered bool
		}{
			{
				name:      "a GET that waits 10 s",
				ask:       func() error { _, err := api.get(t.Context(), "held&id=sent"); return err },
				takenTime: 10 * time.Second,
				endTime:   requestTimeout,
				sent:      true,
			},
			{
				name:      "a GET that waits all of its timeout",
				ask:       func() error { _, err := api.get(t.Context(), "held&id=sent"); return err },
				takenTime: 2 * requestTimeout,
				endTime:   requestTimeout,
			},
			{
				name: "a POST that waits 10 s",
				ask: func() error {
					_, err := HttpPostWithStrategyRaw(t.Context(), api.strategy, "https://api.example/answer?held&id=sent", []byte("{}"), "")
					return err
				},
				takenTime: 10 * time.Second,
				endTime:   requestTimeout,
				sent:      true,
			},
			{
				name: "a POST with 40 s of its own that waits 20 s",
				ask: func() error {
					_, err := httpPostWithStrategyRaw(t.Context(), api.strategy, "https://api.example/answer?held&id=sent", []byte("{}"), "", false, 40*time.Second)
					return err
				},
				takenTime: 20 * time.Second,
				endTime:   40 * time.Second,
				sent:      true,
			},
			{
				// the hello has what it had without the wait
				name: "a POST with 40 s of its own that waits 20 s and finds its route with a hello",
				ask: func() error {
					func() {
						api.dialer.mutex.Lock()
						defer api.dialer.mutex.Unlock()
						api.dialer.lastSuccessTime = time.Time{}
						api.dialer.successCount = 0
					}()
					_, err := httpPostWithStrategyRaw(t.Context(), api.strategy, "https://api.example/answer?id=sent", []byte("{}"), "", false, 40*time.Second)
					return err
				},
				takenTime: 20 * time.Second,
				endTime:   20 * time.Second,
				sent:      true,
				answered:  true,
			},
			{
				// its first request waited, and the one after it did not
				name: "a discovery of two requests that waits 10 s",
				ask: func() error {
					ctx, _, endDiscovery, err := api.strategy.beginApiOperation(t.Context(), 1024, apiOperationRequest)
					if err != nil {
						return err
					}
					defer endDiscovery()
					startTime := time.Now()
					_, firstErr := api.get(ctx, "held&id=sent")
					if got := time.Since(startTime); got != requestTimeout-10*time.Second {
						t.Errorf("a discovery's first request had %s, want %s", got, requestTimeout-10*time.Second)
					}
					_, err = api.get(ctx, "held&id=sent")
					return errors.Join(err, firstErr)
				},
				takenTime: 10 * time.Second,
				endTime:   2 * requestTimeout,
				sent:      true,
			},
		} {
			take()
			api.requestIds = nil
			startTime := time.Now()
			returned := make(chan error, 1)
			go func() { returned <- test.ask() }()
			time.AfterFunc(test.takenTime, giveBack)
			err := <-returned
			var exhausted *HttpRequestExhaustedError
			if test.answered {
				if err != nil {
					t.Errorf("%s: %v", test.name, err)
				}
			} else if !errors.As(err, &exhausted) || !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: it ended with %v, want a request's timeout", test.name, err)
			}
			if got := time.Since(startTime); got != test.endTime {
				t.Errorf("%s: it ended after %s, want %s", test.name, got, test.endTime)
			}
			time.Sleep(2 * requestTimeout)
			synctest.Wait()
			if sent := slices.Contains(api.requestIds, "sent"); sent != test.sent {
				t.Errorf("%s: it was sent: %t, want %t", test.name, sent, test.sent)
			}
			if got := ledger.answerPlaces.UsedByteCount(); got != 0 {
				t.Errorf("%s: %d places are taken after it", test.name, got)
			}
		}
	})
}

// A GET that races its copy on another route holds one place, not two.
func TestAGetRaceHoldsOneAnswerPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newCanceledBodyWindowTest(t)
		defer api.stop()
		var otherCount atomic.Int64
		api.strategy.dialers = map[*clientDialer]bool{api.dialer: true, {
			description:   "other",
			minimumWeight: 1,
			settings:      api.strategy.settings,
			httpClient: &http.Client{Transport: cancelTestRoundTripper(func(request *http.Request) (*http.Response, error) {
				otherCount.Add(1)
				<-request.Context().Done()
				return nil, request.Context().Err()
			})},
		}: true}
		returned := make(chan error, 1)
		go func() {
			_, err := api.get(t.Context(), "held&bytes=2048")
			returned <- err
		}()
		// past the head start of the route it prefers, if any
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if api.requestCount.Load() != 1 || otherCount.Load() != 1 {
			t.Fatalf("the routes have %d and %d of the request, want one each", api.requestCount.Load(), otherCount.Load())
		}
		places := api.strategy.responseBodyBudget.answerPlaces
		if got := places.UsedByteCount(); got != 1 {
			t.Errorf("a request on two routes holds %d places, want 1", got)
		}
		api.answerHeld <- struct{}{}
		if err := <-returned; err != nil {
			t.Error(err)
		}
		if got := places.UsedByteCount(); got != 0 {
			t.Errorf("%d places are taken after the race", got)
		}
	})
}

// A place comes back however its request ends.
func TestAnswerPlacesComeBackOnEveryEnd(t *testing.T) {
	const kib = 1024
	// ends the requests in flight with ctx; every place is taken, and 3 more
	// requests wait for one
	type end struct {
		name string
		// what is asked for
		query string
		// before the requests are asked for
		before func(api *canceledBodyWindowTest)
		// once they are in flight
		act func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc)
		// asks as the api's calls do, which decode the answer
		decodes bool
		wantOk  bool
		// no request is answered after it
		closed bool
	}
	answerAll := func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc) {
		close(api.answerHeld)
	}
	holdShare := func(api *canceledBodyWindowTest) {
		share := api.strategy.responseBodyBudget.Load().share
		share.TryReserve(share.TotalByteCount())
	}
	giveShareBack := func(api *canceledBodyWindowTest) {
		share := api.strategy.responseBodyBudget.Load().share
		share.Release(share.TotalByteCount())
	}
	for _, test := range []end{
		{name: "read", query: "held&bytes=2048", act: answerAll, wantOk: true},
		{name: "read, without a length", query: "held&bytes=100000&unsized", act: answerAll, wantOk: true},
		{name: "an error status", query: "held&bytes=20&status=404", act: answerAll},
		{name: "a gateway's status, retried after a pause", query: "held&bytes=20&status=503", act: answerAll,
			before: func(api *canceledBodyWindowTest) { api.strategy.settings.GetRetryCount = 1 }},
		{name: "past the body cap", query: "held&bytes=3000000", act: answerAll},
		{name: "past the body cap, without a length", query: "held&bytes=3000000&unsized", act: answerAll},
		{name: "an answer that does not decode", query: "held&bytes=2048", act: answerAll, decodes: true},
		{name: "canceled before the answer", query: "held&bytes=2048",
			act: func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc) { cancel() }},
		{name: "canceled as the answer waits for room", query: "bytes=2048", before: holdShare,
			act: func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc) {
				cancel()
				synctest.Wait()
				giveShareBack(api)
			}},
		{name: "canceled as the request waits for its slot", query: "bytes=2048",
			before: func(api *canceledBodyWindowTest) {
				slots := api.strategy.responseBodyBudget.Load().requestSlots
				slots.TryReserve(slots.TotalByteCount())
			},
			act: func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc) {
				cancel()
				synctest.Wait()
				slots := api.strategy.responseBodyBudget.Load().requestSlots
				slots.Release(slots.TotalByteCount())
			}},
		{name: "timed out before the answer", query: "held&bytes=2048",
			act: func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc) {}},
		{name: "timed out as the answer waits for room", query: "bytes=2048", before: holdShare,
			act: func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc) {
				time.Sleep(api.strategy.settings.RequestTimeout + time.Second)
				giveShareBack(api)
			}},
		{name: "the connection broke", query: "held&bytes=2048",
			act: func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc) {
				api.stateLock.Lock()
				defer api.stateLock.Unlock()
				for _, conn := range api.conns {
					conn.Close()
				}
			}},
		{name: "the route dropped its client", query: "held&bytes=2048", wantOk: true,
			act: func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc) {
				api.dialer.Close()
				synctest.Wait()
				close(api.answerHeld)
			}},
		{name: "the owner left", query: "held&bytes=2048", wantOk: true,
			act: func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc) {
				api.strategy.ReleaseResponseBodyBudget(api.budget)
				synctest.Wait()
				close(api.answerHeld)
			}},
		{name: "a smaller owner took over", query: "held&bytes=2048", wantOk: true,
			act: func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc) {
				api.strategy.SetResponseBodyBudget(NewTransferMemoryBudget(256 * kib))
				synctest.Wait()
				close(api.answerHeld)
			}},
		{name: "the strategy closed", query: "held&bytes=2048", closed: true,
			act: func(t *testing.T, api *canceledBodyWindowTest, cancel context.CancelFunc) { api.strategy.Close() }},
	} {
		synctest.Test(t, func(t *testing.T) {
			api := newCanceledBodyWindowTest(t)
			defer api.stop()
			if test.before != nil {
				test.before(api)
			}
			places := api.strategy.responseBodyBudget.answerPlaces
			placeCount := int(places.TotalByteCount())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			errs := make(chan error, placeCount+3)
			for range placeCount + 3 {
				go func() {
					if test.decodes {
						_, err := HttpPostWithStrategy(ctx, api.strategy, "https://api.example/answer?"+test.query, map[string]any{}, "", &map[string]any{}, NewNoopApiCallback[*map[string]any]())
						errs <- err
						return
					}
					_, err := api.get(ctx, test.query)
					errs <- err
				}()
			}
			synctest.Wait()
			if got := int(places.UsedByteCount()); got != placeCount {
				t.Errorf("%s: %d places are taken by the requests in flight, want %d", test.name, got, placeCount)
			}
			test.act(t, api, cancel)
			for range placeCount + 3 {
				if err := <-errs; (err == nil) != test.wantOk {
					t.Errorf("%s: a request returned %v", test.name, err)
				}
			}
			synctest.Wait()
			if got := places.UsedByteCount(); got != 0 {
				t.Errorf("%s: %d places are taken once every request returned", test.name, got)
			}
			if used := api.strategy.responseBodyBudget.Load().requestSlots.UsedByteCount(); used != 0 {
				t.Errorf("%s: %d slots are taken once every request returned", test.name, used)
			}
			if test.closed {
				return
			}
			// and the next request is answered
			if body, err := api.get(t.Context(), "bytes=2048"); err != nil || len(body) != 2048 {
				t.Errorf("%s: the next request read %d bytes: %v", test.name, len(body), err)
			}
		})
	}

	// a discovery, which is a request and the work on its answer
	synctest.Test(t, func(t *testing.T) {
		api := newCanceledBodyWindowTest(t)
		defer api.stop()
		places := api.strategy.responseBodyBudget.answerPlaces
		ctx, _, endDiscovery, err := api.strategy.beginApiOperation(t.Context(), 96*kib, apiOperationRequest)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := api.get(ctx, "bytes=2048"); err != nil {
			t.Error(err)
		}
		if got := places.UsedByteCount(); got != 1 {
			t.Errorf("a discovery with its request holds %d places, want 1", got)
		}
		endDiscovery()
		if got := places.UsedByteCount(); got != 0 {
			t.Errorf("%d places are taken after the discovery", got)
		}
	})
}

// The places are the strategy's: a request of an owner that left keeps its
// place, and the next owner's share sets how many there are.
func TestAnswerPlacesFollowTheShare(t *testing.T) {
	const kib = 1024
	synctest.Test(t, func(t *testing.T) {
		api := newCanceledBodyWindowTest(t)
		defer api.stop()
		places := api.strategy.responseBodyBudget.answerPlaces
		ctx, cancel := context.WithCancel(t.Context())
		var requests sync.WaitGroup
		for range 6 {
			requests.Add(1)
			go func() {
				defer requests.Done()
				api.get(ctx, "held&bytes=2048")
			}()
		}
		synctest.Wait()
		requirePlaces := func(when string, taken ByteCount, total ByteCount) {
			t.Helper()
			synctest.Wait()
			if places != api.strategy.responseBodyBudget.answerPlaces {
				t.Fatalf("%s the places are others", when)
			}
			if gotTaken, gotTotal := places.UsedByteCount(), places.TotalByteCount(); gotTaken != taken || gotTotal != total {
				t.Fatalf("%s %d of %d places are taken, want %d of %d", when, gotTaken, gotTotal, taken, total)
			}
		}
		requirePlaces("with an owner", 6, 8)
		api.strategy.ReleaseResponseBodyBudget(api.budget)
		requirePlaces("between owners", 6, 8)
		smaller := NewTransferMemoryBudget(512 * kib)
		api.strategy.SetResponseBodyBudget(smaller)
		requirePlaces("with an owner of half the ledger", 6, 4)

		// two more wait: six are taken of four
		for range 2 {
			requests.Add(1)
			go func() {
				defer requests.Done()
				api.get(ctx, "held&bytes=2048")
			}()
		}
		requirePlaces("with two more asked for", 6, 4)
		api.strategy.SetResponseBodyBudget(NewTransferMemoryBudget(2048 * kib))
		requirePlaces("with an owner of twice the ledger", 8, 16)
		cancel()
		requests.Wait()
		requirePlaces("once every request returned", 0, 16)
	})
}

// A small answer is read at once with the share full, counted in the ledger as
// it is read up to the settings' size, and given back. An answer past it, or
// to a request whose answer may be large, waits for the share.
func TestSmallAnswersAreCountedAndDoNotWait(t *testing.T) {
	const kib = 1024
	settings := DefaultClientStrategySettings()
	for path, small := range map[string]bool{
		"/hello":                      true,
		"/connect/control":            true,
		"/network/auth-client":        true,
		"/network/remove-client":      true,
		"/key/client":                 true,
		"/key/client/history":         false,
		"/network/find-providers2":    false,
		"/network/provider-locations": false,
		"/account/points":             false,
		"/":                           false,
		"":                            false,
	} {
		if got := 0 < settings.smallApiAnswerByteCount(&url.URL{Path: path}); got != small {
			t.Errorf("%q has a small answer: %t, want %t", path, got, small)
		}
	}
	settings.SmallApiAnswerByteCount = 0
	if got := settings.smallApiAnswerByteCount(smallAnswerTestTarget); got != 0 {
		t.Errorf("without a size an answer is counted up to %d", got)
	}

	for _, test := range []struct {
		name          string
		byteCount     int
		contentLength int64
		// what the ledger counts while the answer is read, 0 when it waits
		countedByteCount ByteCount
		waits            bool
	}{
		{name: "4 KiB", byteCount: 4 * kib, contentLength: 4 * kib, countedByteCount: 4 * kib},
		{name: "8 KiB", byteCount: 8 * kib, contentLength: 8 * kib, countedByteCount: 8 * kib},
		{name: "9 KiB", byteCount: 9 * kib, contentLength: 9 * kib, waits: true},
		{name: "none", byteCount: 0, contentLength: 0},
		{name: "300 bytes of unknown length", byteCount: 300, contentLength: -1, countedByteCount: 512},
		{name: "8 KiB of unknown length", byteCount: 8 * kib, contentLength: -1, countedByteCount: 8 * kib},
	} {
		synctest.Test(t, func(t *testing.T) {
			api := newCanceledBodyWindowTest(t)
			defer api.stop()
			ledger := &api.strategy.responseBodyBudget
			share := ledger.Load().share
			shareByteCount := share.TotalByteCount()
			if !share.TryReserve(shareByteCount) {
				t.Fatal("the other reads could not reserve")
			}
			end := make(chan struct{})
			body := &overflowTurnTestBody{
				data:    bytes.NewReader(bytes.Repeat([]byte{0x5a}, test.byteCount)),
				end:     end,
				started: &atomic.Int64{},
				ended:   &atomic.Int64{},
			}
			var read []byte
			var err error
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				response := &http.Response{
					ContentLength: test.contentLength,
					Body:          io.NopCloser(body),
					Request:       (&http.Request{URL: smallAnswerTestTarget}).WithContext(t.Context()),
				}
				read, err = readHttpResponseBodyReserved(response, 2*1024*kib, api.strategy.responseBodyLedger())
			}()
			synctest.Wait()
			if got := share.HeldByteCount() - shareByteCount; got != test.countedByteCount {
				t.Errorf("%s: the ledger counts %d beside the full share, want %d", test.name, got, test.countedByteCount)
			}
			close(end)
			synctest.Wait()
			waits := false
			select {
			case <-returned:
			default:
				waits = true
			}
			if waits != test.waits {
				t.Errorf("%s: the read waits for room: %t, want %t", test.name, waits, test.waits)
			}
			share.Release(shareByteCount)
			<-returned
			if err != nil || len(read) != test.byteCount {
				t.Errorf("%s: read %d bytes: %v", test.name, len(read), err)
			}
			if got := share.HeldByteCount(); got != 0 {
				t.Errorf("%s: the ledger holds %d after the read", test.name, got)
			}
		})
	}
}

// A discovery takes no place, and runs, without a strategy, as with one that
// never had an owner's ledger.
func TestADiscoveryWithoutAStrategyTakesNoPlace(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	unowned := NewClientStrategy(ctx, DefaultClientStrategySettings())
	defer unowned.Close()
	for _, strategy := range []*ClientStrategy{nil, unowned} {
		clientId := NewId()
		generator := &ApiMultiClientGenerator{
			ctx:            ctx,
			clientStrategy: strategy,
			specs:          []*ProviderSpec{{ClientId: &clientId}},
			settings:       DefaultApiMultiClientGeneratorSettings(),
			identityState:  newWindowIdentityState(ctx, nil),
		}
		destinations, err := generator.NextDestinationsContext(ctx, 1, nil, "quality")
		if err != nil || len(destinations) != 1 {
			t.Errorf("a discovery without a ledger, strategy %t: %d destinations, %v", strategy != nil, len(destinations), err)
		}
	}
	if unowned.responseBodyBudget.answerPlaces != nil {
		t.Error("a strategy without an owner's ledger has places")
	}
}
