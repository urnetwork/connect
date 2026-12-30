package connect

// UpgradeMux is the concrete IpMux that intercepts local DNS (UDP/TCP 53) — resolving it over DoH
// that egresses the tunnel and recording the IP→hostname reverse index for ServerName path
// affinity — and applies the HTTP (TCP/80) policy: pass through to the egress, or drop. It
// also refuses DoT (TCP/853) toward its own DNS stand-in, where nothing listens. It wraps the
// remote UserNat (the exit path) and is held by the SDK device.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/connect/protocol"
)

// HttpUpgradeMode selects how intercepted plaintext HTTP (TCP/80) is handled: passed through to
// the egress unchanged, or dropped. String-valued so it is readable in configs and logs; an
// empty/unrecognized value is treated as Unencrypted (pass-through).
type HttpUpgradeMode string

const (
	// HttpUpgradeUnencrypted passes the HTTP request through to the egress unchanged.
	HttpUpgradeUnencrypted HttpUpgradeMode = "unencrypted"
	// HttpUpgradeBlock drops the request.
	HttpUpgradeBlock HttpUpgradeMode = "block"
)

// HttpUpgradeSettings configures HTTP handling.
type HttpUpgradeSettings struct {
	// Mode is HttpUpgradeUnencrypted (pass plaintext HTTP/80 through to the egress) or
	// HttpUpgradeBlock (drop it). Empty is treated as Unencrypted.
	Mode HttpUpgradeMode
}

func DefaultHttpUpgradeSettings() *HttpUpgradeSettings {
	return &HttpUpgradeSettings{Mode: HttpUpgradeUnencrypted}
}

// DnsUpgradeSettings configures how the mux intercepts and resolves DNS (UDP/TCP 53),
// symmetric with HttpUpgradeSettings.
type DnsUpgradeSettings struct {
	// Resolver is how intercepted queries are resolved (DoH etc.). nil disables DNS
	// interception entirely (queries pass through to the egress).
	Resolver *DnsResolverSettings
	// ResolveTimeout is the single timeout for resolving an intercepted query: it bounds the
	// tunnel-DoH retry loop (the per-query context, the flight's budget) and the underlying DoH
	// request alike — the tun's DoH request timeout is derived from it, so they don't diverge.
	// Sized to cover a slow first connect while a tunnel is still establishing. While the tunnel
	// DoH is warm one attempt is capped far below it (WarmAttemptTimeout). 0 means no bound (rely
	// on the resolver's own timeout).
	ResolveTimeout time.Duration
	// The cap on one tunnel DoH attempt of a flight while the tunnel DoH is
	// warm. Warm means a tunnel DoH answer arrived on the current resolver
	// generation within WarmLease, and fewer than ColdFailureCount
	// resolutions have failed in a row since (see tunnelDohCold); a network
	// change or a settings swap starts a new generation, cold. A warm path
	// answers in well under a second, so an attempt still unanswered at the
	// cap waits on a stalled exit or connection: the attempt ends, the servers
	// it waited on are demoted (DohSettings.DohServerStallDemotion), and the
	// flight retries at once through the others, until ResolveTimeout ends
	// it. While cold, one attempt may use the whole ResolveTimeout, as a
	// tunnel that is still forming needs, except after a mid-session network
	// change (NetworkChangeAttemptTimeout). The first answer to another
	// attempt ends that: from then on it has the warm cap, since its servers
	// are then what does not answer, not the tunnel. So does an error of one of
	// the attempt's own servers. Non-positive disables the cap.
	WarmAttemptTimeout time.Duration
	// The caps on one tunnel DoH attempt, and on one in-tunnel DoH connect,
	// after a mid-session network change (UpgradeMux.NetworkChanged once the
	// tunnel DoH has answered on this mux) until the new path answers. The
	// tunnel DoH is cold then, like a first connect, but unlike a first
	// connect it rides a tunnel that already formed once, and a stalled exit
	// is the likely cause of a slow answer: without a cap one attempt held a
	// request slot for the whole ResolveTimeout, and its dial for the tun's
	// 30s dial timeout, and a few such attempts held every slot (owner,
	// 2026-12-16). Longer than the warm caps, for a
	// tunnel that is re-forming, and far below ResolveTimeout, so a flight
	// retries through new connections several times. A first connect keeps
	// no cap: there the tunnel itself may take tens of seconds to carry
	// anything, and a dial parks until it does. Non-positive disables either
	// cap, leaving that phase as a first connect's.
	NetworkChangeAttemptTimeout time.Duration
	NetworkChangeDohDialTimeout time.Duration
	// How long a tunnel DoH answer keeps the tunnel DoH warm (see
	// WarmAttemptTimeout). It also keeps the full LocalFallbackTimeout
	// handicap and the warm server stagger. Expiry is read only when DNS work
	// arrives, so it adds no idle timer. Non-positive keeps an answer's
	// warmth until failures or a new generation end it.
	WarmLease time.Duration
	// How many consecutive failed tunnel resolutions make the tunnel DoH
	// cold again (see WarmAttemptTimeout), and start the cold prober. An
	// answer served stale is a failed resolution. Non-positive: failures
	// never make it cold.
	ColdFailureCount int
	// The waits before a flight retries an attempt that failed before any
	// deadline (for HTTPS and the other raw types, one that reached no
	// server, and only while no question waits for its pipeline), one retry
	// per entry: each retry rebuilds a full server
	// fan-out, and once the pipeline retires the clients' own retransmits
	// start a fresh one anyway, so a long schedule only holds pipeline
	// memory. An attempt the warm cap ended is retried at once and uses
	// none. An address question that a server truncated its answer to uses one
	// for each further attempt without the wait. Empty: no retry after a fast
	// failure.
	RetryBackoffs []time.Duration
	// The RFC 8767 client response timer: when a flight's live lookup has
	// not answered within it and the resolver keeps an expired answer still
	// stale-usable (DohSettings.StaleServeBound), the flight answers with that answer
	// at StaleAnswerTtl, while the live lookup goes on and refreshes the
	// cache; queries of the name that arrive meanwhile get the stale answer
	// at once. Non-positive serves stale answers only when the live lookup
	// fails.
	StaleAnswerTimeout time.Duration
	// The TTL (seconds) of a stale answer (RFC 8767 §4 recommends 30).
	StaleAnswerTtl uint32
	// The most TTL (seconds) the OS resolver is told for an upstream answer:
	// an answer carries its remaining TTL (as the resolver caches it, at
	// least the cache's MinCacheTtl), capped here, so the OS caches no answer
	// longer than the tunnel DoH would, nor an exit's answer for long after
	// the exit changed.
	MaxAnswerTtl uint32
	// ResponseTtl is the TTL (seconds) of the answers the mux makes itself:
	// a blocked name, and an empty AAAA while no exit carries ipv6. Short, so
	// a toggled blocker or an exit that gains ipv6 reaches the OS soon.
	ResponseTtl uint32
	// The in-tunnel DoH connection timers: one tcp connect through the
	// tunnel while the tunnel DoH is warm (DohDialTimeout, read live; a cold
	// connect keeps the tun's 30s, which parks it until a forming tunnel can
	// carry it, except after a mid-session network change,
	// NetworkChangeDohDialTimeout, and from the tunnel's next answer has the
	// warm one), its tls handshake (DohTlsTimeout), and
	// the HTTP/2 health check of a pooled connection
	// (DohHttp2ReadIdleTimeout, then DohHttp2PingTimeout; see
	// DohSettings.Http2ReadIdleTimeout). The last
	// three are read when the mux is built, and a settings swap keeps them. A
	// connect or handshake through a dead exit ends at its timer and the
	// flight retries over a new dial. Zero or negative keeps the tun's and
	// the DoH defaults.
	DohDialTimeout          time.Duration
	DohTlsTimeout           time.Duration
	DohHttp2ReadIdleTimeout time.Duration
	DohHttp2PingTimeout     time.Duration
	// The tries of an in-tunnel DoH connect that starts while the tunnel DoH
	// is cold on a network where it has answered (DohSettings.DohDialTries):
	// after the warm lease passed, or after failures, as through an outage.
	// One connect over the whole time sends its syns 1, 2, 4 and 8s apart and
	// then none for its last 15s, so names waited up to 15s after the tunnel
	// was back; these keep them 7s apart at most. Together they are the tun's
	// dial timeout, and the last, the longest, lets a slow tunnel's connect
	// through. Of the two connects of a lookup only one is made of them; the
	// other is one try, for a tunnel whose connect takes longer
	// (DohSettings.DohDialTries). A first connect has one try. Read live.
	// Empty: one try always.
	ColdDohDialTries []time.Duration
	// The tunnel DoH's request slots (DohSettings.MaxConcurrentHttpRequests,
	// and twice as many resolutions): what the MemoryTarget's capacity allows
	// over a request's reservation, at least DohHttpConcurrencyFloor, which
	// is the count without a target, capped at DohHttpWaveSize, one wave of
	// HTTP/2 streams over the device's one shared tunnel. So the byte target
	// stays the memory governor and the wave the pipe's. Read when the mux is
	// built, and a settings swap keeps them. A non-positive wave leaves the
	// count uncapped; a non-positive floor leaves the target's count alone,
	// the wave's without a target, and with neither the DoH cache's default.
	DohHttpWaveSize         int
	DohHttpConcurrencyFloor int
	// The tunnel DoH's stagger between its servers once the tunnel DoH is
	// warm (DohSettings.DohServerWarmStagger); a cold tunnel keeps
	// DohSettings.DohServerStagger. Read when the mux is built, and a
	// settings swap keeps it. Non-positive keeps the DoH default.
	DohServerWarmStagger time.Duration
	// The tunnel DoH's hedging: how many concurrent lookups race their
	// servers without the stagger (DohSettings.DohServerRaceMaxInFlight), the
	// request slots a warm path keeps from first-wave requests for the
	// stagger's hedges (DohSettings.DohServerHedgeReserve), and how many
	// servers one lookup asks at most (DohSettings.MaxServersPerQuery). Read
	// when the mux is built, and a settings swap keeps them. Non-positive
	// keeps the DoH default of each: 4, 4, and every server.
	DohServerRaceMaxInFlight int
	DohServerHedgeReserve    int
	DohMaxServersPerQuery    int
	// The host fallback's request slots and fan-out, as the tunnel DoH's
	// (DohHttpWaveSize, DohHttpConcurrencyFloor, DohMaxServersPerQuery), for
	// the cache built from Fallback with the same MemoryTarget. Read when the
	// fallback is built, at construction and at each settings swap, with the
	// same non-positive meanings.
	FallbackDohHttpWaveSize         int
	FallbackDohHttpConcurrencyFloor int
	FallbackDohMaxServersPerQuery   int
	// ReverseTtl bounds how long an IP→hostname affinity record (used for ServerName path
	// affinity) is retained after its last use. Refreshed whenever the IP is resolved or
	// looked up; an active maintenance goroutine evicts records idle longer than this so the
	// reverse map does not grow unbounded with every resolved IP. 0 disables eviction.
	ReverseTtl time.Duration
	// ReverseMaxEntries hard-caps the IP→hostname affinity map between TTL sweeps: inserting
	// a new IP at the cap evicts the least-recently-active of a sample first, so a resolve
	// burst cannot grow the map without bound on a memory-constrained host. An address keeps
	// up to maxServerNamesPerIp names of up to 253 bytes, about 1.2 KiB at worst, so each
	// record is also charged its estimated bytes (reverseEntryByteCount) to the
	// MemoryTarget the mux was built with, which can keep fewer records than this. A
	// low-tier count (MemoryLowTierCount): 4096, 1024 in the iOS packet tunnel.
	// Non-positive uses defaultReverseMaxEntries.
	ReverseMaxEntries int
	// MaxInflightQueries caps the distinct DNS questions the mux resolves concurrently.
	// Identical concurrent queries (client retransmits, duplicate lookups) coalesce onto one
	// resolution pipeline, so this bounds the pipelines — and with them the mux's burst
	// memory — regardless of client behavior. A question beyond the cap waits for a
	// pipeline to end (MaxWaitingQueries). Each flight also counts its
	// charge in MemoryTarget before it starts (dnsFlightReserveByteCount, and a responder
	// past the first and a fallback or stale worker theirs), as do its DoH requests and
	// their connections (dohQueryReserveByteCount, dohConnReserveByteCount): small work,
	// never refused or waited for (owner 2026-12-19: count all, limit the big), so this
	// cap is what bounds the questions, and the target's retained state gives way to
	// them. A low-tier count (MemoryLowTierCount): 96, 32 in the iOS packet tunnel.
	// Non-positive uses defaultMaxInflightDnsQueries.
	MaxInflightQueries int
	// MaxWaitingQueries caps the distinct questions that wait, oldest first, while
	// MaxInflightQueries pipelines run. A page asks A, AAAA and HTTPS for each of its
	// names at once, so a page of eleven names passes the low tier's 32 pipelines, and a
	// question dropped there cost its client's retry, a second and more. A waiting
	// question has no pipeline: it holds its queries alone, a responder's charge each
	// (dnsResponderReserveByteCount), and ends unanswered once it has waited
	// ResolveTimeout. A question past this cap is dropped unanswered; its client retries.
	// Zero uses defaultMaxWaitingDnsQueries, negative lets none wait.
	MaxWaitingQueries int
	// MaxRespondersPerQuestion caps the client queries attached to one in-flight question
	// (distinct transaction ids or ports; a retransmit of an attached query attaches
	// nothing), so a flood of one question stays bounded. A query past the cap is dropped
	// unanswered; its client retries and is answered from the resolver cache once the
	// flight answers. A low-tier count (MemoryLowTierCount): 32, 8 in the iOS packet
	// tunnel. Non-positive uses defaultMaxDnsRespondersPerQuestion.
	MaxRespondersPerQuestion int
	// LocalFallbackTimeout handicaps the local fallback: if the tunnel-DoH (Resolver, egressing
	// the tunnel) hasn't answered a query within this delay, the query is also raced against
	// Fallback (a DoH resolver over the LOCAL host egress). The delay is the handicap — the tunnel
	// result is preferred whenever it arrives first, so the fallback only wins while the tunnel is
	// still establishing. 0 (or a nil Fallback) disables the fallback.
	LocalFallbackTimeout time.Duration
	// ColdLocalFallbackTimeout replaces LocalFallbackTimeout while the tunnel-DoH is COLD —
	// before it has answered anything on this mux (a fresh connect), or after consecutive
	// failures (a mid-session stall; see tunnelDohCold). A short cold handicap keeps the
	// first page load responsive while the tunnel establishes, at the cost of widening the
	// accepted startup DNS-leak window (queries race the local host egress that much
	// sooner); the first tunnel success — usually the connect-time warm probe (WarmDns) —
	// restores the full LocalFallbackTimeout handicap. 0 disables the cold phase (always
	// use LocalFallbackTimeout).
	ColdLocalFallbackTimeout time.Duration
	// ServerStatsSeed, when set, seeds the per-server DoH success stats of the tunnel and
	// fallback resolvers at construction, so the first fan-outs pick the server that was
	// fastest last session instead of uniform-random (see DohSettings.ServerStatsSeed).
	// The owner persists UpgradeMux.DnsServerScores across sessions to produce it.
	ServerStatsSeed map[string]float64
	// Fallback resolves over the local host egress (not the tunnel), used as the handicapped
	// fallback above so DNS stays responsive while the tunnel-DoH is still coming up — preventing
	// the OS from tearing down an apparently-unresponsive tunnel, at the cost of a brief DNS leak
	// during startup, which can reveal those lookups to the local network. nil (the default)
	// disables the fallback: DNS then resolves only through the tunnel.
	Fallback *DnsResolverSettings
	// Limits Fallback to the connect window: it races a query, and warms,
	// only while the tunnel is not ready (see UpgradeMux.SetTunnelReady), and
	// once the tunnel is ready only the tunnel resolvers answer. The window is
	// read when a query starts and again when its handicap ends, so a query
	// that started just before the tunnel became ready never asks the host
	// after all. Without a SetTunnelReady predicate the window cannot be seen
	// open and Fallback never races: the flag fails closed. The device sets it
	// while a third-party preset is selected (ADBLOCK3RD C7), with Fallback
	// set to URnetwork's default resolver on the host network: the preset
	// provider then never sees the user's own address, and once connected an
	// unfiltered resolver never races a filtering preset's answers. False, the
	// default, races Fallback for every query, as before.
	FallbackUntilTunnelReady bool
	// The resolver the mux falls back to, through the tunnel, while Resolver
	// is failing (ResolverFailingMinCount, ResolverFailingMinDuration) and
	// once Failover itself has answered. Queries go to one resolver at a time
	// and never share a fan-out. While failed over, the mux probes Resolver
	// every FailoverProbeInterval and returns to it at its first answer; a
	// network change or a settings swap starts again on Resolver. Never
	// plaintext and never the host network: it is a tunnel DoH resolver like
	// Resolver. nil, the default, fails closed: a failing Resolver is retried,
	// never replaced. The device sets URnetwork's default resolver here for
	// an ad-blocking or no-filtering preset (ADBLOCK3RD C1, C2).
	Failover *DnsResolverSettings
	// How many consecutive failed resolutions make Resolver failing. A query's
	// first failed attempt is its one failure, counted as soon as it fails
	// rather than when its retries run out, so a resolver that black-holes the
	// exit counts at the first dial timeout. A failure counts only while the
	// tunnel is ready (UpgradeMux.SetTunnelReady) both when the query starts
	// and when the attempt fails; an attempt canceled because another path
	// answered first is not a failure, an answer served stale is, and a cache
	// hit is no evidence either way. Any fresh answer clears the run.
	// Non-positive disables failure detection: Resolver never reports failing,
	// so Failover never engages.
	ResolverFailingMinCount int
	// The least time a run of consecutive failures must span, from the start
	// of its first failed resolution to the latest failure, before Resolver is
	// failing, so that one burst of lookups failing together is not enough.
	// Non-positive lets ResolverFailingMinCount alone decide.
	ResolverFailingMinDuration time.Duration
	// How often the mux probes Resolver while failed over to Failover; the
	// first answer switches back. Non-positive never probes, so the mux stays
	// failed over until a network change or a settings swap.
	FailoverProbeInterval time.Duration
	// How long the lookups the mux answers collect before they reach the
	// lookup callbacks as one batch (UpgradeMux.AddDnsLookupCallback). The
	// default matches the multi client's EventEpoch, so a device's dns
	// lookup window refreshes as often as its block action window.
	// Non-positive hands the pending lookups over as soon as the flush worker
	// wakes.
	LookupEpoch time.Duration
	// The most lookups one epoch hands over. A lookup past the cap is
	// dropped and counted, and the epoch's flush logs the count, so a burst
	// bounds the batch's memory and the loss is not silent. The default
	// matches the multi client's BlockActionAggMaxCount. Non-positive records
	// no lookups.
	LookupEpochMaxCount int
	// MemoryTarget, when set, is the owner's live dns byte budget, shared by
	// the mux's tunnel and fallback resolver caches: every in-flight question
	// takes its flight's charge from it before it starts (MaxInflightQueries),
	// every in-flight DoH request reserves the response read ceiling, and
	// every DoH connection its charge from before its dial until it closes,
	// so the owner's in-flight resolution memory, held or not, is what the
	// target counts (see DohSettings.MemoryTarget). The concurrency caps also
	// derive from its capacity. The records of the IP→hostname affinity map
	// (ReverseMaxEntries) are charged to it too, as retained state: without
	// waiting, and never into the headroom kept for the requests
	// (dohCacheTargetRequestByteCount). When it lacks the room for a name,
	// the map's least-recently-active records go, and with no room even then
	// the name is not kept. The ClientHellos the sni capture reassembles
	// (SniSettings) are charged the same way, the longest waiting going
	// first. The charges of both, like the tunnel resolver's, stay with the
	// target the mux was built with: a settings swap that carries another
	// target moves none of them, so what is taken from a target returns to
	// it, and only the flights started and the fallback built after the swap
	// draw on the new one. All retained state gives way to work in flight
	// that lacks room (MemoryTarget.AddReclaimer): the cached answers first,
	// then the ClientHellos, then the affinity records. The device stamps its
	// per-instance target here, the same one for its life. nil keeps the
	// conservative fixed caps and charges nothing.
	MemoryTarget *MemoryTarget
	// PostQuantumRequired, when set, reports the owner's post quantum
	// setting. While it reports true, every DoH resolver of the mux, the
	// tunnel's, the failover's and the host-side fallback's, holds its
	// connections to the built-in servers to a post-quantum key exchange and
	// leaves out a built-in server that answers with a plain one, while a
	// server the user chose, by a custom list, a preset or a personal
	// profile, is used whatever its key exchange (DohSettings.PostQuantumRequired,
	// net_http_doh_key_exchange.go). It is read from the live settings at
	// each lookup, so a change holds from the next lookup without a rebuild.
	// The device stamps its setting here. nil is off.
	PostQuantumRequired func() bool
}

// UpgradeMuxSettings holds the DNS and HTTP upgrade policies. Each consumer (apps,
// server/proxy) sets its own; defaults are conservative.
type UpgradeMuxSettings struct {
	Dns  *DnsUpgradeSettings
	Http *HttpUpgradeSettings
	// Sni bounds the capture of TLS server names from ClientHellos split
	// across segments (ip_sni.go), which is also charged to
	// DnsUpgradeSettings.MemoryTarget. nil uses DefaultSniSettings.
	Sni *SniSettings
}

// DefaultUpgradeMuxSettings is the app/device default: DNS (UDP/TCP 53) is intercepted and resolved
// over DoH that egresses the tunnel, and plaintext HTTP (TCP/80) is passed through to the egress
// unchanged. DNS resolves only through the tunnel: Fallback is nil, so no query is ever resolved
// over the host network. The handicapped host-network fallback ("fast DNS on connect") is an
// opt-in: an owner that sets Fallback races a query the tunnel can't answer within
// LocalFallbackTimeout (ColdLocalFallbackTimeout while the tunnel-DoH is cold) against a DoH
// resolver over the LOCAL host egress, which keeps DNS responsive while the tunnel establishes at
// the cost of revealing those lookups to the local network. The timeouts are kept here so an
// owner that enables the fallback gets the tuned handicaps.
//
// For pure pass-through to the egress (the server/proxy use case — no DNS interception,
// no HTTP upgrade), do not install a mux at all: pass nil settings, which avoids a
// per-device tun/stack. A mux with nil Dns still passes DNS through but exists for HTTP.
//
// The count caps no ledger charges are low-tier counts (MemoryLowTierCount), read from the
// process sizing target (MemoryBudget) when this runs, so the iOS packet tunnel's mux
// keeps far fewer.
func DefaultUpgradeMuxSettings() *UpgradeMuxSettings {
	resolver := DefaultDnsResolverSettings()
	return &UpgradeMuxSettings{
		Dns: &DnsUpgradeSettings{
			// DoH only, using the DoH client's configured servers, resolved through the
			// tun (egresses via the exit). Deliberately no EnableLocalDns/EnableLocalDoh
			// (host dialer) or EnableRemoteDns (plaintext :53), which would resolve
			// off-tunnel or in the clear. The remote dns servers are carried for the one
			// permitted plaintext use while EnableRemoteDns is off: resolving a
			// hostname-form doh server name through the tunnel (see DohCache.resolve).
			Resolver: &DnsResolverSettings{
				EnableRemoteDoh:       true,
				DnsUpgradeMaskAddress: resolver.DnsUpgradeMaskAddress,
				RemoteDohUrlsIpv4:     resolver.RemoteDohUrlsIpv4,
				RemoteDohUrlsIpv6:     resolver.RemoteDohUrlsIpv6,
				RemoteDnsIpv4:         resolver.RemoteDnsIpv4,
				RemoteDnsIpv6:         resolver.RemoteDnsIpv6,
			},
			// the tunnel/upstream can take tens of seconds to establish on first connect; the
			// flight's budget covers a slow connect over several dial and handshake attempts, so
			// a query racing startup waits for the tunnel rather than failing early.
			ResolveTimeout: 60 * time.Second,
			// a warm path answers in a few hundred ms; one stalled exit cost the
			// whole 60s budget on the owner's iOS logs (2026-11-13), where 94-96%
			// of tunnel DoH timeouts fell in minutes with an exit failure. 4s
			// leaves room for a slow exit's round trips and gets the retry's
			// answer to the client within 5s
			WarmAttemptTimeout: 4 * time.Second,
			// twice the warm caps' 4s, for a tunnel re-forming after the
			// change; the dial as long as the attempt, so a connect that
			// completes late is pooled for the retry. Seven attempts fit in
			// a 60s ResolveTimeout where one did
			NetworkChangeAttemptTimeout: 8 * time.Second,
			NetworkChangeDohDialTimeout: 8 * time.Second,
			// a pooled h2 connection and its NAT mapping can die while the
			// browser is idle; one historical success is not proof for long
			WarmLease: 30 * time.Second,
			// one failed flight can be a hiccup; two in a row mean the tunnel
			// is stalled
			ColdFailureCount: 2,
			RetryBackoffs:    []time.Duration{1 * time.Second, 2 * time.Second},
			// RFC 8767 suggests 1.8s; 1.5s answers a browser's first try
			// before its own stub retransmits
			StaleAnswerTimeout: 1500 * time.Millisecond,
			StaleAnswerTtl:     30,
			// an exit change keeps an OS cached answer at most 5 minutes; the
			// cache answers repeat queries without a tunnel round trip anyway
			MaxAnswerTtl: 300,
			ResponseTtl:  60,
			// through a live exit a connect takes one or two tunnel round trips
			// and a resumed handshake one; through a dead exit 30s each held a
			// lookup and its connection slot. Without traffic a dead pooled
			// connection is found in 15s instead of 45s, at one small ping per
			// 10s idle
			DohDialTimeout:          5 * time.Second,
			DohTlsTimeout:           8 * time.Second,
			DohHttp2ReadIdleTimeout: 10 * time.Second,
			DohHttp2PingTimeout:     5 * time.Second,
			// a try's syns go out 0, 1, 3 and 7s after its start: the next
			// try starts 1s after the last of them, and the third has what
			// is left of the tun's 30s
			ColdDohDialTries: []time.Duration{8 * time.Second, 8 * time.Second, 14 * time.Second},
			// a browser asks A, AAAA and HTTPS for several names in parallel,
			// and a page of news has 250 names: at 12 requests a round trip,
			// ten without the hedges' slots, its questions alone took 7.5 s at
			// 100 ms, and an ordinary page's eight names three round trips.
			// 24 answer those eight in two and halve the rest. A request and
			// its answer are a few hundred bytes, so a full wave is a few
			// packets a round trip beside the page's own: in the full tunnel
			// at 50 Mbit/s and 100 ms the pages around it start as fast as
			// with 12 (server connect/perfvar,
			// TestFullTunH1Sdk32PagesAroundAPageWithManyNames)
			DohHttpWaveSize: 24,
			// deliberately above a healthy selected-peer DNS RTT: the former
			// 100 ms fired a redundant second-server request for nearly every
			// real-device query once a multi-origin page put modest load on
			// the shared pipe. The first interactive lookup still races
			// immediately (DohSettings.DohServerRaceMaxInFlight)
			DohServerWarmStagger: 350 * time.Millisecond,
			// the tunnel DoH's slots without a memory target: the
			// conservative count, which a device's target opens up to the
			// wave
			DohHttpConcurrencyFloor: 8,
			// only the leading interactive lookup races its servers: a
			// synchronized browser wave must not make its first four
			// questions each fan out to two servers before the shared
			// active-query counter shows the burst
			DohServerRaceMaxInFlight: 1,
			// a warm path's stagger hedges keep two of the wave's slots
			DohServerHedgeReserve: 2,
			// a lookup asks two servers at most: on a dead path every launched
			// request holds its memory until the deadline, and the weighted
			// rotation across lookups explores the others
			DohMaxServersPerQuery: 2,
			// one complete browser origin bundle wave may use the host
			// fallback: unlike tunnel DoH its requests do not share the
			// selected peer's congestion window, and the shared MemoryTarget
			// stays the byte governor. Eight slots made a measured
			// post-connect fallback cohort queue for another 1.4s after its
			// 1s handicap expired
			FallbackDohHttpWaveSize: 12,
			// the fallback only bridges tunnel startup: without a memory
			// target its in-flight footprint stays small on top of the
			// tunnel DoH's
			FallbackDohHttpConcurrencyFloor: 4,
			FallbackDohMaxServersPerQuery:   2,
			// server names are stable and the map is capped + memory-shed, so retain
			// affinity records well past the OS resolver's own cache lifetime: a client
			// that dials from its DNS cache (long-TTL records like pbs.com's 24h) emits no
			// query the mux can record, so a short reverse TTL would idle-evict the name
			// while the client keeps using the ip, blanking the block-action host feed.
			ReverseTtl: 1 * time.Hour,
			// an hour of browsing reaches a few thousand addresses with one or two short
			// names each, and every return packet refreshes a live address, which the
			// sampled LRU then keeps. In the low tier 1024 keep the recent past: with four
			// 253-byte names an address they held 1.2 MB, where 4096 held 4.6 MB
			ReverseMaxEntries: MemoryLowTierCount(defaultReverseMaxEntries, 1024),
			// the phone's connect storm grew the pipeline goroutines by 8 to 18, about 6
			// to 18 flights, and only 12 DoH streams are admitted at a time anyway; one
			// question is asked by a few apps at once, each retransmitting under one id.
			// In the low tier 32 stalled flights of 8 queries held 0.9 MB with their
			// goroutines, where 96 of 32 held 3.5 MB
			MaxInflightQueries:       MemoryLowTierCount(defaultMaxInflightDnsQueries, 32),
			MaxRespondersPerQuestion: MemoryLowTierCount(defaultMaxDnsRespondersPerQuestion, 8),
			// with the low tier's 32 pipelines, a page of 96 names asked three
			// ways at once, where a browser asks for up to 64 at a time; 256
			// waiting questions hold about 0.2 MB
			MaxWaitingQueries: defaultMaxWaitingDnsQueries,
			// handicapped local fallback, when the owner enables it: if the tunnel-DoH hasn't
			// answered within 1s, also resolve over the local host egress. A real multi-origin Android page exposed the
			// former 5s value directly as a 5.29s DNS tail when a stale first-choice DoH server
			// filled the bounded tunnel wave. Healthy tunnel answers measured around 0.2s, so
			// 1s retains a clear tunnel preference while bounding the stalled-provider tail.
			// The same DoH servers are used via the host (EnableLocalDoh), not plaintext DNS.
			LocalFallbackTimeout: 1 * time.Second,
			// while the tunnel-DoH is still unproven (fresh connect / stall), race the local
			// fallback after only 250ms so the first page load doesn't wait multiple seconds
			// per lookup — an accepted widening of the startup leak window, closed again by
			// the first tunnel-DoH success (see ColdLocalFallbackTimeout)
			ColdLocalFallbackTimeout: 250 * time.Millisecond,
			// no host-network fallback by default: DNS resolves only through the tunnel.
			// The owner opts in by setting Fallback (see DefaultDnsUpgradeFallbackSettings)
			Fallback: nil,
			// a Fallback, when set, races for every query unless the owner limits it
			// to the connect window
			FallbackUntilTunnelReady: false,
			// no failover resolver by default: a failing resolver fails closed
			Failover: nil,
			// a page load asks A and AAAA for a few names at once, so four failures
			// in a row is a handful of lookups, not one name's pair
			ResolverFailingMinCount: 4,
			// and those failures span ten seconds from the start of the first, so
			// one burst failing together needs one more failure later to count,
			// while a provider that black-holes the exit still trips within a
			// few failed attempts (DohDialTimeout, WarmAttemptTimeout) of a burst
			// of lookups: each query's first failed attempt counts when it fails,
			// and the run starts when the earliest of those queries did
			ResolverFailingMinDuration: 10 * time.Second,
			// far below the cold prober's five minute cap: a failed over preset
			// returns within half a minute of answering again, at the cost of one
			// small query per server each interval
			FailoverProbeInterval: 30 * time.Second,
			// the dns lookup window updates on the block action window's
			// cadence (the multi client's EventEpoch, 1s), and one epoch hands
			// over at most what one block action epoch does (1024): a page
			// load asks a few dozen names, so only a pathological burst drops
			LookupEpoch:         1 * time.Second,
			LookupEpochMaxCount: 1024,
		},
		Http: &HttpUpgradeSettings{Mode: HttpUpgradeUnencrypted},
		Sni:  DefaultSniSettings(),
	}
}

