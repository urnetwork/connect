package connect

// platform_auth.go — the post-quantum check of the platform's own servers
// (G2, PLATFORM-AUTH.md).
//
// The platform's TLS certificates are classical, so a PQ-on client also checks
// that each connection to the platform ends at a holder of a server key our
// pinned ML-DSA-87 roots certified: the server signs the connection's TLS
// exporter with that key, and the client checks the chain and the signature
// against its own exporter (protocol/platform_auth.go). WebPKI is checked as
// before; this check is added beside it.
//
// A PlatformAuthPolicy holds the pinned roots, the platform's names and the
// service each is for, and whether the client is PQ-on. Only a PQ-on client
// asks for a proof, and only of those names: a PQ-off client is left alone.
//
// Each connection ends in one outcome (PlatformAuthOutcomes), counted in the
// policy's stats and reported to the platform on a later proof request, so the
// platform counts what its clients found (log mode).
//
// Refusing is built in and on by default, but held by a release: a failed
// check refuses the connection only in an app release at or after
// RefuseFromRelease, which defaults to PlatformAuthRefuseFromRelease. While
// that is empty, no release refuses. There is no remote switch.
//
// The same policy checks the platform's other post-quantum signatures, made by
// signers the same roots certify (platform_signature.go): the attestation of a
// key history's head (G6) and the proof of each extender directory record
// (G8). Their outcomes are counted and reported with the connections', and
// each has its own release gate.
//
// A PlatformAuthPolicy is safe for concurrent use. A nil policy checks nothing.

import (
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026/protocol"
)

// The first app release whose PQ-on clients refuse a connection to the
// platform that does not prove itself (yyyy.m.d). "" means no release refuses:
// the check only counts (log mode). The owner sets it, after two weeks with no
// failures, to the release that starts refusing; TestPlatformAuthRefuseFromRelease
// holds it, so a change is always on purpose.
const PlatformAuthRefuseFromRelease = ""

// The headers and the path of the check over http.
const (
	// a PQ-on client's request for a proof: PlatformAuthRequestVersion, then
	// optionally "; have=" and the certificates it holds, by hash prefix
	// (base64url, comma separated)
	PlatformAuthRequestHeader = "X-UR-Platform-Auth"
	// the server's proof, standard base64 without padding
	PlatformAuthProofHeader = "X-UR-Platform-Auth-Proof"
	// the client's outcome counts since its last report: outcome=count, comma
	// separated
	PlatformAuthReportHeader = "X-UR-Platform-Auth-Report"
	// the path a client asks for a proof at before it sends a credential
	PlatformAuthPath = "/platform-auth"

	PlatformAuthRequestVersion = "v1"
)

// The outcomes of a connection's check, besides the reasons of a failed
// certificate or proof (protocol.PlatformAuthReason...).
const (
	PlatformAuthOutcomeVerified = "verified"
	// no proof came: an older server, a server behind a front that ends the
	// tls itself, a server without a key in date, or one too busy to sign
	PlatformAuthOutcomeUnavailable = "unavailable"
	// the client could not read its own connection's exporter
	PlatformAuthOutcomeExporterUnavailable = "exporter_unavailable"
)

// Every outcome, the closed set a server counts reports by: the connections',
// then the signatures' (PlatformSignatureOutcomes).
var PlatformAuthOutcomes = append([]string{
	PlatformAuthOutcomeVerified,
	PlatformAuthOutcomeUnavailable,
	protocol.PlatformAuthReasonMalformed,
	protocol.PlatformAuthReasonUnknownCertificate,
	protocol.PlatformAuthReasonUnpinnedRoot,
	protocol.PlatformAuthReasonCertificateSignature,
	protocol.PlatformAuthReasonExpired,
	protocol.PlatformAuthReasonNotYetValid,
	protocol.PlatformAuthReasonPurpose,
	protocol.PlatformAuthReasonProofSignature,
	PlatformAuthOutcomeExporterUnavailable,
}, PlatformSignatureOutcomes()...)

// Whether name is one of PlatformAuthOutcomes.
func IsPlatformAuthOutcome(name string) bool {
	return slices.Contains(PlatformAuthOutcomes, name)
}

