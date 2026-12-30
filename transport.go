package connect

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	// "runtime/debug"

	"maps"

	"github.com/gorilla/websocket"
	quic "github.com/urnetwork/quic-go"

	"github.com/urnetwork/connect/protocol"
)

// note that it is possible to have multiple transports for the same client destination
// e.g. platform, p2p, and a bunch of extenders

// extenders are identified and credited with the platform by ip address
// they forward to a special port, 8443, that whitelists their ip without rate limiting
// when an extender gets an http message from a client, it always connects tcp to connect.bringyour.com:8443
// appends the proxy protocol headers, and then forwards the bytes from the client
// https://docs.nginx.com/nginx/admin-guide/load-balancer/using-proxy-protocol/
// rate limit using $proxy_protocol_addr https://www.nginx.com/blog/rate-limiting-nginx/
// add the source ip as the X-Extender header

// the transport attempts to upgrade from http1 to http3
// versus the h1 transport, h3 is:
// - more cpu efficient.
//   The quic stream does not need to mask/unmask each byte before TLS.
// - better throughput on poor networks.
//   quic optimizes congestion control to better handle poor network conditions.
// However, h3 is not available in all locations due to dpi/filtering.
// When available, it takes precedence over the default transport.

// packet translation mode gives options for how udp packets are formed on the wire
// We include options here that are known to help with availability

// When packet translation is set, the upgrade mode must be h3 only

// 1: initial version
// 2: latency and speed test support
const TransportVersion = 2

// turn this on to be extra careful about returning all messages
// note we don't run this because it's most efficient to let the gc handle some infrequent orphaned messages
const DebugCloseSend = false

// The platform WebSocket writer combines only messages already waiting on its
// bounded route. ACK-sized traffic may drain thirty-two at once; ordinary data
// stops once the batch has reached 12 KiB, so one complete ordinary <=4-KiB H1
// data message fits the existing 16-KiB coalescer. A larger handshake carrier
// may make the bounded wrapper flush its prefix before the batch ends. A
// dedicated ACK lane may consume at most eight ready slots before one ready
// ordinary packet gets a turn. The writer then starts another ACK burst and
// repeats both bursts inside the same nonblocking physical flush. If either
// lane is empty, the other drains without an artificial flush boundary. This
// changes neither storage nor sparse latency and prevents Transfer feedback
// from starving inner TCP ACKs or request data during a sustained download.
const platformWebSocketWriteBatchMaxMessages = 32
const platformWebSocketWriteBatchDrainByteCount = 12 * 1024
const platformWebSocketAckPriorityBurstMaxMessages = 8

func platformWebSocketWriteBatchCanDrain(
	messageCount int,
	messageByteCount int,
) bool {
	return messageCount < platformWebSocketWriteBatchMaxMessages &&
		messageByteCount < platformWebSocketWriteBatchDrainByteCount
}

func platformWebSocketWriteBatchNextReady(
	ackPrioritySend <-chan []byte,
	send <-chan []byte,
	priorityMessageCount int,
) (
	message []byte,
	priority bool,
	sendOpen bool,
	ready bool,
) {
	// Once the ACK quantum is consumed, give already-ready ordinary work the
	// first look. If none exists, keep draining ready ACKs into this same
	// physical write rather than flushing a partial batch. The caller resets
	// priorityMessageCount after an ordinary selection, producing repeated
	// <=8 ACK / 1 ordinary-packet bursts while both sources remain continuously
	// ready. The enclosing writer keeps those bursts in one bulk flush.
	if platformWebSocketAckPriorityBurstMaxMessages <= priorityMessageCount {
		select {
		case message, sendOpen = <-send:
			return message, false, sendOpen, true
		default:
		}
	}
	if ackPrioritySend != nil {
		select {
		case message = <-ackPrioritySend:
			return message, true, true, true
		default:
		}
	}
	select {
	case message, sendOpen = <-send:
		return message, false, sendOpen, true
	default:
		return nil, false, true, false
	}
}

// The public UDP/53 destinations of H3DnsPump (PlatformTransportSettings.DnsPumpHost).
// A pump host is only where a client's own pump datagrams go: no listener, lb
// or certificate checks the name, since the queries carry the encoding tld and
// the QUIC sni is the platform host. Each must answer with the lb set's IPv4
// addresses (the pump is IPv4 only) and must not be proxied.
const (
	// The pump host of every build before WhodisDnsPumpHost: a Route 53 alias
	// of the lb set, under connect's expose aliases (warp services.yml). Its
	// records stay while such builds exist.
	LegacyDnsPumpHost = "whodis.bringyour.com"
	// The whodis domain's pump host (owner, 2026-12-16): DNS-only A records in
	// the ww.dev Cloudflare zone, kept by hand with the lb set's IPv4
	// addresses, since warp derives no record under ww.dev for connect.
	WhodisDnsPumpHost = "whodis.ww.dev"
	// The pump host clients dial with DefaultDnsTld. A dial that falls back to
	// the legacy tld goes to LegacyDnsPumpHost (dnsPumpHostForTld).
	DefaultDnsPumpHost = WhodisDnsPumpHost
)

// Whether the host is one of the operator's live public pump hosts, which no
// connect test may resolve or dial (dialPublicDnsPumpHost).
func publicDnsPumpHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return host == LegacyDnsPumpHost || host == WhodisDnsPumpHost
}

func transportTypeFromMode(mode TransportMode) TransportType {
	switch mode {
	case TransportModeH3:
		return TransportTypeH3
	case TransportModeH1:
		return TransportTypeH1
	case TransportModeH3Dns:
		return TransportTypeH3Dns
	case TransportModeH3DnsPump:
		return TransportTypeH3DnsPump
	default:
		return TransportTypeUnknown
	}
}

type TransportControl = byte

const (
	TransportControlSpeedStart TransportControl = 1
	TransportControlSpeedStop  TransportControl = 2
	// the platform is closing the connection: the 5-byte h1 control carries a
	// big-endian uint32 close reason (transport_client_limit.go)
	TransportControlClose TransportControl = 3
)

type TransportMode string

// in order of increasing preference
const (
	// start all modes in skewed parallel and choose the best one
	TransportModeAuto      TransportMode = "auto"
	TransportModeH3DnsPump TransportMode = "h3dnspump"
	TransportModeH3Dns     TransportMode = "h3dns"
	TransportModeH3        TransportMode = "h3"
	TransportModeH1        TransportMode = "h1"
	TransportModeNone      TransportMode = ""
)

// DefaultTransportModePreferences returns the production Auto policy. Lower
// numbers are preferred. H1 is deliberately the primary carrier while H3
// remains a direct fallback for paths where H1 is unavailable. Explicit H3
// selection bypasses this Auto ordering. DNS and DNS pump are progressively
// lower availability fallbacks.
func DefaultTransportModePreferences() map[TransportMode]int {
	return map[TransportMode]int{
		TransportModeH1: 1,
		TransportModeH3: 2,

		TransportModeH3Dns:     3,
		TransportModeH3DnsPump: 4,
	}
}

func normalizeTransportModePreferences(preferences map[TransportMode]int) map[TransportMode]int {
	if preferences == nil {
		return DefaultTransportModePreferences()
	}
	normalized := map[TransportMode]int{}
	for mode, priority := range preferences {
		switch mode {
		case TransportModeH3, TransportModeH1, TransportModeH3Dns, TransportModeH3DnsPump:
			if 0 < priority {
				normalized[mode] = priority
			}
		}
	}
	if len(normalized) == 0 {
		return DefaultTransportModePreferences()
	}
	return normalized
}

// PlatformTransportReceiveModeStatsSnapshot is one lock-free view of complete
// Transfer-frame messages encountering a full platform receive route. Bytes
// are the complete message bytes read from the carrier. QueueDrop is
// application-level loss returned to Transfer recovery: a refused message, and
// a DATAGRAM the full receive queue of the QUIC connection dropped, which
// counts as one message with the bytes of its whole payload, its H3 DATAGRAM
// header included. QueueBackpressure is ownership of an already-read message
// retained while waiting for bounded route space, by the reader of a reliable
// carrier or of the DATAGRAM lane of H3 (offerReceive).
type PlatformTransportReceiveModeStatsSnapshot struct {
	QueueDropMessageCount         uint64
	QueueDropByteCount            uint64
	QueueBackpressureMessageCount uint64
	QueueBackpressureByteCount    uint64
}

// PlatformTransportReceiveStatsSnapshot keeps the carrier mode visible: DNS
// translation and direct QUIC can behave very differently on a constrained
// cellular path even though both ultimately use the H3 reader.
type PlatformTransportReceiveStatsSnapshot struct {
	H1        PlatformTransportReceiveModeStatsSnapshot
	H3        PlatformTransportReceiveModeStatsSnapshot
	H3Dns     PlatformTransportReceiveModeStatsSnapshot
	H3DnsPump PlatformTransportReceiveModeStatsSnapshot
	// Deprecated: counted speed-test and latency echoes refused by a full H1
	// control queue, each of which closed its generation. A full queue now
	// applies backpressure (H1ControlBackpressureMessageCount), so this stays
	// zero.
	H1ControlRefusalCount uint64
	// Deprecated: the bytes of the refused echoes; stays zero.
	H1ControlRefusalBytes uint64
	// Speed-test and latency echoes the H1 reader held, and their complete
	// message bytes, while the writer made room in its full control queue.
	// This is reliable-carrier backpressure, not loss.
	H1ControlBackpressureMessageCount uint64
	H1ControlBackpressureByteCount    uint64
}

type platformTransportReceiveModeStats struct {
	queueDropMessageCount         atomic.Uint64
	queueDropByteCount            atomic.Uint64
	queueBackpressureMessageCount atomic.Uint64
	queueBackpressureByteCount    atomic.Uint64
}

func (self *platformTransportReceiveModeStats) snapshot() PlatformTransportReceiveModeStatsSnapshot {
	return PlatformTransportReceiveModeStatsSnapshot{
		QueueDropMessageCount:         self.queueDropMessageCount.Load(),
		QueueDropByteCount:            self.queueDropByteCount.Load(),
		QueueBackpressureMessageCount: self.queueBackpressureMessageCount.Load(),
		QueueBackpressureByteCount:    self.queueBackpressureByteCount.Load(),
	}
}

// PlatformTransportReceiveStats is shared by every reconnect generation of
// one PlatformTransport. All counters are monotonic and add no receive-path
// lock or observer callback.
type PlatformTransportReceiveStats struct {
	h1                                platformTransportReceiveModeStats
	h3                                platformTransportReceiveModeStats
	h3Dns                             platformTransportReceiveModeStats
	h3DnsPump                         platformTransportReceiveModeStats
	h1ControlBackpressureMessageCount atomic.Uint64
	h1ControlBackpressureByteCount    atomic.Uint64
}

func (self *PlatformTransportReceiveStats) mode(mode TransportMode) *platformTransportReceiveModeStats {
	if self == nil {
		return nil
	}
	switch mode {
	case TransportModeH1:
		return &self.h1
	case TransportModeH3:
		return &self.h3
	case TransportModeH3Dns:
		return &self.h3Dns
	case TransportModeH3DnsPump:
		return &self.h3DnsPump
	default:
		return nil
	}
}

func (self *PlatformTransportReceiveStats) recordQueueDrop(mode TransportMode, byteCount int) {
	if counters := self.mode(mode); counters != nil {
		counters.queueDropMessageCount.Add(1)
		counters.queueDropByteCount.Add(uint64(max(0, byteCount)))
	}
}

func (self *PlatformTransportReceiveStats) recordQueueBackpressure(
	mode TransportMode,
	byteCount int,
) {
	if counters := self.mode(mode); counters != nil {
		counters.queueBackpressureMessageCount.Add(1)
		counters.queueBackpressureByteCount.Add(uint64(max(0, byteCount)))
	}
}

func (self *PlatformTransportReceiveStats) recordH1ControlBackpressure(byteCount int) {
	if self == nil {
		return
	}
	self.h1ControlBackpressureMessageCount.Add(1)
	self.h1ControlBackpressureByteCount.Add(uint64(max(0, byteCount)))
}

func (self *PlatformTransportReceiveStats) Snapshot() PlatformTransportReceiveStatsSnapshot {
	if self == nil {
		return PlatformTransportReceiveStatsSnapshot{}
	}
	return PlatformTransportReceiveStatsSnapshot{
		H1:                                self.h1.snapshot(),
		H3:                                self.h3.snapshot(),
		H3Dns:                             self.h3Dns.snapshot(),
		H3DnsPump:                         self.h3DnsPump.snapshot(),
		H1ControlBackpressureMessageCount: self.h1ControlBackpressureMessageCount.Load(),
		H1ControlBackpressureByteCount:    self.h1ControlBackpressureByteCount.Load(),
	}
}

type pooledReceiveOfferResult uint8

const (
	pooledReceiveOfferDelivered pooledReceiveOfferResult = iota
	pooledReceiveOfferFull
	pooledReceiveOfferDone
)

// tryOfferPooledReceive is the common carrier-reader handoff. It never waits;
// the caller retains ownership unless delivery succeeds.
func tryOfferPooledReceive(
	done <-chan struct{},
	destination chan<- []byte,
	message []byte,
) pooledReceiveOfferResult {
	select {
	case <-done:
		return pooledReceiveOfferDone
	default:
	}
	select {
	case <-done:
		return pooledReceiveOfferDone
	case destination <- message:
		return pooledReceiveOfferDelivered
	default:
		return pooledReceiveOfferFull
	}
}

type ClientAuth struct {
	ClientInfo         ClientInfo
	StreamLeaseVersion uint32
	ByJwt              string
	// ClientId Id
	InstanceId Id
	AppVersion string
	// ProvideIntent declares that the client intends to provide publicly, so
	// the platform judges it as a provider instead of counting it toward the
	// network's client limit (transport_provide_intent.go). A connection
	// carries the value of the auth generation it dialed with.
	ProvideIntent bool
}

func (self *ClientAuth) ClientId() (Id, error) {
	byJwt, err := ParseByJwtUnverified(self.ByJwt)
	if err != nil {
		return Id{}, err
	}
	return byJwt.ClientId, nil
}

// Throttles for the log lines that flood during a control-API outage. Each is
// package-level because the flood is across every transport and sequence at
// once, not within one of them — a per-instance limiter would still emit once
// per client per interval, which on a provider with thousands of clients is not
// a limit at all. See logThrottle in log_throttle.go.
var (
	authErrThrottle  = newLogThrottle(time.Minute)
	writeErrThrottle = newLogThrottle(time.Minute)
)

// shouldLogAuthErr reports whether an authentication error should be logged and returns the throttle state.
func shouldLogAuthErr() (bool, int64) { return authErrThrottle.Allow(time.Now()) }

// shouldLogWriteErr reports whether a write error should be logged and returns the associated throttle value.
func shouldLogWriteErr() (bool, int64) { return writeErrThrottle.Allow(time.Now()) }

// lastBackendFailNano is the time of the most recent backend failure (auth or
// contract OOB), in unix nanos. Not throttled — every failure updates it, so
// isBackendDegraded can tell a live outage from a stale count left by an old
// blip on an otherwise idle provider.
var lastBackendFailNano atomic.Int64

// consecutiveBackendFails counts backend failures since the last success. Any
// successful auth or OOB round-trip resets it to 0. A real platform outage
// drives this up quickly because every attempt fails with nothing to reset it;
// isolated transient timeouts never accumulate, because an interleaved success
// clears the count.
//
// This is process-wide rather than per-Client on purpose: "is the control API
// reachable from this host" is a property of the host, not of any one client.
// The known limit of that framing: a process talking to MULTIPLE platform urls
// (separate network spaces) shares one signal across them, so a dead custom
// endpoint can gate a healthy one. Accepted for now -- the fleet and app cases
// run one platform per process -- and keying this state by platform url is the
// upgrade path if that changes.
// A host running many clients gets a stronger signal from sharing the counter,
// because a success on any client clears it — so a single misbehaving client
// cannot trip the threshold on its own, and only a fault broad enough to fail
// every client in a row reads as an outage. That is exactly the distinction
// isBackendDegraded is trying to draw.
var consecutiveBackendFails atomic.Int64

// backendDegradedFailThreshold is how many consecutive backend failures (with
// no intervening success) are required before the backend is treated as
// degraded. Set above the level of normal transient churn so a stray timeout on
// a busy provider is never mistaken for an outage.
const backendDegradedFailThreshold = 3

// backendDegradedWindow is how recent the last failure must be for the counter
// to be trusted. Comfortably larger than the 60s reconnect-backoff cap, so a
// real outage's retries always read as recent.
const backendDegradedWindow = 2 * time.Minute

// isBackendDegraded reports whether backend failures have accumulated past the
// threshold with no intervening success, and the last one is recent. It
// distinguishes a sustained outage (every attempt failing) from the isolated
// single-connection timeouts that are normal churn.
//
// Callers use it to avoid queueing work that cannot complete: with the control
// API unreachable, no client can authorize a contract, so contract creation,
// contract retry pacing, and window expansion are all spending bandwidth on
// data that has nowhere to go.
//
// During an outage where the transport stays connected (the control API down,
// the websocket alive), auth never re-runs and the gated CreateContract is the
// only other success source -- so nothing can SUCCEED to clear the state.
// Recovery then rides the recency window instead: after backendDegradedWindow
// without failures this reads false, the sequences that tick before three
// fresh failures land probe the backend, and either one succeeds (clearing the
// state) or the gate re-trips. The steady state of a long OOB-only outage is
// therefore a bounded probe burst every ~backendDegradedWindow, not a latched
// stop -- which is also what makes recovery need no timer of its own.
func isBackendDegraded() bool {
	if consecutiveBackendFails.Load() < backendDegradedFailThreshold {
		return false
	}
	// the stamp before the clock: a failure stamped between the two reads
	// would otherwise read as after now
	last := lastBackendFailNano.Load()
	return backendFailRecent(time.Now().UnixNano(), last)
}

// backendFailRecent reports whether a failure stamped lastNanos is within
// backendDegradedWindow before nowNanos. A stamp after now is not recent: the
// clock stepped back since it was taken (a synctest bubble's clock starts in
// 2000), so its age is unknown, and an unknown age must not latch "degraded",
// which only ever stops work.
func backendFailRecent(nowNanos int64, lastNanos int64) bool {
	age := nowNanos - lastNanos
	return 0 <= age && age < int64(backendDegradedWindow)
}

// backendFailMu serializes the failure-state transition. Recording a failure is
// a single logical step made of three stores (age out a dead streak, adjust the
// counter, refresh the timestamp); interleaving them could half-clear a stale
// streak and leave it readable as live. Backend failures are rare by definition,
// so serializing them costs nothing, and isBackendDegraded stays lock-free.
var backendFailMu sync.Mutex

// noteBackendFailure records a failed backend round-trip (auth or contract OOB).
//
// A streak older than backendDegradedWindow, or stamped after now (see
// backendFailRecent), is discarded rather than extended. Without that, an idle
// provider that saw a few failures long ago and simply stopped retrying would
// carry the old count forward: the next single failure would push the total
// past the threshold with a fresh timestamp, and the backend would read as
// degraded on the strength of one recent failure. The threshold means
// "consecutive failures within the window", so a gap that invalidates the
// streak for isBackendDegraded must also reset it here.
func noteBackendFailure() {
	backendFailMu.Lock()
	defer backendFailMu.Unlock()

	// the clock under the lock: concurrent failures then stamp in the order
	// they record, so none finds the stamp before it after its now and
	// restarts the streak
	now := time.Now().UnixNano()
	last := lastBackendFailNano.Load()
	if last != 0 && !backendFailRecent(now, last) {
		consecutiveBackendFails.Store(1)
	} else {
		consecutiveBackendFails.Add(1)
	}
	lastBackendFailNano.Store(now)
}

// noteBackendSuccess clears the recorded backend failure state after a
// successful auth or OOB round-trip.
// It takes backendFailMu for the same reason noteBackendFailure does: clearing
// the count and the timestamp is one logical transition. Unsynchronized, a
// concurrent failure could land its increment and timestamp between the two
// stores here, leaving a positive count with a zero timestamp — a state
// isBackendDegraded reads as "not degraded" while failures are in fact
// accumulating.
func noteBackendSuccess() {
	backendFailMu.Lock()
	defer backendFailMu.Unlock()

	consecutiveBackendFails.Store(0)
	lastBackendFailNano.Store(0)
}

// noteBackendNetworkChanged starts a fresh failure streak when the host's
// network path changes. Failures recorded on the old path -- typically every
// exit's re-dial finding no route as the path went away -- say nothing about
// the backend over the new one, and left in place they would hold it
// "degraded" (no contract requests, no window growth) until the first re-dial
// on the new path succeeds. A real outage re-trips the gate after
// backendDegradedFailThreshold fresh failures.
func noteBackendNetworkChanged() {
	noteBackendSuccess()
}

// (ctx, network, address)
// type DialContextFunc func(ctx context.Context, network string, address string) (net.Conn, error)

