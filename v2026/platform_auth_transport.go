package connect

// platform_auth_transport.go — where a PQ-on client asks the platform's
// servers to prove themselves, on each kind of connection (PLATFORM-AUTH.md
// §5), and where it checks the answer.
//
// Log mode: the proof rides an answer the client waits for anyway, so no
// extra request and no extra round trip:
//   - api over h1 and h2: each api request asks (PlatformAuthRequestHeader);
//     the server proves on the first answer of each connection that asked.
//     The answer's connection comes from net/http's GotConn.
//   - connect over WebSocket and H1+: the upgrade asks; the 101 proves.
//   - connect over QUIC, h3 and DNS-carried: a stream the client opens asks;
//     a stream the server opens proves, read beside the auth.
// The inner tls of an extender or VLESS stream ends at the platform's front,
// so the same dials check it.
//
// Refusing: the client sends no credential before the check passes. A new tcp
// connection first asks GET PlatformAuthPath, over http/1.1, and is checked
// before net/http, gorilla or the H1+ upgrade write a byte on it; an api
// connection checked this way is held to http/1.1, since an h2 connection
// cannot carry a request before net/http's own. A QUIC connection waits for
// the proof stream before it writes its auth.
//
// A report of outcomes rides each connect dial's request (the upgrade, the
// pre-request or the QUIC request), taken per attempt, so a report is sent
// once even when the strategy races its dialers.

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"reflect"
	"sync"
	"time"
	"weak"

	"github.com/gorilla/websocket"
	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The most of an answer a check reads: the proof's header and a small body.
const platformAuthMaxAnswerBytes = 64 * 1024

// The key an http connection is followed by: a weak pointer to the
// connection, so following it keeps nothing of it reachable (its tls state and
// buffers, about 23 KB) once net/http closes and drops it. A judged entry only
// keeps a later answer on the same live connection from being judged again,
// and the key of a connection that is gone matches no later connection. A
// connection whose type is not a pointer cannot be weakly referenced, and is
// its own key.
func platformAuthHttpConnectionKey(conn net.Conn) any {
	value := reflect.ValueOf(conn)
	if value.Kind() == reflect.Pointer && !value.IsNil() {
		return weak.Make((*byte)(value.UnsafePointer()))
	}
	return conn
}

// One http connection's check, followed by its answers.
type platformAuthHttpConnection struct {
	// when its first answer without a proof came; zero once judged
	firstSeen time.Time
	// judged: verified, failed or unavailable, counted once
	done bool
}

// One api attempt's check: the host and service it asked of, and the
// connection its request went on. Safe for concurrent use.
type platformAuthHttpAttempt struct {
	policy     *PlatformAuthPolicy
	serverName string
	service    string

	stateLock sync.Mutex
	conn      net.Conn
}

// Arms an api attempt through dialer: the request asks for a proof, and the
// connection it is sent on is recorded. The request and its header are
// copies, so the caller's are never written. Nil when the policy does not
// check the request's host, or for an alt dialer's http3 (httpClientFactory),
// whose connection net/http does not report.
func (self *PlatformAuthPolicy) armHttpRequest(request *http.Request, dialer *clientDialer) (*http.Request, *platformAuthHttpAttempt) {
	if request == nil || request.URL == nil || request.URL.Scheme != "https" {
		return request, nil
	}
	if dialer != nil && dialer.httpClientFactory != nil {
		return request, nil
	}
	serverName := request.URL.Hostname()
	service, ok := self.service(serverName)
	if !ok || service != protocol.PlatformServiceApi {
		return request, nil
	}
	attempt := &platformAuthHttpAttempt{
		policy:     self,
		serverName: serverName,
		service:    service,
	}
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			// a retried request gets another connection; its answer comes on
			// the last
			attempt.stateLock.Lock()
			defer attempt.stateLock.Unlock()
			attempt.conn = info.Conn
		},
	}
	armed := request.WithContext(httptrace.WithClientTrace(request.Context(), trace))
	armed.Header = request.Header.Clone()
	if armed.Header == nil {
		armed.Header = http.Header{}
	}
	armed.Header.Set(PlatformAuthRequestHeader, self.requestHeaderValue())
	return armed, attempt
}

