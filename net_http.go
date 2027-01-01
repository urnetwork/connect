package connect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	// "golang.org/x/net/proxy"

	"maps"

	"github.com/gorilla/websocket"
)

// censorship-resistant strategies for making https connections
// this uses a random walk of best practices to obfuscate and double-encrypt https connections

// note the net_* files are migrated from net.IP/IPNet to netip.Addr/Prefix
// TODO generally the entire package should migrate over to these newer structs

type HttpPostRawFunction func(ctx context.Context, requestUrl string, requestBodyBytes []byte, byJwt string) ([]byte, error)
type HttpGetRawFunction func(ctx context.Context, requestUrl string, byJwt string) ([]byte, error)

var ErrHttpResponseBodyTooLarge = errors.New("http response body exceeds memory limit")

func DefaultClientStrategySettings() *ClientStrategySettings {
	settings := &ClientStrategySettings{
		ExposeServerIps:       true,
		ExposeServerHostNames: true,

		EnableNormal:    true,
		EnableResilient: true,

		ParallelBlockSize: 4,

		ApiRaceRouteMaxCount: 4,
		ApiRaceCopyMaxCount:  MemoryScaledCount(16, 4),
		ApiRaceStallTimeout:  time.Second,
		ApiRaceTurnTimeout:   6 * time.Second,

		ExpandExtenderProfileCount:   8,
		ReconnectTimeout:             15 * time.Second,
		MaxExtenderCount:             128,
		ExtenderMinimumWeight:        0.1,
		ExtenderDropTimeout:          5 * time.Minute,
		ExtenderInitialSampleTimeout: 2 * time.Second,

		DohSettings: DefaultDohSettings(),
		DnsTlds:     DefaultDnsTlds(),

		AltH3DialerPriority:       60,
		AltWhodisDialerPriority:   130,
		AltDialerMinimumWeight:    0.25,
		AltH3RaceStagger:          250 * time.Millisecond,
		AltWhodisRaceStagger:      1 * time.Second,
		AltWhodisRaceStallTimeout: 2 * time.Second,
		AltWhodisLateStart:        3 * time.Second,

		QuicUnansweredHandshakeCount:  4,
		QuicUnansweredProbeTimeout:    2 * time.Minute,
		QuicUnansweredProbeMaxTimeout: 30 * time.Minute,

		DnsTldSilenceTimeout:    1500 * time.Millisecond,
		DnsTldUnansweredTimeout: 10 * time.Minute,

		HelloRetryTimeout:     5 * time.Second,
		SerialRetryMinTimeout: 500 * time.Millisecond,
		SerialRetryMaxTimeout: 5 * time.Second,
		// API calls return JSON/control data rather than streamed payloads;
		// larger payloads must use an explicitly streaming transport
		MaxHttpResponseBodyBytes: 2 * 1024 * 1024,
		// reserved only from an owner's body ledger (see the fields)
		ResponseBodyReserveByteCount: 64 * 1024,
		ResponseBodyLedgerFraction:   0.5,
		// measured on the iOS settings (see the fields)
		ApiRequestMemoryByteCount:       64 * 1024,
		ApiRequestWaitingStackByteCount: 8 * 1024,
		ApiRequestWaitingHeapByteCount:  4 * 1024,
		ApiRequestCopyMemoryByteCount:   16 * 1024,
		ApiTlsHandshakeMemoryByteCount:  176 * 1024,
		// 32 requests at the iOS 1-MiB connect ledger (see the field)
		ApiRequestConcurrencyLedgerMultiple: 2,
		SmallApiAnswerByteCount:             8 * 1024,

		GetRetryCount:               1,
		GetRetryStatusCodes:         []int{http.StatusBadGateway, http.StatusServiceUnavailable},
		GetRetryMinTimeout:          100 * time.Millisecond,
		GetRetryMaxTimeout:          1000 * time.Millisecond,
		GetPreferredRouteHedgeDelay: time.Second,

		SilentRouteHedgeDelay:     time.Second,
		SilentRouteTimeout:        2 * time.Second,
		SilentRouteCopyHoldoff:    15 * time.Second,
		SilentRouteCopyMaxHoldoff: 4 * time.Minute,

		HttpRateLimitSettings: DefaultHttpRateLimitSettings(),

		MinNextConnectDelay: 100 * time.Millisecond,
		MaxNextConnectDelay: 1000 * time.Millisecond,

		ReconnectFastPathLimit:    4,
		ReconnectFastPathMaxDelay: 250 * time.Millisecond,
		KickReconnectLimit:        12,
		H3PathHold:                *DefaultH3PathHoldSettings(),
		StrategyScore:             *DefaultStrategyScoreSettings(),

		Http2SendPingTimeout: 10 * time.Second,
		Http2PingTimeout:     5 * time.Second,
		HttpMaxConnsPerHost:  2,

		ConnectSettings: *DefaultConnectSettings(),
	}
	// A configured process budget identifies an embedded/mobile client. Bound
	// the connection-resident HTTP/WebSocket working set there; an unset or
	// larger-than-reference budget leaves Go and gorilla defaults untouched
	// for desktop and server callers. Include the exact reference: Android's
	// 64-MiB process cap still needs explicit bounded HTTP/2 receive windows.
	if 0 < MemoryBudget() && MemoryBudget() <= referenceMemoryBudgetByteCount {
		settings.HttpReadBufferSize = MemoryScaledCount(4*1024, 2*1024)
		settings.HttpWriteBufferSize = MemoryScaledCount(4*1024, 2*1024)
		settings.WebSocketReadBufferSize = MemoryScaledCount(4*1024, 2*1024)
		settings.WebSocketWriteBufferSize = MemoryScaledCount(4*1024, 2*1024)
		settings.Http2MaxDecoderHeaderTableSize = MemoryScaledCount(4*1024, 2*1024)
		settings.Http2MaxEncoderHeaderTableSize = MemoryScaledCount(4*1024, 2*1024)
		// On iOS's 28-MiB target 448 KiB a connection and 224 KiB a stream.
		// While an owner's body share is set (SetResponseBodyBudget) each
		// stream's window is further at most the connection's over the
		// share's reads that can stop mid body and one more
		// (responseBodyWaitingReadCount): on iOS 448 KiB over 9, 49.8 KiB, so
		// eight stopped streams leave the overflow turn's holder its window.
		settings.Http2MaxReceiveBufferPerConnection = int(
			MemoryScaledByteCount(mib(1), kib(256)),
		)
		settings.Http2MaxReceiveBufferPerStream = int(
			MemoryScaledByteCount(kib(512), kib(128)),
		)
	}
	return settings
}

type ClientStrategySettings struct {
	// Log, when set, is used by the client strategy. nil resolves to
	// `DefaultLogger()`.
	Log Logger

	// expose consistent ips
	// if true, enables ech
	ExposeServerIps bool
	// expose server names
	// if true, enables non-ech
	// TODO set this to default false
	ExposeServerHostNames bool
	// note that extenders, vless and proxy are the only strategies that will be
	// enabled if `ExposeServerIps == false` and `ExposeServerNames == false`

	EnableNormal bool
	// tls frag, retransmit, tls frag + retransmit
	EnableResilient bool

	// for gets and ws connects
	ParallelBlockSize int

	// The bounds of an api request's race of its routes (net_http_api_race.go).
	// A carrier dial's race keeps ParallelBlockSize alone, since the dial
	// ledger charges its attempts.
	//
	// The most routes one api request is out on at once, its first attempt
	// and its copies, within ParallelBlockSize. Four, the block, at every
	// memory budget: what a burst holds is bounded by the copies
	// (ApiRaceCopyMaxCount), which the budget scales, so a narrower race
	// would save only what a few requests at once hold, at most five attempts
	// of about 40 KB, the connection included, at 32 MiB. And two, which 32
	// MiB once had, is too few: where one of five routes works, two routes at
	// once can have tried no more than two of them before two handshakes have
	// passed, so the median request took two handshakes at best, where four
	// at once take one (TestApiRaceHandshakeSweep). Non-positive leaves
	// ParallelBlockSize the bound.
	ApiRaceRouteMaxCount int
	// The most copies the strategy's api requests are out on together: every
	// attempt of a request beyond its first holds one of these slots while it
	// runs, and an attempt that would be a copy waits for a free slot. So N
	// api requests are out on at most N + this many routes, however many of
	// them race. Sixteen at a 64-MiB memory target and above, eight at 32
	// MiB, scaled from the target (MemoryScaledCount): 32 lookups on a cold
	// network on the iOS settings were 128 attempts at the platform, 3.1 to
	// 3.3 MB and 293 goroutines, and are 40 attempts, 1.5 to 1.8 MB and 117
	// goroutines, the TLS connections of the routes included. Non-positive
	// leaves the copies unbounded and turns the stall replacement
	// (ApiRaceStallTimeout) off, as before the bound.
	ApiRaceCopyMaxCount int
	// How long the newest attempt of an api race may go without writing its
	// request before its place goes to the next untried route, where it waits
	// behind the untried ones for another turn (ApiRaceTurnTimeout). The
	// request's other attempts keep their places, its oldest always: in a
	// GET's race that one is moved only to a route that has answered on the
	// network meanwhile. So a race whose places (ApiRaceRouteMaxCount) all
	// hold routes that drop its dials still reaches past them, one route a
	// stall, and a burst of GETs that waits for copies moves to the route that
	// answered, while a slow link keeps the attempts that will connect.
	// One second, the GET hedge's head start (GetPreferredRouteHedgeDelay),
	// the bound a request on a remembered route already has for a route that
	// went dark. Applies with the copy bound (ApiRaceCopyMaxCount) only.
	// Non-positive turns the replacement off.
	ApiRaceStallTimeout time.Duration
	// How long an attempt of an api race may go without writing its request
	// while a route that gave its place at the stall waits for another turn:
	// then the longest out gives its place to it. Six seconds, longer than
	// the handshakes of a slow or censored link (to 5 s), so that no attempt
	// ends before one, and short enough for another turn within
	// RequestTimeout (15 s): a race of four places gives its fifth route the
	// nine seconds left, and one that a burst leaves two places still gives
	// four of five routes a full turn. A route that had a full turn gets another
	// only in a free place. Applies with ApiRaceStallTimeout only.
	// Non-positive gives a route that waits again only a free place.
	ApiRaceTurnTimeout time.Duration

	// the number of new extender candidates to draw per expand
	ExpandExtenderProfileCount int
	ReconnectTimeout           time.Duration
	MaxExtenderCount           int
	// extender minimum weight
	ExtenderMinimumWeight float32
	// drop dialers that have not had a successful connect in this timeout
	ExtenderDropTimeout time.Duration
	// ExtenderConfigs installs exact extender endpoints before discovery.
	// Measurement fixtures use it for hermetic production extender paths. Nil
	// retains normal discovery and selection. The strategy copies each entry.
	ExtenderConfigs []*ExtenderConfig
	// Refuses extenders configured by hand whatever path they arrive by:
	// `ExtenderConfigs`, the custom extenders of `SetCustomExtenders`, and the
	// manual addresses of the directory that no signed record verifies (a
	// manual address is the one kind the directory offers unverified). The
	// strategy draws only the addresses a signed record verifies. A hosted
	// (cloud) device's strategy sets it, because an extender is dialed from
	// the host and a user must not choose what the host dials.
	DisableManualExtenders bool
	// VlessConfigs are VLESS servers the user named (vless.go), each an
	// additional persistent dialer that carries the strategy's connections
	// through its server. The strategy copies each entry, and
	// `SetVlessConfigs` replaces them on a running strategy. Empty is a
	// strategy without VLESS.
	VlessConfigs []*VlessConfig
	// Refuses VLESS whatever path the configurations arrive by: neither
	// `VlessConfigs` nor `SetVlessConfigs` adds a dialer. A hosted (cloud)
	// device's strategy sets it, because a VLESS server is dialed from the
	// host, which is not cloud safe.
	DisableVless bool
	// ExtenderDirectory is where discovered extenders come from (E1, E2). The
	// strategy draws candidates from it, reports every dial outcome back to
	// it, and drops the dialers of addresses it retires. Nil disables
	// discovery, which is what a direct or url-only strategy wants.
	ExtenderDirectory *ExtenderDirectory
	// ExtenderDirectoryReadOnly makes this strategy a reader of a directory
	// that another owner fills and judges: the directory one process shares
	// among strategies that each dial along a path of their own, such as the
	// sn miner's slots, each through its own proxy (sdk
	// NewNetworkSpaceWithUrlsOnExtenderHost). The strategy draws candidates
	// from the directory and honors its holds and limits, but none of its own
	// dial outcomes, failures, successes and limits alike, is written there,
	// since a failure through this strategy's path says nothing about the
	// owner's. It holds an address it failed to reach for itself instead, on
	// the directory's hold schedule (net_extender_strategy_evidence.go). The
	// live connections it carries still count as in use there, which is a
	// fact of the process. False is a strategy whose directory is its own.
	ExtenderDirectoryReadOnly bool
	// How long a cold start waits for the network client's first feed sample
	// before dialing without extenders (E4). The wait happens only while the
	// directory has nothing usable and a network client is still on its first
	// attempt.
	ExtenderInitialSampleTimeout time.Duration

	// ipFamily is the family pin of `NewDirectClientStrategy`, applied to the
	// strategy's own udp dials -- the alt carriers, which do not go through a
	// dial context. 0 is the family-agnostic strategy this has always been.
	// The stream dials are pinned through `DialContextSettings` instead.
	ipFamily int
	// pinnedExtenderIp is the extender pin of `newPinnedExtenderClientStrategy`
	// (EXTENDER.md K10): the strategy dials this address's extender dialers
	// and nothing else. The zero address is the ordinary strategy.
	pinnedExtenderIp netip.Addr

	// Nil outside package tests. Called once by the goroutine that closes the
	// strategy when its context ends, after that close and right before the
	// goroutine returns, so a test can hold it while Close goes on.
	contextCloseExitForTest func()
	// Nil outside package tests. Called by Close once the strategy is closed,
	// right before Close waits for that goroutine.
	contextCloseJoinForTest func()
	// Nil outside package tests. Called once by an alt connection's watch
	// (dialAltQuic) when it has closed its dial attempt, right before it
	// returns, so a test can hold it while Close goes on.
	altConnectionWatchExitForTest func()
	// Nil outside package tests. Called by Close once it has joined the
	// context goroutine, right before it waits for the alt connections'
	// watches.
	altConnectionWatchJoinForTest func()

	// AltUrl enables the two api alt dialers (L4). Only its host and explicit
	// port are read: the alt host decides where the packets go, while the
	// request's own host name stays the sni and the certificate is verified
	// against it as on any direct api dial. Empty disables both dialers, which
	// is every space that has no alt deployment. A port here pins both
	// carriers to it, which is what an in-process fixture wants.
	AltUrl string
	// The encoding tlds of the alt whodis dialer, in order: a dial takes the
	// first that did not go unanswered on this network
	// (transport_dns_tld.go). Empty takes DefaultDnsTlds. Alt's whodis decodes
	// both well-known tlds (DefaultDnsListenerTlds).
	DnsTlds [][]byte
	// The priorities of the two alt dialers among the strategy's (L4): alt h3
	// runs after the tcp dialers (0 to 50) and before the extender carriers
	// (100, 110, 120), at 60; alt whodis runs last, at 130, since it is the
	// slowest path and the one that looks least like ordinary traffic.
	AltH3DialerPriority     int
	AltWhodisDialerPriority int
	// The alt dialers' minimum weight, the same floor the resilient dialers
	// carry, 0.25: a path that is never chosen while direct tcp works must
	// still be tried often enough to learn that it works when tcp stops.
	AltDialerMinimumWeight float32
	// AltH3RaceStagger is the Happy Eyeballs delay between the candidate
	// addresses of the alt h3 dialer (raceAltQuicDial): the next candidate
	// launches when the attempts out have neither connected nor failed within
	// it. 250 ms, a few round trips of a QUIC handshake. A candidate the
	// budget cannot admit at the stagger ends the attempts out. Non-positive
	// launches every candidate the budget admits at once.
	AltH3RaceStagger time.Duration
	// AltWhodisRaceStagger is that delay for the alt whodis dialer, between 53
	// and 4053 and the families, whose handshake takes about 0.4 to 1 s
	// (quic_dial_race.go). One second, so a healthy handshake on 53 is done
	// before 4053 is tried. A candidate the budget cannot admit at the stagger
	// never ends an attempt that is hearing from alt. Non-positive launches
	// every candidate the budget admits at once.
	AltWhodisRaceStagger time.Duration
	// AltWhodisRaceStallTimeout is how long an alt whodis attempt may hear
	// nothing from alt before it gives up its claim to a candidate the budget
	// refused. Two seconds: a healthy handshake hears alt within a round trip
	// of its ClientHello and then every few paced responses. Non-positive
	// never ends an attempt for its silence: a refused candidate waits for an
	// attempt to fail.
	AltWhodisRaceStallTimeout time.Duration
	// AltWhodisLateStart is how long an api race waits for one of its other
	// dialers to connect before it starts the alt whodis dialer beside the
	// dialers still out (parallelEvalWithRouteHedge). Three seconds: a network
	// where the other dialers work connects well within it, so it never dials
	// whodis, and a network where only whodis works connects in about this
	// and one whodis handshake. A round whose other dialers have all failed
	// starts whodis at once. Non-positive starts it with the others.
	AltWhodisLateStart time.Duration

	// The QUIC handshakes of one path to the platform's ingress (a family, a
	// port, plain or dns) that may go unanswered in a row on one network, with
	// none answered between them, before the path is held: while another
	// carrier carries, the platform transports' h3 carriers and the alt
	// dialers start no carrier on it until a probe (quic_unanswered_hold.go). Four: about one round of a device's
	// transports' dials, so one lost handshake does not hold a path, while a
	// network that drops QUIC stops spending the carrier budget, which the tcp
	// and extender carriers need, within seconds. Non-positive never holds a
	// path.
	QuicUnansweredHandshakeCount int
	// How long a held path waits before one probe handshake is let through.
	// Two minutes: on a network that drops QUIC the carriers start rarely, and
	// a network that starts to pass QUIC without a network change still gets
	// it back within minutes. Non-positive lets the next probe start as soon
	// as the last one ends.
	QuicUnansweredProbeTimeout time.Duration
	// Caps the doubling of QuicUnansweredProbeTimeout per unanswered probe.
	// Thirty minutes: a network that drops QUIC all day costs two probe
	// handshakes an hour per path. At or below QuicUnansweredProbeTimeout the
	// wait does not grow.
	QuicUnansweredProbeMaxTimeout time.Duration

	// How long a connection of a dns carrier hears nothing before its close
	// counts its tld as unanswered (transport_dns_tld.go). A second and a half:
	// a peer's first packets take about a round trip, and the carriers' races
	// end an attempt that hears nothing two seconds after its launch
	// (H3DnsRaceStallTimeout, AltWhodisRaceStallTimeout,
	// ExtenderDnsRaceStallTimeout), which is before its connection, opened a
	// little later, is that old. A tld set back by a slower answer costs
	// nothing where the next one is decoded too.
	DnsTldSilenceTimeout time.Duration
	// How long a tld that went unanswered waits behind the others before a
	// dial takes it first again. Ten minutes: on a network that drops a tld's
	// queries, one dial in that time finds it still dropped, and the others
	// lose nothing; a network that starts to pass it without a network change
	// gets it back soon. Non-positive takes the first tld every time.
	DnsTldUnansweredTimeout time.Duration

	DohSettings *DohSettings
	// Refuses DoH servers other than the built-in ones, whatever path they
	// arrive by: the server lists of `DohSettings` and of
	// `SetInternalDohSettings` are replaced by the defaults'
	// (`DefaultDnsResolverSettings`), which drops the bootstrap DoH servers a
	// user names (`ControlDohSettings`). A hosted (cloud) device's strategy
	// sets it, because a DoH server is queried from the host.
	DisableCustomDohServers bool
	// InternalDohDomains are network-space domains whose exact host and
	// subdomains resolve through the strategy's direct DoH cache before a
	// control connection is dialed by raw IP. The request hostname remains
	// unchanged for HTTP Host, TLS SNI, and certificate verification.
	//
	// An explicit ConnectSettings.Resolver takes precedence and disables this
	// rule. This lets embedders and tests retain a resolver they installed.
	InternalDohDomains []string

	HelloRetryTimeout time.Duration

	// The pace at which an HttpSerial request (an api POST) is sent again
	// after a round of its attempts got no answer: each failed, such as on a
	// connection that a server, or a proxy or middlebox before it, closed or
	// reset without answering. A round sends the request on the routes that
	// delivered; when none answers, a parallel hello finds the routes that
	// do, and the next round sends the request again on them.
	//
	// The first resend goes out at once, as the hello finds a route: the
	// resend of a request written into a socket that had gone dark, or whose
	// answer was lost, which the request's idempotency key makes safe to
	// repeat (api_idempotency.go). Each later round starts no sooner than
	// this after the start of the round before it, doubled per round up to
	// SerialRetryMaxTimeout, so a round whose attempts already took as long
	// waits no more. Without it, a server that answers the hello and drops
	// the request was sent the request and a hello as fast as the client
	// could send them, over a thousand times a second, for the whole request
	// budget (CODESTYLE.md, "Load and recovery").
	//
	// Half a second: well above a round on a healthy path, a dial and a
	// round trip, and short against the request budget (RequestTimeout), so
	// a server that drops requests for a moment, as one restarting does, is
	// sent the request again soon after it answers again. The pace is
	// a strict floor without jitter (NewPacedReconnect), as the operation's
	// retries are (IdempotentOperationSettings), since what drives the
	// rounds is the far side's drops, which an attacker can make.
	// Non-positive sends every round at once.
	SerialRetryMinTimeout time.Duration
	// The longest pause between the starts of two rounds that send a request
	// again (SerialRetryMinTimeout). Five seconds, the hello's own retry
	// pause (HelloRetryTimeout): a server that keeps dropping a request is
	// sent it in at most seven rounds of a 15 s request budget, and one that
	// answers again is sent it within this. Less than SerialRetryMinTimeout
	// keeps every pause at SerialRetryMinTimeout.
	SerialRetryMaxTimeout time.Duration

	// MaxHttpResponseBodyBytes is the largest response body the strategy will
	// materialize in memory. Values <= 0 use the default
	// (DefaultClientStrategySettings) so a partial settings struct cannot
	// accidentally restore an unbounded io.ReadAll.
	MaxHttpResponseBodyBytes int64
	// What a read of a response body with no Content-Length reserves from the
	// owner's body ledger before it reads (SetResponseBodyBudget,
	// net_http_body_ledger.go); past it the read grows with reservations that
	// do not wait, and a growth the share refuses waits for the strategy's
	// overflow turn, which one read at a time holds to read on past the
	// share. 64 KiB: a page of JSON, past which a read may wait for the turn.
	// Non-positive reserves only the read's first buffer, 512 bytes.
	ResponseBodyReserveByteCount ByteCount
	// The share of the owner's body ledger (SetResponseBodyBudget) that the
	// strategy's API work is held in, the API share: the response bodies
	// being read are admitted against it, and its requests, the operations
	// that make them and their copies are counted in it
	// (net_http_api_memory.go). The rest stays for the ledger's other
	// holders, such as the owner's carrier dials, which always keep room. A
	// Content-Length past the share reserves the share, and the rest is
	// counted; a body of unknown length grows within it, and past it only
	// while it holds the strategy's overflow turn, one read at a time, so the
	// reads hold at most the share and one body (MaxHttpResponseBodyBytes)
	// past it. Its size is also the room of the exits' setups
	// (ApiMultiClientGeneratorSettings.ExitSetupMemoryByteCount), one at a
	// time at the iOS 512 KiB. Half: on iOS 512 KiB of the device's 1-MiB
	// connect ledger, the target over 32, with the other 512 KiB for its
	// carrier dials, one h1 or h3 dial. Non-positive uses the default; 1 or
	// more, the whole ledger.
	ResponseBodyLedgerFraction float64
	// What one API request counts in the API share of its owner's ledger
	// (ResponseBodyLedgerFraction, net_http_api_memory.go), from before it
	// starts until its answer is decoded: the request and its encodings, its
	// first attempt's HTTP/2 stream and TLS records, its goroutines' stacks
	// and the decoded answer. 64 KiB: on the iOS settings 32 requests held
	// at the platform retained 31-47 KB each with their goroutines' stacks (a
	// peer key lookup 31, a mint 42, a discovery 42, a contract request 47),
	// and a request allocated 11-59 KB with its copies and hellos (a peer key
	// lookup on one route 11, racing every route 35-37, a client key
	// registration 42-52, a mint 51-56, a contract request 56-59;
	// memory_bound_scratch_control_test.go, 2026-12-17). A request is small
	// work: counted, never refused or held for the share (owner 2026-12-19:
	// count all, limit the big); its concurrency limit bounds the requests
	// (ApiRequestConcurrencyLedgerMultiple). Non-positive counts no request,
	// and sets no limit.
	ApiRequestMemoryByteCount ByteCount
	// What a request that has a goroutine of its own, a contract's, counts from
	// its start until it has its slot (net_http_api_memory.go): that goroutine's
	// stack, and what the request has built by then, its JSON, its contexts and
	// its callback. Counted, never refused. 8 KiB, the stack such a goroutine had
	// in every measure, and 4 KiB for the 2.6 KB measured, the same at 16, 64 and
	// 128 waiting (2026-12-29). Non-positive counts none.
	ApiRequestWaitingStackByteCount ByteCount
	ApiRequestWaitingHeapByteCount  ByteCount
	// What each further attempt of an API request counts while it runs beside
	// the attempt that holds the request's own count (net_http_api_memory.go):
	// a copy on another route or a hello, with its cloned request, HTTP/2
	// stream and goroutine. A copy is outside the requests' concurrency limit
	// and starts at once. 16 KiB: on the iOS settings a peer key lookup
	// allocated 11 KB on one route and 35-37 KB racing every route, 2.8
	// copies on average, about 9 KB a copy, beside its goroutine's 8 KiB
	// stack. Non-positive counts no copy.
	ApiRequestCopyMemoryByteCount ByteCount
	// The most API requests in flight at once, as a multiple of the owner's
	// ledger (SetResponseBodyBudget) over ApiRequestMemoryByteCount: the
	// requests' counted memory is at most this many ledgers. A request waits
	// for its slot in arrival order within its context, holding nothing,
	// before it builds anything; a window's discovery takes one too, and a
	// request's copies are outside the limit (net_http_api_memory.go). 2: 32
	// requests at the iOS 1-MiB connect ledger (32/32), 64 at Android's 2 MiB,
	// so the bursts of a start, up to 32 requests at once, run as they do
	// without a ledger, and the limit bounds a storm past them at about 2 MiB
	// of requests. The limit follows the memory budget, the same rule on every
	// platform; a strategy without a ledger, a desktop's, has none.
	// Non-positive sets no limit; over the owner's memory backstop's line the
	// requests then still go one at a time.
	ApiRequestConcurrencyLedgerMultiple float64
	// What the answer to a request known to have a small one, a contract's, a
	// window client's, a client key's or a hello's, is counted up to and read
	// without waiting for room (net_http_answer_places.go), so that it never
	// holds its connection's receive window; past it, it waits as the others.
	// The other requests go a few at a time, as many as the API share holds
	// reads, and their answers wait. 8 KiB: a contract's answer is 3 to 5 KiB, a
	// mint's about 2. Non-positive makes every answer a large one.
	SmallApiAnswerByteCount ByteCount
	// What a new connection of the strategy's API clients holds in the API
	// share while it dials (net_http_api_memory.go): its TLS 1.3 handshake
	// with the hybrid key share and its HTTP/2 setup. 176 KiB: on the iOS
	// settings a lookup that dialed its connection allocated 117 KB more
	// than one on a warm connection (186 KB against 69, its handshake 76
	// KB), and the one connection a run of 32 discoveries over every route
	// dialed put 174 KB in its handshake (5.4 KB a discovery;
	// memory_bound_scratch_control_test.go, 2026-12-17). Non-positive
	// charges no dial.
	ApiTlsHandshakeMemoryByteCount ByteCount
	// Nil outside package tests. Called each time an API request or an
	// exit's setup waits for its room, or a copy waits over the memory
	// backstop's line, right before it waits.
	apiMemoryWaitForTest func()

	// Embedded low-memory transports set explicit connection-resident buffer
	// and HTTP/2 dynamic-table/receive-window bounds. Zero preserves the
	// library defaults, which is the desktop/server behavior. While an
	// owner's body share is set, the stream window is at most the
	// connection's over the share's reads that can stop mid body and one more
	// (net_http_body_ledger.go, responseBodyWaitingReadCount).
	HttpReadBufferSize                 int
	HttpWriteBufferSize                int
	WebSocketReadBufferSize            int
	WebSocketWriteBufferSize           int
	Http2MaxDecoderHeaderTableSize     int
	Http2MaxEncoderHeaderTableSize     int
	Http2MaxReceiveBufferPerConnection int
	Http2MaxReceiveBufferPerStream     int

	// HTTP/2 health check for POOLED control-plane connections. Go performs no
	// health check at all when SendPingTimeout is zero (net/http.HTTP2Config:
	// "If zero, no health check is performed"), so a connection that connected
	// cleanly and later went dark stays in the idle pool and every later
	// request multiplexed onto it hangs to the request timeout.
	//
	// Settings fields rather than package constants, per CONSTANTAUDIT.md:
	// they are per-connection tunables and the settings struct that owns the
	// transport reaches the use site directly.
	Http2SendPingTimeout time.Duration
	Http2PingTimeout     time.Duration

	// HttpMaxConnsPerHost caps the connections each api client the strategy
	// builds over net/http (a dialer's cached client, and a one-request
	// client, acquireOneRequestHttpClient) has to one host: dialing, in use
	// and idle together (http.Transport.MaxConnsPerHost). A request that
	// finds none it can use at the cap waits for one instead of dialing its
	// own. Without it a cold pool, which every pool is right after a network
	// change, dials and handshakes a TLS connection for each concurrent
	// request, though HTTP/2 keeps one and closes the rest: on iOS up to 184
	// KiB and a goroutine each (PlatformTransportSettings
	// H1DialMemoryByteCount), outside the dial ledger, and a canceled request
	// leaves its dial running (net/http since go1.23). Two connections:
	// HTTP/2 carries every request on one, and the second is a spare, so a
	// slow dial, one a canceled request left running, or a connection on its
	// way out does not hold every request behind it. An https server that
	// answers only HTTP/1.1 carries this many requests at once on a client;
	// plain http, which has no handshake to bound, is not capped
	// (newHttpClientWithLock). The alt dialers' HTTP/3 clients keep one
	// connection a host of their own (altQuicBoundedTransport). Non-positive
	// leaves the connections uncapped, net/http's zero.
	HttpMaxConnsPerHost int

	// retry a GET whose RESPONSE status is in `GetRetryStatusCodes` —
	// transient gateway statuses meaning the lb momentarily had no healthy
	// upstream (the edge of a deploy). The strategy already retries
	// transport-level failures internally; this covers the surfaced-status
	// case, which callers otherwise see immediately as an error. GETs only:
	// the api's GET endpoints are idempotent (the parallel dialer racing
	// already re-issues them). A POST's status is its answer and is not
	// retried here; the strategy sends a POST again only on another route
	// after an attempt failed, or as a silent-route copy of a keyed POST to a
	// server that says it runs each key once (idempotentApiServers).
	GetRetryCount       int
	GetRetryStatusCodes []int
	// the jittered pause before a retry, uniform in
	// [GetRetryMinTimeout, GetRetryMaxTimeout), and at least the status's
	// Retry-After. A status whose Retry-After is longer than
	// GetRetryMaxTimeout is not retried.
	GetRetryMinTimeout time.Duration
	GetRetryMaxTimeout time.Duration

	// A remembered GET route can become stale after a mobile network change.
	// If it has not written the request by this delay, allow other known
	// routes to race it within ParallelBlockSize. The preferred attempt keeps
	// its original overall deadline: a slow working TLS connection remains
	// usable. Once written, the ordinary response deadline is unchanged.
	// GETs alone are idempotent; POST and WebSocket ordering are unaffected.
	// <= 0 disables this early race and retains the ordinary preferred path.
	GetPreferredRouteHedgeDelay time.Duration

	// The head start of the silent-route hedge (net_http_silent_route.go). A
	// request that is safe to repeat -- a GET, or a POST that carries an
	// idempotency key to a server that says it runs each key once
	// (idempotentApiServers) -- goes out at once on its preferred route. When
	// that route has been silent (SilentRouteTimeout) and the request has no
	// answer after this head start, one copy goes out on the next route, unless the socket the request went to has received anything
	// since; the first answer wins and the other attempt is canceled. A route
	// that answers within the head start is sent no copy. A deduplicating
	// server's in-progress 409 (idempotency_in_progress) to either attempt is
	// no answer while the other is out; any other answer wins as it comes,
	// the server's other idempotency 409s and non-final answers included.
	//
	// One second, the GET hedge's head start (GetPreferredRouteHedgeDelay):
	// above a healthy answer on a pooled socket, a round trip and the
	// server's work, which takes well under a second on the paths the
	// strategy serves, so a healthy route is copied only when its server is
	// slow; and short against the 10 to 15 s a request written to a dark
	// socket waits for the HTTP/2 health check (Http2SendPingTimeout,
	// Http2PingTimeout). Fixed rather than derived from a round trip: the
	// strategy keeps no round trip for its tcp routes, whose sockets the
	// resilient, extender and VLESS layers wrap, and an api answer's time is
	// mostly the server's.
	//
	// A GET is hedged within the GET hedge, so turning that off turns this off
	// for GETs, and a caller with less time left than the head start gets the
	// GET hedge's share of it. Non-positive turns the silent-route hedge off.
	SilentRouteHedgeDelay time.Duration
	// How long a pooled socket of a route must have received nothing, on the
	// monotonic or the wall clock, for a request on the route to be watched
	// for the silent-route hedge (SilentRouteHedgeDelay). An alt route, whose
	// QUIC sockets stamp nothing, counts as silent while it holds a
	// connection.
	//
	// Two seconds. It decides only which requests are watched: a watched
	// request is copied only once its route has also stayed silent and
	// unanswered through the head start, so on a healthy socket at rest it
	// costs nothing unless the server is slow. A pooled socket that went dark
	// at rest is found by a request up to about 10 s after its last receive,
	// when tcp keepalive (ConnectSettings.KeepAliveConfig: 5 s idle, then one
	// probe 5 s later) closes it, and a request written to it in that window
	// waits for the HTTP/2 health check. Two seconds watches four fifths of
	// that window, where the keepalive idle of 5 s would watch half, and still
	// trusts a socket that just answered, as the calls of one burst do. A
	// sleep is seen on the wall clock however short this is. An HTTP/2 socket
	// at rest receives only its health ping's answer, once per
	// Http2SendPingTimeout, so it is watched most of the time; the head start
	// is what keeps it from being copied. Non-positive watches every request
	// on a pooled socket.
	//
	// A known gap: a socket trusted for having received within this is not
	// watched, so one that went dark less than this after its last receive,
	// such as just after answering the request before, still makes a request
	// written into it wait for the health check, as before the hedge.
	SilentRouteTimeout time.Duration
	// How long a route is not watched for the silent-route hedge after a copy
	// of a request on it lost to the route's own answer: the route was slow,
	// not dark, and the copy was spent (net_http_silent_route.go). Each
	// further loss in a row doubles it, up to SilentRouteCopyMaxHoldoff, and
	// a copy that wins ends it. Losses count once per holdoff, so copies that
	// lost in one slow moment count once, and a holdoff that has been over
	// for as long as it lasted with no loss starts the count over. The
	// holdoff ends on the wall clock too, so a device's sleep ends it, and
	// with the route's sockets on a network change. This is the hedge's
	// budget (CODESTYLE.md, "Load and recovery"): a server that is slow for
	// every request is copied about once per holdoff by each client instead
	// of on every request, while a route that went dark keeps its copies,
	// which win.
	//
	// Fifteen seconds, the longest a dark HTTP/2 socket lives after its last
	// frame (Http2SendPingTimeout plus Http2PingTimeout): a request that a
	// holdoff keeps from a copy waits at most what it waited before the
	// hedge, and the health check closes a socket that goes dark during the
	// holdoff in about that time. Non-positive never holds a route off.
	SilentRouteCopyHoldoff time.Duration
	// The longest SilentRouteCopyHoldoff grows to over losses in a row. Four
	// minutes, four doublings of the default: a route that stays slow costs
	// a client about 15 copies an hour, and one that goes dark during a
	// holdoff costs its requests the health check's wait, as before the
	// hedge. Non-positive, or less than SilentRouteCopyHoldoff, keeps every
	// holdoff at SilentRouteCopyHoldoff.
	SilentRouteCopyMaxHoldoff time.Duration

	MinNextConnectDelay time.Duration
	MaxNextConnectDelay time.Duration
	// ReconnectFastPathLimit caps how many callers may hold the reconnect
	// fast path (NextReconnectTime) at once. A device runs a handful of
	// platform transports per strategy, so the default covers the common
	// migration re-dial burst while the platform LB never sees more unpaced
	// dials than this from one strategy; callers past the cap fall back to the
	// serialized NextConnectTime staircase. A kick re-dial
	// (NextKickReconnectTime) holds its own slot (KickReconnectLimit), not
	// one of these. Non-positive disables the fast path.
	ReconnectFastPathLimit int
	// ReconnectFastPathMaxDelay is the independent per-caller jitter of a
	// fast-path reconnect and of a kick re-dial: uniform in [0, this). Enough
	// spread that concurrent reconnects do not hit the LB in the same instant,
	// small enough that it never becomes the dominant term of a reconnect.
	// Non-positive dials at once.
	ReconnectFastPathMaxDelay time.Duration
	// KickReconnectLimit caps how many callers may hold a kick re-dial
	// (NextKickReconnectTime) at once. A kick re-dials every live transport on
	// the strategy -- about 5 on iOS, up to about 11 on desktop -- and all of
	// them at once is the point of the kick, so the default sits above that
	// count: it changes nothing for a switch today and bounds a future growth
	// in transports per device. Callers past the cap take the ordinary
	// reconnect path (NextReconnectTime). Non-positive removes the cap.
	KickReconnectLimit int
	// How the platform transports on the strategy hold a QUIC carrier mode on
	// a network that ends its connections right after their handshake
	// (transport_h3_path_hold.go).
	H3PathHold H3PathHoldSettings
	// How the strategy scores what each dialer delivered on each network, and
	// how many of those records it keeps (net_strategy_score.go).
	StrategyScore StrategyScoreSettings

	// PlatformApiHosts are the hosts of the platform's own api, normalized
	// (PlatformApiHostNames). The Date of a response from one of them whose tls
	// chain verified corrects the clock a camouflaged hello seals with, on every
	// route to the api, an extender's included, since the chain is the api's
	// (net_extender_camouflage_clock.go). Empty reads no clock. It is meant only
	// for hosts this strategy's owner trusts to be the platform: a host named
	// here can move the seal time, and so at worst fail a camouflaged attempt.
	PlatformApiHosts []string

	// ExtraHeaders, when set, are applied (Set semantics, overriding same-named
	// headers) to every request this strategy issues: http serial/parallel,
	// the hello ping, and websocket dials. Intended for test/simulation
	// environments, e.g. presenting a forwarded-for address to a local server.
	ExtraHeaders http.Header

	// HttpRateLimitSettings tunes the limit that the requests with one
	// credential to one route share after the server refused one of them for
	// its rate, a 429 (net_http_rate_limit.go). The limit is the process's,
	// whichever strategy sends the request. Nil takes the defaults.
	HttpRateLimitSettings *HttpRateLimitSettings

	// EchConfigStore, when set, is the space's ECH state (net_ech.go, ECH.md):
	// the normal and resilient dialers dial its edge names with ECH while it
	// holds a config list and ECH does not count as blocked on the network,
	// and never present those names in the clear then. Verified responses from
	// its edge names update its list. Nil, the default, and a store holding no
	// list dial exactly as without it. The store is the owner's, shared by
	// every strategy built from these settings.
	EchConfigStore *EchConfigStore

	// WebSocketCarrier, when set, opens every platform transport's H1
	// WebSocket in place of this strategy's dialers: C4's browser carrier
	// (transport_carrier_ws_auth.go), which ur.io's page Worker sets on js. A
	// transport on it authenticates in band and runs H1 alone. Nil, the
	// default, dials as before.
	WebSocketCarrier WebSocketCarrier

	// On js/wasm, route strategy HTTP requests through the host's transport.
	// The page Worker supplies its per-network TLS group check here. Nil uses
	// the browser's regular fetch transport.
	BrowserHttpTransport http.RoundTripper

	ConnectSettings
}

