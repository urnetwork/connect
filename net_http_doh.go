package connect

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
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
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/idna"
	"maps"

	"golang.org/x/net/http2"
	// "github.com/urnetwork/glog"
)

// FIXME DoH certs need to be included in the pinned certs

// The defaults of the DohSettings fields that name them, read through the settings
// everywhere else, and what has no setting of its own.
const (
	// dohServerWeightFloor (ServerWeightFloor) keeps every server a small chance of being tried first (exploration), so
	// a server that recovers can climb back even after a streak of failures.
	dohServerWeightFloor = 0.05
	// maxDohResponseBytes (ResponseMaxByteCount) caps a DoH response body read (a memory guard); a real DNS answer is tiny
	// (typically <1 KiB, a few KiB for dnssec-heavy or ech/https records), so this only bounds a
	// hostile or broken server. It doubles as the per-request reservation unit against the dns
	// memory target, so the target divided by this is the guaranteed-parallelism floor.
	maxDohResponseBytes = 16 * 1024
	// dohStaleServeBound (StaleServeBound) is how long past its expiration a resolved answer may still be served
	// when a FRESH resolution fails (RFC 8767 serve-stale). The failure this exists for is exit
	// failover: DNS is the one dependency every new connection shares, and the moment every
	// resolver path is briefly unreachable (the tunnel re-racing onto a new exit) is exactly the
	// moment a burst of resolutions arrives — answering SERVFAIL then makes DNS the reason the
	// failover looks broken. Failover completes in seconds-to-a-minute, so 5 minutes covers it
	// with margin while keeping the worst-case staleness far below the RFC's permitted days —
	// an address that was correct 5 minutes ago is overwhelmingly still correct, and a wrong one
	// costs one failed connect followed by a re-resolve. Stale answers are only served when the
	// fresh resolve FAILS (resolver failure / non-authoritative empty), never over an
	// authoritative answer (records or NXDOMAIN/NODATA), and retained entries stay subject to
	// the CacheMaxEntries cap in pruneCacheLocked, so the bound adds no unmetered memory.
	dohStaleServeBound = 5 * time.Minute
	// dohQueryReserveByteCount is the dns memory target reservation held for the lifetime of one
	// in-flight DoH HTTP request (the response read cap; the request wire and goroutine are noise
	// next to it)
	dohQueryReserveByteCount = maxDohResponseBytes
	// dohConnReserveByteCount is the dns memory target charge of one connection a DoH cache's
	// http clients dial, from before its dial until it closes (dohCacheLifecycle.connDialContext).
	// A dial whose tcp or tls handshake waits on a tunnel that carries nothing yet retains 38-45
	// KB with the request that waits for it (128 at once): its goroutines' stacks, its tls client
	// state and, through the tun, its race workers and gVisor endpoint. The pooled connection it
	// becomes holds the same charge while it stays open, for its HTTP/2, tls and net/http state,
	// about 32 KB, and its read loop (TestMemoryBoundIosDnsPooledConnectionsFitTheDnsLedger).
	dohConnReserveByteCount = 48 * 1024
	// dohClosedConnByteCount is what a closed DoH connection counts beside the dns memory target
	// (MemoryTarget.CountBeside) while the tun's stack still holds its socket
	// (TunTcpConn.AfterRelease): the endpoint, its port and its unacknowledged segments, 11.0 KB
	// each at 525 of them on a tunnel that carried nothing.
	dohClosedConnByteCount = 12 * 1024
	// dnsLookupReserveByteCount (DnsLookupReserveByteCount) is the dns memory target reservation for one plain-dns LookupIP
	// (small udp/tcp exchanges via net.Resolver, no doh response body)
	dnsLookupReserveByteCount = 4 * 1024
	// dohSeedMaxScore (ServerSeedMaxScore) clamps a persisted per-server score on seed (see serverStats.seed): high
	// enough to make the last session's fastest server the clear first pick, low enough that a
	// few live successes on another server can overturn a stale ordering.
	dohSeedMaxScore = 8.0
	// dohWarmDomain is the benign, universally-answered name Warm queries to open a server
	// connection (TCP+TLS+h2) ahead of the first real lookup. The answer is never cached.
	dohWarmDomain = "example.com"
)

func DefaultDohSettings() *DohSettings {
	return &DohSettings{
		ConnectSettings: *DefaultConnectSettings(),
		// both families: every resolver list below is consulted and, for DoH,
		// each operator's v4 and v6 endpoint is raced as a pair (see
		// dohLaunchWaves). A caller that knows its path carries one family
		// pins 4 or 6.
		IpVersion:      0,
		MissExpiration: 300 * time.Second,
		// an uncorroborated nxdomain is asked again soon (see LoneMissExpiration)
		LoneMissExpiration: 30 * time.Second,
		LocalExpiration:    300 * time.Second,
		MinCacheTtl:        30 * time.Second,
		// room for one plain udp query round, at the end of a deadline as
		// short as the platform websocket's 5s, while DoH keeps the larger part
		BootstrapPlainDnsReserve: 2 * time.Second,
		// a bootstrap name's plain answer is asked of DoH again within a minute
		BootstrapPlainDnsExpiration: 60 * time.Second,
		// per doh cache, so scaled by the memory budget
		CacheMaxEntries: MemoryScaledCount(4096, 512),
		// 2 MiB at the reference budget, 1 MiB on the 32-MiB iOS tunnel:
		// about 2,000 single-address answers, or 600 full raw responses
		CacheMaxByteCount:         MemoryScaledByteCount(mib(2), kib(256)),
		MaxConcurrentResolutions:  64,
		MaxConcurrentHttpRequests: 16,
		// hedged requests, conditioned on load: an ISOLATED query (in-flight
		// below DohServerRaceMaxInFlight) races its fanned-out servers
		// immediately (stagger 0) — completing at the min of the raced rtts,
		// so a just-died first pick costs the surviving server's rtt
		// (measured 812ms -> 67ms worst case). A BURST (page load, first
		// load) keeps the stagger: racing a burst doubles the stream volume
		// on the single shared h2 connection through the (cold) tunnel at
		// exactly the wrong moment — measured as a real first-load
		// regression on device. See PACKETRESEARCH1 §11.
		DohServerStagger:         750 * time.Millisecond,
		DohServerWarmStagger:     100 * time.Millisecond,
		DohServerRaceMaxInFlight: 4,
		DohServerHedgeReserve:    4,
		// it applies only to settings with lead servers: the control names'
		// when a user named a server or the ingress country has presets,
		// never the tunnel's. Two, one for each question of a dial's lookup
		// (owner, 2026-12-19)
		DohServerLeadReserve: 2,
		// the warm probe that proves the new path, and one question beside
		// it; a cache whose owner never reports a network change never opens
		// them
		NetworkChangeRecoverySlots: 2,
		// twice the in-tunnel HTTP/2 health check (10s idle + 5s ping, see
		// DefaultUpgradeMuxSettings): the connection a stalled exit holds is
		// closed well inside it, so the server's next fan-out dials anew, and
		// a server whose path recovers is soon tried first again
		DohServerStallDemotion: 30 * time.Second,
		// a resolver's key exchange is its operator's configuration, which
		// changes rarely: one refused handshake per plain server every ten
		// minutes finds the day it adds the hybrid, at no cost to a lookup
		// in between
		DohServerPlainHoldoff: 10 * time.Minute,
		// half of the tunnel resolver's 8s handshake timer (DnsUpgradeSettings.
		// DohTlsTimeout): a named handshake through a working path has the
		// server's hello in well under a second, so one that has not after
		// 4s is a dropped name, and the nameless retry still has as long
		NamedTlsTimeout: 4 * time.Second,
		// a pooled connection whose path died is found within 45s while
		// idle, at a ping every 30s
		Http2ReadIdleTimeout: 30 * time.Second,
		Http2PingTimeout:     15 * time.Second,
		// a ticket or two per configured server
		TlsSessionCacheCapacity: 16,
		// the dns flag day size: a response that fits one UDP/53 answer
		// (maxForwardedDnsResponse), about three address entries in memory
		CacheMaxResponseBytes:     1232,
		DnsResolverSettings:       DefaultDnsResolverSettings(),
		ResponseMaxByteCount:      maxDohResponseBytes,
		DnsLookupReserveByteCount: dnsLookupReserveByteCount,
		StaleServeBound:           dohStaleServeBound,
		ServerWindows: []time.Duration{
			5 * time.Minute,
			15 * time.Minute,
			60 * time.Minute,
		},
		ServerWeightFloor:  dohServerWeightFloor,
		ServerSeedMaxScore: dohSeedMaxScore,
	}
}

// dnsTargetHttpConcurrency returns the in-flight http request cap implied by
// a dns memory target's byte capacity (the capacity divided by
// reserveByteCount, the per-request reservation, which is the owning
// settings' `ResponseMaxByteCount`), or `fallback` when there is no target or
// no reservation. With a target, the count cap is a generous upper bound and
// the owner's byte target is the real limiter (see DohSettings.MemoryTarget).
func dnsTargetHttpConcurrency(targetByteCount ByteCount, reserveByteCount ByteCount, fallback int) int {
	if 0 < targetByteCount && 0 < reserveByteCount {
		return max(fallback, int(targetByteCount/reserveByteCount))
	}
	return fallback
}

// dnsTargetCacheEntries derives a resolver cache entry cap from a dns memory
// target's byte capacity: one entry per 4 KiB of target (roughly a tenth of
// the target in actual entry bytes), or `fallback` when there is no target
// The cache bytes of a DoH cache that is the given part (1/divisor) of an
// owner's dns memory target, or fallback without a target.
func dnsTargetCacheByteCount(targetByteCount ByteCount, fallback ByteCount, divisor ByteCount) ByteCount {
	if 0 < targetByteCount && 0 < divisor {
		return targetByteCount / divisor
	}
	return fallback
}

func dnsTargetCacheEntries(targetByteCount ByteCount, fallback int) int {
	if 0 < targetByteCount {
		return max(fallback, int(targetByteCount/kib(4)))
	}
	return fallback
}

// The headroom of an owner's dns memory target that the answers its DoH caches
// keep leave to its requests in flight (DohCache.storeLocked): a quarter of
// the capacity, which is what the mux leaves beside its caches' parts (the
// tunnel's half, the fallback's and the failover's eighths, NewUpgradeMux),
// and at least one request's reservation (dohQueryReserveByteCount), so the
// caches can never take the headroom a request waits for. One request's
// reservation for a target without a capacity, which keeps none
// (MemoryTarget.TryReserveLeaving).
func dohCacheTargetRequestByteCount(targetByteCount ByteCount) ByteCount {
	return max(dohQueryReserveByteCount, targetByteCount/4)
}

// The bytes of cached answers that a DoH cache keeps whatever its owner's dns
// memory target lacks: three eighths of the most it holds
// (DohSettings.CacheMaxByteCount), and a quarter of the target at most, for a
// cache whose own cap was not sized inside it. On the packet tunnel the mux's
// caches keep 384 KiB together, 256 of them the tunnel resolver's, some 500
// answers, and they fit the target beside its pipelines and request slots all
// taken.
//
// Answers are small, about half a KiB, and a page's questions count 16 KiB and
// more each while they are in flight. While the answers made room for all of
// that, a page of 200 names left none of the answers of the pages before it, and
// each of those asked for its names again. Work in flight is never refused for
// the target (owner 2026-12-19: count all, limit the big), so it needs no room
// from these. They are counted as every other answer is, and a clear of the
// cache drops them too. Zero without a byte cap, and for a target without a
// capacity, which refuses nothing.
func dohCacheKeptByteCount(cacheMaxByteCount ByteCount, targetByteCount ByteCount) ByteCount {
	return max(0, min(3*cacheMaxByteCount/8, targetByteCount/4))
}

// the resolver tries the following sequence until there is a found record:
// 1. if enable remote doh, remote doh
// 2. if enable local doh, local doh (host-dialed, e.g. a sidecar resolver)
// 3. if enable remote dns, remote dns
// 4. if enable local dns, local dns
//
// the remote doh servers are queried as RFC 8484 wire-format (application/dns-message) in a
// staggered, weighted-random order (see dohClient.queryResult); the first server to return records
// wins, and a built-in endpoint's policy-filtered response never does (see dohBuiltInEndpoints).
// a server addressed by ip is dialed under the name its operator serves DoH under, and its
// certificate verified against that name (DohTlsServerName); these all serve wire-format on :443.
// https://developers.cloudflare.com/1.1.1.1/encryption/dns-over-https/
//
// The defaults are Cloudflare, at both of its addresses (1.1.1.1 and 1.0.0.1, which guards
// against one address being blocked or hijacked but not against an operator-wide outage), and
// Quad9 at 9.9.9.10, its unfiltered service: the defaults do not filter (2026-11-08), so
// 9.9.9.9, Quad9's malware filter, is not among them. The operators interleave, so a list
// walked in order asks Quad9 second. DNS.SB (xTom GmbH, Düsseldorf) follows them at both of its
// addresses (owner decision 2026-11-09): it is unfiltered, keeps no query logs, sends no ECS and
// validates DNSSEC (research 2026-11-08); it is dialed under its DoH name, whose certificate
// outlives its address certificate by months (dohOperatorTlsNames). A third operator also means fewer lookups whose two picks both fail on a French
// exit once Quad9 leaves France on 2026-11-24. None of these lists, nor the regional ones
// (net_http_doh_regional.go), names Google Public DNS (owner decision 2026-11-08 for user
// privacy, support inbox 8236) or OpenDNS (it refuses French clients and has left Portugal and
// Belgium, answers blocks with ordinary records, forwards the client's /24 as ECS, and its free
// terms are marked expired). A user can still name any of them in their own settings.
func DefaultDnsResolverSettings() *DnsResolverSettings {
	return &DnsResolverSettings{
		EnableRemoteDoh:       true,
		EnableLocalDns:        true,
		DnsUpgradeMaskAddress: DefaultDnsUpgradeMaskAddress,
		// the v4 and v6 lists pair by operator (knownDohUrlPairs) and a
		// query races each pair as one wave (see dohLaunchWaves)
		RemoteDohUrlsIpv4: []string{
			"https://1.1.1.1/dns-query",         // Cloudflare
			"https://9.9.9.10/dns-query",        // Quad9, unfiltered
			"https://1.0.0.1/dns-query",         // Cloudflare
			"https://185.222.222.222/dns-query", // DNS.SB
			"https://45.11.45.11/dns-query",     // DNS.SB
		},
		RemoteDohUrlsIpv6: []string{
			"https://[2606:4700:4700::1111]/dns-query", // Cloudflare
			"https://[2620:fe::10]/dns-query",          // Quad9, unfiltered
			"https://[2606:4700:4700::1001]/dns-query", // Cloudflare
			"https://[2a09::]/dns-query",               // DNS.SB
			"https://[2a11::]/dns-query",               // DNS.SB
		},
		// remote plain-dns servers, dialed through the tunnel. remote dns
		// stays disabled by default for general resolution — while disabled,
		// the doh server names are the only names permitted to resolve over
		// it (see DohCache.resolve), so a hostname-form doh server never
		// leaks to the local resolver
		RemoteDnsIpv4: []string{
			"1.1.1.1",         // Cloudflare
			"9.9.9.10",        // Quad9, unfiltered
			"1.0.0.1",         // Cloudflare
			"185.222.222.222", // DNS.SB
			"45.11.45.11",     // DNS.SB
		},
		RemoteDnsIpv6: []string{
			"2606:4700:4700::1111", // Cloudflare
			"2620:fe::10",          // Quad9, unfiltered
			"2606:4700:4700::1001", // Cloudflare
			"2a09::",               // DNS.SB
			"2a11::",               // DNS.SB
		},
		// local plain-dns servers: host-side resolution, and the actual tunnel
		// resolver targets when the local-dns toggle is explicitly enabled. These
		// are independent of DnsUpgradeMaskAddress, which is only the destination
		// advertised to the OS while UpgradeMux owns plain DNS interception.
		LocalDnsIpv4: []string{
			"9.9.9.10",        // Quad9, unfiltered
			"1.1.1.1",         // Cloudflare
			"1.0.0.1",         // Cloudflare
			"185.222.222.222", // DNS.SB
			"45.11.45.11",     // DNS.SB
		},
		LocalDnsIpv6: []string{
			"2620:fe::10",          // Quad9, unfiltered
			"2606:4700:4700::1111", // Cloudflare
			"2606:4700:4700::1001", // Cloudflare
			"2a09::",               // DNS.SB
			"2a11::",               // DNS.SB
		},
	}
}

type DohSettings struct {
	ConnectSettings
	IpVersion      int
	MissExpiration time.Duration
	// How long an authoritative miss stays cached when one source alone
	// reported it, a DoH endpoint and its other-family sibling counting as one
	// source, and that source is a built-in endpoint (see dohBuiltInEndpoints),
	// instead of MissExpiration. Nothing corroborates such a miss: a resolver
	// withdrawing from a country, or a censor, may answer NXDOMAIN without an
	// extended dns error, and the default is short so the next lookup soon asks
	// again. A miss from a server the user chose is cached for MissExpiration.
	// Non-positive caches every miss for MissExpiration.
	LoneMissExpiration time.Duration
	LocalExpiration    time.Duration
	// MinCacheTtl floors the cache lifetime of a resolved record so very-low / zero-TTL records
	// don't re-resolve (a full fan-out) on nearly every query. 0 disables the floor.
	MinCacheTtl time.Duration
	// The last part of a cached address answer's lifetime, as a fraction of
	// it, in which a lookup the answer serves also has the name resolved again
	// in the background (see net_http_doh_refresh.go). 0 never does, and the
	// first lookup after the lifetime waits for the resolution.
	RefreshAheadFraction float64
	CacheMaxEntries      int
	// CacheMaxByteCount bounds the bytes the cached answers hold, as
	// dohCacheEntryByteCount estimates them: an answer's addresses, or a raw
	// response's wire, can make one entry many times another, so the entry
	// count alone bounded nothing in bytes. Past it, the oldest answers go
	// first, as past CacheMaxEntries. An owner with a dns memory target sizes
	// it inside that target (NewUpgradeMux), which the answers are charged to
	// (MemoryTarget), and keeps the newest answers in three eighths of it
	// whatever that target lacks (dohCacheKeptByteCount). Non-positive: the
	// count alone.
	CacheMaxByteCount ByteCount
	// MaxConcurrentResolutions bounds in-flight resolutions (DohCache.resolveSem) so a burst
	// or flood of distinct names cannot fan out unbounded. 0 uses a sane default.
	MaxConcurrentResolutions int
	// MaxConcurrentHttpRequests hard-caps concurrent in-flight DoH HTTP requests (DohCache.httpSem),
	// the dominant memory cost under load on a constrained host (the iOS network extension). It
	// bounds the actual requests regardless of resolution count or per-server fan-out. 0 uses a sane
	// default.
	MaxConcurrentHttpRequests int
	// DohServerStagger delays launching each additional DoH server within a fan-out: the first
	// server is queried immediately and each next one only if no answer has arrived within this
	// interval, so a healthy primary answers before the redundant servers fire. 0 fans out to all
	// servers at once.
	DohServerStagger time.Duration
	// DohServerWarmStagger is the shorter post-formation hedge delay. It is
	// used only while DohPathWarm reports true, and never lengthens
	// DohServerStagger. Zero disables the state-aware override.
	DohServerWarmStagger time.Duration
	// MaxServersPerQuery caps how many DoH servers a single query fans out to (in weighted
	// order, so the best recent performers are the ones tried). On a dead path every launched
	// request hangs until the deadline holding memory, so a memory-constrained host caps the
	// fan-out and relies on the weighted rotation across queries to explore the other servers.
	// 0 fans out to all servers.
	MaxServersPerQuery int
	// DohServerRaceMaxInFlight conditions the hedge: when fewer than this
	// many resolutions are active on the cache, a query races its servers
	// immediately (effective stagger 0 — the interactive/tail-latency win).
	// Admission uses one shared atomic counter, so at most this many
	// concurrent resolutions bypass the stagger even when a burst starts at
	// once. 0 disables the race (always stagger).
	DohServerRaceMaxInFlight int
	// DohServerHedgeReserve keeps this many MaxConcurrentHttpRequests slots
	// unavailable to first-wave requests while DohPathWarm is true. Timed
	// second-server hedges can therefore run even when a stale/dead primary
	// has filled the ordinary wave. Zero disables the reserve.
	DohServerHedgeReserve int
	// DohServerLeadReserve keeps this many MaxConcurrentHttpRequests slots
	// unavailable to every server but the lead servers (NamedRemoteDohUrls)
	// when the settings have any. A request to a server that a network
	// black-holes holds its slot until the query deadline, so without the
	// reserve the defaults could hold every slot, and a lead server's request
	// would wait for one until its lookup failed: a lookup collecting past an
	// empty answer, for one, holds its defaults to its deadline. Two slots: a
	// dial's lookup asks A and AAAA at once (resolveDohDialAddrs), each
	// question with a request of its own to the lead server, and one slot let
	// only the first of them out. The second waited for the first one's
	// request to end, its answer a round trip later on a slow link, or its
	// deadline where the link lost it, so a cold connect on the cellular
	// suite's very poor link with the defaults blocked took more than 20 s in
	// about one run of five on one seed
	// (TestInternalDohNamedServerTakesBothQuestionsOfALookupTogether). At
	// least one slot always stays open to the other servers. Zero or negative
	// disables the reserve; the lead servers still launch first.
	DohServerLeadReserve int
	// How many requests, beyond MaxConcurrentHttpRequests, may be in flight
	// on the current network path while requests admitted before a network
	// change (DohCache.NetworkChanged) still hold request slots. The change
	// cancels those requests and closes the connections they ride, but one
	// can still take a moment to return (an HTTP/2 write already holding its
	// connection's write lock, say). Until it does, a request of the new
	// path, the warm probe that proves it included, takes one of these slots
	// instead of waiting behind it. A recovery slot takes its byte
	// reservation from MemoryTarget only when the target has headroom, so at
	// most this many reservations go past the target. Zero or negative keeps
	// none: the new path waits for the withdrawn requests to return.
	NetworkChangeRecoverySlots int
	// DohPathWarm reports whether the shared tunnel path is proven/warm.
	// nil means state-aware staggering and hedge reservation are disabled.
	// UpgradeMux supplies an atomic, allocation-free callback.
	DohPathWarm func() bool
	// DohRequestCap reports a deadline for one fan-out, shorter than
	// RequestTimeout, that applies now. A fan-out that reaches it unanswered
	// ends and reports capped (dohLookupResult.capped), and the servers it
	// was still waiting on are demoted (DohServerStallDemotion), so the
	// caller's retry goes through other servers and their connections. The
	// UpgradeMux reports its warm attempt cap while its tunnel DoH is warm
	// (DnsUpgradeSettings.WarmAttemptTimeout), its network change cap after a
	// mid-session network change until the new path answers
	// (DnsUpgradeSettings.NetworkChangeAttemptTimeout), and zero while it is
	// otherwise cold. Warm is bounded by it as a fan-out is. Zero or
	// negative, or nil, applies RequestTimeout alone, until the path answers
	// (DohPathProven).
	DohRequestCap func() time.Duration
	// DohDialCap reports a bound for one remote DoH connection's dial that
	// applies now, below the dialer's own timeout. A connect through a
	// stalled exit then ends at it, and does not hold its connection slot
	// and endpoint behind a fan-out that already gave up on it. The
	// UpgradeMux reports its warm dial cap while its tunnel DoH is warm
	// (DnsUpgradeSettings.DohDialTimeout), its network change dial cap after
	// a mid-session network change until the new path answers
	// (DnsUpgradeSettings.NetworkChangeDohDialTimeout), and zero while it is
	// otherwise cold, when a dial parks until a forming tunnel can carry it.
	// Zero or negative, or nil, leaves the dial to the dialer's timeout,
	// until the path answers (DohPathProven).
	DohDialCap func() time.Duration
	// DohDialTries reports the tries of a remote DoH connection's dial that
	// starts now: how long each waits for its connect before the next replaces
	// it, one at a time, on the same server. A tcp stack sends an unanswered
	// syn again after twice the wait each time, so a long dial soon sends
	// hardly any, and misses a path that is back for many seconds; a new try
	// sends its syns close together again. The last try is the longest a
	// connect may take, and a path whose connect takes longer needs one try
	// with the dialer's own timeout. So of the dials that wait at the same time
	// half are made of the tries (dohDialTurns). The UpgradeMux reports
	// DnsUpgradeSettings.ColdDohDialTries while its tunnel DoH is cold on a
	// network that has answered, and none otherwise. None, or nil, makes every
	// dial one try.
	DohDialTries func() []time.Duration
	// DohPathProven returns a context that ends at the path's next answer. A
	// fan-out or dial that starts while no cap applies waits for a path that
	// may carry nothing yet; once the path has answered another one, it is
	// held to the cap that applies from then (DohRequestCap, DohDialCap),
	// counted from that moment. Without this it kept its request slots, for
	// up to RequestTimeout, on servers that do not answer over a path that
	// works. nil leaves such a fan-out and dial without a cap to their end.
	DohPathProven func() context.Context
	// DohErrorCap reports the cap of a fan-out from the moment one of its
	// servers sends a response that is no answer (dohServerResponded) while no
	// other cap applies: an error, too, comes over a path that carries, so the
	// servers still silent beside it are not waited for as for a path that is
	// forming. Other fan-outs keep their time: their servers may only be slow.
	// Zero or negative, or nil, changes nothing at an error.
	DohErrorCap func() time.Duration
	// How long a server whose request ended unanswered at a deadline (its
	// fan-out's, a tcp dial's or a tls handshake's) is launched after every
	// server that did not, within its tier (see launchOrder). Such a request
	// rode a stalled exit or connection, and every stream multiplexed on that
	// connection is stalled with it, so the next fan-outs take the other
	// servers first; the server's next answer ends its demotion early. A
	// fan-out that ends because another server answered demotes nothing.
	// Zero or negative never demotes.
	DohServerStallDemotion time.Duration
	// PostQuantumRequired, when set and true, holds every DoH connection to a
	// built-in server (dohBuiltInEndpoints) to a key exchange with a
	// post-quantum part: the client's post quantum setting is on
	// (net_http_doh_key_exchange.go). A connection to one that settled on any
	// other is closed after its handshake, before the query is sent on it,
	// and its server is left out of the fan-outs for DohServerPlainHoldoff. A
	// server the user chose, any other, is used whatever its key exchange and
	// is never left out. A held lookup is never carried by a connection made
	// while it was off. Read at each request, so a change holds from the next
	// lookup. nil, or false, accepts any key exchange, as before.
	PostQuantumRequired func() bool
	// How long a built-in server whose connection was refused for a plain key
	// exchange (PostQuantumRequired) is left out of the fan-outs. Its first
	// request after that dials it again, so a server that adds the hybrid
	// comes back by itself. Zero or negative leaves it in, to be dialed and
	// refused by each fan-out.
	DohServerPlainHoldoff time.Duration
	// Stands in for dohEndpointBuiltIn when set, so a test's local servers
	// are held as built-in ones are (PostQuantumRequired). nil in production.
	testingBuiltInDohUrl func(dohUrl string) bool
	// How long, of TlsTimeout, the handshake under an operator's name may run
	// before the dial of that server's address retries without a name
	// (DohTlsServerName): a named handshake that has not had the server's
	// hello by then ends, and the nameless retry, its tcp dial included, gets
	// what is left of TlsTimeout, so the two together never outlast it. A
	// censor that drops a named handshake, rather than resetting it, is met
	// this way. Zero or negative, or not below TlsTimeout, gives the named
	// handshake all of TlsTimeout, and only a reset, an end of stream or a
	// refusal before the server's hello leads to the retry.
	NamedTlsTimeout time.Duration
	// When positive, the named handshake may run at least this multiple of the
	// time its connection's tcp connect took, where NamedTlsTimeout is shorter.
	// The hello takes a round trip as the connect did, so a wait that is short
	// for an ordinary path does not give up on every connection over a slow
	// one. TlsTimeout still ends it. Zero or negative leaves NamedTlsTimeout
	// as it is.
	NamedTlsConnectMultiple float64
	// How long one connection to a DoH server may take in all, its tcp connect
	// and the handshakes of TlsTimeout together. A dial that reaches it ends as
	// a stalled one, so the lookup goes on over another server instead of
	// waiting out each part's own bound. Zero or negative leaves the parts to
	// their own.
	DialTlsTimeout time.Duration
	// When positive, a connection that stands may take this multiple of the
	// time its tcp connect took in all, where DialTlsTimeout is shorter: the
	// round trips that are left take as long as the connect's did. The connect
	// alone still ends at DialTlsTimeout. Zero or negative leaves
	// DialTlsTimeout as it is.
	DialTlsConnectMultiple float64
	// The HTTP/2 health check of a DoH connection: with no frame received
	// for Http2ReadIdleTimeout the client sends a PING, and closes the
	// connection when no frame answers within Http2PingTimeout, failing its
	// streams so that their lookups retry on a new connection. The idle pings
	// also hold a pooled connection's NAT state open. Zero
	// Http2ReadIdleTimeout disables the health check; zero Http2PingTimeout
	// uses the HTTP/2 package's default.
	Http2ReadIdleTimeout time.Duration
	Http2PingTimeout     time.Duration
	// The TLS session tickets each DoH client (one per dial path) keeps, at
	// most, so a re-dial resumes instead of paying a full handshake. 16: a
	// ticket or two per configured server is plenty. Less than one is the tls
	// package's default capacity, 64 (`tls.NewLRUClientSessionCache`).
	TlsSessionCacheCapacity int
	// RemoteIpv6Unroutable, when set and true, reports that the remote path
	// cannot carry ipv6 now: the remote DoH and plain dns servers of ipv6 are
	// left out of every query until it reports false again. The UpgradeMux
	// reports its multi client's verdict that no exit can carry ipv6
	// (SetIpv6Unroutable), so no query waits out a dial of an ipv6 server
	// that no exit can carry. nil leaves both families in.
	RemoteIpv6Unroutable func() bool
	// The largest raw response (Forward) the cache keeps, in bytes. A larger
	// one is forwarded uncached: over UDP it reaches the client truncated
	// anyway, and one would hold the memory of many address entries. Zero or
	// negative caches no raw response.
	CacheMaxResponseBytes int
	DnsResolverSettings   *DnsResolverSettings
	// MemoryTarget, when set, is the owner's live dns byte budget: every
	// in-flight DoH request reserves the response read ceiling
	// (`ResponseMaxByteCount`) from it for the request's lifetime, each
	// connection its http clients dial its charge from before the dial until
	// the connection closes (`dohConnReserveByteCount`, pooled connections
	// included), and plain-dns lookups reserve a smaller unit — so the
	// owner's in-flight resolution memory tracks the target, its requests
	// waiting (not failing) when it is exhausted. Each cached answer is
	// charged its estimated bytes (dohCacheEntryByteCount) while the cache
	// keeps it, without waiting. The newest answers, up to three eighths of
	// CacheMaxByteCount, are counted and stay (dohCacheKeptByteCount). Those
	// past it stay until work in flight needs their room, and never take the
	// headroom kept for the requests (dohCacheTargetRequestByteCount): one
	// the target has no room for evicts the cache's oldest answers
	// (storeLocked). The owner shares one
	// target across its caches (e.g. the mux's tunnel + fallback resolvers),
	// each sized by CacheMaxByteCount inside it. nil disables the byte bound.
	MemoryTarget *MemoryTarget
	// ServerStatsSeed, when set, pre-loads the per-server success stats with the given
	// scores (url -> score, clamped to ServerSeedMaxScore) at construction, so the weighted
	// fan-out order starts from the last session's experience — the first queries go to the
	// server that was fastest then — instead of uniform-random. Live results take over as
	// they accrue (seeds decay on the same trailing windows). See DohCache.ServerScores.
	ServerStatsSeed map[string]float64
	// NamedRemoteDohUrls are the remote DoH servers a user named ahead of the
	// default servers, of both families (`ControlDohSettings`). They and the
	// regional presets of `RegionalRemoteDoh` are the lead servers: a query
	// launches every lead server before any other server, each group in its
	// weighted order, so no draw of the order can put defaults that a network
	// black-holes ahead of them, and the other servers leave them
	// `DohServerLeadReserve` of the request slots. A lead server that a
	// network black-holes holds the slot it takes until the query deadline,
	// like any server; with fewer lead servers than slots the others still
	// race them. Only a url in a server list is queried. nil names none.
	NamedRemoteDohUrls []string
	// RegionalRemoteDoh puts the regional bootstrap DoH presets of the
	// ingress country (`RegionalControlDohUrls` of `IngressCountryCode`)
	// ahead of the remote DoH servers, as lead servers (NamedRemoteDohUrls).
	// Only the control-name
	// settings (`ControlDohSettings`) turn it on: in a country that blocks the
	// default servers (cn, ru) the space's own names still resolve, and the
	// regional servers see only those names, as any bootstrap DoH server
	// does. Undisclosed, or a country without presets, queries the remote
	// servers as listed.
	RegionalRemoteDoh bool
	// IngressCountryCode is the country the user declared they connect from
	// (see net_http_doh_regional.go), "" when undisclosed. It picks the
	// regional presets of `RegionalRemoteDoh` and the plain resolvers of
	// the bootstrap fallback. Only the ingress (control-name) settings carry
	// it; the egress (tunnel) settings never do.
	IngressCountryCode string
	// BootstrapPlainDnsDomains are the bootstrap names (the network space's
	// own control names, matched as the name or a subdomain) that may fall
	// back to unencrypted dns, and only after every encrypted resolver failed
	// to answer. A DoH answer, a DoH NXDOMAIN included, is final. The fallback
	// asks the plain resolvers of the ingress country when it has them
	// (`RegionalDnsServerIps`), else the local (host) plain resolvers. No
	// other name ever takes it. Only the control-name resolver
	// (`internalDohSettings`) sets these.
	BootstrapPlainDnsDomains []string
	// The part of a lookup's own deadline the bootstrap plain dns fallback
	// keeps, at most: the encrypted resolvers of a bootstrap name stop that
	// much before the caller's deadline, but only after they have had at least
	// this long themselves, so a caller with this long or less left gives them
	// all of it. A caller whose deadline ends before RequestTimeout (the
	// platform websocket's 5s HandshakeTimeout against 15s) otherwise spends
	// all of it on DoH servers a network black-holes and never reaches the
	// fallback (support inbox 8397). A caller with no deadline keeps
	// RequestTimeout for them, as does every other name. Zero or negative
	// leaves them the caller's whole deadline.
	BootstrapPlainDnsReserve time.Duration
	// How long a plain dns answer of the bootstrap fallback is held at most,
	// so DoH is asked again soon; LocalExpiration bounds it too. Zero or
	// negative holds it for LocalExpiration.
	BootstrapPlainDnsExpiration time.Duration
	// DohServerResolvedCallback, when set, is called after a doh server name
	// (the hostname of a remote doh url) resolves, with the resolved
	// addresses. the upgrade mux records these into its ip→hostname reverse
	// index, so the server addresses are excluded from the override and
	// association logic along with the server names
	// (see `reverseIndex.record` and `SetBlockActionIgnoreHosts`)
	DohServerResolvedCallback func(domain string, addrs []netip.Addr)
	// DohResultCallback observes a successful remote-DoH address answer and
	// the exact tunnel TCP flow that delivered it. UpgradeMux uses this to pin
	// the resulting destination names to the same provider exit, preserving
	// topology-sensitive DNS locality without exposing the queried name in
	// telemetry. nil and host-dialed DoH remain inert.
	DohResultCallback func(domain string, addrs []netip.Addr, route *DohRoute)
	// ResponseMaxByteCount caps a DoH response body read (a memory guard), 16 KiB: a real DNS
	// answer is tiny (typically <1 KiB, a few KiB for dnssec-heavy or ech/https records), so
	// this only bounds a hostile or broken server. It doubles as the per-request reservation
	// unit against the dns memory target, so the target divided by this is the
	// guaranteed-parallelism floor, and ForwardDnssec advertises it as its EDNS0 payload size.
	// A longer body is cut at the cap. Non-positive reads no response, so every DoH query fails.
	ResponseMaxByteCount ByteCount
	// DnsLookupReserveByteCount is the dns memory target reservation for one plain-dns LookupIP,
	// 4 KiB (small udp/tcp exchanges via net.Resolver, no doh response body). Zero reserves
	// nothing, and a negative value refuses every plain-dns lookup.
	DnsLookupReserveByteCount ByteCount
	// StaleServeBound is how long past its expiration a resolved answer may still be served
	// when a FRESH resolution fails (RFC 8767 serve-stale). The failure this exists for is exit
	// failover: DNS is the one dependency every new connection shares, and the moment every
	// resolver path is briefly unreachable (the tunnel re-racing onto a new exit) is exactly the
	// moment a burst of resolutions arrives — answering SERVFAIL then makes DNS the reason the
	// failover looks broken. Failover completes in seconds-to-a-minute, so 5 minutes covers it
	// with margin while keeping the worst-case staleness far below the RFC's permitted days —
	// an address that was correct 5 minutes ago is overwhelmingly still correct, and a wrong one
	// costs one failed connect followed by a re-resolve. Stale answers are only served when the
	// fresh resolve FAILS (resolver failure / non-authoritative empty), never over an
	// authoritative answer (records or NXDOMAIN/NODATA), and retained entries stay subject to
	// the CacheMaxEntries cap in pruneCacheLocked, so the bound adds no unmetered memory.
	// Non-positive serves nothing stale and retains no expired entry.
	StaleServeBound time.Duration
	// ServerWindows are the trailing time spans over which each server's successful
	// resolutions are counted (per-window token buckets), 5, 15 and 60 minutes. A success
	// falls inside every window whose span covers it, so a recent success is counted in more
	// windows and weighted more — the fan-out order then favors servers that have resolved
	// most recently and most often. See serverStats. Empty keeps no score, so every fan-out
	// order is weighted by ServerWeightFloor alone, which is uniform.
	ServerWindows []time.Duration
	// ServerWeightFloor keeps every server a small chance of being tried first (exploration),
	// 0.05, so a server that recovers can climb back even after a streak of failures.
	// Non-positive gives a server with no recent success no chance of going ahead of one with.
	ServerWeightFloor float64
	// ServerSeedMaxScore clamps a persisted per-server score on seed (see serverStats.seed),
	// 8: high enough to make the last session's fastest server the clear first pick, low
	// enough that a few live successes on another server can overturn a stale ordering.
	// Non-positive seeds nothing.
	ServerSeedMaxScore float64
}