// The error of a connection refused because the server did not prove itself.
var ErrPlatformAuthRefused = errors.New("the server did not prove itself post-quantum")

// A connection refused for its check's outcome. It is ErrPlatformAuthRefused.
type PlatformAuthRefusal struct {
	ServerName string
	Outcome    string
}

// See error.
func (self *PlatformAuthRefusal) Error() string {
	return fmt.Sprintf("%s: %s (%s)", ErrPlatformAuthRefused, self.ServerName, self.Outcome)
}

// See errors.Is.
func (self *PlatformAuthRefusal) Is(target error) bool {
	return target == ErrPlatformAuthRefused
}

func DefaultPlatformAuthSettings() *PlatformAuthSettings {
	return &PlatformAuthSettings{
		ClockSkew:                10 * time.Minute,
		CertificateCacheCapacity: 8,
		QuicProofTimeout:         20 * time.Second,
		HttpConnectionGrace:      30 * time.Second,
		HttpConnectionCapacity:   64,
		PreRequestTimeout:        10 * time.Second,
		MaxReportCount:           1000,
		RefuseFromRelease:        PlatformAuthRefuseFromRelease,

		SignerCertificateCacheCapacity:     16,
		KeyHistoryRefuseFromRelease:        PlatformKeyHistoryRefuseFromRelease,
		ExtenderDirectoryRefuseFromRelease: PlatformExtenderDirectoryRefuseFromRelease,
	}
}

type PlatformAuthSettings struct {
	// How far the client's clock may be off a certificate's dates, either way.
	// 10 minutes: phones keep network time, and a server certificate lives
	// three days. Zero allows none.
	ClockSkew time.Duration
	// The verified certificates kept, by hash, so a client checks a front's
	// certificate of the day once and later asks without it. 8: a few fronts,
	// two days each. Non-positive keeps none.
	CertificateCacheCapacity int
	// How long a QUIC connection waits for the server's proof stream. In log
	// mode it waits beside the connection's auth; refusing, before it. 20
	// seconds: a proof is one stream of about 12 KB, and the DNS-carried QUIC is
	// slow.
	QuicProofTimeout time.Duration
	// How long an http connection whose first answer had no proof may wait for
	// one on a later answer: an h2 connection's proof rides the first answer
	// the server makes on it, which can come after another stream's. 30 seconds.
	HttpConnectionGrace time.Duration
	// The http connections whose check is followed at once; past it the oldest
	// is dropped uncounted. 64.
	HttpConnectionCapacity int
	// The bound of a proof request a refusing client makes on a new tcp
	// connection before its credential. 10 seconds.
	PreRequestTimeout time.Duration
	// The most of one outcome a report carries; the rest waits for the next.
	// 1000.
	MaxReportCount uint32
	// See PlatformAuthRefuseFromRelease, its default.
	RefuseFromRelease string

	// The signers' certificates kept, by hash: those of the key-history signer
	// (G6) and of the extender directory signer (G8), each verified once, and
	// why each that failed did. 16: a new signer key a day for each, three in
	// date at once, and a few that failed. Non-positive keeps none, and every
	// signature then counts unknown_certificate.
	SignerCertificateCacheCapacity int
	// See PlatformKeyHistoryRefuseFromRelease, its default.
	KeyHistoryRefuseFromRelease string
	// See PlatformExtenderDirectoryRefuseFromRelease, its default.
	ExtenderDirectoryRefuseFromRelease string
}

// What the policy's checks found, since it was made: connections by outcome.
type PlatformAuthStats struct {
	Outcomes map[string]uint64
}