// The opt-in host-network fallback resolver for DnsUpgradeSettings.Fallback ("fast DNS on connect"): the default DoH servers dialed over the
// local host egress, never plaintext DNS. It is not part of DefaultUpgradeMuxSettings.
func DefaultDnsUpgradeFallbackSettings() *DnsResolverSettings {
	resolver := DefaultDnsResolverSettings()
	return &DnsResolverSettings{
		EnableLocalDoh:   true,
		LocalDohUrlsIpv4: resolver.RemoteDohUrlsIpv4,
		LocalDohUrlsIpv6: resolver.RemoteDohUrlsIpv6,
	}
}

// Answers the names this device owns, so that a query for one never leaves the
// device. The mux calls Answer inline on the packet path with a host in lower case
// and without a trailing dot, so an implementation must be safe for concurrent use
// and must not block. An address answers the query type of its family, A for IPv4
// and AAAA for IPv6, and every other type is NODATA. A v4-mapped IPv6 address
// answers neither, so an IPv4 address must be returned unmapped.
type LocalZone interface { // nil keeps today's behavior
	// owned with no addrs answers NODATA; !owned passes the query through
	Answer(host string, qtype uint16) (addrs []netip.Addr, ttl uint32, owned bool)
}

// A LocalZone that can know which hosts are its own before it has their addresses.
// The mux asks it by AnswerOrWait alone, under the same terms as Answer.
type WaitingLocalZone interface {
	LocalZone
	// Answer, and for a host not owned whether it waits: the mux then answers
	// SERVFAIL, so the client asks again, and the query never leaves the device.
	// Both come of one reading of the zone, so a host whose address arrives
	// between two readings is not passed through.
	AnswerOrWait(host string, qtype uint16) (addrs []netip.Addr, ttl uint32, owned bool, waits bool)
}

const (
	// dnsTypeSvcb / dnsTypeHttps are the SVCB (64) and HTTPS (65) question types
	// (RFC 9460), not defined by x/net/dns/dnsmessage.
	dnsTypeSvcb  = dnsmessage.Type(64)
	dnsTypeHttps = dnsmessage.Type(65)
	// defaultMaxInflightDnsQueries is the DnsUpgradeSettings.MaxInflightQueries default.
	defaultMaxInflightDnsQueries = 96
	// defaultMaxWaitingDnsQueries is the DnsUpgradeSettings.MaxWaitingQueries default.
	defaultMaxWaitingDnsQueries = 256
	// defaultMaxDnsRespondersPerQuestion is the DnsUpgradeSettings.MaxRespondersPerQuestion
	// default.
	defaultMaxDnsRespondersPerQuestion = 32
	// defaultReverseMaxEntries is the DnsUpgradeSettings.ReverseMaxEntries default.
	defaultReverseMaxEntries = 4096
	// maxServerNamesPerIp caps the hostnames retained per affinity record (a CDN IP fronting
	// many hosts); the oldest name is dropped for a new one.
	maxServerNamesPerIp = 4
	// reverseEvictSampleSize is how many affinity records an over-cap insert samples to evict
	// the least-recently-active from (approximate LRU, O(sample) instead of a full scan).
	reverseEvictSampleSize = 32
	// The cold-path prober backs off from 2s to 5m between failed attempts.
	// Each attempt already occupies the full bounded DoH request timeout; a
	// fixed 2s pause therefore kept a dead tunnel almost continuously active.
	// A real query can prove recovery immediately, and NetworkChanged wakes the
	// prober, so the long steady-state cap does not sit on an active path.
	dnsColdProbeInitialInterval = 2 * time.Second
	dnsColdProbeMaxInterval     = 5 * time.Minute
	// maxDnsTcpConnections bounds locally terminated TCP/53 connections. DNS
	// TCP is a truncation fallback, so a small cap is enough even for a browser
	// fan-out and keeps gVisor sockets, goroutines, and query buffers bounded.
	maxDnsTcpConnections = 8
	// maxDnsTcpFlows bounds the DNAT/SNAT identity map independently of the
	// accepted-connection cap; stale half-open SYNs therefore stay bounded.
	maxDnsTcpFlows = 32
	// maxDnsTcpQueryBytes admits normal DNS + EDNS queries without permitting
	// a 64 KiB allocation per accepted client. DoH responses remain separately
	// bounded by DohSettings.ResponseMaxByteCount.
	maxDnsTcpQueryBytes = 4 * 1024
	dnsTcpFlowTtl       = 2 * time.Minute
	dnsTcpIoTimeout     = 15 * time.Second
)

// What the mux's in-flight resolution holds, charged to the owner's dns
// memory target (DnsUpgradeSettings.MemoryTarget) for as long as it holds it,
// its DoH requests and their connections aside, which reserve their own
// (dohQueryReserveByteCount, dohConnReserveByteCount):
//   - a flight: its pipeline goroutine and the fan-out launcher under it,
//     their stacks parked deep in the resolver, its contexts, the resolver's
//     own flight and the flight's first responder. 128 held at once, under
//     the iOS packet tunnel's budget, retain 14.4 KB each for a forwarded
//     question (10.0 KB of stacks) and 18.0 KB for an address one (12.5 KB):
//     16.2 KB for the two a browser asks side by side
//   - a fallback or stale worker past the tunnel's: an estimate, its
//     goroutine and, once it resolves, its own fan-out's launcher, without
//     the state the flight already has
//   - each responder past the first: an estimate, its reply's question and
//     path and its slot in a slice that may just have doubled
const (
	dnsFlightReserveByteCount       ByteCount = 16 * 1024
	dnsFlightWorkerReserveByteCount ByteCount = 12 * 1024
	dnsResponderReserveByteCount    ByteCount = 1024
)

type dnsTcpFlowKey struct {
	clientAddr netip.Addr
	clientPort uint16
}

type dnsTcpFlow struct {
	serverAddr netip.Addr
	lastActive time.Time
}

type UpgradeMux struct {
	ctx    context.Context
	cancel context.CancelFunc

	mux      *IpMux
	settings atomic.Pointer[UpgradeMuxSettings]

	// blocker, when set and enabled, blocks resolution of ad/tracking
	// hostnames in handleDns. installed by the device via SetBlocker —
	// deliberately not part of the swappable settings, so SetSettings
	// cannot clear it.
	blocker atomic.Pointer[Blocker]

	// answers the names it owns ahead of the blocker and of any resolution.
	// installed by the device via SetLocalZone, outside the swappable settings
	// like the blocker, so SetSettings cannot clear it.
	localZone atomic.Pointer[LocalZone]

	// the lookups the mux answers, for the owner's lookup callbacks
	// (AddDnsLookupCallback); records nothing while none is registered
	dnsLookups *dnsLookupLog

	// ipv6Unroutable, when set and true, answers every AAAA query with an
	// empty NOERROR without an upstream lookup (IPV6.md B6): the windows have
	// formed and no exit can carry v6, so a v6 address would only send the
	// app into a blackholed connect until its own fallback fires, which many
	// apps lack. The multi client owns the answer; the device installs it
	// through SetIpv6Unroutable, outside the swappable settings like the
	// blocker. A NOERROR with no records (not NXDOMAIN) keeps the A answer
	// for the same name valid.
	ipv6Unroutable atomic.Pointer[func() bool]

	// splitBypass, when set, answers the names a split tunnel bypass decides
	// with the device's own resolver, ahead of everything else the mux does
	// with a query (SetSplitBypass). Installed by the device outside the
	// swappable settings, like the blocker.
	splitBypass atomic.Pointer[SplitBypass]
	// Includes delivery to the downstream callback or stream.
	nativeLookups *lifecycleAdmission

	// tunnelReady, when set, reports whether the tunnel is ready to carry
	// traffic (SetTunnelReady). Installed by the device outside the swappable
	// settings, like ipv6Unroutable. nil counts as not ready.
	tunnelReady atomic.Pointer[func() bool]

	// the tunnel resolver's health, the failover and the block count (see
	// ip_mux_upgrade_resolver_health.go). resolverFailedOver mirrors
	// resolverHealth.failedOver for the lock-free query path, and
	// resolverHealthStateMonitor publishes the state to the notifier goroutine
	// that calls resolverHealthCallbacks. resolverHealthNow is the clock of the
	// thresholds, which tests replace before any traffic.
	resolverHealthLock         sync.Mutex
	resolverHealth             resolverHealthState
	resolverFailedOver         atomic.Bool
	resolverHealthStateMonitor *MonitorValue[DnsResolverHealthState]
	resolverHealthCallbacks    *CallbackList[DnsResolverHealthFunction]
	resolverHealthNow          func() time.Time

	// failoverDohCache resolves over the tun like the resolver's cache, from
	// DnsUpgradeSettings.Failover; nil without one. Queries go to it only while
	// failed over (activeTunnelDohCache). One failover prober at a time proves
	// it and probes the resolver back (runFailoverProber), woken through
	// failoverProberWake.
	failoverDohCache      atomic.Pointer[DohCache]
	failoverProberRunning atomic.Bool
	failoverProberWake    chan struct{}
	failoverWarmFunction  func(context.Context, *DohCache) bool

	// blockedAnswerCount counts the block answers delivered to clients by this
	// mux (DnsResolverHealth.BlockedAnswerCount)
	blockedAnswerCount atomic.Uint64

	// fallbackDohCache resolves over the local host egress (not the tun); the handicapped local
	// fallback used when the tunnel-DoH is slow to come up. nil when no Fallback is configured.
	fallbackDohCache atomic.Pointer[DohCache]

	// tunnelDohGeneration changes whenever the underlying path or resolver
	// configuration changes. Success/failure completions carry the generation
	// they started on, so a late callback from a retired path cannot prove or
	// poison the replacement. Readers remain lock-free; the small state lock
	// serializes only DNS completion/path-change writes.
	tunnelDohStateLock         sync.Mutex
	tunnelDohGeneration        atomic.Uint64
	tunnelDohProvenGeneration  atomic.Uint64
	tunnelDohFailureGeneration atomic.Uint64
	tunnelDohLastSuccessNanos  atomic.Int64
	tunnelDohFailures          atomic.Int32
	// the generation a mid-session network change started: until it is
	// proven, the network change caps apply (tunnelDohNetworkChanged)
	tunnelDohNetworkChangeGeneration atomic.Uint64
	// ends at the next tunnel DoH answer; nil until an attempt or dial that
	// has no cap asks for it, one for all of them (tunnelDohNextAnswer).
	// Under tunnelDohStateLock
	tunnelDohAnswerCtx    context.Context
	tunnelDohAnswerCancel context.CancelFunc

	// dnsProberRunning guards the single cold-phase warm-probe goroutine.
	// Explicit warm/network-change requests are coalesced through one buffered
	// edge; retries use bounded exponential backoff.
	dnsProberRunning      atomic.Bool
	dnsProbeRequested     atomic.Bool
	dnsProberWake         chan struct{}
	dnsProbeInitialDelay  time.Duration
	dnsProbeMaxDelay      time.Duration
	tunnelDohWarmFunction func(context.Context, int) bool

	// The local fallback has the same single-worker/coalescing requirement:
	// repeated NetworkChanged/SetSettings calls can request one follow-up warm,
	// but cannot accumulate one goroutine and request budget apiece.
	fallbackDohWarmerRunning atomic.Bool
	fallbackDohWarmPending   atomic.Bool
	fallbackDohWarmFunction  func(context.Context, *DohCache, int) bool

	// firstLoad measures the first flows after this mux's construction (one mux per
	// connect): dns query→answer, tcp syn→synack, first payload byte. Self-deactivating —
	// after the first-load window the per-packet cost is one atomic load (see
	// firstLoadTimeline).
	firstLoad *firstLoadTimeline

	// source/provideMode stamp packets the mux injects downstream (DNS replies).
	source      TransferPath
	provideMode protocol.ProvideMode

	// unregisterShed removes this mux from the memory-shedder registry on Close.
	unregisterShed func()
	// end the reverse index's and the sni capture's giving way to the dns
	// memory target's work in flight (closeRetained)
	removeReclaimers []func()

	// inflight coalesces claimed DNS queries by question: one resolution pipeline per
	// distinct in-flight question, fanning the answer out to the attached responders. Burst
	// memory then scales with distinct questions (capped by MaxInflightQueries), not with
	// claimed packets (client stub resolvers retransmit unanswered queries every ~1s).
	inflightLock sync.Mutex
	inflight     map[DohKey]*dnsFlight
	// the questions that wait for one of the pipelines to end, oldest first
	// (MaxWaitingQueries, startWaitingDnsFlights). None waits while fewer than
	// MaxInflightQueries run. Guarded by inflightLock.
	waitingQuestions []dnsWaitingQuestion
	// the HTTPS and other raw questions that keep their pipeline while they
	// wait for their next try, oldest first (pauseRawDnsFlight): each is closed
	// when its question must give it to one that waits. Guarded by inflightLock.
	pausedQuestions []chan struct{}
	// what the questions in flight count in their dns memory targets: the
	// flights' charges (dnsFlight.reservedByteCount) and the TCP/53
	// connections'. Guarded by inflightLock.
	inflightChargeByteCount ByteCount

	// dnsTcp locally terminates client TCP/53 after DNAT to the internal Tun.
	// The flow table remembers the advertised destination so stack replies can
	// be SNATed back before downstream delivery. Both accepted connections and
	// remembered flows are hard-capped; DNS-over-TCP is a rare truncation
	// fallback and must not create an unbounded per-client surface.
	// one listener per family the internal stack has a local address for;
	// the v6 listener is optional (a stack with no v6 address fails v6
	// DNS-over-TCP closed rather than leaking it)
	dnsTcpListeners []net.Listener
	dnsTcpLocalAddr netip.Addr
	// dnsTcpLocalAddr6 is the zero Addr when the stack has no v6 address
	dnsTcpLocalAddr6 netip.Addr
	dnsTcpSem        chan struct{}
	dnsTcpLock       sync.Mutex
	dnsTcpFlows      map[dnsTcpFlowKey]dnsTcpFlow

	// reverse maps a resolved IP to the hostname(s) the mux served for it, for the
	// multi-client's ServerName path affinity (point 4) and block-action server-name
	// reporting. Self-contained + independently testable (see reverseIndex); the mux
	// records DoH resolutions into it, drives its idle eviction from run(), and its
	// ServerNameLookup / ServerNamesLearnedNotifier methods delegate to it.
	reverse *reverseIndex

	// sni passively captures the TLS SNI of egress TCP/443 ClientHellos, and of the
	// ClientHellos in UDP/443 QUIC client Initials, into the reverse index, naming flows
	// the DNS path can't (a client dialing an ip from its own DNS cache emits no query
	// the mux sees). Observation only — the flow always passes through. Self-contained +
	// independently testable (see sniSniffer).
	sni *sniSniffer

	// upstreamMultiClient resolves a successful DoH connection's exact socket
	// tuple to the provider that carried it. Installed with the batch upstream;
	// nil for generic/server uses where provider affinity is not meaningful.
	upstreamMultiClient atomic.Pointer[RemoteUserNatMultiClient]

	// when an app last asked for a name that the tunnel has to look up, zero if
	// never. See tunnelPacketMarks.
	appAskedTime atomicHostTime
}

// Whether the owner requires post-quantum now (DnsUpgradeSettings.PostQuantumRequired),
// read from the live settings, so a settings swap carries it. Every DoH cache of the mux
// reads it at each lookup.
func (self *UpgradeMux) postQuantumRequired() bool {
	settings := self.settings.Load()
	return settings != nil && settings.Dns != nil && settings.Dns.PostQuantumRequired != nil && settings.Dns.PostQuantumRequired()
}

// dnsResolverSettings extracts the resolver config from the mux settings (nil = no DNS
// interception).
func dnsResolverSettings(settings *UpgradeMuxSettings) *DnsResolverSettings {
	if settings != nil && settings.Dns != nil {
		return settings.Dns.Resolver
	}
	return nil
}

// dnsUpgradeSettings extracts the DNS settings from the mux settings (nil = no DNS
// interception, and no fallback).
func dnsUpgradeSettings(settings *UpgradeMuxSettings) *DnsUpgradeSettings {
	if settings != nil {
		return settings.Dns
	}
	return nil
}

// dohRequestTimeout is the per-DoH-request timeout derived from the mux's resolve budget: a single
// ResolveTimeout bounds both the resolve retry loop and each underlying DoH request. 0 (no Dns, or
// no bound) lets the tun fall back to its default.
func dohRequestTimeout(settings *UpgradeMuxSettings) time.Duration {
	if settings != nil && settings.Dns != nil {
		return settings.Dns.ResolveTimeout
	}
	return 0
}

// The request slots of one of the mux's DoH caches: what the memory target's
// capacity allows over a request's reservation (reserveByteCount,
// DohSettings.ResponseMaxByteCount), at least floor, capped at
// waveSize (DnsUpgradeSettings.DohHttpWaveSize, DohHttpConcurrencyFloor). A
// non-positive waveSize caps nothing; zero, with a non-positive floor, no
// target and no wave, leaves the DoH cache its default.
func muxDohHttpConcurrency(capacity ByteCount, reserveByteCount ByteCount, floor int, waveSize int) int {
	concurrency := dnsTargetHttpConcurrency(capacity, reserveByteCount, floor)
	if 0 < waveSize && (concurrency <= 0 || waveSize < concurrency) {
		concurrency = waveSize
	}
	return concurrency
}

// buildFallbackDohCache builds a DoH resolver that egresses the LOCAL host network (not the tun),
// used as the handicapped local fallback when the tunnel-DoH is slow to come up, from dns's
// Fallback, MemoryTarget, ServerStatsSeed and fallback slots. A nil dns or Fallback (no
// Fallback configured) disables it. The resolver dials the host net dialer (DefaultDohSettings
// leaves DialContextSettings nil) and queries the Fallback's local DoH servers
// (EnableLocalDoh). Its lookups follow postQuantumRequired as the tunnel's do
// (DohSettings.PostQuantumRequired).
func buildFallbackDohCache(dns *DnsUpgradeSettings, postQuantumRequired func() bool) *DohCache {
	if dns == nil || dns.Fallback == nil {
		return nil
	}
	memoryTarget := dns.MemoryTarget
	dohSettings := DefaultDohSettings()
	dohSettings.DnsResolverSettings = dns.Fallback
	// Seed the fallback from the tunnel ranking as the only persisted
	// baseline available at construction. The fallback learns independently
	// after that: DNS anycast routing and RTT can differ substantially between
	// the host egress and the selected tunnel provider. DnsServerScores
	// deliberately does not feed those local-path results back into the next
	// tunnel ranking.
	dohSettings.ServerStatsSeed = dns.ServerStatsSeed
	// the fallback only bridges tunnel startup; keep its in-flight footprint and cache small
	// so it adds little to the (memory-constrained) extension on top of the primary
	// tunnel-DoH cache. with a dns memory target set the count caps open up — the fallback
	// then draws from the same owner byte target as the primary (see DohSettings.MemoryTarget)
	// — but stay wave-capped like the primary (the shared-pipe bound; see NewUpgradeMux).
	dohSettings.MemoryTarget = memoryTarget
	fallbackHttpConcurrency := muxDohHttpConcurrency(memoryTarget.Capacity(), dohSettings.ResponseMaxByteCount, dns.FallbackDohHttpConcurrencyFloor, dns.FallbackDohHttpWaveSize)
	dohSettings.MaxConcurrentHttpRequests = fallbackHttpConcurrency
	dohSettings.MaxConcurrentResolutions = 2 * fallbackHttpConcurrency
	if 0 < dns.FallbackDohMaxServersPerQuery {
		dohSettings.MaxServersPerQuery = dns.FallbackDohMaxServersPerQuery
	}
	dohSettings.CacheMaxEntries = dnsTargetCacheEntries(memoryTarget.Capacity(), 1024) / 4
	// an eighth of the dns target, beside the primary's half and the
	// failover's eighth
	dohSettings.CacheMaxByteCount = dnsTargetCacheByteCount(memoryTarget.Capacity(), dohSettings.CacheMaxByteCount, 8)
	dohSettings.PostQuantumRequired = postQuantumRequired
	return NewDohCache(dohSettings)
}

func NewUpgradeMux(
	ctx context.Context,
	source TransferPath,
	provideMode protocol.ProvideMode,
	sendTimeout time.Duration,
	initialReceiver ReceivePacketFunction,
	settings *UpgradeMuxSettings,
	log Logger,
) (*UpgradeMux, error) {
	cancelCtx, cancel := context.WithCancel(ctx)
	tunSettings := upgradeMuxTunSettings(settings, log)
	self := newUpgradeMuxState(cancelCtx, cancel, source, provideMode, settings, log)
	tunSettings.DohSettings = self.tunnelDohSettings(settings)
	// ResolveTimeout is the single DNS-resolution timeout: it bounds each handleDns attempt (the
	// query context) and the underlying DoH request through the tun alike. SetSettings re-derives
	// it too, so a runtime settings change updates both.
	tunSettings.DohRequestTimeout = dohRequestTimeout(settings)
	tun, err := CreateTunWithResolver(cancelCtx, tunSettings, dnsResolverSettings(settings))
	if err != nil {
		cancel()
		self.closeRetained()
		return nil, err
	}
	self.fallbackDohCache.Store(buildFallbackDohCache(dnsUpgradeSettings(settings), self.postQuantumRequired))
	self.failoverDohCache.Store(buildFailoverDohCache(tun, settings))
	// one mux per connect, so the first-load timeline's activation is the connect start
	self.firstLoad = newFirstLoadTimeline(log)
	self.mux = NewIpMux(cancelCtx, tun, source, provideMode, sendTimeout, self.onSend, self.onPump, initialReceiver, log)
	self.mux.setOnSendGroup(self.onSendGroup)
	self.tunnelDohWarmFunction = func(ctx context.Context, serverCount int) bool {
		// the resolver queries go to now: the failover's while failed over
		cache, _ := self.activeTunnelDohCache()
		return cache.Warm(ctx, serverCount)
	}
	self.fallbackDohWarmFunction = func(ctx context.Context, cache *DohCache, serverCount int) bool {
		return cache.Warm(ctx, serverCount)
	}
	if err := self.startDnsTcpServer(tun); err != nil {
		if failover := self.failoverDohCache.Load(); failover != nil {
			failover.Close()
		}
		if fallback := self.fallbackDohCache.Load(); fallback != nil {
			fallback.Close()
		}
		self.mux.Close()
		cancel()
		self.closeRetained()
		return nil, err
	}
	// drop recoverable caches when the host signals memory pressure
	self.unregisterShed = AddMemoryShedder(self.ShedMemory)
	// active maintenance: TTL-evict the IP→hostname affinity map so it doesn't grow unbounded
	go HandleError(self.run)
	// resolver health changes reach their callbacks from their own goroutine
	go HandleError(self.runResolverHealthCallbacks)
	return self, nil
}