type PlatformTransportSettings struct {
	// Nonblocking notification. Only a subsequent confirmed API rejection logs out.
	AuthorizationClosed func(AuthorizationCloseCause)
	// Log, when set, is used by the platform transport and its framer
	// (used for the framer when `FramerSettings.Log` is nil, via a private
	// copy — the caller's `FramerSettings` is never mutated).
	// nil resolves to `DefaultLogger()`.
	Log Logger

	HttpConnectTimeout   time.Duration
	WsHandshakeTimeout   time.Duration
	QuicConnectTimeout   time.Duration
	QuicHandshakeTimeout time.Duration
	QuicTlsConfig        *tls.Config
	AuthTimeout          time.Duration
	ReconnectTimeout     time.Duration
	PingTimeout          time.Duration
	// WriteTimeout bounds each carrier write, a ready batch or a ping, from
	// the instant it begins: one still in progress this long after it began
	// fails as a timeout, which ends the connection. Native I/O deadlines
	// preserve a successful write when its goroutine is delayed afterwards.
	// The H3 DNS modes multiply it by their slow multiple.
	WriteTimeout time.Duration
	// ReadTimeout bounds each carrier read the same way, so a peer silent
	// this long after its last frame is cut off exactly then. A reader that
	// waits on local receive capacity is not reading. Hybrid H3 leaves its
	// reliable stream to the QUIC idle timeout.
	ReadTimeout time.Duration
	// PingJitter spreads the pings of the many transports one host runs. Each
	// transport draws one offset below it at construction and pings that far
	// past the wall-clock ping boundaries, so its ping cadence is unchanged.
	// Zero, the default, keeps every ping on the wall-clock boundary, which
	// lets a phone's pings share radio wakeups with its other aligned timers;
	// on a host that alignment only makes bursts. A host that runs many
	// transports, such as the proxy, sets it to PingTimeout to spread its
	// pings evenly. Non-positive aligns.
	PingJitter time.Duration
	// SchedulerPauseDetector, when set, tells the transport's writers when the
	// host slept. Their ping timers stand still while it sleeps, and the
	// platform's read limit runs on: a phone that naps for most of each half
	// minute is cut off and dials again, over and over. Told of a sleep, a
	// writer whose last write lies HostSleepPingTimeout back pings at once.
	// The owner shares one detector among all its transports and clients. Nil,
	// the default, is for a host that never sleeps, such as a server.
	SchedulerPauseDetector *SchedulerPauseDetector
	// HostSleepPingTimeout is how long after its last write, the host's sleep
	// counted, a writer pings once its host has slept. Half the platform's
	// 30 s read limit leaves the next nap as much again. It is also no shorter
	// than the platform's longest heartbeat interval (15 s): the platform
	// matches the shortest gap between a client's pings, so a shorter one here
	// would have it send, and wake a sleeping phone, more often. Non-positive
	// leaves the ping to PingTimeout awake.
	HostSleepPingTimeout time.Duration
	TransportGenerator   func() (sendTransport Transport, receiveTransport Transport)
	// SendRouteObserver borrows route identity for deterministic topology
	// observation. It must not block or send directly: writes use the route
	// selector so carrier admission cannot be bypassed. Nil is the default.
	SendRouteObserver func(transport Transport, route Route, connected bool)
	// ProgressObserver is opt-in bounded, nonblocking H1 physical-I/O metadata.
	// Nil performs no hashing, clock reads, or diagnostic allocation.
	ProgressObserver func(TransferProgressEvent)
	// ReceiveStats, when non-nil, aggregates carrier-to-route admission loss and
	// reliable-H1 backpressure across every reconnect generation. The
	// constructor uses a private counter set when it is nil.
	ReceiveStats *PlatformTransportReceiveStats
	// AuthFrameObserver borrows the exact pooled authentication frame before
	// transport I/O. Tests may retain it to prove lifecycle ownership. It must
	// not block; nil retains normal production behavior.
	AuthFrameObserver func(authFrameBytes []byte)
	// TransportBufferSize is how many messages each queue of a connection
	// holds for received messages on their way to the client and control answers.
	// Zero hands each message over directly.
	TransportBufferSize int
	// H1AckPriorityBufferSize enables a separate bounded writer lane used only
	// by Transfer acknowledgements. Zero (the server/default policy) leaves the
	// lane absent. Mobile embedders can spend a handful of channel slots so ACK
	// feedback cannot sit behind a full bulk route and trigger resend storms.
	H1AckPriorityBufferSize int
	InactiveDrainTimeout    time.Duration
	// InactiveDrainMaxTimeout is the absolute lifetime of a carrier after a
	// strictly better mode supersedes it. Payload activity may extend the quiet
	// drain, but never beyond this bound. A non-positive value uses twice
	// InactiveDrainTimeout.
	InactiveDrainMaxTimeout time.Duration
	// H1MaxMessageByteCount caps each complete WebSocket message before it can
	// grow a pooled buffer. A non-positive value resolves to the framer limit.
	H1MaxMessageByteCount int64
	// EnableH1Plus lets native, header-authenticated H1 connections try the
	// compact custom upgrade, with a fresh WebSocket fallback. On in the
	// default settings; false opts out to ordinary WebSocket.
	EnableH1Plus bool
	H1PlusStats  *H1PlusStats
	// Bounds each h1+ upgrade of this transport's dials, and so how long a
	// dial waits for the platform's answer before it falls back to WebSocket
	// (H1UpgradeSettings). Nil uses DefaultH1UpgradeSettings.
	H1Upgrade *H1UpgradeSettings
	// The buffers of every TCP socket this transport's dials open: an h1
	// connection's, and an extender's that carries one of either mode
	// (tcp_socket_buffer.go). The zero value leaves them to the system.
	TcpSocketBuffer TcpSocketBufferSettings
	// H1ConnectionStats reports the currently negotiated H1 carriers. Unlike
	// H1PlusStats, these are live gauges, scoped by the owner of this collector.
	H1ConnectionStats *H1ConnectionStats
	// PlatformTransportBudget is shared across window transports. Reservations
	// remain held through reconnects so socket churn cannot escape the cap.
	PlatformTransportBudget *PlatformTransportBudget
	// The owner's ledger of carrier dials in flight (transport_dial_memory.go),
	// shared by every transport the owner builds. A dial reserves
	// H1DialMemoryByteCount or H3DialMemoryByteCount from it before it starts
	// and gives it back when the dial ends, connected or not; while the ledger
	// is full the dial waits its turn. Nil: dials reserve nothing, as before.
	// Default nil.
	DialMemoryBudget *TransferMemoryBudget
	// The owner's measured memory backstop (memory_backstop.go), shared by
	// every transport the owner builds: while the process is over its line,
	// a dial waits its turn in DialMemoryBudget one at a time, going on at
	// once when the ledger holds no other dial, and so do its further attempts
	// and a replacement's prepared dial. Nil: no backstop. Default nil.
	MemoryBackstop *MemoryBackstop
	// What one attempt of an h1 dial reserves from DialMemoryBudget: what one
	// handshake attempt allocates (garbage counts until the collector runs)
	// and the stacks of its goroutines, in the worst case measured
	// (memory_bound_scratch_transport_test.go, the iOS 32/32 profile): tcp,
	// TLS 1.3 with the X25519MLKEM768 key share and a chain of two
	// certificates, the h1+ upgrade and the ML-DSA-87 platform proof. At a
	// tunnel start 267-272 KiB allocated and 32-56 KiB of stacks (8
	// goroutines), 299-364 KiB; with ECH accepted (Go's hello, its inner
	// hello sealed to the edge's hybrid key) 303-308 KiB and 32-72 KiB,
	// 332-374 KiB, the worst; a reconnect resumed on a ticket 231-234 KiB and
	// 0-40 KiB, 233-299 KiB. 400 KiB: the worst case and 26 KiB, a 7% margin
	// for the stacks, which the runtime counts by the 32-KiB span, so one more
	// span over the two dials the iOS ledger (1 MiB) holds moves the measure
	// by 16 KiB a dial (2026-12-18, two dials held: 307-339 KiB, with ECH
	// 333-372). A second handshake reserves H1DialRetryMemoryByteCount more.
	// Non-positive reserves nothing.
	H1DialMemoryByteCount ByteCount
	// What an attempt of an h1 dial reserves beyond H1DialMemoryByteCount
	// before a second TLS handshake (net_ech.go dialTls): the edge rejected
	// the ECH config and the attempt dials again with the retry configs, or
	// without ECH when the edge sent none. What the rejected handshake
	// allocated stays garbage until the collector runs. Measured as an ECH
	// dial rejected and retried less one accepted: 458-509 KiB against
	// 303-308 KiB allocated, 150-206 KiB more. 224 KiB: the worst case and
	// 18 KiB, so the h1 charge and this cover the worst retried dial measured
	// (541 KiB) by 83 KiB. Held until the attempt ends. Non-positive reserves
	// nothing.
	H1DialRetryMemoryByteCount ByteCount
	// What one h3 dial reserves from DialMemoryBudget: a QUIC handshake with
	// the hybrid key share and the same chain, the platform proof on its own
	// stream and the auth stream, measured as H1DialMemoryByteCount: at a
	// tunnel start 287-292 KiB allocated and 11-64 KiB of stacks (9
	// goroutines), 301-355 KiB; a reconnect 258-264 KiB and 0-32 KiB. A QUIC
	// handshake that offers ECH, its inner hello sealed to the edge's hybrid
	// key, allocates 64-65 KiB more than one that does not (211 KiB against
	// 146-147 KiB, the same handshake to the same peer), so 365-421 KiB with
	// ECH accepted, the worst. 448 KiB: the worst case and 27 KiB, a 6% margin
	// for the stacks' 32-KiB spans. A QUIC dial makes one handshake: a
	// rejected ECH config fails it, and the next dial, which reserves its
	// own, offers the retry configs. Non-positive reserves nothing.
	H3DialMemoryByteCount ByteCount
	// Non-positive carrier/socket values resolve to the memory-scaled defaults.
	// H3BudgetByteCount covers the inner carrier; admission also reserves any
	// required DNS translation and selected outer extender as one complete graph.
	// H1BudgetByteCount is the connection/reader/scratch base. Mobile
	// application graphs add their retained queue rows; use
	// H1MemoryReservationByteCount when composing their actual admission.
	H1BudgetByteCount                         ByteCount
	H3BudgetByteCount                         ByteCount
	H3SocketReadBufferByteCount               ByteCount
	H3SocketWriteBufferByteCount              ByteCount
	H3InitialStreamReceiveWindowByteCount     ByteCount
	H3MaxStreamReceiveWindowByteCount         ByteCount
	H3InitialConnectionReceiveWindowByteCount ByteCount
	H3MaxConnectionReceiveWindowByteCount     ByteCount
	// H3MaxUnprocessedPacketCount, H3DatagramSendQueueCount and
	// H3DatagramReceiveQueueCount bound the queues of URnetwork's quic-go on
	// each H3 connection (../quic-go/URNETWORK.md): the received packets its
	// run loop has not processed yet, each in a 1452-byte packet buffer, and
	// the DATAGRAM frames queued to send or received and unread, each a copy
	// of its payload. The send count also bounds the retained-send
	// controller's DATAGRAM roots, queued or sent until acknowledged or lost.
	// Non-positive keeps quic-go's 256, 32 and 128. The mobile policy sets
	// phone sizes and charges what they bound
	// (ApplyMobilePlatformTransportMemoryPolicy).
	H3MaxUnprocessedPacketCount int
	H3DatagramSendQueueCount    int
	H3DatagramReceiveQueueCount int
	// H3SendFlightFrameCount bounds the STREAM frames the retained-send
	// controller lets one H3 connection hold until they are acknowledged,
	// each in a 1452-byte buffer. Writers hold at most half of them, about a
	// packet of stream data each, and the rest absorb retransmission splits,
	// so it bounds the connection's unacknowledged stream upload. It applies
	// with retained accounting. Non-positive keeps 96, and less than 3 is
	// raised to 3, the least that admits a writer.
	H3SendFlightFrameCount int
	// H3StreamWriteBatchMaxMessageCount and H3StreamWriteBatchMaxByteCount
	// bound one write on the H3 reliable stream: the writer drains up to this
	// many ready messages, framed, into one buffer of the byte bound, which it
	// allocates once the stream carries data. The mobile memory ledger charges
	// that buffer in its application row (platformH3Ledger). Non-positive
	// writes one message at a time.
	H3StreamWriteBatchMaxMessageCount int
	H3StreamWriteBatchMaxByteCount    int
	// PlatformTransportBudgetPriority orders optional Auto-H3 leases when the
	// aggregate budget cannot hold every caller. Foreground client windows use
	// the zero value; background/provider transports use the background value.
	// Explicit H3 ignores this value and always outranks optional Auto H3.
	// H1 claims that wait for their extender carriers' memory are ordered by it
	// too (platform_transport_budget_carrier_room.go).
	PlatformTransportBudgetPriority int
	// H3BudgetFallbackTimeout is how long a transport whose target is an h3
	// mode (h3, h3dns, h3dnspump) waits for PlatformTransportBudget to admit
	// its h3 claim before it carries its client on h1 instead, and returns to
	// h3 once the budget admits the claim (transport_h3_budget_fallback.go).
	// Two seconds, like ModeInitialDelay's head start for a preferred mode: a
	// claim another carrier is releasing, such as a migration's old transport,
	// is admitted well within it, so a replacement does not detour through h1.
	// Zero falls back at the first refusal. Negative never falls back: the
	// transport waits for its h3 claim for as long as it takes.
	H3BudgetFallbackTimeout time.Duration
	// The step between Auto's preference tiers: a lower tier starts this long
	// after the one above it, at the transport's start and after a network
	// change. An h3 carrier ranked below h1 instead waits on h1's progress
	// (transport_h1_dial_progress.go), where this is the least of each of
	// h1's budgets and a dns carrier's lead behind direct H3. Two seconds.
	ModeInitialDelay time.Duration
	// How many round trips h1's tcp may take to connect before an Auto
	// transport's h3 carriers start (transport_h1_dial_progress.go): of the
	// round trip of h1's last tcp connection on this network, from the dial's
	// first tcp attempt. Two: one for the connect and one for a lost SYN's
	// retransmission. Never less than ModeInitialDelay, which is also the
	// budget before h1 has measured a round trip. Non-positive takes
	// ModeInitialDelay alone.
	H1TcpStallRoundTrips int
	// How many round trips h1's tls and upgrade may take once its tcp
	// connected before an Auto transport's h3 carriers start: of that
	// connection's own round trip. Four: tls and the upgrade take two, and a
	// hello retry or a lost segment one more each. Never less than
	// ModeInitialDelay. Non-positive takes ModeInitialDelay alone.
	H1HandshakeStallRoundTrips int
	// Caps what the round trips add to either of h1's budgets, so a round trip
	// measured in a bad moment holds the h3 carriers no longer than this, and
	// is the most h1's name resolution holds them. Ten seconds, twice the
	// strategy's handshake timeout, which ends any one h1 attempt first.
	// Non-positive leaves the round trips uncapped, and the resolution holds
	// the carriers ModeInitialDelay at most.
	H1DialStallMaxTimeout time.Duration
	// How many round trips of its own tcp connection each handshake of an h1
	// dial may take for its tls and upgrade once that connection is up
	// (http_upgrade_deadline.go). A handshake's deadline is the strategy's
	// HandshakeTimeout from its start, which every dial on a fast link keeps,
	// or HandshakeTimeout from its name's answer, or this many round trips
	// from its tcp connect, whichever is latest, and before the connect this
	// many and H1TcpStallRoundTrips of the round trip h1 measured last on the
	// network. A fixed 5 s left a round trip over 1.67 s no time for tcp, tls
	// and the upgrade, and a very poor link none for them behind a cold DoH
	// lookup. Eight: tls and the upgrade take two, the retransmissions of two
	// lost segments about four (a cellular link's retransmission timeout is
	// about two of its round trips), a hello retry one, and the jitter of the
	// one round trip measured one. The h3 carriers read the same deadline
	// (h1StallTime). Non-positive keeps HandshakeTimeout alone.
	H1DialRoundTrips int
	// The latest the round trips extend a handshake's deadline to, from its
	// start. Fifteen seconds, the strategy's RequestTimeout, which bounds the
	// whole dial: an attempt may take what its link needs, and no more.
	// Non-positive bounds it by the dial's own deadline alone.
	H1DialMaxTimeout time.Duration
	// An h1 dial makes one attempt at a time, and starts a spare beside it
	// only when it stalls (net_http_dial_spare.go): its tcp has not connected
	// within H1TcpStallRoundTrips of the round trip, or its tls and upgrade
	// have not ended within H1HandshakeStallRoundTrips of its tcp's, each at
	// least this long. The strategy raced four attempts at once, four
	// upgrades against the platform's limit of a carrier NAT's shared address
	// and four times the bytes on a slow uplink. One second: three round
	// trips of a poor LTE link, so a healthy attempt is on its way to its
	// upgrade first, and short enough that a path that drops an attempt's
	// packets reaches the next dialer about as soon as the race did.
	// Non-positive races the strategy's ParallelBlockSize at once.
	H1DialSpareMinTimeout time.Duration
	// H3RaceStagger is the Happy Eyeballs delay between the candidate
	// addresses of a direct H3 dial (raceH3Dial): the next candidate launches
	// when the attempts out have neither connected nor failed within it, and
	// at once when they have all failed. 250 ms, a few round trips of a QUIC
	// handshake. Non-positive launches every candidate at once.
	H3RaceStagger time.Duration
	// H3DnsRaceStagger is that delay for the dns carriers (h3dns, h3dnspump),
	// whose whodis handshake takes about 0.4 to 1 s (quic_dial_race.go). One
	// second, so a healthy handshake on 53 is done before 4053 is tried. A
	// candidate the budget cannot admit at the stagger never ends an attempt
	// that is hearing from alt. Non-positive launches every candidate at once
	// that the budget admits.
	H3DnsRaceStagger time.Duration
	// H3DnsRaceStallTimeout is how long a dns carrier attempt may hear nothing
	// from alt before it gives up its claim to a candidate the budget
	// refused. Two seconds: a healthy whodis handshake hears alt within a
	// round trip of its ClientHello and then every few paced responses, so
	// only a blackholed port or family stays silent that long. The h3 gate
	// holds a dial of any H3 mode to it against the other modes waiting, and
	// gives a dial beside a live connection no longer (platform_h3_gate.go).
	// Non-positive never ends an attempt for its silence: a refused candidate
	// waits for an attempt to fail.
	H3DnsRaceStallTimeout time.Duration
	// ModePreferences configures the enabled Auto modes and their priorities.
	// Lower values are preferred and every healthy mode tied at the best live
	// priority remains active. Nil selects DefaultTransportModePreferences.
	ModePreferences map[TransportMode]int
	// IpFamily pins the transport to one address family: 4, 6, or 0 for the
	// family-agnostic transport this has always been. A pinned transport
	// dials only its family, declares it to the platform, and never counts
	// its dial failures against the backend. See transport_family.go.
	IpFamily int
	// StartDisabled constructs the transport held (see SetEnabled): it dials
	// nothing until its owner enables it. The provider group's standby uses it.
	StartDisabled bool
	// Whether a transport constructed disabled (StartDisabled) acquires its
	// required h1 claim as it starts, before it is ever released to dial.
	// Default false (owner 2026-12-17): the claim waits until the transport is
	// first released, enabled and not held by its family. The provider group's
	// standby is disabled while a pinned transport carries the provider, which
	// is nearly always, and held a claim and a carrier slot it never used. The
	// claim is registered at construction all the same, so as a pending h1
	// claim it keeps its precedence over optional h3 leases, and the standby
	// is admitted when it is released. From its first release on the
	// transport keeps the claim for its lifetime, as every parked transport
	// does (IPV6.md). True acquires it at the start, as before. A transport that
	// takes its claim only with a connection (claimsH1OnceConnected) has none before
	// that either way.
	AcquireH1ClaimWhileDisabled bool
	// Whether an Auto transport holds its optional h3 lease while every one of
	// its h3 modes stands down for a strictly better active mode (an h1 ranked
	// above them that connected). Default false (owner 2026-12-17): once no
	// superseded h3 connection is left to drain, the group stops its h3
	// runners and yields the lease, as for a hold, and acquires it again once
	// a mode no longer stands down, so the lease is held only while a mode
	// would dial or still carries. A provider whose h1 is preferred held a
	// 1-MiB lease nothing dialed on. True holds it from the group's start, its
	// runners parked while they stand down, as before.
	HoldAutoH3LeaseWhileStoodDown bool
	// How long the optional h3 lease of an Auto transport is kept from the h1
	// claims that were given back for their extender carrier's memory, while the
	// transport has no h3 connection: from the lease's admission, and again from
	// the end of each connection (platform_transport_budget_h3_lease.go). While
	// h3 is connected the lease is kept from them at any rate. Default 15 s, the
	// time a dial of h1 has (ConnectSettings.RequestTimeout), so h1 and h3 have
	// the memory for turns of one length. It covers the wait for h1 to stall,
	// which an h3 ranked below h1 starts with, and a handshake on a slow link; a
	// connection ends only once its path has been silent for its timeouts, so a
	// lost one has had that long already. Non-positive ends the turn at once:
	// only a connected h3 keeps its lease.
	AutoH3LeaseTurnTimeout time.Duration
	// How long an h1 connection without an extender has to be up before it
	// proves that tcp works on the network, for as long as it lives
	// (platform_transport_budget_extender_move.go). A transport that waits for
	// its extender carrier's memory then dials without one, and a transport that
	// an extender carries leaves it when another waits for the memory, one after
	// another. Default 3 s, a compromise: a connection that outlives its
	// handshakes and first messages by seconds is one that the network lets
	// through, and each transport that waits is without a connection until then.
	// Non-positive proves nothing: no transport leaves its extender.
	H1DirectProofTimeout time.Duration
	// How long an h1 connection that proved tcp has to last, and one that a
	// transport left its extender for. If it is lost sooner, no transport of the
	// device leaves its extender for a time (H1MoveStopTimeout). Default 30 s: where
	// direct connections live longer than that, and are cut then, they still connect
	// more transports than the extenders have room for, each for most of the time. With
	// a longer time the transports keep to their extenders there, and with a shorter
	// one they leave them for connections that are gone sooner. A transport loses its
	// connection at most twice a minute then. Non-positive: no loss ends the moves.
	H1MoveTrialTimeout time.Duration
	// How long no transport leaves its extender after a direct connection was lost
	// sooner than H1MoveTrialTimeout. Each further stop is twice as long as the last,
	// up to H1MoveStopMaxTimeout, until a direct connection lasts. Default 1 minute: a
	// platform that restarts ends the connections once, and the transports without
	// memory have none until the stop ends. Non-positive: a stop lasts until the
	// network changes.
	H1MoveStopTimeout time.Duration
	// The longest stop. Default 10 minutes: on a network that ends every direct
	// connection soon, one transport loses its extender's connection for each stop.
	// Below H1MoveStopTimeout the stops do not grow.
	H1MoveStopMaxTimeout time.Duration
	// What a direct connection that only shows whether tcp works counts in the
	// dial ledger once its dial is over (transport_h1_direct_probe.go): a tls
	// connection's buffers, its goroutine and its socket. Default 48 KiB, what an
	// idle DoH connection reserves. Non-positive counts nothing.
	H1DirectProbeMemoryByteCount ByteCount
	// How long a transport that was connected keeps the room of its extender
	// carrier while its redials fail and another transport waits for memory
	// (transport_h1_carrier_claim.go). Default 60 s, which rides out a break of
	// the network that ends every connection at once. Non-positive: it gives the
	// room up at the first failed dial.
	H1CarrierPlaceTimeout time.Duration
	// The longest retry delay of a transport that waits for its extender
	// carrier's room while its strategy can also dial without one, and of the
	// probes of a device that has no memory for such a dial. Default 60 s: how
	// long tcp can work again on a network before the device tries it. While
	// nothing connects the device the delay does not grow, except for the
	// transport that is to dial its extender next.
	// Non-positive: the delay does not grow.
	H1CarrierRetryMaxDelay time.Duration

	h1Preparation *replacementH1Preparation
	// PinnedReconnectMaxTimeout caps a pinned transport's own exponential
	// dial backoff. Non-positive resolves to five minutes.
	PinnedReconnectMaxTimeout time.Duration
	// How long a pinned transport sleeps after a dial in which the routing
	// refused every attempt with no route (EHOSTUNREACH, ENETUNREACH): a host
	// with only ULA or link-local addresses of the family, or whose default
	// route of the family is scoped to a vpn's tunnel, which the address probe
	// counts as a path. Each such dial after a hold ran out doubles the next
	// hold, up to PinnedNoRouteHoldMaxTimeout; a connection or a network
	// change ends the hold and forgets the doubling (pinnedRouteHold). Five
	// minutes, the first sentence of a demoted family (control_family.go).
	// Non-positive holds nothing, and the pinned backoff alone paces such a
	// transport.
	PinnedNoRouteHoldTimeout time.Duration
	// Caps the doubling of PinnedNoRouteHoldTimeout. One hour: a host that
	// never reports a network change, such as a headless provider, still tries
	// the family once an hour and finds a route that came back within the
	// hour. At or below PinnedNoRouteHoldTimeout the hold does not grow.
	PinnedNoRouteHoldMaxTimeout time.Duration
	// How long after a network change kick a dial that met no route starts no
	// no-route hold: the route of a path that has just come up is often not in
	// place for a moment, and the hold it started then outlasted it, five
	// minutes of a family whose route was back within seconds (a phone's
	// network change after a 20 s outage, 2026-11-28). A dial refused in the
	// window keeps the pinned backoff, so the family is tried again within
	// seconds; after it a refusal holds as before. Thirty seconds: a route a
	// phone's radio brings back is in place well within it, while a host with
	// no route of the family pays a few more refused dials per network change.
	// Non-positive holds from the first refusal.
	PinnedNoRouteHoldGraceTimeout time.Duration
	// ReconnectMaxTimeout caps a family-agnostic transport's exponential
	// backoff after consecutive failed dials (see dialRetryAfter).
	// Non-positive resolves to one minute.
	ReconnectMaxTimeout time.Duration
	// ReconnectJitter spreads the re-dial after a connection that ran and
	// died without a network change kick: the dial waits a further draw
	// uniform in [0, ReconnectJitter) past its other pacing, pinned or not
	// (see nextDialTime). A platform restart or deploy ends every client's
	// connection in the same instant. Without the spread the fleet re-dialed
	// within the strategy's fast-path jitter (250 ms), and a pinned transport
	// at once (2026-11-01). A kick re-dial keeps the fast path, since a
	// network change is this device's own event. Non-positive re-dials on the
	// other pacing alone.
	ReconnectJitter time.Duration

	// MinConnectDelay time.Duration
	// MaxConnectDelay time.Duration

	ProtocolVersion int

	H3Port  int
	DnsPort int
	// DnsPumpHost is only the public UDP/53 destination for H3DnsPump. QUIC
	// authentication and TLS SNI continue to use the platform URL's hostname.
	// Keeping this explicit avoids deriving an infrastructure hostname from the
	// packet codec's canonical TLD representation. Empty derives the pump host
	// from AltUrl instead (L3), since the pump destination is only where the
	// client's own packets go.
	DnsPumpHost string
	// AltUrl, when set, is where the H3, h3dns and h3dnspump carriers send
	// their packets (L4): the alt url's host replaces the platform url's host
	// for the dial only, and a port on it pins the carrier. The sni and the
	// quic authentication stay the platform url's host, which is the connect
	// name alt serves, and H1 keeps the platform url entirely. Empty keeps
	// every carrier on the platform host, which is the behavior of every
	// space with no alt deployment.
	AltUrl string

	// The encoding tlds of the dns carriers (h3dns, h3dnspump), in order: a
	// dial takes the first that did not go unanswered on this network
	// (transport_dns_tld.go). The default is DefaultDnsTlds; the operator's
	// listeners decode both (DefaultDnsListenerTlds), and each carrier also
	// decodes replies under either
	// (PacketTranslationSettings.DnsResponseTlds). A tld is only an encoding:
	// the carriers send to the listener's address, so a tld needs no
	// delegation. Empty takes DefaultDnsTlds.
	DnsTlds        [][]byte
	V2H1Auth       bool
	FramerSettings *FramerSettings
	// TransportDelay, when set, offers the per-message delay header on this
	// transport's connections and publishes their delay stats to the route
	// manager (DELAY.md). Each edge's answer is recorded there too, for the
	// client's new P2P generations to follow (§6.1). Nil offers nothing. Only
	// non-provider client transports set it (D3); a connection declaring
	// provide intent never offers.
	TransportDelay *TransportDelaySettings

	PtDnsSlowMultiple int

	// H3PacketConnFactory, when set, creates the raw UDP endpoint for any H3
	// mode; DNS modes then apply their admitted packet translation. Tests use
	// it to place QUIC below a userspace network model, while
	// headless multi-provider hosts use it to preserve distinct source
	// identities. Nil retains the host UDP socket and physical-egress binding
	// path. The platform transport owns and closes every returned endpoint.
	H3PacketConnFactory func(context.Context) (net.PacketConn, error)
	// Enables the RFC 9221 Transfer carrier only when the server accepts the
	// same version on the authenticated control stream. A legacy peer retains
	// the existing reliable-stream path on this same connection.
	EnableH3Datagrams bool
	// The QUIC versions the h3 carriers offer (EXTENDER.md A13,
	// net_quic_version.go). The zero value and an unknown value offer version
	// 2 first with version 1 behind it.
	QuicVersionPolicy QuicVersionPolicy
	// Nil selects conservative bounded defaults. Callers may inject a stats
	// collector to aggregate reconnect generations in a larger measurement.
	H3DatagramSettings *H3DatagramSettings
	H3DatagramStats    *H3DatagramStats
	// H3QuicPacketStats, when non-nil, enables packet-level qlog reduction. The
	// default collector records each connection's handshake only
	// (H3QuicPacketStats.HandshakeOnly): it makes PTO and sent-with-zero-response
	// handshakes visible in production, and it is what a direct h3 dial's
	// receive clock and the unanswered-path hold hear (h3DialStallTimeout,
	// quicHandshakeOutcome), while an established connection builds no qlog
	// events, the send flight of retained byte accounting's included, which
	// hears quic-go's send flight hook (installQuicSendFlightWithLimits). A
	// diagnostic or benchmark that
	// distinguishes SendDatagram queue admission from actual QUIC DATAGRAM
	// frame emission and application dequeue supplies a collector that
	// records the whole connection (HandshakeOnly false). Set nil on a custom
	// settings value only when tracing overhead is intentionally disabled,
	// which also leaves direct h3 dials unheard.
	H3QuicPacketStats *H3QuicPacketStats
	// Borrows one complete routed Transfer message after its successful H3
	// carrier write. datagram distinguishes the packet lane from the reliable
	// stream lane. The callback must not retain the bytes or block.
	H3SendLaneObserver func(message []byte, datagram bool)

	// ExtenderIpsMonitor, when set, replaces the transport's own change
	// counter for its live extender addresses (K1). An owner that replaces
	// transports across generations -- the window's migration -- supplies one
	// counter so a watcher never has to re-subscribe to a new transport's
	// monitor, and so the departure of the old transport's addresses wakes it.
	// Nil gives the transport a counter of its own.
	ExtenderIpsMonitor *MonitorValue[uint64]

	// ClientLimitBackoff, when set, is the client limit hold this transport
	// shares with the other transports of its client: a provider's transport
	// group and every generation an owner migrates to pass the same one, so a
	// client limit close on any of them holds the dials of all of them
	// (transport_client_limit.go). Nil gives the transport a hold of its own.
	ClientLimitBackoff *ClientLimitBackoff

	// Declares the move capability on every connection -- the H1 header
	// `X-UR-ResidentMoveVersion` and `Auth.resident_move_version` -- and lets
	// the transport dial a move's target and prefer it afterwards
	// (server/connect/MOVE.md §5.2, D2, D10). The platform sends advisory
	// moves only to a client that declares it. Default true; false is a client
	// that only migrates by name, and an owner then migrates every move by
	// name.
	EnableMove bool
	// How long a move target whose dial failed stays held: an advisory move
	// to a held target is declined. One hour by default, long enough that a
	// broken edge interface does not cost the client a failed dial per move.
	// Non-positive holds no target.
	MoveTargetFailHold time.Duration
	// The client's own floor between moves: an advisory move less than this
	// long after a completed move is declined. 30 minutes by default.
	// Non-positive declines none for this reason.
	MoveClientMinInterval time.Duration
	// How many recent move ids the client remembers so that a repeated move
	// frame is dropped. Moves come minutes to hours apart, so the default 32
	// spans days. Non-positive remembers none, which leaves only the guard
	// against a move already in progress.
	MoveIdDedupeCount int
	// When set, asked before the client accepts an advisory move; true
	// declines it with `ResidentMoveReasonMobileBackgroundOrMetered`. The sdk
	// sets it on mobile to decline while the app is in the background or the
	// active network is metered (D11). Called on the receive path, so it must
	// not block. Nil declines none.
	MoveDecline func() bool
	// The move memory this transport shares with the other transports of its
	// client and every generation an owner migrates to: the move ids seen,
	// the last move, the failed targets and the targets preferred for
	// reconnects (resident_move.go). Nil gives the transport one of its own.
	ResidentMoveTracker *ResidentMoveTracker
	// When set, this transport is a move's replacement: its direct dials go to
	// the move's targets of the dial's family until the owner concludes the
	// move (resident_move.go). An owner sets it on the replacement's own copy
	// of the settings only.
	ResidentMoveDial *ResidentMoveDial
	// Chooses the edge this transport dials when no move target or preference
	// applies, for a client that runs on the platform and reads its edge load
	// (platform_placement.go). Applies with or without `EnableMove`. Nil
	// resolves the platform host.
	Placement PlatformPlacement
	// How long the client keeps the edge a placement chose, so its transports
	// and reconnects return to the edge that holds its resident. Six hours by
	// default, the move preference's duration. Non-positive keeps none: every
	// dial asks the placement.
	PlacementPreferDuration time.Duration
	// How long a placed address whose dial failed is not dialed for a
	// placement again. Ten minutes by default: long enough that a broken edge
	// interface does not cost every reconnect a failed dial, short enough that
	// a repaired one is used again. Non-positive holds none.
	PlacementFailHold time.Duration
	// How long a placed edge has to connect before the placement's fallbacks
	// (PlatformPlacementFallback) are dialed beside it. One second by default: a
	// placement names fallbacks for an edge beside the client, where a connect
	// takes well under a millisecond, so a whole second of nothing means the
	// edge drops the dial, and not that this process was too busy to see it
	// complete. Non-positive uses the dial race's own delay. A placement
	// without fallbacks never uses it.
	PlacementFallbackDelay time.Duration
	// How long a placed edge that connected has to finish its handshake and
	// upgrade before the dialer goes on to the placement's fallbacks
	// (PlatformPlacementFallback). Two seconds by default: a placement names
	// fallbacks for an edge beside the client, whose handshake takes
	// milliseconds, and two seconds of one that accepts and never answers is
	// well under the strategy's five second handshake bound. A fallback has
	// the dialer's own bounds. Non-positive leaves those to the placed edge
	// too. A placement without fallbacks never uses it.
	PlacementFallbackTimeout time.Duration

	// Nil outside package tests. A barrier here can hold the exact seam after
	// logical route removal and before connection and writer cleanup.
	afterRoutesRemovedForTest func()
	// Nil outside package tests. A barrier here can hold a receive worker before
	// it releases channel and pooled-message ownership.
	beforeReceiveWorkerCleanupForTest func()
	// Nil outside package tests. Stands in for the h1 writer's wait for room in
	// its socket, and is given the room the writer found below its connection.
	h1SocketRoomForTest func(room *TcpSocketRoom) func(ctx context.Context, maxWait time.Duration) bool
	// Nil outside package tests. A barrier here holds a routed hybrid stream
	// write after lane dispatch so DATAGRAM progress can be verified
	// independently of the reliable writer.
	beforeH3StreamWriteForTest func()
	// Nil outside package tests. The observer borrows one H3 receive message
	// after the channel accepts its ownership.
	afterH3ReceiveEnqueueForTest func([]byte)
	// Nil outside package tests. Called each time a carrier writer arms its
	// ping timer, so a test can count the timer operations its writes cost.
	pingTimerArmForTest func()
	// Nil outside package tests. Replaces time.Now for the ping pacers, so a
	// test can have the host sleep.
	hostNowForTest func() time.Time
	// Nil outside package tests. Pauses after successful stream I/O, before
	// its worker accounts for completion, to exercise scheduling gaps.
	afterH3StreamIoForTest func(write bool)
	// Nil outside package tests. Called each time an authenticated H3
	// connection installs a stream deadline, with its direction and value.
	h3StreamDeadlineForTest func(write bool, deadline time.Time)
	// Nil outside package tests. Replaces one H3 carrier runner so budget lease
	// preemption can hold its exact teardown boundary without opening a socket.
	runH3ModeForTest func(context.Context, TransportMode, time.Duration)
	// Nil outside package tests. Replaces plain-H3 name resolution so the
	// family race can be driven against chosen addresses.
	resolveH3AddrsForTest func(ctx context.Context, address string, ipFamily int) ([]*net.UDPAddr, error)
	// Nil outside package tests. Called each time a mode runner parks on a
	// client limit hold, right before it waits, so a test can hold the exact
	// point after which no dial can happen until the hold changes.
	clientLimitHoldForTest func()
	// Nil outside package tests. Replaces the transport's own credential
	// refusal hold, so a test can drive its clock.
	credentialRefusalHold *credentialRefusalHold
	// Nil outside package tests. Called each time a mode runner parks on a
	// credential refusal hold, right before it waits, so a test can hold the
	// exact point after which no dial with the refused credential can happen.
	credentialRefusalHoldForTest func()
	// Nil outside package tests. Called each time a mode runner parks while a
	// strict move's replacement holds its carrier, right before it waits, with
	// the runner's mode (transport_move.go).
	moveCarrierHoldForTest func(mode TransportMode)
	// Nil outside package tests. Called each time an inactive-drain watchdog
	// reads the active mode, with whether that mode supersedes its carrier,
	// before it waits. It runs on the watchdog and must not block.
	inactiveDrainDecisionForTest func(mode TransportMode, activeMode TransportMode, superseded bool)
	// Nil outside package tests. Replaces the uniform draw of a lost
	// connection's re-dial spread, given ReconnectJitter. Its result is held
	// to [0, ReconnectJitter).
	reconnectJitterForTest func(maxJitter time.Duration) time.Duration
	// Nil outside package tests. Replaces time.After for each wait of a mode
	// runner's pre-dial pacing (waitDialPacing), given the wait, so a test
	// can hold a runner at that exact point and decide when the wait ends.
	pacingAfterForTest func(delay time.Duration) <-chan time.Time
	// Nil outside package tests. Called each time a mode runner parks because
	// its owner or its pinned family holds the transport, right before it
	// waits.
	heldParkForTest func()
	// Nil outside package tests. Called when a transport constructed disabled
	// parks its h1 claim until its first release to dial, right before it
	// waits (AcquireH1ClaimWhileDisabled).
	firstReleaseWaitForTest func()
	// Nil outside package tests. Called each time the h1 runner parks because
	// a strictly better mode is active, right before it waits, with the
	// runner's context.
	h1StandDownForTest func(ctx context.Context)
	// Nil outside package tests. Called each time the h1 runner has its claim,
	// before it reads which network its dial is for.
	h1ClaimedForTest func()
	// Nil outside package tests. Called each time a mode runner waits for its
	// dial's memory (waitDialMemory), right before it waits.
	dialMemoryWaitForTest func()
	// Nil outside package tests. Replaces time.After for the end of a pinned
	// transport's no-route hold (runFamilyHoldWatcher), given the hold, so a
	// test decides when the hold runs out.
	routeHoldAfterForTest func(hold time.Duration) <-chan time.Time
	// Nil outside package tests. Called each time a connection's watch
	// (runConnectionWatch) has read the transport's hold and client limit and
	// is about to wait for a change, with the transport, so a test can change
	// the hold right after the watch read it.
	connectionWatchWaitForTest func(transport *PlatformTransport)
	// Nil outside package tests. Called each time a pinned transport's family
	// hold watcher has evaluated the hold and is about to wait for a change.
	familyHoldWatcherWaitForTest func()
	// Nil outside package tests. Called once when a pinned transport's family
	// hold watcher has seen the transport close, right before it returns, so a
	// test can hold the watcher while the close goes on.
	familyHoldWatcherExitForTest func()
	// Nil outside package tests. Called once when the transport's close has
	// joined run and is about to wait for a pinned transport's family hold
	// watcher, before done closes.
	familyHoldWatcherJoinForTest func()
	// Nil outside package tests. Called each time a pass of the H3 mode group
	// (startH3ModeGroup) has started its runners and is about to wait for the
	// transport's close, a preemption or a hold.
	h3ModeGroupWaitForTest func()
	// Nil outside package tests. Called once by an H3 dial attempt's handshake
	// watch (dialH3) when it has recorded the handshake's outcome, right
	// before it returns, so a test can hold it while the attempt's close goes
	// on.
	h3HandshakeWatchExitForTest func()
	// Nil outside package tests. Called once by an H3 dial attempt's close
	// when it has closed the connection, right before it waits for the
	// attempt's handshake watch.
	h3HandshakeWatchJoinForTest func()
	// The constrained mobile policy composes receive, send, socket, and queue
	// ownership inside one carrier claim. H1 keeps its independent queue depth.
	h3RetainedByteAccounting bool
	h1RetainedByteAccounting bool
	// the owner's memory target, zero without one
	memoryTarget ByteCount
}