// stores statistics on client strategies
type ClientStrategy struct {
	ctx                context.Context
	cancel             context.CancelFunc
	closeOnce          sync.Once
	unsubNetworkChange func()
	unsubMemoryShed    func()
	log                Logger
	// closes when the goroutine NewClientStrategy starts, which closes the
	// strategy once its context ends, has returned. Close waits for it. Nil on
	// a strategy built without NewClientStrategy, which runs none.
	contextCloseDone chan struct{}
	// The alt connections' watches, each of which closes its dial attempt
	// when its connection or the strategy's context ends (dialAltQuic). Close
	// waits for them on a strategy NewClientStrategy built, whose context it
	// ends; a watch counts only while the strategy is open, under mutex.
	altConnectionWatches sync.WaitGroup

	settings *ClientStrategySettings
	// the owner's ledger of the API response bodies being read with the
	// strategy's share of it, and the body capacity reads held past it
	// (net_http_body_ledger.go)
	responseBodyBudget            apiLedger
	responseBodyOverflowByteCount atomic.Int64
	// which api servers say they run a request once for each idempotency key
	// (net_http_idempotency.go)
	idempotentApiServers idempotentApiServers
	// the owner's measured memory backstop, nil for none
	// (SetMemoryBackstop, memory_backstop.go)
	memoryBackstop atomic.Pointer[MemoryBackstop]
	// A copy of the settings as the caller passed them, which a direct-only
	// strategy derived from this one is built from (newDirectClientStrategy).
	// `settings` will not do: there the internal DoH resolver wraps the
	// caller's dial, proxy and all, and a strategy built over that wrapper
	// would still dial through the proxy.
	baseSettings *ClientStrategySettings
	// internalDohResolver exists only when InternalDohDomains are configured
	// and the caller did not install ConnectSettings.Resolver.
	internalDohResolver *internalDohResolver

	mutex sync.Mutex
	// Closing prevents a concurrent configuration update from adding owners
	// after the terminal retirement sweep.
	closed bool
	// dialers are only updated inside the mutex
	dialers map[*clientDialer]bool
	// Changes with membership so stale snapshots can refresh once without
	// treating local retirement as a failed network attempt.
	dialerGeneration uint64
	// Immutable per instance. Nil keeps ordinary jitter; tests can inject a
	// paced reconnect to prove retry timing without random outcomes.
	reconnectFactory func(time.Duration) *Reconnect

	// custom extenders
	// these take precedence over other extenders
	extenderIpSecrets map[netip.Addr]string
	// The custom extender secret of a pinned address (K10), which a pin to the
	// legacy private extender dials with. Set once at construction.
	pinnedExtenderSecret string
	pinnedExtenderCustom bool
	// Every accepted replacement fences pending expansion, even when no
	// published dialer was removed. Guarded by mutex with the custom map.
	customExtenderGeneration uint64
	// the country whose spoof list the outer names of the extender dialers
	// were drawn from, "" for the global list (spoofDomainsForCountry)
	extenderSpoofCountryCode string
	// The outcomes of this strategy's extender dials, kept here instead of in
	// a directory it only reads (`ExtenderDirectoryReadOnly`); nil for a
	// strategy whose directory is its own. Set at construction.
	extenderEvidence *clientStrategyExtenderEvidence

	// Always use extenders (EXTENDER.md E9, SetAlwaysUseExtenders): while
	// true, every request and platform dial goes through an extender dialer
	// and never a direct, VLESS or alt one. Written under mutex, with the
	// generation it bumps; read anywhere. Set at construction, so never nil
	// on a constructed strategy; a bare test strategy has none, which reads
	// as off.
	alwaysUseExtenders *MonitorValue[bool]
	// While alwaysUseExtenders is on: whether the last complete dial round
	// reached no extender. An extender's win clears it, and so does any
	// change of the setting (ExtenderUnreachableMonitor). Set at
	// construction, as alwaysUseExtenders is.
	extenderUnreachable *MonitorValue[bool]
	// Called with no lock held each time alwaysUseExtenders turns on: the
	// platform transports on this strategy, which re-dial their live
	// connection through an extender (addAlwaysUseExtendersListener).
	alwaysUseExtendersListeners *CallbackList[func()]
	// Tells of each change of alwaysUseExtenders and of the custom extenders
	// (extenderSettingsNotify). Set at construction, as alwaysUseExtenders is.
	extenderSettingsMonitor *Monitor
	// The generator the weighted order of an eval draws from
	// (shuffleDialers). Nil, as production leaves it, is the top-level
	// math/rand/v2 generator; a test sets a seeded one, so the draw is the
	// same in every run (CODESTYLE.md "Randomness"). Set before first use.
	dialerShuffleRandom weightedRandomSource

	// the DoH settings in force: what the internal DoH cache was built from
	// and what the extender bootstrap queries. `SetInternalDohSettings`
	// replaces them; `settings.DohSettings` stays what the strategy was built
	// with.
	dohSettings *DohSettings

	// the paths to the platform's ingress whose QUIC handshakes go unanswered
	// on the current network, which the h3 carriers dialed with this strategy
	// and its alt dialers start no carrier on (quic_unanswered_hold.go). Set at
	// construction; a network change clears it.
	quicUnansweredHold *quicUnansweredHold

	nextConnectTime time.Time
	// reconnectFastPathCount is the number of reconnect fast-path slots
	// currently held (see NextReconnectTime). Guarded by mutex. The zero value
	// means all slots free, so a bare test-constructed strategy works
	// unchanged.
	reconnectFastPathCount int
	// kickReconnectCount is the number of kick re-dial slots currently held
	// (see NextKickReconnectTime). Guarded by mutex; zero means all free.
	kickReconnectCount int
	// The live platform connections of the transports on this strategy: while
	// there is one, a dial that fails beside it says nothing about the backend
	// (PlatformTransport.noteDialFailure).
	platformConnectionCount atomic.Int64
	// What the transports on this strategy learned of the current network's
	// QUIC carriers (transport_h3_path_hold.go). Set at construction; a bare
	// test strategy has none, which holds nothing.
	h3PathHold *h3PathHold

	// Delivery evidence scales static route weights and controls serial
	// preference. NetworkChanged advances a private path generation; hosts
	// may supply a stable local identity through SetNetworkId. Each attempt
	// captures its network before I/O. None of these keys are uploaded.
	// Guarded by mutex.
	scores            *networkStrategyScores
	currentNetworkId  string
	networkGeneration uint64
	// The network on which a last-resort dialer last won a race: there it
	// starts with the other dialers, until one of them wins a race there
	// (parallelEvalWithRouteHedge). Guarded by mutex.
	lastResortWonNetworkId  string
	lastResortWonNetworkSet bool
	// Discovery readiness is fenced by explicit network IDs as well as
	// physical path transitions, even when an old network ID is revisited.
	findProvidersNetworkGeneration uint64

	// The copy slots of the strategy's api requests (ApiRaceCopyMaxCount,
	// net_http_api_race.go), nil for unbounded. Set at construction; a bare
	// test strategy has none.
	apiRaceCopySlots chan struct{}
	// The identical GETs in flight, which share one request
	// (net_http_get_coalesce.go). Set at construction; a bare test strategy
	// has none and sends each GET on its own.
	getCoalescer *httpGetCoalescer
}

func NewClientStrategyWithDefaults(ctx context.Context) *ClientStrategy {
	return NewClientStrategy(ctx, DefaultClientStrategySettings())
}

func newNormalDialTlsContext(
	settings *ClientStrategySettings,
	nextProtos []string,
) DialTlsContextFunction {
	tlsConfig := newClientTlsConfig(settings.TlsConfig, nextProtos)
	// the Chrome hello, or Go's (net_tls_hello.go)
	tlsHandshaker := newClientTlsHandshaker(settings.TlsClientHelloFingerprint, tlsConfig)
	tlsHandshaker.keyExchangePolicy = settings.KeyExchangePolicy
	// an edge name is dialed with ECH while the store plans it (net_ech.go)
	echConfigStore := settings.EchConfigStore
	// Every dial takes the explicit path below, including the mobile shape
	// (no proxy, no injected dial context) that used to shortcut to a raw
	// tls.Dialer here. That shortcut bypassed ConnectSettings.DialContext, so
	// the address-family policy expressed there was honored by the fragment
	// and reorder dialers and ignored by this one -- a strategy that raced a
	// forced dialer against an unforced one. It also hid the tls handshake,
	// which is where a blackholed path actually fails.
	//
	// The cost is that ConnectTimeout and TlsTimeout are now separate budgets
	// rather than one deadline shared across connect and handshake. That is
	// the intended behavior, and it applies to every dial, not only forced
	// ones.

	return func(ctx context.Context, network string, addr string) (net.Conn, error) {
		// one dial, offering echConfigList when it is set
		dial := func(ctx context.Context, echConfigList []byte, handshakeStarted *atomic.Bool) (net.Conn, error) {
			// the handshake half of the dial. It does NOT close the connection
			// it was handed on its own error paths --
			// dialControlTlsWithFamilyFallback owns that connection, because it
			// has to read the family off it before it goes away.
			handshake := func(ctx context.Context, conn net.Conn) (net.Conn, error) {
				netDialer := settings.NetDialer()
				if netDialer.Timeout != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, netDialer.Timeout)
					defer cancel()
				}
				if !netDialer.Deadline.IsZero() {
					var cancel context.CancelFunc
					ctx, cancel = context.WithDeadline(ctx, netDialer.Deadline)
					defer cancel()
				}

				host, _, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}

				config := tlsConfig.Clone()
				if config.ServerName == "" {
					config.ServerName = host
				}
				ownedConn, err := ownClientHttpPoolConn(ctx, conn)
				if err != nil {
					return nil, err
				}
				tlsCtx, tlsCancel := context.WithTimeout(ctx, settings.TlsTimeout)
				defer tlsCancel()
				if echConfigList != nil {
					handshakeStarted.Store(true)
					return echClientHandshake(tlsCtx, ownedConn, config, echConfigList)
				}
				return tlsHandshaker.handshake(tlsCtx, ownedConn, config)
			}
			// DialContext preserves injected userspace networks in tests and
			// proxy routing in production before wrapping the resulting
			// connection in TLS.
			return dialControlTlsWithFamilyFallback(
				ctx, &settings.ConnectSettings, network, addr, settings.DialContext, handshake)
		}
		serverName := tlsConfig.ServerName
		if serverName == "" {
			// an unsplittable address fails in the handshake, as before
			serverName, _, _ = net.SplitHostPort(addr)
		}
		conn, err := echConfigStore.dialTls(ctx, serverName, dial)
		if err != nil {
			return nil, err
		}
		// after the ECH store's account of the dial: a refused key exchange is
		// no failure of ECH
		return settings.KeyExchangePolicy.checkConn(serverName, conn)
	}
}

// extender udp 53 to platform extender
func NewClientStrategy(ctx context.Context, settings *ClientStrategySettings) *ClientStrategy {
	if settings.DisableCustomDohServers {
		// copied: the caller's settings are never written
		copied := *settings
		copied.DohSettings = builtInDohServerSettings(settings.DohSettings)
		settings = &copied
	}
	// the DoH lookups follow the post quantum setting of the policy that holds
	// the platform dials (net_http_doh_key_exchange.go)
	if dohSettings := keyExchangePolicyDohSettings(settings.DohSettings, settings.KeyExchangePolicy); dohSettings != settings.DohSettings {
		copied := *settings
		copied.DohSettings = dohSettings
		settings = &copied
	}
	baseSettings := *settings
	settings, internalDohResolver := clientStrategySettingsWithInternalDoh(settings)

	// propagate so a strategy-level logger covers dial logging. Copy instead
	// of writing through the caller's settings: the caller may share them
	// with concurrent constructions or other readers (see the platform
	// transport framer settings for the same rule).
	if settings.ConnectSettings.Log == nil {
		copied := *settings
		copied.ConnectSettings.Log = settings.Log
		settings = &copied
	}

	// the dns carriers of the strategy, its extenders' too, share what they
	// learn of their tlds. Copied, as the log above.
	{
		copied := *settings
		copied.ConnectSettings.dnsTldOrder = newDnsTldOrder(settings)
		settings = &copied
	}

	// create dialers to match settings
	dialers := map[*clientDialer]bool{}

	if settings.EnableNormal {
		// TODO ECH support
		if settings.ExposeServerHostNames && settings.ExposeServerIps {
			dialer := &clientDialer{
				description:        "normal",
				createTime:         time.Now(),
				minimumWeight:      0.5,
				priority:           25,
				dialTlsContext:     newNormalDialTlsContext(settings, clientWebSocketNextProtos),
				httpDialTlsContext: newNormalDialTlsContext(settings, clientHttpNextProtos),
				settings:           settings,

				takesMemoryAtHandshake: true,
			}
			dialers[dialer] = true
		}
	}
	if settings.EnableResilient {
		// TODO ECH support
		if settings.ExposeServerHostNames && settings.ExposeServerIps {
			// fragment+reorder
			dialer1 := &clientDialer{
				description:        "fragment+reorder",
				createTime:         time.Now(),
				minimumWeight:      0.25,
				priority:           50,
				dialTlsContext:     newResilientEchDialTlsContext(&settings.ConnectSettings, settings.EchConfigStore, true, true, false, clientWebSocketNextProtos),
				httpDialTlsContext: newResilientEchDialTlsContext(&settings.ConnectSettings, settings.EchConfigStore, true, true, false, clientHttpNextProtos),
				settings:           settings,

				takesMemoryAtHandshake: true,
			}
			// fragment
			// this is the highest priority because it has no performance impact and additional security benefits
			dialer2 := &clientDialer{
				description:        "fragment",
				createTime:         time.Now(),
				minimumWeight:      0.25,
				priority:           0,
				dialTlsContext:     newResilientEchDialTlsContext(&settings.ConnectSettings, settings.EchConfigStore, true, false, false, clientWebSocketNextProtos),
				httpDialTlsContext: newResilientEchDialTlsContext(&settings.ConnectSettings, settings.EchConfigStore, true, false, false, clientHttpNextProtos),
				settings:           settings,

				takesMemoryAtHandshake: true,
			}
			// reorder
			dialer3 := &clientDialer{
				description:        "reorder",
				createTime:         time.Now(),
				minimumWeight:      0.25,
				priority:           50,
				dialTlsContext:     newResilientEchDialTlsContext(&settings.ConnectSettings, settings.EchConfigStore, false, true, false, clientWebSocketNextProtos),
				httpDialTlsContext: newResilientEchDialTlsContext(&settings.ConnectSettings, settings.EchConfigStore, false, true, false, clientHttpNextProtos),
				settings:           settings,

				takesMemoryAtHandshake: true,
			}
			// fragment+segment: the combined mode (tls-record AND tcp-segment
			// fragmentation). It is the one desync that beats a reassembling
			// middlebox like russia's tspu, where record fragmentation alone
			// or tcp segmentation alone each lose (foci 2025). It needs no raw
			// sockets, so it is the combined mode that works inside the ios
			// network extension and on non-root android. Priority 50, the
			// resilient tier: it is tried after the zero-cost "fragment" dialer
			// and alongside "reorder"/"fragment+reorder".
			dialer4 := &clientDialer{
				description:        "fragment+segment",
				createTime:         time.Now(),
				minimumWeight:      0.25,
				priority:           50,
				dialTlsContext:     newResilientEchDialTlsContext(&settings.ConnectSettings, settings.EchConfigStore, true, false, true, clientWebSocketNextProtos),
				httpDialTlsContext: newResilientEchDialTlsContext(&settings.ConnectSettings, settings.EchConfigStore, true, false, true, clientHttpNextProtos),
				settings:           settings,

				takesMemoryAtHandshake: true,
			}

			dialers[dialer1] = true
			dialers[dialer2] = true
			dialers[dialer3] = true
			dialers[dialer4] = true
		}
	}
	for _, extenderConfig := range settings.ExtenderConfigs {
		if extenderConfig == nil || settings.DisableManualExtenders {
			continue
		}
		// a carrier the space's egress cannot carry is never dialed
		// (net_proxy_packet_path.go)
		if !extenderConnectModeDialable(&settings.ConnectSettings, extenderConfig.Profile.ConnectMode) {
			continue
		}
		copiedConfig := *extenderConfig
		dialer := &clientDialer{
			description:        "configured extender",
			createTime:         time.Now(),
			persistent:         true,
			minimumWeight:      settings.ExtenderMinimumWeight,
			priority:           100,
			dialTlsContext:     newExtenderDialTlsContext(&settings.ConnectSettings, &copiedConfig, clientWebSocketNextProtos),
			httpDialTlsContext: newExtenderDialTlsContext(&settings.ConnectSettings, &copiedConfig, clientHttpNextProtos),
			dialContext:        newExtenderDialContext(&settings.ConnectSettings, &copiedConfig),
			extenderConfig:     &copiedConfig,
			settings:           settings,
		}
		dialers[dialer] = true
	}
	for _, vlessConfig := range settings.VlessConfigs {
		if dialer := newVlessClientDialer(settings, vlessConfig); dialer != nil {
			dialers[dialer] = true
		}
	}
	// FIXME
	/*
		if settings.EnablePt {
			// these route the api via the connect server
			// the connect server runs the api listening for pt connections to the api host

			ptDialer1 := &clientDialer{
				description:    "dns",
				minimumWeight:  0.25,
				priority:       100,
				dialTlsContext: NewPtDialTlsContext(
					&settings.ConnectSettings,
					PacketTranslationModeDns,
					&settings.PacketTranslationSettings,
				),
				settings:       settings,
			}
			ptDialer2 := &clientDialer{
				description:    "dnspump",
				minimumWeight:  0.25,
				priority:       125,
				dialTlsContext: NewPtDialTlsContext(
					&settings.ConnectSettings,
					PacketTranslationModeDnsPump,
					&settings.PacketTranslationSettings,
				),
				settings:       settings,
			}

			dialers[ptDialer1] = true
			dialers[ptDialer2] = true
		}
	*/

	strategyCtx, strategyCancel := context.WithCancel(ctx)
	log := loggerOrDefault(settings.Log)
	// the QUIC hold refuses a held path only while another of the carriers
	// that the path hold counts carries
	h3PathHold := newH3PathHold(settings.H3PathHold)
	clientStrategy := &ClientStrategy{
		ctx:                 strategyCtx,
		cancel:              strategyCancel,
		log:                 log,
		settings:            settings,
		baseSettings:        &baseSettings,
		internalDohResolver: internalDohResolver,
		dialers:             dialers,
		extenderIpSecrets:   map[netip.Addr]string{},
		dohSettings:         settings.DohSettings,
		quicUnansweredHold:  newQuicUnansweredHold(settings, log, h3PathHold),

		alwaysUseExtenders:          NewMonitorValue(false),
		extenderUnreachable:         NewMonitorValue(false),
		alwaysUseExtendersListeners: NewCallbackList[func()](),
		extenderSettingsMonitor:     NewMonitor(),
		h3PathHold:                  h3PathHold,

		apiRaceCopySlots: newApiRaceCopySlots(settings.ApiRaceCopyMaxCount),
		getCoalescer:     newHttpGetCoalescer(),
	}
	if settings.ExtenderDirectoryReadOnly && settings.ExtenderDirectory != nil {
		clientStrategy.extenderEvidence = newClientStrategyExtenderEvidence(settings.ExtenderDirectory)
	}
	// the alt dialers need the strategy itself, for its resolver and its
	// lifetime, so they join the same map after it is built and before
	// anything can read it (L4)
	for _, dialer := range newAltDialers(clientStrategy, settings) {
		dialers[dialer] = true
	}
	for dialer := range dialers {
		dialer.responseBodyShare = &clientStrategy.responseBodyBudget
	}
	// the delivery-verified per-network ranking layer, set up once the dialer
	// set is complete and before any external callback can read it. The config
	// hash baseline is the live dialer set plus the tls fingerprint, so a later
	// config change clears learned winners (net_strategy_score.go).
	clientStrategy.scores = newNetworkStrategyScoresWithSettings(&settings.StrategyScore)
	clientStrategy.scores.setConfigHash(clientStrategy.strategyConfigHashWithLock())
	// the first network is private generation 0 until a host names it
	clientStrategy.setCurrentNetworkIdWithLock(clientStrategy.currentNetworkId, true)
	// a host network path change drops the dialers' pooled http connections:
	// they are bound to the old path, and the next api call (auth,
	// find-providers) would otherwise stall on a dead socket until its
	// timeout. Clients rebuild lazily on next use. Unsubscribe rides ctx.
	unsubNetworkChange := AddNetworkChangeListener(clientStrategy.networkChanged)
	clientStrategy.unsubNetworkChange = unsubNetworkChange
	clientStrategy.unsubMemoryShed = AddMemoryShedder(clientStrategy.shedMemory)
	// the end of ctx closes the strategy, for an owner that ends it by canceling
	// the context rather than calling Close. A callback, not a goroutine parked
	// on ctx for the strategy's life: it runs on its own goroutine once ctx ends.
	// Close waits for it, so it waits for nothing of Close's: only for the close
	// itself, which runs once (close). The done channel closes outside the
	// recovery, so it closes last.
	contextCloseDone := make(chan struct{})
	clientStrategy.contextCloseDone = contextCloseDone
	context.AfterFunc(strategyCtx, func() {
		defer close(contextCloseDone)
		HandleError(func() {
			clientStrategy.close()
			if settings.contextCloseExitForTest != nil {
				settings.contextCloseExitForTest()
			}
		})
	})
	return clientStrategy
}