// The settings of the mux's internal tun, which carries only DoH resolution
// traffic: small buffers and queue, one dial per attempt, and the in-tunnel
// DoH tls handshake timer of the settings (DnsUpgradeSettings.DohTlsTimeout).
// A dial keeps the tun's timeout, which a cold tunnel needs; the warm dial cap
// is the resolver's (tunnelDohSettings).
func upgradeMuxTunSettings(settings *UpgradeMuxSettings, log Logger) *TunSettings {
	tunSettings := DefaultTunSettings()
	tunSettings.Log = log
	// the DoH connections run inside a memory-constrained host (notably the iOS network
	// extension). The gVisor TCP buffers size the shared h2 pipe that ALL concurrent DoH
	// streams multiplex over — 64KB (up from 16KB) carries a page-load wave of responses
	// without head-of-line queueing on the connection, for ~100KB per (few) connections,
	// covered by the dns share of the device memory target.
	tunSettings.TcpReceiveBuffer = TcpBufferRange{Min: 4 * 1024, Default: 64 * 1024, Max: 64 * 1024}
	tunSettings.TcpSendBuffer = TcpBufferRange{Min: 4 * 1024, Default: 64 * 1024, Max: 64 * 1024}
	tunSettings.UdpReceiveBufferByteCount = 32 * 1024
	tunSettings.UdpSendBufferByteCount = 32 * 1024
	// this stack only carries DoH resolution traffic, so the endpoint queue can be much
	// smaller than the data-plane default (1024), which bounds a stack-emit burst
	tunSettings.ChannelSize = 128
	// a single dial per attempt: the DoH servers are anycast and reliable, and each raced
	// dial holds an extra gVisor endpoint (and its goroutines) for up to the dial timeout
	// while the tunnel is still establishing
	tunSettings.DialRace = 1
	if settings != nil && settings.Dns != nil {
		tunSettings.DohTlsTimeout = settings.Dns.DohTlsTimeout
		tunSettings.PacketMemoryTarget = settings.Dns.MemoryTarget
	}
	return tunSettings
}

// The mux with its state built, before its tun, resolvers and workers are:
// the part of NewUpgradeMux that needs no network stack.
func newUpgradeMuxState(
	cancelCtx context.Context,
	cancel context.CancelFunc,
	source TransferPath,
	provideMode protocol.ProvideMode,
	settings *UpgradeMuxSettings,
	log Logger,
) *UpgradeMux {
	self := &UpgradeMux{
		ctx:                        cancelCtx,
		cancel:                     cancel,
		source:                     source,
		provideMode:                provideMode,
		inflight:                   map[DohKey]*dnsFlight{},
		nativeLookups:              newLifecycleAdmission(),
		dnsTcpSem:                  make(chan struct{}, maxDnsTcpConnections),
		dnsTcpFlows:                map[dnsTcpFlowKey]dnsTcpFlow{},
		dnsProberWake:              make(chan struct{}, 1),
		dnsProbeInitialDelay:       dnsColdProbeInitialInterval,
		dnsProbeMaxDelay:           dnsColdProbeMaxInterval,
		resolverHealthStateMonitor: NewMonitorValue[DnsResolverHealthState](DnsResolverHealthCold),
		resolverHealthCallbacks:    NewCallbackList[DnsResolverHealthFunction](),
		resolverHealthNow:          time.Now,
		failoverProberWake:         make(chan struct{}, 1),
		failoverWarmFunction: func(ctx context.Context, cache *DohCache) bool {
			// every server of the cache: one answer from any proves it
			return cache.Warm(ctx, 0)
		},
	}
	self.markTunnelDohUnproven()
	self.settings.Store(settings)
	// the dns target of these settings, for the mux's life (DnsUpgradeSettings.MemoryTarget)
	var dnsMemoryTarget *MemoryTarget
	if dns := dnsUpgradeSettings(settings); dns != nil {
		dnsMemoryTarget = dns.MemoryTarget
	}
	// the reverse index reads its cap from the live settings (reverseMaxEntries), so a
	// SetSettings change to ReverseMaxEntries applies without rebuilding the index
	self.reverse = newReverseIndex(self.reverseMaxEntries, dnsMemoryTarget)
	// captured TLS SNIs feed the same reverse index as DNS resolutions (firing the
	// learned callbacks that invalidate stale block-action decisions); its bounds
	// are read from the live settings, so a SetSettings change applies at the next
	// segment
	self.sni = newSniSniffer(self.sniSettings, dnsMemoryTarget, func(dstAddr netip.Addr, serverName string) {
		self.reverse.record([]netip.Addr{dstAddr}, serverName)
	})
	// both give way to work in flight that lacks room, after the caches, which
	// are added later (MemoryTarget.AddReclaimer): an answer can be asked for
	// again, and a name may not be
	self.removeReclaimers = []func(){
		dnsMemoryTarget.AddReclaimer(self.reverse.reclaim),
		dnsMemoryTarget.AddReclaimer(self.sni.reclaim),
	}
	// the lookup log reads its epoch and cap from the live settings
	// (dnsLookupLimits), so a SetSettings change applies at the next lookup
	self.dnsLookups = newDnsLookupLog(cancelCtx, self.dnsLookupLimits, log)
	return self
}

// The base settings of the mux's tunnel DoH resolvers (TunSettings.DohSettings),
// wired to the mux: its warm state, its attempt cap, its multi client's ipv6
// verdict and its reverse index.
func (self *UpgradeMux) tunnelDohSettings(settings *UpgradeMuxSettings) *DohSettings {
	// bound the resolver cache and fan-out below the server/proxy defaults (see
	// DefaultDohSettings); the mux resolves a device's queries, not a data plane's.
	// with a dns memory target set (the device's per-instance target) the count
	// caps derive from it, BUT http concurrency is additionally capped at a wave
	// size the shared h2 pipe can actually carry (DnsUpgradeSettings.
	// DohHttpWaveSize): all concurrent streams multiplex
	// over one tls connection per server through the (possibly cold) tunnel, and
	// an uncapped burst (a first page load) queues on that pipe instead of
	// completing in waves — measured as real first-load slowness on device. The
	// byte budget remains the memory governor. (see DohSettings.MemoryTarget)
	var dnsMemoryTarget *MemoryTarget
	var serverStatsSeed map[string]float64
	waveSize := 0
	concurrencyFloor := 0
	dohSettings := DefaultDohSettings()
	if settings != nil && settings.Dns != nil {
		dnsMemoryTarget = settings.Dns.MemoryTarget
		serverStatsSeed = settings.Dns.ServerStatsSeed
		waveSize = settings.Dns.DohHttpWaveSize
		concurrencyFloor = settings.Dns.DohHttpConcurrencyFloor
		// only the leading interactive lookups race their servers, and a
		// warm path's hedges keep their slots (see the settings)
		if 0 < settings.Dns.DohServerRaceMaxInFlight {
			dohSettings.DohServerRaceMaxInFlight = settings.Dns.DohServerRaceMaxInFlight
		}
		if 0 < settings.Dns.DohServerHedgeReserve {
			dohSettings.DohServerHedgeReserve = settings.Dns.DohServerHedgeReserve
		}
		if 0 < settings.Dns.DohMaxServersPerQuery {
			dohSettings.MaxServersPerQuery = settings.Dns.DohMaxServersPerQuery
		}
		if 0 < settings.Dns.DohHttp2ReadIdleTimeout {
			dohSettings.Http2ReadIdleTimeout = settings.Dns.DohHttp2ReadIdleTimeout
		}
		if 0 < settings.Dns.DohHttp2PingTimeout {
			dohSettings.Http2PingTimeout = settings.Dns.DohHttp2PingTimeout
		}
		if 0 < settings.Dns.DohServerWarmStagger {
			dohSettings.DohServerWarmStagger = settings.Dns.DohServerWarmStagger
		}
	}
	dohSettings.MemoryTarget = dnsMemoryTarget
	// Keep the conservative 750 ms server stagger while the tunnel is
	// forming or has gone stale. Once a real query/warm probe proves the
	// shared path, the resolver uses the shorter warm stagger and reserves a
	// few HTTP slots for those hedges (see DohSettings).
	dohSettings.DohPathWarm = func() bool {
		return !self.tunnelDohCold()
	}
	// a fan-out on a warm path ends at the live settings' attempt cap, so a
	// stalled exit costs a few seconds instead of the flight's budget
	// (DnsUpgradeSettings.WarmAttemptTimeout); so does one after a
	// mid-session network change, at its own cap, until the new path answers
	// (NetworkChangeAttemptTimeout); a first connect's cold path keeps the
	// budget
	dohSettings.DohRequestCap = func() time.Duration {
		if settings := self.settings.Load(); settings != nil && settings.Dns != nil {
			if self.tunnelDohNetworkChanged() {
				return settings.Dns.NetworkChangeAttemptTimeout
			}
			if !self.tunnelDohCold() {
				return settings.Dns.WarmAttemptTimeout
			}
		}
		return 0
	}
	// likewise a dial: through a live exit a connect takes a round trip or
	// two (DnsUpgradeSettings.DohDialTimeout), through a tunnel re-forming
	// after a network change a few more (NetworkChangeDohDialTimeout), while a
	// first connect's cold tunnel parks the dial until it can carry it
	dohSettings.DohDialCap = func() time.Duration {
		if settings := self.settings.Load(); settings != nil && settings.Dns != nil {
			if self.tunnelDohNetworkChanged() {
				return settings.Dns.NetworkChangeDohDialTimeout
			}
			if !self.tunnelDohCold() {
				return settings.Dns.DohDialTimeout
			}
		}
		return 0
	}
	// a dial of a cold tunnel that has carried answers before waits for it in
	// several tries, whose syns stay close together, so it connects soon after
	// the tunnel is back
	dohSettings.DohDialTries = func() []time.Duration {
		if settings := self.settings.Load(); settings != nil && settings.Dns != nil && self.tunnelDohColdAfterAnswer() {
			return settings.Dns.ColdDohDialTries
		}
		return nil
	}
	// an attempt or dial that started without a cap is held to the warm caps
	// from the path's next answer
	dohSettings.DohPathProven = self.tunnelDohNextAnswer
	// and an attempt whose own server sent an error, which comes over a tunnel
	// that carries, to the attempt's from then
	dohSettings.DohErrorCap = func() time.Duration {
		if settings := self.settings.Load(); settings != nil && settings.Dns != nil {
			return settings.Dns.WarmAttemptTimeout
		}
		return 0
	}
	// no exit carries ipv6: the ipv6 servers are left out rather than dialed
	// into a timeout (see SetIpv6Unroutable)
	dohSettings.RemoteIpv6Unroutable = self.isIpv6Unroutable
	// the owner's post quantum setting, from the live settings: the tun's
	// cache and the failover's, both built from these, follow it
	dohSettings.PostQuantumRequired = self.postQuantumRequired
	// carry the last session's per-server ordering into the first fan-outs
	dohSettings.ServerStatsSeed = serverStatsSeed
	dohSettings.CacheMaxEntries = dnsTargetCacheEntries(dnsMemoryTarget.Capacity(), 1024)
	// half the dns target: the cached answers, the fallback's and the
	// failover's eighths and the in-flight requests' quarter
	// (dohCacheTargetRequestByteCount) stay inside the target together
	dohSettings.CacheMaxByteCount = dnsTargetCacheByteCount(dnsMemoryTarget.Capacity(), dohSettings.CacheMaxByteCount, 2)
	// the wave caps what the byte target allows (DnsUpgradeSettings.DohHttpWaveSize)
	muxHttpConcurrency := muxDohHttpConcurrency(dnsMemoryTarget.Capacity(), dohSettings.ResponseMaxByteCount, concurrencyFloor, waveSize)
	dohSettings.MaxConcurrentResolutions = 2 * muxHttpConcurrency
	dohSettings.MaxConcurrentHttpRequests = muxHttpConcurrency
	// record doh server name resolutions into the ip→hostname reverse index,
	// so the block action ignore matcher (which lists the server names)
	// also matches the resolved server addresses
	dohSettings.DohServerResolvedCallback = func(domain string, addrs []netip.Addr) {
		self.reverse.record(addrs, domain)
	}
	dohSettings.DohResultCallback = func(domain string, addrs []netip.Addr, route *DohRoute) {
		self.bindDnsResultToExit(domain, addrs, route)
	}
	return dohSettings
}

// startDnsTcpServer listens on port 53 of the internal stack's first v4
// address (required) and first v6 address (when the stack has one), so a
// truncated query over either family is redirected to a server of the same
// family. Redirected flows keep their original family end to end.
func (self *UpgradeMux) startDnsTcpServer(tun *Tun) error {
	for _, addr := range tun.LocalAddresses() {
		if addr.Is4() && self.dnsTcpLocalAddr.IsValid() ||
			addr.Is6() && self.dnsTcpLocalAddr6.IsValid() {
			continue
		}
		listener, err := tun.ListenTCP(&net.TCPAddr{
			IP:   net.IP(addr.AsSlice()),
			Port: 53,
		})
		if err != nil {
			for _, listener := range self.dnsTcpListeners {
				listener.Close()
			}
			self.dnsTcpListeners = nil
			return fmt.Errorf("listen on internal dns tcp address %s: %w", addr, err)
		}
		if addr.Is4() {
			self.dnsTcpLocalAddr = addr
		} else {
			self.dnsTcpLocalAddr6 = addr
		}
		self.dnsTcpListeners = append(self.dnsTcpListeners, listener)
		go HandleError(func() {
			self.serveDnsTcp(listener)
		})
	}
	if !self.dnsTcpLocalAddr.IsValid() {
		for _, listener := range self.dnsTcpListeners {
			listener.Close()
		}
		self.dnsTcpListeners = nil
		return fmt.Errorf("internal dns tcp server has no IPv4 address")
	}
	return nil
}

// Serves the connections listener accepts, at most maxDnsTcpConnections at
// once. A connection asks one question at a time, on its own goroutine, so it
// counts a flight's charge in the dns memory target while it is open
// (dnsFlightReserveByteCount), never refused for it: the cap bounds the
// connections.
func (self *UpgradeMux) serveDnsTcp(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		select {
		case self.dnsTcpSem <- struct{}{}:
			var memoryTarget *MemoryTarget
			if dns := self.settings.Load().Dns; dns != nil {
				memoryTarget = dns.MemoryTarget
			}
			self.countDnsFlightState(memoryTarget, dnsFlightReserveByteCount)
			go HandleError(func() {
				defer func() { <-self.dnsTcpSem }()
				defer self.releaseDnsFlightState(memoryTarget, dnsFlightReserveByteCount)
				self.handleDnsTcpConnection(conn)
			})
		default:
			// A bounded refusal is preferable to queueing arbitrary accepted
			// sockets and their gVisor buffers. The client can retry after an
			// existing truncation fallback completes.
			conn.Close()
		}
	}
}

func (self *UpgradeMux) handleDnsTcpConnection(conn net.Conn) {
	defer conn.Close()
	var lengthBytes [2]byte
	for {
		if err := conn.SetDeadline(time.Now().Add(dnsTcpIoTimeout)); err != nil {
			return
		}
		if _, err := io.ReadFull(conn, lengthBytes[:]); err != nil {
			return
		}
		queryByteCount := int(binary.BigEndian.Uint16(lengthBytes[:]))
		if queryByteCount < 12 || maxDnsTcpQueryBytes < queryByteCount {
			return
		}
		query := make([]byte, queryByteCount)
		if _, err := io.ReadFull(conn, query); err != nil {
			return
		}
		if !self.answerDnsTcpQuery(query, func(response []byte) bool {
			if len(response) == 0 || 0xffff < len(response) {
				return false
			}
			frame := make([]byte, 2+len(response))
			binary.BigEndian.PutUint16(frame[:2], uint16(len(response)))
			copy(frame[2:], response)
			for 0 < len(frame) {
				n, err := conn.Write(frame)
				if err != nil || n <= 0 {
					return false
				}
				frame = frame[n:]
			}
			return true
		}) {
			return
		}
	}
}

// Returns the complete response for callers without a stream.
func (self *UpgradeMux) resolveDnsTcpQuery(query []byte) []byte {
	var response []byte
	self.answerDnsTcpQuery(query, func(wire []byte) bool {
		response = wire
		return true
	})
	return response
}

// Keeps a native lookup admitted until the stream write has finished.
func (self *UpgradeMux) answerDnsTcpQuery(query []byte, deliver func([]byte) bool) bool {
	var parser dnsmessage.Parser
	header, err := parser.Start(query)
	if err != nil || header.Response {
		return false
	}
	question, err := parser.Question()
	if err != nil {
		return false
	}
	domain := strings.ToLower(strings.TrimSuffix(question.Name.String(), "."))
	responder := &dnsResponder{id: header.ID, question: question, edns: DnsQueryHasOpt(&parser)}
	if self.dnsLookups.enabled() {
		// the start of the query's lookup latency (recordDnsLookup)
		responder.arrivalTime = time.Now()
	}
	// a failure code, which no resolver answered
	serverFailure := func() []byte {
		failure, _ := buildDnsStatusResponse(header.ID, question, dnsmessage.RCodeServerFailure, false)
		self.recordDnsLookup(DnsLookup{
			Name:        domain,
			Type:        question.Type,
			Answered:    true,
			Rcode:       dnsmessage.RCodeServerFailure,
			arrivalTime: responder.arrivalTime,
		})
		return failure
	}

	// resolver.arpa is a locally served special-use zone (RFC 9462 §6.1).
	// A tunnel DNS forwarder must not ask an unrelated upstream resolver to
	// designate encrypted DNS on its behalf. We expose no OS-level designated
	// resolver—the mux already upgrades ordinary DNS internally—so answer every
	// name and type in the zone with prompt NODATA.
	if isResolverArpaDomain(domain) {
		response, _ := buildDnsResponse(header.ID, question, nil, 0)
		self.recordDnsLookup(dnsAddressLookup(responder, domain, nil, false, dnsAnswerOrigin{source: DnsLookupSourceLocal}))
		return deliver(response)
	}

	// a name the local zone owns, ahead of a bypass, as over UDP
	if response, owned := self.localZoneResponse(header.ID, question, domain); owned {
		return response != nil && deliver(response)
	}

	// a bypassed name resolves natively, as over UDP (answerSplitBypassDns)
	if splitBypass := self.splitBypass.Load(); splitBypass != nil && splitBypass.ResolvesNatively(domain) {
		delivered := false
		splitBypass.nativeQuery(self.ctx, self, nativeQueryStream, header.ID, question, domain, func(response []byte, addrs []netip.Addr, rcode dnsmessage.RCode) {
			self.recordDnsLookup(dnsNativeLookup(responder, domain, addrs, rcode))
			delivered = deliver(response)
		})
		return delivered
	}

	if blocker := self.getBlocker(); blocker != nil && blocker.BlockHost(domain) {
		var responseTtl uint32
		if settings := self.settings.Load(); settings != nil && settings.Dns != nil {
			responseTtl = settings.Dns.ResponseTtl
		}
		var addrs []netip.Addr
		switch question.Type {
		case dnsmessage.TypeA:
			addrs = []netip.Addr{netip.IPv4Unspecified()}
		case dnsmessage.TypeAAAA:
			addrs = []netip.Addr{netip.IPv6Unspecified()}
		}
		response, _ := buildDnsResponse(header.ID, question, addrs, responseTtl)
		self.recordDnsLookup(dnsAddressLookup(responder, domain, addrs, true, dnsAnswerOrigin{source: DnsLookupSourceBlocker}))
		return deliver(response)
	}

	timeout := dnsTcpIoTimeout
	if settings := self.settings.Load(); settings != nil && settings.Dns != nil &&
		0 < settings.Dns.ResolveTimeout {
		timeout = min(timeout, settings.Dns.ResolveTimeout)
	}
	queryCtx, cancel := context.WithTimeout(self.ctx, timeout)
	defer cancel()

	key := NewDohKey(question.Type.String(), domain)
	self.firstLoad.dnsStart(key)
	self.appAskedTime.Store(time.Now())
	tunnelDohGeneration := self.tunnelDohGeneration.Load()
	// the resolver or, while failed over, the failover: one of them, never
	// both; an attempt the warm cap ended is retried at once (forwardTunnelDoh)
	result, primary := self.forwardTunnelDoh(queryCtx, question.Type, domain)
	self.firstLoad.dnsDone(key, result.usable)
	if !result.usable {
		self.recordTunnelDohFailure(tunnelDohGeneration)
		return deliver(serverFailure())
	}
	if result.stale {
		self.recordTunnelDohFailure(tunnelDohGeneration)
	} else {
		self.markTunnelDohProvenForGeneration(tunnelDohGeneration)
	}
	// the TTLs the OS is told (answerTtl)
	response := self.answerTtlResponse(result.response, result.stale)

	switch question.Type {
	case dnsmessage.TypeA, dnsmessage.TypeAAAA:
		result := parseDohWire(response, question.Type)
		addrs := make([]netip.Addr, 0, len(result.AddrTtls))
		for addr := range result.AddrTtls {
			addrs = append(addrs, addr)
		}
		// a sink answer is delivered but never named (ADBLOCK3RD B4)
		if 0 < len(addrs) && !dnsSinkAddrs(addrs) {
			self.reverse.record(addrs, domain)
		}
	case dnsTypeSvcb, dnsTypeHttps:
		if hints := parseHttpsHints(response); 0 < len(hints) {
			self.reverse.record(hints, domain)
		}
	}

	patched, ok := dnsResponseForResponder(response, responder)
	if !ok {
		return deliver(serverFailure())
	}
	blockAnswer := dnsResponseBlockAnswer(response)
	if blockAnswer {
		self.blockedAnswerCount.Add(1)
	}
	self.recordDnsLookup(dnsForwardedLookup(responder, domain, response, blockAnswer, dnsForwardOrigin(dnsTunnelLookupSource(primary), result)))
	return deliver(patched)
}

func dnsTcpFlowKeyFrom(ip net.IP, port int) (dnsTcpFlowKey, bool) {
	addr, ok := netIPAddr(ip)
	if !ok || port < 0 || 0xffff < port {
		return dnsTcpFlowKey{}, false
	}
	return dnsTcpFlowKey{
		clientAddr: addr,
		clientPort: uint16(port),
	}, true
}

// dnsTcpLocalAddrFor is the internal server address for a client's family,
// or the zero Addr when the stack has none for that family.
func (self *UpgradeMux) dnsTcpLocalAddrFor(ipVersion int) netip.Addr {
	switch ipVersion {
	case 4:
		return self.dnsTcpLocalAddr
	case 6:
		return self.dnsTcpLocalAddr6
	default:
		return netip.Addr{}
	}
}

func (self *UpgradeMux) rememberDnsTcpFlow(ipPath *IpPath) bool {
	key, ok := dnsTcpFlowKeyFrom(ipPath.SourceIp, ipPath.SourcePort)
	serverAddr, serverOk := netIPAddr(ipPath.DestinationIp)
	if !ok || !serverOk || key.clientAddr.Is4() != serverAddr.Is4() {
		return false
	}
	now := time.Now()
	self.dnsTcpLock.Lock()
	defer self.dnsTcpLock.Unlock()

	if _, exists := self.dnsTcpFlows[key]; !exists && maxDnsTcpFlows <= len(self.dnsTcpFlows) {
		var oldestKey dnsTcpFlowKey
		var oldestTime time.Time
		foundOldest := false
		for candidate, flow := range self.dnsTcpFlows {
			if dnsTcpFlowTtl < now.Sub(flow.lastActive) {
				delete(self.dnsTcpFlows, candidate)
				continue
			}
			if !foundOldest || flow.lastActive.Before(oldestTime) {
				oldestKey = candidate
				oldestTime = flow.lastActive
				foundOldest = true
			}
		}
		if maxDnsTcpFlows <= len(self.dnsTcpFlows) && foundOldest {
			delete(self.dnsTcpFlows, oldestKey)
		}
	}
	self.dnsTcpFlows[key] = dnsTcpFlow{
		serverAddr: serverAddr,
		lastActive: now,
	}
	return true
}

func (self *UpgradeMux) dnsTcpServerForClient(ipPath *IpPath) (netip.Addr, bool) {
	key, ok := dnsTcpFlowKeyFrom(ipPath.DestinationIp, ipPath.DestinationPort)
	if !ok {
		return netip.Addr{}, false
	}
	now := time.Now()
	self.dnsTcpLock.Lock()
	defer self.dnsTcpLock.Unlock()
	flow, ok := self.dnsTcpFlows[key]
	if !ok {
		return netip.Addr{}, false
	}
	if dnsTcpFlowTtl < now.Sub(flow.lastActive) {
		delete(self.dnsTcpFlows, key)
		return netip.Addr{}, false
	}
	flow.lastActive = now
	self.dnsTcpFlows[key] = flow
	if ipPath.Rst {
		delete(self.dnsTcpFlows, key)
	}
	return flow.serverAddr, true
}