func DefaultPlatformTransportSettings() *PlatformTransportSettings {
	tlsConfig, err := DefaultTlsConfig()
	if err != nil {
		panic(err)
	}
	settings := &PlatformTransportSettings{
		HttpConnectTimeout:      15 * time.Second,
		WsHandshakeTimeout:      15 * time.Second,
		QuicConnectTimeout:      15 * time.Second,
		QuicHandshakeTimeout:    15 * time.Second,
		QuicTlsConfig:           tlsConfig,
		AuthTimeout:             5 * time.Second,
		ReconnectTimeout:        5 * time.Second,
		PingTimeout:             5 * time.Second,
		HostSleepPingTimeout:    15 * time.Second,
		WriteTimeout:            10 * time.Second,
		ReadTimeout:             30 * time.Second, // also MultiClientSettings.BlackholeTimeout's default
		TransportBufferSize:     32,
		InactiveDrainTimeout:    30 * time.Second,
		InactiveDrainMaxTimeout: 60 * time.Second,
		ModeInitialDelay:        2 * time.Second,
		// at a 1.5 s round trip, 3 s for h1's tcp and 6 s for its tls and
		// upgrade, where the old fixed 2 s raced QUIC beside every h1 dial
		H1TcpStallRoundTrips:       2,
		H1HandshakeStallRoundTrips: 4,
		H1DialStallMaxTimeout:      10 * time.Second,
		H1DialRoundTrips:           8,
		H1DialMaxTimeout:           15 * time.Second,
		H1DialSpareMinTimeout:      time.Second,
		H3RaceStagger:              250 * time.Millisecond,
		H3DnsRaceStagger:           1 * time.Second,
		H3DnsRaceStallTimeout:      2 * time.Second,
		H3BudgetFallbackTimeout:    2 * time.Second,
		// reserved only from an owner's DialMemoryBudget (see the fields)
		H1DialMemoryByteCount:      400 * 1024,
		H1DialRetryMemoryByteCount: 224 * 1024,
		H3DialMemoryByteCount:      448 * 1024,
		ModePreferences:            DefaultTransportModePreferences(),
		PinnedReconnectMaxTimeout:  5 * time.Minute,
		// a family with no route sleeps 5, 10, 20, 40 minutes, then hourly,
		// instead of a dial of every mode every few minutes
		PinnedNoRouteHoldTimeout:    5 * time.Minute,
		PinnedNoRouteHoldMaxTimeout: 1 * time.Hour,
		// a refusal in the first seconds of a new path holds nothing
		PinnedNoRouteHoldGraceTimeout: 30 * time.Second,
		ReconnectMaxTimeout:           60 * time.Second,
		// A fleet-wide re-dial spreads over 5 s instead of 250 ms. A window
		// whose k exits lost their connections together has its first one back
		// after 5/(k+1) s on average, well inside the window's 20 s exit
		// verdicts, and one lost connection re-dials within 5 s.
		ReconnectJitter: 5 * time.Second,
		// MinConnectDelay:      0,
		// MaxConnectDelay:      1 * time.Second,
		ProtocolVersion: DefaultProtocolVersion,
		H3Port:          443,
		DnsPort:         DefaultDnsPort,
		DnsPumpHost:     DefaultDnsPumpHost,
		DnsTlds:         DefaultDnsTlds(),
		// servers are migrated on 2025-06-12. We can remove this and always use true.
		V2H1Auth: true,
		// H1+ is opt-out (H1PLUS.md)
		EnableH1Plus: true,
		H1Upgrade:    DefaultH1UpgradeSettings(),
		// the platform transport must carry the per-peer encryption handshake,
		// so its framer max is the connect runtime minimum message length
		FramerSettings:                            DefaultFramerSettings(int(DefaultClientSettings().MinimumMessageLenLimit())),
		H1MaxMessageByteCount:                     DefaultClientSettings().MinimumMessageLenLimit(),
		PlatformTransportBudget:                   DefaultPlatformTransportBudget(),
		H1BudgetByteCount:                         MemoryScaledByteCount(kib(512), kib(256)),
		H3BudgetByteCount:                         defaultH3BudgetByteCount(),
		H3SocketReadBufferByteCount:               MemoryScaledByteCount(mib(1), kib(256)),
		H3SocketWriteBufferByteCount:              MemoryScaledByteCount(mib(1), kib(256)),
		H3InitialStreamReceiveWindowByteCount:     kib(256),
		H3MaxStreamReceiveWindowByteCount:         defaultH3MaxStreamReceiveWindowByteCount(),
		H3InitialConnectionReceiveWindowByteCount: kib(512),
		H3MaxConnectionReceiveWindowByteCount:     defaultH3MaxConnectionReceiveWindowByteCount(),
		PtDnsSlowMultiple:                         4,
		EnableH3Datagrams:                         true,
		QuicVersionPolicy:                         QuicVersionPolicyPreferV2,
		H3DatagramSettings:                        DefaultH3DatagramSettings(),
		H3QuicPacketStats:                         &H3QuicPacketStats{HandshakeOnly: true},

		// Like the places above it (sendPlaces), the socket has room for little: what
		// waits stays where a more urgent message can go ahead of it, or another
		// connection can take it.
		TcpSocketBuffer: TcpSocketBufferSettings{UnsentByteCount: kib(16)},

		// enough ready messages per stream write to amortize it, in a buffer
		// that fits the mobile ledger's application row with the route queues
		H3StreamWriteBatchMaxMessageCount: 16,
		H3StreamWriteBatchMaxByteCount:    64 * 1024,

		EnableMove:            true,
		MoveTargetFailHold:    1 * time.Hour,
		MoveClientMinInterval: 30 * time.Minute,
		MoveIdDedupeCount:     32,

		PlacementPreferDuration: 6 * time.Hour,
		PlacementFailHold:       10 * time.Minute,

		PlacementFallbackDelay:   1 * time.Second,
		PlacementFallbackTimeout: 2 * time.Second,

		// a carrier claims the budget only once it would dial on it (owner
		// 2026-12-17)
		AcquireH1ClaimWhileDisabled:   false,
		HoldAutoH3LeaseWhileStoodDown: false,
		AutoH3LeaseTurnTimeout:        15 * time.Second,
		H1DirectProofTimeout:          3 * time.Second,
		H1MoveTrialTimeout:            30 * time.Second,
		H1MoveStopTimeout:             1 * time.Minute,
		H1MoveStopMaxTimeout:          10 * time.Minute,
		H1DirectProbeMemoryByteCount:  48 * 1024,
		H1CarrierPlaceTimeout:         60 * time.Second,
		H1CarrierRetryMaxDelay:        60 * time.Second,
	}
	applyPlatformH3MemoryPolicy(settings, MemoryBudget())
	return settings
}

// DefaultPlatformTransportSettingsWithMemoryTarget returns platform carrier
// settings whose admission, socket buffers, QUIC receive windows, and
// datagram reassembly state derive from one explicit owner memory target. Each
// call owns a private carrier budget. A nonpositive target retains the legacy
// process-global defaults.
func DefaultPlatformTransportSettingsWithMemoryTarget(
	memoryTargetByteCount ByteCount,
) *PlatformTransportSettings {
	settings := DefaultPlatformTransportSettings()
	if memoryTargetByteCount <= 0 {
		return settings
	}
	settings.PlatformTransportBudget =
		NewPlatformTransportBudgetForMemoryTarget(memoryTargetByteCount)
	settings.H1BudgetByteCount = MemoryTargetScaledByteCount(
		memoryTargetByteCount,
		kib(512),
		kib(256),
	)
	settings.H3BudgetByteCount = h3BudgetByteCountForMemoryTarget(memoryTargetByteCount)
	settings.H3SocketReadBufferByteCount = MemoryTargetScaledByteCount(
		memoryTargetByteCount,
		mib(1),
		kib(256),
	)
	settings.H3SocketWriteBufferByteCount = MemoryTargetScaledByteCount(
		memoryTargetByteCount,
		mib(1),
		kib(256),
	)
	settings.H3MaxStreamReceiveWindowByteCount =
		h3MaxStreamReceiveWindowByteCountForMemoryTarget(memoryTargetByteCount)
	settings.H3MaxConnectionReceiveWindowByteCount =
		h3MaxConnectionReceiveWindowByteCountForMemoryTarget(memoryTargetByteCount)
	// DefaultPlatformTransportSettings may already have applied a constrained
	// process policy. Initial credit belongs to the explicit owner too: reset
	// the base values before applying that owner's policy below.
	settings.H3InitialStreamReceiveWindowByteCount = kib(256)
	settings.H3InitialConnectionReceiveWindowByteCount = kib(512)
	if settings.H3DatagramSettings != nil {
		settings.H3DatagramSettings.ProcessReassemblyByteCount = int64(
			MemoryTargetScaledByteCount(
				memoryTargetByteCount,
				mib(8),
				kib(512),
			),
		)
	}
	applyPlatformH3MemoryPolicy(settings, memoryTargetByteCount)
	return settings
}

// The base H3 draw and receive-window fractions. The unbudgeted/server policy
// retains these historical values. Finite targets through 32 MiB additionally
// applyPlatformH3MemoryPolicy: receive credit and retained send/socket/queue
// ownership are additive, so the base draw is not the whole mobile ledger.
//
// One eighth is 8 MiB at the 64 MiB reference.
// The stream window takes six eighths of that draw and the connection window
// the whole of it, keeping the 3:4 ratio the two have always had.
//
// These are THROUGHPUTFIX §43.2's receive-credit fractions. Its old assertion
// that connection credit must equal the entire reservation did not account
// for concurrently retained non-receive owners. MEMSTEADY supersedes that
// assertion on the constrained mobile surface, where the claim is the
// connection credit plus what the carrier's configured queues and buffers
// bound, sized so a phone holds a carrier per peer: a 256-KiB connection and
// 192-KiB stream credit in a claim of about 0.88 MiB
// (ApplyMobilePlatformTransportMemoryPolicy). Larger/server targets keep the
// base formula.
//
// Each window keeps its own floor rather than inheriting the reservation's, so
// the raise reaches no small host (§44.2's third constraint, and the floor case
// of `TestTheH3ReceiveWindowsAreADrawOnTheBudget`).
//
// It must never be a memory-scaled constant, and that distinction is the whole
// finding (THROUGHPUTFIX §37.22, §42.1, §44.2 constraint 1). `memoryTargetScale`
// returns one at or above the reference and a fraction below it, so every
// window in this file was sized for a 64 MiB device and could only shrink from
// there: a desktop with a 256 MiB budget ran a 64 MiB device's window, which is
// why no amount of memory has ever made the download path faster.
// `MemoryScaledByteCount` and `MemoryTargetScaledByteCount` share that scale --
// they differ in which budget they read, not in whether they can grow -- so
// neither is a way to write this. Every adjacent line in this file scales a
// constant, so copying one is the natural way to write a share and is the trap;
// `TestTheH3ReceiveWindowsAreADrawOnTheBudget` fails at the 64-to-256 MiB step
// if this is ever rewritten in the local idiom.
const h3BudgetShareDivisor = 8

const (
	h3StreamReceiveWindowShareNumerator     = 6
	h3ConnectionReceiveWindowShareNumerator = 8
	h3ReceiveWindowShareDenominator         = 8
)

// h3BudgetShareByteCount is the carrier's draw on one memory target. It takes
// the target rather than reading the process budget, as
// `transferBudgetShareByteCount` does, because this layer also has a per-owner
// target surface (`DefaultPlatformTransportSettingsWithMemoryTarget`) that
// carries the same defect and needs the same draw.
//
// Zero means there is no budget. That is the absence of the surface rather than
// a small share, and every caller below keeps today's constant in that case:
// falling to a floor would make every unbudgeted process -- which is what a
// provider was until its flow caps were decoupled from the budget (§37.22,
// `DefaultProviderLocalUserNatSettings`) -- slower the moment this lands.
func h3BudgetShareByteCount(memoryTargetByteCount ByteCount) ByteCount {
	if memoryTargetByteCount <= 0 {
		return 0
	}
	return memoryTargetByteCount / h3BudgetShareDivisor
}

// h3BudgetByteCountForMemoryTarget is the base reservation against the
// aggregate transport budget: the draw, floored at the working minimum that
// lets one explicitly selected H3 carrier fit the smallest supported host (see
// `newDefaultPlatformTransportBudget`). applyPlatformH3MemoryPolicy composes
// the additional mobile owners before the settings are returned to a caller.
func h3BudgetByteCountForMemoryTarget(memoryTargetByteCount ByteCount) ByteCount {
	share := h3BudgetShareByteCount(memoryTargetByteCount)
	if share <= 0 {
		return MemoryTargetScaledByteCount(memoryTargetByteCount, mib(8), mib(3))
	}
	return max(mib(3), share)
}

func defaultH3BudgetByteCount() ByteCount {
	return h3BudgetByteCountForMemoryTarget(MemoryBudget())
}

// The receive windows are fractions of the draw itself, each with its own
// working floor, and deliberately not fractions of the floored reservation
// above. The reservation's 3 MiB floor is an admission minimum -- it exists so
// one explicitly selected H3 carrier fits the 8 MiB legacy host's aggregate
// budget -- and inheriting it into the windows would advertise 2.25 MiB of
// stream credit on a host whose whole budget is 8 MiB, and more than the entire
// budget at 1 MiB (§44.2, constraint 3: the floors are the one place the table
// can lie).
//
// Until §43.2 these fractions made the draw bit-identical to the scaled
// constant it replaced at and below the reference -- three eighths of `M/8` is
// `3M/64`, which is `MemoryScaledByteCount(mib(3), kib(384))` exactly -- and
// the change was inert on every shipped device, all of whose targets are below
// the reference (§48.2). At six eighths the base window is twice that constant
// above its floor. Constrained mobile constructors then apply the composed
// ownership ledger; these helpers alone are not their final advertised credit.
func h3MaxStreamReceiveWindowByteCountForMemoryTarget(
	memoryTargetByteCount ByteCount,
) ByteCount {
	share := h3BudgetShareByteCount(memoryTargetByteCount)
	if share <= 0 {
		return MemoryTargetScaledByteCount(memoryTargetByteCount, mib(3), kib(384))
	}
	return max(
		kib(384),
		share*h3StreamReceiveWindowShareNumerator/h3ReceiveWindowShareDenominator,
	)
}

func defaultH3MaxStreamReceiveWindowByteCount() ByteCount {
	return h3MaxStreamReceiveWindowByteCountForMemoryTarget(MemoryBudget())
}

func h3MaxConnectionReceiveWindowByteCountForMemoryTarget(
	memoryTargetByteCount ByteCount,
) ByteCount {
	share := h3BudgetShareByteCount(memoryTargetByteCount)
	if share <= 0 {
		return MemoryTargetScaledByteCount(memoryTargetByteCount, mib(4), kib(512))
	}
	return max(
		kib(512),
		share*h3ConnectionReceiveWindowShareNumerator/h3ReceiveWindowShareDenominator,
	)
}

func defaultH3MaxConnectionReceiveWindowByteCount() ByteCount {
	return h3MaxConnectionReceiveWindowByteCountForMemoryTarget(MemoryBudget())
}

type PlatformTransport struct {
	ctx    context.Context
	cancel context.CancelFunc
	log    Logger
	// done closes after run joins every mode runner and its connection workers,
	// and after a pinned transport's family hold watcher has returned.
	done chan struct{}

	// runWaitGroup owns the mode runners started synchronously by run.
	runWaitGroup sync.WaitGroup

	clientStrategy *ClientStrategy
	routeManager   *RouteManager

	platformUrl string
	// auth is an immutable clone guarded by stateLock. Each connection
	// generation takes one value snapshot so its JWT, instance, app version,
	// and JWT-derived client/device identity can never come from mixed updates.
	auth *ClientAuth

	settings *PlatformTransportSettings
	// receiveStats is always non-nil, including when the settings did not expose
	// an aggregate collector.
	receiveStats *PlatformTransportReceiveStats
	// the effective framer settings: `settings.FramerSettings`, or a private
	// copy of it when the transport log is propagated into a nil
	// `FramerSettings.Log`. The caller's settings are never mutated — they
	// may be shared with concurrent framer users (see
	// NewPlatformTransportWithTargetMode).
	framerSettings *FramerSettings
	// One process budget spans every H3 mode and reconnect generation owned by
	// this transport. Each live connection adds its smaller peer-local bound.
	h3DatagramSettings         *H3DatagramSettings
	h3DatagramStats            *H3DatagramStats
	h3DatagramReassemblyBudget *H3DatagramReassemblyBudget
	// Claims register synchronously in the constructor, before carrier
	// goroutines start, so pending H1 demand is visible to every H3 admission.
	h1BudgetReservation   *platformTransportBudgetReservation
	preparedH1Invalidated atomic.Bool
	preparedH1            *replacementH1Preparation
	h1RetainedBudget      *platformH1RetainedBudget
	h3BudgetReservation   *platformTransportBudgetReservation
	// DNS translation and a selected outer extender draw from this bounded
	// subdivision of h3BudgetReservation, never from unreserved process space.
	h3NestedBudget *PlatformTransportBudget
	h3Gate         *platformH3Gate
	// h1's last dial on this network failed, which lets a dns carrier take the
	// h3 gate from a blackholed dial (platform_h3_gate.go)
	h1DialFailed atomic.Bool
	// what h1 does about connecting, which the h3 carriers of an Auto
	// transport wait on (transport_h1_dial_progress.go). Nil only for a
	// fixture that skipped the constructor.
	h1Progress *MonitorValue[h1DialProgress]
	// Set when the target is an h3 mode with a budget and
	// H3BudgetFallbackTimeout is not negative: the h1 the transport carries
	// its client on while the budget cannot admit its h3 claim. Immutable.
	h3BudgetFallback *platformH3BudgetFallback

	stateLock sync.Mutex
	// notified when availableModes changes. availableModes is a map, so it
	// cannot be a MonitorValue; the notify is issued inside the same locked
	// scope as the mutation (see setModeAvailable)
	availableModeMonitor *Monitor
	availableModes       map[TransportMode]bool
	// immutable after construction; normalized and cloned from settings so a
	// caller can reuse or mutate its settings without racing the run loop
	modePreferences map[TransportMode]int
	targetMode      TransportMode
	// the elected active mode, watched by every transport's mode gate and
	// inactive-drain watchdog. a MonitorValue so the mutation cannot be
	// separated from its notification, and so re-electing the same mode does
	// not wake the election loop's own watchers
	mode *MonitorValue[TransportMode]

	// the number of connections with routes currently registered on the route
	// manager. 0 < count means the transport is carrying (or able to carry)
	// traffic. Used by make-before-break migration to wait for a replacement
	// transport to come up before closing the old one (CONNECTDRAIN2.md §3.3)
	registeredCount  atomic.Int64
	connectedMonitor *Monitor
	// set at the first registration and never cleared
	everRegistered atomic.Bool

	// The extender address of each live H1 connection, counted so two
	// connections through one extender (a make-before-break generation) are
	// one entry (K1). A direct connection and every H3 connection contribute
	// nothing. Guarded by stateLock; `extenderIpsMonitor` is a change counter
	// rather than the set itself, because a slice is not comparable, and it is
	// bumped inside the same locked scope as the mutation. The counter is
	// incremented from whatever it holds rather than from a count of this
	// transport's own changes, because an owner may share one counter across
	// transport generations and two transports counting independently would
	// write the same value twice -- a change that notifies nobody.
	extenderIpCounts   map[netip.Addr]int
	extenderIpsMonitor *MonitorValue[uint64]

	// kickMonitor closes the live connection (if any) so the run loop
	// re-dials immediately — fired on a host network path change
	// (NetworkChanged), where the current socket is likely bound to a dead
	// path and would otherwise linger until a ping/write timeout notices.
	// Ported from upstream main e05ecee, merged with our reconnect fast
	// path: the kicked re-dial goes through NextReconnectTime (small
	// independent jitter, capped concurrency) rather than the serialized
	// NextConnectTime staircase, since a network change is a legitimate
	// fresh start.
	kickMonitor *Monitor
	// The dials in flight that the next notify of kickMonitor cancels
	// (cancelOnKick), newest first. kickWatchLock is a leaf lock that guards
	// only this list; notifyKick takes the whole list and cancels it after
	// releasing the lock. A runner has at most one watch at a time, so the
	// list holds at most one watch per mode runner of this transport.
	kickWatchLock sync.Mutex
	kickWatchHead *kickWatch
	// kickGeneration counts kicks. A runner records it when an iteration
	// starts and compares it at every decision point, so a kick that lands
	// while the runner is not parked on the monitor (mid-dial, or while the
	// connection tears down) still acts on that iteration instead of being
	// missed by a notify channel fetched afterwards. See kickedSince.
	kickGeneration atomic.Uint64
	// lastKickNanos is when the last kick landed (unix nanos, zero if never),
	// for the lower Auto modes' post-kick hold (holdAfterKick).
	lastKickNanos atomic.Int64
	// sleepEndTakenTime is when a re-dial last skipped its spread because the
	// host had slept (takeSleepEnd), zero if never.
	sleepEndTakenTime atomicHostTime
	// unsubNetworkChange removes this transport from the process
	// network-change listeners when the run loop exits.
	unsubNetworkChange func()
	// unsubAlwaysUseExtenders removes it from its strategy's always use
	// extenders listeners, at the same points. Never nil once constructed.
	unsubAlwaysUseExtenders func()

	// ipFamily is the pin: 4, 6, or 0. Immutable after construction.
	ipFamily int
	// enabled is the owner's switch (SetEnabled). familyHold is a pinned
	// transport's own reason not to dial, a PlatformTransportState, with
	// PlatformTransportStateConnecting meaning none. held derives from both
	// and is what the mode runners wait on. See transport_family.go.
	enabled    atomic.Bool
	familyHold atomic.Int32
	// makes each evaluation of familyHold and its swap one step
	// (refreshFamilyHold)
	familyHoldLock sync.Mutex
	held           *MonitorValue[bool]
	// whether the h1 claim waits for the transport's first release to dial
	// (AcquireH1ClaimWhileDisabled): true from a disabled construction until
	// then
	h1ClaimDeferred atomic.Bool
	pinnedBackoff   *pinnedDialBackoff
	// a pinned transport's no-route hold, which puts it to sleep while the
	// routing refuses its family. Nil for a family-agnostic transport, which
	// holds nothing.
	routeHold *pinnedRouteHold
	// failBackoff paces a family-agnostic transport's h1 retries after
	// consecutive failed h1 dials, and h3FailBackoffs those of each mode of the
	// h3 family after its own. See dialRetryAfter.
	failBackoff    *pinnedDialBackoff
	h3FailBackoffs map[TransportMode]*pinnedDialBackoff
	// unresolvable is a pinned transport's mark that its most recent dial
	// attempt failed because the hostname does not resolve; the group reads
	// it to release the standby early. See noteDialError.
	unresolvable atomic.Bool
	// clientLimitBackoff holds every mode runner's dials after a client limit
	// close, shared with the client's other transports when the settings
	// carry one. The constructor always sets it; read it through
	// clientLimitHold, which tolerates a fixture that skipped the
	// constructor. See transport_client_limit.go.
	clientLimitBackoff *ClientLimitBackoff
	// credentialRefusalHold holds every mode runner's dials on a credential
	// the platform definitively refused. The constructor always sets it; read
	// it through credentialRefused. See transport_credential_refusal.go.
	credentialRefusalHold *credentialRefusalHold
	// what each mode runner does about connecting, which reads the transport
	// refused while the runners wait out the platform's refusals. The
	// constructor always sets it. See transport_refusal_hold.go.
	runnerPhases *platformRunnerPhases

	// the move memory of this transport's client, shared when the settings
	// carry one. The constructor always sets it. See transport_move.go.
	residentMoveTracker *ResidentMoveTracker
	// set when this transport is a move's replacement. Immutable.
	residentMoveDial *ResidentMoveDial
	// the live connections that reach the platform through a relay -- an
	// extender or a VLESS server -- which a move cannot redirect
	relayedConnectionCount atomic.Int64
	// how far past the wall-clock ping boundaries this transport pings, drawn
	// from PingJitter at construction. Immutable.
	pingOffset time.Duration
}

// The ping pacer of one carrier writer, which stops it when it exits.
func (self *PlatformTransport) newWriterPingPacer() *pingPacer {
	pacer := newPingPacer(
		self.settings.PingTimeout,
		self.settings.PingTimeout,
		self.pingOffset,
		self.settings.hostNowForTest,
		self.settings.pingTimerArmForTest,
	)
	pacer.watchHostSleep(self.settings.SchedulerPauseDetector, self.settings.HostSleepPingTimeout)
	return pacer
}

// The strategy's key exchange policy (net_key_exchange.go), nil without one.
func (self *PlatformTransport) keyExchangePolicy() *KeyExchangePolicy {
	if self.clientStrategy == nil {
		return nil
	}
	return self.clientStrategy.KeyExchangePolicy()
}

// Notes that the platform refused a dial for its key exchange: the next ones are
// held to the hybrid, after the wait platformDialRefusalWait asks for.
func (self *PlatformTransport) noteKeyExchangeRefusal(ptMode TransportMode) {
	self.keyExchangePolicy().notePlatformRefusal()
	self.log.Infof("[t]the platform refused the key exchange of a %s connection, which is not post-quantum: an update of the app may be needed\n", ptMode)
}

// newPlatformQuicConfig keeps H3's memory and path-MTU behavior explicit and
// testable. DPLPMTUD remains enabled so a validated path can grow beyond the
// conservative initial packet and adapt after migration without fragmentation.
func newPlatformQuicConfig(
	settings *PlatformTransportSettings,
	slowMultiple int,
) *quic.Config {
	initialStreamReceiveWindow := settings.H3InitialStreamReceiveWindowByteCount
	if initialStreamReceiveWindow <= 0 {
		initialStreamReceiveWindow = kib(256)
	}
	maxStreamReceiveWindow := settings.H3MaxStreamReceiveWindowByteCount
	if maxStreamReceiveWindow <= 0 {
		maxStreamReceiveWindow = defaultH3MaxStreamReceiveWindowByteCount()
	}
	initialConnectionReceiveWindow := settings.H3InitialConnectionReceiveWindowByteCount
	if initialConnectionReceiveWindow <= 0 {
		initialConnectionReceiveWindow = kib(512)
	}
	maxConnectionReceiveWindow := settings.H3MaxConnectionReceiveWindowByteCount
	if maxConnectionReceiveWindow <= 0 {
		maxConnectionReceiveWindow = defaultH3MaxConnectionReceiveWindowByteCount()
	}
	config := &quic.Config{
		HandshakeIdleTimeout: time.Duration(slowMultiple) *
			(settings.QuicConnectTimeout + settings.QuicHandshakeTimeout),
		MaxIdleTimeout: settings.PingTimeout * 4,
		// QUIC owns hybrid-carrier liveness. Its keepalive loop is independent
		// of the application writer, which can legitimately wait behind
		// quic-go's bounded DATAGRAM queue on a constrained uplink. It sends a
		// PING once the peer has been quiet this long, at most half the idle
		// timeout in quic-go, and the idle timeout runs from the first
		// ack-eliciting packet after the peer's last. So a dead peer is found
		// within this plus the idle timeout of its last packet: 25s by default.
		// The application ping cannot stand in for it: one paced from a write
		// just past a ping boundary goes out nearly two ping intervals later.
		KeepAlivePeriod:   settings.PingTimeout,
		Allow0RTT:         !settings.h3RetainedByteAccounting,
		InitialPacketSize: H3InitialPacketByteCount,
		// Pin the receive windows and stream counts. The platform transport
		// uses one bidirectional stream; the stream counts bound abuse.
		InitialStreamReceiveWindow:     uint64(initialStreamReceiveWindow),
		MaxStreamReceiveWindow:         uint64(maxStreamReceiveWindow),
		InitialConnectionReceiveWindow: uint64(initialConnectionReceiveWindow),
		MaxConnectionReceiveWindow:     uint64(maxConnectionReceiveWindow),
		MaxIncomingStreams:             8,
		MaxIncomingUniStreams:          8,
		EnableDatagrams:                settings.EnableH3Datagrams,
		// zero keeps quic-go's own lengths
		MaxUnprocessedPackets:      settings.H3MaxUnprocessedPacketCount,
		MaxDatagramSendQueueLen:    settings.H3DatagramSendQueueCount,
		MaxDatagramReceiveQueueLen: settings.H3DatagramReceiveQueueCount,
		// version 2 first, so the Initial is not the one the filters decrypt
		// for its sni (A13)
		Versions: settings.QuicVersionPolicy.Versions(),
	}
	if settings.H3QuicPacketStats != nil {
		config.Tracer = settings.H3QuicPacketStats.Tracer
	}
	return config
}

// Kick closes the transport's live connection (if any) and skips any pending
// reconnect backoff so the run loop re-dials immediately over the new path.
// An in-flight dial is canceled and retried at once: it was started on the
// path that just changed. The transport itself stays up. A pinned
// transport's no-route hold ends too: the refusals were the old path's. Safe
// to call at any time.
func (self *PlatformTransport) Kick() {
	self.kick((*platformTransportBudgetReservation).startAnew)
}

// networkChanged is Kick for a change of the host's network. What the transports of
// the device learned of tcp on the old one says nothing of the new one, while the
// redial of a single transport leaves that to the others as it is.
func (self *PlatformTransport) networkChanged() {
	// before the kick, which ends the dials that hold the memory
	self.leaveDialMemoryForH1Dials()
	self.kick((*platformTransportBudgetReservation).startOnNewNetwork)
}

func (self *PlatformTransport) kick(noteH1Claim func(h1Claim *platformTransportBudgetReservation)) {
	// before the notify, so the hold watcher's refresh reads the new path's
	// evidence
	self.routeHold.reset()
	// h1 dials the new path at once, and the lower modes wait on its progress
	// there (waitH1DialProgress) or hold for their tier (holdAfterKick)
	self.noteH1NetworkChange()
	noteH1Claim(self.h1BudgetReservation)
	if fallbackClaim, engaged := self.h3BudgetFallback.h1ClaimIfEngaged(); engaged {
		noteH1Claim(fallbackClaim)
	}
	// generation before notify: a runner that fetched the notify channel
	// first sees it close, and one that fetches it later sees the generation
	self.lastKickNanos.Store(time.Now().UnixNano())
	self.kickGeneration.Add(1)
	self.notifyKick()
	// h1 has not failed on the new path
	self.setH1DialFailed(false)
}