// Releases every strategy-owned idle HTTP connection without making the
// strategy terminal. Network changes use the same operation before lazy
// redial on the new path.
func (self *ClientStrategy) CloseIdleConnections() {
	dialers := func() []*clientDialer {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		return slices.Collect(maps.Keys(self.dialers))
	}()
	for _, dialer := range dialers {
		dialer.Close()
	}
	if self.internalDohResolver != nil {
		self.internalDohResolver.CloseIdleConnections()
	}
}

// Pressure releases idle API socket graphs, not active responses or the
// reusable transport owner. Keeping that owner also preserves path-local TLS
// tickets and lets the next sweep find streams that were active in this one.
func (self *ClientStrategy) shedMemory() {
	dialers := func() []*clientDialer {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		return slices.Collect(maps.Keys(self.dialers))
	}()
	for _, dialer := range dialers {
		dialer.shedMemory()
	}
	if self.internalDohResolver != nil {
		self.internalDohResolver.CloseIdleConnections()
	}
}

// Ends discovery and releases pooled HTTP connections, and returns once the
// goroutine that closes the strategy when its context ends and every alt
// connection's watch have returned. APIs and transports sharing the strategy
// must be closed first; repeated calls are safe. Those goroutines wait only
// for the close itself and for their alt attempts' close, so Close may be
// called from any goroutine but one the close runs: its dialers' and DoH
// resolver's own work.
func (self *ClientStrategy) Close() {
	// The join is deferred, so a close that panics still makes it. It cancels
	// first: the close's own cancel ends the goroutines' waits, and this one
	// ends them too when the close panicked before it got there. Without a
	// cancel, on a strategy built without NewClientStrategy, nothing here can
	// end the alt watches, so it waits for none.
	defer func() {
		if self.cancel == nil {
			return
		}
		self.cancel()
		if self.contextCloseDone != nil {
			if self.settings != nil && self.settings.contextCloseJoinForTest != nil {
				self.settings.contextCloseJoinForTest()
			}
			<-self.contextCloseDone
		}
		if self.settings != nil && self.settings.altConnectionWatchJoinForTest != nil {
			self.settings.altConnectionWatchJoinForTest()
		}
		self.altConnectionWatches.Wait()
	}()
	self.close()
}

// The close that Close and the end of the strategy's context share. It runs
// once; a second caller waits for the first one's to finish.
func (self *ClientStrategy) close() {
	self.closeOnce.Do(func() {
		dialers := func() []*clientDialer {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			self.closed = true
			self.dialerGeneration++
			return slices.Collect(maps.Keys(self.dialers))
		}()
		if self.cancel != nil {
			self.cancel()
		}
		if self.unsubNetworkChange != nil {
			self.unsubNetworkChange()
		}
		if self.unsubMemoryShed != nil {
			self.unsubMemoryShed()
		}
		for _, dialer := range dialers {
			dialer.retire()
		}
		if self.internalDohResolver != nil {
			self.internalDohResolver.Close()
		}
	})
}

// networkChanged drops every dialer's pooled connections (idle sockets bound
// to the old network path); in-flight requests finish on their own
// connections, and the http clients rebuild lazily on next use. QUIC is tried
// again on every path: what went unanswered was the old network's.
func (self *ClientStrategy) networkChanged() {
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		// Hosts without a stable network identifier still isolate every path
		// transition. This generation is private and never sent to a server.
		self.networkGeneration++
		self.findProvidersNetworkGeneration++
		self.setCurrentNetworkIdWithLock(deriveNetworkId("network-change", fmt.Sprint(self.networkGeneration)), true)
	}()
	// a strategy registers for network changes before any transport dialing
	// with it, so the transports' kicks find every path open
	self.quicUnansweredHold.networkChanged()
	// the new network holds no mode yet: a transport waiting out a hold dials
	// at once, as the kicks of the others do
	self.h3PathHold.networkChanged()
	self.dnsTlds().networkChanged()
	self.CloseIdleConnections()
}

// The QUIC hold of this strategy, nil for none (quic_unanswered_hold.go).
func (self *ClientStrategy) quicHold() *quicUnansweredHold {
	if self == nil {
		return nil
	}
	return self.quicUnansweredHold
}

// Replaces the custom extenders, which override discovery while any are set.
// A strategy that refuses extenders configured by hand
// (`DisableManualExtenders`) keeps none.
func (self *ClientStrategy) SetCustomExtenders(extenderIpSecrets map[netip.Addr]string) {
	retiredDialers := []*clientDialer{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		if self.closed || self.settings.DisableManualExtenders {
			return
		}
		self.extenderIpSecrets = maps.Clone(extenderIpSecrets)
		self.customExtenderGeneration++
		for dialer := range self.dialers {
			if dialer.IsExtender() && !dialer.persistent {
				retiredDialers = append(retiredDialers, dialer)
				delete(self.dialers, dialer)
			}
		}
		if len(retiredDialers) != 0 {
			self.dialerGeneration++
		}
		// the set of custom extenders is part of the strategy config; a change
		// invalidates per-network winners learned under the old set
		self.invalidateScoresForConfigChangeWithLock()
	}()
	for _, dialer := range retiredDialers {
		dialer.retire()
	}
	self.notifyExtenderSettings()
}

// Turns always use extenders on or off (EXTENDER.md E9). On, every request
// and every platform dial of this strategy goes through an extender dialer:
// the dialers an eval draws from are its extender dialers alone, so a round
// that reaches no extender dials nothing else, and the eval keeps trying
// extenders on its usual pacing until its request ends. The extender hint is
// not read directly (GetExtenderHint), and an h3 carrier waits unless the
// strategy names an extender for it (PlatformTransport.waitH3ExtenderPath).
// Off is the ordinary strategy.
//
// Turning it on retires what a direct dialer could still carry: the pooled
// connections of every dialer close, the verified routes and snapshots taken
// before go stale with the generation, and each platform transport on this
// strategy re-dials its live connection now (addAlwaysUseExtendersListener).
// Either change clears the reach state (ExtenderUnreachableMonitor). A closed
// strategy keeps what it had.
func (self *ClientStrategy) SetAlwaysUseExtenders(alwaysUseExtenders bool) {
	changed := func() bool {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.closed || self.alwaysUseExtenders == nil {
			return false
		}
		if !self.alwaysUseExtenders.Set(alwaysUseExtenders) {
			return false
		}
		// the dialers a snapshot may hold changed with the setting
		self.dialerGeneration++
		return true
	}()
	if !changed {
		return
	}
	self.extenderUnreachable.Set(false)
	if self.log.V(1).Enabled() {
		self.log.Infof("[net]always use extenders = %t\n", alwaysUseExtenders)
	}
	self.notifyExtenderSettings()
	if !alwaysUseExtenders {
		return
	}
	self.CloseIdleConnections()
	for _, listener := range self.alwaysUseExtendersListeners.Get() {
		HandleError(listener)
	}
}

// Whether always use extenders is on (SetAlwaysUseExtenders). A bare test
// strategy reads off.
func (self *ClientStrategy) AlwaysUseExtenders() bool {
	if self.alwaysUseExtenders == nil {
		return false
	}
	return self.alwaysUseExtenders.Value()
}

// Closes at the next change of the user's settings that rule out every dial without an
// extender, or allow them again (SetAlwaysUseExtenders, SetCustomExtenders). A bare
// test strategy has a nil channel, which never closes.
func (self *ClientStrategy) extenderSettingsNotify() <-chan struct{} {
	if self == nil || self.extenderSettingsMonitor == nil {
		return nil
	}
	return self.extenderSettingsMonitor.NotifyChannel()
}

func (self *ClientStrategy) notifyExtenderSettings() {
	if self.extenderSettingsMonitor != nil {
		self.extenderSettingsMonitor.NotifyAll()
	}
}

// The setting, and a channel that closes at its next change. A bare test
// strategy reads off, with a nil channel, which never closes.
func (self *ClientStrategy) alwaysUseExtendersNotify() (bool, chan struct{}) {
	if self.alwaysUseExtenders == nil {
		return false, nil
	}
	return self.alwaysUseExtenders.Get()
}

// While always use extenders is on, whether the last complete dial round of an
// eval -- every extender dialer the strategy had, and those it drew from the
// directory -- reached no extender; false while the setting is off. The first
// eval an extender dialer wins clears it. The apps show it as "no extender
// reachable" while no extender carries a live connection either (sdk
// ExtenderStatus.NoExtenderReachable). A failed round reads as unreachable
// whatever failed in it: through an extender, an answer the platform refused
// fails the round too. Never nil on a constructed strategy.
func (self *ClientStrategy) ExtenderUnreachableMonitor() *MonitorValue[bool] {
	return self.extenderUnreachable
}

// Calls `listener` each time always use extenders turns on, with no lock held,
// after the pooled connections closed. Returns the unsubscribe, which may be
// called more than once.
func (self *ClientStrategy) addAlwaysUseExtendersListener(listener func()) func() {
	if self.alwaysUseExtendersListeners == nil {
		return func() {}
	}
	callbackId := self.alwaysUseExtendersListeners.Add(listener)
	return func() {
		self.alwaysUseExtendersListeners.Remove(callbackId)
	}
}

// An eval was won by `dialer`: with always use extenders on, an extender's win
// is one reached.
func (self *ClientStrategy) noteExtenderReached(dialer *clientDialer) {
	if dialer == nil || self.extenderUnreachable == nil || !dialer.IsExtender() {
		return
	}
	self.extenderUnreachable.Set(false)
}

// A complete dial round of an eval won nothing: with always use extenders on,
// no extender was reached.
func (self *ClientStrategy) noteExtenderRoundFailed() {
	if self.extenderUnreachable == nil || !self.AlwaysUseExtenders() {
		return
	}
	self.extenderUnreachable.Set(true)
}

// Puts `dialers` in the weighted order an eval tries them in: each dialer's
// chance to come first is its weight's share, the path weight of an extender
// included (EXTENDER.md E8). Draws from dialerShuffleRandom when a test set
// one, from a fixed start so the seed alone decides the order.
func (self *ClientStrategy) shuffleDialers(dialers []*clientDialer, weights map[*clientDialer]float32) {
	if self.dialerShuffleRandom == nil {
		WeightedShuffle(dialers, weights)
		return
	}
	// the map's order is random of its own; the key order is not
	slices.SortStableFunc(dialers, func(a *clientDialer, b *clientDialer) int {
		return strings.Compare(a.dialerKey(), b.dialerKey())
	})
	weightedShuffleWithEntropy(dialers, weights, 0, self.dialerShuffleRandom)
}

// ExtenderDirectory is the directory this strategy draws extenders from, nil
// when discovery is disabled. The platform transport reads it to report the
// live connections through each address (K4).
// H3ExtenderConfig returns an extender for the h3 carrier to reach the
// destination through, or nil to bind an ordinary udp socket.
//
// It answers non-nil only when this strategy has NO direct path: both the
// normal and the resilient strategies off, and at least one configured
// extender. That is deliberately narrow. A client with a direct path keeps
// dialing h3 exactly as before, so nothing here can regress an ordinary
// client; what it fixes is the case that had no answer at all, a client
// pinned to h3 whose only way out is an extender.
//
// Racing a direct h3 dial against an extender one, the way the stream dialers
// race, would be the fuller answer and is not what this does. A strategy that
// refuses extenders configured by hand (`DisableManualExtenders`) answers nil,
// and a configured extender on a carrier the space's egress cannot carry is
// passed over (net_proxy_packet_path.go).
func (self *ClientStrategy) H3ExtenderConfig() *ExtenderConfig {
	if self.settings.EnableNormal || self.settings.EnableResilient || self.settings.DisableManualExtenders {
		return nil
	}
	for _, extenderConfig := range self.settings.ExtenderConfigs {
		if extenderConfig != nil && extenderConnectModeDialable(&self.settings.ConnectSettings, extenderConfig.Profile.ConnectMode) {
			return extenderConfig
		}
	}
	return nil
}

// ConnectSettings is the dial boundary this strategy was configured with.
func (self *ClientStrategy) ConnectSettings() *ConnectSettings {
	return &self.settings.ConnectSettings
}

func (self *ClientStrategy) ExtenderDirectory() *ExtenderDirectory {
	if self == nil {
		return nil
	}
	return self.settings.ExtenderDirectory
}

func (self *ClientStrategy) CustomExtenders() map[netip.Addr]string {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return maps.Clone(self.extenderIpSecrets)
}

// The VLESS dialer weight floor and rank. A server the user named is meant to
// be used, so it keeps the floor of the direct dialer; among dialers that
// last succeeded it ranks after the direct ones, which skip the extra hop when
// they work, and before the resilient and extender ones.
const (
	vlessDialerMinimumWeight = float32(0.5)
	vlessDialerPriority      = 30
)

// A persistent dialer for one VLESS server, or nil for a nil or invalid
// configuration and for a strategy that refuses VLESS (`DisableVless`). Every
// VLESS dialer a strategy holds is made here. The dialer keeps its own copy of
// the configuration.
func newVlessClientDialer(settings *ClientStrategySettings, vlessConfig *VlessConfig) *clientDialer {
	if settings.DisableVless || vlessConfig == nil || vlessConfig.Validate() != nil {
		return nil
	}
	copiedConfig := vlessConfig.Copy()
	return &clientDialer{
		description:        "vless",
		strategyKey:        vlessStrategyKey(copiedConfig),
		createTime:         time.Now(),
		persistent:         true,
		minimumWeight:      vlessDialerMinimumWeight,
		priority:           vlessDialerPriority,
		dialTlsContext:     newVlessDialTlsContext(&settings.ConnectSettings, copiedConfig, clientWebSocketNextProtos),
		httpDialTlsContext: newVlessDialTlsContext(&settings.ConnectSettings, copiedConfig, clientHttpNextProtos),
		dialContext:        newVlessDialContext(&settings.ConnectSettings, copiedConfig),
		vlessConfig:        copiedConfig,
		settings:           settings,
	}
}

// SetVlessConfigs replaces the strategy's VLESS dialers with one per valid
// configuration; nil or empty removes them. A strategy that refuses VLESS
// (`DisableVless`) keeps none. The replaced dialers' pooled connections close,
// and requests in flight finish on the connections they have.
func (self *ClientStrategy) SetVlessConfigs(vlessConfigs []*VlessConfig) {
	retiredDialers := []*clientDialer{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.closed {
			return
		}

		for dialer := range self.dialers {
			if dialer.vlessConfig != nil {
				retiredDialers = append(retiredDialers, dialer)
				delete(self.dialers, dialer)
			}
		}
		changed := len(retiredDialers) != 0
		for _, vlessConfig := range vlessConfigs {
			if dialer := newVlessClientDialer(self.settings, vlessConfig); dialer != nil {
				dialer.responseBodyShare = &self.responseBodyBudget
				self.dialers[dialer] = true
				changed = true
			}
		}
		if changed {
			self.dialerGeneration++
		}
		// vless servers are part of the strategy config; a change invalidates
		// per-network winners learned under the old set
		self.invalidateScoresForConfigChangeWithLock()
	}()
	for _, dialer := range retiredDialers {
		dialer.retire()
	}
}

// Copies of the configurations of the strategy's VLESS dialers, in no
// particular order.
func (self *ClientStrategy) VlessConfigs() []*VlessConfig {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	vlessConfigs := []*VlessConfig{}
	for dialer := range self.dialers {
		if dialer.vlessConfig != nil {
			vlessConfigs = append(vlessConfigs, dialer.vlessConfig.Copy())
		}
	}
	return vlessConfigs
}

// The DoH settings in force (see `SetInternalDohSettings`). Nil for a strategy
// built without any, whose extender bootstrap then resolves with the system
// resolver.
func (self *ClientStrategy) DohSettings() *DohSettings {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.dohSettings
}

// Replaces the DoH settings of a running strategy: the internal DoH cache its
// protected control names resolve through is rebuilt from them, and the
// extender bootstrap queries them from its next pass. This is how a user's
// bootstrap DoH servers (`ControlDohSettings`) apply without rebuilding the
// strategy. Resolutions in flight on the replaced cache end, and the next dial
// resolves through the new one. Nil restores the defaults. A strategy that
// refuses custom DoH servers (`DisableCustomDohServers`) keeps the built-in
// servers.
func (self *ClientStrategy) SetInternalDohSettings(dohSettings *DohSettings) {
	if dohSettings == nil {
		dohSettings = DefaultDohSettings()
	}
	if self.settings.DisableCustomDohServers {
		dohSettings = builtInDohServerSettings(dohSettings)
	}
	// the lookups follow the policy's post quantum setting, as at construction
	dohSettings = keyExchangePolicyDohSettings(dohSettings, self.settings.KeyExchangePolicy)
	replacedCache := func() *DohCache {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		self.dohSettings = dohSettings
		if self.internalDohResolver == nil {
			return nil
		}
		return self.internalDohResolver.replaceCache(NewDohCache(internalDohSettings(dohSettings, self.internalDohResolver.domains)))
	}()
	// closed outside the lock: closing joins the requests in flight on it
	if replacedCache != nil {
		replacedCache.Close()
	}
}

// Builds a direct-only strategy from the settings this one was built with
// (NewDirectClientStrategy, unpinned): no extender, VLESS server or proxy, so a
// request reaches its destination from this host's own address. It takes the
// DoH settings in force here, which a user's bootstrap DoH servers replace on a
// running strategy (`SetInternalDohSettings`). The caller closes it.
func (self *ClientStrategy) newDirectClientStrategy(ctx context.Context) *ClientStrategy {
	baseSettings := self.baseSettings
	if baseSettings == nil {
		// a strategy a test built without the constructor
		baseSettings = self.settings
	}
	settings := *baseSettings
	settings.DohSettings = self.DohSettings()
	return NewDirectClientStrategy(ctx, &settings, 0)
}

// Builds the strategy of one window client pinned to an extender address
// (EXTENDER.md K10) from the settings this one was built with: the extender
// dialers of that address and nothing else -- no normal, resilient, VLESS,
// configured or alt dialer. It draws from the same directory, so the
// address's records, holds and in-use counts stay shared, and it takes the
// address's custom extender secret when the address is one, so a pin to the
// legacy private extender dials it as it is dialed today. It lives as long as
// `ctx`.
func (self *ClientStrategy) newPinnedExtenderClientStrategy(ctx context.Context, ip netip.Addr) *ClientStrategy {
	baseSettings := self.baseSettings
	if baseSettings == nil {
		// a strategy a test built without the constructor
		baseSettings = self.settings
	}
	settings := *baseSettings
	settings.DohSettings = self.DohSettings()
	settings.EnableNormal = false
	settings.EnableResilient = false
	settings.ExtenderConfigs = nil
	settings.DisableManualExtenders = true
	settings.VlessConfigs = nil
	settings.DisableVless = true
	settings.AltUrl = ""
	// one address is known, so there is no first sample to wait for (E4)
	settings.ExtenderInitialSampleTimeout = 0
	settings.pinnedExtenderIp = ip.Unmap()

	secret, custom := func() (string, bool) {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		for customIp, secret := range self.extenderIpSecrets {
			if customIp.Unmap() == settings.pinnedExtenderIp {
				return secret, true
			}
		}
		return "", false
	}()

	strategy := NewClientStrategy(ctx, &settings)
	strategy.mutex.Lock()
	strategy.pinnedExtenderSecret = secret
	strategy.pinnedExtenderCustom = custom
	strategy.mutex.Unlock()
	return strategy
}

// nextConnectMaxLead caps how far the shared next-connect timestamp may run
// ahead of wall clock. Every cold dial advances the one shared timestamp by
// 100ms-1s, and before the cancel release below existed, a dialer whose pacing
// wait was cancelled never gave its step back — so rapid connect/disconnect
// cycles compounded the lead without bound. In the 2026-08-09 field capture,
// 12 window teardowns of ~10 exits each pushed the staircase 60+ seconds ahead
// of wall clock: every new exit was born 'transport down' (its dial slot was a
// minute in the future), cohorts of ~10 transport-downs expired at the 15s
// evaluation deadline, 0 connections were ever proven, and the replacements
// re-queued at the back of the same staircase — unbounded starvation where
// only the first connect cycle ever worked. The cancel release is the primary
// fix; this clamp is the backstop that bounds the damage of any reservation
// that still leaks: a new dialer never waits more than nextConnectMaxLead.
const nextConnectMaxLead = 10 * time.Second

// new connections should use next connect time to avoid flooding the network
// at once.
//
// The returned release gives this caller's reservation back to the staircase.
// It exists for exactly one situation: the caller's pacing wait was cancelled
// (its context ended) before it ever dialed, so the pacing step it reserved
// paces nobody — without the release the step stays consumed and every later
// caller queues behind a dial that will never happen (see nextConnectMaxLead
// for the field failure this produced). A caller that goes on to dial must NOT
// call release — a consumed step is correct pacing for a dial that happened.
// The release is idempotent and never nil, mirroring NextReconnectTime.
func (self *ClientStrategy) NextConnectTime() (time.Time, func()) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	now := time.Now()
	connectDelayRange := self.settings.MaxNextConnectDelay - self.settings.MinNextConnectDelay
	connectDelay := self.settings.MinNextConnectDelay
	if 0 < connectDelayRange {
		connectDelay += time.Duration(mathrand.Int64N(int64(connectDelayRange)))
	}
	nextConnectTime := self.nextConnectTime.Add(connectDelay)
	if nextConnectTime.Before(now) {
		nextConnectTime = now
	}
	if maxLead := now.Add(nextConnectMaxLead); maxLead.Before(nextConnectTime) {
		nextConnectTime = maxLead
	}
	self.nextConnectTime = nextConnectTime

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			// give back this caller's step. Later callers may have stacked
			// behind it; subtracting shifts them all one step earlier, which
			// is exactly the vacated slot closing up. When the returned time
			// was clamped (to now, or to the lead bound) this can under- or
			// over-release by at most one step; the read path re-clamps, so
			// the shared timestamp stays safe in both directions.
			self.nextConnectTime = self.nextConnectTime.Add(-connectDelay)
		})
	}
	return nextConnectTime, release
}

// NextReconnectTime is the scoped fast path of NextConnectTime for a caller
// whose transport was connected and just lost its connection.
//
// NextConnectTime advances ONE shared timestamp 100ms-1s per caller, which is
// the right shape for cold connects: a burst of brand-new connections
// staircases instead of stampeding the platform. After a network migration the
// same staircase is wrong -- every transport held a working connection seconds
// ago and every one of them must re-dial now, so ~8 necessary re-dials queue
// behind each other and the last waits multiple seconds for a connection the
// network could carry immediately. A reconnect burst is also not a stampede:
// its size is bounded by how many connections were up, and each caller dials
// once.
//
// So a caller that self-identifies as reconnecting draws a small INDEPENDENT
// jitter (ReconnectFastPathMaxDelay) that neither reads nor advances the
// shared timestamp. The fast path is capped at ReconnectFastPathLimit
// concurrent holders (a semaphore on the strategy) so the platform LB still
// never sees an unbounded herd; a caller past the cap falls back to the
// serialized path. The returned
// release func frees the slot and MUST be called once the dial attempt
// completes (success or failure); it is idempotent and never nil. Callers use
// this only for the FIRST dial after a lost connection -- retries after a
// failed reconnect go back through NextConnectTime, restoring the old pacing
// exactly when the platform itself is what is failing.
//
// The fast path bounds one device's burst, not the fleet's. A platform restart
// ends every device's connections in the same instant, so a platform
// transport whose connection died without a network change kick waits out its
// own spread before it asks for this time
// (PlatformTransportSettings.ReconnectJitter).
func (self *ClientStrategy) NextReconnectTime() (time.Time, func()) {
	// The staircase step taken past the cap is kept when the wait is
	// cancelled: this method's release contract is "dial attempt completed",
	// and handing back a pacing step after a dial that actually happened would
	// defeat the pacing. Such a leak is bounded by nextConnectMaxLead. The
	// platform transport gives the step back through nextReconnectTime.
	next, release, _ := self.nextReconnectTime()
	return next, release
}

// nextReconnectTime is NextReconnectTime with the staircase's cancel. A
// caller past the fast path's cap takes a staircase step, which cancel gives
// back when its wait ends before it dials, as NextConnectTime's release does.
// Within the cap, cancel does nothing and release frees the slot. Both are
// idempotent and never nil.
func (self *ClientStrategy) nextReconnectTime() (connectTime time.Time, release func(), cancel func()) {
	acquired := false
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.reconnectFastPathCount < self.settings.ReconnectFastPathLimit {
			self.reconnectFastPathCount += 1
			acquired = true
		}
	}()
	if !acquired {
		// over the cap: this burst is not small after all; serialize like any
		// other connect. NextConnectTime takes the mutex itself, so it must be
		// called with the lock released (done above).
		next, cancelStep := self.NextConnectTime()
		return next, func() {}, cancelStep
	}

	var releaseOnce sync.Once
	release = func() {
		releaseOnce.Do(func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			self.reconnectFastPathCount -= 1
		})
	}
	return time.Now().Add(self.reconnectFastPathJitter()), release, func() {}
}

// reconnectFastPathJitter is one draw of the fast path's independent jitter,
// uniform in [0, ReconnectFastPathMaxDelay); none when that is non-positive.
func (self *ClientStrategy) reconnectFastPathJitter() time.Duration {
	if maxDelay := self.settings.ReconnectFastPathMaxDelay; 0 < maxDelay {
		return time.Duration(mathrand.Int64N(int64(maxDelay)))
	}
	return 0
}

// The weight of each dialer an eval may use. `webSocketOnly` drops the
// api-only dialers, which is every dialer with no websocket dialer (L4).
func (self *ClientStrategy) dialerWeights(webSocketOnly bool) map[*clientDialer]float32 {
	weights, _ := self.dialerWeightsUnlimited(webSocketOnly)
	return weights
}

// NextKickReconnectTime is the reconnect fast path for the re-dial a network
// change asked for: the same small independent jitter, on slots of its own. A
// kick re-dials each live transport once, so the burst is bounded by the
// transports on this strategy, and the fast path's cap would stagger the
// window's exits behind each other on the staircase -- the delay the kick
// exists to remove. KickReconnectLimit sits above that count and only bounds
// a growth in transports per device; a caller past it takes the ordinary
// reconnect path (NextReconnectTime). The release contract is
// NextReconnectTime's: call it once the dial attempt completes.
func (self *ClientStrategy) NextKickReconnectTime() (time.Time, func()) {
	next, release, _ := self.nextKickReconnectTime()
	return next, release
}

// nextKickReconnectTime is NextKickReconnectTime with the cancel of
// nextReconnectTime, which a caller past the kick cap falls back to.
func (self *ClientStrategy) nextKickReconnectTime() (connectTime time.Time, release func(), cancel func()) {
	acquired := false
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if limit := self.settings.KickReconnectLimit; limit <= 0 || self.kickReconnectCount < limit {
			self.kickReconnectCount += 1
			acquired = true
		}
	}()
	if !acquired {
		return self.nextReconnectTime()
	}

	var releaseOnce sync.Once
	release = func() {
		releaseOnce.Do(func() {
			self.mutex.Lock()
			defer self.mutex.Unlock()
			self.kickReconnectCount -= 1
		})
	}
	return time.Now().Add(self.reconnectFastPathJitter()), release, func() {}
}

// The weights of dialerWeights with every limited extender dialer left out
// (A12), which a dial would only be turned away by again, and the earliest
// time one of those stops being limited, zero when none is.
func (self *ClientStrategy) dialerWeightsUnlimited(webSocketOnly bool) (map[*clientDialer]float32, time.Time) {
	weights, limitedUntil, _ := self.dialerWeightsSnapshot(webSocketOnly)
	return weights, limitedUntil
}

