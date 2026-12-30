package connect

// The mux's record of the dns lookups it answers, for a device's on-device
// lookup window (sdk DeviceLocal.GetDnsLookups and DnsLookupViewController).
//
// Every client query the mux claims ends in at most one DnsLookup: answered
// with records, with no records, with a block, with a failure code, or given
// up on with no response at all. A lookup is recorded when its response
// reaches the client, or when its question's resolution gives up, so a query
// that joined an in-flight question is recorded once, with its own latency,
// when the shared answer reaches it. A client retransmit of an attached query
// is no new lookup, and a query dropped at the in-flight caps is not recorded:
// the client retries, and the retry is.
//
// The log mirrors the block action collector (ip_block_action.go): lookups
// collect for one epoch (DnsUpgradeSettings.LookupEpoch) and reach the
// callbacks as one batch, at most LookupEpochMaxCount per epoch; more are
// dropped and counted. Nothing is recorded while no callback is registered,
// so a mux whose owner does not ask (a proxy, a server) pays one atomic load
// per query. The flush worker parks while nothing is pending, so an idle mux
// wakes nothing. A forwarded response is summarized by the flush worker, off
// the packet path.
//
// A lookup is plain memory handed to the owner's callbacks. The mux never
// logs, stores or sends a lookup anywhere else: the names a device resolves
// are exactly what this record must not leak.

