package extender

import (
	"context"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/v2026"
)

// The udp 53 forwarder (EXTENDER.md A6).
//
// The dns carrier is the packet translation on udp 53, and every query that
// does not follow the translation reaches this forwarder instead. It resolves
// the question over the extender's own DoH cache and answers on the same
// socket, so a prober that points a resolver at the extender gets realistic
// answers rather than silence, exactly as the reverse proxy answers a plain
// https prober.
//
// The forwarder never recurses on its own and never becomes an open resolver
// worth abusing: one in-flight query per source address, a per-source rate with
// a burst, a total rate, a bounded pool of workers and a bounded answer. A
// query over any of those bounds is dropped without an answer, which is what a
// rate-limited resolver looks like from outside. An answer over what its query
// takes, or over DnsMaxResponseByteCount, is truncated.
//
// Nothing here may block the translation's read loop, which is the one
// goroutine that drains the socket for the carrier as well. The handler
// therefore does only the admission accounting and a non-blocking handoff; a
// full pool drops the query.
//
// The type is safe for concurrent use.

// Sources whose limiter state is kept. Over this, states that are neither in
// flight nor rate limited are dropped, which is what a missing state means.
const extenderDnsMaxSourceCount = 4096

// The udp payload every DNS client takes: the bound of an answer to a query
// without an OPT record (RFC 1035 §4.2.1), and the least an OPT record can
// advertise, a smaller size counting as this one (RFC 6891 §6.2.3).
const extenderDnsMinUdpPayloadByteCount = 512

// One admitted query on its way to a worker.
type extenderDnsQuery struct {
	queryBytes []byte
	addr       net.Addr
	source     string
}

// The limiter state of one source address.
type extenderDnsSource struct {
	bucket   tokenBucket
	inFlight bool
}

type extenderDnsForwarder struct {
	server     *ExtenderServer
	packetConn net.PacketConn
	queries    chan *extenderDnsQuery

	// the life of this forwarder, which is its carrier's: a carrier that is
	// rebuilt builds a new forwarder, so these end with close, not the server
	ctx     context.Context
	cancel  context.CancelFunc
	workers sync.WaitGroup

	stateLock    sync.Mutex
	totalBucket  tokenBucket
	sourceStates map[string]*extenderDnsSource

	dohOnce  sync.Once
	dohCache *connect.DohCache
}

// Builds the forwarder of one udp 53 socket and starts its workers. The socket
// is owned by the carrier; the forwarder only answers on it.
func newExtenderDnsForwarder(server *ExtenderServer, packetConn net.PacketConn) *extenderDnsForwarder {
	workerCount := max(1, server.settings.DnsForwardWorkerCount)
	cancelCtx, cancel := context.WithCancel(server.ctx)
	self := &extenderDnsForwarder{
		server:       server,
		packetConn:   packetConn,
		queries:      make(chan *extenderDnsQuery, workerCount),
		ctx:          cancelCtx,
		cancel:       cancel,
		sourceStates: map[string]*extenderDnsSource{},
	}
	for range workerCount {
		if !server.beginWorker() {
			break
		}
		self.workers.Add(1)
		go func() {
			defer self.workers.Done()
			defer server.endWorker()
			connect.HandleError(func() {
				self.run()
			})
		}()
	}
	return self
}

// One worker, which owns a query until its answer is written. The source's
// in-flight slot is released once the answer is ready, before it is written:
// a client that asks again as soon as it reads an answer, as a stub resolver
// asks AAAA after A, is never refused as still in flight (A6).
func (self *extenderDnsForwarder) run() {
	for {
		select {
		case <-self.ctx.Done():
			return
		case query := <-self.queries:
			// a query's failure costs its own answer, not the worker
			self.server.containConnection(func() {
				if answerBytes := self.resolveQuery(query); answerBytes != nil {
					self.writeAnswer(query, answerBytes)
				}
			})
		}
	}
}

// handleQuery is the packet translation hook. It runs on the decoder's read
// loop, so it only admits the query and hands it on (A6).
func (self *extenderDnsForwarder) handleQuery(queryBytes []byte, addr net.Addr) {
	source := connectionSourceAddress(remoteAddressString(addr))
	if err := self.admit(source, time.Now()); err != nil {
		self.server.reportError(ExtenderErrorStageDnsLimit, err)
		return
	}
	query := &extenderDnsQuery{
		queryBytes: queryBytes,
		addr:       addr,
		source:     source,
	}
	select {
	case self.queries <- query:
	default:
		// every worker is busy; a dropped query is what a loaded resolver does
		self.release(source)
		self.server.reportError(ExtenderErrorStageDnsLimit, extenderFixedError("the dns forward workers are busy"))
	}
}