// Captures membership and generation in one locked scope. The directory's
// temporary limits and path weights are still read outside the strategy lock.
func (self *ClientStrategy) dialerWeightsSnapshot(webSocketOnly bool) (map[*clientDialer]float32, time.Time, uint64) {
	var networkId string
	// the address of each extender dialer weighed, which reads its path weight
	extenderDialerIps := map[*clientDialer]netip.Addr{}
	weights, generation := func() (map[*clientDialer]float32, uint64) {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		networkId = self.currentNetworkId

		weights := map[*clientDialer]float32{}
		if self.closed {
			return weights, self.dialerGeneration
		}

		// read with the generation, which a change of the setting bumps
		alwaysUseExtenders := self.AlwaysUseExtenders()
		if len(self.extenderIpSecrets) == 0 {
			for dialer, _ := range self.dialers {
				if webSocketOnly && !dialer.supportsWebSocket() {
					continue
				}
				if alwaysUseExtenders && dialer.extenderConfig == nil {
					// every dial goes through an extender (E9): no normal,
					// resilient, VLESS or alt dialer is drawn
					continue
				}
				w := dialer.minimumWeight
				if self.scores == nil {
					w = dialer.Weight()
				}
				weights[dialer] = w
				if dialer.extenderConfig != nil {
					extenderDialerIps[dialer] = dialer.extenderConfig.Ip
				}
			}
		} else {
			for dialer, _ := range self.dialers {
				if dialer.IsExtender() {
					weights[dialer] = 1.0
					extenderDialerIps[dialer] = dialer.extenderConfig.Ip
				}
			}
		}
		return weights, self.dialerGeneration
	}()

	// Bias each dialer by what it has DELIVERED on the current network (decayed,
	// ttl-bounded, blended with any injected prior). The score is an external
	// object with its own lock, so it is consulted with the strategy lock
	// released; it is neutral (1.0) for a dialer with no verdicts and no prior,
	// so this leaves the race unchanged until delivery evidence accrues. A bare
	// test-constructed strategy has no scores and is skipped entirely.
	if self.scores != nil {
		for dialer := range weights {
			weights[dialer] *= self.scores.weight(networkId, dialer.dialerKey())
		}
	}

	// the directory is an external object, so the limits are read with no
	// lock held
	var limitedUntil time.Time
	for dialer := range weights {
		if !dialer.IsExtender() {
			continue
		}
		if dialerLimitedUntil := dialer.LimitedUntil(); !dialerLimitedUntil.IsZero() {
			delete(weights, dialer)
			if limitedUntil.IsZero() || dialerLimitedUntil.Before(limitedUntil) {
				limitedUntil = dialerLimitedUntil
			}
		}
	}

	// The path weight (EXTENDER.md E8): each extender dialer's weight times
	// how close its extender lies to this client's own path to the platform.
	// It multiplies rather than replaces, because the weight above is what the
	// dialer has delivered here and the path weight is where it lies, two
	// independent reasons: a dialer that delivers and lies on the path leads,
	// one that fails stays near its floor wherever it lies, and between
	// dialers that deliver alike the choice follows the owner's ratio. The
	// directory normalizes over the extenders weighed here, so the best placed
	// keeps its weight against the other dialers and no extender gains on
	// them; with no point for this client or the platform every factor is 1.
	// The directory is an external object, read with no lock held.
	if directory := self.settings.ExtenderDirectory; directory != nil {
		ips := []netip.Addr{}
		for dialer, ip := range extenderDialerIps {
			if _, ok := weights[dialer]; ok {
				ips = append(ips, ip)
			}
		}
		if 0 < len(ips) {
			pathWeights := directory.PathWeights(ips)
			for dialer, ip := range extenderDialerIps {
				if _, ok := weights[dialer]; ok {
					if pathWeight, ok := pathWeights[ip.Unmap()]; ok {
						weights[dialer] *= pathWeight
					}
				}
			}
		}
	}
	return weights, limitedUntil, generation
}

// Refreshes only a changed, usable generation. Each evaluator spends this
// allowance once; ordinary errors and repeated churn retain their backoff.
func (self *ClientStrategy) canRefreshRetiredSnapshot(generation uint64, webSocketOnly bool) bool {
	if self.ctx != nil && self.ctx.Err() != nil {
		return false
	}
	weights, _, currentGeneration := self.dialerWeightsSnapshot(webSocketOnly)
	return generation != currentGeneration && len(weights) != 0
}

type httpResult struct {
	response *http.Response

	// status string
	// statusCode int
	// header http.Header
	// trailer http.Header
	bodyBytes []byte
}

type evalResult struct {
	dialer     *clientDialer
	dialerInfo *DialerInfo
	wsConn     *websocket.Conn
	h1Conn     H1MessageConn
	// the connection of a dial that sends nothing on it (dialDirectProbe)
	probeConn net.Conn
	terminal  bool
	err       error
	// materialize is run only for the selected HTTP response. A canceled
	// parallel HTTP response is released by its attempt context instead.
	materialize func() error
	// the response's body was read to its end
	bodyRead bool
	// the pooled connection a GET's attempt was given, when the attempt failed
	// because it was dead (httpAttemptConn.died), else nil
	deadConn *clientHttpPoolConn
	// The acquired HTTP owner stays with the lazy result through response
	// consumption or cancellation, including results from removed dialers.
	httpPool *clientHttpPool
	// the auth observation's progress of the attempt (traceAuthPostAttempt),
	// nil when the request is not observed
	authProgress *authPostProgress

	httpResult
}

func readHttpResponseBody(response *http.Response, maxBytes int64) ([]byte, error) {
	if response == nil || response.Body == nil {
		return nil, fmt.Errorf("http response has no body")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultClientStrategySettings().MaxHttpResponseBodyBytes
	}
	if maxBytes < response.ContentLength {
		return nil, fmt.Errorf(
			"%w: content length %d, limit %d",
			ErrHttpResponseBodyTooLarge,
			response.ContentLength,
			maxBytes,
		)
	}

	// Keep the lookahead bounded when the largest signed limit has no successor.
	readLimit := maxBytes
	if readLimit < math.MaxInt64 {
		readLimit += 1
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(response.Body, readLimit))
	if err != nil {
		return nil, err
	}
	if maxBytes < int64(len(bodyBytes)) {
		return nil, fmt.Errorf("%w: limit %d", ErrHttpResponseBodyTooLarge, maxBytes)
	}
	return bodyBytes, nil
}

func httpResponseContextCanceled(ctx context.Context, response *http.Response) bool {
	return ctx.Err() != nil ||
		(response != nil &&
			response.Request != nil &&
			response.Request.Context().Err() != nil)
}

// releaseHttpResponseBody explicitly closes a live response. Once its request
// context is canceled, net/http owns HTTP/1 connection or HTTP/2 stream cleanup
// and the body reference is dropped without entering a potentially blocking
// HTTP/2 Close.
func releaseHttpResponseBody(ctx context.Context, response *http.Response) {
	if response == nil || response.Body == nil {
		return
	}
	body := response.Body
	response.Body = nil
	if httpResponseContextCanceled(ctx, response) {
		return
	}
	body.Close()
}

func newEvalResultFromHttpResponse(response *http.Response, err error, maxBodyBytes int64) *evalResult {
	result := &evalResult{
		err: err,
		httpResult: httpResult{
			response: response,
		},
	}
	if err == nil && (response == nil || response.Body == nil) {
		result.err = fmt.Errorf("http response has no body")
	} else if err == nil {
		result.materialize = func() error {
			// Ownership stays with evalResult until the read outcome is known.
			// A canceled read must not enter a synchronous HTTP/2 Body.Close.
			bodyBytes, readErr := readHttpResponseBody(response, maxBodyBytes)
			if readErr == nil {
				result.bodyBytes = bodyBytes
				result.bodyRead = true
			}
			return readErr
		}
	}
	return result
}

func (self *evalResult) Selected() *evalResult {
	if self.materialize != nil {
		self.err = self.materialize()
		self.materialize = nil
	}
	return self
}

// Close synchronously releases a live result. Canceled HTTP results must use
// discardAfterContextCancellation because their transport already owns cleanup.
func (self *evalResult) Close() {
	defer self.releaseHttpClient()
	self.materialize = nil
	if self.probeConn != nil {
		self.probeConn.Close()
		self.probeConn = nil
	}
	if self.h1Conn != nil {
		self.h1Conn.Close()
		self.h1Conn = nil
	} else if self.wsConn != nil {
		wsConn := self.wsConn
		self.wsConn = nil
		wsConn.Close()
		// if wsConn is set, the response does not need to be closed
		// https://pkg.go.dev/github.com/gorilla/websocket#Dialer.DialContext
	} else if self.response != nil && self.response.Body != nil {
		body := self.response.Body
		self.response.Body = nil
		body.Close()
	}
}

// closeCanceledHttpResponseBody closes the unread body of an HTTP/2 answer
// whose request context has ended, and returns before it is closed.
//
// The end of the context resets the stream, but net/http gives the bytes that
// came and were not read back to the connection's receive window, which all
// its requests share, only as the body is read or closed. A body dropped
// unread kept them for the connection's life: with a window of 448 KiB, a
// 28-MiB budget's, and the initial 64 KiB, 12 answers of 100 KiB canceled
// while they waited for the body share, or 300 of 2 KiB that lost a race, left
// no window, and every later answer on the connection ended at its request's
// timeout (measured 2026-12-22).
//
// Close can wait (net/http of Go 1.27.5, transportResponseBody.Close): it
// sends the window update under the connection's write mutex, which a write
// to a socket that takes no bytes holds. So nothing waits for it here. Its
// own wait ends with that write: once no byte moved for WriteByteTimeout
// (nativeHttp2Config), or as the connection closes, its pool's drain
// included, and every write after it fails at once. A request's headers take
// the same mutex, so meanwhile no request is sent on the connection: the
// closes that wait are at most the answers it had in flight. Each has dropped
// its unread bytes before it waits, and holds a goroutine and net/http's
// stream, with the request's ended context, as net/http's own goroutine does
// for a canceled stream still open.
func closeCanceledHttpResponseBody(body io.ReadCloser) {
	if observed, ok := body.(*strategyDeliveryBody); ok {
		body = observed.ReadCloser
	}
	go HandleError(func() {
		body.Close()
	})
}

// discardAfterContextCancellation releases a result after the request context
// used to create it has already been canceled. net/http owns HTTP
// stream/connection cancellation through that context, except for the
// connection's receive window that an unread HTTP/2 answer holds: closing its
// body gives that back, apart from the caller, since the close can wait for
// the connection (closeCanceledHttpResponseBody). A WebSocket has escaped its
// handshake context once DialContext returns, so it still needs an explicit
// close.
func (self *evalResult) discardAfterContextCancellation() {
	defer self.releaseHttpClient()
	self.materialize = nil
	if self.probeConn != nil {
		self.probeConn.Close()
		self.probeConn = nil
	}
	if self.h1Conn != nil {
		self.h1Conn.Close()
		self.h1Conn = nil
	}
	if self.wsConn != nil {
		wsConn := self.wsConn
		self.wsConn = nil
		wsConn.Close()
	}
	if self.response != nil {
		body := self.response.Body
		self.response.Body = nil
		if body != nil && self.response.ProtoMajor == 2 && !self.bodyRead {
			closeCanceledHttpResponseBody(body)
		}
	}
}

// Transfers a removed or reset client's final idle sweep to result cleanup,
// after the selected body was consumed or its attempt was canceled.
func (self *evalResult) releaseHttpClient() {
	if self.httpPool != nil {
		httpPool := self.httpPool
		self.httpPool = nil
		httpPool.release()
	}
}

// releaseAfterUse closes an ordinary live response, but lets net/http finish
// cleanup when either the evaluation or response request context was canceled.
// The response context also catches a timeout derived internally by http.Client.
func (self *evalResult) releaseAfterUse(ctx context.Context) {
	if httpResponseContextCanceled(ctx, self.response) {
		self.discardAfterContextCancellation()
		return
	}
	self.Close()
}

// materializeHttpResult returns the response body already read when the
// strategy selected this result.
func materializeHttpResult(result *evalResult) (*httpResult, error) {
	defer result.releaseAfterUse(context.Background())
	return &result.httpResult, result.err
}

// Give each synchronous route an equal share of the remaining deadline while
// retaining one share for parallel discovery/fallback. A route remembered as
// successful may have become a black hole; it must not consume the request's
// entire deadline before another route is allowed to run.
func preferredEvalAttemptContext(
	ctx context.Context,
	remainingAttemptCount int,
) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok || remainingAttemptCount <= 0 {
		return context.WithCancel(ctx)
	}
	remainingTimeout := time.Until(deadline)
	if remainingTimeout <= 0 {
		attemptCtx, attemptCancel := context.WithCancel(ctx)
		attemptCancel()
		return attemptCtx, func() {}
	}
	attemptTimeout := remainingTimeout / time.Duration(remainingAttemptCount+1)
	return context.WithTimeout(ctx, attemptTimeout)
}

// Reserve fallback time while establishing a preferred HTTP route. Once the
// request was written, server work and response reading use the unchanged
// overall deadline; repeatedly canceling a valid slow POST can amplify its
// side effects. No request progress still gives another route its turn.
func preferredHttpAttemptContext(
	ctx context.Context,
	remainingAttemptCount int,
) (context.Context, context.CancelFunc) {
	attemptCtx, attemptTimer, attemptCancel := httpAttemptContextWithDialBudget(ctx, remainingAttemptCount)
	if attemptTimer != nil {
		attemptCtx = httptrace.WithClientTrace(attemptCtx, &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) {
				if info.Err == nil {
					attemptTimer.Stop()
				}
			},
		})
	}
	return attemptCtx, attemptCancel
}

// A route has a share of the remaining time to make progress. The caller can
// stop the share timer when delivery becomes possible.
func httpAttemptContextWithDialBudget(
	ctx context.Context,
	remainingAttemptCount int,
) (context.Context, *time.Timer, context.CancelFunc) {
	attemptCtx, attemptCancel := context.WithCancel(ctx)
	deadline, ok := ctx.Deadline()
	if !ok || remainingAttemptCount <= 0 {
		return attemptCtx, nil, attemptCancel
	}
	attemptTimeout := time.Until(deadline) / time.Duration(remainingAttemptCount+1)
	attemptTimer := time.AfterFunc(max(time.Duration(0), attemptTimeout), attemptCancel)
	return attemptCtx, attemptTimer, func() {
		attemptTimer.Stop()
		attemptCancel()
	}
}

// The current network's private id (net_strategy_score.go).
func (self *ClientStrategy) networkIdSnapshot() string {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.currentNetworkId
}

// Whether a last-resort dialer last won a race on the network, so that it
// starts there with the other dialers.
func (self *ClientStrategy) lastResortWonOn(networkId string) bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.lastResortWonNetworkSet && self.lastResortWonNetworkId == networkId
}

// A race on the network selected the dialer: a last-resort dialer's win marks
// the network, where it then starts with the others, and any other dialer's
// win clears the mark.
func (self *ClientStrategy) noteRaceWinner(networkId string, dialer *clientDialer) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if dialer.lastResort {
		self.lastResortWonNetworkId = networkId
		self.lastResortWonNetworkSet = true
	} else if self.lastResortWonNetworkSet && self.lastResortWonNetworkId == networkId {
		self.lastResortWonNetworkId = ""
		self.lastResortWonNetworkSet = false
	}
}

// The error of a last-resort dial whose evaluator returned no result.
var errLastResortNoResult = errors.New("the last-resort dial returned no result")

// parallelEval races the dialers of one request. `webSocketOnly` restricts it
// to the dialers that can carry a websocket, which is what a platform dial
// needs and an api request does not (L4).
func (self *ClientStrategy) parallelEval(ctx context.Context, webSocketOnly bool, eval func(ctx context.Context, dialer *clientDialer) *evalResult) *evalResult {
	return self.parallelEvalWithAttemptContext(ctx, webSocketOnly, eval, preferredEvalAttemptContext)
}

// Only the preferred synchronous phase needs a private route slice. Cold
// parallel candidates already share the original remaining request deadline.
func (self *ClientStrategy) parallelEvalWithAttemptContext(
	ctx context.Context,
	webSocketOnly bool,
	eval func(context.Context, *clientDialer) *evalResult,
	attemptContext func(context.Context, int) (context.Context, context.CancelFunc),
) *evalResult {
	return self.parallelEvalWithRouteHedge(ctx, webSocketOnly, eval, attemptContext, 0, false)
}