import (
	"context"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The sources that answer a lookup (DnsLookup.Source).
const (
	// The mux's resolver through the tunnel: the owner's selected resolver,
	// such as a third-party preset, the user's own servers or URnetwork's
	// default dns (DnsUpgradeSettings.Resolver).
	DnsLookupSourceResolver = "resolver"
	// URnetwork's default dns through the tunnel while the resolver is
	// failing (DnsUpgradeSettings.Failover).
	DnsLookupSourceFailover = "failover"
	// The host network's resolver, racing while the tunnel forms
	// (DnsUpgradeSettings.Fallback, "Fast DNS on connect").
	DnsLookupSourceFallback = "fallback"
	// URnetwork's ad and tracker blocker (UpgradeMux.SetBlocker).
	DnsLookupSourceBlocker = "blocker"
	// The mux itself: the locally served resolver.arpa zone, and an empty
	// AAAA while no exit can carry ipv6.
	DnsLookupSourceLocal = "local"
	// The device's own resolver, outside the tunnel, for a name a split
	// tunnel bypass decides (UpgradeMux.SetSplitBypass).
	DnsLookupSourceNative = "native"
)

// One client dns query and its result. A lookup is immutable once handed to a
// callback, which may keep it; the batch slice is the callback's for the call
// only.
type DnsLookup struct {
	// When the response reached the client, or when the mux gave up. Lookups
	// reach the callbacks in this order, read from the monotonic clock.
	Time time.Time
	// The question's name, lower case, without the trailing dot.
	Name string
	Type dnsmessage.Type
	// A response reached the client. False when the resolution gave up with
	// none: the client times out and retries.
	Answered bool
	// The response code the client got, when Answered. An address question
	// whose name has no records, or does not exist, gets an empty NOERROR.
	Rcode dnsmessage.RCode
	// The response did not fit UDP/53, or the servers truncated theirs, and it
	// went out with TC, so the client retries over TCP, and the retry is its
	// own lookup.
	Truncated bool
	// The addresses the client got: the A and AAAA records, a block's 0.0.0.0
	// or :: included, and the hint addresses of an SVCB or HTTPS answer.
	Addrs []netip.Addr
	// The records in the response's answer section.
	AnswerCount int
	// Who answered (DnsLookupSource*), empty when nothing did: a failure
	// code the mux sent, or no response.
	Source string
	// The host of the DoH server that answered, when one did now: empty for
	// a cached or stale answer, plain dns, and every other source. Only the
	// host: a personal configuration id in the url's path never reaches the
	// lookup (ADBLOCK3RD D1).
	Server string
	// The answer came from the source's cache, with no network resolution.
	Cached bool
	// A retained answer served stale (RFC 8767), because no fresh one came in
	// time.
	Stale bool
	// The response is a block: URnetwork's blocker answered
	// (DnsLookupSourceBlocker), or the resolver answered with a sink address
	// (0.0.0.0, ::) or an NXDOMAIN carrying a block's extended dns error
	// (ADBLOCK3RD B4, B9).
	Blocked bool
	// From the query's arrival at the mux to Time.
	Latency time.Duration

	// when the query reached the mux; zero when unknown
	arrivalTime time.Time
	// the DoH url that answered, reduced to its host (Server) by the flush
	serverUrl string
	// a forwarded response, summarized into the fields above by the flush
	response []byte
}

// The record type's mnemonic: A, AAAA, HTTPS, and TYPE<n> (RFC 3597) for a
// type without one.
func (self *DnsLookup) TypeName() string {
	name := self.Type.String()
	if strings.HasPrefix(name, "Type") {
		return strings.TrimPrefix(name, "Type")
	}
	return "TYPE" + strconv.Itoa(int(self.Type))
}

// The response code's mnemonic (RFC 1035, RFC 6895): NOERROR, NXDOMAIN,
// SERVFAIL and so on, RCODE<n> for a code without one, and empty when no
// response reached the client.
func (self *DnsLookup) RcodeName() string {
	if !self.Answered {
		return ""
	}
	switch self.Rcode {
	case dnsmessage.RCodeSuccess:
		return "NOERROR"
	case dnsmessage.RCodeFormatError:
		return "FORMERR"
	case dnsmessage.RCodeServerFailure:
		return "SERVFAIL"
	case dnsmessage.RCodeNameError:
		return "NXDOMAIN"
	case dnsmessage.RCodeNotImplemented:
		return "NOTIMP"
	case dnsmessage.RCodeRefused:
		return "REFUSED"
	default:
		return "RCODE" + strconv.Itoa(int(self.Rcode))
	}
}

// summarize fills a forwarded lookup's result from its response (the response
// code, the answer count, the A and AAAA records and the SVCB and HTTPS
// hints, and whether it is a block), reduces the answering DoH url to its
// host, and lets go of both. A response that does not parse keeps the fields
// the delivery set.
func (self *DnsLookup) summarize() {
	if self.serverUrl != "" {
		if u, err := url.Parse(self.serverUrl); err == nil {
			self.Server = strings.ToLower(u.Hostname())
		}
		self.serverUrl = ""
	}
	response := self.response
	self.response = nil
	if response == nil {
		return
	}
	var p dnsmessage.Parser
	header, err := p.Start(response)
	if err != nil {
		return
	}
	self.Rcode = header.RCode
	if err := p.SkipAllQuestions(); err != nil {
		return
	}
	// a fresh slice: the delivery shares nothing with the other lookups of
	// its question here
	var addrs []netip.Addr
	answerCount := 0
	for {
		answerHeader, err := p.AnswerHeader()
		if err != nil {
			break
		}
		answerCount += 1
		switch answerHeader.Type {
		case dnsmessage.TypeA:
			body, err := p.AResource()
			if err != nil {
				return
			}
			addrs = append(addrs, netip.AddrFrom4(body.A))
		case dnsmessage.TypeAAAA:
			body, err := p.AAAAResource()
			if err != nil {
				return
			}
			addrs = append(addrs, netip.AddrFrom16(body.AAAA))
		default:
			if err := p.SkipAnswer(); err != nil {
				return
			}
		}
	}
	self.AnswerCount = answerCount
	self.Addrs = append(addrs, parseHttpsHints(response)...)
	self.Blocked = self.Blocked || dnsResponseBlockAnswer(response)
}

// The callback for the lookups one epoch collected, oldest first (see
// dnsLookupLog).
type DnsLookupFunction func(dnsLookups []*DnsLookup)

// Who answered a delivery, for the lookups it records (DnsLookupSource*): the
// DoH url that answered when one did now, and whether the answer came from the
// cache or was served stale.
type dnsAnswerOrigin struct {
	source    string
	serverUrl string
	cached    bool
	stale     bool
}

// The lookups of one mux, collected per epoch for the callbacks. Safe for
// concurrent use.
type dnsLookupLog struct {
	ctx context.Context
	// the live epoch and per-epoch cap (DnsUpgradeSettings.LookupEpoch,
	// LookupEpochMaxCount)
	limits func() (time.Duration, int)
	log    Logger

	callbacks     *CallbackList[DnsLookupFunction]
	callbackCount atomic.Int64

	stateLock sync.Mutex
	// oldest first
	pendingLookups []*DnsLookup
	// lookups dropped at the cap this epoch, reported by the flush so the
	// under-reporting is visible rather than silent
	droppedCount int
	// a lookup pending after none was wakes the parked flush worker
	wake chan struct{}
}

func newDnsLookupLog(ctx context.Context, limits func() (time.Duration, int), log Logger) *dnsLookupLog {
	self := &dnsLookupLog{
		ctx:       ctx,
		limits:    limits,
		log:       loggerOrDefault(log),
		callbacks: NewCallbackList[DnsLookupFunction](),
		wake:      make(chan struct{}, 1),
	}
	go HandleError(self.run)
	return self
}

// Whether any callback wants lookups: one atomic load, the whole cost of the
// log for an owner that does not ask.
func (self *dnsLookupLog) enabled() bool {
	return 0 < self.callbackCount.Load()
}

func (self *dnsLookupLog) addCallback(callback DnsLookupFunction) func() {
	callbackId := self.callbacks.Add(callback)
	self.callbackCount.Add(1)
	var removed atomic.Bool
	return func() {
		if removed.CompareAndSwap(false, true) {
			self.callbacks.Remove(callbackId)
			self.callbackCount.Add(-1)
		}
	}
}

// add stamps the lookup's Time and Latency and queues it for the next flush.
// The time is read under the lock, so the queue order is the time order.
func (self *dnsLookupLog) add(lookup *DnsLookup) {
	_, maxCount := self.limits()
	if maxCount <= 0 {
		return
	}
	wake := false
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if maxCount <= len(self.pendingLookups) {
			self.droppedCount += 1
			return
		}
		lookup.Time = time.Now()
		if !lookup.arrivalTime.IsZero() {
			lookup.Latency = max(lookup.Time.Sub(lookup.arrivalTime), 0)
		}
		wake = len(self.pendingLookups) == 0
		self.pendingLookups = append(self.pendingLookups, lookup)
	}()
	if wake {
		select {
		case self.wake <- struct{}{}:
		default:
		}
	}
}