// Checks the platform's servers for a PQ-on client. Safe for concurrent use.
type PlatformAuthPolicy struct {
	settings *PlatformAuthSettings
	roots    *protocol.PlatformRoots
	// normalized host -> the service its connections are for
	hostServices map[string]string
	// the release whose refusal RefuseFromRelease gates
	appVersion string
	// time.Now outside tests
	now func() time.Time

	postQuantum atomic.Bool

	// tests only: sees every counted outcome, after it is counted
	noteObserverForTest func(serverName string, outcome string)

	stateLock sync.Mutex
	// verified certificates by hash, and their hashes oldest first
	certificates      map[[protocol.PlatformCertificateHashSize]byte]*protocol.VerifiedPlatformCertificate
	certificateHashes [][protocol.PlatformCertificateHashSize]byte
	outcomes          map[string]uint64
	unreported        map[string]uint32
	// the http connections followed, by their keys
	// (platformAuthHttpConnectionKey), and the keys in order, oldest first
	httpConnections     map[any]*platformAuthHttpConnection
	httpConnectionOrder []any
	// the signers' certificates held, by hash, and their hashes oldest first
	// (platform_signature.go)
	signerCertificates      map[[protocol.PlatformCertificateHashSize]byte]*platformSignerCertificate
	signerCertificateHashes [][protocol.PlatformCertificateHashSize]byte
}

// A policy that checks the named hosts: api hosts for the api service, connect
// hosts for connect. appVersion is the app's own release (yyyy.m.d...). The
// client is PQ-off until SetPostQuantum says otherwise.
func NewPlatformAuthPolicy(
	roots *protocol.PlatformRoots,
	apiHosts []string,
	connectHosts []string,
	appVersion string,
	settings *PlatformAuthSettings,
) *PlatformAuthPolicy {
	hostServices := map[string]string{}
	for _, host := range apiHosts {
		if host = NormalizeExtenderNetworkHost(host); host != "" {
			hostServices[host] = protocol.PlatformServiceApi
		}
	}
	for _, host := range connectHosts {
		if host = NormalizeExtenderNetworkHost(host); host != "" {
			hostServices[host] = protocol.PlatformServiceConnect
		}
	}
	return &PlatformAuthPolicy{
		settings:        settings,
		roots:           roots,
		hostServices:    hostServices,
		appVersion:      appVersion,
		now:             time.Now,
		certificates:    map[[protocol.PlatformCertificateHashSize]byte]*protocol.VerifiedPlatformCertificate{},
		outcomes:        map[string]uint64{},
		unreported:      map[string]uint32{},
		httpConnections: map[any]*platformAuthHttpConnection{},

		signerCertificates: map[[protocol.PlatformCertificateHashSize]byte]*platformSignerCertificate{},
	}
}

// Whether the client is PQ-on, the only kind that checks.
func (self *PlatformAuthPolicy) SetPostQuantum(postQuantum bool) {
	if self == nil {
		return
	}
	self.postQuantum.Store(postQuantum)
}

func (self *PlatformAuthPolicy) PostQuantum() bool {
	if self == nil {
		return false
	}
	return self.postQuantum.Load()
}

// The service the policy checks a host's connections for, when it checks
// them now: a PQ-on client and one of its hosts.
func (self *PlatformAuthPolicy) service(host string) (string, bool) {
	if self == nil || !self.postQuantum.Load() {
		return "", false
	}
	service, ok := self.hostServices[NormalizeExtenderNetworkHost(host)]
	return service, ok
}

// Whether the policy checks a host's connections now: a PQ-on client and one
// of its hosts.
func (self *PlatformAuthPolicy) Applies(host string) bool {
	_, ok := self.service(host)
	return ok
}

// Whether a failed check refuses its connection: a PQ-on client whose release
// is at or after RefuseFromRelease.
func (self *PlatformAuthPolicy) refuses() bool {
	if self == nil || !self.postQuantum.Load() {
		return false
	}
	return platformAuthReleaseAtLeast(self.appVersion, self.settings.RefuseFromRelease)
}