func (self *ClientStrategy) parallelEvalWithRouteHedge(
	ctx context.Context,
	webSocketOnly bool,
	eval func(context.Context, *clientDialer) *evalResult,
	attemptContext func(context.Context, int) (context.Context, context.CancelFunc),
	preferredHedgeDelay time.Duration,
	getRace bool,
) (selected *evalResult) {
	// Ordinary ordering (GET can retain the first preferred attempt while
	// allowing known alternatives to race after its establishment head start):
	// 1. try all dialers that previously worked sequentially
	// 2. try dialers that previously failed in parallel blocks
	// 3. expand the extenders and try new extenders in parallel blocks
	//
	// A GET whose preferred route has been silent gets one copy on the next
	// route when it has no answer at the silent-route head start, written or
	// not, and the route stayed silent; a copy that fails while the preferred
	// attempt is out gives way to the next route (net_http_silent_route.go).
	//
	// The last-resort dialers (alt whodis, L4) take no part in that order.
	// Their handshake is the slowest, about 0.4 to 1 s for whodis, and a
	// faster dialer's win ended it, so alt's front waited out its idle
	// timeout for nearly every one (2026-11-21). A last resort starts late,
	// beside the dialers still out: once AltWhodisLateStart passes with none
	// of the round's others connected (none has written its request), or at
	// once when they have all failed. On a network where it last won a race
	// it starts with them, and another dialer's win clears that. So a network
	// whose other dialers connect within the delay never dials it, and one
	// where only whodis works connects in about the delay and one whodis
	// handshake, on its first request.
	//
	// A started last resort never ends for another dialer's win or the
	// caller's end: it runs to its own end, the request's deadline or the
	// strategy's close, and the call does not wait for it. When the race ends
	// without it, an attempt still dialing that has heard nothing from alt for
	// AltWhodisRaceStallTimeout ends then, to free its socket; one hearing
	// alt goes on, and its result is released.
	//
	// An api race (not webSocketOnly) keeps its bounds (net_http_api_race.go):
	// at most ApiRaceRouteMaxCount routes at once, every attempt beyond the
	// request's first, a last resort's included, holding one of the
	// strategy's copy slots, and an attempt that has not written its request
	// giving its place to a route that waits, after ApiRaceStallTimeout to an
	// untried one and after ApiRaceTurnTimeout to one that gave its own. For a
	// GET's race (`getRace`) a route that answered on the network is warm
	// (dialerWarm), and one that answered since the round began launches
	// first. Every other race, a POST's hello race included, reads delivery
	// alone: an answer never stands in for a POST's hello.

	handleCtx, handleCancel := context.WithTimeout(ctx, apiRequestTimeout(ctx, self.settings.RequestTimeout))
	bounds := newApiRaceBounds(self, webSocketOnly)
	// Every parallel attempt remains owned by this call until its eval stack
	// returns. Cancellation only asks a dial to stop; it is not completion.
	// Register before launch so cleanup never races Wait with a later Add.
	var workerWaitGroup sync.WaitGroup
	startWorker := func(run func(), handlers ...any) {
		workerWaitGroup.Add(1)
		go func() {
			defer workerWaitGroup.Done()
			HandleError(run, handlers...)
		}()
	}
	// merge handleCtx with self.ctx. A registration on self.ctx rather than a
	// goroutine parked for the call: the callback starts only if the strategy
	// is canceled first, and is then joined like a worker.
	workerWaitGroup.Add(1)
	stopStrategyCancel := context.AfterFunc(self.ctx, func() {
		defer workerWaitGroup.Done()
		handleCancel()
	})
	defer func() {
		// true means the callback never started and now never will
		if stopStrategyCancel() {
			workerWaitGroup.Done()
		}
		handleCancel()
		workerWaitGroup.Wait()
		bounds.close()
	}()

	// E4: a cold start gives the network client a bounded moment to land its
	// first feed sample, so the first dial can use the extenders it is about
	// to learn instead of racing them
	self.waitForExtenderInitialSample(handleCtx)

	out := make(chan apiRaceOutcome)

	// Whether a dialer other than the last resort has connected in this
	// round: written its request, which takes a connection on every carrier.
	// Traced only in a round with a last resort to start.
	var roundConnected atomic.Bool
	var traceConnected atomic.Bool
	evalDialer := func(evalCtx context.Context, dialer *clientDialer) *evalResult {
		if traceConnected.Load() {
			// a trace of its own: WithClientTrace composes into the one it is given
			evalCtx = httptrace.WithClientTrace(evalCtx, &httptrace.ClientTrace{
				WroteHeaders: func() { roundConnected.Store(true) },
			})
		}
		// a platform transport's dial: the attempt holds its memory in the
		// dial's ledger while it dials, waiting its turn while the ledger is
		// full (net_http_dial_attempt_memory.go)
		return dialAttemptMemoryFrom(evalCtx).eval(evalCtx, dialer, eval)
	}

	// The last resort's attempts. Each is this goroutine's once its result
	// is received, and its own goroutine's until then.
	type lateAttempt struct {
		ctx    context.Context
		cancel func()
		// what the attempt's dial has heard from alt (quic_dial_race.go)
		clock *quicDialReceiveClock
		// the attempt wrote its request: its dial is done
		connected atomic.Bool
		received  bool
		// it holds a copy slot (apiRaceBounds), which it gives back as it ends
		copy bool
	}
	type lateResult struct {
		attempt *lateAttempt
		result  *evalResult
	}
	lateOut := make(chan lateResult)
	callDone := make(chan struct{})
	lateAttempts := []*lateAttempt{}
	latePending := 0
	// a late result found the dialer retired (canRefreshRetiredSnapshot)
	lateRetired := false
	var lateWinner *lateAttempt
	// the current round's network
	var networkId string
	// the preferred route of the current round, once a silent-route copy of
	// the GET went out beside it
	var silentCopyDialer *clientDialer
	// the preferred route of the current round, once it missed its GET head
	// start unwritten
	var headStartMissedDialer *clientDialer
	// the regular attempts out, which a result received takes back
	var p int
	// the regular attempts the round launched, which no result takes back
	var launchedCount int
	// the round has tried every route it has (its drain)
	regularDone := false
	// the routes that wait for a place (launchWaiting)
	var waitingRoutes []*apiRaceRoute
	defer func() {
		close(callDone)
		// an attempt still dialing that has heard nothing from alt for the
		// stall timeout ends with the race; any other goes on
		stallTimeout := self.settings.AltWhodisRaceStallTimeout
		now := time.Now()
		for _, attempt := range lateAttempts {
			if attempt.received || attempt.connected.Load() || stallTimeout <= 0 {
				continue
			}
			if !now.Before(attempt.clock.silentSince().Add(stallTimeout)) {
				attempt.cancel()
			}
		}
		if lateWinner != nil {
			lateWinner.cancel()
		}
		if selected != nil && selected.err == nil && selected.dialer != nil {
			self.noteRaceWinner(networkId, selected.dialer)
			self.noteExtenderReached(selected.dialer)
			if silentCopyDialer != nil {
				// the copies lost when the route they hedged answered
				self.noteSilentRouteCopies(silentCopyDialer, selected.dialer != silentCopyDialer)
			}
			if headStartMissedDialer != nil && selected.dialer != headStartMissedDialer {
				// another route answered while it could not write the GET
				self.forgetDialerAnswer(headStartMissedDialer)
			}
		}
	}()
	// a last resort's attempt in the request's own place
	lateOwnPlace := false
	startLateAttempt := func(dialer *clientDialer, withCopy bool) {
		// the request's deadline, which the attempt keeps without its cancel
		deadline, _ := handleCtx.Deadline()
		if !withCopy {
			lateOwnPlace = true
		}
		attempt := &lateAttempt{clock: newQuicDialReceiveClock(nil), copy: withCopy}
		attemptCtx, attemptCancel := context.WithDeadline(context.WithoutCancel(handleCtx), deadline)
		stopStrategyClose := context.AfterFunc(self.ctx, attemptCancel)
		attempt.cancel = func() {
			stopStrategyClose()
			attemptCancel()
		}
		attemptCtx = httptrace.WithClientTrace(attemptCtx, &httptrace.ClientTrace{
			WroteHeaders: func() { attempt.connected.Store(true) },
		})
		attempt.ctx = withQuicDialReceiveClock(attemptCtx, attempt.clock)
		lateAttempts = append(lateAttempts, attempt)
		latePending += 1
		go HandleError(func() {
			// as every attempt, it holds its memory in a platform
			// transport dial's ledger (net_http_dial_attempt_memory.go)
			result := func() *evalResult {
				if attempt.copy {
					// its copy slot goes back as it ends, whoever hears of it
					defer bounds.releaseCopySlot()
				}
				return dialAttemptMemoryFrom(attempt.ctx).eval(attempt.ctx, dialer, eval)
			}()
			if result == nil {
				result = &evalResult{err: errLastResortNoResult}
			}
			result.dialer = dialer
			select {
			case lateOut <- lateResult{attempt: attempt, result: result}:
			case <-callDone:
				// the race ended without it: its result is no one's
				result.releaseAfterUse(attempt.ctx)
				attempt.cancel()
			}
		})
	}
	// A received last-resort result: a win to return, or a failure released.
	handleLate := func(late lateResult) *evalResult {
		latePending -= 1
		late.attempt.received = true
		if !late.attempt.copy {
			lateOwnPlace = false
		}
		lateRetired = lateRetired || late.result.err == errClientDialerRetired
		if late.result.Selected().err == nil || late.result.terminal {
			lateWinner = late.attempt
			if self.log.V(2).Enabled() {
				self.log.Infof("[net][p]select last resort: %s\n", late.result.dialer.String())
			}
			return late.result
		}
		if self.log.V(2).Enabled() {
			self.log.Infof("[net][p]select last resort: %s = %s\n", late.result.dialer.String(), late.result.err)
		}
		late.result.releaseAfterUse(late.attempt.ctx)
		late.attempt.cancel()
		return nil
	}
	// the current round's last-resort dialers, and their start
	lastResortDialers := []*clientDialer{}
	lateStarted := false
	var lateDue <-chan time.Time
	// the round's last resorts that came due and wait for a copy slot
	lateQueue := []*clientDialer{}
	// A last resort's attempt is a copy, but in the request's own place once
	// the round has no other attempt out and none left to launch.
	lateNeedsCopy := func() bool {
		return bounds.active() && (!regularDone || 0 < p || lateOwnPlace)
	}
	// starts the queued last resorts while each has its place
	startQueuedLate := func() {
		for 0 < len(lateQueue) {
			withCopy := lateNeedsCopy()
			if withCopy && !bounds.tryCopySlot() {
				return
			}
			dialer := lateQueue[0]
			lateQueue = lateQueue[1:]
			startLateAttempt(dialer, withCopy)
		}
	}
	startRoundLate := func() {
		if lateStarted || len(lastResortDialers) == 0 {
			return
		}
		lateStarted = true
		lateDue = nil
		lateQueue = append(lateQueue, lastResortDialers...)
		startQueuedLate()
	}
	// the late start came due: unless one of the others connected
	lateStartDue := func() {
		lateDue = nil
		if !roundConnected.Load() {
			startRoundLate()
		}
	}
	// whether a route answered or delivered on the network, for a GET's race
	routeWarm := func(dialer *clientDialer) bool {
		return getRace && bounds.active() && self.dialerWarm(dialer, getRace)
	}
	// the evidence a GET's race read the waiting routes by
	var evidenceSeen uint64
	// The next of the waiting routes, nil for none: one that answered on the
	// network, then one untried, then by the turn each has had, each in the
	// order it came. Reads the routes only when the strategy's evidence
	// changed.
	nextRoute := func() *apiRaceRoute {
		if len(waitingRoutes) == 0 {
			return nil
		}
		if getRace && bounds.active() {
			if generation := self.evidenceGeneration(); generation != evidenceSeen {
				evidenceSeen = generation
				for _, route := range waitingRoutes {
					route.warm = routeWarm(route.dialer)
				}
			}
		}
		slices.SortStableFunc(waitingRoutes, func(a *apiRaceRoute, b *apiRaceRoute) int {
			if a.warm != b.warm {
				if a.warm {
					return -1
				}
				return 1
			}
			return int(a.turn) - int(b.turn)
		})
		return waitingRoutes[0]
	}
	// Waits for the next result of a dialer other than the last resort,
	// starting the last resort when due and receiving its results meanwhile,
	// starting the queued last resorts as copy slots free, and canceling the
	// attempt whose place goes to the next route that waits (stalledAttempt).
	// While `copyWanted`, a copy slot taken for the next launch ends the wait
	// (copied). ended is set when the request ends, or the last resort won
	// (won).
	receive := func(copyWanted bool) (outcome apiRaceOutcome, won *evalResult, ended bool, copied bool) {
		for {
			startQueuedLate()
			var stallDue <-chan time.Time
			var stallTimer *time.Timer
			stalledAttempt, lookTime := bounds.stalledAttempt(nextRoute(), getRace, routeWarm)
			if stalledAttempt != nil {
				// false when it ended first: its outcome is on its way
				bounds.replace(stalledAttempt)
			} else if !lookTime.IsZero() {
				stallTimer = time.NewTimer(max(0, time.Until(lookTime)))
				stallDue = stallTimer.C
			}
			lateWanted := 0 < len(lateQueue)
			done := false
			select {
			case <-handleCtx.Done():
				ended, done = true, true
			case <-lateDue:
				lateStartDue()
			case late := <-lateOut:
				if won = handleLate(late); won != nil {
					ended, done = true, true
				}
			case outcome = <-out:
				done = true
			case bounds.copySlotChannel(copyWanted || lateWanted) <- struct{}{}:
				if lateWanted {
					dialer := lateQueue[0]
					lateQueue = lateQueue[1:]
					startLateAttempt(dialer, true)
				} else {
					copied, done = true, true
				}
			case <-stallDue:
				// looks again
			}
			if stallTimer != nil {
				stallTimer.Stop()
			}
			if done {
				return
			}
		}
	}
	// receive without waiting, for the last resort's start or results that
	// came due while a serial attempt ran
	pollLate := func() *evalResult {
		startQueuedLate()
		for {
			select {
			case <-lateDue:
				lateStartDue()
			case late := <-lateOut:
				if won := handleLate(late); won != nil {
					return won
				}
			default:
				return nil
			}
		}
	}

	// a platform transport's h1 dial paces its attempts: one, and a spare
	// beside it once it stalls, in place of the block (net_http_dial_spare.go)
	spare := newH1DialSpare(h1DialTimingFromContext(ctx))
	// the attempt ends (endAttempt) once it is done, before the race hears of it
	runWithContext := func(evalCtx context.Context, ticket uint64, attempt *apiRaceAttempt) {
		dialer := attempt.route.dialer
		success := false
		ended := false
		endOnce := func() {
			if !ended {
				ended = true
				bounds.endAttempt(attempt)
			}
		}
		defer func() {
			endOnce()
			if !success {
				select {
				case out <- apiRaceOutcome{attempt: attempt}:
				case <-handleCtx.Done():
				}
			}
		}()
		attemptCtx, attemptEnd, ok := spare.acquire(evalCtx, ticket)
		if !ok {
			return
		}
		var result *evalResult
		func() {
			// the attempt gives up its place even when the dialer panics. Its
			// end reads the result as it came back: only the receiver reads the
			// body of the http response it selects (evalResult.materialize)
			defer func() {
				attemptEnd(result != nil && (result.err == nil || result.terminal))
			}()
			result = evalDialer(attemptCtx, dialer)
		}()
		if result == nil {
			return
		}

		result.dialer = dialer
		endOnce()
		select {
		case out <- apiRaceOutcome{attempt: attempt, result: result}:
			success = true
		case <-handleCtx.Done():
			result.discardAfterContextCancellation()
		}
	}
	// whether the request went again at once after a dead connection, and until
	// that attempt's launch its route and the connection
	redialed := false
	var redialDialer *clientDialer
	var deadConn *clientHttpPoolConn
	// Launches the route's attempt in baseCtx, holding a copy slot already
	// taken when withCopy, its place in the pacing taken now.
	launchWithContext := func(baseCtx context.Context, route *apiRaceRoute, withCopy bool) {
		if deadConn != nil && route.dialer == redialDialer {
			baseCtx = withDeadConn(baseCtx, deadConn)
			deadConn = nil
		}
		ticket := spare.ticket()
		attemptCtx, attempt := bounds.newAttempt(baseCtx, route, withCopy)
		p += 1
		launchedCount += 1
		startWorker(func() {
			runWithContext(attemptCtx, ticket, attempt)
		})
	}
	launch := func(route *apiRaceRoute, withCopy bool) {
		launchWithContext(handleCtx, route, withCopy)
	}
	retirementRefreshed := false
	// Whether the route of the attempt that ended in result goes back among the
	// untried, first in line: a GET's whose pooled connection was dead, once a
	// request (net_http_dead_connection.go).
	redial := func(result *evalResult) bool {
		if redialed || result == nil || result.deadConn == nil {
			return false
		}
		redialed = true
		redialDialer = result.dialer
		deadConn = result.deadConn
		return true
	}

	// keep trying as long as there is time left
	for {
		select {
		case <-handleCtx.Done():
			return nil
		default:
		}

		reconnect := NewReconnect(self.settings.ReconnectTimeout)
		if self.reconnectFactory != nil {
			reconnect = self.reconnectFactory(self.settings.ReconnectTimeout)
		}
		retiredSnapshot := false
		silentCopyDialer = nil

		self.collapseExtenderDialers()

		p = 0
		launchedCount = 0
		regularDone = false
		lateQueue = nil
		headStartMissedDialer = nil
		waitingRoutes = nil
		evidenceSeen = self.evidenceGeneration()
		// Launches the next of the waiting routes, which the caller knows there
		// is.
		launchNext := func(withCopy bool) {
			route := nextRoute()
			waitingRoutes = waitingRoutes[1:]
			launch(route, withCopy)
		}
		// Launches the waiting routes in their order (nextRoute), each once the
		// request has a free place (routeMaxCount) and, past its first attempt,
		// a copy slot, or in the place of an attempt that gave way to it, and
		// receives the round's results meanwhile, while `more`. The route of an
		// attempt that gave its place waits again. Returns the call's result
		// and true when the call ends: a win, the request's end, or the last
		// resort's win.
		launchWaiting := func(more func() bool) (*evalResult, bool) {
			for more() {
				free := 0 < len(waitingRoutes) && p < bounds.routeMaxCount
				if free {
					withCopy := bounds.needsCopy(p)
					if !withCopy || bounds.tryCopySlot() {
						launchNext(withCopy)
						continue
					}
				}
				outcome, won, ended, copied := receive(free)
				if ended {
					return won, true
				}
				if copied {
					// free, so a route waits
					launchNext(true)
					continue
				}
				p -= 1
				result := outcome.result
				gavePlace := bounds.received(outcome.attempt)
				retired := result != nil && result.err == errClientDialerRetired
				retiredSnapshot = retiredSnapshot || retired
				if result != nil {
					if result.Selected().err == nil || result.terminal {
						if self.log.V(2).Enabled() {
							self.log.Infof("[net][p]select: %s\n", result.dialer.String())
						}
						if gavePlace && outcome.attempt.copy {
							// it won as it was canceled: no route takes its place
							bounds.releaseCopySlot()
						}
						return result, true
					}
					if self.log.V(2).Enabled() {
						self.log.Infof("[net][p]select: %s = %s\n", result.dialer.String(), result.err)
					}
					result.releaseAfterUse(handleCtx)
				}
				if !gavePlace && redial(result) {
					waitingRoutes = slices.Insert(waitingRoutes, 0, &apiRaceRoute{dialer: result.dialer})
				}
				if gavePlace {
					if !retired {
						// it may have answered another request while it was out
						route := outcome.attempt.route
						route.warm = routeWarm(route.dialer)
						waitingRoutes = append(waitingRoutes, route)
					}
					if 0 < len(waitingRoutes) {
						launchNext(outcome.attempt.copy)
					} else if outcome.attempt.copy {
						bounds.releaseCopySlot()
					}
				}
			}
			return nil, false
		}
		// Launches the dialers, after those that answered on the network and
		// before the routes tried already, until none is left untried.
		launchAll := func(dialers []*clientDialer) (*evalResult, bool) {
			for _, dialer := range dialers {
				waitingRoutes = append(waitingRoutes, &apiRaceRoute{
					dialer: dialer,
					warm:   routeWarm(dialer),
				})
			}
			return launchWaiting(func() bool {
				return slices.ContainsFunc(waitingRoutes, func(route *apiRaceRoute) bool {
					return route.turn == apiRaceTurnNone
				})
			})
		}

		networkId = self.networkIdSnapshot()
		dialerWeights, limitedUntil, dialerGeneration := self.dialerWeightsSnapshot(webSocketOnly)
		dialerCount := len(dialerWeights)
		// the last resort starts late, or with the others where it last won
		lastResortDialers = []*clientDialer{}
		for dialer := range dialerWeights {
			if dialer.lastResort {
				lastResortDialers = append(lastResortDialers, dialer)
				delete(dialerWeights, dialer)
			}
		}
		slices.SortStableFunc(lastResortDialers, func(a *clientDialer, b *clientDialer) int {
			return a.priority - b.priority
		})
		lateStarted = false
		lateDue = nil
		lateRetired = false
		roundConnected.Store(false)
		traceConnected.Store(0 < len(lastResortDialers))
		if 0 < len(lastResortDialers) {
			if self.settings.AltWhodisLateStart <= 0 || self.lastResortWonOn(networkId) {
				startRoundLate()
			} else {
				lateDue = time.After(self.settings.AltWhodisLateStart)
			}
		}

		if 0 < len(dialerWeights) {
			serialDialers := []*clientDialer{}
			parallelDialers := []*clientDialer{}

			dialers := slices.Collect(maps.Keys(dialerWeights))
			self.shuffleDialers(dialers, dialerWeights)

			for _, dialer := range dialers {
				if self.dialerWarm(dialer, getRace) {
					serialDialers = append(serialDialers, dialer)
				} else {
					parallelDialers = append(parallelDialers, dialer)
				}
			}

			// WeightedShuffle(serialDialers, dialerWeights)
			slices.SortStableFunc(serialDialers, func(a *clientDialer, b *clientDialer) int {
				return a.priority - b.priority
			})
			if preferredHedgeDelay > 0 && bounds.routeMaxCount > 1 &&
				len(serialDialers) > 0 && len(serialDialers)+len(parallelDialers) > 1 {
				// Retain one preferred attempt while exposing alternatives after
				// a bounded head start. Canceling it at the head-start boundary
				// would misclassify a slow but valid mobile handshake as failed.
				headStartDelay := preferredHedgeDelay
				// The silent-route hedge (net_http_silent_route.go): a GET on a
				// preferred route that has been silent, still unanswered at
				// its head start, written or not, gets one copy on the next
				// route if the route stayed silent.
				silentHedgeDelay := self.settings.SilentRouteHedgeDelay
				if deadline, ok := handleCtx.Deadline(); ok {
					// A caller with less than the configured head start still
					// retains the ordinary preferred path's fallback share.
					fallbackShare := max(time.Duration(0),
						time.Until(deadline)/time.Duration(len(serialDialers)+1))
					headStartDelay = min(headStartDelay, fallbackShare)
					silentHedgeDelay = min(silentHedgeDelay, fallbackShare)
				}
				preferred := serialDialers[0]
				var silentWatch *silentRouteWatch
				if 0 < self.settings.SilentRouteHedgeDelay {
					// the route as it stands before the GET goes out
					silentWatch = self.watchSilentRoute(preferred)
				}
				parallelDialers = append(serialDialers[1:], parallelDialers...)
				serialDialers = nil
				written := make(chan struct{})
				var writtenOnce sync.Once
				preferredCtx := httptrace.WithClientTrace(handleCtx, &httptrace.ClientTrace{
					WroteRequest: func(info httptrace.WroteRequestInfo) {
						if info.Err == nil {
							writtenOnce.Do(func() { close(written) })
						}
					},
				})
				var silentDue <-chan time.Time
				if silentWatch != nil {
					// the watch learns the socket the GET is given
					preferredCtx = silentWatch.trace(preferredCtx)
					silentDue = time.After(silentHedgeDelay)
				}
				// the request's own place: the round has nothing else out
				launchWithContext(preferredCtx, &apiRaceRoute{dialer: preferred}, false)
				timer := time.NewTimer(headStartDelay)
				headStart := timer.C
				// whether the preferred attempt is still out, and the copy
				// beside it, nil for none
				preferredPending := true
				var copyDialer *clientDialer
				// The routes whose copy failed while the preferred attempt was
				// out, which the round tries again once the wait ends, in their
				// order: a copy written into a socket that was dark as well
				// (a device whose every path went dark at rest) fails when
				// that socket is closed, and the route's next request dials
				// one that works, as without the copy.
				failedCopyDialers := []*clientDialer{}
				// the copy waits for a copy slot of the strategy's
				copyWanted := false
				// Starts the copy on the next route, while a route is left and
				// the caller has not ended the GET, with a copy slot taken now
				// or, while none is free, once one is (copyWanted). One copy
				// runs at a time, so the GET is out on two routes at most.
				launchCopy := func(withCopy bool) {
					copyWanted = false
					if handleCtx.Err() != nil || len(parallelDialers) == 0 {
						if withCopy {
							bounds.releaseCopySlot()
						}
						return
					}
					dialer := parallelDialers[0]
					parallelDialers = parallelDialers[1:]
					copyDialer = dialer
					silentCopyDialer = preferred
					launch(&apiRaceRoute{dialer: dialer}, withCopy)
					if self.log.V(2).Enabled() {
						self.log.Infof("[net][p]silent route copy: %s\n", dialer.String())
					}
				}
				startCopy := func() {
					copyDialer = nil
					copyWanted = false
					if handleCtx.Err() != nil || len(parallelDialers) == 0 {
						return
					}
					withCopy := bounds.needsCopy(p)
					if withCopy && !bounds.tryCopySlot() {
						copyWanted = true
						return
					}
					launchCopy(withCopy)
				}
				writtenSignal := (<-chan struct{})(written)
				waiting := true
				for waiting {
					startQueuedLate()
					select {
					case <-handleCtx.Done():
						timer.Stop()
						return nil
					case <-lateDue:
						lateStartDue()
					case late := <-lateOut:
						if won := handleLate(late); won != nil {
							timer.Stop()
							return won
						}
					case <-writtenSignal:
						// A valid slow response is not a stale establishment.
						timer.Stop()
						headStart, writtenSignal = nil, nil
					case <-headStart:
						// The write and timer may become ready together. A write
						// already reported by the transport keeps its response
						// time without starting duplicate GETs.
						select {
						case <-written:
							headStart, writtenSignal = nil, nil
						default:
							waiting = false
							headStartMissedDialer = preferred
						}
					case bounds.copySlotChannel(copyWanted || 0 < len(lateQueue)) <- struct{}{}:
						if 0 < len(lateQueue) {
							dialer := lateQueue[0]
							lateQueue = lateQueue[1:]
							startLateAttempt(dialer, true)
						} else {
							launchCopy(true)
						}
					case <-silentDue:
						silentDue = nil
						if silentWatch.silent() {
							startCopy()
						}
					case outcome := <-out:
						p--
						result := outcome.result
						if result != nil {
							retiredSnapshot = retiredSnapshot || result.err == errClientDialerRetired
							if result.Selected().err == nil || result.terminal {
								timer.Stop()
								return result
							}
							result.releaseAfterUse(handleCtx)
						}
						if result == nil || result.dialer == preferred {
							preferredPending = false
							if redial(result) {
								parallelDialers = slices.Insert(parallelDialers, 0, preferred)
							}
						} else if result.dialer == copyDialer && preferredPending {
							// the copy failed beside the preferred attempt: the
							// next route takes its place
							failedCopyDialers = append(failedCopyDialers, result.dialer)
							startCopy()
							continue
						}
						waiting = false
					}
				}
				timer.Stop()
				copyWanted = false
				parallelDialers = append(failedCopyDialers, parallelDialers...)
			}
			for i, dialer := range serialDialers {
				select {
				case <-handleCtx.Done():
					return nil
				default:
				}
				if won := pollLate(); won != nil {
					return won
				}

				attemptCtx, attemptCancel := attemptContext(
					handleCtx,
					len(serialDialers)-i,
				)
				result := evalDialer(attemptCtx, dialer)
				if result != nil {
					retiredSnapshot = retiredSnapshot || result.err == errClientDialerRetired
					result.dialer = dialer
					if result.Selected().err == nil || result.terminal {
						attemptCancel()
						if self.log.V(2).Enabled() {
							self.log.Infof("[net][p]select: %s\n", dialer.String())
						}
						return result
					}
					if self.log.V(2).Enabled() {
						self.log.Infof("[net][p]select: %s = %s\n", dialer.String(), result.err)
					}
					result.releaseAfterUse(attemptCtx)
					if redial(result) {
						parallelDialers = slices.Insert(parallelDialers, 0, dialer)
					}
				}
				attemptErr := attemptCtx.Err()
				attemptCancel()
				if attemptErr != nil && handleCtx.Err() == nil {
					// eval ignores errors caused by its context because parallel
					// losers share that signal. This private attempt deadline is
					// different: it is evidence that this route black-holed.
					dialer.Update(handleCtx, attemptErr)
				}
			}

			// note parallel dialers is in the original weighted order
			// WeightedShuffle(parallelDialers, dialerWeights)
			if won, done := launchAll(parallelDialers); done {
				return won
			}
		}

		if expandedDialers := self.expandExtenderDialers(); 0 < len(expandedDialers) {
			if won, done := launchAll(expandedDialers); done {
				return won
			}
		}

		// every route was tried: those that gave their place get another turn
		regularDone = true
		if won, done := launchWaiting(func() bool {
			return 0 < p || 0 < len(waitingRoutes)
		}); done {
			return won
		}

		// every other dialer of the round is done without a winner: the last
		// resort starts now if it has not, and the round waits for it
		startRoundLate()
		for {
			startQueuedLate()
			if latePending == 0 && len(lateQueue) == 0 {
				break
			}
			select {
			case <-handleCtx.Done():
				return nil
			case late := <-lateOut:
				if won := handleLate(late); won != nil {
					return won
				}
			case bounds.copySlotChannel(0 < len(lateQueue)) <- struct{}{}:
				dialer := lateQueue[0]
				lateQueue = lateQueue[1:]
				startLateAttempt(dialer, true)
			}
		}
		retiredSnapshot = retiredSnapshot || lateRetired

		if !retirementRefreshed && retiredSnapshot && self.canRefreshRetiredSnapshot(dialerGeneration, webSocketOnly) {
			retirementRefreshed = true
			continue
		}
		if dial := h1ExtenderDialFrom(ctx); 0 < dial.refused() || dial.isPartial() {
			// the transport gets the memory of its extender carrier before it
			// dials again (transport_h1_carrier_claim.go), or takes the routes
			// that this dial left out (transport_h1_extender_move.go)
			return nil
		}
		// a round with every extender tried, or none to try, and no winner
		self.noteExtenderRoundFailed()

		// the rate limit is important when when the connect timeout is small
		// e.g. local closes due to disconnected network
		select {
		case <-handleCtx.Done():
			return nil
		case <-reconnect.After():
		}
		if dialerCount == 0 && launchedCount == 0 && !limitedUntil.IsZero() {
			// every dialer there was is a limited extender, and the round drew
			// no other to launch: nothing is dialed again before the first
			// backoff passes (A12)
			select {
			case <-handleCtx.Done():
				return nil
			case <-time.After(time.Until(limitedUntil)):
			}
		}
	}

}

func (self *ClientStrategy) serialEval(ctx context.Context, eval func(ctx context.Context, dialer *clientDialer) *evalResult, helloEval func(ctx context.Context, dialer *clientDialer) *evalResult) *evalResult {
	return self.serialEvalWithAttemptContext(ctx, eval, helloEval, preferredEvalAttemptContext, self.settings.RequestTimeout, nil, false)
}

// HTTP can distinguish a stalled route from a request already written;
// other evaluators retain their complete-attempt timeout semantics.
// `requestTimeout` bounds the whole evaluation: the strategy's RequestTimeout,
// or the longer budget of a request's own (httpSerial), less what the request
// waited for its place (apiRequestTimeout). The hellos it races keep the
// strategy's.
//
// A round of attempts that gets no answer is followed by a parallel hello and
// another round, the first at once and each later one paced from the start of
// the round before it (SerialRetryMinTimeout), so a far side that answers the
// hello and drops the request is not sent both in a loop.
//
// `hedge`: the request is safe to send again on another route after an
// attempt may have written it (httpRequestHedgeable), so an attempt on a
// route that has been silent runs under the silent-route hedge
// (net_http_silent_route.go): when it has no answer at the head start, a copy
// goes out on the next route, and the first answer wins.
func (self *ClientStrategy) serialEvalWithAttemptContext(
	ctx context.Context,
	eval func(context.Context, *clientDialer) *evalResult,
	helloEval func(context.Context, *clientDialer) *evalResult,
	attemptContext func(context.Context, int) (context.Context, context.CancelFunc),
	requestTimeout time.Duration,
	tryVerifiedOrigin func(context.Context) *evalResult,
	hedge bool,
) (selected *evalResult) {
	handleCtx, handleCancel := context.WithTimeout(ctx, apiRequestTimeout(ctx, requestTimeout))
	// merge handleCtx with self.ctx. A registration on self.ctx rather than a
	// goroutine parked for the call: the callback starts only if the strategy
	// is canceled first. The bridge is function-owned; join a started callback
	// so even a fast successful serial result leaves none racing the caller's
	// cleanup.
	var contextWaitGroup sync.WaitGroup
	contextWaitGroup.Add(1)
	stopStrategyCancel := context.AfterFunc(self.ctx, func() {
		defer contextWaitGroup.Done()
		handleCancel()
	})
	defer func() {
		// true means the callback never started and now never will
		if stopStrategyCancel() {
			contextWaitGroup.Done()
		}
		handleCancel()
		contextWaitGroup.Wait()
		if selected != nil && selected.err == nil {
			self.noteExtenderReached(selected.dialer)
		}
	}()

	if tryVerifiedOrigin != nil {
		if result := tryVerifiedOrigin(handleCtx); result != nil {
			return result
		}
	}

	// a contract request that the platform knows by its id, whose copies have
	// rules of their own (net_http_contract_copy.go)
	identifiedControl := isIdentifiedControlPost(ctx)
	// whether an answer to one attempt is none while the other is out
	leavesToOther := func(result *evalResult) bool {
		return httpIdempotencyInProgress(result) || identifiedControl && controlAnswerPending(result)
	}
	// One serial attempt on a route that has been silent, under the
	// silent-route hedge: eval on dialer at once, and when it has no answer at
	// the head start while the route stays silent (watch), a copy on the first
	// of `alternateDialers`, unless the caller has ended the request. A copy
	// that fails while the attempt on dialer is out gives way to the next
	// alternate, so two attempts run at most. The first answer wins, and the
	// others are canceled and joined before this returns. An in-progress
	// answer (httpIdempotencyInProgress) while the other attempt is out is no
	// answer: the server holds the key for that attempt and answers it. A
	// copy's stops further copies; the attempt on dialer's stands only if the
	// copy gets no answer. Every other answer wins as it comes, a non-final
	// one included (see net_http_silent_route.go). Each alternate a copy went
	// to is marked in `copiedDialers`. The result is the winner with its
	// dialer, or else the attempt on dialer's own, which the caller releases
	// and accounts as an unhedged attempt's; `retired` reports that an
	// attempt found its dialer retired. Copies that went out are accounted to
	// dialer's holdoff (noteSilentRouteCopies), and the auth observation
	// records the attempt whose result this is.
	hedgedEval := func(
		attemptCtx context.Context,
		attemptCancel context.CancelFunc,
		dialer *clientDialer,
		watch *silentRouteWatch,
		alternateDialers []*clientDialer,
		attemptCount int,
		copiedDialers map[*clientDialer]bool,
	) (result *evalResult, retired bool) {
		type hedgeOutcome struct {
			dialer *clientDialer
			ctx    context.Context
			result *evalResult
		}
		// room for every attempt, so none waits to report
		outcomes := make(chan hedgeOutcome, 1+len(alternateDialers))
		var attemptWaitGroup sync.WaitGroup
		// a copy holds one of the strategy's copy slots (net_http_api_race.go),
		// which it gives back as it ends, before it reports
		launch := func(launchCtx context.Context, launchDialer *clientDialer, withCopy bool) {
			attemptWaitGroup.Add(1)
			go func() {
				defer attemptWaitGroup.Done()
				outcome := hedgeOutcome{dialer: launchDialer, ctx: launchCtx}
				// reported even when eval panics
				defer func() { outcomes <- outcome }()
				if withCopy {
					defer func() { <-self.apiRaceCopySlots }()
				}
				HandleError(func() {
					outcome.result = eval(launchCtx, launchDialer)
				})
			}()
		}
		// the watch learns the socket the request is given
		launch(watch.trace(attemptCtx), dialer, false)
		pending := 1
		preferredPending := true
		var preferredResult *evalResult
		copyDialerCancels := map[*clientDialer]context.CancelFunc{}
		// whether a copy went out, and whether one was answered in progress
		copied := false
		inProgress := false
		// the copy waits for a copy slot of the strategy's
		copyWanted := false
		// Starts a copy on the next alternate, holding a copy slot taken
		// already (withCopy) or now, or, while none is free, once one is
		// (copyWanted).
		launchCopy := func(withCopy bool) {
			copyWanted = false
			if handleCtx.Err() != nil || inProgress || !preferredPending {
				// the caller ended the request, the server holds its key, or
				// the attempt it would hedge is done
				if withCopy {
					<-self.apiRaceCopySlots
				}
				return
			}
			for 0 < len(alternateDialers) {
				alternate := alternateDialers[0]
				if copiedDialers[alternate] {
					alternateDialers = alternateDialers[1:]
					continue
				}
				if !withCopy && self.apiRaceCopySlots != nil {
					select {
					case self.apiRaceCopySlots <- struct{}{}:
						withCopy = true
					default:
						copyWanted = true
						return
					}
				}
				alternateDialers = alternateDialers[1:]
				copiedDialers[alternate] = true
				copyCtx, copyCancel := attemptContext(handleCtx, attemptCount)
				copyDialerCancels[alternate] = copyCancel
				launch(copyCtx, alternate, withCopy)
				pending += 1
				copied = true
				if self.log.V(2).Enabled() {
					self.log.Infof("[net][s]silent route copy: %s\n", alternate.String())
				}
				return
			}
			if withCopy {
				<-self.apiRaceCopySlots
			}
		}
		startCopy := func() {
			launchCopy(false)
		}
		// a caller with less time left than the head start keeps the
		// attempts' share of it, as the GET hedge does
		hedgeDelay := self.settings.SilentRouteHedgeDelay
		if identifiedControl {
			// the link's own answer time counts too (net_http_contract_copy.go)
			hedgeDelay = dialer.controlCopyDelay(hedgeDelay)
		}
		if deadline, ok := handleCtx.Deadline(); ok {
			hedgeDelay = min(hedgeDelay, max(time.Duration(0), time.Until(deadline)/time.Duration(attemptCount+1)))
		}
		headStart := time.After(hedgeDelay)
		// an identified control POST has waited its head start three times over
		overdue := false
		var winner *evalResult
		for winner == nil && 0 < pending {
			var copySlotChannel chan struct{}
			if copyWanted {
				copySlotChannel = self.apiRaceCopySlots
			}
			select {
			case copySlotChannel <- struct{}{}:
				launchCopy(true)
			case <-headStart:
				headStart = nil
				if preferredPending && (watch.silent() || overdue) {
					startCopy()
				} else if preferredPending && identifiedControl {
					// the socket lives, and this answer may be lost all the same
					overdue = true
					headStart = time.After(2 * hedgeDelay)
				}
			case outcome := <-outcomes:
				pending -= 1
				outcomeResult := outcome.result
				answered := false
				if outcomeResult != nil {
					outcomeResult.dialer = outcome.dialer
					retired = retired || outcomeResult.err == errClientDialerRetired
					answered = outcomeResult.Selected().err == nil || outcomeResult.terminal
				}
				if outcome.dialer == dialer {
					preferredPending = false
					if answered && !(0 < pending && leavesToOther(outcomeResult)) {
						winner = outcomeResult
					} else {
						// no answer, or in progress while a copy is out: the
						// server holds the key for that copy and answers it,
						// so this stands only if nothing else answers
						preferredResult = outcomeResult
					}
					continue
				}
				if answered {
					if !preferredPending || !leavesToOther(outcomeResult) {
						winner = outcomeResult
						continue
					}
					// in progress while the attempt on dialer is out: the
					// server holds the key for that attempt, and answers it
					inProgress = true
				}
				// a copy that got no answer
				copyErr := outcome.ctx.Err()
				if outcomeResult != nil {
					outcomeResult.releaseAfterUse(outcome.ctx)
				}
				copyDialerCancels[outcome.dialer]()
				delete(copyDialerCancels, outcome.dialer)
				if copyErr != nil && handleCtx.Err() == nil {
					// its private share of the deadline ran out, a route
					// failure as in the serial loop
					outcome.dialer.Update(handleCtx, copyErr)
				}
				if preferredPending {
					startCopy()
				}
			}
		}
		if winner != nil && winner.dialer != dialer {
			if preferredPending {
				attemptCancel()
			} else if attemptErr := attemptCtx.Err(); attemptErr != nil && handleCtx.Err() == nil {
				// the attempt on dialer ran out its private share first, a
				// route failure the serial loop would have recorded
				dialer.Update(handleCtx, attemptErr)
			}
		}
		// Every copy's context ends: a loser's ends its attempt, and the
		// winner's answer is already read. The losers are joined.
		for _, copyCancel := range copyDialerCancels {
			copyCancel()
		}
		for 0 < pending {
			outcome := <-outcomes
			pending -= 1
			if outcome.result != nil {
				outcome.result.releaseAfterUse(outcome.ctx)
			}
		}
		attemptWaitGroup.Wait()
		if copied && winner != nil {
			// the copies lost when the route they hedged answered
			self.noteSilentRouteCopies(dialer, winner.dialer != dialer)
		}
		result = preferredResult
		if winner != nil {
			if preferredResult != nil {
				preferredResult.releaseAfterUse(attemptCtx)
			}
			result = winner
		}
		if result != nil {
			// the request's auth observation records the attempt whose
			// result this is, though a copy began after it
			result.authProgress.answered()
		}
		return result, retired
	}

	// A short hello can establish this operation without becoming lasting
	// delivery evidence for future races. Its complete answer marks its
	// route answered, which only a GET's race reads (dialerWarm): every POST
	// proves its route with a hello of its own until the route delivers.
	var discoveredDialer *clientDialer
	retirementRefreshed := false
	// The rounds that attempted the request and got no answer, and the least
	// time from the start of the next such round to the round after it
	// (SerialRetryMinTimeout).
	unansweredRoundCount := 0
	retryTimeout := self.settings.SerialRetryMinTimeout
	// keep trying as long as there is time left
	for {
		select {
		case <-handleCtx.Done():
			return nil
		default:
		}
		// the round's start, which its pause before the next round runs from
		roundPace := NewPacedReconnect(retryTimeout)
		roundAttempted := false

		self.collapseExtenderDialers()

		dialerWeights, _, dialerGeneration := self.dialerWeightsSnapshot(false)
		retiredSnapshot := false

		// in the weighted order a race draws (parallelEval), so among the
		// dialers of one priority the delivery and path weights choose here
		// too (EXTENDER.md E8); before, the map's random order chose
		dialers := slices.Collect(maps.Keys(dialerWeights))
		self.shuffleDialers(dialers, dialerWeights)
		serialDialers := []*clientDialer{}
		for _, dialer := range dialers {
			if dialer == discoveredDialer || self.dialerDelivered(dialer) {
				serialDialers = append(serialDialers, dialer)
			}
		}

		slices.SortStableFunc(serialDialers, func(a *clientDialer, b *clientDialer) int {
			return a.priority - b.priority
		})
		// the routes a silent-route copy went to this round, which the round
		// sends the request no more
		copiedDialers := map[*clientDialer]bool{}
		// The routes a copy of the attempt at i may go to, in order: the
		// serial routes after it, then the others in the weighted order. Never
		// a last resort, serial or not, which only a race starts.
		hedgeAlternates := func(i int) []*clientDialer {
			alternateDialers := []*clientDialer{}
			for _, dialer := range serialDialers[i+1:] {
				if !dialer.lastResort && !copiedDialers[dialer] {
					alternateDialers = append(alternateDialers, dialer)
				}
			}
			for _, dialer := range dialers {
				if !slices.Contains(serialDialers, dialer) && !dialer.lastResort && !copiedDialers[dialer] {
					alternateDialers = append(alternateDialers, dialer)
				}
			}
			return alternateDialers
		}
		for i, dialer := range serialDialers {
			select {
			case <-handleCtx.Done():
				return nil
			default:
			}
			if copiedDialers[dialer] {
				continue
			}
			roundAttempted = true

			attemptCtx, attemptCancel := attemptContext(
				handleCtx,
				len(serialDialers)-i,
			)
			var silentWatch *silentRouteWatch
			if hedge && 0 < self.settings.SilentRouteHedgeDelay {
				// the route as it stands before the attempt goes out
				if identifiedControl {
					silentWatch = self.watchControlRoute(dialer)
				} else {
					silentWatch = self.watchSilentRoute(dialer)
				}
			}
			var result *evalResult
			if silentWatch != nil {
				var retired bool
				result, retired = hedgedEval(attemptCtx, attemptCancel, dialer, silentWatch, hedgeAlternates(i), len(serialDialers)-i, copiedDialers)
				retiredSnapshot = retiredSnapshot || retired
			} else {
				result = eval(attemptCtx, dialer)
				if result != nil {
					result.dialer = dialer
				}
			}
			if result != nil {
				retiredSnapshot = retiredSnapshot || result.err == errClientDialerRetired
				if result.Selected().err == nil || result.terminal {
					attemptCancel()
					if self.log.V(2).Enabled() {
						self.log.Infof("[net][s]select: %s\n", result.dialer.String())
					}
					return result
				}
				if self.log.V(2).Enabled() {
					self.log.Infof("[net][s]select: %s = %s\n", result.dialer.String(), result.err)
				}
				result.releaseAfterUse(attemptCtx)
			}
			attemptErr := attemptCtx.Err()
			attemptCancel()
			if attemptErr != nil && handleCtx.Err() == nil {
				// See parallelEval: a private attempt timeout is a route
				// failure, not cancellation of the caller's request.
				dialer.Update(handleCtx, attemptErr)
			}
		}

		if !retirementRefreshed && retiredSnapshot && self.canRefreshRetiredSnapshot(dialerGeneration, false) {
			retirementRefreshed = true
			continue
		}
		if retiredSnapshot {
			// A successful hello must not bypass pacing when each data
			// attempt retires its route after the one immediate refresh.
			reconnect := NewReconnect(self.settings.ReconnectTimeout)
			if self.reconnectFactory != nil {
				reconnect = self.reconnectFactory(self.settings.ReconnectTimeout)
			}
			select {
			case <-handleCtx.Done():
				return nil
			case <-reconnect.After():
			}
		}
		if roundAttempted {
			unansweredRoundCount += 1
			// The first resend goes out at once, on the route the hello
			// finds. Every later round waits out its pace from the start of
			// this one, before the hello, so a server that answers the hello
			// and drops the request gets neither in a loop.
			if 1 < unansweredRoundCount && 0 < self.settings.SerialRetryMinTimeout {
				select {
				case <-handleCtx.Done():
					return nil
				case <-roundPace.After():
				}
				retryTimeout = min(2*retryTimeout, max(retryTimeout, self.settings.SerialRetryMaxTimeout))
			}
		}

		// it's more efficient to iterate with a parallel hello
		// keep retrying hello until at least one dialer is success
		for {
			helloStartTime := time.Now()
			result := self.parallelEval(handleCtx, false, helloEval)
			if result != nil {
				if result.err == nil {
					discoveredDialer = result.dialer
				}
				// The nested evaluation cancels its selected attempt before
				// returning. Let net/http own that response cleanup rather
				// than synchronously closing an HTTP/2 body after cancellation.
				result.releaseAfterUse(handleCtx)
			}
			helloEndTime := time.Now()

			// check if any dialer succeeded
			successCount := 0
			for dialer, _ := range self.dialerWeights(false) {
				if dialer == discoveredDialer || self.dialerDelivered(dialer) {
					successCount += 1
				}
			}
			if 0 < successCount {
				break
			}

			timeout := self.settings.HelloRetryTimeout - helloEndTime.Sub(helloStartTime)
			if 0 < timeout {
				select {
				case <-handleCtx.Done():
					return nil
				case <-time.After(timeout):
				}
			} else {
				select {
				case <-handleCtx.Done():
					return nil
				default:
				}
			}
		}
		// if result.err != nil {
		// 	return &evalResult{
		// 		err: result.err,
		// 	}
		// }
	}

}