// rewriteDnsTcpAddress changes one address of a non-fragmented TCP packet
// to `address`, which must be of the packet's own family, and recomputes the
// checksums (the v4 header checksum and the transport checksum with the
// family's pseudo header). A v6 packet may carry extension headers; a v6
// fragment cannot be rewritten. Callers own and may mutate packet.
func rewriteDnsTcpAddress(packet []byte, address netip.Addr, source bool) bool {
	if len(packet) == 0 {
		return false
	}
	switch packet[0] >> 4 {
	case 4:
		if !address.Is4() || len(packet) < Ipv4HeaderSizeWithoutExtensions {
			return false
		}
		headerByteCount := int(packet[0]&0x0f) * 4
		totalByteCount := int(binary.BigEndian.Uint16(packet[2:4]))
		if headerByteCount < Ipv4HeaderSizeWithoutExtensions ||
			totalByteCount < headerByteCount+TcpHeaderSizeWithoutExtensions ||
			len(packet) < totalByteCount ||
			packet[9] != byte(ipProtocolNumberTcp) ||
			binary.BigEndian.Uint16(packet[6:8])&0x3fff != 0 {
			return false
		}
		address4 := address.As4()
		if source {
			copy(packet[12:16], address4[:])
		} else {
			copy(packet[16:20], address4[:])
		}
		packet[10], packet[11] = 0, 0
		binary.BigEndian.PutUint16(
			packet[10:12],
			checksumFinish(checksumAdd(0, packet[:headerByteCount])),
		)
		transport := packet[headerByteCount:totalByteCount]
		transport[16], transport[17] = 0, 0
		binary.BigEndian.PutUint16(
			transport[16:18],
			transportChecksum(ipProtocolNumberTcp, packet[12:16], packet[16:20], transport),
		)
		return true
	case 6:
		if !address.Is6() || address.Is4In6() {
			return false
		}
		nextHeader, transportOffset, payloadEnd, ok := ipv6TransportOffset(packet)
		if !ok || nextHeader != ipProtocolNumberTcp ||
			payloadEnd < transportOffset+TcpHeaderSizeWithoutExtensions {
			return false
		}
		address16 := address.As16()
		if source {
			copy(packet[8:24], address16[:])
		} else {
			copy(packet[24:40], address16[:])
		}
		transport := packet[transportOffset:payloadEnd]
		transport[16], transport[17] = 0, 0
		binary.BigEndian.PutUint16(
			transport[16:18],
			transportChecksum(ipProtocolNumberTcp, packet[8:24], packet[24:40], transport),
		)
		return true
	default:
		return false
	}
}

func (self *UpgradeMux) handleDnsTcpPacket(ipPath *IpPath, packet []byte) bool {
	localAddr := self.dnsTcpLocalAddrFor(ipPath.Version)
	if !localAddr.IsValid() || !self.rememberDnsTcpFlow(ipPath) {
		return true // claimed and fail-closed; never leak to the advertised identity
	}
	redirected := append([]byte(nil), packet...)
	if !rewriteDnsTcpAddress(redirected, localAddr, false) {
		return true
	}
	if _, err := self.mux.Tun().Write(redirected); err != nil {
		if log := self.mux.log.V(2); log.Enabled() {
			log.Infof("[dns]tcp redirect failed: %s\n", err)
		}
	}
	return true
}

// onPump recognizes replies emitted by the internal TCP/53 server, restores
// the advertised server address, and sends them downstream instead of out the
// tunnel as ordinary stack-originated traffic.
func (self *UpgradeMux) onPump(packet []byte) bool {
	var ipPath IpPath
	if _, err := parseIpPathWithPayloadBorrowed(packet, &ipPath); err != nil ||
		ipPath.Protocol != IpProtocolTcp ||
		ipPath.SourcePort != 53 {
		return false
	}
	localAddr := self.dnsTcpLocalAddrFor(ipPath.Version)
	source, ok := netIPAddr(ipPath.SourceIp)
	if !ok || !localAddr.IsValid() || source != localAddr {
		return false
	}
	serverAddr, ok := self.dnsTcpServerForClient(&ipPath)
	if !ok {
		return false
	}
	defer MessagePoolReturn(packet)
	if !rewriteDnsTcpAddress(packet, serverAddr, true) {
		return true
	}
	self.mux.deliverDownstream(self.source, self.provideMode, &ipPath, packet)
	return true
}

