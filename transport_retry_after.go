package connect

// transport_retry_after.go -- the wait a platform's refusal asks of a mode
// runner's next dial.
//
// The platform's lb_alt front limits each source address (server
// nginx/limit.go). When it refuses an h1 upgrade under a limit, it answers
// 429 Too Many Requests with Retry-After, the whole seconds until the refused
// limit would admit the request, from 1 to 60. When an address holds its cap
// of QUIC connections of a class, the front closes the next one with QUIC
// application error 0x1001 right after the handshake. Many clients behind
// one shared address, a carrier's NAT most of all, share those limits, so a
// client that dials again at once only adds to its address's refusals while
// the clients beside it wait.
//
// So a dial the platform refused that way holds the runner's next dial at
// least:
//   - for a 429 with Retry-After, the seconds it asked for, at most
//     PlatformRetryAfterMaxTimeout, on h1+ and WebSocket alike. The refusal
//     is terminal for its logical dial (newHTTPUpgradeRejection): it is no
//     evidence about the server's protocols, so it never falls back to a
//     fresh WebSocket negotiation at once, and the strategy tries no other
//     route and no next round of the same dial, as it would for a failed
//     route, before the transport's wait. A 429 without Retry-After ends
//     its logical dial alike (httpUpgradeTerminalCauses), though h1+ still
//     falls back to WebSocket within its attempt;
//   - for a 0x1001 close, a draw uniform in [5 s, 30 s), so the clients behind
//     one address that the cap refused together come back apart, and not
//     before the five seconds an alt reconnect already took to come round;
//   - for a refusal of the key exchange (net_key_exchange.go), a draw uniform in
//     [30 s, 60 s): the same route will most likely be refused again, and the
//     refusal reaches every client of a release at once.
//
// Either is a floor under the runner's ordinary wait (dialRetryAfter), which
// still applies, as do the pacing and the admission before the next dial; a
// network change still re-dials at once on the new path. A 429 without
// Retry-After, and every other refusal and status, waits as it did.
//
// A 429, with or without Retry-After, is a refusal and no network failure
// (platformRateLimited): the device's network reached the platform, which
// answered. So it counts toward no degraded backend (noteDialFailure) and
// against no dialer's health, and it marks no failed h1 dial, which would
// start an Auto transport's h3 carriers at once; they wait on h1's next dial,
// due when its wait ends (transport_h1_dial_progress.go). The runner waits it
// out refused (transport_refusal_hold.go). It still feeds the runner's own
// backoff, so repeated refusals without Retry-After space its dials as they
// did.

import (
	"net/http"
	"reflect"
	"time"

	quic "github.com/urnetwork/quic-go"
)

// The longest wait a refusal's Retry-After holds a dial for: the front never
// asks for more, and a longer one from elsewhere is not followed past it.
const PlatformRetryAfterMaxTimeout = 60 * time.Second

// The platform front's QUIC application error for a connection over its
// address's connection cap ("too many connections").
const quicConnectionCapCloseCode quic.ApplicationErrorCode = 0x1001

// The wait after a 0x1001 close: the minimum, then a draw uniform over the
// jitter, so [5 s, 30 s).
const (
	quicConnectionCapRetryMinTimeout = 5 * time.Second
	quicConnectionCapRetryJitter     = 25 * time.Second
)

// The wait after a refused key exchange, so [30 s, 60 s).
const (
	keyExchangeRetryMinTimeout = 30 * time.Second
	keyExchangeRetryJitter     = 30 * time.Second
)

// A 429's Retry-After, in either form RFC 9110 allows, at most
// PlatformRetryAfterMaxTimeout, and zero when there is none, it doesn't
// parse, or it has passed.
func platformRetryAfter(header http.Header, now time.Time) time.Duration {
	return extenderRetryAfter(&ExtenderLimitedSettings{RetryAfterMax: PlatformRetryAfterMaxTimeout}, header, now)
}

// The least wait the error of a refused dial asks of the next dial: the
// longest Retry-After of the 429 refusals among its causes, or for a QUIC
// close with quicConnectionCapCloseCode from the platform and for a refused key
// exchange, the minimum and a jitter draw; zero for every other error. A non-nil
// draw replaces the jitter draw, held to its range, for tests.
func platformDialRefusalWait(err error, draw func(maxJitter time.Duration) time.Duration) time.Duration {
	if err == nil {
		return 0
	}
	wait := time.Duration(0)
	for _, cause := range flattenHttpRequestCauses(err) {
		if upgradeErr, ok := cause.err.(*HTTPUpgradeError); ok && upgradeErr != nil && upgradeErr.StatusCode == http.StatusTooManyRequests {
			wait = max(wait, min(upgradeErr.RetryAfter, PlatformRetryAfterMaxTimeout))
		}
	}
	if quicConnectionCapClosed(err) {
		wait = max(wait, quicConnectionCapRetryMinTimeout+uniformJitter(quicConnectionCapRetryJitter, draw))
	}
	if keyExchangeRefused(err) {
		wait = max(wait, keyExchangeRetryMinTimeout+uniformJitter(keyExchangeRetryJitter, draw))
	}
	return wait
}

// Whether err is a refusal whose wait holds the next dial
// (platformDialRefusalWait): the runner then waits out the platform, not its
// network (transport_refusal_hold.go). A 429 without Retry-After is none.
func platformDialRefused(err error) bool {
	return 0 < platformDialRefusalWait(err, func(time.Duration) time.Duration { return 0 })
}

// Whether the platform refused the dial with 429 Too Many Requests, with or
// without Retry-After: any of err's causes is a 429 upgrade refusal, h1+ and
// WebSocket alike.
func platformRateLimited(err error) bool {
	if err == nil {
		return false
	}
	for _, cause := range flattenHttpRequestCauses(err) {
		if upgradeErr, ok := cause.err.(*HTTPUpgradeError); ok && upgradeErr != nil && upgradeErr.StatusCode == http.StatusTooManyRequests {
			return true
		}
	}
	return false
}

// Whether err's tree holds the platform's QUIC connection cap close, from
// the remote. Every node is looked at, not only the leaves the HTTP causes
// keep: quic-go's ApplicationError unwraps to net.ErrClosed. The walk is
// bounded as the causes' is, and skips a nil cause.
func quicConnectionCapClosed(err error) bool {
	pending := []error{err}
	for visited := 0; len(pending) != 0 && visited < httpRequestCauseNodes; visited += 1 {
		node := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if node == nil {
			continue
		}
		value := reflect.ValueOf(node)
		if value.Kind() == reflect.Pointer && value.IsNil() {
			continue
		}
		if applicationErr, ok := node.(*quic.ApplicationError); ok {
			if applicationErr.Remote && applicationErr.ErrorCode == quicConnectionCapCloseCode {
				return true
			}
			continue
		}
		switch unwrapper := node.(type) {
		case interface{ Unwrap() []error }:
			pending = append(pending, unwrapper.Unwrap()...)
		case interface{ Unwrap() error }:
			pending = append(pending, unwrapper.Unwrap())
		}
	}
	return false
}