// run hands the pending lookups to the callbacks one epoch after the first of
// them was queued, and parks while none is pending. The wake fires only when
// the queue turns non-empty, and the flush takes the whole queue, so a lookup
// queued after the flush wakes the next round and none is handed over twice.
func (self *dnsLookupLog) run() {
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-self.wake:
		}
		if epoch, _ := self.limits(); 0 < epoch {
			select {
			case <-self.ctx.Done():
				return
			case <-time.After(epoch):
			}
		}
		self.flush()
	}
}

// flush takes the queue, summarizes the forwarded responses, and hands the
// batch to every callback.
func (self *dnsLookupLog) flush() {
	var lookups []*DnsLookup
	droppedCount := 0
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		lookups = self.pendingLookups
		self.pendingLookups = nil
		droppedCount = self.droppedCount
		self.droppedCount = 0
	}()
	if 0 < droppedCount {
		_, maxCount := self.limits()
		self.log.Warningf(
			"[dns]dropped %d lookups at the %d per-epoch cap; the lookup window under-reports this epoch\n",
			droppedCount,
			maxCount,
		)
	}
	if len(lookups) == 0 {
		return
	}
	for _, lookup := range lookups {
		lookup.summarize()
	}
	for _, callback := range self.callbacks.Get() {
		HandleError(func() {
			callback(lookups)
		})
	}
}