// Claims and terminates intercepted DNS (UDP/TCP 53) and HTTP (TCP/80), and refuses
// TCP/853 toward the DNS stand-in (refuseStandInDot); everything else passes through to the
// upstream. TCP/443 passes through too, but is first observed for its TLS SNI (never claimed),
// and so does a UDP/443 QUIC client Initial.
// The claim decision is a pure function of (protocol, dst port), plus the destination address
// for TCP/853, so it is read from a cheap, allocation-free header peek — only a claimed flow
// (or a header the peek can't classify, e.g. IPv6 extension headers) needs the allocating full
// parse. This keeps the pass-through bulk off the parse/allocation path entirely.
func (self *UpgradeMux) onSend(source TransferPath, provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool {
	// first-load timeline: one atomic load once deactivated (see firstLoadTimeline)
	self.firstLoad.observeSend(packet)
	var tls tlsSegment
	switch peekClaim(packet, &tls) {
	case peekOther:
		return false // not a claimable flow — pass through without parsing
	case peekHttp:
		// block drops claimed plaintext HTTP; otherwise it passes through unchanged. neither
		// needs the full parse, so the pass-through :80 bulk stays off the allocating parse path.
		return self.httpBlocked()
	case peekTls:
		// observe the ClientHello for its SNI, then always pass through — TLS is never
		// claimed, only named. peekClaim already extracted the flow/payload while classifying,
		// so the sniffer reassembles from that segment without re-walking the L4 headers.
		self.sni.observeSegment(tls)
		return false
	case peekQuic:
		// likewise the ClientHello a QUIC client Initial carries (ip_sni_quic.go)
		self.sni.observeQuic(tls)
		return false
	case peekDot:
		// DoT is claimed only toward the DNS stand-in, and only to refuse it
		return self.refuseStandInDot(source, provideMode, packet)
	}
	// peekDns or peekUndecided — classify with the authoritative full parse
	ipPath, payload, err := ParseIpPathWithPayload(packet)
	if err != nil {
		return false
	}
	switch {
	case IpProtocolUdp == ipPath.Protocol && 53 == ipPath.DestinationPort:
		if settings := self.settings.Load(); settings != nil &&
			settings.Dns != nil && settings.Dns.Resolver != nil {
			return self.handleDns(source, provideMode, ipPath, payload)
		}
		return false // DNS interception disabled — pass through to the egress
	case IpProtocolTcp == ipPath.Protocol && 53 == ipPath.DestinationPort:
		if settings := self.settings.Load(); settings != nil &&
			settings.Dns != nil && settings.Dns.Resolver != nil {
			return self.handleDnsTcpPacket(ipPath, packet)
		}
		return false
	case IpProtocolTcp == ipPath.Protocol && 80 == ipPath.DestinationPort:
		return self.httpBlocked() // reached via peekUndecided (e.g. IPv6 extension headers)
	case IpProtocolTcp == ipPath.Protocol && 853 == ipPath.DestinationPort:
		return self.refuseStandInDot(source, provideMode, packet) // likewise, a header the peek deferred
	}
	return false
}

// Classifies one exact directional flow once while preserving content state
// that inherently advances for each ordered packet. A claimed group is
// consumed in full; malformed content inside an intercepted flow fails closed
// instead of decomposing the group into independently routed packets.
func (self *UpgradeMux) onSendGroup(
	source TransferPath,
	provideMode protocol.ProvideMode,
	group *ipPacketGroup,
	timeout time.Duration,
) bool {
	if group == nil || group.ipPath == nil || len(group.packets) == 0 {
		return true
	}
	for _, packet := range group.packets {
		self.firstLoad.observeSend(packet)
	}

	ipPath := group.ipPath
	switch {
	case ipPath.Protocol == IpProtocolTcp && ipPath.DestinationPort == 443:
		for _, packet := range group.packets {
			var segment tlsSegment
			if peekClaim(packet, &segment) == peekTls {
				self.sni.observeSegment(segment)
			}
		}
		return false
	case ipPath.Protocol == IpProtocolUdp && ipPath.DestinationPort == 443:
		// the group's QUIC client Initials, in order; every datagram passes through
		for _, packet := range group.packets {
			var segment tlsSegment
			if peekClaim(packet, &segment) == peekQuic {
				self.sni.observeQuic(segment)
			}
		}
		return false
	case ipPath.Protocol == IpProtocolTcp && ipPath.DestinationPort == 80:
		return self.httpBlocked()
	case ipPath.Protocol == IpProtocolTcp && ipPath.DestinationPort == 853:
		// one exact flow: refused as a whole toward the DNS stand-in,
		// otherwise passed through as a whole
		destination, _ := netip.AddrFromSlice(ipPath.DestinationIp)
		if !self.dnsStandIn(destination) {
			return false
		}
		for _, packet := range group.packets {
			self.refuseStandInDot(source, provideMode, packet)
		}
		return true
	case ipPath.Protocol == IpProtocolUdp && ipPath.DestinationPort == 53:
		settings := self.settings.Load()
		if settings == nil || settings.Dns == nil || settings.Dns.Resolver == nil {
			return false
		}
		for _, packet := range group.packets {
			packetPath, payload, err := ParseIpPathWithPayload(packet)
			if err == nil {
				self.handleDns(source, provideMode, packetPath, payload)
			}
		}
		return true
	case ipPath.Protocol == IpProtocolTcp && ipPath.DestinationPort == 53:
		settings := self.settings.Load()
		if settings == nil || settings.Dns == nil || settings.Dns.Resolver == nil {
			return false
		}
		for _, packet := range group.packets {
			packetPath, err := ParseIpPath(packet)
			if err == nil {
				self.handleDnsTcpPacket(packetPath, packet)
			}
		}
		return true
	default:
		return false
	}
}

// httpBlocked reports whether claimed plaintext HTTP (TCP/80) should be dropped (block mode);
// otherwise it passes through to the egress unchanged.
func (self *UpgradeMux) httpBlocked() bool {
	s := self.settings.Load()
	return s.Http != nil && HttpUpgradeBlock == s.Http.Mode
}

// The default DNS stand-ins of both families (see DefaultDnsUpgradeMaskAddress
// and DefaultDnsUpgradeMaskAddressIpv6).
var defaultDnsStandIns = [...]netip.Addr{
	netip.MustParseAddr(DefaultDnsUpgradeMaskAddress),
	netip.MustParseAddr(DefaultDnsUpgradeMaskAddressIpv6),
}

// Reports whether a destination is a DNS stand-in while the mux owns DNS: the
// resolver's DnsUpgradeMaskAddress, or a default stand-in of either family.
// These are the addresses the platform advertises as the tunnel's DNS servers,
// and by design nothing serves DNS at them: the mux claims :53 before a packet
// gets there. With DNS interception disabled the mux owns no stand-in and every
// address passes through.
func (self *UpgradeMux) dnsStandIn(addr netip.Addr) bool {
	settings := self.settings.Load()
	if settings == nil || settings.Dns == nil || settings.Dns.Resolver == nil || !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if maskAddr, err := netip.ParseAddr(settings.Dns.Resolver.DnsUpgradeMaskAddress); err == nil && addr == maskAddr.Unmap() {
		return true
	}
	return slices.Contains(defaultDnsStandIns[:], addr)
}

// Refuses DoT (TCP/853) toward a DNS stand-in with a local TCP reset and never
// forwards it; it reports whether the segment was claimed. Android in Automatic
// Private DNS mode probes DoT on 853 of every DNS server it is given and uses
// cleartext :53 once the probe fails. Toward the stand-in that probe used to be
// dialed out through an exit to an address with no listener and waited out its
// timeout; refused here, it fails at once and the device falls back to the :53
// the mux resolves. DoT to any other address -- a resolver the user chose, such
// as strict Private DNS -- passes through unchanged. The reset is the one a
// closed port answers with (RST|ACK for a SYN), built and returned by
// deliverTcpPolicyReset.
func (self *UpgradeMux) refuseStandInDot(source TransferPath, provideMode protocol.ProvideMode, packet []byte) bool {
	// the stand-in check reads the header in place, so DoT to a real resolver
	// passes through without the allocating parse
	if _, destination, ok := ipPacketSourceDestinationAddrs(packet); !ok || !self.dnsStandIn(destination) {
		return false
	}
	ipPath, err := ParseIpPath(packet)
	if err != nil || ipPath.Protocol != IpProtocolTcp || ipPath.DestinationPort != 853 {
		return false
	}
	deliverTcpPolicyReset(self.mux.deliverDownstream, source, provideMode, ipPath.Reverse(), packet)
	return true
}

// SetBlocker installs (or, with nil, removes) the ad/tracker Blocker
// consulted by handleDns for every claimed dns query. the blocker is shared
// with the multi client and owned by the device; enabling/disabling happens
// on the blocker itself.
func (self *UpgradeMux) SetBlocker(blocker Blocker) {
	if blocker == nil {
		self.blocker.Store(nil)
	} else {
		self.blocker.Store(&blocker)
	}
}

func (self *UpgradeMux) getBlocker() Blocker {
	if b := self.blocker.Load(); b != nil {
		return *b
	}
	return nil
}

// Installs (or, with nil, removes) the zone consulted for every claimed dns query,
// over UDP and TCP alike. It answers only what the mux claims: with a nil Resolver
// queries pass through to the egress without reaching it, as they do the blocker.
func (self *UpgradeMux) SetLocalZone(localZone LocalZone) {
	if localZone == nil {
		self.localZone.Store(nil)
	} else {
		self.localZone.Store(&localZone)
	}
}

// The installed zone, or nil when there is none.
func (self *UpgradeMux) getLocalZone() LocalZone {
	if z := self.localZone.Load(); z != nil {
		return *z
	}
	return nil
}

// The reply for a name the local zone owns, built from its addresses of the
// question's type, so a type with none is NODATA. A nil reply with owned set is a
// reply that could not be built, which the caller must not resolve in its place.
// Like a blocked reply it populates neither the reverse index nor the resolver
// cache: it describes this device, and removing the zone takes effect at once.
// A name that waits (WaitingLocalZone) counts as owned and is answered SERVFAIL.
func (self *UpgradeMux) localZoneResponse(id uint16, question dnsmessage.Question, domain string) ([]byte, bool) {
	localZone := self.getLocalZone()
	if localZone == nil {
		return nil, false
	}
	var addrs []netip.Addr
	var ttl uint32
	var owned, waits bool
	if waitingZone, ok := localZone.(WaitingLocalZone); ok {
		addrs, ttl, owned, waits = waitingZone.AnswerOrWait(domain, uint16(question.Type))
	} else {
		addrs, ttl, owned = localZone.Answer(domain, uint16(question.Type))
	}
	if !owned && !waits {
		return nil, false
	}
	var response []byte
	var err error
	if owned {
		response, err = buildDnsResponse(id, question, addrs, ttl)
	} else {
		response, err = buildDnsStatusResponse(id, question, dnsmessage.RCodeServerFailure, false)
	}
	if err != nil {
		return nil, true
	}
	return response, true
}

// SetSplitBypass installs (or, with nil, removes) the device's split tunnel
// bypass (split_bypass.go). A query whose name a host bypass decides is
// answered with the device's own resolver and never reaches the tunnel's
// resolver, the blocker or the ipv6 answer: a bypass is as if URnetwork were
// off. Its addresses go into the reverse index before the answer goes out, so
// the multi client routes them locally by the name.
func (self *UpgradeMux) SetSplitBypass(splitBypass *SplitBypass) {
	self.splitBypass.Store(splitBypass)
}

// Answers a UDP query natively when a host bypass decides its name. Returns
// whether it took the query: answered, or dropped at the lookup cap for the
// client to retry.
func (self *UpgradeMux) answerSplitBypassDns(responder dnsResponder, domain string) bool {
	splitBypass := self.splitBypass.Load()
	if splitBypass == nil || !splitBypass.ResolvesNatively(domain) {
		return false
	}
	splitBypass.nativeQuery(self.ctx, self, nativeQueryDatagram, responder.id, responder.question, domain, func(response []byte, addrs []netip.Addr, rcode dnsmessage.RCode) {
		reverse := responder.reverse
		self.mux.deliverDownstream(responder.source, responder.provideMode, reverse, ipOosPacket(reverse, response))
		self.recordDnsLookup(dnsNativeLookup(&responder, domain, addrs, rcode))
	})
	return true
}

// The lookup a native answer makes (DnsLookupSourceNative).
func dnsNativeLookup(responder *dnsResponder, domain string, addrs []netip.Addr, rcode dnsmessage.RCode) DnsLookup {
	if rcode != dnsmessage.RCodeSuccess {
		return DnsLookup{
			Name:        domain,
			Type:        responder.question.Type,
			Answered:    true,
			Rcode:       rcode,
			Source:      DnsLookupSourceNative,
			arrivalTime: responder.arrivalTime,
		}
	}
	return dnsAddressLookup(responder, domain, addrs, false, dnsAnswerOrigin{source: DnsLookupSourceNative})
}

// SetIpv6Unroutable installs (or, with nil, removes) the predicate that
// reports whether the tunnel currently has no exit able to carry IPv6. While
// it reports true, AAAA queries are answered empty; see the field comment.
func (self *UpgradeMux) SetIpv6Unroutable(ipv6Unroutable func() bool) {
	if ipv6Unroutable == nil {
		self.ipv6Unroutable.Store(nil)
	} else {
		self.ipv6Unroutable.Store(&ipv6Unroutable)
	}
}

func (self *UpgradeMux) isIpv6Unroutable() bool {
	if f := self.ipv6Unroutable.Load(); f != nil {
		return (*f)()
	}
	return false
}

// tunnelDohCold reports whether the tunnel-DoH path is cold: it has never
// answered on this generation (a network change or a settings swap starts a
// new one), its last answer is older than DnsUpgradeSettings.WarmLease, or it
// has failed DnsUpgradeSettings.ColdFailureCount consecutive resolutions. Warm
// is the opposite. While cold, dns pipelines use the short
// ColdLocalFallbackTimeout handicap, a fan-out may use the whole
// ResolveTimeout (no WarmAttemptTimeout cap) unless a mid-session network
// change started the generation (tunnelDohNetworkChanged), and the warm probe
// runs (see ensureColdProber).
func (self *UpgradeMux) tunnelDohCold() bool {
	generation := self.tunnelDohGeneration.Load()
	if self.tunnelDohProvenGeneration.Load() != generation {
		return true
	}
	lastSuccessNanos := self.tunnelDohLastSuccessNanos.Load()
	if lastSuccessNanos == 0 {
		return true
	}
	warmLease, coldFailureCount := self.tunnelDohWarmPolicy()
	return (0 < warmLease && warmLease < time.Since(time.Unix(0, lastSuccessNanos))) ||
		(self.tunnelDohFailureGeneration.Load() == generation &&
			0 < coldFailureCount && int32(coldFailureCount) <= self.tunnelDohFailures.Load())
}

// tunnelDohNetworkChanged reports whether the tunnel DoH is cold after a
// mid-session network change: NetworkChanged started the current generation
// after the tunnel DoH had answered on an earlier one, and nothing has
// answered on it yet. Then the network change caps apply
// (DnsUpgradeSettings.NetworkChangeAttemptTimeout) where a first connect's
// cold tunnel has none. Its first answer ends it for good: a later cold
// phase of the same generation (WarmLease, ColdFailureCount) is an ordinary
// one.
func (self *UpgradeMux) tunnelDohNetworkChanged() bool {
	generation := self.tunnelDohGeneration.Load()
	return self.tunnelDohNetworkChangeGeneration.Load() == generation &&
		self.tunnelDohProvenGeneration.Load() != generation
}

// tunnelDohColdAfterAnswer reports whether the tunnel DoH is cold though the
// current generation has answered: the warm lease passed, or resolutions
// failed in a row. The tunnel did form on this network, so a dial waits for
// one that may be back at any moment (DnsUpgradeSettings.ColdDohDialTries).
func (self *UpgradeMux) tunnelDohColdAfterAnswer() bool {
	return self.tunnelDohProvenGeneration.Load() == self.tunnelDohGeneration.Load() && self.tunnelDohCold()
}

// The live warm lease and cold failure count (DnsUpgradeSettings.WarmLease
// and ColdFailureCount); zero, which disables both, without DNS settings.
func (self *UpgradeMux) tunnelDohWarmPolicy() (time.Duration, int) {
	if settings := self.settings.Load(); settings != nil && settings.Dns != nil {
		return settings.Dns.WarmLease, settings.Dns.ColdFailureCount
	}
	return 0, 0
}

// Records a failed tunnel resolution of generation and starts the cold prober
// once the run reaches DnsUpgradeSettings.ColdFailureCount.
func (self *UpgradeMux) recordTunnelDohFailure(generation uint64) {
	_, coldFailureCount := self.tunnelDohWarmPolicy()
	if failureCount := self.recordTunnelDohFailureForGeneration(generation); 0 < coldFailureCount && int32(coldFailureCount) <= failureCount {
		self.ensureColdProber()
	}
}

// markTunnelDohProven records a tunnel-DoH success: the full fallback handicap
// applies until the bounded warm lease expires.
func (self *UpgradeMux) markTunnelDohProven() {
	self.markTunnelDohProvenForGeneration(self.tunnelDohGeneration.Load())
}

// markTunnelDohProvenForGeneration publishes a success only when its resolver
// generation is still current. NetworkChanged and SetSettings invalidate the
// generation before touching connections, so a late completion from an old
// socket cannot make the replacement path appear warm.
func (self *UpgradeMux) markTunnelDohProvenForGeneration(generation uint64) bool {
	answerCancel, ok := func() (context.CancelFunc, bool) {
		self.tunnelDohStateLock.Lock()
		defer self.tunnelDohStateLock.Unlock()
		if self.tunnelDohGeneration.Load() != generation {
			return nil, false
		}
		self.tunnelDohLastSuccessNanos.Store(time.Now().UnixNano())
		self.tunnelDohFailures.Store(0)
		self.tunnelDohFailureGeneration.Store(generation)
		// Publish the matching generation last. A lock-free reader that observes
		// it also observes the success time and cleared failure count above.
		self.tunnelDohProvenGeneration.Store(generation)
		answerCancel := self.tunnelDohAnswerCancel
		self.tunnelDohAnswerCtx = nil
		self.tunnelDohAnswerCancel = nil
		return answerCancel, true
	}()
	if answerCancel != nil {
		// the path is warm: the attempts and dials without a cap get one
		answerCancel()
	}
	return ok
}

// A context that ends at the next tunnel DoH answer of the current generation
// (DohSettings.DohPathProven), shared by every attempt and dial that waits for
// one. One that never comes leaves nothing running.
func (self *UpgradeMux) tunnelDohNextAnswer() context.Context {
	self.tunnelDohStateLock.Lock()
	defer self.tunnelDohStateLock.Unlock()
	if self.tunnelDohAnswerCtx == nil {
		self.tunnelDohAnswerCtx, self.tunnelDohAnswerCancel = context.WithCancel(context.Background())
	}
	return self.tunnelDohAnswerCtx
}

// markTunnelDohUnproven advances the resolver generation and clears failures.
// A success from the prior generation may still complete, but its tagged
// publication is rejected by markTunnelDohProvenForGeneration. The resolver's
// health starts over with the generation, cold on the resolver, so a network
// change or a settings swap ends a failover (see resetResolverHealth).
func (self *UpgradeMux) markTunnelDohUnproven() uint64 {
	return self.advanceTunnelDohGeneration(false)
}

// markTunnelDohUnproven for a network change: once an earlier generation was
// proven, the new one is a mid-session one (tunnelDohNetworkChanged).
func (self *UpgradeMux) markTunnelDohNetworkChanged() uint64 {
	return self.advanceTunnelDohGeneration(true)
}

// Starts the next generation (markTunnelDohUnproven), mid-session for a
// network change after a proven generation, published with the generation so
// no reader sees the new generation without it.
func (self *UpgradeMux) advanceTunnelDohGeneration(networkChange bool) uint64 {
	generation := func() uint64 {
		self.tunnelDohStateLock.Lock()
		defer self.tunnelDohStateLock.Unlock()
		generation := self.tunnelDohGeneration.Load() + 1
		if networkChange && self.tunnelDohProvenGeneration.Load() != 0 {
			self.tunnelDohNetworkChangeGeneration.Store(generation)
		}
		self.tunnelDohGeneration.Store(generation)
		self.tunnelDohLastSuccessNanos.Store(0)
		self.tunnelDohFailures.Store(0)
		self.tunnelDohFailureGeneration.Store(generation)
		return generation
	}()
	self.resetResolverHealth(generation)
	return generation
}

// recordTunnelDohFailureForGeneration counts a failure only for its current
// resolver generation. It returns the current consecutive count, or zero for a
// stale completion.
func (self *UpgradeMux) recordTunnelDohFailureForGeneration(generation uint64) int32 {
	self.tunnelDohStateLock.Lock()
	defer self.tunnelDohStateLock.Unlock()
	if self.tunnelDohGeneration.Load() != generation {
		return 0
	}
	if self.tunnelDohFailureGeneration.Load() != generation {
		self.tunnelDohFailureGeneration.Store(generation)
		self.tunnelDohFailures.Store(0)
	}
	failureCount := self.tunnelDohFailures.Load() + 1
	self.tunnelDohFailures.Store(failureCount)
	return failureCount
}

// dnsColdProbeDelay returns the bounded exponential delay after failureCount
// failed probes. The first failed attempt waits initialDelay, each subsequent
// one doubles it, and arithmetic saturates at maxDelay.
func dnsColdProbeDelay(failureCount int, initialDelay time.Duration, maxDelay time.Duration) time.Duration {
	if initialDelay <= 0 {
		return time.Millisecond
	}
	if maxDelay <= 0 || maxDelay < initialDelay {
		maxDelay = initialDelay
	}
	delay := initialDelay
	for i := 1; i < failureCount && delay < maxDelay; i++ {
		if maxDelay/2 < delay {
			return maxDelay
		}
		delay *= 2
	}
	return min(delay, maxDelay)
}

func (self *UpgradeMux) coldDohProbeNeeded() bool {
	return self.dnsUpgradeEnabled() && (self.dnsProbeRequested.Load() ||
		(self.fallbackDohCache.Load() != nil && self.tunnelDohCold()))
}

// dnsUpgradeEnabled reports whether this mux owns DNS interception. An
// UpgradeMux may exist only for HTTP/SNI policy with Dns nil; in that mode its
// internal Tun still has a DohCache for implementation uniformity, but it must
// not open speculative DoH connections or retain their retry workers.
func (self *UpgradeMux) dnsUpgradeEnabled() bool {
	return dnsResolverSettings(self.settings.Load()) != nil
}

// AnswersDns reports whether the mux answers its host's DNS questions itself. A
// question then opens no flow: it is one of at most MaxInflightQueries pipelines and
// MaxWaitingQueries waiting questions (DnsUpgradeSettings), whatever its host asks.
func (self *UpgradeMux) AnswersDns() bool {
	return self.dnsUpgradeEnabled()
}

// ensureColdProber starts at most one background warm-probe worker. A cold mux
// with a local fallback keeps retrying because otherwise a 250ms fallback win
// can cancel every tunnel query and pin the privacy-leaking cold state forever.
// WarmDns can also request one attempt when no fallback is configured.
func (self *UpgradeMux) ensureColdProber() bool {
	if self.ctx.Err() != nil || !self.coldDohProbeNeeded() {
		return false
	}
	if !self.dnsProberRunning.CompareAndSwap(false, true) {
		return false
	}
	go HandleError(self.runColdDohProber)
	return true
}

func (self *UpgradeMux) runColdDohProber() {
	defer func() {
		self.dnsProberRunning.Store(false)
		// Close the CAS handoff race: a path change can request a probe while
		// this worker is returning but before running becomes false.
		if self.ctx.Err() == nil && self.coldDohProbeNeeded() {
			self.ensureColdProber()
		}
	}()

	// A wake queued for the worker that just retired is already represented by
	// dnsProbeRequested/cold state; consume it before the first immediate probe
	// so it cannot cause a duplicate immediate retry.
	select {
	case <-self.dnsProberWake:
	default:
	}

	failureCount := 0
	serverCount := 2
	for self.coldDohProbeNeeded() {
		self.dnsProbeRequested.Store(false)
		generation := self.tunnelDohGeneration.Load()
		warmFunction := self.tunnelDohWarmFunction
		if warmFunction == nil {
			return
		}
		if warmFunction(self.ctx, serverCount) {
			if self.markTunnelDohProvenForGeneration(generation) {
				return
			}
			// The path changed while the request was in flight. Its result is
			// valid DNS data but cannot prove the replacement generation.
			self.dnsProbeRequested.Store(true)
			serverCount = 2
			continue
		}
		if self.fallbackDohCache.Load() == nil {
			// With no local fallback there is no leak/handicap to recover from;
			// an explicit WarmDns request is one-shot.
			return
		}

		failureCount++
		serverCount = 1
		delay := dnsColdProbeDelay(
			failureCount,
			self.dnsProbeInitialDelay,
			self.dnsProbeMaxDelay,
		)
		select {
		case <-self.ctx.Done():
			return
		case <-self.dnsProberWake:
			// A network/resolver change deserves an immediate two-server probe
			// and a fresh backoff sequence.
			failureCount = 0
			serverCount = 2
		case <-time.After(delay):
		}
	}
}

func (self *UpgradeMux) wakeColdProber() {
	if !self.dnsUpgradeEnabled() {
		self.dnsProbeRequested.Store(false)
		return
	}
	self.dnsProbeRequested.Store(true)
	if self.ensureColdProber() {
		return
	}
	select {
	case self.dnsProberWake <- struct{}{}:
	default:
	}
}

func (self *UpgradeMux) warmFallbackDns() {
	if !self.dnsUpgradeEnabled() || self.ctx.Err() != nil || self.fallbackDohCache.Load() == nil || !self.fallbackWarmWindowOpen() {
		self.fallbackDohWarmPending.Store(false)
		return
	}
	self.fallbackDohWarmPending.Store(true)
	if !self.fallbackDohWarmerRunning.CompareAndSwap(false, true) {
		return
	}
	go HandleError(func() {
		defer func() {
			self.fallbackDohWarmerRunning.Store(false)
			// Preserve a request that raced the final pending check.
			if self.ctx.Err() == nil && self.fallbackDohWarmPending.Load() {
				self.warmFallbackDns()
			}
		}()
		for self.fallbackDohWarmPending.Swap(false) {
			if self.ctx.Err() != nil {
				return
			}
			fallback := self.fallbackDohCache.Load()
			warmFunction := self.fallbackDohWarmFunction
			if fallback == nil || warmFunction == nil || !self.fallbackWarmWindowOpen() {
				return
			}
			warmFunction(self.ctx, fallback, 2)
		}
	})
}

// Whether the host fallback may warm now: outside the connect window of a
// FallbackUntilTunnelReady fallback a warm would be a host-network query the
// fallback itself may no longer make (see fallbackWindowOpen).
func (self *UpgradeMux) fallbackWarmWindowOpen() bool {
	fallbackUntilTunnelReady := false
	if settings := self.settings.Load(); settings != nil && settings.Dns != nil {
		fallbackUntilTunnelReady = settings.Dns.FallbackUntilTunnelReady
	}
	return self.fallbackWindowOpen(fallbackUntilTunnelReady)
}

// WarmDns opens the DoH server connections in the background, ahead of the first user query:
// the tunnel resolver's connections (TCP+TLS+h2 through the tunnel — the dials park until the
// window can carry traffic and complete at the earliest usable moment, so calling this right
// after the mux is wired to the egress self-times to tunnel-up) and the local fallback's
// (which answer the first cold-phase queries). A successful tunnel warm also proves the
// tunnel-DoH path (see tunnelDohCold); a failed one starts the cold probe loop.
func (self *UpgradeMux) WarmDns() {
	self.wakeColdProber()
	self.warmFallbackDns()
}

// NetworkChanged reacts to a host network path change: the DoH work of the
// old path rides sockets that may be bound to the dead path, so every DoH
// cache of the mux withdraws it (DohCache.NetworkChanged): its in-flight
// requests and dials, those net/http detached included, are canceled and its
// connections closed, idle or in use, and each question they served asks
// again on the new path within its own deadline. A lookup of the host
// fallback does not ask again: it may ask the host only within its connect
// window, and the question's tunnel lookup goes on. The answer caches are
// kept: resolved records stay valid across a path change. Until the withdrawn
// requests return their slots, the new path's requests, the cold prober's
// warm first among them, take the caches' recovery slots
// (DohSettings.NetworkChangeRecoverySlots). The tunnel-DoH is treated as
// unproven again so lookups race the short cold fallback until it re-proves
// over the new path (see tunnelDohCold), and its attempts and dials keep the
// network change caps meanwhile (tunnelDohNetworkChanged). A failed over mux
// starts again on its resolver (see markTunnelDohUnproven).
func (self *UpgradeMux) NetworkChanged() {
	// the new generation, with its caps, before the withdrawn questions ask
	// again
	self.markTunnelDohNetworkChanged()
	self.mux.Tun().DohCache().NetworkChanged()
	if failover := self.failoverDohCache.Load(); failover != nil {
		failover.NetworkChanged()
	}
	if fallback := self.fallbackDohCache.Load(); fallback != nil {
		// the host fallback's work is withdrawn too, but its lookups do not
		// ask the host again: by then its connect window may have closed
		// (FallbackUntilTunnelReady), and the question's tunnel worker goes
		// on
		fallback.networkChangedWithoutRetry()
	}
	self.wakeColdProber()
	self.warmFallbackDns()
}

// DnsServerScores returns the tunnel path's per-server DoH success scores for
// the owner to persist and pass back as DnsUpgradeSettings.ServerStatsSeed.
// Do not merge the local fallback scores: public DNS services are anycast, so
// a server that is fastest from the phone's host egress can map to a different
// site and be slow through the selected tunnel provider. Mixing the paths made
// the next public-page load prefer an unrelated local-path winner.
func (self *UpgradeMux) DnsServerScores() map[string]float64 {
	return self.mux.Tun().DohCache().ServerScores()
}

// FirstLoadSamples returns the first-load timeline measurements recorded since this mux's
// construction (see firstLoadTimeline): dns query→answer and tcp/443 syn→synack / first byte
// for the first flows after connect.
func (self *UpgradeMux) FirstLoadSamples() []*FirstLoadSample {
	return self.firstLoad.Samples()
}

// peekResult classifies a send packet by the flow the mux may claim, so the common pass-through
// bulk (peekOther) and pass-through TCP/80 (peekHttp, not blocking) are decided without the
// allocating full parse. Only DNS and unclassifiable packets parse.
type peekResult int

const (
	peekOther     peekResult = iota // not a claimable flow → pass through
	peekDns                         // UDP/TCP 53 (DNS)
	peekHttp                        // TCP/80 (HTTP)
	peekTls                         // TCP/443 (observed for SNI, never claimed)
	peekUndecided                   // header can't be classified cheaply → full parse
	peekDot                         // TCP/853 (DoT: refused only toward the DNS stand-in)
	peekQuic                        // UDP/443 QUIC client Initial (observed for SNI, never claimed)
)

// peekClaim classifies a packet from the fixed IP/L4 header offsets without allocating
// (ParseIpPathWithPayload allocates the IpPath and an address backing per call). peekUndecided
// means the header can't be classified cheaply — IPv6 with extension headers, or a
// short/unsupported header — and the caller must fall back to the full parse.
//
// For a TCP/443 packet (peekTls) it also fills *seg with the flow 4-tuple and TCP payload, so
// the SNI sniffer can reassemble without re-walking the L4 headers, and likewise with the UDP
// payload for a UDP/443 datagram that starts with a QUIC client Initial (peekQuic, see
// ip_sni_quic.go); any other UDP/443 datagram, the 1-RTT bulk of QUIC, is peekOther after one
// byte compare. seg is left untouched for every other result. Pass a throwaway *tlsSegment when
// only the classification is wanted.
func peekClaim(packet []byte, seg *tlsSegment) peekResult {
	if len(packet) < 20 {
		return peekUndecided
	}
	switch packet[0] >> 4 {
	case 4:
		ihl := int(packet[0]&0x0f) * 4
		if ihl < 20 || len(packet) < ihl+4 {
			return peekUndecided
		}
		switch packet[9] { // protocol
		case 6: // tcp
			switch int(packet[ihl+2])<<8 | int(packet[ihl+3]) {
			case 53:
				return peekDns
			case 80:
				return peekHttp
			case 853:
				return peekDot
			case 443:
				totalLen := int(packet[2])<<8 | int(packet[3])
				if totalLen < ihl || len(packet) < totalLen {
					totalLen = len(packet)
				}
				src, _ := netip.AddrFromSlice(packet[12:16])
				dst, _ := netip.AddrFromSlice(packet[16:20])
				if s, ok := tcpSegment443(packet, ihl, totalLen, src, dst); ok {
					*seg = s
					return peekTls
				}
				return peekOther
			}
			return peekOther
		case 17: // udp
			switch int(packet[ihl+2])<<8 | int(packet[ihl+3]) {
			case 53:
				return peekDns
			case 443:
				totalLen := int(packet[2])<<8 | int(packet[3])
				if totalLen < ihl || len(packet) < totalLen {
					totalLen = len(packet)
				}
				if srcPort, payload, ok := quicInitialDatagram443(packet, ihl, totalLen); ok {
					src, _ := netip.AddrFromSlice(packet[12:16])
					dst, _ := netip.AddrFromSlice(packet[16:20])
					*seg = tlsSegment{
						flow: sniFlowKey{
							srcAddr: src,
							srcPort: srcPort,
							dstAddr: dst,
							dstPort: 443,
						},
						payload: payload,
					}
					return peekQuic
				}
			}
			return peekOther
		case 1: // icmp: passthrough, never claimed
			return peekOther
		default:
			return peekOther // not tcp/udp: never claimed
		}
	case 6:
		if len(packet) < 40 {
			return peekUndecided
		}
		// walk any extension chain to the transport (ip_ipv6_ext.go). a v6
		// fragment has no transport header to classify and is left to the
		// full parse, which rejects it until reassembly
		nextHeader, transportOffset, end, ok := ipv6TransportOffset(packet)
		if !ok {
			return peekUndecided
		}
		if len(packet) < transportOffset+4 {
			return peekUndecided
		}
		switch nextHeader {
		case ipProtocolNumberTcp:
			switch int(packet[transportOffset+2])<<8 | int(packet[transportOffset+3]) {
			case 53:
				return peekDns
			case 80:
				return peekHttp
			case 853:
				return peekDot
			case 443:
				src, _ := netip.AddrFromSlice(packet[8:24])
				dst, _ := netip.AddrFromSlice(packet[24:40])
				if s, ok := tcpSegment443(packet, transportOffset, end, src, dst); ok {
					*seg = s
					return peekTls
				}
				return peekOther
			}
			return peekOther
		case ipProtocolNumberUdp:
			switch int(packet[transportOffset+2])<<8 | int(packet[transportOffset+3]) {
			case 53:
				return peekDns
			case 443:
				if srcPort, payload, ok := quicInitialDatagram443(packet, transportOffset, end); ok {
					src, _ := netip.AddrFromSlice(packet[8:24])
					dst, _ := netip.AddrFromSlice(packet[24:40])
					*seg = tlsSegment{
						flow: sniFlowKey{
							srcAddr: src.Unmap(),
							srcPort: srcPort,
							dstAddr: dst.Unmap(),
							dstPort: 443,
						},
						payload: payload,
					}
					return peekQuic
				}
			}
			return peekOther
		case ipProtocolNumberIcmp6: // passthrough, never claimed
			return peekOther
		default:
			return peekOther // not tcp/udp: never claimed
		}
	default:
		return peekUndecided
	}
}

// dnsResponder is one claimed client query awaiting the shared resolution of its
// question: enough to synthesize that client's exact reply — its transaction id and
// question (casing preserved, for clients that randomize it) — on its reversed path.
type dnsResponder struct {
	id       uint16
	question dnsmessage.Question
	// Whether the client's query carried an OPT record (RFC 6891).
	// A forwarded response loses its OPT record for a client that sent none
	// (see dnsResponseForResponder): every DoH query asks with OPT.
	edns        bool
	source      TransferPath
	provideMode protocol.ProvideMode
	reverse     *IpPath
	// when the query reached the mux, for its lookup's latency
	// (recordDnsLookup); zero when unknown
	arrivalTime time.Time
}

// dnsFlight is the shared resolution pipeline for one in-flight question (see
// UpgradeMux.inflight). All fields are guarded by inflightLock.
type dnsFlight struct {
	responders []dnsResponder
	// replied is set when responders have been snapshotted; the generation
	// remains installed until its workers/accounting finish, so late arrivals
	// cannot join a snapshot that was already delivered.
	replied bool
	// staleReplied is set when the snapshot was answered stale
	// (DnsUpgradeSettings.StaleAnswerTimeout): the live lookup goes on to
	// refresh the cache, and a late arrival is answered stale at once.
	staleReplied bool
	// accounted makes raw-forward completion idempotent across the normal
	// fan-out and its panic-safe outer defer.
	accounted bool
	// workers is the outstanding pipeline goroutine count; the flight is removed when it
	// reaches 0 without a reply (resolution failed: send nothing, the clients retry)
	workers int
	// cancel is shared by every worker in an A/AAAA race. The first
	// authoritative answer cancels its losing sibling, and the flight remains
	// in inflight until all workers have observed cancellation and exited.
	cancel context.CancelFunc
	// the dns memory target the flight's charges were taken from, the mux's
	// when the flight started, and what it holds there: the flight itself,
	// each further responder and each further worker
	// (dnsFlightReserveByteCount, dnsResponderReserveByteCount,
	// dnsFlightWorkerReserveByteCount). Given back when it retires
	// (retireDnsFlight).
	memoryTarget      *MemoryTarget
	reservedByteCount ByteCount
}

// dnsWaitingQuestion is a question that waits for a pipeline to end
// (UpgradeMux.waitingQuestions): its flight has its responders and no worker yet,
// and counts a responder's charge for each of them.
type dnsWaitingQuestion struct {
	key       DohKey
	flight    *dnsFlight
	startTime time.Time
}

// Counts the charge of one more worker of fl (dnsFlightWorkerReserveByteCount)
// in its dns memory target (countDnsFlightState): a fallback or stale worker
// starts with its charge counted, never skipped for it.
func (self *UpgradeMux) countDnsFlightWorker(fl *dnsFlight) {
	self.countDnsFlightState(fl.memoryTarget, dnsFlightWorkerReserveByteCount)
	self.inflightLock.Lock()
	defer self.inflightLock.Unlock()
	fl.reservedByteCount += dnsFlightWorkerReserveByteCount
}

// Counts byteCount of the state of questions in flight in the dns memory
// target, and has its retained state give way to it (MemoryTarget.Charge):
// small work, never refused (owner 2026-12-19: count all, limit the big).
// Given back with releaseDnsFlightState. Called with no lock held.
func (self *UpgradeMux) countDnsFlightState(memoryTarget *MemoryTarget, byteCount ByteCount) {
	func() {
		self.inflightLock.Lock()
		defer self.inflightLock.Unlock()
		self.inflightChargeByteCount += byteCount
	}()
	memoryTarget.Charge(byteCount)
}

func (self *UpgradeMux) releaseDnsFlightState(memoryTarget *MemoryTarget, byteCount ByteCount) {
	func() {
		self.inflightLock.Lock()
		defer self.inflightLock.Unlock()
		self.inflightChargeByteCount -= byteCount
	}()
	memoryTarget.Release(byteCount)
}

// handleDns claims a single DNS query and answers it from the resolver cache when
// the cache holds a fresh answer (see answerFromCache), else attaches it to the
// resolution pipeline for its question — joining the in-flight pipeline when one
// exists, else starting one (resolution can block on the network, so it runs
// asynchronously via the Tun's DohCache). The pipeline writes each attached client
// its own response and records the IP→hostname mapping. A/AAAA are synthesized from
// the address cache;
// every other record type is forwarded opaquely over DoH so the advertised DNS
// identity never needs to be a real resolver. SVCB/HTTPS ipv4hint/ipv6hint addresses
// are additionally recorded into the reverse index. When a raw forward cannot answer
// the client gets a prompt SERVFAIL, and an over-UDP-size record gets a truncated
// (TC) reply instead of hanging on a claimed query.
//
// The parsed question is a value (dnsmessage copies the name into a fixed array), and
// the reversed path owns its address bytes, so nothing aliases the recycled packet
// buffer across the pipeline goroutines.
func (self *UpgradeMux) handleDns(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, payload []byte) bool {
	var parser dnsmessage.Parser
	header, err := parser.Start(payload)
	if err != nil {
		return false
	}
	if header.Response {
		// not a question: claimed as every message to the port is, with no reply
		return true
	}
	question, err := parser.Question()
	if err != nil {
		return false
	}
	edns := DnsQueryHasOpt(&parser)
	// lower cased: clients that randomize query casing (dns 0x20) must coalesce,
	// cache, and record as one name — the reverse index and its learned callbacks
	// key on this. The client's reply echoes the original-cased question, which is
	// carried separately on the responder.
	domain := strings.ToLower(strings.TrimSuffix(question.Name.String(), "."))

	responder := dnsResponder{
		id:          header.ID,
		question:    question,
		edns:        edns,
		source:      source,
		provideMode: provideMode,
		// the response flows from the queried resolver back to the client
		reverse: ipPath.Reverse(),
	}
	if self.dnsLookups.enabled() {
		// the start of the query's lookup latency (recordDnsLookup)
		responder.arrivalTime = time.Now()
	}

	// resolver.arpa is a locally served special-use zone (RFC 9462 §6.1).
	// Android performs `_dns.resolver.arpa` SVCB discovery before ordinary
	// lookups. Forwarding that query over a cold tunnel both gives the wrong
	// resolver's designation and can hold the first load until the raw-DoH
	// timeout. The mux already provides encrypted resolution internally, so it
	// advertises no additional OS-level resolver and returns NODATA locally.
	if isResolverArpaDomain(domain) {
		respPayload, err := buildDnsResponse(header.ID, question, nil, 0)
		if err != nil {
			return false
		}
		reverse := responder.reverse
		self.mux.deliverDownstream(source, provideMode, reverse, ipOosPacket(reverse, respPayload))
		self.recordDnsLookup(dnsAddressLookup(&responder, domain, nil, false, dnsAnswerOrigin{source: DnsLookupSourceLocal}))
		return true
	}

	// a name the local zone owns is answered here for every query type, ahead
	// of the blocker. The query stays claimed even when no reply can be built:
	// an unclaimed query would go out the egress, naming a private host.
	if respPayload, owned := self.localZoneResponse(header.ID, question, domain); owned {
		if respPayload != nil {
			reverse := responder.reverse
			self.mux.deliverDownstream(source, provideMode, reverse, ipOosPacket(reverse, respPayload))
		}
		return true
	}

	// a name a split tunnel bypass decides resolves natively, as if
	// URnetwork were off: never through the tunnel's resolver (owner,
	// 2026-12-21), and ahead of the blocker and the ipv6 answer, which
	// describe the tunnel (SetSplitBypass)
	if self.answerSplitBypassDns(responder, domain) {
		return true
	}

	// the blocker consults every query type, ahead of any resolution or
	// caching: a blocked name answers A/AAAA with the unspecified address
	// (the OS fails the connect instantly and locally) and every other type
	// — notably HTTPS/SVCB (65), whose ipv4hint/ipv6hint would bypass the
	// null A/AAAA — with an empty NOERROR. blocked replies never populate
	// the reverse index or the resolver cache, so toggling the blocker
	// takes effect immediately.
	if blocker := self.getBlocker(); blocker != nil && blocker.BlockHost(domain) {
		var responseTtl uint32
		if dns := self.settings.Load().Dns; dns != nil {
			responseTtl = dns.ResponseTtl
		}
		var addrs []netip.Addr
		switch question.Type {
		case dnsmessage.TypeA:
			addrs = []netip.Addr{netip.IPv4Unspecified()}
		case dnsmessage.TypeAAAA:
			addrs = []netip.Addr{netip.IPv6Unspecified()}
		}
		respPayload, err := buildDnsResponse(header.ID, question, addrs, responseTtl)
		if err != nil {
			return false
		}
		reverse := responder.reverse
		self.mux.deliverDownstream(source, provideMode, reverse, ipOosPacket(reverse, respPayload))
		self.recordDnsLookup(dnsAddressLookup(&responder, domain, addrs, true, dnsAnswerOrigin{source: DnsLookupSourceBlocker}))
		return true
	}

	// while no exit can carry v6, an AAAA answers empty NOERROR locally so
	// the app connects over v4 at once instead of timing out on a v6 address
	// the tunnel cannot route (IPV6.md B6). Never cached and never recorded
	// in the reverse index: the answer describes the tunnel, not the name.
	if question.Type == dnsmessage.TypeAAAA && self.isIpv6Unroutable() {
		var responseTtl uint32
		if dns := self.settings.Load().Dns; dns != nil {
			responseTtl = dns.ResponseTtl
		}
		respPayload, err := buildDnsResponse(header.ID, question, nil, responseTtl)
		if err != nil {
			return false
		}
		reverse := responder.reverse
		self.mux.deliverDownstream(source, provideMode, reverse, ipOosPacket(reverse, respPayload))
		self.recordDnsLookup(dnsAddressLookup(&responder, domain, nil, false, dnsAnswerOrigin{source: DnsLookupSourceLocal}))
		return true
	}

	// A/AAAA resolve-and-synthesize; every other record type is forwarded
	// opaquely. Both coalesce on the same bounded in-flight machinery.
	var recordType string
	forward := false
	switch question.Type {
	case dnsmessage.TypeA:
		recordType = "A"
	case dnsmessage.TypeAAAA:
		recordType = "AAAA"
	default:
		recordType = question.Type.String()
		forward = true
	}

	key := NewDohKey(recordType, domain)
	// a cached answer goes out at once, ahead of the in-flight cap: a burst of
	// new names that fills the cap must not drop the names the cache holds
	if self.answerFromCache(responder, forward, question.Type, recordType, domain) {
		return true
	}
	self.appAskedTime.Store(time.Now())
	fl, answerStale := self.attachDnsResponder(key, responder)
	if answerStale {
		// the flight answered stale and refreshes: so is this query, at once
		self.answerStaleFromCache(responder, forward, question.Type, recordType, domain)
		return true
	}
	if fl != nil {
		if forward {
			self.startRawForwardPipeline(key, fl, question.Type, domain)
		} else {
			self.startDnsPipeline(key, fl, recordType, domain)
		}
	}
	return true
}

// answerFromCache answers one query from the tunnel DoH cache in use alone,
// without a pipeline or an in-flight slot, and reports whether it did: a fresh
// address answer (DohCache.cachedLookup) for A and AAAA, a fresh raw response
// (DohCache.cachedForward) for a forwarded type, each with its remaining TTL
// (answerTtl). A cache hit is no evidence of the tunnel's health either way.
func (self *UpgradeMux) answerFromCache(responder dnsResponder, forward bool, qType dnsmessage.Type, recordType string, domain string) bool {
	cache, primary := self.activeTunnelDohCache()
	origin := dnsAnswerOrigin{source: dnsTunnelLookupSource(primary), cached: true}
	now := time.Now()
	if forward {
		response, ok := cache.cachedForward(qType, domain, now)
		if !ok {
			return false
		}
		self.deliverRawForwardResponse([]dnsResponder{responder}, domain, self.answerTtlResponse(response, false), origin)
		return true
	}
	result, ok := cache.cachedLookup(recordType, domain, now)
	if !ok {
		return false
	}
	self.deliverDnsAnswer([]dnsResponder{responder}, domain, result.addrs, result.blocked, self.answerTtl(result.ttl, false), origin)
	return true
}

// answerStaleFromCache answers a query whose flight answered stale and goes on
// refreshing: from the cache when the refresh already landed, else with the
// retained stale answer at StaleAnswerTtl. With neither the query is dropped,
// and the client's retry finds the refreshed answer.
func (self *UpgradeMux) answerStaleFromCache(responder dnsResponder, forward bool, qType dnsmessage.Type, recordType string, domain string) {
	if self.answerFromCache(responder, forward, qType, recordType, domain) {
		return
	}
	cache, primary := self.activeTunnelDohCache()
	origin := dnsAnswerOrigin{source: dnsTunnelLookupSource(primary), stale: true}
	now := time.Now()
	if forward {
		if response, ok := cache.staleForward(qType, domain, now); ok {
			self.deliverRawForwardResponse([]dnsResponder{responder}, domain, self.answerTtlResponse(response, true), origin)
		}
		return
	}
	if addrs, ok := cache.staleLookup(recordType, domain, now); ok {
		self.deliverDnsAnswer([]dnsResponder{responder}, domain, addrs, false, self.answerTtl(0, true), origin)
	}
}

// The TTL the OS resolver is told for an upstream answer whose records stay
// valid for ttl seconds: capped at MaxAnswerTtl, or StaleAnswerTtl for a stale
// answer (see DnsUpgradeSettings).
func (self *UpgradeMux) answerTtl(ttl uint32, stale bool) uint32 {
	var maxAnswerTtl uint32
	var staleAnswerTtl uint32
	if settings := self.settings.Load(); settings != nil && settings.Dns != nil {
		maxAnswerTtl = settings.Dns.MaxAnswerTtl
		staleAnswerTtl = settings.Dns.StaleAnswerTtl
	}
	if stale {
		return staleAnswerTtl
	}
	if 0 < maxAnswerTtl {
		return min(ttl, maxAnswerTtl)
	}
	return ttl
}

// A forwarded response with each record's TTL as answerTtl tells the OS. A
// response whose records do not walk is returned as it is.
func (self *UpgradeMux) answerTtlResponse(response []byte, stale bool) []byte {
	adjusted, ok := dnsResponseWithTtls(response, func(ttl uint32) uint32 {
		return self.answerTtl(ttl, stale)
	})
	if !ok {
		return response
	}
	return adjusted
}

// deliverDnsAnswer sends an address answer to each responder with its own
// transaction id and question, at ttl. The addresses are recorded in the
// reverse index under domain, unless they are a sink answer (0.0.0.0, ::); a
// sink, or an empty answer that a filter blocked, is a block answer and is
// counted per delivery (DnsResolverHealth.BlockedAnswerCount, ADBLOCK3RD B4).
// Each delivery is recorded as a lookup from origin (recordDnsLookup).
func (self *UpgradeMux) deliverDnsAnswer(responders []dnsResponder, domain string, addrs []netip.Addr, blocked bool, ttl uint32, origin dnsAnswerOrigin) {
	sink := dnsSinkAddrs(addrs)
	if 0 < len(addrs) && !sink {
		self.reverse.record(addrs, domain)
	}
	blockAnswer := sink || (blocked && len(addrs) == 0)
	for i := range responders {
		r := &responders[i]
		respPayload, err := buildDnsResponse(r.id, r.question, addrs, ttl)
		if err != nil {
			continue
		}
		self.mux.deliverDownstream(r.source, r.provideMode, r.reverse, ipOosPacket(r.reverse, respPayload))
		if blockAnswer {
			self.blockedAnswerCount.Add(1)
		}
		self.recordDnsLookup(dnsAddressLookup(r, domain, addrs, blockAnswer, origin))
	}
}

// isResolverArpaDomain reports whether domain belongs to the locally served
// resolver.arpa zone. domain is normally normalized by handleDns or
// resolveDnsTcpQuery; trimming here keeps the helper safe for direct callers.
func isResolverArpaDomain(domain string) bool {
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	return domain == "resolver.arpa" || strings.HasSuffix(domain, ".resolver.arpa")
}

// attachDnsResponder attaches a claimed query to the resolution pipeline for its
// question: it joins the in-flight pipeline when one exists (client retransmits and
// a burst's duplicate lookups attach as responders, ~100 bytes, instead of spawning
// their own pipelines), starts a new flight otherwise, has the question wait while
// MaxInflightQueries pipelines run (startWaitingDnsFlights starts it), or drops the
// query at the caps (MaxWaitingQueries, MaxRespondersPerQuestion) — the client
// retries, which bounds burst memory regardless of client behavior. It returns the
// new flight when the caller must start the
// pipeline, else nil, and answerStale when the question's flight already answered
// stale and goes on refreshing, so the caller answers the query stale at once. The
// caller checks the cache first (answerFromCache): the caps bound resolution, and
// an answer the cache holds needs none. A new flight, and a responder that joins one,
// counts its charge in the dns memory target, never refused for it (owner
// 2026-12-19: count all, limit the big), and the target's retained state gives way
// to it.
func (self *UpgradeMux) attachDnsResponder(key DohKey, responder dnsResponder) (newFlight *dnsFlight, answerStale bool) {
	newFlight, answerStale, countedTarget := self.tryAttachDnsResponder(key, responder)
	// with the flights' lock let go, the retained state gives way to what the
	// query counted (MemoryTarget.GiveWay)
	countedTarget.GiveWay()
	return newFlight, answerStale
}

// attachDnsResponder under the flights' lock: returns the target the query
// counted its charge in, nil when it counted none.
func (self *UpgradeMux) tryAttachDnsResponder(key DohKey, responder dnsResponder) (newFlight *dnsFlight, answerStale bool, countedTarget *MemoryTarget) {
	self.inflightLock.Lock()
	defer self.inflightLock.Unlock()
	if fl, ok := self.inflight[key]; ok {
		// An answer has already snapshotted this flight's responders. Keep the
		// flight counted until its losing workers exit, but do not attach a
		// responder that could no longer receive that answer.
		if fl.replied {
			return nil, fl.staleReplied, nil
		}
		return nil, false, self.joinDnsFlightWithLock(fl, responder)
	}
	for _, waiting := range self.waitingQuestions {
		if waiting.key == key {
			return nil, false, self.joinDnsFlightWithLock(waiting.flight, responder)
		}
	}
	maxInflight, maxWaiting := self.dnsQuestionLimits()
	var memoryTarget *MemoryTarget
	if dns := self.settings.Load().Dns; dns != nil {
		memoryTarget = dns.MemoryTarget
	}
	if maxInflight <= len(self.inflight) || 0 < len(self.waitingQuestions) {
		// every pipeline runs, or older questions still wait for one that ended
		if maxWaiting <= len(self.waitingQuestions) {
			// at the question caps: drop (the client retries; the oldest go first)
			return nil, false, nil
		}
		memoryTarget.Count(dnsResponderReserveByteCount)
		self.inflightChargeByteCount += dnsResponderReserveByteCount
		if last := len(self.pausedQuestions) - 1; 0 <= last {
			// its pipeline would do nothing for longest
			close(self.pausedQuestions[last])
			self.pausedQuestions = self.pausedQuestions[:last]
		}
		self.waitingQuestions = append(self.waitingQuestions, dnsWaitingQuestion{
			key: key,
			flight: &dnsFlight{
				responders:        []dnsResponder{responder},
				memoryTarget:      memoryTarget,
				reservedByteCount: dnsResponderReserveByteCount,
			},
			startTime: time.Now(),
		})
		return nil, false, memoryTarget
	}
	memoryTarget.Count(dnsFlightReserveByteCount)
	self.inflightChargeByteCount += dnsFlightReserveByteCount
	fl := &dnsFlight{
		responders:        []dnsResponder{responder},
		memoryTarget:      memoryTarget,
		reservedByteCount: dnsFlightReserveByteCount,
	}
	self.inflight[key] = fl
	return fl, false, memoryTarget
}

// Waits for the next try of a question that no server was reached for, and reports
// whether it may be made: not once ctx is done, nor once another question waits for
// a pipeline, which this one then gives up at once. A browser can do without the
// HTTPS record, not without the address.
func (self *UpgradeMux) pauseRawDnsFlight(ctx context.Context, timeout time.Duration) bool {
	giveWay := make(chan struct{})
	paused := func() bool {
		self.inflightLock.Lock()
		defer self.inflightLock.Unlock()
		if 0 < len(self.waitingQuestions) {
			return false
		}
		self.pausedQuestions = append(self.pausedQuestions, giveWay)
		return true
	}()
	if !paused {
		return false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-giveWay:
	case <-ctx.Done():
	}
	self.inflightLock.Lock()
	defer self.inflightLock.Unlock()
	index := slices.Index(self.pausedQuestions, giveWay)
	if index < 0 {
		return false
	}
	self.pausedQuestions = slices.Delete(self.pausedQuestions, index, index+1)
	return ctx.Err() == nil
}

// The questions that may resolve at once and those that may wait for them
// (DnsUpgradeSettings.MaxInflightQueries, MaxWaitingQueries).
func (self *UpgradeMux) dnsQuestionLimits() (maxInflight int, maxWaiting int) {
	maxInflight = defaultMaxInflightDnsQueries
	maxWaiting = defaultMaxWaitingDnsQueries
	if dns := self.settings.Load().Dns; dns != nil {
		if 0 < dns.MaxInflightQueries {
			maxInflight = dns.MaxInflightQueries
		}
		if dns.MaxWaitingQueries != 0 {
			maxWaiting = max(0, dns.MaxWaitingQueries)
		}
	}
	return
}

// Attaches a responder to a flight of its question that has not answered, one that
// resolves or one that waits. Returns the target it counted its charge in, nil for a
// query that attached nothing: a retransmit, or one past MaxRespondersPerQuestion.
// Called with the flights' lock held.
func (self *UpgradeMux) joinDnsFlightWithLock(fl *dnsFlight, responder dnsResponder) *MemoryTarget {
	for _, r := range fl.responders {
		if r.id == responder.id && r.reverse.DestinationPort == responder.reverse.DestinationPort && r.reverse.DestinationIp.Equal(responder.reverse.DestinationIp) {
			// a retransmit of an attached query; it is answered when the pipeline replies
			return nil
		}
	}
	maxResponders := defaultMaxDnsRespondersPerQuestion
	if dns := self.settings.Load().Dns; dns != nil && 0 < dns.MaxRespondersPerQuestion {
		maxResponders = dns.MaxRespondersPerQuestion
	}
	if maxResponders <= len(fl.responders) {
		// over the responder cap: drop (the client retries into the answer cache)
		return nil
	}
	fl.memoryTarget.Count(dnsResponderReserveByteCount)
	self.inflightChargeByteCount += dnsResponderReserveByteCount
	fl.responders = append(fl.responders, responder)
	fl.reservedByteCount += dnsResponderReserveByteCount
	return fl.memoryTarget
}

// Starts the pipelines of the questions that wait, oldest first, while fewer than
// MaxInflightQueries run. A question that has waited ResolveTimeout, what its
// pipeline would have had, ends unanswered instead: its clients have given up, and
// the ones behind it have not. Called with no lock held, by the owner of a flight
// that retired.
func (self *UpgradeMux) startWaitingDnsFlights() {
	for {
		key, fl, expired := self.takeWaitingDnsQuestion()
		if fl == nil {
			return
		}
		if expired {
			for i := range fl.responders {
				self.recordDnsLookup(dnsUnansweredLookup(&fl.responders[i], key.Domain))
			}
			self.releaseDnsFlightState(fl.memoryTarget, fl.reservedByteCount)
			continue
		}
		// with the flights' lock let go, the retained state gives way to the
		// pipeline's charge (MemoryTarget.GiveWay)
		fl.memoryTarget.GiveWay()
		// handleDns's own choice, from the question every responder asked
		switch qType := fl.responders[0].question.Type; qType {
		case dnsmessage.TypeA, dnsmessage.TypeAAAA:
			self.startDnsPipeline(key, fl, key.RecordType, key.Domain)
		default:
			self.startRawForwardPipeline(key, fl, qType, key.Domain)
		}
	}
}

// Takes the oldest question that waits, nil for none or while MaxInflightQueries
// pipelines run. It is one of the flights then, with a pipeline's charge, unless it
// expired: a closed mux expires every one.
func (self *UpgradeMux) takeWaitingDnsQuestion() (key DohKey, fl *dnsFlight, expired bool) {
	maxInflight, _ := self.dnsQuestionLimits()
	var resolveTimeout time.Duration
	if dns := self.settings.Load().Dns; dns != nil {
		resolveTimeout = dns.ResolveTimeout
	}
	self.inflightLock.Lock()
	defer self.inflightLock.Unlock()
	if len(self.waitingQuestions) == 0 {
		return DohKey{}, nil, false
	}
	oldest := self.waitingQuestions[0]
	expired = self.ctx.Err() != nil || 0 < resolveTimeout && resolveTimeout <= time.Since(oldest.startTime)
	if !expired && maxInflight <= len(self.inflight) {
		return DohKey{}, nil, false
	}
	self.waitingQuestions = slices.Delete(self.waitingQuestions, 0, 1)
	if len(self.waitingQuestions) == 0 {
		// a burst's slots go with it
		self.waitingQuestions = nil
	}
	if expired {
		return oldest.key, oldest.flight, true
	}
	// the first responder's charge is part of the flight's
	pipelineByteCount := dnsFlightReserveByteCount - dnsResponderReserveByteCount
	oldest.flight.memoryTarget.Count(pipelineByteCount)
	self.inflightChargeByteCount += pipelineByteCount
	oldest.flight.reservedByteCount += pipelineByteCount
	self.inflight[oldest.key] = oldest.flight
	return oldest.key, oldest.flight, false
}

// startDnsPipeline resolves one question and fans the first successful answer out to
// the flight's responders, exactly once, retiring the flight. A later identical query
// is answered from the resolver cache (answerFromCache). When the cache retains an
// expired answer still stale-usable and the live lookup has not answered within
// StaleAnswerTimeout, the responders get that stale answer instead, and the live
// lookup goes on to refresh the cache (RFC 8767).
func (self *UpgradeMux) startDnsPipeline(key DohKey, fl *dnsFlight, recordType string, domain string) {
	var resolveTimeout time.Duration
	var localFallbackTimeout time.Duration
	var coldLocalFallbackTimeout time.Duration
	var fallbackUntilTunnelReady bool
	var staleAnswerTimeout time.Duration
	if dns := self.settings.Load().Dns; dns != nil {
		resolveTimeout = dns.ResolveTimeout
		localFallbackTimeout = dns.LocalFallbackTimeout
		coldLocalFallbackTimeout = dns.ColdLocalFallbackTimeout
		fallbackUntilTunnelReady = dns.FallbackUntilTunnelReady
		staleAnswerTimeout = dns.StaleAnswerTimeout
	}
	fallback := self.fallbackDohCache.Load()
	if fallback != nil && !self.fallbackWindowOpen(fallbackUntilTunnelReady) {
		// the connect window has closed, or cannot be seen open: only the
		// tunnel resolvers answer (DnsUpgradeSettings.FallbackUntilTunnelReady)
		fallback = nil
	}
	// while the tunnel-DoH is cold (unproven, or stalled after consecutive failures),
	// shorten the fallback handicap so lookups stay responsive through connect — the
	// accepted startup-leak window. The unraced warm probe is what re-proves the tunnel
	// and restores the full handicap (cold-phase query workers are canceled when the
	// fallback wins, so they can lose every race). Only when the fallback is enabled at
	// all (configured AND a base handicap set) — the cold phase must never re-enable a
	// fallback the settings disabled.
	if fallback != nil && 0 < localFallbackTimeout && 0 < coldLocalFallbackTimeout && self.tunnelDohCold() {
		// min: the cold phase only ever shortens the handicap
		localFallbackTimeout = min(localFallbackTimeout, coldLocalFallbackTimeout)
		self.ensureColdProber()
	}
	self.firstLoad.dnsStart(key)

	var queryCtx context.Context
	var queryCancel context.CancelFunc
	if 0 < resolveTimeout {
		queryCtx, queryCancel = context.WithTimeout(self.ctx, resolveTimeout)
	} else {
		queryCtx, queryCancel = context.WithCancel(self.ctx)
	}
	fallbackWorker := fallback != nil && 0 < localFallbackTimeout
	// a stale answer can only come from an entry already stale-usable now: an
	// entry fresh now was answered from the cache (answerFromCache)
	tunnelCache, tunnelCachePrimary := self.activeTunnelDohCache()
	staleWorker := false
	if 0 < staleAnswerTimeout {
		_, staleWorker = tunnelCache.staleLookup(recordType, domain, time.Now())
	}
	// each worker past the tunnel's counts its charge (countDnsFlightWorker):
	// the tunnel worker resolves with the flight's own
	if fallbackWorker {
		self.countDnsFlightWorker(fl)
	}
	if staleWorker {
		self.countDnsFlightWorker(fl)
	}
	// the fallback and stale workers end at any answer, a stale one included;
	// the tunnel worker ends only at a fresh answer, so it refreshes the cache
	// behind a stale one. The tunnel worker tells them it answered fresh
	// (tunnelOk). Built for those workers only.
	var answeredCtx context.Context
	var answeredCancel context.CancelFunc
	var tunnelOk chan struct{}
	if fallbackWorker || staleWorker {
		answeredCtx, answeredCancel = context.WithCancel(queryCtx)
		tunnelOk = make(chan struct{})
	}

	// reply delivers the first successful resolution to every attached responder, exactly
	// once, at its TTL (answerTtl). A failure — no records and no authoritative no-record
	// answer, from both the tunnel and the fallback — sends nothing: the clients time out
	// and retry, which the OS tolerates far better than a SERVFAIL or empty NOERROR reply
	// it would surface as "can't resolve address". Only when a tunnel server truncated its
	// answer is that what they get (result.truncated): the client then asks over TCP, or
	// goes on with the name's other addresses. A sink answer (0.0.0.0, ::) and an
	// authoritative miss that was a filtering block (blocked) are block answers: each
	// delivery is counted (DnsResolverHealth.BlockedAnswerCount), and a sink is never
	// named in the reverse index (ADBLOCK3RD B4). A stale answer leaves the tunnel worker
	// resolving; any other cancels every losing worker. source names the worker's
	// resolver in the lookups the delivery records.
	reply := func(result tunnelDohResult, source string) {
		answered := 0 < len(result.addrs) || result.authoritative
		if !answered && !result.truncated {
			return
		}
		var responders []dnsResponder
		var cancel context.CancelFunc
		func() {
			self.inflightLock.Lock()
			defer self.inflightLock.Unlock()
			if fl.replied {
				return
			}
			fl.replied = true
			fl.staleReplied = result.stale
			responders = fl.responders
			if result.stale {
				cancel = answeredCancel
			} else {
				cancel = fl.cancel
			}
		}()
		if responders == nil {
			return
		}
		// Cancel the losing resolver before doing response construction and
		// delivery. The flight remains in the map until workerDone observes
		// every worker exit, so MaxInflightQueries also bounds queued losers.
		if cancel != nil {
			cancel()
		}
		origin := dnsAnswerOrigin{
			source:    source,
			serverUrl: result.server,
			// no network resolution produced it now: the cache answered
			cached: !result.fresh && !result.stale,
			stale:  result.stale,
		}
		if answered {
			self.deliverDnsAnswer(responders, domain, result.addrs, result.blocked, self.answerTtl(result.ttl, result.stale), origin)
		} else {
			self.deliverDnsStatus(responders, domain, dnsmessage.RCodeSuccess, true, dnsAnswerOrigin{source: source})
		}
		self.firstLoad.dnsDone(key, true)
	}

	// workerDone retires the flight once every worker has exited without an answer, so a
	// failed question frees its slot for the clients' retries to start a fresh pipeline.
	// The queries of a failed question are recorded as lookups with no response.
	workerDone := func() {
		var cancel context.CancelFunc
		failed := false
		finished := false
		var failedResponders []dnsResponder
		self.inflightLock.Lock()
		fl.workers -= 1
		if fl.workers == 0 {
			finished = true
			failed = !fl.replied
			if failed {
				// closed to new responders below, so the slice no longer changes
				failedResponders = fl.responders
			}
			// Keep this generation in the map, but closed to new responders,
			// until its first-load accounting is complete. Deleting first
			// creates a gap where a new same-key generation can start and the
			// old dnsDone then consumes the new measurement.
			fl.replied = true
			cancel = fl.cancel
			fl.cancel = nil
		}
		self.inflightLock.Unlock()
		if cancel != nil {
			cancel()
		}
		if failed {
			self.firstLoad.dnsDone(key, false)
			for i := range failedResponders {
				self.recordDnsLookup(dnsUnansweredLookup(&failedResponders[i], domain))
			}
		}
		if finished {
			self.retireDnsFlight(key, fl)
		}
	}

	workers := 1
	if fallbackWorker {
		workers += 1
	}
	if staleWorker {
		workers += 1
	}
	func() {
		self.inflightLock.Lock()
		defer self.inflightLock.Unlock()
		fl.workers = workers
		if answeredCancel == nil {
			fl.cancel = queryCancel
			return
		}
		fl.cancel = func() {
			answeredCancel()
			queryCancel()
		}
	}()

	// primary: resolve over the tunnel-DoH (preferred — egresses the tunnel, no DNS leak),
	// attempt by attempt (see resolveTunnelDoh). While the tunnel DoH is cold, the first
	// connect/TLS over a freshly-connecting tunnel can take tens of seconds within the 60s
	// ResolveTimeout, so a slow attempt waits for the tunnel rather than failing fast; while
	// it is warm an attempt ends at WarmAttemptTimeout and the flight retries at once
	// through other servers and connections.
	go HandleError(func() {
		defer workerDone()
		tunnelDohGeneration := self.tunnelDohGeneration.Load()
		// the resolver's health evidence is recorded attempt by attempt inside
		// (see resolveTunnelDoh)
		result := self.resolveTunnelDoh(queryCtx, recordType, domain)
		if (0 < len(result.addrs) || result.authoritative) && !result.stale {
			// the tunnel path works: restore the full fallback handicap (see tunnelDohCold)
			self.markTunnelDohProvenForGeneration(tunnelDohGeneration)
			if tunnelOk != nil {
				close(tunnelOk) // the tunnel won — signal the fallback to skip its local query (no leak)
			}
		} else if !result.truncated {
			// a failure here includes losing the fallback race (reply cancels the shared
			// ctx) and an answer only stale: one loss can be a hiccup, a run of losses means
			// the tunnel is stalled — flip cold and start the unraced probe that will
			// re-prove recovery. A server that truncated its answer did answer over the
			// tunnel, which is no failure of it
			self.recordTunnelDohFailure(tunnelDohGeneration)
		}
		reply(result, dnsTunnelLookupSource(result.primary))
	})

	// handicapped local fallback: if the tunnel-DoH hasn't produced an answer within
	// LocalFallbackTimeout, also resolve over the LOCAL host egress (bypassing the tunnel). The
	// delay handicaps the local resolver so the tunnel wins whenever it can; the fallback only
	// answers while the tunnel is still establishing, keeping DNS responsive so the OS doesn't tear
	// down the tunnel (at the cost of a brief DNS leak during startup).
	if fallbackWorker {
		go HandleError(func() {
			defer workerDone()
			timer := time.NewTimer(localFallbackTimeout)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-tunnelOk:
				return
			case <-answeredCtx.Done():
				return
			}
			if !self.fallbackWindowOpen(fallbackUntilTunnelReady) {
				// the connect window closed while this query waited its handicap
				return
			}
			reply(tunnelDohResult{dohLookupResult: fallback.lookup(answeredCtx, recordType, domain)}, DnsLookupSourceFallback)
		})
	}

	// the RFC 8767 client response timer: an answer the cache retains stale
	// goes out when the live lookup has not answered within StaleAnswerTimeout,
	// and the tunnel worker goes on refreshing
	if staleWorker {
		go HandleError(func() {
			defer workerDone()
			select {
			case <-time.After(staleAnswerTimeout):
			case <-tunnelOk:
				return
			case <-answeredCtx.Done():
				return
			}
			// read again: a refresh that landed meanwhile answers fresh
			if addrs, ok := tunnelCache.staleLookup(recordType, domain, time.Now()); ok {
				reply(tunnelDohResult{dohLookupResult: dohLookupResult{addrs: addrs, authoritative: true, stale: true}}, dnsTunnelLookupSource(tunnelCachePrimary))
			}
		})
	}
}