// DohRoute identifies the tunnel TCP connection that delivered a DoH answer.
// It intentionally contains only the socket tuple; the owning multi-client
// resolves that tuple to its current provider channel.
type DohRoute struct {
	Local  netip.AddrPort
	Remote netip.AddrPort
	// Whether the connection is tls, and then the server name its handshake
	// carried: the name its operator serves DoH under (DohTlsServerName), or
	// the url's host name; empty for a connection made without a name, the
	// nameless retry of a named handshake that ended before the server's
	// hello, or a server addressed by an ip that no known operator serves.
	Tls           bool
	TlsServerName string
}

func (self *DohSettings) ResolverIp() string {
	switch self.IpVersion {
	case 4:
		return "ip4"
	case 6:
		return "ip6"
	default:
		return "ip"
	}
}

// DefaultDnsUpgradeMaskAddress is the plain-DNS destination advertised to a
// tunnel's OS resolver while UpgradeMux owns UDP/TCP :53. It is deliberately
// separate from the upstream resolver lists: no DNS service is expected at
// this address, because UpgradeMux claims the packet and upgrades it to DoH
// before the destination is reached.
const DefaultDnsUpgradeMaskAddress = "65.49.70.65"

// The IPv6 counterpart of DefaultDnsUpgradeMaskAddress: the plain-DNS
// destination the sdk advertises for the tunnel's IPv6 DNS (sdk
// DefaultTunnelDnsAddressIpv6 carries the same literal). It is a
// documentation-prefix address (RFC 3849), so a query that ever escaped the
// tunnel could reach no host, and its host part mirrors the IPv4 mask digits so
// the two are recognizable together.
const DefaultDnsUpgradeMaskAddressIpv6 = "2001:db8::65:49:70:65"

type DnsResolverSettings struct {
	EnableRemoteDoh bool `json:"enable_remote_doh,omitempty"`
	EnableLocalDoh  bool `json:"enable_local_doh,omitempty"`
	EnableRemoteDns bool `json:"enable_remote_dns,omitempty"`
	EnableLocalDns  bool `json:"enable_local_dns,omitempty"`
	// DnsUpgradeMaskAddress is a stand-in destination for the platform's plain
	// DNS configuration while UpgradeMux intercepts UDP/TCP :53. It is not an
	// upstream resolver and must not be dialed by DohCache.
	DnsUpgradeMaskAddress string `json:"dns_upgrade_mask_address,omitempty"`
	// DoH server URLs, queried as RFC 8484 wire-format (GET ?dns=<base64url DNS message>,
	// Accept application/dns-message). A url addressed by ip is dialed under the name
	// its operator serves DoH under, and the certificate verified against that name
	// (DohTlsServerName); an address no known operator serves, as a user may type,
	// is verified against the address, which its certificate must then name.
	RemoteDohUrlsIpv4 []string `json:"remote_doh_urls_ipv4,omitempty"`
	RemoteDohUrlsIpv6 []string `json:"remote_doh_urls_ipv6,omitempty"`
	LocalDohUrlsIpv4  []string `json:"local_doh_urls_ipv4,omitempty"`
	LocalDohUrlsIpv6  []string `json:"local_doh_urls_ipv6,omitempty"`
	RemoteDnsIpv4     []string `json:"remote_dns_ipv4,omitempty"`
	RemoteDnsIpv6     []string `json:"remote_dns_ipv6,omitempty"`
	LocalDnsIpv4      []string `json:"local_dns_ipv4,omitempty"`
	LocalDnsIpv6      []string `json:"local_dns_ipv6,omitempty"`
	// The addresses a hostname-form DoH server is dialed at, by host: lower
	// case, as in the url, without a port. A listed host is never looked up,
	// not over remote plain dns, not with the host's resolver and not over
	// DoH, on any path: every DoH client dials the host's addresses of the
	// dial's family, and a lookup of the host through the cache answers them
	// authoritatively for the query's family, so a family with no address
	// answers empty and the dial uses the other. TLS still verifies the server
	// against the host name. A listed host with no usable address fails
	// closed; an address that does not parse is ignored. Nil pins nothing: an
	// unlisted hostname resolves as before (see DohCache.resolve). The device
	// sets it for the DoH hosts of the third-party presets (ADBLOCK3RD B1).
	DohServerHostAddrs map[string][]string `json:"doh_server_host_addrs,omitempty"`

	// TlsConfig, if set, is used by the DoH HTTP clients — production cert pinning,
	// or trusting a local server's cert in tests. Not serialized.
	TlsConfig *tls.Config `json:"-"`
}

// configureDohHttp2Transport applies DoH's keepalive policy (the health check
// of DohSettings.Http2ReadIdleTimeout and Http2PingTimeout) and the same
// socket-progress invariant as the native net/http HTTP/2 clients.
func configureDohHttp2Transport(h2tr *http2.Transport, settings *DohSettings) {
	h2tr.ReadIdleTimeout = settings.Http2ReadIdleTimeout
	h2tr.PingTimeout = settings.Http2PingTimeout
	// Context cancellation cannot interrupt an HTTP/2 flow-control or reset
	// write already holding the connection write mutex. Give the socket write
	// its own progress bound, as the ordinary API transports do.
	h2tr.WriteByteTimeout = settings.ConnectTimeout
}

// httpClientWithDialer builds a DoH HTTP client over the given dialer. Remote DoH
// uses the tun dialer (settings.DialContext); local DoH uses the host dialer.
// The client keeps TLS session tickets of its own (DohSettings.TlsSessionCacheCapacity)
// so a re-dial resumes instead of paying a full handshake: each call makes a
// distinct cache, one per dial path (see NewDohCache).
// Every https dial makes its own tls handshake, under the name the server's
// operator serves DoH under (DohTlsServerName): net/http would hand an ip
// addressed server no name at all, and verify it against the address. Where
// the DoH verified-chain cache serves the client's tls configuration, each
// handshake verifies the server's chain through it, for the name that
// handshake carries (net_http_doh_tls.go). A client made with a key exchange
// hold closes every connection whose key exchange has no post-quantum part
// after its handshake, before a request goes out on it
// (net_http_doh_key_exchange.go); nil holds none.
//
// A dial goes on without the request that started it, as net/http has it, but
// only few such dials to each server (net_http_doh_left_dials.go).
func httpClientWithDialer(settings *DohSettings, dialContext DialContextFunction, tlsNameCounts *dohTlsNameCounts, keyExchangeHold *dohKeyExchangeHold) *http.Client {
	leftDials := &dohLeftDials{}
	tr := &http.Transport{
		// plain http urls only: every https dial is DialTLSContext's, below
		DialContext: leftDials.dialContext(func(ctx context.Context, network string, address string) (net.Conn, error) {
			conn, err := dialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			// no handshake to wait for
			dohConnOpened(conn)
			return conn, nil
		}),
		// Bounds dialing, handshaking and pooled sockets per resolver origin
		// in this transport. A dial that its request left (leftDials) counts
		// too.
		MaxConnsPerHost: maxConcurrentHttpRequests(settings),
		// keep the (typically single) DoH connection pooled across bursts so lookups don't
		// re-pay a TCP+TLS handshake over the tunnel. Long: with session resumption the
		// re-dial is cheap, but not re-dialing at all is cheaper still, and an idle h2
		// connection is small (the keepalive pings below hold NAT state open).
		IdleConnTimeout: 15 * time.Minute,
	}
	// TLS session resumption: cache the server's session tickets so a re-dial — after an
	// idle close, a memory shed, or a mux rebuild sharing this cache — resumes via TLS 1.3
	// PSK (one round trip) instead of a full handshake. Through a cold tunnel each saved
	// round trip is user-visible first-load time.
	var tlsConfig *tls.Config
	if settings.DnsResolverSettings != nil && settings.DnsResolverSettings.TlsConfig != nil {
		tlsConfig = settings.DnsResolverSettings.TlsConfig.Clone()
	} else {
		tlsConfig = &tls.Config{}
	}
	var chainVerifier *dohTlsChainVerifier
	if tlsConfig.ClientSessionCache == nil {
		chainVerifier = newDohTlsChainVerifier(processDohTlsVerifiedChainCache, tlsConfig, settings.TlsSessionCacheCapacity, runtime.GOOS)
		if chainVerifier != nil {
			tlsConfig.ClientSessionCache = chainVerifier.sessions
		} else {
			tlsConfig.ClientSessionCache = tls.NewLRUClientSessionCache(settings.TlsSessionCacheCapacity)
		}
	}
	tr.TLSClientConfig = tlsConfig
	// most doh providers discontinued http1.1 late 2025, and some (Quad9, DNS4EU)
	// require h2 negotiated by ALPN. A transport with its own dialer and tls config
	// does not attempt h2 at all, so ConfigureTransports registers it here and puts
	// "h2" first in the ALPN offer, ahead of "http/1.1": an h2 server is spoken to
	// over h2, and a server that only speaks HTTP/1.1 still answers over it.
	// see https://quad9.net/news/blog/doh-http-1-1-retirement/
	// ConfigureTransports (plural) returns the h2 transport so we can keep the connection
	// warm: ReadIdleTimeout sends keepalive PINGs while idle, which both holds the pooled
	// connection open across bursts and detects a dead tunnel so the next query re-dials
	// rather than stalling on a half-open connection.
	h2tr, err := http2.ConfigureTransports(tr)
	if err != nil {
		panic(err)
	}
	configureDohHttp2Transport(h2tr, settings)
	// The tcp dial, then the tls handshake under the server's name
	// (DohTlsServerName), unless the caller's tls config names one itself.
	// The config is cloned at each dial, after ConfigureTransports put h2 in
	// its offer, and the transport takes h2 from the negotiated protocol of
	// the *tls.Conn returned. The handshake is bounded by TlsTimeout from the
	// end of the connect, as the transport bounds its own (TLSHandshakeTimeout,
	// which a DialTLSContext replaces), so a connect that waited for the path
	// leaves it all of its time; zero or negative leaves it to the dial's
	// context.
	//
	// An address that a known operator serves is dialed under the operator's
	// name first, for NamedTlsTimeout of TlsTimeout, or longer after a slow
	// connect (NamedTlsConnectMultiple). When that handshake ends
	// before the server's hello, with no certificate seen, the same address is
	// dialed once more without a name, its certificate verified against the
	// address, inside what is left of TlsTimeout (net_http_doh_tls_name.go).
	//
	// Where the DoH verified-chain cache serves the client, each of these
	// handshakes, named or not, verifies the server's chain through the cache
	// for the server name that handshake carries, as Go's tls would verify it
	// (net_http_doh_tls.go).
	log := loggerOrDefault(settings.Log)
	// The dial reads its timeouts from these and never settings, which reach
	// the cache's owner: net/http keeps the transport, and this dial with it,
	// after its connections end (dohHeldDial).
	tlsTimeout := settings.TlsTimeout
	namedTlsMinTimeout := settings.NamedTlsTimeout
	namedTlsConnectMultiple := settings.NamedTlsConnectMultiple
	dialTlsTimeout := settings.DialTlsTimeout
	dialTlsConnectMultiple := settings.DialTlsConnectMultiple
	tr.DialTLSContext = leftDials.dialContext(func(ctx context.Context, network string, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			host = address
		}
		dialStartTime := time.Now()
		var connectTime time.Duration
		connect := func() (net.Conn, error) {
			connectCtx := ctx
			if 0 < dialTlsTimeout {
				var connectCancel context.CancelFunc
				connectCtx, connectCancel = context.WithDeadline(ctx, dialStartTime.Add(dialTlsTimeout))
				defer connectCancel()
			}
			conn, err := dialContext(connectCtx, network, address)
			connectTime = time.Since(dialStartTime)
			return conn, err
		}
		// called once connected: ends with TlsTimeout, which starts now, or with
		// the whole dial, whichever is first
		handshakeContext := func() (context.Context, context.CancelFunc) {
			endTimes := []time.Time{}
			if 0 < tlsTimeout {
				endTimes = append(endTimes, time.Now().Add(tlsTimeout))
			}
			if 0 < dialTlsTimeout {
				dialTimeout := max(dialTlsTimeout, time.Duration(dialTlsConnectMultiple*float64(connectTime)))
				endTimes = append(endTimes, dialStartTime.Add(dialTimeout))
			}
			if len(endTimes) == 0 {
				return context.WithCancel(ctx)
			}
			return context.WithDeadline(ctx, slices.MinFunc(endTimes, time.Time.Compare))
		}
		// one handshake over conn under serverName, and whether the server's
		// first record was a ServerHello
		handshake := func(attemptCtx context.Context, conn net.Conn, serverName string) (*tls.Conn, bool, error) {
			config := tr.TLSClientConfig.Clone()
			config.ServerName = serverName
			if chainVerifier != nil {
				chainVerifier.configureDial(config)
			}
			watch := &dohServerHelloWatch{Conn: conn}
			tlsConn := tls.Client(watch, config)
			if err := tlsConn.HandshakeContext(attemptCtx); err != nil {
				if attemptCtx.Err() == nil && watch.serverHello() {
					// the server is there, and one side refused the other: it
					// reads the alert before the close, as before
					dohConnOpened(conn)
				}
				conn.Close()
				return nil, watch.serverHello(), err
			}
			dohConnOpened(conn)
			// the server answered, so a refusal here is never retried without
			// a name
			if err := keyExchangeHold.check(log, host, tlsConn.ConnectionState()); err != nil {
				tlsConn.Close()
				return nil, true, err
			}
			return tlsConn, true, nil
		}

		tlsServerName, operatorServed := DohTlsServerName(host)
		callerServerName := tr.TLSClientConfig.ServerName
		if callerServerName != "" || !operatorServed || tlsServerName == host {
			// one handshake: under the caller's name, the url's host name, or
			// by an address no known operator serves
			serverName := callerServerName
			if serverName == "" {
				serverName = tlsServerName
			}
			conn, err := connect()
			if err != nil {
				return nil, err
			}
			handshakeCtx, handshakeCancel := handshakeContext()
			defer handshakeCancel()
			tlsConn, _, err := handshake(handshakeCtx, conn, serverName)
			if err != nil {
				return nil, err
			}
			return tlsConn, nil
		}

		conn, err := connect()
		if err != nil {
			return nil, err
		}
		namedTlsTimeout := namedTlsMinTimeout
		if 0 < namedTlsTimeout {
			namedTlsTimeout = max(namedTlsTimeout, time.Duration(namedTlsConnectMultiple*float64(connectTime)))
		}
		handshakeCtx, handshakeCancel := handshakeContext()
		defer handshakeCancel()
		namedCtx := handshakeCtx
		if 0 < namedTlsTimeout && (tlsTimeout <= 0 || namedTlsTimeout < tlsTimeout) {
			var namedCancel context.CancelFunc
			namedCtx, namedCancel = context.WithTimeout(handshakeCtx, namedTlsTimeout)
			defer namedCancel()
		}
		tlsConn, serverHello, namedErr := handshake(namedCtx, conn, tlsServerName)
		if namedErr == nil {
			tlsNameCounts.named.Add(1)
			return tlsConn, nil
		}
		// the server answered under the name (a certificate that does not
		// verify for the name above all), or no time is left: no retry
		var certificateErr *tls.CertificateVerificationError
		if serverHello || errors.As(namedErr, &certificateErr) || handshakeCtx.Err() != nil {
			return nil, namedErr
		}
		tlsNameCounts.namelessRetries.Add(1)
		retryErr := func() error {
			// the retry's tcp dial is inside the handshake timer too
			retryConn, err := dialContext(handshakeCtx, network, address)
			if err != nil {
				return err
			}
			// an address as the server name sends none, and verifies the
			// certificate against the address
			tlsConn, _, err = handshake(handshakeCtx, retryConn, host)
			return err
		}()
		if retryErr != nil {
			log.Infof("[doh]tls %s: the handshake under %s ended before the server's hello (%v), and the retry without a name failed (%v)", host, tlsServerName, namedErr, retryErr)
			return nil, fmt.Errorf("without a server name, after the handshake under %s ended before the server's hello (%v): %w", tlsServerName, namedErr, retryErr)
		}
		tlsNameCounts.nameless.Add(1)
		log.Infof("[doh]tls %s: the handshake under %s ended before the server's hello (%v); answered without a name", host, tlsServerName, namedErr)
		return tlsConn, nil
	})
	httpClient := &http.Client{
		Timeout:   settings.RequestTimeout,
		Transport: tr,
	}
	return httpClient
}

type DohCache struct {
	// remoteClient resolves over the tun (settings.DialContext); localClient over the host. Both
	// share this cache's httpSem in-flight cap and per-server success stats.
	remoteClient   *dohClient
	localClient    *dohClient
	remoteResolver *net.Resolver
	localResolver  *net.Resolver
	// bootstrapLookupIP is the plain dns lookup of the bootstrap fallback
	// (`DohSettings.BootstrapPlainDnsDomains`)
	bootstrapLookupIP func(ctx context.Context, network string, host string) ([]net.IP, error)
	settings          *DohSettings
	log               Logger

	// the hostname-form remote doh server names (lowercase). these can not
	// resolve through remote doh (circular), so they resolve over remote
	// plain dns through the tunnel even when EnableRemoteDns is false — the
	// one permitted consumer while it is disabled (see resolve)
	dohServerNames map[string]bool

	// the server lists of the settings and their urls' parses
	// (dohServerLists), shared with the cache's clients
	servers *dohServerLists

	// the pinned DoH server hosts (DnsResolverSettings.DohServerHostAddrs, see
	// dohPinnedHostAddrs): a lookup of one answers its addresses (see lookup)
	// and is never resolved, and every DoH client dials them
	// (dohPinnedDialContext). nil pins nothing.
	pinnedHostAddrs map[string][]netip.Addr

	stateLock sync.Mutex
	// the cached answers. Each one stored is charged to settings.MemoryTarget
	// (DohResult.cacheChargeByteCount) until it leaves the map, and every
	// change goes through storeLocked, removeLocked and clearLocked so the
	// charges follow the map. guarded by stateLock.
	queryResultExpiration map[DohKey]*DohResult
	// the bytes the cached answers are charged to settings.MemoryTarget: the
	// sum of their DohResult.cacheChargeByteCount. guarded by stateLock.
	cacheChargeByteCount ByteCount
	// Close emptied the cache, which keeps no answer after it. guarded by
	// stateLock.
	cacheClosed bool
	// ends the cache's answers giving way to the memory target's work in
	// flight (reclaim), at Close
	removeReclaimer func()
	// drops the answers that are due while no store prunes them
	// (net_http_doh_cache_prune.go), nil until the first answer is kept, and
	// the moment it is armed for, zero while it is stopped. guarded by
	// stateLock.
	pruneTimer     *releasableTimer
	pruneTimerTime time.Time
	// in-flight resolutions keyed by query: concurrent identical queries (retry storms, the
	// A/AAAA split, multi-client dups) coalesce onto one resolution (single-flight). guarded
	// by stateLock.
	inflight map[DohKey]*dohFlight
	// a resolution ahead of a cached answer's end is running (refresh), one at
	// a time. guarded by stateLock.
	refreshing bool

	// bounds concurrent resolutions so a flood of distinct names can't fan out unbounded
	resolveSem chan struct{}

	// lifecycle cancels and joins every HTTP request and transport dial when
	// Close permanently retires this cache. net/http may deliberately detach a
	// connection attempt from the request that initiated it so another request
	// can reuse the result; tracking both layers prevents such a late dial from
	// installing an h2 connection after CloseIdleConnections already ran. A
	// network change withdraws the same work, and the connections dialed
	// before it, while the cache stays open (NetworkChanged).
	lifecycle *dohCacheLifecycle

	// the named handshakes of both paths' dials, and their nameless retries
	// (net_http_doh_tls_name.go)
	tlsNameCounts *dohTlsNameCounts

	// staleServeCount counts stale answers served under StaleServeBound (RFC 8767): each
	// increment pairs with the per-serve log line in QueryResult. An atomic (not stateLock) so
	// tests can read it without reaching into the lock, and so the zero value works on any
	// DohCache.
	staleServeCount atomic.Uint64
}

// The cause a network change (DohCache.NetworkChanged) cancels the work of the
// path it retires with: a resolution that ends with it was withdrawn, not
// failed, and its caller may ask again on the new path.
var errDohNetworkChanged = errors.New("doh network path changed")

// The context value that names the admission of a dohCacheLifecycle a context
// belongs to, a dohPathAdmission.
type dohPathAdmissionKey struct{}

// One admission of lifecycle, on the network path of generation.
type dohPathAdmission struct {
	lifecycle  *dohCacheLifecycle
	generation uint64
}

// The lifetime of one cache, and of its current network path within it. Every
// request, dial and resolution is admitted on the current path, and its context
// is canceled by the network change that retires the path (networkChanged) or
// by the cache's retirement (shutdown), at that call: both cancel the contexts
// themselves, not through a goroutine, so once either returns no admitted work
// of the retired path or cache still has a live context. The lifecycle also
// keeps the recovery slots of the cache's request admission
// (DohSettings.NetworkChangeRecoverySlots), which open while requests of a
// retired path hold request slots: the same lock and generation decide both,
// so the slots never open while a request of the retired path still has a
// live context. Safe for concurrent use.
type dohCacheLifecycle struct {
	ctx    context.Context
	cancel context.CancelFunc
	// nil without recovery slots
	recoverySem chan struct{}

	stateLock sync.Mutex
	closing   bool
	retired   atomic.Bool
	workers   sync.WaitGroup
	// the network path's generation, counted from zero by networkChanged
	pathGeneration uint64
	// the context cancel of each admission of the current path, by
	// admission id, until the admission is done
	pathCancels     map[uint64]context.CancelCauseFunc
	lastAdmissionId uint64
	// the connections the cache's http clients dialed on the current path
	// that have not closed (connDialContext)
	pathConns map[*dohPathConn]bool
	// the ordinary request slots (dohClient.httpSem) held by requests
	// admitted on the current path, and on a retired one
	currentSlotCount   int
	withdrawnSlotCount int
	// the owner's dns memory target (DohSettings.MemoryTarget), which each
	// connection the cache's http clients dial is charged to from before its
	// dial until it closes (connDialContext, dohConnReserveByteCount). nil
	// charges nothing.
	memoryTarget *MemoryTarget
	// A connection that no request used for idleTimeout is closed
	// (closeIdleConns), but for the idleConnLimit that answered last. Zero of
	// either closes none.
	idleTimeout   time.Duration
	idleConnLimit int
	// the next closeIdleConns, nil when none is due
	idleTimer *time.Timer
	// the dial paths the lifecycle's dials go through (holdDial), until
	// shutdown lets go of them
	heldDials []*dohHeldDial
}

// A dial path a lifecycle's dials go through until its shutdown. Their dial
// functions outlive the cache: net/http keeps an HTTP/2 connection's
// transport, and the transport's dial functions with it, until the
// connection's health check timer fires (DohSettings.Http2ReadIdleTimeout),
// up to that timeout after the connection ends. A dial path reaches the
// cache's owner, on a device the UpgradeMux whose tun it dials and the multi
// client behind it, so shutdown lets go of the path, and a closed cache's
// dial functions keep none of it live.
type dohHeldDial struct {
	dialContext atomic.Pointer[DialContextFunction]
}

// The dial, or nil once the lifecycle shut down.
func (self *dohHeldDial) get() DialContextFunction {
	if dialContext := self.dialContext.Load(); dialContext != nil {
		return *dialContext
	}
	return nil
}

// A hold of dialContext until shutdown. One made once shutdown began holds
// nothing.
func (self *dohCacheLifecycle) holdDial(dialContext DialContextFunction) *dohHeldDial {
	held := &dohHeldDial{}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.closing {
		held.dialContext.Store(&dialContext)
		self.heldDials = append(self.heldDials, held)
	}
	return held
}

func newDohCacheLifecycle(recoverySlotCount int) *dohCacheLifecycle {
	ctx, cancel := context.WithCancel(context.Background())
	lifecycle := &dohCacheLifecycle{
		ctx:         ctx,
		cancel:      cancel,
		pathCancels: map[uint64]context.CancelCauseFunc{},
		pathConns:   map[*dohPathConn]bool{},
	}
	if 0 < recoverySlotCount {
		lifecycle.recoverySem = make(chan struct{}, recoverySlotCount)
	}
	return lifecycle
}

// context admits one request/dial before shutdown and links its caller context
// to the cache lifetime and the current network path. Add and shutdown's Wait
// are serialized by stateLock, so a detached net/http dial cannot appear after
// shutdown begins.
func (self *dohCacheLifecycle) context(ctx context.Context) (context.Context, func(), bool) {
	linkedCtx, done, _, ok := self.admit(ctx)
	return linkedCtx, done, ok
}

// context for one request, which most often runs inside a resolution, forward,
// warm or probe the lifecycle admitted. That operation's context, from which
// ctx then derives, already ends with the network path, with the cache and
// with the operation, so the request takes no second linked context: shutdown
// only waits for it as well, since a request that lost its race can outlive
// its operation. Any other request is admitted as context admits it.
func (self *dohCacheLifecycle) requestContext(ctx context.Context) (context.Context, func(), bool) {
	admission, ok := ctx.Value(dohPathAdmissionKey{}).(dohPathAdmission)
	if !ok || admission.lifecycle != self {
		return self.context(ctx)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closing {
		return nil, nil, false
	}
	self.workers.Add(1)
	return ctx, self.workers.Done, true
}

// context, with the path generation the admission belongs to, which its
// context also carries (dohPathAdmissionKey).
func (self *dohCacheLifecycle) admit(ctx context.Context) (context.Context, func(), uint64, bool) {
	self.stateLock.Lock()
	if self.closing {
		self.stateLock.Unlock()
		return nil, nil, 0, false
	}
	self.workers.Add(1)
	// a lookup a transport's dial waits for opens sockets of its own
	cancelCtx, linkedCancel := context.WithCancelCause(withTcpSocketBuffer(ctx, TcpSocketBufferSettings{}))
	self.lastAdmissionId += 1
	admissionId := self.lastAdmissionId
	self.pathCancels[admissionId] = linkedCancel
	generation := self.pathGeneration
	self.stateLock.Unlock()

	linkedCtx := context.WithValue(cancelCtx, dohPathAdmissionKey{}, dohPathAdmission{
		lifecycle:  self,
		generation: generation,
	})
	return linkedCtx, func() {
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			// a no-op once a network change or shutdown took the map
			delete(self.pathCancels, admissionId)
		}()
		linkedCancel(context.Canceled)
		self.workers.Done()
	}, generation, true
}

func (self *dohCacheLifecycle) dialContext(dialContext DialContextFunction) DialContextFunction {
	held := self.holdDial(dialContext)
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		linkedCtx, done, ok := self.context(ctx)
		if !ok {
			return nil, context.Canceled
		}
		defer done()
		// shutdown lets go of the path once the admitted dials are done
		dialContext := held.get()
		if dialContext == nil {
			return nil, context.Canceled
		}
		return dialContext(linkedCtx, network, address)
	}
}

// dialContext for an http client: each connection the dial returns is kept
// with the path it was dialed on, and the network change that retires that
// path closes it, in use or idle, so no request of the new path is carried by
// a connection of the old one. A dial that completes after its path was
// retired, or the cache closed, has its connection closed at once. The
// connections are not packet connections: this is for stream dials only.
//
// Each dial takes its charge from the owner's dns memory target
// (dohConnReserveByteCount) before it starts, and its connection holds it
// until it closes (dohPathConn.Close): the dial's goroutines and tls
// handshake, and then the pooled connection, idle or not. The charge never
// waits (MemoryTarget.Charge): a dial serves requests the target already
// admitted, which hold their reservations while they wait for it, so a dial
// that waited for their headroom would stall them until their timeouts.
// The request slots bound the dials that requests wait for, few for each server
// go on without their request (dohLeftDials), and every admission after one sees
// the headroom it leaves.
func (self *dohCacheLifecycle) connDialContext(dialContext DialContextFunction) DialContextFunction {
	held := self.holdDial(dialContext)
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		linkedCtx, done, generation, ok := self.admit(ctx)
		if !ok {
			return nil, context.Canceled
		}
		defer done()
		// shutdown lets go of the path once the admitted dials are done
		dialContext := held.get()
		if dialContext == nil {
			return nil, context.Canceled
		}
		self.memoryTarget.Charge(dohConnReserveByteCount)
		conn, err := dialContext(linkedCtx, network, address)
		if err != nil {
			self.memoryTarget.Release(dohConnReserveByteCount)
			return nil, err
		}
		pathConn := newDohPathConn(conn, self)
		tracked := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.closing || generation != self.pathGeneration {
				return false
			}
			self.pathConns[pathConn] = true
			self.armIdleWithLock()
			return true
		}()
		if !tracked {
			// nothing went out on it yet: it is reset (dohPathConn.opened)
			pathConn.Close()
			if cause := context.Cause(linkedCtx); cause != nil {
				return nil, cause
			}
			return nil, errDohNetworkChanged
		}
		return pathConn, nil
	}
}

// networkChanged retires the current network path: every admission of it has
// its context canceled with cause, and every connection dialed on it is
// closed, before this returns. Admissions after it belong to the new path,
// and the request slots the retired path's requests hold open the recovery
// slots. A no-op once shutdown began.
func (self *dohCacheLifecycle) networkChanged(cause error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closing {
		return
	}
	self.pathGeneration += 1
	// canceled under the lock that opens the recovery slots, so no request
	// takes one while a withdrawn request is live, and before any connection
	// closes, so a request of the old path that fails with its connection is
	// seen withdrawn, not failed. A cancel runs no caller code:
	// context.AfterFunc callbacks run in their own goroutines.
	for _, pathCancel := range self.pathCancels {
		pathCancel(cause)
	}
	self.pathCancels = map[uint64]context.CancelCauseFunc{}
	self.withdrawnSlotCount += self.currentSlotCount
	self.currentSlotCount = 0
	// marked before it closes, so a request of the new path that the pool
	// handed the connection to in the meantime asks again
	// (dohClient.queryWireRawDetailedWithRoute). The close of the dialed
	// connection under the wrapper calls no code that takes this lock.
	for pathConn := range self.pathConns {
		pathConn.withdrawn.Store(true)
		pathConn.closeConn()
	}
	self.pathConns = map[*dohPathConn]bool{}
}