// applyExtraHeaders sets the strategy's ExtraHeaders on h (override semantics)
func (self *ClientStrategy) applyExtraHeaders(h http.Header) {
	for name, values := range self.settings.ExtraHeaders {
		h.Del(name)
		for _, value := range values {
			h.Add(name, value)
		}
	}
}

// Multi-route evaluation requires an independent body reader for every
// attempt. Clone copies request metadata; GetBody resets consumed content.
func cloneHttpRequestForAttempt(ctx context.Context, request *http.Request) (*http.Request, error) {
	attemptRequest := request.Clone(ctx)
	if request.Body == nil {
		return attemptRequest, nil
	}
	if request.GetBody == nil {
		return nil, fmt.Errorf("http request body is not replayable")
	}
	attemptBody, err := request.GetBody()
	if err != nil {
		return nil, fmt.Errorf("rebuild http request body: %w", err)
	}
	attemptRequest.Body = attemptBody
	return attemptRequest, nil
}

// Rejects a body that cannot be rebuilt before any route consumes it.
func validateHttpRequestForAttempts(request *http.Request) error {
	if request == nil {
		return fmt.Errorf("http request is nil")
	}
	if request.Body != nil && request.GetBody == nil {
		return fmt.Errorf("http request body is not replayable")
	}
	return nil
}

func (self *ClientStrategy) HttpParallel(request *http.Request) (*httpResult, error) {
	if err := validateHttpRequestForAttempts(request); err != nil {
		return nil, err
	}
	if request.Body != nil {
		defer request.Body.Close()
	}
	self.applyExtraHeaders(request.Header)
	causes := newHttpRequestCauses(request.Context())

	// js/wasm: one fetch, no dialer strategies (net_http_platform_js.go)
	if result, ok, err := self.httpPlatformDirect(request); ok {
		if err != nil {
			return nil, fmt.Errorf("http request failed: %w", err)
		}
		return result, nil
	}

	eval := func(handleCtx context.Context, dialer *clientDialer) *evalResult {
		// the attempt's memory: the request's own, or a copy's while
		// another attempt holds that (net_http_api_memory.go)
		releaseMemory, ok := apiRequestMemoryFrom(handleCtx).acquireAttempt(handleCtx)
		if !ok {
			return causes.track(&evalResult{err: context.Cause(handleCtx)})
		}
		defer releaseMemory()
		info := self.dialerInfo(dialer)
		attemptRequest, err := cloneHttpRequestForAttempt(handleCtx, request)
		if err != nil {
			return causes.track(&evalResult{err: err})
		}
		httpClient, httpPool := dialer.acquireHttpClient()
		if httpClient == nil {
			if attemptRequest.Body != nil {
				attemptRequest.Body.Close()
			}
			return causes.track(&evalResult{err: errClientDialerRetired})
		}
		// a PQ-on client asks the platform to prove itself (platform_auth.go)
		attemptRequest, platformAuthAttempt := self.PlatformAuthPolicy().armHttpRequest(attemptRequest, dialer)
		attemptConn := &httpAttemptConn{}
		if request.Method == http.MethodGet {
			attemptRequest = attemptRequest.WithContext(attemptConn.trace(attemptRequest.Context()))
		}
		sendTime := extenderCamouflageLocalNow()
		response, err := httpClientForRequest(httpClient, attemptRequest).Do(attemptRequest)
		deadConn := attemptConn.died(err)
		if handleCtx.Err() != nil {
			deadConn = nil
		}
		platformAuthAttempt.observe(response, err)
		self.observeExtenderCamouflagePlatformTime(response, err, sendTime)
		self.observeEchConfigList(response, err)
		self.observeIdempotentApiServer(response, err)
		self.observeHttpResponse(handleCtx, info, response, err)
		if self.log.V(2).Enabled() {
			if err != nil {
				self.log.Infof("[net]http parallel %s %s = %s\n", request.Method, logRequestUrl(request.URL), logRequestErr(err))
			} else {
				self.log.Infof("[net]http parallel %s %s = %s\n", request.Method, logRequestUrl(request.URL), response.Status)
			}
		}

		dialer.Update(handleCtx, err)

		result := newEvalResultFromHttpResponseWithLedger(response, err, self.settings.MaxHttpResponseBodyBytes, self.responseBodyLedger())
		result.dialer = dialer
		result.httpPool = httpPool
		result.deadConn = deadConn
		return causes.track(result)
	}

	var preferredHedgeDelay time.Duration
	if request.Method == http.MethodGet {
		preferredHedgeDelay = self.settings.GetPreferredRouteHedgeDelay
	}
	result := self.parallelEvalWithRouteHedge(request.Context(), false, eval, preferredHttpAttemptContext, preferredHedgeDelay, request.Method == http.MethodGet)
	if result == nil {
		return nil, causes.exhausted(request.Context(), self.ctx)
	}
	return materializeHttpResult(result)
}

// A contract POST and its readiness probe can give their first raw TCP dial
// the existing shorter stagger. The permit is local to one HTTP attempt.
// Checkout disarms it before any request bytes or redirect.
type contractControlPostKey struct{}

type contractControlDialKey struct{}

type contractControlDial struct {
	address string
	owner   context.Context
	used    atomic.Bool
}

func (self *contractControlDial) claim(address string) bool {
	return self != nil && self.address == address && self.used.CompareAndSwap(false, true) && self.owner.Err() == nil
}

func (self *contractControlDial) disarm() {
	if self != nil {
		self.used.Store(true)
	}
}

func armContractControlDial(request *http.Request, dialer *clientDialer, client *http.Client) (*http.Request, *contractControlDial) {
	ctx := request.Context()
	if typed, _ := ctx.Value(contractControlPostKey{}).(bool); !typed {
		return request, nil
	}
	transport, _ := client.Transport.(*http.Transport)
	if dialer.description != "normal" || dialer.dialContext != nil || dialer.httpClientFactory != nil ||
		transport == nil || transport.Proxy != nil || moveDialOverrideFromContext(ctx) != nil {
		return request, nil
	}
	settings := &dialer.settings.ConnectSettings
	if settings.ProxySettings != nil || settings.DialContextSettings == nil || settings.DialContextSettings.DialContext == nil {
		return request, nil
	}

	target := request.URL
	bearer, hasBearer := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	contractPost := request.Method == http.MethodPost && target.Path == "/connect/control"
	contractHello := request.Method == http.MethodGet && target.Path == "/hello"
	if (!contractPost && !contractHello) || target.Scheme != "http" ||
		target.RawPath != "" || target.Opaque != "" ||
		target.RawQuery != "" || target.ForceQuery || target.Fragment != "" || target.User != nil ||
		request.Host != target.Host || !hasBearer || bearer == "" {
		return request, nil
	}
	port := target.Port()
	if port == "" {
		port = "80"
	}
	address := net.JoinHostPort(target.Hostname(), port)
	if ipPort, err := netip.ParseAddrPort(address); err != nil || ipPort.Addr().Zone() != "" {
		return request, nil
	}

	dial := &contractControlDial{address: address, owner: ctx}
	ctx = context.WithValue(ctx, contractControlDialKey{}, dial)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { dial.disarm() },
	})
	return request.WithContext(ctx), dial
}

func (self *ClientStrategy) HttpSerial(request *http.Request, helloRequest *http.Request) (*httpResult, error) {
	return self.httpSerial(request, helloRequest, 0)
}

// HttpSerial with a budget of the request's own, `requestTimeout`, for a
// request the server answers only after work that can outlast the strategy's
// bounds: an extender activation, which the operator answers once its probe of
// the host has run (PostExtenderActivate). The budget lengthens, for this
// request alone, each bound of the strategy that would end it first: the
// whole request and each attempt's client timeout (RequestTimeout), and each
// attempt's wait for the response headers once the request is written
// (ConnectTimeout, when it bounds that wait at all). Each attempt then takes a
// client of its own (acquireOneRequestHttpClient), since the strategy's cached
// clients carry those bounds for every other request. The hellos it races keep
// the strategy's bounds, and the request's context still ends it. A budget
// that no bound would cut short, or a non-positive one, keeps the strategy's
// cached client.
func (self *ClientStrategy) httpSerial(
	request *http.Request,
	helloRequest *http.Request,
	requestTimeout time.Duration,
) (*httpResult, error) {
	// in this order:
	// 1. try all dialers that previously worked sequentially
	// 2. retest and expand dialers using get of the hello request.
	//    This is a basic ping to the server, which is run in parallel.
	// 3. continue from 1 until timeout: the first time at once, and after
	//    that paced (SerialRetryMinTimeout)
	// A request that is safe to send again (a GET, or a keyed POST to a
	// server that runs each key once) that 1 writes to a route gone silent
	// gets a copy on the next route once its head start passes unanswered
	// (net_http_silent_route.go).
	serialTimeout := self.settings.RequestTimeout
	responseHeaderTimeout := self.settings.ConnectTimeout
	if 0 < requestTimeout {
		serialTimeout = max(serialTimeout, requestTimeout)
		if 0 < responseHeaderTimeout {
			responseHeaderTimeout = max(responseHeaderTimeout, requestTimeout)
		}
	}
	oneRequestClient := serialTimeout != self.settings.RequestTimeout ||
		responseHeaderTimeout != self.settings.ConnectTimeout

	if err := validateHttpRequestForAttempts(request); err != nil {
		return nil, &RequestNotSentError{Err: err}
	}
	if err := validateHttpRequestForAttempts(helloRequest); err != nil {
		return nil, &RequestNotSentError{Err: err}
	}
	if request.Body != nil {
		defer request.Body.Close()
	}
	if helloRequest.Body != nil {
		defer helloRequest.Body.Close()
	}

	self.applyExtraHeaders(request.Header)
	self.applyExtraHeaders(helloRequest.Header)
	causes := newHttpRequestCauses(request.Context())
	identifiedControl := isIdentifiedControlPost(request.Context())

	// js/wasm: one fetch, no dialer strategies (net_http_platform_js.go)
	if result, ok, err := self.httpPlatformDirect(request); ok {
		if err != nil {
			return nil, fmt.Errorf("http request failed: %w", err)
		}
		return result, nil
	}

	operation, _ := request.Context().Value(findProvidersHttpOperationKey{}).(*verifiedHttpOperation)
	if operation == nil {
		operation, _ = request.Context().Value(contractControlHttpOperationKey{}).(*verifiedHttpOperation)
	}
	if operation == nil {
		operation, _ = request.Context().Value(authNetworkClientHttpOperationKey{}).(*verifiedHttpOperation)
	}
	if operation != nil && (oneRequestClient || operation.strategy != self || !operation.prepare(request)) {
		operation = nil
	}
	evaluate := func(handleCtx context.Context, dialer *clientDialer, verifiedPool *clientHttpPool) *evalResult {
		// the attempt's memory: the request's own, or a copy's while
		// another attempt holds that (net_http_api_memory.go)
		releaseMemory, ok := apiRequestMemoryFrom(handleCtx).acquireAttempt(handleCtx)
		if !ok {
			if verifiedPool != nil {
				verifiedPool.release()
			}
			return causes.track(&evalResult{err: context.Cause(handleCtx)})
		}
		defer releaseMemory()
		handleCtx, authProgress := traceAuthPostAttempt(handleCtx)
		info := self.dialerInfo(dialer)
		attemptRequest, err := cloneHttpRequestForAttempt(handleCtx, request)
		if err != nil {
			if verifiedPool != nil {
				verifiedPool.release()
			}
			return causes.track(&evalResult{err: err})
		}
		var httpClient *http.Client
		httpPool := verifiedPool
		if httpPool != nil {
			httpClient = httpPool.httpClient
		} else if oneRequestClient {
			httpClient, httpPool = dialer.acquireOneRequestHttpClient(serialTimeout, responseHeaderTimeout)
		} else {
			httpClient, httpPool = dialer.acquireHttpClient()
		}
		if httpClient == nil {
			if attemptRequest.Body != nil {
				attemptRequest.Body.Close()
			}
			return causes.track(&evalResult{err: errClientDialerRetired})
		}
		if operation != nil {
			attemptRequest = operation.begin(attemptRequest, dialer, httpPool)
		}
		if verifiedPool != nil && operation.endpoint != findProvidersHttpEndpoint {
			attemptRequest = attemptRequest.WithContext(WithHttpRedirectsDisabled(attemptRequest.Context()))
		}
		attemptRequest, contractDial := armContractControlDial(attemptRequest, dialer, httpClient)
		// a PQ-on client asks the platform to prove itself (platform_auth.go)
		attemptRequest, platformAuthAttempt := self.PlatformAuthPolicy().armHttpRequest(attemptRequest, dialer)
		answerTimer := &controlAnswerTimer{}
		if identifiedControl {
			attemptRequest = attemptRequest.WithContext(answerTimer.trace(attemptRequest.Context()))
		}
		sendTime := extenderCamouflageLocalNow()
		response, err := httpClientForRequest(httpClient, attemptRequest).Do(attemptRequest)
		contractDial.disarm()
		platformAuthAttempt.observe(response, err)
		self.observeExtenderCamouflagePlatformTime(response, err, sendTime)
		self.observeEchConfigList(response, err)
		self.observeIdempotentApiServer(response, err)
		self.observeHttpResponse(handleCtx, info, response, err)
		authProgress.responseHeaders(response, err)
		if self.log.V(2).Enabled() {
			if err != nil {
				self.log.Infof("[net]http serial %s %s = %s\n", request.Method, logRequestUrl(request.URL), logRequestErr(err))
			} else {
				self.log.Infof("[net]http serial %s %s = %s\n", request.Method, logRequestUrl(request.URL), response.Status)
			}
		}

		dialer.Update(handleCtx, err)
		if err == nil {
			answerTimer.answered(dialer)
		}

		result := newEvalResultFromHttpResponseWithLedger(response, err, self.settings.MaxHttpResponseBodyBytes, self.responseBodyLedger())
		result.dialer = dialer
		result.httpPool = httpPool
		result.authProgress = authProgress
		return causes.track(result)
	}
	eval := func(handleCtx context.Context, dialer *clientDialer) *evalResult {
		return evaluate(handleCtx, dialer, nil)
	}
	helloEval := func(handleCtx context.Context, dialer *clientDialer) *evalResult {
		// a hello is an attempt of its request (net_http_api_memory.go)
		releaseMemory, ok := apiRequestMemoryFrom(handleCtx).acquireAttempt(handleCtx)
		if !ok {
			return causes.track(&evalResult{err: context.Cause(handleCtx)})
		}
		defer releaseMemory()
		info := self.dialerInfo(dialer)
		attemptRequest, err := cloneHttpRequestForAttempt(handleCtx, helloRequest)
		if err != nil {
			return causes.track(&evalResult{err: err})
		}
		httpClient, httpPool := dialer.acquireHttpClient()
		if httpClient == nil {
			if attemptRequest.Body != nil {
				attemptRequest.Body.Close()
			}
			return causes.track(&evalResult{err: errClientDialerRetired})
		}
		attemptRequest, contractDial := armContractControlDial(attemptRequest, dialer, httpClient)
		attemptRequest, platformAuthAttempt := self.PlatformAuthPolicy().armHttpRequest(attemptRequest, dialer)
		answerTimer := &controlAnswerTimer{}
		if identifiedControl {
			attemptRequest = attemptRequest.WithContext(answerTimer.trace(attemptRequest.Context()))
		}
		sendTime := extenderCamouflageLocalNow()
		response, err := httpClientForRequest(httpClient, attemptRequest).Do(attemptRequest)
		contractDial.disarm()
		platformAuthAttempt.observe(response, err)
		self.observeExtenderCamouflagePlatformTime(response, err, sendTime)
		self.observeEchConfigList(response, err)
		self.observeIdempotentApiServer(response, err)
		self.observeHttpResponse(handleCtx, info, response, err)
		if self.log.V(2).Enabled() {
			if err != nil {
				self.log.Infof("[net]http serial hello %s %s = %s\n", helloRequest.Method, logRequestUrl(helloRequest.URL), logRequestErr(err))
			} else {
				self.log.Infof("[net]http serial hello %s %s = %s\n", helloRequest.Method, logRequestUrl(helloRequest.URL), response.Status)
			}
		}

		dialer.Update(handleCtx, err)
		if err == nil {
			answerTimer.answered(dialer)
		}

		result := newEvalResultFromHttpResponseWithLedger(response, err, self.settings.MaxHttpResponseBodyBytes, self.responseBodyLedger())
		result.dialer = dialer
		result.httpPool = httpPool
		return causes.track(result)
	}

	var tryVerifiedOrigin func(context.Context) *evalResult
	if operation != nil && !oneRequestClient {
		tryVerifiedOrigin = func(handleCtx context.Context) *evalResult {
			if self.AlwaysUseExtenders() && (operation.dialer == nil || !operation.dialer.IsExtender()) {
				// the route a direct dialer verified is not reused while every
				// dial goes through an extender (E9); the generation the
				// setting bumps retires it as well
				return nil
			}
			var pool *clientHttpPool
			if operation.endpoint != registrationControlHttpEndpoint {
				pool = operation.acquire(handleCtx)
			}
			if pool == nil && (operation.endpoint == authNetworkClientHttpEndpoint ||
				operation.endpoint == registrationControlHttpEndpoint || operation.windowDiscovery) {
				pool = operation.acquireSoleRoute(handleCtx)
				if operation.windowDiscovery {
					handleCtx = WithHttpRedirectsDisabled(handleCtx)
				}
			}
			if pool == nil {
				return nil
			}
			return evaluate(handleCtx, operation.dialer, pool).Selected()
		}
	}
	// A request that is safe to send again after it may have been written
	// runs under the silent-route hedge (net_http_silent_route.go). A client
	// of its own dials a socket for each attempt, so none can have gone
	// silent.
	hedge := !oneRequestClient && httpRequestHedgeable(request, self.idempotentApiServers.stated(request))
	result := self.serialEvalWithAttemptContext(request.Context(), eval, helloEval, preferredHttpAttemptContext, serialTimeout, tryVerifiedOrigin, hedge)
	if result == nil {
		observeAuthStrategyEnd(request.Context(), self.ctx)
		return nil, causes.exhausted(request.Context(), self.ctx)
	}
	if operation != nil {
		operation.observe(result)
	}
	return materializeHttpResult(result)
}

// DialerInfo describes the dialer a completed dial was won by (K1). The
// extender ip is the zero value for a direct dial, which is what the platform
// transport reads to decide whether the connection is carried by an extender.
type DialerInfo struct {
	Description string
	ExtenderIp  netip.Addr
	// a relay -- an extender or a VLESS server -- carries the dial and
	// resolves its destination name itself (resident_move.go)
	relay bool
	// the address of an override with fallbacks that the winning dial reached,
	// the zero address for any other dial (resident_move.go)
	overrideIp netip.Addr
	// The scoring identity is private; public telemetry keeps the family name.
	strategyKey string
	// Private attempt ownership is never serialized or uploaded.
	delivery *strategyDeliveryAttempt
}

// WsDialContext dials without reporting the winning dialer, which is every
// caller that does not draw the extender on a connection.
func (self *ClientStrategy) WsDialContext(ctx context.Context, url string, requestHeader http.Header) (*websocket.Conn, *http.Response, error) {
	wsConn, response, _, err := self.WsDialContextWithDialer(ctx, url, requestHeader)
	return wsConn, response, err
}

// WsDialContextWithDialer is the same dial, plus the description and extender
// address of the dialer that won it (K1). The info is nil only when no dialer
// completed at all, which is the same condition that yields the timeout error.
func (self *ClientStrategy) WsDialContextWithDialer(ctx context.Context, url string, requestHeader http.Header) (*websocket.Conn, *http.Response, *DialerInfo, error) {
	if 0 < len(self.settings.ExtraHeaders) {
		// clone so a caller-held header is not mutated across reconnects
		merged := requestHeader.Clone()
		if merged == nil {
			merged = http.Header{}
		}
		self.applyExtraHeaders(merged)
		requestHeader = merged
	}

	causes := newHttpRequestCauses(ctx)
	eval := func(handleCtx context.Context, dialer *clientDialer) *evalResult {
		info := self.dialerInfo(dialer)
		wsDialer := dialer.WsDialer(self.settings)
		wsConn, response, err := wsDialer.DialContext(handleCtx, url, requestHeader)
		refused := response != nil && (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) ||
			dialAttemptMemoryFrom(handleCtx).isRefused()
		if self.log.V(2).Enabled() {
			if err != nil {
				self.log.Infof("[net]ws dial %s = %s\n", logRequestUrlText(url), logRequestErr(err))
			} else {
				self.log.Infof("[net]ws dial %s = %s\n", logRequestUrlText(url), response.Status)
			}
		}

		if !refused {
			dialer.Update(handleCtx, err)
			info.observeRead(handleCtx, 0, err, false)
		}
		// A pinned platform transport observes each typed attempt before the
		// operation owner snapshots the retained exhaustion causes.
		observeDialAttempt(handleCtx, err)

		return causes.track(&evalResult{
			dialerInfo: info,
			terminal:   refused,
			wsConn:     wsConn,
			err:        err,
			httpResult: httpResult{
				// status: response.Status,
				// statusCode: response.StatusCode,
				// header: response.Header.Clone(),
				response: response,
			},
		})
	}

	result := self.parallelEval(ctx, true, eval)
	if result == nil {
		return nil, nil, nil, causes.exhausted(ctx, self.ctx)
	}
	return result.wsConn, result.response, result.dialerInfo, result.err
}

// H1DialContextWithDialer keeps custom-upgrade negotiation and its fresh WS
// fallback inside each existing strategy attempt, so a capability miss never
// affects the route/extender's health or adds another overall retry deadline.
func (self *ClientStrategy) H1DialContextWithDialer(ctx context.Context, address string, requestHeader http.Header, maximum int, enabled bool, stats *H1PlusStats) (H1MessageConn, *DialerInfo, error) {
	if len(self.settings.ExtraHeaders) != 0 {
		requestHeader = requestHeader.Clone()
		if requestHeader == nil {
			requestHeader = http.Header{}
		}
		self.applyExtraHeaders(requestHeader)
	}
	causes := newHttpRequestCauses(ctx)
	// a PQ-on client's upgrade asks the platform to prove itself, and the
	// 101 proves (platform_auth_transport.go)
	platformAuth := self.PlatformAuthPolicy().h1Check(address)
	eval := func(handleCtx context.Context, dialer *clientDialer) *evalResult {
		info := self.dialerInfo(dialer)
		// a strict move dials its target direct: a relay resolves the
		// platform name itself and cannot reach the target. Refused before
		// the dial, so the relay's health is untouched (resident_move.go).
		override := moveDialOverrideFromContext(handleCtx)
		if override != nil && override.strict && dialer.relays() {
			return causes.track(&evalResult{dialerInfo: info, err: errResidentMoveRelay})
		}
		if h1ExtenderDialFrom(handleCtx).leavesOut(dialer) {
			// refused before the dial too
			return causes.track(&evalResult{dialerInfo: info, err: errH1DialRouteLeftOut})
		}
		// the report rides one attempt, taken here
		attemptHeader, platformAuthReport := platformAuth.attemptHeader(requestHeader)
		conn, overrideIp, err := override.dialH1(handleCtx, func(dialCtx context.Context) (H1MessageConn, error) {
			return dialH1MessagesWithinDeadline(dialCtx, address, attemptHeader, dialer.WsDialer(self.settings), H1FramerProtocol, maximum, enabled, stats, platformAuth)
		})
		if err != nil && !httpUpgradeAnswered(err) {
			// the platform never read the upgrade: the report waits for the
			// next one
			platformAuth.attemptFailed(platformAuthReport)
		}
		if err == nil && info != nil {
			info.overrideIp = overrideIp
		}
		terminal, refusalOnly := httpUpgradeTerminalCauses(err)
		// An authorization denial is not an unhealthy extender. It is terminal
		// for this logical dial and must not be retried across every strategy.
		if !refusalOnly {
			dialer.Update(handleCtx, err)
			info.observeRead(handleCtx, 0, err, false)
			observeDialAttempt(handleCtx, err)
		}
		return causes.track(&evalResult{h1Conn: conn, dialerInfo: info, err: err, terminal: terminal || dialAttemptMemoryFrom(handleCtx).isRefused()})
	}
	result := self.parallelEval(ctx, true, eval)
	if result == nil {
		return nil, nil, causes.exhausted(ctx, self.ctx)
	}
	if result.h1Conn != nil {
		result.h1Conn = &strategyDeliveryMessageConn{H1MessageConn: result.h1Conn, ctx: ctx, info: result.dialerInfo}
	}
	return result.h1Conn, result.dialerInfo, result.err
}

func (self *ClientStrategy) collapseExtenderDialers() {
	now := time.Now()
	// candidate drops, and the extender dialers the directory still has to
	// judge. The directory is an external object, so it is consulted with no
	// lock held and the result applied in a second pass.
	dropDialers := []*clientDialer{}
	judgeDialers := []*clientDialer{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		// a manual extender is not in the directory, so its dialers are judged
		// by the drop timeout alone, and neither is a pinned address: its
		// dials wait out a hold on their own transport's schedule (K10)
		judge := self.settings.ExtenderDirectory != nil && len(self.extenderIpSecrets) == 0 &&
			!self.settings.pinnedExtenderIp.IsValid()
		for dialer, _ := range self.dialers {
			if dialer.extenderConfig == nil || dialer.persistent {
				continue
			}
			expired := func() bool {
				dialer.mutex.Lock()
				defer dialer.mutex.Unlock()

				if dialer.isLastSuccessWithLock() {
					return false
				}
				// the timeout runs from the later of creation and the last
				// error (E2). Judging it from the last error alone drops a
				// dialer that was expanded and never dialed on the very next
				// collapse, because its zero last error is older than any
				// timeout
				since := dialer.createTime
				if since.Before(dialer.lastErrorTime) {
					since = dialer.lastErrorTime
				}
				return self.settings.ExtenderDropTimeout <= now.Sub(since)
			}()
			if expired {
				dropDialers = append(dropDialers, dialer)
			} else if judge {
				judgeDialers = append(judgeDialers, dialer)
			}
		}
	}()

	if directory := self.settings.ExtenderDirectory; directory != nil {
		for _, dialer := range judgeDialers {
			// the address was held, revoked, expired or removed (E2)
			// or, while gated records are preferred, an open record whose
			// working connections drain (EXTENDER-UPDATE2 §1.1 rule 5)
			if !directory.ConnectAddressUsable(dialer.extenderConfig.Ip) {
				dropDialers = append(dropDialers, dialer)
			} else if self.extenderEvidence != nil && self.extenderEvidence.held(dialer.extenderConfig.Ip) {
				// held by this strategy's own failures, where it only reads
				// the directory
				dropDialers = append(dropDialers, dialer)
			}
		}
	}

	if len(dropDialers) == 0 {
		return
	}
	retiredDialers := []*clientDialer{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		for _, dialer := range dropDialers {
			if _, ok := self.dialers[dialer]; !ok {
				continue
			}
			retiredDialers = append(retiredDialers, dialer)
			delete(self.dialers, dialer)
		}
		if len(retiredDialers) != 0 {
			self.dialerGeneration++
		}
	}()
	for _, dialer := range retiredDialers {
		dialer.retire()
	}
}