// maxForwardedDnsResponse bounds a raw response delivered to the client over
// UDP/53 to the conservative DNS Flag Day EDNS size. A larger record is answered
// with TC so the client retries through the mux's TCP/53 terminator.
const maxForwardedDnsResponse = 1232

// startRawForwardPipeline forwards one non-address question over the tunnel
// DoH (forwardTunnelDoh) and, after the same cold/warm handicap as A/AAAA,
// races the configured local-egress fallback. Chromium commonly waits for
// HTTPS/SVCB alongside the address records before opening an origin; omitting
// the fallback from only this branch let a half-open tunnel request stall an
// otherwise-successful public-page fan-out for the caller's full DNS deadline.
// As for A/AAAA, a response the cache retains stale goes out when the live
// forward has not answered within StaleAnswerTimeout, and the live forward
// goes on to refresh the cache. Every answer carries its TTL as answerTtl
// tells the OS.
func (self *UpgradeMux) startRawForwardPipeline(key DohKey, fl *dnsFlight, qType dnsmessage.Type, domain string) {
	var resolveTimeout time.Duration
	var localFallbackTimeout time.Duration
	var coldLocalFallbackTimeout time.Duration
	var fallbackUntilTunnelReady bool
	var staleAnswerTimeout time.Duration
	if dns := self.settings.Load().Dns; dns != nil {
		resolveTimeout = dns.ResolveTimeout
		localFallbackTimeout = dns.LocalFallbackTimeout
		coldLocalFallbackTimeout = dns.ColdLocalFallbackTimeout
		fallbackUntilTunnelReady = dns.FallbackUntilTunnelReady
		staleAnswerTimeout = dns.StaleAnswerTimeout
	}
	fallback := self.fallbackDohCache.Load()
	if fallback != nil && !self.fallbackWindowOpen(fallbackUntilTunnelReady) {
		// the connect window has closed, or cannot be seen open
		// (DnsUpgradeSettings.FallbackUntilTunnelReady)
		fallback = nil
	}
	if fallback != nil && 0 < localFallbackTimeout && 0 < coldLocalFallbackTimeout && self.tunnelDohCold() {
		localFallbackTimeout = min(localFallbackTimeout, coldLocalFallbackTimeout)
		self.ensureColdProber()
	}
	// a stale response can only come from an entry already stale-usable now:
	// an entry fresh now was answered from the cache (answerFromCache)
	tunnelCache, tunnelCachePrimary := self.activeTunnelDohCache()
	staleWorker := false
	if 0 < staleAnswerTimeout {
		_, staleWorker = tunnelCache.staleForward(qType, domain, time.Now())
	}
	self.firstLoad.dnsStart(key)
	go HandleError(func() {
		succeeded := false
		// Also covers an unexpected resolver/delivery panic: the owned flight
		// and its measurement cannot remain stranded. fanOutRawForward may
		// complete the success path first; both operations are identity-safe
		// and idempotent for the retired generation.
		defer func() { self.completeRawDnsFlight(key, fl, succeeded) }()

		queryCtx := self.ctx
		var queryCancel context.CancelFunc
		if 0 < resolveTimeout {
			queryCtx, queryCancel = context.WithTimeout(self.ctx, resolveTimeout)
		} else {
			queryCtx, queryCancel = context.WithCancel(self.ctx)
		}
		defer queryCancel()
		// each worker past the tunnel's counts its charge
		// (countDnsFlightWorker): the tunnel worker forwards with the
		// flight's own
		fallbackWorker := fallback != nil && 0 < localFallbackTimeout
		if fallbackWorker {
			self.countDnsFlightWorker(fl)
		}
		if staleWorker {
			self.countDnsFlightWorker(fl)
		}
		// the fallback and stale workers end at any answer, a stale one
		// included; the tunnel worker ends only at a fresh answer, so it
		// refreshes the cache behind a stale one. The tunnel worker tells
		// them it answered fresh (tunnelOk). Built for those workers only.
		var answeredCtx context.Context
		var answeredCancel context.CancelFunc
		var tunnelOk chan struct{}
		if fallbackWorker || staleWorker {
			answeredCtx, answeredCancel = context.WithCancel(queryCtx)
			defer answeredCancel()
			tunnelOk = make(chan struct{})
		}

		type rawForwardResult struct {
			response []byte
			ok       bool
			stale    bool
			// who answered, for the lookups the delivery records
			origin dnsAnswerOrigin
		}
		// Every worker sends exactly one result, an empty one when it ends
		// without an answer (a panic included), so the loop below reads one
		// for each and needs no goroutine to close the channel. The tunnel
		// worker alone, as with no fallback and no stale answer, runs on this
		// goroutine: a held flight then keeps one goroutine, not three.
		workerCount := 1
		if fallbackWorker {
			workerCount += 1
		}
		if staleWorker {
			workerCount += 1
		}
		results := make(chan rawForwardResult, workerCount)
		worker := func(work func() rawForwardResult) func() {
			return func() {
				var result rawForwardResult
				defer func() {
					results <- result
				}()
				result = work()
			}
		}

		tunnelWorker := worker(func() rawForwardResult {
			tunnelDohGeneration := self.tunnelDohGeneration.Load()
			// the resolver or, while failed over, the failover: never both
			result, primary := self.forwardTunnelDoh(queryCtx, qType, domain)
			if result.usable && !result.stale {
				self.markTunnelDohProvenForGeneration(tunnelDohGeneration)
				if tunnelOk != nil {
					close(tunnelOk)
				}
			} else {
				self.recordTunnelDohFailure(tunnelDohGeneration)
			}
			return rawForwardResult{
				response: result.response,
				ok:       result.usable,
				stale:    result.stale,
				origin:   dnsForwardOrigin(dnsTunnelLookupSource(primary), result),
			}
		})
		if workerCount == 1 {
			HandleError(tunnelWorker)
		} else {
			go HandleError(tunnelWorker)
		}

		if fallbackWorker {
			go HandleError(worker(func() rawForwardResult {
				timer := time.NewTimer(localFallbackTimeout)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-tunnelOk:
					return rawForwardResult{}
				case <-answeredCtx.Done():
					return rawForwardResult{}
				}
				if !self.fallbackWindowOpen(fallbackUntilTunnelReady) {
					// the connect window closed while this query waited its handicap
					return rawForwardResult{}
				}
				result := fallback.forward(answeredCtx, qType, domain, false)
				return rawForwardResult{
					response: result.response,
					ok:       result.usable,
					stale:    result.stale,
					origin:   dnsForwardOrigin(DnsLookupSourceFallback, result),
				}
			}))
		}

		// the RFC 8767 client response timer (see startDnsPipeline)
		if staleWorker {
			go HandleError(worker(func() rawForwardResult {
				select {
				case <-time.After(staleAnswerTimeout):
				case <-tunnelOk:
					return rawForwardResult{}
				case <-answeredCtx.Done():
					return rawForwardResult{}
				}
				// read again: a refresh that landed meanwhile answers fresh
				if response, ok := tunnelCache.staleForward(qType, domain, time.Now()); ok {
					return rawForwardResult{
						response: response,
						ok:       true,
						stale:    true,
						origin:   dnsAnswerOrigin{source: dnsTunnelLookupSource(tunnelCachePrimary), stale: true},
					}
				}
				return rawForwardResult{}
			}))
		}

		for range workerCount {
			result := <-results
			if succeeded || !result.ok {
				continue
			}
			succeeded = true
			if result.stale {
				// the tunnel worker goes on to refresh the cache
				if answeredCancel != nil {
					answeredCancel()
				}
			} else {
				queryCancel()
			}
			self.deliverRawForwardResponse(
				self.takeRawForwardResponders(key, fl, result.stale),
				domain,
				self.answerTtlResponse(result.response, result.stale),
				result.origin,
			)
			// Keep the replied generation installed until the canceled loser
			// releases its resolver admission. This preserves the mux's hard
			// in-flight bound under client retransmits.
		}
		if !succeeded {
			// Both paths failed. Every raw type is claimed, so answer SERVFAIL
			// rather than leaving the advertised DNS identity silent until the
			// client's own timeout. No resolver answered it.
			self.deliverDnsStatus(
				self.takeRawForwardResponders(key, fl, false),
				domain,
				dnsmessage.RCodeServerFailure,
				false,
				dnsAnswerOrigin{},
			)
		}
	})
}