// Admits one query against the in-flight rule and both rate limits, taking the
// source's in-flight slot on success (A6).
func (self *extenderDnsForwarder) admit(source string, now time.Time) error {
	settings := self.server.settings
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	sourceState, ok := self.sourceStates[source]
	if !ok {
		sourceState = &extenderDnsSource{}
		self.sourceStates[source] = sourceState
	}
	if sourceState.inFlight {
		return extenderFixedError("the source already has a query in flight")
	}
	// both buckets are refilled before either is taken, so a query refused by
	// one does not spend the other's token
	sourceAvailable := sourceState.bucket.refill(
		now,
		settings.DnsMaxQueryRatePerSource,
		float64(settings.DnsMaxQueryBurstPerSource),
	)
	totalAvailable := self.totalBucket.refill(
		now,
		settings.DnsMaxQueryRate,
		float64(settings.DnsMaxQueryBurst),
	)
	if !sourceAvailable {
		self.pruneSourceStatesWithLock(now)
		return extenderFixedError("the source is over its query rate")
	}
	if !totalAvailable {
		self.pruneSourceStatesWithLock(now)
		return extenderFixedError("the extender is over its query rate")
	}
	sourceState.bucket.take()
	self.totalBucket.take()
	sourceState.inFlight = true
	self.pruneSourceStatesWithLock(now)
	return nil
}

// Releases the in-flight slot of a source once its answer is written.
func (self *extenderDnsForwarder) release(source string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if sourceState, ok := self.sourceStates[source]; ok {
		sourceState.inFlight = false
	}
}

// Drops the states that carry nothing: a source that is neither in flight nor
// short of tokens is indistinguishable from one that has never been seen, so a
// flood of addresses cannot grow the map without bound.
func (self *extenderDnsForwarder) pruneSourceStatesWithLock(now time.Time) {
	if len(self.sourceStates) <= extenderDnsMaxSourceCount {
		return
	}
	settings := self.server.settings
	burst := float64(settings.DnsMaxQueryBurstPerSource)
	for source, sourceState := range self.sourceStates {
		if sourceState.inFlight {
			continue
		}
		sourceState.bucket.refill(now, settings.DnsMaxQueryRatePerSource, burst)
		if burst <= sourceState.bucket.tokens || settings.DnsMaxQueryRatePerSource <= 0 {
			delete(self.sourceStates, source)
		}
	}
}

// Resolves one admitted query into its answer, or nil when it gets none, and
// releases the source's in-flight slot on return, a panic included.
func (self *extenderDnsForwarder) resolveQuery(query *extenderDnsQuery) []byte {
	defer self.release(query.source)

	var parser dnsmessage.Parser
	header, err := parser.Start(query.queryBytes)
	if err != nil {
		self.server.reportError("dns query", err)
		return nil
	}
	question, err := parser.Question()
	if err != nil {
		self.server.reportError("dns query", err)
		return nil
	}
	payloadByteCount, edns := connect.DnsQueryUdpPayloadByteCount(&parser)

	if question.Type == dnsmessage.TypeALL {
		// ANY is a reflection amplifier and answers nothing useful (A6)
		return self.statusAnswer(header, question, dnsmessage.RCodeRefused, false)
	}

	// the resolver asks with the name in lower case; the answer gets the
	// query's own case back below
	name := strings.TrimSuffix(question.Name.String(), ".")
	if name == "" {
		self.server.reportError("dns query", extenderFixedError("the query has no name"))
		return nil
	}

	forwardCtx := self.ctx
	var forwardCancel context.CancelFunc
	if 0 < self.server.settings.DnsForwardTimeout {
		forwardCtx, forwardCancel = context.WithTimeout(forwardCtx, self.server.settings.DnsForwardTimeout)
	} else {
		forwardCtx, forwardCancel = context.WithCancel(forwardCtx)
	}
	defer forwardCancel()

	responseBytes, ok := self.forward(forwardCtx, question.Type, name)
	if !ok || len(responseBytes) < 2 {
		// a resolver that did not answer is silence here too; the client
		// retries or moves to another resolver
		self.server.reportError("dns query", extenderFixedError("the query did not resolve"))
		return nil
	}
	// the upstream answer carries the id and the lower case name of the query
	// the cache made, and an OPT record, since every DoH query asks with one.
	// A resolver echoes the query's id and exact name (a 0x20 client checks
	// the case) and answers a query without OPT without one (RFC 6891 §7);
	// anything else would mark the forwarder as not a resolver (A6). An answer
	// to another question is not forwarded.
	answerBytes, ok := connect.DnsResponseForQuery(responseBytes, header.ID, question, edns)
	if !ok {
		self.server.reportError("dns query", extenderFixedError("the answer is not for the query"))
		return nil
	}

	maxByteCount := max(extenderDnsMinUdpPayloadByteCount, payloadByteCount)
	if settingByteCount := self.server.settings.DnsMaxResponseByteCount; 0 < settingByteCount {
		maxByteCount = min(maxByteCount, settingByteCount)
	}
	if maxByteCount < len(answerBytes) {
		// over what the datagram may carry: answer the header with TC set and
		// no sections, which is what tells the client to ask again over tcp
		return self.statusAnswer(header, question, dnsmessage.RCodeSuccess, true)
	}

	return answerBytes
}