// A request was handed the connection.
func (self *dohCacheLifecycle) requestStarted(pathConn *dohPathConn) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	pathConn.requestCount += 1
}

// A request that was handed the connection ended, with an answer or without.
func (self *dohCacheLifecycle) requestEnded(pathConn *dohPathConn, answered bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	pathConn.requestCount -= 1
	pathConn.usedTime = time.Now()
	if answered {
		pathConn.answeredTime = pathConn.usedTime
	}
	self.armIdleWithLock()
}

// The connections that no request holds, but for the idleConnLimit that answered
// last.
func (self *dohCacheLifecycle) spareConnsWithLock() []*dohPathConn {
	if self.idleTimeout <= 0 || self.idleConnLimit <= 0 || len(self.pathConns) <= self.idleConnLimit {
		return nil
	}
	pathConns := slices.SortedFunc(maps.Keys(self.pathConns), func(a *dohPathConn, b *dohPathConn) int {
		return b.answeredTime.Compare(a.answeredTime)
	})
	return slices.DeleteFunc(pathConns[self.idleConnLimit:], func(pathConn *dohPathConn) bool {
		return 0 < pathConn.requestCount
	})
}

// Looks again when the first of the spare connections was not used for
// idleTimeout.
func (self *dohCacheLifecycle) armIdleWithLock() {
	if self.idleTimer != nil {
		self.idleTimer.Stop()
		self.idleTimer = nil
	}
	if self.closing {
		return
	}
	spareConns := self.spareConnsWithLock()
	if len(spareConns) == 0 {
		return
	}
	first := slices.MinFunc(spareConns, func(a *dohPathConn, b *dohPathConn) int {
		return a.usedTime.Compare(b.usedTime)
	})
	self.idleTimer = time.AfterFunc(time.Until(first.usedTime.Add(self.idleTimeout)), self.closeIdleConns)
}

// Closes the spare connections that no request used for idleTimeout, which the
// health check would keep open. Pages load sooner without them where several
// people share one phone's connection.
func (self *dohCacheLifecycle) closeIdleConns() {
	var idleConns []*dohPathConn
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.closing {
			return
		}
		for _, pathConn := range self.spareConnsWithLock() {
			if self.idleTimeout <= time.Since(pathConn.usedTime) {
				// a request that the pool hands it from now on asks again
				// (dohClient.queryWireRawDetailedWithRoute)
				pathConn.withdrawn.Store(true)
				delete(self.pathConns, pathConn)
				idleConns = append(idleConns, pathConn)
			}
		}
		self.armIdleWithLock()
	}()
	// under the pool, which then closes its own end and gives back the charge
	for _, pathConn := range idleConns {
		pathConn.closeConn()
	}
}

func (self *dohCacheLifecycle) shutdown() {
	// Fast-path gate for public cache operations. Store before taking the
	// admission lock: an operation already inside context() is still joined,
	// while every operation beginning after retirement is rejected without
	// allocating a linked context.
	self.retired.Store(true)
	var pathCancels map[uint64]context.CancelCauseFunc
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if !self.closing {
			self.closing = true
			if self.idleTimer != nil {
				self.idleTimer.Stop()
				self.idleTimer = nil
			}
			self.cancel()
			pathCancels = self.pathCancels
			self.pathCancels = map[uint64]context.CancelCauseFunc{}
		}
	}()
	for _, pathCancel := range pathCancels {
		pathCancel(context.Canceled)
	}
	self.workers.Wait()
	// No dial runs after the wait, and none is admitted after it. No request
	// does either, so what is still connected serves nobody. The pool's own
	// sweep of its idle connections is not enough: an HTTP/2 connection whose
	// request was just canceled is not idle until its stream has cleaned up,
	// which nothing waits for, and one the sweep passed over stays connected,
	// with its charge, for the pool's IdleConnTimeout.
	var heldDials []*dohHeldDial
	var pathConns map[*dohPathConn]bool
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		heldDials = self.heldDials
		self.heldDials = nil
		pathConns = self.pathConns
		self.pathConns = map[*dohPathConn]bool{}
	}()
	for _, held := range heldDials {
		held.dialContext.Store(nil)
	}
	// under the pool, which then closes its own end and gives back the charge
	for pathConn := range pathConns {
		pathConn.Conn.Close()
	}
}

// Counts an ordinary request slot taken by a request whose context is ctx,
// and returns the path generation it counts under: ctx's
// (dohPathAdmissionKey), or the current one for a context the lifecycle did
// not admit.
func (self *dohCacheLifecycle) slotAdmitted(ctx context.Context) uint64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	generation := self.pathGeneration
	if admission, ok := ctx.Value(dohPathAdmissionKey{}).(dohPathAdmission); ok && admission.lifecycle == self {
		generation = admission.generation
	}
	if generation == self.pathGeneration {
		self.currentSlotCount += 1
	} else {
		// a request of a retired path that was admitted after the change
		self.withdrawnSlotCount += 1
	}
	return generation
}

// Counts an ordinary request slot of generation given back.
func (self *dohCacheLifecycle) slotReleased(generation uint64) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if generation == self.pathGeneration {
		self.currentSlotCount -= 1
	} else {
		self.withdrawnSlotCount -= 1
	}
}

// The recovery slots a request may wait on: open while a request of a retired
// path holds an ordinary slot, nil otherwise or without recovery slots. They
// open only at a network change, which withdraws every request already
// waiting, so a waiter reads them once, when it starts to wait; one the change
// withdrew after its admission checked it gives back the slot it takes
// (dohClient.admitRequest).
func (self *dohCacheLifecycle) recoveryOpen() chan struct{} {
	if self == nil || self.recoverySem == nil {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.withdrawnSlotCount <= 0 {
		return nil
	}
	return self.recoverySem
}

// The ordinary request slots held by requests of a retired path.
func (self *dohCacheLifecycle) withdrawnSlots() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.withdrawnSlotCount
}

// A connection one of the cache's http clients dialed (connDialContext),
// closed by the network change that retires the path it was dialed on. Its
// owner, the http client's pool, closes it through Close when it retires it:
// an HTTP/2 connection is no longer handed to a request by then. It holds its
// dial's charge to the owner's dns memory target until its first Close
// (dohConnReserveByteCount). From then on its socket is counted beside the
// target until the tun's stack has let go of it (dohClosedConnByteCount): it
// takes no room from the cached answers, which a network change, closing every
// connection at once, would otherwise cost some of them.
type dohPathConn struct {
	net.Conn
	lifecycle *dohCacheLifecycle
	// a network change closed the connection (networkChanged), or a request that
	// found it silent for too long (closeSilent)
	withdrawn atomic.Bool
	// when something last came in on it, or when its dial ended
	heardTime atomicHostTime
	// The connection's tls handshake is over, or it has none (plain http): a
	// request can go out on it. Until then nothing was asked on it, and its
	// close gives up a dial. That close is a reset where the dialer's
	// connection has one (connWithReset). While the tunnel carries nothing no
	// one acknowledges a FIN, so the tun's stack would keep the socket with
	// the handshake's bytes and send them again until its retries run out,
	// and the flow would stay in the multi client's table with it: a page of
	// many names gives up several dials a second then, and the app's memory
	// grew by all of them. Once opened, it closes as any connection does.
	opened atomic.Bool
	// under the lifecycle's stateLock: the requests on it, when the last of them
	// ended (or its dial), and when the last answer came in on it
	requestCount int
	usedTime     time.Time
	answeredTime time.Time
	// closed when the owner closed the connection
	ownerClosed    chan struct{}
	ownerCloseOnce sync.Once
}

func newDohPathConn(conn net.Conn, lifecycle *dohCacheLifecycle) *dohPathConn {
	pathConn := &dohPathConn{
		Conn:        conn,
		lifecycle:   lifecycle,
		usedTime:    time.Now(),
		ownerClosed: make(chan struct{}),
	}
	pathConn.heardTime.Store(time.Now())
	return pathConn
}

func (self *dohPathConn) Read(b []byte) (int, error) {
	n, err := self.Conn.Read(b)
	if 0 < n {
		self.heardTime.Store(time.Now())
	}
	return n, err
}

// How long a connection may be silent, with the device's sleep counted, before what
// carries it on the way has let go of it: an exit does when it was idle for this long
// (TcpBufferSettings.IdleTimeout). Closed sooner, one that still works would cost a new
// one, which the server may not take just then.
const dohConnSilenceTimeout = 5 * time.Minute

// Closes a connection that was silent for dohConnSilenceTimeout, for the request that
// was handed it, which then asks again over a new one
// (dohClient.queryWireRawDetailedWithRoute). While the device is awake the health check
// keeps an HTTP/2 connection from being silent for that long
// (DohSettings.Http2ReadIdleTimeout), so of those only one that slept through it is
// closed. By a reset: nobody may be left to acknowledge anything else.
func (self *dohPathConn) closeSilent(now time.Time) {
	if self.heardTime.Load().elapsed(now) < dohConnSilenceTimeout {
		return
	}
	self.withdrawn.Store(true)
	closeConnWithReset(self.Conn)
}

func (self *dohPathConn) Close() error {
	func() {
		self.lifecycle.stateLock.Lock()
		defer self.lifecycle.stateLock.Unlock()
		delete(self.lifecycle.pathConns, self)
	}()
	first := false
	self.ownerCloseOnce.Do(func() {
		first = true
		close(self.ownerClosed)
	})
	err := self.closeConn()
	if first {
		// the target alone: the socket must not keep its closed cache
		memoryTarget := self.lifecycle.memoryTarget
		memoryTarget.CountBeside(dohClosedConnByteCount)
		memoryTarget.Release(dohConnReserveByteCount)
		afterConnRelease(self.Conn, func() {
			memoryTarget.ReleaseBeside(dohClosedConnByteCount)
		})
	}
	return err
}

// Closes the dialed connection: by a reset until it is opened.
func (self *dohPathConn) closeConn() error {
	if !self.opened.Load() {
		return closeConnWithReset(self.Conn)
	}
	return self.Conn.Close()
}

// Marks the connection of a cache's http client under conn opened
// (dohPathConn.opened).
func dohConnOpened(conn net.Conn) {
	if pathConn := dohPathConnOf(conn); pathConn != nil {
		pathConn.opened.Store(true)
	}
}

// The connection of a cache's http client under conn, the connection an
// http request reported it rode (httptrace.GotConnInfo), or nil.
func dohPathConnOf(conn net.Conn) *dohPathConn {
	for conn != nil {
		switch c := conn.(type) {
		case *dohPathConn:
			return c
		case *tls.Conn:
			conn = c.NetConn()
		case *dohServerHelloWatch:
			conn = c.Conn
		default:
			return nil
		}
	}
	return nil
}

// dohFlight is one in-flight resolution shared by every caller waiting on the same query. the
// leader resolves, sets the result fields (those of dohLookupResult), then closes done to
// release the waiters.
type dohFlight struct {
	done          chan struct{}
	addrs         []netip.Addr
	kept          []netip.Addr
	authoritative bool
	fresh         bool
	stale         bool
	blocked       bool
	capped        bool
	ttl           uint32
	server        string
	ownerCanceled bool
	// a network change withdrew the leader's resolution (DohCache.NetworkChanged)
	withdrawn bool
}

// The flight's published outcome, for a waiter.
func (self *dohFlight) result() dohLookupResult {
	return dohLookupResult{
		addrs:         self.addrs,
		kept:          self.kept,
		authoritative: self.authoritative,
		fresh:         self.fresh,
		stale:         self.stale,
		blocked:       self.blocked,
		capped:        self.capped,
		ttl:           self.ttl,
		server:        self.server,
		withdrawn:     self.withdrawn,
	}
}

// Publishes a leader's outcome on the flight, and returns it.
func (self *dohFlight) setResult(result dohLookupResult) dohLookupResult {
	self.addrs = result.addrs
	self.kept = result.kept
	self.authoritative = result.authoritative
	self.fresh = result.fresh
	self.stale = result.stale
	self.blocked = result.blocked
	self.capped = result.capped
	self.ttl = result.ttl
	self.server = result.server
	self.withdrawn = result.withdrawn
	return result
}

// One lookup's outcome (DohCache.lookup): what QueryResult returns, and the
// evidence the mux needs for its resolver health and block count.
type dohLookupResult struct {
	addrs []netip.Addr
	// the ones of addrs a dial tries first (DohResult.firstAddrs), none for no
	// such order
	kept []netip.Addr
	// records, or an authoritative no-record answer (NXDOMAIN, NODATA)
	authoritative bool
	// a network resolution produced the answer, records or an authoritative
	// miss: false for a cache hit, a pinned host, an answer served stale and
	// a failure
	fresh bool
	// the answer is a retained one served stale (RFC 8767) because the fresh
	// resolution failed
	stale bool
	// the authoritative miss is a filtering block: an NXDOMAIN carrying an
	// extended dns error of 15, 16 or 17 (dnsBlockEdeCode)
	blocked bool
	// the fresh resolution reached the fan-out cap (DohSettings.DohRequestCap)
	// unanswered: the path it waited on is stalled, and a retry goes through
	// other servers at once. A stale answer can be capped too.
	capped bool
	// the seconds the addresses stay valid: the least remaining lifetime of
	// the record set in the cache (its TTL, floored by MinCacheTtl), 0 for
	// no addresses
	ttl uint32
	// the DoH url whose response the fresh resolution took, empty for any
	// other answer (a cache hit, a stale answer, plain dns) and a failure.
	// For the mux's lookup log only (UpgradeMux.AddDnsLookupCallback).
	server string
	// a network change withdrew the resolution (DohCache.NetworkChanged)
	// before it answered, and the caller's context is still live: no failure
	// of the resolvers, but no answer either, and the lookup asks again
	withdrawn bool
}

// The pinned addresses of DnsResolverSettings.DohServerHostAddrs by host, lower
// case and without a trailing dot: parsed, unmapped and without repeats. An
// address that does not parse, has a zone, or is unspecified is dropped. A
// listed host keeps its entry with no usable address, so it still never
// resolves. An ip literal key is ignored: it needs no pin. nil for none.
func dohPinnedHostAddrs(rs *DnsResolverSettings) map[string][]netip.Addr {
	if rs == nil || len(rs.DohServerHostAddrs) == 0 {
		return nil
	}
	pinnedHostAddrs := make(map[string][]netip.Addr, len(rs.DohServerHostAddrs))
	for host, values := range rs.DohServerHostAddrs {
		host = dohPinnedHostKey(host)
		if host == "" {
			continue
		}
		if _, err := netip.ParseAddr(host); err == nil {
			continue
		}
		addrs := pinnedHostAddrs[host]
		if addrs == nil {
			addrs = []netip.Addr{}
		}
		for _, value := range values {
			addr, err := netip.ParseAddr(strings.TrimSpace(value))
			if err != nil || addr.Zone() != "" {
				continue
			}
			addr = addr.Unmap()
			if addr.IsUnspecified() || slices.Contains(addrs, addr) {
				continue
			}
			addrs = append(addrs, addr)
		}
		pinnedHostAddrs[host] = addrs
	}
	return pinnedHostAddrs
}

// A host as the key of the pinned host table: trimmed, lower case, without a
// trailing dot.
func dohPinnedHostKey(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

// A deep copy of DnsResolverSettings.DohServerHostAddrs, nil for nil, for the
// copies of resolver settings that clone their lists.
func cloneDohServerHostAddrs(hostAddrs map[string][]string) map[string][]string {
	if hostAddrs == nil {
		return nil
	}
	cloned := make(map[string][]string, len(hostAddrs))
	for host, addrs := range hostAddrs {
		cloned[host] = slices.Clone(addrs)
	}
	return cloned
}

// Wraps a DoH client's dial so that a pinned host (dohPinnedHostAddrs) is
// dialed at its addresses of the dial's family, raced as a stream dial races
// resolved addresses (dialHostPortRace), and never looked up: the dial below
// sees ip literals only, whether it is the tun's (which would resolve a name
// through its cache), the host's (the OS resolver) or a caller's. A pinned host
// with no address of the family fails, so a dead pin set fails closed instead
// of falling back to a lookup. Every other address passes through unchanged,
// and with no pins the dial is returned as it is. onPinned, when set, is
// called with the host and the addresses before they are dialed.
func dohPinnedDialContext(pinnedHostAddrs map[string][]netip.Addr, onPinned func(host string, addrs []netip.Addr), dial DialContextFunction) DialContextFunction {
	if len(pinnedHostAddrs) == 0 {
		return dial
	}
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return dial(ctx, network, address)
		}
		pins, ok := pinnedHostAddrs[dohPinnedHostKey(host)]
		if !ok {
			return dial(ctx, network, address)
		}
		addrs := orderDialAddrs(dialAddrsMatchNetwork(network, pins))
		if len(addrs) == 0 {
			return nil, &net.DNSError{Err: "no pinned address of the dial's family", Name: host, IsNotFound: true}
		}
		if onPinned != nil {
			HandleError(func() {
				onPinned(dohPinnedHostKey(host), addrs)
			})
		}
		return dialHostPortRace(ctx, network, port, addrs, DefaultDialFallbackDelay, dial)
	}
}

// Whether addrs is a sink answer: at least one address, every one 0.0.0.0 or
// ::. A filtering resolver answers a blocked name so (ADBLOCK3RD B4); the mux
// delivers it but never records it in the reverse index or binds it to an
// exit, as with the built-in blocker's answers.
func dnsSinkAddrs(addrs []netip.Addr) bool {
	if len(addrs) == 0 {
		return false
	}
	for _, addr := range addrs {
		if !addr.IsUnspecified() {
			return false
		}
	}
	return true
}

func dnsResolverAddrs(settings *DohSettings, remote bool, network string) []string {
	return dnsResolverAddrsWithIpv6(settings, remote, network, remoteIpv6Unroutable(settings))
}

// dnsResolverAddrs with whether the remote path cannot carry ipv6 given,
// rather than read from the owner now.
func dnsResolverAddrsWithIpv6(settings *DohSettings, remote bool, network string, ipv6Unroutable bool) []string {
	var ipv4 []string
	var ipv6 []string
	if remote {
		ipv4 = settings.DnsResolverSettings.RemoteDnsIpv4
		ipv6 = settings.DnsResolverSettings.RemoteDnsIpv6
		if ipv6Unroutable {
			// no exit carries ipv6 now: an ipv6 server could only time out
			ipv6 = nil
		}
	} else {
		ipv4 = settings.DnsResolverSettings.LocalDnsIpv4
		ipv6 = settings.DnsResolverSettings.LocalDnsIpv6
	}

	switch {
	case strings.HasSuffix(network, "6") || settings.IpVersion == 6:
		if 0 < len(ipv6) {
			return ipv6
		}
		return ipv4
	case strings.HasSuffix(network, "4") || settings.IpVersion == 4:
		if 0 < len(ipv4) {
			return ipv4
		}
		return ipv6
	default:
		// both families, operator-paired and so interleaved v4 first: the
		// plain-dns dial hook walks this list one entry per resolver attempt
		// (see NewDohCache), so two attempts cover both families whichever
		// one the path lacks
		return dualStackList(ipv4, ipv6, knownDnsServerPairs)
	}
}

// dnsLookupNetwork is the net.Resolver network for a plain-dns lookup of one
// record type: an A query must look up ip4 and an AAAA query ip6, whatever the
// cache-wide IpVersion says, or the answer of one family would be cached under
// the other's key. The second result is false when IpVersion excludes the
// record type's family, in which case the lookup is skipped.
func dnsLookupNetwork(recordType string, ipVersion int) (string, bool) {
	switch recordType {
	case "A":
		return "ip4", ipVersion != 6
	case "AAAA":
		return "ip6", ipVersion != 4
	default:
		return "", false
	}
}

func netIPAddr(ip net.IP) (netip.Addr, bool) {
	if ip4 := ip.To4(); ip4 != nil {
		addr, ok := netip.AddrFromSlice(ip4)
		return addr, ok
	}
	if ip16 := ip.To16(); ip16 != nil {
		addr, ok := netip.AddrFromSlice(ip16)
		return addr, ok
	}
	return netip.Addr{}, false
}

func authoritativeDnsMiss(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}

func NewDohCache(settings *DohSettings) *DohCache {
	lifecycle := newDohCacheLifecycle(settings.NetworkChangeRecoverySlots)
	lifecycle.memoryTarget = settings.MemoryTarget
	lifecycle.idleTimeout, lifecycle.idleConnLimit = settings.Http2ReadIdleTimeout, settings.MaxServersPerQuery
	// whether this cache's remote path rides the egress-bound host dialer
	// (DefaultDohSettings) or an owner-supplied dial context (the mux's
	// in-tunnel path) — carried into the control-dial evidence lines
	remoteBound := settings.DialContextSettings == nil
	// each resolver attempt takes the next server in the interleaved list
	// (dnsResolverAddrs), so a family the path lacks costs one attempt, not
	// a coin flip per attempt
	var remoteDnsNext atomic.Uint64
	var localDnsNext atomic.Uint64
	// the server lists and their urls' parses, once for the cache's life,
	// the plain dns resolvers' with them
	servers := newDohServerLists(settings)
	remoteResolver := &net.Resolver{
		PreferGo: true,
		Dial: lifecycle.dialContext(func(ctx context.Context, network string, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			localAddrs := servers.dnsResolverAddrs(settings, true, network)
			if len(localAddrs) == 0 {
				return nil, fmt.Errorf("no remote DNS resolvers configured")
			}
			localAddr := localAddrs[int((remoteDnsNext.Add(1)-1)%uint64(len(localAddrs)))]
			addr = net.JoinHostPort(localAddr, port)
			conn, err := settings.DialContext(ctx, network, addr)
			logControlDialResult(settings.Log, "dns", remoteBound, network, addr, conn, err)
			return conn, err
		}),
	}

	netDialer := settings.NetDialer()
	localResolver := &net.Resolver{
		PreferGo: true,
		Dial: lifecycle.dialContext(func(ctx context.Context, network string, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			localAddrs := servers.dnsResolverAddrs(settings, false, network)
			if len(localAddrs) == 0 {
				return nil, fmt.Errorf("no local DNS resolvers configured")
			}
			localAddr := localAddrs[int((localDnsNext.Add(1)-1)%uint64(len(localAddrs)))]
			addr = net.JoinHostPort(localAddr, port)
			conn, err := netDialer.DialContext(ctx, network, addr)
			logControlDialResult(settings.Log, "dns", true, network, addr, conn, err)
			return conn, err
		}),
	}

	maxResolutions := settings.MaxConcurrentResolutions
	if maxResolutions <= 0 {
		maxResolutions = 4 * dnsTargetHttpConcurrency(settings.MemoryTarget.Capacity(), settings.ResponseMaxByteCount, 16)
	}

	// a pinned DoH server host is dialed at its addresses on both paths and never
	// looked up (DnsResolverSettings.DohServerHostAddrs). The tunnel path reports
	// the pins as the host's addresses, as a resolution of the name would
	// (DohServerResolvedCallback), so the reverse index names them.
	pinnedHostAddrs := dohPinnedHostAddrs(settings.DnsResolverSettings)
	onRemotePinned := func(host string, addrs []netip.Addr) {
		if settings.DohServerResolvedCallback != nil {
			settings.DohServerResolvedCallback(host, addrs)
		}
	}
	// distinct TLS session caches per dial path: a ticket obtained via the host egress
	// (localClient) must never be redeemed through the tunnel (remoteClient) — ticket reuse
	// across paths would let the DoH server link the host address with the tunnel egress.
	// Within a path, resumption saves a handshake round trip on every re-dial.
	// the remote dials take the owner's dial cap
	// (DohSettings.DohDialCap) and, without one, its tries (DohDialTries)
	remoteDialContext := dohCappedDialContext(settings, dohRetriedDialContext(settings.DohDialTries, settings.DialContext))
	// one count of the named handshakes and their nameless retries for both
	// paths (net_http_doh_tls_name.go)
	tlsNameCounts := &dohTlsNameCounts{}
	// each path's lookups go out on its post-quantum client while the owner
	// requires it (net_http_doh_key_exchange.go)
	remoteDialPath := dohRemoteDialPath(settings)
	// each http client's connections are kept with the network path they were dialed on, so a
	// network change closes them (NetworkChanged)
	httpClient, postQuantumHttpClient := newDohHttpClients(settings, lifecycle.connDialContext(dohPinnedDialContext(pinnedHostAddrs, onRemotePinned, wrapDohDial(settings.Log, remoteDialPath, remoteDialContext))), tlsNameCounts, remoteDialPath)
	localHttpClient, localPostQuantumHttpClient := newDohHttpClients(settings, lifecycle.connDialContext(dohPinnedDialContext(pinnedHostAddrs, nil, wrapDohDial(settings.Log, dohPathHost, netDialer.DialContext))), tlsNameCounts, dohPathHost)
	// one in-flight-request semaphore and one stats table shared across the remote + local clients,
	// so the cap bounds the cache's total concurrent DoH requests, with the lifecycle's recovery
	// slots beside it
	httpConcurrency := maxConcurrentHttpRequests(settings)
	httpSem := make(chan struct{}, httpConcurrency)
	primarySem := newDohPrimarySem(httpConcurrency, settings.DohServerHedgeReserve)
	// the lead servers' reserve is cache wide too, so the defaults of every
	// lookup together leave it free
	leadDohUrls := dohLeadUrls(settings)
	followerSem := newDohFollowerSem(httpConcurrency, settings.DohServerLeadReserve, leadDohUrls)
	activeQueries := &atomic.Int64{}
	stats := newServerStats(settings)
	stats.stallDemotion = settings.DohServerStallDemotion
	stats.plainHoldoff = settings.DohServerPlainHoldoff
	// seed the fan-out order from the last session's per-server scores (if the owner
	// persisted any), so the first queries pick the known-fastest server instead of
	// spending the first minutes re-learning the ordering
	stats.seed(settings.ServerStatsSeed)

	// the hostname-form remote doh server names (see the field doc)
	dohServerNames := map[string]bool{}
	if settings.DnsResolverSettings != nil {
		dohUrlLists := [][]string{
			settings.DnsResolverSettings.RemoteDohUrlsIpv4,
			settings.DnsResolverSettings.RemoteDohUrlsIpv6,
		}
		for _, dohUrls := range dohUrlLists {
			for _, dohUrl := range dohUrls {
				u, err := url.Parse(strings.TrimSpace(dohUrl))
				if err != nil {
					continue
				}
				host := u.Hostname()
				if host == "" {
					continue
				}
				if _, err := netip.ParseAddr(host); err != nil {
					dohServerNames[strings.ToLower(host)] = true
				}
			}
		}
	}

	siblings := dohServerSiblings(settings.DnsResolverSettings)

	cache := &DohCache{
		remoteClient:          &dohClient{httpClient: httpClient, postQuantumHttpClient: postQuantumHttpClient, postQuantumRequired: settings.PostQuantumRequired, testingBuiltInDohUrl: settings.testingBuiltInDohUrl, path: remoteDialPath, log: loggerOrDefault(settings.Log), httpSem: httpSem, primarySem: primarySem, followerSem: followerSem, activeQueries: activeQueries, stats: stats, memoryTarget: settings.MemoryTarget, responseMaxByteCount: settings.ResponseMaxByteCount, lifecycle: lifecycle, captureRoute: settings.DialContextSettings != nil, siblings: siblings, leadDohUrls: leadDohUrls, servers: servers, header: newDohRequestHeader()},
		localClient:           &dohClient{httpClient: localHttpClient, postQuantumHttpClient: localPostQuantumHttpClient, postQuantumRequired: settings.PostQuantumRequired, testingBuiltInDohUrl: settings.testingBuiltInDohUrl, path: dohPathHost, log: loggerOrDefault(settings.Log), httpSem: httpSem, primarySem: primarySem, followerSem: followerSem, activeQueries: activeQueries, stats: stats, memoryTarget: settings.MemoryTarget, responseMaxByteCount: settings.ResponseMaxByteCount, lifecycle: lifecycle, siblings: siblings, leadDohUrls: leadDohUrls, servers: servers, header: newDohRequestHeader()},
		remoteResolver:        remoteResolver,
		localResolver:         localResolver,
		bootstrapLookupIP:     newBootstrapPlainDnsLookup(settings, servers, lifecycle, netDialer),
		settings:              settings,
		log:                   loggerOrDefault(settings.Log),
		dohServerNames:        dohServerNames,
		servers:               servers,
		pinnedHostAddrs:       pinnedHostAddrs,
		queryResultExpiration: map[DohKey]*DohResult{},
		inflight:              map[DohKey]*dohFlight{},
		resolveSem:            make(chan struct{}, maxResolutions),
		lifecycle:             lifecycle,
		tlsNameCounts:         tlsNameCounts,
	}
	cache.removeReclaimer = settings.MemoryTarget.AddReclaimer(cache.reclaim)
	return cache
}

// A dial bounded by the owner's cap (DohSettings.DohDialCap): the one that
// applies at its start, or, for a dial that starts with none, the one that
// applies once the path has answered (DohSettings.DohPathProven), from then.
// Either ends the dial as a timeout, which demotes its server. Without a cap
// callback, the dial itself.
func dohCappedDialContext(settings *DohSettings, dial DialContextFunction) DialContextFunction {
	// the callbacks and not settings, which reach the cache's owner
	// (dohHeldDial)
	dialCap := settings.DohDialCap
	pathProven := settings.DohPathProven
	if dialCap == nil {
		return dial
	}
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		dialTimeout, proven := dohPathCap(dialCap, pathProven)
		if 0 < dialTimeout {
			dialCtx, dialCancel := context.WithTimeout(ctx, dialTimeout)
			defer dialCancel()
			return dial(dialCtx, network, address)
		}
		if proven == nil {
			return dial(ctx, network, address)
		}
		dialCtx, dialCancel := context.WithCancelCause(ctx)
		defer dialCancel(nil)
		stop := context.AfterFunc(proven, func() {
			dialTimeout := dialCap()
			if dialTimeout <= 0 {
				return
			}
			timer := time.AfterFunc(dialTimeout, func() {
				dialCancel(context.DeadlineExceeded)
			})
			// the dial's end stops it
			context.AfterFunc(dialCtx, func() {
				timer.Stop()
			})
		})
		defer stop()
		conn, err := dial(dialCtx, network, address)
		if err != nil && context.Cause(dialCtx) == context.DeadlineExceeded {
			// the dialer saw a cancellation
			return nil, fmt.Errorf("dial %s: %w", address, context.DeadlineExceeded)
		}
		return conn, err
	}
}

// A dial made of the tries the owner reports at its start
// (DohSettings.DohDialTries), one after another; with none, or a nil
// dialTries, the dial itself. Only a try's own end starts the next: a dial
// that fails, as on a refusal, has failed. While tries are reported, some dials
// are still the dial itself (dohDialTurns). The turn is the path's, not a
// server's: the next lookup asks other servers.
func dohRetriedDialContext(dialTries func() []time.Duration, dial DialContextFunction) DialContextFunction {
	if dialTries == nil {
		return dial
	}
	turns := &dohDialTurns{}
	return func(ctx context.Context, network string, address string) (net.Conn, error) {
		tries := dialTries()
		if len(tries) == 0 {
			turns.reset()
			return dial(ctx, network, address)
		}
		inTries := turns.start()
		var conn net.Conn
		var err error
		defer func() {
			turns.end(inTries, err == nil)
		}()
		if !inTries {
			conn, err = dial(ctx, network, address)
			return conn, err
		}
		for _, tryTimeout := range tries {
			ended := func() bool {
				tryCtx, tryCancel := context.WithTimeout(ctx, tryTimeout)
				defer tryCancel()
				conn, err = dial(tryCtx, network, address)
				return err != nil && tryCtx.Err() != nil
			}()
			if !ended || ctx.Err() != nil {
				break
			}
		}
		return conn, err
	}
}

// Which dials of a cold path are made of tries, and which are one connect
// (dohRetriedDialContext). The tries find a path that is back, the one connect
// crosses a path whose connect takes longer than a try, and nothing tells
// which of the two the path is. So of the dials that wait at the same time, as
// the two of a lookup do, half are of each kind. One that waits alone is of the
// other kind than the last, and one connect after the path carried one: it then
// costs a slow path nothing.
// Safe for concurrent use.
type dohDialTurns struct {
	stateLock sync.Mutex
	// the waiting dials of each kind
	triesCount int
	oneCount   int
	// the last dial that started was one connect
	oneLast bool
}

// Reports whether the dial that starts is made of tries; end it with end.
func (self *dohDialTurns) start() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	inTries := self.triesCount < self.oneCount || self.triesCount == self.oneCount && self.oneLast
	if inTries {
		self.triesCount += 1
	} else {
		self.oneCount += 1
	}
	self.oneLast = !inTries
	return inTries
}

func (self *dohDialTurns) end(inTries bool, connected bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if inTries {
		self.triesCount -= 1
	} else {
		self.oneCount -= 1
	}
	if connected {
		self.oneLast = false
	}
}

// The path carries answers: its next cold dial is one connect.
func (self *dohDialTurns) reset() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.oneLast = false
}

// The cap that applies now (DohSettings.DohRequestCap or DohDialCap), or zero
// and the context that ends at the path's next answer
// (DohSettings.DohPathProven), nil without one. The cap is read again after
// the context is taken, so an answer between the two is not missed.
func dohPathCap(pathCap func() time.Duration, pathProven func() context.Context) (time.Duration, context.Context) {
	if pathCap == nil {
		return 0, nil
	}
	if timeout := pathCap(); 0 < timeout {
		return timeout, nil
	}
	if pathProven == nil {
		return 0, nil
	}
	proven := pathProven()
	if timeout := pathCap(); 0 < timeout {
		return timeout, nil
	}
	return 0, proven
}

