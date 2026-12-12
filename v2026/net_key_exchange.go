package connect

// net_key_exchange.go — the key exchange of the dials to the platform's own
// servers.
//
// A tls 1.3 connection whose key exchange has no ML-KEM part (X25519 alone, or
// a NIST curve) can be decrypted later from a recording, by whoever breaks that
// curve. Every client hello of this package already offers the hybrid
// X25519MLKEM768 first, and the platform's servers prefer it. A KeyExchangePolicy
// makes sure of the result: a connection to one of its hosts that settled on
// anything else is closed after the handshake, before a byte of the client's is
// sent on it.
//
// The hellos are unchanged. Leaving the plain groups out of them would keep a
// server from choosing one, but no browser sends such a hello, so a network that
// filters by fingerprint could single these dials out (net_tls_hello.go).
// Checking the result is as good against a recording: nothing of the client's
// is on a connection that is refused.
//
// The check is one method, on every path that ends in a platform server's tls:
// the normal and resilient dialers with and without ech, the tls inside an
// extender or VLESS stream, the platform's h3 and dns carriers and the alt api
// dialers. The outer tls of an extender or VLESS server is that server's, and
// carries only the inner one. It is not a tls.Config callback, so the verified
// chain cache still serves the dials (net_tls_chain_cache.go).
//
// A refused dial is a failed route: the strategy and the transports go on to
// their others. It is no timeout, so it says nothing about an address family,
// about ech or about the network.
//
// The policy holds its hosts to TLS 1.3 as well: a connection to one of them
// that settled on an older version is closed the same way, fallback or not.
// TLS 1.2 has no hybrid key exchange, and every server of the platform speaks
// TLS 1.3, its fronts and the nginx way back alike. Every other host keeps
// Go's floor, TLS 1.2 (DefaultTlsConfig): a host of another operator or
// company may not speak TLS 1.3.
//
// The policy never locks a client out whose post quantum setting is off. Once
// its hosts have answered with nothing but plain key exchanges for
// PlainFallbackTimeout, it allows them, and counts each, until any dial is
// hybrid again. An observer cannot bring that about: the server chooses the
// group inside the authenticated handshake, so a plain answer comes only from a
// holder of the platform's certificate. A platform that loses its hybrid front
// can, and its clients keep working.
//
// A client whose post quantum setting is on (SetPostQuantumRequired) is post
// quantum end to end, so it never takes that fallback (owner, 2026-12-09, D2):
// a plain key exchange is refused however long the plain answers last, and the
// transports go on retrying, as they do after any refused route. The setting is
// read at each check, so a change holds from the next dial. A connection that
// an earlier fallback let through is not closed by it. Each refusal the fallback
// would have let through is counted on its own (PlainRequiredRefusedCount). The
// DoH lookups of a client follow the same setting (net_http_doh_key_exchange.go).
//
// Networks that drop large hellos are counted, not guessed at: a hello that got
// no answer at all after the tcp connect, apart for the direct dials and for the
// dialers that cut it into pieces. No dial falls back to a smaller, plain hello.
//
// The platform can refuse a connection for its key exchange as well, once the
// app's release is new enough (server connect/transport_key_exchange.go): an
// upgrade answered with 426 and the close code in HeaderCloseCode, or a close
// with KeyExchangeCloseCode before the auth is answered. Either ends the dial.
// The policy then allows no plain key exchange until PlainFallbackTimeout passes
// again, so the next dials are held to the hybrid, and the next dial waits longer
// (transport_retry_after.go), so a client that gets nothing else does not redial
// at once.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	quic "github.com/urnetwork/quic-go/v2026"
)

// The error of a dial refused for its key exchange.
var ErrKeyExchangeNotPostQuantum = errors.New("the server's key exchange is not post-quantum")

// KeyExchangeCloseCode is the close code of the platform's refusal of a
// connection for its key exchange: the WebSocket close code, the QUIC application
// error code, and the HeaderCloseCode of an upgrade it answered with 426.
const KeyExchangeCloseCode = 4007

// TransportCloseReasonKeyExchange is the TransportControlClose reason of the same
// refusal.
const TransportCloseReasonKeyExchange uint32 = 7

// HeaderCloseCode is the header of a refused upgrade that holds the close code.
const HeaderCloseCode = "X-UR-Close-Code"

// Reports whether the platform refused a dial for its key exchange.
func keyExchangeRefused(err error) bool {
	if err == nil {
		return false
	}
	for _, cause := range flattenHttpRequestCauses(err) {
		if upgradeErr, ok := cause.err.(*HTTPUpgradeError); ok && upgradeErr != nil && upgradeErr.KeyExchange {
			return true
		}
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) && closeErr.Code == KeyExchangeCloseCode {
		return true
	}
	var applicationErr *quic.ApplicationError
	return errors.As(err, &applicationErr) && applicationErr.Remote && applicationErr.ErrorCode == KeyExchangeCloseCode
}