// takeRawForwardResponders snapshots a raw-forward flight exactly once,
// returning nil when the flight has already replied. The replied generation
// deliberately remains installed until its first-load accounting completes;
// attachDnsResponder sees replied and cannot attach a query that missed the
// snapshot, but answers it stale at once when the snapshot was answered stale.
// retireDnsFlight then identity-checks the final removal.
func (self *UpgradeMux) takeRawForwardResponders(_ DohKey, fl *dnsFlight, stale bool) []dnsResponder {
	var responders []dnsResponder
	func() {
		self.inflightLock.Lock()
		defer self.inflightLock.Unlock()
		if fl.replied {
			return
		}
		fl.replied = true
		fl.staleReplied = stale
		responders = fl.responders
	}()
	return responders
}

// Removes fl from the flights, if it is still key's, gives its charges back to
// its dns memory target, once, and starts the questions that waited for its place.
func (self *UpgradeMux) retireDnsFlight(key DohKey, fl *dnsFlight) {
	var memoryTarget *MemoryTarget
	var reservedByteCount ByteCount
	func() {
		self.inflightLock.Lock()
		defer self.inflightLock.Unlock()
		if self.inflight[key] == fl {
			delete(self.inflight, key)
		}
		memoryTarget = fl.memoryTarget
		reservedByteCount = fl.reservedByteCount
		fl.reservedByteCount = 0
	}()
	if 0 < reservedByteCount {
		self.releaseDnsFlightState(memoryTarget, reservedByteCount)
	}
	self.startWaitingDnsFlights()
}

func (self *UpgradeMux) completeRawDnsFlight(key DohKey, fl *dnsFlight, succeeded bool) {
	self.inflightLock.Lock()
	if fl.accounted {
		self.inflightLock.Unlock()
		return
	}
	fl.accounted = true
	// A panic may complete before takeRawForwardResponders marks the flight.
	// Close it to late attachments while the owned timeline entry is retired.
	fl.replied = true
	self.inflightLock.Unlock()

	// Account first, retire second. A new same-key generation cannot become
	// visible between these operations and be mistaken for the old sample.
	self.firstLoad.dnsDone(key, succeeded)
	self.retireDnsFlight(key, fl)
}

// deliverDnsStatus answers each responder with a header+question-only response carrying
// `rcode` and, when `truncated`, the TC bit — the fail-fast replies (SERVFAIL for a dead
// forward, TC for an answer that exceeds UDP/53). Each delivery is recorded as a lookup
// from origin (recordDnsLookup).
func (self *UpgradeMux) deliverDnsStatus(responders []dnsResponder, domain string, rcode dnsmessage.RCode, truncated bool, origin dnsAnswerOrigin) {
	for i := range responders {
		r := &responders[i]
		respPayload, err := buildDnsStatusResponse(r.id, r.question, rcode, truncated)
		if err != nil {
			continue
		}
		self.mux.deliverDownstream(r.source, r.provideMode, r.reverse, ipOosPacket(r.reverse, respPayload))
		self.recordDnsLookup(DnsLookup{
			Name:        domain,
			Type:        r.question.Type,
			Answered:    true,
			Rcode:       rcode,
			Truncated:   truncated,
			Source:      origin.source,
			Cached:      origin.cached,
			Stale:       origin.stale,
			arrivalTime: r.arrivalTime,
			serverUrl:   origin.serverUrl,
		})
	}
}

// fanOutRawForward delivers a forwarded record to the flight's responders
// (each with its own DNS transaction id stamped in). For SVCB/HTTPS, it records
// ipv4hint/ipv6hint addresses into the reverse index. An oversized response is
// answered with TC for TCP retry; malformed input is answered SERVFAIL. The
// lookups it records name the resolver as their source.
func (self *UpgradeMux) fanOutRawForward(key DohKey, fl *dnsFlight, domain string, response []byte) {
	defer self.completeRawDnsFlight(key, fl, true)
	responders := self.takeRawForwardResponders(key, fl, false)
	self.deliverRawForwardResponse(responders, domain, self.answerTtlResponse(response, false), dnsAnswerOrigin{source: DnsLookupSourceResolver})
}

// deliverRawForwardResponse performs the delivery half after a pipeline has
// atomically snapshotted its responders. Keeping it separate lets a winning
// local fallback answer immediately while the canceled tunnel worker releases
// its bounded HTTP/memory admission before the flight generation is retired.
// Each delivery is recorded as a lookup from origin, its response summarized
// later, off the packet path (DnsLookup.summarize).
func (self *UpgradeMux) deliverRawForwardResponse(responders []dnsResponder, domain string, response []byte, origin dnsAnswerOrigin) {
	if responders == nil {
		return
	}

	// record the hint addresses -> domain (fires the learned callbacks that invalidate stale
	// block-action decisions), so a flow to a hint ip reports the server name
	if hints := parseHttpsHints(response); 0 < len(hints) {
		self.reverse.record(hints, domain)
	}

	if maxForwardedDnsResponse < len(response) {
		// oversized for UDP/53: truncation is the accurate signal — the client
		// retries over its own TCP path (unclaimed pass-through) or falls back
		// to A/AAAA, instead of timing out on silence
		self.deliverDnsStatus(responders, domain, dnsmessage.RCodeSuccess, true, origin)
		return
	}
	if len(response) < 2 {
		// malformed beyond repair (no transaction id to patch): a failure
		self.deliverDnsStatus(responders, domain, dnsmessage.RCodeServerFailure, false, origin)
		return
	}
	// a forwarded block answer (an NXDOMAIN with a block's extended dns error,
	// or a sink) is counted per delivery (DnsResolverHealth.BlockedAnswerCount)
	blockAnswer := dnsResponseBlockAnswer(response)
	for i := range responders {
		r := &responders[i]
		// The DoH lookup uses the normalized lowercase domain, but DNS 0x20
		// clients validate that the response echoes their exact query casing.
		// Patch both the transaction id and the (same-length) question name
		// without changing answer offsets or compression pointers.
		resp, ok := dnsResponseForResponder(response, r)
		if !ok {
			continue
		}
		self.mux.deliverDownstream(r.source, r.provideMode, r.reverse, ipOosPacket(r.reverse, resp))
		if blockAnswer {
			self.blockedAnswerCount.Add(1)
		}
		self.recordDnsLookup(dnsForwardedLookup(r, domain, response, blockAnswer, origin))
	}
}

// The responder's copy of a forwarded response (DnsResponseForQuery).
func dnsResponseForResponder(response []byte, responder *dnsResponder) ([]byte, bool) {
	return DnsResponseForQuery(response, responder.id, responder.question, responder.edns)
}

// A copy of a one-question DNS response for one client query: the query's
// transaction id, and the query's question name byte for byte. The DoH lookup
// asks with the normalized lower case name (Punycode), but a DNS 0x20 client
// validates that the response echoes its exact query casing. The names differ
// only by ASCII case, so the wire name has the same length and answer
// compression offsets remain valid. A compressed or mismatched question is
// rejected (false) rather than returning a response that can fail 0x20
// validation. For a query that carried no OPT record the response's OPT record
// is removed first (RFC 6891 §7: a responder must not include one then); a
// query that carried one gets the upstream's. The mux and the extender's udp 53
// forwarder answer through it.
func DnsResponseForQuery(response []byte, id uint16, question dnsmessage.Question, edns bool) ([]byte, bool) {
	if !edns {
		response = DnsResponseWithoutOpt(response)
	}
	if len(response) < 12 || binary.BigEndian.Uint16(response[4:6]) != 1 {
		return nil, false
	}
	name := question.Name.String()
	if name == "" || name[len(name)-1] != '.' {
		return nil, false
	}

	wireName := make([]byte, 0, len(name)+1)
	for labelStart := 0; labelStart < len(name)-1; {
		labelEnd := strings.IndexByte(name[labelStart:], '.')
		if labelEnd < 0 || 63 < labelEnd {
			return nil, false
		}
		labelEnd += labelStart
		wireName = append(wireName, byte(labelEnd-labelStart))
		wireName = append(wireName, name[labelStart:labelEnd]...)
		labelStart = labelEnd + 1
	}
	wireName = append(wireName, 0)

	questionEnd := 12 + len(wireName)
	if len(response) < questionEnd+4 {
		return nil, false
	}
	responseName := response[12:questionEnd]
	for i := range wireName {
		a := responseName[i]
		b := wireName[i]
		if 'A' <= a && a <= 'Z' {
			a += 'a' - 'A'
		}
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return nil, false
		}
	}
	if dnsmessage.Type(binary.BigEndian.Uint16(response[questionEnd:questionEnd+2])) != question.Type ||
		dnsmessage.Class(binary.BigEndian.Uint16(response[questionEnd+2:questionEnd+4])) != question.Class {
		return nil, false
	}

	result := make([]byte, len(response))
	copy(result, response)
	binary.BigEndian.PutUint16(result[0:2], id)
	copy(result[12:questionEnd], wireName)
	return result, true
}

// Whether a DNS query carries an OPT record (RFC 6891), read past the question
// p has consumed. A query whose tail does not parse counts as having none. The
// mux and the extender's udp 53 forwarder read it so that a client that sent
// none gets no OPT record back (DnsResponseWithoutOpt).
func DnsQueryHasOpt(p *dnsmessage.Parser) bool {
	_, hasOpt := DnsQueryUdpPayloadByteCount(p)
	return hasOpt
}

// The udp payload size the OPT record of a DNS query advertises (RFC 6891
// §6.2.3), as it is on the wire, and whether the query carries that record,
// read as DnsQueryHasOpt reads it. The size is 0 without one.
func DnsQueryUdpPayloadByteCount(p *dnsmessage.Parser) (byteCount int, hasOpt bool) {
	if err := p.SkipAllQuestions(); err != nil {
		return 0, false
	}
	if err := p.SkipAllAnswers(); err != nil {
		return 0, false
	}
	if err := p.SkipAllAuthorities(); err != nil {
		return 0, false
	}
	for {
		h, err := p.AdditionalHeader()
		if err != nil {
			// dnsmessage.ErrSectionDone, or a malformed tail
			return 0, false
		}
		if h.Type == dnsmessage.TypeOPT {
			return int(h.Class), true
		}
		if err := p.SkipAdditional(); err != nil {
			return 0, false
		}
	}
}

// A DNS response with its OPT record removed, for a client whose query carried
// none (RFC 6891 §7). Every DoH query asks with OPT, so a forwarded upstream
// response carries one. A response with no OPT record, or one that does not
// parse or repack, is returned as it is.
func DnsResponseWithoutOpt(response []byte) []byte {
	// a response that walks to its additional records with no OPT record
	// among them is returned as the unpack would return it, without unpacking
	// it: a response that has one, or that does not walk, is unpacked
	if found, ok := dnsResponseHasOpt(response); ok && !found {
		return response
	}
	var message dnsmessage.Message
	if err := message.Unpack(response); err != nil {
		return response
	}
	additionals := make([]dnsmessage.Resource, 0, len(message.Additionals))
	for _, additional := range message.Additionals {
		if additional.Header.Type != dnsmessage.TypeOPT {
			additionals = append(additionals, additional)
		}
	}
	if len(additionals) == len(message.Additionals) {
		return response
	}
	message.Additionals = additionals
	// Pack's bytes, into a buffer of the response's size, which a response
	// less its OPT record fits as a rule, not Pack's 512 bytes
	packed, err := message.AppendPack(make([]byte, 0, len(response)))
	if err != nil {
		return response
	}
	return packed
}

// Whether a DNS response has an OPT record in its additional section, read in
// place: ok is false for a response that does not walk to the section's end.
func dnsResponseHasOpt(response []byte) (found bool, ok bool) {
	var p dnsmessage.Parser
	if _, err := p.Start(response); err != nil {
		return false, false
	}
	if err := p.SkipAllQuestions(); err != nil {
		return false, false
	}
	if err := p.SkipAllAnswers(); err != nil {
		return false, false
	}
	if err := p.SkipAllAuthorities(); err != nil {
		return false, false
	}
	for {
		header, err := p.AdditionalHeader()
		if err == dnsmessage.ErrSectionDone {
			return found, true
		}
		if err != nil {
			return false, false
		}
		if header.Type == dnsmessage.TypeOPT {
			found = true
		}
		if err := p.SkipAdditional(); err != nil {
			return false, false
		}
	}
}

// parseHttpsHints extracts the ipv4hint (SvcParamKey 4) and ipv6hint (key 6) addresses from the
// SVCB/HTTPS answers of a DNS response wire, for recording into the reverse index. Malformed input
// yields the hints parsed so far.
func parseHttpsHints(response []byte) []netip.Addr {
	var parser dnsmessage.Parser
	if _, err := parser.Start(response); err != nil {
		return nil
	}
	if err := parser.SkipAllQuestions(); err != nil {
		return nil
	}
	var hints []netip.Addr
	for {
		h, err := parser.AnswerHeader()
		if err != nil { // ErrSectionDone or malformed
			break
		}
		switch h.Type {
		case dnsTypeHttps:
			r, err := parser.HTTPSResource()
			if err != nil {
				return hints
			}
			hints = appendSvcbHints(hints, &r.SVCBResource)
		case dnsTypeSvcb:
			r, err := parser.SVCBResource()
			if err != nil {
				return hints
			}
			hints = appendSvcbHints(hints, &r)
		default:
			if err := parser.SkipAnswer(); err != nil {
				return hints
			}
		}
	}
	return hints
}

func appendSvcbHints(hints []netip.Addr, r *dnsmessage.SVCBResource) []netip.Addr {
	if v, ok := r.GetParam(dnsmessage.SVCParamIPv4Hint); ok {
		for i := 0; i+4 <= len(v); i += 4 {
			hints = append(hints, netip.AddrFrom4([4]byte(v[i:i+4])))
		}
	}
	if v, ok := r.GetParam(dnsmessage.SVCParamIPv6Hint); ok {
		for i := 0; i+16 <= len(v); i += 16 {
			hints = append(hints, netip.AddrFrom16([16]byte(v[i:i+16])))
		}
	}
	return hints
}

// One tunnel resolution's outcome (resolveTunnelDoh): the lookup's, whether
// its final attempt went to the resolver (Resolver) rather than the failover,
// and whether a server of any attempt truncated its answer
// (dohFailedServers.setTruncated).
type tunnelDohResult struct {
	dohLookupResult
	primary   bool
	truncated bool
}

// resolveTunnelDoh resolves over the tunnel DoH cache in use (the resolver's, or the failover's
// while failed over; see activeTunnelDohCache), attempt by attempt, until it gets a fresh answer
// (records, or an authoritative no-record) or ctx is done. Each attempt asks one cache: the two
// never share a fan-out. An attempt the warm cap ended (dohLookupResult.capped, see
// DnsUpgradeSettings.WarmAttemptTimeout) waited on a stalled exit or connection: it is retried
// at once, and its stalled servers are demoted, so the retry goes through the others. An
// attempt that failed before any deadline is retried after DnsUpgradeSettings.RetryBackoffs,
// one retry per entry, and asks the servers that have not failed the question first
// (dohFailedServers). Once a server has truncated its answer, the attempts left, one per entry
// of RetryBackoffs, follow at once: the servers do respond, and their client gets the truncated
// answer when none has a whole one. An answer only stale is no fresh answer: it is returned when
// nothing fresher comes, and the attempts go on to refresh the cache meanwhile.
//
// An attempt that went to the resolver is health evidence as soon as it ends
// (recordResolverEvidence): a fresh answer a success, and the query's first
// failed attempt its one failure, so a resolver that black-holes the exit
// counts at its first failed attempt rather than when the retries run out. The
// query's later failed attempts add nothing, nor does one after a server has
// truncated its answer. ctx is canceled only by another
// path answering first or the mux closing, since the caller replies after this
// returns, so a canceled attempt is no failure.
func (self *UpgradeMux) resolveTunnelDoh(ctx context.Context, recordType string, domain string) tunnelDohResult {
	generation := self.tunnelDohGeneration.Load()
	readyAtStart := self.isTunnelReady()
	start := self.healthNow()
	failureSeen := false
	var retryBackoffs []time.Duration
	if dns := self.settings.Load().Dns; dns != nil {
		retryBackoffs = dns.RetryBackoffs
	}
	retryCount := 0
	var result tunnelDohResult
	var staleResult tunnelDohResult
	attemptCtx := withDohFailedServers(ctx)
	failedServers := dohFailedServersOf(attemptCtx)
	truncated := false
	for {
		// paces the capped retries: an attempt shorter than this cannot spin
		reconnect := NewPacedReconnect(DefaultDialFallbackDelay)
		doh, primary := self.activeTunnelDohCache()
		result = tunnelDohResult{
			dohLookupResult: doh.lookup(attemptCtx, recordType, domain),
			primary:         primary,
		}
		if !truncated && failedServers.anyTruncated() {
			// it came over the tunnel, which works then
			truncated = true
			self.markTunnelDohProvenForGeneration(generation)
		}
		result.truncated = truncated
		if result.primary {
			failure := result.stale || (len(result.addrs) == 0 && !result.authoritative)
			if !failure || !failureSeen && !truncated {
				failureSeen = failureSeen || failure
				self.recordResolverEvidence(generation, start, readyAtStart, errors.Is(ctx.Err(), context.Canceled), result.dohLookupResult)
			}
		}
		if (0 < len(result.addrs) || result.authoritative) && !result.stale {
			return result
		}
		if result.stale {
			staleResult = result
		}
		var retryWait <-chan time.Time
		switch {
		case ctx.Err() != nil:
		case truncated:
			if retryCount < len(retryBackoffs) {
				retryWait = afterDelay(0)
				retryCount += 1
			}
		case result.capped:
			// at once, through the servers the stall did not demote
			retryWait = reconnect.After()
		case retryCount < len(retryBackoffs):
			retryWait = time.After(retryBackoffs[retryCount])
			retryCount += 1
		}
		if retryWait == nil {
			break
		}
		select {
		case <-retryWait:
			continue
		case <-ctx.Done():
		}
		break
	}
	if staleResult.stale {
		staleResult.truncated = truncated
		return staleResult
	}
	return result
}

// forwardTunnelDoh forwards one raw question over the tunnel DoH cache in use
// (activeTunnelDohCache), attempt by attempt, until it gets a fresh usable
// response or ctx is done. An attempt the warm cap ended
// (dohForwardResult.capped) is retried at once through the servers its stall
// did not demote, as resolveTunnelDoh retries, and one that reached no server
// (dohForwardResult.unreached) after DnsUpgradeSettings.RetryBackoffs, one retry
// per entry, as an address question is, but only while no other question waits for
// its pipeline (pauseRawDnsFlight). Either asks the servers that have not
// failed the question first (dohFailedServers). A server's response that is no
// answer ends it when none stalled: some domains' servers fail every HTTPS
// question, and a browser waits for that failure before it opens the page. A
// response only stale is returned when nothing fresher comes. primary reports
// whether the returned response's attempt went to the resolver rather than the
// failover.
func (self *UpgradeMux) forwardTunnelDoh(ctx context.Context, qType dnsmessage.Type, domain string) (dohForwardResult, bool) {
	var retryBackoffs []time.Duration
	if dns := self.settings.Load().Dns; dns != nil {
		retryBackoffs = dns.RetryBackoffs
	}
	retryCount := 0
	var result dohForwardResult
	primary := true
	var staleResult dohForwardResult
	stalePrimary := true
	attemptCtx := withDohFailedServers(ctx)
	for {
		// paces the capped retries: an attempt shorter than this cannot spin
		reconnect := NewPacedReconnect(DefaultDialFallbackDelay)
		var doh *DohCache
		doh, primary = self.activeTunnelDohCache()
		result = doh.forward(attemptCtx, qType, domain, false)
		if result.usable && !result.stale {
			return result, primary
		}
		if result.stale {
			staleResult = result
			stalePrimary = primary
		}
		if result.unreached && !result.capped && retryCount < len(retryBackoffs) {
			retryCount += 1
			if self.pauseRawDnsFlight(ctx, retryBackoffs[retryCount-1]) {
				continue
			}
			break
		}
		if !result.capped || ctx.Err() != nil {
			break
		}
		select {
		case <-reconnect.After():
			continue
		case <-ctx.Done():
		}
		break
	}
	if staleResult.stale {
		return staleResult, stalePrimary
	}
	return result, primary
}

// buildDnsStatusResponse builds a header+question-only response: `rcode` (SERVFAIL for a
// forward that can never answer) and/or the TC bit (an answer that exceeds UDP/53). Used by
// the SVCB/HTTPS forward path to fail fast — the claimed type must never be a black hole.
//
// Built in a buffer of its size (the header, 12 bytes, and the question: its name's labels and
// the root, its type and class), not NewBuilder's 512 bytes, and without a compression map: the
// question's name is the response's one name, which compression leaves as it is.
func buildDnsStatusResponse(id uint16, question dnsmessage.Question, rcode dnsmessage.RCode, truncated bool) ([]byte, error) {
	size := 12 + int(question.Name.Length) + 1 + 4
	builder := dnsmessage.NewBuilder(make([]byte, 0, size), dnsmessage.Header{
		ID:                 id,
		Response:           true,
		RecursionAvailable: true,
		Truncated:          truncated,
		RCode:              rcode,
	})
	if err := builder.StartQuestions(); err != nil {
		return nil, err
	}
	if err := builder.Question(question); err != nil {
		return nil, err
	}
	return builder.Finish()
}

// Wire sizes shared by the builder and the native datagram limit. The base
// includes the header, labels, root, type and class. Each answer uses a
// compressed name, fixed fields and the address of the question's family.
func dnsResponseSizes(question dnsmessage.Question) (base int, perAddr int) {
	addressLength := 0
	switch question.Type {
	case dnsmessage.TypeA:
		addressLength = 4
	case dnsmessage.TypeAAAA:
		addressLength = 16
	}
	base = 12 + int(question.Name.Length) + 1 + 4
	if 0 < addressLength {
		perAddr = 2 + 10 + addressLength
	}
	return base, perAddr
}

// Builds a compressed address answer.
func buildDnsResponse(id uint16, question dnsmessage.Question, addrs []netip.Addr, ttl uint32) ([]byte, error) {
	base, perAddr := dnsResponseSizes(question)
	size := base + len(addrs)*perAddr
	builder := dnsmessage.NewBuilder(make([]byte, 0, size), dnsmessage.Header{
		ID:                 id,
		Response:           true,
		RecursionAvailable: true,
	})
	builder.EnableCompression()
	if err := builder.StartQuestions(); err != nil {
		return nil, err
	}
	if err := builder.Question(question); err != nil {
		return nil, err
	}
	if err := builder.StartAnswers(); err != nil {
		return nil, err
	}
	rh := dnsmessage.ResourceHeader{
		Name:  question.Name,
		Class: dnsmessage.ClassINET,
		TTL:   ttl,
	}
	for _, addr := range addrs {
		switch question.Type {
		case dnsmessage.TypeA:
			if addr.Is4() {
				if err := builder.AResource(rh, dnsmessage.AResource{A: addr.As4()}); err != nil {
					return nil, err
				}
			}
		case dnsmessage.TypeAAAA:
			if addr.Is6() && !addr.Is4In6() {
				if err := builder.AAAAResource(rh, dnsmessage.AAAAResource{AAAA: addr.As16()}); err != nil {
					return nil, err
				}
			}
		}
	}
	return builder.Finish()
}

// Takes byteCount from an owner's dns memory target for state the mux retains
// (the reverse index's records, what the sni capture reassembles), without
// waiting, and only while the target keeps its requests' headroom beside it
// (dohCacheTargetRequestByteCount, as for the cached answers). While the target
// lacks the room, evict lets
// go of the retainer's next entry, which gives its charge back, and returns
// false when there is none. evictableByteCount is what those entries are
// charged: when all of it would not make the room, as when requests in flight
// fill the target for a moment, nothing is evicted for a charge that cannot be
// taken. Returns whether byteCount was taken.
func reserveDnsTargetRetained(memoryTarget *MemoryTarget, byteCount ByteCount, evictableByteCount ByteCount, evict func() bool) bool {
	keepByteCount := dohCacheTargetRequestByteCount(memoryTarget.Capacity())
	if memoryTarget.TryReserveLeaving(byteCount, keepByteCount) {
		return true
	}
	if evictableByteCount < byteCount+keepByteCount-memoryTarget.Available() {
		return false
	}
	for evict() {
		if memoryTarget.TryReserveLeaving(byteCount, keepByteCount) {
			return true
		}
	}
	return false
}

