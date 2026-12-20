// The alt carriers report a request's write to its client trace as net/http's
// transports do (altQuicBoundedTransport): the strategy keeps a written
// request on its route only on that report. Every test but the last runs on
// the in-memory network and virtual clock of h3_failure_fixture_test.go; the
// last reaches an in-process alt on loopback over each alt dialer.
package connect

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"
	"github.com/urnetwork/quic-go/v2026/http3"
)

// A slow but live POST on the alt h3 route, which the alt server has read
// whole and answers only after the route's share of the request's deadline,
// is answered once, on that route. Its serial attempt keeps the request's
// whole deadline only once the transport reports the request written
// (preferredHttpAttemptContext). Without the report the attempt was canceled
// at its share and the POST sent again on the next route, where its server
// could run it a second time.
func TestAltH3SlowWrittenPostIsAnsweredOnceOnItsRoute(t *testing.T) {
	altSlowWrittenRequestTest(t, http.MethodPost, func(strategy *ClientStrategy, request *http.Request, hello *http.Request) (*httpResult, error) {
		return strategy.HttpSerial(request, hello)
	})
}

// The same for a slow but live GET, whose hedge opens the other routes beside
// the preferred route after a head start unless the preferred route's
// transport reported the request written (parallelEvalWithRouteHedge).
// Without the report the GET was sent again on the other route.
func TestAltH3SlowWrittenGetIsAnsweredOnceOnItsRoute(t *testing.T) {
	altSlowWrittenRequestTest(t, http.MethodGet, func(strategy *ClientStrategy, request *http.Request, _ *http.Request) (*httpResult, error) {
		return strategy.HttpParallel(request)
	})
}