// Whether release (yyyy.m.d, anything after a '-' or '+' ignored) is at or
// after from. An empty from, or a release that does not parse, is never.
func platformAuthReleaseAtLeast(release string, from string) bool {
	if from == "" {
		return false
	}
	parse := func(version string) ([3]int, bool) {
		version = strings.TrimPrefix(strings.TrimSpace(version), "v")
		if i := strings.IndexAny(version, "-+"); 0 <= i {
			version = version[:i]
		}
		parts := strings.Split(version, ".")
		if len(parts) != 3 {
			return [3]int{}, false
		}
		var parsed [3]int
		for i, part := range parts {
			n, err := strconv.Atoi(part)
			if err != nil || n < 0 {
				return [3]int{}, false
			}
			parsed[i] = n
		}
		return parsed, true
	}
	releaseParts, ok := parse(release)
	if !ok {
		return false
	}
	fromParts, ok := parse(from)
	if !ok {
		return false
	}
	for i := range releaseParts {
		if releaseParts[i] != fromParts[i] {
			return fromParts[i] < releaseParts[i]
		}
	}
	return true
}

// A copy of the outcomes so far. Followed http connections whose grace ended
// with no proof are counted unavailable first.
func (self *PlatformAuthPolicy) Stats() PlatformAuthStats {
	if self == nil {
		return PlatformAuthStats{Outcomes: map[string]uint64{}}
	}
	self.sweepHttpConnections()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	outcomes := map[string]uint64{}
	for outcome, count := range self.outcomes {
		outcomes[outcome] = count
	}
	return PlatformAuthStats{Outcomes: outcomes}
}

// Counts a connection's outcome for serverName. A refusal when the policy
// refuses and the outcome is not verified; nil otherwise, so in log mode a
// failure is counted and the connection goes on.
func (self *PlatformAuthPolicy) note(serverName string, outcome string) error {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.outcomes[outcome] += 1
		self.unreported[outcome] += 1
	}()
	if self.noteObserverForTest != nil {
		self.noteObserverForTest(serverName, outcome)
	}
	if outcome != PlatformAuthOutcomeVerified && self.refuses() {
		return &PlatformAuthRefusal{ServerName: serverName, Outcome: outcome}
	}
	return nil
}

// Moves the unreported counts out for one report, each capped at
// MaxReportCount; the rest waits for the next.
func (self *PlatformAuthPolicy) takeReport() map[string]uint32 {
	self.sweepHttpConnections()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	report := map[string]uint32{}
	for outcome, count := range self.unreported {
		take := count
		if 0 < self.settings.MaxReportCount && self.settings.MaxReportCount < take {
			take = self.settings.MaxReportCount
		}
		report[outcome] = take
		if take == count {
			delete(self.unreported, outcome)
		} else {
			self.unreported[outcome] = count - take
		}
	}
	return report
}

// Puts a report that was not sent back.
func (self *PlatformAuthPolicy) returnReport(report map[string]uint32) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for outcome, count := range report {
		self.unreported[outcome] += count
	}
}

// A report as the header carries it: outcome=count, in outcome order.
func formatPlatformAuthReport(report map[string]uint32) string {
	outcomes := []string{}
	for outcome, count := range report {
		if 0 < count {
			outcomes = append(outcomes, outcome)
		}
	}
	sort.Strings(outcomes)
	parts := []string{}
	for _, outcome := range outcomes {
		parts = append(parts, fmt.Sprintf("%s=%d", outcome, report[outcome]))
	}
	return strings.Join(parts, ",")
}

// Reads a report header: known outcomes only, each at most maxCount, at most
// one entry per outcome. Anything else is dropped, so a client's report can
// only add to the closed set.
func ParsePlatformAuthReport(value string, maxCount uint32) map[string]uint32 {
	report := map[string]uint32{}
	if len(value) > 1024 {
		return report
	}
	for _, part := range strings.Split(value, ",") {
		outcome, countValue, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || !IsPlatformAuthOutcome(outcome) {
			continue
		}
		if _, seen := report[outcome]; seen {
			continue
		}
		count, err := strconv.ParseUint(countValue, 10, 32)
		if err != nil {
			continue
		}
		report[outcome] = min(uint32(count), maxCount)
	}
	return report
}