// expandExtenderDialers adds one dialer per directory candidate address and
// carrier (E2). A manually configured extender replaces discovery entirely:
// its addresses are dialed on the fixed carrier ports, and `dialerWeights`
// already excludes every non-extender dialer while one is configured.
//
// The outer name is one random spoof domain per dialer (A10), from the list
// of the country the directory places this client in (SpoofCountryCode). With
// an empty spoof list the name is left empty and the dial presents no sni at
// all: the operator name the inner TLS is for must never appear in the outer
// ClientHello, and a connection to an ip literal carries no name anyway.
//
// When the list in force changes -- the client moved into or out of a country
// with a list of its own -- the extender dialers drawn from the other list are
// dropped first, so every address is drawn again from this one. Left in
// place, they would keep their addresses out of the expand, and on a network
// that refuses their names each failure would hold its address for the hold
// timeout. A live connection keeps running; only the dialer goes.
func (self *ClientStrategy) expandExtenderDialers() (expandedDialers []*clientDialer) {
	if self.settings.pinnedExtenderIp.IsValid() {
		return self.expandPinnedExtenderDialers()
	}
	if self.settings.ExpandExtenderProfileCount <= 0 {
		return []*clientDialer{}
	}

	// the directory is an external object; it is read with no lock held
	spoofDomains, spoofCountryCode := directorySpoofDomains(self.settings.ExtenderDirectory)
	borrowCountryCode := directoryBorrowCountryCode(self.settings.ExtenderDirectory)

	visitedExtenderIpProfiles := map[extenderIpProfile]bool{}
	visitedExtenderIps := []netip.Addr{}
	extenderIpSecrets := map[netip.Addr]string{}
	customExtenderGeneration := uint64(0)
	maxNewDialerCount := 0
	retiredDialers := []*clientDialer{}
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.closed {
			return
		}

		if self.extenderSpoofCountryCode != spoofCountryCode {
			for dialer, _ := range self.dialers {
				if dialer.IsExtender() && !dialer.persistent {
					retiredDialers = append(retiredDialers, dialer)
					delete(self.dialers, dialer)
				}
			}
			self.extenderSpoofCountryCode = spoofCountryCode
		}
		if len(retiredDialers) != 0 {
			self.dialerGeneration++
		}

		visitedExtenderProfileCount := 0
		visitedExtenderProfiles := map[ExtenderProfile]bool{}
		for dialer, _ := range self.dialers {
			if dialer.extenderConfig == nil {
				continue
			}
			visitedExtenderProfiles[dialer.extenderConfig.Profile] = true
			visitedExtenderIpProfiles[extenderIpProfile{
				ip:      dialer.extenderConfig.Ip,
				profile: dialer.extenderConfig.Profile,
			}] = true
			visitedExtenderIps = append(visitedExtenderIps, dialer.extenderConfig.Ip)
		}
		visitedExtenderProfileCount = len(visitedExtenderProfiles)
		maxNewDialerCount = min(
			self.settings.ExpandExtenderProfileCount,
			self.settings.MaxExtenderCount-visitedExtenderProfileCount,
		)
		extenderIpSecrets = maps.Clone(self.extenderIpSecrets)
		customExtenderGeneration = self.customExtenderGeneration
	}()
	for _, dialer := range retiredDialers {
		dialer.retire()
	}
	if maxNewDialerCount <= 0 {
		// at maximum extenders
		return []*clientDialer{}
	}

	// the directory is an external object; no lock is held here
	extenderConfigs := []*ExtenderConfig{}
	if 0 < len(extenderIpSecrets) {
		ips := slices.Collect(maps.Keys(extenderIpSecrets))
		slices.SortFunc(ips, func(a netip.Addr, b netip.Addr) int {
			return strings.Compare(a.String(), b.String())
		})
		for _, ip := range ips {
			extenderConfigs = append(
				extenderConfigs,
				extenderConfigsForCandidate(customExtenderCandidate(ip), extenderIpSecrets[ip], spoofDomains, borrowCountryCode)...,
			)
		}
	} else if directory := self.settings.ExtenderDirectory; directory != nil {
		// where the directory is only read, the addresses this strategy holds
		// itself are no candidates either
		if self.extenderEvidence != nil {
			visitedExtenderIps = append(visitedExtenderIps, self.extenderEvidence.heldIps()...)
		}
		// the connection draw of each family the host has (E2), under the
		// directory's gated preference (EXTENDER-UPDATE2 §1.1); with
		// DisableManualExtenders never a manual address no signed record
		// verifies
		familyCandidates := directory.ConnectCandidates(
			ExtenderDialIpVersions(),
			maxNewDialerCount,
			self.settings.DisableManualExtenders,
			visitedExtenderIps,
		)
		// interleave the families, so a dual-stack host does not spend its
		// whole expand budget on v4 before v6 is ever dialed
		for i := 0; ; i += 1 {
			taken := false
			for _, candidates := range familyCandidates {
				if i < len(candidates) {
					taken = true
					if !candidates[i].LimitedUntil.IsZero() {
						// a limited address is expanded once its backoff
						// passes, not dialed only to be turned away (A12)
						continue
					}
					extenderConfigs = append(
						extenderConfigs,
						extenderConfigsForCandidate(candidates[i], "", spoofDomains, borrowCountryCode)...,
					)
				}
			}
			if !taken {
				break
			}
		}
	}
	// a carrier the space's egress cannot carry is never dialed, so it never
	// counts against its extender (net_proxy_packet_path.go)
	extenderConfigs = dialableExtenderConfigs(&self.settings.ConnectSettings, extenderConfigs)

	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		// The returned slice is immediately selectable too; reject stale
		// construction before either publication or that fast path.
		if self.closed || customExtenderGeneration != self.customExtenderGeneration || spoofCountryCode != self.extenderSpoofCountryCode {
			return
		}

		// Another expansion may have published while candidates were built.
		// Keep the same address/profile uniqueness at the publication boundary.
		for dialer := range self.dialers {
			if extenderConfig := dialer.extenderConfig; extenderConfig != nil {
				visitedExtenderIpProfiles[extenderIpProfile{
					ip:      extenderConfig.Ip,
					profile: extenderConfig.Profile,
				}] = true
			}
		}

		for _, extenderConfig := range extenderConfigs {
			if maxNewDialerCount <= len(expandedDialers) {
				break
			}
			if self.extenderEvidence != nil && extenderConfig.Profile.ConnectMode == ExtenderConnectModeWebRtc &&
				self.settings.ConnectSettings.WebRtcExtenderCarrier == nil {
				// a strategy that only reads the directory has no carrier to
				// dial it with: the carrier and its signaling belong to the
				// owner that opened the directory's webrtc gate (S8)
				continue
			}
			ipProfile := extenderIpProfile{
				ip:      extenderConfig.Ip,
				profile: extenderConfig.Profile,
			}
			if visitedExtenderIpProfiles[ipProfile] {
				continue
			}
			visitedExtenderIpProfiles[ipProfile] = true
			dialer := newExtenderClientDialer(self.settings, extenderConfig, self.extenderEvidence)
			expandedDialers = append(expandedDialers, dialer)
			dialer.responseBodyShare = &self.responseBodyBudget
			self.dialers[dialer] = true
		}
		if len(expandedDialers) != 0 {
			self.dialerGeneration++
		}
	}()

	return
}

// expandPinnedExtenderDialers is expandExtenderDialers for a strategy pinned to
// one extender address (K10): one dialer per carrier of that address, whatever
// the directory's hold says, and never a dialer for another address. The
// address comes from the directory, or from the custom extenders with its
// secret. An address the directory does not know, may no longer dial, or has
// limited (A12) gets no dialer this round, and the pinned client waits. As in
// discovery, an address that still has a dialer is not expanded again: each
// expansion draws new outer names, so its profiles never repeat.
func (self *ClientStrategy) expandPinnedExtenderDialers() (expandedDialers []*clientDialer) {
	ip := self.settings.pinnedExtenderIp

	// the directory is an external object; it is read with no lock held
	spoofDomains, spoofCountryCode := directorySpoofDomains(self.settings.ExtenderDirectory)

	secret := ""
	custom := false
	retiredDialers := []*clientDialer{}
	expanded := func() bool {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if self.closed {
			return true
		}
		secret, custom = self.pinnedExtenderSecret, self.pinnedExtenderCustom
		// the outer names follow the spoof list in force, as discovery's do
		if self.extenderSpoofCountryCode != spoofCountryCode {
			for dialer := range self.dialers {
				if dialer.IsExtender() && !dialer.persistent {
					retiredDialers = append(retiredDialers, dialer)
					delete(self.dialers, dialer)
				}
			}
			self.extenderSpoofCountryCode = spoofCountryCode
			if len(retiredDialers) != 0 {
				self.dialerGeneration++
			}
		}
		return self.hasExtenderDialerWithLock(ip)
	}()
	for _, dialer := range retiredDialers {
		dialer.retire()
	}
	if expanded {
		return []*clientDialer{}
	}

	var candidate *ExtenderCandidate
	if custom {
		candidate = customExtenderCandidate(ip)
	} else {
		candidate = self.settings.ExtenderDirectory.PinnedCandidate(ip)
	}
	if candidate == nil || !candidate.LimitedUntil.IsZero() {
		return []*clientDialer{}
	}
	extenderConfigs := dialableExtenderConfigs(&self.settings.ConnectSettings, extenderConfigsForCandidate(
		candidate,
		secret,
		spoofDomains,
		directoryBorrowCountryCode(self.settings.ExtenderDirectory),
	))

	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		// another expansion may have published while the configs were built
		if self.closed || spoofCountryCode != self.extenderSpoofCountryCode || self.hasExtenderDialerWithLock(ip) {
			return
		}
		for _, extenderConfig := range extenderConfigs {
			dialer := newExtenderClientDialer(self.settings, extenderConfig, self.extenderEvidence)
			expandedDialers = append(expandedDialers, dialer)
			dialer.responseBodyShare = &self.responseBodyBudget
			self.dialers[dialer] = true
		}
		if len(expandedDialers) != 0 {
			self.dialerGeneration++
		}
	}()
	return expandedDialers
}

// Whether a dialer of this extender address is in the set.
func (self *ClientStrategy) hasExtenderDialerWithLock(ip netip.Addr) bool {
	for dialer := range self.dialers {
		if extenderConfig := dialer.extenderConfig; extenderConfig != nil && extenderConfig.Ip.Unmap() == ip {
			return true
		}
	}
	return false
}

// The candidate of a custom extender, which no record describes: every carrier
// on its fixed port (E2).
func customExtenderCandidate(ip netip.Addr) *ExtenderCandidate {
	return &ExtenderCandidate{
		Ip:        ip,
		IpVersion: addressIpVersion(ip),
		Carriers:  []string{ExtenderCarrierTcp, ExtenderCarrierQuic, ExtenderCarrierDns},
		TcpPort:   ExtenderTcpPort,
		UdpPort:   ExtenderQuicPort,
		DnsPort:   ExtenderDnsPort,
		DnsPorts:  []int{ExtenderDnsPort},
		DnsTld:    DefaultExtenderDnsTld,
		Source:    ExtenderSourceManual,
	}
}

// One dialer for one extender config, as discovery expands it (E2).
func newExtenderClientDialer(settings *ClientStrategySettings, extenderConfig *ExtenderConfig, extenderEvidence *clientStrategyExtenderEvidence) *clientDialer {
	return &clientDialer{
		description:        fmt.Sprintf("extender %s", extenderConfig.Profile.ConnectMode),
		createTime:         time.Now(),
		minimumWeight:      settings.ExtenderMinimumWeight,
		priority:           extenderDialerPriority(extenderConfig.Profile.ConnectMode),
		dialTlsContext:     newExtenderDialTlsContext(&settings.ConnectSettings, extenderConfig, clientWebSocketNextProtos),
		httpDialTlsContext: newExtenderDialTlsContext(&settings.ConnectSettings, extenderConfig, clientHttpNextProtos),
		extenderConfig:     extenderConfig,
		extenderEvidence:   extenderEvidence,
		settings:           settings,
	}
}

// One address paired with one carrier profile, which is what makes a dialer
// unique: the same profile on two addresses is two dialers.
type extenderIpProfile struct {
	ip      netip.Addr
	profile ExtenderProfile
}

// The dialer priority of a carrier (E2). tcp is tried before quic before dns,
// which is the order of how ordinary the traffic looks. webrtc comes last
// (EXTENDER.md S3, S8): it is a second path that needs this client's own
// exchange connection to signal through, the order orderedExtenderCarriers
// gives the feed and the probes.
func extenderDialerPriority(connectMode ExtenderConnectMode) int {
	switch connectMode {
	case ExtenderConnectModeQuic:
		return 110
	case ExtenderConnectModeDns:
		return 120
	case ExtenderConnectModeWebRtc:
		return 130
	default:
		return 100
	}
}

// One extender config per carrier the candidate lists (E2, E5). The dns
// config is one dial that races every port of the carrier (L2,
// net_extender_dns_ports.go): the ports the record lists, then whichever of
// 4053 and 53 it does not. The identity key of a verified record is carried
// into the config so the outer leaf is checked against it (B3). Each config
// fronts with one random name of `spoofDomains`, the list in force
// (directorySpoofDomains). The tcp config also carries the record's camouflage
// key and the client's borrow country (borrowCountryCode, the directory's
// SpoofCountryCode), so its dial fronts the camouflaged attempt with the name
// the extender covers (EXTENDER-UPDATE2 §3.1, §3.2). The webrtc config is no
// ip:port dial: the carrier signals to the record's rendezvous id, and there is
// no outer tls to front, so it carries no outer name (EXTENDER.md S1, S8).
func extenderConfigsForCandidate(
	candidate *ExtenderCandidate,
	secret string,
	spoofDomains *spoofDomainList,
	borrowCountryCode string,
) []*ExtenderConfig {
	extenderConfigs := []*ExtenderConfig{}
	appendConfig := func(profile ExtenderProfile, dnsPorts []int) {
		if profile.ConnectMode != ExtenderConnectModeWebRtc {
			profile.ServerName = spoofDomains.random()
		}
		if profile.Port <= 0 {
			return
		}
		extenderConfig := &ExtenderConfig{
			Profile:   profile,
			Ip:        candidate.Ip,
			Secret:    secret,
			PublicKey: slices.Clone(candidate.PublicKey),
			DnsPorts:  dnsPorts,
		}
		if profile.ConnectMode == ExtenderConnectModeTcpTls {
			extenderConfig.RealityPublicKey = slices.Clone(candidate.RealityPublicKey)
			extenderConfig.CamouflageCountryCode = borrowCountryCode
		}
		extenderConfigs = append(extenderConfigs, extenderConfig)
	}
	for _, carrier := range candidate.Carriers {
		connectMode, ok := ExtenderConnectModeForCarrier(carrier)
		if !ok {
			continue
		}
		profile := ExtenderProfile{
			ConnectMode: connectMode,
		}
		switch connectMode {
		case ExtenderConnectModeQuic:
			profile.Port = candidate.UdpPort
			appendConfig(profile, nil)
		case ExtenderConnectModeDns:
			profile.DnsTld = candidate.DnsTld
			dnsPorts := candidate.dnsCarrierPorts()
			if 0 < len(dnsPorts) {
				profile.Port = dnsPorts[0]
			}
			appendConfig(profile, dnsPorts)
		case ExtenderConnectModeWebRtc:
			// the port is the tcp carrier's default only so the request
			// authority is well formed, as the operator's webrtc probe sets it:
			// nothing dials it, and a record's tcp port says nothing about
			// this carrier (webRtcProbeExtenderConfig)
			profile.Port = ExtenderTcpPort
			appendConfig(profile, nil)
		default:
			profile.Port = candidate.TcpPort
			// fragment and reorder apply to tcp only
			profile.Fragment = mathrand.IntN(2) != 0
			profile.Reorder = mathrand.IntN(2) != 0
			appendConfig(profile, nil)
		}
	}
	return extenderConfigs
}

// waitForExtenderInitialSample is the E4 startup gate. It waits only while the
// directory has nothing usable AND a network client is still on its first
// attempt, for at most ExtenderInitialSampleTimeout. A stored directory, a
// completed first attempt, or no network client at all never waits: the gate
// exists so a cold start does not dial without the extenders it is about to
// learn, not to delay anything else.
//
// The gate starts every dial and GET, and almost every call finds no sample
// pending. A call that does not wait creates no timer and copies nothing.
func (self *ClientStrategy) waitForExtenderInitialSample(ctx context.Context) {
	directory := self.settings.ExtenderDirectory
	if directory == nil || self.settings.ExtenderInitialSampleTimeout <= 0 {
		return
	}
	var timeout <-chan time.Time
	for {
		state, update := directory.InitialSampleMonitor().Get()
		if state != ExtenderInitialSamplePending {
			return
		}
		if 0 < directory.UsableCount(0) {
			return
		}
		if timeout == nil {
			// the first wait: custom extenders never wait, and one timer
			// bounds every pass after this
			if 0 < len(self.CustomExtenders()) {
				return
			}
			timeout = time.After(self.settings.ExtenderInitialSampleTimeout)
		}
		select {
		case <-ctx.Done():
			return
		case <-self.ctx.Done():
			return
		case <-update:
		case <-timeout:
			return
		}
	}
}

// non-extender dialers are never dropped
type clientDialer struct {
	description string
	// Set at construction and never changed, so it is read without the mutex.
	// The drop timeout is judged from the later of this and lastErrorTime, so a
	// dialer that was expanded but never dialed survives to its first attempt
	// (E2).
	createTime time.Time
	// persistent dialers were supplied explicitly and are not discovery cache.
	persistent    bool
	minimumWeight float32
	// 0 is max
	priority int
	// A dialer a race starts late, beside the others still out, and never
	// ends for their win: alt whodis (L4), the slowest path, whose handshake a
	// faster dialer's win would end (parallelEvalWithRouteHedge). Constant
	// after construction.
	lastResort bool

	// WebSocket upgrades require HTTP/1.1, while ordinary API requests can
	// negotiate HTTP/2. Keep protocol-specific TLS dialers so enabling h2 for
	// the API cannot make gorilla/websocket receive an h2 connection it cannot
	// speak.
	dialTlsContext     DialTlsContextFunction
	httpDialTlsContext DialTlsContextFunction
	// its dials report their tcp connection (startDialHandshake), so that an h1
	// dial's attempt takes its memory there
	takesMemoryAtHandshake bool
	// dialContext, when set, is this dialer's PLAIN dial, for the schemes that
	// have no tls dialer to reach a strategy through: http:// and ws://.
	// Without it those schemes fall back to the shared ConnectSettings dial,
	// which ignores the dialer entirely -- so an extender-only strategy
	// silently dialed the destination directly and looked like it worked.
	dialContext DialContextFunction
	// httpClientFactory, when set, builds the api client of this dialer
	// instead of the default http.Transport over httpDialTlsContext. The alt
	// dialers use it for an http3 round tripper (L4). A dialer that carries
	// one has no dialTlsContext, so it is api only.
	httpClientFactory func() *http.Client

	extenderConfig *ExtenderConfig
	// where an extender dialer of a strategy that only reads its directory
	// keeps its outcomes (`ExtenderDirectoryReadOnly`), nil when they go to
	// the directory. Never changed after construction.
	extenderEvidence *clientStrategyExtenderEvidence
	// the server of a VLESS dialer, nil for every other dialer. Never changed
	// after construction.
	vlessConfig *VlessConfig
	// Immutable configuration identity for routes whose description is shared.
	// This opaque key never replaces the public description or telemetry family.
	strategyKey string

	mutex           sync.Mutex
	successCount    uint64
	errorCount      uint64
	lastSuccessTime time.Time
	lastErrorTime   time.Time
	// the extender answered this dialer 429 and is left alone until then
	// (A12), which is not an error. The directory keeps the same for its
	// address; this is what a manual extender, which it does not know, has.
	limitedUntil time.Time
	// the silent-route hedge's holdoff of this route after its copies lost
	// to its own answer (ClientStrategy.noteSilentRouteCopies)
	silentCopyHold silentRouteCopyHold
	// the longest time the route lately took to answer a contract request or
	// its hello, zero for none (noteAnswerTime)
	answerDuration time.Duration

	httpClient      *http.Client
	httpPool        *clientHttpPool
	websocketDialer *websocket.Dialer
	// the strategy's body share, which bounds the HTTP/2 stream receive
	// window of the api client this dialer builds
	// (responseBodyHttp2StreamWindowByteCount); nil outside a strategy. Set
	// before the dialer joins the strategy and never changed.
	responseBodyShare *apiLedger
	// Retired dialers can still be held by an evaluation snapshot. They may
	// finish an acquired request, but must never construct another HTTP pool.
	retired bool
	// the handshake turn of the route's API connections: holds one token
	// while one dials past what the strategy's API share grants
	// (net_http_api_memory.go); made with the first client
	apiHandshakeTurn chan struct{}

	settings *ClientStrategySettings
}

// nativeHttp2Config applies the socket-progress invariant shared by every
// native net/http HTTP/2 client. WriteByteTimeout renews whenever bytes move,
// so ConnectTimeout bounds a stalled write without limiting a healthy request.
func nativeHttp2Config(settings *ConnectSettings) *http.HTTP2Config {
	return &http.HTTP2Config{
		WriteByteTimeout: settings.ConnectTimeout,
	}
}

// Info is the dialer as a completed dial reports it (K1). A nil dialer -- no
// dial completed -- reports nothing rather than panicking, so a caller can pass
// the result of a failed eval straight through.
func (self *clientDialer) Info() *DialerInfo {
	if self == nil {
		return nil
	}
	info := &DialerInfo{
		Description: self.description,
		strategyKey: self.dialerKey(),
		relay:       self.extenderConfig != nil || self.vlessConfig != nil,
	}
	if self.extenderConfig != nil {
		info.ExtenderIp = self.extenderConfig.Ip.Unmap()
	}
	return info
}

var errClientDialerRetired = errors.New("client dialer retired")

// Returns the reusable HTTP owner, or nil after terminal retirement. Pool
// resets remain reusable; an acquired request releases its owner after the
// complete response has been materialized.
func (self *clientDialer) HttpClient() *http.Client {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.httpClientWithLock()
}

// The evaluation lease covers lazy response consumption and cancellation,
// not just the client.Do call that returns response headers.
func (self *clientDialer) acquireHttpClient() (*http.Client, *clientHttpPool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	httpClient := self.httpClientWithLock()
	if httpClient == nil || !self.httpPool.acquire() {
		return nil, nil
	}
	return httpClient, self.httpPool
}

// Constructs one owner with the cached client under the dialer lock.
func (self *clientDialer) httpClientWithLock() *http.Client {
	if self.retired {
		return nil
	}
	if self.httpPool == nil {
		self.httpPool = newClientHttpPool()
		self.httpPool.httpClient = self.httpClient
	}

	if self.httpClient == nil {
		if self.httpClientFactory != nil {
			self.httpClient = self.httpClientFactory()
		} else {
			self.httpClient = self.newHttpClientWithLock(
				self.httpPool,
				self.settings.RequestTimeout,
				self.settings.ConnectTimeout,
			)
		}
		self.httpPool.httpClient = self.httpClient
	}
	return self.httpClient
}

// Lends a client of its own for one request whose bounds are longer than the
// strategy's (ClientStrategy.httpSerial): `requestTimeout` bounds the request
// and `responseHeaderTimeout` its wait for the response headers once it is
// written, over the same dials as the cached client. The cached client's
// transport holds those bounds for every request it carries, so it cannot
// lengthen them for one. The client is a one-request owner: the release of the
// result that acquired it drains it, which closes every socket it dialed. A
// dialer with a client factory (the alt dialers) builds the client there, with
// the longer timeout; its round tripper has no response-header wait to
// lengthen. Nil after terminal retirement, as acquireHttpClient.
//
// The client's transport caps its connections as the cached client's does
// (HttpMaxConnsPerHost), a cap its one request never reaches, and clients do
// not share a cap. They need none: their one caller, an extender activation
// post (PostExtenderActivate), sends its attempts one at a time, without the
// silent-route hedge, and an activator posts one activation at a time, so
// these clients hold one handshake at a time for each post.
func (self *clientDialer) acquireOneRequestHttpClient(
	requestTimeout time.Duration,
	responseHeaderTimeout time.Duration,
) (*http.Client, *clientHttpPool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.retired {
		return nil, nil
	}
	httpPool := newClientHttpPool()
	if self.httpClientFactory != nil {
		httpPool.httpClient = self.httpClientFactory()
		httpPool.httpClient.Timeout = requestTimeout
	} else {
		httpPool.httpClient = self.newHttpClientWithLock(httpPool, requestTimeout, responseHeaderTimeout)
	}
	httpPool.acquire()
	// terminal at once, so the one release drains it
	httpPool.retire()
	return httpPool.httpClient, httpPool
}

// A new api client over this dialer's dials, owned by `httpPool`, where every
// socket it dials is registered. `requestTimeout` bounds each request, and
// `responseHeaderTimeout` each request's wait for its response headers once it
// is written.
func (self *clientDialer) newHttpClientWithLock(
	httpPool *clientHttpPool,
	requestTimeout time.Duration,
	responseHeaderTimeout time.Duration,
) *http.Client {
	dialTlsContext := self.httpDialTlsContext
	if dialTlsContext == nil {
		dialTlsContext = self.dialTlsContext
	} else {
		// a refusing PQ-on client checks a new connection before net/http
		// sends a byte on it, over this dialer's http/1.1 dial
		// (platform_auth_transport.go)
		dialTlsContext = self.settings.PlatformAuthPolicy.wrapHttpDialTls(dialTlsContext, self.dialTlsContext)
	}
	// control-dial evidence: while an egress interface is forced (the
	// windows service/app providing a tunnel), each api dial logs its
	// local bind address so tester logs prove the escape path. See
	// egress_dial.go; a no-op everywhere else. A dial this host aborted, as a
	// phone's vpn establishing does, is dialed again (control_dial_abort.go).
	dialTlsContext = redialAbortedControlDial("api", &self.settings.ConnectSettings,
		wrapControlDial("api", self.settings.ConnectSettings.Log, true, dialTlsContext))
	transport := &http.Transport{
		// a new connection holds its handshake in the strategy's API share
		// while it dials (net_http_api_memory.go)
		DialTLSContext:        httpPool.dialContext(redialDeadConn(self.apiTlsHandshakeDialWithLock(dialTlsContext)), true),
		IdleConnTimeout:       self.settings.ConnectSettings.IdleConnTimeout,
		TLSHandshakeTimeout:   self.settings.ConnectSettings.TlsTimeout,
		ResponseHeaderTimeout: responseHeaderTimeout,
		ExpectContinueTimeout: self.settings.ConnectTimeout,
		// Reuse a small burst of idle HTTP/1 control connections so
		// successive bursts need fewer handshakes on a busy access link.
		MaxIdleConnsPerHost: 4,
		DisableKeepAlives:   false,
		ReadBufferSize:      self.settings.HttpReadBufferSize,
		WriteBufferSize:     self.settings.HttpWriteBufferSize,
		// A custom DialTLSContext disables net/http's automatic HTTP/2
		// attempt unless this is set. ConnectControl and peer-key requests
		// arrive in parallel while a provider window forms; keeping the
		// implicit HTTP/1.1 fallback opened one TLS connection per request,
		// repeatedly paying the pinned P-384 certificate-chain verification
		// and creating visible CPU/pause bursts on mobile. HTTP/2
		// multiplexes those requests over the established connection.
		ForceAttemptHTTP2: true,
		// a burst on a cold pool waits for the first connections instead of
		// dialing one a request; HTTP/2 carries them all (HttpMaxConnsPerHost)
		MaxConnsPerHost: self.settings.HttpMaxConnsPerHost,
	}
	// A control-plane connection that went dark AFTER connecting is
	// invisible to any dial-time policy: http/2 multiplexes every later
	// request onto it and each one hangs to the request timeout, for as
	// long as the idle pool holds it. Go performs NO health check when
	// SendPingTimeout is zero (net/http.HTTP2Config: "If zero, no health
	// check is performed"), which is what leaves that connection in the
	// pool. The ping is what turns a silent pool poisoning into an
	// eviction.
	//
	// Built unconditionally. The memory-budget fields below are set only
	// when an embedder asked for them -- that guard is about the mobile
	// heap -- but it used to gate the whole config, so a desktop build had
	// no HTTP2Config at all and therefore no health check either.
	transport.HTTP2 = nativeHttp2Config(&self.settings.ConnectSettings)
	transport.HTTP2.SendPingTimeout = self.settings.Http2SendPingTimeout
	transport.HTTP2.PingTimeout = self.settings.Http2PingTimeout
	if 0 < self.settings.Http2MaxDecoderHeaderTableSize ||
		0 < self.settings.Http2MaxEncoderHeaderTableSize ||
		0 < self.settings.Http2MaxReceiveBufferPerConnection ||
		0 < self.settings.Http2MaxReceiveBufferPerStream {
		transport.HTTP2.MaxDecoderHeaderTableSize = self.settings.Http2MaxDecoderHeaderTableSize
		transport.HTTP2.MaxEncoderHeaderTableSize = self.settings.Http2MaxEncoderHeaderTableSize
		transport.HTTP2.MaxReceiveBufferPerConnection = self.settings.Http2MaxReceiveBufferPerConnection
		transport.HTTP2.MaxReceiveBufferPerStream = self.settings.Http2MaxReceiveBufferPerStream
	}
	// streams stopped mid body while their answers wait for the body share
	// leave the turn's holder its window (net_http_body_ledger.go)
	if streamWindowByteCount, ok := self.responseBodyHttp2StreamWindowByteCount(); ok {
		transport.HTTP2.MaxReceiveBufferPerStream = int(streamWindowByteCount)
	}
	// Plain http:// has no tls dialer through which to reach ConnectSettings.
	// Always install its DialContext seam so an explicit caller dial remains
	// authoritative and, without one, the configured resolver, family policy,
	// proxy, and address race still apply. https:// uses the dialTlsContext
	// chain above, which reaches the same ConnectSettings.DialContext boundary.
	//
	// A dialer with its own plain dial -- an extender -- uses that instead.
	// The shared settings dial goes straight to the destination, which for
	// an extender dialer is the one thing it must not do.
	if self.dialContext != nil {
		transport.DialContext = httpPool.dialContext(self.dialContext, false)
	} else {
		transport.DialContext = httpPool.dialContext(self.settings.ConnectSettings.DialContext, false)
	}
	// Plain http has no TLS handshake for the cap to bound and no HTTP/2 to
	// carry its requests on one connection: HTTP/1.1 needs a connection for
	// each request at once, and under the cap the plain api urls of test and
	// fixture servers would take turns. A copy of the transport without the
	// cap carries them; the pool closes its idle connections with the
	// client's (clientHttpPool.plainTransport).
	if 0 < transport.MaxConnsPerHost {
		plainTransport := transport.Clone()
		plainTransport.MaxConnsPerHost = 0
		transport.RegisterProtocol("http", plainTransport)
		httpPool.plainTransport = plainTransport
	}
	return &http.Client{
		Transport: transport,
		Timeout:   requestTimeout,
	}
}