func maxConcurrentHttpRequests(settings *DohSettings) int {
	if 0 < settings.MaxConcurrentHttpRequests {
		return settings.MaxConcurrentHttpRequests
	}
	return dnsTargetHttpConcurrency(settings.MemoryTarget.Capacity(), settings.ResponseMaxByteCount, 16)
}

func newDohPrimarySem(httpConcurrency int, hedgeReserve int) chan struct{} {
	reserve := min(max(0, hedgeReserve), max(0, httpConcurrency-1))
	if reserve == 0 {
		return nil
	}
	return make(chan struct{}, httpConcurrency-reserve)
}

// The lead servers of settings (DohSettings.NamedRemoteDohUrls): the servers a
// user named and, with RegionalRemoteDoh, the regional presets of the ingress
// country, which are the servers remoteDohUrls puts ahead of the defaults. nil
// for none, as for the tunnel's settings.
func dohLeadUrls(settings *DohSettings) map[string]bool {
	dohUrls := settings.NamedRemoteDohUrls
	if settings.RegionalRemoteDoh {
		ingressDnsStrategy := IngressDnsStrategyForCountry(settings.IngressCountryCode)
		dohUrls = slices.Concat(dohUrls, ingressDnsStrategy.DohUrlsIpv4, ingressDnsStrategy.DohUrlsIpv6)
	}
	if len(dohUrls) == 0 {
		return nil
	}
	leadDohUrls := make(map[string]bool, len(dohUrls))
	for _, dohUrl := range dohUrls {
		leadDohUrls[dohUrl] = true
	}
	return leadDohUrls
}

// The share of the request slots the servers outside the lead tier may hold:
// all but the lead reserve (DohSettings.DohServerLeadReserve), and at least
// one. nil, no share, without a lead server or a reserve.
func newDohFollowerSem(httpConcurrency int, leadReserve int, leadDohUrls map[string]bool) chan struct{} {
	reserve := min(max(0, leadReserve), max(0, httpConcurrency-1))
	if reserve == 0 || len(leadDohUrls) == 0 {
		return nil
	}
	return make(chan struct{}, httpConcurrency-reserve)
}

// CloseIdleConnections releases the cache's currently idle pooled DoH
// connections while keeping the cache usable. Network changes and memory
// pressure use this operation before a later query or warm re-dials.
func (self *DohCache) CloseIdleConnections() {
	self.remoteClient.closeIdleConnections()
	self.localClient.closeIdleConnections()
}

// NetworkChanged withdraws the cache's work on the network path it used until
// now, while the cache stays open and keeps its answers and server stats.
// Before it returns, every resolution, request and dial admitted before it,
// those net/http detached from a canceled request included, has its context
// canceled, and every connection dialed before it, idle or in use, is closed,
// which also ends a tls handshake in progress. A lookup or forward whose
// attempt was withdrawn asks again on the new path at once, within its own
// deadline and the cache's RequestTimeout from its start, rather than fail
// (lookup, forward). Until the withdrawn requests return their request slots,
// requests of the new path may use the recovery slots
// (DohSettings.NetworkChangeRecoverySlots).
func (self *DohCache) NetworkChanged() {
	self.lifecycle.networkChanged(errDohNetworkChanged)
	self.CloseIdleConnections()
}

// NetworkChanged without asking again: a withdrawn lookup or forward ends as
// a canceled one does. For a resolver over the host network whose owner
// decides when it may ask the host at all (the mux's fallback,
// DnsUpgradeSettings.FallbackUntilTunnelReady): an ask after the change could
// come after that owner's window closed. Such a cache sets no
// DohSettings.RefreshAheadFraction: a lookup that joined a resolution ahead of
// an answer's end would ask again.
func (self *DohCache) networkChangedWithoutRetry() {
	self.lifecycle.networkChanged(context.Canceled)
	self.CloseIdleConnections()
}

// Close permanently retires the cache. It cancels and joins both HTTP
// requests and transport dials, including dials net/http detached from their
// initiating request for possible reuse, before closing every connection, idle
// or not. The cached answers are dropped and their charge given back to the
// owner's dns memory target (DohSettings.MemoryTarget); nothing is cached after
// it.
func (self *DohCache) Close() {
	self.lifecycle.shutdown()
	self.removeReclaimer()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.cacheClosed = true
		self.clearLocked()
		self.closePruneLocked()
	}()
	self.CloseIdleConnections()
}

// ServerScores returns the per-server success scores driving the fan-out order, for the owner
// to persist and pass back as ServerStatsSeed on the next construction (the remote and local
// clients share one stats table, so this is the cache's full view).
func (self *DohCache) ServerScores() map[string]float64 {
	return self.remoteClient.stats.scores()
}

// Warm opens the cache's DoH server connections ahead of the first real query: it issues one
// minimal query (dohWarmDomain) to each of the top serverCount servers in the current weighted
// order — with a seeded ordering (ServerStatsSeed), the servers the next real queries will
// actually pick — paying the TCP+TLS+h2 handshake off the user's critical path. A remote-DoH
// cache warms through the tun dialer: a dial parked on a still-establishing tunnel completes
// the handshake the moment the tunnel can carry traffic, so calling this at connect start
// self-times to the earliest useful moment. A local-DoH cache (the mux's host-egress fallback)
// warms over the host dialer. Results are recorded into the server stats but never the answer
// cache. Blocking (bounded by RequestTimeout, or the owner's shorter DohRequestCap) and reports
// whether any server answered; run it in the background.
func (self *DohCache) Warm(ctx context.Context, serverCount int) bool {
	if self.lifecycle.retired.Load() {
		return false
	}
	queryLifetimeCtx, queryLifetimeDone, ok := self.lifecycle.context(ctx)
	if !ok {
		return false
	}
	defer queryLifetimeDone()
	ctx = queryLifetimeCtx

	settings := self.settings
	rs := settings.DnsResolverSettings
	if rs == nil || settings.RequestTimeout <= 0 {
		return false
	}
	var client *dohClient
	var dohUrls []string
	switch {
	case rs.EnableRemoteDoh:
		client = self.remoteClient
		dohUrls = self.servers.remoteDohUrls(settings)
	case rs.EnableLocalDoh:
		client = self.localClient
		dohUrls = self.servers.localDohUrls(settings)
	default:
		return false
	}
	// the servers a lookup would ask now, held to the hybrid while the owner
	// requires post-quantum (dohClient.keyExchangePass), warmed as it would
	// ask them
	pass, servers := client.keyExchangePass(dohUrls, &dohPlainRefusals{})
	// the first serverCount, of both ip families when the order holds both
	// (fanOutServers); all for zero
	ordered := client.fanOutServers(client.launchOrder(servers), serverCount)
	if len(ordered) == 0 {
		return false
	}

	// bounded like a lookup's fan-out: by RequestTimeout, or by the shorter
	// cap the owner applies now (DohSettings.DohRequestCap), so a warm
	// through a stalled path ends when a lookup's attempt would
	warmTimeout, _ := dohFanOutTimeout(settings)
	queryCtx, queryCancel := context.WithTimeout(pass.context(ctx), warmTimeout)
	defer queryCancel()

	var successCount atomic.Int32
	var successCancelOnce sync.Once
	var failureLock sync.Mutex
	var firstFailure string
	var warmWg sync.WaitGroup
	for _, dohUrl := range ordered {
		// respect the shared in-flight cap, the lead servers' reserve and the
		// byte budget like any real request, so a warm can never crowd out a
		// user query
		follower := !client.leadDohUrls[dohUrl]
		admission, admitted := client.admitRequest(queryCtx, false, follower)
		if !admitted {
			break
		}
		warmWg.Add(1)
		go HandleError(func() {
			defer warmWg.Done()
			defer client.releaseRequest(admission)
			result, queryErr := client.queryWireDetailed(queryCtx, dohUrl, "A", dohWarmDomain)
			// a built-in endpoint's filtered answer earns no success credit here
			// either (see dohBuiltInEndpoints)
			if self.servers.guarded(dohUrl) {
				result = dohGuardedResult(result)
			}
			ok := 0 < len(result.AddrTtls) || result.Miss
			if ok {
				client.stats.record(dohUrl, true)
				successCount.Add(1)
				// Warm needs one usable connection, not every configured
				// provider. Cancel a dead/slow sibling immediately; waiting for
				// all probes made one broken server consume the full timeout
				// even after another had already proved the tunnel path.
				successCancelOnce.Do(queryCancel)
			} else if successCount.Load() == 0 {
				client.stats.record(dohUrl, false)
				// the url by scheme and host only: its path can hold a personal id
				var failure string
				if queryErr != nil {
					failure = queryErr.Error()
				} else {
					failure = fmt.Sprintf("%s returned no usable A answer", DohUrlForLog(dohUrl))
				}
				failureLock.Lock()
				if firstFailure == "" {
					firstFailure = failure
				}
				failureLock.Unlock()
			}
		})
	}
	warmWg.Wait()
	if 0 < successCount.Load() {
		return true
	}
	if firstFailure != "" {
		self.log.Infof("[dns]warm failed: %s\n", firstFailure)
	}
	return false
}

// probe asks every remote DoH url of the cache for the A records of name, once
// each and concurrently, and returns each url's response in the cache's url
// order (see UpgradeMux.ProbeDnsResolver). It reads nothing from and writes
// nothing to the answer cache, records no server score, fires no callback and
// applies no guard: the responses are reported as the servers sent them. Each
// request holds an in-flight slot and the dns memory reservation like any
// query and is bounded by ctx and RequestTimeout. nil when the cache has no
// remote DoH.
func (self *DohCache) probe(ctx context.Context, name string) []DnsResolverProbeResult {
	if self.lifecycle.retired.Load() {
		return nil
	}
	probeLifetimeCtx, probeLifetimeDone, ok := self.lifecycle.context(ctx)
	if !ok {
		return nil
	}
	defer probeLifetimeDone()

	settings := self.settings
	rs := settings.DnsResolverSettings
	if rs == nil || !rs.EnableRemoteDoh || settings.RequestTimeout <= 0 {
		return nil
	}
	dohUrls := self.servers.remoteDohUrls(settings)
	if len(dohUrls) == 0 {
		return nil
	}
	results := make([]DnsResolverProbeResult, len(dohUrls))
	for i, dohUrl := range dohUrls {
		results[i].Url = dohUrl
	}
	asciiName, err := Punycode(name)
	if err != nil {
		for i := range results {
			results[i].Err = fmt.Errorf("probe name: %w", err)
		}
		return results
	}

	queryCtx, queryCancel := context.WithTimeout(probeLifetimeCtx, settings.RequestTimeout)
	defer queryCancel()
	client := self.remoteClient
	var probeWg sync.WaitGroup
	for i, dohUrl := range dohUrls {
		// a slot and the byte reservation like any request, counted as one
		// for the recovery slots (DohSettings.NetworkChangeRecoverySlots)
		admission, admitted := client.admitRequest(queryCtx, false, false)
		if !admitted {
			results[i].Err = context.Cause(queryCtx)
			if results[i].Err == nil {
				results[i].Err = fmt.Errorf("probe %s: no request slot", DohUrlForLog(dohUrl))
			}
			continue
		}
		probeWg.Add(1)
		go HandleError(func() {
			defer probeWg.Done()
			defer client.releaseRequest(admission)
			data, err := client.queryWireRawDetailed(queryCtx, dohUrl, dnsmessage.TypeA, asciiName)
			if err != nil {
				results[i].Err = err
				return
			}
			results[i] = dnsProbeResult(dohUrl, data)
		})
	}
	probeWg.Wait()
	return results
}

// One url's probe result from its raw response: the response code, the A
// records and the extended dns error codes. A response that does not parse
// past its header is no answer.
func dnsProbeResult(dohUrl string, response []byte) DnsResolverProbeResult {
	result := DnsResolverProbeResult{Url: dohUrl}
	var p dnsmessage.Parser
	header, err := p.Start(response)
	if err != nil {
		result.Err = fmt.Errorf("probe %s: malformed response: %w", DohUrlForLog(dohUrl), err)
		return result
	}
	result.Answered = true
	result.RCode = header.RCode
	if err := p.SkipAllQuestions(); err != nil {
		return result
	}
	for {
		ah, err := p.AnswerHeader()
		if err != nil {
			// dnsmessage.ErrSectionDone, or a malformed answer
			if err != dnsmessage.ErrSectionDone {
				return result
			}
			break
		}
		if ah.Type != dnsmessage.TypeA {
			if err := p.SkipAnswer(); err != nil {
				return result
			}
			continue
		}
		r, err := p.AResource()
		if err != nil {
			return result
		}
		result.Addrs = append(result.Addrs, netip.AddrFrom4(r.A))
	}
	result.EdeCodes = dnsResponseEdeCodes(&p)
	return result
}

// ShedMemory drops the query result cache, giving its charge back to the owner's dns memory
// target, and releases the pooled connections, for the host's memory pressure signal.
// Subsequent queries re-resolve and re-dial.
func (self *DohCache) ShedMemory() {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.clearLocked()
	}()
	self.CloseIdleConnections()
}

// The bytes one cached answer holds, estimated from what it keeps: the
// entry and its map slot (dohCacheEntryBaseByteCount), its key, each address
// with its expiration (dohCacheAddressByteCount), and a raw response's wire.
func dohCacheEntryByteCount(key DohKey, result *DohResult) ByteCount {
	return dohCacheEntryBaseByteCount +
		ByteCount(len(key.RecordType)+len(key.Domain)) +
		dohCacheAddressByteCount*ByteCount(len(result.AddrExpirations)) +
		dohCacheKeptAddressByteCount*ByteCount(len(result.kept)+len(result.failed)) +
		ByteCount(cap(result.Response))
}

// Estimates of Go object sizes, for dohCacheEntryByteCount: a DohResult with
// its address map header and the cache map's slot for it, one address map
// entry (a netip.Addr, a time.Time and the map's per-entry slack), and one
// address of DohResult.kept or DohResult.failed.
const (
	dohCacheEntryBaseByteCount   ByteCount = 256
	dohCacheAddressByteCount     ByteCount = 64
	dohCacheKeptAddressByteCount ByteCount = 24
)

func (self *DohCache) pruneCacheLocked(now time.Time, reserve int) {
	byteCount := ByteCount(0)
	for key, result := range self.queryResultExpiration {
		// an expired entry is retained while it is still stale-servable (RFC 8767, see
		// StaleServeBound) so a resolution failure during that window can fall back to it.
		// memory stays bounded regardless: the CacheMaxEntries and CacheMaxByteCount caps below
		// evict oldest-first over ALL entries, fresh and stale alike.
		if !hostBefore(now, result.pruneTime(self.settings.MissExpiration, self.settings.StaleServeBound)) {
			self.removeLocked(key)
		} else {
			byteCount += dohCacheEntryByteCount(key, result)
		}
	}

	maxEntries := self.settings.CacheMaxEntries
	maxByteCount := self.settings.CacheMaxByteCount
	for maxEntries < len(self.queryResultExpiration)+reserve || 0 < maxByteCount && maxByteCount < byteCount {
		oldestKey, ok := self.oldestLocked(nil)
		if !ok {
			return
		}
		byteCount -= dohCacheEntryByteCount(oldestKey, self.queryResultExpiration[oldestKey])
		self.removeLocked(oldestKey)
	}
}

// The key of the oldest cached answer, other than except's when it is not
// nil. false when there is none.
func (self *DohCache) oldestLocked(except *DohKey) (DohKey, bool) {
	var oldestKey DohKey
	var oldestTime time.Time
	found := false
	for key, result := range self.queryResultExpiration {
		if except != nil && key == *except {
			continue
		}
		if !found || result.Time.Before(oldestTime) {
			oldestKey = key
			oldestTime = result.Time
			found = true
		}
	}
	return oldestKey, found
}

// Keeps r as the newest answer of q, in place of the one q held, within the
// cache's caps (pruneCacheLocked) and the owner's dns memory target
// (DohSettings.MemoryTarget). Its estimated bytes (dohCacheEntryByteCount)
// are charged without waiting. Within the bytes the cache keeps in any case
// (dohCacheKeptByteCount) they are counted, whatever the target has left.
// Past those they are taken only while the target keeps the requests'
// headroom (dohCacheTargetRequestByteCount) beside them, and while it lacks
// the room, the cache's oldest other answers are evicted; with none left the
// answer is not kept. Caching never blocks or fails a resolution. A closed
// cache keeps nothing.
func (self *DohCache) storeLocked(q DohKey, r *DohResult, now time.Time) {
	if self.cacheClosed {
		return
	}
	self.removeLocked(q)
	self.queryResultExpiration[q] = r
	self.pruneCacheLocked(now, 0)
	if self.queryResultExpiration[q] != r {
		// larger than the whole byte bound: the caps evicted it
		return
	}
	byteCount := dohCacheEntryByteCount(q, r)
	keepByteCount := dohCacheTargetRequestByteCount(self.settings.MemoryTarget.Capacity())
	keptByteCount := dohCacheKeptByteCount(self.settings.CacheMaxByteCount, self.settings.MemoryTarget.Capacity())
	for {
		if self.cacheChargeByteCount+byteCount <= keptByteCount {
			self.settings.MemoryTarget.Count(byteCount)
			break
		}
		if self.settings.MemoryTarget.TryReserveLeaving(byteCount, keepByteCount) {
			break
		}
		oldestKey, ok := self.oldestLocked(&q)
		if !ok {
			delete(self.queryResultExpiration, q)
			return
		}
		self.removeLocked(oldestKey)
	}
	r.cacheChargeByteCount = byteCount
	self.cacheChargeByteCount += byteCount
	self.armPruneLocked(r.pruneTime(self.settings.MissExpiration, self.settings.StaleServeBound))
}

// Drops the cached answer of q, if any, and gives its charge back to the
// owner's dns memory target.
func (self *DohCache) removeLocked(q DohKey) {
	r, ok := self.queryResultExpiration[q]
	if !ok {
		return
	}
	delete(self.queryResultExpiration, q)
	if 0 < r.cacheChargeByteCount {
		self.settings.MemoryTarget.Release(r.cacheChargeByteCount)
		self.cacheChargeByteCount -= r.cacheChargeByteCount
		r.cacheChargeByteCount = 0
	}
}

// Evicts the cache's oldest answers until they gave back at least byteCount
// of their charge to the owner's dns memory target, or the cache is down to
// what it keeps in any case (dohCacheKeptByteCount), and returns what they
// gave back: past that, the target's work in flight comes before answers that
// can be asked for again (MemoryTarget.AddReclaimer).
func (self *DohCache) reclaim(byteCount ByteCount) ByteCount {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	heldByteCount := self.cacheChargeByteCount
	keptByteCount := dohCacheKeptByteCount(self.settings.CacheMaxByteCount, self.settings.MemoryTarget.Capacity())
	for keptByteCount < self.cacheChargeByteCount && heldByteCount-self.cacheChargeByteCount < byteCount {
		oldestKey, ok := self.oldestLocked(nil)
		if !ok {
			break
		}
		self.removeLocked(oldestKey)
	}
	return heldByteCount - self.cacheChargeByteCount
}

// Drops every cached answer and gives their charge back to the owner's dns
// memory target.
func (self *DohCache) clearLocked() {
	clear(self.queryResultExpiration)
	if 0 < self.cacheChargeByteCount {
		self.settings.MemoryTarget.Release(self.cacheChargeByteCount)
		self.cacheChargeByteCount = 0
	}
	self.stopPruneLocked()
}

// Query resolves a record to addresses, returning an empty slice both on an authoritative
// no-record answer and on a resolution failure. Use QueryResult to tell the two apart.
func (self *DohCache) Query(ctx context.Context, recordType string, domain string) []netip.Addr {
	addrs, _ := self.QueryResult(ctx, recordType, domain)
	return addrs
}

// QueryResult resolves a record and reports whether the answer was authoritative. authoritative
// is true when the resolver returned records or an authoritative no-record answer (NXDOMAIN /
// NODATA), and false when the resolution failed (timeout, ctx canceled, all resolvers errored)
// — a caller can map false+empty to SERVFAIL so a client retries instead of treating it as an
// authoritative "no address". Concurrent identical queries are coalesced onto one resolution
// (single-flight), and concurrent resolutions are bounded (MaxConcurrentResolutions).
//
// Serve-stale (RFC 8767): when a fresh resolution would return non-authoritative empty (the
// SERVFAIL shape) and an expired-but-retained answer for the key exists inside
// StaleServeBound, the stale answer is served instead — reported as authoritative, because
// this method's callers use the flag only to decide answer-vs-SERVFAIL and the stale answer
// exists precisely to avoid the SERVFAIL. An authoritative fresh answer (records or
// NXDOMAIN/NODATA) is never overridden by stale data; it also overwrites the retained entry
// through the normal resolve() caching. The stale entry never suppresses the resolution attempt
// itself — every expired-entry query still resolves (or joins the in-flight resolution) first.
func (self *DohCache) QueryResult(ctx context.Context, recordType string, domain string) (addrs []netip.Addr, authoritative bool) {
	result := self.lookup(ctx, recordType, domain)
	return result.addrs, result.authoritative
}

// QueryResult with the evidence of the outcome (dohLookupResult): whether a
// network resolution produced it, whether it was served stale, and whether a
// miss was a filtering block. A pinned host (DnsResolverSettings.
// DohServerHostAddrs) is answered from its pins before anything else, never
// resolved, cached or held behind the resolution bounds: it is the name a DoH
// request through this cache's own tun dials. A resolution a network change
// withdrew (NetworkChanged), as one whose owner was canceled while this caller
// waited on it, is asked again at once, on the new path, within ctx and
// RequestTimeout from the lookup's start.
func (self *DohCache) lookup(ctx context.Context, recordType string, domain string) (result dohLookupResult) {
	if addrs, ok := self.pinnedHostAnswer(recordType, domain); ok {
		return self.pinnedLookupResult(addrs)
	}

	callerCtx := ctx
	ctx, observation := newDohResolverObservation(ctx, dohRemoteDialPath(self.settings), dohScopeAddress)
	defer func() {
		resultCtx := callerCtx
		if resultCtx.Err() == nil && self.lifecycle.ctx.Err() != nil {
			resultCtx = self.lifecycle.ctx
		}
		observation.finish(self.log, dohFinalResolverOutcomeCapped(resultCtx, 0 < len(result.addrs), result.authoritative, result.stale, result.capped))
	}()

	q := NewDohKey(recordType, domain)
	retryDeadline := time.Now().Add(self.settings.RequestTimeout)
	var retry bool
	result, retry = self.queryResult(ctx, q)
	if !retry || ctx.Err() != nil || self.lifecycle.retired.Load() || self.settings.RequestTimeout <= 0 {
		return result
	}

	// One remaining-budget owner covers every handoff, never one deferred
	// cancel per generation. The first replacement may start immediately.
	retryCtx, retryCancel := context.WithDeadline(ctx, retryDeadline)
	defer retryCancel()
	for {
		if retryCtx.Err() != nil || self.lifecycle.retired.Load() {
			return dohLookupResult{}
		}
		reconnect := NewPacedReconnect(DefaultDialFallbackDelay)
		result, retry = self.queryResult(retryCtx, q)
		if !retry {
			return result
		}
		// Repeated foreign cancellation cannot spin or replenish the budget.
		select {
		case <-retryCtx.Done():
			return dohLookupResult{}
		case <-self.lifecycle.ctx.Done():
			return dohLookupResult{}
		case <-reconnect.After():
		}
	}
}

// Whether domain is a pinned DoH server host (dohPinnedHostAddrs).
func (self *DohCache) pinnedHost(domain string) bool {
	if len(self.pinnedHostAddrs) == 0 {
		return false
	}
	_, ok := self.pinnedHostAddrs[dohPinnedHostKey(domain)]
	return ok
}

// The answer to a lookup of a pinned DoH server host: its addresses of the
// record type's family, authoritative even when there are none, so a dial of
// the name uses the other family and never falls through to a resolver. Any
// other record type of a pinned host answers empty. ok is false for a host
// that is not pinned. The pins are reported like a resolution of the name
// (DohServerResolvedCallback).
func (self *DohCache) pinnedHostAnswer(recordType string, domain string) (addrs []netip.Addr, ok bool) {
	if len(self.pinnedHostAddrs) == 0 {
		return nil, false
	}
	host := dohPinnedHostKey(domain)
	pins, ok := self.pinnedHostAddrs[host]
	if !ok {
		return nil, false
	}
	addrs = []netip.Addr{}
	switch strings.ToUpper(recordType) {
	case "A":
		for _, pin := range pins {
			if pin.Is4() {
				addrs = append(addrs, pin)
			}
		}
	case "AAAA":
		for _, pin := range pins {
			if pin.Is6() {
				addrs = append(addrs, pin)
			}
		}
	}
	if 0 < len(addrs) && self.settings.DohServerResolvedCallback != nil {
		HandleError(func() {
			self.settings.DohServerResolvedCallback(host, addrs)
		})
	}
	return addrs, true
}

// The lookup result of a pinned host's answer (pinnedHostAnswer): authoritative,
// valid for MinCacheTtl like any shortest cached answer, never fresh evidence.
func (self *DohCache) pinnedLookupResult(addrs []netip.Addr) dohLookupResult {
	return dohLookupResult{
		addrs:         addrs,
		authoritative: true,
		ttl:           dohTtlSeconds(self.settings.MinCacheTtl),
	}
}

// cachedLookup answers a lookup from the cache alone, without a network
// resolution or a resolution slot: a pinned host, or a fresh cached entry
// (records or an authoritative miss) of the key. ok is false otherwise,
// including for an entry only stale-usable (see staleLookup). The result is
// what lookup would return for it, with its remaining ttl.
func (self *DohCache) cachedLookup(recordType string, domain string, now time.Time) (result dohLookupResult, ok bool) {
	if addrs, ok := self.pinnedHostAnswer(recordType, domain); ok {
		return self.pinnedLookupResult(addrs), true
	}
	q := NewDohKey(recordType, domain)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	r := self.queryResultExpiration[q]
	if r == nil || r.Response != nil || !r.Valid(now, self.settings.MissExpiration) {
		return dohLookupResult{}, false
	}
	return dohLookupResult{addrs: r.Addrs(), authoritative: true, blocked: r.Blocked, ttl: r.remainingTtl(now)}, true
}

// staleLookup returns the retained addresses of a key whose cached answer has
// expired but is still stale-usable (DohResult.staleUsable, RFC 8767), for an
// owner that answers stale while its live lookup continues. ok is false for a
// fresh entry, a miss, or none.
func (self *DohCache) staleLookup(recordType string, domain string, now time.Time) (addrs []netip.Addr, ok bool) {
	q := NewDohKey(recordType, domain)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	r := self.queryResultExpiration[q]
	if r == nil || r.Response != nil || r.Valid(now, self.settings.MissExpiration) || !r.staleUsable(now, self.settings.StaleServeBound) {
		return nil, false
	}
	return r.Addrs(), true
}

// Whether the cache keeps the raw responses (Forward) of a record type: HTTPS
// and SVCB, which a browser asks beside A and AAAA for every origin. Other
// raw types are rare and pass through uncached.
func dohRawCacheable(qType dnsmessage.Type) bool {
	return qType == dnsmessage.TypeHTTPS || qType == dnsmessage.TypeSVCB
}

// cachedForward answers a raw forward from the cache alone: a copy of the
// fresh cached response of the key, every record's ttl lowered by the time it
// has spent in the cache. ok is false for a type the cache does not keep, a
// stale entry or none.
func (self *DohCache) cachedForward(qType dnsmessage.Type, domain string, now time.Time) (response []byte, ok bool) {
	if !dohRawCacheable(qType) {
		return nil, false
	}
	q := NewDohKey(qType.String(), domain)
	var cachedResponse []byte
	var age time.Duration
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		r := self.queryResultExpiration[q]
		if r == nil || r.Response == nil || !r.Valid(now, self.settings.MissExpiration) {
			return
		}
		cachedResponse = r.Response
		age = now.Sub(r.Time)
	}()
	if cachedResponse == nil {
		return nil, false
	}
	elapsed := dohTtlSeconds(age)
	return dnsResponseWithTtls(cachedResponse, func(ttl uint32) uint32 {
		if ttl <= elapsed {
			return 0
		}
		return ttl - elapsed
	})
}

// staleForward returns a copy of the retained response of a key whose cached
// raw answer has expired but is still stale-usable (DohResult.staleUsable),
// every record's ttl 0: an owner that serves it sets the stale ttl it uses.
// ok is false for a fresh entry, a miss, or none.
func (self *DohCache) staleForward(qType dnsmessage.Type, domain string, now time.Time) (response []byte, ok bool) {
	if !dohRawCacheable(qType) {
		return nil, false
	}
	q := NewDohKey(qType.String(), domain)
	var staleResponse []byte
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		r := self.queryResultExpiration[q]
		if r == nil || r.Response == nil || r.Valid(now, self.settings.MissExpiration) || !r.staleUsable(now, self.settings.StaleServeBound) {
			return
		}
		staleResponse = r.Response
	}()
	if staleResponse == nil {
		return nil, false
	}
	return dnsResponseWithTtls(staleResponse, func(uint32) uint32 {
		return 0
	})
}

// storeForward keeps a usable raw response of a type the cache keeps
// (dohRawCacheable), as the address answers are kept: records until their
// least ttl (floored by MinCacheTtl) and then stale-usable within
// StaleServeBound; NXDOMAIN or NODATA as a miss, for LoneMissExpiration when
// the one server that answered is a built-in endpoint and MissExpiration
// otherwise. A response over CacheMaxResponseBytes, or one that does not
// parse, is not kept.
func (self *DohCache) storeForward(qType dnsmessage.Type, domain string, response []byte, server string, now time.Time) {
	if !dohRawCacheable(qType) || self.settings.CacheMaxResponseBytes < len(response) {
		return
	}
	minTtl, positive, ok := dnsResponseCacheTtl(response)
	if !ok {
		return
	}
	r := &DohResult{
		Time:     now,
		Response: slices.Clone(response),
	}
	if !positive {
		r.Miss = true
		if self.servers.guarded(server) {
			// one source alone answered (see DohSettings.LoneMissExpiration)
			r.MissExpiration = self.settings.LoneMissExpiration
		}
	} else {
		r.Expiration = now.Add(max(time.Duration(minTtl)*time.Second, self.settings.MinCacheTtl))
	}
	q := NewDohKey(qType.String(), domain)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	// the answer is the newest, so the caps evict older ones first
	self.storeLocked(q, r, now)
}

// A duration as whole seconds for a dns ttl, rounded down; 0 for a negative one.
func dohTtlSeconds(duration time.Duration) uint32 {
	if duration <= 0 {
		return 0
	}
	return uint32(min(duration/time.Second, time.Duration(math.MaxUint32)))
}

// Resolves or joins one generation; only an empty canceled owner, or a
// resolution a network change withdrew while the caller's context is live
// (NetworkChanged), permits retry.
func (self *DohCache) queryResult(ctx context.Context, q DohKey) (result dohLookupResult, retry bool) {
	callerCtx := ctx
	if self.lifecycle.retired.Load() {
		return dohLookupResult{}, false
	}
	now := time.Now()

	var fl *dohFlight
	var leader bool
	var hit bool
	var hitResult dohLookupResult
	var refresh *dohFlight
	var refreshEnd time.Time
	var staleAddrs []netip.Addr
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()

		if r := self.queryResultExpiration[q]; r != nil {
			if r.Valid(now, self.settings.MissExpiration) {
				hit = true
				// a cached entry (records or an authoritative miss) is itself
				// authoritative, and no network resolution produced it now
				hitResult = dohLookupResult{addrs: r.Addrs(), kept: r.firstAddrs(), authoritative: true, blocked: r.Blocked, ttl: r.remainingTtl(now)}
				refresh = self.takeRefreshLocked(q, r, now)
				if refresh != nil {
					refreshEnd = r.addrEnd()
				}
				return
			}
			if r.staleUsable(now, self.settings.StaleServeBound) {
				// expired but inside the serve-stale bound: keep the entry (a later query may
				// need it too) and remember its answer as the fallback for a failed resolve
				staleAddrs = r.Addrs()
			} else {
				self.removeLocked(q)
			}
		}
		// single-flight: lead a new resolution for this key, or join the one already running
		if existing, ok := self.inflight[q]; ok {
			fl = existing
		} else {
			fl = &dohFlight{done: make(chan struct{})}
			self.inflight[q] = fl
			leader = true
		}
	}()
	if hit {
		if refresh != nil {
			self.refresh(q, refresh, refreshEnd)
		}
		return hitResult, false
	}

	// serveStale is the one place a stale answer leaves this method: it logs (one line per
	// stale serve — the field signal that failover leaned on the cache) and counts, so neither
	// can drift from the other. capped carries the failed resolution's cap.
	serveStale := func(capped bool) dohLookupResult {
		self.staleServeCount.Add(1)
		logStaleServe(self.log, string(q.RecordType), q.Domain, fmt.Sprintf("%d addrs", len(staleAddrs)))
		return dohLookupResult{addrs: staleAddrs, authoritative: true, stale: true, capped: capped}
	}

	if !leader {
		// a resolution for this key is already in flight; wait for it rather than firing a
		// duplicate, bounded by this caller's own ctx and cache lifetime.
		select {
		case <-fl.done:
			if (fl.ownerCanceled || fl.withdrawn) && !fl.authoritative && len(fl.addrs) == 0 && ctx.Err() == nil {
				return dohLookupResult{}, true
			}
			return fl.result(), false
		case <-ctx.Done():
			if 0 < len(staleAddrs) {
				return serveStale(false), false
			}
			return dohLookupResult{}, false
		case <-self.lifecycle.ctx.Done():
			return dohLookupResult{}, false
		}
	}

	// leader: resolve once, publish to any waiters, and drop the in-flight entry
	defer func() {
		// Cleanup cancels resolveCtx before this defer; only the original
		// owner's context can authorize a foreign waiter's new generation.
		fl.ownerCanceled = callerCtx.Err() != nil && !fl.authoritative && len(fl.addrs) == 0
		self.stateLock.Lock()
		delete(self.inflight, q)
		self.stateLock.Unlock()
		close(fl.done)
	}()
	// Admit the whole resolver chain, not only its individual DoH requests.
	// Plain-DNS fallback uses net.Resolver directly; without this outer linked
	// context, a fallback dial loaded just before a cache swap could survive
	// Close and keep using the retired tunnel generation.
	resolveCtx, resolveDone, ok := self.lifecycle.context(ctx)
	if !ok {
		return dohLookupResult{}, false
	}
	defer resolveDone()
	ctx = resolveCtx
	// a network change withdrew this resolution, not the caller: no failure
	// of the resolvers, so neither a stale answer nor an end, but a retry on
	// the new path
	withdrawn := func() bool {
		return callerCtx.Err() == nil && errors.Is(context.Cause(resolveCtx), errDohNetworkChanged)
	}

	// bound concurrent resolutions; shed if a slot is not free before this caller's ctx
	// expires — with a retained stale answer that shed serves stale, otherwise it surfaces
	// as empty + non-authoritative (SERVFAIL)
	select {
	case self.resolveSem <- struct{}{}:
		defer func() { <-self.resolveSem }()
	case <-ctx.Done():
		if withdrawn() {
			return fl.setResult(dohLookupResult{withdrawn: true}), true
		}
		if 0 < len(staleAddrs) {
			return fl.setResult(serveStale(false)), false
		}
		return dohLookupResult{}, false
	}
	resolved := self.resolve(ctx, q, now)
	if !resolved.authoritative && len(resolved.addrs) == 0 && withdrawn() {
		return fl.setResult(dohLookupResult{withdrawn: true}), true
	}
	if !resolved.authoritative && len(resolved.addrs) == 0 && 0 < len(staleAddrs) {
		// the exact SERVFAIL shape (resolve returns authoritative=false only with no
		// addresses: every resolver path failed or answered non-authoritatively empty):
		// serve the retained stale answer instead. An authoritative NXDOMAIN/NODATA came
		// back authoritative=true and is deliberately NOT overridden.
		return fl.setResult(serveStale(resolved.capped)), false
	}
	return fl.setResult(resolved), false
}