// Checks an attempt's answer. In log mode nothing is refused: the request
// already went.
func (self *platformAuthHttpAttempt) observe(response *http.Response, err error) {
	if self == nil || err != nil || response == nil {
		return
	}
	conn := func() net.Conn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.conn
	}()
	if conn == nil {
		return
	}
	self.policy.observeHttpResponse(self.serverName, self.service, conn, response.ProtoMajor, response.Header.Get(PlatformAuthProofHeader))
}

// Judges one answer of an asking request on conn. The server proves on the
// first answer of each connection that asked, so: a proof is checked once
// per connection; an http/1 connection, which answers one request at a time,
// has none if its first answer has none; an h2 connection may get its proof on
// another stream's answer, so it waits HttpConnectionGrace before it counts as
// unavailable.
func (self *PlatformAuthPolicy) observeHttpResponse(serverName string, service string, conn net.Conn, protoMajor int, proofValue string) {
	now := self.now()
	key := platformAuthHttpConnectionKey(conn)
	check, unavailable := func() (bool, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		state := self.httpConnections[key]
		if state != nil && state.done {
			return false, false
		}
		if state == nil {
			state = &platformAuthHttpConnection{}
			self.followHttpConnectionWithLock(key, state)
		}
		if proofValue != "" {
			state.done = true
			return true, false
		}
		if protoMajor < 2 {
			state.done = true
			return false, true
		}
		if state.firstSeen.IsZero() {
			state.firstSeen = now
			return false, false
		}
		if 0 < self.settings.HttpConnectionGrace && now.Sub(state.firstSeen) < self.settings.HttpConnectionGrace {
			return false, false
		}
		state.done = true
		return false, true
	}()
	if check {
		// an answer is not refused once it came: refusing checks before the
		// request (wrapHttpDialTls)
		self.checkProofHeader(serverName, service, conn, proofValue)
	}
	if unavailable {
		self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
}

// Follows the connection of key (platformAuthHttpConnectionKey), dropping the
// oldest past HttpConnectionCapacity uncounted. A dropped key's slot is
// cleared before the order moves past it, so the order's backing array keeps
// no dropped key.
func (self *PlatformAuthPolicy) followHttpConnectionWithLock(key any, state *platformAuthHttpConnection) {
	self.httpConnections[key] = state
	self.httpConnectionOrder = append(self.httpConnectionOrder, key)
	for 0 < len(self.httpConnectionOrder) && max(self.settings.HttpConnectionCapacity, 1) < len(self.httpConnectionOrder) {
		delete(self.httpConnections, self.httpConnectionOrder[0])
		self.httpConnectionOrder[0] = nil
		self.httpConnectionOrder = self.httpConnectionOrder[1:]
	}
}

// Counts unavailable each followed h2 connection whose grace ended with no
// proof.
func (self *PlatformAuthPolicy) sweepHttpConnections() {
	if self == nil {
		return
	}
	now := self.now()
	unavailableCount := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		count := 0
		for _, state := range self.httpConnections {
			if !state.done && !state.firstSeen.IsZero() && self.settings.HttpConnectionGrace <= now.Sub(state.firstSeen) {
				state.done = true
				count += 1
			}
		}
		return count
	}()
	for range unavailableCount {
		self.note("", PlatformAuthOutcomeUnavailable)
	}
}

// Marks conn checked at its dial, so its answers are not judged again.
func (self *PlatformAuthPolicy) markHttpConnectionChecked(conn net.Conn) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.followHttpConnectionWithLock(platformAuthHttpConnectionKey(conn), &platformAuthHttpConnection{done: true})
}

// The api's tls dial. A refusing client's new connection to a checked host is
// dialed with http/1.1 alone (h1DialTls) and proves itself before net/http
// sends a byte on it. Any other dial is httpDialTls's.
func (self *PlatformAuthPolicy) wrapHttpDialTls(httpDialTls DialTlsContextFunction, h1DialTls DialTlsContextFunction) DialTlsContextFunction {
	if self == nil || httpDialTls == nil || h1DialTls == nil {
		return httpDialTls
	}
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		serverName, _, err := net.SplitHostPort(address)
		if err != nil {
			return httpDialTls(ctx, network, address)
		}
		service, ok := self.service(serverName)
		if !ok || !self.refuses() {
			return httpDialTls(ctx, network, address)
		}
		conn, err := h1DialTls(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if err := self.preRequest(ctx, serverName, service, conn); err != nil {
			conn.Close()
			return nil, err
		}
		self.markHttpConnectionChecked(conn)
		return conn, nil
	}
}