// Runs one request through `call` on a strategy of two routes, both delivered
// before: the alt h3 route first, and another that answers at once whatever
// reaches it. The alt server reads the request whole and holds its answer
// until the bubble's clock has passed half of the request's deadline, past the
// alt route's share of it. Fails unless the alt route alone answered.
func altSlowWrittenRequestTest(
	t *testing.T,
	method string,
	call func(strategy *ClientStrategy, request *http.Request, hello *http.Request) (*httpResult, error),
) {
	t.Helper()
	const requestTimeout = 15 * time.Second
	h3FailureTest(t, func(t *testing.T, network *h3FakeNetwork, authority *h3FailureAuthority) {
		var altRequestCount, otherRequestCount atomic.Int32
		received := make(chan struct{})
		receive := sync.OnceFunc(func() { close(received) })
		answer := make(chan struct{})
		release := sync.OnceFunc(func() { close(answer) })
		defer release()
		newAltFailureApi(t, network, authority, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != method || r.URL.Path != "/slow" {
				http.NotFound(w, r)
				return
			}
			if _, err := io.ReadAll(r.Body); err != nil {
				return
			}
			altRequestCount.Add(1)
			receive()
			// still working when the route's share of the deadline ends
			select {
			case <-answer:
				io.WriteString(w, "alt answer")
			case <-r.Context().Done():
			}
		}))
		altClient := newAltFailureClient(t, network, authority)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		settings := DefaultClientStrategySettings()
		settings.RequestTimeout = requestTimeout
		strategy := &ClientStrategy{
			ctx:               ctx,
			log:               NewNoopLogger(),
			settings:          settings,
			dialers:           map[*clientDialer]bool{},
			extenderIpSecrets: map[netip.Addr]string{},
		}
		otherClient := &http.Client{Transport: serialTestRoundTripper(func(request *http.Request) (*http.Response, error) {
			otherRequestCount.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("other answer")),
				Request:    request,
			}, nil
		})}
		for priority, client := range []*http.Client{altClient, otherClient} {
			strategy.dialers[&clientDialer{
				minimumWeight:   1,
				priority:        priority,
				settings:        settings,
				successCount:    1,
				lastSuccessTime: time.Now(),
				httpClient:      client,
			}] = true
		}

		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"pack":""}`)
		}
		request, err := http.NewRequestWithContext(ctx, method, "https://"+altFailureApiHost+"/slow", body)
		if err != nil {
			t.Fatal(err)
		}
		hello, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+altFailureApiHost+"/hello", nil)
		if err != nil {
			t.Fatal(err)
		}
		type outcome struct {
			result *httpResult
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			result, err := call(strategy, request, hello)
			done <- outcome{result: result, err: err}
		}()

		var end outcome
		select {
		case <-received:
		case end = <-done:
			t.Fatalf("%s: the request ended before the alt server held it: %v", method, end.err)
		}
		select {
		case end = <-done:
			// the strategy left the alt route before its answer
		case <-time.After(requestTimeout / 2):
			// the bubble's clock passed the alt route's share of the
			// request's deadline, a third of it beside one other route, and
			// the GET hedge's head start, with the request still on the alt
			// route
			release()
			end = <-done
		}
		if end.err != nil || end.result == nil || string(end.result.bodyBytes) != "alt answer" ||
			altRequestCount.Load() != 1 || otherRequestCount.Load() != 0 {
			answered := ""
			if end.result != nil {
				answered = string(end.result.bodyBytes)
			}
			t.Fatalf("%s: answered %q, err %v; the alt server held it %d times and the other route %d, want the alt answer alone",
				method, answered, end.err, altRequestCount.Load(), otherRequestCount.Load())
		}
	})
}

// A request written whole reports it once, with no error, once its headers,
// any body and its FIN are handed to QUIC: one without a body before its
// RoundTrip reads the response.
func TestAltH3ReportsAWholeWriteOnce(t *testing.T) {
	for _, withBody := range []bool{false, true} {
		wantPayload := ""
		if withBody {
			wantPayload = "payload"
		}
		altFailureTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			payload, err := io.ReadAll(r.Body)
			if err != nil || string(payload) != wantPayload {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			io.WriteString(w, "answer")
		}), func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
			// the hooks run on the goroutine of the request's write, and the
			// test reads them once that write is joined
			hooks := []string{}
			writeErrs := []error{}
			trace := &httptrace.ClientTrace{
				WroteHeaders: func() { hooks = append(hooks, "wrote headers") },
				WroteRequest: func(info httptrace.WroteRequestInfo) {
					// handing the FIN to QUIC ends the stream's send side
					if stream := altFailureRequestStream(client); stream == nil || stream.Context().Err() == nil {
						hooks = append(hooks, "wrote request before its fin")
					} else {
						hooks = append(hooks, "wrote request")
					}
					writeErrs = append(writeErrs, info.Err)
				},
			}
			want := []string{"wrote headers", "wrote request"}
			method, body := http.MethodGet, io.Reader(nil)
			if withBody {
				method, body = http.MethodPost, strings.NewReader(wantPayload)
			} else {
				// without a body the write is done on the goroutine that then
				// reads the response
				trace.GotFirstResponseByte = func() { hooks = append(hooks, "got first response byte") }
				want = append(want, "got first response byte")
			}
			request, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace),
				method, "https://"+altFailureApiHost+"/write", body)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatalf("body %t: %v", withBody, err)
			}
			payload, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || response.StatusCode != http.StatusOK || string(payload) != "answer" {
				t.Fatalf("body %t: %d %q, err %v", withBody, response.StatusCode, payload, err)
			}
			// the request's slot frees once its upload is joined
			waitAltMemorySlot(t, client)
			if !slices.Equal(hooks, want) || len(writeErrs) != 1 || writeErrs[0] != nil {
				t.Fatalf("body %t: hooks %v, write errors %v, want %v and one write without an error", withBody, hooks, writeErrs, want)
			}
		})
	}
}

// A body that fails reports its error as the request's write before the
// RoundTrip that fails with it returns, so a caller that reads the report
// once its request ends finds it. The report waits for every other goroutine
// of the bubble to block first, so a RoundTrip that could return without it
// has returned.
func TestAltH3ReportsAFailedUploadBeforeItsRoundTripReturns(t *testing.T) {
	uploadErr := errors.New("synthetic upload failure")
	altFailureTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			return
		}
		io.WriteString(w, "answer")
	}), func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		// written by the upload, read once the RoundTrip has returned
		writeErrs := []error{}
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) {
				synctest.Wait()
				writeErrs = append(writeErrs, info.Err)
			},
		})
		// part of the body crosses before the rest fails
		body := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(uploadErr))
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+altFailureApiHost+"/upload", body)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		reported := slices.Clone(writeErrs)
		if err == nil {
			response.Body.Close()
			t.Fatal("a failed upload was answered")
		}
		if !errors.Is(err, uploadErr) || len(reported) != 1 || !errors.Is(reported[0], uploadErr) {
			t.Fatalf("failed upload: err %v, reported %v when it returned, want the upload's error once", err, reported)
		}
		waitAltMemorySlot(t, client)
	})
}

// A header the HTTP/3 request writer refuses fails the request's write in
// SendRequestHeader: the transport reports that error as the request's write,
// once, before the RoundTrip that fails with it returns. The header fits
// altRequestFitsHeaders, which counts only its bytes, but no header value may
// hold a NUL. The report waits for every other goroutine of the bubble to
// block first, so a RoundTrip that could return without it has returned.
func TestAltH3ReportsAFailedHeaderBeforeItsRoundTripReturns(t *testing.T) {
	altFailureTest(t, nil, func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		// written by the report, read once the RoundTrip has returned
		writeErrs := []error{}
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) {
				synctest.Wait()
				writeErrs = append(writeErrs, info.Err)
			},
		})
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+altFailureApiHost+"/hello", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("X-Test", "a\x00b")
		response, err := client.Do(request)
		reported := slices.Clone(writeErrs)
		if err == nil {
			response.Body.Close()
			t.Fatal("a request with a refused header was answered")
		}
		if len(reported) != 1 || !errors.Is(err, reported[0]) {
			t.Fatalf("refused header: err %v, reported %v when it returned, want its error once", err, reported)
		}
		waitAltMemorySlot(t, client)
	})
}

// A bodiless request whose server answered before its FIN went out was
// written: the server had all of it, and stopped reading with H3_NO_ERROR as
// it does once its handler returns. The FIN loses that race when the client
// is slow between its headers and its FIN, as on a loaded host's loopback;
// the test holds the client there until the stop arrives.
func TestAltH3ReportsABodilessRequestWrittenWhenItsAnswerBeatsItsFin(t *testing.T) {
	altFailureTest(t, nil, func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		// written on the goroutine of the request, which the test runs
		writeErrs := []error{}
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			WroteHeaders: func() {
				stream := altFailureRequestStream(client)
				if stream == nil {
					t.Error("the request has no registered stream")
					return
				}
				<-stream.Context().Done()
			},
			WroteRequest: func(info httptrace.WroteRequestInfo) { writeErrs = append(writeErrs, info.Err) },
		})
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+altFailureApiHost+"/hello", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || string(payload) != "answer" {
			t.Fatalf("answer %q, err %v", payload, err)
		}
		if len(writeErrs) != 1 || writeErrs[0] != nil {
			t.Fatalf("reported %v, want one write without an error", writeErrs)
		}
		waitAltMemorySlot(t, client)
	})
}

// A peer that answers, then stops the upload with H3_NO_ERROR before the body
// ends, has what it needs of the request (RFC 9114 4.1): the request keeps
// its answer and reports itself written, so the strategy neither ends its
// attempt early nor sends it on another route.
func TestAltH3ReportsAPeerStoppedUploadWritten(t *testing.T) {
	altFailureTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var first [1]byte
		if _, err := io.ReadFull(r.Body, first[:]); err != nil {
			return
		}
		w.WriteHeader(http.StatusOK)
		stream := w.(http3.HTTPStreamer).HTTPStream()
		defer stream.Close()
		stream.CancelRead(quic.StreamErrorCode(http3.ErrCodeNoError))
		stream.Write([]byte("answer"))
	}), func(t *testing.T, network *h3FakeNetwork, api *altFailureApi, client *http.Client) {
		// its first byte crosses, and its second waits for the stop
		body := &altPeerStoppedUploadBody{
			writeAfterStop: true,
			waiting:        make(chan struct{}),
			release:        make(chan struct{}),
			closed:         make(chan struct{}),
		}
		release := sync.OnceFunc(func() { close(body.release) })
		defer release()
		// written by the upload, read once its slot is free
		writeErrs := []error{}
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) { writeErrs = append(writeErrs, info.Err) },
		})
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+altFailureApiHost+"/early", body)
		if err != nil {
			t.Fatal(err)
		}
		request.ContentLength = 2
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		// the client hears the stop before the body's second byte
		stream := altFailureRequestStream(client)
		if stream == nil {
			t.Fatal("the request has no registered stream")
		}
		<-stream.Context().Done()
		release()
		payload, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || string(payload) != "answer" {
			t.Fatalf("stopped upload: answer %q, err %v", payload, err)
		}
		waitAltMemorySlot(t, client)
		if len(writeErrs) != 1 || writeErrs[0] != nil {
			t.Fatalf("stopped upload reported %v, want one write without an error", writeErrs)
		}
	})
}

// The send stream of the one request the alt client has open to the failure
// fixture's api, or nil.
func altFailureRequestStream(client *http.Client) quicSendFlightStream {
	conn := client.Transport.(*altQuicBoundedTransport).connection(altFailureApiHost + ":443")
	if conn == nil {
		return nil
	}
	flight := quicSendFlightForConn(conn)
	flight.mutex.Lock()
	defer flight.mutex.Unlock()
	for _, writer := range flight.writers {
		if writer != nil {
			return writer.stream
		}
	}
	return nil
}

// Both alt dialers' requests report their write: a GET through either, over
// h3 or through the dns translation, reports one whole write before it
// returns.
func TestAltDialersReportTheirRequestsWritten(t *testing.T) {
	for _, c := range []struct {
		description string
		whodis      bool
	}{
		{description: "alt h3", whodis: false},
		{description: "alt whodis", whodis: true},
	} {
		clientStrategy := newTestAltStrategy(t, newTestAltServer(t, c.whodis))
		writeErrs := []error{}
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) { writeErrs = append(writeErrs, info.Err) },
		})
		if body := testAltGetWithContext(t, ctx, testAltDialer(t, clientStrategy, c.description)); body != testAltBodyText {
			t.Fatalf("%s: body %q", c.description, body)
		}
		if len(writeErrs) != 1 || writeErrs[0] != nil {
			t.Errorf("%s: reported %v, want one write without an error", c.description, writeErrs)
		}
	}
}