// closedKickNotify is the channel kickedSince returns once the kick it asks
// about has already happened.
var closedKickNotify = func() chan struct{} {
	notify := make(chan struct{})
	close(notify)
	return notify
}()

// kickedSince returns a channel that is closed if the transport was kicked
// after `generation`, and otherwise closes on the next kick or hold change
// (updateHold shares the monitor). Fetching the channel before reading the
// generation is what makes it race free against Kick.
func (self *PlatformTransport) kickedSince(generation uint64) <-chan struct{} {
	notify := self.kickMonitor.NotifyChannel()
	if self.kickGeneration.Load() != generation {
		return closedKickNotify
	}
	return notify
}

// kicked reports whether the transport was kicked after `generation`.
func (self *PlatformTransport) kicked(generation uint64) bool {
	return self.kickGeneration.Load() != generation
}

// notifyKick wakes the kick monitor's waiters, then cancels every dial in
// flight that a watch registered before this notify (cancelOnKick). A kick
// and a closing hold (updateHold) notify through here. The cancels run on
// the notifying goroutine, after the watch lock is released.
func (self *PlatformTransport) notifyKick() {
	self.kickMonitor.NotifyAll()
	var head *kickWatch
	func() {
		self.kickWatchLock.Lock()
		defer self.kickWatchLock.Unlock()
		head = self.kickWatchHead
		self.kickWatchHead = nil
		// unlinked watches are this notify's alone: a later stop leaves them
		// be, so their links can be read below without the lock
		for watch := head; watch != nil; watch = watch.next {
			watch.linked = false
		}
	}()
	for watch := head; watch != nil; watch = watch.next {
		watch.cancel()
	}
}

// A dial's registration with its transport's kick notify (cancelOnKick).
// Linked into PlatformTransport.kickWatchHead while linked is true. The
// transport's kickWatchLock guards the links while the watch is linked; once a
// notify unlinks it, its next is that notify's to read.
type kickWatch struct {
	transport  *PlatformTransport
	cancel     context.CancelFunc
	prev, next *kickWatch
	linked     bool
}

// stop ends the watch without canceling. Safe to call more than once.
func (self *kickWatch) stop() {
	transport := self.transport
	transport.kickWatchLock.Lock()
	defer transport.kickWatchLock.Unlock()
	if !self.linked {
		return
	}
	self.linked = false
	if self.prev == nil {
		transport.kickWatchHead = self.next
	} else {
		self.prev.next = self.next
	}
	if self.next != nil {
		self.next.prev = self.prev
	}
	self.prev, self.next = nil, nil
}

// cancelOnKick cancels a dial when the transport is kicked after
// `generation`, or when the next kick or closing hold notifies the kick
// monitor (notifyKick). The returned stop ends the watch without canceling;
// call it once the dial returns, in a defer so a panicking dial still ends its
// watch. The watch is a registration the notify cancels, not a goroutine of its
// own: a dial attempt starts none, and a stop waits for nothing.
func (self *PlatformTransport) cancelOnKick(
	generation uint64,
	cancel context.CancelFunc,
) (stop func()) {
	watch := &kickWatch{transport: self, cancel: cancel}
	func() {
		self.kickWatchLock.Lock()
		defer self.kickWatchLock.Unlock()
		watch.next = self.kickWatchHead
		if watch.next != nil {
			watch.next.prev = watch
		}
		self.kickWatchHead = watch
		watch.linked = true
	}()
	// Kick counts its generation before it notifies, so a kick whose notify
	// took the list before this watch was linked is seen here
	if self.kicked(generation) {
		watch.stop()
		cancel()
	}
	return watch.stop
}

// holdAfterKick parks a lower-preference Auto mode for its ModeInitialDelay
// after a network change kick, exactly as at startup, so the preferred mode
// gets the first dial on the new path. Without it every lower mode wakes the
// moment the preferred connection is kicked (the election falls to None) and
// races it on the shared dial pacing; a lower mode that wins only carries
// traffic until the preferred mode reconnects and then drains. The runners
// call it only when they were standing down: a lower mode that was itself
// carrying traffic (the preferred one does not work on this network)
// re-dials at once. An h3 carrier ranked below h1 waits on h1's progress on
// the new path instead (waitH1DialProgress), and holds nothing here. Returns
// false when ctx ends, and true when the hold is over or a better mode became
// active (the caller re-checks stand down).
func (self *PlatformTransport) holdAfterKick(ctx context.Context, mode TransportMode) bool {
	if self.targetMode != TransportModeAuto || self.waitsForH1(mode) {
		return true
	}
	delay := self.modeInitialDelay(mode)
	if delay <= 0 {
		return true
	}
	for {
		kickNanos := self.lastKickNanos.Load()
		if kickNanos == 0 {
			return true
		}
		remaining := delay - time.Since(time.Unix(0, kickNanos))
		if remaining <= 0 {
			return true
		}
		standDown, notify := self.standDown(mode)
		if standDown {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-notify:
		case <-time.After(remaining):
		}
	}
}

// Waits while the transport's strategy dials only extenders and names none for
// the h3 carrier (EXTENDER.md E9): every h3 mode -- direct h3 and the dns
// carriers, which reach the platform through this host's resolvers -- leaves
// from this host to the platform, which always use extenders rules out, so the
// mode dials nothing and h1 carries the transport through an extender. A
// strategy that names an extender for the carrier (H3ExtenderConfig) keeps h3,
// through that extender. Returns whether it waited, and false for ok when ctx
// ended.
func (self *PlatformTransport) waitH3ExtenderPath(ctx context.Context, mode TransportMode) (waited bool, ok bool) {
	if self.clientStrategy == nil {
		return false, true
	}
	for {
		alwaysUseExtenders, notify := self.clientStrategy.alwaysUseExtendersNotify()
		if !alwaysUseExtenders || self.clientStrategy.H3ExtenderConfig() != nil {
			return waited, true
		}
		if !waited {
			waited = true
			if self.log.V(1).Enabled() {
				self.log.Infof("[t]%s waits: every dial goes through an extender\n", mode)
			}
		}
		select {
		case <-ctx.Done():
			return waited, false
		case <-notify:
		}
	}
}

// IsConnected reports whether the transport has a connection with routes
// registered on the route manager
func (self *PlatformTransport) IsConnected() bool {
	return 0 < self.registeredCount.Load()
}

// Whether the platform has ever registered this transport, including a
// registration since lost. A client whose transports never registered cannot
// have reached any provider.
func (self *PlatformTransport) EverConnected() bool {
	return self.everRegistered.Load()
}

// IsWaitingForBudget reports whether the reservation required by the selected
// target mode is currently blocked. Auto's H3 reservation is optional and is
// therefore not reported once its required H1 path can run. An h3 target on
// its h1 fallback reports that h1's reservation instead, since the h1 is what
// carries it then. It is diagnostic; policy migration uses
// CanMakeBeforeBreakFrom for its terminal decision. A transport whose h1 claim
// waits for its first release to dial waits for no budget.
func (self *PlatformTransport) IsWaitingForBudget() bool {
	if self.h1ClaimDeferred.Load() {
		return false
	}
	switch self.targetMode {
	case TransportModeH1:
		return self.h1BudgetReservation.IsWaiting()
	case TransportModeH3, TransportModeH3Dns, TransportModeH3DnsPump:
		// on its h1 fallback the transport waits only if that h1 does
		if h1Claim, engaged := self.h3BudgetFallback.h1ClaimIfEngaged(); engaged {
			return h1Claim.IsWaiting()
		}
		return self.h3BudgetReservation.IsWaiting()
	case TransportModeAuto:
		return self.h1BudgetReservation.IsWaiting()
	default:
		return false
	}
}

// AllowBudgetHandoffFrom pairs the reservation needed to activate this
// transport with one acquired reservation on previous. It is deliberately
// limited to transitions with H1 on at least one side: H1 -> H3 is bounded by
// old H1, and H3 -> H1 is bounded by new H1. Two full H3 claims never bypass
// the memory cap. The caller still closes previous only after this transport
// reports connected.
func (self *PlatformTransport) AllowBudgetHandoffFrom(previous *PlatformTransport) bool {
	if self == nil || previous == nil {
		return false
	}
	replacement := self.h1BudgetReservation
	if replacement == nil {
		replacement = self.h3BudgetReservation
	}
	if replacement == nil {
		return false
	}
	// Prefer the previous H1 claim. This keeps Auto's optional H3 lease
	// independently preemptible while its usable H1 route survives the handoff.
	if replacement.AllowHandoffFrom(previous.h1BudgetReservation) {
		return true
	}
	return replacement.AllowHandoffFrom(previous.h3BudgetReservation)
}

// CanMakeBeforeBreakFrom prepares the bounded budget handoff and reports
// whether previous can remain alive until this transport connects. If normal
// capacity already fits, no loan is needed. A budget-blocked H3 -> H3-family
// replacement returns false rather than temporarily allocating a second full
// H3 working set; callers may then release the old H3 to guarantee progress.
func (self *PlatformTransport) CanMakeBeforeBreakFrom(previous *PlatformTransport) bool {
	if self == nil || previous == nil {
		return true
	}
	if self.AllowBudgetHandoffFrom(previous) {
		return true
	}
	return !self.IsWaitingForBudget()
}

// ConnectedNotify returns a channel that closes on the next connect state
// change, which includes the start and the end of a wait out of the
// platform's refusal (PlatformTransportStateRefused). Capture the channel
// before checking `IsConnected` or `State`.
func (self *PlatformTransport) ConnectedNotify() <-chan struct{} {
	return self.connectedMonitor.NotifyChannel()
}

// ExtenderIps are the extender addresses carrying this transport's live
// connections right now, deduplicated and sorted (K1). Empty means every live
// connection is direct, which is also what an H3-only transport reports: H3
// never runs through an extender.
func (self *PlatformTransport) ExtenderIps() []netip.Addr {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	ips := make([]netip.Addr, 0, len(self.extenderIpCounts))
	for ip := range self.extenderIpCounts {
		ips = append(ips, ip)
	}
	slices.SortFunc(ips, func(a netip.Addr, b netip.Addr) int {
		return a.Compare(b)
	})
	return ips
}

// ExtenderIpsMonitor counts changes of the set above. A consumer subscribes to
// it and then reads `ExtenderIps`; the counter exists because the set itself is
// a slice and cannot ride a MonitorValue.
func (self *PlatformTransport) ExtenderIpsMonitor() *MonitorValue[uint64] {
	return self.extenderIpsMonitor
}

// holdExtenderIp publishes one live H1 connection through an extender and
// returns the release for when that connection ends (K1, K4). The strategy's
// directory counts the same connection as in use, so the app's active extender
// count is exactly the extenders carrying traffic right now; an api pooled
// connection through the same address is not counted. A direct connection
// (the zero address) holds nothing and releases nothing.
func (self *PlatformTransport) holdExtenderIp(ip netip.Addr) func() {
	if !ip.IsValid() {
		return func() {}
	}
	ip = ip.Unmap()
	directory := self.clientStrategy.ExtenderDirectory()
	// Complete the directory hold before waking extender-set observers on
	// either edge, so a published set never leads its in-use accounting.
	if directory != nil {
		directory.SetInUse(ip, 1)
	}
	self.changeExtenderIp(ip, 1)
	return func() {
		if directory != nil {
			directory.SetInUse(ip, -1)
		}
		self.changeExtenderIp(ip, -1)
	}
}

// Adjusts the live connection count of one extender address. The change
// counter is bumped, inside the same locked scope, only when the published set
// actually changed, so a second connection through an address that is already
// carrying one wakes nobody.
func (self *PlatformTransport) changeExtenderIp(ip netip.Addr, delta int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	count := self.extenderIpCounts[ip] + delta
	changed := false
	if count <= 0 {
		if _, ok := self.extenderIpCounts[ip]; ok {
			delete(self.extenderIpCounts, ip)
			changed = true
		}
	} else {
		if _, ok := self.extenderIpCounts[ip]; !ok {
			changed = true
		}
		self.extenderIpCounts[ip] = count
	}
	if changed {
		self.extenderIpsMonitor.Update(func(count uint64) uint64 {
			return count + 1
		})
	}
}

// ReceiveStats returns a lock-free lifetime snapshot for this transport. It
// includes all reconnect generations and every mode runner owned by Auto.
func (self *PlatformTransport) ReceiveStats() PlatformTransportReceiveStatsSnapshot {
	return self.receiveStats.Snapshot()
}

// DatagramStats returns lifetime candidate-carrier counters across every H3
// mode and reconnect generation owned by this transport.
func (self *PlatformTransport) DatagramStats() H3DatagramStatsSnapshot {
	return self.h3DatagramStats.Snapshot()
}

// Splitting hybrid receive-lane metadata must not duplicate the payload queue.
// DATAGRAM retains the historical bounded queue while the reliable stream uses
// an unbuffered route and may retain only its one already-read frame.
func platformH3ReceiveRouteBufferSizes(
	transportBufferSize int,
	useH3Datagrams bool,
) (reliable int, unreliable int) {
	if useH3Datagrams {
		return 0, transportBufferSize
	}
	return transportBufferSize, 0
}

// offerReceive transfers one complete carrier message to a lane-specific
// Client route. Dropping after a reliable WebSocket, QUIC-stream, or other
// stream read manufactures a Transfer hole and defeats the carrier's own
// backpressure. A reliable reader therefore retains exactly its already-read
// message until route capacity or cancellation. False means the connection
// generation ended and its reader should exit.
//
// The DATAGRAM reader of an H3 connection waits the same way, an argued
// exception to the zero-wait rule for datagram lanes (CODESTYLE.md). quic-go's
// packet loop is the carrier reader there: it offers each DATAGRAM to the
// connection's receive queue without waiting and drops the newest when that is
// full, so nothing in QUIC waits for this reader. That queue is bounded, at 32
// DATAGRAMs of at most one packet, 46,464 bytes, for a memory target up to 32
// MiB, and at 128 and 185,856 above and without one, and the connection's claim
// holds it (platformH3Ledger). What it drops counts as this lane's queue drop
// (runH3). This reader is the one worker behind it, for the one DATAGRAM lane of
// one connection. What it reads, QUIC has already received and acknowledged, so
// a drop here slows no sender and saves no memory the claim does not hold. It
// only loses the message: a user's UDP packets are sent with no ack, so nothing
// sends them again, and a burst was cut to the route's depth, 4 on a budgeted
// client, while the queue behind it had room. The reader holds only the message
// it has already read, and its wait ends with the connection. H3 over DNS, a
// lane of unknown reliability and every other datagram lane keep the zero-wait
// refusal.
func (self *PlatformTransport) offerReceive(
	done <-chan struct{},
	mode TransportMode,
	reliability CarrierReliability,
	receive chan<- []byte,
	message []byte,
	retained ...*platformH1RetainedLane,
) (open bool, delivered bool) {
	if len(retained) != 0 && retained[0] != nil {
		delivered = self.offerH1Retained(done, receive, message, retained[0], false)
		return delivered, delivered
	}
	switch tryOfferPooledReceive(done, receive, message) {
	case pooledReceiveOfferDelivered:
		return true, true
	case pooledReceiveOfferFull:
		if reliability == CarrierReliabilityReliable ||
			mode == TransportModeH3 && reliability == CarrierReliabilityUnreliable {
			self.receiveStats.recordQueueBackpressure(mode, len(message))
			select {
			case <-done:
				MessagePoolReturn(message)
				return false, false
			case receive <- message:
				return true, true
			}
		}
		self.receiveStats.recordQueueDrop(mode, len(message))
		MessagePoolReturn(message)
		return true, false
	default:
		MessagePoolReturn(message)
		return false, false
	}
}

// Hands one speed-test or latency echo to the H1 writer. The H1 reader is the
// dedicated reader of one reliable lane, so under the reliable-carrier
// backpressure contract (CODESTYLE.md) it may retain this one already-read
// message until the fixed queue has room or the generation ends; TCP then
// holds the platform to the rate this client can echo. Refusal is not a
// recoverable boundary here: an echo has no Transfer acknowledgement above it,
// so skipping one desynchronizes the speed-test mode and the platform's exact
// byte count, and closing the generation instead killed healthy connections
// whenever a speed test met an uplink slower than the downlink. Every writer
// path is deadline-bounded, so a stuck writer still ends the generation. Each
// wait counts as H1 control backpressure. Takes the echo: false means the
// generation ended and the echo went back to the pool.
func (self *PlatformTransport) offerH1Control(
	done <-chan struct{},
	controlSend chan<- []byte,
	message []byte,
) bool {
	if self.h1RetainedBudget != nil {
		return self.offerH1Retained(done, controlSend, message, &self.h1RetainedBudget.control, true)
	}
	switch tryOfferPooledReceive(done, controlSend, message) {
	case pooledReceiveOfferDelivered:
		return true
	case pooledReceiveOfferFull:
		self.receiveStats.recordH1ControlBackpressure(len(message))
		select {
		case <-done:
			MessagePoolReturn(message)
			return false
		case controlSend <- message:
			return true
		}
	default:
		MessagePoolReturn(message)
		return false
	}
}

func (self *PlatformTransport) setRegistered(registered bool) {
	if registered {
		self.everRegistered.Store(true)
		self.registeredCount.Add(1)
		self.clientStrategy.addPlatformConnection(1)
	} else {
		self.registeredCount.Add(-1)
		self.clientStrategy.addPlatformConnection(-1)
	}
	self.connectedMonitor.NotifyAll()
}

func NewPlatformTransportWithDefaults(
	ctx context.Context,
	clientStrategy *ClientStrategy,
	routeManager *RouteManager,
	platformUrl string,
	auth *ClientAuth,
) *PlatformTransport {
	return NewPlatformTransport(
		ctx,
		clientStrategy,
		routeManager,
		platformUrl,
		auth,
		DefaultPlatformTransportSettings(),
	)
}

func NewPlatformTransport(
	ctx context.Context,
	clientStrategy *ClientStrategy,
	routeManager *RouteManager,
	platformUrl string,
	auth *ClientAuth,
	settings *PlatformTransportSettings,
) *PlatformTransport {
	return NewPlatformTransportWithTargetMode(
		ctx,
		clientStrategy,
		routeManager,
		platformUrl,
		auth,
		TransportModeAuto,
		settings,
	)
}

func NewPlatformTransportWithTargetMode(
	ctx context.Context,
	clientStrategy *ClientStrategy,
	routeManager *RouteManager,
	platformUrl string,
	auth *ClientAuth,
	targetMode TransportMode,
	settings *PlatformTransportSettings,
) *PlatformTransport {
	cancelCtx, cancel := context.WithCancel(ctx)
	log := loggerOrDefault(settings.Log)
	// propagate so a transport-level logger covers the framer. Copy instead
	// of writing through the caller's settings: the caller may share the
	// framer settings with concurrently running framers (racing this write).
	framerSettings := settings.FramerSettings
	if framerSettings != nil && framerSettings.Log == nil {
		copied := *framerSettings
		copied.Log = log
		framerSettings = &copied
	}
	receiveStats := settings.ReceiveStats
	if receiveStats == nil {
		receiveStats = &PlatformTransportReceiveStats{}
	}
	h3DatagramSettings := settings.H3DatagramSettings
	if h3DatagramSettings == nil {
		h3DatagramSettings = DefaultH3DatagramSettings()
	}
	if err := h3DatagramSettings.Validate(); err != nil {
		panic(err)
	}
	h3DatagramStats := settings.H3DatagramStats
	if h3DatagramStats == nil {
		h3DatagramStats = &H3DatagramStats{}
	}
	transport := &PlatformTransport{
		ctx:    cancelCtx,
		cancel: cancel,
		log:    log,
		done:   make(chan struct{}),
		// cancel: func() {
		// 	select {
		// 	case <- ctx.Done():
		// 	default:
		// 		debug.PrintStack()
		// 		cancel()
		// 	}
		// },
		clientStrategy:     clientStrategy,
		routeManager:       routeManager,
		platformUrl:        platformUrl,
		auth:               cloneClientAuth(auth),
		settings:           settings,
		receiveStats:       receiveStats,
		framerSettings:     framerSettings,
		h3DatagramSettings: h3DatagramSettings,
		h3DatagramStats:    h3DatagramStats,
		h3DatagramReassemblyBudget: NewH3DatagramReassemblyBudget(
			h3DatagramSettings.ProcessReassemblyByteCount,
		),
		availableModeMonitor: NewMonitor(),
		availableModes:       map[TransportMode]bool{},
		modePreferences:      normalizeTransportModePreferences(settings.ModePreferences),
		targetMode:           targetMode,
		mode:                 NewMonitorValue(TransportModeNone),
		connectedMonitor:     NewMonitor(),
		kickMonitor:          NewMonitor(),
		h1Progress:           newH1DialProgress(),
		extenderIpCounts:     map[netip.Addr]int{},
		extenderIpsMonitor:   settings.ExtenderIpsMonitor,
		pingOffset:           wakeupOffset(settings.PingJitter),
	}
	if transport.extenderIpsMonitor == nil {
		transport.extenderIpsMonitor = NewMonitorValue[uint64](0)
	}
	transport.clientLimitBackoff = settings.ClientLimitBackoff
	if transport.clientLimitBackoff == nil {
		transport.clientLimitBackoff = NewClientLimitBackoff()
	}
	transport.credentialRefusalHold = settings.credentialRefusalHold
	if transport.credentialRefusalHold == nil {
		transport.credentialRefusalHold = newCredentialRefusalHold()
	}
	// a change of State, for the connect watchers
	transport.runnerPhases = newPlatformRunnerPhases(func() {
		transport.connectedMonitor.NotifyAll()
	})
	transport.residentMoveTracker = settings.ResidentMoveTracker
	if transport.residentMoveTracker == nil {
		transport.residentMoveTracker = NewResidentMoveTracker()
	}
	transport.residentMoveDial = settings.ResidentMoveDial
	transport.ipFamily = normalizeIpFamily(settings.IpFamily)
	transport.enabled.Store(!settings.StartDisabled)
	transport.held = NewMonitorValue(settings.StartDisabled)
	pinnedReconnectMaxTimeout := settings.PinnedReconnectMaxTimeout
	if pinnedReconnectMaxTimeout <= 0 {
		pinnedReconnectMaxTimeout = 5 * time.Minute
	}
	transport.pinnedBackoff = newPinnedDialBackoff(settings.ReconnectTimeout, pinnedReconnectMaxTimeout)
	reconnectMaxTimeout := settings.ReconnectMaxTimeout
	if reconnectMaxTimeout <= 0 {
		reconnectMaxTimeout = 60 * time.Second
	}
	transport.failBackoff = newDialFailureBackoff(settings.ReconnectTimeout, reconnectMaxTimeout)
	transport.h3FailBackoffs = newH3FailBackoffs(settings.ReconnectTimeout, reconnectMaxTimeout)
	if transport.pinned() {
		transport.routeHold = newPinnedRouteHold(settings.PinnedNoRouteHoldTimeout, settings.PinnedNoRouteHoldMaxTimeout)
	}
	if transport.ipFamily == 6 {
		// the dns pump host publishes no AAAA record: the mode cannot work
		// over a v6 pin, so it is not offered rather than left to fail
		delete(transport.modePreferences, TransportModeH3DnsPump)
		if targetMode == TransportModeH3DnsPump {
			log.Infof("[t]h3dnspump is not available over ipv6; using h3dns\n")
			targetMode = TransportModeH3Dns
			transport.targetMode = targetMode
		}
	}
	if clientStrategy != nil && clientStrategy.ConnectSettings().ProxySettings != nil &&
		clientStrategy.H3ExtenderConfig() == nil {
		// a socks proxy carries no udp: an h3 mode would resolve the platform
		// host on this host and open a socket of this host's, or of an
		// endpoint factory, after a lookup outside the proxy; so no h3 mode is
		// offered, and h1 carries the transport through the proxy. An
		// extender-only strategy keeps h3: the extender resolves the name
		// (net_proxy_packet_path.go)
		for _, h3Mode := range []TransportMode{TransportModeH3, TransportModeH3Dns, TransportModeH3DnsPump} {
			delete(transport.modePreferences, h3Mode)
		}
		if len(transport.modePreferences) == 0 {
			transport.modePreferences[TransportModeH1] = DefaultTransportModePreferences()[TransportModeH1]
		}
		switch targetMode {
		case TransportModeH3, TransportModeH3Dns, TransportModeH3DnsPump:
			log.Infof("[t]%s is not available through a proxy; using h1\n", targetMode)
			targetMode = TransportModeH1
			transport.targetMode = targetMode
		}
	}
	if clientStrategy.WebSocketCarrier() != nil {
		// C4: only h1 rides a carrier, which opens the platform's WebSocket
		// for a browser that can dial nothing else (transport_carrier_ws_auth.go)
		transport.modePreferences = map[TransportMode]int{
			TransportModeH1: DefaultTransportModePreferences()[TransportModeH1],
		}
		targetMode = TransportModeH1
		transport.targetMode = targetMode
	}
	transport.h3Gate = newPlatformH3Gate(transport)
	h1Enabled := targetMode == TransportModeH1 ||
		(targetMode == TransportModeAuto &&
			transport.modePreference(TransportModeH1) != modePreferenceNone)
	if h1Enabled {
		transport.h1RetainedBudget = newPlatformH1RetainedBudget(settings)
	}
	h3Enabled := targetMode == TransportModeH3 || targetMode == TransportModeH3Dns ||
		targetMode == TransportModeH3DnsPump ||
		(targetMode == TransportModeAuto &&
			(transport.modePreference(TransportModeH3) != modePreferenceNone ||
				transport.modePreference(TransportModeH3Dns) != modePreferenceNone ||
				transport.modePreference(TransportModeH3DnsPump) != modePreferenceNone))
	if isH3TransportMode(targetMode) && settings.PlatformTransportBudget != nil &&
		0 <= settings.H3BudgetFallbackTimeout {
		// The h1 fallback ranks below the target, so the target stands down
		// for nothing and h1 drains once the target carries traffic. Only
		// these two run; the other offered modes stay offered, behind both.
		preferences := map[TransportMode]int{
			targetMode:      1,
			TransportModeH1: 2,
		}
		for mode, preference := range transport.modePreferences {
			if mode != targetMode && mode != TransportModeH1 {
				preferences[mode] = 2 + preference
			}
		}
		transport.modePreferences = preferences
		transport.h1RetainedBudget = newPlatformH1RetainedBudget(settings)
		transport.h3BudgetFallback = newPlatformH3BudgetFallback(transport, settings.H3BudgetFallbackTimeout)
	}
	if preparation := settings.h1Preparation; preparation != nil {
		if targetMode == TransportModeH1 && !transport.pinned() && settings.EnableH1Plus && settings.V2H1Auth &&
			clientStrategy.WebSocketCarrier() == nil {
			transport.preparedH1, transport.h1BudgetReservation = preparation.transfer(cancelCtx, clientStrategy, settings)
		} else {
			preparation.cancel()
		}
	}
	if settings.PlatformTransportBudget != nil {
		if h1Enabled && transport.h1BudgetReservation == nil {
			transport.h1BudgetReservation = settings.PlatformTransportBudget.registerWithPriorityDeferred(
				platformTransportBudgetH1,
				transport.h1BudgetByteCount(),
				true,
				settings.PlatformTransportBudgetPriority,
				transport.claimsH1OnceConnected(),
			)
		}
		// registered now, acquired once the transport is first released
		transport.h1ClaimDeferred.Store(
			transport.h1BudgetReservation != nil && settings.StartDisabled && !settings.AcquireH1ClaimWhileDisabled,
		)
		if h3Enabled {
			nestedByteCount := transport.h3NestedMemoryByteCount()
			if 0 < nestedByteCount {
				transport.h3NestedBudget = NewPlatformTransportBudget(nestedByteCount, 0)
			}
			h3BudgetClass := platformTransportBudgetH3Explicit
			if targetMode == TransportModeAuto {
				h3BudgetClass = platformTransportBudgetH3Auto
			}
			// With the fallback, the explicit claim contends only from its
			// runner's admission (platformH3BudgetFallback.acquire), so a
			// transport that starts held takes no precedence it cannot use.
			transport.h3BudgetReservation = settings.PlatformTransportBudget.registerWithPriorityDeferred(
				h3BudgetClass,
				transport.h3BudgetByteCount()+nestedByteCount,
				!h1Enabled,
				settings.PlatformTransportBudgetPriority,
				transport.h3BudgetFallback != nil,
			)
			if targetMode == TransportModeAuto {
				transport.h1BudgetReservation.setTransportLease(transport.h3BudgetReservation)
			}
		}
	}
	// a host network path change kicks the live connection so the re-dial
	// happens now instead of after a ping/write timeout notices the dead path.
	// unsubscribe rides the run loop exit (ctx cancel), not just Close — most
	// owners tear transports down by canceling the client ctx.
	transport.unsubNetworkChange = AddNetworkChangeListener(transport.networkChanged)
	// turning always use extenders on re-dials the live connection now, so a
	// direct one does not outlive the change (E9); it rides the run loop exit
	// and Close, as the network change does
	transport.unsubAlwaysUseExtenders = func() {}
	if clientStrategy != nil {
		transport.unsubAlwaysUseExtenders = clientStrategy.addAlwaysUseExtendersListener(transport.Kick)
	}
	// closes when a pinned transport's family hold watcher has returned; nil
	// for a family-agnostic transport, which runs none
	var familyHoldWatcherDone chan struct{}
	if transport.pinned() {
		// the initial hold is in place before any runner can dial, so a
		// pinned transport on a device without its family never dials once
		transport.refreshFamilyHold()
		familyHoldWatcherDone = make(chan struct{})
		go HandleError(func() {
			defer close(familyHoldWatcherDone)
			transport.runFamilyHoldWatcher()
		}, cancel)
	}
	start := func() {
		go HandleError(func() {
			defer close(transport.done)
			defer transport.unsubNetworkChange()
			// The watcher is one of the transport's workers, so done waits for it
			// as for the mode runners. run cancels the transport before it
			// returns, which ends the watcher's wait, and the join is deferred so
			// a panic in run still makes it. It comes after run's own joins, so a
			// watcher still in an interface read holds back no budget that run
			// releases. The watcher waits for nothing of the close (see
			// runFamilyHoldWatcher), so this join can never be its own.
			defer func() {
				if familyHoldWatcherDone == nil {
					return
				}
				if transport.settings.familyHoldWatcherJoinForTest != nil {
					transport.settings.familyHoldWatcherJoinForTest()
				}
				<-familyHoldWatcherDone
			}()
			defer transport.unsubAlwaysUseExtenders()
			transport.run()
		}, cancel)
	}
	if transport.h1ClaimDeferred.Load() || transport.claimsH1OnceConnected() {
		// the claim waits for the transport's first release, in run, or for a connection
		start()
	} else {
		// a carrier past the budget's claims waits for its h1 claim with no
		// goroutine: its goroutines start once the claim is admitted, or once
		// the transport closes first (whenAdmitted), and run's Acquire
		// returns at once
		transport.h1BudgetReservation.whenAdmitted(cancelCtx, start)
	}
	return transport
}