// Forward resolves qType for domain and returns the raw RFC 8484 response wire
// for record types the cache forwards opaquely rather than parsing into
// addresses. It follows the cache's configured path order (remote/tunnel DoH,
// then local DoH). HTTPS and SVCB answers are cached as address answers are
// (see forward); other types are not cached, the client stub caches them by
// record TTL.
func (self *DohCache) Forward(ctx context.Context, qType dnsmessage.Type, domain string) (response []byte, usable bool) {
	result := self.forward(ctx, qType, domain, false)
	return result.response, result.usable
}

// ForwardDnssec is Forward with EDNS0's DO bit set on the query (RFC 3225), so
// a security-aware server answers with the RRSIGs it holds for the answer and
// the NSEC or NSEC3 records of a denial. The response is the raw wire, which
// the caller validates itself against its own trust anchors: nothing here
// checks a signature or trusts the AD bit. domain has no final dot, and "."
// asks the root. A response is usable only when it answers the question asked,
// is not truncated, echoes the DO bit in its one OPT record (a server that
// dropped the bit holds no signatures for the caller, so the next server is
// tried) and carries an extended RCODE of NOERROR or NXDOMAIN. The OPT record,
// which takes the place of the one every query carries, advertises the
// response read cap as its payload size, which DoH servers ignore (RFC 8484
// §6). Paths, hedging and admission are Forward's, and nothing is cached: no
// answer of Forward's cache answers it, and none of its answers is kept, so a
// signed answer never stands in for an unsigned one or the reverse.
func (self *DohCache) ForwardDnssec(ctx context.Context, qType dnsmessage.Type, domain string) (response []byte, usable bool) {
	result := self.forward(ctx, qType, domain, true)
	return result.response, result.usable
}

// forward is Forward with the evidence of the outcome. A fresh cached
// response of a type the cache keeps (dohRawCacheable) answers at once, its
// ttls lowered by its age, and a usable fresh response is kept (storeForward).
// When every path fails and a retained response is still stale-usable, it is
// served stale (RFC 8767), with ttls 0, as a failed address lookup serves its
// stale addresses. capped carries a fan-out the cap ended (DohSettings.DohRequestCap).
// An attempt a network change withdrew (NetworkChanged) is made again at
// once, on the new path, within ctx and RequestTimeout from the forward's
// start, as a lookup's is. dnssecOk makes it ForwardDnssec's, which reads and
// keeps nothing in the cache.
func (self *DohCache) forward(ctx context.Context, qType dnsmessage.Type, domain string, dnssecOk bool) (result dohForwardResult) {
	callerCtx := ctx
	ctx, observation := newDohResolverObservation(ctx, dohRemoteDialPath(self.settings), dohScopeForward)
	defer func() {
		// Opaque forwarding promises a usable response, not an address answer.
		resultCtx := callerCtx
		if resultCtx.Err() == nil && self.lifecycle.ctx.Err() != nil {
			resultCtx = self.lifecycle.ctx
		}
		observation.finish(self.log, dohFinalResolverOutcomeCapped(resultCtx, result.usable && !result.stale, false, result.stale, result.capped))
	}()
	if self.lifecycle.retired.Load() {
		return dohForwardResult{}
	}

	rs := self.settings.DnsResolverSettings
	if self.dohServerNames[domain] || self.pinnedHost(domain) {
		// a doh server name must not resolve through doh (circular), and a
		// pinned host is never looked up at all
		return dohForwardResult{}
	}
	if !dnssecOk {
		if response, ok := self.cachedForward(qType, domain, time.Now()); ok {
			return dohForwardResult{response: response, usable: true, cached: true}
		}
	}
	retryDeadline := time.Now().Add(self.settings.RequestTimeout)
	// one attempt over the paths in order, admitted on the current network
	// path, and whether a network change withdrew it before an answer
	attempt := func(attemptCtx context.Context) (dohForwardResult, bool) {
		forwardCtx, forwardDone, ok := self.lifecycle.context(attemptCtx)
		if !ok {
			return dohForwardResult{}, false
		}
		defer forwardDone()
		now := time.Now()
		capped := false
		unreached := false
		if rs.EnableRemoteDoh {
			remote := self.remoteClient.forwardRaw(
				forwardCtx,
				self.servers.remoteDohUrls(self.settings),
				qType,
				self.settings,
				domain,
				dnssecOk,
			)
			if remote.usable {
				if !dnssecOk {
					self.storeForward(qType, domain, remote.response, remote.server, now)
				}
				return remote, false
			}
			capped = remote.capped
			unreached = remote.unreached
		}
		if rs.EnableLocalDoh {
			local := self.localClient.forwardRaw(
				forwardCtx,
				self.servers.localDohUrls(self.settings),
				qType,
				self.settings,
				domain,
				dnssecOk,
			)
			if local.usable {
				if !dnssecOk {
					self.storeForward(qType, domain, local.response, local.server, now)
				}
				return local, false
			}
			capped = capped || local.capped
			unreached = unreached || local.unreached
		}
		withdrawn := attemptCtx.Err() == nil && errors.Is(context.Cause(forwardCtx), errDohNetworkChanged)
		return dohForwardResult{capped: capped && !withdrawn, unreached: unreached}, withdrawn
	}
	result, withdrawn := attempt(ctx)
	if withdrawn && 0 < self.settings.RequestTimeout {
		// one remaining-budget owner for every retry, as lookup keeps; the
		// first retry starts at once
		retryCtx, retryCancel := context.WithDeadline(ctx, retryDeadline)
		defer retryCancel()
		for withdrawn && retryCtx.Err() == nil && !self.lifecycle.retired.Load() {
			reconnect := NewPacedReconnect(DefaultDialFallbackDelay)
			result, withdrawn = attempt(retryCtx)
			if !withdrawn {
				break
			}
			select {
			case <-retryCtx.Done():
			case <-reconnect.After():
			}
		}
	}
	if result.usable {
		return result
	}
	if dnssecOk {
		// nothing stale stands in for a signed answer
		return dohForwardResult{capped: result.capped, unreached: result.unreached}
	}
	if response, ok := self.staleForward(qType, domain, time.Now()); ok {
		self.staleServeCount.Add(1)
		logStaleServe(self.log, fmt.Sprint(qType), domain, "raw")
		return dohForwardResult{response: response, usable: true, stale: true, capped: result.capped, unreached: result.unreached}
	}
	return dohForwardResult{capped: result.capped, unreached: result.unreached}
}

// resolve runs the resolver chain (remote DoH -> local DoH -> remote DNS -> local DNS) for one
// query, caches an authoritative result, and returns it: the addresses with their remaining ttl,
// whether the answer was authoritative (and so fresh), whether an authoritative miss was a
// filtering block (dohQueryResult.Blocked), and whether the remote DoH fan-out reached its cap
// unanswered (dohQueryResult.Capped). it is not single-flighted itself; QueryResult coalesces
// concurrent callers.
func (self *DohCache) resolve(ctx context.Context, q DohKey, now time.Time) dohLookupResult {
	// the remote fan-out reached its cap (DohSettings.DohRequestCap) unanswered
	capped := false
	addrExpirations := map[netip.Addr]time.Time{}
	cacheMiss := false
	// the miss is one source's alone (see DohSettings.LoneMissExpiration);
	// a later resolver path that also finds the name absent corroborates it
	loneMiss := false
	// a DoH miss carried a filtering block's extended dns error
	blockedMiss := false
	// the DoH url whose response the resolution took (dohLookupResult.server)
	server := ""
	minCacheTtl := self.settings.MinCacheTtl

	// a doh server name can not resolve through doh (circular). it resolves
	// over remote plain dns through the tunnel instead — permitted even when
	// EnableRemoteDns is false, so a hostname-form doh server resolves
	// remotely rather than falling through to the local resolver. remote dns
	// remains disabled for every other name.
	dohServerName := self.dohServerNames[q.Domain]

	// the resolvers ahead of the bootstrap plain dns fallback leave it a share
	// of the caller's own deadline (DohSettings.BootstrapPlainDnsReserve),
	// after keeping at least the reserve for themselves. Every other name, and
	// a caller with no deadline, give them all of it.
	resolverCtx := ctx
	if 0 < self.settings.BootstrapPlainDnsReserve && bootstrapPlainDnsName(self.settings, q.Domain) {
		if deadline, ok := ctx.Deadline(); ok {
			if reserve := min(self.settings.BootstrapPlainDnsReserve, time.Until(deadline)-self.settings.BootstrapPlainDnsReserve); 0 < reserve {
				var resolverCancel context.CancelFunc
				resolverCtx, resolverCancel = context.WithDeadline(ctx, deadline.Add(-reserve))
				defer resolverCancel()
			}
		}
	}

	if !dohServerName && self.settings.DnsResolverSettings.EnableRemoteDoh {
		queryResult := self.remoteClient.queryResult(resolverCtx, self.servers.remoteDohUrls(self.settings), q.RecordType, self.settings, q.Domain)

		for addr, ttlSeconds := range queryResult.AddrTtls {
			addrExpirations[addr] = now.Add(max(time.Duration(ttlSeconds)*time.Second, minCacheTtl))
		}
		if 0 < len(queryResult.AddrTtls) && queryResult.Route != nil && self.settings.DohResultCallback != nil {
			addrs := make([]netip.Addr, 0, len(queryResult.AddrTtls))
			for addr := range queryResult.AddrTtls {
				addrs = append(addrs, addr)
			}
			// a sink answer (0.0.0.0, ::) is a filter's block, not a destination:
			// it is never bound to an exit (ADBLOCK3RD B4). A mixed answer is.
			if !dnsSinkAddrs(addrs) {
				HandleError(func() {
					self.settings.DohResultCallback(q.Domain, addrs, queryResult.Route)
				})
			}
		}
		if len(addrExpirations) == 0 && queryResult.Miss {
			cacheMiss = true
			loneMiss = queryResult.LoneMiss
			blockedMiss = queryResult.Blocked
		}
		if 0 < len(addrExpirations) || cacheMiss {
			server = queryResult.Server
		}
		capped = queryResult.Capped
	}

	if len(addrExpirations) == 0 && !dohServerName && self.settings.DnsResolverSettings.EnableLocalDoh {
		queryResult := self.localClient.queryResult(resolverCtx, self.servers.localDohUrls(self.settings), q.RecordType, self.settings, q.Domain)

		for addr, ttlSeconds := range queryResult.AddrTtls {
			addrExpirations[addr] = now.Add(max(time.Duration(ttlSeconds)*time.Second, minCacheTtl))
		}
		if len(addrExpirations) == 0 && queryResult.Miss {
			// a second path's miss corroborates the first's
			loneMiss = !cacheMiss && queryResult.LoneMiss
			cacheMiss = true
			blockedMiss = blockedMiss || queryResult.Blocked
		}
		if 0 < len(addrExpirations) || (server == "" && queryResult.Miss) {
			server = queryResult.Server
		}
	}

	lookupNetwork, lookupFamilyEnabled := dnsLookupNetwork(q.RecordType, self.settings.IpVersion)

	if len(addrExpirations) == 0 && lookupFamilyEnabled && (dohServerName || self.settings.DnsResolverSettings.EnableRemoteDns) &&
		chargeDnsLookup(resolverCtx, self.settings.MemoryTarget, self.settings.DnsLookupReserveByteCount) {
		// try the remote resolver
		resolvedIps, err := self.remoteResolver.LookupIP(resolverCtx, lookupNetwork, q.Domain)
		self.settings.MemoryTarget.Release(self.settings.DnsLookupReserveByteCount)
		if err == nil {
			found := false
			for _, ip := range resolvedIps {
				if addr, ok := netIPAddr(ip); ok {
					addrExpirations[addr] = now.Add(self.settings.LocalExpiration)
					found = true
				}
			}
			if found {
				// plain dns answered, which names no DoH server
				server = ""
			} else {
				cacheMiss = true
				loneMiss = false
			}
		} else if authoritativeDnsMiss(err) {
			cacheMiss = true
			loneMiss = false
		} else if log := self.log.V(2); log.Enabled() {
			log.Infof("[doh]remote (%s) err = %s\n", q.Domain, err)
		}
	}

	if len(addrExpirations) == 0 && lookupFamilyEnabled && self.settings.DnsResolverSettings.EnableLocalDns &&
		chargeDnsLookup(resolverCtx, self.settings.MemoryTarget, self.settings.DnsLookupReserveByteCount) {
		// try the local resolver
		resolvedIps, err := self.localResolver.LookupIP(resolverCtx, lookupNetwork, q.Domain)
		self.settings.MemoryTarget.Release(self.settings.DnsLookupReserveByteCount)
		if err == nil {
			found := false
			for _, ip := range resolvedIps {
				if addr, ok := netIPAddr(ip); ok {
					addrExpirations[addr] = now.Add(self.settings.LocalExpiration)
					found = true
				}
			}
			if found {
				// plain dns answered, which names no DoH server
				server = ""
			} else {
				cacheMiss = true
				loneMiss = false
			}
		} else if authoritativeDnsMiss(err) {
			cacheMiss = true
			loneMiss = false
		} else if log := self.log.V(2); log.Enabled() {
			log.Infof("[doh]local (%s) err = %s\n", q.Domain, err)
		}
	}

	if len(addrExpirations) == 0 && !cacheMiss && lookupFamilyEnabled && ctx.Err() == nil &&
		bootstrapPlainDnsName(self.settings, q.Domain) &&
		chargeDnsLookup(ctx, self.settings.MemoryTarget, self.settings.DnsLookupReserveByteCount) {
		// every encrypted resolver failed: the bootstrap plain dns fallback.
		// Its answer is used but a miss is not taken as authoritative, so the
		// next lookup asks DoH again.
		resolvedIps, err := self.bootstrapLookupIP(ctx, lookupNetwork, q.Domain)
		self.settings.MemoryTarget.Release(self.settings.DnsLookupReserveByteCount)
		if err == nil {
			bootstrapExpiration := self.settings.LocalExpiration
			if 0 < self.settings.BootstrapPlainDnsExpiration {
				bootstrapExpiration = min(bootstrapExpiration, self.settings.BootstrapPlainDnsExpiration)
			}
			for _, ip := range resolvedIps {
				if addr, ok := netIPAddr(ip); ok {
					addrExpirations[addr] = now.Add(bootstrapExpiration)
				}
			}
			if 0 < len(addrExpirations) {
				// plain dns answered, which names no DoH server
				server = ""
				self.log.Infof("[doh]bootstrap plain dns fallback (%s)\n", q.Domain)
			}
		} else if log := self.log.V(2); log.Enabled() {
			log.Infof("[doh]bootstrap plain dns (%s) err = %s\n", q.Domain, err)
		}
	}

	if dohServerName && 0 < len(addrExpirations) && self.settings.DohServerResolvedCallback != nil {
		// surface the server addresses (e.g. into the mux reverse index, so
		// the ignore matcher covers them alongside the server name)
		addrs := []netip.Addr{}
		for addr := range addrExpirations {
			addrs = append(addrs, addr)
		}
		HandleError(func() {
			self.settings.DohServerResolvedCallback(q.Domain, addrs)
		})
	}

	authoritative := 0 < len(addrExpirations) || cacheMiss
	blocked := blockedMiss && cacheMiss && len(addrExpirations) == 0
	var kept []netip.Addr
	if ctx.Err() == nil && authoritative {
		r := &DohResult{
			Time:            now,
			AddrExpirations: addrExpirations,
			Miss:            cacheMiss && len(addrExpirations) == 0,
			Blocked:         blocked,
		}
		if r.Miss && loneMiss {
			r.MissExpiration = self.settings.LoneMissExpiration
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()

			if previous := self.queryResultExpiration[q]; previous != nil && previous.refreshTaken {
				if r.Miss && previous.Valid(time.Now(), self.settings.MissExpiration) {
					// a resolution ahead of the end (net_http_doh_refresh.go)
					// takes no address that is still good
					return
				}
				r.follow(previous)
				kept = r.firstAddrs()
			}
			// the answer is the newest, so the caps evict older ones first
			self.storeLocked(q, r, now)
		}()
	}

	answer := &DohResult{
		Time:            now,
		AddrExpirations: addrExpirations,
	}
	if !authoritative {
		server = ""
	}
	return dohLookupResult{
		addrs:         answer.Addrs(),
		kept:          kept,
		authoritative: authoritative,
		fresh:         authoritative,
		blocked:       blocked,
		capped:        capped && !authoritative,
		ttl:           answer.remainingTtl(now),
		server:        server,
	}
}

func DohQueryWithDefaults(ctx context.Context, recordType string, domains ...string) map[netip.Addr]int {
	return DohQuery(ctx, 0, recordType, DefaultDohSettings(), domains...)
}

// DohQueryTxt is the one-shot TXT query: the joined value of every TXT
// record of the name, over the settings' servers with the same hedging as an
// address query. Nothing is cached, which is right for its one caller: the
// extender bootstrap runs it once per pass and the value is a signed record
// that carries its own expiry.
func DohQueryTxt(ctx context.Context, settings *DohSettings, name string) []string {
	callerCtx := ctx
	ctx, observation := newDohResolverObservation(ctx, dohRemoteDialPath(settings), dohScopeOneShot)
	lifecycle := newDohCacheLifecycle(0)
	httpClient, postQuantumHttpClient := newDohHttpClients(
		settings,
		lifecycle.dialContext(dohPinnedDialContext(
			dohPinnedHostAddrs(settings.DnsResolverSettings),
			nil,
			wrapDohDial(settings.Log, dohRemoteDialPath(settings), settings.DialContext),
		)),
		&dohTlsNameCounts{},
		dohRemoteDialPath(settings),
	)
	leadDohUrls := dohLeadUrls(settings)
	c := &dohClient{
		httpClient:            httpClient,
		postQuantumHttpClient: postQuantumHttpClient,
		postQuantumRequired:   settings.PostQuantumRequired,
		testingBuiltInDohUrl:  settings.testingBuiltInDohUrl,
		path:                  dohRemoteDialPath(settings),
		log:                   loggerOrDefault(settings.Log),
		httpSem:               make(chan struct{}, maxConcurrentHttpRequests(settings)),
		primarySem:            newDohPrimarySem(maxConcurrentHttpRequests(settings), settings.DohServerHedgeReserve),
		followerSem:           newDohFollowerSem(maxConcurrentHttpRequests(settings), settings.DohServerLeadReserve, leadDohUrls),
		activeQueries:         &atomic.Int64{},
		stats:                 nil,
		memoryTarget:          settings.MemoryTarget,
		responseMaxByteCount:  settings.ResponseMaxByteCount,
		lifecycle:             lifecycle,
		siblings:              dohServerSiblings(settings.DnsResolverSettings),
		leadDohUrls:           leadDohUrls,
		header:                newDohRequestHeader(),
	}
	// both families' servers: a txt answer has no family of its own
	result := c.queryResult(ctx, remoteDohUrls(settings, 0), "TXT", settings, name)
	txts := result.Txts
	observation.finish(settings.Log, dohFinalResolverOutcome(callerCtx, 0 < len(txts), result.Miss, false))
	lifecycle.shutdown()
	c.closeIdleConnections()
	return txts
}

// return ip -> ttl (seconds)
// use `ipVersion=0` to try all versions
func DohQuery(ctx context.Context, ipVersion int, recordType string, settings *DohSettings, domains ...string) map[netip.Addr]int {
	// A one-shot query can return as soon as its fastest server answers while
	// slower hedge requests and net/http's reusable dials are still winding
	// down. Give it the same request+dial join used by a permanent DohCache;
	// CloseIdleConnections alone can run before a detached dial installs its
	// resulting h2 connection, leaking that connection until the 15-minute
	// idle timeout.
	lifecycle := newDohCacheLifecycle(0)
	httpClient, postQuantumHttpClient := newDohHttpClients(
		settings,
		lifecycle.dialContext(dohPinnedDialContext(
			dohPinnedHostAddrs(settings.DnsResolverSettings),
			nil,
			wrapDohDial(settings.Log, dohRemoteDialPath(settings), settings.DialContext),
		)),
		&dohTlsNameCounts{},
		dohRemoteDialPath(settings),
	)
	result := dohQueryWithClient(
		ctx,
		httpClient,
		postQuantumHttpClient,
		ipVersion,
		recordType,
		settings,
		lifecycle,
		domains...,
	)
	lifecycle.shutdown()
	httpClient.CloseIdleConnections()
	postQuantumHttpClient.closeIdleConnections()
	return result
}

func DohQueryWithClient(
	ctx context.Context,
	httpClient *http.Client,
	ipVersion int,
	recordType string,
	settings *DohSettings,
	domains ...string,
) map[netip.Addr]int {
	// a caller's client has no post-quantum hold, so while the settings
	// require post-quantum it carries no request to a built-in server
	// (dohClient.requestHttpClient)
	return dohQueryWithClient(
		ctx,
		httpClient,
		nil,
		ipVersion,
		recordType,
		settings,
		nil,
		domains...,
	)
}

// postQuantumHttpClient is the client a lookup goes out on while the settings
// require post-quantum (newDohHttpClients), nil for none.
func dohQueryWithClient(
	ctx context.Context,
	httpClient *http.Client,
	postQuantumHttpClient *dohLazyHttpClient,
	ipVersion int,
	recordType string,
	settings *DohSettings,
	lifecycle *dohCacheLifecycle,
	domains ...string,
) map[netip.Addr]int {
	callerCtx := ctx
	path := dohRemoteDialPath(settings)
	if lifecycle == nil {
		// An externally supplied HTTP client need not use the settings' dialer.
		path = dohPathUnknown
	}
	ctx, observation := newDohResolverObservation(ctx, path, dohScopeOneShot)
	// a one-shot client: bound its in-flight requests, but keep no persistent per-server stats
	// (nil stats -> uniform-random fan-out order within the lead and the other servers)
	leadDohUrls := dohLeadUrls(settings)
	c := &dohClient{
		httpClient:            httpClient,
		postQuantumHttpClient: postQuantumHttpClient,
		postQuantumRequired:   settings.PostQuantumRequired,
		testingBuiltInDohUrl:  settings.testingBuiltInDohUrl,
		path:                  path,
		log:                   loggerOrDefault(settings.Log),
		httpSem:               make(chan struct{}, maxConcurrentHttpRequests(settings)),
		primarySem:            newDohPrimarySem(maxConcurrentHttpRequests(settings), settings.DohServerHedgeReserve),
		followerSem:           newDohFollowerSem(maxConcurrentHttpRequests(settings), settings.DohServerLeadReserve, leadDohUrls),
		activeQueries:         &atomic.Int64{},
		stats:                 nil,
		memoryTarget:          settings.MemoryTarget,
		responseMaxByteCount:  settings.ResponseMaxByteCount,
		lifecycle:             lifecycle,
		siblings:              dohServerSiblings(settings.DnsResolverSettings),
		leadDohUrls:           leadDohUrls,
		header:                newDohRequestHeader(),
	}
	result := c.queryResult(ctx, remoteDohUrls(settings, ipVersion), recordType, settings, domains...)
	observation.finish(settings.Log, dohFinalResolverOutcome(callerCtx, 0 < len(result.AddrTtls), result.Miss, false))
	return result.AddrTtls
}

func dohUrlsFor(ipv4 []string, ipv6 []string, ipVersion int) []string {
	switch ipVersion {
	case 4:
		return ipv4
	case 6:
		return ipv6
	default:
		// both families, operator-paired (see dualStackList)
		return dualStackList(ipv4, ipv6, knownDohUrlPairs)
	}
}

// Whether the remote path cannot carry ipv6 now (DohSettings.RemoteIpv6Unroutable).
func remoteIpv6Unroutable(settings *DohSettings) bool {
	return settings.RemoteIpv6Unroutable != nil && settings.RemoteIpv6Unroutable()
}

// remoteDohUrls/localDohUrls return the configured wire-format DoH server URLs for the ip version.
// The remote ipv6 servers are left out while the remote path cannot carry ipv6
// (DohSettings.RemoteIpv6Unroutable).
func remoteDohUrls(settings *DohSettings, ipVersion int) []string {
	return remoteDohUrlsWithIpv6(settings, ipVersion, remoteIpv6Unroutable(settings))
}

// remoteDohUrls with whether the remote path cannot carry ipv6 given, rather
// than read from the owner now.
func remoteDohUrlsWithIpv6(settings *DohSettings, ipVersion int, ipv6Unroutable bool) []string {
	rs := settings.DnsResolverSettings
	remoteDohUrlsIpv4 := rs.RemoteDohUrlsIpv4
	remoteDohUrlsIpv6 := rs.RemoteDohUrlsIpv6
	if settings.RegionalRemoteDoh {
		ingressDnsStrategy := IngressDnsStrategyForCountry(settings.IngressCountryCode)
		regionalDohUrlsIpv4, regionalDohUrlsIpv6 := ingressDnsStrategy.DohUrlsIpv4, ingressDnsStrategy.DohUrlsIpv6
		if 0 < len(regionalDohUrlsIpv4) {
			remoteDohUrlsIpv4 = controlDohUrlsFirst(regionalDohUrlsIpv4, remoteDohUrlsIpv4)
		}
		if 0 < len(regionalDohUrlsIpv6) {
			remoteDohUrlsIpv6 = controlDohUrlsFirst(regionalDohUrlsIpv6, remoteDohUrlsIpv6)
		}
	}
	if ipv6Unroutable {
		// a dial of an ipv6 server could only wait out its timeout: no exit
		// carries ipv6
		remoteDohUrlsIpv6 = nil
	}
	return dohUrlsFor(remoteDohUrlsIpv4, remoteDohUrlsIpv6, ipVersion)
}

func localDohUrls(settings *DohSettings, ipVersion int) []string {
	rs := settings.DnsResolverSettings
	return dohUrlsFor(rs.LocalDohUrlsIpv4, rs.LocalDohUrlsIpv6, ipVersion)
}

// The DoH servers of one owner's settings, built with the owner (NewDohCache)
// and only read after: the lists its lookups, forwards, warm-ups and probes
// walk, and what each listed url's parse says. The lists change only with the
// settings, and a settings change builds a new owner, so building them again
// for every lookup and every forward attempt, with their operator pairs
// (dualStackList, familySiblings) and a parse of each url (dohUrlFamily,
// DohUrlForLog, dohEndpointKey), was about 4 KB of garbage a query. So with
// the plain dns servers each resolver dial walks (dnsResolverAddrs,
// bootstrapPlainDnsServers): a dial of a network of either family paired them
// by operator again.
//
// One owner's: its remote and local clients share it, and no other owner
// does (CODESTYLE, the DoH owner boundary). Immutable, so safe for concurrent
// use; the lists it returns are shared and must not be changed. A nil
// *dohServerLists, a client's outside a cache (the one-shot lookups), builds
// each answer when asked, as before.
type dohServerLists struct {
	// remoteDohUrls of the owner's ip version while the remote path carries
	// ipv6, and while it cannot (DohSettings.RemoteIpv6Unroutable)
	remote               []string
	remoteIpv6Unroutable []string
	// localDohUrls of the owner's ip version
	local []string
	// the parse of each url the lists hold
	urls map[string]dohServerUrl
	// the plain dns servers a resolver dial of a network of either family
	// (no 4 or 6 suffix, as the Go resolver's "udp" and "tcp") walks: remote
	// while the remote path carries ipv6 and while it cannot, and local
	// (dnsResolverAddrs); not built (plainDns false) for settings without
	// resolvers, whose dials build theirs as before
	plainDns                     bool
	remoteDnsAddrs               []string
	remoteDnsAddrsIpv6Unroutable []string
	localDnsAddrs                []string
	// bootstrapPlainDnsServers of such a network, while the remote path
	// carries ipv6 and while it cannot
	bootstrapDnsAddrs               []string
	bootstrapDnsAddrsIpv6Unroutable []string
}

// What one DoH url's parse says.
type dohServerUrl struct {
	// dohUrlFamily
	family int
	// DohUrlForLog
	logUrl string
	// dohEndpointBuiltIn
	builtIn bool
	// dohUrlOperator
	operator string
}

func newDohServerLists(settings *DohSettings) *dohServerLists {
	lists := &dohServerLists{
		urls: map[string]dohServerUrl{},
	}
	// the bootstrap's servers fall back to the defaults' without resolvers
	lists.bootstrapDnsAddrs = bootstrapPlainDnsServersWithIpv6(settings, dnsAnyFamilyNetwork, false)
	lists.bootstrapDnsAddrsIpv6Unroutable = bootstrapPlainDnsServersWithIpv6(settings, dnsAnyFamilyNetwork, true)
	if settings.DnsResolverSettings == nil {
		return lists
	}
	lists.plainDns = true
	lists.remoteDnsAddrs = dnsResolverAddrsWithIpv6(settings, true, dnsAnyFamilyNetwork, false)
	lists.remoteDnsAddrsIpv6Unroutable = dnsResolverAddrsWithIpv6(settings, true, dnsAnyFamilyNetwork, true)
	lists.localDnsAddrs = dnsResolverAddrsWithIpv6(settings, false, dnsAnyFamilyNetwork, false)
	lists.remote = remoteDohUrlsWithIpv6(settings, settings.IpVersion, false)
	lists.remoteIpv6Unroutable = remoteDohUrlsWithIpv6(settings, settings.IpVersion, true)
	lists.local = localDohUrls(settings, settings.IpVersion)
	for _, dohUrl := range slices.Concat(lists.remote, lists.remoteIpv6Unroutable, lists.local) {
		if _, ok := lists.urls[dohUrl]; ok {
			continue
		}
		lists.urls[dohUrl] = dohServerUrl{
			family:   dohUrlFamily(dohUrl),
			logUrl:   DohUrlForLog(dohUrl),
			builtIn:  dohEndpointBuiltIn(dohUrl),
			operator: dohUrlOperator(dohUrl),
		}
	}
	return lists
}

// The remote servers a lookup of the owner asks now: remoteDohUrls of its ip
// version, with DohSettings.RemoteIpv6Unroutable read at the call.
func (self *dohServerLists) remoteDohUrls(settings *DohSettings) []string {
	if self == nil {
		return remoteDohUrls(settings, settings.IpVersion)
	}
	if remoteIpv6Unroutable(settings) {
		return self.remoteIpv6Unroutable
	}
	return self.remote
}

// The local servers a lookup of the owner asks: localDohUrls of its ip
// version.
func (self *dohServerLists) localDohUrls(settings *DohSettings) []string {
	if self == nil {
		return localDohUrls(settings, settings.IpVersion)
	}
	return self.local
}

// The parse of a url the lists hold, and whether they hold it.
func (self *dohServerLists) server(dohUrl string) (dohServerUrl, bool) {
	if self == nil {
		return dohServerUrl{}, false
	}
	server, ok := self.urls[dohUrl]
	return server, ok
}

// dohUrlFamily of the url.
func (self *dohServerLists) family(dohUrl string) int {
	if server, ok := self.server(dohUrl); ok {
		return server.family
	}
	return dohUrlFamily(dohUrl)
}

// dohUrlOperator of the url.
func (self *dohServerLists) operator(dohUrl string) string {
	if server, ok := self.server(dohUrl); ok {
		return server.operator
	}
	return dohUrlOperator(dohUrl)
}

// DohUrlForLog of the url.
func (self *dohServerLists) logUrl(dohUrl string) string {
	if server, ok := self.server(dohUrl); ok {
		return server.logUrl
	}
	return DohUrlForLog(dohUrl)
}

// dohEndpointBuiltIn of the url.
func (self *dohServerLists) builtIn(dohUrl string) bool {
	if server, ok := self.server(dohUrl); ok {
		return server.builtIn
	}
	return dohEndpointBuiltIn(dohUrl)
}

// dohEndpointGuarded of the url.
func (self *dohServerLists) guarded(dohUrl string) bool {
	return self.builtIn(dohUrl)
}

// The network of neither family the plain dns lists are built for: the Go
// resolver dials its servers on "udp" and "tcp".
const dnsAnyFamilyNetwork = "udp"