func (self *clientDialer) WsDialer(settings *ClientStrategySettings) *websocket.Dialer {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if self.websocketDialer == nil {
		var netDialTlsContext DialTlsContextFunction
		if self.dialTlsContext != nil {
			// control-dial evidence for the platform transport dials, same as
			// HttpClient's api tag. See egress_dial.go. A dial this host
			// aborted is dialed again (control_dial_abort.go).
			dialTlsContext := redialAbortedControlDial("platform", &settings.ConnectSettings,
				wrapControlDial("platform", settings.ConnectSettings.Log, true, self.dialTlsContext))
			netDialTlsContext = func(
				ctx context.Context,
				network string,
				address string,
			) (net.Conn, error) {
				conn, err := dialTlsContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				// a refusing PQ-on client checks the connection before the
				// upgrade that carries its credential (platform_auth_transport.go)
				conn, err = settings.PlatformAuthPolicy.checkH1Dial(ctx, address, conn)
				if err != nil {
					return nil, err
				}
				return NewWebSocketWriteBatchConn(conn), nil
			}
		}
		// pool, size := MessagePool(2048)
		self.websocketDialer = &websocket.Dialer{
			NetDialTLSContext: netDialTlsContext,
			HandshakeTimeout:  settings.HandshakeTimeout,
			ReadBufferSize:    settings.WebSocketReadBufferSize,
			WriteBufferSize:   settings.WebSocketWriteBufferSize,
			// WriteBufferPool: pool,
			EnableCompression: false,
		}
		// Plain ws:// has no tls dialer through which to reach ConnectSettings.
		// Always install its DialContext seam so an explicit caller dial remains
		// authoritative and, without one, the configured resolver, family policy,
		// proxy, and address race still apply. wss:// uses the dialTlsContext chain
		// above, which reaches the same ConnectSettings.DialContext boundary.
		//
		// A dialer with its own plain dial -- an extender -- uses that instead,
		// with the same control-dial evidence the tls path records. The shared
		// settings dial reaches the destination directly, which is precisely
		// what an extender dialer exists to avoid.
		plainDialContext := settings.ConnectSettings.DialContext
		if self.dialContext != nil {
			plainDialContext = redialAbortedControlDial("platform", &settings.ConnectSettings, wrapControlDial(
				"platform", settings.ConnectSettings.Log, true, self.dialContext,
			))
		}
		self.websocketDialer.NetDialContext = func(
			ctx context.Context,
			network string,
			address string,
		) (net.Conn, error) {
			conn, err := plainDialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			if err := startDialHandshake(ctx); err != nil {
				conn.Close()
				return nil, err
			}
			return NewWebSocketWriteBatchConn(conn), nil
		}
	}
	return self.websocketDialer
}

func (self *clientDialer) Weight() float32 {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	c := self.successCount + self.errorCount
	if 0 < c {
		return max(float32(float64(self.successCount)/float64(c)), self.minimumWeight)
	} else {
		return self.minimumWeight
	}
}

// Update records one completed dial outcome. An extender dialer also reports
// the outcome to the directory, which is what drives the hold, warning and
// removal policy of E1. The directory is an external object, so it is called
// with no lock held.
func (self *clientDialer) Update(handleCtx context.Context, err error) {
	if err != nil {
		if handleCtx.Err() != nil {
			return
		}
		// Admission pressure says nothing about reachability only when it is
		// the complete original outcome. Inspect outside the dialer lock and
		// do not let one memory/429 leaf hide a hard or canceled sibling.
		causes := flattenHttpRequestCauses(err)
		admissionOnly, limited := len(causes) != 0, false
		var retryAfter time.Duration
		for _, cause := range causes {
			if cause.err == errExtenderMemoryBudget || cause.err == errDialMemoryBudget {
				continue
			}
			if limit, ok := cause.err.(*ExtenderLimitedError); ok && limit != nil && self.extenderConfig != nil {
				limited = true
				retryAfter = max(retryAfter, limit.RetryAfter)
				continue
			}
			admissionOnly = false
			break
		}
		if admissionOnly {
			if limited && handleCtx.Err() == nil {
				self.limit(retryAfter)
			}
			return
		}
	}
	recorded := false
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()

		if err == nil {
			self.successCount += 1
			self.lastSuccessTime = time.Now()
			recorded = true
		} else {
			select {
			case <-handleCtx.Done():
				// ignore any error is the context is canceled
			default:
				self.errorCount += 1
				self.lastErrorTime = time.Now()
				recorded = true
			}
		}
	}()
	if !recorded || self.extenderConfig == nil || self.settings == nil {
		return
	}
	if self.extenderEvidence != nil {
		// a directory this strategy only reads hears nothing of its dials
		if err == nil {
			self.extenderEvidence.recordSuccess(self.extenderConfig.Ip)
		} else {
			self.extenderEvidence.recordFailure(self.extenderConfig.Ip, self.extenderConfig.Profile.ConnectMode)
		}
		return
	}
	directory := self.settings.ExtenderDirectory
	if directory == nil {
		return
	}
	if err == nil {
		directory.RecordSuccess(self.extenderConfig.Ip, self.extenderConfig.Profile.ConnectMode)
	} else {
		directory.RecordFailure(self.extenderConfig.Ip, self.extenderConfig.Profile.ConnectMode)
	}
}

// Leaves a limited extender alone for its backoff (A12). The directory keeps
// the backoff of an address it knows, which is what LimitedUntil reads; the
// dialer keeps its own only for an address the directory does not know, such
// as a manual extender's, with the directory's bounds.
func (self *clientDialer) limit(retryAfter time.Duration) {
	directorySettings := DefaultExtenderDirectorySettings()
	if self.settings != nil && self.settings.ExtenderDirectory != nil {
		directory := self.settings.ExtenderDirectory
		// a directory this strategy only reads keeps no limit of its: the
		// extender limited this strategy's path, which the dialer keeps
		if self.extenderEvidence == nil && !directory.RecordLimited(self.extenderConfig.Ip, retryAfter).IsZero() {
			return
		}
		directorySettings = directory.settings
	}
	backoff := min(
		directorySettings.extenderLimitedSettings().JitterBackoff(retryAfter, directorySettings.ExtenderLimitedBackoff),
		directorySettings.MaxHoldTimeout,
	)
	limitedUntil := time.Now().Add(backoff)
	self.mutex.Lock()
	defer self.mutex.Unlock()
	if self.limitedUntil.Before(limitedUntil) {
		self.limitedUntil = limitedUntil
	}
}

// When this dialer stops being limited (A12): the later of its own backoff and
// its address's in the directory, zero when neither is limited now.
func (self *clientDialer) LimitedUntil() time.Time {
	var limitedUntil time.Time
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		if time.Now().Before(self.limitedUntil) {
			limitedUntil = self.limitedUntil
		}
	}()
	if self.extenderConfig == nil || self.settings == nil || self.settings.ExtenderDirectory == nil {
		return limitedUntil
	}
	// the directory is an external object, asked with no lock held
	if addressLimitedUntil := self.settings.ExtenderDirectory.AddressLimitedUntil(self.extenderConfig.Ip); limitedUntil.Before(addressLimitedUntil) {
		limitedUntil = addressLimitedUntil
	}
	return limitedUntil
}

// Reports whether this dialer can carry a websocket dial. An api-only dialer
// -- the alt dialers of L4 -- has no tls dial context at all, and dialing
// through gorilla's own default instead would silently bypass the whole
// strategy. Constant after construction.
func (self *clientDialer) supportsWebSocket() bool {
	return self.dialTlsContext != nil
}

func (self *clientDialer) IsExtender() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return self.extenderConfig != nil
}

// Whether the dialer reaches its destination through a relay -- an extender
// or a VLESS server -- that resolves the destination name itself.
func (self *clientDialer) relays() bool {
	return self.IsExtender() || self.vlessConfig != nil
}

// Reports whether the latest completed outcome succeeded. The caller holds
// mutex.
func (self *clientDialer) isLastSuccessWithLock() bool {
	return 0 < self.successCount && !self.lastSuccessTime.Before(self.lastErrorTime)
}

func (self *clientDialer) IsLastSuccess() bool {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	return self.isLastSuccessWithLock()
}

func (self *clientDialer) String() string {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if self.extenderConfig != nil {
		return fmt.Sprintf("extender (%v) success=%d error=%d", self.extenderConfig, self.successCount, self.errorCount)
	} else {
		return fmt.Sprintf("%s success=%d error=%d", self.description, self.successCount, self.errorCount)
	}
}

// Resets the pooled owner while leaving the dialer available after a network
// change. Requests that already acquired the old owner release it separately.
// The silent-route holdoff goes with the owner: it judged the old sockets'
// path, which the next ones need not share.
func (self *clientDialer) Close() {
	httpPool := func() *clientHttpPool {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		httpPool := self.httpPool
		if httpPool == nil && self.httpClient != nil {
			httpPool = newClientHttpPool()
			httpPool.httpClient = self.httpClient
		}
		self.httpClient = nil
		self.httpPool = nil
		self.silentCopyHold = silentRouteCopyHold{}
		self.answerDuration = 0
		return httpPool
	}()
	if httpPool != nil {
		httpPool.retire()
	}
}

// Permanently removes the pool owner. An evaluation that already acquired
// it may finish; the last result releases the retired pool's native streams.
func (self *clientDialer) retire() {
	func() {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		self.retired = true
	}()
	self.Close()
}

func (self *clientDialer) shedMemory() {
	httpClient, httpPool := func() (*http.Client, *clientHttpPool) {
		self.mutex.Lock()
		defer self.mutex.Unlock()
		return self.httpClient, self.httpPool
	}()
	if httpClient != nil {
		httpClient.CloseIdleConnections()
	}
	if httpPool != nil && httpPool.plainTransport != nil {
		httpPool.plainTransport.CloseIdleConnections()
	}
}

type ApiCallback[R any] interface {
	Result(result R, err error)
}

// for internal use
type simpleApiCallback[R any] struct {
	callback func(result R, err error)
}

func NewApiCallback[R any](callback func(result R, err error)) ApiCallback[R] {
	return &simpleApiCallback[R]{
		callback: callback,
	}
}

func NewNoopApiCallback[R any]() ApiCallback[R] {
	return &simpleApiCallback[R]{
		callback: func(result R, err error) {},
	}
}

func (self *simpleApiCallback[R]) Result(result R, err error) {
	self.callback(result, err)
}

type ApiCallbackResult[R any] struct {
	Result R
	Error  error
}

func NewBlockingApiCallback[R any](ctx context.Context) (ApiCallback[R], chan ApiCallbackResult[R]) {
	c := make(chan ApiCallbackResult[R])
	apiCallback := NewApiCallback[R](func(result R, err error) {
		r := ApiCallbackResult[R]{
			Result: result,
			Error:  err,
		}
		select {
		case <-ctx.Done():
		case c <- r:
		}
	})
	return apiCallback, c
}

func HttpPostWithStrategyRaw(
	ctx context.Context,
	clientStrategy *ClientStrategy,
	requestUrl string,
	requestBodyBytes []byte,
	byJwt string,
) ([]byte, error) {
	return httpPostWithStrategyRaw(ctx, clientStrategy, requestUrl, requestBodyBytes, byJwt, false, 0)
}

// Only the private control-call boundary enables this self-reported marker.
// Hello discovery and shared strategy headers remain untouched.
// `requestTimeout` is the post's own budget where it outlasts the strategy's
// bounds (ClientStrategy.httpSerial), and 0 keeps the strategy's.
func httpPostWithStrategyRaw(
	ctx context.Context,
	clientStrategy *ClientStrategy,
	requestUrl string,
	requestBodyBytes []byte,
	byJwt string,
	probeControl bool,
	requestTimeout time.Duration,
) ([]byte, error) {
	parsedUrl, err := url.Parse(requestUrl)
	if err != nil {
		return nil, &RequestNotSentError{Err: err}
	}

	// after a refusal of the credential on this route, wait for its turn
	rateLimitSettings := clientStrategy.settings.HttpRateLimitSettings
	rateLimitTicket, err := processHttpRateLimits.admit(ctx, rateLimitSettings, byJwt, "POST", parsedUrl)
	if err != nil {
		return nil, &RequestNotSentError{Err: err}
	}

	// the request's slot and its memory counted in its owner's ledger, held
	// from here until it returns, or until its call decodes the answer
	// (net_http_api_memory.go). Taken before the request is built, so a
	// request waiting for its slot holds nothing of its own
	memoryCtx, endMemory, err := clientStrategy.beginApiRequest(ctx, parsedUrl, requestTimeout)
	if err != nil {
		return nil, &RequestNotSentError{Err: err}
	}
	defer endMemory()

	request, err := http.NewRequestWithContext(
		memoryCtx,
		"POST",
		requestUrl,
		bytes.NewReader(requestBodyBytes),
	)
	if err != nil {
		return nil, &RequestNotSentError{Err: err}
	}

	request.Header.Add("Content-Type", "text/json")
	setClientInfoHeader(ctx, request.Header)
	// every attempt clones the request, so the transport's resends carry the
	// operation's key (api_idempotency.go)
	setIdempotencyKeyHeader(ctx, request.Header)
	if probeControl {
		request.Header.Set(ControlProbeTelemetryHeader, "1")
	}

	if byJwt != "" {
		auth := fmt.Sprintf("Bearer %s", byJwt)
		request.Header.Add("Authorization", auth)
	}

	helloRequest, err := HelloRequestFromUrl(memoryCtx, requestUrl, byJwt)
	if err != nil {
		return nil, &RequestNotSentError{Err: err}
	}

	sendTime := time.Now()
	r, err := clientStrategy.httpSerial(request, helloRequest, requestTimeout)
	if err != nil {
		return nil, err
	}
	if clock := platformClockFromContext(ctx); clock != nil && r.response != nil {
		// any answer, an error status too, is the platform's
		clock.observeHttpDate(r.response.Header, sendTime, time.Now())
	}

	if http.StatusOK != r.response.StatusCode {
		// the response body is the error message. Typed so a caller can act on the
		// status -- notably 402, whose body carries x402 payment terms.
		statusErr := &HttpStatusError{
			StatusCode: r.response.StatusCode,
			Status:     r.response.Status,
			Body:       r.bodyBytes,
			RetryAfter: httpResponseRetryAfter(rateLimitSettings, r.response.Header),
		}
		processHttpRateLimits.record(rateLimitTicket, rateLimitSettings, statusErr)
		return nil, statusErr
	}
	processHttpRateLimits.record(rateLimitTicket, rateLimitSettings, nil)

	return r.bodyBytes, nil
}

// HttpStatusError carries a non-200 response so callers can act on the STATUS rather
// than string-matching an error message.
//
// This matters for 402: when a network is over its plan and the caller asked for
// x402 terms (`X-UR-X402: 1`), the server answers 402 and the body carries x402
// payment terms. An agent needs to see the status and the body to sign a payment and
// retry -- an opaque error string is unusable for that.
//
// Error() renders exactly as the untyped error it replaces, so existing callers that
// only log or string-match are unaffected.
type HttpStatusError struct {
	StatusCode int
	Status     string
	Body       []byte
	// The wait the response's Retry-After asked for, from when it arrived,
	// held to HttpRateLimitSettings.MaxRetryAfter; zero when it had none, or
	// none readable. A 429 holds the next request with the same credential to
	// the same route at least this long (net_http_rate_limit.go).
	RetryAfter time.Duration
}

func (self *HttpStatusError) Error() string {
	return fmt.Sprintf("%s: %s", self.Status, strings.TrimSpace(string(self.Body)))
}

// PaymentRequired reports whether the server answered 402 Payment Required. The Body
// holds the x402 payment terms.
func (self *HttpStatusError) PaymentRequired() bool {
	return self.StatusCode == http.StatusPaymentRequired
}

// HttpAnswerUnreadableError is a 200 answer whose json did not decode into the
// caller's type: a field of another type, or a value its type refuses, such as
// an id that is not one. The server answered, so the request may have taken
// effect. It is transparent: Error is Err's, the decoder's own error, and
// errors.Is and errors.As see through it.
type HttpAnswerUnreadableError struct {
	Err error
}

func (self *HttpAnswerUnreadableError) Error() string {
	if self.Err == nil {
		return "the answer could not be read"
	}
	return self.Err.Error()
}

func (self *HttpAnswerUnreadableError) Unwrap() error {
	return self.Err
}

// Decodes a 200 answer's body into result. A body that is json and does not
// decode is an HttpAnswerUnreadableError; one that is not json returns the
// decoder's error as it is.
func decodeHttpAnswer(bodyBytes []byte, result any) error {
	err := json.Unmarshal(bodyBytes, result)
	if err == nil || !json.Valid(bodyBytes) {
		return err
	}
	return &HttpAnswerUnreadableError{Err: err}
}

func HttpPostWithStrategy[R any](
	ctx context.Context,
	clientStrategy *ClientStrategy,
	requestUrl string,
	args any,
	byJwt string,
	result R,
	callback ApiCallback[R],
) (R, error) {
	return HttpPostWithRawFunction(
		ctx,
		func(ctx context.Context, requestUrl string, requestBodyBytes []byte, byJwt string) ([]byte, error) {
			return HttpPostWithStrategyRaw(ctx, clientStrategy, requestUrl, requestBodyBytes, byJwt)
		},
		requestUrl,
		args,
		byJwt,
		result,
		callback,
	)
}

// The request a strategy's raw function makes holds its slot and its counted
// memory in its owner's ledger until the answer is decoded, and gives them
// back before callback runs (apiRequestScope, net_http_api_memory.go).
func HttpPostWithRawFunction[R any](
	ctx context.Context,
	httpPostRaw HttpPostRawFunction,
	requestUrl string,
	args any,
	byJwt string,
	result R,
	callback ApiCallback[R],
) (R, error) {
	err := func() error {
		var requestBodyBytes []byte
		if args == nil {
			requestBodyBytes = make([]byte, 0)
		} else {
			var err error
			requestBodyBytes, err = json.Marshal(args)
			if err != nil {
				return err
			}
		}

		scopeCtx, scope := withApiRequestScope(ctx)
		defer scope.end()
		bodyBytes, err := httpPostRaw(scopeCtx, requestUrl, requestBodyBytes, byJwt)
		if err != nil {
			return err
		}
		return decodeHttpAnswer(bodyBytes, &result)
	}()
	if err != nil {
		var empty R
		callback.Result(empty, err)
		return empty, err
	}

	callback.Result(result, nil)
	return result, nil
}

func HelloRequestFromUrl(ctx context.Context, requestUrl string, byJwt string) (*http.Request, error) {
	u, err := url.Parse(requestUrl)
	if err != nil {
		return nil, err
	}
	helloUrl := fmt.Sprintf("%s://%s/hello", u.Scheme, u.Host)

	req, err := http.NewRequestWithContext(ctx, "GET", helloUrl, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Add("Content-Type", "text/json")

	if byJwt != "" {
		auth := fmt.Sprintf("Bearer %s", byJwt)
		req.Header.Add("Authorization", auth)
	}

	return req, nil
}

// One GET's request of its own, its retries and their rate limits. A GET
// that proves a route or a socket, a /hello or the extender hint, comes this
// way, as does every caller that needs its own request.
func HttpGetWithStrategyRaw(
	ctx context.Context,
	clientStrategy *ClientStrategy,
	requestUrl string,
	byJwt string,
) ([]byte, error) {
	settings := clientStrategy.settings

	newRequest := func() (*http.Request, error) {
		request, err := http.NewRequestWithContext(ctx, "GET", requestUrl, nil)
		if err != nil {
			return nil, err
		}

		request.Header.Add("Content-Type", "text/json")
		setClientInfoHeader(ctx, request.Header)

		if byJwt != "" {
			auth := fmt.Sprintf("Bearer %s", byJwt)
			request.Header.Add("Authorization", auth)
		}
		return request, nil
	}

	parsedUrl, err := url.Parse(requestUrl)
	if err != nil {
		return nil, err
	}
	rateLimitSettings := settings.HttpRateLimitSettings
	var statusError *HttpStatusError
	for attempt := 0; attempt <= max(0, settings.GetRetryCount); attempt += 1 {
		if 0 < attempt {
			// the call holds nothing while it waits (net_http_api_memory.go)
			pauseApiRequestScope(ctx)
			// jittered pause before the retry, and no sooner than the status's
			// Retry-After
			retryTimeout := settings.GetRetryMinTimeout
			if settings.GetRetryMinTimeout < settings.GetRetryMaxTimeout {
				retryTimeout += time.Duration(mathrand.Int64N(int64(settings.GetRetryMaxTimeout - settings.GetRetryMinTimeout)))
			}
			retryTimeout = max(retryTimeout, statusError.RetryAfter)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(retryTimeout):
			}
		}

		// after a refusal of the credential on this route, wait for its turn
		rateLimitTicket, err := processHttpRateLimits.admit(ctx, rateLimitSettings, byJwt, "GET", parsedUrl)
		if err != nil {
			return nil, err
		}

		// the request's slot and its memory counted in its owner's ledger,
		// held while it runs, or by its call until the answer is decoded or
		// it waits to retry (net_http_api_memory.go). Taken before the request
		// is built, so a
		// request waiting for its slot holds nothing of its own
		r, err := func() (*httpResult, error) {
			memoryCtx, endMemory, err := clientStrategy.beginApiRequest(ctx, parsedUrl, 0)
			if err != nil {
				return nil, err
			}
			defer endMemory()
			request, err := newRequest()
			if err != nil {
				return nil, err
			}
			return clientStrategy.HttpParallel(request.WithContext(memoryCtx))
		}()
		if err != nil {
			return nil, err
		}

		if http.StatusOK == r.response.StatusCode {
			processHttpRateLimits.record(rateLimitTicket, rateLimitSettings, nil)
			return r.bodyBytes, nil
		}

		// the response body is the error message. Typed so a caller can act on the
		// status -- notably 402, whose body carries x402 payment terms.
		statusError = &HttpStatusError{
			StatusCode: r.response.StatusCode,
			Status:     r.response.Status,
			Body:       r.bodyBytes,
			RetryAfter: httpResponseRetryAfter(rateLimitSettings, r.response.Header),
		}
		processHttpRateLimits.record(rateLimitTicket, rateLimitSettings, statusError)
		if !slices.Contains(settings.GetRetryStatusCodes, r.response.StatusCode) {
			return nil, statusError
		}
		if settings.GetRetryMaxTimeout < statusError.RetryAfter {
			// the server asked for a longer wait than this quick retry of a
			// gateway's blip is for: its answer stands
			return nil, statusError
		}
		// a transient gateway status; pause and retry
	}
	return nil, statusError
}

// A data GET of the api decoded into result: an identical data GET in flight
// on the strategy shares its request and its answer (net_http_get_coalesce.go),
// whose bytes every caller decodes into its own result.
func HttpGetWithStrategy[R any](
	ctx context.Context,
	clientStrategy *ClientStrategy,
	requestUrl string,
	byJwt string,
	result R,
	callback ApiCallback[R],
) (R, error) {
	return HttpGetWithRawFunction[R](
		ctx,
		func(ctx context.Context, requestUrl string, byJwt string) ([]byte, error) {
			return httpGetDataWithStrategyRaw(ctx, clientStrategy, requestUrl, byJwt)
		},
		requestUrl,
		byJwt,
		result,
		callback,
	)
}

// As HttpPostWithRawFunction, the request holds its memory until the answer
// is decoded.
func HttpGetWithRawFunction[R any](
	ctx context.Context,
	httpGetRaw HttpGetRawFunction,
	requestUrl string,
	byJwt string,
	result R,
	callback ApiCallback[R],
) (R, error) {
	err := func() error {
		scopeCtx, scope := withApiRequestScope(ctx)
		defer scope.end()
		bodyBytes, err := httpGetRaw(scopeCtx, requestUrl, byJwt)
		if err != nil {
			return err
		}
		return decodeHttpAnswer(bodyBytes, &result)
	}()
	if err != nil {
		var empty R
		callback.Result(empty, err)
		return empty, err
	}

	callback.Result(result, nil)
	return result, nil
}

/**
 * Streaming POST
 */
// newHttpPostStreamTransport constructs the native streaming transport with
// the same dial and HTTP/2 progress bounds as other API clients.
func newHttpPostStreamTransport(settings *ConnectSettings) *http.Transport {
	return &http.Transport{
		DialContext:         redialAbortedControlDial("api", settings, wrapControlDial("api", settings.Log, true, settings.DialContext)),
		TLSClientConfig:     settings.TlsConfig,
		TLSHandshakeTimeout: settings.TlsTimeout,
		ForceAttemptHTTP2:   true,
		HTTP2:               nativeHttp2Config(settings),
	}
}

func HttpPostStreamWithStrategyRaw(
	ctx context.Context,
	requestUrl string,
	body io.Reader,
	byJwt string,
) ([]byte, error) {
	// NOT http.DefaultClient: on the machine that provides a tunnel, the
	// default transport's unbound sockets and OS name resolution both follow
	// the tun default route into this process's own tunnel (R1). Dial through
	// the connect settings so the socket is egress-bound and the hostname
	// resolves in-process. See egress.go / egress_dial.go; identical behavior
	// everywhere else.
	return httpPostStreamRaw(ctx, DefaultConnectSettings(), requestUrl, body, byJwt)
}

// One streaming POST over its own native transport on the given settings.
func httpPostStreamRaw(
	ctx context.Context,
	settings *ConnectSettings,
	requestUrl string,
	body io.Reader,
	byJwt string,
) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", requestUrl, body)
	if err != nil {
		return nil, err
	}

	if byJwt != "" {
		req.Header.Set("Authorization", "Bearer "+byJwt)
		setClientInfoHeader(ctx, req.Header)
	}
	// the key of the operation the stream is sent for (IdempotentOperation,
	// api_idempotency.go), as the strategy's POST sends it. The transport
	// never resends a stream, so the key goes on the operation's own retries
	setIdempotencyKeyHeader(ctx, req.Header)

	var transport http.RoundTripper = newHttpPostStreamTransport(settings)
	if direct := platformDirectHttpTransport(); direct != nil {
		// js/wasm: the browser's fetch, which no custom dialer can reach
		transport = direct
	}
	client := &http.Client{Transport: transport}
	release := ownOneRequestHttpClient(client)
	defer release()
	res, err := httpClientForRequest(client, req).Do(req)
	if err != nil {
		return nil, err
	}

	defer releaseHttpResponseBody(ctx, res)
	bodyBytes, err := readHttpResponseBody(res, DefaultClientStrategySettings().MaxHttpResponseBodyBytes)
	if err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusOK {
		// typed so a caller can act on the status -- notably 402, whose body carries
		// x402 payment terms
		return nil, &HttpStatusError{
			StatusCode: res.StatusCode,
			Status:     res.Status,
			Body:       bodyBytes,
			RetryAfter: httpResponseRetryAfter(nil, res.Header),
		}
	}

	return bodyBytes, nil
}

type HttpPostStreamRawFunction func(
	ctx context.Context,
	requestUrl string,
	body io.Reader,
	byJwt string,
) ([]byte, error)

func HttpPostWithStreamFunction[R any](
	ctx context.Context,
	httpPostRaw HttpPostStreamRawFunction,
	requestUrl string,
	body io.Reader,
	byJwt string,
	result R,
	callback ApiCallback[R],
) (R, error) {
	bodyBytes, err := httpPostRaw(ctx, requestUrl, body, byJwt)
	if err != nil {
		var empty R
		callback.Result(empty, err)
		return empty, err
	}
	if err := decodeHttpAnswer(bodyBytes, &result); err != nil {
		var empty R
		callback.Result(empty, err)
		return empty, err
	}
	callback.Result(result, nil)
	return result, nil
}

// The most API requests in flight at once with an owner's ledger of
// ledgerByteCount (ApiRequestConcurrencyLedgerMultiple), at least one; 0 for
// no limit.
func (self *ClientStrategySettings) apiRequestMaxCount(ledgerByteCount ByteCount) int {
	if self.ApiRequestMemoryByteCount <= 0 || self.ApiRequestConcurrencyLedgerMultiple <= 0 || ledgerByteCount <= 0 {
		return 0
	}
	return max(1, int(float64(ledgerByteCount)*self.ApiRequestConcurrencyLedgerMultiple/float64(self.ApiRequestMemoryByteCount)))
}