// cloneClientAuth transfers a caller-owned auth value into transport ownership.
// PlatformTransport historically requires non-nil auth and intentionally keeps
// that fail-fast contract.
func cloneClientAuth(auth *ClientAuth) *ClientAuth {
	cloned := *auth
	return &cloned
}

// authSnapshot returns one coherent auth generation for a connection attempt.
func (self *PlatformTransport) authSnapshot() ClientAuth {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return *self.auth
}

// SetAuth installs an immutable snapshot for future connections. An existing
// authenticated connection keeps its generation until it reconnects. A
// different credential ends the hold on a refused one
// (transport_credential_refusal.go).
func (self *PlatformTransport) SetAuth(auth *ClientAuth) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		self.auth = cloneClientAuth(auth)
	}()
	if self.credentialRefusalHold != nil {
		self.credentialRefusalHold.release(auth.ByJwt)
	}
}

// setModeAvailable records whether a mode has a live connection, waking the
// election loop (`run`) when that changes. The notify is issued in the same
// locked scope as the mutation, and only on an actual change: an unconditional
// notify would wake the loop on every reconnect churn for no new decision.
func (self *PlatformTransport) setModeAvailable(mode TransportMode, available bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	if self.availableModes[mode] == available {
		return
	}
	self.availableModes[mode] = available
	if isH3TransportMode(mode) {
		// before the change shows, so that no h1 claim takes the lease of an h3
		// that is known to be connected
		self.h3BudgetReservation.setModeConnected(available)
	}
	self.availableModeMonitor.NotifyAll()
}

func (self *PlatformTransport) modesAvailable() (map[TransportMode]bool, chan struct{}) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()

	return maps.Clone(self.availableModes), self.availableModeMonitor.NotifyChannel()
}

// setActiveMode publishes the elected mode. It notifies the mode gates and the
// inactive-drain watchdogs — but deliberately not the election loop, which is
// the caller: watching what it writes would wake it in a cycle.
func (self *PlatformTransport) setActiveMode(mode TransportMode) {
	self.mode.Set(mode)
}

func (self *PlatformTransport) activeMode() (TransportMode, chan struct{}) {
	return self.mode.Get()
}

// transportModePreferences ranks the default real transport modes. LOWER IS BETTER (see
// isBetterMode). TransportModeNone is deliberately NOT a key: modePreference
// ranks it, and any unknown mode, worse than every real mode. Leaving it out of
// the table and reading the map directly scored it 0 — better than everything —
// which is why no mode gate ever parked and the election could not distinguish
// "no transport" from "the best transport".
//
// Four strict production tiers: H1, direct H3, H3-over-DNS, then DNS-pump.
// Custom policies may still tie modes; the election is sticky among equals.
//
// This table previously had the tiers inverted — it made h3dnspump the most
// preferred mode — contradicting the mode constants, which are declared "in
// order of increasing preference". Nothing enforced the ordering then (the mode
// was never elected at all), so the inversion was inert; the gates enforce it now.
var transportModePreferences = DefaultTransportModePreferences()

// modePreferenceNone ranks TransportModeNone — the absence of a transport — and
// any mode missing from the table as worse than every real mode.
const modePreferenceNone = math.MaxInt

func modePreference(mode TransportMode) int {
	if preference, ok := transportModePreferences[mode]; ok {
		return preference
	}
	return modePreferenceNone
}

func (self *PlatformTransport) modePreference(mode TransportMode) int {
	preferences := self.modePreferences
	if preferences == nil {
		preferences = transportModePreferences
	}
	if preference, ok := preferences[mode]; ok {
		return preference
	}
	return modePreferenceNone
}

func (self *PlatformTransport) orderedModes() []TransportMode {
	preferences := self.modePreferences
	if preferences == nil {
		preferences = transportModePreferences
	}
	orderedModes := slices.Collect(maps.Keys(preferences))
	slices.SortFunc(orderedModes, func(a TransportMode, b TransportMode) int {
		preferenceA := self.modePreference(a)
		preferenceB := self.modePreference(b)
		if preferenceA < preferenceB {
			return -1
		} else if preferenceB < preferenceA {
			return 1
		}
		return strings.Compare(string(a), string(b))
	})
	return orderedModes
}

// modeInitialDelay returns one ModeInitialDelay per distinct preference tier,
// not per numeric gap. Custom priorities 10 and 100 therefore remain a one-step
// fallback rather than accidentally waiting 90 intervals.
func (self *PlatformTransport) modeInitialDelay(mode TransportMode) time.Duration {
	priority := self.modePreference(mode)
	if priority == modePreferenceNone {
		return 0
	}
	preferences := self.modePreferences
	if preferences == nil {
		preferences = transportModePreferences
	}
	tiers := []int{}
	for _, candidatePriority := range preferences {
		if !slices.Contains(tiers, candidatePriority) {
			tiers = append(tiers, candidatePriority)
		}
	}
	slices.Sort(tiers)
	return time.Duration(slices.Index(tiers, priority)) * self.settings.ModeInitialDelay
}

func (self *PlatformTransport) runMode(mode TransportMode, initialDelay time.Duration) {
	switch mode {
	case TransportModeH1:
		self.runH1(self.ctx, initialDelay, self.h1BudgetReservation)
	case TransportModeH3:
		self.runH3(self.ctx, TransportModeH3, initialDelay, 1)
	case TransportModeH3Dns:
		self.runH3(self.ctx, TransportModeH3Dns, initialDelay, self.settings.PtDnsSlowMultiple)
	case TransportModeH3DnsPump:
		self.runH3(self.ctx, TransportModeH3DnsPump, initialDelay, self.settings.PtDnsSlowMultiple)
	}
}

func (self *PlatformTransport) runH3Mode(
	ctx context.Context,
	mode TransportMode,
	initialDelay time.Duration,
) {
	if self.settings.runH3ModeForTest != nil {
		self.settings.runH3ModeForTest(ctx, mode, initialDelay)
		return
	}
	switch mode {
	case TransportModeH3:
		self.runH3(ctx, TransportModeH3, initialDelay, 1)
	case TransportModeH3Dns:
		self.runH3(ctx, TransportModeH3Dns, initialDelay, self.settings.PtDnsSlowMultiple)
	case TransportModeH3DnsPump:
		self.runH3(ctx, TransportModeH3DnsPump, initialDelay, self.settings.PtDnsSlowMultiple)
	}
}

func isH3TransportMode(mode TransportMode) bool {
	switch mode {
	case TransportModeH3, TransportModeH3Dns, TransportModeH3DnsPump:
		return true
	default:
		return false
	}
}

// Whether the mode is a dns carrier, whose packets the dns translation carries.
func isDnsTransportMode(mode TransportMode) bool {
	return mode == TransportModeH3Dns || mode == TransportModeH3DnsPump
}

// startH3ModeGroup runs the H3 modes as one group under the H3 budget lease,
// stopping and restarting them on a preemption or a hold. Each pass joins the
// runners it started before it yields the lease or returns, in a deferred join
// that a panic still makes. The runners wait for nothing of the group, so the
// join is never their own.
//
// A runner that returns while its group goes on cancels the transport, by its
// own fail-closed cancel or by its recovery's, so the context ends whenever
// they all have.
func (self *PlatformTransport) startH3ModeGroup(modes []TransportMode, auto bool) {
	if len(modes) == 0 {
		return
	}
	self.startModeRunner(func() {
		reservation := self.h3BudgetReservation
		if reservation != nil {
			defer reservation.Release()
		}
		// an explicit target that the budget cannot admit carries on h1
		// meanwhile; Auto runs its own h1 beside its optional lease
		var fallback *platformH3BudgetFallback
		if !auto {
			fallback = self.h3BudgetFallback
		}
		// on a network whose QUIC handshakes of every mode's every path go
		// unanswered, an Auto group holds no optional lease either: it waits
		// for a probe to come due, an answer or a network change, and the lease
		// stays with the budget, which the tcp and extender carriers dial with
		// (quic_unanswered_hold.go)
		quicYields := auto && reservation != nil
		// an Auto group holds its optional lease only while one of its modes
		// would dial: while every mode stands down for a better active mode,
		// the lease stays with the budget (HoldAutoH3LeaseWhileStoodDown)
		standDownYields := auto && reservation != nil && !self.settings.HoldAutoH3LeaseWhileStoodDown
		for self.ctx.Err() == nil {
			// a held transport neither dials nor holds an optional lease
			if !self.waitDialAdmission(self.ctx) {
				return
			}
			if quicYields {
				switch self.waitQuicHoldModes(self.ctx, modes) {
				case dialWaitClosed:
					return
				case dialWaitHeld, dialWaitKicked:
					// admission runs again
					continue
				}
			}
			if standDownYields && !self.waitH3ModesWouldDial(self.ctx, modes) {
				return
			}
			if reservation != nil && fallback != nil {
				admitted, parked := fallback.acquire(self.ctx, reservation)
				if parked {
					continue
				}
				if !admitted {
					return
				}
			} else if reservation != nil && !reservation.Acquire(self.ctx) {
				return
			}

			preempted, heldNow, stoodDown := func() (preempted bool, heldNow bool, stoodDown bool) {
				groupCtx, cancelGroup := context.WithCancel(self.ctx)
				if self.h3NestedBudget != nil {
					groupCtx = context.WithValue(groupCtx, platformTransportNestedBudgetContextKey{}, self.h3NestedBudget)
				}
				// groupDone closes when the last runner returns: a count of the
				// runners still running, not a goroutine parked on the wait group
				// for the group's life. The wait group joins them below.
				var waitGroup sync.WaitGroup
				defer func() {
					cancelGroup()
					waitGroup.Wait()
				}()
				var runningCount atomic.Int64
				runningCount.Store(int64(len(modes)))
				groupDone := make(chan struct{})
				for _, mode := range modes {
					mode := mode
					initialDelay := time.Duration(0)
					if auto {
						initialDelay = self.modeInitialDelay(mode)
					}
					waitGroup.Add(1)
					go HandleError(func() {
						defer func() {
							waitGroup.Done()
							if runningCount.Add(-1) == 0 {
								close(groupDone)
							}
						}()
						self.runH3Mode(groupCtx, mode, initialDelay)
						// A carrier runner is normally process-lifetime. Preserve the old
						// fail-closed behavior for an unexpected return, but not for an
						// intentional budget preemption of this H3 group.
						if groupCtx.Err() == nil {
							self.cancel()
						}
					}, self.cancel)
				}

				var preempt <-chan struct{}
				if reservation != nil {
					preempt = reservation.PreemptNotify()
				}
				// a hold (the owner disabled the transport, or a pinned family
				// went away) stops the runners and yields the optional lease
				// exactly like a preemption, so a parked transport retains no H3
				// working set. The runners restart when the hold lifts.
				held, holdNotify := self.heldNotify()
				if held {
					closed := make(chan struct{})
					close(closed)
					holdNotify = closed
				}
				// the QUIC hold coming to refuse every path of every mode stops the
				// runners and yields the lease as a hold does
				var quicHeld <-chan struct{}
				if quicYields {
					quicHeld = self.quicHeldModes(groupCtx, modes)
				}
				if self.settings.h3ModeGroupWaitForTest != nil {
					self.settings.h3ModeGroupWaitForTest()
				}
				// an Auto group's lease is any h1 claim's once it had its turn and
				// did not connect (platform_transport_budget_h3_lease.go)
				var leaseTurn uint64
				var leaseTurnEnd <-chan time.Time
				for {
					var connectedNotify chan struct{}
					if auto && reservation != nil {
						// before the lease's turn, which changes first
						_, connectedNotify = self.modesAvailable()
						if turn, running := reservation.currentLeaseTurn(); !running {
							leaseTurnEnd = nil
						} else if leaseTurnEnd == nil || turn != leaseTurn {
							leaseTurn = turn
							leaseTurnEnd = time.After(self.settings.AutoH3LeaseTurnTimeout)
						}
					}
					// every mode standing down for a better active mode, with no
					// connection left to drain, stops the runners and yields the
					// lease as a hold does; a mode that would dial again acquires
					// it again
					var modeNotify chan struct{}
					var availableNotify chan struct{}
					if standDownYields {
						var standDown bool
						standDown, modeNotify, availableNotify = self.h3ModesStoodDown(modes)
						if standDown {
							return false, false, true
						}
					}
					select {
					case <-self.ctx.Done():
						return false, false, false
					case <-groupDone:
						return false, false, false
					case <-preempt:
						return true, false, false
					case <-holdNotify:
						return false, true, false
					case <-quicHeld:
						return false, true, false
					case <-modeNotify:
					case <-availableNotify:
					case <-connectedNotify:
					case <-leaseTurnEnd:
						reservation.endLeaseTurn(leaseTurn)
					}
				}
			}()
			if self.ctx.Err() != nil || (!preempted && !heldNow && !stoodDown) {
				return
			}
			// Routes and sockets are gone before the accounting lease is
			// yielded. The pending reservation will reacquire when the higher-
			// precedence claimant leaves, when the hold lifts, or when a mode
			// no longer stands down. An explicit H3 claim cannot yield and
			// simply stays acquired across a hold.
			if reservation != nil {
				yielded := reservation.Yield()
				if preempted && !yielded {
					return
				}
			}
		}
	})
}

// electAvailableMode is the pure Auto transition decision. Keeping the
// decision separate from runner startup and notifications gives policy
// transitions one deterministic module: retain an available current mode
// unless a strictly higher-priority mode is available, otherwise fall back to
// the best live mode (or None). Equal custom priorities remain sticky.
func (self *PlatformTransport) electAvailableMode(
	activeMode TransportMode,
	available map[TransportMode]bool,
) TransportMode {
	bestMode := TransportModeNone
	for _, mode := range self.orderedModes() {
		if available[mode] {
			bestMode = mode
			break
		}
	}
	if !available[activeMode] || self.isBetterMode(bestMode, activeMode) {
		return bestMode
	}
	return activeMode
}

// runModeElection owns Auto promotion/fallback. setModeAvailable notifies this
// loop; setActiveMode intentionally notifies only carrier gates so the loop
// cannot wake itself and spin.
func (self *PlatformTransport) runModeElection(ctx context.Context) {
	for {
		available, notify := self.modesAvailable()
		self.setActiveMode(self.electAvailableMode(self.mode.Value(), available))
		select {
		case <-notify:
		case <-ctx.Done():
			return
		}
	}
}

func (self *PlatformTransport) run() {
	defer func() {
		self.cancel()
		self.runWaitGroup.Wait()
		if retained := self.h1RetainedBudget; retained != nil {
			retained.receive.waitReleased()
		}
		// Keep H1 admission until every mode has closed its native graph.
		// A separate later defer would release it before this join.
		if self.preparedH1 != nil {
			self.preparedH1.closeAndWait()
		}
		self.h1BudgetReservation.Release()
		// H3 may never start when required H1 admission is canceled.
		self.h3BudgetReservation.Release()
	}()
	if self.h1BudgetReservation != nil {
		if self.h1ClaimDeferred.Load() {
			if !self.waitFirstRelease(self.ctx) {
				return
			}
			self.h1ClaimDeferred.Store(false)
		}
		if !self.claimsH1OnceConnected() && !self.h1BudgetReservation.Acquire(self.ctx) {
			return
		}
	}

	switch self.targetMode {
	case TransportModeAuto:
		h3Modes := []TransportMode{}
		for _, mode := range self.orderedModes() {
			mode := mode
			if isH3TransportMode(mode) && self.h3BudgetReservation != nil {
				h3Modes = append(h3Modes, mode)
				continue
			}
			initialDelay := self.modeInitialDelay(mode)
			self.startModeRunner(func() {
				self.runMode(mode, initialDelay)
			})
		}
		self.startH3ModeGroup(h3Modes, true)
	case TransportModeH3, TransportModeH1, TransportModeH3Dns, TransportModeH3DnsPump:
		if isH3TransportMode(self.targetMode) && self.h3BudgetReservation != nil {
			self.startH3ModeGroup([]TransportMode{self.targetMode}, false)
		} else {
			self.startModeRunner(func() {
				self.runMode(self.targetMode, 0)
			})
		}
	}

	self.runModeElection(self.ctx)
}

// Waits until the transport is first released to dial: neither its owner nor
// its family holds it. A transport constructed disabled defers its required h1
// claim until then (AcquireH1ClaimWhileDisabled). False means the transport is
// closing.
func (self *PlatformTransport) waitFirstRelease(ctx context.Context) bool {
	for {
		held, notify := self.held.Get()
		if !held {
			return true
		}
		if self.settings.firstReleaseWaitForTest != nil {
			self.settings.firstReleaseWaitForTest()
		}
		select {
		case <-ctx.Done():
			return false
		case <-notify:
		}
	}
}

// Whether every one of the h3 modes stands down for a strictly better active
// mode, and the channel that closes when the active mode changes. An Auto
// group whose modes all stand down dials nothing on its optional lease
// (HoldAutoH3LeaseWhileStoodDown).
func (self *PlatformTransport) h3ModesStandDown(modes []TransportMode) (bool, chan struct{}) {
	activeMode, notify := self.activeMode()
	for _, mode := range modes {
		if !self.isBetterMode(activeMode, mode) {
			return false, notify
		}
	}
	return true, notify
}

// Whether every one of the h3 modes stands down and none of them still has a
// connection: a superseded carrier keeps its connection until the inactive
// drain ends it, and carries what is in flight meanwhile. The channels close
// when the active mode and when the available modes change.
func (self *PlatformTransport) h3ModesStoodDown(modes []TransportMode) (bool, chan struct{}, chan struct{}) {
	available, availableNotify := self.modesAvailable()
	standDown, modeNotify := self.h3ModesStandDown(modes)
	if standDown {
		for _, mode := range modes {
			if available[mode] {
				standDown = false
				break
			}
		}
	}
	return standDown, modeNotify, availableNotify
}

// Waits until one of the h3 modes no longer stands down, so an Auto group
// acquires its optional lease only for a mode that would dial
// (HoldAutoH3LeaseWhileStoodDown). False means the transport is closing.
func (self *PlatformTransport) waitH3ModesWouldDial(ctx context.Context, modes []TransportMode) bool {
	for {
		standDown, notify := self.h3ModesStandDown(modes)
		if !standDown {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-notify:
		}
	}
}

// Starts one owned mode runner. All runners are registered before run can
// reach its cancellation wait, so Wait never races a later Add.
func (self *PlatformTransport) startModeRunner(run func()) {
	self.runWaitGroup.Add(1)
	go HandleError(func() {
		defer self.runWaitGroup.Done()
		run()
	}, self.cancel)
}

// returns true is other is better than current
// isBetterMode reports whether mode is strictly preferred over other. Lower
// preference values are better; TransportModeNone is worse than everything.
func isBetterMode(mode TransportMode, other TransportMode) bool {
	return modePreference(mode) < modePreference(other)
}

func (self *PlatformTransport) isBetterMode(mode TransportMode, other TransportMode) bool {
	return self.modePreference(mode) < self.modePreference(other)
}

// canBeSuperseded reports whether some mode is strictly preferred over mode,
// so that an active mode could supersede it (isBetterMode). The preferences
// are fixed once the constructor returns, and a mode outside them ranks worse
// than every mode in them, so with none preferred over mode, isBetterMode(
// activeMode, mode) is false for every active mode the transport can elect.
func (self *PlatformTransport) canBeSuperseded(mode TransportMode) bool {
	preferences := self.modePreferences
	if preferences == nil {
		preferences = transportModePreferences
	}
	preference := self.modePreference(mode)
	for _, otherPreference := range preferences {
		if otherPreference < preference {
			return true
		}
	}
	return false
}

// standDown reports whether a transport running mode should stand down because a
// strictly better mode is currently active, along with the channel that closes
// when the active mode changes. A transport runs when it is the active mode, or
// when nothing better than it is active — including at startup, where the active
// mode is TransportModeNone (worse than every real mode) precisely so that the
// first transport is admitted and can make itself available.
//
// The gates previously asked isBetterMode(myMode, activeMode) — standing down
// when the transport was BETTER than what was active, exactly backwards. It was
// masked because TransportModeNone scored best, so the predicate was always
// false and no transport ever stood down.
func (self *PlatformTransport) standDown(mode TransportMode) (bool, chan struct{}) {
	activeMode, notify := self.activeMode()
	return self.isBetterMode(activeMode, mode), notify
}

func (self *PlatformTransport) h1MaxMessageByteCount() int64 {
	if 0 < self.settings.H1MaxMessageByteCount {
		return self.settings.H1MaxMessageByteCount
	}
	if self.framerSettings != nil && 0 < self.framerSettings.MaxMessageLen {
		return int64(self.framerSettings.MaxMessageLen)
	}
	return DefaultClientSettings().MinimumMessageLenLimit()
}

func (self *PlatformTransport) h1BudgetByteCount() ByteCount {
	return self.settings.H1MemoryReservationByteCount()
}

// Raw outer tcp/tls has no application routes and retains the base row only.
func (self *PlatformTransport) h1BaseBudgetByteCount() ByteCount {
	if 0 < self.settings.H1BudgetByteCount {
		return self.settings.H1BudgetByteCount
	}
	return MemoryScaledByteCount(kib(512), kib(256))
}

func (self *PlatformTransport) h3BudgetByteCount() ByteCount {
	if 0 < self.settings.H3BudgetByteCount {
		return self.settings.H3BudgetByteCount
	}
	return defaultH3BudgetByteCount()
}

func (self *PlatformTransport) h3SocketReadBufferByteCount() ByteCount {
	if 0 < self.settings.H3SocketReadBufferByteCount {
		return self.settings.H3SocketReadBufferByteCount
	}
	return MemoryScaledByteCount(mib(1), kib(256))
}

func (self *PlatformTransport) h3SocketWriteBufferByteCount() ByteCount {
	if 0 < self.settings.H3SocketWriteBufferByteCount {
		return self.settings.H3SocketWriteBufferByteCount
	}
	return MemoryScaledByteCount(mib(1), kib(256))
}

// Tells a test that an H3 connection installed a stream deadline.
func (self *PlatformTransport) h3StreamDeadlineInstalledForTest(write bool, deadline time.Time) {
	if self.settings.h3StreamDeadlineForTest != nil {
		self.settings.h3StreamDeadlineForTest(write, deadline)
	}
}

// runInactiveDrain bounds a carrier only after a strictly better mode has
// superseded it. A carrier of a mode nothing can supersede (canBeSuperseded)
// starts none: the drain would wait out every active mode change and never
// end the carrier. Control frames and keepalives never reset the quiet interval;
// callers increment the counters only for routed payload. Even continuous
// payload cannot retain the fallback beyond the absolute deadline. Every
// carrier has the same bounds: the slow multiple of the dns carriers is for
// what their own path takes, where a superseded carrier is as slow for the
// messages it goes on taking, which are as many as its successor's.
func (self *PlatformTransport) runInactiveDrain(
	ctx context.Context,
	mode TransportMode,
	readCounter *atomic.Uint64,
	writeCounter *atomic.Uint64,
	cancel context.CancelFunc,
) {
	quietTimeout := self.settings.InactiveDrainTimeout
	if quietTimeout <= 0 {
		quietTimeout = time.Millisecond
	}
	maxTimeout := self.settings.InactiveDrainMaxTimeout
	if maxTimeout <= 0 {
		maxTimeout = 2 * quietTimeout
	}

	var supersededSince time.Time
	var startReadCount uint64
	var startWriteCount uint64
	for {
		activeMode, notify := self.activeMode()
		superseded := self.isBetterMode(activeMode, mode)
		if self.settings.inactiveDrainDecisionForTest != nil {
			self.settings.inactiveDrainDecisionForTest(mode, activeMode, superseded)
		}
		if !superseded {
			supersededSince = time.Time{}
			select {
			case <-ctx.Done():
				return
			case <-notify:
			}
			continue
		}

		if supersededSince.IsZero() {
			supersededSince = time.Now()
			startReadCount = readCounter.Load()
			startWriteCount = writeCounter.Load()
		}
		remaining := maxTimeout - time.Since(supersededSince)
		if remaining <= 0 {
			cancel()
			return
		}
		wait := min(quietTimeout, remaining)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-notify:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			continue
		case <-timer.C:
		}

		if maxTimeout <= time.Since(supersededSince) ||
			(readCounter.Load() == startReadCount && writeCounter.Load() == startWriteCount) {
			cancel()
			return
		}
		startReadCount = readCounter.Load()
		startWriteCount = writeCounter.Load()
	}
}

// Logs a failed dial of one of this transport's modes, throttled at INFO
// across every transport (shouldLogAuthErr) and every attempt at V(1). The
// line names the mode and a pinned transport's family, which a redacted
// bundle cannot read off the dialed addresses, and the causes an exhausted
// strategy retained (httpRequestErrorWithCauses), which its own message does
// not: which leg failed, and why.
func (self *PlatformTransport) logAuthError(clientId Id, mode TransportMode, err error) {
	leg := string(mode)
	if self.pinned() {
		leg = fmt.Sprintf("%s ipv%d", mode, self.ipFamily)
	}
	if ok, suppressed := shouldLogAuthErr(); ok {
		if suppressed > 0 {
			self.log.Infof("[t]auth error %s (%s) = %s (%d suppressed)\n", clientId, leg, httpRequestErrorWithCauses(err), suppressed)
		} else {
			self.log.Infof("[t]auth error %s (%s) = %s\n", clientId, leg, httpRequestErrorWithCauses(err))
		}
	} else if v := self.log.V(1); v.Enabled() {
		// throttled at INFO; -v=1 still shows every attempt
		v.Infof("[t]auth error %s (%s) = %s\n", clientId, leg, httpRequestErrorWithCauses(err))
	}
}