// Whether a resolver dial's network names one family ("udp4", "tcp6"), which
// dnsResolverAddrs answers with a configured list as it is.
func dnsFamilyNetwork(network string) bool {
	return strings.HasSuffix(network, "4") || strings.HasSuffix(network, "6")
}

// dnsResolverAddrs of the owner: a network of either family takes the built
// list, with DohSettings.RemoteIpv6Unroutable read at the call; a network of
// one family, or a nil *dohServerLists, builds the answer as before (it
// allocates nothing for one family).
func (self *dohServerLists) dnsResolverAddrs(settings *DohSettings, remote bool, network string) []string {
	if self == nil || !self.plainDns || dnsFamilyNetwork(network) {
		return dnsResolverAddrs(settings, remote, network)
	}
	switch {
	case !remote:
		return self.localDnsAddrs
	case remoteIpv6Unroutable(settings):
		return self.remoteDnsAddrsIpv6Unroutable
	default:
		return self.remoteDnsAddrs
	}
}

// bootstrapPlainDnsServers of the owner, as dnsResolverAddrs above.
func (self *dohServerLists) bootstrapPlainDnsServers(settings *DohSettings, network string) []string {
	if self == nil || dnsFamilyNetwork(network) {
		return bootstrapPlainDnsServers(settings, network)
	}
	if remoteIpv6Unroutable(settings) {
		return self.bootstrapDnsAddrsIpv6Unroutable
	}
	return self.bootstrapDnsAddrs
}

type dohQueryResult struct {
	AddrTtls map[netip.Addr]int
	// Txts is the TXT answers of a TXT query, one entry per record with its
	// character strings joined, which is how RFC 7208 and every consumer of
	// a long TXT value reads them. Empty for an address query.
	Txts []string
	Miss bool
	// A policy-filtered response (see parseDohWire). For a built-in endpoint
	// the guard (dohGuardedResult) makes it empty with no Miss, so it counts
	// as that endpoint failing; any other endpoint's response keeps its
	// records or Miss.
	Filtered bool
	// A Miss that is a filtering block: an NXDOMAIN carrying an extended dns
	// error of 15, 16 or 17 (dnsBlockEdeCode), as Quad9 answers a blocked
	// name. Also Filtered, so a built-in endpoint's is guarded away. A merged
	// Miss is Blocked when any of its sources' was. The mux counts these
	// (ADBLOCK3RD B9); a plain NXDOMAIN never is one.
	Blocked bool
	// A merged Miss that one source alone reported, an endpoint and its
	// other-family sibling counting as one source, and that source a built-in
	// endpoint (see DohSettings.LoneMissExpiration).
	LoneMiss bool
	// The fan-out reached its cap (DohSettings.DohRequestCap) with neither
	// records nor a miss: the servers it waited on are stalled.
	Capped bool
	// One server's response that is no answer (dohServerResponded).
	Failed bool
	// One server's NOERROR response that it truncated. Without records it is
	// no Miss but a failure (see parseDohWire).
	Truncated bool
	// The DoH url that answered: for one server's result that server, and
	// for a fan-out's the server whose records won the race, or the first
	// that reported its Miss.
	Server string
	Route  *DohRoute
}

func newDohQueryResult() *dohQueryResult {
	return &dohQueryResult{
		AddrTtls: map[netip.Addr]int{},
	}
}

// dohClient issues RFC 8484 wire-format queries over one HTTP client, or, to a built-in server while
// the owner requires post-quantum, over its post-quantum one (net_http_doh_key_exchange.go). httpSem hard-caps
// concurrent in-flight requests (shared across a DohCache's remote + local clients); stats biases
// the fan-out order toward recently-successful servers. stats may be nil (one-shot queries:
// uniform-random order, no recording).
type dohClient struct {
	httpClient *http.Client
	// the client the requests to built-in servers go out on while
	// postQuantumRequired reports true, which holds its connections to a
	// post-quantum key exchange, made at its first use (newDohHttpClients).
	// nil without postQuantumRequired, and for a caller's client, which then
	// carries no request to a built-in server while it reports true.
	postQuantumHttpClient *dohLazyHttpClient
	// the owner's post quantum setting (DohSettings.PostQuantumRequired);
	// nil is off
	postQuantumRequired func() bool
	// DohSettings.testingBuiltInDohUrl; nil reads dohEndpointBuiltIn
	// (dohClient.postQuantumHeld)
	testingBuiltInDohUrl func(dohUrl string) bool
	// the path the client dials over, which its refusals are counted under
	path dohDialPath
	// the owner's logger (DohSettings.Log)
	log        Logger
	httpSem    chan struct{}
	primarySem chan struct{}
	// the share of httpSem the servers outside the lead tier may hold, all
	// but the lead reserve (newDohFollowerSem); shared like httpSem. nil when
	// there is no lead server.
	followerSem   chan struct{}
	activeQueries *atomic.Int64
	stats         *serverStats
	// the owner's live dns byte budget (see DohSettings.MemoryTarget).
	// nil disables the byte bound.
	memoryTarget *MemoryTarget
	// the settings' ResponseMaxByteCount: the most of a response body read,
	// and what each request reserves from memoryTarget
	responseMaxByteCount ByteCount
	// nil only for caller-owned HTTP clients supplied to DohQueryWithClient.
	lifecycle *dohCacheLifecycle
	// captureRoute is true only when the remote DoH client dials through an
	// owner-supplied tunnel stack. Host/local clients must never manufacture a
	// provider-affinity hint from their physical socket.
	captureRoute bool
	// siblings pairs each server url with the same operator's other-family
	// url (dohServerSiblings), so a fan-out launches the pair as one wave.
	siblings map[string]string
	// the lead servers (dohLeadUrls), launched ahead of the others and
	// exempt from followerSem. nil for none.
	leadDohUrls map[string]bool
	// the owner's server lists and their urls' parses (dohServerLists); nil
	// outside a cache, which parses a url when it asks
	servers *dohServerLists
	// the header of the client's requests (requestHeader), never written
	header http.Header
}

// knownDohUrlPairs are the v4/v6 endpoint pairs of well known DoH operators:
// the defaults, and Quad9's filtering 9.9.9.9 family, Google Public DNS and
// OpenDNS, which are no longer defaults but which a user may still name. A pair
// is what "race each operator's v4 and v6 endpoint" means for a url in this
// table; a url outside this table pairs by index only with another url outside
// it (see familySiblings). The table only pairs urls a list already holds; it
// never adds a server to a list. DNS.SB's pairs are its two published servers,
// public-dns-a and public-dns-b.
var knownDohUrlPairs = [][2]string{
	{"https://1.1.1.1/dns-query", "https://[2606:4700:4700::1111]/dns-query"},
	{"https://1.0.0.1/dns-query", "https://[2606:4700:4700::1001]/dns-query"},
	{"https://8.8.8.8/dns-query", "https://[2001:4860:4860::8888]/dns-query"},
	{"https://8.8.4.4/dns-query", "https://[2001:4860:4860::8844]/dns-query"},
	{"https://9.9.9.10/dns-query", "https://[2620:fe::10]/dns-query"},
	{"https://9.9.9.9/dns-query", "https://[2620:fe::fe]/dns-query"},
	{"https://149.112.112.112/dns-query", "https://[2620:fe::9]/dns-query"},
	{"https://185.222.222.222/dns-query", "https://[2a09::]/dns-query"},
	{"https://45.11.45.11/dns-query", "https://[2a11::]/dns-query"},
	{"https://208.67.222.222/dns-query", "https://[2620:119:35::35]/dns-query"},
	{"https://208.67.220.220/dns-query", "https://[2620:119:53::53]/dns-query"},
}

// knownDnsServerPairs are the v4/v6 pairs of the default and regional plain
// dns operators, and of Quad9's filtering 9.9.9.9 family, Google Public DNS and
// OpenDNS for a user who names them, the same rule for the plain-dns lists.
var knownDnsServerPairs = [][2]string{
	{"1.1.1.1", "2606:4700:4700::1111"},
	{"1.0.0.1", "2606:4700:4700::1001"},
	{"8.8.8.8", "2001:4860:4860::8888"},
	{"8.8.4.4", "2001:4860:4860::8844"},
	{"9.9.9.10", "2620:fe::10"},
	{"9.9.9.9", "2620:fe::fe"},
	{"149.112.112.112", "2620:fe::9"},
	{"185.222.222.222", "2a09::"},
	{"45.11.45.11", "2a11::"},
	{"208.67.222.222", "2620:119:35::35"},
	{"208.67.220.220", "2620:119:53::53"},
	{"223.5.5.5", "2400:3200::1"},
	{"119.29.29.29", "2402:4e00::"},
	{"77.88.8.8", "2a02:6b8::feed:0ff"},
}

// familySiblings pairs the entries of a v4 list and a v6 list by operator:
// a known pair from the table when both members are configured, else by
// list index for entries that are outside the table on both sides. The
// result maps each paired entry to its sibling in both directions.
//
// The table rule is what lets "start from the defaults and replace the v4
// list" keep meaning "use only these servers": the default v6 entries are
// known operators whose v4 partners are then absent, so they pair with
// nothing and dualStackList leaves them out, instead of index-pairing a
// caller's private server with Cloudflare's v6 endpoint.
func familySiblings(ipv4 []string, ipv6 []string, known [][2]string) map[string]string {
	siblings := map[string]string{}
	knownOf := map[string]string{}
	for _, pair := range known {
		knownOf[pair[0]] = pair[1]
		knownOf[pair[1]] = pair[0]
	}
	present6 := map[string]bool{}
	for _, entry := range ipv6 {
		present6[entry] = true
	}
	unknown4 := []string{}
	for _, entry := range ipv4 {
		if partner, ok := knownOf[entry]; ok {
			if present6[partner] && partner != entry {
				siblings[entry] = partner
				siblings[partner] = entry
			}
			continue
		}
		unknown4 = append(unknown4, entry)
	}
	unknown6 := []string{}
	for _, entry := range ipv6 {
		if _, ok := knownOf[entry]; !ok {
			unknown6 = append(unknown6, entry)
		}
	}
	for i := 0; i < min(len(unknown4), len(unknown6)); i++ {
		if unknown4[i] == "" || unknown6[i] == "" || unknown4[i] == unknown6[i] {
			continue
		}
		siblings[unknown4[i]] = unknown6[i]
		siblings[unknown6[i]] = unknown4[i]
	}
	return siblings
}

// dualStackList is the list a family-agnostic (IpVersion 0) consumer walks:
// every v4 entry in order, each followed by its v6 sibling, so the families
// interleave by operator.
//
// Two kinds of leftover v6 entry are treated differently, and the difference
// is what makes "start from the defaults and replace the v4 list" behave:
//
//   - A KNOWN-TABLE entry whose v4 partner is absent is left out. Those are
//     the shipped defaults; a caller who replaced the v4 list means "use my
//     servers", and pulling Cloudflare's v6 endpoint back in would send real
//     queries to an operator they just removed.
//   - An entry OUTSIDE the table is kept, at the end. Those can only have come
//     from the caller, so dropping one would ignore a server they explicitly
//     configured -- which is what happened to every custom v6 endpoint past
//     the shorter list's length, since familySiblings can only index-pair
//     min(len4, len6) of them.
func dualStackList(ipv4 []string, ipv6 []string, known [][2]string) []string {
	if len(ipv4) == 0 {
		return append([]string{}, ipv6...)
	}
	inTable := make(map[string]bool, 2*len(known))
	for _, pair := range known {
		inTable[pair[0]] = true
		inTable[pair[1]] = true
	}
	siblings := familySiblings(ipv4, ipv6, known)
	list := make([]string, 0, len(ipv4)+len(ipv6))
	emitted := make(map[string]bool, len(ipv4)+len(ipv6))
	emit := func(entry string) {
		if emitted[entry] {
			return
		}
		emitted[entry] = true
		list = append(list, entry)
	}
	for _, entry := range ipv4 {
		emit(entry)
		if sibling, ok := siblings[entry]; ok {
			emit(sibling)
		}
	}
	for _, entry := range ipv6 {
		if !inTable[entry] {
			emit(entry)
		}
	}
	return list
}

// dohServerSiblings is the sibling map over both DoH url lists, for the
// launch waves.
func dohServerSiblings(rs *DnsResolverSettings) map[string]string {
	siblings := map[string]string{}
	if rs == nil {
		return siblings
	}
	maps.Copy(siblings, familySiblings(rs.RemoteDohUrlsIpv4, rs.RemoteDohUrlsIpv6, knownDohUrlPairs))
	maps.Copy(siblings, familySiblings(rs.LocalDohUrlsIpv4, rs.LocalDohUrlsIpv6, knownDohUrlPairs))
	return siblings
}

// dohLaunchWaves groups an ordered server list into launch waves: a server
// and its operator sibling (when both are in the list) form one wave, so the
// operator's v4 and v6 endpoints race each other inside the wave instead of
// the v6 endpoint waiting a whole stagger behind the v4 one. Wave order
// follows the first appearance of either member in the weighted order, so a
// well-scoring operator still fires first. Every url appears exactly once.
func dohLaunchWaves(ordered []string, siblings map[string]string) [][]string {
	present := make(map[string]bool, len(ordered))
	for _, dohUrl := range ordered {
		present[dohUrl] = true
	}
	placed := make(map[string]bool, len(ordered))
	waves := make([][]string, 0, len(ordered))
	for _, dohUrl := range ordered {
		if placed[dohUrl] {
			continue
		}
		wave := []string{dohUrl}
		placed[dohUrl] = true
		if sibling, ok := siblings[dohUrl]; ok && present[sibling] && !placed[sibling] {
			wave = append(wave, sibling)
			placed[sibling] = true
		}
		waves = append(waves, wave)
	}
	return waves
}

// The ip family of a DoH url's literal host, 4 or 6, or 0 for a host name or
// a url that does not parse.
func dohUrlFamily(dohUrl string) int {
	u, err := url.Parse(strings.TrimSpace(dohUrl))
	if err != nil {
		return 0
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return 0
	}
	if addr.Unmap().Is4() {
		return 4
	}
	return 6
}

// Who runs a DoH url's server, as far as its host tells: the name its operator
// serves DoH under (DohTlsServerName), the same for each of its addresses, or
// the host itself.
func dohUrlOperator(dohUrl string) string {
	u, err := url.Parse(strings.TrimSpace(dohUrl))
	if err != nil {
		return dohUrl
	}
	operator, _ := DohTlsServerName(strings.ToLower(u.Hostname()))
	return operator
}

// The servers that failed one question while its owner keeps asking it
// (UpgradeMux.resolveTunnelDoh and forwardTunnelDoh), so that each attempt asks
// the others first. A server fails a question with a response that is no
// answer: an rcode other than NOERROR and NXDOMAIN, a policy-filtered response
// the guard rejects (dohGuardedResult), a DNS message that does not parse, or
// an HTTP status other than 200. That depends on the name, so it says nothing
// of the server's other answers and leaves its score alone, and the draw by
// score (serverStats.order) gave every attempt to the servers that had just
// failed it. A server that sends no response is no failure of the question: a
// stall demotes it for every question (serverStats.recordStall). Every method
// takes a nil *dohFailedServers, which holds none. Safe for concurrent use.
type dohFailedServers struct {
	stateLock sync.Mutex
	// each once, the one that failed last at the end
	dohUrls []string
	// one of them truncated its answer (dohQueryResult.Truncated)
	truncated bool
}

type dohFailedServersKey struct{}

// ctx, for the attempts at one question, with the servers that failed it.
func withDohFailedServers(ctx context.Context) context.Context {
	return context.WithValue(ctx, dohFailedServersKey{}, &dohFailedServers{})
}

// The servers that failed the question ctx is for, nil when nothing keeps them.
func dohFailedServersOf(ctx context.Context) *dohFailedServers {
	failedServers, _ := ctx.Value(dohFailedServersKey{}).(*dohFailedServers)
	return failedServers
}

func (self *dohFailedServers) add(dohUrl string) {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.dohUrls = slices.DeleteFunc(self.dohUrls, func(failedUrl string) bool {
		return failedUrl == dohUrl
	})
	self.dohUrls = append(self.dohUrls, dohUrl)
}

// A server has truncated its answer to the question.
func (self *dohFailedServers) setTruncated() {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.truncated = true
}