// The hash prefixes of the certificates held, newest first, at most
// PlatformAuthMaxHeldCertificateCount.
func (self *PlatformAuthPolicy) heldCertificateHashPrefixes() [][protocol.PlatformCertificateHashPrefixSize]byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	prefixes := [][protocol.PlatformCertificateHashPrefixSize]byte{}
	for i := len(self.certificateHashes) - 1; 0 <= i && len(prefixes) < protocol.PlatformAuthMaxHeldCertificateCount; i -= 1 {
		prefixes = append(prefixes, protocol.PlatformCertificateHashPrefix(self.certificateHashes[i]))
	}
	return prefixes
}

// The value of PlatformAuthRequestHeader: the version and the certificates
// held.
func (self *PlatformAuthPolicy) requestHeaderValue() string {
	prefixes := self.heldCertificateHashPrefixes()
	if len(prefixes) == 0 {
		return PlatformAuthRequestVersion
	}
	encoded := []string{}
	for _, prefix := range prefixes {
		encoded = append(encoded, base64.RawURLEncoding.EncodeToString(prefix[:]))
	}
	return PlatformAuthRequestVersion + "; have=" + strings.Join(encoded, ",")
}

// Reads PlatformAuthRequestHeader: whether it asks for a proof (version v1),
// and the certificate hash prefixes the client holds. Malformed prefixes are
// skipped; a server then sends the certificate.
func ParsePlatformAuthRequestHeader(value string) (bool, [][protocol.PlatformCertificateHashPrefixSize]byte) {
	version, rest, _ := strings.Cut(value, ";")
	if strings.TrimSpace(version) != PlatformAuthRequestVersion {
		return false, nil
	}
	prefixes := [][protocol.PlatformCertificateHashPrefixSize]byte{}
	have, ok := strings.CutPrefix(strings.TrimSpace(rest), "have=")
	if !ok {
		return true, prefixes
	}
	for _, encoded := range strings.Split(have, ",") {
		if protocol.PlatformAuthMaxHeldCertificateCount <= len(prefixes) {
			break
		}
		decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(encoded))
		if err != nil || len(decoded) != protocol.PlatformCertificateHashPrefixSize {
			continue
		}
		var prefix [protocol.PlatformCertificateHashPrefixSize]byte
		copy(prefix[:], decoded)
		prefixes = append(prefixes, prefix)
	}
	return true, prefixes
}

// The held certificate with hash, nil when none.
func (self *PlatformAuthPolicy) heldCertificate(hash [protocol.PlatformCertificateHashSize]byte) *protocol.VerifiedPlatformCertificate {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.certificates[hash]
}