// reverseEntry is the IP→hostname affinity record: the server names resolved to an IP and
// the last time the IP saw activity — resolved, looked up for affinity, or seen as the
// source of a return packet — for idle TTL eviction (see ReverseTtl).
type reverseEntry struct {
	// never changed in place: a new name makes a new slice (record)
	serverNames       []string
	lastActivityNanos int64
	// what the record is charged to the index's memory target
	// (reverseEntryByteCount)
	chargeByteCount ByteCount
}

// Estimates of Go object sizes, for reverseEntryByteCount, measured as the
// live heap of fresh processes holding 200 to 4200 records of one to four
// names of 10 to 253 bytes: a record's slot in the entries map (its address
// and entry) with the map at its emptiest, just after it doubled, measured up
// to 181 bytes; a name's slot in the names slice; and the rounding of a
// name's allocation to its size class, with the root dot a dns name is cut
// from.
const (
	reverseEntryBaseByteCount ByteCount = 192
	reverseNameSlotByteCount  ByteCount = 16
	reverseNameSlackByteCount ByteCount = 16
)

// The bytes one affinity record with these names holds, estimated from what
// it keeps: its map slot, the names slice and each name. The addresses of one
// answer share their name's bytes, which each of their records counts, since
// any one of them can outlive the others: the estimate covers what is held,
// and passes it for an answer of many addresses.
func reverseEntryByteCount(serverNames []string) ByteCount {
	byteCount := reverseEntryBaseByteCount + reverseNameSlotByteCount*ByteCount(cap(serverNames))
	for _, serverName := range serverNames {
		byteCount += reverseNameSlackByteCount + ByteCount(len(serverName))
	}
	return byteCount
}

// reverseIndex maps a resolved ip to the server name(s) observed for it (from DNS
// resolution), for the multi-client's ServerName path affinity and block-action
// server-name reporting. It is self-contained — it holds no tun/mux and runs no
// background loop — so it can be constructed and driven directly in a test; the
// owning UpgradeMux records DoH resolutions into it (record), drives its idle
// eviction from its maintenance loop (evictIdle), and delegates its ServerNameLookup
// / ServerNamesLearnedNotifier methods to it.
//
// Each record is charged to the owner's dns memory target while the index keeps it
// (chargeLocked), and every record that goes gives its charge back (removeLocked),
// so the target counts what the index holds. The most recently active records stay
// within keptByteCount whatever the target lacks, those past it give way to the owner's
// in-flight work (reclaim), and the charges end with the owner (close). The target's
// lock is taken under the index's, never the reverse.
type reverseIndex struct {
	// maxEntries returns the live hard cap on the map between TTL sweeps. Read per
	// insert (not snapshotted) so a settings change to ReverseMaxEntries applies
	// without rebuilding the index.
	maxEntries func() int
	// the target the records are charged to; nil bounds nothing
	memoryTarget *MemoryTarget
	// the bytes of records that stay, counted, whatever the target lacks
	// (reverseKeptByteCount)
	keptByteCount ByteCount

	lock    sync.Mutex
	entries map[netip.Addr]reverseEntry
	// the most records entries has held since it was made, which is what its
	// table is sized for (compactLocked)
	peakEntryCount int
	// the bytes the records are charged to memoryTarget: the sum of their
	// chargeByteCount
	chargeByteCount ByteCount
	// the owner closed: nothing is recorded or charged any more
	closed           bool
	learnedCallbacks *CallbackList[ServerNamesLearnedFunction]
}

func newReverseIndex(maxEntries func() int, memoryTarget *MemoryTarget) *reverseIndex {
	return &reverseIndex{
		maxEntries:       maxEntries,
		memoryTarget:     memoryTarget,
		keptByteCount:    reverseKeptByteCount(memoryTarget.Capacity()),
		entries:          map[netip.Addr]reverseEntry{},
		learnedCallbacks: NewCallbackList[ServerNamesLearnedFunction](),
	}
}

// The bytes of affinity records that an owner's dns memory target keeps whatever its
// questions in flight take: an eighth of its capacity, some 700 records of one name on
// the packet tunnel's. While all of them made room for a page's questions, which count
// 16 KiB and more each, a large page left the addresses of the pages before it without
// their names, and an app that dials an address from its own dns cache never asks for
// the name again. As for the cached answers (dohCacheKeptByteCount). Zero for a target
// without a capacity, which refuses nothing.
func reverseKeptByteCount(targetByteCount ByteCount) ByteCount {
	return max(0, targetByteCount/8)
}

// record associates domain with each of addrs (a DoH resolution), refreshing their
// activity, and fires the learned callbacks for the ips that newly gained the name.
// An ip the memory target has no room to name (chargeLocked) keeps the names it has.
// A closed index records nothing.
func (self *reverseIndex) record(addrs []netip.Addr, domain string) {
	maxEntries := self.maxEntries()
	now := time.Now().UnixNano()
	// the ips for which this domain was newly recorded
	var learned []netip.Addr
	func() {
		self.lock.Lock()
		defer self.lock.Unlock()
		if self.closed {
			return
		}
		for _, addr := range addrs {
			e, ok := self.entries[addr]
			e.lastActivityNanos = now
			if slices.Contains(e.serverNames, domain) {
				self.entries[addr] = e
				continue
			}
			if !ok && maxEntries <= len(self.entries) {
				// at the cap: make room by evicting the least-recently-active of a sample,
				// so a resolve burst cannot grow the map without bound between TTL sweeps
				self.evictOldestSampleLocked(addr)
			}
			// keep the most recent names for a shared IP (CDN fronting many hosts):
			// drop the oldest
			keptNames := e.serverNames[max(0, len(e.serverNames)-maxServerNamesPerIp+1):]
			serverNames := make([]string, len(keptNames)+1)
			copy(serverNames, keptNames)
			serverNames[len(keptNames)] = domain
			if self.chargeLocked(addr, &e, reverseEntryByteCount(serverNames)) {
				e.serverNames = serverNames
				learned = append(learned, addr)
			} else if !ok {
				continue
			}
			self.entries[addr] = e
			self.peakEntryCount = max(self.peakEntryCount, len(self.entries))
		}
		self.compactLocked()
	}()
	// notify downstream (e.g. the multi-client's block-action decision caches) of
	// the newly-learned names, OUTSIDE the lock, so subsequent block actions for
	// these ips report the server name instead of the ip going forward
	if 0 < len(learned) {
		for _, callback := range self.learnedCallbacks.Get() {
			HandleError(func() {
				callback(learned)
			})
		}
	}
}

// chargeLocked moves the charge of addr's record, e, to byteCount. What it gains is
// counted at once within the bytes the index keeps in any case (keptByteCount), and past
// those taken from the memory target, the least-recently-active other records going
// while it lacks the room. False, with e's charge as it was, when the gain is more than
// the kept bytes and letting all the others go would not make the room
// (reserveDnsTargetRetained): they then stay.
func (self *reverseIndex) chargeLocked(addr netip.Addr, e *reverseEntry, byteCount ByteCount) bool {
	if byteCount < e.chargeByteCount {
		self.memoryTarget.Release(e.chargeByteCount - byteCount)
	} else if gainByteCount := byteCount - e.chargeByteCount; 0 < gainByteCount {
		evict := func() bool {
			return self.evictOldestSampleLocked(addr)
		}
		if self.keptByteCount < gainByteCount {
			if !reserveDnsTargetRetained(self.memoryTarget, gainByteCount, self.chargeByteCount-e.chargeByteCount, evict) {
				return false
			}
		} else {
			keepByteCount := dohCacheTargetRequestByteCount(self.memoryTarget.Capacity())
			for {
				if self.chargeByteCount+gainByteCount <= self.keptByteCount {
					self.memoryTarget.Count(gainByteCount)
					break
				}
				if self.memoryTarget.TryReserveLeaving(gainByteCount, keepByteCount) {
					break
				}
				if !evict() {
					return false
				}
			}
		}
	}
	self.chargeByteCount += byteCount - e.chargeByteCount
	e.chargeByteCount = byteCount
	return true
}

// removeLocked drops addr's record, e, and gives its charge back.
func (self *reverseIndex) removeLocked(addr netip.Addr, e reverseEntry) {
	delete(self.entries, addr)
	if 0 < e.chargeByteCount {
		self.memoryTarget.Release(e.chargeByteCount)
		self.chargeByteCount -= e.chargeByteCount
	}
}

// compactLocked moves the records to a new map once fewer than three quarters of the
// most it held are left. A map keeps its table however many records leave it, so
// without this their slots would stay held with their charges given back; until then
// the charges of the records left cover the table (reverseEntryBaseByteCount).
func (self *reverseIndex) compactLocked() {
	if 3*self.peakEntryCount <= 4*len(self.entries) {
		return
	}
	entries := make(map[netip.Addr]reverseEntry, len(self.entries))
	maps.Copy(entries, self.entries)
	self.entries = entries
	self.peakEntryCount = len(entries)
}

// reclaim lets the least-recently-active records go (evictOldestSampleLocked) until
// they give at least byteCount back to the memory target, or the index is down to what it
// keeps in any case (keptByteCount), and returns what they gave back: past that, names are
// retained state, and in-flight dns work that lacks the room goes before them
// (MemoryTarget.AddReclaimer). Called with no lock of the target
// held. A closed index holds no charge, and keeps its records for the adopt.
func (self *reverseIndex) reclaim(byteCount ByteCount) ByteCount {
	self.lock.Lock()
	defer self.lock.Unlock()
	heldByteCount := self.chargeByteCount
	for self.keptByteCount < self.chargeByteCount && heldByteCount-self.chargeByteCount < byteCount && self.evictOldestSampleLocked(netip.Addr{}) {
	}
	self.compactLocked()
	return heldByteCount - self.chargeByteCount
}

// close ends the index with its owner: every charge goes back to the memory target,
// and nothing is recorded, adopted or charged after it, so an answer that a draining
// flight still brings cannot charge a target its owner no longer answers for. The
// records stay readable for the index that replaces it (adoptFrom), which charges its
// own copies, and go with the closed owner.
func (self *reverseIndex) close() {
	self.lock.Lock()
	defer self.lock.Unlock()
	self.closed = true
	for addr, e := range self.entries {
		e.chargeByteCount = 0
		self.entries[addr] = e
	}
	if 0 < self.chargeByteCount {
		self.memoryTarget.Release(self.chargeByteCount)
		self.chargeByteCount = 0
	}
}

// addLearnedCallback registers a callback fired with the ips for which a new server
// name was just learned.
func (self *reverseIndex) addLearnedCallback(callback ServerNamesLearnedFunction) func() {
	callbackId := self.learnedCallbacks.Add(callback)
	return func() {
		self.learnedCallbacks.Remove(callbackId)
	}
}

// evictOldestSampleLocked drops the least-recently-active record, other than except's,
// of a reverseEvictSampleSize sample (map iteration starts at a random bucket, so the
// sample is effectively random): approximate LRU at O(sample) per eviction. False when
// there is no other record.
func (self *reverseIndex) evictOldestSampleLocked(except netip.Addr) bool {
	var oldestAddr netip.Addr
	var oldest reverseEntry
	i := 0
	for addr, e := range self.entries {
		if addr == except {
			continue
		}
		if i == 0 || e.lastActivityNanos < oldest.lastActivityNanos {
			oldestAddr = addr
			oldest = e
		}
		i += 1
		if reverseEvictSampleSize <= i {
			break
		}
	}
	if i == 0 {
		return false
	}
	self.removeLocked(oldestAddr, oldest)
	return true
}

// serverNames returns the hostname(s) recorded for the given ip, for ServerName-based
// path affinity. Empty if none seen. Refreshes the record's activity.
func (self *reverseIndex) serverNames(ip string) []string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return nil
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	e, ok := self.entries[addr]
	if !ok {
		return nil
	}
	// refresh activity so an IP that is actively routed keeps its affinity record
	e.lastActivityNanos = time.Now().UnixNano()
	self.entries[addr] = e
	return append([]string{}, e.serverNames...)
}

// touch refreshes the affinity record for addr — a return packet's source — so an IP with
// live (return) traffic keeps its IP→hostname affinity and is not idle-evicted. It is a
// no-op for an IP with no record (e.g. a direct-IP flow that was never resolved here).
func (self *reverseIndex) touch(addr netip.Addr) {
	if !addr.IsValid() {
		return
	}
	self.lock.Lock()
	defer self.lock.Unlock()
	if e, ok := self.entries[addr]; ok {
		e.lastActivityNanos = time.Now().UnixNano()
		self.entries[addr] = e
	}
}

// evictIdle drops affinity records idle at least ttl (none when ttl <= 0).
func (self *reverseIndex) evictIdle(ttl time.Duration) {
	if 0 < ttl {
		cutoff := time.Now().UnixNano() - int64(ttl)
		self.lock.Lock()
		defer self.lock.Unlock()
		for addr, e := range self.entries {
			if e.lastActivityNanos <= cutoff {
				self.removeLocked(addr, e)
			}
		}
		self.compactLocked()
	}
}

// shed drops the least-recently-active records under host memory pressure, keeping the
// most-recently-active half. A full clear would strip the names for every live flow
// (which re-look-up affinity only on a new flow, not per packet), flipping active
// downloads from by-name to by-IP routing and blanking the block-action host feed; the
// active records are the small, useful part of the map, so retaining them costs little
// while still releasing the bulk (idle, never-to-be-seen-again resolutions).
func (self *reverseIndex) shed() {
	self.lock.Lock()
	defer self.lock.Unlock()
	if len(self.entries) <= 1 {
		return
	}
	// keep the most-recently-active half: collect activity times, find the median, and
	// drop records at or below it (approximate — ties around the median may skew the
	// kept count slightly, which is fine for a memory-pressure shed).
	times := make([]int64, 0, len(self.entries))
	for _, e := range self.entries {
		times = append(times, e.lastActivityNanos)
	}
	slices.Sort(times)
	cutoff := times[len(times)/2]
	for addr, e := range self.entries {
		if e.lastActivityNanos < cutoff {
			self.removeLocked(addr, e)
		}
	}
	self.compactLocked()
}

// adoptFrom copies src's records into this index (keeping the more-recently-active on a
// key collision), so a freshly built index inherits the names a prior instance learned —
// e.g. across a mux rebuild on reconnect. Server names outlive the physical connection,
// so carrying them avoids blanking the host feed for every already-open flow after a
// reconnect. Callbacks are NOT copied (the new index has its own subscribers). The
// records are charged to this index's memory target as record charges them, whether src
// still runs or closed first and gave its own charges back; one the target has no room
// for is not adopted. No-op on a nil src, and on a closed index.
func (self *reverseIndex) adoptFrom(src *reverseIndex) {
	if src == nil {
		return
	}
	// snapshot src under its lock, then merge under ours, so the two locks never nest.
	// The names slices are shared: no index changes one in place
	var srcEntries map[netip.Addr]reverseEntry
	func() {
		src.lock.Lock()
		defer src.lock.Unlock()
		srcEntries = maps.Clone(src.entries)
	}()
	maxEntries := self.maxEntries()
	self.lock.Lock()
	defer self.lock.Unlock()
	if self.closed {
		return
	}
	for addr, e := range srcEntries {
		existing, ok := self.entries[addr]
		if ok && existing.lastActivityNanos >= e.lastActivityNanos {
			continue
		}
		if !ok && maxEntries <= len(self.entries) {
			self.evictOldestSampleLocked(addr)
		}
		// src's charge stays src's: this record takes over the one it replaces
		e.chargeByteCount = existing.chargeByteCount
		if !self.chargeLocked(addr, &e, reverseEntryByteCount(e.serverNames)) {
			continue
		}
		self.entries[addr] = e
		self.peakEntryCount = max(self.peakEntryCount, len(self.entries))
	}
	self.compactLocked()
}

// count returns the number of records held (observability / tests).
func (self *reverseIndex) count() int {
	self.lock.Lock()
	defer self.lock.Unlock()
	return len(self.entries)
}

// reverseMaxEntries is the live hard cap on the reverse index between TTL sweeps, from
// the mux's DNS settings (ReverseMaxEntries), falling back to the default.
func (self *UpgradeMux) reverseMaxEntries() int {
	if dns := self.settings.Load().Dns; dns != nil && 0 < dns.ReverseMaxEntries {
		return dns.ReverseMaxEntries
	}
	return defaultReverseMaxEntries
}

// ServerNames returns the hostname(s) the mux has resolved to the given IP, for
// ServerName-based path affinity. Empty if none seen. Implements ServerNameLookup.
func (self *UpgradeMux) ServerNames(ip string) []string {
	return self.reverse.serverNames(ip)
}

// AddServerNamesLearnedCallback registers a callback fired with the ips for which
// a new server name was just learned (implements ServerNamesLearnedNotifier).
func (self *UpgradeMux) AddServerNamesLearnedCallback(callback ServerNamesLearnedFunction) func() {
	return self.reverse.addLearnedCallback(callback)
}

// sniSettings is the live sni capture settings; nil when the settings carry none,
// which the sniffer reads as its defaults.
func (self *UpgradeMux) sniSettings() *SniSettings {
	if settings := self.settings.Load(); settings != nil {
		return settings.Sni
	}
	return nil
}

// reverseTtl is the configured IP→hostname affinity TTL (0 if unset/disabled).
func (self *UpgradeMux) reverseTtl() time.Duration {
	if dns := self.settings.Load().Dns; dns != nil {
		return dns.ReverseTtl
	}
	return 0
}

// run is the mux's lifecycle loop: it TTL-evicts the IP→hostname affinity map so it doesn't grow
// unbounded with every resolved IP. It ticks on the reverse TTL (a default cadence when disabled)
// and runs until the mux ctx is done.
func (self *UpgradeMux) run() {
	for {
		ttl := self.reverseTtl()
		interval := ttl
		if interval <= 0 {
			interval = 5 * time.Minute
		}
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(interval):
		}
		self.reverse.evictIdle(ttl)
	}
}

// SendPacket conforms to the UserNat send signature (the device's send route calls it).
func (self *UpgradeMux) SendPacket(source TransferPath, provideMode protocol.ProvideMode, packet []byte, timeout time.Duration) bool {
	return self.mux.SendPacket(source, provideMode, packet, timeout)
}

// Consumes a native packet burst after grouping it by exact directional flow.
// Each group is classified once at the routing boundary while content-aware
// observers still inspect its packets in order.
func (self *UpgradeMux) SendPacketBatch(
	source TransferPath,
	provideMode protocol.ProvideMode,
	packets [][]byte,
	timeout time.Duration,
) int {
	return self.mux.SendPacketBatch(source, provideMode, packets, timeout)
}

// Receive is installed as the wrapped upstream's receive callback. The
// callback IpPath is the canonical outbound path, not the return packet's
// direction. Read the actual packet source (the server IP) to refresh that
// affinity record. The multi-client does not re-look-up affinity per packet
// (only on a new flow), so without this an active download's record would
// expire at the idle TTL and its routing would flip from base-domain to by-IP,
// breaking the flow.
func (self *UpgradeMux) Receive(source TransferPath, provideMode protocol.ProvideMode, ipPath *IpPath, packet []byte) {
	// first-load timeline: one atomic load once deactivated (see firstLoadTimeline)
	self.firstLoad.observeReceive(packet)
	if packetSource, _, ok := ipPacketSourceDestinationAddrs(packet); ok {
		self.reverse.touch(packetSource)
	}
	self.mux.Receive(source, provideMode, ipPath, packet)
}

// Batch receive preserves first-load and reverse-affinity observation for
// every packet, then retains the batch through the generic mux boundary.
func (self *UpgradeMux) ReceivePackets(
	source TransferPath,
	provideMode protocol.ProvideMode,
	ipPath *IpPath,
	packets [][]byte,
) {
	for _, packet := range packets {
		self.firstLoad.observeReceive(packet)
		if packetSource, _, ok := ipPacketSourceDestinationAddrs(packet); ok {
			self.reverse.touch(packetSource)
		}
	}
	self.mux.ReceivePackets(source, provideMode, ipPath, packets)
}

// A batch receiver is used by device adapters while the singular receiver
// remains available for synthesized and mixed traffic.
func (self *UpgradeMux) AddPacketsReceiver(receiver ReceivePacketsFunction) func() {
	return self.mux.AddPacketsReceiver(receiver)
}

// LocalAddresses are the addresses of the mux's internal tun, the source of
// its own upstream connections, for the device's tunnel nat (tunnel_nat.go).
// Callers must not mutate it.
func (self *UpgradeMux) LocalAddresses() []netip.Addr {
	return self.mux.Tun().LocalAddresses()
}

// SetUpstream wires the wrapped upstream send (the remote UserNat).
func (self *UpgradeMux) SetUpstream(upstream IpMuxSend) {
	self.upstreamMultiClient.Store(nil)
	self.mux.SetUpstream(upstream)
}

func (self *UpgradeMux) bindDnsResultToExit(domain string, addrs []netip.Addr, route *DohRoute) {
	upstream := self.upstreamMultiClient.Load()
	if upstream == nil || route == nil || !route.Local.IsValid() || !route.Remote.IsValid() {
		return
	}
	localAddr := route.Local.Addr().Unmap()
	remoteAddr := route.Remote.Addr().Unmap()
	if localAddr.Is4() != remoteAddr.Is4() {
		return
	}
	version := 6
	if localAddr.Is4() {
		version = 4
	}
	upstream.bindDnsResultToExit(&IpPath{
		Version:         version,
		Protocol:        IpProtocolTcp,
		SourceIp:        net.IP(localAddr.AsSlice()),
		SourcePort:      int(route.Local.Port()),
		DestinationIp:   net.IP(remoteAddr.AsSlice()),
		DestinationPort: int(route.Remote.Port()),
	}, domain, addrs)
}

// Wires an exact-flow group path when the upstream supports it.
func (self *UpgradeMux) SetUpstreamBatchClient(upstream *RemoteUserNatMultiClient) {
	self.upstreamMultiClient.Store(upstream)
	self.mux.setUpstreams(upstream.SendPacket, func(
		source TransferPath,
		provideMode protocol.ProvideMode,
		group *ipPacketGroup,
		timeout time.Duration,
	) bool {
		return upstream.sendPacketGroup(source, provideMode, group, timeout)
	}, func(
		source TransferPath,
		provideMode protocol.ProvideMode,
		packet []byte,
		timeout time.Duration,
	) bool {
		return upstream.sendPacketWithPolicy(source, provideMode, packet, timeout, true, self.tunnelPacketMarks(time.Now()))
	})
}

// The marks of a packet that the tunnel's DNS connections send now. Once an app has
// asked for a name since the host last slept, an app waits for it; before that it is
// what an idle connection sends by itself, such as its pings.
func (self *UpgradeMux) tunnelPacketMarks(now time.Time) groupMarks {
	if self.appAskedTime.awake(now) {
		return groupMarkTunnel
	}
	return groupMarkTunnel | groupMarkUnasked
}

// SetSettings updates the mux's DNS and HTTP policy at runtime. The tun's DohCache is
// rebuilt so a changed DNS resolution path takes effect immediately; HTTP mode changes
// apply to subsequent connections (the terminator binds lazily on the first HTTPS
// claim). settings must be non-nil — disabling the mux entirely is a teardown, not a
// settings change. The resolver's health starts over, cold on the new resolver, and a
// failover ends (see markTunnelDohUnproven); the block count carries on, since it counts
// per connection.
func (self *UpgradeMux) SetSettings(settings *UpgradeMuxSettings) {
	self.settings.Store(settings)
	// The replacement resolver has no relationship to a success/failure still
	// completing on the old cache. Invalidate first; SetDnsResolverSettings
	// then closes and joins that retired cache.
	self.markTunnelDohUnproven()
	self.mux.Tun().SetDnsResolverSettings(dnsResolverSettings(settings), dohRequestTimeout(settings))
	if replaced := self.failoverDohCache.Swap(buildFailoverDohCache(self.mux.Tun(), settings)); replaced != nil {
		replaced.Close()
	}
	if replaced := self.fallbackDohCache.Swap(buildFallbackDohCache(dnsUpgradeSettings(settings), self.postQuantumRequired)); replaced != nil {
		// release the replaced cache's pooled connections now instead of holding them
		// (and their keepalive pings) until the idle timeout
		replaced.Close()
	}
	self.wakeColdProber()
	self.warmFallbackDns()
}

// ShedMemory drops the mux's recoverable caches under host memory pressure: the resolver
// caches (with their pooled connections) fully, and the IP→hostname affinity map down to
// its most-recently-active half. The active affinity records are the small, useful part
// (live flows re-look-up affinity only on a new flow), so they are retained — a full drop
// would flip active flows to by-IP routing and blank the block-action host feed — while
// the idle bulk is released.
func (self *UpgradeMux) ShedMemory() {
	self.mux.Tun().DohCache().ShedMemory()
	if failover := self.failoverDohCache.Load(); failover != nil {
		failover.ShedMemory()
	}
	if fallback := self.fallbackDohCache.Load(); fallback != nil {
		fallback.ShedMemory()
	}
	self.reverse.shed()
	self.sni.shed()
}

// AdoptServerNames seeds this mux's reverse index with the names a prior mux learned,
// so a rebuild (e.g. on reconnect / location change) doesn't blank the IP→hostname
// affinity — and the block-action host feed — for flows the OS keeps open across the
// reconnect (server names outlive the physical connection). The prior mux may have closed
// first, as the sdk closes it: its names outlive its Close. No-op on a nil prior.
func (self *UpgradeMux) AdoptServerNames(prior *UpgradeMux) {
	if prior == nil {
		return
	}
	self.reverse.adoptFrom(prior.reverse)
}

// Gives the charges of the reverse index and the sni capture back to the dns
// memory target and ends both with the mux. The names stay readable for a
// rebuilt mux's AdoptServerNames.
func (self *UpgradeMux) closeRetained() {
	for _, removeReclaimer := range self.removeReclaimers {
		removeReclaimer()
	}
	self.reverse.close()
	self.sni.close()
}

func (self *UpgradeMux) Close() {
	self.nativeLookups.close()
	self.cancel()
	self.closeRetained()
	if self.firstLoad != nil {
		self.firstLoad.Close()
	}
	for _, listener := range self.dnsTcpListeners {
		listener.Close()
	}
	self.unregisterShed()
	if failover := self.failoverDohCache.Load(); failover != nil {
		failover.Close()
	}
	if fallback := self.fallbackDohCache.Load(); fallback != nil {
		fallback.Close()
	}
	self.mux.Close()
}

// Joins the internal pump and native lookups through delivery after Close.
// Other connection handlers, maintenance and resolver workers are independent.
// Callbacks use Close and leave this wait to an independent owner.
func (self *UpgradeMux) WaitForPump(ctx context.Context) error {
	for _, done := range []<-chan struct{}{self.mux.pumpDone, self.nativeLookups.Done()} {
		select {
		case <-done:
		case <-ctx.Done():
			select {
			case <-done:
			default:
				return ctx.Err()
			}
		}
	}
	return nil
}