// The answer of one query with a status and no sections, or nil when it cannot
// be built: the ANY refusal and the truncation of an oversized answer (A6).
func (self *extenderDnsForwarder) statusAnswer(
	header dnsmessage.Header,
	question dnsmessage.Question,
	rcode dnsmessage.RCode,
	truncated bool,
) []byte {
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 header.ID,
		Response:           true,
		OpCode:             header.OpCode,
		Truncated:          truncated,
		RecursionDesired:   header.RecursionDesired,
		RecursionAvailable: true,
		RCode:              rcode,
	})
	builder.EnableCompression()
	if err := builder.StartQuestions(); err != nil {
		self.server.reportError("dns answer", err)
		return nil
	}
	if err := builder.Question(question); err != nil {
		self.server.reportError("dns answer", err)
		return nil
	}
	answerBytes, err := builder.Finish()
	if err != nil {
		self.server.reportError("dns answer", err)
		return nil
	}
	return answerBytes
}

// Writes one answer on the carrier socket, which the translation reads from
// and writes to concurrently.
func (self *extenderDnsForwarder) writeAnswer(query *extenderDnsQuery, answerBytes []byte) {
	if _, err := self.packetConn.WriteTo(answerBytes, query.addr); err != nil {
		self.server.reportError("dns answer", err)
	}
}

// The resolver of one question: the configured forward, or this extender's own
// DoH cache built on first use (A6).
func (self *extenderDnsForwarder) forward(
	ctx context.Context,
	qType dnsmessage.Type,
	name string,
) ([]byte, bool) {
	if forward := self.server.settings.DnsForward; forward != nil {
		return forward(ctx, qType, name)
	}
	self.dohOnce.Do(func() {
		dohSettings := self.server.settings.DohSettings
		if dohSettings == nil {
			dohSettings = connect.DefaultDohSettings()
		}
		self.dohCache = connect.NewDohCache(dohSettings)
	})
	if self.dohCache == nil {
		return nil, false
	}
	return self.dohCache.Forward(ctx, qType, name)
}

// Ends the workers and releases the forwarder's own resolver. Joined, because a
// carrier that is rebuilt must not leave its workers behind, and a worker may be
// using the resolver until it has returned.
func (self *extenderDnsForwarder) close() {
	self.cancel()
	self.workers.Wait()
	self.dohOnce.Do(func() {})
	if self.dohCache != nil {
		self.dohCache.Close()
	}
}

// tokenBucket admits at a fixed rate up to a burst, refilling from the time it
// was last used rather than on a tick, so an idle source costs nothing while it
// is idle. A rate or burst of zero or less disables the bucket.
type tokenBucket struct {
	tokens     float64
	updateTime time.Time
}

// refill adds the tokens earned since the last refill and reports whether one
// is available now. A disabled bucket is always available.
func (self *tokenBucket) refill(now time.Time, ratePerSecond float64, burst float64) bool {
	if ratePerSecond <= 0 || burst <= 0 {
		return true
	}
	if self.updateTime.IsZero() {
		self.tokens = burst
	} else if elapsed := now.Sub(self.updateTime); 0 < elapsed {
		self.tokens = min(burst, self.tokens+elapsed.Seconds()*ratePerSecond)
	}
	self.updateTime = now
	return 1 <= self.tokens
}

// take consumes the token a refill reported. A disabled bucket holds none, so
// this is its no-op.
func (self *tokenBucket) take() {
	if 1 <= self.tokens {
		self.tokens -= 1
	}
}