// A connect dial's tls connection for a refusing client: checked by a
// pre-request before the upgrade that carries the credential. Any other
// connection is returned as is.
func (self *PlatformAuthPolicy) checkH1Dial(ctx context.Context, address string, conn net.Conn) (net.Conn, error) {
	if self == nil {
		return conn, nil
	}
	serverName, _, err := net.SplitHostPort(address)
	if err != nil {
		return conn, nil
	}
	service, ok := self.service(serverName)
	if !ok || !self.refuses() {
		return conn, nil
	}
	if err := self.preRequest(ctx, serverName, service, conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// Asks for a proof on a new tcp connection before anything else is sent on
// it: GET PlatformAuthPath over http/1.1, with the report, the whole answer
// read, and its proof checked against the connection. The connection is left
// at a request boundary for the next request. An i/o failure fails the dial
// and counts nothing; an answer without a proof counts unavailable.
func (self *PlatformAuthPolicy) preRequest(ctx context.Context, serverName string, service string, conn net.Conn) error {
	deadline := time.Now().Add(self.settings.PreRequestTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		conn.SetDeadline(time.Unix(1, 0))
	})
	defer stop()
	report := self.takeReport()
	request := &http.Request{
		Method:     http.MethodGet,
		URL:        &url.URL{Scheme: "https", Host: serverName, Path: PlatformAuthPath},
		Host:       serverName,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{},
	}
	request.Header.Set(PlatformAuthRequestHeader, self.requestHeaderValue())
	if reportValue := formatPlatformAuthReport(report); reportValue != "" {
		request.Header.Set(PlatformAuthReportHeader, reportValue)
	}
	if err := request.Write(conn); err != nil {
		self.returnReport(report)
		return err
	}
	reader := bufio.NewReader(io.LimitReader(conn, platformAuthMaxAnswerBytes))
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if err != nil {
		return err
	}
	if reader.Buffered() != 0 {
		// the server sent past its answer: nothing else may be on the
		// connection before the next request
		return errors.New("platform auth: bytes after the answer")
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
	return self.checkProofHeader(serverName, service, conn, response.Header.Get(PlatformAuthProofHeader))
}

// One connect H1 dial's check in log mode: the upgrade asks, the 101 proves.
type platformAuthH1Check struct {
	policy     *PlatformAuthPolicy
	serverName string
	service    string
}

// The check of a connect H1 dial to platformUrl, nil when the policy does not
// check the host or checks it before the upgrade (refusing).
func (self *PlatformAuthPolicy) h1Check(platformUrl string) *platformAuthH1Check {
	if self == nil {
		return nil
	}
	serverName, err := connectHost(platformUrl)
	if err != nil {
		return nil
	}
	service, ok := self.service(serverName)
	if !ok || self.refuses() {
		return nil
	}
	return &platformAuthH1Check{
		policy:     self,
		serverName: serverName,
		service:    service,
	}
}

// One attempt's upgrade header: header with the ask and the report added, a
// copy. The report is taken here, per attempt.
func (self *platformAuthH1Check) attemptHeader(header http.Header) (http.Header, map[string]uint32) {
	if self == nil {
		return header, nil
	}
	attemptHeader := header.Clone()
	if attemptHeader == nil {
		attemptHeader = http.Header{}
	}
	attemptHeader.Set(PlatformAuthRequestHeader, self.policy.requestHeaderValue())
	report := self.policy.takeReport()
	if reportValue := formatPlatformAuthReport(report); reportValue != "" {
		attemptHeader.Set(PlatformAuthReportHeader, reportValue)
	}
	return attemptHeader, report
}

// Puts back the report of an attempt whose upgrade was never answered.
func (self *platformAuthH1Check) attemptFailed(report map[string]uint32) {
	if self == nil || len(report) == 0 {
		return
	}
	self.policy.returnReport(report)
}

// Checks a 101's proof against the upgraded connection. Log mode: the
// outcome is counted, never refused.
func (self *platformAuthH1Check) observe(conn net.Conn, proofValue string) {
	if self == nil || conn == nil {
		return
	}
	self.policy.checkProofHeader(self.serverName, self.service, conn, proofValue)
}

// Whether a failed upgrade was answered (the platform read the request): a
// status in place of the 101.
func httpUpgradeAnswered(err error) bool {
	for _, cause := range flattenHttpRequestCauses(err) {
		if upgradeErr, ok := cause.err.(*HTTPUpgradeError); ok && upgradeErr != nil && upgradeErr.StatusCode != 0 {
			return true
		}
	}
	return errors.Is(err, websocket.ErrBadHandshake)
}

// A QUIC connection's check: the client opens a stream with its request and
// reads the server's proof from a stream the server opens. In log mode it
// runs beside the auth and returns nil at once; refusing, it runs before the
// auth and returns the refusal. Nil when the policy does not check the host.
// clientInfo labels the report the request carries (ClientInfo.Json).
func (self *PlatformAuthPolicy) checkQuic(ctx context.Context, serverName string, conn *quic.Conn, clientInfo string) error {
	if self == nil {
		return nil
	}
	service, ok := self.service(serverName)
	if !ok {
		return nil
	}
	if self.refuses() {
		return self.runQuicCheck(ctx, serverName, service, conn, clientInfo)
	}
	go func() {
		defer func() {
			// a check must never take the client down
			recover()
		}()
		checkCtx, cancel := context.WithTimeout(conn.Context(), self.settings.QuicProofTimeout)
		defer cancel()
		self.runQuicCheck(checkCtx, serverName, service, conn, clientInfo)
	}()
	return nil
}

// The QUIC check itself. A connection that ends, or a ctx that ends because
// the connection is gone, counts nothing: it says nothing about the server.
func (self *PlatformAuthPolicy) runQuicCheck(ctx context.Context, serverName string, service string, conn *quic.Conn, clientInfo string) error {
	select {
	case <-conn.HandshakeComplete():
	case <-conn.Context().Done():
		return context.Cause(conn.Context())
	case <-ctx.Done():
		return ctx.Err()
	}
	exporter, err := platformAuthQuicExporter(conn)
	if err != nil {
		return self.note(serverName, PlatformAuthOutcomeExporterUnavailable)
	}
	report := self.takeReport()
	if protocol.PlatformAuthRequestMaxClientInfoSize < len(clientInfo) {
		clientInfo = ""
	}
	encodedRequest, err := (&protocol.PlatformAuthRequest{
		HeldCertificateHashPrefixes: self.heldCertificateHashPrefixes(),
		Report:                      report,
		ClientInfo:                  []byte(clientInfo),
	}).Encode()
	if err != nil {
		self.returnReport(report)
		return err
	}
	requestStream, err := conn.OpenUniStream()
	if err != nil {
		self.returnReport(report)
		if conn.Context().Err() != nil {
			return err
		}
		return self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
	if deadline, ok := ctx.Deadline(); ok {
		requestStream.SetWriteDeadline(deadline)
	}
	if _, err := requestStream.Write(encodedRequest); err != nil {
		self.returnReport(report)
		return err
	}
	requestStream.Close()

	answerCtx, cancel := context.WithTimeout(ctx, self.settings.QuicProofTimeout)
	defer cancel()
	answerStream, err := conn.AcceptUniStream(answerCtx)
	if err != nil {
		if conn.Context().Err() != nil || errors.Is(ctx.Err(), context.Canceled) {
			return err
		}
		// no answer in time from a live connection: an older server
		return self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
	if deadline, ok := answerCtx.Deadline(); ok {
		answerStream.SetReadDeadline(deadline)
	}
	answer, err := io.ReadAll(io.LimitReader(answerStream, protocol.PlatformAuthProofMaxSize+256))
	if err != nil {
		if conn.Context().Err() != nil {
			return err
		}
		return self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
	status, proof, err := protocol.ParsePlatformAuthResponse(answer)
	if err != nil {
		return self.note(serverName, protocol.PlatformAuthErrorReason(err))
	}
	if status != protocol.PlatformAuthResponseStatusProof {
		return self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
	return self.note(serverName, self.verify(service, exporter, proof))
}