// runH1 carries the transport on h1 until ctx ends. The main runner passes the
// transport's own context; the h1 fallback of an h3 target passes its own,
// which it cancels once the target carries traffic
// (transport_h3_budget_fallback.go). A return while ctx is still live is
// unexpected and closes the transport, as it always has.
//
// h1Claim is the claim the runner holds, nil without a budget. It gives it back
// only to wait for it with its extender carrier's memory
// (transport_h1_carrier_claim.go).
func (self *PlatformTransport) runH1(ctx context.Context, initialTimeout time.Duration, h1Claim *platformTransportBudgetReservation) {
	// connect and update route manager for this transport
	// the claim may stay for a while after the runner, until the client has let go
	// of what it received
	defer h1Claim.park()
	defer func() {
		if ctx.Err() == nil {
			self.cancel()
		}
	}()
	// what the runner does about connecting (transport_refusal_hold.go)
	runner := self.runnerPhases.register()
	defer runner.close()

	if 0 < initialTimeout {
		select {
		case <-ctx.Done():
			return
		case <-time.After(initialTimeout):
		}
	}

	// hadConnection marks the iteration immediately after a connection ran and
	// died: only that first re-dial spreads over ReconnectJitter and takes the
	// reconnect fast path (waitDialPacing); a failed re-dial clears it, so
	// retries fall back to the serialized NextConnectTime pacing. A hold also
	// clears it: a connection the hold closed was not lost, and a dial after a
	// park in admission is a fresh start. afterKick marks a re-dial that a
	// network change asked for (see nextDialTime).
	hadConnection := false
	afterKick := false
	// a compulsory move's replacement tries its target once per carrier
	// (transport_move.go)
	moveTargetAttempted := false
	// C4's carrier, when the strategy has one, opens each connection in place
	// of its dialers, and the connection authenticates in band
	// (transport_carrier_ws_auth.go); nil dials as always
	carrier := self.clientStrategy.WebSocketCarrier()
	authInBand := self.authInBand(carrier)
	carrierWait := &h1CarrierWait{claim: h1Claim, kickGeneration: self.kickGeneration.Load()}
	// the last dial connected, so the next one has the claim before it: a lost
	// connection keeps its place, and one that found no memory waits for it
	claimsFirst := false
	// the last dial found no room for its memory, so the next one waits for it first
	waitsForDialMemory := false

	for {
		// parked until the dial's pacing (transport_refusal_hold.go)
		runner.set(platformRunnerIdle)
		if h1Claim.setDisconnected() {
			carrierWait.placeEndTime = time.Now().Add(self.settings.H1CarrierPlaceTimeout)
		}
		if self.h1DialParked() {
			h1Claim.dropCarrierRoom()
		}
		// stand down while a strictly better mode is active
		func() {
			for {
				standDown, notify := self.standDown(TransportModeH1)
				if !standDown {
					return
				}
				h1Claim.park()
				if self.settings.h1StandDownForTest != nil {
					self.settings.h1StandDownForTest(ctx)
				}
				select {
				case <-ctx.Done():
					return
				case <-notify:
				}
			}
		}()
		// the stand down ends with ctx too, while the better mode may still
		// read active: nothing below parks on ctx before the stand down check
		// sends the loop around again, so without this it would spin
		if ctx.Err() != nil {
			return
		}
		if !hadConnection {
			// a mode that was standing down lets the preferred mode take a
			// new path first; one that was carrying traffic re-dials at once
			if !self.holdAfterKick(ctx, TransportModeH1) {
				return
			}
			if standDown, _ := self.standDown(TransportModeH1); standDown {
				continue
			}
		}
		admitted, parked := self.waitDialAdmissionParked(ctx, runner, h1Claim)
		if !admitted {
			return
		}
		if parked {
			hadConnection = false
		}
		waitGeneration := self.kickGeneration.Load()
		if retained := self.h1RetainedBudget; !claimsFirst && self.claimsH1OnceConnected() && (retained == nil || retained.receive.isReleased()) {
			h1Claim.Yield()
			h1Claim.SetDeferred(true)
		} else {
			switch self.waitH1Claim(ctx, carrierWait) {
			case dialWaitClosed:
				return
			case dialWaitHeld:
				hadConnection = false
				continue
			}
			if self.settings.h1ClaimedForTest != nil {
				self.settings.h1ClaimedForTest()
			}
		}
		// every kick after this point belongs to this iteration: it skips the
		// pre-dial wait, cancels the dial, skips the retry wait, or closes the
		// connection the dial produced (see kickedSince)
		kickGeneration := self.kickGeneration.Load()
		if kickGeneration != waitGeneration {
			// the network changed while the runner waited for its claim
			self.noteKick()
			hadConnection = true
			afterKick = true
		}
		self.startOnNewNetwork(carrierWait, kickGeneration)
		h1Claim.noteDial(self.dialsWithoutExtender())
		if !self.keepH1CarrierRoom(carrierWait) {
			hadConnection = false
			continue
		}
		auth := self.authSnapshot()
		// read after the auth snapshot (transport_client_limit.go)
		clientLimitResetGeneration := self.clientLimitResetGeneration()
		clientId, _ := auth.ClientId()

		reconnect := NewReconnect(self.settings.ReconnectTimeout)
		// the network the dial is made on, on which the connection shows the
		// path hold that h1 carries (transport_h3_path_hold.go)
		pathHoldGeneration := self.h3PathHold().generation()
		// the extender the winning dialer used, zero for a direct dial (K1).
		// Written by the single dial below and read by the connection it
		// produced, both on this goroutine.
		var dialExtenderIp netip.Addr
		// whether a relay (an extender or a VLESS server) carried the winning
		// dial, written and read like dialExtenderIp
		dialRelayed := false
		// DialerInfo.overrideIp of the winning dial, written and read like
		// dialExtenderIp
		var dialOverrideIp netip.Addr
		// the move targets this attempt dials in place of the platform host,
		// nil to resolve it (transport_move.go). Set right before the dial.
		var moveAttempt *platformMoveDialAttempt
		// the delay header rides header auth only, where the first message
		// after the 101 is the switch point, and never a connection that
		// declares provide intent (DELAY.md §6, D3)
		offerTransportDelay := !authInBand && self.settings.TransportDelay.offered() && !auth.ProvideIntent
		connect := func(dialCtx context.Context) (H1MessageConn, error) {
			var ws H1MessageConn
			if carrier != nil {
				// C4: the carrier sets no header, so the auth goes in band
				// below, and dials no move target
				conn, err := dialWebSocketCarrier(dialCtx, carrier, self.platformUrl)
				if err != nil {
					return nil, err
				}
				ws = conn
			} else {
				header := http.Header{}
				if self.settings.V2H1Auth {
					header.Add("Authorization", fmt.Sprintf("Bearer %s", auth.ByJwt))
					header.Add("X-UR-AppVersion", auth.AppVersion)
					header.Set(ClientInfoHeader, auth.ClientInfo.Json())
					header.Set("X-UR-StreamLeaseVersion", "1")
					if self.settings.EnableMove {
						header.Set(HeaderResidentMoveVersion, residentMoveVersionHeader())
					}
					header.Add("X-UR-InstanceId", auth.InstanceId.String())
					header.Add("X-UR-TransportVersion", fmt.Sprintf("%d", TransportVersion))
					self.applyIntentHeader(header)
					applyProvideIntentHeader(header, auth)
					if offerTransportDelay {
						applyTransportDelayH1Offer(header)
					}
				}
				// in either auth generation: the platform reads it from the
				// handshake (transport_egress_proxy.go)
				applyEgressProxyHeader(header, self.clientStrategy)

				conn, dialerInfo, err := self.clientStrategy.H1DialContextWithDialer(
					moveAttempt.withContext(self.dialContext(dialCtx)),
					self.platformUrl,
					header,
					int(self.h1MaxMessageByteCount()),
					self.settings.EnableH1Plus && self.settings.V2H1Auth && self.h1MaxMessageByteCount() <= math.MaxUint16,
					self.settings.H1PlusStats,
				)
				if err != nil {
					return nil, err
				}
				if dialerInfo != nil {
					dialExtenderIp = dialerInfo.ExtenderIp
					dialRelayed = dialerInfo.relay
					dialOverrideIp = dialerInfo.overrideIp
				}
				ws = conn
			}
			ws.SetReadLimit(self.h1MaxMessageByteCount())

			success := false
			defer func() {
				if !success {
					ws.Close()
				}
			}()

			if authInBand {
				authBytes, err := EncodeFrame(&protocol.Auth{
					ByJwt:               auth.ByJwt,
					AppVersion:          auth.AppVersion,
					ClientInfo:          auth.ClientInfo.Json(),
					StreamLeaseVersion:  1,
					InstanceId:          auth.InstanceId.Bytes(),
					IpFamily:            self.authIntent(),
					ProvideIntent:       auth.ProvideIntent,
					ResidentMoveVersion: self.authResidentMoveVersion(carrier),
				}, self.settings.ProtocolVersion)
				if err != nil {
					return nil, err
				}
				defer MessagePoolReturn(authBytes)
				if self.settings.AuthFrameObserver != nil {
					self.settings.AuthFrameObserver(authBytes)
				}

				// the exchange below sees only its deadlines, and a transport
				// that closes would hold the carrier for the rest of them
				stopCancelClose := context.AfterFunc(dialCtx, func() {
					ws.Close()
				})
				defer stopCancelClose()

				if err := ws.SetWriteDeadline(time.Now().Add(self.settings.AuthTimeout)); err != nil {
					return nil, err
				}
				if err := ws.WriteMessage(websocket.BinaryMessage, authBytes); err != nil {
					return nil, err
				}
				if err := ws.SetReadDeadline(time.Now().Add(self.settings.AuthTimeout)); err != nil {
					return nil, err
				}
				if messageType, message, err := ws.ReadMessage(); err != nil {
					return nil, err
				} else {
					// verify the auth echo
					switch messageType {
					case websocket.BinaryMessage:
						if reason, ok := transportCloseReason(message); ok {
							// the platform refused the credential instead of
							// echoing it (transport_credential_refusal.go)
							if cause := validAuthorizationClose(int(reason) + 4000); definitiveAuthorizationClose(cause) {
								return nil, &transportAuthorizationRefusal{cause: cause}
							}
						}
						if !bytes.Equal(authBytes, message) {
							return nil, fmt.Errorf("Auth response error: bad bytes.")
						}
					default:
						return nil, fmt.Errorf("Auth response error.")
					}
				}
				// clear authentication deadlines before publishing the connection
				if err := ws.SetReadDeadline(time.Time{}); err != nil {
					return nil, err
				}
				if err := ws.SetWriteDeadline(time.Time{}); err != nil {
					return nil, err
				}
			}

			success = true
			return ws, nil
		}

		// a transport that was connected and just died first spreads its
		// re-dial over ReconnectJitter, then takes the reconnect fast path
		// (small independent jitter, capped concurrency) instead of the shared
		// serializing staircase; see waitDialPacing. The release frees the
		// fast-path slot as soon as the dial attempt completes, on every exit
		// path. A pinned transport paces itself.
		runner.set(platformRunnerTrying)
		var prepared *replacementH1Socket
		var pacing dialWait
		releaseReconnect := func() {}
		if preparation := self.preparedH1; preparation != nil {
			self.preparedH1 = nil
			if !parked && !afterKick && !hadConnection && kickGeneration == 0 &&
				!self.preparedH1Invalidated.Load() && preparation.current() {
				preparationCtx, cancelPreparation := context.WithCancel(ctx)
				stopPreparation := self.cancelOnKick(kickGeneration, cancelPreparation)
				conn, _ := preparation.take(preparationCtx, preparation.dialer, preparation.address)
				stopPreparation()
				cancelPreparation()
				if conn != nil {
					prepared = &replacementH1Socket{preparation: preparation, transport: self, kick: kickGeneration, conn: conn}
				}
			}
			preparation.closeAndWait()
		}
		if prepared == nil {
			pacing, releaseReconnect, _ = self.waitDialPacing(ctx, hadConnection, afterKick, &kickGeneration)
		} else {
			pacing = dialWaitElapsed
		}
		hadConnection = false
		afterKick = false
		switch pacing {
		case dialWaitClosed:
			return
		case dialWaitHeld:
			// the transport became held while waiting: admission runs again,
			// and the pacing was given back
			continue
		}
		// the dial's memory, from the owner's dial ledger, waiting its turn
		// while the ledger is full (transport_dial_memory.go)
		// or reserved as the dial needs it, unless the ledger had no room for that
		dialMemory, dialMemoryWait := self.lateDialAttemptMemory(TransportModeH1), dialWaitElapsed
		if waitsForDialMemory || prepared != nil {
			dialMemory, dialMemoryWait = self.waitDialAttemptMemory(ctx, TransportModeH1)
		}
		releaseDialMemory := dialMemory.endDial
		if dialMemoryWait != dialWaitElapsed {
			releaseReconnect()
			if prepared != nil {
				prepared.close()
			}
			if dialMemoryWait == dialWaitClosed {
				return
			}
			continue
		}
		if self.kicked(kickGeneration) {
			// a kick during the wait: the dial is made on the new path now
			self.noteKick()
			kickGeneration = self.kickGeneration.Load()
		}
		// also when the change came during the pacing
		self.startOnNewNetwork(carrierWait, kickGeneration)

		// The dial has its own context so that a kick can cancel it: it was
		// started on the path that just changed, and would otherwise run to
		// its deadline there. The connection it produces keeps the context
		// (the strategy observes delivery through it), so it ends with this
		// iteration.
		dialCtx, cancelDial := context.WithCancel(ctx)
		// the packets the system had no room for, on a dial that rides an
		// extender's QUIC connection (transport_send_room.go)
		sendRoom := newCarrierSendRoom(self.routeManager)
		dialCtx = withCarrierSendRoom(dialCtx, sendRoom)
		if carrier == nil {
			moveAttempt = self.moveDialAttempt(moveTargetAttempted)
		} else {
			// a carrier dials the platform's url alone (transport_carrier_ws_auth.go)
			moveAttempt = nil
		}
		if prepared != nil {
			dialCtx = context.WithValue(dialCtx, replacementH1SocketKey{}, prepared)
		}
		// each of the strategy's attempts of the dial holds its memory in the
		// ledger too (net_http_dial_attempt_memory.go)
		dialCtx = withDialAttemptMemory(dialCtx, dialMemory)
		extenderDial := self.startH1ExtenderDial(carrierWait)
		dialCtx = withH1ExtenderDial(dialCtx, extenderDial)
		// the strategy's dialer reports the dial's tcp attempts, which the h3
		// carriers wait on (transport_h1_dial_progress.go)
		h1DialGeneration, h1DialRoundTrip := self.noteH1DialStart()
		h1DialObserver := self.h1DialObserver(h1DialGeneration)
		dialCtx = WithTunDialObserver(dialCtx, h1DialObserver)
		// and its handshakes take the round trips of a slow link
		// (http_upgrade_deadline.go)
		dialCtx = withH1DialTiming(dialCtx, self.h1DialTiming(h1DialRoundTrip))
		if prepared != nil {
			// a replacement's prepared socket is connected already
			h1DialObserver(TunDialTcpConnected)
		}
		claimed := false
		ws, err := func() (ws H1MessageConn, err error) {
			// the kick watch ends when the dial returns and the connection has
			// its claim, and also when the dial panics
			defer self.cancelOnKick(kickGeneration, cancelDial)()
			if self.log.V(2).Enabled() {
				ws, err = TraceWithReturnError(fmt.Sprintf("[t]connect %s", clientId), func() (H1MessageConn, error) {
					return connect(dialCtx)
				})
			} else {
				ws, err = connect(dialCtx)
			}
			// the connection runs with the transport's claim. In the place of its h3
			// connection it takes it once it has its routes, and has the dial's memory until then
			claimed = err == nil && (h1Claim.acquireForConnection(dialCtx) || h1Claim.isCarriedByH3())
			return ws, err
		}()
		self.noteH1DialEnd(h1DialGeneration, claimed)
		if prepared != nil {
			prepared.close()
		}
		releaseReconnect()
		if !claimed || h1Claim.IsAcquired() {
			releaseDialMemory()
		}
		waitsForDialMemory = err != nil && dialMemory.isRefused()
		// a kick during the dial: the attempt was made on the path that changed
		kickedDuringDial := self.kicked(kickGeneration)
		if err != nil {
			cancelDial()
			// a hold cancels the dial through the kick monitor
			// (cancelOnKick), so a dial that failed while the transport is
			// held is the owner's or the family's stop, not a failure
			heldDuringDial := self.heldNow()
			// a dial this transport's teardown, a network change or a hold
			// canceled says nothing about the move target either
			closing := false
			select {
			case <-ctx.Done():
				closing = true
			default:
			}
			if !closing && !kickedDuringDial && !heldDuringDial && moveAttempt.dialedTargets() {
				moveTargetAttempted = moveTargetAttempted || moveAttempt.dial != nil
				self.noteMoveDialFailed(moveAttempt, TransportModeH1, err)
			}
			// a definitive refusal of the credential holds it before the next
			// dial; the backend answered, so it is no dial failure either
			// (transport_credential_refusal.go)
			refusal := credentialRefusalCause(err)
			if refusal != 0 {
				self.noteCredentialRefusal(TransportModeH1, auth.ByJwt, refusal)
			}
			if keyExchangeRefused(err) {
				self.noteKeyExchangeRefusal(TransportModeH1)
			}
			// a 429 is the platform's answer, so no network failure: h1 is not
			// failed, and the carriers wait on its next dial rather than start
			// at once (transport_retry_after.go)
			rateLimited := platformRateLimited(err)
			if rateLimited {
				h1Claim.noteRateLimited()
			}
			if waitsForDialMemory && !closing && !kickedDuringDial && !heldDuringDial {
				hadConnection = true
				afterKick = true
				continue
			}
			carrierWait.returns = carrierWait.returns || extenderDial.extenderOnly && 0 < extenderDial.refused()
			if refusedByteCount := extenderDial.refused(); 0 < refusedByteCount && !closing && !kickedDuringDial &&
				!heldDuringDial && refusal == 0 && !rateLimited &&
				self.giveBackH1Claim(carrierWait, refusedByteCount, false) {
				// this host had no memory for the dial's extender carrier,
				// which says nothing about the backend: wait for it
				// (waitH1Claim)
				hadConnection = false
				continue
			}
			if self.failH1Move(carrierWait, closing || kickedDuringDial || heldDuringDial || refusal != 0, rateLimited) {
				hadConnection = true
				afterKick = true
				continue
			}
			// a canceled dial is local teardown -- this transport or its owner
			// shutting down mid-connect -- not a backend signal. Without this
			// carve-out, closing a multi-client window cancels many transports
			// at once and the burst of canceled dials trips the degraded
			// threshold with fresh timestamps, so the NEXT session starts
			// gated. The contract OOB path makes the same carve-out on
			// client.Done. A dial the network change canceled, or left on a
			// path that went away, says nothing about the backend either, and
			// neither does one the owner's or the family's hold canceled.
			if ctx.Err() == nil && refusal == 0 && !kickedDuringDial && !heldDuringDial {
				self.noteDialFailure(TransportModeH1, err)
				if !rateLimited {
					self.setH1DialFailed(true)
					claimsFirst = false
				}
			}
			// err here is the strategy's exhaustion, whose own message names
			// no cause; a pinned transport also classified each dialer
			// attempt's typed error through the observer in dialContext
			// (noteDialError)
			self.logAuthError(clientId, TransportModeH1, err)
			if kickedDuringDial {
				// network changed during the dial: retry now over the new
				// path on the reconnect fast path, without the backoff
				self.noteKick()
				hadConnection = true
				afterKick = true
				continue
			}
			// a dial the platform refused waits out the platform, not the
			// network (transport_refusal_hold.go)
			refused := rateLimited || platformDialRefused(err) || refusal != 0
			if refused {
				runner.set(platformRunnerRefused)
			}
			self.yieldH1CarrierRoom(carrierWait)
			retryDelay := self.dialRetryDelay(TransportModeH1, reconnect, err)
			if rateLimited {
				self.noteH1DialDue(h1DialGeneration, time.Now().Add(retryDelay))
			}
			switch self.waitDialRetry(ctx, afterDelay(retryDelay), refused, kickGeneration) {
			case dialWaitClosed:
				return
			case dialWaitKicked:
				// network changed: the failed dial was likely on the dead
				// path — retry now over the new one instead of waiting out
				// the backoff, and take the reconnect fast path (a network
				// change is a legitimate fresh start, not staircase churn)
				self.noteKick()
				hadConnection = true
				afterKick = true
			}
			// after the backoff, or a hold: admission runs again, and the
			// next dial is no lost connection's re-dial
			continue
		}

		claimsFirst = true
		if !claimed {
			// no memory for the connection: the claim is waited for before the next dial
			ws.Close()
			cancelDial()
			hadConnection, afterKick = kickedDuringDial, kickedDuringDial
			continue
		}
		// auth succeeded: the backend is reachable
		self.noteDialSuccess()
		self.setH1DialFailed(false)
		carrierWait.waitCount = 0
		carrierWait.moved, carrierWait.moving = carrierWait.moving, false
		connectTime := time.Now()
		if kickedDuringDial {
			// the dial completed just as the network changed, so it may ride
			// the path that went away: replace it now rather than find out
			// through the connection's pings
			h1Claim.setConnected(dialExtenderIp.IsValid())
			ws.Close()
			cancelDial()
			releaseDialMemory()
			hadConnection = true
			afterKick = true
			continue
		}

		// a 101 that selected the delay header switches every message of this
		// connection to the header wire (DELAY.md §5, §6). From here on every
		// read and write goes through ws, which stamps and strips the header.
		// nil keeps the legacy wire.
		delayH1 := enableTransportDelayH1(ws, newTransportDelay(
			self.settings.TransportDelay,
			clientId,
			TransportTypeH1,
			self.routeManager.publishTransportDelayStats,
		))
		if offerTransportDelay {
			// the edge's answer, which the client's new P2P generations
			// follow (DELAY.md §6.1)
			self.routeManager.noteTransportDelayEdgeAnswer(delayH1 != nil)
		}
		if delayH1 != nil {
			ws = delayH1.conn
			// re-apply the payload limit through the wrapper, which adds the
			// header to the WebSocket limit. h1+ bounds the payload itself and
			// clamps this to its maximum.
			ws.SetReadLimit(self.h1MaxMessageByteCount())
		}

		// set when this side, a hold or a move off the extender, closed the
		// connection, and not the platform or the path
		var closedByHold atomic.Bool
		c := func() {
			defer ws.Close()

			// when the reader last went to read, from the connection's start, on
			// the clock that a sleep of the device stops
			startTime := time.Now()
			var readStartNanos atomic.Int64
			// set once the reader has read a message
			var peerHeard atomic.Bool
			// h1 carrying is what lets the network hold a QUIC mode whose
			// connections die right after their handshake
			// (transport_h3_path_hold.go)
			carrierToken := self.h3PathHold().noteCarrierUp(self.h3PathHoldKey(TransportModeH1), pathHoldGeneration, startTime)
			self.setModeAvailable(TransportModeH1, true)
			defer func() {
				silence := time.Since(startTime) - time.Duration(readStartNanos.Load())
				self.noteH1ConnectionEnd(silence, !closedByHold.Load() && !self.kicked(kickGeneration))
				// heard, and until about the end: a write that a frozen path
				// blocks fails after WriteTimeout (see noteH1ConnectionEnd)
				carried := peerHeard.Load() && silence < self.settings.WriteTimeout
				self.h3PathHold().noteCarrierDown(carrierToken, carried, time.Now())
				self.setModeAvailable(TransportModeH1, false)
			}()

			handleCtx, handleCancel := context.WithCancel(ctx)
			defer handleCancel()

			// The connection owns every worker it starts. Registration happens
			// synchronously before cleanup can Wait, and the outer wrapper keeps
			// panic rescue handlers inside the owned lifetime.
			var connectionWaitGroup sync.WaitGroup
			startConnectionWorker := func(run func(), handlers ...any) {
				connectionWaitGroup.Add(1)
				go func() {
					defer connectionWaitGroup.Done()
					HandleError(run, handlers...)
				}()
			}

			// a network-change kick closes this connection so the loop
			// re-dials over the new path immediately (see Kick), and a hold of
			// the owner or the family, or a client limit hold, closes it with
			// the rest of the client (transport_client_limit.go). the ws.Close
			// is what unblocks a reader/writer parked in a socket call that
			// handleCancel alone cannot wake. The watch is armed from the
			// iteration's generation, so a kick that landed after the dial
			// check is not missed. It runs on this goroutine once the
			// connection's workers have started, where the iteration
			// otherwise only waited for the connection to end (below).
			kick := self.kickedSince(kickGeneration)

			var readCounter atomic.Uint64
			var writeCounter atomic.Uint64
			sendPlaces := newSendPlaces(self.settings.smallSendPlaceCount())
			send := sendPlaces.newQueue()
			receive := make(chan []byte, self.settings.TransportBufferSize)
			controlSend := make(chan []byte, self.settings.TransportBufferSize)
			var receiveLane, controlLane *platformH1RetainedLane
			sendLanes := h1SendLanes{ordinary: sendPlaces}
			if retained := self.h1RetainedBudget; retained != nil {
				receiveLane, controlLane = &retained.receive, &retained.control
				sendLanes.acks, sendLanes.datagrams = &retained.priority, &retained.datagrams
			}
			var receiveDone <-chan struct{}
			if receiveLane != nil {
				receiveDone = handleCtx.Done()
			}
			var ackPrioritySend chan []byte
			ackPriorityBufferSize := min(
				max(0, self.settings.H1AckPriorityBufferSize),
				max(0, self.settings.TransportBufferSize),
			)
			if 0 < ackPriorityBufferSize {
				ackPrioritySend = make(chan []byte, ackPriorityBufferSize)
			}
			datagrams := newH1DatagramQueue(ackPriorityBufferSize, self.settings.TransportBufferSize, sendLanes.datagrams)

			drain := func(c chan []byte, lane messageRoom) {
				for {
					select {
					case message, ok := <-c:
						if !ok {
							return
						}
						returnLaneMessage(message, lane)
					default:
						return
					}
				}
			}

			var exportedSend chan []byte
			// note: this should be false in production
			//       it seems better to potentially leak messages than to
			//       have an extra inefficiency on the packet path
			if DebugCloseSend {
				// use zero buffer here so that the transport can stop accepting and not drop messages
				sendPlaces, sendLanes.ordinary = nil, nil
				exportedSend = make(chan []byte)
				startConnectionWorker(func() {
					defer func() {
						handleCancel()
						close(send)
						drain(send, sendPlaces)
					}()
					for {
						select {
						case <-handleCtx.Done():
							return
						case message, ok := <-exportedSend:
							if !ok {
								return
							}
							select {
							case <-handleCtx.Done():
								returnLaneMessage(message, sendPlaces)
								return
							case send <- message:
							}
						}
					}
				}, func() {
					handleCancel()
					close(send)
					drain(send, sendPlaces)
				})
			} else {
				exportedSend = send
			}
			if ackPrioritySend != nil {
				registerH1AckPriorityRoute(exportedSend, ackPrioritySend)
			}

			// the platform can route any destination,
			// since every client has a platform transport
			var sendTransport Transport
			var receiveTransport Transport
			if self.settings.TransportGenerator != nil {
				sendTransport, receiveTransport = self.settings.TransportGenerator()
			} else {
				sendTransport = NewSendGatewayTransportWithType(TransportTypeH1)
				receiveTransport = NewReceiveGatewayTransportWithType(TransportTypeH1)
			}

			self.routeManager.UpdateTransportWithProperties(sendTransport, []Route{exportedSend}, TransferCarrierProperties{
				MaxMessageByteCount: int(self.h1MaxMessageByteCount()),
				sendPlaces:          sendPlaces,
				h1PriorityRetained:  sendLanes.acks,
				h1Datagrams:         datagrams,
				sendRoom:            sendRoom,
			})
			if self.settings.SendRouteObserver != nil {
				self.settings.SendRouteObserver(sendTransport, exportedSend, true)
			}
			platformOwner := newPlatformReceiveOwner(clientId, handleCtx.Done(), nil, verifiedH1PlatformTls(self.platformUrl, ws))
			self.routeManager.UpdateTransportWithProperties(
				receiveTransport,
				[]Route{receive},
				TransferCarrierProperties{
					ReceiveReliability: CarrierReliabilityReliable,
					h1ReceiveRetained:  receiveLane,
					h1ReceiveDone:      receiveDone,
					platformReceive:    platformOwner.provenance(platformReceiveH1),
					sendRoom:           sendRoom,
				},
			)
			// not before the connection has its routes: from here on the h3 that
			// carried the transport until now may lose its memory to another one
			h1Claim.setConnected(dialExtenderIp.IsValid())
			// the extender carrying this connection is published for exactly
			// its lifetime, so the ips and the directory's in-use count follow
			// the connection rather than the dial (K1, K4). Acquire both before
			// announcing readiness; withdraw readiness before releasing them.
			releaseExtenderIp := self.holdExtenderIp(dialExtenderIp)
			releaseRelayedConnection := self.holdRelayedConnection(dialRelayed)
			releaseH1ConnectionStats := self.settings.H1ConnectionStats.connected(ws)
			h1Progress := newH1PhysicalProgress(self.settings.ProgressObserver, clientId, ws)
			if framed, ok := unobservedH1MessageConn(ws).(*FramedMessageConn); ok {
				framed.progress = h1Progress
			}
			// a move's replacement arrives at its target with this connection
			// (transport_move.go). The arrival is noted before the connection
			// is published, so a reader that sees the connection sees the
			// arrival, and is published after it, so a strict move resolves
			// only on a published connection.
			if moveAttempt.dialedTargets() {
				moveTargetAttempted = moveTargetAttempted || moveAttempt.dial != nil
			}
			publishMoveArrival := self.noteMoveDialArrived(moveAttempt, dialRelayed)
			self.setRegistered(true)
			publishMoveArrival()
			self.notePlacementDialConnected(moveAttempt, dialRelayed, dialOverrideIp)

			defer func() {
				// before the routes go: h3 may carry the transport beside this
				// connection, and is all that it has from then on
				h1Claim.endDirectProof()
				self.setRegistered(false)
				releaseH1ConnectionStats()
				releaseRelayedConnection()
				releaseExtenderIp()
				// Stop new priority admissions before retiring the public route.
				// RemoveTransport then joins any writer that already acquired the
				// old snapshot, so the final drain cannot race an enqueue.
				platformOwner.retire()
				unregisterH1AckPriorityRoute(exportedSend)
				self.routeManager.RemoveTransport(sendTransport)
				if self.settings.SendRouteObserver != nil {
					self.settings.SendRouteObserver(sendTransport, exportedSend, false)
				}
				self.routeManager.RemoveTransport(receiveTransport)
				if self.settings.afterRoutesRemovedForTest != nil {
					self.settings.afterRoutesRemovedForTest()
				}
				handleCancel()
				// Close the socket before joining workers. Context cancellation
				// cannot interrupt a goroutine already blocked in socket I/O.
				ws.Close()
				// Route removal joins admitted selector writes. Joining every
				// connection worker then closes the remaining reader, watcher,
				// and socket-writer ownership before completion is published.
				connectionWaitGroup.Wait()
				// no reader or writer remains, so the interval in progress is
				// the connection's last
				if delayH1 != nil {
					delayH1.delay.flush()
				}
				h1Progress.event("h1_closed", nil, true, nil)
				// No producer can enqueue after the join, so one deterministic
				// drain releases every pooled message still sitting in either lane.
				drain(send, sendPlaces)
				drain(ackPrioritySend, sendLanes.acks)
				if datagrams != nil {
					drain(datagrams.queue, sendLanes.datagrams)
				}
			}()
			if self.canBeSuperseded(TransportModeH1) {
				startConnectionWorker(func() {
					self.runInactiveDrain(
						handleCtx,
						TransportModeH1,
						&readCounter,
						&writeCounter,
						handleCancel,
					)
				}, handleCancel)
			}

			startConnectionWorker(func() {
				defer handleCancel()

				speedTest := false
				pinger := self.newWriterPingPacer()
				defer pinger.stop()
				writePing := func() error {
					if err := ws.SetWriteDeadline(time.Now().Add(self.settings.WriteTimeout)); err != nil {
						return err
					}
					// a WebSocket write timeout cannot be recovered
					err := ws.WriteMessage(websocket.BinaryMessage, make([]byte, 0))
					if err != nil {
						return err
					}
					pinger.pinged()
					return nil
				}

				// Returns the message to the pool. What it counts to its queue
				// ends with the write that carries it, which its caller knows.
				writeMessage := func(message []byte) error {
					standaloneProgress := h1Progress.prepareWebSocketWrite(message)
					err := ws.WriteMessage(websocket.BinaryMessage, message)
					if standaloneProgress {
						h1Progress.endWrite(err)
					}
					MessagePoolReturn(message)
					if err != nil {
						// note that for websocket a dealine timeout cannot be recovered
						if ok, suppressed := shouldLogWriteErr(); ok {
							if suppressed > 0 {
								self.log.Infof("[ts]%s-> error = %s (%d suppressed)\n", clientId, err, suppressed)
							} else {
								self.log.Infof("[ts]%s-> error = %s\n", clientId, err)
							}
						} else if v := self.log.V(1); v.Enabled() {
							v.Infof("[ts]%s-> error = %s\n", clientId, err)
						}
						return err
					}
					if self.log.V(2).Enabled() {
						self.log.Infof("[ts]%s->\n", clientId)
					}
					return nil
				}
				write := func(message []byte, lane messageRoom) error {
					defer lane.releaseMessage(message)
					if err := ws.SetWriteDeadline(time.Now().Add(self.settings.WriteTimeout)); err != nil {
						MessagePoolReturn(message)
						return err
					}
					return writeMessage(message)
				}
				writePayload := func(message []byte, lane messageRoom) error {
					if err := write(message, lane); err != nil {
						return err
					}
					writeCounter.Add(1)
					return nil
				}
				// Writing the start or stop echo moves the writer into or out of
				// speed-test mode, in step with the reader that queued it.
				writeControl := func(message []byte) error {
					if len(message) == 5 {
						switch message[0] {
						case TransportControlSpeedStart:
							speedTest = true
						case TransportControlSpeedStop:
							speedTest = false
						}
					}
					if err := write(message, controlLane); err != nil {
						return err
					}
					pinger.wrote()
					return nil
				}
				writeSendMessage := func(message []byte) error {
					if len(message) <= 16 {
						self.log.Infof("[ts]send message must be >16 bytes (%d)\n", len(message))
						MessagePoolReturn(message)
						return nil
					}
					if err := writeMessage(message); err != nil {
						return err
					}
					writeCounter.Add(1)
					return nil
				}

				writeBatchConn, _ :=
					ws.UnderlyingConn().(*WebSocketWriteBatchConn)
				writeReadySendBatch := func(
					firstMessage []byte,
					firstKind h1SendKind,
				) (sendOpen bool, err error) {
					datagrams.noteTurn(firstKind, firstMessage, send)
					if framed, ok := unobservedH1MessageConn(ws).(*FramedMessageConn); ok {
						return writeH1FramedReadyBatch(handleCtx, framed, send, ackPrioritySend, datagrams, firstMessage, firstKind, self.settings.WriteTimeout, func() { writeCounter.Add(1) }, sendLanes)
					}
					// The batch's ordinary messages keep their places until the
					// flush that writes them. The other lanes free their slot
					// once the batch has the bytes.
					batchSendByteCounts := make([]ByteCount, 0, platformWebSocketWriteBatchMaxMessages)
					defer func() {
						for _, byteCount := range batchSendByteCounts {
							sendPlaces.release(byteCount)
						}
					}()
					writeBatchMessage := func(message []byte, kind h1SendKind) error {
						if kind == h1SendOrdinary {
							batchSendByteCounts = append(batchSendByteCounts, ByteCount(len(message)))
						} else {
							defer sendLanes.lane(kind).releaseMessage(message)
						}
						return writeSendMessage(message)
					}
					// One native deadline bounds the entire ready batch.
					if err := ws.SetWriteDeadline(time.Now().Add(self.settings.WriteTimeout)); err != nil {
						returnLaneMessage(firstMessage, sendLanes.lane(firstKind))
						return true, err
					}
					if writeBatchConn == nil {
						return true, writeBatchMessage(firstMessage, firstKind)
					}

					writeBatchConn.BeginWriteBatch()
					h1Progress.beginWebSocketBatch()
					defer h1Progress.finishWebSocketBatch()
					if err = writeBatchMessage(firstMessage, firstKind); err != nil {
						writeBatchConn.AbortWriteBatch()
						return true, err
					}

					sendOpen = true
					batchMessageCount := 1
					batchMessageByteCount := len(firstMessage)
					priorityMessageCount := 0
					if firstKind == h1SendAck {
						priorityMessageCount = 1
					}
				drainReady:
					for platformWebSocketWriteBatchCanDrain(
						batchMessageCount,
						batchMessageByteCount,
					) {
						select {
						case <-handleCtx.Done():
							writeBatchConn.AbortWriteBatch()
							return false, nil
						default:
						}
						message, kind, open, ready := h1NextReady(
							ackPrioritySend,
							datagrams,
							send,
							priorityMessageCount,
						)
						if !ready {
							break drainReady
						}
						if !open {
							sendOpen = false
							break drainReady
						}
						if err = writeBatchMessage(message, kind); err != nil {
							writeBatchConn.AbortWriteBatch()
							return true, err
						}
						batchMessageCount += 1
						batchMessageByteCount += len(message)
						if kind == h1SendAck {
							priorityMessageCount += 1
						} else {
							priorityMessageCount = 0
						}
					}
					h1Progress.beginWrite()
					err = writeBatchConn.FlushWriteBatch()
					h1Progress.endWrite(err)
					if err != nil {
						// A WebSocket write timeout or partial TLS write cannot
						// be recovered; the transfer sequence retains each
						// item and retries it over the replacement route.
						self.log.Infof("[ts]%s-> batch flush error = %s\n", clientId, err)
					}
					return
				}

				socketRoom := self.settings.TcpSocketBuffer.Room(ws.UnderlyingConn())
				waitForSocketRoom := socketRoom.Wait
				if self.settings.h1SocketRoomForTest != nil {
					waitForSocketRoom = self.settings.h1SocketRoomForTest(socketRoom)
				}

				for {
					// Nothing is taken from a route before the socket has room
					// for it (tcp_socket_room.go). Only this goroutine writes
					// messages, so the room is still there when one comes. A
					// line that has none for a read timeout has ended, also
					// when the reader still hears the peer.
					if !waitForSocketRoom(handleCtx, self.settings.ReadTimeout) {
						return
					}
					// A nonblocking pass makes priority deterministic when the
					// ordinary route is continuously readable. The blocking
					// selects below also include the lane so a newly arriving ACK
					// wakes an otherwise idle writer.
					if ackPrioritySend != nil && !speedTest {
						// A pending control echo goes first. The pass below takes
						// the next ACK and comes round again, so a lane that is
						// ready every time, as on a slow uplink, kept the selects
						// below, which drain controlSend, from ever running, and
						// the reader waits on a full control queue. Control echoes
						// are a handful of small messages outside a speed test, so
						// serving them first cannot starve the lane.
						select {
						case message, ok := <-controlSend:
							if !ok || writeControl(message) != nil {
								return
							}
							continue
						default:
						}
						select {
						case message := <-ackPrioritySend:
							if speedTest {
								if len(message) <= 16 {
									self.log.Infof("[ts]send message must be >16 bytes (%d)\n", len(message))
									returnLaneMessage(message, sendLanes.acks)
								} else if writePayload(message, sendLanes.acks) != nil {
									return
								}
							} else {
								sendOpen, err := writeReadySendBatch(message, h1SendAck)
								if err != nil || !sendOpen {
									return
								}
							}
							pinger.wrote()
							continue
						default:
						}
						select {
						case message := <-datagrams.next(send):
							sendOpen, err := writeReadySendBatch(message, h1SendDatagram)
							if err != nil || !sendOpen {
								return
							}
							pinger.wrote()
							continue
						default:
						}
					}
					if speedTest {
						// during speed test, continue draining user traffic
						// so the route manager does not back up. mixing user
						// traffic with the speed-test echo slightly reduces
						// measurement accuracy but avoids stalling the client.
						select {
						case <-handleCtx.Done():
							return
						case <-pinger.timer.C:
							if pinger.fired() && writePing() != nil {
								return
							}
						case message, ok := <-controlSend:
							if !ok || writeControl(message) != nil {
								return
							}
						case message, ok := <-send:
							if !ok {
								return
							}
							if len(message) <= 16 {
								self.log.Infof("[ts]send message must be >16 bytes (%d)\n", len(message))
								returnLaneMessage(message, sendPlaces)
							} else if writePayload(message, sendPlaces) != nil {
								return
							}
							pinger.wrote()
						case message := <-ackPrioritySend:
							if len(message) <= 16 {
								self.log.Infof("[ts]send message must be >16 bytes (%d)\n", len(message))
								returnLaneMessage(message, sendLanes.acks)
							} else if writePayload(message, sendLanes.acks) != nil {
								return
							}
							pinger.wrote()
						case message := <-datagrams.next(send):
							if writePayload(message, sendLanes.datagrams) != nil {
								return
							}
							pinger.wrote()
						}
					} else {
						select {
						case <-handleCtx.Done():
							return
						case message, ok := <-send:
							if !ok {
								return
							}
							// if !MessagePoolCheckShared(message) {
							// 	panic("[t]shared should be set")
							// }

							sendOpen, err := writeReadySendBatch(message, h1SendOrdinary)
							if err != nil || !sendOpen {
								return
							}
							pinger.wrote()
						case message := <-ackPrioritySend:
							sendOpen, err := writeReadySendBatch(message, h1SendAck)
							if err != nil || !sendOpen {
								return
							}
							pinger.wrote()
						case message := <-datagrams.next(send):
							sendOpen, err := writeReadySendBatch(message, h1SendDatagram)
							if err != nil || !sendOpen {
								return
							}
							pinger.wrote()
						case <-pinger.timer.C:
							if pinger.fired() && writePing() != nil {
								return
							}
						case message, ok := <-controlSend:
							if !ok || writeControl(message) != nil {
								return
							}
						}
					}
				}
			}, handleCancel)

			startConnectionWorker(func() {
				defer func() {
					if self.settings.beforeReceiveWorkerCleanupForTest != nil {
						self.settings.beforeReceiveWorkerCleanupForTest()
					}
					handleCancel()
					close(receive)
					close(controlSend)

					drain(receive, receiveLane)
					drain(controlSend, controlLane)
				}()
				speedTest := false
				var speedTestId uint32
				// The reader's time between reads, which is almost all spent
				// handing the last message onward, censors the next delay
				// sample: the next message waited in the socket for a local
				// reason (DELAY.md §4.2). Zero when there is no delay header.
				var handoffStartTime time.Time

				for {
					select {
					case <-handleCtx.Done():
						return
					default:
					}

					if !handoffStartTime.IsZero() {
						delayH1.noteHandoff(time.Since(handoffStartTime))
					}
					readStartTime := time.Now()
					readStartNanos.Store(int64(readStartTime.Sub(startTime)))
					if err := ws.SetReadDeadline(readStartTime.Add(self.settings.ReadTimeout)); err != nil {
						h1Progress.event("h1_read_deadline_error", nil, false, err)
						return
					}
					messageType, message, err := ReadH1PooledMessage(ws, self.h1MaxMessageByteCount())
					if delayH1 != nil {
						handoffStartTime = time.Now()
					}
					if err != nil {
						h1Progress.event("h1_read_error", nil, false, err)
						if self.log.V(2).Enabled() {
							self.log.Infof("[tr]%s<- error = %s\n", clientId, err)
						}
						// the WebSocket close code is the second indicator of
						// the client limit close, after the close control
						self.noteConnectionAuthorizationClose(TransportModeH1, auth.ByJwt, authorizationCloseCause(err))
						if isClientLimitCloseError(err) {
							self.noteClientLimitClose(TransportModeH1, auth.ProvideIntent, clientLimitResetGeneration)
						}
						return
					}
					if !peerHeard.Load() {
						peerHeard.Store(true)
					}
					// every read, the platform's heartbeats included, is the
					// carrier's receive evidence (transfer_route_carrier_receive.go)
					self.routeManager.noteCarrierReceive()
					readProgress := h1Progress.event("h1_read", message, true, nil)

					switch messageType {
					case websocket.BinaryMessage:

						if len(message) <= 16 {
							if len(message) == 0 {
								// ping
								if self.log.V(2).Enabled() {
									self.log.Infof("[tr]ping %s<-\n", clientId)
								}
								MessagePoolReturn(message)
							} else if len(message) == 5 {
								switch message[0] {
								case TransportControlSpeedStart:
									speedTest = true
									speedTestId = binary.BigEndian.Uint32(message[1:5])
									// echo
									if !self.offerH1Control(handleCtx.Done(), controlSend, message) {
										return
									}
								case TransportControlSpeedStop:
									speedTest = false
									// echo
									if !self.offerH1Control(handleCtx.Done(), controlSend, message) {
										return
									}
								case TransportControlClose:
									// the platform closes the connection after
									// this message; end it now. Only the client
									// limit reason holds the client's dials, and
									// any other reason is an ordinary close
									reason, _ := transportCloseReason(message)
									self.noteConnectionAuthorizationClose(TransportModeH1, auth.ByJwt, validAuthorizationClose(int(reason)+4000))
									MessagePoolReturn(message)
									if reason == TransportCloseReasonClientLimitExceeded {
										self.noteClientLimitClose(TransportModeH1, auth.ProvideIntent, clientLimitResetGeneration)
									}
									return
								default:
									MessagePoolReturn(message)
								}
							} else if len(message) == 16 {
								// latency test echo
								if !self.offerH1Control(handleCtx.Done(), controlSend, message) {
									return
								}
							} else {
								MessagePoolReturn(message)
							}
							continue
						}
						if speedTest && IsTransportSpeedTestProbe(message, speedTestId) {
							// Echo only this test's probes. The platform interleaves
							// real Transfer frames, which still belong to receive.
							if !self.offerH1Control(handleCtx.Done(), controlSend, message) {
								return
							}
							continue
						}
						open, delivered := self.offerReceive(
							handleCtx.Done(),
							TransportModeH1,
							CarrierReliabilityReliable,
							receive,
							message,
							receiveLane,
						)
						if h1Progress != nil {
							endTransferProgress(h1Progress.observer, readProgress, "h1_receive_end", delivered, nil)
						}
						if !open {
							return
						}
						if delivered {
							readCounter.Add(1)
						}
						if delivered && self.log.V(2).Enabled() {
							self.log.Infof("[tr]%s<-\n", clientId)
						}
					default:
						if self.log.V(2).Enabled() {
							self.log.Infof("[tr]other=%v %s<-\n", messageType, clientId)
						}
					}

					// messageType, message, err := ws.ReadMessage()
					// if err != nil {
					// 	self.log.Infof("[tr]%s<- error = %s\n", clientId, err)
					// 	return
					// }

				}
			}, func() {
				handleCancel()
				close(receive)
				close(controlSend)

				drain(receive, receiveLane)
				drain(controlSend, controlLane)
			})

			// the connection watch (above) returns when the connection ends
			// or once it closed the connection, which ends it
			var leaves func() (bool, connectionLeaveWait)
			if h1Claim != nil && dialExtenderIp.IsValid() {
				extenderWatch := &h1ExtenderWatch{transport: self, wait: carrierWait}
				defer extenderWatch.end()
				leaves = func() (bool, connectionLeaveWait) {
					return extenderWatch.leaves(ctx)
				}
			}
			if !h1Claim.acquireForConnection(handleCtx) {
				// another connection took the memory
				handleCancel()
			}
			releaseDialMemory()
			self.runConnectionWatchUntilLeaves(handleCtx, kick, leaves, func(reason string) {
				// The kick monitor also fires when the transport becomes
				// held, so a network change close with no kick is a hold's
				// that lifted before the watch read it.
				if reason != connectionCloseNetworkChange || !self.kicked(kickGeneration) {
					closedByHold.Store(true)
				}
				handleCancel()
				ws.Close()
			})
			<-handleCtx.Done()
		}

		reconnect = NewReconnect(self.settings.ReconnectTimeout)
		endDirectProof := self.startH1DirectProof(carrierWait, dialExtenderIp.IsValid())
		if self.log.V(2).Enabled() {
			Trace(fmt.Sprintf("[t]connect run %s", clientId), c)
		} else {
			c()
		}
		endDirectProof()
		cancelDial()
		if carrierWait.moving {
			// it dials without its extender at once
			hadConnection = true
			afterKick = true
			continue
		}
		if !dialExtenderIp.IsValid() {
			// not a hold's, a network change's or the owner's end, nor that of
			// a connection that a better mode took over from
			lost := !closedByHold.Load() && !self.kicked(kickGeneration) && ctx.Err() == nil && !self.h1DialParked()
			self.endH1DirectConnection(carrierWait, time.Since(connectTime), lost)
		}
		// the connection ran and died: the next dial is a reconnect, unless a
		// hold closed it, which is no loss
		hadConnection = !closedByHold.Load()
		if self.kicked(kickGeneration) {
			// a network change closed this connection (or landed as it
			// closed): re-dial now over the new path. The reconnect timer runs
			// from the connection's start, so waiting it out would hold back
			// any connection younger than ReconnectTimeout
			hadConnection = true
			afterKick = true
			continue
		}

		switch self.waitDial(ctx, reconnect.After(), kickGeneration) {
		case dialWaitClosed:
			return
		case dialWaitKicked:
			// a kick arriving after the connection already died skips the
			// residual backoff — the fast-path re-dial starts now
			hadConnection = true
			afterKick = true
		case dialWaitHeld:
			// admission parks the runner, and the dial after it is a fresh
			// start
			hadConnection = false
		}
	}
}