func (self *dohFailedServers) anyTruncated() bool {
	if self == nil {
		return false
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.truncated
}

// The order of an attempt's servers with those that failed the question at the
// end, the one that failed first ahead, and before them the servers of an
// operator (operator) that failed it at another address, which mostly gives the
// same answer there. The servers of each part keep their order.
func (self *dohFailedServers) orderLast(ordered []string, operator func(dohUrl string) string) []string {
	if self == nil {
		return ordered
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.dohUrls) == 0 {
		return ordered
	}
	// 0 for a server of an operator that has not failed it, 1 for one at
	// another address, and from 2 the failed servers in the order they failed
	rank := func(dohUrl string) int {
		if i := slices.Index(self.dohUrls, dohUrl); 0 <= i {
			return 2 + i
		}
		if slices.ContainsFunc(self.dohUrls, func(failedUrl string) bool {
			return operator(failedUrl) == operator(dohUrl)
		}) {
			return 1
		}
		return 0
	}
	ordered = slices.Clone(ordered)
	slices.SortStableFunc(ordered, func(a string, b string) int {
		return rank(a) - rank(b)
	})
	return ordered
}

// The servers an attempt at maxServers of them chooses from, given their order
// from orderLast: without those that failed the question while the others are
// enough. The choice that brings in the other ip family (fanOutServers) then
// takes no failed server in the place of one the question has not tried. With
// fewer others all of ordered, so that failed servers fill the attempt and both
// families keep their part in it.
func (self *dohFailedServers) candidates(ordered []string, maxServers int) []string {
	if self == nil || maxServers <= 0 {
		return ordered
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	otherCount := slices.IndexFunc(ordered, func(dohUrl string) bool {
		return slices.Contains(self.dohUrls, dohUrl)
	})
	if otherCount < maxServers {
		return ordered
	}
	return ordered[:otherCount]
}

// Whether a DoH server responded, given the error of its request: with a DNS
// message, or with an HTTP status or another body in its place.
func dohServerResponded(err error) bool {
	var statusErr *dohStatusError
	var noAnswerErr *dohNoAnswerError
	return err == nil || errors.As(err, &statusErr) || errors.As(err, &noAnswerErr)
}

// The servers one fan-out launches: the first maxServers of ordered (see
// launchOrder), except that when those are literal servers of one ip family
// and a server of the other family follows that no stall demotes
// (serverStats.stalled), it takes the last place, a server of another
// operator than the ones kept (siblings) first. An exit that carries one
// family badly then cannot stall a whole fan-out: ordered by score, two ipv6
// servers often came first, and on a path that black-holes ipv6 the lookup
// waited out its deadline. A lead server is never given up for it, and one
// server keeps its place. maxServers zero or negative, or at least
// len(ordered), launches every server.
func (self *dohClient) fanOutServers(ordered []string, maxServers int) []string {
	if maxServers <= 0 || len(ordered) <= maxServers {
		return ordered
	}
	selected := slices.Clone(ordered[:maxServers])
	if maxServers < 2 {
		return selected
	}
	family := self.servers.family(selected[0])
	if family == 0 || self.leadDohUrls[selected[maxServers-1]] {
		return selected
	}
	for _, dohUrl := range selected[1:] {
		if self.servers.family(dohUrl) != family {
			return selected
		}
	}
	keptOperator := func(dohUrl string) bool {
		sibling, ok := self.siblings[dohUrl]
		return ok && slices.Contains(selected, sibling)
	}
	now := time.Now()
	replacement := ""
	for _, dohUrl := range ordered[maxServers:] {
		otherFamily := self.servers.family(dohUrl)
		if otherFamily == 0 || otherFamily == family || self.stats.stalled(dohUrl, now) {
			continue
		}
		if !keptOperator(dohUrl) {
			replacement = dohUrl
			break
		}
		if replacement == "" {
			replacement = dohUrl
		}
	}
	if replacement != "" {
		selected[maxServers-1] = replacement
	}
	return selected
}

// The deadline of one fan-out: RequestTimeout, or the shorter cap its owner
// applies now (DohSettings.DohRequestCap), with whether the cap applies.
func dohFanOutTimeout(settings *DohSettings) (time.Duration, bool) {
	if settings.DohRequestCap != nil {
		if requestCap := settings.DohRequestCap(); 0 < requestCap && requestCap < settings.RequestTimeout {
			return requestCap, true
		}
	}
	return settings.RequestTimeout, false
}

// The time one fan-out has: timeout from its start, and, for one that starts
// while no cap applies, the cap that applies once the path has answered
// (DohSettings.DohPathProven), from then. The fan-out's collector selects on
// both channels, so the fan-out has no worker for it. Not safe for concurrent
// use.
type dohFanOutLimit struct {
	settings *DohSettings
	timeout  time.Duration
	// whether timeout, or since the path's answer or a server's error
	// capTimer, is the owner's cap
	capped bool
	// ends at the path's next answer; nil once it did, or with none to wait for
	proven   <-chan struct{}
	capTimer *time.Timer
	// receives when the cap of capTimer ends the fan-out
	expired <-chan time.Time
}

// The limit of a fan-out that starts now. The caller stops it.
func newDohFanOutLimit(settings *DohSettings) dohFanOutLimit {
	limit := dohFanOutLimit{
		settings: settings,
	}
	limit.timeout, limit.capped = dohFanOutTimeout(settings)
	if !limit.capped && settings.DohRequestCap != nil && settings.DohPathProven != nil {
		proven := settings.DohPathProven()
		// read again: an answer before the context was taken is not missed
		limit.timeout, limit.capped = dohFanOutTimeout(settings)
		if !limit.capped {
			limit.proven = proven.Done()
		}
	}
	return limit
}

// The path has answered: the cap that applies now starts.
func (self *dohFanOutLimit) pathProven() {
	self.proven = nil
	if requestCap, capped := dohFanOutTimeout(self.settings); capped {
		self.startCap(requestCap)
	}
}

// A server of the fan-out sent a response that is no answer: its cap
// (DohSettings.DohErrorCap) starts, unless one applies already.
func (self *dohFanOutLimit) serverFailed() {
	if self.capped || self.settings.DohErrorCap == nil {
		return
	}
	if errorCap := self.settings.DohErrorCap(); 0 < errorCap && errorCap < self.settings.RequestTimeout {
		self.proven = nil
		self.startCap(errorCap)
	}
}

func (self *dohFanOutLimit) startCap(requestCap time.Duration) {
	self.capped = true
	self.capTimer = time.NewTimer(requestCap)
	self.expired = self.capTimer.C
}

func (self *dohFanOutLimit) stop() {
	if self.capTimer != nil {
		self.capTimer.Stop()
	}
}

// Whether a request failed at a deadline of its own path, a tcp dial's or a
// tls handshake's, before its fan-out ended: it rode a stalled path.
func dohRequestTimedOut(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// The servers one fan-out launched and those whose results reached its
// collector, so that at the fan-out's own deadline the collector demotes every
// server it was still waiting on (serverStats.recordStall) before it returns,
// and so before its caller retries. A list of the fan-out's few servers, each
// once, in launch order, not two sets: a set of strings was two maps, about
// 0.5 KB of each fan-out. Safe for concurrent use by the launcher and the
// collector.
type dohFanOutStalls struct {
	stateLock sync.Mutex
	servers   []dohFanOutStall
}

// One launched server of a fan-out (dohFanOutStalls).
type dohFanOutStall struct {
	dohUrl    string
	completed bool
}

// For a fan-out of serverCount servers, the most it launches.
func newDohFanOutStalls(serverCount int) *dohFanOutStalls {
	return &dohFanOutStalls{
		servers: make([]dohFanOutStall, 0, serverCount),
	}
}

func (self *dohFanOutStalls) launched(dohUrl string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for i := range self.servers {
		if self.servers[i].dohUrl == dohUrl {
			return
		}
	}
	self.servers = append(self.servers, dohFanOutStall{dohUrl: dohUrl})
}

// A server that was not launched has nothing to demote.
func (self *dohFanOutStalls) completed(dohUrl string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for i := range self.servers {
		if self.servers[i].dohUrl == dohUrl {
			self.servers[i].completed = true
			return
		}
	}
}

// Demotes every launched server that has no completed request.
func (self *dohFanOutStalls) record(stats *serverStats) {
	var stalledUrls []string
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, server := range self.servers {
			if !server.completed {
				stalledUrls = append(stalledUrls, server.dohUrl)
			}
		}
	}()
	for _, dohUrl := range stalledUrls {
		stats.recordStall(dohUrl)
	}
}

// beginQuery admits one logical lookup into the shared quiet-query counter.
// The counter is shared by parsed A/AAAA and opaque SVCB/HTTPS lookups so a
// browser's three-record origin burst gets one predictable hedge allowance,
// rather than one allowance per implementation path.
func (self *dohClient) beginQuery() (int64, func()) {
	if self.activeQueries == nil {
		return 1, func() {}
	}
	activeQueryCount := self.activeQueries.Add(1)
	return activeQueryCount, func() {
		self.activeQueries.Add(-1)
	}
}

// serverStagger returns the launch delay for additional servers for this
// logical lookup. A proven path uses the shorter warm delay; only the first
// bounded set of otherwise-idle lookups races immediately.
func dohServerStagger(settings *DohSettings, pathWarm bool, activeQueryCount int64) time.Duration {
	stagger := settings.DohServerStagger
	if pathWarm && 0 < settings.DohServerWarmStagger {
		stagger = min(stagger, settings.DohServerWarmStagger)
	}
	if 0 < stagger && 0 < settings.DohServerRaceMaxInFlight &&
		activeQueryCount <= int64(settings.DohServerRaceMaxInFlight) {
		return 0
	}
	return stagger
}

// waitDohLaunchStagger waits for the next hedge wave without the historical
// Stop-then-drain timer pattern. Go 1.23+ timer channels are synchronous:
// Stop can report false while no value is available to drain, so a cancellation
// racing expiry could otherwise park the only launcher forever.
func waitDohLaunchStagger(
	ctx context.Context,
	stagger time.Duration,
) bool {
	if stagger <= 0 {
		return true
	}
	timer := time.NewTimer(stagger)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// The order a query launches its servers in: the lead servers (leadDohUrls),
// then the others, each group in the weighted order of the stats. A launcher
// takes request slots in this order, and a request to a server that a network
// black-holes holds its slot until the query deadline, so a lead server drawn
// behind such defaults would wait for a slot until its lookup failed: with the
// internal resolver's four slots, whenever two default pairs were drawn ahead
// of it (DNS defaults v3 follow-up, 2026-11-09).
func (self *dohClient) launchOrder(dohUrls []string) []string {
	ordered := self.stats.order(dohUrls)
	if len(self.leadDohUrls) == 0 {
		return ordered
	}
	launchOrdered := make([]string, 0, len(ordered))
	for _, dohUrl := range ordered {
		if self.leadDohUrls[dohUrl] {
			launchOrdered = append(launchOrdered, dohUrl)
		}
	}
	for _, dohUrl := range ordered {
		if !self.leadDohUrls[dohUrl] {
			launchOrdered = append(launchOrdered, dohUrl)
		}
	}
	return launchOrdered
}

// One request's admission (dohClient.admitRequest), which it gives back with
// releaseRequest.
type dohRequestAdmission struct {
	primary  bool
	follower bool
	// a recovery slot (dohCacheLifecycle.recoveryOpen) instead of the
	// ordinary shares
	recovery bool
	// the byte reservation was taken: always for an ordinary slot, and for a
	// recovery slot when the memory target had headroom
	reserved bool
	// the network path generation an ordinary slot counts under
	// (dohCacheLifecycle.slotAdmitted)
	generation uint64
}

// Admits one request of a launcher, in lock order: the first-wave share of a
// warm path when primary (primarySem), the share of the servers outside the
// lead tier when follower (followerSem), the in-flight slot (httpSem), then
// the byte reservation against the owner's dns memory target, which a request
// holds for up to a full response read. Waiting work parks in the launcher
// rather than in one goroutine per request. It takes nothing and returns
// false when ctx ends first. A true return hands the admission to the
// request, which gives it back with releaseRequest.
//
// While requests admitted before a network change still hold slots, a wait
// for any of the ordinary shares also ends at a free recovery slot
// (DohSettings.NetworkChangeRecoverySlots): the request then holds that slot
// alone, and its byte reservation only if the target has headroom now, so
// the new path never waits on capacity the withdrawn requests hold. An
// ordinary share that is free is always taken first. A request whose ctx
// ended by the time it holds its slots gives them back and is not admitted:
// a network change can withdraw a waiter after its check and before it
// waits, which is when the recovery slots open.
func (self *dohClient) admitRequest(ctx context.Context, primary bool, follower bool) (dohRequestAdmission, bool) {
	if ctx.Err() != nil {
		return dohRequestAdmission{}, false
	}
	// whether sem was taken, or else a recovery slot
	acquire := func(sem chan struct{}) (acquired bool, recovery bool) {
		if sem == nil {
			return true, false
		}
		select {
		case sem <- struct{}{}:
			return true, false
		default:
		}
		// a nil channel, never ready, while the recovery slots are closed
		recoverySem := self.lifecycle.recoveryOpen()
		select {
		case sem <- struct{}{}:
			return true, false
		case recoverySem <- struct{}{}:
			return true, true
		case <-ctx.Done():
			return false, false
		}
	}
	release := func(sem chan struct{}) {
		if sem != nil {
			<-sem
		}
	}
	recovered := func() (dohRequestAdmission, bool) {
		if ctx.Err() != nil {
			<-self.lifecycle.recoverySem
			return dohRequestAdmission{}, false
		}
		// a request is small work, counted and never refused for the
		// target (owner 2026-12-19: count all, limit the big)
		self.memoryTarget.Charge(self.responseMaxByteCount)
		return dohRequestAdmission{
			recovery: true,
			reserved: true,
		}, true
	}
	var primarySem chan struct{}
	if primary {
		primarySem = self.primarySem
	}
	var followerSem chan struct{}
	if follower {
		followerSem = self.followerSem
	}
	acquired, recovery := acquire(primarySem)
	if !acquired {
		return dohRequestAdmission{}, false
	}
	if recovery {
		return recovered()
	}
	acquired, recovery = acquire(followerSem)
	if !acquired || recovery {
		release(primarySem)
		if recovery {
			return recovered()
		}
		return dohRequestAdmission{}, false
	}
	acquired, recovery = acquire(self.httpSem)
	if !acquired || recovery {
		release(followerSem)
		release(primarySem)
		if recovery {
			return recovered()
		}
		return dohRequestAdmission{}, false
	}
	// a request is small work, counted and never refused or waited for
	// (owner 2026-12-19: count all, limit the big): the http concurrency
	// above bounds the requests
	self.memoryTarget.Charge(self.responseMaxByteCount)
	if ctx.Err() != nil {
		self.memoryTarget.Release(self.responseMaxByteCount)
		release(self.httpSem)
		release(followerSem)
		release(primarySem)
		return dohRequestAdmission{}, false
	}
	admission := dohRequestAdmission{
		primary:  primary,
		follower: follower,
		reserved: true,
	}
	if self.lifecycle != nil {
		admission.generation = self.lifecycle.slotAdmitted(ctx)
	}
	return admission, true
}

// Gives back an admission of admitRequest.
func (self *dohClient) releaseRequest(admission dohRequestAdmission) {
	if admission.reserved {
		self.memoryTarget.Release(self.responseMaxByteCount)
	}
	if admission.recovery {
		<-self.lifecycle.recoverySem
		return
	}
	if self.lifecycle != nil {
		self.lifecycle.slotReleased(admission.generation)
	}
	if self.httpSem != nil {
		<-self.httpSem
	}
	if admission.follower && self.followerSem != nil {
		<-self.followerSem
	}
	if admission.primary && self.primarySem != nil {
		<-self.primarySem
	}
}

// queryResult resolves recordType for the given domains across dohUrls (RFC 8484 wire), returning
// as soon as any server returns records. Servers are tried lead servers first (launchOrder), each
// group in a weighted-random order biased toward recent success, and launched one wave per
// DohServerStagger so a fast primary answers before the rest fire — which bounds concurrent
// in-flight requests and skips the redundant fan-out entirely when an early server wins. The
// fan-out ends at RequestTimeout, or at the owner's shorter cap (DohSettings.DohRequestCap): a
// fan-out the cap ends unanswered reports Capped. A server whose request ends unanswered at a
// deadline is demoted (DohSettings.DohServerStallDemotion). While the owner requires
// post-quantum the fan-out runs in passes (dohKeyExchangePasses).
func (self *dohClient) queryResult(
	ctx context.Context,
	dohUrls []string,
	recordType string,
	settings *DohSettings,
	domains ...string,
) *dohQueryResult {
	return dohKeyExchangePasses(ctx, self, dohUrls, func(pass *dohKeyExchangePass, servers []string) (*dohQueryResult, bool) {
		result := self.queryResultPass(pass.context(ctx), servers, recordType, settings, domains...)
		return result, 0 < len(result.AddrTtls) || 0 < len(result.Txts) || result.Miss
	})
}

// One fan-out of queryResult over dohUrls, the servers of one pass, whose
// key exchange ctx carries (dohKeyExchangePass).
func (self *dohClient) queryResultPass(
	ctx context.Context,
	dohUrls []string,
	recordType string,
	settings *DohSettings,
	domains ...string,
) *dohQueryResult {
	switch recordType {
	case "A", "AAAA", "TXT":
	default:
		return newDohQueryResult()
	}
	if len(dohUrls) == 0 || settings.RequestTimeout <= 0 {
		return newDohQueryResult()
	}

	names := make([]string, 0, len(domains))
	for _, domain := range domains {
		name, err := Punycode(domain)
		if err != nil {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return newDohQueryResult()
	}

	activeQueryCount, endQuery := self.beginQuery()
	defer endQuery()

	limit := newDohFanOutLimit(settings)
	defer limit.stop()
	queryCtx, queryCancel := context.WithTimeout(ctx, limit.timeout)
	defer queryCancel()

	// the lead servers first, then weighted-random order: the best recent performers tend to
	// fire first (and the rest are skipped when an early server wins). Both ip families take
	// part when the order holds both (fanOutServers). The servers that failed this question's
	// earlier attempts come last.
	failedServers := dohFailedServersOf(ctx)
	ordered := failedServers.orderLast(self.launchOrder(dohUrls), self.servers.operator)
	ordered = self.fanOutServers(
		failedServers.candidates(ordered, settings.MaxServersPerQuery),
		settings.MaxServersPerQuery,
	)
	// an operator's v4 and v6 endpoints race inside one wave
	waves := dohLaunchWaves(ordered, self.siblings)

	queryCount := len(ordered) * len(names)
	receiveResults := make(chan *dohQueryResult, queryCount)

	pathWarm := settings.DohPathWarm != nil && settings.DohPathWarm()
	stagger := dohServerStagger(settings, pathWarm, activeQueryCount)
	// Hedge-on-quiet: the first few concurrent resolutions race their servers;
	// later members of a burst keep the stagger. The shared atomic admission
	// counter makes this bound exact. Reading len(httpSem) here was only a
	// snapshot before launchers acquired their slots, so a synchronized burst
	// could nondeterministically admit many more hedges than intended.

	// the servers a deadline finds unanswered are stalled (see DohServerStallDemotion)
	stalls := newDohFanOutStalls(len(ordered))

	// launcher: start one server-wave per stagger interval (in launch order) until an early
	// server wins, the deadline passes, or every server has been launched. queryCtx ends at
	// both: this function returns as soon as a server wins.
	go HandleError(func() {
		for waveIndex, wave := range waves {
			if 0 < waveIndex && !waitDohLaunchStagger(queryCtx, stagger) {
				return
			}
			// a warm path's first wave leaves the hedges their reserve
			primary := pathWarm && waveIndex == 0
			for _, dohUrl := range wave {
				// a server outside the lead tier leaves the lead servers theirs
				follower := !self.leadDohUrls[dohUrl]
				for _, name := range names {
					admission, admitted := self.admitRequest(queryCtx, primary, follower)
					if !admitted {
						return
					}
					stalls.launched(dohUrl)
					go HandleError(func() {
						defer self.releaseRequest(admission)
						result, err := self.queryWireDetailed(queryCtx, dohUrl, recordType, name)
						result.Server = dohUrl
						// the policy-filter guard covers built-in endpoints only: a server the
						// user chose answers as it answers (see dohBuiltInEndpoints)
						if self.servers.guarded(dohUrl) {
							result = dohGuardedResult(result)
						}
						// a server that returns records or an authoritative no-record answer is healthy;
						// anything else (error, non-200, a guarded filtered response, or no answer before
						// it was beaten) counts against it. The large stagger means the first wave is the
						// usual winner, so a later wave is only launched — and only judged — when an
						// earlier server was slow or failed.
						answered := 0 < len(result.AddrTtls) || 0 < len(result.Txts) || result.Miss
						self.stats.record(dohUrl, answered)
						if !answered && queryCtx.Err() == nil && dohRequestTimedOut(err) {
							// a dial or handshake through a stalled exit: the next
							// fan-outs take the other servers first
							self.stats.recordStall(dohUrl)
						}
						if !answered && dohServerResponded(err) {
							// before the collector has the result, so the
							// question's next attempt sees it
							failedServers.add(dohUrl)
							if result.Truncated {
								failedServers.setTruncated()
							}
							result.Failed = true
						}
						select {
						case receiveResults <- result:
						case <-queryCtx.Done():
						}
					})
				}
			}
		}
	})

	mergedResult := newDohQueryResult()
	// the sources that reported a miss, an endpoint and its other-family
	// sibling counting as one (one operator's nxdomain on both families
	// corroborates nothing), and whether every miss came from a built-in
	// endpoint, for LoneMiss. A miss from a server the user chose is cached
	// normally.
	missSources := map[string]bool{}
	builtInMisses := true
	// any miss source reported a filtering block (dohQueryResult.Blocked)
	blockedMiss := false
	missSource := func(dohUrl string) string {
		if sibling, ok := self.siblings[dohUrl]; ok && sibling < dohUrl {
			return sibling
		}
		return dohUrl
	}
	// the result at the fan-out's end with servers still unanswered, at a
	// deadline of its own or its caller's end
	unanswered := func(deadline bool) *dohQueryResult {
		if deadline {
			// demoted before the caller can retry
			stalls.record(self.stats)
		}
		miss := mergedResult.Miss && ctx.Err() == nil
		missServer := ""
		if miss {
			missServer = mergedResult.Server
		}
		return &dohQueryResult{
			AddrTtls: mergedResult.AddrTtls,
			Txts:     mergedResult.Txts,
			// Keep an observed empty answer at our own fanout deadline.
			// Caller cancellation retains the existing deadline outcome.
			Miss:     miss,
			Blocked:  miss && blockedMiss,
			LoneMiss: miss && len(missSources) == 1 && builtInMisses,
			// our own cap ended an unanswered fan-out
			Capped: limit.capped && !miss && ctx.Err() == nil &&
				len(mergedResult.AddrTtls) == 0 && len(mergedResult.Txts) == 0,
			Server: missServer,
		}
	}
	for received := 0; received < queryCount; {
		select {
		case <-queryCtx.Done():
			return unanswered(errors.Is(queryCtx.Err(), context.DeadlineExceeded))
		case <-limit.proven:
			limit.pathProven()
		case <-limit.expired:
			return unanswered(true)
		case result := <-receiveResults:
			received += 1
			stalls.completed(result.Server)
			if result.Failed {
				limit.serverFailed()
			}
			if len(mergedResult.AddrTtls) == 0 {
				// the first records are the result's own map, which its
				// request no longer touches, not a copy of it
				mergedResult.AddrTtls = result.AddrTtls
			} else {
				maps.Copy(mergedResult.AddrTtls, result.AddrTtls)
			}
			for _, txt := range result.Txts {
				if !slices.Contains(mergedResult.Txts, txt) {
					mergedResult.Txts = append(mergedResult.Txts, txt)
				}
			}
			answered := 0 < len(result.AddrTtls) || 0 < len(result.Txts)
			if answered && result.Route != nil {
				mergedResult.Route = result.Route
			}
			if result.Miss {
				mergedResult.Miss = true
				// the first source of the miss names it
				if mergedResult.Server == "" {
					mergedResult.Server = result.Server
				}
				missSources[missSource(result.Server)] = true
				if !self.servers.guarded(result.Server) {
					builtInMisses = false
				}
				if result.Blocked {
					blockedMiss = true
				}
			}
			// fastest-record-wins: return as soon as any server returns records rather than
			// waiting for the rest, so a slow or dead server can't delay a successful lookup. an
			// authoritative miss is not short-circuited — keep collecting so a filtering
			// resolver's NXDOMAIN can't override a server that resolves the name. a built-in
			// endpoint's policy-filtered response is neither (see dohGuardedResult), so it
			// counts as that endpoint failing.
			if 0 < len(mergedResult.AddrTtls) || 0 < len(mergedResult.Txts) {
				return &dohQueryResult{
					AddrTtls: mergedResult.AddrTtls,
					Txts:     mergedResult.Txts,
					Route:    mergedResult.Route,
					// the server whose records won the race
					Server: result.Server,
				}
			}
		}
	}
	mergedResult.Miss = len(mergedResult.AddrTtls) == 0 && len(mergedResult.Txts) == 0 && mergedResult.Miss
	if !mergedResult.Miss {
		mergedResult.Server = ""
	}
	mergedResult.Blocked = mergedResult.Miss && blockedMiss
	mergedResult.LoneMiss = mergedResult.Miss && len(missSources) == 1 && builtInMisses
	return mergedResult
}

// queryWire runs an RFC 8484 wire-format DoH query (Accept application/dns-message,
// GET ?dns=<base64url DNS message>). name must already be punycoded ascii.
func (self *dohClient) queryWire(ctx context.Context, dohUrl string, recordType string, name string) *dohQueryResult {
	result, _ := self.queryWireDetailed(ctx, dohUrl, recordType, name)
	return result
}

// queryWireDetailed is queryWire with a diagnostic error for maintenance
// probes. Ordinary user queries intentionally use the quiet wrapper above;
// one failed provider in a successful hedge is expected and must not log.
func (self *dohClient) queryWireDetailed(ctx context.Context, dohUrl string, recordType string, name string) (*dohQueryResult, error) {
	// an empty result is built for a failure only: an answer is parseDohWire's
	var qType dnsmessage.Type
	switch recordType {
	case "A":
		qType = dnsmessage.TypeA
	case "AAAA":
		qType = dnsmessage.TypeAAAA
	case "TXT":
		qType = dnsmessage.TypeTXT
	default:
		return newDohQueryResult(), fmt.Errorf("unsupported record type %q", recordType)
	}
	data, route, err := self.queryWireRawDetailedWithRoute(ctx, dohUrl, qType, name)
	if err != nil {
		return newDohQueryResult(), err
	}
	result := parseDohWire(data, qType)
	result.Route = route
	return result, nil
}

// queryWireRaw issues one RFC 8484 query for (qType, name) to dohUrl and returns the raw
// response wire, without parsing it. Used to forward record types the cache handles
// opaquely (SVCB/HTTPS) — preserving the exact record for the client — where queryWire
// parses A/AAAA into addresses. Like queryWire, the caller holds an httpSem slot for the
// lifetime of this request.
func (self *dohClient) queryWireRaw(ctx context.Context, dohUrl string, qType dnsmessage.Type, name string) ([]byte, bool) {
	data, err := self.queryWireRawDetailed(ctx, dohUrl, qType, name)
	return data, err == nil
}

// queryWireRawDetailed returns stage-specific errors without exposing the
// encoded DNS question. Maintenance logs therefore identify the failed DoH
// server and transport stage while preserving the queried hostname.
func (self *dohClient) queryWireRawDetailed(ctx context.Context, dohUrl string, qType dnsmessage.Type, name string) ([]byte, error) {
	data, _, err := self.queryWireRawDetailedWithRoute(ctx, dohUrl, qType, name)
	return data, err
}

func dohRouteForConn(conn net.Conn) *DohRoute {
	if conn == nil {
		return nil
	}
	addrPort := func(addr net.Addr) (netip.AddrPort, bool) {
		// httptrace may report a live wrapper whose address is temporarily nil
		// while an HTTP/2 connection is being retired. Route observation is
		// diagnostic only; an absent endpoint must not panic and abort the DoH
		// result path.
		if addr == nil {
			return netip.AddrPort{}, false
		}
		addrValue := reflect.ValueOf(addr)
		switch addrValue.Kind() {
		case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
			if addrValue.IsNil() {
				return netip.AddrPort{}, false
			}
		}
		if tcpAddr, ok := addr.(*net.TCPAddr); ok {
			ip, found := netip.AddrFromSlice(tcpAddr.IP)
			if !found || tcpAddr.Port < 0 || 65535 < tcpAddr.Port {
				return netip.AddrPort{}, false
			}
			ip = ip.Unmap()
			if tcpAddr.Zone != "" && ip.Is6() {
				ip = ip.WithZone(tcpAddr.Zone)
			}
			return netip.AddrPortFrom(ip, uint16(tcpAddr.Port)), true
		}
		parsed, err := netip.ParseAddrPort(addr.String())
		return parsed, err == nil
	}
	local, localOk := addrPort(conn.LocalAddr())
	remote, remoteOk := addrPort(conn.RemoteAddr())
	if !localOk || !remoteOk {
		return nil
	}
	route := &DohRoute{Local: local, Remote: remote}
	// a client's state names the server name its hello carried, none for an
	// address
	if tlsConn, ok := conn.(*tls.Conn); ok {
		route.Tls = true
		route.TlsServerName = tlsConn.ConnectionState().ServerName
	}
	return route
}

// queryWireRawDetailedWithRoute is the route-observing form used for parsed
// A/AAAA answers. The compatibility wrapper above keeps raw forwarders and
// maintenance probes on their existing signature.
func (self *dohClient) queryWireRawDetailedWithRoute(ctx context.Context, dohUrl string, qType dnsmessage.Type, name string) ([]byte, *DohRoute, error) {
	return self.queryWireRawEdns(ctx, dohUrl, qType, name, false)
}

// queryWireRawDnssec is queryWireRawDetailed for ForwardDnssec: the query's one
// OPT record sets the DO bit and advertises the response read cap as its
// payload size.
func (self *dohClient) queryWireRawDnssec(ctx context.Context, dohUrl string, qType dnsmessage.Type, name string) ([]byte, error) {
	data, _, err := self.queryWireRawEdns(ctx, dohUrl, qType, name, true)
	return data, err
}

// queryWireRawEdns is queryWireRawDetailedWithRoute with the query's OPT
// record chosen: dnssecOk sets its DO bit, with the response read cap as its
// payload size, where every other query's asks only for extended dns errors.
func (self *dohClient) queryWireRawEdns(ctx context.Context, dohUrl string, qType dnsmessage.Type, name string, dnssecOk bool) (answer []byte, answerRoute *DohRoute, answerErr error) {
	if self.lifecycle != nil {
		linkedCtx, done, ok := self.lifecycle.requestContext(ctx)
		if !ok {
			return nil, nil, context.Canceled
		}
		defer done()
		ctx = linkedCtx
	}

	dnsName, err := dohQueryName(name)
	if err != nil {
		return nil, nil, fmt.Errorf("build name: %w", err)
	}
	payloadSize := dohEdnsUdpPayloadSize
	if dnssecOk {
		payloadSize = int(min(max(0, self.responseMaxByteCount), math.MaxUint16))
	}
	wire, err := dohQueryWire(dnsName, qType, payloadSize, dnssecOk)
	if err != nil {
		return nil, nil, err
	}
	requestUrl := dohQueryUrl(dohUrl, wire)
	// errors name the server by scheme and host only: the path can hold a
	// personal configuration id, and the query encodes the looked up name
	// (ADBLOCK3RD B7)
	logUrl := self.servers.logUrl(dohUrl)

	var route atomic.Pointer[DohRoute]
	// the cache's connection the request rode (dohPathConnOf), nil for none
	var usedConn atomic.Pointer[dohPathConn]
	// not under the trace of the request whose dial looks the name up. The
	// request is built on its traced context, not given it after (a second
	// copy of the request, Request.WithContext's).
	requestCtx := httptrace.WithClientTrace(&dohRequestContext{Context: untracedContext(ctx)}, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if pathConn := dohPathConnOf(info.Conn); pathConn != nil {
				pathConn.lifecycle.requestStarted(pathConn)
				if previousConn := usedConn.Swap(pathConn); previousConn != nil {
					previousConn.lifecycle.requestEnded(previousConn, false)
				}
				pathConn.closeSilent(time.Now())
			}
			if !self.captureRoute {
				return
			}
			if observed := dohRouteForConn(info.Conn); observed != nil {
				route.Store(observed)
			}
		},
	})
	request, err := http.NewRequestWithContext(requestCtx, "GET", requestUrl, nil)
	if err != nil {
		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		return nil, nil, fmt.Errorf("build request for %s: %w", logUrl, err)
	}
	request.Header = self.requestHeader()

	// the post-quantum client while the pass, or the owner, requires it and
	// the server is built in
	httpClient, err := self.requestHttpClient(ctx, dohUrl)
	if err != nil {
		return nil, nil, fmt.Errorf("request %s: %w", logUrl, err)
	}
	// A request of the new path can be handed a connection of the old one
	// that a network change closed (dohCacheLifecycle.networkChanged) before
	// the pool learned it closed, and fail on it; and one that it closed
	// itself because it had been silent for too long (dohPathConn.closeSilent).
	// Once the pool's owner of that connection retired it, so no request is
	// handed it again, the request asks again, once per such connection: there
	// are only as many as the old path, or the sleep, left.
	var response *http.Response
	var withdrawnConns []*dohPathConn
	defer func() {
		if pathConn := usedConn.Load(); pathConn != nil {
			pathConn.lifecycle.requestEnded(pathConn, answerErr == nil)
		}
	}()
	for {
		if previousConn := usedConn.Swap(nil); previousConn != nil {
			previousConn.lifecycle.requestEnded(previousConn, false)
		}
		response, err = sendDohRequest(httpClient, request)
		if err == nil || ctx.Err() != nil {
			break
		}
		pathConn := usedConn.Load()
		if pathConn == nil || !pathConn.withdrawn.Load() || slices.Contains(withdrawnConns, pathConn) {
			break
		}
		withdrawnConns = append(withdrawnConns, pathConn)
		retired := false
		select {
		case <-pathConn.ownerClosed:
			retired = true
		case <-ctx.Done():
		}
		if !retired {
			break
		}
	}
	if err != nil {
		// url.Error includes the full request URL, whose dns query parameter
		// encodes the hostname. Retain only its underlying transport error.
		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		if errors.Is(err, ErrKeyExchangeNotPostQuantum) {
			// recorded before the fan-out hears of it, so the lookup's next
			// pass, and the next lookups, leave the server out. A request
			// outside a lookup, the verification probe's, has no pass.
			self.stats.recordPlain(dohUrl)
			if pass := dohKeyExchangePassOf(ctx); pass != nil {
				pass.refusals.add(dohUrl)
			}
		}
		return nil, nil, fmt.Errorf("request %s: %w", logUrl, err)
	}
	defer releaseHttpResponseBody(ctx, response)
	if response.StatusCode != http.StatusOK {
		return nil, nil, &dohStatusError{logUrl: logUrl, status: response.Status}
	}
	data, err := readDohResponseBody(response.Body, response.ContentLength, self.responseMaxByteCount)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", logUrl, err)
	}
	if !dohResponseAnswers(data, wire, self.responseMaxByteCount) {
		return nil, nil, &dohNoAnswerError{logUrl: logUrl}
	}
	return data, route.Load(), nil
}

// A DoH server's response that is not HTTP 200.
type dohStatusError struct {
	logUrl string
	status string
}

func (self *dohStatusError) Error() string {
	return fmt.Sprintf("request %s: HTTP status %s", self.logUrl, self.status)
}

// The response httpClient.Do gives request, from its transport directly when
// Do would add nothing. For a request it does not redirect, Do still copies
// the header, records the url for a cookie jar and wraps the response's body,
// about 1.9 KB of every lookup. Do sends the request when the client has a
// cookie jar or no transport of its own, when the url names a user, whose
// authorization Do writes, or when the client's timeout ends before the
// request's context does. A redirect is asked again through Do, which follows
// it: one more round trip, for a server that redirects its DoH path.
func sendDohRequest(httpClient *http.Client, request *http.Request) (*http.Response, error) {
	transport := httpClient.Transport
	if transport == nil || httpClient.Jar != nil || request.URL.User != nil {
		return httpClient.Do(request)
	}
	if 0 < httpClient.Timeout {
		deadline, ok := request.Context().Deadline()
		if !ok || time.Now().Add(httpClient.Timeout).Before(deadline) {
			return httpClient.Do(request)
		}
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	if response == nil {
		return nil, errors.New("the transport returned no response")
	}
	if response.Body == nil {
		response.Body = http.NoBody
	}
	switch response.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		if response.Header.Get("Location") != "" {
			releaseHttpResponseBody(request.Context(), response)
			return httpClient.Do(request)
		}
	}
	return response, nil
}

// The name of a query for name, with its root dot. A name too long for one
// fails as dnsmessage.NewName fails it; any other is copied in place, where
// name + "." was a concatenation, allocated for a name past its 32-byte stack
// buffer.
func dohQueryName(name string) (dnsmessage.Name, error) {
	var dnsName dnsmessage.Name
	if len(dnsName.Data) <= len(name) {
		return dnsmessage.NewName(name + ".")
	}
	dnsName.Length = uint8(copy(dnsName.Data[:], name))
	dnsName.Data[dnsName.Length] = '.'
	dnsName.Length += 1
	return dnsName, nil
}

// The wire of one RFC 8484 query for name of qType: id 0, as RFC 8484 §4.1
// recommends, recursion desired, and an EDNS(0) OPT record (DO clear, no
// options), which asks for extended dns errors: Cloudflare and AdGuard attach
// them only to a query that has one, and the policy-filter guard reads them
// (see parseDohWire). dnssecOk, ForwardDnssec's, sets the DO bit in that one
// record, a message holding at most one (RFC 6891 §6.1.1). Built into a buffer of its exact size, without
// dnsmessage.Message.Pack's 512-byte buffer and compression map: a query's one
// name, the question's, is the first name of the message and the OPT record's
// is the root, so compression has nothing to compress and the bytes are
// Pack's. A name that does not pack fails with Pack's error.
func dohQueryWire(name dnsmessage.Name, qType dnsmessage.Type, payloadSize int, dnssecOk bool) ([]byte, error) {
	var optHeader dnsmessage.ResourceHeader
	if err := optHeader.SetEDNS0(payloadSize, dnsmessage.RCodeSuccess, dnssecOk); err != nil {
		return nil, fmt.Errorf("build opt: %w", err)
	}
	header := dnsmessage.Header{RecursionDesired: true}
	question := dnsmessage.Question{Name: name, Type: qType, Class: dnsmessage.ClassINET}
	// the header (12 bytes), the question's name (its labels' lengths and
	// bytes, and the root's zero), type and class (4), and the OPT record's
	// root name, type, class, ttl and empty data length (11)
	size := 12 + int(name.Length) + 1 + 4 + 11
	builder := dnsmessage.NewBuilder(make([]byte, 0, size), header)
	wire, err := func() ([]byte, error) {
		if err := builder.StartQuestions(); err != nil {
			return nil, err
		}
		if err := builder.Question(question); err != nil {
			return nil, err
		}
		if err := builder.StartAdditionals(); err != nil {
			return nil, err
		}
		if err := builder.OPTResource(optHeader, dnsmessage.OPTResource{}); err != nil {
			return nil, err
		}
		return builder.Finish()
	}()
	if err != nil {
		// the message Pack packed, for its error
		msg := dnsmessage.Message{
			Header:      header,
			Questions:   []dnsmessage.Question{question},
			Additionals: []dnsmessage.Resource{{Header: optHeader, Body: &dnsmessage.OPTResource{}}},
		}
		if _, packErr := msg.Pack(); packErr != nil {
			err = packErr
		}
		return nil, fmt.Errorf("pack query: %w", err)
	}
	return wire, nil
}

// dohUrl with wire as its dns parameter (RFC 8484 §4.1, base64url without
// padding), in one allocation of its exact size: the encoding is written to
// a stack buffer first.
func dohQueryUrl(dohUrl string, wire []byte) string {
	// a query's wire is at most 283 bytes (dohQueryWire: a 255-byte name), 378
	// encoded
	var encodedBuffer [512]byte
	var encoded []byte
	if n := base64.RawURLEncoding.EncodedLen(len(wire)); n <= len(encodedBuffer) {
		encoded = encodedBuffer[:n]
	} else {
		encoded = make([]byte, n)
	}
	base64.RawURLEncoding.Encode(encoded, wire)
	const dnsParameter = "?dns="
	var requestUrl strings.Builder
	requestUrl.Grow(len(dohUrl) + len(dnsParameter) + len(encoded))
	requestUrl.WriteString(dohUrl)
	requestUrl.WriteString(dnsParameter)
	requestUrl.Write(encoded)
	return requestUrl.String()
}

// A new header for a client's DoH requests: Accept application/dns-message
// (RFC 8484 §4.1).
func newDohRequestHeader() http.Header {
	return http.Header{"Accept": []string{"application/dns-message"}}
}

// The header of the client's requests, the one it was built with
// (newDohRequestHeader), shared by its requests and never written: net/http
// and HTTP/2 only read a request's header, and the http client clones it for
// a redirect (Client.makeHeadersCopier). A client built without one, a test's,
// builds one for each request.
func (self *dohClient) requestHeader() http.Header {
	if self.header != nil {
		return self.header
	}
	return newDohRequestHeader()
}

// A DoH response body, at most maxByteCount of it, as
// io.ReadAll(io.LimitReader(body, maxByteCount)) reads it, into a
// buffer of the size the response declares (contentLength), with the byte the
// read that finds the end needs: io.ReadAll's first buffer is 512 bytes for an
// answer that is often a tenth of it. A response that declares no length, or
// one past the limit, starts at io.ReadAll's 512 bytes; one longer than it
// declares grows as io.ReadAll grows. The limit's reader is the stack's.
func readDohResponseBody(body io.Reader, contentLength int64, maxByteCount ByteCount) ([]byte, error) {
	limited := io.LimitedReader{R: body, N: maxByteCount}
	size := 512
	if 0 <= contentLength && contentLength < maxByteCount {
		size = int(contentLength) + 1
	}
	data := make([]byte, 0, size)
	for {
		n, err := limited.Read(data[len(data):cap(data)])
		data = data[:len(data)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return data, err
		}
		if len(data) == cap(data) {
			// io.ReadAll's growth
			data = append(data, 0)[:len(data)]
		}
	}
}

// One raw forward's outcome (dohClient.forwardRaw).
type dohForwardResult struct {
	// the raw response wire, nil unless usable
	response []byte
	usable   bool
	// the response is a retained one served stale (DohCache.forward)
	stale bool
	// the fan-out reached its cap (DohSettings.DohRequestCap) unanswered
	capped bool
	// a path's servers were asked and none sent a response, not even one that
	// is no answer: each connect or request failed, or was still out at the end
	unreached bool
	// the DoH url that answered, for a usable response
	server string
	// the response is a fresh one the cache kept (DohCache.cachedForward)
	cached bool
}

// forwardRaw resolves qType for domain across dohUrls (lead servers, then best
// recent performers first) and returns the fastest usable raw response wire
// (NOERROR/NXDOMAIN). It uses the same launch order, load-aware stagger,
// quiet-query admission, hedge and lead reserves, shared HTTP cap, live
// memory target, fan-out cap and stall demotion as parsed A/AAAA queries
// (see queryResult). This is
// important for browsers: Chromium commonly waits for HTTPS before opening an
// origin, so serially waiting for one slow DoH server multiplied its delay
// across an entire parallel first-load fan-out. While the owner requires
// post-quantum the fan-out runs in passes (dohKeyExchangePasses).
//
// dnssecOk makes it ForwardDnssec's: the query's OPT record carries the DO
// bit, "." names the root, and the fastest response dnssecResponseUsable
// accepts wins. Server stats still record whether a response was usable as
// Forward's, so a server that answers without signatures keeps its standing
// for every other query.
func (self *dohClient) forwardRaw(ctx context.Context, dohUrls []string, qType dnsmessage.Type, settings *DohSettings, domain string, dnssecOk bool) dohForwardResult {
	return dohKeyExchangePasses(ctx, self, dohUrls, func(pass *dohKeyExchangePass, servers []string) (dohForwardResult, bool) {
		result := self.forwardRawPass(pass.context(ctx), servers, qType, settings, domain, dnssecOk)
		return result, result.usable
	})
}

// One fan-out of forwardRaw over dohUrls, the servers of one pass, whose key
// exchange ctx carries (dohKeyExchangePass).
func (self *dohClient) forwardRawPass(ctx context.Context, dohUrls []string, qType dnsmessage.Type, settings *DohSettings, domain string, dnssecOk bool) dohForwardResult {
	if len(dohUrls) == 0 || settings.RequestTimeout <= 0 {
		return dohForwardResult{}
	}
	// "." punycodes to itself, which the query's final dot would make an empty
	// label, so ForwardDnssec asks the root as the empty name
	name := ""
	if !dnssecOk || domain != "." {
		var err error
		if name, err = Punycode(domain); err != nil {
			return dohForwardResult{}
		}
	}

	activeQueryCount, endQuery := self.beginQuery()
	defer endQuery()

	limit := newDohFanOutLimit(settings)
	defer limit.stop()
	queryCtx, queryCancel := context.WithTimeout(ctx, limit.timeout)
	defer queryCancel()

	// the servers that failed this question's earlier attempts last (see
	// queryResultPass)
	failedServers := dohFailedServersOf(ctx)
	ordered := failedServers.orderLast(self.launchOrder(dohUrls), self.servers.operator)
	ordered = self.fanOutServers(
		failedServers.candidates(ordered, settings.MaxServersPerQuery),
		settings.MaxServersPerQuery,
	)
	if len(ordered) == 0 {
		return dohForwardResult{}
	}
	waves := dohLaunchWaves(ordered, self.siblings)

	type rawResult struct {
		data   []byte
		usable bool
		// the server sent a response, usable or not
		responded bool
		server    string
	}
	results := make(chan rawResult, len(ordered))

	// A winner cancels both launch admission and every losing HTTP request,
	// with queryCtx. The buffered result channel lets a loser finish without
	// depending on this function remaining on the receive side.
	pathWarm := settings.DohPathWarm != nil && settings.DohPathWarm()
	stagger := dohServerStagger(settings, pathWarm, activeQueryCount)

	// the servers a deadline finds unanswered are stalled (see queryResult)
	stalls := newDohFanOutStalls(len(ordered))

	go HandleError(func() {
		for waveIndex, wave := range waves {
			if 0 < waveIndex && !waitDohLaunchStagger(queryCtx, stagger) {
				return
			}
			primary := pathWarm && waveIndex == 0
			for _, dohUrl := range wave {
				follower := !self.leadDohUrls[dohUrl]
				admission, admitted := self.admitRequest(queryCtx, primary, follower)
				if !admitted {
					return
				}
				stalls.launched(dohUrl)

				go HandleError(func() {
					defer self.releaseRequest(admission)
					var data []byte
					var err error
					if dnssecOk {
						data, err = self.queryWireRawDnssec(queryCtx, dohUrl, qType, name)
					} else {
						data, err = self.queryWireRawDetailed(queryCtx, dohUrl, qType, name)
					}
					// a built-in endpoint's policy-filtered response is no answer: the next
					// server is tried (see dohBuiltInEndpoints); a server the user chose is
					// forwarded as it answers
					filtered := self.servers.guarded(dohUrl) && dnsResponseFiltered(data)
					usable := err == nil && dnsResponseUsable(data) && !filtered
					self.stats.record(dohUrl, usable)
					if !usable && queryCtx.Err() == nil && dohRequestTimedOut(err) {
						// a dial or handshake through a stalled exit (see queryResult)
						self.stats.recordStall(dohUrl)
					}
					if dnssecOk {
						usable = err == nil && dnssecResponseUsable(data, qType, name) && !filtered
					}
					responded := dohServerResponded(err)
					if !usable && responded {
						// before the fan-out's end, as in queryResultPass
						failedServers.add(dohUrl)
					}
					select {
					case results <- rawResult{data: data, usable: usable, responded: responded, server: dohUrl}:
					case <-queryCtx.Done():
					}
				})
			}
		}
	})

	// a server has sent a response, usable or not
	responded := false
	// the result at the fan-out's end with servers still unanswered
	// (see queryResultPass)
	unanswered := func(deadline bool) dohForwardResult {
		if deadline {
			// demoted before the caller can retry
			stalls.record(self.stats)
		}
		// our own cap ended the unanswered fan-out
		return dohForwardResult{capped: limit.capped && ctx.Err() == nil, unreached: !responded}
	}
	for received := 0; received < len(ordered); {
		select {
		case <-queryCtx.Done():
			return unanswered(errors.Is(queryCtx.Err(), context.DeadlineExceeded))
		case <-limit.proven:
			limit.pathProven()
		case <-limit.expired:
			return unanswered(true)
		case result := <-results:
			received += 1
			stalls.completed(result.server)
			if result.usable {
				queryCancel()
				return dohForwardResult{response: result.data, usable: true, server: result.server}
			}
			if result.responded {
				// and is no answer: a usable one has returned
				responded = true
				limit.serverFailed()
			}
		}
	}
	return dohForwardResult{unreached: !responded}
}

// A copy of a DNS message with the ttl of every resource record, in the
// answer, authority and additional sections, replaced by ttl(original). An OPT
// record is left alone: its ttl field carries the extended rcode and flags.
// The message is walked in place, so names, compression and every other byte
// stay as they are. ok is false for a message that does not walk to its end.
func dnsResponseWithTtls(response []byte, ttl func(uint32) uint32) ([]byte, bool) {
	if len(response) < 12 {
		return nil, false
	}
	questionCount := int(binary.BigEndian.Uint16(response[4:6]))
	recordCount := int(binary.BigEndian.Uint16(response[6:8])) +
		int(binary.BigEndian.Uint16(response[8:10])) +
		int(binary.BigEndian.Uint16(response[10:12]))
	out := slices.Clone(response)
	offset := 12
	// advances offset past one name: labels up to a root label or a
	// compression pointer
	skipName := func() bool {
		for offset < len(out) {
			length := int(out[offset])
			switch {
			case length == 0:
				offset += 1
				return true
			case length&0xc0 == 0xc0:
				offset += 2
				return offset <= len(out)
			case length&0xc0 != 0:
				return false
			default:
				offset += 1 + length
			}
		}
		return false
	}
	for range questionCount {
		if !skipName() || len(out) < offset+4 {
			return nil, false
		}
		offset += 4
	}
	for range recordCount {
		if !skipName() || len(out) < offset+10 {
			return nil, false
		}
		recordType := dnsmessage.Type(binary.BigEndian.Uint16(out[offset : offset+2]))
		dataLength := int(binary.BigEndian.Uint16(out[offset+8 : offset+10]))
		if recordType != dnsmessage.TypeOPT {
			binary.BigEndian.PutUint32(out[offset+4:offset+8], ttl(binary.BigEndian.Uint32(out[offset+4:offset+8])))
		}
		offset += 10 + dataLength
		if len(out) < offset {
			return nil, false
		}
	}
	return out, true
}

// How a raw DNS response is cached: positive for a NOERROR with answer
// records, with the least ttl among them; otherwise (NXDOMAIN, or NODATA) a
// miss. ok is false for one that does not parse, for one that is neither a
// NOERROR nor an NXDOMAIN, and for a truncated NOERROR: the client asks again
// over TCP for what was cut off, and the cache would give it the same again.
func dnsResponseCacheTtl(response []byte) (minTtl uint32, positive bool, ok bool) {
	var p dnsmessage.Parser
	header, err := p.Start(response)
	if err != nil {
		return 0, false, false
	}
	switch header.RCode {
	case dnsmessage.RCodeSuccess:
		if header.Truncated {
			return 0, false, false
		}
	case dnsmessage.RCodeNameError:
		// a miss, whatever chain it carries
		return 0, false, true
	default:
		return 0, false, false
	}
	if err := p.SkipAllQuestions(); err != nil {
		return 0, false, false
	}
	for {
		h, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			return minTtl, positive, true
		}
		if err != nil {
			return 0, false, false
		}
		if !positive || h.TTL < minTtl {
			minTtl = h.TTL
		}
		positive = true
		if err := p.SkipAnswer(); err != nil {
			return 0, false, false
		}
	}
}