// Reports whether an answer in place of a 101 is that refusal.
func keyExchangeRefusedResponse(statusCode int, header http.Header) bool {
	return statusCode == http.StatusUpgradeRequired &&
		header.Get(HeaderCloseCode) == strconv.Itoa(KeyExchangeCloseCode)
}

// KeyExchangeError is a dial refused for its key exchange, or for a tls version
// older than 1.3, which has no post-quantum key exchange. It is
// ErrKeyExchangeNotPostQuantum.
type KeyExchangeError struct {
	ServerName string
	// the group the server chose; 0 when the handshake had none
	Group tls.CurveID
	// the version the server chose, when the dial was refused for it; 0 when
	// it was refused for its group
	Version uint16
}

// See error.
func (self *KeyExchangeError) Error() string {
	if self.Version != 0 {
		return fmt.Sprintf("%s: %s (%s, %s)", ErrKeyExchangeNotPostQuantum, self.ServerName, tls.VersionName(self.Version), KeyExchangeName(self.Group))
	}
	return fmt.Sprintf("%s: %s (%s)", ErrKeyExchangeNotPostQuantum, self.ServerName, KeyExchangeName(self.Group))
}

// See errors.Is.
func (self *KeyExchangeError) Is(target error) bool {
	return target == ErrKeyExchangeNotPostQuantum
}

// IsPostQuantumKeyExchange reports whether the tls group has an ML-KEM part.
func IsPostQuantumKeyExchange(group tls.CurveID) bool {
	return isPostQuantumKeyExchange(group)
}

// KeyExchangeName is the tls group's name, such as X25519MLKEM768, and "none"
// for a handshake without one.
func KeyExchangeName(group tls.CurveID) string {
	if name := tlsKeyExchangeName(group); name != "" {
		return name
	}
	return "none"
}

func DefaultKeyExchangeSettings() *KeyExchangeSettings {
	return &KeyExchangeSettings{
		PlainFallbackTimeout: 1 * time.Minute,
	}
}

type KeyExchangeSettings struct {
	// How long after the first plain answer, with no hybrid one since, plain key
	// exchanges are allowed. One minute: every route of a client is tried in it,
	// so a hybrid one among them is found, and a client of a platform without
	// any is back after a minute. Non-positive never allows them, and neither
	// does a policy whose post quantum setting is on (SetPostQuantumRequired).
	PlainFallbackTimeout time.Duration
}

// What a policy's dials did, since it was made.
type KeyExchangeStats struct {
	// handshakes that settled on a hybrid
	HybridCount uint64
	// connections closed for a plain key exchange
	PlainRefusedCount uint64
	// of those, the ones closed only because post-quantum is required
	// (SetPostQuantumRequired): past PlainFallbackTimeout, which would have
	// allowed them
	PlainRequiredRefusedCount uint64
	// connections closed for a tls version older than 1.3, fallback or not
	OldVersionRefusedCount uint64
	// plain key exchanges let through after PlainFallbackTimeout
	PlainAllowedCount uint64
	// dials the platform refused for their key exchange
	PlatformRefusedCount uint64
	// chrome hellos that were answered, and that got not one byte of an answer
	// after the tcp connect, sent whole
	DirectAnsweredCount   uint64
	DirectUnansweredCount uint64
	// the same, cut into pieces by a resilient dialer
	FragmentedAnsweredCount   uint64
	FragmentedUnansweredCount uint64
}

// KeyExchangePolicy holds its hosts to a hybrid key exchange. A nil policy holds
// none. Safe for concurrent use.
type KeyExchangePolicy struct {
	settings *KeyExchangeSettings
	// the names held, normalized
	hosts map[string]bool
	// the clock of the fallback; time.Now outside tests
	now func() time.Time
	// the client's post quantum setting (SetPostQuantumRequired)
	postQuantumRequired atomic.Bool

	stateLock sync.Mutex
	// when the first plain answer since the last hybrid one came; zero while
	// there is none
	plainSince time.Time
	stats      KeyExchangeStats
}

// NewKeyExchangePolicy holds exactly the named hosts.
func NewKeyExchangePolicy(hosts []string, settings *KeyExchangeSettings) *KeyExchangePolicy {
	normalizedHosts := map[string]bool{}
	for _, host := range hosts {
		if host = NormalizeExtenderNetworkHost(host); host != "" {
			normalizedHosts[host] = true
		}
	}
	return &KeyExchangePolicy{
		settings: settings,
		hosts:    normalizedHosts,
		now:      time.Now,
	}
}

// SetPostQuantumRequired sets the client's post quantum setting. While it is
// on, a plain key exchange with a held host is refused however long the plain
// answers have lasted: PlainFallbackTimeout never allows one. Off, the
// fallback is as before. The next check reads it, so the next dial holds to
// it; nothing is redialed for it. A nil policy holds no host, and ignores it.
// The DoH lookups of a client strategy follow it too (PostQuantumRequired).
func (self *KeyExchangePolicy) SetPostQuantumRequired(required bool) {
	if self == nil {
		return
	}
	self.postQuantumRequired.Store(required)
}