// AddDnsLookupCallback registers a callback for the lookups the mux answers,
// handed over in one batch per DnsUpgradeSettings.LookupEpoch, oldest first.
// The mux records lookups only while a callback is registered, and the
// lookups pending when the last callback is removed are dropped. Returns the
// removal, which is safe to call more than once.
func (self *UpgradeMux) AddDnsLookupCallback(callback DnsLookupFunction) func() {
	return self.dnsLookups.addCallback(callback)
}

// The live lookup epoch and per-epoch cap (dnsLookupLog.limits).
func (self *UpgradeMux) dnsLookupLimits() (time.Duration, int) {
	if settings := self.settings.Load(); settings != nil && settings.Dns != nil {
		return settings.Dns.LookupEpoch, settings.Dns.LookupEpochMaxCount
	}
	return 0, 0
}

// recordDnsLookup records the lookup of one client query the mux answered, or
// gave up on, as the caller filled it in; the log stamps its Time and Latency.
// Its Addrs may be shared with the other queries of the question, since no
// lookup writes them, and a forwarded response is summarized by the flush
// (DnsLookup.summarize). A no-op, with no allocation, while no owner asks for
// lookups.
func (self *UpgradeMux) recordDnsLookup(lookup DnsLookup) {
	if !self.dnsLookups.enabled() {
		return
	}
	// a copy taken only now, so the parameter itself never escapes
	recorded := lookup
	self.dnsLookups.add(&recorded)
}

// The source of an answer from the tunnel DoH cache in use
// (activeTunnelDohCache): the resolver's, or the failover's.
func dnsTunnelLookupSource(primary bool) string {
	if primary {
		return DnsLookupSourceResolver
	}
	return DnsLookupSourceFailover
}

// The origin of a forward's response from source: the DoH url that answered
// it now, or its cache, or a stale answer (dohForwardResult).
func dnsForwardOrigin(source string, result dohForwardResult) dnsAnswerOrigin {
	return dnsAnswerOrigin{
		source:    source,
		serverUrl: result.server,
		cached:    result.cached,
		stale:     result.stale,
	}
}

// The lookup of a query answered with a forwarded response, summarized by the
// flush (DnsLookup.summarize).
func dnsForwardedLookup(responder *dnsResponder, domain string, response []byte, blocked bool, origin dnsAnswerOrigin) DnsLookup {
	return DnsLookup{
		Name:        domain,
		Type:        responder.question.Type,
		Answered:    true,
		Source:      origin.source,
		Cached:      origin.cached,
		Stale:       origin.stale,
		Blocked:     blocked,
		arrivalTime: responder.arrivalTime,
		serverUrl:   origin.serverUrl,
		response:    response,
	}
}

// The lookup of a query whose resolution gave up with no response.
func dnsUnansweredLookup(responder *dnsResponder, domain string) DnsLookup {
	return DnsLookup{
		Name:        domain,
		Type:        responder.question.Type,
		arrivalTime: responder.arrivalTime,
	}
}

// The lookup of a query answered with the addresses addrs, on the address
// path: synthesized A or AAAA records, none for no records.
func dnsAddressLookup(responder *dnsResponder, domain string, addrs []netip.Addr, blocked bool, origin dnsAnswerOrigin) DnsLookup {
	return DnsLookup{
		Name:        domain,
		Type:        responder.question.Type,
		Answered:    true,
		Rcode:       dnsmessage.RCodeSuccess,
		Addrs:       addrs,
		AnswerCount: len(addrs),
		Source:      origin.source,
		Cached:      origin.cached,
		Stale:       origin.stale,
		Blocked:     blocked,
		arrivalTime: responder.arrivalTime,
		serverUrl:   origin.serverUrl,
	}
}