// Keeps a verified certificate, the oldest dropped past capacity.
func (self *PlatformAuthPolicy) holdCertificate(verified *protocol.VerifiedPlatformCertificate) {
	if self.settings.CertificateCacheCapacity <= 0 {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	hash := verified.Hash()
	if _, ok := self.certificates[hash]; ok {
		return
	}
	self.certificates[hash] = verified
	self.certificateHashes = append(self.certificateHashes, hash)
	for self.settings.CertificateCacheCapacity < len(self.certificateHashes) {
		delete(self.certificates, self.certificateHashes[0])
		self.certificateHashes = self.certificateHashes[1:]
	}
}

// Checks a proof for service against the exporter of the client's own
// connection, and returns the outcome. A carried certificate is verified
// under the pinned roots once and then held; a held one has its dates checked
// on each use.
func (self *PlatformAuthPolicy) verify(service string, exporter []byte, proof *protocol.PlatformAuthProof) string {
	now := self.now()
	verified := self.heldCertificate(proof.CertificateHash)
	if verified == nil {
		if proof.Certificate == nil {
			return protocol.PlatformAuthReasonUnknownCertificate
		}
		var err error
		verified, err = self.roots.VerifyCertificate(proof.Certificate, protocol.PlatformKeyPurposeServer, now, self.settings.ClockSkew)
		if err != nil {
			return protocol.PlatformAuthErrorReason(err)
		}
		self.holdCertificate(verified)
	} else if err := verified.CheckTime(now, self.settings.ClockSkew); err != nil {
		return protocol.PlatformAuthErrorReason(err)
	}
	if err := verified.VerifyProof(service, exporter, proof.Signature); err != nil {
		return protocol.PlatformAuthErrorReason(err)
	}
	return PlatformAuthOutcomeVerified
}

// Checks an encoded proof (the wire form) against a connection, and counts
// the outcome; see note.
func (self *PlatformAuthPolicy) checkEncodedProof(serverName string, service string, exporter []byte, encodedProof []byte) error {
	proof, err := protocol.ParsePlatformAuthProof(encodedProof)
	if err != nil {
		return self.note(serverName, protocol.PlatformAuthErrorReason(err))
	}
	return self.note(serverName, self.verify(service, exporter, proof))
}

// Checks a proof header value against the connection it came on, and counts
// the outcome. An empty value counts unavailable.
func (self *PlatformAuthPolicy) checkProofHeader(serverName string, service string, conn net.Conn, value string) error {
	if value == "" {
		return self.note(serverName, PlatformAuthOutcomeUnavailable)
	}
	encodedProof, err := base64.RawStdEncoding.DecodeString(value)
	if err != nil || protocol.PlatformAuthProofMaxSize < len(encodedProof) {
		return self.note(serverName, protocol.PlatformAuthReasonMalformed)
	}
	exporter, err := platformAuthConnExporter(conn)
	if err != nil {
		return self.note(serverName, PlatformAuthOutcomeExporterUnavailable)
	}
	return self.checkEncodedProof(serverName, service, exporter, encodedProof)
}

// The platform-auth exporter of a connection a platform dial returned,
// through the platform dialer's wrappers above its tls (the same ones
// verifiedH1PlatformTls follows).
func platformAuthConnExporter(conn net.Conn) ([]byte, error) {
	for {
		switch wrapped := conn.(type) {
		case *WebSocketWriteBatchConn:
			conn = wrapped.conn
		case *httpUpgradeCloseConn:
			conn = wrapped.Conn
		case *httpUpgradeConn:
			conn = wrapped.Conn
		case *tls.Conn:
			state := wrapped.ConnectionState()
			return platformAuthExport(state.HandshakeComplete, state.ExportKeyingMaterial)
		case *chromeTlsConn:
			// its crypto/tls form has no exporter (tlsConnectionState); uTLS's
			// own state has one
			return wrapped.ExportKeyingMaterial(protocol.PlatformAuthExporterLabel, nil, protocol.PlatformAuthExporterSize)
		default:
			return nil, fmt.Errorf("no tls state in %T", conn)
		}
	}
}

// The platform-auth exporter of a QUIC connection whose handshake completed.
func platformAuthQuicExporter(conn *quic.Conn) ([]byte, error) {
	select {
	case <-conn.HandshakeComplete():
	default:
		return nil, errors.New("handshake not complete")
	}
	state := conn.ConnectionState().TLS
	return platformAuthExport(state.HandshakeComplete, state.ExportKeyingMaterial)
}

// Exports the keying material of a completed handshake. A state made before
// its handshake completed, or converted field by field, has no exporter, and
// calling it panics; that is an error here.
func platformAuthExport(handshakeComplete bool, export func(label string, context []byte, length int) ([]byte, error)) ([]byte, error) {
	return platformAuthExportWith(handshakeComplete, protocol.PlatformAuthExporterLabel, nil, protocol.PlatformAuthExporterSize, export)
}

// As platformAuthExport, for any label, context and length.
func platformAuthExportWith(
	handshakeComplete bool,
	label string,
	context []byte,
	length int,
	export func(label string, context []byte, length int) ([]byte, error),
) (exporter []byte, err error) {
	if !handshakeComplete {
		return nil, errors.New("handshake not complete")
	}
	defer func() {
		if r := recover(); r != nil {
			exporter = nil
			err = fmt.Errorf("no exporter: %v", r)
		}
	}()
	return export(label, context, length)
}

// The strategy's platform-auth policy (ConnectSettings.PlatformAuthPolicy), nil
// without one.
func (self *ClientStrategy) PlatformAuthPolicy() *PlatformAuthPolicy {
	return self.settings.PlatformAuthPolicy
}

// For tests: a policy's clock.
func (self *PlatformAuthPolicy) setNowForTest(now func() time.Time) {
	self.now = now
}