// Whether a raw DNS response that answers its question (dohResponseAnswers) is worth
// forwarding: a NOERROR (records or NODATA) or NXDOMAIN. A SERVFAIL/REFUSED/other is not (the
// caller tries the next server). A response from a built-in endpoint must also not be
// policy-filtered (dnsResponseFiltered); forwardRaw checks that per endpoint.
func dnsResponseUsable(response []byte) bool {
	if len(response) < 12 {
		return false
	}
	// header flags are bytes 2-3; RCODE is the low 4 bits of byte 3
	switch response[3] & 0x0f {
	case 0, 3: // NOERROR, NXDOMAIN
		return true
	default:
		return false
	}
}

// dnssecResponseUsable reports whether a raw response answers ForwardDnssec's
// query for (qType, name), name being the punycoded question without its
// final dot and empty for the root. The whole message must parse, so a
// response cut at the read cap fails. It must be a response, not truncated,
// to that one question (the name compared without regard to ASCII case), and
// carry exactly one OPT record (RFC 6891 §6.1.1) whose DO bit is set (RFC
// 3225 §3), with an extended RCODE (RFC 6891 §6.1.3) of NOERROR or NXDOMAIN.
// It checks no signature: the caller validates the answer.
func dnssecResponseUsable(response []byte, qType dnsmessage.Type, name string) bool {
	var parser dnsmessage.Parser
	header, err := parser.Start(response)
	if err != nil || !header.Response || header.Truncated {
		return false
	}
	questions, err := parser.AllQuestions()
	if err != nil || len(questions) != 1 {
		return false
	}
	question := questions[0]
	if question.Type != qType || question.Class != dnsmessage.ClassINET {
		return false
	}
	questionName := question.Name.String()
	wantName := name + "."
	if len(questionName) != len(wantName) {
		return false
	}
	for i := range len(wantName) {
		// ASCII case only: a fold such as unicode's would match bytes the
		// question never held
		questionByte, wantByte := questionName[i], wantName[i]
		if 'A' <= questionByte && questionByte <= 'Z' {
			questionByte += 'a' - 'A'
		}
		if 'A' <= wantByte && wantByte <= 'Z' {
			wantByte += 'a' - 'A'
		}
		if questionByte != wantByte {
			return false
		}
	}
	if err := parser.SkipAllAnswers(); err != nil {
		return false
	}
	if err := parser.SkipAllAuthorities(); err != nil {
		return false
	}
	optCount := 0
	var opt dnsmessage.ResourceHeader
	for {
		additional, err := parser.AdditionalHeader()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		if err != nil {
			return false
		}
		if additional.Type == dnsmessage.TypeOPT {
			optCount += 1
			opt = additional
		}
		if err := parser.SkipAdditional(); err != nil {
			return false
		}
	}
	if optCount != 1 || !opt.DNSSECAllowed() {
		return false
	}
	switch opt.ExtendedRCode(header.RCode) {
	case dnsmessage.RCodeSuccess, dnsmessage.RCodeNameError:
		return true
	default:
		return false
	}
}

// Whether a raw DNS response is policy-filtered: it carries a policy extended dns error
// (dnsPolicyEdeCode) under any RCODE, or it is a NOERROR whose A and AAAA answers are all
// 0.0.0.0 or ::. A body that does not parse past the header reads as not filtered: the guard
// only refuses what it can read as filtered.
func dnsResponseFiltered(response []byte) bool {
	var p dnsmessage.Parser
	header, err := p.Start(response)
	if err != nil {
		return false
	}
	if err := p.SkipAllQuestions(); err != nil {
		return false
	}
	unspecified := false
	specified := false
	for {
		ah, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		if err != nil {
			return false
		}
		var ip netip.Addr
		switch ah.Type {
		case dnsmessage.TypeA:
			r, err := p.AResource()
			if err != nil {
				return false
			}
			ip = netip.AddrFrom4(r.A)
		case dnsmessage.TypeAAAA:
			r, err := p.AAAAResource()
			if err != nil {
				return false
			}
			ip = netip.AddrFrom16(r.AAAA)
		default:
			if err := p.SkipAnswer(); err != nil {
				return false
			}
			continue
		}
		if ip.IsUnspecified() {
			unspecified = true
		} else {
			specified = true
		}
	}
	if dnsResponsePolicyEde(&p) {
		return true
	}
	return header.RCode == dnsmessage.RCodeSuccess && unspecified && !specified
}

// The extended dns error option code (RFC 8914 §2).
const dnsEdeOptionCode = 15

// The UDP payload size the OPT record of every DoH query advertises, the dns
// flag day 2020 value. Over DoH it is informational.
const dohEdnsUdpPayloadSize = 1232

// Whether an extended dns error INFO-CODE (RFC 8914 §4) marks a response as a
// resolver's policy decision rather than an answer: 4 Forged Answer, 15
// Blocked, 16 Censored, 17 Filtered, 18 Prohibited. Every other code, such as
// 6, 7 and 9 (DNSSEC), 21 (Not Supported) and 29 (Synthesized), arrives on
// genuine answers and is ignored.
func dnsPolicyEdeCode(infoCode uint16) bool {
	switch infoCode {
	case 4, 15, 16, 17, 18:
		return true
	default:
		return false
	}
}

// Whether an extended dns error INFO-CODE marks a filtering resolver's block,
// for the count of block answers (ADBLOCK3RD B9): 15 Blocked, 16
// Censored, 17 Filtered. 4 (Forged Answer) and 18 (Prohibited) are policy codes
// to the guard (dnsPolicyEdeCode) but not the block of a filter the user chose.
func dnsBlockEdeCode(infoCode uint16) bool {
	switch infoCode {
	case 15, 16, 17:
		return true
	default:
		return false
	}
}

// Reads the rest of a response whose answer section p has consumed: skips the
// authority section and reports whether an OPT record in the additional
// section carries a policy extended dns error (dnsPolicyEdeCode). Quad9 sends
// one even to a query without OPT. A response without OPT, or a tail that does
// not parse, has none.
func dnsResponsePolicyEde(p *dnsmessage.Parser) bool {
	return slices.ContainsFunc(dnsResponseEdeCodes(p), dnsPolicyEdeCode)
}

// Reads the rest of a response whose answer section p has consumed: skips the
// authority section and returns the extended dns error INFO-CODEs (RFC 8914)
// of the OPT records in the additional section, in order. A response without
// OPT has none; a tail that stops parsing yields the codes read before it.
func dnsResponseEdeCodes(p *dnsmessage.Parser) []uint16 {
	if err := p.SkipAllAuthorities(); err != nil {
		return nil
	}
	var codes []uint16
	for {
		h, err := p.AdditionalHeader()
		if err != nil {
			// dnsmessage.ErrSectionDone, or a malformed tail
			return codes
		}
		if h.Type != dnsmessage.TypeOPT {
			if err := p.SkipAdditional(); err != nil {
				return codes
			}
			continue
		}
		opt, err := p.OPTResource()
		if err != nil {
			return codes
		}
		for _, option := range opt.Options {
			if option.Code == dnsEdeOptionCode && 2 <= len(option.Data) {
				codes = append(codes, binary.BigEndian.Uint16(option.Data[:2]))
			}
		}
	}
}

// Whether a raw DNS response is a recognizable block answer (ADBLOCK3RD
// B9): a NOERROR whose A and AAAA answers are all 0.0.0.0 or :: (one
// at least), or an NXDOMAIN carrying an extended dns error of 15, 16 or 17
// (dnsBlockEdeCode). A plain NXDOMAIN, a REFUSED or a SERVFAIL is not, and a
// body that does not parse is not.
func dnsResponseBlockAnswer(response []byte) bool {
	var p dnsmessage.Parser
	header, err := p.Start(response)
	if err != nil {
		return false
	}
	if err := p.SkipAllQuestions(); err != nil {
		return false
	}
	unspecified := false
	specified := false
	for {
		ah, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		if err != nil {
			return false
		}
		var ip netip.Addr
		switch ah.Type {
		case dnsmessage.TypeA:
			r, err := p.AResource()
			if err != nil {
				return false
			}
			ip = netip.AddrFrom4(r.A)
		case dnsmessage.TypeAAAA:
			r, err := p.AAAAResource()
			if err != nil {
				return false
			}
			ip = netip.AddrFrom16(r.AAAA)
		default:
			if err := p.SkipAnswer(); err != nil {
				return false
			}
			continue
		}
		if ip.IsUnspecified() {
			unspecified = true
		} else {
			specified = true
		}
	}
	switch header.RCode {
	case dnsmessage.RCodeSuccess:
		return unspecified && !specified
	case dnsmessage.RCodeNameError:
		return slices.ContainsFunc(dnsResponseEdeCodes(&p), dnsBlockEdeCode)
	default:
		return false
	}
}

// A DoH url as it may appear in a log, an error or a feedback upload: the
// scheme and the host (with its port), never the user info, path, query or
// fragment, so a personal configuration id in the path (ADBLOCK3RD D1, B7)
// never leaves the device. A url that does not parse as one with a host is
// replaced by a fixed placeholder rather than echoed.
func DohUrlForLog(dohUrl string) string {
	u, err := url.Parse(strings.TrimSpace(dohUrl))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<doh url>"
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host
}

// A DoH url as an endpoint key: lower case scheme, the host (an ip in its
// canonical form), the port unless it is 443, and the path without trailing
// slashes. Two spellings of one endpoint get one key.
func dohEndpointKey(dohUrl string) string {
	u, err := url.Parse(strings.TrimSpace(dohUrl))
	if err != nil || u.Host == "" {
		return strings.TrimSpace(dohUrl)
	}
	host := strings.ToLower(u.Hostname())
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.Unmap().String()
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && port != "443" {
		host = host + ":" + port
	}
	return strings.ToLower(u.Scheme) + "://" + host + strings.TrimRight(u.Path, "/")
}

// The DoH endpoints connect ships, by endpoint key (dohEndpointKey): the default
// remote and local DoH lists and the regional bootstrap DoH presets of every
// country. The policy-filter guard (dohGuardedResult) applies to their
// responses only, and the post quantum hold (DohSettings.PostQuantumRequired)
// to their connections only. It exists so that filtering or censorship by URnetwork's own
// defaults never wins the race or is cached, and it never overrides filtering a
// user chose: a server the user added, or a filtering preset, is answered as it
// answers, 0.0.0.0 sink answers and extended-error nxdomains included. A user
// who names a built-in endpoint in their own list (1.1.1.1, say) gets the guard
// for that endpoint, because it is the same endpoint. Quad9's filtering
// 9.9.9.9 is not built-in (the default is its unfiltered 9.9.9.10), so a user
// who names it gets its blocks.
//
// Plain dns servers have no guard: their lookups go through net.Resolver, which
// shows neither the extended error nor which server answered.
var dohBuiltInEndpoints = sync.OnceValue(func() map[string]bool {
	endpoints := map[string]bool{}
	resolver := DefaultDnsResolverSettings()
	for _, dohUrl := range slices.Concat(
		resolver.RemoteDohUrlsIpv4, resolver.RemoteDohUrlsIpv6,
		resolver.LocalDohUrlsIpv4, resolver.LocalDohUrlsIpv6,
	) {
		endpoints[dohEndpointKey(dohUrl)] = true
	}
	for _, server := range regionalControlDohServers {
		for _, dohUrl := range []string{server.DohUrlIpv4, server.DohUrlIpv6} {
			if dohUrl != "" {
				endpoints[dohEndpointKey(dohUrl)] = true
			}
		}
	}
	return endpoints
})

// Whether a DoH url is a built-in endpoint, whose responses the policy-filter
// guard applies to (see dohBuiltInEndpoints).
func dohEndpointGuarded(dohUrl string) bool {
	return dohEndpointBuiltIn(dohUrl)
}

// Whether a DoH url is a built-in endpoint (dohBuiltInEndpoints): one connect
// ships, rather than one a user or a preset they picked named.
func dohEndpointBuiltIn(dohUrl string) bool {
	return dohBuiltInEndpoints()[dohEndpointKey(dohUrl)]
}

// The policy-filter guard, for one built-in endpoint's parsed response (see
// dohBuiltInEndpoints): a policy-filtered response (parseDohWire) becomes that
// endpoint failing, neither an answer nor a Miss, so it never ends the race,
// never earns its endpoint success credit, and can never merge into an
// authoritative miss and be cached for MissExpiration; when every endpoint
// failed or was filtered the lookup is a SERVFAIL, with serve-stale. A 0.0.0.0
// or :: beside real addresses is dropped and the real addresses kept. It
// decides which redundant upstream to believe and what to cache, and only ever
// turns a policy answer into no answer from that endpoint (RFC 8914 §6).
func dohGuardedResult(result *dohQueryResult) *dohQueryResult {
	if result.Filtered {
		return &dohQueryResult{AddrTtls: map[netip.Addr]int{}, Filtered: true, Server: result.Server}
	}
	for addr := range result.AddrTtls {
		if addr.IsUnspecified() {
			delete(result.AddrTtls, addr)
		}
	}
	return result
}

// Parses an RFC 8484 wire-format DNS response, extracting the A or AAAA answers matching qType,
// or the TXT values. NXDOMAIN, and a NOERROR with no matching answer, is a Miss; any other RCODE
// is a failure (empty, not a Miss), and so is a truncated NOERROR with no matching answer: what
// was cut off says what the name has.
//
// It also classifies the response: Filtered is set when the response carries a policy extended
// dns error under any RCODE (dnsPolicyEdeCode: a Quad9 malware block, a country withdrawal), or is
// a NOERROR whose matching answers are all 0.0.0.0 or :: (a sink answer, which some filters send
// with no extended error). Blocked is set on an NXDOMAIN whose extended dns error is a block's
// (dnsBlockEdeCode). The result is otherwise as the server answered, sink addresses
// included: the caller applies the guard (dohGuardedResult) to a built-in endpoint's response
// only.
func parseDohWire(data []byte, qType dnsmessage.Type) *dohQueryResult {
	result := newDohQueryResult()

	var p dnsmessage.Parser
	header, err := p.Start(data)
	if err != nil {
		return result
	}
	switch header.RCode {
	case dnsmessage.RCodeSuccess, dnsmessage.RCodeNameError:
	default:
		return result
	}
	nxdomain := header.RCode == dnsmessage.RCodeNameError
	// for every way out below: the message may end inside a record
	result.Truncated = header.Truncated
	// an nxdomain is a Miss whatever its sections hold; a section that does
	// not parse ends the read before any extended error
	nxdomainResult := func(filtered bool, blocked bool) *dohQueryResult {
		return &dohQueryResult{AddrTtls: map[netip.Addr]int{}, Miss: true, Filtered: filtered, Blocked: blocked}
	}
	if err := p.SkipAllQuestions(); err != nil {
		if nxdomain {
			return nxdomainResult(false, false)
		}
		return result
	}
	unspecified := false
	specified := false
	for {
		ah, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		if err != nil {
			if nxdomain {
				return nxdomainResult(false, false)
			}
			return result
		}
		switch {
		case ah.Type == dnsmessage.TypeA && qType == dnsmessage.TypeA:
			r, err := p.AResource()
			if err != nil {
				if nxdomain {
					return nxdomainResult(false, false)
				}
				return result
			}
			ip := netip.AddrFrom4(r.A)
			if ip.IsUnspecified() {
				unspecified = true
			} else {
				specified = true
			}
			result.AddrTtls[ip] = max(result.AddrTtls[ip], int(ah.TTL))
		case ah.Type == dnsmessage.TypeAAAA && qType == dnsmessage.TypeAAAA:
			r, err := p.AAAAResource()
			if err != nil {
				if nxdomain {
					return nxdomainResult(false, false)
				}
				return result
			}
			ip := netip.AddrFrom16(r.AAAA)
			if ip.IsUnspecified() {
				unspecified = true
			} else {
				specified = true
			}
			result.AddrTtls[ip] = max(result.AddrTtls[ip], int(ah.TTL))
		case ah.Type == dnsmessage.TypeTXT && qType == dnsmessage.TypeTXT:
			r, err := p.TXTResource()
			if err != nil {
				if nxdomain {
					return nxdomainResult(false, false)
				}
				return result
			}
			// one record is a sequence of character strings that together
			// form one value; a value long enough to need splitting -- a
			// base64 signed record is -- arrives as several
			txt := strings.Join(r.TXT, "")
			if txt != "" && !slices.Contains(result.Txts, txt) {
				result.Txts = append(result.Txts, txt)
			}
		default:
			if err := p.SkipAnswer(); err != nil {
				if nxdomain {
					return nxdomainResult(false, false)
				}
				return result
			}
		}
	}
	edeCodes := dnsResponseEdeCodes(&p)
	policyEde := slices.ContainsFunc(edeCodes, dnsPolicyEdeCode)
	if nxdomain {
		return nxdomainResult(policyEde, slices.ContainsFunc(edeCodes, dnsBlockEdeCode))
	}
	result.Filtered = policyEde || (unspecified && !specified && len(result.Txts) == 0)
	if len(result.AddrTtls) == 0 && len(result.Txts) == 0 {
		result.Miss = !header.Truncated
	}
	return result
}

// serverStats tracks each DoH server's recent successful resolutions in per-window token buckets — a
// current and a previous bucket per DohSettings.ServerWindows span — and scores a server by summing the
// trailing-window estimates, so the fan-out order favors servers that have resolved most recently
// and most often. A server whose request stalled (recordStall) is ordered after the others until
// stallDemotion passes or it answers again. All methods are safe for concurrent use and safe to
// call on a nil *serverStats (a no-op / uniform-random order).
type serverStats struct {
	// the settings' ServerWindows, ServerWeightFloor and ServerSeedMaxScore, fixed at construction
	windows      []time.Duration
	weightFloor  float64
	seedMaxScore float64

	lock  sync.Mutex
	byUrl map[string]*serverStat
	// the last stall of each server still demoted, by url (recordStall).
	// Guarded by lock.
	stallTimes map[string]time.Time
	// how long a stall demotes its server (DohSettings.DohServerStallDemotion);
	// zero or negative never demotes
	stallDemotion time.Duration
	// the last refusal of each server for a plain key exchange still held
	// off, by url (recordPlain). Guarded by lock.
	plainTimes map[string]time.Time
	// how long such a refusal leaves its server out of the fan-outs while
	// post-quantum is required (DohSettings.DohServerPlainHoldoff); zero or
	// negative never leaves it out
	plainHoldoff time.Duration
	// Stands in for the uniform draw in [0, 1) of each server's key in the
	// weighted order (orderAt), by url, so a test can force an order. nil
	// draws from math/rand. Guarded by lock.
	draw func(dohUrl string) float64
}

func newServerStats(settings *DohSettings) *serverStats {
	return &serverStats{
		windows:      slices.Clone(settings.ServerWindows),
		weightFloor:  settings.ServerWeightFloor,
		seedMaxScore: settings.ServerSeedMaxScore,
		byUrl:        map[string]*serverStat{},
		stallTimes:   map[string]time.Time{},
		plainTimes:   map[string]time.Time{},
	}
}

// serverStat holds one tokenBucket per DohSettings.ServerWindows span (parallel index), counting the
// server's successful resolutions.
type serverStat struct {
	windows []tokenBucket
}

// tokenBucket is a sliding-window-counter approximation over a fixed span: current counts events in
// the current interval [epoch*span, (epoch+1)*span) and previous the interval before it. The
// trailing-window estimate prorates previous by how much of it still falls within the last span.
type tokenBucket struct {
	epoch    int64
	current  float64
	previous float64
}

// roll advances the bucket to the interval containing now: a single-interval step shifts
// current->previous; a longer gap clears both (the events fell out of the trailing window).
func (self *tokenBucket) roll(span time.Duration, now time.Time) {
	epoch := now.UnixNano() / int64(span)
	switch {
	case epoch == self.epoch:
	case epoch == self.epoch+1:
		self.previous = self.current
		self.current = 0
	default:
		self.previous = 0
		self.current = 0
	}
	self.epoch = epoch
}

func (self *tokenBucket) add(span time.Duration, now time.Time, n float64) {
	self.roll(span, now)
	self.current += n
}

// estimate returns the prorated event count over the trailing span ending at now.
func (self *tokenBucket) estimate(span time.Duration, now time.Time) float64 {
	self.roll(span, now)
	elapsed := now.UnixNano() - self.epoch*int64(span)
	frac := float64(int64(span)-elapsed) / float64(span)
	return self.current + self.previous*frac
}

// record credits a server with a successful resolution (ok == it returned records or an
// authoritative no-record answer); failures earn nothing and simply let the buckets decay.
func (self *serverStats) record(url string, ok bool) {
	self.recordAt(url, ok, time.Now())
}

func (self *serverStats) recordAt(url string, ok bool, now time.Time) {
	if self == nil || !ok {
		return
	}
	self.lock.Lock()
	defer self.lock.Unlock()

	// an answer ends a stall demotion: the server's path works again
	delete(self.stallTimes, url)
	st := self.byUrl[url]
	if st == nil {
		st = &serverStat{windows: make([]tokenBucket, len(self.windows))}
		self.byUrl[url] = st
	}
	for k, span := range self.windows {
		st.windows[k].add(span, now, 1)
	}
}

// recordStall demotes a server whose request ended unanswered at a deadline
// (see DohSettings.DohServerStallDemotion) until the demotion passes or the
// server answers again.
func (self *serverStats) recordStall(url string) {
	self.recordStallAt(url, time.Now())
}

func (self *serverStats) recordStallAt(url string, now time.Time) {
	if self == nil || self.stallDemotion <= 0 {
		return
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	if self.stallTimes == nil {
		self.stallTimes = map[string]time.Time{}
	}
	self.stallTimes[url] = now
	// bounded by the configured servers, but drop the expired anyway
	for stalledUrl, stallTime := range self.stallTimes {
		if self.stallDemotion <= now.Sub(stallTime) {
			delete(self.stallTimes, stalledUrl)
		}
	}
}

// Whether a server is demoted by a recent stall (recordStall).
func (self *serverStats) stalled(url string, now time.Time) bool {
	if self == nil {
		return false
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	return self.stalledLocked(url, now)
}

func (self *serverStats) stalledLocked(url string, now time.Time) bool {
	stallTime, ok := self.stallTimes[url]
	return ok && now.Sub(stallTime) < self.stallDemotion
}

// recordPlain leaves a server whose connection was refused for a plain key
// exchange out of the fan-outs while post-quantum is required, for
// plainHoldoff (DohSettings.DohServerPlainHoldoff). An answer does not end
// it: only a connection held to the hybrid proves the server has one, and no
// such connection is made to it meanwhile.
func (self *serverStats) recordPlain(url string) {
	self.recordPlainAt(url, time.Now())
}

func (self *serverStats) recordPlainAt(url string, now time.Time) {
	if self == nil || self.plainHoldoff <= 0 {
		return
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	if self.plainTimes == nil {
		self.plainTimes = map[string]time.Time{}
	}
	self.plainTimes[url] = now
	// bounded by the configured servers, but drop the expired anyway
	for plainUrl, plainTime := range self.plainTimes {
		if self.plainHoldoff <= now.Sub(plainTime) {
			delete(self.plainTimes, plainUrl)
		}
	}
}

// The servers of urls, in order, that no refusal for a plain key exchange
// holds off now (recordPlain). A nil *serverStats holds none off.
func (self *serverStats) withoutPlain(urls []string, now time.Time) []string {
	if self == nil {
		return urls
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	if len(self.plainTimes) == 0 {
		return urls
	}
	kept := make([]string, 0, len(urls))
	for _, url := range urls {
		plainTime, ok := self.plainTimes[url]
		if !ok || self.plainHoldoff <= now.Sub(plainTime) {
			kept = append(kept, url)
		}
	}
	return kept
}

// seed pre-loads each server's windows with a persisted score (clamped to the seed max score),
// spread evenly across the windows so the summed score matches and decays on the normal
// trailing-window schedule. Used at construction to carry the fan-out ordering across a
// restart; live results then dominate as they accrue.
func (self *serverStats) seed(scores map[string]float64) {
	if self == nil || len(scores) == 0 {
		return
	}
	now := time.Now()
	self.lock.Lock()
	defer self.lock.Unlock()
	for url, score := range scores {
		score = min(score, self.seedMaxScore)
		if score <= 0 {
			continue
		}
		st := self.byUrl[url]
		if st == nil {
			st = &serverStat{windows: make([]tokenBucket, len(self.windows))}
			self.byUrl[url] = st
		}
		for k, span := range self.windows {
			st.windows[k].add(span, now, score/float64(len(self.windows)))
		}
	}
}

// scores returns each known server's current summed trailing-window success estimate (the
// fan-out order weights), for the owner to persist and pass back as ServerStatsSeed on the
// next construction. Zero-score servers are omitted.
func (self *serverStats) scores() map[string]float64 {
	if self == nil {
		return nil
	}
	now := time.Now()
	self.lock.Lock()
	defer self.lock.Unlock()
	scores := map[string]float64{}
	for url := range self.byUrl {
		if score := self.scoreLocked(url, now); 0 < score {
			scores[url] = score
		}
	}
	return scores
}

// scoreLocked sums a server's trailing-window success estimates; an untried server scores 0.
func (self *serverStats) scoreLocked(url string, now time.Time) float64 {
	st := self.byUrl[url]
	if st == nil {
		return 0
	}
	var score float64
	for k, span := range self.windows {
		score += st.windows[k].estimate(span, now)
	}
	return score
}

// order returns urls in a weighted-random permutation: a server's weight is its summed recent
// success score plus an exploration floor. Uses the Efraimidis–Spirakis weighted-permutation method
// (key = u^(1/w); higher weight -> earlier). The servers a recent stall demotes (recordStall) follow
// the others, each part in that order. A nil *serverStats yields a uniform-random shuffle.
func (self *serverStats) order(urls []string) []string {
	return self.orderAt(urls, time.Now())
}

func (self *serverStats) orderAt(urls []string, now time.Time) []string {
	ordered := append([]string{}, urls...)
	if len(ordered) <= 1 {
		return ordered
	}
	if self == nil {
		mathrand.Shuffle(len(ordered), func(i, j int) {
			ordered[i], ordered[j] = ordered[j], ordered[i]
		})
		return ordered
	}

	type weighted struct {
		url     string
		key     float64
		stalled bool
	}
	// a fan-out's few servers sort on the stack
	var weightedBuffer [16]weighted
	var ws []weighted
	if len(ordered) <= len(weightedBuffer) {
		ws = weightedBuffer[:len(ordered)]
	} else {
		ws = make([]weighted, len(ordered))
	}
	self.lock.Lock()
	for i, url := range ordered {
		weight := self.weightFloor + self.scoreLocked(url, now)
		var u float64
		if self.draw != nil {
			u = self.draw(url)
		} else {
			u = mathrand.Float64()
		}
		if u <= 0 {
			u = math.SmallestNonzeroFloat64
		}
		ws[i] = weighted{url: url, key: math.Pow(u, 1/weight), stalled: self.stalledLocked(url, now)}
	}
	self.lock.Unlock()

	// sort.Slice's order (the same pattern-defeating quicksort, compared the
	// same way), without its reflection swapper
	slices.SortFunc(ws, func(a weighted, b weighted) int {
		switch {
		case a.stalled != b.stalled:
			if !a.stalled {
				return -1
			}
			return 1
		case a.key > b.key:
			return -1
		case b.key > a.key:
			return 1
		}
		return 0
	})
	for i := range ws {
		ordered[i] = ws[i].url
	}
	return ordered
}

type DohKey struct {
	RecordType string
	Domain     string
}

func NewDohKey(recordType string, domain string) DohKey {
	return DohKey{
		RecordType: strings.ToUpper(recordType),
		Domain:     strings.ToLower(domain),
	}
}

type DohResult struct {
	Time            time.Time
	AddrExpirations map[netip.Addr]time.Time
	Miss            bool
	// When positive and shorter than the cache's MissExpiration, how long
	// this miss stays valid: a lone miss (see DohSettings.LoneMissExpiration).
	// Zero keeps the cache's.
	MissExpiration time.Duration
	// The miss was a filtering block (dohQueryResult.Blocked), so a cache hit
	// still counts as a block answer delivered.
	Blocked bool
	// This answer had its one resolution ahead of its end
	// (DohCache.takeRefreshLocked), or gets none (follow). Guarded by the
	// cache's stateLock.
	refreshTaken bool
	// The addresses that were in use before this answer (follow), which a dial
	// tries before the others (firstAddrs). Set before the answer is cached and
	// not changed after.
	kept []netip.Addr
	// The addresses whose last connect failed, or was overtaken by one that
	// began later (DohCache.dialed). Noted only with a RefreshAheadFraction.
	// Guarded by the cache's stateLock.
	failed []netip.Addr
	// A raw response entry (DohCache.storeForward): the response wire as it
	// arrived at Time. nil for an address entry. A raw miss (NXDOMAIN, or
	// NODATA with no answer record) keeps its response and is Valid as an
	// address miss is.
	Response []byte
	// When a raw response with answers stops being fresh: Time plus its
	// least answer ttl, floored by the cache's MinCacheTtl.
	Expiration time.Time
	// The bytes the cache charged to its owner's dns memory target for this
	// answer while it keeps it (DohCache.storeLocked); 0 for an answer it
	// keeps uncharged or no longer keeps. Guarded by the cache's stateLock.
	cacheChargeByteCount ByteCount
}

// Whether the answer is still fresh at now. The lifetime its server gave it runs
// on while the host sleeps, so it is over once either of the host's clocks has
// passed it.
func (self *DohResult) Valid(now time.Time, missExpiration time.Duration) bool {
	if self.Response != nil && !self.Miss {
		return !hostPast(now, self.Expiration)
	}
	if len(self.AddrExpirations) == 0 {
		if 0 < self.MissExpiration && self.MissExpiration < missExpiration {
			missExpiration = self.MissExpiration
		}
		return self.Miss && !hostPast(now, self.Time.Add(missExpiration))
	}
	for _, expireTime := range self.AddrExpirations {
		if hostPast(now, expireTime) {
			return false
		}
	}
	return true
}

// staleUsable reports whether an entry that is no longer Valid may still be served as a stale
// answer under bound, DohSettings.StaleServeBound (RFC 8767): it holds addresses, and less than the bound has
// passed since the answer's last moment of freshness (its latest address expiration — the
// point the whole record set stopped being fresh, so the served data is never older than
// bound past what its TTL promised). A miss entry (authoritative NXDOMAIN/NODATA) is never
// stale-servable: converting a resolution failure into a stale "does not exist" would deny a
// name the resolver never re-confirmed absent, the harmful direction — RFC 8767's use case is
// keeping known-good addresses reachable, and an expired miss carries none. A raw response with
// answers is stale-usable on the same bound past its Expiration.
func (self *DohResult) staleUsable(now time.Time, bound time.Duration) bool {
	if self.Response != nil {
		return !self.Miss && hostBefore(now, self.Expiration.Add(bound))
	}
	if len(self.AddrExpirations) == 0 {
		return false
	}
	var latest time.Time
	for _, expireTime := range self.AddrExpirations {
		if latest.Before(expireTime) {
			latest = expireTime
		}
	}
	return hostBefore(now, latest.Add(bound))
}

func (self *DohResult) Addrs() []netip.Addr {
	ips := []netip.Addr{}
	for ip := range self.AddrExpirations {
		ips = append(ips, ip)
	}
	return ips
}

// The whole seconds the entry's addresses stay valid at now: the least
// remaining lifetime of its record set (Valid needs every address), 0 when it
// has none or has expired.
func (self *DohResult) remainingTtl(now time.Time) uint32 {
	var earliest time.Time
	for _, expireTime := range self.AddrExpirations {
		if earliest.IsZero() || expireTime.Before(earliest) {
			earliest = expireTime
		}
	}
	if earliest.IsZero() {
		return 0
	}
	// the shorter of what the host's two clocks leave (Valid)
	return dohTtlSeconds(min(earliest.Sub(now), earliest.Round(0).Sub(now.Round(0))))
}

func Punycode(domain string) (string, error) {
	name := strings.TrimSpace(domain)
	return punycodeProfile.ToASCII(name)
}

// The profile Punycode maps with, built once: a profile holds its options
// alone and is safe for concurrent use, and building one for each name was
// five allocations of each lookup and forward.
var punycodeProfile = idna.New(
	idna.MapForLookup(),
	idna.Transitional(true),
	idna.StrictDomainName(false),
)

// Logs a stale serve. The domain is a site the person looked up, so it is named
// only at V(1): a device's log at the default level names no looked-up domain
// (owner, 2026-12-08: "Mask them everywhere"). loggerOrDefault: nil-safe against
// a literally-constructed cache (NewDohCache always sets log, but a panic in
// the DNS fallback path is never acceptable).
func logStaleServe(log Logger, recordType string, domain string, detail string) {
	log = loggerOrDefault(log)
	if log.V(1).Enabled() {
		log.Infof("[doh]serve stale %s %s (%s)\n", recordType, domain, detail)
	} else {
		log.Infof("[doh]serve stale %s (%s)\n", recordType, detail)
	}
}

// Counts a plain DNS lookup's charge (DohSettings.DnsLookupReserveByteCount) in the dns
// memory target, unless ctx has ended: small work, never refused or waited
// for (owner 2026-12-19: count all, limit the big). True when it counted;
// the caller gives it back when the lookup returns.
func chargeDnsLookup(ctx context.Context, memoryTarget *MemoryTarget, byteCount ByteCount) bool {
	if ctx.Err() != nil {
		return false
	}
	memoryTarget.Charge(byteCount)
	return true
}