func (self *PlatformTransport) runH3(
	ctx context.Context,
	ptMode TransportMode,
	initialTimeout time.Duration,
	slowMultiple int,
) {
	// connect and update route manager for this transport
	if slowMultiple < 1 {
		panic(fmt.Errorf("Bad slow multiple: %d", slowMultiple))
	}
	if !hostOpensSockets {
		// a runner that returns ends the transport (startH3ModeGroup), whose h1 goes on
		<-ctx.Done()
		return
	}
	// what the runner does about connecting (transport_refusal_hold.go)
	runner := self.runnerPhases.register()
	defer runner.close()

	// a carrier ranked below h1 waits on h1's progress instead of a fixed head
	// start, in its first iteration (waitH1DialProgress)
	if 0 < initialTimeout && !self.waitsForH1(ptMode) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(initialTimeout):
		}
	}

	// hadConnection marks the iteration immediately after a connection ran and
	// died: only that first re-dial spreads over ReconnectJitter and takes the
	// reconnect fast path (waitDialPacing); a failed re-dial clears it, so
	// retries fall back to the serialized NextConnectTime pacing. A hold also
	// clears it (see the h1 loop). afterKick marks a re-dial that a network
	// change asked for (see nextDialTime).
	hadConnection := false
	afterKick := false
	// a compulsory move's replacement tries its target once per carrier
	// (transport_move.go)
	moveTargetAttempted := false
	// the paths the QUIC hold judges are named by the platform host; an error
	// here is the dial's own to return
	quicServerName, _ := connectHost(self.platformUrl)

	for {
		// parked until the dial's pacing (transport_refusal_hold.go)
		runner.set(platformRunnerIdle)
		// wait until we are back in the specific pt mode or auto mode
		// stand down while a strictly better mode is active
		func() {
			for {
				standDown, notify := self.standDown(ptMode)
				if !standDown {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-notify:
				}
			}
		}()
		if ctx.Err() != nil {
			return
		}
		// a strategy that dials only extenders has no direct h3 path: the mode
		// waits while it does, and h1 carries the transport through an
		// extender (ClientStrategy.SetAlwaysUseExtenders)
		if waited, ok := self.waitH3ExtenderPath(ctx, ptMode); !ok {
			return
		} else if waited {
			// what is active may have changed meanwhile
			hadConnection = false
			continue
		}
		// a network on which this mode's connections went silent right after
		// their handshake holds the mode, while the other modes carry the
		// transport (transport_h3_path_hold.go)
		if waited, ok := self.waitH3PathHold(ctx, ptMode); !ok {
			return
		} else if waited {
			hadConnection = false
			continue
		}
		if !hadConnection {
			// see the h1 loop: only a mode that was standing down holds. A
			// carrier ranked below h1 waits on h1's progress, at the start, after
			// a network change and after a lost h1 connection alike
			if !self.waitH1DialProgress(ctx, ptMode) || !self.holdAfterKick(ctx, ptMode) {
				return
			}
			if standDown, _ := self.standDown(ptMode); standDown {
				continue
			}
		}
		admitted, parked := self.waitDialAdmissionParked(ctx, runner, nil)
		if !admitted {
			return
		}
		if parked {
			hadConnection = false
		}
		// a strict move's replacement dials nothing that cannot reach its
		// target (transport_move.go)
		if !self.waitMoveCarrierAdmission(ctx, ptMode) {
			return
		}
		// on a network whose QUIC handshakes of this mode's every path went
		// unanswered, no carrier starts until a probe is due, an answer comes
		// or the network changes (quic_unanswered_hold.go). The wait takes no
		// pacing, no gate and no resolution, so a held mode neither delays the
		// other transports' dials nor ends a lower mode's connection.
		switch self.waitQuicHold(ctx, ptMode, quicServerName, nil, self.kickGeneration.Load()) {
		case dialWaitClosed:
			return
		case dialWaitHeld:
			// admission runs again
			hadConnection = false
			continue
		case dialWaitKicked:
			// the network changed: dial over the new path now
			self.noteKick()
			hadConnection = true
			afterKick = true
			continue
		}
		auth := self.authSnapshot()
		// read after the auth snapshot (transport_client_limit.go)
		clientLimitResetGeneration := self.clientLimitResetGeneration()
		clientId, _ := auth.ClientId()

		reconnect := NewReconnect(self.settings.ReconnectTimeout)
		// every kick after this point belongs to this iteration (see the h1
		// loop and kickedSince)
		kickGeneration := self.kickGeneration.Load()
		// the network the dial is made on, which the path hold counts the
		// connection's end on
		pathHoldGeneration := self.h3PathHold().generation()
		// the move targets this attempt dials in place of the platform host,
		// nil to resolve it (transport_move.go). Only plain H3 can use a
		// target. Set right before the dial.
		var moveAttempt *platformMoveDialAttempt

		type ConnStream struct {
			conn           *quic.Conn
			stream         *quic.Stream
			streamWriter   h3StreamWriter
			sendDatagram   func([]byte) error
			attempt        *h3DialAttempt
			useH3Datagrams bool
			// both lanes carry the delay header after the auth exchange
			// (transport_delay_h3.go)
			useTransportDelay bool
			verifiedPlatform  bool
		}

		connect := func(attemptCtx context.Context) (*ConnStream, error) {
			// quicConfig := &quic.Config{
			// 	HandshakeIdleTimeout: self.settings.QuicConnectTimeout + self.settings.QuicHandshakeTimeout,
			// }
			// the frame form of the h1 provide intent header
			// (transport_provide_intent.go)
			authMessage := &protocol.Auth{
				ByJwt:               auth.ByJwt,
				AppVersion:          auth.AppVersion,
				ClientInfo:          auth.ClientInfo.Json(),
				StreamLeaseVersion:  1,
				InstanceId:          auth.InstanceId.Bytes(),
				IpFamily:            self.authIntent(),
				ProvideIntent:       auth.ProvideIntent,
				ResidentMoveVersion: self.residentMoveVersion(),
			}
			SetH3DatagramAuthOffer(authMessage, self.settings.EnableH3Datagrams)
			SetTransportDelayH3Offer(authMessage, self.settings.TransportDelay, auth.ProvideIntent)
			authBytes, err := EncodeFrame(authMessage, self.settings.ProtocolVersion)
			if err != nil {
				return nil, err
			}
			defer MessagePoolReturn(authBytes)
			if self.settings.AuthFrameObserver != nil {
				self.settings.AuthFrameObserver(authBytes)
			}

			success := false

			quicConfig := newPlatformQuicConfig(self.settings, slowMultiple)
			if besideTimeout := self.h3DialBesideTimeout(attemptCtx); 0 < besideTimeout {
				quicConfig.HandshakeIdleTimeout = besideTimeout
			}
			// a DATAGRAM quic-go's full receive queue drops never reaches the
			// reader, which counts its own refusals in offerReceive
			quicConfig.DatagramReceiveDropped = func(byteCount int) {
				self.receiveStats.recordQueueDrop(ptMode, byteCount)
			}
			var tlsConfig *tls.Config
			if self.settings.QuicTlsConfig != nil {
				// copy
				tlsConfig = self.settings.QuicTlsConfig.Clone()
			} else {
				tlsConfig = &tls.Config{}
			}

			serverName, err := connectHost(self.platformUrl)
			if err != nil {
				return nil, err
			}
			tlsConfig.ServerName = serverName
			// the platform name travels encrypted while the strategy's ECH
			// store plans it (net_ech.go); the dial's outcome keeps the edge's
			// retry configs
			var echConfigStore *EchConfigStore
			if self.clientStrategy != nil {
				echConfigStore = self.clientStrategy.EchConfigStore()
			}
			tlsConfig, observeEch := echConfigStore.quicTlsConfig(tlsConfig)

			// the candidate addresses in dial order, and how each socket is
			// wrapped for the mode. A pending family requires a confirmed
			// handshake race even when only one address is ready so far. A
			// move's targets stand in for the resolved addresses, while the
			// server name stays the platform host (transport_move.go).
			attemptCtx = moveAttempt.withContext(attemptCtx)
			candidates, wrapPacketConn, source, err := self.h3DialCandidatesProgressive(attemptCtx, ptMode, serverName)
			if err != nil {
				return nil, err
			}
			var attempt *h3DialAttempt
			if len(candidates) == 1 && source == nil {
				attempt, err = self.dialH3(attemptCtx, ptMode, serverName, candidates[0], wrapPacketConn, tlsConfig, quicConfig, slowMultiple, false)
			} else if self.settings.h3RetainedByteAccounting || self.h3NestedBudget != nil {
				budget := self.settings.PlatformTransportBudget
				if budget == nil {
					budget = DefaultPlatformTransportBudget()
				}
				extraByteCount := self.settings.h3DialTransientByteCount()
				if !self.settings.h3RetainedByteAccounting {
					extraByteCount = self.h3BudgetByteCount()
				}
				nestedByteCount := self.h3NestedBudget.Stats().TotalByteCount
				// a candidate whose path the QUIC hold refuses takes no claim
				schedule := self.h3DialRaceSchedule(ptMode, quicConfig.HandshakeIdleTimeout)
				schedule.quicHold = self.quicRaceHold(ptMode, quicDialRefusalsFromContext(attemptCtx))
				attempt, err = raceH3DialWithMemoryProgressive(attemptCtx, candidates, source, budget, extraByteCount, nestedByteCount, schedule, func(dialCtx context.Context, udpAddr *net.UDPAddr) (*h3DialAttempt, error) {
					return self.dialH3(dialCtx, ptMode, serverName, udpAddr, wrapPacketConn, tlsConfig, quicConfig, slowMultiple, true)
				})
			} else {
				schedule := self.h3DialRaceSchedule(ptMode, quicConfig.HandshakeIdleTimeout)
				attempt, err = raceH3DialProgressive(attemptCtx, candidates, source, schedule, func(dialCtx context.Context, udpAddr *net.UDPAddr) (*h3DialAttempt, error) {
					return self.dialH3(dialCtx, ptMode, serverName, udpAddr, wrapPacketConn, tlsConfig, quicConfig, slowMultiple, true)
				})
			}
			observeEch(err)
			if err != nil {
				return nil, err
			}
			conn := attempt.conn
			defer func() {
				if !success {
					attempt.close()
				}
			}()
			// the auth exchange below waits on its stream's deadlines alone, so
			// a close, a kick or a hold ends it through the connection
			stopCancelClose := context.AfterFunc(attemptCtx, func() {
				attempt.closeConn("")
			})
			defer stopCancelClose()

			// nothing is sent to the platform on a plain key exchange
			// (net_key_exchange.go)
			if keyExchangePolicy := self.keyExchangePolicy(); keyExchangePolicy.Applies(serverName) {
				// an early connection is judged once its handshake is done
				select {
				case <-conn.HandshakeComplete():
				case <-conn.Context().Done():
					return nil, fmt.Errorf("h3 handshake failed: %w", context.Cause(conn.Context()))
				}
				if err := keyExchangePolicy.Check(serverName, conn.ConnectionState().TLS.CurveID); err != nil {
					return nil, err
				}
			}

			// a PQ-on client asks the platform to prove itself on a stream of
			// its own, opened before the auth stream; in log mode the answer
			// is read beside the auth, and a refusing client waits for it
			// first (platform_auth_transport.go)
			if err := self.clientStrategy.PlatformAuthPolicy().checkQuic(attemptCtx, serverName, conn, auth.ClientInfo.Json()); err != nil {
				return nil, err
			}

			stream, err := conn.OpenStreamSync(attemptCtx)
			if err != nil {
				self.log.Infof("[c]h3 open stream err = %s\n", err)
				return nil, err
			}
			var streamWriter h3StreamWriter = stream
			sendDatagram := conn.SendDatagram
			if self.settings.h3RetainedByteAccounting {
				flight := quicSendFlightForConn(conn)
				if flight == nil {
					return nil, fmt.Errorf("missing H3 retained-send controller")
				}
				flight.bind(conn)
				streamWriter = flight.newWriter(stream)
				sendDatagram = func(payload []byte) error { return flight.trySendDatagram(conn.SendDatagram, payload) }
			}

			framer := NewFramer(self.framerSettings)

			streamWriter.SetWriteDeadline(time.Now().Add(time.Duration(slowMultiple) * self.settings.AuthTimeout))
			if err := framer.Write(streamWriter, authBytes); err != nil {
				return nil, err
			}
			stream.SetReadDeadline(time.Now().Add(time.Duration(slowMultiple) * self.settings.AuthTimeout))
			useH3Datagrams := false
			useTransportDelay := false
			verifiedPlatform := false
			if responseBytes, err := framer.Read(stream); err != nil {
				return nil, err
			} else {
				defer MessagePoolReturn(responseBytes)
				responseMessage, responseErr := DecodeFrame(responseBytes)
				if responseErr != nil {
					return nil, responseErr
				}
				authResponse, ok := responseMessage.(*protocol.Auth)
				if !ok {
					return nil, fmt.Errorf("Auth response error: got %T.", responseMessage)
				}
				connectionState := conn.ConnectionState()
				verifiedPlatform = verifiedPlatformTlsState(serverName, connectionState.TLS)
				useH3Datagrams, responseErr = negotiateH3DatagramAuthResponse(
					authMessage,
					authResponse,
					self.settings.EnableH3Datagrams,
					connectionState.SupportsDatagrams.Local,
					connectionState.SupportsDatagrams.Remote,
				)
				if responseErr != nil {
					return nil, responseErr
				}
				useTransportDelay, responseErr = negotiateTransportDelayH3AuthResponse(
					authMessage,
					authResponse,
				)
				if responseErr != nil {
					return nil, responseErr
				}
				if authMessage.TransportDelayVersion != 0 {
					// the edge's answer, which the client's new P2P
					// generations follow (DELAY.md §6.1)
					self.routeManager.noteTransportDelayEdgeAnswer(useTransportDelay)
				}
			}
			// clear authentication deadlines before publishing the connection
			streamWriter.SetWriteDeadline(time.Time{})
			stream.SetReadDeadline(time.Time{})

			success = true
			return &ConnStream{
				conn:              conn,
				stream:            stream,
				streamWriter:      streamWriter,
				sendDatagram:      sendDatagram,
				attempt:           attempt,
				useH3Datagrams:    useH3Datagrams,
				useTransportDelay: useTransportDelay,
				verifiedPlatform:  verifiedPlatform,
			}, nil
		}

		// a transport that was connected and just died first spreads its
		// re-dial, then takes the reconnect fast path; see the h1 loop and
		// waitDialPacing. cancelConnect gives the staircase reservation back
		// if this runner gives up before the dial happens; it must NOT be
		// called once the dial proceeds -- see NextConnectTime.
		runner.set(platformRunnerTrying)
		pacing, releaseReconnect, cancelConnect := self.waitDialPacing(ctx, hadConnection, afterKick, &kickGeneration)
		hadConnection = false
		afterKick = false
		switch pacing {
		case dialWaitClosed:
			return
		case dialWaitHeld:
			// see the h1 loop: admission runs again
			continue
		}
		// another mode waiting for the gate ends this mode's dial once it has
		// stalled, and a better one its connection once it has connected beside
		// it (platform_h3_gate.go)
		attemptCtx, attemptConnected, releaseAttempt, acquired := self.h3Gate.Acquire(ctx, ptMode)
		if !acquired {
			releaseReconnect()
			cancelConnect()
			return
		}
		if standDown, _ := self.standDown(ptMode); standDown {
			releaseAttempt()
			releaseReconnect()
			cancelConnect()
			continue
		}
		// the dial's memory, from the owner's dial ledger, waiting its turn
		// while the ledger is full (transport_dial_memory.go). The wait ends
		// with the gate's lease too: another mode that takes the gate needs no
		// memory of this dial
		releaseDialMemory, dialMemoryWait := self.waitDialMemory(attemptCtx, ptMode)
		if dialMemoryWait != dialWaitElapsed {
			releaseAttempt()
			releaseReconnect()
			cancelConnect()
			if ctx.Err() != nil {
				return
			}
			continue
		}
		if self.kicked(kickGeneration) {
			// a kick during the wait: the dial is made on the new path now
			self.noteKick()
			kickGeneration = self.kickGeneration.Load()
		}

		// a kick cancels the dial, as in the h1 loop; the connection keeps
		// the context until this iteration ends
		dialCtx, cancelDial := context.WithCancel(attemptCtx)
		// where the QUIC hold records the candidates it refuses, which the
		// wait after a dial it refused entirely reads
		quicRefusals := &quicDialRefusals{}
		dialCtx = context.WithValue(dialCtx, quicDialRefusalsContextKey{}, quicRefusals)
		// the packets the system had no room for (transport_send_room.go)
		sendRoom := newCarrierSendRoom(self.routeManager)
		dialCtx = withCarrierSendRoom(dialCtx, sendRoom)
		moveAttempt = nil
		if ptMode == TransportModeH3 {
			moveAttempt = self.moveDialAttempt(moveTargetAttempted)
		}
		connStream, err := func() (*ConnStream, error) {
			// the kick watch ends when the dial returns, and also when it
			// panics
			defer self.cancelOnKick(kickGeneration, cancelDial)()
			if self.log.V(2).Enabled() {
				return TraceWithReturnError(fmt.Sprintf("[t]connect %s", clientId), func() (*ConnStream, error) {
					return connect(dialCtx)
				})
			}
			return connect(dialCtx)
		}()
		releaseReconnect()
		releaseDialMemory()
		// a kick during the dial: the attempt was made on the path that changed
		kickedDuringDial := self.kicked(kickGeneration)
		if err != nil {
			attemptCanceled := attemptCtx.Err() != nil
			if cause := context.Cause(attemptCtx); errors.Is(cause, errQuicDialStalled) {
				// the gate ended a dial that heard nothing: a failure of its
				// path, unlike the cancel of a dial that was superseded
				attemptCanceled = false
				err = cause
				// the mode it ended for has the gate first, and this one is
				// back by the time that mode's dial can stall
				reconnect = NewReconnect(self.settings.H3DnsRaceStallTimeout)
			}
			cancelDial()
			releaseAttempt()
			if errors.Is(err, errQuicHeld) {
				// the QUIC hold refused every candidate, so nothing was
				// dialed: no failure, and no dial until the hold changes
				// (quic_unanswered_hold.go) or the network does
				wait := dialWaitKicked
				if !kickedDuringDial {
					wait = self.waitQuicHold(ctx, ptMode, quicServerName, quicRefusals, kickGeneration)
				}
				switch wait {
				case dialWaitClosed:
					return
				case dialWaitKicked:
					self.noteKick()
					hadConnection = true
					afterKick = true
				}
				continue
			}
			// a hold cancels the dial through the kick monitor (see the h1
			// loop): no failure
			heldDuringDial := self.heldNow()
			// a dial this transport's teardown, a network change or a hold
			// canceled says nothing about the move target either
			closing := false
			select {
			case <-ctx.Done():
				closing = true
			default:
			}
			if !closing && !attemptCanceled && !kickedDuringDial && !heldDuringDial && moveAttempt.dialedTargets() {
				moveTargetAttempted = moveTargetAttempted || moveAttempt.dial != nil
				self.noteMoveDialFailed(moveAttempt, ptMode, err)
			}
			// the platform may close for the client limit or refuse the
			// credential right after the handshake, before the auth exchange
			// completes. That is no backend failure: the loop parks in
			// waitDialAdmission for the hold instead
			refusal := credentialRefusalCause(err)
			self.noteConnectionAuthorizationClose(ptMode, auth.ByJwt, authorizationCloseCause(err))
			if keyExchangeRefused(err) {
				self.noteKeyExchangeRefusal(ptMode)
			}
			if isClientLimitCloseError(err) {
				self.noteClientLimitClose(ptMode, auth.ProvideIntent, clientLimitResetGeneration)
				hadConnection = true
				continue
			}
			// a canceled dial is local teardown -- this transport or its owner
			// shutting down mid-connect -- not a backend signal. Without this
			// carve-out, closing a multi-client window cancels many transports
			// at once and the burst of canceled dials trips the degraded
			// threshold with fresh timestamps, so the NEXT session starts
			// gated. The contract OOB path makes the same carve-out on
			// client.Done. A dial the network change canceled, or left on a
			// path that went away, says nothing about the backend either, and
			// neither does one a hold canceled.
			if ctx.Err() == nil && refusal == 0 && !kickedDuringDial && !heldDuringDial {
				if !attemptCanceled {
					self.noteDialFailure(ptMode, err)
					// the h3 resolve error reaches here typed, unlike the
					// h1 strategy's exhaustion
					self.noteDialError(err)
				}
			}
			self.logAuthError(clientId, ptMode, err)
			if kickedDuringDial {
				// network changed during the dial: retry now over the new
				// path on the reconnect fast path, without the backoff
				self.noteKick()
				hadConnection = true
				afterKick = true
				continue
			}
			// a dial the platform refused waits out the platform, not the
			// network (transport_refusal_hold.go)
			refused := platformDialRefused(err) || refusal != 0
			if refused {
				runner.set(platformRunnerRefused)
			}
			switch self.waitDialRetry(ctx, self.dialRetryAfter(ptMode, reconnect, err), refused || platformRateLimited(err), kickGeneration) {
			case dialWaitClosed:
				return
			case dialWaitKicked:
				// network changed: retry now over the new path and take
				// the reconnect fast path (see the h1 loop above)
				self.noteKick()
				hadConnection = true
				afterKick = true
			}
			// after the backoff, or a hold: admission runs again (see the
			// h1 loop above)
			continue
		}

		// auth succeeded: the backend is reachable
		self.noteDialSuccess()
		if kickedDuringDial {
			// the dial completed just as the network changed: replace it now
			// (see the h1 loop above)
			connStream.attempt.close()
			cancelDial()
			releaseAttempt()
			hadConnection = true
			afterKick = true
			continue
		}
		// the handshake and the auth are done: a better mode may dial beside
		// this connection from here, and this one takes the gate over from the
		// connection it dialed beside, once that has closed
		attemptConnected()
		connectedTime := time.Now()
		// this mode carrying is what lets the network hold another QUIC mode
		// (transport_h3_path_hold.go)
		carrierToken := self.h3PathHold().noteCarrierUp(self.h3PathHoldKey(ptMode), pathHoldGeneration, connectedTime)

		conn := connStream.conn
		stream := connStream.stream
		streamWriter := connStream.streamWriter

		// set when a hold, not the platform or the path, closed the connection
		var closedByHold atomic.Bool
		// set when a stream read or write outlived its deadline, which a path
		// gone silent ends a connection with before QUIC's idle timeout does
		var pathTimedOut atomic.Bool
		// set once a frame or datagram arrived after the auth
		var peerHeard atomic.Bool
		notePeerHeard := func() {
			// every read, the platform's heartbeats included, is the
			// carrier's receive evidence (transfer_route_carrier_receive.go)
			self.routeManager.noteCarrierReceive()
			if !peerHeard.Load() {
				peerHeard.Store(true)
			}
		}
		c := func() {
			// Keep the complete dial owner through success, including any
			// pre-socket DNS lease; copying only its socket/QUIC fields would
			// orphan the translation claim at this lifetime boundary.
			defer connStream.attempt.close()

			self.setModeAvailable(ptMode, true)
			defer self.setModeAvailable(ptMode, false)

			handleCtx, handleCancel := context.WithCancel(attemptCtx)
			defer handleCancel()

			notePathTimeout := func(err error) {
				if isPathTimeout(err) {
					pathTimedOut.Store(true)
				}
			}

			// The connection owns every worker it starts. Registration happens
			// synchronously before cleanup can Wait, and the outer wrapper keeps
			// panic rescue handlers inside the owned lifetime.
			var connectionWaitGroup sync.WaitGroup
			startConnectionWorker := func(run func(), handlers ...any) {
				connectionWaitGroup.Add(1)
				go func() {
					defer connectionWaitGroup.Done()
					HandleError(run, handlers...)
				}()
			}

			// a network-change kick closes this connection so the loop
			// re-dials over the new path immediately (see Kick), and a hold of
			// the owner or the family, or a client limit hold, closes it with
			// the rest of the client (transport_client_limit.go). closing the
			// QUIC connection is what unblocks a reader/writer parked in a
			// stream call that handleCancel alone cannot wake. Armed from the
			// iteration's generation, as in the h1 loop.
			kick := self.kickedSince(kickGeneration)
			startConnectionWorker(func() {
				self.runConnectionWatch(handleCtx, kick, func(reason string) {
					// a network change close with no kick is a hold's (see the
					// h1 loop)
					if reason != connectionCloseNetworkChange || !self.kicked(kickGeneration) {
						closedByHold.Store(true)
					}
					handleCancel()
					connStream.attempt.closeConn(reason)
				})
			})

			framer := NewFramer(self.framerSettings)
			// The negotiated delay header rides every stream frame and DATAGRAM
			// message of this generation (transport_delay_h3.go); nil keeps the
			// legacy wire. The flush is deferred first so it runs after the
			// teardown below has joined every lane.
			var delayH3 *TransportDelayH3
			var streamFraming h3StreamFraming = framer
			if connStream.useTransportDelay {
				delayH3 = newTransportDelayH3(
					newTransportDelay(
						self.settings.TransportDelay,
						clientId,
						transportTypeFromMode(ptMode),
						self.routeManager.publishTransportDelayStats,
					),
					self.framerSettings,
				)
				defer delayH3.flush()
				streamFraming = delayH3
			}
			delayHeaderByteCount := delayH3.HeaderByteCount()
			var datagramFragmenter *H3DatagramFragmenter
			var datagramReassembler *H3DatagramReassembler
			if connStream.useH3Datagrams {
				var datagramErr error
				datagramFragmenter, datagramErr = NewH3DatagramFragmenter(
					self.h3DatagramSettings,
					self.h3DatagramStats,
				)
				if datagramErr != nil {
					self.log.Infof("[t]H3 DATAGRAM sender init error = %s\n", datagramErr)
					return
				}
				datagramReassembler, datagramErr = NewH3DatagramReassembler(
					self.h3DatagramSettings,
					self.h3DatagramReassemblyBudget,
					self.h3DatagramStats,
				)
				if datagramErr != nil {
					self.log.Infof("[t]H3 DATAGRAM receiver init error = %s\n", datagramErr)
					return
				}
				defer datagramReassembler.Close()
			}

			var readCounter atomic.Uint64
			var writeCounter atomic.Uint64
			// The route selector classifies the exact message accepted by this H3
			// generation. Keep the live QUIC DATAGRAM ceiling atomic because Transfer
			// reads it on its sender goroutine while the carrier writer lowers it
			// after synchronous DatagramTooLarge feedback.
			var maxDatagramByteCount atomic.Int64
			maxDatagramByteCount.Store(
				int64(initialH3DatagramPathByteCount(
					self.h3DatagramSettings.TargetDatagramByteCount,
					connStream.sendDatagram,
				)),
			)

			sendPlaces := newSendPlaces(self.settings.smallSendPlaceCount())
			send := sendPlaces.newQueue()
			// Stream-only H3 retains its bounded burst queue. Hybrid H3
			// gives the existing bounded queue to DATAGRAM while the reliable stream
			// route is unbuffered: its reader may retain exactly one already-read
			// frame, so splitting lane metadata cannot double payload retention.
			reliableReceiveBufferSize, unreliableReceiveBufferSize :=
				platformH3ReceiveRouteBufferSizes(
					self.h3TransportBufferSize(),
					connStream.useH3Datagrams,
				)
			reliableReceive := make(chan []byte, reliableReceiveBufferSize)
			var unreliableReceive chan []byte
			if connStream.useH3Datagrams {
				unreliableReceive = make(chan []byte, unreliableReceiveBufferSize)
			}

			drain := func(c chan []byte, lane messageRoom) {
				for {
					select {
					case message, ok := <-c:
						if !ok {
							return
						}
						returnLaneMessage(message, lane)
					default:
						return
					}
				}
			}

			// the platform can route any destination,
			// since every client has a platform transport
			var sendTransport Transport
			var receiveTransport Transport
			if self.settings.TransportGenerator != nil {
				sendTransport, receiveTransport = self.settings.TransportGenerator()
			} else {
				transportType := transportTypeFromMode(ptMode)
				sendTransport = NewSendGatewayTransportWithType(transportType)
				receiveTransport = NewReceiveGatewayTransportWithType(transportType)
			}

			sendCarrierProperties := TransferCarrierProperties{sendPlaces: sendPlaces, sendRoom: sendRoom}
			if connStream.useH3Datagrams {
				sendCarrierProperties.Unreliable = true
				sendCarrierProperties.UnreliableFlowIsolation = true
				sendCarrierProperties.UnreliableFlowReserve = true
				sendCarrierProperties.unreliableForMessageByteCount = func(messageByteCount int) bool {
					// the delay header rides inside the envelope
					return self.h3DatagramSettings.UseDatagramForPathWithHeader(
						messageByteCount,
						int(maxDatagramByteCount.Load()),
						delayHeaderByteCount,
					)
				}
			}
			self.routeManager.UpdateTransportWithProperties(
				sendTransport,
				[]Route{send},
				sendCarrierProperties,
			)
			if self.settings.SendRouteObserver != nil {
				self.settings.SendRouteObserver(sendTransport, send, true)
			}
			platformOwner := newPlatformReceiveOwner(clientId, handleCtx.Done(), conn.Context().Done(), connStream.verifiedPlatform)
			self.routeManager.UpdateTransportWithProperties(
				receiveTransport,
				[]Route{reliableReceive},
				TransferCarrierProperties{
					ReceiveReliability: CarrierReliabilityReliable,
					platformReceive:    platformOwner.provenance(platformReceiveH3Stream),
					sendRoom:           sendRoom,
				},
			)
			var unreliableReceiveTransport Transport
			if unreliableReceive != nil {
				unreliableReceiveTransport = newReceiveLaneTransport(receiveTransport)
				self.routeManager.UpdateTransportWithProperties(
					unreliableReceiveTransport,
					[]Route{unreliableReceive},
					TransferCarrierProperties{
						ReceiveReliability: CarrierReliabilityUnreliable,
						platformReceive:    platformOwner.provenance(platformReceiveH3Datagram),
						sendRoom:           sendRoom,
					},
				)
			}
			// a connection an extender relays is published for exactly its
			// lifetime, as the h1 loop does (transport_move.go)
			relayed := connStream.attempt.relayed
			releaseRelayedConnection := self.holdRelayedConnection(relayed)
			// a move's replacement arrives at its target with this connection,
			// noted before the connection is published and published after
			// it, as the h1 loop does (transport_move.go)
			if moveAttempt.dialedTargets() {
				moveTargetAttempted = moveTargetAttempted || moveAttempt.dial != nil
			}
			publishMoveArrival := self.noteMoveDialArrived(moveAttempt, relayed)
			self.setRegistered(true)
			publishMoveArrival()
			self.notePlacementDialConnected(moveAttempt, relayed, netip.Addr{})

			defer func() {
				platformOwner.retire()
				self.setRegistered(false)
				releaseRelayedConnection()
				self.routeManager.RemoveTransport(sendTransport)
				if self.settings.SendRouteObserver != nil {
					self.settings.SendRouteObserver(sendTransport, send, false)
				}
				self.routeManager.RemoveTransport(receiveTransport)
				if unreliableReceiveTransport != nil {
					self.routeManager.RemoveTransport(unreliableReceiveTransport)
				}
				if self.settings.afterRoutesRemovedForTest != nil {
					self.settings.afterRoutesRemovedForTest()
				}
				handleCancel()
				// Like the websocket path, break blocked socket I/O before
				// joining every owned connection worker.
				connStream.attempt.closeConn("transport teardown")
				// closeConn returns once the connection is closed, and
				// the first close wins its cause: the platform's client limit
				// close reads here whichever worker saw it first
				self.noteConnectionAuthorizationClose(ptMode, auth.ByJwt, authorizationCloseCause(context.Cause(conn.Context())))
				if isClientLimitCloseError(context.Cause(conn.Context())) {
					self.noteClientLimitClose(ptMode, auth.ProvideIntent, clientLimitResetGeneration)
				}
				connectionWaitGroup.Wait()
				// Route removal and the worker join leave no producer that can
				// enqueue after these deterministic pooled-message drains.
				drain(send, sendPlaces)
				drain(reliableReceive, (*platformH1RetainedLane)(nil))
				if unreliableReceive != nil {
					drain(unreliableReceive, (*platformH1RetainedLane)(nil))
				}
			}()
			// Hybrid H3 dispatches the two physical lanes before either writer can
			// block: the stream's queue has room for every message with a place, so
			// none that goes through the stream keeps a DATAGRAM behind it waiting.
			// Legacy stream-only H3 consumes the published route directly.
			var streamSend chan []byte
			streamInput := (<-chan []byte)(send)
			if connStream.useH3Datagrams {
				streamSend = sendPlaces.newQueue()
				streamInput = streamSend
			}

			// Allocated only if this generation actually selects the reliable data
			// lane. A small-message-only hybrid keeps the former DATAGRAM memory
			// profile instead of pinning the stream batch eagerly. One writer
			// calls this at a time, so both buffers are reused across batches.
			var writeBatchStorage []byte
			var messageStorage [][]byte
			writeBatchMaxByteCount := max(0, self.settings.H3StreamWriteBatchMaxByteCount)
			writeReadySendBatch := func(
				firstMessage []byte,
			) (sendOpen bool, pendingMessage []byte, err error) {
				if messageStorage == nil {
					messageStorage = make([][]byte, max(1, self.settings.H3StreamWriteBatchMaxMessageCount))
				}
				messages := messageStorage[:1]
				messages[0] = firstMessage
				// each frame takes its length prefix and any delay header
				batchByteCount := len(firstMessage) + 4 + delayHeaderByteCount
				sendOpen = true
			drainReady:
				for len(messages) < cap(messages) {
					select {
					case <-handleCtx.Done():
						sendOpen = false
						break drainReady
					case message, ok := <-streamInput:
						if !ok {
							sendOpen = false
							break drainReady
						}
						framedByteCount := len(message) + 4 + delayHeaderByteCount
						if writeBatchMaxByteCount < batchByteCount+framedByteCount {
							pendingMessage = message
							break drainReady
						}
						messages = append(messages, message)
						batchByteCount += framedByteCount
					default:
						break drainReady
					}
				}

				writeDeadline := time.Now().Add(time.Duration(slowMultiple) * self.settings.WriteTimeout)
				streamWriter.SetWriteDeadline(writeDeadline)
				self.h3StreamDeadlineInstalledForTest(true, writeDeadline)
				if self.settings.beforeH3StreamWriteForTest != nil {
					self.settings.beforeH3StreamWriteForTest()
				}
				if writeBatchStorage == nil {
					writeBatchStorage = make([]byte, writeBatchMaxByteCount)
				}
				err = streamFraming.WriteBatchWithStorage(
					streamWriter,
					messages,
					writeBatchStorage,
				)
				if err == nil && self.settings.afterH3StreamIoForTest != nil {
					self.settings.afterH3StreamIoForTest(true)
				}
				if err == nil {
					writeCounter.Add(uint64(len(messages)))
					for _, message := range messages {
						if connStream.useH3Datagrams {
							self.h3DatagramStats.RecordStreamSent(len(message))
						}
						if self.settings.H3SendLaneObserver != nil {
							self.settings.H3SendLaneObserver(message, false)
						}
					}
				}
				for _, message := range messages {
					returnLaneMessage(message, sendPlaces)
				}
				// the next batch reuses the storage; hold no returned message
				clear(messages)
				return
			}
			sendDatagramMessage := func(message []byte) (useStream bool, sendErr error) {
				currentMaxDatagramByteCount := int(maxDatagramByteCount.Load())
				var nextMaxDatagramByteCount int
				if delayH3 != nil {
					useStream, nextMaxDatagramByteCount, sendErr = delayH3.SendHybrid(
						datagramFragmenter,
						message,
						currentMaxDatagramByteCount,
						connStream.sendDatagram,
					)
				} else {
					useStream, nextMaxDatagramByteCount, sendErr = datagramFragmenter.SendHybrid(
						message,
						currentMaxDatagramByteCount,
						connStream.sendDatagram,
					)
				}
				if nextMaxDatagramByteCount != currentMaxDatagramByteCount {
					maxDatagramByteCount.Store(int64(nextMaxDatagramByteCount))
				}
				return useStream, sendErr
			}
			logH3WriteError := func(err error) {
				if ok, suppressed := shouldLogWriteErr(); ok {
					if suppressed > 0 {
						self.log.Infof("[ts]%s-> error = %s (%d suppressed)\n", clientId, err, suppressed)
					} else {
						self.log.Infof("[ts]%s-> error = %s\n", clientId, err)
					}
				} else if v := self.log.V(1); v.Enabled() {
					v.Infof("[ts]%s-> error = %s\n", clientId, err)
				}
			}

			if self.canBeSuperseded(ptMode) {
				startConnectionWorker(func() {
					self.runInactiveDrain(
						handleCtx,
						ptMode,
						&readCounter,
						&writeCounter,
						handleCancel,
					)
				}, handleCancel)
			}

			startConnectionWorker(func() {
				defer func() {
					// the lane dispatcher closes the handoff only once the
					// connection ends, so a writer that fails ends it before
					// it waits for that close
					handleCancel()
					if streamSend != nil {
						for message := range streamSend {
							returnLaneMessage(message, sendPlaces)
						}
					}
				}()

				// writes only note their time; the timer re-arms when it fires
				pinger := self.newWriterPingPacer()
				defer pinger.stop()

				var pendingMessage []byte
				defer func() {
					if pendingMessage != nil {
						returnLaneMessage(pendingMessage, sendPlaces)
					}
				}()
				for {
					message := pendingMessage
					pendingMessage = nil
					if message == nil {
						select {
						case <-handleCtx.Done():
							return
						case nextMessage, ok := <-streamInput:
							if !ok {
								return
							}
							message = nextMessage
						case <-pinger.timer.C:
							if !pinger.fired() {
								continue
							}
							writeDeadline := time.Now().Add(time.Duration(slowMultiple) * self.settings.WriteTimeout)
							streamWriter.SetWriteDeadline(writeDeadline)
							self.h3StreamDeadlineInstalledForTest(true, writeDeadline)
							// Reuse the reliable writer's scratch if already allocated;
							// heartbeat-only hybrid lanes keep their lazy memory shape.
							// A negotiated heartbeat is stamped like any stream write.
							err := streamFraming.WriteBatchWithStorage(streamWriter, [][]byte{nil}, writeBatchStorage)
							if err == nil && self.settings.afterH3StreamIoForTest != nil {
								self.settings.afterH3StreamIoForTest(true)
							}
							if err != nil {
								notePathTimeout(err)
								return
							}
							pinger.pinged()
							continue
						}
					}
					sendOpen, nextMessage, err := writeReadySendBatch(message)
					pendingMessage = nextMessage
					if err != nil {
						notePathTimeout(err)
						logH3WriteError(err)
						return
					}
					if !sendOpen {
						return
					}
					if self.log.V(2).Enabled() {
						self.log.Infof("[ts]%s->stream\n", clientId)
					}
					pinger.wrote()
				}
			}, handleCancel)

			if connStream.useH3Datagrams {
				startConnectionWorker(func() {
					defer handleCancel()
					defer close(streamSend)

					for {
						select {
						case <-handleCtx.Done():
							return
						case message, ok := <-send:
							if !ok {
								return
							}
							useDatagram := self.h3DatagramSettings.UseDatagramForPathWithHeader(
								len(message),
								int(maxDatagramByteCount.Load()),
								delayHeaderByteCount,
							)
							if useDatagram {
								useStream, err := sendDatagramMessage(message)
								if err != nil {
									returnLaneMessage(message, sendPlaces)
									logH3WriteError(err)
									return
								}
								if !useStream {
									if self.settings.H3SendLaneObserver != nil {
										self.settings.H3SendLaneObserver(message, true)
									}
									returnLaneMessage(message, sendPlaces)
									writeCounter.Add(1)
									if self.log.V(2).Enabled() {
										self.log.Infof("[ts]%s->datagram\n", clientId)
									}
									continue
								}
							}
							streamSend <- message
						}
					}
				}, handleCancel)
			}

			offerRoutedMessage := func(
				message []byte,
				reliability CarrierReliability,
				receive chan<- []byte,
			) bool {
				// a reader held here leaves its next frame waiting for a local
				// reason, which censors that frame's delay sample
				var handoffStartTime time.Time
				if delayH3 != nil {
					handoffStartTime = time.Now()
				}
				open, delivered := self.offerReceive(
					handleCtx.Done(),
					ptMode,
					reliability,
					receive,
					message,
				)
				if delayH3 != nil {
					delayH3.NoteHandoff(reliability, time.Since(handoffStartTime))
				}
				if delivered {
					readCounter.Add(1)
					if self.settings.afterH3ReceiveEnqueueForTest != nil {
						self.settings.afterH3ReceiveEnqueueForTest(message)
					}
					if self.log.V(2).Enabled() {
						self.log.Infof("[tr]%s<-\n", clientId)
					}
				}
				return open
			}

			if connStream.useH3Datagrams {
				// A DATAGRAM reader held on a full route is not in
				// ReceiveDatagram, whose error otherwise says that the connection
				// is over, and a stream reader held beside it doesn't hear it
				// either. The connection's own end does it for both, whoever
				// closed it.
				stopConnectionEnd := context.AfterFunc(conn.Context(), handleCancel)
				defer stopConnectionEnd()

				// Authentication, liveness, and routed frames above the hybrid
				// threshold share the reliable stream. The single stream reader
				// remains independent from the DATAGRAM receive pump below. Clear
				// the authentication deadline: DATAGRAM activity is invisible to a
				// stream read deadline, so keeping an application deadline here can
				// tear down an otherwise active QUIC connection when the stream is
				// legitimately idle. QUIC's connection-level idle timeout still
				// detects a dead peer, and closing the connection unblocks this read.
				startConnectionWorker(func() {
					defer func() {
						handleCancel()
						close(reliableReceive)
					}()
					if err := stream.SetReadDeadline(time.Time{}); err != nil {
						return
					}
					for {
						message, err := streamFraming.Read(stream)
						if err != nil {
							return
						}
						notePeerHeard()
						if len(message) != 0 {
							self.h3DatagramStats.RecordStreamReceived(len(message))
							if !offerRoutedMessage(
								message,
								CarrierReliabilityReliable,
								reliableReceive,
							) {
								return
							}
							continue
						}
						MessagePoolReturn(message)
						datagramReassembler.Expire(time.Now())
					}
				}, handleCancel)
			}

			startConnectionWorker(func() {
				defer func() {
					if self.settings.beforeReceiveWorkerCleanupForTest != nil {
						self.settings.beforeReceiveWorkerCleanupForTest()
					}
					handleCancel()
					if unreliableReceive != nil {
						close(unreliableReceive)
					} else {
						close(reliableReceive)
					}
				}()

				for {
					select {
					case <-handleCtx.Done():
						return
					default:
					}

					var message []byte
					if connStream.useH3Datagrams {
						if delayH3 != nil {
							// a DATAGRAM already queued gives no delay sample
							delayH3.beginDatagramRead()
						}
						datagram, err := conn.ReceiveDatagram(handleCtx)
						if err != nil {
							return
						}
						notePeerHeard()
						if delayH3 != nil {
							message = delayH3.Accept(datagramReassembler, datagram, time.Now())
						} else {
							message = datagramReassembler.Accept(datagram, time.Now())
						}
						// the fragment is copied into the message: its buffer
						// goes back to the connection (quic-go's
						// Conn.ReleaseDatagram)
						conn.ReleaseDatagram(datagram)
						if message == nil {
							continue
						}
					} else {
						readDeadline := time.Now().Add(time.Duration(slowMultiple) * self.settings.ReadTimeout)
						stream.SetReadDeadline(readDeadline)
						self.h3StreamDeadlineInstalledForTest(false, readDeadline)
						var err error
						message, err = streamFraming.Read(stream)
						if err == nil && self.settings.afterH3StreamIoForTest != nil {
							self.settings.afterH3StreamIoForTest(false)
						}
						if err != nil {
							notePathTimeout(err)
							self.log.Infof("[tr]%s<- error = %s\n", clientId, err)
							return
						}
						notePeerHeard()
						if 0 == len(message) {
							// ping
							if self.log.V(2).Enabled() {
								self.log.Infof("[tr]ping %s<-\n", clientId)
							}
							MessagePoolReturn(message)
							continue
						}
					}
					reliability := CarrierReliabilityReliable
					receive := (chan<- []byte)(reliableReceive)
					if unreliableReceive != nil {
						reliability = CarrierReliabilityUnreliable
						receive = unreliableReceive
					}
					if !offerRoutedMessage(message, reliability, receive) {
						return
					}
				}
			}, func() {
				handleCancel()
				if unreliableReceive != nil {
					close(unreliableReceive)
				} else {
					close(reliableReceive)
				}
			})

			select {
			case <-handleCtx.Done():
			}
		}
		reconnect = NewReconnect(self.settings.ReconnectTimeout)
		if self.log.V(2).Enabled() {
			Trace(fmt.Sprintf("[t]connect run %s", clientId), c)
		} else {
			c()
		}
		cancelDial()
		releaseAttempt()
		// a connection whose path went silent right after its handshake counts
		// toward holding the mode on this network, and one that outlived that
		// ends the holds; one whose peer was heard until its end showed that
		// the mode carries (transport_h3_path_hold.go)
		silent := pathTimedOut.Load() || isPathTimeout(context.Cause(conn.Context()))
		self.noteH3ConnectionEnd(ptMode, pathHoldGeneration, h3ConnectionEnd{
			lifetime:      time.Since(connectedTime),
			idleTimeout:   newPlatformQuicConfig(self.settings, slowMultiple).MaxIdleTimeout,
			silent:        silent,
			closedLocally: closedByHold.Load() || self.kicked(kickGeneration) || ctx.Err() != nil,
		})
		self.h3PathHold().noteCarrierDown(carrierToken, peerHeard.Load() && !silent, time.Now())
		// the connection ran and died: the next dial is a reconnect, unless a
		// hold closed it (see the h1 loop above)
		hadConnection = !closedByHold.Load()
		if self.kicked(kickGeneration) {
			// a network change closed this connection: re-dial now over the
			// new path (see the h1 loop above)
			hadConnection = true
			afterKick = true
			continue
		}

		switch self.waitDial(ctx, reconnect.After(), kickGeneration) {
		case dialWaitClosed:
			return
		case dialWaitKicked:
			// a kick arriving after the connection already died skips the
			// residual backoff — the fast-path re-dial starts now (see the
			// h1 loop above)
			hadConnection = true
			afterKick = true
		case dialWaitHeld:
			hadConnection = false
		}
	}
}