// PostQuantumRequired reports the client's post quantum setting
// (SetPostQuantumRequired); false for a nil policy. A client strategy's DoH
// settings read it on each lookup (DohSettings.PostQuantumRequired).
func (self *KeyExchangePolicy) PostQuantumRequired() bool {
	if self == nil {
		return false
	}
	return self.postQuantumRequired.Load()
}

// Applies reports whether the policy holds the host.
func (self *KeyExchangePolicy) Applies(host string) bool {
	if self == nil {
		return false
	}
	return self.hosts[NormalizeExtenderNetworkHost(host)]
}

// Stats is what the policy's dials did so far.
func (self *KeyExchangePolicy) Stats() KeyExchangeStats {
	if self == nil {
		return KeyExchangeStats{}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.stats
}

// Check judges a completed handshake with host by its group. An error refuses
// the connection, which the caller closes before it sends anything.
func (self *KeyExchangePolicy) Check(host string, group tls.CurveID) error {
	if !self.Applies(host) {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if IsPostQuantumKeyExchange(group) {
		self.stats.HybridCount += 1
		self.plainSince = time.Time{}
		return nil
	}
	now := self.now()
	if self.plainSince.IsZero() {
		self.plainSince = now
	}
	fallback := 0 < self.settings.PlainFallbackTimeout && self.settings.PlainFallbackTimeout <= now.Sub(self.plainSince)
	if fallback && !self.postQuantumRequired.Load() {
		self.stats.PlainAllowedCount += 1
		return nil
	}
	self.stats.PlainRefusedCount += 1
	if fallback {
		// refused only because post-quantum is required
		self.stats.PlainRequiredRefusedCount += 1
	}
	return &KeyExchangeError{ServerName: host, Group: group}
}

// notePlatformRefusal records that the platform refused a connection for its key
// exchange: plain ones are refused again until PlainFallbackTimeout passes anew.
func (self *KeyExchangePolicy) notePlatformRefusal() {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.stats.PlatformRefusedCount += 1
	self.plainSince = time.Time{}
}

// A connection that reports its tls state: crypto/tls's, and the Chrome hello's
// (chromeTlsConn).
type tlsStateConn interface {
	ConnectionState() tls.ConnectionState
}

// checkState judges a completed tls handshake with host by its version, then
// by its group (Check). A version older than TLS 1.3 is refused whatever the
// fallback: every server of the platform speaks TLS 1.3, so only a server
// that is not the platform's answers with one. A state without a version, of
// a connection whose state is not to be had, is judged by its group alone.
func (self *KeyExchangePolicy) checkState(host string, state tls.ConnectionState) error {
	if !self.Applies(host) {
		return nil
	}
	if state.Version != 0 && state.Version < tls.VersionTLS13 {
		self.stateLock.Lock()
		self.stats.OldVersionRefusedCount += 1
		self.stateLock.Unlock()
		return &KeyExchangeError{ServerName: host, Group: state.CurveID, Version: state.Version}
	}
	return self.Check(host, state.CurveID)
}

// checkConn judges a dialed connection to host (checkState), closing a refused
// one. A connection whose tls state is not to be had is refused too.
func (self *KeyExchangePolicy) checkConn(host string, conn net.Conn) (net.Conn, error) {
	if !self.Applies(host) {
		return conn, nil
	}
	state := tls.ConnectionState{}
	if stateConn, ok := conn.(tlsStateConn); ok {
		state = stateConn.ConnectionState()
	}
	if err := self.checkState(host, state); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// noteHello counts how far a Chrome hello to host got, whole or in pieces:
// answered, or ended by the network before a byte of an answer. An end that says
// nothing about the network, such as another route winning the race, counts as
// neither.
func (self *KeyExchangePolicy) noteHello(ctx context.Context, host string, fragmented bool, answered bool, err error) {
	if !self.Applies(host) {
		return
	}
	if !answered && (err == nil || errors.Is(ctx.Err(), context.Canceled) || !helloUnansweredError(err)) {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch {
	case answered && fragmented:
		self.stats.FragmentedAnsweredCount += 1
	case answered:
		self.stats.DirectAnsweredCount += 1
	case fragmented:
		self.stats.FragmentedUnansweredCount += 1
	default:
		self.stats.DirectUnansweredCount += 1
	}
}

// The ends of a handshake that a network which drops or resets the hello gives
// it: a timeout, a reset, or the stream's end.
func helloUnansweredError(err error) bool {
	return isPathTimeout(err) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// The strategy's key exchange policy (ConnectSettings.KeyExchangePolicy), nil
// without one.
func (self *ClientStrategy) KeyExchangePolicy() *KeyExchangePolicy {
	return self.settings.KeyExchangePolicy
}