// Close cancels the transport and returns without waiting for its workers, so
// a callback the transport runs may call it; see Done and CloseAndWait for the
// join.
func (self *PlatformTransport) Close() {
	self.cancel()
	// unsubscribe eagerly (idempotent; the run loop's deferred unsubscribe
	// also fires) so a NetworkChanged broadcast racing Close cannot kick a
	// transport whose owner already considers it dead.
	if self.unsubNetworkChange != nil {
		self.unsubNetworkChange()
	}
	if self.unsubAlwaysUseExtenders != nil {
		self.unsubAlwaysUseExtenders()
	}
}

// Closes after every mode runner and connection worker has released route,
// socket, channel, and pooled-message ownership, and a pinned transport's
// family hold watcher has returned. Close remains nonblocking.
func (self *PlatformTransport) Done() <-chan struct{} {
	return self.done
}

// CloseAndWait cancels the transport and joins its owned mode runners and, on
// a pinned transport, its family hold watcher. The caller's context is only a
// liveness bound; cancellation continues after it returns. A callback the
// transport runs must not call it: the join would wait for that callback.
func (self *PlatformTransport) CloseAndWait(ctx context.Context) error {
	self.Close()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-self.done:
		return nil
	}
}

func connectHost(platformUrl string) (string, error) {
	u, err := url.Parse(platformUrl)
	if err != nil {
		return "", err
	}
	return u.Hostname(), nil
}
